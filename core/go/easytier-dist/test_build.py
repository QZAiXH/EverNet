import hashlib
import json
from pathlib import Path
import tempfile
import unittest

import build


class BundleTest(unittest.TestCase):
    def test_windows_build_omits_packet_driver(self):
        with tempfile.TemporaryDirectory() as root:
            source = Path(root)
            (source / "easytier").mkdir()
            (source / "easytier/Cargo.toml").write_text(
                '[features]\ndefault = ["cli", "faketcp", "management"]\n', encoding="utf-8"
            )
            self.assertEqual(
                ["--no-default-features", "--features", "cli,management"],
                build.feature_args(source, "x86_64-pc-windows-msvc"),
            )
            for host in ("x86_64-unknown-linux-gnu", "aarch64-apple-darwin"):
                self.assertEqual([], build.feature_args(source, host))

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
