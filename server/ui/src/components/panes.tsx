import { memo, useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore, type CSSProperties, type DragEvent as ReactDragEvent, type ReactNode, type RefObject } from 'react'
import { AppWindowIcon, PanelBottomIcon, PanelLeftIcon, PanelRightIcon, PanelTopIcon, type LucideIcon } from 'lucide-react'
import { paneKey, useSplitNew } from '@/components/pane-controls'
import { useIsMobile } from '@/hooks/use-mobile'
import { closePanelOf } from '@/lib/file-panel'
import { HOST, hostOf } from '@/lib/host'
import { dividers, leaves, rects, type Divider, type Side } from '@/lib/pane-tree'
import {
  closePane,
  dragDivider,
  dropInto,
  dropTarget,
  enterPane,
  focusPane,
  navigatePane,
  paneBeside,
  paneCount,
  PaneContext,
  paneFocus,
  paneHash,
  setPaneArea,
  toggleZoom,
  usePanes,
  type Pane,
  type Zone,
} from '@/lib/panes'
import { cn } from '@/lib/utils'

// 分栏画出来的样子（状态在 lib/panes.ts，快捷键和页头的按钮在 components/pane-controls.tsx）。
// 每一栏是分栏区里绝对定位的一块，位置按布局树算；所有栏平铺成一排兄弟、按栏的编号排 ——
// 怎么拆、怎么挪都只是换位置，栏里的页面不会重建：对话的连接、终端、滚到哪、打了一半的字都还在。
// 手机上不分栏，只显示当前栏；放大也是：当前栏盖满，别的原地藏着（尺寸不变，里面的终端不用重排）

// 一栏窄于这个数：页头里的开关收进菜单、右半屏占满整栏
const COMPACT_W = 720
const pct = (v: number) => `${+(v * 100).toFixed(4)}%`
const byNumber = (a: string, b: string) => Number(a.slice(1)) - Number(b.slice(1))

export function Panes({ render }: { render: (hash: string) => ReactNode }) {
  const s = usePanes()
  const mobile = useIsMobile()
  const drag = useDrag()
  const box = useRef<HTMLDivElement>(null)
  const [width, setWidth] = useState(0)
  const ids = useMemo(() => leaves(s.root).sort(byNumber), [s.root])
  const rs = useMemo(() => rects(s.root), [s.root])
  const split = ids.length > 1
  const solo = !split || mobile || s.zoom

  useLayoutEffect(() => {
    const el = box.current!
    const measure = () => {
      setPaneArea(el.clientWidth, el.clientHeight)
      setWidth(el.clientWidth)
    }
    measure()
    const ro = new ResizeObserver(measure)
    ro.observe(el)
    return () => ro.disconnect()
  }, [])
  usePaneKeys(mobile)
  useRouteDrags(mobile)

  return (
    <div ref={box} className="relative min-h-0 flex-1 overflow-hidden">
      {ids.map((id) => {
        const r = rs.get(id)!
        const focused = id === s.focus
        const full = solo && focused
        return (
          <PaneFrame
            key={id}
            id={id}
            hash={s.hash[id]}
            render={render}
            x={r.x}
            y={r.y}
            w={r.w}
            h={r.h}
            focused={focused}
            split={split}
            full={full}
            hidden={solo && !focused}
            first={solo ? focused : r.x < 1e-6 && r.y < 1e-6}
            compact={split && !mobile && width > 0 && (full ? width : r.w * width) < COMPACT_W}
            drag={mobile ? null : drag}
          />
        )
      })}
      {!solo && dividers(s.root).map((d) => <DividerHandle key={`${d.path.join('.')}:${d.index}`} d={d} box={box} />)}
    </div>
  )
}

type FrameProps = {
  id: string
  hash: string
  render: (hash: string) => ReactNode
  x: number
  y: number
  w: number
  h: number
  focused: boolean
  split: boolean
  full: boolean // 占满整个分栏区：只有一栏、放大了、手机上
  hidden: boolean // 被占满的那一栏盖住了
  first: boolean
  compact: boolean
  drag: Drag | null
}

const PaneFrame = memo(function PaneFrame({ id, hash, render, x, y, w, h, focused, split, full, hidden, first, compact, drag }: FrameProps) {
  const pane = useMemo<Pane>(
    () => ({
      id,
      focused,
      split,
      solo: full,
      first,
      compact,
      navigate: (to) => navigatePane(id, to),
      active: () => paneFocus() === id,
      owns: (px, py) => {
        if (paneCount() < 2) return true
        const at = document.elementFromPoint(px, py)?.closest('[data-pane]')
        return at ? at.getAttribute('data-pane') === id : paneFocus() === id
      },
    }),
    [id, focused, split, full, first, compact],
  )
  // 拖分隔线时这里一直在重画（只是换位置）：里面的页面按地址记住，不跟着重画
  const view = useMemo(() => render(hash), [render, hash])
  // 右侧打开的文件是按这一页的工作目录解析的：换页面就收起来，这一栏关了也清掉
  useEffect(() => () => closePanelOf(id), [id, hash])

  return (
    <section
      data-pane={id}
      inert={hidden}
      style={full ? undefined : { left: pct(x), top: pct(y), width: pct(w), height: pct(h) }}
      className={cn(
        'absolute flex min-h-0 min-w-0 flex-col overflow-hidden bg-background',
        full && 'inset-0 z-10',
        hidden && 'invisible',
        // 栏里 fixed 定位的东西（拖文件进来时盖的那一层）只盖这一栏
        split && 'contain-layout',
        !full && x > 1e-6 && 'border-l',
        !full && y > 1e-6 && 'border-t',
      )}
      // 点到哪一栏、焦点进了哪一栏，哪一栏就是当前栏。点的是这一栏弹出来的菜单也算（React 的事件顺着组件树冒上来）；
      // 焦点只认栏里面的：菜单开着时会把焦点拽回它自己身上，从菜单里往旁边拆了一栏，不能因为这一拽又跳回来
      onPointerDownCapture={() => focusPane(id)}
      onFocusCapture={(e) => e.currentTarget.contains(e.target) && focusPane(id)}
    >
      {/* 摆在页面前面：页头后面的兄弟刚挂上时有个进场动画（index.css），这一层不要 */}
      {drag && !hidden && <DropLayer pane={id} drag={drag} />}
      <PaneContext.Provider value={pane}>{view}</PaneContext.Provider>
    </section>
  )
})

function usePaneKeys(mobile: boolean) {
  const splitNew = useSplitNew()
  useEffect(() => {
    if (mobile) return
    const onKey = (e: KeyboardEvent) => {
      const act = paneKey(e)
      if (!act) return
      const splitting = act === 'split-right' || act === 'split-down'
      // 只有一栏时另外几个键没东西可管，照常交给页面（终端、输入框）
      if (!splitting && paneCount() < 2) return
      e.preventDefault()
      e.stopPropagation()
      // 按住不放只算一下；弹窗开着时不动布局
      if (e.repeat || document.querySelector('[role="dialog"], [role="alertdialog"]')) return
      if (splitting) {
        splitNew(act === 'split-right' ? 'right' : 'down')
        enterPane(paneFocus())
      } else if (act === 'close') {
        if (closePane()) enterPane(paneFocus())
      } else if (act === 'zoom') {
        toggleZoom()
      } else {
        const to = paneBeside(act.slice(6) as Side)
        if (to) enterPane(to)
      }
    }
    // 抢在页面里的东西前面：终端会把这些键吃掉
    window.addEventListener('keydown', onKey, true)
    return () => window.removeEventListener('keydown', onKey, true)
  }, [mobile, splitNew])
}

// ---- 两栏之间的线 ----

// 线本身是右边 / 下边那一栏的边框；这里是压在它上面的一条 8px 宽的把手：悬停、拖动时亮起来。
// 拖它只动两边的两栏，双击两边平分，聚焦后方向键微调。和右半屏那条线（components/side-panel.tsx）一个样子
function DividerHandle({ d, box }: { d: Divider; box: RefObject<HTMLDivElement | null> }) {
  const [dragging, setDragging] = useState(false)
  const row = d.dir === 'row'
  const at = (e: { clientX: number; clientY: number }) => {
    const r = box.current!.getBoundingClientRect()
    return row ? (e.clientX - r.left) / r.width : (e.clientY - r.top) / r.height
  }
  return (
    <div
      role="separator"
      aria-orientation={row ? 'vertical' : 'horizontal'}
      aria-label={row ? '拖动调整左右两栏的宽度' : '拖动调整上下两栏的高度'}
      aria-valuenow={Math.round(((d.at - d.from) / (d.to - d.from)) * 100)}
      aria-valuemin={0}
      aria-valuemax={100}
      tabIndex={0}
      data-dragging={dragging || undefined}
      style={row ? { left: pct(d.at), top: pct(d.rect.y), height: pct(d.rect.h) } : { top: pct(d.at), left: pct(d.rect.x), width: pct(d.rect.w) }}
      className={cn(
        'absolute z-20 touch-none outline-none after:absolute after:transition-colors hover:after:bg-ring/60 focus-visible:after:bg-ring data-dragging:after:bg-ring',
        row ? '-ml-1 w-2 cursor-col-resize after:inset-y-0 after:left-[3px] after:w-0.5' : '-mt-1 h-2 cursor-row-resize after:inset-x-0 after:top-[3px] after:h-0.5',
      )}
      onPointerDown={(e) => {
        if (e.button !== 0) return
        e.preventDefault() // 别顺手选中两边的字
        e.currentTarget.setPointerCapture(e.pointerId)
        setDragging(true)
      }}
      onPointerMove={(e) => dragging && dragDivider(d, at(e))}
      onLostPointerCapture={() => setDragging(false)}
      onDoubleClick={() => dragDivider(d, (d.from + d.to) / 2)}
      onKeyDown={(e) => {
        const step = e.key === (row ? 'ArrowLeft' : 'ArrowUp') ? -0.02 : e.key === (row ? 'ArrowRight' : 'ArrowDown') ? 0.02 : 0
        if (!step || e.ctrlKey || e.metaKey || e.altKey) return
        e.preventDefault()
        dragDivider(d, d.at + step)
      }}
    />
  )
}

