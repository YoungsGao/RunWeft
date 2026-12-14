# 构建 RunWeft 工作台

新版 Web 和桌面工作台共用编排、Agent Platform、消息操作和投递记录组件。客户端补丁基于 [Agents Anywhere 98dd0e6e](https://github.com/anywhere-labs/Agents-Anywhere/tree/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008)。构建普通多智能体团队只需完成下面的客户端步骤。

## 1. 准备源码

使用 Git、Python 3.13 和 Node.js 24。以下 PowerShell 7 命令从 RunWeft 根目录执行，使用一个新的相邻目录。已有个人修改的上游仓库请保留。

~~~powershell
git clone --no-checkout https://github.com/anywhere-labs/Agents-Anywhere.git ../Agents-Anywhere
if ($LASTEXITCODE) { throw '请选择空目录' }
git -C ../Agents-Anywhere checkout --detach 98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008
if ($LASTEXITCODE) { throw '上游版本不匹配' }
python scripts/prepare-workbench.py ../Agents-Anywhere
if ($LASTEXITCODE) { throw '请检查上游版本和工作区状态' }
~~~

[准备脚本](../../scripts/prepare-workbench.py)先校验 [client.patch](client.patch)，再应用修改、复制四个共享组件到两个工作台。加 `--check` 可只做检查。脚本会拒绝覆盖已有组件，同一份源码只运行一次。

## 2. 构建 Web

~~~powershell
$env:NEXT_OUTPUT = 'export'
Push-Location ../Agents-Anywhere/web-next
try {
    npm install --no-package-lock --legacy-peer-deps --no-audit --no-fund
    if ($LASTEXITCODE) { throw '依赖安装失败' }
    npm run build -- --webpack
    if ($LASTEXITCODE) { throw '构建失败' }
    npm test
    if ($LASTEXITCODE) { throw '测试失败' }
} finally { Pop-Location }
~~~

将 `../Agents-Anywhere/web-next/out` 挂载给 [Compose](../../README.md#启动-go-后端)，或将其绝对路径设为 Go 服务的 `AA_WEB_DIR`。更新时保留旧版静态资源供已打开的页面使用，最后替换入口文件。刷新后在「新会话」确认能打开「多智能体编排」。

## 3. 可选的 Windows 桌面工作台

将上一步的目录改为 `../Agents-Anywhere/desktop-workbench/renderer`。构建前额外设置 `$env:NEXT_PUBLIC_RUNWEFT_REMOTE_CLIENT = '1'`，由独立服务维护 Connector。生成的 `out` 是渲染页面，运行时需要兼容的 Electron 客户端。用 `WORKBENCH_WEB_OUT_DIR` 指向导出目录，`WORKBENCH_API_ORIGIN` 指向 Go 服务地址。参见[启动脚本](../../deploy/windows/Start-AgentsAnywhere.ps1)和[常驻部署示例](../../docs/runweft-workstation.md)。

## 4. 可选的 Agent Platform 五阶段流程

此流程还需要独立的 Agent Platform 源码。已验证基线为 `06f5bc68f38d401855af1313608d2f259fd216c2`。在该项目的干净副本上应用 [platform.patch](platform.patch)，再按[平台文档](../../docs/agent-platform.md)配置机器接口和五个实例。

~~~powershell
$patch = (Resolve-Path integrations/agents-anywhere/platform.patch).Path
git -C ../agent-platform apply --check $patch
if ($LASTEXITCODE) { throw '请检查平台版本和工作区状态' }
git -C ../agent-platform apply $patch
~~~

## 验收

- 按[团队测试步骤](../../docs/team-orchestration.md#验证与升级)运行双设备测试。分别让 `AA_TEST_TEAM_WEB` 指向两个工作台的导出目录。
- 手动检查默认模型、指定模型和推理强度。换项目后检查 ACP 目录，打开子会话修改强度，再发一条消息。
- 调整文件预览宽度，检查键盘操作、折叠和恢复。两个工作台使用 `react-resizable-panels` 4.24.1。
