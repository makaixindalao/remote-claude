import { readLocal, writeLocal } from '@/lib/cache'

// 输入框里还没发出去的字，按对话（新对话按项目）各存一份：切到别的对话再切回来还在，刷新页面也在。
// 存在这个浏览器里（lib/cache.ts：每台机器各一份，退出登录时清掉），发出去或者删空了就去掉；
// 只留最近的一些，结束了的对话留下的不会越攒越多。附件不存，切走就没了

type Drafts = Record<string, { text: string; at: number }>

const KEY = 'drafts'
const MAX = 50
const TTL = 14 * 24 * 3600_000

export function loadDraft(key: string) {
  return readLocal<Drafts>(KEY)?.[key]?.text ?? ''
}

export function saveDraft(key: string, text: string) {
  const all = readLocal<Drafts>(KEY) ?? {}
  if (!text && !(key in all)) return
  if (text) all[key] = { text, at: Date.now() }
  else delete all[key]
  const now = Date.now()
  const kept = Object.entries(all)
    .filter(([, d]) => now - d.at < TTL)
    .sort((a, b) => b[1].at - a[1].at)
    .slice(0, MAX)
  writeLocal(KEY, Object.fromEntries(kept))
}
