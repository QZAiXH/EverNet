#!/usr/bin/env python3

import argparse
import gzip
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import shutil
import subprocess
import tarfile
import tempfile
import tomllib


HERE = Path(__file__).resolve().parent
UPSTREAM = "https://github.com/EasyTier/EasyTier.git"
VERSION = "v2.7.1"
REVISION = "0d9c52b169dc2112687ddefcf571cd01d383193c"
PATCH_SHA256 = "57ca3aa703e34f42c2ca5bc366df057b1da694797bcd60b52feb542e431cbfdb"
PATCH = HERE / "overlay-only.patch"
MANAGEMENT_PATCH_SHA256 = "45ab56eca2f924a57fa74fb829c03d2ec48bbe19c027bcc4ab8915da0ef190bf"
MANAGEMENT_PATCH = HERE / "private-management.patch"
UPSTREAM_NOTICES = HERE / "upstream-notices"
TOOLCHAIN = "+1.96.0"
BINARIES = ("easytier-core", "easytier-cli")


def run(*args, cwd=None, **kwargs):
    return subprocess.run(args, cwd=cwd, check=True, **kwargs)


def text(*args, cwd=None):
    return run(*args, cwd=cwd, capture_output=True, encoding="utf-8").stdout.strip()


def sha256(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def platform_for(host):
    if host == "x86_64-pc-windows-msvc":
        return "windows", "amd64"
    cpu = host.split("-", 1)[0]
    goarch = {"aarch64": "arm64", "x86_64": "amd64"}.get(cpu)
    goos = next((name for name in ("darwin", "linux") if name in host), None)
    if not goos or not goarch:
        raise SystemExit(f"当前原生 Rust 目标缺少发行平台映射 {host}")
    return goos, goarch


def prepare_source(source, local_repo):
    patches = ((PATCH, PATCH_SHA256), (MANAGEMENT_PATCH, MANAGEMENT_PATCH_SHA256))
    for patch, checksum in patches:
        if sha256(patch) != checksum:
            raise SystemExit(f"{patch.name} 的 SHA-256 与固定值不符")
    if local_repo:
        run("git", "clone", "--shared", "--no-checkout", local_repo, source)
    else:
        run("git", "init", "--quiet", source)
        run("git", "fetch", "--depth", "1", UPSTREAM, REVISION, cwd=source)
    run("git", "config", "core.autocrlf", "false", cwd=source)
    run("git", "checkout", "--quiet", "--detach", REVISION, cwd=source)
    if text("git", "rev-parse", "HEAD", cwd=source) != REVISION:
        raise SystemExit("源码提交与固定版本不符")
    if text("git", "status", "--porcelain", cwd=source):
        raise SystemExit("固定源码副本存在改动")
    for patch, _ in patches:
        run("git", "apply", "--check", patch, cwd=source)
        run("git", "apply", patch, cwd=source)


def feature_args(source, host):
    if platform_for(host)[0] != "windows":
        return []
    # FakeTCP links pnet_datalink against Packet.dll even for ordinary TCP.
    with (source / "easytier" / "Cargo.toml").open("rb") as manifest:
        features = tomllib.load(manifest)["features"]["default"]
    features.remove("faketcp")
    return ["--no-default-features", "--features", ",".join(features)]


def binary_manifest(output, artifacts, host):
    goos, goarch = platform_for(host)
    suffix = ".exe" if goos == "windows" else ""
    core, cli = (name + suffix for name in BINARIES)
    for binary in (core, cli):
        shutil.copy2(artifacts / binary, output)
    manifest = {
        "version": VERSION,
        "revision": REVISION,
        "patch_sha256": PATCH_SHA256,
        "management_patch_sha256": MANAGEMENT_PATCH_SHA256,
        "goos": goos,
        "goarch": goarch,
        "core_sha256": sha256(output / core),
        "cli_sha256": sha256(output / cli),
    }
    (output / "evernet-easytier.json").write_text(
        json.dumps(manifest, separators=(",", ":")) + "\n", encoding="utf-8"
    )


def source_filter(member):
    if ".git" in PurePosixPath(member.name).parts:
        return None
    # Fresh checkouts vary in timestamps, ownership and umask. Preserve executable bits.
    member.mtime = member.uid = member.gid = 0
    member.uname = member.gname = ""
    if member.isfile() or member.isdir():
        member.mode = 0o755 if member.isdir() or member.mode & 0o111 else 0o644
    return member


def license_paths(package_dir, source_root, license_file):
    prefixes = ("license", "licence", "copying", "copyright", "notice", "unlicense", "patents")
    paths = {
        path for directory in {package_dir, source_root}
        for path in directory.rglob("*")
        if path.is_file() and (path.name.lower().startswith(prefixes)
                               or path.parent.name.lower() == "licenses")
        and ".git" not in path.relative_to(directory).parts
    }
    if license_file:
        paths.add(package_dir / license_file)
    return sorted({path.resolve() for path in paths
                   if path.is_file() and path.resolve().is_relative_to(source_root)})


def upstream_notices(package, licenses):
    index = json.loads((UPSTREAM_NOTICES / "index.json").read_text(encoding="utf-8"))
    package_key = f"{package['name']}@{package.get('version')}"
    bundled = licenses / UPSTREAM_NOTICES.name
    for entry in index:
        if package_key in entry["packages"]:
            for filename in entry["files"].values():
                shutil.copy2(UPSTREAM_NOTICES / filename, bundled)
                yield (bundled / filename).relative_to(licenses.parent).as_posix()


def write_source_and_notices(output, source, messages, sysroot, toolchain_info):
    compiled = {}
    with messages.open(encoding="utf-8") as stream:
        for line in stream:
            if not line.startswith("{"):
                continue
            event = json.loads(line)
            if event["reason"] != "compiler-artifact":
                continue
            key = event["package_id"]
            manifest, kinds = compiled.setdefault(key, (Path(event["manifest_path"]), set()))
            if manifest != Path(event["manifest_path"]):
                raise SystemExit(f"同一 Cargo 包对应多个源码路径 {key}")
            kinds.update(event["target"]["kind"])
    if not compiled:
        raise SystemExit("缺少成功编译的 Cargo 依赖清单")

    licenses = output / "licenses"
    licenses.mkdir()
    (licenses / UPSTREAM_NOTICES.name).mkdir()
    shutil.copy2(UPSTREAM_NOTICES / "index.json", licenses / UPSTREAM_NOTICES.name)
    shutil.copy2(source / "LICENSE", licenses / "LGPL-3.0.txt")
    shutil.copy2(HERE / "GPL-3.0.txt", licenses)
    shutil.copy2(sysroot / "share" / "doc" / "rust" / "COPYRIGHT-library.html",
                 licenses / "Rust-COPYRIGHT-library.html")

    roots = {source: "EasyTier"}
    dependency_list = []
    with (
        (output / f"easytier-{VERSION}-corresponding-source.tar.gz").open("wb") as raw,
        gzip.GzipFile(filename="", mode="wb", fileobj=raw, compresslevel=3, mtime=0) as compressed,
        tarfile.open(fileobj=compressed, mode="w") as archive,
    ):
        archive.add(source, "EasyTier", filter=source_filter)
        for package_id, (manifest, kinds) in sorted(compiled.items()):
            package_dir = manifest.parent
            package = tomllib.loads(manifest.read_text(encoding="utf-8"))["package"]
            if package_dir.is_relative_to(source):
                root = source
                recorded_id = "workspace:" + manifest.relative_to(source).as_posix()
            elif package_id.startswith("git+"):
                root = Path(text("git", "rev-parse", "--show-toplevel", cwd=package_dir))
                recorded_id = package_id
            else:
                root = package_dir
                recorded_id = package_id
            if root not in roots:
                if package_id.startswith("git+"):
                    commit = text("git", "rev-parse", "HEAD", cwd=root)
                    archive_path = f"dependency-sources/git/{root.parent.name}/{commit}"
                else:
                    archive_path = f"dependency-sources/registry/{root.name}"
                roots[root] = archive_path
                archive.add(root, archive_path, filter=source_filter)

            license_name = package.get("license")
            license_file = package.get("license-file")
            if isinstance(license_name, dict) or isinstance(license_file, dict):
                workspace = tomllib.loads((root / "Cargo.toml").read_text(encoding="utf-8"))
                inherited = workspace["workspace"]["package"]
                if isinstance(license_name, dict):
                    license_name = inherited["license"]
                if isinstance(license_file, dict):
                    license_file = os.path.relpath(root / inherited["license-file"], package_dir)
            notices = []
            if root != source:
                notice_paths = license_paths(package_dir, root, license_file)
                if package["name"] == "prost-wkt-types":
                    notice_paths.extend(sorted(package_dir.glob("proto/google/protobuf/*.proto")))
                for notice in notice_paths:
                    relative = notice.relative_to(root)
                    destination = licenses / roots[root] / relative
                    destination.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copy2(notice, destination)
                    notices.append(destination.relative_to(output).as_posix())
                notices.extend(upstream_notices(package, licenses))
            else:
                notices.append("licenses/LGPL-3.0.txt")
            dependency_list.append({
                "cargo_package": recorded_id,
                "name": package["name"],
                "license": license_name,
                "license_file": license_file,
                "targets": sorted(kinds),
                "source_manifest": f"{roots[root]}/{manifest.relative_to(root).as_posix()}",
                "notices": notices,
            })

        inventory = output / "THIRD-PARTY.json"
        inventory.write_text(json.dumps(dependency_list, indent=2) + "\n", encoding="utf-8")
        for path in (PATCH, MANAGEMENT_PATCH, HERE / "build.py", HERE / "README.md", HERE / "GPL-3.0.txt",
                     UPSTREAM_NOTICES, inventory, toolchain_info):
            archive.add(path, path.name, filter=source_filter)


def main():
    parser = argparse.ArgumentParser(description="从审定源码构建并打包同源 EasyTier 原生发行")
    parser.add_argument("output", type=Path, help="尚不存在的发行输出目录")
    parser.add_argument("--source", type=Path, help="可复用的上游 Git 对象库")
    parser.add_argument("--offline", action="store_true", help="只使用已有 Cargo 缓存")
    parser.add_argument("--target-dir", type=Path, help="复用受信任的独立 Cargo 编译目录")
    args = parser.parse_args()
    output = args.output.resolve()
    if output.exists():
        parser.error(f"输出目录已存在 {output}")
    if args.offline and not args.source:
        parser.error("--offline 需要提供本地 --source")

    toolchain = text("rustc", TOOLCHAIN, "-Vv")
    host = next(line.removeprefix("host: ") for line in toolchain.splitlines()
                if line.startswith("host: "))
    platform_for(host)
    sysroot = Path(text("rustc", TOOLCHAIN, "--print", "sysroot"))
    if not (sysroot / "share" / "doc" / "rust" / "COPYRIGHT-library.html").is_file():
        raise SystemExit(f"Rust 工具链缺少随包运行库版权文件 {sysroot}")

    work = Path(tempfile.mkdtemp(prefix="evernet-easytier-release.")).resolve()
    print(f"构建目录 {work}", flush=True)
    if not args.target_dir:
        print(f"构建日志 {work / 'build.log'}", flush=True)
    source = work / "source"
    prepare_source(source, args.source.resolve() if args.source else None)
    toolchain_info = work / "toolchain.log"
    toolchain_info.write_text(toolchain + "\n" + text("protoc", "--version") + "\n", encoding="utf-8")
    target_dir = args.target_dir.resolve() if args.target_dir else work / "target"
    messages = work / "cargo-artifacts.jsonl"
    command = ["cargo", TOOLCHAIN, "build", "--release", "--locked", "--target", host,
               "--package", "easytier", "--bin", BINARIES[0], "--bin", BINARIES[1],
               "--message-format=json-render-diagnostics", *feature_args(source, host)]
    if args.offline:
        command.append("--offline")
    # Hosted builds need live Cargo progress and errors during long native compiles.
    with messages.open("w", encoding="utf-8") as stdout, (work / "build.log").open("w") as log:
        stderr = None if args.target_dir else log
        run(*command, cwd=source, env={**os.environ, "CARGO_TARGET_DIR": str(target_dir)},
            stdout=stdout, stderr=stderr)

    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix=".easytier-dist-", dir=output.parent) as staging:
        bundle = Path(staging) / "bundle"
        bundle.mkdir()
        binary_manifest(bundle, target_dir / host / "release", host)
        write_source_and_notices(bundle, source, messages, sysroot, toolchain_info)
        shutil.copy2(HERE / "README.md", bundle)
        shutil.copy2(toolchain_info, bundle)
        bundle.rename(output)
    print(f"发行目录 {output}", flush=True)


if __name__ == "__main__":
    main()
