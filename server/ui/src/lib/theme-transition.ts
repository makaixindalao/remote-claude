import { flushSync } from 'react-dom'

// 换主题时整页新旧两张画面叠着化过去（View Transitions，时长在 index.css）。
// 浏览器不支持、或者系统里开了「减少动态效果」，就和以前一样直接换。
// flushSync：浏览器要在回调返回时就拿到换好的页面，next-themes 往 <html> 上加 class 是在 effect 里做的，得当场跑完
export function swapTheme(apply: () => void) {
  if (!document.startViewTransition || matchMedia('(prefers-reduced-motion: reduce)').matches) return apply()
  document.startViewTransition(() => flushSync(apply))
}
