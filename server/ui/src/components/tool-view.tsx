import { useState, type ReactNode } from 'react'
import {
  BookOpenIcon,
  CheckCircle2Icon,
  CircleDashedIcon,
  CircleIcon,
  Code2Icon,
  EyeIcon,
  FilePenIcon,
  FilePlusIcon,
  FileTextIcon,
  FolderOpenIcon,
  GitBranchIcon,
  GlobeIcon,
  ListChecksIcon,
  MessageCircleQuestionIcon,
  OctagonXIcon,
  SearchIcon,
  SendIcon,
  SparklesIcon,
  TerminalIcon,
  UsersIcon,
  WrenchIcon,
} from 'lucide-react'
import { DiffStat, DiffView } from '@/components/diff-view'
import { Markdown } from '@/components/markdown'
import type { FileChange } from '@/lib/api'
import { openFile } from '@/lib/file-panel'
import { shortPath } from '@/lib/format'
import { cn } from '@/lib/utils'

// 工具调用的展示：一行摘要（卡片标题）+ 展开后的参数视图。权限确认卡片也复用这里。

type Input = Record<string, unknown>
const str = (v: unknown) => (typeof v === 'string' ? v : v == null ? '' : JSON.stringify(v))

export function toolIcon(name: string) {
  const cls = 'size-3.5 shrink-0'
  switch (name) {
    case 'Bash':
    case 'BashOutput':
    case 'KillShell':
    case 'TaskOutput':
      return <TerminalIcon className={cls} />
    case 'Monitor':
      return <EyeIcon className={cls} />
    case 'TaskStop':
      return <OctagonXIcon className={cls} />
    case 'Read':
      return <FileTextIcon className={cls} />
    case 'Write':
      return <FilePlusIcon className={cls} />
    case 'Edit':
    case 'MultiEdit':
    case 'NotebookEdit':
    case 'Patch':
      return <FilePenIcon className={cls} />
    case 'Grep':
    case 'Glob':
    case 'ToolSearch':
      return <SearchIcon className={cls} />
    case 'LSP':
      return <Code2Icon className={cls} />
    case 'WebFetch':
    case 'WebSearch':
      return <GlobeIcon className={cls} />
    case 'TodoWrite':
    case 'TaskCreate':
    case 'TaskUpdate':
    case 'TaskList':
    case 'TaskGet':
      return <ListChecksIcon className={cls} />
    case 'Task':
    case 'Agent':
      return <UsersIcon className={cls} />
    case 'SendMessage':
      return <SendIcon className={cls} />
    case 'AskUserQuestion':
      return <MessageCircleQuestionIcon className={cls} />
    case 'EnterPlanMode':
    case 'ExitPlanMode':
      return <BookOpenIcon className={cls} />
    case 'EnterWorktree':
    case 'ExitWorktree':
      return <GitBranchIcon className={cls} />
    case 'Skill':
      return <SparklesIcon className={cls} />
    case 'LS':
      return <FolderOpenIcon className={cls} />
  }
  return <WrenchIcon className={cls} />
}

export function toolSummary(name: string, input: Input = {}, cwd?: string): string {
  switch (name) {
    case 'Bash':
      return str(input.command)
    case 'Monitor':
      return str(input.description || input.command)
    case 'TaskStop':
      return str(input.task_id || input.shell_id)
    case 'TaskOutput':
      return str(input.task_id)
    case 'Read':
    case 'Write':
    case 'Edit':
    case 'MultiEdit':
      return shortPath(str(input.file_path), cwd)
    case 'NotebookEdit':
      return shortPath(str(input.notebook_path), cwd)
    case 'Grep':
      return [str(input.pattern), input.path ? shortPath(str(input.path), cwd) : ''].filter(Boolean).join('  ')
    case 'Glob':
      return str(input.pattern)
    case 'ToolSearch':
      return str(input.query)
    case 'LSP':
      return [str(input.operation), input.filePath ? shortPath(str(input.filePath), cwd) : ''].filter(Boolean).join('  ')
    case 'WebFetch':
      return str(input.url)
    case 'WebSearch':
      return str(input.query)
    case 'Task':
    case 'Agent':
      return str(input.description || input.title || input.subagent_type || input.subagentType || input.agent || input.prompt)
    case 'SendMessage':
      return [str(input.to || input.recipient), str(input.summary || input.message)].filter(Boolean).join(' · ')
    case 'TodoWrite':
      return `${Array.isArray(input.todos) ? input.todos.length : 0} 项`
    case 'TaskCreate':
      return str(input.subject || input.description)
    case 'TaskUpdate':
      return [str(input.taskId), str(input.status), str(input.subject)].filter(Boolean).join(' · ')
    case 'TaskGet':
      return str(input.taskId)
    case 'TaskList':
      return '任务列表'
    case 'Skill':
      return str(input.skill || input.command)
    case 'AskUserQuestion':
      return Array.isArray(input.questions) ? str((input.questions[0] as Input)?.question) : ''
    case 'EnterPlanMode':
      return '进入计划模式'
    case 'ExitPlanMode':
      return '计划'
    case 'EnterWorktree':
      return str(input.name || '新建 worktree')
    case 'ExitWorktree':
      return str(input.action || '退出 worktree')
    case 'Patch':
      return patchChanges(input)
        .map((c) => shortPath(c.path, cwd))
        .join('  ')
    case 'LS':
      return shortPath(str(input.path), cwd)
  }
  const first = Object.values(input).find((v) => typeof v === 'string')
  return str(first)
}