// ---- 把一页拖进来 ----

// 能拖的：页面里指向本站页面的链接（侧栏里的对话、会话、终端，首页和项目页的列表），和分着栏时每一栏的页头。
// 拖到某一栏的一边就拆到那一侧，拖到中间就在那一栏里打开；落点跟着鼠标吸到那半边，松手前看得见会落在哪。
// 拖的那一页已经开在别的栏里，就是把那一栏挪过来（lib/panes.ts 的 dropInto）
const MIME = 'application/x-rcweb-route'
// hash 空着：从别的窗口拖进来的，松手才读得到是哪一页
type Drag = { hash: string; from?: string }

let dragNow: Drag | null = null
const dragSubs = new Set<() => void>()
function setDrag(d: Drag | null) {
  if (d === dragNow) return
  dragNow = d
  dragSubs.forEach((f) => f())
}
const useDrag = () =>
  useSyncExternalStore(
    (cb) => {
      dragSubs.add(cb)
      return () => dragSubs.delete(cb)
    },
    () => dragNow,
  )

// 拖页头时跟着鼠标走的那一小块：默认是整条页头的截图，太宽，挡着看落点
function dragChip(title: string) {
  const el = document.createElement('div')
  el.textContent = title
  el.className = 'fixed -top-96 left-0 max-w-64 truncate rounded-lg border bg-card px-3.5 py-2 text-sm font-medium text-card-foreground shadow-md'
  document.body.append(el)
  setTimeout(() => el.remove())
  return el
}

function useRouteDrags(mobile: boolean) {
  useEffect(() => {
    if (mobile) return
    let depth = 0
    const ours = (e: DragEvent) => !!e.dataTransfer?.types.includes(MIME)
    const start = (e: DragEvent) => {
      const t = e.target instanceof Element ? e.target : (e.target as Node | null)?.parentElement
      const dt = e.dataTransfer
      if (!t || !dt) return
      let d: Drag | undefined
      // 页头里的链接（「打开对话」那种按钮）拖的是链接指的那一页，不是这一栏
      const a = t.closest<HTMLAnchorElement>('a[href]')
      const handle = a ? null : t.closest<HTMLElement>('[data-pane-drag]')
      if (handle) {
        const from = handle.dataset.paneDrag!
        const hash = paneHash(from)
        if (hash) d = { hash, from }
        if (d) dt.setDragImage(dragChip(handle.querySelector('h1')?.textContent || '这一栏'), 14, 14)
      } else if (a && a.origin === location.origin && a.pathname === location.pathname && a.hash.startsWith('#/') && hostOf(a.hash) === HOST) {
        // 只认这台机器上的页面：别的机器上的对话点了是换机器，放不进这一台的分栏里
        d = { hash: a.hash }
      }
      if (!d) return
      dt.setData(MIME, d.hash)
      dt.effectAllowed = 'all'
      // 晚一拍再盖上落点那一层：在 dragstart 里就动页面，Chrome 会把这次拖动取消掉
      const next = d
      setTimeout(() => setDrag(next))
    }
    const end = () => {
      depth = 0
      setDrag(null)
    }
    // 别的窗口里拖过来的：进了这个窗口才知道，出去了就收
    const enter = (e: DragEvent) => {
      if (!ours(e)) return
      depth++
      if (!dragNow) setDrag({ hash: '' })
    }
    const leave = (e: DragEvent) => {
      if (!ours(e)) return
      depth = Math.max(0, depth - 1)
      if (!depth && dragNow && !dragNow.hash) setDrag(null)
    }
    document.addEventListener('dragstart', start, true)
    window.addEventListener('dragenter', enter)
    window.addEventListener('dragleave', leave)
    window.addEventListener('dragend', end)
    window.addEventListener('drop', end) // 冒泡阶段：落点那一层自己的 drop 先处理完
    return () => {
      document.removeEventListener('dragstart', start, true)
      window.removeEventListener('dragenter', enter)
      window.removeEventListener('dragleave', leave)
      window.removeEventListener('dragend', end)
      window.removeEventListener('drop', end)
      end()
    }
  }, [mobile])
}

