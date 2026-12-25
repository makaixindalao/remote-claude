import { lazy, memo, Suspense, useCallback, useEffect, useMemo, useRef, useState, type CSSProperties, type KeyboardEvent } from 'react'
import {
  AlertCircleIcon,
  ArchiveIcon,
  ArchiveRestoreIcon,
  ArrowLeftIcon,
  BotIcon,
  CheckCircle2Icon,
  CheckIcon,
  ChevronRightIcon,
  CircleDotIcon,
  Code2Icon,
  CpuIcon,
  EllipsisVerticalIcon,
  FastForwardIcon,
  FileTextIcon,
  FolderIcon,
  GitBranchIcon,
  GitMergeIcon,
  HandIcon,
  KanbanIcon,
  ListIcon,
  Loader2Icon,
  MessageSquareTextIcon,
  NetworkIcon,
  PauseIcon,
  PlayIcon,
  RefreshCwIcon,
  RotateCcwIcon,
  SearchIcon,
  SearchCheckIcon,
  SendIcon,
  ShieldAlertIcon,
  ShieldCheckIcon,
  ShieldIcon,
  SquareIcon,
  TerminalIcon,
  TestTube2Icon,
  Trash2Icon,
  WrenchIcon,
  UsersRoundIcon,
  XIcon,
} from 'lucide-react'
import { toast } from 'sonner'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Textarea } from '@/components/ui/textarea'
import { AgentBadge } from '@/components/agent-badge'
import { confirm } from '@/components/confirm'
import { Markdown } from '@/components/markdown'
import { NotFound } from '@/components/not-found'
import { PageHeader } from '@/components/page-header'
import { DrawnSpark, Spark } from '@/components/spark'
import { parseWorkflowTool, toolGroupLabel, toolIcon } from '@/components/tool-view'
import { ViewMenuItems, ViewToggles } from '@/components/view-toggles'
import { WorkflowCommitDiff } from '@/components/workflow-commit-diff'
import { WorkflowGuardianPanel } from '@/components/workflow-guardian-panel'
import { WorkflowRolesDialog } from '@/components/workflow-roles-dialog'
import { useData } from '@/hooks/use-data'
import { archiveWorkflowTask, deleteWorkflowTask, useWorkflowTask } from '@/hooks/use-workflows'
import { useIsMobile } from '@/hooks/use-mobile'
import { agentLabel, type Agent } from '@/lib/agents'
import { readLocal, writeLocal } from '@/lib/cache'
import { timeAgo } from '@/lib/format'
import { agentColor, toolColor } from '@/lib/palette'
import { usePane, usePanes } from '@/lib/panes'
import { href, navigate } from '@/lib/route'
import { cn } from '@/lib/utils'
import { useView, type ToolMode } from '@/lib/view'
import {
  ARCH_STEPS,
  taskStatusLabel,
  UNIT_STATUS_LABEL,
  WRAP_UP_PLAN_PROMPT,
  archStepIndex,
  canReplanTask,
  channelStartedAtOf,
  countOpenBlockingIssues,
  PM_CONTINUE_PROMPT,
  extractLatestPMSpecCandidate,
  formatElapsedCompact,
  formatHeartbeat,
  isTaskArchived,
  isUnitActive,
  isUnitBlocked,
  permissionChannel,
  preferredChannelForTask,
  unitMicroSteps,
  workflowApi,
  type WorkflowArtifact,
  type WorkflowMsg,
  type WorkflowPermissionReq,
  type WorkflowSubagent,
  type WorkflowTask,
  type WorkflowUnit,
} from '@/lib/workflow'

const WorkflowTaskDAGCanvas = lazy(() =>
  import('@/components/workflow-canvas').then((m) => ({ default: m.WorkflowTaskDAGCanvas })),
)

type InspectorTab = 'chat' | 'diff' | 'review' | 'test' | 'artifacts'
type BoardView = 'lanes' | 'list' | 'dag'
type UnitFilter = 'all' | 'waiting' | 'active' | 'reviewing' | 'done'
type MobilePane = 'chat' | 'board' | 'waiting'

const SPLIT_KEY = 'rcweb.wf.splitPct'

export function WorkflowView({ id, initialUnit }: { id: string; initialUnit?: string }) {
  const { projectName } = useData()
  const { task, setTask, conn, error, refresh } = useWorkflowTask(id)
  const isMobile = useIsMobile()
  const pane = usePane()
  const panes = usePanes()
  const navTick = panes.navTick?.[pane.id] ?? 0
  const compact = isMobile || pane.compact

  const [channel, setChannel] = useState<string>('pm')
  const [lastUnitId, setLastUnitId] = useState<string>('')
  const [tab, setTab] = useState<InspectorTab>('chat')
  const [boardView, setBoardView] = useState<BoardView>('lanes')
  const [unitFilter, setUnitFilter] = useState<UnitFilter>('all')
  const [search, setSearch] = useState('')
  const [mobilePane, setMobilePane] = useState<MobilePane>('chat')
  const [wrappingUp, setWrappingUp] = useState(false)
  const [rolesOpen, setRolesOpen] = useState(false)
  const initTaskIdRef = useRef<string>('')
  const prevInitialUnitRef = useRef<string | undefined>(initialUnit)
  const prevNavTickRef = useRef<number>(navTick)
  const prevStatusRef = useRef<string>('')
  const navVersionRef = useRef(0)

  // 桌面左右分栏拖拽宽度（默认 38%，28%~56%）
  const [splitPct, setSplitPct] = useState<number>(() => {
    const saved = readLocal<number>(SPLIT_KEY)
    return typeof saved === 'number' && saved >= 28 && saved <= 56 ? saved : 38
  })
  const containerRef = useRef<HTMLDivElement>(null)
  const laneRefs = useRef<Record<string, HTMLDivElement | null>>({})

  // 任务首次加载时自动聚焦到指定单元或当前活跃角色频道，并在 PM→架构 推进时自动跟随
  useEffect(() => {
    if (!task) return
    if (initTaskIdRef.current !== task.id) {
      initTaskIdRef.current = task.id
      prevStatusRef.current = task.status
      prevNavTickRef.current = navTick
      const hasInitialUnit = Boolean(initialUnit && task.units.some((u) => u.id === initialUnit))
      prevInitialUnitRef.current = hasInitialUnit ? initialUnit : undefined
      setChannel(hasInitialUnit ? initialUnit! : preferredChannelForTask(task))
      setLastUnitId(hasInitialUnit ? initialUnit! : '')
      setTab('chat')
      if (hasInitialUnit && compact) setMobilePane('chat')
      return
    }
    const tickBumped = navTick !== prevNavTickRef.current
    if (!initialUnit) {
      prevInitialUnitRef.current = undefined
      if (tickBumped) prevNavTickRef.current = navTick
    } else if ((initialUnit !== prevInitialUnitRef.current || tickBumped) && task.units.some((u) => u.id === initialUnit)) {
      prevInitialUnitRef.current = initialUnit
      prevNavTickRef.current = navTick
      setChannel(initialUnit)
      setLastUnitId(initialUnit)
      setTab('chat')
      if (compact) setMobilePane('chat')
    }
    const prevStatus = prevStatusRef.current
    prevStatusRef.current = task.status
    if ((prevStatus === 'intake' || prevStatus === 'awaiting_confirm') && task.status === 'planning' && channel === 'pm') {
      setChannel('architect')
      setTab('chat')
    }
    if (prevStatus === 'awaiting_merge' && task.status === 'merging') {
      setChannel('merger')
      setTab('chat')
    }
  }, [task, channel, initialUnit, navTick, compact])

  // 当单元被删或重规划替换时回落到当前活跃角色频道
  useEffect(() => {
    if (!task) return
    if (channel !== 'pm' && channel !== 'architect' && channel !== 'guardian' && channel !== 'merger' && !task.units.some((u) => u.id === channel)) {
      setChannel(preferredChannelForTask(task))
    }
    // 直接快进或当场被拒绝时没有派子代理，合入频道是空的，不停在那里
    if (channel === 'merger' && task.status !== 'merging' && !task.messages?.merger?.length) {
      setChannel(preferredChannelForTask(task))
    }
    if (lastUnitId && !task.units.some((u) => u.id === lastUnitId)) {
      setLastUnitId('')
    }
  }, [task, channel, lastUnitId])

  const selectedUnit = useMemo(() => task?.units.find((u) => u.id === channel) ?? null, [task, channel])

  const selectChannel = useCallback(
    (next: string, nextTab: InspectorTab = 'chat') => {
      navVersionRef.current++
      setChannel(next)
      if (next !== 'pm' && next !== 'architect' && next !== 'guardian' && next !== 'merger') setLastUnitId(next)
      setTab(nextTab)
      if (compact) setMobilePane('chat')
    },
    [compact],
  )

  const selectChannelChat = useCallback((next: string) => selectChannel(next, 'chat'), [selectChannel])

  const handleWrapUpPlan = useCallback(async () => {
    if (!task || wrappingUp) return
    const navBefore = navVersionRef.current
    setWrappingUp(true)
    try {
      const updated = await workflowApi.sendMessage(task.id, 'architect', WRAP_UP_PLAN_PROMPT, 'interrupt')
      setTask(updated)
      if (navVersionRef.current === navBefore && channel !== 'architect') {
        setChannel('architect')
        setTab('chat')
        if (compact) setMobilePane('chat')
      }
      toast.success('已通知架构师收敛当前调研并立即输出方案')
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e))
    } finally {
      setWrappingUp(false)
    }
  }, [task, wrappingUp, setTask, channel, compact])

  // 拖拽分隔条（卸载时确保清理 window 监听）
  const dragCleanupRef = useRef<(() => void) | null>(null)
  useEffect(() => {
    return () => {
      dragCleanupRef.current?.()
      dragCleanupRef.current = null
    }
  }, [])

  const startDrag = (e: React.PointerEvent<HTMLDivElement>) => {
    e.preventDefault()
    dragCleanupRef.current?.()
    const el = containerRef.current
    if (!el) return
    const rect = el.getBoundingClientRect()
    const onMove = (ev: PointerEvent) => {
      const pct = ((ev.clientX - rect.left) / rect.width) * 100
      const clamped = Math.max(28, Math.min(56, Math.round(pct * 10) / 10))
      setSplitPct(clamped)
    }
    const cleanup = () => {
      window.removeEventListener('pointermove', onMove)
      window.removeEventListener('pointerup', onUp)
      dragCleanupRef.current = null
    }
    const onUp = () => {
      cleanup()
      setSplitPct((cur) => {
        writeLocal(SPLIT_KEY, cur)
        return cur
      })
    }
    dragCleanupRef.current = cleanup
    window.addEventListener('pointermove', onMove)
    window.addEventListener('pointerup', onUp)
  }

  const waitingUnits = useMemo(() => task?.units.filter((u) => isUnitBlocked(u.status)) ?? [], [task])
  const pendingPerms = task?.permissions ?? []
  const archived = task ? isTaskArchived(task) : false
  const waitingTotal = archived
    ? 0
    : waitingUnits.length +
      pendingPerms.length +
      (task &&
      (task.status === 'awaiting_confirm' ||
        task.status === 'awaiting_plan_approval' ||
        task.status === 'awaiting_merge' ||
        (task.status === 'paused' && task.pauseKind === 'hold'))
        ? 1
        : 0)

  const handleControl = async (action: 'pause' | 'resume' | 'cancel') => {
    if (!task) return
    if (action === 'cancel') {
      const ok = await confirm({
        title: '取消当前编排任务？',
        subject: task.title,
        description: '所有运行中的开发/审查进程将被中止，已保留的 git 分支和 worktree 不会被删除。',
        action: '取消任务',
        destructive: true,
      })
      if (!ok) return
    }
    try {
      const updated = await workflowApi.control(task.id, action)
      setTask(updated)
      toast.success(action === 'pause' ? '已请求暂停' : action === 'resume' ? '已恢复调度' : '任务已取消')
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e))
    }
  }

  const handleArchive = async (nextArchived: boolean) => {
    if (!task) return
    const updated = await archiveWorkflowTask(task, nextArchived)
    if (updated) setTask(updated)
  }

  const handleDelete = async () => {
    if (!task) return
    if (await deleteWorkflowTask(task)) {
      navigate(href.home())
    }
  }

  if (error && !task) {
    return (
      <>
        <PageHeader title="编排任务">
          <Button size="sm" variant="outline" asChild className="sm:hidden">
            <a href={href.home()}>
              <ArrowLeftIcon className="size-3.5" />
              <span>退出</span>
            </a>
          </Button>
        </PageHeader>
        <NotFound
          title="无法加载任务"
          actions={
            <div className="flex gap-2">
              <Button variant="outline" onClick={() => void refresh()}>
                重试
              </Button>
              <Button asChild>
                <a href={href.home()}>回总览</a>
              </Button>
            </div>
          }
        >
          {error}
        </NotFound>
      </>
    )
  }

  if (!task) {
    return (
      <>
        <PageHeader title="加载编排任务…">
          <Button size="sm" variant="outline" asChild className="sm:hidden">
            <a href={href.home()}>
              <ArrowLeftIcon className="size-3.5" />
              <span>退出</span>
            </a>
          </Button>
        </PageHeader>
        <div className="grid flex-1 gap-4 p-4 md:grid-cols-12">
          <Skeleton className="h-full min-h-64 rounded-xl md:col-span-5" />
          <Skeleton className="h-full min-h-64 rounded-xl md:col-span-7" />
        </div>
      </>
    )
  }

  const isTerminal = task.status === 'completed' || task.status === 'cancelled' || task.status === 'failed'
  const isMerging = task.status === 'merging'
  const isPaused = task.status === 'paused' || task.status === 'pausing'

  // 桌面端全局待审批权限条：找出当前未在左栏对话视图直接展示的所有待处理权限，避免默认 acceptEdits 下静默卡死
  const desktopHiddenPerms = !compact
    ? (task.permissions ?? []).filter((p) => {
        const permChannel = permissionChannel(p)
        return tab !== 'chat' || permChannel !== channel
      })
    : []

  return (
    <>
      <PageHeader
        title={task.title}
        subtitle={
          <span className="inline-flex items-center gap-1.5">
            <a href={href.project(task.project)} className="hover:text-foreground hover:underline">
              {projectName(task.project)}
            </a>
            <span>·</span>
            <span className="font-mono">{task.shortId}</span>
            <span>·</span>
            <span>{taskStatusLabel(task)}</span>
            {archived && (
              <Badge variant="secondary" className="px-1.5 py-0 text-[10px]">
                已归档
              </Badge>
            )}
            {task.integrationBranch && (
              <>
                <span className="hidden sm:inline">·</span>
                <span className="hidden font-mono sm:inline">{task.integrationBranch}</span>
              </>
            )}
          </span>
        }
      >
        <span
          className={cn(
            'hidden items-center gap-1.5 rounded-full border px-2 py-0.5 text-[11px] @xl/header:inline-flex',
            conn === 'open' ? 'border-(--rc-done)/30 text-(--rc-done)' : 'border-(--rc-waiting)/40 text-(--rc-waiting)',
          )}
          title={conn === 'open' ? '实时连接正常' : '正在重连实时推送'}
        >
          <span className={cn('size-1.5 rounded-full', conn === 'open' ? 'bg-(--rc-done)' : 'bg-(--rc-waiting) animate-pulse')} />
          {conn === 'open' ? '实时' : '重连中'}
        </span>

        {!archived && (!isTerminal || (task.guardian?.logs?.length ?? 0) > 0) && (
          <button
            type="button"
            onClick={() => selectChannel('guardian', 'chat')}
            className={cn(
              'hidden items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] transition-colors tabular-nums @lg/header:inline-flex',
              task.guardian?.active
                ? 'border-(--rc-running)/40 bg-(--rc-running)/[0.08] text-(--rc-running)'
                : task.roleConfig.guardian?.enabled
                  ? task.guardian?.lastDecision === 'escalate_human' || task.guardian?.lastDecision === 'error'
                    ? 'border-(--rc-waiting)/45 bg-(--rc-waiting)/[0.08] text-(--rc-waiting)'
                    : 'border-(--rc-done)/35 text-(--rc-done) hover:bg-(--rc-done)/[0.06]'
                  : 'border-border text-muted-foreground hover:bg-muted/60 hover:text-foreground',
            )}
            title="打开流程守护者监督与审计面板"
          >
            {task.guardian?.active ? (
              <Loader2Icon className="size-3 animate-spin" />
            ) : task.roleConfig.guardian?.enabled ? (
              <ShieldCheckIcon className="size-3" />
            ) : (
              <ShieldIcon className="size-3" />
            )}
            <span>
              {task.guardian?.active
                ? '守护巡检中'
                : task.roleConfig.guardian?.enabled
                  ? task.guardian?.interventionsUsed
                    ? `守护 · ${task.guardian.interventionsUsed}次`
                    : '守护中'
                  : '守护未开'}
            </span>
          </button>
        )}

        <Button
          size="sm"
          variant="outline"
          asChild
          className="sm:hidden"
          title="退出编排任务并返回总览"
        >
          <a href={href.home()}>
            <ArrowLeftIcon className="size-3.5" />
            <span>退出</span>
          </a>
        </Button>

        {!archived && !isTerminal && (
          <Button size="sm" variant="outline" className="hidden sm:inline-flex" onClick={() => setRolesOpen(true)} title="更换角色的 CLI 或模型，立刻生效">
            <UsersRoundIcon className="size-3.5" />
            <span className="hidden @2xl/header:inline">角色</span>
          </Button>
        )}

        {!archived && !isTerminal && !isMerging && (
          <Button
            size="sm"
            variant="outline"
            className="hidden sm:inline-flex"
            onClick={() => void handleControl(isPaused ? 'resume' : 'pause')}
            title={isPaused ? '恢复任务调度' : '暂停新调度'}
          >
            {isPaused ? <PlayIcon className="size-3.5" /> : <PauseIcon className="size-3.5" />}
            <span className="hidden @2xl/header:inline">{isPaused ? '继续' : '暂停'}</span>
          </Button>
        )}

        {!archived && !isTerminal && !isMerging && (
          <Button size="sm" variant="outline" className="hidden sm:inline-flex" onClick={() => void handleControl('cancel')} title="取消任务">
            <SquareIcon className="size-3.5" />
            <span className="hidden @2xl/header:inline">取消</span>
          </Button>
        )}

        {!isMerging && (
          <Button
            size="sm"
            variant={archived ? 'outline' : 'ghost'}
            className={cn('hidden sm:inline-flex', !archived && 'text-muted-foreground hover:text-foreground')}
            onClick={() => void handleArchive(!archived)}
            title={archived ? '取消归档' : '归档任务（保留记录与分支，活跃任务同时暂停）'}
          >
            {archived ? <ArchiveRestoreIcon className="size-3.5" /> : <ArchiveIcon className="size-3.5" />}
            <span className="hidden @2xl/header:inline">{archived ? '取消归档' : '归档'}</span>
          </Button>
        )}

        {!isMerging && (
          <Button
            size="sm"
            variant="ghost"
            className="hidden text-muted-foreground hover:text-destructive sm:inline-flex"
            onClick={() => void handleDelete()}
            title="删除任务并清理专属分支"
          >
            <Trash2Icon className="size-3.5" />
            <span className="hidden @2xl/header:inline">删除</span>
          </Button>
        )}

        <ViewToggles terminal={false} translate={false} />
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button
              variant="ghost"
              size="icon-sm"
              aria-label="编排任务操作"
              className={cn('text-muted-foreground', !pane.compact && 'sm:hidden')}
            >
              <EllipsisVerticalIcon />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className="w-56">
            <DropdownMenuItem asChild className="sm:hidden">
              <a href={href.home()}>
                <ArrowLeftIcon />
                返回总览
              </a>
            </DropdownMenuItem>
            <DropdownMenuItem asChild className="sm:hidden">
              <a href={href.project(task.project)}>
                <FolderIcon />
                进入项目 · {projectName(task.project)}
              </a>
            </DropdownMenuItem>
            {!archived && (!isTerminal || (task.guardian?.logs?.length ?? 0) > 0) && (
              <DropdownMenuItem className="sm:hidden" onClick={() => selectChannel('guardian', 'chat')}>
                {task.roleConfig.guardian?.enabled ? <ShieldCheckIcon /> : <ShieldIcon />}
                流程守护
              </DropdownMenuItem>
            )}
            {!archived && !isTerminal && (
              <DropdownMenuItem className="sm:hidden" onClick={() => setRolesOpen(true)}>
                <UsersRoundIcon />
                更换角色模型
              </DropdownMenuItem>
            )}
            <DropdownMenuSeparator className="sm:hidden" />
            {!archived && !isTerminal && !isMerging && (
              <DropdownMenuItem className="sm:hidden" onClick={() => void handleControl(isPaused ? 'resume' : 'pause')}>
                {isPaused ? <PlayIcon /> : <PauseIcon />}
                {isPaused ? '继续调度' : '暂停调度'}
              </DropdownMenuItem>
            )}
            {!archived && !isTerminal && !isMerging && (
              <DropdownMenuItem className="sm:hidden" onClick={() => void handleControl('cancel')}>
                <SquareIcon />
                取消任务
              </DropdownMenuItem>
            )}
            {!isMerging && (
              <DropdownMenuItem className="sm:hidden" onClick={() => void handleArchive(!archived)}>
                {archived ? <ArchiveRestoreIcon /> : <ArchiveIcon />}
                {archived ? '取消归档' : '归档任务'}
              </DropdownMenuItem>
            )}
            {!isMerging && (
              <DropdownMenuItem variant="destructive" className="sm:hidden" onClick={() => void handleDelete()}>
                <Trash2Icon />
                删除任务
              </DropdownMenuItem>
            )}
            <DropdownMenuSeparator className="sm:hidden" />
            <ViewMenuItems terminal={false} translate={false} separator={false} />
          </DropdownMenuContent>
        </DropdownMenu>
      </PageHeader>
      <WorkflowRolesDialog task={task} open={rolesOpen && !archived && !isTerminal} onOpenChange={setRolesOpen} onTaskChange={setTask} />

      {/* 桌面端全局待审批权限提示条：任意标签/频道下均可即时审批，防止单元静默挂起 */}
      {desktopHiddenPerms.length > 0 && (
        <div className="shrink-0 space-y-2 border-b border-(--rc-waiting)/40 bg-(--rc-waiting)/[0.06] px-4 py-2.5">
          <div className="flex items-center justify-between gap-2 text-xs font-medium text-(--rc-waiting)">
            <span className="inline-flex items-center gap-1.5">
              <ShieldAlertIcon className="size-3.5 shrink-0" />
              有 {desktopHiddenPerms.length} 条工具权限等待审批（来自其他单元或频道）
            </span>
          </div>
          <div className="grid gap-2 lg:grid-cols-2">
            {desktopHiddenPerms.map((p) => {
              const targetCh = permissionChannel(p)
              return (
                <PermissionBanner
                  key={p.id}
                  taskId={task.id}
                  perm={p}
                  onJump={() => selectChannel(targetCh, 'chat')}
                />
              )
            })}
          </div>
        </div>
      )}

      {/* 移动端 / 窄栏 3 页签导航 */}
      {compact && (
        <div className="flex shrink-0 items-center gap-1 border-b bg-muted/30 px-2.5 py-1.5">
          {(
            [
              ['chat', channel === 'pm' ? '对话 · PM' : channel === 'architect' ? '对话 · 架构' : channel === 'guardian' ? '流程守护' : channel === 'merger' ? '对话 · 合入' : `对话 · ${channel}`],
              ['board', `执行进度 (${task.units.filter((u) => u.status === 'done').length}/${task.units.length})`],
              ['waiting', `待我处理${waitingTotal > 0 ? ` (${waitingTotal})` : ''}`],
            ] as const
          ).map(([k, label]) => (
            <button
              key={k}
              type="button"
              onClick={() => setMobilePane(k)}
              className={cn(
                'flex-1 rounded-lg px-2 py-2 text-xs font-medium transition-colors tabular-nums',
                mobilePane === k ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground',
                k === 'waiting' && waitingTotal > 0 && mobilePane !== k && 'text-(--rc-waiting)',
              )}
            >
              {label}
            </button>
          ))}
        </div>
      )}

      {/* 主工作区：桌面双栏可拖拽 / 移动端切换 */}
      <div ref={containerRef} className="flex min-h-0 flex-1 overflow-hidden">
        {/* 左栏：对话与检验舱 */}
        {(!compact || mobilePane === 'chat') && (
          <section
            style={compact ? undefined : { width: `${splitPct}%` }}
            className={cn('flex min-h-0 min-w-0 flex-col bg-background', compact ? 'flex-1' : 'shrink-0 border-r')}
          >
            <LeftInspectorPane
              task={task}
              channel={channel}
              lastUnitId={lastUnitId}
              selectedUnit={selectedUnit}
              tab={tab}
              wrappingUp={wrappingUp}
              onTabChange={setTab}
              onSelectChannel={selectChannel}
              onTaskChange={setTask}
              onRefresh={refresh}
              onWrapUpPlan={handleWrapUpPlan}
              onEditRoles={archived || isTerminal ? undefined : () => setRolesOpen(true)}
            />
          </section>
        )}

        {/* 桌面拖拽分隔线 */}
        {!compact && (
          <div
            role="separator"
            aria-orientation="vertical"
            aria-label="调整左右栏宽度"
            onPointerDown={startDrag}
            className="w-1 shrink-0 cursor-col-resize bg-transparent transition-colors hover:bg-primary/35 active:bg-primary/60"
          />
        )}

        {/* 右栏：架构师 5 步脊柱 + 弹性 N 特性 × M 单元调度台 */}
        {(!compact || mobilePane === 'board') && (
          <section className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-background">
            <RightDispatchBoard
              task={task}
              channel={channel}
              boardView={boardView}
              onBoardViewChange={setBoardView}
              unitFilter={unitFilter}
              onUnitFilterChange={setUnitFilter}
              search={search}
              onSearchChange={setSearch}
              wrappingUp={wrappingUp}
              onSelectChannel={selectChannel}
              onSelectChannelChat={selectChannelChat}
              onTaskChange={setTask}
              onControl={handleControl}
              onWrapUpPlan={handleWrapUpPlan}
              laneRefs={laneRefs}
            />
          </section>
        )}

        {/* 移动端专属「待我处理」队列 */}
        {compact && mobilePane === 'waiting' && (
          <section className="min-h-0 flex-1 overflow-y-auto p-3.5">
            <MobileWaitingList
              task={task}
              waitingUnits={waitingUnits}
              pendingPerms={pendingPerms}
              onOpenChannel={(ch) => selectChannel(ch, 'chat')}
              onTaskChange={setTask}
              onRefresh={refresh}
            />
          </section>
        )}
      </div>
    </>
  )
}

