import { MoonIcon } from 'lucide-react'
import type { AgentStatus } from '@/lib/api'
import { statusLabel } from '@/components/state-dot'
import { statusText } from '@/lib/palette'
import { cn } from '@/lib/utils'

// 休眠着的对话（../../../chat_sleep.go）：停着太久没人用，进程先结束了把内存放出来，对话照样留着，发消息时自动接上。
// 标记是一弯月亮，跟在名称后面（和 codex / grok 的标签一个位置）：状态点照旧说它是空闲、已完成还是出错

export const asleepHint = '休眠中：停着太久没人用，进程先结束了，省下内存。发消息、打开终端时自动接上（要几秒）'

export function AsleepMark({ className }: { className?: string }) {
  return (
    <span role="img" aria-label="休眠中" title={asleepHint} className={cn('inline-flex shrink-0 text-(--rc-asleep)', className)}>
      <MoonIcon className="size-3.5" />
    </span>
  )
}

// 状态那几个字：睡着的空闲对话写「休眠中」，别的（已完成、出错）照常写，睡着的事交给月亮
export function chatStatus(status: AgentStatus, asleep?: number) {
  if (asleep && status === 'idle') return { label: '休眠中', className: 'text-(--rc-asleep)' }
  return { label: statusLabel[status], className: statusText[status] }
}
