# Amai Agent

轻量、可迁移的个人 Agent Runtime。它不自己实现 Agent Loop，而是把 Claude Code、Codex、Pi 当作可替换的执行层，自己负责它们之上的部分：会话、长期记忆、定时任务、备份与迁移。

- 一段对话可以中途换后端，也可以换机器，上下文会自动交接。
- 长期记忆是 Markdown 文件，所有后端共用。
- 所有数据在一个目录里，程序是单个二进制文件。
- 独立运行。[Amai](docs/amai-integration.md) 是可选的个人记忆来源，不在线也不影响使用；反过来，Amai App 可以用它作助手，并在设置里安装它，不需要终端。

当前状态：**v0.3.0**，早期版本。在 macOS（Apple 芯片）上用真实的 Claude Code 和 Codex 验证过，包括在一段对话里来回切换。其他平台只编译过。哪些经过真实验证、哪些没有，见 [docs/verification.md](docs/verification.md)；已知限制见 [docs/release.md](docs/release.md)。

它让模型在你的电脑上以你的权限执行命令。默认逐次询问，但这是确认，不是沙箱。

## 安装

**下载**（macOS，Apple 芯片）：

```sh
curl -fLO https://github.com/Penrose0v0/amai-agent/releases/download/v0.3.0/amai-agent-darwin-arm64
curl -fL https://github.com/Penrose0v0/amai-agent/releases/download/v0.3.0/SHA256SUMS | shasum -a 256 -c
mkdir -p ~/.local/bin && install -m 755 amai-agent-darwin-arm64 ~/.local/bin/amai-agent
```

程序没有 Apple 签名和公证；用浏览器下载的会被系统拦住，先运行 `xattr -d com.apple.quarantine amai-agent-darwin-arm64`。

**从源码**：需要 Go 1.27 以上，`make install` 安装到 `~/.local/bin`。

然后（`~/.local/bin` 要在 `PATH` 里）：

```sh
amai-agent setup      # 安装 ACPX 和 claude、codex 适配器；Pi 用 `setup pi`
amai-agent login claude   # 给它自己的登录；不做也行，那就用这台机器上 Claude Code 的登录
amai-agent doctor     # 检查安装，不调用模型
amai-agent service install   # 可选：在后台运行定时任务和接口（macOS）
```

运行时需要的 Node.js 若没有会自动下载到数据目录。全程不需要管理员权限。

升级：换上新程序，再运行 `amai-agent setup && amai-agent service install`。卸载：`amai-agent service uninstall`，删除 `~/.local/bin/amai-agent`；数据在 `~/.amai-agent`，删掉之前先备份。详见 [docs/deployment.md](docs/deployment.md)。

`setup` 只写数据目录，不改 Claude Code、Codex 的全局配置。各后端的登录与限制见 [docs/backends.md](docs/backends.md)。

## 使用

```sh
amai-agent                      # 在当前目录开始聊天
amai-agent -c                   # 继续这个目录最近的会话
amai-agent -b codex             # 换一个后端开始
amai-agent run "解释这个仓库"      # 执行一次并打印回答
amai-agent run -y "修好测试"       # 允许一切，不询问
```

聊天里的命令：

| 命令 | 作用 |
|---|---|
| `/backend codex` | 让另一个后端接着这段对话 |
| `/model <名称>` | 换模型 |
| `/permissions auto` | 由后端判断，拿不准的才询问；`approve-reads` 恢复逐次询问，`approve-all` 允许一切 |
| `/remember <内容>`、`/memory [关键词]` | 写入、查看长期记忆 |
| `/sessions`、`/resume <id>`、`/new` | 管理会话 |
| 其他，如 `/compact` | 原样交给后端 |

