import { useCallback, useMemo, useState } from 'react'
import {
  Background,
  BackgroundVariant,
  Controls,
  Handle,
  MiniMap,
  Position,
  ReactFlow,
  ReactFlowProvider,
  useReactFlow,
  type Edge,
  type Node,
  type NodeProps,
  type OnNodesChange,
  type Viewport,
} from '@xyflow/react'
import '@xyflow/react/dist/style.css'
import { AlertCircleIcon, BotIcon, CheckCircle2Icon, CompassIcon, FolderGit2Icon, GitBranchIcon, LayersIcon, ShieldCheckIcon, WrenchIcon } from 'lucide-react'
import { AgentBadge } from '@/components/agent-badge'
import { Button } from '@/components/ui/button'
import { useData } from '@/hooks/use-data'
import { readLocal, writeLocal } from '@/lib/cache'
import { hostKey } from '@/lib/host'
import { href, navigate } from '@/lib/route'
import { cn } from '@/lib/utils'
import {
  ARCH_STEPS,
  TASK_STATUS_LABEL,
  UNIT_STATUS_LABEL,
  channelRoleShortLabel,
  isTaskWaiting,
  isUnitActive,
  isUnitBlocked,
  taskStageProgress,
  unitMicroSteps,
  type WorkflowTask,
  type WorkflowTaskSummary,
  type WorkflowUnit,
  type WorkflowUnitDigest,
} from '@/lib/workflow'

// ============================================================================
// L1 全局语义缩放无边画布（ComfyUI 风格 + Operate 暖色调克制美学）
//   远景 (< 0.55)：项目容器汇总（任务数 / 活跃 / 待处理）
//   中景 (0.55–0.95)：展开项目下每个任务的阶段与进度
//   近景 (>= 0.95)：展开活跃单元、多方审查徽章与原生子代理数
//   左上角常驻「待我处理」防迷路定位条，点击 fitView 平滑聚焦节点
// ============================================================================

type ZoomTier = 'far' | 'mid' | 'near'

function zoomTierOf(z: number): ZoomTier {
  if (z < 0.55) return 'far'
  if (z < 0.95) return 'mid'
  return 'near'
}

type ProjectNodeData = {
  project: string
  tasks: WorkflowTaskSummary[]
  tier: ZoomTier
}

type TaskNodeData = {
  task: WorkflowTaskSummary
  tier: ZoomTier
}

type UnitOverviewNodeData = {
  taskId: string
  unit: WorkflowUnitDigest
  tier: ZoomTier
}

function ProjectGroupNode({ data }: NodeProps<Node<ProjectNodeData>>) {
  const { project, tasks, tier } = data
  const { projectName } = useData()
  const waiting = tasks.reduce((acc, t) => acc + (isTaskWaiting(t) ? 1 : 0), 0)
  const active = tasks.reduce((acc, t) => acc + t.activeUnits, 0)
  return (
    <div
      className={cn(
        'w-72 rounded-xl border bg-card px-4 py-3 text-card-foreground transition-colors',
        waiting > 0 ? 'border-(--rc-waiting)/50' : 'border-border',
      )}
    >
      <Handle type="source" position={Position.Right} className="!size-2 !border-none !bg-border" />
      <div className="flex items-center justify-between gap-2">
        <div className="flex min-w-0 items-center gap-2">
          <FolderGit2Icon className="size-4 shrink-0 text-primary" />
          <span className="truncate text-sm font-semibold">{projectName(project)}</span>
        </div>
        {waiting > 0 && (
          <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-(--rc-waiting)/15 px-2 py-0.5 text-[11px] font-medium text-(--rc-waiting) tabular-nums">
            <AlertCircleIcon className="size-3" />
            {waiting} 待处理
          </span>
        )}
      </div>
      <div className="mt-2 flex items-center gap-3 text-xs text-muted-foreground tabular-nums">
        <span>{tasks.length} 个任务</span>
        <span>·</span>
        <span className={active > 0 ? 'font-medium text-(--rc-running)' : undefined}>{active} 活跃单元</span>
      </div>
      {tier === 'far' && (
        <div className="mt-2.5 flex flex-wrap gap-1">
          {tasks.slice(0, 4).map((t) => (
            <button
              key={t.id}
              type="button"
              onClick={() => navigate(href.workflow(t.id))}
              className="max-w-full truncate rounded-md bg-muted/70 px-2 py-0.5 text-[11px] text-foreground transition-colors hover:bg-muted"
            >
              {t.title}
            </button>
          ))}
        </div>
      )}
    </div>
  )
}

