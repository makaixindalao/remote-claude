import type { CSSProperties, KeyboardEvent } from 'react'
import { SquareTerminalIcon } from 'lucide-react'
import { AgentMark } from '@/components/agent-mark'
import { agentLabel, hasChat, type Agent } from '@/lib/agents'
import { agentColor } from '@/lib/palette'
import { cn } from '@/lib/utils'

// 新对话用哪个 CLI：一排单选，选中的那格底下垫一块带它颜色的底，换的时候滑过去、颜色跟着变。
// 没有网页对话的（grok）名字后面带个终端的小图标：选它是直接进终端。
// 键盘照单选组的规矩：Tab 进来停在选中的那格，左右键换
export function AgentSwitch({ agents, value, onChange, className }: { agents: Agent[]; value: Agent; onChange: (a: Agent) => void; className?: string }) {
  const at = Math.max(0, agents.indexOf(value))
  function onKeyDown(e: KeyboardEvent<HTMLDivElement>) {
    const step = e.key === 'ArrowRight' || e.key === 'ArrowDown' ? 1 : e.key === 'ArrowLeft' || e.key === 'ArrowUp' ? -1 : 0
    if (!step) return
    e.preventDefault()
    const next = agents[(at + step + agents.length) % agents.length]
    onChange(next)
    e.currentTarget.querySelector<HTMLElement>(`[data-agent="${next}"]`)?.focus()
  }
  return (
    <div
      role="radiogroup"
      aria-label="用哪个 CLI"
      onKeyDown={onKeyDown}
      className={cn('relative isolate grid rounded-xl bg-muted p-1', className)}
      style={{ gridTemplateColumns: `repeat(${agents.length}, minmax(0, 1fr))`, '--c': agentColor[value] } as CSSProperties}
    >
      <span
        aria-hidden
        className="rc-agent-thumb absolute inset-y-1 left-1 -z-10 rounded-lg transition-[translate,background-color,box-shadow] duration-300 ease-glide motion-reduce:transition-none"
        style={{ width: `calc((100% - 0.5rem) / ${agents.length})`, translate: `${at * 100}% 0` }}
      />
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
              'flex h-10 items-center justify-center gap-2 rounded-lg px-3 text-sm font-medium outline-none transition-colors duration-200 pointer-coarse:h-11',
              'focus-visible:ring-3 focus-visible:ring-ring/50',
              on ? 'text-foreground' : 'text-muted-foreground hover:bg-foreground/5 hover:text-foreground',
            )}
          >
            <AgentMark agent={a} className={cn('transition-[opacity,filter] duration-200', !on && 'opacity-60 saturate-50')} />
            {agentLabel[a]}
            {!hasChat(a) && <SquareTerminalIcon className="size-3.5 opacity-70" aria-hidden />}
          </button>
        )
      })}
    </div>
  )
}
