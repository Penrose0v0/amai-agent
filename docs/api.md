# 接口

`amai-agent serve` 提供的 HTTP / WebSocket 接口。Amai App 用它，别的客户端也可以用。内容都是 JSON，时间是 RFC 3339。

## 谁能访问

| | 这台机器上的程序 | 其他设备 |
|---|---|---|
| 地址 | `[server] listen`，默认 `127.0.0.1:7717`，只能是本机地址 | `[server] remote`，默认关闭，例如 `"0.0.0.0:7718"` |
| 传输 | HTTP | TLS 1.3，自签证书，客户端固定它的 SHA-256 指纹 |
| 令牌 | `credentials/api-token`，自动生成 | 客户端自己生成，配对时登记；这边只存散列 |

都用 `Authorization: Bearer <令牌>`。两种令牌不能互换：本机令牌从别处用不了，反过来也一样。拿到令牌就等于能在这台机器上执行命令。

`amai-agent clients list`、`clients rm <id>` 查看和撤销其他设备。撤销立即生效：已经打开的连接也不能再发请求、不再收到事件，最迟 20 秒后断开。

### 配对

不需要复制令牌：客户端发起，这台机器显示一个 8 位码，使用者在客户端输入。双方证明自己知道这个码，证明绑定了客户端看到的证书，所以中间有人时会失败。码本身从不发送。

1. 客户端生成随机令牌（至少 128 位）和 32 字节随机数，连接 `remote` 地址，记下证书的指纹。
2. `POST /v1/pair`，不带令牌：`{"name":"MacBook Pro","token_sha256":"<十六进制>","nonce":"<base64>"}` → 201 `{"id","nonce","expires_in"}`。
3. 这台机器弹出对话框显示码（后台服务在 macOS 上），或由 `amai-agent clients pair` 显示。
4. `POST /v1/pair/{id}`：`{"proof":"<base64>"}` → 200 `{"client","proof"}`。客户端核对返回的证明后保存指纹和令牌。
   码不对：403，`attempts_left` 是剩余次数；请求已结束：410。

算法与 Amai 的设备配对相同（`amai-pair-v1`），用同一份测试向量 `internal/interaction/server/testdata/pairing-proofs.json`：

```
transcript = SHA-256( 逐个接上 4 字节大端长度 + 内容：
             "amai-pair-v1"、证书指纹、token_sha256、id、客户端随机数、这边的随机数 )
key        = PBKDF2-SHA256(码：大写、去掉分隔符，O→0，I、L→1；盐 transcript；200000 轮；32 字节)
客户端证明  = HMAC-SHA256(key, "amai-pair-v1 device")
返回的证明  = HMAC-SHA256(key, "amai-pair-v1 hub" + 0x00 + client)
```

码 5 分钟内有效，最多试 3 次；同时最多 3 个请求，10 分钟内最多 10 个。

## 对话

`GET /v1/stream` 是 WebSocket。一个客户端开一条，所有会话共用。

**一轮属于服务端，不属于连接**：断线后它继续执行，重新连上会先收到到目前为止发生的事。

客户端发送：

| 消息 | 作用 |
|---|---|
| `{"session","prompt"}` | 开始一轮。可选 `retry`：替换最后一问一答；`context`：使用者正在看什么，只用于这一轮，不保存；`images`：`[{"mime":"image/png","data":"<base64>"}]` |
| `{"session","cancel":true}` | 中断 |
| `{"approval":"<id>","answer":"once"}` | 回答询问：`once` 这一次、`session` 本会话、`deny` 拒绝 |

服务端先发 `{"type":"hello","version","machine","running":{"<会话>":[事件…]}}`，`running` 里是正在执行的各轮从开始到现在的事件，文字已合并。之后是事件，都带 `type` 和 `session`：

| `type` | 内容 |
|---|---|
| `started` | 一轮开始，`text` 是提示。别的客户端发起的也会收到 |
| `text` | 回答的下一段 |
| `tool`、`tool_update` | `tool`：`{id,name,title,kind,status,input}`。更新只带变化的字段，按 `id` 合并。`status` 是 `pending`、`in_progress`、`completed`、`failed` |
| `approval` | 询问：`{id,title,detail,kind,machine,grant,expires}`。`machine` 是操作发生的设备，没有就是 Agent 所在的电脑。`grant` 说明"本会话"会包括什么，空则不能选。决定后再发一次，带 `answer`：`once`、`session`、`deny`、`expired` |
| `denied` | 没有询问就被拒绝的操作 |
| `compaction`、`notice` | 后端压缩了上下文；其他说明 |
| `done` | 这一轮结束。有回答时带 `message`，出错时带 `error`，中断时两者都有 |
| `rejected` | 只发给这个客户端：它的请求没有执行，原因在 `error` |

