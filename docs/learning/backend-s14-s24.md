# 零基础后端教程 · 从发消息到多实例

读这一章前，可以先看 [S01–S07 的登录与设备](backend-s01-s07.md)，再看 [S08–S13 的会话和 Timeline](backend-s08-s13.md)。想查请求参数或启动配置时，打开 [S14–S24 技术文档](../backend/s14-s24.md)。

## 1 · 一条消息会经过哪些地方

把 Go Server 当成前台，Connector 当成连在你的电脑上的接线员，Runtime 当成真正回答问题的程序。手机把问题交给前台。前台先查这个会话属于谁，再把问题交给正确的接线员。接线员把 Runtime 的回答一段一段传回来。

1. 手机用 HTTP 发出 `POST /api/v2/sessions/{id}/runtime/messages`。请求头带账号令牌。
2. Gin 找到 `sendMessage`。Go 校验 JSON 和会话权限。原来导入的会话要接管后才可发送。
3. Go 写入 MySQL 发送回执，接着经 Connector 的 WebSocket 发 `session.send_message`。
4. Connector 回报接收结果。客户端可以立即显示这条消息已提交。
5. Runtime 持续发 Timeline 通知。Go 保存 revision 和游标，手机通过自己的 WebSocket 接收更新。掉线以后，从刚才的游标继续补读。

下面是路由注册的写法。这里的 `g` 已经位于会话路由组，`:session` 是 URL 中的会话 ID。

```go
g.POST("/:session/runtime/messages", s.sendMessage)
g.POST("/:session/runtime/interrupt", s.interruptSession)
g.GET("/:session/runtime/queue", s.getQueue)
```

`POST` 用来提交改变状态的动作，`GET` 用来读数据。请求体里的 `clientMessageId` 应在客户端第一次发送时生成，并在重拿回执时沿用。后端用它认出你在问哪一次发送。读 [sendMessage 和派发流程](../../internal/server/queue.go)。

## 2 · 为什么要先写 MySQL，再发消息

想象你网上下单以后页面卡住。店可能已经收到订单，也可能还没有。你应当先查原来的订单号。同一个订单号在这里叫 `clientMessageId`。Go 的 `operation_receipts` 保存请求身份和内容指纹，`run_claims` 保存当前会话的发送占位。

```go
err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
    var err error
    receipt, prior, err = s.startTurnClaim(tx, row, input, false)
    return err
})
```

`ctx` 挂着本次请求的取消信号。事务允许数据库把多个修改一起提交。有两个手机同时发消息时，行锁和唯一键决定谁先获得占位。第二个手机重用相同 ID 时可以拿回第一次的结果。不同正文使用相同 ID 会得到 HTTP 409。

Go 在 RPC 超时后返回 `outcome_unknown`。再次查询时会找 Timeline 的 `source.clientMessageId`。找得到就有接收证据。找不到就继续保留不确定状态。HTTP 客户端收到 503 时，应保留刚才的 ID，刷新会话或再次查询同一笔操作。读 [takeOperation](../../internal/server/operations.go) 和 [reconcileTurnClaim](../../internal/server/queue.go)。

### 自己试一次

先找一条自己拥有并已接管的会话，连接它的 Connector。以下示例使用 PowerShell 7，`$token` 是登录响应里的 `accessToken`，`$sid` 是会话 ID。

```powershell
$base = 'http://127.0.0.1:8080/api/v2'
$headers = @{ Authorization = "Bearer $token" }
$body = @{
  content = '请用三句话解释 SQL 行锁'
  clientMessageId = [guid]::NewGuid().ToString()
  queue = 'auto'
} | ConvertTo-Json

Invoke-RestMethod -Method Post -Uri "$base/sessions/$sid/runtime/messages" `
  -Headers $headers -ContentType 'application/json' -Body $body
