import { useSyncExternalStore } from 'react'
import { api } from '@/lib/api'
import { readLocal, writeLocal } from '@/lib/cache'

// 快捷命令：输入框上方常驻的一排（components/quick-commands.tsx），点一下就把命令发出去；栏里显示的是缩写。
// 在设置 → 快捷命令里增删改、调顺序（views/settings-quick.tsx）。存在主机上（../../quick_commands.go），
// 所有机器共用一套：看着节点上的对话（lib/host.ts）也是问主机、存到主机，手机和电脑也是同一套；
// 上次拿到的先用着（lib/cache.ts，也不分机器）：输入框一出来那一排就在，不会晚一拍冒出来把页面顶一下

// label 空着 = 栏里直接显示命令本身
export type QuickCommand = { label: string; command: string }
export type QuickCommands = { commands: QuickCommand[]; defaults: QuickCommand[] }

let state = readLocal<QuickCommands>('quick-commands', '')
let loading: Promise<void> | undefined
const subs = new Set<() => void>()
const publish = (next: QuickCommands) => {
  state = next
  writeLocal('quick-commands', next, '')
  subs.forEach((f) => f())
}

// 每次有输入框（或者设置页）挂上来都问一次：别的设备上可能改过。正在问就不重复问
function load() {
  loading ??= api<QuickCommands>('/api/quick-commands', { hub: true })
    .then(publish)
    .catch(() => {})
    .finally(() => {
      loading = undefined
    })
  return loading
}

function subscribe(cb: () => void) {
  subs.add(cb)
  void load()
  return () => {
    subs.delete(cb)
  }
}

// 还没问到（也没有缓存）时是 undefined
export function useQuickCommands() {
  return useSyncExternalStore(subscribe, () => state)
}

// saveQuickCommands：整份换掉；null = 恢复默认。失败抛出去让页面提示
export async function saveQuickCommands(commands: QuickCommand[] | null) {
  publish(await api<QuickCommands>('/api/quick-commands', { method: 'POST', hub: true, body: commands ? { commands } : { reset: true } }))
}

// 栏里那一格上写什么
export const quickLabel = (c: QuickCommand) => c.label || c.command
