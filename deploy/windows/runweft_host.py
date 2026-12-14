"""Local single-user workstation supervisor. Keep credentials outside the checkout."""
import json
import os
from pathlib import Path
import socket
import subprocess
import time
import traceback
import msvcrt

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
    if not listening(33190):
        maintain("database", [config["mysqld"], f"--defaults-file={root / 'my.ini'}"])
    elif not listening(18090):
        maintain("server", [root / "agents-server.exe"],
                 AA_LISTEN="127.0.0.1:18090", AA_SECRET_FILE=str(secrets / "server"),
                 AA_SETUP_TOKEN_FILE=str(secrets / "setup"), AA_MYSQL_ADDRESS="127.0.0.1:33190",
                 AA_MYSQL_USER="runweft", AA_MYSQL_DATABASE="runweft",
                 AA_MYSQL_PASSWORD_FILE=str(secrets / "db"), AA_REGISTRATION_OPEN="false",
                 AA_FILES_DIR=str(root / "files"), AA_WEB_DIR=str(root / "web"), GIN_MODE="release")
    if config.get("codex") and not listening(39121):
        maintain("codex-owner", [
            config["codex"], "app-server", "--listen", "ws://127.0.0.1:39121",
            "--ws-auth", "capability-token", "--ws-token-file", secrets / "codex",
        ])
    if not listening(38012):
        maintain("platform", ["wsl.exe", "-d", config["distro"], "-u", config["user"],
                             "--", config["ap_python"], config["ap_launcher"]])
    if (root / "connector.json").is_file() and listening(18090) and listening(38012):
        maintain("connector", [config["cli"], "start"],
                 AGENT_CONNECTOR_CONFIG=str(root / "connector.json"),
                 AGENT_PLATFORM_API_KEY=(secrets / "api").read_text().strip(),
                 RUNWEFT_CODEX_OWNER_TOKEN_FILE=str(secrets / "codex"),
                 RUNWEFT_CODEX_NATIVE_QUEUE="1", PYTHONUTF8="1")


if __name__ == "__main__":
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
