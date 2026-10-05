import { useEffect, useMemo, useRef, useSyncExternalStore, type CSSProperties } from 'react'
import { CLAUDE_MARK } from '@/lib/claude-logo'
import { DEFAULT_TUNING, FRAME_SCALE, sparkFrames, type SparkState, type SparkTuning } from '@/lib/spark-frames'
import { cn } from '@/lib/utils'

// 运行中的标记，两种画法：
//   Spark       Claude 的。本机放了官方的逐帧画面（lib/claude-frames.local.ts，不进仓库）就按帧播：
//               claude.ai 上那颗手绘的星，回复时一直在抖，跑工具时光芒散成一圈点再聚回。
//               没有那个文件就用官方标志（lib/claude-logo.ts）整颗一起动，不旋转、不拆开，按状态换一种呼吸：
//                 think  缩成一个点再绽开（发出去、还没回字）
//                 write  轻轻起伏（正在输出文字）
//                 tool   大小不变，明暗呼吸（在跑工具）
//   DrawnSpark  自己画的逐帧星（帧在 lib/spark-frames.ts 里算），codex / grok 用它：别家的 CLI 不挂 Claude 的标志
// 逐帧的都是所有帧竖着排成一张长图，外面的 span 只露一帧，按 steps(N) 往上翻（claude.ai 就是这么播的：硬切，不补间）。
// 都用 Web Animations 播，startTime = 0 让每一颗都按页面时间线对齐：同屏的一起动，中途冒出来的也踩在同一拍上。
// 只动 transform / opacity，不重绘，同屏好几颗也不费电。
// 系统里开了「减少动态效果」（或 reduced 传 true）就只放整颗，明暗慢慢呼吸

const RM = '(prefers-reduced-motion: reduce)'
const subscribeRM = (cb: () => void) => {
  const m = matchMedia(RM)
  m.addEventListener('change', cb)
  return () => m.removeEventListener('change', cb)
}
export const useReducedMotion = () => useSyncExternalStore(subscribeRM, () => matchMedia(RM).matches)

type Strip = { n: number; html: string }
type StripName = Exclude<SparkState, 'still'>

// 有就是 { 路径: 模块 }，没有就是空对象
const local = import.meta.glob<{ CLAUDE_STRIPS?: Partial<Record<StripName, Strip>> }>('../lib/claude-frames.local.ts', { eager: true })
const STRIPS = Object.values(local)[0]?.CLAUDE_STRIPS

// 每帧放多久（毫秒）。
//   write  claude.ai 的节奏：8 帧 × 90ms
//   tool   官方那套是 15 帧 × 100ms，一圈 1.5 秒；手上现成的只有 10 帧，照 100ms 一帧连着放一圈才 1 秒，
//          比官方快一半，看着赶（2026-10-05「有点快」）。放到 150ms 一帧，一圈和官方一样长
const STRIP_MS: Record<StripName, number> = { think: 90, write: 90, tool: 150 }

// 一张竖排的长图，一格 unit × unit，共 n 格，每格 ms 毫秒
function FrameStrip({ unit, n, ms, html, className, style }: { unit: number; n: number; ms: number; html: string; className?: string; style?: CSSProperties }) {
  const ref = useRef<SVGSVGElement>(null)
  useEffect(() => {
    const el = ref.current
    if (!el || n === 1) return
    const anim = el.animate([{ transform: 'translateY(0)' }, { transform: `translateY(${(-(n - 1) / n) * 100}%)` }], {
      duration: n * ms,
      easing: `steps(${n}, jump-none)`,
      iterations: Infinity,
    })
    anim.startTime = 0
    return () => anim.cancel()
  }, [html, n, ms])
  return (
    <span aria-hidden className={cn('inline-block size-[1em] shrink-0 overflow-hidden', className)} style={style}>
      <svg ref={ref} viewBox={`0 0 ${unit} ${unit * n}`} fill="currentColor" className="block w-[1em]" style={{ height: `${n}em` }} dangerouslySetInnerHTML={{ __html: html }} />
    </span>
  )
}

type Motion = { frames: Keyframe[]; ms: number }

const MOTION: Record<Exclude<SparkState, 'still'>, Motion> = {
  think: {
    ms: 1600,
    frames: [
      { transform: 'scale(.32)', opacity: 0.55 },
      { transform: 'scale(1)', opacity: 1, offset: 0.42 },
      { transform: 'scale(1)', opacity: 1, offset: 0.68 },
      { transform: 'scale(.32)', opacity: 0.55 },
    ],
  },
  write: { ms: 1200, frames: [{ transform: 'scale(1)' }, { transform: 'scale(.84)', offset: 0.5 }, { transform: 'scale(1)' }] },
  tool: { ms: 1400, frames: [{ opacity: 1 }, { opacity: 0.38, offset: 0.5 }, { opacity: 1 }] },
}

export function Spark({
  state = 'think',
  slow,
  reduced,
  className,
  style,
}: {
  state?: Exclude<SparkState, 'still'>
  slow?: boolean // 后台任务：慢一半
  reduced?: boolean
  className?: string
  style?: CSSProperties
}) {
  const sysReduced = useReducedMotion()
  const still = reduced ?? sysReduced
  const ref = useRef<SVGSVGElement>(null)
  // 「思考」那套官方的帧没有现成的，用「回复」的顶上
  const name: StripName = STRIPS?.[state] ? state : 'write'
  const strip = still ? undefined : STRIPS?.[name]

  useEffect(() => {
    const el = ref.current
    if (!el || still || strip) return
    const m = MOTION[state]
    const anim = el.animate(m.frames, { duration: m.ms * (slow ? 2 : 1), easing: 'ease-in-out', iterations: Infinity })
    anim.startTime = 0
    return () => anim.cancel()
  }, [state, slow, still, strip])

  if (strip) return <FrameStrip unit={100} n={strip.n} ms={STRIP_MS[name] * (slow ? 2 : 1)} html={strip.html} className={className} style={style} />
  return (
    <span aria-hidden className={cn('inline-block size-[1em] shrink-0', still && 'rc-spark-still', className)} style={style}>
      <svg ref={ref} viewBox="0 0 24 24" fill="currentColor" className="block size-[1em]">
        <path d={CLAUDE_MARK} />
      </svg>
    </span>
  )
}

export function DrawnSpark({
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
