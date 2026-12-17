# remote-claude

[![Release](https://img.shields.io/github/v/release/makaixindalao/remote-claude)](https://github.com/makaixindalao/remote-claude/releases)
[![License](https://img.shields.io/badge/license-PolyForm%20Noncommercial-blue)](LICENSE)

在海外 VPS 上运行 Claude Code，用网页和手机开发。支持 tmux 和 Orca，Claude 支持 reclaude。

![电脑上的网页对话](docs/images/desktop-chat.png)

- **更稳定**：Claude 在海外 VPS 上登录和运行，直接从 VPS 访问 Claude，不经过本地的网络和代理；本地断网、关机，任务照样继续
- **更好用**：交互式网页，比 CLI 美观；输入在浏览器本地完成，不会像 SSH 那样打字卡顿
- **手机开发**：界面适配手机，随时发消息、批准命令、看代码改动
- **tmux 和 Orca**：默认跑在 tmux 里；VPS 上开着 [Orca](https://github.com/stablyai/orca) 时，新对话优先开在 Orca 里，Orca 里已有的 Claude 会话也能在网页上接着聊
- **reclaude**：在设置里打开，就用 reclaude 代替 claude，还能在网页上切换组织和网关
- **网页终端**：随时切到终端，和网页对话是同一个会话
- **代码同步**：本地和 VPS 双向自动同步，支持 macOS、Linux、Windows
- **其他 CLI**：Codex、Grok、Antigravity

| 对话列表 | 批准命令 | 深色主题 |
| --- | --- | --- |
| ![对话列表](docs/images/phone-home.png) | ![批准命令](docs/images/phone-chat.png) | ![深色主题](docs/images/phone-chat-dark.png) |

截图中的项目和对话是演示数据。

## 原理

```
浏览器（电脑 / 平板 / 手机） ──→ rcweb ──→ tmux / Orca ──→ claude / reclaude
本地代码 ←────── Mutagen 双向同步 ──────→ VPS 上的代码
```

- Claude 跑在 VPS 的 tmux 或 Orca 里，关掉网页、断网都不影响它运行。
- rcweb 是网页端，一个 Go 程序，内置 React 前端。它读取 Claude 的会话记录显示成对话，再把你的消息送进终端。
- 代码同步用 [Mutagen](https://mutagen.io)，两边各有一份完整文件，只传改动。

## 安装

需要一台带 systemd 的 Linux VPS（如 Ubuntu、Debian，x86_64 或 arm64），1 GB 内存够用。SSH 登录后运行：

```bash
curl -fsSL https://raw.githubusercontent.com/makaixindalao/remote-claude/main/install.sh | bash
```

脚本会：

1. 安装缺少的软件和 Claude Code，询问是否登录 Claude
2. 下载网页端，校验后注册成 systemd 服务，开机自启，只监听 `127.0.0.1:7681`
3. 显示网页的打开方式、登录密码，以及三个系统的代码同步命令

## 打开网页

| 方式 | 操作 |
| --- | --- |
| 电脑，SSH 隧道 | 运行安装时显示的 `ssh -N -L …` 命令，打开 `http://localhost:7681` |
| 手机，Tailscale（推荐） | VPS 和手机都装上 Tailscale，在 VPS 上运行 `tailscale serve --bg 7681`，自带 HTTPS |
| 公网直接访问 | 在 VPS 上运行 `remote-claude public on`，走明文 HTTP |

几种方式的区别见[怎么打开](docs/06-web.md#怎么打开)。

## 同步本地代码

不在本地写代码可以跳过。在自己电脑的项目根目录运行安装时显示的命令。

macOS / Linux：

```bash
curl -fsSL https://raw.githubusercontent.com/makaixindalao/remote-claude/main/sync.sh | bash -s -- ssh://root@1.2.3.4:22/root/workspace
```

Windows（PowerShell）：

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/makaixindalao/remote-claude/main/sync.ps1))) ssh://root@1.2.3.4:22/root/workspace
```

- 每个项目运行一次，第一次要输入 VPS 密码。项目会出现在 VPS 的 `~/workspace/项目名` 和网页上。
- 停止同步：在同一个目录再运行一次，末尾加 `--stop`（Windows 是 `-Stop`），两边的文件都保留。
- 两边同时改了同一个文件时不会覆盖，用 `mutagen sync list -l` 查看冲突。
- 不同步 `node_modules`、`dist` 这类能重新生成的目录。
- 删除也会同步，不能当备份用。

## 使用 Orca 和 reclaude

- **Orca**：VPS 上开着 Orca 就会自动接入，不用设置。没开时用 tmux。见[网页端文档](docs/06-web.md#orca)。
- **reclaude**：先在 VPS 上装好 reclaude 并登录，再到网页的设置 → reclaude 里打开“用 reclaude 代替 claude”，之后新开的对话生效。见[网页端文档](docs/06-web.md#reclaude)。

## 常用命令

在 VPS 上运行：

| 命令 | 作用 |
| --- | --- |
| `remote-claude` | 打开菜单 |
| `remote-claude sync-command` | 显示同步命令 |
| `remote-claude password` | 查看网页密码 |
| `remote-claude status` | 查看运行状态 |
| `remote-claude logs` | 查看日志 |
| `remote-claude update` | 升级 |
| `remote-claude uninstall` | 卸载，项目文件保留 |

## 安全

- 能登录网页，就能在 VPS 上执行命令。密码不要太简单，建议单独用一台 VPS。
- 等待批准的命令 60 秒后自动同意，可以在设置 → 对话里关闭。
- 从网页终端新开的 Claude 默认带 `--dangerously-skip-permissions`，执行命令前不询问；网页对话按输入框下面选的权限模式。
- 同步需要 SSH 密钥登录。VPS 关闭了它时，安装脚本会询问是否打开，密码登录不受影响。

## 常见问题

- **网页打不开**：运行 `remote-claude status`，没在运行就看 `remote-claude logs`。公网访问打不开，检查云服务商的安全组是否放行 TCP 7681。
- **同步连不上**：在 VPS 上重新运行 `remote-claude install`，会检查 SSH 设置。
- **电脑重启后不同步**：macOS 和 Windows 会自动恢复，Linux 运行一次 `mutagen daemon start`。
- **找不到命令**：新开一个终端窗口。

其他问题提 [issue](https://github.com/makaixindalao/remote-claude/issues)，贴日志前去掉 IP 和密码。

## 文档

[网页端](docs/06-web.md) · [代码同步](docs/01-code-sync.md) · [会话和 skills 同步](docs/04-claude-state.md) · [断线重连](docs/02-mosh-tmux.md) · [终端命令](docs/03-scc.md) · [参与开发](server/README.md)

## 友情链接

[LINUX DO](https://linux.do)：一个真诚、友善、专业的技术社区。

## 许可证

个人和其他非商业用途免费，可以随意修改和分享，分享时带上许可证和版权声明。公司内部使用、用来接活赚钱、做进收费产品都算商业用途，请先发邮件到 makaixindalao@163.com 获得授权。

正式条款是 [PolyForm Noncommercial 1.0.0](LICENSE)，以英文原文为准。提交 PR 表示你同意作者按这份许可证和商业授权使用你的代码。

本项目和 Anthropic 没有关系，Claude 是 Anthropic 的商标。
