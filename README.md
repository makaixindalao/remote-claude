# remote-claude

把 Claude Code 放到一台 VPS 上跑，然后从任何有浏览器的设备上用它。

电脑上开了个任务，合上盖子出门，路上掏出手机接着看它写到哪了，它要执行命令时点一下批准。在设置里打开通知，做完了还会推送到手机上。任务一直在服务器上跑，和你手边这台设备开没开机、网络断没断都没关系。

网页里能聊天、批准命令、翻以前的会话、看代码改动，也能随时切到真正的终端。除了 Claude Code，也支持 Codex 等几个命令行工具。

如果你习惯在本地写代码，还可以打开同步：本地和服务器上的项目保持一致，服务器上的 Claude 改完，本地编辑器里马上就能看到。

![电脑上的对话页，Claude 正在等你批准一条命令](docs/images/desktop-chat.png)

<p align="center">
  <img src="docs/images/phone-home.png" width="31%" alt="手机上的对话列表">
  <img src="docs/images/phone-chat.png" width="31%" alt="手机上批准命令">
  <img src="docs/images/phone-chat-dark.png" width="31%" alt="手机上的深色模式">
</p>

<p align="center"><sub>截图里的项目和对话是演示数据</sub></p>

## 原理

```
浏览器（手机 / 平板 / 电脑） ──→  rcweb  ──→  tmux  ──→  claude
本地终端 ──────── mosh / SSH ────────────→  tmux
本地代码  ←───── Mutagen 双向同步 ─────→   服务器上的代码
```

- **Claude 跑在 tmux 里。** 网页关了、网断了，tmux 里的程序都不受影响，下次打开接着用。
- **网页端 rcweb 是一个 Go 程序**，React 前端一起编进去，部署就是一个文件加一个 systemd 服务。它读 Claude 的会话记录显示成聊天界面，再把你发的消息送进 tmux。所以网页和终端看到的是同一个会话，不是两套东西。
- **代码同步用的是 [Mutagen](https://mutagen.io)**，两边各有一份完整的文件，只传改动，读写都是本地速度。
- **终端连接用 mosh**，换 Wi-Fi、短暂断网后会自己恢复。

## 安装

准备一台 Linux VPS，带 systemd 就行，Ubuntu、Debian 都可以，1 GB 内存够用。SSH 登录上去，执行：

```sh
curl -fsSL https://raw.githubusercontent.com/makaixindalao/remote-claude/main/install.sh | bash
```

它会装好缺的软件和 Claude Code，问你要不要登录 Claude，再把网页端跑起来。最后会打印两样东西：网页端怎么打开、登录密码是什么；以及同步本机项目用的命令。

之后想再看一遍，在 VPS 上运行 `remote-claude`。

## 打开网页

网页端默认不对公网开放，按需要选一种：

- **电脑**：执行安装时打印的那条 `ssh -N -L …` 命令，然后打开 `http://localhost:7681`。
- **手机**：推荐给 VPS 和手机都装上 Tailscale，在 VPS 上执行一次 `tailscale serve --bg 7681`，自带 HTTPS。
- **直接开到公网**：在 VPS 上执行 `remote-claude public on`。任何设备都能直接打开，但走的是明文 HTTP。

几种方式的区别见[这里](docs/06-web.md#怎么打开)。

## 同步本地代码

不需要在本地写代码的话，这一步可以跳过。

在自己电脑上进到项目根目录，把 VPS 上打印的命令粘贴过来执行，macOS、Linux、Windows 各有一条，长这样：

```sh
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/makaixindalao/remote-claude/main/sync.sh | bash -s -- ssh://root@1.2.3.4:22/root/workspace
```

```powershell
# Windows PowerShell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/makaixindalao/remote-claude/main/sync.ps1))) ssh://root@1.2.3.4:22/root/workspace
```

第一次要输一次 VPS 密码，之后就不用了。项目会出现在 VPS 的 `~/workspace/项目名`，网页上也能看到。每个项目执行一次，停止同步就在同一个目录再执行一次，末尾加 `--stop`（Windows 是 `-Stop`），两边的文件都会留着。

如果两边同时改了同一个文件，它不会擅自覆盖，两份都留着等你处理，用 `mutagen sync list -l` 能看到是哪些。`node_modules`、`dist` 这类能重新生成的目录不同步。删除也会同步过去，所以别拿它当备份，代码该提交还是要提交。

## 常用命令

都在 VPS 上执行：

```sh
remote-claude                # 菜单
remote-claude sync-command   # 再打印一次同步命令
remote-claude password       # 看网页端密码
remote-claude status         # 运行状态
remote-claude update         # 升级
remote-claude uninstall      # 卸载，项目文件不动
```

想在本机终端里直接用 VPS 上的 Claude，或者管理多台机器，见[终端命令](docs/03-scc.md)和[网页端文档](docs/06-web.md)。

## 用之前要知道的

- 从网页的终端里新开 Claude 时默认带 `--dangerously-skip-permissions`，执行命令前不会问你；网页对话用的是输入框下面选的权限模式。另外，等你批准的命令 60 秒没人理会就会自动同意，不想这样可以在网页「设置 → 对话」里关掉。建议单独用一台 VPS，别和重要的服务放一起。
- 能登录网页端的人就能在你的 VPS 上执行命令，密码别设得太简单。
- 同步要用 SSH 密钥登录。有些服务商的系统默认关掉了它，安装时会问你要不要打开，密码登录不受影响。

## 出问题了

- 网页打不开：在 VPS 上运行 `remote-claude status`，没在运行就看 `remote-claude logs`。开到公网后打不开，多半是云服务商的安全组没放行 TCP 7681。
- 同步连不上：在 VPS 上重新运行 `remote-claude install`，它会检查 SSH 设置。
- 电脑重启后不同步了：macOS 和 Windows 会自动恢复，Linux 要执行一次 `mutagen daemon start`。
- 提示找不到命令：新开一个终端窗口。

还是不行就提 [issue](https://github.com/makaixindalao/remote-claude/issues)，贴日志前记得去掉 IP 和密码。

## 文档

[网页端](docs/06-web.md) · [代码同步](docs/01-code-sync.md) · [会话和 skills 同步](docs/04-claude-state.md) · [断线重连](docs/02-mosh-tmux.md) · [终端命令](docs/03-scc.md) · [参与开发](server/README.md)

## 友情链接

[LINUX DO](https://linux.do)：一个真诚、友善、专业的技术社区。

## 许可证

个人和其他非商业用途免费，可以随意修改和分享，分享时带上许可证和版权声明。公司内部使用、用来接活赚钱、做进收费产品都算商业用途，请先发邮件到 makaixindalao@163.com 获得授权。

正式条款是 [PolyForm Noncommercial 1.0.0](LICENSE)，以英文原文为准。提交 PR 表示你同意作者按这份许可证和商业授权使用你的代码。

本项目和 Anthropic 没有关系，Claude 是 Anthropic 的商标。
