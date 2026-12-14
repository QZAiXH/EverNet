# Matrix Rust SDK 0.20.0 补丁核验

证据来自 `Cargo.lock` 解析的 crates.io 源码树。`matrix-sdk`、`matrix-sdk-base`、`matrix-sdk-crypto`、`matrix-sdk-sqlite` 均为 `0.20.0`。以下路径以对应 crate 根目录为起点。

| 历史补丁 | 解析源码与符号 | S1 处置与验证 |
| --- | --- | --- |
| `send-handle-transaction-id.patch` | `matrix-sdk/src/send_queue/mod.rs:3191` 的 `transaction_id(&self) -> &TransactionId`，`:3222` 的 `abort_with_reason(&self, Option<String>) -> Result<bool, RoomSendQueueStorageError>`，`:3377` 的 `unwedge(&self) -> Result<(), RoomSendQueueError>`。队列在 `:1626` 分配事务 ID，直接发送可通过 `matrix-sdk/src/room/futures.rs:308` 的 `with_transaction_id` 传入事务 ID。 | S1 采用 crates.io 发布版。调用方提供事务 ID、持久幂等与重复入队的行为验证留待 S3。 |
| `room-key-recipients.patch` | `matrix-sdk-crypto/src/session_manager/group_sessions/share_strategy.rs:102` 的 `CollectStrategy::OnlyTrustedDevices`，`:1072` 的收件设备过滤。`matrix-sdk/src/client/builder/mod.rs:560` 注入策略，`matrix-sdk-base/src/client.rs:1110` 将其用于发放房间密钥。`matrix-sdk/Cargo.toml:50` 的 `automatic-room-key-forwarding` 开启请求和转发，`matrix-sdk-crypto/src/gossiping/machine.rs:766` 按同 MXID 已验证设备信任规则授权转发。 | 构建客户端时显式启用该策略和 SDK 转发 feature。`make verify-s1` 在真实 Synapse 上关联未验证设备的 withholding 通知、SAS 后的发放与转发事件，并记录 ADR 0003 六条路径的证据。 |
| `received-event-generation.patch` | `matrix-sdk/src/client/mod.rs:3788` 的 `Client::sync` 与 `:3849` 的 `sync_with_callback` 返回应用可管理的 future。 | `SessionRuntime` 使用 `u64` 代际、`CancellationToken` 和 `JoinSet` 管理任务。`generation_switch_drains_tasks_and_discards_stale_callbacks` 验证切换前取消并等待任务、丢弃旧回调。登录、登出与进程退出时序由工单 02 接入。 |
| `local-event-retention.patch` | `matrix-sdk/src/client/mod.rs:3440` 的 `retention_configuration()` 读取并缓存服务端 MSC1763 配置。`matrix-sdk/src/event_cache/mod.rs:550` 的 `clear_all_rooms()` 清除房间事件缓存。 | S1 关闭 SDK 自动事件缓存。精细保留、清理和不回填的行为验证留待 S3。 |

## SQLCipher 和 SDK 连接

- `matrix-sdk-sqlite/Cargo.toml:132` 依赖 `rusqlite 0.41.1`。当前锁定 `libsqlite3-sys 0.39.1`，其 `Cargo.toml:113` 固定 `sqlcipher-src =419.0.6`。采用批准的 `bundled-sqlcipher-vendored-openssl` 路径，解析 SQLCipher 4.19.0，未启用 SDK 的 `bundled-sqlite`。SDK 0.20.0 的 Rustls feature 名为 `rustls-aws-lc-rs`。
- `matrix-sdk-sqlite/src/connection.rs:109` 由 SDK 直接打开池连接。`src/lib.rs:210` 的 `SqliteStoreConfig::key` 在 `src/utils.rs:609` 和 `:674` 导入、导出记录级 `StoreCipher`。这些 API 没有设置页级 SQLCipher key。
- `MatrixStorage` 在 SDK 打开前将 4 个绝对数据库文件路径绑定给当前 Profile 的 Keychain 密钥。`rusqlite::auto_extension::init_auto_extension` 捕获回调 panic。连接初始化先核验 `cipher_version`，调用 `sqlite3_key`，设置 `secure_delete=ON` 和 `temp_store=MEMORY`，再读取 schema。SDK 文件名无匹配路径时拒绝打开。首次打开与新连接使用同一路径，包括 SDK `Client::resume()` 重新创建连接池。初始化回调先设置锁等待，以覆盖 rusqlite 在回调返回后才设置默认 busy timeout 的窗口。
- `sdk_store_is_encrypted_and_reopens_with_the_profile_key` 使用实际 SDK SQLite store 写入状态标记，验证两 Profile 隔离、4 个非空数据库无 SQLite 明文文件头、当前文件和 WAL 中标记为 0、错钥和无匹配密钥拒绝打开。该测试还实际执行 SDK `pause()` / `resume()` 并验证正确密钥仍可读回。
- 会话先取消并等待 `SessionRuntime` 的任务，再调用 `MatrixStorage::close()`。关闭等待 SDK 释放连接，随后清除连接注册中的密钥，并交还仍持锁的 `Profile` 供登出清理。

## 操作级密码 UIAA

