import { useCallback, useEffect, useMemo, useReducer, useRef, useState } from 'react'
import { toast } from 'sonner'
import { api, wsURL, type Catalog, type ChatInfo, type Entry, type Lead, type Page, type PermissionAnswer, type PermissionReq, type QueuedMsg, type Subagent, type TuiDialog } from '@/lib/api'
import { cacheOf, chatTools, loadChat, markOpen, peekChat, saveChat, type CachedChat } from '@/lib/chat-cache'
import { publishChat, type ContextUsage } from '@/lib/status'

// 一个网页对话的 WebSocket 状态机。协议见 ../../chat.go：
// 连上先收 snapshot（最后一页 Entry + 待批准的请求），之后收增量；断了就重连，重连又从 snapshot 开始，
// 所以前端不用关心断线期间漏了什么。claude 跑在 tmux 里，Entry 是服务端读它的会话文件读来的，
// 一个内容块一条（不逐字流式）；在干嘛（思考 / 跑哪个工具）由 hooks 报，跟着 state 一起来。
// 快照里的工具卡片是精简版，往上翻的更早几页、卡片全文都走 HTTP 另取。
// 上次的快照存在浏览器里（lib/chat-cache.ts）：打开就先摆出来（conn 还是 connecting，输入框不能发），连上后被真快照换掉

export type Conn = 'connecting' | 'open' | 'retrying' | 'gone'

type Result = { ok: boolean; subtype: string; cost: number; durationMs: number }

type State = {
  info?: ChatInfo
  catalog?: Catalog // 这个项目下 claude 的模型列表和斜杠命令（../../catalog.go）
  entries: Entry[]
  start: number // entries[0] 在整个对话里的下标
  more: boolean // 前面还有更早的
  lead?: Lead // entries 从一轮的中间开始时，引出这一轮的那句话（吸顶用，见 ../../session_page.go）
  pending: PermissionReq[]
  dialog?: TuiDialog // 终端里弹着的选择列表（网页上没有权限卡片时才有）
  skew: number // 服务器的钟比这台设备快多少毫秒：自动同意的倒计时按它对表
  agents: Subagent[] // 还在跑的子代理
  queue: QueuedMsg[] // 发了还没进记录的：发送中、排队中
  stderr: string[]
  live: string // 正在流式输出、还没落成完整 Entry 的文字
  suggestion: string // CLI 预测的下一句，输入框里淡色显示
  context?: ContextUsage // 上下文用量（claude 的 get_context_usage），底部状态栏显示
  baseline: number // 快照带来的到哪条为止（整个对话的下标）：之后新来的才做入场动画
  loadedOlder?: boolean // 用户手动往上翻过历史：不再自动裁剪头部条目，免得影响浏览位置
  conn: Conn
  result?: Result
  rewound?: Rewound // 回退了，那条消息交回给输入框
  errors: number // 服务器报过几次错：等着结果的按钮（回退）据此放开
}

// 回退恢复了对话：那条消息从终端输入框里拿了出来，放进网页的输入框（seq 每次都不一样，同一条再来一次也算）。
// interrupted：不是回退，是刚发出去、Claude 还没回就打断了，TUI 把它退回了输入框
export type Rewound = { index: number; text: string; seq: number; interrupted?: boolean }

type Msg =
  | {
      type: 'snapshot'
      chat: ChatInfo
      catalog?: Catalog
      suggestion?: string
      entries: Entry[]
      start?: number
      more?: boolean
      lead?: Lead | null
      pending: PermissionReq[]
      dialog?: TuiDialog | null
      skew?: number
      agents?: Subagent[]
      queue?: QueuedMsg[]
      stderr: string[]
      context?: ContextUsage | null
    }
  | { type: 'older'; before: number; page: Page }
  | { type: 'activity'; activity: string }
  | { type: 'agents'; agents: Subagent[] }
  | { type: 'queue'; queue: QueuedMsg[] }
  | { type: 'suggestion'; text: string }
  | { type: 'context'; context: ContextUsage | null }
  | { type: 'catalog'; catalog: Catalog }
  | { type: 'entry'; entry: Entry }
  | { type: 'delta'; text: string }
  | { type: 'state'; chat: ChatInfo }
  | { type: 'permission'; req: PermissionReq; skew?: number }
  | { type: 'dialog'; dialog: TuiDialog | null; skew?: number }
  | { type: 'permission_done'; id: string; chat?: ChatInfo }
  | ({ type: 'result' } & Result)
  | { type: 'stderr'; line: string }
  | { type: 'conn'; conn: Conn }
  | { type: 'reset'; snap?: CachedChat }
  | { type: 'cached'; snap: CachedChat }
  | { type: 'rewound'; index: number; text: string; interrupted?: boolean }
  | { type: 'failed' }

