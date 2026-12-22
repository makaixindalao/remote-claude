import type { CSSProperties } from 'react'

export type ZoomTier = 'far' | 'mid' | 'near'

export type CanvasPoint = { x: number; y: number }
export type CanvasSize = { width: number; height: number }

export type ReconcilableNode<TData = Record<string, unknown>> = {
  id: string
  type?: string
  position: CanvasPoint
  data: TData
  measured?: { width?: number; height?: number }
  dragging?: boolean
  selected?: boolean
  draggable?: boolean
  selectable?: boolean
  focusable?: boolean
  zIndex?: number
  className?: string
  width?: number
  height?: number
}

export type NodeSpec<TData = Record<string, unknown>> = {
  id: string
  type: string
  defaultPosition: CanvasPoint
  estimatedSize: CanvasSize
  data: TData
  isDataEqual: (prev: TData, next: TData) => boolean
  draggable?: boolean
  selectable?: boolean
  focusable?: boolean
  zIndex?: number
  className?: string
  /** 为 true 时直接同步 measured 到 estimatedSize（用于尺寸由布局精确决定的步骤容器） */
  fixedMeasuredSize?: boolean
}

export type ReconcilableEdge = {
  id: string
  source: string
  target: string
  type?: string
  animated?: boolean
  zIndex?: number
  className?: string
  style?: CSSProperties
}

// 语义缩放滞回区间：进入与退出使用不同阈值，避免临界缩放抖动触发节点反复挂卸载
const TIER_ENTER_MID = 0.58
const TIER_EXIT_MID = 0.5
const TIER_ENTER_NEAR = 0.98
const TIER_EXIT_NEAR = 0.88

export function nextZoomTier(current: ZoomTier, zoom: number): ZoomTier {
  if (zoom < TIER_EXIT_MID) return 'far'
  if (zoom >= TIER_ENTER_NEAR) return 'near'
  if (current === 'far') return zoom >= TIER_ENTER_MID ? 'mid' : 'far'
  if (current === 'near') return zoom < TIER_EXIT_NEAR ? 'mid' : 'near'
  return 'mid'
}

export function initialZoomTier(zoom: number): ZoomTier {
  if (zoom < 0.54) return 'far'
  if (zoom >= 0.96) return 'near'
  return 'mid'
}

/**
 * 增量对账节点列表（对应 @xyflow/react v13 的 adoptUserNodes 契约）：
 * 1. 保留既有节点的 measured / dragging / selected，防止 adoptUserNodes 清空尺寸与 handleBounds
 *    导致 NodeWrapper 闪烁 visibility: hidden 与所有边瞬间卸载；
 * 2. 数据与位置未变化的节点返回原引用（===），使 adoptUserNodes 与 PubSub 完全跳过重渲染；
 * 3. 新挂载（含缩放切层展开）的节点优先用 measuredCache 或预估尺寸占位，消除首帧不可见闪烁。
 */
