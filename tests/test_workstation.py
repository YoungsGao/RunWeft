import importlib.util
import json
import shutil
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch


class WorkstationTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name) / "service"
        self.root.mkdir()
        self.cpu = self.root.parent / "cpu"
        self.cpu.mkdir()
        source = Path(__file__).resolve().parents[1] / "deploy/windows/runweft_host.py"
        script = shutil.copyfile(source, self.root / source.name)
        settings = {"cli": "connector", "privateServer": "workstation.example"}
        (self.root / "host.json").write_text(json.dumps(settings), encoding="utf-8")
        spec = importlib.util.spec_from_file_location("runweft_host", script)
        self.host = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.host)
        self.host.maintain = Mock()
        self.host.listening = Mock(return_value=True)

    def test_launch_only_the_private_tunnel_before_server_is_reachable(self):
        self.host.listening.return_value = False
        with patch.dict("os.environ", {"SystemRoot": "Windows"}):
            self.host.check()
        self.host.maintain.assert_called_once()
        name, args = self.host.maintain.call_args.args
        self.assertEqual(name, "private-ssh")
        self.assertEqual(args[-2:], ["127.0.0.1:18091:127.0.0.1:18090", "workstation.example"])
        self.assertIn("StrictHostKeyChecking=yes", args)

    def test_do_not_pass_credentials_to_a_foreign_listener(self):
        (self.cpu / "connector.json").touch()
        self.host.check()
        self.host.maintain.assert_not_called()
        self.host.children["private-ssh"] = Mock(poll=Mock(return_value=1))
        self.host.check()
        self.host.maintain.assert_not_called()

    def test_only_paired_remote_connector_is_started(self):
        self.host.children["private-ssh"] = Mock(poll=Mock(return_value=None))
        (self.root / "connector.json").touch()
        self.host.check()
        self.host.maintain.assert_not_called()
        (self.cpu / "connector.json").touch()
        self.host.check()
        self.host.maintain.assert_called_once()
        call = self.host.maintain.call_args
        self.assertEqual(call.args, ("connector", ["connector", "start"]))
        self.assertEqual(call.kwargs["AGENT_CONNECTOR_CONFIG"], str(self.cpu / "connector.json"))
        self.assertEqual(call.kwargs["AGENT_CONNECTOR_DATA_DIR"], str(self.cpu / "agent-data"))

    def test_shared_codex_and_connector_use_the_same_token(self):
        self.host.config["codex"] = "codex"
        self.host.listening.side_effect = lambda port: port == 18091
        self.host.children["private-ssh"] = Mock(poll=Mock(return_value=None))
        (self.cpu / "connector.json").touch()
        self.host.check()
        owner, connector = self.host.maintain.call_args_list
        self.assertEqual(owner.args[0], "codex-owner")
        self.assertIn("ws://127.0.0.1:39121", owner.args[1])
        self.assertEqual(
            str(owner.args[1][-1]),
            connector.kwargs["RUNWEFT_CODEX_OWNER_TOKEN_FILE"],
        )
