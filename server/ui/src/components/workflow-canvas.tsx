import { createContext, memo, useCallback, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties } from 'react'
import {
  Controls,
  Handle,
  MiniMap,
  Position,
  ReactFlow,
  ReactFlowProvider,
  useReactFlow,
  useReactFlowStoreApi,
  useUpdateNodeInternals,
  type Edge,
  type FitViewOptions,
  type Node,
  type NodeProps,
  type OnNodesChange,
  type Transform,
  type XYPosition,
} from '@xyflow/react'
import '@xyflow/react/dist/style.css'
import {
  AlertCircleIcon,
  ArrowUpRightIcon,
  BotIcon,
  CheckCircle2Icon,
  CompassIcon,
  FolderGit2Icon,
  GitBranchIcon,
  LayersIcon,
  PlayCircleIcon,
  RotateCcwIcon,
  ShieldCheckIcon,
  WrenchIcon,
} from 'lucide-react'
import { AgentBadge } from '@/components/agent-badge'
import { Button } from '@/components/ui/button'
import { useData } from '@/hooks/use-data'
import { readLocal, writeLocal } from '@/lib/cache'
import {
  DAG_STEP_LAYOUT_CONFIG,
  OVERVIEW_STEP_LAYOUT_CONFIG,
  computeAdaptiveGrid,
  computeGridTileDots,
  computeOverviewCanonicalLayout,
  computeUnitStepLayout,
  groupOverviewTasksByProject,
  initialZoomTier,
  nextZoomTier,
  pickOverviewProject,
  reconcileEdges,
  reconcileNodes,
  type CanvasSize,
  type NodeSpec,
  type ZoomTier,
} from '@/lib/canvas-layout'
import { hostKey } from '@/lib/host'
import { href, navigate } from '@/lib/route'
import { cn } from '@/lib/utils'
import {
  ARCH_STEPS,
  taskStatusLabel,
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
// 共享基础设施：开源无边画布实践（tldraw / ComfyUI / Figma / xyflow v13）
//   1. Canvas 2D 多级自适应点阵层：直接订阅 viewportStore（0 React 重渲染），
//      与 .react-flow__viewport 同帧同步、每个圆点独立 beginPath/fill，
//      彻底消除 SVG <Background> 重排闪烁与多 arc 共路径引发的三角形伪影。
//   2. 增量节点/边对账：通过 changes.applyTo + reconcileNodes 保留既有节点的
//      measured 与引用稳定性，避免每帧 visibility: hidden 闪烁与连线重绘。
//   3. 按步骤分组布局：第三级代理不再单列堆叠，而是按 dependsOn 拓扑波次划分为
//      步骤 1..K 横向展开，静息态只展示干净的主干流向，悬停任意代理实时透出精确上下游。
// ============================================================================

const BASE_GRID_GAP = 20
const GRID_TILE_PX = 128
const GRID_DOT_RADIUS_CSS = 1.0
const PAN_ON_DRAG_BUTTONS: number[] = [0, 1]
const PRO_OPTIONS = { hideAttribution: true } as const
const OVERVIEW_FIT_VIEW_OPTIONS: FitViewOptions = { padding: 0.18, maxZoom: 0.92 }
const DAG_FIT_VIEW_OPTIONS: FitViewOptions = { padding: 0.16, maxZoom: 1.0 }

const EDGE_STYLE_BORDER: CSSProperties = { stroke: 'var(--border)', strokeWidth: 1.5 }
const EDGE_STYLE_RUNNING: CSSProperties = { stroke: 'var(--rc-running)', strokeWidth: 1.75 }
const EDGE_STYLE_WAITING: CSSProperties = { stroke: 'var(--rc-waiting)', strokeWidth: 1.75 }
const EDGE_STYLE_DONE: CSSProperties = { stroke: 'var(--rc-done)', strokeWidth: 1.5 }
const EDGE_STYLE_SKIP: CSSProperties = {
  stroke: 'var(--border)',
  strokeWidth: 1.25,
  strokeDasharray: '4 4',
  opacity: 0.48,
}
const EDGE_STYLE_DIM: CSSProperties = { stroke: 'var(--border)', strokeWidth: 1.25, opacity: 0.14 }
const EDGE_STYLE_FOCUS_UP: CSSProperties = { stroke: 'var(--rc-waiting)', strokeWidth: 2 }
const EDGE_STYLE_FOCUS_DOWN: CSSProperties = { stroke: 'var(--primary)', strokeWidth: 2 }

const SIZE_PROJECT: CanvasSize = { width: 288, height: 96 }
const SIZE_TASK: CanvasSize = { width: 320, height: 126 }
const SIZE_UNIT: CanvasSize = {
  width: OVERVIEW_STEP_LAYOUT_CONFIG.cardWidth,
  height: OVERVIEW_STEP_LAYOUT_CONFIG.cardHeight,
}
const SIZE_DAG_ROLE: CanvasSize = { width: 224, height: 86 }
const SIZE_DAG_UNIT: CanvasSize = {
  width: DAG_STEP_LAYOUT_CONFIG.cardWidth,
  height: DAG_STEP_LAYOUT_CONFIG.cardHeight,
}

type TierControlMode = 'auto' | ZoomTier

const TIER_CONTROLS: readonly { mode: TierControlMode; label: string; title: string }[] = [
  { mode: 'auto', label: '自动', title: '随画布缩放自动切换远/中/近景' },
  { mode: 'far', label: '远景', title: '锁定项目总览层级' },
  { mode: 'mid', label: '中景', title: '锁定项目与任务层级' },
  { mode: 'near', label: '展开步骤', title: '锁定并展开全部步骤与代理，支持自由缩放到任意比例查看全局' },
]

const CanvasDotGrid = memo(function CanvasDotGrid({ gap = BASE_GRID_GAP }: { gap?: number }) {
  const { viewportStore } = useReactFlowStoreApi()
  const canvasRef = useRef<HTMLCanvasElement>(null)

  useEffect(() => {
    const canvas = canvasRef.current
    if (!canvas) return
    const ctx = canvas.getContext('2d')
    if (!ctx) return

    const tile = document.createElement('canvas')
    tile.width = GRID_TILE_PX
    tile.height = GRID_TILE_PX
    const tileCtx = tile.getContext('2d')
    if (!tileCtx) return

    let pattern: CanvasPattern | null = null
    let tileKey = ''
    let dotColor = ''
    let dpr = Math.max(1, window.devicePixelRatio || 1)
    let pixelW = 0
    let pixelH = 0
    let lastTx = Number.NaN
    let lastTy = Number.NaN
    let lastZoom = Number.NaN
    const matrix = typeof DOMMatrix !== 'undefined' ? new DOMMatrix() : null

    const resolveDotColor = () => {
      dotColor = getComputedStyle(canvas).color || 'rgba(128, 128, 128, 0.2)'
    }

    const rebuildTile = (color: string, minorAlpha: number, tileScreenSize: number) => {
      tileCtx.clearRect(0, 0, GRID_TILE_PX, GRID_TILE_PX)
      tileCtx.fillStyle = color

      // 每个圆点必须单独 beginPath/fill，避免多 arc 共享路径被自动连线填出三角形
      const dots = computeGridTileDots(GRID_TILE_PX, GRID_DOT_RADIUS_CSS, tileScreenSize, minorAlpha)
      for (const dot of dots) {
        tileCtx.globalAlpha = dot.alpha
        tileCtx.beginPath()
        tileCtx.arc(dot.cx, dot.cy, dot.r, 0, Math.PI * 2)
        tileCtx.fill()
      }
      tileCtx.globalAlpha = 1

      pattern = ctx.createPattern(tile, 'repeat')
    }

    const draw = (transform: Transform, force = false) => {
      if (pixelW <= 0 || pixelH <= 0) return
      const [tx, ty, zoom] = transform
      if (!force && tx === lastTx && ty === lastTy && zoom === lastZoom) return
      lastTx = tx
      lastTy = ty
      lastZoom = zoom

      const grid = computeAdaptiveGrid(zoom, gap)
      const quantizedAlpha = Math.round(grid.minorAlpha * 100) / 100
      const quantizedSize = Math.round(grid.tileScreenSize * 10) / 10
      const nextKey = `${dotColor}|${grid.step}|${quantizedAlpha}|${quantizedSize}`

      if (nextKey !== tileKey || !pattern) {
        tileKey = nextKey
        rebuildTile(dotColor, quantizedAlpha, grid.tileScreenSize)
      }

      ctx.clearRect(0, 0, pixelW, pixelH)
      if (!pattern || !matrix || typeof pattern.setTransform !== 'function') return

      const M = grid.tileScreenSize * dpr
      const scale = M / GRID_TILE_PX
      const ox = (((tx * dpr - 0.25 * M) % M) + M) % M
      const oy = (((ty * dpr - 0.25 * M) % M) + M) % M

      matrix.a = scale
      matrix.b = 0
      matrix.c = 0
      matrix.d = scale
      matrix.e = ox
      matrix.f = oy
      pattern.setTransform(matrix)

      ctx.fillStyle = pattern
      ctx.fillRect(0, 0, pixelW, pixelH)
    }

    const syncSizeAndDraw = () => {
      const rect = canvas.getBoundingClientRect()
      dpr = Math.max(1, window.devicePixelRatio || 1)
      const nextW = Math.max(0, Math.round(rect.width * dpr))
      const nextH = Math.max(0, Math.round(rect.height * dpr))
      if (canvas.width !== nextW || canvas.height !== nextH) {
        canvas.width = nextW
        canvas.height = nextH
      }
      pixelW = nextW
      pixelH = nextH
      resolveDotColor()
      draw(viewportStore.getState().transform, true)
    }

    syncSizeAndDraw()

    const unsub = viewportStore.subscribe((state, prev) => {
      if (state.transform !== prev.transform) {
        draw(state.transform)
      }
    })

    const ro = typeof ResizeObserver !== 'undefined' ? new ResizeObserver(syncSizeAndDraw) : null
    ro?.observe(canvas)

    const mo =
      typeof MutationObserver !== 'undefined'
        ? new MutationObserver(() => {
            resolveDotColor()
            tileKey = ''
            draw(viewportStore.getState().transform, true)
          })
        : null
    mo?.observe(document.documentElement, { attributes: true, attributeFilter: ['class', 'style'] })

    window.addEventListener('resize', syncSizeAndDraw)

    return () => {
      unsub()
      ro?.disconnect()
      mo?.disconnect()
      window.removeEventListener('resize', syncSizeAndDraw)
    }
  }, [viewportStore, gap])

  return <canvas ref={canvasRef} aria-hidden className="react-flow__background rc-canvas-grid" />
})

/** 将平移态直接写入外层容器的 data-panning 属性（0 React 重渲染），平移期暂停卡片 hover 命中 */
function useCanvasPanAttribute(
  wrapperRef: React.RefObject<HTMLDivElement | null>,
  onPanStart?: () => void,
) {
  const { viewportStore } = useReactFlowStoreApi()
  const onPanStartRef = useRef(onPanStart)
  onPanStartRef.current = onPanStart

  useEffect(() => {
    const sync = (dragging: boolean) => {
      const el = wrapperRef.current
      if (!el) return
      if (dragging) {
        el.setAttribute('data-panning', '')
        onPanStartRef.current?.()
      } else {
        el.removeAttribute('data-panning')
      }
    }
    sync(viewportStore.getState().paneDragging)
    return viewportStore.subscribe((state, prev) => {
      if (state.paneDragging !== prev.paneDragging) {
        sync(state.paneDragging)
      }
    })
  }, [viewportStore, wrapperRef])
}

// ============================================================================
// 共享步骤列容器节点（步骤 1 → 步骤 K，用于总览无边画布与任务级 DAG 图）
// ============================================================================

type StepColumnNodeData = {
  stepIndex: number
  width: number
  height: number
  totalCount: number
  doneCount: number
  activeCount: number
  blockedCount: number
  showHandles: boolean
  hideRightHandle?: boolean
}

function isStepColumnDataEqual(a: StepColumnNodeData, b: StepColumnNodeData): boolean {
  return (
    a.stepIndex === b.stepIndex &&
    a.width === b.width &&
    a.height === b.height &&
    a.totalCount === b.totalCount &&
    a.doneCount === b.doneCount &&
    a.activeCount === b.activeCount &&
    a.blockedCount === b.blockedCount &&
    a.showHandles === b.showHandles &&
    Boolean(a.hideRightHandle) === Boolean(b.hideRightHandle)
  )
}

const STEP_HANDLE_STYLE: CSSProperties = { top: 22 }

const StepColumnNode = memo(function StepColumnNode({ id, data }: NodeProps<Node<StepColumnNodeData>>) {
  const { stepIndex, width, height, totalCount, doneCount, activeCount, blockedCount, showHandles, hideRightHandle } = data
  const updateNodeInternals = useUpdateNodeInternals()
  useEffect(() => {
    updateNodeInternals(id)
  }, [id, width, height, showHandles, updateNodeInternals])
  const allDone = totalCount > 0 && doneCount === totalCount
  const hasBlocked = blockedCount > 0
  const hasActive = activeCount > 0

  const statusText = allDone
    ? `${doneCount}/${totalCount} 已完成`
    : hasBlocked
      ? `${blockedCount} 受阻 · ${doneCount}/${totalCount}`
      : hasActive
        ? `${activeCount} 进行中 · ${doneCount}/${totalCount}`
        : doneCount > 0
          ? `${doneCount}/${totalCount} 代理`
          : `${totalCount} 代理`

  return (
    <div
      style={{ width, height }}
      className={cn(
        'relative rounded-2xl border transition-colors',
        hasBlocked
          ? 'border-(--rc-waiting)/45 bg-(--rc-waiting)/[0.045]'
          : hasActive
            ? 'border-(--rc-running)/40 bg-(--rc-running)/[0.035]'
            : allDone
              ? 'border-(--rc-done)/30 bg-(--rc-done)/[0.025]'
              : 'border-border/65 bg-muted/25',
      )}
    >
      {showHandles && (
        <>
          <Handle
            type="target"
            position={Position.Left}
            isConnectable={false}
            style={STEP_HANDLE_STYLE}
            className="!size-2 !border-none !bg-border"
          />
          <Handle
            type="source"
            position={Position.Right}
            isConnectable={false}
            style={STEP_HANDLE_STYLE}
            className={cn('!size-2 !border-none !bg-border', hideRightHandle && '!opacity-0')}
          />
        </>
      )}
      <div className="flex h-11 items-center justify-between gap-2 px-3.5">
        <div className="flex min-w-0 items-center gap-1.5">
          {allDone ? (
            <CheckCircle2Icon className="size-3.5 shrink-0 text-(--rc-done)" />
          ) : hasBlocked ? (
            <AlertCircleIcon className="size-3.5 shrink-0 text-(--rc-waiting)" />
          ) : hasActive ? (
            <span className="size-2 shrink-0 rounded-full bg-(--rc-running) animate-pulse" />
          ) : (
            <span className="size-2 shrink-0 rounded-full bg-muted-foreground/35" />
          )}
          <span className="text-xs font-semibold tracking-[-0.01em] text-foreground tabular-nums">
            步骤 {stepIndex + 1}
          </span>
        </div>
        <span
          className={cn(
            'shrink-0 text-[11px] font-medium tabular-nums',
            allDone
              ? 'text-(--rc-done)'
              : hasBlocked
                ? 'text-(--rc-waiting)'
                : hasActive
                  ? 'text-(--rc-running)'
                  : 'text-muted-foreground',
          )}
        >
          {statusText}
        </span>
      </div>
    </div>
  )
})

function summarizeStepStatus(units: readonly { status: string }[]) {
  let doneCount = 0
  let activeCount = 0
  let blockedCount = 0
  for (const u of units) {
    if (u.status === 'done') doneCount++
    else if (isUnitBlocked(u.status)) blockedCount++
    else if (isUnitActive(u.status)) activeCount++
  }
  return { totalCount: units.length, doneCount, activeCount, blockedCount }
}

function stepSpineEdgeStyle(
  prevStats: { totalCount: number; doneCount: number } | null,
  nextStats: { totalCount: number; doneCount: number; activeCount: number; blockedCount: number },
): { style: CSSProperties; animated: boolean } {
  if (nextStats.blockedCount > 0) return { style: EDGE_STYLE_WAITING, animated: false }
  if (nextStats.activeCount > 0) return { style: EDGE_STYLE_RUNNING, animated: true }
  const nextAllDone = nextStats.totalCount > 0 && nextStats.doneCount === nextStats.totalCount
  const prevAllDone = !prevStats || (prevStats.totalCount > 0 && prevStats.doneCount === prevStats.totalCount)
  if (prevAllDone && nextAllDone) return { style: EDGE_STYLE_DONE, animated: false }
  return { style: EDGE_STYLE_BORDER, animated: false }
}

// ============================================================================
// 悬停依赖透视上下文（0 节点重建开销，鼠标悬停任意代理立即高亮精确上下游）
// ============================================================================

type HoverRelation = 'none' | 'self' | 'upstream' | 'downstream' | 'dimmed'

type HoverContextValue = {
  hoveredKey: string | null
  hoveredTaskId: string | null
  upstream: ReadonlySet<string>
  downstream: ReadonlySet<string>
  setHoveredKey: (key: string | null) => void
}

const EMPTY_SET: ReadonlySet<string> = new Set()

const HoverHighlightContext = createContext<HoverContextValue>({
  hoveredKey: null,
  hoveredTaskId: null,
  upstream: EMPTY_SET,
  downstream: EMPTY_SET,
  setHoveredKey: () => {},
})

function resolveHoverRelation(
  ctx: HoverContextValue,
  key: string,
  taskId: string | null,
): HoverRelation {
  if (!ctx.hoveredKey) return 'none'
  if (taskId !== null && ctx.hoveredTaskId !== taskId) return 'none'
  if (ctx.hoveredKey === key) return 'self'
  if (ctx.upstream.has(key)) return 'upstream'
  if (ctx.downstream.has(key)) return 'downstream'
  return 'dimmed'
}

// ============================================================================
// L1 全局语义缩放无边画布（项目 → 任务 → 按步骤展开的第三级执行代理）
//   远景：项目容器汇总（任务数 / 活跃 / 待处理）
//   中景：展开项目下每个任务的阶段、当前步骤与进度
//   展开步骤（近景）：按 dependsOn 拓扑步骤横向分组展示代理，悬停透出精确依赖链
// ============================================================================

type ProjectNodeData = {
  project: string
  tasks: WorkflowTaskSummary[]
  tier: ZoomTier
}

type TaskNodeData = {
  task: WorkflowTaskSummary
  stepCount: number
  currentStep: number
}

type UnitOverviewNodeData = {
  taskId: string
  unit: WorkflowUnitDigest
}

function isProjectNodeDataEqual(a: ProjectNodeData, b: ProjectNodeData): boolean {
  if (a.project !== b.project || a.tier !== b.tier || a.tasks.length !== b.tasks.length) return false
  for (let i = 0; i < a.tasks.length; i++) {
    const ta = a.tasks[i]
    const tb = b.tasks[i]
    if (ta === tb) continue
    if (
      ta.id !== tb.id ||
      ta.title !== tb.title ||
      ta.status !== tb.status ||
      ta.waitingCount !== tb.waitingCount ||
      ta.activeUnits !== tb.activeUnits
    ) {
      return false
    }
  }
  return true
}

function isTaskNodeDataEqual(a: TaskNodeData, b: TaskNodeData): boolean {
  if (a.stepCount !== b.stepCount || a.currentStep !== b.currentStep) return false
  const ta = a.task
  const tb = b.task
  if (ta === tb) return true
  return (
    ta.id === tb.id &&
    ta.shortId === tb.shortId &&
    ta.title === tb.title &&
    ta.status === tb.status &&
    ta.baseBranch === tb.baseBranch &&
    ta.featureCount === tb.featureCount &&
    ta.totalUnits === tb.totalUnits &&
    ta.doneUnits === tb.doneUnits &&
    ta.waitingCount === tb.waitingCount &&
    ta.activeUnits === tb.activeUnits &&
    ta.activeChannel === tb.activeChannel &&
    ta.liveActivity === tb.liveActivity &&
    ta.activeToolCount === tb.activeToolCount
  )
}

function isUnitOverviewDataEqual(a: UnitOverviewNodeData, b: UnitOverviewNodeData): boolean {
  if (a.taskId !== b.taskId) return false
  const ua = a.unit
  const ub = b.unit
  if (ua === ub) return true
  if (
    ua.id !== ub.id ||
    ua.featureId !== ub.featureId ||
    ua.title !== ub.title ||
    ua.status !== ub.status ||
    ua.devAgent !== ub.devAgent ||
    ua.currentRound !== ub.currentRound ||
    ua.subagentCount !== ub.subagentCount ||
    ua.openP0 !== ub.openP0 ||
    ua.openP1 !== ub.openP1
  ) {
    return false
  }
  const da = ua.dependsOn ?? []
  const db = ub.dependsOn ?? []
  if (da.length !== db.length) return false
  for (let i = 0; i < da.length; i++) {
    if (da[i] !== db[i]) return false
  }
  return true
}

const ProjectGroupNode = memo(function ProjectGroupNode({ data }: NodeProps<Node<ProjectNodeData>>) {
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
      <Handle type="source" position={Position.Right} isConnectable={false} className="!size-2 !border-none !bg-border" />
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
              className="nodrag nopan max-w-full cursor-pointer truncate rounded-md bg-muted/70 px-2 py-0.5 text-[11px] text-foreground transition-colors hover:bg-muted"
            >
              {t.title}
            </button>
          ))}
        </div>
      )}
    </div>
  )
})

