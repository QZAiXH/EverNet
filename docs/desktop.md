# 桌面端安装、配置与双机验证

准备两台独立主机或 [PVE 桌面虚拟机](pve.md)，向管理员领取控制面地址、Matrix 地址、中继参数、每人一枚邀请码和内网测试所需的 CA 公共证书。首次启动前完成信任和配置。

## 1. 获取安装包

从 EverNet 自己的 Release 下载对应平台的包和同版 `SHA256SUMS`。以下用 `1.0.0` 示范，替换为实际三段数字版本。`Release desktop` [工作流](../.github/workflows/release-desktop.yml) 在 `vX.Y.Z` 标签或手动触发时分别原生构建两个平台。手动可填 `version`，默认只产出构件，勾选 `publish` 发布，`prerelease` 标记预发行。Windows 槽位留给阶段 2。

### 从源码构建（可选）

在对应架构的 EverNet 仓库根目录运行。按工作流准备 Git、Go 1.27.4、Node.js 26.1.0 和 npm、Python 3.13.17、rustup、protoc 29.3（将解压后的 bin 加入 PATH）。确保能获取 Go、npm、Cargo 依赖和 EasyTier 源码。安装两套 Rust 工具链，默认使用 1.100.1，定制 EasyTier 需要 1.96.0 的许可文件。

```bash
rustup toolchain install 1.100.1 --profile minimal
rustup default 1.100.1
rustup toolchain install 1.96.0 --profile minimal --component rust-docs
protoc --version
```

Linux amd64 使用带 dpkg-deb 的 Ubuntu 桌面，在仓库根运行以下命令。工作区提供 `evernet-cache` 时，脚本会自行包装 Rust 构建。

```bash
sudo apt-get update
sudo apt-get install -y build-essential mold pkg-config libgtk-3-dev libwebkit2gtk-4.1-dev libssl-dev
python3 tools/packaging/linux.py --version 1.0.0 --output-dir dist
```

macOS arm64 安装 Xcode 命令行工具，确认 `pkgbuild` 和 `productbuild` 可用，再运行以下命令。

```bash
python3 tools/packaging/macos.py --version 1.0.0 --output-dir dist
```

两种脚本均编译前端、桌面宿主、Matrix 助手、EasyTier 和系统组网助手。可追加 `--config /absolute/path/defaults.json` 预置公开默认值。安装目录可被其他用户读取，网络密钥应私下发放。产物在 `dist/`，本地产物使用随包的 `.deb.sha256` 或 `.pkg.sha256` 单文件校验单。

## 2. 校验、安装与卸载

在下载目录执行对应平台命令。Release 校验行应精确匹配一个文件并显示 OK 才继续。本地构建时在 `dist/` 中设置相同的 `pkg` 变量，将下方 grep 管道换成 `sha256sum -c "$pkg.sha256"` 或 `shasum -a 256 -c "$pkg.sha256"`。

**Linux amd64**

```bash
pkg=EverNet-1.0.0-linux-amd64.deb
grep -F "  $pkg" SHA256SUMS | sha256sum -c -
```

运行 `sudo apt install "./$pkg"`。安装器提供 `/usr/bin/evernet`、桌面菜单、`/usr/libexec/evernet-tun-helper` 和 Polkit 策略。卸载前关闭系统组网并退出程序，执行 `sudo apt remove evernet`。

**macOS Apple Silicon**

```bash
pkg=EverNet-1.0.0-macos-arm64.pkg
grep -F "  $pkg" SHA256SUMS | shasum -a 256 -c -
```

阶段 1 安装包未签名、公证。核对来源和校验值后，在 Finder 右键点按 `.pkg`，选择“打开”。若 Gatekeeper 仍拦截，在尝试打开后进入“系统设置 → 隐私与安全性”，对该安装包选择“仍要打开”并认证。安装到启动盘。

安装器部署 `/Library/PrivilegedHelperTools/evernet-tun-helper`，注册 `internal.evernet.mesh-cleanup` 和 `internal.evernet.mesh-cleanup-request` 两个 LaunchDaemon。卸载时关闭系统组网，退出程序，执行 `sudo /Library/PrivilegedHelperTools/evernet-uninstall`。若提示 resolver lease 仍在使用，等活动助手退出后重试，保留清理任务和租约文件。

## 3. 信任局域网 CA

公网使用受信任证书时直接进入配置。内网先通过独立渠道核对 `evernet-ca.crt` 的 SHA-256 指纹，再在每台测试机安装根证书。

- Ubuntu / Debian 将 PEM 文件用 `sudo install -m 0644 evernet-ca.crt /usr/local/share/ca-certificates/evernet-ca.crt` 安装，再执行 `sudo update-ca-certificates`。
- macOS 打开“钥匙串访问”，将证书导入“系统”钥匙串，双击证书，展开“信任”，将 SSL 设为“始终信任”，关闭并认证。
- Windows 测试 VM 在管理员终端执行 `certutil -addstore Root evernet-ca.crt`，在 `certlm.msc` 的“受信任的根证书颁发机构”核对证书。

将下面域名换成管理员提供的两个主机名，在 Linux 或 macOS 检查引导地址和 Matrix 响应。Windows 可用 `curl.exe`。证书错误时核对系统时钟、DNS、证书 SAN、有效期及根证书所在的系统存储。

