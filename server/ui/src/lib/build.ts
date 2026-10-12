import { toast } from 'sonner'

// 页面开着不刷新，跑的就一直是打开那一刻的前端：服务器升级后新加的东西（比如终端里的选择变成卡片）它没有，
// 只会照老样子显示。服务器的每个应答都带着它那份前端的版本（X-Rcweb-Build，见 ../../../static.go），
// 和这个页面自己的对不上就该刷新了：人刚回到页面或者根本没在看、也没有打了一半的字，直接刷；不然弹一条让人自己点

// 入口脚本和样式的文件名（带内容 hash）。服务器那边用的是同一条规则
const ENTRY = /\/assets\/index-[\w-]+\.(?:js|css)/

// 这个页面是哪一版。模块一加载就取：之后懒加载的 chunk 也会往 head 里加标签。开发模式下取不到（空），不检查
const mine = [...document.querySelectorAll('script[src], link[rel="stylesheet"][href]')]
  .map((el) => (el.getAttribute('src') ?? el.getAttribute('href') ?? '').match(ENTRY)?.[0])
  .filter((u): u is string => !!u)
  .sort()
  .join(',')

// 为哪一版刷新过记在这个标签页里：刷了还是对不上（中间有缓存、几台服务器版本不一）就不再刷，免得没完没了
const TRIED = 'rcweb:reloaded-for'
const tried = (build: string) => {
  try {
    return sessionStorage.getItem(TRIED) === build
  } catch {
    return true
  }
}

let shownAt = Date.now()
document.addEventListener('visibilitychange', () => {
  if (document.visibilityState === 'visible') shownAt = Date.now()
})

// 打了一半的字（输入框、设置里正在填的那一项）刷新就没了
const editing = () =>
  document.activeElement instanceof HTMLInputElement || [...document.querySelectorAll('textarea')].some((t) => t.value.trim() !== '')

let stale = false
// 「该刷新了」那条提示的 id：换机器时别的提示都收掉（App.tsx），它得留着
export const BUILD_TOAST = 'rcweb-build'

export function checkBuild(server: string | null) {
  if (stale || !mine || !server || server === mine || tried(server)) return
  stale = true
  const reload = () => {
    try {
      sessionStorage.setItem(TRIED, server)
    } catch {
      return
    }
    location.reload()
  }
  // 正看着的页面突然刷新会丢掉翻到的位置，只在人不在、或者刚切回来那一下刷
  const unnoticed = () => (document.visibilityState === 'hidden' || Date.now() - shownAt < 3000) && !editing()
  if (unnoticed()) return reload()
  document.addEventListener('visibilitychange', () => unnoticed() && reload())
  toast.info('rcweb 更新了，这个页面还是旧版', { id: BUILD_TOAST, duration: Infinity, action: { label: '刷新', onClick: reload } })
}
