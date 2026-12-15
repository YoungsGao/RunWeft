# 私网部署示例 · Tailscale 与 Windows 工作站

通用安装见[源码部署](source.md)。这里给出一种私网接入方案。示例使用一台 Linux 服务器、一台 Windows 执行端和手机浏览器。只用一台电脑可直接走 [本机快速启动](../../README.md#启动-go-后端)。已有数据请先读[升级与恢复](#升级与恢复)。

| 位置 | 启动哪些程序 | 连接到哪里 |
| --- | --- | --- |
| 服务器 | Docker Compose 中的 Go 服务、MySQL 8.4、Redis 和 RabbitMQ，Go 同时提供 Web 静态文件 | 只在服务器回环地址 `127.0.0.1:18090` 发布 HTTP |
| 手机 | Tailscale 和浏览器 | Tailscale Serve 给出的完整 HTTPS 地址 |
| 工作电脑 | Connector、实际使用的 Agent 和项目。可选桌面客户端 | 直接使用同一 HTTPS 地址，或按 [Windows 方案](../runweft-workstation.md) 通过 SSH 使用 `http://127.0.0.1:18091` |

项目目录和工具留在执行端。会话内容、审批、附件、投递记录和团队进度会传到服务器。启用历史同步前确认允许上传相关内容。跨设备依赖还会传递直接上游的最终回复。把服务器、备份、执行端和模型提供方都纳入数据访问评估。

## 1. 准备 Web

先按[通用部署步骤](source.md#构建工作台)生成静态文件，在服务器进入 RunWeft 根目录。下文使用 Bash，假设构建产物位于相邻的 `../Agents-Anywhere/web-next/out`。从其他机器上传的产物请使用实际路径。

## 2. 限制访问范围

手机和服务器加入同一 tailnet，确认访问规则允许手机连接服务器的 HTTPS 端口。先在服务器运行 `tailscale serve status`。如果已有站点，先给工作台分配独立入口，避免覆盖现有代理。空闲的默认 HTTPS 入口可按 [Tailscale Serve 官方说明](https://tailscale.com/kb/1242/tailscale-serve) 设置，按提示完成 HTTPS 授权。

~~~bash
tailscale serve --bg http://127.0.0.1:18090
tailscale serve status
~~~

记录输出中的 HTTPS 源地址，去掉结尾斜杠。Go 启动前代理可能返回 502。这里使用私网 Serve，无需启用公网 Funnel。宿主机上的 Tailscale 与 Docker 项目独立维护。

在 RunWeft 根目录初始化一次。已有配置和密钥应沿用。保护 `.env`、`.secrets/` 和设备凭据，切勿上传到 Git 或分享给其他用户。

~~~bash
umask 077
test -e .env || cp .env.example .env
python3 scripts/lab/init-secrets.py
~~~

编辑 `.env` 中相应变量，替换示例域名和路径。仅在使用 Windows SSH 方案时加入第二个来源。来源使用协议、主机和必要的端口，不带路径。

~~~dotenv
AA_PORT=18090
AA_PUBLIC_ORIGIN=https://workbench.example.ts.net
AA_ALLOWED_ORIGINS=https://workbench.example.ts.net,http://127.0.0.1:18091
AA_WEB_EXPORT=/absolute/path/to/Agents-Anywhere/web-next/out
AA_REGISTRATION_OPEN=false
~~~

## 3. 启动并认领账号

~~~bash
dc() { docker compose -p runweft -f compose.yaml -f compose.web.yaml "$@"; }
dc config --services
dc up --build -d --wait
dc ps
curl -fsS http://127.0.0.1:18090/api/v2/health/ready
~~~

`dc` 仅在当前 shell 生效。后续维护使用相同的项目名、配置文件和环境变量。默认包含 `mysql`、`redis`、`rabbitmq` 和 `server`，应全部健康。预期顶层状态为 `ready`，数据库与 Redis 为 `ok`。RabbitMQ 消费状态需[单独检查](source.md#检查服务)。这一步只验证服务，接下来还要验证页面和实际设备。

1. 在手机连上 Tailscale 后用浏览器打开完整 HTTPS 地址。首页应出现初始化或登录页面。手机的 127.0.0.1 指向手机自身。
2. 空库首次启动后 30 分钟内，在受信任的终端私下读取 `.secrets/setup_token`，在初始化页面创建管理员邮箱和密码。过期且库仍为空时可执行 `dc restart server` 后重试。已初始化的库使用原账号登录。Tailscale 身份与工作台账号分别管理。
3. 按 [Connector 说明](../../connector/README.md) 在工作电脑安装依赖。直接连接时用实际 HTTPS 地址替换配对命令里的本机 URL。使用 SSH 时按 [工作站指南](../runweft-workstation.md#首次配置) 配对。每个系统用户只运行一个 Connector。
4. 在设备页确认在线，添加执行端实际存在的项目目录，检查 Agent 登录和模型。用测试目录发送“只读列出项目顶层文件”，确认手机和电脑看到同一条结果。然后试一次[执行与复核](../team-orchestration.md)，需要审批时进入子会话核对操作。
5. 电脑休眠后仍可从服务器查看已同步记录。需要继续执行时，让对应电脑恢复联网并启动执行端。刷新手机页面，核对设备、回合和投递记录，再决定是否重试。

## 升级与恢复

- 记录当前提交、Compose 项目名和所有覆盖文件、MySQL 版本和卷映射。按[升级说明](source.md#升级已有部署)补齐 RabbitMQ 凭据，移除原来的 Redis 和 RabbitMQ 叠加参数。使用外部实例时先核对连接目标。不要对共享服务器执行批量清理。
- 先停止新任务，核对模型执行、审批和未确认投递。备份 MySQL、附件、原应用密钥、部署配置及本机配对文件。仓库默认镜像版本见 [compose.yaml](../../compose.yaml)，已有较新 MySQL 的数据卷请沿用兼容版本，避免降级。
- 下例只适用于上文的标准 Compose 目录和项目。备份会短暂停止正在运行的 Go 服务，完成后尝试恢复。使用外部数据库、自定义 socket 或绑定目录时按实际存储设计另做备份，并核对还原。密钥须单独安全保存。

~~~bash
mkdir -p backups
python3 scripts/lab/snapshots.py backup backups/before-upgrade --project runweft -f compose.web.yaml
~~~

- 在独立项目、空卷和不同端口演练[还原](../backend/d01-d09.md)。使用与备份相配的代码和原应用密钥验证登录、旧会话、附件和设备绑定。确认后再更新生产。不要用 `down -v` 做升级。
- 新服务启动时自动迁移到 008。旧 Agent Platform 的实例停用，历史保留，未确认的外部执行须人工核对。旧方案要重新选择 Agent。按[迁移与回滚说明](../team-orchestration.md#验证与升级)安排回退，避免旧程序直接写升级后的数据库。
- 用新导出替换 Web，执行 `dc up --build -d --wait`，再更新 Connector 与定制桌面工作台。复查健康、旧历史和新消息。回退时先停写，保留现场副本，再将程序、数据库、附件、密钥和客户端恢复到相配的版本。

## 排查顺序

| 现象 | 先检查 |
| --- | --- |
| 手机打不开，服务器本机正常 | 检查 tailnet、设备权限、Serve 目标端口和完整 HTTPS 地址。服务器上检查 `dc ps`、`dc logs --tail 60 server` |
| 健康正常但没有首页或编排入口 | 确认加载 Web 覆盖文件、挂载目录含 index.html、工作台应用了补丁，再刷新页面 |
| 登录后实时消息收不到 | 检查反向代理的 WebSocket 升级、实际来源和允许列表。重连后核对时间线 |
| 桌面连接报 open circuit | 检查 SSH 隧道、18091 的就绪响应和桌面启动入口，再检查客户端本地控制服务。保留原配对配置 |
| 登录后列表空白 | 确认访问同一实例、同一账号及工作机，核对历史同步开关和原生目录。新数据库不会自动拥有另一台服务器的数据 |
| 已发送但看不到执行结果 | 查投递记录和原窗口，区分排队、已执行、结果未知。未确认时避免新建重复任务 |
