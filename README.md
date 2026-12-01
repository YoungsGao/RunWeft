# 续栈 RunWeft

[![CI](https://github.com/YoungsGao/RunWeft/actions/workflows/quality.yml/badge.svg)](https://github.com/YoungsGao/RunWeft/actions/workflows/quality.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](go.mod)
[![文档站](https://img.shields.io/badge/文档站-在线-blue)](https://youngsgao.github.io/RunWeft/)

一个自托管的远程编程 Agent 会话服务。任务在工作机上执行，你可以从手机或浏览器发消息、查看工具输出，断线后继续读同一段会话。

[作品首页](https://youngsgao.github.io/RunWeft/) · [运行服务](#启动-go-后端) · [CodeBuddy 桌面续聊](#codebuddy-桌面续聊) · [复现故障恢复](#故障恢复演示)

![一次真实 Codex 会话的 Timeline 回放，依次展示读文件、写入报告与最终回复](docs/demo/codex-replay.gif)

## 能力概览

| 能力 | 说明 |
| --- | --- |
| Go 服务端 | 用 Gin + GORM 重构上游服务端，保留客户端 API v2、设备认证、WebSocket、Timeline 与审批语义 |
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
    Connector["Connector"]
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

## CodeBuddy 桌面续聊

手机远程使用 CodeBuddy 有两种方式：

1. **新建会话**：从网页或手机选择工作电脑上的 CodeBuddy Runtime，Connector 用 `codebuddy --acp` 启动 CodeBuddy Code。安装、登录与配对步骤见 [CodeBuddy 远程使用指南](docs/backend/codebuddy.md)。
2. **接管已有对话**：安装 [CodeBuddy 桌面续聊扩展](integrations/codebuddy-desktop/README.md)，把 CodeBuddy CN 桌面对话绑定到本机 RunWeft。手机可以继续这条对话，工具审批留在电脑上完成。扩展只同步所选会话的可见用户文字与已完成的助手文字，支持原生模型切换，并以 VSIX 形式离线安装。

## 故障恢复演示

复现 Connector 丢回执和客户端断线补读。实验运行独立的 MySQL 和 Go 测试容器。输出包括重复启动次数、补读结果和恢复耗时。

```powershell
python scripts/lab/recovery_demo.py --runs 3
```

- [真实 Codex 执行回放](docs/demo/codex-replay.gif)
- [自动实验的逐次结果](docs/demo/recovery-sample.j