// ============================================================================
// 左栏：对话与检验舱（聚焦 PM / Architect / Unit，支持 Diff / 审查 / 测试 / 产物）
// ============================================================================

function LeftInspectorPane({
  task,
  channel,
  lastUnitId,
  selectedUnit,
  tab,
  wrappingUp,
  onTabChange,
  onSelectChannel,
  onTaskChange,
  onRefresh,
  onWrapUpPlan,
  onEditRoles,
}: {
  task: WorkflowTask
  channel: string
  lastUnitId: string
  selectedUnit: WorkflowUnit | null
  tab: InspectorTab
  wrappingUp: boolean
  onTabChange: (t: InspectorTab) => void
  onSelectChannel: (ch: string, tab?: InspectorTab) => void
  onTaskChange: (t: WorkflowTask) => void
  onRefresh: () => Promise<void>
  onWrapUpPlan: () => Promise<void>
  onEditRoles?: () => void // 任务已结束或归档时不给
}) {
  // 草稿按 task.id + channel 隔离，避免切频道/自动跟随导致跨频道误发或清空正在编辑的新内容
  const [drafts, setDrafts] = useState<Record<string, string>>({})
  const draftKey = `${task.id}:${channel}`
  const draftKeyRef = useRef(draftKey)
  draftKeyRef.current = draftKey
  const draft = drafts[draftKey] ?? ''
  const setDraftForCurrent = useCallback(
    (val: string) => {
      setDrafts((prev) => ({ ...prev, [draftKey]: val }))
    },
    [draftKey],
  )
  const [sending, setSending] = useState(false)
  const [busyAction, setBusyAction] = useState(false)
  const [onlyKeyUpdates, setOnlyKeyUpdates] = useState(false)
  const [focusArtifactId, setFocusArtifactId] = useState<string>('')
  const clearFocusArtifact = useCallback(() => setFocusArtifactId(''), [])
  const [inFlightMode, setInFlightMode] = useState<'interrupt' | 'queue'>(() =>
    channel === 'architect' && task.status === 'planning' ? 'interrupt' : 'queue',
  )
  const [planChatMode, setPlanChatMode] = useState<'queue' | 'replan'>('queue')
  const feedRef = useRef<HTMLDivElement>(null)
  const stickBottom = useRef(true)
  const view = useView()

  // 切换任务时清空一次性产物定位目标，避免跨任务串扰
  useEffect(() => {
    setFocusArtifactId('')
  }, [task.id])

  // 切换任务、频道或任务状态变化时重置破坏性发送模式，避免模式粘连误触发打断或重规划
  useEffect(() => {
    setPlanChatMode('queue')
    setInFlightMode(channel === 'architect' && task.status === 'planning' ? 'interrupt' : 'queue')
  }, [task.id, channel, task.status])

  const messages: WorkflowMsg[] = task.messages?.[channel] ?? []
  const lastMsg = messages[messages.length - 1]
  const hasStreamingMsg = messages.some((m) => m.streaming)
  const toolCount = useMemo(() => messages.reduce((acc, m) => acc + (m.role === 'tool' ? 1 : 0), 0), [messages])
  const channelAct = task.channelActivity?.[channel]
  const unitFallbackAct =
    selectedUnit && isUnitActive(selectedUnit.status) && !selectedUnit.humanTakeover && !selectedUnit.terminalChatId
      ? selectedUnit.activity || UNIT_STATUS_LABEL[selectedUnit.status] || '执行中…'
      : ''
  const activeLabel =
    channelAct ||
    (sending ? '正在发送消息…' : '') ||
    (channel === 'pm' && task.status === 'intake' ? '正在启动产品经理…' : '') ||
    (channel === 'architect' && task.status === 'planning' ? '正在启动架构师…' : '') ||
    unitFallbackAct
  const isBusy = Boolean(activeLabel)
  const lastUserMsg = useMemo(() => {
    for (let i = messages.length - 1; i >= 0; i--) {
      if (messages[i].role === 'user') return messages[i]
    }
    return undefined
  }, [messages])
  const busyStartRef = useRef<number>(Date.now())
  const wasBusyRef = useRef(false)
  if (isBusy && !wasBusyRef.current) {
    busyStartRef.current = Date.now()
  }
  wasBusyRef.current = isBusy
  const persistedStart = channelStartedAtOf(task, channel)
  const workingSince = persistedStart || lastUserMsg?.at || busyStartRef.current
  const lastEventAt = Math.max(lastMsg?.at || 0, task.updatedAt || 0)

  const channelSubs: WorkflowSubagent[] = useMemo(() => {
    if (selectedUnit) return selectedUnit.nativeSubagents ?? []
    return task.channelSubagents?.[channel] ?? []
  }, [selectedUnit, task.channelSubagents, channel])

  const visibleMessages = useMemo(
    () => (onlyKeyUpdates ? messages.filter((m) => m.role !== 'tool') : messages),
    [messages, onlyKeyUpdates],
  )
  const feedItems = useMemo(() => groupWorkflowMsgs(visibleMessages, view.tools), [visibleMessages, view.tools])

  // 切频道时若该频道没有工具消息，自动重置筛选以免误导
  useEffect(() => {
    if (toolCount === 0 && onlyKeyUpdates) setOnlyKeyUpdates(false)
  }, [channel, toolCount, onlyKeyUpdates])

  // 消息更新或进入处理中状态时自动滚动到底部（仅当用户本就在底部）
  useEffect(() => {
    const el = feedRef.current
    if (!el || !stickBottom.current) return
    el.scrollTop = el.scrollHeight
  }, [visibleMessages.length, lastMsg?.text, activeLabel, view.tools, channel, tab, onlyKeyUpdates])

  const onFeedScroll = () => {
    const el = feedRef.current
    if (!el) return
    stickBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 64
  }

  const archived = isTaskArchived(task)
  const isHeadlessStageLocked =
    (channel === 'architect' && (task.status === 'final_review' || task.status === 'delta_planning')) ||
    (channel === 'pm' && task.status === 'final_review' && task.pmStep === 'review')
  const canSend =
    !archived &&
    task.status !== 'merging' &&
    !isHeadlessStageLocked &&
    (channel === 'pm' ||
      channel === 'architect' ||
      (selectedUnit !== null && Boolean(selectedUnit.humanTakeover) && !selectedUnit.terminalChatId))

  const showInFlightSteer = canSend && isBusy && (channel === 'pm' || channel === 'architect')
  const showReplanToggle = canSend && !isBusy && channel === 'architect' && canReplanTask(task)
  const canWrapUpPlan = !archived && channel === 'architect' && isBusy && task.status === 'planning'

  const effectiveSendMode = (): 'queue' | 'interrupt' | 'replan' | undefined => {
    if (showInFlightSteer) return inFlightMode
    if (showReplanToggle && planChatMode === 'replan') return 'replan'
    return undefined
  }

  const send = async () => {
    const text = draft.trim()
    if (!text || sending || wrappingUp || !canSend) return
    const keyAtSend = draftKey
    const chAtSend = channel
    const statusAtSend = task.status
    const mode = effectiveSendMode()
    setSending(true)
    try {
      const updated = await workflowApi.sendMessage(task.id, channel, text, mode)
      onTaskChange(updated)
      setDrafts((prev) => (prev[keyAtSend]?.trim() === text ? { ...prev, [keyAtSend]: '' } : prev))
      if (draftKeyRef.current === keyAtSend) {
        setPlanChatMode('queue')
        setInFlightMode(chAtSend === 'architect' && statusAtSend === 'planning' ? 'interrupt' : 'queue')
      }
      stickBottom.current = true
      if (mode === 'interrupt') {
        toast.success('已打断当前轮次并按新指令继续')
      } else if (mode === 'replan') {
        toast.success('已提交重规划意见，架构师正在更新方案')
      }
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e))
    } finally {
      setSending(false)
    }
  }

  const onKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing) {
      e.preventDefault()
      void send()
    }
  }

  const runUnitAction = async (
    unitId: string,
    action: 'retry' | 'takeover' | 'release_takeover' | 'submit_review' | 'redesign' | 'force_approve' | 'resume_terminal',
    redesignPlan?: string,
    extra?: { expectedCandidateSha?: string; expectedGeneration?: number },
  ) => {
    setBusyAction(true)
    try {
      const res = await workflowApi.unitAction(task.id, unitId, {
        action,
        redesignPlan,
        expectedCandidateSha: extra?.expectedCandidateSha,
        expectedGeneration: extra?.expectedGeneration,
      })
      onTaskChange(res.task)
      if (action === 'resume_terminal' && res.chat?.id) {
        toast.success('已切换至完整终端接管')
        navigate(href.chat(res.chat.id))
      } else if (action === 'takeover') {
        toast.success('已进入人工接管模式，现在可以直接向该开发代理发送指令')
      } else if (action === 'release_takeover') {
        toast.success('已退出人工接管，恢复自动编排')
      } else if (action === 'submit_review') {
        toast.success('已交回复查：跳过编码，直接测试并重新审查')
      } else if (action === 'retry') {
        toast.success('已重新排队执行')
      } else if (action === 'redesign') {
        toast.success('已创建新方案尝试分支')
      } else if (action === 'force_approve') {
        toast.success('已强制放行并触发合入')
      }
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e))
    } finally {
      setBusyAction(false)
    }
  }

  const devEndpoint = selectedUnit?.devOverride ?? task.roleConfig.developer
  const focusRoleAgent =
    channel === 'pm'
      ? task.roleConfig.pm.agent
      : channel === 'architect'
        ? task.roleConfig.architect.agent
        : devEndpoint.agent
  const focusRoleModel =
    channel === 'pm'
      ? task.roleConfig.pm.model
      : channel === 'architect'
        ? task.roleConfig.architect.model
        : devEndpoint.model

  const diffBase = selectedUnit ? selectedUnit.baseSha || task.baseSha : task.baseSha
  const diffHead = selectedUnit ? selectedUnit.candidateSha || selectedUnit.checkpointSha : task.integrationSha
  const diffCwd = selectedUnit?.worktreePath || task.integrationWorkDir

  const isGuardianChannel = channel === 'guardian'
  const guardianEnabled = Boolean(task.roleConfig.guardian?.enabled)
  const guardianActive = Boolean(task.guardian?.active)
  const guardianAlert = task.guardian?.lastDecision === 'escalate_human' || task.guardian?.lastDecision === 'error'
  const tabs: { key: InspectorTab; label: string; show: boolean }[] = isGuardianChannel
    ? [
        { key: 'chat', label: '监督与审计', show: true },
        { key: 'artifacts', label: `产物 (${task.artifacts.length})`, show: true },
      ]
    : [
        { key: 'chat', label: '对话', show: true },
        { key: 'diff', label: '代码 Diff', show: Boolean(selectedUnit || task.integrationSha) },
        { key: 'review', label: '审查与子代理', show: Boolean(selectedUnit) },
        { key: 'test', label: '测试日志', show: Boolean(selectedUnit) },
        { key: 'artifacts', label: `产物 (${task.artifacts.length})`, show: true },
      ]

  const activeTabs = tabs.filter((t) => t.show)
  const safeTab: InspectorTab = activeTabs.some((t) => t.key === tab) ? tab : 'chat'

  const canMutateUnits = !isTaskArchived(task) && (task.status === 'executing' || task.status === 'paused')

  const pendingPerms = (task.permissions ?? []).filter((p) => {
    return permissionChannel(p) === channel
  })

  const pinnedUnit = selectedUnit ?? (lastUnitId ? task.units.find((u) => u.id === lastUnitId) ?? null : null)
  const pmActive = Boolean(task.channelActivity?.pm) || task.status === 'intake' || (task.status === 'final_review' && task.pmStep === 'review')
  const pmOpenBlockingCount = (task.pmOpenGaps ?? []).filter((g) => g.status === 'open' && g.severity === 'blocking').length
  const archActive =
    Boolean(task.channelActivity?.architect) ||
    task.status === 'planning' ||
    task.status === 'delta_planning' ||
    task.status === 'final_review'
  const archMsgCount = task.messages?.architect?.length ?? 0
  const merging = task.status === 'merging'
  const mergerMsgCount = task.messages?.merger?.length ?? 0

  return (
    <>
      {/* 角色频道快速切换条：随时清晰切换 PM / 架构师 / 当前单元，并透出哪一路正在活跃 */}
      <div className="flex shrink-0 items-center justify-between gap-2 border-b bg-muted/20 px-3 py-2">
        <div className="flex min-w-0 items-center gap-1 overflow-x-auto [scrollbar-width:none]">
          <button
            type="button"
            onClick={() => onSelectChannel('pm', 'chat')}
            className={cn(
              'inline-flex shrink-0 items-center gap-1.5 rounded-lg px-2.5 py-1 text-xs font-medium transition-colors',
              channel === 'pm'
                ? 'bg-background text-foreground shadow-xs ring-1 ring-border'
                : pmActive
                  ? 'bg-(--rc-running)/[0.08] text-foreground hover:bg-(--rc-running)/15'
                  : 'text-muted-foreground hover:bg-muted/60 hover:text-foreground',
            )}
          >
            <AgentBadge agent={task.roleConfig.pm.agent} />
            <span>PM</span>
            {pmActive ? (
              <span className="inline-flex items-center gap-1 text-[10px] font-medium text-(--rc-running)">
                <span className="size-1.5 rounded-full bg-(--rc-running) animate-pulse" />
                {task.pmStep === 'review' ? '复审中' : ''}
              </span>
            ) : pmOpenBlockingCount > 0 ? (
              <span className="rounded-full bg-(--rc-waiting)/15 px-1.5 py-0.2 font-mono text-[10px] text-(--rc-waiting) tabular-nums" title="待补齐的需求复审缺口">
                {pmOpenBlockingCount}
              </span>
            ) : task.pmStep === 'done' ? (
              <CheckIcon className="size-3 text-(--rc-done)" />
            ) : null}
          </button>

          <button
            type="button"
            onClick={() => onSelectChannel('architect', 'chat')}
            className={cn(
              'inline-flex shrink-0 items-center gap-1.5 rounded-lg px-2.5 py-1 text-xs font-medium transition-colors',
              channel === 'architect'
                ? 'bg-background text-foreground shadow-xs ring-1 ring-border'
                : archActive
                  ? 'bg-(--rc-running)/[0.08] text-foreground hover:bg-(--rc-running)/15'
                  : 'text-muted-foreground hover:bg-muted/60 hover:text-foreground',
            )}
          >
            <AgentBadge agent={task.roleConfig.architect.agent} />
            <span>架构师</span>
            {archActive ? (
              <span className="inline-flex items-center gap-1 text-[10px] font-medium text-(--rc-running)">
                <span className="size-1.5 rounded-full bg-(--rc-running) animate-pulse" />
                进行中
              </span>
            ) : task.architectStep === 'done' ? (
              <CheckIcon className="size-3 text-(--rc-done)" />
            ) : archMsgCount > 0 ? (
              <span className="font-mono text-[10px] opacity-65 tabular-nums">{archMsgCount}</span>
            ) : null}
          </button>

          {(merging || mergerMsgCount > 0) && (
            <button
              type="button"
              onClick={() => onSelectChannel('merger', 'chat')}
              className={cn(
                'inline-flex shrink-0 items-center gap-1.5 rounded-lg px-2.5 py-1 text-xs font-medium transition-colors',
                channel === 'merger'
                  ? 'bg-background text-foreground shadow-xs ring-1 ring-border'
                  : merging
                    ? 'bg-(--rc-running)/[0.08] text-foreground hover:bg-(--rc-running)/15'
                    : 'text-muted-foreground hover:bg-muted/60 hover:text-foreground',
              )}
              title="合入子代理处理冲突与验证的过程"
            >
              <AgentBadge agent={task.roleConfig.developer.agent} />
              <span>合入</span>
              {merging ? (
                <span className="inline-flex items-center gap-1 text-[10px] font-medium text-(--rc-running)">
                  <span className="size-1.5 rounded-full bg-(--rc-running) animate-pulse" />
                  进行中
                </span>
              ) : task.status === 'completed' ? (
                <CheckIcon className="size-3 text-(--rc-done)" />
              ) : null}
            </button>
          )}

          {pinnedUnit && (
            <button
              type="button"
              onClick={() => onSelectChannel(pinnedUnit.id, 'chat')}
              className={cn(
                'inline-flex max-w-44 shrink-0 items-center gap-1.5 rounded-lg px-2.5 py-1 text-xs font-medium transition-colors',
                channel === pinnedUnit.id
                  ? 'bg-background text-foreground shadow-xs ring-1 ring-border'
                  : 'text-muted-foreground hover:bg-muted/60 hover:text-foreground',
              )}
              title={`${pinnedUnit.id} · ${pinnedUnit.title}`}
            >
              <AgentBadge agent={(pinnedUnit.devOverride ?? task.roleConfig.developer).agent} />
              <span className="font-mono">{pinnedUnit.id}</span>
              <span className="truncate font-normal opacity-80">{pinnedUnit.title}</span>
              {isUnitActive(pinnedUnit.status) && <span className="size-1.5 shrink-0 rounded-full bg-(--rc-running) animate-pulse" />}
            </button>
          )}

          <button
            type="button"
            onClick={() => onSelectChannel('guardian', 'chat')}
            className={cn(
              'inline-flex shrink-0 items-center gap-1.5 rounded-lg px-2.5 py-1 text-xs font-medium transition-colors',
              isGuardianChannel
                ? 'bg-background text-foreground shadow-xs ring-1 ring-border'
                : guardianActive
                  ? 'bg-(--rc-running)/[0.08] text-foreground hover:bg-(--rc-running)/15'
                  : 'text-muted-foreground hover:bg-muted/60 hover:text-foreground',
            )}
            title="查看流程守护者状态、策略与巡检审计日志"
          >
            {guardianActive ? (
              <Loader2Icon className="size-3.5 animate-spin text-(--rc-running)" />
            ) : guardianEnabled ? (
              <ShieldCheckIcon className={cn('size-3.5', guardianAlert ? 'text-(--rc-waiting)' : 'text-(--rc-done)')} />
            ) : (
              <ShieldIcon className="size-3.5 opacity-70" />
            )}
            <span>守护</span>
            {guardianActive ? (
              <span className="size-1.5 rounded-full bg-(--rc-running) animate-pulse" />
            ) : guardianEnabled && (task.guardian?.interventionsUsed ?? 0) > 0 ? (
              <span className="font-mono text-[10px] opacity-75 tabular-nums">{task.guardian?.interventionsUsed}</span>
            ) : null}
          </button>
        </div>

        <div className="flex shrink-0 items-center gap-1.5">
          {!selectedUnit && !isGuardianChannel && (onEditRoles || focusRoleModel) && (
            <button
              type="button"
              disabled={!onEditRoles}
              onClick={onEditRoles}
              className="hidden max-w-36 truncate rounded-md px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground transition-colors enabled:hover:bg-muted/60 enabled:hover:text-foreground sm:inline"
              title={onEditRoles ? '更换角色的 CLI 或模型' : focusRoleModel}
            >
              {focusRoleModel || '默认模型'}
            </button>
          )}
          {selectedUnit && (
            <div className="flex shrink-0 items-center gap-1">
              {selectedUnit.humanTakeover && (
                <Button
                  size="xs"
                  variant="default"
                  disabled={busyAction || !canMutateUnits || selectedUnit.status === 'done'}
                  onClick={() => void runUnitAction(selectedUnit.id, 'submit_review')}
                  title="结束接管并跳过编码：提交 worktree 里的改动，跑测试后交给全部审查员复查；没有改动时直接对原候选重跑审查"
                >
                  <SearchCheckIcon className="size-3" />
                  交回复查
                </Button>
              )}
              <Button
                size="xs"
                variant="outline"
                disabled={busyAction || !canMutateUnits || selectedUnit.status === 'done' || (!selectedUnit.humanTakeover && !selectedUnit.worktreePath)}
                onClick={() => void runUnitAction(selectedUnit.id, selectedUnit.humanTakeover ? 'release_takeover' : 'takeover')}
                title={
                  !canMutateUnits
                    ? '仅执行或暂停阶段支持人工接管'
                    : selectedUnit.status === 'done'
                      ? '该单元已合入集成分支'
                      : selectedUnit.humanTakeover
                        ? '退出人工接管并恢复自动编排：审查没跑完且代码没变就接着审查，否则程序员先编码一轮'
                        : !selectedUnit.worktreePath
                          ? '等待独立 worktree 创建后再人工接管'
                          : '暂停该单元自动调度并直接对话接管'
                }
              >
                <HandIcon className="size-3" />
                {selectedUnit.humanTakeover ? '退出接管' : '人工接管'}
              </Button>
              {selectedUnit.terminalChatId ? (
                <Button size="xs" variant="outline" asChild>
                  <a href={href.chat(selectedUnit.terminalChatId)}>
                    <TerminalIcon className="size-3" />
                    打开终端
                  </a>
                </Button>
              ) : (
                <Button
                  size="xs"
                  variant="outline"
                  disabled={busyAction || !canMutateUnits || selectedUnit.status === 'done' || !selectedUnit.worktreePath}
                  onClick={() => void runUnitAction(selectedUnit.id, 'resume_terminal')}
                  title={
                    !canMutateUnits
                      ? '仅执行或暂停阶段可转入终端接管'
                      : selectedUnit.status === 'done'
                        ? '该单元已合入集成分支，无法转入终端'
                        : '停止管道模式并在完整 tmux 终端中接续同一会话'
                  }
                >
                  <TerminalIcon className="size-3" />
                  转入终端
                </Button>
              )}
            </div>
          )}
        </div>
      </div>

      {/* 子标签切换栏 */}
      <div className="flex shrink-0 items-center justify-between gap-2 border-b px-3 py-1.5">
        <div className="flex min-w-0 items-center gap-1 overflow-x-auto [scrollbar-width:none]">
          {activeTabs.map((t) => (
            <button
              key={t.key}
              type="button"
              onClick={() => onTabChange(t.key)}
              className={cn(
                'shrink-0 rounded-lg px-2.5 py-1 text-xs font-medium transition-colors tabular-nums',
                safeTab === t.key ? 'bg-muted text-foreground' : 'text-muted-foreground hover:bg-muted/50 hover:text-foreground',
              )}
            >
              {t.label}
            </button>
          ))}
        </div>

        {safeTab === 'chat' && !isGuardianChannel && toolCount > 0 && (
          <button
            type="button"
            onClick={() => setOnlyKeyUpdates((v) => !v)}
            className={cn(
              'inline-flex shrink-0 items-center gap-1 rounded-md px-2 py-1 text-[11px] font-medium transition-colors tabular-nums',
              onlyKeyUpdates
                ? 'bg-primary/12 text-primary'
                : 'text-muted-foreground hover:bg-muted/60 hover:text-foreground',
            )}
            title={onlyKeyUpdates ? '恢复显示全部工具调用' : '隐藏工具明细，只看关键阶段播报与对话'}
          >
            <MessageSquareTextIcon className="size-3" />
            {onlyKeyUpdates ? `只看进度（已藏 ${toolCount} 工具）` : `只看进度`}
          </button>
        )}
      </div>

      {/* 内容区：切到守护者视图时保留对话与门禁条挂载（hidden 隐藏），避免丢失尚未提交的规格编辑或计划勾选草稿 */}
      {safeTab === 'chat' && isGuardianChannel && (
        <WorkflowGuardianPanel
          task={task}
          onTaskChange={onTaskChange}
          onRefresh={onRefresh}
          onJumpTarget={(target) => onSelectChannel(target, 'chat')}
          onOpenArtifact={(artId) => {
            setFocusArtifactId(artId)
            onTabChange('artifacts')
          }}
        />
      )}

      <div className={cn('min-h-0 flex-1 flex-col', safeTab === 'chat' && !isGuardianChannel ? 'flex' : 'hidden')}>
          {/* 派生子代理状态条（PM / 架构师 / 单元均可实时展示） */}
          {channelSubs.length > 0 && <ChannelSubagentsStrip subs={channelSubs} />}

          <div ref={feedRef} onScroll={onFeedScroll} className="min-h-0 flex-1 space-y-3 overflow-y-auto p-3.5">
            {onlyKeyUpdates && toolCount > 0 && (
              <div className="flex items-center justify-between gap-2 rounded-lg bg-muted/40 px-3 py-1.5 text-[11px] text-muted-foreground">
                <span>已隐藏 {toolCount} 条工具调用，仅显示阶段播报与关键对话</span>
                <button
                  type="button"
                  onClick={() => setOnlyKeyUpdates(false)}
                  className="shrink-0 font-medium text-foreground underline-offset-2 hover:underline"
                >
                  展开全部
                </button>
              </div>
            )}
            {visibleMessages.length === 0 && !isBusy ? (
              <div className="flex h-full flex-col items-center justify-center gap-1.5 py-12 text-center text-xs text-muted-foreground">
                <BotIcon className="size-6 opacity-50" />
                <p>{onlyKeyUpdates && toolCount > 0 ? '该频道目前均为只读调研工具调用，尚无阶段文字播报' : '该角色频道尚无对话记录'}</p>
              </div>
            ) : (
              <>
                {feedItems.map((item, idx) =>
                  item.kind === 'tool-group' ? (
                    <WorkflowToolGroup
                      key={`${item.key}:${view.tools}`}
                      msgs={item.msgs}
                      agent={focusRoleAgent}
                      cwd={task.projectPath}
                      mode={view.tools}
                      live={isBusy && !hasStreamingMsg && idx === feedItems.length - 1 && activeLabel.startsWith('工具:')}
                    />
                  ) : (
                    <ChatMessageRow
                      key={item.msg.id}
                      msg={item.msg}
                      cwd={task.projectPath}
                      toolMode={view.tools}
                      thinkingOpen={view.thinking}
                    />
                  ),
                )}
                {isBusy && !hasStreamingMsg && (
                  <ChannelWorkingRow
                    agent={focusRoleAgent}
                    author={channel === 'pm' ? '产品经理' : channel === 'architect' ? '架构师' : channel === 'merger' ? '合入子代理' : `${selectedUnit?.id ?? channel} 程序员`}
                    label={activeLabel}
                    since={workingSince}
                    lastEventAt={lastEventAt}
                    toolCount={toolCount}
                  />
                )}
              </>
            )}
          </div>

          {/* 权限审批卡片 */}
          {pendingPerms.length > 0 && (
            <div className="shrink-0 space-y-2 border-t bg-(--rc-waiting)/[0.04] px-3 py-2.5">
              {pendingPerms.map((p) => (
                <PermissionBanner key={p.id} taskId={task.id} perm={p} />
              ))}
            </div>
          )}

          {/* 上下文门禁决策条（PM 需求确认 / 架构计划审批 / 终验合入主线） */}
          <GateActionBar
            task={task}
            onTaskChange={onTaskChange}
            onRefresh={onRefresh}
            onSelectChannel={onSelectChannel}
          />

          {/* 底部输入区 */}
          <div className="shrink-0 space-y-2 border-t bg-background p-2.5 pb-[max(0.625rem,env(safe-area-inset-bottom))]">
            {canSend ? (
              <>
                {(showInFlightSteer || showReplanToggle || canWrapUpPlan) && (
                  <div className="flex flex-wrap items-center justify-between gap-2 text-[11px]">
                    {showInFlightSteer ? (
                      <div className="inline-flex items-center gap-1 rounded-lg bg-muted/55 p-0.5">
                        <button
                          type="button"
                          onClick={() => setInFlightMode('interrupt')}
                          className={cn(
                            'rounded-md px-2 py-0.5 font-medium transition-colors',
                            inFlightMode === 'interrupt' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground',
                          )}
                          title="立即打断当前这一轮，保留调研上下文并按你的新指令继续"
                        >
                          打断并调整
                        </button>
                        <button
                          type="button"
                          onClick={() => setInFlightMode('queue')}
                          className={cn(
                            'rounded-md px-2 py-0.5 font-medium transition-colors',
                            inFlightMode === 'queue' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground',
                          )}
                          title="不打断当前执行，等本轮结束后再发送"
                        >
                          本轮后追问
                        </button>
                      </div>
                    ) : showReplanToggle ? (
                      <div className="inline-flex items-center gap-1 rounded-lg bg-muted/55 p-0.5">
                        <button
                          type="button"
                          onClick={() => setPlanChatMode('queue')}
                          className={cn(
                            'rounded-md px-2 py-0.5 font-medium transition-colors',
                            planChatMode === 'queue' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground',
                          )}
                        >
                          仅提问讨论
                        </button>
                        <button
                          type="button"
                          onClick={() => setPlanChatMode('replan')}
                          className={cn(
                            'rounded-md px-2 py-0.5 font-medium transition-colors',
                            planChatMode === 'replan' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground',
                          )}
                          title="让架构师根据你的意见重新生成拆分计划"
                        >
                          按意见重规划
                        </button>
                      </div>
                    ) : (
                      <span />
                    )}

                    {canWrapUpPlan && (
                      <Button
                        size="xs"
                        variant="outline"
                        disabled={sending || wrappingUp}
                        onClick={() => void onWrapUpPlan()}
                        className="h-6 border-primary/35 px-2 text-[11px] text-primary hover:bg-primary/10 hover:text-primary"
                        title="打断继续扫描，保留已读上下文，让架构师立刻收敛并输出拆分方案"
                      >
                        {wrappingUp ? <Loader2Icon className="size-3 animate-spin" /> : <FastForwardIcon className="size-3" />}
                        催促立即产出方案
                      </Button>
                    )}
                  </div>
                )}

                <div className="flex items-end gap-2">
                  <Textarea
                    rows={2}
                    value={draft}
                    onChange={(e) => setDraftForCurrent(e.target.value)}
                    onKeyDown={onKeyDown}
                    placeholder={
                      showInFlightSteer
                        ? inFlightMode === 'interrupt'
                          ? `${channel === 'architect' ? '架构师' : 'PM'} 正在执行中：输入新约束将立即打断并续接上下文…`
                          : '输入追问内容（将等当前轮次结束后发送）…'
                        : showReplanToggle && planChatMode === 'replan'
                          ? '输入调整要求（例如合并/拆分单元、调整范围），发送后将重新生成计划…'
                          : channel === 'pm'
                            ? '补充需求细节或回答产品经理的问题…（Enter 发送，Shift+Enter 换行）'
                            : channel === 'architect'
                              ? task.status === 'paused' && task.pausedFromStatus === 'planning' && !task.integrationBranch
                                ? '规划已暂停：发送消息将恢复架构规划，并把你的话作为补充指令…'
                                : '向架构师补充技术约束或提问…'
                              : `向 ${selectedUnit?.id} 开发代理发送接管指令…`
                    }
                    className="max-h-36 min-h-10 resize-none overflow-y-auto md:text-sm"
                  />
                  <Button
                    size="icon"
                    variant="cta"
                    disabled={sending || wrappingUp || !draft.trim()}
                    onClick={() => void send()}
                    aria-label="发送消息"
                  >
                    {sending ? <Loader2Icon className="size-4 animate-spin" /> : <SendIcon className="size-4" />}
                  </Button>
                </div>
              </>
            ) : (
              <div className="flex items-center justify-between gap-2 rounded-lg bg-muted/45 px-3 py-2 text-xs text-muted-foreground">
                <span>
                  {archived
                    ? '该任务已归档，取消归档后可继续沟通或恢复执行。'
                    : isHeadlessStageLocked
                      ? task.status === 'delta_planning'
                        ? '架构师正在基于集成分支执行只读增量补差规划，完成后将自动派发新单元。'
                        : '当前正在执行只读终验与需求复审，暂不支持对话打断；等待本轮结论或使用顶部暂停控制。'
                      : channel === 'merger'
                        ? '这里是合入子代理的处理过程，只能查看。'
                        : task.status === 'merging'
                          ? '正在合入主线，完成或停止后才能发消息。'
                      : selectedUnit && selectedUnit.terminalChatId
                        ? `当前正由 tmux 终端（${selectedUnit.terminalChatId}）接管，为避免双执行器并发写同一 worktree 已锁定网页对话；请点击右上角「打开终端」，或切回网页接管。`
                        : selectedUnit && !selectedUnit.worktreePath
                          ? '该单元尚未创建独立 worktree，等待调度准备完成后可人工接管。'
                          : '当前为观察模式，点右上角「人工接管」即可向该开发代理发送指令。'}
                </span>
                {archived ? (
                  <Button
                    size="xs"
                    variant="outline"
                    disabled={busyAction}
                    onClick={() => {
                      setBusyAction(true)
                      void archiveWorkflowTask(task, false)
                        .then((updated) => updated && onTaskChange(updated))
                        .finally(() => setBusyAction(false))
                    }}
                  >
                    <ArchiveRestoreIcon className="size-3" />
                    取消归档
                  </Button>
                ) : (
                  selectedUnit && canMutateUnits && selectedUnit.worktreePath && selectedUnit.status !== 'done' && (
                    <Button
                      size="xs"
                      variant="outline"
                      disabled={busyAction}
                      onClick={() => void runUnitAction(selectedUnit.id, 'takeover')}
                    >
                      {selectedUnit.terminalChatId ? '停终端并切回网页接管' : '接管'}
                    </Button>
                  )
                )}
              </div>
            )}
          </div>
        </div>

      {safeTab === 'diff' && (
        <WorkflowCommitDiff project={task.project} base={diffBase} head={diffHead} cwd={diffCwd} />
      )}

      {safeTab === 'review' && selectedUnit && (
        <UnitReviewInspector task={task} unit={selectedUnit} busyAction={busyAction} onUnitAction={runUnitAction} />
      )}

      {safeTab === 'test' && selectedUnit && <UnitTestLogInspector taskId={task.id} unit={selectedUnit} />}

      {safeTab === 'artifacts' && (
        <ArtifactInspector
          taskId={task.id}
          artifacts={task.artifacts}
          focusArtifactId={focusArtifactId}
          onFocusConsumed={clearFocusArtifact}
        />
      )}
    </>
  )
}

