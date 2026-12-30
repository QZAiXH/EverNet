import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import build


class BundleTest(unittest.TestCase):
    def test_windows_build_omits_packet_driver(self):
        for host in ("x86_64-pc-windows-msvc", "x86_64-unknown-linux-gnu", "aarch64-apple-darwin"):
            with self.subTest(host=host), tempfile.TemporaryDirectory() as root:
                work = Path(root)
                notice = work / "share/doc/rust/COPYRIGHT-library.html"
                notice.parent.mkdir(parents=True)
                notice.touch()
                manifest = work / "source/easytier/Cargo.toml"
                manifest.parent.mkdir(parents=True)
                manifest.write_text(
                    '[features]\ndefault = ["cli", "faketcp", "management"]\n', encoding="utf-8"
                )
                # Stop at the Cargo invocation, before packaging would require real binaries.
                with (
                    patch("sys.argv", ["build.py", str(work / "bundle"), "--target-dir", str(work / "cache")]),
                    patch.object(build, "text", side_effect=[f"host: {host}", root, "protoc"]),
                    patch.object(tempfile, "mkdtemp", return_value=root),
                    patch.object(build, "prepare_source"),
                    patch.object(build, "run", side_effect=StopIteration) as run,
                    self.assertRaises(StopIteration),
                ):
                    build.main()
                run.assert_called_once()
                self.assertEqual(run.call_args.kwargs["env"]["CARGO_TARGET_DIR"], str((work / "cache").resolve()))
                command = run.call_args.args
                self.assertEqual(command[:3], ("cargo", build.TOOLCHAIN, "build"))
                self.assertEqual(command[command.index("--target") + 1], host)
                if host == "x86_64-pc-windows-msvc":
                    self.assertIn("--no-default-features", command)
                    self.assertEqual(command[command.index("--features") + 1], "cli,management")
                else:
                    self.assertNotIn("--no-default-features", command)
                    self.assertNotIn("--features", command)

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
