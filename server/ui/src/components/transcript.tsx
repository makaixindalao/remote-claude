import { createContext, memo, useContext, useEffect, useMemo, useRef, useState, type CSSProperties, type ReactNode } from 'react'
import { BrainIcon, CheckCheckIcon, CheckIcon, ChevronRightIcon, CircleDotIcon, CpuIcon, Loader2Icon, XIcon } from 'lucide-react'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { AskedQuestion } from '@/components/ask-question'
import { AttachmentList } from '@/components/attachments'
import { ChangeCard } from '@/components/change-card'
import { CopyButton } from '@/components/copy-button'
import { Markdown } from '@/components/markdown'
import { Pin, PinContext } from '@/components/pin'
import { RewindButton } from '@/components/rewind'
import { Spark } from '@/components/spark'
import { SubagentLog } from '@/components/subagents'
import { useSubagentSource } from '@/lib/subagent-source'
import { hasHunks, Pre, ToolInput, ToolResult, toolIcon, toolSummary } from '@/components/tool-view'
import type { Block, Entry, Lead, ToolDetail } from '@/lib/api'
import { splitAttachments, type AttachmentRef } from '@/lib/attachments'
import type { TurnChange } from '@/lib/file-panel'
import { modelName, sameModel } from '@/lib/models'
import type { ToolDetails } from '@/lib/tool-details'
import type { ToolMode } from '@/lib/view'
import { toolColor } from '@/lib/palette'
import { cn } from '@/lib/utils'

// 会话记录的渲染。历史回看和实时聊天共用：Entry 流 → 行（Row）→ 每行一个 memo 组件。
// tool_result 不单独成行，按 tool_use_id 挂回它的工具卡片上。
// 打开会话时拿到的只是最后一页（offset 是第一条在整个会话里的下标，行的 key 按它算，往上插一页不会让下面的重建），
// 工具卡片是精简版（block.lazy），展开时才取参数和输出的全文。

type Row = RowBody & { ei: number }
type RowBody =
  | { kind: 'user'; key: string; text: string; files?: AttachmentRef[]; images?: string[]; mid?: boolean } // 附件见 lib/attachments.ts；mid 见 Entry
  | { kind: 'command'; key: string; text: string }
  | { kind: 'output'; key: string; text: string }
  | { kind: 'text'; key: string; text: string }
  | { kind: 'thinking'; key: string; text: string }
  | { kind: 'tool'; key: string; block: Block }
  | { kind: 'result'; key: string; block: Block }
  | { kind: 'image'; key: string; src: string; user?: boolean }
  | { kind: 'note'; key: string; text: string }
  | { kind: 'model'; key: string; from: string; to: string }
  | { kind: 'changes'; key: string; files: TurnChange[]; partial?: boolean }
  | { kind: 'gap'; key: string } // 单独带来的那句话（Transcript 的 lead）和后面接着的之间：中间还有没加载的

// 注入在用户消息前后的系统包装标签（混在普通文字里也要剥掉，避免在气泡里露出原始 XML）
const INJECTED_TAG_RE = /<(system-reminder|ide_opened_file|ide_selection|local-command-caveat|user-prompt-submit-hook)(?:\s[^>]*)?>[\s\S]*?<\/\1>/gi
const ANY_TAG_RE = /<([a-zA-Z][a-zA-Z0-9_-]*)(?:\s[^>]*)?>([\s\S]*?)<\/\1>/g
// 这些根目录路径看着像斜杠命令，不能误判成 /command
const UNIX_PATH_RE = /^\/(?:tmp|etc|usr|var|opt|dev|bin|sbin|proc|sys|home|Users|Applications|Library|Volumes)\b/

