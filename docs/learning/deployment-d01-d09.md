# 零基础部署教程 · 让后端跑得住

> 本文记录 D01–D09 实验环境和当时的验证结果。当前单实例部署见[私网工作台指南](../deployment/private.md)。默认 Compose 仅启动 MySQL 和 Go。复现实验中的 Redis 场景时，需显式叠加 `-f compose.yaml -f compose.redis.yaml`，并为 `scripts/lab/verify.py` 添加 `--expect-redis`。

前面的章节讲手机请求如何经过 Go、MySQL 和 Connector。这章讲如何把同一套程序放进可重复启动的环境，以及出了问题怎样找到原因。部署参数和验证记录见[技术手册](../backend/d01-d09.md)。

## 1 · 一台机器里可以有多个服务

想象你开了一家办事处。Go Server 是柜台，MySQL 是账本，Redis 是写着“当前谁在线”的白板，Caddy 是装了门锁的入口。Connector 放在真正能打开项目文件的电脑上，它主动连到柜台。

```mermaid
flowchart LR
    Client["手机或浏览器"] -->|HTTPS 和 WebSocket| Caddy
    Connector -->|主动建立 WebSocket| Caddy
    Caddy --> Go["Go Server"]
    Go --> MySQL
    Go --> Redis
    Go --> Files["附件数据卷"]
    Connector --> Workspace["工作站的项目目录"]
```

| 名词 | 可以这样理解 | 本项目例子 |
| --- | --- | --- |
| 镜像 | 程序和它的运行环境打成的包 | Go Server 镜像、MySQL 镜像 |
| 容器 | 镜像运行起来的一个实例 | 正在响应请求的 Server |
| 卷 | 容器重建后还能接回去的存储目录 | `mysql-data`、`files-data` |
| Compose | 写下有哪些容器、怎样通话的一张配置图 | `compose.yaml` |
| 摘要 | 镜像内容的指纹 | `image: ...@sha256:...` |