type WorkflowFeedItem =
  | { kind: 'msg'; key: string; msg: WorkflowMsg }
  | { kind: 'tool-group'; key: string; msgs: WorkflowMsg[] }

function groupWorkflowMsgs(messages: WorkflowMsg[], toolMode: ToolMode): WorkflowFeedItem[] {
  if (toolMode === 'expanded') {
    return messages.map((msg) => ({ kind: 'msg', key: msg.id, msg }))
  }
  const out: WorkflowFeedItem[] = []
  for (const msg of messages) {
    if (msg.role === 'tool') {
      const last = out[out.length - 1]
      if (last && last.kind === 'tool-group') {
        last.msgs.push(msg)
      } else {
        out.push({ kind: 'tool-group', key: msg.id, msgs: [msg] })
      }
    } else {
      out.push({ kind: 'msg', key: msg.id, msg })
    }
  }
  return out
}

function WorkflowToolGroup({
  msgs,
  agent,
  cwd,
  mode,
  live,
}: {
  msgs: WorkflowMsg[]
  agent: Agent
  cwd?: string
  mode: ToolMode
  live?: boolean
}) {
  const parsed = useMemo(
    () => msgs.map((m) => ({ msg: m, info: parseWorkflowTool(m.toolName, m.text, cwd) })),
    [msgs, cwd],
  )
  const lead = parsed[parsed.length - 1]?.info.canonicalName ?? ''
  const color = toolColor(lead)
  const label = toolGroupLabel(
    parsed.map((p) => ({ name: p.info.canonicalName, summary: p.info.summary })),
    cwd,
  )
  return (
    <Collapsible defaultOpen={mode === 'compact'}>
      <CollapsibleTrigger className="group/tg flex max-w-full min-w-0 items-center gap-2 py-1 text-left text-sm text-muted-foreground transition-colors hover:text-foreground">
        {live ? (
          <span className="inline-flex text-sm" style={{ color }}>
            {agent === 'claude' ? <Spark state="tool" /> : <DrawnSpark state="tool" />}
          </span>
        ) : (
          <span className="inline-flex" style={{ color }}>
            {toolIcon(lead)}
          </span>
        )}
        <span className={cn('truncate', live && 'rc-shine')} style={live ? ({ '--p': color } as CSSProperties) : undefined}>
          {label}
        </span>
        <ChevronRightIcon className="size-3.5 shrink-0 transition-transform group-data-[state=open]/tg:rotate-90" />
      </CollapsibleTrigger>
      <CollapsibleContent className="mt-2 space-y-2 border-l-2 pl-3.5">
        {parsed.map(({ msg, info }) => (
          <WorkflowToolCard key={msg.id} info={info} defaultOpen={false} full={false} />
        ))}
      </CollapsibleContent>
    </Collapsible>
  )
}

