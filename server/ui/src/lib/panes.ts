import { createContext, useContext, useEffect, useSyncExternalStore } from 'react'
import { HOST, hostKey, hostOf, onHostChange } from '@/lib/host'
import { dirOf, insert, leaves, moveDivider, neighbors, remove, sizeAfterInsert, swapIn, validTree, type Divider, type Node, type Side } from '@/lib/pane-tree'
import { navigate as go, parseHash } from '@/lib/route'

// 分栏：页面像 ghostty 的终端那样左右、上下拆成几栏，每一栏各开各的页面（对话、终端、会话记录…）。
// 布局是一棵树（lib/pane-tree.ts），这里管它的状态：每一栏开着哪一页、当前是哪一栏、放大了没有。
//
// 地址栏里写的是当前这一栏的地址。所以页面里原来那些东西都不用改：链接、侧栏、通知点了是换地址，
// 换的就是当前这一栏（点哪一栏哪一栏先成为当前栏）；刷新、前进后退、把链接发到手机上也都照旧。
// 例外是「等请求回来再跳」的（发出第一条消息后跳到新对话）：那时当前栏可能已经换了，用 usePaneNavigate 指名跳自己这一栏。
// 整个布局按标签页存在 sessionStorage 里（每台机器各一份）：刷新还在，新开的标签页从一栏开始

export type Zone = Side | 'center'

export type Layout = {
  root: Node
  hash: Record<string, string> // 每一栏开着哪一页（#/…，和地址栏里是同一个写法）
  focus: string // 当前栏
  recent: string[] // 最近用过的栏，新的在前：关掉当前栏回到上一个，按方向换栏时两个都挨着就去刚才那个
  zoom: boolean // 当前栏放大到占满，别的先藏着
  seq: number
  navTick?: Record<string, number> // 每次复用已有 workflow 分栏导航时递增，驱动同 ?unit= 重复定位
}

const KEY = 'rcweb.panes'
// 拆出来的两栏每栏至少这么大（页头里标题和那排按钮还摆得开），和拖分隔线时每边至少留多少
const SPLIT_MIN = { w: 380, h: 220 }
const DRAG_MIN = { w: 280, h: 150 }

// 和 location.hash 读出来的一个写法（浏览器会把空格、汉字转成 %XX），这样才能直接比；空的就是首页
const canon = (h: string) => new URL(h || '#', location.href).hash || '#/'
const here = () => canon(location.hash)

// 两个地址是不是同一页：对话、终端、会话、项目按是哪一个算（终端链接后面带的 ?mode= 不算），别的页面整个比
function routeKey(h: string) {
  const r = parseHash(h)
  switch (r.name) {
    case 'chat':
      return `c/${r.id}`
    case 'term':
      return `t/${r.session}`
    case 'session':
      return `s/${r.project}/${r.id}`
    case 'project':
      return `p/${r.project}`
    case 'workflow':
      return `w/${r.id}`
    case 'home':
    case 'settings':
      return r.name
  }
  return h
}

const single = (): Layout => ({ root: { pane: 'p1' }, hash: { p1: here() }, focus: 'p1', recent: ['p1'], zoom: false, seq: 1 })

function load(): Layout {
  try {
    const v = JSON.parse(sessionStorage.getItem(hostKey(KEY)) ?? 'null')
    if (v && validTree(v.root)) {
      const ids = leaves(v.root)
      if (ids.every((id) => /^p\d+$/.test(id) && typeof v.hash?.[id] === 'string' && hostOf(v.hash[id]) === HOST) && ids.includes(v.focus)) {
        return {
          root: v.root,
          hash: Object.fromEntries(ids.map((id) => [id, v.hash[id]])),
          focus: v.focus,
          recent: (Array.isArray(v.recent) ? (v.recent as unknown[]) : []).filter((id): id is string => typeof id === 'string' && ids.includes(id)),
          zoom: !!v.zoom && ids.length > 1,
          seq: Math.max(...ids.map((id) => Number(id.slice(1)))),
        }
      }
    }
  } catch {
    /* 存坏了就从一栏开始 */
  }
  return single()
}

function save() {
  try {
    sessionStorage.setItem(hostKey(KEY), JSON.stringify(state))
  } catch {
    /* 记不住布局而已 */
  }
}

const focused = (s: Layout, id: string): Layout => ({ ...s, focus: id, recent: [id, ...s.recent.filter((p) => p !== id)], zoom: s.zoom && id === s.focus })

// 地址从外面换了（点了链接、侧栏、通知，前进后退，手动改）：那一页已经开在别的栏里就过去，不然当前栏换成它
function adopt(s: Layout, h: string): Layout {
  if (s.hash[s.focus] === h) return s
  const key = routeKey(h)
  const open = leaves(s.root).find((p) => p !== s.focus && routeKey(s.hash[p]) === key)
  if (open) {
    const next = focused(s, open)
    const r = parseHash(h)
    // 编排任务已开在目标栏时，始终同步完整 workflow hash（含新增/变更/清空 ?unit=），并递增 navTick 支持同 unit 重复聚焦
    if (r.name === 'workflow') {
      const nextHash = s.hash[open] !== h ? { ...s.hash, [open]: h } : s.hash
      const nextTick = r.unit ? { ...s.navTick, [open]: (s.navTick?.[open] ?? 0) + 1 } : s.navTick
      return { ...next, hash: nextHash, navTick: nextTick }
    }
    return next
  }
  return { ...s, hash: { ...s.hash, [s.focus]: h } }
}

