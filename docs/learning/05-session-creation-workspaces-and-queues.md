# 第五课 · 新建会话、工作区与队列

你在手机上选择工作电脑上的一个项目，点“新建会话”，输入 **“读 README，总结启动步骤”**。Codex 还在读，你又想到一句 **“另外整理 Windows 的常见报错”**，希望它做完第一件再做第二件。

跟完这个例子，要能指出三行不同的代码：**哪一行确定 Agent 在哪个目录工作，哪一行拿到新对话的原生 ID，哪一行才真的把排队的第二句话送给设备。** 第一课从已有对话开始，这一课补上它的前半段，再接到第三课学过的派发回执。

## 1. 先把两次点击放到图上

```text
第一次，新建并发送：
手机选项目 → Go 查设备和工作目录 → Go 分配平台会话 ID
           → Connector 请 Codex 创建 thread → 取得 thread ID → 启动首轮
           → Go 把平台会话和原生 thread 对上

第二次，忙时选择排队：
手机在同一会话发送 → Go 写入 MySQL 会话队列 → 手机看到 queued
           → 后台发现设备空闲 → 事务内取得派发资格 → 向设备发消息
           → 设备确认接收 → Go 移除已派发队列项
```

第一行画的是 Codex 直接创建路径。项目还支持另一条路径：**先准备工作区，把可选配置展示给用户，再按用户看过的版本创建**。第 4 节单独跟这条路径，不能假定所有 Runtime 都支持它。

| 在例子中会用到的值 | 谁使用它 | 它回答的问题 |
| --- | --- | --- |
| `proj_demo` 与 `/repo` | Go 根据项目记录找到设备侧目录 | 在哪个项目、哪个目录读 README？ |
| `conn_work` 与 `rti_work` | Go 选设备和已配置的 Runtime 实例 | 交给哪台电脑上的哪个执行器？ |
| `sess_new` | 平台使用的会话 ID | 这段聊天在手机和 Go 里叫什么？ |
| `thread_new` | Codex 返回的原生对话 ID | 下次怎样接着同一段 Codex 对话聊？ |
| `msg_first`、`msg_second` | 手机、Go 和设备关联发送操作 | 这是第一次点击，还是第二次点击？ |
| `qmsg_…` | Go 管理已入队的条目 | 暂停期间想编辑、移动或删除队列里的哪一项？ |

这些值是讲解用的示例。比如一个项目可以建立两段不同的会话，它们共享 `/repo`，却各有自己的 thread。看到“目录相同”还不能判断是同一段聊天。

## 2. 工作区到底是什么？Go 从哪儿拿到 cwd？

`cwd` 是 current working directory，当前工作目录。假设 Agent 在 `/repo` 中执行相对路径操作 `README.md`，它要找的是工作电脑上的 `/repo/README.md`。换成 `/repo/docs`，同一串字符就指向另一个文件。

项目记录里有 `workspacePath`。创建项目时，Go 校验绝对路径并核对设备归属。选已有项目新建会话时，Go 可以从已经登记的项目中取回路径。

```go
input.Name = strings.TrimSpace(input.Name)
workspace, hash, ok := workspaceIdentity(input.Path)
if !ok || !projectNameOK(input.Name) || input.ConnectorID == "" {
    fail(c, 422, "name, connectorId and absolute workspacePath are required")
    return
}
// ……中间代码省略
err := db.Transaction(func(tx *gorm.DB) error {
    var d device
    if err := ownedDevice(tx, input.ConnectorID, owner).Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).Take(&d).Error; err != nil {
        return err
    }
    var err error
    p, err = ensureProject(tx, owner, d.ID, workspace, hash, input.Name, input.Manual)
    return err
```

