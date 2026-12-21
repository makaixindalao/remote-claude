import { lazy, Suspense, useEffect, useState } from 'react'
import {
  AlertCircleIcon,
  ArchiveIcon,
  ChevronDownIcon,
  EllipsisIcon,
  EyeIcon,
  EyeOffIcon,
  FolderIcon,
  KanbanIcon,
  LayersIcon,
  Loader2Icon,
  MessageSquareIcon,
  NetworkIcon,
  PencilIcon,
  PlusIcon,
  Settings2Icon,
  Trash2Icon,
  XIcon,
} from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardAction, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { useSidebar } from '@/components/ui/sidebar'
import { Skeleton } from '@/components/ui/skeleton'
import { AgentBadge } from '@/components/agent-badge'
import { Glide } from '@/components/glide'
import { HealthMark, healthSummary } from '@/components/agent-health'
import { useChatGroups } from '@/components/machines'
import { AsleepMark, chatStatus } from '@/components/asleep-mark'
import { PageHeader } from '@/components/page-header'
import { ActivityDot, StatusDot, statusLabel } from '@/components/state-dot'
import { WorkflowCreateDialog } from '@/components/workflow-create-dialog'
import { WorkflowTaskCard } from '@/components/workflow-task-card'
import { TitleInput, useRenaming } from '@/components/title-input'
import { useData } from '@/hooks/use-data'
import { useReorderSlide } from '@/hooks/use-reorder-slide'
import { useWorkflowList } from '@/hooks/use-workflows'
import { agentLabel, agentOf } from '@/lib/agents'
import { api, isAgent, placeOf, projectLabel, type Project, type SessionInfo, type TmuxSession } from '@/lib/api'
import { readLocal, writeLocal } from '@/lib/cache'
import { useChatOrder, useHoldOrder } from '@/lib/chat-order'
import { quietFor, timeAgo, timeUntil } from '@/lib/format'
import { statusText } from '@/lib/palette'
import { cn } from '@/lib/utils'
import { href, hrefOn, termName } from '@/lib/route'
import { TASK_STATUS_LABEL, isTaskWaiting } from '@/lib/workflow'

const WorkflowOverviewCanvas = lazy(() =>
  import('@/components/workflow-canvas').then((m) => ({ default: m.WorkflowOverviewCanvas })),
)

type HomeMode = 'board' | 'canvas' | 'chats'
type WfFilter = 'active' | 'archived' | 'all'
const HOME_MODE_KEY = 'rcweb.home.mode'

// 首页：手机上侧栏收着，所以把侧栏里的列表在这里再摆一遍；另外把各项目最近的会话合成一张表放前面，
// 打开页面最常做的就是接着刚才那个会话

