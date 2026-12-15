"""Apply RunWeft changes to a clean Agents Anywhere checkout or source archive."""

import argparse
import shutil
import subprocess
from pathlib import Path

SOURCE = Path(__file__).resolve().parents[1] / "integrations" / "agents-anywhere"
APPS = ("web-next", "desktop-workbench/renderer")
COMPONENTS = ("team-board.tsx", "session-actions.ts", "delivery-status.tsx")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("checkout", type=Path, help="Agents Anywhere snapshot 98dd0e6e")
    parser.add_argument("--check", action="store_true", help="validate without modifying the checkout")
    args = parser.parse_args()
    root = args.checkout.resolve(strict=True)
    files = []
    for app in APPS:
        directory = root / app / "src/components"
        if not directory.is_dir():
            parser.error(f"missing {directory}")
        for name in COMPONENTS:
            target = directory / name
            if target.exists() or target.is_symlink():
                parser.error(f"refusing to overwrite {target}, use a clean checkout")
            files.append(((SOURCE / name).resolve(strict=True), target))

    patch = str(SOURCE / "client.patch")
    # The upstream composer tests use literal LF markers, including on Windows.
    apply = ["git", "-c", "core.autocrlf=input", "apply"]
    subprocess.run([*apply, "--check", patch], cwd=root, check=True)
    if not args.check:
        subprocess.run([*apply, patch], cwd=root, check=True)
        for source, target in files:
            shutil.copyfile(source, target)


if __name__ == "__main__":
    main()