// 打开页面、换机器时：存着的布局拿回来，地址栏里是什么当前栏就开什么
function boot(): Layout {
  const s = adopt(load(), here())
  if (here() !== s.hash[s.focus]) history.replaceState(history.state, '', s.hash[s.focus])
  return s
}

let state = boot()
save()
const subs = new Set<() => void>()
const subscribe = (cb: () => void) => {
  subs.add(cb)
  return () => {
    subs.delete(cb)
  }
}

// replaceState 不发 hashchange：换当前栏不该多一条历史记录，但看地址的（侧栏的高亮、底下的状态栏）得跟着变
function replaceHash(h: string) {
  history.replaceState(history.state, '', h)
  window.dispatchEvent(new HashChangeEvent('hashchange'))
}

// push：当前栏自己换了一页，留一条历史记录；别的（换当前栏、拆、关）只是把地址栏对上
function commit(next: Layout, push = false) {
  if (next === state) return
  state = next
  save()
  const h = next.hash[next.focus]
  if (here() !== h) (push ? go : replaceHash)(h)
  subs.forEach((f) => f())
}

// 换机器（lib/host.ts）：那台的监听排在这个前面，到这里布局已经换成那一台的了，这里对得上就什么都不做
window.addEventListener('hashchange', () => hostOf(location.hash) === HOST && commit(adopt(state, here())))
onHostChange(() => {
  state = boot()
  save()
  subs.forEach((f) => f())
})

export const usePanes = () => useSyncExternalStore(subscribe, () => state)
export const paneFocus = () => state.focus
export const paneHash = (id: string): string | undefined => state.hash[id]
export const paneCount = () => leaves(state.root).length

export function focusPane(id: string) {
  if (id !== state.focus && id in state.hash) commit(focused(state, id))
}

// 换到某一栏，键盘焦点也跟过去（输入框、终端）—— 用键盘换栏、拆出新栏、关掉当前栏以后用，不然接着打的字还进原来那一栏。
// 等这一轮画完再找：刚从放大里出来的栏这会儿还藏着；那一栏里已经有东西拿了焦点（等你批准的卡片）就不抢
export function enterPane(id: string) {
  const el = () => document.querySelector<HTMLElement>(`[data-pane="${id}"]`)
  const a = document.activeElement as HTMLElement | null
  if (a && a !== document.body && !el()?.contains(a)) a.blur()
  focusPane(id)
  requestAnimationFrame(() => {
    const pane = el()
    if (!pane || pane.contains(document.activeElement)) return
    pane.querySelector<HTMLElement>('textarea:not(:disabled), .xterm-helper-textarea')?.focus({ preventScroll: true })
  })
}

// 这一栏换一页。那一栏已经关了（等着的请求回来晚了）就算了
export function navigatePane(id: string, hash: string) {
  const h = canon(hash)
  if (!(id in state.hash) || state.hash[id] === h) return
  commit({ ...state, hash: { ...state.hash, [id]: h } }, id === state.focus)
}

// 分栏区有多大（像素），components/panes.tsx 量了告诉这里：拆不拆得下、分隔线能拖到哪要看它
let area = { w: 0, h: 0 }
export const setPaneArea = (w: number, h: number) => {
  area = { w, h }
}

// 在 id 那一栏的一侧再拆一栏放不放得下（root：在别的布局上问，比如先把要挪的那一栏拿掉以后）
export function roomFor(id: string, side: Side, root = state.root) {
  const size = sizeAfterInsert(root, id, side)
  if (!size) return false
  if (!area.w || !area.h) return true
  return dirOf(side) === 'row' ? size * area.w >= SPLIT_MIN.w : size * area.h >= SPLIT_MIN.h
}

// 在某一栏的一侧拆出新的一栏，开 hash 那一页，新的成为当前栏。放不下返回 undefined
export function splitPane(id: string, side: Side, hash: string) {
  if (!(id in state.hash) || !roomFor(id, side)) return
  const pane = `p${state.seq + 1}`
  commit(focused({ ...state, seq: state.seq + 1, root: insert(state.root, id, side, pane), hash: { ...state.hash, [pane]: canon(hash) }, zoom: false }, pane))
  return pane
}

// 关掉一栏（默认当前栏）：地方让给旁边的，当前栏回到上一个用过的。只剩一栏时不关
export function closePane(id = state.focus) {
  const root = id in state.hash ? remove(state.root, id) : null
  if (!root) return false
  const { [id]: _, ...hash } = state.hash
  const recent = state.recent.filter((p) => p !== id)
  let s: Layout = { ...state, root, hash, recent, zoom: state.zoom && id !== state.focus && leaves(root).length > 1 }
  if (id === state.focus) s = focused(s, recent[0] ?? leaves(root)[0])
  commit(s)
  return true
}

