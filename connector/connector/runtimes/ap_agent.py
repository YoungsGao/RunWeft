"""Runtime Protocol v1.1 adapter for the Agent Platform workflow engine."""

from __future__ import annotations

import asyncio
import hashlib
import json
import os
import re
from collections.abc import Mapping
from datetime import UTC, datetime
from pathlib import PureWindowsPath
from typing import Any
from urllib.parse import quote, urlsplit
from uuid import uuid4

import httpx

from connector.logging import logger
from connector.runtime_protocol.host import RuntimeHostClient
from connector.runtime_protocol.instance_models import RuntimeTypeDescriptor
from connector.runtime_protocol.models import (
    CAPABILITY_SESSION_INTERACTION_APPROVAL,
    CAPABILITY_SESSION_INTERRUPT,
    CAPABILITY_SESSION_SEND_MESSAGE,
    RuntimeAttachment,
    RuntimeCapability,
    RuntimeCapabilitySet,
    RuntimeConfig,
    RuntimeConfigSchema,
    RuntimeIdentity,
    RuntimeOperationResult,
    RuntimeStatus,
    RuntimeTimelineItem,
    RuntimeTimelineSnapshot,
    SessionMeta,
    SessionNotice,
    SessionState,
)
from connector.runtime_protocol.protocol import AgentRuntime
from connector.runtime_protocol.provider import RuntimeProvider
from connector.runtime_protocol.timeline import timeline_content_hash

ROLE_PROVIDERS = {
    "researcher": ("antigravity", "codex", "claude"),
    "architect": ("claude", "codex"),
    "developer": ("codex",),
    "reviewer": ("codex",),
    "acceptor": ("antigravity",),
}
ROLES = tuple(ROLE_PROVIDERS)
STATES: Mapping[str, RuntimeStatus] = {
    "RESEARCHING": "running",
    "ARCHITECTING": "running",
    "DEVELOPING": "running",
    "GATING": "running",
    "REVIEWING": "running",
    "ACCEPTING": "running",
    "AWAITING_HUMAN": "waiting_approval",
    "DONE": "idle",
    "ABORTED": "idle",
}
CAPABILITIES = (
    CAPABILITY_SESSION_SEND_MESSAGE,
    CAPABILITY_SESSION_INTERRUPT,
    CAPABILITY_SESSION_INTERACTION_APPROVAL,
)
RETRYABLE = {408, 429, 500, 502, 503, 504}
FINISHED = {"DONE", "ABORTED"}
_KEY_REF = re.compile(r"\$\{([A-Z_][A-Z0-9_]*)\}")
_FIELDS: dict[str, Any] = {
    "endpoint": {"type": "string", "default": "http://localhost:8000"},
    "api_key": {"type": "string", "writeOnly": True, "format": "password"},
    "budget_per_request": {
        "type": "number",
        "exclusiveMinimum": 0,
        "maximum": 1_000_000,
    },
    "profile": {
        "type": "string",
        "enum": ["fake", "mixed", "real"],
        "default": "mixed",
    },
    "scenario": {"type": "string", "default": "happy"},
    "wsl_paths": {"type": "boolean", "default": False},
}


def _digest(*values: Any) -> str:
    return hashlib.sha256(json.dumps(values, sort_keys=True).encode()).hexdigest()


def _workspace(cwd: str, wsl_paths: bool) -> str:
    path = PureWindowsPath(cwd)
    if wsl_paths and path.is_absolute() and re.fullmatch(r"[a-zA-Z]:", path.drive):
        return "/mnt/" + path.drive[0].lower() + "/" + "/".join(path.parts[1:])
    return cwd


def workflow_options(options: Mapping[str, Any], config: Mapping[str, Any]) -> dict[str, Any]:
    """Only accept per-run choices. Never accept endpoints, credentials or higher limits."""
    if not options:
        return {}
    if set(options) != {"agentPlatform"} or not isinstance(options["agentPlatform"], dict):
        raise ValueError("Expected agentPlatform workflow options")
    plan = options["agentPlatform"]
    if set(plan) - {"providers", "instructions", "budget", "simulation"}:
        raise ValueError("Unknown workflow option")
    providers = plan.get("providers", {})
    instructions = plan.get("instructions", {})
    budget = plan.get("budget", config.get("budget_per_request"))
    simulation = plan.get("simulation", False)
    if not isinstance(simulation, bool):
        raise ValueError("Invalid simulation setting")
    if not isinstance(providers, dict) or not isinstance(instructions, dict):
        raise ValueError("Expected per-role settings")
    for role, name in providers.items():
        if name not in ROLE_PROVIDERS.get(role, ()):
            raise ValueError("Invalid role or provider")
    for role, text in instructions.items():
        if role not in ROLES or not isinstance(text, str) or len(text) > 3000:
            raise ValueError("Invalid role instruction")
    result: dict[str, Any] = {"providers": providers, "instructions": instructions}
    if budget is not None:
        if type(budget) not in (int, float) or not 0 < budget <= config.get("budget_per_request", 1000000):
            raise ValueError("Claude budget is outside the configured limit")
        result["budget_per_request"] = budget
    if simulation:
        result["profile"] = "fake"
    return result