const TaskSummaryNode = memo(function TaskSummaryNode({ data }: NodeProps<Node<TaskNodeData>>) {
  const { task, stepCount, currentStep } = data
  const waiting = isTaskWaiting(task)
  const pct = taskStageProgress(task)
  const progressMeta =
    task.totalUnits > 0
      ? stepCount > 1
        ? `第 ${currentStep}/${stepCount} 步 · ${task.doneUnits}/${task.totalUnits} 代理`
        : `${task.featureCount} 特性 · ${task.doneUnits}/${task.totalUnits} 代理`
      : `分支 ${task.baseBranch}`

  return (
    <div
      onDoubleClick={() => navigate(href.workflow(task.id))}
      className={cn(
        'w-80 rounded-xl border bg-card px-4 py-3 text-card-foreground transition-colors hover:border-primary/50',
        waiting ? 'border-(--rc-waiting)/60 bg-(--rc-waiting)/[0.03]' : 'border-border',
      )}
    >
      <Handle type="target" position={Position.Left} isConnectable={false} className="!size-2 !border-none !bg-border" />
      <Handle type="source" position={Position.Right} isConnectable={false} className="!size-2 !border-none !bg-border" />
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="truncate text-sm font-medium">{task.title}</div>
          <div className="mt-0.5 flex items-center gap-1.5 text-[11px] text-muted-foreground">
            <span className="font-mono">{task.shortId}</span>
            <span>·</span>
            <span>{taskStatusLabel(task)}</span>
          </div>
        </div>
        <button
          type="button"
          onClick={() => navigate(href.workflow(task.id))}
          className="nodrag nopan shrink-0 cursor-pointer rounded-md border px-2 py-0.5 text-[11px] text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
        >
          进入
        </button>
      </div>
      <div className="mt-2.5 h-1.5 overflow-hidden rounded-full bg-muted">
        <div className="h-full rounded-full bg-primary transition-[width] duration-200" style={{ width: `${pct}%` }} />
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
        <span>{progressMeta}</span>
        {task.waitingCount > 0 && <span className="font-medium text-(--rc-waiting)">{task.waitingCount} 项待确认</span>}
      </div>
    </div>
  )
})

