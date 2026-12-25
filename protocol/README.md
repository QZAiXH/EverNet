# EverNet 公开 HTTP 协议

`proto/evernet/v1/` 定义健康检查 `GET /v1/health`、服务引导 `GET /v1/bootstrap` 及错误原因。服务引导返回 `transport`、`push`、`capabilities`、推荐的 `defaultHomeserverUrl`、`serverDisplayName` 和 `accountRecoveryGuidance`。未提供推荐 Homeserver 时，`defaultHomeserverUrl` 返回空字符串。HTTP 响应使用 Protobuf JSON 映射，健康检查的 `protocolVersion` 为 `0.2.0`，`serverTime` 为 UTC RFC 3339 字符串。错误响应沿用 Kratos 的 `code`、`reason`、`message` 和可选的 `metadata`，`reason` 的业务值定义于 `reason.proto`。

Go 服务端用 `RegisterControlPlaneServiceHTTPServer` 注册路由。OpenAPI 声明 `application/json`、`application/protojson` 和结构化错误响应，TypeScript 契约位于 `gen/ts/evernet/v1/`。Kratos `v3.0.0` 的 HTTP 和错误包间接依赖 `google.golang.org/grpc`。`TestNoGRPCArtifactsGenerated` 检查源码直接导入、依赖声明和生成产物。

在此目录执行以下命令。协议模块声明 `go 1.27`，以便加入跨仓测试使用的同版本 `go.work`，并建议使用 `go1.27.4` 工具链。OpenAPI 生成步骤调用 `protoc-gen-openapi`，为 Kratos 支持的两种媒体类型复用同一响应结构。

```sh
buf lint
buf generate
go test ./...
```

`third_party/` 中的 Google HTTP 注解与 Kratos 错误选项取自 Kratos `v3.0.0`，OpenAPI 注解取自 gnostic `v0.7.1`。这些文件供 Buf 解析协议定义。

S2 生成适配位于 `internal/s2gen`。安装 `shared-ts` 已锁定的开发依赖后，可在协议目录运行 WS 帧的静态断言。

```sh
../packages/shared-ts/node_modules/.bin/tsc --strict --exactOptionalPropertyTypes --noEmit --skipLibCheck --target ES2022 testdata/s2-websocket-types.test.ts
```

## S2 设备授权与联机（`protocol/v0.3.0`）

Go 使用 `RegisterS2ControlPlaneServiceHTTPServer` 注册设备及联机 REST。统一撤权订阅见下文 S5 契约。

REST 的 `application/json` 与 `application/protojson` 均使用 ProtoJSON 映射。JSON 使用生成的 lowerCamelCase 字段和枚举名称，普通业务时间使用 UTC RFC 3339。以字符串表示的游标和登记到期秒数使用规范十进制，零写作 `"0"`，其他值无前导零。游标按无符号 64 位整数比较。Kratos 服务可在创建时加入 `S2HTTPJSONOptions()`，让两个媒体类型复用 S2 的 ProtoJSON 编解码，并在空撤销页序列化 `events: []` 和两个水位。生成的 Go 客户端使用默认的 `application/protojson`。用于 URL 路径的公开引用是非空的 URL 安全标识，字符集为 `[A-Za-z0-9_-]`。同名路径参数由 URL 决定，生成的请求体只包含为该路由绑定的字段。

HTTP 错误沿用 `ErrorResponse`。客户端按 `reason.proto` 的稳定 `REASON_*` 名称分支，`message` 供诊断。未授权的查询只向调用者返回其有权获知的对象和状态。

### 登记与主密钥冻结

控制面登记 `challengeId`、32 字节随机 `nonce`、到期秒数及所有预期签名字段。挑战默认 120 秒有效。提交只携带挑战 ID 和两份签名。控制面使用独立只读服务账号查询 Synapse，校验 `master_key → self_signing_key → device_keys[deviceId]` 和两份持钥证明。公开 API 接收的凭据是挑战签名与业务设备请求签名。Matrix 用户 `access_token` 留在客户端。

