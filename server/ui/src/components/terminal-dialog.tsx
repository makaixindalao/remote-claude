import { useEffect, useRef, useState, type KeyboardEvent } from 'react'
import { Loader2Icon, SquareTerminalIcon } from 'lucide-react'
import { AutoApprove } from '@/components/auto-approve'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardFooter, CardHeader, CardTitle } from '@/components/ui/card'
import { agentLabel, type Agent } from '@/lib/agents'
import type { TuiDialog } from '@/lib/api'
import { cn } from '@/lib/utils'
import { usePane } from '@/lib/panes'

// 终端里弹着的选择列表（没挂 hooks 的 claude 要批准工具、终端里的提问、/model 这类列表），从窗格里认出来的
// （见 ../../../tui_dialog.go）。点哪一项 = 在终端里把光标挪过去回车；字是终端里的原话，不翻译。
// 权限确认可以超时自动同意：到点替你选 Yes

type Props = {
  dialog: TuiDialog
  skew: number
  agent?: Agent
  onChoose: (id: string, n: number) => boolean
  onHold: (id: string) => void
  onTerminal: () => void
}

export function TerminalDialogCard({ dialog: d, skew, agent = 'claude', onChoose, onHold, onTerminal }: Props) {
  const who = agentLabel[agent]
  // 点了第几项、正等终端那边收下；没选上（服务器会弹错误）或者过了几秒还在，就放开让人再点
  const [busy, setBusy] = useState(0)
  useEffect(() => {
    if (!busy) return
    const t = setTimeout(() => setBusy(0), 5000)
    return () => clearTimeout(t)
  }, [busy])
  const choose = (n: number) => {
    if (!busy && onChoose(d.id, n)) setBusy(n)
  }

  const root = useRef<HTMLDivElement>(null)
  const body = useRef<HTMLPreElement>(null)
  // 正文长的时候最要紧的在最后（警告、问句前面那几行）：先滚到底
  useEffect(() => {
    if (body.current) body.current.scrollTop = body.current.scrollHeight
  }, [d.id])
  // 出现时没在打字就把焦点拿过来，直接按数字选（和权限卡片一样）
  // 分着栏（lib/panes.ts）时只有当前栏里的卡片拿焦点，不是当前栏的等换过来再拿：不然旁边那一栏冒出一张卡片，这边正要打的字就按到它上面去了
  const { focused } = usePane()
  useEffect(() => {
    if (!focused) return
    const a = document.activeElement
    if (!a || a === document.body || (a instanceof HTMLTextAreaElement && !a.value)) root.current?.focus({ preventScroll: true })
  }, [d.id, focused])
  function onKeyDown(e: KeyboardEvent<HTMLDivElement>) {
    if (busy || e.metaKey || e.ctrlKey || e.altKey) return
    const o = d.options.find((o) => String(o.n) === e.key)
    if (o) {
      e.preventDefault()
      choose(o.n)
    }
  }

  return (
    <Card ref={root} tabIndex={-1} onKeyDown={onKeyDown} size="sm" className="border-amber-500/40 ring-amber-500/20 outline-none focus-visible:ring-2">
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-sm">
          <SquareTerminalIcon className="size-4 shrink-0 text-amber-600 dark:text-amber-400" />
          <span className="min-w-0 break-words">{d.title || `${who} 在终端里等你选`}</span>
        </CardTitle>
        <CardDescription>终端里弹着的选择。在这里点和到终端里选是一回事。</CardDescription>
      </CardHeader>
      <CardContent className="space-y-2.5">
        {d.body && (
          <pre ref={body} className="max-h-[30dvh] overflow-y-auto rounded-lg bg-muted/60 p-3 font-mono text-xs break-words whitespace-pre-wrap">
            {d.body}
          </pre>
        )}
        {d.question && <p className="text-sm font-medium">{d.question}</p>}
        <div className="flex flex-col gap-2">
          {d.options.map((o, i) => (
            <Button
              key={o.n}
              // 权限确认里「同意」那一项是主按钮；别的列表里标出终端光标现在停在哪
              variant={d.approve === o.n ? 'default' : 'outline'}
              size="sm"
              disabled={!!busy}
              onClick={() => choose(o.n)}
              className={cn('h-auto min-h-9 justify-start gap-2.5 py-2 text-left whitespace-normal pointer-coarse:h-auto pointer-coarse:min-h-11', !d.approve && i === d.cursor && 'border-primary/60')}
            >
              {busy === o.n ? (
                <Loader2Icon className="size-3.5 shrink-0 animate-spin" />
              ) : (
                <kbd className="shrink-0 rounded border border-current/25 px-1 font-mono text-3xs leading-4 opacity-70">{o.n}</kbd>
              )}
              <span className="min-w-0">
                <span className="break-words">{o.label}</span>
                {o.desc && <span className="block text-xs font-normal break-words opacity-75">{o.desc}</span>}
              </span>
            </Button>
          ))}
        </div>
      </CardContent>
      <CardFooter className="flex-wrap items-center gap-x-3 gap-y-1.5">
        <AutoApprove
          at={d.autoAt}
          skew={skew}
          what={`选「${d.options.find((o) => o.n === d.approve)?.label ?? 'Yes'}」`}
          onHold={() => {
            onHold(d.id)
            root.current?.focus({ preventScroll: true }) // 那个按钮点完就没了，焦点留在卡片上，接着能按数字选
          }}
        />
        <Button variant="link" size="sm" className="ml-auto h-auto px-1 py-0 text-xs text-muted-foreground pointer-coarse:h-auto pointer-coarse:py-1.5" onClick={onTerminal}>
          <SquareTerminalIcon className="size-3.5" /> 去终端处理
        </Button>
      </CardFooter>
    </Card>
  )
}
