// 运行中那颗星的逐帧图形（components/spark.tsx 播放）。
// 不靠旋转 / 缩放变出动作，而是像 Claude 网页端那样一帧一帧画好、按 steps() 翻页：
//   think  一个点绽放成星再收回（发出去、还没回字）
//   write  整颗星一直在，轻轻起伏（正在输出文字）
//   tool   光芒散成一圈小圆点、转一格、再聚回星（在跑工具）
// 造型照 Claude 那种手绘星的风格自己画的（没有描官方的路径）：12 条粗光芒，长短、角度都不规则，
// 两头圆、往外略收，中心一团实心。
// 帧是按参数算出来的，amp 给每帧加一点手绘式的抖动（固定种子，每次生成都一样）

export type SparkState = 'think' | 'write' | 'tool' | 'still'
export type SparkTuning = { ms: number; amp: number; twist: number }

export const DEFAULT_TUNING: SparkTuning = { ms: 100, amp: 0.6, twist: 0 }

// 每帧时长相对 tuning.ms 的倍数
export const FRAME_SCALE: Record<SparkState, number> = { think: 1, write: 1.1, tool: 0.9, still: 1 }

// viewBox 24，中心 (12,12)。每条光芒在均分角度上偏几度、长度各不相同，看着像手画的
const C = 12
const OFFSET = [0, 5, -4, 3, -6, 4, -2, 6, -5, 2, -3, 4]
const LENGTH = [10.6, 8.3, 9.8, 7.7, 10.2, 9.0, 7.9, 10.5, 8.5, 9.4, 8.0, 9.9]
const N = LENGTH.length
const RAYS = LENGTH.map((len, i) => ({ a: (i * 360) / N + OFFSET[i] - 8, len }))
const W0 = 1.55 // 光芒内端半宽
const W1 = 1.05 // 外端半宽
const DISC = 2.9 // 中心那团的半径

const f = (n: number) => +n.toFixed(2)
const lerp = (a: number, b: number, t: number) => a + (b - a) * t
const ease = (t: number) => (1 - Math.cos(Math.PI * Math.min(1, Math.max(0, t)))) / 2

function rng(seed: number) {
  return () => {
    seed = (seed + 0x6d2b79f5) | 0
    let t = Math.imul(seed ^ (seed >>> 15), 1 | seed)
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296
  }
}

// 沿角度 a（0 = 正上，顺时针）离中心 d、横向偏 x 的点
function at(a: number, d: number, x: number): [number, number] {
  const r = (a * Math.PI) / 180
  return [C + d * Math.sin(r) + x * Math.cos(r), C - d * Math.cos(r) + x * Math.sin(r)]
}

// 一条光芒：内端半宽 w0、外端半宽 w1，两头都是半圆；bend 让两条边微微弯一点
function rayPath(a: number, r0: number, r1: number, w0: number, w1: number, bend: number) {
  const dm = (r0 + r1) / 2
  const wm = (w0 + w1) / 2
  const p = (q: [number, number]) => `${f(q[0])} ${f(q[1])}`
  const bl = at(a, r0, -w0)
  const tl = at(a, r1, -w1)
  const tr = at(a, r1, w1)
  const br = at(a, r0, w0)
  return `M${p(bl)}Q${p(at(a, dm, -wm + bend))} ${p(tl)}A${f(w1)} ${f(w1)} 0 0 1 ${p(tr)}Q${p(at(a, dm, wm + bend))} ${p(br)}A${f(w0)} ${f(w0)} 0 0 1 ${p(bl)}Z`
}

// s：绽放程度 0（一个点）→ 1（整颗星）；toDot：0 星 → 1 散成一圈点；
// p：散成点以后每个点往下一条光芒的位置挪，0 → 1 正好挪一格。挪过半以后光芒换成下一条的长度，
// 聚回来就和第一帧一模一样，首尾接得上
type FrameOpts = { s?: number; toDot?: number; p?: number; twist?: number; amp?: number; seed?: number }

function frame({ s = 1, toDot = 0, p = 0, twist = 0, amp = 0, seed = 1 }: FrameOpts) {
  const rnd = rng(seed)
  const j = () => (rnd() * 2 - 1) * amp
  const R = 8.6 // 散开后那圈点的半径
  const dotR = 1.1
  let out = ''
  const disc = lerp(0.9 + (DISC - 0.9) * s, 0, ease(toDot * 2))
  if (disc > 0.05) out += `<circle cx="12" cy="12" r="${f(disc)}"/>`
  RAYS.forEach((ray, i) => {
    const next = RAYS[(i + 1) % N]
    const a = lerp(ray.a, next.a + (i + 1 === N ? 360 : 0), p)
    const len = (p >= 0.5 ? next.len : ray.len) * (1 + j() * 0.07)
    let r0 = 0.8
    let r1 = r0 + (len - r0) * s
    let w0 = W0 * (0.7 + 0.3 * s)
    let w1 = W1 * (0.8 + 0.2 * s)
    // 内端先慢后快地离开中心，中间不会先空出一个洞
    r0 = lerp(r0, R, toDot ** 1.8)
    r1 = lerp(r1, R, toDot)
    w0 = lerp(w0, dotR, toDot) * (1 + j() * 0.1)
    w1 = lerp(w1, dotR, toDot) * (1 + j() * 0.1)
    out += `<path d="${rayPath(a + twist * s + j() * 3, r0, r1, w0, w1, j() * 0.4)}"/>`
  })
  return out
}

const range = (n: number) => Array.from({ length: n }, (_, i) => i)
const TOOL_DOT = [0, 0.3, 0.65, 0.9, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 0.9, 0.65, 0.3, 0.08]

const BUILD: Record<SparkState, (t: SparkTuning) => string[]> = {
  // 0 → 1 → 0 的三角波再过一遍 ease：两头（点、整颗星）停得久一点
  think: (t) => range(14).map((k) => frame({ s: 0.05 + 0.95 * ease(k <= 7 ? k / 7 : (14 - k) / 7), twist: t.twist, amp: t.amp, seed: 100 + k })),
  // 回复：整颗星一直在，手绘式地抖（每帧光芒长短、角度都有点不同）
  write: (t) => range(8).map((k) => frame({ s: 0.95 + (0.05 * (1 + Math.cos((2 * Math.PI * k) / 8))) / 2, amp: t.amp + 0.35, seed: 200 + k })),
  tool: (t) => TOOL_DOT.map((toDot, k) => frame({ toDot, p: k <= 2 ? 0 : k >= 15 ? 1 : ease((k - 2) / 13), amp: t.amp * 0.6, seed: 300 + k })),
  still: () => [frame({})],
}

const cache = new Map<string, string[]>()

// 每帧是一段 <path>/<circle>，用 currentColor 填充
export function sparkFrames(state: SparkState, t: SparkTuning = DEFAULT_TUNING) {
  const key = `${state}|${t.amp}|${t.twist}`
  let fr = cache.get(key)
  if (!fr) {
    fr = BUILD[state](t)
    cache.set(key, fr)
  }
  return fr
}
