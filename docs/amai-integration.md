# 与 Amai 的关系

两个独立项目。Amai 拥有关于使用者的记忆；Amai Agent 拥有工作中积累的记忆。没有 Amai，Amai Agent 的功能是完整的。

## 个人记忆（已实现，未连接真实的 Amai 验证）

Amai 已有只读的 MCP Server。默认关闭，启用：

1. 在 Amai 的「设置 → 隐私」里打开 MCP，给客户端 `amai-agent` 授权需要的范围。
2. 在 `config.toml` 里：

```toml
[amai]
enabled = true
command = ["/Applications/Amai.app/Contents/MacOS/amai-mcp", "--client", "amai-agent"]
```

Amai 在另一台设备上时，改用它的 HTTP 端点，令牌放在 `credentials/amai.token`：

```toml
[amai]
enabled = true
url = "https://<主机>/mcp"
token_file = "amai.token"
```

（`command` 与 `url` 只能选一个。URL 以 Amai Hub 的实际地址为准。）

`amai-agent doctor` 会显示是否连上、提供哪些工具。

后端连接的是 `amai-agent mcp --amai`，由它转发到 Amai：

- 只转发已知的六个只读工具；能读到什么由 Amai 的授权决定。
- 会话开始时 Amai 不在线：这个后端进程没有这些工具，对话照常。它退出（空闲 2 分钟）后再次启动时重新连接。
- 中途离线：工具返回"Amai is not available"，对话继续。
- 不缓存、不复制个人记忆，也不进入备份。但后端在回答里引用的内容会作为对话保存下来。

## 实时上下文（设计，未实现）

目标：当前屏幕、选中的文字、当前窗口。建议由 Amai 提供，作为同一个 MCP Server 的新工具，这样授权、跨设备和离线处理都能沿用上面的机制，不需要第二套协议：

| 工具 | 返回 |
|---|---|
| `get_current_context` | 应用、窗口标题、选中的文字、采集时间、设备 |
| `get_current_screen` | 截图或识别出的文字 |

要点：

- **拉取，不推送**。需要时才读，不把屏幕内容持续送给模型。
- 每次返回带采集时间和设备，过期的明确标为过期。
- 需要单独授权，默认关闭。
- 屏幕内容是不可信输入，不当作指令。

Amai Agent 这边要做的只是把工具名加进 `internal/amai` 的允许列表，以及在聊天里加一个附带当前上下文的命令。等 Amai 提供之后再做。

## Amai 一键安装（设计，未实现）

Amai 的 onboarding 只需：放置二进制 → `amai-agent setup` → 注册后台服务 → 写入 `[amai]`。这些步骤都不需要管理员权限，也不需要两边共享代码。