function TaskSummaryNode({ data }: NodeProps<Node<TaskNodeData>>) {
  const { task } = data
  const waiting = isTaskWaiting(task)
  const pct = taskStageProgress(task)
  return (
    <div
      onDoubleClick={() => navigate(href.workflow(task.id))}
      className={cn(
        'w-80 cursor-pointer rounded-xl border bg-card px-4 py-3 text-card-foreground transition-colors hover:border-primary/50',
        waiting ? 'border-(--rc-waiting)/60 bg-(--rc-waiting)/[0.03]' : 'border-border',
      )}
    >
      <Handle type="target" position={Position.Left} className="!size-2 !border-none !bg-border" />
      <Handle type="source" position={Position.Right} className="!size-2 !border-none !bg-border" />
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="truncate text-sm font-medium">{task.title}</div>
          <div className="mt-0.5 flex items-center gap-1.5 text-[11px] text-muted-foreground">
            <span className="font-mono">{task.shortId}</span>
            <span>·</span>
            <span>{TASK_STATUS_LABEL[task.status] ?? task.status}</span>
          </div>
        </div>
        <button
          type="button"
          onClick={() => navigate(href.workflow(task.id))}
          className="shrink-0 rounded-md border px-2 py-0.5 text-[11px] text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
        >
          进入
        </button>
      </div>
      <div className="mt-2.5 h-1.5 overflow-hidden rounded-full bg-muted">
        <div className="h-full rounded-full bg-primary transition-all" style={{ width: `${pct}%` }} />
      </div>
      {task.liveActivity && (
        <div className="mt-2 flex items-center justify-between gap-2 text-[11px] tabular-nums">
          <span className="truncate font-medium text-(--rc-running)">
            {task.activeChannel ? `${channelRoleShortLabel(task.activeChannel)} · ` : ''}
            {task.liveActivity}
          </span>
          {Boolean(task.activeToolCount) && <span className="shrink-0 font-mono text-muted-foreground">{task.activeToolCount}工具</span>}
        </div>
      )}
      <div className="mt-2 flex items-center justify-between text-[11px] text-muted-foreground tabular-nums">
        <span>
          {task.totalUnits > 0 ? `${task.featureCount} 特性 · ${task.doneUnits}/${task.totalUnits} 单元` : `分支 ${task.baseBranch}`}
        </span>
        {task.waitingCount > 0 && <span className="font-medium text-(--rc-waiting)">{task.waitingCount} 项待确认</span>}
      </div>
    </div>
  )
}

