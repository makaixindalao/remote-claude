import { useSyncExternalStore } from 'react'
import type { Machine, PinnedChat, TmuxSession } from '@/lib/api'
import { HOST } from '@/lib/host'

// 置顶的对话（后端见 ../../pins.go）：侧栏最上面那一组「置顶」，顺序是你自己摆的 —— 不跟着状态排
// （lib/chat-order.ts 排的是下面按机器分的那几组）。哪台机器上的对话都能置顶，所以一条记的是「机器 + tmux 会话名」；
// 名单存在主机上，手机和电脑是同一份。
// 桌面上把侧栏里的对话拖进那一组就置顶，拖到两行之间就插在那儿；手机上没有拖，用行尾「…」里的「置顶」。
// 这里是不认 React 的那几样：比对、拖动时 dataTransfer 里带的那一项、正在拖哪个对话、名单里哪几条还在

export const samePin = (a: PinnedChat, b: PinnedChat) => a.host === b.host && a.name === b.name
export const isPinned = (pins: PinnedChat[], p: PinnedChat) => pins.some((x) => samePin(x, p))
export const pinKey = (p: PinnedChat) => `${p.host}/${p.name}`

// 拖动时 dataTransfer 里带的那一项。dragover 的时候只看得见有哪些类型（看不见内容），
// 所以「拖的是不是对话」靠类型认，是哪个对话松手才读得到。
// 同一次拖动页面里还有别的接法 —— 拖到分栏里打开（components/panes.tsx 的 application/x-rcweb-route），各认自己那一项
const MIME = 'application/x-rcweb-chat'

export const hasChatDrag = (dt: DataTransfer | null) => !!dt?.types.includes(MIME)

export function readChatDrag(dt: DataTransfer): PinnedChat | undefined {
  try {
    const p = JSON.parse(dt.getData(MIME)) as Partial<PinnedChat>
    return typeof p?.name === 'string' ? { host: typeof p.host === 'string' ? p.host : '', name: p.name } : undefined
  } catch {
    return undefined
  }
}

// 正在拖哪个对话：拖起来整个侧栏都知道（置顶那一组亮起来当落点）。从别的窗口拖进来的这里是空的，
// 落点那一组自己的 dragover 照样认（hasChatDrag）
let dragging: PinnedChat | null = null
const subs = new Set<() => void>()

export function setChatDrag(p: PinnedChat | null) {
  if (p === dragging) return
  dragging = p
  subs.forEach((f) => f())
}

export function startChatDrag(dt: DataTransfer, p: PinnedChat) {
  dt.setData(MIME, JSON.stringify(p))
  setChatDrag(p)
}

export const useChatDrag = () =>
  useSyncExternalStore(
    (cb) => {
      subs.add(cb)
      return () => void subs.delete(cb)
    },
    () => dragging,
  )

// 置顶名单里的一条，连上它现在的样子
export type PinnedItem = {
  pin: PinnedChat
  chat: TmuxSession
  host?: string // 别的机器上的才有（照侧栏的规矩，那几行只是过去的入口，见 components/app-sidebar.tsx 的 TmuxItem）
  device?: string // 行里写着是哪台机器的；只连着一台时不写
}

// 名单上的对话现在都在不在：现在看的这台在 tmux 列表里，别的机器的在机器列表里（components/machines.tsx）。
// 没找着的（结束了、那台机器还没连上）这一次不摆出来，名单不动
export function pinnedChats(pins: PinnedChat[], here: TmuxSession[], machines: Machine[]): PinnedItem[] {
  const named = machines.length > 1 // 只有一台机器时页面上不提「机器」这回事
  return pins.flatMap((pin) => {
    const remote = pin.host !== HOST
    const m = machines.find((x) => x.host === pin.host)
    const list = remote ? (m?.online ? m.sessions : null) : here
    const chat = list?.find((t) => t.name === pin.name)
    if (!chat) return []
    return [{ pin, chat, host: remote ? pin.host : undefined, device: named ? m?.name || pin.host || '主机' : undefined }]
  })
}

// 名单里确实没了的那几条（对话结束了、删了）。known：哪台机器上现在有哪些 tmux 会话，只放拿得准的
// （服务器答过了、那台机器连着、会话列表也到了）。拿不准的一律留着 —— 机器重启后自动续上的对话
// （../../boot_restore.go）还是原来的会话名，接着置顶
export function prunePins(pins: PinnedChat[], known: Map<string, string[]>) {
  return pins.filter((p) => !known.has(p.host) || known.get(p.host)!.includes(p.name))
}
