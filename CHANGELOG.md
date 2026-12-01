# 更新日志

本项目的主要变更记录在此文件中。版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

## 未发布

### Connector
- 仓库内置 RunWeft Connector（`connector/`），派生自上游连接器快照 98dd0e6，补中文安装、配对、后台运行与排障指南
- README、首页能力区与架构图、NOTICE 同步说明 Connector 的获取与安装方式

### 品牌与文档
- 项目更名并对外统一为 **续栈 RunWeft**，仓库地址迁移至 https://github.com/YoungsGao/RunWeft
- 新增 LICENSE（Apache 2.0）、NOTICE（含上游出处与早期 MIT 片段声明）、SECURITY、CONTRIBUTING 与更新日志
- README 重构为项目门面：新增徽章、架构图、能力概览与里程碑状态

### CodeBuddy 接入
- 新增 CodeBuddy 桌面续聊扩展（`integrations/codebuddy-desktop`），把 CodeBuddy CN 桌面对话绑定到本机 RunWeft 服务，支持在手机上接管已有对话
- 服务端支持通过 Connector 以 `codebuddy --acp` 启动 CodeBuddy Code 会话
- 桌面扩展补充原生模型切换命令（含安装文件哈希校验与还原）

### 修复
- 修复 `scripts/sync-spec.mjs` 文件尾部残留 NUL 字节导致 Node 无法解析、CI 失败的问题

## 0.1 – 2026-11-27

首个可运行版本（提交 `4d32957`）：

- Go 服务端：认证与 OAuth、设备与配对、会话与 Timeline 持久化、WebSocket 实时通道、附件、终端、工作流与异步任务
- 故障恢复：消息