import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { toast } from 'sonner'
import { AttentionSignals } from '@/components/attention'
import { confirm } from '@/components/confirm'
import { agentLabel, agentOf, type Agent } from '@/lib/agents'
import { api, projectLabel, type Machine, type PinnedChat, type Project, type SessionInfo, type TmuxSession } from '@/lib/api'
import { readLocal, writeLocal } from '@/lib/cache'
import { prefetchChats } from '@/lib/chat-prefetch'
import { HOST, hostKey } from '@/lib/host'
import { prunePins, samePin } from '@/lib/pins'

// 侧栏和首页共用的数据：项目、tmux 会话（带 claude 的状态），以及侧栏里展开了的项目各自的会话列表。
// 页面可见时每 10 秒全刷一次；在后台时只拉 tmux 列表，好让标签页标题 / 通知知道有会话在等你。
// projects 是全部项目，隐藏了的带 hidden：列表里要不要列由各页面自己筛（按名字找项目时得找得到它）。
// 这些都是现在看的这台机器的（lib/host.ts）；另有一份机器列表（machines），带着别的机器上的 tmux 会话：
// 侧栏、首页把别的机器上的对话也列出来，标签页上的「等你回答」也算上它们
// 上次拿到的存在浏览器里（lib/cache.ts）：打开页面先摆出来，服务器的到了再换上。
// 换机器（lib/host.ts）时这里整个重建；上一台刚拿到的机器列表带过来接着用（下面的 carry），换过来第一眼就是对的

export type SessionFilter = 'active' | 'archived' | 'all'

// 对话除了结束，还能顺带把会话记录归档或删掉
export type CloseHow = 'archive' | 'delete'

type Data = {
  projects: Project[]
  tmux: TmuxSession[]
  sessions: Record<string, SessionInfo[]> // 只有展开了的项目才有，按 sessionFilter 筛过
  expanded: Set<string>
  sessionFilter: SessionFilter
  setSessionFilter: (f: SessionFilter) => void
  loaded: boolean
  fresh: boolean // 服务器的已经到过一次（loaded 是有缓存就算）：要按「现在」的数据定一次的事看它，比如新对话页的项目顺序
  refresh: () => Promise<void>
  refreshTmux: () => void
  toggleProject: (name: string) => void
  showHidden: boolean // 列表里把隐藏的项目也摆出来（好取消隐藏），只管这一次打开页面
  setShowHidden: (show: boolean) => void
  hideProject: (name: string, hidden: boolean) => Promise<void>
  // 项目显示成什么名字（只知道项目名、手上没有 Project 的地方用）；不在列表里的就是它自己
  projectName: (name: string) => string
  // 改显示名称，目录不动；title 为空 = 回到目录名
  renameProject: (name: string, title: string) => Promise<void>
  // 从列表里删掉项目；trash 再把目录挪进回收站，返回挪到了哪（../../../projects_manage.go）。不成就抛出去，由删除框写在原地
  deleteProject: (name: string, trash: boolean) => Promise<string>
  agents: Agent[] // 这台机器上装了的 CLI
  name: string // 这台机器叫什么（没问到之前是空的）
  root: string // 这台机器的项目根目录（同上）
  machines: Machine[] // 打开的这台服务器 + 连在它上面的节点；只有一台时页面上不出现「机器」这回事
  offline: boolean // 现在看的是节点，而它没连着：这一页的数据都拿不到
  // 置顶的对话（见 ../lib/pins.ts、../../../pins.go）：哪台机器上的都行，顺序是自己摆的。存在主机上，所有浏览器共用
  pins: PinnedChat[]
  // 置顶，或者把已经置顶的挪个位置。at = 摆在置顶那一组里的第几行（拖到两行之间就是下面那一行的号），不给 = 摆最前面
  pinChat: (p: PinnedChat, at?: number) => void
  unpinChat: (p: PinnedChat) => void
  archiveSession: (project: string, s: Pick<SessionInfo, 'id' | 'agent'>, archived: boolean) => Promise<void>
  deleteSession: (project: string, s: Pick<SessionInfo, 'id' | 'title' | 'agent'>) => Promise<boolean>
  // 手动改对话的名称（按会话 ID 记，见 ../../../titles.go）；title 为空 = 回到自动起的
  renameSession: (id: string, title: string) => Promise<boolean>
  // 结束对话 = 关掉它的 tmux 会话，会话记录还在；archive 再把会话记录归档，delete 再把会话记录挪进回收站
  // 归档能撤销、结束了能接着说，都直接做；只有删除和正干到一半的（status 是 running）先问一句
  closeChat: (t: Pick<TmuxSession, 'name' | 'title' | 'agent' | 'status'>, how?: CloseHow) => Promise<boolean>
  closeTerminal: (t: Pick<TmuxSession, 'name' | 'command' | 'agent' | 'idle'>) => Promise<boolean>
  setAvailableAgents: (next: Agent[]) => void
}