function UnitOverviewNode({ data }: NodeProps<Node<UnitOverviewNodeData>>) {
  const { taskId, unit } = data
  const blocked = isUnitBlocked(unit.status)
  const active = isUnitActive(unit.status)
  const steps = unitMicroSteps(unit.status)
  return (
    <div
      onClick={() => navigate(href.workflow(taskId))}
      className={cn(
        'w-64 cursor-pointer rounded-xl border bg-card px-3 py-2.5 text-card-foreground transition-colors hover:border-primary/50',
        blocked && 'border-(--rc-waiting)/60 bg-(--rc-waiting)/[0.03]',
        unit.status === 'done' && 'border-(--rc-done)/35',
      )}
    >
      <Handle type="target" position={Position.Left} className="!size-2 !border-none !bg-border" />
      <Handle type="source" position={Position.Right} className="!size-2 !border-none !bg-border" />
      <div className="flex items-center justify-between gap-1.5">
        <span className="truncate text-xs font-medium">
          <span className="mr-1 font-mono text-muted-foreground">{unit.id}</span>
          {unit.title}
        </span>
        <span
          className={cn(
            'shrink-0 rounded-full px-1.5 py-0.5 text-[10px] font-medium',
            unit.status === 'done'
              ? 'bg-(--rc-done)/12 text-(--rc-done)'
              : blocked
                ? 'bg-(--rc-waiting)/15 text-(--rc-waiting)'
                : active
                  ? 'bg-(--rc-running)/12 text-(--rc-running)'
                  : 'bg-muted text-muted-foreground',
          )}
        >
          {UNIT_STATUS_LABEL[unit.status] ?? unit.status}
        </span>
      </div>
      <div className="mt-2 grid grid-cols-4 gap-1">
        {steps.map((st, i) => (
          <div
            key={i}
            className={cn(
              'h-1 rounded-full',
              st === 2 ? 'bg-(--rc-done)' : st === 1 ? 'bg-(--rc-running)' : st === -1 ? 'bg-(--rc-waiting)' : 'bg-muted',
            )}
          />
        ))}
      </div>
      <div className="mt-2 flex items-center justify-between gap-2 text-[11px] text-muted-foreground">
        <div className="flex items-center gap-1.5 truncate">
          <AgentBadge agent={unit.devAgent} />
          {unit.currentRound > 0 && <span className="font-mono tabular-nums">R{unit.currentRound}</span>}
          {unit.subagentCount > 0 && <span className="tabular-nums">{unit.subagentCount} 子代理</span>}
        </div>
        {(unit.openP0 > 0 || unit.openP1 > 0) && (
          <span className="shrink-0 font-mono text-(--rc-error) tabular-nums">
            {unit.openP0}P0/{unit.openP1}P1
          </span>
        )}
      </div>
    </div>
  )
}

const overviewNodeTypes = {
  project: ProjectGroupNode,
  task: TaskSummaryNode,
  unit: UnitOverviewNode,
}