const TOOL_GROUP_KINDS: [string[], (n: number) => string][] = [
  [['Bash', 'BashOutput', 'KillShell'], (n) => `运行了 ${n} 个命令`],
  [['Monitor'], (n) => `启动了 ${n} 个监视`],
  [['Read', 'LS'], (n) => `读了 ${n} 个文件`],
  [['Edit', 'MultiEdit', 'Write', 'NotebookEdit', 'Patch'], (n) => `改了 ${n} 个文件`],
  [['Grep', 'Glob', 'LSP'], (n) => `搜索了 ${n} 次`],
  [['WebFetch', 'WebSearch'], (n) => `查了 ${n} 次网页`],
  [['Task', 'Agent'], (n) => `派了 ${n} 个子代理`],
  [['TaskOutput', 'TaskStop', 'SendMessage'], (n) => `操作了 ${n} 次子任务`],
  [['TodoWrite', 'TaskCreate', 'TaskUpdate', 'TaskList', 'TaskGet'], () => '更新了待办'],
  [['Skill'], (n) => `用了 ${n} 个技能`],
]

// 合并模式下连续工具调用的一行中文摘要（普通对话和编排工作流共用）
export function toolGroupLabel(items: { name: string; input?: Input; summary?: string }[], cwd?: string) {
  if (items.length === 1) {
    const b = items[0]
    const desc = b.name === 'Bash' && typeof b.input?.description === 'string' ? b.input.description : ''
    return desc || `${b.name} ${b.summary ?? toolSummary(b.name, b.input, cwd)}`.trim()
  }
  const counts = new Map<string, number>()
  let other = 0
  for (const t of items) {
    const k = TOOL_GROUP_KINDS.find(([names]) => names.includes(t.name))
    if (k) counts.set(k[0][0], (counts.get(k[0][0]) ?? 0) + 1)
    else other++
  }
  const parts = TOOL_GROUP_KINDS.filter(([names]) => counts.has(names[0])).map(([names, fmt]) => fmt(counts.get(names[0])!))
  if (other) parts.push(`调用了 ${other} 次工具`)
  return parts.join('，')
}

export const CANONICAL_TOOL_NAMES: Record<string, string> = {
  read_file: 'Read',
  write_file: 'Write',
  edit_file: 'Edit',
  run_command: 'Bash',
  commandExecution: 'Bash',
  command_execution: 'Bash',
  shell: 'Bash',
  execute: 'Bash',
  bash: 'Bash',
  read: 'Read',
  write: 'Write',
  edit: 'Edit',
  grep: 'Grep',
  grep_search: 'Grep',
  glob: 'Glob',
  find: 'Glob',
  find_by_name: 'Glob',
  ls: 'LS',
  search_web: 'WebSearch',
  websearch: 'WebSearch',
  web_search: 'WebSearch',
  webfetch: 'WebFetch',
  fetch: 'WebFetch',
  invoke_subagent: 'Agent',
  subagent: 'Agent',
  task: 'Agent',
  send_message: 'SendMessage',
  ask_question: 'AskUserQuestion',
  ask: 'AskUserQuestion',
  question: 'AskUserQuestion',
  todo_write: 'TodoWrite',
  todowrite: 'TodoWrite',
  apply_patch: 'Patch',
  skill: 'Skill',
  fileChange: 'Edit',
  mcpToolCall: 'mcp__tool',
}