function compactDepsLabel(deps?: readonly string[]): string {
  if (!deps || deps.length === 0) return ''
  if (deps.length === 1) return `等 ${deps[0]}`
  if (deps.length === 2) return `等 ${deps[0]},${deps[1]}`
  return `等 ${deps.length} 项`
}

const UnitOverviewNode = memo(function UnitOverviewNode({ data }: NodeProps<Node<UnitOverviewNodeData>>) {
  const { taskId, unit } = data
  const hover = useContext(HoverHighlightContext)
  const unitKey = `${taskId}:${unit.id}`
  const relation = resolveHoverRelation(hover, unitKey, taskId)
  const blocked = isUnitBlocked(unit.status)
  const active = isUnitActive(unit.status)
  const steps = unitMicroSteps(unit.status)
  const hasBlockingIssues = unit.openP0 > 0 || unit.openP1 > 0
  const depHint = !hasBlockingIssues && unit.status === 'waiting_dependencies' ? compactDepsLabel(unit.dependsOn) : ''

  return (
    <div
      onClick={() => navigate(href.workflow(taskId, unit.id))}
      onMouseEnter={() => hover.setHoveredKey(unitKey)}
      onMouseLeave={() => hover.setHoveredKey(null)}
      title={`${unit.id} · ${unit.title}`}
      className={cn(
        'rc-unit-card w-64 cursor-pointer rounded-xl border bg-card px-3 py-2.5 text-card-foreground transition-[border-color,opacity,box-shadow,background-color] duration-150',
        relation === 'self' && 'border-primary ring-2 ring-primary/20',
        relation === 'upstream' && 'border-(--rc-waiting)/70 bg-(--rc-waiting)/[0.05] ring-1 ring-(--rc-waiting)/25',
        relation === 'downstream' && 'border-primary/70 bg-primary/[0.04] ring-1 ring-primary/20',
        relation === 'dimmed' && 'opacity-40',
        relation === 'none' && [
          'hover:border-primary/50',
          blocked && 'border-(--rc-waiting)/60 bg-(--rc-waiting)/[0.03]',
          active && !blocked && 'border-(--rc-running)/45',
          unit.status === 'done' && 'border-(--rc-done)/35',
        ],
      )}
    >
      <Handle type="target" position={Position.Left} isConnectable={false} className="!size-1.5 !border-none !bg-transparent" />
      <Handle type="source" position={Position.Right} isConnectable={false} className="!size-1.5 !border-none !bg-transparent" />
      <div className="flex items-center justify-between gap-1.5">
        <span className="truncate text-xs font-medium">
          <span className="mr-1 font-mono text-muted-foreground">{unit.id}</span>
          {unit.title}
        </span>
        <span
          className={cn(
            'shrink-0 rounded-full px-1.5 py-0.5 text-[10px] font-medium',
            relation === 'upstream'
              ? 'bg-(--rc-waiting)/15 text-(--rc-waiting)'
              : relation === 'downstream'
                ? 'bg-primary/12 text-primary'
                : unit.status === 'done'
                  ? 'bg-(--rc-done)/12 text-(--rc-done)'
                  : blocked
                    ? 'bg-(--rc-waiting)/15 text-(--rc-waiting)'
                    : active
                      ? 'bg-(--rc-running)/12 text-(--rc-running)'
                      : 'bg-muted text-muted-foreground',
          )}
        >
          {relation === 'upstream'
            ? '前置'
            : relation === 'downstream'
              ? '后续'
              : (UNIT_STATUS_LABEL[unit.status] ?? unit.status)}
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
        <div className="flex min-w-0 items-center gap-1.5 truncate">
          <AgentBadge agent={unit.devAgent} />
          {unit.featureId && <span className="font-mono text-[10px] opacity-75">{unit.featureId}</span>}
          {unit.currentRound > 0 && <span className="font-mono tabular-nums">R{unit.currentRound}</span>}
          {unit.subagentCount > 0 && <span className="tabular-nums">{unit.subagentCount} 子代理</span>}
        </div>
        {hasBlockingIssues ? (
          <span className="shrink-0 font-mono text-(--rc-error) tabular-nums">
            {unit.openP0}P0/{unit.openP1}P1
          </span>
        ) : depHint ? (
          <span className="shrink-0 font-mono text-[10px] text-muted-foreground/85 tabular-nums">{depHint}</span>
        ) : null}
      </div>
    </div>
  )
})

const overviewNodeTypes = {
  project: ProjectGroupNode,
  task: TaskSummaryNode,
  step: StepColumnNode,
  unit: UnitOverviewNode,
}

function buildOverviewGraphSpecs(tasks: WorkflowTaskSummary[], tier: ZoomTier) {
  const groups = groupOverviewTasksByProject(tasks)

  const canonical = computeOverviewCanonicalLayout(tasks)
  const nodeSpecs: NodeSpec<any>[] = []
  const edgeSpecs: Edge[] = []
  const activeStepNodeIds: string[] = []

  for (const { project, tasks: list } of groups) {
    const projId = `proj:${project}`
    nodeSpecs.push({
      id: projId,
      type: 'project',
      defaultPosition: canonical.projectPos.get(projId) ?? { x: 40, y: 40 },
      estimatedSize: SIZE_PROJECT,
      zIndex: 1,
      data: { project, tasks: list, tier } satisfies ProjectNodeData,
      isDataEqual: isProjectNodeDataEqual,
    })

    if (tier === 'far') continue

    for (const t of list) {
      const tId = `task:${t.id}`
      const steps = canonical.taskSteps.get(t.id) ?? []
      const unitById = new Map((t.units ?? []).map((u) => [u.id, u]))

      // 计算当前活跃步号（用于任务卡片上展示「第 X/Y 步」）
      let currentStep = steps.length > 0 ? 1 : 0
      const stepStatsList = steps.map((box) => {
        const boxUnits = box.unitIds.map((uid) => unitById.get(uid)).filter((u): u is WorkflowUnitDigest => Boolean(u))
        return { box, boxUnits, stats: summarizeStepStatus(boxUnits) }
      })
      if (stepStatsList.length > 0) {
        const activeOrBlocked = stepStatsList.find((s) => s.stats.activeCount > 0 || s.stats.blockedCount > 0)
        if (activeOrBlocked) {
          currentStep = activeOrBlocked.box.stepIndex + 1
        } else {
          const firstIncomplete = stepStatsList.find((s) => s.stats.doneCount < s.stats.totalCount)
          currentStep = firstIncomplete ? firstIncomplete.box.stepIndex + 1 : stepStatsList.length
        }
      }

      nodeSpecs.push({
        id: tId,
        type: 'task',
        defaultPosition: canonical.taskPos.get(tId) ?? { x: 400, y: 40 },
        estimatedSize: SIZE_TASK,
        zIndex: 1,
        data: { task: t, stepCount: steps.length, currentStep } satisfies TaskNodeData,
        isDataEqual: isTaskNodeDataEqual,
      })
      edgeSpecs.push({
        id: `e:${projId}->${tId}`,
        source: projId,
        target: tId,
        zIndex: 0,
        style: isTaskWaiting(t) ? EDGE_STYLE_WAITING : EDGE_STYLE_BORDER,
      })

      if (tier !== 'near' || stepStatsList.length === 0) continue

      let prevStepId = tId
      let prevStats: { totalCount: number; doneCount: number } | null = null

      for (let sIdx = 0; sIdx < stepStatsList.length; sIdx++) {
        const { box, boxUnits, stats } = stepStatsList[sIdx]
        if (stats.activeCount > 0 || stats.blockedCount > 0) {
          activeStepNodeIds.push(box.id)
        }

        nodeSpecs.push({
          id: box.id,
          type: 'step',
          defaultPosition: { x: box.x, y: box.y },
          estimatedSize: { width: box.width, height: box.height },
          draggable: false,
          selectable: false,
          focusable: false,
          zIndex: -1,
          className: 'rc-step-node',
          fixedMeasuredSize: true,
          data: {
            stepIndex: box.stepIndex,
            width: box.width,
            height: box.height,
            totalCount: stats.totalCount,
            doneCount: stats.doneCount,
            activeCount: stats.activeCount,
            blockedCount: stats.blockedCount,
            showHandles: true,
            hideRightHandle: sIdx === stepStatsList.length - 1,
          } satisfies StepColumnNodeData,
          isDataEqual: isStepColumnDataEqual,
        })

        const spine = stepSpineEdgeStyle(prevStats, stats)
        edgeSpecs.push({
          id: `e:${prevStepId}->${box.id}`,
          source: prevStepId,
          target: box.id,
          animated: spine.animated,
          zIndex: 0,
          style: spine.style,
        })

        prevStepId = box.id
        prevStats = stats

        for (const u of boxUnits) {
          const uId = `unit:${t.id}:${u.id}`
          nodeSpecs.push({
            id: uId,
            type: 'unit',
            defaultPosition: canonical.unitPos.get(uId) ?? { x: box.x + 14, y: box.y + 44 },
            estimatedSize: SIZE_UNIT,
            draggable: false,
            zIndex: 1,
            data: { taskId: t.id, unit: u } satisfies UnitOverviewNodeData,
            isDataEqual: isUnitOverviewDataEqual,
          })
        }
      }
    }
  }

  return { nodeSpecs, edgeSpecs, activeStepNodeIds }
}

