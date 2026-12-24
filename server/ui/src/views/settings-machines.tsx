import { useCallback, useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from 'react'
import { ArrowDownIcon, ArrowUpIcon, CheckIcon, CopyIcon, EllipsisVerticalIcon, KeyRoundIcon, Loader2Icon, PlusIcon, Trash2Icon, XIcon } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import { confirm } from '@/components/confirm'
import { MachineIcon } from '@/components/machines'
import { SettingsSection as Section } from '@/components/settings-section'
import { useData } from '@/hooks/use-data'
import { api, type NodeInfo, type NodeKey, type NodesInfo } from '@/lib/api'
import { copyText } from '@/lib/clipboard'
import { timeAgo } from '@/lib/format'
import { HUB_NAME } from '@/lib/host'
import { hrefOn } from '@/lib/route'
import { cn } from '@/lib/utils'

// 设置页的「机器」：执行对话的机器登记在主机上（../../../node_registry.go），每台一把钥匙。
// 加一台 = 起名字 → 拿到一条安装命令 → 在那台机器的终端里跑 → 这里看着它连上来。换钥匙、删除，那台马上断开。
// 版本：主机上放着新版本时，连上来的机器版本不一样会自己升级（../../../node_upgrade.go），这里标「升级中」。
// 顺序：侧栏里一台一组、机器菜单都照这个列表的顺序摆，每台 ⋯ 里上移、下移（存在主机上，../../../machine_order.go）。
// FirstMachine 是只当网页主机、一台机器都还没有时的整页引导，用的是同一个添加面板

const NAME_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$/
const osLabel: Record<string, string> = { darwin: 'macOS', linux: 'Linux', windows: 'Windows' }
const platform = (n: Pick<NodeInfo, 'os' | 'arch'>) => [n.os && (osLabel[n.os] ?? n.os), n.arch].filter(Boolean).join(' · ')
// 版本号是「构建时间（UTC）-提交号」（bin/rcweb 的 BUILD_ID，比如 20261114070312-8207f13）：按本地时间显示成 11-14 15:03 · 8207f13
const shortBuild = (b?: string) => {
  const m = b?.match(/^(\d{4})(\d{2})(\d{2})(\d{2})(\d{2})\d*-?(.*)$/)
  if (!m) return b ?? ''
  const t = new Date(Date.UTC(+m[1], +m[2] - 1, +m[3], +m[4], +m[5]))
  const p = (n: number) => String(n).padStart(2, '0')
  return `${p(t.getMonth() + 1)}-${p(t.getDate())} ${p(t.getHours())}:${p(t.getMinutes())}${m[6] ? ` · ${m[6]}` : ''}`
}

function useNodes(intervalMs: number) {
  const [info, setInfo] = useState<NodesInfo>()
  const [error, setError] = useState('')
  const load = useCallback(async () => {
    try {
      setInfo(await api<NodesInfo>('/api/nodes', { hub: true }))
      setError('')
    } catch (e) {
      setError((e as Error).message)
    }
  }, [])
  useEffect(() => {
    void load()
    const t = window.setInterval(() => document.visibilityState === 'visible' && void load(), intervalMs)
    return () => window.clearInterval(t)
  }, [load, intervalMs])
  return { info, error, load, setInfo }
}

export function MachineSettings() {
  const { info, error, load, setInfo } = useNodes(3000)
  const { refresh } = useData()
  // 正在加的那台（或者刚换了钥匙的）：面板摆在列表上面，拿到命令以后看着它连上来
  const [adding, setAdding] = useState<{ key?: NodeKey } | null>(null)
  const hub = info?.hub.name || HUB_NAME || '主机'

  async function rekey(n: NodeInfo) {
    const ok = await confirm({
      title: `重新生成 ${n.name} 的钥匙？`,
      subject: n.name,
      description: `旧钥匙马上作废，${n.name} 会断开；在它上面跑一遍新的安装命令才连得回来。`,
      action: '重新生成',
      destructive: true,
    })
    if (!ok) return
    try {
      setAdding({ key: await api<NodeKey>(`/api/nodes/${encodeURIComponent(n.name)}/key`, { method: 'POST', hub: true }) })
      void load()
    } catch (e) {
      toast.error(`没换成：${(e as Error).message}`)
    }
  }

  async function remove(n: NodeInfo) {
    const ok = await confirm({
      title: `删除机器 ${n.name}？`,
      subject: n.name,
      description: n.registered
        ? `主机上的登记删掉，${n.name} 马上断开、再也连不上。那台机器上的文件和 tmux 里的对话都不动。`
        : `${n.name} 是旧方式（经 SSH）连上来的：这里只能断开它一次，它会自己再连上。要彻底停掉，在那台机器上卸掉 rcweb node。`,
      action: n.registered ? '删除' : '断开',
      destructive: true,
    })
    if (!ok) return
    try {
      await api(`/api/nodes/${encodeURIComponent(n.name)}`, { method: 'DELETE', hub: true })
      toast.success(n.registered ? `已删除 ${n.name}` : `已断开 ${n.name}`)
      void load()
    } catch (e) {
      toast.error(`没删成：${(e as Error).message}`)
    }
  }

  // 上移 / 下移：列表先换过来，再存到主机；侧栏跟着重拿一次机器列表
  async function move(n: NodeInfo, by: -1 | 1) {
    const list = [...(info?.nodes ?? [])]
    const i = list.findIndex((x) => x.name === n.name)
    const j = i + by
    if (i < 0 || j < 0 || j >= list.length) return
    ;[list[i], list[j]] = [list[j], list[i]]
    setInfo((cur) => cur && { ...cur, nodes: list })
    try {
      await api('/api/machines/order', { method: 'POST', body: { order: list.map((x) => x.name) }, hub: true })
      void refresh()
    } catch (e) {
      toast.error(`没挪成：${(e as Error).message}`)
    }
    void load()
  }

  // 旧方式连着的：登记一下、拿钥匙，在那台上跑安装命令就换成签名连接（原来的配置都留着）
  async function upgradeLegacy(n: NodeInfo) {
    try {
      setAdding({ key: await api<NodeKey>('/api/nodes', { method: 'POST', body: { name: n.name }, hub: true }) })
      void load()
    } catch (e) {
      toast.error((e as Error).message)
    }
  }

  if (error && !info) {
    return (
      <p className="text-sm text-muted-foreground">
        {error.includes('404') || error.includes('没有这个接口') ? '这一台是节点：机器在主机的页面上管。' : `拿不到机器列表：${error}`}
      </p>
    )
  }

  const nodes = info?.nodes ?? []
  const release = info?.release
  const live = (name: string) => nodes.find((n) => n.name === name)
  return (
    <>
      <p className="text-sm text-muted-foreground">
        页面开在 {hub} 上，对话、终端、项目都在这些机器上跑。每台用自己的钥匙连上来；删掉或换钥匙，那台马上断开。侧栏照这里的顺序摆，⋯ 里能上移、下移。
      </p>
      <Section
        title="机器"
        desc={nodes.length ? `${nodes.filter((n) => n.online).length} 台在线，共 ${nodes.length} 台` : undefined}
        action={
          !adding && (
            <Button variant="cta" size="sm" onClick={() => setAdding({})}>
              <PlusIcon /> 添加机器
            </Button>
          )
        }
      >
        {adding && (
          <AddMachine
            initial={adding.key}
            live={adding.key ? live(adding.key.name) : undefined}
            liveOf={live}
            onCreated={() => void load()}
            onClose={() => setAdding(null)}
            autoFocus
          />
        )}
        {info && nodes.length === 0 && !adding ? (
          <div className="rounded-xl border border-dashed px-5 py-8 text-center text-sm text-muted-foreground">还没有机器。点「添加机器」，接一台进来。</div>
        ) : (
          nodes.length > 0 && (
            <ul className="divide-y rounded-xl border">
              {nodes.map((n, i) => (
                <MachineRow
                  key={n.name}
                  n={n}
                  release={release?.build}
                  onMoveUp={i > 0 ? () => void move(n, -1) : undefined}
                  onMoveDown={i < nodes.length - 1 ? () => void move(n, 1) : undefined}
                  onRekey={rekey}
                  onRemove={remove}
                  onUpgradeLegacy={upgradeLegacy}
                />
              ))}
            </ul>
          )
        )}
      </Section>
      {info && (
        <Section title="主机" desc="页面和登录在这台上；它自己不跑对话。">
          <dl className="divide-y rounded-xl border text-sm">
            <Row label="地址">
              <span className="font-mono text-xs break-all">{info.hub.url}</span>
            </Row>
            <Row label="版本">
              <span className="font-mono text-xs">{shortBuild(info.hub.build) || '开发版'}</span>
            </Row>
            <Row label="给机器升级用">
              {release?.build ? (
                <span>
                  <span className="font-mono text-xs">{shortBuild(release.build)}</span>
                  <span className="ml-2 text-xs text-muted-foreground">{release.files.join('、')}</span>
                </span>
              ) : (
                <span className="text-muted-foreground">没放，连上来的机器不会自动升级（rcweb deploy 会传上来）</span>
              )}
            </Row>
          </dl>
        </Section>
      )}
    </>
  )
}

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex flex-col gap-1 px-4 py-3 sm:flex-row sm:items-baseline sm:gap-4">
      <dt className="shrink-0 text-muted-foreground sm:w-28">{label}</dt>
      <dd className="min-w-0 flex-1">{children}</dd>
    </div>
  )
}

