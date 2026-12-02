# 更新日志

本项目的主要变更记录在此文件中。版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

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
