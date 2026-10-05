import { Fragment, useEffect, useState, type CSSProperties, type ReactNode } from 'react'
import { CheckIcon, ChevronRightIcon, ShieldIcon, SquareIcon, TriangleAlertIcon, XIcon } from 'lucide-react'
import { useTheme } from 'next-themes'
import { AgentBadge } from '@/components/agent-badge'
import { PageHeader } from '@/components/page-header'
// 这一页调的是自己画的那颗逐帧星（现在给 codex / grok 用）；正式页面上 claude 用的是官方标志（ClaudeMark）
import { DrawnSpark as Spark, Spark as ClaudeMark } from '@/components/spark'
import { ClaudeSpinner, StatusDot, statusLabel, useBeat } from '@/components/state-dot'
import { toolIcon } from '@/components/tool-view'
import type { AgentStatus } from '@/lib/api'
import { DEFAULT_TUNING, type SparkTuning } from '@/lib/spark-frames'
import { cn } from '@/lib/utils'
import './demo.css'

// 演示页（#/demo）：新的运行动画和配色，和以前的并排对比。2026-09-26 定了（小标记用小号星、扫光用 A、配色全换），
// 已经换到正式页面上；「现在」那一侧还是以前的 ClaudeSpinner / .shimmer，留作对照

type Small = 'dot' | 'spark'
type Shine = 'a' | 'b'