- `matrix-sdk/src/encryption/mod.rs:1682` 的重置入口会先上传待替换的交叉签名公钥，再返回可带密码的句柄。Helper 通过 `matrix-sdk-crypto/src/machine/mod.rs` 的 `OlmMachine::reset_cross_signing` 和 `UncommittedCrossSigningReset::commit` 控制同一 `OlmMachine` 的提交顺序。实际替换请求始终携带密码。四个 SQLite store 沿用 SDK builder 的构造方式。为共享 `OlmMachine` 使用 `matrix-sdk/src/client/builder/mod.rs:544` 的 `base_client` 注入点。该入口被 SDK 标为测试用，升级 SDK 时须复核。
- 探测删除时，空设备数组在通过 UIAA 后仍不会删除设备。探测重置时，Synapse `v1.167.0` 先为不同的公钥请求密码，再拒绝缺少 `user_id`、`usage` 和 `keys` 的无效主密钥。用探测会话完成探测请求，再向实际请求提交密码并开启独立 UIAA 会话。实际请求与探测的参数不同，须保留各自的会话边界。
- Synapse `v1.167.0` 的 `validate_user_via_ui_auth` 在允许复用且令牌刚校验过时会忽略 `auth`。删除设备允许复用，已初始化的交叉签名重置禁止复用。严格密码部署须配置 `ui_auth.session_timeout: 0`。正超时由验真使用合成账号和空设备数组复现。

## S3 发送事务与入群边界

- `local.rs` 的 `LocalStore::enqueue` 在同一个 `IMMEDIATE` 事务中按 `(mxid, device, operation_id)` 保存房间、动作及目标、负载摘要、`queued` 状态和已核实的本人 `sender_join_event_id`，`txn_id` 固定为 `operation_id`。同房同摘要返回原项，换房或换负载返回冲突。离线入队可用本机已记录的 JOIN，原 JOIN 缺失的记录保持未绑定。提交后才返回受理并唤醒发送任务。S3 使用这张队列表和 SDK `OlmMachine`，消息和撤回通过带原事务 ID 的 Matrix `PUT` 发送。
- `identity/messaging/sending.rs` 在消息出站前持久化 `in_flight`、请求体、发送代次和信任摘要。重启或丢回包时，`reconcile` 按原账号、设备、房间、事务 ID、方法、路径、请求体摘要和代次核对入口回执。取得匹配的 `event_id` 后持久化 `sent`，时间线按同房间已确认事件关联原操作。尚未准备出站的排队项可直接取消，进入 `in_flight` 后须由入口确认 `not_received` 才可取消或继续发送。继续发送须匹配本人原 JOIN，复核当前准入与信任，按需换钥重新加密，并沿用原 ID。结果未明时保留待核对状态。
- 原 JOIN 缺失或与当前 JOIN 不符时，拒绝继续发送。房间准入读取更新已核实的 JOIN，队列读取可在发送任务复核前识别已换 JOIN 的排队项。Helper 投影 `sender_join_expired`，Go 映射为 `REASON_INVALID_REQUEST`，桌面只显示失效状态，提供核对与安全取消。
- 建群固定 `history_visibility=joined`，`storage.rs` 显式关闭 `enable_share_history_on_invite`。每次准备新的群消息密文前核对当前 JOIN 成员与逐人信任，轮换出站 Megolm 会话，仅向当前成员的可信设备分钥。`timeline.rs` 按事件发生时的本人 JOIN 状态筛选消息与未读，回复和编辑还核对当前接收者在目标事件时的成员状态。
- `send_worker_reconciles_lost_responses_before_retries_cancellation_or_rotation` 覆盖丢回包后的核对、取消与换代。`temporary_group_preserves_only_actual_join_intervals` 和 `space_group_preserves_only_actual_join_intervals` 用受控传输和真实 SDK 加解密验证入群前、离群期间及重入后的可读边界。

## S3 本机清理与恢复

- `storage.rs` 将第五个库 `evernet-local.sqlite3` 纳入 Profile 密钥的路径白名单。沿用 Keychain、`cipher_version` 核验、`secure_delete=ON`、`temp_store=MEMORY`、Unix `0o600` 和关闭时注销密钥。发送队列和清理水位使用该库，配置 WAL 和 `synchronous=FULL`。
- `timeline.rs` 的 `clear_local` 按账号、设备和房间持久化分页水位、边界事件、当前 JOIN ID 及本机操作位置，同时废弃该房间旧游标。常规翻页和未读扫描受水位限制，水位内操作的 RPC 投影隐藏动作。同步与读取发现的撤回证据按账号和房间保存，已确认的本机撤回也参与过滤。
- `storage.rs` 配置 SDK `BackupDownloadStrategy::OneShot`，用恢复密钥启用匹配备份时尝试整批导入会话密钥。`restore_local` 先查本机，已有密钥（含整批导入的密钥）计为 `local_present`。缺钥时尝试 `download_room_key`，按房间和 Megolm 会话补取，并在本机确认取得相关密钥后报告 `restored_from_backup`。补取未成功时，已确认服务端有备份且本机缺恢复密钥则报告 `missing_recovery_key`，其余报告 `backup_unavailable`。整批导入与单会话补取都只处理密钥。
- `restore_local` 按事件复核实际 JOIN 区间、撤回证据和设备信任，分别返回 `key_recovery` 与 `ciphertext_status`。缺乏密钥证据时该字段可为空。分页恢复至少取得一条获准且已解密的消息才解除水位，单事件核查保留水位。常规解密要求 `CrossSigned`，已导入的备份会话若被 SDK 判为来源不可信，须满足备份会话条件并用当前可信设备公钥核验正文签名。
- `business_rpc_persists_through_crash_and_clean_restart_and_isolates_profiles` 在强制退出与正常关闭后扫描数据库和 WAL 中的测试标记。`remote_redaction_survives_restart_and_restore_of_another_message` 与 `verified_sender_is_readable_after_backup_import` 分别覆盖跨设备撤回持久性和备份导入后的授权恢复。
