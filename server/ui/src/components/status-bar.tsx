import { Fragment, useEffect, useState, type ReactNode } from 'react'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useData } from '@/hooks/use-data'
import { AGENTS, type Agent } from '@/lib/agents'
import { api, type RateWindow, type Subagent } from '@/lib/api'
import { readLocal, writeLocal } from '@/lib/cache'
import { agentColor } from '@/lib/palette'
import { leaves } from '@/lib/pane-tree'
import { usePanes } from '@/lib/panes'
import { parseHash, useHash } from '@/lib/route'
import { jumpToTasks, useChatLive, type ContextUsage } from '@/lib/status'
import { cn } from '@/lib/utils'

// 页面底部常驻的一行，照本地 statusline（ccstatusline / zhima-statusline）的样子：
//   上下文 ▰▰▱ 30% · 60k/200k │ 5h ▰▱ 15% ↻3h53m │ 7d ▰▱ 40% ↻4d8h │ 后台 2
// 上下文打开网页对话或 Codex / Grok 终端时显示；
// 5h / 7d 读 GET /api/limits：claude 喂给状态栏的 rate_limits（zhima-statusline 显示的同一份，经 rcweb 转一道），
// 和 statusline 一样不为这个发任何网络请求。整个账号共用，取这台机器上最近报上来的。
// 开着的是 codex 的对话或终端时，换成 codex 自己的多档限额（5h / 7d）；agy / grok 下不显示 claude 的额度

type Window = { pct: number; resetsAt: number }
type ExtraUsage = { enabled: boolean; pct?: number; usedCredits?: number; monthlyLimit?: number }
type Limits = { fiveHour?: Window; sevenDay?: Window; sevenDayOpus?: Window; sevenDaySonnet?: Window; extra?: ExtraUsage; updatedAt: number; now?: number }

const STALE_AFTER = 5 * 60_000

// 上次拿到的先摆着（lib/cache.ts，每台机器各一份）：打开页面、换机器时这一行一开始就在，不会晚一拍才冒出来把页面顶一下
function useLimits() {
  const [limits, setLimits] = useState(() => readLocal<Limits>('limits'))
  const [skew, setSkew] = useState(0)
  useEffect(() => {
    let alive = true
    const load = (force = false) =>
      (force || document.visibilityState === 'visible') &&
      api<Limits>('/api/limits')
        .then((l) => {
          if (!alive) return
          if (typeof l.now === 'number' && l.now > 0) setSkew(l.now - Date.now())
          setLimits(l)
          writeLocal('limits', l)
        })
        .catch(() => {})
    const onVisible = () => load(false)
    const onRefresh = () => load(true)
    load()
    const t = setInterval(onVisible, 30_000)
    document.addEventListener('visibilitychange', onVisible)
    window.addEventListener('rcweb:limits-refresh', onRefresh)
    return () => {
      alive = false
      clearInterval(t)
      document.removeEventListener('visibilitychange', onVisible)
      window.removeEventListener('rcweb:limits-refresh', onRefresh)
    }
  }, [])
  return { limits, skew }
}

// 每半分钟走一次，倒计时跟着变；切回标签页时立刻对表，在后台时不空转
function useMinuteClock() {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const tick = () => document.visibilityState === 'visible' && setNow(Date.now())
    const t = setInterval(tick, 30_000)
    document.addEventListener('visibilitychange', tick)
    return () => {
      clearInterval(t)
      document.removeEventListener('visibilitychange', tick)
    }
  }, [])
  return now
}

export const countdown = (ms: number) => {
  const m = Math.max(0, Math.round(ms / 60_000))
  if (m < 60) return `${m}m`
  if (m < 24 * 60) return `${Math.floor(m / 60)}h${m % 60}m`
  const h = Math.floor(m / 60)
  return `${Math.floor(h / 24)}d${h % 24}h`
}

