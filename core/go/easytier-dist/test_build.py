import hashlib
import json
from pathlib import Path
import tempfile
import unittest

import build


class BundleTest(unittest.TestCase):
    def test_native_executables(self):
        for host, system, suffix in (
            ("x86_64-pc-windows-msvc", "windows", ".exe"),
            ("x86_64-unknown-linux-gnu", "linux", ""),
            ("x86_64-apple-darwin", "darwin", ""),
        ):
            with self.subTest(host=host), tempfile.TemporaryDirectory() as root:
                output = Path(root) / "bundle"
                output.mkdir()
                for name in ("easytier-core", "easytier-cli"):
                    (Path(root) / (name + suffix)).write_bytes(name.encode())
                build.binary_manifest(output, Path(root), host)
                manifest = json.loads((output / "evernet-easytier.json").read_text())
                self.assertEqual((system, "amd64"), (manifest["goos"], manifest["goarch"]))
                for kind in ("core", "cli"):
                    name = "easytier-" + kind
                    self.assertEqual(name.encode(), (output / (name + suffix)).read_bytes())
                    self.assertEqual(hashlib.sha256(name.encode()).hexdigest(), manifest[kind + "_sha256"])

    def test_unsupported_windows_arch(self):
        with self.assertRaises(SystemExit):
            build.platform_for("aarch64-pc-windows-msvc")
