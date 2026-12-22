import {
  AlertCircleIcon,
  ArchiveIcon,
  ArchiveRestoreIcon,
  CheckCircle2Icon,
  ChevronDownIcon,
  ChevronRightIcon,
  EllipsisIcon,
  EyeOffIcon,
  FolderGit2Icon,
  LayersIcon,
  LayoutGridIcon,
  ListFilterIcon,
  Loader2Icon,
  LogOutIcon,
  MoonIcon,
  PlusIcon,
  SettingsIcon,
  SunIcon,
} from 'lucide-react'
import { useEffect, useId, useMemo, useRef, useState, type DragEvent as ReactDragEvent } from 'react'
import { CloneProjectDialog } from '@/components/clone-project'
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
import { MachineSwitcher, useChatGroups } from '@/components/machines'
import { SidebarResizer } from '@/components/sidebar-resizer'
import { AsleepMark, asleepHint, chatStatus } from '@/components/asleep-mark'
import { ActivityDot, StatusDot } from '@/components/state-dot'
import { TitleInput, useRenaming } from '@/components/title-input'
import { WorkflowCreateDialog } from '@/components/workflow-create-dialog'
import { useData, type SessionFilter } from '@/hooks/use-data'
import { useIsMobile } from '@/hooks/use-mobile'
import { useReorderSlide } from '@/hooks/use-reorder-slide'
import { archiveWorkflowTask, deleteWorkflowTask, useWorkflowList } from '@/hooks/use-workflows'
import { TASK_STATUS_LABEL, isTaskArchived, isTaskWaiting, type WorkflowTaskSummary } from '@/lib/workflow'
import { agentOf } from '@/lib/agents'
import { foldChats, useChatOrder, useHoldOrder, useUnfolded } from '@/lib/chat-order'
import { hasChatDrag, isPinned, pinKey, pinnedChats, readChatDrag, setChatDrag, startChatDrag, useChatDrag, type PinnedItem } from '@/lib/pins'
import { swapTheme } from '@/lib/theme-transition'
import { isAgent, placeOf, projectLabel, type Project, type SessionInfo, type TmuxSession } from '@/lib/api'
import { quietFor, timeAgo, timeUntil } from '@/lib/format'
import { HOST } from '@/lib/host'
import { href, hrefOn, navigate, parseHash, useHash } from '@/lib/route'
import { cn } from '@/lib/utils'

// 筛的是项目底下列哪些会话。写全「会话」：标题只写「项目 · 已归档」会看成是项目归档了（项目只有隐藏，没有归档）
const filterLabel: Record<SessionFilter, string> = { active: '活跃会话', archived: '已归档会话', all: '全部会话' }

// 项目旁边的数字跟着筛选走
function sessionCount(p: Project, f: SessionFilter) {
  return f === 'active' ? p.sessions : f === 'archived' ? p.archived : p.sessions + p.archived
}

