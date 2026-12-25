# gopm 使用文档

gopm 是一个 Go 语言编写的内网穿透工具，通过反向 TCP 隧道将公网流量转发到内网服务。

---

## 快速开始

### 1. 编译

```bash
go build -o gopm ./cmd/gopm/
```

### 2. 启动服务端（公网服务器上执行）

```bash
./gopm -mode server -port 9000
```

### 3. 启动本地服务

```bash
# 示例：启动一个简单的 HTTP 服务
python3 -m http.server 8080
```

### 4. 启动客户端（内网机器上执行）

```bash
./gopm -mode client -server <公网IP>:9000 -local 8080 -map 8080
```

### 5. 访问

```bash
curl http://<公网IP>:8080
```

---

## 命令行参数

### 服务端

```bash
./gopm -mode server -port <控制端口> [-token <token>] [-max-fails <次数>] [-ban-duration <时长>] [-allow <IP列表>] [-allow-ports <端口列表>] [-timeout <秒>] [-verbose]
```

| 参数 | 说明 | 必填 | 示例 |
|---|---|---:|---|
| `-mode` | 运行模式，固定为 `server` | 是 | `server` |
| `-port` | 控制端口，接收客户端连接 | 是 | `9000` |
| `-token` | 鉴权令牌，客户端必须提供相同值 | 否 | `abc123` |
| `-max-fails` | 同一源 IP 认证失败多少次后封禁，默认 5 | 否 | `5` |
| `-ban-duration` | 封禁基础时长，每重复封禁翻倍（上限 24h），默认 `10m` | 否 | `30m` |
| `-allow` | 控制端口 IP 白名单（逗号分隔 IP/CIDR），为空则不限制 | 否 | `1.2.3.4,10.0.0.0/8` |
| `-allow-ports` | 允许客户端映射的端口（逗号分隔端口/区间），为空则不限制 | 否 | `8000-9000,3000` |
| `-timeout` | 自动关闭时长（秒），0 为永久运行 | 否 | `3600` |
| `-verbose` | 输出详细调试日志 | 否 | |

### 客户端

```bash
./gopm -mode client -server <地址> -local <本地地址> -map <端口> [-token <token>] [-name <名称>] [-retry] [-timeout <秒>] [-verbose]
./gopm -mode client -config <配置文件> [-server <地址>] [-token <token>] [-retry] [-timeout <秒>] [-verbose]
```