// 999,500 以上直接进位成 1M，避免出现 1000k
export const formatTokens = (n: number) => (n >= 999_500 ? `${+(n / 1_000_000).toFixed(1)}M` : n >= 1000 ? `${Math.round(n / 1000)}k` : `${n}`)

// 窗口分钟数 → 短标签：300 → 5h，10080 → 7d
export function rateWindowLabel(mins?: number): { short: string; full: string } {
  if (!mins || mins <= 0) return { short: '限额', full: 'Codex 账号限额' }
  if (mins % 1440 === 0) {
    const d = mins / 1440
    return { short: `${d}d`, full: `Codex ${d} 天窗口` }
  }
  if (mins % 60 === 0) {
    const h = mins / 60
    return { short: `${h}h`, full: `Codex ${h} 小时窗口` }
  }
  return { short: `${mins}m`, full: `Codex ${mins} 分钟窗口` }
}

// 客户端兜底：缓存或轮询间隔里窗口已经过了重置时间，立刻归零显示，不滞留旧的红/黄百分比
export function activeWindow(w: { pct: number; resetsAt?: number }, now: number): Window {
  if (w.resetsAt && w.resetsAt > 0 && w.resetsAt <= now) return { pct: 0, resetsAt: 0 }
  return { pct: w.pct, resetsAt: w.resetsAt ?? 0 }
}

// 会话名前缀推断 agent：在 tmux 列表或快照未到达前就能避免闪现错误的 Claude 额度
function agentFromSession(name?: string): Agent | undefined {
  if (!name) return undefined
  if (name.startsWith('cx-')) return 'codex'
  if (name.startsWith('ag-')) return 'agy'
  if (name.startsWith('gk-')) return 'grok'
  if (name.startsWith('cc-')) return 'claude'
  return undefined
}

const isAgentValue = (v?: string): v is Agent => !!v && (AGENTS as string[]).includes(v)

// 颜色和 statusline 一样三档：够用 / 注意 / 快满了
type Tone = { bar: string; text: string }
const tone = (pct: number, warn = 50, danger = 80): Tone =>
  pct >= danger
    ? { bar: 'bg-destructive', text: 'text-destructive' }
    : pct >= warn
      ? { bar: 'bg-amber-500', text: 'text-amber-600 dark:text-amber-400' }
      : { bar: 'bg-primary', text: 'text-foreground' }

function Meter({ pct, t }: { pct: number; t: Tone }) {
  return (
    <span className="relative hidden h-1.5 w-10 overflow-hidden rounded-full bg-muted sm:inline-block">
      {/* 用了一点也要看得见，所以最少画 2%；一点没用就空着，不然像个没画好的小圆点 */}
      {/* 一整条往左挪出去多少就是还剩多少：数变了滑过去，不改宽度，不用重排 */}
      <span
        className={cn('absolute inset-0 rounded-full transition-[translate,background-color] duration-700 ease-out-expo', t.bar)}
        style={{ translate: `${(pct > 0 ? Math.min(100, Math.max(2, pct)) : 0) - 100}% 0` }}
      />
    </span>
  )
}

function Segment({ label, tip, className, children }: { label: string; tip: ReactNode; className?: string; children: ReactNode }) {
  // tabIndex：能用 Tab 聚焦，键盘用户也看得到说明
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span
          tabIndex={0}
          className={cn(
            'flex shrink-0 cursor-default items-center gap-1.5 rounded-sm whitespace-nowrap outline-none focus-visible:ring-2 focus-visible:ring-ring/50',
            className,
          )}
        >
          <span className="text-muted-foreground">{label}</span>
          {children}
        </span>
      </TooltipTrigger>
      <TooltipContent side="top">{tip}</TooltipContent>
    </Tooltip>
  )
}

const Sep = () => <span className="text-border select-none">│</span>

