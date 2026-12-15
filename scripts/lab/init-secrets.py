import argparse
import os
import secrets
from pathlib import Path
from urllib.parse import quote


def create_secret(target, value):
    try:
        # Compose bind-mounts local secret files. The app runs as UID 65532.
        # Restrict access to the parent directory at the host.
        descriptor = os.open(target, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o444)
    except FileExistsError:
        print(f"Kept {target}")
        return
    with os.fdopen(descriptor, "w", encoding="ascii", newline="\n") as output:
        output.write(value + "\n")
    target.chmod(0o444)
    print(f"Created {target}")


def main():
    parser = argparse.ArgumentParser(description="Create local Compose secrets without printing them.")
    parser.add_argument("--directory", type=Path, default=Path(".secrets"))
    parser.add_argument("--rabbitmq", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    args.directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    for name in ("aa_secret", "mysql_password", "mysql_root_password", "setup_token"):
        create_secret(args.directory / name, secrets.token_hex(32))
    # Always provision the broker. Accept --rabbitmq for older install scripts.
    password = args.directory / "rabbitmq_password"
    create_secret(password, secrets.token_hex(32))
    encoded = quote(password.read_bytes().rstrip(b"\n"), safe="")
    create_secret(args.directory / "rabbitmq_url", f"amqp://agents:{encoded}@rabbitmq:5672/")


if __name__ == "__main__":
    main()
