"""Build the Windows amd64 desktop installer with Inno Setup 6."""

import argparse
import base64
import hashlib
import os
from pathlib import Path
import platform
import re
import shutil
import struct
import subprocess
import sys
import tempfile
from urllib.request import urlopen
from zipfile import ZipFile

sys.dont_write_bytecode = True
from common import ROOT, MATRIX, TUN, build_web, desktop_version_flag, run, stage_easytier, stage_matrix, validate_helper, verify_bundle

HERE = Path(__file__).resolve().parent / "windows"
ZIP_SHA256 = "07c256185d6ee3652e09fa55c0b673e2624b565e02c4b9091c79ca7d2f24ef51"
DLL_SHA256 = "e5da8447dc2c320edc0fc52fa01885c103de8c118481f683643cacc3220dafce"
LICENSES = ROOT / "core/go/cmd/evernet-tun-helper/licenses"


def stage_wintun(app, archive):
    if archive is None:
        archive = app.parent / "wintun.zip"
        with urlopen("https://www.wintun.net/builds/wintun-0.14.1.zip", timeout=60) as response:
            archive.write_bytes(response.read())
    if hashlib.sha256(archive.read_bytes()).hexdigest() != ZIP_SHA256:
        raise ValueError("Wintun archive SHA-256 mismatch")
    with ZipFile(archive) as package:
        dll = package.read("wintun/bin/amd64/wintun.dll")
        license_text = package.read("wintun/LICENSE.txt")
    if hashlib.sha256(dll).hexdigest() != DLL_SHA256:
        raise ValueError("Wintun DLL SHA-256 mismatch")
    (app / "wintun.dll").write_bytes(dll)
    (app / "licenses").mkdir()
    (app / "licenses/Wintun-0.14.1.txt").write_bytes(license_text)
    for name in ("GPL-2.0.txt", "Go-Sys.txt"):
        shutil.copyfile(LICENSES / name, app / "licenses" / name)
    shutil.copyfile(ROOT / "THIRD_PARTY_LICENSES.md", app / "THIRD_PARTY_LICENSES.md")


def validate_amd64(path):
    with path.open("rb") as image:
        header = image.read(64)
        if len(header) != 64 or not header.startswith(b"MZ"):
            raise ValueError(f"invalid executable: {path.name}")
        image.seek(struct.unpack_from("<I", header, 60)[0])
        if image.read(6) != b"PE\0\0\x64\x86":
            raise ValueError(f"expected Windows amd64: {path.name}")


def needs_crt(binary):
    output = subprocess.check_output(["dumpbin.exe", "/nologo", "/dependents", binary])
    imports = {line.strip() for line in output.lower().splitlines() if line.strip().endswith(b".dll")}
    if not imports:
        raise ValueError(f"cannot determine DLL imports for {binary.name}")
    runtime = {name for name in imports if name.startswith((b"vcruntime", b"msvcp", b"concrt"))}
    if runtime - {b"vcruntime140.dll"}:
        raise ValueError(f"unsupported MSVC runtime imports for {binary.name}: {sorted(runtime)}")
    return bool(runtime)


def stage_crt(app):
    matrix = needs_crt(app / (MATRIX + ".exe"))
    core = needs_crt(app / "easytier/easytier-core.exe")
    cli = needs_crt(app / "easytier/easytier-cli.exe")
    if not (matrix or core or cli):
        return
    redist = os.environ.get("VCToolsRedistDir")
    if not redist:
        raise ValueError("set VCToolsRedistDir using the x64 Visual Studio developer shell")
    sources = list(Path(redist).glob("x64/Microsoft.VC14[0-9].CRT/vcruntime140.dll"))
    if len(sources) != 1:
        raise ValueError("expected one x64 vcruntime140.dll under VCToolsRedistDir")
    destinations = [app] if matrix else []
    if core or cli:
        # Inno installs this beside EasyTier without modifying the pinned bundle.
        destinations.append(app.parent / "crt")
    for destination in destinations:
        destination.mkdir(exist_ok=True)
        dll = destination / "vcruntime140.dll"
        shutil.copyfile(sources[0], dll)
        validate_amd64(dll)
        # Let Windows PowerShell 5.1 build its own module path when launched from pwsh.
        run("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
            "-File", HERE / "verify-crt.ps1", dll, PSModulePath=None)