function ContextSegment({ ctx, compacting, agent }: { ctx?: ContextUsage; compacting: boolean; agent?: Agent }) {
  if (compacting) {
    return (
      <span className="flex shrink-0 items-center gap-2 whitespace-nowrap">
        <span className="text-muted-foreground">上下文</span>
        <span className="progress-indeterminate w-16 sm:w-24" role="progressbar" aria-label="正在压缩上下文" />
        <span className="rc-shine">正在压缩…</span>
      </span>
    )
  }
  const total = ctx?.totalTokens
  const max = ctx?.maxTokens
  const pct = total !== undefined && max ? (total / max) * 100 : max ? ctx?.percentage : ctx?.percentage && ctx.percentage > 0 ? ctx.percentage : undefined
  // 知道 token 用量但不知道该模型窗口上限（如未知的 agy 模型）：直接显示 token 数，不瞎猜百分比
  if (pct === undefined && total !== undefined && total > 0) {
    return (
      <Segment
        label="上下文"
        tip={
          <div className="space-y-0.5">
            <div>
              {total.toLocaleString()} tokens（窗口上限未知）{ctx?.model && ` · ${ctx.model}`}
            </div>
          </div>
        }
      >
        <span className="tabular-nums text-foreground">{formatTokens(total)}</span>
      </Segment>
    )
  }
  if (pct === undefined) {
    const emptyTip = agent === 'agy' ? '这个对话回完第一轮后显示（也可在终端运行 /context）' : '这个对话回完第一轮后显示'
    return (
      <Segment label="上下文" tip={emptyTip}>
        <span className="text-muted-foreground">—</span>
      </Segment>
    )
  }
  // 自动压缩的阈值当「快满了」那一档（1M 窗口自动压缩在 ~97%，颜色危险线封顶 85% 及时提醒）
  const rawThreshold = ctx?.autoCompactThreshold && max ? (ctx.autoCompactThreshold / max) * 100 : 80
  const danger = Math.min(85, rawThreshold)
  const warn = ctx?.autoCompactThreshold && max ? Math.min(60, danger * 0.65) : 60
  const t = tone(pct, warn, danger)
  return (
    <Segment
      label="上下文"
      tip={
        <div className="space-y-0.5">
          <div>
            {total !== undefined && max ? `${total.toLocaleString()} / ${max.toLocaleString()} tokens` : `${pct.toFixed(0)}%`}
            {ctx?.model && ` · ${ctx.model}`}
          </div>
          {ctx?.isAutoCompactEnabled && ctx.autoCompactThreshold ? <div>到 {formatTokens(ctx.autoCompactThreshold)} 时自动压缩</div> : null}
        </div>
      }
    >
      <Meter pct={pct} t={t} />
      <span className={cn('tabular-nums', t.text)}>{Math.round(pct)}%</span>
      {total !== undefined && max ? (
        <>
          <span className="hidden text-muted-foreground tabular-nums sm:inline">
            {formatTokens(total)}/{formatTokens(max)}
          </span>
          {max >= 999_500 && <span className="text-muted-foreground tabular-nums sm:hidden">{formatTokens(max)}</span>}
        </>
      ) : null}
    </Segment>
  )
}

