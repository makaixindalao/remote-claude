import { useEffect, useMemo, useRef, useSyncExternalStore, type CSSProperties } from 'react'
import { DEFAULT_TUNING, FRAME_SCALE, sparkFrames, type SparkState, type SparkTuning } from '@/lib/spark-frames'
import { cn } from '@/lib/utils'

// 逐帧的星（帧在 lib/spark-frames.ts 里算）：所有帧竖着排成一张长图，外面的 span 只露一帧，
// 用 Web Animations 按 steps(N) 往上翻。只动 transform，不重绘，同屏好几颗也不费电。
// startTime = 0 让每颗星都按页面时间线对齐：同屏的一起翻页，中途冒出来的也踩在同一拍上。
// 系统里开了「减少动态效果」（或 reduced 传 true）就只放整颗星，明暗慢慢呼吸

const RM = '(prefers-reduced-motion: reduce)'
const subscribeRM = (cb: () => void) => {
  const m = matchMedia(RM)
  m.addEventListener('change', cb)
  return () => m.removeEventListener('change', cb)
}
export const useReducedMotion = () => useSyncExternalStore(subscribeRM, () => matchMedia(RM).matches)

export function Spark({
  state = 'think',
  slow,
  reduced,
  tuning = DEFAULT_TUNING,
  className,
  style,
}: {
  state?: Exclude<SparkState, 'still'>
  slow?: boolean // 后台任务：慢一半
  reduced?: boolean
  tuning?: SparkTuning
  className?: string
  style?: CSSProperties
}) {
  const sysReduced = useReducedMotion()
  const still = reduced ?? sysReduced
  const frames = sparkFrames(still ? 'still' : state, tuning)
  const n = frames.length
  const html = useMemo(() => frames.map((g, k) => `<g transform="translate(0 ${24 * k})">${g}</g>`).join(''), [frames])
  const ref = useRef<SVGSVGElement>(null)

  useEffect(() => {
    const el = ref.current
    if (!el || n === 1) return
    const anim = el.animate([{ transform: 'translateY(0)' }, { transform: `translateY(${(-(n - 1) / n) * 100}%)` }], {
      duration: n * tuning.ms * FRAME_SCALE[state] * (slow ? 2 : 1),
      easing: `steps(${n}, jump-none)`,
      iterations: Infinity,
    })
    anim.startTime = 0
    return () => anim.cancel()
  }, [html, n, tuning.ms, state, slow])

  return (
    <span aria-hidden className={cn('inline-block size-[1em] shrink-0 overflow-hidden', still && 'rc-spark-still', className)} style={style}>
      <svg ref={ref} viewBox={`0 0 24 ${24 * n}`} fill="currentColor" className="block w-[1em]" style={{ height: `${n}em` }} dangerouslySetInnerHTML={{ __html: html }} />
    </span>
  )
}
