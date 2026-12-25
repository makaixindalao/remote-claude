import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { ArchiveIcon, ArchiveRestoreIcon, EllipsisVerticalIcon, PencilIcon, SquareTerminalIcon, Trash2Icon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Skeleton } from '@/components/ui/skeleton'
import { LoadOlder } from '@/components/load-older'
import { NotFound } from '@/components/not-found'
import { PageHeader } from '@/components/page-header'
import { PinContext, usePins } from '@/components/pin'
import { useRenaming } from '@/components/title-input'
import { SidePanel, useSidePanelOpen } from '@/components/side-panel'
import { StartComposer } from '@/components/start-composer'
import { SubagentSource } from '@/lib/subagent-source'
import { readBig, writeBig } from '@/lib/cache'
import { StatusDot, statusLabel } from '@/components/state-dot'
import { Transcript } from '@/components/transcript'
import { ViewMenuItems, ViewToggles } from '@/components/view-toggles'
import { useData } from '@/hooks/use-data'
import { useLoadOlder } from '@/hooks/use-load-older'
import { agentLabel, agentOf, hasChat } from '@/lib/agents'
import { api, type Page, type SessionInfo } from '@/lib/api'
import { timeAgo } from '@/lib/format'
import { usePane } from '@/lib/panes'
import { href, termName } from '@/lib/route'
import { toolDetails } from '@/lib/tool-details'
import { useView } from '@/lib/view'
import { cn } from '@/lib/utils'

// 只拿最后一页、工具只带摘要（见 ../../../session_page.go）；往上翻再要更早的，展开工具卡片再取全文
type Data = Page & { session: SessionInfo; truncated: boolean }

