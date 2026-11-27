# 消息回执与 Timeline 断线恢复

这个实验验证两个容易在远程 Agent 产品里遇到的故障。一次发送可能已经被设备接收，但 Server 没拿到回执。一次输出可能已经存入数据库，但页面断线期间没收到。前者用消息 ID 找原操作，后者用事件游标补齐会话。

![从网页发起的真实 Codex 任务回放](../demo/codex-replay.gif)

## 1. 一键复现与验收

启动 Docker Desktop，在仓库根目录运行。需要 Python 3 和 Docker Compose。

```powershell
python scripts/lab/recovery_demo.py --runs 3
```

脚本启动独立的 MySQL 8.4.8 和测试容器，使用随机 Compose 项目名。Go 测试在测试容器内启动真实 HTTP Server，使用测试账号、注册设备和持久化数据库。它会把结果写到标准输出，并清理该次 Compose 项目的容器、网络、数据卷和测试构建镜像。可以用 `--output` 额外保存到一个尚未存在的路径。

```powershell
$report = Join-Path $env:TEMP ('aa-recovery-' + [guid]::NewGuid().ToString('N') + '.json')
python scripts/lab/recovery_demo.py --runs 3 --output $report
Get-Content -LiteralPath $report -Raw
```

首跑需要准备镜像和 Go 依赖。验收以退出码 `0` 和 JSON 中两个 `passed` 等于 `runs_per_scenario` 为准。断言失败时会显示 Go 测试日志，子测试跳过或缺少样本也会使命令失败。

| 场景 | 注入方式 | 必须观察到的结果 |
| --- | --- | --- |
| 丢回执 | 测试 Connector 收到 `session.send_message` 后记录一次启动，并抑制该 RPC 的响应 | 初次请求 `503`。同 ID 在证据出现前得到 `409`。设备上报带同 ID 的 Timeline 条目后得到 `200` 和 `delivery: sent`。三次 HTTP 请求合计触发一次派发 |
| 断线补读 | 两个客户端读到同一段未完成输出，随后关闭其中一条 WebSocket，其间写入两条 Timeline 变化 | 从旧游标取回两条变化。两端条目的 ID、顺序、修订号、状态和内容一致。之后的新条目也能到达重连的 WebSocket |

入口为 [recovery_demo.py](../../scripts/lab/recovery_demo.py) 和 [compose.recovery-demo.yaml](../../compose.recovery-demo.yaml)。核心断言在 [TestMySQLRecoveryDemo](../../internal/server/recovery_demo_test.go)，依赖已有的测试 Connector 和 [Timeline 测试辅助函数](../../internal/server/session_integration_test.go)。现有 [Go CI](../../.github/workflows/quality.yml) 已配置 MySQL 并执行整个 Go 测试套件，也会运行这两个子测试。

## 2. 丢回执时怎样守住一次派发

```mermaid
sequenceDiagram
    participant U as 测试客户端
    participant S as Go Server
    participant DB as MySQL
    participant C as 测试 Connector
    U->>S: POST runtime/messages，消息 ID M
    S->>DB: 校验会话归属并登记操作回执、执行占用
    S->>C: session.send_message，消息 ID M
    Note over C: 记录一次启动，抑制 RPC 响应
    S-->>U: 503，outcome_unknown
    U->>S: 同 ID、同内容查询原操作
    S->>DB: 查到待确认回执，尚无 Timeline 证据
    S-->>U: 409，outcome_unknown
    C->>S: 上报带 source.clientMessageId=M 的消息条目
    S->>DB: 持久化 Timeline
    U->>S: 同 ID、同内容查询原操作
    S->>DB: 从 Timeline 找到 M，保存回执
    S-->>U: 200，delivery=sent
```

1. `POST /api/v2/sessions/{id}/runtime/messages` 进入 `sendMessage`。用户鉴权先由路由处理，`loadSession` 再核对会话归属。Server 以会话为范围查找 `clientMessageId`，同时核验消息内容和附件引用的指纹。同一个 ID 换内容会得到 `409 operation_conflict`。
2. 新操作由 `dispatchTurnHTTP` 在事务内调用 `startTurnClaim`。MySQL 持久化操作回执和占用会话的 `runClaim`。提交事务后 Server 才调用 Connector 的 `session.send_message`。如果事务出错，RPC 不会进入派发这一步。
3. 测试 Connector 记录调用次数后不发回响应。Server 回 `503`，错误详情含 `code: outcome_unknown` 和 `queryBeforeRetry: true`，占用状态记为 `unknown`。后续同 ID 请求命中已有回执，走查证分支。证据缺失时返回 `409` 并保留待确认状态。
4. Connector 通过 `POST /api/v2/connector/ingest` 上报消息条目。下一次同 ID 请求找到未删除、且 `source.clientMessageId` 匹配的条目，Server 保存 `200` 回执。`delivery: sent` 表示这条消息已到达执行端，整轮任务的完成情况继续看 Runtime 状态和最终 Timeline。

代码入口为 [queue.go](../../internal/server/queue.go) 的 `sendMessage`、`startTurnClaim`、`dispatchTurnHTTP` 和 `sentInTimeline`，以及 [operations.go](../../internal/server/operations.go) 的 `takeOperation`、`sendOperationReply`。测试里的启动次数由 Connector 在收到 RPC 时计数，所以能发现 Server 二次派发。

## 3. 断开 WebSocket 后怎样补掉队的条目

