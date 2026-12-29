# v0.3.0

Claude Code 和 Codex 用同一套工具、技能和审批，可以在一段对话里来回切换。

**请尽快升级，如果用 ChatGPT 账号登录了 Codex**：v0.2.0 里 Codex 会自己带上账号里的连接器（邮件、日历、GitHub 等）和插件，它们不经过这里的配置。这一版不再带上，需要的写进 `[mcp]`。

- MCP 服务在 `config.toml` 里配置一次，各后端相同；密钥不交给后端。见 [backends.md](backends.md#mcp)。
- 技能也只有一份：自己的 `skills/`，加上你信任的项目里的 `.agents/skills`、`.claude/skills`（`amai-agent skill trust`）。
- MCP 工具按实际收到的调用审批：Codex 的询问里现在有工具名和参数。
- 新的权限模式 `auto`：Claude Code 和 Codex 自己的审查模型先判断，拿不准的才询问。默认仍是逐次询问。
- 接口可以列出各后端的模型，并在对话中途换模型和权限，供 Amai App 在输入框旁边选择。
- 新命令：`mcp list`、`skill list`、`skill trust`；`doctor` 检查 MCP 服务和技能。

行为变化：

- `--allow execute` 不再连带放行 Codex 的 MCP 工具；任务里要用的写进该服务的 `approve`。
- 不再隐式读取 `~/.agents/skills` 和未经信任的项目技能（此前 Codex、Pi 会读）；想用就放进 `skills/`。

## 从 v0.2.0 升级

先 `amai-agent backup create`，换上新程序，再运行 `amai-agent setup && amai-agent service install`。数据库没有变化，HTTP 接口只有增加，已配对的客户端照常使用；在 App 的面板里选择模式和模型要等下一版 Amai。每个会话第一次继续时会提示换了新的后端会话，内容由保存的对话补上。

在 Amai App 里安装的 Agent 随 App 更新：Amai 0.6.0 自带的是 v0.2.0，要等带 v0.3.0 的下一版。

要退回：换回 v0.2.0 的程序，再 `service install`，数据可以直接用。但配置里写了 `[mcp]`、`trusted_projects` 或 `permissions = "auto"` 时 v0.2.0 不能启动，先删掉它们；改成 `auto` 的会话在 v0.2.0 里也不能继续，先改回来。

从 v0.1.0 升级也一样，但数据库会升到版本 2，v0.1.0 打不开，要退回就从备份恢复。

## 支持范围

| | 状态 |
|---|---|
| macOS，Apple 芯片 | 已验证，提供程序 |
| macOS，Intel；Linux | 只编译过，不提供程序；Linux 没有 `service` 命令和观察脚本 |
| Windows | 不支持 |
| Claude Code | 已验证 |
| Codex | 已验证 |
| Claude Code 与 Codex 之间切换 | 已验证 |
| Pi | 只验证到"未登录"的提示 |

证据见 [verification.md](verification.md)。

## 已知限制

- Agent 执行的命令以使用者的权限运行，没有沙箱（Codex 在 `auto` 下除外）。
- `auto` 的判断可能出错；使用者明确要求的命令，有风险也可能直接执行。
- Codex 可以不经询问读取工作目录以外的文件；操作被拒绝时会结束这一轮。
- 同时连着几个客户端时，询问会发给每一个，先答的生效。
- 使用者平时的 Claude Code 技能、插件、hooks、MCP 在这里不可用，要用的在这里配置一次。
- MCP 不支持 SSE、资源、提示词和反向询问。
- 新信任的项目，正在运行的服务要重启才知道。
- 换一种说法或语言时，记忆检索通常找不到（[benchmark.md](benchmark.md)）。
- 从 Amai App 里完成一次真实的登录没有验证过，命令行的登录验证过。
- 程序没有 Apple 签名和公证。
- 命令读到桌面、文稿、下载文件夹时，macOS 在运行 Agent 的机器上弹窗，回答之前命令停着，见 [deployment.md](deployment.md#macos)。
- FileVault 开启时，整机重启后要有人解锁并登录，服务才会启动。
- 没有做过多日的连续运行；真实的休眠唤醒、换网络、整机重启没有测过，只有模拟。

## 发布步骤

1. `make check test`、`make e2e`、`GOOS=linux go vet ./...`、`govulncheck ./...`。
2. 检查 Git 历史和程序里没有个人数据、凭据。
3. 打标签后 `make release`，在 `dist/` 生成校验值，只上传验证过的平台。
4. 用上传的程序在另一台机器上升级一次，按下面验收。

### 日常环境的验收

先记下升级前的校验和（配置、登录、令牌），备份，升级后逐项确认：

1. `doctor` 全部正常，配置和登录的校验和没有变，服务只运行一个。
2. Amai App 不用重新配对就连上；一次普通提问，一次用到个人记忆。
3. 在 App 里让它执行一条命令：询问显示命令，拒绝和批准各一次。
4. Claude Code → Codex → Claude Code，仍记得前文；Codex 的会话记录里没有 `mcp__codex_apps`。
5. 重启服务后，App 自己重新连上，会话可以继续。
6. 退回上一版再升上来一次，数据照常。
7. 删掉测试用的会话。
