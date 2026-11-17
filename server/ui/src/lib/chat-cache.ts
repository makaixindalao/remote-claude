import { saysSomething } from '@/components/transcript'
import type { Catalog, ChatInfo, Entry, Lead, Subagent } from '@/lib/api'
import { readBig, writeBig } from '@/lib/cache'
import { HOST, hostPath } from '@/lib/host'
import type { ContextUsage } from '@/lib/status'
import { toolDetails, type ToolDetails } from '@/lib/tool-details'

// 网页对话的快照在浏览器里存两层：IndexedDB（lib/cache.ts，关了页面还在）和这里的内存（同步就拿得到）。
// 切到一个对话时第一屏直接用内存里的搭，不用等 IndexedDB，也就不会先闪一下「连接中」。
// 每台机器各一份（键里带着是哪台），dev 上的、节点上的一样存；没打开过、或者上次存了以后又变过的，
// 后台会预先拉下来（lib/chat-prefetch.ts），所以切到哪个对话都是马上有内容，连上服务器后再换成最新的

// 存进浏览器的那份：待批准的请求、终端里弹着的框不存（过时了点不得），条数封顶
export type CachedChat = {
  info?: ChatInfo
  catalog?: Catalog
  entries: Entry[]
  start: number
  more: boolean
  lead?: Lead // 见 hooks/use-chat.ts
  agents: Subagent[]
  context?: ContextUsage
  at?: number // 什么时候从服务器拿到的（毫秒），预取据此看过时了没有。老版本存的没有
}

const CACHED_ENTRIES = 200
const MEM_MAX = 40 // 内存里留几个对话：两台机器上开着的对话一般都放得下

export function cacheOf(s: Omit<CachedChat, 'at'>): CachedChat {
  const cut = Math.max(0, s.entries.length - CACHED_ENTRIES)
  // 截掉了前面一截，留下的从一轮中间开始：引出这一轮的那句话可能在截掉的那截里
  let lead = s.lead
  if (cut > 0 && saysSomething(s.entries[cut])) lead = undefined
  else
    for (let i = cut - 1; i >= 0; i--)
      if (saysSomething(s.entries[i])) {
        lead = { index: s.start + i, entry: s.entries[i] }
        break
      }
  return {
    info: s.info,
    catalog: s.catalog,
    entries: s.entries.slice(cut),
    start: s.start + cut,
    more: s.more || cut > 0,
    lead,
    agents: s.agents,
    context: s.context,
    at: Date.now(),
  }
}

const memKey = (host: string, id: string) => `${host}\n${id}`

// 按最近用过排：Map 按插入顺序，用一次就挪到最后，挤掉最前面的
function lru<T>(max: number) {
  const m = new Map<string, T>()
  return {
    get(k: string) {
      const v = m.get(k)
      if (v !== undefined) {
        m.delete(k)
        m.set(k, v)
      }
      return v
    },
    set(k: string, v: T) {
      m.delete(k)
      m.set(k, v)
      if (m.size > max) m.delete(m.keys().next().value!)
    },
    has: (k: string) => m.has(k),
    clear: () => m.clear(),
  }
}

const mem = lru<CachedChat>(MEM_MAX)

// peekChat：内存里有就同步给，没有就是 undefined（再去 loadChat 问 IndexedDB）
export const peekChat = (id: string, host = HOST) => mem.get(memKey(host, id))

export async function loadChat(id: string, host = HOST): Promise<CachedChat | undefined> {
  const k = memKey(host, id)
  const hit = mem.get(k)
  if (hit) return hit
  const got = await readBig<CachedChat>(`chat:${id}`, host)
  if (!got?.info) return undefined
  if (!mem.has(k)) mem.set(k, got) // 等的时候已经存进来更新的了（对话页、预取）就用那份
  return mem.get(k)
}

export function saveChat(id: string, snap: CachedChat, host = HOST) {
  mem.set(memKey(host, id), snap)
  void writeBig(`chat:${id}`, snap, host)
}

// 正开着的对话（分栏里同一个可以开两栏）：页面自己连着、自己存，预取跳过它们
const open = new Map<string, number>()

export function markOpen(id: string, host = HOST) {
  const k = memKey(host, id)
  open.set(k, (open.get(k) ?? 0) + 1)
  return () => {
    const n = (open.get(k) ?? 1) - 1
    if (n > 0) open.set(k, n)
    else open.delete(k)
  }
}

export const isOpen = (id: string, host: string) => open.has(memKey(host, id))

// 工具卡片的全文按对话各留一份，切走再切回来还在，不用再显示「加载中」
const tools = lru<ToolDetails>(MEM_MAX)

export function chatTools(id: string, host = HOST) {
  const k = memKey(host, id)
  let t = tools.get(k)
  if (!t) {
    t = toolDetails(hostPath(`/api/chats/${encodeURIComponent(id)}/tools?`, host), { hub: true })
    tools.set(k, t)
  }
  return t
}

// 退出登录时和 clearCache 一起调：内存里的也不留
export function forgetChats() {
  mem.clear()
  tools.clear()
}
