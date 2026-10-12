import {
  ChevronDownIcon,
  ChevronRightIcon,
  EllipsisIcon,
  EyeOffIcon,
  LayoutGridIcon,
  ListFilterIcon,
  LogOutIcon,
  MoonIcon,
  PlusIcon,
  SettingsIcon,
  SunIcon,
} from 'lucide-react'
import { useState } from 'react'
import { useTheme } from 'next-themes'
import { Button } from '@/components/ui/button'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import {
  Sidebar,
  SidebarContent,
  SidebarFooter,
  SidebarGroup,
  SidebarGroupAction,
  SidebarGroupContent,
  SidebarGroupLabel,
  SidebarHeader,
  SidebarMenu,
  SidebarMenuAction,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarMenuSkeleton,
  SidebarMenuSub,
  SidebarMenuSubButton,
  SidebarMenuSubItem,
  useSidebar,
} from '@/components/ui/sidebar'
import { AgentBadge } from '@/components/agent-badge'
import { Glide } from '@/components/glide'
import { HealthMark, healthText } from '@/components/agent-health'
import { Logo } from '@/components/logo'
import { MachineSwitcher, useOtherChats } from '@/components/machines'
import { ActivityDot, StatusDot, statusLabel } from '@/components/state-dot'
import { TitleInput, useRenaming } from '@/components/title-input'
import { useData, type SessionFilter } from '@/hooks/use-data'
import { useReorderSlide } from '@/hooks/use-reorder-slide'
import { agentOf } from '@/lib/agents'
import { useChatOrder, useHoldOrder } from '@/lib/chat-order'
import { statusText } from '@/lib/palette'
import { swapTheme } from '@/lib/theme-transition'
import { isAgent, type Project, type SessionInfo, type TmuxSession } from '@/lib/api'
import { quietFor, timeAgo, timeUntil } from '@/lib/format'
import { href, hrefOn, navigate, parseHash, useHash } from '@/lib/route'
import { cn } from '@/lib/utils'

const filterLabel: Record<SessionFilter, string> = { active: '活跃', archived: '已归档', all: '全部' }

// 项目旁边的数字跟着筛选走
function sessionCount(p: Project, f: SessionFilter) {
  return f === 'active' ? p.sessions : f === 'archived' ? p.archived : p.sessions + p.archived
}

