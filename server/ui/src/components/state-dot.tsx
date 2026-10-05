import { useState, type CSSProperties } from 'react'
import { CheckIcon, XIcon } from 'lucide-react'
import { DrawnSpark, Spark } from '@/components/spark'
import type { Agent } from '@/lib/agents'
import type { AgentStatus } from '@/lib/api'
import { agentColor } from '@/lib/palette'
import { cn } from '@/lib/utils'

// 状态标记。运行中：claude 是它的官方标志在呼吸，codex / grok 是自己画的逐帧星（components/spark.tsx），颜色跟着 agent 走；
// 等你回答是琥珀色的呼吸点，已完成 ✓、出错 ✗，空闲是空心圈。
//
// 下面的 ClaudeSpinner 是以前那颗会转的星，只剩演示页（views/demo.tsx）拿来做「现在」的对比。
// 运行中的标志：Claude Code 终端里那颗 ✳。整颗慢慢转，光芒一起收回、再伸出 ——
// 终端里 ·✢✳✶✻✽ 来回变的那个节奏（动画在 index.css 的 .rc-spark）。
// 画成 SVG 而不是用 ✻✳ 这类字符 —— 手机上字体不一样，✳ 还会被画成绿底的 emoji。
// 线宽和 lucide 图标一样是 2，伸缩只改光芒长度不改粗细，14px 也不发虚；
// 光芒不轮流伸缩，转起来就不会有车轮倒转那种错觉。
// 系统里设了「减少动态效果」就不转不伸缩，只明暗呼吸

// 8 条光芒，从正上方顺时针，长短相间（viewBox 24 里离中心的距离，圆头再多出 1）
const RAYS = [10, 6.5, 10, 6.5, 10, 6.5, 10, 6.5]

// 同屏的「运行中」动画共用一个节拍：用负的 animation-delay 把相位对齐到页面时间线，
// 页头、侧栏、工具行、底部那行一起呼吸，中途冒出来的也跟着拍子走，不从头开始
export function useBeat() {
  const [t] = useState(() => Math.round(performance.now()))
  return { '--rc-beat': `-${t}ms` } as CSSProperties
}

export function ClaudeSpinner({ className, slow }: { className?: string; slow?: boolean }) {
  const beat = useBeat()
  return (
    <svg
      viewBox="0 0 24 24"
      aria-hidden
      fill="none"
      stroke="currentColor"
      strokeWidth={2}
      strokeLinecap="round"
      style={beat}
      className={cn('rc-spark inline-block size-[1em] shrink-0 text-primary', slow && 'rc-spark-slow', className)}
    >
      {RAYS.map((len, i) => (
        // pathLength=1：收短时按各自长度的比例收，长的短的一起动
        <path key={i} d={`M12 12V${12 - len}`} pathLength={1} transform={`rotate(${i * 45} 12 12)`} />
      ))}
    </svg>
  )
}

export const statusLabel: Record<AgentStatus, string> = {
  running: '运行中',
  waiting: '等你回答',
  background: '后台运行中',
  done: '已完成',
  idle: '空闲',
  error: '出错',
}

// 终端的活跃度（最后一次有人操作 / 有输出是什么时候）：一分钟内是实心的亮点，一小时内淡一些，再久是空心圈
export function ActivityDot({ at, className }: { at?: number; className?: string }) {
  const age = at ? Date.now() - at : Infinity
  const level = age < 60_000 ? 'active' : age < 3_600_000 ? 'recent' : 'idle'
  return (
    <span
      className={cn('inline-flex w-3.5 shrink-0 items-center justify-center', className)}
      title={level === 'active' ? '刚有动静' : level === 'recent' ? '一小时内有过动静' : '闲置'}
    >
      <span
        className={cn(
          'size-2 rounded-full',
          level === 'active' && 'bg-(--rc-running)',
          level === 'recent' && 'bg-muted-foreground/50',
          level === 'idle' && 'border border-muted-foreground/50',
        )}
      />
    </span>
  )
}

// plain：不上色，跟着外面的字色走（放在实心按钮里时）
export function StatusDot({ status, agent = 'claude', plain, className }: { status: AgentStatus; agent?: Agent; plain?: boolean; className?: string }) {
  // 运行中：小号的星（「思考」那套动作），颜色跟 agent；后台任务在跑：同一颗星，灰色、慢一半
  if (status === 'running' || status === 'background') {
    const slow = status === 'background'
    const color = plain ? undefined : slow ? 'var(--muted-foreground)' : agentColor[agent]
    const Mark = agent === 'claude' ? Spark : DrawnSpark
    return <Mark state="think" slow={slow} className={className} style={color ? { color } : undefined} />
  }
  const tone = (c: string) => (plain ? undefined : c)
  return (
    <span className={cn('inline-flex w-3.5 shrink-0 items-center justify-center', className)} title={statusLabel[status]}>
      {status === 'done' ? (
        <CheckIcon className={cn('size-3.5', tone('text-(--rc-done)'))} strokeWidth={2.5} />
      ) : status === 'error' ? (
        <XIcon className={cn('size-3.5', tone('text-(--rc-error)'))} strokeWidth={2.5} />
      ) : (
        <span
          className={cn(
            'size-2 rounded-full',
            status === 'waiting' && 'animate-pulse ring-3 motion-reduce:animate-none',
            status === 'waiting' && (plain ? 'bg-current ring-current/25' : 'bg-(--rc-waiting) ring-(--rc-waiting)/25'),
            status === 'idle' && (plain ? 'border border-current opacity-60' : 'border border-muted-foreground/50'),
          )}
        />
      )}
    </span>
  )
}