export function DemoView() {
  const [tuning, setTuning] = useState<SparkTuning>(DEFAULT_TUNING)
  const [rm, setRm] = useState(false)
  const [small, setSmall] = useState<Small>('dot')
  const [shine, setShine] = useState<Shine>('a')
  const { resolvedTheme, setTheme } = useTheme()
  const beat = useBeat()
  const reduced = rm || undefined // 不开就跟着系统设置走

  return (
    <>
      <PageHeader title="演示：运行动画与配色" subtitle="新方案已经用在各个页面上（小号星、扫光 A、新配色），左边是以前的样子" />
      <div className="min-h-0 flex-1 overflow-y-auto">
        <div className={cn('rc-demo mx-auto max-w-5xl space-y-10 p-4 md:p-6', rm && 'rc-demo-rm')} style={beat}>
          <div className="flex flex-wrap gap-2">
            <Seg
              value={resolvedTheme === 'dark' ? 'dark' : 'light'}
              onChange={setTheme}
              options={[
                ['light', '浅色'],
                ['dark', '深色'],
              ]}
            />
            <Seg
              value={rm ? 'rm' : 'on'}
              onChange={(v) => setRm(v === 'rm')}
              options={[
                ['on', '动画'],
                ['rm', '减少动态'],
              ]}
            />
          </div>

          <Section
            title="1 · 运行中的星"
            lead="第一格是现在线上的那颗。后面三格是新画的：不旋转，像 Claude 官方那样逐帧播放，按状态换动作。造型照 Claude 那种手绘星的风格自己画：12 条粗光芒长短、角度都不规则，中心一团实心。每格下面三个小的是 14 / 16 / 24px 的实际大小。"
          >
            <div className="rounded-xl border bg-card p-3 md:p-4">
              <div className="grid grid-cols-2 gap-2.5 sm:grid-cols-3 lg:grid-cols-5">
                <Cell title="现在" desc="8 秒转一圈 + 2 秒伸缩" mark={(cls) => <ClaudeSpinner className={cls} />} />
                {/* 本机有官方的逐帧画面（lib/claude-frames.local.ts）就按帧播，没有就是官方标志整颗呼吸 */}
                <Cell title="Claude · 思考" desc="正式页面上的：手绘的星一直在抖（没有官方帧时缩成点再绽开）" mark={(cls) => <ClaudeMark state="think" reduced={reduced} className={cls} style={spark} />} />
                <Cell title="Claude · 回复" desc="同上（没有官方帧时整颗轻轻起伏）" mark={(cls) => <ClaudeMark state="write" reduced={reduced} className={cls} style={spark} />} />
                <Cell title="Claude · 跑工具" desc="光芒散成一圈点再聚回（没有官方帧时明暗呼吸）" mark={(cls) => <ClaudeMark state="tool" reduced={reduced} className={cls} style={spark} />} />
                <Cell title="思考" desc="一个点绽放成星再收回（发出去、还没回字时）" mark={(cls) => <Spark state="think" tuning={tuning} reduced={reduced} className={cls} style={spark} />} />
                <Cell title="回复" desc="星一直在，轻轻起伏（正在输出文字）" mark={(cls) => <Spark state="write" tuning={tuning} reduced={reduced} className={cls} style={spark} />} />
                <Cell title="跑工具" desc="光芒散成一圈点、转一格、再聚回" mark={(cls) => <Spark state="tool" tuning={tuning} reduced={reduced} className={cls} style={spark} />} />
                <Cell
                  title="后台 / 小号"
                  desc="灰色慢一半的星；呼吸圆点（陶土 / 灰）"
                  mark={(cls) => <Spark state="write" slow tuning={tuning} reduced={reduced} className={cn(cls, 'text-muted-foreground')} />}
                  sizes={
                    <>
                      <Spark state="write" slow tuning={tuning} reduced={reduced} className="text-sm text-muted-foreground" />
                      <span className="rc-bdot text-base" style={spark} />
                      <span className="rc-bdot slow text-2xl text-muted-foreground" />
                    </>
                  }
                />
              </div>
              <div className="mt-4 grid gap-x-6 gap-y-2 text-sm md:grid-cols-3">
                <Knob label="每帧" min={60} max={160} step={10} value={tuning.ms} fmt={(v) => `${v}ms`} onChange={(ms) => setTuning({ ...tuning, ms })} />
                <Knob label="手绘抖动" min={0} max={1.5} step={0.1} value={tuning.amp} fmt={(v) => v.toFixed(1)} onChange={(amp) => setTuning({ ...tuning, amp })} />
                <Knob label="绽放时扭转" min={0} max={30} step={2} value={tuning.twist} fmt={(v) => `${v}°`} onChange={(twist) => setTuning({ ...tuning, twist })} />
              </div>
              <p className="mt-2 text-xs text-muted-foreground">抖动调到 0 是纯几何的，调高更像手绘。扭转是绽放的同时顺带拧一点角度、收回时拧回来，不是持续旋转。</p>
            </div>
          </Section>

          <Section
            title="2 · 状态文字的扫光"
            lead="现在是灰→黑匀速循环。新的两种都是同色系的一道光扫过、两头各停一会儿：A 是灰字扫过陶土色的光（claude.ai 的思路），B 是整行陶土色字扫过更亮的光（Claude Code 终端的思路）。"
          >
            <div className="grid gap-3 md:grid-cols-2">
              <Box tag="现在">
                <Activity mark={<ClaudeSpinner className="text-base" />} secs="12s" label={<span className="shimmer font-medium">正在运行 Bash…</span>} />
                <Activity mark={<ClaudeSpinner className="text-base" />} secs="3s" label={<span className="shimmer font-medium">思考中…</span>} />
              </Box>
              {(['a', 'b'] as const).map((v) => (
                <Box key={v} tag={v === 'a' ? '新 · A 灰字 + 陶土光' : '新 · B 陶土字 + 亮光'} fresh>
                  {(
                    [
                      ['tool', '12s', '正在运行 Bash…'],
                      ['think', '3s', '思考中…'],
                      ['write', '41s', '正在回复…'],
                    ] as const
                  ).map(([st, secs, label]) => (
                    <Activity
                      key={st}
                      mark={<Spark state={st} tuning={tuning} reduced={reduced} className="text-base" style={spark} />}
                      secs={secs}
                      label={<span className={cn('rc-shine font-medium', v === 'b' && 'clay')}>{label}</span>}
                    />
                  ))}
                </Box>
              ))}
              <Stall tuning={tuning} reduced={reduced} />
            </div>
          </Section>

          <Section
            title="3 · 放进界面里看"
            lead="同一段界面，左边是现在的，右边是新方案。新方案里同一屏只有底部状态行放完整的星；侧栏和工具行用下面选的小号标记，工具行按工具类型上色，权限模式、agent 也各有颜色。"
          >
            <div className="mb-3 flex flex-wrap items-center gap-2 text-sm">
              <span className="text-muted-foreground">侧栏小标记</span>
              <Seg
                value={small}
                onChange={(v) => setSmall(v as Small)}
                options={[
                  ['dot', '呼吸圆点'],
                  ['spark', '小号星'],
                ]}
              />
              <span className="ml-2 text-muted-foreground">状态文字</span>
              <Seg
                value={shine}
                onChange={(v) => setShine(v as Shine)}
                options={[
                  ['a', 'A 灰字'],
                  ['b', 'B 陶土字'],
                ]}
              />
            </div>
            <div className="grid gap-3 md:grid-cols-2">
              <Mock fresh={false} small={small} shine={shine} tuning={tuning} reduced={reduced} />
              <Mock fresh small={small} shine={shine} tuning={tuning} reduced={reduced} />
            </div>
          </Section>

          <Section
            title="4 · 配色"
            lead="底色、正文不变，颜色只落在状态、权限模式、agent、工具这些有含义的地方。所有文字色在浅色和深色主题的背景、卡片、灰底、侧栏四种底色上对比度都 ≥ 4.5:1（按 WCAG 公式算过）。"
          >
            <Palette tuning={tuning} reduced={reduced} />
          </Section>
        </div>
      </div>
    </>
  )
}

