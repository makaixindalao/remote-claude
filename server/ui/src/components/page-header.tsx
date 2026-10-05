import type { ReactNode } from 'react'
import { Separator } from '@/components/ui/separator'
import { SidebarTrigger } from '@/components/ui/sidebar'
import { TitleInput } from '@/components/title-input'
import { cn } from '@/lib/utils'

// 标题是对话名称的页面：双击标题就地改名（见 components/title-input.tsx）。editing 放在外面，菜单里的「重命名」也能把它置上
export type Rename = { value: string; editing: boolean; setEditing: (on: boolean) => void; onSave: (title: string) => void }

export function PageHeader({ title, subtitle, children, rename }: { title: ReactNode; subtitle?: ReactNode; children?: ReactNode; rename?: Rename }) {
  const editing = !!rename?.editing
  return (
    <header className="flex h-13 shrink-0 items-center gap-2 border-b px-3">
      <SidebarTrigger className="-ml-1" />
      <Separator orientation="vertical" className="mr-1 data-[orientation=vertical]:h-4" />
      <div className="min-w-0 flex-1">
        {rename && editing ? (
          <TitleInput value={rename.value} onSave={rename.onSave} onClose={() => rename.setEditing(false)} className="text-sm font-medium" />
        ) : (
          // 每页一个 h1，读屏软件按标题跳转时有落脚点
          <h1 className="truncate text-sm font-medium" onDoubleClick={rename && (() => rename.setEditing(true))} title={rename && '双击改名'}>
            {title}
          </h1>
        )}
        {subtitle && <div className="truncate text-xs text-muted-foreground">{subtitle}</div>}
      </div>
      {/* 手机上页头放不下：改名时右边那排按钮先让出位置 */}
      {children && <div className={cn('flex shrink-0 items-center gap-1.5', editing && 'max-sm:hidden')}>{children}</div>}
    </header>
  )
}
