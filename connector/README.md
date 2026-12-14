# RunWeft Connector

RunWeft 的执行端。它运行在拥有工作目录和 Agent Runtime 的工作电脑上，通过 HTTP/WebSocket 连接 RunWeft Server，在本机执行任务并把运行状态同步回服务端。手机和网页通过 Server 访问这台工作电脑。

本目录是 [Agents Anywhere Connector](https://github.com/anywhere-labs/Agents-Anywhere/tree/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector) 的派生版本（Apache License 2.0，见仓库根目录的 [NOTICE](../NOTICE)）。保留上游的英文技术说明作为参考：[UPSTREAM-README.md](UPSTREAM-README.md)。

## 支持的 Runtime

Connector 默认注册以下 Runtime。连接本机官方 CLI，CLI 的安装与登录由各产品自己管理：

| Runtime | 启动方式 |
| --- | --- |
| Codex | 内置 `openai-codex` SDK |
| Claude | `claude-agent-sdk` |
| DSH | 上游 DSH Bridge |
| Pi | ACP（需先运行 `prepare-pi`） |
| CodeBuddy Code | `codebuddy --acp` |
| Hermes / Command Code / OpenCode / Antigravity / MiniMax Code / MiMo Code | 本机官方 ACP 入口 |

## 配合团队使用

- 在工作台选择「新会话 → 多智能体编排」，把已上线的设备和项目分给不同角色。可以使用[自定义 ACP 程序](../docs/team-orchestration.md)或接入独立的 [Agent Platform](../docs/agent-platform.md)。
- Codex、Claude 读取各自的模型目录。Antigravity 等 ACP 程序在项目准备完成后返回模型和推理档位。已有会话须处于可写状态才能修改。
- Codex 的发送、排队、修改设置与中断分别检查当前窗口的控制能力。参见[投递记录与接管](../docs/runweft-workstation.md#接管-codex)。

## 环境要求

- Python 3.12 或更新版本
- [uv](https://docs.astral.sh/uv/)（安装：`powershell -c "irm https://astral.sh/uv/install.ps1 | iex"`，macOS/Linux 用 `curl -LsSf https://astral.sh/uv/install.sh | sh`）
- 能访问 RunWeft Server 的网络
- 要使用的 Agent CLI（例如 CodeBuddy Code）已安装并在 PATH 中，或在 Runtime 配置里填写绝对路径

## 安装

在仓库根目录进入 `connector/` 并同步依赖（依赖安装在 `connector/.venv`，不会污染系统 Python）：

```powershell
cd connector
uv sync
```

```bash
# macOS / Linux
cd connector
uv sync
```

## 配对到 Server

配对把本机注册为 RunWeft 的一台设备。运行配对命令，终端会显示六位配对码，并等待网页确认：

```powershell
uv run anywhere-cli pair http://127.0.0.1:8080 --no-start
```

1. 终端出现 `Pairing code: XXXXXX` 后，打开已部署的 RunWeft 网页并登录。
2. 在侧栏「设备」旁点 **＋**，选择「使用配对码」，输入六位码并给设备命名。
3. 终端显示 `Saved connector config` 即配对完成。凭据保存在 `~/.agents-anywhere/connector.json`，可用 `--config` 指定其他路径。

配对接口需要已登录的用户执行确认（`POST /api/v2/pairing/claim`）。没有部署 Web 工作台的环境，可以用同一账号的 Bearer 令牌调用该接口完成认领，字段为 `{"code": "<配对码>", "name": "<设备名>"}`。

## 启动

配对完成后启动 Connector（一直运行，保持终端打开，或用下面的后台方式）：

```powershell
uv run anywhere-cli start
```

首次启动后，到网页的设备页刷新 Runtime 列表，添加要使用的 Agent（例如 **CodeBuddy Code**）。如果 Connector 在 PATH 中找不到 CLI，在 Runtime 配置里填写可执行文件的绝对路径。

CodeBuddy 的完整安装、登录与验收步骤见 [CodeBuddy 远程使用指南](../docs/backend/codebuddy.md)。

## 后台运行

CLI 实例跟随终端会话，关闭终端即断开。长期运行建议交给系统服务管理：

- **Windows**：用任务计划程序在登录时运行 `connector\run.cmd`（见下方示例），或用 [NSSM](https://nssm.cc/) 注册为服务。
- **macOS / Linux**：参考 `run.sh`，用 systemd 或 tmux/screen 托管。
- 同一个系统用户同时只能运行一个 Connector 实例。若桌面客户端内置的 Connector 正在运行，先在系统托盘退出，再启动 CLI 实例。

Windows 任务示例（`connector\run.cmd`）：

```bat
@echo off
cd /d %~dp0
uv run anywhere-cli start
```

## 数据与日志

- 配置：`~/.agents-anywhere/connector.json`（`--config` 或 `AGENT_CONNECTOR_CONFIG` 可覆盖）
- 同步状态与附件：`~/.agents-anywhere/<connectorId>/<runtimeId>/`
- 启动冲突记录：`~/.agents-anywhere/connector-runtime.json`
- 调试日志：启动命令加 `--debug`

首次使用会从旧版 `~/.agent-server` 目录做一次本地数据迁移，旧数据保留不动。

## 常见问题

| 现象 | 排查 |
| --- | --- |
| 网页显示设备离线 | Connector 进程是否还在运行；Server 地址与端口是否可达；配对配置是否指向这个 Server |
| `pairing ended with status: expired` | 配对码超过有效期（默认 600 秒），重新运行 `pair` |
| `connector_already_running` | 同一用户已有 Connector 实例，先退出桌面端或旧终端实例 |
| 设备在线但没有目标 Agent | 在设备页刷新并添加 Runtime；确认 CLI 在 PATH 中或配置了绝对路径 |
| 添加 CodeBuddy 后提示登录 | 在运行 Connector 的同一系统用户下打开 `codebuddy` 完成登录 |

### 接管 Claude Desktop 的 Code 会话

在 Windows 上，用 Claude Desktop 的 **Code** 标签页打开原会话，待首轮消息同步到 RunWeft。在 Agents Anywhere 打开同一会话，开启「接管」并发送文本。Connector 按会话 ID 将消息提交到原窗口，并从同一份本地记录同步回复。

需要保持 Windows 解锁、原会话打开且输入框可用。收到焦点错误时，把原 Claude Desktop 窗口移到前台并点一下输入框。会话空闲时，可以在 Agents Anywhere 的下拉框中选择 Claude Desktop 提供的模型、推理强度和权限模式。接管后，可在会话中对同步过来的原生工具审批选择「批准」或「拒绝」。「批准」只允许本次工具调用。Connector 只有在原窗口的审批卡片与该会话记录里的工具和参数匹配时才显示可操作的卡片。权限模式变更的额外确认、其他弹窗和附件在 Claude Desktop 处理。此流程适配 Claude Desktop 1.18286.0。

## 开发与测试

```bash
cd connector
uv sync
uv run pytest -q          # 上游测试套件
uv run ruff check .       # 代码检查
```

运行时协议、Runtime、Server 通道等模块说明见 [UPSTREAM-README.md](UPSTREAM-README.md#layout)，契约文档在[上游 contracts 目录](https://github.com/anywhere-labs/Agents-Anywhere/tree/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/contracts)。
