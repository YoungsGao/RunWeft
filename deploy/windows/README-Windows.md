# RunWeft v0.2.0 Windows x64 部署

本包适合有公网域名的 Windows Server x64 单实例部署。包含 Go 服务端、Web 工作台和 Caddy。安装 MySQL 8.4 LTS 后即可配置，不需要 Docker、Go、Node.js 或 Python。Redis 可选。

## 1. 安装和初始化 MySQL

从 MySQL 官网下载安装 Windows x64 版 MySQL Community Server 8.4 LTS MSI。在 MySQL Configurator 中设为 Windows 服务，保留本机 3306 端口。将 MySQL 监听地址限制为 `127.0.0.1`，云安全组也不需要开放 3306。[MySQL 安装手册](https://dev.mysql.com/doc/refman/8.4/en/windows-installation.html) · [官方下载](https://dev.mysql.com/downloads/mysql/)

用 MySQL Command Line Client 或 `mysql -u root -p` 登录。首次部署执行以下 SQL。MySQL 会返回一个随机生成的应用账号密码，下一步使用它，不要使用 root 密码。

```sql
CREATE DATABASE agents_anywhere CHARACTER SET utf8mb4;
CREATE USER 'agents'@'127.0.0.1' IDENTIFIED BY RANDOM PASSWORD;
GRANT ALL PRIVILEGES ON agents_anywhere.* TO 'agents'@'127.0.0.1';
```

## 2. 配置 RunWeft

在服务器上解压到固定目录，例如 `C:\RunWeft`。如果下载的 ZIP 带有 Windows 下载标记，校验 SHA-256 后，可在解压前用 `Unblock-File -LiteralPath .\RunWeft-v0.2.0-windows-amd64.zip` 清除该 ZIP 的下载标记。在包含 `agents-server.exe` 的目录中打开 PowerShell 7，执行：

```powershell
.\Initialize-RunWeft.ps1
notepad .\RunWeft.psd1
```

初始化脚本会要求输入上一步的应用账号密码，并创建 `secrets` 目录。再次运行会保留已有密钥。默认配置连接本机 MySQL，并使用 `127.0.0.1:8080` 提供本机 HTTP。先保持 `PublicHost = ''` 做本机测试，或直接填入自己的公网域名，例如 `PublicHost = 'runweft.example.com'`。`PublicHost` 只填写域名。

```powershell
.\Start-RunWeft.ps1
```

在另一个 PowerShell 窗口运行 `Invoke-RestMethod http://127.0.0.1:8080/api/v2/health/ready`。返回 `status` 为 `ready` 后，本机可访问 `http://127.0.0.1:8080/`。使用公网入口时完成下一节，再从 HTTPS 页面初始化管理员。

## 3. 让外网设备连接

1. 给域名添加指向服务器公网 IP 的 DNS 记录。只有 IPv6 确实可达时才添加 AAAA 记录。
2. 在云安全组、Windows 防火墙和经过的路由器放行或转发 TCP 80 和 443。使用 Windows 防火墙时，可在管理员 PowerShell 执行 `New-NetFirewallRule -DisplayName 'RunWeft HTTPS' -Direction Inbound -Protocol TCP -LocalPort 80,443 -Action Allow`。Go 的 8080 和 MySQL 的 3306 保持本机使用。
3. 填好 `PublicHost` 后重启 RunWeft Server。在另一个 PowerShell 窗口进入同一目录，执行 `.\Start-RunWeft.ps1 -Component HTTPS`。Caddy 会尝试申请证书，并把 HTTPS 和 WebSocket 请求转发给 RunWeft。
4. 在外网电脑打开 `https://你的域名`，或访问 `https://你的域名/api/v2/health/ready` 核验。若域名无法访问，先核对 DNS，再看 Caddy 日志中的证书和端口错误。[Caddy HTTPS 文档](https://caddyserver.com/docs/automatic-https)

首次访问时，在服务器执行 `Get-Content .\secrets\setup_token`，用该口令创建管理员。如果启动超过 30 分钟仍未初始化，重启 RunWeft Server 后再填写。

## 4. 后台运行与连接工作机

需要关闭 RDP 或随系统启动时，在 Task Scheduler 创建两个任务。选择“系统启动时”触发，使用运行初始化脚本的 Windows 账号，选择“无论用户是否登录都要运行”。把操作设为 `pwsh.exe`，起始位置填部署目录。配置任务持续运行，不设置运行时长上限，并启用失败重试。

| 任务 | 参数 |
| --- | --- |
| RunWeft | `-NoProfile -NonInteractive -File "C:\RunWeft\Start-RunWeft.ps1"` |
| RunWeft HTTPS | `-NoProfile -NonInteractive -File "C:\RunWeft\Start-RunWeft.ps1" -Component HTTPS` |

把表中的路径换成实际目录。保存任务后启动它们，再验证 HTTPS 健康接口。

在运行 Agent 的工作电脑上安装 RunWeft Connector，配对地址填 `https://你的域名`。继续使用 Claude Desktop 或 CodeBuddy 时，Connector 和桌面应用仍在工作电脑上运行。[Connector 配对指南](https://github.com/YoungsGao/RunWeft/blob/6bd9e46/connector/README.md)

备份时一同保留部署配置 `RunWeft.psd1`、`secrets`、`data` 以及 MySQL 数据库备份。升级前保存相同版本的旧 ZIP，便于回退。