| 参数 | 说明 | 必填 | 示例 |
|---|---|---:|---|
| `-mode` | 运行模式，固定为 `client` | 是 | `client` |
| `-server` | 服务端控制地址 | 是 | `34.112.23.98:9000` |
| `-local` | 本地服务地址或端口 | 是 | `8080` 或 `127.0.0.1:8080` |
| `-map` | 服务端暴露的映射端口 | 是 | `8080` |
| `-token` | 鉴权令牌，需与服务端一致 | 否 | `abc123` |
| `-name` | 客户端标识名称，用于日志 | 否 | `dev-macbook` |
| `-retry` | 启用断线自动重连 | 否 | |
| `-config` | 多端口映射配置文件，见[多端口映射](#多端口映射配置文件) | 否 | `client.json` |
| `-timeout` | 自动关闭时长（秒），0 为永久运行 | 否 | `3600` |
| `-verbose` | 输出详细调试日志 | 否 | |

`-version` 与模式无关，打印版本后退出。`-config` 与 `-local`、`-map`、`-name` 互斥。

---

## `-local` 参数格式

支持以下写法：

| 输入 | 实际连接地址 |
|---|---|
| `8080` | `127.0.0.1:8080` |
| `127.0.0.1:8080` | `127.0.0.1:8080` |
| `192.168.1.100:3306` | `192.168.1.100:3306` |

---

## 多端口映射（配置文件）

一个客户端进程默认只映射一个端口。要映射多个端口，不必启动多个进程，写一个 JSON 配置文件交给 `-config` 即可：

```json
{
  "server": "1.2.3.4:9000",
  "token": "my_secret_token",
  "retry": true,
  "mappings": [
    { "name": "web", "local": "3000", "map": 8080 },
    { "name": "ssh", "local": "22",   "map": 6022 }
  ]
}
```

```bash
./gopm -mode client -config client.json
```

| 字段 | 说明 |
|---|---|
| `server` | 服务端控制地址，必填 |
| `token` | 鉴权令牌，需与服务端一致 |
| `retry` | 断线自动重连，等同 `-retry` |
| `mappings[].name` | 客户端标识名称，用于日志，可省略 |
| `mappings[].local` | 本地服务地址或端口，写法同 `-local` |
| `mappings[].map` | 服务端暴露端口，同一个文件内不能重复 |

命令行上显式给出的 `-server`、`-token`、`-retry` 会覆盖文件里的值，例如把 Token 留在命令行而不写进文件：

```bash
./gopm -mode client -config client.json -token "$(cat ~/.gopm-token)"
```

每个映射是一条独立的控制连接。某个映射被服务端拒绝（例如端口被别人占用）时，只有它自己停止并打印错误，其余映射继续工作；全部停止后进程以非零状态退出。服务端不需要任何改动。

---

## 使用场景示例

### 场景一： exposing 本地 Web 服务

将本地的 `localhost:3000` 通过公网服务器的 `8080` 端口暴露出去：

```bash
# 公网服务器
./gopm -mode server -port 9000 -verbose

# 内网机器
./gopm -mode client -server 1.2.3.4:9000 -local 3000 -map 8080 -retry
```

访问 `http://1.2.3.4:8080` 即可到达内网的 `localhost:3000`。

### 场景二：带 Token 鉴权

```bash
# 公网服务器
./gopm -mode server -port 9000 -token my_secret_token

# 内网机器
./gopm -mode client -server 1.2.3.4:9000 -local 8080 -map 8080 -token my_secret_token -retry
```

若 Token 不匹配，客户端将收到 `unauthorized` 错误并注册失败。

> **建议使用高强度 Token**（≥16 字符随机串，如 `openssl rand -hex 32` 生成）。Token 短于 16 字符时服务端启动会输出警告——应用层封禁只是减速带，Token 熵才是对抗暴力破解的根本。

### 场景二（续）：防暴力破解加固

服务端默认开启防爆破保护，无需额外配置：同一源 IP 认证失败 5 次即被封禁 10 分钟，每重复一轮封禁时长翻倍（10m → 20m → 40m … 上限 24h），认证成功自动解除计数。所有旧版客户端命令完全兼容，不受影响。

```bash
# 默认防护（失败 5 次封禁 10 分钟）
./gopm -mode server -port 9000 -token my_secret_token

# 自定义：失败 3 次封禁 30 分钟起步
./gopm -mode server -port 9000 -token my_secret_token -max-fails 3 -ban-duration 30m

# 控制端口只允许指定 IP/网段访问（客户端出口 IP 固定时推荐）
./gopm -mode server -port 9000 -token my_secret_token -allow 1.2.3.4,10.0.0.0/8

# 客户端只能映射指定端口/区间（多人共用一台服务端时按人分配）
./gopm -mode server -port 9000 -token my_secret_token -allow-ports 8000-8100,3000
```

每次认证失败会输出带来源 IP 的日志，可直接对接 fail2ban 做系统级封禁：

```
2026/11/14 05:06:47 [WARN] auth failed: bad token src=203.0.113.7
```

对应的 fail2ban 过滤规则（`/etc/fail2ban/filter.d/gopm.conf`）：

```ini
[Definition]
failregex = ^\s*\[WARN\] auth failed: bad token src=<HOST>
```

> 规则要以 `^\s*\[WARN\]` 开头（锚定到时间戳之后、且限定日志级别），不要写成 `.*auth failed: ...`。客户端名称是客户端自己填的，会出现在 `[INFO]` 行里；gopm 已把其中的控制字符替换掉，客户端无法另起一行，但同一行内仍可能出现类似文字，锚定后只有 gopm 自己输出的 `[WARN]` 行才会命中。

> 提示：被映射的内网服务（如 SSH）自身的防爆破需另行配置（密钥登录、服务端 fail2ban 等），gopm 的防护只作用于控制端口。

### 场景三：映射内网数据库

将内网的 MySQL 通过公网暴露（不建议在生产环境无 Token 使用）：

```bash
# 内网机器
./gopm -mode client -server 1.2.3.4:9000 -local 192.168.1.50:3306 -map 13306 -token db_pass
```

外部通过 `1.2.3.4:13306` 连接即可访问内网 MySQL。

### 场景四：多客户端映射不同端口

一个服务端可以同时服务多个客户端，每个客户端映射不同端口：

```bash
# 客户端 A：映射 Web 服务
./gopm -mode client -server 1.2.3.4:9000 -local 3000 -map 8080

# 客户端 B：映射 API 服务
./gopm -mode client -server 1.2.3.4:9000 -local 8080 -map 9090
```

### 场景五：临时调试，定时自动关闭

使用 `-timeout` 设置自动关闭时长（秒），适合临时调试场景，避免忘记关闭进程：

```bash
# 公网服务器，1 小时后自动关闭
./gopm -mode server -port 9000 -timeout 3600

# 内网机器，30 分钟后自动关闭
./gopm -mode client -server 1.2.3.4:9000 -local 8080 -map 8080 -timeout 1800
```

超时后会自动触发优雅关闭，打印日志并退出。默认值为 0（永久运行）。

---

## 工作原理

```
┌─────────┐       ┌──────────────┐       ┌──────────────┐
│ Visitor │──────>│   Server     │<──────│   Client     │
│ (外部)   │       │  (公网服务器)  │       │  (内网机器)    │
└─────────┘       └──────────────┘       └──────┬───────┘
                                                │
                                                v
                                         ┌──────────────┐
                                         │ Local Service│
                                         │ (本地服务)     │
                                         └──────────────┘
```

1. **客户端注册**：客户端连接服务端控制端口，发送 `register` 消息注册映射
2. **服务端监听**：服务端在映射端口上开始监听外部访问
3. **访客连接**：外部用户访问映射端口，服务端生成唯一 `conn_id` 并通知客户端
4. **建立隧道**：客户端新建数据连接，发送 `join` 消息，服务端将两条连接桥接
5. **流量转发**：访客流量经服务端 → 数据连接 → 客户端 → 本地服务，原样双向透传

---

## 特性说明

### 心跳保活

客户端每 15 秒向服务端发送 `ping`，服务端回复 `pong`。

- 服务端超过 45 秒未收到心跳，判定连接断开，自动回收映射资源。
- 客户端超过 45 秒未收到 `pong`，判定控制连接已死并重连。控制连接可能在没有任何报错的情况下失效（网络切换、NAT 表项超时），只靠 socket 报错是不够的。

### 断线重连

使用 `-retry` 启用。连接断开后自动重连，重连间隔逐步增加：

```
1秒 → 2秒 → 5秒 → 10秒 → 10秒 ...
```

重连成功后自动重新发送注册请求，恢复映射。一次连接稳定运行 30 秒以上后，退避重新从 1 秒开始。

每次重连失败，日志都会带上原因和下一次重试的间隔：

```text
[WARN] dial server: dial tcp 1.2.3.4:9000: connect: connection refused; retrying in 2s
[WARN] control connection lost: read error: EOF; reconnecting in 1s
```

**接管旧映射**：网络抖动后客户端往往几秒内就重连了，而服务端要等 45 秒心跳超时才会回收旧映射。为此每个客户端进程启动时生成一个随机的 `client_id`，注册时带给服务端；同一个 `client_id` 重新注册同一端口时，服务端直接用新连接替换旧映射，不必等超时。替换需要通过 Token 校验且 `client_id` 一致，其他客户端注册同一端口仍然得到 `map port already in use`。旧版客户端不带 `client_id`，行为与以前相同。

以下注册失败是永久性的，客户端不会重试而是直接退出：Token 不匹配、映射端口非法或不在允许范围内、端口已被**其他**客户端占用、服务端监听失败。

### Token 鉴权

- 服务端配置了 `-token` 时，客户端注册和建立数据连接都必须携带相同 Token
- 服务端未配置 `-token` 时，不进行鉴权

### 端口冲突检测

同一服务端上同一映射端口不允许被重复注册，会返回 `map port already in use` 错误。唯一的例外是同一个客户端（相同 `client_id`）重连时接管自己的旧映射，见[断线重连](#断线重连)。

### 半关闭

TCP 连接的一端可以只关闭发送方向（`shutdown(SHUT_WR)`），继续接收数据，不少协议依赖这一点：发完请求后关闭发送端，再等响应。gopm 会把这种半关闭原样传到另一端，而不是在第一次读到 EOF 时就断开整条隧道，所以这类协议可以正常使用。

> 需要服务端和客户端都是 v1.3：EOF 要经服务端、客户端两跳转发，任何一端是旧版，隧道仍会在第一次 EOF 时断开（与旧版行为相同）。

### 数据连接重试

每个访客对应一条新建的客户端 → 服务端数据连接。控制连接正常时，新建连接仍可能失败（链路丢包、NAT 或代理设备偶发放弃拨号）。只要数据连接在服务端应答 `join` 之前断开（EOF、连接重置、拨号被拒），客户端就换一条新连接重新 `join`，最多 3 次，而不是放弃这个访客。重试发生在服务端为访客保留的 10 秒（pending）窗口内，访客只会感到一次延迟。

两种情况不重试：服务端明确答复 `join_error`（`conn_id` 不存在或已过期），换一条连接只会得到同样的答复；服务端一直不应答直到 10 秒超时，这时服务端那边的访客也已经超时了。

```text
[INFO] new_conn conn_id=c_1710000000_a1b2c3d4
[WARN] join attempt 1/3 for conn_id=c_1710000000_a1b2c3d4 failed: read join response: EOF; retrying
[INFO] data tunnel established: conn_id=c_1710000000_a1b2c3d4 local=127.0.0.1:8080
```

### 优雅关闭

- 客户端收到 `SIGINT` / `SIGTERM` 后停止重连、断开控制连接并以状态码 0 退出。
- 服务端收到信号（或到达 `-timeout`）后，先给每个客户端发送 `shutdown` 通知、释放所有映射端口，再退出；客户端日志里会显示 `server shutdown: server shutting down`，而不是一条连接被重置的报错。
- 第一次收到信号后进入优雅关闭；如果关闭过程卡住，再按一次 `Ctrl+C` 会立即终止进程。

---

## 日志示例

### 服务端日志

```text
[INFO] server listening on :9000
[INFO] client registered: name=dev-macbook map=8080 local=127.0.0.1:8080
[INFO] mapping listen started on :8080
[INFO] new visitor map=8080 src=8.8.8.8:52341 conn_id=c_1710000000_a1b2c3d4
[INFO] join success conn_id=c_1710000000_a1b2c3d4
[INFO] client disconnected, mapping removed: :8080
```

### 客户端日志

```text
[INFO] connecting to server 34.112.23.98:9000
[INFO] register success map=8080 -> local=127.0.0.1:8080
[INFO] new_conn conn_id=c_1710000000_a1b2c3d4
[WARN] control connection lost: read error: EOF; reconnecting in 1s
[WARN] dial server: dial tcp 34.112.23.98:9000: connect: connection refused; retrying in 2s
```

---

## 常见问题

### 客户端注册失败：`map port already in use`

该映射端口已被其他客户端占用。换一个 `-map` 端口，或等待占用该端口的客户端断开后重试。带 `-retry` 的客户端重连时不会因为自己的旧映射而收到这个错误（见[断线重连](#断线重连)）。

### 客户端注册失败：`map port N not allowed`

服务端用 `-allow-ports` 限制了可映射的端口，`-map` 不在允许范围内。换一个允许的端口，或请服务端管理员调整。

### 客户端注册失败：`unauthorized`

Token 不匹配。检查客户端 `-token` 参数是否与服务端配置一致。

### 客户端注册失败：`listen failed`

服务端无法监听该端口，通常是端口已被系统其他程序占用或权限不足（Linux 下非 root 用户无法监听 1024 以下端口）。

### 外部访问无响应

1. 检查服务端防火墙是否放行了控制端口和映射端口
2. 检查内网本地服务是否正常运行
3. 使用 `-verbose` 参数查看详细日志排查

若客户端日志里出现 `join attempt ... failed` 后紧跟 `data tunnel established`，是数据连接第一次建立失败、重试成功，访客只是慢了几秒；若服务端日志里是 `pending timeout`，说明客户端的数据连接始终没能到达，检查客户端到服务端的网络（客户端日志会给出原因）。

### 客户端频繁断连

使用 `-retry` 参数启用自动重连。若网络不稳定，断开后会自动恢复。

---

## 版本说明

### v1.3.1

只改客户端行为，协议和命令行参数都不变。

修复：

- **数据连接一断就放弃访客**：客户端新建的数据连接在服务端应答 `join` 之前断开时（有丢包的公网链路上实测约占访客的 0.1%–0.7%），客户端直接放弃，访客要等满 10 秒才得到一个空连接。现在会在新连接上重试，见[数据连接重试](#数据连接重试)。
- **重连原因不可见**：`-retry` 模式下连接失败的原因被丢弃，日志只有一行 `reconnecting...`，分不清服务器不可达、握手失败还是会话中断；现在带上原因和重试间隔。

兼容性：数据连接重试只涉及客户端，对旧版服务端同样有效。新版客户端连旧版服务端时，断线后重连仍可能被自己的旧映射以 `map port already in use` 拒绝而退出（与 v1.2 相同），服务端升级后即消失。

### v1.3

修复：

- **断线重连**：客户端网络抖动后重连，会被服务端尚未回收的旧映射以 `map port already in use` 拒绝并退出，`-retry` 形同虚设。现在客户端通过 `client_id` 接管自己的旧映射。
- **心跳检测**：客户端此前不检查 `pong`，控制连接静默失效时不会重连；现在 45 秒收不到 `pong` 即重连。
- **半关闭**：一端发送完后关闭发送方向，隧道会在第一次 EOF 时整体断开，响应丢失；现在把半关闭传到对端。
- **映射端口静默失效**：映射端口 `accept` 遇到瞬时错误（如文件描述符耗尽）时退出循环，端口不再接受连接而客户端毫无察觉；现在退避重试，永久错误才移除映射。
- **优雅关闭不完整**：服务端的关闭在另一个 goroutine 中进行，`main` 可能在通知发出、映射清理完成之前就退出。
- **信号早于启动**：信号在服务端开始监听之前到达时进程无法停止。
- **数据竞争**：客户端的控制连接、服务端的监听器曾由多个 goroutine 无保护地读写（`go test -race` 可复现）。
- **日志注入**：客户端提供的名称可以伪造日志行，包括 fail2ban 用来封禁的 `auth failed` 行。
- 客户端在非 `-retry` 模式下被 `Ctrl+C` 停止时以状态码 1 退出；现在为 0。
- 重连退避此前实际封顶 5 秒，与文档的 10 秒不符；已按文档实现，并在连接稳定后重置。

新增：

- `-config` 配置文件，一个客户端进程映射多个端口。
- 服务端 `-allow-ports`，限制客户端可映射的端口。
- 服务端关闭前向客户端发送 `shutdown` 通知。
- `-version`。
- 隧道关闭时记录收发字节数。

兼容性：协议改动均为可选字段，新旧版本可以混用；旧命令行参数全部不变。重连接管和半关闭需要服务端与客户端都升级到 v1.3。
