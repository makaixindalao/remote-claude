import { createContext, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type ReactNode, type RefObject } from 'react'
import { ArrowUpIcon } from 'lucide-react'
import { cn } from '@/lib/utils'

// 吸顶：往下看回复的时候，引出它的那条话（你发的消息、斜杠命令）停在滚动区最上面，点一下回到那条。
//
// 停在上面的就是那条消息本身（position: sticky），不是另画的一条：滚到顶它就不走了，下一条上来把它顶出去
// （一条话和它后面的东西在同一个盒子里，见 transcript.tsx 的分段）。位置全由浏览器自己算，跟着手指走，没有「切换」那一下。
// 长消息往上卷，只留头两行：.rc-pin-head 里是同一段字的副本，一直盖在头两行上、和下面的字重合，平时看不出来；
// 消息卷上去时它留在原地，后面的字从它底下过。
// 脚本只做三件事，都不跟着滚动一帧一帧算：量要卷多少；看它是不是停住了（停住了才能点，才有箭头和渐隐）；点了往回滚。
// 样式在 index.css 的 .rc-pin。

// 停住时消息离滚动区上沿多远：.rc-pin 的 padding-top
const EDGE = 8

export type Pins = {
  watch: (el: Element, on: (e: IntersectionObserverEntry) => void) => () => void
  jump: (pin: HTMLElement) => void
}

// 有它的地方消息才吸顶。外面那一列得是滚动容器里的 flex-col（gap 不小于 EDGE）；嵌在里面的小滚动区（子代理的过程）要设回 null
export const PinContext = createContext<Pins | null>(null)

// onJump：点了吸顶的那条、马上要往回滚。对话页用它先松开「跟着新内容贴底」
export function usePins(scrollRef: RefObject<HTMLElement | null>, onJump?: () => void): Pins {
  const jumped = useRef(onJump)
  jumped.current = onJump
  return useMemo(() => {
    const subs = new WeakMap<Element, (e: IntersectionObserverEntry) => void>()
    let io: IntersectionObserver | undefined
    return {
      watch(el, on) {
        const root = scrollRef.current
        if (!root) return () => {}
        if (io?.root !== root) {
          io?.disconnect()
          // 上沿往下收 EDGE 再多 2px：停住的消息正好贴在 EDGE 上，要算它「出去了」
          io = new IntersectionObserver((entries) => entries.forEach((e) => subs.get(e.target)?.(e)), { root, rootMargin: `-${EDGE + 2}px 0px 0px` })
        }
        subs.set(el, on)
        io.observe(el)
        return () => {
          subs.delete(el)
          io?.unobserve(el)
        }
      },
      jump(pin) {
        const root = scrollRef.current
        if (!root) return
        jumped.current?.()
        // 它现在停在顶上，原来在哪得让它回到文档流里量一下（同一帧里改回来，不会画出来）
        const css = pin.style.cssText
        pin.style.position = 'static'
        const y = pin.getBoundingClientRect().top - root.getBoundingClientRect().top
        pin.style.cssText = css
        // 落在刚好没停住的位置：消息在最上面，上一段正好全出去，下面接着它的回复
        const calm = matchMedia('(prefers-reduced-motion: reduce)').matches
        root.scrollTo({ top: Math.max(0, root.scrollTop + y - 4), behavior: calm ? 'auto' : 'smooth' })
      },
    }
  }, [scrollRef])
}

type Fit = { fold: number; tail: number; cap: number; radius: string }

// 选字：没停住时副本和消息的头两行重合、盖在上面，选中的底色画在底下的字上被它挡住，看着就像头两行选不了、复制不了。
// 选区碰到哪条消息就给它标上 data-selecting，CSS 把没停住的那份副本藏起来（两份重合着，藏了看不出来）。
// 整个页面只挂一个监听，有消息吸顶时才挂
let selecting: Element[] = []
let watchers = 0
function markSelection() {
  const sel = document.getSelection()
  const range = sel && sel.rangeCount > 0 && !sel.isCollapsed ? sel.getRangeAt(0) : null
  if (!range && !selecting.length) return
  const next = range ? [...document.querySelectorAll('.rc-pin')].filter((p) => range.intersectsNode(p)) : []
  for (const p of selecting) if (!next.includes(p)) p.removeAttribute('data-selecting')
  for (const p of next) p.setAttribute('data-selecting', '')
  selecting = next
}
function watchSelection() {
  if (watchers++ === 0) document.addEventListener('selectionchange', markSelection)
  return () => {
    if (--watchers === 0) document.removeEventListener('selectionchange', markSelection)
  }
}

