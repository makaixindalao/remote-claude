import { CLAUDE_MARK, LOGO_MARK_TRANSFORM } from '@/lib/claude-logo'
import type { Agent } from '@/lib/agents'
import { agentColor } from '@/lib/palette'
import { cn } from '@/lib/utils'

// 各 CLI 的小方块标记：圆角方块铺 agent 的颜色（lib/palette.ts），
// 中间一个反色的记号。claude 是它的官方标志；codex 是它终端界面顶上那个 >_；grok 是一个带斜杠的圆；
// agy（Antigravity）是两道往上的折角，下面那道淡一些；omp 是 π 记号；opencode 是双层嵌套方框；dsh 是深海鲸波纹。
// 除 claude 外都是自己画的几何图形，不是它们的商标
export function AgentMark({ agent, className }: { agent: Agent; className?: string }) {
  return (
    <svg viewBox="0 0 32 32" aria-hidden className={cn('size-5 shrink-0', className)}>
      <rect width="32" height="32" rx="8" style={{ fill: agentColor[agent] }} />
      {agent === 'claude' ? (
        <path d={CLAUDE_MARK} transform={LOGO_MARK_TRANSFORM} className="fill-primary-foreground" />
      ) : (
        <g className="fill-none stroke-primary-foreground" strokeWidth="2.6" strokeLinecap="round" strokeLinejoin="round">
          {agent === 'codex' ? (
            <path d="M9.5 11.5 14.5 16l-5 4.5M17.5 21h5.5" />
          ) : agent === 'agy' ? (
            <>
              <path d="m10 15.5 6-6 6 6" />
              <path d="m10 22.5 6-6 6 6" opacity="0.55" />
            </>
          ) : agent === 'omp' ? (
            <>
              <path d="M9.5 11.5h13" />
              <path d="M13 11.5v10" />
              <path d="M19 11.5v7.8c0 1.4.8 2.2 2 2.2" />
            </>
          ) : agent === 'opencode' ? (
            <>
              <rect x="9.5" y="10" width="13" height="12" rx="1.8" />
              <rect x="13.5" y="13.8" width="5" height="4.4" rx="0.8" className="fill-primary-foreground stroke-none" opacity="0.65" />
            </>
          ) : agent === 'dsh' ? (
            <>
              <path d="M9.5 17.5c1.8-4.2 5.2-6.5 9.2-5.8 2.2.4 3.8 2 3.8 4.1 0 2.9-2.7 5.2-6.5 5.2-3.4 0-5.4-1.3-6.5-3.5Z" />
              <path d="M19.5 14.2h.01" strokeWidth="3" />
            </>
          ) : (
            <>
              <circle cx="16" cy="16" r="6.25" />
              <path d="m10.5 22.5 11-13" />
            </>
          )}
        </g>
      )}
    </svg>
  )
}
