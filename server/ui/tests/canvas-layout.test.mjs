import test from 'node:test'
import assert from 'node:assert/strict'
import {
  DAG_STEP_LAYOUT_CONFIG,
  OVERVIEW_STEP_LAYOUT_CONFIG,
  computeAdaptiveGrid,
  computeGridTileDots,
  computeOverviewCanonicalLayout,
  computeUnitStepLayout,
  computeUnitSteps,
  groupOverviewTasksByProject,
  initialZoomTier,
  nextZoomTier,
  pickOverviewProject,
  reconcileEdges,
  reconcileNodes,
} from '../src/lib/canvas-layout.ts'

test('reconcileNodes preserves measured dimensions and exact identity for unchanged nodes', () => {
  const specs = [
    {
      id: 'proj:a',
      type: 'project',
      defaultPosition: { x: 40, y: 40 },
      estimatedSize: { width: 288, height: 96 },
      data: { label: 'A', count: 1 },
      isDataEqual: (a, b) => a.label === b.label && a.count === b.count,
    },
    {
      id: 'task:1',
      type: 'task',
      defaultPosition: { x: 400, y: 40 },
      estimatedSize: { width: 320, height: 122 },
      data: { label: 'T1', status: 'executing' },
      isDataEqual: (a, b) => a.label === b.label && a.status === b.status,
    },
  ]

  // 首次挂载应注入预估尺寸，避免首帧 visibility: hidden 闪烁
  const initial = reconcileNodes([], specs, {})
  assert.deepEqual(initial[0].measured, { width: 288, height: 96 })
  assert.deepEqual(initial[1].measured, { width: 320, height: 122 })

  // 模拟 ResizeObserver 写入真实尺寸后，外部数据推送（仅 task:1 变化）
  const measuredNodes = [
    { ...initial[0], measured: { width: 288, height: 112 } },
    { ...initial[1], measured: { width: 320, height: 148 } },
  ]
  const nextSpecs = [
    specs[0],
    { ...specs[1], data: { label: 'T1', status: 'completed' } },
  ]
  const afterUpdate = reconcileNodes(measuredNodes, nextSpecs, {})

  // 未变化节点保持 === 原引用，让 @xyflow/system adoptUserNodes 直接跳过
  assert.equal(afterUpdate[0], measuredNodes[0])
  // 变化节点必须保留既有 measured，防止 adoptUserNodes 清空 handleBounds 引发闪烁
  assert.notEqual(afterUpdate[1], measuredNodes[1])
  assert.deepEqual(afterUpdate[1].measured, { width: 320, height: 148 })
  assert.equal(afterUpdate[1].data.status, 'completed')

  // 完全无变化时返回原数组引用，避免触发 React 重渲染
  const noOp = reconcileNodes(afterUpdate, nextSpecs, {})
  assert.equal(noOp, afterUpdate)
})

test('reconcileNodes never snaps back an actively dragging node and restores cached size across tier toggles', () => {
  const cache = new Map([['unit:1:U1', { width: 256, height: 108 }]])
  const spec = {
    id: 'task:1',
    type: 'task',
    defaultPosition: { x: 400, y: 40 },
    estimatedSize: { width: 320, height: 122 },
    data: { activity: 'step 1' },
    isDataEqual: (a, b) => a.activity === b.activity,
  }

  const draggingPrev = [
    {
      id: 'task:1',
      type: 'task',
      position: { x: 512, y: 188 },
      dragging: true,
      measured: { width: 320, height: 130 },
      data: { activity: 'step 1' },
    },
  ]

  // 拖动中途收到 WebSocket 活动推送：位置不能回弹，dragging 与 measured 必须保留
  const updatedDuringDrag = reconcileNodes(
    draggingPrev,
    [{ ...spec, data: { activity: 'step 2' } }],
    { 'task:1': { x: 420, y: 50 } },
    cache,
  )
  assert.deepEqual(updatedDuringDrag[0].position, { x: 512, y: 188 })
  assert.equal(updatedDuringDrag[0].dragging, true)
  assert.deepEqual(updatedDuringDrag[0].measured, { width: 320, height: 130 })

  // 缩放重新展开曾测量过的单元节点：优先复用缓存尺寸
  const unitSpec = {
    id: 'unit:1:U1',
    type: 'unit',
    defaultPosition: { x: 800, y: 40 },
    estimatedSize: { width: 256, height: 90 },
    data: { title: 'U1' },
    isDataEqual: (a, b) => a.title === b.title,
  }
  const expanded = reconcileNodes(updatedDuringDrag, [{ ...spec, data: { activity: 'step 2' } }, unitSpec], {}, cache)
  assert.deepEqual(expanded[1].measured, { width: 256, height: 108 })
})

