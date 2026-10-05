# rcweb —— 浏览器里用 VPS 上的 Claude

`scc` 解决的是「人坐在 Mac 前」。rcweb 解决的是「人不在 Mac 前」：手机、平板、别人的电脑，
开个浏览器就能接着用 VPS 上的 Claude：在页面里和它聊、批准它要跑的命令，随时切到同一个会话的终端，
翻会话记录，它做完了或者等你时推送到手机。

它是跑在 VPS 上的一个 Go 程序（`server/`），前端（`server/ui/`，React + shadcn/ui）编进同一个二进制，
部署就是拷一个文件加一个 systemd 服务。

## 部署

```sh
cp server/.env.example server/.env   # 改 RCWEB_PASSWORD（登录密码）
rcweb deploy                         # 构建前端 + Linux 二进制 → 上传 → systemd 服务 → 健康检查
```

`deploy` 需要本机有 `go` 和 `npm`；VPS 上什么都不用装。主机、项目根目录、项目列表、claude 路径
都从 `~/.config/remote-claude/config` 推导，写进 VPS 的 `/etc/rcweb.env`（0600）；`server/.env`
里写了的键以它为准。改密码 = 改 `server/.env` 再 `rcweb deploy`，所有已登录的浏览器会一起失效。

`deploy.sh` 部署新 VPS 时也会顺带做这一步，默认开到公网 IP（见下面「怎么打开」），`--no-public` 则只监听回环。

其余：`rcweb status | logs [-f] | restart | stop | start | uninstall`。

## 怎么打开

监听地址由 `server/.env` 的 `RCWEB_LISTEN` 决定。能登录的人就能在 VPS 上以 root 跑命令，开到公网前想清楚。

| 方式 | 做法 |
|---|---|
| 公网 IP 直连（`deploy.sh` 默认） | `RCWEB_LISTEN=0.0.0.0:7681`，浏览器开 `http://<VPS IP>:7681`。`rcweb deploy` 会放行 VPS 上开着的 ufw / firewalld，再从本机连一次确认；云厂商的安全组要自己去控制台放行 TCP 7681 |
| 临时隧道 | `RCWEB_LISTEN=127.0.0.1:7681`，`rcweb tunnel`，浏览器开 `http://localhost:7681` |
| Tailscale | 同上只监听回环，VPS 上执行一次 `tailscale serve --bg 7681`；手机 / 其他电脑装上 Tailscale，开 `https://<机器名>.<tailnet>.ts.net` |

公网直连走的是**明文 HTTP**：密码和登录 cookie 在路上都看得见，别在公共 Wi-Fi 上用；
要加密就用 Tailscale（自带 HTTPS），或者前面再挂一层 HTTPS 反向代理。
`deploy.sh` 在公网模式下要求登录密码至少 12 位（自动生成的是 20 位）。

安全上还有几层：密码登录换 HttpOnly + SameSite=Strict 的 cookie（签名 key 由密码派生，服务端不存会话）；
会改状态的请求和所有 WebSocket 都校验 Origin；同一来源 IP 密码连错 10 次冷却 10 分钟（按 IP 计，
公网上别人乱试不会把你锁在外面；IPv6 按 /64 算）；子进程（claude、tmux、shell）
的环境里摘掉了 `RCWEB_*`，密码不会漏进 Claude 跑的命令。

## 三种用法

**网页对话**（只有 Claude）：页面上是聊天界面 —— 消息流、工具卡片、权限卡片、输入框，底下跑的是 tmux 里一个
普通的交互式 `claude`。所以它和终端是同一个东西的两种看法：右上角「终端」切过去就是这个 TUI，终端页右上角「对话」切回来。
rcweb 重启、页面关了、网断了都不影响它（见下面「终端」）。

- **看**：rcweb 读 claude 自己写的会话文件（`~/.claude/projects/…/<ID>.jsonl`，路径是 hook 报的），
  新追加的行转成消息推给页面。一个内容块出现一次，不像以前那样逐字流出来；在干嘛（思考中 / 正在运行 Bash）由 hooks 报。
- **说**：输入框里的字用 `tmux load-buffer` + `paste-buffer -p`（括号粘贴：多行、长文本、引号原样进去）打进 TUI，
  再按回车。Claude 正在干活时照样能发，TUI 自己排队。TUI 里弹着对话框（没有输入框）时不打，先把那个对话框处理掉（见下面「终端里的对话框」）。