const spark: CSSProperties = { color: 'var(--rc-spark)' }

function Section({ title, lead, children }: { title: string; lead: string; children: ReactNode }) {
  return (
    <section>
      <h2 className="font-semibold">{title}</h2>
      <p className="mt-1 mb-3 max-w-[68ch] text-sm text-muted-foreground">{lead}</p>
      {children}
    </section>
  )
}

function Seg({ value, onChange, options }: { value: string; onChange: (v: string) => void; options: [string, string][] }) {
  return (
    <div className="inline-flex gap-0.5 rounded-lg border bg-card p-0.5">
      {options.map(([v, label]) => (
        <button
          key={v}
          type="button"
          aria-pressed={value === v}
          onClick={() => onChange(v)}
          className={cn('rounded-md px-2.5 py-0.5 text-sm text-muted-foreground', value === v && 'bg-muted font-medium text-foreground')}
        >
          {label}
        </button>
      ))}
    </div>
  )
}

function Cell({ title, desc, mark, sizes }: { title: string; desc: string; mark: (cls: string) => ReactNode; sizes?: ReactNode }) {
  return (
    <div className="flex flex-col items-center gap-3 rounded-lg border bg-background px-2 pt-4 pb-3">
      <div className="text-[64px] leading-none">{mark('')}</div>
      <div className="flex items-center gap-3.5">{sizes ?? [mark('text-sm'), mark('text-base'), mark('text-2xl')].map((m, i) => <span key={i} className="inline-flex">{m}</span>)}</div>
      <div className="text-center text-xs leading-snug text-muted-foreground">
        <div className="text-sm font-semibold text-foreground">{title}</div>
        {desc}
      </div>
    </div>
  )
}

function Knob({ label, min, max, step, value, fmt, onChange }: { label: string; min: number; max: number; step: number; value: number; fmt: (v: number) => string; onChange: (v: number) => void }) {
  return (
    <label className="grid grid-cols-[auto_1fr_4.5ch] items-center gap-2">
      {label}
      <input type="range" min={min} max={max} step={step} value={value} onChange={(e) => onChange(+e.target.value)} className="w-full accent-primary" />
      <output className="text-right text-muted-foreground tabular-nums">{fmt(value)}</output>
    </label>
  )
}

function Box({ tag, fresh, children }: { tag: ReactNode; fresh?: boolean; children: ReactNode }) {
  return (
    <div className="rounded-xl border bg-card p-3">
      <Tag fresh={fresh}>{tag}</Tag>
      <div className="mt-2">{children}</div>
    </div>
  )
}

function Tag({ fresh, children }: { fresh?: boolean; children: ReactNode }) {
  return fresh ? (
    <span className="rc-chip text-xs font-semibold" style={{ '--c': 'var(--rc-running)' } as CSSProperties}>
      {children}
    </span>
  ) : (
    <span className="inline-flex rounded-full bg-muted px-2 py-0.5 text-xs font-semibold text-muted-foreground">{children}</span>
  )
}

// 和 views/chat.tsx 里 Activity 那一行同样的排版
function Activity({ mark, secs, label, className, style }: { mark: ReactNode; secs: string; label: ReactNode; className?: string; style?: CSSProperties }) {
  return (
    <div className={cn('flex min-h-8 items-center gap-2 py-1 text-sm', className)} style={style}>
      {mark}
      <span className="text-muted-foreground tabular-nums">{secs} ·</span>
      {label}
    </div>
  )
}

