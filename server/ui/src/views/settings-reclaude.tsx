import { useCallback, useEffect, useEffectEvent, useId, useState, useSyncExternalStore, type ReactNode } from 'react'
import { ChevronRightIcon, ExternalLinkIcon, GaugeIcon, Loader2Icon, RefreshCwIcon, RotateCcwIcon, TriangleAlertIcon } from 'lucide-react'
import { toast } from 'sonner'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { Input } from '@/components/ui/input'
import { Skeleton } from '@/components/ui/skeleton'
import { Switch } from '@/components/ui/switch'
import { MachineIcon } from '@/components/machines'
import { SettingsSection as Section } from '@/components/settings-section'
import { useData } from '@/hooks/use-data'
import { api, type GatewayResult, type KV, type Machine, type ReclaudeBind, type ReclaudeInfo, type ReclaudeOrg } from '@/lib/api'
import { HOST, hostPath } from '@/lib/host'
import { href, hrefOn } from '@/lib/route'
import { refreshLimits } from '@/lib/status'
import { cn } from '@/lib/utils'

// 设置页的 reclaude 一页：开关（起 claude 的地方换成 reclaude）、状态、组织（reclaude org）、网关（reclaude config gateway）。
// 每台机器上的 reclaude 各是各的（登录、组织、网关、daemon），后端每次现问那台上的 reclaude（见 ../../reclaude.go）。
// 连着节点时最上面一排列出每台的概况，点哪台就换到哪台，下面几块管的是现在看的这台（lib/host.ts）。几块分开取：
// 网关那条要先同步配置，慢的时候四五十秒，不能让整页等它

const get = (list: KV[] | undefined, key: string) => list?.find((x) => x.key === key)?.value

type Load<T> = { data: T | null; error: string; loading: boolean; reload: () => void; set: (data: T) => void }

// 取回来的东西按「哪台机器 + 哪个接口」记在模块里，不跟着页面拆：机器那一排和下面几块用的是同一份
// （切了组织、刷新了，两边一起变）；换了机器、离开设置页再回来，也先画上次的，同时再问一遍
type Entry = { data: unknown; error: string; loading: boolean }
const EMPTY: Entry = { data: null, error: '', loading: false }
const entries = new Map<string, Entry>()
const seqs = new Map<string, number>()
const subs = new Set<() => void>()
const subscribe = (cb: () => void) => {
  subs.add(cb)
  return () => {
    subs.delete(cb)
  }
}

function put(key: string, patch: Partial<Entry>) {
  entries.set(key, { ...(entries.get(key) ?? EMPTY), ...patch })
  subs.forEach((f) => f())
}

// 连着问时只认最后一次的结果
function fetchEntry(key: string, host: string, path: string) {
  const n = (seqs.get(key) ?? 0) + 1
  seqs.set(key, n)
  const latest = () => seqs.get(key) === n
  put(key, { loading: true, error: '' })
  api(hostPath(path, host), { hub: true })
    .then((data) => latest() && put(key, { data, loading: false }))
    .catch((e: Error) => latest() && put(key, { error: e.message, loading: false }))
}

// path 为 null 时不取。host：问哪台，默认现在看的这台
function useLoad<T>(path: string | null, host = HOST): Load<T> {
  const key = path ? `${host}\n${path}` : ''
  const entry = useSyncExternalStore(subscribe, () => (key && entries.get(key)) || EMPTY)
  const reload = useCallback(() => {
    if (path) fetchEntry(key, host, path)
  }, [key, host, path])
  // 挂上时问一遍；机器那一排正在问同一个的话就等它那次
  useEffect(() => {
    if (!entries.get(key)?.loading) reload()
  }, [key, reload])
  const set = useCallback((data: T) => {
    if (key) put(key, { data })
  }, [key])
  return { data: entry.data as T | null, error: entry.error, loading: entry.loading, reload, set }
}

export function ReclaudeSettings() {
  return (
    <>
      <MachinePicker />
      <HereSettings />
    </>
  )
}