export function AppSidebar({ onLogout }: { onLogout: () => void }) {
  const { projects, tmux, sessionFilter, setSessionFilter, showHidden, setShowHidden } = useData()
  const hash = useHash()
  const { setOpenMobile } = useSidebar()
  const { resolvedTheme, setTheme } = useTheme()
  const close = () => setOpenMobile(false)
  // 只比路径部分：终端链接带的 ?mode=attach 之类不影响高亮
  const path = (h: string) => decodeURIComponent(h.split('?')[0])
  const active = (h: string) => path(hash) === path(h)
  // 对话 = tmux 里认出来的 claude / codex / grok（claude 点进去是对话页，那里能切到终端）；别的 tmux 会话（shell、跑着别的程序的）在下面。
  // 对话自己按状态排：等你处理的、在跑的、做完的、空闲的（lib/chat-order.ts）
  const chats = useChatOrder(tmux.filter(isAgent))
  const terms = tmux.filter((t) => !isAgent(t))
  const hidden = projects.filter((p) => p.hidden)
  const elsewhere = useOtherChats()

  return (
    <Sidebar>
      <SidebarHeader className="gap-3">
        <a href={href.home()} onClick={close} className="flex items-center gap-2.5 px-2.5 pt-1.5">
          <Logo />
          <span className="font-semibold">remote-claude</span>
        </a>
        <MachineSwitcher onNavigate={close} />
        {/* 「新对话」和它下面的「对话管理」挨着算一组，比上面几样靠得近 */}
        <div className="flex flex-col gap-1.5">
          <Button variant="cta" className="w-full" asChild>
            <a href={href.newSession()} onClick={close}>
              <PlusIcon /> 新对话
            </a>
          </Button>
          {/* 首页：所有对话、最近会话、终端、项目摆在一页上，结束 / 归档 / 删除都在那儿。原来只有点左上角的标志才进得去 */}
          <SidebarMenu>
            <SidebarMenuItem>
              <SidebarMenuButton asChild isActive={parseHash(hash).name === 'home'}>
                <a href={href.home()} onClick={close}>
                  <LayoutGridIcon />
                  <span>对话管理</span>
                </a>
              </SidebarMenuButton>
            </SidebarMenuItem>
          </SidebarMenu>
        </div>
      </SidebarHeader>

      <SidebarContent className="relative isolate">
        {/* 开着的那一个底下垫的底：换一个对话，它从上一个滑到这一个（components/glide.tsx） */}
        <Glide className="bg-sidebar-accent" />
        <SidebarGroup>
          <SidebarGroupLabel>对话</SidebarGroupLabel>
          <SidebarGroupContent>
            <ChatMenu chats={chats} active={active} onNavigate={close} />
          </SidebarGroupContent>
        </SidebarGroup>

        {/* 别的机器上在跑的对话：点了换到那台机器上去 */}
        {elsewhere.map(({ machine, chats }) => (
          <SidebarGroup key={machine.host}>
            <SidebarGroupLabel>对话 · {machine.name}</SidebarGroupLabel>
            <SidebarGroupContent>
              <ChatMenu chats={chats} host={machine.host} active={active} onNavigate={close} />
            </SidebarGroupContent>
          </SidebarGroup>
        ))}

        <SidebarGroup>
          <SidebarGroupLabel>项目{sessionFilter !== 'active' && ` · ${filterLabel[sessionFilter]}`}</SidebarGroupLabel>
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <SidebarGroupAction title="筛选会话" className={cn(sessionFilter !== 'active' && 'text-primary')}>
                <ListFilterIcon />
              </SidebarGroupAction>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              <DropdownMenuRadioGroup value={sessionFilter} onValueChange={(v) => setSessionFilter(v as SessionFilter)}>
                {(['active', 'archived', 'all'] as const).map((f) => (
                  <DropdownMenuRadioItem key={f} value={f}>
                    {filterLabel[f]}
                  </DropdownMenuRadioItem>
                ))}
              </DropdownMenuRadioGroup>
            </DropdownMenuContent>
          </DropdownMenu>
          <SidebarGroupContent>
            <SidebarMenu>
              {projects
                .filter((p) => !p.hidden)
                .map((p) => (
                  <ProjectItem key={p.name} p={p} active={active} onNavigate={close} />
                ))}
              {/* 隐藏了的收在最后，点开才列出来（在各自的 … 里取消隐藏） */}
              {hidden.length > 0 && (
                <SidebarMenuItem>
                  <SidebarMenuButton size="sm" aria-expanded={showHidden} onClick={() => setShowHidden(!showHidden)} className="text-muted-foreground">
                    <EyeOffIcon />
                    <span>已隐藏 {hidden.length} 个项目</span>
                    <ChevronDownIcon className={cn('ml-auto transition-transform', showHidden && 'rotate-180')} />
                  </SidebarMenuButton>
                </SidebarMenuItem>
              )}
              {showHidden && hidden.map((p) => <ProjectItem key={p.name} p={p} active={active} onNavigate={close} />)}
            </SidebarMenu>
          </SidebarGroupContent>
        </SidebarGroup>

        <SidebarGroup>
          <SidebarGroupLabel>终端 · tmux</SidebarGroupLabel>
          <SidebarGroupContent>
            <SidebarMenu>
              {terms.length === 0 && <p className="px-2.5 py-1.5 text-xs text-muted-foreground">没有别的 tmux 会话</p>}
              {terms.map((t) => (
                <TmuxItem key={t.name} t={t} active={active} onNavigate={close} />
              ))}
            </SidebarMenu>
          </SidebarGroupContent>
        </SidebarGroup>
      </SidebarContent>

      <SidebarFooter>
        <SidebarMenu>
          <SidebarMenuItem>
            <SidebarMenuButton asChild isActive={path(hash).startsWith(href.settings())}>
              <a href={href.settings()} onClick={close}>
                <SettingsIcon />
                <span>设置</span>
              </a>
            </SidebarMenuButton>
          </SidebarMenuItem>
          <SidebarMenuItem>
            <SidebarMenuButton onClick={() => swapTheme(() => setTheme(resolvedTheme === 'dark' ? 'light' : 'dark'))}>
              {resolvedTheme === 'dark' ? <SunIcon /> : <MoonIcon />}
              {/* 写成动作，免得「深色」被看成当前状态 */}
              <span>{resolvedTheme === 'dark' ? '切换到浅色' : '切换到深色'}</span>
            </SidebarMenuButton>
          </SidebarMenuItem>
          <SidebarMenuItem>
            <SidebarMenuButton onClick={onLogout}>
              <LogOutIcon />
              <span>退出登录</span>
            </SidebarMenuButton>
          </SidebarMenuItem>
        </SidebarMenu>
      </SidebarFooter>
    </Sidebar>
  )
}