// 一直没有新输出：10 秒后往红色过渡、扫光停下，30 秒提示可能卡住。演示加速 4 倍
function Stall({ tuning, reduced }: { tuning: SparkTuning; reduced?: boolean }) {
  const [t, setT] = useState<number | null>(null)
  useEffect(() => {
    if (t === null || t >= 45) return
    const id = setTimeout(() => setT(t + 1), 250)
    return () => clearTimeout(id)
  }, [t])
  const secs = t ?? 0
  const stall = Math.min(1, Math.max(0, (secs - 10) / 10))
  const label = secs < 10 ? '正在回复…' : secs < 30 ? `${secs}s 没有新输出了…` : '可能卡住了'
  return (
    <Box
      fresh
      tag={
        <>
          新 · 卡住了 <span className="font-normal opacity-80">（演示加速 4 倍）</span>
        </>
      }
    >
      <Activity
        className={cn('rc-stall', secs >= 10 && 'stuck')}
        style={{ '--stall': stall } as CSSProperties}
        mark={<Spark state="write" tuning={tuning} reduced={reduced} className="rc-stall-spark text-base" />}
        secs={`${secs}s`}
        label={
          <>
            <span className="rc-shine clay font-medium">{label}</span>
            {secs >= 30 && (
              <button type="button" className="ml-1 inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-xs text-(--rc-error)">
                <SquareIcon className="size-3" /> 中断
              </button>
            )}
          </>
        }
      />
      <div className="mt-2 flex flex-wrap gap-2">
        <button type="button" onClick={() => setT(0)} className="rounded-md border bg-background px-2.5 py-1 text-sm">
          模拟一直没有新输出
        </button>
        <button type="button" onClick={() => setT(null)} className="rounded-md border bg-background px-2.5 py-1 text-sm">
          恢复
        </button>
      </div>
      <p className="mt-2 text-xs text-muted-foreground">Claude Code 终端就是这样：10 秒没收到新内容，星和文字在接下来 10 秒里渐渐变成红色。</p>
    </Box>
  )
}

// ---- 界面对比 ----

type Agent = 'claude' | 'codex' | 'grok'
const agentColor: Record<Agent, string> = { claude: 'var(--rc-spark)', codex: 'var(--rc-agent-codex)', grok: 'var(--rc-agent-grok)' }
const statusColor: Partial<Record<AgentStatus, string>> = { running: 'var(--rc-running)', waiting: 'var(--rc-waiting)', done: 'var(--rc-done)', error: 'var(--rc-error)' }

// 工具按类型上色：只给图标和卡片左边线，正文保持中性
function toolColor(name: string) {
  if (/^(Bash|BashOutput|KillShell)$/.test(name)) return 'var(--rc-tool-bash)'
  if (/^(Edit|MultiEdit|Write|NotebookEdit)$/.test(name)) return 'var(--rc-tool-edit)'
  if (/^(Read|Grep|Glob)$/.test(name)) return 'var(--rc-tool-read)'
  if (/^Web(Fetch|Search)$/.test(name)) return 'var(--rc-tool-web)'
  if (/^(Task|Agent)$/.test(name)) return 'var(--rc-tool-agent)'
  if (name === 'Skill' || name.startsWith('mcp__')) return 'var(--rc-tool-mcp)'
  return 'var(--muted-foreground)'
}

const SESSIONS: { title: string; status: AgentStatus; project: string; agent: Agent; active?: boolean }[] = [
  { title: '重构 diff 视图', status: 'running', project: 'tool/remote-claude', agent: 'claude', active: true },
  { title: '修复登录超时', status: 'running', project: 'demo-apis', agent: 'codex' },
  { title: '加 ntfy 推送', status: 'waiting', project: 'dev-tools', agent: 'claude' },
  { title: '跑一遍全量测试', status: 'background', project: 'demo-apis', agent: 'claude' },
  { title: '升级依赖', status: 'done', project: 'tool/remote-claude', agent: 'claude' },
  { title: '清理旧分支', status: 'error', project: 'rk3568_linux_sdk', agent: 'grok' },
]

const TOOLS: { name: string; label: string; extra?: string; running?: boolean; card?: string }[] = [
  { name: 'Read', label: '读了 4 个文件' },
  { name: 'Grep', label: '搜索了 2 次' },
  { name: 'Edit', label: '改了 3 个文件', card: 'server/ui/src/components/diff-view.tsx  +42 −17' },
  { name: 'Task', label: '派了 1 个子代理' },
  { name: 'Bash', label: '正在运行 1 条命令', extra: 'npm run build', running: true },
]