// 有两台以上机器时最上面一排：每台的 reclaude 一眼看清，点哪台就管哪台。
// 点了是换到那台机器（地址里的 @macs，和侧栏顶上选机器一样），所以下面几块、页头那句都跟着是它的
function MachinePicker() {
  const { machines } = useData()
  if (machines.length < 2) return null
  return (
    <Section title="机器" desc="每台机器上的 reclaude 各管各的：登录、组织、网关、daemon 都分开">
      <div className="grid gap-2.5 sm:grid-cols-2">
        {machines.map((m) => (
          <MachineCard key={m.host} m={m} />
        ))}
      </div>
    </Section>
  )
}

// daemon、登录、网关合成一句；daemon 没在跑不算坏：下次起 reclaude 时它自己会启动
function daemonState(st: KV[] | undefined): { ok: boolean | undefined; text: string } {
  const running = get(st, 'daemon_running')
  const login = loginLabel[get(st, 'login') ?? '']
  if (login && login.ok === false) return login
  if (running === 'false') return { ok: undefined, text: 'daemon 没在跑' }
  if (running !== 'true') return { ok: undefined, text: '状态未知' }
  if (get(st, 'daemon_reachable') === 'false') return { ok: false, text: 'daemon 连不上' }
  if (get(st, 'gateway_healthy') === 'false') return { ok: false, text: '网关不通' }
  return { ok: true, text: '运行中' }
}

// reclaude status --json 里 claude 登录的几种 state（../../reclaude.go 的 recStatus）
const loginLabel: Record<string, { ok: boolean | undefined; text: string }> = {
  valid: { ok: true, text: '已登录' },
  missing: { ok: false, text: '没登录' },
  invalid: { ok: false, text: '登录失效' },
  expired: { ok: false, text: '登录过期' },
  unverified: { ok: undefined, text: '没验证' },
}

// 「7d 27%」→「7 天 27%」；「7d -」是没读到过，不显示
function usageText(usage?: string) {
  const m = usage?.match(/^(\d+)d (.+)$/)
  if (!m || m[2] === '-') return ''
  return `${m[1]} 天用量 ${m[2] === 'now reset' ? '已重置' : m[2]}`
}

function usageTone(usage?: string) {
  const m = usage?.match(/(\d+(?:\.\d+)?)%/)
  if (!m) return ''
  const pct = Number(m[1])
  if (pct >= 80) return 'text-destructive'
  if (pct >= 50) return 'text-amber-600 dark:text-amber-400'
  return ''
}