记 `B64` 为无填充 Base64url，字符串先编码为 UTF-8。以下每行使用 LF，末行也带 LF。挑战中的公钥、nonce、摘要和签名均为该编码。`operationDigest` 是下列原文的 SHA-256 再经 `B64` 编码。

```text
evernet.s2.register-device.v1
B64(mxid)
B64(device_id)
device_pub
```

登记的两把 Ed25519 私钥签同一原文。Go 宿主先核对 `aud` 是已配置的控制面 HTTPS origin。Rust helper 核对当前会话、设备公钥和重算的摘要，并取 Matrix 当前 `ed25519:<device_id>` 对应的签名。

```text
evernet.s2.registration.v1
B64(aud)
B64(challenge_id)
nonce
expires_at
operation_digest
B64(mxid)
B64(device_id)
device_pub
```

`TestS2RegistrationSignatureVector` 固定跨任务登记样例及逐字段篡改检查。登记成功或有效的冻结提交均在同一事务消费挑战。同一个挑战至多消费一次，过期或已消费分别返回 `REASON_REGISTRATION_CHALLENGE_EXPIRED` 或 `REASON_REGISTRATION_CHALLENGE_CONSUMED`。

首次登记钉扎 Matrix 主公钥。敏感请求（含已登记设备请求）和活跃 Provider 撤销流都需要刷新钉扎状态。检测到主密钥变更时，冻结、两侧关联授权失效与写入撤销记录在同一事务生效。Visitor 已获授权和 Provider 已给授权均受影响。登记提交在验证当前签名链和双签后返回 HTTP 200，且 `device` 或 `frozen` 恰好出现一个。冻结分支仅包含 `REASON_ACCOUNT_KEY_FROZEN`、旧指纹和当前指纹，其值是对相应原始 Matrix 主公钥做 SHA-256 后的 `B64`。普通敏感请求报告 `REASON_ACCOUNT_KEY_FROZEN`。人工重确认由服务端本地管理入口核对账号和两份指纹并重新查询 Synapse。确认后设备重新登记并重新申请授权，旧资格和授权继续失效。

`DELETE /v1/s2/devices/{deviceIdB64}` 撤销业务登记。路径段取目标 Matrix `deviceId` 的 UTF-8 字节，再做无填充 Base64url 编码。控制面从业务设备认证取得调用方账号，在同一事务中按该账号和解码后的 Matrix 设备 ID 查找当前有效登记，撤销该登记及其作为 Visitor 获得和作为 Provider 给出的关联联机授权，并写入撤销事件。调用方账号下无匹配的有效登记时返回 `REASON_NOT_FOUND`。成功返回 HTTP 200 和 `{}`。Matrix 设备删除及账号级注销沿用各自的既有流程。

### 设备请求签名

签发公钥发现和两条登记路由可在设备登记前调用。其他 S2 路由及 WS/SSE 的初始 GET 需要以下请求头。

```text
Authorization: EverNet-S2 B64(mxid).B64(device_id).unix_seconds.nonce.signature
```

请求时间为规范十进制 Unix 秒，`nonce` 为 32 随机字节的 `B64`，`signature` 为设备业务 Ed25519 签名的 `B64`。`aud` 取已配置的控制面 HTTPS origin。签名覆盖客户端实际发出的原始请求目标（含转义和查询顺序）与请求体字节。无请求体时摘要为 SHA-256 空串。每次请求和重连均使用新 nonce 和签名，时间偏差大于 30 秒或同设备 nonce 重用时拒绝。服务端在升级或开始推送之前验签。认证信息放在请求头中。

```text
evernet.s2.control-request.v1
B64(aud)
B64(mxid)
B64(device_id)
UPPERCASE_HTTP_METHOD
B64(raw_path_and_query)
B64(SHA-256(raw_body))
unix_seconds
nonce
```

### Space、Service、Source 与 Grant