[登记项目和设备目录](../../internal/server/projects.go#L201)


第一段把 `input.Path` 交给 `workspaceIdentity` 处理，`ok` 表示路径是否合法；第二段用当前登录用户 `owner` 查设备，成功后才将设备和工作区传给 `ensureProject`。这条请求在 Go 中登记工作区身份。文件实际是否存在、能否打开，需要设备端执行时验证。

下面这个示例 HTTP 请求走 Codex 的直接创建入口：

```http
POST /api/v2/sessions/create-and-start
Content-Type: application/json

{
  "connectorId": "conn_work",
  "runtime": "codex",
  "runtimeId": "rti_work",
  "projectId": "proj_demo",
  "clientMessageId": "msg_first",
  "content": "读 README，总结启动步骤"
}
```

注意请求没带 `cwd`。服务端有来源可以查：

```go
err = ownedProjects(db, owner).Take(&p, "projects.id = ? AND connector_id = ?", projectID, connector).Error
if !s.resourceResult(c, err, "project") {
    return
}
if provided := jsonText(input["cwd"]); provided != "" && provided != p.WorkspacePath {
    fail(c, 422, "cwd must match the project")
    return
}
```

[创建时的项目查询与目录核对](../../internal/server/legacy_creation.go#L44)


`projectID` 和 `connector` 一起进入查询，再受 `ownedProjects(db, owner)` 的当前用户范围限制。`Take(&p)` 把项目读到 `p`，此后 `p.WorkspacePath` 就是例子中的 `/repo`。下一行的 `if provided := ...; ...` 分两步读：先从请求里取可选 `cwd`，再判断“给了路径，而且和登记路径不同”。如果手机额外填入 `/other`，接口直接返回 422。到这里还没有向 Codex 要 thread。

## 3. 直接新建：从没有 thread，到首轮真正启动

### 3.1 Go 先创建哪一行数据库记录？

```go
scope := "legacy-create|" + owner + "|" + connector + "|" + id
var receipt operationReceipt
var prior bool
err = db.Transaction(func(tx *gorm.DB) error {
    var err error
    receipt, prior, err = takeOperation(tx, scope, clientID, input)
    return err
})
// ……中间代码省略
if prior {
    sendOperationReply(c, receipt)
    return
}
```

[先登记创建操作](../../internal/server/legacy_creation.go#L93)

```go
row, err := s.createPlatformSession(db, connector, runtimeType, instance, owner, p.ID, randomToken("sess_", 16), title, "")
if !s.resourceResult(c, err, "session") {
    return
}
// ……中间代码省略
params := sessionParams(row)
params["cwd"], params["content"], params["clientMessageId"] = p.WorkspacePath, content, clientID
// ……中间代码省略
result, err := s.deviceRPC(ctx, connector, "session.create", params, 60*time.Second)
```

[生成平台会话，随后发设备 RPC](../../internal/server/legacy_creation.go#L124)


顺着两个片段走：

1. `takeOperation` 用创建作用域、`clientID` 和本次输入登记回执。`prior` 表示操作此前已登记。同一次新建请求重提时，`sendOperationReply` 返回已有结果或待确认状态，紧接的 `return` 阻止它继续创建。客户端要保留自己的 `clientMessageId`。
2. 在核对设备在线、Runtime 实例匹配并且运行后，`randomToken("sess_", 16)` 生成平台使用的会话 ID。`createPlatformSession(..., title, "")` 最后传入空字符串：此刻尚未取得原生 ID。
3. `sessionParams(row)` 准备会话和 Runtime 的字段；下一行把目录、首条正文和消息编号加入字典。把值代入，设备即将收到“在 `/repo` 中，为 `sess_new` 创建对话，第一条消息叫 `msg_first`”。
4. 最后一行才通过 `session.create` 调设备。这里等待的是本次创建 RPC 的应答，超时参数为 60 秒。用户最终看到的摘要仍需经过后续执行和 Timeline 上报。

再打开 `createPlatformSession` 看两个细节：

```go
now := clock()
row := session{ID: id, ConnectorID: connector, UserID: owner, ProjectID: &p.ID, RuntimeType: runtime, RuntimeID: instance,
    Cwd: &p.WorkspacePath, Takeover: external == "", SourceAvailability: "available", Sequence: 1, MetaSeq: 1, CreatedAt: now, UpdatedAt: now}
// ……中间代码省略
if external != "" {
    row.ExternalSessionID = &external
    key := digest(external)
    row.ExternalKey = &key
}
err = db.Transaction(func(tx *gorm.DB) error {
    if err := tx.Create(&row).Error; err != nil {
        return err
```

[平台记录里哪些字段一开始就有](../../internal/server/workflows.go#L455)


`Cwd: &p.WorkspacePath` 保存项目目录，`Takeover: external == ""` 在这条新建路径上算出 `true`；平台主动新建的这段会话从创建时就开启接管。只有 `external != ""` 才填 `ExternalSessionID`，本例跳过。`tx.Create(&row)` 才是把平台会话写进数据库的动作。**这时可以有 `sess_new`，但还没有 `thread_new`。** 已有原生会话的导入路径另有入口，不能把这个默认接管规则套到所有旧会话。

### 3.2 Python 在哪一行拿到原生 ID？

Connector 把 RPC 参数解析成 `parsed`，再调用 `runtime.create_and_start_session(...)`。接口保留 `session_id`、`cwd`、`content` 和 `client_message_id` 的对应关系。[设备端分派函数](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/runtime_turn_rpc.py#L24)

在普通 Codex 创建路径里，先把模型与权限选择翻译成原生配置，再运行：

```python
result = await self.client.start_thread(
    CodexStartThreadRequest(
        cwd=cwd,
        model=selected_model.model,
        approval_policy=native_permission.approval_policy,
        approvals_reviewer=native_permission.approvals_reviewer,
        sandbox=native_permission.sandbox,
        ephemeral=False,
    )
)
thread_id = result.thread_id
if thread_id is None:
    return RuntimeOperationResult(
        ok=False,
        code="codex_thread_start_failed",
        message="Codex thread/start did not return a thread id",
        result={"thread": dict(result.payload)},
    )
```

[Codex 请求新 thread 并返回编号](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/session_start.py#L96)


- `CodexStartThreadRequest(...)` 组装“开一段对话”的参数。`cwd=cwd` 左边是参数名，右边是刚从平台得到的目录变量；模型、审批策略、沙箱等也传给本机 Codex。
- `await self.client.start_thread(...)` 才发起创建，并等待原生端响应。
- **`thread_id = result.thread_id` 是本课第一个关键位置。** 例子中这里才拿到 `thread_new`。Go 分配的 `sess_new` 此前已存在，两个编号由两个系统产生。
- 如果没拿到 `thread_id`，代码返回 `codex_thread_start_failed`。后面的启动首轮拿不到目标，自然不会执行。

```python
await self.host.session_meta_upsert(
    session_id=session_id,
    runtime="codex",
    external_session_id=thread_id,
    title=title,
    cwd=cwd,
    metadata={"source": "codex.thread/start"},
)
# ……中间代码省略
turn_result = await self.turn_actions.start_turn(
    session_id=session_id,
    external_session_id=thread_id,
    content=content,
    attachments=attachments,
    client_message_id=client_message_id,
)
```

[先上报原生身份，再提交第一条消息](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/session_start.py#L114)


第一段 `host.session_meta_upsert` 把 `sess_new` 和 `thread_new` 一起上报给平台。第二段 `turn_actions.start_turn` 将原生 ID、首条正文和 `msg_first` 传入回合控制器。中间源码还设置初始状态、处理可选的目标创建；这里跟的是普通文本分支。**创建对话和启动一轮是两次独立操作**：先有地方保存这段聊天，才有目标可以接收第一句话。

### 3.3 回到 Go，怎样完成绑定？续聊又省掉了什么？

```go
value := result
if state := objectValue(value["state"]); state != nil {
    value = state
}
external := jsonText(value["externalSessionId"])
if external == "" || len(external) > 384 {
    return
}
_, _ = s.mutateSession(ctx, row.UserID, row.ID, func(_ *gorm.DB, current *session) (map[string]any, error) {
    if current.ExternalSessionID != nil {
        return nil, nil
    }
    return map[string]any{"external_session_id": external, "external_key": digest(external)}, nil
})
```

[从创建结果提取并保存原生 ID](../../internal/server/workflows.go#L483)


`value` 先指向整个回包；若有嵌套的 `state`，就从里面读。`external := jsonText(value["externalSessionId"])` 取出原生编号。空值或过长值会被忽略。`current.ExternalSessionID != nil` 检查平台是否已绑定，若已有值就保持原值；否则写入 `external_session_id` 及其用于查询的摘要。设备的元数据上报和创建回包都能携带绑定信息，这段逻辑允许绑定已由前一步建立。

| 用户动作 | 平台已经有什么 | 送往设备的关键动作 |
| --- | --- | --- |
| 首次新建，普通 Codex 路径 | 一个项目和运行实例，需要产生平台会话与原生 thread 的关联 | `session.create → start_thread → start_turn` |
| 第一课的已有会话续聊 | 已保存 `sessionId` 和 `externalSessionId` | `session.send_message → start_turn`，复用原 thread |

**思考：创建 RPC 超时，数据库里会不会已经有会话？** 会。看 Go 的返回字段，`platformSessionCreated: true`、`resultUnknown: true` 和平台 `sessionId` 可以同时出现。先按已有会话和原操作查证；换消息 ID 再点新建可能产生第二段对话。[超时分支与绑定调用](../../internal/server/legacy_creation.go#L143)

## 4. 有些 Runtime 为什么要多一步“准备工作区”？

设想某个 Agent 的模型和权限选项取决于工作目录。手机必须先知道该项目有哪些选项，才能展示给用户。这个流程里，**用户查看选项**和**按这些选项提交创建**中间可能隔十秒，配置也可能已经改变。

| 阶段 | 手机入口 | 设备收到什么 | 读结果时看哪个字段 |
| --- | --- | --- | --- |
| 准备 | `POST /api/v2/runtime-workflows/preparations` | `workspace.prepare` | 准备编号、`state.phase`、`state.revision` |
| 创建 | `POST /api/v2/runtime-workflows/creations` | 先 `workspace.preparation.reserve`，成功后 `session.creation.begin` | 是否预留成功、是否创建平台会话、首条消息是否被接收 |
| 查进度 | `GET /api/v2/runtime-workflows/creation/{createOperationId}` | 通常查 `session.creation.get` | 当前阶段、版本及结果；设备不可查时有返回已存状态的分支 |

这条流程要设备支持 `runtime.workspace.prepare`。下面 Go 集成测试的设备是可控制的测试替身；Python 设备侧用 ACP 实现解释版本校验。第 3 节的 Codex 直建有自己的设备测试，三者的调用顺序不能强行拼成一个流程。

### 4.1 准备：先把目录和选项交给设备核对

```go
id := "prep_" + encodedFingerprint([]string{owner, input.ClientPreparationID})[:40]
var prior workflowRecord
err := db.Where("user_id = ? AND id = ? AND kind = 'preparation'", owner, id).Take(&prior).Error
fp := encodedFingerprint(input)
if err == nil {
    if prior.Fingerprint != fp {
        fail(c, 409, "preparation ID is bound to another request")
        return
    }
    c.JSON(202, workflowView(prior))
    return
// ……中间代码省略
result, err := s.workflowRPC(ctx, row, "workspace.prepare", map[string]any{"preparationId": id, "clientPreparationId": input.ClientPreparationID, "cwd": p.WorkspacePath, "projectId": p.ID})
if err == nil {
    err = s.saveWorkflow(ctx, &row, result)
}
if err != nil {
    workflowFailure(c, err)
    return
}
c.JSON(202, workflowView(row))
```

[准备编号、重提和 workspace.prepare](../../internal/server/workflows.go#L197)


`clientPreparationId` 标记手机的这次“准备”。Go 由账号与该 ID 派生稳定的 `prep_…` 编号，另算输入指纹。找到相同旧请求时返回存好的工作流；复用编号却换项目等参数时返回 409。对于新请求，Go 核对设备、实例、项目、准备能力并写入工作流，再把 `p.WorkspacePath` 作为 `cwd` 发给设备。`saveWorkflow` 保存设备给出的阶段和版本，HTTP 返回 202。此时应读 `state.phase`；“准备请求已被处理”并不能单独证明首条消息已发送。

### 4.2 创建：把用户看见的那一版带回来

这是与测试对应的示例请求体（示例 ID 简写）：

```json
{
  "preparationId": "prep_demo",
  "createOperationId": "creation-one",
  "expectedRevision": 2,
  "catalogRevision": 1,
  "selections": {},
  "clientMessageId": "msg_first",
  "content": "读 README，总结启动步骤"
}
```

`createOperationId` 标记“创建这一次”；`clientMessageId` 标记“发这条首消息”。`expectedRevision` 是用户所见的**准备工作流版本**，`catalogRevision` 是其选择所依据的**配置目录版本**。数值可以不同；客户端应使用对应结果中的值。

```go
    if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&current, "id = ? AND user_id = ? AND kind = 'preparation'", prep.ID, prep.UserID).Error; err != nil {
        return err
    }
    var old workflowRecord
    err := tx.Where("id = ? AND user_id = ? AND kind = 'creation'", opID, prep.UserID).Take(&old).Error
    if err == nil {
        if old.Fingerprint != fp {
            return problem(409, "operation_conflict", "creation operation ID is already used")
        }
        row, replayed = old, true
        return nil
    }
// ……中间代码省略
    if current.ConsumedBy != nil || current.Revision != expected {
        return problem(409, "preparation_stale", "refresh workspace preparation before creating")
    }
    if err := tx.Create(&row).Error; err != nil {
        return err
    }
    return tx.Model(&current).UpdateColumn("consumed_by", opID).Error
})
```

[加锁核对版本，并占用准备记录](../../internal/server/workflows.go#L323)


- `Strength: "UPDATE"` 锁定当前准备记录，避免两个创建同时消费它。先按 `opID` 查旧创建：指纹一致时 `row, replayed = old, true`；外层在发设备 RPC 之前返回原工作流。同 ID 换内容则是 `operation_conflict`。
- 对**新的**创建，`ConsumedBy != nil` 表示已有创建占用；`current.Revision != expected` 表示页面看到的版本过旧。任一成立，返回 `409 preparation_stale`。
- 检查通过才创建这次工作流记录，并把 `consumed_by` 写为本次 `opID`。两次写入在同一事务内。这里 `tx.Create(&row)` 写的是 **creation 工作流**；新会话本身要等设备预留成功才写。

```go
reservation := map[string]any{"preparationId": prep.ID, "createOperationId": opID, "platformSessionId": sid, "expectedRevision": expected,
    "catalogRevision": catalog, "selections": selections}
// ……中间代码省略
result, err := s.workflowRPC(ctx, row, "workspace.preparation.reserve", reservation)
if err != nil {
    workflowFailure(c, err)
    return
}
if result["reserved"] == false {
// ……中间代码省略
if result["reserved"] != true {
    workflowFailure(c, errRuntimeReply)
    return
}
sessionRow, err := s.createPlatformSession(db, row.ConnectorID, row.RuntimeType, row.RuntimeID, row.UserID, row.ProjectID, sid, jsonText(input["title"]), "")
if !s.resourceResult(c, err, "project") {
```

[预留成功后才创建平台会话](../../internal/server/workflows.go#L357)

```python
snapshot = self.configurations.snapshot(values["preparationId"])
if snapshot.revision != values["catalogRevision"]:
    raise AcpError("preparation_stale", "工作区配置已变化，请重新确认。")
snapshot.merge_legacy(
    values.get("configuration", {}), values.get("selections", {})
)
reserved = preparation.reserve(
    values["createOperationId"], values["expectedRevision"], time.time()
)
```

[设备端怎样核对 catalogRevision](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/acp/application/sessions.py#L467)


Go 把候选平台编号、两个版本和用户选择送去预留。Python 的 `snapshot.revision != values["catalogRevision"]` 比较设备当前配置版本与手机所见版本，不一致便拒绝。Go 收到明确 `reserved: false` 会记录 `phase: rejected`、`platformSessionCreated: false`，尝试解除本次占用，返回 202 和拒绝详情；只有明确 `reserved: true` 才进入平台会话创建。传输错误则提示先查工作流，不能将超时当作明确拒绝。[拒绝、状态保存与释放](../../internal/server/workflows.go#L369)

随后，Go 用 `params["sessionId"] = sessionRow.ID` 指定刚创建的平台会话，调用 `session.creation.begin`、保存设备状态，并尝试绑定回包中的原生 ID。具体 Runtime 的原生会话可能在准备阶段就已预建，例如 ACP 准备实现会记录设备返回的 `agentSessionId`；平台分配候选编号、平台会话入库、原生会话建立、首条消息接收是可分别观察的时刻。[创建与回填](../../internal/server/workflows.go#L398) · [ACP 准备态](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/acp/application/sessions.py#L361)

**用测试推一遍。** 设备报告准备版本 2。先带 `expectedRevision: 1` 提交，得到 409；改为 2，得到 202，有平台会话 ID 且 `messageAccepted == true`；同一创建原样再提一次仍得到 202。测试最后核对 `creations.Load() == 1`，证明设备的创建入口只收到一次调用。[三次请求与独立计数](../../internal/server/workflows_integration_test.go#L247)

## 5. 第一句还在执行，第二句究竟去哪了？

现在第一轮正在读 README。你在**同一会话**发“另外整理 Windows 的常见报错”，希望单独开下一轮。手机提交给 `POST /api/v2/sessions/{session}/runtime/messages` 的正文可以是：

```json
{"clientMessageId":"msg_second","content":"另外整理 Windows 的常见报错","queue":"auto"}
```

若你的意图是“立刻修改当前这轮的要求”，第二课的 `session.steer` 对应另一种动作。排队会留下将来要执行的新消息。

### 5.1 第一个分叉：立即发、排队，还是返回忙碌？

```go
busy := status != "idle" && status != "error"
if busy || len(items) > 0 {
    if input.Queue != "auto" && input.Queue != "interrupt" {
        err := problem(409, "", "session is "+status)
        if input.Queue == "never" {
            err.Code = "session_busy"
        }
        s.operationError(c, err, "session")
        return
    }
    if !s.supportedToQueue(c, row, peer) {
        return
    }
    s.enqueueMessage(c, row, peer, input, busy)
    return
}
```

[忙碌或已经有人排队时的分支](../../internal/server/queue.go#L256)


`status` 是新查询的设备状态，`items` 是按顺序读出的现有待办。`busy || len(items) > 0` 有两个独立理由：设备正忙，**或者前面已有排队的人**。即使设备刚变空闲，新来的消息也要尊重已有队列。请求没走这个分支时，后面还有能力检查，然后才尝试直接派发。

| 请求里的 queue | 忙碌或已有队列时怎样处理 |
| --- | --- |
| 省略或 `"never"` | 返回 409；显式 `never` 的这个分支使用 `session_busy` |
| `"auto"` | 能力允许则加入队尾，等待以后启动 |
| `"interrupt"` | 能力允许则优先入队。当前正忙时另外尝试请求中断；已在派发的队首保留其位置 |

仔细看源码的两个不同条件：发送入口把 `idle`、`error` 都排除在 `busy` 之外；后台从队列派发却明确要求 `status == "idle"`。讲“后台什么时候发”时，要读第 6 节后台自己的判断。

### 5.2 第二个分叉：数据库已经有这条消息了吗？

```go
index := slices.IndexFunc(items, func(msg queuedMessage) bool { return msg.ClientID == input.ClientID })
if index >= 0 {
    item = items[index]
    oldFiles, _ := decodeQueueRefs(item.Attachments)
    if item.Content != input.Content || !slices.Equal(oldFiles, input.Attachments) {
        return problem(409, "operation_conflict", "clientMessageId is bound to a different queued message")
    }
    where = queuedBody(row, item, index+1)
    queue = queueBody(row, qs, items)
    return nil
}
if len(items) >= maxQueue {
    return problem(409, "queue_full", "session queue is full")
}
```

[入队先查相同消息编号](../../internal/server/queue.go#L548)

```go
position := len(items)
if input.Queue == "interrupt" {
    position = 0
    if len(items) > 0 && items[0].Status == "sending" {
        position = 1
    }
}
now := clock()
item = queuedMessage{ID: randomToken("qmsg_", 12), SessionID: row.ID, ClientID: input.ClientID, Position: position + 1,
    Status: "queued", Content: input.Content, Attachments: wire, InterruptRequested: input.Queue == "interrupt", CreatedAt: now, UpdatedAt: now}
if err := tx.Create(&item).Error; err != nil {
    return err
}
items = slices.Insert(items, position, item)
if err := writeQueueOrder(tx, items); err != nil {
    return err
}
if err := queueRevision(tx, qs, qs.Paused); err != nil {
```

[算位置、保存队列项、更新顺序](../../internal/server/queue.go#L562)


1. 在锁住会话的事务里，`IndexFunc` 逐项比较 `msg.ClientID == input.ClientID`。返回下标至少为 0 表示找到旧项。同 ID 同正文同附件就答复已有位置；同 ID 换内容或附件会返回 `409 operation_conflict`。查重在队列容量检查之前，满队列也能查到已存在的那一项。
2. 假设队里有 A、B。普通 `auto` 得到 `position = len(items) = 2`；这是 Go 切片的**零基下标**，对外的位置用 `position + 1`，所以新消息显示第 3。`interrupt` 通常取下标 0；若 A 已在 `sending`，则取下标 1，成为 A 后面的第一个。
3. `queuedMessage` 保存 `SessionID`、`ClientID`、正文、附件引用、状态 `queued` 等，再生成一个 `qmsg_…` 队列项 ID。`tx.Create` 写入 MySQL；`slices.Insert` 更新本次事务使用的内存列表；`writeQueueOrder` 固化顺序；`queueRevision` 推进队列版本。本项目每会话队列上限为 20 项。
4. 事务成功后，通过 `runtime.queue.updated` 更新页面，唤醒后台，并回 `delivery: queued`。拿到这个响应能确认消息已入队。**这段代码没有向 Codex 发送这条正文。** `interrupt` 模式先成功入队，再单独检查当前状态与中断能力，尝试中断，所以不能把优先入队当作已成功停止上一轮。[提交后通知与响应](../../internal/server/queue.go#L592) · [中断的条件](../../internal/server/queue.go#L791)

## 6. 哪一行才算真正开始派发第二条消息？

### 6.1 被“叫醒”只代表值得去检查

入队、恢复队列、设备重新接入、回合结束等情况会调用 `wakeQueue`。项目还有周期扫描，寻找排队项或长期停在发送中的项，以补上错过的唤醒。`wakeQueue` 里的 `LoadOrStore` 避免同一个 Go 进程给同一会话同时安排许多 worker。跨进程争抢还要靠后面的数据库事务。[唤醒与周期扫描](../../internal/server/queue_worker.go#L12) · [回合结束后的唤醒](../../internal/server/session_ingest.go#L289)

```go
if qs.Paused || items[0].Status != "queued" || queuePolicy(row) != nil {
    return
}
peer := s.hub.OnlinePeer(row.ConnectorID)
if peer == nil {
    return
}
status, err := s.freshRuntimeStatus(ctx, row, peer)
if err != nil || status != "idle" {
    return
}
// ……中间代码省略
allowed := false
for _, cap := range s.effectiveCapabilities(row, raw)["capabilities"].([]map[string]any) {
    if cap["capabilityId"] == "session.send_message" && flag(cap, "supported") && flag(cap, "available") && flag(cap, "allowed") {
        allowed = true
        break
    }
}
if !allowed {
    return
```

[后台先检查能不能发](../../internal/server/queue_worker.go#L98)


`items[0]` 指队首。代入 `msg_second`：如果队列暂停，或队首没有处于 `queued`，就退出；会话接管/来源策略不允许也退出。`peer == nil` 表示设备没有可用连接。`freshRuntimeStatus` 查询失败或设备尚未 `idle` 也退出。最后必须找到同时支持、可用且允许的 `session.send_message` 能力。这些 `return` 都可能让队列项继续留在数据库，等下一次机会。

造成“队列停住”的还有一种情况：上一轮明确 `failed`、队里仍有项且尚未暂停，`queueTurnEnded` 会把队列改成暂停。这样“修改报告失败，下一轮却接着提交报告”的情况可以留给人确认。[失败回合的暂停条件](../../internal/server/queue_worker.go#L233)

### 6.2 为什么检查完一次，还要加锁重读队首？

假设 worker 刚读到队首是 A，正在向设备查状态。这时手机把 A 的正文改了，或者把 B 排到 A 前面。如果 worker 继续用手上旧数据，用户就会看到“明明改了，发出去的还是旧内容”。

```go
err = db.Transaction(func(tx *gorm.DB) error {
    if _, err := lockSession(tx, row); err != nil {
        return err
    }
    now, rows, err := queueRows(tx, id)
    if err != nil {
        return err
    }
    if now.Paused || len(rows) == 0 || rows[0].ID != head.ID || rows[0].Status != "queued" || !rows[0].UpdatedAt.Equal(head.UpdatedAt) {
        return nil
    }
    var prior bool
    receipt, prior, err = s.startTurnClaim(tx, row, input, true)
    if err != nil {
// ……中间代码省略
    if prior {
        return problem(409, "queue_dispatch_unknown", "message already has an operation receipt")
    }
    if err := tx.Model(&head).UpdateColumns(map[string]any{"status": "sending", "updated_at": claimedAt}).Error; err != nil {
        return err
    }
    didClaim = true
    return queueRevision(tx, now, false)
})
```

[事务内四处复核与派发资格](../../internal/server/queue_worker.go#L137)


- `lockSession` 锁定会话行。`queueRows(tx, id)` 在事务里重新读取队列。`now` 在这里是**此刻的队列状态对象**，`now.Paused` 表示现在是否暂停。
- 依次核对是否暂停、队列是否为空、队首 ID 是否改变、状态是否仍为 `queued`、更新时间是否与刚才观察一致。最后一项能发现“ID 没变，但内容改过了”。
- 任一不符就 `return nil`。这个 `nil` 只说明事务正常退出；`didClaim` 仍为假，事务外不会发 RPC。
- 检查通过后 `startTurnClaim(..., true)` 登记回执和回合占用。`true` 表示请求来自队列。成功后把该项改为 `sending`，置 `didClaim = true`，推进队列版本。必须事务提交成功，才可以继续发。数据库提交和网络派发之间仍可能断线，这正是第三课的未知结果问题。

### 6.3 用同一个编号追踪从 queued 到 sent

```go
if !didClaim {
    return
}
head.Status, head.UpdatedAt = "sending", claimedAt
s.publishQueue(ctx, row)
result, rpcErr := s.sessionRPC(ctx, row, peer, "session.send_message", params)
if rpcErr == nil && result["ok"] != false {
    result["delivery"], result["clientMessageId"] = "sent", input.ClientID
}
httpStatus, body := runResult(result, rpcErr)
s.finishTurn(ctx, row, input.ClientID, receipt, httpStatus, body, rpcErr)
errorCode := "queue_dispatch_failed"
if httpStatus == 503 {
    errorCode = "queue_dispatch_unknown"
}
s.finishQueuedMessage(ctx, row, head, httpStatus == 200, errorCode)
```

[真正向设备派发以及怎样解释结果](../../internal/server/queue_worker.go#L169)


**第 174 行的 `s.sessionRPC(..., "session.send_message", params)` 才把第二句送给设备。** 此前 worker 已从队首的正文、附件和 `ClientID` 重建 `input`。这次派发仍使用 `msg_second`，不会因为入过队就换成 `qmsg_…`。

| 走到哪一步 | 数据库和用户实际知道什么 |
| --- | --- |
| 手机拿到 `delivery: queued` | 消息已经进入待办；设备还可能忙着处理上一轮 |
| worker 把队首写为 `sending` | worker 已取得派发资格，正在处理这次投递 |
| 设备明确接收，`httpStatus == 200` | 保存发送回执，删除匹配的队列项并重排；用户继续看 Timeline 跟进执行 |
| 设备回包不明，映射成 503 | 队列项可变为 `failed`，错误码 `queue_dispatch_unknown`。这是派发结果待查，不能据此断言设备没收到 |
| worker 崩溃，队首长期停在 `sending` | 对超过 120 秒的旧项，后台按原 `clientMessageId` 查 Timeline。找到证据按送达收尾，未找到按未知收尾；没有直接重发这一行 |

```go
for i, m := range items {
    if m.ID != msg.ID || m.Status != msg.Status || !m.UpdatedAt.Equal(msg.UpdatedAt) {
        continue
    }
    if success {
        if err := tx.Delete(&m).Error; err != nil {
            return err
        }
        if err := writeQueueOrder(tx, append(items[:i], items[i+1:]...)); err != nil {
            return err
        }
    } else if err := tx.Model(&m).UpdateColumns(map[string]any{"status": "failed", "error_code": code, "updated_at": clock()}).Error; err != nil {
        return err
    }
    publish = true
    return queueRevision(tx, qs, qs.Paused)
}
```

[成功删除与失败保留的两个分支](../../internal/server/queue_worker.go#L199)


`m.ID`、`m.Status` 和 `m.UpdatedAt` 必须与这次处理的版本匹配，才修改这个队列项。成功走 `tx.Delete`，队首消失说明已派发；失败走 `UpdateColumns`，保留错误。失败项在队首时，后台前面的 `items[0].Status != "queued"` 会挡住后续自动派发。对 `retry` 或 `now`，源码还会检查是否已在 Timeline 出现、是否有 `queue_dispatch_unknown`，避免在结果不明时再次发出同一任务。[陈旧 sending 的查证](../../internal/server/queue_worker.go#L74) · [重试检查](../../internal/server/queue.go#L724)

## 7. 两个预测练习和本课验证

**练习一：同一份准备记录可以创建两次吗？** 把准备版本定为 2，依次提交：A 携带版本 1；A 改为版本 2；成功后原样重复 A；再换成一个新的操作编号 B 提交相同准备。对照第 4 节的判断顺序，前两次分别是“版本过旧”和“通过”；第三次先命中 A 的已有创建工作流记录；第四次即使版本看起来对，也会撞上已消费检查。前三步是 Go 测试断言，第四步是根据事务分支所作的推演。

**练习二：设备已空闲，为什么队列还没发？** 现有测试先暂停队列，放入 `one`、`two`，编辑第二条、把它移到最前、删除第一条，然后中断当前回合。此时设备已空闲。先预测：`sent` 通道会不会收到 `two`？

```go
one, two := state.Items[0].MessageID, state.Items[1].MessageID
a.json("PATCH", base+"/queue/"+two, owner, map[string]any{"content": "edited two"}).expect(t, 200, nil)
a.json("PUT", base+"/queue/order", owner, map[string]any{"messageIds": []string{two, one}}).expect(t, 200, nil)
a.json("DELETE", base+"/queue/"+one, owner, nil).expect(t, 200, nil)
a.json("POST", base+"/interrupt", owner, nil).expect(t, 200, nil)
select {
case id := <-sent:
    t.Fatalf("paused queue dispatched %s", id)
default:
}
a.json("POST", base+"/queue/resume", owner, nil).expect(t, 200, nil)
select {
case id := <-sent:
    if id != "two" {
        t.Fatalf("unexpected message %s", id)
    }
case <-time.After(6 * time.Second):
    t.Fatal("queue did not send")
}
```

[用模拟设备实际收到的 RPC 检查派发](../../internal/server/workflows_integration_test.go#L130)


`sent` 只在模拟设备收到 `session.send_message` 时写入消息编号。第一个 `select` 有 `default`，表示立刻检查；暂停时如果已经发出，测试会失败。随后 `resume` 解除暂停并唤醒后台，第二个 `select` 等设备实际接收，收到的是 `two`。这能区分“手机排队成功”和“设备收到任务”两个瞬间。测试还会等待队列变空。[队列与查证集成测试](../../internal/server/workflows_integration_test.go#L77)

**设备端再验证一层。** 冻结上游的 Codex 测试使用模拟 SDK 客户端和 Host。它实际断言：`thread/start` 收到了 `/repo`；返回的 `externalSessionId` 是 `thread_new`；Host 把这个值与 `sess_new` 放在同一次元数据上报里。[Codex 创建测试](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/tests/test_codex_runtime.py#L4021)

本课复核时，在临时独立 MySQL 实例上运行了上面两项 Go 集成测试，均通过；另运行一项 Python Codex 测试，通过。Go 侧使用模拟 Connector，Python 侧使用模拟 Codex；三项都没有调用真实模型。具备项目测试数据库配置和 Connector 测试环境时可分别运行：

```sh
# Go 仓库根目录，需要 AA_TEST_MYSQL_DSN 指向专用测试数据库
go test ./internal/server -run '^(TestMySQLPreparedCreationAndPlanRevisions|TestMySQLQueueAndUnknownDelivery)$' -count=1 -v
# 冻结上游 connector 目录，使用该项目的 Python 环境
python -m pytest -q tests/test_codex_runtime.py::test_codex_runtime_create_and_start_session_reports_meta_and_state
```

## 8. 面试重点与参考回答

**① 项目 ID、工作目录和原生 thread ID 各有什么用？**  
项目 ID 让 Go 在当前用户和设备范围内找到项目；工作目录决定设备端处理相对文件路径的起点；thread ID 区分该目录中不同的 Codex 对话。同一个人可以在一个项目开启好几段互不相同的讨论。

**② 从手机点新建，到首条消息被接收，分别是谁在做什么？**  
普通 Codex 直建中，Go 校验项目、凭据和运行实例，登记操作并创建平台会话，把 cwd 和首条正文交给 Connector。Codex 返回 thread ID，适配器上报平台与原生会话的对应关系，再向该 thread 发起首轮。Go 也会从创建回包尝试绑定。发送成功之后，完整回答还要看执行进展。

**③ 为什么工作区准备和创建要分开？为什么要传两个版本？**  
用户要先看设备在该目录提供的选项。用户确认前，准备记录和可选配置都可能变化。Go 检查准备记录版本及消费状态；设备可再检查配置目录版本和仍在运行的准备上下文，从而避免使用已经失效的选择。

**④ 用户双击创建，怎样避免得到两段会话？**  
对准备式创建，用同一个 `createOperationId` 和相同输入重提。Go 锁住准备记录，先识别同一次创建，再检查消费状态；相同输入返回已有工作流，同 ID 异内容冲突。RPC 超时只能说明结果缺确认，应查询原工作流。直接创建入口则用自己的作用域和 `clientMessageId` 登记回执。

**⑤ 队列为什么写 MySQL？它和 RabbitMQ 的后台任务有什么关系？**  
这是用户可见的会话待办，用户要看到顺序、编辑、暂停、重排，并能在服务重启后继续查。项目把队列行、顺序和回合占用放到 MySQL 事务里协调。RabbitMQ 用在另一类后台任务，例如用量聚合与缩略图；本课的第二条消息由 Go 会话队列 worker 通过设备 RPC 派发。

**⑥ 为什么要“事务外查设备，事务内再查队首”？**  
设备是否空闲需要经过网络，可能比较慢；期间用户可以重新排序，其他 worker 也可能先取得占用。先查设备，临派发前再锁行核对队首身份、状态与更新时间，只给获胜者发送资格，避免把刚被编辑或移走的旧消息发出去。

**⑦ `queue: interrupt` 是不是保证立刻开始？**  
它改变排队位置，并在条件满足时尝试中断当前执行。若队首已经 `sending`，新消息会排在它之后。后续仍要等设备状态和能力通过检查。要给正在运行的同一轮追加要求，应该使用对应的 steer 能力。

**⑧ 看见队列变空，能否告诉用户“报告写完了”？**  
不能仅凭队列变空判断。派发成功会清掉队列项，用户手动删除也会。要回答“送达了吗”看回执；要回答“这一轮成功了吗”看回合终态；要回答“文件确实写出来了吗”看工具结果，必要时读回文件。

**合上讲义自测。** 把 `proj_demo`、`/repo`、`sess_new`、`thread_new`、`msg_second` 和 `qmsg_…` 分别写在纸上，逐个说出这个值从哪里来、谁使用它。最后回答：如果 `qmsg_…` 从队列消失，为什么还能按 `msg_second` 查发送证据？因为队列项只是待办记录，派发时沿用客户端消息编号；工作流、发送回执与会话历史各自记录不同的事实。