function MachineRow({
  n,
  release,
  onMoveUp,
  onMoveDown,
  onRekey,
  onRemove,
  onUpgradeLegacy,
}: {
  n: NodeInfo
  release?: string
  onMoveUp?: () => void // 已经在最上面 / 最下面就不给
  onMoveDown?: () => void
  onRekey: (n: NodeInfo) => void
  onRemove: (n: NodeInfo) => void
  onUpgradeLegacy: (n: NodeInfo) => void
}) {
  const upgrading = n.online && !!release && !!n.build && n.build !== release
  const when = n.online
    ? `${n.since ? `${timeAgo(n.since)}连上` : '在线'}${n.addr ? ` · 来自 ${n.addr}` : ''}`
    : n.since
      ? `${timeAgo(n.since)}断开`
      : n.seen
        ? `最近一次在线是${timeAgo(n.seen)}`
        : '还没连上过：在那台机器上跑安装命令'
  return (
    <li className="flex items-center gap-3.5 px-4 py-3.5">
      <span className="relative shrink-0">
        {/* 图标只看系统；在不在线看右下角那个点 */}
        <MachineIcon m={{ host: n.name, name: n.name, online: true, os: n.os }} className={cn('size-5', !n.online && 'text-muted-foreground')} />
        <span
          className={cn(
            'absolute -right-0.5 -bottom-0.5 size-2.5 rounded-full ring-2 ring-background',
            n.online ? 'bg-(--rc-done)' : 'bg-muted-foreground/40',
          )}
          aria-hidden
        />
      </span>
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          {n.online ? (
            <a href={hrefOn(n.name).home()} className="font-medium underline-offset-4 hover:underline">
              {n.name}
            </a>
          ) : (
            <span className={cn('font-medium', !n.online && 'text-muted-foreground')}>{n.name}</span>
          )}
          {platform(n) && <span className="rounded-md bg-muted px-1.5 py-0.5 text-2xs text-muted-foreground">{platform(n)}</span>}
          {!n.registered && (
            <span className="rounded-md bg-(--rc-waiting)/12 px-1.5 py-0.5 text-2xs font-medium text-(--rc-waiting)" title="经 SSH、共用 token 连上来的">
              旧方式 · SSH
            </span>
          )}
        </div>
        <div className="mt-0.5 truncate text-xs text-muted-foreground">
          <span className="sr-only">{n.online ? '在线' : '不在线'}，</span>
          {when}
        </div>
        {/* 窄屏上右边那一栏（版本）放不下，挪到这儿 */}
        {n.build && (
          <div className={cn('mt-0.5 text-xs sm:hidden', upgrading ? 'font-medium text-(--rc-waiting)' : 'text-muted-foreground')}>
            {upgrading ? '升级中…' : `版本 ${shortBuild(n.build)}`}
          </div>
        )}
      </div>
      {n.build && (
        <div className="hidden shrink-0 text-right sm:block">
          {upgrading ? (
            <span className="inline-flex items-center gap-1.5 text-xs font-medium text-(--rc-waiting)" title={`${n.build} → ${release}`}>
              <Loader2Icon className="size-3.5 animate-spin" />
              升级中
            </span>
          ) : (
            <span className="font-mono text-2xs text-muted-foreground" title={n.build}>
              {shortBuild(n.build)}
            </span>
          )}
        </div>
      )}
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button variant="ghost" size="icon-sm" aria-label={`${n.name} 的操作`} className="shrink-0 pointer-coarse:size-9">
            <EllipsisVerticalIcon />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end">
          {n.online && (
            <DropdownMenuItem asChild>
              <a href={hrefOn(n.name).home()}>打开 {n.name}</a>
            </DropdownMenuItem>
          )}
          {n.registered ? (
            <DropdownMenuItem onClick={() => onRekey(n)}>
              <KeyRoundIcon /> 重新生成安装命令
            </DropdownMenuItem>
          ) : (
            <DropdownMenuItem onClick={() => onUpgradeLegacy(n)}>
              <KeyRoundIcon /> 改用钥匙连接
            </DropdownMenuItem>
          )}
          {(onMoveUp || onMoveDown) && (
            <>
              <DropdownMenuSeparator />
              <DropdownMenuItem disabled={!onMoveUp} onClick={onMoveUp}>
                <ArrowUpIcon /> 上移
              </DropdownMenuItem>
              <DropdownMenuItem disabled={!onMoveDown} onClick={onMoveDown}>
                <ArrowDownIcon /> 下移
              </DropdownMenuItem>
            </>
          )}
          <DropdownMenuSeparator />
          <DropdownMenuItem variant="destructive" onClick={() => onRemove(n)}>
            <Trash2Icon /> {n.registered ? '删除' : '断开'}
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </li>
  )
}

