"""Build one RunWeft GitHub Release component in an isolated staging directory."""

import argparse
import hashlib
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tempfile
import zipfile


ROOT = Path(__file__).resolve().parents[1]
RELEASE = ROOT / "deploy/release"
UPSTREAM = "https://github.com/anywhere-labs/Agents-Anywhere"
UPSTREAM_VERSION = "v2.2.0"
UPSTREAM_COMMIT = "aa12e7a2c181df29c0cf0a88959dccbefef45a92"
CADDY_ASSET = "https://github.com/caddyserver/caddy/releases/download/v2.11.9/caddy_2.11.9_windows_amd64.zip"
CADDY_SHA256 = "ad93112d335ee687100c4c9f11bced16ca590377976b7fe7883882b9e797e472"
UV_VERSION = "0.13.9"
UV_ASSET = f"https://github.com/astral-sh/uv/releases/download/{UV_VERSION}/uv-x86_64-pc-windows-msvc.zip"
UV_SHA256 = "edd61f7f5728a56cc62455386661860bdfc7bab65872f39b0c25bdcc1d8e1beb"


def run(*args, **kwargs):
    subprocess.run(args, check=True, **kwargs)


def download(url: str, target: Path, expected_hash: str | None = None) -> None:
    run("curl", "-fLsS", "--retry", "4", url, "-o", target)
    if expected_hash:
        with target.open("rb") as stream:
            actual_hash = hashlib.file_digest(stream, "sha256").hexdigest()
        if actual_hash != expected_hash:
            raise ValueError(f"SHA-256 mismatch for {target.name}")


def rights(bundle: Path, upstream: Path | None = None) -> None:
    for name in ("LICENSE", "NOTICE"):
        shutil.copy2(ROOT / name, bundle / name)
        if upstream:
            folder = bundle / "LICENSES"
            folder.mkdir(exist_ok=True)
            shutil.copy2(upstream / name, folder / f"Agents-Anywhere-{name}")


def go_build(target: Path, platform: str, arch: str) -> None:
    run(
        "go", "build", "-trimpath", "-buildvcs=false", "-o", target, "./cmd/agents-server",
        cwd=ROOT, env={**os.environ, "CGO_ENABLED": "0", "GOOS": platform, "GOARCH": arch},
    )


def go_licenses(binary: Path, folder: Path) -> None:
    def go_output(*args: str | Path) -> str:
        return subprocess.check_output(["go", *args], cwd=ROOT, text=True).strip()

    cache = Path(go_output("env", "GOMODCACHE"))
    goroot = Path(go_output("env", "GOROOT"))
    folder.mkdir(parents=True, exist_ok=True)
    for name in ("LICENSE", "PATENTS"):
        shutil.copy2(goroot / name, folder / f"Go-{name}")
    for module, version in re.findall(r"^\s*dep\s+(\S+)\s+(\S+)", go_output("version", "-m", binary), re.MULTILINE):
        name = re.sub(r"[A-Z]", lambda match: "!" + match[0].lower(), module) + "@" + version
        source = cache / name
        notices = [
            file for file in source.iterdir()
            if file.is_file() and file.name.upper().startswith(("LICENSE", "COPYING", "NOTICE", "PATENTS", "COPYRIGHT", "THIRD_PARTY"))
        ]
        if not notices:
            raise ValueError(f"No license or notice files found for {module} {version}")
        destination = folder / name
        destination.mkdir(parents=True, exist_ok=True)
        for notice in notices:
            shutil.copy2(notice, destination / notice.name)


def web_export(source: Path, target: Path) -> None:
    if not (source / "index.html").is_file() or not (source / "bootstrap/index.html").is_file():
        raise ValueError(f"Not a complete Web workbench export: {source}")
    shutil.copytree(source, target)


def zip_bundle(bundle: Path, output: Path) -> None:
    with zipfile.ZipFile(output, "w", zipfile.ZIP_DEFLATED, compresslevel=6) as archive:
        for path in sorted(bundle.rglob("*")):
            if path.is_file():
                archive.write(path, path.relative_to(bundle.parent).as_posix())
    with zipfile.ZipFile(output) as archive:
        corrupted = archive.testzip()
        if corrupted:
            raise ValueError(f"Invalid zip entry: {corrupted}")


def linux(args: argparse.Namespace, work: Path) -> None:
    build = work / "docker"
    build.mkdir()
    binary = build / "agents-server"
    go_build(binary, "linux", args.arch)
    web_export(args.web, build / "web")
    shutil.copy2(RELEASE / "Dockerfile", build / "Dockerfile")
    tag = f"runweft:{args.version}"
    run("docker", "build", "--platform", f"linux/{args.arch}", "-t", tag, build)

    bundle = work / f"RunWeft-{args.version}-linux-{args.arch}"
    bundle.mkdir()
    rights(bundle, args.upstream)
    go_licenses(binary, bundle / "LICENSES/go-dependencies")
    for path in ("compose.yaml", "compose.https.yaml", "compose.redis.yaml", "compose.mq.yaml", "deploy/Caddyfile", "scripts/lab/init-secrets.py"):
        target = bundle / path
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(ROOT / path, target)
    for name in ("compose.release.yaml", "install.sh", "runweft.sh"):
        shutil.copy2(RELEASE / name, bundle / name)
    shutil.copy2(ROOT / "docs/deployment/release.md", bundle / "DEPLOYMENT.md")
    (bundle / "VERSION").write_text(args.version + "\n", encoding="ascii")
    (bundle / "ARCHITECTURE").write_text(args.arch + "\n", encoding="ascii")
    run("docker", "save", "--output", bundle / "runweft-image.tar", tag)
    with tarfile.open(args.out / f"{bundle.name}.tar.gz", "w:gz", compresslevel=6) as archive:
        archive.add(bundle, arcname=bundle.name)


def windows(args: argparse.Namespace, work: Path) -> None:
    bundle = work / f"RunWeft-{args.version}-windows-amd64"
    shutil.copytree(ROOT / "deploy/windows", bundle)
    rights(bundle, args.upstream)
    binary = bundle / "agents-server.exe"
    go_build(binary, "windows", "amd64")
    go_licenses(binary, bundle / "LICENSES/go-dependencies")
    web_export(args.web, bundle / "web")
    caddy = work / "caddy.zip"
    download(CADDY_ASSET, caddy, CADDY_SHA256)
    with zipfile.ZipFile(caddy) as archive:
        (bundle / "caddy.exe").write_bytes(archive.read("caddy.exe"))
        (bundle / "LICENSES/Caddy-LICENSE").write_bytes(archive.read("LICENSE"))
    shutil.copy2(ROOT / "docs/deployment/release.md", bundle / "DEPLOYMENT.md")
    zip_bundle(bundle, args.out / f"{bundle.name}.zip")


def workstation(args: argparse.Namespace, work: Path) -> None:
    bundle = work / f"RunWeft-{args.version}-connector"
    shutil.copytree(RELEASE / "workstation", bundle)
    rights(bundle)
    project = bundle / "connector"
    project.mkdir()
    for name in ("pyproject.toml", "uv.lock", "README.md", "UPSTREAM-README.md"):
        shutil.copy2(ROOT / "connector" / name, project / name)
    shutil.copytree(ROOT / "connector/connector", project / "connector", ignore=shutil.ignore_patterns("__pycache__", "*.pyc"))
    shutil.copy2(ROOT / "docs/deployment/release.md", bundle / "DEPLOYMENT.md")
    uv = work / "uv.zip"
    download(UV_ASSET, uv, UV_SHA256)
    (bundle / "bin").mkdir()
    with zipfile.ZipFile(uv) as archive:
        uv_name, = (name for name in archive.namelist() if Path(name).name == "uv.exe")
        (bundle / "bin/uv.exe").write_bytes(archive.read(uv_name))
    (bundle / "LICENSES").mkdir()
    for name in ("LICENSE-APACHE", "LICENSE-MIT"):
        download(f"https://raw.githubusercontent.com/astral-sh/uv/{UV_VERSION}/{name}", bundle / "LICENSES" / f"uv-{name}")
    zip_bundle(bundle, args.out / f"{bundle.name}.zip")


