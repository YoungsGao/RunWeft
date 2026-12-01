# 第三课 · 消息可靠性与断线恢复

你让工作电脑“读 README，写一份报告”。手机转了一会儿圈，什么也没出现。此时最有用的问题是：**到底是哪一段消息没回来？**

| 你能看到的现象 | 本课的两个实验 | 最后要证明什么 |
| --- | --- | --- |
| 点了发送，没拿到送达确认 | A：电脑接到指令，给 Go 的回包在途中丢了 | 手机提交三次相同请求，设备只收到一次发送指令 |
| 看见了半句回复，手机断网了 | B：设备继续上报，手机错过了更新 | 重连页面追上全程在线页面，还能收到下一条新消息 |

先读 A，再读 B。A 里一直盯住**一笔发送的编号**；B 里一直盯住**页面最后读到的位置**。两段都是仓库现有测试。测试代码里的 `app.json` 扮演手机，`app.ingest` 扮演设备上报进展；Go 服务和数据库的处理走项目实现。下文代码块为源码节选，省略处有注释，手算数字和客户端示意另作标明。

## A1. 手机第一次发送，Go 怎样认出这笔操作？

测试里，`sessionID` 是 `"demo-lost-reply"`，`messageID` 是 `"demo-report-request"`。报告正文可以很长，编号只用来认出这一次点击。第一次发送和后面的重提使用同一个 `message`。

```go
message := map[string]any{"content": "Create the sample project report.", "clientMessageId": messageID}
// ……中间代码省略
first := app.json("POST", path, owner, message)
```

