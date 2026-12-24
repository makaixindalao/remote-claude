import { relTo, slashed } from './path'

export function timeAgo(ms: number) {
  if (!ms) return ''
  const s = Math.max(0, (Date.now() - ms) / 1000)
  if (s < 60) return '刚刚'
  if (s < 3600) return `${Math.floor(s / 60)} 分钟前`
  if (s < 86400) return `${Math.floor(s / 3600)} 小时前`
  if (s < 86400 * 30) return `${Math.floor(s / 86400)} 天前`
  return new Date(ms).toLocaleDateString()
}

// 多久没动静了；一分钟以内的不写（状态已经说明了）
export function quietFor(ms?: number) {
  return ms && Date.now() - ms >= 60_000 ? timeAgo(ms) : ''
}

// 还有多久：给「N 小时后自动关闭」用
export function timeUntil(ms: number) {
  const s = (ms - Date.now()) / 1000
  if (s < 60) return '马上'
  if (s < 3600) return `${Math.ceil(s / 60)} 分钟后`
  if (s < 86400) return `${Math.ceil(s / 3600)} 小时后`
  return `${Math.ceil(s / 86400)} 天后`
}

export function fileSize(n: number) {
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(0)} KB`
  return `${(n / 1024 / 1024).toFixed(1)} MB`
}

export function shortPath(p: string | undefined, cwd?: string) {
  if (!p) return ''
  return (cwd && relTo(cwd, p)) || slashed(p)
}

export const isTouch = () => window.matchMedia('(pointer: coarse)').matches

// 和 xterm 判断 Mac 的办法一样（它据此决定哪个修饰键强制选字），iPad 外接键盘也算
export const isMac = () => /^Mac/.test(navigator.platform)
