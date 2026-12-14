# RunWeft 本机工作台

本文以 Windows 和 WSL 上已配置的单用户工作站为例。端口、设备名、计划任务和快捷方式均为示例配置。首次部署从[服务端启动说明](../README.md#启动-go-后端)开始。只使用自定义团队可直接查看[多智能体编排](team-orchestration.md)。

## 使用五阶段流程

1. 用[桌面启动脚本](../deploy/windows/Start-AgentsAnywhere.ps1)加载新版工作台，或打开[本机网页](http://127.0.0.1:18090/)。使用部署时创建的账号登录。在「设置 → 账号 → 重置密码」输入两次至少 8 个字符的新密码，点「保存密码」。当前浏览器保持登录，其他客户端需重新登录。
2. 新建任务，选择已配对设备和已登记的 Git 项目，选择任一 Agent Platform 入口，展开「编排团队」。首次建议勾选「模拟演练」。可以填写“检查登录表单在手机上的可用性，保留现有校验，列出验收结果”。真实模式是默认值，会调用配置的模型。
3. 调研可选 Antigravity、Codex、Claude，架构可选 Claude 或 Codex。开发由 Codex 负责，项目检查通过后由隔离的 Codex 审查，最后交给 Antigravity 验收。各入口都启动完整流程。可以分别写交付要求、设置 Claude 美元预算、命名并保存方案。预算仅针对 Claude。方案保存在当前客户端本地，按连接器区分。桌面和浏览器各自保存。
4. 碰到等待人工确认的阶段，在会话里补充信息继续。已完成或已中止的任务可通过新建任务复用团队。
5. 正式运行使用已提交的 Git HEAD。项目检查从已提交的 `ap.project.toml` 或 WSL 的 `$AP_HOME/projects/<仓库名>.toml` 读取，命令在 WSL 工作区执行。只运行可信项目。浏览器或 API 验收需要配置应用启动方式。下面是配置示例。

~~~toml
[project]
test = "python3 -m unittest discover -v"

[app]
start = "python3 -m http.server {port} --bind 127.0.0.1"
ready_url = "http://127.0.0.1:{port}/"
ready_timeout_s = 15
~~~

## 接管 Codex

用桌面 **RunWeft 本地 Codex** 入口启动终端。在其他目录也可以运行下方命令。需要恢复已有线程时，先在原窗口停止并释放该线程，再追加 `-Thread <线程 UUID>`。

~~~powershell
& "$env:LOCALAPPDATA\RunWeft\service\Start-RunWeftCodex.ps1"
~~~

在工作台进入会话并接管。停止操作先核对活动回合 ID，再等待 Codex 确认中断。收到未确认的提示后，刷新核对最新状态再重试。已有独立窗口缺少可用控制通道时，纯文本发送可以进入原生队列，排队回执仅表示已入队。执行时间取决于原窗口。此类回合运行时，点击右下角「去原窗口停止」，会请求连接器所在电脑打开对应的 Codex 会话。到原窗口点击方形停止按钮后才会中断当前回合。这个操作不会删除会话或撤销已经排队的消息。若桌面应用未运行或不支持跳转，请手动切回原窗口。附件不走原生文本队列。超大的单条历史记录超过 15 MiB 时，工作台显示摘要，本地原始记录保留。

## 查看投递记录

在已接管的 Codex 会话中，等待发送的内容仍可在服务端队列里调整。转交后，展开输入区上方的「投递记录」查看时间、消息摘要和标识。显示最近 24 小时的投递和更早仍待确认的记录，最多 50 条，未确认的记录优先。每条保存最多 96 字符的摘要，跟随会话删除。历史范围从数据库迁移 006 启用时开始。

- “等待原窗口处理”表示 Codex 返回了原生排队回执。此时消息可能尚未开始。
- “已开始执行”表示收到包含回合 ID 的启动回执，或已观察到同一会话、同一消息 ID 的原生用户消息与回合。后续结果请看时间线。
- “结果未知”表示回执缺失。先核对原窗口，避免把同一内容作为一条新消息重复发送。重新打开会话会重新读取服务端状态。
- 更新界面后，停止、立即发送和插入运行中的消息会校验回合 ID。提示回合已变化时，请先核对新回合。

## 模型与原窗口

在「新建任务」或由 Connector 控制的 Codex 会话中选择模型和推理强度。单独由原窗口控制的会话会显示当前实际设置，设置需要在原窗口更改。输入框处于排队模式时，按 Enter 先交给 RunWeft。看到 Codex 原生队列回执后，请在原窗口查看执行情况，避免重复发送。

这套 Windows 工作站开启了原生队列。使用系统 Codex 时，Connector 优先查找本机桌面版安装目录中的有效 OpenAI 签名程序。显式指定的程序路径和强制使用 SDK 自带程序的设置优先。模型清单在读取时按 60 秒缓存刷新，失败后保留上一次结果，10 秒后可重试。未配置独立模型网关时，Connector 还会读取同一个 Codex Home 的可见模型缓存。新建任务页面在可见时每分钟刷新一次，重新聚焦也会请求。程序文件升级后需在空闲时重新启动 Connector 才能切换进程版本。

[架构审查与验证记录](runweft-codex-review.md)说明了现有接管边界和下一步升级顺序。

## 运行与维护

当前 Windows 用户登录时，计划任务 `RunWeft Workstation` 启动后台守护程序，约每 5 秒检查一次进程。关闭桌面窗口不会关闭服务。注销、休眠、关机会影响可用性。服务仅监听本机。Go 使用 18090，MySQL 使用 33190，WSL Agent Platform 使用 38012，共享 Codex 使用 39121 并校验令牌。默认关闭公开注册。连接器会把本地 Codex 历史同步到本机数据库。

~~~powershell
$root = "$env:LOCALAPPDATA\RunWeft\service"
& "$root\Test-RunWeft.ps1"
Get-ScheduledTask -TaskName 'RunWeft Workstation'
Get-Content "$root\logs\connector.log" -Tail 20
~~~

当前部署使用本目录同级的 `host.json` 描述本机依赖，示例见 [host.example.json](../deploy/windows/host.example.json)。守护程序依赖原有 Connector 虚拟环境、WSL 发行版、Agent Platform 源码及模型登录。移动这些目录或升级 Codex 后需重新检查。MySQL 文件位于 `service\data`，执行状态在 WSL 的 `$AP_HOME/ap.db`。备份时对运行中的 MySQL 使用一致性转储，对 SQLite 使用在线备份。建议将旧版桌面快捷方式及配置备份至 `service\backup`，恢复前先确保只有一个连接器拥有设备。

## 多智能体编排

新会话页面可进入[多智能体编排](team-orchestration.md)，创建跨设备团队、保存角色并管理 MCP 授权。

## 客户端和平台源码

[工作台构建指南](../integrations/agents-anywhere/README.md)列出了两份补丁的基线、构建命令和验收步骤。桌面端使用 `service/desktop`，Web 使用 `service/web`。Agent Platform 的数据库迁移和设备导入见[集成说明](agent-platform.md)。
