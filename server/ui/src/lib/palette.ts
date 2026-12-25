import type { Agent } from '@/lib/agents'
import type { AgentStatus } from '@/lib/api'

// 有含义的颜色（值在 index.css 的 --rc-*，浅色 / 深色各一套）：底色、正文不变，颜色只落在状态、权限模式、agent、
// 工具类型这些地方。给 style 用的是 var(...)，给 className 用的是 Tailwind 的 text-(--…)

export const agentColor: Record<Agent, string> = {
  claude: 'var(--rc-spark)',
  codex: 'var(--rc-agent-codex)',
  grok: 'var(--rc-agent-grok)',
  agy: 'var(--rc-agent-agy)',
  omp: 'var(--rc-agent-omp)',
  opencode: 'var(--rc-agent-opencode)',
  dsh: 'var(--rc-agent-dsh)',
}

// 状态文字（「运行中」「等你回答」…）的颜色；空闲、后台保持中性
export const statusText: Partial<Record<AgentStatus, string>> = {
  running: 'text-(--rc-running)',
  waiting: 'text-(--rc-waiting)',
  done: 'text-(--rc-done)',
  error: 'text-(--rc-error)',
}

// 权限模式：沿用 Claude Code 终端的配色（plan 青绿、acceptEdits 紫），跳过权限的那档红色
export const modeColor: Record<string, string> = {
  default: 'var(--muted-foreground)',
  acceptEdits: 'var(--rc-mode-edits)',
  plan: 'var(--rc-mode-plan)',
  auto: 'var(--rc-mode-auto)',
  dontAsk: 'var(--rc-mode-auto)',
  bypassPermissions: 'var(--rc-error)',
  // codex 的四档（lib/agents.ts）
  'ask-for-approval': 'var(--muted-foreground)',
  'approve-for-me': 'var(--rc-mode-auto)',
  'read-only': 'var(--rc-mode-plan)',
  'full-access': 'var(--rc-error)',
  // agy 的（lib/agents.ts）：auto、plan、default、bypassPermissions 和上面同名的同色
  'accept-edits': 'var(--rc-mode-edits)',
  // omp 的四档（lib/agents.ts）
  write: 'var(--rc-mode-edits)',
  'always-ask-cached': 'var(--rc-mode-auto)',
  'always-ask': 'var(--muted-foreground)',
  yolo: 'var(--rc-error)',
  // opencode 的三档（lib/agents.ts）：plan 复用青绿，auto 在 Composer 里由 dangerMode 覆盖为 --rc-error
  build: 'var(--muted-foreground)',
  // dsh（ACP）的三档（lib/agents.ts）：read-only 复用青绿
  'workspace-write': 'var(--rc-mode-edits)',
  'danger-full-access': 'var(--rc-error)',
}

// 工具按类型上色：只给图标和卡片左边线，正文保持中性
export function toolColor(name: string) {
  if (/^(Bash|BashOutput|KillShell|Monitor)$/.test(name)) return 'var(--rc-tool-bash)'
  if (/^(Edit|MultiEdit|Write|NotebookEdit|Patch)$/.test(name)) return 'var(--rc-tool-edit)'
  if (/^(Read|Grep|Glob|LS|LSP)$/.test(name)) return 'var(--rc-tool-read)'
  if (/^Web(Fetch|Search)$/.test(name)) return 'var(--rc-tool-web)'
  if (/^(Task|Agent|TaskOutput|TaskStop|SendMessage)$/.test(name)) return 'var(--rc-tool-agent)'
  if (name === 'Skill' || name === 'ToolSearch' || name.startsWith('mcp__')) return 'var(--rc-tool-mcp)'
  return 'var(--muted-foreground)'
}
