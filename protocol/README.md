# EverNet 公开 HTTP 协议 v0.2.0

`proto/evernet/v1/` 定义健康检查 `GET /v1/health`、服务引导 `GET /v1/bootstrap` 及错误原因。服务引导返回 `transport`、`push`、`capabilities`、推荐的 `defaultHomeserverUrl`、`serverDisplayName` 和 `accountRecoveryGuidance`。未提供推荐 Homeserver 时，`defaultHomeserverUrl` 返回空字符串。HTTP 响应使用 Protobuf JSON 映射，健康检查的 `protocolVersion` 为 `0.2.0`，`serverTime` 为 UTC RFC 3339 字符串。错误响应沿用 Kratos 的 `code`、`reason`、`message` 和可选的 `metadata`，`reason` 的业务值定义于 `reason.proto`。

Go 服务端用 `RegisterControlPlaneServiceHTTPServer` 注册路由。OpenAPI 声明 `application/json`、`application/protojson` 和结构化错误响应，TypeScript 契约位于 `gen/ts/evernet/v1/`。Kratos `v3.0.0` 的 HTTP 和错误包间接依赖 `google.golang.org/grpc`。`TestNoGRPCArtifactsGenerated` 检查源码直接导入、依赖声明和生成产物。

在此目录执行以下命令。协议模块声明 `go 1.27`，以便加入跨仓测试使用的同版本 `go.work`，并建议使用 `go1.27.4` 工具链。OpenAPI 生成步骤调用 `protoc-gen-openapi`，为 Kratos 支持的两种媒体类型复用同一响应结构。

```sh
buf lint
buf generate
go test ./...
```

`third_party/` 中的 Google HTTP 注解与 Kratos 错误选项取自 Kratos `v3.0.0`，OpenAPI 注解取自 gnostic `v0.7.1`。这些文件供 Buf 解析协议定义。
