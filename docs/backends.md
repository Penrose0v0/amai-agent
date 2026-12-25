# 后端

| | Claude Code | Codex | Pi |
|---|---|---|---|
| 安装 | `setup claude` | `setup codex` | `setup pi` |
| 程序 | 优先用已安装的 `claude`，没有才下载（约 390 MB） | 适配器自带的版本（约 390 MB） | 自带（约 170 MB） |
| 登录 | `login claude`，与平时的 Claude Code 共用 | `login codex`，与平时的 Codex 共用 | `login pi`，在打开的界面里输入 `/login`；与平时的 Pi 分开，保存在 `backends/pi` |
| 状态 | 真实验证过 | 只验证到"未登录"的提示 | 只验证到"未登录"的提示 |

`setup` 会记住当时找到的 `node` 和 `claude` 的位置，后台服务没有终端的 PATH，要靠它。升级或移动了这两个程序（例如用 nvm 换了 Node 版本）后，如果提示未安装，重新运行 `amai-agent setup`。

Claude Code、Codex 会照常把会话记录存在 `~/.claude/projects`、`~/.codex` 里，这是它们自己的行为；删掉不影响这里的会话。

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
