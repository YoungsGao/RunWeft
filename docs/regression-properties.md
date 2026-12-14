# RunWeft 缺陷回归与属性测试

范围包括仓库截至 `bdbf93a` 的提交、CHANGELOG 以及本次工作区里能追溯的接管和 Agent Platform 修复。每一行说明可能变化的输入和必须保持的结果。属性测试与已知故障的固定样例一起运行。

| 曾经出现的问题 | 在不同输入下必须成立的条件 | 测试入口 |
| --- | --- | --- |
| Windows 原窗口正在运行，客户端却显示空闲的发送按钮 | 生成扩展盘符、空格、中文和转义字符路径，验证只读索引指向同一个库。仅相同线程与回合能够请求打开原窗口，跳转不触发停止或发送 | [Windows 路径与跳转](../connector/tests/test_codex_sync_properties.py)、[控制权限](../internal/server/ownership_properties_test.go) 和 [按钮组合](../tests/client-properties.mts) |
| 账号设置保存密码返回 404 | 随机生成新密码和盐，拒绝无效值。仅当前账号的密码改变，保留当前登录和设备配对，撤销其他登录，两个会话同时修改时只有一个成功 | [改密属性测试](../internal/server/password_integration_test.go) |
| 原窗口已启动，转交记录仍在排队 | 改变时间线与回执到达顺序，保留有关联的用户消息回合 ID，拒绝错误角色、错误 ID 和缺少回合的记录。已启动状态不可回退 | [投递与目录](../internal/server/ownership_properties_test.go) 和 [协议投影](../connector/tests/test_takeover_properties.py) |
| 重复目录更新或旧快照导致错误操作 | 目录内容未变化时不重复广播，保留会话覆盖，线程或回合变化后拒绝过期操作 | [Go 端](../internal/server/ownership_properties_test.go) 和 [客户端](../tests/client-properties.mts) |
| 接管后发送被阻塞，或切换路由导致重复发送 | 在 IPC 明确未投递、切换控制端、响应丢失等组合下，一次提交最多执行一次有可能送达的写入。未知结果不会自动改走另一个通道 | [接管属性](../connector/tests/test_takeover_properties.py) |
| 独立窗口收到第一条消息后后续发送卡住 | 随机回放、重用消息 ID 和变更内容。原生排队回执释放发送占用，同一 ID 只派发一次，不同内容返回冲突 | [MySQL 回放](../internal/server/delivery_properties_test.go) |
| 接管后停止不可用、误报成功或中断了更新的回合 | 变换线程页、失效游标、活动状态、所有者和回合 ID。仅能中断已匹配的活动回合，确认失败保留未知状态。外部回合不启用本地 SDK 的引导操作 | [接管属性](../connector/tests/test_takeover_properties.py) |
| 独立连接器已运行时桌面工作台再次争抢设备 | 组合 32 种桌面桥接能力，托管版本隐藏本地接管、环境部署和配对操作，保留登录与窗口能力。普通版本保持原行为 | [客户端补丁](../integrations/agents-anywhere/client.patch) 中的 runweft-remote.test.mjs |
| 忙碌时输入文字让停止入口消失，人工确认时无法继续 | 穷举 5 个阶段值和 1,024 种标志位组合。可停止时恰有一个可用位置，排队或补充说明时保留发送入口，终态禁用输入 | [客户端状态组合](../tests/client-properties.mts) |
| 断开 IPC 后本地历史变化未被及时发现，旧状态覆盖新回合 | 随机追加和空轮询，刻意保持文件时间不变。只读取变化的文件，重复读取不产生重复增量。延迟返回的旧状态不覆盖新回合 | [增量同步](../connector/tests/test_sync_properties.py) 和 [接管属性](../connector/tests/test_takeover_properties.py) |
| 单条超大记录使历史同步持续失败 | 生成不同 UTF-8 内容并移动字节阈值。只有超限项变为摘要，保留顺序、标识、原文哈希和本地原始内容。另有真实 16 MiB 边界样例 | [同步属性](../connector/tests/test_sync_properties.py) 和 [固定样例](../connector/tests/test_runweft.py) |
| Windows 目录被临时锁定，日志写入互相干扰 | 随机注入 Win32 5、32、33 和永久错误。失败时不可见半个目录。两个日志写入者交错写入和去重后，序号连续 | [同步属性](../connector/tests/test_sync_properties.py) |
| Windows 普通文件被判定为 Codex 可执行文件 | 变换后缀和大小写，模拟 X_OK 一律成功的环境，普通文本格式仍被拒绝 | [同步属性](../connector/tests/test_sync_properties.py) |
| 角色、预算或演练设置跨任务泄漏，审查角色被错误覆盖 | 生成每个角色的提供方、指令和预算，确认只影响本次运行，拦截非法组合和越限预算 | [编排属性](../connector/tests/test_platform_properties.py) |
| 事件重放导致工作流倒退、等待人工确认的通知丢失 | 随机选择丢失确认的位置，检查游标只在持久化成功后推进。乱序、重复、跨运行批次不能覆盖最新有效版本 | [编排属性](../connector/tests/test_platform_properties.py) 和 [服务端投影](../internal/server/delivery_properties_test.go) |
| 老 SQLite 库含 started_at 等附加列时启动失败 | 枚举三种历史列的全部组合，验证创建和重复启动阶段都保留同一条记录 | [平台补丁](../integrations/agents-anywhere/platform.patch) 中的 test_stage_attempts_accept_legacy_columns |
| CodeBuddy 写入中断、桌面回执丢失、重复内容误匹配 | 改变已有同文消息数、重启和轮询次序、请求终态及截断位置。只能关联本次消息，重复确认只结束一次回合 | [桌面桥接](../integrations/codebuddy-desktop/dispatch.property.test.js) |
| 回复流、工具卡片或审批状态异常，切换服务后凭据混用 | 插入未知内容块，轮换等待状态和服务地址。可见内容和 ID 保持稳定，服务凭据隔离 | [桌面桥接](../integrations/codebuddy-desktop/dispatch.property.test.js) |
| 首页旧深链二次点击失效，源文件 NUL 残留，CI 漏装扩展依赖 | 对全部需求 ID 重放首次访问与页面内跳转，验证发布源文件编码和所有扩展运行依赖的锁定、安装顺序 | [站点与发布](../tests/site-regressions.test.mjs) |