// 把 Claude 注入的 <task-notification> 整理成一行简洁的状态提示（与 agy 的 note 行对齐）
function formatTaskNotifications(blocks: string[]): string {
  const items: string[] = []
  for (const body of blocks) {
    const status = body.match(/<status>([^<]+)<\/status>/i)?.[1]?.trim().toLowerCase()
    const summary = body.match(/<summary>([\s\S]*?)<\/summary>/i)?.[1]?.trim()
    const event = body.match(/<event>([\s\S]*?)<\/event>/i)?.[1]?.trim()
    const taskId = body.match(/<task-id>([^<]+)<\/task-id>/i)?.[1]?.trim()
    if (event?.includes('[Monitor expired')) {
      const label = summary?.replace(/^Monitor event:\s*/i, '').replace(/^"(.*)"$/, '$1')
      items.push(label ? `监视已到期：${label}` : '监视已到期')
      continue
    }
    if (event && !status) {
      const label = summary?.replace(/^Monitor event:\s*/i, '').replace(/^"(.*)"$/, '$1')
      const brief = event.split('\n')[0].trim().slice(0, 80)
      items.push(`监视事件${label ? `（${label}）` : ''}${brief ? `：${brief}` : ''}`)
      continue
    }
    if (status === 'running') continue
    const prefix =
      status === 'completed'
        ? '后台任务已完成'
        : status === 'failed' || status === 'error'
          ? '后台任务失败'
          : status === 'killed' || status === 'stopped' || status === 'canceled' || status === 'cancelled'
            ? '后台任务已停止'
            : '后台任务通知'
    const detail = (summary || taskId || '').replace(/\s+/g, ' ').slice(0, 120)
    items.push(detail ? `${prefix}：${detail}` : prefix)
  }
  return items.join(' · ')
}

// 用户消息里有不少 CLI 自己包的标签（斜杠命令、! 命令、本地命令输出、系统提醒、后台任务通知），分别处理
export function userRow(key: string, text: string): RowBody | null {
  const t = text.trim()
  if (!t) return null
  if (t.startsWith('[Request interrupted by user')) return { kind: 'note', key, text: '已中断' }
  // 整条都是标签（支持下划线和属性）：可能只有一段，也可能好几段连着（如 command-message + command-name、task-notification + system-reminder）
  const tags = [...t.matchAll(ANY_TAG_RE)]
  if (tags.length && !t.replace(ANY_TAG_RE, '').trim()) {
    const cmd = tags.find((m) => m[1] === 'command-name')
    if (cmd) {
      const args = tags.find((m) => m[1] === 'command-args')?.[2]?.trim()
      return { kind: 'command', key, text: [cmd[2].trim(), args].filter(Boolean).join(' ') }
    }
    const bash = tags.find((m) => m[1] === 'bash-input')
    if (bash) return { kind: 'command', key, text: `! ${bash[2].trim()}` }
    const out = tags
      .filter((m) => /stdout|stderr/i.test(m[1]))
      .map((m) => m[2].trim())
      .filter(Boolean)
      .join('\n')
    if (out) return { kind: 'output', key, text: out }
    const notifs = tags.filter((m) => m[1] === 'task-notification').map((m) => m[2])
    if (notifs.length) {
      const note = formatTaskNotifications(notifs)
      return note ? { kind: 'note', key, text: note } : null
    }
    return null // system-reminder、local-command-caveat、ide_opened_file 之类
  }
  // 普通消息前后偶尔粘着 IDE / system-reminder 注入标签：剥掉后再展示
  const clean = t.replace(INJECTED_TAG_RE, '').trim()
  if (!clean) return null
  // 网页里直接打的斜杠命令（/model sonnet、/compact …）也显示成命令，但排除 /tmp、/etc 等路径
  if (/^\/[a-zA-Z][\w:.-]*(?:\s[^\n]*)?$/.test(clean) && !UNIX_PATH_RE.test(clean)) return { kind: 'command', key, text: clean }
  return { kind: 'user', key, text: clean === t ? text : clean }
}

// saysSomething：这条会画成你说的话（气泡、斜杠命令），开一段、吸顶。服务端挑 Page.lead 用的是同一套（../../session_page.go）
export const saysSomething = (e: Entry) =>
  e.role === 'user' &&
  e.blocks.some((b) => {
    if (b.t !== 'text') return false
    if (splitAttachments(b.text ?? '')) return true
    const k = userRow('', b.text ?? '')?.kind
    return k === 'user' || k === 'command'
  })