const initial: State = { entries: [], start: 0, more: false, pending: [], skew: 0, agents: [], queue: [], stderr: [], live: '', suggestion: '', baseline: 0, conn: 'connecting', errors: 0 }

// 从缓存搭的样子：缓存里的条目都算看过了，不做入场动画
const fromCache = (snap?: CachedChat): State => {
  if (!snap) return initial
  const { info, catalog, entries, start, more, lead, agents, context } = snap
  return { ...initial, info, catalog, entries, start, more, lead, agents: agents ?? [], context, baseline: start + entries.length }
}

// 实时长会话在内存里保留的条目上限：用户没主动往上翻历史时，超过上限按轮次边界裁掉最老的一截（start 顺移、more 置 true，往上翻照常能加载）
const LIVE_ENTRY_CAP = 500
const LIVE_ENTRY_KEEP = 350

function trimLiveEntries(entries: Entry[], start: number, more: boolean, lead: Lead | undefined, loadedOlder?: boolean) {
  if (loadedOlder || entries.length <= LIVE_ENTRY_CAP) return { entries, start, more, lead }
  const target = entries.length - LIVE_ENTRY_KEEP
  const maxCut = entries.length - 100
  let cut = -1
  for (let i = target; i < maxCut; i++) {
    const e = entries[i]
    if (e.role === 'user' && !e.mid && e.blocks.some((b) => b.t === 'text')) {
      cut = i
      break
    }
  }
  if (cut <= 0) return { entries, start, more, lead }
  return { entries: entries.slice(cut), start: start + cut, more: true, lead: undefined }
}

function reducer(s: State, m: Msg): State {
  switch (m.type) {
    case 'reset':
      return fromCache(m.snap)
    case 'cached':
      // 真快照先到了就不用缓存
      if (s.info) return s
      return fromCache(m.snap)
    case 'snapshot':
      return {
        info: m.chat,
        catalog: m.catalog ?? s.catalog,
        entries: m.entries ?? [],
        start: m.start ?? 0,
        more: !!m.more,
        lead: m.lead ?? undefined,
        pending: m.pending ?? [],
        dialog: m.dialog ?? undefined,
        skew: m.skew ?? s.skew,
        agents: m.agents ?? [],
        queue: m.queue ?? [],
        stderr: m.stderr ?? [],
        live: '',
        suggestion: m.suggestion ?? '',
        context: m.context !== undefined ? (m.context ?? undefined) : s.context,
        baseline: (m.start ?? 0) + (m.entries ?? []).length,
        loadedOlder: false,
        conn: 'open',
        rewound: s.rewound,
        errors: s.errors,
      }
    case 'older':
      // 取的时候又来了快照（重连、/clear）就作废
      if (s.start !== m.before) return s
      return { ...s, entries: [...m.page.entries, ...s.entries], start: m.page.start, more: m.page.more, lead: m.page.lead ?? undefined, loadedOlder: true }
    case 'agents':
      return { ...s, agents: m.agents ?? [] }
    case 'queue':
      return { ...s, queue: m.queue ?? [] }
    case 'activity':
      return s.info ? { ...s, info: { ...s.info, activity: m.activity } } : s
    case 'suggestion':
      return { ...s, suggestion: m.text }
    case 'context':
      return { ...s, context: m.context ?? undefined }
    case 'catalog':
      return { ...s, catalog: m.catalog }
    case 'entry': {
      // 完整的文字记录到了，流式的那段就可以收起来；用户发了新消息也意味着上一轮结束
      const clearLive = m.entry.role === 'user' || m.entry.blocks.some((b) => b.t === 'text')
      const trimmed = trimLiveEntries([...s.entries, m.entry], s.start, s.more, s.lead, s.loadedOlder)
      return {
        ...s,
        ...trimmed,
        live: clearLive ? '' : s.live,
        suggestion: m.entry.role === 'user' ? '' : s.suggestion,
        result: m.entry.role === 'user' ? undefined : s.result,
      }
    }
    case 'delta':
      return { ...s, live: s.live + m.text }
    case 'state':
      return { ...s, info: m.chat }
    case 'permission':
      // 同一个请求再来一次是它变了（点了「先别自动同意」）
      return { ...s, skew: m.skew ?? s.skew, pending: s.pending.some((p) => p.id === m.req.id) ? s.pending.map((p) => (p.id === m.req.id ? m.req : p)) : [...s.pending, m.req] }
    case 'dialog':
      return { ...s, skew: m.skew ?? s.skew, dialog: m.dialog ?? undefined }
    case 'permission_done':
      // 答掉以后的状态跟着同一条消息来：卡片没了、状态还是「等你回答」的那一下，会被当成「去终端处理」
      return { ...s, info: m.chat ?? s.info, pending: s.pending.filter((p) => p.id !== m.id) }
    case 'result':
      return { ...s, live: '', result: { ok: m.ok, subtype: m.subtype, cost: m.cost, durationMs: m.durationMs } }
    case 'stderr':
      return { ...s, stderr: [...s.stderr.slice(-99), m.line] }
    case 'conn':
      return { ...s, conn: m.conn }
    case 'rewound':
      return { ...s, rewound: { index: m.index, text: m.text, interrupted: m.interrupted, seq: (s.rewound?.seq ?? 0) + 1 } }
    case 'failed':
      return { ...s, errors: s.errors + 1 }
  }
  return s
}

