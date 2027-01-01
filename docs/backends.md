# 后端

| | Claude Code | Codex | Pi |
|---|---|---|---|
| 安装 | `setup claude` | `setup codex` | `setup pi` |
| 程序 | 优先用已安装的 `claude`，没有才下载（约 390 MB） | 适配器自带的版本（约 390 MB） | 自带（约 170 MB） |
| 登录 | `login claude`：生成一年有效的令牌，粘贴保存。没有时使用平时 Claude Code 的登录 | `login codex`，与平时的 Codex 分开；没有浏览器的机器加 `--device-auth` | `login pi`，在打开的界面里输入 `/login`；与平时的 Pi 分开，保存在 `backends/pi` |
| 状态 | 真实验证过 | 真实验证过 | 只验证到"未登录"的提示 |

`setup` 会记住当时找到的 `node` 和 `claude` 的位置，后台服务没有终端的 PATH，要靠它。`claude` 依次找 PATH、上次记下的位置、官方安装程序用的 `~/.local/bin`，所以经 SSH 或由后台服务（在 App 里安装、登录）运行 `setup`，不会换回自带的旧版。装在别处、又从没在终端里运行过 `setup` 时找不到，在终端里运行一次就会记住。升级或移动了这两个程序（例如用 nvm 换了 Node 版本）后，如果提示未安装，重新运行 `amai-agent setup`。

Claude Code 会照常把会话记录存在 `~/.claude/projects` 里，Codex 存在 `backends/codex` 里；删掉不影响这里的会话。

各后端都能选思考强度，能选的级别随模型变化；没有选就是模型的默认。一轮进行中发来的消息，这三个后端马上就能看到；自定义后端要声明支持 `_session/steering`，否则等这一轮结束。

`amai-agent logout <后端>` 删除这里的登录。Claude 的令牌要在 claude.ai 的设置里撤销才真正失效。

后端自己的设置、hooks、MCP、技能和插件不加载，原因见[权限](architecture.md#权限)。MCP 和技能在这里配置一次，各后端相同，见下。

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

## MCP

```toml
[mcp.issues]
command = ["/path/to/server", "--stdio"]
env = { LOG_LEVEL = "error" }            # 随备份迁移
secrets = { API_KEY = "issues-key" }     # 环境变量 = credentials/ 里的文件名，不迁移；url 的是请求头
approve = ["get_issue", "list_issues"]   # 不询问就可以用的工具，其余每次询问

[mcp.docs]
url = "https://example.com/mcp"          # Streamable HTTP
token_file = "docs-token"                # credentials/ 里的文件名
```

`amai-agent mcp list` 连接每个服务并列出工具和是否询问，`doctor` 也会检查。服务进程只得到 `PATH`、`HOME` 等几个环境变量和这里写明的。任务里没有人能回答，所以只能用 `approve` 里的工具。

## 技能

一个技能是一个目录，里面有 [`SKILL.md`](https://agentskills.io)，开头写明 `description`。

- 自己的放进数据目录的 `skills/<名称>/`，随备份迁移。
- 项目里的 `.agents/skills`、`.claude/skills`：先在项目里运行 `amai-agent skill trust`。它写入 `config.toml` 的 `trusted_projects`，信任的是整个仓库；正在运行的服务要重启才知道。
- `~/.agents/skills` 和 `~/.claude/skills` 不读取；想用就复制或链接到 `skills/`。
- 标了 `disable-model-invocation: true` 的不列出，因为没有办法由使用者直接启动它。

`amai-agent skill list` 列出当前目录能用的，以及没有用的和原因。