export function AppSidebar({ onLogout }: { onLogout: () => void }) {
  const { projects, tmux, machines, pins, sessionFilter, setSessionFilter, showHidden, setShowHidden } = useData()
  const { activeTasks: workflowTasks, archivedTasks: archivedWorkflowTasks } = useWorkflowList()
  const hash = useHash()
  const { setOpenMobile } = useSidebar()
  const { resolvedTheme, setTheme } = useTheme()
  const [cloneOpen, setCloneOpen] = useState(false) // 「从 git 克隆项目」（components/clone-project.tsx）
  const [wfCreateOpen, setWfCreateOpen] = useState(false)
  const close = () => setOpenMobile(false)
  // 只比路径部分：终端链接带的 ?mode=attach 之类不影响高亮
  const path = (h: string) => decodeURIComponent(h.split('?')[0])
  const active = (h: string) => path(hash) === path(h)
  // 对话 = tmux 里认出来的 claude / codex / grok（claude 点进去是对话页，那里能切到终端）；别的 tmux 会话（shell、跑着别的程序的）在下面。
  // 对话自己按状态排：等你处理的、在跑的、做完的、空闲的；每台机器一组，空闲的多了收起来（lib/chat-order.ts）
  const chats = useChatOrder(tmux.filter(isAgent))
  const terms = tmux.filter((t) => !isAgent(t))
  const hidden = projects.filter((p) => p.hidden)
  // 一台机器一组，节点在上、主机在下，位置固定（components/machines.tsx）；别的机器上的点了换到那台去
  const groups = useChatGroups(chats)
  // 置顶的那几个单摆在最上面一组（lib/pins.ts），下面按机器分的那几组里就不再列 ——
  // 同一个对话摆两处的话，开着的那一行会亮两个，底下垫的那块底也不知道该跟谁走（components/glide.tsx）
  const pinned = useMemo(() => pinnedChats(pins, chats, machines), [pins, chats, machines])
  const rest = groups.map((g) => {
    const left = g.chats.filter((t) => !isPinned(pins, { host: g.host ?? HOST, name: t.name }))
    return { ...g, chats: left, lifted: g.chats.length - left.length }
  })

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
        <PinnedGroup items={pinned} active={active} onNavigate={close} />
        <SidebarGroup>
          <SidebarGroupLabel>编排任务</SidebarGroupLabel>
          <SidebarGroupAction title="新建编排任务" onClick={() => setWfCreateOpen(true)}>
            <PlusIcon />
          </SidebarGroupAction>
          <WorkflowCreateDialog open={wfCreateOpen} onOpenChange={setWfCreateOpen} />
          <SidebarGroupContent>
            <WorkflowTaskMenu activeTasks={workflowTasks} archivedTasks={archivedWorkflowTasks} active={active} onNavigate={close} />
          </SidebarGroupContent>
        </SidebarGroup>
        {rest.map((g) => (
          <SidebarGroup key={g.key}>
            <SidebarGroupLabel>{g.title}</SidebarGroupLabel>
            <SidebarGroupContent>
              <ChatMenu chats={g.chats} host={g.host} lifted={g.lifted} active={active} onNavigate={close} />
            </SidebarGroupContent>
          </SidebarGroup>
        ))}

        <SidebarGroup>
          <SidebarGroupLabel>项目{sessionFilter !== 'active' && ` · ${filterLabel[sessionFilter]}`}</SidebarGroupLabel>
          {/* 代码在机器之间靠 git 走：这台上没有的项目从 git 地址拉一份 */}
          <SidebarGroupAction title="从 git 克隆项目" className="right-10" onClick={() => setCloneOpen(true)}>
            <FolderGit2Icon />
          </SidebarGroupAction>
          <CloneProjectDialog open={cloneOpen} onOpenChange={setCloneOpen} />
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <SidebarGroupAction title="项目下面列哪些会话" className={cn(sessionFilter !== 'active' && 'text-primary')}>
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
      {/* 右边那条线能拖：调侧栏的宽度（components/sidebar-resizer.tsx） */}
      <SidebarResizer />
    </Sidebar>
  )
}

// 侧栏「编排任务」列表：默认只列活跃任务（前 6 条），已归档任务收在末尾折叠项里；
// 每行尾提供归档/取消归档快捷按钮（和对话行保持一致）与「…」菜单（含归档与删除并清理分支）。
function WorkflowTaskMenu({
  activeTasks,
  archivedTasks,
  active,
  onNavigate,
}: {
  activeTasks: WorkflowTaskSummary[]
  archivedTasks: WorkflowTaskSummary[]
  active: (h: string) => boolean
  onNavigate: () => void
}) {
  const [showArchived, setShowArchived] = useState(false)
  const id = useId()
  const sortedActive = [...activeTasks]
    .sort((a, b) => Number(isTaskWaiting(b)) - Number(isTaskWaiting(a)) || b.updatedAt - a.updatedAt)
    .slice(0, 6)

  return (
    <SidebarMenu>
      {sortedActive.length === 0 && (
        <p className="px-2.5 py-1.5 text-xs text-muted-foreground">
          {archivedTasks.length > 0 ? '没有活跃的编排任务' : '点右上角 + 启动多角色编排任务'}
        </p>
      )}
      {sortedActive.map((t) => (
        <WorkflowTaskItem key={t.id} t={t} active={active} onNavigate={onNavigate} />
      ))}
      {archivedTasks.length > 0 && (
        <>
          <Collapsible open={showArchived} asChild>
            <li className="-mt-0.5">
              <CollapsibleContent motion="height" id={id}>
                <SidebarMenu className="pt-0.5">
                  {archivedTasks.map((t) => (
                    <WorkflowTaskItem key={t.id} t={t} active={active} onNavigate={onNavigate} />
                  ))}
                </SidebarMenu>
              </CollapsibleContent>
            </li>
          </Collapsible>
          <SidebarMenuItem>
            <SidebarMenuButton
              size="sm"
              aria-expanded={showArchived}
              aria-controls={id}
              onClick={() => setShowArchived((v) => !v)}
              className="text-muted-foreground"
            >
              <ArchiveIcon className="size-3.5 shrink-0" />
              <span>{showArchived ? `收起 ${archivedTasks.length} 个已归档任务` : `已归档 ${archivedTasks.length} 个任务`}</span>
              <ChevronDownIcon className={cn('ml-auto transition-transform', showArchived && 'rotate-180')} />
            </SidebarMenuButton>
          </SidebarMenuItem>
        </>
      )}
    </SidebarMenu>
  )
}

