import { cn } from "cn"

// 画出来的勾：和 lucide 的 Check 一个形状，路径反过来写（从短的那一笔起），出现时一笔带过（index.css 的 .rc-check）
function CheckMark({ className, strokeWidth = 2 }: { className?: string; strokeWidth?: number }) {
  return (
    <svg
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={strokeWidth}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden
      className={cn("rc-check", className)}
    >
      <path d="M4 12l5 5L20 6" pathLength={1} />
    </svg>
  )
}

export { CheckMark }