function overviewMiniMapNodeColor(node: Node): string {
  if (node.type === 'step') return 'transparent'
  if (node.type === 'unit') {
    const unit = (node.data as UnitOverviewNodeData | undefined)?.unit
    if (unit) {
      if (unit.status === 'done') return 'var(--rc-done)'
      if (isUnitBlocked(unit.status)) return 'var(--rc-waiting)'
      if (isUnitActive(unit.status)) return 'var(--rc-running)'
    }
  }
  if (node.type === 'task') {
    const task = (node.data as TaskNodeData | undefined)?.task
    if (task && isTaskWaiting(task)) return 'var(--rc-waiting)'
  }
  return 'var(--xy-minimap-node-background-color)'
}

function overviewMiniMapNodeStroke(node: Node): string {
  if (node.type === 'step') return 'var(--border)'
  return 'transparent'
}

function OverviewCanvasInner({ project, tasks }: { project: string; tasks: WorkflowTaskSummary[] }) {
  const rf = useReactFlow()
  const { viewportStore } = useReactFlowStoreApi()
  const wrapperRef = useRef<HTMLDivElement>(null)
  const focusTimerRef = useRef<number | undefined>(undefined)

  // 按项目隔离持久化坐标键：每个项目拥有完全独立的画布布局与拖拽位置
  const posKey = hostKey(`rcweb.wf.canvas.pos.v2.${project}`)
  const savedPosRef = useRef<Record<string, XYPosition>>(readLocal<Record<string, XYPosition>>(posKey) ?? {})
  const measuredCacheRef = useRef<Map<string, CanvasSize>>(new Map())

  const [tierMode, setTierMode] = useState<TierControlMode>('auto')
  const tierModeRef = useRef<TierControlMode>(tierMode)
  tierModeRef.current = tierMode

  const [tier, setTier] = useState<ZoomTier>('mid')
  const tierRef = useRef<ZoomTier>(tier)
  tierRef.current = tier
  const pendingZoomTargetRef = useRef<ZoomTier | null>(null)
  const zoomOpIdRef = useRef(0)
  const [hasCustomPos, setHasCustomPos] = useState(() => Object.keys(savedPosRef.current).length > 0)
  const [hoveredUnitKey, setHoveredUnitKey] = useState<string | null>(null)

  const graphSpecs = useMemo(() => buildOverviewGraphSpecs(tasks, tier), [tasks, tier])

  // 预计算每个代理的精确上下游索引（去重），悬停任意代理时 0 遍历计算依赖边
  const depGraph = useMemo(() => {
    const allKeys = new Set<string>()
    const upstreamByKey = new Map<string, string[]>()
    const downstreamByKey = new Map<string, string[]>()
    for (const t of tasks) {
      const units = t.units ?? []
      const validIds = new Set(units.map((u) => u.id))
      for (const u of units) {
        const key = `${t.id}:${u.id}`
        allKeys.add(key)
        const deps: string[] = []
        const seenDep = new Set<string>()
        for (const dep of u.dependsOn ?? []) {
          if (dep !== u.id && validIds.has(dep) && !seenDep.has(dep)) {
            seenDep.add(dep)
            const depKey = `${t.id}:${dep}`
            deps.push(depKey)
            const arr = downstreamByKey.get(depKey)
            if (arr) arr.push(key)
            else downstreamByKey.set(depKey, [key])
          }
        }
        if (deps.length > 0) upstreamByKey.set(key, deps)
      }
    }
    return { allKeys, upstreamByKey, downstreamByKey }
  }, [tasks])

  // 离开近景或悬停目标因实时重规划/删除消失时，自动清空残留高亮
  useEffect(() => {
    if (hoveredUnitKey && (tier !== 'near' || !depGraph.allKeys.has(hoveredUnitKey))) {
      setHoveredUnitKey(null)
    }
  }, [tier, hoveredUnitKey, depGraph.allKeys])

  const activeHoveredKey =
    hoveredUnitKey && tier === 'near' && depGraph.allKeys.has(hoveredUnitKey) ? hoveredUnitKey : null

  const hoverContextValue = useMemo<HoverContextValue>(() => {
    if (!activeHoveredKey) {
      return {
        hoveredKey: null,
        hoveredTaskId: null,
        upstream: EMPTY_SET,
        downstream: EMPTY_SET,
        setHoveredKey: setHoveredUnitKey,
      }
    }
    const sep = activeHoveredKey.indexOf(':')
    const hoveredTaskId = sep > 0 ? activeHoveredKey.slice(0, sep) : null
    return {
      hoveredKey: activeHoveredKey,
      hoveredTaskId,
      upstream: new Set(depGraph.upstreamByKey.get(activeHoveredKey) ?? []),
      downstream: new Set(depGraph.downstreamByKey.get(activeHoveredKey) ?? []),
      setHoveredKey: setHoveredUnitKey,
    }
  }, [activeHoveredKey, depGraph])

  const composedEdges = useMemo(() => {
    if (!activeHoveredKey) return graphSpecs.edgeSpecs
    const sep = activeHoveredKey.indexOf(':')
    if (sep <= 0) return graphSpecs.edgeSpecs
    const taskId = activeHoveredKey.slice(0, sep)
    const unitId = activeHoveredKey.slice(sep + 1)
    const selfNodeId = `unit:${taskId}:${unitId}`
    const ups = depGraph.upstreamByKey.get(activeHoveredKey) ?? []
    const downs = depGraph.downstreamByKey.get(activeHoveredKey) ?? []
    if (ups.length === 0 && downs.length === 0) return graphSpecs.edgeSpecs

    const hoverEdges: Edge[] = []
    for (const depKey of ups) {
      const depUid = depKey.slice(depKey.indexOf(':') + 1)
      hoverEdges.push({
        id: `hover:up:${depKey}->${activeHoveredKey}`,
        source: `unit:${taskId}:${depUid}`,
        target: selfNodeId,
        animated: true,
        zIndex: 10,
        style: EDGE_STYLE_FOCUS_UP,
      })
    }
    for (const nextKey of downs) {
      const nextUid = nextKey.slice(nextKey.indexOf(':') + 1)
      hoverEdges.push({
        id: `hover:down:${activeHoveredKey}->${nextKey}`,
        source: selfNodeId,
        target: `unit:${taskId}:${nextUid}`,
        animated: true,
        zIndex: 10,
        style: EDGE_STYLE_FOCUS_DOWN,
      })
    }
    return [...graphSpecs.edgeSpecs, ...hoverEdges]
  }, [graphSpecs.edgeSpecs, activeHoveredKey, depGraph])

  const [nodes, setNodes] = useState<Node[]>(() =>
    reconcileNodes([], graphSpecs.nodeSpecs, savedPosRef.current, measuredCacheRef.current),
  )
  const [edges, setEdges] = useState<Edge[]>(() => reconcileEdges([], composedEdges))

  useLayoutEffect(() => {
    setNodes((prev) => reconcileNodes(prev, graphSpecs.nodeSpecs, savedPosRef.current, measuredCacheRef.current))
  }, [graphSpecs.nodeSpecs])

  useLayoutEffect(() => {
    setEdges((prev) => reconcileEdges(prev, composedEdges))
  }, [composedEdges])

  const clearHover = useCallback(() => setHoveredUnitKey(null), [])
  useCanvasPanAttribute(wrapperRef, clearHover)

  // 直接订阅缩放变化：仅在「自动」模式且跨越滞回阈值时切换语义层级
  useEffect(() => {
    let initialized = false
    const [initX, initY, initZoom] = viewportStore.getState().transform
    let lastZoom = initZoom

    const syncZoom = (zoom: number) => {
      if (tierModeRef.current !== 'auto' || pendingZoomTargetRef.current !== null) return
      const next = initialized ? nextZoomTier(tierRef.current, zoom) : initialZoomTier(zoom)
      initialized = true
      if (next !== tierRef.current) {
        tierRef.current = next
        setTier(next)
      }
    }

    if (initX !== 0 || initY !== 0 || initZoom !== 1) {
      syncZoom(initZoom)
    }

    return viewportStore.subscribe((state) => {
      const zoom = state.transform[2]
      if (zoom === lastZoom) return
      lastZoom = zoom
      syncZoom(zoom)
    })
  }, [viewportStore])

  useEffect(() => {
    return () => {
      if (focusTimerRef.current !== undefined) window.clearTimeout(focusTimerRef.current)
    }
  }, [])

  const onNodesChange = useCallback<OnNodesChange<Node>>((changes) => {
    for (const ch of changes.getByType('dimensions')) {
      if (ch.dimensions && ch.dimensions.width > 0 && ch.dimensions.height > 0 && !ch.id.startsWith('step:')) {
        measuredCacheRef.current.set(ch.id, { width: ch.dimensions.width, height: ch.dimensions.height })
      }
    }
    for (const ch of changes.getByType('position')) {
      if (ch.position && !ch.id.startsWith('step:') && !ch.id.startsWith('unit:')) {
        savedPosRef.current[ch.id] = { x: ch.position.x, y: ch.position.y }
      }
    }
    setNodes((prev) => changes.applyTo(prev))
  }, [])

  const onNodeDragStop = useCallback(
    (_: unknown, node: Node) => {
      if (node.id.startsWith('step:') || node.id.startsWith('unit:')) return
      savedPosRef.current = { ...savedPosRef.current, [node.id]: { x: node.position.x, y: node.position.y } }
      writeLocal(posKey, savedPosRef.current)
      setHasCustomPos(true)
    },
    [posKey],
  )

  const resetLayout = useCallback(() => {
    savedPosRef.current = {}
    writeLocal(posKey, {})
    setHasCustomPos(false)
    setNodes((prev) => reconcileNodes(prev, graphSpecs.nodeSpecs, savedPosRef.current, measuredCacheRef.current))
    window.requestAnimationFrame(() => {
      void rf.fitView({ ...OVERVIEW_FIT_VIEW_OPTIONS, duration: 240 })
    })
  }, [posKey, graphSpecs.nodeSpecs, rf])

  const selectTierControl = useCallback(
    (mode: TierControlMode) => {
      setHoveredUnitKey(null)
      if (focusTimerRef.current !== undefined) {
        window.clearTimeout(focusTimerRef.current)
        focusTimerRef.current = undefined
      }
      const opId = ++zoomOpIdRef.current
      // 立即中断可能正在进行的 D3 视口过渡动画（如「定位进行中」的 260ms fitView），
      // 防止切回「自动」降层或切换层级后旧动画继续平移导致视口落到空白区
      const [initTx, initTy, initZoom] = viewportStore.getState().transform
      void rf.setViewport({ x: initTx, y: initTy, zoom: initZoom }, { duration: 0 })

      tierModeRef.current = mode
      setTierMode(mode)

      if (mode === 'auto') {
        pendingZoomTargetRef.current = null
        const [tx, ty, curZoom] = viewportStore.getState().transform
        const synced = initialZoomTier(curZoom)
        tierRef.current = synced
        setTier(synced)

        // 切回自动时（含中断在途回正/定位动画的同层级或降层场景），检查当前层级节点是否仍落在新视口内，否则自动 fitView 防空白
        if (wrapperRef.current) {
          const rect = wrapperRef.current.getBoundingClientRect()
          if (rect.width > 0 && rect.height > 0) {
            const safeZoom = Math.max(0.05, curZoom)
            const viewLeft = -tx / safeZoom
            const viewTop = -ty / safeZoom
            const viewRight = (rect.width - tx) / safeZoom
            const viewBottom = (rect.height - ty) / safeZoom
            const nextSpecs = buildOverviewGraphSpecs(tasks, synced).nodeSpecs
            const anyVisible = nextSpecs.some((spec) => {
              const pos = spec.draggable !== false ? (savedPosRef.current[spec.id] ?? spec.defaultPosition) : spec.defaultPosition
              const size = measuredCacheRef.current.get(spec.id) ?? spec.estimatedSize
              return pos.x < viewRight && pos.x + size.width > viewLeft && pos.y < viewBottom && pos.y + size.height > viewTop
            })
            if (!anyVisible && nextSpecs.length > 0) {
              pendingZoomTargetRef.current = synced
              const fitOpts: FitViewOptions =
                synced === 'far'
                  ? { padding: 0.24, maxZoom: 0.48, duration: 240 }
                  : synced === 'mid'
                    ? { padding: 0.2, maxZoom: 0.86, duration: 240 }
                    : { padding: 0.12, maxZoom: 0.96, duration: 240 }
              focusTimerRef.current = window.setTimeout(() => {
                focusTimerRef.current = undefined
                void rf.fitView(fitOpts).finally(() => {
                  if (zoomOpIdRef.current === opId) pendingZoomTargetRef.current = null
                })
              }, 45)
            }
          }
        }
        return
      }

      pendingZoomTargetRef.current = mode
      tierRef.current = mode
      setTier(mode)

      // 切换远景 / 中景 / 展开步骤后均按新层级剩余节点执行 fitView，防止之前聚焦右侧步骤时切回远/中景出现空白视口
      const fitOpts: FitViewOptions =
        mode === 'far'
          ? { padding: 0.24, maxZoom: 0.48, duration: 240 }
          : mode === 'mid'
            ? { padding: 0.2, maxZoom: 0.86, duration: 240 }
            : { padding: 0.12, maxZoom: 0.96, duration: 240 }

      focusTimerRef.current = window.setTimeout(() => {
        focusTimerRef.current = undefined
        void rf.fitView(fitOpts).finally(() => {
          if (zoomOpIdRef.current === opId) pendingZoomTargetRef.current = null
        })
      }, 45)
    },
    [rf, tasks, viewportStore],
  )

  const focusActiveSteps = useCallback(() => {
    setHoveredUnitKey(null)
    if (focusTimerRef.current !== undefined) {
      window.clearTimeout(focusTimerRef.current)
      focusTimerRef.current = undefined
    }
    const opId = ++zoomOpIdRef.current
    tierModeRef.current = 'near'
    setTierMode('near')
    tierRef.current = 'near'
    setTier('near')
    pendingZoomTargetRef.current = 'near'

    focusTimerRef.current = window.setTimeout(() => {
      focusTimerRef.current = undefined
      const currentActiveSteps = buildOverviewGraphSpecs(tasks, 'near').activeStepNodeIds
      const targets = currentActiveSteps.map((id) => ({ id }))
      const opts: FitViewOptions =
        targets.length > 0
          ? { nodes: targets, padding: 0.32, maxZoom: 1.05, duration: 260 }
          : { padding: 0.14, maxZoom: 0.96, duration: 260 }
      void rf.fitView(opts).finally(() => {
        if (zoomOpIdRef.current === opId) pendingZoomTargetRef.current = null
      })
    }, 55)
  }, [rf, tasks])

  const waitingTasks = useMemo(() => tasks.filter(isTaskWaiting), [tasks])
  const hasAnyActiveUnits = useMemo(() => tasks.some((t) => t.activeUnits > 0), [tasks])

  const focusTask = useCallback(
    (taskId: string) => {
      const targetId = `task:${taskId}`
      const opId = ++zoomOpIdRef.current
      const targetTier: ZoomTier = tierRef.current === 'far' ? 'mid' : tierRef.current
      pendingZoomTargetRef.current = targetTier
      if (tierRef.current === 'far') {
        tierRef.current = 'mid'
        setTier('mid')
        // 锁定在远景时同步更新层级锁定态，避免画布已展开中景而工具栏仍高亮远景
        if (tierModeRef.current === 'far') {
          tierModeRef.current = 'mid'
          setTierMode('mid')
        }
      }
      if (focusTimerRef.current !== undefined) window.clearTimeout(focusTimerRef.current)
      focusTimerRef.current = window.setTimeout(() => {
        focusTimerRef.current = undefined
        void rf
          .fitView({ nodes: [{ id: targetId }], padding: 0.6, maxZoom: 1.05, duration: 240 })
          .finally(() => {
            if (zoomOpIdRef.current === opId) {
              pendingZoomTargetRef.current = null
              if (tierModeRef.current === 'auto') {
                const finalZoom = viewportStore.getState().transform[2]
                const synced = nextZoomTier(tierRef.current, finalZoom)
                if (synced !== tierRef.current) {
                  tierRef.current = synced
                  setTier(synced)
                }
              }
            }
          })
      }, 50)
    },
    [rf, tasks, viewportStore],
  )

  return (
    <HoverHighlightContext.Provider value={hoverContextValue}>
      <div ref={wrapperRef} className="rc-flow relative h-full w-full">
        <ReactFlow
          nodes={nodes}
          edges={edges}
          nodeTypes={overviewNodeTypes}
          onNodesChange={onNodesChange}
          onNodeDragStop={onNodeDragStop}
          fitView
          fitViewOptions={OVERVIEW_FIT_VIEW_OPTIONS}
          minZoom={0.2}
          maxZoom={1.6}
          panOnDrag={PAN_ON_DRAG_BUTTONS}
          nodeDragThreshold={4}
          paneDragThreshold={2}
          elementsSelectable={false}
          nodesConnectable={false}
          connectOnClick={false}
          edgesFocusable={false}
          edgesReconnectable={false}
          selectionKeyCode={null}
          multiSelectionKeyCode={null}
          deleteKeyCode={null}
          proOptions={PRO_OPTIONS}
        >
          <CanvasDotGrid gap={BASE_GRID_GAP} />
          <Controls showInteractive={false} />
          <MiniMap pannable zoomable nodeColor={overviewMiniMapNodeColor} nodeStrokeColor={overviewMiniMapNodeStroke} />
        </ReactFlow>

        {/* 左上角反迷路悬浮条：语义层级切换 + 定位进行中步骤 + 整理布局 + 待我处理 */}
        <div className="pointer-events-none absolute top-3 left-3 z-10 flex max-w-lg flex-col gap-2 select-none">
          <div className="pointer-events-auto inline-flex w-fit flex-wrap items-center gap-1.5 rounded-xl border bg-card px-2.5 py-1.5 text-xs shadow-xs">
            <CompassIcon className="size-3.5 shrink-0 text-primary" />
            <div className="inline-flex items-center rounded-lg bg-muted/70 p-0.5">
              {TIER_CONTROLS.map((item) => {
                const active = tierMode === item.mode
                const autoHint = tierMode === 'auto' && item.mode === tier
                return (
                  <button
                    key={item.mode}
                    type="button"
                    title={item.title}
                    onClick={() => selectTierControl(item.mode)}
                    className={cn(
                      'rounded-md px-2 py-0.5 text-[11px] transition-colors',
                      active
                        ? 'bg-background font-medium text-foreground shadow-2xs'
                        : autoHint
                          ? 'text-foreground/85 hover:text-foreground'
                          : 'text-muted-foreground hover:text-foreground',
                    )}
                  >
                    {item.label}
                  </button>
                )
              })}
            </div>
            {hasAnyActiveUnits && (
              <button
                type="button"
                onClick={focusActiveSteps}
                title="展开并居中聚焦到当前正在执行的步骤"
                className="inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-[11px] font-medium text-(--rc-running) transition-colors hover:bg-(--rc-running)/10"
              >
                <PlayCircleIcon className="size-3" />
                定位进行中
              </button>
            )}
            {hasCustomPos && (
              <button
                type="button"
                onClick={resetLayout}
                title="重置拖拽位置到按步骤自动布局"
                className="inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 text-[11px] text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
              >
                <RotateCcwIcon className="size-3" />
                整理
              </button>
            )}
          </div>

          {waitingTasks.length > 0 && (
            <div className="pointer-events-auto rounded-xl border border-(--rc-waiting)/45 bg-card p-2.5 text-xs shadow-xs">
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
                    <span className="shrink-0 text-[10px] text-(--rc-waiting)">{taskStatusLabel(t)}</span>
                  </button>
                ))}
              </div>
            </div>
          )}
        </div>
      </div>
    </HoverHighlightContext.Provider>
  )
}