// 解析工作流工具消息里各家 CLI 的参数（agy 的 {"name","parameters"}、claude 的 JSON、codex 的原始命令）
export function parseWorkflowTool(rawName: string | undefined, rawText: string, cwd?: string): {
  displayName: string
  canonicalName: string
  summary: string
  detail: string
} {
  const displayName = rawName || '工具'
  const canonicalName = CANONICAL_TOOL_NAMES[displayName] ?? displayName
  const trimmed = rawText.trim()
  let input: Input | undefined
  let detail = rawText

  if (trimmed.startsWith('{')) {
    try {
      const parsed = JSON.parse(trimmed) as Input
      detail = JSON.stringify(parsed, null, 2)
      const inner =
        parsed.parameters && typeof parsed.parameters === 'object' && !Array.isArray(parsed.parameters)
          ? (parsed.parameters as Input)
          : parsed.args && typeof parsed.args === 'object' && !Array.isArray(parsed.args)
            ? (parsed.args as Input)
            : parsed.input && typeof parsed.input === 'object' && !Array.isArray(parsed.input)
              ? (parsed.input as Input)
              : parsed
      input = { ...inner }
      if (typeof input.Path === 'string' && !input.file_path) input.file_path = input.Path
      if (typeof input.path === 'string' && !input.file_path && (canonicalName === 'Read' || canonicalName === 'Write' || canonicalName === 'Edit'))
        input.file_path = input.path
      if (typeof input.CommandLine === 'string' && !input.command) input.command = input.CommandLine
      if (typeof input.Query === 'string' && !input.pattern) input.pattern = input.Query
      if (typeof input.Role === 'string' && !input.description) input.description = input.Role
      if (typeof input.Prompt === 'string' && !input.description) input.description = input.Prompt
      if (canonicalName === 'Agent') {
        const subagentType =
          typeof input.subagent_type === 'string' && input.subagent_type
            ? input.subagent_type
            : typeof input.subagentType === 'string' && input.subagentType
              ? input.subagentType
              : typeof input.agent === 'string' && input.agent
                ? input.agent
                : ''
        if (subagentType && !input.subagent_type) input.subagent_type = subagentType
        const desc =
          typeof input.description === 'string' && input.description
            ? input.description
            : typeof input.title === 'string' && input.title
              ? input.title
              : typeof input.prompt === 'string' && input.prompt
                ? input.prompt
                : ''
        if (desc && !input.description) input.description = desc
      }
    } catch {
      // 后端可能按 220 字符截断 JSON，解析失败时提取关键字段做摘要并保留原文
      const unescape = (s: string) => s.replace(/\\"/g, '"').replace(/\\\\/g, '\\').replace(/\\n/g, ' ')
      if (canonicalName === 'Agent') {
        const whoM = /"(?:subagent_type|subagentType|agent)"\s*:\s*"((?:[^"\\]|\\.)*)/.exec(trimmed)
        const descM = /"(?:description|title|Role|prompt|Prompt)"\s*:\s*"((?:[^"\\]|\\.)*)/.exec(trimmed)
        const who = whoM ? unescape(whoM[1]) : ''
        const desc = descM ? unescape(descM[1]) : ''
        const sum = who && desc && who !== desc ? `${who} · ${desc}` : desc || who
        if (sum) return { displayName, canonicalName, summary: sum, detail }
      }
      const match = /"(?:Path|file_path|CommandLine|command|pattern|Query|url|query|description|title|Role|prompt|Prompt|subagent_type|subagentType|agent)"\s*:\s*"((?:[^"\\]|\\.)*)/.exec(trimmed)
      if (match) {
        const val = unescape(match[1])
        return {
          displayName,
          canonicalName,
          summary: canonicalName === 'Read' || canonicalName === 'Write' || canonicalName === 'Edit' ? shortPath(val, cwd) : val,
          detail,
        }
      }
    }
  } else if (canonicalName === 'Bash' && trimmed) {
    input = { command: trimmed }
  }

  let summary = ''
  if (input) {
    if (canonicalName === 'Agent') {
      const who = str(input.subagent_type)
      const desc = str(input.description)
      summary = who && desc && who !== desc ? `${who} · ${desc}` : desc || who
    }
    if (!summary) summary = toolSummary(canonicalName, input, cwd)
  } else {
    summary = trimmed
  }
  return { displayName, canonicalName, summary: summary || trimmed, detail }
}

// full：全展开，长内容不截断
const FILE_TOOLS = ['Read', 'Write', 'Edit', 'MultiEdit', 'NotebookEdit']