function WorkflowTaskItem({
  t,
  active,
  onNavigate,
}: {
  t: WorkflowTaskSummary
  active: (h: string) => boolean
  onNavigate: () => void
}) {
  const { projectName } = useData()
  const archived = isTaskArchived(t)
  const waiting = isTaskWaiting(t)
  const done = t.status === 'completed'
  const merging = t.status === 'merging'
  const running =
    !archived &&
    (t.activeUnits > 0 ||
      Boolean(t.liveActivity) ||
      t.status === 'intake' ||
      t.status === 'planning' ||
      t.status === 'integrating' ||
      t.status === 'final_review' ||
      t.status === 'delta_planning' ||
      merging)
  const here = active(href.workflow(t.id))
  const [archiving, setArchiving] = useState(false)

  const toggleArchive = () => {
    if (archiving || merging) return
    setArchiving(true)
    void archiveWorkflowTask(t, !archived).finally(() => setArchiving(false))
  }

  const remove = () => {
    if (merging) return
    void deleteWorkflowTask(t).then((ok) => {
      if (ok && here) navigate(href.home())
    })
  }

  const ArchiveMark = archived ? ArchiveRestoreIcon : ArchiveIcon

  return (
    <SidebarMenuItem>
      <SidebarMenuButton asChild isActive={here} className="h-auto py-2">
        <a
          href={href.workflow(t.id)}
          onClick={onNavigate}
          title={[
            t.title,
            `${projectName(t.project)} · ${TASK_STATUS_LABEL[t.status] ?? t.status}${archived ? '（已归档）' : ''}`,
            !archived && t.liveActivity ? `当前：${t.liveActivity}` : '',
            !archived && t.liveNote ? `最新播报：${t.liveNote}` : '',
          ]
            .filter(Boolean)
            .join('\n')}
        >
          {archived ? (
            <ArchiveIcon className="size-3.5 shrink-0 text-muted-foreground" />
          ) : done ? (
            <CheckCircle2Icon className="size-3.5 shrink-0 text-(--rc-done)" />
          ) : waiting ? (
            <AlertCircleIcon className="size-3.5 shrink-0 text-(--rc-waiting)" />
          ) : running ? (
            <Loader2Icon className="size-3.5 shrink-0 animate-spin text-(--rc-running)" />
          ) : (
            <LayersIcon className="size-3.5 shrink-0 text-muted-foreground" />
          )}
          <div className="min-w-0 flex-1">
            <div
              className={cn(
                'truncate text-sm',
                archived && 'text-muted-foreground',
                !merging && 'max-md:pr-9 md:group-focus-within/menu-item:pr-6 md:group-hover/menu-item:pr-6 md:pointer-coarse:pr-6',
              )}
            >
              {t.title}
            </div>
            <div className="flex items-center gap-1.5 truncate text-xs text-muted-foreground tabular-nums">
              <span className={cn(!archived && waiting && 'font-medium text-(--rc-waiting)')}>{TASK_STATUS_LABEL[t.status] ?? t.status}</span>
              {t.totalUnits > 0 ? (
                <span>
                  · {t.doneUnits}/{t.totalUnits}
                </span>
              ) : running && (t.liveActivity || t.activeToolCount) ? (
                <span className="truncate text-(--rc-running)">
                  · {t.liveActivity || `${t.activeToolCount}次工具`}
                </span>
              ) : null}
            </div>
          </div>
        </a>
      </SidebarMenuButton>
      {!merging && (
        <SidebarMenuAction
          aria-label={archived ? '取消归档' : '归档编排任务'}
          aria-busy={archiving}
          title={archived ? '取消归档' : '归档：收起任务（活跃任务将同时暂停）'}
          onClick={toggleArchive}
          className={cn(rowAction, 'right-10 md:right-8')}
        >
          {archiving ? <Loader2Icon className="animate-spin" /> : <ArchiveMark />}
        </SidebarMenuAction>
      )}
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <SidebarMenuAction aria-label="编排任务操作" className={rowAction}>
            <EllipsisIcon />
          </SidebarMenuAction>
        </DropdownMenuTrigger>
        <DropdownMenuContent side="right" align="start">
          <DropdownMenuItem disabled={merging} onClick={toggleArchive}>
            <ArchiveMark />
            {merging ? '主线合入中不可归档' : archived ? '取消归档' : '归档'}
          </DropdownMenuItem>
          <DropdownMenuItem variant="destructive" disabled={merging} onClick={remove}>
            {merging ? '主线合入中不可删除' : '删除并清理分支'}
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </SidebarMenuItem>
  )
}