export function WorkflowOverviewCanvas({
  tasks,
  project,
}: {
  tasks: WorkflowTaskSummary[]
  /** 指定单个项目时直接渲染该项目专属画布；未指定时在顶部提供按项目切换的独立画布标签栏（每个项目独立画布，不混排） */
  project?: string
}) {
  const { projectName } = useData()
  const selectedKey = hostKey('rcweb.wf.canvas.project')
  const [selectedProject, setSelectedProject] = useState<string>(() => readLocal<string>(selectedKey) ?? '')

  const scopedTasks = useMemo(
    () => (project ? tasks.filter((t) => t.project === project) : tasks),
    [tasks, project],
  )
  const projectGroups = useMemo(() => groupOverviewTasksByProject(scopedTasks), [scopedTasks])

  const activeProject = useMemo(() => {
    if (project) return project
    return pickOverviewProject(projectGroups, selectedProject, isTaskWaiting)
  }, [project, projectGroups, selectedProject])

  const activeGroup = useMemo(
    () => (activeProject ? projectGroups.find((g) => g.project === activeProject) ?? null : null),
    [projectGroups, activeProject],
  )

  // 一旦自动回落选中某个项目，立即锁存到 selectedProject 与本地缓存，
  // 防止后续 WS 实时推送（例如当前项目活跃单元归零或另一项目进入待处理）意外切换并卸载当前画布
  useEffect(() => {
    if (project || !activeProject || activeProject === selectedProject) return
    setSelectedProject(activeProject)
    writeLocal(selectedKey, activeProject)
  }, [project, activeProject, selectedProject, selectedKey])

  const selectProject = useCallback(
    (proj: string) => {
      setSelectedProject(proj)
      writeLocal(selectedKey, proj)
    },
    [selectedKey],
  )

  if (scopedTasks.length === 0 || !activeProject || !activeGroup) {
    return (
      <div className="flex h-full flex-col items-center justify-center gap-2 p-8 text-center">
        <LayersIcon className="size-8 text-muted-foreground/60" />
        <p className="text-sm font-medium">
          {project ? `项目「${projectName(project)}」还没有活跃的编排任务` : '画布上还没有编排任务'}
        </p>
        <p className="text-xs text-muted-foreground">
          点击右上角「新建任务」启动产品经理，该项目的任务、步骤与执行代理会实时呈现在独立无边画布上。
        </p>
      </div>
    )
  }

  return (
    <div className="flex h-full min-h-0 flex-col overflow-hidden">
      {!project && (
        <div className="flex shrink-0 items-center justify-between gap-2 border-b bg-muted/20 px-3 py-1.5">
          <div className="flex min-w-0 items-center gap-1 overflow-x-auto [scrollbar-width:none]" role="tablist" aria-label="项目画布切换">
            {projectGroups.map((g) => {
              const isCurrent = g.project === activeProject
              const waiting = g.tasks.reduce((acc, t) => acc + (isTaskWaiting(t) ? 1 : 0), 0)
              const active = g.tasks.reduce((acc, t) => acc + t.activeUnits, 0)
              return (
                <button
                  key={g.project}
                  type="button"
                  role="tab"
                  aria-selected={isCurrent}
                  onClick={() => selectProject(g.project)}
                  className={cn(
                    'inline-flex shrink-0 items-center gap-1.5 rounded-lg px-2.5 py-1 text-xs transition-colors',
                    isCurrent
                      ? 'bg-background font-medium text-foreground shadow-2xs ring-1 ring-border'
                      : 'text-muted-foreground hover:bg-muted/60 hover:text-foreground',
                  )}
                >
                  <FolderGit2Icon className={cn('size-3.5 shrink-0', isCurrent ? 'text-primary' : 'opacity-70')} />
                  <span className="max-w-44 truncate">{projectName(g.project)}</span>
                  <span className="font-mono text-[10px] opacity-65 tabular-nums">{g.tasks.length}</span>
                  {waiting > 0 ? (
                    <span className="size-1.5 shrink-0 rounded-full bg-(--rc-waiting)" title={`${waiting} 个任务待处理`} />
                  ) : active > 0 ? (
                    <span className="size-1.5 shrink-0 rounded-full bg-(--rc-running) animate-pulse" title={`${active} 个活跃单元`} />
                  ) : null}
                </button>
              )
            })}
          </div>
          <a
            href={href.project(activeProject)}
            className="inline-flex shrink-0 items-center gap-1 rounded-md px-2 py-1 text-[11px] text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
            title={`进入项目「${projectName(activeProject)}」详情`}
          >
            <span className="hidden sm:inline">进入项目</span>
            <ArrowUpRightIcon className="size-3.5" />
          </a>
        </div>
      )}
      <div className="min-h-0 flex-1">
        <ReactFlowProvider key={activeProject}>
          <OverviewCanvasInner project={activeProject} tasks={activeGroup.tasks} />
        </ReactFlowProvider>
      </div>
    </div>
  )
}

