import json
from pathlib import Path
import runpy
import subprocess
import tempfile
import unittest
from unittest.mock import patch

observe = runpy.run_path(str(Path(__file__).with_name("observe-windows-host.py")))["observe"]


class TestWindowsObservation(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.config = self.root / "runner.json"
        self.config.write_text(json.dumps({"runtime": tmp.name}))
        self.scope = dict(project="p", repo="owner/repo", issue="123", digest="a"*64, feedback="b"*64)
        self.result = dict(hyperv="disabled", vm_tools=False, runner=False, image="unknown")

    @patch("subprocess.run")
    def test_probe(self, run):
        run.return_value.stdout = json.dumps(self.result).encode()
        observe(self.config, "operator-alias", "测试机", self.scope)
        args = run.call_args.args[0]
        self.assertIn("-oStrictHostKeyChecking=yes", args)
        self.assertIn("-oClearAllForwardings=yes", args)
        self.assertEqual(args[-2], "operator-alias")
        self.assertNotIn("owner/repo", " ".join(args))
        path, = self.root.glob("*.host.json")
        self.assertNotIn("operator-alias", path.read_text())
        self.assertEqual(json.loads(path.read_text())["device"], "测试机")
        run.side_effect = subprocess.TimeoutExpired("ssh", 20)
        with self.assertRaises(subprocess.TimeoutExpired):
            observe(self.config, "operator-alias", "测试机", self.scope)
        self.assertFalse(path.exists())

    @patch("subprocess.run")
    def test_failed_publish_leaves_no_receipt_or_temporary_file(self, run):
        run.return_value.stdout = json.dumps(self.result).encode()
        with patch("os.replace", side_effect=OSError("publication failed")):
            with self.assertRaises(OSError):
                observe(self.config, "lab", "lab", self.scope)
        self.assertEqual(list(self.root.iterdir()), [self.config])

    @patch("subprocess.run")
    def test_no_remote_text_or_arbitrary_destinations(self, run):
        with self.assertRaises(ValueError):
            observe(self.config, "-oProxyCommand=bad", "lab", self.scope)
        run.assert_not_called()
        for extra in ({"message": "private"}, {"vm_tools": "yes"}, {"image": "private"}):
            run.return_value.stdout = json.dumps(dict(self.result, **extra)).encode()
            with self.assertRaises(ValueError):
                observe(self.config, "lab", "lab", self.scope)
        self.assertFalse(list(self.root.glob("*.host.json")))


if __name__ == "__main__":
    unittest.main()
