# RunWeft 和上游 Python 服务压测

对照组用 RunWeft v0.2.0 和 Agents Anywhere 的 Python 服务 `98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008`。发布说明应写成 **RunWeft（Go + MySQL）与上游（FastAPI + PostgreSQL）的整栈对比**，同时记录各自使用的 Redis 配置。数据库、缓存、协议实现与运行时都会影响结果。

## 1. 首先测同一个业务接口

从真实的历史消息分页开始。每套服务经 Connector API 写入 **20 个会话，每个 100 条消息，每条正文 1 KiB**。脚本逐个读回核对条数和大小。压测轮转这 20 个会话，每次从持久化 Timeline 取最近的 50 条历史消息。这个场景走鉴权、会话归属检查、数据库分页和 JSON 响应。测试数据固定，模型调用次数为零。

测量时轮流启动负载。正式对比建议用单独的压测机，并让两个服务使用同样规格的 Linux 环境。应用各部署一个进程，容器 CPU、内存、网络路径和磁盘规格一致。数据库各使用独立卷，记录连接池设置、Redis 版本及持久化设置、Python worker 数、Go 的 CPU 配额和镜像摘要。先记录默认配置，再另做一轮相同资源下的生产配置对比。如需把结果归因到具体实现，应再用 CPU profile、SQL 查询统计等证据拆解瓶颈。

## 2. 只启动隔离实例