function Mock({ fresh, small, shine, tuning, reduced }: { fresh: boolean; small: Small; shine: Shine; tuning: SparkTuning; reduced?: boolean }) {
  const newStatus = (s: AgentStatus, agent: Agent) => {
    const color = { color: agentColor[agent] }
    if (s === 'running' || s === 'background') {
      const slow = s === 'background'
      const cls = cn('text-sm', slow && 'text-muted-foreground')
      return small === 'dot' ? (
        <span className={cn('rc-bdot', slow && 'slow', cls)} style={slow ? undefined : color} />
      ) : (
        <Spark state="think" slow={slow} tuning={tuning} reduced={reduced} className={cls} style={slow ? undefined : color} />
      )
    }
    if (s === 'waiting') return <span className="rc-ring size-2 animate-pulse rounded-full bg-(--rc-waiting) ring-3 ring-(--rc-waiting)/25 motion-reduce:animate-none" />
    if (s === 'done') return <CheckIcon className="size-3.5 text-(--rc-done)" />
    if (s === 'error') return <XIcon className="size-3.5 text-(--rc-error)" />
    return <span className="size-2 rounded-full border border-muted-foreground/50" />
  }
  return (
    <div className="overflow-hidden rounded-xl border bg-background">
      <div className="px-3 pt-2.5">
        <Tag fresh={fresh}>{fresh ? '新方案' : '现在'}</Tag>
      </div>
      <div className="mt-2 border-y bg-sidebar p-2">
        <div className="px-2 pb-1 text-xs font-medium text-muted-foreground">网页对话</div>
        {SESSIONS.map((s) => (
          <div key={s.title} className={cn('flex items-start gap-2 rounded-md px-2 py-1.5 text-sm', s.active && 'bg-sidebar-accent')}>
            <span className="inline-flex h-5 w-3.5 shrink-0 items-center justify-center">{fresh ? newStatus(s.status, s.agent) : <StatusDot status={s.status} />}</span>
            <div className="min-w-0">
              <div className="flex items-center gap-1.5">
                <span className={cn('truncate', s.status === 'done' && 'font-semibold')}>{s.title}</span>
                {fresh ? s.agent !== 'claude' && <AgentChip agent={s.agent} /> : <AgentBadge agent={s.agent} />}
              </div>
              <div className="truncate text-xs text-muted-foreground">
                <span className={cn(fresh && statusColor[s.status] && 'font-medium')} style={fresh ? { color: statusColor[s.status] } : undefined}>
                  {statusLabel[s.status]}
                </span>{' '}
                · {s.project}
              </div>
            </div>
          </div>
        ))}
      </div>
      <div className="grid gap-1 px-3.5 pt-3 pb-1">
        <div className="mb-1 max-w-[85%] justify-self-end rounded-2xl bg-muted px-3 py-1.5 text-sm">把 diff 视图拆成组件，顺便跑一下构建</div>
        {TOOLS.map((t) => (
          <div key={t.name}>
            <div className="flex min-w-0 items-center gap-1.5 py-0.5 text-sm text-muted-foreground">
              {fresh ? (
                <span className="inline-flex" style={{ color: toolColor(t.name) }}>
                  {toolIcon(t.name)}
                </span>
              ) : t.running ? (
                <ClaudeSpinner />
              ) : (
                toolIcon(t.name)
              )}
              {fresh && t.running ? (
                <span className="rc-shine truncate" style={{ '--p': toolColor(t.name) } as CSSProperties}>
                  {t.label}
                </span>
              ) : (
                <span className="truncate">{t.label}</span>
              )}
              {t.extra && <span className="min-w-0 truncate font-mono text-xs opacity-70">· {t.extra}</span>}
              <ChevronRightIcon className="size-3.5 shrink-0" />
            </div>
            {t.card && (
              <div className="my-1 ml-1.5 border-l-2 pl-3 text-xs" style={fresh ? { borderColor: toolColor(t.name) } : undefined}>
                <div className="flex items-center gap-1.5 text-sm font-medium">
                  <span className="inline-flex" style={{ color: fresh ? toolColor(t.name) : 'var(--muted-foreground)' }}>
                    {toolIcon(t.name)}
                  </span>
                  {t.name}
                </div>
                <div className="mt-0.5 font-mono text-muted-foreground">{t.card}</div>
              </div>
            )}
          </div>
        ))}
        <Activity
          mark={fresh ? <Spark state="tool" tuning={tuning} reduced={reduced} className="text-base" style={spark} /> : <ClaudeSpinner className="text-base" />}
          secs="12s"
          label={<span className={cn('font-medium', fresh ? cn('rc-shine', shine === 'b' && 'clay') : 'shimmer')}>正在运行 Bash…</span>}
        />
      </div>
      <div className="m-2.5 rounded-xl border bg-card px-3 py-2">
        <div className="pb-2 text-sm text-muted-foreground">回复 Claude…</div>
        <div className="flex flex-wrap gap-1.5 text-xs">
          <span className="rounded-md border px-2 py-0.5 text-muted-foreground">Opus 5.5 (1M)</span>
          <span className="rounded-md border px-2 py-0.5 text-muted-foreground">medium</span>
          {fresh ? (
            <span className="rc-chip" style={{ '--c': 'var(--rc-mode-edits)' } as CSSProperties}>
              <ShieldIcon className="size-3" />
              acceptEdits
            </span>
          ) : (
            <span className="inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-muted-foreground">
              <ShieldIcon className="size-3" />
              acceptEdits
            </span>
          )}
        </div>
      </div>
    </div>
  )
}

