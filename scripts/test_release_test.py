import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
import warnings
import zipfile


class ReleaseTest(unittest.TestCase):
    def command(self, command, success=True):
        result = subprocess.run(
            [sys.executable, Path(__file__).with_name("test_release.py"), command],
            env=dict(os.environ, RELEASE_DIR=str(self.directory)),
            capture_output=True, text=True,
        )
        self.assertEqual(result.returncode == 0, success, result.stdout + result.stderr)
        self.assertNotIn("Traceback", result.stderr)

    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.directory = Path(temp.name)
        self.command("template")
        self.results = self.directory / "results.json"
        self.data = json.loads(self.results.read_text())
        self.files = {"retro-theme.png": b"one", "sharebridge-paper.png": b"two"}
        for name, contents in self.files.items():
            (self.directory / "originals" / name).write_bytes(contents)
        for browser in ("chrome", "firefox", "safari", "ios-safari", "android-chrome"):
            for policy, transport in (("direct", "direct"), ("relay-only", "relay")):
                row = self.data["rows"][f"{browser}/{policy}"]
                row.update(version="123.4", gallery_preview=True)
                for kind in ("file", "album"):
                    row[kind].update(transport=transport, complete=True)
                (self.directory / row["file"]["path"]).write_bytes(b"one")
                self.album = self.directory / row["album"]["path"]
                self.write_album(self.files.items())
        self.row = self.data["rows"]["ios-safari/relay-only"]

    def write_album(self, entries):
        with zipfile.ZipFile(self.album, "w") as archive:
            for name, contents in entries:
                archive.writestr(name, contents)

    def check(self, success=False):
        self.results.write_text(json.dumps(self.data))
        self.command("evidence", success)

    def test_complete(self):
        self.command("evidence", False)
        self.check(True)
        self.command("template", False)
        self.command("evidence")

    def test_stale(self):
        self.data["sha"] = "0" * 40
        self.check()

    def test_missing_row(self):
        del self.data["rows"]["firefox/direct"]
        self.check()

    def test_observations(self):
        for obj, key, value in [
            (self.data["rows"]["firefox/direct"]["album"], "transport", "relay"),
            (self.row, "version", " "),
            (self.row, "gallery_preview", 1),
            (self.row["file"], "transport", "direct"),
            (self.row["album"], "transport", "relay-only"),
            (self.row["file"], "complete", "true"),
            (self.row["album"], "complete", 1),
            (self.row["file"], "path", "originals/retro-theme.png"),
        ]:
            with self.subTest(key=key, value=value):
                original = obj[key]
                obj[key] = value
                self.check()
                obj[key] = original

    def test_wrong_file(self):
        path = self.directory / self.row["file"]["path"]
        path.write_bytes(b"two")
        self.check()
        path.unlink()
        self.check()

    def test_bad_album(self):
        self.album.write_bytes(b"invalid")
        self.check()
        first, second = self.files.items()
        with warnings.catch_warnings():
            warnings.filterwarnings("ignore", message="Duplicate name")
            for entries in [[first], [first, second, first], [first, (second[0], b"bad")],
                            [first, second, ("extra", b"extra")]]:
                with self.subTest(entries=entries):
                    self.write_album(entries)
                    self.check()


if __name__ == "__main__":
    unittest.main()