function LimitSegment({
  label,
  w,
  now,
  full,
  updatedAt,
  extra,
  extraUsage,
}: {
  label: string
  w: { pct: number; resetsAt?: number }
  now: number
  full: string
  updatedAt?: number
  extra?: { label: string; w: Window }[]
  extraUsage?: ExtraUsage
}) {
  const cur = activeWindow(w, now)
  const t = tone(cur.pct)
  const left = cur.resetsAt ? cur.resetsAt - now : 0
  // 只有 claude 在跑时才有人报：好一阵没报了就给一个可见提示（移动端也能看出来），免得把旧数当成现在的
  const age = updatedAt ? now - updatedAt : 0
  const stale = age >= STALE_AFTER
  const extraRows = extra?.map((e) => ({ label: e.label, w: activeWindow(e.w, now) }))
  return (
    <Segment
      label={label}
      className={cn(stale && 'opacity-75')}
      tip={
        <div className="space-y-0.5">
          <div>
            {full}已用 {cur.pct.toFixed(0)}%
            {cur.resetsAt
              ? ` · ${new Date(cur.resetsAt).toLocaleString([], { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit' })} 重置`
              : ''}
          </div>
          {extraRows?.map((e) => (
            <div key={e.label} className="text-muted-foreground">
              {e.label} {Math.round(e.w.pct)}%
            </div>
          ))}
          {extraUsage?.enabled && (
            <div className="text-muted-foreground">
              超额用量已开启
              {extraUsage.pct !== undefined ? ` · ${Math.round(extraUsage.pct)}%` : ''}
              {extraUsage.usedCredits !== undefined && extraUsage.monthlyLimit !== undefined
                ? `（$${(extraUsage.usedCredits / 100).toFixed(2)} / $${(extraUsage.monthlyLimit / 100).toFixed(0)}）`
                : ''}
            </div>
          )}
          {stale && <div className="text-amber-500">{countdown(age)}前的数据（暂无新上报）</div>}
        </div>
      }
    >
      <Meter pct={cur.pct} t={t} />
      <span className={cn('tabular-nums', t.text)}>{Math.round(cur.pct)}%</span>
      {left > 0 && <span className="text-muted-foreground tabular-nums">↻{countdown(left)}</span>}
      {stale && <span className="size-1.5 rounded-full bg-amber-500/80" aria-label={`${countdown(age)}前的数据`} />}
    </Segment>
  )
}

function TasksSegment({ chatId, agents }: { chatId: string; agents: Subagent[] }) {
  const nAgents = agents.filter((a) => a.kind !== 'shell').length
  const nMonitors = agents.filter((a) => a.kind === 'shell' && a.type === 'monitor').length
  const nShells = agents.length - nAgents - nMonitors
  const waiting = agents.some((a) => a.step?.startsWith('等你'))
  const summary = [nAgents > 0 && `${nAgents} 个子代理`, nMonitors > 0 && `${nMonitors} 个监视`, nShells > 0 && `${nShells} 条命令`]
    .filter(Boolean)
    .join(' · ')
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <button
          type="button"
          onClick={() => jumpToTasks(chatId)}
          className={cn(
            'flex shrink-0 items-center gap-1.5 rounded-sm whitespace-nowrap transition-colors hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:outline-none',
            waiting ? 'text-(--rc-waiting)' : 'text-muted-foreground',
          )}
        >
          <span className={cn('size-1.5 rounded-full', waiting ? 'animate-pulse bg-(--rc-waiting)' : 'animate-pulse bg-(--rc-running)')} />
          <span className="tabular-nums">{waiting ? `后台待处理 (${agents.length})` : `后台 ${agents.length}`}</span>
        </button>
      </TooltipTrigger>
      <TooltipContent side="top">
        {summary}在跑{waiting ? '（有子代理在等你批准）' : ''} · 点击定位
      </TooltipContent>
    </Tooltip>
  )
}

function codexWindows(h?: { limits?: RateWindow[]; limit?: number; resets?: number }): RateWindow[] {
  if (h?.limits?.length) return h.limits
  if (h?.limit) return [{ pct: h.limit, resetsAt: h.resets ?? 0 }]
  return []
}