先按 [README](../../README.md#启动-go-后端) 启动，观察 `docker compose ps` 中的服务达到 healthy。查看健康状态不需要登录。

```powershell
Invoke-RestMethod http://127.0.0.1:8080/api/v2/health/live
Invoke-RestMethod http://127.0.0.1:8080/api/v2/health/ready
```

`live` 问柜台有没有开门。 `ready` 还要问账本和白板是否可用。MySQL 离线时，Go 可以让 liveness 返回 HTTP 200，让 readiness 返回 HTTP 503。读 [健康接口](../../internal/server/server.go)。

`ready` 的第一步是给数据库和 Redis 的探测共享一个截止时间。下面是数据库部分的节选。

```go
ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
defer cancel()
var found string
err := s.db.WithContext(ctx).Raw(
    "SELECT version FROM schema_migrations WHERE version=?", schemaVersion,
).Row().Scan(&found)
```

`schema_migrations` 记录已经装过哪些数据库结构。 `schemaVersion` 是 Go 要求的版本。MySQL 连得到、版本记录也查得到，这一步才成功。 `?` 会由驱动绑定实际参数。 `defer cancel()` 在函数结束时回收计时器。响应里的 `checks.database`、`checks.redis` 和 `checks.realtime` 帮你定位哪一项出了问题。

## 2 · 为什么程序包不放密码

同一个镜像可能复制到许多机器。密码放进打包结果，每份镜像都会带走一份。Compose 在启动时把秘密文件挂到对应容器。打开代码能看到这段读取顺序。

```go
value, path := os.Getenv(name), os.Getenv(name+"_FILE")
if path == "" {
    return value, nil
}
if value != "" {
    return "", errors.New("set " + name + " or " + name + "_FILE")
}
file, err := os.Open(path)
```

环境变量是程序启动时收到的配置，文件路径告诉程序到哪读取内容。这段判断避免两个来源互相覆盖。 `aa_secret` 也用于解开先前保存在 MySQL 的部分配置，恢复旧数据时要一起带原来的值。读 [environment.go](../../cmd/agents-server/environment.go)。

## 3 · HTTPS 的地址从哪来

手机访问 `https://aa.example.org` 时，看到的是 Caddy。Caddy 把请求送到 Docker 内部的 `server:8080`。Go 生成 OAuth 回调需要公开地址。 `AA_PUBLIC_ORIGIN` 把公开入口告诉 Go。

WebSocket 先用 HTTP 请求升级，建立后两端都能持续发消息。反向代理要接过这次升级，否则登录和列表可能正常，实时输出却失效。上传请求先过 Caddy 的整包限制，再过 Go 对单文件和会话的检查。读 [Caddyfile](../../deploy/Caddyfile) 和 [origin 处理](../../internal/server/server.go)。

打开会话时，App 先带登录凭据请求 `POST /api/v2/ws-ticket`，说明要订阅的会话。Go 检查会话归属，生成短期的一次性票据。App 带它升级到 `/api/v2/sessions/{sessionId}/ws`，收到 `session.subscribed` 后继续收事件。Redis 实验性断线时，拿票这一关会清楚地失败。重连时申请新票，用 Timeline 和 events 接口补读断线期间的持久状态。读 [签发与使用票据的代码](../../internal/server/streams.go)。

## 4 · 代码怎么做到停机不挂住

服务收到退出信号后，先进入排空状态。它拒绝新业务请求并关闭 WebSocket，让等待设备 RPC 回应的请求可以结束。普通 HTTP handler 有一段时间完成工作，随后释放文件和数据库句柄。

```go
s.BeginDrain()
shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
defer cancel()
if err := httpServer.Shutdown(shutdown); err != nil {
    _ = httpServer.Close()
    return err
}
```

`context` 在这段代码里是一张带截止时间的工作单。TCP 关闭后，客户端重新申请 WS 票据。Connector 重新取得 Redis 租约后才能接单。业务已经派发时，用旧操作 ID 查询回执。读 [main.go](../../cmd/agents-server/main.go)。

## 5 · 用一次请求串起日志

找一条旧会话读 Timeline，打开浏览器开发者工具的网络面板，记下响应头里的 `X-Request-ID`。开启 debug 时，HTTP 日志会写该请求 ID、路由模板、状态码和耗时。执行设备 RPC 时还能看见 `rpcId`、设备、Runtime 和会话 ID。同一个 HTTP 请求可能对应几次 RPC。

指标帮助回答总体问题，例如最近超时次数、多少请求正在排队。日志帮助回答具体问题，例如某一次请求用的是哪台设备、在哪一跳断了。管理员指标接口以 Prometheus 文本列出数据。请求号只进日志，避免每个请求在指标系统里变成一条新时间线。读 [diagnostics.go](../../internal/server/diagnostics.go)。

练习时把独立试验项目里的 Redis 停掉，同时访问两个健康接口。观察 200 和 503 的差别。恢复 Redis 后再查在线设备，解释为什么设备重连可能比 Redis 恢复稍晚。

## 6 · 备份要能打开和继续工作

复制数据库时，需要一并保存附件。两边的内容由会话 ID 和文件 ID 关联。先让 Go 暂停写入，再保存 MySQL 和文件。执行端也要停下来，等它把检查点写完。检查点像读书时留下的书签，决定恢复后从哪继续同步。

备份清单用 SHA-256 校验内容。恢复使用独立 Compose 项目和空卷。用原账号登录，检查旧会话、附件和 Connector 绑定。保存对应的旧 Go 镜像和 schema 版本，让回退有明确的数据起点。读 [恢复步骤](../backend/d01-d09.md#d07--备份恢复与回退) 和 [snapshots.py](../../scripts/lab/snapshots.py)。

## 7 · 压力来了，程序为什么要说忙

同时请求的设备任务超出容量时，让多出的任务尽快收到忙，有利于客户端恢复。本项目给每条设备连接设置了待回答 RPC 的上限，也限制了通知和实时投影的条数和字节数。客户端太慢时，Go 丢掉内存中的投影队列并要求客户端重新读取 MySQL。

1. Go 单元测试验证某个行为，例如第 65 个并发待答请求怎样处理。
2. 集成测试让 Go 连真 MySQL、Redis 和 WebSocket，故意断开连接、重发事件或堵塞客户端。
3. 原手机端到端测试从安装好的 App 出发，走一整条真实网络和 Runtime 路径。

CI 是 GitHub 自动替你跑的前两类检查。 `go test -race ./...` 会在测试期间观察多个 goroutine 对同一块内存的访问顺序。部署任务也会从空卷启动 HTTPS，备份后恢复到第二个项目，再用原来保存的凭据检查结果。读 [质量测试](../../internal/server/quality_integration_test.go) 和 [CI 工作流](../../.github/workflows/quality.yml)。
