# 续栈 RunWeft

一个自托管的远程编程 Agent 会话服务。任务在工作机上执行，你可以从手机或浏览器发消息、查看工具输出，断线后继续读同一段会话。

[作品首页](https://youngsgao.github.io/agents-anywhere-go/) · [运行服务](#启动-go-后端) · [复现故障恢复](#故障恢复演示)

![一次真实 Codex 会话的 Timeline 回放，依次展示读文件、写入报告与最终回复](docs/demo/codex-replay.gif)

## 服务端做了什么

- **回复丢了，怎样知道任务有没有启动？** 服务端把消息 ID 与操作回执关联。设备收到消息但确认包丢失时，再次提交同一条消息会查询原操作。设备上报执行记录后，服务端可以确认结果。在仓库记录的三次受控实验里，每次只派发了一次任务。
- **网页断线，怎样补齐错过的输出？** Go 服务端将 Timeline 持久化到 MySQL。客户端重连时按游标补读，然后继续接收 WebSocket 更新。三次本地实验中，重连端每次都补回两条变化，最终记录与持续在线的客户端一致。[实验条件和逐次结果](docs/backend/recovery-demo.md)
- **怎样在另一台机器上复现？** Docker Compose 提供 Go、MySQL 和 Redis 环境，仓库附有设备配对、备份恢复及验证脚本。[部署与验收](docs/backend/d01-d09.md)

## 实现范围与来源

本仓库实现 Go 服务端、部署工具和故障恢复实验。手机 App、可选 Web 工作台和执行侧 Connector 使用 Agents Anywhere 的兼容版本。演示 GIF 根据一次真实 Codex 任务的服务端记录制作，故障实验另用受控 Connector 执行。[上游源码快照](https://github.com/anywhere-labs/Agents-Anywhere/tree/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008) · [上游许可证](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/LICENSE)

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

- [在线 PRD](https://youngsgao.github.io/agents-anywhere-go/docs/prd/)
- [需求清单](https://youngsgao.github.io/agents-anywhere-go/docs/prd/#requirements)
- [完整 Markdown 方案](docs/prd/spec.md)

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

要从网页或手机使用 CodeBuddy，可用冻结版 Connector 的 ACP Runtime。安装、登录、配对和验收步骤见 [CodeBuddy 远程使用指南](docs/backend/codebuddy.md)。

## 故障恢复演示

复现 Connector 丢回执和客户端断线补读。实验运行独立的 MySQL 和 Go 测试容器。输出包括重复启动次数、补读结果和恢复耗时。

```powershell
python scripts/lab/recovery_demo.py --runs 3
```

- [真实 Codex 执行回放](docs/demo/codex-replay.gif)
- [自动实验的逐次结果](docs/demo/recovery-sample.json)
- [技术文档与接口时序图](docs/backend/recovery-demo.md)
- [零基础学习文档与动手练习](docs/learning/recovery-demo.md)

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

## 实施阶段（规划）

- M0 · 原版基线。同一部手机连上原 Server，能操作原 Connector；记录 Pi 的依赖与基线差异。
- M1 · Go Server 可用版。手机通过 Go Server 续聊、查看输出；重启后历史可读，重复摄取可验证。
- M2 · Pi Python 接入。原手机和 Web 可在 Go Server 选择 Pi；其他原版 Runtime 仍可照常使用。
- M3 · 工作区与故障恢复。运行两个账号的隔离测试，重建容器并恢复一次真实会话。
- M4 · 服务端兼容覆盖。每项服务端支持声明有客户端或协议测试记录。
- M5 · MQ 学习增强。重复投递与失败重试可恢复。
