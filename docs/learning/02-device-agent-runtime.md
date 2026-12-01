# 第二课 · 工作电脑上的 Agent 怎样读文件、汇报进度和等待审批

你在手机上发了一句话「请读一下 README，用三句话概括启动步骤。」第一课跟踪这句话怎样抵达工作电脑。这一课把视角移到电脑上。**文字指令怎样变成一次真正的文件读取？手机看到的“正在执行工具”从哪里来？如果电脑需要你批准，它又怎样等到正确的那个回答？**

普通路径跟踪同一段读取 README 的会话。审批一节另外假设本轮的某个工具动作确实触发了原生审批。是否需要审批由实际动作和生效的权限设置决定。学习本课只需要阅读代码和测试，示例 ID 都可以代入纸上推演。[第一课 · 消息怎样到达设备](01-existing-session-message.md)

[跳到逐节面试速答](#section-answers)

| 想弄清的问题 | 阅读位置 |
| --- | --- |
| 模型、Codex、Connector 和 Go 各做什么？ | [角色和运行环境](#roles) |
| 设备怎样选实例、续原来的对话、启动一轮？ | [实例的创建与选择](#runtime) · [启动回合](#turn) |
| 为什么一条消息会逐渐变长，工具输出会单独出现？ | [工具和事件流](#stream) · [两段文字的演算](#timeline) |
| 点“批准”究竟批准了哪件事？ | [从原生请求到手机，再回到 Codex](#approval) |
| 中断、失败、断线和换 Agent 时会怎样？ | [结束与中断](#end) · [用 Pi 对照](#pi) |
| 怎样自己验证和复述？ | [测试练习](#exercises) · [面试问答](#interview) |

<a id="roles"></a>

## 1. 一句“读 README”在设备上意味着什么？

假设两台电脑都有名为 `README.md` 的文件，内容不同。只把“读 README”这几个字交给语言模型，它从哪里获得你那一份文件的字节？这里需要一个**能够访问工作目录的执行程序**。Codex 在设备上管理原生会话、与模型服务交互，并根据配置调用工具。工具读取对应目录中的文件，结果成为本轮后续处理的输入，最后产生面向用户的回答。

可以把一次 Agent 回合写成下面的顺序。用户给出目标 → 模型结合当前上下文提出下一步 → 执行程序按权限运行工具 → 把工具结果带回本轮 → 继续调用工具或给出回答。一次任务可以没有工具调用，也可以有多次。这个过程说明各方的职责。本项目可以直接观察到的是 Codex 的请求、工具事件和结果。模型内部如何计算、一次真实回合调用了模型几次，要有对应证据才能回答。

| 角色 | 本课中的具体工作 | 看哪里能确认 |
| --- | --- | --- |
| 手机 / Web | 提交用户输入，展示活动。有审批时显示可选按钮 | 会话页面收到的消息、工具条目和 notice |
| Go Server | 验证用户与会话，定位设备，转发操作，把历史写入 MySQL | `session.send_message`、`interaction.respond` 和 Timeline 写入 |
| 设备上的 Python Connector | 管理 Runtime 实例，把平台操作翻译成原生调用，把原生事件翻译回平台格式 | `RuntimeSupervisor`、`CodexRuntime`、通知处理器 |
| Codex 本地执行端 | 持有或恢复原生 thread，在其工作环境中运行一轮，产生文本、工具与审批事件 | `turn/start`、`item/commandExecution/outputDelta` 等原生接口 |
| 模型服务 | 根据送来的上下文生成后续内容或工具调用意图 | 由 Codex 的模型配置决定连接目标。“设备端执行”本身不能推出“模型在设备上推理” |

两条连接也要分开看。**工作电脑 ↔ Go** 是 Connector 的远程设备通道。**Connector ↔ 本机 Codex** 可以使用 SDK 驱动的 app-server，或走已持有对话的桌面进程。app-server 是 Codex 暴露程序接口的本地服务，与项目里的 Go Server 是两个不同的进程角色。冻结版本里可以看到启动参数 `app-server --listen stdio://`，其中 stdio 指进程的标准输入和输出。[设备部署位置](../backend/d01-d09.md) · [Codex app-server 客户端](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L1460)

```mermaid
sequenceDiagram
    participant S as Go Server
    participant C as 电脑上的 Connector
    participant A as 本机 Codex
    participant W as 项目工作区
    S->>C: session.send_message
    C->>A: 在已有 thread 上启动 turn
    A-->>C: 启动结果
    C-->>S: 发送回执
    opt 本轮某项动作需要批准
        A->>C: 请求审批
        C->>S: 通知手机展示审批
        S->>C: 转发用户选择
        C->>A: 回答原来的审批请求
    end
    A->>W: 通过工具读取 README
    W-->>A: 文件内容或读取错误
    A-->>C: 工具活动和回答片段
    C-->>S: Timeline 和状态更新
    A-->>C: 本轮结束
    C-->>S: session.turnEnded
```

图中只展开设备相关的通信，模型交互没有逐次绘出。回执和第一条实时事件可能交错到达。下面使用 `sess_readme` 表示平台会话，`rti_work` 表示设备上的 Codex 实例，`thread_42` 表示原生对话，`msg_readme_01` 表示这次用户发送，`turn_7` 表示原生执行回合。它们类似地址中的不同层次，后面每次选目标只用相应的那一层。

<a id="runtime"></a>

## 2. 在你点发送之前，设备怎样有了一个可用的 Runtime？

### 2.1 手机上有两个 Codex，电脑怎么知道要启动哪个？

假设你在同一台电脑上配了两个 Codex，一个叫“工作用”，一个叫“个人用”。现在你启用“工作用”，还没输入“读 README”。电脑眼下只要做一件事：把工作用的那一套准备好，等你稍后发消息。

从管这件事的代码往下读。**Supervisor** 记着电脑上有哪些实例、谁在运行。它找到“工作用”这条记录，看到类型是 `codex`，就请懂得怎样创建 Codex 的代码，也就是 **Provider**，按这份配置准备一个对象。这个具体对象把启动、发消息等操作接到 Codex 上；平台用实例编号 `rti_work` 指到工作用的这一套。这里说的“对象”就是程序内存里一份带数据、也能调用方法的东西。

**第一步，按工作配置准备一个能操作 Codex 的对象。**

```python
native_runtime = await entry.provider.create_runtime(config, scoped_host)
```

从右往左读。`entry` 是 Supervisor 正在处理的那条记录，`entry.provider` 找到负责 Codex 的创建代码。`config` 是“工作用”的配置，`scoped_host` 让以后从这个实例发出的通知带上正确的实例身份。`await` 表示等创建操作结束，再把得到的对象存进左边的 `native_runtime`。到这里，程序已经拿到了操作 Codex 的对象。

**第二步，把“工作用的编号”和“刚创建的对象”放在一起。**

```python
bound_runtime = RuntimeInstance(
    instance=instance,
    native_runtime=native_runtime,
)
```

可以把 `bound_runtime` 想成一张登记卡。卡上记两项东西：平台上它是谁（`instance` 里有 `rti_work` 这个编号），实际由谁办事（刚得到的 `native_runtime`）。这一步沿用同一个对象。以后平台按 `rti_work` 找过来，就能找到工作用的那一个。代码里 `instance=instance` 左边是要填写的参数名，右边是手头已有的变量。

**第三步，启动它，等它准备好接任务。**

```python
await bound_runtime.start()
```

这行调用刚才登记好的对象，等待它完成启动。区分两个时刻很有用：现在的 `start()` 是启用这套 Codex。等你稍后发出“读 README”，才会对相应会话调用 `start_turn(...)`，开始处理具体任务。若启动出错，Supervisor 会尝试清理并记录错误。[Supervisor 启动流程](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtime_protocol/supervisor.py#L433) · [Codex Provider 创建实例](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/provider.py#L264)

**以后看到 `client` 和 `host`，看这次要和谁说话。** 假设本机 Codex 想执行某个动作，需要你批准。设备端代码用 `self.host.notice_upsert(...)` **朝平台**报告“有一件事等用户批准”，手机于是可以显示按钮。你点同意，决定经 Go 回到设备后，代码用 `self.client.respond(...)` **朝本机 Codex**回答“用户同意了”。这里的 `host` 和 `client` 是同一段设备端代码用来联系两边的接口。

### 2.2 第一次启动时，谁把“收到消息以后找我”登记下来？

沿用“工作用 Codex”。假设你刚启用它，还没发“读 README”。程序现在可以提前告诉 SDK 客户端一件事：以后 Codex 有了文本、工具活动或审批通知，交给哪个函数处理？把方法签名补上，就能看清两个层次的 `start`。

```python
async def start(self) -> None:
    if self.started:
        return
    if self.client is not None:
        await self.client.start(self.handle_notification)
        await self.bootstrap()
    self.started = True
```

这里的 `self` 指正在执行本方法的 `CodexRuntimeLifecycle` 对象，它负责这套 Codex 的启动与停止。`self.started` 是这个对象的布尔标记，创建时是 `False`。`self.client` 是它持有的 SDK 客户端，可以为 `None`。`self.start()` 是外层初始化，`self.client.start(...)` 是外层要求客户端做的其中一步。两个方法的名字相同，接收调用的对象不同。[外层启动方法](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/lifecycle/runtime_lifecycle.py#L23)

**第一次进来，先沿缩进走一遍。** 假设 `started == False`，而且有客户端。

1. `if self.started` 的条件为假，跳过 `return`。如果条件为真，单独一行 `return` 会立刻结束整个方法，下面所有行都跳过。
2. `self.client is not None` 检查“手里有没有可调用的客户端对象”。这只能说明对象存在。是否能成功启动，要看下一行的结果。
3. `await self.client.start(self.handle_notification)` 把通知处理方法交给客户端，等待客户端完成自己的启动。在它正常返回前，这次外层调用还走不到 `bootstrap`。等待 I/O 期间，事件循环可以处理其他工作。这里也无需等第一条用户消息出现。
4. `await self.bootstrap()` 会尝试调用 `self.client.list_models()`，把返回的模型目录保存在 `self.model_list_result`。到这一步，项目读取的是可选模型信息，尚未为用户的 README 提问选择模型或生成回答。
5. `self.started = True` 给外层对象做记号。随后再次顺序调用 `start()` 就会在第一处 `return` 退出。调用 `stop()` 时，代码会在正常停止后把标记设回 `False`。[读取模型目录与停止](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/lifecycle/runtime_lifecycle.py#L31)

**最值得拆开的是第三行调用里的括号。** 下面是教学上的等价写法：

```python
handler = self.handle_notification   # 取出绑定到这个对象的处理方法
await self.client.start(handler)     # 启动客户端，把方法交给它
```

第一句像把一个联系人交给别人。交出联系人时不用凭空编一条通知。SDK 客户端的源码确实先做 `self._handler = handler` 把它保存起来，然后启动底层客户端。之后，某条真实消息到了，客户端在事件分发代码中执行 `await self._handler(message)`。这时才有具体的 `message`，也才轮到已登记的方法处理它。在 Python 中，调用 `async def` 方法得到协程，使用 `await` 或调度后才运行方法体；如果在登记处写 `self.handle_notification()`，还会因为没有传必需的 `message` 而报错。[客户端登记处理方法](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L194) · [交付具体事件](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L1351)

收到通知以后，外层的方法做什么？第一句 `await self.notifications.handle(message)` 交给负责解释 Codex 事件的代码。随后，如果配置了 `on_handled`，就再调用这个可选的后续处理方法。比如用户稍后真的发送“读 README”，设备可能产生一条工具输出事件；那条事件会沿刚登记的路径走，而无需为每条输出重新启动客户端。[通知处理方法](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/lifecycle/runtime_lifecycle.py#L46)

**换一个条件，预测最后的标记。**

| 进入方法时的情形 | 实际走到哪一步 | 外层 `started` |
| --- | --- | --- |
| 已经为 `True`，又调用一次 | 开头直接返回 | 保持 `True` |
| 初始为 `False`，`client is None` | 跳过第二个 `if` 里的两行，执行最后一行 | 变为 `True` |
| 初始为 `False`，客户端启动抛出异常 | 本方法没有捕获这个异常，后面的两行走不到 | 保持 `False` |
| 客户端启动成功，但读取模型目录抛出常规异常 | `bootstrap` 自己捕获并记录这类异常，返回外层 | 变为 `True` |

从第二、四行可以看出，`started` 能说明**外层已走完初始化流程**。它本身不足以证明客户端存在、目录已成功加载或某一轮 Agent 任务已完成。开头的判断解决已启动后的重复调用；单看这个布尔值也推不出两个同时进入的协程必定互斥。

### 2.3 手机的消息怎样找到正确实例？

设备收到 `session.send_message` 后，通过 Supervisor 取执行对象。`resolve_runtime` 先执行 `entry = self._entry(runtime_id)`，随后校验预期类型，还要检查实例是否真的在运行。

```python
if entry.status != "running" or entry.runtime is None:
    raise RuntimeUnavailableError(
        f"runtime instance {runtime_id!r} is not running "
        f"(status={entry.status!r})"
    )
return entry.runtime
```

沿用“工作用 Codex”。上一节的 `start()` 负责启动。现在手机已经发来“读 README”，Supervisor 要从登记表里取出 `rti_work`，交给后面的代码去调用。`entry` 是这个实例的登记记录，其中有两项要分开看：

| 检查什么 | 本例中问的问题 |
| --- | --- |
| `entry.status` | 这条记录标记为 `"starting"`、`"running"`，还是其他状态？ |
| `entry.runtime` | 记录里有没有真正可以调用 `start_turn(...)` 的对象？`None` 表示没有。 |

**先读条件。** `!=` 是“不等于”，`is None` 是“这个位置没有对象”。两项由 `or` 连接，只要其中一项为真，就进入缩进的 `raise`。Python 从左往右计算；左边一旦为真，就已经足以决定结果，右边不用再检查，这叫短路求值。

| 把值代入 | 左边：状态不等于 running | 右边：对象为空 | 实际走向 |
| --- | --- | --- | --- |
| `starting`，已经有对象 | 真 | 不再计算 | 抛异常。对象虽然存在，实例尚未标成可用 |
| `running`，对象为 `None` | 假 | 真 | 抛异常。只有状态标签，没有对象可以交出去 |
| `running`，已有对象 | 假 | 假 | 跳过 `raise`，走到 `return entry.runtime` |

第二行是用来理解条件的假设输入。把拒绝条件翻成允许条件就好记了：**状态为 `running`，而且对象存在，两项都满足才返回。**

**再读异常。** `RuntimeUnavailableError(...)` 创建一个“实例不可用”的异常对象，`raise` 把它抛给上层，于是本次 `resolve_runtime` 停在这里。括号中的两个 `f"..."` 是格式化字符串，Python 会把相邻的两段拼成一条消息。`{runtime_id!r}` 取变量的 `repr` 表示，因此字符串通常带引号。对 `rti_work` 和 `starting`，错误文字会是 `runtime instance 'rti_work' is not running (status='starting')`。文字用于说明发生了什么，真正决定控制流程的是 `if` 和 `raise`。

**最后读缩进。** `return entry.runtime` 与 `if` 对齐，只有没抛异常才会走到。它返回已经创建的 Runtime 对象。上一级拿到它后才能调用 `start_turn(...)`。此时“实例正在运行”表示它能接任务，“会话正在运行”表示某一轮已经在执行。工作用 Codex 可以已经启动，而你的 README 会话仍然空闲。[选择实例并检查状态](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtime_protocol/supervisor.py#L559) · [RPC 分派入口](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/runtime_rpc.py#L403)

**自测。** 如果把 `or` 改成 `and`，`running` 但对象为 `None` 时会怎样？左边为假，整个拒绝条件就为假，代码会错误地返回 `None`。调用方原本期待拿到一个可执行的对象，这正是这里需要 `or` 的原因。

<a id="turn"></a>

## 3. 续的是哪段对话？这轮由哪个进程启动？

### 3.1 平台指令进入原生对话

统一分派函数先解析 Go 传来的字典，再调用实例。第一课的发送 RPC 在这里进入设备端的执行代码。

```python
parsed = TurnStartParams.parse(params)
result = await runtime.start_turn(
    parsed.session_id,
    parsed.external_session_id,
    parsed.content,
    parsed.selections,
    parsed.attachments,
    parsed.client_message_id,
    cwd=parsed.cwd,
)
return operation_result_payload(result)
```

代入具体值，第一项是 `sess_readme`，用于把状态发回正确的平台会话。第二项是 `thread_42`，用于续上 Codex 的上下文。正文是同一句“请读一下 README”。`cwd` 是工作目录，可供具体 Runtime 使用。**同一目录里可以开两段对话**，路径不足以确定用户选的是哪段历史。本版 Codex 的已有会话入口以原生 thread 为续聊目标。`await` 表示等这个启动方法返回。解析时缺少必需的 `sessionId` 会先抛出异常，后面连启动方法都进不去。[参数解析](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/runtime_rpc_params.py#L406) · [统一发送接口](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/runtime_turn_rpc.py#L65)

Codex Runtime 接下来先绑定平台与原生会话，再确定负责写入的进程。

```python
await self._bind_state_session(session_id, external_session_id)
route = await self._ipc_route_for_write(session_id, external_session_id)
if route.kind == "blocked":
    return self._ipc_blocked_operation(route, external_session_id)
```

假设你在手机上打开昨天的对话，发出“帮我读一下 README”。Go 称这段对话为 `sess_readme`，电脑上的 Codex 称它为 `thread_42`。这是同一段对话在两套系统里的名字。四行都在 `CodexRuntime.start_turn` 里面，此时请求已经到达设备，正文还没有交给 Codex 执行。

**第一行把两边的会话 ID 对上。** `self` 是正在处理请求的 Codex Runtime 对象。方法名前的单下划线约定这个方法供内部使用。`await` 表示当前这次调用要等绑定方法执行完，才继续算路由。第一行没有用变量接收返回值，因为需要的是它对会话状态的更新。以后设备收到带 `thread_42` 的原生事件时，就能按这层对应关系找到 `sess_readme`。

为什么已有对话还需要绑定？设备可能先看见 Codex 对话，按原生 ID 推导出一个平台侧 ID，稍后才收到 Go 发来的正式 ID。绑定允许把先前的状态归到正式 ID 下。这里也有保护条件。如果没有传入原生 ID，绑定方法直接返回。如果原生对话已绑定到另一个正式会话，而请求中的平台 ID 又没有已有状态，方法会保留原绑定。这两个提前返回都只结束内部的绑定方法，外层仍继续计算路由。[绑定入口](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/runtime.py#L282) · [会话状态如何重新绑定](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtime_protocol/state_cache.py#L119)

**第二行决定由谁往这段对话里发起新一轮。** 这里的“写”指改变 Codex 对话的状态。即使你只让 Agent *读* README，往对话里添加一轮请求也是一次会话写入。IPC 指同一台电脑上的进程间通信，例如 Connector 可以借它联系持有这段对话的桌面 Codex。`route = await ...` 等路由方法得出结论，把结果对象存进变量 `route`。这时还没有提交“读 README”这轮任务。

| `route.kind` | 用 `thread_42` 理解 | `start_turn` 接下来做什么 |
| --- | --- | --- |
| `"local"` | 例如 Connector 自己持有这段对话 | 走本地回合控制器，通过 SDK 启动这一轮 |
| `"followed"` | Connector 已经跟上持有对话的进程，路由里带有对应的 `thread` 对象 | 使用 `route.thread`，由 IPC 控制器向持有方发起这一轮 |
| `"blocked"` | 例如发现其他进程持有写锁，却无法通过 IPC 联系持有方 | 返回拒绝结果，本次调用到此结束 |

**第三、四行要连起来读。** `route.kind` 取出结果对象的类别，`==` 判断它是否等于字符串 `"blocked"`。只有相等，才执行下一行缩进的 `return`。Python 先调用普通方法 `_ipc_blocked_operation(...)` 构造结果，再把它交给 `start_turn` 的调用方。这里的 `return` 写在外层 `start_turn` 中，因此后面的 IPC 和 SDK 启动代码都会跳过。读到 `blocked` 时可以问自己“如果这时改走 SDK 会怎样？”别的进程可能仍拿着写锁，换个入口仍会撞上同一把锁。[完整启动分支](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/runtime.py#L973)

**手机最终看见什么？** 假设探测持有方时出错，路由给出的错误码是 `codex_ipc_owner_unreachable`。设备端构造的结果含 `ok=False`、错误码、说明，以及 `executionState="rejected"` 等细节。如果这份 RPC 回包正常到达 Go，发送消息接口会返回 HTTP `409`，正文用 `detail.code` 和 `detail.message` 说明原因。它和第一课的“回执丢了”有一个可以实际判断的区别：这里设备明确答复“这次没有启动”；回执丢失时 Go 缺少证据，无法从超时判断设备有没有启动。[设备端拒绝结果](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/runtime.py#L601) · [Go 对回包的处理](../../internal/server/queue.go#L361)

**面试追问：什么时候可以再选一次路？** 第一次路由就得到 `blocked`，当前调用立即结束。只有已经走到后续 IPC 发送分支，且明确收到 `codex_ipc_no_client_found`（这次没有投递到客户端），这段 `start_turn` 才会重新计算一次路由。普通的 IPC 超时无法证明消息没有送达，直接重发可能把同一任务执行两遍。

### 3.2 组装请求和启动执行是两个时刻

```python
result = await self.client.start_turn(
    CodexStartTurnRequest(
        thread_id=external_session_id,
        content=content,
        client_message_id=client_message_id,
        model=selected_model.model,
        effort=selected_model.effort,
        approval_policy=native_permission.approval_policy,
        approvals_reviewer=native_permission.approvals_reviewer,
        sandbox=native_permission.sandbox,
        attachments=codex_attachments,
    )
)
```

按 Python 的求值顺序，先求里面的 `CodexStartTurnRequest(...)`，创建请求对象。这时还没因这行构造动作而启动回合。外面的 `self.client.start_turn(...)` 才调用设备上的 Codex 客户端。`content=content` 的左边是对象字段名，右边是当前函数已有的字符串。可以按照下面四组核对本次请求。

| 字段组 | 本例中怎样理解 |
| --- | --- |
| `thread_id`、`client_message_id` | 在 `thread_42` 里接着聊，把这次输入与 `msg_readme_01` 关联。新的 `turn_id` 要等原生端返回后才可能得到 |
| `content`、`attachments` | 用户要求读工作区已有 README 时，正文足够。若用户上传截图，适配器先下载附件到设备，再传可访问的文件路径和类型 |
| `model`、`effort` | 在有效选择和模型目录中解析模型与推理力度。只选模型时力度可以为空 |
| `sandbox`、`approval_policy`、`approvals_reviewer` | 依次回答“工具在哪个边界内运行”“采用什么审批策略”“由谁审阅”。权限目录里 `request_approval` 的一组值是 `workspace-write`、`on-request`、`user` |

在这个调用之前，适配器登记了待确认的用户输入，并把会话置为 `waiting`。底层客户端可以先加载或恢复 `thread_42`，再向 app-server 发 `turn/start`。明确遇到 `thread_not_found` 时会强制恢复后再试一次。缺少底层接口时，可表达的请求也有高层 SDK 分支。显式审批设置或附件需要底层支持时会报错。若原生启动返回 `turn_7`，普通路径会关联消息和活动回合并更新为 `running`。这份返回值能说明启动情况，尚未提供 README 的内容。[准备输入与启动](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/actions.py#L66) · [SDK 启动路径](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L597) · [权限选项](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/domain/catalogs.py#L41) · [附件落盘](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/attachments.py#L14)

<a id="stream"></a>

## 4. 文件究竟是谁读的？为什么返回启动结果后还能继续输出？

在普通 SDK 路径中，**Codex 在其执行环境内调用工具**。例如它可能借命令执行工具读取 README。权限允许且文件存在时，工具得到标准输出或文件内容，Codex 可以据此继续组织答案。文件不存在、工具被拒绝或命令出错，也属于执行结果，单次工具失败后整轮仍可能继续。**看到 Connector 收到一条 `commandExecution` 事件，只能证明它观察到了工具活动。** 把事件转换成界面记录的 Python 代码不会因为收到这条事件就再读一遍文件。仓库的真实回放中，读 README、写入并读回报告分别留下了可辨认的工具记录。[真实设备任务和回放](../backend/recovery-demo.md) · [命令工具的 Timeline 类型](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/timeline/items.py#L183)

### 3.3 一轮请求已经启动，Connector 怎么持续收到回复？

假设你在对话 `thread_42` 中发送“帮我读一下 README”，Codex 为这轮执行分配了 `turn_7`。下面两段代码在不同的方法里：第一段在 `_start_stream_task` 里安排读取工作，第二段在它安排的 `_stream_turn` 里面。顺着第一段里出现的函数名，就能找到第二段由谁执行。

```python
task = asyncio.create_task(
    self._stream_turn(thread_id, turn_id, turn, stream_state=stream_state)
)
self._stream_tasks[turn_id] = task
```

**从括号里面向外读。** `self._stream_turn(...)` 调用一个 `async def` 方法，得到协程对象，描述接下来要做的读取工作。`asyncio.create_task(...)` 把它交给 Python 的事件循环调度，并返回一个可以跟踪这份工作的 `Task` 对象。调用方拿到 `task` 后可以继续返回本轮的启动结果。读取任务在同一个事件循环里运行，等下一条通知时，其他就绪的任务也能继续运行。

| 变量 | 在这个例子里代表什么 |
| --- | --- |
| `thread_id` | `"thread_42"`，整段 Codex 对话的编号，多轮可共用 |
| `turn_id` | `"turn_7"`，这一轮的编号，源码在取不到回合 ID 时用 `thread_id` 兜底 |
| `turn` | SDK 提供的本轮操作对象，后面要调用它的 `stream()` 读取通知 |
| `stream_state` | 本次读流的状态对象，保存两个 ID，也可记录负责交付终态事件的任务 |
| `task` | Connector 内部正在读这轮事件的 Python 任务 |

`stream_state=stream_state` 是按名称传参，左边是方法的参数名，右边是当前已有的变量。`self._stream_tasks[turn_id] = task` 相当于在字典中记下“`turn_7` → 读它的任务”。如果后来要为同一个键重新安排读取，源码会找到旧任务并请求取消。任务退出时也会检查字典里登记的是否还是自己，以免旧任务删掉新任务的记录。[任务的创建与登记](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L1196)

读取任务会反复从 Codex 取下一条事件。

```python
async for notification in turn.stream():
    message = CodexSdkEvent.from_value(
        notification,
        thread_id=thread_id,
        turn_id=turn_id,
    )
```

**用两次循环理解“流”。** 进入循环时调用一次 `turn.stream()`，得到能陆续产生通知的异步事件流。假设助手回复分两次到达，第一次的文字片段是“启动方式”，第二次是“如下”。第一条到达，`notification` 指向第一条，循环体处理它。处理完再等下一条，第二条到达时，同一个变量改为指向第二条。等候期间循环体不会反复空转，也不必把整段回复攒齐再开始处理。

`CodexSdkEvent.from_value(...)` 把当次的原始通知整理成统一的事件对象 `message`。下面用源码支持的字典格式举例。传入的两个 ID 给这条缺少 ID 的通知补上了上下文。

```python
notification = {"method": "item/agentMessage/delta", "params": {"delta": "启动方式"}}
message = CodexSdkEvent.from_value(notification, thread_id="thread_42", turn_id="turn_7")
# message.event_type == "item/agentMessage/delta"
# message.thread_id == "thread_42"
# message.turn_id == "turn_7"
# message.content == "启动方式"
```

变量名叫 `message`，里面也可能装工具活动或回合结束事件。转换只生成 Connector 能处理的对象。后续代码才根据 `message.event_type` 分流：普通事件执行 `await self._emit(message)` 交给已登记的处理器；完成、失败、中断、取消等终态事件单独交付。如果流结束且没有看到终态，同时读取任务也没有被取消，源码会安排补发错误码为 `codex_stream_ended_without_terminal_event` 的失败事件。[事件转换](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/events.py#L89) · [流读取与结束处理](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L1222)

**面试自测。** 如果把第一段换成 `await self._stream_turn(...)`，谁需要多等？当前启动调用要等读流方法退出才能继续返回。为什么第二段的 `await self._emit(message)` 却有意义？在这条流里，它让普通事件依次交给处理器，当前事件处理完才取下一条。手机收到 `sent` 时读流任务跑到哪儿了？仅凭这个回执无法判断，它只确认发送，实际进度要看事件。

<a id="timeline"></a>

## 5. 跟着两个片段，把设备端的“流式输出”手算一遍

### 5.1 先找到会话，再解释事件

`CodexNotificationProjector` 负责把原生事件翻译成平台可理解的消息、工具记录、状态和交互。它先尝试从事件读平台会话身份，缺少时会按原生 thread 查缓存，必要时用实例命名空间和 thread 派生稳定的平台标识。凑不齐必需身份便提前返回。找到会话后，它会取得只保护该会话的锁。

```python
lock = self.turn_lifecycle.session_lock(session_id)
async with lock:
    await self._project_event(session_id, thread_id, event)
```

`session_lock(session_id)` 取本会话对应的锁。`async with` 取得锁后才进入缩进块，离开时释放。为什么同一会话要串行？普通 SDK 流和原生命令事件可能同时更新这段会话的状态。一条事件还在合并，另一条就改写同一份数据，页面可能得到相互矛盾的状态。这个锁保护设备内的事件处理，与第一课 MySQL 用来抢派发资格的锁作用不同。[事件归属和会话锁](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/notifications/projector.py#L61)

把三行分开看。第一行只是取到锁对象。假设平台会话是 `sess_readme`，正在处理该会话的两个协程会从同一个生命周期管理器取到同一把锁。第二行才申请进入受保护的代码。如果已有协程持锁，后来者在这里等待，事件循环可以去处理其他会话。第三行处理本次事件，`_project_event` 里面即使遇到 `await` 暂停，锁也一直由当前协程持有，直到退出缩进块。发生异常而退出时也会释放。

上一节的 `async for` 已经让同一条流逐条处理，为什么还需要锁？同一会话还可能接收来自原生命令的事件。假设第一条事件已经算出一版回复，正在等待发布；此时第二条事件也来更新会话。共享这把锁，后者就要等前一次处理退出，再开始自己的处理。锁覆盖整次事件处理，包括期间的异步等待。它按进入顺序串行，无法替上游重排乱序到达的片段。[会话锁的实现](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/notifications/turn_lifecycle.py#L33)

### 5.2 工具输出与助手回答分别累积

真实测试注入两条 `item/agentMessage/delta`。`delta` 表示“这一次新到的片段”。两条事件都属于同一个原生条目 `item_agent`。累积器用下面的表达式计算这次应上报的文本。

```python
if projection_is_text_delta(projection, event, "agentMessage"):
    previous_text = previous.text if previous and previous.text else ""
    merged = projection.with_status(
        projection.status or "inProgress"
    ).with_text(f"{previous_text}{self.event_delta(event)}")
```

- `projection` 是从当前原生事件提取出的条目信息，`previous` 是该条目已保存的内容。`X if 条件 else Y` 是 Python 条件表达式，第一次没有旧值时得到空字符串。
- `projection.status or "inProgress"` 在本次没有可用状态时使用“进行中”。`f"{previous_text}{...}"` 把原文本和新片段拼起来。`merged` 接住带有合并后文本的表示。
- 同一个累积器还对 `item/commandExecution/outputDelta` 单独拼接命令输出。这样命令打印的内容留在工具条目里，助手生成的说明留在消息条目里。对文件变更还有独立处理 patch 的分支。[设备端增量合并代码](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/timeline/accumulator.py#L164)

分支条件里的 `"agentMessage"` 指助手消息。对于 `item/agentMessage/delta`，方法名本身已经说明这是文字增量；对于 SDK 的另一种事件表示，判断函数还会检查条目类型、进行中状态，以及能否提取到新增文字。只有认出这是片段，才适合接到旧文字后面。若把包含完整正文的事件也当成增量，例如在 `hel` 后追加完整的 `hello`，就会错误地得到 `helhello`。

把分支内部展开，可以按四个动作读：

```python
previous_text = ""
if previous and previous.text:
    previous_text = previous.text

delta = self.event_delta(event)
status = projection.status or "inProgress"
with_status = projection.with_status(status)
merged = with_status.with_text(previous_text + delta)
```

`and` 从左往右判断。第一次没有旧条目，`previous` 为 `None`，Python 就跳过右侧的 `previous.text`；第一次收到的文字可以直接接在空字符串后面。`or` 在这里选择状态值，若当前事件带有非空状态，就沿用它。`with_status` 和 `with_text` 都返回改好字段的新对象，其余字段沿用；第二个方法用的是第一个方法的返回值。最后，累积器把 `merged` 保存在该条目对应的缓存位置，下一条属于它的事件才有旧文本可读。一段对话可以有许多条回复，查旧文本时按**条目身份**定位。[条目缓存与合并](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/timeline/accumulator.py#L153) · [更新字段的方法](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/timeline/projection.py#L134)

| 收到什么 | 合并前 | 合并后 | 上报给平台 |
| --- | --- | --- | --- |
| `item_agent` 的第一个片段 `hel` | 空字符串 | `hel` | 助手消息的当前内容 |
| 同一条目的第二个片段 `lo` | `hel` | `hello` | 同一位置的完整当前文本 |
| 另一工具条目的 `outputDelta` | 该工具已有的输出 | 追加到工具输出 | 类型为 `tool` 的条目 |

测试实际检查第二次内容是 `hello`、第一和第二次的顺序相同，并检查条目角色是 `assistant`。另一个测试用一个工具片段就能得到 `type == "tool"` 和会话 `running`。这些断言分别检验文本合并、条目归类与会话状态。[两段文本的测试](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/tests/test_codex_runtime.py#L4423) · [工具输出的测试](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/tests/test_codex_runtime.py#L4396)

### 5.3 从设备内存到手机，中间还要经过谁？

负责发布活动的处理器调用 `await self.host.timeline_item_upsert(item)`。这里一次 `upsert` 表示按稳定身份新增或更新。Host 会带上必要的会话和实例身份，用 `timeline.itemUpsert` 上报给 Go。Go 核对归属并写入 MySQL，再唤醒手机的会话订阅。设备在合并**本次增量的内容**，Go 在维护**跨连接可读的历史与修订**。两层工作解决的问题不同。[设备 Host 上报](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/runtime_host.py#L321) · [Go 摄取入口](../../internal/server/timeline.go#L82)

假设会话正是 `waiting_approval`，恰好又收到一个较迟的工具片段。页面需要这段工具输出，但不能只凭它把“等待批准”改回“正在执行”。源码在缓存状态是 `waiting_approval`、`blocked` 或 `error` 时仍上报条目，然后提前返回，跳过后面的 `running` 更新。**一个条目的内容发生变化，不等于整个会话已经转换状态。** [发布内容和更新状态的分支](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/notifications/timeline_activity.py#L33)

<a id="approval"></a>

## 6. 电脑问一次，手机点一下，怎样答回原来的请求？

**工具条目**告诉用户发生了什么，**会话状态**告诉用户当前在等什么，**notice** 是一个可展示、可应答的通知对象。审批 notice 还会携带按钮和回答目标。只发一句“等待审批”的文本，设备以后就无法凭这句话找到正在等待的调用。

### 6.1 电脑发出的请求，怎样成为一个按钮？

冻结版本的真实测试向 Runtime 注入了下面这种事件。为了能逐字段对照测试，本节沿用测试自身的 `sess_1`、`thread_1` 和数字 `42`。示例中的 `ls -la` 是测试数据，表示“假设 Codex 已经对该命令提出审批”。在自己的环境中同一个命令是否触发审批取决于配置。

```json
{
  "jsonrpc": "2.0",
  "id": 42,
  "method": "item/commandExecution/requestApproval",
  "params": {
    "platformSessionId": "sess_1",
    "threadId": "thread_1",
    "turnId": "turn_1",
    "itemId": "item_cmd",
    "approvalId": "appr_cmd",
    "command": "ls -la"
  }
}
```

把这份 JSON 当成 Codex 交给 Connector 的一个问题：“我准备在这段对话里执行 `ls -la`，用户允许吗？请把决定答到第 42 号请求。”在常见的 Unix shell 中，`ls` 列出目录内容，`-l` 使用详细格式，`-a` 包括以点开头的隐藏项。这里的 `command` 只是待审批的命令文本。

| 字段 | 代入本例来读 |
| --- | --- |
| `jsonrpc`、`id`、`method` | 用 JSON-RPC 2.0 表达编号为 `42` 的“请求批准执行命令”。这个编号用于把决定答回本机 Codex |
| `platformSessionId`、`threadId` | 平台会话 `sess_1` 对应 Codex 对话 `thread_1` |
| `turnId`、`itemId` | 这次请求发生在 `turn_1` 这一轮，关联到工具条目 `item_cmd` |
| `approvalId`、`command` | 审批事项叫 `appr_cmd`，请用户决定是否放行 `ls -la` |

在下面两个 `await` 之前，处理器已经调用 `approval_notice_from_request(...)` 构造了 `notice`，并用 `self.notices.upsert(notice)` 把它登记在设备端。通知 ID 由 `f"notice_approval_{approval_id}"` 生成，得到 `notice_approval_appr_cmd`。通知里还保留 `approvalSource.requestId = 42`。这样手机可以按通知 ID 选中审批卡，设备可以按原请求编号把答案交回 Codex。

```python
await self.host.notice_upsert(notice)
await self.session_states.update(
    session_id=session_id,
    external_session_id=thread_id,
    status="waiting_approval",
    metadata={
        "source": method,
        "notice_id": notice.notice_id,
        **({"turn_id": turn_id} if turn_id else {}),
    },
)
```

第一句发布“请用户处理哪一件事”。第二句发布“当前会话处于什么状态”。`**({...} if turn_id else {})` 在有回合 ID 时把它并入字典。代码执行到这里，工具操作还在等待决定。这个例子允许界面提供 `approve`、`approve_for_session` 和 `reject` 三种动作。真实界面应读当前 notice 的 `actions`。[构造并发布审批](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/notifications/notices.py#L127) · [按钮和上下文](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/domain/approvals.py#L31)

把第二个调用代入实际值，`session_id=session_id` 左侧是参数名，右侧变量的值为 `"sess_1"`；`external_session_id=thread_id` 则把 `"thread_1"` 传给用于标识原生对话的参数。`status="waiting_approval"` 供平台说明这段会话为何等待。`metadata` 记录哪种请求引起状态变化，以及关联到哪张审批卡。

`**` 在字典里表示展开键值对。可选的回合字段相当于下面的写法：

```python
metadata = {"source": method, "notice_id": notice.notice_id}
if turn_id:
    metadata["turn_id"] = turn_id
```

本例额外传入 `"turn_id": "turn_1"`；若本次没有回合 ID，传入的字典只含前两项。两个 `await` 依次执行：第一次等待 Host 发布通知的调用返回，随后才进入状态更新。如果发布直接抛出异常，当前流程不会走到第二句。两句正常完成时，仍需等待用户选择；用户稍后点按钮才会触发应答流程。

| 审批中的身份 | 示例值 | 为什么需要它 |
| --- | --- | --- |
| `itemId` | `item_cmd` | 界面能把“请求许可”关联到哪条工具活动 |
| `noticeId` | `notice_approval_appr_cmd` | 手机、Go 和设备用它定位要显示、处理的这张审批 |
| `actionId` | `approve_for_session` | 告诉设备用户具体选了哪个动作 |
| `approvalSource.requestId` | `42` | 让设备把答案交给原来正在等待的请求 |
| `revision` | 当前 notice 的版本 | Go 区分“同一版本被点了两次”和“后来出现的新版本” |

### 6.2 两台手机同时点“批准”，Go 怎么办？

手机提交 `POST /api/v2/sessions/{session}/runtime/notices/{notice}/respond`，正文例如 `{"actionId":"approve_for_session"}`。Go 先按用户加载会话和有效能力，然后重新向当前设备查询 notices。旧页面上的按钮可能已经过期、已关闭，或者提供的动作已经改变。Go 会检查 `open` 状态、过期时间、该 notice 提供的动作，以及需要输入时是否附上了输入。

收到的真实 notice 还带有设备提供的审批目标。Go 从它的上下文构造回传参数，像 `requestId`、`approvalSource` 这类路由信息受该上下文约束。手机选择“批准哪一个动作”与设备决定“这份答复该交给哪个请求”是两项职责。Go 随后构造一条待登记的答复记录。

```go
receipt := interactionReceipt{row.ID, id, revision, "pending", clock()}
```

把值代入，就是“`sess_1` 里这张 notice 的这一版，有一次正在处理的答复”。登记事务会复查会话是否已接管、是否仍可用。数据库唯一约束按会话、notice 和修订限制重复尝试。两个页面同时点同一版本时，后到者可能得到 `409`。如果新查询时 notice 已关闭，也可能得到“已不再开放”的业务结果。只有取得这次答复资格的请求才会走到发送 RPC 的代码。

```go
params := sessionParams(row)
params["noticeId"], params["actionId"], params["inputData"] = id, input.ActionID, merged
result, rpcErr := s.sessionRPC(ctx, row, peer, "interaction.respond", params)
```

第一行拿到设备执行所需的会话绑定，第二行加入通知、选择和合并后的上下文，第三行才发生 RPC。若执行端或网络结果不明确，Go 会保留尝试记录，使同一版本的审批不能被随手再次派发。对于明确的参数或动作错误还有单独处理。[Go 的审批入口、事务与结果处理](../../internal/server/interactions.go#L38) · [数据库唯一约束](../../internal/server/schema/002_sessions.sql#L136) · [双端应答测试](../../internal/server/session_integration_test.go#L434)

### 6.3 手机上的“同意”怎样送回原生执行端？

在 SDK 路径中，Python 从当前 notice 的上下文和回传数据取出对应的请求 ID。适配器把平台动作翻译成 Codex 对该类请求规定的响应。例如命令审批里 `approve_for_session` 对应 `{"decision":"acceptForSession"}`，单次 `approve` 对应 `accept`。权限申请有自己的 `scope` 和 `permissions` 格式，因此必须保留原请求的方法名。[动作到原生答案的转换](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/domain/approvals.py#L127)

SDK 客户端按编号找到当初等待审批的对象。

```python
request_key = str(request_id)
pending_request = self._pending_approval_responses.pop(request_key, None)
if pending_request is not None:
    if not pending_request.response.done():
        pending_request.response.set_result(response_payload)
```

把测试中的 42 代入这个查找过程。

1. `str(request_id)` 将 `42` 变成字符串键 `"42"`，用于查找对应的待答对象。真实 SDK 适配层也可能用派生的请求键，逻辑依赖的是两端保存了同一个关联值。
2. `pop(key, None)` 取走对应的待答对象。没有时得到 `None`。取走意味着同一个等待对象不会反复被当成新的应答目标。
3. `response` 是可以稍后被填入结果的对象，Python 称它为 `Future`。设备先登记这个对象、发布 notice，再 `await response`。等待期间事件循环可以继续处理其他工作。
4. `set_result(response_payload)` 给恰好在等这笔审批的那一方交付答案。`done()` 避免给已经完成的对象重复赋结果。若这张表没有对应项，完整实现还会尝试客户端提供的 `respond` 接口。应答失败会走错误处理，用“已经批准”代替错误会误导用户。[设备端保存待答对象](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L1026) · [寻找并唤醒它](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/client.py#L968)

接下来 notice 可由 `open` 经 `responding` 变成 `resolved`。这表示审批本身有了结果。**能否把会话改回 `running`，取决于是否还有阻塞审批，以及本轮是否仍然活跃。** 若还有另一张阻塞审批，仍是 `waiting_approval`。没有其他阻塞审批且存在活动回合，回到 `running`。回合已结束则可回到 `idle`。命令本身执行成功与否，要看后续工具结果。用户选择“拒绝”则把拒绝决定交回执行端，整轮如何继续也由后续事件说明。[应答成功与失败的状态更新](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/interactions.py#L41)

**停下来预测。** 设备同时为 A、B 两个操作在等人，手机只批准 B。什么证据能说明 A 不会被误放行？答复带着 B 对应的 `noticeId` 和原请求 ID，设备按键完成 B 的等待对象。什么证据能说明本轮仍在等待？设备还会检查未关闭的阻塞 notices。这里需要同时理解“交给谁”和“接下来显示什么”。

### 6.4 “批准一个动作”和“回答一个问题”怎么区分？

两者都可以走 notice 和 `interaction.respond`。例如 Codex 问“你指的是根目录 README，还是 docs 里的 README”，设备会构造带问题和表单的输入请求。输入请求可以是阻塞或非阻塞，阻塞时会话可进入 `waiting`。命令审批则是有明确动作选项的 `waiting_approval`。按钮或表单来自请求内容。把用户输入当普通聊天消息重发，会丢掉它与原请求之间的关联。[设备端生成问题表单](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/notifications/notices.py#L176)

<a id="end"></a>

## 7. 回合如何结束？中断、追问和断线分别改变什么？

### 7.1 两种“结束”落在不同范围

| 观察到的事 | 可以确认 | 还要继续观察 |
| --- | --- | --- |
| 启动调用返回，`delivery: sent` | 这次发送已被执行端接收确认 | 是否读到文件、是否需要审批、最后怎样结束 |
| `item/completed` 对应一次命令 | 这一个工具条目走到了结束阶段，还可以检查状态、输出和可用的退出码 | 助手可能还要基于结果写摘要，整轮仍在运行 |
| 审批 notice `resolved` | 对这一张审批已经处理 | 工具执行结果、其他阻塞审批、整轮结果 |
| 已识别的原生回合终态 | 可按 `completed`、`failed`、`interrupted`、`cancelled` 上报本轮结局 | 手机是否已同步到最新条目属于展示层 |

原生事件可以叫 `turn/completed`，里面的 `turn.status` 却是 `failed` 或 `interrupted`。适配器会把这类事件规范成对应失败或中断类型，再决定结束处理方式。普通完成路径会清除当前活动回合映射、释放该回合用于累积输出的状态、关闭阻塞 notice，上报 `session.turnEnded` 并更新会话 `idle`。失败路径会发布错误信息并更新 `error`。对于已通过历史核对或被更新回合取代的旧事件，有提前返回的分支，避免用老消息抹掉新状态。[原生事件归一化](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/sdk/events.py#L245) · [终态处理](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/notifications/turn_lifecycle.py#L127) · [Go 接收回合结束](../../internal/server/session_ingest.go#L252)

### 7.2 手机点“停止”，为什么需要 `turn_id`？

SDK 回合控制器先用平台会话 ID 找当前活动回合，再把两个 ID 交给客户端。

```python
await self.client.interrupt_turn(
    CodexInterruptTurnRequest(
        thread_id=external_session_id,
        turn_id=turn_id,
    )
)
```

`thread_id` 指向整段对话，`turn_id` 指向此刻要停止的那一轮。若当前映射里找不到活动回合，代码会直接返回 `interrupted: False`、`alreadyStopped: True`。已经停止也能是一个被正常处理的请求。真正的中断调用成功后，这条路径清理活动回合和阻塞 notice，更新状态。排查最终历史时仍要核对结束通知和 Timeline。关闭手机页面只会断开页面连接，不会自动产生这条中断指令。[中断和已停止分支](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/actions.py#L346)

用户想补一句“只总结 Windows 的启动步骤”时，还要区分三种意图。点**发送新消息**要求发起新回合，忙时是否排队由 Go 的队列策略决定。点**补充当前回合**对应 `session.steer`，设备必须找到活动 `turn_id` 并且能力允许。没有活动回合，这条 Codex 路径会返回 `codex_no_active_turn`。点**回复审批或表单**对应 `interaction.respond`，目标是已经打开的 notice。相同的一句用户输入，放到错误入口会改变它的业务含义。[对运行中回合补充指令](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/actions.py#L257) · [Go 的设备动作入口](../../internal/server/queue.go#L482)

### 7.3 哪些状态在设备上，哪些掉线后还能查？

| 想知道什么 | 首先到哪里找 | 具体例子 |
| --- | --- | --- |
| 工作目录里到底有什么 | 工作电脑上的项目目录和原生执行环境 | 文件是否存在、工具得到什么字节 |
| 这段原生会话是谁、现在谁在写 | 原生 thread 及适配器的会话绑定、桌面写入路由 | 继续 `thread_42`，桌面持有时转给桌面 |
| 这轮此刻在等什么 | 设备运行时的活动回合、状态、打开的 notices 和待答对象 | 等待特定审批。重连后应查询当前设备状态，旧页面按钮可能已经失效 |
| 手机漏看过哪些已提交内容 | Go 的 MySQL 会话历史与事件游标 | 以最后应用的 `cursor` 补 Timeline，必要时重读快照 |
| Connector 重启后可利用哪些原始资料 | 设备侧原生会话历史以及 Connector 持久化的配置、绑定或同步位置，视 Runtime 而定 | 已经丢失的内存 Future 需要重新核对当前原生请求，旧游标本身无法恢复运行中的进程 |

“手机断线”“Connector 进程退出”“原生 Agent 停止”是三个不同故障。分析时先指出断开的是哪一段，再查那一段保存了哪些证据。[设备侧数据位置](../backend/d01-d09.md) · [Go 的会话恢复](../../internal/server/streams.go#L329)

<a id="pi"></a>

## 8. 换成 Pi，前面哪些知识还能用？

Go 和手机仍围绕会话、Runtime、能力、操作和通知工作。Pi 的 Provider 复用了通用 ACP Provider。

```python
class PiProvider(AcpAgentProvider):
    def __init__(self):
        super().__init__(PI)
```

`class A(B)` 表示 A 继承 B。`super().__init__(PI)` 把 Pi 的定义交给通用 ACP Provider 的初始化逻辑。ACP 是 Agent Client Protocol，提供与 Agent 进程交换会话请求、提示和结果的协议。在冻结上游的 ACP 路径里，共用 Runtime 的 `start_turn` 会检查平台绑定中的原生会话、按能力处理附件，再提交提示。底层客户端有 `session/prompt` 路径。和 Codex 的 `thread`、`turn/start` 相比，**上层仍能表达“在原会话发送一条消息”，下层选择各自能够实际执行的协议**。能力集、权限交互和设备准备情况都要按具体 Runtime 判断。[Pi Provider](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/acp/profiles/pi/provider.py#L9) · [ACP 的发送入口](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/acp/runtime.py#L560) · [ACP 提示调用](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/acp/infrastructure/acp/client.py#L312)

冻结上游有 Pi 实现可供读源码。本项目部署文档把 Pi 专项接入与验收列为暂停。本课的实例、测试与实际设备回放使用 Codex。[项目部署范围](../backend/d01-d09.md)

<a id="exercises"></a>

## 9. 三个可以自己推演的练习

### 练习 A · 两段文本

给同一条原生助手消息先送 `hel`、再送 `lo`。先写下两次平台内容、条目类型和位置应怎样变化，再对照第 5 节的测试。答案是两次上报，文本先 `hel` 后 `hello`，类型为 `message`、角色为 `assistant`，顺序不变。若界面显示两行，一行 `hel` 一行 `lo`，先查增量合并和条目身份。若设备已经上报 `hello`，再查 Go 和页面的合并。[文本测试断言](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/tests/test_codex_runtime.py#L4423)

### 练习 B · 手机点“本会话批准”

设备收到编号 `42` 的命令审批。手机在 `notice_approval_appr_cmd` 上选 `approve_for_session`。分别预测三个观察结果。Codex 客户端会收到什么？notice 会怎样变化？如果同时还有一张没处理的审批，会话状态是什么？

上游一个受控测试用假的设备 Host 收集上报，用假的 Codex 客户端记录交给原生端的响应。以下断言同时观察两端。

```python
assert client.responses == [(42, {"decision": "acceptForSession"})]
assert [notice.status for notice in host.notice_upserts] == [
    "open",
    "responding",
    "resolved",
]
```

第一行同时核对**目标**和**内容**，确认答到请求 42 且动作是本会话批准。第二行是列表推导式，逐个取出已发布 notice 的状态，检查先后顺序。在这个只有一张阻塞卡且回合活跃的测试里，最终是 `running`。另一个测试加入第二张阻塞卡，批准其中一张后仍是 `waiting_approval`。[验证原生答案和状态序列](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/tests/test_codex_runtime.py#L6244) · [多张审批的反例](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/tests/test_codex_runtime.py#L6419)

### 练习 C · 还在跑，还是只剩最后一条记录？

假设页面只有一条 `tool / done`，然后断网。你能确认工具条目已经走到结束阶段，不能仅凭这一个状态断言整个回合成功。恢复网络后，先用原游标补最新内容，再查当前 Runtime 状态。若要中断当前轮，还要确认它仍有活动回合。这里同时使用了设备实时状态与 Go 的持久化历史。要看一次真正写文件的结果，回放中有已落盘并被读回的报告，可把这份物理证据和页面工具记录对照起来。[真实回放及文件结果](../backend/recovery-demo.md)

**如何复核本课的结果。** 本次在冻结上游 Connector 的已有 Python 环境，运行了 6 项受控测试，结果均通过。覆盖了文本增量、工具增量、生成审批、批准后解除阻塞、多审批保留等待、主动中断。它们用测试替身检验适配逻辑，本次没有发起真实模型调用。已配置冻结上游 `connector` 测试环境的读者，可在该目录运行下面这一条命令复核同一组用例。

```sh
python -m pytest -q tests/test_codex_runtime.py -k "test_codex_runtime_agent_message_delta_upserts_timeline_item or test_codex_runtime_tool_delta_keeps_session_running or test_codex_runtime_approval_request_upserts_session_notice or test_codex_runtime_approval_response_resolves_notice or test_codex_runtime_resolved_approval_keeps_waiting_approval_with_other_open_notice or test_codex_runtime_interrupts_active_turn_and_sets_idle"
```

<a id="interview"></a>

## 10. 面试重点与参考回答

### 1. 用一分钟讲一遍“手机让 Codex 读 README”

Go 把已授权的发送转给相应设备。Connector 按实例找到 Runtime，用原生 thread ID 定位旧对话，选择桌面或 SDK 执行路径。SDK 路径把模型、权限和附件整理成启动参数，在原 thread 开始新一轮。Codex 在工作电脑的执行环境里调用工具读文件。Connector 把工具活动、文本片段和终态转换成平台通知，Go 保存历史并推送给页面。需要审批时，中间还有一次回到原生请求的应答。

### 2. Provider、Runtime、Supervisor、Host、Client 各是什么？

假设同一台电脑上有两个 Codex 配置。Provider 知道怎样依配置创建 Codex Runtime。Supervisor 按实例 ID 管它们的生命周期。某个 Runtime 处理发给它的会话动作。Runtime 向 Codex 下命令用 client，向平台上报用 host。用具体调用 `self.client.start_turn` 和 `self.host.timeline_item_upsert` 可以检验自己有没有把方向说反。

### 3. 为什么有了项目路径还需要原生 thread ID？又为什么中断还要 turn ID？

同一目录中可以有多段独立的原生对话。路径确定文件环境，thread 确定要续哪段上下文，turn 标识对话中的本轮执行。中断或 steer 要指向活动回合，否则容易把旧请求作用在下一轮。

### 4. 模型生成内容、工具执行、Connector 投影分别发生什么？

模型参与决定后续内容或工具意图，Codex 的原生执行端在权限约束下执行工具并取得结果。Connector 接收原生事件，补足身份、合并增量，再翻译成平台条目。向工具条目追加 `outputDelta` 本身没有执行命令。实际退出状态或输出要看对应的原生结果。

### 5. 为什么 `await start_turn` 返回了，用户却还能看到“正在执行”？

`await` 只等待其操作返回。启动时可以先取得回合句柄和 ID，再安排一个后台协程用 `async for` 持续读事件。因此启动回执能先于最终结果。很快的回合也可能先结束。客户端须按实际状态和终态事件判断，不能根据到达顺序猜。

### 6. 若一条助手消息在页面越刷越多，应该从哪里查？

先看设备收到的是增量还是完整快照，再看适配器能否取得同一条目的旧内容和稳定身份。`hel` 加 `lo` 应当得到 `hello`。若 Host 上报已正确，继续检查 Go 的条目修订和前端是否按同一 ID 更新。分层核对能判断错误发生在生成、投影、持久化还是展示阶段。

### 7. 两个手机同时点批准，怎样保证答的是正确请求？

Go 重新查当前 notice、检查动作和修订，用唯一约束限制同一版本的并发应答，再把绑定的审批上下文转给设备。Connector 从中找到原请求 ID 并生成该类请求的原生答案，唤醒对应等待对象。Go 的防重复和设备端的请求配对各解决一个问题。

### 8. 通过审批、工具完成、回合完成能否画同一个勾？

三个勾应该画在三个对象上。notice 中的 `resolved` 属于这次决定，工具结束属于这个条目，`session.turnEnded` 属于整轮。批准以后工具仍可能失败。一次工具失败后，Agent 也可能改用其他方式完成用户任务。

### 9. 举一个说明并发处理必要性的例子

同一会话在等用户批准时，较晚的工具输出仍可能到达。设备需要保存那段内容，同时保留 `waiting_approval`。实现先按会话串行投影，对于等待审批等状态只上报条目并提前返回。另一个例子是旧回合的终态晚到，不应把新回合错误地标为 `idle`。

### 10. 若要接入另一种 Agent，首先验证什么？

先用一个固定工作目录和已有会话，验证该设备能否发现并启动实例、定位原生会话、提交提示、发布工具与文本、处理人工交互、打断并报告终态。每一项都需同时看原生结果和平台观察值。Pi 的 ACP 路径说明，上层通用动作可以复用，原生协议和能力仍要逐项映射。

**合上文档自测。** 给自己一张纸，只写 `msg_readme_01`、`turn_7`、`item_cmd`、`notice_approval_appr_cmd`、`42`。画出从用户发消息到原生工具获得许可的箭头，给每个编号标上“谁在用它”。最后在工具条目结束和整轮结束处各画一个勾。能解释这两个勾为什么可以隔好几秒，就真正理解了设备端在做什么。

<a id="section-answers"></a>

## 逐节面试速答

**按正文顺序复述**

| 原讲义小节 | 面试时可以直接说 |
| --- | --- |
| 1. 一句“读 README”在设备上意味着什么？ | 手机上“读 README”这句话到达工作电脑后，Codex 在自己的执行环境里调用工具读文件，Connector 负责把过程和结果报回平台。 |
| 2. 在你点发送之前，设备怎样有了一个可用的 Runtime？ | 手机发消息前，Supervisor 已经按配置创建、启动并登记 Runtime 实例，后续请求才能找到它。 |
| 2.1 手机上有两个 Codex，电脑怎么知道要启动哪个？ | `codex` 说明执行器的种类，`rti_work` 才选中工作配置对应的实例，Supervisor 通过 Provider 建好这个实例后再启动它。 |
| 2.2 第一次启动时，谁把“收到消息以后找我”登记下来？ | 客户端启动时会保存传入的 `self.handle_notification` 方法，等真实事件到达才调用它，初始化随后会尝试读取模型目录。 |
| 2.3 手机的消息怎样找到正确实例？ | Supervisor 按实例 ID 查找对象，只有它的状态是 `running` 且实际 Runtime 对象存在，才把请求交给它。 |
| 3. 续的是哪段对话？这轮由哪个进程启动？ | 原生 thread ID 决定续哪段对话，设备上的写入路由决定由持有它的桌面进程还是 Connector 的 SDK 路径发起这一轮。 |
| 3.1 平台指令进入原生对话 | Connector 先把平台会话与原生 thread 对上，再检查谁能写入，写入路由被阻止时就直接返回拒绝结果。 |
| 3.2 组装请求和启动执行是两个时刻 | 创建 `CodexStartTurnRequest` 只把正文、模型、权限和附件装好，随后调用 `self.client.start_turn` 才真正请求启动。 |
| 4. 文件究竟是谁读的？为什么返回启动结果后还能继续输出？ | 文件由工作电脑上的原生工具读取，启动调用可以先返回，因为 Connector 另有后台任务持续接收执行进展。 |
| 3.3 一轮请求已经启动，Connector 怎么持续收到回复？ | Connector 用 `asyncio.create_task` 安排读流任务，再用 `async for` 逐条读取该回合的文本、工具和结束事件。 |
| 5. 跟着两个片段，把设备端的“流式输出”手算一遍 | 设备把同一条目收到的片段合成当前内容再上报，所以手机看到的是一条逐渐写长的回答。 |
| 5.1 先找到会话，再解释事件 | Connector 先根据原生 thread 找到平台会话，再用这段会话自己的锁依次处理事件，避免同时改写同一份状态。 |
| 5.2 工具输出与助手回答分别累积 | 助手文字追加到对应消息，命令输出追加到对应工具记录，只有确认是新增片段时才和旧内容拼接。 |
| 5.3 从设备内存到手机，中间还要经过谁？ | Host 把合并后的条目上报给 Go，Go 核对归属、写入 MySQL 后再唤醒手机订阅，所以手机掉线后仍能补读。 |
| 6. 电脑问一次，手机点一下，怎样答回原来的请求？ | 设备把原生审批请求做成手机能操作的通知卡，并保留原请求编号，好让用户的选择能回到那个正在等答复的操作。 |
| 6.1 电脑发出的请求，怎样成为一个按钮？ | Codex 提出命令审批后，Connector 把允许选择的动作和请求编号放进审批卡，发布给平台并把会话标为等待审批。 |
| 6.2 两台手机同时点“批准”，Go 怎么办？ | 两台手机同时批准时，Go 先向设备查卡片是否仍开放、动作是否有效，再用数据库唯一约束让同一版卡片只取得一次答复资格。 |
| 6.3 手机上的“同意”怎样送回原生执行端？ | 用户选择“本会话批准”后，Connector 把动作翻成 Codex 的 `acceptForSession`，再用原请求编号把答案交给对应的等待对象。 |
| 6.4 “批准一个动作”和“回答一个问题”怎么区分？ | 审批卡回答“允不允许做”，输入表单回答“具体要什么”，两种回答都要通过 `interaction.respond` 交回原来的请求。 |
| 7. 回合如何结束？中断、追问和断线分别改变什么？ | 停止针对活动回合，补充指令可以发给正在进行的回合，手机断线只会断开页面订阅。 |
| 7.1 两种“结束”落在不同范围 | 工具条目完成只说明这一步结束，判断整轮成败要看回合终态，连名叫 `turn/completed` 的事件也要检查里面的状态字段。 |
| 7.2 手机点“停止”，为什么需要 `turn_id`？ | 停止时要同时指定 thread 和活动的 `turn_id`，这样才会中断用户点名的那一轮，找不到活动回合时可以返回“已经停止”。 |
| 7.3 哪些状态在设备上，哪些掉线后还能查？ | 已提交的聊天历史可以从 Go 的 MySQL 补读，而当前活动回合、开放审批和仍在等待的请求要向设备核实。 |
| 8. 换成 Pi，前面哪些知识还能用？ | Pi 可以复用平台的会话和通知接口，但它通过 ACP 的 `session/prompt` 提交任务，支持哪些动作要看 Pi 自己声明的能力。 |
| 9. 三个可以自己推演的练习 | 我会分别用条目 ID 检查文本合并、用请求 ID 检查审批配对、用回合终态检查任务结局。 |
| 练习 A · 两段文本 | 同一条助手消息先收到 `hel` 再收到 `lo`，第二次上报应把原位置的文字更新为 `hello`。 |
| 练习 B · 手机点“本会话批准” | 手机批准请求 42 后，Codex 应收到发给 42 的 `acceptForSession`，这张卡可以关闭，另一张阻塞审批仍会让会话保持等待。 |
| 练习 C · 还在跑，还是只剩最后一条记录？ | 断线前只看到一条工具记录结束时，我会先补历史、再查当前回合状态，拿到整轮结束的证据才判断任务结局。 |

**课末面试题**

| 原讲义小节 | 面试时可以直接说 |
| --- | --- |
| 10. 面试重点与参考回答 | Codex 在工作电脑上执行任务，Connector 把进展报给平台，遇到审批时再根据请求编号把手机上的决定送回 Codex。 |
| 1. 用一分钟讲一遍“手机让 Codex 读 README” | 手机发来“读 README”后，Connector 找到原会话并请求 Codex 开一轮，原生工具在电脑读文件，执行记录和回答随后经 Go 传回手机。 |
| 2. Provider、Runtime、Supervisor、Host、Client 各是什么？ | Provider 按配置创建 Runtime，Supervisor 管理实例，Runtime 通过 Client 给原生 Agent 下指令，通过 Host 向平台报告进展。 |
| 3. 为什么有了项目路径还需要原生 thread ID？又为什么中断还要 turn ID？ | 项目路径决定去哪里找文件，thread ID 决定续哪段对话，turn ID 决定本次停止或补充指令要作用在哪一轮。 |
| 4. 模型生成内容、工具执行、Connector 投影分别发生什么？ | 模型提出工具调用，原生执行端按权限运行工具并拿到输出，Connector 再把这些事件整理成手机能显示的条目。 |
| 5. 为什么 `await start_turn` 返回了，用户却还能看到“正在执行”？ | `await start_turn` 等启动调用返回，回合后续进展由后台任务继续读，所以用户这时仍可能看到“正在执行”。 |
| 6. 若一条助手消息在页面越刷越多，应该从哪里查？ | 如果一条回复越刷越多，我会先查设备是否把完整正文当增量追加，再沿 Host、Go 和页面核对同一条目 ID 的修订。 |
| 7. 两个手机同时点批准，怎样保证答的是正确请求？ | Go 用卡片和版本防止重复派发，Connector 用原生请求编号找到对应等待对象，这两步共同保证批准送到正确的请求。 |
| 8. 通过审批、工具完成、回合完成能否画同一个勾？ | 卡片关闭、工具结束和回合结束分别说明用户已作决定、某一步已结束和整轮已有结局，三者可以发生在不同时间。 |
| 9. 举一个说明并发处理必要性的例子 | 会话等待审批时仍可能收到迟到的工具输出，所以设备要按会话依次处理事件，更新工具内容并保留等待审批的状态。 |
| 10. 若要接入另一种 Agent，首先验证什么？ | 接入另一种 Agent 时，我会用同一个任务验证实例能启动、旧会话能续聊、工具和文字能上报，并逐项核实它支持的审批与中断能力。 |
