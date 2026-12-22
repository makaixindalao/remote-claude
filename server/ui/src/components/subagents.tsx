import { forwardRef, useCallback, useEffect, useMemo, useState } from 'react'
import { ChevronRightIcon, EyeIcon, Loader2Icon, TerminalIcon } from 'lucide-react'
import { PinContext } from '@/components/pin'
import { DrawnSpark, Spark } from '@/components/spark'
import { Transcript } from '@/components/transcript'
import { agentLabel, type Agent } from '@/lib/agents'
import { api, type Page, type Subagent } from '@/lib/api'
import { toolColor } from '@/lib/palette'
import { useSubagentSource } from '@/lib/subagent-source'
import { toolDetails } from '@/lib/tool-details'
import { cn } from '@/lib/utils'

// 子代理（Agent / Task 工具派出去的）和后台命令（Bash 的 run_in_background、Monitor 工具的监视）：
//   - AgentsPanel：对话页里还在跑的，一行一个（描述、类型 / 命令、跑了多久、子代理最近在干嘛），和 TUI 底下那排一样；
//     子代理点开就地看它的过程，开着时每几秒刷新（支持同时展开多个）。后台命令没有自己的记录，只显示命令
//   - SubagentLog：它的过程本身（它自己的会话文件），工具卡片里点开 Agent 调用也用它
// 数据见 ../../subagents.go

const agentTone = toolColor('Agent')
const shellTone = toolColor('Bash')
const monitorTone = toolColor('Monitor')

function elapsed(ms: number) {
  const s = Math.max(0, Math.floor(ms / 1000))
  if (s < 60) return `${s}s`
  const m = Math.floor(s / 60)
  if (m < 60) return `${m}m ${s % 60}s`
  return `${Math.floor(m / 60)}h ${m % 60}m`
}

function quietLabel(ms: number) {
  const s = Math.floor(ms / 1000)
  if (s < 60) return `${s}s 前更新`
  const m = Math.floor(s / 60)
  if (m < 60) return `${m}m 前更新`
  return `${Math.floor(m / 60)}h 前更新`
}

// 只在页面可见时走表，切回标签页立刻刷新；没有任务时不会挂载（见下面 AgentsPanel 外层守卫）
function useNow(ms: number) {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const tick = () => document.visibilityState === 'visible' && setNow(Date.now())
    const t = setInterval(tick, ms)
    document.addEventListener('visibilitychange', tick)
    return () => {
      clearInterval(t)
      document.removeEventListener('visibilitychange', tick)
    }
  }, [ms])
  return now
}

type AgentsPanelProps = { agents: Subagent[]; cwd?: string; agent?: Agent; skew?: number }

// 没有任务时直接返回 null，不挂 1s 定时器，避免空闲对话每秒空刷
export const AgentsPanel = forwardRef<HTMLElement, AgentsPanelProps>(function AgentsPanel(props, ref) {
  if (!props.agents.length) return null
  return <AgentsPanelBody {...props} ref={ref} />
})

