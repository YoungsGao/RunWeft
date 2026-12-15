# RunWeft 架构与开发指南

[项目概览](../README.md) · [源码部署](deployment/source.md) · [参与贡献](../CONTRIBUTING.md)

## 架构

```mermaid
flowchart LR
  U["手机 / Web / 桌面工作台"] <-->|"API v2 / WebSocket"| S["Go 服务端 · Gin + GORM"]
  X["已授权的 MCP 客户端"] -->|"按设备授权"| S
  S --- M[("MySQL · 会话、回执、团队运行记录")]
  S --- R[("Redis · 租约、跨实例路由")]
  S --- Q["RabbitMQ · 统计、缩略图"]
  subgraph W["工作电脑"]
    C["Python Connector"] <-->|"SDK / Bridge / ACP"| A["Agent 与本机工作区"]
    B["CodeBuddy 桌面扩展"] <--> I["CodeBuddy CN 原生对话"]
  end
  S <-->|"设备 RPC / 事件摄取"| C
  S <-->|"独立设备连接"| B
```

| 组件 | 它负责什么 | 实现入口 |
| --- | --- | --- |
| 手机 App 与 Web 工作台 | 登录、选择设备和项目、发消息、看实时输出，并按当前会话报告的能力显示模型、审批或中断。发行包使用配套的 Agents Anywhere 客户端，Web 静态导出可由 Go 托管。 | [Web 托管](../internal/server/web.go) · [客户端与安装包](deployment/release.md) |
| 团队调度与 MCP | 校验设备和项目归属，按依赖启动子会话，检查授权并记录运行结果。 | [团队调度](../internal/server/team_worker.go) · [MCP 工具](../internal/server/mcp.go) |
| Go 服务端 | 校验账号和设备归属，管理项目、Runtime 实例、会话创建与队列。提供计划与目标、文件与终端转发、模型渠道、会话分享及管理统计。 | [账号与配对](backend/s01-s07.md) · [会话与时间线](backend/s08-s13.md) · [执行与管理](backend/s14-s24.md) |
| Python Connector | 在工作机配对并主动连接 Server。发现已安装的 Runtime，校验配置、启停实例，分派设备 RPC，在本机处理目录、附件、Shell 与终端。 | [使用指南](../connector/README.md) · [设备通道](../connector/connector/server) · [本机操作](../connector/connector/local) |
| 桌面会话 | Claude Desktop 的 Code 会话由 Connector 接管。CodeBuddy CN 扩展自行配对，可以绑定当前对话，也可在用户明确授权的项目中新建桌面对话。 | [Claude Desktop](../connector/README.md#接管-claude-desktop-的-code-会话) · [CodeBuddy 扩展](../integrations/codebuddy-desktop/README.md) |
| 部署与存储 | MySQL 保存可恢复的会话数据，附件写入文件卷。Redis 协调多个 Go 实例的设备连接。可选 Caddy 提供 HTTPS，RabbitMQ 处理用量聚合与缩略图。 | [部署与备份](backend/d01-d09.md) · [异步任务](backend/e01-e02.md) |

## 从手机发出一条消息之后

1. **读取会话。** 客户端用账号凭据读取会话快照，记下 `eventCursor`，领取一次性 WebSocket 票据来订阅更新。会话列表、消息历史和实时审批有各自的读取入口。[快照与订阅](../internal/server/streams.go)
2. **登记发送。** 客户端带稳定的 `clientMessageId` 请求 `POST /api/v2/sessions/{id}/runtime/messages`。Go 验证归属，在 MySQL 事务中写操作回执并占用本轮执行位置，再通过设备 WebSocket 派发。已有任务时按排队策略处理。[发送与队列](../internal/server/queue.go)
3. **本机执行。** Connector 把请求交给绑定的 Runtime 实例。Codex 与 Claude 走各自 SDK，DSH 走 Bridge，Pi、CodeBuddy Code、Hermes 等走 ACP。适配器维护平台会话与原生会话的对应关系，将消息、工具调用、执行状态和可回答的审批转换成协议事件。[运行时协议](../connector/connector/runtime_protocol) · [适配器](../connector/connector/runtimes)
4. **回到屏幕。** Connector 通过摄取接口或设备通知回传变化。Go 按条目标识与修订号更新 Timeline，事务提交后通知订阅者。前端把后续修订应用到同一条输出。消息送达看操作回执，执行结束看 Runtime 的回合状态。[Timeline](../internal/server/timeline.go) · [审批与输入](../internal/server/interactions.go)

## Connector 怎样管理工作电脑

- **设备与实例。** 配对码由已登录账号认领，Connector 用设备凭据换取访问令牌。同一系统用户的启动记录防止两个 Connector 同时接管工作机。一个设备可以运行多个实例，服务端分别记录 Runtime 类型与实例 ID。[配对与进程管理](../connector/README.md)
- **运行时差异。** Codex 能结合桌面实时连接与本机会话历史补读。Claude 支持 SDK 会话，并在指定 Windows 桌面版本上提供原窗口接管。通用 ACP 引擎处理工作区准备、创建、交互和恢复，各 Agent 的启动命令与能力由各自的 profile 定义。[Codex](../connector/connector/runtimes/codex) · [Claude](../connector/connector/runtimes/claude) · [ACP](../connector/connector/runtimes/acp)
- **同步与恢复。** Connector 按设备和实例保存同步状态。历史扫描比较条目指纹，摄取成功才提交相应检查点。ACP 另用本机 SQLite 保存操作、会话绑定和待发送通知，创建状态改变时推进修订号，供服务端轮询时识别新结果。[同步存储](../connector/connector/server/sync_state.py) · [ACP 持久化](../connector/connector/runtimes/acp/infrastructure/persistence.py)

## 接管后能做什么

- **能控制当前回合**时，输入框右下角可请求停止。服务端核对活动回合 ID，避免操作落到下一回合。
- **原窗口控制中**时，如果设备启用了原生队列，可以发纯文本。在「投递记录」区分等待处理、已开始和结果未知。看到「去原窗口停止」时，需要在原窗口确认停止。模型和权限也由原窗口管理。
- **模型未同步**时，先确认设备在线且选对项目。编排页可点「重新同步」。无法确认的设置保留未同步提示。[工作台操作说明](runweft-workstation.md) · [控制权与恢复边界](runweft-codex-review.md)

## 关键设计取舍与异常处理

| 场景 | 处理方式与代价 |
| --- | --- |
| 同一项目要在桌面和手机之间续聊 | Agent 在拥有源码、工具和原生历史的工作机上执行，服务端负责授权与协调。继续执行依赖工作机在线，已同步的历史可从服务器读取。 |
| 设备已接单，回执丢失 | Go 返回 `outcome_unknown` 并保留操作记录。用同一消息 ID 和内容重试时，服务端查找设备上报的执行证据。证据尚未到达时保持待确认，避免第二次派发。[回执时序](backend/recovery-demo.md) |
| 浏览器断线或积压过多 | 从保存的游标请求事件差量。若游标跨过重置点或差量超限，服务端返回 `snapshotRequired`，客户端重取快照后接续。持久化 Timeline 增加数据库写入，也使页面能恢复。[事件补读](../internal/server/streams.go) |
| 多实例遇到旧设备连接 | Redis 租约确定当前连接属于哪个 Go 实例，续约及释放核对连接令牌。MySQL 保存回执和历史。启用跨实例设备路由后，Redis 也成为就绪检查的依赖。[设备协调](../internal/devicechannel/redis.go) |
| 桌面焦点改变或凭据失效 | Claude 核对原窗口与审批内容后才响应。CodeBuddy 校验工作区和原生对话 ID，凭据被拒绝后停止重连，用户可为原设备重新配对，继续使用已有会话。[桌面操作指南](../integrations/codebuddy-desktop/README.md) |

## CodeBuddy 桌面续聊

| 想做的事 | 在工作电脑上准备 |
| --- | --- |
| 通过 ACP 使用 CodeBuddy Code | 安装并登录本机 CLI，在设备页添加 CodeBuddy Code，Connector 通过 `codebuddy --acp` 启动。[CLI 接入](backend/codebuddy.md) |
| 从手机新建 CodeBuddy CN 桌面对话 | 安装本仓库桌面扩展，在 IDE 中为受信任的项目启用远程新建。从客户端选择该设备、Runtime 和项目，首条文本使用桌面当前模型。[远程新建](../integrations/codebuddy-desktop/README.md#从-agents-anywhere-新建桌面会话) |
| 继续已有桌面对话 | 在 IDE 中共享该对话，再从客户端接管。扩展轮询原生历史，同步可见文字、推理与工具条目。审批和中断在电脑上处理。[绑定与重新配对](../integrations/codebuddy-desktop/README.md#接入已有桌面对话) |

远程新建已进入 `main` 的扩展源码（0.2.3）。使用 v0.2.0 服务端发行包时，其中附带的 VSIX 为 0.2.2。需要远程新建时按[扩展打包步骤](../integrations/codebuddy-desktop/README.md#从源码安装)安装对应源码版本。

## 故障恢复演示

```sh
python scripts/lab/recovery_demo.py --runs 3
```

脚本使用独立的 Docker Compose 项目。在已归档的单实例 Go、MySQL 8.4.8、受控 Connector 实验中，三次丢回执各触发一次执行，重复启动为零。三次断线各补回两条 Timeline 变化，最终记录均与持续在线端一致，随后继续接收实时事件。实验关闭 Redis，模型调用次数为零。[逐次样本](demo/recovery-sample.json) · [实验条件与断言](backend/recovery-demo.md)

## 测试与现有局限

| 验证对象 | 怎样验证 |
| --- | --- |
| Go 服务与真实依赖 | GitHub Actions 使用隔离的 MySQL、Redis 和 RabbitMQ 服务。常规检查运行 `go vet ./...` 和 `go test -race -count=1 ./...`。部署作业另验 HTTPS、冻结协议、附件和恢复至新 Compose 项目。[CI 配置](../.github/workflows/quality.yml) |
| 团队与跨设备调用 | [验证步骤](team-orchestration.md#验证与升级)使用两个独立 Connector 和确定性 ACP 程序，检查模型选择、依赖交接、停止与复用。[属性测试清单](regression-properties.md)列出复发风险和对应检查。 |
| 仓库内 Connector | 在 `connector/` 运行 `uv sync --locked`，再运行 `uv run pytest -q tests/test_acp_preparation_failure.py tests/test_ingest_recovery.py`，核对启动失败、创建修订与摄取失败后的恢复。[测试目录](../connector/tests) |
| 桌面扩展与需求页面 | 仓库根目录运行 `npm ci --prefix integrations/codebuddy-desktop` 和 `npm test`。覆盖授权目录、原生对话绑定、重复请求、部分历史、页面筛选及深链接。[扩展测试](../integrations/codebuddy-desktop/bridge.test.js) · [页面测试](../tests/requirements.test.mjs) |
| Timeline 分页负载 | k6 方法在隔离实例分别写入并读回 20 个会话，每个 100 条 1 KiB 消息，再比较读取 50 条历史的延迟和错误率。仓库提供脚本和判定阈值，容量结论需要实际测量。[压测步骤](backend/benchmark.md) |

**兼容范围。** 客户端协议以冻结的上游快照为基线，跨版本与真机组合仍需逐项联调。Claude Desktop 接管适配 Windows 版 1.18286.0，要求桌面解锁、原会话打开。CodeBuddy 桌面适配 CN 1.106.1 与 coding-copilot 3.10.0，历史文件约每 1.2 秒轮询一次，格式随 IDE 版本变化。扩展的远程新建仅接受已授权项目中的文本首条消息。[Connector 限制](../connector/README.md) · [扩展支持表](../integrations/codebuddy-desktop/README.md)

**部署范围。** 多实例部署时，终端客户端与工作机的 relay 回调需落在同一 Go 实例。单实例恢复实验的样本量和网络条件也限制了可推广的结论。[终端与多实例](backend/s14-s24.md) · [实验范围](backend/recovery-demo.md)

## 技术文档

- [源码部署与备份](deployment/source.md) · [旧版 v0.2.0 安装包](deployment/release.md) · [Redis 与 RabbitMQ 健康检查](deployment/source.md#检查服务)
- [构建 Web 与桌面工作台](../integrations/agents-anywhere/README.md) · [Windows 按需启动](runweft-workstation.md)
- [多智能体编排、ACP 与 MCP](team-orchestration.md)
- [Codex 接管架构审查](runweft-codex-review.md) · [回归测试矩阵](regression-properties.md)

- [零基础学习手册 · S01–S07](learning/backend-s01-s07.md)
- [零基础学习手册 · S08–S13](learning/backend-s08-s13.md)
- [零基础学习手册 · S14–S24](learning/backend-s14-s24.md)
- [技术文档与接口表 · S01–S07](backend/s01-s07.md)
- [技术文档与接口表 · S08–S13](backend/s08-s13.md)
- [技术文档与接口表 · S14–S24](backend/s14-s24.md)
- [实验室部署与质量 · D01–D09](backend/d01-d09.md)
- [零基础部署教程 · D01–D09](learning/deployment-d01-d09.md)
- [异步统计与附件任务 · E01–E02](backend/e01-e02.md)
- [零基础消息队列教程 · E01–E02](learning/async-jobs-e01-e02.md)

- [在线 PRD](https://youngsgao.github.io/RunWeft/docs/prd/)
- [需求清单](https://youngsgao.github.io/RunWeft/docs/prd/#requirements)
- [完整 Markdown 方案](prd/spec.md)

## 文档网站

静态 HTML、CSS 和 JavaScript，无需安装依赖或构建。各项需求由原始方案生成，支持关键词搜索、模块/阶段组合筛选、详情面板和需求独立链接。

需要 Node.js 20 或更新版本运行本地开发工具：

```sh
npm ci --prefix integrations/codebuddy-desktop
npm run dev
```

在 `http://127.0.0.1:4173/` 浏览项目首页，通过「需求与技术方案」进入可搜索的需求与架构说明。

更新内容时修改 `docs/prd/spec.md` 和 `scripts/sync-spec.mjs` 中的展示元数据，再执行：

```sh
npm run sync
npm test
```

GitHub Pages 使用 `main` 分支根目录发布，`.nojekyll` 保留 ES module 与静态数据。页面样式、脚本和演示素材随仓库发布。
