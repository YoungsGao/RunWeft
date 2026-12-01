# 续栈 RunWeft

[![CI](https://github.com/YoungsGao/RunWeft/actions/workflows/quality.yml/badge.svg)](https://github.com/YoungsGao/RunWeft/actions/workflows/quality.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](go.mod)
[![文档站](https://img.shields.io/badge/文档站-在线-blue)](https://youngsgao.github.io/RunWeft/)

一个自托管的远程编程 Agent 会话服务。任务在工作机上执行，你可以从手机或浏览器发消息、查看工具输出，断线后继续读同一段会话。

[作品首页](https://youngsgao.github.io/RunWeft/) · [运行服务](#启动-go-后端) · [Connector](connector/README.md) · [CodeBuddy 桌面续聊](#codebuddy-桌面续聊) · [复现故障恢复](#故障恢复演示)

![一次真实 Codex 会话的 Timeline 回放，依次展示读文件、写入报告与最终回复](docs/demo/codex-replay.gif)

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
  end
  Phone -->|"HTTPS / WSS"| Server
  Web -->|"HTTPS / WSS"| Server
  Server --> DB
  Server --> Redis
  Server <-->|"设备通道"| Connector
  Server <-->|"设备通道"| Desktop
  Connector --> CodeBuddy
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

macOS/Linux 步骤相同。设备上线后，在网页设备页添加要使用的 Agent。完