export function HomeView() {
  const { projects, tmux, loaded, agents, name, showHidden, setShowHidden, projectName } = useData()
  const { tasks, activeTasks, archivedTasks, refresh: refreshWorkflows } = useWorkflowList()
  const { isMobile, state } = useSidebar()
  const sidebarShown = !isMobile && state === 'expanded'
  const [mode, setMode] = useState<HomeMode>(() => {
    const saved = readLocal<HomeMode>(HOME_MODE_KEY)
    return saved === 'canvas' || saved === 'chats' ? saved : 'board'
  })
  const [wfFilter, setWfFilter] = useState<WfFilter>('active')
  const [createOpen, setCreateOpen] = useState(false)

  const pickMode = (m: HomeMode) => {
    setMode(m)
    writeLocal(HOME_MODE_KEY, m)
  }

  // 隐藏了的项目不出现在「最近会话」里，项目卡片收在最后、点开才摆出来
  const shown = projects.filter((p) => !p.hidden)
  const hidden = projects.filter((p) => p.hidden)
  const recent = useRecentSessions(shown, loaded)
  // 和侧栏一个顺序：等你处理的、在跑的、做完的、空闲的（lib/chat-order.ts）
  const chats = useChatOrder(tmux.filter(isAgent))
  const groups = useChatGroups(chats)
  const terms = tmux.filter((t) => !isAgent(t))
  const waitingTasks = activeTasks.filter(isTaskWaiting)
  const shownWorkflowTasks = wfFilter === 'active' ? activeTasks : wfFilter === 'archived' ? archivedTasks : tasks

  return (
    <>
      <PageHeader title="remote-claude" subtitle={`${name || 'VPS'} 上的 ${agents.map((a) => (a === 'claude' ? 'Claude Code' : agentLabel[a])).join(' / ')}`}>
        <div className="hidden items-center rounded-lg border bg-muted/40 p-0.5 text-xs sm:inline-flex">
          {(
            [
              ['board', '看板总览', KanbanIcon],
              ['canvas', '无边画布', NetworkIcon],
              ['chats', '最近对话', MessageSquareIcon],
            ] as const
          ).map(([m, label, Icon]) => (
            <button
              key={m}
              type="button"
              onClick={() => pickMode(m)}
              className={cn(
                'inline-flex items-center gap-1 rounded-md px-2.5 py-1 transition-colors',
                mode === m ? 'bg-background font-medium text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground',
              )}
            >
              <Icon className="size-3.5" />
              <span>{label}</span>
            </button>
          ))}
        </div>
        <Button variant="outline" size="sm" onClick={() => setCreateOpen(true)}>
          <LayersIcon className="size-3.5" />
          <span className="hidden @xl/header:inline">新建任务</span>
        </Button>
        {/* 侧栏开着时顶上已经有「新对话」了，这里只在侧栏收起（手机、桌面折叠）时补一个 */}
        {!sidebarShown && (
          <Button variant="cta" size="sm" asChild>
            <a href={href.newSession()}>
              <PlusIcon /> 新对话
            </a>
          </Button>
        )}
      </PageHeader>
      <WorkflowCreateDialog open={createOpen} onOpenChange={setCreateOpen} />

      {/* 手机端模式切换栏 */}
      <div className="flex shrink-0 items-center gap-1 border-b bg-muted/25 px-3 py-1.5 sm:hidden">
        {(
          [
            ['board', '看板总览'],
            ['canvas', '无边画布'],
            ['chats', '最近对话'],
          ] as const
        ).map(([m, label]) => (
          <button
            key={m}
            type="button"
            onClick={() => pickMode(m)}
            className={cn(
              'flex-1 rounded-lg py-1.5 text-xs font-medium transition-colors',
              mode === m ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground',
            )}
          >
            {label}
          </button>
        ))}
      </div>

      {mode === 'canvas' ? (
        <div className="min-h-0 flex-1 overflow-hidden">
          <Suspense
            fallback={
              <div className="flex h-full items-center justify-center text-xs text-muted-foreground">
                <Loader2Icon className="mr-2 size-4 animate-spin" />
                加载无边画布…
              </div>
            }
          >
            <WorkflowOverviewCanvas tasks={activeTasks} />
          </Suspense>
        </div>
      ) : (
        <div className="min-h-0 flex-1 overflow-y-auto">
          <div className="mx-auto max-w-5xl space-y-10 p-4 md:p-8">
            {mode === 'board' && waitingTasks.length > 0 && (
              <section className="rounded-xl border border-(--rc-waiting)/45 bg-(--rc-waiting)/[0.04] p-3.5">
                <div className="mb-2 flex items-center gap-1.5 text-xs font-medium text-(--rc-waiting) tabular-nums">
                  <AlertCircleIcon className="size-3.5" />
                  <span>待我处理的编排任务（{waitingTasks.length}）</span>
                </div>
                <div className="flex flex-wrap gap-2">
                  {waitingTasks.map((t) => (
                    <a
                      key={t.id}
                      href={href.workflow(t.id)}
                      className="inline-flex max-w-full items-center gap-2 rounded-lg border border-(--rc-waiting)/35 bg-card px-3 py-1.5 text-xs transition-colors hover:border-(--rc-waiting)"
                    >
                      <span className="truncate font-medium text-foreground">{t.title}</span>
                      <span className="shrink-0 text-muted-foreground">{projectName(t.project)}</span>
                      <span className="shrink-0 font-medium text-(--rc-waiting)">{TASK_STATUS_LABEL[t.status] ?? t.status}</span>
                    </a>
                  ))}
                </div>
              </section>
            )}

            {mode === 'board' && (
              <section className="space-y-3.5">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex flex-wrap items-center gap-2.5">
                    <h2 className="text-sm font-medium text-muted-foreground tabular-nums">
                      多角色编排任务{shownWorkflowTasks.length > 0 ? ` · ${shownWorkflowTasks.length}` : ''}
                    </h2>
                    {(archivedTasks.length > 0 || wfFilter !== 'active') && (
                      <div className="relative isolate inline-flex rounded-lg bg-muted p-0.5">
                        <Glide selector='[aria-pressed="true"]' className="bg-background shadow-xs" />
                        {(
                          [
                            ['active', '活跃', activeTasks.length],
                            ['archived', '已归档', archivedTasks.length],
                            ['all', '全部', tasks.length],
                          ] as const
                        ).map(([f, label, n]) => (
                          <button
                            key={f}
                            type="button"
                            aria-pressed={wfFilter === f}
                            onClick={() => setWfFilter(f)}
                            className={cn(
                              'rounded-md px-2.5 py-1 text-xs text-muted-foreground transition-colors hover:text-foreground',
                              wfFilter === f && 'font-medium text-foreground',
                            )}
                          >
                            {label}
                            <span className="ml-1 tabular-nums opacity-60">{n}</span>
                          </button>
                        ))}
                      </div>
                    )}
                  </div>
                  <div className="flex items-center gap-1.5">
                    <Button variant="ghost" size="xs" asChild className="text-muted-foreground">
                      <a href={href.settings('workflows')}>
                        <Settings2Icon className="size-3.5" /> 角色预设
                      </a>
                    </Button>
                    <Button variant="outline" size="xs" onClick={() => setCreateOpen(true)}>
                      <PlusIcon className="size-3.5" /> 新建任务
                    </Button>
                  </div>
                </div>
                {shownWorkflowTasks.length === 0 ? (
                  wfFilter === 'archived' ? (
                    <p className="text-xs text-muted-foreground">没有已归档的编排任务。</p>
                  ) : (
                    <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-dashed bg-muted/20 px-4 py-4 text-xs text-muted-foreground">
                      <span>暂无多角色编排任务。点击「新建任务」让产品经理、架构师、程序员与多方审查员协同交付。</span>
                      <Button size="xs" variant="outline" onClick={() => setCreateOpen(true)}>
                        <LayersIcon className="size-3.5" /> 启动首个任务
                      </Button>
                    </div>
                  )
                ) : (
                  <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
                    {shownWorkflowTasks.map((t) => (
                      <WorkflowTaskCard key={t.id} task={t} onChanged={() => void refreshWorkflows()} />
                    ))}
                  </div>
                )}
              </section>
            )}

            {/* 一台机器一组，和侧栏一样节点在上、主机在下（components/machines.tsx）；别的机器上的点了换到那台去 */}
            {groups
              .filter((g) => g.chats.length > 0)
              .map((g) => (
                <ChatSection key={g.key} title={g.title} chats={g.chats} host={g.host} />
              ))}

            {recent === undefined && (
              <Section title="最近会话" list>
                {[0, 1, 2].map((i) => (
                  <Skeleton key={i} className="h-17 rounded-none" />
                ))}
              </Section>
            )}
            {!!recent?.length && (
              <Section title="最近会话" list>
                {recent.map((s) => {
                  return (
                    <a
                      key={`${s.project}/${s.id}`}
                      href={s.tmux && s.status ? href.running(s.tmux, s.agent) : href.session(s.project, s.id, agentOf(s.agent))}
                      className="flex items-center gap-3 px-4 py-3.5 transition-colors duration-200 hover:bg-muted/50 hover:duration-75 md:px-5"
                    >
                      {s.status && <StatusDot status={s.status} agent={agentOf(s.agent)} />}
                      <div className="min-w-0 flex-1">
                        <div className="flex items-center gap-1.5 text-sm">
                          <AgentBadge agent={s.agent} />
                          <span className="truncate">{s.title || <span className="text-muted-foreground">（无标题）</span>}</span>
                        </div>
                        <div className="mt-1 flex items-center gap-2 text-xs text-muted-foreground">
                          <span className="truncate">{projectName(s.project)}</span>
                          <span className="shrink-0">{timeAgo(s.mtime)}</span>
                          {s.status && <span className={cn('shrink-0 font-medium text-foreground', statusText[s.status])}>{statusLabel[s.status]}</span>}
                        </div>
                      </div>
                    </a>
                  )
                })}
              </Section>
            )}

            {mode === 'board' && terms.length > 0 && (
              <Section title="终端 · tmux">
                {terms.map((t) => (
                  <TmuxCard key={t.name} t={t} />
                ))}
              </Section>
            )}

            {mode === 'board' && (
              <Section title="项目">
                {!loaded && [0, 1, 2].map((i) => <Skeleton key={i} className="h-28 rounded-xl" />)}
                {loaded && projects.length === 0 && <p className="text-sm text-muted-foreground">没有找到项目。检查 RCWEB_ROOT / RCWEB_PROJECTS。</p>}
                {loaded && projects.length > 0 && shown.length === 0 && !showHidden && (
                  <p className="text-sm text-muted-foreground">项目都隐藏了。</p>
                )}
                {shown.map((p) => (
                  <ProjectCard key={p.name} p={p} />
                ))}
                {hidden.length > 0 && (
                  <button
                    type="button"
                    aria-expanded={showHidden}
                    onClick={() => setShowHidden(!showHidden)}
                    className="col-span-full -ml-2 flex items-center gap-2 justify-self-start rounded-md px-2 py-1.5 text-sm text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
                  >
                    <EyeOffIcon className="size-4" />
                    已隐藏 {hidden.length} 个项目
                    <ChevronDownIcon className={cn('size-4 transition-transform', showHidden && 'rotate-180')} />
                  </button>
                )}
                {showHidden && hidden.map((p) => <ProjectCard key={p.name} p={p} />)}
              </Section>
            )}
          </div>
        </div>
      )}
    </>
  )
}