// 读写文件的工具，参数上方多一行可点的路径：点了在右侧打开这个文件（Read 带 offset 就跳到那一行）。
// files 是服务端给的 diff（带行号、改动上下各 3 行），有就用它显示改动，没有就按参数前后对比
export function ToolInput({ name, input = {}, full, files }: { name: string; input?: Input; full?: boolean; files?: FileChange[] }) {
  const path = FILE_TOOLS.includes(name) ? str(input.file_path || input.notebook_path) : ''
  const diff = hasHunks(files) && ['Edit', 'MultiEdit', 'Write', 'Patch'].includes(name)
  if (diff && name === 'Patch') return <FileDiffs files={files!} full={full} showPath />
  if (!path) return <ToolInputBody name={name} input={input} full={full} />
  const line = typeof input.offset === 'number' && input.offset > 0 ? input.offset : undefined
  return (
    <div className="space-y-1.5">
      <button
        type="button"
        className="file-link-btn max-w-full truncate text-left font-mono text-xs"
        onClick={() => openFile(line ? `${path}:${line}` : path)}
      >
        {path}
        {line ? `:${line}` : ''}
      </button>
      {diff ? <FileDiffs files={files!} full={full} /> : name !== 'Read' && <ToolInputBody name={name} input={input} full={full} />}
    </div>
  )
}

export const hasHunks = (files?: FileChange[]) => !!files?.some((f) => f.hunks?.length)

const fileStatusLabel: Record<string, string> = { add: '新建', delete: '删除', rename: '重命名', untracked: '新建' }

function FileDiffs({ files, full, showPath }: { files: FileChange[]; full?: boolean; showPath?: boolean }) {
  const withHeader = showPath || files.length > 1
  return (
    <div className={cn('divide-y overflow-auto rounded-md border', full ? 'max-h-none' : 'max-h-[28rem]')}>
      {files.map((f) => (
        <div key={f.path}>
          {withHeader && (
            <div className="flex items-center gap-2 border-b bg-muted/40 px-3 py-1.5 text-xs">
              <span className="shrink-0 text-muted-foreground">{(f.status && fileStatusLabel[f.status]) || '修改'}</span>
              <button type="button" className="file-link-btn min-w-0 flex-1 truncate text-left font-mono" onClick={() => openFile(f.path)}>
                {f.path}
              </button>
              <DiffStat add={f.add} del={f.del} binary={f.binary} />
            </div>
          )}
          <DiffView hunks={f.hunks ?? []} path={f.path} />
        </div>
      ))}
      {files.some((f) => f.truncated) && <p className="px-3 py-1.5 text-xs text-muted-foreground">改动太长，只显示了前面一部分。</p>}
    </div>
  )
}

