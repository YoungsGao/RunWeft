from __future__ import annotations

from typing import Any

from connector.runtimes import environment
from connector.runtimes.custom_models import custom_models_schema
from connector.runtimes.model_gateway import model_gateway_schema
from connector.runtimes.runtime_model import runtime_model_schema

PROTECTED_ENV_PREFIXES = environment.PROTECTED_ENV_PREFIXES
PROTECTED_ENV_NAMES = environment.PROTECTED_ENV_NAMES.copy()


def claude_config_schema() -> dict[str, Any]:
    return {
        "$schema": "https://json-schema.org/draft/2020-12/schema",
        "type": "object",
        "properties": {
            "executablePath": {
                "type": "string",
                "title": "Claude executable path",
                "description": "Optional path to the Claude Code executable.",
                "metadata": {
                    "i18n": {
                        "labelKey": (
                            "dashboard.device.runtimeConfigFields."
                            "claudeExecutablePath.label"
                        ),
                        "descriptionKey": (
                            "dashboard.device.runtimeConfigFields."
                            "claudeExecutablePath.description"
                        ),
                    }
                },
                "minLength": 1,
            },
            "environment": environment.environment_schema("Claude"),
            "modelGateway": model_gateway_schema(),
            "customModels": custom_models_schema(),
            "model": runtime_model_schema(),
            "idleTimeoutSeconds": {
                "type": "integer",
                "minimum": 60,
                "maximum": 86400,
                "default": 600,
                "title": "Idle Claude session timeout (seconds)",
                "description": (
                    "Reclaim a Claude session process after this much time without "
                    "active work. Scheduled jobs and background tasks keep it alive."
                ),
            },
        },
        "additionalProperties": False,
    }


def claude_capabilities() -> dict[str, bool]:
    return {
        "modelCatalog": True,
        "permissionCatalog": True,
        "sessionDiscovery": True,
        "sessionSnapshot": True,
        "sessionState": True,
        "sessionNotices": True,
        "createAndStartSession": True,
        "startTurn": True,
        "steerTurn": False,
        "interruptTurn": True,
        "commands": False,
        "interactions": True,
        "attachments": True,
        "ipc": False,
    }


def merge_environment(raw: Any) -> dict[str, str]:
    return environment.merge_environment(raw, protected=PROTECTED_ENV_NAMES)