- `Space` 是轻量成员范围，`matrixSpaceRef` 可以省略。空间所有者可创建限时、限次的加入码，有效期为 1 至 3600 秒，使用次数为 1 至 100 次，默认 600 秒且限用一次。加入码是只在创建时返回的秘密，加入请求通过 JSON body 提交。控制面保存摘要、截止时间、状态和用量，并在同一事务检查可用性、添加成员及扣减用量。已加入成员重试时保留成员关系，无需再次消耗用量。
- 已登记 Provider 可发布自己的 `Service` 和 Gate 地址。Provider 可为自己加入的 Space 创建面向该空间成员的 `space_service` 来源，也可向一台已登记 Visitor 设备创建 `direct_share` 来源。一个服务可有多个独立 `Source`，列表提供可见来源和服务摘要。来源撤销影响该来源的 Grant 和 Permit。关闭服务影响其全部来源。
- `Grant` 绑定申请设备和单个来源，由该服务的 Provider 审批。审批设定不可变的绝对截止 `hardExp`，精度为整秒。已批准的有效 Grant 可签发 Permit，且只有持有该 Grant 的设备可按服务引用发现 Gate 地址。逐设备、逐来源撤销 Grant 时，同一服务的其他有效授权继续生效。
- 直连发现返回 `direct.gateAddress` 和 `direct.tlsSpkiSha256`。指纹为叶证书 DER `SubjectPublicKeyInfo` 的 SHA-256 再经 `B64` 编码，Visitor 在 TLS 1.3 握手中核对。`easyTierGateAddress` 表示 EasyTier no-TUN Gate 路由。控制面鉴权决定发布者与发现者，真实本地服务地址留在 Provider 宿主。

### Permit 与 TCP 持钥证明

服务端先提交授权和 Permit 记录，再签发 JWS Compact（RFC 7515）。格式为 `B64(protected_header).B64(payload).B64(signature)`，签名输入是前两段及其中间的点组成的原始 ASCII 字节。protected header 固定 `typ=evernet-permit-v1`、`alg=Ed25519`（RFC 9864），`kid` 必须标识从预配置 HTTPS 控制面 origin 发现的可信签发公钥。消费者通过 `issuer` 和 `kid` 选择可信公钥，并检查类型与算法。

Payload 为 UTF-8 JSON，使用 `permit_id`、`mxid`、`device_id`、`device_pub`、`resource_ref`、`source_id`、`issuer`、`aud`、`exp`、`hard_exp` 和 `state_version`。`device_pub` 为 32 字节公钥的 `B64`，`exp` 和 `hard_exp` 为 JSON 整数 Unix 秒，`state_version` 为十进制字符串。`aud` 是 Provider 的 `deviceRef`。Go 可用 `PermitProtectedHeader` 和 `PermitClaims` 读写这两段 JSON。消费者必须验证收到的原始 JWS 签名并拒绝重复字段、错误类型、缺失字段和不支持的 JOSE 扩展。[固定样例](testdata/s2-permit-v1.json)包含签发公钥、解码后的头与载荷、完整 Permit，供服务端和 Go Gate 共享。

`state_version` 取自用于判定该次签发授权是否有效的同一数据库快照，值为该快照的已提交全局撤销日志水位。`state_version` 与拉取、推送和 Gate 使用的 `headCursor`、`scannedThroughCursor` 都属于同一撤销日志序列。

Gate 拒绝签发方、目标设备、服务、时间或撤销状态不符的 Permit，并为每条新 TCP 连接下发 32 字节随机 `challenge_nonce`。Visitor 使用 Permit 所绑定的业务私钥签下列 LF 原文。最后一行对完整 JWS 原字符串取摘要。新连接要求 `now < exp ≤ hard_exp`。`hard_exp` 与实时撤销控制已建立连接。重连和续签沿用该 Grant 的绝对截止。

```text
evernet.s2.tcp-pop.v1
B64(aud)
B64(resource_ref)
B64(challenge_nonce)
B64(SHA-256(permit_ascii))
```

### S5 统一撤权与跨仓验收（`protocol/v0.6.0`）