function MachineCard({ m }: { m: Machine }) {
  const info = useLoad<ReclaudeInfo>(m.online ? '/api/reclaude' : null, m.host)
  const installed = m.online && !!info.data?.installed
  const status = useLoad<{ status: KV[]; raw?: KV[] }>(installed ? '/api/reclaude/status' : null, m.host)
  const orgs = useLoad<{ orgs: ReclaudeOrg[] }>(installed ? '/api/reclaude/orgs' : null, m.host)
  const here = m.host === HOST
  const daemon = daemonState(status.data?.status)
  const org = orgs.data?.orgs.find((o) => o.current)

  let detail: ReactNode
  if (!m.online) detail = <p className="text-muted-foreground">没连上，连上了才问得到</p>
  else if (info.error && !info.data) detail = <p className="truncate text-destructive">读不到：{info.error}</p>
  else if (!info.data) detail = <Skeleton className="h-4 w-3/4" />
  else if (!installed) detail = <p className="text-muted-foreground">没装 reclaude{info.data.enabled && ' · 开关却开着，新终端起不来'}</p>
  else
    detail = (
      <>
        <div className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1">
          {status.data ? (
            <>
              <Dot ok={daemon.ok} />
              <span className={cn(daemon.ok === false && 'text-destructive')}>{daemon.text}</span>
            </>
          ) : status.error ? (
            <span className="text-destructive">状态读不到</span>
          ) : (
            <Skeleton className="h-4 w-14" />
          )}
          {info.data.version && (
            <span className="text-muted-foreground">
              · <span className="font-mono">{info.data.version}</span>
            </span>
          )}
          <span className="text-muted-foreground">· 新终端用 {info.data.enabled ? 'reclaude' : 'claude'}</span>
        </div>
        <div className="flex min-w-0 items-baseline gap-2">
          <span className="shrink-0 text-muted-foreground">组织</span>
          {org ? (
            <span className="min-w-0 truncate">
              {org.name}
              {org.type && <span className="text-muted-foreground"> · {org.type}</span>}
              {usageText(org.usage) && (
                <span className={cn('text-muted-foreground', usageTone(org.usage))}> · {usageText(org.usage)}</span>
              )}
            </span>
          ) : orgs.error ? (
            <span className="min-w-0 truncate text-destructive">列不出来，多半还没登录</span>
          ) : orgs.data ? (
            <span className="text-muted-foreground">—</span>
          ) : (
            <Skeleton className="h-4 w-32" />
          )}
        </div>
      </>
    )

  const body = (
    <>
      <div className="flex h-6 items-center gap-2.5">
        <MachineIcon m={m} />
        <span className={cn('min-w-0 flex-1 truncate text-sm font-medium', !m.online && 'text-muted-foreground')}>{m.name}</span>
        {here && <Badge className="shrink-0">正在看</Badge>}
      </div>
      <div className="mt-2.5 space-y-1.5 text-xs">{detail}</div>
    </>
  )
  const box = 'block min-w-0 rounded-xl border px-4 py-3.5'
  if (here) return <div aria-current="true" className={cn(box, 'border-primary bg-primary/5')}>{body}</div>
  if (!m.online) return <div className={cn(box, 'bg-muted/30')}>{body}</div>
  return (
    <a
      href={hrefOn(m.host).settings('reclaude')}
      title={`管理 ${m.name} 上的 reclaude`}
      className={cn(box, 'outline-none transition-colors hover:bg-muted/50 focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50')}
    >
      {body}
    </a>
  )
}

function HereSettings() {
  const { name } = useData()
  const here = name || HOST || '这台机器'
  const base = useLoad<ReclaudeInfo>('/api/reclaude')
  const info = base.data
  const installed = !!info?.installed // 装了才去问下面几块
  const status = useLoad<{ status: KV[]; raw?: KV[] }>(installed ? '/api/reclaude/status' : null)
  const gateway = useLoad<{ gateway: KV[] }>(installed ? '/api/reclaude/gateway' : null)
  const orgs = useLoad<{ orgs: ReclaudeOrg[] }>(installed ? '/api/reclaude/orgs' : null)

  if (!info) {
    return base.error ? (
      <Problem>
        读不到 reclaude 的状态：{base.error}
        <Button size="xs" variant="outline" className="ml-2" onClick={base.reload}>
          重试
        </Button>
      </Problem>
    ) : (
      <Skeleton className="h-24 w-full" />
    )
  }

  const busy = status.loading || gateway.loading || orgs.loading
  const refresh = (
    <Button
      size="sm"
      variant="ghost"
      className="text-muted-foreground"
      disabled={busy}
      onClick={() => {
        status.reload()
        gateway.reload()
        orgs.reload()
      }}
    >
      <RefreshCwIcon className={cn(busy && 'animate-spin')} /> 刷新
    </Button>
  )

  return (
    <>
      <EnableSwitch info={info} here={here} onChange={(enabled) => base.set({ ...info, enabled })} />
      {info.installed && (
        <>
          <Section title="状态" desc={<code>reclaude status</code>} action={refresh}>
            <Loaded load={status} skeleton="h-32">
              {(d) => <StatusCard status={d.status} raw={d.raw} />}
            </Loaded>
          </Section>
          <Section title="组织" desc={<code>reclaude org</code>}>
            <Loaded load={orgs} skeleton="h-24" onError={(e) => <OrgsError error={e} />}>
              {(d) => (
                <Orgs
                  orgs={d.orgs}
                  here={here}
                  onChanged={() => {
                    orgs.reload()
                    status.reload()
                  }}
                />
              )}
            </Loaded>
          </Section>
          <Section title="网关" desc={<code>reclaude config gateway</code>}>
            <Gateway
              load={gateway}
              live={get(status.data?.status, 'gateway_url')}
              onChanged={() => {
                gateway.reload()
                status.reload()
              }}
            />
          </Section>
        </>
      )}
    </>
  )
}