test('reconcileNodes keeps fixedMeasuredSize step containers synced and ignores custom positions when draggable is false', () => {
  const specV1 = {
    id: 'step:t1:0',
    type: 'step',
    defaultPosition: { x: 800, y: 40 },
    estimatedSize: { width: 284, height: 362 },
    draggable: false,
    selectable: false,
    focusable: false,
    zIndex: -1,
    className: 'rc-step-node',
    fixedMeasuredSize: true,
    data: { count: 3 },
    isDataEqual: (a, b) => a.count === b.count,
  }
  const first = reconcileNodes([], [specV1], { 'step:t1:0': { x: 999, y: 999 } })
  assert.deepEqual(first[0].position, { x: 800, y: 40 })
  assert.deepEqual(first[0].measured, { width: 284, height: 362 })
  assert.equal(first[0].draggable, false)
  assert.equal(first[0].zIndex, -1)

  const specV2 = {
    ...specV1,
    estimatedSize: { width: 554, height: 468 },
    data: { count: 8 },
  }
  const second = reconcileNodes(first, [specV2], {})
  assert.deepEqual(second[0].measured, { width: 554, height: 468 })
})

test('reconcileEdges preserves identity for unchanged edges and updates zIndex/style changes', () => {
  const style = { stroke: 'var(--border)', strokeWidth: 1.5 }
  const first = reconcileEdges([], [{ id: 'e1', source: 'a', target: 'b', animated: false, zIndex: 0, style }])
  const second = reconcileEdges(first, [{ id: 'e1', source: 'a', target: 'b', animated: false, zIndex: 0, style }])
  assert.equal(second, first)
  assert.equal(second[0], first[0])

  const third = reconcileEdges(first, [{ id: 'e1', source: 'a', target: 'b', animated: true, zIndex: 10, style }])
  assert.notEqual(third, first)
  assert.equal(third[0].animated, true)
  assert.equal(third[0].zIndex, 10)
})

test('nextZoomTier applies hysteresis around semantic zoom thresholds', () => {
  assert.equal(initialZoomTier(0.45), 'far')
  assert.equal(initialZoomTier(0.75), 'mid')
  assert.equal(initialZoomTier(1.1), 'near')

  // far <-> mid 滞回区间 [0.50, 0.58)
  assert.equal(nextZoomTier('far', 0.54), 'far')
  assert.equal(nextZoomTier('far', 0.58), 'mid')
  assert.equal(nextZoomTier('mid', 0.54), 'mid')
  assert.equal(nextZoomTier('mid', 0.49), 'far')

  // mid <-> near 滞回区间 [0.88, 0.98)
  assert.equal(nextZoomTier('mid', 0.92), 'mid')
  assert.equal(nextZoomTier('mid', 0.98), 'near')
  assert.equal(nextZoomTier('near', 0.92), 'near')
  assert.equal(nextZoomTier('near', 0.87), 'mid')
})

test('computeAdaptiveGrid keeps screen dot spacing >= minScreenGap and C0 continuous across boundaries', () => {
  for (const zoom of [0.25, 0.35, 0.5, 0.7, 0.95, 1.0, 1.6]) {
    const g = computeAdaptiveGrid(zoom, 20, 14)
    assert.ok(g.minorScreenGap >= 14, `zoom=${zoom} produced cramped gap ${g.minorScreenGap}`)
    assert.ok(g.minorAlpha >= 0 && g.minorAlpha <= 1)
    assert.equal(g.tileScreenSize, g.minorScreenGap * 2)
  }

  // 边界 zoom = 0.70（20 * 0.70 = 14）处细点淡出至 0，切到 step=40 后正好以满透明承接 40px 点阵
  const justAbove = computeAdaptiveGrid(0.7001, 20, 14)
  const justBelow = computeAdaptiveGrid(0.6999, 20, 14)
  assert.equal(justAbove.step, 20)
  assert.ok(justAbove.minorAlpha < 0.01)
  assert.equal(justBelow.step, 40)
  assert.ok(justBelow.minorAlpha > 0.99)
})

test('computeGridTileDots emits discrete isolated dots with no shared subpath geometry', () => {
  const majorOnly = computeGridTileDots(128, 1.0, 40, 0.005)
  assert.equal(majorOnly.length, 1)
  assert.deepEqual({ cx: majorOnly[0].cx, cy: majorOnly[0].cy, alpha: majorOnly[0].alpha }, { cx: 32, cy: 32, alpha: 1 })

  const allFour = computeGridTileDots(128, 1.0, 40, 0.65)
  assert.equal(allFour.length, 4)
  assert.deepEqual(
    allFour.map((d) => [d.cx, d.cy]),
    [
      [32, 32],
      [96, 32],
      [32, 96],
      [96, 96],
    ],
  )
  assert.equal(allFour[0].alpha, 1)
  for (const minor of allFour.slice(1)) {
    assert.equal(minor.alpha, 0.65)
    assert.ok(minor.r >= 0.85 && minor.r <= 12)
  }
})

