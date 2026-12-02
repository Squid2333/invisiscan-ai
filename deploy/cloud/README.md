# 站点网络和 PostgreSQL 部署

站点验证使用云端 `10.8.0.1`、A 端 `10.8.0.2`。WireGuard 由 A 端主动连到云端公网 IPv4 的 `51820/UDP`，两边各自只允许对端的隧道 IP。切换到真实主机 A 前，在该主机检查路由和时钟同步，再更新云端的对端公钥和安全组来源。验证库已有测试记录和绑定开发机的订阅及复制槽。正式接入时使用新的数据库卷，按下文顺序初始化两端。

## 云服务器部署清单

本轮云端运行 Ubuntu 22.04、Docker 29.1.3、Compose 2.40.3；两站均使用 PostgreSQL 16.16 和 pgvector 0.8.7。云端经 WireGuard 接收开发机导出的同一份镜像，归档 SHA256 和导入后的根文件系统层校验通过。

| 位置 | 用途 |
| --- | --- |
| `/opt/invisiscan/compose.yaml` | 一站点一个 PostgreSQL 16 + pgvector 容器，直接监听本站隧道 IP 的 TCP 5432 |
| `/opt/invisiscan/.env` | `INVISISCAN_SITE=cloud`、`WG_ADDRESS=10.8.0.1`、`SLOT_WAL_LIMIT=2GB` 和 PostgreSQL 镜像引用 |
| `/opt/invisiscan/pg_hba.conf` | 容器内的 `postgres` 用户通过 Unix socket 管理数据库，对端隧道 IP 只使用复制账号 |
| `/opt/invisiscan/init-site.sh` 和 `/opt/invisiscan/migrations/` | 新数据卷的初始化入口及仓库现有迁移 |
| `/opt/invisiscan/secrets/` | 密码文件和复制客户端的 `repl.pgpass`，各文件由容器里的 `postgres` 用户持有，权限 `0600` |
| `/etc/wireguard/wg0.conf` 和 `/etc/wireguard/invisiscan.key` | WireGuard 配置和本站私钥，由 root 持有，权限 `0600` |
| `/etc/systemd/system/invisiscan-site.service` | 在 Docker 和 WireGuard 之后启动 PostgreSQL |
| Docker 卷 `invisiscan-site-postgres-data` | 本站 PostgreSQL 数据 |
| 阿里云 ECS 安全组 | 验证端出口 IPv4 的 `/32` → UDP 51820 |

## 复建和验收

1. 云端和真实 A 安装 Docker Compose 与 WireGuard 工具。每端在本机生成私钥，通过可信管理连接交换公钥。按 [WireGuard 模板](wg0.conf.example)填好配置，执行 `systemctl enable --now wg-quick@wg0`。检查 `wg show wg0` 的最近握手与收发计数，以及 `timedatectl` 的时钟同步状态。
2. 将 Compose、初始化脚本和仓库 `migrations/` 放入两端的部署目录。根据 [访问规则模板](pg_hba.conf.example)将 `@PEER_WG_IP@` 替换成对端隧道地址。真实 A 的 `.env` 填 `INVISISCAN_SITE=a` 和 `WG_ADDRESS=10.8.0.2`，两端使用相同的 PostgreSQL 镜像。云端无法访问镜像仓库时，可以用 `docker save` 导出镜像，通过隧道传输。校验归档 SHA256 后用 `docker load` 导入，再对照镜像架构和 `docker image inspect` 的 `RootFS.Layers`。
3. 在各自的 `secrets/` 准备本站的 `postgres-password` 和 `repl-password`，通过可信管理连接交换复制密码。每端的 `repl.pgpass` 填对端的连接信息，格式为 `对端隧道IP:5432:invisiscan:invisiscan_repl:对端复制密码`。目录需允许容器用户按路径访问，镜像中 `postgres` 的 UID/GID 可用 `docker run --rm --entrypoint id pgvector/pgvector:pg16 postgres` 确认。复制密码和私钥只留在部署端。
4. 在宿主机部署时将 [systemd 单元](invisiscan-site.service)安装到 `/etc/systemd/system/`，执行 `systemctl daemon-reload` 和 `systemctl enable --now invisiscan-site`。容器首次启动时初始化迁移和 publication。用 `ss -ltn '( sport = :5432 )'` 确认宿主机 PostgreSQL 的 TCP 监听地址。
5. 按 [站点迁移顺序](../../migrations/site/README.md)先在云端执行订阅脚本，再在 A 执行订阅脚本。两端的 conninfo 传入 `passfile=/run/invisiscan/repl.pgpass`。

以云端订阅 A 为例，在 `/opt/invisiscan` 执行下面的命令。A 端对应换成 `cloud_conninfo`、`host=10.8.0.1` 和 `/migrations/site/a/30_subscription.sql`。

```bash
docker compose exec -T -u postgres postgres psql -X -d invisiscan \
  -v ON_ERROR_STOP=1 \
  -v 'a_conninfo=host=10.8.0.2 port=5432 dbname=invisiscan user=invisiscan_repl passfile=/run/invisiscan/repl.pgpass' \
  -f /migrations/site/cloud/30_subscription.sql
```

检查两端 `pg_subscription_rel` 都为 `r`，并确认云端种子记录在 A 出现。分别从 A 写带标记的心跳、从云端写带标记的地点记录，检查跨站点的新增结果。保持两端数据库运行，暂停验证端的 WireGuard 链路，在断网期间再次写入记录。恢复链路后检查记录是否齐全、是否重复，并用 `pg_replication_slots` 的 `confirmed_flush_lsn` 观测积压。

## 开发机验证端

本轮用开发机作为 A 端，通过 [验证端 Compose 覆盖文件](test-client.compose.yaml)让 PostgreSQL 与本项目的 WireGuard 容器共享网络命名空间。执行 `docker compose -f compose.yaml -f test-client.compose.yaml up -d --wait` 前，在部署目录放入覆盖文件、Dockerfile、`.dockerignore`、`wg0.conf` 和上述站点文件。`.dockerignore` 让构建上下文只包含 Dockerfile。开发机验证库独立于 `deploy/dev/` 的开发库。

本轮开发机部署目录和逐项验收报告保存在仓库忽略的 `testdata/site-network-20261202/`。报告含断网时间、恢复时间、WAL 积压和重连前后的复制进程。云端安全组新增的规则以验证端公网出口 `/32` 为来源。
