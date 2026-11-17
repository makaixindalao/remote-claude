import { useEffect, useRef, useSyncExternalStore } from 'react'
import type { AgentStatus, TmuxSession } from '@/lib/api'

// 对话列表（侧栏、首页，别的机器上的那几组也是）自动排的顺序：
//   要你处理的（等你回答，然后是出错的）→ 在干活的（运行中、后台运行中）→ 做完还没看的 → 空闲的
// 同一档里，刚变成这个状态的在前（since：进入当前状态的时间）—— 刚来问你的、刚做完的总在那一档最上面。
// 不按「最后有动静」排：在跑的每次轮询都在变，几行会来回换位置
const rank: Record<AgentStatus, number> = { waiting: 0, error: 1, running: 2, background: 3, done: 4, idle: 5 }

type Sortable = Pick<TmuxSession, 'name' | 'status' | 'since' | 'lastActive' | 'used'>

const tier = (t: Sortable) => (t.status ? rank[t.status] : 6) // 没报状态的（老版本的节点）垫底
// 空闲的那一档按最后一次用它排（有人操作、打开看过、状态变过，见 ../../../term.go 的 Used）：刚用过的在前，折叠时留下的就是它们（见 foldChats）。
// 老版本的节点不报 used，照旧按 since
const at = (t: Sortable) => (t.status === 'idle' ? t.used : undefined) ?? t.since ?? t.lastActive ?? 0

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

// ---- 折叠：每台机器的对话列表，停着的多了收起来（侧栏） ----
// 活跃的（除了空闲都算：要你处理的、在跑的、后台在跑的、做完的、出错的）全摆出来；不满 4 个，用最近用过的空闲对话补到 4 个；
// 剩下的空闲对话收起来，点一下展开。没报状态的（老版本的节点）当空闲的算。
// list 是排好的（空闲的按最近用过在前，见上）；keep：开着的那一个，收起来的里面有它也照样摆出来

export const SHOWN_MIN = 4

export function foldChats<T extends Sortable>(list: T[], keep?: (t: T) => boolean) {
  let room = SHOWN_MIN - list.filter((t) => t.status && t.status !== 'idle').length
  const shown: T[] = []
  const folded: T[] = []
  for (const t of list) {
    if (t.status && t.status !== 'idle') shown.push(t)
    else if (room > 0) {
      room--
      shown.push(t)
    } else (keep?.(t) ? shown : folded).push(t)
  }
  return { shown, folded }
}

// 哪几台机器（host，见 lib/host.ts）的对话列表展开了：这一页开着期间记着（手机上侧栏关了再开还是展开的），刷新后又自动收起
const unfolded = new Set<string>()
const foldSubs = new Set<() => void>()

export function useUnfolded(host: string) {
  const open = useSyncExternalStore(
    (f) => {
      foldSubs.add(f)
      return () => void foldSubs.delete(f)
    },
    () => unfolded.has(host),
  )
  const setOpen = (on: boolean) => {
    if (on) unfolded.add(host)
    else unfolded.delete(host)
    foldSubs.forEach((f) => f())
  }
  return [open, setOpen] as const
}