[`s5.proto`](proto/evernet/v1/s5.proto) 和 [共享向量](testdata/s5-vectors.json) 供两仓复用，Go 通过 `protocol.LoadS5Vectors()` 读取。向量的 `valid` 表示对应字段的线缆校验结果。下列事务、身份和生命周期样例供服务端与客户端共同验收。

#### 补拉、快照和推送

使用 `S2HTTPJSONOptions`、`RegisterUnifiedRevocationServiceHTTPServer` 和 `RegisterUnifiedRevocationsWebSocket`。所有 GET 都校验原始请求设备签名，按登记身份过滤。控制面刷新活跃持有者的 Matrix 主密钥，向受影响的设备、服务提供方及对应内容做种端投递各自可见的事件。查询参数禁止指定其他身份、重复值或未知字段。游标均为规范 uint64 十进制字符串，事件 seq 从 1 起，禁止前导零、负数和溢出。未提交事务不能在已发布水位之前补写事件。

- `GET /v1/s5/revocations?afterCursor=40&limit=2` 独占起点 40，按全局记录数扫描，limit 默认 50、范围 1–100。若 41、42 均不可见且已提交至 45，返回 `{"batch":{"events":[],"scannedThroughCursor":"42","headCursor":"45"}}`。持久化后从 42 继续。配置 `S4HTTPPageClientOptions` 的分页客户端遇到超过 64 KiB 的页，从相同起点减半并重新签名。起点超过已提交水位或失效返回 400 `REASON_REVOCATION_CURSOR_INVALID`，重新抓取快照。
- `GET /v1/s5/revocations/snapshot` 无参数。一次原子读取所有可见有效墓碑与已提交 head。完整快照响应上限为 16 MiB，超限时拒绝整份快照并保持闭闸。仅接受 `snapshotCursor == batch.scannedThroughCursor == batch.headCursor`，完整校验后原子替换并从该 head 继续。新登记做种返回的内容快照只初始化该内容，必须等统一流追平该 cut 才开闸。
- `GET /v1/s5/revocations/sse?afterCursor=42` 或 `GET /v1/s5/revocations/ws?afterCursor=42` 二选一，仅允许一个签名 afterCursor。SSE 的 `message` 携带 ProtoJSON `S5WatchRevocationsResponse`，终止时 `error` 携带 ErrorResponse。WS 升级前验签，升级后只接收服务端 ProtoJSON 文本帧，恰含 batch 或终止 error，拒绝客户端应用帧。
- 票 03 将两个同步器切为单一协调器。旧消息类型仅供过渡期编译。启动、身份切换或游标失效时闭闸，按控制面 origin、账号和登记 deviceRef 隔离状态。每次先用 `ValidateAfter` 校验已持久化起点、严格递增的 seq 和 `afterCursor ≤ scannedThroughCursor ≤ headCursor`，再原子应用和持久化。允许可见序号跳跃。空心跳必含 `events: []` 和两项水位。仅追平后续期，30 秒未能证明追平则拒新并断开文件和服务流。重连不延长 hard_exp。

#### 来源和身份

- 按 (domain, sourceKind, sourceId) 与所有非空限定字段取交集。sourceId 标识不可复用的授权实例。file 要求 64 位小写十六进制 contentId。撤回附件 A 同事务写 chat/attachment 和 file/attachment，清密并写墓碑；同密文来源 B 保留。关闭文件版本或服务时逐来源展开，包含已过 exp 仍未到 hard_exp 的连接。
- 空间 A 移出成员时，同事务撤销该成员在 A 的双向文件、服务、关联房间和附件权限。成员级事件带 spaceId 和目标登记 deviceRef，逐授权事件还带 grantId。终止相应预览、传输、回环和 TUN 连接并撤下映射。空间 B、独立群和直接分享保持有效。重新加入使用新授权实例。
- `@a:test` 签名撤销 Matrix 设备 D，仅定位该账号 D 的当前登记。保留同账号 E 和 `@b:test` 的 D。RevokeDevice 原子撤销所有业务与做种并写入统一流后，才调用 Matrix devices.delete；第二步失败只重试第二步。主密钥换根冻结按账号展开至各登记，换恢复密钥不触发。新登记不继承旧授权。

