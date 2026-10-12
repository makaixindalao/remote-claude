import { useRef } from 'react'

// 正在写的字：新到的一小段淡进来，不是一截一截蹦出来。
// 只有最近到的几段各占一个 span（key 是它从第几个字开始，所以后面再来字也不会重播），
// 淡完的并回前面那一整段里，写得再长也就这几个节点
const FADE = 500 // 比 index.css 里 .rc-stream 的时长略长一点
const KEEP = 8

export function StreamText({ text }: { text: string }) {
  const state = useRef<{ len: number; parts: { at: number; t: number }[] }>({ len: 0, parts: [] })
  const s = state.current
  const now = performance.now()
  // 变短了就是换了一段新的，从头算
  if (text.length < s.len) s.parts = []
  if (text.length > s.len && s.len > 0) s.parts.push({ at: s.len, t: now })
  s.len = text.length
  s.parts = s.parts.filter((p) => now - p.t < FADE).slice(-KEEP)
  const head = s.parts[0]?.at ?? text.length
  return (
    <>
      {text.slice(0, head)}
      {s.parts.map((p, i) => (
        <span key={p.at} className="rc-stream">
          {text.slice(p.at, s.parts[i + 1]?.at ?? text.length)}
        </span>
      ))}
    </>
  )
}