// 一块数据的三种样子：头一回取时是骨架，出错是红框，有了就画（之后刷新时先留着旧的）
function Loaded<T>({
  load,
  skeleton,
  onError,
  hint,
  children,
}: {
  load: Load<T>
  skeleton: string
  onError?: (error: string) => ReactNode
  hint?: ReactNode
  children: (data: T) => ReactNode
}) {
  if (load.error) return onError ? onError(load.error) : <Problem>{load.error}</Problem>
  if (!load.data)
    return (
      <div className="space-y-2">
        <Skeleton className={cn('w-full', skeleton)} />
        {hint}
      </div>
    )
  return children(load.data)
}

function Problem({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <div className={cn('flex items-start gap-2 rounded-xl border border-destructive/30 bg-destructive/5 px-4 py-3.5 text-xs text-destructive', className)}>
      <TriangleAlertIcon className="mt-px size-3.5 shrink-0" />
      <div className="min-w-0 break-words whitespace-pre-wrap">{children}</div>
    </div>
  )
}

function EnableSwitch({ info, here, onChange }: { info: ReclaudeInfo; here: string; onChange: (enabled: boolean) => void }) {
  const [saving, setSaving] = useState(false)
  const id = useId()

  async function toggle(enabled: boolean) {
    setSaving(true)
    try {
      await api('/api/reclaude/enabled', { method: 'POST', body: { enabled } })
      onChange(enabled)
      toast.success(enabled ? `${here} 上之后新开的终端都用 reclaude` : `${here} 换回 claude 了，之后新开的终端用 claude`)
    } catch (e) {
      toast.error((e as Error).message)
    } finally {
      setSaving(false)
    }
  }

  return (
    <div className="space-y-3">
      <div className="flex items-start gap-4 rounded-xl border px-4 py-4">
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex flex-wrap items-center gap-2">
            <label htmlFor={id} className="cursor-pointer text-sm font-medium">
              用 reclaude 代替 claude
            </label>
            {info.version && (
              <Badge variant="secondary" className="font-mono">
                {info.version}
              </Badge>
            )}
          </div>
          <p id={`${id}-desc`} className="text-xs text-muted-foreground">
            {here} 上的网页终端、Remote Control 里起 claude 的地方都换成 <code>reclaude</code>，参数不变。
            只影响之后新开的，已经在跑的终端不变。
          </p>
          {info.path && <p className="truncate font-mono text-2xs text-muted-foreground">{info.path}</p>}
        </div>
        <Switch
          id={id}
          aria-describedby={`${id}-desc`}
          className="mt-0.5"
          checked={info.enabled}
          disabled={saving || (!info.installed && !info.enabled)}
          onCheckedChange={toggle}
        />
      </div>
      {!info.installed && (
        <Problem>
          {here} 上没找到 reclaude（按 RCWEB_RECLAUDE_BIN、PATH、~/.local/bin 的顺序找）。在它上面装好后执行一次 <code>reclaude setup</code>，再回来刷新。
          {info.enabled && '\n开关还开着：现在新开的终端起不来 claude，关掉就换回 claude。'}
        </Problem>
      )}
    </div>
  )
}

function Dot({ ok }: { ok: boolean | undefined }) {
  return <span className={cn('inline-block size-2 shrink-0 rounded-full', ok ? 'bg-emerald-500' : ok === false ? 'bg-destructive' : 'bg-muted-foreground/40')} />
}

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex items-baseline gap-3 px-4 py-3">
      <div className="w-16 shrink-0 text-xs text-muted-foreground">{label}</div>
      <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-2 gap-y-1 text-sm">{children}</div>
    </div>
  )
}

