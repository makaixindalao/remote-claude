import type { Catalog, ChatInfo, Entry, Lead, Subagent, TmuxSession } from '@/lib/api'
import { cacheOf, chatTools, isOpen, loadChat, saveChat, type CachedChat } from '@/lib/chat-cache'
import { hostPath } from '@/lib/host'
import type { ContextUsage } from '@/lib/status'
import { getView } from '@/lib/view'

// 后台预取：每台机器（dev 自己和连上来的节点）上能当网页对话打开的 tmux 会话，没缓存过的、存了以后又有动静的，
// 挨个开一下它的 WebSocket，拿到第一条（快照）就关，存进浏览器（lib/chat-cache.ts）。切到哪个对话第一屏都是现成的，
// 节点上的对话经主机转一道、开连接要多等一秒左右，也不用干等着。
// 一次只拉一个，页面在后台时不拉；正开着的对话页自己连着、自己存，跳过。
// 服务端开一下快照只是看：不报「有人在看」（不影响通知）、不算看过（「已完成」不会变「空闲」）

export type ChatSource = { host: string; session: TmuxSession }

const RUNNING_EVERY = 30_000 // 正在跑的对话一直在变：最多隔这么久拉一次
const MISMATCH_EVERY = 60_000 // 缓存里的状态和列表里的对不上（又没见它变过）：隔这么久再拉一次，免得一直对不上就一直拉
const SKEW = 10_000 // 状态变化的时间是服务器的钟，缓存的时间是浏览器的钟：差个几秒也当作是存了以后才变的
const TIMEOUT = 20_000
const GAP = 200 // 两次之间歇一下，别一口气把节点的连接占满

type Snapshot = { chat: ChatInfo; catalog?: Catalog; entries?: Entry[]; start?: number; more?: boolean; lead?: Lead | null; agents?: Subagent[]; context?: ContextUsage | null }

const key = (host: string, id: string) => `${host}\n${id}`
const queue = new Map<string, ChatSource>()
// 上次看到的状态（状态 + 进入它的时间）：变了就是有新东西
const lastSig = new Map<string, string>()
let busy = false

// prefetchChats：机器列表 / tmux 列表刷新了就调，列表里的对话按需排进去
export function prefetchChats(list: ChatSource[]) {
  for (const c of list) if (c.session.chat) queue.set(key(c.host, c.session.name), c)
  void pump()
}

// 退出登录时调
export function stopPrefetch() {
  queue.clear()
  lastSig.clear()
}

async function pump() {
  if (busy) return
  busy = true
  try {
    while (queue.size && document.visibilityState === 'visible') {
      const [k, { host, session: s }] = queue.entries().next().value!
      queue.delete(k)
      const sig = `${s.status ?? ''}|${s.since ?? 0}`
      const prev = lastSig.get(k)
      lastSig.set(k, sig)
      if (isOpen(s.name, host)) continue
      const cached = await loadChat(s.name, host)
      if (!stale(cached, s, prev === undefined ? undefined : prev !== sig)) continue
      const snap = await fetchSnapshot(host, s.name)
      if (!snap || isOpen(s.name, host)) continue // 拉的时候被打开了：页面那份更新
      const c = cacheOf({
        info: snap.chat,
        catalog: snap.catalog ?? cached?.catalog,
        entries: snap.entries ?? [],
        start: snap.start ?? 0,
        more: !!snap.more,
        lead: snap.lead ?? undefined,
        agents: snap.agents ?? [],
        context: snap.context !== undefined ? (snap.context ?? undefined) : cached?.context,
      })
      saveChat(s.name, c, host)
      preloadTools(host, s.name, c.entries)
      await new Promise((r) => setTimeout(r, GAP))
    }
  } finally {
    busy = false
  }
}

// changed：这次打开页面以后看见过它的状态变了没有（undefined = 头一回看见，只能拿时间比）
function stale(c: CachedChat | undefined, s: TmuxSession, changed: boolean | undefined) {
  if (!c?.at) return true
  const age = Date.now() - c.at
  if (changed ?? ((s.since ?? 0) > c.at - SKEW)) return true
  if (s.status === 'running') return age > RUNNING_EVERY
  return c.info?.status !== s.status && age > MISMATCH_EVERY
}

function fetchSnapshot(host: string, id: string) {
  return new Promise<Snapshot | undefined>((resolve) => {
    const proto = location.protocol === 'https:' ? 'wss' : 'ws'
    let ws: WebSocket
    try {
      ws = new WebSocket(`${proto}://${location.host}${hostPath(`/ws/chats/${encodeURIComponent(id)}`, host)}`)
    } catch {
      return resolve(undefined)
    }
    const done = (v?: Snapshot) => {
      clearTimeout(timer)
      ws.onmessage = ws.onclose = ws.onerror = null
      ws.close()
      resolve(v)
    }
    const timer = setTimeout(() => done(), TIMEOUT)
    // 服务端连上先发快照（../../chat.go 的 handleChatWS）
    ws.onmessage = (e) => {
      try {
        const m = JSON.parse(e.data)
        done(m.type === 'snapshot' && m.chat ? m : undefined)
      } catch {
        done()
      }
    }
    ws.onerror = ws.onclose = () => done()
  })
}

// 「逐个展开」模式下打开对话，每张工具卡片都要取全文：一起先取了（lib/chat-cache.ts 按对话留着）
function preloadTools(host: string, id: string, entries: Entry[]) {
  if (getView().tools !== 'expanded') return
  const tools = chatTools(id, host)
  for (const e of entries) for (const b of e.blocks) if (b.t === 'tool_use' && b.lazy && b.id) void tools.load(b.id)
}
