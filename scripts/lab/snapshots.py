import argparse
import hashlib
import json
import os
import re
import subprocess
import tarfile
from datetime import datetime, timezone
from pathlib import Path, PurePosixPath

ROOT = Path(__file__).resolve().parents[2]
BASE_FILES = {"mysql.sql", "schema.txt", "files.tar"}
STATE_ARCHIVES = {"connector": "connector.tar", "dsh": "dsh.tar"}
IGNORED_STATE = {"connector-venv", "logs", "__pycache__"}


def sha256(path):
    with path.open("rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest()


def archive_state(source, archive):
    source = source.resolve(strict=True)
    if not source.is_dir() or not any(source.iterdir()):
        raise ValueError(f"State directory is empty or unavailable: {source}")
    if archive.resolve().is_relative_to(source):
        raise ValueError("Write snapshots outside the Connector and DSH state directories.")

    def include(item):
        path = PurePosixPath(item.name)
        if any(part in IGNORED_STATE for part in path.parts):
            return None
        if path.parts == ("dsh-bridge", "connector.json"):
            return None
        if not (item.isfile() or item.isdir()):
            raise ValueError(f"Unsupported state archive member: {item.name}")
        return item

    with tarfile.open(archive, "x") as output:
        output.add(source, arcname=".", filter=include)


def archive_members(archive):
    with tarfile.open(archive, "r:") as source:
        seen = set()
        for item in source:
            name = PurePosixPath(item.name)
            if (name.is_absolute() or ".." in name.parts or "\\" in item.name or ":" in item.name
                    or name in seen or not (item.isfile() or item.isdir())):
                raise ValueError(f"Unsafe entry in {archive.name}: {item.name}")
            seen.add(name)


def check_version(directory):
    versions = (directory / "schema.txt").read_text(encoding="utf-8").splitlines()
    if not versions or versions != sorted(set(versions)) or any(
        not re.fullmatch(r"[0-9]{3}_[a-z0-9_]+[.]sql", entry) for entry in versions
    ):
        raise ValueError("The MySQL schema list is invalid.")
    return versions[-1]


def write_manifest(directory, project):
    names = BASE_FILES | {name for name in STATE_ARCHIVES.values() if (directory / name).exists()}
    for name in names:
        if name.endswith(".tar"):
            archive_members(directory / name)
    manifest = {
        "format": "agents-anywhere-go/mysql-v1",
        "createdAt": datetime.now(timezone.utc).isoformat(),
        "sourceProject": project,
        "schemaVersion": check_version(directory),
        "sha256": {name: sha256(directory / name) for name in sorted(names)},
    }
    with (directory / "manifest.json").open("x", encoding="utf-8") as output:
        json.dump(manifest, output, indent=2)
        output.write("\n")
    return manifest


def verify_snapshot(directory):
    manifest = json.loads((directory / "manifest.json").read_text(encoding="utf-8"))
    if manifest.get("format") != "agents-anywhere-go/mysql-v1":
        raise ValueError("Expected an Agents Anywhere Go MySQL snapshot.")
    hashes = manifest["sha256"]
    if not BASE_FILES <= hashes.keys() <= BASE_FILES | set(STATE_ARCHIVES.values()):
        raise ValueError("The snapshot file list is invalid.")
    for name, expected in hashes.items():
        path = directory / name
        if path.is_symlink() or sha256(path) != expected:
            raise ValueError(f"Checksum mismatch: {name}")
        if name.endswith(".tar"):
            archive_members(path)
    if manifest["schemaVersion"] != check_version(directory):
        raise ValueError("Schema version does not match the manifest.")
    return manifest


def require_empty(destination):
    if destination and (destination.is_symlink() or (
        destination.exists() and (not destination.is_dir() or any(destination.iterdir()))
    )):
        raise ValueError(f"Restore destination must be a new or empty directory: {destination}")


def restore_state(archive, destination):
    require_empty(destination)
    archive_members(archive)
    destination.mkdir(parents=True, exist_ok=True, mode=0o700)
    with tarfile.open(archive, "r:") as source:
        source.extractall(destination, filter="data")


class Compose:
    def __init__(self, project, extra_files, snapshot):
        self.project = project
        self.command = ["docker", "compose", "--project-name", project, "-f", str(ROOT / "compose.yaml")]
        for item in extra_files:
            self.command.extend(["-f", str(item.resolve())])
        self.environment = {**os.environ, "AA_BACKUP_DIR": str(snapshot),
                            "AA_BACKUP_UID": str(getattr(os, "getuid", lambda: 0)()),
                            "AA_BACKUP_GID": str(getattr(os, "getgid", lambda: 0)())}

    def run(self, *args, capture=False, maintenance=False):
        command = list(self.command)
        if maintenance:
            command.extend(["-f", str(ROOT / "compose.maintenance.yaml")])
        result = subprocess.run(command + list(args), cwd=ROOT, env=self.environment, check=True,
                                text=True, stdout=subprocess.PIPE if capture else None)
        return result.stdout.strip() if capture else None

    def running(self, service):
        return bool(self.run("ps", "--status", "running", "-q", service, capture=True))

    def data_tools(self, action):
        self.run("run", "--no-deps", "--rm", "-T", "data-tools", action, maintenance=True)


def backup(args, compose):
    if not compose.running("mysql"):
        raise ValueError("Start MySQL for the source project before taking a snapshot.")
    args.snapshot.mkdir(mode=0o700)
    restart = compose.running("server")
    if restart:
        compose.run("stop", "server")
    try:
        compose.data_tools("backup")
        for kind, name in STATE_ARCHIVES.items():
            source = getattr(args, kind)
            if source:
                archive_state(source, args.snapshot / name)
        manifest = write_manifest(args.snapshot, compose.project)
        print(f"Snapshot verified. Go schema {manifest['schemaVersion']}.")
    finally:
        if restart:
            compose.run("start", "server")


def restore(args, compose):
    manifest = verify_snapshot(args.snapshot)
    if compose.project == manifest["sourceProject"] or compose.running("server"):
        raise ValueError("Use a separate project with the Go Server stopped.")
    for kind, name in STATE_ARCHIVES.items():
        destination = getattr(args, kind)
        if destination and name not in manifest["sha256"]:
            raise ValueError(f"Snapshot has no {kind} archive.")
        require_empty(destination)
    expected = compose.run("run", "--no-deps", "--rm", "-T", "server", "schema-version", capture=True)
    if expected != manifest["schemaVersion"]:
        raise ValueError(f"Image expects {expected}; snapshot contains {manifest['schemaVersion']}.")
    compose.run("up", "-d", "--wait", "mysql", "redis")
    compose.data_tools("restore")
    for kind, name in STATE_ARCHIVES.items():
        destination = getattr(args, kind)
        if destination:
            restore_state(args.snapshot / name, destination)
    print(f"Restored Go schema {expected} into {compose.project}. Start the target after assigning its public origin and original app secret.")


def main():
    cli = argparse.ArgumentParser(description="Snapshot or restore an isolated Agents Anywhere Go lab.")
    cli.add_argument("action", choices=["backup", "verify", "restore"])
    cli.add_argument("snapshot", type=Path)
    cli.add_argument("--project", required=False)
    cli.add_argument("-f", "--compose-file", action="append", type=Path, default=[])
    cli.add_argument("--connector", type=Path)
    cli.add_argument("--dsh", type=Path)
    args = cli.parse_args()
    args.snapshot = args.snapshot.resolve()
    try:
        if args.action == "verify":
            print("Verified Go schema", verify_snapshot(args.snapshot)["schemaVersion"])
            return
        if not args.project:
            cli.error("--project is required for backup and restore")
        compose = Compose(args.project, args.compose_file, args.snapshot)
        (backup if args.action == "backup" else restore)(args, compose)
    except (OSError, ValueError, KeyError, tarfile.TarError, subprocess.CalledProcessError) as exc:
        cli.exit(1, f"Snapshot operation failed: {exc}\n")


if __name__ == "__main__":
    main()