// 添加一台：起名字 → 安装命令 → 等它连上来。initial 给了（换钥匙、改用钥匙）就直接是第二步
function AddMachine({
  initial,
  live,
  liveOf,
  onCreated,
  onClose,
  autoFocus,
}: {
  initial?: NodeKey
  live?: NodeInfo
  liveOf?: (name: string) => NodeInfo | undefined
  onCreated?: (k: NodeKey) => void
  onClose?: () => void
  autoFocus?: boolean
}) {
  const [key, setKey] = useState<NodeKey | undefined>(initial)
  const [name, setName] = useState('')
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const id = useId()
  useEffect(() => setKey(initial), [initial])
  const node = live ?? (key ? liveOf?.(key.name) : undefined)

  async function create(e: FormEvent) {
    e.preventDefault()
    const n = name.trim()
    if (!NAME_RE.test(n)) {
      setErr('名字只能是字母、数字、- 和 _，以字母或数字开头，32 个字以内')
      return
    }
    setBusy(true)
    setErr('')
    try {
      const k = await api<NodeKey>('/api/nodes', { method: 'POST', body: { name: n }, hub: true })
      setKey(k)
      onCreated?.(k)
    } catch (e) {
      setErr((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="animate-in rounded-xl border bg-muted/30 p-4 duration-300 ease-out-expo fade-in-0 slide-in-from-top-1 md:p-5">
      <div className="mb-3 flex items-center gap-2">
        <h3 className="flex-1 text-sm font-medium">{key ? `在 ${key.name} 上跑这条命令` : '添加一台机器'}</h3>
        {onClose && (
          <Button variant="ghost" size="icon-sm" aria-label="收起" onClick={onClose} className="-my-1 -mr-1.5">
            <XIcon />
          </Button>
        )}
      </div>
      {!key ? (
        <form onSubmit={create} className="space-y-2">
          <label htmlFor={id} className="text-xs text-muted-foreground">
            给它起个名字，页面上就叫这个（地址里也是：#/@名字/…）
          </label>
          <div className="flex flex-col gap-2 sm:flex-row">
            <Input
              id={id}
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="比如 macbook、gpu-box"
              autoFocus={autoFocus}
              autoComplete="off"
              autoCapitalize="off"
              spellCheck={false}
              aria-invalid={!!err || undefined}
              className="h-9 font-mono sm:flex-1 pointer-coarse:h-10"
            />
            <Button type="submit" disabled={busy || !name.trim()} className="h-9 pointer-coarse:h-10">
              {busy && <Loader2Icon className="animate-spin" />}
              生成安装命令
            </Button>
          </div>
          {err && <p className="text-xs text-(--rc-error)">{err}</p>}
        </form>
      ) : (
        <div className="space-y-3.5">
          <CommandBlock text={key.command} />
          {key.commandPS && (
            <div className="space-y-1.5">
              <p className="text-xs text-muted-foreground">Windows 在 PowerShell 里跑这条（用平时登录的账号，不用管理员）：</p>
              <CommandBlock text={key.commandPS} />
            </div>
          )}
          <ul className="space-y-1 text-xs text-muted-foreground">
            <li>在那台机器的终端里粘贴、回车。macOS / Linux 要有 curl 和 tmux，Windows 要开着 Orca（对话开在它里面）；装了 claude / codex 才能开对话。</li>
            <li>macOS、Windows 装成登录后自启的服务，Linux 用 systemd。以后主机换了新版本，它自己跟着升级。</li>
            <li>命令里带着这台的钥匙，只显示这一次；弄丢了就在列表里「重新生成安装命令」。</li>
            {location.protocol === 'http:' && <li>现在页面走的是明文 http，命令和下载在网上是明着传的；换成 https 以后更稳妥。</li>}
          </ul>
          <Waiting name={key.name} node={node} />
        </div>
      )}
    </div>
  )
}

function CommandBlock({ text }: { text: string }) {
  const [done, setDone] = useState(false)
  const timer = useRef<number>(undefined)
  useEffect(() => () => window.clearTimeout(timer.current), [])
  function copy() {
    copyText(text)
      .then(() => {
        setDone(true)
        window.clearTimeout(timer.current)
        timer.current = window.setTimeout(() => setDone(false), 1800)
      })
      .catch(() => toast.error('没能复制：浏览器不让写剪贴板，手动选中复制'))
  }
  return (
    <div className="flex items-start gap-2 rounded-lg border bg-background p-1.5 pl-3">
      <code className="min-w-0 flex-1 py-1.5 font-mono text-xs leading-relaxed break-all select-all">{text}</code>
      <Button variant={done ? 'outline' : 'secondary'} size="sm" onClick={copy} className="shrink-0 pointer-coarse:h-9">
        {done ? <CheckIcon className="text-(--rc-done)" strokeWidth={2.5} /> : <CopyIcon />}
        {done ? '已复制' : '复制'}
      </Button>
    </div>
  )
}

// 等它连上来：在线了就变绿，给个去看看的入口
function Waiting({ name, node }: { name: string; node?: NodeInfo }) {
  if (node?.online) {
    return (
      <div className="flex items-center gap-2.5 rounded-lg bg-(--rc-done)/10 px-3 py-2.5 text-sm text-(--rc-done)">
        <CheckIcon className="size-4 shrink-0" strokeWidth={2.5} />
        <span className="min-w-0 flex-1">
          {name} 已连上{node?.os ? `（${platform(node)}）` : ''}
        </span>
        <Button size="sm" variant="outline" asChild className="shrink-0">
          <a href={hrefOn(name).home()}>打开</a>
        </Button>
      </div>
    )
  }
  return (
    <div className="flex items-center gap-2.5 px-1 text-sm text-muted-foreground" role="status">
      <Loader2Icon className="size-4 shrink-0 animate-spin" />
      等 {name} 连上来…
    </div>
  )
}

// 只当网页主机、一台机器都还没接进来：整页领着接第一台，连上了直接进去
export function FirstMachine({ onReady }: { onReady: (host: string) => void }) {
  const { info } = useNodes(2000)
  const [key, setKey] = useState<NodeKey>()
  const hub = info?.hub.name || HUB_NAME || '主机'
  // 旧方式连上来的、或者别的浏览器里刚加的，也算
  const online = info?.nodes.find((n) => n.online)
  const ready = key ? info?.nodes.find((n) => n.name === key.name && n.online) : online
  useEffect(() => {
    if (!ready) return
    const t = window.setTimeout(() => onReady(ready.name), 1200)
    return () => window.clearTimeout(t)
  }, [ready, onReady])
  return (
    <main className="flex min-h-dvh items-start justify-center overflow-y-auto bg-background px-4 py-[12vh]">
      <div className="w-full max-w-xl animate-in space-y-6 duration-500 ease-out-expo fade-in-0 slide-in-from-bottom-2">
        <div className="space-y-2">
          <h1 className="text-xl font-semibold tracking-tight text-balance">接入第一台机器</h1>
          <p className="text-sm leading-relaxed text-muted-foreground">
            这里是网页主机（{hub}）：页面开在这台上，对话、终端、项目都在接进来的机器上跑。给要用的电脑或服务器起个名字，在它的终端里跑一条命令就接上了，之后想加几台加几台。
          </p>
        </div>
        <AddMachine initial={key} live={key ? info?.nodes.find((n) => n.name === key.name) : undefined} onCreated={setKey} autoFocus />
        {!key && online && (
          <p className="text-sm text-muted-foreground">
            {online.name} 已经连着了，马上进去…
          </p>
        )}
      </div>
    </main>
  )
}