**权限**：默认 `approve-reads`，工作目录内的读取自动允许，其他操作逐次询问：`y` 只这一次，`s` 本会话内同类操作，`n` 拒绝。嫌问得太多就用 `auto`（可以在 `config.toml` 里设为默认）：Claude Code 和 Codex 自己的审查模型先判断，拿不准的才问你，它也会判断错。没有人能回答时（管道、定时任务、没有客户端连着）不询问，直接拒绝。规则和限制见 [docs/architecture.md](docs/architecture.md#权限)。项目和你自己的 Claude Code 设置（允许规则、hooks、MCP、插件）在这里都不生效。这是确认，不是沙箱。

**记忆**：Agent 会自己检索和写入；聊天退出时还会从对话里提取值得长期保留的内容（调用一次模型，Ctrl-C 可跳过，`[memory] auto_extract = false` 关闭）。

```sh
amai-agent memory list
amai-agent memory add --kind preference "回答尽量简短"
amai-agent memory search 部署
```

**工具和技能**：MCP 服务写在 `config.toml` 的 `[mcp.<名称>]`，技能放进 `skills/`，所有后端共用。项目自带的技能要先信任它。详见 [docs/backends.md](docs/backends.md#mcp)。

```sh
amai-agent mcp list             # 各服务的工具，以及用之前是否询问
amai-agent skill list           # 当前目录能用的技能
amai-agent skill trust          # 使用当前项目里的 .agents/skills、.claude/skills
```

**定时任务**：由 `serve` 执行，它要一直运行着，用 `service install` 装成后台服务（见 [docs/deployment.md](docs/deployment.md)）。

```sh
amai-agent job add news "总结今天的 Go 新闻" -s "30 8 * * 1-5" --allow fetch
amai-agent job add check "检查构建" -s "every 2h" -C ~/code/app
amai-agent job run news         # 立即执行一次
```

任务默认只能读取。`--allow fetch,edit,execute` 按类别放开，`-y` 全部放开；被拒绝的操作会写在 `job runs` 里。

**迁移**：

```sh
amai-agent backup create -o agent.tar.gz                # 旧机器
amai-agent backup restore agent.tar.gz                  # 新机器，然后 setup、doctor
amai-agent relocate ~/code/app ~/work/app               # 工作目录换了位置时
amai-agent job resume news                              # 恢复后任务默认暂停，避免两台机器都执行
```

普通备份**不含登录凭据，也不加密**，其中有全部对话和记忆，请自行妥善保存。

连同登录一起搬到新机器，用加密的备份（先停止服务，会要求输入口令）：

```sh
amai-agent backup create --with-credentials -o agent.age
```

它只含 `amai-agent login` 建立的登录，不含你平时的 Claude Code、Codex 登录。Codex 的登录只能在一台机器上用，所以会从旧机器移走。

## 数据目录

默认 `~/.amai-agent`，用 `--home` 或 `AMAI_AGENT_HOME` 修改。

| 路径 | 内容 | 进入备份 |
|---|---|---|
| `config.toml` | 配置，带注释 | 是 |
| `memory/` | 长期记忆，Markdown，可以直接编辑 | 是 |
| `skills/` | 技能，`<名称>/SKILL.md` | 是 |
| `workspace/` | 没有指定目录时的工作目录 | 是 |
| `files/` | 你在对话里发送的文件和图片，随会话删除 | 是 |
| `state/agent.db` | 会话、消息、定时任务 | 是 |
| `credentials/` | API 令牌、Amai 令牌、Claude 令牌、MCP 服务的密钥 | 只有 Claude 令牌，且只在加密备份里 |
| `backends/` | ACPX 与执行层的本机状态，可丢弃；`codex/auth.json` 是 Codex 的登录 | 只有 Codex 的登录，且只在加密备份里 |
| `runtime/` | ACPX、适配器、Node.js，由 `setup` 重建 | 否 |
| `cache/`、`run/` | 索引、锁，可丢弃 | 否 |

## HTTP / WebSocket

`amai-agent serve` 默认监听 `127.0.0.1:7717`，令牌在 `credentials/api-token`。

```sh
T=$(cat ~/.amai-agent/credentials/api-token); U=http://127.0.0.1:7717/v1
curl -H "Authorization: Bearer $T" $U/sessions -d '{"workspace":"/path/to/project"}'
curl -H "Authorization: Bearer $T" $U/sessions/<id>/turns -d '{"prompt":"你好"}'
```

完整的接口、流式对话、审批，以及让其他设备连接的办法，见 [docs/api.md](docs/api.md)。

## 开发

```sh
make check test   # 格式、vet、单元测试
make e2e          # 真实 ACPX + 模拟 Agent，不需要账号
go run ./eval retrieval   # 记忆评测，见 docs/benchmark.md
make release      # darwin、linux 的 arm64、amd64
```

许可证：[MIT](LICENSE)。约定见 [AGENTS.md](AGENTS.md)，设计见 [docs/architecture.md](docs/architecture.md)，计划见 [docs/roadmap.md](docs/roadmap.md)。