// ============================================================================
// L3 任务级 DAG 依赖图画布（PM → Architect → 步骤 1..K 分层代理 + 依赖边透视 → 主线合入）
// ============================================================================

const DagChannelSelectContext = createContext<(ch: string) => void>(() => {})

type DagRoleNodeData = {
  channel: string
  title: string
  subtitle: string
  agent: WorkflowTask['roleConfig']['pm']['agent']
  status: string
  active: boolean
}

type DagUnitNodeData = {
  unit: WorkflowUnit
  devAgent: WorkflowTask['roleConfig']['developer']['agent']
  selected: boolean
}

function isDagRoleDataEqual(a: DagRoleNodeData, b: DagRoleNodeData): boolean {
  return (
    a.channel === b.channel &&
    a.title === b.title &&
    a.subtitle === b.subtitle &&
    a.agent === b.agent &&
    a.status === b.status &&
    a.active === b.active
  )
}

function isDagUnitDataEqual(a: DagUnitNodeData, b: DagUnitNodeData): boolean {
  if (a.selected !== b.selected || a.devAgent !== b.devAgent) return false
  const ua = a.unit
  const ub = b.unit
  if (ua === ub) return true
  if (
    ua.id !== ub.id ||
    ua.featureId !== ub.featureId ||
    ua.title !== ub.title ||
    ua.status !== ub.status ||
    ua.activeActor !== ub.activeActor ||
    ua.attempt !== ub.attempt ||
    ua.currentRound !== ub.currentRound ||
    ua.source !== ub.source ||
    ua.pmReviewRound !== ub.pmReviewRound
  ) {
    return false
  }
  const ra = ua.rounds?.[ua.rounds.length - 1]?.reviews
  const rb = ub.rounds?.[ub.rounds.length - 1]?.reviews
  if (ra === rb) return true
  if (!ra || !rb || ra.length !== rb.length) return false
  for (let i = 0; i < ra.length; i++) {
    if (
      ra[i].slotId !== rb[i].slotId ||
      ra[i].slotName !== rb[i].slotName ||
      ra[i].status !== rb[i].status ||
      ra[i].verdict !== rb[i].verdict
    ) {
      return false
    }
  }
  return true
}

const DagRoleNode = memo(function DagRoleNode({ data }: NodeProps<Node<DagRoleNodeData>>) {
  const selectChannel = useContext(DagChannelSelectContext)
  return (
    <div
      onClick={() => selectChannel(data.channel)}
      className={cn(
        'w-56 cursor-pointer rounded-xl border bg-card px-3.5 py-2.5 text-card-foreground transition-colors hover:border-primary/60',
        data.active && 'border-primary',
      )}
    >
      <Handle type="target" position={Position.Left} isConnectable={false} className="!size-2 !border-none !bg-border" />
      <Handle type="source" position={Position.Right} isConnectable={false} className="!size-2 !border-none !bg-border" />
      <div className="flex items-center justify-between gap-2">
        <span className="text-xs font-semibold">{data.title}</span>
        <AgentBadge agent={data.agent} />
      </div>
      <div className="mt-1 truncate text-[11px] text-muted-foreground">{data.subtitle}</div>
      <div className="mt-1.5 text-[11px] font-medium text-foreground">{data.status}</div>
    </div>
  )
})

