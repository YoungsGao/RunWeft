"""Seed identical synthetic Timeline data on a fresh benchmark server."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import secrets
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def seed(origin: str, setup_token: str, sessions: int, items: int, size: int) -> dict:
    http = build_opener(ProxyHandler({}), NoRedirect())

    def call(path, *, body=None, authorization=None):
        headers = {"Authorization": authorization} if authorization else {}
        data = None
        if body is not None:
            headers["Content-Type"] = "application/json"
            data = json.dumps(body).encode()
        request = Request(origin + "/api/v2" + path, data=data, headers=headers)
        try:
            with http.open(request, timeout=30) as reply:
                return json.load(reply)
        except HTTPError as error:
            status = error.code
            error.close()
            raise SystemExit(f"{request.get_method()} {path}: HTTP {status}") from None

    if call("/auth/config").get("needsBootstrap") is not True:
        raise SystemExit("Use a disposable deployment with an empty user database.")
    user = call("/auth/register", body={
        "email": f"bench-{secrets.token_hex(6)}@example.test",
        "displayName": "Benchmark fixture",
        "password": secrets.token_hex(24),
        "setupToken": setup_token,
    })
    user_auth = "Bearer " + user["accessToken"]
    registration = call("/connectors", body={"name": "Benchmark fixture"}, authorization=user_auth)
    connector_id = registration["connector"]["id"]
    credential = registration["connectorToken"]
    device = call("/connector/auth", body={}, authorization=f"Connector {connector_id}:{credential}")
    device_auth = "Bearer " + device["accessToken"]

    def write(notifications):
        result = call("/connector/ingest", body={"notifications": notifications}, authorization=device_auth)
        if result.get("accepted") != len(notifications) or result.get("rejected"):
            codes = [entry.get("code") for entry in result.get("rejected", [])]
            raise SystemExit(f"Fixture ingest did not accept the full batch: {codes}")

    def item(session, native, index):
        identifier = f"bench-msg-{index:04d}"
        text = str(index).rjust(size, "x")
        return {"method": "timeline.itemUpsert", "params": {"sessionId": session, "runtime": "codex", "item": {
            "id": identifier, "sessionId": session, "type": "message", "status": "done",
            "role": "assistant", "content": {"text": text}, "orderSeq": index, "revision": 1,
            "contentHash": hashlib.sha256(text.encode()).hexdigest(),
            "source": {"runtime": "codex", "sessionId": native, "itemId": identifier},
        }}}

    ids = []
    limit = min(items, 50)
    for number in range(sessions):
        session, native = f"bench-session-{number:03d}", f"bench-native-{number:03d}"
        write([{"method": "session.meta.upsert", "params": {
            "sessionId": session, "externalSessionId": native, "runtime": "codex", "runtimeId": "codex",
            "title": "Benchmark fixture", "cwd": "/bench",
        }}])
        for start in range(1, items + 1, 25):
            write([item(session, native, index) for index in range(start, min(start + 25, items + 1))])

        # Read back the complete fixture on both implementations before timing a page.
        page = call(f"/sessions/{session}/timeline?mode=history&beforeOrderSeq={items + 1}&limit={items}",
                    authorization=user_auth)
        rows = page["items"]
        if len(rows) != items or {row["orderSeq"] for row in rows} != set(range(1, items + 1)):
            raise SystemExit(f"{session} has a different Timeline footprint than requested")
        if any(len(row["content"]["text"].encode()) != size for row in rows):
            raise SystemExit(f"{session} has a different payload size than requested")
        ids.append(session)
    return {"origin": origin, "token": user["accessToken"], "sessionIds": ids,
            "fixtureItems": items, "textBytes": size, "pageSize": limit}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--origin", required=True)
    parser.add_argument("--setup-file", type=Path, required=True)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--sessions", type=int, default=20, choices=range(1, 51), metavar="1..50")
    parser.add_argument("--items", type=int, default=100, choices=range(1, 201), metavar="1..200")
    parser.add_argument("--text-bytes", type=int, default=1024, choices=range(16, 4097), metavar="16..4096")
    args = parser.parse_args()
    url = urlsplit(args.origin)
    if (url.scheme not in ("http", "https") or not url.hostname or url.username or url.password
            or url.path not in ("", "/") or url.query or url.fragment):
        parser.error("--origin requires a server origin such as http://127.0.0.1:19080")
    if args.out.exists():
        parser.error("output already exists")
    args.out.parent.mkdir(parents=True, exist_ok=True)
    result = seed(args.origin.rstrip("/"), args.setup_file.read_text(encoding="utf-8-sig").strip(),
                  args.sessions, args.items, args.text_bytes)
    fd = os.open(args.out, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as output:
        json.dump(result, output)
    print(f"Verified {args.sessions} sessions × {args.items} messages of {args.text_bytes} bytes.")


if __name__ == "__main__":
    main()