- **批**：要批准的工具、Claude 的提问（AskUserQuestion）、计划审批（ExitPlanMode）在页面上弹卡片，
  点「允许 / 总是允许 / 拒绝」、选答案。做法是 `PermissionRequest` hook 挂一个阻塞的 curl，rcweb 等页面上点了
  才把决定当 hook 的输出回给 claude（Opus 这类模型 TUI 里会同时弹着同一个框，网页上答了它那边也就关了）。
  终端页开着（在前台）时、rcweb 重启了、连不上时 hook 什么也不回，TUI 照常自己问（下一条）。
- **终端里的对话框**：TUI 自己弹的选择列表 —— 没挂 hooks 的 claude 要批准工具、上一条里交给 TUI 问的请求、
  终端里的提问、`/model` 这类列表。rcweb 从窗格里把它认出来（标题、正文、问句、编号的选项；比一屏高的连滚动历史一起取），
  对话页上显示成一张卡，字是终端里的原话；点哪一项（或者按数字）就在终端里把光标挪过去回车 —— 按之前确认终端里还是
  页面上看到的那个对话框、光标确实到了那一项。认不出来的（要打字的、没有编号选项的）还是提示「去终端处理」。
- **超时自动同意**：权限确认等够了时间（默认 60 秒，`#/settings/chat` 里改，可以关）没人处理，rcweb 替你同意 ——
  网页上的权限卡片回「允许」，终端里的确认框（问句是 `Do you want to …?`、第一项是 `Yes`）选 Yes，只同意这一次，
  不选「以后都允许」。不开着页面也照样数（服务器上数的）；卡片上有倒计时，点「先别自动同意」这个请求就一直等你
  （只记在内存里，rcweb 重启后会重新数）；终端页在前台开着时不数，离开后重新数。提问、审批计划、`/model` 这类选择不会自动选。
  同意了什么记在 rcweb 的日志里（`journalctl -u rcweb | grep 自动同意`），开着的对话页会提示，页面关着时发一条通知。
  **注意**：跳过权限（bypass）模式下还会问的只剩 claude 对危险操作的检查（比如 `rm` 的路径可能是空的），它们也一样到点同意。
- **中断** = 按 Esc；**切模型 / effort** = 打 `/model <名字>`、`/effort <档位>`（它问「换了要整段重读，确定吗」时替你选是）；
  **切权限模式** = 按 Shift+Tab 直到状态栏对上（`default` `acceptEdits` `plan` `auto` `bypassPermissions`；
  网页对话的 claude 起的时候带了 `--allow-dangerously-skip-permissions`，随时能切到 bypass）。
  TUI 的 `/model`、`/effort` 会顺手存成「以后新会话的默认值」（写 `~/.claude/settings.json` 的 `model`、`modelSettings`），
  网页上切只该影响这个对话，所以 rcweb 切完把这两项改回原样（只动这两个键，别的键、顺序、缩进不变）。
- 输入框打 `/` 弹出命令菜单（这个项目下 claude 的全部命令：内置、skills、自定义命令），另有网页自己的
  `/exit`（结束对话 = 关掉这个 tmux 会话）、`/resume`、`/terminal`。会弹选择列表的命令（不带参数的 `/model`、`/config`…）
  在终端里用。↑ / ↓ 翻输入历史（`~/.claude/history.jsonl`，TUI 自己记的）。
- Claude 猜你下一句要说的（TUI 输入框里那句淡色的字）也显示在网页输入框里，按 Tab 采纳。rcweb 是从 TUI 的窗格里读的，
  对话页开着时一秒多看一次；`Try "…"` 那种使用提示不算。
- **Claude 在忙时发的消息**：输入框照常能发，不另外提示。发出去的消息先接在对话最下面，
  一条一条标状态：「发送中」（rcweb 还在往终端里打）→「排队中」（终端收下了，Claude 还没看到）→ 进记录。
  它做完手上这一步（下一次工具调用回来）就会插进这一轮，气泡下面标「中途送达」；要是这一轮说完了还没插进去，就当新的一轮发出去。
  这些都是读会话文件里 claude 记的 `queue-operation`（排队 / 出队 / 插进这一轮）和 `attachment/queued_command`（插进去的那条）。
  会话记录页同样显示「中途送达」。
- **提问**（AskUserQuestion）：卡片一次一题，上面的小标签既是题目也是回顾（选好的写在标签上），单题单选点一下就答了；
  等你回答时记录里不再重复这个问题，答完收成一行「标签：答案」，点开看每题选了什么、没选什么。
- **子代理**：对话页列出还在跑的子代理（类型、描述、最近一步、跑了多久，后台的会标出来），点开就地看它自己的过程；
  工具卡片里 Agent 调用点「子代理的过程」也能看（会话记录页一样）。数据是 `<会话>/subagents/agent-*.jsonl`。
- **模型和 effort 跟会话实时一致**：网页对话的 claude 起的时候通过 `--settings` 换了一个状态栏命令 —— 先把 claude 给状态栏的
  JSON（`model.id`、`effort.level`、`context_window.context_window_size`）转给 rcweb，再交给你自己配的状态栏命令，TUI 上看起来和原来一样。所以在终端里切的、
  经确认框切的也会马上反映到页面上；以前起的会话没有这个，退回读会话文件（每条回复带着实际用的 effort，`/model` `/effort` 有回显）。
- 模型 / effort / 权限模式都显示具体的值：模型写 `Opus 5.5 (1M)` 而不是「Default」；实际回复的模型（会话文件里的 `model`）
  和选的不一样时标黄带 ⚠；effort 没选时写这个模型实际用的那一档；`default` 写成「default · 每次都问」。
  可选的模型和各自默认的 effort 是 `/api/catalog` 起一个短命的 `claude --print` 挨个问出来的（按项目缓存 10 分钟，第一次要二十来秒）。
- 新对话用什么在「设置 → 对话」里定，每一项都可以是「和上次一致」。「上次」记的是会话里实际用上的具体模型
  （比如 `Opus 5.5 (1M)`，不是别名 `opus`）和 effort。
- 底部状态栏多一段上下文用量（按最近一条回复的 usage 算，和 statusline 一样）。窗口多大以状态栏 JSON 为准；
  老会话没有就看模型带不带 `[1m]`；换到这个模型以后用到过 20 万以上的（压缩过回落了也算）只能是 1M 窗口。
- 对话的 ID 就是 tmux 会话名。rcweb 起的、挂着 hooks 的 claude 都算对话 —— 会话记录页「终端里继续」开的也一样，侧栏「对话」里都有。
- 新对话第一次进某个目录时 claude 会问信不信任，在网页上选了这个项目就是信任，rcweb 替你选「是」。

**终端**：xterm.js 接 `tmux attach`，里面跑的是完整的 Claude TUI（Codex / Grok 同理），所有交互命令都能用。
tmux 会话是用 `systemd-run --scope` 起的，不在 rcweb 服务的 cgroup 里：页面关了、手机锁屏、rcweb 重启了，
里面的 claude 都照跑，重新打开就是再 attach 一次。手机上终端下面有一排 Esc / Tab / ⇧Tab / 方向键 / ^C。

- **新对话**（侧栏顶上、项目旁边的 +、首页、项目页）：选项目和 CLI，每次都新开一个 tmux 会话。
  Claude 是网页对话（发出第一条消息时起）；Codex / Grok 没有网页对话，点「开始」直接进终端。
  Claude 和 Grok 预先定好会话 ID（`--session-id`），会话名是 `cc-<目录名>-<ID 前 8 位>`
  （Grok 是 `gk-`），和会话记录页「终端里继续」拼出来的一样，所以记录和终端对得上；Codex 没有这个参数，名字后面接一段随机的。
- **项目页的「终端」**接回这个项目共用的 `cc-<目录名>`，和 Mac 上 `scc` 接回的是同一个会话。
- 侧栏和首页列出所有 tmux 会话：认得出里面跑着 Claude / Codex / Grok 的在「对话」里（不管是不是 rcweb 起的，见下面「扫 tmux」），
  别的（shell、跑着别的程序的、Remote Control 的 `claude-rc`）在「终端」里，点进去就接上。每一条都写着多久没动静了。

rcweb 起的 Claude 会报自己的状态：起的时候用 `--settings` 额外挂一组 hooks（不碰 `~/.claude/settings.json`，
那里的 hooks 照常一起跑），每个事件把 claude 给的 JSON POST 回本机的 `/api/hook`：

| 事件 | 状态 |
|---|---|
| 你发了话（UserPromptSubmit）、开始跑 / 跑完一个工具（PreToolUse / PostToolUse） | 运行中（网页对话里显示在跑哪个工具） |
| 要你批准工具（PermissionRequest）、它提问 / 要你审批计划（AskUserQuestion / ExitPlanMode）、Notification | 等你回答 |
| 这一轮做完（Stop） | 已完成，打开对话 / 终端看过就变空闲 |
| 这一轮做完了，但还有后台的命令（`run_in_background`，TUI 底下的 `· N shells`）、监视（Monitor，`· N monitor`）或子代理在跑 | 后台运行中，都跑完了变已完成 |
| 这一轮因为 API 出错停了（StopFailure） | 出错 |
| 退出（SessionEnd），或 tmux 会话没了 | 不再显示 |

- 侧栏、首页、项目页、会话记录页都按这个标状态；终端页页头也有。标签页标题和图标上有「● 等你回答」。
- 按 Esc 打断一轮不会触发任何 hook：状态是运行中、终端却 90 秒没有任何输出，就当它停了（空闲）。网页对话里点「中断」直接改成空闲。
- `/api/hook` 不走登录：只收本机来的、不经过代理的请求，而且要带 `~/.local/state/rcweb/hook-header` 里的 token
  （首次启动时生成，curl 用 `-H @文件` 读，token 不出现在进程参数里）。
- 不是 rcweb 起的 claude（Mac 上 scc 开的 `cc-<目录名>`、手动在 tmux 里开的）没挂 hooks，状态靠扫（见下面）。
  Codex 的 hooks 要在它的配置里登记信任、Grok 只读全局的 hooks 目录，都没法按次挂，所以这两个的状态也是扫出来的（读它们自己的会话记录）。
- hook 回调的地址是 claude 起的时候定下的：之后改了 `RCWEB_LISTEN` 的端口，已经在跑的会话就报不上来了（新开的正常）。

**扫 tmux**：rcweb 每 15 秒（开着页面时每 10 秒）把 tmux 会话过一遍，顺着每个窗格的进程往下找，认出里面跑的是哪个 CLI：

- **Claude**：它自己在 `~/.claude/sessions/<进程号>.json` 里记着会话 ID、目录和状态（busy / idle / waiting），rcweb 照着记。
  认出来以后和 rcweb 起的一样当网页对话用：看记录、发消息、切模型和权限模式、收「做完了 / 等你回答」的通知。
  只是没有 hooks：要批准的工具在 TUI 里问，对话页上显示成「终端里的对话框」那张卡（见上），状态最多晚一个扫描周期（对话页开着时一两秒）。
  它记的 busy 也包括「这一轮完了、只剩后台的子代理在跑」，所以另外对着会话文件看这一轮收尾了没有，收尾了算后台运行中；
  后台只剩命令 / 监视（Monitor）时它记的是 shell，同样算后台运行中。后台的也都完了才标已完成、发通知。
  在干嘛它自己也不记，同样对着会话文件看：这一轮里有还没回结果的工具调用就是「正在运行 Bash」，最后一条是写出来的字就是「正在回复」，其余算「思考中」。
- **Codex / Grok**：没有网页对话，点进去是终端，但状态、在干什么、健康状况都从它们各自的会话记录里读得出来：
  - Codex 读会话文件 `rollout-*.jsonl` 的最后一截：`task_started` / `task_complete` / `turn_aborted` 是一轮的头尾，
    发出去还没回来的工具调用就是「在干什么」（运行哪条命令、改哪个文件），`token_count` 里有上下文用量和账号限额。
    Codex 的 TUI 只是个客户端（干活、写文件的是常驻的 app-server），进程和文件对不上号：命令行上有 `resume <ID>` 就按它，
    否则找同一个目录下、这个进程起来以后动过的那份 TUI 会话 —— 同一个目录同时开两个没带 ID 的 Codex 可能认串。
  - Grok 的 `~/.grok/active_sessions.json` 记着进程号对应哪个会话；会话目录里 `events.jsonl` 有一轮的头尾、阶段
    （等模型 / 思考 / 回复 / 跑工具 / 等批准）和工具的起止，`signals.json` 有上下文用量。
  - 列表里写着「运行中 · 运行 cargo test」这样的一句；等你批准 / 选择时标「等你回答」；做完、等你、出错同样发通知。
    健康状况：模型、上下文和限额用了多少写在首页卡片和终端页页头；限额用完 / 上一轮出错标红，限额或上下文快满、
    标着在跑但终端 3 分钟没刷新（可能卡住了）标黄，原因悬停可见。终端页右上角菜单能跳到它的会话记录。
  - 还没说过话（没有会话记录）的 Codex、以及没有 `sessions` 文件的老版本 Claude：只标出是哪个 CLI，
    终端 10 秒内有过输出算运行中，否则空闲。
- `claude rc`（Remote Control）和 `claude --print` 不算对话。

**关掉对话和终端**：侧栏每一条悬停出的 `…`、首页卡片右上角的 `…`、对话页和终端页右上角的菜单里：

- 对话：「结束对话」关掉 tmux 里的 claude，会话记录还在，之后能续；「删除对话」再把会话记录挪进回收站（同下面的「删除」）。
- 终端：「关闭终端」= `tmux kill-session`。里面什么都没在跑（空 shell）直接关，跑着东西的先问一句。
  Remote Control 的 `claude-rc` 要到设置里关。
- **闲置的终端自动关**（设置 → 终端，默认 1 天，可以改成不自动关）。只关确实闲着的：没有人连着（网页终端开着也算连着）、
  只有一个窗口一个窗格、里面是个交互式 shell 而且它底下什么都没在跑（后台任务也算在跑）或者程序已经退出只剩空壳、
  这么久既没人操作也没有输出。对话（Claude / Codex / Grok）不会被自动关。快到时间的在侧栏里写着「N 小时后自动关闭」，
  接进去用一下就重新计时。关了哪个记在 rcweb 的日志里（`journalctl -u rcweb`）。

**会话记录**：按项目浏览 `~/.claude/projects/` 下的全部会话（含 worktree 里的），Codex / Grok 的也在。

- 正在某个 tmux 里跑的会话，页头是「打开对话」（没挂 hooks 的是「接回终端」）；没在跑的 Claude 会话，底下的输入框里
  打字就起一个网页对话接着它（`--resume`，回到会话原来的目录），也可以「终端里继续」。
- 右上角三个开关：思考展开；工具调用「合并 / 半开 / 全开」（合并 = 连续调用收成「读了 3 个文件」一行；
  半开 = 这一行点开了的样子，下面一个调用一行，参数和输出还收着；全开 = 每个调用都展开，输出全部显示）；
  右侧终端（在会话的工作目录里开一个 shell `sh-<目录名>`，关掉面板它也还在，配色跟页面主题走）。
- Claude 问过你的问题（AskUserQuestion）显示成一颗颗「鹅卵石」按钮，标出当时选了哪个
  （合并模式下收成一行「问了你 2 个问题 「蓝色」「Web, iOS」」，点开看全部选项）。
- 回复里的代码块是独立卡片（语言名 + 复制按钮 + 高亮），```mermaid 画成流程图；
  提到的文件路径（`server/usage.go:38` 这种）可以点，在右半屏打开，带行号、高亮、跳到那一行。
  工具卡片里 Read / Edit / Write 的路径也能点。能打开的文件限制在 `RCWEB_ROOT` 下。
- 模型换了的地方插一行「下面由 Opus 4.8 回复（之前是 Opus 5.5）」：实际回复的模型以 API 应答里的 `model` 为准。
- 底部常驻一行状态栏 `5h 21% ↻38m │ 7d 4% ↻6d22h`，读 `~/.claude.json` 里 Claude Code 自己缓存的额度，
  不为这个额外发任何请求；没有这份缓存时不显示。

## 文件和图片

对话的输入框和终端页都能传文件，三种加法：

- **回形针**：输入框左下角 / 终端页页头的「上传」。手机上从这里选照片、拍照、选文件，可以一次选好几个。
- **粘贴**：截图、网页上「复制图片」、在 Finder / 资源管理器里复制的文件，⌘V / Ctrl+V。
  从表格、网页、Word 里复制的一段照常粘成文字（浏览器会顺带塞一张渲染出来的图，不当文件）。
- **拖进来**：拖到窗口任何地方，松手就加上 / 传。文件夹不行，先打个压缩包。

传到 VPS 的 `~/.local/state/rcweb/uploads/<id>/<原文件名>`（单个 100 MB 以内，30 天后自动删）。Claude 起的时候用 `--add-dir`
把上传目录加进去了，不开跳过权限时读它也不问你。粘贴的截图浏览器都叫 `image.png`，这里按时间改名成 `paste-20260924-153012.png`。

- **对话里**：选中就开始传，附件上有进度，可以接着打字；按发送时没传完的等它传完，传失败的点「重试」或者去掉。
  可以只发附件不打字，一条最多 20 个。打进 TUI 的消息末尾附一段 `<attachments>` 列出每个文件在服务器上的路径，
  Claude 自己去读（图片它用 Read 打开看，PDF、日志、代码、压缩包都行）。对话和会话记录里附件显示在那条消息上面：
  图片是缩略图，文件是一张小卡片，点开是原文件（图片、纯文本在新标签页里看，别的下载；整页沙箱化，传上来的 HTML / SVG 跑不了脚本）。
  过了 30 天只剩名字。
- **终端页**：传完把服务器上的路径打进终端（空格之类用反斜杠转义，和把文件拖进本地终端一样），跟着写你要它干什么就行。
  Claude 看到图片路径会直接当成图片附上（`[Image #1]`）。

## Codex 和 Grok

VPS 上装了 `codex`（OpenAI Codex CLI）或 `grok`（Grok Build），新对话里就能选它们（只有终端，没有网页对话），会话记录里也有它们的会话，
没装的在页面上不出现。列表里 Codex / Grok 的会话带个小标签，项目页可以按 CLI 筛。

| | 会话记录从哪读 | 终端里跑 |
|---|---|---|
| Codex | `~/.codex/sessions/年/月/日/rollout-*.jsonl`，按记录里的 cwd 归到项目 | `codex [resume <ID>]`，会话名 `cx-<目录名>` |
| Grok | `~/.grok/sessions/<编码过的 cwd>/<ID>/updates.jsonl` | `grok [--session-id <ID>] [--resume <ID>]`，会话名 `gk-<目录名>` |

- 在项目子目录里开的 Codex / Grok 会话也算这个项目；子代理的内部线程不单列。
- 工具调用按 Claude 的样子显示（命令是 Bash、改文件是 Edit / Patch 的 diff）。
- 删除挪进 `~/.codex/.rcweb-trash/`、`~/.grok/.rcweb-trash/`。rcsync 只同步 Claude 的会话，Codex / Grok 的记录只在 VPS 上。
- 网页终端开关 `RCWEB_TERM_SKIP_PERMISSIONS` 对三者都生效：Claude 补 `--dangerously-skip-permissions`，
  Codex 补 `--dangerously-bypass-approvals-and-sandbox`，Grok 补 `--always-approve`。
- 这两个暂时没有运行状态和通知（见上面「终端」）。

## 改动记录

会话记录里，每轮末尾有一张卡片列出这一轮改了哪些文件、各 `+N -M` 行
（Claude 的 Edit / Write、Codex 的 Patch、Grok 的改文件都算；没跑完的、出错的不算）。
点一个文件，右半屏打开 diff：

- 默认是**工作区**（标题「main → 工作区」）：`git diff HEAD`，未提交的全部改动，含没跟踪的新文件。
  点的那个文件展开并滚过去，其余收着，点文件名展开。没改的长段收成「N 行未改动」，点开能一直展开到头。
- 标题上的下拉切到**这一轮**：只看这一轮对话里工具改了什么。点的文件在工作区里已经没有改动（提交过了）、
  或者目录不是 git 仓库时，自动用这个。
- 每处改动上下各带 3 行没改的，带行号。Claude 的 diff 用它自己给的；只有前后片段的（Grok 之类），
  在现在的文件里找到那段补上行号和上下文，找不到（之后又改过）就只显示片段。工具卡片里的改动也是这样显示。
- 只看 `RCWEB_ROOT` 下的仓库；仓库根目录在 `RCWEB_ROOT` 外面的不给看。

## 设置

侧栏底部「设置」，分五页：**外观**只记在当前浏览器里；**对话**、**通知**、**reclaude**、**Remote Control** 存在 VPS 上
（`~/.local/state/rcweb/settings.json`），所有浏览器看到的是同一份。

### 外观

`#/settings`：主题、字体、字号，改了当场生效（手机和电脑各设各的）。

- **界面字体**：Geist（默认）、Inter，或者系统字体（苹方 / 微软雅黑 / 思源黑体）、衬线（宋体 / 思源宋体）。
- **代码字体**：代码块、工具输出、网页终端共用。系统等宽（默认）、JetBrains Mono、Fira Code、Geist Mono。
- 两处都能选「自定义」，填本机装的字体名，逗号隔开可以写好几个。浏览器里找不到会当场提示；
  Chrome / Edge 桌面版在 HTTPS 或 localhost 下还能「列出本机字体」来挑。Safari 不让网页用用户自己装的字体。
- **正文字号** 12–20px（默认 14），界面上其余的字按同样比例缩放，间距和图标不变；**终端字号**单独调（默认 13，触屏 12）。
- 内置的几款只编进了拉丁字形，中文照样用系统字体；选中了才下载。

### 对话

`#/settings/chat`：新的网页对话一开始用什么模型、effort、权限模式。每一项都可以是「和上次一致」（跟着上次在输入框里选的走），
effort 还可以「跟着模型」（不指定，用模型自己的那一档）。开始以后在输入框下面照样能换。

### 通知

`#/settings/notify`：Claude（网页对话 / 终端里的）**完成**这一轮、**等你回答**（批准命令、回答问题、审批计划）、**出错**时提醒你，
三种各自能关。事件来自上面说的 hooks，所以只有 rcweb 新开的 Claude 会话会报。通知是服务端发的，
页面关了、手机锁屏也收得到；有人正开着那个对话 / 终端页（页面在前台、有焦点）时不发 —— Mac 上 attach 着不算。
点通知打开那个对话（那里能切到终端）。标签页标题和图标上的「●」一直都有。

- **这个浏览器**：Web Push。浏览器只在 https 或 localhost 下给通知 —— 用 `http://<VPS IP>:7681` 打开的话，
  手机、电脑都开不了，要么换 Tailscale（自带 https），要么用下面的 App 推送。
  安卓 Chrome 直接开；iPhone / iPad 要先在 Safari 里「分享 → 添加到主屏幕」，从主屏幕打开再开（iOS 16.4 起）。
  「试一下」是让服务器真发一条，顺便验证 VPS 连得上浏览器的推送服务（FCM / Mozilla / Apple）。
  VAPID 密钥和订阅存在 `~/.local/state/rcweb/push.json`。
- **推送到手机 App**：服务器直接发，http 打开的 rcweb 也能用。
  [ntfy](https://ntfy.sh)（安卓 / iPhone）填主题地址，如 `https://ntfy.sh/一个别人猜不到的名字`（自建的 ntfy 也行）；
  [Bark](https://bark.day.app)（iPhone）填它首页的地址 `https://api.day.app/<key>`。点通知打开保存时地址栏里的那个网址。
  通知里有会话的第一句话和一两句内容（最后一句回复、在问什么），会经过 ntfy / Bark 的服务器。
- 浏览器订阅不了推送（没有 PushManager 的老浏览器）时退到页面自己弹，得开着页面才行。

### reclaude

`#/settings/reclaude`。VPS 上装了 reclaude（claude 的外壳：本地 daemon 代理流量、管账号和组织）
才能用，按 `RCWEB_RECLAUDE_BIN`、PATH、`~/.local/bin/reclaude` 的顺序找。

- **用 reclaude 代替 claude**：打开后，网页对话、网页终端、Remote Control 里起 claude 的地方都换成
  `reclaude <同样的参数>`（reclaude 不认识的参数原样转给 claude）。只影响之后新开的，已经在跑的终端不变。
- **状态**：`reclaude status` 的 daemon、网关、claude 路径，「全部输出」看原文。
- **组织**：`reclaude org` 列出的组织，点「切换」= `reclaude org use <ID>`。列不出来多半是还没登录：
  到网页终端里跑一次 `reclaude login`（设备码登录，要在浏览器里授权）。
- **网关**：当前用的（`config gateway current`）；「测速」把所有网关测一遍、按耗时排好，点「使用」=
  `config gateway set`；测不通时 reclaude 不让设，报错里有「仍然使用」（`--force`）。也能填自定义地址先测再用；
  「恢复默认」= `config gateway reset`。
- reclaude 的 `config` 子命令会先同步一遍配置，慢的时候要四五十秒，所以网关那块可能转一会儿，别的几块不受影响。
  这类命令一次只跑一条，页面关了也会跑完。

### Remote Control

`#/settings/rc`。打开后在这台机器上常驻 `claude remote-control`（`claude rc`），手机上的 Claude App、
claude.ai/code 就能连过来开会话、在 VPS 上干活。

- rcweb 把守护脚本写到 `~/.local/state/rcweb/claude-rc.sh`，放进 tmux 会话 `claude-rc` 里跑。
  所以重启 rcweb 不影响它；rcweb 启动时发现开关开着、会话却不在（比如 VPS 重启过），会自己拉起来。关掉开关 = 结束这个会话。
- **claude rc 的参数**：在哪个项目目录里跑、`--name`、`--permission-mode`（它开出来的会话用；root 下选
  `bypassPermissions` 会像 scc 一样带上 `IS_SANDBOX=1`）、`--spawn`、`--capacity`。默认值不写进命令行，跟着 claude 自己的默认走。
- **守护脚本**：「退出后自动重启」开着时，断线、出错退出后隔几秒（默认 10）再起；关着就停在那儿，窗格留着，
  页面上能看到它最后的输出和退出码。
- 改了参数点「保存并重启」才作用到正在跑的这个（会断开现在连着的远程会话）。reclaude 开关同理：起的是当时选的程序。
- 页面下方是 `claude-rc` 窗格最后几十行，里面的会话链接能直接点。第一次跑、换了目录时它可能在终端里问问题
  （开不开 Remote Control、信不信任这个目录），输出停住了就点「终端里看」进去答。

## 归档、删除和隐藏项目

- 归档只是 rcweb 记的标记，存在 VPS 的 `~/.local/state/rcweb/archived.json`，不碰会话文件。
- 删除是把会话文件（和同名附属目录）挪进 `~/.claude/.rcweb-trash/<时间>-<ID>/`，旁边的 `meta.json`
  记着原位置，挪回去就恢复了。**rcsync 会把删除同步到 Mac。** 正在终端里跑的会话不让删。
- 用不上的项目可以隐藏：侧栏项目旁边的 `…`、首页项目卡片的 `…`、项目页右上角的菜单里有「隐藏项目」。隐藏的不再出现在侧栏、
  首页（含「最近会话」）和选项目的下拉里，收在列表最后的「已隐藏 N 个项目」里，点开就能取消隐藏。这也只是 rcweb 记的标记
  （VPS 的 `~/.local/state/rcweb/settings.json` 里的 `hiddenProjects`，手机和电脑是同一份），目录和会话都不动，
  在跑的对话照常显示，原来的链接也照样打得开。

## 浏览器缓存

打开页面先把这个浏览器上次看到的摆出来，后台再去服务器要最新的，到了就换上：侧栏的项目 / 对话 / tmux 列表、模型目录、
新对话的默认值存 localStorage（首屏就有）；会话记录的最后一页、对话的快照（最后 200 条，不含待批准的请求）存 IndexedDB，
一共留 60 份，挤掉最久没打开的。对话页连上服务器之前页头标「同步中」；会话记录页连不上服务器时显示缓存，顶上写明是缓存。
退出登录清掉全部缓存。

## 注意

- 在终端里用滚轮往上翻记录，tmux 会进复制模式；没翻回底就切到对话页也没关系，网页上发消息、中断、切模式之前会先替你退出来
  （以前回车会被复制模式吃掉，消息只进了输入框）。字打进去了但回车没被收下时，页面上会报「没发出去」。
- 同一个会话别同时在两个终端里续写（比如 Mac 上 scc 一个、网页上「终端里继续」又开一个），两个进程会往同一份记录里写。
  正在某个 tmux 里跑的，会话记录页给的是「接回终端」。
- 重启 rcweb 不影响任何终端里的程序；以前的网页对话（headless 的 claude 进程挂在 rcweb 下面）一重启就断，
  所以去掉了，全部改成终端。

## 本地开发

```sh
rcweb dev                      # 本机跑一份，用本地路径（RC_LOCAL_ROOT）
cd server/ui && npm run dev    # 另开一个：前端热更新，接口代理到上面那个
cd server && go test ./...
```
