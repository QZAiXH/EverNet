# verify-s4

在 Linux / WSL2 上从 EverNet 工作树根目录运行。默认 `go test ./tools/verify-s4` 只检查本地契约。真栈需要本机 Docker Unix socket、Compose、EverNet-server checkout、PostgreSQL 19、黑盒 Synapse、matrix-entry、指定控制面镜像和 EasyTier v2.7.1 no-TUN bundle。三进程连接检查依赖 Linux 的 `/proc/net` 和 `/proc/<pid>/fd`。

## 准备 Linux 测试 Helper

从最终客户端提交构建 Helper。以下命令在外层工作区的客户端工单工作树运行，使用同一 Cargo 缓存槽完成构建和复制。

```sh
export artifacts="$HOME/.cache/evernet-afw/s4c20"
mkdir -p "$artifacts"
evernet-cache bash -ec '
  cd core/rust
  cargo build --locked -p evernet-matrix-helper --features verify-linux-vault
  install -m 700 "$CARGO_TARGET_DIR/debug/evernet-matrix-helper" "$artifacts/evernet-matrix-helper-verify-linux-vault"
'
```

`verify-linux-vault` 仅供隔离验真，禁止打包到生产版本。每次运行生成 `evernet-s4-<32hex>` 运行标识、以该标识开头的私有 0700 临时根目录和一次性 64 hex 保险库密钥。各 profile 拥有独立数据目录，重启时复用同一 profile。共享栈启动前及每次 Helper 登录前均检查 SQLCipher 版本与 `secretStore`，只接受 `linux-fixture-vault` 或 `macos-keychain`。Linux 返回 `unsupported` 时按上方命令重建并检查产物路径。无需手工设置或打印密钥。隔离控制面与测试签发器使用同一随机许可种子。

## 运行 S4-0、S4a、S4b 和 S4c

先从同一服务端提交构建镜像和 matrix-entry，将镜像的不可变 ID 导出为 `VERIFY_S4_IMAGE`。以下示例使用工单 20 的工作树和已复核的 Linux amd64 包。

```sh
export VERIFY_S4_SERVER="$(realpath ../EverNet-server-s4-20)"
export VERIFY_S4_ENTRY="$artifacts/matrix-entry"
export VERIFY_S4_HELPER="$artifacts/evernet-matrix-helper-verify-linux-vault"
export VERIFY_S4_EASYTIER="$HOME/.cache/evernet-afw/s4a/easytier-v2.7.1-s4-04l"
export EVERNET_TEST_EASYTIER_BUNDLE="$VERIFY_S4_EASYTIER"
unset EVERNET_TEST_EASYTIER_RELAY_CORE
set -eu
echo "82324c8f9715743e82a63cac9947191d4bdd7936c0c3dd2485e9767f62d7c44f  $VERIFY_S4_EASYTIER/evernet-easytier.json" | sha256sum -c -
GOWORK=off evernet-cache go test -count=1 -v ./core/go -run '^TestEasyTierInstalledBinaryAcceptsS2Flags$'
```

同版旧包的访客 TCP 端口预留会监听通配地址。先确认上述 04l 清单和生产宿主测试通过且未跳过，再在同一 shell 定向复跑。更换 scenario 可单跑其他场景。

```sh
scenario=direct_and_overlay_transfer
GOWORK=off evernet-cache go test -v -mod=readonly -count=1 -timeout=20m ./tools/verify-s4 \
  -run "^TestS4Live\$/^${scenario}\$" -args -verify-s4 \
  -verify-s4-server "$VERIFY_S4_SERVER" -verify-s4-image "$VERIFY_S4_IMAGE" \
  -verify-s4-entry "$VERIFY_S4_ENTRY" -verify-s4-helper "$VERIFY_S4_HELPER" \
  -verify-s4-easytier "$VERIFY_S4_EASYTIER"
```

确认 first-block-paused 和 complete 各有 relay、seeder、visitor 三条记录。每个进程逐一核查 tcp、tcp6、udp、udp6，拒绝 0.0.0.0 和 :: 绑定，至少一条已建立的回环连接才算通过。保持同一套产物和默认网络运行全套。

```sh
GOFLAGS=-v evernet-cache make verify-s4
```