class AgentPlatformProvider(RuntimeProvider):
    """Expose one configurable Runtime type for an Agent Platform role."""

    def __init__(self, role: str) -> None:
        if role not in ROLES:
            raise ValueError("Unknown Agent Platform role")
        self.role = role

    @property
    def runtime_type(self) -> str:
        """Return the stable provider type referenced by the Go Server."""
        return f"ap-{self.role}"

    @property
    def display_name(self) -> str:
        """Return the role name for Connector discovery."""
        return f"Agent Platform · {self.role.title()}"

    @property
    def implementation_type(self) -> str:
        """Identify the shared implementation used by the role types."""
        return "agent-platform"

    async def discover(self) -> RuntimeTypeDescriptor:
        """Advertise supported operations and the instance configuration schema."""
        return RuntimeTypeDescriptor(
            self.runtime_type,
            self.display_name,
            available=True,
            implementation_type=self.implementation_type,
            max_instances=1,
            capabilities=dict.fromkeys(CAPABILITIES, True),
            config_schema=await self.get_config_schema(),
            metadata={"role": self.role},
        )

    async def get_config_schema(self) -> RuntimeConfigSchema:
        """Describe instance settings and mark the API credential as secret."""
        defaults = {
            name: field["default"]
            for name, field in _FIELDS.items()
            if "default" in field
        }
        return RuntimeConfigSchema(
            self.runtime_type,
            1,
            {
                "type": "object",
                "properties": _FIELDS,
                "additionalProperties": False,
                "required": ["api_key"],
            },
            defaults=defaults,
        )

    async def validate_config(self, values: Mapping[str, Any]) -> RuntimeConfig:
        """Validate config without connecting or resolving references to secrets."""
        schema = await self.get_config_schema()
        config = {**schema.defaults, **values}
        endpoint = config["endpoint"]
        if not isinstance(endpoint, str):
            raise TypeError("Agent Platform endpoint must be an HTTP(S) URL")
        url = urlsplit(endpoint)
        if (
            url.scheme not in {"http", "https"}
            or not url.hostname
            or url.username is not None
            or url.password is not None
            or url.query
            or url.fragment
            or any(ch.isspace() for ch in endpoint)
        ):
            raise ValueError(
                "Agent Platform endpoint must be an HTTP(S) URL without credentials"
            )
        _ = url.port  # Validate explicit port syntax.
        key = config.get("api_key")
        if not isinstance(key, str) or not key or any(ch.isspace() for ch in key):
            raise ValueError("An Agent Platform API key is required")
        if key.startswith("$") and not _KEY_REF.fullmatch(key):
            raise ValueError("Use an API key or an uppercase environment reference")
        budget = config.get("budget_per_request")
        if "budget_per_request" in config and (
            type(budget) not in (int, float) or not 0 < budget <= 1_000_000
        ):
            raise ValueError("budget_per_request must be between 0 and 1000000 USD")
        if (
            set(config) - _FIELDS.keys()
            or config["profile"] not in ("fake", "mixed", "real")
            or not isinstance(config["scenario"], str)
            or not config["scenario"]
            or not isinstance(config["wsl_paths"], bool)
        ):
            raise ValueError("Invalid Agent Platform runtime configuration")
        return RuntimeConfig(self.runtime_type, 1, config)

    async def create_runtime(
        self,
        config: RuntimeConfig,
        host: RuntimeHostClient,
    ) -> AgentPlatformRuntime:
        """Resolve credentials on the Connector and construct a bound adapter."""
        verified = await self.validate_config(config.values)
        key = str(verified.values["api_key"])
        reference = _KEY_REF.fullmatch(key)
        if reference:
            key = os.getenv(reference[1], "")
            if not key or any(ch.isspace() for ch in key):
                raise ValueError(f"Connector environment requires {reference[1]}")
        return AgentPlatformRuntime(self.role, verified, host, key)


