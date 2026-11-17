import { useEffect, useState } from 'react'
import { GaugeIcon, Loader2Icon, ServerCrashIcon, UnplugIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import type { RetryInfo } from '@/lib/api'

// 多久：一分钟以内说秒，往上说几分几秒（Claude 最长的一次要等 8 分多，Codex 10 分钟）
function span(secs: number) {
  if (secs < 60) return `${secs} 秒`
  const s = secs % 60
  return s ? `${Math.floor(secs / 60)} 分 ${s} 秒` : `${Math.floor(secs / 60)} 分钟`
}

// 这一轮半路停了（回复到一半连接断了、模型满载……），正等着自动重试（见 ../../../auto_retry.go）。retry.at 是服务器上的时刻，skew 是服务器的钟比这台设备
// 快多少毫秒；没有 at = 那句「继续」正在往终端里发。用的时候拿 attempt 当 key：换了一次，点过的按钮才重新能点
export function AutoRetry({ retry, skew, onNow, onCancel }: { retry: RetryInfo; skew: number; onNow: () => boolean; onCancel: () => boolean }) {
  const [now, setNow] = useState(() => Date.now())
  const [asked, setAsked] = useState<'now' | 'cancel' | null>(null) // 点过了，等服务器那边变
  useEffect(() => {
    if (!retry.at) return
    const t = setInterval(() => setNow(Date.now()), 500)
    return () => clearInterval(t)
  }, [retry.at])
  // 对表有几毫秒到几十毫秒的误差，刚排上的那一下会多算出一秒（等 8 秒的显示成 9）：让出 300ms
  const left = retry.at ? Math.ceil((retry.at - skew - now - 300) / 1000) : 0
  const sending = left <= 0 || asked === 'now'
  const what = retry.what ?? '连接断了'
  const Icon = what === '模型满载' ? GaugeIcon : what === '服务端出错' ? ServerCrashIcon : UnplugIcon
  return (
    <div
      role="group"
      aria-label={`${what}，等着自动重试`}
      className="flex animate-in flex-wrap items-center gap-x-4 gap-y-3 rounded-xl border border-amber-500/30 bg-amber-500/10 px-4 py-3 text-sm text-amber-800 duration-300 fade-in-0 dark:text-amber-200"
    >
      <div className="flex min-w-0 flex-1 basis-64 items-start gap-3">
        {sending ? <Loader2Icon className="mt-0.5 size-4 shrink-0 animate-spin" /> : <Icon className="mt-0.5 size-4 shrink-0" />}
        <div className="min-w-0 space-y-1">
          <p className="font-medium tabular-nums">{sending ? `${what}，正在重试…` : `${what}，${span(left)}后自动重试`}</p>
          <p className="text-xs text-amber-800/80 tabular-nums dark:text-amber-200/80">
            第 {retry.attempt} 次，最多试 {retry.max} 次
          </p>
        </div>
      </div>
      {!sending && (
        <div className="ml-auto flex shrink-0 items-center gap-2">
          <Button size="sm" variant="ghost" className="hover:bg-amber-500/15 hover:text-current dark:hover:bg-amber-500/15" disabled={!!asked} onClick={() => onCancel() && setAsked('cancel')}>
            取消
          </Button>
          <Button size="sm" variant="outline" className="bg-background text-foreground" disabled={!!asked} onClick={() => onNow() && setAsked('now')}>
            现在重试
          </Button>
        </div>
      )}
    </div>
  )
}