// 一组对话，交进来时已经按状态排好了；状态一变顺序跟着变，挪了位置的那几行滑过去（hooks/use-reorder-slide.ts）
function ChatMenu({ chats, host, active, onNavigate }: { chats: TmuxSession[]; host?: string; active: (h: string) => boolean; onNavigate: () => void }) {
  const ref = useReorderSlide<HTMLUListElement>(chats.map((t) => t.name).join('\n'))
  return (
    <SidebarMenu ref={ref}>
      {chats.length === 0 && <p className="px-2.5 py-1.5 text-xs text-muted-foreground">没有在跑的对话</p>}
      {chats.map((t) => (
        <TmuxItem key={t.name} t={t} host={host} active={active} onNavigate={onNavigate} />
      ))}
    </SidebarMenu>
  )
}

// 侧栏里的一个 tmux 会话。对话（认出了 CLI 的）：状态 · 目录 · 多久没动静，claude 点进去是对话页，codex / grok 是终端；
// 普通终端：活跃度的点 · 在跑什么 · 多久没动静，闲着的写上什么时候自动关。右边的 … 里结束 / 删除 / 关闭。
// host：别的机器上的（见 components/machines.tsx）—— 只是一个过去的入口，改名、结束这些到了那台再做
function TmuxItem({ t, host, active, onNavigate }: { t: TmuxSession; host?: string; active: (h: string) => boolean; onNavigate: () => void }) {
  const { closeChat, closeTerminal, renameSession } = useData()
  const agent = isAgent(t)
  const remote = host !== undefined
  const to = remote ? hrefOn(host) : href
  // 认出了会话的才有名称可改：双击名称，或者右边 … 里的「重命名」
  const renaming = useRenaming()
  // 正在改名、开着 … 菜单：对话列表先别自己换顺序，完事了再排
  const [menu, setMenu] = useState(false)
  useHoldOrder(agent && (renaming.editing || menu))
  const sessionId = agent && !remote ? t.sessionId : undefined
  const here = !remote && (active(href.chat(t.name)) || active(href.term(t.name)))
  // 关掉的正是开着的这一页：回首页
  const leave = (ok: boolean) => ok && here && navigate(href.home())
  const quiet = t.status !== 'running' && quietFor(t.lastActive)
  const closing = t.expiresAt ? `${timeUntil(t.expiresAt)}自动关闭` : ''
  // 在跑的先写它在干什么（运行 cargo test / 思考中），再是目录和多久没动静
  const line = agent
    ? [t.doing, t.path.split('/').filter(Boolean).pop(), quiet]
    : [t.command, timeAgo(t.lastActive ?? 0), closing]
  return (
    <SidebarMenuItem>
      <SidebarMenuButton asChild isActive={here} className="h-auto py-2">
        <a
          href={t.chat ? to.chat(t.name) : to.term(t.name, { mode: 'attach' })}
          onClick={(e) => (renaming.editing ? e.preventDefault() : onNavigate())}
          // 改名时不让拖（好在输入框里选字）；平时不写这个属性，照普通链接那样拖。写成 true 是「拖这个元素」，
          // 浏览器按元素连同里面带图层的后代截图 —— 运行中那颗星是竖排的 8 帧长图，截出来有两行多高
          draggable={renaming.editing ? false : undefined}
          title={[t.title, t.doing, t.detail, healthText(t.health), `tmux ${t.name}`, t.path, closing && `闲置的终端，${closing}`].filter(Boolean).join('\n')}
        >
          {t.status ? <StatusDot status={t.status} agent={agentOf(t.agent)} /> : <ActivityDot at={t.lastActive} />}
          <div className="min-w-0">
            <div className="flex items-center gap-1.5">
              {renaming.editing && sessionId ? (
                <TitleInput value={t.title ?? ''} onSave={(title) => renameSession(sessionId, title)} onClose={() => renaming.setEditing(false)} />
              ) : (
                <span className={cn('truncate', t.status === 'done' && 'font-semibold')} onDoubleClick={sessionId ? () => renaming.setEditing(true) : undefined}>
                  {agent ? t.title || (t.chat ? '新对话' : t.name) : t.name}
                </span>
              )}
              <AgentBadge agent={t.agent} />
              <HealthMark health={t.health} />
            </div>
            <div className="truncate text-xs text-muted-foreground">
              {t.status && (
                <>
                  <span className={cn(statusText[t.status] && 'font-medium', statusText[t.status])}>{statusLabel[t.status]}</span> ·{' '}
                </>
              )}
              {line.filter(Boolean).join(' · ')}
            </div>
          </div>
        </a>
      </SidebarMenuButton>
      {!remote && (
        <DropdownMenu onOpenChange={setMenu}>
          <DropdownMenuTrigger asChild>
            <SidebarMenuAction showOnHover aria-label={agent ? '对话操作' : '终端操作'}>
              <EllipsisIcon />
            </SidebarMenuAction>
          </DropdownMenuTrigger>
          <DropdownMenuContent side="right" align="start" onCloseAutoFocus={renaming.onMenuClosed}>
            {sessionId && <DropdownMenuItem onClick={renaming.fromMenu}>重命名</DropdownMenuItem>}
            {t.chat ? (
              <>
                <DropdownMenuItem onClick={() => closeChat(t).then(leave)}>结束对话</DropdownMenuItem>
                {sessionId && <DropdownMenuItem onClick={() => closeChat(t, 'archive').then(leave)}>归档对话</DropdownMenuItem>}
                <DropdownMenuItem variant="destructive" onClick={() => closeChat(t, 'delete').then(leave)}>
                  删除对话
                </DropdownMenuItem>
              </>
            ) : (
              <DropdownMenuItem variant="destructive" onClick={() => closeTerminal(t).then(leave)}>
                关闭终端
              </DropdownMenuItem>
            )}
          </DropdownMenuContent>
        </DropdownMenu>
      )}
    </SidebarMenuItem>
  )
}

