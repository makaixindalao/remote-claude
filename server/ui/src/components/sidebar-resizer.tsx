import { useRef, useState, type ComponentProps, type CSSProperties } from 'react'
import { SidebarProvider, useSidebar } from '@/components/ui/sidebar'
import { setView, SIDEBAR_DEFAULT, SIDEBAR_MAX, SIDEBAR_MIN, useView } from '@/lib/view'

// 侧栏的宽度能拖：右边那条线是把手，和右半屏、两栏之间那两条线一个样子、一个用法
// （components/side-panel.tsx、components/panes.tsx）—— 悬停、拖动时亮起来，双击回到默认宽度，聚焦后 ←/→ 微调。
// 宽度按 px 记在这个浏览器里（lib/view.ts）。窗口窄的时候侧栏自己让一让，右边的页面至少留 MAIN_MIN；
// 记着的那个数不动，窗口拉宽了又回来。手机上侧栏是抽屉，宽度固定，没有这条线

const MAIN_MIN = 480
const STEP = 16

// 这个窗口里侧栏最宽能到多少
const room = () => Math.max(SIDEBAR_MIN, Math.min(SIDEBAR_MAX, window.innerWidth - MAIN_MIN))
const clamp = (w: number) => Math.round(Math.min(room(), Math.max(SIDEBAR_MIN, w)))
// 写进 --sidebar-width 的值：记着的宽度，窗口窄了由 CSS 自己收
const widthVar = (w: number) => `min(${w}px, max(${SIDEBAR_MIN}px, 100vw - ${MAIN_MIN}px))`

// 套在最外面的那一层：把记着的宽度交给侧栏（components/ui/sidebar.tsx 里各处都照 --sidebar-width 排）
export function ResizableSidebarProvider({ style, ...props }: ComponentProps<typeof SidebarProvider>) {
  const { sidebarWidth } = useView()
  return <SidebarProvider style={{ '--sidebar-width': widthVar(sidebarWidth), ...style } as CSSProperties} {...props} />
}

// 侧栏右边那条能拖的线，放在 <Sidebar> 里当孩子。
// 拖的时候直接改最外层的 --sidebar-width，不走 React：一帧一帧地重渲染整页跟不上手；松手才记下来。
// 那期间最外层标着 data-resizing，侧栏开合的那段过渡先停掉（ui/sidebar.tsx），不然宽度追着鼠标慢半拍
export function SidebarResizer() {
  const { isMobile, state } = useSidebar()
  const { sidebarWidth } = useView()
  // 拖动中的宽度（只为读屏软件报数、让线一直亮着）
  const [drag, setDrag] = useState<number>()
  // grab：按下去的那一点离侧栏右边多远 —— 边跟着鼠标走，不先跳一下；from：按下时的宽度；
  // w：拖到了多宽，没动过就是空的（只点一下不改宽度）
  const live = useRef<{ grab: number; from: number; w?: number }>(undefined)

  // 收起来的侧栏整个挪到屏幕外面去了，线不留在屏幕边上，也不占一个 Tab 停靠点
  if (isMobile || state === 'collapsed') return null

  const wrapper = (el: HTMLElement) => el.closest<HTMLElement>('[data-slot="sidebar-wrapper"]')

  const end = (el: HTMLElement) => {
    const w = live.current?.w
    live.current = undefined
    setDrag(undefined)
    wrapper(el)?.removeAttribute('data-resizing')
    if (w !== undefined) setView({ sidebarWidth: w })
  }

  return (
    <div
      role="separator"
      aria-orientation="vertical"
      aria-label="拖动调整侧栏宽度"
      aria-valuenow={drag ?? sidebarWidth}
      aria-valuemin={SIDEBAR_MIN}
      aria-valuemax={SIDEBAR_MAX}
      tabIndex={0}
      data-dragging={drag !== undefined || undefined}
      // 8px 宽的把手压在侧栏的右边框上，里面那条 2px 的线正好盖住边框；触屏上能按的范围再往两边撑一点
      className="absolute inset-y-0 -right-1 z-20 w-2 cursor-col-resize touch-none outline-none after:absolute after:inset-y-0 after:left-[3px] after:w-0.5 after:transition-colors hover:after:bg-ring/60 focus-visible:after:bg-ring data-dragging:after:bg-ring pointer-coarse:before:absolute pointer-coarse:before:inset-y-0 pointer-coarse:before:-inset-x-2"
      onPointerDown={(e) => {
        if (e.button !== 0) return
        e.preventDefault() // 别顺手选中两边的字
        const el = e.currentTarget
        const edge = el.closest('[data-slot="sidebar-container"]')?.getBoundingClientRect().right
        if (edge === undefined) return
        el.setPointerCapture(e.pointerId)
        live.current = { grab: e.clientX - edge, from: Math.round(edge) }
        wrapper(el)?.setAttribute('data-resizing', '')
        setDrag(live.current.from)
      }}
      onPointerMove={(e) => {
        const at = live.current
        if (!at) return
        const w = clamp(e.clientX - at.grab)
        if (w === (at.w ?? at.from)) return
        at.w = w
        wrapper(e.currentTarget)?.style.setProperty('--sidebar-width', widthVar(w))
        setDrag(w)
      }}
      onLostPointerCapture={(e) => end(e.currentTarget)}
      onDoubleClick={() => setView({ sidebarWidth: SIDEBAR_DEFAULT })}
      onKeyDown={(e) => {
        const d = e.key === 'ArrowLeft' ? -STEP : e.key === 'ArrowRight' ? STEP : 0
        if (!d || e.ctrlKey || e.metaKey || e.altKey) return
        e.preventDefault()
        // 从眼前看到的宽度起算：窗口窄、侧栏被收过的时候，按一下也得看得见变化
        setView({ sidebarWidth: clamp(Math.min(sidebarWidth, room()) + d) })
      }}
    />
  )
}
