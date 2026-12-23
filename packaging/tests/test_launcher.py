import os
import shutil
import signal
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
FAKE_HOLON = """#!/bin/sh
if [ -n "$DIE_WITH" ]; then kill -s "$DIE_WITH" "$$"; fi
for arg in "$@"; do printf '<%s>\\n' "$arg"; done
printf 'env=%s\\ncwd=%s\\npath=%s\\nvenv=%s\\n' "$FROM_ENV" "$PWD" "$PATH" "$VIRTUAL_ENV"
IFS= read -r input
printf 'stdin=%s\\n' "$input"
printf 'child stderr\\n' >&2
exit "${EXIT_WITH:-0}"
"""


class LauncherTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory(prefix="holon launcher ")
        self.addCleanup(directory.cleanup)
        self.directory = Path(directory.name).resolve()
        self.binary = self.directory / "fake holon"
        self.binary.write_text(FAKE_HOLON)
        self.binary.chmod(0o755)
        node = Path(shutil.which("node")).resolve()
        self.launchers = [
            ([sys.executable, "-c", "import holon_types; holon_types.main()"], f"{Path(sys.executable).parent}:/usr/bin:/bin"),
            ([str(node), str(ROOT / "packaging/npm/launcher/bin/holon.js")], f"{node.parent}:/usr/bin:/bin"),
        ]

    def launch(self, command, args=(), **env):
        environment = os.environ | {"PYTHONPATH": str(ROOT / "packaging/pypi"), "HOLON_BINARY": str(self.binary), "FROM_ENV": "inherited value", "VIRTUAL_ENV": "/project/.venv", "PATH": "/usr/bin:/bin", "EXIT_WITH": "0", "DIE_WITH": ""} | env
        return subprocess.run([*command, *args], cwd=self.directory, env=environment, input="input from caller\n", text=True, capture_output=True, timeout=10)

    def test_contract_signals_and_missing(self):
        missing = str(self.directory / "missing")
        for command, path in self.launchers:
            with self.subTest(launcher=command[0]):
                r = self.launch(command, ["--version", "-s", "a=b", "", "two words"], EXIT_WITH="17")
                self.assertEqual((r.returncode, r.stderr), (17, "child stderr\n"))
                self.assertEqual(r.stdout, f"<--version>\n<-s>\n<a=b>\n<>\n<two words>\nenv=inherited value\ncwd={self.directory}\npath={path}\nvenv=/project/.venv\nstdin=input from caller\n")
                self.assertEqual(self.launch(command, DIE_WITH="TERM").returncode, -signal.SIGTERM)
                for binary in (missing, ""):
                    r = self.launch(command, HOLON_BINARY=binary)
                    self.assertEqual(r.returncode, 1)
                    self.assertTrue(r.stderr.strip())
                    if binary:
                        self.assertIn(binary, r.stderr)
