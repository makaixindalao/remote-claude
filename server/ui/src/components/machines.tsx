import { CheckIcon, ChevronsUpDownIcon, MonitorIcon, ServerIcon, UnplugIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuLabel, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { PageHeader } from '@/components/page-header'
import { useData } from '@/hooks/use-data'
import { isAgent, type Machine, type TmuxSession } from '@/lib/api'
import { sortChats } from '@/lib/chat-order'
import { timeAgo } from '@/lib/format'
import { HOST } from '@/lib/host'
import { hrefOn } from '@/lib/route'
import { cn } from '@/lib/utils'

// 多台机器（见 ../../../node.go）：打开的这台服务器，加上连在它上面的节点（比如家里的 Mac）。
// 侧栏顶上选「现在看哪台」—— 项目、会话记录、终端、新对话、设置都是那一台的；别的机器上在跑的对话另外列在侧栏和首页里，
// 点了就换过去。只有一台时这些都不出现。

// 这台机器上的对话里，几个在等你、几个在跑
function counts(sessions: TmuxSession[] | null | undefined) {
  const chats = (sessions ?? []).filter(isAgent)
  return {
    chats: chats.length,
    waiting: chats.filter((t) => t.status === 'waiting').length,
    running: chats.filter((t) => t.status === 'running').length,
  }
}

function MachineIcon({ m, className }: { m: Machine; className?: string }) {
  // 打开的这台是服务器；节点多半是自己的电脑
  const Icon = !m.online ? UnplugIcon : m.host === '' ? ServerIcon : MonitorIcon
  return <Icon className={cn('size-4 shrink-0', !m.online && 'text-muted-foreground', className)} />
}

// 一台机器后面那句：等你回答的最要紧，其次在跑的，都没有就写有几个对话
function Summary({ m, sessions }: { m: Machine; sessions: TmuxSession[] | null | undefined }) {
  if (!m.online) return <span className="text-xs text-muted-foreground">没连上{m.since ? ` · ${timeAgo(m.since)}` : ''}</span>
  const c = counts(sessions)
  if (c.waiting > 0) return <span className="text-xs font-medium text-(--rc-waiting)">{c.waiting} 个等你回答</span>
  if (c.running > 0) return <span className="text-xs font-medium text-(--rc-running)">{c.running} 个运行中</span>
  return <span className="text-xs text-muted-foreground">{c.chats > 0 ? `${c.chats} 个对话` : '没有对话'}</span>
}

export function MachineSwitcher({ onNavigate }: { onNavigate?: () => void }) {
  const { machines, tmux, name } = useData()
  if (machines.length < 2) return null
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

// 看的是节点、它却没连着：这一页什么都拿不到，说清楚，给条回去的路
export function OfflineView() {
  const { machines, refresh } = useData()
  const hub = machines.find((m) => m.host === '')
  const gone = machines.find((m) => m.host === HOST)
  return (
    <>
      <PageHeader title="没连上" />
      <div className="flex min-h-0 flex-1 items-center justify-center p-6">
        <div className="max-w-md space-y-4 text-center">
          <UnplugIcon className="mx-auto size-8 text-muted-foreground" />
          <h2 className="font-medium">{HOST} 没连上</h2>
          <p className="text-sm text-muted-foreground">
            {gone?.since ? `${timeAgo(gone.since)}断开的。` : `${hub?.name ?? '这台服务器'} 上没有叫这个名字的机器连着。`}
            {'那台机器上的 rcweb 要开着（'}
            <code className="text-xs">rcweb node</code>
            {'）、连得上网；电脑睡了会断，醒了自己重连。它上面 tmux 里的东西不受影响，连上就能接着看。'}
          </p>
          <div className="flex justify-center gap-2">
            <Button variant="outline" onClick={() => void refresh()}>
              再试一次
            </Button>
            <Button asChild>
              <a href={hrefOn('').home()}>回到 {hub?.name ?? '主机'}</a>
            </Button>
          </div>
        </div>
      </div>
    </>
  )
}
