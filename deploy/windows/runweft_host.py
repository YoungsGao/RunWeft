"""On-demand Windows executor for a remote RunWeft server. Keep credentials outside the checkout."""
import json
import os
from pathlib import Path
import socket
import subprocess
import time
import traceback

root = Path(__file__).resolve().parent
config = json.loads((root / "host.json").read_text(encoding="utf-8-sig"))
logs = root / "logs"
secrets = root / "secrets"
children = {}


def listening(port):
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=1):
            return True
    except OSError:
        return False


def maintain(name, args, **env):
    if name in children and children[name].poll() is None:
        return
    log = logs / f"{name}.log"
    if log.exists() and log.stat().st_size > 4_000_000:
        log.replace(log.with_suffix(".previous.log"))
    with log.open("ab") as output:
        children[name] = subprocess.Popen(
            args, env={**os.environ, **env}, cwd=root,
            stdin=subprocess.DEVNULL, stdout=output, stderr=subprocess.STDOUT,
            creationflags=subprocess.CREATE_NO_WINDOW,
        )
        (root / f"{name}.pid").write_text(str(children[name].pid))


def check():
    target = root.parent / "cpu"
    if not listening(18091):
        maintain("private-ssh", [
            str(Path(os.environ["SystemRoot"]) / "System32" / "OpenSSH" / "ssh.exe"),
            "-N", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
            "-o", "ExitOnForwardFailure=yes", "-o", "ConnectTimeout=25",
            "-o", "ServerAliveInterval=25", "-o", "ServerAliveCountMax=3",
            "-L", "127.0.0.1:18091:127.0.0.1:18090", config["privateServer"],
        ])
    codex = config.get("codex")
    if codex and not listening(39121):
        maintain("codex-owner", [
            codex, "app-server", "--listen", "ws://127.0.0.1:39121",
            "--ws-auth", "capability-token", "--ws-token-file", secrets / "codex",
        ])

    # Never present pairing credentials through an unrelated listener.
    tunnel = children.get("private-ssh")
    if tunnel is None or tunnel.poll() is not None or not listening(18091):
        return
    if (target / "connector.json").is_file():
        env = {"AGENT_CONNECTOR_DATA_DIR": str(target / "agent-data")}
        if codex:
            env["RUNWEFT_CODEX_OWNER_TOKEN_FILE"] = str(secrets / "codex")
        maintain("connector", [config["cli"], "start"],
                 AGENT_CONNECTOR_CONFIG=str(target / "connector.json"),
                 RUNWEFT_CODEX_NATIVE_QUEUE="1", PYTHONUTF8="1", **env)


if __name__ == "__main__":
    import msvcrt
    logs.mkdir(exist_ok=True)

    with (root / "host.lock").open("a+b") as lock:
        lock.seek(0)
        msvcrt.locking(lock.fileno(), msvcrt.LK_NBLCK, 1)
        (root / "host.pid").write_text(str(os.getpid()))
        while True:
            try:
                check()
            except Exception:
                with (logs / "host.log").open("a") as out:
                    traceback.print_exc(file=out)
            time.sleep(5)
