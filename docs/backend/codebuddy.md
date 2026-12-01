# 用 RunWeft 远程运行 CodeBuddy Code

> 本仓库已内置 [RunWeft Connector](../../connector/README.md)（派生自上游冻结版）。下文的 `$source` 指向本仓库的 `connector` 目录即可，不再需要上游克隆。

要在手机上继续 **CodeBuddy CN 桌面已有的对话**，请使用[桌面续聊扩展](../../integrations/codebuddy-desktop/README.md)。下文介绍从网页或手机新建 CodeBuddy Code CLI 会话的流程。

2026-11-28 在 Windows 上联调了桌面续聊。CodeBuddy CN 1.106.1 的原生对话已经有一问一答，扩展配对后同步了两条记录。从 RunWeft 电脑端接管并发送第二轮消息后，在原来的 CodeBuddy Agents 窗口看到回复，Go 服务端的同一份 Timeline 增至四条。手机当时位于其他网络，本次记录覆盖电脑端往返。

网页或手机把任务发给 Go Server，Go Server 找到工作电脑上的 Connector，Connector 用 `codebuddy --acp` 启动 CodeBuddy Code。CodeBuddy 在工作电脑上读写项目文件，其会话输出通过 Connector 回到 Timeline。

```mermaid
flowchart LR
    A[网页或手机] <-->|HTTP 和 WebSocket| B[Go Server]
    B <-->|设备 WebSocket| C[工作电脑上的 Connector]
    C <-->|ACP 标准输入输出| D[CodeBuddy Code CLI]
```

