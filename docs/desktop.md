# 桌面端安装、配置与双机验证

准备两台独立主机或 [PVE 桌面虚拟机](pve.md)，向管理员领取控制面地址、Matrix 地址、中继参数、每人一枚邀请码和内网测试所需的 CA 公共证书。首次启动前完成信任和配置。

## 1. 获取安装包

从 EverNet 自己的 Release 下载对应平台的包和同版 `SHA256SUMS`。以下用 `1.0.0` 示范，替换为实际三段数字版本。`Release desktop` [工作流](../.github/workflows/release-desktop.yml) 在 `vX.Y.Z` 标签或手动触发时分别原生构建 Linux amd64、macOS arm64 和 Windows amd64 安装包。手动可填 `version`，默认只产出构件，勾选 `publish` 发布，`prerelease` 标记预发行。从 Actions 的 `desktop` 构件也能取得三个包及 `SHA256SUMS`。

### 发布构建与缓存

每个平台分别从固定输入并行编译 EasyTier 和生产版 Matrix 助手。打包作业按同次运行的生产作业摘要核验两个构件，重新生成前端、Go 宿主与安装包。三端包及校验单全部通过后才进入发布步骤。

两类 Rust 作业分别缓存 Cargo 编译目录，按系统、架构、运行器镜像、工具链、工作流和对应源码区分。命中仍执行锁定编译。缓存未命中或恢复不完整时清空该作业的编译目录后重建。标签之间不能直接共享缓存。发布前可在默认分支对候选提交手动运行一次，保持 `publish` 关闭，供相同输入的标签复用。测量时在相同分支和提交上记录首次未命中与后续命中的运行 ID、各作业耗时和总耗时，检查两个 Rust 作业的缓存日志及打包门禁。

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

Windows amd64 使用 x64 Visual Studio 开发者 PowerShell，安装 C++ 桌面工具、Windows SDK、Rust MSVC、LLVM（含 libclang）、CMake、Ninja、原生 Perl 和 Inno Setup 6。将 protoc 的 win64 压缩包完整解压，例如到 `C:\tools\protoc`。按实际安装位置调整以下路径。脚本从固定提交构建带双补丁的 EasyTier，下载并校验 Wintun 0.14.1，编译生产版 Matrix 助手。

```powershell
$env:PROTOC = 'C:\tools\protoc\bin\protoc.exe'
$env:PROTOC_INCLUDE = 'C:\tools\protoc\include'
$env:LIBCLANG_PATH = "$env:ProgramFiles\LLVM\bin"
$env:CMAKE_GENERATOR = 'Ninja'
python tools/packaging/windows.py --version 1.0.0 --output-dir dist
```

