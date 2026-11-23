import importlib.util
import io
import tarfile
import tempfile
import unittest
from pathlib import Path


spec = importlib.util.spec_from_file_location(
    "snapshots", Path(__file__).resolve().parents[1] / "scripts" / "lab" / "snapshots.py"
)
snapshots = importlib.util.module_from_spec(spec)
spec.loader.exec_module(snapshots)


class SnapshotTests(unittest.TestCase):
    def test_checksum_and_restoring_state(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            source = root / "state"
            snapshot = root / "snapshot"
            source.mkdir()
            snapshot.mkdir()
            (source / "checkpoint.json").write_text('{"seq": 21}', encoding="utf-8")
            snapshots.archive_state(source, snapshot / "connector.tar")
            with tarfile.open(snapshot / "files.tar", "w"):
                pass
            (snapshot / "schema.txt").write_text("001_initial.sql\n003_workflows.sql\n", encoding="utf-8")
            (snapshot / "mysql.sql").write_bytes(b"-- test dump\n")
            snapshots.write_manifest(snapshot, "source")
            self.assertEqual(snapshots.verify_snapshot(snapshot)["schemaVersion"], "003_workflows.sql")
            restored = root / "restored"
            snapshots.restore_state(snapshot / "connector.tar", restored)
            self.assertEqual((source / "checkpoint.json").read_bytes(), (restored / "checkpoint.json").read_bytes())
            self.assertRaises(ValueError, snapshots.restore_state, snapshot / "connector.tar", restored)
            (snapshot / "mysql.sql").write_bytes(b"changed")
            self.assertRaises(ValueError, snapshots.verify_snapshot, snapshot)

    def test_archive_with_outside_path_is_refused(self):
        with tempfile.TemporaryDirectory() as temporary:
            file = Path(temporary) / "unsafe.tar"
            with tarfile.open(file, "w") as archive:
                entry = tarfile.TarInfo("../../outside")
                entry.size = 4
                archive.addfile(entry, io.BytesIO(b"data"))
            self.assertRaises(ValueError, snapshots.archive_members, file)


if __name__ == "__main__":
    unittest.main()