export function reconcileNodes<TNode extends ReconcilableNode>(
  prevNodes: TNode[],
  specs: readonly NodeSpec<any>[],
  customPositions: Readonly<Record<string, CanvasPoint>>,
  measuredCache?: ReadonlyMap<string, CanvasSize>,
): TNode[] {
  const prevById = new Map<string, TNode>()
  for (const n of prevNodes) prevById.set(n.id, n)

  let changed = prevNodes.length !== specs.length
  const nextNodes = new Array<TNode>(specs.length)

  for (let i = 0; i < specs.length; i++) {
    const spec = specs[i]
    const prev = prevById.get(spec.id)

    if (prev && prev.type === spec.type) {
      const allowCustomPos = spec.draggable !== false
      const targetPos = prev.dragging
        ? prev.position
        : allowCustomPos
          ? (customPositions[spec.id] ?? spec.defaultPosition)
          : spec.defaultPosition
      const samePos = prev.position.x === targetPos.x && prev.position.y === targetPos.y
      const sameData = spec.isDataEqual(prev.data, spec.data)
      const sameProps =
        prev.draggable === spec.draggable &&
        prev.selectable === spec.selectable &&
        prev.focusable === spec.focusable &&
        prev.zIndex === spec.zIndex &&
        prev.className === spec.className

      const hasMeasured = prev.measured?.width !== undefined && prev.measured?.height !== undefined
      const sameFixedSize =
        !spec.fixedMeasuredSize ||
        (prev.measured?.width === spec.estimatedSize.width && prev.measured?.height === spec.estimatedSize.height)

      if (samePos && sameData && sameProps && hasMeasured && sameFixedSize) {
        nextNodes[i] = prev
        if (prevNodes[i] !== prev) changed = true
        continue
      }

      const fallbackSize = spec.fixedMeasuredSize
        ? spec.estimatedSize
        : (measuredCache?.get(spec.id) ?? spec.estimatedSize)
      const nextMeasured =
        !spec.fixedMeasuredSize && hasMeasured
          ? prev.measured
          : { width: fallbackSize.width, height: fallbackSize.height }

      changed = true
      nextNodes[i] = {
        ...prev,
        position: samePos ? prev.position : targetPos,
        data: sameData ? prev.data : spec.data,
        draggable: spec.draggable,
        selectable: spec.selectable,
        focusable: spec.focusable,
        zIndex: spec.zIndex,
        className: spec.className,
        measured: nextMeasured,
      }
    } else {
      const allowCustomPos = spec.draggable !== false
      const cachedSize = spec.fixedMeasuredSize
        ? spec.estimatedSize
        : (measuredCache?.get(spec.id) ?? spec.estimatedSize)
      changed = true
      const nextNode: ReconcilableNode = {
        id: spec.id,
        type: spec.type,
        position: allowCustomPos ? (customPositions[spec.id] ?? spec.defaultPosition) : spec.defaultPosition,
        data: spec.data,
        measured: { width: cachedSize.width, height: cachedSize.height },
      }
      if (spec.draggable !== undefined) nextNode.draggable = spec.draggable
      if (spec.selectable !== undefined) nextNode.selectable = spec.selectable
      if (spec.focusable !== undefined) nextNode.focusable = spec.focusable
      if (spec.zIndex !== undefined) nextNode.zIndex = spec.zIndex
      if (spec.className !== undefined) nextNode.className = spec.className
      nextNodes[i] = nextNode as TNode
    }
  }

  return changed ? nextNodes : prevNodes
}

/**
 * 增量对账边列表：未变化的边保持原引用（===），避免 EdgeWrapper 无谓重渲染。
 */
export function reconcileEdges<TEdge extends ReconcilableEdge>(
  prevEdges: TEdge[],
  specs: readonly TEdge[],
): TEdge[] {
  const prevById = new Map<string, TEdge>()
  for (const e of prevEdges) prevById.set(e.id, e)

  let changed = prevEdges.length !== specs.length
  const nextEdges = new Array<TEdge>(specs.length)

  for (let i = 0; i < specs.length; i++) {
    const spec = specs[i]
    const prev = prevById.get(spec.id)
    if (
      prev &&
      prev.source === spec.source &&
      prev.target === spec.target &&
      prev.type === spec.type &&
      Boolean(prev.animated) === Boolean(spec.animated) &&
      prev.zIndex === spec.zIndex &&
      prev.className === spec.className &&
      prev.style === spec.style
    ) {
      nextEdges[i] = prev
      if (prevNodesOrEdgesMoved(prevEdges, i, prev)) changed = true
      continue
    }
    changed = true
    nextEdges[i] = spec
  }

  return changed ? nextEdges : prevEdges
}

function prevNodesOrEdgesMoved<T>(prev: T[], index: number, item: T): boolean {
  return prev[index] !== item
}

export type AdaptiveGridParams = {
  /** 当前细网格的世界坐标间距（总是 baseGap * 2^k） */
  step: number
  /** 当前细网格的屏幕间距（CSS px，始终 >= minScreenGap） */
  minorScreenGap: number
  /** 2×2 组合瓦片的屏幕边长（CSS px，等于 2 * minorScreenGap） */
  tileScreenSize: number
  /** 细网格点相对主网格点的透明系数 [0, 1]，在 2 的幂次缩放边界处 C0 连续 */
  minorAlpha: number
}

export type GridTileDot = {
  cx: number
  cy: number
  r: number
  alpha: number
}

/**
 * 多级自适应点阵参数（借鉴 tldraw / Figma 网格步进方案）：
 * 当缩放导致相邻点距小于 minScreenGap（默认 14px）时，间距自动翻倍，
 * 并让细点在 [minScreenGap, 2 * minScreenGap] 区间内平滑淡出至 0，
 * 彻底消除缩小后的亚像素圆点闪烁与摩尔纹。
 */