// 当前栏某一侧挨着的那一栏（有好几栏挨着就挑刚才用过的），没有返回 undefined
export function paneBeside(side: Side) {
  const c = neighbors(state.root, state.focus, side)
  return state.recent.find((p) => c.includes(p)) ?? c[0]
}

export function toggleZoom() {
  if (paneCount() > 1) commit({ ...state, zoom: !state.zoom })
}

// 拖分隔线：at 是它要去的位置（占整个区的比例），两边各留个底
export function dragDivider(d: Divider, at: number) {
  const min = d.dir === 'row' ? DRAG_MIN.w / (area.w || Infinity) : DRAG_MIN.h / (area.h || Infinity)
  const lo = d.from + min
  const hi = d.to - min
  if (lo > hi) return
  commit({ ...state, root: moveDivider(state.root, d, Math.min(hi, Math.max(lo, at))) })
}

// 把一页放进 target 那一栏：zone 是 center 就在那一栏里打开，是某一侧就在那一侧拆出一栏。
// 这一页已经开在某一栏里（拖页头的话 from 就是被拖的那一栏）：把那一栏整个挪过来 —— 不开第二份，里面的状态（滚到哪、打了一半的字）也都还在。
// 放回自己身上的不算数，返回 false
export function dropInto(target: string, zone: Zone, hash: string, from?: string) {
  const to = dropTarget(target, zone, hash, from)
  if (!to) return false
  const h = canon(hash)
  let s = state
  let pane: string
  if (to.moved && to.zone === 'center') {
    // 挪过来顶替 target：target 关掉，被挪的那一栏坐到它的位置上
    const { [target]: _, ...rest } = s.hash
    s = { ...s, root: swapIn(remove(s.root, to.moved)!, target, to.moved), hash: rest, recent: s.recent.filter((p) => p !== target) }
    pane = to.moved
  } else if (to.moved) {
    s = { ...s, root: insert(remove(s.root, to.moved)!, target, to.zone as Side, to.moved) }
    pane = to.moved
  } else if (to.zone === 'center') {
    s = { ...s, hash: { ...s.hash, [target]: h } }
    pane = target
  } else {
    pane = `p${s.seq + 1}`
    s = { ...s, seq: s.seq + 1, root: insert(s.root, target, to.zone, pane), hash: { ...s.hash, [pane]: h } }
  }
  commit(focused({ ...s, zoom: false }, pane))
  return true
}

// 松手会落到哪：拆不下的那一侧改成在这一栏里打开；拖的就是这一栏自己（或者这一页已经开在这一栏里）返回 undefined
export function dropTarget(target: string, zone: Zone, hash: string, from?: string): { zone: Zone; moved?: string } | undefined {
  if (!(target in state.hash)) return
  const key = hash && routeKey(canon(hash))
  const moved = from && from in state.hash ? from : key ? leaves(state.root).find((p) => routeKey(state.hash[p]) === key) : undefined
  if (moved === target) return
  // 挪的话它原来占的地方会先腾出来，照腾出来以后的算
  const root = moved ? remove(state.root, moved)! : state.root
  return { zone: zone !== 'center' && !roomFor(target, zone, root) ? 'center' : zone, moved }
}

// ---- 每一栏里面的页面怎么知道自己在哪一栏 ----

export type Pane = {
  id: string
  focused: boolean // 是不是当前栏（只有一栏时总是）
  split: boolean // 现在分着栏（不止一栏）
  solo: boolean // 这一栏占满了整个区（只有一栏、放大了、手机上）：旁边没有别的栏看得见
  first: boolean // 看得见的栏里最左上角那个：侧栏的开关放在它的页头里
  compact: boolean // 这一栏窄：页头里的开关收进菜单、右半屏占满整栏（和手机上一样）
  navigate: (hash: string) => void // 这一栏换一页（见上面「等请求回来再跳」）
  active: () => boolean // 现在是不是当前栏：挂在整个页面上的监听（Esc、粘贴）用，事件来的那一刻问
  owns: (x: number, y: number) => boolean // 拖进窗口的文件归不归这一栏：鼠标在这一栏上；不在任何一栏上（比如侧栏上）就归当前栏
}

// 不在分栏里用的（没有 Provider）：当成只有一栏
const WHOLE: Pane = { id: '', focused: true, split: false, solo: true, first: true, compact: false, navigate: go, active: () => true, owns: () => true }

export const PaneContext = createContext<Pane>(WHOLE)
export const usePane = () => useContext(PaneContext)
export const usePaneNavigate = () => useContext(PaneContext).navigate

// 这一栏现在选着哪个项目。只有地址里看不出来的才要报（新对话页下拉里选的那个）：往旁边拆新的一栏时沿用
const picked = new Map<string, string>()
export const panePicked = (id: string) => picked.get(id)
export function usePaneProject(project: string | undefined) {
  const { id } = usePane()
  useEffect(() => {
    if (!project) return
    picked.set(id, project)
    return () => {
      picked.delete(id)
    }
  }, [id, project])
}