```mermaid
sequenceDiagram
    participant A as 持续在线客户端
    participant B as 断线客户端
    participant S as Go Server
    participant C as 测试设备
    C->>S: 写入报告条目 revision=1
    S-->>A: 推送部分输出
    S-->>B: 推送部分输出和 cursor
    Note over B: 保留最后处理的游标，关闭 WebSocket
    C->>S: 报告更新到 revision=2，另写入核对条目
    S-->>A: 推送两条 Timeline 变化
    B->>S: 申请新 ticket 并建立 WebSocket
    B->>S: GET events?after=旧游标
    S-->>B: 两条 Timeline 变化和 nextCursor
    Note over A,B: 两个本地视图达到相同状态
    C->>S: 写入下一条实时事件
    S-->>A: 推送新条目
    S-->>B: 推送新条目
```

- `POST /api/v2/ws-ticket` 获取绑定会话的一次性票据。`GET /api/v2/sessions/{id}/ws?ticket=...` 消费票据并核对归属，返回订阅确认。重连时客户端保留断线前最后应用的游标供补读使用。
- `GET /api/v2/sessions/{id}/events?after=seq:N` 根据用户身份和会话查询变化。`recoverSession` 从 MySQL 读取对应会话的序列及条目，`timelinePage` 按 `updated_seq > N` 检索。响应包括 `events`、`nextCursor` 和 `snapshotRequired`。同一条目发生多次变化时，补读可以直接给出当前修订，恢复目标是让两端的会话视图一致。
- 游标格式错误返回 `422`，越过会话当前序列或早于重置位置时返回 `snapshotRequired: true`，增量超出限制时也如此。客户端可再通过 `GET /api/v2/sessions/{id}/snapshot` 取快照。实验覆盖能增量补回的两条变化，以及重新订阅后的下一条实时更新。
- 客户端应用事件时可以按条目 ID 更新已有项，按 `revision` 跳过旧版本。UI 客户端还要处理补读与实时推送交错到达的情况。该实验在补齐以后注入下一条实时事件，检验补读结果和重连后的持续接收。

代码入口为 [streams.go](../../internal/server/streams.go) 的 `sessionWS`、`sessionEvents`、`recoverSession` 和 [timeline.go](../../internal/server/timeline.go) 的 `timelinePage`。

## 4. 谁持有状态

| 组件 | 持有的状态 | 断开或失败时怎样处理 |
| --- | --- | --- |
| 客户端 | 图形界面当前展示的条目、已应用的游标、发起请求时使用的消息 ID | 用原 ID 查证同一次发送，用旧游标补齐 Timeline |
| Go Server | 在线 Connector 连接、RPC 等待和 WebSocket 订阅 | 把不确定的 RPC 结果映射成 `outcome_unknown`，重连时从持久化状态重新建立订阅 |
| MySQL | 操作回执、会话执行占用、Timeline 条目和会话序列 | 给同 ID 查证及游标补读提供证据 |
| Connector 与 Codex | Connector 接收并转换 Runtime 请求，Codex 负责工具执行和任务输出 | 将执行产生的消息、工具输出和结果回传给 Server，形成 Timeline 证据 |

## 5. 实测记录

2026-11-23 在 Windows Docker Desktop 上运行。Go 版本取自项目 Dockerfile 的构建阶段，使用单 Go Server、MySQL 8.4.8、本地测试客户端和固定输入。Redis 未启用，模型调用数为 0。每个场景运行三次。 [逐次 JSON 报告](../demo/recovery-sample.json)

| 指标 | 实测 |
| --- | --- |
| 丢回执通过次数 | 3 / 3 |
| 重复启动次数 | 0，每次只有一次派发 |
| 同 ID 的 HTTP 状态变化 | 每次均为 `503 → 409 → 200` |
| 断线补读通过次数 | 3 / 3，每次补回两条变化并收到后续实时条目 |
| 从关闭连接到合并完毕 | 最小 23.970 ms，中位 23.992 ms，最大 24.312 ms |
| 从发起重连到合并完毕 | 最小 9.988 ms，中位 10.358 ms，最大 11.541 ms |

第一段耗时包括关闭连接、模拟断线期间的两次写入、重新申请票据和拉取合并。第二段从申请新票据前开始，结束于补读数据合并完成。结果来自本机的三组短暂断线样本。手机网络、生产数据量和多实例需要另取样。丢回执场景的结论限定于这组调用与恢复顺序。

## 6. 真实 Codex 演示

同日在本机网页选择 `aa-demo` 项目和设备上的 Codex，通过运行中的 Go Server 和原版 Connector 提交任务。在独立子目录准备示例 `README.md`，让 Codex 读它、写 `report.md`，随后读回。实际落盘的报告内容如下。

```markdown
# Tiny Notes

AA-CODEX-RECOVERY-DEMO

已核对 README.md，确认项目名和标记一致。
```

Go Server 的 MySQL 保留了这次会话的五条 Timeline 记录。一条用户消息、一条执行说明、两条工具记录和一条最终回复均进入 `done`。两条工具记录分别读取 README，以及写入并读回报告。回放以首条用户 Timeline 入库为起点，最终回复的记录更新约在 14.7 秒。该次运行展示真实任务链路，故障由第 1 节的确定性实验注入。 [真实 Timeline 回放](../demo/codex-replay.gif)

自己演示时，打开已连接设备上的一个测试项目，创建只含示例 README 的子目录。给新会话发一句「请在该子目录读取 `README.md`，创建 `report.md` 写入项目名和一个固定标记，再读回核对」。从网页确认工具和最终消息，再在设备上读一次文件。随后现场运行第 1 节命令，展示三个状态码、重复启动数和补读结果。

手机与网页同时批准可沿用 [TestMySQLRuntimeManagementAndApproval](../../internal/server/session_integration_test.go) 的现有回归用例。这次演示入口聚焦丢回执和断线补读。
