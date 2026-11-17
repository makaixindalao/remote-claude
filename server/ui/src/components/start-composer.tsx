import { useEffect, useState } from 'react'
import { toast } from 'sonner'
import { Composer, effectiveEffort, effectiveUltracode } from '@/components/composer'
import { useCatalog } from '@/hooks/use-catalog'
import { useData } from '@/hooks/use-data'
import { useHistory } from '@/hooks/use-history'
import { hasChat, type Agent } from '@/lib/agents'
import { api, type ChatInfo } from '@/lib/api'
import { newChatSettings, refreshPrefs, rememberSettings, saveProject, useChatPrefs, type Settings } from '@/lib/prefs'
import { usePaneNavigate } from '@/lib/panes'
import { href } from '@/lib/route'

// 还没有对话时的输入框：发第一条消息 = 在 tmux 里起一个 claude / codex 再把这句话打进去（给了 sessionId 就是续那个会话，
// 它正在某个 tmux 里跑就直接在那儿接着说）。用哪个 CLI：外面定了（新对话页上选的、续的那个会话是谁的）就用它；
// 没定（项目页底下那个）默认 claude，这台机器上装了 codex 的话输入框下面那排最前面能换。
// onStarted：起好了以后做什么，不给就跳到那个对话（「对话已结束」页上续的，多半还是同一个 tmux 名，跳不过去，要它自己重连）
export function StartComposer({
  project,
  sessionId,
  placeholder,
  agent: fixed,
  onStarted,
}: {
  project?: string
  sessionId?: string
  placeholder?: string
  agent?: Agent
  onStarted?: (chat: ChatInfo) => void
}) {
  const { refresh, agents } = useData()
  // 等服务器起好对话再跳：那时当前栏可能已经换了，跳的得是自己这一栏（lib/panes.ts）
  const navigate = usePaneNavigate()
  const chatAgents = agents.filter(hasChat)
  const [picked, setPicked] = useState<Agent>('claude')
  const agent = fixed ?? (chatAgents.includes(picked) ? picked : 'claude')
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
          agent,
          project,
          sessionId,
          prompt,
          attachments,
          model: settings.model,
          effort: effectiveEffort(catalog, settings),
          ultracode: agent === 'claude' && effectiveUltracode(catalog, settings),
          permissionMode: settings.mode,
        },
      })
      saveProject(project)
      rememberSettings(settings, agent) // 没动过下拉框也算「上次用的」
      refresh()
      if (onStarted) onStarted(chat)
      else navigate(href.chat(chat.id))
      // CLI 起来了，但第一条没打进去（比如一直没出输入框）：页面照样跳过去，那边能切到终端看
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
      agents={chatAgents}
      onAgent={fixed ? undefined : setPicked}
      catalog={catalog}
      settings={settings}
      onSettings={onSettings}
      onSend={onSend}
      disabled={!project}
      allowDefaultEffort
      placeholder={placeholder}
      history={history}
      // 续会话按会话、新对话按项目各存一份（项目页和「新对话」页的是同一份）
      draftKey={sessionId ? `resume:${sessionId}` : `new:${project ?? ''}`}
      autoFocus
    />
  )
}
