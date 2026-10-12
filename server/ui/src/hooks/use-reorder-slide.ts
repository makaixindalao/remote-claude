import { useLayoutEffect, useRef } from 'react'
import { glideUnder, SLIDING } from '@/components/glide'

// 列表自己换了顺序（对话按状态自动排，lib/chat-order.ts）：挪了窝的那几行从原来的位置滑到新的，不是一闪就换了 ——
// 不然看不出谁去了哪。做法是 FLIP：每次渲染完记下各行在容器里的位置，下一次顺序变了，给挪了的那几行补一段位移。
// 曲线、时长和选中的那块底（components/glide.tsx）是一套，底垫在哪一行下面就跟着那一行一起走。
// 只管「还是这几行、换了顺序」：有新来的、走掉的那一次不动 —— 列表的高度跟着变了，滑着的会压到下面那一组上。
// 系统里开了「减少动态效果」就直接到位
//
// 用法：返回的 ref 挂在列表容器上，一个孩子一行；order 是这一次的顺序（各行的 key 拼起来）

const MS = 320
const RM = '(prefers-reduced-motion: reduce)'
const running = new WeakMap<Element, Animation>()

export function useReorderSlide<T extends HTMLElement>(order: string) {
  const ref = useRef<T>(null)
  const last = useRef<{ order: string; at: Map<HTMLElement, [number, number]> }>({ order, at: new Map() })
  // 不写依赖：每次渲染完都记一遍，行高变了、窗口变窄了以后，下一次才不会拿旧位置当起点
  useLayoutEffect(() => {
    const box = ref.current
    if (!box) return
    const was = last.current
    const at = new Map<HTMLElement, [number, number]>()
    // 布局上的位置（不算正在播的位移、不算滚动），相对容器：容器自己不是定位元素时，孩子的 offset 是从更外面量的，减掉容器的
    const first = box.firstElementChild
    const outer = first instanceof HTMLElement && first.offsetParent === box.offsetParent
    for (const el of box.children) {
      if (el instanceof HTMLElement) at.set(el, [el.offsetLeft - (outer ? box.offsetLeft : 0), el.offsetTop - (outer ? box.offsetTop : 0)])
    }
    last.current = { order, at }
    if (order === was.order || at.size !== was.at.size || matchMedia(RM).matches) return
    const moved: { el: HTMLElement; dx: number; dy: number }[] = []
    for (const [el, [x, y]] of at) {
      const old = was.at.get(el)
      if (!old) return // 不是原来那几行了
      if (old[0] !== x || old[1] !== y) moved.push({ el, dx: old[0] - x, dy: old[1] - y })
    }
    // 走得最远的那一行（多半就是状态变了的那个）从别的上面过去
    const far = Math.max(...moved.map((m) => Math.hypot(m.dx, m.dy)))
    const lead = moved.find((m) => Math.hypot(m.dx, m.dy) === far)
    for (const m of moved) {
      slide(m.el, m.dx, m.dy, m === lead)
      const under = glideUnder(m.el)
      if (under) slide(under, m.dx, m.dy, false)
    }
  })
  return ref
}

function slide(el: HTMLElement, dx: number, dy: number, lead: boolean) {
  // 上一段还没滑完又换了：从现在看见的位置接着走
  const old = running.get(el)
  if (old) {
    const now = new DOMMatrixReadOnly(getComputedStyle(el).transform)
    dx += now.e
    dy += now.f
    old.cancel()
  }
  const from = `translate(${dx}px, ${dy}px)`
  const z = lead ? 1 : 'auto'
  const anim = el.animate(
    [
      { transform: from, zIndex: z },
      { transform: 'none', zIndex: z },
    ],
    { duration: MS, easing: getComputedStyle(el).getPropertyValue('--ease-glide').trim() || 'ease-out' },
  )
  running.set(el, anim)
  el.setAttribute(SLIDING, '')
  const done = () => {
    if (running.get(el) !== anim) return // 已经被下一段接手了
    running.delete(el)
    el.removeAttribute(SLIDING)
  }
  anim.onfinish = done
  anim.oncancel = done
}