def validate_runtime(app):
    for name in ("EverNet.exe", MATRIX + ".exe", TUN + ".exe", "wintun.dll",
                 "easytier/easytier-core.exe", "easytier/easytier-cli.exe"):
        validate_amd64(app / name)
    validate_helper(app / (MATRIX + ".exe"))
    for name in ("web/dist/index.html", "web/dist/app.js", "web/dist/theme-init.js",
                 "web/dist/styles.css", "THIRD_PARTY_LICENSES.md", "licenses/GPL-2.0.txt",
                 "licenses/Wintun-0.14.1.txt", "easytier/licenses/LGPL-3.0.txt",
                 "easytier/licenses/GPL-3.0.txt", "easytier/README.md",
                 "easytier/easytier-v2.7.1-corresponding-source.tar.gz"):
        path = app / name
        if not path.is_file() or not path.stat().st_size:
            raise ValueError(f"missing runtime file: {name}")
    for path in app.rglob("*"):
        if path.is_symlink() or (hasattr(path, "is_junction") and path.is_junction()):
            raise ValueError(f"unexpected link in runtime: {path}")


def build_runtime(app, args):
    version_flag = desktop_version_flag(args.version)
    app.mkdir()
    stage_wintun(app, args.wintun_zip)
    if args.config:
        shutil.copyfile(args.config, app / "config.json")
        run("go", "run", "./tools/packaging/validate.go", "--config", app, EVERNET_DATA_DIR="")
    stage_easytier(app / "easytier", args.easytier_dir, ".exe")
    if args.easytier_dir:
        verify_bundle(app / "easytier", args.easytier_sha256)
    build_web(app)
    flags = ("go", "build", "-trimpath", "-buildvcs=false")
    run(*flags, f"-ldflags=-H=windowsgui {version_flag}", "-o", app / "EverNet.exe", "./apps/desktop")
    run(*flags, "-o", app / (TUN + ".exe"), "./core/go/cmd/evernet-tun-helper", CGO_ENABLED="0")

    stage_matrix(app / (MATRIX + ".exe"))
    validate_runtime(app)
    stage_crt(app)


def compile_installer(stage, version, output):
    # Embed the same script in Setup and Uninstall without quoting PowerShell as Pascal.
    script = base64.b64encode((HERE / "lifecycle.ps1").read_bytes()).decode("ascii")
    chunks = [f"'{script[i:i+128]}'" for i in range(0, len(script), 128)]
    (stage / "lifecycle.inc").write_text(" +\n".join(chunks) + ";\n", encoding="ascii")
    compiler = shutil.which("ISCC.exe") or Path(os.environ["ProgramFiles(x86)"]) / "Inno Setup 6/ISCC.exe"
    run(compiler, "/Qp", f"/DVersion={version}", f"/DStage={stage}", f"/O{stage}", HERE / "windows.iss")
    installer = stage / f"EverNet-{version}-windows-amd64.exe"
    digest = hashlib.sha256(installer.read_bytes()).hexdigest()
    checksum = installer.with_suffix(".exe.sha256")
    checksum.write_text(f"{digest}  {installer.name}\n", encoding="ascii", newline="\n")
    installer.replace(output / installer.name)
    checksum.replace(output / checksum.name)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True)
    parser.add_argument("--output-dir", required=True, type=Path)
    parser.add_argument("--config", type=Path)
    parser.add_argument("--easytier-dir", type=Path)
    parser.add_argument("--easytier-sha256", help=(
        "Trusted build digest for --easytier-dir: SHA256 of sorted UTF-8 relative POSIX "
        "paths, each followed by NUL and the raw 32-byte file SHA256"))
    parser.add_argument("--wintun-zip", type=Path)
    args = parser.parse_args()
    if bool(args.easytier_dir) != bool(args.easytier_sha256):
        parser.error("--easytier-dir requires an independent --easytier-sha256 and vice versa")
    if sys.platform != "win32" or platform.machine().lower() != "amd64":
        parser.error("requires a native Windows amd64 builder")
    if not re.fullmatch(r"\d+\.\d+\.\d+(?:-[a-zA-Z0-9]+(?:[.-][a-zA-Z0-9]+)*)?", args.version, re.ASCII):
        parser.error("invalid release version")
    args.output_dir.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=args.output_dir) as tmp:
        stage = Path(tmp).resolve()
        build_runtime(stage / "app", args)
        compile_installer(stage, args.version, args.output_dir)


if __name__ == "__main__":
    main()
