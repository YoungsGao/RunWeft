# Agents Anywhere Go

用 Go 重构 Server。MySQL 保存账号、设备、项目、会话、Timeline 和操作回执。服务端包含 S01–S24 的主要入口，支持会话发送与排队、工作流、文件和终端、Redis 多实例协调、Plan/Goal、模型渠道、管理和原 Web 静态部署。各项验证及兼容边界见技术文档。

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

## 文档网站

静态 HTML、CSS 和 JavaScript，无需安装依赖或构建。各项需求由原始方案生成，支持关键词搜索、模块/阶段组合筛选、详情面板和需求独立链接。

需要 Node.js 20 或更新版本运行本地开发工具：

```sh
npm run dev
npm test
```

默认本地地址：`http://127.0.0.1:4173/docs/prd/`。

更新内容时修改 `docs/prd/spec.md` 和 `scripts/sync-spec.mjs` 中的展示元数据，再执行：

```sh
npm run sync
npm test
```

GitHub Pages 使用 `main` 分支根目录发布，`.nojekyll` 保留 ES module 与静态数据。所有资源均为相对路径，不依赖外部字体、CDN 或 API。

## 实施阶段

- M0 · 原版基线。同一部手机连上原 Server，能操作原 Connector；记录 Pi 的依赖与基线差异。
- M1 · Go Server 可用版。手机通过 Go Server 续聊、查看输出；重启后历史可读，重复摄取可验证。
- M2 · Pi Python 接入。原手机和 Web 可在 Go Server 选择 Pi；其他原版 Runtime 仍可照常使用。
- M3 · 工作区与故障恢复。运行两个账号的隔离测试，重建容器并恢复一次真实会话。
- M4 · 服务端兼容覆盖。每项服务端支持声明有客户端或协议测试记录。
- M5 · MQ 学习增强。重复投递与失败重试可恢复。
