import { useEffect, useRef, useState } from 'react'
import { CheckIcon, CopyIcon } from 'lucide-react'
import { toast } from 'sonner'
import { copyText } from '@/lib/clipboard'
import { cn } from '@/lib/utils'

// 消息下面的「复制」（components/transcript.tsx）：你说的话、Claude 回复的每一段，复制的是原文（Markdown 源码，不是渲染出来的样子）。
// 和旁边的「回退」一个样子：桌面上指到那条消息（外面的 group/msg）才显出来；手机上没有悬停，pinned 的那几个一直在，别的不出
// （每轮回复只留最后一段的，不然每句「我先看看」底下都挂一个）。点了换成绿勾「已复制」，过一会儿变回来
export function CopyButton({ text, pinned, className }: { text: string; pinned?: boolean; className?: string }) {
  const [done, setDone] = useState(false)
  const timer = useRef<number>(undefined)
  useEffect(() => () => window.clearTimeout(timer.current), [])
  function copy() {
    copyText(text)
      .then(() => {
        setDone(true)
        window.clearTimeout(timer.current)
        timer.current = window.setTimeout(() => setDone(false), 1500)
      })
      .catch(() => toast.error('没能复制：浏览器不让写剪贴板'))
  }
  return (
    <button
      type="button"
      onClick={copy}
      title={done ? '已复制到剪贴板' : '复制这一段的原文'}
      aria-label={done ? '已复制' : '复制'}
      className={cn(
        'flex h-7 items-center gap-1.5 rounded-md px-2 text-xs text-muted-foreground transition-[opacity,color,background-color] duration-150 outline-none',
        'hover:bg-muted hover:text-foreground focus-visible:text-foreground focus-visible:ring-2 focus-visible:ring-ring/50',
        done ? 'opacity-100' : 'opacity-0 group-hover/msg:opacity-100 focus-visible:opacity-100',
        pinned ? 'pointer-coarse:h-9 pointer-coarse:px-2.5 pointer-coarse:opacity-100' : 'pointer-coarse:hidden',
        className,
      )}
    >
      {done ? <CheckIcon className="size-3.5 text-(--rc-done)" strokeWidth={2.5} /> : <CopyIcon className="size-3.5" />}
      {done ? '已复制' : '复制'}
    </button>
  )
}