function AgentChip({ agent }: { agent: Agent }) {
  return (
    <span className="rc-chip shrink-0 px-1! py-0! text-3xs leading-4 font-medium" style={{ '--c': agentColor[agent] } as CSSProperties}>
      {agent === 'codex' ? 'Codex' : 'Grok'}
    </span>
  )
}

function Palette({ tuning, reduced }: { tuning: SparkTuning; reduced?: boolean }) {
  const chip = (c: string, label: ReactNode, icon?: ReactNode) => (
    <span className="rc-chip text-sm" style={{ '--c': c } as CSSProperties}>
      {icon}
      {label}
    </span>
  )
  const shield = <ShieldIcon className="size-3.5" />
  const danger = <TriangleAlertIcon className="size-3.5" />
  const tool = (name: string) => <span className="inline-flex [&_svg]:size-3.5">{toolIcon(name)}</span>
  return (
    <div className="space-y-4 rounded-xl border bg-card p-4">
      <Row title="状态">
        {chip('var(--rc-running)', '运行中', <Spark state="think" tuning={tuning} reduced={reduced} className="text-[13px]" style={spark} />)}
        {chip('var(--rc-waiting)', '等你回答 / 等你批准')}
        {chip('var(--rc-done)', '已完成', <CheckIcon className="size-3.5" />)}
        {chip('var(--rc-error)', '出错', <XIcon className="size-3.5" />)}
        {chip('var(--muted-foreground)', '后台运行中', <Spark state="write" slow tuning={tuning} reduced={reduced} className="text-[13px]" />)}
      </Row>
      <Row title="权限模式（Claude 的沿用 Claude Code 终端的配色：plan 青绿、acceptEdits 紫）">
        {chip('var(--muted-foreground)', 'default · 每次都问', shield)}
        {chip('var(--rc-mode-edits)', 'acceptEdits', shield)}
        {chip('var(--rc-mode-plan)', 'plan', shield)}
        {chip('var(--rc-mode-auto)', 'auto', shield)}
        {chip('var(--rc-error)', 'bypassPermissions', danger)}
      </Row>
      <Row title="Codex 的三档">
        {chip('var(--rc-mode-plan)', 'read-only', shield)}
        {chip('var(--rc-mode-auto)', 'auto', shield)}
        {chip('var(--rc-error)', 'full-access', danger)}
      </Row>
      <Row title="Agent（运行中的星也跟着 agent 变色）">
        {(['claude', 'codex', 'grok'] as const).map((a) => (
          <Fragment key={a}>
            {chip(
              a === 'claude' ? 'var(--rc-running)' : agentColor[a],
              a === 'claude' ? 'Claude' : a === 'codex' ? 'Codex' : 'Grok',
              <Spark state="write" tuning={tuning} reduced={reduced} className="text-[13px]" style={{ color: agentColor[a] }} />,
            )}
          </Fragment>
        ))}
      </Row>
      <Row title="工具（只给图标和卡片左边线上色，正文保持中性）">
        {chip(toolColor('Bash'), 'Bash', tool('Bash'))}
        {chip(toolColor('Edit'), 'Edit / Write', tool('Edit'))}
        {chip(toolColor('Read'), 'Read / Grep / Glob', tool('Read'))}
        {chip(toolColor('WebFetch'), 'WebFetch / WebSearch', tool('WebFetch'))}
        {chip(toolColor('Task'), 'Task / Agent', tool('Task'))}
        {chip(toolColor('Skill'), 'MCP / Skill', tool('Skill'))}
      </Row>
    </div>
  )
}

function Row({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div>
      <h3 className="mb-1.5 text-sm font-medium">{title}</h3>
      <div className="flex flex-wrap gap-1.5">{children}</div>
    </div>
  )
}
