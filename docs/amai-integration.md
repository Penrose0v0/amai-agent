# 与 Amai 的关系

两个独立项目。Amai 拥有关于使用者的记忆；Amai Agent 拥有工作中积累的记忆。没有 Amai，Amai Agent 的功能是完整的。

Amai App 是 Amai Agent 的界面之一：它经 [接口](api.md) 与 Agent 对话。反过来，Agent 经 Amai Hub 的 MCP Server 读取个人记忆、查看和操控使用者的设备。

## 连接 Amai

在 Amai App 里启用 Agent 时会自动接好。手动配置：

1. 在 Amai 的「设置 → 隐私 → 外部 Agent 的访问授权」里打开 MCP，点"添加授权…"，标识填 `amai-agent`，选择范围和等级上限。Amai 会同时签发令牌。
2. 在 `config.toml` 里，Amai 在同一台机器上：

```toml
[amai]
enabled = true
command = ["/Applications/Amai.app/Contents/MacOS/amai-mcp", "--client", "amai-agent"]
```

   在另一台机器上，直接经 TLS 访问，证书按指纹固定，令牌放在 `credentials/`：

```toml
[amai]
enabled = true
url = "https://<地址>:47800/mcp"
fingerprint = "<证书的 SHA-256>"
token_file = "amai.token"
```

`amai-agent doctor` 会显示是否连上、提供哪些工具。

后端连接的是 `amai-agent mcp serve amai`，由它转发到 Amai：

- 只转发已知的工具：六个读记忆的，六个用于设备的。能读到什么、能做什么由 Amai 的授权决定。
- Amai 自己的使用说明（内容由模型推断、只包含已授权的类别等）一并转给后端。
- 会话开始时 Amai 不在线：没有这些工具，对话照常。每 30 秒看一次现在提供哪些工具，所以连上、授权和撤销授权都会自动生效。
- 中途离线：工具返回"Amai is not available"，对话继续。只读的调用断线后重试一次，会改变设备的不重试。
- 没有授权、授权被撤销、等级不够：Amai 拒绝或不返回，Agent 回答不知道。
- 不缓存、不复制个人记忆，也不进入备份。但后端在回答里引用的内容会作为对话保存下来。

### 回答的出处

查过 Amai 之后，回答会带上 `sources`：读到的是哪个分类、哪个小节、哪一天。依据是工具实际返回的内容，不是模型自己的说法。只保存位置，不保存内容；客户端可以据此打开 Amai 里对应的地方。

### 两种记忆怎样配合

关于使用者本人的问题查 Amai，工作中积累的偏好和经验查自己的记忆；一个问题涉及两边时两边都查。提示里要求 Agent 不把个人记忆抄进自己的记忆，结束聊天时的提取也只保留使用者亲口说的内容。前者用真实 Claude 验证过一次，靠的是模型遵守，不是强制。

### 测试方法

`make e2e` 里的 `TestAmai` 启动**安装在本机的真实 Amai Hub 程序**，用临时目录和合成数据，经 `amai-mcp` 连接：没有令牌、总开关关闭、没有授权、已授权、等级不够、范围外、Hub 停止、Hub 重启、撤销授权。不接触正在使用的 Amai；没装 Amai 时跳过。`TestAmaiWithClaude` 再加上真实 Claude，只在指定时运行（见 `AGENTS.md`）。

### 对 Amai 记忆工具的建议

测试中看到、可以考虑的改进，都没有做：

| 现象 | 建议 |
|---|---|
| 没有配置向量服务、记忆又只有一两条时，查询里多一个没出现过的词就搜不到（"cat" 能找到，"cat name" 找不到）。加到十几条后正常 | 关键词得分在条目很少时放宽最低分 |
| 没有向量服务时，中文查询找不到英文记忆 | 预期内；可以在工具说明里提示换语言再查 |
| 无法从外部知道有没有授权，只能调用一次工具看返回 | 提供一个不需要授权的状态查询，`doctor` 就能给出准确提示 |

## 实时上下文

两条路，都由设备上的 Amai 读取，经过它的隐私规则：

- **随提示送来**：使用者在 Amai App 里提问时，App 把当时的窗口、选中的文字和屏幕文字放进这一轮的 `context`，需要时附上截图（`images`）。只用于这一轮，不保存。
- **需要时去取**：`get_current_context`、`get_current_screen`，可以指定设备。

屏幕内容是不可信输入，不当作指令。

## 设备

`list_devices`、`open_on_device`、`run_command`、`control_screen` 经 Hub 在使用者的设备上执行。授权、超时和记录都在 Amai（它的 ADR-0031、ADR-0033）：没有得到任何设备的授权时，这些工具不会出现；需要批准的，没有人回答就是拒绝。

使用者常常坐在一台机器前，而 Agent 在另一台上。所以每个后端会话开始时都告诉它自己所在电脑的名字（与 Amai 里的设备名是同一个来源），它对照随提示送来的 `Device` 就知道两者是不是同一台：东西在别的设备上时直接用这些工具，不在本机找，也不用 SSH，除非使用者点名要 SSH；没有这些工具或设备不在线时说明并停下。这靠模型遵守，不是强制。

每台设备在 Amai 的设置里有一个权限等级，决定由谁来问：

| 等级 | 谁决定 |
|---|---|
| 禁止 | 没有这些工具，或调用被拒绝 |
| 先问我 | Amai 每次都问，Agent 不再问第二遍。例外是 `deny-all`，它不放行会作用于设备的工具 |
| 与 Agent 所在电脑相同 | Agent，按它对自己的命令所用的权限，见 [architecture.md](architecture.md) 的权限一节 |

例如最高一级加 `auto`：Claude 在另一台电脑上改代码、跑测试不用批准，审查模型拿不准的才问；换成 `approve-reads`，那台电脑上的每条命令都问，与在自己的电脑上一样。Agent 自己所在的机器始终用它自己的工具。

## 由 Amai App 安装

Amai App 附带一份 `amai-agent`。使用者在引导或设置里选"装在这台 Mac 上"时，App 只用公开的命令和接口，两边不共享代码：

1. 把程序放到 `~/.amai-agent/bin/amai-agent`，运行 `service install`。之后由 launchd 运行，与 App 的进程无关。
2. 经接口选择执行层，`GET /v1/backends/{name}/setup?login=1` 下载执行层并在浏览器里完成登录。
3. 使用者选好能读哪些个人记忆后，App 在 Hub 上给 `amai-agent` 授权并签发令牌，经 `PATCH /v1/settings` 写进 `[amai]`。

不需要管理员权限和终端。App 更新后，附带的版本更新时换成新的，不换回旧的。使用者自己装的（不在 `bin/` 里）App 只连接，不更新也不停止。在 App 里移除时停止服务、收回授权，数据目录留在原处。

在另一台机器上时，使用者自己安装并打开 `[server] remote`，App 用一次性的码配对（见 [api.md](api.md)），第 3 步相同，令牌经配对后的 TLS 连接送到。
