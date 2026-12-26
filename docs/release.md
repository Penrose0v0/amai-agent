# 发布清单：v0.1.0 Alpha

没有发布，也没有打标签。全部打勾并由使用者确认后才发布。

## 支持范围

| | 状态 |
|---|---|
| macOS，Apple 芯片 | 已验证 |
| macOS，Intel | 只编译 |
| Linux，arm64 / amd64 | 只编译；没有 `service` 命令和观察脚本 |
| Windows | 不支持 |
| Claude Code | 已验证 |
| Codex | 见 [verification.md](verification.md)；跨执行层切换未验证 |
| Pi | 只验证到"未登录"的提示 |

证据和未验证的部分见 [verification.md](verification.md)。

## 发布前

- [x] `make check test`、`make e2e`、`GOOS=linux go vet ./...`
- [x] 权限审查：后端的设置文件不能绕过审批
- [x] 安装、升级、卸载流程（[deployment.md](deployment.md)）
- [x] 普通备份不含登录；含登录的备份加密
- [ ] 使用者自己的 Amai：授权、读取、离线恢复
- [ ] Codex 登录并独立运行
- [ ] 从 Pro 到 Air 的真实冷迁移，含登录
- [ ] Air：休眠唤醒、断网恢复、整机重启
- [ ] Air 连续七天观察，`observe.sh report` 重复 0、逾期 0，内存没有持续增长
- [ ] 选择许可证（现在没有，等于保留所有权利）
- [ ] 决定仓库地址；`go.mod` 的模块名现在是 `amai-agent`

## 发布

1. `git tag v0.1.0-alpha.1`，`make release`，`dist/` 里四个程序。
2. 生成校验值：`shasum -a 256 dist/*`。
3. macOS 程序没有 Apple 签名和公证：从浏览器下载的会被拦住，说明里写明用 `xattr -d com.apple.quarantine`，或从源码构建。
4. 发布说明写明上面的支持范围、已知限制和"这是确认，不是沙箱"。

## 已知限制

- Agent 执行的命令以使用者的权限运行，没有沙箱。
- HTTP / WebSocket 不能逐次审批，只能按类别预先放开。
- 使用者平时的 Claude Code 技能、插件、MCP 在这里不可用。
- 换一种说法或语言时，记忆检索通常找不到（[benchmark.md](benchmark.md)）。
- FileVault 开启时，整机重启后要有人解锁并登录，服务才会启动。
