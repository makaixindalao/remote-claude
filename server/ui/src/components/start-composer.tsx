import { useEffect, useState } from 'react'
import { toast } from 'sonner'
import { Composer, effectiveEffort } from '@/components/composer'
import { useCatalog } from '@/hooks/use-catalog'
import { useData } from '@/hooks/use-data'
import { useHistory } from '@/hooks/use-history'
import type { Agent } from '@/lib/agents'
import { api, type ChatInfo } from '@/lib/api'
import { newChatSettings, refreshPrefs, rememberSettings, saveProject, useChatPrefs, type Settings } from '@/lib/prefs'
import { href, navigate } from '@/lib/route'

// 还没有对话时的输入框：发第一条消息 = 在 tmux 里起一个 claude 再把这句话打进去（给了 sessionId 就是续那个会话，
// 它正在某个 tmux 里跑就直接在那儿接着说）。只有 claude 有网页对话，codex / grok 在新对话页上直接开终端
export function StartComposer({ project, sessionId, placeholder }: { project?: string; sessionId?: string; placeholder?: string }) {
  const { refresh } = useData()
  const agent: Agent = 'claude'
  const catalog = useCatalog(project, agent)
  const history = useHistory(project)
  // 模型这些按 CLI 各记各的；装了哪些 CLI、设置里的默认值都是异步问来的，所以按当下的 agent 取，不在初始化时定死
  const prefs = useChatPrefs()
  useEffect(() => void refreshPrefs(), [])
  const [edited, setEdited] = useState<Partial<Record<Agent, Settings>>>({})
  const settings = edited[agent] ?? newChatSettings(agent, prefs?.[agent])

  function onSettings(s: Settings) {
    setEdited((e) => ({ ...e, [agent]: s }))
    rememberSettings(s, agent)
  }

  async function onSend(prompt: string, attachments: string[]) {
    if (!project) {
      toast.error('先选一个项目')
      return false
    }
    try {
      const { chat, error } = await api<{ chat: ChatInfo; error?: string }>('/api/chats', {
        method: 'POST',
        body: {
          project,
          sessionId,
          prompt,
          attachments,
          model: settings.model,
          effort: effectiveEffort(catalog, settings),
          permissionMode: settings.mode,
        },
      })
      saveProject(project)
      rememberSettings(settings, agent) // 没动过下拉框也算「上次用的」
      refresh()
      navigate(href.chat(chat.id))
      // claude 起来了，但第一条没打进去（比如一直没出输入框）：页面照样跳过去，那边能切到终端看
      if (error) toast.error(`第一条消息没发出去：${error}`, { duration: 10_000 })
      return true
    } catch (e) {
      toast.error((e as Error).message)
      return false
    }
  }

  return (
    <Composer
      agent={agent}
      catalog={catalog}
      settings={settings}
      onSettings={onSettings}
      onSend={onSend}
      disabled={!project}
      allowDefaultEffort
      placeholder={placeholder}
      history={history}
      autoFocus
    />
  )
}
