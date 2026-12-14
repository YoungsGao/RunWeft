# RunWeft 多智能体编排

## 从新会话开始

进入「新会话 → 多智能体编排」。默认的执行、复核两个节点各自创建一个会话，复核会接收执行节点的最后一条助手消息。可以修改角色、设备、项目、Agent 实例、模型和职责。一个运行最多 16 个节点，并行上限 1 到 6。

- 使用 Codex 时，每个角色都可以单独选择「模型」「推理强度」「访问权限」。先选模型，再选该模型支持的强度。未标记推荐强度的模型会显示第一个可用档位，可自行调整。「默认模型」「默认权限」沿用设备设置。编排页打开时、窗口重新获得焦点时和可见时每分钟读取一次目录。目录加载失败可点「重新同步」。切换设备或实例会清除旧选择。权限随角色或方案保存，复用时请重新核对。MCP 执行令牌不能覆盖设备权限配置。
- 使用 Claude 时，先选模型再选推理强度。设备返回默认模型时，也可直接在默认模型上选择档位。每个角色独立保存模型和强度。
- 使用 Antigravity 或其他 ACP 程序时，先选设备和项目。编排页会短暂打开项目读取可选模型与强度，读取后取消准备，不发送任务。同一窗口中相同设备、实例和项目共用查询结果。更换项目后重新选择，模型有更新时点「重新同步」。如果程序要求登录或信任项目，先在「新会话」完成初始化。未提供推理档位的模型只能使用其自身设置。
- 在已接管的可写 ACP 子会话中，空闲时打开输入框下方的模型菜单，展开模型选择强度。窄屏点「设置」后再展开模型。
- 打开子会话后，模型和权限以可确认的运行记录为准。待生效的选择会保留。原窗口掌控的回合请在原窗口修改设置。
- 先检查项目。工作目录无法匹配或切换设备后存在多个候选时，需要手动选择，底部会提示缺少配置的角色编号。
- 同一个标签页内，刷新、切换窄屏或查看子会话后重新打开编排，可找回目标、节点和所选运行。草稿按账号存入当前标签页的 sessionStorage，可能包含项目路径和任务文本。使用「清空草稿」重置编辑器。跨设备复用请保存方案，方案不含本次目标。
- 「运行」和「MCP 授权」按需加载。页面加载失败可点「重新加载」。正在运行的任务遇到网络中断会自动重试状态读取。授权页可选中完整 MCP 地址，令牌只在生成时显示。

- 想复用一个角色，填写职责后点「保存为 Agent」。再从节点列表底部添加，或通过「载入方案」单独使用。保存到当前账号的同名方案会更新，已启动的任务始终使用启动时的版本。
- 想让多个角色同时工作，取消它们的前置依赖。汇总节点勾选所有需要读取的上游角色。上方的分组预览按依赖展示，并行上限仍然生效。建议并行写入使用不同的 Git 工作区。服务不会复制项目文件，也不会自动合并分支。
- 需要建议时，先选好第一个 Agent 和项目，输入目标，再点「让首个 Agent 拆解目标」。这会启动一次真实规划调用，使用该实例原有权限。规划提示要求只生成方案，无法替代只读权限。点击「载入建议并编辑」检查分工、项目和下游设备，再启动。模型没有输出有效的 JSON 时，可查看原始回复并手动编辑。规划任务本身不会触发建议中的子任务。
- 选择 ap-* 实例会运行完整的 Agent Platform 五阶段流程。多节点中可勾选「五阶段模拟」。模拟仍可能运行项目检查。固定流程的预算与角色配置还可以在原会话编辑器内设置。

## 执行与恢复

Go 服务在 MySQL 保存运行快照、依赖、节点状态和会话绑定。调度器在状态变化时通过事务和行锁领取就绪节点，网络调用在提交后执行。关闭浏览器不影响运行。设备离线时未派发的节点等待上线。跨设备传递内容包含团队目标、当前职责和直接依赖的最终回复，每个依赖最多 12000 个 Unicode 字符。请在启动前确认允许发送到目标设备。工具调用与推理记录不作为节点交付。

运行页可以打开各节点的独立会话处理审批。Agent Platform 的 AWAITING_HUMAN 不会释放下游节点。失败节点的后继会跳过，独立分支继续执行。点击「停止团队」后服务停止派发待执行节点，并按各会话实际能力申请中断。Codex 还要验证原始回合 ID。没有确认结束时会提示检查子会话。已产生的文件改动保留。

创建请求带 requestId，重试相同请求会返回同一任务。服务重启后继续读取持久化的回合结束记录。提交过程中掉线且缺失回执时，状态显示待核对，服务等待实际结束事件，避免重复启动。若设备永久丢失，需要人工核对执行结果。查看「运行」可以找回最近 50 个任务，保留 runId 可通过 API 读取更早记录。

### 状态同步

任务提交、停止和子回合结束会唤醒对应的调度。服务启动时扫描未完成的任务，之后每 5 秒进行恢复检查，满 64 条时继续翻页。离线等待期间状态未改变就不会重写运行记录。

