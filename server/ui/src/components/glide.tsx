import { useEffect, useLayoutEffect, useRef } from 'react'
import { cn } from '@/lib/utils'

// 选中的那一格底下垫的底：换一格时它滑过去（位置、大小一起变），不是这格灭了、那格亮。
// 侧栏里开着的那个对话、分段切换（筛选、设置的几页、主题）用的都是它。
//
// 用法：放进一个 `relative isolate` 的容器当孩子，className 给它底色；
// 容器里匹配 selector 的第一个元素就是它要垫的那一格（默认 data-active="true"）。
// 那一格自己原来的底色会被让出来（index.css 的 [data-glide-target]），所以原来的类不用删，脚本没跑也还是亮的。
//
// 位置是量出来的：容器每渲染一次量一次，容器、它的孩子、那一格的尺寸变了再量一次，不跟着滚动一帧一帧算
// （它就在滚动的内容里，自己会跟着走）。只有「换了一格」才滑；同一格因为列表变了、字号变了挪了位置，直接跟过去。
// 容器里没有选中的（比如开着的对话收在没展开的项目里）就淡出，再有的时候在新位置淡入
export function Glide({ selector = '[data-active="true"]', className }: { selector?: string; className?: string }) {
  const ref = useRef<HTMLSpanElement>(null)
  const last = useRef<{ target: HTMLElement | null; geo: string }>({ target: null, geo: '' })
  const shown = useRef(false) // 摆出来过没有：第一次摆不淡入，打开页面时选中的那格本来就该亮着
  const query = useRef(selector)
  query.current = selector
  const observer = useRef<ResizeObserver>(undefined)

  const place = useRef(() => {
    const el = ref.current
    const box = el?.parentElement
    if (!el || !box) return
    const was = last.current
    const target = box.querySelector<HTMLElement>(query.current)
    if (target !== was.target) {
      was.target?.removeAttribute('data-glide-target')
      // 先标上再量：这一格的底色在同一次样式计算里就让出来，不会先亮一下再灭
      target?.setAttribute('data-glide-target', '')
    }
    if (!target) {
      el.removeAttribute('data-on')
      last.current = { target: null, geo: '' }
      return
    }
    const b = box.getBoundingClientRect()
    const t = target.getBoundingClientRect()
    // 那一行正滑向新位置（列表自己换了顺序）：量到的是半路上的，把还没走完的那段减掉，得到它停下来的地方。
    // 这块底不用自己追：滑的那边带着它一起走（下面的 glideUnder）
    const row = target.closest(`[${SLIDING}]`)
    const off = row ? new DOMMatrixReadOnly(getComputedStyle(row).transform) : { e: 0, f: 0 }
    // 外面正在缩放着进场（弹窗）的话，量出来的是缩过的，按比例还原
    const ratio = box.offsetWidth ? b.width / box.offsetWidth : 1
    const k = Math.abs(ratio - 1) > 0.02 ? ratio : 1
    const x = ((t.left - off.e - b.left) / k - box.clientLeft + box.scrollLeft).toFixed(2)
    const y = ((t.top - off.f - b.top) / k - box.clientTop + box.scrollTop).toFixed(2)
    const w = (t.width / k).toFixed(2)
    const h = (t.height / k).toFixed(2)
    const geo = `${x} ${y} ${w} ${h}`
    if (target === was.target && geo === was.geo) return
    // 从别的格过来才滑；第一次摆、从没有到有、同一格挪了位置都是直接到位
    const slide = !!was.target && was.target !== target
    if (!slide) el.style.transition = 'none'
    if (target !== was.target) el.style.borderRadius = getComputedStyle(target).borderRadius
    el.style.width = `${w}px`
    el.style.height = `${h}px`
    el.style.translate = `${x}px ${y}px`
    if (!shown.current) el.setAttribute('data-on', '')
    if (!slide) {
      void el.offsetWidth // 让上面几项不带过渡地生效
      el.style.transition = ''
    }
    el.setAttribute('data-on', '')
    shown.current = true
    last.current = { target, geo }
  }).current

  // 不写依赖：容器重渲染（换了选中的、列表变了）就量一次，量一次很便宜
  useLayoutEffect(() => {
    const el = ref.current
    const box = el?.parentElement
    if (!el || !box) return
    place()
    const ro = (observer.current ??= new ResizeObserver(place))
    ro.disconnect()
    ro.observe(box)
    for (const c of box.children) if (c !== el) ro.observe(c)
    if (last.current.target) ro.observe(last.current.target)
  })
  useEffect(
    () => () => {
      observer.current?.disconnect()
      last.current.target?.removeAttribute('data-glide-target')
      last.current = { target: null, geo: '' }
    },
    [],
  )

  return <span ref={ref} aria-hidden className={cn('rc-glide', className)} />
}

// 列表里的行自己换位置时带着一段位移动画（hooks/use-reorder-slide.ts），那期间行上标着这个
export const SLIDING = 'data-sliding'

// 这一行底下正垫着的那块底（没有就是 undefined）：行滑的时候带着它一起滑，不然底先到了、字还在路上
export function glideUnder(row: Element) {
  if (!row.matches('[data-glide-target]') && !row.querySelector('[data-glide-target]')) return
  for (let box = row.parentElement; box; box = box.parentElement) {
    const el = box.querySelector<HTMLElement>(':scope > .rc-glide')
    if (el) return el
  }
}
