# verify-s4

在 Linux / WSL2 上从 EverNet 工作树根目录运行。默认 `go test ./tools/verify-s4` 只检查本地契约。真栈需要本机 Docker Unix socket、Compose、EverNet-server checkout、PostgreSQL 19、黑盒 Synapse、matrix-entry、指定控制面镜像和 EasyTier v2.7.1 no-TUN bundle。三进程连接检查依赖 Linux 的 `/proc/net` 和 `/proc/<pid>/fd`。

## 准备 Linux 测试 Helper

仅在需要重建缓存时运行。单独的构建目录和文件名可避免覆盖生产 Helper。

```sh
(
  set -e
  cd core/rust
  export CARGO_TARGET_DIR="$HOME/.cache/evernet/s4-04/helper-target"
  cargo build --release --locked -p evernet-matrix-helper --features verify-linux-vault
  install -m 700 "$CARGO_TARGET_DIR/release/evernet-matrix-helper" \
    "$HOME/.cache/evernet/s4-04/evernet-matrix-helper-verify-linux-vault"
)
```

`verify-linux-vault` 仅供隔离验真，禁止打包到生产版本。每次运行生成 `evernet-s4-<32hex>` 运行标识、以该标识开头的私有 0700 临时根目录和一次性 64 hex 保险库密钥。各 profile 拥有独立数据目录，重启时复用同一 profile。共享栈启动前及每次 Helper 登录前均检查 SQLCipher 版本与 `secretStore`，只接受 `linux-fixture-vault` 或 `macos-keychain`。Linux 返回 `unsupported` 时按上方命令重建并检查产物路径。无需手工设置或打印密钥。隔离控制面与测试签发器使用同一随机许可种子。

## 运行七个场景

以下路径对应外层工作区的 `.worktree/EverNet-s4-04`，镜像为 04j 的本地不可变 ID。

```sh
export VERIFY_S4_SERVER="$(realpath ../../repo/EverNet-server)"
export VERIFY_S4_IMAGE=sha256:894b0ba9f12cdd4847233c5ddd280118676a5a1a6d82440a2fe031ddf0f702bd
export VERIFY_S4_ENTRY="$HOME/.cache/evernet/s4-04/matrix-entry"
export VERIFY_S4_HELPER="$HOME/.cache/evernet/s4-04/evernet-matrix-helper-verify-linux-vault"
export VERIFY_S4_EASYTIER="$HOME/.cache/evernet/easytier-v2.7.1-s4-04l-r2"
export EVERNET_TEST_EASYTIER_BUNDLE="$VERIFY_S4_EASYTIER"
unset EVERNET_TEST_EASYTIER_RELAY_CORE
set -eu
echo "8b413729c4f910d00ca0c79f78371b62256df935241701fdbb87942434f9a99f  $VERIFY_S4_EASYTIER/evernet-easytier.json" | sha256sum -c -
GOWORK=off go test -count=1 -v ./core/go -run '^TestEasyTierInstalledBinaryAcceptsS2Flags$'
```

同版旧包的访客 TCP 端口预留会监听通配地址。先确认上述 04l 清单和生产宿主测试通过且未跳过，再在同一 shell 定向复跑。更换 scenario 可单跑其他场景。

```sh
scenario=direct_and_overlay_transfer
GOWORK=off go test -v -mod=readonly -count=1 -timeout=20m ./tools/verify-s4 \
  -run "^TestS4Live\$/^${scenario}\$" -args -verify-s4 \
  -verify-s4-server "$VERIFY_S4_SERVER" -verify-s4-image "$VERIFY_S4_IMAGE" \
  -verify-s4-entry "$VERIFY_S4_ENTRY" -verify-s4-helper "$VERIFY_S4_HELPER" \
  -verify-s4-easytier "$VERIFY_S4_EASYTIER"
```

确认 first-block-paused 和 complete 各有 relay、seeder、visitor 三条记录。每个进程逐一核查 tcp、tcp6、udp、udp6，拒绝 0.0.0.0 和 :: 绑定，至少一条已建立的回环连接才算通过。保持同一套产物和默认网络运行全套。

```sh
GOFLAGS=-v make verify-s4
```

| 子场景 | 实测行为 |
| --- | --- |
| `direct_and_overlay_transfer` | TLS 1.3 SPKI 钉扎和访客侧 `DialS4FileGateViaEasyTier` 分别拉取三个 ENF1 密文块，验证 Merkle 证明及 age 解密结果。做种端和访客经私有中继连接，首块落盘后暂停供块，下载完成后再复查。两次均检查三个进程的 TCP 监听、UDP 绑定和连接本地地址为回环，连接对端也须为回环。未连接 UDP 和 TCP 监听不计入活动连接。 |
| `partial_seeding_swarm` | B 收齐首块即注册部分做种，C 只连 B，跟随 Bitfield / Have 收齐内容，验证租约原地升级与默认不共享。 |
| `content_hijack_and_seeder_proof_rejected` | 拦截许可与完整 32 字节 content_id 不匹配的请求，拒绝缺密文或伪造证明的全量和部分做种。 |
| `revoke_device_and_silent_root_rotation` | 设备撤权和 Synapse 静默换根分别切断全量与部分连接，验证旧许可在闸门与发现接口均被拒绝。 |
| `fail_closed_30s` | HTTPS 反代断开存量连接并阻断重连，使用生产 30 秒阈值，限 35 秒内断流并拒新。 |
| `helper_sqlcipher_restart_recovery` | 首个做种子进程和 Helper 退出后重开同一会话，核对 global 与 content 流的游标和撤权集合。首次追平前拒放，追平后仅放行有效许可。 |
| `zero_plaintext_disk_audit` | 独立生成真实下载和 SQLCipher 写入，检查数据库、WAL、SHM、密文缓存和 Linux .vault，在 Helper 运行时及关闭后扫描整棵客户端数据目录，匹配明文标记、文件密钥、保险库密钥与会话凭据。 |

撤权和失联场景先在待测连接上请求第 0 块，将完整 ENF1 响应与已通过 Merkle 验证的密文块及证明逐字节比对。三块中只取一块，再触发事件。只接受无数据的远端 EOF 或连接重置，本地取消、主动关闭和读超时均失败。重启场景的子进程也会等待断流确认后再退出。

Helper 注册、恢复会话及退出后，扫描隔离根目录下的文件，查找 Rust `Profile::save_session` 写出的紧凑 JSON 字段标记 `"access_token":` 和 `"refresh_token":`。负例使用随机合成数据跨读取边界验证。另在全盘审计中匹配夹具持有的随机样本。检查不请求 Helper 内部令牌，无法识别脱离字段单独写出的未知令牌、其他编码或两次采样间已删除的内容。

套件仅在临时 Synapse 配置中放宽单一回环来源的注册限额。EasyTier 私有中继关闭 `bind_device`，优先监听 `127.0.0.2`，绑定失败时回退到 `127.0.0.1`。正常结束和测试失败均通过清理回调回收子进程与临时目录，执行 Compose down 并核查项目容器、网络和卷是否归零。