// 离哪条边近（不到这一栏宽 / 高的 28%）就是哪一侧，都不近是中间
const EDGE = 0.28
function zoneAt(r: DOMRect, x: number, y: number): Zone {
  const fx = (x - r.left) / r.width
  const fy = (y - r.top) / r.height
  const near = ([['left', fx], ['right', 1 - fx], ['up', fy], ['down', 1 - fy]] as [Side, number][]).sort((a, b) => a[1] - b[1])[0]
  return near[1] < EDGE ? near[0] : 'center'
}

// 落点那一块占这一栏的哪半边（四周留 6px，两半之间也是 6px）
const HALF = 'calc(50% + 3px)'
const ZONES: Record<Zone, { inset: CSSProperties; icon: LucideIcon; open: string; move: string }> = {
  left: { inset: { top: 6, right: HALF, bottom: 6, left: 6 }, icon: PanelLeftIcon, open: '拆到左侧', move: '挪到左侧' },
  right: { inset: { top: 6, right: 6, bottom: 6, left: HALF }, icon: PanelRightIcon, open: '拆到右侧', move: '挪到右侧' },
  up: { inset: { top: 6, right: 6, bottom: HALF, left: 6 }, icon: PanelTopIcon, open: '拆到上方', move: '挪到上方' },
  down: { inset: { top: HALF, right: 6, bottom: 6, left: 6 }, icon: PanelBottomIcon, open: '拆到下方', move: '挪到下方' },
  center: { inset: { top: 6, right: 6, bottom: 6, left: 6 }, icon: AppWindowIcon, open: '在这一栏打开', move: '挪到这一栏' },
}

// 拖的那边许的是哪种放法，这里就报哪种（报了不许的，浏览器不让放）
function dropEffect(dt: DataTransfer): DataTransfer['dropEffect'] {
  const a = dt.effectAllowed.toLowerCase()
  return a === 'all' || a === 'uninitialized' || a.includes('move') ? 'move' : a.includes('link') ? 'link' : 'copy'
}

// 拖动时盖在一栏上的那一层：接住拖放（底下的终端、输入框不用管），画出落点
function DropLayer({ pane, drag }: { pane: string; drag: Drag }) {
  const [to, setTo] = useState<{ zone: Zone; moved: boolean }>()
  const [shown, setShown] = useState(false)
  const target = (e: ReactDragEvent<HTMLDivElement>) => dropTarget(pane, zoneAt(e.currentTarget.getBoundingClientRect(), e.clientX, e.clientY), drag.hash, drag.from)
  const z = to && ZONES[to.zone]
  return (
    <div
      className="absolute inset-0 z-30"
      onDragOver={(e) => {
        e.preventDefault()
        const t = target(e)
        e.dataTransfer.dropEffect = t ? dropEffect(e.dataTransfer) : 'none'
        setShown(!!t)
        if (t && (t.zone !== to?.zone || !!t.moved !== to.moved)) setTo({ zone: t.zone, moved: !!t.moved })
      }}
      onDragLeave={(e) => !e.currentTarget.contains(e.relatedTarget as Node | null) && setShown(false)}
      onDrop={(e) => {
        e.preventDefault()
        const t = target(e)
        const hash = drag.hash || e.dataTransfer.getData(MIME)
        setDrag(null)
        if (t && hash.startsWith('#/') && hostOf(hash) === HOST && dropInto(pane, t.zone, hash, drag.from)) enterPane(paneFocus())
      }}
      // 拖着的时候鼠标事件是不来的：没按着键的鼠标在上面动，就是早拖完了、这一层却没收（别的窗口拖进来又拖走，浏览器漏报），自己收掉
      onPointerMove={(e) => e.buttons === 0 && setDrag(null)}
    >
      {z && (
        <div
          aria-hidden
          style={z.inset}
          className={cn(
            'pointer-events-none absolute grid place-items-center rounded-xl border-2 border-primary/60 bg-primary/12 opacity-0 transition-[inset,opacity] duration-150 ease-out',
            shown && 'opacity-100',
          )}
        >
          <span className="flex items-center gap-2 rounded-full bg-primary px-4 py-2 text-sm font-medium whitespace-nowrap text-primary-foreground shadow-md">
            <z.icon className="size-4" />
            {to.moved ? z.move : z.open}
          </span>
        </div>
      )}
    </div>
  )
}