// 置顶：自己挑的几个对话钉在最上面，哪台机器上的都行，顺序是你摆的 —— 不跟着状态排（lib/pins.ts）。
// 这一组里几台机器的对话混着，所以每一行的状态标记下面写着是哪台机器的（TmuxItem 的 device），不像下面那样一台一组。
// 桌面上从下面把对话拖进来就置顶，拖到两行之间就插在那儿（落点是一道横线）；手机上没有拖，用行尾「…」里的「置顶」。
// 名单存在主机上（../../pins.go），换浏览器、换机器都还在；名单里的对话结束了就不摆出来了
function PinnedGroup({ items, active, onNavigate }: { items: PinnedItem[]; active: (h: string) => boolean; onNavigate: () => void }) {
  const { pinChat } = useData()
  const dragging = useChatDrag()
  const mobile = useIsMobile()
  const box = useRef<HTMLDivElement>(null)
  // 松手会插在第几个（i），落点那道线画在离容器上沿多远（y）
  const [at, setAt] = useState<{ i: number; y: number } | null>(null)
  const ref = useReorderSlide<HTMLUListElement>(items.map((x) => pinKey(x.pin)).join('\n'))
  // 进出这一组的次数：进到里面某一行上，浏览器先给新的那个报 enter、再给原来那个报 leave，两边抵消；
  // 真出去了才归零（Chrome 的 dragleave 上 relatedTarget 多半是空的，靠它分不出来是进了孩子还是出去了）
  const depth = useRef(0)
  // 松手、按 Esc 取消都不一定落在这一组里：拖完了把落点收掉，免得那道线一直留着
  useEffect(() => {
    if (!dragging) {
      depth.current = 0
      setAt(null)
    }
  }, [dragging])

  // 鼠标在哪两行之间：过了哪一行的中线就插在它前面，都过了就插在最后；线画在那一行的上边（最后之后画在最下面那行的下边）
  const spot = (e: ReactDragEvent<HTMLElement>) => {
    const el = box.current
    if (!el) return null
    const rows = [...el.querySelectorAll<HTMLElement>('[data-slot="sidebar-menu"] > li')]
    const top = el.getBoundingClientRect().top
    const over = rows.findIndex((row) => {
      const r = row.getBoundingClientRect()
      return e.clientY < r.top + r.height / 2
    })
    const i = over < 0 ? rows.length : over
    const edge = i < rows.length ? rows[i].getBoundingClientRect().top : (rows.at(-1)?.getBoundingClientRect().bottom ?? top)
    return { i, y: edge - top }
  }
  // 机器名长的（MacBook）44px 放不下：这一组里只要有一个长的，各行左边那一栏都宽一点 —— 一组里窄一个宽一个的话标题对不齐
  const wide = items.some((x) => (x.device?.length ?? 0) > 5)
  const place = (e: ReactDragEvent<HTMLElement>) => {
    const s = spot(e)
    if (s && (s.i !== at?.i || s.y !== at.y)) setAt(s)
  }

  return (
    <SidebarGroup>
      <SidebarGroupLabel>置顶</SidebarGroupLabel>
      <SidebarGroupContent>
        <div
          ref={box}
          // 拖着对话的时候整组亮起来当落点；拖到了这一组上面，那圈线再明显一点
          className={cn(
            'relative rounded-lg transition-colors duration-150',
            dragging && 'bg-primary/5 ring-1 ring-primary/25 ring-inset',
            at && 'bg-primary/10 ring-primary/60',
          )}
          // 进来就先把落点画出来，不等下一个 dragover（刚跨进来的那一下浏览器只报 enter）
          onDragEnter={(e) => {
            if (!hasChatDrag(e.dataTransfer)) return
            depth.current++
            place(e)
          }}
          onDragOver={(e) => {
            if (!hasChatDrag(e.dataTransfer)) return
            e.preventDefault() // 不拦着就不许放
            e.dataTransfer.dropEffect = 'move'
            place(e)
          }}
          onDragLeave={(e) => {
            if (!hasChatDrag(e.dataTransfer)) return
            depth.current = Math.max(0, depth.current - 1)
            if (!depth.current) setAt(null)
          }}
          onDrop={(e) => {
            if (!hasChatDrag(e.dataTransfer)) return
            e.preventDefault()
            const to = spot(e)?.i
            const p = readChatDrag(e.dataTransfer)
            depth.current = 0
            setAt(null)
            setChatDrag(null)
            if (p) pinChat(p, to)
          }}
        >
          <SidebarMenu ref={ref}>
            {items.map((x) => (
              <TmuxItem key={pinKey(x.pin)} t={x.chat} host={x.host} device={x.device} wide={wide} active={active} onNavigate={onNavigate} />
            ))}
          </SidebarMenu>
          {items.length === 0 && (
            <p className="px-2.5 py-1.5 text-xs text-muted-foreground">
              {dragging ? '放这儿置顶' : mobile ? '对话右边「…」里选「置顶」，就摆在这儿' : '把对话拖到这儿置顶'}
            </p>
          )}
          {/* 落点：两行之间的那道线。跟着鼠标在行与行之间跳，不是一闪一闪地换 */}
          {at && items.length > 0 && (
            <span
              aria-hidden
              style={{ top: at.y }}
              className="pointer-events-none absolute inset-x-1 h-0.5 -translate-y-px rounded-full bg-primary transition-[top] duration-100 ease-out before:absolute before:top-1/2 before:-left-0.5 before:size-1.5 before:-translate-y-1/2 before:rounded-full before:bg-primary"
            />
          )}
        </div>
      </SidebarGroupContent>
    </SidebarGroup>
  )
}

