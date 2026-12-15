# 更新日志

本项目的主要变更记录在此文件中。版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

## 未发布

### 私人工作台与部署

- Compose 和 Linux 部署包默认启动 Go、MySQL、Redis、RabbitMQ。凭据初始化脚本自动补齐 RabbitMQ 文件，保留已有密钥。升级前请核对[原项目名、数据卷和连接设置](docs/deployment/source.md#升级已有部署)。
- 常规 CI 验证 Redis 路由、RabbitMQ 任务恢复、Compose 消费者以及备份还原。更新项目概览、展示页文案和[通用部署指南](docs/deployment/source.md)。
- 增加[源码部署和 Tailscale 接入](docs/deployment/private.md)、Windows 按需启动与历史同步说明。展示页更新了部署入口、跨设备交接说明和测试范围。

### 团队与跨设备协作

- 新增[自定义团队](docs/team-orchestration.md)，可指定角色、职责、设备、项目、Agent 实例和模型。支持串行、并行、依赖汇总、模型拆解建议以及角色和方案复用。
- 服务端持久化进度和子会话绑定，重启后检查未完成任务。停止团队时取消待派发任务，并向可控制的子会话请求中断。
- MCP 可按设备授权读取、任务执行、审批和工作区操作。支持撤销令牌。Connector 可注册用户配置的 ACP 程序。
- 团队统一在「多智能体编排」里运行。默认执行与复核，可载入研发交付方案。移除独立 Agent Platform 集成，Windows 启动和健康检查不再依赖 WSL 或固定数量的实例。

### 会话与工作台

- Codex 根据回合归属处理发送和停止，增加排队投递记录、未确认提示和原窗口停止入口。刷新可用模型，补读可确认的模型与访问权限。
- 支持按角色选择 Codex、Claude 及兼容 ACP 程序的推理强度。按项目读取 ACP 目录，修复已有会话无法切换模型和推理强度的问题。
- 修复个人设置重置密码接口，保留当前登录。同步上游 ACP 推理内容展示和 Pi 历史读取修复。

### 升级与验证

- 服务端启动时自动迁移至 008，停用旧流程并保留历史。升级前备份 MySQL 和附件，查看[迁移与回滚步骤](docs/team-orchestration.md#验证与升级)。
- 发布流程从固定上游快照构建 [RunWeft Web 工作台](integrations/agents-anywhere/README.md)。桌面端自定义工作台需单独构建，原版客户端安装包保持原样。
- 精简废弃适配器与迁移代码，保留协议测试样本。增加[属性测试和双设备回归](docs/regression-properties.md)，优化历史增量读取、目录请求合并和团队进度查询。

## 0.2.0 – 2026-12-02

### 发布与部署

- Linux amd64、arm64 发布包附预构建镜像和安装脚本。Windows x64 发布包附原生 Go 服务、Web 工作台和 Caddy。
- Connector 打包时包含依赖锁、Windows uv 和安装配对脚本，CodeBuddy 桌面扩展提供 VSIX。
- CodeBuddy 扩展支持配置公网 HTTPS 服务地址。设备凭据和原会话绑定按服务器保存。

### Claude Desktop 与 Codex 会话接管

- Windows 支持向 Claude Desktop 的原 Code 会话发送文本、同步回复，以及选择模型、推理强度和权限模式。
- Claude Desktop 的受支持工具审批可在接管会话中批准本次或拒绝。Connector 在执行前核对原窗口、工具调用与目标参数。
- Codex 桌面实时连接中断时允许补读运行中的会话历史。

### CodeBuddy 桌面续聊
- 凭据失效时可通过配对码重新绑定原设备，继续使用已有会话。
- 运行中的回复先行显示（约每 1.2 秒增量刷新），完成后补齐最终文字
- 思考过程显示为推理条目，工具调用识别为工具卡片（命令 / 文件修改 / 搜索），未知块类型跳过而不报错
- 请求等待审批时上报 `waiting_approval` 状态
- 历史文件暂时缺失或 IDE 正在写入时自动重试，连接不中断
- 发送结果未知时保留派发记录，重试同一消息会先核对是否已到达桌面

### Connector
- 仓库内置 RunWeft Connector（`connector/`），派生自上游连接器快照 98dd0e6，补中文安装、配对、后台运行与排障指南
- README、首页能力区与架构图、NOTICE 同步说明 Connector 的获取与安装方式

### 品牌与文档
- 项目更名并对外统一为 **续栈 RunWeft**，仓库地址迁移至 https://github.com/YoungsGao/RunWeft
- 新增 LICENSE（Apache 2.0）、NOTICE（含上游出处与早期 MIT 片段声明）、SECURITY、CONTRIBUTING 与更新日志
- README 重构为项目门面：新增徽章、架构图、能力概览与里程碑状态

### 修复
- 修复 `scripts/sync-spec.mjs` 与 PRD 页面文件尾部残留 NUL 字节导致 Node 无法解析、CI 失败的问题

## 0.1 – 2026-11-27

首个可运行版本（提交 `4d32957`）：

- Go 服务端：认证与 OAuth、设备与配对、会话与 Timeline 持久化、WebSocket 实时通道、附件、终端、工作流与异步任务
- 故障恢复：消息回执丢失的幂等重发与客户端断线补读，附带可复现实验（`scripts/lab/recovery_demo.py`）
- 部署：Docker Compose（Server、MySQL、Redis、可选 Caddy HTTPS 与 RabbitMQ）
- 文档：PRD 站点、零基础学习手册与技术文档