// 侧栏里的一个项目：点开列出它的会话；右边悬停时出「+ 新对话」和「…」（隐藏 / 取消隐藏），平时那个位置是会话数
function ProjectItem({ p, active, onNavigate }: { p: Project; active: (h: string) => boolean; onNavigate: () => void }) {
  const { sessions, expanded, sessionFilter, toggleProject, hideProject } = useData()
  return (
    <Collapsible open={expanded.has(p.name)} onOpenChange={() => toggleProject(p.name)} className="group/collapsible" asChild>
      <SidebarMenuItem>
        <CollapsibleTrigger asChild>
          <SidebarMenuButton
            isActive={active(href.project(p.name))}
            // 右边留两个按钮的位置；触屏上按钮一直在，隔开些免得点错
            className={cn(
              'group-has-data-[sidebar=menu-action]/menu-item:pr-18 md:group-has-data-[sidebar=menu-action]/menu-item:pr-15',
              p.hidden && 'text-muted-foreground',
            )}
          >
            <ChevronRightIcon className="transition-transform group-data-[state=open]/collapsible:rotate-90" />
            <span className="truncate">{p.name}</span>
            {/* 桌面上按钮悬停才出来，数字就摆在它们的位置上，按钮出来时（悬停、键盘聚焦、菜单开着）让开 */}
            <span className="ml-auto text-xs text-muted-foreground tabular-nums transition-opacity group-hover/menu-item:opacity-0 md:-mr-12.5 md:group-focus-within/menu-item:opacity-0 md:group-has-[[data-sidebar=menu-action][data-state=open]]/menu-item:opacity-0">
              {sessionCount(p, sessionFilter)}
            </span>
          </SidebarMenuButton>
        </CollapsibleTrigger>
        {p.exists && (
          <SidebarMenuAction showOnHover asChild title="在这个项目里开新对话" className="right-10 md:right-8">
            <a href={href.newSession(p.name)} onClick={onNavigate}>
              <PlusIcon />
            </a>
          </SidebarMenuAction>
        )}
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <SidebarMenuAction showOnHover aria-label="项目操作">
              <EllipsisIcon />
            </SidebarMenuAction>
          </DropdownMenuTrigger>
          <DropdownMenuContent side="right" align="start">
            <DropdownMenuItem onClick={() => hideProject(p.name, !p.hidden)}>{p.hidden ? '取消隐藏' : '隐藏项目'}</DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
        <CollapsibleContent motion="height">
          <SidebarMenuSub className="mr-0 pr-0">
            {!sessions[p.name] && [0, 1].map((i) => <SidebarMenuSkeleton key={i} className="h-8" />)}
            {sessions[p.name]?.length === 0 && (
              <p className="px-2.5 py-1.5 text-xs text-muted-foreground">{sessionFilter === 'archived' ? '没有归档的会话' : '没有会话'}</p>
            )}
            {sessions[p.name]?.map((s) => (
              <SessionItem
                key={s.id}
                project={p.name}
                s={s}
                active={active(href.session(p.name, s.id, agentOf(s.agent))) || (!!s.tmux && (active(href.chat(s.tmux)) || active(href.term(s.tmux))))}
                onNavigate={onNavigate}
              />
            ))}
            <SidebarMenuSubItem>
              <SidebarMenuSubButton asChild size="sm" className="text-muted-foreground">
                <a href={href.project(p.name)} onClick={onNavigate}>
                  全部会话{sessionFilter === 'active' && p.archived > 0 && ` · ${p.archived} 个已归档`}
                </a>
              </SidebarMenuSubButton>
            </SidebarMenuSubItem>
          </SidebarMenuSub>
        </CollapsibleContent>
      </SidebarMenuItem>
    </Collapsible>
  )
}

