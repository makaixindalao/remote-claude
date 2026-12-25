// 和 rcweb 后端（../../*.go）对应的类型与请求封装
import { baseName } from './path'
import type { Agent } from '@/lib/agents'
import { checkBuild } from '@/lib/build'
import { hostEpoch, hostPath } from '@/lib/host'

export type Block = {
  t: 'text' | 'thinking' | 'tool_use' | 'tool_result' | 'image'
  text?: string
  id?: string
  name?: string
  input?: Record<string, unknown>
  isError?: boolean
  lazy?: boolean // 打开会话时下发的是精简版：参数只剩摘要、输出拿掉了，全文按 id 另取（lib/tool-details.ts）
  files?: FileChange[] // 改文件的工具改了哪些文件（tool_use 上按参数算，Claude 的 tool_result 上是它给的 diff）
}

// 改文件的 diff（见 ../../diff.go）。hunk 的 lines 带前缀 ' ' '+' '-'；oldStart、newStart 都是 0 表示不知道行号
export type Hunk = { oldStart: number; oldLines: number; newStart: number; newLines: number; lines: string[] }

export type FileChange = {
  path: string
  status?: 'add' | 'delete' | 'rename' | 'untracked' | ''
  oldPath?: string
  add: number
  del: number
  binary?: boolean
  hunks?: Hunk[]
  truncated?: boolean
}

// GET /api/diff：工作区相对 HEAD 的改动。路径相对 root；notRepo 是看不了的原因
export type DiffSummary = { root?: string; branch?: string; files: FileChange[]; more?: boolean; notRepo?: string }

// model：assistant 这条实际是哪个模型回的（只有 claude 有）
// mid：Claude 忙的时候发的，插进了那一轮（下一次工具调用回来时它看到的），不是新起一轮（../../queue.go）
// keep：「上下文已压缩」是「压缩到这里为止」的话，原样留着的从第几条起（整个会话的下标，见 ../../rewind.go）
export type Entry = { role: 'user' | 'assistant' | 'note'; blocks: Block[]; ts?: string; model?: string; mid?: boolean; keep?: number }

// 会话记录的一页（见 ../../session_page.go）。start 是这一页第一条在整个会话里的下标，往上翻就带 before=start。
// lead：这一页从一轮回复的中间开始时，引出这一轮的那句话（在更早的页里），摆在最上面吸顶用
export type Page = { entries: Entry[]; start: number; total: number; more: boolean; lead?: Lead | null }
export type Lead = { index: number; entry: Entry }

export type ToolDetail = { input?: Record<string, unknown>; result?: { text: string; isError?: boolean }; files?: FileChange[] }

export type Project = {
  name: string // 相对项目根目录的路径，接口和网址里认的都是它
  title?: string // 手动改的显示名称（../../projects_manage.go 的 handleProjectRename），没改过的没有
  path: string
  exists: boolean
  sessions: number // 没归档的
  archived: number
  agents?: Partial<Record<Agent, number>> // 没归档的会话按 CLI 分
  recent?: number // 没归档的里面，近 7 天有过动静的；老版本的节点不报这一项
  lastActive: number
  discovered?: boolean
  hidden?: boolean // 页面上隐藏了：列表里不列，按名字照样打得开（../../projects.go 的 handleProjectHide）
}

// 页面上项目写什么名字：改过的写改过的，没改过就是目录名
export const projectLabel = (p: Pick<Project, 'name' | 'title'>) => p.title || p.name

export type SessionInfo = {
  id: string
  agent?: Agent
  title: string
  cwd: string
  worktree?: string
  mtime: number
  size: number
  archived?: boolean
  status?: AgentStatus // 正在终端里跑时的状态（hooks 报的，见 ../../agent_status.go）
  tmux?: string // 跑在哪个 tmux 会话里
  via?: 'orca-chat' | 'acp' | 'stream' | 'app-server' // 原生协议标识，区分「接回终端」与「在终端里继续」
}