function WorkflowToolCard({
  info,
  defaultOpen,
  full,
}: {
  info: ReturnType<typeof parseWorkflowTool>
  defaultOpen: boolean
  full: boolean
}) {
  const [open, setOpen] = useState(defaultOpen)
  return (
    <Collapsible open={open} onOpenChange={setOpen} className="rounded-lg border bg-card">
      <CollapsibleTrigger className="flex w-full min-w-0 items-center gap-2.5 px-3 py-2 text-left text-xs">
        <span className="inline-flex" style={{ color: toolColor(info.canonicalName) }}>
          {toolIcon(info.canonicalName)}
        </span>
        <span className="shrink-0 font-mono font-medium text-foreground">{info.displayName}</span>
        <span className="min-w-0 flex-1 truncate font-mono text-muted-foreground">{info.summary}</span>
        <ChevronRightIcon className={cn('size-3.5 shrink-0 text-muted-foreground transition-transform', open && 'rotate-90')} />
      </CollapsibleTrigger>
      <CollapsibleContent className="border-t px-3 py-2.5">
        <pre className={cn('overflow-auto rounded-md bg-muted/50 p-2 font-mono text-[11px] leading-relaxed whitespace-pre-wrap break-all text-muted-foreground', full ? 'max-h-none' : 'max-h-60')}>
          {info.detail}
        </pre>
      </CollapsibleContent>
    </Collapsible>
  )
}

function ChannelSubagentsStrip({ subs }: { subs: WorkflowSubagent[] }) {
  const [open, setOpen] = useState(true)
  const running = subs.filter((s) => s.status === 'running').length
  return (
    <Collapsible open={open} onOpenChange={setOpen} className="shrink-0 border-b bg-muted/25 px-3 py-1.5 text-xs">
      <CollapsibleTrigger className="flex w-full items-center justify-between gap-2 text-left text-muted-foreground hover:text-foreground">
        <span className="inline-flex items-center gap-1.5 font-medium">
          <CpuIcon className="size-3.5 text-primary" />
          <span>后台子代理</span>
          <span className="font-mono text-[11px] tabular-nums">
            {running > 0 ? `${running} 运行中 / 共 ${subs.length}` : `${subs.length} 已结束`}
          </span>
        </span>
        <ChevronRightIcon className={cn('size-3.5 transition-transform', open && 'rotate-90')} />
      </CollapsibleTrigger>
      <CollapsibleContent className="mt-1.5 flex max-h-24 flex-wrap gap-1.5 overflow-y-auto pb-0.5">
        {subs.map((sa) => (
          <div
            key={sa.id}
            className={cn(
              'inline-flex max-w-full items-center gap-1.5 rounded-lg border px-2 py-1 text-[11px]',
              sa.status === 'running'
                ? 'border-(--rc-running)/35 bg-(--rc-running)/[0.06] text-foreground'
                : sa.status === 'error'
                  ? 'border-(--rc-error)/35 bg-(--rc-error)/[0.05] text-(--rc-error)'
                  : 'border-border bg-card text-muted-foreground',
            )}
            title={sa.description || sa.step || sa.name || sa.id}
          >
            {sa.status === 'running' ? (
              <Loader2Icon className="size-3 shrink-0 animate-spin text-(--rc-running)" />
            ) : sa.status === 'error' ? (
              <AlertCircleIcon className="size-3 shrink-0 text-(--rc-error)" />
            ) : (
              <CheckCircle2Icon className="size-3 shrink-0 text-(--rc-done)" />
            )}
            <span className="shrink-0 font-medium">{sa.name || '子代理'}</span>
            {(sa.description || sa.step) && <span className="max-w-44 truncate opacity-80">{sa.description || sa.step}</span>}
          </div>
        ))}
      </CollapsibleContent>
    </Collapsible>
  )
}

function ChannelWorkingRow({
  agent,
  author,
  label,
  since,
  lastEventAt,
  toolCount,
}: {
  agent: Agent
  author: string
  label: string
  since: number
  lastEventAt?: number
  toolCount?: number
}) {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    setNow(Date.now())
    const id = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(id)
  }, [since, lastEventAt])

  const sparkState = label.startsWith('工具:') ? 'tool' : 'think'
  const color = agentColor[agent] ?? 'var(--rc-running)'
  const elapsed = formatElapsedCompact(now - since)
  const hb = formatHeartbeat(lastEventAt, now)

  return (
    <div className="space-y-1.5 rounded-xl border border-dashed border-(--rc-running)/35 bg-(--rc-running)/[0.04] px-3 py-2 text-xs">
      <div className="flex items-center gap-2">
        <span className="inline-flex shrink-0 text-sm" style={{ color }}>
          {agent === 'claude' ? <Spark state={sparkState} /> : <DrawnSpark state={sparkState} />}
        </span>
        <AgentBadge agent={agent} />
        <span className="shrink-0 font-medium text-foreground">{author}</span>
        <span className="min-w-0 flex-1 truncate text-muted-foreground rc-shine" style={{ '--p': color } as CSSProperties} title={label}>
          {label}
        </span>
      </div>
      <div className="flex flex-wrap items-center justify-between gap-2 pl-6 font-mono text-[11px] text-muted-foreground tabular-nums">
        <div className="flex items-center gap-2">
          <span>已用 {elapsed}</span>
          {Boolean(toolCount && toolCount > 0) && (
            <>
              <span>·</span>
              <span>{toolCount} 次工具</span>
            </>
          )}
        </div>
        {hb.text && (
          <span className={cn(hb.quiet && 'text-(--rc-waiting)')}>
            {hb.quiet ? `等待模型输出 · ${hb.text}` : hb.text}
          </span>
        )}
      </div>
    </div>
  )
}

const ChatMessageRow = memo(function ChatMessageRow({
  msg,
  cwd,
  toolMode,
  thinkingOpen,
}: {
  msg: WorkflowMsg
  cwd?: string
  toolMode: ToolMode
  thinkingOpen: boolean
}) {
  if (msg.role === 'user') {
    return (
      <div className="flex justify-end">
        <div className="max-w-[88%] rounded-2xl rounded-br-md bg-muted px-3.5 py-2 text-sm whitespace-pre-wrap break-words text-foreground">
          {msg.text}
        </div>
      </div>
    )
  }

  if (msg.role === 'system') {
    return (
      <div
        className={cn(
          'rounded-xl border px-3 py-2 text-xs leading-relaxed',
          msg.isError
            ? 'border-(--rc-error)/35 bg-(--rc-error)/5 text-(--rc-error)'
            : 'border-border bg-muted/35 text-muted-foreground',
        )}
      >
        {msg.text}
      </div>
    )
  }

  if (msg.role === 'tool') {
    const info = parseWorkflowTool(msg.toolName, msg.text, cwd)
    return <WorkflowToolCard key={toolMode} info={info} defaultOpen={toolMode === 'expanded'} full={toolMode === 'expanded'} />
  }

  if (msg.role === 'thinking') {
    return (
      <details key={String(thinkingOpen)} open={thinkingOpen} className="rounded-lg border border-dashed bg-muted/20 px-3 py-1.5 text-xs text-muted-foreground">
        <summary className="cursor-pointer select-none">思考过程</summary>
        <div className="mt-1.5 whitespace-pre-wrap">{msg.text}</div>
      </details>
    )
  }

  const { body, plan } = splitPlanBlock(msg.text || '')
  return (
    <div className="space-y-1">
      <div className="flex items-center gap-1.5 text-[11px] text-muted-foreground">
        {msg.agent && <AgentBadge agent={msg.agent} />}
        {msg.author && <span className="font-medium text-foreground">{msg.author}</span>}
        <span>{timeAgo(msg.at)}</span>
        {msg.streaming && <Loader2Icon className="size-3 animate-spin text-(--rc-running)" />}
      </div>
      <div className="min-w-0 space-y-2">
        {(body || !plan) && (
          <Markdown text={body || (msg.streaming ? '…' : '')} streaming={msg.streaming} className="text-sm leading-relaxed" />
        )}
        {plan && <PlanBlockFold raw={plan.raw} closed={plan.closed} streaming={Boolean(msg.streaming)} />}
      </div>
    </div>
  )
})

// 架构师回复末尾的 <wf-plan> 是给引擎解析的机读 JSON（动辄几十 KB），直接按 Markdown 渲染会把对话刷成一大片 JSON：
// 对话里只留它前后的说明文字，JSON 收进默认折叠的块里（展开时才渲染），结构化方案看「产物」里的 02-arch.md / 03-plan.json。
// 规划块起点取最后一个独占行首的 <wf-plan>：正文里行内提到的 `<wf-plan>` 不算（与服务端 planBlockStart 同规则）。
function planBlockStart(text: string): number {
  let last = -1
  for (const m of text.matchAll(/(^|\n)[ \t]*<wf-plan>/g)) last = m.index + m[0].length - '<wf-plan>'.length
  if (last >= 0) return last
  const end = text.lastIndexOf('</wf-plan>')
  return end >= 0 ? text.lastIndexOf('<wf-plan>', end) : -1
}

function splitPlanBlock(text: string): { body: string; plan: { raw: string; closed: boolean } | null } {
  const open = planBlockStart(text)
  if (open < 0) return { body: text, plan: null }
  const start = open + '<wf-plan>'.length
  const close = text.indexOf('</wf-plan>', start)
  const raw = (close >= 0 ? text.slice(start, close) : text.slice(start)).trim()
  const after = close >= 0 ? text.slice(close + '</wf-plan>'.length).trim() : ''
  const body = [text.slice(0, open).trim(), after].filter(Boolean).join('\n\n')
  return { body, plan: { raw, closed: close >= 0 } }
}

function PlanBlockFold({ raw, closed, streaming }: { raw: string; closed: boolean; streaming: boolean }) {
  const [open, setOpen] = useState(false)
  const size = raw.length >= 1024 ? `${(raw.length / 1024).toFixed(1)} KB` : `${raw.length} 字符`
  return (
    <details
      open={open}
      onToggle={(e) => setOpen(e.currentTarget.open)}
      className="rounded-lg border border-dashed bg-muted/20 px-3 py-1.5 text-xs text-muted-foreground"
    >
      <summary className="cursor-pointer select-none">
        {closed
          ? `规划块 <wf-plan>（JSON · ${size}），拆分结果见「产物」`
          : streaming
            ? `正在输出规划块 <wf-plan>…（${size}）`
            : `规划块 <wf-plan> 中途断开，未输出完（${size}），以后面的回复为准`}
      </summary>
      {open && (
        <pre className="mt-1.5 max-h-96 overflow-auto font-mono text-[11px] leading-relaxed break-all whitespace-pre-wrap">{raw}</pre>
      )}
    </details>
  )
}

function PermissionBanner({ taskId, perm, onJump }: { taskId: string; perm: WorkflowPermissionReq; onJump?: () => void }) {
  const [busy, setBusy] = useState(false)
  const rules = perm.allowRules ?? []
  const hasAllowRules = rules.length > 0
  const supportsPermanent = Boolean(perm.canPermanent && hasAllowRules)
  const decide = async (allow: boolean, permanent = false) => {
    setBusy(true)
    try {
      await workflowApi.respondPermission(taskId, perm.id, allow, '', permanent)
      if (!allow) {
        toast.success('已拒绝操作')
      } else if (permanent) {
        toast.success('已永久放行并写入全局只读白名单，正在恢复继续执行')
      } else if (supportsPermanent) {
        toast.success('已临时放行（本次任务有效），正在恢复继续执行')
      } else if (hasAllowRules) {
        toast.success('已在本会话放行上述命令前缀，正在恢复继续执行')
      } else {
        toast.success('已放行操作')
      }
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e))
    } finally {
      setBusy(false)
    }
  }
  return (
    <div className="rounded-xl border border-(--rc-waiting)/50 bg-card p-3 text-xs">
      <div className="flex items-center justify-between gap-2">
        <div className="flex min-w-0 items-center gap-1.5 font-medium text-(--rc-waiting)">
          <ShieldAlertIcon className="size-3.5 shrink-0" />
          <span className="truncate">
            {perm.unitId ? `[${perm.unitId}] ` : ''}权限审批 · {perm.tool}
          </span>
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          {onJump && (
            <Button size="xs" variant="ghost" onClick={onJump}>
              定位对话
            </Button>
          )}
          <AgentBadge agent={perm.agent} />
        </div>
      </div>
      <p className="mt-1.5 rounded-md bg-muted/45 px-2.5 py-1.5 font-mono text-foreground break-all">{perm.summary}</p>
      {hasAllowRules && (
        <div className="mt-2 space-y-1 text-[11px] text-muted-foreground">
          <div className="flex flex-wrap items-center gap-1.5">
            <span>拟放行命令前缀：</span>
            {rules.map((r) => (
              <code key={r} className="rounded bg-muted px-1.5 py-0.5 font-mono text-foreground ring-1 ring-border">
                {r}
              </code>
            ))}
          </div>
          <p>
            {supportsPermanent
              ? '临时放行仅本次编排任务有效；永久放行将写入全局工作流只读白名单并自动恢复继续执行。'
              : '本会话放行仅在当前开发会话内允许上述命令前缀（不写入全局只读白名单）并自动恢复继续执行。'}
          </p>
        </div>
      )}
      <div className="mt-2.5 flex flex-wrap items-center gap-2">
        {supportsPermanent && (
          <Button
            size="xs"
            variant="outline"
            disabled={busy}
            title={`写入全局工作流只读白名单（${rules.join('、')}），以后所有编排任务的 plan 只读阶段自动允许`}
            onClick={() => void decide(true, true)}
          >
            <ShieldCheckIcon className="size-3" /> 永久放行
          </Button>
        )}
        <div className="ml-auto flex items-center gap-2">
          <Button size="xs" variant="outline" disabled={busy} onClick={() => void decide(false, false)}>
            <XIcon className="size-3" /> 拒绝
          </Button>
          <Button
            size="xs"
            variant="default"
            disabled={busy}
            title={
              supportsPermanent
                ? '仅对当前编排任务生效，不写入全局配置'
                : hasAllowRules
                  ? '仅对当前开发会话生效，不写入全局配置'
                  : undefined
            }
            onClick={() => void decide(true, false)}
          >
            <CheckIcon className="size-3" /> {supportsPermanent ? '临时放行' : hasAllowRules ? '本会话放行' : '允许执行'}
          </Button>
        </div>
      </div>
    </div>
  )
}