// 一组对话的卡片，交进来时已经按状态排好了；顺序变了，挪了位置的那几张滑过去（hooks/use-reorder-slide.ts）
function ChatSection({ title, chats, host }: { title: string; chats: TmuxSession[]; host?: string }) {
  const ref = useReorderSlide<HTMLDivElement>(chats.map((t) => t.name).join('\n'))
  return (
    <Section title={title} ref={ref}>
      {chats.map((t) => (
        <TmuxCard key={t.name} t={t} host={host} />
      ))}
    </Section>
  )
}

// 一个 tmux 会话的卡片（和侧栏里的那一行是同一套信息）：整张卡片点进去，右上角的 … 里结束 / 删除 / 关闭。
// host：别的机器上的，只是个过去的入口，没有那个菜单
function TmuxCard({ t, host }: { t: TmuxSession; host?: string }) {
  const { closeChat, closeTerminal } = useData()
  const agent = isAgent(t)
  // 开着 … 菜单：对话先别自己换顺序，关了再排
  const [menu, setMenu] = useState(false)
  useHoldOrder(agent && menu)
  const to = host === undefined ? href : hrefOn(host)
  // 对话多久没用了按 used 算（lastActive 带着输出，claude 的状态栏一直在刷新）；停着没人用的写上什么时候自动归档（../../../chat_archive.go）
  const quiet = t.status !== 'running' && quietFor(agent ? (t.used ?? t.lastActive) : t.lastActive)
  // 休眠（../../../chat_sleep.go）比归档早到，先写它；睡着了的名称后面挂一弯月亮
  const line = agent
    ? [
        t.doing,
        placeOf(t),
        quiet,
        t.sleepAt && `${timeUntil(t.sleepAt)}休眠`,
        t.archiveAt && `${timeUntil(t.archiveAt)}自动归档`,
      ]
    : [t.command, timeAgo(t.lastActive ?? 0), t.expiresAt && `${timeUntil(t.expiresAt)}自动关闭`, t.path]
  const status = t.status && chatStatus(t.status, t.asleep)
  const health = healthSummary(t.health)
  return (
    <Card size="sm" className="relative transition-colors duration-200 hover:bg-muted/50 hover:duration-75">
      <CardHeader>
        {/* min-w-0：标题长了自己截断，别把右上角的菜单挤出卡片 */}
        <CardTitle className="flex min-w-0 items-center gap-2">
          {t.status ? <StatusDot status={t.status} agent={agentOf(t.agent)} /> : <ActivityDot at={t.lastActive} />}
          {/* 链接撑满整张卡片；右上角的菜单叠在它上面 */}
          <a href={t.chat ? to.chat(t.name) : to.term(t.name, { mode: 'attach' })} className="truncate after:absolute after:inset-0">
            {agent ? t.title || (t.chat ? '新对话' : t.name) : t.name}
          </a>
          <AgentBadge agent={t.agent} />
          <HealthMark health={t.health} className="relative z-10" />
          {!!t.asleep && <AsleepMark className="relative z-10" />}
        </CardTitle>
        <CardDescription className="min-w-0 truncate">
          {status && (
            <>
              <span className={cn(status.className && 'font-medium', status.className)}>{status.label}</span> ·{' '}
            </>
          )}
          {line.filter(Boolean).join(' · ')}
          {/* codex / grok：模型、上下文和限额用了多少；出了问题把原因写出来 */}
          {(health || t.health?.notes?.length) && (
            <span className="mt-0.5 block truncate text-xs">
              {health}
              {t.health?.notes?.[0] && <span className={t.health.level === 'error' ? 'text-(--rc-error)' : 'text-(--rc-waiting)'}> · {t.health.notes[0]}</span>}
            </span>
          )}
        </CardDescription>
        <CardAction className="relative z-10 -mt-1 -mr-1.5 flex items-center gap-1">
          {t.attached > 0 && <Badge variant="secondary">{t.attached} 处连着</Badge>}
          <DropdownMenu onOpenChange={setMenu}>
            <DropdownMenuTrigger asChild>
              <Button
                variant="ghost"
                size="icon-sm"
                aria-label={agent ? '对话操作' : '终端操作'}
                className={cn('text-muted-foreground', host !== undefined && 'hidden')}
              >
                <EllipsisIcon />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              {t.chat ? (
                <>
                  <DropdownMenuItem onClick={() => closeChat(t)}>
                    <XIcon /> 结束对话
                  </DropdownMenuItem>
                  {t.sessionId && (
                    <DropdownMenuItem onClick={() => closeChat(t, 'archive')}>
                      <ArchiveIcon /> 归档对话
                    </DropdownMenuItem>
                  )}
                  <DropdownMenuItem variant="destructive" onClick={() => closeChat(t, 'delete')}>
                    <Trash2Icon /> 删除对话
                  </DropdownMenuItem>
                </>
              ) : (
                <DropdownMenuItem variant="destructive" onClick={() => closeTerminal(t)}>
                  <XIcon /> 关闭终端
                </DropdownMenuItem>
              )}
            </DropdownMenuContent>
          </DropdownMenu>
        </CardAction>
      </CardHeader>
    </Card>
  )
}

