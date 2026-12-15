"""Default Compose installations and upgrades share the same secret initializer."""
import subprocess
import sys
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory

SCRIPT = Path(__file__).resolve().parents[1] / 'scripts/lab/init-secrets.py'


class ComposeCredentials(unittest.TestCase):
    def test_upgrade_keeps_existing_keys_and_provisions_the_broker_once(self):
        with TemporaryDirectory() as tmp:
            root = Path(tmp)
            command = [sys.executable, str(SCRIPT), '--directory', tmp]
            (root / 'aa_secret').write_bytes(b'original-key\n')
            result = subprocess.run(command, check=True, capture_output=True)
            saved = {path.name: path.read_bytes() for path in root.iterdir()}
            self.assertEqual(set(saved), {'aa_secret', 'mysql_password', 'mysql_root_password',
                                          'setup_token', 'rabbitmq_password', 'rabbitmq_url'})
            self.assertEqual(saved['aa_secret'], b'original-key\n')
            password = saved['rabbitmq_password'].strip()
            self.assertTrue(password)
            self.assertNotIn(password, result.stdout + result.stderr)
            self.assertEqual(saved['rabbitmq_url'].strip(), b'amqp://agents:' + password + b'@rabbitmq:5672/')
            subprocess.run(command, check=True, capture_output=True)
            self.assertEqual(saved, {path.name: path.read_bytes() for path in root.iterdir()})
