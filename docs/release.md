# 下一版（未发布）

- MCP 服务和技能在这里配置一次，Claude Code 和 Codex 都能用，见 [backends.md](backends.md#mcp)。
- Codex 使用 MCP 工具时，询问里写明工具和参数；`--allow execute` 不再连带放行 MCP 工具。
- Codex 不再带上 ChatGPT 账号里的连接器（邮件、日历、GitHub 等）和插件；需要的写进 `[mcp]`。
- 不再隐式读取 `~/.agents/skills` 和项目里未经信任的技能（此前 Codex、Pi 会读）。

配置里写了 `[mcp]` 或 `trusted_projects` 之后，**v0.2.0 不能启动**（不认识的键是错误），要退回先删掉它们。数据库没有变化。

# v0.2.0

与 v0.1.0 相比：

- 其他设备经 TLS 与配对访问（默认关闭）。[Amai](https://github.com/Penrose0v0/Amai) 0.6.0 起用它作助手的后端；接口见 [api.md](api.md)。
- HTTP / WebSocket 可以逐次审批；客户端断线不中断对话，重新连上后补齐。没有客户端连着时仍然拒绝。
- 执行层的下载、登录与常用设置可以经接口完成；提示可以带图片和只用于这一轮的上下文。
- 转发 Amai 的设备工具，由 Amai 授权与批准。
- 批准时显示所有看不见的字符。

## 从 v0.1.0 升级

先 `amai-agent backup create`，换上新程序，再运行 `amai-agent setup && amai-agent service install`。会话、记忆、任务、登录与配置保持不变。
数据库升到版本 2：**v0.1.0 打不开升级后的数据库**，要退回就从备份恢复。

## 支持范围

| | 状态 |
|---|---|
| macOS，Apple 芯片 | 已验证，提供程序 |
| macOS，Intel；Linux | 只编译过，不提供程序；Linux 没有 `service` 命令和观察脚本 |
| Windows | 不支持 |
| Claude Code | 已验证 |
| Codex | 验证过登录、独立运行、权限拒绝和迁移 |
| Claude Code 与 Codex 之间切换 | 只用模拟 Agent 验证过 |
| Pi | 只验证到"未登录"的提示 |

证据见 [verification.md](verification.md)。

## 已知限制

- Agent 执行的命令以使用者的权限运行，没有沙箱。
- Codex 可以不经询问读取工作目录以外的文件；操作被拒绝时会结束这一轮。
- 同时连着几个客户端时，询问会发给每一个，先答的生效。
- 使用者平时的 Claude Code 技能、插件、hooks、MCP 在这里不可用。
- 换一种说法或语言时，记忆检索通常找不到（[benchmark.md](benchmark.md)）。
- 从 Amai App 里完成一次真实的登录没有验证过，命令行的登录验证过。
- 程序没有 Apple 签名和公证。
- FileVault 开启时，整机重启后要有人解锁并登录，服务才会启动。
- 没有做过多日的连续运行；真实的休眠唤醒、换网络、整机重启没有测过，只有模拟。

## 发布步骤

1. `make check test`、`make e2e`、`GOOS=linux go vet ./...`、`govulncheck ./...`。
2. 检查 Git 历史和程序里没有个人数据、凭据。
3. 打标签后 `make release`，在 `dist/` 生成校验值，只上传验证过的平台。
4. 用上传的程序在另一台机器上升级一次。
