import type { CSSProperties } from 'react'
import { agentLabel, type Agent } from '@/lib/agents'
import { agentColor } from '@/lib/palette'
import { cn } from '@/lib/utils'

// 会话是哪个 CLI 的。claude 是这里的主角，不标；codex / grok 标一个带颜色的小标签（颜色见 lib/palette.ts）
export function AgentBadge({ agent, className }: { agent?: Agent; className?: string }) {
  if (!agent || agent === 'claude') return null
  return (
    <span className={cn('rc-chip shrink-0 px-1.5! py-0! text-3xs leading-[1.125rem] font-medium', className)} style={{ '--c': agentColor[agent] } as CSSProperties}>
      {agentLabel[agent]}
    </span>
  )
}