const AgentsPanelBody = forwardRef<HTMLElement, AgentsPanelProps>(function AgentsPanelBody({ agents, cwd, agent = 'claude', skew = 0 }, ref) {
  const now = useNow(1000)
  const serverNow = now + skew
  const [open, setOpen] = useState<Set<string>>(() => new Set())
  const toggle = (key: string) =>
    setOpen((prev) => {
      const next = new Set(prev)
      if (next.has(key)) next.delete(key)
      else next.add(key)
      return next
    })
  const nAgents = agents.filter((a) => a.kind !== 'shell').length
  const nMonitors = agents.filter((a) => a.kind === 'shell' && a.type === 'monitor').length
  const nShells = agents.length - nAgents - nMonitors
  const mixedBg = agents.some((a) => a.background) && agents.some((a) => !a.background)
  return (
    <section ref={ref} aria-label="后台在跑的" className="overflow-hidden rounded-lg border bg-card text-sm">
      <h3 className="flex flex-wrap items-center gap-x-1.5 border-b px-3.5 py-2 text-xs text-muted-foreground">
        <span className="font-medium text-foreground">{nAgents && !nShells && !nMonitors ? '子代理' : '后台'}</span>
        {[nAgents > 0 && `${nAgents} 个子代理`, nMonitors > 0 && `${nMonitors} 个监视`, nShells > 0 && `${nShells} 条命令`]
          .filter(Boolean)
          .join(' · ')}
        在跑
        {agents.every((a) => a.background) && <span>· 跑完 {agentLabel[agent]} 会接着处理</span>}
      </h3>
      <ul className="divide-y">
        {agents.map((a, idx) => {
          const key = a.toolUseId || a.agentId || `task-${idx}`
          if (a.kind === 'shell') {
            // 监视：后台盯着一条命令的输出，有动静了叫 Claude 一声。agy 的后台命令 description 是它的说明、step 是命令
            const isMonitor = a.type === 'monitor'
            const Icon = isMonitor ? EyeIcon : TerminalIcon
            // 状态栏说还有，可会话文件里认不出是哪条（rcweb 起来之前就在跑的）：只报个数，别空着
            const unknown = !a.startedAt && !a.step
            return (
              <li key={key} className="flex min-w-0 items-start gap-2.5 px-3.5 py-2.5">
                <Icon className="mt-0.5 size-3.5 shrink-0" style={{ color: isMonitor ? monitorTone : shellTone }} />
                <span className="min-w-0 flex-1">
                  <span className="flex min-w-0 items-baseline gap-2">
                    <span className="truncate font-medium">{a.description || (isMonitor ? '监视' : '后台命令')}</span>
                    {isMonitor && a.description && <span className="shrink-0 text-xs text-muted-foreground">监视</span>}
                  </span>
                  {a.step && (
                    <span className="mt-0.5 block truncate font-mono text-xs text-muted-foreground" title={a.step}>
                      {a.step}
                    </span>
                  )}
                  {unknown && <span className="mt-0.5 block truncate text-xs text-muted-foreground">认不出是哪条，在终端里 /tasks 能看</span>}
                </span>
                {a.startedAt > 0 && (
                  <span className="shrink-0 pt-px text-xs text-muted-foreground tabular-nums">{elapsed(serverNow - a.startedAt)}</span>
                )}
              </li>
            )
          }
          const isOpen = open.has(key)
          const waiting = !!a.step?.startsWith('等你')
          const quietMs = a.updatedAt && a.updatedAt > 0 ? serverNow - a.updatedAt : 0
          return (
            <li key={key}>
              <button
                type="button"
                aria-expanded={isOpen}
                onClick={() => toggle(key)}
                className="flex w-full min-w-0 items-start gap-2.5 px-3.5 py-2.5 text-left transition-colors hover:bg-muted/50 focus-visible:bg-muted/50 focus-visible:outline-none"
              >
                {agent === 'claude' ? (
                  <Spark state="tool" className="mt-0.5 text-sm" style={{ color: waiting ? 'var(--rc-waiting)' : agentTone }} />
                ) : (
                  <DrawnSpark state="tool" className="mt-0.5 text-sm" style={{ color: waiting ? 'var(--rc-waiting)' : agentTone }} />
                )}
                <span className="min-w-0 flex-1">
                  <span className="flex min-w-0 items-baseline gap-2">
                    <span className="truncate font-medium">{a.description || a.type || '子代理'}</span>
                    {a.type && a.description && <span className="shrink-0 text-xs text-muted-foreground">{a.type}</span>}
                    {mixedBg && <span className="shrink-0 text-[11px] text-muted-foreground">{a.background ? '后台' : '前台'}</span>}
                  </span>
                  {a.step && (
                    <span
                      className={cn('mt-0.5 block truncate text-xs', waiting ? 'font-medium text-(--rc-waiting)' : 'text-muted-foreground')}
                      title={a.step}
                    >
                      {a.step}
                    </span>
                  )}
                  {!waiting && quietMs >= 30_000 && (
                    <span className="mt-0.5 block text-[11px] text-muted-foreground/80 tabular-nums">{quietLabel(quietMs)}</span>
                  )}
                </span>
                {a.startedAt > 0 && (
                  <span className="shrink-0 pt-px text-xs text-muted-foreground tabular-nums">{elapsed(serverNow - a.startedAt)}</span>
                )}
                <ChevronRightIcon className={cn('mt-0.5 size-3.5 shrink-0 text-muted-foreground transition-transform duration-150', isOpen && 'rotate-90')} />
              </button>
              {isOpen && (
                <div className="border-t bg-background/60 px-3.5 py-3">
                  <SubagentLog toolUseId={a.toolUseId} agentId={a.agentId} cwd={cwd} live />
                </div>
              )}
            </li>
          )
        })}
      </ul>
    </section>
  )
})