历史接口 GET /api/v2/teams/runs 支持 ?summary=1，仅用于显示最近记录的名称、时间、状态和目标摘要。省略此参数保留原有返回格式。读取单次运行时，客户端可将响应中的 version 带入下一次 GET /api/v2/teams/runs/{id}?after={version}。变化时返回完整状态，等待 4 秒无通知则返回 204，客户端继续等待。设备在线状态和审批也在重新读取时刷新。浏览器切页或关闭编排会取消等待，任务继续执行。

## 安装自定义 ACP 程序

现有实例的角色、模型和职责可以直接在客户端保存。需要新增本机程序时，由设备所有者在 Connector 运行账号的 ~/.runweft/agents.json 中添加条目，也可用 RUNWEFT_AGENTS_FILE 指向本机文件。JSON 为数组，以下路径请替换为本机已安装且受信任的 ACP 可执行文件。

~~~json
[
  {
    "agent_id": "local-review",
    "name": "本机审查",
    "protocol": "acp",
    "command": "D:\\Tools\\review-agent.exe",
    "args": ["acp"],
    "env": {},
    "enabled": true
  }
]
~~~

在没有执行中任务时重新启动 Connector，进入设备设置创建并启用 custom-local-review 实例。清单最多 48 项，agent_id 使用小写字母开头，允许数字和单个点、横线、下划线分隔。程序走 ACP stdio，命令使用绝对路径。请使用本机凭据存储并保护清单权限。启动参数与环境不通过远程实例配置下发。首次启动必须人工登录或授权的程序，请先在设备本机完成初始化。

## 外部编排客户端

在「MCP 授权」勾选设备。默认可读取这些设备的项目、Agent 和会话，任务执行、审批、文件及终端分别授权。启用文件和终端即允许直接在所选设备执行命令。即使不开终端权限，授予任务执行也可能让 Agent 以其已有的权限修改文件或调用工具。每个令牌有效期 30 天，服务端只存令牌摘要。撤销阻止后续调用，已提交的任务请在运行页停止。

使用支持 Streamable HTTP 的 MCP 客户端连接本机 http://127.0.0.1:18090/api/v2/mcp ，添加 Authorization 请求头，值为 Bearer 加空格和令牌。不要把令牌放入 URL、对话或项目配置。远程客户端使用自己部署的 HTTPS 服务地址，当前工作站仍只监听回环接口。与同一服务配对的多台 Connector 可以相互交接任务。协议支持 initialize、notifications/initialized、ping、tools/list、tools/call。可见工具随授权变化。

| 授权 | 工具 |
| --- | --- |
| 读取 | list_devices、list_agents、list_projects、list_sessions、read_session、wait_session、read_team |
| 任务执行 | create_session、send_message、stop_session、start_team、stop_team |
| 审批 | answer_approval |
| 工作区 | list_files、search_files、read_file、write_file、run_shell、list_terminals、open_terminal、terminal_read、terminal_write、close_terminal |

先查询设备、项目和实例 ID。create_session 需要已登记的 cwd 和首条 prompt，agent 为实例 ID。send_message 使用 text 和 delivery。建议提供稳定的 request_id。wait_session 可带上一次的 turn_seq 作为 after_turn_seq，最长等待 55 秒。超时返回 timed_out，不代表任务失败。停止 Codex 前先读 turn_id，并把它作为 expected_turn_id 传回。

start_team 接收 request_id、goal、parallel、nodes。下方也是 POST /api/v2/teams/runs 的请求示例。MCP 调用时将 plan 内的 nodes 和 parallel 提到顶层，并将 requestId 写成 request_id。每个节点的设备都必须在授权范围内。

~~~json
{
  "requestId": "example-run-001",
  "goal": "分析测试失败原因并独立复核",
  "plan": {
    "name": "跨设备诊断",
    "parallel": 2,
    "nodes": [
      {"id":"a","name":"定位","connectorId":"device1","projectId":"project1","runtimeId":"agent1","instructions":"只读分析","depends":[]},
      {"id":"b","name":"复核","connectorId":"device2","projectId":"project2","runtimeId":"agent2","instructions":"核对证据","depends":["a"]}
    ]
  }
}
~~~

## 验证与升级

启动时迁移到 007。降级前停止派发并检查运行中的会话，备份数据库、停服，然后执行 [007 回滚 SQL](../internal/server/schema/rollback/007_orchestration.sql) 并恢复 006 版本。回滚移除编排数据与 MCP 授权，保留独立会话。

设置 AA_TEST_MYSQL_DSN 指向可创建隔离测试库的 MySQL，AA_TEST_CONNECTOR_PYTHON 指向已安装依赖的 Python 绝对路径。运行以下命令。浏览器验证需要把 AA_TEST_TEAM_WEB 指向静态构建 out 目录，AA_TEST_PLAYWRIGHT 指向 playwright-core 模块，AA_TEST_CHROME 指向 Chrome。测试使用两个独立的 Python Connector 进程、临时项目及提供确定输出的 ACP 程序，不调用收费模型。

~~~powershell
go test -count=1 ./internal/server -run 'TestTeam|TestMySQLTeam|TestMySQLTool'
go vet ./...
npm run test:client
npm test
Set-Location connector
uv run --locked pytest -q
~~~

当前兼容范围是 Go v2 服务和现有 Python Connector。这里未实现 v3 原生 AAP 进程、MeshCall 传输、云盘、跨账号共享或 OAuth 动态授权。MCP 使用设备范围令牌，编排通过独立会话和显式依赖执行。
