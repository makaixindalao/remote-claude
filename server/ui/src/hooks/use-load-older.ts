import { useCallback, useEffect, useLayoutEffect, useRef, useState, type RefObject } from 'react'
import { naturalOffset, naturalTop, type JumpTarget } from '@/components/pin'

export type LoadOlderPins = {
  isJumping: () => boolean
  realign: () => boolean
  onJumpTarget: (cb: (target: JumpTarget) => void) => () => void
}

type Anchor =
  | { mode: 'pin'; pin: HTMLElement }
  | { mode: 'to-bottom' }
  | { mode: 'el'; el: HTMLElement; offset: number; sticky: boolean; fromBottom: number }
  | { mode: 'bottom'; fromBottom: number }

function captureAnchor(el: HTMLElement): Anchor {
  const rootTop = el.getBoundingClientRect().top
  const fromBottom = el.scrollHeight - el.scrollTop
  const gapBtn = el.querySelector<HTMLElement>('[data-load-older="between"]')
  if (gapBtn && gapBtn.getBoundingClientRect().top > rootTop + 20) {
    // 正在看顶部的 lead 消息（「加载中间的记录」就在视口内）：直接锚定 lead 元素自身的自然文档流位置
    // （优先 .rc-pin，纯附件 lead 回退到 [data-user-anchor]）。无论新页插在下方还是跨过 lead 插到上方，都停在 lead 上。
    const beforeGap = (node: Element) => (node.compareDocumentPosition(gapBtn) & Node.DOCUMENT_POSITION_FOLLOWING) !== 0
    const leadPins = [...el.querySelectorAll<HTMLElement>('.rc-pin')].filter(beforeGap)
    const leadPin = leadPins[leadPins.length - 1]
    if (leadPin) {
      return { mode: 'el', el: leadPin, offset: naturalOffset(el, leadPin), sticky: true, fromBottom }
    }
    const leadAttachments = [...el.querySelectorAll<HTMLElement>('[data-user-anchor]')].filter(beforeGap)
    const leadAtt = leadAttachments[leadAttachments.length - 1]
    if (leadAtt) {
      return { mode: 'el', el: leadAtt, offset: leadAtt.getBoundingClientRect().top - rootTop, sticky: false, fromBottom }
    }
  }
  const rows = el.querySelectorAll<HTMLElement>('[data-transcript-row]')
  let chosen: HTMLElement | null = null
  for (const r of rows) {
    if (gapBtn && (gapBtn.compareDocumentPosition(r) & Node.DOCUMENT_POSITION_FOLLOWING) === 0) continue
    if (!chosen) chosen = r
    if (r.getBoundingClientRect().top >= rootTop - 4) {
      chosen = r
      break
    }
  }
  if (chosen) return { mode: 'el', el: chosen, offset: chosen.getBoundingClientRect().top - rootTop, sticky: false, fromBottom }
  return { mode: 'bottom', fromBottom }
}