// 侧栏里的一条会话：点进去看记录；正在 tmux 里跑的（hooks 报了状态）前面标状态，点进去是对话
function SessionItem({ project, s, active, onNavigate }: { project: string; s: SessionInfo; active: boolean; onNavigate: () => void }) {
  const { archiveSession, deleteSession, renameSession } = useData()
  const renaming = useRenaming()
  return (
    <SidebarMenuSubItem className="group/sub relative">
      <SidebarMenuSubButton asChild isActive={active} className="pr-8">
        <a
          href={s.tmux && s.status ? href.running(s.tmux, s.agent) : href.session(project, s.id, agentOf(s.agent))}
          onClick={(e) => (renaming.editing ? e.preventDefault() : onNavigate())}
          draggable={renaming.editing ? false : undefined} // 同上面的 TmuxItem
          title={`${s.title}\n${timeAgo(s.mtime)}`}
        >
          {s.status ? <StatusDot status={s.status} agent={agentOf(s.agent)} /> : <span className="w-3.5 shrink-0" />}
          {renaming.editing ? (
            <TitleInput value={s.title} onSave={(title) => renameSession(s.id, title)} onClose={() => renaming.setEditing(false)} />
          ) : (
            <span className={cn('truncate', s.status === 'done' && 'font-semibold', s.archived && 'text-muted-foreground')} onDoubleClick={() => renaming.setEditing(true)}>
              {s.title || '（无标题）'}
            </span>
          )}
          <AgentBadge agent={s.agent} />
        </a>
      </SidebarMenuSubButton>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <button
            aria-label="会话操作"
            // 按钮本身 24px，触屏上用 ::after 把能点的范围撑到 40px 左右，外观不变
            className="absolute top-1/2 right-1 -translate-y-1/2 rounded-md p-1 text-muted-foreground opacity-0 transition-[opacity,color,background-color] group-hover/sub:opacity-100 hover:bg-sidebar-accent hover:text-foreground data-[state=open]:opacity-100 pointer-coarse:opacity-100 pointer-coarse:after:absolute pointer-coarse:after:-inset-2"
          >
            <EllipsisIcon className="size-4" />
          </button>
        </DropdownMenuTrigger>
        <DropdownMenuContent side="right" align="start" onCloseAutoFocus={renaming.onMenuClosed}>
          <DropdownMenuItem onClick={renaming.fromMenu}>重命名</DropdownMenuItem>
          <DropdownMenuItem onClick={() => archiveSession(project, s, !s.archived)}>{s.archived ? '取消归档' : '归档'}</DropdownMenuItem>
          <DropdownMenuItem variant="destructive" onClick={() => deleteSession(project, s)}>
            删除
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </SidebarMenuSubItem>
  )
}
