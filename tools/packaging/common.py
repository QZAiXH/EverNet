"""Build the native runtime shared by the desktop installers."""

import hashlib
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[2]
MATRIX = "evernet-matrix-helper"
TUN = "evernet-tun-helper"


def run(*args, cwd=ROOT, **env):
    child_env = {**os.environ, "GOWORK": "off", **env}
    removed = {key.casefold() for key, value in env.items() if value is None}
    if removed:
        child_env = {key: value for key, value in child_env.items() if key.casefold() not in removed}
    subprocess.run(args, cwd=cwd, check=True, env=child_env)


def rust(*args, cwd=ROOT):
    wrapper = []
    if sys.platform == "linux" and shutil.which("evernet-cache") and not os.getenv("EVERNET_CACHE_SLOT"):
        wrapper = ["evernet-cache"]
    run(*wrapper, *args, cwd=cwd)


def build_web(destination):
    # Build in isolation so npm ci and stale dist files cannot affect other builds.
    with tempfile.TemporaryDirectory() as tmp:
        for name in ("protocol/gen/ts", "packages/shared-ts", "apps/desktop/web"):
            shutil.copytree(ROOT / name, Path(tmp) / name,
                            ignore=shutil.ignore_patterns("node_modules", "dist", "coverage", "junit.xml"))
        web = Path(tmp) / "apps/desktop/web"
        npm = "npm.cmd" if sys.platform == "win32" else "npm"
        run(npm, "ci", "--prefer-offline", "--no-audit", "--no-fund", cwd=web)
        run(npm, "run", "build", cwd=web)
        shutil.copytree(web / "dist", destination / "web/dist")


def bundle_digest(bundle):
    """Bind the staged pair, source and all notices to an independent build record."""
    digest = hashlib.sha256()
    files = sorted(path.relative_to(bundle).as_posix() for path in bundle.rglob("*") if path.is_file())
    for name in files:
        digest.update(name.encode("utf-8") + b"\0")
        with (bundle / name).open("rb") as source:
            digest.update(hashlib.file_digest(source, "sha256").digest())
    return digest.hexdigest()


def verify_bundle(bundle, expected):
    if bundle_digest(bundle) != expected.lower():
        raise ValueError("EasyTier directory SHA-256 mismatch")


def stage_easytier(destination, bundle, suffix=""):
    if bundle is None:
        rust(sys.executable, ROOT / "core/go/easytier-dist/build.py", destination)
    else:
        destination.mkdir()
        for name in ("easytier-core" + suffix, "easytier-cli" + suffix, "evernet-easytier.json", "README.md",
                     "THIRD-PARTY.json", "toolchain.log", "easytier-v2.7.1-corresponding-source.tar.gz"):
            shutil.copyfile(bundle / name, destination / name)
        shutil.copytree(bundle / "licenses", destination / "licenses", symlinks=True)
    for name in ("LGPL-3.0.txt", "GPL-3.0.txt", "Rust-COPYRIGHT-library.html", "upstream-notices/index.json"):
        path = destination / "licenses" / name
        if not path.is_file() or not path.stat().st_size:
            raise ValueError(f"missing EasyTier notice: {name}")
    for name in ("easytier-core" + suffix, "easytier-cli" + suffix):
        (destination / name).chmod(0o755)
    run("go", "run", "./tools/packaging/validate.go", destination)


def validate_helper(path):
    helper = path.read_bytes()
    markers = (b"EVERNET_VERIFY_VAULT_KEY", b"EVERNET_VERIFY_KEYCHAIN_PASSWORD",
               b"verify-s1", b"verify-linux-vault")
    if any(marker in helper for marker in markers):
        raise ValueError("Matrix helper contains verification features")


def stage_matrix(destination):
    source = os.environ.get("EVERNET_PACKAGE_MATRIX")
    expected = os.environ.get("EVERNET_PACKAGE_MATRIX_SHA256")
    if source is not None or expected is not None:
        if not source or not expected:
            raise ValueError("Matrix helper requires a path and independent SHA-256")
        if not Path(source).stat().st_size:
            raise ValueError("Empty Matrix helper")
        shutil.copyfile(source, destination)
        with destination.open("rb") as stream:
            if hashlib.file_digest(stream, "sha256").hexdigest() != expected.lower():
                raise ValueError("Matrix helper SHA-256 mismatch")
    elif sys.platform == "win32":
        workspace = ROOT / "core/rust"
        run("cargo", "build", "--release", "--locked", "--no-default-features", "-p", MATRIX, cwd=workspace)
        target = workspace / os.getenv("CARGO_TARGET_DIR", "target")
        shutil.copyfile(target / "release" / (MATRIX + ".exe"), destination)
    else:
        # Copy before the cache slot is released, including on a Cargo cache hit.
        rust("sh", "-ec", """
            cargo build --release --locked --no-default-features -p evernet-matrix-helper
            cp "${CARGO_TARGET_DIR:-target}/release/evernet-matrix-helper" "$1"
        """, "build-matrix", destination, cwd=ROOT / "core/rust")


def valid_desktop_version(version):
    # The Debian input grammar also covers Windows releases and numeric macOS versions.
    return len(version) <= 64 and re.fullmatch(r"[0-9][0-9A-Za-z.+~]*(?:-[0-9A-Za-z.+~]+)*", version) is not None


def desktop_version_flag(version):
    if not valid_desktop_version(version):
        raise ValueError("invalid desktop version")
    return f"-X github.com/QZAiXH/EverNet/core/go/internal/diaglog.buildVersion={version}"


def build_runtime(destination: Path, config: Path | None, easytier_dir: Path | None,
                  easytier_sha256: str | None, version: str):
    version_flag = desktop_version_flag(version)
    destination = destination.resolve()
    destination.mkdir(parents=True, exist_ok=True)
    destination.chmod(0o755)
    stage_easytier(destination / "easytier", easytier_dir)
    if easytier_sha256 is not None:
        verify_bundle(destination / "easytier", easytier_sha256)
    build_web(destination)
    flags = ("go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false")
    run(*flags, f"-ldflags={version_flag}", "-o", destination / "EverNet", "./apps/desktop", CGO_ENABLED="1")
    run(*flags, "-o", destination / TUN, "./core/go/cmd/evernet-tun-helper", CGO_ENABLED="0")

    stage_matrix(destination / MATRIX)
    validate_helper(destination / MATRIX)

    if config is not None:
        shutil.copyfile(config, destination / "config.json")

    executables = {"EverNet", MATRIX, TUN, "easytier/easytier-core", "easytier/easytier-cli"}
    for path in destination.rglob("*"):
        if path.is_symlink():
            raise ValueError(f"unexpected link in runtime: {path}")
        executable = path.relative_to(destination).as_posix() in executables
        path.chmod(0o755 if path.is_dir() or executable else 0o644)
