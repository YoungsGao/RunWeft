# 第四课 · 设备连接与控制权限

你已经在手机上看见工作电脑 `conn_work`，设备旁边也亮着“在线”，点进昨天的会话 `sess_readme` 却发不了消息。**这个现象完全可能是正确的。** 在线说明 Go 当前找得到设备连接；发送还要求账号拥有会话、会话允许远程操作、当前 Runtime 能接受这个动作。

本课用一个例子贯穿：小林把工作电脑配到自己的账号，在手机上接管已有会话，发送“读 README”。电脑随后断网又重连。示例里的 `conn_work`、`sess_readme`、`rti_work` 是为了手算起的名字。路由均省略公共前缀 `/api/v2`。代码框摘自所链接的源码，跨段节选用注释标出。

## 1. 三个“可以”分别由谁决定？

| 具体问题 | 谁判断，依据是什么 | 哪种情况下答案仍然是“否” |
| --- | --- | --- |
| Go 可以把请求送到这台电脑吗？ | Connector 用设备凭据建立连接；Go 在 Hub 中查该设备的当前连接 | 数据库有设备记录，但电脑已关机 |
| 小林可以从手机给这段会话发消息吗？ | Go 核对登录用户、会话归属、接管状态和当前动作能力 | 电脑在线，用户能读历史，但这段会话还没接管 |
| Codex 可以执行它选中的具体命令吗？ | 设备上的执行环境按其权限策略处理，必要时发起第二课的工具审批 | 发送已被接受，工具仍要等用户决定 |

手机与 Go 之间还有一条用订阅票据查看会话的 WebSocket，第三课用它恢复页面。**本课的设备 WebSocket 是电脑上的 Connector 主动连向 Go 的另一条连接**。手机关闭页面时，电脑的那条连接可以继续工作。

## 2. 第一次配对：为什么既有六位码，又有 pairingId？

小林在工作电脑上启动 Connector，在手机上登录自己的账号。Go 暴露了三个不同的入口。先看路由，找出哪一步必须有登录用户。

```go
v.POST("/pairing/start", issuanceRate, s.pairingStart)
v.POST("/pairing/claim", s.requireUser, pairingRate, s.pairingClaim)
v.POST("/pairing/poll", s.pairingPoll)
```

