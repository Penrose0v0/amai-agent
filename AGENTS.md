# 给在这个仓库里工作的 Agent

Amai Agent 在 Claude Code、Codex、Pi 之上提供会话、记忆、定时任务和迁移。先读 `docs/architecture.md`。

## 命令

```sh
make check test    # 每次改动后
make e2e           # 改动 orchestration、execution、interaction、app 后；约 20 秒，不需要账号
go test ./internal/execution/state/memory -run TestSearch
# 真实的 Claude Code 与 Codex 程序加假模型，不需要账号；改动 acpx、capability 后
AMAI_E2E_BACKENDS=~/.amai-agent/runtime go test -count=1 -run TestBackends ./e2e
# 真实 Claude 加临时的真实 Amai Hub，约 9 次调用；需要安装 Amai
AMAI_E2E_CLAUDE=~/.amai-agent/runtime go test -count=1 -v -run TestAmaiWithClaude ./e2e
```

手动试验用独立的数据目录：`./bin/amai-agent --home .amai-agent/dev …`（`.amai-agent/` 已被忽略）。不要用 `~/.amai-agent`，那是使用者的真实数据。

## 结构

三个系统，加上组装：

| 包（`internal/` 下） | 职责 |
|---|---|
| `interaction/cli` | 命令与聊天界面 |
| `interaction/server` | HTTP / WebSocket，把 Hub 的事件翻译成协议 |
| `orchestration` | 一轮对话（拼上下文、换后端交接、提取记忆）、并发的轮次与旁观者（`Hub`）、本次会话的授权、执行定时任务 |
| `orchestration/scheduler` | 什么时候执行哪个定时任务 |
| `execution` | 执行层接口；`acpx` 是唯一实现，后端差异只在其中的 `claude.go`、`codex.go`、`pi.go` |
| `execution/capability` | 提供给后端的能力，与后端无关：`mcp`（工具，都经过自己的代理）、`skill`（技能目录） |
| `execution/state` | `store`（SQLite：会话、消息、任务）和 `memory`（Markdown 记忆与检索索引） |
| `app` | 组装；唯一选择执行层实现的地方 |
| `app/home`、`app/backup` | 数据目录、配置、可移植路径；备份、校验、恢复 |
| `cmd/mock-acp` | 测试用的确定性 ACP Agent |
| `eval` | 记忆评测，不随产品发布；改动记忆或注入内容前后各跑一次，见 `docs/benchmark.md` |

依赖方向：`interaction` → `app`（打开数据目录）、`orchestration` → `execution` → `app/home`。`internal/app/layout_test.go` 检查。新的交互入口（ACP、Discord、WebUI）是 `interaction` 下的一个包，通过 `Hub` 工作。

## 不变量

- 自己库里的消息是事实源；后端的原生会话随时可以丢弃并重建。
- 后端特有的逻辑只出现在 `internal/execution/acpx`。
- 不修改使用者的 `~/.claude`、`~/.codex` 配置，不在数据目录外留文件（Claude Code、Codex 自己保存的会话除外）。
- 存进数据库的路径先经过 `home.Portable`，读出后用 `home.Expand`。
- 凭据和原始 ACPX 事件流（含账号邮箱）不进日志；凭据只进加密的备份，Codex 的登录只能移走，不能留两份。
- 不读取、不复制使用者日常 CLI 的登录。
- 定时任务宁可漏一次，不可重复执行。
- 权限只由 `internal/execution/acpx` 的 gate 决定，唯一的例外是使用者选了 `auto`，由后端先判断；没有人能回答时拒绝；判断不使用标题等模型能控制的文字。MCP 工具按代理实际收到的调用审批。
- MCP 和技能只有这里的一份配置，后端自己发现的不加载；项目的技能要先由使用者信任。
- 记忆的 Markdown 是事实源，索引可以随时删掉重建。
- 没有 Amai 时一切照常。

## 约定

- KISS、YAGNI：没有调用者的接口、选项、抽象不要加。
- 自动化测试只用模拟 Agent 和合成数据；真实模型调用要少，并记录到 `docs/verification.md`，写清是真实、模拟还是未验证。
- 升级 ACPX 或适配器：改 `internal/execution/acpx/npm/*/package.json`，在该目录 `npm install --package-lock-only`，跑 `make e2e`，再对照 `docs/architecture.md` 的"依赖 ACPX 的行为"逐条确认。
- 数据库结构变化要增加版本迁移，不改已发布的版本。
- 按功能提交，提交信息说明原因。
