import { useEffect, useMemo, useRef } from 'react'
import { useTheme } from 'next-themes'
import { agentLabel, agentOf } from '@/lib/agents'
import { api, isChat, type AgentStatus, type Machine, type TmuxSession } from '@/lib/api'
import { CLAUDE_COLOR, CLAUDE_MARK } from '@/lib/claude-logo'
import { showLocal, useNotifyMode, type NoticeKind, type NotifyInfo } from '@/lib/notify'
import { HOST } from '@/lib/host'
import { hrefOn } from '@/lib/route'

// 人不在这个页面上时也得知道「有会话等你回答」：标签页标题、favicon 右上角的点。
// 状态是 tmux 里的 claude 用 hooks 报的（见 ../../../agent_status.go），跟着 tmux 列表一起拉下来。
// 系统通知一般是服务端发的（Web Push / ntfy / Bark，见 ../../../notify.go）；这个浏览器订阅不了推送、
// 退到「页面自己弹」时，才由这里按状态的变化弹。数据来自 DataProvider 的轮询，所以最多晚一个轮询周期。
// 别的机器上的会话（machines，见 ../../../node.go）一起算：人在看这台，那台上有会话等着也得知道

const TITLE = 'remote-claude'
// 和 index.css 里的 --background 同色：手机浏览器顶栏跟着页面走
const BAR = { light: '#faf9f5', dark: '#262624' }

export function AttentionSignals({ tmux, machines, loaded }: { tmux: TmuxSession[]; machines: Machine[]; loaded: boolean }) {
  // 现在看的这台上的 + 别的机器上的；where 是别的机器的名字
  const all = useMemo(
    () => [
      ...tmux.map((t) => ({ t, host: HOST, where: '' })),
      ...machines.filter((m) => m.host !== HOST).flatMap((m) => (m.sessions ?? []).map((t) => ({ t, host: m.host, where: m.name }))),
    ],
    [tmux, machines],
  )
  const waiting = all.filter((x) => x.t.status === 'waiting')
  const first = waiting[0]
  const firstLabel = first && `${first.t.title || first.t.name}${first.where && `（${first.where}）`}`

  useEffect(() => {
    document.title = waiting.length === 0 ? TITLE : waiting.length === 1 ? `● 等你回答 · ${firstLabel}` : `● ${waiting.length} 个会话等你回答`
    setFavicon(waiting.length > 0)
  }, [waiting.length, firstLabel])

  // 页面自己弹：状态变了才弹（变成等你回答 / 运行完了 / 出错），第一次拿到列表时已经是这样的不算（打开页面就能看见）
  const mode = useNotifyMode()
  const off = useRef<NoticeKind[]>([])
  useEffect(() => {
    if (mode === 'local')
      api<NotifyInfo>('/api/notify', { hub: true })
        .then((i) => (off.current = i.config.off ?? []))
        .catch(() => {})
  }, [mode])
  const last = useRef<Map<string, AgentStatus | undefined> | null>(null)
  useEffect(() => {
    if (!loaded) return
    const prev = last.current
    const id = (x: (typeof all)[number]) => `${x.host}:${x.t.name}`
    const next = new Map(all.map((x) => [id(x), x.t.status]))
    last.current = next
    if (!prev || mode !== 'local' || (document.visibilityState === 'visible' && document.hasFocus())) return
    for (const x of all) {
      const { t } = x
      const kind = t.status && localNotice(prev.get(id(x)), t.status)
      if (!kind || off.current.includes(kind)) continue
      const who = agentLabel[agentOf(t.agent)]
      const title = { done: `${who} 做完了`, waiting: `${who} 等你回答`, error: `${who} 出错了` }[kind] + (x.where && ` · ${x.where}`)
      const body = [t.detail, t.title || t.name].filter(Boolean).join('\n')
      const to = hrefOn(x.host)
      void showLocal({ title, body, tag: `rcweb-${id(x)}`, url: isChat(t) ? to.chat(t.name) : to.term(t.name, { mode: 'attach' }) })
    }
  }, [all, loaded, mode])

  const { resolvedTheme } = useTheme()
  useEffect(() => {
    const color = resolvedTheme === 'dark' ? BAR.dark : BAR.light
    document.querySelectorAll<HTMLMetaElement>('meta[name="theme-color"]').forEach((m) => (m.content = color))
  }, [resolvedTheme])

  return null
}

function localNotice(was: AgentStatus | undefined, now: AgentStatus): NoticeKind | undefined {
  if (was === now) return
  if (now === 'waiting') return 'waiting'
  if (now === 'error') return 'error'
  if (now === 'done') return 'done'
}

// 和侧栏的标志（components/logo.tsx）同一个图形：透明底、品牌色的官方标志。等你回答时右上角加一个琥珀点，
// 点周围从标志上挖掉一圈，标签栏是深是浅都分得开（点的颜色比标志黄、亮，不和陶土色混）。
// 不带点的那个在 index.html 里还写死了一份（脚本跑起来之前先用它），改这里记得一起改
export function faviconSvg(dot: boolean) {
  const mark = `<path fill="${CLAUDE_COLOR}" d="${CLAUDE_MARK}"${dot ? ' mask="url(#m)"' : ''}/>`
  const badge = dot
    ? '<mask id="m"><rect width="24" height="24" fill="#fff"/><circle cx="19" cy="5" r="6.75" fill="#000"/></mask><circle cx="19" cy="5" r="5" fill="#f59e0b"/>'
    : ''
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24">${badge}${mark}</svg>`
}

function setFavicon(dot: boolean) {
  let link = document.querySelector<HTMLLinkElement>('link[rel="icon"]')
  if (!link) {
    link = document.createElement('link')
    link.rel = 'icon'
    document.head.appendChild(link)
  }
  link.type = 'image/svg+xml'
  link.href = `data:image/svg+xml,${encodeURIComponent(faviconSvg(dot))}`
}