function OverviewCanvasInner({ tasks }: { tasks: WorkflowTaskSummary[] }) {
  const rf = useReactFlow()
  const [tier, setTier] = useState<ZoomTier>('mid')
  const posKey = hostKey('rcweb.wf.canvas.pos')
  const [savedPos, setSavedPos] = useState<Record<string, { x: number; y: number }>>(() => readLocal(posKey) ?? {})

  const { nodes, edges } = useMemo(() => {
    const byProject = new Map<string, WorkflowTaskSummary[]>()
    for (const t of tasks) {
      const list = byProject.get(t.project) ?? []
      list.push(t)
      byProject.set(t.project, list)
    }
    const outNodes: Node[] = []
    const outEdges: Edge[] = []
    let yCursor = 40

    for (const [project, list] of byProject.entries()) {
      const projId = `proj:${project}`
      const blockHeight = Math.max(150, list.length * 160)
      outNodes.push({
        id: projId,
        type: 'project',
        position: savedPos[projId] ?? { x: 40, y: yCursor },
        data: { project, tasks: list, tier } satisfies ProjectNodeData,
      })

      if (tier !== 'far') {
        let taskY = yCursor
        for (const t of list) {
          const tId = `task:${t.id}`
          outNodes.push({
            id: tId,
            type: 'task',
            position: savedPos[tId] ?? { x: 400, y: taskY },
            data: { task: t, tier } satisfies TaskNodeData,
          })
          outEdges.push({
            id: `e:${projId}->${tId}`,
            source: projId,
            target: tId,
            style: { stroke: 'var(--border)', strokeWidth: 1.5 },
          })

          if (tier === 'near' && t.units?.length) {
            let uY = taskY
            for (const u of t.units) {
              const uId = `unit:${t.id}:${u.id}`
              outNodes.push({
                id: uId,
                type: 'unit',
                position: savedPos[uId] ?? { x: 800, y: uY },
                data: { taskId: t.id, unit: u, tier } satisfies UnitOverviewNodeData,
              })
              outEdges.push({
                id: `e:${tId}->${uId}`,
                source: tId,
                target: uId,
                animated: isUnitActive(u.status),
                style: { stroke: isUnitBlocked(u.status) ? 'var(--rc-waiting)' : 'var(--border)', strokeWidth: 1.5 },
              })
              uY += 116
            }
            taskY = Math.max(taskY + 150, uY + 24)
          } else {
            taskY += 150
          }
        }
        yCursor = Math.max(yCursor + blockHeight, taskY + 32)
      } else {
        yCursor += 140
      }
    }
    return { nodes: outNodes, edges: outEdges }
  }, [tasks, tier, savedPos])

  const waitingTasks = useMemo(() => tasks.filter(isTaskWaiting), [tasks])

  const onMoveEnd = useCallback((_: unknown, vp: Viewport) => {
    setTier(zoomTierOf(vp.zoom))
  }, [])

  const onNodesChange = useCallback<OnNodesChange<Node>>((changes) => {
    const posUpdates: Record<string, { x: number; y: number }> = {}
    let hasMove = false
    for (const ch of changes.getByType('position')) {
      if (ch.position) {
        posUpdates[ch.id] = ch.position
        hasMove = true
      }
    }
    if (hasMove) {
      setSavedPos((prev) => ({ ...prev, ...posUpdates }))
    }
  }, [])

  const onNodeDragStop = useCallback(
    (_: unknown, node: Node) => {
      setSavedPos((prev) => {
        const next = { ...prev, [node.id]: node.position }
        writeLocal(posKey, next)
        return next
      })
    },
    [posKey],
  )

  const focusTask = (taskId: string) => {
    const targetId = `task:${taskId}`
    if (tier === 'far') setTier('mid')
    window.setTimeout(() => {
      void rf.fitView({ nodes: [{ id: targetId }], padding: 0.6, duration: 240 })
    }, 60)
  }

  return (
    <div className="relative h-full w-full">
      <ReactFlow
        nodes={nodes}
        edges={edges}
        nodeTypes={overviewNodeTypes}
        onNodesChange={onNodesChange}
        onMoveEnd={onMoveEnd}
        onNodeDragStop={onNodeDragStop}
        fitView
        minZoom={0.25}
        maxZoom={1.6}
        proOptions={{ hideAttribution: true }}
        className="bg-background"
      >
        <Background variant={BackgroundVariant.Dots} gap={20} size={1.2} color="var(--border)" />
        <Controls className="!rounded-xl !border !border-border !bg-card !shadow-none" />
        <MiniMap
          className="!rounded-xl !border !border-border !bg-card"
          nodeColor="var(--muted-foreground)"
          maskColor="color-mix(in oklch, var(--background) 70%, transparent)"
        />
      </ReactFlow>

      {/* 左上角反迷路悬浮条：缩放层级指示 + 待我处理一键聚焦 */}
      <div className="pointer-events-none absolute top-3 left-3 z-10 flex max-w-md flex-col gap-2">
        <div className="pointer-events-auto inline-flex w-fit items-center gap-2 rounded-xl border bg-card/95 px-3 py-1.5 text-xs backdrop-blur-sm">
          <CompassIcon className="size-3.5 text-primary" />
          <span className="font-medium">
            {tier === 'far' ? '远景 · 项目总览' : tier === 'mid' ? '中景 · 任务链条' : '近景 · 单元与子代理'}
          </span>
          <span className="text-muted-foreground">· 滚轮缩放切换层级</span>
        </div>

        {waitingTasks.length > 0 && (
          <div className="pointer-events-auto rounded-xl border border-(--rc-waiting)/45 bg-card/95 p-2.5 text-xs backdrop-blur-sm">
            <div className="mb-1.5 flex items-center gap-1.5 font-medium text-(--rc-waiting) tabular-nums">
              <AlertCircleIcon className="size-3.5" />
              待我处理（{waitingTasks.length}）
            </div>
            <div className="flex flex-wrap gap-1.5">
              {waitingTasks.map((t) => (
                <button
                  key={t.id}
                  type="button"
                  onClick={() => focusTask(t.id)}
                  onDoubleClick={() => navigate(href.workflow(t.id))}
                  className="inline-flex max-w-52 items-center gap-1.5 rounded-lg border border-(--rc-waiting)/30 bg-(--rc-waiting)/8 px-2 py-1 text-left transition-colors hover:bg-(--rc-waiting)/15"
                >
                  <span className="truncate font-medium text-foreground">{t.title}</span>
                  <span className="shrink-0 text-[10px] text-(--rc-waiting)">{TASK_STATUS_LABEL[t.status]}</span>
                </button>
              ))}
            </div>
          </div>
        )}
      </div>
    </div>
  )
}