[配对的三个入口](../../internal/server/server.go#L272)


`s.requireUser` 位于 `claim` 的处理函数之前。它的意思是“先认出这是谁的账号，才执行认领”。`start` 由电脑发起，`poll` 也由发起的电脑调用。三个请求可以分别读成“给我一组配对信息”“我要把这台电脑绑定到我的账号”“我来领取配置”。

### 2.1 电脑发起配对，得到两个值

```go
code := fmt.Sprintf("%06d", number.Int64())
p := pairing{ID: randomToken("pair_", 24), Code: &code, Status: "pending", ServerURL: input.ServerURL,
    ExpiresAt: clock().Add(time.Duration(input.TTL) * time.Second)}
// ……中间代码省略
c.JSON(200, gin.H{"pairingId": p.ID, "code": code, "expiresAt": iso(p.ExpiresAt), "serverTime": nowISO()})
return
```

[Go 怎样生成并返回两个编号](../../internal/server/pairing.go#L69)


- `number` 是前面生成的小于一百万的随机整数。`fmt.Sprintf("%06d", ...)` 把它显示成六位数字。例如 5821 会显示为 `005821`。这个 `code` 方便人在手机上输入。
- `p.ID` 是另行生成的随机 `pairingId`。电脑记住它，稍后用来领取这次配对的结果。`code` 和 `pairingId` 各自生成，不能从六位码算出领取编号。
- `pending` 表示尚待认领。默认有效期 600 秒，`ExpiresAt` 保存到期时刻。`c.JSON` 把两个值和到期时间返回给发起方。此刻还没有创建通往电脑的长连接。[随机数和有效期](../../internal/server/pairing.go#L45)

### 2.2 手机填短码，Go 把账号和设备绑定起来

```go
owner := caller(c).ID
err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
    var p pairing
    if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&p, "code = ?", input.Code).Error; err != nil {
        return err
    }
    if p.Status != "pending" || !p.ExpiresAt.After(clock()) {
        return errPairingState
    }
    token := input.Token
    if input.ConnectorID == "" {
        d, token = newDevice(owner, randomToken("conn_", 12), input.Name, "cli", nil)
        if err := tx.Create(&d).Error; err != nil {
            return err
        }
```

[认领时锁住配对记录并创建新设备](../../internal/server/pairing.go#L115)


1. `owner := caller(c).ID` 取的是 Go 通过用户认证得到的小林的账号 ID。用户无需在配对表单里填写“把电脑归给谁”。
2. `Take(&p, "code = ?", input.Code)` 按输入的六位码查数据库，`&p` 让查询结果填入变量 `p`。`Strength: "UPDATE"` 表示在事务里锁这条记录。如果两部手机同时提交，后一个事务要等前一个结束，再看最新状态。
3. `p.Status != "pending" || !p.ExpiresAt.After(clock())`：已经被认领，**或者**有效期已到，任一成立就退出。这样同一张配对记录只能从待认领状态成功走一次。
4. 这是新设备分支。`newDevice(owner, ...)` 创建属于小林的设备，同时生成长期设备令牌。`tx.Create(&d)` 把设备记录写进数据库。若用户认领的是已有设备，另一分支要求设备 ID 与长期令牌成对出现，还要核对设备归属和令牌摘要。[复用已有设备的条件](../../internal/server/pairing.go#L110)

```go
func newDevice(userID, id, name, kind string, installation *string) (device, string) {
    token := randomToken("cxt_", 32)
    now := clock()
    return device{ID: id, UserID: userID, Name: name, Kind: kind, InstallationID: installation,
        CreatedAt: now, UpdatedAt: now, TokenHash: digest(token), Preferences: []byte("{}")}, token
}
```

[设备表保存哪些字段](../../internal/server/devices.go#L50)

```go
// The ID and device bind the encrypted value to these exact rows.
sealed := box.Seal(nil, nil, []byte(token), []byte(p.ID+":"+d.ID))
return tx.Model(&p).Updates(map[string]any{"status": "claimed", "server_url": p.ServerURL,
    "connector_id": d.ID, "sealed_token": sealed}).Error
```

[配对记录如何暂存一次交付所需的配置](../../internal/server/pairing.go#L149)


`newDevice` 返回两个值：一份包含 `TokenHash` 的设备记录，以及这次交付给 Connector 的原始令牌。日后核验时只需比较摘要；但本次配对稍后还要把原始令牌交给电脑，所以 `box.Seal` 将它加密，暂存在配对记录的 `sealed_token` 中。`p.ID+":"+d.ID` 把这份密文与指定配对和设备相关联。写入 `claimed` 表示账号已认领，电脑可以领取。

### 2.3 电脑领取配置，为什么只能拿一次？

```go
err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
    if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&p, "id = ?", input.ID).Error; err != nil {
        return err
    }
    if p.Status != "consumed" && !p.ExpiresAt.After(clock()) {
        p.Status = "expired"
        return tx.Model(&p).Updates(map[string]any{"status": "expired", "sealed_token": nil}).Error
    }
    if p.Status != "claimed" {
        return nil
    }
// ……中间代码省略
    config = gin.H{"serverUrl": *p.ServerURL, "connectorId": *p.ConnectorID, "connectorToken": string(token)}
    return tx.Model(&p).Updates(map[string]any{"status": "consumed", "sealed_token": nil}).Error
})
```

[poll 怎样把 claimed 变成 consumed](../../internal/server/pairing.go#L183)


用时间顺序读。电脑每次 `poll` 都凭 `pairingId` 查并锁住同一行。尚未认领时，`p.Status != "claimed"` 为真，事务正常返回，但没有配置。若已经到期，代码清除暂存密文并记为 `expired`。轮到有效的 `claimed` 时，中间的源码解密并复查当前设备及令牌摘要，最终准备 `serverUrl`、`connectorId` 和 `connectorToken`，并在同一事务把行改成 `consumed`、清掉密文。

**一个容易读错的返回值。** 首次成功领取时，HTTP 正文是 `status: "claimed"` 并带 `config`，数据库已经是 `consumed`。第二次再来只得到 `consumed` 和空配置。原因在响应代码里：

```go
default:
    status := p.Status
    if config != nil {
        status = "claimed"
    }
    c.JSON(200, gin.H{"status": status, "config": config, "expiresAt": iso(p.ExpiresAt)})
```

[数据库状态与成功领取的 HTTP 应答](../../internal/server/pairing.go#L225)


如果电脑恰好在事务提交后漏收这个一次性配置，反复轮询无法再领到原密文。需重新发起配对。此时即使手机设备列表里已经看得到这台电脑，也只能确认账号绑定已经建立。

> 项目还有另一条入口：已登录客户端可调用 `POST /connectors` 直接注册设备。传入同一账号下相同的有效 `installationId` 重试时，可以复用设备 ID 并重新发放长期令牌。读这一分支时注意它与一次性配对领取的重试行为不同。[直接注册与重复安装标识](../../internal/server/devices.go#L129)

## 3. 已配对的设备怎样变成“在线”？

### 3.1 电脑先用长期凭据换短期设备票据

Python 端的这行请求头，恰好对应 Go 端的解析代码。下列两个片段是电脑与后端的一问一答。

```python
response = await client.post(
    api_v2_url(self._config.server_url, "/connector/auth"),
    headers={
        "Authorization": f"Connector {self._config.connector_id}:{self._config.connector_token}",
    },
)
```

`self._config` 是电脑已领取并保存的配置。`f"..."` 将其中的设备 ID 和长期令牌填进请求头；`await` 等待的是本次 HTTP 认证响应。成功后，客户端从响应读取 `accessToken` 和 `expiresIn`。[Connector 的认证请求](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/auth.py#L48)

```go
    id, token, ok := strings.Cut(credential, ":")
    if !ok {
        fail(c, 401, "invalid connector credential format")
        return
    }
    var d device
    err := activeDevice(s.db.WithContext(c.Request.Context()), id).Select("id", "token_hash").Take(&d).Error
    if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && !equal(d.TokenHash, digest(token))) {
        fail(c, 401, "invalid connector credential")
        return
    }
// ……中间代码省略
    expires := strconv.FormatInt(clock().Add(connectorTTL).Unix(), 10)
    token = id + "." + expires + "." + s.connectorSignature(id, expires, d.TokenHash)
    c.JSON(200, gin.H{"accessToken": token, "expiresIn": int(connectorTTL.Seconds())})
}
```

[Go 校验长期凭据并签发短期票据](../../internal/server/ingress.go#L37)


此前 `CutPrefix` 去掉了 `Connector ` 前缀。`strings.Cut` 按冒号把剩余内容拆成 `id` 和 `token`。Go 找仍有效的设备，把收到的令牌算摘要，与库里的 `TokenHash` 比较；找不到设备或摘要不符返回 401。核验成功，签出由**设备 ID、到期时间和签名**组成的访问令牌，本项目有效期为 15 分钟。签名计算使用了设备当前的长期令牌摘要，稍后撤销凭据时会用到这个细节。[签名与有效期](../../internal/server/ingress.go#L19)

### 3.2 Connector 主动连 Go，Go 再核对一次身份

```python
access_token = await self.ensure_access_token(force=True)
websocket_url = build_ws_url(
    self.config.server_url, api_v2_path("/connector/ws")
)
```

这次连接使用的头是 `Authorization: Bearer <短期设备票据>`。进入 `async with websockets.connect(...) as ws` 后，Connector 保存 `ws`，安排后台读取 Go 指令、发心跳和重新同步 Runtime 的任务。因此手机和电脑不必互相知道网络地址，它们各自连向 Go。[连接和后台任务](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/client.py#L268)

```go
expiration, err := strconv.ParseInt(token.expires, 10, 64)
if token.id == "" || err != nil || expiration <= clock().Unix() {
    return d, errAccess
}
err = s.db.WithContext(ctx).Table("devices").Select("devices.id", "devices.token_hash").
    Joins("JOIN users ON users.id = devices.user_id").
    Where("devices.id = ? AND devices.deleted_at IS NULL AND users.disabled = FALSE", token.id).Take(&d).Error
if errors.Is(err, gorm.ErrRecordNotFound) {
    return d, errAccess
}
if err != nil {
    return d, err
}
if !equal(token.signature, s.connectorSignature(d.ID, token.expires, d.TokenHash)) {
    return d, errAccess
}
return d, nil
```

[后端怎样验证设备短期票据](../../internal/server/ingress.go#L74)


把它分三层读。先检查时间戳是否合法、是否已到期。再把设备表和用户表关联起来：设备要存在且未删除，账号也要启用。最后用**当前**设备记录重算签名并比较。设备短期票据和手机用户访问令牌虽然都可能放在 `Bearer` 请求头里，验证入口和能做的事各自不同。

```go
socket, err := s.upgrade(c, false)
if err != nil {
    unlock()
    return
}
peer, err := s.hub.Attach(d.ID, socket)
if err != nil {
// ……中间代码省略
ctx, cancel = context.WithTimeout(c.Request.Context(), 5*time.Second)
_, err = s.authenticateConnector(ctx, token)
if err == nil {
    values := map[string]any{"last_seen_at": clock()}
// ……中间代码省略
if err == nil {
    err = s.db.WithContext(ctx).Model(&runtimeInstance{}).Where("connector_id = ? AND active = TRUE", d.ID).
        UpdateColumns(map[string]any{"status": "unknown", "phase": nil, "status_error": nil, "updated_at": clock()}).Error
}
cancel()
unlock()
if err != nil {
    s.hub.Detach(d.ID, peer)
    return
}
s.serveConnector(c.Request.Context(), d.ID, peer)
```

[升级连接、登记 Peer、开始服务](../../internal/server/ingress.go#L259)


`socket` 是升级成功的 WebSocket；`peer` 是 Go 给**这一次连接**建立的管理对象。`Attach(d.ID, socket)` 尝试将它登记到 Hub。返回成功后 Go 再验一次设备身份、更新最近出现时间，并把该设备已激活 Runtime 的状态重置为 `unknown`，等重新同步。后续校验失败会 `Detach`；成功才进入 `serveConnector`。本机的 `deviceLock` 协调握手与凭据变更，短期票据在握手入口校验。代码没有把 15 分钟设为已建立连接的固定寿命。[握手全流程](../../internal/server/ingress.go#L237)

**所以配对完成、设备在线、Runtime 可用是三个时刻。** 设备列表显示在线的依据可以在这里直接看到：

```go
func (s *Server) present(d device) deviceView {
    status := "offline"
    if s.hub.Online(d.ID) {
        status = "online"
    }
    return deviceView{d.ID, d.UserID, d.Name, d.Kind, d.DeviceOS, status, optionalISO(d.LastSeenAt), iso(d.CreatedAt), iso(d.UpdatedAt)}
```

[设备列表的在线标记](../../internal/server/devices.go#L57)


`hub.Online(d.ID)` 最终检查当前是否有有效 Peer。数据库保存的 `LastSeenAt` 也会展示，表示最近出现的时间。昨晚见过这台电脑不足以说明早上还连着。

## 4. 手机点发送，Go 在哪几行检查控制权限？【本课重点】

假设小林已配对，电脑在线，`sess_readme` 有历史可读，但尚未开启接管。现在点击“读 README”。同一次请求依次经过以下几处代码。

### 4.1 第一关：这是谁的账号？这段会话属于谁？

```go
g := api.Group("/sessions", s.requireUser)
// ……中间代码省略
g.POST("/:session/takeover", s.sessionTakeover(true))
g.DELETE("/:session/takeover", s.sessionTakeover(false))
g.GET("/:session/timeline", s.sessionTimeline)
g.GET("/:session/snapshot", s.sessionSnapshot)
```

[会话操作共用用户认证](../../internal/server/sessions.go#L78)

```go
u, err := lookupUserToken(s.db.WithContext(c.Request.Context()), token, "access")
switch {
case errors.Is(err, gorm.ErrRecordNotFound):
    fail(c, 401, "invalid user access token")
case err != nil:
    s.databaseError(c, err)
case u.Disabled:
    fail(c, 403, "account disabled")
default:
    c.Set("user", u)
    c.Next()
}
```

[认证成功后怎样保存当前用户](../../internal/server/auth.go#L176)


`Group("/sessions", s.requireUser)` 意味着这个路由组先执行认证。中间件从用户访问令牌查出 `u`；令牌无效返回 401，账号禁用返回 403。成功后 `c.Set("user", u)` 把用户放进请求上下文，`c.Next()` 才将请求交给后续处理。后面的 `caller(c).ID` 就来自这里。

```go
func ownedSessions(db *gorm.DB, owner string) *gorm.DB {
    return db.Model(&session{}).Where("sessions.user_id = ? AND EXISTS (SELECT 1 FROM devices WHERE devices.id = sessions.connector_id AND devices.deleted_at IS NULL)", owner)
}

func (s *Server) loadSession(c *gin.Context) (session, bool) {
    var row session
    err := ownedSessions(s.db.WithContext(c.Request.Context()), caller(c).ID).Where("sessions.id = ?", c.Param("session")).Take(&row).Error
    return row, s.resourceResult(c, err, "session")
}
```

[按当前用户和 URL 中的会话编号查找](../../internal/server/sessions.go#L104)


`Where("sessions.user_id = ?", owner)` 的条件嵌在较长的 SQL 里；它还要求关联设备未删除。`loadSession` 紧接着再加 `sessions.id = ?`。把两个值代入，相当于查“小林账号下、编号为 `sess_readme`、关联设备仍有效的会话”。如果小周登录自己的账号，即使带同一个会话编号，也查不到这行；`resourceResult` 将未找到映射为 404。[资源查询的返回值](../../internal/server/sessions.go#L114)

从反方向也能验证归属。小林名下有两台电脑，A 上报一条 Timeline 说它属于电脑 B 的会话，Go 会怎样？摄取端从认证结果取得设备身份，解析目标会话时有如下判断：

```go
if row.ConnectorID != connector || (i.Runtime != "" && i.Runtime != row.RuntimeType) ||
    (i.RuntimeType != "" && i.RuntimeType != row.RuntimeType) || (i.RuntimeID != "" && i.RuntimeID != row.RuntimeID) ||
    (i.ExternalID != "" && row.ExternalSessionID != nil && i.ExternalID != *row.ExternalSessionID) {
    return row, errSessionBinding
}
```

当 `row.ConnectorID` 是 B，而已认证的 `connector` 是 A，第一个条件就成立。能认证为 A，仅能说明请求来自 A。设备上报和手机控制两个方向，都需要把发送者与目标资源关联起来。[设备上报的会话绑定检查](../../internal/server/session_ingest.go#L39)

### 4.2 第二关：允许通过手机写入这一段会话吗？

```go
row, ok := s.loadSession(c)
if !ok {
    return
}
if err := queuePolicy(row); err != nil {
    s.operationError(c, err, "session")
    return
}
```

[发送入口在哪里停下](../../internal/server/queue.go#L211)

```go
func queuePolicy(row session) error {
    if !row.Takeover {
        return problem(409, "", "session is read-only until takeover is enabled")
    }
    if row.ArchivedAt != nil || row.SourceAvailability != "available" {
        return problem(409, "session_source_unavailable", "session is archived or its source is unavailable")
    }
    return nil
}
```

[读懂未接管与来源不可用两个分支](../../internal/server/queue.go#L148)


取到 `row` 后才检查 `queuePolicy(row)`。把 `row.Takeover = false` 代入：`!row.Takeover` 为真，返回 409 和只读原因；调用方写 HTTP 错误并执行 `return`。**这就是“能看历史，设备也在线，但点击发送收到了 409”的一个完整解释。命令还没走到电脑。**

用户开启接管调用 `POST /sessions/{id}/takeover`，关闭用同一路径的 `DELETE`。看它真正改了什么：

```go
func (s *Server) sessionTakeover(enabled bool) gin.HandlerFunc {
    return func(c *gin.Context) {
        row, err := s.mutateSession(c.Request.Context(), caller(c).ID, c.Param("session"), func(_ *gorm.DB, row *session) (map[string]any, error) {
            if row.Takeover == enabled {
                return nil, nil
            }
            return map[string]any{"takeover": enabled}, nil
        })
        if s.resourceResult(c, err, "session") {
            if enabled {
                s.wakeQueue(row.ID)
            }
            c.JSON(200, gin.H{"session": s.presentSession(row)})
```

[接管开关与等待队列](../../internal/server/sessions.go#L405)


`enabled` 由路由传入，POST 对应 `true`，DELETE 对应 `false`。`mutateSession` 带着当前用户与会话编号执行更新。若本来就是目标值，回调返回 `nil, nil`，表示没有字段需要再改；否则写 `takeover`。成功开启还会 `wakeQueue`，让队列重新检查可派发工作。这个开关属于**某段会话**。它不会给小周授予访问权，也没有设置本机文件权限；关闭接管这个处理函数中也没有发出中断当前回合的 RPC。

### 4.3 第三关：当前 Runtime 支持这个动作，而且现在允许调用吗？

```go
peer := s.hub.OnlinePeer(row.ConnectorID)
status, err := s.freshRuntimeStatus(ctx, row, peer)
if err != nil {
    rpcFailure(c, err, "state")
    return
// ……中间代码省略
if !s.requireCapability(c, row, peer, "session.send_message") {
    return
}
s.dispatchTurnHTTP(c, row, peer, input)
```

[直接派发前检查当前连接、状态和能力](../../internal/server/queue.go#L246)


这是新消息走直接发送的路径。`row.ConnectorID` 来自刚查到的会话，`OnlinePeer` 选择它所属设备的连接；`freshRuntimeStatus` 查询当前状态。中间省略的分支会处理忙碌或已有队列的情况。若走直接发送，只有 `requireCapability(..., "session.send_message")` 返回真，才执行 `dispatchTurnHTTP`。页面按钮可能是几秒前画出来的，所以服务端在这一步还会重新向设备查询。

```go
for _, id := range ids {
    src := best[id]
    supported := flag(src, "supported")
    served := sessionCapabilityServed(id)
    available := supported && served && online && row.ArchivedAt == nil && row.SourceAvailability == "available" && flag(src, "available")
    readOnly := id == "session.configuration.read" || id == "session.execution_position.read"
    allowed := (src == nil || flag(src, "allowed")) && (row.Takeover || readOnly)
```

[有效能力的三个布尔值](../../internal/server/runtime_live.go#L390)

```go
func (s *Server) requireCapability(c *gin.Context, row session, peer *devicechannel.Peer, id string) bool {
    raw, err := s.fetchCapabilities(c.Request.Context(), row, peer)
    if err != nil {
        rpcFailure(c, err, "capabilities")
        return false
    }
    for _, entry := range s.effectiveCapabilities(row, raw)["capabilities"].([]map[string]any) {
        if entry["capabilityId"] == id && flag(entry, "supported") && flag(entry, "available") && flag(entry, "allowed") {
            return true
        }
    }
    fail(c, 409, "session capability is unavailable: "+id)
    return false
}
```

[发送接口实际要求哪些条件同时为真](../../internal/server/runtime_live.go#L586)


| 字段 | 用“读 README”来理解 | 源码依据 |
| --- | --- | --- |
| `supported` | Runtime 会不会处理“发消息”这个动作？ | 从匹配的设备能力条目读取 |
| `available` | 现在是否具备执行条件？ | 需要设备在线、服务端实现该能力、会话未归档、来源可用、设备也报告可用等条件 |
| `allowed` | 当前策略允许远程做这个动作吗？ | 综合设备给的允许标记和会话接管开关；代码列出的两种只读能力有单独处理 |

`&&` 表示条件要同时成立。`requireCapability` 先向设备获取能力，然后找 ID 精确匹配且三项都为真的条目。匹配不到就返回 409。构造能力时还会过滤属于其他 Runtime 实例、其他会话的条目。例如同一台电脑有两个 Codex 配置，实例 A 声明的能力不能直接拿来替实例 B 放行。[能力按会话和实例匹配](../../internal/server/runtime_live.go#L357)

**把三关连起来。** 小周请求小林的会话，先在归属检查处返回 404。小林自己的会话未接管，停在 `queuePolicy`。小林已经接管，但当前设备不支持发消息，仍可能停在能力检查。三种情况都表现为“发不了”，需要查看的是三个不同变量。

## 5. 设备重连，为什么只认 connectorId 还不够？【面试重点】

设工作电脑稳定的设备 ID 一直是 `conn_work`。早上的连接叫 `P1`，掉线后建立的新连接叫 `P2`。这两个名字代表 Go 内存里的两个 Peer 对象。

```go
if previous := h.peers[id]; previous != nil {
    if h.redis == nil && previous.live() {
        return nil, ErrDuplicate
    }
    previous.close("connector heartbeat timed out")
}
now := time.Now()
peer := &Peer{socket: socket, pending: make(map[string]chan Message), outbox: make(chan request, maxPending),
    done: make(chan struct{}), lastSeen: now, device: id, lease: lease, redis: h.redis, observe: h.Observe}
// ……中间代码省略
h.peers[id] = peer
delete(h.remote, id)
go peer.write()
```

[单实例登记新连接的条件](../../internal/devicechannel/hub.go#L125)


`h.peers` 是按设备 ID 查当前连接的表。在单 Go 实例、未启用 Redis 时，如果 `P1` 仍活跃，`Attach` 返回 `ErrDuplicate`。设备 WS 入口在升级后会用关闭码 4409 告知接入被拒，不能把它误读成 HTTP 409。如果旧连接已过期，Hub 可以关闭旧连接并把 `h.peers[id]` 改为 `P2`。`live()` 会看连接是否已关闭以及最近活动时间；当前空闲超时为 90 秒。收到有效消息或 Pong 可刷新活动时间。[活性判断与读截止时间](../../internal/devicechannel/hub.go#L271) · [重复连接关闭码的测试](../../internal/server/integration_test.go#L415)

**手算一个容易忽略的时序。** Go 已经把表改成 `P2`，旧 `P1` 的读循环这时才退出，也要清理。如果直接按 `conn_work` 删除，会发生什么？

```go
func (h *Hub) Detach(id string, peer *Peer) {
    h.mu.Lock()
    if h.peers[id] == peer {
        delete(h.peers, id)
    }
    h.mu.Unlock()
    peer.close("connector disconnected")
    if h.redis != nil {
        h.redis.release(id, peer.lease)
    }
}
```

[旧连接退出时为何还要比较 Peer](../../internal/devicechannel/hub.go#L149)


代入 `id = conn_work, peer = P1`。表中值是 `P2`，所以 `h.peers[id] == peer` 为假，跳过删除。接着 `peer.close(...)` 关闭传进来的旧对象 `P1`。这允许旧连接善后，又能保住刚恢复的新连接。`h.mu.Lock()` 保护的是同一进程内这张表，检查和删除要在同一把锁内完成。

**如果晚到的是旧连接的回包呢？** 先分清两个编号。`connectorId` 指电脑；`rpc_…` 指这次调用。每个 Peer 还有自己的 `pending` 表。

```go
receiver := make(chan Message, 1)
p.mu.Lock()
if len(p.pending) >= maxPending {
    p.mu.Unlock()
    return nil, ErrBusy
}
p.pending[id] = receiver
p.mu.Unlock()
defer func() {
    p.mu.Lock()
    delete(p.pending, id)
    p.mu.Unlock()
}()
```

[给一次 RPC 登记等待回包的位置](../../internal/devicechannel/hub.go#L356)

```go
func (p *Peer) Resolve(message Message) {
    p.mu.Lock()
    defer p.mu.Unlock()
    receiver := p.pending[message.ID]
    if receiver != nil {
        select {
        case receiver <- message:
        default: // A duplicate reply races the original result.
        }
    }
}
```

[收到 response 后按哪个键交付](../../internal/devicechannel/hub.go#L326)


`make(chan Message, 1)` 创建能放一份答复的通道。`p.pending[id] = receiver` 表示“这个 RPC 编号的答复送到这里”。`defer` 保证函数返回时移除登记，超时也会清理。`Resolve` 用回包的 `message.ID` 找接收者；找不到就不会交给其他请求。有接收者时用 `select` 非阻塞投递，避免重复回包卡住读循环。订阅进展的 `notification` 在设备入口走另一分支。[设备连接上的帧分流](../../internal/server/ingress.go#L328)

```go
func (s *Server) sessionRPC(ctx context.Context, row session, peer *devicechannel.Peer, method string, params map[string]any) (map[string]any, error) {
    result, err := callPeer(ctx, peer, method, params)
    if err != nil {
        return nil, err
    }
    if !s.hub.Current(row.ConnectorID, peer) {
        return nil, errRuntimeReplaced
    }
    if !bindingOK(row, result) {
        return nil, errRuntimeReply
    }
    return result, nil
}
```

[回包交给会话逻辑前还查什么](../../internal/server/runtime_live.go#L183)


`callPeer` 返回结果后，`Current(row.ConnectorID, peer)` 核对原先派发用的是否仍是有效连接，单机本地路径会比较当前 Peer 身份及活性。再用 `bindingOK` 核对回包**实际提供**的会话、原生会话或 Runtime 标识；字段存在且与原绑定冲突会拒绝。成功才 `return result, nil`。同一份动作答复要同时答对“哪次调用”“哪条连接”“哪个会话”。[连接判断](../../internal/devicechannel/hub.go#L201) · [可选绑定字段如何核对](../../internal/server/runtime_live.go#L168)

**掉线以后，Connector 会一直重试吗？** Python 外层循环每轮运行一次 `run_once()`。如果是暂时的网络错误，执行 `await asyncio.sleep(self._reconnect_delay())` 后再尝试；下一轮重新换短期票并建连。明确的认证错误则走下面的分支：

```python
except ConnectorAuthenticationError as exc:
    logger.error("connector authentication failed; stopping: {}", exc)
    raise
```

`raise` 把当前异常向外抛出。网络恢复可能让普通断线重新接通，已撤销的旧凭据则要先更新。这里重连的是设备的控制通道；第三课中手机漏看的 Timeline 仍然要靠手机自己的游标补读。[Connector 的重连循环](https://github.com/anywhere-labs/Agents-Anywhere/blob/98dd0e6e5ddc1c5d1b35e1aaea6b5d00bdfd7008/connector/connector/server/client.py#L167)

### 进阶：部署两台 Go，为什么还要 Redis 租约？

手机请求落在 Go A，设备 socket 却挂在 Go B。A 查自己的内存表找不到这根 socket。项目用一条有期限的 Redis 记录表示“现在由 B 的哪一次连接负责这台设备”。

```go
func (r *Redis) acquire(id string) (string, error) {
    ctx, cancel := context.WithTimeout(r.ctx, 2*time.Second)
    defer cancel()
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

[为什么租约值要有实例名和一次性标识](../../internal/devicechannel/redis.go#L170)


`SetNX` 只在键不存在时取得租约；`leaseTTL` 让崩溃实例留下的记录能过期。值形如 `实例名|本次随机标识`，就算同一实例重连，两代的值也不同。成功后定期续约；续约或释放都要求 Redis 中的值仍等于本代值。Go A 可以把 RPC 转发给持有租约的 B。旧持有者恢复时不能用旧值续上、删除或冒充新一代租约。这里协调的是**设备连接归属**；第 4 节的账号归属和接管检查仍要做。[比较后续约和释放](../../internal/devicechannel/redis.go#L16) · [跨实例调用检查租约](../../internal/devicechannel/redis.go#L244)

## 6. 关闭接管、撤销凭据、删除设备，结果有什么区别？

| 用户动作 | 改什么 | 下一次会看到什么 |
| --- | --- | --- |
| 关闭这段会话的接管 | 会话的 `takeover` 改为假 | 设备仍可在线，已有历史可读；发送不能通过接管检查 |
| 撤销设备凭据 | 设备保留，换新的长期令牌摘要，事务提交后断开连接 | 旧配置不能再换新票；旧短期票据也无法通过使用当前摘要的签名校验 |
| 删除设备 | 再写 `deleted_at` 并断开连接 | 设备从有效设备查询中排除；依赖有效设备的会话归属查询也查不到这些会话 |

```go
token := randomToken("cxt_", 32)
now := clock()
columns := map[string]any{"token_hash": digest(token), "updated_at": now}
reason := "connector token revoked"
if remove {
    columns["deleted_at"] = now
    reason = "connector deleted"
}
// ……中间代码省略
err := db.Transaction(func(tx *gorm.DB) error {
    result := ownedDevice(tx, id, owner).Model(&device{}).UpdateColumns(columns)
    if result.Error != nil {
        return result.Error
    }
    if result.RowsAffected == 0 {
        return gorm.ErrRecordNotFound
    }
// ……中间代码省略
if err == nil {
    s.hub.Disconnect(id, reason)
}
return d, token, err
```

[先改凭据，再断连接](../../internal/server/devices.go#L185)


跟着 `token` 读：先生成新值，将摘要加入 `columns`；`remove` 为真时再加删除时间。事务里 `ownedDevice(tx, id, owner)` 把更新限制在当前用户仍有效的设备。更新成功提交后才调用 `Disconnect`。所以轮换凭据要同时处理三个入口：阻止旧长期凭据再换票、让已签发的旧票失去验证依据、结束当前已建立的 socket。仅看客户端退出界面，看不出后两步是否完成。[返回新凭据的接口](../../internal/server/devices.go#L213)

## 7. 用三个测试把整条链路走实

| 先预测，再打开断言 | 测试实际检查什么 |
| --- | --- |
| 两个轮询几乎同时到达，会不会都拿到长期令牌？ | 两个 HTTP 都可返回 200，但只有一份响应有配置，另一份是 consumed。另一个账号拿已有设备凭据来认领也会被拒绝。[配对并发与账号归属](../../internal/server/integration_test.go#L320) |
| 用户看到审批卡，但未接管；直接点同意会怎样？ | 测试先导入会话，再调用应答接口，得到 409；开启接管后读取当前状态和 notices。后续卡片是否还有效仍需单独检查。[接管前后的会话操作](../../internal/server/session_integration_test.go#L413) |
| 新连接已经替换旧连接，旧读循环才退出，会不会误删新连接？ | 活跃旧连接先拒绝重复接入；模拟旧连接超时后，新连接接入。旧等待者收到离线结果，旧对象清理后新对象仍为当前连接。[连接替换测试](../../internal/devicechannel/hub_test.go#L164) |

第三题最值得亲手代入。测试把 `p` 当作 P1、`p2` 当作 P2，直接调用旧对象的清理，再问 Hub 现在谁有效：

```go
if result := <-pending; !errors.Is(result.err, ErrOffline) {
    t.Fatalf("pending call should fail when stale socket is replaced: %v", result.err)
}
h.Detach("device", p)
if !h.Current("device", p2) {
    t.Fatal("old socket removed the replacement")
}
```

[旧等待者与新连接的两个断言](../../internal/devicechannel/hub_test.go#L177)


在仓库根目录可运行以下不依赖 MySQL 的用例。本课编写时实际运行通过；上表另外两项对照了集成测试代码，未在本次重跑。

```sh
go test ./internal/devicechannel -run '^TestIndependentRPCAndReplacement$' -count=1 -v
```

## 8. 面试问题与参考回答

**① 用一分钟讲清，从设备配对到手机能控制 Codex，中间发生了什么？**  
电脑发起配对，用户在登录状态下用短码认领，电脑凭 pairingId 领取配置。Connector 用长期凭据换短期设备票，据此主动建立 WebSocket。Go 把这次连接登记成 Peer。手机操作一段会话时，Go 再检查账号归属、接管、实时能力和会话状态，得到派发资格后才调用设备。这样讲，能分别说清“电脑怎样上线”和“用户凭什么能操作它”。

**② 为什么配对要两种编号？如何证明只能领取一次？**  
短码面向人，告诉平台用户确认的是哪次配对。随机 pairingId 留在发起端，用来轮询领取。领取事务对同一行加锁，首个成功者提交 consumed 并清掉密文；后一个请求看到已消费状态。验证时要数响应里的 config，单数 HTTP 200 没有意义。

**③ 为什么要长期令牌和短期票？如果长期令牌轮换，之前的票为什么也失效？**  
长期令牌用于 Connector 持续证明设备身份，短期票用于设备 API 和通道准入，有明确到期时间。签名输入含当前长期凭据摘要。换摘要后，服务端用新摘要计算出的签名与旧票不匹配。已经建立的连接还有显式 Disconnect，这处理了握手凭据与存量连接两个时刻。

**④ 设备显示在线，为什么仍能返回 409？**  
在线只回答是否有有效连接。以直接发送为例，未接管、会话已归档或来源不可用、Runtime 不支持或不允许该动作，都可能让请求中途返回。顺序排查：谁登录、会话归谁、接管开没开、当前设备和能力怎样、最后是否忙碌或已有队列。不应把所有 409 都解释成“没权限”，第三课中的结果未知也可能是 409。

**⑤ 页面已经禁用了按钮，后端为什么还查？**  
页面展示的是上次获取的状态。之后可能有人关闭接管、设备掉线或更换 Runtime。同一操作也可以不经过这个页面提交。后端在请求执行时重新定位会话、查询能力，登记派发资格时还复查会话策略。[事务中的策略复查](../../internal/server/queue.go#L301)

**⑥ 接管会话等于允许任意工具命令吗？**  
接管给平台对该会话发起远程操作的资格。任务进到设备后，Codex 的沙箱、权限策略和具体工具审批仍独立起作用。可以同时看到“发送已成功”和“这条命令仍在等待审批”。回答审批也必须定位到当时开放的那张 notice。

**⑦ 为什么同时需要设备 ID、Peer 和 RPC ID？**  
设备 ID 跨重连稳定；Peer 区分同一设备的不同连接；RPC ID 区分同一条连接上的多个调用。P1 的迟到回包不能成为 P2 的当前结果，某一请求超时也不能把后来请求的回答取走。分别用 Current 和 pending 表检查。

**⑧ 为什么单机用互斥锁，多实例还需要租约？**  
互斥锁只保护一个进程的内存表。不同 Go 进程共享不了这把锁。租约把设备当前归属和连接代次放入 Redis，并设有效期；续约、释放和转发核对本代值，避免旧节点干扰新连接。

**最后一道练习。** 小林配对了电脑，设备在线，手机能看 README 会话历史；发消息得到“session is read-only until takeover is enabled”。请指出已经通过的检查和还没执行的操作。答案是：手机已通过账号验证，Go 查到了归属正确且设备未删除的会话；`queuePolicy` 在 `!row.Takeover` 处返回。本次发送处理到这里就结束，尚未对这次发送查询设备实时状态或派发正文。即使之后开启接管，仍要通过 Runtime 能力与执行条件检查。
