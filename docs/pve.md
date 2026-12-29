# PVE 测试机准备清单

在 Proxmox VE 中使用完整虚拟机。准备 Windows 和 Linux 桌面 VM，配合 Apple Silicon 真机进行三端联调。下列资源是测试起点，源码构建时给 Rust 编译和缓存预留额外内存与磁盘。

## 共用网络与快照

- [ ] 上传系统 ISO，创建 VM，起步分配 4 vCPU、8 GiB 内存、64 GiB 系统盘。选择可达测试服的桥接网络和 VirtIO 网卡，核对 VLAN、PVE 防火墙和来宾防火墙。
- [ ] 每台 VM 使用独立 MAC、主机名和 IP，同步时钟。配置 DNS，确保控制面、Matrix 和中继域名解析正确。允许出站 HTTPS 443/tcp 和中继 11010/tcp、11010/udp。直连测试还要允许对端访问本机动态 TCP 监听端口。
- [ ] 内网导入管理员提供的根证书，按[桌面指南](desktop.md)检查引导和 Matrix。系统升级、安装驱动后，在登录 EverNet 前创建干净快照。克隆时重新生成机器身份，分别登记设备，避免复用登录状态和设备密钥。

## Linux amd64 桌面

- [ ] 安装 Ubuntu Desktop amd64，启用 QEMU Guest Agent，创建可用 sudo 的普通用户。通过图形控制台登录完整桌面会话，解锁 GNOME Keyring，确认用户 D-Bus、Secret Service 和 Polkit 认证代理可用。
- [ ] 在桌面终端检查下列命令。`test` 应成功，`resolvectl` 应显示解析器状态。缺少 TUN 时检查来宾内核 tun 模块。缺少密钥环时安装并启用 gnome-keyring，重新登录。
- [ ] 用 apt 安装本地 deb 并确认 GTK 3、WebKitGTK 4.1、iproute2、pkexec 和 polkitd 依赖就绪。源码构建机另按[桌面指南](desktop.md)准备编译工具链。
- [ ] 分别在两台主机完成注册、聊天、加密文件和两种联机验证，记录平台、包版本、网络路径和失败步骤。

```bash
dpkg --print-architecture
test -c /dev/net/tun
command -v pkexec
resolvectl status
busctl --user status org.freedesktop.secrets
```

## Windows amd64 桌面

- [ ] 准备 Windows 11 x64 与 VirtIO 驱动 ISO，选 q35、OVMF、EFI 磁盘、预注册安全启动密钥和 TPM 2.0。使用 VirtIO SCSI 时在安装器加载对应版本的 vioscsi 驱动，安装 NetKVM 和 QEMU Guest Agent，完成系统更新。
- [ ] 准备标准用户和独立管理员账户，通过桌面会话测试 UAC。为所有用户安装 WebView2 Evergreen Runtime。源码构建机另按[桌面指南](desktop.md)准备工具链。
- [ ] 在 PowerShell 执行 `Resolve-DnsName control.example.com`、`Test-NetConnection control.example.com -Port 443`、`Test-NetConnection control.example.com -Port 11010`，替换为实际主机。后两项只验证 TCP。用 `curl.exe` 检查两个 HTTPS 入口，保存开发基线快照。
- [ ] 按[桌面指南](desktop.md)校验并安装 exe，普通用户测试登录和 DPAPI 会话恢复，核对系统组网开关前后的 WinTUN、路由与 NRPT，完成三端联调及卸载检查。