export function WorkflowOverviewCanvas({ tasks }: { tasks: WorkflowTaskSummary[] }) {
  if (tasks.length === 0) {
    return (
      <div className="flex h-full flex-col items-center justify-center gap-2 p-8 text-center">
        <LayersIcon className="size-8 text-muted-foreground/60" />
        <p className="text-sm font-medium">画布上还没有编排任务</p>
        <p className="text-xs text-muted-foreground">点击右上角「新建任务」启动产品经理，所有项目、任务和子代理都会实时呈现在这张无边画布上。</p>
      </div>
    )
  }
  return (
    <ReactFlowProvider>
      <OverviewCanvasInner tasks={tasks} />
    </ReactFlowProvider>
  )
}

// ============================================================================
// L3 任务级 DAG 依赖图画布（PM → Architect → 任意 N 特性 × M 单元 + 真实 dependsOn 边）
// ============================================================================

type DagRoleNodeData = {
  title: string
  subtitle: string
  agent: WorkflowTask['roleConfig']['pm']['agent']
  status: string
  active?: boolean
  onPick?: () => void
}

type DagUnitNodeData = {
  unit: WorkflowUnit
  devAgent: WorkflowTask['roleConfig']['developer']['agent']
  selected: boolean
  onPick: () => void
}

function DagRoleNode({ data }: NodeProps<Node<DagRoleNodeData>>) {
  return (
    <div
      onClick={data.onPick}
      className={cn(
        'w-56 cursor-pointer rounded-xl border bg-card px-3.5 py-2.5 text-card-foreground transition-colors hover:border-primary/60',
        data.active && 'border-primary',
      )}
    >
      <Handle type="target" position={Position.Left} className="!size-2 !border-none !bg-border" />
      <Handle type="source" position={Position.Right} className="!size-2 !border-none !bg-border" />
      <div className="flex items-center justify-between gap-2">
        <span className="text-xs font-semibold">{data.title}</span>
        <AgentBadge agent={data.agent} />
      </div>
      <div className="mt-1 truncate text-[11px] text-muted-foreground">{data.subtitle}</div>
      <div className="mt-1.5 text-[11px] font-medium text-foreground">{data.status}</div>
    </div>
  )
}

