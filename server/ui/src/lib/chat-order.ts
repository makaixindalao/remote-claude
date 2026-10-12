import { useEffect, useRef, useSyncExternalStore } from 'react'
import type { AgentStatus, TmuxSession } from '@/lib/api'

// 对话列表（侧栏、首页，别的机器上的那几组也是）自动排的顺序：
//   要你处理的（等你回答，然后是出错的）→ 在干活的（运行中、后台运行中）→ 做完还没看的 → 空闲的
// 同一档里，刚变成这个状态的在前（since：进入当前状态的时间）—— 刚来问你的、刚做完的总在那一档最上面。
// 不按「最后有动静」排：在跑的每次轮询都在变，几行会来回换位置
const rank: Record<AgentStatus, number> = { waiting: 0, error: 1, running: 2, background: 3, done: 4, idle: 5 }

type Sortable = Pick<TmuxSession, 'name' | 'status' | 'since' | 'lastActive'>

const tier = (t: Sortable) => (t.status ? rank[t.status] : 6) // 没报状态的（老版本的节点）垫底
const at = (t: Sortable) => t.since ?? t.lastActive ?? 0

export function sortChats<T extends Sortable>(list: T[]): T[] {
  return [...list].sort((a, b) => tier(a) - tier(b) || at(b) - at(a) || a.name.localeCompare(b.name))
}

// 正在改名、开着「…」菜单时先不挪：那一行一换位置，输入框就失焦（当成改完了），菜单跟着跳。完事了再排。
// 全页共用一个数：哪一处在忙，所有的对话列表都先停着
let holds = 0
const subs = new Set<() => void>()
const subscribe = (f: () => void) => {
  subs.add(f)
  return () => void subs.delete(f)
}
const bump = (n: number) => {
  holds += n
  subs.forEach((f) => f())
}

export function useHoldOrder(on: boolean) {
  useEffect(() => {
    if (!on) return
    bump(1)
    return () => bump(-1)
  }, [on])
}

// 排好的列表。停着的时候（见上）照上一次摆出来的顺序，这期间新冒出来的接在后面
export function useChatOrder<T extends Sortable>(list: T[]): T[] {
  const held = useSyncExternalStore(subscribe, () => holds > 0)
  const shown = useRef<string[]>([])
  let out = sortChats(list)
  if (held) {
    const was = new Map(shown.current.map((name, i) => [name, i]))
    out = out.sort((a, b) => (was.get(a.name) ?? was.size) - (was.get(b.name) ?? was.size))
  }
  useEffect(() => {
    shown.current = out.map((t) => t.name)
  })
  return out
}