export function computeAdaptiveGrid(zoom: number, baseGap = 20, minScreenGap = 14): AdaptiveGridParams {
  const safeZoom = Number.isFinite(zoom) && zoom > 0.01 ? zoom : 1
  let step = baseGap
  while (step * safeZoom < minScreenGap) {
    step *= 2
  }
  const minorScreenGap = step * safeZoom
  const minorAlpha = Math.max(0, Math.min(1, (minorScreenGap - minScreenGap) / minScreenGap))
  return {
    step,
    minorScreenGap,
    tileScreenSize: minorScreenGap * 2,
    minorAlpha,
  }
}

/**
 * 计算单个 2×2 瓦片中每个独立圆点的几何参数（主点 1 个 + 细点最多 3 个）。
 * 调用方必须为每个圆点独立 beginPath / fill（禁止多 arc 共享同一路径，否则 Canvas 2D
 * 会用直线连接各圆弧形成填充三角形）。
 */
export function computeGridTileDots(
  tilePx: number,
  dotRadiusCss: number,
  tileScreenSize: number,
  minorAlpha: number,
): GridTileDot[] {
  const safeScreen = Math.max(1, tileScreenSize)
  const r = Math.max(0.85, Math.min(12, (dotRadiusCss * tilePx) / safeScreen))
  const q1 = tilePx * 0.25
  const q3 = tilePx * 0.75
  const dots: GridTileDot[] = [{ cx: q1, cy: q1, r, alpha: 1 }]
  if (minorAlpha > 0.01) {
    dots.push(
      { cx: q3, cy: q1, r, alpha: minorAlpha },
      { cx: q1, cy: q3, r, alpha: minorAlpha },
      { cx: q3, cy: q3, r, alpha: minorAlpha },
    )
  }
  return dots
}

// ============================================================================
// 共享步骤分层布局引擎（按 dependsOn 拓扑波次自动划分为 步骤 1 → 步骤 K）
// ============================================================================

export type StepLayoutUnit = {
  id: string
  featureId?: string
  seq?: number
  dependsOn?: readonly string[]
}

export type StepLayoutFeature = {
  id: string
  seq?: number
}

export type UnitStepGroup<T extends StepLayoutUnit = StepLayoutUnit> = {
  stepIndex: number
  units: T[]
}

export type UnitStepsResult<T extends StepLayoutUnit = StepLayoutUnit> = {
  steps: UnitStepGroup<T>[]
  depthById: Map<string, number>
}

export type StepLayoutOptions = {
  startX: number
  startY: number
  cardWidth: number
  cardHeight: number
  rowGap: number
  colGap: number
  stepGapX: number
  stepPadX: number
  stepPadBottom: number
  stepHeaderH: number
  /** 单步内部每列最多行数；超出则自动均衡拆分为多子列（DAG 视图传 Infinity 保持严格单列） */
  maxRowsPerCol: number
  orderMode?: 'feature' | 'barycenter'
}

export type StepBoxLayout<T extends StepLayoutUnit = StepLayoutUnit> = {
  stepIndex: number
  x: number
  y: number
  width: number
  height: number
  cols: number
  rows: number
  units: T[]
}

export type UnitStepLayoutResult<T extends StepLayoutUnit = StepLayoutUnit> = {
  steps: StepBoxLayout<T>[]
  unitPos: Map<string, CanvasPoint>
  depthById: Map<string, number>
  totalWidth: number
  totalHeight: number
}

/**
 * 按真实 dependsOn 拓扑深度将执行单元划分为有序的执行步骤（步骤 1, 2, ..., K），
 * 并按特性顺序或重心法（barycenter）排布步内顺序以降低连线交叉。
 */