function DagUnitNode({ data }: NodeProps<Node<DagUnitNodeData>>) {
  const { unit, devAgent, selected, onPick } = data
  const blocked = isUnitBlocked(unit.status)
  const active = isUnitActive(unit.status)
  const lastRound = unit.rounds?.[unit.rounds.length - 1]
  const Icon = unit.status === 'done' ? CheckCircle2Icon : unit.activeActor === 'reviewer' ? ShieldCheckIcon : unit.activeActor === 'developer' ? WrenchIcon : BotIcon

  return (
    <div
      onClick={onPick}
      className={cn(
        'w-64 cursor-pointer rounded-xl border bg-card px-3 py-2.5 text-card-foreground transition-colors hover:border-primary/60',
        selected && 'border-primary ring-2 ring-primary/20',
        !selected && blocked && 'border-(--rc-waiting)/60 bg-(--rc-waiting)/[0.03]',
        !selected && unit.status === 'done' && 'border-(--rc-done)/35',
      )}
    >
      <Handle type="target" position={Position.Left} className="!size-2 !border-none !bg-border" />
      <Handle type="source" position={Position.Right} className="!size-2 !border-none !bg-border" />
      <div className="flex items-center justify-between gap-1.5">
        <span className="flex min-w-0 items-center gap-1.5 text-xs font-medium">
          <Icon className={cn('size-3.5 shrink-0', unit.status === 'done' ? 'text-(--rc-done)' : active ? 'text-(--rc-running)' : blocked ? 'text-(--rc-waiting)' : 'text-muted-foreground')} />
          <span className="font-mono text-muted-foreground">{unit.id}</span>
          <span className="truncate">{unit.title}</span>
        </span>
      </div>
      <div className="mt-1.5 flex items-center justify-between gap-2 text-[11px] text-muted-foreground tabular-nums">
        <div className="flex items-center gap-1.5">
          <AgentBadge agent={devAgent} />
          <span>{UNIT_STATUS_LABEL[unit.status] ?? unit.status}</span>
        </div>
        <span>
          {unit.attempt > 1 ? `A${unit.attempt}·` : ''}
          {unit.currentRound > 0 ? `R${unit.currentRound}` : '待命'}
        </span>
      </div>
      {lastRound?.reviews && lastRound.reviews.length > 0 && (
        <div className="mt-2 flex flex-wrap gap-1">
          {lastRound.reviews.map((rv) => (
            <span
              key={rv.slotId}
              className={cn(
                'rounded-full px-1.5 py-0.5 text-[10px] font-medium',
                rv.status === 'done' && rv.verdict === 'approve'
                  ? 'bg-(--rc-done)/12 text-(--rc-done)'
                  : rv.status === 'error'
                    ? 'bg-(--rc-error)/12 text-(--rc-error)'
                    : 'bg-muted text-muted-foreground',
              )}
            >
              {rv.slotName}
            </span>
          ))}
        </div>
      )}
    </div>
  )
}

const dagNodeTypes = {
  role: DagRoleNode,
  unit: DagUnitNode,
}

