# 部署

原生运行，不需要 Docker。只有定时任务和 HTTP 接口需要常驻的 `serve`；命令行聊天不需要。

同一个数据目录只能有一个 `serve`。不要用 iCloud、Dropbox 之类同步数据目录，SQLite 会损坏；换机器用备份。

## macOS

```sh
amai-agent service install      # 安装并启动，登录后自动运行，退出后自动重启
amai-agent service status
amai-agent service uninstall    # 停止并移除，数据保留
```

它在 `~/Library/LaunchAgents` 写一个登录项（`com.amai.agent`），日志在 `~/.amai-agent/run/serve.log`。不需要管理员权限。安装时的 `PATH` 会记下来，后端执行的命令要靠它。

**升级**：换上新程序，然后 `amai-agent setup && amai-agent service install`。数据库需要时自动迁移；之前先 `backup create`，因为旧版本打不开升级后的数据库。

**卸载**：`amai-agent service uninstall`，删除 `~/.local/bin/amai-agent` 和 `~/.amai-agent`。Claude Code 在 `~/.claude/projects` 里留下的会话记录是它自己的，按目录名删除。在 claude.ai 撤销令牌，在 Amai 里撤销授权。

Mac 休眠时任务不会执行，醒来后补一次（错过多次也只补一次）。刚醒来网络还没连上没关系：真实 Claude 在断网 25 秒后自己接着完成了。

重启后要等使用者登录才会启动（LaunchAgent 的规则）。开着 FileVault 时，重启后还要有人在机器前解锁，此前 SSH 也连不上。

**工作目录在桌面、文稿、下载里时**，macOS 会要求授权，在你同意之前后台任务一直停在 `running`（实测如此；终端里运行没有这个问题）。第一次运行时留意系统弹窗，或在「系统设置 → 隐私与安全性 → 完全磁盘访问权限」里加入 `amai-agent`。程序没有正式签名，每次换新版本后可能要再授权一次。

**工作目录在别处也会碰到**：Agent 执行的命令只要读到这些文件夹（例如对整个家目录 `find`），弹窗就出现在运行 Agent 的那台机器上，命令一直等到有人回答。从另一台机器使用时，看起来就是批准之后卡住了。在那台机器上选“允许”或“不允许”都会让命令继续。把项目放在这些文件夹之外最省事。

## 长期观察（可选）

```sh
scripts/observe.sh start     # 每 5 分钟记录一次，随登录启动（macOS）
scripts/observe.sh report    # 汇总
scripts/observe.sh stop
```

只读取，不影响服务；不记录也不显示提示、回答、任务名和错误原文。记录内存、CPU、磁盘、没有退出的后端进程、Amai 是否可达；汇总里有服务和机器的重启次数、非正常退出、休眠时长、内存前后对比、任务和对话的成功与失败（按未登录、超时等分类）、晚执行、**重复执行**和逾期未执行。脚本里的路径会写进登录项，移动仓库后重新 `stop`、`start`。

## 搬到另一台机器

```sh
# 旧机器
amai-agent service uninstall
amai-agent job pause <任务>                                   # 旧机器还要继续用时
amai-agent backup create --with-credentials -o agent.age
scp agent.age 新机器:

# 新机器，先放好 amai-agent 程序
amai-agent backup restore agent.age
amai-agent setup && amai-agent doctor
amai-agent relocate <旧目录> <新目录>                          # 工作目录变了时
amai-agent job resume <任务>
amai-agent service install
```

一份加密备份只恢复一次，确认可用后删除：Codex 的登录刷新后，再恢复出来的那份就失效了，需要重新 `login codex`。

## 连接另一台机器上的 Amai

最省事的是在 Amai App 的「设置 → 助手」里连接这个 Agent，选好它能读什么，App 会签发令牌并写好下面的配置。手工做需要 Amai 0.5.0 以上，说明以它的 `docs/mcp.md` 为准：

1. 在 Hub 那台机器的 Amai 里：「设置 → 设备」允许其他设备连接，只选覆盖网络（例如 Tailscale）的地址；「设置 → 隐私」为这台机器单独添加授权，例如 `amai-agent-air`，选择范围和等级。
2. 用 `amai-hub mcp-token issue --client amai-agent-air --out <文件>` 签发令牌，经可信的途径放到这台机器的 `~/.amai-agent/credentials/amai.token`，权限 0600，删掉原来那份。证书指纹在 `amai-hub pair` 的输出里。
3. 写 `config.toml`：

```toml
[amai]
enabled = true
url = "https://<Hub 的地址>:47800/mcp"
fingerprint = "<证书指纹>"
token_file = "amai.token"
```

4. `amai-agent doctor` 显示 Amai 的工具。

令牌只属于这一台机器，不随备份迁移；`[amai]` 这段会随配置迁移，到新机器要改。撤销用 Amai 的设置，或 `amai-hub mcp-token revoke`，立即生效。

## Linux

`~/.config/systemd/user/amai-agent.service`（未实际验证）：

```ini
[Service]
ExecStart=%h/.local/bin/amai-agent serve
Restart=on-failure

[Install]
WantedBy=default.target
```

`systemctl --user enable --now amai-agent`，需要登出后继续运行时再 `loginctl enable-linger`。

## 从其他设备访问

在 `config.toml` 里打开第二个地址，然后重新启动服务：

```toml
[server]
remote = "0.0.0.0:7718"
```

它只经 TLS 提供，只接受配对过的客户端。在 Amai App 里填这台机器的地址，这台机器会显示一个码，输入后完成。没有屏幕时用 `amai-agent clients pair` 看码。撤销用 `amai-agent clients rm`。

尽量只在可信网络或 Tailscale 这样的覆盖网络里开放，可以把地址写成那个网络的地址；开机时网络比服务晚起来也没关系，服务会一直等到这个地址可用。配对过的设备等同于能在这台机器上执行命令。`listen` 只能是本机地址，没有加密，不能对外开放。

## 容器

未来可做成 OCI 镜像：二进制加 Node，数据目录挂卷即可。目前没有制作。