// className 是气泡的样子，副本也用它，两份才对得上
export function Pin({ as = 'div', className, enter, children }: { as?: 'div' | 'code'; className: string; enter?: string; children: ReactNode }) {
  const pins = useContext(PinContext)
  const Tag = as as 'div'
  if (!pins)
    return (
      <div className={cn('flex justify-end', enter)}>
        <Tag className={cn('max-w-[85%]', className)}>{children}</Tag>
      </div>
    )
  return (
    <Pinned pins={pins} as={as} className={className} enter={enter}>
      {children}
    </Pinned>
  )
}

function Pinned({ pins, as, className, enter, children }: { pins: Pins; as: 'div' | 'code'; className: string; enter?: string; children: ReactNode }) {
  const Tag = as as 'div'
  const pin = useRef<HTMLDivElement>(null)
  const probe = useRef<HTMLElement>(null)
  const body = useRef<HTMLDivElement>(null)
  const head = useRef<HTMLSpanElement>(null)

  // fold：比两行多出来多少，停住时往上卷这么多；tail、radius：气泡的下边距和圆角，按钮照着来，正好罩住停住时露出来的那一块；
  // cap：上圆角有多高，副本后面垫的底色垫到这里为止
  const [fit, setFit] = useState<Fit>({ fold: 0, tail: 0, cap: 0, radius: '' })
  useLayoutEffect(() => {
    const el = body.current
    const copy = head.current
    if (!el || !copy) return
    const measure = () => {
      const cs = getComputedStyle(el)
      const tail = parseFloat(cs.paddingBottom) + parseFloat(cs.borderBottomWidth)
      const over = el.getBoundingClientRect().height - copy.getBoundingClientRect().height - tail
      const next = {
        fold: over < 1 ? 0 : over,
        tail,
        cap: Math.max(parseFloat(cs.borderTopLeftRadius), parseFloat(cs.borderTopRightRadius)) || 0,
        radius: `${cs.borderTopLeftRadius} ${cs.borderTopRightRadius} ${cs.borderBottomRightRadius} ${cs.borderBottomLeftRadius}`,
      }
      setFit((f) => (f.fold === next.fold && f.tail === next.tail && f.cap === next.cap && f.radius === next.radius ? f : next))
    }
    measure()
    // 换行变了（窗口变窄、调了字号）要重量
    const ro = new ResizeObserver(measure)
    ro.observe(el)
    return () => ro.disconnect()
  }, [])

  // 停住了 = 它本来的位置已经滚出上沿（探针跟着气泡走，气泡贴在 EDGE 上时探针就在界外），而且它自己还看得见（没被下一段顶出去）
  const [stuck, setStuck] = useState(false)
  useEffect(() => {
    if (!pin.current || !probe.current) return
    let above = false
    let shown = false
    const sync = () => setStuck(above && shown)
    const offProbe = pins.watch(probe.current, (e) => {
      above = !e.isIntersecting && e.boundingClientRect.top < (e.rootBounds?.top ?? 0)
      sync()
    })
    const offPin = pins.watch(pin.current, (e) => {
      shown = e.isIntersecting
      sync()
    })
    return () => {
      offProbe()
      offPin()
    }
  }, [pins])
  useEffect(watchSelection, [])

  return (
    <div
      ref={pin}
      className={cn('rc-pin', enter)}
      style={fit.fold ? { top: -fit.fold } : undefined}
      data-stuck={stuck || undefined}
      data-long={fit.fold > 0 || undefined}
    >
      <div className="rc-pin-cell">
        <i ref={probe} aria-hidden className="rc-pin-probe" />
        <Tag ref={body} className={className}>
          {children}
        </Tag>
        {/* 没停住时它只是盖在字上的一层，点不到、选字也穿过去 */}
        <button
          type="button"
          inert={!stuck}
          className="rc-pin-head"
          style={{ '--pin-tail': `${fit.tail}px`, '--pin-cap': `${fit.cap}px`, borderRadius: fit.radius } as CSSProperties}
          onClick={() => pin.current && pins.jump(pin.current)}
          aria-label="回到这条消息"
          title="回到这条消息"
        >
          <ArrowUpIcon aria-hidden className="rc-pin-go" />
          <span className="rc-pin-clip">
            <span ref={head} aria-hidden className={cn(className, 'rc-pin-fold')}>
              {children}
            </span>
          </span>
        </button>
      </div>
    </div>
  )
}