function toRows(entries: Entry[], offset: number) {
  const rows: Row[] = []
  const results = new Map<string, Block>()
  const toolIds = new Set<string>()
  let model = '' // 上一条回复是哪个模型：换了（自己切的，或者被降级）就插一行
  entries.forEach((e, i) => {
    const ei = offset + i
    const push = (r: RowBody) => rows.push({ ...r, ei })
    if (e.role === 'assistant' && e.model) {
      if (model && !sameModel(model, e.model)) push({ kind: 'model', key: `${ei}-model`, from: model, to: e.model })
      model = e.model
    }
    // 网页发的消息，附件列在正文的 <attachments> 里；会话记录里 claude 那条还自带图片（base64），跟着附件一起显示
    const user = e.role === 'user'
    const images = user ? e.blocks.filter((b) => b.t === 'image' && b.text).map((b) => b.text!) : []
    const tagged = user && e.blocks.some((b) => b.t === 'text' && b.text?.includes('<attachments>\n'))
    e.blocks.forEach((b, bi) => {
      const key = `${ei}-${bi}`
      if (e.role === 'note') return push({ kind: 'note', key, text: b.text ?? '' })
      switch (b.t) {
        case 'text': {
          if (e.role === 'assistant') {
            push({ kind: 'text', key, text: b.text ?? '' })
            break
          }
          const att = splitAttachments(b.text ?? '')
          const row = userRow(key, att ? att.text : (b.text ?? ''))
          const r = row?.kind === 'user' && e.mid ? { ...row, mid: true } : row
          if (!att) {
            if (r) push(r)
          } else if (r?.kind === 'user') push({ ...r, files: att.files, images })
          else {
            if (r) push(r) // 带附件的斜杠命令之类：命令照常显示，附件另起一行
            push({ kind: 'user', key: `${key}-att`, text: '', files: att.files, images, mid: e.mid })
          }
          break
        }
        case 'thinking':
          push({ kind: 'thinking', key, text: b.text ?? '' })
          break
        case 'tool_use':
          toolIds.add(b.id ?? '')
          push({ kind: 'tool', key, block: b })
          break
        case 'tool_result':
          if (b.id && toolIds.has(b.id)) results.set(b.id, b)
          else push({ kind: 'result', key, block: b })
          break
        case 'image':
          if (b.text && !tagged) push({ kind: 'image', key, src: b.text, user })
          break
      }
    })
  })
  return { rows, results }
}

// ---- 每轮末尾的改动卡片 ----

// 在每轮对话的末尾（下一句用户消息之前、或者最后）插一张卡片，汇总这一轮改了哪些文件。
// 行数优先用工具结果里的（Claude 给的 diff），没有就用参数算的；没跑完的、出错的不算
// partialFirst：第一轮的开头在还没加载的更早一页里，它的卡片可能不全
function withChanges(rows: Row[], results: Map<string, Block>, partialFirst: boolean): Row[] {
  const out: Row[] = []
  let turn: ToolRow[] = []
  let first = partialFirst
  const flush = () => {
    const byPath = new Map<string, TurnChange>()
    for (const t of turn) {
      const res = results.get(t.block.id ?? '')
      if (!res || res.isError) continue
      for (const f of res.files?.length ? res.files : (t.block.files ?? [])) {
        const c = byPath.get(f.path) ?? { path: f.path, add: 0, del: 0, tools: [] }
        c.add += f.add
        c.del += f.del
        if (!c.status && f.status) c.status = f.status
        if (t.block.id && !c.tools.includes(t.block.id)) c.tools.push(t.block.id)
        byPath.set(f.path, c)
      }
    }
    // key 跟着这一轮第一次改动走：一轮还在跑时卡片原地更新，不会重新入场
    if (byPath.size)
      out.push({ kind: 'changes', key: `changes-${turn[0].key}`, ei: turn[turn.length - 1].ei, files: [...byPath.values()], partial: first })
    turn = []
  }
  for (const r of rows) {
    // 插进这一轮中间的话不算新的一轮，这一轮的改动还是一张卡片；新提问或斜杠命令结束上一轮
    if ((r.kind === 'user' && !r.mid) || r.kind === 'command') {
      flush()
      first = false
    }
    out.push(r)
    if (r.kind === 'tool' && r.block.files?.length) turn.push(r)
  }
  flush()
  return out
}