本地与 CI 均使用 x64 开发者环境中的 `dumpbin.exe /dependents` 检查 Matrix 助手及 EasyTier 的 core、cli。若手动配置工具链，将 `VCToolsRedistDir` 指向匹配的 Visual Studio `VC\Redist\MSVC\<版本>\`，其中应有 `x64\Microsoft.VC143.CRT\vcruntime140.dll`（以 VS 2022 为例）。打包脚本校验 x64 架构、Microsoft 签名和原始文件名，遇到未支持的 MSVC 依赖会停止。发布前核对[再分发许可](../THIRD_PARTY_LICENSES.md#windows-visual-c-运行库)，更新工具链安全补丁后重新打包发布。

安装器按[应用本地部署](https://learn.microsoft.com/en-us/cpp/windows/choosing-a-deployment-method)将 `vcruntime140.dll` 放在导入它的程序旁。当前仅 Matrix 助手需要该文件。验收时从普通用户开始菜单启动，避免开发者 PATH 掩盖缺失依赖。若助手以 `0xC0000135` 退出，核对安装目录内助手旁的 DLL 和签名，使用校验通过的安装包修复。

三种脚本均编译前端、桌面宿主、Matrix 助手、EasyTier 和系统组网助手。可追加 `--config /absolute/path/defaults.json` 预置公开默认值。安装目录可被其他用户读取，网络密钥应私下发放。产物在 `dist/`，本地产物使用随包的 `.deb.sha256`、`.pkg.sha256` 或 `.exe.sha256` 单文件校验单。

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

**Windows amd64**

在下载目录打开 PowerShell，整段执行以下代码。本地构建时将 `SHA256SUMS` 换成 `"$pkg.sha256"`。

```powershell
& {
    $pkg = 'EverNet-1.0.0-windows-amd64.exe'
    $expected = (Get-FileHash -Algorithm SHA256 -LiteralPath $pkg -ErrorAction Stop).Hash
    $rows = @(Get-Content SHA256SUMS -ErrorAction Stop | Where-Object { $_.EndsWith("  $pkg") })
    if ($rows.Count -eq 1 -and $rows[0] -eq "$expected  $pkg") {
        'OK'
    } else {
        throw 'SHA-256 mismatch'
    }
}
```

确认来源并看到 OK 后，双击未签名的安装包。若 SmartScreen 提示“Windows 已保护你的电脑”，选择“更多信息 → 仍要运行”。受组织策略限制时联系管理员。通过 UAC 授权安装到 `C:\Program Files\EverNet\`。若提示缺少 WebView2，请由管理员为所有用户安装 Microsoft Edge WebView2 Evergreen Runtime 后重试。

卸载前关闭系统组网并退出应用。在“设置 → 应用 → 已安装的应用”卸载 EverNet，保留用户数据。开始菜单的 “Uninstall EverNet” 可另选删除当前用户默认目录中的数据和密钥，删除后无法恢复。卸载后按第 6 节核对服务与网络残留。

## 3. 信任局域网 CA

公网使用受信任证书时直接进入配置。内网先通过独立渠道核对 `evernet-ca.crt` 的 SHA-256 指纹，再在每台测试机安装根证书。

- Ubuntu / Debian 将 PEM 文件用 `sudo install -m 0644 evernet-ca.crt /usr/local/share/ca-certificates/evernet-ca.crt` 安装，再执行 `sudo update-ca-certificates`。
- macOS 打开“钥匙串访问”，将证书导入“系统”钥匙串，双击证书，展开“信任”，将 SSL 设为“始终信任”，关闭并认证。
- Windows 在 PowerShell 用 `certutil -dump .\evernet-ca.crt` 查看证书信息，用以下命令核对证书指纹（对 DER 编码计算 SHA-256）。确认后在管理员终端执行 `certutil -addstore Root evernet-ca.crt`，在 `certlm.msc` 的“受信任的根证书颁发机构”核对证书。

```powershell
$ca = [Security.Cryptography.X509Certificates.X509Certificate2]::new((Resolve-Path .\evernet-ca.crt).Path)
[BitConverter]::ToString([Security.Cryptography.SHA256]::Create().ComputeHash($ca.RawData))
```

将下面域名换成管理员提供的两个主机名，在 Linux 或 macOS 检查引导地址和 Matrix 响应。Windows 可用 `curl.exe`。证书错误时核对系统时钟、DNS、证书 SAN、有效期及根证书所在的系统存储。

```bash
curl -fsS https://control.example.com/v1/bootstrap
curl -fsS https://matrix.example.com/_matrix/client/versions
```

### Windows 吊销检查失败

在 PowerShell 执行 `curl.exe -q --version`，确认输出包含 `Schannel`。把以下示例域名换成实际主机名。先按默认策略检查两个入口，每次请求后应显示 HTTP 200 和 `exit=0`。

```powershell
curl.exe -q -fsS -o NUL -w "%{http_code}\n" https://control.example.com/v1/bootstrap
"exit=$LASTEXITCODE"
curl.exe -q -fsS -o NUL -w "%{http_code}\n" https://matrix.example.com/_matrix/client/versions
"exit=$LASTEXITCODE"
```

若出现 `CRYPT_E_NO_REVOCATION_CHECK`（`0x80092012`，curl 可能返回 35），Windows 未能确认吊销状态。请在出现错误的账户下排查。

1. 从浏览器分别导出两个站点当前的服务器公钥证书。以控制面为例，执行 `certutil -dump .\control.cer` 和 `certutil -verify -urlfetch -sslpolicy control.example.com .\control.cer`。对 Matrix 换用对应的证书文件和主机名。检查证书链是否完整、是否终止于已独立核对指纹的根证书，并核对 SAN、有效期和系统时钟。
2. 查看服务器证书及中间 CA 证书中的 CRL 分发点和授权信息访问（AIA）中的 OCSP 地址。按实际 URL 检查 DNS、端口、代理与防火墙，确认能获取有效期内的吊销列表或有效的 OCSP 响应。若地址缺失、离线或响应过期，请 CA 管理员修复发布服务，必要时重新签发证书。若证书已吊销、链不可信或主机名不匹配，停止连接并联系管理员。

**仅限隔离的私有 CA 测试环境**。已通过独立渠道核对根证书 SHA-256 指纹，且确认唯一问题是吊销信息缺失或端点离线时，可用以下两次匿名 GET 做对照诊断。替换为私有测试域名，勿携带口令、令牌或 Cookie。

```powershell
curl.exe -q -fsS --ssl-revoke-best-effort -o NUL -w "%{http_code}\n" https://control.example.test/v1/bootstrap
"exit=$LASTEXITCODE"
curl.exe -q -fsS --ssl-revoke-best-effort -o NUL -w "%{http_code}\n" https://matrix.example.test/_matrix/client/versions
"exit=$LASTEXITCODE"
```

该选项保留证书链和主机名校验，但允许吊销信息不可用。即使返回 200，吊销状态仍待确认。禁止用 `-k` 或 `--insecure` 跳过校验。保持应用、系统和生产环境的默认验证策略，修复后重新执行本节的默认检查，两端均通过再验收。

## 4. 写入 config.json

每个字段按 **环境变量 > 用户文件 > 安装目录文件 > 内置默认值** 取值。首次安装推荐只写用户文件。创建父目录并限制为当前用户访问，Linux 和 macOS 配置文件权限设为 0600。Windows 用普通用户在资源管理器打开 `%LOCALAPPDATA%`，创建 `EverNet` 目录，检查安全权限后，将下方示例以 UTF-8 无 BOM 保存为 `config.json`，确认文件名没有 `.txt` 后缀。网络密钥在配置中为明文。

| 系统 | 用户文件 | 安装目录文件 |
| --- | --- | --- |
| Linux | `~/.evernet/config.json` | `/opt/evernet/config.json` |
| macOS | `~/Library/Application Support/EverNet/config.json` | `/Applications/EverNet.app/Contents/MacOS/config.json` |
| Windows | `%LOCALAPPDATA%\EverNet\config.json` | `C:\Program Files\EverNet\config.json` |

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
- Windows 从开始菜单以普通用户打开 EverNet。聊天和会话密钥由当前 Windows 用户的 DPAPI 保护。重启后用同一用户验证会话恢复。

三个配置层可以同时使用。例如安装文件只写 `{"easytier_network_name":"evernet"}`，用户文件补齐其余字段，Linux 终端运行 `EVERNET_EASYTIER_RELAY=tcp://relay.example.com:11010 evernet` 临时改中继。修改配置后彻底退出并重启。缺文件或省略字段会继承，已存在的每份文件都必须是有效 UTF-8 JSON 对象，未知字段、空白值或错误类型会报错。启动异常先查报错路径，再查启动进程继承的环境变量。