test('computeUnitSteps groups units into topological steps and guards cycles and unknown deps', () => {
  const units = [
    { id: 'u1', featureId: 'f1', seq: 1 },
    { id: 'u2', featureId: 'f1', seq: 2, dependsOn: ['u1', 'missing_id'] },
    { id: 'u3', featureId: 'f2', seq: 3, dependsOn: ['u1'] },
    { id: 'u4', featureId: 'f2', seq: 4, dependsOn: ['u2', 'u3'] },
  ]
  const res = computeUnitSteps(units, [
    { id: 'f1', seq: 1 },
    { id: 'f2', seq: 2 },
  ])
  assert.equal(res.steps.length, 3)
  assert.deepEqual(res.steps[0].units.map((u) => u.id), ['u1'])
  assert.deepEqual(res.steps[1].units.map((u) => u.id), ['u2', 'u3'])
  assert.deepEqual(res.steps[2].units.map((u) => u.id), ['u4'])

  // 环路保护：不应栈溢出
  const cyclic = computeUnitSteps([
    { id: 'a', dependsOn: ['b'] },
    { id: 'b', dependsOn: ['a'] },
  ])
  assert.ok(cyclic.steps.length >= 1)
})

test('computeUnitStepLayout wraps wide steps cleanly in overview mode and keeps strict 1-col in DAG mode', () => {
  // 模拟真实大编排：Step 1 (2个) -> Step 2 (15个并发代理) -> Step 3 (1个汇总)
  const step2Units = Array.from({ length: 15 }, (_, i) => ({
    id: `u${String(i + 3).padStart(2, '0')}`,
    featureId: i < 9 ? 'f2' : 'f3',
    seq: i + 3,
    dependsOn: ['u01'],
  }))
  const units = [
    { id: 'u01', featureId: 'f1', seq: 1 },
    { id: 'u02', featureId: 'f1', seq: 2 },
    ...step2Units,
    { id: 'u18', featureId: 'f4', seq: 18, dependsOn: step2Units.map((u) => u.id) },
  ]

  const overview = computeUnitStepLayout(units, undefined, {
    ...OVERVIEW_STEP_LAYOUT_CONFIG,
    startX: 800,
    startY: 40,
  })
  assert.equal(overview.steps.length, 3)
  // Step 2 有 15 个单元，按 maxRowsPerCol=6 自动均衡为 3 列 × 5 行
  assert.equal(overview.steps[1].cols, 3)
  assert.equal(overview.steps[1].rows, 5)
  assert.ok(overview.totalHeight < 620, `expected compact height < 620, got ${overview.totalHeight}`)

  // 验证步内所有卡片严格位于步骤框内部且彼此零重叠
  for (const step of overview.steps) {
    const rects = step.units.map((u) => {
      const p = overview.unitPos.get(u.id)
      assert.ok(p)
      assert.ok(p.x >= step.x && p.x + OVERVIEW_STEP_LAYOUT_CONFIG.cardWidth <= step.x + step.width)
      assert.ok(p.y >= step.y + OVERVIEW_STEP_LAYOUT_CONFIG.stepHeaderH)
      assert.ok(p.y + OVERVIEW_STEP_LAYOUT_CONFIG.cardHeight <= step.y + step.height)
      return { x: p.x, y: p.y, w: OVERVIEW_STEP_LAYOUT_CONFIG.cardWidth, h: OVERVIEW_STEP_LAYOUT_CONFIG.cardHeight }
    })
    for (let i = 0; i < rects.length; i++) {
      for (let j = i + 1; j < rects.length; j++) {
        const a = rects[i]
        const b = rects[j]
        const overlaps = a.x < b.x + b.w && a.x + a.w > b.x && a.y < b.y + b.h && a.y + a.h > b.y
        assert.equal(overlaps, false, 'unit cards inside a step must never overlap')
      }
    }
  }

  // DAG 模式保持每步严格单列，避免连线穿过同列卡片
  const dag = computeUnitStepLayout(units, undefined, {
    ...DAG_STEP_LAYOUT_CONFIG,
    startX: 590,
    startY: 40,
  })
  assert.equal(dag.steps[1].cols, 1)
  assert.equal(dag.steps[1].rows, 15)
})