// 一台机器的一组对话，交进来时已经按状态排好了；状态一变顺序跟着变，挪了位置的那几行滑过去（hooks/use-reorder-slide.ts）。
// 活跃的全摆出来，不满 4 个用最近用过的空闲对话补上，其余空闲的收在最下面那一行里（lib/chat-order.ts 的 foldChats）；开着的那一个总摆出来
function ChatMenu({
  chats,
  host,
  lifted = 0,
  active,
  onNavigate,
}: {
  chats: TmuxSession[]
  host?: string
  lifted?: number // 这台机器上有几个对话摆到上面的「置顶」里去了：这一组空了的话得说清楚是为什么
  active: (h: string) => boolean
  onNavigate: () => void
}) {
  const { shown, folded } = foldChats(chats, (t) => host === undefined && (active(href.chat(t.name)) || active(href.term(t.name))))
  const ref = useReorderSlide<HTMLUListElement>(shown.map((t) => t.name).join('\n'))
  return (
    <SidebarMenu ref={ref}>
      {chats.length === 0 && (
        <p className="px-2.5 py-1.5 text-xs text-muted-foreground">{lifted > 0 ? `${lifted} 个都在上面的置顶里` : '没有在跑的对话'}</p>
      )}
      {shown.map((t) => (
        <TmuxItem key={t.name} t={t} host={host} active={active} onNavigate={onNavigate} />
      ))}
      {folded.length > 0 && <FoldedChats chats={folded} host={host} active={active} onNavigate={onNavigate} />}
    </SidebarMenu>
  )
}

// 收起来的空闲对话：最下面一行「还有 N 个空闲对话」，点了在它上面拉开，再点收回去。
// 展开没展开按机器记，这一页开着期间一直记着，刷新后又收起来。前面那个空心圈就是空闲的状态标记，和上面几行的标记对齐
function FoldedChats({ chats, host, active, onNavigate }: { chats: TmuxSession[]; host?: string; active: (h: string) => boolean; onNavigate: () => void }) {
  const [open, setOpen] = useUnfolded(host ?? HOST)
  const id = useId()
  // 没报状态的（老版本的节点）说不准是不是空闲，就只说几个对话
  const what = chats.every((t) => t.status === 'idle') ? '空闲对话' : '对话'
  return (
    <>
      {/* 这一格自己不占地方：收着时高度是 0，-mt-0.5 抵掉列表的行距；拉开时里面那一列自己留出行距 */}
      <Collapsible open={open} asChild>
        <li className="-mt-0.5">
          <CollapsibleContent motion="height" id={id}>
            <SidebarMenu className="pt-0.5">
              {chats.map((t) => (
                <TmuxItem key={t.name} t={t} host={host} active={active} onNavigate={onNavigate} />
              ))}
            </SidebarMenu>
          </CollapsibleContent>
        </li>
      </Collapsible>
      <SidebarMenuItem>
        <SidebarMenuButton
          size="sm"
          aria-expanded={open}
          aria-controls={id}
          onClick={() => setOpen(!open)}
          title={open ? undefined : chats.map((t) => t.title || t.name).join('\n')}
          className="text-muted-foreground"
        >
          <span className="inline-flex w-3.5 shrink-0 items-center justify-center">
            <span className="size-2 rounded-full border border-muted-foreground/50" />
          </span>
          <span>{open ? `收起 ${chats.length} 个${what}` : `还有 ${chats.length} 个${what}`}</span>
          <ChevronDownIcon className={cn('ml-auto transition-transform', open && 'rotate-180')} />
        </SidebarMenuButton>
      </SidebarMenuItem>
    </>
  )
}

// 对话、终端那几行行尾的按钮（归档、…）：
//   · 鼠标悬停、键盘聚焦到这一行才出来；触屏没有悬停，一直摆着 —— 藏着却点得到的话，点一下行尾就把对话归档了
//   · 开着的那一行，底色和按钮悬停的底色是同一个：再压深一层，才看得出鼠标落在哪个按钮上
const rowAction =
  'group-hover/menu-item:opacity-100 group-focus-within/menu-item:opacity-100 peer-data-active/menu-button:text-sidebar-accent-foreground peer-data-active/menu-button:hover:bg-sidebar-foreground/10 aria-expanded:opacity-100 md:pointer-fine:opacity-0'

// 侧栏里的一个 tmux 会话。对话（认出了 CLI 的）：状态 · 目录 · 多久没动静，claude 点进去是对话页，codex / grok 是终端；
// 普通终端：活跃度的点 · 在跑什么 · 多久没动静，闲着的写上什么时候自动关。右边的 … 里置顶 / 结束 / 删除 / 关闭；
// 归档另有一个单独的按钮摆在 … 左边，点一下就归档，不用先开菜单（… 里那一项也还在）。
// host：别的机器上的（见 components/machines.tsx）—— 只是一个过去的入口，改名、结束这些到了那台再做。
// device：写在状态标记下面的机器名，只有置顶那一组给（上面的 PinnedGroup）
function TmuxItem({
  t,
  host,
  device,
  wide,
  active,
  onNavigate,
}: {
  t: TmuxSession
  host?: string
  device?: string
  wide?: boolean // 机器名长的那一组（见 PinnedGroup）：左边那一栏宽一点
  active: (h: string) => boolean
  onNavigate: () => void
}) {
  const { closeChat, closeTerminal, renameSession, pins, pinChat, unpinChat } = useData()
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
  // 能归档的：这台机器上、说过话（有会话记录）的对话，和 … 里出不出「归档对话」一个口径
  const canArchive = !remote && !!t.chat && !!sessionId
  // 点了归档到这一行从列表里消失之间转圈，再点不算数（连点两下会发两次，第二次报找不到）；没归成才变回来
  const [archiving, setArchiving] = useState(false)
  const archive = () => {
    if (archiving) return
    setArchiving(true)
    void closeChat(t, 'archive').then((ok) => {
      leave(ok)
      if (!ok) setArchiving(false)
    })
  }
  // 对话多久没用了按 used 算：lastActive 带着输出，claude 的状态栏一直在刷新
  const quiet = t.status !== 'running' && quietFor(agent ? (t.used ?? t.lastActive) : t.lastActive)
  // 置顶名单里记的是「哪台机器上的哪个会话」（lib/pins.ts）；别的机器上的也能置顶
  const pin = { host: host ?? HOST, name: t.name }
  const pinned = agent && isPinned(pins, pin)
  const closing = t.expiresAt ? `${timeUntil(t.expiresAt)}自动关闭` : ''
  // 停着没人用的对话到时间自动归档（../../../chat_archive.go）：悬停时写着；最后一天了才写进那一行
  const autoArchive = t.archiveAt ? `${timeUntil(t.archiveAt)}自动归档` : ''
  const soon = !!t.archiveAt && t.archiveAt - Date.now() < 86_400_000
  // 再早一步是休眠（../../../chat_sleep.go）：只在悬停时写；睡着了名称后面挂一弯月亮
  const sleeping = t.asleep ? asleepHint : t.sleepAt ? `没人用的对话，${timeUntil(t.sleepAt)}休眠` : ''
  const status = t.status && chatStatus(t.status, t.asleep)
  const mark = t.status ? <StatusDot status={t.status} agent={agentOf(t.agent)} /> : <ActivityDot at={t.lastActive} />
  // 在跑的先写它在干什么（运行 cargo test / 思考中），再是目录和多久没动静
  const line = agent
    ? [t.doing, placeOf(t), quiet, soon && autoArchive]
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
          // 拖这一行：拖进上面「置顶」那一组就是置顶、调顺序（lib/pins.ts），拖进分栏里是在那一栏打开（components/panes.tsx）
          onDragStart={agent ? (e) => startChatDrag(e.dataTransfer, pin) : undefined}
          onDragEnd={agent ? () => setChatDrag(null) : undefined}
          title={[
            t.title,
            t.doing,
            t.detail,
            healthText(t.health),
            `tmux ${t.name}`,
            t.path,
            closing && `闲置的终端，${closing}`,
            sleeping,
            autoArchive && `没人用的对话，${autoArchive}`,
          ]
            .filter(Boolean)
            .join('\n')}
        >
          {device ? (
            // 置顶那一组里几台机器的对话混着：状态标记底下写一行是哪台机器的（名字长了截掉，指上去看全名）
            <span className={cn('flex shrink-0 flex-col items-center gap-1 self-start pt-0.5', wide ? 'w-14' : 'w-11')} title={`${device} 上的对话`}>
              {mark}
              <span className="max-w-full truncate text-3xs leading-none font-medium text-muted-foreground">{device}</span>
            </span>
          ) : (
            mark
          )}
          <div className="min-w-0">
            {/* 归档按钮和名称在同一行上：它摆出来的时候（悬停、聚焦；触屏上一直）名称给它让出位置，下面那行小字不用让 */}
            <div
              className={cn(
                'flex items-center gap-1.5',
                canArchive && 'max-md:pr-9 md:group-focus-within/menu-item:pr-6 md:group-hover/menu-item:pr-6 md:pointer-coarse:pr-6',
              )}
            >
              {renaming.editing && sessionId ? (
                <TitleInput value={t.title ?? ''} onSave={(title) => renameSession(sessionId, title)} onClose={() => renaming.setEditing(false)} />
              ) : (
                <span className={cn('truncate', t.status === 'done' && 'font-semibold')} onDoubleClick={sessionId ? () => renaming.setEditing(true) : undefined}>
                  {agent ? t.title || (t.chat ? '新对话' : t.name) : t.name}
                </span>
              )}
              <AgentBadge agent={t.agent} />
              <HealthMark health={t.health} />
              {!!t.asleep && <AsleepMark />}
            </div>
            <div className="truncate text-xs text-muted-foreground">
              {status && (
                <>
                  <span className={cn(status.className && 'font-medium', status.className)}>{status.label}</span> ·{' '}
                </>
              )}
              {line.filter(Boolean).join(' · ')}
            </div>
          </div>
        </a>
      </SidebarMenuButton>
      {/* 触屏上两个按钮隔开些，免得点错（同下面项目那一行） */}
      {canArchive && (
        <SidebarMenuAction
          aria-label="归档对话"
          aria-busy={archiving}
          title="归档：结束对话，记录收进「已归档」"
          onClick={archive}
          className={cn(rowAction, 'right-10 md:right-8')}
        >
          {archiving ? <Loader2Icon className="animate-spin" /> : <ArchiveIcon />}
        </SidebarMenuAction>
      )}
      {/* 别的机器上的也有这个菜单，里面只有「置顶」：改名、结束这些到了那台再做 */}
      {(!remote || agent) && (
        <DropdownMenu onOpenChange={setMenu}>
          <DropdownMenuTrigger asChild>
            <SidebarMenuAction aria-label={agent ? '对话操作' : '终端操作'} className={rowAction}>
              <EllipsisIcon />
            </SidebarMenuAction>
          </DropdownMenuTrigger>
          <DropdownMenuContent side="right" align="start" onCloseAutoFocus={renaming.onMenuClosed}>
            {sessionId && <DropdownMenuItem onClick={renaming.fromMenu}>重命名</DropdownMenuItem>}
            {agent && (
              <DropdownMenuItem onClick={() => (pinned ? unpinChat(pin) : pinChat(pin))}>{pinned ? '取消置顶' : '置顶'}</DropdownMenuItem>
            )}
            {!remote &&
              (t.chat ? (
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
              ))}
          </DropdownMenuContent>
        </DropdownMenu>
      )}
    </SidebarMenuItem>
  )
}

