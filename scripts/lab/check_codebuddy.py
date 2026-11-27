"""Check CodeBuddy's ACP entry using the pinned Agents Anywhere Connector."""

import argparse
import asyncio
import sys
from pathlib import Path
from tempfile import TemporaryDirectory


async def check(cli_path):
    try:
        from connector.runtimes.acp.domain.definitions import AcpError
        from connector.runtimes.acp.infrastructure.acp.client import AgentClient
        from connector.runtimes.acp.infrastructure.launch import local_launch
        from connector.runtimes.providers import default_runtime_providers
    except ImportError:
        print("Run this script in the pinned Agents Anywhere Connector's Python environment.", file=sys.stderr)
        return 1

    provider = next((item for item in default_runtime_providers() if item.runtime_type == "codebuddy"), None)
    if provider is None:
        print("This Connector has no CodeBuddy provider. Use the version pinned in docs/prd/spec.md.", file=sys.stderr)
        return 1

    async def ignore_update(*_):
        pass

    async def cancel_interaction(*_):
        return {"outcome": {"outcome": "cancelled"}}

    values = {"cliPath": str(cli_path.resolve())} if cli_path is not None else {}
    stage = "CLI launch preflight"
    try:
        launch = await asyncio.to_thread(local_launch, provider.definition, values)
        print(f"CLI launch preflight passed ({launch.release_id}).", flush=True)
        with TemporaryDirectory(prefix="aa-codebuddy-acp-") as directory:
            workspace = str(Path(directory).resolve())
            client = AgentClient(ignore_update, cancel_interaction)
            try:
                stage = "ACP initialize"
                await asyncio.wait_for(client.start(launch, workspace), timeout=40)
                print("ACP initialize passed.", flush=True)
                stage = "ACP session/new"
                await asyncio.wait_for(client.open_session(workspace), timeout=45)
                print("ACP session/new passed. Try a test message in Agents Anywhere.")
            finally:
                await client.close()
    except AcpError as error:
        if error.code == "agent_authentication_required":
            print("CodeBuddy needs a local CLI login. Run codebuddy, sign in, and retry.", file=sys.stderr)
            return 2
        print(f"{stage} failed ({error.code}): {error}", file=sys.stderr)
        return 1
    except TimeoutError:
        print(f"{stage} timed out.", file=sys.stderr)
        return 1
    return 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cli-path", type=Path, help="path to CodeBuddy's executable or npm shim")
    args = parser.parse_args()
    return asyncio.run(check(args.cli_path))


if __name__ == "__main__":
    raise SystemExit(main())