const DataContext = createContext<Data | null>(null)

// 删除的确认框里那句：挪去了哪、还会连带什么
const trashHome: Record<Agent, string> = {
  claude: '~/.claude',
  codex: '~/.codex',
  grok: '~/.grok',
  agy: '~/.gemini/antigravity-cli',
  omp: '~/.omp/agent',
  opencode: '~/.local/share/opencode',
  dsh: '~/.dsh',
}
const trashNote = (agent: Agent) => `${trashHome[agent]}/.rcweb-trash/，还能找回来${agent === 'claude' ? '；rcsync 会把删除同步到另一端' : ''}。`
const expandedKey = () => hostKey('rcweb.expanded')

function loadExpanded() {
  try {
    return new Set<string>(JSON.parse(localStorage.getItem(expandedKey()) ?? '[]'))
  } catch {
    return new Set<string>()
  }
}

function saveExpanded(expanded: Set<string>) {
  try {
    localStorage.setItem(expandedKey(), JSON.stringify([...expanded]))
  } catch {
    /* 记不住展开状态而已 */
  }
}

type Cached = {
  projects: Project[]
  tmux: TmuxSession[]
  sessions: Record<string, SessionInfo[]>
  agents: Agent[]
  name?: string
  machines?: Machine[]
}
const CACHE_KEY = 'data'
// 置顶名单存在主机上、所有机器共用，所以缓存也不分机器（lib/cache.ts 的 host 给 ''）
const PINS_KEY = 'pins'

// 上一台机器的页面最后拿到的机器列表和它自己的 tmux 会话，换机器时留给下一台的页面。
// 机器列表问的是主机，看哪台都是同一份，里面本来就带着别的机器上的 tmux 会话（最多旧一个轮询周期）——
// 比换过去的那台上次缓存的新得多：不用等它答，侧栏里在跑的对话、标签页上的「等你回答」立刻就是对的
const CARRY_FOR = 30_000
let carry: { host: string; at: number; machines: Machine[]; tmux: TmuxSession[] } | undefined

// 按现在看的这台重新摆：上一台的会话成了「别的机器上的」，这一台的从列表里拿出来当自己的
function carried() {
  const c = carry
  if (!c || c.host === HOST || Date.now() - c.at > CARRY_FOR) return undefined
  const me = c.machines.find((m) => m.host === HOST)
  if (!me) return undefined
  return {
    name: me.name,
    tmux: me.online ? (me.sessions ?? undefined) : undefined,
    machines: c.machines.map((m) => (m.host === c.host ? { ...m, sessions: m.online ? c.tmux : null } : m.host === HOST ? { ...m, sessions: null } : m)),
  }
}

