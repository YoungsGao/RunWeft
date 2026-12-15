"""Smoke a disposable Go deployment with real HTTP, WebSocket and the frozen schemas."""

import argparse
import hashlib
import json
import os
import secrets
import ssl
import time
from datetime import datetime, timezone
from pathlib import Path
from urllib.error import HTTPError
from urllib.parse import urlencode
from urllib.request import HTTPSHandler, ProxyHandler, Request, build_opener

from jsonschema import Draft202012Validator, FormatChecker
from websockets.sync.client import connect

PREFIX = "/api/v2"
DATA = b"agents-anywhere-go restoration check\n"


class API:
    def __init__(self, origin, ca):
        self.origin = origin.rstrip("/")
        self.tls = ssl.create_default_context(cafile=str(ca)) if ca else ssl.create_default_context()
        self.http = build_opener(ProxyHandler({}), HTTPSHandler(context=self.tls))

    def call(self, method, path, token=None, value=None, data=None, headers=None, want=200, raw=False):
        headers = dict(headers or {})
        if token:
            headers["Authorization"] = "Bearer " + token
        if value is not None:
            data = json.dumps(value).encode()
            headers["Content-Type"] = "application/json"
        request = Request(self.origin + PREFIX + path, data=data, headers=headers, method=method)
        try:
            with self.http.open(request, timeout=10) as response:
                body, status = response.read(), response.status
                assert response.headers.get("X-Request-ID", "").startswith("req_"), path
        except HTTPError as response:
            status = response.code
            response.close()
            body = b""
        assert status == want, f"{method} {path}: expected HTTP {want}, got {status}"
        return body if raw else json.loads(body) if body else None

    def socket(self, path, ticket=None, headers=None):
        origin = self.origin.replace("https:", "wss:", 1).replace("http:", "ws:", 1)
        url = origin + PREFIX + path
        if ticket:
            url += "?" + urlencode({"ticket": ticket})
        return connect(url, origin=self.origin, proxy=None, additional_headers=headers,
                       ssl=self.tls if url.startswith("wss:") else None, open_timeout=8)


def validate(contracts, schema_name, result):
    schema = contracts / "protocol" / "1.0" / "schemas" / f"{schema_name}.schema.json"
    validator = Draft202012Validator(json.loads(schema.read_text(encoding="utf-8")), format_checker=FormatChecker())
    error = next(validator.iter_errors(result), None)
    if error:
        # JSON Schema's formatted exception can print response data.
        raise AssertionError(f"{schema_name} violates {list(error.absolute_path)}: {error.validator}")


