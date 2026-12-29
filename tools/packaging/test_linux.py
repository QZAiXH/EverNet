import hashlib
import json
import os
from pathlib import Path
import runpy
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch
import xml.etree.ElementTree as ET

HERE = Path(__file__).resolve().parent
TUN = "/usr/libexec/evernet-tun-helper"
SOURCE = "easytier-v2.7.1-corresponding-source.tar.gz"


@unittest.skipUnless(sys.platform == "linux" and shutil.which("dpkg-deb"), "requires dpkg-deb")
class LinuxPackage(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.work = Path(tmp.name)

    def fixture(self):
        # Substitute native build tools only. Exercise the same CLI and archive as CI.
        for name, script in {
            "npm": """if [ "$1" = run ]; then
                for module in reason s2_control_plane s5; do
                    test -s "../../../protocol/gen/ts/evernet/v1/$module.ts"
                done
                mkdir -p dist
                touch dist/index.html dist/app.js dist/theme-init.js dist/styles.css
            fi""",
            "go": """if [ "$1" = run ]; then exit 0; fi
            args="$*"
            while [ "$1" != -o ]; do shift; done
            echo "$args" > "$2" """,
            "cargo": """test "$PWD" = "$FIXTURE_RUST_WORKSPACE" || { echo "unexpected Cargo cwd: $PWD" >&2; exit 1; }
            test -f Cargo.toml
            mkdir -p "$CARGO_TARGET_DIR/release"
            echo "${FIXTURE_MATRIX:-production}" > "$CARGO_TARGET_DIR/release/evernet-matrix-helper" """,
            "evernet-cache": 'exec "$@"',
        }.items():
            tool = self.work / name
            tool.write_text("#!/bin/sh -eu\n" + script + "\n")
            tool.chmod(0o755)
        bundle = self.work / "bundle"
        for name in ("easytier-core", "easytier-cli", "evernet-easytier.json", "README.md",
                     "THIRD-PARTY.json", "toolchain.log", SOURCE, "licenses/LGPL-3.0.txt",
                     "licenses/GPL-3.0.txt", "licenses/Rust-COPYRIGHT-library.html",
                     "licenses/upstream-notices/index.json"):
            path = bundle / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text("fixture")
        return bundle

    def build(self, *options, version="0.1.0", matrix="production"):
        command = [sys.executable, "-B", HERE / "linux.py", "--version", version,
                   "--output-dir", self.work, "--easytier-dir", self.work / "bundle", *options]
        env = {**os.environ, "FIXTURE_MATRIX": matrix, "PATH": f"{self.work}:{os.environ['PATH']}",
               "CARGO_TARGET_DIR": str(self.work / "target"),
               "FIXTURE_RUST_WORKSPACE": str(HERE.parents[1] / "core/rust")}
        result = subprocess.run(command, capture_output=True, text=True, env=env)
        if result.returncode:
            raise RuntimeError(result.stderr)
        return self.work / f"EverNet-{version}-linux-amd64.deb"

    def test_installation(self):
        if "EVERNET_TEST_DEB" in os.environ:
            deb = Path(os.environ["EVERNET_TEST_DEB"]).resolve()
            expected = os.getenv("EVERNET_TEST_DEB_CONFIG")
            self.check_installation(deb, Path(expected) if expected else None)
        else:
            self.fixture()
            self.check_installation(self.build(), None)

    def check_installation(self, deb, config):
        subprocess.run(["sha256sum", "-c", deb.name + ".sha256"], cwd=deb.parent, check=True)
        info = subprocess.check_output(["dpkg-deb", "-I", deb], text=True)
        version = subprocess.check_output(["dpkg-deb", "-f", deb, "Version"], text=True).strip()
        self.assertEqual(deb.name, f"EverNet-{version}-linux-amd64.deb")
        for field in ("Package: evernet", "Architecture: amd64",
                      "libgtk-3", "libwebkit2gtk-4.1-0", "pkexec", "iproute2"):
            self.assertIn(field, info)
        listing = subprocess.check_output(["dpkg-deb", "--contents", deb], text=True)
        self.assertRegex(listing, r"(?m)^-rwxr-xr-x root/root\s+.* \./usr/libexec/evernet-tun-helper$")
        root = self.work / "root"
        subprocess.run(["dpkg-deb", "-x", deb, root], check=True)
        app = root / "opt/evernet"
        if "EVERNET_TEST_DEB" not in os.environ:
            self.assertIn(f"-X github.com/QZAiXH/EverNet/core/go/internal/diaglog.buildVersion={version} ",
                          (app / "EverNet").read_text())
        for path in (app / "EverNet", app / "evernet-matrix-helper", app / "easytier/easytier-core",
                     app / "easytier/easytier-cli", root / "usr/bin/evernet"):
            self.assertEqual(path.stat().st_mode & 0o7777, 0o755, path)
        for path in ("web/dist/index.html", "web/dist/app.js", "web/dist/theme-init.js",
                     "web/dist/styles.css", "easytier/evernet-easytier.json", "easytier/README.md",
                     "easytier/THIRD-PARTY.json", "easytier/licenses/LGPL-3.0.txt",
                     "easytier/licenses/GPL-3.0.txt", "easytier/" + SOURCE):
            self.assertTrue((app / path).is_file(), path)
        self.assertFalse((app / "evernet-tun-helper").exists())
        installed = app / "config.json"
        if config is None:
            self.assertFalse(installed.exists())
        else:
            self.assertTrue(installed.read_bytes() == config.read_bytes(), "installed config differs")
            self.assertEqual(installed.stat().st_mode & 0o7777, 0o644)
        self.assertIn('exec /opt/evernet/EverNet "$@"', (root / "usr/bin/evernet").read_text())
        desktop = root / "usr/share/applications/evernet.desktop"
        self.assertIn("Exec=/usr/bin/evernet", desktop.read_text())
        policy, = (root / "usr/share/polkit-1/actions").glob("*.policy")
        action = ET.parse(policy).find("action")
        self.assertEqual(action.findtext("annotate[@key='org.freedesktop.policykit.exec.path']"), TUN)
        self.assertEqual(action.findtext("defaults/allow_active"), "auth_admin")
        self.assertIn("System Mesh", action.findtext("message"))
        lang = "{http://www.w3.org/XML/1998/namespace}lang"
        self.assertIn("系统组网", action.findtext(f"message[@{lang}='zh_CN']"))
        helper = (app / "evernet-matrix-helper").read_bytes()
        for marker in (b"verify-s1", b"verify-linux-vault", b"EVERNET_VERIFY_VAULT_KEY"):
            self.assertEqual(helper.find(marker), -1, marker)

    def test_default_config(self):
        self.fixture()
        config = self.work / "defaults.json"
        config.write_text('{"control_plane_url":"https://example.org"}')
        config.chmod(0o600)
        self.check_installation(self.build("--config", config, version="0.2.1"), config)

    def test_debian_versions(self):
        self.fixture()
        for version in ("1.2", "1.2~rc1+build.3-1"):
            with self.subTest(version=version):
                self.check_installation(self.build(version=version), None)
                shutil.rmtree(self.work / "root")

    def test_parallel_matrix_input(self):
        self.fixture()
        (self.work / "cargo").write_text("#!/bin/sh\nexit 1\n")
        helper = self.work / "native-helper"
        helper.write_bytes(b"abc")
        pin = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
        with patch.dict(os.environ, EVERNET_PACKAGE_MATRIX=str(helper), EVERNET_PACKAGE_MATRIX_SHA256=pin):
            self.check_installation(self.build(), None)
            helper.write_bytes(b"tampered")
            with self.assertRaisesRegex(RuntimeError, "SHA-256"):
                self.build(version="0.1.1")
            helper.write_bytes(b"verify-s1")
            os.environ["EVERNET_PACKAGE_MATRIX_SHA256"] = hashlib.sha256(helper.read_bytes()).hexdigest()
            with self.assertRaisesRegex(RuntimeError, "verification"):
                self.build(version="0.1.2")

    def test_refuses_fixture_vault(self):
        self.fixture()
        with self.assertRaisesRegex(RuntimeError, "verification"):
            self.build(matrix="EVERNET_VERIFY_VAULT_KEY")
        self.assertFalse(list(self.work.glob("*.deb")))

    def test_refuses_wrong_easytier_producer_digest(self):
        self.fixture()
        with self.assertRaisesRegex(RuntimeError, "EasyTier directory SHA-256"):
            self.build("--easytier-sha256", "0" * 64)

    def test_requires_corresponding_source(self):
        bundle = self.fixture()
        (bundle / SOURCE).unlink()
        with self.assertRaisesRegex(RuntimeError, "corresponding-source"):
            self.build()
        self.assertFalse(list(self.work.glob("*.deb")))


class CorrespondingSource(unittest.TestCase):
    def test_reproducible_across_checkouts(self):
        builder = runpy.run_path(str(HERE.parents[1] / "core/go/easytier-dist/build.py"))
        with tempfile.TemporaryDirectory() as tmp:
            archives = []
            for timestamp in (1000, 2000):
                checkout = Path(tmp) / str(timestamp)
                source = checkout / "src"
                source.mkdir(parents=True)
                (source / "LICENSE").write_text("fixture")
                manifest = source / "Cargo.toml"
                manifest.write_text('[package]\nname = "example"\nlicense = "MIT"')
                notices = checkout / "share/doc/rust/COPYRIGHT-library.html"
                notices.parent.mkdir(parents=True)
                notices.write_text("copyright")
                messages = checkout / "artifacts.jsonl"
                messages.write_text(json.dumps({
                    "reason": "compiler-artifact", "manifest_path": str(manifest),
                    "package_id": source.as_uri(), "target": {"kind": ["lib"]},
                }))
                log = checkout / "toolchain.log"
                log.write_text("toolchain")
                for path in checkout.rglob("*"):
                    os.utime(path, (timestamp, timestamp))
                builder["write_source_and_notices"](checkout, source, messages, checkout, log)
                archives.append(checkout / SOURCE)
            self.assertEqual(archives[0].read_bytes(), archives[1].read_bytes())
            self.assertEqual(archives[0].read_bytes()[4:8], bytes(4))
            with tarfile.open(archives[0]) as archive:
                self.assertIn("EasyTier/Cargo.toml", archive.getnames())
                self.assertIn("THIRD-PARTY.json", archive.getnames())
                for member in archive:
                    self.assertEqual((member.mtime, member.uid, member.gid), (0, 0, 0))