[测试怎样提交原请求](../../internal/server/recovery_demo_test.go#L50)


`map[string]any` 表示键是字符串、值可以有不同类型的字典。`path` 指向这段会话的发送接口，`owner` 是登录用户的凭据，`first` 接住第一次 HTTP 响应。手机对 Go 发 HTTP；稍后 Go 对设备发 RPC。这是两个独立的来回。

**跟一下字段名。** 手机上写 `clientMessageId`，Go 为什么突然开始读 `input.ClientID`？两者在请求结构体中有明确定义。

```go
type turnInput struct {
    Content     string          `json:"content"`
    Attachments []attachmentRef `json:"attachments"`
    ClientID    string          `json:"clientMessageId"`
    Queue       string          `json:"queue"`
}
```

[请求字段与 Go 变量](../../internal/server/queue.go#L22)


`ClientID` 后面反引号中的 `json:"clientMessageId"` 指定了 JSON 字段名。接口用 `jsonBody(c, &input)` 把请求体读入 `input`。所以接下来每次看见 `input.ClientID`，都可以在心里换成 `"demo-report-request"`。

```go
if input.ClientID == "" {
    input.ClientID = randomToken("msg_", 16)
}
var old operationReceipt
err := db.Where("scope_key = ? AND operation_id = ?", digest("turn:"+row.ID), input.ClientID).Take(&old).Error
```

[发送入口先查旧回执](../../internal/server/queue.go#L221)


1. 前三行只在客户端没给编号时生成一个。测试已经给了编号，所以它原样保留。若手机想在丢包后查回原操作，第一次发送前就应保存自己生成的编号。
2. `var old operationReceipt` 准备一个容器装旧回执。回执记录“一笔发送目前怎样答复手机”。
3. `Where` 限定两个条件。第一个问“哪段会话里的发送”，`digest("turn:"+row.ID)` 对这段作用域文字计算摘要；第二个问“这次发送的编号是什么”。两个问号分别由后面的两个值填入。
4. `Take(&old)` 尝试取一条记录。`&old` 让查询把结果填入这个变量。末尾的 `.Error` 取查询错误。在这个查询里，`err == nil` 表示**查到了旧记录**。第一次提交时表里没有记录，会得到 `gorm.ErrRecordNotFound`。代码专门允许这种情况继续；其他数据库错误会直接返回。

假设设备在线、会话空闲、允许发送：第一次请求继续到 `dispatchTurnHTTP`。如果早已查到回执，就走 A4 的查证分支。先把第一次发送走完。[新请求如何走到直接派发](../../internal/server/queue.go#L242)

## A2. 设备还没收到命令，Go 先在数据库写了什么？

先看外层。此刻 `row` 是这段会话，`peer` 是设备连接，`params` 是准备发给设备的参数。

```go
var receipt operationReceipt
var prior bool
err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
    var err error
    receipt, prior, err = s.startTurnClaim(tx, row, input, false)
    return err
})
if err != nil {
    s.operationError(c, err, "session")
    return
}
if prior {
    sendOperationReply(c, receipt)
    return
}
result, rpcErr := s.sessionRPC(ctx, row, peer, "session.send_message", params)
```

[从数据库事务到设备调用](../../internal/server/queue.go#L346)


按括号和缩进读。`Transaction(func(tx *gorm.DB) error { ... })` 让 GORM 在事务里执行花括号中的函数。`tx` 代表本次事务，里面的 `return err` 把结果交给事务管理器。返回错误会回滚，成功提交后外层 `err` 才会为空。外层的两个 `return` 则退出整个 HTTP 处理函数。因此，**只有事务成功且 `prior == false`，才能走到 `sessionRPC` 这一行**。`false` 作为 `startTurnClaim` 的最后一个参数，表示这次从直接发送入口过来。

为什么要把 `startTurnClaim` 放进事务？打开这个函数看两次写入。

```go
actual, err := lockSession(tx, row)
if err != nil {
    return operationReceipt{}, false, err
}
// ……中间代码省略
receipt, prior, err := takeOperation(tx, "turn:"+row.ID, input.ClientID, turnFingerprint(input))
if err != nil || prior {
    return receipt, prior, err
}
// ……中间代码省略
now := clock()
claim := runClaim{SessionID: row.ID, ClientID: input.ClientID, Status: "pending", StartedAt: now, StartSeq: actual.Sequence, UpdatedAt: now}
if err := tx.Create(&claim).Error; duplicate(err) {
    return receipt, false, problem(409, "session_busy", "a turn is still running or its outcome is unknown")
} else {
    return receipt, false, err
}
```

[事务如何登记操作与占用](../../internal/server/queue.go#L302)


- `lockSession` 锁住这段会话的数据库行。源码用 `clause.Locking{Strength: "UPDATE"}`，让并发修改这条会话的事务依次作判断。省略处还检查会话是否可操作、Runtime 是否正在切换，以及是否已有排队消息优先。[锁住会话的代码](../../internal/server/queue.go#L133)
- `takeOperation(...)` 登记“这段会话里的这一个消息编号”。下段代码会展示它写入的字段。`prior` 为真说明已有人登记过这笔操作。
- `tx.Create(&claim)` 再登记“这段会话现在由哪笔发送占用”。`run_claims` 以 `session_id` 为主键，即便两个手机用了**不同**消息编号，同一会话的两条占用也不能同时插入。`duplicate(err)` 识别重复键，这条路径返回 `409 session_busy`。这时事务回滚，本次事务刚插入的操作回执也会撤回。

```go
receipt := operationReceipt{ScopeKey: digest(scope), OperationID: id, Fingerprint: digest(string(raw)), Status: "pending", CreatedAt: clock()}
err = tx.Create(&receipt).Error
if !duplicate(err) {
    return receipt, false, err
}
// ……中间代码省略
if prior.Fingerprint != receipt.Fingerprint {
    return prior, true, problem(409, "operation_conflict", "operationId is already bound to a different request")
}
return prior, true, nil
```

[相同编号怎样得到旧记录](../../internal/server/operations.go#L54)


`receipt` 初始状态为 `pending`，表示“已登记，还没有确定答复”。`tx.Create` 尝试插入 `operation_receipts`。这张表的主键是 `(scope_key, operation_id)`。成功时 `err` 为 `nil`，`return receipt, false, err` 表示“新建成功”；遇到其他非重复错误也会从这一行返回，只是 `err` 有值。碰到重复键时，函数会先读回 `prior`，再比较指纹。指纹相同才返回 `prior, true, nil`。

**两张表有意回答不同的问题。** `operation_receipts` 用“会话＋消息编号”拦同一笔发送的并发重提；`run_claims` 用“会话”协调不同发送。把二者写在同一事务里，就不会在占用失败时留下本次半套登记。[两张表的主键](../../internal/server/schema/003_workflows.sql#L26)

## A3. 第一次为什么是 503？设备究竟收到没有？

测试在设备端故意做了两件事。先看计数，再看回包。

```go
case "session.send_message":
    starts.Add(1)
    return nil // The Connector accepted the request. Suppress its response.
```

[模拟设备收到一次发送](../../internal/server/recovery_demo_test.go#L42)

```go
result := handle(req)
// ……中间代码省略
if result == nil {
    continue
}
if err := ws.WriteJSON(map[string]any{"id": req.ID, "type": "response", "ok": true, "result": result}); err != nil {
    return
}
```

[测试连接什么时候真正回包](../../internal/server/workflows_integration_test.go#L42)


第一段的 `starts.Add(1)` 只在收到 `session.send_message` 时执行，用来数设备收到了几次发送指令。`return nil` 返回给第二段的 `handle(req)` 调用者。调用者发现 `result == nil` 后执行 `continue`，直接等下一个请求，跳过 `ws.WriteJSON(...)`。**因此我们从测试设备一侧知道这次指令确实到了，而 Go 没有收到对应的回包。** 这个计数器没有测量真实文件写了几次。

```go
result, rpcErr := s.sessionRPC(ctx, row, peer, "session.send_message", params)
if rpcErr == nil && result["ok"] != false {
    result["delivery"], result["clientMessageId"] = "sent", input.ClientID
}
status, body := runResult(result, rpcErr)
s.finishTurn(ctx, row, input.ClientID, receipt, status, body, rpcErr)
c.JSON(status, body)
```

[直接发送函数如何收尾](../../internal/server/queue.go#L361)


这里的 `runResult` 在另一个函数里挑选 HTTP 答复。其中，发送后超时走到下面这个分支：

```go
case rpcErr != nil:
    return 503, gin.H{"detail": gin.H{"code": "outcome_unknown", "message": "Check the Runtime and Timeline before retrying.", "queryBeforeRetry": true}}
```

[调用错误怎样映射成未知结果](../../internal/server/queue.go#L375)


1. `sessionRPC` 原本等待设备答复，这次等到超时，`rpcErr` 有值。所以追加 `delivery = "sent"` 的条件不成立。
2. `runResult` 对这种调用错误给出 `503` 和 `outcome_unknown`。`queryBeforeRetry: true` 提醒客户端先查证。`gin.H` 是构造 JSON 对象的字典。
3. `finishTurn` 处理数据库记录，然后 `c.JSON(status, body)` 才把 HTTP 答复发给手机。进入 `finishTurn` 再看一次，这步决定下次还能不能查。

```go
if code != 503 {
    if err := saveOperation(tx, &receipt, code, body); err != nil {
        return err
    }
}
claim := tx.Model(&runClaim{}).Where("session_id = ? AND client_id = ?", row.ID, clientID)
if code != 200 && code != 503 {
    return claim.Delete(&runClaim{}).Error
}
status := "accepted"
if rpcErr != nil {
    status = "unknown"
}
// ……中间代码省略
if err := claim.UpdateColumns(map[string]any{"status": status, "turn_id": turnID, "updated_at": clock()}).Error; err != nil {
    return err
}
```

[超时时回执与占用各变成什么](../../internal/server/queue.go#L438)


把 `code = 503` 代入：`code != 503` 为假，所以跳过 `saveOperation`，操作回执仍是 `pending`。再代入 `code != 200 && code != 503`，整个条件为假，所以保留占用。最后 `rpcErr != nil` 为真，`UpdateColumns` 把占用状态写成 `unknown`。这两个词分属两行数据：**待确认的是回执，结果未知的是这次占用。** 以上描述以数据库写入成功为前提。

如果当初设备正常回包，Go 已经保存了成功结果，只有手机漏收最后的 HTTP 响应，重提时可以直接重放成功回执。若超时发生在更早的设备状态查询阶段，本次发送尚未走到发送 RPC，不能套用这个“已派发后超时”的推演。[派发前的状态查询](../../internal/server/queue.go#L246)

## A4. 第二次为什么是 409？第三次又凭什么变成 200？

第二次手机仍提交同一个 `message`。回到 A1 的查询，现在 `old` 装着第一次登记的记录，`err == nil`。先检查是否偷偷换了任务：

```go
func sameTurn(c *gin.Context, old operationReceipt, input turnInput) bool {
    raw, _ := json.Marshal(turnFingerprint(input))
    if old.Fingerprint == digest(string(raw)) {
        return true
    }
    fail(c, 409, gin.H{"code": "operation_conflict", "message": "clientMessageId is bound to a different message"})
    return false
}

func turnFingerprint(input turnInput) any {
    refs := input.Attachments
    if refs == nil {
        refs = []attachmentRef{}
    }
    return gin.H{"content": input.Content, "attachments": refs}
}
```

[同一编号怎样核对正文和附件](../../internal/server/queue.go#L278)


从下面的小函数往上读。`refs` 取附件引用；没传附件时用空列表，统一“没有附件”的表示。`turnFingerprint` 返回正文和附件，`json.Marshal` 把它们编码，`digest` 算出用来比较的摘要。相同编号却把“写报告”改成“删掉报告”，指纹不同，`sameTurn` 返回 `false` 并回复 `409 operation_conflict`。本例三次都用原内容，所以继续。

```go
if err == nil {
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
        sendOperationReply(c, old)
    }
    return
}
```

[发现原操作后的完整分支](../../internal/server/queue.go#L226)


先只走第二次。第 1 个条件 `old.Status != "complete"` 是真。第 2 个条件问“设备有没有上报过这笔编号”。打开这个函数，看它实际上认什么证据：

```go
func (s *Server) sentInTimeline(db *gorm.DB, id, messageID string) bool {
    var count int64
    err := db.Model(&timelineItem{}).Where("session_id = ? AND deleted = FALSE AND JSON_UNQUOTE(JSON_EXTRACT(body, '$.source.clientMessageId')) = ?", id, messageID).Count(&count).Error
    return err == nil && count > 0
}
```

[查送达证据的查询](../../internal/server/queue.go#L295)


把查询拆成四小步：

| 代码 | 代入这次请求 |
| --- | --- |
| `Model(&timelineItem{})` | 查保存会话条目的 `timeline_items` 表 |
| `session_id = ? AND deleted = FALSE` | 只看本会话里仍有效的条目 |
| `JSON_EXTRACT(body, '$.source.clientMessageId')` | 打开条目正文的 JSON，沿着 `source → clientMessageId` 取编号。`JSON_UNQUOTE` 把它取成可比较的字符串 |
| `Count(&count)`、`err == nil && count > 0` | 统计匹配行数。查询成功且至少有一条，才返回真 |

第二次提交时设备还没上报这个条目，`count = 0`。回到上一个代码块，走 `else → sendOperationReply(c, old)`。这个函数的末尾是：

```go
if receipt.Status == "complete" && json.Unmarshal(receipt.Reply, &response) == nil && response.HTTP >= 200 && response.HTTP <= 599 {
    c.Data(response.HTTP, "application/json; charset=utf-8", response.Body)
    return
}
fail(c, 409, gin.H{"code": "outcome_unknown", "message": "Check current state before retrying this operation.", "queryBeforeRetry": true})
```

[已有操作怎样重放或返回未知](../../internal/server/operations.go#L87)


`pending` 不满足第一行的 `complete` 条件，于是返回 `409 outcome_unknown`。回到调用处，`else` 后还有一个 `return`，挡住了新的 RPC。**这就解释了为什么编号相同仍有两种 409**：改内容是 `operation_conflict`；原内容但证据不足是 `outcome_unknown`。

现在看第二次和第三次之间，哪一行改变了证据：

```go
item := itemInput(sessionID, "accepted-message", "report-request", 1, 1)
item["role"] = "user"
item["source"].(map[string]any)["clientMessageId"] = messageID
app.ingest(t, device, withItem(sessionID, item))
// ……中间代码省略
afterEvidence := app.json("POST", path, owner, message)
afterEvidence.expect(t, http.StatusOK, &confirmed)
if !confirmed.OK || confirmed.Result.Delivery != "sent" || confirmed.Result.ClientMessageID != messageID || starts.Load() != 1 {
    t.Fatalf("same message was not reconciled to its original dispatch: %+v, starts=%d", confirmed, starts.Load())
}
```

[设备先上报，手机再查](../../internal/server/recovery_demo_test.go#L70)


`item["source"].(map[string]any)` 是 Go 的类型断言：测试已知 `source` 是字典，把它取出来，写入原来的消息编号。`app.ingest` 用**设备身份**上报这条用户消息。`app.json("POST", ...)` 才切回**手机身份**重提。这次查询至少匹配一行了。请重新读上面的完整分支：走 `sentTurn → saveOperation → c.JSON(200, body) → return`。这一趟也没有走到设备派发。

```go
func saveOperation(db *gorm.DB, receipt *operationReceipt, code int, body any) error {
    raw, err := json.Marshal(operationReply{code, body})
    if err != nil {
        return err
    }
    return db.Model(receipt).UpdateColumns(map[string]any{"status": "complete", "reply": raw}).Error
}
```

[补全回执实际写入哪些字段](../../internal/server/operations.go#L74)


`&old` 让保存函数定位原记录；`json.Marshal(operationReply{code, body})` 把 HTTP 状态和正文一起保存。回执变为 `complete`。若之后第四次重提，旧答复能被解码，`sendOperationReply` 就按原 HTTP 状态和正文回给手机。这里的 `complete` 只修饰“回执”，并没有宣告整轮 Agent 成功。

| 时刻 | 回执 | SQL 能找到原编号吗 | 手机得到什么 | 设备派发计数 |
| --- | --- | --- | --- | ---: |
| 第一次调用超时 | pending | 尚无历史证据 | 503 outcome_unknown | 1 |
| 第二次原样重提 | pending | 否 | 409 outcome_unknown | 1 |
| 第三次原样重提 | 从 pending 补成 complete | 是 | 200，delivery 为 sent | 1 |

**先停一下。** 假如设备只上报了同样的正文，却漏写 `source.clientMessageId`，第三次还会变成 200 吗？沿 SQL 的最后一个等号往回读，答案就出来了：这条证据匹配不上。只要回执仍待确认且没有其他匹配条目，就继续答未知。这里的幂等指相同操作不会因为重提而再派发一次；随着证据补齐，HTTP 答复可以变化。

## B1. 手机只看到了第一版，断线前留下了哪两样东西？

换到另一个实验 `demoReconnect`。它建立两个订阅，`continuous` 全程在线用作对照，`interrupted` 模拟稍后断网的手机。两者看到的第一条回复都叫 `report`。

```go
continuous, interrupted := subscribe(), subscribe()
partial := itemInput(sessionID, "report", "Reading README.", 1, 1)
partial["status"] = "running"
app.ingest(t, device, withItem(sessionID, partial))
first := receiveKind(t, interrupted, "timeline.item_created")
initial := readDemoItem(t, first)
if initial != readDemoItem(t, receiveKind(t, continuous, "timeline.item_created")) || initial.Revision != 1 || initial.Status != "running" {
    t.Fatal("clients did not start from the same partial output")
}
cursor := jsonText(first["cursor"])
if cursor == "" {
    t.Fatal("partial output did not include a recovery cursor")
}
disconnectedAt := time.Now()
if err := interrupted.Close(); err != nil {
    t.Fatal(err)
}
```

[读出半成品、保存书签、关掉连接](../../internal/server/recovery_demo_test.go#L127)


- `app.ingest(...)` 扮演电脑，向 Go 上报正文 `Reading README.`。`first` 是手机收到的整份事件信封，里面既有条目内容，也有游标。
- `initial := readDemoItem(t, first)` 从信封的 `payload.item` 读出条目。测试核对两端条目相等、版本为 1、状态为 `running`。
- `cursor := jsonText(first["cursor"])` 单独留住已处理事件的**位置**。现在有了两样东西：本地画面 `initial`，以及说明这份画面看到哪里的 `cursor`。测试存在内存变量里，未演示手机进程被杀后的本地持久化。
- `interrupted.Close()` 关闭这一部手机的订阅。机器和 Go 之间还连着，`continuous` 也还连着。下一段测试的设备上报照常执行。

```go
app.ingest(t, device, withItem(sessionID, itemInput(sessionID, "report", "Read README and wrote report.md.", 1, 2)))
updated := readDemoItem(t, receiveKind(t, continuous, "timeline.item_updated"))
app.ingest(t, device, withItem(sessionID, itemInput(sessionID, "verification", "Report verified.", 2, 1)))
verified := readDemoItem(t, receiveKind(t, continuous, "timeline.item_created"))
onlineItems := map[string]demoTimelineItem{updated.ID: updated, verified.ID: verified}
```

[断线期间，设备究竟改了哪两条](../../internal/server/recovery_demo_test.go#L145)


`itemInput` 末尾两个数字依次是条目的显示位置和输入版本。第一次更新沿用 ID `report`、位置 1，正文改成“已读 README 并写入报告”，来源版本升为 2。第二次上报新 ID `verification`、位置 2，说明报告已核对。在线页面把两条内容放进 `onlineItems`。这是预期答案，稍后要用它核对断线页面。

为了手算，假设第一条事件的游标是 `seq:20`，期间只有下表中的两次变化。测试从真实帧读游标，没有写死 20。

| Go 的会话序列 | 发生变化的条目 ID | 显示位置 orderSeq | 平台版本 revision | 这一条记录的 updatedSeq |
| ---: | --- | ---: | ---: | ---: |
| 20 | report，半成品 | 1 | 1 | 20 |
| 21 | report，完整回复 | 1 | 2 | 21 |
| 22 | verification，新记录 | 2 | 1 | 22 |

问自己：补读时若只找“第 1 行之后新出现的消息”，会漏掉什么？会漏掉第 1 行自己的更新。下面看 Go 怎么把这四个字段写出来。

## B2. 同一条回复变长，Go 怎样让它留在原来的位置？

先看 `writeTimeline` 循环体的一段。`next` 是设备刚上报的条目，`previous` 是 Go 从 MySQL 查到的旧条目。

```go
var previous timelineItem
err := tx.Omit("body").Where("session_id = ? AND id = ?", row.ID, next.ID).Take(&previous).Error
if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
    return false, false, err
}
exists := err == nil
order := int32(*next.Order)
if exists && !replace {
    order = previous.OrderSeq
}
// ……中间代码省略
if exists && (older(observed, previous.ObservedAt) || next.Revision < previous.SourceRevision) {
    continue
}
contentFingerprint := digest(next.ContentHash)
moved := exists && !previous.Deleted && previous.OrderSeq != order
identical := exists && previous.Fingerprint == contentFingerprint
if exists && !previous.Deleted && identical && !moved {
    continue
}
```

[查旧行、保留位置、挡住旧版或重复上报](../../internal/server/timeline.go#L227)


1. `Where("session_id = ? AND id = ?", row.ID, next.ID)` 用“会话＋条目 ID”找旧行。`Omit("body")` 表示这次查旧记录跳过正文大字段，身份、版本、内容指纹等字段足够做本段判断。
2. `exists := err == nil`：找到旧行，`exists` 就是真。普通更新时 `replace` 为假，于是 `order = previous.OrderSeq`。代入 `report`，它留在第 1 行。
3. 如果本次观测时间太早，或来源版本低于已知来源版本，`continue` 跳到下一个条目。设备晚到的旧回复不能覆盖已保存的新回复。
4. `identical` 表示内容指纹相同。可见旧条目内容一样且位置也没有移动时，再次 `continue`。这两条分支都发生在分配新序列之前。重复上报相同内容通常不会让回复平白多出一版。

版本和序列由不同的代码推进。下面都是该函数的源码片段，先看会话，再看条目：

```go
sequence := row.Sequence
nextSeq := func() (int64, error) {
    if sequence >= maxSequence {
        return 0, errSequence
    }
    sequence++
    return sequence, nil
}
// ……中间代码省略
    seq, err := nextSeq()
    if err != nil {
        return false, false, err
    }
// ……中间代码省略
    revision := int64(1)
    currentObservation := observed
    if exists {
        created = previous.CreatedAt
        if currentObservation == nil {
            currentObservation = previous.ObservedAt
        }
        revision = previous.Revision + 1
        if revision > maxSequence {
            return false, false, errSequence
        }
    }
// ……中间代码省略
        record := timelineItem{row.ID, next.ID, order, int32(*next.Order), next.Revision, revision, seq, contentFingerprint, currentObservation,
            created, itemUpdated, false, body}
        if exists {
            err = tx.Save(&record).Error
        } else {
            err = tx.Create(&record).Error
        }
```

[会话的下一次变化与条目的下一版](../../internal/server/timeline.go#L212)


`sequence` 从会话的 `row.Sequence` 开始，`nextSeq()` 把它加一，返回本次变化的位置。假设原来是 20，这次 `seq` 就是 21。`revision` 则从 1 起算；对于已有条目，用 `previous.Revision + 1`。所以同一条 `report` 更新时可以同时出现 **位置 1、条目版本 2、会话序列 21**。设备输入的 `next.Revision` 单独存作 `SourceRevision`，平台公开的 `Revision` 由 Go 自己计算。

`record` 是用本轮字段和正文组装好的数据库行。`exists` 为真就 `Save`，否则 `Create`。服务端输出给手机时明确写入这三个数：

```go
func timelineBody(row timelineItem) gin.H {
    data, _ := decodeObject(row.Body)
    data["orderSeq"], data["revision"], data["updatedSeq"] = row.OrderSeq, row.Revision, row.UpdatedSeq
    data["createdAt"], data["updatedAt"] = iso(row.CreatedAt), iso(row.UpdatedAt)
    return gin.H(data)
}
```

[数据库字段如何变成手机看到的字段](../../internal/server/timeline.go#L382)


什么时候通知手机？这是事务外层的代码。注意 `})` 在 `switch` **前面**，事务到这里已经返回。

```go
    changed, wholeReset, err = writeTimeline(tx, &row, items, span, p.Complete, item.Method == "timeline.sync", observed)
    return err
})
switch {
case errors.Is(err, errTimelineOrder):
    return rejected(item.Method, "invalid_order_seq", err.Error())
case err != nil:
    return sessionIngestError(item.Method, err)
case changed:
    s.streams.timelineChanged(row, wholeReset)
}
```

[先写历史，再唤醒订阅者](../../internal/server/timeline.go#L191)


写错了走 `case err != nil`；事务成功且产生变化才进入 `case changed`。因此，即使 B 此刻完全不在线，Go 仍可以先提交条目。稍后 B 有资料可补读。若设备从未把原始变化报给 Go，则数据库无从凭空补出那条内容。

## B3. 恢复网络，为什么要一张新票和一个旧游标？

两个动作分开读。**票据让手机接入今后的实时流，游标告诉 Go 过去缺了哪一段。**

```go
subscribe := func() *websocket.Conn {
    t.Helper()
    ticket := app.issueTicket(t, owner, map[string]any{"sessionId": sessionID})
    ws, _, err := app.dial(path+"/ws", ticket, "")
    if err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() { _ = ws.Close() })
    receiveKind(t, ws, "session.subscribed")
    return ws
// ……中间代码省略
resumed := subscribe() // A new ticket opens a new live stream.
var recovery struct {
    Events           []map[string]any
    NextCursor       string
    SnapshotRequired bool
}
app.json("GET", path+"/events?after="+url.QueryEscape(cursor), owner, nil).expect(t, http.StatusOK, &recovery)
if recovery.SnapshotRequired || recovery.NextCursor == "" || recovery.NextCursor == cursor {
    t.Fatalf("expected incremental recovery after %s: %+v", cursor, recovery)
}
```

[重新订阅后，用旧变量发起 HTTP 补读](../../internal/server/recovery_demo_test.go#L116)


1. `subscribe()` 每次都调用 `issueTicket`，针对本会话申请票据；再用 `app.dial` 建立 WebSocket，等到 `session.subscribed` 才返回连接。服务端会消费票据并检查作用域和有效期。[申请与消费票据](../../internal/server/streams.go#L243)
2. `resumed := subscribe()` 留下这次新连接，供之后继续读消息。服务端握手时把 `seq := row.Sequence` 和 `eventCursor: cursorText(seq)` 发过来。手算例子里这就是 22。[订阅握手返回哪个游标](../../internal/server/streams.go#L518)
3. 注意下一次 GET 拼接的是 B1 保存的局部变量 `cursor`，值仍是 `seq:20`。`url.QueryEscape` 负责把它安全放进网址；`&recovery` 让测试把 HTTP 响应解码进 `recovery`。在完整接口中，这次请求是 `GET /api/v2/sessions/demo-reconnect/events?after=seq:20`。
4. `SnapshotRequired` 告诉客户端是否需要整份快照。这个小实验预期增量足够，且 `NextCursor` 已向前推进。若一握手就把 22 当作“本地已读完”，接下来查 `after=seq:22` 会跳过 21、22 两步，手机将一边接新消息、一边保留旧半句。

**Go 怎样回答这个 GET？** 先把网址里的 `seq:20` 解析成整数，再把 20 传进查询。

```go
func (s *Server) sessionEvents(c *gin.Context) {
    after, err := parseEventCursor(c.DefaultQuery("after", "seq:0"))
    if err != nil {
        fail(c, 422, err.Error())
        return
    }
    _, result, err := s.recoverSession(c.Request.Context(), caller(c).ID, c.Param("session"), after, true)
    if s.resourceResult(c, err, "session") {
        c.JSON(200, result)
    }
}
```

[HTTP 参数怎样进入 recoverSession](../../internal/server/streams.go#L396)

```go
func timelinePage(tx *gorm.DB, id, mode string, after, before, limit int64) ([]timelineItem, bool, error) {
    query := tx.Where("session_id = ? AND deleted = FALSE", id)
    switch mode {
    case "changes":
        query = query.Where("updated_seq > ?", after).Order("updated_seq ASC")
    case "history":
        query = query.Where("order_seq < ?", before).Order("order_seq DESC, id DESC")
    default:
        query = query.Order("order_seq DESC, id DESC")
    }
    result, err := query.Model(&timelineItem{}).Limit(int(limit) + 1).Rows()
    if err != nil {
```

[为什么筛选 updated_seq](../../internal/server/timeline.go#L389)


`DefaultQuery` 在缺少参数时用 `seq:0`。`parseEventCursor` 解析失败就回复 422，例如 `after=hello`。`recoverSession` 校验用户归属后，用模式 `"changes"` 调 `timelinePage`。代入参数，条件就是“本会话里，未删除，并且 `updated_seq > 20`”。`ASC` 让结果按最近更新位置从小到大排列。若用户要向上翻聊天历史，则用 `"history"` 分支里的 `order_seq`，它回答的是另一个问题。

查出来的每一行还要包装成事件：

```go
    kind := "timeline.item_created"
    if item.Revision > 1 {
        kind = "timeline.item_updated"
    }
    result.Events = append(result.Events, sessionEvent(id, item.UpdatedSeq, kind, gin.H{"item": timelineBody(item)}))
}
```

[数据库行怎样变成补读事件](../../internal/server/streams.go#L357)


`report` 的平台版本是 2，类型设为 `timeline.item_updated`；`verification` 是第 1 版，类型保持 `timeline.item_created`。`append` 把带有完整当前条目的事件放进响应数组。若断网期间同一回复先后变成“已读”“已读完”“已写入报告”，这个查询读的是表中当前行，完全可以直接返回最后一版。HTTP 响应还可带会话元数据等事件，所以实验只对 Timeline 类型计数。

## B4. 手机怎样把结果合回页面？实时消息插进来怎么办？

先看最简单的版本。这个测试刻意让“补过去”和“收未来”发生在两个清楚的时刻。

```go
caughtUpItems := map[string]demoTimelineItem{initial.ID: initial}
recoveredEvents := 0
for _, event := range recovery.Events {
    if event["type"] == "timeline.item_created" || event["type"] == "timeline.item_updated" {
        item := readDemoItem(t, event)
        caughtUpItems[item.ID] = item
        recoveredEvents++
    }
}
recoveredAt := time.Now()
if recoveredEvents != 2 || !maps.Equal(onlineItems, caughtUpItems) {
    t.Fatalf("recovered %d events, interrupted=%+v, continuous=%+v", recoveredEvents, caughtUpItems, onlineItems)
}
```

[测试页面按 ID 合并，再与在线页面比较](../../internal/server/recovery_demo_test.go#L162)


`caughtUpItems` 最初只有断线前留下的 `initial`。`for _, event := range ...` 逐个取事件，`_` 表示不需要数组下标。`item := readDemoItem(...)` 读条目；`caughtUpItems[item.ID] = item` 就是一句按键赋值。用具体值走两次：

| 本次执行哪句赋值 | 赋值后的页面 |
| --- | --- |
| `caughtUpItems["report"] = 更新后的报告` | 同一个键换成了完整正文；仍然只有一条报告 |
| `caughtUpItems["verification"] = 核对记录` | 加入第二个键；现在页面有两条 |

`maps.Equal` 比较两端按 ID 整理的条目。本测试的条目结构里有 ID、状态、版本、顺序和正文。只数“都是两条”可能漏掉正文过期的问题。接下来测试再上报 `live-again`，分别从新连接和全程在线连接读出它，确认两端仍收到相同内容。[后续实时消息的断言](../../internal/server/recovery_demo_test.go#L181)

真实页面还会遇到重叠：HTTP 正在补到 22，新 WebSocket 已收到 23。若页面先用 23 更新正文，再把旧 HTTP 正文直接覆盖上去，就可能倒退。下面是配套上游 Web 客户端 `recoverEvents` 的实际实现摘录。读三处就够了。

```ts
const previous = bufferedEvents
bufferedEvents = []
// 中间省略本地状态的准备
const after = `seq:${cursor.current(sessionId)}`
```

`previous` 留住发起补读之前已经暂存的事件，新来的事件可进新的缓冲数组。`after` 从该会话的本地游标生成，正对应测试里的旧 `cursor`。稍后调用 `dashboardApi.getSessionEvents(token, sessionId, after)`。

```ts
drainSessionEventBuffer([...previous, ...recovery.events], applyEvent)
previousConsumed = true
cursor.advance(sessionId, cursorSequence(recovery.nextCursor))
renderBuffer.flush()
```

`...previous` 和 `...recovery.events` 展开两组事件，一起交给已有的排序与应用函数。完成这一批后才按 `nextCursor` 推进游标并刷新显示。恢复成功且仍是同一条连接时，收尾代码再执行 `drainBufferedEvents()`，消费恢复过程中到达的事件。若连接已经换了，代码会检查连接身份，避免旧 HTTP 响应改写新页面。这里展示的是 Web 客户端的内存处理顺序；上面的 Go 测试仅通过简单顺序验证视图和后续交付。[客户端补读、缓冲与推进游标](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/web-next/src/components/session/session-controller.ts#L370)

## B5. 哪些情况下补差量不够，必须取快照？

假设手机原来有一条工具记录，断线期间权威同步已将它删除。B3 的 SQL 有 `deleted = FALSE`。如果只把目前可见的几条数据添加到手机上，原先那条废弃记录可能一直留在本地。源码因此保存一个需要重新建立视图的序列边界：

```go
    if result.RowsAffected > 0 {
        if _, err := nextSeq(); err != nil {
            return false, false, err
        }
        reset = true
    }
// ……中间代码省略
if reset {
    updates["reset_seq"] = sequence
}
```

[删除影响了可见条目时记录重置边界](../../internal/server/timeline.go#L347)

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

[判断旧书签还能否使用](../../internal/server/streams.go#L336)


`RowsAffected > 0` 表示这次同步确实将旧条目标为删除；代码推进会话序列，令 `reset = true`，后面写入 `reset_seq`。若重置点在 21、手机仍停在 20，`after < row.ResetSeq` 成立。同一判断也挡住来自未来的书签，例如服务端到 22、手机却说已到 30。

`return nil` 退出的是读事务回调，表示“已成功判断需要快照”。外层仍能正常返回 HTTP 200，正文中的 `snapshotRequired` 才决定页面下一步。`more` 表示变化超过这次可返回的范围（代码用 `limit + 1` 多查一行来识别条数超限，也检查大小）；响应体过大同样要求快照。[响应大小限制](../../internal/server/streams.go#L349)

页面真的用到了这个布尔值：

```ts
if (recovery.snapshotRequired) {
  recovered = await recoverSnapshot("websocket.recovery:snapshot-required")
}
```

`recoverSnapshot` 触发重取快照。Go 的 `GET /api/v2/sessions/{id}/snapshot` 在同一只读事务里读取会话序列和最近的 Timeline 窗口，一起返回 `timeline.items`、`hasMore` 和 `eventCursor`。页面用快照换掉旧视图，并用这份快照自带的游标建立新基准。`hasMore` 为真意味着更早的内容还可以翻页。**只有读完并应用新基准，才能说这段空窗已经补齐。** [Go 读取快照](../../internal/server/streams.go#L408) · [页面用快照重置游标](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/web-next/src/components/session/session-controller.ts#L336)

## 面试时怎么讲

**面试官问“你们怎么保证消息可靠？手机断网了怎么办？”时，可以先用一分钟回答。**

> 我会先看断在哪一段。手机点了发送却没收到确认，要查的是“这条指令到电脑了吗”；手机已经看到半句回复才断网，要查的是“这段时间页面漏了哪些变化”。
>
> 对于发送，手机第一次就生成一个消息编号 `clientMessageId`，重试沿用它。Go 在 MySQL 里先记下这笔发送并取得本轮的发送资格，再把指令交给设备。即使回包丢了，设备也可能已经在干活。所以手机原样重提时，Go 会查原回执和会话历史。历史里找得到这个编号，就能补发“已送达”的确认。证据还不够，就保留未知，避免让电脑做两遍。
>
> 对于断线，手机记住页面最后已经处理到的位置，叫 `cursor`。重连时拿新票接收后续更新，同时从旧位置补读断线期间的变化。同一条回复按条目 ID 更新，补齐后再推进游标。如果旧位置已不能用，就读取会话快照，重新建立页面和游标。

### A1 · 怎么认出手机在重试同一笔发送？

手机第一次提交时就生成并保存一个消息编号 `clientMessageId`。比如我发“读 README，写报告”，编号是 `msg_01`。没收到答复时，手机带原编号、原正文和原附件再提交。Go 用“这段会话 + 这个编号”查发送记录，再核对正文和附件的指纹。这样，用户主动发两次相同的话，和网络卡顿后重试一次，就能区分开。同编号却换了内容，会返回 `409 operation_conflict`。

### A2 · 两个请求同时到，怎样防止设备执行两遍？

在直接发送这条路径上，Go 先锁住会话，在同一个 MySQL 事务里登记两件事。第一笔是操作回执，记“这条消息已经有人处理”；第二笔是会话占用，记“现在由这条消息启动下一轮”。回执的唯一键拦住同一编号的重复提交，占用记录的唯一键挡住不同消息同时抢同一会话。两笔都成功提交，取得资格的请求才向设备发送。第二笔写失败，第一笔也一起回滚。

### A3 · 第一次发送返回 503，电脑到底收到没有？

单看这个 503，Go 无法判断。比如设备已经接到“写报告”，但给 Go 的回包丢了。测试里的设备接到请求就把计数加一，随后故意不回包，所以测试知道设备收了一次，而 Go 只能观察到超时。Go 返回 `503 outcome_unknown`，让操作回执保持待确认，把会话占用记为结果未知。如果这时换个编号重新发，电脑就有可能写两遍报告。

### A4 · 同一条消息，为什么第二次是 409，第三次却是 200？

第二次用原编号重提时，Go 找到了待确认的回执，但同一会话的历史里还没有送达证据，于是返回 `409 outcome_unknown`。后来设备上报了一条记录，它的 `source.clientMessageId` 正好是 `msg_01`。第三次重提时，Go 在未删除的历史条目里找到这个编号，就补全回执，返回 `200` 和 `delivery: sent`。三次提交，设备只收到一次派发。变化的是 Go 掌握的证据。报告是否写完，还要看回合结束事件。[测试里的三次提交](../../internal/server/recovery_demo_test.go#L50)

### B1 · 手机只看见半句回复就断网，恢复需要留下什么？

需要留下两样东西。一是页面上已经有的条目，比如第 1 行是编号为 `report` 的回复，目前内容是“正在读 README”。二是页面最后已经应用的会话游标，比如 `seq:20`。前者让手机知道之后该更新哪一行，后者告诉服务器从哪里开始补。手机断开的是自己的订阅，工作电脑仍可以继续读文件，并把进展上报给 Go。

### B2 · 半句回复后来补全了，为什么页面上还是一行？

因为两次上报都带同一个条目 ID `report`。Go 用“会话 + 条目 ID”找到原记录，普通更新保留它的显示位置，内容变了就提高版本。比如报告一直在第 1 行，`orderSeq` 仍是 1；正文从半句变完整，`revision` 从 1 变成 2；这次修改是会话里的第 21 次变化，所以 `updatedSeq` 是 21。Go 把更新写入 MySQL 后再通知页面。页面按 ID 更新原来的那一行。

### B3 · WebSocket 已经重新连上，为什么还需要旧游标？

新票用来建立新的实时订阅，旧游标用来补断线期间的变化。比如握手时服务端已经到 22，手机还只显示到 20，我会先接住新订阅，再用 `GET …/events?after=seq:20` 补读。Go 按条目的最近更新位置查，所以既能找回第 21 次变化补全的旧回复，也能找回第 22 次变化新增的核对记录。如果从 22 开始查，这两次就都跳过去了。

### B4 · 补读还没结束，新消息又到了，页面怎么合并？

假设 HTTP 正在补到 22，新 WebSocket 已经收到了 23。页面会先暂存新来的事件，把之前暂存的事件和补读结果按顺序合并。同一个条目 ID 用较新版本更新，新 ID 才新增一行。应用完这批再推进游标，然后处理刚才缓存的 23。验证时可以让一个页面全程在线，另一个断线重连，比较两边条目的顺序、版本和正文，再发一条新事件，看两边是否都收得到。[双页面对照测试](../../internal/server/recovery_demo_test.go#L162)

### B5 · 什么情况下要放弃补读，直接拿快照？

比如手机停在 20，第 21 次变化删除了一条旧工具记录。补读接口只返回还可见的条目，手机仅靠往页面上添加或更新内容，那条旧记录就会一直留着。所以当游标早于历史重置点、游标超前，或者要补的条数或数据量超过上限时，Go 会返回 `snapshotRequired: true`。页面重新读取会话快照，用快照里的最近条目替换旧视图，同时采用快照自带的游标。这样屏幕上显示的内容和下一次补读的起点才对得上。[快照判断](../../internal/server/streams.go#L336)

## 自测与面试

1. **返回 503 后，测试凭什么知道设备其实收到了？** 设备先 `starts.Add(1)`，随后测试辅助函数跳过 `WriteJSON`。Go 能观察到超时，测试还能独立查看设备计数器。
2. **两个手机一起点发送，事务前都没查到回执怎么办？** 事务内还会尝试插入；回执的联合主键挡住同编号的竞争，会话占用主键挡住不同编号抢同一会话。只有获得资格的一方走到发送 RPC。
3. **后台显示 running 能不能证明这笔发送到了？** 别的操作也能让会话 running。查的是同会话未删除条目上的 `source.clientMessageId`，证据不足时保留未知。这个设计不能承诺所有故障下远端都恰好执行一次。
4. **既然有新的 WebSocket，为什么还需要 GET？** 它们覆盖的时间段不同。订阅接住未来变化；从旧游标发起的 GET 补断线期间的历史。按条目身份和新旧版本应用重叠数据，才能得到正确页面。
5. **收到 `sent`，重连后看到一条 `tool / done`，能断定整轮成功吗？** 前者确认送达，后者说明单个工具条目结束。整轮结局看回合结束事件。若要点停止或批准，还应查当前设备上的活动回合或开放审批；数据库游标不能恢复已退出进程里的等待对象。
6. **只看 HTTP 200 或“已连接”足以验证实验成功吗？** A 还要查设备累计只收到一次派发；B 还要逐条比较在线与重连视图，再验证下一条实时事件能到达。两个实验各有独立于界面提示的检查。

**最后把两种恢复放回一句话。** 假设手机已经拿到 `delivery: sent`，本地画面在 `seq:31`，新连接握手显示 38。此时从 31 补历史，保留原任务继续运行。如果连送达回执也没拿到，同时保留原消息编号查原操作。这两个编号可以一起用，各自回答自己的问题。

已配置专用测试 MySQL 和 `AA_TEST_MYSQL_DSN` 的环境可以运行：

```sh
go test ./internal/server -run '^TestMySQLRecoveryDemo$' -count=1 -v
```

看 `LostReply` 和 `Reconnect` 两个子测试是否实际执行。缺少测试数据库时用例会跳过。仓库保存的样本中两个场景各运行三次，使用模拟 Connector，没有真实模型调用；本次重写对照了实现与已有断言，未重新运行集成实验。[历史样本](../demo/recovery-sample.json) · [测试环境说明](../backend/recovery-demo.md)
