import hashlib
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest
from types import SimpleNamespace
from unittest.mock import patch

import common
import windows


class WindowsInstaller(unittest.TestCase):
    def test_run_removes_env_keys_case_insensitively(self):
        with patch.dict(os.environ, clear=True, PSMODULEPATH="upper", PSModulePath="mixed",
                        GOWORK="parent", KEEP="inherited"), patch("subprocess.run") as run:
            common.run("powershell.exe", PSModulePath=None, EXTRA="child")
            self.assertEqual(run.call_args.kwargs["env"],
                             {"GOWORK": "off", "KEEP": "inherited", "EXTRA": "child"})
            self.assertEqual(os.environ["PSModulePath"], "mixed")

    def test_app_local_matrix_runtime(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            app = root / "app"
            redist = root / "Redist/MSVC/14.44.35112"
            crt = redist / "x64/Microsoft.VC143.CRT"
            crt.mkdir(parents=True)
            image = b"MZ" + bytes(58) + b"\x40\0\0\0PE\0\0\x64\x86"
            (crt / "vcruntime140.dll").write_bytes(image)
            (crt / "msvcp140.dll").write_bytes(b"unused")
            args = SimpleNamespace(version="0.7.6", config=None, wintun_zip=None,
                                   easytier_dir=root, easytier_sha256=hashlib.sha256().hexdigest())

            def dependents(command, **kwargs):
                if Path(command[-1]).name == "evernet-matrix-helper.exe":
                    return b"    VCRUNTIME140.dll\r\n    api-ms-win-crt-string-l1-1-0.dll\r\n"
                return b"    KERNEL32.dll\r\n"

            with patch.dict(os.environ, VCToolsRedistDir=str(redist)), patch.multiple(
                    windows, stage_wintun=lambda *_: None, stage_easytier=lambda dest, *_: dest.mkdir(),
                    build_web=lambda *_: None, stage_matrix=lambda *_: None, validate_runtime=lambda *_: None
            ), patch("subprocess.check_output", side_effect=dependents), patch.object(windows, "run") as run:
                windows.build_runtime(app, args)
            self.assertEqual(list(app.rglob("*.dll")), [app / "vcruntime140.dll"])
            self.assertEqual((app / "vcruntime140.dll").read_bytes(), image)
            windows.verify_bundle(app / "easytier", args.easytier_sha256)
            self.assertEqual(run.call_args.args[-2:], (windows.HERE / "verify-crt.ps1", app / "vcruntime140.dll"))
            self.assertIn("vcruntime140.dll", (windows.ROOT / "THIRD_PARTY_LICENSES.md").read_text(encoding="utf-8"))

    def test_easytier_crt_outside_pin(self):
        for binary in ("easytier-cli.exe", "easytier-core.exe"):
            with self.subTest(binary=binary), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                app = root / "app"
                (app / "easytier").mkdir(parents=True)
                source = root / "x64/Microsoft.VC143.CRT/vcruntime140.dll"
                source.parent.mkdir(parents=True)
                source.write_bytes(b"MZ" + bytes(58) + b"\x40\0\0\0PE\0\0\x64\x86")

                def dependents(command):
                    return b"VCRUNTIME140.dll" if Path(command[-1]).name == binary else b"kernel32.dll"

                with patch.dict(os.environ, VCToolsRedistDir=tmp, PSModulePath="pwsh-modules"), \
                        patch("subprocess.check_output", side_effect=dependents), patch("subprocess.run") as run:
                    windows.stage_crt(app)
                run.assert_called_once()
                command, = run.call_args.args
                self.assertEqual(command[0], "powershell.exe")
                self.assertEqual(command[-2:], (windows.HERE / "verify-crt.ps1", root / "crt/vcruntime140.dll"))
                self.assertNotIn("PSMODULEPATH", {key.upper() for key in run.call_args.kwargs["env"]})
                windows.verify_bundle(app / "easytier", hashlib.sha256().hexdigest())
                self.assertFalse((app / "vcruntime140.dll").exists())
                self.assertEqual((root / "crt/vcruntime140.dll").read_bytes(), source.read_bytes())
                self.assertIn(r'Source: "{#Stage}\crt\vcruntime140.dll"; DestDir: "{app}\easytier"',
                              (windows.HERE / "windows.iss").read_text())

    def test_crt_rejections(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, VCToolsRedistDir=tmp), \
                patch("subprocess.check_output") as dumpbin, patch.object(windows, "run") as verify:
            app = Path(tmp) / "app"
            app.mkdir()
            dumpbin.return_value = b"kernel32.dll"
            windows.stage_crt(app)
            self.assertEqual(list(app.iterdir()), [])
            for imports in (b"", b"vcruntime140d.dll", b"msvcp140.dll"):
                dumpbin.return_value = imports
                with self.assertRaises(ValueError):
                    windows.stage_crt(app)
            dumpbin.return_value = b"vcruntime140.dll"
            with self.assertRaisesRegex(ValueError, "x64"):
                windows.stage_crt(app)
            dll = Path(tmp) / "x64/Microsoft.VC143.CRT/vcruntime140.dll"
            dll.parent.mkdir(parents=True)
            dll.write_bytes(b"MZ" + bytes(58) + b"\x40\0\0\0PE\0\0\x64\xaa")
            with self.assertRaisesRegex(ValueError, "amd64"):
                windows.stage_crt(app)
            verify.assert_not_called()
            dll.write_bytes(dll.read_bytes()[:-2] + b"\x64\x86")
            verify.side_effect = subprocess.CalledProcessError(1, "powershell.exe")
            with self.assertRaises(subprocess.CalledProcessError):
                windows.stage_crt(app)
            script = (windows.HERE / "verify-crt.ps1").read_text()
            for check in ("Get-AuthenticodeSignature", "Status -ne 'Valid'", "SignerCertificate.Subject",
                          "O=Microsoft Corporation", "OriginalFilename -ne 'vcruntime140.dll'"):
                self.assertIn(check, script)

    def test_desktop_version(self):
        args = SimpleNamespace(version="2.4.6-rc.1", config=None, wintun_zip=None,
                               easytier_dir=None)
        with tempfile.TemporaryDirectory() as tmp, patch.multiple(
                windows, stage_wintun=lambda *_: None, stage_easytier=lambda *_: None,
                build_web=lambda *_: None, stage_matrix=lambda *_: None, validate_runtime=lambda *_: None,
                stage_crt=lambda *_: None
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