// 打开会话只拿了最后一页。往上翻到离顶部不远就要更早的一页，插到上面以后把滚动位置挪回原处，
// 正在看的内容不跳。内容不满一屏时也接着要，直到填满或者到头。
// 点吸顶消息往回跳（pins）期间不中途截断平滑滚动；若有已在途请求返回，始终以目标消息为锚点，不被旧锚点拉回。
//
// start：当前最早那条的下标；more：前面还有没有；load(before)：要 before 之前的一页并插进去
export function useLoadOlder(
  scrollRef: RefObject<HTMLElement | null>,
  start: number | undefined,
  more: boolean,
  load: (before: number) => Promise<void>,
  pins?: LoadOlderPins,
  isAtBottom?: () => boolean,
) {
  const [loading, setLoading] = useState(false)
  const busy = useRef(false)
  const anchor = useRef<Anchor | null>(null)
  const reqStart = useRef<number | undefined>(undefined)
  const reqSeq = useRef(0)
  const loadRef = useRef(load)
  loadRef.current = load
  const pinsRef = useRef(pins)
  pinsRef.current = pins
  const isAtBottomRef = useRef(isAtBottom)
  isAtBottomRef.current = isAtBottom

  // 只要还有待 React 提交消费的锚点（含网络在途及 Promise 落定到提交的窗口），同步响应跳转开始 / 取消 / 回到底部
  useEffect(() => {
    if (!pins) return
    return pins.onJumpTarget((target) => {
      if (!anchor.current) return
      if (target === 'bottom') {
        anchor.current = { mode: 'to-bottom' }
      } else if (target) {
        anchor.current = { mode: 'pin', pin: target }
      } else {
        const el = scrollRef.current
        if (el) anchor.current = captureAnchor(el)
      }
    })
  }, [pins, scrollRef])

  const trigger = useCallback(() => {
    const el = scrollRef.current
    if (!el || busy.current || !more || start === undefined) return
    busy.current = true
    setLoading(true)
    const seq = ++reqSeq.current
    reqStart.current = start
    anchor.current = captureAnchor(el)
    loadRef.current(start)
      .catch(() => {
        if (reqSeq.current === seq) {
          anchor.current = null
          reqStart.current = undefined
        }
      })
      .finally(() => {
        busy.current = false
        setLoading(false)
      })
  }, [scrollRef, start, more])

  // 插入更早一页后恢复视口：依赖 [scrollRef, start, loading]，严格跟随 React 提交周期清理与消费锚点
  useLayoutEffect(() => {
    const el = scrollRef.current
    if (!el || !anchor.current || reqStart.current === undefined) return
    if (start !== undefined && start < reqStart.current) {
      const saved = anchor.current
      anchor.current = null
      reqStart.current = undefined
      if (pinsRef.current?.realign()) return
      // 显式点吸顶消息的跳转优先于贴底判断，避免短对话跳转落点近底时被拉回底部
      if (saved.mode === 'pin') {
        if (saved.pin.isConnected) el.scrollTop = naturalTop(el, saved.pin)
        return
      }
      // 显式回到底部或人正贴在最底部（如打开带 lead 的短对话自动补页）时保持贴底，不往回拉到顶部
      if (saved.mode === 'to-bottom' || isAtBottomRef.current?.()) {
        el.scrollTop = el.scrollHeight
        return
      }
      if (saved.mode === 'el' && saved.el.isConnected) {
        const curOffset = saved.sticky
          ? naturalOffset(el, saved.el)
          : saved.el.getBoundingClientRect().top - el.getBoundingClientRect().top
        const delta = curOffset - saved.offset
        if (Math.abs(delta) > 0.5) el.scrollTop += delta
      } else {
        el.scrollTop = el.scrollHeight - saved.fromBottom
      }
      return
    }
    // 请求已提交结束（loading=false）但未产生更早的 start（被快照重置丢弃等），释放过期锚点
    if (!loading) {
      anchor.current = null
      reqStart.current = undefined
    }
  }, [scrollRef, start, loading])

  useEffect(() => {
    const el = scrollRef.current
    if (!el) return
    let prevTop = el.scrollTop
    const onScroll = () => {
      const top = el.scrollTop
      const movingUp = top < prevTop
      prevTop = top
      // 有待消费的分页锚点且用户在手动滚动时实时重采锚点（包含跨过 gap 的模式切换），避免页回来后把人拽回旧位置；
      // 正在执行「回到最下面」向下平滑滚动时保留 to-bottom 意图，仅在用户主动向上回滚时覆盖
      if (anchor.current && !pinsRef.current?.isJumping()) {
        if (anchor.current.mode !== 'to-bottom' || movingUp) {
          anchor.current = captureAnchor(el)
        }
        return
      }
      if (pinsRef.current?.isJumping()) return
      if (top < 600 && movingUp) trigger()
    }
    // 仅在容器可见且内容不满一屏时自动补拉，避免跳到顶部 lead 或隐藏容器时连环加载
    if (!pinsRef.current?.isJumping() && el.clientHeight > 0 && el.scrollHeight <= el.clientHeight + 600) trigger()
    el.addEventListener('scroll', onScroll, { passive: true })
    return () => el.removeEventListener('scroll', onScroll)
  }, [scrollRef, trigger])

  return { loading, trigger }
}
