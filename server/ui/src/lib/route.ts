import { baseName } from './path'
import { useSyncExternalStore } from 'react'
import { hasChat, termPrefix, type Agent } from '@/lib/agents'
import { HOST, hostHash } from '@/lib/host'

// 用 hash 路由：刷新、前进后退、把链接发到手机上都能回到同一个页面，后端也不用管前端路由

// 设置页的分页：外观只存在浏览器里，项目、对话（新对话的默认模型这些）、翻译、语音、快捷命令、终端、通知、reclaude、Remote Control 是 VPS 上的设置
export type SettingsTab = 'appearance' | 'chat' | 'workflows' | 'translate' | 'voice' | 'quick' | 'term' | 'notify' | 'reclaude' | 'rc' | 'machines' | 'projects'

export type Route =
  | { name: 'home' }
  | { name: 'new'; project?: string }
  | { name: 'project'; project: string }
  | { name: 'workflow'; id: string; unit?: string } // 多角色编排任务工作台（views/workflow.tsx）
  | { name: 'session'; project: string; id: string; agent?: string }
  | { name: 'chat'; id: string } // 网页对话（claude / codex），id 是 tmux 会话名（../../chat.go）
  // newId：新对话预先定好的会话 ID（claude / grok 的 --session-id，见 ../../term.go）
  | { name: 'term'; session: string; project?: string; mode?: string; resume?: string; newId?: string }
  | { name: 'settings'; tab?: SettingsTab }
  | { name: 'demo' } // 新的运行动画和配色，和现在的并排对比（views/demo.tsx）

