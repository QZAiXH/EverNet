# verify-s4

`verify-s4` 是 S4-0 的真实跨仓验真编排底座。默认只运行本地、无外部副作用的契约测试。真实套件必须显式开启 `-verify-s4`，并要求 Docker 本地 Unix socket、EverNet-server checkout、PostgreSQL 19 Compose 服务、黑盒 Synapse 和 EasyTier no-TUN bundle。

```sh
make verify-s4 \
  VERIFY_S4_SERVER=/absolute/path/to/EverNet-server \
  VERIFY_S4_EASYTIER=/absolute/path/to/easytier-bundle
```

也可以直接运行

```sh
GOWORK=off go test ./tools/verify-s4 -run TestS4Live -count=1 -args \
  -verify-s4 \
  -verify-s4-server /absolute/path/to/EverNet-server \
  -verify-s4-easytier /absolute/path/to/easytier-bundle
```

`EVERNET_S2_PERMIT_SEED` 只注入隔离 Compose 服务的环境，不写入命令行、日志、文件或生产配置。套件为每次运行生成新的种子。任何缺少的真实依赖会在启动前报告具体路径或命令证据，避免把模拟流量报告为 E2E 通过。

实时阶段清单包含 PostgreSQL 19、Synapse 与 matrix-entry、EverNet-server、多设备隔离、TLS 1.3 SPKI pin、EasyTier no-TUN、密文传输、infohash 劫持拒绝、Seeder Merkle 持有证明拒绝、`RevokeDevice`、Synapse 静默换根、30 秒 fail-closed、Helper SQLCipher 重启恢复、初始拒放和原始数据库/WAL/缓存零明文扫描。容器、网络、卷、Helper 和测试进程均由运行账本跟踪，测试退出路径统一回收。