// raw：新版 reclaude 的整份 JSON 摊平；老版本没有，全部输出就是 status 本身
function StatusCard({ status: st, raw = st }: { status: KV[]; raw?: KV[] }) {
  const running = get(st, 'daemon_running')
  const reachable = get(st, 'daemon_reachable')
  const healthy = get(st, 'gateway_healthy')
  const loginState = get(st, 'login')
  const login = loginLabel[loginState ?? '']
  const org = get(st, 'org')
  return (
    <div className="rounded-xl border">
      <div className="divide-y">
        <Row label="daemon">
          <Dot ok={running === undefined ? undefined : running === 'true' && reachable !== 'false'} />
          <span>{running === 'true' ? (reachable === 'false' ? '在跑，但连不上' : '运行中') : running === 'false' ? '没在跑（下次起 reclaude 时自动启动）' : '未知'}</span>
          {get(st, 'daemon_version') && <span className="font-mono text-xs text-muted-foreground">{get(st, 'daemon_version')}</span>}
          {get(st, 'daemon_started_at') && <span className="text-xs text-muted-foreground">启动于 {get(st, 'daemon_started_at')}</span>}
        </Row>
        {(loginState || org) && (
          <Row label="登录">
            {loginState && (
              <>
                <Dot ok={login?.ok} />
                <span className={cn(login?.ok === false && 'text-destructive')}>{login?.text ?? loginState}</span>
              </>
            )}
            {org && <span className="min-w-0 truncate text-xs text-muted-foreground">{org}</span>}
          </Row>
        )}
        <Row label="网关">
          <Dot ok={healthy === undefined ? undefined : healthy === 'true'} />
          <span className="min-w-0 truncate font-mono text-xs">{get(st, 'gateway_url') ?? '—'}</span>
          {healthy !== undefined && <span className="text-xs text-muted-foreground">{healthy === 'true' ? '正常' : '不通'}</span>}
        </Row>
        <Row label="claude">
          <span className="min-w-0 truncate font-mono text-xs">{get(st, 'claude_path') ?? '—'}</span>
          {get(st, 'claude_version') && <span className="font-mono text-xs text-muted-foreground">{get(st, 'claude_version')}</span>}
        </Row>
      </div>
      {raw.length > 0 && (
        <Collapsible className="group/raw border-t">
          <CollapsibleTrigger className="flex w-full items-center gap-1 px-4 py-3 text-xs text-muted-foreground hover:text-foreground">
            <ChevronRightIcon className="size-3.5 transition-transform group-data-[state=open]/raw:rotate-90" /> 全部输出
          </CollapsibleTrigger>
          <CollapsibleContent>
            <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 px-4 pb-4 font-mono text-2xs">
              {raw.map((x) => (
                <div key={x.key} className="contents">
                  <dt className="text-muted-foreground">{x.key}</dt>
                  <dd className="min-w-0 break-all">{x.value}</dd>
                </div>
              ))}
            </dl>
          </CollapsibleContent>
        </Collapsible>
      )}
    </div>
  )
}

// 还没登录 reclaude 时，引导去这台机器的网页终端里 `reclaude login`（设备码登录，要开浏览器授权）
function OrgsError({ error }: { error: string }) {
  return (
    <Problem>
      {error}
      {'\n'}
      还没登录的话，到
      <a href={href.term('sh-reclaude', { mode: 'shell' })} className="mx-1 underline underline-offset-2">
        网页终端
      </a>
      里执行 <code>reclaude login</code>。
    </Problem>
  )
}