export function SessionView({ project, id, agent: agentParam }: { project: string; id: string; agent?: string }) {
  const agent = agentOf(agentParam)
  const [data, setData] = useState<Data | null>(null)
  const [error, setError] = useState('')
  const scrollRef = useRef<HTMLDivElement>(null)
  const { projects, archiveSession, deleteSession, renameSession, projectName } = useData()
  const renaming = useRenaming()
  const view = useView()
  const pane = usePane() // 分着栏（lib/panes.ts）时这一页只是其中一栏

  const query = `project=${encodeURIComponent(project)}&agent=${agent}&id=${encodeURIComponent(id)}`
  const tools = useMemo(() => toolDetails(`/api/session/tools?${query}&`), [query])

  // 先摆上次缓存的最后一页（lib/cache.ts），服务器的到了再换上；服务器连不上就留着缓存，提示一句
  const [stale, setStale] = useState<'cache' | 'offline' | ''>('')
  useEffect(() => {
    let alive = true
    let got = false
    setData(null)
    setStale('')
    readBig<Data>(`session:${query}`).then((c) => {
      if (alive && c && !got) {
        setData(c)
        setStale('cache')
      }
    })
    api<Data>(`/api/session?${query}`)
      .then((d) => {
        if (!alive) return
        got = true
        setData(d)
        setStale('')
        void writeBig(`session:${query}`, d)
      })
      .catch((e) => {
        if (!alive) return
        got = true
        setStale((st) => (st === 'cache' ? 'offline' : st))
        setData((d) => {
          if (!d) setError(e.message)
          return d
        })
      })
    return () => {
      alive = false
    }
  }, [query])

  // 往上翻的时候，你发的那条话停在最上面（components/pin.tsx）
  const landed = useRef(false)
  const atBottom = useRef(true)
  const pins = usePins(scrollRef, (active) => {
    if (active) atBottom.current = false
  })
  const older = useLoadOlder(
    scrollRef,
    data?.start,
    !!data?.more,
    async (before) => {
      const d = await api<Data>(`/api/session?${query}&before=${before}`)
      setData((old) =>
        old && old.start === before ? { ...old, entries: [...d.entries, ...old.entries], start: d.start, more: d.more, lead: d.lead } : old,
      )
    },
    pins,
    () => atBottom.current,
  )
  // 引出最后这一轮的那句话单独带来的（data.lead）：按钮摆在那句话下面
  const gap = useMemo(() => <LoadOlder more={!!data?.more} loading={older.loading} between onLoad={older.trigger} />, [data?.more, older.loading, older.trigger])

  // 会话记录一般是来接着干的，打开就落在最底下（只在刚打开时；往上翻加载的那几页不动）。
  // 先摆的是缓存：服务器的换上来时人还在底下，就再贴一次底
  useLayoutEffect(() => {
    const el = scrollRef.current
    if (!data || !el) return
    if (!landed.current || (stale === '' && atBottom.current)) el.scrollTop = el.scrollHeight
    landed.current = true
  }, [data, stale])

  const s = data?.session
  const root = cwdRoot(projects, project)
  const sessionCwd = root ? (s?.cwd?.startsWith(root) ? s.cwd : root) : undefined
  const panelOpen = useSidePanelOpen(!!sessionCwd)
  async function toggleArchive() {
    if (!s) return
    await archiveSession(project, s, !s.archived)
    setData((d) => d && { ...d, session: { ...d.session, archived: !s.archived } })
  }
  // 改完名（清空的话是回到自动起的）以服务器算出来的为准
  async function rename(title: string) {
    if (!(await renameSession(id, title))) return
    const d = await api<Data>(`/api/session?${query}`).catch(() => null)
    if (d) setData((old) => old && { ...old, session: { ...old.session, title: d.session.title } })
  }
  return (
    <>
      <PageHeader
        title={s?.title || '会话记录'}
        rename={s && { value: s.title, ...renaming, onSave: rename }}
        subtitle={
          s && [agent !== 'claude' && agentLabel[agent], projectName(project), s.worktree && `worktree ${s.worktree}`, timeAgo(s.mtime)].filter(Boolean).join(' · ')
        }
      >
        {/* 会话还没拿到（或者不存在）时，页头不给任何针对它的操作。
            正在 tmux 里跑、rcweb 认得的 claude / codex 是网页对话，打开它；认不出的、grok 只能接回终端；
            没在跑的：claude / codex 在底下的输入框里接着说（起一个网页对话），也能新开一个 tmux 续它 */}
        {s?.tmux && s.status && hasChat(agent) ? (
          <Button size="sm" asChild>
            <a href={href.chat(s.tmux)} aria-label="打开对话">
              <StatusDot status={s.status} agent={agent} plain />
              <span className="hidden @2xl/header:inline">打开对话 · {statusLabel[s.status]}</span>
            </a>
          </Button>
        ) : s?.tmux ? (
          <Button size="sm" asChild>
            <a href={href.term(s.tmux, { mode: 'attach' })} aria-label="接回终端">
              {s.status ? <StatusDot status={s.status} agent={agent} plain /> : <SquareTerminalIcon />}
              <span className="hidden @2xl/header:inline">接回终端{s.status && ` · ${statusLabel[s.status]}`}</span>
            </a>
          </Button>
        ) : (
          s && (
            <Button size="sm" variant={hasChat(agent) ? 'outline' : 'default'} asChild>
              <a href={href.term(termName(project, id, agent), { project, mode: agent, resume: id })} aria-label="终端里继续">
                <SquareTerminalIcon /> <span className="hidden @2xl/header:inline">终端里继续</span>
              </a>
            </Button>
          )
        )}
        {s && <ViewToggles />}
        {s && (
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon-sm" aria-label="会话操作">
                <EllipsisVerticalIcon />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="max-sm:w-60" onCloseAutoFocus={renaming.onMenuClosed}>
              <DropdownMenuItem onClick={renaming.fromMenu}>
                <PencilIcon /> 重命名
              </DropdownMenuItem>
              {s.tmux && s.status && hasChat(agent) && (
                s.via && s.via !== 'orca-chat' ? (
                  <DropdownMenuItem asChild>
                    <a href={href.term(s.tmux, { project, mode: agent, resume: id })}>
                      <SquareTerminalIcon /> 在终端里继续
                    </a>
                  </DropdownMenuItem>
                ) : !s.via ? (
                  <DropdownMenuItem asChild>
                    <a href={href.term(s.tmux, { mode: 'attach' })}>
                      <SquareTerminalIcon /> 接回终端
                    </a>
                  </DropdownMenuItem>
                ) : null
              )}
              <DropdownMenuItem onClick={toggleArchive}>
                {s.archived ? <ArchiveRestoreIcon /> : <ArchiveIcon />}
                {s.archived ? '取消归档' : '归档'}
              </DropdownMenuItem>
              <DropdownMenuItem variant="destructive" onClick={() => deleteSession(project, s).then((ok) => ok && pane.navigate(href.project(project)))}>
                <Trash2Icon /> 删除
              </DropdownMenuItem>
              <ViewMenuItems />
            </DropdownMenuContent>
          </DropdownMenu>
        )}
      </PageHeader>
      {error ? (
        <NotFound
          title="打不开这个会话"
          actions={
            <>
              <Button asChild>
                <a href={href.project(project)}>回到 {projectName(project)}</a>
              </Button>
              <Button variant="outline" asChild>
                <a href={href.home()}>回首页</a>
              </Button>
            </>
          }
        >
          {error}。可能已经被删除、挪走，或者链接不完整。
        </NotFound>
      ) : (
        <div className="flex min-h-0 flex-1">
          <div className={cn('flex min-w-0 flex-1 flex-col', panelOpen && (pane.compact ? 'hidden' : 'max-md:hidden'))}>
            {stale === 'offline' && (
              <div className="shrink-0 border-b bg-amber-500/10 px-4 py-2 text-center text-xs text-amber-800 dark:text-amber-200">
                连不上服务器，显示的是这个浏览器上次缓存的内容
              </div>
            )}
            <div
              ref={scrollRef}
              onScroll={(e) => {
                if (pins.isJumping()) return
                const el = e.currentTarget
                atBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 80
              }}
              className="min-h-0 flex-1 overflow-y-auto"
            >
              <div className="mx-auto flex max-w-3xl flex-col gap-3 px-4 py-6">
                {!data && [0, 1, 2].map((i) => <Skeleton key={i} className="h-16 rounded-lg" />)}
                {data && !data.lead && <LoadOlder more={data.more} loading={older.loading} truncated={data.truncated} onLoad={older.trigger} />}
                {data && (
                  // 子代理的过程：所有支持网页对话的 CLI 都挂同一个子代理日志接口
                  <SubagentSource.Provider value={hasChat(agent) ? `/api/session/agent?${query}&` : undefined}>
                    <PinContext.Provider value={pins}>
                      <Transcript
                        entries={data.entries}
                        offset={data.start}
                        lead={data.lead}
                        gap={gap}
                        tools={tools}
                        cwd={s?.cwd}
                        thinkingOpen={view.thinking}
                        toolMode={view.tools}
                      />
                    </PinContext.Provider>
                  </SubagentSource.Provider>
                )}
              </div>
            </div>
            {data && !s?.tmux && hasChat(agent) && <StartComposer project={project} sessionId={id} agent={agent} placeholder="接着这个会话说（/ 看命令）" />}
          </div>
          {s && <SidePanel cwd={sessionCwd} project={project} />}
        </div>
      )}
    </>
  )
}

// 会话记录里的 cwd 可能是另一台机器的路径（rcsync 同步过来的），不在这台机器上就用项目目录
function cwdRoot(projects: { name: string; path: string }[], project: string) {
  return projects.find((p) => p.name === project)?.path ?? ''
}