export function computeUnitSteps<T extends StepLayoutUnit>(
  units: readonly T[],
  features?: readonly StepLayoutFeature[],
  options?: { orderMode?: 'feature' | 'barycenter' },
): UnitStepsResult<T> {
  const depthById = new Map<string, number>()
  if (units.length === 0) return { steps: [], depthById }

  const unitMap = new Map<string, T>()
  const indexById = new Map<string, number>()
  units.forEach((u, idx) => {
    unitMap.set(u.id, u)
    indexById.set(u.id, idx)
  })

  const featureRank = new Map<string, number>()
  features?.forEach((f, idx) => {
    featureRank.set(f.id, f.seq ?? idx + 1)
  })

  const visiting = new Set<string>()
  const resolveDepth = (id: string): number => {
    const cached = depthById.get(id)
    if (cached !== undefined) return cached
    if (visiting.has(id)) return 0
    visiting.add(id)
    const u = unitMap.get(id)
    let maxParent = -1
    if (u?.dependsOn?.length) {
      for (const dep of u.dependsOn) {
        if (dep !== id && unitMap.has(dep)) {
          maxParent = Math.max(maxParent, resolveDepth(dep))
        }
      }
    }
    visiting.delete(id)
    const d = maxParent + 1
    depthById.set(id, d)
    return d
  }

  for (const u of units) resolveDepth(u.id)

  const buckets = new Map<number, T[]>()
  for (const u of units) {
    const d = depthById.get(u.id) ?? 0
    const arr = buckets.get(d)
    if (arr) arr.push(u)
    else buckets.set(d, [u])
  }

  const compareBase = (a: T, b: T): number => {
    const fa = a.featureId !== undefined ? (featureRank.get(a.featureId) ?? Number.MAX_SAFE_INTEGER) : Number.MAX_SAFE_INTEGER
    const fb = b.featureId !== undefined ? (featureRank.get(b.featureId) ?? Number.MAX_SAFE_INTEGER) : Number.MAX_SAFE_INTEGER
    if (fa !== fb) return fa - fb
    const sa = a.seq ?? indexById.get(a.id) ?? 0
    const sb = b.seq ?? indexById.get(b.id) ?? 0
    if (sa !== sb) return sa - sb
    return a.id.localeCompare(b.id)
  }

  const sortedDepths = [...buckets.keys()].sort((a, b) => a - b)
  const steps: UnitStepGroup<T>[] = sortedDepths.map((d, stepIndex) => {
    const list = [...(buckets.get(d) ?? [])].sort(compareBase)
    return { stepIndex, units: list }
  })

  // 如果存在跨层空洞（极少见），depthById 同步映射到紧凑的 stepIndex（0..steps.length-1）
  steps.forEach((step) => {
    for (const u of step.units) depthById.set(u.id, step.stepIndex)
  })

  if (options?.orderMode === 'barycenter' && steps.length > 1) {
    const dependentsMap = new Map<string, string[]>()
    for (const u of units) {
      for (const dep of u.dependsOn ?? []) {
        if (dep !== u.id && unitMap.has(dep)) {
          const arr = dependentsMap.get(dep)
          if (arr) arr.push(u.id)
          else dependentsMap.set(dep, [u.id])
        }
      }
    }

    const posInStep = new Map<string, number>()
    const refreshPos = (stepIdx: number) => {
      steps[stepIdx].units.forEach((u, idx) => posInStep.set(u.id, idx))
    }
    for (let s = 0; s < steps.length; s++) refreshPos(s)

    const sweep = (targetStep: number, neighborStep: number, useParents: boolean) => {
      const scoreMap = new Map<string, number>()
      for (const u of steps[targetStep].units) {
        const neighbors = useParents ? (u.dependsOn ?? []) : (dependentsMap.get(u.id) ?? [])
        let sum = 0
        let count = 0
        for (const nb of neighbors) {
          if (depthById.get(nb) === neighborStep) {
            const p = posInStep.get(nb)
            if (p !== undefined) {
              sum += p
              count++
            }
          }
        }
        scoreMap.set(u.id, count > 0 ? sum / count : Number.MAX_SAFE_INTEGER)
      }
      steps[targetStep].units.sort((a, b) => {
        const sa = scoreMap.get(a.id) ?? Number.MAX_SAFE_INTEGER
        const sb = scoreMap.get(b.id) ?? Number.MAX_SAFE_INTEGER
        if (sa !== sb) return sa - sb
        return compareBase(a, b)
      })
      refreshPos(targetStep)
    }

    // 正向 + 反向重心扫描，显著降低相邻步之间的连线交叉
    for (let pass = 0; pass < 2; pass++) {
      for (let s = 1; s < steps.length; s++) sweep(s, s - 1, true)
      for (let s = steps.length - 2; s >= 0; s--) sweep(s, s + 1, false)
    }
    for (let s = 1; s < steps.length; s++) sweep(s, s - 1, true)
  }

  return { steps, depthById }
}

/**
 * 为一组步骤计算每个步骤容器及步内单元的世界坐标。
 * 所有步骤顶部对齐同一时间轴基线（startY），单步单元超出 maxRowsPerCol 时自动均衡分列。
 */