function GateActionBar({
  task,
  onTaskChange,
  onRefresh,
  onSelectChannel,
}: {
  task: WorkflowTask
  onTaskChange: (t: WorkflowTask) => void
  onRefresh: () => Promise<void>
  onSelectChannel?: (ch: string, tab?: InspectorTab) => void
}) {
  const [specText, setSpecText] = useState(task.specSummary || task.rawPrompt)
  const [showSpecEditor, setShowSpecEditor] = useState(false)
  const specDirtyRef = useRef(false)
  const lastTaskIdRef = useRef(task.id)
  const [tier, setTier] = useState(task.suggestedTier || (task.tier === 'auto' ? 'standard' : task.tier) || 'standard')
  // 测试命令授权严格绑定 task.id + planDigest，方案变更/重规划后立即自动失效，防止旧方案授权静默继承到新方案
  const [approvedPlanKey, setApprovedPlanKey] = useState('')
  const [cleanupMerge, setCleanupMerge] = useState(true)
  const [stopping, setStopping] = useState(false) // 不和 busy 共用：直接快进时合入请求还没返回，也要能点停止
  const [acceptanceNote, setAcceptanceNote] = useState('')
  const [busy, setBusy] = useState(false)

  useEffect(() => {
    if (lastTaskIdRef.current !== task.id) {
      lastTaskIdRef.current = task.id
      specDirtyRef.current = false
      setSpecText(task.specSummary || task.rawPrompt)
      setAcceptanceNote('')
      return
    }
    if (!specDirtyRef.current) {
      setSpecText(task.specSummary || task.rawPrompt)
    }
  }, [task.id, task.specSummary, task.rawPrompt])

  useEffect(() => {
    if (task.suggestedTier) setTier(task.suggestedTier)
  }, [task.suggestedTier])

  const handleActionError = (e: unknown, forceRefresh = false) => {
    const msg = e instanceof Error ? e.message : String(e)
    toast.error(msg)
    if (
      forceRefresh ||
      msg.includes('期望版本') ||
      msg.includes('仍在生成') ||
      msg.includes('状态已更新') ||
      msg.includes('状态已变更') ||
      msg.includes('主线分支') ||
      msg.includes('主工作区')
    ) {
      void onRefresh()
    }
  }

  if (isTaskArchived(task)) return null

  if (task.status === 'awaiting_confirm') {
    const pmGenerating = Boolean(task.channelActivity?.pm)
    const latestPMSpec = extractLatestPMSpecCandidate(task.messages?.pm)
    const specTrim = specText.trim()
    const rawTrim = task.rawPrompt.trim()
    const specNeedsPMRescue =
      !pmGenerating &&
      Boolean(latestPMSpec) &&
      latestPMSpec !== specTrim &&
      (specTrim === rawTrim || Boolean(task.lastError))
    // PM 没有任何产出时不能拿原始需求直接确认；自己改写过规格才放行（与服务端同规则）
    const pmNoSpec = !pmGenerating && !task.specSummary?.trim()
    const confirmBlocked = pmGenerating || (pmNoSpec && (!specTrim || specTrim === rawTrim))
    const continuePM = async () => {
      setBusy(true)
      try {
        onTaskChange(await workflowApi.sendMessage(task.id, 'pm', PM_CONTINUE_PROMPT))
        onSelectChannel?.('pm', 'chat')
      } catch (e) {
        handleActionError(e)
      } finally {
        setBusy(false)
      }
    }
    const specLenLabel = specTrim.length >= 1000 ? `${(specTrim.length / 1000).toFixed(1)}k 字` : `${specTrim.length} 字`

    const confirmSpec = async () => {
      setBusy(true)
      try {
        const updated = await workflowApi.confirmSpec(task.id, {
          expectedVersion: task.version,
          specText: specText.trim() || task.rawPrompt,
          tier,
        })
        onTaskChange(updated)
        onSelectChannel?.('architect', 'chat')
        toast.success('需求已确认，已自动切换至架构师实时视图')
      } catch (e) {
        handleActionError(e)
      } finally {
        setBusy(false)
      }
    }
    return (
      <div className="shrink-0 max-h-[45vh] space-y-2.5 overflow-y-auto border-t border-(--rc-waiting)/40 bg-(--rc-waiting)/[0.04] p-3">
        <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
          <span className="inline-flex items-center gap-1.5 font-medium text-(--rc-waiting)">
            {pmGenerating ? <Loader2Icon className="size-3.5 shrink-0 animate-spin" /> : <AlertCircleIcon className="size-3.5 shrink-0" />}
            <span>
              {pmGenerating
                ? '产品经理正在回复，完成后可确认需求'
                : pmNoSpec
                  ? '产品经理还没有产出需求规格，请让它继续，或自己编辑规格后确认'
                  : '待确认需求规格（可继续与 PM 沟通或编辑）'}
            </span>
          </span>
          <div className="flex items-center gap-1.5">
            <Button
              size="xs"
              variant="ghost"
              className="text-muted-foreground hover:text-foreground tabular-nums"
              onClick={() => setShowSpecEditor((v) => !v)}
            >
              <ChevronRightIcon className={cn('size-3.5 transition-transform', showSpecEditor && 'rotate-90')} />
              {showSpecEditor ? '收起规格' : `查看/编辑规格 (${specLenLabel})`}
            </Button>
            <Select value={tier} onValueChange={setTier}>
              <SelectTrigger className="h-7 w-28 text-xs">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="fast">快速直出</SelectItem>
                <SelectItem value="standard">标准流水线</SelectItem>
                <SelectItem value="parallel">多特性并发</SelectItem>
              </SelectContent>
            </Select>
          </div>
        </div>
        {specNeedsPMRescue && (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-(--rc-waiting)/40 bg-background/85 px-2.5 py-2 text-[11px] text-(--rc-waiting)">
            <span>
              {specTrim === rawTrim
                ? '当前规格只包含原始一句话，未带入 PM 已整理的长方案，架构师可能会重复扫描。'
                : '检测到 PM 对话中已有更新的方案回复，可一键填入并核对。'}
            </span>
            <Button
              size="xs"
              variant="outline"
              onClick={() => {
                specDirtyRef.current = true
                setSpecText(latestPMSpec)
                setShowSpecEditor(true)
              }}
            >
              填入 PM 最新方案
            </Button>
          </div>
        )}
        {showSpecEditor && (
          <Textarea
            rows={5}
            value={specText}
            onChange={(e) => {
              specDirtyRef.current = true
              setSpecText(e.target.value)
            }}
            className="field-sizing-fixed h-36 max-h-60 min-h-20 resize-y overflow-y-auto bg-background md:text-xs"
            placeholder="确认交给架构师的需求摘要…"
          />
        )}
        <div className="flex justify-end gap-2">
          {pmNoSpec && (
            <Button size="sm" variant="outline" disabled={busy} onClick={() => void continuePM()}>
              <PlayIcon className="size-3.5" />
              让产品经理继续
            </Button>
          )}
          <Button size="sm" variant="cta" disabled={busy || confirmBlocked} onClick={() => void confirmSpec()}>
            {busy ? <Loader2Icon className="size-3.5 animate-spin" /> : <CheckIcon className="size-3.5" />}
            确认需求并交给架构师
          </Button>
        </div>
      </div>
    )
  }

  if (task.status === 'awaiting_plan_approval') {
    const architectGenerating = Boolean(task.channelActivity?.architect)
    const planKey = task.planDigest ? `${task.id}:${task.planDigest}` : ''
    const approveSuggested = Boolean(planKey && approvedPlanKey === planKey)
    const suggestedItems = task.units.flatMap((u) =>
      (u.suggestedTests ?? [])
        .filter((st) => Array.isArray(st?.argv) && st.argv.length > 0)
        .map((st, idx) => ({
          key: `${u.id}-${idx}`,
          unitId: u.id,
          cwd: st.cwd || '.',
          cmd: st.argv.join(' '),
        })),
    )
    const approvePlan = async () => {
      setBusy(true)
      try {
        const updated = await workflowApi.approvePlan(task.id, {
          expectedVersion: task.version,
          planDigest: task.planDigest,
          approveAllSuggestedTests: Boolean(planKey && approvedPlanKey === planKey),
        })
        onTaskChange(updated)
        toast.success('计划已批准，开始按依赖 DAG 并发调度开发')
      } catch (e) {
        handleActionError(e)
      } finally {
        setBusy(false)
      }
    }
    return (
      <div className="shrink-0 max-h-[45vh] space-y-2.5 overflow-y-auto border-t border-(--rc-waiting)/40 bg-(--rc-waiting)/[0.04] p-3 text-xs">
        <div className="flex items-center justify-between gap-2">
          <span className="inline-flex items-center gap-1.5 font-medium text-(--rc-waiting)">
            {architectGenerating ? <Loader2Icon className="size-3.5 shrink-0 animate-spin" /> : <AlertCircleIcon className="size-3.5 shrink-0" />}
            {architectGenerating ? '架构师正在回复，完成后可批准计划' : '架构师计划待审批'} · {task.features.length} 特性 / {task.units.length} 单元
          </span>
          <span className="font-mono text-muted-foreground tabular-nums">并发上限 {task.roleConfig.maxConcurrentAgents}</span>
        </div>
        {suggestedItems.length > 0 && (
          <div className="space-y-2 rounded-lg border bg-background/80 p-2.5">
            <label className="flex cursor-pointer items-center gap-2 text-foreground">
              <Checkbox
                checked={approveSuggested}
                onCheckedChange={(v) => setApprovedPlanKey(v === true && planKey ? planKey : '')}
              />
              <span className="font-medium">我已核对并批准以下 {suggestedItems.length} 条架构师建议的测试命令（默认不启用）</span>
            </label>
            <ul className="max-h-28 space-y-1 overflow-y-auto pl-6 font-mono text-[11px] text-muted-foreground">
              {suggestedItems.map((it) => (
                <li key={it.key} className="break-all">
                  <span className="text-foreground">{it.unitId}</span>
                  <span className="mx-1 opacity-60">({it.cwd})</span>
                  <code>{it.cmd}</code>
                </li>
              ))}
            </ul>
          </div>
        )}
        <div className="flex justify-end">
          <Button size="sm" variant="cta" disabled={busy || architectGenerating} onClick={() => void approvePlan()}>
            {busy ? <Loader2Icon className="size-3.5 animate-spin" /> : <PlayIcon className="size-3.5" />}
            批准计划并启动并行开发
          </Button>
        </div>
      </div>
    )
  }

  if (task.status === 'paused' && task.pauseKind === 'hold') {
    const openBlockingGaps = (task.pmOpenGaps ?? []).filter((g) => g.status === 'open' && g.severity === 'blocking')
    const archBlockers = task.finalBlockers ?? []
    const isPMBudgetHold = task.holdSource === 'pm_budget'
    const isBothHold = task.holdSource === 'both'
    const headline = isPMBudgetHold
      ? `第 ${task.pmReviewRound ?? 1} 轮 PM 需求复审达自动补差上限 · 待人工裁决`
      : isBothHold
        ? '架构终验持续阻断且 PM 仍有需求缺失（达自动补差上限）· 待人工裁决'
        : '架构师终验持续阻断（已达自动补差上限）· 待人工裁决'

    const runAcceptanceAction = async (
      action: 'waive_and_merge' | 'continue_minor_fix' | 'continue_major_replan' | 'reverify',
    ) => {
      if (action === 'waive_and_merge') {
        const ok = await confirm({
          title: '忽略剩余需求复审缺口并放行合入？',
          subject: openBlockingGaps.length > 0 ? `将忽略 ${openBlockingGaps.length} 项未关闭阻断缺口` : task.title,
          description: '架构师技术集成终验已通过。确认后将把剩余 PM 缺口标记为已放行，并进入主线合入确认步骤（不会跳过合入主线确认）。',
          action: '确认放行进入合入',
        })
        if (!ok) return
      }
      setBusy(true)
      try {
        const updated = await workflowApi.acceptanceAction(task.id, {
          expectedVersion: task.version,
          action,
          note: acceptanceNote.trim() || undefined,
        })
        setAcceptanceNote('')
        onTaskChange(updated)
        if (action === 'waive_and_merge') {
          toast.success('已放行进入主线合入确认')
        } else if (action === 'continue_minor_fix') {
          toast.success('已创建快修单元并派遣程序员修复')
        } else if (action === 'continue_major_replan') {
          onSelectChannel?.('architect', 'chat')
          toast.success('已移交架构师基于集成分支增量拆解')
        } else {
          toast.success('已重新启动全量集成验证与复审')
        }
      } catch (e) {
        handleActionError(e)
      } finally {
        setBusy(false)
      }
    }

    return (
      <div className="shrink-0 max-h-[52vh] space-y-2.5 overflow-y-auto border-t border-(--rc-waiting)/40 bg-(--rc-waiting)/[0.04] p-3 text-xs">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <span className="inline-flex items-center gap-1.5 font-medium text-(--rc-waiting)">
            <AlertCircleIcon className="size-3.5 shrink-0" />
            {headline}
          </span>
          <div className="flex items-center gap-1.5">
            {task.pmReviewArtifactId && (
              <button
                type="button"
                onClick={() => onSelectChannel?.('pm', 'chat')}
                className="rounded-md px-2 py-0.5 text-[11px] text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
              >
                查看 PM 报告
              </button>
            )}
            {task.acceptArtifactId && (
              <button
                type="button"
                onClick={() => onSelectChannel?.('architect', 'chat')}
                className="rounded-md px-2 py-0.5 text-[11px] text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
              >
                查看架构报告
              </button>
            )}
          </div>
        </div>

        {archBlockers.length > 0 && (
          <ul className="space-y-1 rounded-lg border bg-background/80 p-2.5 text-foreground">
            <li className="text-[11px] font-medium text-(--rc-waiting)">架构终验阻断项（{archBlockers.length}）</li>
            {archBlockers.map((blk, i) => (
              <li key={i} className="leading-relaxed text-muted-foreground">
                · {blk}
              </li>
            ))}
          </ul>
        )}

        {openBlockingGaps.length > 0 && (
          <ul className="space-y-1.5 rounded-lg border bg-background/80 p-2.5">
            <li className="text-[11px] font-medium text-(--rc-waiting) tabular-nums">
              未关闭需求复审缺口（{openBlockingGaps.length}）
            </li>
            {openBlockingGaps.map((g) => (
              <li key={g.id} className="space-y-0.5 text-foreground">
                <div className="flex flex-wrap items-baseline gap-1.5">
                  <span className="font-mono text-[11px] text-muted-foreground">{g.id}</span>
                  <span className="font-medium">{g.title}</span>
                  {g.specRef && <span className="text-[11px] text-muted-foreground">（{g.specRef}）</span>}
                </div>
                {g.evidence && <p className="line-clamp-2 text-[11px] text-muted-foreground">{g.evidence}</p>}
              </li>
            ))}
          </ul>
        )}

        <Input
          value={acceptanceNote}
          onChange={(e) => setAcceptanceNote(e.target.value)}
          disabled={busy}
          placeholder="可选：补充给程序员或架构师的补差指示…"
          className="h-8 bg-background md:text-xs"
        />

        <div className="flex flex-wrap items-center justify-end gap-2">
          {isPMBudgetHold ? (
            <>
              <Button size="sm" variant="ghost" disabled={busy} onClick={() => void runAcceptanceAction('waive_and_merge')}>
                忽略剩余项并放行合入
              </Button>
              <Button size="sm" variant="outline" disabled={busy} onClick={() => void runAcceptanceAction('continue_major_replan')}>
                交架构师增量拆解
              </Button>
              <Button size="sm" variant="cta" disabled={busy} onClick={() => void runAcceptanceAction('continue_minor_fix')}>
                {busy ? <Loader2Icon className="size-3.5 animate-spin" /> : <WrenchIcon className="size-3.5" />}
                派程序员再修一轮
              </Button>
            </>
          ) : (
            <>
              <Button size="sm" variant="outline" disabled={busy} onClick={() => void runAcceptanceAction('reverify')}>
                <RefreshCwIcon className="size-3.5" />
                重新集成验证
              </Button>
              <Button size="sm" variant="cta" disabled={busy} onClick={() => void runAcceptanceAction('continue_major_replan')}>
                {busy ? <Loader2Icon className="size-3.5 animate-spin" /> : <PlayIcon className="size-3.5" />}
                交架构师增量补差
              </Button>
            </>
          )}
        </div>
      </div>
    )
  }

  if (task.status === 'awaiting_merge') {
    const liveBaseSha = task.currentBaseSha || task.baseSha
    const baseMoved = Boolean(task.currentBaseSha && task.currentBaseSha !== task.baseSha)
    const testsConfigured = (task.roleConfig.testSteps?.length ?? 0) > 0
    const pmPassed = task.pmReviewVerdict === 'approve'
    const pmWaived = task.pmReviewVerdict === 'waived'
    const mergeHeadline = pmPassed
      ? testsConfigured
        ? `集成测试、架构终验与第 ${task.pmReviewRound ?? 1} 轮 PM 需求复审通过，可合入 ${task.baseBranch}`
        : `架构终验与第 ${task.pmReviewRound ?? 1} 轮 PM 需求复审通过，可合入 ${task.baseBranch}`
      : pmWaived
        ? `架构终验通过（PM 复审剩余项已人工放行），可合入 ${task.baseBranch}`
        : testsConfigured
          ? `集成测试与架构终验通过，可合入主线 ${task.baseBranch}`
          : `架构终验通过（未配置自动化测试），可合入主线 ${task.baseBranch}`
    const mergeMain = async () => {
      setBusy(true)
      try {
        const updated = await workflowApi.mergeMain(task.id, {
          expectedVersion: task.version,
          cleanup: cleanupMerge,
        })
        onTaskChange(updated)
        if (updated.status === 'merging') {
          toast.success('已派合入子代理处理，完成后会通知你')
          onSelectChannel?.('merger', 'chat')
        } else if (updated.cleanupWarning) {
          toast.warning(updated.cleanupWarning)
        } else {
          toast.success(`已合入主线分支 ${task.baseBranch}`)
        }
      } catch (e) {
        handleActionError(e, true)
      } finally {
        setBusy(false)
      }
    }
    return (
      <div className="shrink-0 max-h-[45vh] space-y-2.5 overflow-y-auto border-t border-(--rc-done)/40 bg-(--rc-done)/[0.04] p-3 text-xs">
        <div className="space-y-1">
          <div className="flex items-center justify-between gap-2">
            <span className="inline-flex items-center gap-1.5 font-medium text-(--rc-done)">
              <GitMergeIcon className="size-3.5" />
              {mergeHeadline}
            </span>
          </div>
          {task.finalSummary && <p className="text-muted-foreground">架构：{task.finalSummary}</p>}
          {task.pmReviewSummary && <p className="text-muted-foreground">产品：{task.pmReviewSummary}</p>}
          {baseMoved && (
            <p className="rounded-md bg-(--rc-waiting)/12 px-2 py-1 text-(--rc-waiting) tabular-nums">
              {task.baseBranch} 已从 {task.baseSha.slice(0, 8)} 前进到 {liveBaseSha.slice(0, 8)}，合入时会派子代理并到最新主线并解决冲突。
            </p>
          )}
          {task.lastError && (
            <p className="rounded-md bg-(--rc-error)/8 px-2 py-1.5 font-mono text-(--rc-error) break-all">
              {task.lastError}
            </p>
          )}
        </div>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <label className="flex cursor-pointer items-center gap-2 text-muted-foreground">
            <Checkbox checked={cleanupMerge} onCheckedChange={(v) => setCleanupMerge(v === true)} />
            <span>合入后清理临时分支与 worktree</span>
          </label>
          <Button size="sm" variant="cta" disabled={busy} onClick={() => void mergeMain()}>
            {busy ? <Loader2Icon className="size-3.5 animate-spin" /> : <GitMergeIcon className="size-3.5" />}
            合入 {task.baseBranch}
          </Button>
        </div>
      </div>
    )
  }

  if (task.status === 'merging') {
    const stopMerge = async () => {
      setStopping(true)
      try {
        const updated = await workflowApi.control(task.id, 'stop_merge')
        onTaskChange(updated)
        if (updated.status === 'completed') toast.success(`停止前已经写入主线，${task.baseBranch} 合入完成`)
        else toast.success('已停止合入，主线没有变动')
      } catch (e) {
        handleActionError(e, true)
      } finally {
        setStopping(false)
      }
    }
    return (
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-t border-(--rc-running)/40 bg-(--rc-running)/[0.05] px-3 py-2 text-xs">
        <span className="inline-flex min-w-0 items-center gap-1.5">
          <Loader2Icon className="size-3.5 shrink-0 animate-spin text-(--rc-running)" />
          <span>正在独立 worktree 里合入 {task.baseBranch}</span>
        </span>
        <Button size="sm" variant="outline" disabled={stopping} onClick={() => void stopMerge()}>
          停止合入
        </Button>
      </div>
    )
  }

  if (task.status === 'completed' && (task.cleanupWarning || task.mergeSummary)) {
    return (
      <div className="shrink-0 space-y-1.5 border-t bg-muted/20 px-3 py-2 text-xs">
        {task.mergeSummary && <p className="break-words text-muted-foreground">合入说明：{task.mergeSummary}</p>}
        {task.cleanupWarning && <p className="break-words text-(--rc-waiting)">{task.cleanupWarning}</p>}
      </div>
    )
  }

  return null
}

// ============================================================================
// L4 审查与原生子代理详情（严格区隔：开发原生子代理 / 多方独立审查 / 历史回退分支）
// ============================================================================

