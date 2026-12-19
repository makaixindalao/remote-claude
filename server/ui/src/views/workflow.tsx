import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState, type CSSProperties, type KeyboardEvent } from 'react'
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
  FileTextIcon,
  GitBranchIcon,
  GitMergeIcon,
  HandIcon,
  KanbanIcon,
  ListIcon,
  Loader2Icon,
  NetworkIcon,
  PauseIcon,
  PlayIcon,
  RefreshCwIcon,
  RotateCcwIcon,
  SearchIcon,
  SendIcon,
  ShieldAlertIcon,
  ShieldCheckIcon,
  SquareIcon,
  TerminalIcon,
  TestTube2Icon,
  Trash2Icon,
  XIcon,
} from 'lucide-react'
import { toast } from 'sonner'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { DropdownMenu, DropdownMenuContent, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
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
import { archiveWorkflowTask, deleteWorkflowTask, useWorkflowTask } from '@/hooks/use-workflows'
import { useIsMobile } from '@/hooks/use-mobile'
import { agentLabel, type Agent } from '@/lib/agents'
import { readLocal, writeLocal } from '@/lib/cache'
import { timeAgo } from '@/lib/format'
import { agentColor, toolColor } from '@/lib/palette'
import { usePane } from '@/lib/panes'
import { href, navigate } from '@/lib/route'
import { cn } from '@/lib/utils'
import { useView, type ToolMode } from '@/lib/view'
import {
  ARCH_STEPS,
  TASK_STATUS_LABEL,
  UNIT_STATUS_LABEL,
  archStepIndex,
  countOpenBlockingIssues,
  isTaskArchived,
  isUnitActive,
  isUnitBlocked,
  unitMicroSteps,
  workflowApi,
  type WorkflowArtifact,
  type WorkflowMsg,
  type WorkflowPermissionReq,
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

export function WorkflowView({ id }: { id: string }) {
  const { task, setTask, conn, error, refresh } = useWorkflowTask(id)
  const isMobile = useIsMobile()
  const pane = usePane()
  const compact = isMobile || pane.compact

  const [channel, setChannel] = useState<string>('pm')
  const [tab, setTab] = useState<InspectorTab>('chat')
  const [boardView, setBoardView] = useState<BoardView>('lanes')
  const [unitFilter, setUnitFilter] = useState<UnitFilter>('all')
  const [search, setSearch] = useState('')
  const [mobilePane, setMobilePane] = useState<MobilePane>('chat')

  // 桌面左右分栏拖拽宽度（默认 38%，28%~56%）
  const [splitPct, setSplitPct] = useState<number>(() => {
    const saved = readLocal<number>(SPLIT_KEY)
    return typeof saved === 'number' && saved >= 28 && saved <= 56 ? saved : 38
  })
  const containerRef = useRef<HTMLDivElement>(null)
  const laneRefs = useRef<Record<string, HTMLDivElement | null>>({})

  // 当切到新任务或单元被删时回落到 PM 频道
  useEffect(() => {
    if (!task) return
    if (channel !== 'pm' && channel !== 'architect' && !task.units.some((u) => u.id === channel)) {
      setChannel('pm')
    }
  }, [task, channel])

  const selectedUnit = useMemo(() => task?.units.find((u) => u.id === channel) ?? null, [task, channel])

  const selectChannel = useCallback(
    (next: string, nextTab: InspectorTab = 'chat') => {
      setChannel(next)
      setTab(nextTab)
      if (compact) setMobilePane('chat')
    },
    [compact],
  )

  const selectChannelChat = useCallback((next: string) => selectChannel(next, 'chat'), [selectChannel])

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
      (task && (task.status === 'awaiting_confirm' || task.status === 'awaiting_plan_approval' || task.status === 'awaiting_merge') ? 1 : 0)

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
        <PageHeader title="编排任务" />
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
        <PageHeader title="加载编排任务…" />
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
        const permChannel = p.unitId || (p.role === 'architect' ? 'architect' : 'pm')
        return tab !== 'chat' || permChannel !== channel
      })
    : []

  return (
    <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
      <PageHeader
        title={task.title}
        subtitle={
          <span className="inline-flex items-center gap-1.5">
            <a href={href.project(task.project)} className="hover:text-foreground hover:underline">
              {task.project}
            </a>
            <span>·</span>
            <span className="font-mono">{task.shortId}</span>
            <span>·</span>
            <span>{TASK_STATUS_LABEL[task.status] ?? task.status}</span>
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

        {!archived && !isTerminal && !isMerging && (
          <Button
            size="sm"
            variant="outline"
            onClick={() => void handleControl(isPaused ? 'resume' : 'pause')}
            title={isPaused ? '恢复任务调度' : '暂停新调度'}
          >
            {isPaused ? <PlayIcon className="size-3.5" /> : <PauseIcon className="size-3.5" />}
            <span className="hidden @2xl/header:inline">{isPaused ? '继续' : '暂停'}</span>
          </Button>
        )}

        {!archived && !isTerminal && !isMerging && (
          <Button size="sm" variant="outline" onClick={() => void handleControl('cancel')} title="取消任务">
            <SquareIcon className="size-3.5" />
            <span className="hidden @2xl/header:inline">取消</span>
          </Button>
        )}

        {!isMerging && (
          <Button
            size="sm"
            variant={archived ? 'outline' : 'ghost'}
            className={!archived ? 'text-muted-foreground hover:text-foreground' : undefined}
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
            className="text-muted-foreground hover:text-destructive"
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
              aria-label="显示选项"
              className={cn('text-muted-foreground', !pane.compact && 'sm:hidden')}
            >
              <EllipsisVerticalIcon />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className="w-56">
            <ViewMenuItems terminal={false} translate={false} separator={false} />
          </DropdownMenuContent>
        </DropdownMenu>
      </PageHeader>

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
              const targetCh = p.unitId || (p.role === 'architect' ? 'architect' : 'pm')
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
              ['chat', channel === 'pm' ? '对话 · PM' : channel === 'architect' ? '对话 · 架构' : `对话 · ${channel}`],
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
              selectedUnit={selectedUnit}
              tab={tab}
              onTabChange={setTab}
              onSelectChannel={selectChannel}
              onTaskChange={setTask}
              onRefresh={refresh}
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
              onSelectChannel={selectChannel}
              onSelectChannelChat={selectChannelChat}
              onTaskChange={setTask}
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
    </div>
  )
}

// ============================================================================
// 左栏：对话与检验舱（聚焦 PM / Architect / Unit，支持 Diff / 审查 / 测试 / 产物）
// ============================================================================

function LeftInspectorPane({
  task,
  channel,
  selectedUnit,
  tab,
  onTabChange,
  onSelectChannel,
  onTaskChange,
  onRefresh,
}: {
  task: WorkflowTask
  channel: string
  selectedUnit: WorkflowUnit | null
  tab: InspectorTab
  onTabChange: (t: InspectorTab) => void
  onSelectChannel: (ch: string, tab?: InspectorTab) => void
  onTaskChange: (t: WorkflowTask) => void
  onRefresh: () => Promise<void>
}) {
  const [draft, setDraft] = useState('')
  const [sending, setSending] = useState(false)
  const [busyAction, setBusyAction] = useState(false)
  const feedRef = useRef<HTMLDivElement>(null)
  const stickBottom = useRef(true)
  const view = useView()

  const messages: WorkflowMsg[] = task.messages?.[channel] ?? []
  const lastMsg = messages[messages.length - 1]
  const hasStreamingMsg = messages.some((m) => m.streaming)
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
  const workingSince = lastUserMsg?.at ?? busyStartRef.current

  const feedItems = useMemo(() => groupWorkflowMsgs(messages, view.tools), [messages, view.tools])

  // 消息更新或进入处理中状态时自动滚动到底部（仅当用户本就在底部）
  useEffect(() => {
    const el = feedRef.current
    if (!el || !stickBottom.current) return
    el.scrollTop = el.scrollHeight
  }, [messages.length, lastMsg?.text, activeLabel, view.tools, channel, tab])

  const onFeedScroll = () => {
    const el = feedRef.current
    if (!el) return
    stickBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 64
  }

  const archived = isTaskArchived(task)
  const canSend =
    !archived &&
    (channel === 'pm' ||
      channel === 'architect' ||
      (selectedUnit !== null && Boolean(selectedUnit.humanTakeover) && !selectedUnit.terminalChatId))

  const send = async () => {
    const text = draft.trim()
    if (!text || sending || !canSend) return
    setSending(true)
    try {
      const updated = await workflowApi.sendMessage(task.id, channel, text)
      onTaskChange(updated)
      setDraft('')
      stickBottom.current = true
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
    action: 'retry' | 'takeover' | 'release_takeover' | 'redesign' | 'force_approve' | 'resume_terminal',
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

  const tabs: { key: InspectorTab; label: string; show: boolean }[] = [
    { key: 'chat', label: '对话', show: true },
    { key: 'diff', label: '代码 Diff', show: Boolean(selectedUnit || task.integrationSha) },
    { key: 'review', label: '审查与子代理', show: Boolean(selectedUnit) },
    { key: 'test', label: '测试日志', show: Boolean(selectedUnit) },
    { key: 'artifacts', label: `产物 (${task.artifacts.length})`, show: true },
  ]

  const activeTabs = tabs.filter((t) => t.show)
  const safeTab: InspectorTab = activeTabs.some((t) => t.key === tab) ? tab : 'chat'

  const canMutateUnits = !isTaskArchived(task) && (task.status === 'executing' || task.status === 'paused')

  const pendingPerms = (task.permissions ?? []).filter((p) =>
    channel === 'pm' ? p.role === 'pm' || !p.unitId : channel === 'architect' ? p.role === 'architect' : p.unitId === channel,
  )

  return (
    <>
      {/* 聚焦对象抬头栏 */}
      <div className="flex shrink-0 items-center justify-between gap-2 border-b bg-muted/20 px-3 py-2">
        <div className="flex min-w-0 items-center gap-2">
          {channel !== 'pm' && (
            <Button variant="ghost" size="xs" className="shrink-0 text-muted-foreground" onClick={() => onSelectChannel('pm', 'chat')}>
              <ArrowLeftIcon className="size-3.5" />
              回 PM
            </Button>
          )}
          <div className="flex min-w-0 items-center gap-1.5">
            <AgentBadge agent={focusRoleAgent} />
            <span className="truncate text-sm font-medium">
              {channel === 'pm'
                ? '产品经理（PM）'
                : channel === 'architect'
                  ? '架构师'
                  : `${selectedUnit?.id ?? channel} · ${selectedUnit?.title ?? ''}`}
            </span>
            {focusRoleModel && <span className="hidden truncate font-mono text-[11px] text-muted-foreground sm:inline">{focusRoleModel}</span>}
          </div>
        </div>

        {selectedUnit && (
          <div className="flex shrink-0 items-center gap-1">
            <Button
              size="xs"
              variant={selectedUnit.humanTakeover ? 'default' : 'outline'}
              disabled={busyAction || !canMutateUnits || selectedUnit.status === 'done' || (!selectedUnit.humanTakeover && !selectedUnit.worktreePath)}
              onClick={() => void runUnitAction(selectedUnit.id, selectedUnit.humanTakeover ? 'release_takeover' : 'takeover')}
              title={
                !canMutateUnits
                  ? '仅执行或暂停阶段支持人工接管'
                  : selectedUnit.status === 'done'
                    ? '该单元已合入集成分支'
                    : selectedUnit.humanTakeover
                      ? '退出人工接管并恢复自动编排'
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

      {/* 子标签切换栏 */}
      <div className="flex shrink-0 items-center gap-1 overflow-x-auto border-b px-3 py-1.5 [scrollbar-width:none]">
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

      {/* 内容区 */}
      {safeTab === 'chat' && (
        <div className="flex min-h-0 flex-1 flex-col">
          <div ref={feedRef} onScroll={onFeedScroll} className="min-h-0 flex-1 space-y-3 overflow-y-auto p-3.5">
            {messages.length === 0 && !isBusy ? (
              <div className="flex h-full flex-col items-center justify-center gap-1.5 py-12 text-center text-xs text-muted-foreground">
                <BotIcon className="size-6 opacity-50" />
                <p>该角色频道尚无对话记录</p>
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
                    author={channel === 'pm' ? '产品经理' : channel === 'architect' ? '架构师' : `${selectedUnit?.id ?? channel} 程序员`}
                    label={activeLabel}
                    since={workingSince}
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
          <GateActionBar task={task} onTaskChange={onTaskChange} onRefresh={onRefresh} />

          {/* 底部输入区 */}
          <div className="shrink-0 border-t bg-background p-2.5">
            {canSend ? (
              <div className="flex items-end gap-2">
                <Textarea
                  rows={2}
                  value={draft}
                  onChange={(e) => setDraft(e.target.value)}
                  onKeyDown={onKeyDown}
                  placeholder={
                    channel === 'pm'
                      ? '补充需求细节或回答产品经理的问题…（Enter 发送，Shift+Enter 换行）'
                      : channel === 'architect'
                        ? '向架构师补充技术约束或调整意见…'
                        : `向 ${selectedUnit?.id} 开发代理发送接管指令…`
                  }
                  className="max-h-36 min-h-10 resize-none overflow-y-auto text-sm"
                />
                <Button
                  size="icon"
                  variant="cta"
                  disabled={sending || !draft.trim()}
                  onClick={() => void send()}
                  aria-label="发送消息"
                >
                  {sending ? <Loader2Icon className="size-4 animate-spin" /> : <SendIcon className="size-4" />}
                </Button>
              </div>
            ) : (
              <div className="flex items-center justify-between gap-2 rounded-lg bg-muted/45 px-3 py-2 text-xs text-muted-foreground">
                <span>
                  {archived
                    ? '该任务已归档，取消归档后可继续沟通或恢复执行。'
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
      )}

      {safeTab === 'diff' && (
        <WorkflowCommitDiff project={task.project} base={diffBase} head={diffHead} cwd={diffCwd} />
      )}

      {safeTab === 'review' && selectedUnit && (
        <UnitReviewInspector task={task} unit={selectedUnit} busyAction={busyAction} onUnitAction={runUnitAction} />
      )}

      {safeTab === 'test' && selectedUnit && <UnitTestLogInspector taskId={task.id} unit={selectedUnit} />}

      {safeTab === 'artifacts' && <ArtifactInspector taskId={task.id} artifacts={task.artifacts} />}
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

function ChannelWorkingRow({
  agent,
  author,
  label,
  since,
}: {
  agent: Agent
  author: string
  label: string
  since: number
}) {
  const [elapsedSec, setElapsedSec] = useState(() => Math.max(0, Math.floor((Date.now() - since) / 1000)))
  useEffect(() => {
    const update = () => setElapsedSec(Math.max(0, Math.floor((Date.now() - since) / 1000)))
    update()
    const id = window.setInterval(update, 1000)
    return () => window.clearInterval(id)
  }, [since])

  const sparkState = label.startsWith('工具:') ? 'tool' : 'think'
  const color = agentColor[agent] ?? 'var(--rc-running)'
  const elapsed = elapsedSec >= 60 ? `${Math.floor(elapsedSec / 60)}m ${elapsedSec % 60}s` : `${elapsedSec}s`

  return (
    <div className="flex items-center gap-2 rounded-xl border border-dashed border-(--rc-running)/35 bg-(--rc-running)/[0.04] px-3 py-2 text-xs">
      <span className="inline-flex shrink-0 text-sm" style={{ color }}>
        {agent === 'claude' ? <Spark state={sparkState} /> : <DrawnSpark state={sparkState} />}
      </span>
      <AgentBadge agent={agent} />
      <span className="shrink-0 font-medium text-foreground">{author}</span>
      <span className="min-w-0 flex-1 truncate text-muted-foreground rc-shine" style={{ '--p': color } as CSSProperties}>
        {label}
      </span>
      <span className="shrink-0 font-mono text-[11px] text-muted-foreground tabular-nums">已用 {elapsed}</span>
    </div>
  )
}

function ChatMessageRow({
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

  return (
    <div className="space-y-1">
      <div className="flex items-center gap-1.5 text-[11px] text-muted-foreground">
        {msg.agent && <AgentBadge agent={msg.agent} />}
        {msg.author && <span className="font-medium text-foreground">{msg.author}</span>}
        <span>{timeAgo(msg.at)}</span>
        {msg.streaming && <Loader2Icon className="size-3 animate-spin text-(--rc-running)" />}
      </div>
      <div className="min-w-0">
        <Markdown text={msg.text || (msg.streaming ? '…' : '')} className="text-sm leading-relaxed" />
      </div>
    </div>
  )
}

function PermissionBanner({ taskId, perm, onJump }: { taskId: string; perm: WorkflowPermissionReq; onJump?: () => void }) {
  const [busy, setBusy] = useState(false)
  const decide = async (allow: boolean) => {
    setBusy(true)
    try {
      await workflowApi.respondPermission(taskId, perm.id, allow)
      toast.success(allow ? '已放行操作' : '已拒绝操作')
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
      <p className="mt-1.5 font-mono text-foreground break-all">{perm.summary}</p>
      <div className="mt-2.5 flex justify-end gap-2">
        <Button size="xs" variant="outline" disabled={busy} onClick={() => void decide(false)}>
          <XIcon className="size-3" /> 拒绝
        </Button>
        <Button size="xs" variant="default" disabled={busy} onClick={() => void decide(true)}>
          <CheckIcon className="size-3" /> 允许执行
        </Button>
      </div>
    </div>
  )
}

function GateActionBar({
  task,
  onTaskChange,
  onRefresh,
}: {
  task: WorkflowTask
  onTaskChange: (t: WorkflowTask) => void
  onRefresh: () => Promise<void>
}) {
  const [specText, setSpecText] = useState(task.specSummary || task.rawPrompt)
  const [showSpecEditor, setShowSpecEditor] = useState(false)
  const specDirtyRef = useRef(false)
  const lastTaskIdRef = useRef(task.id)
  const [tier, setTier] = useState(task.suggestedTier || (task.tier === 'auto' ? 'standard' : task.tier) || 'standard')
  const [approveSuggested, setApproveSuggested] = useState(false)
  const [cleanupMerge, setCleanupMerge] = useState(true)
  const [busy, setBusy] = useState(false)

  useEffect(() => {
    if (lastTaskIdRef.current !== task.id) {
      lastTaskIdRef.current = task.id
      specDirtyRef.current = false
      setSpecText(task.specSummary || task.rawPrompt)
      return
    }
    if (!specDirtyRef.current) {
      setSpecText(task.specSummary || task.rawPrompt)
    }
  }, [task.id, task.specSummary, task.rawPrompt])

  useEffect(() => {
    if (task.suggestedTier) setTier(task.suggestedTier)
  }, [task.suggestedTier])

  const handleActionError = (e: unknown) => {
    const msg = e instanceof Error ? e.message : String(e)
    toast.error(msg)
    if (msg.includes('期望版本') || msg.includes('状态已更新') || msg.includes('状态已变更') || msg.includes('主线分支')) {
      void onRefresh()
    }
  }

  if (isTaskArchived(task)) return null

  if (task.status === 'awaiting_confirm') {
    const confirmSpec = async () => {
      setBusy(true)
      try {
        const updated = await workflowApi.confirmSpec(task.id, {
          expectedVersion: task.version,
          specText: specText.trim() || task.rawPrompt,
          tier,
        })
        onTaskChange(updated)
        toast.success('需求已确认，架构师开始设计方案')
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
            <AlertCircleIcon className="size-3.5 shrink-0" />
            <span>待确认需求规格（可继续与 PM 沟通或编辑）</span>
          </span>
          <div className="flex items-center gap-1.5">
            <Button
              size="xs"
              variant="ghost"
              className="text-muted-foreground hover:text-foreground"
              onClick={() => setShowSpecEditor((v) => !v)}
            >
              <ChevronRightIcon className={cn('size-3.5 transition-transform', showSpecEditor && 'rotate-90')} />
              {showSpecEditor ? '收起规格' : '查看/编辑规格'}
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
        {showSpecEditor && (
          <Textarea
            rows={5}
            value={specText}
            onChange={(e) => {
              specDirtyRef.current = true
              setSpecText(e.target.value)
            }}
            className="field-sizing-fixed h-36 max-h-60 min-h-20 resize-y overflow-y-auto bg-background text-xs"
            placeholder="确认交给架构师的需求摘要…"
          />
        )}
        <div className="flex justify-end">
          <Button size="sm" variant="cta" disabled={busy} onClick={() => void confirmSpec()}>
            {busy ? <Loader2Icon className="size-3.5 animate-spin" /> : <CheckIcon className="size-3.5" />}
            确认需求并交给架构师
          </Button>
        </div>
      </div>
    )
  }

  if (task.status === 'awaiting_plan_approval') {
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
          approveAllSuggestedTests: approveSuggested,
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
            <AlertCircleIcon className="size-3.5" />
            架构师计划待审批 · {task.features.length} 特性 / {task.units.length} 单元
          </span>
          <span className="font-mono text-muted-foreground tabular-nums">并发上限 {task.roleConfig.maxConcurrentAgents}</span>
        </div>
        {suggestedItems.length > 0 && (
          <div className="space-y-2 rounded-lg border bg-background/80 p-2.5">
            <label className="flex cursor-pointer items-center gap-2 text-foreground">
              <Checkbox checked={approveSuggested} onCheckedChange={(v) => setApproveSuggested(v === true)} />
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
          <Button size="sm" variant="cta" disabled={busy} onClick={() => void approvePlan()}>
            {busy ? <Loader2Icon className="size-3.5 animate-spin" /> : <PlayIcon className="size-3.5" />}
            批准计划并启动并行开发
          </Button>
        </div>
      </div>
    )
  }

  if (task.status === 'awaiting_merge') {
    const liveBaseSha = task.currentBaseSha || task.baseSha
    const baseMoved = Boolean(task.currentBaseSha && task.currentBaseSha !== task.baseSha)
    const testsConfigured = (task.roleConfig.testSteps?.length ?? 0) > 0
    const mergeMain = async () => {
      if (baseMoved) {
        const ok = await confirm({
          title: `主线分支 ${task.baseBranch} 已前进`,
          subject: `${task.baseSha.slice(0, 8)} → ${liveBaseSha.slice(0, 8)}`,
          description: `任务创建后主线已有新提交。确认继续将基于最新主线 ${liveBaseSha.slice(0, 8)} 执行 --no-ff 合并（如遇冲突会自动中止并保持主工作区干净）。`,
          action: '确认基于最新主线合并',
        })
        if (!ok) return
      }
      setBusy(true)
      try {
        const updated = await workflowApi.mergeMain(task.id, {
          expectedVersion: task.version,
          expectedBaseSha: liveBaseSha,
          cleanup: cleanupMerge,
        })
        onTaskChange(updated)
        if (updated.cleanupWarning) {
          toast.warning(updated.cleanupWarning)
        } else {
          toast.success(`已合入主线分支 ${task.baseBranch}`)
        }
      } catch (e) {
        handleActionError(e)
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
              {testsConfigured
                ? `集成测试与架构终验通过，可合入主线 ${task.baseBranch}`
                : `架构终验通过（未配置自动化测试），可合入主线 ${task.baseBranch}`}
            </span>
          </div>
          {task.finalSummary && <p className="text-muted-foreground">{task.finalSummary}</p>}
          {baseMoved && (
            <p className="rounded-md bg-(--rc-waiting)/12 px-2 py-1 text-(--rc-waiting) tabular-nums">
              提示：{task.baseBranch} 已从 {task.baseSha.slice(0, 8)} 前进至 {liveBaseSha.slice(0, 8)}，合入时将确认并尝试 --no-ff 合并。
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

  if (task.status === 'completed' && task.cleanupWarning) {
    return (
      <div className="shrink-0 border-t border-(--rc-waiting)/40 bg-(--rc-waiting)/[0.06] px-3 py-2 text-xs text-(--rc-waiting)">
        {task.cleanupWarning}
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
    action: 'retry' | 'takeover' | 'release_takeover' | 'redesign' | 'force_approve' | 'resume_terminal',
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
              <Button size="xs" variant="default" disabled={busyAction} onClick={() => void onUnitAction(unit.id, 'retry')}>
                <RotateCcwIcon className="size-3" /> 重试本轮
              </Button>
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
                  className="field-sizing-fixed max-h-36 min-h-16 resize-y overflow-y-auto bg-background text-xs"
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

function ArtifactInspector({ taskId, artifacts }: { taskId: string; artifacts: WorkflowArtifact[] }) {
  const [selectedId, setSelectedId] = useState<string>(artifacts[0]?.id ?? '')
  const [content, setContent] = useState('')
  const [loading, setLoading] = useState(false)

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
            onClick={() => setSelectedId(a.id)}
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
  onSelectChannel,
  onSelectChannelChat,
  onTaskChange,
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
  onSelectChannel: (ch: string, tab?: InspectorTab) => void
  onSelectChannelChat: (ch: string) => void
  onTaskChange: (t: WorkflowTask) => void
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

  const quickUnitAction = async (unitId: string, action: 'retry' | 'takeover' | 'redesign' | 'force_approve') => {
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

        {/* 水平 5 步进程轨 */}
        <ol className="grid grid-cols-5 gap-1.5">
          {ARCH_STEPS.map((s, idx) => {
            const done = stepIdx > idx || task.status === 'completed'
            const active = stepIdx === idx && task.status !== 'completed' && task.status !== 'intake' && task.status !== 'awaiting_confirm'
            return (
              <li
                key={s.key}
                className={cn(
                  'flex items-center gap-1.5 rounded-lg border px-2 py-1.5 text-xs transition-colors',
                  done
                    ? 'border-(--rc-done)/30 bg-(--rc-done)/[0.05] text-foreground'
                    : active
                      ? 'border-primary/50 bg-primary/[0.06] font-medium text-foreground'
                      : 'border-transparent bg-muted/45 text-muted-foreground',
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
              </li>
            )
          })}
        </ol>
      </div>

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
                  className="h-7 pl-8 text-xs"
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

      {/* 3. 主调度区 */}
      {task.units.length === 0 ? (
        <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-2 p-8 text-center">
          {task.status === 'intake' || task.status === 'planning' ? (
            <Loader2Icon className="size-7 animate-spin text-primary" />
          ) : (
            <Code2Icon className="size-7 text-muted-foreground/50" />
          )}
          <p className="text-sm font-medium text-foreground">
            {task.status === 'intake'
              ? '产品经理正在分析需求'
              : task.status === 'awaiting_confirm'
                ? '请在左侧确认需求规格，确认后架构师将开始拆分特性与执行单元'
                : task.status === 'planning'
                  ? '架构师正在设计架构与并发 DAG 计划…'
                  : '当前暂无执行单元'}
          </p>
          <p className="max-w-md text-xs text-muted-foreground">
            特性与执行单元数量不受固定上限限制，架构师会根据任务复杂度自由编排并行与串行依赖。
          </p>
        </div>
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
                    <span className="w-12 shrink-0 font-mono font-medium text-muted-foreground">{u.id}</span>
                    <div className="min-w-0 flex-1">
                      <div className="truncate text-sm font-medium text-foreground">{u.title}</div>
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
  onAction: (unitId: string, action: 'retry' | 'takeover' | 'redesign' | 'force_approve') => Promise<void>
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
                <Button size="xs" variant="default" onClick={() => void onAction(unit.id, 'retry')}>
                  重试
                </Button>
                {unit.worktreePath && (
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
  const hasGate = task.status === 'awaiting_confirm' || task.status === 'awaiting_plan_approval' || task.status === 'awaiting_merge'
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
          <GateActionBar task={task} onTaskChange={onTaskChange} onRefresh={onRefresh} />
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
