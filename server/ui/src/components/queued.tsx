import { useEffect, useState } from 'react'
import { ClockIcon, FastForwardIcon, Loader2Icon, PaperclipIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import type { QueuedMsg } from '@/lib/api'
import { splitAttachments } from '@/lib/attachments'
import { isMac } from '@/lib/format'

// 发了还没进记录的消息，接在对话最下面（../../../queue.go）：
//   发送中 —— rcweb 还在往终端里打字
//   排队中 —— 终端收下了，Claude 做完手上这一步（下一次工具调用回来，或者这一轮说完）就看到
// 进了记录就是普通的气泡；插进一轮中间的，气泡下面标「中途送达」（transcript.tsx）
// 排着队时下面有个「立即发送」（TUI 里排着的消息下面那行 ctrl+enter to send now）：不等这一步做完，现在就送过去。
// 点中断也会把排着的马上发出去（和 TUI 的 Esc 一样），见 chat.go 的 interrupt
export function QueuedMessages({ items, onSendNow }: { items: QueuedMsg[]; onSendNow?: () => void }) {
  const waiting = items.filter((m) => m.state === 'queued')
  const key = waiting.map((m) => m.id).join()
  // 点的时候排着的是哪几条：它们送过去了（这一串变了）就不再转圈；终端那边没反应的话过一会儿也放开
  const [fired, setFired] = useState('')
  useEffect(() => {
    if (!fired) return
    const t = setTimeout(() => setFired(''), 6000)
    return () => clearTimeout(t)
  }, [fired])
  if (items.length === 0) return null
  const firing = fired !== '' && fired === key
  return (
    <div className="flex flex-col items-end gap-2" role="status" aria-live="polite">
      {items.map((m) => {
        const att = splitAttachments(m.text)
        const text = (att ? att.text : m.text).trim()
        const files = m.files || att?.files.length || 0
        return (
          <div key={m.id} className="flex max-w-[85%] animate-in flex-col items-end gap-1 duration-200 fade-in">
            <div className="rounded-2xl rounded-br-md border border-dashed border-foreground/20 px-4 py-2.5 text-sm text-foreground/70">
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
      {onSendNow && waiting.length > 0 && (
        <Button
          variant="outline"
          size="sm"
          disabled={firing}
          onClick={() => {
            setFired(key)
            onSendNow()
          }}
          aria-keyshortcuts="Control+Enter"
          title="不等 Claude 做完手上这一步，排着的现在就交给它（终端里的 Ctrl+Enter）"
          className="animate-in duration-200 fade-in"
        >
          {firing ? <Loader2Icon className="animate-spin" /> : <FastForwardIcon className="text-(--rc-waiting)" />}
          立即发送
          <kbd className="ml-0.5 hidden rounded border border-current/25 px-1 font-mono text-3xs leading-4 opacity-70 pointer-fine:inline">
            {isMac() ? '⌘↩' : 'Ctrl+Enter'}
          </kbd>
        </Button>
      )}
    </div>
  )
}