#### 服务与许可

发布 `access={"protocol":"TCP+UDP","ports":[443,7777]}` 后，Source 继承该范围。协议限定 TCP、UDP、TCP+UDP，端口为 1–16 个互异的 1–65535 整数。拒绝省略、通配、范围、重复和越界。可选 alias 为 1–63 位小写 DNS 标签，首尾字母或数字。服务端按 sourceId 分配稳定唯一 meshLabel，本地使用 `<meshLabel>.evernet.internal` 和按来源确定的 `100.118.0.0/16` 地址，保留原端口。两个来源共享服务时仍各自独立寻址。

申请和审批都必须携带 access，逐级用 `Includes` 校验子集。S5 Permit 在上文签名载荷中必含 `grant_id`、`visitor_device_ref` 和批准的 `access`。对来源 S、设备 D、授权 G 仅批准 UDP 7777 时，拒绝 TCP 7777、UDP 443、其他来源、同账号其他设备及缺失绑定。Gate 核对签名、受众、设备持钥证明、水位、授权和绝对截止，再按 `Allows` 放行具体协议与端口。撤销 G 立即断开该授权的回环和系统组网流，其他有效授权继续。

#### 登录恢复与诊断

- 公开 `POST /v1/s5/login:resetPassword` 仅接受 JSON 请求体。短时口令绑定精确 MXID，默认 15–30 分钟有效。错误账号、到期、重放统一返回 400 `REASON_LOGIN_RECOVERY_INVALID`，弱密码在消费前拒绝。并发消费至多一次成功。原子校验消费后调用 Synapse 改密。省略 signOutOtherDevices 或 false 保留其他设备；true 先提交该账号全部设备业务撤权及事件，再登出其他 Matrix 会话。禁止记录口令或密码。
- 独立流式 `POST /v1/s5/diagnostics`，设备签名覆盖实际 ZIP 字节摘要。拒绝匿名或签名错误 401、已撤销 403、冻结 409。只接受 application/zip，要求 Content-Length 与实收长度一致，超过 5242880 字节立即中止并返回 413。伪造魔数、损坏结构返回 400。默认同一 MXID 跨设备合计每小时第 6 次返回 429 `REASON_RATE_LIMITED`。用户同意后上传脱敏包，独立卷存储，返回短 reportId、retentionDays 和 UTC expiresAt，默认 7 天后清理。

### 桌面 Bridge

[`S2Bridge`](../packages/shared-ts/src/index.ts) 扩展 `BootstrapBridge`。通过 `S2Result` 表达业务结果，冻结登记作为已处理的结果返回 `state: "frozen"` 与两份指纹。正常的连接结果提供可复制的本机回环地址、连接路径和绝对截止时间。发布时的 `localTarget` 由宿主用于启动 Gate，控制面收到 Gate 的地址。宿主负责持有和使用 Permit、设备签名及撤销游标。

桌面可将 `listDevices()` 返回的原始 `deviceId` 传给 `revokeS2Device(deviceId)`。宿主编码撤销路由的路径段并签名请求。

## S4 做种端点校验

[v1 契约样例](testdata/s4-seeder-endpoints-v1.json)是客户端与控制面共用的校验依据。Go 测试可导入 `github.com/QZAiXH/EverNet/protocol`，调用 `protocol.LoadS4SeederEndpointsV1()`，将每例的 `Input`（可为 nil）传给校验函数，按 `Valid` 核对结果。`id` 唯一标识样例，`description` 和 `reason_category` 说明预期结果。

`S4SeederEndpoints` 至少提供一条路由。直连地址为最多 512 字节的 `host:port`，须附带 32 字节的规范无填充 base64url SPKI 摘要。覆盖网地址为全局单播 IPv4 加端口。两者端口范围均为 1 至 65535。每种路由只有一个字符串字段，两种路由可以使用相同地址。重复和超量样例在单个字段内用逗号拼接多个地址，按地址格式错误处理。