function ToolInputBody({ name, input = {}, full }: { name: string; input?: Input; full?: boolean }) {
  const long = full ? 'max-h-none' : undefined
  switch (name) {
    case 'Bash': {
      const bg = input.run_in_background === true || input.run_in_background === 'true'
      const unsandboxed = input.bypass_sandbox === true || input.bypass_sandbox === 'true'
      return (
        <div className="space-y-1">
          {(!!input.description || bg || unsandboxed || !!input.cwd) && (
            <div className="flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
              {!!input.description && <span>{str(input.description)}</span>}
              {bg && <span className="rounded bg-muted px-1.5 py-0.5 text-[11px]">后台运行</span>}
              {unsandboxed && <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-[11px] text-amber-700 dark:text-amber-300">沙箱外</span>}
              {!!input.cwd && <span className="font-mono text-[11px] opacity-80">{str(input.cwd)}</span>}
            </div>
          )}
          <Pre className={cn('text-foreground', long)}>
            <span className="text-muted-foreground select-none">$ </span>
            {str(input.command)}
          </Pre>
        </div>
      )
    }
    case 'Monitor':
      return (
        <div className="space-y-1">
          <div className="flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
            {!!input.description && <span>{str(input.description)}</span>}
            <span className="rounded bg-muted px-1.5 py-0.5 text-[11px]">监视</span>
            {typeof input.timeout_ms === 'number' && input.timeout_ms > 0 && (
              <span className="text-[11px] tabular-nums">超时 {Math.round(input.timeout_ms / 1000)}s</span>
            )}
          </div>
          <Pre className={cn('text-foreground', long)}>
            <span className="text-muted-foreground select-none">$ </span>
            {str(input.command)}
          </Pre>
        </div>
      )
    case 'SendMessage':
      return (
        <div className="space-y-1 text-xs">
          {!!(input.to || input.recipient) && (
            <p className="text-muted-foreground">
              发给 <span className="font-mono text-foreground">{str(input.to || input.recipient)}</span>
              {!!input.summary && ` · ${str(input.summary)}`}
            </p>
          )}
          {!!input.message && (
            <Pre clamp={full ? 2000 : 12} className={long}>
              {str(input.message)}
            </Pre>
          )}
        </div>
      )
    case 'TaskCreate':
    case 'TaskUpdate':
      return (
        <div className="space-y-1 text-xs">
          <div className="flex flex-wrap items-center gap-2">
            {!!input.taskId && <span className="font-mono text-muted-foreground">#{str(input.taskId)}</span>}
            {!!input.status && <span className="rounded bg-muted px-1.5 py-0.5 text-[11px]">{str(input.status)}</span>}
            {!!input.subject && <span className="font-medium text-foreground">{str(input.subject)}</span>}
          </div>
          {!!input.description && <p className="whitespace-pre-wrap text-muted-foreground">{str(input.description)}</p>}
        </div>
      )
    case 'Edit':
      return <Diff before={str(input.old_string)} after={str(input.new_string)} full={full} />
    case 'MultiEdit':
      return (
        <div className="space-y-2">
          {(Array.isArray(input.edits) ? input.edits : []).map((e, i) => (
            <Diff key={i} before={str((e as Input).old_string)} after={str((e as Input).new_string)} full={full} />
          ))}
        </div>
      )
    case 'Write':
      return (
        <Pre clamp={full ? 2000 : 40} className={long}>
          {str(input.content)}
        </Pre>
      )
    case 'Patch':
      return (
        <div className="space-y-2">
          {patchChanges(input).map((c, i) => (
            <div key={i} className="space-y-1">
              <div className="flex items-center gap-2 text-xs">
                <span className="text-muted-foreground">{{ add: '新建', delete: '删除' }[c.kind] ?? '修改'}</span>
                <button type="button" className="file-link-btn min-w-0 truncate text-left font-mono" onClick={() => openFile(c.path)}>
                  {c.path}
                </button>
              </div>
              {c.diff && <UnifiedDiff diff={c.diff} kind={c.kind} full={full} />}
            </div>
          ))}
        </div>
      )
    case 'TodoWrite':
      return <Todos todos={Array.isArray(input.todos) ? (input.todos as Input[]) : []} />
    case 'ExitPlanMode':
      return <Markdown text={str(input.plan)} className="text-sm" />
    case 'AskUserQuestion':
      return (
        <div className="space-y-2 text-sm">
          {(Array.isArray(input.questions) ? (input.questions as Input[]) : []).map((q, i) => (
            <div key={i}>
              <div className="font-medium">{str(q.question)}</div>
              <ul className="mt-1 list-disc pl-5 text-muted-foreground">
                {(Array.isArray(q.options) ? (q.options as Input[]) : []).map((o, j) => (
                  <li key={j}>{str(o.label)}</li>
                ))}
              </ul>
            </div>
          ))}
        </div>
      )
  }
  return (
    <Pre clamp={full ? 2000 : 30} className={long}>
      {JSON.stringify(input, null, 2)}
    </Pre>
  )
}

// 结果文本：太长先收起，点一下看全部
export function ToolResult({ text, isError, full }: { text: string; isError?: boolean; full?: boolean }) {
  if (!text.trim()) return <p className="text-xs text-muted-foreground">（无输出）</p>
  return (
    <Pre clamp={full ? 2000 : 12} className={cn(isError && 'text-destructive', full && 'max-h-none')}>
      {text}
    </Pre>
  )
}

export function Pre({ children, clamp, className }: { children: ReactNode; clamp?: number; className?: string }) {
  const [all, setAll] = useState(false)
  const lines = typeof children === 'string' ? children.split('\n') : null
  const cut = !!clamp && !!lines && lines.length > clamp && !all
  return (
    <div>
      <pre
        className={cn(
          'max-h-[28rem] overflow-auto rounded-md bg-muted/60 px-3 py-2 font-mono text-xs leading-relaxed whitespace-pre-wrap break-words text-muted-foreground',
          className,
        )}
      >
        {cut ? lines!.slice(0, clamp).join('\n') : children}
      </pre>
      {cut && (
        <button className="mt-1 text-xs text-muted-foreground underline-offset-2 hover:underline" onClick={() => setAll(true)}>
          还有 {lines!.length - clamp!} 行，展开
        </button>
      )}
    </div>
  )
}

// 只做首尾公共行的裁剪：中间改动的部分整段标红标绿，够看清改了什么
export function Diff({ before, after, full }: { before: string; after: string; full?: boolean }) {
  const a = before.split('\n')
  const b = after.split('\n')
  let head = 0
  while (head < a.length && head < b.length && a[head] === b[head]) head++
  let tail = 0
  while (tail < a.length - head && tail < b.length - head && a[a.length - 1 - tail] === b[b.length - 1 - tail]) tail++
  const ctx = (lines: string[]) => lines.slice(-3)
  const rows: { k: ' ' | '-' | '+'; t: string }[] = [
    ...ctx(a.slice(0, head)).map((t) => ({ k: ' ' as const, t })),
    ...a.slice(head, a.length - tail).map((t) => ({ k: '-' as const, t })),
    ...b.slice(head, b.length - tail).map((t) => ({ k: '+' as const, t })),
    ...a
      .slice(a.length - tail)
      .slice(0, 3)
      .map((t) => ({ k: ' ' as const, t })),
  ]
  return (
    <div className={cn('overflow-auto rounded-md border font-mono text-xs leading-relaxed', full ? 'max-h-none' : 'max-h-[28rem]')}>
      {rows.map((r, i) => (
        <div
          key={i}
          className={cn(
            'px-2 whitespace-pre-wrap break-words',
            r.k === '-' && 'bg-red-500/10 text-red-700 dark:text-red-300',
            r.k === '+' && 'bg-emerald-500/10 text-emerald-700 dark:text-emerald-300',
            r.k === ' ' && 'text-muted-foreground',
          )}
        >
          <span className="mr-2 select-none opacity-60">{r.k}</span>
          {r.t || ' '}
        </div>
      ))}
    </div>
  )
}

// codex 改文件（Patch）的一项：新建 / 删除给的是整个文件内容，修改给的是统一 diff
type PatchChange = { path: string; kind: string; diff: string }

function patchChanges(input: Input): PatchChange[] {
  return Array.isArray(input.changes) ? (input.changes as PatchChange[]) : []
}

export function UnifiedDiff({ diff, kind, full }: { diff: string; kind?: string; full?: boolean }) {
  const isDiff = /^(@@|--- |\+\+\+ )/m.test(diff)
  const lines = diff.replace(/\n$/, '').split('\n')
  return (
    <div className={cn('overflow-auto rounded-md border font-mono text-xs leading-relaxed', full ? 'max-h-none' : 'max-h-[28rem]')}>
      {lines.map((line, i) => {
        // 不是 diff 格式的就是整个文件：新建全算加的，删除全算删的
        const k = isDiff ? (line.startsWith('@@') ? '@' : line[0]) : kind === 'delete' ? '-' : '+'
        const text = isDiff && k !== '@' ? line.slice(1) : line
        return (
          <div
            key={i}
            className={cn(
              'px-2 whitespace-pre-wrap break-words',
              k === '-' && 'bg-red-500/10 text-red-700 dark:text-red-300',
              k === '+' && 'bg-emerald-500/10 text-emerald-700 dark:text-emerald-300',
              k === '@' && 'bg-muted/60 text-muted-foreground',
              k !== '-' && k !== '+' && k !== '@' && 'text-muted-foreground',
            )}
          >
            {k !== '@' && <span className="mr-2 select-none opacity-60">{k === '+' || k === '-' ? k : ' '}</span>}
            {text || ' '}
          </div>
        )
      })}
    </div>
  )
}

function Todos({ todos }: { todos: Input[] }) {
  return (
    <ul className="space-y-1 text-sm">
      {todos.map((t, i) => (
        <li key={i} className="flex items-start gap-2">
          {t.status === 'completed' ? (
            <CheckCircle2Icon className="mt-0.5 size-4 shrink-0 text-emerald-500" />
          ) : t.status === 'in_progress' ? (
            <CircleDashedIcon className="mt-0.5 size-4 shrink-0 animate-spin text-sky-500 [animation-duration:3s]" />
          ) : (
            <CircleIcon className="mt-0.5 size-4 shrink-0 text-muted-foreground" />
          )}
          <span className={cn(t.status === 'completed' && 'text-muted-foreground line-through')}>
            {str(t.status === 'in_progress' && t.activeForm ? t.activeForm : t.content)}
          </span>
        </li>
      ))}
    </ul>
  )
}