const DagUnitNode = memo(function DagUnitNode({ data }: NodeProps<Node<DagUnitNodeData>>) {
  const selectChannel = useContext(DagChannelSelectContext)
  const hover = useContext(HoverHighlightContext)
  const { unit, devAgent, selected } = data
  const relation = resolveHoverRelation(hover, unit.id, null)
  const blocked = isUnitBlocked(unit.status)
  const active = isUnitActive(unit.status)
  const lastRound = unit.rounds?.[unit.rounds.length - 1]
  const Icon =
    unit.status === 'done'
      ? CheckCircle2Icon
      : unit.activeActor === 'reviewer'
        ? ShieldCheckIcon
        : unit.activeActor === 'developer'
          ? WrenchIcon
          : BotIcon

  return (
    <div
      onClick={() => selectChannel(unit.id)}
      onMouseEnter={() => hover.setHoveredKey(unit.id)}
      onMouseLeave={() => hover.setHoveredKey(null)}
      title={`${unit.id} · ${unit.title}`}
      className={cn(
        'rc-unit-card w-64 cursor-pointer rounded-xl border bg-card px-3 py-2.5 text-card-foreground transition-[border-color,opacity,box-shadow,background-color] duration-150',
        relation === 'self' && 'border-primary ring-2 ring-primary/20',
        relation === 'upstream' && 'border-(--rc-waiting)/70 bg-(--rc-waiting)/[0.05] ring-1 ring-(--rc-waiting)/25',
        relation === 'downstream' && 'border-primary/70 bg-primary/[0.04] ring-1 ring-primary/20',
        relation === 'dimmed' && 'opacity-35',
        relation === 'none' && [
          'hover:border-primary/60',
          selected && 'border-primary ring-2 ring-primary/20',
          !selected && blocked && 'border-(--rc-waiting)/60 bg-(--rc-waiting)/[0.03]',
          !selected && active && !blocked && 'border-(--rc-running)/45',
          !selected && unit.status === 'done' && 'border-(--rc-done)/35',
        ],
      )}
    >
      <Handle type="target" position={Position.Left} isConnectable={false} className="!size-2 !border-none !bg-border" />
      <Handle type="source" position={Position.Right} isConnectable={false} className="!size-2 !border-none !bg-border" />
      <div className="flex items-center justify-between gap-1.5">
        <span className="flex min-w-0 items-center gap-1.5 text-xs font-medium">
          <Icon
            className={cn(
              'size-3.5 shrink-0',
              unit.status === 'done'
                ? 'text-(--rc-done)'
                : active
                  ? 'text-(--rc-running)'
                  : blocked
                    ? 'text-(--rc-waiting)'
                    : 'text-muted-foreground',
            )}
          />
          <span className="font-mono text-muted-foreground">{unit.id}</span>
          <span className="truncate">{unit.title}</span>
        </span>
      </div>
      <div className="mt-1.5 flex items-center justify-between gap-2 text-[11px] text-muted-foreground tabular-nums">
        <div className="flex min-w-0 items-center gap-1.5 truncate">
          <AgentBadge agent={devAgent} />
          {unit.source === 'pm_minor_fix' && (
            <span className="shrink-0 rounded bg-(--rc-waiting)/15 px-1 py-0.2 text-[10px] font-medium text-(--rc-waiting)">
              快修 R{unit.pmReviewRound ?? 1}
            </span>
          )}
          {unit.source === 'pm_major_replan' && (
            <span className="shrink-0 rounded bg-primary/12 px-1 py-0.2 text-[10px] font-medium text-primary">
              增量 R{unit.pmReviewRound ?? 1}
            </span>
          )}
          {unit.source === 'arch_hold_replan' && (
            <span className="shrink-0 rounded bg-(--rc-waiting)/15 px-1 py-0.2 text-[10px] font-medium text-(--rc-waiting)">
              终验补差 R{unit.pmReviewRound ?? 1}
            </span>
          )}
          {unit.featureId && <span className="font-mono text-[10px] opacity-75">{unit.featureId}</span>}
          <span className="truncate">{UNIT_STATUS_LABEL[unit.status] ?? unit.status}</span>
        </div>
        <span className="shrink-0">
          {unit.attempt > 1 ? `A${unit.attempt}·` : ''}
          {unit.currentRound > 0 ? `R${unit.currentRound}` : '待命'}
        </span>
      </div>
      {lastRound?.reviews && lastRound.reviews.length > 0 && (
        <div
          className="mt-2 flex flex-nowrap items-center gap-1 overflow-hidden"
          title={lastRound.reviews.map((rv) => rv.slotName).join(' / ')}
        >
          {lastRound.reviews.slice(0, 2).map((rv) => (
            <span
              key={rv.slotId}
              className={cn(
                'max-w-24 truncate rounded-full px-1.5 py-0.5 text-[10px] font-medium',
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
          {lastRound.reviews.length > 2 && (
            <span className="shrink-0 rounded-full bg-muted px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground tabular-nums">
              +{lastRound.reviews.length - 2}
            </span>
          )}
        </div>
      )}
    </div>
  )
})

const dagNodeTypes = {
  role: DagRoleNode,
  step: StepColumnNode,
  unit: DagUnitNode,
}

type DagGraphInput = {
  status: WorkflowTask['status']
  tier: WorkflowTask['tier']
  pauseKind?: WorkflowTask['pauseKind']
  holdSource?: WorkflowTask['holdSource']
  pmStep: WorkflowTask['pmStep']
  pmReviewRound?: WorkflowTask['pmReviewRound']
  pmReviewVerdict?: WorkflowTask['pmReviewVerdict']
  architectStep: WorkflowTask['architectStep']
  integrationBranch: WorkflowTask['integrationBranch']
  baseBranch: WorkflowTask['baseBranch']
  roleConfig: WorkflowTask['roleConfig']
  features: WorkflowTask['features']
  units: WorkflowTask['units']
  selectedChannel: string
}

type DagBaseEdge = Edge & {
  _span?: number
  _depSource?: string
  _depTarget?: string
}

function buildDagGraphSpecs({
  status,
  tier,
  pauseKind,
  holdSource,
  pmStep,
  pmReviewRound,
  pmReviewVerdict,
  architectStep,
  integrationBranch,
  baseBranch,
  roleConfig,
  features,
  units,
  selectedChannel,
}: DagGraphInput) {
  const nodeSpecs: NodeSpec<any>[] = []
  const edgeSpecs: DagBaseEdge[] = []

  // PM & Architect 左侧主干，与步骤列时间轴基线齐平（y = 40）
  const pmNodeStatus =
    pmStep === 'review'
      ? `第 ${(pmReviewRound ?? 0) + 1} 轮需求复审中`
      : pmReviewVerdict === 'approve'
        ? `第 ${pmReviewRound ?? 1} 轮复审通过`
        : pmReviewVerdict === 'minor_fix'
          ? `R${pmReviewRound ?? 1} 派程序员快修`
          : pmReviewVerdict === 'major_replan'
            ? `R${pmReviewRound ?? 1} 交架构师补差`
            : pmReviewVerdict === 'waived'
              ? '复审已人工放行'
              : pmStep === 'done'
                ? '需求已确认'
                : '沟通确认中'
  nodeSpecs.push({
    id: 'pm',
    type: 'role',
    defaultPosition: { x: 30, y: 40 },
    estimatedSize: SIZE_DAG_ROLE,
    zIndex: 1,
    data: {
      channel: 'pm',
      title: '产品经理（PM）',
      subtitle: roleConfig.pm.model || '默认模型',
      agent: roleConfig.pm.agent,
      status: pmNodeStatus,
      active: selectedChannel === 'pm',
    } satisfies DagRoleNodeData,
    isDataEqual: isDagRoleDataEqual,
  })

  const archStepLabel = ARCH_STEPS.find((s) => s.key === architectStep)?.label ?? (architectStep === 'done' ? '终验完成' : '待启动')
  nodeSpecs.push({
    id: 'architect',
    type: 'role',
    defaultPosition: { x: 300, y: 40 },
    estimatedSize: SIZE_DAG_ROLE,
    zIndex: 1,
    data: {
      channel: 'architect',
      title: '架构师（Architect）',
      subtitle: roleConfig.architect.model || '默认模型',
      agent: roleConfig.architect.agent,
      status: archStepLabel,
      active: selectedChannel === 'architect',
    } satisfies DagRoleNodeData,
    isDataEqual: isDagRoleDataEqual,
  })
  edgeSpecs.push({
    id: 'e:pm->arch',
    source: 'pm',
    target: 'architect',
    zIndex: 0,
    style: EDGE_STYLE_BORDER,
  })

  const stepLayout = computeUnitStepLayout(units, features, {
    ...DAG_STEP_LAYOUT_CONFIG,
    startX: 590,
    startY: 40,
  })
  const unitMap = new Map(units.map((u) => [u.id, u]))

  for (const step of stepLayout.steps) {
    const stats = summarizeStepStatus(step.units)
    nodeSpecs.push({
      id: `step:${step.stepIndex}`,
      type: 'step',
      defaultPosition: { x: step.x, y: step.y },
      estimatedSize: { width: step.width, height: step.height },
      draggable: false,
      selectable: false,
      focusable: false,
      zIndex: -1,
      className: 'rc-step-node',
      fixedMeasuredSize: true,
      data: {
        stepIndex: step.stepIndex,
        width: step.width,
        height: step.height,
        totalCount: stats.totalCount,
        doneCount: stats.doneCount,
        activeCount: stats.activeCount,
        blockedCount: stats.blockedCount,
        showHandles: false,
      } satisfies StepColumnNodeData,
      isDataEqual: isStepColumnDataEqual,
    })

    for (const u of step.units) {
      const devAgent = u.devOverride?.agent ?? roleConfig.developer.agent
      nodeSpecs.push({
        id: `u:${u.id}`,
        type: 'unit',
        defaultPosition: stepLayout.unitPos.get(u.id) ?? { x: step.x + 14, y: step.y + 44 },
        estimatedSize: SIZE_DAG_UNIT,
        zIndex: 1,
        data: {
          unit: u,
          devAgent,
          selected: selectedChannel === u.id,
        } satisfies DagUnitNodeData,
        isDataEqual: isDagUnitDataEqual,
      })

      const validDeps = [...new Set((u.dependsOn ?? []).filter((dep) => dep !== u.id && unitMap.has(dep)))]
      if (validDeps.length === 0) {
        edgeSpecs.push({
          id: `e:arch->${u.id}`,
          source: 'architect',
          target: `u:${u.id}`,
          animated: isUnitActive(u.status),
          zIndex: 0,
          style: u.status === 'done' ? EDGE_STYLE_DONE : isUnitActive(u.status) ? EDGE_STYLE_RUNNING : EDGE_STYLE_BORDER,
          _depTarget: u.id,
        })
      } else {
        const targetDepth = stepLayout.depthById.get(u.id) ?? 0
        for (const dep of validDeps) {
          const depUnit = unitMap.get(dep)
          const span = Math.max(1, targetDepth - (stepLayout.depthById.get(dep) ?? 0))
          const active = isUnitActive(u.status)
          const blocked = isUnitBlocked(u.status)
          const done = u.status === 'done' && depUnit?.status === 'done'
          edgeSpecs.push({
            id: `e:${dep}->${u.id}`,
            source: `u:${dep}`,
            target: `u:${u.id}`,
            animated: active && span === 1,
            zIndex: 0,
            style:
              span >= 2
                ? EDGE_STYLE_SKIP
                : blocked
                  ? EDGE_STYLE_WAITING
                  : active
                    ? EDGE_STYLE_RUNNING
                    : done
                      ? EDGE_STYLE_DONE
                      : EDGE_STYLE_BORDER,
            _span: span,
            _depSource: dep,
            _depTarget: u.id,
          })
        }
      }
    }
  }

  // 集成分支终验与 PM 需求复审节点
  if (units.length > 0) {
    const mergeX = 590 + stepLayout.totalWidth + DAG_STEP_LAYOUT_CONFIG.stepGapX
    const pmReviewEnabled = tier !== 'fast' && (roleConfig.maxPmReviewRounds ?? 2) > 0
    const intStatus =
      status === 'completed'
        ? '已合入主线'
        : status === 'merging'
          ? '合入子代理处理中'
        : status === 'awaiting_merge'
          ? pmReviewVerdict === 'approve'
            ? `R${pmReviewRound ?? 1} 复审通过 · 待合入`
            : '待确认合入'
          : status === 'final_review'
            ? pmReviewEnabled
              ? `R${(pmReviewRound ?? 0) + 1} 架构 + PM 并行复审中`
              : '架构终验中'
            : status === 'delta_planning'
              ? (pmReviewRound ?? 0) > 0
                ? `R${pmReviewRound} 需求缺失 · 增量拆解中`
                : '架构增量补差拆解中'
              : status === 'paused' && pauseKind === 'hold'
                ? '复审/终验待人工裁决'
                : (pmReviewRound ?? 0) > 0
                  ? `R${pmReviewRound} 补差收敛中`
                  : '等待单元收敛'
    nodeSpecs.push({
      id: 'integration',
      type: 'role',
      defaultPosition: { x: mergeX, y: 40 },
      estimatedSize: SIZE_DAG_ROLE,
      zIndex: 1,
      data: {
        channel: status === 'merging' ? 'merger' : holdSource === 'pm_budget' || pmStep === 'review' ? 'pm' : 'architect',
        title: pmReviewEnabled ? '集成终验 · PM 需求复审' : '集成测试与主线合入',
        subtitle: integrationBranch || baseBranch,
        agent:
          status === 'merging'
            ? roleConfig.developer.agent
            : pmStep === 'review' || holdSource === 'pm_budget'
              ? roleConfig.pm.agent
              : roleConfig.architect.agent,
        status: intStatus,
        active: selectedChannel === 'merger',
      } satisfies DagRoleNodeData,
      isDataEqual: isDagRoleDataEqual,
    })
    const hasDependent = new Set<string>()
    for (const u of units) {
      for (const dep of u.dependsOn ?? []) {
        if (dep !== u.id && unitMap.has(dep)) hasDependent.add(dep)
      }
    }
    for (const u of units) {
      if (!hasDependent.has(u.id)) {
        edgeSpecs.push({
          id: `e:${u.id}->integration`,
          source: `u:${u.id}`,
          target: 'integration',
          zIndex: 0,
          style: u.status === 'done' ? EDGE_STYLE_DONE : EDGE_STYLE_BORDER,
          _depSource: u.id,
        })
      }
    }
  }

  return { nodeSpecs, edgeSpecs }
}

function TaskDAGCanvasInner({
  task,
  selectedChannel,
  onSelectChannel,
}: {
  task: WorkflowTask
  selectedChannel: string
  onSelectChannel: (ch: string) => void
}) {
  const rf = useReactFlow()
  const wrapperRef = useRef<HTMLDivElement>(null)
  const draggedPosRef = useRef<Record<string, XYPosition>>({})
  const measuredCacheRef = useRef<Map<string, CanvasSize>>(new Map())
  const prevTaskIdRef = useRef(task.id)
  const [hasCustomPos, setHasCustomPos] = useState(false)
  const [hoveredUnitId, setHoveredUnitId] = useState<string | null>(null)

  // 仅依赖结构字段，完全屏蔽 task.messages 每帧流式增量导致的 DAG 无谓重建与闪烁
  const graphSpecs = useMemo(
    () =>
      buildDagGraphSpecs({
        status: task.status,
        tier: task.tier,
        pauseKind: task.pauseKind,
        holdSource: task.holdSource,
        pmStep: task.pmStep,
        pmReviewRound: task.pmReviewRound,
        pmReviewVerdict: task.pmReviewVerdict,
        architectStep: task.architectStep,
        integrationBranch: task.integrationBranch,
        baseBranch: task.baseBranch,
        roleConfig: task.roleConfig,
        features: task.features,
        units: task.units,
        selectedChannel,
      }),
    [
      task.status,
      task.tier,
      task.pauseKind,
      task.holdSource,
      task.pmStep,
      task.pmReviewRound,
      task.pmReviewVerdict,
      task.architectStep,
      task.integrationBranch,
      task.baseBranch,
      task.roleConfig,
      task.features,
      task.units,
      selectedChannel,
    ],
  )

  const dagDepGraph = useMemo(() => {
    const validIds = new Set(task.units.map((u) => u.id))
    const upstreamById = new Map<string, string[]>()
    const downstreamById = new Map<string, string[]>()
    for (const u of task.units) {
      const ups: string[] = []
      const seenDep = new Set<string>()
      for (const dep of u.dependsOn ?? []) {
        if (dep !== u.id && validIds.has(dep) && !seenDep.has(dep)) {
          seenDep.add(dep)
          ups.push(dep)
          const arr = downstreamById.get(dep)
          if (arr) arr.push(u.id)
          else downstreamById.set(dep, [u.id])
        }
      }
      if (ups.length > 0) upstreamById.set(u.id, ups)
    }
    return { validIds, upstreamById, downstreamById }
  }, [task.units])

  useEffect(() => {
    if (hoveredUnitId && !dagDepGraph.validIds.has(hoveredUnitId)) {
      setHoveredUnitId(null)
    }
  }, [hoveredUnitId, dagDepGraph.validIds])

  const activeHoveredUnitId = hoveredUnitId && dagDepGraph.validIds.has(hoveredUnitId) ? hoveredUnitId : null

  const hoverContextValue = useMemo<HoverContextValue>(() => {
    if (!activeHoveredUnitId) {
      return {
        hoveredKey: null,
        hoveredTaskId: null,
        upstream: EMPTY_SET,
        downstream: EMPTY_SET,
        setHoveredKey: setHoveredUnitId,
      }
    }
    return {
      hoveredKey: activeHoveredUnitId,
      hoveredTaskId: null,
      upstream: new Set(dagDepGraph.upstreamById.get(activeHoveredUnitId) ?? []),
      downstream: new Set(dagDepGraph.downstreamById.get(activeHoveredUnitId) ?? []),
      setHoveredKey: setHoveredUnitId,
    }
  }, [activeHoveredUnitId, dagDepGraph])

  const styledEdges = useMemo<Edge[]>(() => {
    if (!activeHoveredUnitId) return graphSpecs.edgeSpecs
    return graphSpecs.edgeSpecs.map((e) => {
      if (e._depTarget === activeHoveredUnitId) {
        return { ...e, animated: true, zIndex: 10, style: EDGE_STYLE_FOCUS_UP }
      }
      if (e._depSource === activeHoveredUnitId) {
        return { ...e, animated: true, zIndex: 10, style: EDGE_STYLE_FOCUS_DOWN }
      }
      return { ...e, animated: false, zIndex: 0, style: EDGE_STYLE_DIM }
    })
  }, [graphSpecs.edgeSpecs, activeHoveredUnitId])

  const [nodes, setNodes] = useState<Node[]>(() =>
    reconcileNodes([], graphSpecs.nodeSpecs, draggedPosRef.current, measuredCacheRef.current),
  )
  const [edges, setEdges] = useState<Edge[]>(() => reconcileEdges([], styledEdges))

  useLayoutEffect(() => {
    const taskChanged = prevTaskIdRef.current !== task.id
    if (taskChanged) {
      prevTaskIdRef.current = task.id
      draggedPosRef.current = {}
      measuredCacheRef.current.clear()
      setHasCustomPos(false)
      setHoveredUnitId(null)
    }
    setNodes((prev) =>
      reconcileNodes(taskChanged ? [] : prev, graphSpecs.nodeSpecs, draggedPosRef.current, measuredCacheRef.current),
    )
    if (taskChanged) {
      window.requestAnimationFrame(() => {
        void rf.fitView({ ...DAG_FIT_VIEW_OPTIONS, duration: 200 })
      })
    }
  }, [task.id, graphSpecs.nodeSpecs, rf])

  useLayoutEffect(() => {
    setEdges((prev) => reconcileEdges(prev, styledEdges))
  }, [styledEdges])

  const clearHover = useCallback(() => setHoveredUnitId(null), [])
  useCanvasPanAttribute(wrapperRef, clearHover)

  const onNodesChange = useCallback<OnNodesChange<Node>>((changes) => {
    for (const ch of changes.getByType('dimensions')) {
      if (ch.dimensions && ch.dimensions.width > 0 && ch.dimensions.height > 0 && !ch.id.startsWith('step:')) {
        measuredCacheRef.current.set(ch.id, { width: ch.dimensions.width, height: ch.dimensions.height })
      }
    }
    for (const ch of changes.getByType('position')) {
      if (ch.position && !ch.id.startsWith('step:')) {
        draggedPosRef.current[ch.id] = { x: ch.position.x, y: ch.position.y }
      }
    }
    setNodes((prev) => changes.applyTo(prev))
  }, [])

  const onNodeDragStop = useCallback((_: unknown, node: Node) => {
    if (node.id.startsWith('step:')) return
    draggedPosRef.current = { ...draggedPosRef.current, [node.id]: { x: node.position.x, y: node.position.y } }
    setHasCustomPos(true)
  }, [])

  const resetLayout = useCallback(() => {
    draggedPosRef.current = {}
    setHasCustomPos(false)
    setNodes((prev) => reconcileNodes(prev, graphSpecs.nodeSpecs, draggedPosRef.current, measuredCacheRef.current))
    window.requestAnimationFrame(() => {
      void rf.fitView({ ...DAG_FIT_VIEW_OPTIONS, duration: 220 })
    })
  }, [graphSpecs.nodeSpecs, rf])

  return (
    <DagChannelSelectContext.Provider value={onSelectChannel}>
      <HoverHighlightContext.Provider value={hoverContextValue}>
        <div ref={wrapperRef} className="rc-flow relative h-full w-full">
          <ReactFlow
            nodes={nodes}
            edges={edges}
            nodeTypes={dagNodeTypes}
            onNodesChange={onNodesChange}
            onNodeDragStop={onNodeDragStop}
            fitView
            fitViewOptions={DAG_FIT_VIEW_OPTIONS}
            minZoom={0.2}
            maxZoom={1.5}
            panOnDrag={PAN_ON_DRAG_BUTTONS}
            nodeDragThreshold={4}
            paneDragThreshold={2}
            elementsSelectable={false}
            nodesConnectable={false}
            connectOnClick={false}
            edgesFocusable={false}
            edgesReconnectable={false}
            selectionKeyCode={null}
            multiSelectionKeyCode={null}
            deleteKeyCode={null}
            proOptions={PRO_OPTIONS}
          >
            <CanvasDotGrid gap={BASE_GRID_GAP} />
            <Controls showInteractive={false} />
          </ReactFlow>
          <div className="pointer-events-none absolute right-3 bottom-3 z-10 flex items-center gap-1.5 select-none">
            {hasCustomPos && (
              <Button variant="outline" size="xs" className="pointer-events-auto bg-card" onClick={resetLayout}>
                <RotateCcwIcon className="size-3" />
                整理布局
              </Button>
            )}
            <Button variant="outline" size="xs" className="pointer-events-auto bg-card" onClick={() => onSelectChannel('pm')}>
              <GitBranchIcon className="size-3" />
              {task.integrationBranch || task.baseBranch}
            </Button>
          </div>
        </div>
      </HoverHighlightContext.Provider>
    </DagChannelSelectContext.Provider>
  )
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
  return (
    <ReactFlowProvider>
      <TaskDAGCanvasInner task={task} selectedChannel={selectedChannel} onSelectChannel={onSelectChannel} />
    </ReactFlowProvider>
  )
}
