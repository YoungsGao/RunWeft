# RunWeft · CodeBuddy 桌面续聊

适用于 Windows 上的 CodeBuddy CN 1.106.1 和内置 coding-copilot 3.10.0。桌面扩展在本机用现有设备协议连接 `http://127.0.0.1:8080`。手机使用同一个 RunWeft 服务及账号。

1. 在 IDE 的 CodeBuddy 聊天面板中打开已有对话。如果对话在单独的 **Agents** 窗口，先在 CodeBuddy CN 编辑器打开该任务自己的工作目录，核对侧栏中显示了同一条消息。命令在编辑器的命令面板中运行。扩展需要该文件夹处于受信任状态。
2. 按 `Ctrl+Shift+P`，运行 **RunWeft: 连接当前 CodeBuddy 对话**。核对对话标识与消息数，选择「共享此对话」。
3. 首次使用时，在 Agents Anywhere 左栏「设备」旁点 **＋**，按命令行配对流程输入扩展通知中的六位码，给设备命名为 **CodeBuddy 桌面**。后续在同一工作区可以复用此设备。
4. 在手机的会话列表中打开 **CodeBuddy 桌面 · 标识末八位**，启用「接管」，发送文字。让 IDE 保持打开并停留在该对话，工具审批在电脑上完成。桌面完成的文字回复会出现在手机 Timeline。
5. 在命令面板运行 **RunWeft: 停止共享 CodeBuddy 对话** 可断开设备。已经同步的记录仍保存在服务端。「输出 → RunWeft」可查看连接或同步错误。

扩展只同步选定会话的可见用户文字与已完成的助手文字。凭据保存在 IDE 的 SecretStorage。内置插件的命令和历史文件格式可能随 IDE 升级改变。

启用模型切换后，在 Agents Anywhere 接管该会话，等待当前回复完成，再从输入框下方选择模型。列表取自 CodeBuddy 当前账号，选择写入原桌面会话。

## 从源码安装

在此目录运行 `npm ci`，然后运行 `npx @vscode/vsce package --out runweft-desktop.vsix`。在 CodeBuddy CN 的扩展菜单选择「从 VSIX 安装」，选中该文件。

CodeBuddy CN 1.106.1 的模型接口需要本机兼容补丁。在此目录运行 `node install-native-models.js "<CodeBuddy CN 安装目录>"`，再重新加载聊天所在的 IDE 窗口。命令会校验安装文件的哈希并备份原件。给同一条命令追加 `--restore` 并重新加载即可还原。