function UnitReviewInspector({
  task,
  unit,
  busyAction,
  onUnitAction,
}: {
  task: WorkflowTask
  unit: WorkflowUnit
  busyAction: boolean
  onUnitAction: (
    unitId: string,
    action: 'retry' | 'takeover' | 'release_takeover' | 'submit_review' | 'redesign' | 'force_approve' | 'resume_terminal',
    redesignPlan?: string,
    extra?: { expectedCandidateSha?: string; expectedGeneration?: number },
  ) => Promise<void>
}) {
  const [redesignText, setRedesignText] = useState('')
  const [showRedesign, setShowRedesign] = useState(false)
  const devEp = unit.devOverride ?? task.roleConfig.developer
  const canMutateUnits = !isTaskArchived(task) && (task.status === 'executing' || task.status === 'paused')
  const rounds = unit.rounds ?? []
  const subagents = unit.nativeSubagents ?? []
  const attempts = unit.supersededAttempts ?? []

  return (
    <div className="min-h-0 flex-1 space-y-4 overflow-y-auto p-3.5 text-xs">
      {/* 1. 单元状态与快捷控制 */}
      <div className="rounded-xl border bg-card p-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <span className="font-mono font-semibold text-foreground">{unit.id}</span>
            <Badge variant="outline">{UNIT_STATUS_LABEL[unit.status] ?? unit.status}</Badge>
            <span className="font-mono text-muted-foreground tabular-nums">
              Attempt {unit.attempt} · Round {unit.currentRound}
            </span>
          </div>
          <div className="flex items-center gap-1.5 text-muted-foreground">
            <AgentBadge agent={devEp.agent} />
            <span className="font-mono">{devEp.model || '默认'}</span>
          </div>
        </div>
        {unit.waitingReason && (
          <p className="mt-2 rounded-lg bg-(--rc-waiting)/10 px-2.5 py-1.5 text-(--rc-waiting)">{unit.waitingReason}</p>
        )}
        {unit.lastError && (
          <p className="mt-2 rounded-lg bg-(--rc-error)/8 px-2.5 py-1.5 font-mono text-(--rc-error) break-all">{unit.lastError}</p>
        )}
        {unit.branchName && (
          <div className="mt-2 flex flex-wrap items-center gap-2 font-mono text-[11px] text-muted-foreground">
            <span className="inline-flex items-center gap-1">
              <GitBranchIcon className="size-3" />
              {unit.branchName}
            </span>
            {unit.candidateSha && <span>HEAD {unit.candidateSha.slice(0, 8)}</span>}
          </div>
        )}

        {isUnitBlocked(unit.status) && canMutateUnits && (
          <div className="mt-3 space-y-2 border-t pt-2.5">
            <div className="flex flex-wrap gap-1.5">
              {unit.humanTakeover ? (
                <Button size="xs" variant="default" disabled={busyAction} onClick={() => void onUnitAction(unit.id, 'submit_review')}>
                  <SearchCheckIcon className="size-3" /> 交回复查
                </Button>
              ) : (
                <Button size="xs" variant="default" disabled={busyAction} onClick={() => void onUnitAction(unit.id, 'retry')}>
                  <RotateCcwIcon className="size-3" /> 重试本轮
                </Button>
              )}
              <Button size="xs" variant="outline" disabled={busyAction} onClick={() => setShowRedesign((v) => !v)}>
                <RefreshCwIcon className="size-3" /> 非破坏式重设方案
              </Button>
              <Button
                size="xs"
                variant="outline"
                disabled={busyAction || unit.status === 'merge_conflict' || !unit.candidateSha}
                title={
                  unit.status === 'merge_conflict'
                    ? '存在未解合并冲突，请先解决冲突并提交'
                    : !unit.candidateSha
                      ? '尚无已锁定的候选提交'
                      : '跳过当前阻断状态，合入已锁定的候选提交'
                }
                onClick={async () => {
                  const snapSha = unit.candidateSha
                  const snapGen = unit.generation
                  const ok = await confirm({
                    title: '强制放行该单元？',
                    subject: `${unit.id} · ${unit.title} (${snapSha ? snapSha.slice(0, 8) : ''})`,
                    description: '将跳过当前阻断状态，直接将该单元的已锁定候选提交合并进任务集成分支（不会自动提交未审改动或冲突标记）。',
                    action: '强制放行',
                  })
                  if (ok) void onUnitAction(unit.id, 'force_approve', undefined, { expectedCandidateSha: snapSha, expectedGeneration: snapGen })
                }}
              >
                <CheckIcon className="size-3" /> 强制放行
              </Button>
            </div>
            {showRedesign && (
              <div className="space-y-2 rounded-lg bg-muted/40 p-2.5">
                <Textarea
                  rows={2}
                  value={redesignText}
                  onChange={(e) => setRedesignText(e.target.value)}
                  placeholder="输入新的实现方案或避坑指导（将基于干净 checkpoint 创建 Attempt +1，旧分支自动留档）…"
                  className="field-sizing-fixed max-h-36 min-h-16 resize-y overflow-y-auto bg-background md:text-xs"
                />
                <div className="flex justify-end gap-1.5">
                  <Button size="xs" variant="ghost" onClick={() => setShowRedesign(false)}>
                    取消
                  </Button>
                  <Button
                    size="xs"
                    variant="default"
                    disabled={busyAction}
                    onClick={() => {
                      void onUnitAction(unit.id, 'redesign', redesignText.trim())
                      setShowRedesign(false)
                      setRedesignText('')
                    }}
                  >
                    创建 Attempt {unit.attempt + 1}
                  </Button>
                </div>
              </div>
            )}
          </div>
        )}
      </div>

      {/* 2. 开发代理原生子代理（Native Subagents） */}
      <div className="space-y-2">
        <h3 className="flex items-center gap-1.5 font-medium text-muted-foreground">
          <CpuIcon className="size-3.5" />
          开发代理派生子代理（{subagents.length}）
        </h3>
        {subagents.length === 0 ? (
          <p className="rounded-xl bg-muted/35 px-3 py-2.5 text-muted-foreground">当前开发会话尚未派生原生子代理。</p>
        ) : (
          <div className="space-y-1.5">
            {subagents.map((sa) => (
              <div key={sa.id} className="flex items-center justify-between gap-2 rounded-xl border bg-card px-3 py-2">
                <div className="min-w-0">
                  <div className="truncate font-medium text-foreground">{sa.name || sa.id}</div>
                  {sa.description && <div className="truncate text-[11px] text-muted-foreground">{sa.description}</div>}
                </div>
                <Badge variant={sa.status === 'done' ? 'secondary' : 'outline'} className="shrink-0">
                  {sa.status === 'running' ? '运行中' : sa.status === 'done' ? '已完成' : '异常'}
                </Badge>
              </div>
            ))}
          </div>
        )}
      </div>

      {/* 3. 多方独立审查轮次 */}
      <div className="space-y-2.5">
        <h3 className="flex items-center gap-1.5 font-medium text-muted-foreground">
          <ShieldCheckIcon className="size-3.5" />
          多方独立审查记录（{rounds.length} 轮）
        </h3>
        {rounds.length === 0 ? (
          <p className="rounded-xl bg-muted/35 px-3 py-2.5 text-muted-foreground">尚未进入多方审查阶段。</p>
        ) : (
          [...rounds].reverse().map((rd) => (
            <div key={`${rd.attempt}-${rd.round}`} className="space-y-2.5 rounded-xl border bg-card p-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <span className="font-mono font-medium text-foreground tabular-nums">
                  Attempt {rd.attempt} · Round {rd.round}
                </span>
                <div className="flex items-center gap-1.5 tabular-nums">
                  {rd.p0Count > 0 && <Badge variant="destructive">{rd.p0Count} P0</Badge>}
                  {rd.p1Count > 0 && (
                    <span className="rounded-full bg-(--rc-waiting)/15 px-2 py-0.5 font-medium text-(--rc-waiting)">
                      {rd.p1Count} P1
                    </span>
                  )}
                  {rd.p2Count > 0 && <Badge variant="secondary">{rd.p2Count} P2</Badge>}
                  {rd.verdict && <Badge variant="outline">{rd.verdict}</Badge>}
                  {rd.archGuidance && (
                    <Badge variant="outline" className="gap-1 border-primary/40 text-primary">
                      <BotIcon className="size-3" />
                      架构师介入
                    </Badge>
                  )}
                </div>
              </div>

              {rd.reviews && rd.reviews.length > 0 && (
                <div className="grid gap-2">
                  {rd.reviews.map((rv) => (
                    <div key={rv.slotId} className="rounded-lg bg-muted/35 p-2.5">
                      <div className="flex items-center justify-between gap-2">
                        <div className="flex items-center gap-1.5">
                          <AgentBadge agent={rv.agent} />
                          <span className="font-medium text-foreground">{rv.slotName}</span>
                          {rv.model && <span className="font-mono text-[11px] text-muted-foreground">{rv.model}</span>}
                        </div>
                        <span
                          className={cn(
                            'rounded-full px-2 py-0.5 text-[11px] font-medium',
                            rv.status === 'error'
                              ? 'bg-(--rc-error)/12 text-(--rc-error)'
                              : rv.verdict === 'approve'
                                ? 'bg-(--rc-done)/12 text-(--rc-done)'
                                : rv.verdict === 'rollback_and_redesign'
                                  ? 'bg-(--rc-waiting)/15 text-(--rc-waiting)'
                                  : 'bg-muted text-muted-foreground',
                          )}
                        >
                          {rv.status === 'running'
                            ? '审查中'
                            : rv.status === 'error'
                              ? '审查异常'
                              : rv.verdict === 'approve'
                                ? '通过'
                                : rv.verdict === 'rollback_and_redesign'
                                  ? '建议重设'
                                  : '要求修改'}
                        </span>
                      </div>
                      {rv.error && <p className="mt-1.5 font-mono text-(--rc-error) break-all">{rv.error}</p>}
                      {rv.scopeNote && <p className="mt-1 text-muted-foreground">范围评价：{rv.scopeNote}</p>}
                      {rv.redesignPlan && <p className="mt-1 text-(--rc-waiting)">重设建议：{rv.redesignPlan}</p>}
                      {rv.issues && rv.issues.length > 0 && (
                        <ul className="mt-2 space-y-1.5">
                          {rv.issues.map((iss, idx) => (
                            <li key={iss.id || `${rv.slotId}-${idx}-${iss.file}:${iss.line ?? 0}`} className="rounded-md bg-background/80 px-2.5 py-1.5">
                              <div className="flex items-center gap-1.5">
                                <span
                                  className={cn(
                                    'rounded px-1 py-0.5 font-mono text-[10px] font-semibold',
                                    iss.severity === 'P0'
                                      ? 'bg-(--rc-error)/15 text-(--rc-error)'
                                      : iss.severity === 'P1'
                                        ? 'bg-(--rc-waiting)/15 text-(--rc-waiting)'
                                        : 'bg-muted text-muted-foreground',
                                  )}
                                >
                                  {iss.severity}
                                </span>
                                <span className="font-mono text-[11px] text-muted-foreground">
                                  {iss.file}
                                  {iss.line ? `:${iss.line}` : ''}
                                </span>
                                <span className="font-medium text-foreground">{iss.title}</span>
                              </div>
                              {iss.evidence && <p className="mt-1 text-muted-foreground">{iss.evidence}</p>}
                            </li>
                          ))}
                        </ul>
                      )}
                    </div>
                  ))}
                </div>
              )}

              {rd.archGuidance && (
                <div className="rounded-lg border border-primary/25 bg-primary/[0.04] p-2.5">
                  <Markdown text={rd.archGuidance} className="text-xs leading-relaxed" />
                </div>
              )}
            </div>
          ))
        )}
      </div>

      {/* 4. 历史方案留档（非破坏式回退历史） */}
      {attempts.length > 0 && (
        <div className="space-y-2">
          <h3 className="font-medium text-muted-foreground">已替代的历史方案分支（{attempts.length}）</h3>
          <div className="space-y-1.5">
            {attempts.map((a) => (
              <div key={a.attempt} className="rounded-xl border bg-muted/25 px-3 py-2">
                <div className="flex items-center justify-between gap-2 font-mono">
                  <span className="text-foreground">Attempt {a.attempt} · {a.branchName}</span>
                  <span className="text-muted-foreground">{a.headSha.slice(0, 8)}</span>
                </div>
                <p className="mt-1 text-muted-foreground">{a.reason}</p>
              </div>
            ))}
          </div>
        </div>
      )}
    </div>
  )
}

function UnitTestLogInspector({ taskId, unit }: { taskId: string; unit: WorkflowUnit }) {
  const rounds = (unit.rounds ?? []).filter((r) => r.testArtifactId || r.testSummary || r.testStatus !== 'pending')
  const latestArtId = rounds[rounds.length - 1]?.testArtifactId ?? ''
  const [selectedArt, setSelectedArt] = useState<string>(latestArtId)
  const [content, setContent] = useState<string>('')
  const [loading, setLoading] = useState(false)

  useEffect(() => {
    setSelectedArt(latestArtId)
  }, [unit.id, latestArtId])

  useEffect(() => {
    if (!selectedArt) {
      setContent('')
      return
    }
    setLoading(true)
    workflowApi
      .artifactText(taskId, selectedArt)
      .then(setContent)
      .catch(() => setContent('读取测试日志失败'))
      .finally(() => setLoading(false))
  }, [taskId, selectedArt])

  if (rounds.length === 0) {
    return (
      <div className="flex flex-1 flex-col items-center justify-center gap-1.5 p-8 text-xs text-muted-foreground">
        <TestTube2Icon className="size-6 opacity-50" />
        <p>该单元尚未执行自动化测试</p>
      </div>
    )
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex shrink-0 items-center gap-1.5 overflow-x-auto border-b px-3 py-2 text-xs">
        {rounds.map((r) => (
          <button
            key={`${r.attempt}-${r.round}`}
            type="button"
            onClick={() => setSelectedArt(r.testArtifactId ?? '')}
            className={cn(
              'shrink-0 rounded-lg border px-2.5 py-1 font-mono tabular-nums transition-colors',
              selectedArt === r.testArtifactId ? 'border-primary bg-primary/10 text-foreground' : 'text-muted-foreground hover:bg-muted',
            )}
          >
            A{r.attempt}·R{r.round} · {r.testStatus}
          </button>
        ))}
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto p-3">
        {loading ? (
          <Skeleton className="h-40 rounded-lg" />
        ) : (
          <pre className="overflow-x-auto rounded-xl border bg-muted/30 p-3 font-mono text-xs leading-relaxed whitespace-pre-wrap break-words text-foreground">
            {content || rounds[rounds.length - 1]?.testSummary || '无测试输出'}
          </pre>
        )}
      </div>
    </div>
  )
}

function ArtifactInspector({
  taskId,
  artifacts,
  focusArtifactId,
  onFocusConsumed,
}: {
  taskId: string
  artifacts: WorkflowArtifact[]
  focusArtifactId?: string
  onFocusConsumed?: () => void
}) {
  const [selectedId, setSelectedId] = useState<string>(focusArtifactId || artifacts[0]?.id || '')
  const [content, setContent] = useState('')
  const [loading, setLoading] = useState(false)

  useEffect(() => {
    if (!focusArtifactId) return
    if (artifacts.some((a) => a.id === focusArtifactId)) {
      setSelectedId(focusArtifactId)
      onFocusConsumed?.()
    }
  }, [focusArtifactId, artifacts, onFocusConsumed])

  useEffect(() => {
    if (!selectedId && artifacts[0]) setSelectedId(artifacts[0].id)
  }, [artifacts, selectedId])

  useEffect(() => {
    if (!selectedId) {
      setContent('')
      return
    }
    setLoading(true)
    workflowApi
      .artifactText(taskId, selectedId)
      .then(setContent)
      .catch(() => setContent('读取产物失败'))
      .finally(() => setLoading(false))
  }, [taskId, selectedId])

  if (artifacts.length === 0) {
    return (
      <div className="flex flex-1 flex-col items-center justify-center gap-1.5 p-8 text-xs text-muted-foreground">
        <FileTextIcon className="size-6 opacity-50" />
        <p>尚无持久化产物</p>
      </div>
    )
  }

  const current = artifacts.find((a) => a.id === selectedId) ?? artifacts[0]
  const isMarkdown = current?.mimeType?.includes('markdown') || current?.name.endsWith('.md')

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex shrink-0 items-center gap-1.5 overflow-x-auto border-b px-3 py-2 text-xs">
        {artifacts.map((a) => (
          <button
            key={a.id}
            type="button"
            onClick={() => {
              setSelectedId(a.id)
              if (focusArtifactId) onFocusConsumed?.()
            }}
            className={cn(
              'shrink-0 rounded-lg border px-2.5 py-1 font-mono transition-colors',
              current?.id === a.id ? 'border-primary bg-primary/10 text-foreground' : 'text-muted-foreground hover:bg-muted',
            )}
          >
            {a.name}
          </button>
        ))}
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto p-3.5">
        {loading ? (
          <Skeleton className="h-44 rounded-xl" />
        ) : isMarkdown ? (
          <Markdown text={content} className="text-sm leading-relaxed" />
        ) : (
          <pre className="overflow-x-auto rounded-xl border bg-muted/30 p-3 font-mono text-xs leading-relaxed whitespace-pre-wrap break-words">
            {content}
          </pre>
        )}
      </div>
    </div>
  )
}

// ============================================================================
// 右栏：架构师 5 步脊柱 + 弹性 N 特性 × M 单元调度台
// ============================================================================

function RightDispatchBoard({
  task,
  channel,
  boardView,
  onBoardViewChange,
  unitFilter,
  onUnitFilterChange,
  search,
  onSearchChange,
  wrappingUp,
  onSelectChannel,
  onSelectChannelChat,
  onTaskChange,
  onControl,
  onWrapUpPlan,
  laneRefs,
}: {
  task: WorkflowTask
  channel: string
  boardView: BoardView
  onBoardViewChange: (v: BoardView) => void
  unitFilter: UnitFilter
  onUnitFilterChange: (f: UnitFilter) => void
  search: string
  onSearchChange: (s: string) => void
  wrappingUp: boolean
  onSelectChannel: (ch: string, tab?: InspectorTab) => void
  onSelectChannelChat: (ch: string) => void
  onTaskChange: (t: WorkflowTask) => void
  onControl: (action: 'pause' | 'resume' | 'cancel') => Promise<void>
  onWrapUpPlan: () => Promise<void>
  laneRefs: React.MutableRefObject<Record<string, HTMLDivElement | null>>
}) {
  const stepIdx = archStepIndex(task.architectStep)
  const q = search.trim().toLowerCase()
  const permUnitIds = useMemo(
    () => new Set((task.permissions ?? []).map((p) => p.unitId).filter((id): id is string => Boolean(id))),
    [task.permissions],
  )

  const filteredUnits = useMemo(() => {
    return task.units.filter((u) => {
      if (unitFilter === 'waiting' && !isUnitBlocked(u.status) && !permUnitIds.has(u.id)) return false
      if (unitFilter === 'active' && !isUnitActive(u.status)) return false
      if (unitFilter === 'reviewing' && u.status !== 'reviewing' && u.status !== 'aggregating') return false
      if (unitFilter === 'done' && u.status !== 'done') return false
      if (q && !u.id.toLowerCase().includes(q) && !u.title.toLowerCase().includes(q) && !u.brief.toLowerCase().includes(q)) {
        return false
      }
      return true
    })
  }, [task.units, permUnitIds, unitFilter, q])

  const stats = useMemo(() => {
    let active = 0
    let waiting = 0
    let done = 0
    for (const u of task.units) {
      if (u.status === 'done') done++
      else if (isUnitBlocked(u.status) || permUnitIds.has(u.id)) waiting++
      else if (isUnitActive(u.status)) active++
    }
    return { total: task.units.length, active, waiting, done }
  }, [task.units, permUnitIds])

  // 按特性分组（支持任意 N 特性）
  const lanes = useMemo(() => {
    if (task.features.length === 0 && filteredUnits.length > 0) {
      return [{ id: 'default', seq: 1, title: '执行单元', summary: '', status: 'running' as const, units: filteredUnits }]
    }
    return task.features.map((f) => ({
      ...f,
      units: filteredUnits.filter((u) => u.featureId === f.id),
      totalUnits: task.units.filter((u) => u.featureId === f.id).length,
      doneUnits: task.units.filter((u) => u.featureId === f.id && u.status === 'done').length,
    }))
  }, [task.features, task.units, filteredUnits])

  const quickUnitAction = async (unitId: string, action: UnitCardAction) => {
    const target = task.units.find((u) => u.id === unitId)
    let expectedCandidateSha: string | undefined
    let expectedGeneration: number | undefined
    if (action === 'force_approve') {
      expectedCandidateSha = target?.candidateSha
      expectedGeneration = target?.generation
      const ok = await confirm({
        title: '强制放行该单元？',
        subject: `${unitId}${expectedCandidateSha ? ` (${expectedCandidateSha.slice(0, 8)})` : ''}`,
        description: '将跳过当前阻断状态，直接把已锁定的候选提交合并进集成分支。',
        action: '强制放行',
      })
      if (!ok) return
    }
    try {
      const res = await workflowApi.unitAction(task.id, unitId, {
        action,
        expectedCandidateSha,
        expectedGeneration,
      })
      onTaskChange(res.task)
      if (action === 'takeover') onSelectChannel(unitId, 'chat')
      toast.success('操作已执行')
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e))
    }
  }

  return (
    <>
      {/* 1. 架构师 5 步脊柱 */}
      <div className="shrink-0 space-y-2.5 border-b bg-muted/20 px-4 py-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={() => onSelectChannel('architect', 'chat')}
              className={cn(
                'inline-flex items-center gap-1.5 rounded-lg px-2 py-1 text-xs font-medium transition-colors',
                channel === 'architect' ? 'bg-primary/12 text-foreground' : 'hover:bg-muted text-foreground',
              )}
            >
              <AgentBadge agent={task.roleConfig.architect.agent} />
              <span>架构师</span>
              {task.roleConfig.architect.model && (
                <span className="font-mono text-[11px] text-muted-foreground">{task.roleConfig.architect.model}</span>
              )}
            </button>
            <div className="flex items-center gap-1 text-[11px]">
              {task.archArtifactId && (
                <button
                  type="button"
                  onClick={() => onSelectChannel('architect', 'artifacts')}
                  className="rounded-md px-2 py-0.5 text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
                >
                  设计稿
                </button>
              )}
              {task.planArtifactId && (
                <button
                  type="button"
                  onClick={() => onSelectChannel('architect', 'artifacts')}
                  className="rounded-md px-2 py-0.5 text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
                >
                  拆解计划
                </button>
              )}
              {task.integrationSha && (
                <button
                  type="button"
                  onClick={() => onSelectChannel('architect', 'diff')}
                  className="rounded-md px-2 py-0.5 text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
                >
                  集成 Diff
                </button>
              )}
            </div>
          </div>

          <div className="flex items-center gap-2 text-xs text-muted-foreground tabular-nums">
            <span>{task.features.length} 特性</span>
            <span>·</span>
            <span>
              {stats.done}/{stats.total} 单元已合入
            </span>
            {stats.active > 0 && (
              <>
                <span>·</span>
                <span className="font-medium text-(--rc-running)">{stats.active} 运行中</span>
              </>
            )}
            {stats.waiting > 0 && (
              <>
                <span>·</span>
                <span className="font-medium text-(--rc-waiting)">{stats.waiting} 待处理</span>
              </>
            )}
          </div>
        </div>

        {/* 水平 5 步进程轨（可点击跳转对应频道或产物） */}
        <ol className="grid grid-cols-5 gap-1.5">
          {ARCH_STEPS.map((s, idx) => {
            const done = stepIdx > idx || task.status === 'completed'
            const active = stepIdx === idx && task.status !== 'completed' && task.status !== 'intake' && task.status !== 'awaiting_confirm'
            const clickTarget = () => {
              if (s.key === 'understand' && (task.status === 'intake' || task.status === 'awaiting_confirm')) {
                onSelectChannel('pm', 'chat')
              } else if ((s.key === 'design' || s.key === 'dispatch') && done && (task.archArtifactId || task.planArtifactId)) {
                onSelectChannel('architect', 'artifacts')
              } else {
                onSelectChannel('architect', 'chat')
              }
            }
            return (
              <li key={s.key}>
                <button
                  type="button"
                  onClick={clickTarget}
                  className={cn(
                    'flex w-full items-center gap-1.5 rounded-lg border px-2 py-1.5 text-left text-xs transition-colors',
                    done
                      ? 'border-(--rc-done)/30 bg-(--rc-done)/[0.05] text-foreground hover:bg-(--rc-done)/10'
                      : active
                        ? 'border-primary/50 bg-primary/[0.06] font-medium text-foreground hover:bg-primary/10'
                        : 'border-transparent bg-muted/45 text-muted-foreground hover:bg-muted/75 hover:text-foreground',
                  )}
                >
                  {done ? (
                    <CheckCircle2Icon className="size-3.5 shrink-0 text-(--rc-done)" />
                  ) : active ? (
                    <Loader2Icon className="size-3.5 shrink-0 animate-spin text-primary" />
                  ) : (
                    <CircleDotIcon className="size-3.5 shrink-0 opacity-45" />
                  )}
                  <span className="truncate">{s.label}</span>
                </button>
              </li>
            )
          })}
        </ol>
      </div>

      {/* 1.5 产品经理需求复审闭环条（仅在进入终验/复审或已有复审轮次时按需呈现） */}
      <AcceptanceLoopStrip task={task} onSelectChannel={onSelectChannel} />

      {/* 2. 工具栏：视图切换（泳道 / 列表 / 依赖图）+ 状态筛选 + 搜索 + 特性快跳 */}
      <div className="shrink-0 space-y-2 border-b px-4 py-2.5">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-wrap items-center gap-1">
            {(
              [
                ['all', '全部', stats.total],
                ['waiting', '待我处理', stats.waiting],
                ['active', '进行中', stats.active],
                ['reviewing', '审查中', task.units.filter((u) => u.status === 'reviewing' || u.status === 'aggregating').length],
                ['done', '已合入', stats.done],
              ] as const
            ).map(([k, label, count]) => (
              <button
                key={k}
                type="button"
                onClick={() => onUnitFilterChange(k)}
                className={cn(
                  'inline-flex items-center gap-1 rounded-lg px-2.5 py-1 text-xs transition-colors tabular-nums',
                  unitFilter === k ? 'bg-muted font-medium text-foreground' : 'text-muted-foreground hover:bg-muted/50 hover:text-foreground',
                  k === 'waiting' && count > 0 && unitFilter !== k && 'text-(--rc-waiting)',
                )}
              >
                <span>{label}</span>
                <span className="opacity-65">{count}</span>
              </button>
            ))}
          </div>

          <div className="flex items-center gap-2">
            {task.units.length > 4 && (
              <div className="relative w-40">
                <SearchIcon className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-muted-foreground" />
                <Input
                  value={search}
                  onChange={(e) => onSearchChange(e.target.value)}
                  placeholder="筛选单元…"
                  className="h-7 pl-8 md:text-xs"
                />
              </div>
            )}
            <div className="inline-flex rounded-lg border bg-muted/40 p-0.5 text-xs">
              {(
                [
                  ['lanes', '泳道', KanbanIcon],
                  ['list', '列表', ListIcon],
                  ['dag', '依赖图', NetworkIcon],
                ] as const
              ).map(([v, label, Icon]) => (
                <button
                  key={v}
                  type="button"
                  onClick={() => onBoardViewChange(v)}
                  className={cn(
                    'inline-flex items-center gap-1 rounded-md px-2 py-1 transition-colors',
                    boardView === v ? 'bg-background font-medium text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground',
                  )}
                >
                  <Icon className="size-3.5" />
                  <span className="hidden sm:inline">{label}</span>
                </button>
              ))}
            </div>
          </div>
        </div>

        {/* 特性快跳锚点条（N >= 2 时显示，支持 10+ 特性快速定位） */}
        {boardView === 'lanes' && task.features.length >= 2 && (
          <div className="flex items-center gap-1.5 overflow-x-auto pb-0.5 [scrollbar-width:none]">
            {lanes.map((lane) => (
              <button
                key={lane.id}
                type="button"
                onClick={() => laneRefs.current[lane.id]?.scrollIntoView({ behavior: 'smooth', inline: 'start', block: 'nearest' })}
                className="inline-flex shrink-0 items-center gap-1.5 rounded-full border bg-card px-2.5 py-0.5 text-[11px] text-muted-foreground transition-colors hover:border-primary/40 hover:text-foreground tabular-nums"
              >
                <span className="font-mono text-foreground">{lane.id}</span>
                <span className="max-w-36 truncate">{lane.title}</span>
                <span>
                  {'doneUnits' in lane ? `${lane.doneUnits}/${lane.totalUnits}` : lane.units.length}
                </span>
              </button>
            ))}
          </div>
        )}
      </div>

      {/* 重规划期间提示条：原方案单元仍保留展示，同时醒目提示架构师正在生成新方案 */}
      {task.status === 'planning' && task.units.length > 0 && !isTaskArchived(task) && (
        <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-(--rc-running)/35 bg-(--rc-running)/[0.05] px-4 py-2 text-xs">
          <div className="flex min-w-0 items-center gap-2">
            <Loader2Icon className="size-3.5 shrink-0 animate-spin text-(--rc-running)" />
            <span className="truncate font-medium text-foreground">
              架构师正在按新意见重规划（下方为上一版方案，新方案通过校验后将替换）
            </span>
            {task.channelActivity?.architect && (
              <span className="hidden truncate font-mono text-[11px] text-muted-foreground md:inline">
                · {task.channelActivity.architect}
              </span>
            )}
          </div>
          <div className="flex shrink-0 items-center gap-1.5">
            {channel !== 'architect' && (
              <Button size="xs" variant="outline" onClick={() => onSelectChannel('architect', 'chat')}>
                查看进度
              </Button>
            )}
            <Button
              size="xs"
              variant="outline"
              disabled={wrappingUp}
              onClick={() => void onWrapUpPlan()}
              className="border-primary/35 text-primary hover:bg-primary/10 hover:text-primary"
            >
              {wrappingUp ? <Loader2Icon className="size-3 animate-spin" /> : <FastForwardIcon className="size-3" />}
              催促立即产出方案
            </Button>
          </div>
        </div>
      )}

      {/* 3. 主调度区 */}
      {task.units.length === 0 ? (
        <StageProgressPanel
          task={task}
          currentChannel={channel}
          wrappingUp={wrappingUp}
          onSelectChannel={onSelectChannel}
          onControl={onControl}
          onWrapUpPlan={onWrapUpPlan}
        />
      ) : boardView === 'dag' ? (
        <div className="min-h-0 flex-1">
          <Suspense
            fallback={
              <div className="flex h-full items-center justify-center text-xs text-muted-foreground">
                <Loader2Icon className="mr-2 size-4 animate-spin" />
                加载依赖图画布…
              </div>
            }
          >
            <WorkflowTaskDAGCanvas task={task} selectedChannel={channel} onSelectChannel={onSelectChannelChat} />
          </Suspense>
        </div>
      ) : boardView === 'list' ? (
        <div className="min-h-0 flex-1 overflow-y-auto p-4">
          <div className="divide-y overflow-hidden rounded-xl border bg-card">
            {filteredUnits.length === 0 ? (
              <p className="py-10 text-center text-xs text-muted-foreground">没有符合筛选条件的单元</p>
            ) : (
              filteredUnits.map((u) => {
                const devAgent = u.devOverride?.agent ?? task.roleConfig.developer.agent
                const blocked = isUnitBlocked(u.status)
                const { p0: openP0, p1: openP1 } = countOpenBlockingIssues(u.openIssues)
                return (
                  <button
                    key={u.id}
                    type="button"
                    onClick={() => onSelectChannel(u.id, 'chat')}
                    className={cn(
                      'flex w-full items-center gap-3 px-4 py-3 text-left text-xs transition-colors hover:bg-muted/50',
                      channel === u.id && 'bg-primary/[0.06]',
                    )}
                  >
                    <span className="w-16 shrink-0 font-mono font-medium text-muted-foreground">{u.id}</span>
                    <div className="min-w-0 flex-1">
                      <div className="flex items-center gap-1.5">
                        <span className="truncate text-sm font-medium text-foreground">{u.title}</span>
                        {u.source === 'pm_minor_fix' && (
                          <span className="shrink-0 rounded-full bg-(--rc-waiting)/15 px-1.5 py-0.2 text-[10px] font-medium text-(--rc-waiting) tabular-nums">
                            快修 R{u.pmReviewRound ?? 1}
                          </span>
                        )}
                        {u.source === 'pm_major_replan' && (
                          <span className="shrink-0 rounded-full bg-primary/12 px-1.5 py-0.2 text-[10px] font-medium text-primary tabular-nums">
                            增量 R{u.pmReviewRound ?? 1}
                          </span>
                        )}
                        {u.source === 'arch_hold_replan' && (
                          <span className="shrink-0 rounded-full bg-(--rc-waiting)/15 px-1.5 py-0.2 text-[10px] font-medium text-(--rc-waiting) tabular-nums">
                            终验补差 R{u.pmReviewRound ?? 1}
                          </span>
                        )}
                      </div>
                      {u.activity && <div className="mt-0.5 truncate text-muted-foreground">{u.activity}</div>}
                    </div>
                    <AgentBadge agent={devAgent} />
                    <span className="hidden font-mono text-muted-foreground tabular-nums sm:inline">
                      {u.attempt > 1 ? `A${u.attempt}·` : ''}R{u.currentRound}
                    </span>
                    {(openP0 > 0 || openP1 > 0) && (
                      <span className="font-mono text-(--rc-error) tabular-nums">
                        {openP0}P0/{openP1}P1
                      </span>
                    )}
                    <UnitStatusPill status={u.status} />
                    {blocked && <AlertCircleIcon className="size-3.5 shrink-0 text-(--rc-waiting)" />}
                    <ChevronRightIcon className="size-3.5 shrink-0 text-muted-foreground" />
                  </button>
                )
              })
            )}
          </div>
        </div>
      ) : (
        /* 弹性泳道视图：N=1 双列网；N=2..3 等分列；N>=4 横向流式泳道 */
        <div
          className={cn(
            'min-h-0 flex-1 p-4',
            lanes.length >= 4
              ? 'flex items-start gap-3 overflow-x-auto overflow-y-auto'
              : lanes.length === 1
                ? 'overflow-y-auto'
                : lanes.length === 2
                  ? 'grid items-start gap-3 overflow-y-auto md:grid-cols-2'
                  : 'grid items-start gap-3 overflow-y-auto md:grid-cols-2 xl:grid-cols-3',
          )}
        >
          {lanes.map((lane) => (
            <div
              key={lane.id}
              ref={(el) => {
                laneRefs.current[lane.id] = el
              }}
              className={cn(
                'rounded-xl bg-muted/35 p-2.5',
                lanes.length >= 4 && 'w-[316px] shrink-0',
              )}
            >
              <div className="mb-2.5 flex items-center justify-between gap-2 px-1">
                <div className="flex min-w-0 items-center gap-1.5">
                  <span className="shrink-0 font-mono text-xs font-semibold text-primary">{lane.id}</span>
                  <h3 className="truncate text-sm font-medium text-foreground">{lane.title}</h3>
                </div>
                <span className="shrink-0 font-mono text-xs text-muted-foreground tabular-nums">
                  {'doneUnits' in lane ? `${lane.doneUnits}/${lane.totalUnits}` : lane.units.length}
                </span>
              </div>

              {lane.units.length === 0 ? (
                <p className="rounded-lg px-2 py-4 text-center text-xs text-muted-foreground">当前筛选条件下无单元</p>
              ) : (
                <div className={cn(lanes.length === 1 ? 'grid gap-2.5 md:grid-cols-2' : 'space-y-2.5')}>
                  {lane.units.map((u) => (
                    <UnitCard
                      key={u.id}
                      task={task}
                      unit={u}
                      selected={channel === u.id}
                      hasPendingPerm={permUnitIds.has(u.id)}
                      onSelect={(t) => onSelectChannel(u.id, t)}
                      onAction={quickUnitAction}
                    />
                  ))}
                </div>
              )}
            </div>
          ))}
        </div>
      )}
    </>
  )
}