export function parseHash(hash: string): Route {
  const [path, query = ''] = hash.replace(/^#/, '').split('?')
  const parts = path.split('/').filter(Boolean).map(decodeURIComponent)
  if (parts[0]?.startsWith('@')) parts.shift() // 看的是哪台机器（lib/host.ts），和是哪个页面无关
  const q = new URLSearchParams(query)
  const opt = (k: string) => q.get(k) ?? undefined
  switch (parts[0]) {
    case 'new':
      return { name: 'new', project: opt('project') }
    case 'p':
      if (parts[1]) return { name: 'project', project: parts[1] }
      break
    case 'w':
      if (parts[1]) return { name: 'workflow', id: parts[1], unit: opt('unit') }
      break
    case 's':
      if (parts[1] && parts[2]) return { name: 'session', project: parts[1], id: parts[2], agent: opt('agent') }
      break
    case 'c':
      if (parts[1]) return { name: 'chat', id: parts[1] }
      break
    case 't':
      if (parts[1])
        return { name: 'term', session: parts[1], project: opt('project'), mode: opt('mode'), resume: opt('resume'), newId: opt('new') }
      break
    case 'demo':
      return { name: 'demo' }
    case 'settings':
      return { name: 'settings', tab: (['chat', 'workflows', 'translate', 'voice', 'quick', 'term', 'notify', 'reclaude', 'rc', 'machines', 'projects'] as const).find((t) => t === parts[1]) ?? 'appearance' }
  }
  return { name: 'home' }
}

// 某台机器上的页面地址。平时用下面的 href（现在看的这台，换了机器它跟着换）；指到别的机器上去的用 hrefOn(那台)，点了就换过去
function hrefs(host: () => string) {
  const at = (h: string) => hostHash(h, host())
  const chat = (id: string) => at(`#/c/${encodeURIComponent(id)}`)
  const term = (session: string, opts: { project?: string; mode?: 'attach' | 'shell' | Agent; resume?: string; new?: string } = {}) => {
    const q = new URLSearchParams(Object.entries(opts).filter((kv): kv is [string, string] => !!kv[1]))
    return at(`#/t/${encodeURIComponent(session)}${q.size ? `?${q}` : ''}`)
  }
  return {
    home: () => at('#/'),
    // 新对话：选项目、选 CLI，claude / codex 是网页对话、grok 直接开终端（views/new-chat.tsx）
    newSession: (project?: string) => at(project ? `#/new?project=${encodeURIComponent(project)}` : '#/new'),
    project: (p: string) => at(`#/p/${encodeURIComponent(p)}`),
    workflow: (id: string, unit?: string) =>
      at(unit ? `#/w/${encodeURIComponent(id)}?unit=${encodeURIComponent(unit)}` : `#/w/${encodeURIComponent(id)}`),
    // claude 的会话不带 agent 参数，老链接照样能用
    session: (p: string, id: string, agent?: Agent) =>
      at(`#/s/${encodeURIComponent(p)}/${id}${agent && agent !== 'claude' ? `?agent=${agent}` : ''}`),
    chat,
    // 正在某个 tmux 会话里跑的会话点进去是哪：claude / codex 是网页对话，grok 只有终端
    running: (tmux: string, agent?: Agent): string => (hasChat(agent) ? chat(tmux) : term(tmux, { mode: 'attach' })),
    term,
    demo: () => at('#/demo'),
    settings: (tab?: SettingsTab) => at(tab && tab !== 'appearance' ? `#/settings/${tab}` : '#/settings'),
  }
}

export const href = hrefs(() => HOST)
export const hrefOn = (host: string) => (host === HOST ? href : hrefs(() => host))

export const navigate = (h: string) => {
  location.hash = h
}

const subscribe = (cb: () => void) => {
  window.addEventListener('hashchange', cb)
  return () => window.removeEventListener('hashchange', cb)
}

export function useHash() {
  return useSyncExternalStore(subscribe, () => location.hash)
}

// 拼 tmux 会话名后缀（8 字符以内，短 ID 安全）：
// OpenCode 的会话 ID 是 ses_<时间戳前缀><随机尾部>，UUIDv7（如 Codex ThreadId）前 48 位为毫秒时间戳，
// 前 8 位在 65.5 秒窗口内必然碰撞，两者均取末尾 8 位随机尾；
// 其余 CLI（UUIDv4 等）保持前 8 位，和后端 ../../agents.go 的 sessionNameToken 一致
export function sessionNameToken(id: string): string {
  if (id.startsWith('ses_') && id.length > 8) return id.slice(-8)
  if (id.length === 36 && id[8] === '-' && id[13] === '-' && id[14] === '7') return id.slice(-8)
  return id.slice(0, 8)
}

// 和 scc 同一套会话名：cc-<目录名>，去掉前导点，. 和 : 换成 -（tmux 不收）。codex / grok 是 cx- / gk-
export function termName(path: string, sessionId?: string, agent: Agent = 'claude') {
  const base = baseName(path).replace(/^\.+/, '').replace(/[.:]/g, '-')
  const prefix = termPrefix[agent]
  const name = base ? `${prefix}-${base}` : prefix
  return sessionId ? `${name}-${sessionNameToken(sessionId)}` : name
}

// 会话记录页右侧终端面板用的 shell 会话名：sh-<目录名>
export function shellName(cwd: string) {
  const base = baseName(cwd).replace(/^\.+/, '').replace(/[.:]/g, '-')
  return base ? `sh-${base}` : 'sh'
}

// 新对话的会话 ID。页面走的是 http，没有 crypto.randomUUID（只在 https / localhost 下有），
// 用 getRandomValues 自己拼一个 v4 UUID
export function uuid4() {
  const b = crypto.getRandomValues(new Uint8Array(16))
  b[6] = (b[6] & 0x0f) | 0x40
  b[8] = (b[8] & 0x3f) | 0x80
  const h = [...b].map((x) => x.toString(16).padStart(2, '0')).join('')
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`
}

export const randHex = (n: number) => [...crypto.getRandomValues(new Uint8Array(Math.ceil(n / 2)))].map((x) => x.toString(16).padStart(2, '0')).join('').slice(0, n)
