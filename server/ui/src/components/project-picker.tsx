import { inDir } from '@/lib/path'
import { useEffect, useMemo, useRef, type KeyboardEvent, type ReactNode } from 'react'
import { AgentMark } from '@/components/agent-mark'
import { StatusDot } from '@/components/state-dot'
import { AGENTS, agentLabel, type Agent } from '@/lib/agents'
import { isAgent, projectLabel, type Project, type TmuxSession } from '@/lib/api'
import { timeAgo } from '@/lib/format'
import { cn } from '@/lib/utils'

// 新对话页上半截（views/new-chat.tsx）：一行统计，下面把项目一张张铺开当单选 —— 最近有动静的排前面，
// 每张写着多久前用过、多少个会话、近 7 天几个有动静、各 CLI 各几个，里面有对话在跑 / 在等你的标出来。
// 数都是 /api/projects 和 /api/tmux 里现成的，不另外请求

type Live = { running: number; waiting: number }

// 各项目里有几个对话在跑、几个在等你。对话的目录归哪个项目和后端一个算法（../../projects.go 的 ownedBy）：
// 在项目子目录里开的也算它的，嵌套的项目归里面那个 —— 所以拿全部项目来认，隐藏的也在内
export function liveByProject(projects: Project[], tmux: TmuxSession[]) {
  const deepFirst = [...projects].sort((a, b) => b.path.length - a.path.length)
  const live = new Map<string, Live>()
  for (const t of tmux) {
    if (!isAgent(t) || (t.status !== 'running' && t.status !== 'waiting')) continue
    const p = deepFirst.find((p) => inDir(p.path, t.path))
    if (!p) continue
    const n = live.get(p.name) ?? { running: 0, waiting: 0 }
    n[t.status]++
    live.set(p.name, n)
  }
  return live
}

// 最近有动静的排前面。顺序只在进页面时定一次（那会儿手上要是缓存的旧数据，服务器的到了再定一次）：
// 在跑的项目每 10 秒刷新一回 lastActive 都在变，跟着重排的话，正要点的那张会从手底下挪走。项目多了、少了才重排
export function useRecencyOrder(projects: Project[], fresh: boolean) {
  const names = projects.map((p) => p.name).join('\n')
  const latest = useRef(projects)
  latest.current = projects
  const order = useMemo(
    () => [...latest.current].sort((a, b) => b.lastActive - a.lastActive || a.name.localeCompare(b.name)).map((p) => p.name),
    [names, fresh], // 故意不跟着 projects 变
  )
  const byName = new Map(projects.map((p) => [p.name, p]))
  return order.flatMap((n) => byName.get(n) ?? [])
}

// 各 CLI 各有几个会话：标志 + 数。标志的形状各不相同，不靠颜色分（codex 的蓝和 grok 的紫，色弱看着差不多）
function AgentCounts({ counts, className }: { counts: Partial<Record<Agent, number>>; className?: string }) {
  const used = AGENTS.filter((a) => counts[a])
  return (
    <span className={cn('flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1', className)} title={used.map((a) => `${agentLabel[a]} ${counts[a]} 个`).join(' · ')}>
      {used.map((a) => (
        <span key={a} className="flex shrink-0 items-center gap-1 tabular-nums">
          <AgentMark agent={a} className="size-3.5" />
          <span className="sr-only">{agentLabel[a]}</span>
          {counts[a]}
        </span>
      ))}
    </span>
  )
}

const usedAgents = (counts?: Partial<Record<Agent, number>>) => AGENTS.filter((a) => counts?.[a]).length

function Stat({ label, value, mark, children }: { label: string; value: number; mark?: ReactNode; children?: ReactNode }) {
  return (
    <div className="flex min-w-0 flex-col gap-1 bg-card px-4 py-3.5 last:odd:col-span-2 @2xl:px-5 @2xl:last:odd:col-span-1">
      <dt className="text-xs text-muted-foreground">{label}</dt>
      <dd className="flex items-center gap-2 text-2xl leading-8 font-semibold tracking-tight">
        {value.toLocaleString()}
        {mark && <span className="flex text-base">{mark}</span>}
      </dd>
      <dd className="flex min-h-4 min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-xs text-muted-foreground">{children}</dd>
    </div>
  )
}