```bash
curl -fsS https://control.example.com/v1/bootstrap
curl -fsS https://matrix.example.com/_matrix/client/versions
```

## 4. 写入 config.json

每个字段按 **环境变量 > 用户文件 > 安装目录文件 > 内置默认值** 取值。首次安装推荐只写用户文件。创建父目录并限制为当前用户访问，配置文件权限设为 0600。

| 系统 | 用户文件 | 安装目录文件 |
| --- | --- | --- |
| Linux | `~/.evernet/config.json` | `/opt/evernet/config.json` |
| macOS | `~/Library/Application Support/EverNet/config.json` | `/Applications/EverNet.app/Contents/MacOS/config.json` |

若显式设置 `EVERNET_DATA_DIR`，用户文件改为该目录下的 `config.json`。以下示例中，替换域名、密钥占位符和本机 IP。仅走中继时删除最后一项及其前面的逗号。

```json
{
  "control_plane_url": "https://control.example.com",
  "easytier_network_name": "evernet",
  "easytier_network_secret": "REPLACE_WITH_NETWORK_SECRET",
  "easytier_relay": "tcp://control.example.com:11010",
  "s2_direct_listen_ip": "192.0.2.10"
}
```

| JSON 字段 | 桌面环境变量 | 服务端或本机取值 |
| --- | --- | --- |
| `control_plane_url` | `EVERNET_CONTROL_PLANE_URL` | 与 `EVERNET_S2_ORIGIN` 一致，默认由 `https://` 加 `EVERNET_CONTROL_DOMAIN` 组成，省略尾斜线和 API 路径 |
| `easytier_network_name` | `EVERNET_EASYTIER_NETWORK_NAME` | 同服务端 `EVERNET_EASYTIER_NETWORK_NAME` |
| `easytier_network_secret` | `EVERNET_EASYTIER_NETWORK_SECRET` | 同服务端 `EVERNET_EASYTIER_NETWORK_SECRET` |
| `easytier_relay` | `EVERNET_EASYTIER_RELAY` | `tcp://` 加中继主机和 `EVERNET_EASYTIER_PORT`，默认 11010，服务端也监听 UDP |
| `s2_direct_listen_ip` | `EVERNET_S2_DIRECT_LISTEN_IP` | 本机网卡上可绑定且对端可达的具体 IP，端口动态分配，无服务端对应变量 |

`EVERNET_MATRIX_DOMAIN` 经服务端 `EVERNET_DEFAULT_HOMESERVER_URL` 默认值和 `/v1/bootstrap` 下发。控制面缺省为 `http://127.0.0.1:8080`。明文 HTTP 只限本机回环测试，跨机一律 HTTPS。

### 首次启动

完成所需的 CA 信任设置并保存用户配置后，按平台启动应用。

- Linux 用普通用户登录桌面，从菜单打开 EverNet 或在终端执行 `evernet`。
- macOS 从“应用程序”打开 EverNet。若 Gatekeeper 拦截，按第 2 节的步骤确认应用。

三个配置层可以同时使用。例如安装文件只写 `{"easytier_network_name":"evernet"}`，用户文件补齐其余字段，Linux 终端运行 `EVERNET_EASYTIER_RELAY=tcp://relay.example.com:11010 evernet` 临时改中继。修改配置后彻底退出并重启。缺文件或省略字段会继承，已存在的每份文件都必须是有效 UTF-8 JSON 对象，未知字段、空白值或错误类型会报错。启动异常先查报错路径，再查启动进程继承的环境变量。

## 5. 验证无 TUN 联机和系统组网

1. 两人分别注册、验证身份并登记设备，加入同一空间。关闭两端系统组网。在 A 的空测试目录放一个无敏感信息的 `index.html`，执行 `python3 -m http.server 18080 --bind 127.0.0.1`，先在 A 打开 `http://127.0.0.1:18080/`。
2. 在 A 的空间“联机服务”中开放本机 TCP 服务，目标填 `127.0.0.1:18080`，确认共享给该空间。B 对此服务来源申请访问，A 核对申请设备并批准，设置截止时间。
3. **无 TUN 联机**。B 选择“连接服务 → 复制地址”，用浏览器通过 HTTP 访问复制的本机回环地址和分配端口，应看到同一页面。若联机离线，检查网络名、密钥、中继 DNS、11010/tcp 和 11010/udp，确认直连 IP 属于当前网卡。若连接被拒，检查 A 的服务和 B 的设备授权是否有效。
4. **系统组网**。B 开启系统组网并完成系统授权，使用获准服务的虚拟 IP 或界面提供的本地域名，按原端口 18080 访问。Linux 检查桌面 Polkit 代理、`/dev/net/tun`、`pkexec` 和助手属主 root:root、权限 0755。仅域名失败时检查 `resolvectl status` 和 systemd-resolved。macOS 检查助手属主 root:wheel、权限 0755，用 `sudo launchctl print system/internal.evernet.mesh-cleanup-request` 核对按需任务。
5. 在唯一服务来源上撤销授权，B 再次打开两个入口都应失败。检查聊天仍然可用。关闭系统组网和测试服务，用 Ctrl+C 结束 A 的 HTTP 进程。
