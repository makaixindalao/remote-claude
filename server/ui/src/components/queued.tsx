import { ClockIcon, Loader2Icon, PaperclipIcon } from 'lucide-react'
import type { QueuedMsg } from '@/lib/api'
import { splitAttachments } from '@/lib/attachments'

// 发了还没进记录的消息，接在对话最下面（../../../queue.go）：
//   发送中 —— rcweb 还在往终端里打字
//   排队中 —— 终端收下了，Claude 做完手上这一步（下一次工具调用回来，或者这一轮说完）就看到
// 进了记录就是普通的气泡；插进一轮中间的，气泡下面标「中途送达」（transcript.tsx）
export function QueuedMessages({ items }: { items: QueuedMsg[] }) {
  if (items.length === 0) return null
  return (
    <div className="flex flex-col items-end gap-2" role="status" aria-live="polite">
      {items.map((m) => {
        const att = splitAttachments(m.text)
        const text = (att ? att.text : m.text).trim()
        const files = m.files || att?.files.length || 0
        return (
          <div key={m.id} className="flex max-w-[85%] animate-in flex-col items-end gap-1 duration-200 fade-in">
            <div className="rounded-2xl rounded-br-md border border-dashed border-foreground/20 px-3.5 py-2 text-sm text-foreground/70">
              {text && <p className="line-clamp-6 whitespace-pre-wrap break-words">{text}</p>}
              {files > 0 && (
                <p className="mt-0.5 flex items-center gap-1 text-xs text-muted-foreground">
                  <PaperclipIcon className="size-3" />
                  {files} 个附件
                </p>
              )}
            </div>
            {m.state === 'sending' ? (
              <span className="flex items-center gap-1 text-[11px] text-muted-foreground">
                <Loader2Icon className="size-3 animate-spin" />
                发送中
              </span>
            ) : (
              <span className="flex items-center gap-1 text-[11px] text-muted-foreground">
                <ClockIcon className="size-3 text-(--rc-waiting)" />
                <span className="text-(--rc-waiting)">排队中</span>· 做完手上这一步就会看到
              </span>
            )}
          </div>
        )
      })}
    </div>
  )
}
