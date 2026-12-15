# 续栈 RunWeft

**RunWeft 是一个自托管的编程 Agent 工作台。** 你可以在同一个界面中管理多台电脑上的 Codex、Claude 和其他编程 Agent，从浏览器继续已有会话，也可以把一个目标分给多个 Agent 并行处理。

[项目展示](https://youngsgao.github.io/RunWeft/) · [快速开始](#快速开始) · [部署指南](docs/deployment/source.md) · [编排手册](docs/team-orchestration.md) · [架构与开发](docs/architecture.md) · [更新日志](CHANGELOG.md)

[![CI](https://github.com/YoungsGao/RunWeft/actions/workflows/quality.yml/badge.svg)](https://github.com/YoungsGao/RunWeft/actions/workflows/quality.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

## 用 RunWeft 做什么

- **跨设备继续工作。** 在电脑上开始排查问题，离开工位后用手机查看工具输出、补充要求，或处理等待确认的操作。回到电脑时，继续使用同一个会话。
- **集中管理项目和 Agent。** 按设备、项目和会话查找任务。每个项目使用所在电脑的文件、开发环境和已登录的工具，无需把整个工作区搬到服务器。
- **让多个 Agent 协作。** 给不同角色指定模型、权限和前置任务。独立任务并行执行，依赖它们的角色在结果到齐后继续。常用角色和分工可以保存复用。
- **跟踪消息和执行结果。** 查看消息是否仍在排队、已经开始执行或等待确认。浏览器重连后补读错过的内容，服务端保留团队进度和子会话记录。
- **连接外部工具。** 通过 MCP 令牌向外部客户端开放指定设备的能力，分别授予读取、执行、审批及工作区权限。可随时撤销令牌。

<details>
<summary>查看一次真实 Codex 任务的回放</summary>

下面的回放根据服务端记录制作，展示 Agent 如何读取项目说明、生成报告并检查写入结果。

![Codex 会话回放](docs/demo/codex-replay.gif)

</details>

## 如何用三个 Agent 审查代码

在「新会话 → 多智能体编排」填写目标，例如“检查这个项目，给出最值得优先修复的三个问题，以及验证修复的方法”。把并行上限设为 2，安排三个角色。

| 角色 | 任务 | 开始条件 |
| --- | --- | --- |
| 架构分析师 | 检查模块依赖，标注风险所在的文件 | 立即开始 |
| 性能分析师 | 查找可能的慢路径，提出测量方法 | 立即开始 |
| 技术负责人 | 对照两份分析，按影响和成本列出修复顺序 | 两位分析师均已完成 |

三个角色可以使用同一台电脑上的不同会话，也可以分布在多台设备上。每个角色都有自己的会话，便于核对依据和处理审批。**跨设备交接传递最终回复，项目文件需要自行同步。** 并行改写代码时建议使用独立工作区。

日常任务可直接使用「执行与复核」。完整项目可载入「研发交付」，依次安排调研、设计、开发、审查与验收。也可以让首个 Agent 提议分工，核对后再启动。每个团队最多 16 个角色，并行上限为 1 至 6。模型拆解与执行都可能产生费用。[了解分工、停止与恢复](docs/team-orchestration.md)

## 工作原理

```mermaid
flowchart LR
    UI["手机浏览器 / Web / 桌面工作台"] <--> S["RunWeft 服务端"]
    MCP["已授权的 MCP 客户端"] --> S
    S <--> A["工作电脑 A · Connector"]
    S <--> B["工作电脑 B · Connector"]
    A --> P["本机 Agent 与项目"]
    B --> Q["本机 Agent 与项目"]
```

| 组件 | 职责 |
| --- | --- |
| 工作台 | 登录、选择设备与项目、发送消息、查看时间线、审批操作和管理团队 |
| Go 服务端 | 校验账号与设备权限，调度任务，向各客户端同步状态 |
| Connector | 运行在项目所在电脑，主动连接服务端，调用本机工具并同步可读取的会话 |
| MySQL 与附件卷 | 保存账号、会话、回执、团队状态、后台任务和附件 |
| Redis | 协调设备连接，在服务实例之间转发请求与事件 |
| RabbitMQ | 分发用量统计、图片缩略图等后台任务 |

项目目录留在工作电脑。同步的会话、工具输出、审批信息和附件会传到服务器，模型请求还会发给所选模型服务。部署前请确认数据范围、工具权限和模型供应方符合项目要求。

## 支持哪些 Agent

| 接入方式 | 可以做什么 |
| --- | --- |
| Codex | 新建或接管会话，查看投递记录，在控制权允许时停止当前回合 |
| Claude 与 Claude Desktop | 使用 Claude 运行任务，在兼容的 Windows 桌面环境中继续已有 Code 会话并响应审批 |
| ACP 程序 | 连接 Pi、CodeBuddy Code、Hermes 等，也可登记自定义程序 |
| DSH | 通过本机 Bridge 连接运行时 |
| CodeBuddy CN 桌面扩展 | 共享已有 IDE 对话，在已授权项目中远程新建文本对话 |

模型选择、推理强度、附件、审批和中断能力随运行时与会话控制权变化。原窗口持有控制权时，部分操作需要回到该窗口完成。[运行时配置](connector/README.md) · [桌面扩展兼容性](integrations/codebuddy-desktop/README.md) · [自定义 ACP 与 MCP](docs/team-orchestration.md)

## 快速开始

首次体验可在同一台电脑上部署服务、打开浏览器并连接项目。需要从其他设备访问时，为服务配置一个这些设备可达的 HTTPS 地址。

### 启动 Go 后端

准备 Docker Compose v2.24.4+ 和 Python 3.12+。使用浏览器工作台时，请先按[构建指南](docs/deployment/source.md#构建工作台)生成 Web 静态文件，构建环境使用 Git、Python 3.13 和 Node.js 24。完成构建后在 RunWeft 根目录执行以下 Bash 命令。

```bash
python3 scripts/lab/init-secrets.py
export AA_WEB_EXPORT="$(cd ../Agents-Anywhere/web-next/out && pwd)"
docker compose -f compose.yaml -f compose.web.yaml up --build -d --wait
```

默认启动 **Go 服务、MySQL、Redis 和 RabbitMQ**。访问 [本机工作台](http://127.0.0.1:8080/)，在首次启动后 30 分钟内使用 `.secrets/setup_token` 创建管理员账号。已有部署请先阅读[升级与备份说明](docs/deployment/source.md#升级已有部署)。

### 连接工作电脑

在项目所在电脑安装 Python 3.12+、[uv](https://docs.astral.sh/uv/) 和要使用的 Agent。登录 Agent 后，从 RunWeft 根目录进入 Connector 目录。若服务部署在其他机器上，请将下方地址换成实际服务地址。

```bash
cd connector
uv sync --locked
uv run anywhere-cli pair http://127.0.0.1:8080 --no-start
```

在工作台「设备 → ＋ → 使用配对码」输入六位码。配对成功后运行 `uv run anywhere-cli start`，选择设备、项目和 Agent 即可发送第一条消息。以后启动已配对的执行端无需重新配对。

使用手机时，在浏览器打开同一服务的 [HTTPS 地址](docs/deployment/source.md#远程访问)，用同一个账号登录。工作电脑离线时可以查看服务器上已同步的历史。执行新任务需要对应电脑在线。

## 文档导航

| 我想了解 | 入口 |
| --- | --- |
| 安装与维护 | [源码部署](docs/deployment/source.md) · [发行包安装](docs/deployment/release.md) · [备份与恢复](docs/backend/d01-d09.md#d07--备份恢复与回退) |
| 管理执行设备 | [Connector 使用手册](connector/README.md) · [Windows 工作站示例](docs/runweft-workstation.md) · [Web 与桌面构建](integrations/agents-anywhere/README.md) |
| 多智能体协作 | [角色、依赖与授权](docs/team-orchestration.md) · [控制权与投递记录](docs/runweft-codex-review.md) |
| 理解架构 | [实现原理与接口索引](docs/architecture.md) · [后台任务](docs/backend/e01-e02.md) · [需求文档](https://youngsgao.github.io/RunWeft/docs/prd/) |
| 验证与贡献 | [故障恢复实验](docs/backend/recovery-demo.md) · [回归测试](docs/regression-properties.md) · [贡献指南](CONTRIBUTING.md) · [安全报告](SECURITY.md) |

本文介绍 main 分支。多智能体编排需要配套的服务端、Connector 和工作台。安装包支持范围请查阅[发行说明](https://github.com/YoungsGao/RunWeft/releases)。

## 来源与许可

RunWeft 基于 [Agents Anywhere](https://github.com/anywhere-labs/Agents-Anywhere) 开发。工作台使用[固定版本的上游源码](https://github.com/anywhere-labs/Agents-Anywhere/tree/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008)和本仓库的[客户端组件与补丁](integrations/agents-anywhere/README.md)。项目采用 [Apache License 2.0](LICENSE)，派生部分和版权归属见 [NOTICE](NOTICE)。