// 页面最上面那一行统计。projects：页面上列着的那些；hidden：没列出来的（隐藏了的）有几个
export function ProjectStats({ projects, tmux, hidden, where }: { projects: Project[]; tmux: TmuxSession[]; hidden: number; where: string }) {
  const sessions = projects.reduce((n, p) => n + p.sessions, 0)
  const archived = projects.reduce((n, p) => n + p.archived, 0)
  const byAgent: Partial<Record<Agent, number>> = {}
  for (const p of projects) for (const a of AGENTS) if (p.agents?.[a]) byAgent[a] = (byAgent[a] ?? 0) + p.agents[a]
  // 老版本的节点不报 recent：那一格就不摆
  const hasRecent = projects.some((p) => p.recent !== undefined)
  const recent = projects.reduce((n, p) => n + (p.recent ?? 0), 0)
  const busiest = projects.reduce<Project | undefined>((top, p) => ((p.recent ?? 0) > (top?.recent ?? 0) ? p : top), undefined)
  const chats = tmux.filter(isAgent)
  const running = chats.filter((t) => t.status === 'running').length
  const waiting = chats.filter((t) => t.status === 'waiting').length

  return (
    // 格子之间的细线是露出来的底色：两列、四列换着排都不用管哪边该画线
    <dl className={cn('grid grid-cols-2 gap-px overflow-hidden rounded-xl border bg-border', hasRecent ? '@2xl:grid-cols-4' : '@2xl:grid-cols-3')}>
      <Stat label="项目" value={projects.length}>
        {hidden > 0 ? `另有 ${hidden} 个已隐藏` : `都在 ${where} 上`}
      </Stat>
      <Stat label="会话" value={sessions}>
        {usedAgents(byAgent) > 1 && <AgentCounts counts={byAgent} />}
        {archived > 0 && <span>{usedAgents(byAgent) > 1 ? `已归档 ${archived}` : `另有 ${archived} 个已归档`}</span>}
        {usedAgents(byAgent) <= 1 && archived === 0 && (sessions ? '都没归档' : '还没有会话')}
      </Stat>
      {hasRecent && (
        <Stat label="近 7 天有动静" value={recent}>
          {busiest ? (
            // 放不下时截的是项目名，后面的数留着
            <span className="flex min-w-0 gap-1" title={busiest.name}>
              <span className="truncate">{busiest.name}</span>
              <span className="shrink-0">最多，{busiest.recent} 个</span>
            </span>
          ) : (
            '这一周没开过工'
          )}
        </Stat>
      )}
      <Stat label="正在跑" value={running} mark={running > 0 && <StatusDot status="running" />}>
        {waiting > 0 ? (
          <span className="flex items-center gap-1.5 font-medium text-(--rc-waiting)">
            <StatusDot status="waiting" />
            {waiting} 个在等你回答
          </span>
        ) : running > 0 ? (
          '没有在等你的'
        ) : (
          '现在都闲着'
        )}
      </Stat>
    </dl>
  )
}

