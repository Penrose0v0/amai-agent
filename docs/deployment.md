# 部署

原生运行，不需要 Docker。只有定时任务和 HTTP 接口需要常驻的 `serve`；命令行聊天不需要。

同一个数据目录只能有一个 `serve`。不要用 iCloud、Dropbox 之类同步数据目录，SQLite 会损坏；换机器用备份。

## macOS

保存为 `~/Library/LaunchAgents/com.amai.agent.plist`，把 `USER` 换成自己的用户名：

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>com.amai.agent</string>
  <key>ProgramArguments</key>
  <array>
    <string>/Users/USER/.local/bin/amai-agent</string>
    <string>serve</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardErrorPath</key><string>/Users/USER/.amai-agent/run/serve.log</string>
</dict>
</plist>
```

```sh
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.amai.agent.plist
launchctl bootout gui/$(id -u)/com.amai.agent        # 停止
```

Mac 休眠时任务不会执行，醒来后补一次。

**工作目录在桌面、文稿、下载里时**，macOS 会要求授权，在你同意之前后台任务一直停在 `running`（实测如此；终端里运行没有这个问题）。第一次运行时留意系统弹窗，或在「系统设置 → 隐私与安全性 → 完全磁盘访问权限」里加入 `amai-agent`。程序没有正式签名，重新构建后可能要再授权一次。把项目放在这些文件夹之外最省事。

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

接口默认只监听本机，没有 TLS。推荐 SSH 转发：`ssh -L 7717:127.0.0.1:7717 <主机>`。若要改 `[server] listen`，放在可信网络或反向代理之后。令牌等同于在这台机器上执行命令的权限。

## 容器

未来可做成 OCI 镜像：二进制加 Node，数据目录挂卷即可。目前没有制作。