// reclaude v1.5 起一台机器能绑好几个组织，只能切到绑定了的。没绑定的给「绑定」：后台跑 `reclaude org bind`，
// 它给出授权链接后一直等，页面把链接摆出来，隔几秒问一次，授权完自己刷新（见 ../../reclaude.go 的 handleReclaudeOrgBind）
function Orgs({ orgs, here, onChanged }: { orgs: ReclaudeOrg[]; here: string; onChanged: () => void }) {
  const [switching, setSwitching] = useState('')
  const [binding, setBinding] = useState('') // 正在要授权链接的组织
  const [bind, setBind] = useState<ReclaudeBind | null>(null) // 正在等授权的那一个

  // 点「切换」就是要换，换错了再点回去就行，不另外问；后果写在提示条上
  async function use(o: ReclaudeOrg) {
    setSwitching(o.id)
    try {
      const r = await api<{ output: string }>('/api/reclaude/org', { method: 'POST', body: { id: o.id } })
      toast.success(r.output || `已切换到「${o.name}」`, { description: `${here} 上之后新起的 reclaude 用这个组织的账号和额度` })
      refreshLimits()
      onChanged()
    } catch (e) {
      toast.error((e as Error).message)
    } finally {
      setSwitching('')
    }
  }

  async function startBind(o: ReclaudeOrg) {
    setBinding(o.id)
    try {
      setBind(await api<ReclaudeBind>('/api/reclaude/org/bind', { method: 'POST', body: { id: o.id } }))
    } catch (e) {
      toast.error((e as Error).message)
    } finally {
      setBinding('')
    }
  }

  // 刷新了页面、或者换了个浏览器打开：还在等授权的接着显示
  useEffect(() => {
    api<{ bind: ReclaudeBind | null }>('/api/reclaude/org/bind')
      .then((r) => r.bind?.state === 'waiting' && setBind(r.bind))
      .catch(() => {})
  }, [])

  // 绑完了（或者失败、被别的顶掉了）：收起链接，说一声
  const settle = useEffectEvent((b: ReclaudeBind | null) => {
    setBind(null)
    if (!b) return
    const name = orgs.find((o) => o.id === b.id)?.name ?? b.id
    if (b.state === 'done') {
      toast.success(`「${name}」绑定好了`, { description: b.output || '点「切换」就能用它' })
      onChanged()
    } else toast.error(b.output || `「${name}」没绑上`)
  })

  const waiting = bind?.state === 'waiting' ? bind.id : ''
  useEffect(() => {
    if (!waiting) return
    const t = setInterval(() => {
      api<{ bind: ReclaudeBind | null }>('/api/reclaude/org/bind')
        .then(({ bind: b }) => {
          if (b?.id === waiting && b.state === 'waiting') return
          settle(b?.id === waiting ? b : null)
        })
        .catch(() => {})
    }, 2500)
    return () => clearInterval(t)
  }, [waiting])

  if (orgs.length === 0) return <p className="text-xs text-muted-foreground">reclaude 没列出任何组织。</p>
  return (
    <div className="divide-y rounded-xl border">
      {orgs.map((o) => (
        <div key={o.id} className={cn('px-4 py-3.5', o.current && 'bg-primary/5')}>
          <div className="flex items-center gap-3">
            <div className="min-w-0 flex-1">
              <div className="flex min-w-0 items-center gap-2">
                <span className="truncate text-sm">{o.name}</span>
                {o.type && (
                  <Badge variant="outline" className="shrink-0">
                    {o.type}
                  </Badge>
                )}
                {o.bound === false && (
                  <Badge variant="secondary" className="shrink-0 text-muted-foreground">
                    未绑定
                  </Badge>
                )}
              </div>
              <div className="truncate text-xs text-muted-foreground">
                <span className="font-mono">{o.id}</span>
                {o.email && ` · ${o.email === 'no account assigned' ? '还没分配账号' : o.email}`}
                {usageText(o.usage) && <span className={usageTone(o.usage)}> · {usageText(o.usage)}</span>}
              </div>
            </div>
            {o.current ? (
              <Badge className="shrink-0">当前</Badge>
            ) : o.bound === false ? (
              <Button
                size="sm"
                variant="outline"
                className="shrink-0"
                disabled={!!binding || waiting === o.id}
                title="在这台机器上加一个这个组织的绑定，要在浏览器里授权"
                onClick={() => startBind(o)}
              >
                {binding === o.id && <Loader2Icon className="animate-spin" />} 绑定
              </Button>
            ) : (
              <Button size="sm" variant="outline" className="shrink-0" disabled={!!switching} onClick={() => use(o)}>
                {switching === o.id && <Loader2Icon className="animate-spin" />} 切换
              </Button>
            )}
          </div>
          {waiting === o.id && bind?.url && <BindPrompt url={bind.url} />}
        </div>
      ))}
    </div>
  )
}