function ProjectCard({ p }: { p: Project }) {
  const { hideProject, renameProject } = useData()
  const renaming = useRenaming()
  return (
    <Card size="sm" className={cn(p.hidden && 'bg-card/50')}>
      <CardHeader>
        <CardTitle className={cn('flex items-center gap-2', p.hidden && 'text-muted-foreground')}>
          <FolderIcon className="size-4 shrink-0 text-muted-foreground" />
          {renaming.editing ? (
            <TitleInput
              value={projectLabel(p)}
              project={p.name}
              onSave={(title) => void renameProject(p.name, title)}
              onClose={() => renaming.setEditing(false)}
            />
          ) : (
            <a href={href.project(p.name)} className="truncate hover:underline" title={p.title && p.path}>
              {projectLabel(p)}
            </a>
          )}
        </CardTitle>
        <CardDescription>{p.exists ? `${p.sessions} 个会话${p.lastActive ? ` · ${timeAgo(p.lastActive)}` : ''}` : '目录不存在'}</CardDescription>
        <CardAction className="-mt-1 -mr-1.5">
          {p.hidden ? (
            <Button variant="ghost" size="sm" onClick={() => hideProject(p.name, false)}>
              <EyeIcon /> 取消隐藏
            </Button>
          ) : (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button variant="ghost" size="icon-sm" aria-label="项目操作" className="text-muted-foreground">
                  <EllipsisIcon />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" onCloseAutoFocus={renaming.onMenuClosed}>
                <DropdownMenuItem onClick={renaming.fromMenu}>
                  <PencilIcon /> 重命名
                </DropdownMenuItem>
                <DropdownMenuItem onClick={() => hideProject(p.name, true)}>
                  <EyeOffIcon /> 隐藏项目
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          )}
        </CardAction>
      </CardHeader>
      <div className="flex flex-wrap gap-2 px-4">
        <Button variant="outline" size="sm" asChild>
          <a href={href.project(p.name)}>会话记录</a>
        </Button>
        <Button variant="outline" size="sm" disabled={!p.exists} asChild={p.exists}>
          {p.exists ? <a href={href.newSession(p.name)}>新对话</a> : <span>新对话</span>}
        </Button>
        <Button variant="outline" size="sm" disabled={!p.exists} asChild={p.exists}>
          {p.exists ? <a href={href.term(termName(p.path), { project: p.name, mode: 'claude' })}>终端</a> : <span>终端</span>}
        </Button>
      </div>
    </Card>
  )
}

