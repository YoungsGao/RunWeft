## 在新服务器和新电脑部署

先下载适合服务器架构的服务端包，再在运行 Agent 的工作电脑下载 Connector。浏览器可以直接打开部署后的 HTTPS 地址。完整步骤随包附带，也可单独下载 `DEPLOYMENT.md`。

- **Linux 服务端**提供 amd64、arm64 两种预构建 Docker 镜像包。安装 Docker 后运行 `bash install.sh 你的域名`。
- **Windows 服务端**是原生 x64 程序，附 Web 工作台和 Caddy。配置本机 MySQL 后运行初始化脚本。
- **Connector**附 Python 依赖锁和 Windows x64 版 uv。安装、配对和启动各有一条命令。
- **CodeBuddy 桌面续聊**提供可直接安装的 VSIX。设置 `runweft.serverUrl` 后可配对公网服务。模型菜单兼容补丁在单独的工具包内。
- **原版客户端**提供 Agents Anywhere v2.2.0 的 Android、Windows、macOS 安装包。参见 `UPSTREAM-CLIENTS.txt`。iOS/iPadOS 通过 App Store 安装或使用浏览器。

下载后可用 `SHA256SUMS` 核对文件。使用公网 HTTPS 时需要域名和可达的 TCP 80、443。各 Agent 的登录保留在工作电脑。
