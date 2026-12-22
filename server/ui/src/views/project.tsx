import { lazy, Suspense, useCallback, useEffect, useRef, useState } from 'react'
import {
  ArchiveIcon,
  ArchiveRestoreIcon,
  ChevronDownIcon,
  EllipsisIcon,
  EllipsisVerticalIcon,
  EyeIcon,
  EyeOffIcon,
  GitBranchIcon,
  KanbanIcon,
  LayersIcon,
  Loader2Icon,
  NetworkIcon,
  PencilIcon,
  PlusIcon,
  SquareTerminalIcon,
  Trash2Icon,
} from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Skeleton } from '@/components/ui/skeleton'
import { AgentBadge } from '@/components/agent-badge'
import { NotFound } from '@/components/not-found'
import { Glide } from '@/components/glide'
import { GitBar } from '@/components/git-status'
import { PageHeader } from '@/components/page-header'
import { StartComposer } from '@/components/start-composer'
import { StatusDot, statusLabel } from '@/components/state-dot'
import { WorkflowCreateDialog } from '@/components/workflow-create-dialog'
import { WorkflowTaskCard } from '@/components/workflow-task-card'
import { useRenaming } from '@/components/title-input'
import { useData } from '@/hooks/use-data'
import { useWorkflowList } from '@/hooks/use-workflows'
import { AGENTS, agentLabel, agentOf, type Agent } from '@/lib/agents'
import { api, projectLabel, type SessionInfo } from '@/lib/api'
import { timeAgo } from '@/lib/format'
import { href, termName } from '@/lib/route'
import { statusText } from '@/lib/palette'
import { readLocal, writeLocal } from '@/lib/cache'
import { cn } from '@/lib/utils'

type Filter = 'active' | 'archived' | 'all'
type ProjectViewMode = 'detail' | 'canvas'

const WorkflowOverviewCanvas = lazy(() =>
  import('@/components/workflow-canvas').then((m) => ({ default: m.WorkflowOverviewCanvas })),
)

