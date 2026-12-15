# 参与贡献

欢迎提交 Issue 和 Pull Request。本项目以「可复现」「有证据」为标准衡量功能：服务端声明支持某项能力时，需要同时给出协议测试、集成测试或真实设备的验收记录。

## 开发环境

- Go 版本见 `go.mod`（≥ 1.26），Node.js 24（客户端属性测试直接运行 TypeScript）
- Connector 需要 Python ≥ 3.12 与 [uv](https://docs.astral.sh/uv/)
- Docker Compose 默认启动 Go、MySQL、Redis、RabbitMQ。直接运行 Go 需要 MySQL，Redis 与 RabbitMQ 由连接参数控制。
- 启动方式见 [README](README.md)，完整验收流程见 [部署手册](docs/backend/d01-d09.md)

## 常用命令

```sh
npm run sync   # 从 docs/prd/spec.md 重新生成 docs/prd/requirements.json
npm ci --prefix integrations/codebuddy-desktop
npm test       # 运行需求站点与桌面扩展的单元测试
npm run test:client
python -m unittest discover -s tests -p 'test_*.py'
gofmt -l cmd internal   # 检查 Go 格式（应无输出）
go vet ./...
go test ./...  # 需要 MySQL；环境变量见 .github/workflows/quality.yml
cd connector && uv sync && uv run pytest -q   # Connector 测试
```

修改工作台时请按[构建指南](integrations/agents-anywhere/README.md)从固定快照验证补丁，同时检查 Web 和桌面端。新增回归用例时，将触发条件和对应测试补充到[回归矩阵](docs/regression-properties.md)。跨设备执行、模型选择和 MCP 授权的验收见[双设备测试](docs/team-orchestration.md#验证与升级)。

## 修改 PRD 的流程

产品需求以 `docs/prd/spec.md` 为唯一来源。修改需求条目后执行 `npm run sync`，再运行 `npm test` 验证：测试会逐条核对需求 ID、标题和验收标准与原始方案一致，并检查引用完整性。

## 提交规范

- 一个提交只做一件事，标题用中文或英文简述结果
- 涉及行为变化时，在提交说明中写出验证方式（运行的测试或实验输出）
- 不要提交 `.env`、`.secrets/`、数据库导出或任何真实凭据
- 文档示例中的密钥、令牌和域名一律使用占位符

## Pull Request 检查项

1. `gofmt -l cmd internal` 无输出
2. `go vet ./...` 与 `go test ./...` 通过（CI 使用 MySQL 8.4、Redis 7、RabbitMQ 4）
3. `npm test` 通过
4. 新增或修改的公开接口在 `docs/` 下有对应说明

## 许可证

提交代码即表示你同意以 [Apache License 2.0](LICENSE) 授权你的贡献。上游派生关系见 [NOTICE](NOTICE)。
