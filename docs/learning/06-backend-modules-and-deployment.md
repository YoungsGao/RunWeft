# 第六课 · 其余后端模块与部署

你在手机上给工作电脑发了“读 README，总结启动步骤”。Codex 正在处理。你又附上一张安装报错截图，让它**接下来**看看 Windows 上的问题。截图很快能预览，第二条消息却显示“已排队”。随后手机断网了。

**这时有两件事分别在等。** 一件是等 Codex 空闲，好把第二条消息送过去。另一件是等 Go 的后台程序把截图缩小，好让手机下次更快打开。两件事可以同时推进。明白谁在等谁，就能解释这个项目为什么同时用 MySQL、Redis 和可选的 RabbitMQ。

下文用 `sess_readme` 表示这段会话，`conn_work` 表示工作电脑的 Connector，`rti_work` 表示电脑上的一个 Codex 实例，`msg_win` 表示手机第二次发送的消息。它们都是示例 ID。所有以 `/sessions`、`/connectors` 开头的示例 HTTP 地址都省略了公共前缀 `/api/v2`。代码使用仓库中的实现，分开的代码块各自注明来源。

| 学习顺序 | 读完要能解释的事 |
| --- | --- |
| **先读** [部署图](#map)、[连接路由](#redis)、[文件](#files)、[两种队列](#queues) | 画出部署图，指出哪行代码把 RPC 送去另一台 Go，说清原图、消息和缩图各在哪里 |
| **再读** [Shell 与终端](#terminal)、[Plan 与 Goal](#planning)、[模型渠道](#models) | 看着一项操作，判断它影响的是设备终端、会话的计划、原生目标，还是整个 Runtime 的模型配置 |
| **最后读** [部署与恢复](#deploy)、[整链路练习](#exercises)、[面试问答](#interview) | 说明每个判断依据的是哪个 ID、哪一行数据或哪一次确认 |

<a id="map"></a>

## 1. 谁接请求，谁执行，谁记住结果？

```mermaid
flowchart LR
    Phone["手机"] -->|"HTTP / WebSocket"| Edge["入口代理"]
    Edge --> A["Go A"]
    Edge --> B["Go B"]
    Device["工作电脑上的 Connector"] -->|"主动建立设备 WebSocket，例中落在 B"| Edge
    Device --> Runtime["Codex 和项目目录"]
    A <--> R["Redis（连接归属、跨副本通知、短期票据）"]
    B <--> R
    A <--> DB["MySQL（会话、回执、队列、作业记录）"]
    B <--> DB
    A <--> Files["共享附件目录（上传的文件字节）"]
    B <--> Files
    A -. 发布作业 ID .-> MQ["可选 RabbitMQ"]
    MQ -. 投递作业 ID .-> B
```

**图上 A 和 B 是同一套 Go 程序的两个运行实例。** 比如手机这次 HTTP 请求落到 A，工作电脑此前建立的长连接落到 B。手机断网时，断开的是手机那条线。B 和 Connector 之间的设备连接可以继续工作。图中画了一次 A 发布、B 消费的任务。两项工作也可以由同一个 Go 进程承担。仓库的基础 Compose 启动一个 `server`、一个 MySQL 和一个 Redis。Caddy 和 RabbitMQ 分别由额外的配置文件加入。[基础服务配置](../../compose.yaml#L1) · [HTTPS 入口](../../compose.https.yaml#L11) · [异步作业配置](../../compose.mq.yaml#L1)

| 组件 | 用这个例子理解它保存或传递的内容 | 要回答的问题 |
| --- | --- | --- |
| Go 进程的内存 | B 手里真正打开的设备连接，以及某次 RPC 正在等待回复的对象 | 这次调用该写进哪个连接？谁在等回包？ |
| Redis | `conn_work` 目前归哪个 Go、属于哪次连接，以及副本之间的即时通知 | A 怎样找到 B？新设备连接出现后，旧回包还算数吗？ |
| MySQL | 会话和 Timeline、消息回执、排队内容、附件元数据、后台作业状态 | 手机回来时，哪些事实已经提交、还可以查询？ |
| Go 的附件目录 | 截图上传后的原始字节，以服务生成的文件 ID 存取 | 知道文件 ID 后，去哪里取到那张图？ |
| RabbitMQ（可选） | 如“处理这个作业 ID”的消息 | 怎样通知 Go 后台处理缩图或用量汇总？ |
| 工作电脑 | 项目中的 README、原生会话、正在执行的命令与终端 | 实际打开了哪个文件？命令的退出码是多少？ |

这里先分清两个“服务”。**Go Server** 接 HTTP、保存数据、转发请求。**Connector** 跑在工作电脑上，既可以请求 Codex 执行一轮对话，也可以自己读文件、启动 Shell。比如“让 Agent 总结 README”走 Codex 回合，“在文件浏览器打开 README”走 Connector 的文件接口。两种操作可能读到同一份文件，手机看到的结果和后续该查的记录却各有自己的入口。[设备本地操作分流](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/local_rpc.py#L50) · [会话消息派发](../../internal/server/queue.go#L339)

<a id="redis"></a>

## 2. 手机连 A，电脑连 B，A 怎样找到电脑？

### 2.1 B 先登记“这台电脑现在连着我”

这份登记称为 **租约（lease）**。可把它读成“在有效期内，由这个 Go 实例上的这一次连接负责这台设备”。设备连上后，下面的代码由持有连接的 B 执行。

```go
token := r.instance + "|" + redisID()
ok, err := r.client.SetNX(ctx, r.key(id), token, leaseTTL).Result()
if err != nil {
    return "", ErrOffline
}
if !ok {
    return "", ErrDuplicate
}
return token, nil
```

[B 在 Redis 取得设备租约](../../internal/devicechannel/redis.go#L173)

- `r.instance` 是当前 Go 进程的身份。假设它叫 `go_B`，本次生成的随机部分是 `k7`，拼起来的 `token` 就是 `go_B|k7`。即使电脑下次仍然连到 B，随机部分也会变化。
- `r.key(id)` 根据设备 ID 得到 Redis 的键。`SetNX` 尝试在键还不存在时写入值，并设定过期时间。`ok` 表示这次是否真的写进去了，`err` 表示执行 Redis 操作是否出错。Go 里的 `nil` 可以理解为“这里没有值”。所以 `err != nil` 是“出现了错误”，而后面的 `!ok` 是“请求发到了 Redis，但这次没拿到租约”。
- 例中最先写入的 B 拿到 `go_B|k7`。有效期内另一条连接尝试登记同一设备，收到 `ErrDuplicate`。本项目租期是 12 秒，正常每 4 秒尝试续约。续约时 Redis 在同一个脚本里比较旧值、延长过期时间。旧连接延迟执行续约或释放时，也得出示自己那一版 token。[租期和比较脚本](../../internal/devicechannel/redis.go#L16) · [续约失败时关闭旧连接](../../internal/devicechannel/redis.go#L190)

### 2.2 A 怎样把一次读文件请求交给 B？

假设手机点开 README，Go 已经把动作翻译成 `fs.readText`。先看 Go 对设备发 RPC 的入口。**RPC** 在这里就是“把方法名和参数给另一端，等它按编号回一个结果”。

```go
func (s *Server) deviceRPC(ctx context.Context, id, method string, params map[string]any, ttl time.Duration) (map[string]any, error) {
    peer := s.hub.OnlinePeer(id)
    if peer == nil {
        return callPeer(ctx, nil, method, params)
    }
    ctx, cancel := context.WithTimeout(ctx, ttl)
    defer cancel()
    raw, err := peer.Call(ctx, method, params)
    if err != nil {
        return nil, err
    }
    if !s.hub.Current(id, peer) {
        return nil, errRuntimeReplaced
    }
    return decodeObject(raw)
```

[Go 查设备连接、发送并核对返回的连接](../../internal/server/files.go#L218)

1. `OnlinePeer(id)` 用 `conn_work` 查当前连接。若没找到，`callPeer(ctx, nil, ...)` 会返回 `ErrOffline`。在分布式模式中先读租约。持有本地连接的进程可得到真实连接对象。A 发现归属是 B，会得到一个记录了设备 ID、租约和 Redis 的 `Peer` 对象。它代表“我知道怎样联系这条连接”。[本地连接和远端 Peer 的构造](../../internal/devicechannel/hub.go#L220) · [无可用连接的分支](../../internal/server/runtime_live.go#L151)
2. `context.WithTimeout(ctx, ttl)` 给本次调用限定等待时间。`defer cancel()` 表示函数离开时释放这次等待的资源。`peer.Call` 发出方法和参数。`raw` 是对端回来的 JSON 字节。
3. `Current(id, peer)` 再次检查这台设备的当前连接。若等回包时设备已经重连，函数会返回连接已更换的错误。最后 `decodeObject(raw)` 才把字节解析成能读字段的结果。

`peer.Call` 用下面这个条件选择传输方式。

```go
if p.socket == nil && p.redis != nil {
    return p.redis.call(ctx, p.device, p.lease, method, id, params)
}
```

[远端 Peer 走 Redis 转发](../../internal/devicechannel/hub.go#L344)

`p.socket == nil` 表示 A 手上没有真正通往这台电脑的 WebSocket。`p.redis != nil` 表示有跨副本协调器。两项同时成立，就把设备、租约、方法、这次 RPC 的 `id` 和参数交给 `p.redis.call`。A 从 `go_B|k7` 取出 `go_B`，登记一个等待该 ID 的位置，再向 B 的 Redis 频道发布请求。`rpc_…` 只关联这一次问答。稍后手机重查一条发送操作用的仍是业务 ID `msg_win`。[RPC 编号与等待对象](../../internal/devicechannel/hub.go#L338) · [拆出租约所有者并发布请求](../../internal/devicechannel/redis.go#L255)

来看 A 发布的那一行。`r.topic(owner)` 是收件频道，信封里的 `Instance` 是回信地址。

```go
if err := r.publish(ctx, r.topic(owner), redisEnvelope{Type: "call", Device: device, Lease: token, ID: id, Instance: r.instance,
    Method: method, Deadline: limit.UnixMilli(), RequestID: RequestID(ctx), Body: payload}); err != nil {
    return nil, err
}
```

[A 向持有连接的副本发布带编号的请求](../../internal/devicechannel/redis.go#L272)

把 `owner` 代入 `go_B`，把 `r.instance` 代入 `go_A`，就能读成“发到 B，请回复 A”。`Lease` 携带 `go_B|k7`，`ID` 对应这次转发，`Method` 例如 `fs.readText`，`Body` 装着 README 的路径等参数。B 启动时已经订阅自己的频道，按信封的 `Type == "call"` 进入设备调用分支。Redis 的这种“向一个频道发布，由订阅者当下接收”的机制叫发布订阅（Pub/Sub）。[订阅的频道](../../internal/devicechannel/redis.go#L73) · [按消息类别处理](../../internal/devicechannel/redis.go#L98)

B 收到转发后，哪一行才把调用交给设备？

```go
p := h.local(call.Device)
if p == nil || p.lease != call.Lease || !r.current(call.Device, call.Lease) {
    return
}
raw, err := p.Call(ctx, call.Method, call.Body)
if !r.current(call.Device, call.Lease) || ctx.Err() != nil {
    return
}
response := redisEnvelope{Type: "reply", Device: call.Device, Lease: call.Lease, ID: call.ID, Body: raw}
```

[持有连接的 B 实际调用设备](../../internal/devicechannel/redis.go#L299)

`h.local(call.Device)` 只在 B 自己的内存里找连接。下一行依次检查三种情况，包括找不到本地连接、本地租约与请求携带的不同，以及 Redis 上的租约已经改变。任何一个成立都结束这次处理。通过检查才执行 **`p.Call(ctx, call.Method, call.Body)`**。设备回包后 B 再核对租约和截止时间，用原来的转发 ID 发回 A。A 按这个 ID 匹配等待者，还会检查租约。对会话 RPC，外层另会核对回包里给出的会话与 Runtime 标识。[B 发回转发结果](../../internal/devicechannel/redis.go#L307) · [A 接收回包](../../internal/devicechannel/redis.go#L281) · [会话归属检查](../../internal/server/runtime_live.go#L183)

**预测一下。** B 已经把一个会改变设备状态的请求写上 WebSocket，随后工作电脑断线，A 等到超时。A 能确认的是自己没拿到有效结果。电脑可能已经执行过操作。对于“发送这条 Agent 消息”，要用原 `clientMessageId` 和回执、Timeline 证据核对。Redis 上的租约可以回答“现在谁接着设备”。要知道“上一个请求有没有执行完”，还需要该操作的结果。[发送回执与历史证据](../../internal/server/queue.go#L295)

### 2.3 手机在 A 拿票、在 B 连 WebSocket，票还有效吗？

```go
token := randomToken("wst_", 32)
ticket := wsTicket{digest(token), owner, input.ClientID, scope, clock().Add(ticketTTL)}
var err error
if s.redis != nil {
    wire, _ := json.Marshal(ticket)
    err = s.redis.PutTicket(c.Request.Context(), ticket.TokenHash, wire, ticketTTL)
} else {
    err = db.Create(&ticket).Error
}
```

[会话或仪表盘的短期订阅票据](../../internal/server/streams.go#L270)

`token` 是交给手机的随机票号。`ticket` 记录票号摘要、用户、客户端、用途和到期时间。配置 Redis 时，A 把它写进所有副本能访问的 Redis。单实例未配置 Redis 时，这段代码写 MySQL。订阅票有效期为 60 秒。B 兑换 Redis 票时用一个脚本将值**取出并删除**，再检查用途和有效期。已有测试让 A 签仪表盘票、B 成功连接，然后返回 A 重用同一票，得到 HTTP 403。**重新连页面要拿新票，恢复聊天要保留旧游标。** 票说明“准许建立哪条订阅”，游标说明“我已经读到哪里”。[有效期](../../internal/server/streams.go#L19) · [兑换实现](../../internal/server/streams.go#L288) · [跨实例兑换和重复使用的断言](../../internal/server/workflows_integration_test.go#L420)

<a id="files"></a>

## 3. 手机上传截图，与手机打开设备上的 README

| 手机做的事 | 起点 → 终点 | 最重要的标识 |
| --- | --- | --- |
| 上传一张截图给本会话 | 手机 → Go 附件目录，同时在 MySQL 登记 | `sessionId + fileId` |
| 发消息时选用这张截图 | Go 给设备附件引用 → Codex 适配器下载并写入工作电脑 | 同一个 `fileId` |
| 在设备文件浏览器打开 README | 手机 → Go → 指定 Connector → 工作电脑上的文件 | `connectorId + root + path` |

### 3.1 上传后，原图、文件名、摘要各在哪里？

手机用 `POST /sessions/sess_readme/attachments` 上传，表单字段叫 `files`。Go 先加载用户的会话，再逐个读文件。这条接口允许一次 1～5 个，每个上限 25 MiB。下面是单个附件的登记材料。[上传入口和成功响应](../../internal/server/attachments.go#L156) · [文件数量和大小常量](../../internal/server/attachments.go#L29)

```go
func (s *Server) stageAttachment(ctx context.Context, sessionID, name string, source io.Reader) (attachment, error) {
    id := randomToken("file_", 24)
    size, hash, media, err := s.copyBlob(ctx, id, source, maxAttachment, false)
    return attachment{ID: id, SessionID: sessionID, Name: safeName(name), MediaType: media, Size: size, SHA256: hash, CreatedAt: clock()}, err
}
```

[给一个文件分配 ID，计算实际属性](../../internal/server/attachments.go#L131)

`source` 是可以往下读取的上传字节流。`id` 是 Go 新生成的文件编号，例如 `file_pic`。`copyBlob` 一次返回大小、摘要、检测出的媒体类型和错误。`:=` 在 Go 中会声明变量并接住这些返回值。最后一行把属性连同 `sessionID` 和整理后的显示名放进 `attachment`。这个结构体描述文件，文件字节已由 `copyBlob` 写进附件目录。两个会话都上传名叫 `error.png` 的文件，也可以各有自己的 ID。[附件目录根](../../internal/server/attachments.go#L47) · [文件打开与写入](../../internal/server/attachments.go#L83)

`copyBlob` 里最值得读懂的是这一行。为了看清内外层，这里仅调整了换行。

```go
count, err := io.Copy(
    io.MultiWriter(out, hash),
    io.MultiReader(bytes.NewReader(header[:n]), reader),
)
```

1. 从最里面读。Go 之前已经取了最多 512 个字节，用于判断文件类型。`n` 是实际读到的数量，`header[:n]` 是从开头到第 `n` 个字节之前的那一段。若文件只有 30 个字节，这里就取 30 个。
2. `io.MultiReader(开头, 剩下的流)` 把两段接起来。比如原文件是 `ABCDEF`，为了辨认类型已经读走 `AB`，剩下的流从 `C` 开始。接起来才能完整写出 `ABCDEF`。
3. `io.MultiWriter(out, hash)` 把同一批字节同时给文件和 SHA-256 计算器。`io.Copy(目的地, 来源)` 持续复制并返回字节数。数据库里保存的摘要描述的是**完整原始字节**。源码让读取器最多读“上限加一”个字节，因此能用 `count > limit` 区分刚好达到上限和超过上限。[头部、限额和摘要的完整实现](../../internal/server/attachments.go#L95)

最后 Go 调用 `persistAttachments` 将元数据写入 MySQL。请求正常返回前若登记失败，上传处理函数会清理本次暂存的文件。**文件系统写入与数据库事务是两个动作**。第 4 节的“同一事务”专指附件元数据与作业行。[请求失败时的文件清理](../../internal/server/attachments.go#L170) · [提交附件记录](../../internal/server/attachments.go#L203)

### 3.2 消息里带的是文件编号，Codex 怎么拿到图片？

```go
func (s *Server) readAttachment(ctx context.Context, sessionID, id string) (attachment, error) {
    var row attachment
    err := s.db.WithContext(ctx).Where("session_id = ? AND id = ?", sessionID, id).Take(&row).Error
    return row, err
}
```

[Go 按会话和文件 ID 查一条附件记录](../../internal/server/attachments.go#L281)

将两个问号分别代入 `sess_readme`、`file_pic`。`Where` 增加查询条件，`Take(&row)` 把匹配的记录读入 `row`。如果手机误用了另一个会话的文件 ID，这两个条件不能同时匹配。发送时 Go 据此生成 `fileId`、`name`、`size`、`sha256`、`mediaType` 等引用字段，放入本次 RPC 的 `attachments`。设备下载内容的 HTTP 入口还核对 Connector 身份，以及该会话绑定的设备。[引用字段](../../internal/server/attachments.go#L137) · [引用加入发送参数](../../internal/server/queue.go#L466) · [设备下载校验](../../internal/server/attachments.go#L371)

```python
for attachment in attachments:
    try:
        downloaded = await host.attachment_download(session_id, attachment.file_id)
    except Exception:  # noqa: BLE001
        logger.exception(
            "Codex attachment download failed file_id={}", attachment.file_id
        )
        failed.append(attachment)
        continue
    name = downloaded.name or attachment.name or attachment.file_id
    target = attachment_target(session_id, attachment.file_id, name)
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_bytes(downloaded.content)
```

[Codex 适配器下载并写到工作电脑](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/attachments.py#L29)

`for attachment in attachments` 逐个处理附件。`try` 中的 `await host.attachment_download(...)` 等待下载当前这个文件。若下载抛出异常，`except` 记录它，`continue` 转去处理下一项。下载成功才会执行下面的路径和写入操作。`target` 是适配器为这个会话的这个附件选定的本地路径。`target.parent.mkdir(parents=True, exist_ok=True)` 会创建缺少的父目录，目录已有也可以继续。**`target.write_bytes(downloaded.content)` 才把图片真的写到工作电脑**。随后 SDK 输入引用这个本地路径。上传成功、设备下载成功、模型给出对图片的分析，各自有可观察的一步。[组装 Codex 的本地附件输入](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/attachments.py#L42)

### 3.3 打开工作电脑上的 README，谁真正读磁盘？

假设手机调用 `POST /connectors/conn_work/fs/readText?root=/repo`，正文是 `{"path":"README.md","maxBytes":3}`。Go 核对设备属于当前用户，解析路径，把 HTTP 动作 `readText` 映射成设备方法 `fs.readText`。给设备的参数中 `sessionId` 是设备文件浏览作用域 `browse_conn_work`。打开文件浏览器无需新建一个 Codex 对话。[读取请求和路径解析](../../internal/server/files.go#L115) · [方法映射和实际 RPC](../../internal/server/files.go#L235)

```python
if method == "fs.readText":
    return await self.local_ops.read_text(params)
if method == "shell.exec":
    return await self.local_ops.shell_exec(params)
```

[Connector 收到方法名后分流](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/local_rpc.py#L60)

```python
full = path.read_bytes()
clipped = full[:max_bytes]
truncated = len(full) > max_bytes
binary = b"\x00" in clipped
content = "" if binary else clipped.decode("utf-8", errors="replace")
```

[在工作电脑上读取并裁剪内容](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/local/file_ops.py#L99)

第一段由 Connector 接收。`if method == "fs.readText"` 命中后，把参数交给本地文件服务。`return await` 表示等该服务完成，把它的结果原路交回。中间的一层 `LocalOps.read_text` 直接调用 `self.files.read_text(params)`。第二段的 `path` 就是文件服务解析出的本机路径。`path.read_bytes()` 从磁盘读字节，`full[:max_bytes]` 取前面可返回的一段，`truncated` 记录是否截短。源码再检查这段是否含零字节，并为文本解码。这里的 `maxBytes` 限制返回文本长度。这个实现先读取完整文件，还要给完整文件算大小和摘要。[中间那一层转发](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/local/ops.py#L42) · [路径解析和完整返回字段](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/local/file_ops.py#L90)

**自己算一遍。** 设文件内容字节是 `hello` 后接一个 LF 换行，共 6 字节。用 `maxBytes=3`，结果是 `content="hel"`、`truncated=true`、`size=6`。若落盘的是 Windows 常用的 CRLF 两个换行字节，正文预览同样是 `hel`，总大小却是 7，SHA-256 也不同。本课用两份明确写入这些字节的文件实测了两种结果。

### 3.4 文件预览票为什么只能兑换一次？

设备文件的预览票存放在 **MySQL 的 `file_grants`**。Go 在拥有者申请时绑定设备、根目录和已解析路径，发出一张 2 分钟内可兑换的 `previewToken`。与第 2 节的页面订阅票分别看这两个具体入口，就能找到各自的存放处。[生成设备文件预览票](../../internal/server/files.go#L141)

```go
err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
    query := tx.Model(&fileGrant{}).Where("token_hash = ? AND purpose = 'open' AND expires_at > ? AND consumed_at IS NULL", digest(input.Token), clock())
    result := query.UpdateColumn("consumed_at", clock())
    if result.Error != nil {
        return result.Error
    }
    if result.RowsAffected != 1 {
        return problem(400, "invalid_preview_token", "preview token is invalid or already used")
    }
    if err := tx.Take(&grant, "token_hash = ?", digest(input.Token)).Error; err != nil {
        return err
    }
    grant.TokenHash, grant.Purpose, grant.ConsumedAt, grant.ExpiresAt = digest(token), "preview", nil, clock().Add(15*time.Minute)
    return tx.Create(&grant).Error
})
```

[在一个事务里消费旧票、创建新凭据](../../internal/server/files.go#L167)

`consumed_at IS NULL` 意思是“尚未用过”。`UpdateColumn` 只更新仍然满足全部条件的记录。`RowsAffected` 是实际更新行数。两个页面竞争时，先成功的一方把 `consumed_at` 填上，后到者更新 0 行并得到 `400 invalid_preview_token`。成功的一方拿到另一个 `previewAccessToken`，可以在 15 分钟内按所绑定的设备和路径读取。原子性来自“有条件地更新并检查行数”，单独先查询一次“用过没有”不足以解决并发。[同时兑换的测试](../../internal/server/workflows_integration_test.go#L340) · [后续读操作使用票中路径](../../internal/server/files.go#L204)

如果下载整份二进制，流程还会用 `fs.prepareDownload` 获取大小和摘要，再请求设备上传准备好的文件。Go 用 `size == row.Size && hash == row.SHA256` 核对收到的实际字节，匹配才把传输标为 `complete`。所以“拿到下载地址”和“收到完整文件”也各有一处代码可以验证。[准备下载](../../internal/server/files.go#L277) · [完整性检查](../../internal/server/files.go#L418)

<a id="queues"></a>

## 4. 谁发送下一条 Agent 消息，谁生成图片缩略图？

### 4.1 先跟“等 Codex 空闲”的第二句话

手机这次发送的是下面这样的请求。这里用 `queue: "auto"`，假设设备在线、会话已接管且支持排队，上一轮仍在运行。

```http
POST /api/v2/sessions/sess_readme/runtime/messages
Content-Type: application/json

{
  "clientMessageId": "msg_win",
  "content": "请结合截图整理 Windows 的常见报错",
  "attachments": [{"fileId": "file_pic"}],
  "queue": "auto"
}
```

Go 实际查询运行状态，发现忙或已有队列项，核对能力后进入 `enqueueMessage`。它先验证附件引用，再在事务里登记这条消息。以下是创建队列项和返回回执的两个位置。[忙时决定是否入队](../../internal/server/queue.go#L246) · [核对同 ID 的正文和附件](../../internal/server/queue.go#L548)

```go
now := clock()
item = queuedMessage{ID: randomToken("qmsg_", 12), SessionID: row.ID, ClientID: input.ClientID, Position: position + 1,
    Status: "queued", Content: input.Content, Attachments: wire, InterruptRequested: input.Queue == "interrupt", CreatedAt: now, UpdatedAt: now}
if err := tx.Create(&item).Error; err != nil {
    return err
}
```

[创建含正文和附件引用的队列项](../../internal/server/queue.go#L569)

```go
if created {
    s.streams.liveChanged(row, "runtime.queue.updated", gin.H{"queue": queue})
    if busy && input.Queue == "interrupt" {
        s.interruptForQueue(row, peer)
    }
    s.wakeQueue(row.ID)
}
rpcResult(c, true, gin.H{"delivery": "queued", "item": where, "queuePosition": where["position"], "queue": queue}, "", "")
```

[唤醒处理程序并把 queued 返回手机](../../internal/server/queue.go#L592)

- `ClientID: input.ClientID` 把业务编号 `msg_win` 保留下来。`ID: randomToken("qmsg_", 12)` 另生成一个用于编辑、排序这条队列记录的 ID。
- `tx` 代表本次数据库事务。`&item` 让 GORM（项目用来读写数据库的 Go 库）取得这条记录的地址，`tx.Create(&item)` 将它写入 MySQL 的 `queued_messages`。链式调用最后的 `.Error` 提供写入结果，值为 `nil` 表示没有错误。这个路径还更新队列的顺序和修订。事务提交后才走到下面的返回语句。
- `wakeQueue(row.ID)` 是“现在可以检查一下”，这次检查仍可能发现 Codex 忙。手机拿到的 `delivery: "queued"` 说明“这句话已登记排队”，原图也已经上传。此时仍要等真正执行下面的发送代码。

```go
status, err := s.freshRuntimeStatus(ctx, row, peer)
if err != nil || status != "idle" {
    return
}
```

[派发器检查设备报告的状态](../../internal/server/queue_worker.go#L105)

```go
if !didClaim {
    return
}
head.Status, head.UpdatedAt = "sending", claimedAt
s.publishQueue(ctx, row)
result, rpcErr := s.sessionRPC(ctx, row, peer, "session.send_message", params)
if rpcErr == nil && result["ok"] != false {
    result["delivery"], result["clientMessageId"] = "sent", input.ClientID
}
```

[取得派发资格后用原消息 ID 发送](../../internal/server/queue_worker.go#L169)

先把 `status` 代入 `"running"`，第一个 `return` 就结束这次检查，排队消息保存在 MySQL。稍后再次检查得到 `"idle"` 时，继续核对能力。即便 A、B 同时看见设备空闲，它们还须进入事务锁住会话，复查当前队首、状态、更新时间，登记本次发送占位。只有取得资格的那一方 `didClaim` 才为真。**`s.sessionRPC(..., "session.send_message", params)` 才把第二句话发到工作电脑。** 设备确认接收后，正常成功路径结束该次派发。模型的回答仍从 Timeline 读取。[排队扫描和唤醒](../../internal/server/queue_worker.go#L36) · [事务如何选中唯一派发者](../../internal/server/queue_worker.go#L137) · [派发后的队列处理](../../internal/server/queue_worker.go#L187)

### 4.2 再跟“把截图缩成小图”的作业

同一张 `file_pic` 上传时，还可能产生一条 `thumbnail` 作业。缩图是 Go 可以自己做的工作，无需占用用户的 Codex 回合。先看它在哪里登记。

```go
if s.config.RabbitMQURL == "" {
    return db.Create(&items).Error
}
return db.Transaction(func(tx *gorm.DB) error {
    if err := tx.Create(&items).Error; err != nil {
        return err
    }
    for _, item := range items {
        if item.image() {
            if err := enqueueAsyncJob(tx, thumbnailJobID(item.ID), owner, jobThumbnail, item.ID); err != nil {
                return err
            }
        }
    }
    return nil
})
```

[图片元数据和缩图作业的登记](../../internal/server/attachments.go#L289)

1. 没配置 RabbitMQ 地址，直接 `db.Create(&items)` 保存附件元数据。配置了地址，即使此刻消息服务不可达，Go 也能继续往下走，因为这个事务访问的是 MySQL。
2. `db.Transaction(func(tx *gorm.DB) error { ... })` 表示“用同一个事务做这一组写入”。先 `tx.Create(&items)`，然后 `for _, item := range items` 逐个检查附件。`_` 表示这里用不到下标。
3. `item.image()` 在此实现识别 PNG、JPEG、GIF。`thumbnailJobID(item.ID)` 从文件编号和任务类型派生出稳定的作业 ID。`enqueueAsyncJob` 向 `async_jobs` 写入 `kind="thumbnail"`、`subject_id=文件ID`、`status="pending"`。作业 ID 是主键，相同 ID 再登记会保留已有行。
4. 任一步返回错误，事务回滚。都成功，元数据和待办一起提交。这个“先在业务数据库里把待发布工作记好，稍后再投递”的做法叫 **事务发件箱（transactional outbox）**。设想数据库提交后 Go 突然重启，后继进程还可以找到 `pending` 行。[识别图片](../../internal/server/attachments.go#L152) · [作业初值和重复键处理](../../internal/server/async_jobs.go#L46) · [作业表的主键](../../internal/server/schema/004_async_jobs.sql#L1)

**谁在后台读这两种队列？** 看 Go 启动代码的条件范围。

```go
s.startWorker(s.sweepQueues)
s.startWorker(s.sweepFiles)
s.startWorker(s.sweepModelChannels)
s.startWorker(s.queueMetrics)
if s.config.RabbitMQURL != "" {
    s.startWorker(s.runAsyncJobs)
}
```

[Go 分别启动各类后台处理](../../internal/server/server.go#L151)

`s.sweepQueues` 负责会话待发消息，正常启动就登记。`s.runAsyncJobs` 才位于 RabbitMQ 配置判断内。它们都是交给 `startWorker` 的 Go 函数。基础部署不开 MQ，也可以处理 Agent 消息排队。

### 4.3 从发布到消费，哪一步说明作业做完了？

| 时间 | 例子里发生什么 | 此刻能确认什么 |
| --- | --- | --- |
| ① | MySQL 有作业 `pending` | 需要处理，可以稍后投递 |
| ② | Go 投递作业 ID，RabbitMQ 确认接收后，Go 把作业行改为 `sent` | 作业已发布。图片仍可能没有缩好 |
| ③ | Go 消费者接到 ID，生成 PNG，在 MySQL 保存结果并将作业改为 `done` | 这笔作业的处理结果已提交 |
| ④ | 消费者向 RabbitMQ 发 ACK | 队列可以结束本次投递 |

**发布这一侧。** Go 在事务中从到期的 `pending` 或 `sent` 行中挑作业，用 `FOR UPDATE SKIP LOCKED` 锁住选中的行，其他投递者可以跳过正在处理的行。发布这一小段如下。

```go
confirm, err := ch.PublishWithDeferredConfirmWithContext(work, "", asyncQueue, true, false,
    amqp.Publishing{MessageId: id, DeliveryMode: amqp.Persistent, Body: []byte(id)})
if err != nil {
    return err
}
accepted, err := confirm.WaitContext(work)
if err != nil || !accepted {
    return errors.New("async publish was not confirmed")
}
```

[向 RabbitMQ 发送的消息体以及发布确认](../../internal/server/async_jobs.go#L167)

`MessageId: id` 和 `Body: []byte(id)` 都放作业 ID。原图仍在附件目录。`DeliveryMode: amqp.Persistent` 请求持久化投递。`WaitContext` 等的是消息服务的发布确认，随后代码还检查消息有没有因无法路由被退回。`send` 成功后，Go 把作业置为 `sent` 并把可再次投递的时间推后 45 秒。失败则让投递事务返回错误。这样即使某次确认丢了，后续仍有机会取回这份工作。[选择作业和变更为 sent](../../internal/server/async_jobs.go#L195) · [检查被退回的发布](../../internal/server/async_jobs.go#L176)

**消费这一侧。** RabbitMQ 可能把同一 ID 交付多次。假设统计作业是“给今日的已发送消息计数加一”。Go 第一次已经加过一，回 ACK 时网络断开。第二次收到它，为什么不会加成二？

```go
var job asyncJob
err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&job, "id = ?", id).Error
if errors.Is(err, gorm.ErrRecordNotFound) {
    return nil
}
if err != nil || job.Status != "sent" {
    return err
}
```

[消费时先锁住同一个 ID 的作业行](../../internal/server/async_jobs.go#L240)

```go
var failure string
switch job.Kind {
case jobUsage:
    err = aggregateUsageEvent(tx, job)
case jobThumbnail:
    failure, err = s.prepareThumbnail(tx, job.SubjectID)
default:
    failure = "unknown_kind"
}
if err != nil {
    return err
}
next := map[string]any{"status": "done", "last_error": "", "available_at": clock()}
// ……中间处理见源码
return tx.Model(&job).Updates(next).Error
```

[实际处理作业并写回结果](../../internal/server/async_jobs.go#L248)

```go
func (s *Server) consumeAsyncJob(ctx context.Context, msg amqp.Delivery) error {
    id := msg.MessageId
    if validAsyncJobID(id) && string(msg.Body) == id {
        if err := s.applyAsyncJob(ctx, id); err != nil {
            // Leave it unacked and reconnect. The database remains authoritative.
            return err
        }
    }
    return msg.Ack(false)
}
```

[消费处理返回后再确认这次投递](../../internal/server/async_jobs.go#L219)

1. `Take(&job, "id = ?", id)` 读取这一个作业。`Strength: "UPDATE"` 让并发处理同一行的人排队。第一次读到 `sent`，就有资格执行该类型的业务。
2. 中间一段的 `switch job.Kind` 对作业分类。`aggregateUsageEvent(tx, job)` 给统计加一，`prepareThumbnail(tx, job.SubjectID)` 处理指定文件。两者和最后的 `tx.Model(&job).Updates(next)` 都拿同一个 `tx`。正常成功时，业务写入和把 `status` 改为 `done` 在**同一个 MySQL 事务**里提交。若数据库报错，事务撤销，`applyAsyncJob` 返回错误，外层也会提前返回，留下未确认的投递。
3. 再收到同一 ID 时可以读到那行，`err` 是 `nil`，但 `job.Status != "sent"` 成立，于是执行 `return err`，实际返回 `nil`。所以**这次调用正常结束，跳过了重复加一**。
4. `msg.Ack(false)` 确认当前这条投递。`false` 表示不批量确认更早的投递。这样在可能重复投递的网络上，数据库仍能给出一次业务效果。这叫**幂等处理**。[按作业类型执行和保存状态](../../internal/server/async_jobs.go#L248) · [每日计数 SQL](../../internal/server/async_jobs.go#L277)

### 4.4 为什么没有等到后台作业，手机也能看到缩图？

```go
if width == 512 && s.config.RabbitMQURL != "" {
    var cached []byte
    db := s.db.WithContext(c.Request.Context())
    if err := db.Table("attachment_thumbnails").Select("png").Where("attachment_id = ?", item.ID).Row().Scan(&cached); err == nil {
        c.Data(200, "image/png", cached)
        return
    }
}
output, err := renderThumbnail(c.Request.Context(), file, width)
if err != nil {
    fail(c, 404, "thumbnail unavailable")
    return
}
c.Data(200, "image/png", output)
```

[优先读缓存，未命中时现场生成 PNG](../../internal/server/attachments.go#L465)

只有归入 512 宽度档且配置 MQ 的请求才进入这里的缓存查询。Go 用 **`item.ID`** 去 MySQL 的 `attachment_thumbnails` 表找已经算好的 PNG。找到了直接写入 HTTP 响应并 `return`。没读到就继续执行 `renderThumbnail(..., file, width)`，从原图现场计算。比如 640×320 的原图请求 `w=512`，输出 512×256。因此**手机看到缩图，只能确认这次读图请求成功**。要判断后台是否已经做完，查作业或缓存。[宽度分档](../../internal/server/attachments.go#L452) · [后台生成并按附件 ID 存 PNG](../../internal/server/attachments.go#L519)

如果作业处理时原图暂时找不到，`prepareThumbnail` 返回 `"attachment_unavailable"` 作为可记录的失败原因。作业第一次这类失败约 2 秒后可重试，第二次约 10 秒后，第三次置 `dead`。这里 `dead` 是 **MySQL 作业行的状态**。管理员修好原因后可用 `POST /admin/jobs/{eventId}/replay` 把这行退回 `pending`，保留原 ID。`202` 表示已接受重放，真正处理完要看 `done`。数据库连接错误等直接返回的错误则走未 ACK、再连接的路径，不应把所有异常都算进三次业务重试。[失败分类和重试时间](../../internal/server/async_jobs.go#L257) · [重放前检查 dead](../../internal/server/async_admin.go#L58)

| 在哪里见到 `sent` | 此处究竟是谁收到了什么 |
| --- | --- |
| 手机发送消息的 `result.delivery` | 执行端已确认接收这次发送，后续看该回合的事件 |
| `async_jobs.status` | RabbitMQ 的投递获得确认并登记，后续看作业是否 `done` |

<a id="terminal"></a>

## 5. 一条 Shell 命令、一个交互终端、一轮 Agent 对话

假设你想知道项目当前的启动步骤。可以请 Agent 阅读并解释，可以自己运行一条已知命令，也可以打开终端连续敲多条命令。如果已经知道要执行哪条命令，接着要决定的是等一次结果，还是持续控制键盘和屏幕。

| 手机动作 | 项目里的入口 | 之后用什么追踪 |
| --- | --- | --- |
| “请读 README 并总结” | `session.send_message` | `turnId` 和 Timeline |
| 执行一条 `echo OK` 并等结果 | `POST /connectors/{id}/shell/exec` → `shell.exec` | 这次 HTTP 返回中的 `stdout`、`stderr`、`exitCode` |
| 放后台跑一条命令 | `POST /connectors/{id}/shell/tasks` → `shell.task.start` | `taskId`，通过 `GET …/shell/tasks/{taskId}/wait` 取结果 |
| 打开会话终端，继续输入 | 如 `POST /sessions/{session}/terminals` | `terminalId` 和终端输出的 `seq` |

四种动作均需相应身份和范围。设备范围的 Shell 使用 `browse_设备ID`。会话终端则从已有会话读出绑定的设备、会话 ID 和工作目录。[Shell 与终端路由](../../internal/server/terminal.go#L56) · [会话终端怎样找到设备和目录](../../internal/server/terminal.go#L82)

### 5.1 同步 Shell 的“等待”发生在哪里？

```go
ctx := c.Request.Context()
scope := "browse_" + d.ID
params := map[string]any{"sessionId": scope, "root": root, "cwd": cwd, "command": input.Command, "timeoutMs": input.Timeout}
if !background {
    _ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(time.Duration(input.Timeout)*time.Millisecond + 8*time.Second))
    result, err := s.deviceRPC(ctx, d.ID, "shell.exec", params, time.Duration(input.Timeout)*time.Millisecond+5*time.Second)
    if err != nil {
        rpcFailure(c, err, "shell")
        return
    }
    c.JSON(200, gin.H{"ok": true, "result": result})
    return
}
```

[Go 把命令交给选定设备的 shell.exec](../../internal/server/shell.go#L45)

```python
start = time.monotonic()
process = await self._create_process(cwd, command)
timed_out = False
try:
    stdout, stderr = await asyncio.wait_for(process.communicate(), timeout=timeout_ms / 1000)
except TimeoutError:
    timed_out = True
    await self._terminate_process(process)
    stdout, stderr = await process.communicate()

return shell_result(cwd, command, process.returncode, timed_out, start, stdout, stderr)
```

[Connector 等待本机进程完成](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/local/shell.py#L36)

`params` 带着 `command`、`cwd` 和 `timeoutMs`。Go 调用 `deviceRPC`，等待工作电脑答复。在电脑上，`_create_process(cwd, command)` 才启动指定目录中的进程。`process.communicate()` 等进程结束并收集标准输出和标准错误。`asyncio.wait_for` 给这次等待设上限。手机填 `5000` 表示 5000 毫秒，除以 1000 后给 Python 的是 5 秒。超时会尝试终止子进程并收集剩余输出。`returncode` 是命令退出码。HTTP 正常拿到一个结果时，还要看结果中的 `exitCode`、`timedOut` 和 `stderr` 才能描述命令结局。本课还用设备端的 Windows 实现实际执行了 `echo OK`，得到 `stdout` 去掉换行后为 `OK`、`exitCode=0`、`timedOut=False`。[Go 返回设备结果](../../internal/server/shell.go#L50)

### 5.2 后台 Shell 已经有 `taskId`，为什么还会是 `pending`？

```go
task := shellTask{ID: randomToken("task_", 24), ConnectorID: d.ID, SessionID: scope, Status: "pending",
    Body: body, CreatedAt: now, ExpiresAt: now.Add(30 * time.Minute)}
if err := s.db.WithContext(ctx).Create(&task).Error; err != nil {
    s.databaseError(c, err)
    return
}
params["taskId"] = task.ID
_, err := s.deviceRPC(ctx, d.ID, "shell.task.start", params, 10*time.Second)
if err != nil {
    if ctx.Err() == nil {
        c.JSON(200, task.view())
    }
    return
}
```

[先登记任务，再请设备启动](../../internal/server/shell.go#L60)

`Create(&task)` 先把 `pending` 状态、设备和任务号写进 MySQL。**`params["taskId"] = task.ID`** 让设备此后可以按这个 ID 上报结果。设备启动调用出现错误、而手机的 HTTP 请求仍有效时，Go 可以把当前任务视图返回给手机。单凭 `200` 或 `taskId` 都无法认定命令跑完。

收到设备的 `shell.task.completed` 通知后，Go 按 `taskId + connectorId + sessionId` 更新仍在处理且未过期的记录。`wait` 接口只查询这条任务。如果它在等待期限内没进入终态，返回 `408`。这表示**这次等待到点了**，取消后台任务是另一个显式操作。测试中另一个账号拿同一个任务号查询得到 404，拥有者可以读到结果。[保存设备上报的结果](../../internal/server/shell.go#L102) · [等待与单独取消](../../internal/server/shell.go#L133) · [后台命令测试](../../internal/server/workspace_integration_test.go#L92)

### 5.3 交互终端如何先补屏幕，再接新输出？

终端有两个对象。MySQL 的 `terminal_bindings` 记“这个终端 ID 属于哪台设备、哪个会话”。实际进程和可回放的终端内容由设备端管理。Go 建立叫作 **relay** 的中转连接，让手机的按键送到电脑、电脑的输出回到手机。[创建终端绑定](../../internal/server/terminal.go#L143) · [建立 relay](../../internal/server/terminal.go#L309)

```go
frames := make(chan json.RawMessage, 64)
relay.mu.Lock()
relay.listeners[frames] = struct{}{}
relay.mu.Unlock()
defer func() { relay.mu.Lock(); delete(relay.listeners, frames); relay.mu.Unlock() }()
value, err := relay.request(ctx, map[string]any{"type": "snapshot", "fromSeq": from})
if err != nil {
    _ = sink.send(gin.H{"type": "error", "message": "terminal snapshot unavailable"})
    return
}
snapshot, _ := value.(map[string]any)
last := max(from, valueNumber(snapshot["seq"]))
if data, ok := snapshot["dataBase64"].(string); ok {
    if sink.send(gin.H{"type": "replay", "seq": last, "data": data}) != nil {
        return
    }
}
```

[先登记监听者，再索取终端快照](../../internal/server/terminal.go#L529)

```go
if seq, ok := safeRevision(data["seq"]); ok && (data["type"] == "output" || data["type"] == "replay") {
    if seq <= last {
        continue
    }
    last = seq
}
```

[已经由快照覆盖的输出会跳过](../../internal/server/terminal.go#L586)

1. 手机重新打开 `…/terminals/{terminalId}/stream?fromSeq=3`。`frames` 是临时接收新帧的队列。Go 先把它加入 `listeners`，这样等待设备准备快照时也能接收新输出。
2. `relay.request(... "snapshot", "fromSeq": from)` 向设备要可用的回放。假设手机读到 3、快照已到 4，`max(3,4)` 得到 4，Go 给手机发 `type: "replay"` 并记住 `last=4`。输出可以带颜色控制码和任意字节，所以 JSON 里用 Base64 表示。
3. 快照等待期间若又收到了序号 4 和 5，`seq <= last` 会跳过 4，把 5 发给手机，再更新 `last`。测试中手机接着发 `input` 和 `resize`，能收到设备回的 `exit` 和退出码 7。**这个 `seq` 属于指定终端的输出**。聊天断线恢复使用会话事件的 `cursor`，两个编号不能互换。[输入和窗口大小的转发](../../internal/server/terminal.go#L560) · [快照、后续输出和退出码的断言](../../internal/server/workspace_integration_test.go#L120)

**多副本部署还有一个实际约束。** relay 建在发起这一操作的 Go 进程内，设备回连时执行 `s.terminalRelays.Load(terminalId)`。若这次回调被分到另一个没有该 relay 的副本，就会得到 `404 terminal relay not found`。所以手机的相应终端流请求与设备的 relay 回连需路由到同一副本。第 2 节用于普通设备 RPC 的 Redis 转发，覆盖不到进程内这张 relay 表。[回连接口查本机 relay](../../internal/server/terminal.go#L399) · [项目的终端部署说明](../backend/s14-s24.md#s17--shell-与终端)

<a id="planning"></a>

## 6. 手机如何审阅 Plan、暂停 Goal？

**Plan（计划）**适合“先给我看步骤，我确认这版后再执行”。例中，Codex 提出“先读 README，再列 Windows 差异”，你打开文档，决定批准或要求修改。**Goal（目标）**适合“持续朝某个结果工作”。例中，目标是“整理出可以实际运行的 Windows 启动指南”，你想中途暂停、之后继续。计划关心**我批准的是哪一版文字**。目标关心**我在改变哪个目标的哪次状态**。

| 想做什么 | 手机入口 | 例子 |
| --- | --- | --- |
| 查看当前计划状态或当前目标 | `GET /sessions/{id}/planning` 或 `…/goal` | 页面上显示当前内容、新鲜程度、有哪些可用动作 |
| 查看某一版计划原文 | `GET /sessions/{id}/plans/{planId}/{revision}/markdown` | 即使又出了下一稿，仍可查看已保存的第 2 稿 |
| 对计划或目标做一个动作 | `POST …/planning` 或 `POST …/goal` | 计划发送 `command`，目标发送 `action`，都带 `operationId` |
| 查询刚才那个动作的结果 | `GET …/planning/operations/{operationId}` 或 `…/goal/operations/{operationId}` | 设备一时没回包，按旧编号查这次动作 |

[注册四类入口](../../internal/server/planning.go#L29) · [按会话、文档、版本读取 Markdown](../../internal/server/planning.go#L462)

### 6.1 “还能看旧计划”与“当前可操作”分别看什么？

项目把设备报告的状态整理成一份可读取的记录，代码称它为 **projection（投影）**。你可以把它理解为“Go 保存的这个会话最近一次已知状况”。看一眼读接口的顺序。

```go
ctx := c.Request.Context()
result, err := s.sessionRPC(ctx, row, s.hub.OnlinePeer(row.ConnectorID), "session."+kind+".get", projectionScope(row))
if err == nil {
    _, err = s.saveProjection(ctx, row, kind, result, true)
}
view, readErr := s.projectionView(s.db.WithContext(ctx), row, kind)
if !s.resourceResult(c, readErr, kind) {
    return
}
if err != nil || !row.Takeover || row.ArchivedAt != nil {
    cap := gin.H{"supported": false, "actions": []string{}, "reason": "runtime_state_unavailable"}
    if kind == "planning" {
        cap["contentStreaming"] = "final_only"
    }
    view["capabilities"] = cap
    if err != nil && view["freshness"] != "unknown" {
        view["freshness"] = "stale"
    }
}
```

[先问设备，再读保存的状态并标注可用性](../../internal/server/planning.go#L210)

`kind="planning"` 时，`"session."+kind+".get"` 拼成 `session.planning.get`。Go 先向当前设备询问，成功就尝试保存。之后从 MySQL 读视图。如果设备查询失败，已有视图会标 `freshness: "stale"`（较旧），若从来没有可用状态则保留 `"unknown"`。RPC 出错、未接管或已归档时，读接口也会将可操作能力清空。这样电脑离线时，手机还能展示已保存的计划，同时能告诉读者这份状态的时效。读取某版 Markdown 则直接按三项键去 MySQL 找文档。[没有历史记录时的初值](../../internal/server/planning.go#L48) · [计划正文的读取](../../internal/server/planning.go#L473)

### 6.2 手机上明明显示“同意”，为什么还要带一串字段？

设手机当前看到计划界面版本 6，其中有 `review_9` 这张开放的审阅，指向 `plan_win` 的**文档第 2 稿**，本次控制时期是 `epoch_A`。用户要表达的是“按我看到的这份文字执行”。下面的判断决定是否允许把动作交给设备。

```go
case "approve_and_execute", "request_revision", "dismiss_review":
    review, _ := state["review"].(map[string]any)
    return files == 0 && jsonText(input["reviewId"]) != "" && jsonText(input["reviewId"]) == jsonText(review["reviewId"]) &&
        jsonText(input["planId"]) == jsonText(review["planId"]) && matchingRevision(input["planRevision"], review["planRevision"]) &&
        jsonText(input["contentHash"]) == jsonText(review["contentHash"]) && jsonText(input["epoch"]) != "" && jsonText(input["epoch"]) == jsonText(state["epoch"]) &&
        jsonText(review["status"]) == "open" && (command != "request_revision" || strings.TrimSpace(jsonText(input["feedback"])) != "")
```

[针对一份开放计划审阅的全部匹配条件](../../internal/server/planning.go#L366)

| 源码里的条件 | 用这个例子理解 | 少了它可能混淆什么 |
| --- | --- | --- |
| `files == 0` | 审阅动作只回答眼前这份方案 | 带新附件提交任务有自己的入口 |
| `reviewId` 不空且匹配 | 用户在答 `review_9` | 下一轮新开的审阅 |
| `planId` 和 `planRevision` 匹配 | `plan_win` 第 2 稿 | 另一份文档，或同一份的第 3 稿 |
| `contentHash` 匹配 | 用户阅读的 Markdown 与审阅记录指向同一内容摘要 | 标识相似但正文已变 |
| `epoch` 不空且与状态相同 | 这次选择发生于 `epoch_A` 对应的控制时期 | 设备换过控制时期后留下的旧页面 |
| `status == "open"` | 审阅仍开放 | 已被处理的那张卡 |
| `request_revision` 要有 `feedback` | 要求修改时说清哪里要改 | 交给 Agent 一个空的修改要求 |

`&&` 的意思是“这些条件都得成立”。正文入库时 Go 另算 `"sha256:" + digest(markdown)`，相同 `planId + 文档revision` 若试图写入不同摘要会被拒绝。这样旧页面还能明确指出“当时看的究竟是哪份计划”。[校验文档正文摘要](../../internal/server/planning.go#L89) · [同版正文不可改写](../../internal/server/planning.go#L155)

**用两个错误把版本分开记。** 若请求还带 `expectedRevision: 6`，而整个计划视图已变成 7，Go 先返回业务结果 `outcome: "rejected", code: "stale_revision"`。若界面版本仍是 6，但提交的文档摘要与这张审阅对不上，会得到 `invalid_plan_intent`。这里处理函数用 HTTP 200 返回业务结果。读正文里的 `outcome` 才知道动作是否被接受。通过这些检查后才调用 `session.planning.execute`。[校验顺序、发送 RPC 和最终 HTTP 返回](../../internal/server/planning.go#L302)

### 6.3 “暂停目标”怎样到达原生 Codex？

```json
{"operationId":"goal_pause_1","action":"pause","expectedRevision":2}
```

假设场景中已经有一个活动目标，手机看到的平台目标版本是 2。`operationId` 标记“这一次点击”，`expectedRevision` 表示“我是在看到第 2 版时点击”。如果动作是 `set`、`edit`，还要提供非空的 `objective`。`pause`、`resume`、`clear` 要有有效版本，不附目标正文或附件。[Goal 动作校验](../../internal/server/planning.go#L336)

```go
input["attachments"] = files
if kind == "goal" {
    input["sourceEpoch"], input["sourceRevision"] = view["sourceEpoch"], view["sourceRevision"]
}
params["request"] = input
result, err := s.sessionRPC(ctx, row, s.hub.OnlinePeer(row.ConnectorID), "session."+kind+".execute", params)
if err == nil && jsonText(result["operationId"]) == id && validOperationOutcome(result["outcome"]) {
    out = result
}
```

[Go 给设备补上来源版本，核对回包身份](../../internal/server/planning.go#L316)

```python
await self.observe(s)
if (
    request.get("sourceEpoch") != s["sourceEpoch"]
    or request.get("sourceRevision") != s["sourceRevision"]
):
    raise ValueError("goal_revision_conflict")
a = request["action"]
if a not in s["capabilities"]["actions"]:
    raise ValueError("goal_action_unavailable")
```

[Connector 再观察当前目标并核对来源版本](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/goals/service.py#L433)

- 上段中 `kind="goal"`。Go 把自己保存的 `sourceEpoch` 和 `sourceRevision` 加入 `request`，通过 `session.goal.execute` 交给设备。回包的 `operationId` 要和 `goal_pause_1` 相同，`outcome` 也要在允许的范围内。
- 下段由 Python 在设备上执行。`await self.observe(s)` 先观察原生当前状况，两个来源字段任一改变都引发版本冲突。接着还要确认 `pause` 在当前可执行动作里。这样，手机点按钮到设备真正处理之间发生的变化也能被发现。

最后进入 Codex 适配器。针对这个例子，看处理暂停与恢复的分支。

```python
await self.request(
    "thread/goal/set",
    eid,
    status="paused" if action == "pause" else "active",
)
```

[Codex 对暂停和恢复的原生调用](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/goals.py#L156)

`eid` 是这段会话的原生 thread ID。`"paused" if action == "pause" else "active"` 是 Python 的条件表达式。代入 `action="pause"`，就是把 `status="paused"` 交给这个 thread 的 `thread/goal/set` 方法。恢复则选 `"active"`。它改变的是目标状态。要判断某个具体工具何时退出，仍看相应回合事件。

**如果手机网络超时后又点了一次呢？** Go 用 `goal|会话ID` 作为范围，按 `operationId` 和请求内容登记回执。相同输入再次提交，已完成回执可直接返回，已登记且尚无确定结果则返回未知结果。查询操作接口遇到 `pending` 或 `unknown` 时，会带旧 `operationId` 问设备。已有测试把同一个 `goal-pause` 连续提交两次，假的设备统计到的 `session.goal.execute` 只有一次。[登记和复用回执](../../internal/server/planning.go#L273) · [用旧号核对结果](../../internal/server/planning.go#L427) · [重复暂停的断言](../../internal/server/workflows_integration_test.go#L298)

<a id="models"></a>

## 7. 点了切换模型渠道，什么时候才算真的生效？

第二课的 `CodexStartTurnRequest(model=selected_model.model, ...)` 选择“这一轮想用哪个模型”。本节追的是这一步用到的连接配置。**这个 Runtime 通过哪套网关访问模型服务？** 用户可以保存一个配置档，再选择由某台电脑上的 Runtime 使用它。[回合选择模型的位置](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/runtimes/codex/turns/actions.py#L147) · [模型配置与渠道入口](../../internal/server/model_profiles.go#L58)

| 概念 | 代入本课的例子 |
| --- | --- |
| Profile（配置档） | `mp_work`，保存网关的协议、地址、可选模型及所需密钥 |
| Channel（渠道选择） | 一个账号有默认选择，也可以给 `conn_work` 上的 `rti_work` 单独指定。`native` 表示使用原生配置 |
| Assignment（某个实例的配置记录） | `desired` 是希望切到哪里，`actual` 是当前记录的实际渠道，`state` 是切换阶段 |

配置档的密钥在 Go 里通过 `box.Seal(...)` 加密后入库，并把用户和配置档 ID 作为关联数据。返回手机的视图包含 `offers` 和遮蔽的 `keyHint`。读取或恢复这些已保存的加密配置也解释了部署时为什么要保留应用原来的 `AA_SECRET`。[保存密钥](../../internal/server/model_profiles.go#L218) · [对外返回的字段](../../internal/server/model_profiles.go#L77) · [应用密钥派生](../../internal/server/pairing.go#L37)

### 7.1 保存了期望值，哪个字段告诉我仍在等待？

```go
next := desired
if nextOverride != nil {
    next = *nextOverride
}
// ……中间处理见源码
row.Desired, row.ChannelOverride, row.ConfirmedGlobal, row.Reason = next, nextOverride, nextConfirm, ""
row.State = "pending"
row.Revision++
row.UpdatedAt = clock()
```

[实例优先使用自己的覆盖配置，并登记为 pending](../../internal/server/model_channels.go#L260)

`desired` 来自账号默认设置。`nextOverride != nil` 时，`*nextOverride` 用 `*` 取出这个指针指向的值，选用实例自己的设置。比如账号默认 `native`，这台实例覆盖为 `mp_work`，那么 `next` 是 `mp_work`。发生变化就把 `row.Desired` 改成它，将 `State` 置 `pending`，递增此次设置的 `Revision`。此处还没证据说明电脑已经改好了。`GET /model-config/channel` 会分别返回各实例的 `desired`、`actual` 和 `state`。[渠道状态的响应字段](../../internal/server/model_channels.go#L112)

若这个 Runtime 声明配置作用于原生环境全局（`scope == "native_global"`），给指定实例选择非原生渠道需要 `confirmNativeGlobal: true`。项目测试中，第一次没给确认得到 409，第二次给了才成功受理。声明支持按实例配置、可多开且有容量的 Runtime 则可以创建托管实例。Go 也会检查双方协议是否匹配。[全局配置确认](../../internal/server/model_channels.go#L198) · [协议和多实例判断](../../internal/server/model_channels.go#L532)

### 7.2 `runtime.start` 已返回 `running`，为什么还要读回配置？

后台先找设备，离线时可标 `waiting_online`。在线时会先 `runtime.validateConfig`，并在事务里检查有无仍占用相关实例的发送记录，保存切换方案和可供还原的配置，再启动或停止目标实例。下面截取“应该启动”的分支，以及随后验证的代码。[设备状态和配置校验](../../internal/server/model_channels.go#L412) · [检查占用与保存还原材料](../../internal/server/model_channels.go#L451)

```go
method := "runtime.stop"
params := runtimeParams(target)
if row.TargetActive {
    method = "runtime.start"
    target.ConfigRevision = row.BeforeRevision + 1
    params = runtimeConfigParams(target, config)
}
params["operationId"], params["switchRevision"], params["logicalRuntimeId"], params["targetGeneration"] = row.OperationID, row.Revision, row.RuntimeID, row.Revision
```

[确定对哪个实例做哪一次切换](../../internal/server/model_channels.go#L677)

```go
result, err := s.runtimeRPC(ctx, target, peer, method, params)
if err == nil && ((!row.TargetActive && result["status"] == "stopped") || (row.TargetActive && s.observeModelSwitch(ctx, row, target, peer, config))) {
    s.finishModelSwitch(ctx, row, target, row.TargetActive)
    return
}
```

[调用设备并决定能否登记成功](../../internal/server/model_channels.go#L689)

```go
result, err := s.runtimeRPC(ctx, target, peer, "runtime.config", runtimeParams(target))
if err != nil {
    return false
}
running, ok := result["running"].(bool)
if !ok || running != row.TargetActive {
    return false
}
if !running {
    return true
}
actual := objectValue(objectValue(result["config"])["values"])
if actual == nil {
    return false
}
for key, value := range expected {
    if encodedFingerprint(actual[key]) != encodedFingerprint(value) {
        return false
    }
}
return true
```

[重新读取设备实际配置并逐项核对](../../internal/server/model_channels.go#L703)

- `row.TargetActive` 为真时，发 `runtime.start`，参数里包含目标配置。`operationId` 关联这次操作，`switchRevision` 标识这次切换的版本，较老的切换请求可以被识别。
- 下段的 `runtime.config` 让设备报告真实的 `running` 和 `config.values`。`result["running"].(bool)` 尝试把该字段当布尔量。`ok` 说明类型是否正确。Go 先比较运行状态，再将预期配置的每个字段与实际值比较。**进程在跑、它使用了预期网关，是两个需要分别核实的事实。**
- 核对成功才完成记录，正常得到 `state="applied", actual=mp_work`。若启动超时或配置没对上，系统可暂留 `switching` 等待复查。复查仍不符合时可发起还原。还原获得确认会标 `restored` 并保留先前的 `actual`，还原也无法确认则有 `failed` 分支。[派发与正常结束条件](../../internal/server/model_channels.go#L689) · [复查与还原](../../internal/server/model_channels.go#L726) · [最终更新 actual](../../internal/server/model_channels.go#L782)

**这个设置怎样接回前五课的会话？** 创建会话或准备工作区时，Go 会调 `sessionRuntimeForChannel`。如果已有实际生效的非原生渠道且有 `TargetRuntimeID`，就选那个目标实例。已有会话后续 RPC 仍带该会话行保存的 `runtimeId`。若改的是同一原生环境的全局配置，其使用者可能受到影响。理解这里要分别看“会话绑定到了谁”和“那个实例现在采用什么配置”。[新建会话选择实例](../../internal/server/legacy_creation.go#L109) · [工作区准备选择实例](../../internal/server/workflows.go#L213) · [渠道映射](../../internal/server/model_channels.go#L812) · [已有会话的 RPC 参数](../../internal/server/runtime_live.go#L143)

### 7.3 另外三个容易碰到的后端入口

| 入口 | 可以直接用源码回答的一个问题 |
| --- | --- |
| 会话分享 | 为什么对方看到的仍是分享那一刻的旧回复？创建时 Go 把选中条目序列化为快照入库。按消息分享只允许助手消息，公开附件还要落在快照允许的范围内。测试先分享 `first`，再将原回复改成 `edited`，公开页面仍读到 `first`。[快照写入](../../internal/server/shares.go#L74) · [更新后再读的断言](../../internal/server/workflows_integration_test.go#L348) |
| 管理与用量 | 谁能看作业、重放失败任务、读异步日报？`/admin` 路由依次检查已登录用户与管理员角色。原始用量保存于 `usage_entries`，配置 MQ 时同一事务还登记 `usage` 作业，随后消费者更新 `usage_daily_counts`。两张表的最新时间可能有先后。[管理员校验](../../internal/server/admin.go#L40) · [原始事件与作业登记](../../internal/server/usage.go#L31) |
| Tokens Anywhere 集成 | 绑定外部账户、查看用量、同步可用模型都有专门入口。选中 `tokens` 渠道时，Go 按当前用户找到对应配置档，再进入同一套渠道切换流程。这里的 Tokens 是集成名称，和一次性 WebSocket 票据各有自己的用途。[集成路由](../../internal/server/tokens.go#L94) · [渠道解析到用户配置档](../../internal/server/model_channels.go#L499) |

<a id="deploy"></a>

## 8. 实际部署时，怎样读配置、判断故障？

### 8.1 先读能决定数据去向的三行配置

下面是 `compose.yaml` 的节选，分别来自 Go 服务的环境变量、卷和端口设置。

```yaml
environment:
  AA_FILES_DIR: /var/lib/agents-anywhere/files
volumes:
  - files-data:/var/lib/agents-anywhere/files
ports:
  - "127.0.0.1:${AA_PORT:-8080}:8080"
```

第一处告诉 Go 把文件写去哪个目录。第二处把这个目录接到名叫 `files-data` 的**卷**，即容器重新创建后还能接回来的存储空间。数据库另有 `mysql-data` 卷。最后一行从左到右是“宿主机监听地址、宿主机端口、容器端口”。基础配置默认只能在宿主机本机访问 `127.0.0.1:8080`。直接在手机输入这个地址，手机访问的是手机自己。HTTPS 配置改由 Caddy 暴露 80/443，将请求和 WebSocket 转到 Go。工作电脑上的 Connector 主动联系这个可达入口。[文件目录、卷和端口](../../compose.yaml#L38) · [HTTPS 对外端口](../../compose.https.yaml#L9) · [代理转发](../../deploy/Caddyfile#L14)

**用两份 Go 提供同一个服务，需要共享什么？** 两个副本应使用同一业务 MySQL、同一 Redis 协调范围、同一套应用密钥，并能读写同一个附件存储。否则有可能 A 刚把 `file_pic` 的记录写进共享数据库，B 就查得到这行、却在自己机器的磁盘找不到原图。启用 MQ 时，两份 Go 也应使用同一个作业队列环境（同一 RabbitMQ vhost，即同一逻辑空间）。终端 relay 另外有第 5 节的同副本汇合要求。基础 Compose 给的是单副本布局，上述条件是从跨实例路径推导部署时要满足的条件。[创建 Redis 共享范围](../../internal/server/server.go#L130) · [附件按 ID 开文件](../../internal/server/attachments.go#L393) · [项目的数据存储说明](../backend/d01-d09.md) · [MQ 多实例配置说明](../backend/e01-e02.md)

**两个动手层次。** 只想验证部署图，在仓库根目录运行前两条就够了。`config --services` 展开配置并列出服务名，不启动容器。

```powershell
docker compose -f compose.yaml config --services
docker compose -f compose.yaml -f compose.mq.yaml config --services
```

第一条对应 `mysql`、`redis`、`server`，第二条额外包含 `rabbitmq`。HTTPS 用 `compose.https.yaml`，由 `AA_DOMAIN` 和 `AA_PUBLIC_ORIGIN` 指定对外地址。准备好冻结版 Web 静态导出后，可用 `compose.web.yaml` 把它挂进 Go 服务。[MQ 配置中给 Go 增加的环境变量](../../compose.mq.yaml#L23) · [Web 静态目录的挂载](../../compose.web.yaml#L1)

想在**独立本机练习环境**启动含 MQ 的版本时，可在能运行 Linux 容器的 Docker 环境中按下列方式操作。示例用专门的 Compose 项目名、镜像标签和本机端口 `18086`。假设该端口可用。首次运行前需能构建镜像或拉取所需镜像。

```powershell
$env:AA_PORT = '18086'
$env:AA_SECRET_DIR = '.secrets/lesson06'
$env:AA_SERVER_IMAGE = 'runweft:lesson06'
python scripts/lab/init-secrets.py --directory $env:AA_SECRET_DIR --rabbitmq
docker compose -p aa-lesson06 -f compose.yaml -f compose.mq.yaml up --build -d --wait
docker compose -p aa-lesson06 -f compose.yaml -f compose.mq.yaml ps
Invoke-RestMethod http://127.0.0.1:18086/api/v2/health/live
Invoke-RestMethod http://127.0.0.1:18086/api/v2/health/ready
```

脚本在指定目录生成数据库、应用和 MQ 凭据。Compose 把它们作为文件挂入容器。`AA_SECRET_FILE` 这类配置给 Go 的是文件位置。`up --wait` 等服务进入就绪或运行状态，`ps` 看当前容器。收工时可用相同的项目名和两个 `-f` 参数执行 `stop`。后续复用这个练习项目时也沿用原凭据目录和配置。[初始化凭据的脚本](../../scripts/lab/init-secrets.py#L22) · [Go 读取值或文件的逻辑](../../cmd/agents-server/environment.go#L16)

**两个 Go 同时启动，谁负责建表？** 程序启动会执行迁移，即按版本把数据库表结构补到这版程序需要的样子。两个副本连的是同一业务库，这里还要解决一个并发问题。

```go
var got sql.NullInt64
err = conn.QueryRowContext(ctx,
    "SELECT GET_LOCK(CONCAT('aa:', LEFT(SHA2(DATABASE(), 256), 60)), 10)").Scan(&got)
if err != nil || !got.Valid || got.Int64 != 1 {
    return errors.New("could not acquire schema migration lock")
}
```

[只有拿到这个数据库的迁移锁，启动才继续](../../internal/server/database.go#L72)

`DATABASE()` 是当前库名，源码从库名生成锁名。`GET_LOCK(锁名, 10)` 表示最多等 10 秒，成功拿到返回 1。`Scan(&got)` 读取结果。这个锁属于**数据库连接**，因此代码从池里专门借出一个连接，拿锁、检查 `schema_migrations`、执行缺少的脚本、登记版本和释放锁都使用它。想象 A 先完成了建表，随后 B 拿到锁并重新读版本表，就能看到 A 已做完的迁移。若记录的版本序列与当前程序不兼容，启动会报错，这也是恢复时需要匹配程序版本的原因。[固定连接和释放锁](../../internal/server/database.go#L64) · [比较已有版本并执行缺少的脚本](../../internal/server/database.go#L99)

### 8.2 “Go 活着”“可以接请求”“某个作业完成”怎样分别验证？

```go
func (s *Server) health(c *gin.Context) {
    c.JSON(200, gin.H{"status": "ok", "version": version, "serverTime": nowISO()})
}
```

[live 直接回答进程此刻能否响应](../../internal/server/server.go#L306)

```go
ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
defer cancel()
var found string
err := s.db.WithContext(ctx).Raw("SELECT version FROM schema_migrations WHERE version=?", schemaVersion).Row().Scan(&found)
database := gin.H{"status": "ok", "schemaVersion": found}
status, code := "ready", 200
if err != nil {
    database = gin.H{"status": "error", "message": "database or schema unavailable"}
    status, code = "not_ready", 503
}
```

[ready 检查业务所需的数据库结构](../../internal/server/server.go#L311)

`live` 的处理函数直接给 `200`。`ready` 用 `context.WithTimeout(..., 3*time.Second)` 给检查设截止时间，再到 `schema_migrations` 查当前程序所需的版本。`?` 是待填入的参数。`Scan(&found)` 把查到的值写入变量。这句查询同时验证数据库能连、所需版本记录能读。下半段还会在已配置 Redis 时做 `Ping`，并检查服务是否正在排空、设备通道是否已关闭。任何一项必需检查失败都可能令 `ready` 返回 503。[Redis、实时通道和最终响应](../../internal/server/server.go#L321)

| 给定情况 | 应当如何解读 |
| --- | --- |
| 已启动的 Go 进程与 MySQL 暂时断开 | `live` 仍可 200，`ready` 可变 503，数据库检查为错误 |
| 配置了 Redis，但连接暂时失败 | 核心就绪检查可变 503，响应中有 `checks.redis`，设备可能需要重新取得租约 |
| 配置了 MQ 而 MQ 暂时离线，其他依赖正常 | Go 的 `ready` 可以是 200。`async_jobs` 仍可能积压，查作业状态和最后错误来判断缩图进度 |
| 手机所选工作电脑关机，核心依赖健康 | `ready` 可以是 200。针对 `conn_work` 的实时请求还要单独核实设备在线 |

实际断依赖测试分别切断测试进程通向 MySQL、Redis 的连接，然后从 HTTP 读取 `live`、`ready`，再恢复连接观察由 503 回到 200。MQ 故障的已有测试另行检查“Broker 断开而核心 ready 仍 200”。[核心依赖故障测试](../../internal/server/quality_integration_test.go#L174) · [MQ 断开时的断言](../../internal/server/async_integration_test.go#L29)

### 8.3 停机、排查和恢复，各保留哪份证据？

- **停机。** Go 收到退出信号后执行 `BeginDrain()`，标记正在排空、通知后台停止并关闭客户端订阅和设备通道。HTTP 服务器另有最多 20 秒的关闭等待。已发出的 RPC 因连接断开而返回时，是否已执行仍应按具体业务回执核实。现有测试刻意留一个 Shell RPC 等回包，排空后调用方收到 `ErrOffline`。[排空的顺序](../../internal/server/server.go#L195) · [HTTP 停机时限](../../cmd/agents-server/main.go#L92) · [等待者被释放的断言](../../internal/server/quality_integration_test.go#L262)
- **定位一次请求。** 手机可从 HTTP 响应头拿 `X-Request-ID`。Go 把这个请求号带入上下文，RPC 日志另带 `rpcId`、方法、设备、会话、耗时和结果。比如排查“看 README 很慢”，可以先找该 HTTP，再找同一请求号下的 `fs.readText`，判断等待是否主要落在设备调用。持续观察总体超时或压力时看管理员指标。[HTTP 请求号](../../internal/server/diagnostics.go#L100) · [RPC 日志字段](../../internal/server/diagnostics.go#L75)
- **备份。** 一致的快照要覆盖同一时点的数据库和附件目录，另行妥善保存原应用密钥。多副本有多个写入者，要协调暂停。若也要恢复设备的同步位置等资料，应保存对应 Connector 的持久状态。仓库快照脚本的基础文件是 `mysql.sql`、`schema.txt`、`files.tar`，可选增加 Connector、DSH 状态归档。恢复先核对摘要和 schema，在独立目标恢复，然后用老账号打开一份旧附件来验证。数据库里只有文件名却没有字节的备份，过不了这最后一步。[快照清单](../../scripts/lab/snapshots.py#L11) · [备份和恢复实现](../../scripts/lab/snapshots.py#L139) · [备份命令与文件实际内容](../../deploy/data-maintenance.sh#L13)

<a id="exercises"></a>

## 9. 把六课串起来，手机上传后断网该怎样恢复？

回到开头。假设第一轮已开始，手机最后完整应用的会话游标是 `seq:40`。它提交第二条消息 `msg_win`、选择自动排队。请先遮住最右列，根据已有证据判断，再对照答案。

| 时刻 | 已观察到的证据 | 可以下的结论和接下来的动作 |
| --- | --- | --- |
| ① 截图上传返回 | `attachments[0].fileId = file_pic` | 截图已在本会话登记。没有发送第二句话也可以拿到这个响应 |
| ② 发送第二句 | `result.delivery = "queued"` | 第二句在会话队列中。看 `GET /sessions/sess_readme/runtime/queue` 可确认位置 |
| ③ 手机断网 | 页面失去 WebSocket，B 与工作电脑连接仍然有效 | 第一轮可以继续。设备仍可上报，Go 仍可持久化。手机断网本身没有发出“停止回合” |
| ④ 第一轮正常结束 | 设备空闲、可发送、队列未暂停、队首仍是这条 | Go 的会话 worker 可以取得发送资格，用 `msg_win` 派发第二句。若第一轮发生失败且有队列，源码还有暂停队列的分支 |
| ⑤ 同时后台处理图片 | 若启用 MQ，缩图作业可能仍 `pending`，也可能已经 `done` | 看作业号或 512 档缓存判断。文字在排队时缩图可以先完成。缩图积压时 Agent 也可以先处理原图 |
| ⑥ 手机回来 | 还留有 `seq:40`、`msg_win` | 申请会话订阅新票，重新订阅。用最后已应用的游标补历史，用消息 ID 查原发送，用队列查是否仍待发，各自回答不同问题 |

[队列回执](../../internal/server/queue.go#L592) · [回合失败时的队列分支](../../internal/server/queue_worker.go#L233) · [会话恢复入口](../../internal/server/streams.go#L396)

**重连时最容易漏的一步。** 假设新连接握手告诉手机 `eventCursor="seq:55"`，手机实际显示还停在 40。此时用 `GET /api/v2/sessions/sess_readme/events?after=seq:40`。若先把本地游标直接改成 55，再请求 55 之后的变化，空窗期就漏掉了。页面可先缓存重连期间的新帧，等补读与合并完成再推进游标。若返回 `snapshotRequired: true`，重新读 `/sessions/sess_readme/snapshot` 建立基线。想知道当前轮是否仍在执行，则再看 `/sessions/sess_readme/runtime/state`。想判断刚才那次发送是否已送出，保留 `msg_win` 与同一正文、附件来核对。相同文字配一个新 ID 会构成另一笔发送。[握手游标](../../internal/server/streams.go#L496) · [补读与快照条件](../../internal/server/streams.go#L329) · [按原消息 ID 核对](../../internal/server/queue.go#L224) · [第三课的页面缓冲示例](03-message-reliability-and-recovery.md)

### 三道可以用现有测试回答的小实验

**A．两台 Go 能否共用一条设备连接？** 打开下面的测试片段，先找出哪一行换成了另一个 Go 处理请求。

```go
a, b := makeInstance(), makeInstance()
owner := a.signup(t, "redis-owner@example.org").AccessToken
dev := a.enroll(t, owner)
settings := make(chan bool, 5)
peer := startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
    if req.Method == "connector.deviceSettings.apply" {
        value, _ := objectValue(req.Params["settings"])["confirmQuitOnShutdown"].(bool)
        settings <- value
    }
    return map[string]any{}
})
// ……中间处理见源码
reply := b.json("PATCH", "/connectors/"+dev.id+"/device-settings", owner, map[string]any{"confirmQuitOnShutdown": true})
reply.expect(t, 200, nil)
if !bytes.Contains(reply.body, []byte(`"delivered":true`)) {
    t.Fatalf("cross-instance RPC: %s", reply.body)
}
```

[两个实例与跨实例结果的断言](../../internal/server/workflows_integration_test.go#L391)

`a, b := makeInstance(), makeInstance()` 创建两份 Go。设备连接建在 `a` 上，`b.json("PATCH", ...)` 才是把手机请求交给另一份 Go 的那行。测试除了检查 HTTP 200 和 `delivered:true`，还从假的设备接收队列中取出了真正到达的设置值。用它来回答“调用跨过副本了”的证据，比单看 200 多了一端。测试中 A/B 的方向恰好与本课故事相反，原理相同。[核对设备确实收到设置](../../internal/server/workflows_integration_test.go#L407)

**B．如果两次收到同一条 Goal 暂停，有几次设备调用？**

```go
request := map[string]any{"operationId": "goal-pause", "action": "pause", "expectedRevision": 2}
a.json("POST", goalAPI, owner, request).expect(t, 200, nil)
a.json("POST", goalAPI, owner, request).expect(t, 200, nil)
if goals.Load() != 1 {
    t.Fatal("goal operation was repeated")
}
```

[同一目标操作提交两次](../../internal/server/workflows_integration_test.go#L298)

两行 HTTP 都返回 200。`goals.Load()` 却必须等于 1。它读取的是测试设备处理 `session.goal.execute` 时增加的计数。前两行说明客户端都拿到了回应，最后的断言才说明设备只接到了一个执行请求。[计数器在哪里增加](../../internal/server/workflows_integration_test.go#L227)

**C．能否把“看到缩图”作为后台作业已完成的测试？** 仓库的 MQ 集成测试把通往消息服务的连接切断，上传一张 640×320 PNG，当场请求缩图并得到 512×256。之后人为让原图暂不可用，允许消费者重试，观察作业 `dead`。恢复原图、重放同一作业，再确认 `done`，逐字节比较后台 PNG 与先前现场生成的 PNG。前半段验证界面当时能显示，后半段验证后台确实完成并得到相同图像。[现场缩图断言](../../internal/server/async_integration_test.go#L157) · [三次失败、重放与逐字节比较](../../internal/server/async_integration_test.go#L175)

<a id="interview"></a>

## 10. 面试重点与参考回答

| 面试问题 | 可以怎样回答 |
| --- | --- |
| **1．手机 HTTP 和设备 WebSocket 落在不同 Go 副本，怎么通信？** | 设备连接所属副本用 Redis 登记租约。接 HTTP 的副本从租约找到所有者，把 RPC 和关联 ID 发布到对方频道。所有者用本机 WebSocket 联系设备，再回给等待者。具体的网络连接只在所属 Go 进程中。 |
| **2．为什么租约里既有实例名又有随机值？** | 实例名用于找到该发往哪个副本，随机值区分同一副本的前后两次连接。续约、释放和采纳回复时都要比较这次的 token，旧连接无法替新连接续约或认领它的回复。 |
| **3．系统有几种“队列”？RabbitMQ 离线后，哪类工作会积压？** | 会话队列在 `queued_messages` 里保存正文、附件引用和顺序，Go 检查设备空闲后送给 Agent。可选 MQ 投递 `async_jobs` 的 ID，用于用量汇总和缩图。已配置 MQ 但暂时失联时，异步作业可积压，已登记的 Agent 消息有自己的派发路径。 |
| **4．为什么引入 outbox？直接先写库再发消息会怎样？** | 如果业务写完、还没记下要投递什么，进程就崩了，后继进程可能不知道还有工作。把附件元数据与待发布作业写进一个 MySQL 事务，提交后就有可恢复的工作清单。 |
| **5．一次投递是否等于一次统计加一？** | 投递可以重复。消费者锁作业行，只处理 `sent`。统计加一和作业 `done` 一起提交后才 ACK。再次处理同一 ID 时跳过业务写入。回答时说明这保证的是数据库里这一次效果，网络可以传过多次。 |
| **6．服务器能立即显示一个附件，能推断工作电脑也拿到了吗？** | 查附件元数据和原始字节只能说明服务端保存了它。要证明设备拿到，继续查会话绑定、设备下载结果以及 Connector 的本地写入。要证明模型完成分析，还要看该轮后续结果。 |
| **7．Shell、终端和 Agent 都能处理 README，选哪个？** | 已知具体命令并只等一次结果，用 Shell。长任务可凭 `taskId` 查询。需要连续输入、调整窗口、回放输出，用 `terminalId` 的终端流。希望模型自行阅读、选择工具并总结，用会话消息与 Timeline。 |
| **8．如何避免用户在旧页面批准另一版计划？** | 确认会话可控，校验提供的视图版本，再匹配开放审阅的 `reviewId`、`planId`、文档版本、摘要和控制时期。设备对已有操作还可按 `operationId` 查结局。给一句“我同意”不足以绑定这些事实。 |
| **9．模型渠道切换为什么要有 `desired` 和 `actual`？** | 用户保存要求与工作电脑实际应用之间隔着网络和启动过程。保留两者可表达离线待办、正在核验、已生效或还原。活动目标实例还要读回 `runtime.config`，核对运行标识与预期字段。 |
| **10．给你“服务器健康但截图处理没动”的现象，你先查哪里？** | 先问健康指的是 `live` 还是 `ready`。核心 `ready` 检查不含 RabbitMQ。查 `async_jobs` 的状态、`available_at`、`last_error` 和原件是否能从共享目录打开，再看消费者与消息服务。 |
| **11．为什么有人能打开聊天，却打不开交互终端？** | 聊天历史可从 MySQL 读。普通实时 RPC 可以跨 Redis 找设备。终端还需要正确的设备连接、终端绑定和本机 relay。查手机终端流与设备 relay 回连是否到了创建 relay 的同一副本。 |
| **12．手机断线回来手里有 `msg_win`、`seq:40` 和用过的票，分别怎么处理？** | 拿新票重建订阅。用 `seq:40` 补漏看的历史。用 `msg_win` 和原请求核对那次发送。是否仍待发查会话队列，是否真的执行完成看回合终态。每个编号只回答它关联的问题。 |

### 本课的验证范围与复核入口

- **Go 已有测试。** 本次使用独立临时 MySQL、Redis，下列命令选中的 9 项全部实际执行并通过。覆盖双副本转发和一次性票、过期租约、核心依赖断开与恢复、停机释放 RPC、会话排队与回执丢失、文件和终端、附件和分享、计划与目标版本、模型切换与还原。集成测试使用受控设备模拟协议，不调用真实模型。[跨副本测试](../../internal/server/workflows_integration_test.go#L371) · [过期租约测试](../../internal/devicechannel/redis_test.go#L12) · [设备工作区和模型切换测试](../../internal/server/workspace_integration_test.go#L18)
- **作业的数据库效果。** 另用临时 Go 实验调用本仓库实际的登记、投递和消费函数，模拟发布失败后，MySQL 里的作业仍为 `pending`。重复处理同一统计作业只计一次。重复处理同一图片作业后，缓存中有 512×256 的 PNG。这个实验替换了发送给消息服务的回调。本次只验证了 Compose 配置，未启动整套容器，也未运行真实 RabbitMQ 的重启测试。该测试的源码与项目已有的独立实验记录可另外对照。[原有 MQ 测试](../../internal/server/async_integration_test.go#L20) · [项目已记录的真实 Broker 实验](../backend/e01-e02.md)
- **设备侧。** 冻结版 Connector 的后台 Shell 测试通过。另一项文件与同步 Shell 的组合测试在 Windows 首个文件断言处失败，原因是测试用文本模式写 `hello\n`，实际文件是 CRLF 共 7 字节，断言预期 LF 共 6 字节，该组合用例在此停止。随后用明确的 LF、CRLF 字节调用 `FileOps.read_text`，验证了第 3 节的结果，也独立运行了第 5 节的 Windows 同步 Shell 示例 `echo OK`。[组合测试的写入与长度断言](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/tests/test_connector_runtime.py#L2994) · [后台 Shell 测试](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/tests/test_connector_runtime.py#L3431)

已经准备好**独立测试用** MySQL 和 Redis 的读者，可以在 Go 仓库根目录运行下面这段 PowerShell 复核这 9 项。测试读取 `AA_TEST_MYSQL_DSN` 和 `AA_TEST_REDIS_URL`，会在指定 MySQL 中创建并清理临时库。缺少依赖时相关用例会 `SKIP`。看输出中的每一行 `PASS` 或 `SKIP`。

```powershell
$cases = @(
    'TestRedisExpiredOwnerCannotRenewOrRoute'
    'TestRedisTwoServersShareLeaseRPCAndTickets'
    'TestDependenciesDisconnectAndRecover'
    'TestDrainUnblocksPendingRPC'
    'TestMySQLQueueAndUnknownDelivery'
    'TestMySQLShellTerminalAndFileTransfer'
    'TestMySQLAttachmentPreviewShareAndAdministration'
    'TestMySQLPreparedCreationAndPlanRevisions'
    'TestMySQLModelSwitchAndRollback'
)
$pattern = '^(' + ($cases -join '|') + ')$'
go test ./internal/devicechannel ./internal/server -run $pattern -count=1 -v
```

**合上教程做最后一次复述。** 从手机点发送讲到掉线重连，依次指出谁保管 `file_pic` 原图，谁保存 `msg_win`，哪个 Go 真正把 RPC 写给电脑，谁生成 512 档 PNG，以及手机为什么从 `seq:40` 开始补读。能把这五处放回同一张图，就能把第一课的一次点击一直讲到第六课的跨副本部署。