const watching = () => document.visibilityState === 'visible' && document.hasFocus()

const WAIT_OPEN = 15_000 // 还没连上时要发的话最多等这么久（断线重连的间隔最长 8 秒）
const PROBE_EVERY = 30_000 // 页面开着时隔多久问一声连接还在不在
const PROBE_WAIT = 5_000 // 问了这么久没回音就当断了（经主机转到节点，平常一来一回不到半秒）
const PROBE_GAP = 2_000 // 切回页面时 visibilitychange、focus 会连着来：两次问之间至少隔这么久

export function useChat(id: string) {
  // 内存里有这个对话的缓存（打开过、或者后台预取过）就直接拿它搭第一屏
  const [state, dispatch] = useReducer(reducer, id, (id) => fromCache(peekChat(id)))
  const wsRef = useRef<WebSocket | null>(null)
  // 快照到了才算连上（conn 变 open 的那一刻）。没连上时要发的话在 waiters 里等（见 whenOpen）
  const ready = useRef(false)
  const waiters = useRef(new Set<(ok: boolean) => void>())
  const settle = (ok: boolean) => [...waiters.current].forEach((f) => f(ok))
  // 对话结束了（gone）又在同一个 tmux 名下续上了：从头再连一次（revive）
  const [gen, setGen] = useState(0)
  const revive = useCallback(() => setGen((g) => g + 1), [])

  useEffect(() => {
    let stopped = false
    let retry = 0
    let timer: ReturnType<typeof setTimeout> | undefined
    const snap = peekChat(id)
    dispatch({ type: 'reset', snap })
    if (!snap) loadChat(id).then((snap) => !stopped && snap && dispatch({ type: 'cached', snap }))
    const unmark = markOpen(id)

    // 连接自检：连接悄悄断了（电脑睡过、换了网络、代理掐了），浏览器不一定报 close —— 页面就一直停在断之前的样子，
    // 终端里（Orca、tmux）接着聊的、Claude 新回的都不来，只有刷新才好。连上就问一声 ping，回了 pong 才算服务端认这个
    // （老版本不回，就不查了）；之后回到页面（切回标签、窗口拿到焦点、网络恢复）、开着的时候每隔一阵子再问，
    // 一会儿没回音就当断了，当场重连：新连接带新快照，和刷新一样
    let pingable = false
    let probing: ReturnType<typeof setTimeout> | undefined
    let probedAt = 0
    function probe() {
      const ws = wsRef.current
      if (!pingable || probing || !ws || ws.readyState !== WebSocket.OPEN || Date.now() - probedAt < PROBE_GAP) return
      probedAt = Date.now()
      ws.send(JSON.stringify({ type: 'ping' }))
      probing = setTimeout(() => {
        probing = undefined
        if (stopped || wsRef.current !== ws) return
        ws.onclose = ws.onmessage = null
        ws.close()
        connect()
      }, PROBE_WAIT)
    }
    const onVisible = () => document.visibilityState === 'visible' && probe()
    const every = setInterval(probe, PROBE_EVERY) // 在后台也问：切回来时已经是好的

    function connect() {
      const ws = new WebSocket(wsURL(`/ws/chats/${encodeURIComponent(id)}`))
      wsRef.current = ws
      ready.current = false
      pingable = false
      clearTimeout(probing)
      probing = undefined
      ws.onopen = () => {
        retry = 0
        sendPresence()
        ws.send(JSON.stringify({ type: 'ping' }))
      }
      ws.onmessage = (e) => {
        let msg: any
        try {
          msg = JSON.parse(e.data)
        } catch {
          return
        }
        if (!msg || typeof msg !== 'object') return
        if (msg.type === 'pong') {
          pingable = true
          clearTimeout(probing)
          probing = undefined
          return
        }
        // 带着服务器时刻的消息：换算成两边的钟差多少，倒计时用
        if (typeof msg.now === 'number') msg.skew = msg.now - Date.now()
        if (msg.type === 'error') {
          toast.error(msg.message)
          dispatch({ type: 'failed' })
        } else if (msg.type === 'notice') toast.info(msg.message, { duration: 10_000 })
        else if (msg.type === 'closed') {
          stopped = true
          dispatch({ type: 'conn', conn: 'gone' })
          settle(false)
        } else {
          dispatch(msg)
          if (msg.type === 'snapshot') {
            ready.current = true
            settle(true)
          }
        }
      }
      ws.onclose = async () => {
        ready.current = false
        if (stopped) return
        wsRef.current = null
        // 先确认对话还在：tmux 会话关了（/exit、结束对话）就别无限重连
        const exists = await api<ChatInfo[]>('/api/chats')
          .then((list) => list.some((c) => c.id === id))
          .catch(() => true)
        if (stopped) return
        if (!exists) {
          settle(false)
          return dispatch({ type: 'conn', conn: 'gone' })
        }
        dispatch({ type: 'conn', conn: 'retrying' })
        timer = setTimeout(connect, Math.min(500 * 2 ** retry++, 8000))
      }
    }
    // 告诉服务端这个页面是不是在前台：有人盯着这个对话就不发通知（见 ../../../notify.go）
    function sendPresence() {
      const ws = wsRef.current
      if (ws?.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: 'presence', visible: watching() }))
    }
    const events = ['visibilitychange', 'focus', 'blur'] as const
    events.forEach((e) => (e === 'visibilitychange' ? document : window).addEventListener(e, sendPresence))
    const back = ['visibilitychange', 'focus', 'online', 'pageshow'] as const
    back.forEach((e) => (e === 'visibilitychange' ? document : window).addEventListener(e, onVisible))
    connect()
    return () => {
      stopped = true
      unmark()
      clearTimeout(timer)
      clearTimeout(probing)
      clearInterval(every)
      events.forEach((e) => (e === 'visibilitychange' ? document : window).removeEventListener(e, sendPresence))
      back.forEach((e) => (e === 'visibilitychange' ? document : window).removeEventListener(e, onVisible))
      wsRef.current?.close()
      wsRef.current = null
      ready.current = false
      settle(false)
    }
  }, [id, gen])

  // 连着的时候，需要落盘的字段变了才（隔一秒）存一份，流式 delta / 建议字 / 临时队列不触发重复写 IndexedDB。
  // 切走的时候还没存的那点变化当场存掉
  const dirty = useRef<CachedChat | null>(null)
  const { conn, info, catalog, entries, start, more, lead, agents, context } = state
  useEffect(() => {
    if (conn !== 'open' || !info) return
    const snap = cacheOf({ info, catalog, entries, start, more, lead, agents, context })
    dirty.current = snap
    const t = setTimeout(() => {
      dirty.current = null
      saveChat(id, snap)
    }, 1000)
    return () => clearTimeout(t)
  }, [id, conn, info, catalog, entries, start, more, lead, agents, context])
  useEffect(
    () => () => {
      if (dirty.current) saveChat(id, dirty.current)
      dirty.current = null
    },
    [id],
  )

  const loadOlder = useCallback(async (before: number) => {
    const page = await api<Page>(`/api/chats/${encodeURIComponent(id)}/entries?before=${before}`)
    dispatch({ type: 'older', before, page })
  }, [id])
  const tools = useMemo(() => chatTools(id), [id])

  // 底部状态栏（App 里常驻）按路由里的对话 ID 取实时状态
  useEffect(() => {
    publishChat(id, {
      context: state.context,
      activity: state.info?.activity,
      agent: state.info?.agent,
      title: state.info?.title,
      agents: state.agents,
      skew: state.skew,
    })
  }, [id, state.context, state.info?.activity, state.info?.agent, state.info?.title, state.agents, state.skew])

  const send = useCallback((msg: object) => {
    const ws = wsRef.current
    if (!ws || ws.readyState !== WebSocket.OPEN) {
      toast.error('连接还没恢复，稍等一下')
      return false
    }
    ws.send(JSON.stringify(msg))
    return true
  }, [])

  // 还没连上（刚切过来、摆的是缓存；断了正在重连）就等连上，到了 true，等不到 false
  const whenOpen = useCallback(() => {
    if (ready.current && wsRef.current?.readyState === WebSocket.OPEN) return Promise.resolve(true)
    return new Promise<boolean>((resolve) => {
      const done = (ok: boolean) => {
        clearTimeout(t)
        waiters.current.delete(done)
        resolve(ok)
      }
      const t = setTimeout(() => done(false), WAIT_OPEN)
      waiters.current.add(done)
    })
  }, [])
  // 发消息（输入框、快捷命令）：没连上也能点，连上了马上发出去，不用盯着「同步中」等它好了再点一次。
  // now = 立即发送（Ctrl+Enter）：Claude 在忙的话不等它做完手上这一步，连同排着的现在就送到（../../queue.go）
  const sendText = useCallback(
    async (text: string, attachments: string[] = [], opts?: { now?: boolean }) => {
      if (!(await whenOpen())) {
        toast.error('一直没连上，这条没发出去')
        return false
      }
      return send({ type: 'send', text, attachments, ...(opts?.now && { now: true }) })
    },
    [send, whenOpen],
  )
  // 排着的现在就送到（输入框空着按 Ctrl+Enter、排队气泡下面的「立即发送」）
  const sendNow = useCallback(() => send({ type: 'send_now' }), [send])
  const answer = useCallback((a: PermissionAnswer) => send({ type: 'permission', ...a }), [send])
  // 终端里弹着的选择列表：选第几项；先别自动同意（权限卡片的也走这个）
  const chooseDialog = useCallback((id: string, option: number) => send({ type: 'dialog', id, option }), [send])
  const hold = useCallback((id: string) => void send({ type: 'hold', id }), [send])
  const interrupt = useCallback(() => send({ type: 'interrupt' }), [send])
  // 连接断了、正等着自动重试（../../auto_retry.go）：不等了，现在就试 / 不用替我试了
  const retryNow = useCallback(() => send({ type: 'retry_now' }), [send])
  const retryCancel = useCallback(() => send({ type: 'retry_cancel' }), [send])
  const setModel = useCallback((model: string) => send({ type: 'set_model', model }), [send])
  const setMode = useCallback((mode: string) => send({ type: 'set_mode', mode }), [send])
  const setEffort = useCallback((effort: string) => send({ type: 'set_effort', effort }), [send])
  const setUltracode = useCallback((on: boolean) => send({ type: 'set_ultracode', on }), [send])
  // 回退到第 index 条消息之前（../../rewind.go）：终端里打开回退列表挪到那条，确认框会作为 dialog（kind=rewind）推过来
  const rewind = useCallback((index: number) => send({ type: 'rewind', index }), [send])
  const rewindCancel = useCallback(() => send({ type: 'rewind_cancel' }), [send])
  // 告诉服务端有人看过了：「已完成」转「空闲」。不走 send()，没连上就算了，不弹提示
  const seen = useCallback(() => {
    if (wsRef.current?.readyState === WebSocket.OPEN) wsRef.current.send(JSON.stringify({ type: 'seen' }))
  }, [])

  return { ...state, loadOlder, tools, sendText, sendNow, answer, chooseDialog, hold, interrupt, retryNow, retryCancel, setModel, setMode, setEffort, setUltracode, rewind, rewindCancel, seen, revive }
}
