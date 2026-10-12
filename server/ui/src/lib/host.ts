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

// 接口和 WebSocket 的地址：节点的走主机转一道
export const hostPath = (path: string, host = HOST) => (host ? `/n/${encodeURIComponent(host)}${path}` : path)

// 页面地址（#/…）前面带上是哪台
export const hostHash = (hash: string, host = HOST) => (host ? `#/@${encodeURIComponent(host)}${hash.slice(1)}` : hash)

// 存在浏览器里、每台机器各一份的东西（缓存、展开了哪些项目、上次选的项目）用的键
export const hostKey = (key: string) => (HOST ? `${key}@${HOST}` : key)