def enroll(api, args):
    password = secrets.token_hex(24)
    creds = {"email": f"lab-{secrets.token_hex(8)}@example.test", "password": password, "displayName": "Lab test"}
    admin = api.call("POST", "/auth/register", value={**creds, "setupToken": args.setup_file.read_text().strip()})
    token = admin["accessToken"]
    issued = api.call("POST", "/connectors", token, {"name": "Lab connector"})
    connector, long_token = issued["connector"]["id"], issued["connectorToken"]
    device = api.call("POST", "/connector/auth", headers={"Authorization": f"Connector {connector}:{long_token}"})["accessToken"]
    session = "lab-" + secrets.token_hex(8)
    meta = {"sessionId": session, "runtime": "codex", "runtimeId": "codex",
            "externalSessionId": "native-" + session, "title": "Lab fixture", "cwd": "/workspace"}
    item = {"id": "quality-item", "sessionId": session, "type": "message", "status": "done",
            "role": "assistant", "content": {"text": "portable restore check"}, "orderSeq": 1,
            "revision": 1, "contentHash": hashlib.sha256(b"portable restore check").hexdigest(),
            "source": {"runtime": "codex", "itemId": "quality-item"}}
    notifications = [{"method": "session.meta.upsert", "params": meta},
                     {"method": "timeline.itemUpsert", "params": {"sessionId": session, "item": item}}]
    batch = {"notifications": notifications}
    assert api.call("POST", "/connector/ingest", device, batch)["accepted"] == 2
    before = api.call("GET", f"/sessions/{session}/timeline", token)
    assert api.call("POST", "/connector/ingest", device, batch)["accepted"] == 2
    after = api.call("GET", f"/sessions/{session}/timeline", token)
    assert len(before["items"]) == len(after["items"]) == 1 and before["nextSeq"] == after["nextSeq"]
    boundary = "lab-" + secrets.token_hex(16)
    body = f'--{boundary}\r\nContent-Disposition: form-data; name="files"; filename="lab.txt"\r\n\r\n'.encode()
    body += DATA + f"\r\n--{boundary}--\r\n".encode()
    uploaded = api.call("POST", f"/sessions/{session}/attachments", token,
                        data=body, headers={"Content-Type": "multipart/form-data; boundary=" + boundary})
    state = {"credentials": creds, "connectorId": connector, "connectorToken": long_token,
             "sessionId": session, "fileId": uploaded["attachments"][0]["fileId"], "savedAt": datetime.now(timezone.utc).isoformat()}
    fd = os.open(args.state, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as output:
        json.dump(state, output)
    return state


def prove(api, state, args):
    live = api.call("GET", "/health/live")
    ready = api.call("GET", "/health/ready")
    assert live["status"] == "ok" and ready["status"] == "ready"
    assert ready["checks"]["database"]["status"] == "ok"
    assert ready["checks"]["redis"]["status"] == ("ok" if args.expect_redis else "not_configured")
    token = api.call("POST", "/auth/login", value=state["credentials"])["accessToken"]
    connector, session, file_id = (state[name] for name in ("connectorId", "sessionId", "fileId"))
    auth = {"Authorization": f"Connector {connector}:{state['connectorToken']}"}
    device = api.call("POST", "/connector/auth", headers=auth)["accessToken"]
    with api.socket("/connector/ws", headers={"Authorization": "Bearer " + device}) as ws:
        assert ws.response.headers.get("X-Request-ID", "").startswith("req_")
        rpc = json.loads(ws.recv(timeout=8))
        assert rpc["type"] == "request" and rpc["method"] == "connector.deviceSettings.apply"
        ws.send(json.dumps({"type": "response", "id": rpc["id"], "ok": True, "result": {"applied": True}}))
    data = api.call("GET", f"/connector/sessions/{session}/attachments/{file_id}/content", device, raw=True)
    assert data == DATA and api.call("GET", f"/connectors/{connector}", token)["connector"]["id"] == connector
    metadata = api.call("GET", "/.well-known/oauth-authorization-server")
    assert metadata["issuer"] == api.origin
    if args.edge_limit:
        api.call("POST", "/health", data=b"", headers={"Content-Length":str(138412033)}, want=413)
    snapshot = api.call("GET", f"/sessions/{session}/snapshot", token)
    assert snapshot["timeline"]["items"][0]["id"] == "quality-item"
    recovery = api.call("GET", f"/sessions/{session}/events?after=seq:0", token)
    ticket = api.call("POST", "/ws-ticket", token, {"clientId": "lab", "scope": {"sessionId": session}})
    for schema, result in [("session-snapshot-response", snapshot), ("event-recovery-response", recovery),
                           ("ws-ticket-response", ticket), ("goal-state", api.call("GET", f"/sessions/{session}/goal", token))]:
        validate(args.contracts, schema, result)
    with api.socket(f"/sessions/{session}/ws", ticket["ticket"]) as ws:
        assert ws.response.headers.get("X-Request-ID", "").startswith("req_")
        subscribed = json.loads(ws.recv(timeout=8))
        assert subscribed["type"] == "session.subscribed"
        if args.keepalive:
            deadline = time.monotonic() + 95
            keepalives = 0
            while keepalives < 5:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise RuntimeError("WebSocket keepalives missing")
                if json.loads(ws.recv(timeout=remaining))["type"] == "keepalive":
                    keepalives += 1
    print("Health, attachment bytes, binding, OAuth origin, WebSocket and four frozen schemas passed.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["seed", "check"])
    parser.add_argument("--origin", required=True)
    parser.add_argument("--state", type=Path, required=True)
    parser.add_argument("--contracts", type=Path, required=True)
    parser.add_argument("--setup-file", type=Path)
    parser.add_argument("--ca", type=Path)
    parser.add_argument("--keepalive", action="store_true")
    parser.add_argument("--edge-limit", action="store_true")
    parser.add_argument("--expect-redis", action="store_true", help="Require Redis on an explicitly enabled deployment")
    args = parser.parse_args()
    if args.action == "seed" and not args.setup_file:
        parser.error("seed requires --setup-file")
    api = API(args.origin, args.ca)
    state = enroll(api, args) if args.action == "seed" else json.loads(args.state.read_text(encoding="utf-8"))
    prove(api, state, args)


if __name__ == "__main__":
    main()