def codebuddy(args: argparse.Namespace, work: Path) -> None:
    folder = work / "codebuddy-desktop"
    shutil.copytree(ROOT / "integrations/codebuddy-desktop", folder, ignore=shutil.ignore_patterns("node_modules", "*.vsix"))
    rights(folder)
    npm = "npm.cmd" if os.name == "nt" else "npm"
    run(npm, "ci", cwd=folder)
    run(npm, "exec", "--yes", "--package=@vscode/vsce@4.1.1", "--", "vsce", "package", "--out", args.out, cwd=folder)
    # The compatibility patch is optional and keeps CodeBuddy's original plugin on the user's machine.
    bundle = work / f"RunWeft-{args.version}-codebuddy-tools"
    bundle.mkdir()
    rights(bundle)
    for name in ("install-native-models.js", "README.md"):
        shutil.copy2(folder / name, bundle / name)
    zip_bundle(bundle, args.out / f"{bundle.name}.zip")


def upstream_clients(args: argparse.Namespace, work: Path) -> None:
    assets = {
        "agents-anywhere-2.2.0-release.apk": "2d08c48e182ab196b7f4d19de48d06e8e94163f6d9ad6efdd5af20dd9f45e8e5",
        "Agents.Anywhere-2.2.0-universal.dmg": "5421b6d91dcefdd792518982194715275a923d9ad75cf53118c47ca3f1f93293",
        "Agents.Anywhere.Setup.2.2.0.exe": "788e7f1d79398212796d56b21fb1309af018121157a94c658da3bf64ab2038af",
    }
    for name, digest in assets.items():
        download(f"{UPSTREAM}/releases/download/{UPSTREAM_VERSION}/{name}", args.out / name, digest)
    parts = [f"Unmodified Agents Anywhere client installers from {UPSTREAM}/releases/tag/{UPSTREAM_VERSION}",
             f"Source: {UPSTREAM}/tree/{UPSTREAM_COMMIT}"]
    for name in ("LICENSE", "NOTICE"):
        file = work / name
        download(f"https://raw.githubusercontent.com/anywhere-labs/Agents-Anywhere/{UPSTREAM_COMMIT}/{name}", file)
        parts.append(f"--- Agents Anywhere {name} ---\n\n{file.read_text(encoding='utf-8')}")
    (args.out / "UPSTREAM-CLIENTS.txt").write_text("\n\n".join(parts) + "\n", encoding="utf-8")


def main() -> None:
    builders = {
        "linux": linux, "windows": windows, "connector": workstation, "codebuddy": codebuddy, "upstream-clients": upstream_clients,
    }
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("component", choices=builders)
    parser.add_argument("version")
    parser.add_argument("--out", required=True, type=Path)
    parser.add_argument("--arch", choices=("amd64", "arm64"))
    parser.add_argument("--web", type=Path)
    parser.add_argument("--upstream", type=Path)
    args = parser.parse_args()
    if not re.fullmatch(r"v\d+\.\d+\.\d+", args.version):
        parser.error("use version vMAJOR.MINOR.PATCH")
    if args.component in ("linux", "windows") and (not args.web or not args.upstream):
        parser.error("server packages require --web and --upstream")
    if args.component == "linux" and not args.arch:
        parser.error("linux requires --arch")
    args.out = args.out.resolve()
    args.out.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="runweft-release-") as work:
        builders[args.component](args, Path(work))


if __name__ == "__main__":
    main()
