import { useLayoutEffect, useRef, useState, type CSSProperties, type KeyboardEvent } from 'react'
import { SquareTerminalIcon } from 'lucide-react'
import { AgentMark } from '@/components/agent-mark'
import { agentLabel, hasChat, type Agent } from '@/lib/agents'
import { agentColor } from '@/lib/palette'
import { cn } from '@/lib/utils'

// 新对话用哪个 CLI：一排单选，选中的那格底下垫一块带它颜色的底，换的时候滑过去、颜色跟着变。
// 没有网页对话的（grok）名字后面带个终端的小图标：选它是直接进终端。
// 宽处一律单排（3 个以内均分、4 个 @lg 单排、5 个 @2xl 单排、6 个 @3xl 单排），不留空洞；
// 窄处折成多行时图标统一左对齐，避免上下两行图标左右错位。
// 底块的位置量选中那格算（不按下标算），几行几列都对得上。
// 键盘照单选组的规矩：Tab 进来停在选中的那格，左右（上下）键换
export function AgentSwitch({ agents, value, onChange, className }: { agents: Agent[]; value: Agent; onChange: (a: Agent) => void; className?: string }) {
  const at = Math.max(0, agents.indexOf(value))
  const ref = useRef<HTMLDivElement>(null)
  const [box, setBox] = useState<{ x: number; y: number; w: number; h: number } | null>(null)
  const many = agents.length > 3
  const selected = agents[at]
  const agentsKey = agents.join(',')
  useLayoutEffect(() => {
    const el = ref.current
    if (!el) return
    const measure = () => {
      const b = el.querySelector<HTMLElement>(`[data-agent="${selected}"]`)
      if (!b) return
      const next = { x: b.offsetLeft, y: b.offsetTop, w: b.offsetWidth, h: b.offsetHeight }
      setBox((cur) => (cur && cur.x === next.x && cur.y === next.y && cur.w === next.w && cur.h === next.h ? cur : next))
    }
    measure()
    const ro = new ResizeObserver(measure)
    ro.observe(el)
    return () => ro.disconnect()
  }, [selected, agentsKey])
  function onKeyDown(e: KeyboardEvent<HTMLDivElement>) {
    const step = e.key === 'ArrowRight' || e.key === 'ArrowDown' ? 1 : e.key === 'ArrowLeft' || e.key === 'ArrowUp' ? -1 : 0
    if (!step) return
    e.preventDefault()
    const next = agents[(at + step + agents.length) % agents.length]
    onChange(next)
    e.currentTarget.querySelector<HTMLElement>(`[data-agent="${next}"]`)?.focus()
  }
  const gridCls =
    agents.length >= 7
      ? 'grid-cols-2 @md:grid-cols-4 @4xl:grid-cols-7'
      : agents.length === 6
        ? 'grid-cols-2 @md:grid-cols-3 @3xl:grid-cols-6'
        : agents.length === 5
          ? 'grid-cols-2 @md:grid-cols-3 @2xl:grid-cols-5'
          : agents.length === 4
            ? 'grid-cols-2 @lg:grid-cols-4'
            : ''
  // 多行时左对齐让每列图标严丝合缝对齐；回到单排时居中
  const alignCls =
    agents.length >= 7
      ? 'justify-start px-2.5 @4xl:justify-center'
      : agents.length === 6
        ? 'justify-start px-2.5 @3xl:justify-center'
        : agents.length === 5
          ? 'justify-start px-3 @2xl:justify-center'
          : agents.length === 4
            ? 'justify-start px-3 @lg:justify-center'
            : 'justify-center px-3'
  return (
    <div
      ref={ref}
      role="radiogroup"
      aria-label="用哪个 CLI"
      onKeyDown={onKeyDown}
      className={cn('relative isolate grid rounded-xl bg-muted p-1', gridCls, className)}
      style={{ gridTemplateColumns: many ? undefined : `repeat(${agents.length}, minmax(0, 1fr))`, '--c': agentColor[value] } as CSSProperties}
    >
      {box && (
        <span
          aria-hidden
          className="rc-agent-thumb absolute top-0 left-0 -z-10 rounded-lg transition-[translate,width,height,background-color,box-shadow] duration-300 ease-glide motion-reduce:transition-none"
          style={{ width: box.w, height: box.h, translate: `${box.x}px ${box.y}px` }}
        />
      )}
      {agents.map((a) => {
        const on = a === value
        return (
          <button
            key={a}
            type="button"
            role="radio"
            aria-checked={on}
            tabIndex={on ? 0 : -1}
            data-agent={a}
            onClick={() => onChange(a)}
            title={hasChat(a) ? undefined : `${agentLabel[a]} 只有终端，没有网页对话`}
            className={cn(
              'flex h-10 min-w-0 items-center gap-2 rounded-lg text-sm font-medium outline-none transition-colors duration-200 pointer-coarse:h-11',
              alignCls,
              'focus-visible:ring-3 focus-visible:ring-ring/50',
              on ? 'text-foreground' : 'text-muted-foreground hover:bg-foreground/5 hover:text-foreground',
            )}
          >
            <AgentMark agent={a} className={cn('transition-[opacity,filter] duration-200', !on && 'opacity-60 saturate-50')} />
            <span className="truncate">{agentLabel[a]}</span>
            {!hasChat(a) && <SquareTerminalIcon className="size-3.5 shrink-0 opacity-70" aria-hidden />}
          </button>
        )
      })}
    </div>
  )
}
