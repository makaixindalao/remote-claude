import { useEffect, useState } from 'react'
import { TimerIcon } from 'lucide-react'
import { cn } from '@/lib/utils'

// 超时自动同意的倒计时（见 ../../../tui_dialog.go）。at 是服务器上的时刻，skew 是服务器的钟比这台设备快多少毫秒。
// 点「先别自动同意」这个请求就一直等着你；服务器收到以后 at 会变成 0
export function AutoApprove({ at, skew, what, onHold, className }: { at?: number; skew: number; what: string; onHold: () => void; className?: string }) {
  const [now, setNow] = useState(() => Date.now())
  const [held, setHeld] = useState(false)
  useEffect(() => {
    if (!at) return
    const t = setInterval(() => setNow(Date.now()), 500)
    return () => clearInterval(t)
  }, [at])
  if (!at || held) return null
  const left = Math.ceil((at - skew - now) / 1000)
  return (
    <div className={cn('flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-xs text-amber-700 dark:text-amber-300', className)}>
      <TimerIcon className="size-3.5 shrink-0" />
      <span className="tabular-nums">{left > 0 ? `${left} 秒后自动${what}` : `正在自动${what}…`}</span>
      <button
        type="button"
        className="rounded underline underline-offset-2 outline-none hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring pointer-coarse:py-1.5"
        onClick={() => {
          setHeld(true)
          onHold()
        }}
      >
        先别自动同意
      </button>
    </div>
  )
}