// SubagentLog：一个子代理的过程。只取最后一页，往上还有就给「更早的」；live 时每 4 秒刷新最后一页
export function SubagentLog({ toolUseId, agentId, cwd, live }: { toolUseId?: string; agentId?: string; cwd?: string; live?: boolean }) {
  const base = useSubagentSource()
  const q = toolUseId ? `tool=${encodeURIComponent(toolUseId)}` : `agent=${encodeURIComponent(agentId ?? '')}`
  const [page, setPage] = useState<Page>()
  const [error, setError] = useState('')
  const [older, setOlder] = useState(false)
  const tools = useMemo(() => (base ? toolDetails(`${base}${q}&`) : undefined), [base, q])

  const load = useCallback(async () => {
    if (!base) return
    try {
      const r = await api<{ page: Page }>(`${base}${q}`)
      // 往上翻过的时候，刷新只把新来的接到后面
      setPage((old) => (old && old.start < r.page.start ? { ...r.page, entries: [...old.entries.slice(0, r.page.start - old.start), ...r.page.entries], start: old.start, more: old.more } : r.page))
      setError('')
    } catch (e) {
      setError((e as Error).message)
    }
  }, [base, q])

  useEffect(() => {
    load()
    if (!live) return
    const poll = () => document.visibilityState === 'visible' && load()
    const t = setInterval(poll, 4000)
    document.addEventListener('visibilitychange', poll)
    return () => {
      clearInterval(t)
      document.removeEventListener('visibilitychange', poll)
    }
  }, [load, live])

  async function loadOlder() {
    if (!base || !page) return
    setOlder(true)
    try {
      const r = await api<{ page: Page }>(`${base}${q}&before=${page.start}`)
      setPage((p) => p && { ...p, entries: [...r.page.entries, ...p.entries], start: r.page.start, more: r.page.more })
    } finally {
      setOlder(false)
    }
  }

  if (!base) return null
  // 第一条是派它时给的任务说明，卡片上已经有了（而且往往很长），这里从它开始干活的地方看
  const skip = page && page.start === 0 && page.entries[0]?.role === 'user' ? 1 : 0
  if (error) return <p className="text-xs text-muted-foreground">{error}</p>
  if (!page)
    return (
      <p className="flex items-center gap-1.5 text-xs text-muted-foreground">
        <Loader2Icon className="size-3 animate-spin" /> 加载子代理的过程…
      </p>
    )
  return (
    <div className="flex max-h-[28rem] flex-col gap-2 overflow-y-auto overscroll-contain pr-1 text-[0.8125rem]">
      {page.more && (
        <button type="button" onClick={loadOlder} disabled={older} className="flex items-center justify-center gap-1.5 py-1.5 text-xs text-muted-foreground hover:text-foreground">
          {older && <Loader2Icon className="size-3 animate-spin" />}更早的
        </button>
      )}
      {page.entries.length <= skip ? (
        <p className="text-xs text-muted-foreground">还没开始干活</p>
      ) : (
        // 这里是嵌在对话里的小滚动区，里面的消息不吸顶
        <PinContext.Provider value={null}>
          <Transcript entries={page.entries.slice(skip)} offset={page.start + skip} tools={tools} cwd={cwd} live={live} toolMode="merged" />
        </PinContext.Provider>
      )}
    </div>
  )
}
