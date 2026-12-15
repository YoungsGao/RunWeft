# RunWeft Windows 执行端

这里以 Windows 单用户工作站为例。端口、计划任务和快捷方式均为示例配置。首次部署从[服务端启动说明](../README.md#启动-go-后端)开始。

## 首次配置

已配对并能打开桌面工作台的电脑直接跳到[开始任务](#开始任务)。只用浏览器且可以访问服务器 HTTPS 地址的用户，按 [Connector 指南](../connector/README.md)启动即可。下文介绍通过 SSH 按需启动的桌面方案。需要 PowerShell 7、Windows OpenSSH、uv、Python 3.13 和兼容的 Agents Anywhere 桌面程序。

1. 按[私网部署指南](deployment/private.md)准备服务器，确认远端回环端口 18090 可用。设置 SSH 别名，核对主机指纹，再确认无需交互即可登录。若已有 Connector 在执行任务，先等任务结束。不要让桌面自带的执行端与独立 Connector 同时运行。
2. 从仓库根目录执行以下命令。示例使用独立配置目录，保留已有 host.json。首次使用时，在 host.json 填入 CLI、桌面程序的绝对路径和实际 SSH 别名。若未配置共享 Codex 服务，请移除可选的 codex 键及相邻多余逗号。

~~~powershell
$base = "$env:LOCALAPPDATA\RunWeft"
$root = "$base\service"
$bin = "$PWD\connector\.venv\Scripts"
uv sync --locked --project connector
if ($LASTEXITCODE) { throw '安装 Connector 失败' }
New-Item -Type Directory -Force -Path $root,"$base\cpu" | Out-Null
Copy-Item deploy/windows/*.ps1,deploy/windows/runweft_host.py -Destination $root
if (!(Test-Path "$root\host.json")) { Copy-Item deploy/windows/host.example.json "$root\host.json" }
notepad.exe "$root\host.json"
~~~

3. 按[桌面构建步骤](../integrations/agents-anywhere/README.md#3-可选的-windows-桌面工作台)启用独立执行端模式，将渲染器 out 目录的内容放到 service\desktop，确保其中直接包含 index.html。已在运行的桌面程序须完全退出后再从新入口打开。
4. 在同一 PowerShell 窗口注册当前用户的计划任务。下例不带启动触发器，任务已存在时应先检查其操作路径，避免重复注册。

~~~powershell
$name = 'RunWeft Workstation'
$action = New-ScheduledTaskAction -Execute "$bin\pythonw.exe" -Argument ('"{0}\runweft_host.py"' -f $root) -WorkingDirectory $root
$settings = New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew -ExecutionTimeLimit ([TimeSpan]::Zero) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
$user = [Security.Principal.WindowsIdentity]::GetCurrent().Name
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive
if (!(Get-ScheduledTask -TaskName $name -ErrorAction SilentlyContinue)) {
    Register-ScheduledTask -TaskName $name -Action $action -Principal $principal -Settings $settings
}
& "$root\Start-AgentsAnywhere.ps1"
~~~

5. 等脚本建立隧道并检查就绪状态，最长等待约 90 秒。桌面自托管地址使用 http://127.0.0.1:18091 ，用已创建的服务器账号登录。首次配对可在同一 PowerShell 执行下列命令，再在已登录的网页「设备 → ＋ → 使用配对码」输入六位码。配对文件存在时先检查原绑定。

~~~powershell
$config = "$base\cpu\connector.json"
if (!(Test-Path $config)) {
    & "$bin\anywhere-cli.exe" pair http://127.0.0.1:18091 --config $config --no-start
}
~~~

后台任务会检测配对文件并启动 Connector。将桌面快捷方式的目标设为 PowerShell 7 的 pwsh.exe，参数使用下面这一行。直接点击原程序的 exe 会绕过启动脚本。

~~~text
-NoProfile -WindowStyle Hidden -File "%LOCALAPPDATA%\RunWeft\service\Start-AgentsAnywhere.ps1"
~~~

### 历史同步

Connector 的 syncExistingOnConnect 默认开启。配对前请确认该 Windows 用户可见的原生会话允许同步到目标服务器。原生扫描需要时间，完成后检查会话列表、所属项目和设备。打开历史会话后，按需选择「接管」。能否发送、中断或修改模型由原窗口和运行时能力决定。

如果历史缺失，依次核对登录地址、工作台账号、配对文件、Windows 用户、原生 Agent 目录及日志。同步只覆盖支持且能读取的原生来源。其他服务器保存的账号、团队进度、附件和独立历史需通过原服务器的数据库及文件备份恢复。保留原有数据目录，避免用重新配对反复生成设备。

## 开始任务

1. 登录 Windows 后，先通过[启动脚本](../deploy/windows/Start-AgentsAnywhere.ps1)打开 Agents Anywhere。隧道连接后也可访问[电脑网页版](http://127.0.0.1:18091/)。
2. 在「新会话」选择已配对的设备、项目和 Agent。简单任务可以直接发送。
3. 需要协作时打开[多智能体编排](team-orchestration.md)。默认执行后复核。需要完整研发分工时，在「载入方案」选择「研发交付」，核对角色和权限再启动。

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

工作站连接远端的 Go 和 MySQL 服务。桌面快捷方式通过 PowerShell 7 运行启动脚本，按需启动计划任务 `RunWeft Workstation`。任务使用当前用户的交互式令牌，允许手动运行，无登录触发器，已运行时忽略重复请求。关闭客户端后执行端仍在线。注销或关机后，再次打开客户端才能在手机上调用这台电脑。

- 将 [host.example.json](../deploy/windows/host.example.json) 另存为 `%LOCALAPPDATA%\RunWeft\service\host.json`。填写受信任的 SSH 别名和实际程序路径。SSH 需支持无交互连接，并提前确认服务器主机密钥。
- 计划任务使用 Connector 的虚拟环境运行 [runweft_host.py](../deploy/windows/runweft_host.py)。它每 5 秒检查 SSH 通道和执行端，把电脑回环端口 18091 转发到服务器回环端口 18090。手机通过服务器的 Tailscale HTTPS 地址访问。
- 桌面端静态资源放在 `service\desktop`。按[工作台构建指南](../integrations/agents-anywhere/README.md)启用独立 Connector 模式。配对信息保存在相邻的 `cpu\connector.json`，历史同步状态在 `cpu\agent-data`。
- 可选的共享 Codex 服务监听本机 39121 并校验 `service\secrets\codex` 中的令牌。不使用时可省略 `codex`。升级前请备份服务器数据库、附件与配置，并保留本机配对身份。

~~~powershell
$root = "$env:LOCALAPPDATA\RunWeft\service"
& "$root\Test-RunWeft.ps1"
Get-ScheduledTask -TaskName 'RunWeft Workstation'
Get-Content "$root\logs\connector.log" -Tail 20
~~~

检查结果中的 `Agents` 显示运行中实例数与启用实例数。旧流程数据见[迁移与回滚说明](team-orchestration.md#验证与升级)。
