import { CLAUDE_COLOR, CLAUDE_MARK } from '@/lib/claude-logo'
import { cn } from '@/lib/utils'

// 产品标志：Claude 的官方标志，透明底、品牌色，深浅色主题都是这一个颜色。和 favicon（components/attention.tsx 的 faviconSvg）、
// 服务器画的 PNG 图标（../../../icons.go）是同一个图形
export function Logo({ className }: { className?: string }) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden className={cn('size-6 shrink-0', className)}>
      <path d={CLAUDE_MARK} fill={CLAUDE_COLOR} />
    </svg>
  )
}
