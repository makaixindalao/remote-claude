# remote-claude

**让 Claude Code 跑在你的 VPS 上，你在 Mac、手机或任何浏览器里用它。**

合上电脑它继续干活，网断了现场还在，代码两端自动同步。一条命令装好，一个命令管全部。

> **个人和非商业用途免费，商业用途需要先获得授权。** 见[许可证](#许可证)。

## 安装

准备两样东西：

- 一台 **Mac**
- 一台 **Linux VPS**（有 systemd，如 Ubuntu / Debian），知道它的 IP、SSH 端口和登录密码

在 Mac 的终端里运行：

```sh
curl -fsSL https://raw.githubusercontent.com/makaixindalao/remote-claude/main/install.sh | bash
```

装完自动进入向导，跟着回答几个问题就行：

| 步骤 | 你要做的 | 它替你做的 |
|---|---|---|
| 1. 选项目 | 输入要同步的项目编号 | 写好配置 |
| 2. 部署 VPS | 填 `root@IP:端口`，输一次 SSH 密码 | 配好免密登录，两端缺的软件都装上，部署网页端 |
| 3. 开始同步 | 确认一次 | 建立双向同步，设好开机自启 |
| 4. 登录 Claude | 按 Claude 的提示登录 | — |

中途退出没关系，重新运行 `remote-claude setup` 会接着来，做过的步骤自动跳过。

<details>
<summary>想先看代码再装 / 手动安装</summary>

```sh
git clone https://github.com/makaixindalao/remote-claude.git
cd remote-claude
./install.sh
```

命令是指向仓库的软链接，装好后不要移动或删除这个目录。
</details>

## 使用

不想记命令，直接运行 `remote-claude`，会打开菜单。

### 每天用的

```sh
cd ~/workspace/myapp
remote-claude run        # 在 VPS 上对应的目录里跑 Claude；断网、关终端都不影响，再运行一次就接回来
remote-claude open       # 在浏览器里用
remote-claude status     # 看同步状态
```

### 全部命令

| 命令 | 作用 |
|---|---|
| **开始** | |
| `remote-claude` | 打开菜单 |
| `remote-claude setup` | 安装向导，可以反复运行。换一台 VPS 用 `setup --no-env` |
| `remote-claude doctor` | 体检，哪里不对一目了然 |
| **使用** | |
| `remote-claude run [参数]` | 在 VPS 上跑 Claude，参数原样传给它，如 `run -r` |
| `remote-claude ssh` | 连上 VPS 的终端，断网不丢现场 |
| `remote-claude open` | 打开网页端 |
| `remote-claude web password` | 查看网页端的登录密码 |
| `remote-claude local` | 在本机跑 Claude，但用另一套账号 |
| **同步** | |
| `remote-claude add [目录]` | 把项目加进同步，默认当前目录 |
| `remote-claude remove [目录]` | 停止同步，两端文件都不动 |
| `remote-claude list` | 正在管理哪些项目 |
| `remote-claude sync` | 把全部同步启动起来 |
| `remote-claude sync conflicts` | 查看冲突 |
| `remote-claude autosync on` | 开机自启，自动发现新会话（向导里已问过） |
| **维护** | |
| `remote-claude web deploy` | 部署或升级网页端 |
| `remote-claude web logs` | 网页端日志 |
| `remote-claude config` | 打开配置文件 |
| `remote-claude update` | 升级 |
| `remote-claude uninstall` | 卸载 |

以前的短命令都还在：`scc` = `run`，`sshv` = `ssh`，`rcsync` = `sync`，`rcweb` = `web`，`ccv` = `local`。

## 它同步什么

| 内容 | Mac | VPS |
|---|---|---|
| 项目代码（含 `.git`） | `~/workspace/myapp` | `/root/myapp` |
| Claude 会话记录 | `~/.claude/projects/…` | `/root/.claude/projects/…` |
| Claude skills | `~/.claude/skills` | `/root/.claude/skills` |

- 项目要放在同一个根目录下（默认 `~/workspace`，向导里可以改）。
- `node_modules`、`dist`、`.venv` 这类能重新生成的不同步，规则在 [`config/ignores/`](config/ignores)。
- **两端同时改了同一个文件时，不会自动覆盖**，两份都留着等你选：

  ```sh
  remote-claude sync conflicts             # 看哪些文件冲突
  remote-claude sync resolve myapp alpha   # 以 Mac 为准；beta = 以 VPS 为准
  ```

- 删除也会同步。重要的代码请照常用 git 提交和推送，同步不是备份。

## 安全须知

用之前请先了解这几点：

- **Claude 默认不逐条询问权限。** `remote-claude run` 会带上 `--dangerously-skip-permissions`，
  Claude 可以在 VPS 上直接执行命令。请用专门的 VPS，不要放在跑着重要业务的机器上。
- **能登录网页端，就能在 VPS 上执行命令。** 网页端默认只监听 VPS 本机，`remote-claude open` 经 SSH 隧道打开。
  向导里可以选择开到公网，那样手机能直接用，但走明文 HTTP；长期在手机上用，建议改用
  [Tailscale](docs/06-web.md#怎么打开)。
- **密码和部署信息只存在本机**，在仓库目录的 `.env` 和 `server/.env` 里，已被 git 忽略，不要手动提交。
- 部署网页端时会顺带给 VPS 装终端状态栏 [zhima-statusline](https://github.com/makaixindalao/zhima-statusline)。
  不想装，在配置里设 `RCWEB_STATUSLINE=0`。

## 遇到问题

先运行 `remote-claude doctor`。

| 现象 | 处理 |
|---|---|
| 找不到 `remote-claude` 命令 | 新开一个终端窗口 |
| 公钥装不上、VPS 禁用了密码登录 | 先用服务商的控制台把 `~/.ssh/id_ed25519.pub` 的内容加进 VPS 的 `~/.ssh/authorized_keys` |
| `run` 一直停在连接中 | 在云服务商的安全组里放行 UDP 60000-61000，或改用 `remote-claude run --ssh` |
| 重启电脑后不同步了 | `remote-claude autosync on`，再 `remote-claude sync` |
| 网页上看不到新加的项目 | `remote-claude web deploy` |
| 网页端开到公网但打不开 | 在安全组里放行 TCP 7681 |

更多见 [排查文档](docs/05-troubleshooting.md)。还解决不了，欢迎提 [issue](https://github.com/makaixindalao/remote-claude/issues)，
贴日志前请去掉 IP、密码等信息。

## 卸载

```sh
remote-claude web uninstall   # 可选：删掉 VPS 上的网页端
remote-claude sync down       # 停掉同步，两端文件都保留
remote-claude uninstall       # 移除本机的命令
```

配置（`~/.config/remote-claude`）和项目文件都会保留。

## 了解更多

```
Mac                                         VPS
~/workspace/myapp  ←── Mutagen 双向同步 ──→  /root/myapp
remote-claude run  ──→ mosh + tmux ────────→  claude（断线后继续跑）
浏览器 / 手机       ──→ 网页端 rcweb ────────→  同一批 tmux 会话
```

| 文档 | 内容 |
|---|---|
| [代码同步](docs/01-code-sync.md) | 选型、忽略规则、冲突 |
| [防断连](docs/02-mosh-tmux.md) | SSH 保活、mosh、tmux |
| [run 和 local](docs/03-scc.md) | `scc` / `ccv` 的细节 |
| [会话与 skills 同步](docs/04-claude-state.md) | 能做到什么，做不到什么 |
| [排查](docs/05-troubleshooting.md) | 常见问题 |
| [网页端](docs/06-web.md) | 用法、多台机器、安全 |
| [网页端开发](server/README.md) | 本地运行和测试 |

不想走向导、要自动化部署：`cp .env.example .env` 填好后运行 `./deploy.sh`，只检测不改动用 `./deploy.sh --check`。

## 许可证

本项目采用 [PolyForm Noncommercial License 1.0.0](LICENSE)。以下是方便理解的说明，**以 LICENSE 英文原文为准**：

| 用途 | |
|---|---|
| 个人学习、研究、业余项目 | ✅ 免费 |
| 慈善、教育、公共研究机构和政府机构使用 | ✅ 免费 |
| 为上述用途修改、分发（须附上许可证和版权声明） | ✅ 免费 |
| 公司内部使用、用于有报酬的工作、对外提供付费服务、集成进商业产品 | ❌ 需要先获得授权 |

**商业授权**：请发邮件到 [makaixindalao@163.com](mailto:makaixindalao@163.com)，说明使用方和用途。

因为限制商业使用，它属于「源码可用（source-available）」，不是 OSI 定义的开源许可证。

**贡献代码**：提交 PR 即表示你有权提供这些代码，并同意作者以本许可证及商业授权的方式使用和再许可它们。

第三方依赖遵循各自的许可证。本项目与 Anthropic 没有关联；Claude 及其标志归 Anthropic 所有。
