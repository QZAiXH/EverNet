"""Build the native runtime shared by the desktop installers."""

import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[2]
MATRIX = "evernet-matrix-helper"
TUN = "evernet-tun-helper"


def run(*args, cwd=ROOT, **env):
    subprocess.run(args, cwd=cwd, check=True, env={**os.environ, "GOWORK": "off", **env})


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


def build_runtime(destination: Path, config: Path | None, easytier_dir: Path | None):
    destination = destination.resolve()
    destination.mkdir(parents=True, exist_ok=True)
    destination.chmod(0o755)
    stage_easytier(destination / "easytier", easytier_dir)
    build_web(destination)
    flags = ("go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-o")
    run(*flags, destination / "EverNet", "./apps/desktop", CGO_ENABLED="1")
    run(*flags, destination / TUN, "./core/go/cmd/evernet-tun-helper", CGO_ENABLED="0")

    # Copy before the cache slot is released, including on a Cargo cache hit.
    rust("sh", "-ec", """
        cargo build --release --locked --no-default-features -p evernet-matrix-helper
        cp "${CARGO_TARGET_DIR:-target}/release/evernet-matrix-helper" "$1"
    """, "build-matrix", destination / MATRIX, cwd=ROOT / "core/rust")

    validate_helper(destination / MATRIX)

    if config is not None:
        shutil.copyfile(config, destination / "config.json")

    executables = {"EverNet", MATRIX, TUN, "easytier/easytier-core", "easytier/easytier-cli"}
    for path in destination.rglob("*"):
        if path.is_symlink():
            raise ValueError(f"unexpected link in runtime: {path}")
        executable = path.relative_to(destination).as_posix() in executables
        path.chmod(0o755 if path.is_dir() or executable else 0o644)