PRD 固定的 Connector `98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008` 已注册 `codebuddy`，本仓库的 [connector/](../../connector/README.md) 即该版本的派生。它和其他 Runtime 一样走 Go Server 的发现、配置、项目和会话接口。`native_inventory=False` 表示此接入面向从 RunWeft 新建的会话。原来在 CodeBuddy IDE 或 CLI 里的会话继续在其原界面使用。 [CodeBuddy 定义](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/acp/profiles/codebuddy/definition.py) · [官方 ACP 文档](https://www.codebuddy.cn/docs/cli/acp)

## 1. 安装 CLI 并登录

在要运行任务的 Windows 电脑上打开 PowerShell。已装 CLI 时直接核对版本。在其他电脑首次安装时使用官方 npm 包。 [官方安装指南](https://www.codebuddy.cn/docs/cli/installation)

```powershell
# 已验证 ACP 握手的版本，已安装时可跳过这一行
npm.cmd install -g @tencent-ai/codebuddy-code@2.187.0
$codeBuddy = Join-Path (npm.cmd prefix -g) 'codebuddy.cmd'
& $codeBuddy --version
& $codeBuddy
```

在 CodeBuddy CLI 里按它的提示完成登录，选你日常使用的账号。登录后先在 CLI 里发一句「只回复 OK，不使用工具」。看到 `OK` 后退出 CLI。CodeBuddy 的认证保留在工作电脑，由 CLI 管理。

可以在仓库根目录用本项目的检查脚本确认 Connector 能启动该 CLI 并创建 ACP 会话。`$source` 指向本仓库的 `connector` 目录。首次使用前先在 `connector` 下执行 `uv sync`。

```powershell
$source = Join-Path (Get-Location) 'connector'
uv run --project $source python .\scripts\lab\check_codebuddy.py --cli-path $codeBuddy
```

看到 `ACP session/new passed` 就可以继续配对。退出码 `2` 表示 CodeBuddy CLI 还需要在本机登录。脚本只做握手和临时会话检查。

## 2. 把 Connector 配对到 Go Server

到 `http://127.0.0.1:8080/` 登录自己的 Go 部署。用 PowerShell 检查 Server 是否可用，并为这个绑定选一个单独的配置文件。下面的命令准备好绑定后会退出。

```powershell
$origin = 'http://127.0.0.1:8080'
Invoke-RestMethod "$origin/api/v2/health/ready"
$binding = Join-Path $env:USERPROFILE '.agents-anywhere\go-codebuddy.json'
uv run --project $source anywhere-cli pair $origin --config $binding --no-start
```

1. 终端会显示设备配对码。到网页侧栏「设备」旁的 `+`，继续使用命令行并给设备命名，选择「使用配对码」，填入终端显示的六位码。
2. 看到终端显示 `Saved connector config` 后，如果桌面客户端仍管理本机 Connector，先用系统托盘的「退出」结束该实例。同一 Windows 用户一次只能运行一个 Connector。后续可按下面的命令启动刚配对的实例。
3. 保持运行命令的终端打开。网页里对应设备的圆点变绿即表示已上线。如果已经有同一个 Go 服务的 CLI 配置，可以直接在下方命令中把 `$binding` 换成现有配置文件。

```powershell
uv run --project $source anywhere-cli start --config $binding
```

这台电脑在验证时的桌面端 Connector 连接的是外部服务，且未注册 CodeBuddy。这里的命令用单独配置绑定自建 Go Server。要切回桌面端绑定，可在终端按 `Ctrl+C` 停止 CLI 实例，再打开桌面应用。

## 3. 从网页或手机发任务

1. 在 Go 网页点刚上线的设备，刷新 Runtime 列表，添加 **CodeBuddy Code** 并打开它的开关。如自动找不到 CLI，在配置里填 `$codeBuddy` 展开的绝对路径。
2. 新建会话，选这台设备、**CodeBuddy Code** 和工作电脑上的一个测试项目。发「只回复 `AA-CODEBUDDY-OK`，不要使用工具」。网页出现这个标记后，在同一会话再发一句，验收远程首轮和续聊。
3. 手机也登录同一个 Go Server 和同一个账号，再打开这条会话。手机应该能看到同一份 Timeline。使用扫码登录时，先在电脑浏览器用手机也能访问的地址打开网页，再点「手机连接」生成二维码。当前 Windows 局域网部署使用电脑局域网地址和端口 `18080`。`127.0.0.1` 在手机上指向手机自己。 [部署手册](d01-d09.md)

| 看到的现象 | 先检查什么 |
| --- | --- |
| 设备灰色 | CLI 是否还在运行，是否配到了当前打开的 Go Server |
| 设备在线但没有 CodeBuddy | Connector 是否来自上述固定版本。运行检查脚本可以区分旧 Connector 和 CLI 启动问题 |
| 能添加 CodeBuddy，开始会话提示登录 | 在运行 Connector 的同一 Windows 用户下打开 `codebuddy`，完成 CLI 登录后重开会话 |
| 电脑正常，手机看不到 | 手机是否能访问同一个 Server 地址，以及是否登录了网页使用的同一账号 |

## 4. 后端走的接口

| 步骤 | Go API | Connector 或 CodeBuddy 的动作 |
| --- | --- | --- |
| 设备发现 | `POST /api/v2/connectors/{id}/runtime-types/discover` | `runtime.discover` 报告 `codebuddy` 的描述和配置 schema |
| 新增并启用 | `POST /api/v2/connectors/{id}/runtimes` | 校验 `cliPath` 等本地配置，启动 Runtime 实例 |
| 准备会话 | `POST /api/v2/runtime-workflows/preparations` | 校验工作目录，启动 ACP 进程，执行 `initialize` 和 `session/new` |
| 发首条消息 | `POST /api/v2/runtime-workflows/creations` | 建立平台会话绑定，提交第一条 prompt |
| 续聊与显示 | `POST /api/v2/sessions/{id}/runtime/messages` 和会话 WebSocket | CodeBuddy 返回 ACP 更新，Connector 转成 Timeline 事件，Server 保存并推给客户端 |

Go Server 管设备鉴权、转发与持久化。Connector 管本机进程和 ACP。CodeBuddy 自己管模型配置、认证和任务执行。设备页显示 Runtime「运行中」表示 Connector 已启动对应的 Runtime，首次 ACP 会话仍要通过 CodeBuddy 的认证检查。

## 5. 验证记录

- Windows 实装 `2.187.0`，冻结版 Connector 成功启动该 CLI 并完成 ACP `initialize`。实际 `session/new` 返回 `agent_authentication_required`，真实模型回复待在工作电脑完成 CLI 登录后验收。
- [Go 端回归测试](../../internal/server/codebuddy_integration_test.go) 检查 `codebuddy` 的设备发现、实例启用和会话准备，并验证登录错误能通过 HTTP 状态查询到达客户端。测试用可控 Connector、真实 Go API 和独立 MySQL。