export function DataProvider({ children }: { children: ReactNode }) {
  // 开头先摆什么：这台上次缓存的，机器列表和 tmux 会话有上一台带过来的就用带过来的
  const [{ cached, seed }] = useState(() => ({ cached: readLocal<Cached>(CACHE_KEY), seed: carried() }))
  const [projects, setProjects] = useState<Project[]>(cached?.projects ?? [])
  const [tmux, setTmux] = useState<TmuxSession[]>(seed?.tmux ?? cached?.tmux ?? [])
  const [sessions, setSessions] = useState<Record<string, SessionInfo[]>>(cached?.sessions ?? {})
  const [expanded, setExpanded] = useState(loadExpanded)
  // fresh：服务器的已经到了一次。loaded（页面据此不再显示骨架）有缓存就算；通知只看 fresh ——
  // 缓存和最新的之间的差别不是「刚刚发生的」，别拿来弹通知
  const [fresh, setFresh] = useState(false)
  const loaded = fresh || !!cached
  const [agents, setAgents] = useState<Agent[]>(cached?.agents ?? ['claude'])
  const [name, setName] = useState(cached?.name || seed?.name || '')
  const [root, setRoot] = useState('')
  const [machines, setMachines] = useState<Machine[]>(seed?.machines ?? cached?.machines ?? [])
  // 带过来的是刚问到的，算数：换到一台掉了线的机器上，马上就说没连上
  const [machinesFresh, setMachinesFresh] = useState(!!seed)
  const [sessionFilter, setFilter] = useState<SessionFilter>('active')
  const [showHidden, setShowHidden] = useState(false)
  const [pins, setPinList] = useState<PinnedChat[]>(() => readLocal<PinnedChat[]>(PINS_KEY, '') ?? [])
  const expandedRef = useRef(expanded)
  expandedRef.current = expanded
  const filterRef = useRef(sessionFilter)

  const loadSessions = useCallback(async (names: string[]) => {
    const filter = filterRef.current
    const got = await Promise.allSettled(
      names.map((p) =>
        api<SessionInfo[]>(`/api/sessions?project=${encodeURIComponent(p)}&limit=15&filter=${filter}`).then((l) => [p, l] as const),
      ),
    )
    if (filter !== filterRef.current) return // 等的时候换了筛选，这批作废
    setSessions((old) => {
      const next = { ...old }
      for (const r of got) if (r.status === 'fulfilled') next[r.value[0]] = r.value[1]
      return next
    })
  }, [])

  // 机器列表问的是主机（不管现在看的是哪台）。at：现在看的这台的 tmux 会话不用带，下面自己另拉一份
  const refreshMachines = useCallback(
    () =>
      api<Machine[]>(`/api/machines?at=${encodeURIComponent(HOST)}`, { hub: true })
        .then((m) => {
          setMachines(m)
          setMachinesFresh(true)
        })
        .catch(() => {}),
    [],
  )

  // 置顶名单问的也是主机（哪台机器上的对话都记在那一份里）
  const refreshPins = useCallback(
    () =>
      api<PinnedChat[]>('/api/pins', { hub: true })
        .then(setPinList)
        .catch(() => {}),
    [],
  )

  const setAvailableAgents = useCallback((next: Agent[]) => {
    const normalized: Agent[] = next.length ? next.map(agentOf) : ['claude']
    setAgents((old) => (old.length === normalized.length && old.every((a, i) => a === normalized[i]) ? old : normalized))
  }, [])

  // 这台机器装了哪些 CLI、叫什么：随周期刷新 / 切回前台同步拉一次，节点升级或新装 CLI 后不用手动刷新页面
  const refreshMe = useCallback(
    () =>
      api<{ agents?: string[]; name?: string; root?: string }>('/api/me')
        .then((me) => {
          if (me.agents?.length) {
            setAvailableAgents(me.agents.map(agentOf))
          }
          if (me.name) setName(me.name)
          if (me.root) setRoot(me.root)
        })
        .catch(() => {}),
    [setAvailableAgents],
  )

  const refresh = useCallback(async () => {
    const [p, t] = await Promise.allSettled([
      api<Project[]>('/api/projects'),
      api<TmuxSession[]>('/api/tmux'),
      loadSessions([...expandedRef.current]),
      refreshMe(),
      refreshMachines(),
      refreshPins(),
    ])
    if (p.status === 'fulfilled') setProjects(p.value)
    if (t.status === 'fulfilled') setTmux(t.value)
    setFresh(true)
  }, [loadSessions, refreshMe, refreshMachines, refreshPins])

  const refreshTmux = useCallback(() => {
    api<TmuxSession[]>('/api/tmux')
      .then(setTmux)
      .catch(() => {})
    void refreshMachines()
  }, [refreshMachines])

  // 看的是节点、它却不在线（掉线了，或者主机上根本没有这台）。只认刚问到的：缓存里的在线不在线早过时了
  const offline = HOST !== '' && machinesFresh && !machines.some((m) => m.host === HOST && m.online)
  // 掉线时手里那份 tmux 列表是掉线前的：别摆出来当成现在的（侧栏、标签页上的「等你回答」）
  const liveTmux = useMemo(() => (offline ? [] : tmux), [offline, tmux])

  useEffect(() => {
    refresh()
    const timer = setInterval(() => (document.visibilityState === 'visible' ? refresh() : refreshTmux()), 10_000)
    const onVisible = () => document.visibilityState === 'visible' && refresh()
    document.addEventListener('visibilitychange', onVisible)
    return () => {
      clearInterval(timer)
      document.removeEventListener('visibilitychange', onVisible)
    }
  }, [refresh, refreshTmux])

  const toggleProject = useCallback(
    (name: string) => {
      setExpanded((old) => {
        const next = new Set(old)
        if (next.has(name)) next.delete(name)
        else {
          next.add(name)
          loadSessions([name])
        }
        saveExpanded(next)
        return next
      })
    },
    [loadSessions],
  )

  const setSessionFilter = useCallback(
    (f: SessionFilter) => {
      if (f === filterRef.current) return
      filterRef.current = f
      setFilter(f)
      setSessions({}) // 旧列表是另一种筛选的，清掉先出骨架
      loadSessions([...expandedRef.current])
    },
    [loadSessions],
  )

  const archiveSession = useCallback(
    async function archive(project: string, s: Pick<SessionInfo, 'id' | 'agent'>, archived: boolean) {
      try {
        await api('/api/session/archive', { method: 'POST', body: { project, agent: s.agent, id: s.id, archived } })
        toast.success(archived ? '已归档' : '已取消归档', {
          action: archived ? { label: '撤销', onClick: () => void archive(project, s, false) } : undefined,
        })
        refresh()
      } catch (e) {
        toast.error((e as Error).message)
      }
    },
    [refresh],
  )

  // 项目不在列表里了（隐藏、删除）：顺手收起来，别再每 10 秒拉它的会话
  const collapseProject = useCallback((name: string) => {
    setExpanded((old) => {
      if (!old.has(name)) return old
      const next = new Set(old)
      next.delete(name)
      saveExpanded(next)
      return next
    })
  }, [])

  const projectName = useCallback(
    (name: string) => {
      const p = projects.find((x) => x.name === name)
      return p ? projectLabel(p) : name
    },
    [projects],
  )

  // 先在页面上改掉；没改成（重名了）说一声，再按服务器那份摆回去
  const renameProject = useCallback(
    async (name: string, title: string) => {
      setProjects((old) => old.map((p) => (p.name === name ? { ...p, title: title || undefined } : p)))
      try {
        await api('/api/project/rename', { method: 'POST', body: { project: name, title } })
      } catch (e) {
        toast.error(`没改成：${(e as Error).message}`)
      }
      refresh()
    },
    [refresh],
  )

  // 隐藏只是个标记，存在 VPS 上（手机和电脑是同一份）。先在页面上改掉，服务器答了再对一遍
  const hideProject = useCallback(
    async function hide(name: string, hidden: boolean) {
      setProjects((old) => old.map((p) => (p.name === name ? { ...p, hidden } : p)))
      if (hidden) collapseProject(name)
      try {
        await api('/api/project/hide', { method: 'POST', body: { project: name, hidden } })
        toast.success(`${hidden ? '已隐藏' : '已取消隐藏'} ${projectName(name)}`, {
          action: hidden ? { label: '撤销', onClick: () => void hide(name, false) } : undefined,
        })
      } catch (e) {
        toast.error((e as Error).message)
      }
      refresh()
    },
    [refresh, collapseProject, projectName],
  )

  const deleteProject = useCallback(
    async (name: string, trash: boolean) => {
      const r = await api<{ trash?: string }>('/api/project/delete', { method: 'POST', body: { project: name, trash } })
      setProjects((old) => old.filter((p) => p.name !== name))
      collapseProject(name)
      void refresh()
      return r.trash ?? ''
    },
    [refresh, collapseProject],
  )

  // 哪台机器上现在有哪些 tmux 会话，只放拿得准的（服务器答过了、那台机器连着、列表也到了）：
  // 清置顶名单时用它分辨「对话结束了」和「这会儿问不到」（lib/pins.ts 的 prunePins）
  const known = useMemo(() => {
    const m = new Map<string, string[]>()
    if (fresh && !offline) m.set(HOST, tmux.map((t) => t.name))
    for (const x of machines) if (x.host !== HOST && x.online && x.sessions) m.set(x.host, x.sessions.map((t) => t.name))
    return m
  }, [fresh, offline, tmux, machines])

  // 置顶名单整份存（置顶、取消、调顺序都是它，见 ../../../pins.go）。先在页面上改掉，服务器答了再按它那份摆；
  // 顺手把确实结束了的对话从名单里清掉
  const savePins = useCallback(
    async (next: PinnedChat[]) => {
      const list = prunePins(next, known)
      setPinList(list)
      try {
        setPinList(await api<PinnedChat[]>('/api/pins', { method: 'POST', body: { pins: list }, hub: true }))
      } catch (e) {
        toast.error((e as Error).message)
        void refreshPins() // 没存上：回到服务器那份，别让页面上摆着没存住的顺序
      }
    },
    [known, refreshPins],
  )

  const pinChat = useCallback(
    (p: PinnedChat, at?: number) => {
      const was = pins.findIndex((x) => samePin(x, p))
      const rest = was < 0 ? pins : [...pins.slice(0, was), ...pins.slice(was + 1)]
      // 拖的那一行本来在落点上面：它一拿走，下面的都往上挪一格
      let i = at ?? 0
      if (was >= 0 && was < i) i--
      i = Math.max(0, Math.min(i, rest.length))
      const next = [...rest.slice(0, i), p, ...rest.slice(i)]
      if (next.length === pins.length && next.every((x, k) => samePin(x, pins[k]))) return // 还是原来那个位置
      void savePins(next)
    },
    [pins, savePins],
  )

  const unpinChat = useCallback((p: PinnedChat) => void savePins(pins.filter((x) => !samePin(x, p))), [pins, savePins])

  // 隐藏的都取消了，「显示隐藏的」也跟着关掉：不然下次再隐藏一个，它还摆在那儿
  const anyHidden = projects.some((p) => p.hidden)
  useEffect(() => {
    if (!anyHidden) setShowHidden(false)
  }, [anyHidden])

  const deleteSession = useCallback(
    async (project: string, s: Pick<SessionInfo, 'id' | 'title' | 'agent'>) => {
      const agent = agentOf(s.agent)
      const ok = await confirm({
        title: '删除会话？',
        subject: s.title || s.id.slice(0, 8),
        description: `文件会挪到 ${trashNote(agent)}`,
        action: '删除',
        destructive: true,
      })
      if (!ok) return false
      try {
        await api('/api/session/delete', { method: 'POST', body: { project, agent, id: s.id } })
        toast.success('已删除')
        refresh()
        return true
      } catch (e) {
        toast.error((e as Error).message)
        return false
      }
    },
    [refresh],
  )

  const renameSession = useCallback(
    async (id: string, title: string) => {
      try {
        await api('/api/session/title', { method: 'POST', body: { id, title } })
        return true
      } catch (e) {
        toast.error((e as Error).message)
        return false
      } finally {
        refresh()
      }
    },
    [refresh],
  )

  const closeChat = useCallback(
    async (t: Pick<TmuxSession, 'name' | 'title' | 'agent' | 'status'>, how?: CloseHow) => {
      const agent = agentOf(t.agent)
      const who = agentLabel[agent]
      const busy = t.status === 'running'
      if (how === 'delete' || busy) {
        const first = busy ? `${who} 还在干活，这一轮会被打断；` : `tmux 里的 ${who} 会被关掉，`
        const ok = await confirm({
          title: { end: '结束对话？', archive: '归档对话？', delete: '删除对话？' }[how ?? 'end'],
          subject: t.title,
          description: {
            end: `${first}会话记录还在，之后可以从项目里接着说。`,
            archive: `${first}会话记录收进项目的「已归档」，随时可以取消归档、接着说。`,
            delete: `${first}会话记录挪到 ${trashNote(agent)}`,
          }[how ?? 'end'],
          action: { end: '结束对话', archive: '归档', delete: '删除' }[how ?? 'end'],
          destructive: how === 'delete',
        })
        if (!ok) return false
      }
      try {
        const r = await api<{ archived?: { project: string; agent: Agent; id: string } }>(
          `/api/chats/${encodeURIComponent(t.name)}${how ? `?${how}=1` : ''}`,
          { method: 'DELETE' },
        )
        // 撤销只能把会话记录从「已归档」里拿回来，tmux 里的 CLI 已经关了，要接着说从项目里续
        const a = r.archived
        toast.success({ end: '对话已结束', archive: '对话已归档', delete: '对话已删除' }[how ?? 'end'], {
          // 没问就做了的，后果在这儿说一声
          description: how ? undefined : '会话记录还在，可以从项目里接着说',
          action: a ? { label: '撤销', onClick: () => void archiveSession(a.project, a, false) } : undefined,
        })
        return true
      } catch (e) {
        toast.error((e as Error).message)
        return false
      } finally {
        refresh()
      }
    },
    [refresh, archiveSession],
  )

  const closeTerminal = useCallback(
    async (t: Pick<TmuxSession, 'name' | 'command' | 'agent' | 'idle'>) => {
      // 里面什么都没在跑的直接关；跑着东西的先问一句
      const inside = t.agent ? agentLabel[agentOf(t.agent)] : t.command
      if (!t.idle) {
        const ok = await confirm({ title: '关闭终端？', subject: t.name, description: `里面的 ${inside} 会被结束。`, action: '关闭终端', destructive: true })
        if (!ok) return false
      }
      try {
        await api(`/api/tmux/${encodeURIComponent(t.name)}`, { method: 'DELETE' })
        toast.success(`已关闭 ${t.name}`)
        return true
      } catch (e) {
        toast.error((e as Error).message)
        return false
      } finally {
        refresh()
      }
    },
    [refresh],
  )

  // 每台机器上的对话都在后台预取一份进浏览器（lib/chat-prefetch.ts）：切过去第一屏是现成的，节点上的也不用等
  useEffect(() => {
    if (!fresh) return
    prefetchChats([
      ...liveTmux.map((session) => ({ host: HOST, session })),
      ...machines.filter((m) => m.host !== HOST && m.online).flatMap((m) => (m.sessions ?? []).map((session) => ({ host: m.host, session }))),
    ])
  }, [fresh, liveTmux, machines])

  // 服务器的到了就记下来，下次打开先用它
  useEffect(() => {
    if (fresh) writeLocal(CACHE_KEY, { projects, tmux, sessions, agents, name, machines } satisfies Cached)
  }, [fresh, projects, tmux, sessions, agents, name, machines])
  useEffect(() => {
    if (fresh) writeLocal(PINS_KEY, pins, '')
  }, [fresh, pins])
  // 也留一份给换机器之后的页面（见 carry）
  useEffect(() => {
    if (fresh && machinesFresh) carry = { host: HOST, at: Date.now(), machines, tmux }
  }, [fresh, machinesFresh, machines, tmux])

  const value = useMemo(
    () => ({
      projects,
      tmux: liveTmux,
      sessions,
      expanded,
      sessionFilter,
      setSessionFilter,
      loaded,
      fresh,
      agents,
      name,
      root,
      machines,
      offline,
      pins,
      pinChat,
      unpinChat,
      refresh,
      refreshTmux,
      toggleProject,
      showHidden,
      setShowHidden,
      hideProject,
      projectName,
      renameProject,
      deleteProject,
      archiveSession,
      deleteSession,
      renameSession,
      closeChat,
      closeTerminal,
      setAvailableAgents,
    }),
    [
      projects,
      liveTmux,
      sessions,
      expanded,
      sessionFilter,
      setSessionFilter,
      loaded,
      fresh,
      agents,
      name,
      root,
      machines,
      offline,
      pins,
      pinChat,
      unpinChat,
      refresh,
      refreshTmux,
      toggleProject,
      showHidden,
      hideProject,
      projectName,
      renameProject,
      deleteProject,
      archiveSession,
      deleteSession,
      renameSession,
      closeChat,
      closeTerminal,
      setAvailableAgents,
    ],
  )
  return (
    <DataContext.Provider value={value}>
      <AttentionSignals tmux={liveTmux} machines={machines} loaded={fresh} />
      {children}
    </DataContext.Provider>
  )
}

export function useData() {
  const d = useContext(DataContext)
  if (!d) throw new Error('useData 必须在 DataProvider 里用')
  return d
}