## 复现

在仓库根目录运行。Node 24 支持直接运行客户端 TypeScript 测试。建议给 uv 指定单独的 UV_PROJECT_ENVIRONMENT，避免修改正在运行的工作台环境。

~~~powershell
go vet ./...
go test -count=1 ./...
npm ci --prefix integrations/codebuddy-desktop
npm test
npm run test:client
$env:UV_PROJECT_ENVIRONMENT = Join-Path $env:TEMP 'runweft-test-venv'
uv run --project connector --locked python -m pytest -q connector/tests
uv run --project connector --locked python -m unittest discover -s tests -p 'test_*.py'
~~~

Go 的 MySQL 测试依赖 AA_TEST_MYSQL_DSN，测试会创建和移除随机命名的测试库。缺少相关依赖时请查看 `go test -v` 的跳过记录。100 路并发测试使用独立的模拟引擎，参数见 [平台测试说明](agent-platform.md)。配套平台仓库的控制 API 测试需要在 WSL 的平台 Python 环境中执行。应用客户端补丁后，在客户端仓库运行 node --test desktop-workbench/renderer/test/runweft-remote.test.mjs 检查托管启动。

Hypothesis 失败时会缩小输入。保留最小反例，必要时加上 `--hypothesis-seed=<seed>` 重放。数据库用例使用固定的 PCG 种子。CI 运行连接器属性、协议兼容、MySQL、Node 和客户端状态测试。实际桌面进程、模型费用和外部服务的可用性仍需单独验收。

## 编排与跨设备交接

- [依赖图与调度](../internal/server/teams_integration_test.go) 生成不同长度和逆序的有效依赖链，再加入环或悬空引用。MySQL 用例验证双设备汇总、相同请求重放、命令校验、原回合停止、重启后人工确认与失败传播，以及授权隔离和撤销。
- [真实 Connector 与 ACP 测试](../internal/server/team_acp_test.go) 启动两个 Connector 及临时 ACP 子进程，检查 MCP 创建、重放、等待新回合、续发、查找文件、跨设备传递。提供静态构建目录后还会执行[浏览器验收](../tests/team-workbench.cjs)。变量见[编排指南](team-orchestration.md)。
- [编排窗口](../tests/team-workbench.cjs) 检查打开时读取设备和模板，同设备、同实例、同项目的节点共享模型目录。跨设备交接、手机宽度、刷新恢复、断网重试、停止、复用和撤销令牌均通过浏览器操作。设置 AA_TRACE_DIR 可保存测试截图。耗时用固定回答的 ACP 程序测量，不代表在线模型生成速度。
- [Codex 编排设置](../tests/team-workbench.cjs) 覆盖仅在推理档位上提供选择标识、没有默认档位、直接选择模型、节点权限隔离与切换设备重置。[Connector 属性测试](../connector/tests/test_codex_sync_properties.py) 验证线程实际配置回显、默认权限不被当作主动设置下发、补读不串回合、不覆盖待生效选择。
- [ACP 属性测试](../connector/tests/test_acp_engine.py) 对任意模型和强度验证创建与已有会话的配置一致，并拒绝冲突选择。[双设备测试](../internal/server/team_acp_test.go) 检查推理菜单能力、提交组合选择和状态回读。[浏览器测试](../tests/team-workbench.cjs) 覆盖项目级模型、Claude 默认与指定模型、手机宽度下更换子会话强度。
- [运行状态](../internal/server/teams_integration_test.go) 检查同名运行实例不能跨设备混用，摘要不泄露节点配置，普通列表保留完整方案，空闲扫描不改时间戳，停止唤醒订阅并释放资源。
- [本机 Agent](../connector/tests/test_team_agents.py) 使用随机参数验证远程配置无法覆盖已安装的程序。[DSH 定时器](../connector/tests/test_dsh_quarantine.py) 模拟连续提前唤醒，验证刷新请求必须在解除隔离时间之后发出。

## 精简范围

已删除旧版迁移适配器、废弃本地配置存储、未参与收集的迁移测试以及闲置依赖。需要考古时可通过 Git 的 `bdbf93a:connector/connector/_reference` 等历史路径查看。现有协议、公开命令、历史数据迁移和测试入口继续保留。测试使用的 contracts 目录只含从固定上游版本提取的 JSON 样例和模式，来源见 [NOTICE](../NOTICE)。
