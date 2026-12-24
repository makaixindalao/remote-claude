import { CheckIcon, ChevronsUpDownIcon, MonitorIcon, ServerCogIcon, ServerIcon, UnplugIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuLabel, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { PageHeader } from '@/components/page-header'
import { useData } from '@/hooks/use-data'
import { isAgent, type Machine, type TmuxSession } from '@/lib/api'
import { sortChats } from '@/lib/chat-order'
import { timeAgo } from '@/lib/format'
import { HOST, HUB_NAME, HUB_ONLY } from '@/lib/host'
import { hrefOn } from '@/lib/route'
import { cn } from '@/lib/utils'

// 多台机器（见 ../../../node.go）：打开的这台服务器，加上连在它上面的节点（比如家里的 Mac）。
// 侧栏顶上选「现在看哪台」—— 项目、会话记录、终端、新对话、设置都是那一台的；别的机器上在跑的对话另外列在侧栏和首页里，
// 点了就换过去。只有一台时这些都不出现。

// 这台机器上的对话里，几个在等你、几个在跑、几个在后台运行
function counts(sessions: TmuxSession[] | null | undefined) {
  const chats = (sessions ?? []).filter(isAgent)
  return {
    chats: chats.length,
    waiting: chats.filter((t) => t.status === 'waiting').length,
    running: chats.filter((t) => t.status === 'running').length,
    background: chats.filter((t) => t.status === 'background').length,
  }
}

export function MachineIcon({ m, className }: { m: Machine; className?: string }) {
  // 打开的这台、Linux 是服务器；macOS 多半是自己的电脑
  const Icon = !m.online ? UnplugIcon : m.host === '' || m.os === 'linux' ? ServerIcon : MonitorIcon
  return <Icon className={cn('size-4 shrink-0', !m.online && 'text-muted-foreground', className)} />
}

// 一台机器后面那句：等你回答的最要紧，其次在跑的，都没有就写有几个对话
function Summary({ m, sessions }: { m: Machine; sessions: TmuxSession[] | null | undefined }) {
  if (!m.online) return <span className="text-xs text-muted-foreground">没连上{m.since ? ` · ${timeAgo(m.since)}` : ''}</span>
  if (!sessions) return <span className="text-xs text-muted-foreground">对话还没读到</span> // null = 没问出来，不是一个都没有
  const c = counts(sessions)
  if (c.waiting > 0) return <span className="text-xs font-medium text-(--rc-waiting)">{c.waiting} 个等你回答</span>
  if (c.running > 0) return <span className="text-xs font-medium text-(--rc-running)">{c.running} 个运行中</span>
  if (c.background > 0) return <span className="text-xs font-medium text-muted-foreground">{c.background} 个后台运行中</span>
  return <span className="text-xs text-muted-foreground">{c.chats > 0 ? `${c.chats} 个对话` : '没有对话'}</span>
}

export function MachineSwitcher({ onNavigate }: { onNavigate?: () => void }) {
  const { machines, tmux, name } = useData()
  // 只当网页主机时一台也给：机器在哪、怎么再加一台，都从这里进
  if (machines.length < 2 && !HUB_ONLY) return null
  const current = machines.find((m) => m.host === HOST) ?? { host: HOST, name: name || HOST, online: false }
  // 现在看的这台的会话在 tmux 里（机器列表里没带），别的机器的在各自的 sessions 里
  const sessionsOf = (m: Machine) => (m.host === HOST ? tmux : m.sessions)
  const elsewhere = machines.filter((m) => m.host !== HOST).reduce((n, m) => n + counts(m.sessions).waiting, 0)
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant="outline" className="h-auto min-h-9 w-full justify-start gap-2.5 px-3 py-2 font-normal pointer-coarse:h-auto pointer-coarse:min-h-10" title="换一台机器">
          <MachineIcon m={current} />
          <span className="min-w-0 flex-1 truncate text-left font-medium">{current.name}</span>
          {/* 别的机器上有会话在等：不点开也看得见 */}
          {elsewhere > 0 && (
            <span className="flex items-center gap-1 text-xs font-medium text-(--rc-waiting)" title={`别的机器上有 ${elsewhere} 个会话等你回答`}>
              <span className="size-1.5 rounded-full bg-(--rc-waiting)" />
              {elsewhere}
            </span>
          )}
          <ChevronsUpDownIcon className="size-3.5 shrink-0 text-muted-foreground" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="w-(--radix-dropdown-menu-trigger-width) min-w-60">
        <DropdownMenuLabel className="text-xs font-normal text-muted-foreground">机器</DropdownMenuLabel>
        {machines.map((m) => (
          <DropdownMenuItem key={m.host} asChild>
            <a href={hrefOn(m.host).home()} onClick={onNavigate} className="flex items-center gap-2.5">
              <MachineIcon m={m} />
              <span className={cn('min-w-0 flex-1 truncate', !m.online && 'text-muted-foreground')}>{m.name}</span>
              <Summary m={m} sessions={sessionsOf(m)} />
              <CheckIcon className={cn('size-3.5 shrink-0', m.host !== HOST && 'invisible')} />
            </a>
          </DropdownMenuItem>
        ))}
        <DropdownMenuSeparator />
        <DropdownMenuItem asChild>
          <a href={hrefOn(HOST).settings('machines')} onClick={onNavigate} className="flex items-center gap-2.5 text-muted-foreground">
            <ServerCogIcon className="size-4" />
            <span className="flex-1">添加、管理机器</span>
          </a>
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

// 别的机器上在跑的对话，一台一组（没有对话的、掉线的不列）；每组里和这台的一样按状态排
export function useOtherChats() {
  const { machines } = useData()
  return machines
    .filter((m) => m.host !== HOST && m.online)
    .map((m) => ({ machine: m, chats: sortChats((m.sessions ?? []).filter(isAgent)) }))
    .filter((g) => g.chats.length > 0)
}

// 侧栏、首页里的对话，一台机器一组。位置固定，不跟着「现在看的是哪台」换：节点在上（照设置 → 机器里排的顺序，没排过按名字），主机（VPS）在最下面；
// 有两台以上时每一组都写着是哪台的，现在看的这台也写。here：这台的对话（调用方排好的那份，改名、开菜单时会停着不挪）。
// host：别的机器的组才有 —— 那几组只是过去的入口（见 components/app-sidebar.tsx 的 TmuxItem）
export function useChatGroups(here: TmuxSession[]) {
  const { machines, name } = useData()
  const others = useOtherChats()
  if (machines.length < 2) return [{ key: HOST, title: '对话', chats: here, host: undefined }]
  const self = machines.find((m) => m.host === HOST) ?? { host: HOST, name: name || HOST, online: true }
  const at = (h: string) => (h === '' ? machines.length : machines.findIndex((m) => m.host === h))
  return [{ machine: self, chats: here, host: undefined as string | undefined }, ...others.map((g) => ({ ...g, host: g.machine.host }))]
    .sort((a, b) => at(a.machine.host) - at(b.machine.host))
    .map((g) => ({ key: g.machine.host, title: `对话 · ${g.machine.name}`, chats: g.chats, host: g.host }))
}

// 看的是节点、它却没连着：这一页什么都拿不到，说清楚，给条回去的路
export function OfflineView() {
  const { machines, refresh } = useData()
  const hub = machines.find((m) => m.host === '')
  const gone = machines.find((m) => m.host === HOST)
  // 回去的路：有主机自己就回主机；只当网页主机的，去另一台在线的，一台都没有就去管机器
  const other = machines.find((m) => m.host !== HOST && m.online)
  const back = hub ? { href: hrefOn('').home(), label: `回到 ${hub.name}` } : other ? { href: hrefOn(other.host).home(), label: `去 ${other.name}` } : { href: hrefOn(HOST).settings('machines'), label: '管理机器' }
  return (
    <>
      <PageHeader title="没连上" />
      <div className="flex min-h-0 flex-1 items-center justify-center p-6">
        <div className="max-w-md space-y-4 text-center">
          <UnplugIcon className="mx-auto size-8 text-muted-foreground" />
          <h2 className="font-medium">{HOST} 没连上</h2>
          <p className="text-sm text-muted-foreground">
            {gone?.since ? `${timeAgo(gone.since)}断开的。` : `${hub?.name ?? (HUB_NAME || '主机')} 上没有叫这个名字的机器连着。`}
            {'那台机器上的 rcweb 节点要开着、连得上网；电脑睡了会断，醒了自己重连。它上面 tmux 里的东西不受影响，连上就能接着看。'}
          </p>
          <div className="flex justify-center gap-2">
            <Button variant="outline" onClick={() => void refresh()}>
              再试一次
            </Button>
            <Button asChild>
              <a href={back.href}>{back.label}</a>
            </Button>
          </div>
        </div>
      </div>
    </>
  )
}