// 单层单元卡片（严守 craft-floor：无左侧彩条、无嵌套卡片、无 emoji、最多 3 层）
type UnitCardAction = 'retry' | 'takeover' | 'release_takeover' | 'submit_review' | 'redesign' | 'force_approve'

function UnitCard({
  task,
  unit,
  selected,
  hasPendingPerm,
  onSelect,
  onAction,
}: {
  task: WorkflowTask
  unit: WorkflowUnit
  selected: boolean
  hasPendingPerm: boolean
  onSelect: (tab?: InspectorTab) => void
  onAction: (unitId: string, action: UnitCardAction) => Promise<void>
}) {
  const blocked = isUnitBlocked(unit.status)
  const canMutateUnits = !isTaskArchived(task) && (task.status === 'executing' || task.status === 'paused')
  const steps = unitMicroSteps(unit.status)
  const devEp = unit.devOverride ?? task.roleConfig.developer
  const lastRound = unit.rounds?.[unit.rounds.length - 1]
  const inReview = unit.status === 'reviewing' || unit.status === 'aggregating'
  const subCount = unit.nativeSubagents?.length ?? 0
  const { p0: openP0, p1: openP1 } = countOpenBlockingIssues(unit.openIssues)

  return (
    <div
      role="button"
      tabIndex={0}
      onClick={() => onSelect('chat')}
      onKeyDown={(e) => {
        if (e.key === 'Enter' || e.key === ' ') {
          e.preventDefault()
          onSelect('chat')
        }
      }}
      className={cn(
        'cursor-pointer rounded-xl border bg-card p-3 text-left transition-colors hover:border-primary/45 focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none',
        selected && 'border-primary ring-2 ring-primary/15',
        !selected && (blocked || hasPendingPerm) && 'border-(--rc-waiting)/55 bg-(--rc-waiting)/[0.03]',
        !selected && unit.status === 'done' && 'border-(--rc-done)/35',
      )}
    >
      {/* Band 1: 标题 + 互斥状态胶囊 */}
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="flex items-center gap-1.5 text-sm font-medium text-foreground">
            <span className="shrink-0 font-mono text-xs text-muted-foreground">{unit.id}</span>
            <span className="truncate">{unit.title}</span>
          </div>
          {unit.source === 'pm_minor_fix' && (
            <div className="mt-0.5 text-[11px] font-medium text-(--rc-waiting) tabular-nums">
              第 {unit.pmReviewRound ?? 1} 轮需求复审 · 程序员快修
            </div>
          )}
          {unit.source === 'pm_major_replan' && (
            <div className="mt-0.5 text-[11px] font-medium text-primary tabular-nums">
              第 {unit.pmReviewRound ?? 1} 轮需求复审 · 架构师增量拆解
            </div>
          )}
          {unit.source === 'arch_hold_replan' && (
            <div className="mt-0.5 text-[11px] font-medium text-(--rc-waiting) tabular-nums">
              第 {unit.pmReviewRound ?? 1} 轮终验阻断 · 架构师自动补差
            </div>
          )}
          {unit.dependsOn && unit.dependsOn.length > 0 && unit.status === 'waiting_dependencies' && (
            <div className="mt-0.5 text-[11px] text-muted-foreground">等待前置：{unit.dependsOn.join(', ')}</div>
          )}
        </div>
        <UnitStatusPill status={unit.status} />
      </div>

      {/* Band 2: 4 段 3px 微进度轨（编码 / 测试 / 审查 / 合并） */}
      <div className="mt-2.5 grid grid-cols-4 gap-1" aria-label="单元阶段进度">
        {steps.map((st, idx) => (
          <div
            key={idx}
            className={cn(
              'h-[3px] rounded-full transition-colors',
              st === 2 ? 'bg-(--rc-done)' : st === 1 ? 'bg-(--rc-running)' : st === -1 ? 'bg-(--rc-waiting)' : 'bg-muted',
            )}
          />
        ))}
      </div>

      {/* Band 3: 按互斥角色切换的动态底部区 */}
      <div className="mt-2.5 space-y-2 text-xs">
        {hasPendingPerm && (
          <div className="flex items-center justify-between gap-2 rounded-lg bg-(--rc-waiting)/12 px-2 py-1 text-[11px] font-medium text-(--rc-waiting)">
            <span className="inline-flex items-center gap-1">
              <ShieldAlertIcon className="size-3 shrink-0" />
              待权限审批
            </span>
            <span>点击处理</span>
          </div>
        )}
        {blocked ? (
          <>
            <p className="line-clamp-2 text-(--rc-waiting)">{unit.waitingReason || unit.lastError || '该单元需要人工确认后继续'}</p>
            {canMutateUnits && (
              <div className="flex flex-wrap gap-1.5" onClick={(e) => e.stopPropagation()}>
                {unit.humanTakeover ? (
                  <>
                    <Button size="xs" variant="default" onClick={() => void onAction(unit.id, 'submit_review')}>
                      交回复查
                    </Button>
                    <Button size="xs" variant="outline" onClick={() => void onAction(unit.id, 'release_takeover')}>
                      退出接管
                    </Button>
                  </>
                ) : (
                  <Button size="xs" variant="default" onClick={() => void onAction(unit.id, 'retry')}>
                    重试
                  </Button>
                )}
                {unit.worktreePath && !unit.humanTakeover && (
                  <Button size="xs" variant="outline" onClick={() => void onAction(unit.id, 'takeover')}>
                    接管
                  </Button>
                )}
                <Button size="xs" variant="outline" onClick={() => onSelect('review')}>
                  重设方案
                </Button>
                {unit.status !== 'merge_conflict' && unit.candidateSha && (
                  <Button size="xs" variant="ghost" onClick={() => void onAction(unit.id, 'force_approve')}>
                    强制放行
                  </Button>
                )}
              </div>
            )}
          </>
        ) : inReview && lastRound?.reviews && lastRound.reviews.length > 0 ? (
          <div className="space-y-1.5">
            <div className="flex flex-wrap gap-1">
              {lastRound.reviews.map((rv) => (
                <span
                  key={rv.slotId}
                  className={cn(
                    'inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium',
                    rv.status === 'running'
                      ? 'bg-(--rc-running)/12 text-(--rc-running)'
                      : rv.status === 'error'
                        ? 'bg-(--rc-error)/12 text-(--rc-error)'
                        : rv.verdict === 'approve'
                          ? 'bg-(--rc-done)/12 text-(--rc-done)'
                          : 'bg-(--rc-waiting)/15 text-(--rc-waiting)',
                  )}
                >
                  {rv.status === 'running' && <Loader2Icon className="size-2.5 animate-spin" />}
                  {rv.slotName}
                  {rv.status === 'done' && (rv.verdict === 'approve' ? ' 通过' : ` ${(rv.issues ?? []).filter((i) => i.severity === 'P0' || i.severity === 'P1').length}项`)}
                </span>
              ))}
            </div>
            <div className="flex items-center justify-between text-[11px] text-muted-foreground tabular-nums">
              <span>多方并发审查中</span>
              <span>
                {unit.attempt > 1 ? `A${unit.attempt}·` : ''}R{unit.currentRound}
              </span>
            </div>
          </div>
        ) : (
          <div className="flex items-center justify-between gap-2 text-muted-foreground">
            <div className="flex min-w-0 items-center gap-1.5">
              <AgentBadge agent={devEp.agent} />
              <span className="truncate">
                {unit.humanTakeover
                  ? '人工接管中'
                  : unit.activity || (unit.status === 'done' ? '已合入集成分支' : agentLabel[devEp.agent])}
              </span>
            </div>
            <div className="flex shrink-0 items-center gap-1.5 font-mono text-[11px] tabular-nums">
              {subCount > 0 && <span className="rounded bg-muted px-1.5 py-0.5">{subCount} 子代理</span>}
              {(openP0 > 0 || openP1 > 0) && (
                <span className="text-(--rc-error)">
                  {openP0}P0/{openP1}P1
                </span>
              )}
              {unit.currentRound > 0 && (
                <span>
                  {unit.attempt > 1 ? `A${unit.attempt}·` : ''}R{unit.currentRound}
                </span>
              )}
            </div>
          </div>
        )}
      </div>
    </div>
  )
}

function UnitStatusPill({ status }: { status: string }) {
  const blocked = isUnitBlocked(status)
  const active = isUnitActive(status)
  return (
    <span
      className={cn(
        'inline-flex shrink-0 items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium',
        status === 'done'
          ? 'bg-(--rc-done)/12 text-(--rc-done)'
          : blocked
            ? 'bg-(--rc-waiting)/15 text-(--rc-waiting)'
            : active
              ? 'bg-(--rc-running)/12 text-(--rc-running)'
              : 'bg-muted text-muted-foreground',
      )}
    >
      {active && <Loader2Icon className="size-3 animate-spin" />}
      {status === 'done' && <CheckCircle2Icon className="size-3" />}
      {blocked && <AlertCircleIcon className="size-3" />}
      {UNIT_STATUS_LABEL[status] ?? status}
    </span>
  )
}