class AgentPlatformRuntime(AgentRuntime):
    """Create and resume workflow runs through the Platform's Engine/Repository API."""

    def __init__(
        self,
        role: str,
        config: RuntimeConfig,
        host: RuntimeHostClient,
        key: str,
        *,
        transport: httpx.AsyncBaseTransport | None = None,
    ) -> None:
        self._config = config
        self._host = host
        self._role = role
        instance = host.runtime_id or config.runtime_id or config.runtime
        self._identity = RuntimeIdentity(
            config.runtime,
            "1.0",
            f"Agent Platform · {role.title()}",
            "1.1",
            instance,
        )
        self._namespace = _digest(host.session_namespace, instance)
        self._streams: dict[str, asyncio.Task[None]] = {}
        self._monitor: asyncio.Task[None] | None = None
        self._refresh = asyncio.Event()
        self._http = httpx.AsyncClient(
            base_url=str(config.values["endpoint"]).rstrip("/") + "/api/control/",
            headers={"Authorization": f"Bearer {key}"},
            timeout=httpx.Timeout(10, read=15),
            limits=httpx.Limits(max_connections=256, max_keepalive_connections=32),
            trust_env=False,
            transport=transport,
        )

    @property
    def identity(self) -> RuntimeIdentity:
        """Return the bound Runtime Protocol identity."""
        return self._identity

    @property
    def sync_mode(self) -> str:
        """The adapter owns live delivery and reconnect replay."""
        return "events"

    async def get_config(self) -> RuntimeConfig:
        """Return the effective instance configuration."""
        return self._config

    async def _request(
        self,
        method: str,
        path: str,
        *,
        params: Mapping[str, Any] | None = None,
        body: Mapping[str, Any] | None = None,
    ) -> dict[str, Any]:
        # Both POST routes commit a durable idempotency receipt before returning.
        for attempt in range(3):
            try:
                response = await self._http.request(
                    method,
                    path,
                    params={"namespace": self._namespace, **(params or {})},
                    json=body,
                )
                response.raise_for_status()
                result = response.json()
                if not isinstance(result, dict):
                    raise httpx.DecodingError("Invalid Agent Platform response")
                return result
            except httpx.HTTPStatusError as exc:
                if exc.response.status_code not in RETRYABLE or attempt == 2:
                    raise
            except httpx.TransportError:
                if attempt == 2:
                    raise
            await asyncio.sleep(0.15 * 2**attempt)
        raise AssertionError("HTTP retry loop exhausted")

    async def start(self) -> None:
        """Check the API and start the health and session-recovery worker."""
        try:
            await self._request("GET", "health")
        except (httpx.HTTPError, ValueError):
            await self._host.runtime_health_update(
                "error",
                {
                    "code": "agent_platform_unavailable",
                    "message": "Agent Platform API is unavailable",
                },
            )
        self._refresh.set()
        self._monitor = asyncio.create_task(self._maintain())

    async def stop(self) -> None:
        """Cancel polling and streaming before closing the HTTP pool."""
        tasks = list(self._streams.values())
        if self._monitor is not None:
            tasks.append(self._monitor)
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)
        self._streams.clear()
        self._monitor = None
        await self._http.aclose()

    async def _maintain(self) -> None:
        status = None
        while True:
            try:
                await self._request("GET", "health")
                if status != "running":
                    await self._host.runtime_health_update("running")
                    status = "running"
                    self._refresh.set()
                if self._refresh.is_set():
                    self._refresh.clear()
                    after = 0
                    while True:
                        page = await self._request(
                            "GET", "sessions", params={"after": after}
                        )
                        for run in page["items"]:
                            self._track(run)
                        if page["next"] is None:
                            break
                        after = page["next"]
            except Exception as exc:  # noqa: BLE001 - retry failures at the recovery boundary.
                logger.warning(
                    "Agent Platform health/recovery check failed: {}",
                    type(exc).__name__,
                )
                if status != "error":
                    await self._host.runtime_health_update(
                        "error",
                        {
                            "code": "agent_platform_unavailable",
                            "message": "Agent Platform API is unavailable",
                        },
                    )
                    status = "error"
                self._refresh.clear()
            try:
                await asyncio.wait_for(self._refresh.wait(), timeout=15)
            except TimeoutError:
                pass

    def _track(self, run: Mapping[str, Any]) -> None:
        session_id, rid = run["session_id"], run["id"]
        if session_id not in self._streams:
            task = asyncio.create_task(self._watch(session_id, rid))
            self._streams[session_id] = task
            task.add_done_callback(lambda done: self._forget(session_id, done))

    def _forget(self, session_id: str, task: asyncio.Task[None]) -> None:
        if self._streams.get(session_id) is task:
            del self._streams[session_id]

    async def _watch(self, session_id: str, rid: str) -> None:
        key = f"{self.identity.runtime}/agent-platform/{self._namespace}/{rid}"
        after, delay = 0, 0.25
        while True:
            try:
                prior = await self._host.sync_state_read(key) or {}
                if prior.get("finished"):
                    return
                after = max(after, int(prior.get("cursor", 0)))
                async with self._http.stream(
                    "GET",
                    self._path(session_id) + "/stream",
                    params={"namespace": self._namespace},
                    headers={"Last-Event-ID": str(after)},
                ) as response:
                    response.raise_for_status()
                    if not response.headers.get("content-type", "").startswith(
                        "text/event-stream"
                    ):
                        raise ValueError("Expected an Agent Platform event stream")
                    lines: list[str] = []
                    batch: list[dict[str, Any]] = []
                    async for line in response.aiter_lines():
                        if line.startswith("data:"):
                            lines.append(line[5:].lstrip(" "))
                        elif not line and lines:
                            event = json.loads("\n".join(lines))
                            lines.clear()
                            if event["run_id"] != rid:
                                raise ValueError(
                                    "Event run does not match the session binding"
                                )
                            if event["id"] > (batch[-1]["id"] if batch else after):
                                batch.append(event)
                        if batch and (
                            line.startswith(":")
                            or len(batch) >= 32
                            or len(str(batch[-1].get("message", ""))) > 16_384
                        ):
                            after = await self._flush_events(
                                session_id, rid, key, batch
                            )
                            batch.clear()
                            delay = 0.25
                    if batch:
                        after = await self._flush_events(session_id, rid, key, batch)
                        delay = 0.25
                run = await self._run(session_id, rid)
                if run["state"] in FINISHED and after >= run["event_cursor"]:
                    await self._host.sync_state_write(
                        key, {"cursor": after, "finished": True}
                    )
                    return
            except Exception as exc:  # noqa: BLE001 - keep the cursor on any delivery failure.
                logger.warning(
                    "Agent Platform event delivery will retry session={} error={}",
                    session_id,
                    type(exc).__name__,
                )
            await asyncio.sleep(delay)
            delay = min(8, delay * 2)

    async def _publish_state(self, state: SessionState) -> None:
        await self._host.session_state_update(
            state.session_id,
            state.runtime,
            status=state.status,
            external_session_id=state.external_session_id,
            status_reason=state.status_reason,
            metadata=state.metadata,
        )

    async def _persist_items(
        self,
        session_id: str,
        rid: str,
        items: tuple[RuntimeTimelineItem, ...],
        before: tuple[dict[str, Any], ...] = (),
        after: tuple[dict[str, Any], ...] = (),
    ) -> None:
        await self._host.publish_runtime_notifications(
            self.identity.runtime,
            [
                *before,
                {
                    "method": "timeline.sync",
                    "params": {
                        "sessionId": session_id,
                        "externalSessionId": rid,
                        "complete": False,
                        "items": [
                            {
                                "id": item.id,
                                "sessionId": session_id,
                                "type": item.type,
                                "status": item.status,
                                "role": item.role,
                                "content": dict(item.content),
                                "source": dict(item.source),
                                "orderSeq": item.order_seq,
                                "revision": item.revision,
                                "contentHash": item.content_hash,
                            }
                            for item in items
                        ],
                    },
                },
                *after,
            ],
            runtime_id=self.identity.runtime_id,
        )

    async def _flush_events(
        self,
        session_id: str,
        rid: str,
        key: str,
        events: list[dict[str, Any]],
    ) -> int:
        items = tuple(self._item(session_id, event) for event in events)
        binding = {"sessionId": session_id, "externalSessionId": rid}
        meta = (
            ({"method": "session.meta.upsert", "params": binding},)
            if any(event["kind"] == "run_created" for event in events)
            else ()
        )
        endings = tuple(
            {
                "method": "session.turnEnded",
                "params": {
                    **binding,
                    "turnId": f"{rid}-{event['seq']}",
                    "outcome": "interrupted"
                    if event["target"] == "ABORTED"
                    else "completed",
                },
            }
            for event in events
            if event.get("target") in FINISHED | {"AWAITING_HUMAN"}
        )
        await self._persist_items(session_id, rid, items, before=meta, after=endings)
        state = None
        for event in events:
            kind = event["kind"]
            if kind not in {"run_created", "transition"}:
                continue
            stage = event["target"] if kind == "transition" else "RESEARCHING"
            version = event["seq"] if kind == "transition" else 0
            state = self._state(
                session_id, rid, stage, version, event.get("reason", "created")
            )
            if event.get("source") == "AWAITING_HUMAN":
                old = self._state(session_id, rid, "AWAITING_HUMAN", version - 1)
                await self._host.notice_upsert(self._notice(old, "resolved"))
            if stage == "AWAITING_HUMAN":
                await self._host.notice_upsert(self._notice(state))
        if state is not None:
            await self._publish_state(state)
        for item in items:
            if item.type == "message":
                await self._host.timeline_item_upsert(item)
        after = events[-1]["id"]
        await self._host.sync_state_write(key, {"cursor": after})
        return after

    async def resynchronize(
        self,
        session_id: str | None = None,
        external_session_id: str | None = None,
    ) -> None:
        """Restore active streams or replay a session explicitly into MySQL."""
        if session_id is None:
            self._refresh.set()
        else:
            await self.sync_session_timeline(session_id, external_session_id)

    def _path(self, session_id: str) -> str:
        return "sessions/" + quote(session_id, safe="")

    def _failure(self, exc: Exception) -> RuntimeOperationResult:
        if isinstance(exc, httpx.HTTPStatusError):
            status = exc.response.status_code
            code = {
                403: "agent_platform_auth",
                404: "session_not_found",
                409: "run_conflict",
            }.get(
                status,
                "agent_platform_http",
            )
            try:
                detail = exc.response.json().get("detail")
            except (ValueError, AttributeError):
                detail = None
            return RuntimeOperationResult(
                False,
                code,
                detail
                if isinstance(detail, str) and status < 500
                else f"Agent Platform returned HTTP {status}",
            )
        return RuntimeOperationResult(
            False, "agent_platform_unavailable", "Agent Platform request failed"
        )

    def _state(
        self,
        session_id: str,
        run_id: str,
        stage: str,
        version: int,
        reason: str | None = None,
    ) -> SessionState:
        return SessionState(
            session_id,
            run_id,
            self.identity.runtime,
            STATES.get(stage, "error"),
            status_reason=stage,
            metadata={
                "ap_state": stage,
                "ap_version": version,
                "ap_role": self._role,
                "ap_reason": reason,
            },
            runtime_id=self.identity.runtime_id,
        )

    def _capabilities(self, session_id: str | None) -> RuntimeCapabilitySet:
        scope = "session" if session_id is not None else "runtime"
        return RuntimeCapabilitySet(
            self.identity.runtime,
            1,
            tuple(
                RuntimeCapability(
                    capability,
                    scope,
                    self.identity.runtime,
                    session_id=session_id,
                    runtime_id=self.identity.runtime_id,
                )
                for capability in CAPABILITIES
            ),
            session_id=session_id,
            runtime_id=self.identity.runtime_id,
        )

    async def get_runtime_capabilities(self) -> RuntimeCapabilitySet:
        """Return implemented runtime operations."""
        return self._capabilities(None)

    async def get_session_capabilities(
        self,
        session_id: str,
        external_session_id: str | None = None,
    ) -> RuntimeCapabilitySet:
        """Return implemented session operations."""
        return self._capabilities(session_id)

    async def create_and_start_session(
        self,
        session_id: str,
        content: str,
        title: str | None = None,
        cwd: str | None = None,
        selections: Mapping[str, str | None] | None = None,
        attachments: tuple[RuntimeAttachment, ...] = (),
        client_message_id: str | None = None,
        runtime_options: Mapping[str, Any] | None = None,
    ) -> RuntimeOperationResult:
        """Create one durable run for a control-plane session and invoke its workers."""
        if (
            not cwd
            or not content.strip()
            or attachments
            or selections
        ):
            return RuntimeOperationResult(
                False,
                "unsupported_input",
                "Agent Platform requires a project directory and a text request",
            )
        values = self._config.values
        body = {
            **{
                key: values[key]
                for key in ("profile", "scenario", "budget_per_request")
                if key in values
            },
            "namespace": self._namespace,
            "session_id": session_id,
            "role": self._role,
            "repo": _workspace(cwd, bool(values["wsl_paths"])),
            "request": content,
            "title": title,
            "client_message_id": client_message_id,
        }
        try:
            body.update(workflow_options(runtime_options or {}, values))
        except ValueError as exc:
            return RuntimeOperationResult(False, "invalid_workflow", str(exc))
        try:
            run = await self._request("POST", "sessions", body=body)
        except (httpx.HTTPError, ValueError) as exc:
            self._refresh.set()
            return self._failure(exc)
        self._track(run)
        return RuntimeOperationResult(
            result={
                "sessionId": session_id,
                "externalSessionId": run["id"],
                "cwd": cwd,
                "title": run["title"],
            }
        )

    async def _run(
        self, session_id: str, external_session_id: str | None = None
    ) -> dict[str, Any]:
        run = await self._request("GET", self._path(session_id))
        if external_session_id is not None and external_session_id != run["id"]:
            raise ValueError("Agent Platform run does not match the session binding")
        return run

    async def _decision(
        self,
        session_id: str,
        action: str,
        note: str,
        operation_id: str,
        *,
        version: int | None = None,
        client_message_id: str | None = None,
    ) -> RuntimeOperationResult:
        try:
            run = await self._request(
                "POST",
                self._path(session_id) + "/decision",
                body={
                    "action": action,
                    "note": note,
                    "operation_id": operation_id,
                    "version": version,
                    "client_message_id": client_message_id,
                },
            )
        except (httpx.HTTPError, ValueError) as exc:
            return self._failure(exc)
        return RuntimeOperationResult(
            result={
                "sessionId": session_id,
                "externalSessionId": run["id"],
                "apState": run["state"],
            }
        )

    async def start_turn(
        self,
        session_id: str,
        external_session_id: str | None,
        content: str,
        selections: Mapping[str, str | None] | None = None,
        attachments: tuple[RuntimeAttachment, ...] = (),
        client_message_id: str | None = None,
        cwd: str | None = None,
    ) -> RuntimeOperationResult:
        """Pass a clarification to a paused workflow and invoke its interrupted stage."""
        if attachments or selections or not content.strip():
            return RuntimeOperationResult(
                False, "unsupported_input", "Send a text clarification"
            )
        try:
            run = await self._run(session_id, external_session_id)
        except (httpx.HTTPError, ValueError) as exc:
            return self._failure(exc)
        operation = _digest("message", client_message_id or uuid4().hex)
        return await self._decision(
            session_id,
            "resume",
            content,
            operation,
            version=run["version"],
            client_message_id=client_message_id,
        )

    async def interrupt_session(
        self,
        session_id: str,
        reason: str | None = None,
    ) -> RuntimeOperationResult:
        """Abort the persisted workflow and cancel its active worker."""
        note = reason or "Interrupted from the control plane"
        return await self._decision(session_id, "abort", note, _digest("abort", note))

    async def respond_interaction(
        self,
        session_id: str,
        notice_id: str,
        action_id: str,
        input_data: Mapping[str, Any] | None = None,
    ) -> RuntimeOperationResult:
        """Resume or abort a specific human checkpoint."""
        match = re.fullmatch(r"ap-hitl-(\d+)", notice_id)
        note = (input_data or {}).get("note", "")
        if (
            not match
            or action_id not in {"resume", "abort"}
            or not isinstance(note, str)
        ):
            return RuntimeOperationResult(
                False, "invalid_interaction", "Invalid Agent Platform decision"
            )
        return await self._decision(
            session_id,
            action_id,
            note,
            _digest(notice_id, action_id, note),
            version=int(match[1]),
        )

    async def get_session_state(
        self,
        session_id: str,
        external_session_id: str | None = None,
    ) -> SessionState | None:
        """Read the current workflow state while preserving the original stage."""
        try:
            run = await self._run(session_id, external_session_id)
        except httpx.HTTPStatusError as exc:
            if exc.response.status_code == 404:
                return None
            raise
        return self._state(
            session_id, run["id"], run["state"], run["version"], run["reason"]
        )

    def _notice(self, state: SessionState, status: str = "open") -> SessionNotice:
        return SessionNotice(
            f"ap-hitl-{state.metadata['ap_version']}",
            state.session_id,
            self.identity.runtime,
            "interaction",
            "Agent Platform requires input",
            message=state.metadata["ap_reason"],
            status=status,
            interaction_type="approval",
            response_required=status == "open",
            actions=(
                {"actionId": "resume", "label": "Resume", "input": {"type": "object"}},
                {"actionId": "abort", "label": "Abort"},
            ),
            source={"sessionId": state.external_session_id},
            runtime_id=self.identity.runtime_id,
        )

    async def get_session_notices(
        self,
        session_id: str,
        external_session_id: str | None = None,
    ) -> tuple[SessionNotice, ...]:
        """Expose the active HITL checkpoint as a Runtime Protocol notice."""
        state = await self.get_session_state(session_id, external_session_id)
        return (
            (self._notice(state),)
            if state and state.status == "waiting_approval"
            else ()
        )

    async def list_sessions(
        self,
        limit: int = 100,
        cursor: str | None = None,
        force: bool = False,
    ) -> tuple[SessionMeta, ...]:
        """Discover sessions owned by this Connector and runtime instance."""
        page = await self._request(
            "GET",
            "sessions",
            params={
                "after": int(cursor or "0"),
                "limit": max(1, min(200, limit)),
            },
        )
        return tuple(
            SessionMeta(
                run["session_id"],
                run["id"],
                self.identity.runtime,
                run["title"],
                None,
                datetime.fromtimestamp(run["started"], UTC).isoformat(),
                metadata={"ap_role": self._role},
                runtime_id=self.identity.runtime_id,
            )
            for run in page["items"]
        )

    def _item(self, session_id: str, event: dict[str, Any]) -> RuntimeTimelineItem:
        kind, seq, rid = event["kind"], event["id"], event["run_id"]
        message = event.get("message")
        stage = event.get("target") or event.get("state")
        content = {
            "text": str(message or stage or kind),
            "agentPlatform": {
                k: v
                for k, v in event.items()
                if k not in {"message", "client_message_id"}
            },
        }
        role = (
            ("user" if kind in {"run_created", "human_message"} else "assistant")
            if message
            else None
        )
        item_type = "message" if message else "system"
        return RuntimeTimelineItem(
            f"ap-{seq}",
            session_id,
            item_type,
            "done",
            event["order"],
            timeline_content_hash(item_type, "done", role, content),
            role=role,
            content=content,
            source={
                "runtime": self.identity.runtime,
                "runtimeId": self.identity.runtime_id,
                "sessionId": rid,
                "itemType": kind,
                "event": kind,
                "itemId": f"ap-{seq}",
                "clientMessageId": event.get("client_message_id"),
            },
        )

    async def get_session_snapshot(
        self,
        session_id: str,
        external_session_id: str | None = None,
        limit: int | None = None,
    ) -> RuntimeTimelineSnapshot:
        """Rebuild an ordered timeline from durable SQLite events."""
        run = await self._run(session_id, external_session_id)
        after, items = 0, []
        while limit is None or len(items) < limit:
            count = min(500, limit - len(items)) if limit is not None else 500
            page = await self._request(
                "GET",
                self._path(session_id) + "/events",
                params={
                    "after": after,
                    "limit": count,
                },
            )
            items.extend(self._item(session_id, item) for item in page["items"])
            if page["next"] is None:
                break
            after = page["next"]
        # Active runs append concurrently; snapshots must not truncate live items.
        complete = limit is None and run["state"] in FINISHED
        return RuntimeTimelineSnapshot(
            session_id,
            run["id"],
            self.identity.runtime,
            tuple(items),
            complete=complete,
            runtime_id=self.identity.runtime_id,
        )

    async def sync_session_timeline(
        self,
        session_id: str,
        external_session_id: str | None = None,
    ) -> bool:
        """Publish a replay on demand through the Connector's timeline transport."""
        snapshot = await self.get_session_snapshot(session_id, external_session_id)
        rid = snapshot.external_session_id
        if rid is None:
            return False
        for start in range(0, len(snapshot.items), 32):
            await self._persist_items(
                session_id, rid, snapshot.items[start : start + 32]
            )
        state = await self.get_session_state(session_id, rid)
        if state:
            await self._publish_state(state)
            if state.status == "waiting_approval":
                await self._host.notice_upsert(self._notice(state))
        return True
