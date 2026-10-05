import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { ArrowDownIcon, EllipsisVerticalIcon, Loader2Icon, PencilIcon, SquareIcon, SquareTerminalIcon, Trash2Icon, TriangleAlertIcon, XIcon } from 'lucide-react'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Composer, type WebCommand } from '@/components/composer'
import { LoadOlder } from '@/components/load-older'
import { NotFound } from '@/components/not-found'
import { PageHeader } from '@/components/page-header'
import { useRenaming } from '@/components/title-input'
import { PermissionCard } from '@/components/permission-card'
import { TerminalDialogCard } from '@/components/terminal-dialog'
import { QueuedMessages } from '@/components/queued'
import { Spark } from '@/components/spark'
import { StatusDot, statusLabel, useBeat } from '@/components/state-dot'
import { AgentsPanel } from '@/components/subagents'
import { SidePanel, useSidePanelOpen } from '@/components/side-panel'
import { Transcript } from '@/components/transcript'
import { ViewToggles } from '@/components/view-toggles'
import { useChat } from '@/hooks/use-chat'
import { useLoadOlder } from '@/hooks/use-load-older'
import { useData } from '@/hooks/use-data'
import { useHistory } from '@/hooks/use-history'
import { agentLabel, agentOf, defaultMode } from '@/lib/agents'
import type { Entry } from '@/lib/api'
import { modelName } from '@/lib/models'
import { agentColor, statusText } from '@/lib/palette'
import { SubagentSource } from '@/lib/subagent-source'
import { rememberSettings, type Settings } from '@/lib/prefs'
import { href, navigate } from '@/lib/route'
import { useView } from '@/lib/view'
import { cn } from '@/lib/utils'