// ---- 合并 / 半开：连续的工具调用合成一行摘要，像 Claude App 里的「Ran 4 commands >」 ----
// 合并是摘要收着；半开是摘要点开了的样子：下面一个调用一行，参数和输出还收着

type ToolRow = Extract<Row, { kind: 'tool' }>
type Group = { key: string; ei: number; tools: ToolRow[] }

function groupTools(rows: Row[]): (Row | Group)[] {
  const out: (Row | Group)[] = []
  for (const r of rows) {
    const last = out[out.length - 1]
    // 向你提的问题不合进去：它是一次对话，要一直看得到当时选了什么
    if (r.kind !== 'tool' || r.block.name === 'AskUserQuestion') out.push(r)
    else if (last && 'tools' in last) last.tools.push(r)
    else out.push({ key: r.key, ei: r.ei, tools: [r] }) // key 用第一条的：后面续上的调用不会让这一组重新入场
  }
  return out
}

const KINDS: [string[], (n: number) => string][] = [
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

function groupLabel(tools: ToolRow[], cwd?: string) {
  if (tools.length === 1) {
    const b = tools[0].block
    const desc = b.name === 'Bash' && typeof b.input?.description === 'string' ? b.input.description : ''
    return desc || `${b.name} ${toolSummary(b.name ?? '', b.input, cwd)}`
  }
  const counts = new Map<string, number>()
  let other = 0
  for (const t of tools) {
    const k = KINDS.find(([names]) => names.includes(t.block.name ?? ''))
    if (k) counts.set(k[0][0], (counts.get(k[0][0]) ?? 0) + 1)
    else other++
  }
  const parts = KINDS.filter(([names]) => counts.has(names[0])).map(([names, fmt]) => fmt(counts.get(names[0])!))
  if (other) parts.push(`调用了 ${other} 次工具`)
  return parts.join('，')
}

const ToolGroup = memo(function ToolGroup({
  tools,
  results,
  cwd,
  live,
  runningTasks,
  defaultOpen,
}: {
  tools: ToolRow[]
  results: Map<string, Block>
  cwd?: string
  live?: boolean
  runningTasks?: Set<string>
  defaultOpen?: boolean
}) {
  const isBg = (id?: string) => !!id && !!runningTasks?.has(id)
  const running = tools.find((t) => (!!live && !results.has(t.block.id ?? '')) || isBg(t.block.id))
  const errors = tools.filter((t) => results.get(t.block.id ?? '')?.isError).length
  // 这一组的图标按工具类型上色（lib/palette.ts）：在跑的那个换成星，那一行字扫过同色的光
  const lead = (running ?? tools[tools.length - 1]).block.name ?? ''
  const color = toolColor(lead)
  return (
    <Collapsible defaultOpen={defaultOpen}>
      <CollapsibleTrigger className="group/tg flex max-w-full min-w-0 items-center gap-2 py-1 text-left text-sm text-muted-foreground transition-colors hover:text-foreground">
        {running ? <Spark state="tool" style={{ color }} /> : <span className="inline-flex" style={{ color }}>{toolIcon(lead)}</span>}
        <span className={cn('truncate', running && 'rc-shine')} style={running ? ({ '--p': color } as CSSProperties) : undefined}>
          {groupLabel(tools, cwd)}
        </span>
        {running && tools.length > 1 && (
          <span className="min-w-0 truncate font-mono text-xs opacity-70">· {toolSummary(running.block.name ?? '', running.block.input, cwd)}</span>
        )}
        {errors > 0 && (
          <span className="flex shrink-0 items-center gap-0.5 text-xs text-destructive">
            <XIcon className="size-3" />
            {errors}
          </span>
        )}
        <ChevronRightIcon className="size-3.5 shrink-0 transition-transform group-data-[state=open]/tg:rotate-90" />
      </CollapsibleTrigger>
      <CollapsibleContent className="mt-2 space-y-2 border-l-2 pl-3.5">
        {tools.map((t) => (
          <ToolCard
            key={t.key}
            mode="merged"
            block={t.block}
            result={results.get(t.block.id ?? '')}
            cwd={cwd}
            live={live && !results.has(t.block.id ?? '')}
            bgRunning={isBg(t.block.id)}
          />
        ))}
      </CollapsibleContent>
    </Collapsible>
  )
})

// ---- 分段：给吸顶用（components/pin.tsx） ----
// 一段 = 你说的一句话（消息或者斜杠命令）带上它后面的东西，到下一句为止。每段一个盒子，吸顶的那句只在自己的盒子里停着

type Item = Row | Group
type Section = { key: string; items: Item[] }

// 带附件的斜杠命令拆成了两行（命令、附件），算一句
const said = (r: Item): r is Extract<Row, { kind: 'user' | 'command' }> => !('tools' in r) && (r.kind === 'user' || r.kind === 'command')
const opens = (r: Item, prev?: Item) => said(r) && !(r.kind === 'user' && prev && said(prev) && prev.kind === 'command' && prev.ei === r.ei)

function useSections(items: Item[]) {
  // 往上加载更早的一页时，最上面那半段会并进新来的那一段：盒子的 key 跟着老成员走，已经画出来的行不用重建
  const known = useRef(new Map<string, string>())
  return useMemo(() => {
    const out: Section[] = []
    items.forEach((r, i) => {
      if (!out.length || opens(r, items[i - 1])) out.push({ key: '', items: [] })
      out[out.length - 1].items.push(r)
    })
    const next = new Map<string, string>()
    const used = new Set<string>()
    for (const s of out) {
      let key = s.items.map((r) => known.current.get(r.key)).find((k) => k !== undefined && !used.has(k)) ?? s.items[0].key
      while (used.has(key)) key += '+' // 回退以后下标会重用，保险起见别撞上
      used.add(key)
      s.key = key
      for (const r of s.items) next.set(r.key, key)
    }
    known.current = next
    return out
  }, [items])
}

const ToolDetailsContext = createContext<ToolDetails | undefined>(undefined)

// animateFrom：从第几条 Entry 起算「新来的」（和 offset 一样按整个会话的下标），做一个淡入上浮；打开页面时带来的历史不动
export const Transcript = memo(function Transcript({
  entries,
  offset = 0,
  lead,
  gap,
  tools,
  cwd,
  live,
  runningTasks,
  animateFrom,
  thinkingOpen = false,
  toolMode = 'merged',
}: {
  entries: Entry[]
  offset?: number
  // entries 从一轮回复的中间开始时，引出这一轮的那句话（Page.lead）：摆在最上面，照样吸顶。
  // gap 摆在它和后面接着的之间（加载中间那些记录的按钮）
  lead?: Lead | null
  gap?: ReactNode
  tools?: ToolDetails // 精简过的工具卡片从这里取全文
  cwd?: string
  live?: boolean
  runningTasks?: Set<string> // 仍在后台运行的 toolUseId 集合（子代理 / 后台命令 / 监视）
  animateFrom?: number
  thinkingOpen?: boolean // 右上角「思考」开关
  toolMode?: ToolMode // 右上角「工具调用」三档
}) {
  const { rows, results } = useMemo(() => {
    const t = toRows(entries, offset)
    const rows = withChanges(t.rows, t.results, offset > 0 && t.rows[0]?.kind !== 'user')
    const head = lead && lead.index < offset ? toRows([lead.entry], lead.index).rows : []
    if (!head.some(said)) return { rows, results: t.results }
    return { rows: [...head, { kind: 'gap', key: `${lead!.index}-gap`, ei: lead!.index } as Row, ...rows], results: t.results }
  }, [entries, offset, lead])
  const items = useMemo<Item[]>(() => (toolMode === 'expanded' ? rows : groupTools(rows)), [rows, toolMode])
  const sections = useSections(items)
  const pinned = !!useContext(PinContext)
  // 「复制」只在会话的正文里有（开了吸顶的地方），子代理的过程里不挂。Claude 的回复每轮只给最后一段挂（components/copy-button.tsx）；
  // 正在跑的那一轮还没说完，先不挂
  const replies = useMemo(() => {
    const out = new Set<string>()
    if (!pinned) return out
    sections.forEach((s, si) => {
      if (live && si === sections.length - 1) return
      const last = [...s.items].reverse().find((r) => !('tools' in r) && r.kind === 'text')
      if (last) out.add(last.key)
    })
    return out
  }, [sections, pinned, live])
  // 新来的行淡入上浮
  const enter = (r: Item) => cn(animateFrom !== undefined && r.ei >= animateFrom && 'animate-in duration-300 ease-out-expo fade-in slide-in-from-bottom-2')
  return (
    <ToolDetailsContext.Provider value={tools}>
      {sections.map((s, si) => (
        // 最后一段不要盒子：它后面还有正在写的字、进度那一行（在 Transcript 外面），吸顶的那句要一直停到那些也滚过去。
        // 没开吸顶的地方（子代理的过程）每段都不要盒子，和以前一样是平的一列
        <div key={s.key} className={pinned && si < sections.length - 1 ? 'flex flex-col gap-[inherit]' : 'contents'}>
          {s.items.map((r) => (
            // 你说的那几行自己不成盒子：吸顶的那句得直接待在这一段里，入场动画交给它里面的几块各自做
            <div key={r.key} className={said(r) ? 'group/msg contents' : cn(enter(r), replies.has(r.key) && 'group/msg')}>
              {'tools' in r ? (
                // key 跟着档位变：切换开关时每一组回到统一状态（单独点开、收起过的也复原）
                <ToolGroup key={toolMode} tools={r.tools} results={results} cwd={cwd} live={live} runningTasks={runningTasks} defaultOpen={toolMode === 'compact'} />
              ) : r.kind === 'gap' ? (
                gap
              ) : r.kind === 'changes' ? (
                <ChangeCard files={r.files} cwd={cwd} tools={tools} partial={r.partial} />
              ) : r.kind === 'tool' && r.block.name === 'AskUserQuestion' ? (
                <AskedQuestion
                  key={toolMode}
                  block={r.block}
                  result={results.get(r.block.id ?? '')}
                  live={live && !results.has(r.block.id ?? '')}
                  tools={tools}
                  defaultOpen={toolMode !== 'merged'}
                />
              ) : r.kind === 'tool' ? (
                // key 跟着档位变：切换开关时每张卡片回到统一状态（单独点开过的也收回去）
                <ToolCard
                  key={toolMode}
                  mode={toolMode}
                  block={r.block}
                  result={results.get(r.block.id ?? '')}
                  cwd={cwd}
                  live={live && !results.has(r.block.id ?? '')}
                  bgRunning={!!r.block.id && !!runningTasks?.has(r.block.id)}
                />
              ) : (
                <RowView row={r} thinkingOpen={thinkingOpen} enter={said(r) ? enter(r) : undefined} copy={pinned && (said(r) || replies.has(r.key))} />
              )}
            </div>
          ))}
        </div>
      ))}
    </ToolDetailsContext.Provider>
  )
})

// enter：入场动画的类。你说的那几行外面那层不成盒子（见 Transcript），由这里的每一块自己带。copy：下面挂「复制」
const RowView = memo(function RowView({ row, thinkingOpen, enter, copy }: { row: Row; thinkingOpen: boolean; enter?: string; copy?: boolean }) {
  switch (row.kind) {
    case 'user':
      // 三块各占这一段里的一行：附件、气泡、下面一排。气泡会吸顶（components/pin.tsx），另外两块照常滚走；
      // 这一列行距是 gap-3，附件和下面一排用负边距往气泡靠（附件留 8px：吸顶的那条往上多盖的就是这么多）
      // 下面一排：中途送达的标记、「复制」；网页对话里还有「回退」（RewindContext 给的，见 components/rewind.tsx）
      return (
        <>
          {row.files && row.files.length > 0 && (
            <div className={cn('flex justify-end', row.text && '-mb-1', enter)}>
              <AttachmentList files={row.files} images={row.images} />
            </div>
          )}
          {row.text && (
            <Pin className="rounded-2xl rounded-br-md bg-muted px-4 py-2.5 text-sm whitespace-pre-wrap break-words text-foreground" enter={enter}>
              {row.text}
            </Pin>
          )}
          <div className={cn('-mt-2.5 flex items-center justify-end gap-2 empty:hidden', enter)}>
            {row.mid && (
              <span
                className="flex items-center gap-1 text-[11px] text-muted-foreground"
                title="Claude 干活的时候发的，没等这一轮做完：插进了这一轮，它在下一次工具调用之后看到"
              >
                <CheckCheckIcon className="size-3 text-(--rc-done)" />
                中途送达
              </span>
            )}
            {copy && row.text && <CopyButton text={row.text} pinned />}
            <RewindButton ei={row.ei} />
          </div>
        </>
      )
    case 'command':
      return (
        <Pin as="code" className="rounded-md border bg-muted px-2.5 py-1.5 font-mono text-xs break-words" enter={enter}>
          {row.text}
        </Pin>
      )
    case 'output':
      return <Pre clamp={12}>{row.text}</Pre>
    case 'text':
      if (!copy) return <Markdown text={row.text} className="text-sm leading-relaxed" />
      // 按钮往左挪到和字对齐
      return (
        <>
          <Markdown text={row.text} className="text-sm leading-relaxed" />
          <div className="mt-1.5 -ml-2 flex">
            <CopyButton text={row.text} pinned />
          </div>
        </>
      )
    case 'thinking':
      return <Thinking key={String(thinkingOpen)} text={row.text} open={thinkingOpen} />
    case 'result':
      return <ToolResult text={row.block.text ?? ''} isError={row.block.isError} />
    case 'image':
      return row.user ? (
        <div className="flex justify-end">
          <img src={row.src} alt="" className="max-h-40 max-w-[85%] rounded-xl border" />
        </div>
      ) : (
        <img src={row.src} alt="" className="max-h-80 rounded-md border" />
      )
    case 'note':
      return (
        <div className="flex items-center gap-3 py-1 text-xs text-muted-foreground">
          <div className="h-px flex-1 bg-border" />
          {row.text}
          <div className="h-px flex-1 bg-border" />
        </div>
      )
    case 'model':
      return (
        <div className="flex items-center gap-3 py-1 text-xs text-muted-foreground">
          <div className="h-px flex-1 bg-border" />
          <span className="flex items-center gap-1.5" title={`${row.from} → ${row.to}`}>
            <CpuIcon className="size-3" />
            下面由 <span className="font-medium text-foreground">{modelName(row.to)}</span> 回复（之前是 {modelName(row.from)}）
          </span>
          <div className="h-px flex-1 bg-border" />
        </div>
      )
  }
  return null
})

function Thinking({ text, open }: { text: string; open: boolean }) {
  return (
    <Collapsible defaultOpen={open}>
      <CollapsibleTrigger className="group flex items-center gap-2 py-1 text-xs text-muted-foreground hover:text-foreground">
        <BrainIcon className="size-3.5" />
        思考过程
        <ChevronRightIcon className="size-3.5 transition-transform group-data-[state=open]:rotate-90" />
      </CollapsibleTrigger>
      <CollapsibleContent>
        <Markdown text={text} className="mt-2 border-l-2 pl-3.5 text-xs text-muted-foreground" />
      </CollapsibleContent>
    </Collapsible>
  )
}

const ToolCard = memo(function ToolCard({
  block,
  result,
  cwd,
  live,
  bgRunning,
  mode,
}: {
  block: Block
  result?: Block
  cwd?: string
  live?: boolean
  bgRunning?: boolean
  mode: ToolMode
}) {
  const name = block.name ?? '工具'
  // 组里的卡片（合并、半开）先收着，只看一行摘要；出错的也收着，行尾一个红叉就够了，要看报错再点开
  const [open, setOpen] = useState(mode !== 'merged')
  const stillLive = !!live || !!bgRunning
  return (
    <Collapsible open={open} onOpenChange={setOpen} className="rounded-lg border bg-card">
      <CollapsibleTrigger className="flex w-full min-w-0 items-center gap-2.5 px-3.5 py-2.5 text-left text-xs">
        <span className="inline-flex" style={{ color: toolColor(name) }}>
          {toolIcon(name)}
        </span>
        <span className="shrink-0 font-medium">{name}</span>
        <span className="min-w-0 flex-1 truncate font-mono text-muted-foreground">{toolSummary(name, block.input, cwd)}</span>
        {bgRunning ? (
          <span className="inline-flex shrink-0 items-center gap-1 text-[11px] text-(--rc-running)">
            <Loader2Icon className="size-3 animate-spin" />
            后台
          </span>
        ) : result ? (
          result.isError ? (
            <XIcon className="size-3.5 shrink-0 text-destructive" />
          ) : (
            <CheckIcon className="size-3.5 shrink-0 text-(--rc-done)" />
          )
        ) : live ? (
          <Loader2Icon className="size-3.5 shrink-0 animate-spin text-muted-foreground" />
        ) : (
          <CircleDotIcon className="size-3.5 shrink-0 text-muted-foreground/50" />
        )}
        <ChevronRightIcon className={cn('size-3.5 shrink-0 text-muted-foreground transition-transform', open && 'rotate-90')} />
      </CollapsibleTrigger>
      <CollapsibleContent className="space-y-2.5 border-t px-3.5 py-3">
        <ToolBody name={name} block={block} result={result} full={mode === 'expanded'} />
        {(name === 'Agent' || name === 'Task') && block.id && <AgentLogToggle toolUseId={block.id} cwd={cwd} live={stillLive} />}
      </CollapsibleContent>
    </Collapsible>
  )
})

// Agent / Task 调用：点开看这个子代理自己的过程（它的会话文件，见 components/subagents.tsx）
function AgentLogToggle({ toolUseId, cwd, live }: { toolUseId: string; cwd?: string; live?: boolean }) {
  const source = useSubagentSource()
  const [open, setOpen] = useState(false)
  if (!source) return null
  return (
    <Collapsible open={open} onOpenChange={setOpen}>
      <CollapsibleTrigger className="flex items-center gap-1.5 py-0.5 text-xs font-medium text-muted-foreground hover:text-foreground">
        <ChevronRightIcon className={cn('size-3.5 transition-transform duration-150', open && 'rotate-90')} />
        子代理的过程{live && '（还在跑）'}
      </CollapsibleTrigger>
      <CollapsibleContent className="mt-2 border-l pl-3.5">{open && <SubagentLog toolUseId={toolUseId} cwd={cwd} live={live} />}</CollapsibleContent>
    </Collapsible>
  )
}

// 卡片展开后的参数和输出。CollapsibleContent 收着时不挂载，所以挂上了就是展开了：精简过的这时才去取全文。
// 改文件的工具，结果里没带 diff 的也去取一次：服务端会在文件里找到改动的位置，补上行号和上下文
function ToolBody({ name, block, result, full }: { name: string; block: Block; result?: Block; full: boolean }) {
  const tools = useContext(ToolDetailsContext)
  const [detail, setDetail] = useState<ToolDetail | 'failed'>()
  const resultDiff = result && !result.lazy && hasHunks(result.files) ? result.files : undefined
  const needDiff = !!block.files?.length && !resultDiff && !!result && !result.isError
  useEffect(() => {
    if ((!block.lazy && !needDiff) || !block.id || !tools) return
    let alive = true
    tools.load(block.id).then((d) => alive && setDetail(d ?? 'failed'))
    return () => {
      alive = false
    }
  }, [block, tools, needDiff])

  if (block.lazy && detail === undefined)
    return (
      <p className="flex items-center gap-1.5 text-xs text-muted-foreground">
        <Loader2Icon className="size-3 animate-spin" /> 加载中…
      </p>
    )
  if (block.lazy && detail === 'failed') return <p className="text-xs text-destructive">取不到这次调用的详情，收起再展开试试</p>
  const got = detail === 'failed' ? undefined : detail // 只为补 diff 取的，取不到就按参数显示
  // 结果如果是之后实时推来的（没精简过），用它；否则用取回来的全文
  const res = result && !result.lazy ? { text: result.text ?? '', isError: result.isError } : got?.result
  return (
    <>
      <ToolInput name={name} input={got?.input ?? block.input} full={full} files={resultDiff ?? got?.files} />
      {res && <ToolResult text={res.text} isError={res.isError} full={full} />}
    </>
  )
}
