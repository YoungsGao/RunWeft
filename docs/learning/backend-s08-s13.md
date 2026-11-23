# 零基础后端学习手册 · S08–S13

上一章里，手机能登录，电脑上的 Connector 能接上服务器。这一章继续看三件事。电脑上有哪些 Runtime，会话记录怎样保存，以及手机怎样确认一条等待中的操作。建议从 [S01–S07 学习手册](backend-s01-s07.md) 实验里的登录步骤接着做。本轮所有方法与字段见[技术文档](../backend/s08-s13.md)。

## 1. S08 · 一台电脑上能开多个 Runtime

**Connector** 是守在工作站上的程序。**Runtime** 是用来执行会话的具体实例。同一台电脑可以用同一种 Runtime 开两份配置，像同一个程序打开两个不同的工作环境。

| 名词 | 例子 | 有什么用 |
| --- | --- | --- |
| `connectorId` | `conn_...` | 找哪台设备 |
| `runtimeType` | `codex` | 使用哪种 provider |
| `runtimeId` | `rti_...` | 该设备上的哪一份具体实例 |
| `active` | `true` | 用户希望这个实例运行 |
| `status` | `starting` / `running` | Connector 此刻报告的状态 |

在 [runtimes.go](../../internal/server/runtimes.go) 找 `runtimeInventory`。浏览器发 POST 时，服务器先用账号确认这台设备归你，再在那条 WebSocket 上发 `runtime.discover`。Connector 回来一组类型和配置表单。服务器记下这些事实，下一次 GET 可以直接列出来。

启动实例的代码在 [runtime_lifecycle.go](../../internal/server/runtime_lifecycle.go)。把 `runtimeConfigParams` 生成的对象拆开看。

```go
params := runtimeParams(row) // runtime 和 runtimeId 来自保存的绑定
params["name"], params["config"], params["configRevision"] = row.Name, config, row.ConfigRevision
```

`configRevision` 随配置修改增加，让设备知道这份配置是哪一版。写入时服务器调用 `runtime.validateConfig`，用真正执行的 provider 判断配置能否用。配置里能有 API key，所以保存前加密，返回给浏览器前过滤敏感字段。你在 JSON 里看到 `secretFields` 的 `set:true`，意思是服务器知道该字段已填。

**练习**。把上一章登记出来的设备 ID 放进 `$id`，调用 `GET "$api/connectors/$id/runtimes"`。设备已登记、还没配置实例时可以得到空数组。运行真实 Connector 后，可 POST `/connectors/{id}/runtime-types/discover`。如果现在离线，409 表示发现操作当前做不了。它不是登录状态丢失。

## 2. S09 · 为什么会话会出现在项目下面

项目对应某台设备上的工作目录，比如 `/lab/demo`。运行同一个目录的两个任务，会形成两个会话。服务器收到 Connector 的 `session.meta.upsert` 时，会按设备和目录找项目。真实目录属于执行端，Go Server 只记录路径字符串。

从 [session_ingest.go](../../internal/server/session_ingest.go) 找 `resolveSession`，顺着这个问题读代码。为什么没有直接按 `externalSessionId` 搜全库？不同的设备或实例可能交来一样的原生 ID。搜索时加上设备 ID、Runtime 类型和实例 ID，同名会话也不会串在一起。

列表里有三种不同的状态。

- **置顶**改变排序位置。
- **归档**把会话移到归档列表。恢复就是取消归档，原来的历史还在。
- **已读**记录你看到的最后一个已结束回合。新回合结束时，可以再次显示未读。

[sessions.go](../../internal/server/sessions.go) 的批量接口直接接收数组。这段请求只会处理当前账号的会话。

```powershell
$sessions = Invoke-RestMethod "$api/sessions?limit=1" -Headers $userHeaders
$sessions.sessions
if ($sessions.hasMore) {
    $cursor = [uri]::EscapeDataString($sessions.nextCursor)
    Invoke-RestMethod "$api/sessions?limit=1&cursor=$cursor" -Headers $userHeaders
}
```

`cursor` 是上一页最后一行对应的位置标记。数据库记的是排序字段组合，客户端拿到就原样送回。数据库会从这个位置继续找下一页。

**练习**。假设列表里已经有一个会话，用 `POST /sessions/archive` 发送 `["你的会话ID"]`。比较 `GET /sessions?archived=true` 和普通列表。再对同一个 ID 调 `POST /sessions/unarchive`。

## 3. S10 · 三个长得像的数字

**Timeline** 是会话的历史，包括消息、工具执行、产物等。代码在 [timeline.go](../../internal/server/timeline.go)。

| 字段 | 可以先这么理解 | 例子 |
| --- | --- | --- |
| `orderSeq` | 在历史中排第几 | 第二条消息排在第一条之后 |
| `revision` | 这条消息改到哪版 | 同一条回答从生成中变成完成 |
| `updatedSeq` | 整个会话里第几次变化 | 第二条已创建后，第一条文字又更新 |

会话的游标看的是全局顺序 `updatedSeq`，所以改完第一条消息也会产生新游标。聊天页面显示时按 `orderSeq` 排，第一条依然在第一位。

### 为什么断网重发不会多一条

假设服务器已经把回答存入 MySQL，但网络在回执途中断了。Connector 会再次发同一个 ID 和内容指纹。服务器在事务里发现已经处理过的指纹，就沿用原来的序号和版本。

从 `writeTimeline` 找这段判断。这里的 `continue` 表示跳过当前条目，继续处理同批后面的条目。

```go
contentFingerprint := digest(next.ContentHash)
moved := exists && !previous.Deleted && previous.OrderSeq != order
identical := exists && previous.Fingerprint == contentFingerprint
if exists && !previous.Deleted && identical && !moved {
    continue
}
```

同一会话的写入先锁住会话行，再用事务一起保存条目和新游标。这样多个请求同时来，也能先后拿到不同的游标。读取时用同一个数据库快照取得资料，客户端不会读到“有新游标、没看到对应消息”的组合。

### 一个简化的摄取 API 练习

沿用上一章注册设备后取得的 `$ingress` 和 `$userHeaders`。以下练习会在开发库导入一个学习会话。

```powershell
$sid = 'study-' + [guid]::NewGuid().ToString('N')
$meta = @{
  sessionId = $sid
  runtime = 'codex'
  runtimeId = 'codex'
  externalSessionId = "native-$sid"
  cwd = '/lab/study'
  title = 'Timeline 学习'
}
$item = @{
  id = 'first-message'
  sessionId = $sid
  type = 'message'
  status = 'done'
  role = 'assistant'
  content = @{ text = '这是一条历史消息' }
  source = @{ runtime = 'codex'; sessionId = "native-$sid"; itemId = 'first-message' }
  orderSeq = 1
  revision = 1
  contentHash = 'study-first-content'
}
$batch = @{ notifications = @(
  @{ method = 'session.meta.upsert'; params = $meta }
  @{ method = 'timeline.itemUpsert'; params = @{ sessionId = $sid; item = $item } }
)} | ConvertTo-Json -Depth 8
Invoke-RestMethod "$api/connector/ingest" -Method Post -Headers $ingress -ContentType 'application/json' -Body $batch
$view = Invoke-RestMethod "$api/sessions/$sid/snapshot" -Headers $userHeaders
$view.timeline.items
$view.eventCursor
```

**练习**。重复提交同一批，再查 snapshot。应该仍只有一条消息和同一个游标。接着只保留第二条通知，把它的 `contentHash` 和文本改掉，把 `revision` 改成 2。看看记录 ID、显示顺序和游标各自发生了什么。

## 4. S11 · WebSocket 有空窗，游标负责补齐

长连接像一条持续打开的消息通道。有一段时间网络断了，服务器的 MySQL 仍然可以写入。客户端回来时，只须说“我最后应用到了哪儿”。

```mermaid
sequenceDiagram
    participant C as 客户端
    participant S as Go Server
    C->>S: GET 会话 snapshot
    S-->>C: 历史与 eventCursor
    C->>S: POST ws-ticket
    S-->>C: 一次性 ticket
    C->>S: 连接会话 WebSocket
    S-->>C: session.subscribed
    C->>S: GET events?after=上次已应用的游标
    S-->>C: 补齐的事件或重新读快照提示
```