export function computeUnitStepLayout<T extends StepLayoutUnit>(
  units: readonly T[],
  features: readonly StepLayoutFeature[] | undefined,
  options: StepLayoutOptions,
): UnitStepLayoutResult<T> {
  const { steps: rawSteps, depthById } = computeUnitSteps(units, features, { orderMode: options.orderMode })
  const unitPos = new Map<string, CanvasPoint>()
  const steps: StepBoxLayout<T>[] = []

  let xCursor = options.startX
  let maxHeight = 0

  for (const group of rawSteps) {
    const count = group.units.length
    const cols =
      Number.isFinite(options.maxRowsPerCol) && options.maxRowsPerCol > 0 && count > options.maxRowsPerCol
        ? Math.ceil(count / options.maxRowsPerCol)
        : 1
    const rows = Math.max(1, Math.ceil(count / cols))
    const width = options.stepPadX * 2 + cols * options.cardWidth + Math.max(0, cols - 1) * options.colGap
    const height =
      options.stepHeaderH + rows * options.cardHeight + Math.max(0, rows - 1) * options.rowGap + options.stepPadBottom

    const boxX = xCursor
    const boxY = options.startY

    group.units.forEach((u, idx) => {
      const colIdx = idx % cols
      const rowIdx = Math.floor(idx / cols)
      unitPos.set(u.id, {
        x: boxX + options.stepPadX + colIdx * (options.cardWidth + options.colGap),
        y: boxY + options.stepHeaderH + rowIdx * (options.cardHeight + options.rowGap),
      })
    })

    steps.push({
      stepIndex: group.stepIndex,
      x: boxX,
      y: boxY,
      width,
      height,
      cols,
      rows,
      units: group.units,
    })

    maxHeight = Math.max(maxHeight, height)
    xCursor += width + options.stepGapX
  }

  const totalWidth = steps.length > 0 ? xCursor - options.stepGapX - options.startX : 0
  return { steps, unitPos, depthById, totalWidth, totalHeight: maxHeight }
}

// ============================================================================
// L1 总览无边画布世界坐标恒定布局（项目 → 任务 → 按步骤分组的第三级代理）
// ============================================================================

export type OverviewLayoutTask = {
  id: string
  project: string
  createdAt?: number
  features?: readonly StepLayoutFeature[]
  units?: readonly StepLayoutUnit[]
}

export type OverviewStepBox = {
  id: string
  taskId: string
  stepIndex: number
  x: number
  y: number
  width: number
  height: number
  cols: number
  rows: number
  unitIds: string[]
}

export type OverviewCanonicalLayout = {
  projectPos: Map<string, CanvasPoint>
  taskPos: Map<string, CanvasPoint>
  stepBoxes: Map<string, OverviewStepBox>
  taskSteps: Map<string, OverviewStepBox[]>
  unitPos: Map<string, CanvasPoint>
  unitDepth: Map<string, number>
}

const OVERVIEW_PROJECT_X = 40
const OVERVIEW_TASK_X = 400
const OVERVIEW_UNIT_X = 800
const OVERVIEW_START_Y = 40
const OVERVIEW_TASK_MIN_H = 156
const OVERVIEW_TASK_GAP = 32
const OVERVIEW_PROJECT_GAP = 44

export const OVERVIEW_STEP_LAYOUT_CONFIG: Omit<StepLayoutOptions, 'startX' | 'startY'> = {
  cardWidth: 256,
  cardHeight: 84,
  rowGap: 14,
  colGap: 14,
  stepGapX: 48,
  stepPadX: 14,
  stepPadBottom: 14,
  stepHeaderH: 44,
  maxRowsPerCol: 6,
  orderMode: 'feature',
}

export const DAG_STEP_LAYOUT_CONFIG: Omit<StepLayoutOptions, 'startX' | 'startY'> = {
  cardWidth: 256,
  cardHeight: 112,
  rowGap: 18,
  colGap: 18,
  stepGapX: 56,
  stepPadX: 14,
  stepPadBottom: 14,
  stepHeaderH: 44,
  maxRowsPerCol: Number.POSITIVE_INFINITY,
  orderMode: 'barycenter',
}

export type OverviewProjectGroup<T extends { project: string; id: string; createdAt?: number } = OverviewLayoutTask> = {
  project: string
  tasks: T[]
}

/**
 * 将编排任务按项目分组并稳定排序（项目名升序、项目内按 createdAt / id 升序），
 * 用于「一个项目一个独立画布」的标签切换与独立布局计算。
 */