export function ProjectView({ project }: { project: string }) {
  const { projects, agents, loaded, archiveSession, deleteSession, hideProject, renameProject } = useData()
  const renaming = useRenaming()
  const { tasks: workflowTasks, activeTasks: activeWorkflowTasks, archivedTasks: archivedWorkflowTasks, refresh: refreshWorkflows } = useWorkflowList(project)
  const p = projects.find((x) => x.name === project)
  const [viewMode, setViewMode] = useState<ProjectViewMode>('detail')
  const [createOpen, setCreateOpen] = useState(false)
  const [filter, setFilter] = useState<Filter>('active')
  const [wfFilter, setWfFilter] = useState<Filter>('active')
  const [only, setOnly] = useState<Agent | 'all'>('all')
  const [sessions, setSessions] = useState<SessionInfo[] | null>(null)
  const [error, setError] = useState('')

  // 上次拿到的列表先摆出来（lib/cache.ts），服务器的到了再换上；连不上但有缓存就不报错
  const load = useCallback(() => {
    setError('')
    const key = `sessions.${project}.${filter}`
    const cached = readLocal<SessionInfo[]>(key)
    if (cached) setSessions((cur) => cur ?? cached)
    api<SessionInfo[]>(`/api/sessions?project=${encodeURIComponent(project)}&limit=500&filter=${filter}`)
      .then((list) => {
        setSessions(list)
        writeLocal(key, list.slice(0, 200))
      })
      .catch((e) => !cached && setError(e.message))
  }, [project, filter])

  useEffect(() => {
    setSessions(null)
    load()
  }, [load])

  // 归档后点了「撤销」、或者别处删了会话，项目的计数会变：跟着重拉一次（不清空，免得闪骨架）
  const counts = p ? `${p.sessions}/${p.archived}` : ''
  const lastCounts = useRef(counts)
  useEffect(() => {
    const prev = lastCounts.current
    lastCounts.current = counts
    if (prev && counts && prev !== counts) load()
  }, [counts, load])

  const filters: [Filter, string, number | undefined][] = [
    ['active', '活跃', p?.sessions],
    ['archived', '已归档', p?.archived],
    ['all', '全部', p ? p.sessions + p.archived : undefined],
  ]
  // 这个项目里有不止一种 CLI 的会话时，才给按 CLI 筛的开关
  const used = AGENTS.filter((a) => p?.agents?.[a])
  const shown = sessions?.filter((s) => only === 'all' || agentOf(s.agent) === only)

  const shownWorkflowTasks = wfFilter === 'active' ? activeWorkflowTasks : wfFilter === 'archived' ? archivedWorkflowTasks : workflowTasks

  return (
    <>
      <PageHeader
        title={p ? projectLabel(p) : project}
        subtitle={p && [p.hidden && '已隐藏', p.path].filter(Boolean).join(' · ')}
        rename={p && { value: projectLabel(p), project, ...renaming, onSave: (title) => void renameProject(project, title) }}
      >
        {(activeWorkflowTasks.length > 0 || viewMode === 'canvas') && (
          <div className="inline-flex items-center rounded-lg border bg-muted/40 p-0.5 text-xs">
            {(
              [
                ['detail', '项目详情', KanbanIcon],
                ['canvas', '无边画布', NetworkIcon],
              ] as const
            ).map(([m, label, Icon]) => (
              <button
                key={m}
                type="button"
                onClick={() => setViewMode(m)}
                className={cn(
                  'inline-flex items-center gap-1 rounded-md px-2 py-1 transition-colors',
                  viewMode === m ? 'bg-background font-medium text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground',
                )}
              >
                <Icon className="size-3.5" />
                <span className="hidden @xl/header:inline">{label}</span>
              </button>
            ))}
          </div>
        )}
        {/* 新对话：每次新开一个 tmux 会话（claude 是网页对话）；「终端」接回这个项目共用的那个（和 Mac 上 scc 是同一个） */}
        {p?.exists && (
          <Button variant="outline" size="sm" onClick={() => setCreateOpen(true)}>
            <LayersIcon /> <span className="hidden @2xl/header:inline">新建任务</span>
          </Button>
        )}
        {p?.exists && (
          <Button variant="cta" size="sm" asChild>
            <a href={href.newSession(project)}>
              <PlusIcon /> <span className="hidden @2xl/header:inline">新对话</span>
            </a>
          </Button>
        )}
        {p?.exists && agents.length > 1 ? (
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button size="sm" variant="outline">
                <SquareTerminalIcon /> <span className="hidden @2xl/header:inline">终端</span>
                <ChevronDownIcon />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              {agents.map((a) => (
                <DropdownMenuItem key={a} asChild>
                  <a href={href.term(termName(p.path, undefined, a), { project, mode: a })}>在终端里跑 {agentLabel[a]}</a>
                </DropdownMenuItem>
              ))}
            </DropdownMenuContent>
          </DropdownMenu>
        ) : (
          // 还没加载到、或者根本没有这个项目时不给按钮；项目在但目录没了才显示成灰的
          p && (
            <Button size="sm" variant="outline" disabled={!p?.exists} asChild={!!p?.exists}>
              {p?.exists ? (
                <a href={href.term(termName(p.path), { project, mode: 'claude' })}>
                  <SquareTerminalIcon /> <span className="hidden @2xl/header:inline">终端</span>
                </a>
              ) : (
                <span>终端</span>
              )}
            </Button>
          )
        )}
        {p && (
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon-sm" aria-label="项目操作">
                <EllipsisVerticalIcon />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" onCloseAutoFocus={renaming.onMenuClosed}>
              <DropdownMenuItem onClick={renaming.fromMenu}>
                <PencilIcon /> 重命名
              </DropdownMenuItem>
              <DropdownMenuItem onClick={() => hideProject(project, !p.hidden)}>
                {p.hidden ? <EyeIcon /> : <EyeOffIcon />}
                {p.hidden ? '取消隐藏' : '隐藏项目'}
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        )}
      </PageHeader>
      <WorkflowCreateDialog open={createOpen} onOpenChange={setCreateOpen} defaultProject={project} />
      {loaded && !p ? (
        <NotFound
          title={`找不到项目「${project}」`}
          actions={
            <Button asChild>
              <a href={href.home()}>回首页</a>
            </Button>
          }
        >
          它可能不在 RCWEB_ROOT 下，或者目录被改名、删掉了。
        </NotFound>
      ) : viewMode === 'canvas' ? (
        <div className="min-h-0 flex-1 overflow-hidden">
          <Suspense
            fallback={
              <div className="flex h-full items-center justify-center text-xs text-muted-foreground">
                <Loader2Icon className="mr-2 size-4 animate-spin" />
                加载无边画布…
              </div>
            }
          >
            <WorkflowOverviewCanvas project={project} tasks={activeWorkflowTasks} />
          </Suspense>
        </div>
      ) : (
        <div className="min-h-0 flex-1 overflow-y-auto">
          <div className="mx-auto max-w-3xl p-4 md:p-8">
            {/* 代码在机器之间靠 git 走：这台上的这份和远端差多少 */}
            {p?.exists && <GitBar project={project} className="mb-5" />}
            {workflowTasks.length > 0 && (
              <section className="mb-6 space-y-2.5">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex flex-wrap items-center gap-2.5">
                    <h2 className="text-sm font-medium text-muted-foreground tabular-nums">
                      多角色编排任务 · {shownWorkflowTasks.length}
                    </h2>
                    {(archivedWorkflowTasks.length > 0 || wfFilter !== 'active') && (
                      <div className="relative isolate inline-flex rounded-lg bg-muted p-0.5">
                        <Glide selector='[aria-pressed="true"]' className="bg-background shadow-xs" />
                        {(
                          [
                            ['active', '活跃', activeWorkflowTasks.length],
                            ['archived', '已归档', archivedWorkflowTasks.length],
                            ['all', '全部', workflowTasks.length],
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
                  <Button variant="ghost" size="xs" onClick={() => setCreateOpen(true)}>
                    <PlusIcon className="size-3.5" /> 新建任务
                  </Button>
                </div>
                {shownWorkflowTasks.length === 0 ? (
                  <p className="text-xs text-muted-foreground">
                    {wfFilter === 'archived' ? '没有已归档的编排任务。' : '没有活跃的编排任务。'}
                  </p>
                ) : (
                  <div className="grid gap-3 sm:grid-cols-2">
                    {shownWorkflowTasks.map((t) => (
                      <WorkflowTaskCard key={t.id} task={t} showProject={false} onChanged={() => void refreshWorkflows()} />
                    ))}
                  </div>
                )}
              </section>
            )}
            <div className="relative isolate mb-5 inline-flex rounded-xl bg-muted p-1">
              {/* 选中的那格底下垫的底，换一格时滑过去 */}
              <Glide selector='[aria-pressed="true"]' className="bg-background shadow-xs" />
              {filters.map(([f, label, n]) => (
                <button
                  key={f}
                  aria-pressed={filter === f}
                  onClick={() => setFilter(f)}
                  className={cn(
                    'rounded-lg px-3.5 py-1.5 text-sm text-muted-foreground transition-colors hover:text-foreground',
                    filter === f && 'font-medium text-foreground',
                  )}
                >
                  {label}
                  {n !== undefined && <span className="ml-1.5 text-xs tabular-nums opacity-60">{n}</span>}
                </button>
              ))}
            </div>
            {used.length > 1 && (
              <div className="relative isolate mb-5 ml-2 inline-flex rounded-xl bg-muted p-1">
                <Glide selector='[aria-pressed="true"]' className="bg-background shadow-xs" />
                {(['all', ...used] as const).map((a) => (
                  <button
                    key={a}
                    aria-pressed={only === a}
                    onClick={() => setOnly(a)}
                    className={cn('rounded-lg px-3.5 py-1.5 text-sm text-muted-foreground transition-colors hover:text-foreground', only === a && 'font-medium text-foreground')}
                  >
                    {a === 'all' ? '全部' : agentLabel[a]}
                    {a !== 'all' && <span className="ml-1.5 text-xs tabular-nums opacity-60">{p?.agents?.[a]}</span>}
                  </button>
                ))}
              </div>
            )}

            {error && <p className="text-sm text-destructive">{error}</p>}
            {!sessions && !error && (
              <div className="space-y-2">
                {[0, 1, 2, 3].map((i) => (
                  <Skeleton key={i} className="h-16 rounded-lg" />
                ))}
              </div>
            )}
            {shown?.length === 0 && (
              <p className="text-sm text-muted-foreground">{filter === 'archived' ? '没有归档的会话。' : '这里还没有会话记录。'}</p>
            )}
            {!!shown?.length && (
              <div className="divide-y rounded-xl border bg-card">
                {shown.map((s) => {
                  return (
                    <div key={s.id} className="group flex items-center gap-2 pr-3 transition-colors duration-200 hover:duration-75 first:rounded-t-xl last:rounded-b-xl hover:bg-muted/50">
                      <a
                        href={s.tmux && s.status ? href.running(s.tmux, s.agent) : href.session(project, s.id, agentOf(s.agent))}
                        title={`会话 ${s.id}`}
                        className="flex min-w-0 flex-1 items-center gap-3 py-3.5 pl-4 md:pl-5"
                      >
                        {s.status && <StatusDot status={s.status} agent={agentOf(s.agent)} />}
                        <div className="min-w-0 flex-1">
                          <div className={cn('flex items-center gap-1.5 text-sm', s.archived && 'text-muted-foreground')}>
                            <AgentBadge agent={s.agent} />
                            <span className="truncate">{s.title || <span className="text-muted-foreground">（无标题）</span>}</span>
                          </div>
                          <div className="mt-1 flex items-center gap-2 text-xs text-muted-foreground">
                            <span>{timeAgo(s.mtime)}</span>
                            {s.status && <span className={cn('font-medium text-foreground', statusText[s.status])}>{statusLabel[s.status]}</span>}
                          </div>
                        </div>
                        {s.worktree && (
                          <Badge variant="outline" className="gap-1">
                            <GitBranchIcon /> {s.worktree}
                          </Badge>
                        )}
                        {s.archived && <Badge variant="secondary">已归档</Badge>}
                      </a>
                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <Button variant="ghost" size="icon-sm" aria-label="会话操作" className="opacity-60 group-hover:opacity-100 aria-expanded:opacity-100">
                            <EllipsisIcon />
                          </Button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end">
                          <DropdownMenuItem onClick={() => archiveSession(project, s, !s.archived).then(load)}>
                            {s.archived ? <ArchiveRestoreIcon /> : <ArchiveIcon />}
                            {s.archived ? '取消归档' : '归档'}
                          </DropdownMenuItem>
                          <DropdownMenuItem variant="destructive" onClick={() => deleteSession(project, s).then((ok) => ok && load())}>
                            <Trash2Icon /> 删除
                          </DropdownMenuItem>
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </div>
                  )
                })}
              </div>
            )}
          </div>
        </div>
      )}
      {p?.exists && viewMode !== 'canvas' && <StartComposer project={project} placeholder="在这个项目里开个新对话（/ 看命令）" />}
    </>
  )
}