export function StatusBar() {
  const route = parseHash(useHash())
  const chatId = route.name === 'chat' ? route.id : undefined
  const termSession = route.name === 'term' ? route.session : undefined
  const live = useChatLive(chatId)
  const { limits, skew: limitsSkew } = useLimits()
  const now = useMinuteClock()
  const serverNow = now + (live?.skew ?? limitsSkew)
  const { tmux } = useData()
  const layout = usePanes()
  const multiPane = leaves(layout.root).length > 1 && !layout.zoom

  const here = chatId ? tmux.find((t) => t.name === chatId) : termSession ? tmux.find((t) => t.name === termSession) : undefined
  const activeAgent: Agent | undefined =
    route.name === 'chat'
      ? (live?.agent ?? here?.agent ?? agentFromSession(chatId))
      : route.name === 'term'
        ? (here?.agent ?? (isAgentValue(route.mode) ? route.mode : agentFromSession(termSession)))
        : route.name === 'session'
          ? (isAgentValue(route.agent) ? route.agent : undefined)
          : undefined

  // 5h / 7d 是 Claude 账号的限额：开着 codex / agy / grok 的对话、终端或会话记录时不显示
  const other = !!activeAgent && activeAgent !== 'claude'
  const codex = activeAgent === 'codex'
  const cxLimits = codex ? codexWindows(here?.health) : []
  const five = other ? undefined : limits?.fiveHour
  const seven = other ? undefined : limits?.sevenDay
  const sevenExtra = [
    limits?.sevenDayOpus && { label: 'Opus 7d', w: limits.sevenDayOpus },
    limits?.sevenDaySonnet && { label: 'Sonnet 7d', w: limits.sevenDaySonnet },
  ].filter((x): x is { label: string; w: Window } => !!x)

  // 终端页若扫出上下文百分比（codex / grok / agy）也一并在状态栏显示
  const termCtx: ContextUsage | undefined = !chatId && here?.health?.context ? { percentage: here.health.context, model: here.health.model } : undefined
  const showCtx = !!chatId || !!termCtx
  const runningTasks = chatId && live?.agents?.length ? live.agents : undefined
  const hasLimits = !!(five || seven || cxLimits.length)
  // 分栏时底栏共用一行：标出当前聚焦的是哪个对话 / 终端，免得看岔
  const paneTitle = multiPane && (chatId || termSession) ? live?.title || here?.title || chatId || termSession : undefined

  if (!showCtx && !hasLimits && !runningTasks) return null

  return (
    <div data-slot="status-bar" className="flex h-8 shrink-0 items-center gap-3 overflow-x-auto border-t bg-background px-4 font-mono text-2xs [scrollbar-width:none] md:px-5">
      {paneTitle && (
        <>
          <span className="flex max-w-32 shrink-0 items-center gap-1.5 truncate font-sans text-muted-foreground" title={`当前栏：${paneTitle}`}>
            <span className="size-1.5 shrink-0 rounded-full" style={{ backgroundColor: agentColor[activeAgent ?? 'claude'] }} />
            <span className="truncate">{paneTitle}</span>
          </span>
          <Sep />
        </>
      )}
      {showCtx && <ContextSegment ctx={chatId ? live?.context : termCtx} compacting={!!chatId && live?.activity === 'compacting'} agent={activeAgent} />}
      {showCtx && hasLimits && <Sep />}
      {cxLimits.map((w, i) => {
        const meta = rateWindowLabel(w.windowMinutes)
        return (
          <Fragment key={w.windowMinutes ?? i}>
            {i > 0 && <Sep />}
            <LimitSegment
              label={cxLimits.length > 1 ? `Codex ${meta.short}` : meta.short === '限额' ? 'Codex 限额' : `Codex ${meta.short}`}
              w={w}
              now={serverNow}
              full={meta.full}
            />
          </Fragment>
        )
      })}
      {five && <LimitSegment label="5h" w={five} now={serverNow} full="5 小时窗口" updatedAt={limits?.updatedAt} />}
      {five && seven && <Sep />}
      {seven && (
        <LimitSegment
          label="7d"
          w={seven}
          now={serverNow}
          full="7 天窗口"
          updatedAt={limits?.updatedAt}
          extra={sevenExtra.length ? sevenExtra : undefined}
          extraUsage={limits?.extra}
        />
      )}
      {runningTasks && (
        <>
          {(showCtx || hasLimits) && <Sep />}
          <TasksSegment chatId={chatId!} agents={runningTasks} />
        </>
      )}
    </div>
  )
}
