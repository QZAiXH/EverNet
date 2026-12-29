"""Build a native EverNet Debian package."""

import argparse
import hashlib
import os
from pathlib import Path
import platform
import re
import subprocess
import sys
import tempfile

sys.dont_write_bytecode = True
from common import build_runtime


def install(path, content, mode=0o644):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    path.chmod(mode)


def stage(root, args):
    app = root / "opt/evernet"
    build_runtime(app, args.config, args.easytier_dir, args.easytier_sha256)
    helper = root / "usr/libexec/evernet-tun-helper"
    helper.parent.mkdir(parents=True)
    (app / helper.name).rename(helper)
    helper.chmod(0o755)
    install(root / "usr/bin/evernet", '#!/bin/sh\nexec /opt/evernet/EverNet "$@"\n', 0o755)
    install(root / "usr/share/applications/evernet.desktop", """[Desktop Entry]
Type=Application
Name=EverNet
Exec=/usr/bin/evernet
Terminal=false
Categories=Network;InstantMessaging;
""")
    install(root / "usr/share/polkit-1/actions/internal.evernet.mesh.policy", """<?xml version="1.0" encoding="UTF-8"?>
<policyconfig>
  <vendor>EverNet</vendor>
  <action id="internal.evernet.mesh">
    <description>Enable EverNet System Mesh</description>
    <description xml:lang="zh_CN">启用 EverNet 系统组网</description>
    <message>Authenticate to configure the virtual interface, routes and DNS for EverNet System Mesh.</message>
    <message xml:lang="zh_CN">需要管理员授权才能为 EverNet 系统组网配置虚拟网卡、路由和 DNS。</message>
    <defaults>
      <allow_any>no</allow_any>
      <allow_inactive>no</allow_inactive>
      <allow_active>auth_admin</allow_active>
    </defaults>
    <annotate key="org.freedesktop.policykit.exec.path">/usr/libexec/evernet-tun-helper</annotate>
  </action>
</policyconfig>
""")
    install(root / "DEBIAN/control", f"""Package: evernet
Version: {args.version}
Architecture: amd64
Section: net
Priority: optional
Maintainer: EverNet <QZAiXH@users.noreply.github.com>
Depends: libc6, libgtk-3-0t64 | libgtk-3-0, libwebkit2gtk-4.1-0, pkexec | policykit-1, polkitd | policykit-1, iproute2, ca-certificates
Recommends: default-dbus-session-bus | dbus-session-bus, gnome-keyring | keepassxc, systemd-resolved
Description: EverNet desktop messaging and system mesh client
""")
    for path in [root, *root.rglob("*")]:
        if path.is_dir():
            path.chmod(0o755)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True)
    parser.add_argument("--output-dir", type=Path, required=True)
    parser.add_argument("--config", type=Path)
    parser.add_argument("--easytier-dir", type=Path)
    parser.add_argument("--easytier-sha256", help="Independent SHA-256 of the staged EasyTier bundle")
    args = parser.parse_args()
    if sys.platform != "linux" or platform.machine() != "x86_64":
        parser.error("requires a native Linux amd64 builder")
    if not re.fullmatch(r"[0-9][0-9A-Za-z.+~]*(?:-[0-9A-Za-z.+~]+)*", args.version):
        parser.error("invalid package version")

    args.output_dir.mkdir(parents=True, exist_ok=True)
    name = f"EverNet-{args.version}-linux-amd64.deb"
    with tempfile.TemporaryDirectory(dir=args.output_dir) as tmp:
        root = Path(tmp) / "root"
        stage(root, args)
        deb = Path(tmp) / name
        subprocess.run(["dpkg-deb", "--root-owner-group", "-Zgzip", "--build", root, deb],
                       env={"SOURCE_DATE_EPOCH": "0", **os.environ}, check=True)
        with deb.open("rb") as stream:
            digest = hashlib.file_digest(stream, "sha256").hexdigest()
        checksum = deb.with_suffix(".deb.sha256")
        install(checksum, f"{digest}  {name}\n")
        deb.replace(args.output_dir / name)
        checksum.replace(args.output_dir / checksum.name)


if __name__ == "__main__":
    main()