// 网页对话：tmux 里的 claude（见 ../../chat.go）。id 就是 tmux 会话名，右上角「终端」切到同一个 TUI
export function ChatView({ id }: { id: string }) {
  const chat = useChat(id)
  const { refresh, closeChat, renameSession } = useData()
  const renaming = useRenaming()
  const { info, entries, pending, live, conn, result } = chat
  const agent = agentOf(info?.agent)
  const who = agentLabel[agent]
  const history = useHistory(info?.project)
  const view = useView()
  const panelOpen = useSidePanelOpen(!!info)
  const scrollRef = useRef<HTMLDivElement>(null)
  const stick = useRef(true)
  const [atBottom, setAtBottom] = useState(true)

  // 侧栏的状态点每 10 秒才轮询一次，本页知道得更早，状态一变就让它刷新
  useEffect(() => {
    if (info) refresh()
  }, [info?.status, info?.title, refresh])

  // 页面开着、人看得见，「已完成」就算读过了
  const status = info?.status
  const seen = chat.seen
  useEffect(() => {
    if (status !== 'done') return
    const mark = () => document.visibilityState === 'visible' && seen()
    mark()
    document.addEventListener('visibilitychange', mark)
    return () => document.removeEventListener('visibilitychange', mark)
  }, [status, seen])

  // 人在底部时跟着新内容往下滚；往上翻看历史时不打扰
  useLayoutEffect(() => {
    const el = scrollRef.current
    if (el && stick.current) el.scrollTop = el.scrollHeight
  }, [entries, live, pending, result])

  // 代码高亮、图片、mermaid 这些是渲染完才撑高的，上面那个跟不到：内容区一变高就再贴一次底
  const contentRef = useRef<HTMLDivElement>(null)
  useEffect(() => {
    const el = contentRef.current
    if (!el) return
    const ro = new ResizeObserver(() => {
      const box = scrollRef.current
      if (box && stick.current) box.scrollTop = box.scrollHeight
    })
    ro.observe(el)
    return () => ro.disconnect()
  }, [])

  // 快照只带了最后一页，往上翻到顶再要更早的
  const older = useLoadOlder(scrollRef, info && chat.start, chat.more, chat.loadOlder)

  const onScroll = () => {
    const el = scrollRef.current
    if (!el) return
    const bottom = el.scrollHeight - el.scrollTop - el.clientHeight < 80
    stick.current = bottom
    setAtBottom(bottom)
  }
  const toBottom = () => {
    const el = scrollRef.current
    if (el) el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' })
  }

  const running = info?.state === 'running'
  // 等你回答，但网页上没有卡片：TUI 自己弹了框（终端页开着时来的请求、rcweb 重启前挂着的、/model 这类选择列表），得去终端里处理。
  // 网页上有卡片时 TUI 可能也同时弹着同一个框，在这里答了它那边也就关了，不用提
  // 终端里那个框认得出来（选择列表）的话直接显示成卡片，在这里就能选；认不出来的才提示去终端
  const dialog = pending.length === 0 ? chat.dialog : undefined
  // 还没连上时摆的是浏览器里缓存的上次的样子，终端里现在有没有框、认不认得出来都还不知道，先不下结论
  const inTerminal = conn === 'open' && pending.length === 0 && !dialog && (info?.status === 'waiting' || !!info?.dialog)

  // 结束：关掉 tmux 里的 claude，会话记录还在；remove 是删除：记录也挪进回收站
  const close = (remove = false) => closeChat({ name: id, title: info?.title, agent }, remove)

  // 同一个 tmux 会话、同一个 TUI，直接切过去；那边能用所有交互命令
  const toTerminal = () => navigate(href.term(id, { mode: 'attach' }))

  const webCommands = useMemo<WebCommand[]>(
    () => [
      { name: 'exit', description: `结束这个对话（关掉 tmux 里的 ${who}，会话记录还在）`, run: () => close().then((ok) => ok && navigate(href.home())) },
      { name: 'resume', description: '打开这个项目的会话列表', run: () => info && navigate(href.project(info.project)) },
      { name: 'terminal', description: '切到网页终端（同一个 TUI，所有交互命令都能用）', run: toTerminal },
    ],
    [info],
  )

  const settings: Settings = { model: info?.model || 'default', effort: info?.effort ?? '', mode: info?.permissionMode ?? defaultMode[agent] }
  function onSettings(next: Settings) {
    if (next.model !== settings.model) chat.setModel(next.model)
    if (next.mode !== settings.mode) chat.setMode(next.mode)
    if (next.effort && next.effort !== settings.effort) chat.setEffort(next.effort)
    rememberSettings(next, agent)
  }
  // 页头写实际回复的模型（被降级时和选的不一样），还没回过就写 CLI 解析成的全名
  const shownModel = info && (info.actualModel || info.resolvedModel)

  if (conn === 'gone') {
    return (
      <>
        <PageHeader title="对话已不在" />
        <NotFound
          title="这个对话已经结束了"
          actions={
            info?.sessionId && info.project ? (
              <Button asChild>
                <a href={href.session(info.project, info.sessionId)}>打开会话记录，接着说</a>
              </Button>
            ) : (
              <Button asChild>
                <a href={info ? href.project(info.project) : href.home()}>{info ? '去项目里找' : '回首页'}</a>
              </Button>
            )
          }
        >
          tmux 里的 {who} 已经退出了（/exit、结束对话，或者机器重启过）。会话记录还在，打开它就能接着说。
        </NotFound>
      </>
    )
  }

  // 读屏软件：有请求等你、断线、这一轮做完时念一句
  const announce =
    pending.length > 0
      ? pending[0].tool === 'AskUserQuestion'
        ? `${who} 有问题想问你`
        : `${who} 等你批准：${pending[0].tool}`
      : inTerminal || dialog
        ? `${who} 在终端里等你处理`
        : conn === 'retrying'
        ? '连接断了，正在重连'
        : result?.ok
          ? `${who} 这一轮做完了`
          : ''

  return (
    <>
      <PageHeader
        title={info?.title || '新对话'}
        subtitle={info && [agent !== 'claude' && who, info.project, shownModel && modelName(shownModel, chat.catalog)].filter(Boolean).join(' · ')}
        // 名称是 claude 自己起的；双击（或者右边菜单里的「重命名」）手动改，改了的优先
        rename={info?.sessionId ? { value: info.title, ...renaming, onSave: (title) => renameSession(info.sessionId, title) } : undefined}
      >
        {info && (
          <>
            <Badge variant="outline" className={cn('hidden gap-1 sm:inline-flex', statusText[info.status])}>
              <StatusDot status={info.status} agent={agent} />
              {statusLabel[info.status]}
            </Badge>
            {/* 先摆的是浏览器里缓存的上次的样子，连上服务器之前标一下 */}
            {conn === 'connecting' && (
              <span className="flex items-center gap-1 text-xs text-muted-foreground" role="status">
                <Loader2Icon className="size-3 animate-spin" />
                <span className="hidden sm:inline">同步中</span>
              </span>
            )}
            {/* 手机上放不下徽标，至少留个点 */}
            <span className="sm:hidden" role="img" aria-label={statusLabel[info.status]}>
              <StatusDot status={info.status} agent={agent} />
            </span>
          </>
        )}
        {running && (
          <Button variant="outline" size="sm" onClick={chat.interrupt}>
            <SquareIcon /> 中断
          </Button>
        )}
        <Button variant="outline" size="sm" onClick={toTerminal} aria-label="切到终端" title="切到网页终端：同一个 TUI">
          <SquareTerminalIcon /> <span className="hidden sm:inline">终端</span>
        </Button>
        <ViewToggles />
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="ghost" size="icon-sm" aria-label="对话操作">
              <EllipsisVerticalIcon />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" onCloseAutoFocus={renaming.onMenuClosed}>
            {info?.sessionId && (
              <DropdownMenuItem onClick={renaming.fromMenu}>
                <PencilIcon /> 重命名
              </DropdownMenuItem>
            )}
            {info?.sessionId && (
              <DropdownMenuItem asChild>
                <a href={href.session(info.project, info.sessionId, agent)}>查看会话记录</a>
              </DropdownMenuItem>
            )}
            <DropdownMenuItem onClick={toTerminal}>
              <SquareTerminalIcon /> 切到终端
            </DropdownMenuItem>
            <DropdownMenuItem onClick={() => close().then((ok) => ok && navigate(href.home()))}>
              <XIcon /> 结束对话
            </DropdownMenuItem>
            <DropdownMenuItem variant="destructive" onClick={() => close(true).then((ok) => ok && navigate(href.home()))}>
              <Trash2Icon /> 删除对话
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </PageHeader>

      <div className="flex min-h-0 flex-1">
        {/* 手机上终端面板占满屏，对话先藏起来 */}
        <div className={cn('flex min-w-0 flex-1 flex-col', panelOpen && 'max-md:hidden')}>
          <div className="relative min-h-0 flex-1">
            <div ref={scrollRef} onScroll={onScroll} className="h-full overflow-y-auto">
              <div ref={contentRef} className="mx-auto flex max-w-3xl flex-col gap-3 px-4 py-5">
                {conn === 'connecting' && !info && <p className="text-center text-sm text-muted-foreground">连接中…</p>}
                <LoadOlder more={chat.more} loading={older.loading} onLoad={older.trigger} />
                {info && entries.length === 0 && (
                  <div className="py-16 text-center text-sm text-muted-foreground">
                    <p>在 {info.cwd} 里</p>
                    <p className="mt-1">发条消息开始吧</p>
                  </div>
                )}
                <SubagentSource.Provider value={`/api/chats/${encodeURIComponent(id)}/agent?`}>
                  <Transcript
                    entries={entries}
                    offset={chat.start}
                    tools={chat.tools}
                    cwd={info?.cwd}
                    live={running}
                    animateFrom={chat.baseline}
                    thinkingOpen={view.thinking}
                    toolMode={view.tools}
                  />
                  <AgentsPanel agents={chat.agents} cwd={info?.cwd} />
                </SubagentSource.Provider>
                {live && (
                  <div className="animate-in text-sm leading-relaxed whitespace-pre-wrap duration-300 fade-in">
                    {live}
                    <span className="ml-0.5 inline-block h-4 w-1.5 animate-pulse rounded-[1px] bg-primary align-text-bottom" />
                  </div>
                )}
                {running && pending.length === 0 && !inTerminal && !dialog && <Activity activity={activityOf(info?.activity, entries)} since={turnStart(entries)} color={agentColor[agent]} />}
                <QueuedMessages items={chat.queue} />
                {result?.ok && !running && (
                  <p className="text-xs text-muted-foreground">
                    完成 · {(result.durationMs / 1000).toFixed(1)}s{result.cost > 0 && ` · $${result.cost.toFixed(4)}`}
                  </p>
                )}
                {info?.status === 'error' && !running && (
                  <Alert variant="destructive">
                    <TriangleAlertIcon />
                    <AlertTitle>这一轮出错停下了</AlertTitle>
                    {info.detail && <AlertDescription className="break-words">{info.detail}</AlertDescription>}
                  </Alert>
                )}
              </div>
            </div>
            {!atBottom && (
              <Button size="icon-sm" variant="secondary" className="absolute right-4 bottom-3 rounded-full shadow" onClick={toBottom}>
                <ArrowDownIcon />
              </Button>
            )}
          </div>

          {conn === 'retrying' && (
            <div className="flex items-center justify-center gap-2 border-t bg-amber-500/10 py-1.5 text-xs text-amber-700 dark:text-amber-300">
              <Loader2Icon className="size-3.5 animate-spin" /> 连接断了，正在重连（{who} 在服务器上照常跑）
            </div>
          )}

          {inTerminal && (
            <div className="flex shrink-0 flex-wrap items-center justify-center gap-x-3 gap-y-1.5 border-t bg-amber-500/10 px-4 py-2 text-sm text-amber-800 dark:text-amber-200">
              <span className="min-w-0 text-center">
                {who} 在终端里等你处理{info?.detail ? `：${info.detail}` : '（权限确认、提问或者选择列表）'}
              </span>
              <Button size="sm" variant="outline" className="shrink-0 bg-background" onClick={toTerminal}>
                <SquareTerminalIcon /> 去终端处理
              </Button>
            </div>
          )}

          {dialog && (
            <div className="max-h-[70dvh] shrink-0 overflow-y-auto border-t bg-muted/30 px-4 py-3">
              <div className="mx-auto max-w-3xl">
                <TerminalDialogCard key={dialog.id} dialog={dialog} skew={chat.skew} agent={agent} onChoose={chat.chooseDialog} onHold={chat.hold} onTerminal={toTerminal} />
              </div>
            </div>
          )}

          {pending.length > 0 && (
            <div className="max-h-[60dvh] shrink-0 space-y-2 overflow-y-auto border-t bg-muted/30 px-4 py-3">
              <div className="mx-auto max-w-3xl space-y-2">
                {pending.map((p, i) => (
                  <PermissionCard key={p.id} req={p} onAnswer={chat.answer} agent={agent} autoFocus={i === 0} skew={chat.skew} onHold={chat.hold} />
                ))}
              </div>
            </div>
          )}

          <Composer
            agent={agent}
            catalog={chat.catalog}
            settings={settings}
            onSettings={onSettings}
            live={info && { resolved: info.resolvedModel, actual: info.actualModel }}
            webCommands={webCommands}
            // 有请求等你处理时先别让发消息：桌面上输入框有焦点，一按回车就误发了（TUI 里这时也打不了字）
            disabled={conn !== 'open' || pending.length > 0 || inTerminal || !!dialog}
            // 运行中不另写提示：输入框照常能发（发的会先排队），占位字留给 Claude 的建议
            placeholder={pending.length > 0 || dialog ? '先处理上面的请求' : inTerminal ? '先到终端里处理掉那个对话框' : undefined}
            running={running}
            onSend={chat.sendText}
            onInterrupt={chat.interrupt}
            suggestion={chat.suggestion}
            history={history}
            autoFocus
          />
        </div>
        {info && <SidePanel cwd={info.cwd} project={info.project} />}
      </div>
      <div className="sr-only" role="status" aria-live="polite">
        {announce}
      </div>
    </>
  )
}

