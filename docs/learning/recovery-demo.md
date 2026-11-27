# 从零读懂 Agent 的丢回执与断线补读

假设你用网页让电脑上的 Codex 写一份 `report.md`。网页负责下单，Go Server 负责验身份、派任务和保存会话，Connector 把任务交给 Codex。Codex 动手写文件，再通过 Connector 把进度报回来。 [真实任务回放](../demo/codex-replay.gif)

## 1. 先记住两个号码

| 名字 | 像什么 | 解决的问题 | 谁持有 |
| --- | --- | --- | --- |
| `clientMessageId` | 订单号 | 这一次发送的消息到底到了没有 | 客户端提交，Go Server 存回执，Connector 上报原 ID |
| `eventCursor` | 书签 | 我读到哪里，断线后从哪里继续 | Server 为事件提供游标，客户端记下已应用的位置 |

你点一次「发送」时，客户端通过 **HTTP** 提交一次请求，等 Server 回一个结果。你看任务进度时，**WebSocket** 像一通持续接通的电话，Server 可以主动推送新消息。**Timeline** 是数据库里保存的会话条目，里面可以有用户消息、助手消息和工具输出。**RPC** 是 Server 通过 Connector 请求设备调用某个指定的方法，例如 `session.send_message`。

## 2. 已经派出任务，可是回执丢了

你打电话点餐，店员可能已经通知厨房做饭。这时电话断了，你还不知道下单结果。你再打过去报原订单号，店员可以查这一单。另报一个新订单号，厨房可能收到第二份订单。