这里有两种“票”。 `ticket` 像打开某个房间门的一次性门票，只能用在指定会话或仪表盘。 `seq:123` 是读到第 123 格的书签，可以保存下来，在换网络后继续使用。从 [streams.go](../../internal/server/streams.go) 找 `wsTicket`、`consumeTicket` 和 `recoverSession`。

如果完整同步移除了旧记录，只重放最新条目不能告诉客户端该删哪条，服务器会返回 `snapshotRequired:true`。客户端看到它，就重新读一次 snapshot，并用新的内容和游标继续。

**练习**。先保存上一节的 `$view.eventCursor`，更新消息，再调用下面的接口。看看 `events` 里有没有 `timeline.item_updated`，每条事件的 `payload` 又是什么。

```powershell
$after = [uri]::EscapeDataString($view.eventCursor)
Invoke-RestMethod "$api/sessions/$sid/events?after=$after" -Headers $userHeaders
```

## 5. S12 · 历史还在，当前按钮也可能用不了

一条消息写进历史后，关掉电脑仍然可以读。能不能按“批准”、有没有可以选择的模型和当前有无执行任务，都需要问在线 Runtime。服务器把这些当前事实放在 `liveCache`，每条记录属于一个具体的 WebSocket 连接。

看 [runtime_live.go](../../internal/server/runtime_live.go) 的 `fetchState` 和 `effectiveCapabilities`。

- `supported` 表示 Runtime 会不会这项功能。
- `available` 表示当前这条会话能不能使用它。断线、归档或来源丢失会影响可用性。
- `allowed` 表示当前会话策略是否允许执行。例如审批需要先开启接管。

因此某个功能即使代码里写着“支持”，当前会话也可能没有可以用的按钮。会话重连后要向新连接读取状态、能力和 notice。模型与权限目录可以通过各自的 GET 请求读取。选择项通过 `PATCH /sessions/{session}/runtime/selections` 传给同一 Runtime。

**练习**。用上一节模拟的离线设备调用 `/runtime/state` 和 `/runtime/capabilities`。状态接口会告诉你当前状态不可读取的原因。能力接口会对从离线 Runtime 做实时读取返回 409。历史快照仍可读取。

## 6. S13 · 两部手机同时点审批，谁赢

**notice** 是 Runtime 发出的当前提醒。一个需要回答的 notice 会给出可选动作。如果它只给“批准”和“拒绝”，客户端就应把对应的 `actionId` 原样传回。表单类 notice 还需要 `input`。

在 [interactions.go](../../internal/server/interactions.go) 顺着 `respondNotice` 读。服务器先检查用户和接管，再问 Runtime 这个 notice 还开着吗，动作能不能用，以及是否到期。确认可转发后才尝试写一条应答记录。

```go
receipt := interactionReceipt{row.ID, id, revision, "pending", clock()}
// 事务内重新检查会话，并尝试写入这条记录。
```

数据库把会话 ID、notice ID 和该 notice 的 revision 作为联合主键。两个请求同时跑时，只有一份相同主键的记录能插入。插入成功的请求才发 `interaction.respond`。如果设备已经执行、网络却断在返回途中，保留这条记录能阻止重试悄悄重复执行。

**练习**。打开 [session_integration_test.go](../../internal/server/session_integration_test.go)，找 `TestMySQLRuntimeManagementAndApproval`。它模拟一个 Runtime，先返回过期的 notice，再让两个请求同时提交，最后检查设备收到了几次应答。准备好开发 MySQL 后，运行下面的命令。

```powershell
go test -v ./internal/server -run TestMySQLRuntimeManagementAndApproval
```

## 自测

1. 为什么 `runtimeType` 和 `runtimeId` 要同时保存？同一种 provider 可以有多个实例。只有实例 ID 能确定应该把 RPC 发给哪一个配置。
2. 如果看得见昨天的消息，为什么今天可以读不到审批？消息是 MySQL 里的历史。审批的当前状态由在线 Runtime 确认。
3. 重试同一条 Timeline 写入时应该复用什么？复用表示同一个来源条目的 ID 和内容指纹。服务器会判断是否已经保存。
4. 客户端丢了几个 seq，一定要重新读完整快照吗？先用最后应用的游标补读。只有响应明确提示 `snapshotRequired` 才需要换快照。
5. 双端同时批准会在什么地方发生竞争？在 MySQL 插入具有同一个会话、notice 和版本的应答记录时。
