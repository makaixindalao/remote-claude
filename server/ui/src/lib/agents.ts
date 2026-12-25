// 各 CLI 在页面上的差异：名字、有没有网页对话、权限模式、终端会话名前缀。协议上的差异都在后端
// （../../chat.go、../../chat_codex.go、../../chat_agy.go、../../chat_omp.go、../../chat_opencode.go、../../chat_dsh.go），
// 到了页面上会话、对话、Entry 都是同一个形状，只剩这几项要按 agent 区分。
// agy 是 Google 的 Antigravity CLI（命令叫 agy），omp 是 Oh My Pi，opencode 是 OpenCode，dsh 是 DeepSeek Harness（dsh-tui），页面上写各自的产品名

export type Agent = 'claude' | 'codex' | 'grok' | 'agy' | 'omp' | 'opencode' | 'dsh'

export const AGENTS: Agent[] = ['claude', 'codex', 'grok', 'agy', 'omp', 'opencode', 'dsh']

export const agentLabel: Record<Agent, string> = {
  claude: 'Claude',
  codex: 'Codex',
  grok: 'Grok',
  agy: 'Antigravity',
  omp: 'OMP',
  opencode: 'OpenCode',
  dsh: 'DSH',
}

// 接口里没写 agent 的一律是 claude（老数据、老链接）
export const agentOf = (a?: string | null): Agent =>
  a === 'codex' || a === 'grok' || a === 'agy' || a === 'omp' || a === 'opencode' || a === 'dsh' ? a : 'claude'

// 有网页对话的：claude、codex、agy、omp、opencode、dsh（新对话里选，默认 claude）。grok 没有能跟着读的会话记录，只在终端里用
export const hasChat = (a?: Agent | string | null) => agentOf(a) !== 'grok'

// 权限模式用各自 CLI 的名字，不翻译。codex 没有权限模式，是审批 × 沙箱的四档预设，就是它 TUI 里 /permissions 列的那四项
// （Ask for approval / Approve for me / Full Access / Read Only，见 ../../chat_codex.go 的 codexModes）；
// grok 开会话时能选 ask / auto / always-approve，之后只能开关 always-approve；
// agy 用它状态栏上的写法（auto / accept-edits / plan，什么都不写的那档叫 default），bypassPermissions 只能开对话时选；
// omp 支持 write / always-ask-cached / always-ask / yolo 四档；opencode 支持 build / plan / auto 三档；
// dsh（ACP）支持 workspace-write / read-only / danger-full-access 三档
export const agentModes: Record<Agent, readonly string[]> = {
  claude: ['default', 'acceptEdits', 'plan', 'auto', 'bypassPermissions'],
  codex: ['ask-for-approval', 'approve-for-me', 'read-only', 'full-access'],
  grok: ['default', 'auto', 'bypassPermissions'],
  agy: ['auto', 'accept-edits', 'plan', 'default', 'bypassPermissions'],
  omp: ['write', 'always-ask-cached', 'always-ask', 'yolo'],
  opencode: ['build', 'plan', 'auto'],
  dsh: ['workspace-write', 'read-only', 'danger-full-access'],
}

// 名字不翻译，下拉项里配一句白话说明（没把握的就不写）
export const modeHint: Record<Agent, Record<string, string>> = {
  claude: {
    default: '每次都问',
    acceptEdits: '改文件不问，跑命令还问',
    plan: '只读，先出计划',
    auto: '安全的自动放行，其余才问',
    bypassPermissions: '全都不问',
  },
  codex: {
    'ask-for-approval': '项目里随便读写，联网、出项目要问',
    'approve-for-me': '看着危险的才问，其余它自己审',
    'read-only': '只读，改动和联网要问',
    'full-access': '全都不问',
  },
  grok: { default: '每次都问', bypassPermissions: '全都不问' },
  agy: {
    auto: '改文件和安全的命令不问',
    'accept-edits': '改文件不问，跑命令还问',
    plan: '只研究、出计划',
    default: '每次都问',
    bypassPermissions: '全都不问（只能开对话时选）',
  },
  omp: {
    write: '改文件不问，跑命令和敏感操作才问',
    'always-ask-cached': '首次确认，记住同类操作',
    'always-ask': '每次操作都问',
    yolo: '全都不问',
  },
  opencode: {
    build: '默认构建模式，按规则读写和执行',
    plan: '只读规划，先出方案不改代码',
    auto: '自动批准权限请求（交互提问除外）',
  },
  dsh: {
    'workspace-write': '项目沙箱内可读写，越界或敏感操作弹出审批',
    'read-only': '只读沙箱，禁止写入与修改文件',
    'danger-full-access': '关闭沙箱与审批，完全放行',
  },
}

export const defaultMode: Record<Agent, string> = {
  claude: 'default',
  codex: 'ask-for-approval',
  grok: 'default',
  agy: 'auto',
  omp: 'write',
  opencode: 'build',
  dsh: 'workspace-write',
}

// 不再逐个确认的那一档，界面上标红
export const dangerMode: Record<Agent, string> = {
  claude: 'bypassPermissions',
  codex: 'full-access',
  grok: 'bypassPermissions',
  agy: 'bypassPermissions',
  omp: 'yolo',
  opencode: 'auto',
  dsh: 'danger-full-access',
}

// tmux 会话名前缀：claude 和 scc 一样是 cc-
export const termPrefix: Record<Agent, string> = {
  claude: 'cc',
  codex: 'cx',
  grok: 'gk',
  agy: 'ag',
  omp: 'om',
  opencode: 'oc',
  dsh: 'ds',
}