export function groupOverviewTasksByProject<T extends { project: string; id: string; createdAt?: number }>(
  tasks: readonly T[],
): OverviewProjectGroup<T>[] {
  const byProject = new Map<string, T[]>()
  for (const t of tasks) {
    const list = byProject.get(t.project)
    if (list) list.push(t)
    else byProject.set(t.project, [t])
  }
  const sortedProjects = [...byProject.keys()].sort((a, b) => a.localeCompare(b))
  return sortedProjects.map((project) => {
    const list = byProject.get(project)!
    list.sort((a, b) => {
      const ca = a.createdAt ?? 0
      const cb = b.createdAt ?? 0
      if (ca !== cb) return ca - cb
      return a.id.localeCompare(b.id)
    })
    return { project, tasks: list }
  })
}

/**
 * 为多项目画布标签栏挑选当前应展示的项目：
 * 1. 若上次选中的项目仍在列表中，优先保留；
 * 2. 否则优先挑选存在待处理任务的项目；
 * 3. 其次挑选存在活跃执行单元的项目；
 * 4. 最后回落到第一个项目。
 */
export function pickOverviewProject<T extends { project: string; id: string; createdAt?: number; activeUnits?: number }>(
  groups: readonly OverviewProjectGroup<T>[],
  preferred: string | undefined,
  isWaiting?: (task: T) => boolean,
): string | null {
  if (groups.length === 0) return null
  if (preferred && groups.some((g) => g.project === preferred)) return preferred
  if (isWaiting) {
    const waiting = groups.find((g) => g.tasks.some(isWaiting))
    if (waiting) return waiting.project
  }
  const active = groups.find((g) => g.tasks.some((t) => (t.activeUnits ?? 0) > 0))
  if (active) return active.project
  return groups[0].project
}

/**
 * 计算总览画布的世界坐标恒定布局：
 * 1. 无论当前处于远景 / 中景 / 近景，项目卡片与任务卡片的世界坐标保持完全一致，
 *    避免滚轮跨越语义层级时整张画布的节点上下瞬移跳动；
 * 2. 第三级执行代理不再排成单列长条，而是按 dependsOn 拓扑依赖划分为 步骤 1..K，
 *    同一步骤内超出 6 个代理自动均衡分列，整条流水线横向展开、紧凑清晰。
 */
export function computeOverviewCanonicalLayout(tasks: readonly OverviewLayoutTask[]): OverviewCanonicalLayout {
  const groups = groupOverviewTasksByProject(tasks)

  const projectPos = new Map<string, CanvasPoint>()
  const taskPos = new Map<string, CanvasPoint>()
  const stepBoxes = new Map<string, OverviewStepBox>()
  const taskSteps = new Map<string, OverviewStepBox[]>()
  const unitPos = new Map<string, CanvasPoint>()
  const unitDepth = new Map<string, number>()

  let yCursor = OVERVIEW_START_Y
  for (const { project, tasks: list } of groups) {
    const projId = `proj:${project}`
    projectPos.set(projId, { x: OVERVIEW_PROJECT_X, y: yCursor })

    let taskY = yCursor
    for (const t of list) {
      const tId = `task:${t.id}`
      taskPos.set(tId, { x: OVERVIEW_TASK_X, y: taskY })

      const units = t.units ?? []
      let taskBlockH = OVERVIEW_TASK_MIN_H

      if (units.length > 0) {
        const stepLayout = computeUnitStepLayout(units, t.features, {
          ...OVERVIEW_STEP_LAYOUT_CONFIG,
          startX: OVERVIEW_UNIT_X,
          startY: taskY,
        })
        const boxes: OverviewStepBox[] = stepLayout.steps.map((s) => {
          const box: OverviewStepBox = {
            id: `step:${t.id}:${s.stepIndex}`,
            taskId: t.id,
            stepIndex: s.stepIndex,
            x: s.x,
            y: s.y,
            width: s.width,
            height: s.height,
            cols: s.cols,
            rows: s.rows,
            unitIds: s.units.map((u) => u.id),
          }
          stepBoxes.set(box.id, box)
          return box
        })
        taskSteps.set(t.id, boxes)

        for (const [uid, pos] of stepLayout.unitPos.entries()) {
          unitPos.set(`unit:${t.id}:${uid}`, pos)
        }
        for (const [uid, d] of stepLayout.depthById.entries()) {
          unitDepth.set(`unit:${t.id}:${uid}`, d)
        }

        taskBlockH = Math.max(OVERVIEW_TASK_MIN_H, stepLayout.totalHeight + OVERVIEW_TASK_GAP)
      }

      taskY += taskBlockH
    }

    yCursor = Math.max(yCursor + OVERVIEW_TASK_MIN_H, taskY + OVERVIEW_PROJECT_GAP)
  }

  return { projectPos, taskPos, stepBoxes, taskSteps, unitPos, unitDepth }
}
