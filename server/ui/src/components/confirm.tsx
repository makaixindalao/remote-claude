import { useEffect, useRef, useState, type ReactNode } from 'react'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog'

// 自己画的确认框，代替浏览器的 confirm()：`if (!(await confirm({...}))) return`。
// 只给收不回来的事用（删除、关掉还在跑的东西）；能撤销的直接做，在提示条上给「撤销」。
// 回车 = 确认，Esc / 点框外面 = 取消，和浏览器那个一样
export type ConfirmOptions = {
  title: string
  subject?: string // 动的是哪个（对话名、终端名）：单独一行，长了截断
  description?: ReactNode // 后果，一两句
  action: string // 按钮上写动作本身：删除 / 结束对话
  destructive?: boolean
}

type Request = ConfirmOptions & { resolve: (ok: boolean) => void }

// <ConfirmHost /> 挂上以后换成它的；没挂着时当没同意
let present = (r: Request) => r.resolve(false)

export function confirm(options: ConfirmOptions) {
  return new Promise<boolean>((resolve) => present({ ...options, resolve }))
}

export function ConfirmHost() {
  // 关上以后内容留着：退场动画里还要画
  const [shown, setShown] = useState<ConfirmOptions>()
  const [open, setOpen] = useState(false)
  const pending = useRef<Request | undefined>(undefined)
  const action = useRef<HTMLButtonElement>(null)

  const settle = (ok: boolean) => {
    pending.current?.resolve(ok)
    pending.current = undefined
    setOpen(false)
  }

  useEffect(() => {
    present = (r) => {
      pending.current?.resolve(false) // 上一个还没答就又来一个：上一个算取消
      pending.current = r
      setShown(r)
      setOpen(true)
    }
    return () => {
      present = (r) => r.resolve(false)
      pending.current?.resolve(false)
    }
  }, [])

  return (
    <AlertDialog open={open} onOpenChange={(o) => !o && settle(false)}>
      <AlertDialogContent
        overlay={{ onClick: () => settle(false) }}
        onOpenAutoFocus={(e) => {
          e.preventDefault()
          action.current?.focus({ preventScroll: true })
        }}
      >
        <AlertDialogHeader>
          <AlertDialogTitle>{shown?.title}</AlertDialogTitle>
          {shown?.subject && (
            // 截断放在里面那层：放在带内边距的这层上，第三行会从内边距里露出半截
            <div className="rounded-lg bg-muted px-3 py-2">
              <p className="line-clamp-2 break-words">{shown.subject}</p>
            </div>
          )}
          {shown?.description && <AlertDialogDescription className="break-words">{shown.description}</AlertDialogDescription>}
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>取消</AlertDialogCancel>
          <AlertDialogAction
            ref={action}
            className={shown?.destructive ? 'bg-destructive text-primary-foreground hover:bg-destructive/85 focus-visible:border-destructive focus-visible:ring-destructive/30' : undefined}
            onClick={() => settle(true)}
            // 从菜单里按着回车选过来的：按键还在连发，别顺手把这里也确认了
            onKeyDown={(e) => e.repeat && e.preventDefault()}
          >
            {shown?.action}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  )
}
