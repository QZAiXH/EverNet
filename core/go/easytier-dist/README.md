# EverNet 的 EasyTier v2.7.1 发行

EverNet 于 2026 年 12 月 11 日将 `overlay-only.patch` 和 `private-management.patch` 纳入此发行。前者令 TCP 转发只通过远端 EasyTier 虚拟路由，拒绝转发到宿主直拨地址和本节点虚拟地址。远端覆层 TCP 转发为每条流在宿主 `127.0.0.1:0` 预留随机端口，虚拟源地址及 TCP 关闭时的释放机制保持不变。后者为 EasyTier 子进程提供私有 Unix 管理套接字或 Windows 本地命名管道。完整修改见随包补丁。

- 上游仓库 `https://github.com/EasyTier/EasyTier.git`
- 上游提交 `0d9c52b169dc2112687ddefcf571cd01d383193c`
- `overlay-only.patch` SHA-256 `57ca3aa703e34f42c2ca5bc366df057b1da694797bcd60b52feb542e431cbfdb`
- `private-management.patch` SHA-256 `45ab56eca2f924a57fa74fb829c03d2ec48bbe19c027bcc4ab8915da0ef190bf`

## 构建

准备 Git、Python 3.11 或更高版本、Rust 1.96.0、`protoc` 和对应平台的原生 C 工具链。macOS 使用 Xcode Command Line Tools。使用仓库外尚未存在的目录保存发行产物。

发行脚本支持 Darwin、Linux 和 Windows amd64（x86_64-pc-windows-msvc）原生目标。Windows 需 MSVC、Windows SDK、libclang 和 protoc 的标准 include 目录，在 x64 开发者终端中运行 `python build.py C:\out\easytier`。x64 直接使用 MSVC 运行库，跳过上游 Win7 兼容库下载。Windows 产物为 easytier-core.exe 和 easytier-cli.exe。

```sh
rustup toolchain install 1.96.0 --profile minimal
python3 build.py /tmp/evernet-easytier-v2.7.1
```

有原先的上游 Git 对象和 Cargo 缓存时，可以离线构建。`--source` 接受有固定提交的本地 Git 仓库。脚本只复用它的对象，从独立检出的干净源码校验并应用补丁。

```sh
python3 build.py /tmp/evernet-easytier-v2.7.1 \
  --source /path/to/EasyTier --offline
```

脚本从同一 Rust workspace 使用 `--release` 和 `--locked` 构建 `easytier-core` 与 `easytier-cli`。Linux 和 macOS 使用上游默认 feature，Windows 从默认列表中移除 `faketcp`。原生目标来自 `rustc`，两个可执行文件与 `evernet-easytier.json` 位于同一层。清单记录固定源码、两个补丁、平台和两支二进制的 SHA-256。构建目录包括 Cargo 编译日志、实际产物记录和工具链版本。

## 安装

EverNet Go 宿主默认从主可执行文件同级的 `easytier/` 目录加载两个二进制及 `evernet-easytier.json`。macOS 应用的主可执行文件在 `Contents/MacOS/`，因此默认安装目录为 `Contents/MacOS/easytier/`。如果显式配置二进制路径，两个二进制和清单仍须位于同一目录。

只从可信发布渠道取得 EverNet 安装包并接受其中的清单。宿主使用 SHA-256 检测产物混装和损坏，清单自身无法证明安装包来源。

Linux 和 macOS 上，EverNet 以同一个 `0700` 私有目录作为 core 和 CLI 的工作目录，双方使用 `--rpc-portal-unix management.sock`。短相对路径避免 macOS 临时目录过长。core 校验套接字父目录的归属和权限，将套接字设为 `0600`，管理监听只绑定该 Unix 套接字。宿主负责在子进程切换前清理旧套接字。

上游独立调用仍可使用默认 TCP 管理选项。两种私有管理方式均与 TCP 管理地址和白名单互斥。Windows 上，双方使用 `--rpc-portal-pipe NAME`，限本机当前用户 SID，拒绝远程客户端。宿主通过 Job Object 回收进程。

## 分发和重建

EasyTier 修改版随附 GNU LGPL v3 及其引用的 GNU GPL v3 全文。分发二进制时请同时提供 `licenses/`、`THIRD-PARTY.json` 和 `easytier-v2.7.1-corresponding-source.tar.gz`。源码包中的 `EasyTier/` 已应用两个补丁，包含原始许可、构建脚本和 `Cargo.lock`。`dependency-sources/` 包含本次 Cargo 报告中实际编译的第三方源码，包括构建期依赖。`THIRD-PARTY.json` 将每项依赖关联到相应源码与找到的许可文件。各依赖保留原许可，Rust 运行库声明位于 `licenses/Rust-COPYRIGHT-library.html`。

从发布的 crate 中缺失的许可文本尽可能按对应上游修订补齐，来源见 `licenses/upstream-notices/index.json`。清单中 `notices` 为空的依赖仍可从源码包读取其声明及随源码发布的注释。

如需修改和重新构建，解压源码包，在 `EasyTier/` 中编辑所需源码，然后执行以下命令。将目标三元组替换为对应的原生 Rust 目标。使用锁定缓存或从锁文件指定的源获取依赖。`dependency-sources/` 用于查阅和取得对应源码，Cargo 的缓存与注册表索引仍按常规途径提供。

```sh
cd EasyTier
cargo +1.96.0 build --release --locked --target aarch64-apple-darwin \
  --package easytier --bin easytier-core --bin easytier-cli
```

Windows 重建时需追加 `--no-default-features --features <列表>`，列表取自 `easytier/Cargo.toml` 的 `features.default`，移除 `faketcp` 后用逗号连接。这样普通 TCP 中继可在未安装 Packet.dll 的系统上运行。

未修改的发行可从固定 Git 提交重新运行 `build.py`，得到带 Git 版本信息的新发行清单。直接从解压的 `EasyTier/` 构建时，版本字符串可能省略 Git 后缀。工具链、系统 SDK 或构建路径变化可能改变二进制哈希。EverNet 的固定发行校验要求使用与二进制匹配的清单。
