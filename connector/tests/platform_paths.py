"""Filesystem fixtures for NTFS and POSIX runners."""

import sys
from pathlib import Path


def link_path(link: Path, target: Path) -> Path:
    """Use a directory junction if creating file symlinks requires elevation."""
    try:
        link.symlink_to(target, target_is_directory=target.is_dir())
    except OSError as exc:
        if getattr(exc, "winerror", None) != 1314:
            raise
        import _winapi

        if target.is_dir():
            _winapi.CreateJunction(str(target), str(link))
        else:
            _winapi.CreateJunction(str(target.parent), str(link))
            return link / target.name
    return link


def assert_private_mode(mode: int) -> None:
    # NTFS reports the owner's read/write bits for all three POSIX groups.
    # ACLs are independent of stat(). No execute bit is expected on either OS.
    expected = 0o666 if sys.platform == "win32" else 0o600
    assert mode & 0o777 == expected
