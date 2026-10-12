import { useRef, useState, type CSSProperties, type ReactNode } from 'react'
import { DiffPanel } from '@/components/diff-panel'
import { FileViewer } from '@/components/file-viewer'
import { SideTerminal } from '@/components/side-terminal'
import { usePanel } from '@/lib/file-panel'
import { usePane } from '@/lib/panes'
import { cn } from '@/lib/utils'
import { PANEL_MAX, PANEL_MIN, setView, useView } from '@/lib/view'

// 会话记录页的右半屏：点了文件名就看文件、点了改动卡片就看 diff，否则开着终端开关就是终端。手机上占满整屏
export function SidePanel({ cwd, project }: { cwd?: string; project: string }) {
  const panel = usePanel()
  const view = useView()
  // 分栏里窄的那一栏（lib/panes.ts）不开右侧终端：那个开关是全局记住的，窄栏里它一占满，每一栏的对话就都看不见了
  const { compact } = usePane()
  if (panel) {
    return (
      <PanelFrame>
        {panel.kind === 'file' ? (
          <FileViewer key={panel.path} path={panel.path} line={panel.line} cwd={cwd} project={project} />
        ) : (
          <DiffPanel key={panel.seq} target={panel} cwd={cwd} project={project} />
        )}
      </PanelFrame>
    )
  }
  if (view.terminal && cwd && !compact) {
    return (
      <PanelFrame>
        <SideTerminal cwd={cwd} project={project} />
      </PanelFrame>
    )
  }
  return null
}

const clamp = (f: number) => Math.min(PANEL_MAX, Math.max(PANEL_MIN, f))

// 右半屏的框。宽屏上左边那条线能拖（双击回到一半，聚焦后左右方向键微调），宽度按占整行的比例记住，
// 窗口变宽变窄跟着走；两边各留个底（右边 16rem、左边 20rem）。里面的终端自己盯着尺寸重排、再告诉 tmux
function PanelFrame({ children }: { children: ReactNode }) {
  const { panelWidth } = useView()
  // 分栏里窄的那一栏（lib/panes.ts）和手机上一样：占满，不和记录并排
  const { compact } = usePane()
  const [drag, setDrag] = useState<number>()
  const live = useRef<number>(undefined) // 拖动中的最新值：pointerup 时 state 可能还没跟上最后一次 move
  const ref = useRef<HTMLDivElement>(null)
  const width = drag ?? panelWidth

  const move = (x: number) => {
    const row = ref.current!.parentElement!.getBoundingClientRect()
    live.current = clamp((row.right - x) / row.width)
    setDrag(live.current)
  }
  const end = () => {
    if (live.current !== undefined) setView({ panelWidth: live.current })
    live.current = undefined
    setDrag(undefined)
  }

  return (
    <div
      ref={ref}
      style={{ '--panel-w': `${width * 100}%` } as CSSProperties}
      className={cn('relative flex min-h-0 w-full shrink-0 flex-col', !compact && 'border-l md:w-[clamp(16rem,var(--panel-w),100%_-_20rem)]')}
    >
      <div
        role="separator"
        aria-orientation="vertical"
        aria-label="拖动调整右侧面板宽度"
        aria-valuenow={Math.round(width * 100)}
        aria-valuemin={PANEL_MIN * 100}
        aria-valuemax={PANEL_MAX * 100}
        tabIndex={0}
        data-dragging={drag !== undefined || undefined}
        className={cn(
          'absolute inset-y-0 -left-0.5 z-20 hidden w-2 cursor-col-resize touch-none outline-none after:absolute after:inset-y-0 after:left-0 after:w-0.5 after:transition-colors hover:after:bg-ring/60 focus-visible:after:bg-ring data-dragging:after:bg-ring',
          !compact && 'md:block',
        )}
        onPointerDown={(e) => {
          if (e.button !== 0) return
          e.preventDefault() // 别顺手选中两边的字
          e.currentTarget.setPointerCapture(e.pointerId)
          move(e.clientX)
        }}
        onPointerMove={(e) => live.current !== undefined && move(e.clientX)}
        onLostPointerCapture={end}
        onDoubleClick={() => setView({ panelWidth: 0.5 })}
        onKeyDown={(e) => {
          const d = e.key === 'ArrowLeft' ? 0.02 : e.key === 'ArrowRight' ? -0.02 : 0
          if (!d) return
          e.preventDefault()
          setView({ panelWidth: clamp(panelWidth + d) })
        }}
      />
      {children}
    </div>
  )
}

// 页面据此决定手机上要不要把记录先藏起来
export function useSidePanelOpen(hasCwd: boolean) {
  const panel = usePanel()
  const view = useView()
  const { compact } = usePane()
  return !!panel || (view.terminal && hasCwd && !compact)
}
