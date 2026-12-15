# 从源码部署 RunWeft

本指南用同一台电脑完成第一次登录和配对。部署到独立服务器时，只需在服务器上运行工作台与后端，在保存项目的电脑上运行 Connector。两者之间需要可达的服务地址。已有数据请先读[升级已有部署](#升级已有部署)。

| 环境 | 准备工作 |
| --- | --- |
| 服务端 | Docker Engine、Compose v2.24.4+、Python 3.12+。可通过 `docker version` 与 `docker compose version` 检查 |
| Web 构建环境 | Git、Python 3.13、Node.js 24。可以在另一台机器构建，将完整的 out 目录复制到服务器 |
| 执行端 | Python 3.12+、uv、本机已安装并登录的编程 Agent、可用的项目目录 |
| 访问端 | 现代浏览器。手机与电脑使用同一个服务端账号 |

## 构建工作台

以下命令适用于 Bash。Windows 用户可改用 [PowerShell 工作台构建步骤](../../integrations/agents-anywhere/README.md)。从空目录开始，服务端和执行端使用同一个 RunWeft 版本。

~~~bash
set -e
git clone https://github.com/YoungsGao/RunWeft.git
cd RunWeft
git rev-parse HEAD
git clone --no-checkout https://github.com/anywhere-labs/Agents-Anywhere.git ../Agents-Anywhere
git -C ../Agents-Anywhere checkout --detach 98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008
python3 scripts/prepare-workbench.py ../Agents-Anywhere
(
  cd ../Agents-Anywhere/web-next
  npm install --no-package-lock --legacy-peer-deps --no-audit --no-fund
  NEXT_OUTPUT=export npm run build -- --webpack
  npm test
)
test -s ../Agents-Anywhere/web-next/out/index.html
~~~

记录 RunWeft 提交号。后端、补丁和 Connector 应取自同一提交。升级时从干净的上游快照重新构建。不要把带有个人修改的目录作为补丁目标。

## 启动服务

在 RunWeft 根目录执行。默认项目使用当前目录作为 Compose 项目名，宿主机只在 `127.0.0.1:8080` 发布工作台和 API。若使用其他端口，请同步修改下文地址。

~~~bash
test -e .env || cp .env.example .env
python3 scripts/lab/init-secrets.py
export AA_WEB_EXPORT="$(cd ../Agents-Anywhere/web-next/out && pwd)"
dc() { docker compose -f compose.yaml -f compose.web.yaml "$@"; }
dc config --services
dc up --build -d --wait --wait-timeout 180
~~~

如需长期维护，可将 `AA_WEB_EXPORT` 的绝对路径写入 `.env`，每次在相同目录使用同一组 Compose 文件。上面的 `dc` 函数仅在当前 shell 内有效。只运行 API 时可省略 Web 构建，生成凭据后直接执行 `docker compose up --build -d --wait`。

默认 [Compose](../../compose.yaml) 启动以下四个服务。MySQL、Redis 和 RabbitMQ 仅通过容器网络访问。应用密钥和服务凭据通过文件挂载，默认位于 `.secrets/`。若指定了其他 `AA_SECRET_DIR`，初始化时须用 `--directory` 指向同一位置。

| 服务 | 负责什么 | 持久化范围 |
| --- | --- | --- |
| server | 提供 Web、API、设备连接与团队调度 | 附件位于 files-data 卷 |
| mysql | 保存账号、会话、投递记录、团队进度与后台任务 | mysql-data 卷 |
| redis | 维护设备连接租约、跨实例消息与短期票据 | 使用内存，连接重建时重新申请租约和票据 |
| rabbitmq | 把用量统计和缩略图任务交给后台消费者 | rabbitmq-data 卷，任务进度另存于 MySQL |

## 检查服务

~~~bash
dc ps
curl -fsS http://127.0.0.1:8080/api/v2/health/ready
dc exec -T rabbitmq rabbitmqctl -q list_queues name consumers
~~~

检查四个容器均为 healthy。就绪接口应返回 `ready`，数据库和 Redis 的状态均为 `ok`。RabbitMQ 消费者连接可能稍晚建立，队列 `agents-anywhere.jobs.v1` 应至少有一个消费者。就绪接口不代表后台作业已完成。若一直为零，查看 `dc logs --tail 80 server rabbitmq`，核对原始密码文件与 RabbitMQ 数据卷是否匹配。[异步任务排查](../backend/e01-e02.md)

## 登录与配对

1. 访问 [本机工作台](http://127.0.0.1:8080/)。空库初始化时，在可信终端私下读取 `.secrets/setup_token`，用它创建首个管理员，自行设置邮箱和密码。口令在服务进程启动后 30 分钟内有效。若仍是空库，可用 `dc restart server` 重新开始计时。
2. 在执行端进入同一版本的仓库，运行下方命令。如果使用独立服务器，请将示例 URL 改成执行端可以访问的 HTTPS 地址。
3. 在已登录的网页打开「设备 → ＋ → 使用配对码」，输入终端显示的六位码并命名。配对完成后运行 `uv run anywhere-cli start`，保持进程在线。
4. 在设备中选择 Agent 并登记本机项目。创建会话，发送“只读列出项目的顶层文件”，核对时间线和执行结果。推理调用可能产生费用。

~~~bash
cd connector
uv sync --locked
uv run anywhere-cli pair http://127.0.0.1:8080 --no-start
~~~

配对凭据默认位于 `~/.agents-anywhere/connector.json`。已配对的设备可以直接启动。历史同步仅覆盖当前用户可读取且受到支持的原生来源。同步前确认相关会话内容允许传到服务器。[执行端配置与权限](../../connector/README.md)

## 远程访问

手机或另一台电脑需能访问同一服务地址。在本机打开的 `127.0.0.1` 只指向该设备。根据网络环境选择一种入口。

- **已有 HTTPS 入口**。将域名代理到服务所在主机的回环端口，转发 WebSocket 升级请求。将 `AA_PUBLIC_ORIGIN` 设为实际 HTTPS 源地址。如需额外浏览器来源，使用 `AA_ALLOWED_ORIGINS` 列出可信来源。修改环境后用原配置执行 `dc up -d --wait`。
- **自有域名**。配置 DNS、证书签发所需的网络条件以及 `.env` 中的 `AA_DOMAIN` 和 `AA_PUBLIC_ORIGIN`。在启动命令中加入 `-f compose.https.yaml`，由 Caddy 处理 HTTPS。该文件会改用 80 和 443 端口，后续检查应使用 HTTPS 地址。[域名与代理](../backend/d01-d09.md#d03--域名https上传与长连接)
- **仅限私网**。可使用已有内网入口或组网服务，按访问范围限制设备。[一种私网配置示例](private.md)

以上三种方式都使用 RunWeft 账号登录。只有执行任务的工作机需要安装 Connector。

## 升级已有部署

1. 确认没有正在执行或等待审批的任务。保留原提交、Compose 项目名、卷映射与 MySQL 版本。停止新写入后备份数据库、附件、密钥、配置和本机配对文件。用原版本在独立项目中验证还原。[备份与恢复](../backend/d01-d09.md#d07--备份恢复与回退)
2. 在原密钥目录重新运行 `python3 scripts/lab/init-secrets.py`。脚本只补缺失文件。如果已经有 RabbitMQ 卷但遗失原密码，请先恢复配套密钥。新生成的密码不会自动修改存量队列账号。
3. 从旧命令中移除 `-f compose.redis.yaml` 和 `-f compose.mq.yaml`，保留 Web、HTTPS 等其他文件和原项目名。已使用外部中间件的部署请先核对地址、卷与自定义覆盖文件，避免误连新实例。多副本需共享应用密钥、数据库、Redis 协调范围、RabbitMQ vhost 和附件存储。
4. 重新构建工作台和服务，在原项目执行带有相同覆盖文件的 `up --build -d --wait`。启动会自动执行迁移。更新 Connector 后检查登录、历史、附件和新消息。[版本迁移与回滚](../team-orchestration.md#验证与升级)

日常暂停可用 `dc stop`，重新启动用 `dc up -d --wait`。维护时请保留数据卷，避免使用 `down -v`。
