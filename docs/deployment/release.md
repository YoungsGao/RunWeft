# 在新服务器和新工作电脑部署 RunWeft

把服务端装在一台服务器上，把 Connector 装在运行 Agent 的工作电脑上。手机和浏览器通过同一个 RunWeft 地址访问这台电脑。服务器提供账号、设备配对和会话存储，工作电脑负责运行 Codex、Claude、CodeBuddy 等 Agent。

所有文件都可从同一个版本的 **Assets** 下载。以下命令以 `v0.2.0` 为例。[RunWeft Releases](https://github.com/YoungsGao/RunWeft/releases)

| 安装位置 | 下载文件 |
| --- | --- |
| Linux x86-64 服务器 | `RunWeft-v0.2.0-linux-amd64.tar.gz` |
| Linux ARM64 服务器 | `RunWeft-v0.2.0-linux-arm64.tar.gz` |
| Windows x64 服务器 | `RunWeft-v0.2.0-windows-amd64.zip` |
| 工作电脑 | `RunWeft-v0.2.0-connector.zip` |
| Windows 上的 CodeBuddy CN 桌面续聊 | `codebuddy-desktop-bridge-0.2.2.vsix` |
| CodeBuddy CN 旧版模型选择兼容补丁 | `RunWeft-v0.2.0-codebuddy-tools.zip` |
| 安装包校验 | `SHA256SUMS` |

发布页还提供 Agents Anywhere v2.2.0 的原版 Android、Windows 和 macOS 客户端安装包，可选用。客户端的版本和授权见 `UPSTREAM-CLIENTS.txt`。

> 本页的 v0.2.0 安装包不含自定义团队、MCP 授权和新版模型选择。使用这些功能请按[源码部署步骤](https://github.com/YoungsGao/RunWeft#启动-go-后端)同步升级 Go 服务、Connector 和[工作台](https://github.com/YoungsGao/RunWeft/blob/main/integrations/agents-anywhere/README.md)。更新前先备份数据库和附件，核对[迁移与回滚顺序](https://github.com/YoungsGao/RunWeft/blob/main/docs/team-orchestration.md#验证与升级)。

## 1. 选定访问地址

外网部署用一个公网域名，例如 `runweft.example.com`。创建指向服务器公网 IPv4 的 DNS A 记录。如果有可从公网到达的 IPv6，也可以添加 AAAA 记录。域名解析应指向能接收 80 和 443 的机器。云安全组和系统防火墙都要放行 TCP **80 和 443**。部署包里的 Caddy 会申请与续期公网 TLS 证书，手机和工作电脑以后统一用 `https://你的域名` 连接。[Caddy 自动 HTTPS](https://caddyserver.com/docs/automatic-https)

如果服务器在路由器后，公网入站还要把这两个端口转发给服务器。有域名但公网入站不通时，可以先按下面的本机模式验收。

## 2. 安装服务端

### Linux 服务器

服务器需要 Docker Engine、Docker Compose **v2.24.4 或更新版本**以及 Python 3。运行 `docker version` 确认当前账号能连接 Docker。运行 `uname -m`，`x86_64` 选 `amd64`，`aarch64` 选 `arm64`。v0.2.0 首次启动会从镜像仓库下载 MySQL、Redis 和 Caddy。当前 [main 分支的 Compose 部署](https://github.com/YoungsGao/RunWeft/blob/main/docs/deployment/source.md) 默认启动 Go、MySQL、Redis 和 RabbitMQ。RunWeft 与 Web 已在发布包的镜像中。[Docker Compose 安装方式](https://docs.docker.com/compose/install/linux/)

```bash
mkdir -p ~/runweft-install
cd ~/runweft-install
version=v0.2.0
arch=amd64
bundle="RunWeft-$version-linux-$arch"
downloads="https://github.com/YoungsGao/RunWeft/releases/download/$version"
curl -fLO "$downloads/$bundle.tar.gz"
curl -fLO "$downloads/SHA256SUMS"
sha256sum -c --ignore-missing SHA256SUMS && tar -xzf "$bundle.tar.gz"
cd "$bundle"
bash install.sh runweft.example.com
```

将上面的 `arch` 和域名改成实际值。SHA-256 校验应显示本次下载的包为 `OK`。安装脚本生成本机配置与密钥，导入预构建镜像，创建数据库和附件数据卷，然后等待服务就绪。Linux 服务器从 Docker 读取同一份镜像，日后重启用相同的解压目录。

```bash
bash runweft.sh ps
bash runweft.sh logs --tail 100 server caddy
curl -fsS https://runweft.example.com/api/v2/health/ready
cat .secrets/setup_token
```

暂时没有域名时，可运行 `bash install.sh --local`。默认仅绑定服务器本机的 8080。从你的电脑运行 `ssh -L 18080:127.0.0.1:8080 用户名@服务器IP`，保持 SSH 连接，访问 `http://127.0.0.1:18080/`。之后要转公网时，在服务目录的 `.env` 中把 `AA_DOMAIN` 和 `AA_PUBLIC_ORIGIN` 改成实际域名与 HTTPS 地址，再运行 `bash runweft.sh up -d --no-build --wait`。

### Windows x64 服务器

需要 PowerShell 7、MySQL Community Server 8.4 LTS Windows MSI。ZIP 包含原生 Go 服务和 Caddy，不依赖 Docker。推荐将 MySQL 设成开机启动的 Windows 服务，TCP 地址保留为 `127.0.0.1:3306`。把服务器的 8080 和 3306 留给本机访问。

用管理员数据库账号在 MySQL 客户端执行以下 SQL。保存 MySQL 返回的随机密码，初始化 RunWeft 时输入它。

```sql
CREATE DATABASE agents_anywhere CHARACTER SET utf8mb4;
CREATE USER 'agents'@'127.0.0.1' IDENTIFIED BY RANDOM PASSWORD;
GRANT ALL PRIVILEGES ON agents_anywhere.* TO 'agents'@'127.0.0.1';
```

下载 Windows ZIP 和同版 `SHA256SUMS` 后，可用 `Get-FileHash .\RunWeft-v0.2.0-windows-amd64.zip -Algorithm SHA256` 核对 ZIP 对应的那一行。将 ZIP 解压到固定目录。打开 PowerShell 7，在包含 `agents-server.exe` 的目录执行：

```powershell
.\Initialize-RunWeft.ps1
notepad .\RunWeft.psd1
.\Start-RunWeft.ps1
```

在 `RunWeft.psd1` 的 `PublicHost` 中只填域名，例如 `runweft.example.com`。保留第一个窗口，在同一目录打开第二个 PowerShell 7 窗口，运行 `.\Start-RunWeft.ps1 -Component HTTPS`。此时可以从公网用浏览器检查 `https://你的域名/api/v2/health/ready`。若只做本机测试，留空 `PublicHost`，访问 `http://127.0.0.1:8080/`。

执行 `Get-Content .\secrets\setup_token` 读取初始化口令。服务自启、Windows 防火墙和更多 MySQL 配置见 ZIP 内的 `README-Windows.md`。[MySQL 官方安装步骤](https://dev.mysql.com/doc/refman/8.4/en/windows-installation.html)

## 3. 创建首个账号

从会使用的最终地址打开站点首页，填入服务器提供的 `setup_token`，创建管理员并登录。口令在服务器进程启动后有 30 分钟有效期。空库时可重启 RunWeft 刷新有效期，原数据库或密钥不需要重新生成。服务器已经初始化时，使用已有账号登录。

## 4. 在工作电脑安装和配对 Connector

解压 `RunWeft-v0.2.0-connector.zip` 到将长期保留的目录。先安装、登录你要使用的 Agent。CLI Runtime 按各产品说明登录，已安装的 Claude Desktop 或 CodeBuddy CN 可以继续使用原账号。Windows x64 工作电脑包内已带 `uv.exe`，安装命令会联网准备 Python 3.13 和锁定版本的依赖。首次下载的模型 CLI 依赖可能有数百 MB。

在 Windows PowerShell 7 中，从包含 `RunWeft-Connector.ps1` 的目录执行：

```powershell
.\RunWeft-Connector.ps1 Install
.\RunWeft-Connector.ps1 Pair https://runweft.example.com
```

Linux 或 macOS 先安装 uv，再从同一包的解压目录执行以下命令。[uv 官方安装步骤](https://docs.astral.sh/uv/getting-started/installation/)

```sh
sh runweft-connector.sh install
sh runweft-connector.sh pair https://runweft.example.com
```

终端出现六位码后，到网页侧栏「设备」旁的 **＋**，选择「使用配对码」，输入六位码并给新工作电脑命名。看到 `Saved connector config` 后再启动：

```powershell
.\RunWeft-Connector.ps1 Start
```

```sh
sh runweft-connector.sh start
```

Windows 启动脚本的默认配对配置位于 `%LOCALAPPDATA%\RunWeft\connector.json`。Linux/macOS 默认位于 `~/.agents-anywhere/runweft.json`。若需要绑定第二台服务端，Windows 给 Pair 和 Start 都传 `-ConfigPath`，Linux/macOS 设置 `RUNWEFT_CONNECTOR_CONFIG`。同一系统账户同一时间运行一个 Connector。如果 Agents Anywhere 原版桌面客户端已启动自带的本机 Connector，先停止该实例，再启动 Release 的 Connector。

网页设备上线后打开该设备，刷新并添加要用的 Runtime。新建测试会话并发送「只回复 RUNWEFT-OK」。看到回复后验收完成。工作电脑需保持联网，Connector 随工作电脑运行。远程接管已打开的 Claude Desktop **Code** 会话时，Windows 需解锁，并保持该原会话可访问。[Connector 使用指南](https://github.com/YoungsGao/RunWeft/tree/v0.2.0/connector)

## 5. 需要继续 CodeBuddy CN 桌面原会话时

1. 在 CodeBuddy CN 已信任的本地项目中，从扩展面板菜单选择「从 VSIX 安装」，安装 Release 的 `.vsix`。如果安装后找不到命令，用命令面板重新加载窗口。
2. 打开**用户设置**，搜索 `runweft.serverUrl`，填服务器 HTTPS 地址。
3. 打开要分享的原有 CodeBuddy 对话，按 `Ctrl+Shift+P`，执行「RunWeft: 连接当前 CodeBuddy 对话」。核对目标对话和地址后选择「共享此对话」。
4. 用出现的六位码在网页的「设备」页绑定。然后打开同步出的会话，开启「接管」，发送短消息确认它进入了原对话。
5. 如果还需要网页模型切换，解压可选的 CodeBuddy 工具包。使用 Node.js 运行 `node install-native-models.js "你的 CodeBuddy CN 安装目录"`，然后重新加载 IDE。补丁只支持工具包注明的 CodeBuddy 版本。命令会校验哈希并备份原件，使用同一命令追加 `--restore` 可还原。

CodeBuddy CLI 在 RunWeft 中新建会话走 Connector 的 `codebuddy --acp`，桌面续聊使用上面的 VSIX。[CodeBuddy CLI 配置](https://github.com/YoungsGao/RunWeft/blob/v0.2.0/docs/backend/codebuddy.md)

## 6. 手机和另一台电脑怎么访问

- 任何设备都可以直接打开 RunWeft 的 HTTPS 地址，用同一账号登录，浏览器工作台已经部署在服务里。
- Android 可安装 Release 附带的原版 APK。在应用的自托管服务器入口填同一 HTTPS 地址，登录同一账号。
- iPhone 和 iPad 可在 App Store 安装原版 Agents Anywhere，或直接在 Safari 打开部署地址。[App Store 下载](https://apps.apple.com/cn/app/agents-anywhere/id6787125178)
- Windows/macOS 的原版 Agents Anywhere 客户端可选装。在客户端填写自己的 RunWeft 地址。运行 Agent 的工作电脑使用本版 Connector 才能使用本项目的桌面接管功能。

## 7. 排查与保存数据

| 现象 | 检查 |
| --- | --- |
| 局域网能开，外网打不开 | 检查 DNS 实际指向、TCP 80/443、云安全组、防火墙、路由转发及 Caddy 日志 |
| 网页报 HTTPS 或证书错误 | Caddy 是否成功签发该域名的证书，域名是否正确，是否有另一程序占用 80/443 |
| 初始化页打不开 | 检查服务的 `/api/v2/health/ready` 是否返回 `ready` |
| 设备灰色 | Connector 是否仍在运行，是否配对到网页当前域名，机器是否休眠 |
| Runtime 列表没有目标 Agent | 刷新该设备，确认 CLI 在工作电脑的 PATH 中，或填写绝对路径 |
| 工作电脑首次安装卡住 | 检查能否连接 PyPI、GitHub 和对应 Agent 的认证服务 |

迁移现有站点时要另做数据库与附件备份。Linux 保留部署目录中的 `.env`、`.secrets` 以及 Compose 的 MySQL、附件卷。Windows 保留 `RunWeft.psd1`、`secrets`、`data` 和 MySQL 数据库。不要用 `docker compose down -v` 停止需保留的数据。[备份与恢复指南](https://github.com/YoungsGao/RunWeft/blob/v0.2.0/docs/backend/d01-d09.md#d07--备份恢复与回退)
