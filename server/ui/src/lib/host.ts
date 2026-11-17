import { useSyncExternalStore } from 'react'
import { flushSync } from 'react-dom'

// 多台机器（见 ../../node.go）：页面开的是主机上的 rcweb，别的机器（节点）连在它上面。
// 现在看的是哪台写在地址里：#/c/… 是主机自己，#/@macs/c/… 是节点 macs。
//
// 换一台不重新载入页面（那样整页要白一下）：只把和机器有关的那部分页面拆掉、按新的一台重建（App.tsx 的 HostScope），
// 登录、主题、侧栏开合这些留着。对搭起来的每一份页面来说，看的是哪台还是定死的，所以到处照旧把 HOST 当常量用：
// 接口的地址前缀、浏览器里缓存的键都不用操心。只有模块自己记着的东西（模型目录、新对话的默认值…）
// 不跟着页面一起拆，要用 onHostChange 登记一下，换的时候清掉

export const hostOf = (hash: string) => {
  const m = /^#\/@([^/?]+)/.exec(hash)
  if (!m) return ''
  try {
    return decodeURIComponent(m[1])
  } catch {
    return m[1]
  }
}

// 现在看的是哪台。'' = 打开的这台服务器自己。换机器时会变：直接用 import 进来的这个，别在模块里另存一份
export let HOST = hostOf(location.hash)

// 主机只当网页主机（../../../install.go、main.go 的 RCWEB_ROLE=hub）：它自己不跑对话、不算一台机器，
// 地址里一定写着是哪台（#/@dev/…）。App.tsx 问完 /api/me 设上；HUB_NAME 是主机自己的名字（设置页上说「存在哪」用）
export let HUB_ONLY = false
export let HUB_NAME = ''
// 旧链接（#/c/…、#/s/… 没写机器的：以前主机自己就是执行机）算哪台的（主机的 RCWEB_DEFAULT_NODE）。空 = 上次那台
export let DEFAULT_HOST = ''
export const setHub = (me: { hubOnly?: boolean; name?: string; defaultHost?: string }) => {
  HUB_ONLY = !!me.hubOnly
  HUB_NAME = me.name ?? ''
  DEFAULT_HOST = me.defaultHost ?? ''
}
// 地址写的是某一页（不只是首页）：没写机器的话多半是旧链接
export const legacyLink = (hash: string) => !/^#?\/?$/.test(hash)

// 上次看的是哪台：只当网页主机时，打开没写机器的地址就回到它
const LAST_HOST = 'rcweb:last-host'
export const lastHost = () => {
  try {
    return localStorage.getItem(LAST_HOST) ?? ''
  } catch {
    return ''
  }
}
const remember = (host: string) => {
  if (!host) return
  try {
    localStorage.setItem(LAST_HOST, host)
  } catch {
    // 隐私模式之类：记不住就记不住
  }
}
remember(HOST)

// 换过几次机器。发请求时记下来，应答回来一看变了，就是替已经拆掉的那份页面问的（lib/api.ts）
let epoch = 0
export const hostEpoch = () => epoch

// 模块里记着的、属于某一台机器的东西：换机器时调，清掉（或者换成那一台缓存的）
const resets = new Set<() => void>()
export const onHostChange = (reset: () => void) => {
  resets.add(reset)
}

// 该搭哪一台的页面；null = 正在换，上一台的先拆掉
let scope: string | null = HOST
const subs = new Set<() => void>()
const emit = () => subs.forEach((f) => f())
const subscribe = (cb: () => void) => {
  subs.add(cb)
  return () => {
    subs.delete(cb)
  }
}
export const useHostScope = () => useSyncExternalStore(subscribe, () => scope)

// 地址换到了另一台机器（点了别的机器上的对话、通知里的链接、手动改了地址、前进后退）。
// 这个监听在模块加载时就挂上了，排在页面里那些看地址的（lib/route.ts 的 useHash）前面：
// 它们还没来得及拿上一台的接口去开新地址，页面就已经拆了
window.addEventListener('hashchange', () => {
  const next = hostOf(location.hash)
  if (next === HOST) return
  // 只当网页主机的没有「主机自己」这一台：没写机器的地址（旧书签、#/c/… 这样的链接）当成现在这台的
  if (HUB_ONLY && next === '' && HOST) {
    const to = legacyLink(location.hash) && DEFAULT_HOST ? DEFAULT_HOST : HOST
    location.replace(hostHash(location.hash.startsWith('#/') ? location.hash : '#/', to))
    return
  }
  remember(next)
  // 先拆上一台的：收尾的代码（关连接、停上传）跑的时候 HOST 还得是上一台
  scope = null
  flushSync(emit)
  HOST = next
  epoch++
  resets.forEach((f) => f())
  // 再搭这一台的。都在这一个事件里做完，中间浏览器不画，看不到空着的那一下
  scope = next
  flushSync(emit)
})

// enterHost：页面还没搭起来时直接定到某台（只当网页主机、地址里没写机器）。改地址用 replaceState，不算一次换机器
export function enterHost(next: string) {
  const rest = location.hash.startsWith('#/') ? location.hash.replace(/^#\/@[^/?]+/, '#') : '#/'
  history.replaceState(history.state, '', hostHash(rest.startsWith('#/') ? rest : '#/', next))
  HOST = next
  scope = next
  epoch++
  remember(next)
  emit()
}

// 接口和 WebSocket 的地址：节点的走主机转一道
export const hostPath = (path: string, host = HOST) => (host ? `/n/${encodeURIComponent(host)}${path}` : path)

// 页面地址（#/…）前面带上是哪台
export const hostHash = (hash: string, host = HOST) => (host ? `#/@${encodeURIComponent(host)}${hash.slice(1)}` : hash)

// 存在浏览器里、每台机器各一份的东西（缓存、展开了哪些项目、上次选的项目）用的键
export const hostKey = (key: string) => (HOST ? `${key}@${HOST}` : key)