function BindPrompt({ url }: { url: string }) {
  return (
    <div className="mt-3 space-y-2.5 rounded-lg bg-muted/60 px-3.5 py-3">
      <p className="flex items-center gap-2 text-xs">
        <Loader2Icon className="size-3.5 shrink-0 animate-spin text-muted-foreground" />
        在浏览器里打开授权页，用 reclaude 账号确认；授权完这里会自己刷新
      </p>
      <div className="flex min-w-0 items-center gap-2.5">
        <Button size="sm" variant="outline" className="shrink-0" asChild>
          <a href={url} target="_blank" rel="noopener noreferrer">
            <ExternalLinkIcon /> 打开授权页
          </a>
        </Button>
        <span className="min-w-0 truncate font-mono text-2xs text-muted-foreground" title={url}>
          {url}
        </span>
      </div>
    </div>
  )
}

const modeLabel: Record<string, string> = { manual: '手动指定', auto: '自动' }

function Gateway({ load, live, onChanged }: { load: Load<{ gateway: KV[] }>; live?: string; onChanged: () => void }) {
  const [results, setResults] = useState<GatewayResult[] | null>(null)
  const [busy, setBusy] = useState('') // test / test-custom / reset / 正在设成的地址
  const [custom, setCustom] = useState('')

  const gw = load.data?.gateway
  const current = get(gw, 'url')
  const source = get(gw, 'source')
  // v1.8 起是「auto (daemon will auto-pick; url is fallback)」这样带说明的，取头一个词
  const mode = get(gw, 'mode')?.split(/[\s(]/)[0]

  async function test(url?: string) {
    setBusy(url ? 'test-custom' : 'test')
    try {
      const r = await api<{ results: GatewayResult[] }>('/api/reclaude/gateway/test', { method: 'POST', body: { url: url ?? '' } })
      if (url) {
        const g = r.results[0]
        if (g?.ok) toast.success(`${g.url} 通，${g.detail}`)
        else toast.error(g ? `${g.url} 不通：${g.detail || g.status}` : '没测出结果')
      } else setResults(r.results)
    } catch (e) {
      toast.error((e as Error).message)
    } finally {
      setBusy('')
    }
  }

  async function use(url: string, force = false) {
    setBusy(url)
    try {
      const r = await api<{ output: string }>('/api/reclaude/gateway', { method: 'POST', body: { url, force } })
      toast.success(r.output || `网关换成了 ${url}`)
      if (url === custom.trim()) setCustom('')
      onChanged()
    } catch (e) {
      // 测不通时 reclaude 不让设，--force 可以硬设
      toast.error((e as Error).message, force ? undefined : { action: { label: '仍然使用', onClick: () => void use(url, true) } })
    } finally {
      setBusy('')
    }
  }

  async function reset() {
    // 原来是手动指定的：恢复默认后能一键设回去
    const prev = mode === 'manual' ? current : undefined
    setBusy('reset')
    try {
      const r = await api<{ output: string }>('/api/reclaude/gateway/reset', { method: 'POST' })
      toast.success(r.output || '网关已恢复默认', { action: prev ? { label: '撤销', onClick: () => void use(prev) } : undefined })
      onChanged()
    } catch (e) {
      toast.error((e as Error).message)
    } finally {
      setBusy('')
    }
  }

  const customValid = /^https?:\/\/\S+$/.test(custom.trim())
  const slowHint = <p className="text-xs text-muted-foreground">reclaude 先要同步一遍配置，慢的时候要等半分钟以上…</p>

  return (
    <div className="space-y-3">
      <Loaded load={load} skeleton="h-10" hint={slowHint}>
        {() => (
          <div className="rounded-xl border">
            <Row label="当前">
              <span className="min-w-0 truncate font-mono text-xs">{current ?? '—'}</span>
              {mode && <Badge variant="secondary">{modeLabel[mode] ?? mode}</Badge>}
              {source && <span className="text-xs text-muted-foreground">来自 {source}</span>}
            </Row>
            {live && current && live !== current && mode === 'auto' && (
              <p className="border-t px-4 py-3 text-xs text-muted-foreground">
                自动模式：daemon 测速后现在用的是 <code>{live}</code>，上面这条是选不出来时的兜底。
              </p>
            )}
            {live && current && live !== current && mode !== 'auto' && (
              <p className="border-t px-4 py-3 text-xs text-amber-600 dark:text-amber-400">
                正在跑的 daemon 还在用 <code>{live}</code>，reclaude 说它可能要重启后才换过去。
              </p>
            )}
          </div>
        )}
      </Loaded>

      <div className="flex flex-wrap gap-2">
        <Button size="sm" variant="outline" disabled={!!busy} onClick={() => test()}>
          {busy === 'test' ? <Loader2Icon className="animate-spin" /> : <GaugeIcon />} {results ? '重新测速' : '测速'}
        </Button>
        <Button size="sm" variant="ghost" className="text-muted-foreground" disabled={!!busy} onClick={reset}>
          {busy === 'reset' ? <Loader2Icon className="animate-spin" /> : <RotateCcwIcon />} 恢复默认
        </Button>
      </div>

      {busy === 'test' && !results && <p className="text-xs text-muted-foreground">挨个连一遍，要几秒钟…</p>}
      {results && (
        <div className="divide-y rounded-xl border">
          {results.length === 0 && <p className="px-4 py-3.5 text-xs text-muted-foreground">没测出结果。</p>}
          {results.map((g, i) => (
            <div key={g.url} className="flex items-center gap-3 px-4 py-3">
              <Dot ok={g.ok} />
              <div className="min-w-0 flex-1">
                <div className="truncate font-mono text-xs">{g.url}</div>
                <div className={cn('truncate text-xs', g.ok ? 'text-muted-foreground' : 'text-destructive')}>
                  {g.ok ? g.detail : `${g.status} ${g.detail}`.trim()}
                  {g.ok && i === 0 && ' · 最快'}
                </div>
              </div>
              {g.url === current ? (
                <Badge className="shrink-0">当前</Badge>
              ) : (
                <Button size="sm" variant="outline" className="shrink-0" disabled={!!busy} onClick={() => use(g.url)}>
                  {busy === g.url && <Loader2Icon className="animate-spin" />} 使用
                </Button>
              )}
            </div>
          ))}
        </div>
      )}

      <div className="space-y-1.5">
        <div className="text-xs text-muted-foreground">自定义地址</div>
        <form
          className="flex gap-2"
          onSubmit={(e) => {
            e.preventDefault()
            if (customValid) void use(custom.trim())
          }}
        >
          <Input value={custom} onChange={(e) => setCustom(e.target.value)} placeholder="https://…" className="font-mono text-xs" spellCheck={false} autoCapitalize="off" />
          <Button type="button" variant="outline" className="shrink-0" disabled={!customValid || !!busy} onClick={() => test(custom.trim())}>
            {busy === 'test-custom' && <Loader2Icon className="animate-spin" />} 测试
          </Button>
          <Button type="submit" className="shrink-0" disabled={!customValid || !!busy}>
            {busy !== '' && busy === custom.trim() && <Loader2Icon className="animate-spin" />} 使用
          </Button>
        </form>
      </div>
    </div>
  )
}