function Section({ title, list, ref, children }: { title: string; list?: boolean; ref?: React.Ref<HTMLDivElement>; children: React.ReactNode }) {
  return (
    <section className="space-y-3.5">
      <h2 className="text-sm font-medium text-muted-foreground">{title}</h2>
      <div ref={ref} className={list ? 'divide-y overflow-hidden rounded-xl border bg-card' : 'grid gap-4 sm:grid-cols-2 lg:grid-cols-3'}>
        {children}
      </div>
    </section>
  )
}

const RECENT = 8

// 每个项目各取最近 8 个再合起来排。只在某个项目的 lastActive 变了时重拉，不跟着每 10 秒的刷新一起打一遍
// 上次拿到的先摆着（lib/cache.ts，每台机器各一份）：打开首页、换机器时不用先看一遍骨架
function useRecentSessions(projects: Project[], loaded: boolean) {
  const [recent, setRecent] = useState(() => readLocal<(SessionInfo & { project: string })[]>('recent'))
  const key = projects
    .filter((p) => p.exists && p.sessions > 0)
    .map((p) => `${p.name}\n${p.lastActive}`)
    .join('\n\n')

  useEffect(() => {
    if (!loaded) return
    const names = key ? key.split('\n\n').map((k) => k.split('\n')[0]) : []
    let stale = false
    Promise.allSettled(
      names.map((p) =>
        api<SessionInfo[]>(`/api/sessions?project=${encodeURIComponent(p)}&limit=${RECENT}&filter=active`).then((l) => l.map((s) => ({ ...s, project: p }))),
      ),
    ).then((got) => {
      if (stale) return
      const all = got.flatMap((r) => (r.status === 'fulfilled' ? r.value : []))
      const next = all.sort((a, b) => b.mtime - a.mtime).slice(0, RECENT)
      setRecent(next)
      // 一个都没问到（服务器连不上）不算数，别把缓存的冲成空的
      if (got.some((r) => r.status === 'fulfilled') || !names.length) writeLocal('recent', next)
    })
    return () => {
      stale = true
    }
  }, [key, loaded])

  return recent
}
