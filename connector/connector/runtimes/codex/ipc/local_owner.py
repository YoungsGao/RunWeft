"""Address an opted-in local Codex app-server without resuming or stealing a thread."""
from __future__ import annotations

import asyncio
import json
import os
from pathlib import Path
from typing import Any
from uuid import uuid4

from websockets.asyncio.client import connect

from connector.runtime_protocol import RuntimeOperationResult

ENDPOINT = "ws://127.0.0.1:39121"


async def _rpc(ws: Any, method: str, params: dict[str, Any]) -> dict[str, Any]:
    key = uuid4().hex
    await ws.send(json.dumps({"id": key, "method": method, "params": params}))
    while True:
        reply = json.loads(await ws.recv())
        if reply.get("id") != key:
            continue
        if "error" in reply or not isinstance(reply.get("result"), dict):
            raise RuntimeError(f"Codex rejected {method}")
        return reply["result"]


async def _owns(ws: Any, thread_id: str) -> bool:
    params = {}
    seen = set()
    while True:
        page = await _rpc(ws, "thread/loaded/list", params)
        if thread_id in page.get("data", []):
            return True
        cursor = page.get("nextCursor")
        if not cursor or cursor in seen:
            return False
        seen.add(cursor)
        params = {"cursor": cursor}


async def control(
    thread_id: str, *, turn_id: str | None = None, text: str | None = None,
    message_id: str | None = None, probe: bool = False,
) -> RuntimeOperationResult | None:
    """Return None only before any mutation, and never retry an uncertain write."""
    path = os.getenv("RUNWEFT_CODEX_OWNER_TOKEN_FILE")
    if not path or not thread_id or not (turn_id or text or probe):
        return None
    attempted = False
    try:
        token = Path(path).read_text(encoding="ascii").strip()
        if len(token) < 32:
            return None
        async with asyncio.timeout(8), connect(
            ENDPOINT, proxy=None, open_timeout=1, close_timeout=0.3,
            additional_headers={"Authorization": "Bearer " + token},
        ) as ws:
            await _rpc(ws, "initialize", {
                "clientInfo": {"name": "runweft", "version": "1"},
                "capabilities": {"experimentalApi": True},
            })
            if not await _owns(ws, thread_id):
                return None
            target = {"threadId": thread_id, "limit": 1}
            turns = (await _rpc(ws, "thread/turns/list", target))["data"]
            current = turns[0] if turns else {}
            active = current.get("status") == "inProgress"
            if turn_id:
                if current.get("id") != turn_id or not active:
                    return RuntimeOperationResult(False, "turn_changed", "回合已经变化，请刷新后再操作。")
                if probe:
                    return RuntimeOperationResult(result={"turnId": turn_id})
                attempted = True
                await _rpc(ws, "turn/interrupt", {"threadId": thread_id, "turnId": turn_id})
                for _ in range(20):
                    latest = (await _rpc(ws, "thread/turns/list", target))["data"]
                    if latest and latest[0]["id"] == turn_id and latest[0]["status"] == "interrupted":
                        return RuntimeOperationResult(result={
                            "interrupted": True, "turnId": turn_id, "externalSessionId": thread_id,
                        })
                    await asyncio.sleep(0.1)
                raise RuntimeError("interrupt not confirmed")
            if probe:
                return RuntimeOperationResult(not active, result={"owner": True})
            if active:
                return RuntimeOperationResult(False, "session_busy", "本地回合已开始，请排队发送。")
            attempted = True
            result = await _rpc(ws, "turn/start", {
                "threadId": thread_id,
                "input": [{"type": "text", "text": text, "text_elements": []}],
                "clientUserMessageId": message_id or uuid4().hex,
            })
            return RuntimeOperationResult(result={
                "turnId": result["turn"]["id"], "externalSessionId": thread_id,
                "transport": "codex.local_owner",
            })
    except Exception:  # noqa: BLE001 - a transport failure after sending is ambiguous
        if attempted:
            return RuntimeOperationResult(False, "outcome_unknown", "本地 Codex 未确认操作，请先核对会话。")
        return None
