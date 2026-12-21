# verify-s4

`verify-s4` 是 S4-0 的真实跨仓验真编排底座。默认只运行本地、无外部副作用的契约测试。真实套件必须显式开启 `-verify-s4`，并要求 Docker 本地 Unix socket、EverNet-server checkout、PostgreSQL 19 Compose 服务、黑盒 Synapse 和 EasyTier no-TUN bundle。

```sh
make verify-s4 \
  VERIFY_S4_SERVER=/absolute/path/to/EverNet-server \
  VERIFY_S4_IMAGE=sha256:... \
  VERIFY_S4_ENTRY=/absolute/path/to/matrix-entry \
  VERIFY_S4_HELPER=/absolute/path/to/evernet-matrix-helper \
  VERIFY_S4_EASYTIER=/absolute/path/to/easytier-v2.7.1
```

也可以直接运行

```sh
GOWORK=off go test ./tools/verify-s4 -run TestS4Live -count=1 -args \
  -verify-s4 \
  -verify-s4-server /absolute/path/to/EverNet-server \
  -verify-s4-image sha256:... \
  -verify-s4-entry /absolute/path/to/matrix-entry \
  -verify-s4-helper /absolute/path/to/evernet-matrix-helper \
  -verify-s4-easytier /absolute/path/to/easytier-bundle
```

`EVERNET_S2_PERMIT_SEED` 只注入隔离 Compose 服务的环境，不写入命令行、日志、文件或生产配置。套件为每次运行生成新的种子。任何缺少的真实依赖会在启动前报告具体路径或命令证据，避免把模拟流量报告为 E2E 通过。

实时阶段清单包含 PostgreSQL 19、Synapse 与指定的黑盒 matrix-entry、指定不可变镜像的 EverNet-server、多设备隔离、TLS 1.3 SPKI pin、EasyTier v2.7.1 no-TUN、密文传输、infohash 劫持拒绝、Seeder Merkle 持有证明拒绝、`RevokeDevice`、Synapse 静默换根、30 秒 fail-closed、真实 Helper SQLCipher 重启恢复、初始拒放和原始数据库/WAL/缓存零明文扫描。缺少任意输入或任意 actor 尚未完成时，测试失败并保留具体阻塞证据。容器、网络、卷、Helper 和测试进程均由运行账本跟踪，测试退出路径统一回收。