项目里把这套逻辑写在 `sendMessage`。下面是本项目真实源码节选，`old` 是从 MySQL 读出的操作回执，`input.ClientID` 就是 HTTP 请求体里的 `clientMessageId`。 [queue.go 的 sendMessage](../../internal/server/queue.go#L202)

```go
if !sameTurn(c, old, input) {
    return
}
if old.Status != "complete" && s.sentInTimeline(db, row.ID, input.ClientID) {
    body := sentTurn(input.ClientID)
    if err := saveOperation(db, &old, 200, body); err != nil {
        s.databaseError(c, err)
        return
    }
    c.JSON(200, body)
} else {
    s.sendOperationReply(c, old)
}
return
```

按代码顺序读。

1. `sameTurn` 检查这一次的内容和附件是否与原请求一致。同 ID 换内容会产生 `409 operation_conflict`。这里的指纹是由内容和附件算出的摘要，用于识别同一请求。
2. 如果回执还没完成，就看看 Timeline 有没有设备上报过同 ID 的消息。找到证据后，`saveOperation` 把 `200` 和 `delivery: sent` 保存下来。写回执出错会返回数据库错误。
3. 交给 `sendOperationReply` 有两种结果。已完成的回执原样返回。回执尚未确认时返回 `409 outcome_unknown`。最后的 `return` 结束这次处理，因此同 ID 分支不会继续派发。

第一次 RPC 响应超时会得到 `503 outcome_unknown`，意思是「Server 目前说不准消息有没有到」。客户端看到 `queryBeforeRetry: true`，可以先读 Runtime 状态和 Timeline。设备找到的同 ID 条目说明消息已到达，任务跑到哪一步继续看输出和结束事件。

Go 的 `err` 用来报告调用失败，`return` 会立刻结束当前函数。`c.JSON(200, body)` 则把 Go 数据转成 JSON 并返回 HTTP `200`。这正是后端接口把内部状态翻译成用户可读结果的位置。

实验怎样知道任务有没有被派两次？下面是本项目测试 Connector 的节选。辅助函数约定回调返回 `nil` 时就不发送 RPC 响应。`starts.Add(1)` 已经发生，Server 最后还是得等到超时。`starts` 是原子计数器，让 Connector 的 Go 协程和读结果的测试协程安全地共用这一个数。 [故障注入代码](../../internal/server/recovery_demo_test.go#L31)

```go
case "session.send_message":
    starts.Add(1)
    return nil // The Connector accepted the request. Suppress its response.
```

## 3. 你看了一半，网络断了

你读到第 8 页就合上书。再打开时，你用书签找到第 8 页，从后面接着读。客户端同样会保留最后成功应用的游标，例如 `seq:8`，重连后调用 `GET /api/v2/sessions/{id}/events?after=seq:8`。

下面是本项目的真实查询节选。`db` 的事务负责让会话序列和读取的数据处于同一个读取视图。首先检查游标能不能继续使用，再取这段会话的变化。 [streams.go 的 recoverSession](../../internal/server/streams.go#L329)

```go
result.NextCursor = cursorText(row.Sequence)
if after > row.Sequence || after < row.ResetSeq {
    result.SnapshotRequired = true
    return nil
}
items, more, err := timelinePage(tx, id, "changes", after, 0, recoveryLimit)
if err != nil {
    return err
}
if more {
    result.SnapshotRequired = true
    return nil
}
```

- `after` 是客户端记下的位置。`row.Sequence` 是当前会话的最新位置。`row.ResetSeq` 是这次 Timeline 还可从哪个位置补起。如果书签超出了可补读范围，Server 会用 `snapshotRequired` 告诉客户端读取一次会话快照。
- `timelinePage` 以 `updated_seq > after` 查找变化。`items` 是条目，`more` 表示还有超过当前补读限制的数据，`err` 是数据库错误。成功时接口把条目装进 `events`，同时给出 `nextCursor`。
- 条目 ID 对应哪一条消息，`revision` 对应它的版本，游标表示整段会话读到哪。这个实验中，`report` 第 1 版只有「正在读 README」。重连后第 2 版更新同一个条目，同时新增一条「报告已核对」。

Go 声明 `items, more, err := ...` 时，一个函数可以返回三个值。这里 `return nil` 表示事务回调成功结束，客户端接下来根据响应字段决定要不要请求快照。

## 4. 亲手跑一遍并读结果

启动 Docker Desktop，在仓库根目录用 PowerShell 运行。

```powershell
$report = Join-Path $env:TEMP ('aa-recovery-' + [guid]::NewGuid().ToString('N') + '.json')
python scripts/lab/recovery_demo.py --runs 1 --output $report
$result = Get-Content -LiteralPath $report -Raw | ConvertFrom-Json
$result.lost_reply.samples | Format-List
$result.reconnect.samples | Format-List
```

1. 看 `lost_reply`。`first_http_status` 为 `503`，说明第一次结果未知。`before_evidence_http_status` 为 `409`，说明这时还在等待证据。`after_evidence_http_status` 为 `200`，说明找到原操作。到最后 `execution_starts` 仍为 `1`，`duplicate_starts` 为 `0`。
2. 看 `reconnect`。`recovered_timeline_events` 为 `2`。`matches_continuous_client` 为 `true`，说明补读后的状态和一直在线的客户端相同。`live_stream_resumed` 为 `true`，说明下一条新输出也能收到。
3. 最后看时间。两个 `..._us` 字段的单位是微秒，`1,000` 微秒是 `1` 毫秒。`disconnected_to_restored_us` 从关闭连接开始，`reconnect_to_restored_us` 从发起重连开始。两者都在客户端完成合并时结束。

## 5. 一个可以独立完成的练习

在测试里把断线补读请求的旧书签换成刚重连时收到的书签，观察会少什么。这只需要改测试文件。 [recovery_demo_test.go 的 demoReconnect](../../internal/server/recovery_demo_test.go#L108)

1. 找到 `resumed := subscribe()` 和后面的 `GET .../events?after=...`。给 `subscribe` 增加第二个返回值，用它返回 `session.subscribed` 的顶层 `cursor`。从 `continuous, interrupted := subscribe(), subscribe()` 处分成两次调用，用 `_` 丢弃这两次新返回值。
2. 让 `resumed, latestCursor := subscribe()` 接住新游标，临时把 GET 里的 `url.QueryEscape(cursor)` 改成 `url.QueryEscape(latestCursor)`。
3. 重跑 `python scripts/lab/recovery_demo.py --runs 1`。预期补读场景失败，显示补到 `0` 条 Timeline 变化。两条变化发生在重连前，Server 给新连接的游标已经越过它们，客户端却还停在 `report` 第 1 版。
4. 把查询恢复成 `url.QueryEscape(cursor)` 并再跑一次，确认两个场景都通过。如果只想体验失败后恢复，恢复 GET 查询时也把 `subscribe` 的签名和调用还原。

## 6. 面试时怎么展示

先播 [真实 Codex 回放](../demo/codex-replay.gif)，让面试官看到网页上的任务如何在设备上落成文件。再跑一次实验，指着 `execution_starts = 1` 和 `recovered_timeline_events = 2` 说清楚你验证了什么。最后打开 `sendMessage`，指出哪条分支会直接返回旧回执，打开 `recoverSession`，指出哪条分支会要求客户端读快照。

如果被问到「超时后为什么先查」，可以这样回答。**超时只说明答复没收到，执行端可能已经开始。我让客户端用同一个消息 ID 查证。回执和 Timeline 都没有证据时，接口继续显示结果未知。** 之后可以展开讲数据库事务、会话权限、两段耗时的起止点。 [完整技术文档](../backend/recovery-demo.md)