## 5. 验证无 TUN 联机和系统组网

1. 两人分别注册、验证身份并登记设备，加入同一空间。关闭两端系统组网。在 A 上把以下代码保存为 `stream.py`，执行 `python3 stream.py`（Windows 用 `python stream.py`）。先在 A 打开 `http://127.0.0.1:18080/`，应显示 `ready`。

   ```python
   from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
   import time

   class Probe(BaseHTTPRequestHandler):
       def do_GET(self):
           self.send_response(200)
           self.send_header("Content-Type", "text/plain")
           self.end_headers()
           if self.path != "/stream":
               self.wfile.write(b"ready\n")
               return
           try:
               for sequence in range(600):
                   self.wfile.write(f"{sequence}\n".encode())
                   self.wfile.flush()
                   time.sleep(1)
           except (BrokenPipeError, ConnectionResetError):
               pass

   ThreadingHTTPServer(("127.0.0.1", 18080), Probe).serve_forever()
   ```

2. 在 A 的空间“联机服务”中开放本机 TCP 服务，目标填 `127.0.0.1:18080`，确认共享给该空间。B 对此服务来源申请访问，A 核对申请设备并批准，设置截止时间。
3. **无 TUN 联机**。B 选择“连接服务 → 复制地址”，用浏览器通过 HTTP 访问复制的本机回环地址和分配端口，应看到同一页面。若联机离线，检查网络名、密钥、中继 DNS、11010/tcp 和 11010/udp，确认直连 IP 属于当前网卡。若连接被拒，检查 A 的服务和 B 的设备授权是否有效。
4. **系统组网**。B 开启系统组网并完成系统授权，使用获准服务的虚拟 IP 或界面提供的本地域名，按原端口 18080 访问。Linux 检查桌面 Polkit 代理、`/dev/net/tun`、`pkexec` 和助手属主 root:root、权限 0755。仅域名失败时检查 `resolvectl status` 和 systemd-resolved。macOS 检查助手属主 root:wheel、权限 0755，用 `sudo launchctl print system/internal.evernet.mesh-cleanup-request` 核对按需任务。
5. **验证撤权断流**。确认授权剩余时间超过两分钟。B 替换下列示例中的回环端口和虚拟 IP，分别在两个终端执行前两行，每行保持一个最长十分钟的下载。另开两个终端分别执行后两行，验证新请求均返回 `ready`。Windows 用 `curl.exe`。

   ```bash
   curl --noproxy "*" -fNsS http://127.0.0.1:49152/stream
   curl --noproxy "*" -fNsS http://100.118.65.210:18080/stream
   curl --noproxy "*" -fsS --max-time 2 http://127.0.0.1:49152/
   curl --noproxy "*" -fsS --max-time 2 http://100.118.65.210:18080/
   ```