export type TmuxSession = {
  name: string
  attached: number
  windows: number
  created: number
  activity: number // 最后一次有人操作（按键、接进来）
  output?: number // 最后一次有输出
  lastActive?: number // 上面两个里新的那个：多久没动静了
  idle?: boolean // 里面什么都没在跑（空 shell、程序已经退了的空壳），关掉不用确认
  expiresAt?: number // 闲着的终端到这个时间自动关掉（../../tmux_reap.go）
  used?: number // 认出了 CLI 的：最后一次用它（有人操作、状态变了、有页面开着它）。不算输出，claude 的状态栏一直在刷新
  archiveAt?: number // 停着没人用的对话到这个时间自动归档（../../chat_archive.go）
  sleepAt?: number // 停着没人用的对话到这个时间休眠（../../chat_sleep.go）
  asleep?: number // 休眠着的对话：什么时候睡下的。这时没有 tmux 会话（进程结束了），发消息、开终端时自动接上
  chat?: boolean // 能当网页对话打开：claude / codex，rcweb 知道它的会话
  doing?: string // 在干什么，一句话：运行 sleep 8 / 思考中 / 正在回复（认出了会话的 CLI 才有）
  health?: AgentHealth // codex / grok 的健康状况
  path: string
  place?: string // path 是改过显示名称的项目时，那个名称
  command: string
  // 状态：rcweb 起的 claude 用 hooks 报（../../agent_status.go），别处起的 claude 和 codex / grok 靠扫
  // （../../tmux_scan.go、../../tmux_agents.go）；找不到会话记录的 codex / grok 只有按输出算的 running / idle；普通终端都没有
  status?: AgentStatus
  detail?: string // 在等什么 / 最后一句回复 / 出错原因
  agent?: Agent
  sessionId?: string
  title?: string // 对话的名称：手动改的 > claude 自己起的（终端窗口上那个）> 第一句话（../../titles.go）
  since?: number
}

// 会话在哪个目录里：一般写目录名，那个目录是改过名称的项目就写项目的名称
export const placeOf = (t: Pick<TmuxSession, 'path' | 'place'>) => t.place || baseName(t.path)

// 一个限额窗口（如 codex 的 5h primary / 7d secondary，保留 0%）
export type RateWindow = {
  pct: number
  resetsAt?: number // 限额什么时候重置（毫秒）
  windowMinutes?: number // 窗口时长（分钟）：300 = 5h，10080 = 7d
}

// codex / grok 健康不健康（../../tmux_agents.go）。level 不是 ok 时 notes 里一条一句写为什么
export type AgentHealth = {
  level: 'ok' | 'warn' | 'error'
  notes?: string[]
  model?: string // 模型，带 effort
  context?: number // 上下文用了百分之几
  limit?: number // 账号限额用了百分之几（codex 最大那一档，兼容旧服务端）
  resets?: number // 最大那一档限额什么时候重置（毫秒）
  limits?: RateWindow[] // 账号多档限额（codex：5h / 7d，按窗口短到长，保留 0%）
}

// tmux 里 claude 的状态（hooks 报的）：运行中 / 等你回答（批准、提问、计划）/ 已完成（还没看）/ 空闲 / 出错。
// background（这一轮完了、后台还有任务）现在报不上来，留着给演示页（views/demo.tsx）
export type AgentStatus = 'running' | 'waiting' | 'background' | 'done' | 'idle' | 'error'

export type ChatState = 'idle' | 'running'

// tmux 里的 claude / codex（rcweb 起的，或者扫出来的）都能当网页对话打开，对话 ID 就是 tmux 会话名
export const isChat = (t: Pick<TmuxSession, 'chat'>) => !!t.chat

// 列进「对话」的：网页对话，加上认出来在跑 grok 的终端（点进去是终端）；其余的是普通终端
export const isAgent = (t: Pick<TmuxSession, 'chat' | 'agent'>) => !!t.chat || !!t.agent

// 这一轮半路停了（Claude 回复到一半连接断了、Codex 模型满载……），正等着自动重试（见 ../../auto_retry.go）
export type RetryInfo = {
  attempt: number // 这是第几次重试（从 1 数）
  max: number // 最多几次
  at?: number // 到这个时刻（服务器的毫秒）发；没有 = 正在发
  what?: string // 为什么停的：连接断了 / 模型满载 / 服务端出错（老版本的服务器不带 = 连接断了）
}

// 网页对话（见 ../../chat.go、../../chat_codex.go）：tmux 里跑着的 claude / codex，id 就是 tmux 会话名
export type ChatInfo = {
  id: string
  agent?: Agent
  project: string
  cwd: string
  sessionId: string
  title: string
  state: ChatState
  status: AgentStatus
  detail?: string // 在等什么 / 最后一句回复 / 出错原因
  activity: string // thinking / tool:<名字>
  permissionMode: string
  model: string // 选的（别名，如 opus / default）
  resolvedModel: string // 全名（从目录里查的）
  actualModel?: string // 最近一条回复实际是哪个模型，和 resolvedModel 不一样就是被降级 / 换了
  effort: string // 没选时也是具体的一档（模型自己的那档）
  ultracode?: boolean // 只有 claude 有：每件事都编排成 workflow 去做（../../chat.go setUltracode）
  pending: number
  dialog?: boolean // TUI 里弹着对话框（没有输入框）。认得出来的显示成卡片（TuiDialog），认不出来的得去终端
  retry?: RetryInfo // status 是 error 时：这一轮半路停了，正等着自动重试
  asleep?: number // 休眠着（../../chat_sleep.go）：什么时候睡下的；发消息、切模型时自动接上
  waking?: boolean // 正在接上
  via?: 'orca-chat' | 'acp' | 'stream' | 'app-server' // orca-chat：Orca 对话；acp/stream/app-server：原生协议直连对话（均无关联终端）
}

