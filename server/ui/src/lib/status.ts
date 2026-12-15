import { useSyncExternalStore } from 'react'
import type { Agent } from '@/lib/agents'
import type { Subagent } from '@/lib/api'
import { onHostChange } from '@/lib/host'

// 对话页把「上下文用量 / 当前在干嘛 / 后台任务 / 哪个 CLI」发到这里，页面底部常驻的状态栏按当前路由取来显示

export type ContextUsage = {
  totalTokens?: number
  maxTokens?: number
  percentage?: number
  autoCompactThreshold?: number
  isAutoCompactEnabled?: boolean
  model?: string
}

export type ChatLive = {
  context?: ContextUsage
  activity?: string
  agent?: Agent
  title?: string
  agents?: Subagent[]
  skew?: number
}

const byChat = new Map<string, ChatLive>()
const subs = new Set<() => void>()
onHostChange(() => byChat.clear()) // 两台机器上的对话可以同名

export function publishChat(id: string, v: ChatLive) {
  const old = byChat.get(id)
  if (
    old?.context === v.context &&
    old?.activity === v.activity &&
    old?.agent === v.agent &&
    old?.title === v.title &&
    old?.agents === v.agents &&
    old?.skew === v.skew
  )
    return
  byChat.set(id, v)
  subs.forEach((f) => f())
}

export function useChatLive(id: string | undefined) {
  return useSyncExternalStore(
    (cb) => {
      subs.add(cb)
      return () => subs.delete(cb)
    },
    () => (id ? byChat.get(id) : undefined),
  )
}

// 切完 reclaude 组织后通知底部状态栏立刻刷新 /api/limits，不等 30 秒轮询
export function refreshLimits() {
  window.dispatchEvent(new Event('rcweb:limits-refresh'))
}

// 点底部状态栏的「后台 N」：通知对应对话页滚到后台任务面板
export function jumpToTasks(chatId: string) {
  window.dispatchEvent(new CustomEvent('rcweb:jump-tasks', { detail: chatId }))
}