6. 两条新开的流都连续递增至少 5 秒后，A 和 B 对时。A 确认撤销该设备的唯一服务来源授权时，B 同步启动秒表。保持 A 的服务、B 的系统组网和两个下载终端运行。B 记录每条流退出的秒数，同时在另两个终端分别重复后两行，每次结束立即重试，持续到第 30 秒后再各测一次。记录各入口最后一次成功和首次持续拒绝的完成时间。
7. 两条旧流均须在 30 秒内退出，两个入口的新请求均须在 30 秒内开始持续失败，之后复测仍无法取得 `ready`。仅数字停滞、手动取消、下载自然结束或单次超时均不能证明断流。确认 A 本机仍能取得 `ready`，聊天仍可用，再关闭系统组网并用 Ctrl+C 结束 A 的测试服务。

## 6. Windows 系统组网排障

以管理员身份打开 PowerShell 读取系统状态。桌面应用始终由普通用户运行。

```powershell
Get-Service EverNetMeshHelper
sc.exe qc EverNetMeshHelper
Get-NetAdapter -IncludeHidden | Where-Object Name -eq 'EverNet'
Get-NetRoute -AddressFamily IPv4 | Where-Object DestinationPrefix -eq '100.118.0.0/16'
Get-DnsClientNrptRule | Where-Object { $_.Namespace -contains '.evernet.internal' } |
    Format-List DisplayName,Namespace,NameServers
Get-DnsClientNrptPolicy -Effective | Where-Object { $_.Namespace -contains '.evernet.internal' }
```