| 子场景 | 实测行为 |
| --- | --- |
| `direct_and_overlay_transfer` | TLS 1.3 SPKI 钉扎和访客侧 `DialS4FileGateViaEasyTier` 分别拉取三个 ENF1 密文块，验证 Merkle 证明及 age 解密结果。做种端和访客经私有中继连接，首块落盘后暂停供块，下载完成后再复查。两次均检查三个进程的 TCP 监听、UDP 绑定和连接本地地址为回环，连接对端也须为回环。未连接 UDP 和 TCP 监听不计入活动连接。 |
| `partial_seeding_swarm` | B 收齐首块即注册部分做种，C 只连 B，跟随 Bitfield / Have 收齐内容，验证租约原地升级与默认不共享。 |
| `content_hijack_and_seeder_proof_rejected` | 拦截许可与完整 32 字节 content_id 不匹配的请求，拒绝缺密文或伪造证明的全量和部分做种。 |
| `revoke_device_and_silent_root_rotation` | 设备撤权和 Synapse 静默换根分别切断全量与部分连接，验证旧许可在闸门与发现接口均被拒绝。 |
| `fail_closed_30s` | HTTPS 反代断开存量连接并阻断重连，使用生产 30 秒阈值，限 35 秒内断流并拒新。 |
| `helper_sqlcipher_restart_recovery` | 首个做种子进程和 Helper 退出后重开同一会话，核对 global 与 content 流的游标和撤权集合。首次追平前拒放，追平后仅放行有效许可。 |
| `chat_*` | 验证直连、覆层、三类会话、离线命中与淘汰、成员退出、入口及多来源共享密文。撤回一条来源时，另一条来源的预览保护同一对象，关闭预览后按对象清一次。 |
| `private_files` | 验证申请审批、同账号设备隔离、绑定校验、硬截止、撤权墓碑、重启与退空间。 |
| `neutral_seeding` | 暂停两台设备的撤权批次投递，撤销其中一台的读取授权，再动态加种。验证注册快照含该撤权且高于全局游标，追平前拒绝读块，追平后仅有效许可可读。冷启动再次验证快照与门禁。发布者与两个贡献节点并发读块，撤权后共用断流期限。撤权贡献者重启后仍为有效访问者供块。 |
| `transfer_policy_and_cache` | 在生产种子池上验证上下行限速、电池、计费网络及手动兜底、LRU 淘汰与注销。先下载大文件，再下载小文件，重新访问大文件后缩减配额，要求只淘汰小文件。检查空池、重复清理、在用与断点、发送和发布责任、注销失败重试、恢复期间旧会话隔离、未知归属、重启索引与配额。 |
| `zero_plaintext_disk_audit` | 独立生成真实下载和 SQLCipher 写入，检查数据库、WAL、SHM、密文缓存和 Linux .vault，在 Helper 运行时及关闭后扫描整棵客户端数据目录，匹配明文标记、文件密钥、保险库密钥与会话凭据。 |

`OpenS4Chat` 在恢复结束后才返回。Core 同包测试 `TestS4ClearDuringCacheRecovery` 在获取第二页索引时清理，验证首个已完成下载计入跳过，恢复后可清理。真栈在同一恢复阶段核对旧会话隔离。

撤权和失联场景先在待测连接上请求第 0 块，将完整 ENF1 响应与已通过 Merkle 验证的密文块及证明逐字节比对。三块中只取一块，再触发事件。只接受无数据的远端 EOF 或连接重置，本地取消、主动关闭和读超时均失败。重启场景的子进程也会等待断流确认后再退出。

Helper 注册、恢复会话及退出后，扫描隔离根目录下的文件，查找 Rust `Profile::save_session` 写出的紧凑 JSON 字段标记 `"access_token":` 和 `"refresh_token":`。负例使用随机合成数据跨读取边界验证。另在全盘审计中匹配夹具持有的随机样本。检查不请求 Helper 内部令牌，无法识别脱离字段单独写出的未知令牌、其他编码或两次采样间已删除的内容。

套件仅在临时 Synapse 配置中放宽单一回环来源的注册限额。EasyTier 私有中继关闭 `bind_device`，优先监听 `127.0.0.2`，绑定失败时回退到 `127.0.0.1`。正常结束和测试失败均通过清理回调回收子进程与临时目录，执行 Compose down 并核查项目容器、网络和卷是否归零。