// hooks 只报「思考中」和「在跑哪个工具」；最后一条是 Claude 刚写出来的字、又没在跑工具，就算正在回复
function activityOf(activity: string | undefined, entries: Entry[]) {
  const last = entries.at(-1)
  if (activity === 'thinking' && last?.role === 'assistant' && last.blocks.some((b) => b.t === 'text')) return 'text'
  return activity ?? ''
}

// Claude Code 那一行：逐帧的星（按在干嘛换动作）+ 扫光的「思考中… / 正在回复… / 正在运行 Bash…」
// 扫光是灰字上扫过一道陶土色的光（claude.ai 的思路），和星踩同一个节拍
function Activity({ activity, since, color }: { activity: string; since?: number; color: string }) {
  const compacting = activity === 'compacting'
  const label = activity.startsWith('tool:')
    ? `正在运行 ${activity.slice(5)}`
    : activity === 'text'
      ? '正在回复'
      : compacting
        ? '正在压缩上下文'
        : '思考中'
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(t)
  }, [])
  const secs = since ? Math.max(0, Math.floor((now - since) / 1000)) : undefined
  const beat = useBeat()
  return (
    <div className="flex animate-in items-center gap-2 py-1 text-sm duration-300 fade-in">
      <Spark state={activity.startsWith('tool:') ? 'tool' : activity === 'text' ? 'write' : 'think'} className="text-base" style={{ color }} />
      {secs !== undefined && (
        <span className="text-muted-foreground tabular-nums">{secs < 60 ? `${secs}s` : `${Math.floor(secs / 60)}m ${secs % 60}s`} ·</span>
      )}
      <span className="rc-shine font-medium" style={beat}>
        {label}…
      </span>
      {compacting && <span className="progress-indeterminate ml-1 w-28" role="progressbar" aria-label="正在压缩上下文" />}
    </div>
  )
}

// 这一轮从哪条用户消息开始：往回找最近一条带文字的用户消息（工具结果也是 user，不算）
function turnStart(entries: Entry[]) {
  for (let i = entries.length - 1; i >= 0; i--) {
    const e = entries[i]
    if (e.role === 'user' && !e.mid && e.ts && e.blocks.some((b) => b.t === 'text')) return Date.parse(e.ts) || undefined
  }
}
