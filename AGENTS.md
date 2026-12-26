# 给在这个仓库里工作的 Agent

Amai Agent 在 Claude Code、Codex、Pi 之上提供会话、记忆、定时任务和迁移。先读 `docs/architecture.md`。

## 命令

```sh
make check test    # 每次改动后
make e2e           # 改动 orchestrator、execution、cli、server、backup 后；约 20 秒，不需要账号
go test ./internal/memory -run TestSearch
# 真实 Claude 加临时的真实 Amai Hub，约 9 次调用；需要安装 Amai
AMAI_E2E_CLAUDE=~/.amai-agent/runtime go test -count=1 -v -run TestAmaiWithClaude ./e2e
```

手动试验用独立的数据目录：`./bin/amai-agent --home .amai-agent/dev …`（`.amai-agent/` 已被忽略）。不要用 `~/.amai-agent`，那是使用者的真实数据。

## 结构

| 包 | 职责 |
|---|---|
| `internal/cli` | 命令与聊天界面 |
| `internal/server` | HTTP / WebSocket |
| `internal/orchestrator` | 一轮对话：拼上下文、调用执行层、换后端交接、提取记忆 |
| `internal/execution` | 执行层接口；`acpx` 是唯一实现，也是唯一知道各后端差异的地方 |
| `internal/store` | SQLite：会话、消息、任务 |
| `internal/memory` | Markdown 记忆与检索索引 |
| `internal/mcpserver` | 提供给后端的记忆工具 |
| `internal/scheduler` | 定时任务 |
| `internal/backup` | 备份、校验、恢复；含登录时加密 |
| `internal/amai` | 可选的 Amai 连接 |
| `internal/home` | 数据目录、配置、可移植路径 |
| `cmd/mock-acp` | 测试用的确定性 ACP Agent |
| `eval` | 记忆评测，不随产品发布；改动记忆或注入内容前后各跑一次，见 `docs/benchmark.md` |

依赖方向：`cli`、`server` → `orchestrator` → `execution`、`store`、`memory` → `home`。

## 不变量

- 自己库里的消息是事实源；后端的原生会话随时可以丢弃并重建。
- 后端特有的逻辑只出现在 `internal/execution/acpx`。
- 不修改使用者的 `~/.claude`、`~/.codex` 配置，不在数据目录外留文件（Claude Code、Codex 自己保存的会话除外）。
- 存进数据库的路径先经过 `home.Portable`，读出后用 `home.Expand`。
- 凭据和原始 ACPX 事件流（含账号邮箱）不进日志；凭据只进加密的备份，Codex 的登录只能移走，不能留两份。
- 不读取、不复制使用者日常 CLI 的登录。
- 定时任务宁可漏一次，不可重复执行。
- 权限只由 `internal/execution/acpx` 的 gate 决定；没有人能回答时拒绝；判断不使用标题等模型能控制的文字。
- 记忆的 Markdown 是事实源，索引可以随时删掉重建。
- 没有 Amai 时一切照常。

## 约定

- KISS、YAGNI：没有调用者的接口、选项、抽象不要加。
- 自动化测试只用模拟 Agent 和合成数据；真实模型调用要少，并记录到 `docs/verification.md`，写清是真实、模拟还是未验证。
- 升级 ACPX 或适配器：改 `internal/execution/acpx/npm/*/package.json`，在该目录 `npm install --package-lock-only`，跑 `make e2e`，再对照 `docs/architecture.md` 的"依赖 ACPX 的行为"逐条确认。
- 数据库结构变化要增加版本迁移，不改已发布的版本。
- 按功能提交，提交信息说明原因。