// 项目铺开当单选。键盘：Tab 进来停在选中的那张，方向键只挪焦点，空格 / 回车才选 ——
// 选了项目输入框会重建并把焦点接过去（草稿是按项目存的），方向键一动就选的话走一步焦点就没了
export function ProjectPicker({
  projects,
  value,
  onChange,
  live,
  labelledBy,
}: {
  projects: Project[]
  value: string
  onChange: (name: string) => void
  live: Map<string, Live>
  labelledBy?: string
}) {
  const ref = useRef<HTMLDivElement>(null)
  // 点别处的「在这个项目里开新对话」进来的，那个项目可能排在看不见的地方
  const ready = projects.length > 0
  useEffect(() => {
    if (ready) ref.current?.querySelector('[aria-checked=true]')?.scrollIntoView({ block: 'nearest' })
  }, [ready])

  function onKeyDown(e: KeyboardEvent<HTMLDivElement>) {
    const tiles = [...e.currentTarget.querySelectorAll<HTMLElement>('[role=radio]')]
    const at = tiles.indexOf(document.activeElement as HTMLElement)
    if (at < 0) return
    const to =
      e.key === 'ArrowRight' || e.key === 'ArrowDown'
        ? (at + 1) % tiles.length
        : e.key === 'ArrowLeft' || e.key === 'ArrowUp'
          ? (at - 1 + tiles.length) % tiles.length
          : e.key === 'Home'
            ? 0
            : e.key === 'End'
              ? tiles.length - 1
              : -1
    if (to < 0) return
    e.preventDefault()
    tiles[to].focus()
  }

  const tabStop = projects.some((p) => p.name === value) ? value : projects[0]?.name
  return (
    <div ref={ref} role="radiogroup" aria-labelledby={labelledBy} onKeyDown={onKeyDown} className="grid gap-3 @xl:grid-cols-2 @4xl:grid-cols-3">
      {projects.map((p) => {
        const on = p.name === value
        const now = live.get(p.name)
        return (
          <button
            key={p.name}
            type="button"
            role="radio"
            aria-checked={on}
            tabIndex={p.name === tabStop ? 0 : -1}
            onClick={() => onChange(p.name)}
            title={p.path}
            className={cn(
              'flex min-w-0 flex-col gap-2 rounded-xl border bg-card px-4 py-3.5 text-left outline-none transition-colors duration-150',
              'focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50',
              // 选中：垫一层陶土色。固定 9% —— 再深（深色主题的 --rc-tint 是 17%），「在跑」的陶土色字压在上面不够 4.5:1；
              // 灰字（--meta）换成从正文色调出来的，灰的压在带颜色的底上发虚
              on
                ? 'border-[color-mix(in_oklab,var(--primary)_48%,transparent)] bg-[color-mix(in_oklab,var(--primary)_9%,var(--card))] [--meta:color-mix(in_oklab,var(--foreground)_72%,transparent)]'
                : 'hover:border-[color-mix(in_oklab,var(--foreground)_22%,transparent)] hover:bg-muted/60 [--meta:var(--muted-foreground)]',
              p.hidden && !on && 'text-muted-foreground',
            )}
          >
            <span className="flex w-full items-center gap-2.5">
              <span
                aria-hidden
                className={cn(
                  'flex size-4 shrink-0 items-center justify-center rounded-full border transition-colors duration-150',
                  on ? 'border-primary bg-primary' : 'border-[color-mix(in_oklab,var(--foreground)_30%,transparent)] bg-background',
                )}
              >
                {on && <span className="size-1.5 rounded-full bg-primary-foreground" />}
              </span>
              <span className="truncate text-sm font-medium">{projectLabel(p)}</span>
              <span className="ml-auto flex shrink-0 items-center gap-2.5 pl-1 text-xs text-(--meta)">
                {now?.waiting ? (
                  <span className="flex items-center gap-1 font-medium text-(--rc-waiting)" title={`${now.waiting} 个对话在等你回答`}>
                    <StatusDot status="waiting" />
                    等你 {now.waiting}
                  </span>
                ) : null}
                {now?.running ? (
                  <span className="flex items-center gap-1.5 font-medium text-(--rc-running)" title={`${now.running} 个对话在跑`}>
                    <StatusDot status="running" />
                    在跑 {now.running}
                  </span>
                ) : null}
                {!now && (p.lastActive ? timeAgo(p.lastActive) : '还没用过')}
              </span>
            </span>
            <span className="flex w-full flex-wrap items-center justify-between gap-x-3 gap-y-1.5 pl-6.5 text-xs text-(--meta)">
              <span className="min-w-0 max-w-full">
                {p.sessions ? `${p.sessions} 个会话` : '还没有会话'}
                {!!p.recent && ` · 近 7 天 ${p.recent} 个`}
              </span>
              {usedAgents(p.agents) > 1 && <AgentCounts counts={p.agents!} />}
            </span>
          </button>
        )
      })}
    </div>
  )
}