function AcceptanceLoopStrip({
  task,
  onSelectChannel,
}: {
  task: WorkflowTask
  onSelectChannel: (ch: string, tab?: InspectorTab) => void
}) {
  const [expanded, setExpanded] = useState(false)
  const pmRound = task.pmReviewRound ?? 0
  const archHoldUsed = task.archHoldRemediationsUsed ?? 0
  const archHoldBudget = 2 + (task.archHoldExtraBudget ?? 0)
  const show =
    pmRound > 0 ||
    archHoldUsed > 0 ||
    task.status === 'final_review' ||
    task.status === 'delta_planning' ||
    (task.status === 'paused' && task.pauseKind === 'hold')
  if (!show) return null

  const baseLimit = task.tier === 'fast' ? 0 : (task.roleConfig.maxPmReviewRounds ?? 2)
  const totalBudget = task.tier === 'fast' ? 0 : baseLimit + (task.pmReviewExtraBudget ?? 0)
  const usedRemediations = task.pmRemediationsUsed ?? 0
  const openBlocking = (task.pmOpenGaps ?? []).filter((g) => g.status === 'open' && g.severity === 'blocking')
  const reviews = task.pmReviews ?? []
  const hasDetails = reviews.length > 0 || (task.pmOpenGaps?.length ?? 0) > 0 || (task.finalBlockers?.length ?? 0) > 0

  const isRunning = task.status === 'final_review' || task.status === 'delta_planning'
  const isHold = task.status === 'paused' && task.pauseKind === 'hold'
  const isApproved =
    task.finalVerdict === 'approve' && (task.pmReviewVerdict === 'approve' || task.pmReviewVerdict === 'skipped' || task.tier === 'fast')

  const statusText =
    task.status === 'final_review'
      ? totalBudget > 0
        ? `第 ${pmRound + 1} 轮终验复审 · 架构师（技术集成）与 PM（需求核对）并行执行中`
        : '架构师技术集成终验中'
      : task.status === 'delta_planning'
        ? task.deltaAttachToLastPmReview && pmRound > 0
          ? `第 ${pmRound} 轮大需求缺失 · 架构师正在基于集成分支增量拆解`
          : `第 ${Math.max(archHoldUsed, 1)} 轮终验阻断 · 架构师正在基于集成分支自动补差拆解`
        : isHold
          ? task.holdSource === 'pm_budget'
            ? `第 ${pmRound} 轮 PM 需求复审仍有 ${openBlocking.length} 项阻断缺失（自动补差已达上限）`
            : task.holdSource === 'both'
              ? `架构终验持续阻断且第 ${pmRound} 轮 PM 复审仍有 ${openBlocking.length} 项缺失（自动补差已达上限）`
              : `架构师终验持续阻断（自动补差已达上限 ${archHoldUsed}/${archHoldBudget}）`
          : task.pmReviewVerdict === 'approve'
            ? `第 ${pmRound} 轮 PM 需求复审已通过`
            : task.pmReviewVerdict === 'minor_fix'
              ? `第 ${pmRound} 轮复审发现小缺失（${openBlocking.length} 项）· 已派程序员快修`
              : task.pmReviewVerdict === 'major_replan'
                ? `第 ${pmRound} 轮复审发现大缺失（${openBlocking.length} 项）· 已按架构师增量计划推进`
                : task.pmReviewVerdict === 'waived'
                  ? `第 ${pmRound} 轮 PM 需求复审剩余项已人工放行`
                  : archHoldUsed > 0
                    ? `已完成第 ${archHoldUsed} 轮终验阻断自动补差`
                    : '终验复审已记录'

  return (
    <Collapsible open={expanded} onOpenChange={setExpanded} className="shrink-0 border-b bg-muted/15 text-xs">
      <div className="flex flex-wrap items-center justify-between gap-2 px-4 py-2">
        <div className="flex min-w-0 items-center gap-2">
          {isRunning ? (
            <Loader2Icon className="size-3.5 shrink-0 animate-spin text-(--rc-running)" />
          ) : isHold ? (
            <AlertCircleIcon className="size-3.5 shrink-0 text-(--rc-waiting)" />
          ) : isApproved ? (
            <CheckCircle2Icon className="size-3.5 shrink-0 text-(--rc-done)" />
          ) : (
            <RefreshCwIcon className="size-3.5 shrink-0 text-primary" />
          )}
          <span
            className={cn(
              'truncate font-medium',
              isHold ? 'text-(--rc-waiting)' : isApproved ? 'text-(--rc-done)' : 'text-foreground',
            )}
          >
            {statusText}
          </span>
        </div>

        <div className="flex shrink-0 items-center gap-2 text-[11px] text-muted-foreground tabular-nums">
          {archHoldUsed > 0 && (
            <span>
              终验补差 {archHoldUsed}/{archHoldBudget}
            </span>
          )}
          {totalBudget > 0 && (
            <span>
              需求补差 {usedRemediations}/{totalBudget}
            </span>
          )}
          {task.pmReviewArtifactId && (
            <button
              type="button"
              onClick={() => onSelectChannel('pm', 'chat')}
              className="rounded-md px-1.5 py-0.5 transition-colors hover:bg-muted hover:text-foreground"
            >
              PM 复审
            </button>
          )}
          {task.acceptArtifactId && (
            <button
              type="button"
              onClick={() => onSelectChannel('architect', 'chat')}
              className="rounded-md px-1.5 py-0.5 transition-colors hover:bg-muted hover:text-foreground"
            >
              架构终验
            </button>
          )}
          {hasDetails && (
            <CollapsibleTrigger asChild>
              <button
                type="button"
                className="inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 text-foreground transition-colors hover:bg-muted"
              >
                <ChevronRightIcon className={cn('size-3 transition-transform', expanded && 'rotate-90')} />
                <span>
                  明细（{reviews.length} 轮{openBlocking.length > 0 ? ` · ${openBlocking.length} 待补` : ''}）
                </span>
              </button>
            </CollapsibleTrigger>
          )}
        </div>
      </div>

      {hasDetails && (
        <CollapsibleContent className="space-y-2.5 border-t bg-background/60 px-4 py-2.5">
          {(task.finalBlockers?.length ?? 0) > 0 && (
            <ul className="space-y-1 text-[11px]">
              <li className="font-medium text-(--rc-waiting)">架构师终验技术阻断（{task.finalBlockers!.length}）</li>
              {task.finalBlockers!.map((blk, i) => (
                <li key={i} className="text-muted-foreground">
                  · {blk}
                </li>
              ))}
            </ul>
          )}
          {reviews.length > 0 && (
            <div className="flex flex-wrap gap-1.5">
              {reviews.map((rd) => (
                <span
                  key={rd.round}
                  className={cn(
                    'inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] tabular-nums',
                    rd.verdict === 'approve'
                      ? 'bg-(--rc-done)/12 text-(--rc-done)'
                      : 'bg-(--rc-waiting)/15 text-(--rc-waiting)',
                  )}
                >
                  <span className="font-mono">R{rd.round}</span>
                  <span>
                    {rd.verdict === 'approve'
                      ? '通过'
                      : rd.verdict === 'minor_fix'
                        ? `快修(${rd.blockingCount})`
                        : `增量(${rd.blockingCount})`}
                  </span>
                  {rd.spawnedUnitIds && rd.spawnedUnitIds.length > 0 && (
                    <span className="font-mono opacity-80">→ {rd.spawnedUnitIds.join(',')}</span>
                  )}
                </span>
              ))}
            </div>
          )}

          {(task.pmOpenGaps?.length ?? 0) > 0 && (
            <ul className="space-y-1.5">
              {(task.pmOpenGaps ?? []).map((g) => (
                <li key={g.id} className="flex items-start justify-between gap-2 text-[11px]">
                  <div className="min-w-0">
                    <span className="mr-1.5 font-mono text-muted-foreground">{g.id}</span>
                    <span className={cn('font-medium', g.status === 'fixed' || g.status === 'waived' ? 'text-muted-foreground line-through' : 'text-foreground')}>
                      {g.title}
                    </span>
                    {g.specRef && <span className="ml-1 text-muted-foreground">({g.specRef})</span>}
                    {g.evidence && g.status === 'open' && (
                      <p className="mt-0.5 line-clamp-2 text-muted-foreground">{g.evidence}</p>
                    )}
                  </div>
                  <span
                    className={cn(
                      'shrink-0 rounded-full px-1.5 py-0.5 text-[10px] font-medium',
                      g.status === 'fixed'
                        ? 'bg-(--rc-done)/12 text-(--rc-done)'
                        : g.status === 'waived'
                          ? 'bg-muted text-muted-foreground'
                          : g.severity === 'blocking'
                            ? 'bg-(--rc-waiting)/15 text-(--rc-waiting)'
                            : 'bg-muted text-muted-foreground',
                    )}
                  >
                    {g.status === 'fixed'
                      ? '已修复'
                      : g.status === 'waived'
                        ? '已放行'
                        : g.severity === 'blocking'
                          ? '阻断'
                          : '建议'}
                  </span>
                </li>
              ))}
            </ul>
          )}
        </CollapsibleContent>
      )}
    </Collapsible>
  )
}

function MobileWaitingList({
  task,
  waitingUnits,
  pendingPerms,
  onOpenChannel,
  onTaskChange,
  onRefresh,
}: {
  task: WorkflowTask
  waitingUnits: WorkflowUnit[]
  pendingPerms: WorkflowPermissionReq[]
  onOpenChannel: (ch: string) => void
  onTaskChange: (t: WorkflowTask) => void
  onRefresh: () => Promise<void>
}) {
  const hasGate =
    task.status === 'awaiting_confirm' ||
    task.status === 'awaiting_plan_approval' ||
    task.status === 'awaiting_merge' ||
    (task.status === 'paused' && task.pauseKind === 'hold')
  if (!hasGate && waitingUnits.length === 0 && pendingPerms.length === 0) {
    return (
      <div className="flex flex-col items-center justify-center gap-2 py-16 text-center text-xs text-muted-foreground">
        <CheckCircle2Icon className="size-7 text-(--rc-done)" />
        <p className="text-sm font-medium text-foreground">目前没有需要你处理的阻断项</p>
        <p>所有开发与多方审查都在自动推进中。</p>
      </div>
    )
  }

  return (
    <div className="space-y-3">
      {hasGate && (
        <div className="overflow-hidden rounded-xl border border-(--rc-waiting)/50">
          <GateActionBar task={task} onTaskChange={onTaskChange} onRefresh={onRefresh} onSelectChannel={(ch) => onOpenChannel(ch)} />
        </div>
      )}
      {pendingPerms.map((p) => (
        <PermissionBanner key={p.id} taskId={task.id} perm={p} />
      ))}
      {waitingUnits.map((u) => (
        <div key={u.id} className="rounded-xl border border-(--rc-waiting)/50 bg-card p-3 text-xs">
          <div className="flex items-center justify-between gap-2">
            <span className="font-medium text-foreground">
              <span className="mr-1.5 font-mono text-muted-foreground">{u.id}</span>
              {u.title}
            </span>
            <UnitStatusPill status={u.status} />
          </div>
          <p className="mt-1.5 text-(--rc-waiting)">{u.waitingReason || u.lastError}</p>
          <div className="mt-2.5 flex justify-end">
            <Button size="xs" variant="outline" onClick={() => onOpenChannel(u.id)}>
              进入处理
            </Button>
          </div>
        </div>
      ))}
    </div>
  )
}

function formatClock(ts: number): string {
  if (!ts) return ''
  const d = new Date(ts)
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

function cleanMilestonePreview(text: string): string {
  const cut = planBlockStart(text)
  const body = (cut >= 0 ? text.slice(0, cut) : text).trim()
  return body.replace(/\n{3,}/g, '\n\n')
}

// 右栏规划/需求期实时进展面板：替代原先空白转圈，直接呈现当前活跃角色、耗时、心跳、子代理、阶段播报与最近工具足迹
function StageProgressPanel({
  task,
  currentChannel,
  wrappingUp,
  onSelectChannel,
  onControl,
  onWrapUpPlan,
}: {
  task: WorkflowTask
  currentChannel: string
  wrappingUp: boolean
  onSelectChannel: (ch: string, tab?: InspectorTab) => void
  onControl: (action: 'pause' | 'resume' | 'cancel') => Promise<void>
  onWrapUpPlan: () => Promise<void>
}) {
  const archived = isTaskArchived(task)
  const activeCh: 'pm' | 'architect' =
    task.channelActivity?.architect ||
    task.status === 'planning' ||
    task.status === 'delta_planning' ||
    task.status === 'awaiting_plan_approval' ||
    task.status === 'integrating' ||
    task.status === 'final_review' ||
    task.status === 'awaiting_merge' ||
    (task.pmStep === 'done' && task.status !== 'intake' && task.status !== 'awaiting_confirm')
      ? 'architect'
      : 'pm'

  const msgs = task.messages?.[activeCh] ?? []
  const hasStreamingMsg = msgs.some((m) => m.streaming)
  const subs = task.channelSubagents?.[activeCh] ?? []
  const runningSubs = subs.filter((s) => s.status === 'running').length
  const roleCfg = activeCh === 'pm' ? task.roleConfig.pm : task.roleConfig.architect
  const roleName = activeCh === 'pm' ? '产品经理（PM）' : '架构师'
  const actLabel =
    task.channelActivity?.[activeCh] ||
    (task.status === 'intake' ? '正在分析需求…' : task.status === 'planning' ? '正在设计架构与并发 DAG 计划…' : '')
  const isRunning = !archived && Boolean(actLabel)
  const startedAt = channelStartedAtOf(task, activeCh) || msgs[0]?.at || task.updatedAt
  const lastEventAt = Math.max(msgs[msgs.length - 1]?.at || 0, task.updatedAt || 0)

  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (!isRunning) return
    setNow(Date.now())
    const id = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(id)
  }, [isRunning, startedAt, lastEventAt])

  const { toolCount, milestones, recentTools } = useMemo(() => {
    const tools: WorkflowMsg[] = []
    const notes: WorkflowMsg[] = []
    for (const m of msgs) {
      if (m.role === 'tool') {
        tools.push(m)
      } else if ((m.role === 'assistant' || m.role === 'system') && m.text.trim()) {
        notes.push(m)
      }
    }
    return {
      toolCount: tools.length,
      milestones: notes.slice(-5).reverse(),
      recentTools: tools
        .slice(-6)
        .reverse()
        .map((m) => ({ msg: m, info: parseWorkflowTool(m.toolName, m.text, task.projectPath) })),
    }
  }, [msgs, task.projectPath])

  const hb = formatHeartbeat(lastEventAt, now)
  const sparkState = actLabel.startsWith('工具:') ? 'tool' : 'think'
  const color = agentColor[roleCfg.agent] ?? 'var(--rc-running)'

  const headline =
    task.status === 'intake'
      ? '产品经理正在分析需求与排查仓库背景'
      : task.status === 'awaiting_confirm'
        ? '需求待确认 · 确认后架构师将开始拆解执行单元'
        : task.status === 'planning'
          ? '架构师正在深度调研代码并设计并发拆解方案'
          : task.status === 'paused'
            ? '任务已暂停 · 可随时恢复续跑'
            : task.status === 'cancelled'
              ? '任务已取消'
              : '当前暂无执行单元'

  return (
    <div className="min-h-0 flex-1 overflow-y-auto p-4">
      <div className="mx-auto max-w-2xl space-y-4">
        {/* 1. 实时状态总览卡 */}
        <div className="space-y-3 rounded-xl border bg-card p-4">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div className="flex min-w-0 items-start gap-2.5">
              <div className="mt-0.5 flex size-7 shrink-0 items-center justify-center rounded-lg bg-muted/60">
                {isRunning ? (
                  <span className="inline-flex text-base" style={{ color }}>
                    {roleCfg.agent === 'claude' ? <Spark state={sparkState} /> : <DrawnSpark state={sparkState} />}
                  </span>
                ) : (
                  <Code2Icon className="size-4 text-muted-foreground" />
                )}
              </div>
              <div className="min-w-0">
                <h3 className="text-sm font-medium text-foreground">{headline}</h3>
                <div className="mt-1 flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
                  <AgentBadge agent={roleCfg.agent} />
                  <span className="font-medium text-foreground">{roleName}</span>
                  {roleCfg.model && <span className="font-mono text-[11px]">{roleCfg.model}</span>}
                  {roleCfg.effort && <span className="rounded bg-muted px-1.5 py-0.5 font-mono text-[10px]">{roleCfg.effort}</span>}
                </div>
              </div>
            </div>

            <div className="flex shrink-0 flex-wrap items-center gap-1.5">
              {currentChannel !== activeCh && (
                <Button size="xs" variant="outline" onClick={() => onSelectChannel(activeCh, 'chat')}>
                  <MessageSquareTextIcon className="size-3" />
                  在左侧查看{activeCh === 'pm' ? ' PM' : '架构师'}
                </Button>
              )}
              {!archived && task.status === 'planning' && isRunning && (
                <Button
                  size="xs"
                  variant="outline"
                  disabled={wrappingUp}
                  onClick={() => void onWrapUpPlan()}
                  className="border-primary/35 text-primary hover:bg-primary/10 hover:text-primary"
                >
                  {wrappingUp ? <Loader2Icon className="size-3 animate-spin" /> : <FastForwardIcon className="size-3" />}
                  催促立即产出方案
                </Button>
              )}
              {!archived && task.status === 'paused' && (
                <Button size="xs" variant="cta" onClick={() => void onControl('resume')}>
                  <PlayIcon className="size-3" />
                  恢复执行
                </Button>
              )}
            </div>
          </div>

          {isRunning && (
            <div className="space-y-2 rounded-lg border border-dashed border-(--rc-running)/35 bg-(--rc-running)/[0.04] px-3 py-2.5 text-xs">
              <div className="flex items-center justify-between gap-2">
                <span className="min-w-0 flex-1 truncate font-medium text-foreground rc-shine" style={{ '--p': color } as CSSProperties} title={actLabel}>
                  {actLabel}
                </span>
                {hasStreamingMsg ? (
                  <span className="shrink-0 font-mono text-[11px] text-(--rc-done) tabular-nums">正在输出…</span>
                ) : hb.text ? (
                  <span className={cn('shrink-0 font-mono text-[11px] tabular-nums', hb.quiet ? 'text-(--rc-waiting)' : 'text-(--rc-done)')}>
                    {hb.quiet ? `模型思考中 · ${hb.text}` : hb.text}
                  </span>
                ) : null}
              </div>
              <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-mono text-[11px] text-muted-foreground tabular-nums">
                <span>已运行 {formatElapsedCompact(now - startedAt)}</span>
                <span>·</span>
                <span>已调 {toolCount} 次工具</span>
                {subs.length > 0 && (
                  <>
                    <span>·</span>
                    <span className={runningSubs > 0 ? 'font-medium text-(--rc-running)' : undefined}>
                      {runningSubs > 0 ? `${runningSubs} 个后台子代理运行中` : `${subs.length} 个子代理已完成`}
                    </span>
                  </>
                )}
              </div>
            </div>
          )}

          {(task.waitingReason || task.lastError) && (
            <p
              className={cn(
                'rounded-lg px-3 py-2 text-xs leading-relaxed',
                task.lastError ? 'bg-(--rc-error)/8 text-(--rc-error)' : 'bg-(--rc-waiting)/10 text-(--rc-waiting)',
              )}
            >
              {task.waitingReason || task.lastError}
            </p>
          )}
        </div>

        {/* 2. 后台子代理进展（如有） */}
        {subs.length > 0 && (
          <div className="space-y-2 rounded-xl border bg-card p-3.5">
            <div className="flex items-center justify-between gap-2 text-xs font-medium text-muted-foreground">
              <span className="inline-flex items-center gap-1.5">
                <CpuIcon className="size-3.5 text-primary" />
                派生子代理（{subs.length}）
              </span>
              {runningSubs > 0 && <span className="text-(--rc-running) tabular-nums">{runningSubs} 并发运行中</span>}
            </div>
            <div className="grid gap-1.5 sm:grid-cols-2">
              {subs.map((sa) => (
                <div key={sa.id} className="flex items-center justify-between gap-2 rounded-lg bg-muted/35 px-2.5 py-2 text-xs">
                  <div className="min-w-0">
                    <div className="truncate font-medium text-foreground">{sa.name || '子代理'}</div>
                    {(sa.description || sa.step) && (
                      <div className="truncate text-[11px] text-muted-foreground">{sa.description || sa.step}</div>
                    )}
                  </div>
                  <Badge variant={sa.status === 'done' ? 'secondary' : 'outline'} className="shrink-0 text-[10px]">
                    {sa.status === 'running' ? '运行中' : sa.status === 'done' ? '已完成' : '异常'}
                  </Badge>
                </div>
              ))}
            </div>
          </div>
        )}

        {/* 3. 阶段进展播报（提炼人话进展，避免被几百条工具调用淹没） */}
        {milestones.length > 0 && (
          <div className="space-y-2 rounded-xl border bg-card p-3.5">
            <div className="flex items-center justify-between gap-2 text-xs">
              <span className="inline-flex items-center gap-1.5 font-medium text-muted-foreground">
                <MessageSquareTextIcon className="size-3.5" />
                最新阶段播报（最近 {milestones.length} 条）
              </span>
              <button
                type="button"
                onClick={() => onSelectChannel(activeCh, 'chat')}
                className="text-[11px] text-muted-foreground hover:text-foreground hover:underline"
              >
                查看完整对话
              </button>
            </div>
            <ol className="space-y-2">
              {milestones.map((m, idx) => (
                <li
                  key={m.id}
                  className={cn(
                    'rounded-lg px-3 py-2 text-xs leading-relaxed',
                    m.role === 'system'
                      ? m.isError
                        ? 'bg-(--rc-error)/8 text-(--rc-error)'
                        : 'bg-muted/40 text-muted-foreground'
                      : idx === 0
                        ? 'bg-primary/[0.06] text-foreground'
                        : 'bg-muted/30 text-muted-foreground',
                  )}
                >
                  <div className="mb-1 flex items-center justify-between gap-2 text-[11px] text-muted-foreground tabular-nums">
                    <span className="font-medium text-foreground">
                      {idx === 0 && m.role === 'assistant' ? '最新播报' : m.author || roleName}
                    </span>
                    <span className="font-mono">{formatClock(m.at)}</span>
                  </div>
                  <p className="line-clamp-3 whitespace-pre-wrap break-words">{cleanMilestonePreview(m.text)}</p>
                </li>
              ))}
            </ol>
          </div>
        )}

        {/* 4. 最近工具足迹（直观看到正在读哪些文件/跑什么调研命令） */}
        {recentTools.length > 0 && (
          <div className="space-y-2 rounded-xl border bg-card p-3.5">
            <div className="flex items-center justify-between gap-2 text-xs">
              <span className="inline-flex items-center gap-1.5 font-medium text-muted-foreground">
                <WrenchIcon className="size-3.5" />
                最近调研足迹（共 {toolCount} 次工具调用）
              </span>
              <button
                type="button"
                onClick={() => onSelectChannel(activeCh, 'chat')}
                className="text-[11px] text-muted-foreground hover:text-foreground hover:underline"
              >
                在左栏展开明细
              </button>
            </div>
            <ul className="divide-y rounded-lg border bg-muted/20">
              {recentTools.map(({ msg, info }) => (
                <li key={msg.id} className="flex items-center gap-2 px-2.5 py-1.5 text-xs">
                  <span className="inline-flex shrink-0" style={{ color: toolColor(info.canonicalName) }}>
                    {toolIcon(info.canonicalName)}
                  </span>
                  <span className="shrink-0 font-mono text-[11px] font-medium text-foreground">{info.displayName}</span>
                  <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-muted-foreground" title={info.summary}>
                    {info.summary}
                  </span>
                  <span className="shrink-0 font-mono text-[10px] text-muted-foreground/80 tabular-nums">{timeAgo(msg.at)}</span>
                </li>
              ))}
            </ul>
          </div>
        )}
      </div>
    </div>
  )
}