test('computeOverviewCanonicalLayout organizes third-level agents horizontally by step with deterministic world coordinates', () => {
  const tasks = [
    {
      id: 't1',
      project: 'p1',
      units: [
        { id: 'U1', seq: 1 },
        { id: 'U2', seq: 2, dependsOn: ['U1'] },
        { id: 'U3', seq: 3, dependsOn: ['U1'] },
      ],
    },
    { id: 't2', project: 'p1', units: [] },
    { id: 't3', project: 'p2', units: [{ id: 'U1', seq: 1 }] },
  ]
  const layout = computeOverviewCanonicalLayout(tasks)
  assert.deepEqual(layout.projectPos.get('proj:p1'), { x: 40, y: 40 })
  assert.deepEqual(layout.taskPos.get('task:t1'), { x: 400, y: 40 })

  const t1Steps = layout.taskSteps.get('t1')
  assert.ok(t1Steps && t1Steps.length === 2)
  assert.equal(t1Steps[0].x, 800)
  assert.equal(t1Steps[0].y, 40)
  assert.equal(t1Steps[1].y, 40)
  assert.ok(t1Steps[1].x > t1Steps[0].x + t1Steps[0].width, 'step 2 must sit to the right of step 1')

  // U1 在步骤 1，U2/U3 在步骤 2（不再全部挤在同一列）
  const pU1 = layout.unitPos.get('unit:t1:U1')
  const pU2 = layout.unitPos.get('unit:t1:U2')
  const pU3 = layout.unitPos.get('unit:t1:U3')
  assert.ok(pU1 && pU2 && pU3)
  assert.ok(pU2.x > pU1.x)
  assert.equal(pU2.x, pU3.x)
  assert.ok(pU3.y > pU2.y)

  // t2 必须避让 t1 的步骤容器高度（max(step1, step2) + 32）
  const t1MaxStepH = Math.max(...t1Steps.map((s) => s.height))
  assert.deepEqual(layout.taskPos.get('task:t2'), { x: 400, y: 40 + t1MaxStepH + 32 })

  // p2 位于 p1 所有任务下方且无重叠
  const p2Pos = layout.projectPos.get('proj:p2')
  const t2Pos = layout.taskPos.get('task:t2')
  assert.ok(p2Pos && t2Pos && p2Pos.y > t2Pos.y + 156)

  // WebSocket updatedAt 推送打乱输入顺序时，只要 createdAt/id 不变，世界坐标必须保持完全稳定
  const reordered = computeOverviewCanonicalLayout([
    { id: 't3', project: 'p2', createdAt: 300, units: [{ id: 'U1', seq: 1 }] },
    { id: 't2', project: 'p1', createdAt: 200, units: [] },
    {
      id: 't1',
      project: 'p1',
      createdAt: 100,
      units: [
        { id: 'U1', seq: 1 },
        { id: 'U2', seq: 2, dependsOn: ['U1'] },
        { id: 'U3', seq: 3, dependsOn: ['U1'] },
      ],
    },
  ])
  assert.deepEqual(reordered.taskPos.get('task:t1'), layout.taskPos.get('task:t1'))
  assert.deepEqual(reordered.taskPos.get('task:t2'), layout.taskPos.get('task:t2'))
  assert.deepEqual(reordered.unitPos.get('unit:t1:U2'), layout.unitPos.get('unit:t1:U2'))
  assert.deepEqual(reordered.projectPos.get('proj:p2'), layout.projectPos.get('proj:p2'))
})

test('groupOverviewTasksByProject and pickOverviewProject isolate one canvas per project deterministically', () => {
  const groups = groupOverviewTasksByProject([
    { id: 't3', project: 'z-proj', createdAt: 300, activeUnits: 0, waiting: false },
    { id: 't2', project: 'a-proj', createdAt: 200, activeUnits: 1, waiting: false },
    { id: 't1', project: 'a-proj', createdAt: 100, activeUnits: 0, waiting: false },
    { id: 't4', project: 'm-proj', createdAt: 150, activeUnits: 0, waiting: true },
  ])
  assert.deepEqual(groups.map((g) => g.project), ['a-proj', 'm-proj', 'z-proj'])
  assert.deepEqual(groups[0].tasks.map((t) => t.id), ['t1', 't2'])

  // 显式选中仍在列表内时优先保留
  assert.equal(pickOverviewProject(groups, 'z-proj', (t) => t.waiting), 'z-proj')
  // 已选项目消失后优先选待处理项目，其次活跃项目，最后首个项目
  assert.equal(pickOverviewProject(groups, 'removed-proj', (t) => t.waiting), 'm-proj')
  assert.equal(pickOverviewProject(groups, 'removed-proj', () => false), 'a-proj')
  assert.equal(pickOverviewProject([], 'a-proj'), null)
})
