import hashlib
from pathlib import Path
import re
import tempfile
import unittest
from types import SimpleNamespace
from unittest.mock import patch

import windows


class WindowsInstaller(unittest.TestCase):
    def test_desktop_version(self):
        args = SimpleNamespace(version="2.4.6-rc.1", config=None, wintun_zip=None,
                               easytier_dir=None)
        with tempfile.TemporaryDirectory() as tmp, patch.multiple(
                windows, stage_wintun=lambda *_: None, stage_easytier=lambda *_: None,
                build_web=lambda *_: None, stage_matrix=lambda *_: None, validate_runtime=lambda *_: None
        ), patch.object(windows, "run") as run:
            windows.build_runtime(Path(tmp) / "app", args)
            desktop, = [call.args for call in run.call_args_list if call.args[-1] == "./apps/desktop"]
            self.assertIn("-ldflags=-H=windowsgui -X github.com/QZAiXH/EverNet/core/go/internal/diaglog.buildVersion=2.4.6-rc.1",
                          desktop)

    def test_wintun_pins(self):
        code = (windows.ROOT / "core/go/internal/meshtun/install_windows.go").read_text()
        pin = re.search(r'const wintunSHA256 = "([0-9a-f]{64})"', code)[1]
        self.assertEqual(windows.DLL_SHA256, pin)
        notices = (windows.ROOT / "THIRD_PARTY_LICENSES.md").read_text(encoding="utf-8")
        for item in (windows.ZIP_SHA256, pin, "git clone --branch 0.14.1"):
            self.assertIn(item, notices)
        with tempfile.TemporaryDirectory() as tmp:
            archive = Path(tmp) / "wintun.zip"
            archive.write_bytes(b"tampered")
            with self.assertRaisesRegex(ValueError, "SHA-256"):
                windows.stage_wintun(Path(tmp), archive)
            self.assertFalse((Path(tmp) / "wintun.dll").exists())

    def test_native_payload(self):
        with tempfile.TemporaryDirectory() as tmp:
            app = Path(tmp)
            image = b"MZ" + bytes(58) + b"\x40\0\0\0PE\0\0\x64\x86"
            for name in ("EverNet.exe", "evernet-matrix-helper.exe", "evernet-tun-helper.exe",
                         "easytier/easytier-core.exe", "easytier/easytier-cli.exe", "wintun.dll",
                         "web/dist/index.html", "web/dist/app.js", "web/dist/styles.css",
                         "web/dist/theme-init.js", "THIRD_PARTY_LICENSES.md",
                         "licenses/Wintun-0.14.1.txt", "licenses/GPL-2.0.txt",
                         "easytier/licenses/LGPL-3.0.txt", "easytier/licenses/GPL-3.0.txt",
                         "easytier/README.md", "easytier/easytier-v2.7.1-corresponding-source.tar.gz"):
                path = app / name
                path.parent.mkdir(exist_ok=True, parents=True)
                path.write_bytes(image)
            windows.validate_runtime(app)
            for name, data in (("EverNet.exe", image[:-2] + b"\x64\xaa"),
                               ("evernet-matrix-helper.exe", image + b"verify-s1"),
                               ("web/dist/app.js", b""), ("licenses/GPL-2.0.txt", b""),
                               ("easytier/licenses/LGPL-3.0.txt", b"")):
                with self.subTest(name=name):
                    (app / name).write_bytes(data)
                    with self.assertRaises(ValueError):
                        windows.validate_runtime(app)
                    (app / name).write_bytes(image)

    def test_installer_contract(self):
        definition = (windows.HERE / "windows.iss").read_text()
        for directive in ("PrivilegesRequired=admin", "ArchitecturesAllowed=x64os",
                          "DefaultDirName={commonpf64}\\EverNet", "DisableDirPage=yes",
                          "{commondesktop}", "{commonprograms}", "WebView2",
                          "PrepareToInstall", "usUninstall", "recursesubdirs"):
            self.assertIn(directive, definition)
        lifecycle = (windows.HERE / "lifecycle.ps1").read_text()
        for item in ("EverNetMeshHelper", "LocalSystem", "Automatic", "ReparsePoint",
                     "Stop-Service", "WaitForExit", "Start-Service", "ExitCode"):
            self.assertIn(item, lifecycle)
        self.assertNotIn("taskkill", lifecycle.lower())
        self.assertNotIn("LOCALAPPDATA", lifecycle)

    def test_uninstall_logs(self):
        setup = (windows.HERE / "windows.iss").read_text()
        self.assertIn("Manage('remove')", setup)
        lifecycle = (windows.HERE / "lifecycle.ps1").read_text()
        self.assertIn("GetFolderPath('CommonApplicationData')", lifecycle)
        self.assertIn("Join-Path $data 'logs'", lifecycle)
        self.assertIn("Assert-Protected $dataDir", lifecycle)
        self.assertIn("Assert-Protected $logDir", lifecycle)
        self.assertIn("$logDir.Delete($true)", lifecycle)
        self.assertRegex(lifecycle, r"Stop-Helper \$service\s+if \(\$Action -eq 'remove'\) \{\s+Remove-ServiceLogs\s+Remove-Helper")
        user = (windows.HERE / "uninstall.ps1").read_text()
        self.assertIn("GetFolderPath('LocalApplicationData')", user)
        self.assertIn("$choice -eq 'Yes' -and $setup.ExitCode -eq 0", user)
        self.assertIn("[IO.Directory]::Delete($data, $true)", user)

    def test_independent_bundle_pin(self):
        with tempfile.TemporaryDirectory() as tmp:
            bundle = Path(tmp)
            (bundle / "licenses").mkdir()
            names = ("easytier-core.exe", "evernet-easytier.json", "licenses/notice", "source.tar.gz")
            for name in names:
                (bundle / name).write_bytes(b"trusted")
            digest = hashlib.sha256(b"trusted").digest()
            pin = hashlib.sha256(b"easytier-core.exe\0" + digest + b"evernet-easytier.json\0" +
                                 digest + b"licenses/notice\0" + digest + b"source.tar.gz\0" + digest)
            windows.verify_bundle(bundle, pin.hexdigest())
            for name in names:
                (bundle / name).write_bytes(b"replacement")
                with self.assertRaises(ValueError):
                    windows.verify_bundle(bundle, pin.hexdigest())
                (bundle / name).write_bytes(b"trusted")

    def test_service_crash_recovery(self):
        lifecycle = (windows.HERE / "lifecycle.ps1").read_text()
        start = lifecycle.split("if ($Action -eq 'start') {", 1)[1].split("    return", 1)[0]
        # Both fresh and upgraded services must reach Running before arming
        # recovery, so a failed initial start cannot queue a restart.
        self.assertLess(start.index("Mesh service startup failed"), start.index("sc.exe\" failure $name"))
        self.assertIn("actions= restart/", start)
        self.assertIn("if ($LASTEXITCODE -ne 0)", start)

    def test_rollback_contract(self):
        setup = (windows.HERE / "windows.iss").read_text()
        self.assertIn("DeinitializeSetup", setup)
        self.assertIn("RollbackAction := 'rollbackUpgrade'", setup)
        self.assertIn("RollbackAction := 'rollbackFresh'", setup)
        self.assertEqual(setup.count("Manage(RollbackAction)"), 2)
        lifecycle = (windows.HERE / "lifecycle.ps1").read_text()
        self.assertIn("S-1-5-32-545", lifecycle)
        self.assertNotIn("-or !$process.Handle", lifecycle)
