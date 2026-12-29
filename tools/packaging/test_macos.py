import hashlib
import os
import plistlib
import runpy
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

HERE = Path(__file__).resolve().parent
HELPER = "/Library/PrivilegedHelperTools/evernet-tun-helper"
LABEL = "internal.evernet.mesh-cleanup"


def fixture_runtime(destination, config, easytier_dir, easytier_sha256, version):
    if version != "0.1.0":
        raise AssertionError(version)
    destination.mkdir(parents=True, exist_ok=True)
    for name in ("EverNet", "evernet-matrix-helper", "evernet-tun-helper"):
        (destination / name).touch(mode=0o755)
    web = destination / "web/dist"
    web.mkdir(parents=True)
    (web / "index.html").touch()
    shutil.copytree(easytier_dir, destination / "easytier")
    if config:
        shutil.copyfile(config, destination / "config.json")


class MacPackage(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.base = Path(tmp.name)
        self.root = self.base / "payload"
        self.scripts = self.base / "scripts"
        self.contents = self.root / "Applications/EverNet.app/Contents"

    def build(self, preset=True):
        config = self.base / "preset.json"
        config.write_text("{}")
        easytier = self.base / "bundle"
        easytier.mkdir()
        (easytier / "LICENSE").touch()
        (easytier / "easytier-core").touch(mode=0o755)
        args = ["macos.py", "--version", "0.1.0", "--output-dir", str(self.base),
                "--easytier-dir", str(easytier)]
        if preset:
            args.extend(["--config", str(config)])

        # Capture exactly what the native Apple tools receive on a Linux host.
        def apple_tool(command, *, check):
            self.assertTrue(check)
            if command[0] == "pkgbuild":
                self.assertEqual(command[command.index("--ownership") + 1], "recommended")
                self.assertEqual(command[command.index("--install-location") + 1], "/")
                components = command[command.index("--component-plist") + 1]
                app, = plistlib.loads(Path(components).read_bytes())
                self.assertEqual(app["RootRelativeBundlePath"], "Applications/EverNet.app")
                self.assertIs(app["BundleIsRelocatable"], False)
                self.assertEqual(app["BundleOverwriteAction"], "upgrade")
                shutil.copytree(command[command.index("--root") + 1], self.root)
                shutil.copytree(command[command.index("--scripts") + 1], self.scripts)
                Path(command[-1]).write_bytes(b"component")
            else:
                self.assertEqual(command[0], "productbuild")
                requirements = Path(command[command.index("--product") + 1])
                self.assertEqual(plistlib.loads(requirements.read_bytes())["arch"], ["arm64"])
                component = Path(command[command.index("--package") + 1])
                self.assertEqual(component.read_bytes(), b"component")
                Path(command[-1]).write_bytes(b"product")

        with patch.dict(sys.modules, common=Mock(build_runtime=fixture_runtime)), \
                patch.object(sys, "argv", args), patch("platform.system", return_value="Darwin"), \
                patch("platform.machine", return_value="arm64"), patch("subprocess.run", apple_tool):
            runpy.run_path(str(HERE / "macos.py"), run_name="__main__")

    def test_application_and_checksum(self):
        self.build()
        pkg = self.base / "EverNet-0.1.0-macos-arm64.pkg"
        digest = hashlib.sha256(b"product").hexdigest()
        self.assertEqual(pkg.read_bytes(), b"product")
        self.assertEqual(pkg.with_suffix(".pkg.sha256").read_text(), f"{digest}  {pkg.name}\n")
        info = plistlib.loads((self.contents / "Info.plist").read_bytes())
        self.assertEqual(info["CFBundlePackageType"], "APPL")
        self.assertEqual(info["CFBundleIdentifier"], "internal.evernet.desktop")
        self.assertEqual(info["CFBundleVersion"], "0.1.0")
        self.assertEqual(info["CFBundleExecutable"], "EverNet")
        self.assertEqual(info["CFBundleShortVersionString"], "0.1.0")
        self.assertTrue(info["NSMicrophoneUsageDescription"])
        runtime = self.contents / "MacOS"
        for name in ("EverNet", "evernet-matrix-helper", "easytier/easytier-core"):
            self.assertTrue((runtime / name).stat().st_mode & stat.S_IXUSR)
        self.assertTrue((runtime / "web/dist/index.html").is_file())
        self.assertTrue((runtime / "easytier/LICENSE").is_file())
        self.assertEqual((runtime / "config.json").read_text(), "{}")

    def test_system_mesh_payload(self):
        previous = os.umask(0o077)
        try:
            self.build(preset=False)
        finally:
            os.umask(previous)
        self.assertEqual(stat.S_IMODE(self.contents.stat().st_mode), 0o755)
        self.assertEqual(stat.S_IMODE((self.contents / "Info.plist").stat().st_mode), 0o644)
        self.assertFalse((self.contents / "MacOS/config.json").exists())
        self.assertFalse((self.contents / "MacOS/evernet-tun-helper").exists())
        helper = self.root / HELPER.lstrip("/")
        self.assertEqual(stat.S_IMODE(helper.stat().st_mode), 0o755)
        daemons = self.root / "Library/LaunchDaemons"
        self.assertEqual(len(list(daemons.iterdir())), 2)
        for label in (LABEL, LABEL + "-request"):
            path = daemons / (label + ".plist")
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o644)
            job = plistlib.loads(path.read_bytes())
            self.assertEqual(job["Label"], label)
            self.assertEqual(job["UserName"], "root")
            if label == LABEL:
                self.assertEqual(job["ProgramArguments"], [HELPER, "cleanup"])
                self.assertIs(job["RunAtLoad"], True)
            else:
                self.assertEqual(job["ProgramArguments"], [HELPER, "cleanup-request"])
                self.assertEqual(job["inetdCompatibility"], {"Wait": False})
                self.assertEqual(job["Sockets"]["Listeners"], {
                    "SockType": "stream", "SockPathMode": 0o666,
                    "SockPathName": "/private/var/run/evernet-mesh-cleanup.sock",
                })

    def lifecycle(self):
        self.build()
        post = self.scripts / "postinstall"
        uninstall = self.root / "Library/PrivilegedHelperTools/evernet-uninstall"
        for script in (post, uninstall):
            self.assertEqual(stat.S_IMODE(script.stat().st_mode), 0o755)
            subprocess.run(["/bin/sh", "-n", script], check=True)

        # Run copies with system operations confined to this disposable payload.
        state = self.base / "services"
        state.mkdir()
        helper = self.root / HELPER.lstrip("/")
        helper.write_text("""#!/bin/sh
set -eu
test "$#" = 1 && test "$1" = cleanup || exit 31
test -f payload/Library/LaunchDaemons/internal.evernet.mesh-cleanup.plist || exit 33
test -f payload/Library/LaunchDaemons/internal.evernet.mesh-cleanup-request.plist || exit 34
echo cleanup >> calls
if [ -n "${cleanup_status:-}" ]; then exit "$cleanup_status"; fi
# Like the Darwin helper, leave a live lease untouched and still return success.
marker=payload/private/etc/.evernet-resolver-lease
resolver=payload/private/etc/resolver/evernet.internal
if [ ! -f live ] && [ -f "$marker" ]; then
    if [ "$marker" -ef "$resolver" ]; then rm "$resolver"; fi
    rm "$marker"
fi
""")
        stubs = """
mock_stat() {
    test "$1" = -f && test "$2" = '%u:%g:%p' || return 1
    case "$3" in
        payload/Library/PrivilegedHelperTools) echo "${directory_mode:-0:0:40755}" ;;
        payload/Library/PrivilegedHelperTools/evernet-tun-helper) echo "${helper_mode:-0:0:100755}" ;;
        *) return 1 ;;
    esac
}
mock_launchctl() {
    case "$1" in
        print)
            if [ -n "${probe_error:-}" ]; then
                echo "probe failed" >&2
                return "$probe_error"
            fi
            test -d "$state/${2#system/}" || return 113 ;;
        bootout) rmdir "$state/${2#system/}" ;;
        bootstrap)
            test "$2" = system && test -f "$3" || return 1
            name=${3##*/}
            mkdir "$state/${name%.plist}" ;;
        *) return 1 ;;
    esac
}
mock_chown() {
    test "$1" = root:wheel || return 1
    shift
    printf '%s\\n' "$@" >> owners
}
"""
        def sandbox(script):
            source = script.read_text()
            for path in ("/Library", "/Applications", "/private/etc"):
                source = source.replace(path, "payload" + path)
            source = source.replace("/bin/launchctl", "mock_launchctl")
            source = source.replace("/usr/bin/stat", "mock_stat")
            source = source.replace("/usr/sbin/chown", "mock_chown")
            source = source.replace("/usr/bin/id -u", "echo 0")
            return ["/bin/sh", "-c", stubs + source, script.name]

        install = sandbox(post)
        remove = sandbox(uninstall)
        options = dict(cwd=self.base, env={"state": str(state)})
        return install, remove, options

    def test_probe_errors_stop_install_and_removal(self):
        install, remove, options = self.lifecycle()
        for command in (install + ["pkg", "/", "/"], remove):
            with self.subTest(script=command[3]):
                options["env"]["probe_error"] = "5"
                result = subprocess.run(command, capture_output=True, **options)
                self.assertEqual(result.returncode, 5)
                self.assertIn(b"probe failed", result.stderr)
                self.assertEqual(list((self.base / "services").iterdir()), [])
                self.assertEqual(len(list(self.root.glob("Library/LaunchDaemons/*"))), 2)
                self.assertTrue((self.root / HELPER.lstrip("/")).exists())

    def test_cleanup_failure_preserves_payload_for_retry(self):
        install, remove, options = self.lifecycle()
        subprocess.run(install + ["pkg", "/", "/"], check=True, **options)
        options["env"]["cleanup_status"] = "42"
        self.assertEqual(subprocess.run(remove, **options).returncode, 42)
        self.assertEqual({p.name for p in (self.base / "services").iterdir()}, {LABEL, LABEL + "-request"})
        self.assertTrue((self.root / HELPER.lstrip("/")).exists())
        self.assertTrue(self.contents.exists())
        self.assertEqual(len(list(self.root.glob("Library/LaunchDaemons/*"))), 2)
        del options["env"]["cleanup_status"]
        subprocess.run(remove, check=True, **options)
        self.assertEqual((self.base / "calls").read_text().splitlines(), ["cleanup", "cleanup"])
        self.assertFalse(self.contents.exists())

    def test_live_resolver_lease_preserves_jobs_until_retry(self):
        install, remove, options = self.lifecycle()
        subprocess.run(install + ["pkg", "/", "/"], check=True, **options)
        marker = self.root / "private/etc/.evernet-resolver-lease"
        resolver = marker.parent / "resolver/evernet.internal"
        resolver.parent.mkdir(parents=True)
        marker.touch()
        resolver.hardlink_to(marker)
        live = self.base / "live"
        live.touch()

        result = subprocess.run(remove, capture_output=True, **options)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(b"System Mesh", result.stderr)
        self.assertEqual((self.base / "calls").read_text().splitlines(), ["cleanup"])
        self.assertTrue(marker.samefile(resolver))
        self.assertEqual({p.name for p in (self.base / "services").iterdir()}, {LABEL, LABEL + "-request"})
        self.assertEqual(len(list(self.root.glob("Library/LaunchDaemons/*"))), 2)
        self.assertTrue((self.root / HELPER.lstrip("/")).is_file())
        self.assertTrue(self.contents.exists())

        live.unlink()
        subprocess.run(remove, check=True, **options)
        self.assertFalse(marker.exists())
        self.assertFalse(resolver.exists())
        self.assertEqual(list((self.base / "services").iterdir()), [])
        self.assertFalse((self.root / HELPER.lstrip("/")).exists())
        self.assertFalse(self.contents.exists())

    def test_uninstall_rejects_untrusted_helper(self):
        _, remove, options = self.lifecycle()
        helper = self.root / HELPER.lstrip("/")
        saved = helper.rename(helper.with_name("saved"))
        helper.symlink_to(saved)
        self.assertNotEqual(subprocess.run(remove, **options).returncode, 0)
        helper.unlink()
        saved.rename(helper)
        options["env"]["directory_mode"] = "0:0:40777"
        self.assertNotEqual(subprocess.run(remove, **options).returncode, 0)
        del options["env"]["directory_mode"]
        for mode in ("501:0:100755", "0:0:100775", "0:0:104755"):
            options["env"]["helper_mode"] = mode
            self.assertNotEqual(subprocess.run(remove, **options).returncode, 0)
        self.assertFalse((self.base / "calls").exists())

    def test_install_upgrade_and_uninstall(self):
        install, remove, options = self.lifecycle()
        state = self.base / "services"
        uninstall = self.root / "Library/PrivilegedHelperTools/evernet-uninstall"
        self.assertNotEqual(subprocess.run(install + ["pkg", "/", "/Volumes/other"],
                                           **options).returncode, 0)
        self.assertEqual(list(state.iterdir()), [])
        helper = self.root / HELPER.lstrip("/")
        saved = helper.rename(helper.with_name("saved"))
        helper.symlink_to(saved)
        self.assertNotEqual(subprocess.run(install + ["pkg", "/", "/"], **options).returncode, 0)
        self.assertFalse((self.base / "owners").exists())
        helper.unlink()
        saved.rename(helper)
        targets = [self.root / HELPER.lstrip("/"), *self.root.glob("Library/LaunchDaemons/*")]
        for _ in range(2):
            subprocess.run(install + ["pkg", "/", "/"], check=True, **options)
            self.assertEqual({p.name for p in state.iterdir()}, {LABEL, LABEL + "-request"})
            owners = (self.base / "owners").read_text().splitlines()
            for target in targets:
                self.assertIn(str(target.relative_to(self.base)), owners)

        neighbor = self.root / "Applications/Other.app"
        neighbor.touch()
        for _ in range(2):
            subprocess.run(remove, check=True, **options)
            self.assertEqual(list(state.iterdir()), [])
            self.assertTrue(neighbor.exists())
            self.assertEqual((self.base / "calls").read_text().splitlines(), ["cleanup"])
            for target in [*targets, uninstall, self.contents.parent]:
                self.assertFalse(target.exists())
