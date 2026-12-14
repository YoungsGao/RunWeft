"""Only the device owner can install processes, never an orchestration prompt."""

from __future__ import annotations

import json
import logging
import os
import re
from pathlib import Path

from .acp.domain.agents import AcpAgentDefinition, ConfigSchema, Executable
from .acp.domain.definitions import AcpError, LaunchDefinition
from .acp.infrastructure.launch import (
    PRIVATE_PREFIXES,
    launch_command,
    resolve_executable,
)
from .acp.provider import AcpAgentProvider


def custom_agent(row: dict) -> AcpAgentProvider:
    agent_id, name, command = row["agent_id"], row["name"], row["command"]
    args, env = row.get("args", []), row.get("env", {})
    if (
        row.get("protocol", "acp") != "acp"
        or not re.fullmatch(r"[a-z][a-z0-9]*(?:[._-][a-z0-9]+)*", agent_id)
        or len(agent_id) > 57
        or not isinstance(name, str)
        or not 1 <= len(name.strip()) <= 128
        or not isinstance(command, str)
        or not Path(command).is_absolute()
        or not isinstance(args, list)
        or len(args) > 64
        or any(not isinstance(v, str) or "\0" in v for v in args)
        or not isinstance(env, dict)
        or any(
            not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", k)
            or k.upper().startswith(PRIVATE_PREFIXES)
            or not isinstance(v, str)
            or "\0" in v
            for k, v in env.items()
        )
    ):
        raise ValueError("invalid custom ACP agent")

    def prepare(context):
        async def launch():
            definition = context.definition
            path = resolve_executable(definition, {"cliPath": command})
            if path.suffix.lower() in {".cmd", ".bat", ".ps1"}:
                raise AcpError("cli_unsupported", "请配置实际可执行文件。")
            argv = launch_command(definition, path)
            return LaunchDefinition(
                argv[0],
                (*argv[1:], *args),
                definition.runtime_type,
                environment=tuple(env.items()),
            )

        return launch

    return AcpAgentProvider(
        AcpAgentDefinition(
            runtime_type="custom-" + agent_id,
            display_name=name,
            executable=Executable("custom-" + agent_id),
            native_inventory=False,
            config_schema=ConfigSchema(
                {"type": "object", "additionalProperties": False, "properties": {}}
            ),
            prepare_launch=prepare,
        )
    )


def local_agents() -> list[AcpAgentProvider]:
    path = Path(
        os.getenv("RUNWEFT_AGENTS_FILE") or Path.home() / ".runweft" / "agents.json"
    )
    if not path.is_file():
        return []
    logger = logging.getLogger(__name__)
    try:
        entries = json.loads(path.read_text(encoding="utf-8-sig"))
        if not isinstance(entries, list) or len(entries) > 48:
            raise ValueError
    except (OSError, ValueError):
        logger.warning("Invalid local Agent manifest, expected up to 48 entries")
        return []
    agents = {}
    for index, row in enumerate(entries):
        try:
            if not isinstance(row, dict):
                raise TypeError
            if row.get("enabled") is not True:
                continue
            provider = custom_agent(row)
            if provider.runtime_type in agents:
                raise ValueError
            agents[provider.runtime_type] = provider
        except (KeyError, ValueError, TypeError):
            logger.warning("Invalid or duplicate local Agent at index %d", index)
    return list(agents.values())
