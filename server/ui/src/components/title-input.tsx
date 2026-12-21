import { useEffect, useRef, useState } from 'react'
import { cn } from '@/lib/utils'

// 对话、项目的名称就地改：双击名称，或者「…」菜单里的「重命名」。回车、点到别处是保存，Esc 是取消。
// 对话的名称平时是 claude 自己起的（终端窗口上那个）；手动改了的优先，清空再保存就回到自动的（见 ../../../titles.go）。
// 项目的平时是目录名，清空就回到它（见 ../../../projects_manage.go）：给 project = 目录名

export function TitleInput({
  value,
  project,
  onSave,
  onClose,
  className,
}: {
  value: string
  project?: string
  onSave: (title: string) => void
  onClose: () => void
  className?: string
}) {
  const ref = useRef<HTMLInputElement>(null)
  useEffect(() => {
    ref.current?.focus()
    ref.current?.select()
  }, [])
  // 回车保存完输入框跟着消失，会再来一次失焦：只算一次
  const done = useRef(false)
  const finish = (save: boolean) => {
    if (done.current) return
    done.current = true
    const next = (ref.current?.value ?? '').trim().replace(/\s+/g, ' ')
    if (save && next !== value) onSave(next)
    onClose()
  }
  return (
    <input
      ref={ref}
      defaultValue={value}
      maxLength={80}
      placeholder={project ? `留空用目录名 ${project}` : '留空用自动起的名称'}
      aria-label={project ? '项目名称' : '对话名称'}
      enterKeyHint="done"
      className={cn('w-full min-w-0 rounded-md bg-background px-1.5 text-foreground ring-1 ring-ring outline-none placeholder:font-normal placeholder:text-muted-foreground', className)}
      // 外面可能是个链接（侧栏）：在输入框里点、选字都不算点链接
      onClick={(e) => e.preventDefault()}
      onDoubleClick={(e) => e.stopPropagation()}
      onKeyDown={(e) => {
        e.stopPropagation()
        // 输入法选字时的回车不算
        if (e.nativeEvent.isComposing || e.keyCode === 229) return
        if (e.key === 'Enter') {
          e.preventDefault()
          finish(true)
        } else if (e.key === 'Escape') {
          e.preventDefault()
          finish(false)
        }
      }}
      onBlur={() => finish(true)}
    />
  )
}

// 一处名称「正在改没有」。从菜单里点「重命名」时要等菜单关完再开始：
// 菜单关的时候会把焦点还给那个「…」按钮，输入框先出来的话一失焦就当成改完了
export function useRenaming() {
  const [editing, setEditing] = useState(false)
  const pending = useRef(false)
  return {
    editing,
    setEditing,
    // 菜单项的 onClick
    fromMenu: () => {
      pending.current = true
    },
    // DropdownMenuContent 的 onCloseAutoFocus
    onMenuClosed: (e: Event) => {
      if (!pending.current) return
      pending.current = false
      e.preventDefault()
      setEditing(true)
    },
  }
}