Invoke-RestMethod -Uri "$base/sessions/$sid/runtime/queue" -Headers $headers
```

观察 `result.delivery`。在原消息尚未处理过时提交一次，空闲会话一般返回 `sent`，运行中的会话可能返回 `queued`。保持同一个 `$body` 再查询同一笔操作，然后修改正文保留同一 ID，比较响应。

## 3 · 队列和流式页面各自记什么

队列记还在等、正在发送或已经失败的用户消息。Timeline 记客户端可以显示的会话事件和内容。队列按位置取最前面的条目。一个 worker 从 MySQL 取到条目时，要在事务里核对它仍是头部、状态仍是 queued、版本没有在自己读取后变化。

队列 `revision` 帮页面识别新旧快照。Timeline 的 `sequence` 帮页面识别漏读范围。某条输出的 `revision` 表示这条输出自己的版本。一段正在生成的回复可以有多个 revision。三个数字解决的分别是整队列更新、会话恢复和单条内容刷新。

把队列暂停后连续提交三条，编辑第二条，调整顺序并撤回一条。用 GET 观察 revision。恢复后再观察实际派发顺序。如果服务重启，MySQL 里的待发记录仍在。读 [dispatchQueue](../../internal/server/queue_worker.go) 和 [会话 WebSocket](../../internal/server/streams.go)。

## 4 · 创建工作流与三个身份

新建会话先问 Runtime 当前项目有哪些配置和模型。结果返回准备 ID 和版本。提交时需要引用这个准备 ID 和自己看到的 expectedRevision。

| 字段 | 初学者可以这样记 |
| --- | --- |
| `preparationId` | 这份工作区准备的号码 |
| `expectedRevision` | 点击创建时，你看到的准备版本 |
| `catalogRevision` | 选模型时，看到的模型目录版本 |
| `createOperationId` | 这一次创建尝试的号码 |
| `clientMessageId` | 这次创建里首条消息的号码 |
| `sessionId` | Go Server 生成并存到 MySQL 的会话号码 |
| `externalSessionId` | Runtime 原生会话的号码 |

准备结果通过后，Go 请求 Connector 做保留，再建立平台会话和附件，并执行 `session.creation.begin`。202 的意思是服务已经受理当前步骤。GET creation 可以轮询阶段。一个较旧的客户端表单提交过期 revision 会得到 409，应该刷新准备内容再决定。若重复提交同一个创建操作和原请求，回执继续指向同一条会话。读 [beginCreation](../../internal/server/workflows.go)。

## 5 · 附件、摘要和票据

文件通过 multipart 上传。它能在一个 HTTP 请求里装正文和多个文件。附件服务边读边写，每一段同时进入文件和 SHA-256 计算。

```go
count, err := io.Copy(
    io.MultiWriter(out, hash),
    io.MultiReader(bytes.NewReader(header[:n]), reader),
)
```

这里先读少量字节判断媒体类型，再把它们和剩余内容接回同一条流。SHA-256 是内容指纹。下载端收到同样字节时应算出同样摘要。改变一个字节会改变摘要。浏览器给出的文件名用来显示，服务生成自己的文件 ID。数据库用同一个会话 ID 和文件 ID 校验归属。服务用 `os.Root` 限制存储访问范围。

设备文件预览需要 URL 时，后端先发一次性票据。页面兑换后只能读票据绑定的那一个设备文件，过期需要重新申请。可以把 `POST /connectors/fs/preview-session` 同时执行两次，观察一次成功和一次票据已用。读 [copyBlob](../../internal/server/attachments.go) 与 [exchangeFileGrant](../../internal/server/files.go)。

## 6 · Shell、终端和普通消息的区别

Shell 执行的输入是你指定的一条命令。同步接口等待结果，后台任务先返回 `taskId`。以后用 wait 地址拿完成状态。命令由拥有该设备的 Connector 执行。

终端像一根始终连着的键盘和屏幕线。你按几个键，浏览器就通过 WebSocket 发 `input` 帧。调窗口大小时发 `resize`。设备通过 relay 返回 `output` 和 `exit`。初次打开时先问 snapshot，从已经有的输出序号往后读。Base64 是让二进制能安全放进 JSON 的编码方式，解码会拿回同样的字节。读 [shell.go](../../internal/server/shell.go) 和 [terminal.go](../../internal/server/terminal.go)。

## 7 · MySQL 和 Redis 分别负责什么

MySQL 像账本，消息、文件记录、计划和账号长期保留。Redis 像大厅的告示板，记录现在是哪一个 Go 副本接着某个设备，并传递短期消息和票据。Go 进程 A 接到设备 WebSocket，进程 B 收到手机的 HTTP 请求时，B 先向 Redis 查租约，再把请求寄给 A。A 应答后，B 核对租约还是原来那个。

续约的逻辑像下面这段 Lua。查询和延长有效期都在 Redis 里一次执行。

```lua
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
return 0
```

`KEYS[1]` 是 Connector 的在线键，`ARGV[1]` 是本次连接生成的所有者 token，`ARGV[2]` 是延长的毫秒数。副本停掉后来不及续约，短期键会自动过期。新副本接到连接时得到新的 token。原副本即使又醒来，续约比较也会失败。读 [Redis 协调代码](../../internal/devicechannel/redis.go)。

## 8 · 为什么计划审阅要核对内容

你看的是计划 A。点批准之前，另一个设备可能已经改成计划 B。Go 会比对审阅 ID、文档 ID、revision、内容哈希与控制 epoch。只有它们都对应当前开放的审阅，动作才会转发给 Runtime。

Goal 是持续跟进的目标，具有暂停、继续等生命周期。带 `expectedRevision` 可以防止老页面覆盖新目标。Plan 和 Goal 都用 `operationId` 存操作回执，查询旧回执会向 Runtime 查这一笔操作的结果。读 [executeProjection](../../internal/server/planning.go)。

## 9 · 模型渠道、密钥和回调

模型 profile 记录服务地址、协议和模型列表。API key 是服务密钥，Go 将它加密写入数据库，前端只会收到掩码提示。 `If-Match` 类似提交表单时带着你读到的版本。版本已经改过，服务器会要求重新加载。

模型渠道表同时有 `desired` 和 `actual`。前者表示用户想切到哪里，后者表示实际确认的是哪个。连接在线时，后台任务检查 Runtime 能力、保存旧配置，然后尝试带 `switchRevision` 启动并核对。若结果不确定，后端先问当前运行的配置。旧请求的修订号低于新请求，Connector 可以据此拒绝旧动作。

OAuth 回调可以理解成浏览器拿一张临时授权码回到 Go。Go 同时检查 state、这个浏览器的 cookie 和颁发来源，然后用保存在服务端的 PKCE verifier 换令牌。这个回调地址依赖正确的公开 origin。即使反向代理把请求转发到内部端口，浏览器也应该返回原来的公开域名。读 [tokensCallback](../../internal/server/tokens.go) 和 [origin](../../internal/server/server.go)。

## 10 · 管理接口和公开分享

HTTP 401 代表缺少有效登录，403 代表具备身份但不允许执行，404 用于找不到资源或该资源不在当前账号可查看范围内，409 表示当前状态与请求冲突，422 表示请求字段有问题，503 表示目前无法确认结果或服务依赖不就绪。

管理员接口在登录检查之后再看角色。创建公开链接时，后端复制选中的 Timeline 内容，并记录快照里能下载哪些文件。分享链接交给知道链接的人阅读。修改当前会话时，已经分享的版本仍然可以看到原来的内容。

练习时用两个本地账号。用管理员读统计、发布一条公告，随后用普通账号请求同一个管理地址。最后对自己的一条助手消息创建分享，再改动会话内容，比较公开快照和当前会话。读 [admin.go](../../internal/server/admin.go) 和 [shares.go](../../internal/server/shares.go)。

## 推荐读代码的顺序

1. 从 [routes](../../internal/server/server.go) 找到入口，再看 [sendMessage](../../internal/server/queue.go) 的输入和权限判断。
2. 看 [takeOperation](../../internal/server/operations.go)，理解为什么查一次再写会有并发问题，唯一键又怎样避免同时成功。
3. 看 [dispatchQueue](../../internal/server/queue_worker.go)，试着画出 queued、sending、failed 三个状态的箭头。
4. 读 [snapshot 与 WebSocket](../../internal/server/streams.go)，把发送回执、Timeline 版本和 WebSocket 票据区分清楚。
5. 最后读 [集成测试](../../internal/server/workflows_integration_test.go)，学会从真实 HTTP 请求检查行为。先跑 `go test ./internal/server -run TestMySQLQueueAndUnknownDelivery -v`，再改一条测试输入并解释结果。
