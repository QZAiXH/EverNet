# S3 跨仓验真

在 macOS 使用本机 Docker、原生测试 Keychain，以及冻结的客户端和服务端候选。套件按运行创建独立 Compose 项目、PG 19、Synapse、随机账号、设备、密钥和回环端口。结束时关闭 Helper、代理与子测试，删除容器、网络、卷和本机临时目录，并按项目标签检查 Docker 资源是否回收。

## 准备

从 `EverNet` 根目录执行。`SERVER_CHECKOUT` 指定配套的 `EverNet-server`，`IMAGE_ID` 使用候选镜像的 `docker image inspect --format '{{.Id}}'` 结果，`MATRIX_ENTRY` 指定同一候选为容器架构构建的入口。所有部署输入使用绝对路径，所有容器镜像需已在本机。

```sh
S3_BUILD=$(mktemp -d "${TMPDIR:-/tmp}/evernet-s3-build.XXXXXXXX")
/bin/sh tools/verify-s3/build-helper.sh "$S3_BUILD"
S3_HELPER="$S3_BUILD/debug/evernet-matrix-helper"
```

构建脚本沿用 Rust 仓的 `Cargo.lock` 和 `verify-s1` Keychain，在临时源码上附加 SDK 取证、SQLCipher 提交前后断电点及单次 IPC 丢回包。探针重开接收方的 SQLCipher 库，核验每条事件的实得密钥、解密结果、关系目标及 SDK 信任。测试日志只记录状态、计数和顺序。构建目录由调用者在复跑结束后回收。

## 复跑

```sh
GOWORK=off go test -mod=readonly -count=1 -timeout=30m -v ./tools/verify-s3 \
  -run '^TestS3Live$' -args -verify-s3 -verify-s3-server "$SERVER_CHECKOUT" \
  -verify-s3-image "$IMAGE_ID" -verify-s3-entry "$MATRIX_ENTRY" -verify-s3-helper "$S3_HELPER"
```

用 `-run '^TestS3Live$/^(temporary|associated|direct)$'` 选择单项或匹配多项。其余参数相同。

- `temporary`、`associated` 核对 143 条编号消息、完整邀请和 JOIN 顺序、可翻页内容、已同步设备的实得密钥、历史副本、补钥请求和转发、同账号备份恢复及逐人核验。L1-03 包含过期的接受、拒绝、撤邀及退踢。关联群另验证两代空间邀请、自退和移出、两房分别解冻、旧待发及待对账操作，并用独立临时群和单聊对照。
- `direct` 核对独立验签、互发、未验证设备缺钥、发方各设备退出后的接收、私密标记及 B4 入口拒绝。文本、回复、编辑、撤回各用同一操作 ID 穿过本机提交前后断电、Helper 存活时的 IPC 丢回包、离线重启、并发重投、异内容冲突和 Matrix 丢回包，核对完整新增事件集、接收方结果及关系。L1-02 包含跨设备撤回、重启清理及主动恢复。
- `TestS3ServerAndLegacy` 可筛选 `postgres_matrix`、`wire_contract`、`published_entry` 或 `legacy_tcp`。`postgres_matrix` 通过临时 `-overlay` 在两类群实测退踢竞争、单独自退、单独踢人、在途密文与密钥、旧代重放，核对 PG 中原 Source、Grant 和 Permit。它也保留既有 PG 补偿、并发绑定、崩溃和列表断言。`published_entry` 复用既有发布入口。`legacy_tcp` 使用 `ace14a01` 归档源码编译，追加独立和空间 TCP 流在普通退踢期间的回显，以及断流恢复后持旧 Permit 对新挑战的拒绝检查。子程序只上报白名单阶段、行号、状态、HTTP、业务原因、计数和时间。
- `TestS3Native` 另外传 `-verify-s3-desktop "$DESKTOP_CHECKOUT"` 指向含 `verify_s3_desktop` 和已构建 `apps/desktop/web/dist` 的组合候选。私有 Unix 套接字提供断网、逐房暂停补偿，以及暂停指定账号在指定房间内发送消息和分钥。每种开关先经过真实 HTTP 作用域及恢复探测，随后记录宿主实际命中。用 `-verify-s3-native-run '^TestS3NativeWebView$/^space_old_queue$'` 或 `-verify-s3-native-run '^TestS3NativeWebView$/^temporary_old_queue$'` 单独核对冷启动后跨 JOIN 的原队列。宿主负责实际 WebView、页面操作和 IPC。

默认 `go test` 不启动外部服务。以下命令仅编译相同的旧版、Go 和服务端联测夹具。

```sh
GOWORK=off GOPROXY=off go test -mod=readonly -count=1 -v ./tools/verify-s3 \
  -run '^TestS3FixtureCompile$' -args -verify-s3-compile-fixtures -verify-s3-server "$SERVER_CHECKOUT"
```

显式验真时，缺失基础设施、空筛选、选中子测试未执行及回收失败均报错。用 `-count=2 -timeout=60m` 连续运行同一分组。中断取证可用 `go test -mod=readonly -c -o "$S3_RUN/verify-s3.test" ./tools/verify-s3` 编译独立二进制，在 `tools/verify-s3` 目录运行它，沿用相同的 `-verify-s3-*` 参数，并将 Go 运行参数写成 `-test.run`、`-test.v`、`-test.timeout`。看到隔离项目启动后向该测试进程发 `SIGINT`，保留退出码和对应容器、网络、卷为零的记录。