- 询问和对应的 `tool` 走不同的路径，先后不固定。
- 询问等 5 分钟。没有客户端连着，或最后一个断开时，按拒绝处理。
- 标题和详情里会伪装显示的字符已经转义，可以直接显示。
- 每 20 秒一次 ping。跟不上的客户端会被断开，重连即可补齐。

## 其他接口

| 接口 | 作用 |
|---|---|
| `GET /healthz` | `{"status","version"}`，不需要令牌 |
| `GET /v1/sessions?limit=` | 提过问的会话，最近用过的在前 |
| `POST /v1/sessions` | 创建：`{"workspace","backend","model","permissions"}`，都可以省略 |
| `POST /v1/warm` | 使用者可能马上要提问时，提前启动后端，不调用模型：`{"session"}`，或像上面那样创建一个新的。立即返回 202 和会话，后端随后几秒内就绪；这时来的提问会等它，不会得到 `busy`。没有用上的后端空闲 `warm_ttl` 后退出 |
| `PATCH /v1/sessions/{id}` | 换后端、模型或权限：`{"backend","model","permissions"}`，只写要改的；从下一轮起生效，返回会话。换后端而不给模型时用配置里的 |
| `DELETE /v1/sessions/{id}` | 删除会话和其中的消息；执行中返回 `busy` |
| `GET /v1/sessions/{id}/messages?after=<seq>` | 消息：`{seq,role,backend,text,status,created_at}`；回答查过 Amai 时还有 `sources`：`[{category,section,date}]` |
| `POST /v1/sessions/{id}/backend` | 换后端：`{"backend","model"}`；v0.2.0 的写法，新的客户端用 `PATCH` |
| `GET /v1/backends/{name}/models` | 可以选的模型：`{"default","models":[{"id","name","description"}]}`，`default` 是不指定时用的。要启动一次后端（约 2 秒，不调用模型），结果记一小时 |
| `POST /v1/sessions/{id}/turns` | 执行一轮并等到结束，字段同上；返回消息。客户端断开就中断，询问交给连着 `stream` 的客户端 |
| `GET /v1/memory?q=`、`GET /v1/jobs` | 读记忆、定时任务 |
| `GET /v1/settings` | 版本、机器名、各后端是否安装和登录、默认后端、权限、`remote`、证书指纹、Amai |
| `PATCH /v1/settings` | 改 `default_backend`、`permissions`、`models`（`{"claude":"…"}`）、`remote`、`amai`。写进 `config.toml`，保留注释；随后服务以新设置重新开始，连接断开片刻。有任务在执行时返回 `busy` |
| `GET /v1/amai` | 现在能不能连上 Amai：`{"enabled","tools","error"}` |
| `GET /v1/backends/{name}/setup?login=1` | WebSocket：安装后端并登录，见下 |
| `GET /v1/clients`、`DELETE /v1/clients/{id}` | 已配对的设备 |
| `GET /v1/pairing` | 只在本机：等待输入的配对码 |

`amai` 的写法：`{"enabled":true,"command":["…"]}`，或 `{"enabled":true,"url":"https://…/mcp","fingerprint":"…","token":"…"}`；令牌存进 `credentials/`，不会再返回。

`permissions` 的取值：`approve-reads`（加上类别，如 `approve-reads+edit`）、`auto`、`approve-all`、`deny-all`，含义见 [architecture.md](architecture.md#权限)。`GET /v1/settings` 的各后端里，`auto` 说明它能不能自己判断；不能的后端在 `auto` 下照常询问。

`login` 的取值：`own` 有自己的登录；`shared` 用这台机器上 Claude Code 的登录；`none` 没有；`unknown` 用到时才知道。

**安装与登录**：服务端发 `{"type":"progress","text"}`、`{"type":"open","url","code","here","paste"}`，以 `done` 或 `error` 结束。`open` 要客户端打开网页：`code` 要输入到网页里；`paste` 表示网页会给出一个码，客户端发 `{"code":"…"}` 送回来；`here` 表示网页已经在这台机器上打开。断开连接就放弃。

## 错误

`{"error":{"code","message"}}`，事件里的 `error` 相同。`code` 供程序判断：

`not_found`、`busy`、`bad_request`、`unauthorized`、`closed`、`wrong_code`、`timeout`、`canceled`、`login_required`、`not_installed`、`failed`。
