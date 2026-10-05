import { CLAUDE_MARK, LOGO_MARK_TRANSFORM } from '@/lib/claude-logo'
import { cn } from '@/lib/utils'

// 产品标志：陶土色圆角方块里白色的 Claude 标志。和 favicon（components/attention.tsx 的 faviconSvg）、
// 服务器画的 PNG 图标（../../../icons.go）是同一个图形
export function Logo({ className }: { className?: string }) {
  return (
    <svg viewBox="0 0 32 32" aria-hidden className={cn('size-7 shrink-0', className)}>
      <rect width="32" height="32" rx="7" className="fill-primary" />
      <path d={CLAUDE_MARK} transform={LOGO_MARK_TRANSFORM} className="fill-primary-foreground" />
    </svg>
  )
}