export type AgentStatusEntry = {
  id: Agent
  installed: boolean
  enabled: boolean
  locked?: boolean
  chat: boolean
  transport: 'tmux' | 'acp' | 'stream' | 'app-server'
  binary: string
}

export type AgentsConfigResp = {
  agents: AgentStatusEntry[]
  available: Agent[]
}

// 还没进记录的消息（../../queue.go）：sending = rcweb 还在往终端里打字；queued = 终端收下了，排着等 Claude 做完手上这一步
export type QueuedMsg = { id: string; text: string; files?: number; state: 'sending' | 'queued'; at: number }

// 还在跑的子代理（../../subagents.go）：Agent / Task 工具派出去的，step 是它最近一次调用的工具或者最近说的话
export type Subagent = {
  kind?: 'shell' // 后台命令（Bash 的 run_in_background；type 是 monitor 的是 Monitor 工具的监视）；没有就是子代理
  toolUseId: string
  agentId?: string
  type?: string
  description?: string
  background?: boolean
  startedAt: number
  step?: string
  updatedAt?: number
}

export type PermissionReq = {
  id: string
  tool: string
  input: Record<string, unknown>
  description?: string // PermissionRequest hook 不给这两项，卡片上有就显示
  blockedPath?: string
  canAlways: boolean
  // 「总是允许」会写下的规则，比如 label 是 Bash(rcweb deploy:*)，where 是「项目的 .claude/settings.local.json」
  always?: { label: string; where?: string }
  autoAt?: number // 到这个时刻（服务器的毫秒）没人处理就自动允许；没有 = 不会
}

// 终端里弹着的选择列表，从窗格里认出来的（../../tui_dialog.go）。字都是终端里的原话
export type TuiDialog = {
  id: string
  title?: string
  body?: string
  question?: string
  options: { n: number; label: string; desc?: string; kind?: RewindKind }[]
  cursor: number // 终端里光标停在第几项（下标）
  hint?: string
  approve?: number // 是权限确认的话，「同意」是几号
  autoAt?: number // 到这个时刻（服务器的毫秒）没人处理就自动同意；没有 = 不会
  // 回退（../../rewind.go）：rewind 是确认框，rewind-list 是终端里开着的回退列表；没有是普通的选择列表
  kind?: 'rewind' | 'rewind-list'
  quote?: string // 要回退到的那条消息，终端里引用的第一行
  ago?: string // 终端里的原话：48s ago
  changes?: string // 恢复代码会撤掉的改动，终端里的原话：+1 -1 in a.txt、No code changes
  busy?: string // 选了压缩，正在做：Summarizing…
  index?: number // 那条消息在会话里的下标；认不出是哪条时没有
}

// 回退确认框里的选项（终端里的原话认出来的）
export type RewindKind = 'both' | 'conversation' | 'code' | 'summarize-from' | 'summarize-to' | 'cancel'

export type PermissionAnswer = {
  id: string
  choice: 'allow' | 'always' | 'deny'
  answers?: Record<string, string>
  message?: string
}

// 请求发给现在看的那台机器（节点的经主机转，见 lib/host.ts）。hub：只有主机才有的东西（登录、通知的设置、机器列表），
// 不管现在看的是哪台都直接找主机。
// 等应答的时候换了机器：问它的那份页面已经拆了，这份应答（成功也好、出错也好）谁也不给 —— 不然上一台的东西会被
// 记到这一台名下（缓存、新对话的默认值），或者替一个已经不在的页面弹出错提示
export async function api<T>(path: string, init?: { method?: string; body?: unknown; hub?: boolean }): Promise<T> {
  const epoch = hostEpoch()
  const gone = () => !init?.hub && epoch !== hostEpoch()
  const never = () => new Promise<never>(() => {})
  let res: Response
  try {
    res = await fetch(init?.hub ? path : hostPath(path), {
      method: init?.method ?? 'GET',
      headers: init?.body !== undefined ? { 'Content-Type': 'application/json' } : undefined,
      body: init?.body !== undefined ? JSON.stringify(init.body) : undefined,
    })
  } catch (e) {
    if (gone()) return never()
    throw e
  }
  checkBuild(res.headers.get('X-Rcweb-Build'))
  if (res.status === 401) {
    window.dispatchEvent(new Event('rcweb:unauthorized'))
    throw new Error('登录已失效')
  }
  const data = await res.json().catch(() => ({}))
  if (gone()) return never()
  if (!res.ok) throw new Error(data.error || `${res.status} ${res.statusText}`)
  return data as T
}

export const wsURL = (path: string) => `${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}${hostPath(path)}`