下面示例在**同一台测试机**用两个本机端口跑。需要 Git、Docker Compose、Python 3 和 k6。两个数据库都应为空库。使用当前 RunWeft 仓库里的压测脚本，服务端镜像按对应 Git ref 构建。[安装 k6](https://grafana.com/docs/k6/latest/set-up/install-k6/)

```bash
# 在 RunWeft 仓库目录执行
repo="$PWD"
lab="$repo/backups/benchmark"
mkdir -p "$lab"
chmod 700 "$lab"
git worktree add --detach "$lab/runweft" v0.2.0
git clone https://github.com/anywhere-labs/Agents-Anywhere.git "$lab/upstream"
git -C "$lab/upstream" checkout --detach 98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008

python3 "$repo/scripts/lab/init-secrets.py" --directory "$lab/go-secrets"
cat > "$lab/go.env" <<EOF
AA_SECRET_DIR=$lab/go-secrets
AA_PORT=19080
AA_SERVER_IMAGE=runweft-bench:v0.2.0
AA_PUBLIC_ORIGIN=http://127.0.0.1:19080
EOF
docker compose --env-file "$lab/go.env" -p rw-bench-go \
  -f "$lab/runweft/compose.yaml" up --build -d --wait

cat > "$lab/python-ports.yaml" <<'EOF'
services:
  server-next:
    ports: !override
      - "127.0.0.1:19081:8000"
    environment:
      AGENT_SERVER_WORKERS: '1'
EOF
(umask 077
  printf 'AGENT_SERVER_SECRET=%s\nPOSTGRES_PASSWORD=%s\n' "$(openssl rand -hex 32)" "$(openssl rand -hex 24)" > "$lab/python.env"
)
python_compose=(
  docker compose --env-file "$lab/python.env" -p rw-bench-python
  -f "$lab/upstream/docker/docker-compose.postgres.yml" -f "$lab/python-ports.yaml"
)
"${python_compose[@]}" build migrate-next
"${python_compose[@]}" up -d --wait
curl -fsS http://127.0.0.1:19080/api/v2/auth/config >/dev/null
curl -fsS --retry 10 --retry-connrefused http://127.0.0.1:19081/api/v2/auth/config >/dev/null
```

本机上两个实例同时空闲时可共存。正式测容量时保证另一个实例静默并为两边预留同等资源。上游 Compose 用 PostgreSQL 17 与 Redis 8，RunWeft Compose 用 MySQL 8.4 与固定版本 Redis。用容器名和启动参数记录实际配置。[上游 Python 部署配置](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/docker/docker-compose.postgres.yml)

## 3. 准备同样的测试数据

上游会把 `setup-token:` 写入日志，Go 的口令由初始化脚本生成。两份 fixture 都含实验账号的 Bearer 凭据，存放在隔离目录，报告使用 k6 输出的结果 JSON。若初始化口令过期，重新获取对应服务的初始化口令。

```bash
(umask 077
  "${python_compose[@]}" logs --no-color server-next \
    | sed -n 's/.*setup-token:[[:space:]]*\([^[:space:]]*\).*/\1/p' \
    | tail -n 1 > "$lab/python-setup.txt"
)
test -s "$lab/python-setup.txt"
python3 scripts/lab/benchmark_seed.py --origin http://127.0.0.1:19080 \
  --setup-file "$lab/go-secrets/setup_token" --out "$lab/go.fixture.json"
python3 scripts/lab/benchmark_seed.py --origin http://127.0.0.1:19081 \
  --setup-file "$lab/python-setup.txt" --out "$lab/python.fixture.json"
```

脚本只接受空用户库。两边应输出 `Verified 20 sessions × 100 messages of 1024 bytes.`。凭据有效期间可用同一份 fixture 跑各档负载。

## 4. 用相同到达速率逐级跑

先各用 10 请求/秒跑 30 秒，确认 `checks.rate = 1`、失败为零、`dropped_iterations.count = 0`。再做至少 1 分钟预热，然后用 50、100、200、400 请求/秒逐级测 2 到 5 分钟。每档跑三次，交替先后顺序。

```bash
k6 run -e FIXTURE="$lab/go.fixture.json" -e RATE=10 -e VUS=20 -e DURATION=30s \
  -e RESULT="$lab/go-smoke.json" scripts/lab/benchmark-timeline.k6.js
k6 run -e FIXTURE="$lab/python.fixture.json" -e RATE=10 -e VUS=20 -e DURATION=30s \
  -e RESULT="$lab/python-smoke.json" scripts/lab/benchmark-timeline.k6.js

# 下面是一档正式测试，后续各轮更改速率与结果文件名
k6 run -e FIXTURE="$lab/go.fixture.json" -e RATE=100 -e VUS=100 -e DURATION=2m \
  -e RESULT="$lab/go-100-round1.json" scripts/lab/benchmark-timeline.k6.js
k6 run -e FIXTURE="$lab/python.fixture.json" -e RATE=100 -e VUS=100 -e DURATION=2m \
  -e RESULT="$lab/python-100-round1.json" scripts/lab/benchmark-timeline.k6.js
```

Windows 压测机也可以用 PowerShell 执行同一条脚本。fixture 里的访问地址需对压测机可达，从独立机器测试时请使用隔离测试网络中的实际地址。

```powershell
k6 run -e "FIXTURE=backups/benchmark/go.fixture.json" -e RATE=100 -e VUS=100 -e DURATION=2m -e "RESULT=backups/benchmark/go-100-round1.json" scripts/lab/benchmark-timeline.k6.js
```

预先定好通过条件。脚本示例使用 **p95 < 200 ms、HTTP 失败率 < 0.1%、响应校验成功率 > 99.9%、无丢弃迭代**。请求达到条件的最高测试档位可以作为可持续吞吐量下界。如果有丢弃迭代，先检查压测机 CPU、网络与 VU 数，再用同档重新验证。单个请求失败或延迟显著升高也可能抬高 VU 需求。不要只比较平均延迟或最高瞬时吞吐。[k6 固定到达率](https://grafana.com/docs/k6/latest/using-k6/scenarios/executors/constant-arrival-rate/) · [k6 丢弃迭代](https://grafana.com/docs/k6/latest/using-k6/scenarios/concepts/dropped-iterations/)

测量期间每秒或固定间隔保存应用、数据库、Redis 的 CPU 与内存。以下命令可快速观察，正式报告要按相同频率记录，并同时记录两边数据库的连接数和慢查询。

```bash
docker stats rw-bench-go-server-1 rw-bench-go-mysql-1 rw-bench-go-redis-1
docker stats rw-bench-python-server-next-1 rw-bench-python-postgres-next-1 rw-bench-python-redis-next-1
```

整理时至少记录目标速率、实际成功速率、p50/p95/p99、失败率、丢弃数和进程或容器内存。相同 RPS 下的资源与延迟适合横向比较。三轮都满足条件的最大档位适合写吞吐量结论。[Docker 容器资源统计](https://docs.docker.com/reference/cli/docker/container/stats/)

| 实现与轮次 | 目标 RPS | 实际成功 RPS | p95 / p99 | 错误率 | 丢弃迭代 | 应用 CPU / 内存 | 全栈 CPU / 内存 |
| --- | ---: | ---: | --- | ---: | ---: | --- | --- |
| Go / 第 1 轮 | 100 | | | | | | |
| Python / 第 1 轮 | 100 | | | | | | |

## 5. 再测 RunWeft 的实时链路

| 场景 | 负载 | 通过条件 |
| --- | --- | --- |
| Timeline 写入 | 固定每批条数、消息大小和 Connector 数。分别测试追加新条目和更新同一条目的 revision | 验证持久化完成和读回条数、顺序。把 HTTP 接入延迟与最终可读延迟分别报告 |
| 实时订阅 | 固定 Connector 数与每秒事件数，逐档增加活跃会话订阅。订阅者持续接收同一份流量 | 比较产生到订阅者收到的 p95/p99、无故断连数、事件丢失或重读数、每千条连接的内存 |
| 重连与补读 | 在固定写入负载下，让部分订阅端断开，再用同一游标恢复 | 校验重连端与在线端最后记录一致，记录补读收敛时间。分别测稳定连接和批量重连 |

上游已有 Connector WebSocket 压测。移植到 Go 对照时，先分别做单连接验收，确认两边通过相同协议接收通知、更新同样的条目并能读回。写入尤其要等数据库可读再核对结果，收到 200 或 WebSocket 帧发出属于不同测量点。用可控 Connector 模拟 Agent，这样模型耗时和第三方限流不会进入结果。[上游 WebSocket 压测说明](https://github.com/anywhere-labs/Agents-Anywhere/tree/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/server/loadtests/connector_ws) · [RunWeft 三次故障恢复实验](recovery-demo.md)

停止实验服务并保留数据时，运行以下命令。正式重跑需要用相同条件准备各自的空库。

```bash
docker compose --env-file "$lab/go.env" -p rw-bench-go -f "$lab/runweft/compose.yaml" stop
"${python_compose[@]}" stop
```
