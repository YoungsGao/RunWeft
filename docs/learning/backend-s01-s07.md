# 零基础后端学习手册 · S01–S07

学完这章，你会从浏览器发一个请求，找到接住它的 Go 函数，看懂它怎样去 MySQL 读写，以及设备如何用 WebSocket 回答服务器。每节先讲为什么，再看本项目的代码。全部接口字段和状态码见[技术文档](../backend/s01-s07.md#http-接口合同)。

## 0. 先看懂谁和谁说话

| 名词 | 可以先这么理解 | 本项目中的例子 |
| --- | --- | --- |
| 客户端 | 想办一件事，先发请求 | 手机、浏览器、DSH 插件 |
| 服务器 | 核对身份和规则，然后回复 | Go Server |
| Connector | 代表一台机器接收服务器的消息 | 运行在工作站的上游 Python 程序 |
| 数据库 | 服务重启后还能读的账本 | MySQL |
| API | 双方约定的地址、输入和输出 | `GET /api/v2/health` |
| JSON | 双方都能读的文本格式 | `{"status":"ok"}` |
| token | 拿在手里就能递给服务器验证的凭据 | 登录凭据、设备凭据、临时票据 |

手机想在电脑上做一件事，先问 Go Server。Go Server 确定这台电脑归你，再向电脑上的 Connector 发消息。Connector 把结果交还给 Go Server，手机从服务器拿答案。

先打开 [README 的启动步骤](../../README.md#启动-go-后端)。建议开两个 PowerShell 窗口。一个看服务日志，一个发请求。下面的练习用本机开发库。

### 先认几个项目文件

- [go.mod](../../go.mod) 写着项目的 Go 模块名、最低 Go 版本和依赖。Gin 帮程序分配 HTTP 请求，GORM 帮程序读写数据库，Gorilla WebSocket 帮程序保持连接。
- [go.sum](../../go.sum) 记录依赖的校验值。换一台电脑构建时，Go 会用它核对下载的模块。
- [main.go](../../cmd/agents-server/main.go) 里的 `package main` 表示这是可执行程序的入口包。`go run ./cmd/agents-server` 会编译并启动程序。 `go build ./cmd/agents-server` 会产出可执行文件。用 `go version` 可以先检查当前终端能否找到 Go。
- [compose.yaml](../../compose.yaml) 告诉 Docker 一起启动 Go Server 和 MySQL。镜像是程序的打包结果，容器是运行中的实例，卷是容器之外保留数据的位置。删掉数据库卷后，数据也随之删除。

## 1. S01 · 一条 HTTP 请求长什么样

用浏览器访问 `http://127.0.0.1:8080/api/v2/health`，再在 PowerShell 试一次。

```powershell
$api = 'http://127.0.0.1:8080/api/v2'
Invoke-RestMethod "$api/health"
curl.exe -i "$api/health"
```

第一条命令把 JSON 自动变成 PowerShell 对象。第二条能看到 HTTP 状态行、响应头和响应体。200 表示成功。`127.0.0.1` 指当前机器，`8080` 是程序接收连接的端口，`/api/v2/health` 是查找的路径。`GET` 表示读取，`POST` 用来提交，`PATCH` 修改部分字段，`DELETE` 删除。

启动入口在 [main.go](../../cmd/agents-server/main.go)。`main` 调用 `run`，`run` 把 `s.Handler()` 交给 `http.Server`。请求进来后，Gin 去 [server.go](../../internal/server/server.go) 找对应的注册行。

```go
v := r.Group(apiPrefix)           // 为这一组路由加上 /api/v2
v.GET("/health", s.health)        // GET /api/v2/health 交给 health
v.GET("/health/live", s.health)
v.GET("/health/ready", s.ready)
```

`s.health` 是 `Server` 的方法。它接收 `*gin.Context`，从里面读请求、写响应。`c.JSON(200, ...)` 把 Go 数据转成 JSON，并写入状态码 200。`gin.H` 是 Gin 给 JSON 对象准备的字符串键 map，像一本按键查值的字典。 `/health` 回答进程是否有回应，`/health/ready` 还检查 MySQL 迁移。

**练习**。运行 `curl.exe -i -X POST "$api/health"`，应看到 405，因为这个地址只登记了 GET。改成查 `$api/what`，应看到 404。在 `routes()` 找到负责这两种响应的 `NoMethod` 和 `NoRoute`。

## 2. S02 · 登录与身份检查

第一次打开 `http://127.0.0.1:8080/` 会看到创建管理员页面。填邮箱、显示名、密码和初始化口令。Compose 的口令在 `.secrets/setup_token`，有效期为启动后 30 分钟。它保证只有拿到口令的人能创建第一位管理员。

在 PowerShell 登录一次。示例使用 `Read-Host -MaskInput`，输入时不会在屏幕上显示原密码。

```powershell
$email = Read-Host '邮箱'
$password = Read-Host '密码' -MaskInput
$loginBody = @{ email = $email; password = $password } | ConvertTo-Json
$auth = Invoke-RestMethod "$api/auth/login" -Method Post -ContentType 'application/json' -Body $loginBody
Remove-Variable password, loginBody
$userHeaders = @{ Authorization = "Bearer $($auth.accessToken)" }
Invoke-RestMethod "$api/auth/me" -Headers $userHeaders
```

**认证**回答“你是谁”。**授权**回答“你能操作什么”。密码正确后会发一张个人门卡。访问个人信息或设备时，把门卡放在 HTTP 请求头 `Authorization` 里。在 [auth.go](../../internal/server/auth.go) 看 `credentials` 如何读取请求的 JSON。

```go
type credentials struct {
    Email       *string `json:"email"`
    DisplayName string  `json:"displayName"`
    // 其余字段见 auth.go。
}
```

结构体用来定义输入的形状。`json:"email"` 告诉 JSON 库这个字段对应哪一个键。`*string` 是指向字符串的指针，可以用 `nil` 表示未提供。 `""` 表示提供了空字符串。

```go
v.GET("/auth/me", s.requireUser, s.me)
```

`s.requireUser` 写在 `s.me` 前面，称为**中间件**。它从头里取 token，计算 SHA-256 摘要，找 `user_tokens` 和 `users`。token 超时或不存在就停止请求。账号禁用返回 403。通过时 `c.Set("user", u)` 把账号放进当前请求的上下文，`c.Next()` 交给下面的处理函数。下一次请求会重新查询。

### 密码和 token 怎样保存

密码由人选，长度和复杂度有限，所以用慢一点的 PBKDF2 计算。随机盐让不同人输入相同密码时也得到不同的 verifier。上游 Web 和 Go 使用相同的 PBKDF2 格式，客户端也可以先计算再提交。Go 用服务密钥再保护 verifier，MySQL 保存盐和保护后的值。登录 token 是长随机字符串，保存 SHA-256 摘要便于查表，数据库无需留存可直接使用的 token。

### 两个人同时争首管理员

如果两次请求都先看到“零个账号”，再各自写入，就可能得到两个首管理员。项目用 MySQL 行锁安排先来后到。

```sql
SELECT id FROM bootstrap_lock WHERE id=1 FOR UPDATE;
```

第一个请求拿锁后，在同一事务中数账号、创建管理员和保存 access token。第二个请求等前一个提交再数。**事务**可以先理解为一组操作必须一起成功。发 token 时数据库报错，创建管理员也回滚。

**练习**。去掉 `$userHeaders` 再请求 `/auth/me`，观察 401。学完后面的练习，再 `POST /auth/logout`，拿原 token 请求一次也会得到 401。

## 3. S03 · OAuth 授权码和 PKCE

DSH 插件想登录，会打开浏览器。你在 Go Server 的页面输入密码并同意授权，服务器给插件一个五分钟内可兑换一次的授权码。

```mermaid
sequenceDiagram
    participant P as 插件
    participant B as 浏览器
    participant S as Go Server
    P->>B: 打开授权页，带 state 和 challenge
    B->>S: 登录并同意授权
    S-->>B: 返回含 code 和原 state 的回调地址
    B->>P: 访问本机 127.0.0.1 回调
    P->>P: 对照原 state
    P->>S: code + 原 verifier
    S-->>P: access_token
```

| 名称 | 谁拿着 | 用途 |
| --- | --- | --- |
| state | 插件先生成，Server 原样带回 | 插件核对结果属于刚刚打开的那次授权 |
| verifier | 插件生成并在兑换前自己保存 | 兑换时证明它就是最早发起授权的应用 |
| challenge | 从 verifier 算出后先发给 Server | Server 存它，兑换时用来对照 |
| code | Server 在用户同意后生成 | 换 access token 的一次性凭据 |

**PKCE** 的 S256 计算在 [auth.go](../../internal/server/auth.go) 的 `challenge`。

```go
func challenge(text string) string {
    sum := sha256.Sum256([]byte(text))
    return base64.RawURLEncoding.EncodeToString(sum[:])
}
```

SHA-256 把任意长输入变成固定的 32 字节。Base64URL 把这些字节编码成适合放在 URL 中的字符。`sum[:]` 把固定长度数组转成切片交给编码函数。[oauth.go](../../internal/server/oauth.go) 的 `oauthToken` 从 URL 编码表单取出 verifier，重新算 challenge 并比较。校验错误、超时和码重复使用会得到 400。

**回环地址**是当前电脑 `127.0.0.1`。插件临时开一个本机端口等浏览器回来。服务只允许指定路径和端口范围。你点取消时，浏览器回到同一个回调，带着 `error=access_denied` 与原 state。

**练习**。在 [MySQL 集成测试](../../internal/server/integration_test.go) 找 `TestMySQLAuthOAuthAndMobile`。找到测试先交错误 verifier、再用正确 verifier 同时兑换两次的位置。跟进源码，看看失败验证何时返回，以及什么时候才更新消费时间。

## 4. S04 · 扫码登录和设备配对

**扫码登录**让手机拿到个人登录凭据。**设备配对**让运行 Connector 的电脑拿到设备凭据。两条流程都用短期票据。

```text
等扫码 pending_scan
  → 等原设备确认 pending_web_confirm
  → 已同意 approved → 票据已使用 consumed
等确认时拒绝 → rejected
未使用的票据到期 → expired
```

用同一个 PowerShell 窗口模拟两端。发起 QR 与确认时带用户 token。模拟扫码和兑换时带 QR 中的信息。

```powershell
$mobile = "$api/auth/mobile-login"
$qr = Invoke-RestMethod "$mobile/qr" -Method Post -Headers $userHeaders
$scan = @{
  userId = $qr.userId
  loginToken = $qr.loginToken
  deviceName = '学习用手机'
} | ConvertTo-Json
Invoke-RestMethod "$mobile/request" -Method Post -ContentType 'application/json' -Body $scan
$decision = @{ loginToken = $qr.loginToken; approved = $true } | ConvertTo-Json
Invoke-RestMethod "$mobile/confirm" -Method Post -Headers $userHeaders -ContentType 'application/json' -Body $decision
$mobileAuth = Invoke-RestMethod "$mobile/exchange" -Method Post -ContentType 'application/json' -Body $scan
$mobileAuth.auth.userId
```

扫码票据两分钟后过期。拿到的 `$mobileAuth.refreshToken` 可以用来换新的 access token，三十天过期。

看 [mobile.go](../../internal/server/mobile.go) 的 `changeMobile`。参数 `change func(*gorm.DB, *mobileLogin) error` 意思是“把这次具体要改什么的函数也传进来”。申请、确认和兑换共用找票据、检查期限和核对账号的逻辑，然后各自修改。回调拿到的 `*gorm.DB` 是事务对象。错误传回外层，事务就知道要回滚。

设备配对中，Connector 先调用 `/pairing/start`，把 6 位码交给用户。用户调用 `/pairing/claim`，Connector 用自己的 `pairingId` 调 `/pairing/poll` 领配置。人输入的短码方便记，领取编号是长随机值。配对表暂存加密的设备凭据，领取后清空。设备表只留长凭据摘要。

下面模拟配对。第一次查是 `pending`。认领后第一次查会取得配置，第二次查是 `consumed`。示例把结果存在变量中，只显示状态。

```powershell
$pair = Invoke-RestMethod "$api/pairing/start" -Method Post -ContentType 'application/json' -Body '{"serverUrl":"http://127.0.0.1:8080"}'
$poll = @{ pairingId = $pair.pairingId } | ConvertTo-Json
(Invoke-RestMethod "$api/pairing/poll" -Method Post -ContentType 'application/json' -Body $poll).status
$claim = @{ code = $pair.code; name = '配对练习' } | ConvertTo-Json
Invoke-RestMethod "$api/pairing/claim" -Method Post -Headers $userHeaders -ContentType 'application/json' -Body $claim
$firstPoll = Invoke-RestMethod "$api/pairing/poll" -Method Post -ContentType 'application/json' -Body $poll
$firstPoll.status
(Invoke-RestMethod "$api/pairing/poll" -Method Post -ContentType 'application/json' -Body $poll).status
```

**练习**。重复执行手机 `exchange`，应看到 401。创建新 QR，把确认里的 `approved` 改成 `$false`，观察状态和兑换结果。再在 [pairing.go](../../internal/server/pairing.go) 找领取代码，看看哪一行把已交付的凭据从记录里清掉。

## 5. S05 · 创建设备和资源隔离

登记一个学习用设备。重复执行注册请求时沿用同一个 `$installation`。

```powershell
$installation = [guid]::NewGuid().ToString()
$deviceBody = @{
  name = '学习用设备'
  connectorKind = 'desktop'
  installationId = $installation
} | ConvertTo-Json
$device = Invoke-RestMethod "$api/connectors" -Method Post -Headers $userHeaders -ContentType 'application/json' -Body $deviceBody
$id = $device.connector.id
$device.connector
Invoke-RestMethod "$api/connectors/$id/device-settings" -Headers $userHeaders
```

设备还没连上，`status` 应为 `offline`。如果创建响应丢了，客户端保留自己的安装 UUID，再次 POST 会拿回同一条设备记录和重发的长凭据。不同用户可以分别登记自己的设备。

[devices.go](../../internal/server/devices.go) 里的归属检查长这样。

```go
func ownedDevice(db *gorm.DB, id, owner string) *gorm.DB {
    return activeDevice(db, id).Where("user_id = ?", owner)
}
```

`activeDevice` 检查 ID 和删除标记。`Where` 加上 `user_id`。MySQL 找到的必须是“这个 ID、没删除、归当前用户”的那一行。问号是 SQL 参数位置，GORM 和驱动会单独传值。用户输入的引号会留在数据中。设备不存在与设备归别人都会得到 404。

`preferences` 是设备上报的偏好，用户读取。`device-settings` 是用户修改并由服务器保存的设置。`delivered` 在读取时是 `null`，写入后设备已确认是 `true`，设备没有确认是 `false`。设置总是先保存。

**练习**。将 `device-settings` PATCH 成 `{"confirmQuitOnShutdown":true}`，再 GET 看值。重复注册同一个安装 ID，比较两次 `connector.id`。保存第二次的 `$device`，用最新凭据做后面的练习。

## 6. S06 · Connector 如何连上

设备用长 token 换短票据。这个请求头以 `Connector` 开头。

```powershell
$deviceHeaders = @{ Authorization = "Connector ${id}:$($device.connectorToken)" }
$deviceAuth = Invoke-RestMethod "$api/connector/auth" -Method Post -Headers $deviceHeaders
$ingress = @{ Authorization = "Bearer $($deviceAuth.accessToken)" }
$batch = @{
  notifications = @(
    @{ method = 'connector.heartbeat'; params = @{} }
    @{ method = 'connector.preferencesUpdated'; params = @{ label = 'hello' } }
  )
} | ConvertTo-Json -Depth 5
Invoke-RestMethod "$api/connector/ingest" -Method Post -Headers $ingress -ContentType 'application/json' -Body $batch
Invoke-RestMethod "$api/connectors/$id/preferences" -Headers $userHeaders
```

短 token 15 分钟有效。签名使用数据库里这台设备**现在**的长 token 摘要。轮换后，旧长 token 和旧短 token 都失效。用户接口和设备接口虽然都可能用 `Bearer`，但各自验证不同的凭据。

普通 HTTP 通常问一次答一次。**WebSocket** 建好后，服务器和 Connector 都可以主动发消息。连接先通过 HTTP Upgrade 验证，再保持打开。Connector 发心跳和通知，Go 在同一条连接上发 RPC。只通过 HTTP 摄取模拟心跳时，你会看到 `lastSeenAt`，在线状态仍由活动的 WebSocket 决定。

在 [ingress.go](../../internal/server/ingress.go) 顺着三处读。

- `connectorWS` 验凭据后升级，登记连接。旧连接正常时第二条返回关闭码 4409。旧连接断掉或心跳超时清理后，设备可以重连。
- `serveConnector` 读取帧。回复走 `peer.Resolve`，通知先排队再写库。读回复无需等待通知写库。
- `applyNotification` 按 `method` 分发。批次返回 `accepted` 和 `rejected`。如果第 2 条失败，`index` 是 1，因为数组从 0 开始数。

**练习**。在 `$batch` 放一条 `method = 'test.unknown'`，观察 `accepted` 和 `rejected`。服务仍处理同批另外两条。再用 `$userHeaders` 调 ingest，观察 401。

## 7. S07 · RPC 如何找到正确的回复

RPC 就是“请另一端执行一个方法，并返回结果”。设备设置调用 `connector.deviceSettings.apply`。服务器发一个随机 ID，Connector 回答时带同一个 ID。即使两条请求反过来答，服务器也能把结果各自交回正确的请求。

从 [设备设置入口](../../internal/server/devices.go) 读 `patchDeviceSettings → callOwnedDevice → hub.Call`。再看 [Hub 实现](../../internal/devicechannel/hub.go) 的 `Call`、`Resolve` 和 `write`。

```go
receiver := make(chan Message, 1)
p.mu.Lock()
// 源码会检查当前待处理数量。
p.pending[id] = receiver
p.mu.Unlock()
```

- `pending` 是 map，键是请求 ID，值是等待回复的 channel。
- channel 可以理解成 Go 里传消息的管道。`make(chan Message, 1)` 表示可以先存一条消息，即使等待方还没取走。
- 写入等待项、读回复和超时清理会同时发生。 `p.mu.Lock()` 用互斥锁保护 map。`go peer.write()` 另开 goroutine 写帧。
- `select` 同时等待回复、超时或断线，哪个先到就处理哪个。
- `defer` 会在函数返回前执行。 `Call` 在 `defer` 里删掉这次 ID，所以成功、超时和退出都会收尾。

如果 A 等得太久，A 的 ID 被删。B 的 ID 仍在。Connector 此时才回 A，`Resolve` 查不到 A，就忽略那条回复。B 随后收到自己的回复。设备断开时会关闭 `p.done`，该连接所有等待方都能发现断开。

**练习**。运行下面的测试，看看它怎样让 A 超时并继续完成 B。测试开真实本机 WebSocket，无需 MySQL。

```powershell
go test -count=1 -v ./internal/devicechannel
```

## 8. 用六步读懂一条 API

| 步骤 | 去哪里 | 找什么 |
| --- | --- | --- |
| 1 | [server.go](../../internal/server/server.go) 的 `routes` | 方法、路径、handler 和中间件 |
| 2 | handler 文件 | 请求结构、字段校验和授权 |
| 3 | 同一业务文件或 [Hub](../../internal/devicechannel/hub.go) | 用 GORM 改表，或向 WebSocket 发帧 |
| 4 | [迁移 SQL](../../internal/server/schema/001_initial.sql) | 表、唯一约束、索引和字段类型 |
| 5 | handler 返回处 | 状态码、响应字段和错误格式 |
| 6 | [集成测试](../../internal/server/integration_test.go) | 怎样构造合法、重复、过期和跨账号请求 |

**自测答案**

1. 为什么用户 token 不能连接设备 WS？设备端验证的签名包含设备 ID 和当前设备凭据摘要，用户 token 是查用户 token 表。
2. 为什么 HTTP 摄取成功后设备还显示离线？HTTP 请求已经结束，在线状态由持续的 WebSocket 决定。
3. 为什么 OAuth 码和手机票据要加行锁？两条请求可能同时看到“还没用过”。锁保护检查、消费和发新凭据的整段工作。
4. `delivered: false` 时为什么重连能收到设置？数据库先保存，连接就绪后服务器读最新值并下发。
5. 404 是地址写错，还是设备不归你？先核对路由表，再用设备的属主凭据请求。跨账号返回同样的 404 是接口设计的一部分。

改完 Go 代码先运行 `go fmt ./...`，再运行 `go test ./...`。想亲眼看并发事务如何工作，可按[真实 MySQL 测试步骤](../backend/s01-s07.md#验证)跑完整测试。