// 侧栏里的一个项目：点开列出它的会话；右边悬停时出「+ 新对话」和「…」（重命名、隐藏 / 取消隐藏），平时那个位置是会话数
function ProjectItem({ p, active, onNavigate }: { p: Project; active: (h: string) => boolean; onNavigate: () => void }) {
  const { sessions, expanded, sessionFilter, toggleProject, hideProject, renameProject } = useData()
  const renaming = useRenaming()
  // 右边留两个按钮的位置；触屏上按钮一直在，隔开些免得点错
  const row = cn(
    'group-has-data-[sidebar=menu-action]/menu-item:pr-18 md:group-has-data-[sidebar=menu-action]/menu-item:pr-15',
    p.hidden && 'text-muted-foreground',
  )
  const chevron = <ChevronRightIcon className="transition-transform group-data-[state=open]/collapsible:rotate-90" />
  return (
    <Collapsible open={expanded.has(p.name)} onOpenChange={() => toggleProject(p.name)} className="group/collapsible" asChild>
      <SidebarMenuItem>
        {renaming.editing ? (
          // 展开的开关是个按钮，输入框不能放在里面（打空格就成了点它）：改名时换成普通的一行
          <SidebarMenuButton asChild className={row}>
            <div>
              {chevron}
              <TitleInput
                value={projectLabel(p)}
                project={p.name}
                onSave={(title) => void renameProject(p.name, title)}
                onClose={() => renaming.setEditing(false)}
              />
            </div>
          </SidebarMenuButton>
        ) : (
          <CollapsibleTrigger asChild>
            <SidebarMenuButton isActive={active(href.project(p.name))} className={row} title={p.title && p.path}>
              {chevron}
              <span className="truncate">{projectLabel(p)}</span>
              {/* 桌面上按钮悬停才出来，数字就摆在它们的位置上，按钮出来时（悬停、键盘聚焦、菜单开着）让开 */}
              <span className="ml-auto text-xs text-muted-foreground tabular-nums transition-opacity group-hover/menu-item:opacity-0 md:-mr-12.5 md:group-focus-within/menu-item:opacity-0 md:group-has-[[data-sidebar=menu-action][data-state=open]]/menu-item:opacity-0">
                {sessionCount(p, sessionFilter)}
              </span>
            </SidebarMenuButton>
          </CollapsibleTrigger>
        )}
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
          <DropdownMenuContent side="right" align="start" onCloseAutoFocus={renaming.onMenuClosed}>
            <DropdownMenuItem onClick={renaming.fromMenu}>重命名</DropdownMenuItem>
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

// 会话那一行行尾的两个小按钮（归档、…）：悬停才出来，键盘聚焦到其中一个时两个都出来，触屏上一直摆着。
// 按钮本身 24px，触屏上用 ::after 把能点的范围撑到 40px 左右，外观不变
const subAction =
  'absolute top-1/2 -translate-y-1/2 rounded-md p-1 text-muted-foreground opacity-0 ring-sidebar-ring outline-hidden transition-[opacity,color,background-color] group-hover/sub:opacity-100 group-has-[button:focus-visible]/sub:opacity-100 hover:bg-sidebar-accent hover:text-foreground focus-visible:ring-2 data-[state=open]:opacity-100 pointer-coarse:opacity-100 pointer-coarse:after:absolute pointer-coarse:after:-inset-2'

// 侧栏里的一条会话：点进去看记录；正在 tmux 里跑的（hooks 报了状态）前面标状态，点进去是对话。
// 行尾两个按钮：归档 / 取消归档点一下就做（提示条上能撤销），其余的在 … 里
function SessionItem({ project, s, active, onNavigate }: { project: string; s: SessionInfo; active: boolean; onNavigate: () => void }) {
  const { archiveSession, deleteSession, renameSession } = useData()
  const renaming = useRenaming()
  // 请求在路上的时候转圈，再点不算数
  const [busy, setBusy] = useState(false)
  const toggleArchive = () => {
    if (busy) return
    setBusy(true)
    void archiveSession(project, s, !s.archived).finally(() => setBusy(false))
  }
  const ArchiveMark = s.archived ? ArchiveRestoreIcon : ArchiveIcon
  return (
    <SidebarMenuSubItem className="group/sub relative">
      <SidebarMenuSubButton
        asChild
        isActive={active}
        // 平时只给 … 留位置；两个按钮都摆出来的时候名称再让一格（触屏上一直是两个，隔得开些）
        className="pr-8 pointer-coarse:pr-18 pointer-fine:group-hover/sub:pr-14 pointer-fine:group-has-[button:focus-visible]/sub:pr-14"
      >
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
      <button
        type="button"
        aria-label={s.archived ? '取消归档' : '归档'}
        aria-busy={busy}
        title={s.archived ? '取消归档' : '归档'}
        onClick={toggleArchive}
        className={cn(subAction, 'right-7.5 pointer-coarse:right-11')}
      >
        {busy ? <Loader2Icon className="size-4 animate-spin" /> : <ArchiveMark className="size-4" />}
      </button>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <button type="button" aria-label="会话操作" className={cn(subAction, 'right-1')}>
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
