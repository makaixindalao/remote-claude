import type { ReactNode } from 'react'
import { MonitorIcon } from 'lucide-react'
import { Separator } from '@/components/ui/separator'
import { SidebarTrigger } from '@/components/ui/sidebar'
import { PaneControls } from '@/components/pane-controls'
import { TitleInput } from '@/components/title-input'
import { HOST } from '@/lib/host'
import { usePane } from '@/lib/panes'
import { cn } from '@/lib/utils'

// 标题是对话、项目名称的页面（项目的带上 project = 目录名）：双击标题就地改名（见 components/title-input.tsx）。editing 放在外面，菜单里的「重命名」也能把它置上
export type Rename = { value: string; project?: string; editing: boolean; setEditing: (on: boolean) => void; onSave: (title: string) => void }

export function PageHeader({ title, subtitle, children, rename }: { title: ReactNode; subtitle?: ReactNode; children?: ReactNode; rename?: Rename }) {
  const editing = !!rename?.editing
  const pane = usePane()
  // 旁边还有别的栏看得见：标出哪一栏是当前栏，页头能拖
  const tiled = pane.split && !pane.solo
  // @container/header：右边那排按钮上的字、状态徽标看页头自己的宽度出不出来（@2xl/header: 这些），
  // 不看屏幕 —— 侧栏开着的窄窗口里屏幕够宽、页头却不够，照屏幕算标题会被挤没
  return (
    <header
      data-slot="page-header"
      // 分着栏（components/panes.tsx）的时候拖页头能把这一栏挪到别处；改名时让开，不然输入框里没法拖着选字
      draggable={tiled && !editing ? true : undefined}
      data-pane-drag={tiled && !editing ? pane.id : undefined}
      data-current={(tiled && pane.focused) || undefined}
      // 当前栏的页头底下压一道主题色的线（像选中的标签页），换栏时淡入淡出
      // 手机端留出顶部安全区（刘海 / 灵动岛 / 状态栏），避免左上角侧栏按钮过于靠上无法点击
      className="@container/header relative z-10 flex shrink-0 items-center gap-2 border-b bg-background pr-[max(0.75rem,env(safe-area-inset-right))] pl-[max(0.75rem,env(safe-area-inset-left))] max-sm:pt-[calc(env(safe-area-inset-top)+0.5rem)] max-sm:pb-2 sm:h-[calc(3.5rem+env(safe-area-inset-top))] sm:pt-[env(safe-area-inset-top)] after:pointer-events-none after:absolute after:inset-x-0 after:-bottom-px after:h-0.5 after:bg-primary after:opacity-0 after:transition-opacity after:duration-200 data-current:after:opacity-100 md:gap-2.5 md:px-5"
    >
      {/* 侧栏的开关只在最左上角那一栏的页头里 */}
      {pane.first && (
        <>
          <SidebarTrigger className="shrink-0 sm:-ml-1" />
          <Separator orientation="vertical" className="mr-1 data-[orientation=vertical]:h-4 max-sm:hidden" />
        </>
      )}
      {/* 看的是节点（lib/host.ts）：每一页都标着是哪台 —— 手机上侧栏收着，不然分不清这是哪台机器上的对话 */}
      {HOST && (
        <span className="flex max-w-28 shrink-0 items-center gap-1 rounded-md bg-muted px-2 py-1 text-xs font-medium text-muted-foreground" title={`这是 ${HOST} 上的`}>
          <MonitorIcon className="size-3.5 shrink-0" />
          <span className="truncate">{HOST}</span>
        </span>
      )}
      <div className="min-w-0 flex-1">
        {rename && editing ? (
          <TitleInput value={rename.value} project={rename.project} onSave={rename.onSave} onClose={() => rename.setEditing(false)} className="text-base leading-snug font-medium" />
        ) : (
          // 每页一个 h1，读屏软件按标题跳转时有落脚点
          <h1
            // 分着栏时不是当前栏的标题淡下去，一眼看得出键盘现在归哪一栏
            className={cn('truncate text-base leading-snug font-medium transition-colors', tiled && !pane.focused && 'text-muted-foreground')}
            onDoubleClick={rename && (() => rename.setEditing(true))}
            title={rename && '双击改名'}
          >
            {title}
          </h1>
        )}
        {subtitle && <div className="truncate text-xs text-muted-foreground">{subtitle}</div>}
      </div>
      {/* 手机上页头放不下：改名时右边那排按钮先让出位置。分栏里拖得很窄的那一栏也让：只留标题和关闭，拉宽、放大了再用 */}
      {children && (
        <div className={cn('flex shrink-0 items-center gap-1.5 sm:gap-2', editing && 'max-sm:hidden', pane.compact && '@max-[21rem]/header:hidden')}>{children}</div>
      )}
      <PaneControls />
    </header>
  )
}
