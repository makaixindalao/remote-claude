import { useEffect, useLayoutEffect, useRef, useState, type CSSProperties } from 'react'
import { CheckIcon, Loader2Icon, SettingsIcon, ZapIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { quickLabel, useQuickCommands, type QuickCommand } from '@/lib/quick-commands'
import { href } from '@/lib/route'
import { cn } from '@/lib/utils'

// 输入框上方常驻的一排快捷命令：每格写着缩写，点一下就把那条命令发出去（不经过输入框，打了一半的字不动）。
// 完整的命令指上去看得到；右边的齿轮去设置页增删改（views/settings-quick.tsx）。一条都没有时这一排不显示。
// 放不下就横着滑，不换行：这一排的高度不变，输入框不会被顶来顶去

const SENT_MS = 1400 // 发出去以后那一格打个勾停这么久：告诉你点到了，也挡住手快连点两下

type Mark = { i: number; what: 'busy' | 'sent' }

export function QuickBar({ disabled, onRun }: { disabled?: boolean; onRun: (command: string) => boolean | Promise<boolean> }) {
  const commands = useQuickCommands()?.commands
  const [mark, setMark] = useState<Mark>()
  const timer = useRef(0)
  useEffect(() => () => clearTimeout(timer.current), [])
  const [scroller, fade] = useEdgeFade(commands)

  if (!commands?.length) return null

  async function run(i: number, c: QuickCommand) {
    // 正在发的时候都等一等；刚发出去打着勾的那一格不接着发第二遍，别的格照常能点
    if (disabled || mark?.what === 'busy' || mark?.i === i) return
    clearTimeout(timer.current)
    setMark({ i, what: 'busy' })
    let ok = false
    try {
      ok = await onRun(c.command)
    } finally {
      setMark(ok ? { i, what: 'sent' } : undefined)
      if (ok) timer.current = window.setTimeout(() => setMark(undefined), SENT_MS)
    }
  }

  return (
    <div className="mb-2.5 flex items-center gap-2 pl-1">
      <ZapIcon aria-hidden className="size-4 shrink-0 fill-primary/15 text-primary" />
      {/* 留一圈内边距：横向能滚的盒子会把焦点环裁掉 */}
      <div ref={scroller} role="group" aria-label="快捷命令" className="-m-1 flex min-w-0 flex-1 items-center gap-1.5 overflow-x-auto p-1 [scrollbar-width:none]" style={fade}>
        {commands.map((c, i) => (
          <Chip key={`${i}:${c.command}`} c={c} mark={mark?.i === i ? mark.what : undefined} disabled={disabled || (mark?.what === 'busy' && mark.i !== i)} onRun={() => run(i, c)} />
        ))}
      </div>
      <Tooltip>
        <TooltipTrigger asChild>
          <Button asChild size="icon-sm" variant="ghost" className="shrink-0 text-muted-foreground">
            <a href={href.settings('quick')} aria-label="管理快捷命令">
              <SettingsIcon />
            </a>
          </Button>
        </TooltipTrigger>
        <TooltipContent side="top">管理快捷命令</TooltipContent>
      </Tooltip>
    </div>
  )
}

function Chip({ c, mark, disabled, onRun }: { c: QuickCommand; mark?: Mark['what']; disabled?: boolean; onRun: () => void }) {
  const text = quickLabel(c)
  const chip = (
    <button
      type="button"
      disabled={disabled}
      onMouseDown={(e) => e.preventDefault()} // 别抢走输入框的焦点
      onClick={onRun}
      aria-label={text === c.command ? `发送 ${c.command}` : `${text}：发送 ${c.command}`}
      aria-busy={mark === 'busy' || undefined}
      className={cn(
        'relative inline-flex h-8 max-w-44 shrink-0 items-center rounded-full border bg-card px-3.5 text-sm text-foreground/85 transition-colors outline-none select-none pointer-coarse:h-9',
        'hover:border-primary/45 hover:bg-primary/6 hover:text-foreground focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50 active:translate-y-px',
        'disabled:pointer-events-none disabled:opacity-50',
        mark && 'pointer-events-none',
        mark === 'sent' && 'border-primary/45 bg-primary/8 text-primary',
      )}
    >
      {/* 字留着占位置，勾和转圈盖在上面：这一格的宽度不跳 */}
      <span className={cn('truncate', mark && 'opacity-0')}>{text}</span>
      {mark && (
        <span className="absolute inset-0 grid place-items-center">
          {mark === 'busy' ? <Loader2Icon className="size-4 animate-spin" /> : <CheckIcon className="size-4 animate-in duration-200 zoom-in-50 fade-in-0 motion-reduce:animate-none" />}
        </span>
      )}
    </button>
  )
  // 没写缩写的那格上已经是完整的命令了，不用再提示一遍
  if (text === c.command) return chip
  return (
    <Tooltip>
      <TooltipTrigger asChild>{chip}</TooltipTrigger>
      <TooltipContent side="top" className="font-mono">
        {c.command}
      </TooltipContent>
    </Tooltip>
  )
}

// 横着滑的那一排：哪一头还有没露出来的，就把哪一头淡出去（没有就不动，不然贴边的那格平白缺一块）
function useEdgeFade(dep: unknown) {
  const ref = useRef<HTMLDivElement>(null)
  const [edge, setEdge] = useState({ start: false, end: false })
  useLayoutEffect(() => {
    const el = ref.current
    if (!el) return
    const check = () => {
      const start = el.scrollLeft > 1
      const end = el.scrollLeft + el.clientWidth < el.scrollWidth - 1
      setEdge((e) => (e.start === start && e.end === end ? e : { start, end }))
    }
    check()
    const ro = new ResizeObserver(check)
    ro.observe(el)
    el.addEventListener('scroll', check, { passive: true })
    return () => {
      ro.disconnect()
      el.removeEventListener('scroll', check)
    }
  }, [dep])
  const mask = `linear-gradient(to right, transparent, #000 ${edge.start ? 28 : 0}px, #000 calc(100% - ${edge.end ? 28 : 0}px), transparent)`
  const style: CSSProperties | undefined = edge.start || edge.end ? { maskImage: mask, WebkitMaskImage: mask } : undefined
  return [ref, style] as const
}