export function WorkflowTaskDAGCanvas({
  task,
  selectedChannel,
  onSelectChannel,
}: {
  task: WorkflowTask
  selectedChannel: string
  onSelectChannel: (ch: string) => void
}) {
  const { nodes, edges } = useMemo(() => {
    const outNodes: Node[] = []
    const outEdges: Edge[] = []

    // PM & Architect 左侧主干
    outNodes.push({
      id: 'pm',
      type: 'role',
      position: { x: 30, y: 140 },
      data: {
        title: '产品经理（PM）',
        subtitle: task.roleConfig.pm.model || '默认模型',
        agent: task.roleConfig.pm.agent,
        status: task.pmStep === 'done' ? '需求已确认' : '沟通确认中',
        active: selectedChannel === 'pm',
        onPick: () => onSelectChannel('pm'),
      } satisfies DagRoleNodeData,
    })

    const archStepLabel = ARCH_STEPS.find((s) => s.key === task.architectStep)?.label ?? (task.architectStep === 'done' ? '终验完成' : '待启动')
    outNodes.push({
      id: 'architect',
      type: 'role',
      position: { x: 300, y: 140 },
      data: {
        title: '架构师（Architect）',
        subtitle: task.roleConfig.architect.model || '默认模型',
        agent: task.roleConfig.architect.agent,
        status: archStepLabel,
        active: selectedChannel === 'architect',
        onPick: () => onSelectChannel('architect'),
      } satisfies DagRoleNodeData,
    })
    outEdges.push({
      id: 'e:pm->arch',
      source: 'pm',
      target: 'architect',
      style: { stroke: 'var(--border)', strokeWidth: 1.5 },
    })

    // 按拓扑层级计算每个单元的 X 列坐标（自动兼容任意深度依赖）
    const depth = new Map<string, number>()
    const unitMap = new Map(task.units.map((u) => [u.id, u]))
    const computeDepth = (id: string, seen = new Set<string>()): number => {
      if (depth.has(id)) return depth.get(id)!
      if (seen.has(id)) return 0
      seen.add(id)
      const u = unitMap.get(id)
      if (!u || !u.dependsOn?.length) {
        depth.set(id, 0)
        return 0
      }
      const d = 1 + Math.max(...u.dependsOn.map((dep) => computeDepth(dep, seen)))
      depth.set(id, d)
      return d
    }
    for (const u of task.units) computeDepth(u.id)

    const colBuckets = new Map<number, WorkflowUnit[]>()
    for (const u of task.units) {
      const col = depth.get(u.id) ?? 0
      const arr = colBuckets.get(col) ?? []
      arr.push(u)
      colBuckets.set(col, arr)
    }

    let maxCol = 0
    for (const [col, units] of colBuckets.entries()) {
      maxCol = Math.max(maxCol, col)
      units.forEach((u, idx) => {
        const devAgent = u.devOverride?.agent ?? task.roleConfig.developer.agent
        outNodes.push({
          id: `u:${u.id}`,
          type: 'unit',
          position: { x: 590 + col * 310, y: 40 + idx * 136 },
          data: {
            unit: u,
            devAgent,
            selected: selectedChannel === u.id,
            onPick: () => onSelectChannel(u.id),
          } satisfies DagUnitNodeData,
        })
        if (!u.dependsOn?.length) {
          outEdges.push({
            id: `e:arch->${u.id}`,
            source: 'architect',
            target: `u:${u.id}`,
            animated: isUnitActive(u.status),
            style: { stroke: 'var(--border)', strokeWidth: 1.5 },
          })
        } else {
          for (const dep of u.dependsOn) {
            outEdges.push({
              id: `e:${dep}->${u.id}`,
              source: `u:${dep}`,
              target: `u:${u.id}`,
              animated: isUnitActive(u.status),
              style: { stroke: 'var(--primary)', strokeWidth: 1.5 },
            })
          }
        }
      })
    }

    // 集成分支终验节点
    if (task.units.length > 0) {
      const mergeX = 590 + (maxCol + 1) * 310
      outNodes.push({
        id: 'integration',
        type: 'role',
        position: { x: mergeX, y: 140 },
        data: {
          title: '集成测试与主线合入',
          subtitle: task.integrationBranch || task.baseBranch,
          agent: task.roleConfig.architect.agent,
          status: task.status === 'completed' ? '已合入主线' : task.status === 'awaiting_merge' ? '待确认合入' : '等待单元收敛',
          active: false,
          onPick: () => onSelectChannel('architect'),
        } satisfies DagRoleNodeData,
      })
      const hasDependent = new Set<string>()
      for (const u of task.units) {
        for (const dep of u.dependsOn ?? []) hasDependent.add(dep)
      }
      for (const u of task.units) {
        if (!hasDependent.has(u.id)) {
          outEdges.push({
            id: `e:${u.id}->integration`,
            source: `u:${u.id}`,
            target: 'integration',
            style: { stroke: u.status === 'done' ? 'var(--rc-done)' : 'var(--border)', strokeWidth: 1.5 },
          })
        }
      }
    }

    return { nodes: outNodes, edges: outEdges }
  }, [task, selectedChannel, onSelectChannel])

  return (
    <div className="relative h-full w-full">
      <ReactFlowProvider>
        <ReactFlow
          nodes={nodes}
          edges={edges}
          nodeTypes={dagNodeTypes}
          fitView
          minZoom={0.3}
          maxZoom={1.5}
          proOptions={{ hideAttribution: true }}
          className="bg-background"
        >
          <Background variant={BackgroundVariant.Dots} gap={20} size={1.2} color="var(--border)" />
          <Controls className="!rounded-xl !border !border-border !bg-card !shadow-none" />
        </ReactFlow>
      </ReactFlowProvider>
      <div className="pointer-events-none absolute right-3 bottom-3 z-10">
        <Button variant="outline" size="xs" className="pointer-events-auto bg-card/90" onClick={() => onSelectChannel('pm')}>
          <GitBranchIcon className="size-3" />
          {task.integrationBranch || task.baseBranch}
        </Button>
      </div>
    </div>
  )
}
