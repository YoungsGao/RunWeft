# 第一课 · 手机上点一次发送，电脑上的 Codex 怎样接着聊

假设你刚在工作电脑上用 Codex 分析过一个项目。出门后，你在手机上打开同一段对话，发出一句「请读一下 README，用三句话概括启动步骤」。电脑上还有另一个项目，也开着 Codex。**系统怎样保证这句话交给正确的电脑、正确的 Codex 实例，并接在正确的对话后面？**

这一课沿着这句话走一个来回。第一遍读到第 6 节，跟踪消息怎样到达设备、回答怎样回到手机。第二遍带着第 7 节的练习打开源码。示例中的 ID 都是为了方便追踪而起的名字。Go 源码对应本仓库基线 `ea78975`，Python 源码链接固定到本项目使用的上游版本 `98dd0e6e`。

**按问题找代码**　[手机请求怎样进入 Go](#http-entry) · [为什么必须先登记再派发](#dispatch) · [Go 参数怎样变成 Python 对象](#connector) · [Codex 如何续聊](#codex-turn) · [回执和输出怎样分别回到手机](#reply) · [手机断线后怎样恢复](#reconnect) · [练习](#practice) · [面试问答](#interview) · [逐节面试速答](#section-answers)

## 1. 先认识参与续聊的几个角色

| 在哪里 | 有什么 | 对这次续聊做什么 |
| --- | --- | --- |
| 手机上 | 客户端，浏览器打开的 Web 页面也能充当客户端 | 知道你打开了哪个平台会话，提交正文，显示回执、工具活动和回答 |
| 服务端 | Go Server 和 MySQL 数据库 | Go 确认你能操作这个会话，找到执行设备，转交请求。MySQL 保存会话绑定、发送回执和历史条目 |
| 工作电脑上 | Python Connector 和 Codex | Connector 主动连接 Go，接收指令。Codex 在本机已有对话中开始新一轮，需要读文件时，在这段原生会话的工作环境中执行 |

这里的“服务端”和“工作电脑”描述的是职责。自己做实验时，两者可以在同一台物理电脑上，各自运行一个进程。

**会话（session）**是可以持续多轮的对话。**回合（turn）**是其中一次用户输入引发的执行。比如前一轮问“项目做什么”，这一轮问“怎么启动”，两轮共用一个会话。**Runtime** 是 Connector 在设备上管理的执行实例，向平台提供“发送、打断、查询状态”等统一动作。**Provider** 描述某类 Runtime 怎样配置和创建。选择了 Codex 类型之后，一台设备上仍然可能有多个不同配置的实例。

下面画的是设备在线、会话空闲、可以直接发送时的典型时序。设备连接和页面订阅已经建立。实际运行中，第一条输出和 HTTP 回执可能交错到达。

```mermaid
sequenceDiagram
    participant U as 手机
    participant S as Go Server
    participant D as MySQL
    participant C as 工作电脑上的 Connector
    participant A as Codex
    U->>S: POST 消息，带平台会话 ID 和消息 ID
    S->>D: 查账号名下的会话绑定和已有回执
    S->>C: 查询当前会话状态和能力
    C-->>S: 返回状态和能力
    S->>D: 事务提交操作回执和本轮执行占用
    S->>C: session.send_message
    C->>A: 在原生 thread 上启动 turn
    A-->>C: 返回启动结果
    C-->>S: 返回 RPC 结果
    S-->>U: HTTP 回执，delivery 为 sent
    A-->>C: 文本、工具活动、回合结束等事件
    C-->>S: 上报 Timeline 和回合状态
    S->>D: 保存会话历史变化
    S-->>U: 通过会话 WebSocket 推送更新
```

读图时认清三个词就够了。**HTTP** 让手机发一个请求，拿一次响应。**WebSocket** 是一条保持打开、两端都能发消息的连接。**RPC** 表示“请另一个进程执行一个有名字的动作，并把结果交给我”。工作电脑的 Connector 先用设备凭据换取访问令牌，再主动连到 Go 的 `/api/v2/connector/ws`。Go 的 Hub 按设备 ID 记住这条连接，以后就能沿原连接发指令，手机无需知道电脑的 IP。手机接收输出用的是它自己与 Go 建立的另一条 WebSocket。[设备连接入口](../../internal/server/ingress.go#L237) · [页面订阅入口](../../internal/server/streams.go#L496)

## 2. 一条消息为什么需要好几个 ID

想象数据库里早已有这样一条会话绑定。左边是平台知道的事，右边是本课的示例值。

| 字段 | 示例 | 回答的问题 |
| --- | --- | --- |
| `sessionId` | `sess_readme` | 手机上打开的是平台里的哪段会话？ |
| `connectorId` | `conn_laptop` | 哪台已注册设备负责它？Go 凭这个 ID 找设备连接。 |
| `runtimeType` / RPC 中的 `runtime` | `codex` | 执行器属于哪种类型？ |
| `runtimeId` | `rti_work` | 这台设备上，由哪个具体实例处理？ |
| `externalSessionId` | `thread_42` | 这个实例内部，原来聊到一半的是哪段对话？在本课的 Codex 路径里，它会成为 `thread_id`。 |
| `clientMessageId` | `msg_readme_01` | 这一次点击发送对应哪条用户消息？重试同一笔发送时沿用它。 |

前五项描述**已有会话的绑定关系**。最后一项属于**本次发送**。手机只需在 URL 指出平台会话，Go 就能从可信的会话记录中找到其余执行目标。下次在同一会话里追问“第二步为什么必要”，前五项通常都能沿用，但这是一条新消息，应分配新的 `clientMessageId`。即便两次正文完全相同，用户也可能是有意问了两遍。[会话表及原生会话的唯一约束](../../internal/server/schema/002_sessions.sql#L47) · [把会话绑定转成 RPC 参数](../../internal/server/runtime_live.go#L143)

<a id="http-entry"></a>

## 3. 手机提交请求，Go 怎样判断能不能发

### 3.1 看懂一个完整请求

```http
POST /api/v2/sessions/sess_readme/runtime/messages HTTP/1.1
Host: localhost:8080
Authorization: Bearer <已登录用户的 accessToken>
Content-Type: application/json

{"content":"请读一下 README，用三句话概括启动步骤","clientMessageId":"msg_readme_01","queue":"never"}
```

`POST` 表示提交动作。URL 里的 `sess_readme` 选中会话。`Authorization` 让 Go 知道是谁发的。空行下面的 JSON 是本次动作的内容。`"queue":"never"` 的意思是“能直接发送就发，需要排队时告诉我忙”。这里故意用它，以便第一次学习只跟直接发送这条路。示例需要在已有会话和用户令牌的环境里替换占位值。

Go 使用 Gin 把 URL 分给对应的处理函数。阅读时可以把下面三行拼起来。它们分别截自路由注册的三个位置。

```go
v := r.Group(apiPrefix)                        // apiPrefix 的值是 "/api/v2"
g := api.Group("/sessions", s.requireUser)     // 先验证用户身份
g.POST("/:session/runtime/messages", s.sendMessage)
```

`:session` 是会变化的一段路径。它会接住示例中的 `sess_readme`。`s.sendMessage` 是服务对象上的方法。这里把它注册给 Gin，等请求来的时候再执行。三层合起来就是示例里的完整 URL。[API 前缀](../../internal/server/server.go#L242) · [带认证的会话路由组](../../internal/server/sessions.go#L78) · [消息路由](../../internal/server/queue.go#L59)

### 3.2 身份、归属、接管是三次不同的判断

1. **你是谁？** `requireUser` 校验账号令牌，把用户放进本次请求的上下文。令牌缺失或无效返回 `401`，账号被停用返回 `403`。
2. **这是你的会话吗？** `loadSession` 同时按登录用户 ID 和 URL 里的会话 ID 查库，还要求关联设备没有被删除。即使知道别人的会话 ID，也查不到对方的会话，接口返回 `404`。
3. **这个会话允许远程写入吗？** `queuePolicy` 要求已接管、未归档、原生来源可用。“接管”是允许平台对这段会话发出操作。比如从工作电脑导入的旧会话可以先供手机浏览。要在手机上继续控制它，还需要开启接管。

对照源码时留意顺序。路由中间件先验证登录身份，进入 `sendMessage` 后先解析和检查请求体，再加载会话、检查接管等策略。正文只含空白且没有附件会被拒绝。只有附件的消息可以通过这项检查。客户端省略消息 ID 时 Go 会生成一个，但如果第一次 HTTP 响应丢失，客户端就可能拿不到这个 ID。为了支持重试，客户端应在第一次发送前生成并保留它。[账号认证](../../internal/server/auth.go#L170) · [会话归属](../../internal/server/sessions.go#L104) · [输入、接管和消息 ID](../../internal/server/queue.go#L148)

把上面的请求送入 `sendMessage`，先跟着变量走。以下两段来自同一函数，中间略去了返回 `422` 的输入检查。

```go
var input turnInput
if !jsonBody(c, &input) {
    return
}
```

`c` 是 Gin 为这一次 HTTP 请求提供的上下文，可以从中读取请求、写入响应。`input` 是准备接收数据的 Go 结构体。`&input` 取它的地址，让 `jsonBody` 把解析结果写回这个变量。于是 JSON 中的 `content` 和 `clientMessageId` 分别落到 `input.Content` 和 `input.ClientID`。`!` 表示取反。解析失败时，辅助函数已写好错误响应，外层直接 `return`。这时设备还没收到任何指令。

```go
row, ok := s.loadSession(c)
if !ok {
    return
}
if err := queuePolicy(row); err != nil {
    s.operationError(c, err, "session")
    return
}
```

`row, ok :=` 一次接收两个返回值。`row` 是数据库中的会话记录，`ok` 表示这次加载是否成功。`if err := …; err != nil` 在判断之前先调用函数，把结果存进仅在这个 `if` 范围内使用的 `err`。假设登录用户属于账号 A，但 `sess_readme` 属于账号 B，程序会停在 `!ok`，下面的接管检查和设备查询都走不到。[请求结构体](../../internal/server/queue.go#L20) · [处理函数](../../internal/server/queue.go#L202)

**发送前还有一次可以提前结束的查询。** Go 用会话范围和 `input.ClientID` 查 `operation_receipts`。同一 ID 已有回执时，先比较正文与附件，再复用结果或查证待确认记录。数据库明确返回“这笔记录不存在”，才继续把它当新请求。普通数据库故障会让处理函数返回错误。否则，只要一次查库失败，就可能把原本办过的发送又做一次。[已有回执的处理顺序](../../internal/server/queue.go#L224)

### 3.3 为什么按钮可点，后端还要重新问设备

手机上显示的“空闲”可能是几秒前的状态。此时另一个客户端可能已开始新回合，工作电脑也可能刚断线。对于一条没有旧回执的新发送，Go 先取设备连接，再向设备查询会话当前状态。

```go
peer := s.hub.OnlinePeer(row.ConnectorID)
status, err := s.freshRuntimeStatus(ctx, row, peer)
```

`row` 是刚从数据库读出的会话记录。`peer` 代表负责该设备的通信对端。`ctx` 携带这次请求的取消信号。`status, err :=` 是 Go 常见写法，函数同时返回一个正常结果和一个可能的错误。这里底层调用的方法名是 `session.state`。

接下来，Go 检查队列里有没有前面的人，还要检查有效能力。**支持**表示这种 Runtime 实现了该动作，**可用**表示设备和会话当前具备执行条件，**允许**表示会话策略及 Runtime 权限允许用户执行。三项都满足才进入直接派发。代码将 `idle` 和 `error` 都排除在“忙”之外，但后续能力检查和数据库占用检查仍然生效。[状态与发送分支](../../internal/server/queue.go#L163) · [有效能力的计算](../../internal/server/runtime_live.go#L357)

| 此刻的情况 | 请求怎样走 |
| --- | --- |
| 已有同 ID 的操作回执 | Go 先核对正文及附件指纹，再复用旧结果或查证待确认的发送。此分支优先于查询设备状态。 |
| 当前可发送、队列为空、能力允许 | 进入 `dispatchTurnHTTP`，准备立即派发。 |
| Runtime 忙，或者队列已经有人，指定 `never` | 返回 `409 session_busy`。省略队列模式时也会拒绝忙请求，但错误格式沿用旧客户端约定。 |
| 同样需要排队，指定 `auto`，且允许排队、队列未满 | 写入会话队列，返回 `delivery: queued`。队列工作线程稍后重新检查状态，再尝试派发。 |
| 指定 `interrupt`，且需要排队 | 优先排入待发位置。已在发送的队首保持原位。会话正忙时还会按能力尝试中断当前轮。 |

<a id="dispatch"></a>

## 4. Go 为什么要先写 MySQL，再通过网络发送

用一个反例理解。手机 A 和网页 B 几乎同时看到“空闲”，它们各发一条新消息。如果两边都只读一次状态就立即发，两个请求都可能认为该自己执行。“刚才观察到空闲”和“我已经拿到这轮的执行资格”之间有时间差。

`dispatchTurnHTTP` 中真正决定先后次序的是下面这段。读到两个 `return` 时停一下，看看什么情况下程序走不到最后一行的 RPC 调用。

```go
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

### 4.1 一个事务回调，两个不同的 `err`

先看外层的 `s.db.WithContext(ctx).Transaction(...)`。`s.db` 是服务使用的数据库对象，`ctx` 把这次操作的取消信号传给数据库。括号里的 `func(tx *gorm.DB) error { ... }` 是一个匿名函数，GORM 开启事务后把事务对象 `tx` 传给它。通过 `tx` 做的写入可以一起提交，也可以一起撤销。

回调内部有 `var err error`，所以这一小段里有两个同名变量。**内层 `err` 表示登记是否成功，外层 `err` 表示整个事务是否成功。** 内层 `return err` 只结束回调。返回 `nil` 时，GORM 接下来尝试提交，提交本身也可能出错。外层只有拿到整个事务的结果，才会执行后面的两个 `if`。

| 接收值 | 在这个函数里怎么理解 | 对下一行的影响 |
| --- | --- | --- |
| `receipt` | 本次发送的操作记录，可能刚登记，也可能是已有记录 | 重复请求可以利用它读回以前的结果 |
| `prior` | 是否发现已登记的同一操作 | 为真时返回已有回执，跳过 RPC |
| 内层 `err` | 锁定、检查或登记是否出错 | 把错误交给事务，撤销这一笔未完成的写入 |

这里用的是 `=`。`receipt` 和 `prior` 已经在回调外声明，回调给外层变量赋值，提交后外层仍能读到它们。参数末尾的 `false` 对应 `fromQueue`，说明本次是 HTTP 直接派发，库里已有的排队消息享有优先权。[事务前后的变量与派发](../../internal/server/queue.go#L339)

### 4.2 两个设备同时发送时，数据库凭什么选出一个

事务里的 `startTurnClaim` 锁住会话行，重新检查会话策略和 Runtime 切换状态。它登记操作回执，检查是否有排队消息优先，然后尝试写入本轮占用。两个数据库约束各处理一种竞争。

| 数据表 | 唯一性约束 | 保护的事情 |
| --- | --- | --- |
| `operation_receipts`（操作回执） | 主键是 `(scope_key, operation_id)`。这条路径的 scope 来自平台会话，operation ID 是 `clientMessageId`。 | **同一次发送有没有办过？** 保存正文和附件引用算出的指纹。相同 ID 换了内容会返回 `409 operation_conflict`。 |
| `run_claims`（本轮执行占用） | 主键是 `session_id`。 | **同一会话现在由哪条消息占用？** 两条不同 ID 的新发送即使同时观察到空闲，也不能各自插入一条占用。 |

两张表分别回答了“同一条消息重复到达”和“两条不同的消息争同一个会话”。MySQL 能保证这两笔登记一起提交，但设备在另一个进程里。设备已经接收、回包在途中丢失，仍然可能发生。平台因此还需要保留“结果未知”这个状态。[取得执行占用](../../internal/server/queue.go#L301) · [登记和比对回执](../../internal/server/operations.go#L49) · [两张表的主键](../../internal/server/schema/003_workflows.sql#L26)

用手机 A 和网页 B 分别模拟下面两种请求。

1. **两端重试同一条 `msg_readme_01`。** 即使它们都刚查到“暂无回执”，事务中的唯一键仍会约束重复登记。若后到的事务认出原操作，`err` 可以是 `nil`，同时 `prior` 为真。于是 `sendOperationReply(c, receipt)` 返回已保存的结果，待确认时返回 `409 outcome_unknown`。紧接着的 `return` 结束整个 HTTP 处理函数。
2. **两端发的是不同的消息 ID。** 它们可以有不同的回执，但如果 A 已占用 `sess_readme`，B 就无法再插入同一会话的 `run_claims` 行。B 返回错误，本事务中刚为 B 插入的回执也会撤销。这样就不会留下一笔“已登记但其实没拿到资格”的记录。

**停下来预测。** 假如删掉 `if prior` 分支，会怎样？数据库可以成功读回旧记录，外层 `err` 仍为 `nil`。程序便可能落到最后一行，再向设备发一次指令。另一个容易忽略的顺序是 `dispatchTurnHTTP` 在开启事务**之前**就调用了 `turnParams` 准备参数，所以下一节里组装附件出错会直接返回，连本轮占用都还没写。网络 RPC 则在提交**之后**，等待设备时数据库已经释放本次事务持有的锁。[回执重放](../../internal/server/operations.go#L83) · [派发前准备参数](../../internal/server/queue.go#L339)

## 5. 从设备连接一路追到 Codex 的原生会话

### 5.1 Go 怎样知道把哪些字段发给谁

选设备时用的是前面见过的 `row.ConnectorID`。已经选好设备后，Go 才组装给这台设备的参数。下面是 `sessionParams` 的实际代码。

```go
func sessionParams(row session) map[string]any {
    params := map[string]any{"sessionId": row.ID, "runtime": row.RuntimeType, "runtimeId": row.RuntimeID}
    if row.ExternalSessionID != nil {
        params["externalSessionId"] = *row.ExternalSessionID
    }
    return params
}
```

函数签名里的 `sessionParams` 是函数名。它接收一个名为 `row`、类型为 `session` 的变量，返回一个 `map[string]any`。这个 map 用字符串作键，值可以有不同类型。`:=` 创建变量 `params` 并用右边的 map 给它赋初值。`"runtimeId": row.RuntimeID` 左边是协议给字段取的名字，右边是从会话记录里读出的值。所以 `rti_work` 会随会话改变，字段名始终是 `runtimeId`。

**为什么先判断 `nil`，再写一个 `*`？** `ExternalSessionID` 的类型是 `*string`，表示它可以指向一个字符串，也可以没有值。可以用两行独立的 Go 代码看出取地址和解引用的关系。

```go
nativeID := "thread_42"
p := &nativeID         // 取地址，现在 p 指向这个字符串
originalThread := *p   // 读取这个地址指向的值，得到 "thread_42"
```

回到原函数，第四个键是否出现取决于指针的值。

| `row.ExternalSessionID` 的值 | 最后一步做了什么 | 返回的 map |
| --- | --- | --- |
| 指向 `"thread_42"` | 读取字符串并赋给 `params["externalSessionId"]` | 四个键，其中有原生对话 ID |
| `nil` | 跳过 `if` 的函数体 | 三个键，省略 `externalSessionId` |
| 指向空字符串 | 指针存在，因此仍执行赋值 | 四个键，原生 ID 字段值是 `""` |

没有值时直接解引用会触发 Go 的运行时 `panic`。而这个函数正常返回时，变化只发生在内存里的 map 上。它本身没有查数据库，也没有发送网络请求。[原函数](../../internal/server/runtime_live.go#L143)

调用者 `turnParams` 继续填入本次消息专属的字段。

```go
params := sessionParams(row)
params["content"], params["clientMessageId"] = input.Content, input.ClientID
```

第二行是多重赋值，把正文和本次发送 ID 分别填入对应的键。公共部分也供 `session.state` 等查询复用，所以公共函数只处理会话身份。`connectorId` 已用于选中 `peer`，它决定指令发往哪台设备。`params` 告诉选中的设备操作哪个实例、哪段对话。`turnParams` 还会按实际数据补充工作目录和附件。事务提交之后，单机直发示例的请求帧可以读成下面这样。[组装本次消息参数](../../internal/server/queue.go#L466)

```json
{
  "id": "rpc_example_7",
  "type": "request",
  "method": "session.send_message",
  "params": {
    "sessionId": "sess_readme",
    "runtime": "codex",
    "runtimeId": "rti_work",
    "externalSessionId": "thread_42",
    "content": "请读一下 README，用三句话概括启动步骤",
    "clientMessageId": "msg_readme_01"
  }
}
```

这里新出现的 `rpc_example_7` **只标识这一次远程调用**。Go 为每次 RPC 生成独立 ID，把等候回复的通道记在 `pending[id]` 里。Connector 回包时，Go 按回包的 ID 找到相应等待者。这样即使两个回复先后次序颠倒，也能送回各自的调用。例如查询状态和发送正文是两次 RPC，各有一个 RPC ID。用户重试同一次发送时，仍用原来的 `clientMessageId`。[RPC 的发送与应答匹配](../../internal/devicechannel/hub.go#L326)

<a id="connector"></a>

### 5.2 Python Connector 怎样选择 Runtime

Connector 收到方法名 `session.send_message` 时，先用 `runtimeId` 和 Runtime 类型解析出具体实例，再把这次请求交给统一的发送函数。下面几行就是 Go 和具体 Agent 之间的接口。

```python
parsed = TurnStartParams.parse(params)
result = await runtime.start_turn(
    parsed.session_id,
    parsed.external_session_id,
    parsed.content,
    parsed.selections,
    parsed.attachments,
    parsed.client_message_id,
    cwd=parsed.cwd,
)
return operation_result_payload(result)
```

#### 先分清两个输入

`runtime` 是上一级已经选好的执行实例对象，`params` 是上面 RPC 帧里的参数字典。前者提供可以调用的 `start_turn` 方法，后者提供这次调用所需的数据。`runtimeId` 没有出现在七个实参里，因为上一级已经用它和类型 `codex` 找到了 `rti_work`。此处继续使用的正是那个实例。[选择实例](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/runtime_rpc.py#L462) · [通用发送函数](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/runtime_turn_rpc.py#L65)

#### 第一行怎样把字典变成对象？

设备连接交给这一层的已经是 Python 字典。`parse` 按“启动一轮”的规则检查值、补上缺省值，还把网络字段名变成 Python 属性名。参数类在构造对象时这样读取三个字段。

```python
session_id=required_session_id(params),
external_session_id=optional_string(params.get("externalSessionId")),
content=required_content(params),
```

这三行位于 `return cls(...)` 里面。`parse` 是类方法，可以直接写 `TurnStartParams.parse(params)`。`cls` 代表当前类，`cls(...)` 构造一个新的参数对象。`params.get("externalSessionId")` 在键缺失时得到 `None`，因此这个可选字段可以单独处理。把上一节的示例帧送进来，就能逐项检查 `parsed`。

| `parsed` 上的属性 | 此刻的值 | 它的来源或用途 |
| --- | --- | --- |
| `session_id` | `"sess_readme"` | 必需的非空平台会话 ID |
| `external_session_id` | `"thread_42"` | 可选字符串。当前 Codex SDK 续聊路径要靠它定位 thread |
| `content` | `"请读一下 README，用三句话概括启动步骤"` | 必须是字符串。在 Python 的这项类型检查中，空字符串也能通过。Go HTTP 入口还会判断是否有正文或附件 |
| `selections` | `{}` | 空字典，表示请求没显式给出模型或权限选择 |
| `attachments` | `()` | 空元组，长度为零。若有附件，解析器核对文件 ID 并构造附件对象 |
| `client_message_id` | `"msg_readme_01"` | 平台为本次用户输入分配的身份 |
| `cwd` | `None` | 这份示例帧省略了工作目录。实际帧可以携带会话记录中的路径 |

**在这里故意删去 `sessionId`，接下来会发生什么？** `required_session_id` 会抛出 `ValueError`，本次调用直接离开这条正常执行路径。`parsed` 没有构造成功，下一行更不会启动 Codex。若只是删去 `externalSessionId`，通用解析可以得到 `None`。随后轮到具体 Runtime 检查自己启动这一轮所需的条件。这两种错误发生在不同层。[参数类](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/runtime_rpc_params.py#L405) · [各字段的解析规则](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/runtime_rpc_params.py#L123)

#### 七个实参和一个 `await`

`runtime.start_turn(...)` 前六项是**位置参数**，按方法签名从左到右对应，最后的 `cwd=parsed.cwd` 是**关键字参数**。左边指定形参名，右边从刚才的对象取值。如果把前两个位置写反，两个值仍是字符串，但平台会话 ID 和原生对话 ID 的用途已经颠倒。

`await` 使当前协程等到这个方法返回。在等待 I/O 时，事件循环可以处理别的工作。成功返回后才把值赋给 `result`，然后执行 `operation_result_payload(result)`。如果方法直接抛出异常，这次赋值和最后的 `return` 都走不到。要理解“等到哪一步”，现在先进入被调用的 Codex 实现，第 5.4 节再回到这一行看返回值。

<a id="codex-turn"></a>

### 5.3 Codex 怎样接着上次聊

真实源码在这里有一个分岔。Codex Runtime 先检查这段原生对话的写入该由谁处理。如果应交给已有桌面进程，就走本机进程间通信（IPC）。路由明确阻止写入时会返回相应结果。可以由 Connector 的回合控制器执行时，才进入下面展开的 SDK 路径。SDK 是给程序调用 Codex 的开发接口。[Codex Runtime 的分流位置](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/runtime.py#L973)

```python
result = await self.client.start_turn(
    CodexStartTurnRequest(
        thread_id=external_session_id,
        content=content,
        client_message_id=client_message_id,
        model=selected_model.model,
        effort=selected_model.effort,
        approval_policy=native_permission.approval_policy,
        approvals_reviewer=native_permission.approvals_reviewer,
        sandbox=native_permission.sandbox,
        attachments=codex_attachments,
    )
)
```

#### 先算里面的括号，再看外面的调用

按 Python 的求值顺序，先用 `CodexStartTurnRequest(...)` 构造变量 `request`，再执行 `result = await self.client.start_turn(request)`。第一步创建一个装有数据的 Python 对象，此刻还没有因为构造对象而发出启动指令。第二步才调用客户端。这里的 `self` 是当前 Codex 回合处理对象，`self.client` 是工作电脑上与 Codex 交互的客户端。手机上的客户端在这条链路的另一端。[请求对象定义](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/runtime_client.py#L43)

读 `content=content` 时，左边是请求对象的字段名，右边是当前函数里存着那句中文的变量。另外八个字段也可以用同样的方式追到来源。

| 构造请求时的字段 | 从哪里取值 | 在本轮起什么作用 |
| --- | --- | --- |
| `thread_id` | `external_session_id`，这里是 `thread_42` | 指定 Codex 原来的对话。多个 thread 可以共用一个工作目录 |
| `content` | 本次用户输入 | 告诉 Codex 本轮想让它做什么 |
| `client_message_id` | `msg_readme_01` | 把这次原生输入和平台上的发送对应起来 |
| `model` | `selected_model.model` | 模型目录中解析出的模型 ID |
| `effort` | `selected_model.effort` | 该模型所选的推理力度，只选择模型时它可以为 `None` |
| `approval_policy` | `native_permission.approval_policy` | 为本轮设定审批策略 |
| `approvals_reviewer` | `native_permission.approvals_reviewer` | 需要审批时，由谁审阅 |
| `sandbox` | `native_permission.sandbox` | 工具采用怎样的执行隔离，例如工作区写入模式 |
| `attachments` | `codex_attachments` | 已经为工作电脑准备好的本地附件集合 |

前三个字段中还没有 `turn_id`。在 `thread_42` 里继续问第二个问题时，thread 可以保持不变，用户消息要用新的 ID，而新回合的 ID 通常要等 Codex 启动之后才取得。`cwd` 虽然出现在上一层统一接口上，但本版 Codex 的已有会话入口使用 `_ = cwd`，通过原生 thread 找回上下文。[Codex 回合入口](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/actions.py#L66)

#### 用户只选了一个模式，为什么会传出好几个字段？

进入构造函数前，适配器会读取本次选择。若为空则尝试沿用会话缓存里的选择。模型目录里，选中一个模型可以只得到模型 ID，选中它下面的某个推理档位，可以同时得到模型 ID 和力度。遇到查不到的选择 ID，适配器返回选择无效的结果，启动调用走不到。[选择项到模型设置的转换](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/domain/selections.py#L81)

权限目录中的 `request_approval` 对应 `on-request`、`user` 和 `workspace-write`。先看 `sandbox`，它描述工具的执行边界。看 `approval_policy`，它描述审批策略。最后看 `approvals_reviewer`，它指定审阅者。目录中的 `auto_review` 可使用同样的策略和沙箱，但审阅者不同。构造对象时写入这些设置，具体的审批通知则要等执行中出现相应操作后才可能发出。[两种权限模式的原生配置](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/domain/catalogs.py#L41)

#### 让它“读 README”和给它“上传 README”有什么区别？

如果用户指的是工作区里的 README，正文就够了，`attachments` 可以为空。假设手机改为上传一张 `error.png`，平台附件原先只有文件 ID 等描述。适配器先调用 `materialize_codex_attachments`，按会话和文件 ID 下载附件、写到 Connector 本地目录，再把路径、名称和媒体类型放入 `codex_attachments`。底层客户端可以将图片转成 `localImage` 输入，普通文件则通过正文中的本地引用说明传递。某个附件的下载失败时，适配器记录提示并继续处理可交付的附件。不能从整轮启动成功反推出每个附件都下载成功。[附件落盘](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/attachments.py#L14) · [生成输入](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L1674)

#### `self.client.start_turn` 里发生了哪次真正的远程调用？

底层接口可用时，客户端先确认原生 thread 已加载，必要时恢复它。然后将 Python 请求转成 Codex 协议中的 `threadId`、`clientUserMessageId`、`input` 等字段，向 Codex app-server 调用 `turn/start`。如果明确收到 `thread_not_found`，它会强制恢复原 thread，再尝试启动一次。其他异常沿错误路径返回。底层接口不可用而请求可以用高层 SDK 表达时，客户端可以改用 `thread.turn(...)`。显式审批设置或附件需要底层支持时会报错。[客户端选择路径](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L597) · [恢复后尝试启动](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L931) · [原生参数映射](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L1646)

### 5.4 两层 `start_turn` 都叫 `result`，Go 最终能看到哪一份？

沿调用栈向外走。假设原生 Codex 给本轮分配了 `turn_7`，普通成功路径会经过下面四站。每一行只列这一步关心的字段。

| 回到哪一层 | 这里的返回值 | 这层代码接着做什么 |
| --- | --- | --- |
| `await self.client.start_turn(request)` | `CodexTurnResult`，例如 `turn_id="turn_7"` | 适配器取出原生回合 ID，和待确认的 `msg_readme_01` 关联，通常记录 `running` 状态 |
| `await runtime.start_turn(...)` | 通用 `RuntimeOperationResult`，内部结果可以含 `turnId`、`turn`、`externalSessionId` | 第 5.2 节的 Python 分派函数取得这个对象 |
| `return operation_result_payload(result)` | 普通成功示例可以是 `{"externalSessionId": "thread_42"}` | 转换函数递归过滤 `turn`、`turnId` 和 `turn_id`。普通成功且无额外状态时，字典里可以省略 `ok` |
| Connector 外层的 `_runtime_result` | 在结果字典补上 `runtime: codex`、`runtimeId: rti_work` | 设备通信层把结果作为此次 RPC 的应答发给 Go |

这里每个函数都可以有一个局部变量叫 `result`。它只是接住本层返回值的名字。尤其要注意，内部能取得 `turn_7`，并不意味着手机一定能从本次 HTTP 回执里读到这个字段。反过来，手机回执里的 `delivery` 也是由下一节的 Go 代码添加的。[内部启动结果](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/runtime_client.py#L114) · [通用结果打包](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/runtime_rpc_payloads.py#L92) · [过滤回合字段](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/runtime_rpc_payloads.py#L210) · [附加实例身份](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/runtime_rpc.py#L489)

**此刻 README 读完了吗？** 单从 `await` 已返回推不出来。启动操作拿到 `turn_id` 后，客户端可以启动事件流读取任务并返回，文本和工具活动随后继续产生。反过来，如果回合特别快，适配器也可能先观察到完成事件。源码专门检查这种情况，避免把已经结束的回合又标成 `running`。[启动后读取事件流](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L633) · [处理先到的结束事件](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/actions.py#L184)

<a id="reply"></a>

## 6. 为什么看到“已发送”之后，回答还会继续出现

### 6.1 第一个返回结果属于这次发送

手机还在等刚才的 HTTP POST 返回，此时工作电脑已经送回一份 RPC 回包。Go 接下来先把回包交给正确的等待者，再把结果写成手机能读的 HTTP 响应。

```go
result, err := callPeer(ctx, peer, method, params)
if err != nil {
    return nil, err
}
if !s.hub.Current(row.ConnectorID, peer) {
    return nil, errRuntimeReplaced
}
if !bindingOK(row, result) {
    return nil, errRuntimeReply
}
return result, nil
```

对照 `sessionRPC` 的三个检查，想象状态查询与发送正文正在d同一条设备连接上并发进行。

1. **这个回包该交给哪一个调用者？** `callPeer` 内部使用 `peer.Call`。设备先回哪个请求都可以，`peer.Resolve` 用本次 RPC ID 从该连接的 `pending` 中找等待者。超时、通信错误或结果解码失败，第一处 `return` 把错误传回派发函数。
2. **这个设备连接现在还有效吗？** `row.ConnectorID` 是设备身份，`peer` 代表发起这次调用时使用的连接。一台电脑重连后设备 ID 可以相同，但旧连接的迟到应答可能已经过时。`Current` 检查当前连接或租约是否仍然有效。
3. **返回的是哪个实例、哪个会话的结果？** `bindingOK` 核对回包中实际给出的非空标识。例如原目标是 `rti_work`，回包却写着 `rti_personal`，程序就报告错误。协议允许部分字段省略。对于 `sessionId`，实现还兼容返回平台 ID 或已绑定原生 ID 的情况。

只有这些检查通过，调用方才能拿到正常的 `result`。[设备通道匹配](../../internal/devicechannel/hub.go#L326) · [当前连接判断](../../internal/devicechannel/hub.go#L201) · [回包归属检查](../../internal/server/runtime_live.go#L168)

回到第 4 节，`dispatchTurnHTTP` 正在等待这个经过核对的结果。

```go
result, rpcErr := s.sessionRPC(ctx, row, peer, "session.send_message", params)
if rpcErr == nil && result["ok"] != false {
    result["delivery"], result["clientMessageId"] = "sent", input.ClientID
}
status, body := runResult(result, rpcErr)
s.finishTurn(ctx, row, input.ClientID, receipt, status, body, rpcErr)
c.JSON(status, body)
```

- `&&` 表示两项条件都要成立。先检查调用过程没有 RPC 错误，再检查设备的业务结果没有明确写 `ok: false`。为什么不写 `result["ok"] == true`？因为第 5.4 节的普通成功字典可能只给原生会话和实例信息。Go 读取 map 中缺失的键会得到 `nil`，它与布尔值 `false` 不相等，因此这条路径也能被识别为成功。
- 多重赋值把 `"sent"` 写入 `result["delivery"]`，把手机带来的 `msg_readme_01` 写回 `result["clientMessageId"]`。手机由此能找到页面上对应的那条待发送消息。
- `runResult` 返回 HTTP 状态码和正文。设备明确返回业务失败时可以得到 `409`。明确的远端 RPC 错误通常映射为 `502`。发送阶段的通信故障等无法确证结果的情况映射为 `503 outcome_unknown`。正常成功时，Go 在结果外面加一层 `ok`、`result`、`error`。
- `finishTurn` 尝试记录本次**派发**的处理结果，正常成功时把占用标为 `accepted`。此处的函数名特别容易误读。它在 HTTP 返回之前运行，而 Codex 此时可能刚开始读取 README。最后一行 `c.JSON` 才把 HTTP 响应写给手机。[HTTP 结果映射](../../internal/server/queue.go#L361) · [记录本次派发](../../internal/server/queue.go#L434)

这份手机端回执只展示与本次发送相关的关键字段。

```json
{
  "ok": true,
  "result": {"delivery": "sent", "clientMessageId": "msg_readme_01"},
  "error": null
}
```

假设五秒后 Codex 才发现 README 不存在，之前的 `sent` 依然成立，因为执行端已经收到了 `msg_readme_01`。同样的 HTTP `200` 也可能包着 `delivery: queued`，那只说明消息已进入队列。页面要决定该显示“已排队”“已发送”还是“本轮已结束”，需要分别读取队列结果、发送回执和执行进展。

### 6.2 同一条设备连接怎样区分“回包”和“新进展”？

设备可以沿同一条 WebSocket 发两类消息。`response` 帧回答一个已发出的 RPC，引向 `peer.Resolve(message)`。`notification` 帧是设备主动上报的变化，先进入通知队列，再交给 `applyNotification`。Connector 也可以用 HTTP 的 `/api/v2/connector/ingest` 上报通知。这些入口最终都需要根据通知方法决定该更新什么。[连接的读取循环](../../internal/server/ingress.go#L328) · [HTTP 摄取入口](../../internal/server/ingress.go#L111)

```go
case "session.turnEnded":
    return s.ingestTurnEnd(ctx, id, item)
// 中间还有其他方法，此处省略
case "timeline.itemUpsert", "timeline.sync":
    return s.ingestTimeline(ctx, id, item)
```

外层的 `switch item.Method` 读的是方法名。`ctx` 携带处理时限与取消信号。这里的 `id` 是已认证的 **Connector 设备 ID**，目标会话信息在通知参数里，Go 会结合两者找到对应记录。`item` 代表整份通知，一次 `timeline.sync` 可以装进好几个页面条目。Go 的 `case "a", "b"` 表示两种方法名都进同一分支。这里的 `return` 把处理结果交回通知入口。写给手机的 WebSocket 在另一处代码中。[按通知名分派](../../internal/server/ingress.go#L176) · [Codex 如何转换原生事件](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/notifications/projector.py#L61)

### 6.3 一条助手回复怎样从“半句话”变成“三个步骤”？

Timeline 是页面中有顺序的消息、工具活动等条目。`timeline.itemUpsert` 用于新增或更新稳定 ID 的一项，`timeline.sync` 可以合并多项，也可以按声明的范围替换快照。假设同一条助手回复先后有两次有效写入。表中的序号用来演示更新关系。

| 条目 ID | `orderSeq` | `revision` | `updatedSeq` | 手机看到的内容 |
| --- | ---: | ---: | ---: | --- |
| `reply_9` | 5 | 1 | 41 | 第 5 个位置出现“启动步骤如下……” |
| `reply_9` | 5 | 2 | 43 | 第 5 个位置的回复展开为完整的三步说明 |

三个数各回答一个问题。`orderSeq` 决定显示位置。`revision` 只数这一条内容的修订。`updatedSeq` 使用整个会话的变化序号，所以两次更新中间出现一条工具记录就可能隔开一个数。设备上报的来源版本也会用于判断过期数据，对外展示的 `revision` 则由 Go 根据实际接受的写入维护。[写入和版本处理](../../internal/server/timeline.go#L205) · [返回给前端的条目](../../internal/server/timeline.go#L382)

写入函数使用会话 ID 和条目 ID 寻找旧记录。

```go
err := tx.Omit("body").Where("session_id = ? AND id = ?", row.ID, next.ID).Take(&previous).Error
```

把问号代入本例就是同时匹配 `sess_readme` 和 `reply_9`。`&previous` 让数据库查询把结果填入这个变量。找到它后，代码能比较观察时间、来源版本、内容指纹和位置。旧版本到达或同样内容原样重报时可以直接跳过。接受了新修订才推进序号。普通增量更新保留旧条目的显示位置。所以前端合并时可以按 ID 找原项，用较新的修订更新它。

成功写库并且发生变化后，`s.streams.timelineChanged(row, wholeReset)` 唤醒会话订阅者。订阅处理程序再从已提交的数据库状态读取变化，构造 `timeline.item_created` 或 `timeline.item_updated`，沿手机自己的 WebSocket 写出。这个顺序意味着已推送的历史有持久化依据，断线时漏看的内容还有地方可查。[提交后通知](../../internal/server/timeline.go#L195) · [订阅端读取和写出](../../internal/server/streams.go#L496)

#### 工具记录已经 `done`，本轮怎么还在进行？

让 Codex “读 README 并总结”至少能分成读文件、组织回答两件事。工具条目先变成 `done`，而回答还可能继续增长。`session.turnEnded` 单独上报整轮的 `outcome`，接受 `completed`、`failed`、`cancelled`、`interrupted`。Go 在事务内核对绑定、给结束通知去重、更新最近结束的序号。在有接受或送达证据且回合没有冲突时还会释放本轮占用。提交后唤醒队列重新检查待发消息。回合失败且有待发消息时，队列可以暂停。[结束通知](../../internal/server/session_ingest.go#L252) · [释放占用和队列策略](../../internal/server/queue_worker.go#L233)

<a id="reconnect"></a>

### 6.4 手机断线十秒，重新打开时应该问谁、从哪里补？

假设手机刚应用了 `reply_9` 的第一版，记录下 `cursor = "seq:41"`。它随后切到后台，页面 WebSocket 断开。工作电脑的连接仍正常，Codex 继续执行，Go 已把之后的内容写入 MySQL。关闭页面连接本身不会触发 `session.interrupt`。

1. 手机拿新的会话票据，重新建立订阅。假设新连接收到的 `session.subscribed` 表示服务器当前已经到 `seq:45`。
2. 手机**保留断线前最后已应用的 `seq:41`**，发出 `GET /api/v2/sessions/sess_readme/events?after=seq:41`。若用新连接的 `45` 作起点，第 42 至 45 之间的空窗就被越过去了。回执中的 `clientMessageId` 在这一步也派不上用场，它标识的是用户发送，无法说明手机读到了哪里。
3. Go 在一次一致性读取中查变化。正常增量路径会查询 `updated_seq > 41` 的条目，附上 `nextCursor`。即便 `reply_9` 在断线期间从第 1 版连续改到第 4 版，补读也可以直接给出第 4 版。客户端用稳定 ID 和修订号合并，与新订阅期间实时到达的更新去重，应用成功后再保存进度。
4. 如果旧游标已经无法安全补齐，客户端读 `GET /api/v2/sessions/sess_readme/snapshot`，根据当前快照重建视图。快照包含最近一页 Timeline 及其 `hasMore`，更早的历史仍可以分页读取。[订阅确认](../../internal/server/streams.go#L496) · [按 updated_seq 补读](../../internal/server/timeline.go#L389) · [会话快照](../../internal/server/streams.go#L423)

`recoverSession` 中的这项判断可以直接代入手机的游标。

```go
if after > row.Sequence || after < row.ResetSeq {
    result.SnapshotRequired = true
    return nil
}
```

`after` 是手机报告的进度，`row.Sequence` 是服务器当前进度，`row.ResetSeq` 是上一次要求旧视图重建时划定的位置。`||` 表示任一条件成立即可。手机的进度超前，或者手机仍停在重置位置之前，用当前数据库里的增量就可能拼出错误的页面。变更量或响应体积过大也会进入快照路径。这里的 `return nil` 表示数据库回调正常结束，业务答案已放在 `SnapshotRequired` 里，客户端读到这个字段就知道下一步该做什么。[恢复判定](../../internal/server/streams.go#L329)

<a id="practice"></a>

## 7. 用一次“回执丢了”的实验读懂整条链路

这个练习只需要读现有测试。打开 `TestMySQLQueueAndUnknownDelivery`，搜索 `lost-ack`。测试先让设备收到发送请求并记下消息 ID，然后故意不发回 RPC 响应。用手遮住右边两列，先预测每一步会发生什么，再对照断言。[集成测试](../../internal/server/workflows_integration_test.go#L77)

| 发生的事 | 手机收到什么 | 为什么 |
| --- | --- | --- |
| 第一次提交，设备接到消息，Go 没等到本次发送的回执 | `503 outcome_unknown` | Go 已派发但缺少确证。把它当成失败然后重新执行，可能会让任务做两遍。 |
| 马上用同一 ID 和同一内容再提交，Timeline 还没出现这条消息 | `409 outcome_unknown` | 已有待确认回执。Go 查询原操作，没有足够证据确认送达，保留未知结果。 |
| 设备上报一条带有原 `source.clientMessageId` 的 Timeline 条目，再次提交相同请求 | `200`，`delivery: sent` | 该会话已有匹配这次发送的历史证据。Go 可以补全回执。 |

读下面五行时，请先找出测试在哪一行从扮演设备切换为扮演手机。

```go
item["role"] = "user"
item["source"].(map[string]any)["clientMessageId"] = "lost-ack"
a.ingest(t, dev, withItem("ss-queue", item))
reply := a.json("POST", base+"/messages", owner, lost)
reply.expect(t, 200, nil)
```

第一行把测试条目标为用户消息。第二行的 `.(map[string]any)` 是 Go 的类型断言。测试知道 `source` 装的是一个 map，取出它，再填上原来的发送 ID。第三行模拟的是**设备**上报。第四行才扮演**用户**，用先前的请求重查。第五行是测试断言。关键证据在同一会话未删除条目的 `source.clientMessageId` 中，随后测试还核对 `delivery` 确实为 `sent`。如果只上报一条文字相同但缺少这个 ID 的回复，Go 就不能依靠正文把它认作原发送的证据。[恢复测试中的证据写入](../../internal/server/workflows_integration_test.go#L160) · [查证条件](../../internal/server/queue.go#L295)

| 把实验改一个条件 | 先预测，再对照源码 |
| --- | --- |
| 保留 ID，把正文改成“修改启动脚本” | 指纹发生变化，返回 `409 operation_conflict`。这与“同一内容、结果未知”的 `409` 有不同的错误码。 |
| 保留正文，把 ID 换成新的 | 它成为另一笔发送，仍然要经过运行占用或排队检查。不能借新 ID 查证老消息。 |
| 已经得到 `delivery: sent`，工具随后报告找不到 README | 送达已确认，执行仍然可以失败。看这轮的状态和内容判断任务结局。 |

**另做一道断线题。** 一个页面全程在线，另一个页面在收到同一条半成品回复后断开。断线期间工具记录和回复都更新了。怎样证明恢复成功？先比两端每个条目的 ID、顺序、修订、状态和内容，再写入一条新的变化，验证重新订阅的页面仍能实时收到。工作区的 `demoReconnect` 正是这样同时验证“补齐空窗”和“继续接收后续更新”。[断线恢复的可读测试](../../internal/server/recovery_demo_test.go#L108)

想看主线在真实设备上的样子，可对照工作区的 Codex 回放。那个案例实际执行了读 README、写入并读回报告，记录中有一条用户消息、一条执行说明、两条工具记录和一条最终回复。把它和上面的受控测试对照，一个展示正常执行产生哪些证据，一个展示丢掉其中一种证据后平台怎样处理。[真实任务回放与实验说明](../backend/recovery-demo.md)

<a id="interview"></a>

## 8. 面试重点与参考回答

### 1. 用一分钟讲清楚一次已有会话的续聊

手机把平台会话 ID 放在 URL 中，把正文和本次消息 ID 放在请求体中。Go 验证用户和会话归属，查已有回执，再检查设备状态、能力和队列。可以直发时，它用 MySQL 事务登记回执并占用本轮执行，然后通过设备 WebSocket 调用 `session.send_message`。Connector 找到对应 Runtime，Codex 用原生 thread ID 开始新一轮。HTTP 返回发送结果。后续文本和工具活动由 Connector 上报，Go 保存 Timeline 并推给手机。

### 2. 为什么同一条链路既有平台会话 ID，又有原生会话 ID？

平台会话 ID 供 Go 统一处理用户权限、历史和页面路由。原生会话 ID 让具体 Agent 找回自己的上下文。一台电脑有多个实例，一个目录里也能有多段对话，所以 Go 先用设备与 Runtime 实例定位执行方，再把原生 ID 交给它。能指出代码里的 `thread_id=external_session_id`，就把这层映射讲实了。

### 3. 为什么一次消息需要 `clientMessageId`，RPC 又要生成自己的 ID？

`clientMessageId` 的生命周期跨 HTTP 重试，用来标识同一次用户发送。`rpc_…` 的生命周期是单次远程调用，用来把某个回包交给等待它的调用者。一次用户发送还可能产生查询状态、查询能力、发送正文等多个 RPC。原生 `turnId` 则用于关联设备上实际开始的那一轮执行。

### 4. 两台手机同时发消息，为什么只检查一次“空闲”还不够？

两个请求可能同时读到空闲。Go 在事务内锁会话行，复查策略，并通过 `run_claims.session_id` 主键限制同一会话的当前占用。`operation_receipts` 的复合主键另行约束相同消息的重复登记。拿到资格并完成提交的请求才会派发。

### 5. 能保证 Agent 在任何故障下都恰好执行一次吗？

服务端先持久化发送身份、限制并发派发，并在已知操作重试时查回执或查 Timeline。数据库提交和远端执行之间仍有网络边界。缺少远端证据时系统保留 `outcome_unknown`。面试时用第 7 节的三个状态码解释这个边界，比承诺所有故障下都能知道执行结果更准确。

### 6. 同样是超时，什么时候会看到 `504`，什么时候是 `503 outcome_unknown`？

先问超时发生在哪一步。查询 `session.state` 时超时，Go 仍处于派发前检查，超时可以映射成 `504`。真正调用发送动作后遇到传输超时，远端可能已经执行，Go 用 `503 outcome_unknown` 表示缺少确认。排查时要同时看阶段、错误码以及是否已有发送记录。[派发前错误映射](../../internal/server/runtime_live.go#L127) · [发送后的错误映射](../../internal/server/queue.go#L370)

### 7. 手机先收到 HTTP 200，页面应该显示“任务完成”吗？

先读 `delivery`。`queued` 可以显示“已排队”，`sent` 可以显示“已发送”。运行、等待审批、工具结束和整个回合结束，各有不同的事件或状态。显示“任务完成”需要本轮执行结果支持。

### 8. 页面断线后，怎样既能接着看，又避免对话里出现两条相同的回复？

保存最后应用的事件游标，重新订阅后从旧游标补读，必要时取快照。合并时按 Timeline 条目 ID 找原项，再用修订号识别更新。这里恢复的是展示进度。给 Agent 再发一次正文会产生另一种业务动作。

### 9. 从 `runtime.start_turn` 到 `self.client.start_turn`，中间翻译了什么？

前一个方法面向不同 Agent，接收平台与原生会话 ID、正文、选项、附件等。进入 Codex 的 SDK 路径后，适配器把原生会话 ID 变成 `thread_id`，把选项变成具体模型与权限，将附件准备到设备本地，构造 `CodexStartTurnRequest` 给后一个方法。底层返回 `CodexTurnResult`，适配器再包装成通用 `RuntimeOperationResult`。两个 `await` 对应各自方法的返回，执行进展继续走事件流。

### 10. 抓到的回包里有 `externalSessionId`，但没有 `turnId` 或 `delivery`，该查哪里？

沿途看三次数据形状。适配器内部可以拿到 `turnId`，Connector 的 `operation_result_payload` 会过滤回合内部字段。Connector 外层会补上 Runtime 类型和实例 ID。成功直发的 `delivery` 和 `clientMessageId` 最后由 Go 添加。先确认观察的是哪一层的回包，才知道哪些字段理应出现。

**合上文档后的验收题。** 把 `sess_readme`、`conn_laptop`、`rti_work`、`thread_42`、`msg_readme_01` 写在纸上。沿时序图指出每个值第一次在哪里被使用，再回答三个问题。哪条记录说明已经争到派发资格，哪份回执说明已经送达，哪个通知报告整轮已经结束？能分别说出 `run_claims`、`delivery` 和 `session.turnEnded` 在这里承担什么职责，就掌握了本课的主线。

<a id="section-answers"></a>

## 逐节面试速答

**按正文顺序复述**

| 原讲义小节 | 面试时可以直接说 |
| --- | --- |
| 1. 先认识参与续聊的几个角色 | 手机提交问题，Go 查权限、记回执并联系设备，工作电脑上的 Connector 把问题交给 Codex，再把执行进展报回平台。 |
| 2. 一条消息为什么需要好几个 ID | 平台用会话 ID 找聊天记录，用设备和 Runtime 实例 ID 找执行方，用原生 thread ID 续上旧对话，再用消息 ID 认出这一次发送。 |
| 3. 手机提交请求，Go 怎样判断能不能发 | 收到一笔新发送时，Go 先确认用户能控制这段会话，再根据设备的当前状态、能力和排队策略决定怎么处理。 |
| 3.1 看懂一个完整请求 | 这条 POST 请求用 URL 指定会话，用令牌说明是谁在发，用请求体携带正文和消息编号，其中 `queue: "never"` 表示忙时直接告诉我。 |
| 3.2 身份、归属、接管是三次不同的判断 | 用户令牌确认“我是谁”，会话归属确认“这是我的聊天”，接管状态决定“我现在能否通过手机控制它”。 |
| 3.3 为什么按钮可点，后端还要重新问设备 | 按钮显示的是页面上次看到的状态，点击时 Go 还要问设备，因为这段会话可能刚开始另一轮任务。 |
| 4. Go 为什么要先写 MySQL，再通过网络发送 | Go 先在数据库登记本次发送，拿到派发资格并提交事务后才联系设备，这样手机重试时可以查到上一次的记录。 |
| 4.1 一个事务回调，两个不同的 `err` | 回调里的 `err` 说明登记有没有出错，外层的 `err` 还包括事务提交结果，只有整个事务成功且这是新操作才会发送。 |
| 4.2 两个设备同时发送时，数据库凭什么选出一个 | 回执表按“会话和消息编号”拦住同一发送的重复提交，占用表按会话限制同一时刻谁能启动下一轮。 |
| 5. 从设备连接一路追到 Codex 的原生会话 | Go 找到持有设备连接的 Connector，Connector 找到指定 Runtime，这个实例再按原生 thread ID 把问题送进原对话。 |
| 5.1 Go 怎样知道把哪些字段发给谁 | Go 从已验证的会话记录取得设备、实例和原生对话编号，再把本次正文、消息编号及需要的附件引用交给对应设备连接。 |
| 5.2 Python Connector 怎样选择 Runtime | Connector 先按类型和实例 ID 找到具体执行器，再解析本次请求，调用该实例的统一入口 `start_turn`。 |
| 先分清两个输入 | `runtime` 是接下来要干活的执行器对象，`params` 是这一次交给它的任务数据。 |
| 第一行怎样把字典变成对象？ | `TurnStartParams.parse` 把网络字典检查并整理成参数对象，缺少必需的会话 ID 时会在启动 Codex 之前报错。 |
| 七个实参和一个 `await` | 前六个参数按顺序传入，工作目录用 `cwd` 指名传入，`await` 等到启动方法返回就能继续处理回执。 |
| 5.3 Codex 怎样接着上次聊 | Codex 用 `externalSessionId` 找回原来的 thread，再按写入归属选择由桌面进程或本地 SDK 在这段对话里启动新一轮。 |
| 先算里面的括号，再看外面的调用 | 内层括号创建装有 thread、正文和选项的请求对象，外层 `self.client.start_turn` 才把这份请求交给本机 Codex 客户端。 |
| 用户只选了一个模式，为什么会传出好几个字段？ | 一个权限模式同时回答“何时问、由谁批、工具能访问哪里”，因此要翻译成审批策略、审阅者和沙箱三个原生字段。 |
| 让它“读 README”和给它“上传 README”有什么区别？ | 让 Codex 读项目里的 README 可以只发正文，手机上传的 README 则要先由 Connector 下载到本机，再把本地文件引用交给 Codex。 |
| `self.client.start_turn` 里发生了哪次真正的远程调用？ | 在底层 SDK 路径中，客户端先确认原 thread 已加载或将它恢复，再向本机 Codex app-server 调用 `turn/start`。 |
| 5.4 两层 `start_turn` 都叫 `result`，Go 最终能看到哪一份？ | 内层客户端可以拿到原生回合 ID，适配器把结果包装为平台格式，Connector 过滤内部回合字段、补上实例身份后才回给 Go。 |
| 6. 为什么看到“已发送”之后，回答还会继续出现 | 发送回执回答“设备收到了吗”，后续的会话事件才告诉手机 Codex 正在做什么、最后怎样结束。 |
| 6.1 第一个返回结果属于这次发送 | Go 确认回包来自当前设备连接并核对其中提供的会话和实例标识，成功直发后才把 `delivery: sent` 和原消息编号回给手机。 |
| 6.2 同一条设备连接怎样区分“回包”和“新进展”？ | 同一条设备连接上，`response` 按 RPC 编号交给正在等答复的人，`notification` 则按方法名交给时间线或回合状态处理逻辑。 |
| 6.3 一条助手回复怎样从“半句话”变成“三个步骤”？ | 半句和完整回复沿用同一个条目 ID，Go 保存较新的修订，手机就能在原位置补全那一行。 |
| 工具记录已经 `done`，本轮怎么还在进行？ | 读文件的工具显示 `done` 时，Codex 可能还在写总结，整轮结局要看 `session.turnEnded` 报告的结果。 |
| 6.4 手机断线十秒，重新打开时应该问谁、从哪里补？ | 手机重新拿票订阅，用断线前最后已应用的游标补读漏掉的变化，服务端要求快照时就用快照重建页面。 |
| 7. 用一次“回执丢了”的实验读懂整条链路 | 丢回包实验里手机用同一编号提交三次，Go 从超时、仍待确认到凭历史证据确认送达，设备侧只记录到一次派发。 |

**课末面试题**

| 原讲义小节 | 面试时可以直接说 |
| --- | --- |
| 8. 面试重点与参考回答 | 我会分别指出允许派发的数据库记录、设备确认送达的回执和整轮结束的通知，因为这三处能证明的事情各不相同。 |
| 1. 用一分钟讲清楚一次已有会话的续聊 | 手机选中旧会话发问，Go 取得派发资格后转给工作电脑，Codex 在原 thread 开新回合，手机随后从时间线看到工具活动和回答。 |
| 2. 为什么同一条链路既有平台会话 ID，又有原生会话 ID？ | 平台会话 ID 供 Go 查归属和历史，原生会话 ID 供 Codex 找回自己的对话上下文。 |
| 3. 为什么一次消息需要 `clientMessageId`，RPC 又要生成自己的 ID？ | `clientMessageId` 在同一次用户发送的多次重试之间保持不变，RPC 编号只用来匹配一次设备调用的回包。 |
| 4. 两台手机同时发消息，为什么只检查一次“空闲”还不够？ | 两台手机可以同时读到空闲，所以 Go 还要在事务中锁住会话，并用唯一的会话占用记录决定谁先发。 |
| 5. 能保证 Agent 在任何故障下都恰好执行一次吗？ | 设备可能已经执行而回包丢失，因此系统会保留未知结果、按原编号查证，无法承诺所有故障下远端都恰好执行一次。 |
| 6. 同样是超时，什么时候会看到 `504`，什么时候是 `503 outcome_unknown`？ | 派发前查询设备状态超时可以返回 504，发送 RPC 已发出却等不到确认则返回 `503 outcome_unknown`。 |
| 7. 手机先收到 HTTP 200，页面应该显示“任务完成”吗？ | HTTP 200 时要读 `delivery` 区分排队和送达，只有本轮的结束结果才能支持页面显示任务成功。 |
| 8. 页面断线后，怎样既能接着看，又避免对话里出现两条相同的回复？ | 手机从最后已应用的游标补读，并按条目 ID 和修订更新原行，这样重连后能接上内容也不会多出一条相同的回复。 |
| 9. 从 `runtime.start_turn` 到 `self.client.start_turn`，中间翻译了什么？ | 平台的 `start_turn` 接收通用参数，Codex 适配器再把它们翻译成原生 thread、模型、权限和本机附件，交给客户端启动。 |
| 10. 抓到的回包里有 `externalSessionId`，但没有 `turnId` 或 `delivery`，该查哪里？ | 我会先看抓到的是哪一层的回包，因为 Connector 会过滤内部的 `turnId`，而 `delivery` 要到 Go 生成手机回执时才加上。 |
