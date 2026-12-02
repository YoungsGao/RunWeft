# 续栈 RunWeft

[![CI](https://github.com/YoungsGao/RunWeft/actions/workflows/quality.yml/badge.svg)](https://github.com/YoungsGao/RunWeft/actions/workflows/quality.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](go.mod)
[![文档站](https://img.shields.io/badge/文档站-在线-blue)](https://youngsgao.github.io/RunWeft/)

在电脑上的 Claude Desktop 或 CodeBuddy CN 开始编程，离开工位后，从手机或浏览器继续**同一段对话**。续栈 RunWeft 提供自托管 Go 服务端和桌面会话接管能力，任务在原工作机上执行。

[作品首页](https://youngsgao.github.io/RunWeft/) · [运行服务](#启动-go-后端) · [Connector](connector/README.md) · [CodeBuddy 桌面续聊](#codebuddy-桌面续聊) · [复现故障恢复](#故障恢复演示)

在新服务器安装可直接下载 [Linux 或 Windows 部署包](https://github.com/YoungsGao/RunWeft/releases/latest)。工作电脑使用同版 Connector 和 CodeBuddy VSIX。安装、配对与手机访问见 [Release 部署手册](docs/deployment/release.md)。

![一次真实 Codex 会话的 Timeline 回放，依次展示读文件、写入报告与最终回复](docs/demo/codex-replay.gif)

## 我在 RunWeft 中实现了什么

RunWeft 沿用 Agents Anywhere 的客户端协议，复用上游手机 App 和可选 Web 工作台。我的工作集中在 Go 服务端、派生 Connector 的会话同步，以及两个桌面应用的接管。下面是可以直接核对的实现与结果。[上游来源与许可](NOTICE)

| 工作 | 实现与验证 |
| --- | --- |
| **重写 Go 服务端并验证断线恢复** | 将设备派发回执与消息 ID 关联，按游标补读持久化的 Timeline。在单实例 MySQL 受控实验中，3 次丢回执均只启动一次任务，3 次断线补读均与在线端一致。[逐次样本](docs/demo/recovery-sample.json) |
| **接管 Claude Desktop 原有 Code 会话** | Windows Connector 核对原窗口与会话记录，将远端消息送回原对话，并同步模型、推理强度与权限模式。已在本机用两次真实写文件请求验证「批准本次」与「拒绝」。[使用说明](connector/README.md#接管-claude-desktop-的-code-会话) · [审批实现](connector/connector/runtimes/claude/desktop_approvals.py) |
| **开发 CodeBuddy CN 桌面扩展** | 将选中的桌面对话绑定到设备，同步文字、思考过程和工具调用。设备凭据失效时可以给原设备重新配对，保留会话。桌面模型切换需要安装配套的本机补丁。[扩展与安装说明](integrations/codebuddy-desktop/README.md) |
| **修复 Codex 运行中停止更新的问题** | 桌面实时连接中断后，允许 Connector 从已有会话历史补读运行中的消息。回归测试覆盖实时连接和历史补读之间的切换。[运行时实现](connector/connector/runtimes/codex/runtime.py) · [测试](connector/tests/test_codex_runtime.py) |

## 能力概览

| 能力 | 说明 |
| --- | --- |
| Go 服务端 | 用 Gin + GORM 重构上游服务端，保留客户端 API v2、设备认证、WebSocket、Timeline 与审批语义 |
| RunWeft Connector | 仓库内置执行端（`connector/`），在本机执行任务并同步状态；支持 Codex、Claude、DSH、Pi、CodeBuddy Code 等 Runtime |
| 断线恢复 | 回执丢失时按消息 ID 幂等重发；客户端断线后按游标补读，与持续在线端逐条一致 |
| CodeBuddy 接入 | 手机或网页通过 ACP Runtime 新建 CodeBuddy Code 会话；桌面扩展把本机已有对话绑定到 RunWeft，在手机上接管续聊 |
| 自托管部署 | Docker Compose 提供 Server、MySQL、Redis，可选 Caddy HTTPS 与 RabbitMQ |
| 过程文档 | PRD 站点、零基础学习手册与技术文档，每个能力声明都附测试或实验记录 |

## 架构

```mermaid
flowchart LR
  subgraph Clients["接入端"]
    Phone["手机 App"]
    Web["Web 工作台"]
  end
  Server["Go Server<br/>Gin · GORM"]
  DB[("MySQL")]
  Redis[("Redis")]
  subgraph Workstation["工作电脑"]
    Connector["RunWeft Connector<br/>connector/"]
    CodeBuddy["CodeBuddy Code<br/>codebuddy --acp"]
    Desktop["CodeBuddy 桌面扩展"]
    Claude["Claude Desktop · Code 会话"]
  end
  Phone -->|"HTTPS / WSS"| Server
  Web -->|"HTTPS / WSS"| Server
  Server --> DB
  Server --> Redis
  Server <-->|"设备通道"| Connector
  Server <-->|"设备通道"| Desktop
  Connector --> CodeBuddy
  Connector <-->|"Windows 原窗口与会话记录"| Claude
```

消息路径：接入端提交消息 → Go Server 校验权限并写入回执 → 派发到工作电脑上的 Connector 或桌面扩展 → Runtime 执行并回传事件 → Server 持久化到 MySQL 并推送实时更新。断线恢复演示的时序图见[技术文档](docs/backend/recovery-demo.md)。

## 代码结构

```text
cmd/agents-server        Go 服务端入口
internal/server          HTTP/WebSocket、会话、Timeline、工作流与异步任务
internal/devicechannel   设备连接、Redis 协调与在线观察
connector/               RunWeft Connector：在工作电脑上执行任务的执行端
integrations/            CodeBuddy 桌面续聊扩展
docs/                    PRD 站点、学习手册、后端文档与演示素材
scripts/lab              部署、验收与故障恢复实验脚本
tests/                   需求站点与扩展的测试
```

## 服务端做了什么

- **回复丢了，怎样知道任务有没有启动？** 服务端把消息 ID 与操作回执关联。设备收到消息但确认包丢失时，再次提交同一条消息会查询原操作。设备上报执行记录后，服务端可以确认结果。在仓库记录的三次受控实验里，每次只派发了一次任务。
- **网页断线，怎样补齐错过的输出？** Go 服务端将 Timeline 持久化到 MySQL。客户端重连时按游标补读，然后继续接收 WebSocket 更新。三次本地实验中，重连端每次都补回两条变化，最终记录与持续在线的客户端一致。[实验条件和逐次结果](docs/backend/recovery-demo.md)
- **怎样在另一台机器上复现？** Docker Compose 提供 Go、MySQL 和 Redis 环境，仓库附有设备配对、备份恢复及验证脚本。[部署与验收](docs/backend/d01-d09.md)

## 启动 Go 后端

本机试用可以用 Docker Compose。在仓库根目录生成秘密文件，然后启动。以下示例使用 PowerShell 7 和 Python 3.13。

```powershell
Copy-Item .env.example .env
python scripts/lab/init-secrets.py
docker compose up --build -d --wait
Invoke-RestMethod http://127.0.0.1:8080/api/v2/health/ready
```

第一次打开 `http://127.0.0.1:8080/`，用 `.secrets/setup_token` 内的口令创建管理员。Compose 默认只发布到本机。已有 MySQL 的读者可以按[本机 Go 启动方式](docs/backend/s01-s07.md#本机-go--mysql)直接运行 Go。

Compose 默认启动 Redis 并为上传文件创建数据卷。原 Web 使用 `compose.web.yaml` 挂载，公开 HTTPS 使用 `compose.https.yaml`。配置、备份恢复和验收步骤见[部署手册](docs/backend/d01-d09.md)。

## 连接工作电脑（Connector）

Server 启动后，在要执行任务的电脑上运行本仓库内置的 [RunWeft Connector](connector/README.md)。它负责把工作电脑注册为一台设备，并在本机调用 Codex、Claude、DSH、Pi、CodeBuddy Code 等 Runtime。

环境要求：Python 3.12+ 与 [uv](https://docs.astral.sh/uv/)。以下示例使用 PowerShell 7：

```powershell
cd connector
uv sync
# 生成六位配对码，然后在网页「设备」→「＋」→「使用配对码」中输入
uv run anywhere-cli pair http://127.0.0.1:8080 --no-start
# 配对完成后启动（保持运行）
uv run anywhere-cli start
```

macOS/Linux 步骤相同。设备上线后，在网页设备页添加要使用的 Agent。完整说明见 [Connector 使用指南](connector/README.md)，CodeBuddy 的专属步骤见 [CodeBuddy 远程使用指南](docs/backend/codebuddy.md)。

## CodeBuddy 桌面续聊

手机远程使用 CodeBuddy 有两种方式：

1. **新建会话**：从网页或手机选择工作电脑上的 CodeBuddy Runtime，Connector 用 `codebuddy --acp` 启动 CodeBuddy Code。安装、登录与配对步骤见 [CodeBuddy 远程使用指南](docs/backend/codebuddy.md)。
2. **接管已有对话**：安装 [CodeBuddy 桌面续聊扩展](integrations/codebuddy-desktop/README.md)，把 CodeBuddy CN 桌面对话绑定到本机 RunWeft。手机可以继续这条对话，工具审批留在电脑上完成。扩展同步可见文字、思考过程与工具调用，运行中的回复会以准实时方式更新，支持原生模型切换，并以 VSIX 形式离线安装。

## 故障恢复演示

复现 Connector 丢回执和客户端断线补读。实验运行独立的 MySQL 和 Go 测试容器。输出包括重复启动次数、补读结果和恢复耗时。

```powershell
python scripts/lab/recovery_demo.py --runs 3
```

- [真实 Codex 执行回放](docs/demo/codex-replay.gif)
- [自动实验的逐次结果](docs/demo/recovery-sample.json)
- [技术文档与接口时序图](docs/backend/recovery-demo.md)
- [零基础学习文档与动手练习](docs/learning/recovery-demo.md)

## 技术文档

- [零基础学习手册 · S01–S07](docs/learning/backend-s01-s07.md)
- [零基础学习手册 · S08–S13](docs/learning/backend-s08-s13.md)
- [零基础学习手册 · S14–S24](docs/learning/backend-s14-s24.md)
- [技术文档与接口表 · S01–S07](docs/backend/s01-s07.md)
- [技术文档与接口表 · S08–S13](docs/backend/s08-s13.md)
- [技术文档与接口表 · S14–S24](docs/backend/s14-s24.md)
- [实验室部署与质量 · D01–D09](docs/backend/d01-d09.md)
- [零基础部署教程 · D01–D09](docs/learning/deployment-d01-d09.md)
- [异步统计与附件任务 · E01–E02](docs/backend/e01-e02.md)
- [零基础消息队列教程 · E01–E02](docs/learning/async-jobs-e01-e02.md)

- [在线 PRD](https://youngsgao.github.io/RunWeft/docs/prd/)
- [需求清单](https://youngsgao.github.io/RunWeft/docs/prd/#requirements)
- [完整 Markdown 方案](docs/prd/spec.md)

## 文档网站

静态 HTML、CSS 和 JavaScript，无需安装依赖或构建。各项需求由原始方案生成，支持关键词搜索、模块/阶段组合筛选、详情面板和需求独立链接。

需要 Node.js 20 或更新版本运行本地开发工具：

```sh
npm run dev
npm test
```

在 `http://127.0.0.1:4173/` 浏览作品首页，通过「技术文档」进入可搜索的需求与架构说明。

更新内容时修改 `docs/prd/spec.md` 和 `scripts/sync-spec.mjs` 中的展示元数据，再执行：

```sh
npm run sync
npm test
```

GitHub Pages 使用 `main` 分支根目录发布，`.nojekyll` 保留 ES module 与静态数据。所有资源均为相对路径，不依赖外部字体、CDN 或 API。

## 实施阶段

| 阶段 | 内容 | 状态 |
| --- | --- | --- |
| M0 · 原版基线 | 同一部手机连上原 Server，能操作原 Connector；记录 Pi 的依赖与基线差异 | 已记录 |
| M1 · Go Server 可用版 | 手机通过 Go Server 续聊、查看输出；重启后历史可读，重复摄取可验证 | 已实现 |
| M2 · Pi Python 接入 | 原手机和 Web 可在 Go Server 选择 Pi；其他原版 Runtime 仍可照常使用 | 已实现 |
| M3 · 工作区与故障恢复 | 两个账号隔离测试，重建容器并恢复一次真实会话 | 已实现 |
| M4 · 服务端兼容覆盖 | 每项服务端支持声明有客户端或协议测试记录 | 推进中 |
| M5 · MQ 学习增强 | 重复投递与失败重试可恢复 | 已实现 |
| CodeBuddy 桌面续聊 | 绑定本机已有 CodeBuddy 对话，在手机上接管续聊 | 联调通过 |

## 实现范围与来源

本仓库包含 Go 服务端、RunWeft Connector（执行端）、部署工具、故障恢复实验与 CodeBuddy 桌面扩展。手机 App、可选 Web 工作台沿用 Agents Anywhere 的兼容版本。演示 GIF 根据一次真实 Codex 任务的服务端记录制作，故障实验另用受控 Connector 执行。

本项目派生自 [Agents Anywhere](https://github.com/anywhere-labs/Agents-Anywhere)（Apache License 2.0）。上游源码固定在[快照 98dd0e6](https://github.com/anywhere-labs/Agents-Anywhere/tree/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008)，`connector/` 即该快照连接器的派生版本。派生说明与上游许可证文本见 [NOTICE](NOTICE)。

## 许可证

[Apache License 2.0](LICENSE)。Copyright 2026 RunWeft Contributors，包含来自 Agents Anywhere Contributors 的派生部分，详见 [NOTICE](NOTICE)。

参与贡献前请阅读 [CONTRIBUTING.md](CONTRIBUTING.md)；安全问题请按 [SECURITY.md](SECURITY.md) 私下报告。
