# 后端

| | Claude Code | Codex | Pi |
|---|---|---|---|
| 安装 | `setup claude` | `setup codex` | `setup pi` |
| 程序 | 优先用已安装的 `claude`，没有才下载（约 390 MB） | 适配器自带的版本（约 390 MB） | 自带（约 170 MB） |
| 登录 | `login claude`：生成一年有效的令牌，粘贴保存。没有时使用平时 Claude Code 的登录 | `login codex`，与平时的 Codex 分开；没有浏览器的机器加 `--device-auth` | `login pi`，在打开的界面里输入 `/login`；与平时的 Pi 分开，保存在 `backends/pi` |
| 状态 | 真实验证过 | 只验证到"未登录"的提示 | 只验证到"未登录"的提示 |

`setup` 会记住当时找到的 `node` 和 `claude` 的位置，后台服务没有终端的 PATH，要靠它。升级或移动了这两个程序（例如用 nvm 换了 Node 版本）后，如果提示未安装，重新运行 `amai-agent setup`。

Claude Code 会照常把会话记录存在 `~/.claude/projects` 里，Codex 存在 `backends/codex` 里；删掉不影响这里的会话。

`amai-agent logout <后端>` 删除这里的登录。Claude 的令牌要在 claude.ai 的设置里撤销才真正失效。

后端自己的设置、hooks、MCP 和插件不加载，原因见[权限](architecture.md#权限)。

## 配置

```toml
default_backend = "claude"

[backends.claude]
model = "sonnet"
executable = "/opt/homebrew/bin/claude"

# 任何支持 ACP 的 Agent
[backends.mine]
argv = ["/path/to/agent", "--acp"]
env = { KEY = "value" }
```

自定义后端能续接会话、使用记忆工具，前提是它实现了 ACP 的会话加载和 MCP。它的原生记忆要自己关闭。

`env` 会随备份迁移，不要把密钥写在里面。
