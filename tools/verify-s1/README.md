# S1 真机验真

在 macOS 执行 `make verify-s1`。默认使用旁边的 `../EverNet-server`，也可以用 `EVERNET_SERVER_DIR` 指向 S1a 服务端工作树。

- 首选将 `EVERNET_CONTROL_PLANE_IMAGE` 设置为本地控制面镜像 ID（`sha256:<64 位十六进制>`）。Compose 对所有服务使用 `--pull never`，并核对运行中的控制面容器确实使用指定镜像；缺少本地镜像就退出。
- 也可提供已发布的 `v0.2.0` 镜像摘要，或者在源码构建时显式传入 `EVERNET_BUILD_NETRC`。仅 Compose 构建子进程接收该变量。Compose 使用独立的无凭据 Docker 配置和本地 Unix socket。镜像拉取若要求认证，验真失败退出。

也可以接入已隔离的测试部署。设置 `EVERNET_VERIFY_CONTROL_URL`、`EVERNET_VERIFY_OPEN_URL`、`EVERNET_VERIFY_TOKEN_URL` 为 `http://127.0.0.1:<port>`，让控制面引导地址指向 open 实例，并通过 `EVERNET_VERIFY_REGISTRATION_TOKEN` 注入 token 实例签发的合成单次令牌。外部部署由调用方负责清理。

每次运行创建独占 Compose 项目、回环随机宿主端口和临时 Profile。启动 open 模式取证，再切换测试 Synapse 到 token 模式。程序只移除本次启动的 Compose 栈和临时数据。正常结束后将脱敏 JSON 写到临时目录，可用 `EVERNET_VERIFY_S1_REPORT` 指定路径。仅用合成账号、密钥和消息内容。

验真在私有临时目录创建原生 Keychain，使用随机测试密码，A/B/C 与 token Profile 使用独立服务名。SDK 探针和真 Helper 共用同一份测试专用二进制，利用原生条目的创建者权限跨进程重开。每个进程在首个操作前禁用 Keychain 交互，直到进程结束。所有读、写、删除均传入测试 Keychain 或由它查出的条目。默认 Keychain、搜索列表和用户条目权限不参与配置。路径缺失、解锁失败或系统要求交互时直接退出。密码只在验真进程环境传递，报告只记录脱敏结果。

`EVERNET_VERIFY_KEYCHAIN_ONLY=1 make verify-s1` 单独运行钥匙串预检。预检核对锁住的钥匙串会拒绝交互，另一进程可以使用测试密码解锁读回条目，且删除操作不会影响另一个测试钥匙串的同名条目。完整验真在预检通过后才启动 Compose。

| 证据 | 核验条件 |
| --- | --- |
| 密钥分发 | B 收到对应 Megolm 会话的 `m.room_key`，并解出真实密文 |
| 密钥请求和转发 | B 缺少旧会话密钥，A 收到对应 `m.room_key_request`，B 收到对应 `m.forwarded_room_key` 后解密 |
| Secret Storage | 错误恢复密钥无法打开，A/B 分别从 Synapse 读回四项匹配的秘密 |
| 加密备份 | A 完成上传，B 从服务端下载指定会话并解密 |
| 密钥导出和导入 | A 生成受口令保护的单会话导出，B 导入一条会话后解密 |
| 历史恢复 | B 对独立历史房间分页，恢复前只有密文，恢复后同一事件解出原文 |

磁盘扫描覆盖正常 `system.shutdown` 与真实 Helper `SIGKILL` 后的非空 SQLCipher 文件、存在的旁文件、加密导出和诊断产物。样本覆盖合成密码、恢复密钥、会话令牌、数据库密钥、交叉签名和备份秘密、Megolm 会话密钥及消息正文。
