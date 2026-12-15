## 多智能体编排与会话接管

- 从服务端提供的 Web 工作台进入「新会话 → 多智能体编排」。可保存角色、安排并行与依赖关系，按设备管理 MCP 授权。
- 支持按角色选择模型和可用推理强度。Codex 会话可查看投递记录，在控制权允许时停止当前回合。
- 升级前请备份 MySQL 和附件。服务端会自动迁移到 008，请同步更新 Connector。下载项中的原版客户端与新版 Web 功能有差异，编排请使用浏览器或自行构建定制桌面工作台。
- [编排指南](https://github.com/YoungsGao/RunWeft/blob/main/docs/team-orchestration.md) · [工作台构建](https://github.com/YoungsGao/RunWeft/blob/main/integrations/agents-anywhere/README.md) · [升级与回滚](https://github.com/YoungsGao/RunWeft/blob/main/docs/team-orchestration.md#验证与升级)

## 服务依赖

默认 Compose 运行 Go 和 MySQL。原来依赖 Redis 的部署在升级前需显式保留连接配置。Redis 和 RabbitMQ 的覆盖文件分别为 `compose.redis.yaml` 和 `compose.mq.yaml`。详见[可选服务与恢复](https://github.com/YoungsGao/RunWeft/blob/main/docs/deployment/private.md#可选服务)。

从当前源码构建的 Linux 包使用 `runweft.sh` 时，可在调用脚本前设置环境变量 `RUNWEFT_REDIS=1` 或 `RUNWEFT_RABBITMQ=1` 加载对应文件。后者需先执行 `python3 scripts/lab/init-secrets.py --rabbitmq`。日常维护要使用相同的开关。

## 在新服务器和新电脑部署

先下载适合服务器架构的服务端包，再在运行 Agent 的工作电脑下载 Connector。浏览器可以直接打开部署后的 HTTPS 地址。完整步骤随包附带，也可单独下载 `DEPLOYMENT.md`。

- **Linux 服务端**提供 amd64、arm64 两种预构建 Docker 镜像包。安装 Docker 后运行 `bash install.sh 你的域名`。
- **Windows 服务端**是原生 x64 程序，附 Web 工作台和 Caddy。配置本机 MySQL 后运行初始化脚本。
- **Connector**附 Python 依赖锁和 Windows x64 版 uv。安装、配对和启动各有一条命令。
- **CodeBuddy 桌面续聊**提供可直接安装的 VSIX。设置 `runweft.serverUrl` 后可配对公网服务。模型菜单兼容补丁在单独的工具包内。
- **原版客户端**提供 Agents Anywhere v2.2.0 的 Android、Windows、macOS 安装包。参见 `UPSTREAM-CLIENTS.txt`。iOS/iPadOS 通过 App Store 安装或使用浏览器。

下载后可用 `SHA256SUMS` 核对文件。使用公网 HTTPS 时需要域名和可达的 TCP 80、443。各 Agent 的登录保留在工作电脑。