- 安装后 `EverNetMeshHelper` 应为 Running、AUTO_START、LocalSystem。冷启动只清理残留。进程意外退出时，Windows 会尝试重启服务并清理上次的 DNS 规则。用 `sc.exe qfailure EverNetMeshHelper` 检查重启策略。
- 修复前退出 EverNet，检查事件查看器“Windows 日志 → 系统”中的 Service Control Manager 事件，确认安装目录仅管理员和 SYSTEM 可写。若服务存在但已停止，用已校验的安装包覆盖安装，再核对服务状态。
- 若 `sc.exe query EverNetMeshHelper` 返回 1060（服务缺失），覆盖安装会拒绝接管现有目录。先按上方命令检查网卡、路由和 NRPT，若有残留请联系管理员核查归属。确认无残留后，从“设置 → 应用 → 已安装的应用”卸载 EverNet 并保留用户数据，确认安装目录已移除，再用已校验的安装包全新安装并核对服务状态。
- 开启后检查 WinTUN 网卡和 `100.118.0.0/16` 路由。若开启失败，关闭开关后查同网段的 VPN 路由冲突。仅域名失败时，检查 NRPT 规则 `EverNetMeshHelper` 是否将 `.evernet.internal` 指向 `100.118.0.2`，再用 `Resolve-DnsName svc-example.evernet.internal -Type A` 查询界面给出的实际名称。已有同后缀规则或组策略可能阻止分流，联系管理员核对，期间用获准服务的虚拟 IP 测试。
- 关闭、桌面进程退出或重启后，EverNet 的网卡、路由和 NRPT 规则应消失。卸载后 `Get-Service EverNetMeshHelper` 应报告找不到服务，`Test-Path 'C:\Program Files\EverNet'` 应返回 False。

## 7. 三端联调清单

### 三端诊断日志与回传

复现后记录故障时间和操作步骤，在原用户、原配置下打开“诊断与帮助” → “导出诊断包”，通过支持渠道提交 ZIP。已登录时也可点“上传诊断包”，将诊断编号交给支持人员。若无法打开界面，请在卸载前仅收集下列目录中对应时间段的日志。

| 平台 | 默认目录 |
| --- | --- |
| Linux | `$HOME/.evernet/logs/<profile>/` |
| macOS | `$HOME/Library/Application Support/EverNet/logs/<profile>/` |
| Windows | `%LOCALAPPDATA%\EverNet\logs\<profile>\` |

`EVERNET_DATA_DIR` 可覆盖数据根目录，日志位于其下的 `logs/<profile>/`。`EVERNET_PROFILE_ID` 默认为 `default`。退出登录后保留日志。每路最多保留当前文件和一份 `.1`，每份上限 1 MiB。按 UTC 时间 `ts` 和启动序号 `gen` 对照以下记录。

- `host.log` 记录助手启动、健康探测、退出及注册方式探测。重启后检查 `previous_crash` 和上次退出码。
- `rust-helper.log` 记录会话恢复、退出登录和网关请求。注册探测失败时核对 `versions_request`、`register_request`、`reply` 的结果、状态码及耗时。
- `easytier.log` 记录联机进程、私有管理通道和清理结果。
- `system-mesh.log` 记录系统组网租约、网卡与路由等阶段。Windows 导出时只读合并 `%ProgramData%\EverNet\logs\service.log` 和 `.1`。若出现 `service_log`，按 `missing`（缺失）、`unreadable`（不可读）或 `unsafe`（路径或权限校验失败）排查，仍可回传诊断包。

ZIP 包含 `summary.json` 和上述四路脱敏日志，每路最多取末尾 512 KiB。请勿附带配置、账号目录、密钥或原始进程输出。

### 联调检查

- [ ] Windows / Linux、Windows / macOS、Linux / macOS 各一组，按第 5 节交换 A、B 复测。记录双方版本、设备、时间及中继或直连路径。
- [ ] 关闭系统组网，双向收发加密消息、附件，核对私有加密文件批准后的下载摘要并验证撤权。检查无 TUN 联机的回环地址。
- [ ] 开启系统组网，按原端口分别测试虚拟 IP 和本地域名。按第 5 节第 5–7 步确认两条流活跃后撤权，记录各入口旧流退出和新请求持续失败的秒数，均须在 30 秒内，聊天仍可用。
- [ ] Windows 重新获准并开启后，在测试机结束 EverNet.exe，按第 6 节复查清理，重启再查一次。最后卸载并记录结果。
