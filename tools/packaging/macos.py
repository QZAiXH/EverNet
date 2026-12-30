"""Build the unsigned EverNet installer on an Apple Silicon Mac."""

import argparse
import hashlib
import platform
import plistlib
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
APP = "Applications/EverNet.app"


def stage(root, args):
    from common import build_runtime

    contents = root / APP / "Contents"
    contents.mkdir(parents=True)
    runtime = contents / "MacOS"
    build_runtime(runtime, args.config, args.easytier_dir, args.easytier_sha256, args.version)

    info = plistlib.loads((ROOT / "apps/desktop/Info.plist").read_bytes())
    info.update(
        CFBundleName="EverNet",
        CFBundleIdentifier="internal.evernet.desktop",
        CFBundleExecutable="EverNet",
        CFBundleInfoDictionaryVersion="6.0",
        CFBundlePackageType="APPL",
        CFBundleShortVersionString=args.version,
        CFBundleVersion=args.version,
        NSHighResolutionCapable=True,
    )
    manifest = contents / "Info.plist"
    manifest.write_bytes(plistlib.dumps(info))
    manifest.chmod(0o644)

    helper = root / "Library/PrivilegedHelperTools/evernet-tun-helper"
    helper.parent.mkdir(parents=True)
    (runtime / helper.name).rename(helper)
    helper.chmod(0o755)
    daemons = root / "Library/LaunchDaemons"
    daemons.mkdir()
    for suffix in ("", "-request"):
        target = daemons / f"internal.evernet.mesh-cleanup{suffix}.plist"
        shutil.copyfile(ROOT / "core/go/cmd/evernet-tun-helper" / target.name, target)
        target.chmod(0o644)
    for directory in [root, *root.rglob("*")]:
        if directory.is_dir():
            directory.chmod(0o755)


def package(work, args):
    root = work / "root"
    scripts = work / "scripts"
    scripts.mkdir()
    stage(root, args)
    uninstall = root / "Library/PrivilegedHelperTools/evernet-uninstall"
    for target in (scripts / "postinstall", uninstall):
        shutil.copyfile(HERE / "macos" / target.name, target)
        target.chmod(0o755)

    # Always replace the fixed application, including obsolete bundled defaults.
    components = work / "components.plist"
    components.write_bytes(plistlib.dumps([{
        "RootRelativeBundlePath": APP,
        "BundleIsRelocatable": False,
        "BundleIsVersionChecked": True,
        "BundleHasStrictIdentifier": True,
        "BundleOverwriteAction": "upgrade",
    }]))
    component = work / "desktop.pkg"
    subprocess.run([
        "pkgbuild", "--root", root, "--install-location", "/",
        "--identifier", "internal.evernet.desktop.pkg", "--version", args.version,
        "--ownership", "recommended", "--component-plist", components,
        "--scripts", scripts, component,
    ], check=True)

    requirements = work / "requirements.plist"
    requirements.write_bytes(plistlib.dumps({"arch": ["arm64"]}))
    name = f"EverNet-{args.version}-macos-arm64.pkg"
    product = work / name
    subprocess.run([
        "productbuild", "--product", requirements, "--package", component, product,
    ], check=True)
    digest = hashlib.sha256()
    with product.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    checksum = work / (name + ".sha256")
    checksum.write_text(f"{digest.hexdigest()}  {name}\n")
    product.replace(args.output_dir / name)
    checksum.replace(args.output_dir / checksum.name)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True)
    parser.add_argument("--output-dir", required=True, type=Path)
    parser.add_argument("--config", type=Path)
    parser.add_argument("--easytier-dir", type=Path)
    parser.add_argument("--easytier-sha256", help="Independent SHA-256 of the staged EasyTier bundle")
    args = parser.parse_args()
    if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", args.version):
        parser.error("expected a numeric version such as 0.1.0")
    if platform.system() != "Darwin" or platform.machine() != "arm64":
        parser.error("requires native macOS arm64")
    args.output_dir.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=args.output_dir) as work:
        package(Path(work).resolve(), args)


if __name__ == "__main__":
    sys.dont_write_bytecode = True
    main()