// 置顶的对话（../../pins.go）：一条 = 哪台机器上的哪个 tmux 会话（host 空着 = 主机自己）。
// 名单只存在主机上（所有浏览器、所有机器共用一份），顺序就是侧栏里摆出来的顺序
export type PinnedChat = { host: string; name: string }

// 能选的一台机器（../../node.go 的 Machine）。host 是地址里用的：'' = 打开的这台服务器自己，别的是连在它上面的节点。
// sessions 没有 = 没取（就是页面现在看的这台）、掉线了、没问出来
export type Machine = { host: string; name: string; online: boolean; os?: string; build?: string; since?: number; sessions?: TmuxSession[] | null }

// 「设置 → 机器」（../../node_registry.go）：登记了的和连着的机器
export type NodeInfo = {
  name: string
  registered: boolean // false = 旧方式（经 SSH、共用 node-token）连上来的
  online: boolean
  since?: number // 在线：连上的时间；不在线：断开的时间
  seen?: number // 登记了的：最近一次连上
  os?: string
  arch?: string
  build?: string
  addr?: string
}
export type NodesInfo = {
  nodes: NodeInfo[]
  hub: { name: string; build?: string; url: string; hubOnly: boolean }
  release: { build?: string; files: string[] } // 主机上放着给节点升级的版本
}
// 加一台 / 换钥匙的应答：钥匙只在这时候给一次
export type NodeKey = { name: string; key: string; command: string; commandPS?: string }

// 项目的 git 状态（../../projects_git.go）
export type GitStatus = {
  repo: boolean
  branch?: string
  upstream?: string
  ahead: number
  behind: number
  dirty: number
  remote?: string
  head?: string
  subject?: string
  headTime?: number
  fetchError?: string
  fetched?: number
}
export type CloneJob = {
  id: string
  url: string
  project: string
  state: 'running' | 'done' | 'failed'
  log: string[] | null
  error?: string
  existed?: boolean
  started: number
  ended?: number
}

// claude 对 initialize 的应答（../../catalog.go 里裁剪过）：可选模型、斜杠命令、agents
export type ModelInfo = {
  value: string
  displayName: string
  description?: string
  resolvedModel?: string
  supportedEffortLevels?: string[]
  defaultEffort?: string // 不指定 effort 时实际用哪一档（空 = 这个模型不支持 effort；没有 = 没问出来）
}

export type CommandInfo = { name: string; description?: string; argumentHint?: string; builtin?: boolean }

export type Catalog = { models?: ModelInfo[]; commands?: CommandInfo[] }

// 新对话的默认模型 / effort / 权限模式（见 ../../prefs.go）。
// defaults 里空着的一项 = 和上次一致（用 last 的）；defaults.effort 是 'model' = 跟着模型走（不指定）。
// ultracode 只记在 last 里（设置页没有这一项）
export type ChatChoice = { model?: string; effort?: string; mode?: string; ultracode?: boolean }
export type ChatPrefs = { defaults: ChatChoice; last?: ChatChoice }

// 设置页的 reclaude 一页（见 ../../reclaude.go）。/api/reclaude 只答装没装、开没开、版本；
// 状态、网关、组织各自一个接口。status / gateway 是它 `key: value` 输出原样拆开的，保持顺序
export type KV = { key: string; value: string }

// bound：在这台机器上绑定了没有（reclaude v1.5 起只能切到绑定了的）；没有这一项 = 老版本，不分
export type ReclaudeOrg = { id: string; name: string; type?: string; email?: string; current: boolean; bound?: boolean; usage?: string }

// 正在绑定的组织（reclaude org bind 在后台等人去浏览器里授权）。output：绑完它说的话，失败了是原因
export type ReclaudeBind = { id: string; state: 'waiting' | 'done' | 'failed'; url?: string; output?: string }

export type ReclaudeInfo = { installed: boolean; path?: string; enabled: boolean; version?: string }

// `reclaude config gateway test` 的一行，已按耗时排好。detail：通的是耗时，不通的是原因
export type GatewayResult = { status: string; ok: boolean; url: string; detail: string }

// 设置页的 Remote Control 一页（见 ../../remote_control.go）：`claude remote-control` 常驻在 tmux 会话里
export type RemoteControl = {
  enabled: boolean
  project: string // 空 = 项目根目录
  name: string
  permissionMode: string
  spawn: string // same-dir / worktree / session
  capacity: number // 0 = 默认
  autoRestart: boolean
  restartDelay: number // 秒
}

// restarting：守护脚本在等着重启；exited：退出了、没设自动重启（窗格留着，output 是它最后说的话）
export type RCStatus = {
  config: RemoteControl
  state: 'stopped' | 'running' | 'restarting' | 'exited'
  exitCode?: number
  session: string
  script: string
  bin: string
  output: string
}
