import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { ArchiveIcon, ArrowDownIcon, EllipsisVerticalIcon, Loader2Icon, MoonIcon, PencilIcon, SquareIcon, SquareTerminalIcon, Trash2Icon, TriangleAlertIcon, Undo2Icon, XIcon } from 'lucide-react'
import { toast } from 'sonner'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { AutoRetry } from '@/components/auto-retry'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Composer, type WebCommand } from '@/components/composer'
import { LoadOlder } from '@/components/load-older'
import { NotFound } from '@/components/not-found'
import { PageHeader } from '@/components/page-header'
import { useRenaming } from '@/components/title-input'
import { PermissionCard } from '@/components/permission-card'
import { isScrollKey, PinContext, usePins, type Pins } from '@/components/pin'
import { TerminalDialogCard } from '@/components/terminal-dialog'
import { QueuedMessages } from '@/components/queued'
import { RewindCard, RewindContext, RewindListCard, RewindPicker, type RewindActions } from '@/components/rewind'
import { DrawnSpark, Spark } from '@/components/spark'
import { StartComposer } from '@/components/start-composer'
import { StatusDot, useBeat } from '@/components/state-dot'
import { AsleepMark, chatStatus } from '@/components/asleep-mark'
import { StreamText } from '@/components/stream-text'
import { AgentsPanel } from '@/components/subagents'
import { SidePanel, useSidePanelOpen } from '@/components/side-panel'
import { Transcript, saysSomething } from '@/components/transcript'
import { ViewMenuItems, ViewToggles } from '@/components/view-toggles'
import { useChat } from '@/hooks/use-chat'
import { useLoadOlder } from '@/hooks/use-load-older'
import { useData, type CloseHow } from '@/hooks/use-data'
import { useHistory } from '@/hooks/use-history'
import { agentLabel, agentOf, defaultMode, hasChat, type Agent } from '@/lib/agents'
import type { Entry } from '@/lib/api'
import { splitAttachments } from '@/lib/attachments'
import { modelName } from '@/lib/models'
import { agentColor } from '@/lib/palette'
import { SubagentSource } from '@/lib/subagent-source'
import { rememberSettings, type Settings } from '@/lib/prefs'
import { rewindTargets } from '@/lib/rewind'
import { usePane } from '@/lib/panes'
import { href } from '@/lib/route'
import { useView } from '@/lib/view'
import { cn } from '@/lib/utils'

// 网页对话：tmux 里的 claude / codex（见 ../../chat.go、../../chat_codex.go）。id 就是 tmux 会话名，右上角「终端」切到同一个 TUI
export function ChatView({ id }: { id: string }) {
  const chat = useChat(id)
  const { refreshTmux, closeChat, renameSession, projectName } = useData()
  // 分着栏（lib/panes.ts）的时候这一页只是其中一栏：跳转跳自己这一栏，挂在整个页面上的按键只在自己是当前栏时管
  const pane = usePane()
  const navigate = pane.navigate
  const renaming = useRenaming()
  const { info, entries, pending, live, conn, result } = chat
  const agent = agentOf(info?.agent)
  const who = agentLabel[agent]
  const history = useHistory(info?.project)
  const view = useView()
  const panelOpen = useSidePanelOpen(!!info)
  const scrollRef = useRef<HTMLDivElement>(null)
  const agentsPanelRef = useRef<HTMLElement>(null)
  const stick = useRef(true)
  const [atBottom, setAtBottom] = useState(true)

  // 侧栏的状态点每 10 秒才轮询一次，本页知道得更早，状态一变只刷 tmux 和机器状态（不用重拉 5 个接口）
  useEffect(() => {
    if (conn === 'open' && info) refreshTmux()
  }, [conn, info?.status, info?.title, refreshTmux])

  const runningTaskIds = useMemo(() => {
    if (!chat.agents.length) return undefined
    const s = new Set<string>()
    for (const a of chat.agents) if (a.toolUseId) s.add(a.toolUseId)
    return s.size ? s : undefined
  }, [chat.agents])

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

  // 人在底部时跟着新内容往下滚；往上翻看历史时不打扰。出错 / 等着自动重试的那一条也算新内容：它比记录先到，
  // 等下面的 ResizeObserver 来贴就晚了 —— 中间插进一个滚动事件，会把它多出来的这一截当成「人往上翻了」
  useLayoutEffect(() => {
    const el = scrollRef.current
    if (el && stick.current) el.scrollTop = el.scrollHeight
  }, [entries, live, pending, chat.queue, result, info?.status, info?.retry?.attempt, info?.retry?.at])

  // 代码高亮、图片、mermaid 这些是渲染完才撑高的，上面那个跟不到：内容区一变高就再贴一次底；
  // 没贴底时（如显式跳到近底吸顶消息后）同步刷新回底按钮显隐，避免内容增长后按钮一直藏着
  const contentRef = useRef<HTMLDivElement>(null)
  useEffect(() => {
    const el = contentRef.current
    if (!el) return
    const ro = new ResizeObserver(() => {
      const box = scrollRef.current
      if (!box) return
      if (stick.current) box.scrollTop = box.scrollHeight
      else setAtBottom(box.scrollHeight - box.scrollTop - box.clientHeight < 80)
    })
    ro.observe(el)
    return () => ro.disconnect()
  }, [conn === 'gone'])

  // pinHold：用户显式点吸顶消息后保持停在目标消息，不让尾随或延迟分页恢复的 scroll 事件把 stick 翻回 true；
  // 一旦用户手动滚轮/触摸/按键滚动或点回底，立刻解除
  const pinHold = useRef(false)
  const pinsRef = useRef<Pins | null>(null)
  const onScroll = () => {
    const el = scrollRef.current
    if (!el) return
    const bottom = el.scrollHeight - el.scrollTop - el.clientHeight < 80
    if (bottom && (pinsRef.current?.isJumping() || pinHold.current)) {
      if (!pinsRef.current?.isJumping()) setAtBottom(bottom)
      return
    }
    stick.current = bottom
    setAtBottom(bottom)
  }
  useEffect(() => {
    const el = scrollRef.current
    if (!el) return
    const release = () => {
      pinHold.current = false
    }
    const onKey = (e: KeyboardEvent) => {
      if (isScrollKey(e, el)) pinHold.current = false
    }
    el.addEventListener('wheel', release, { passive: true })
    el.addEventListener('touchstart', release, { passive: true })
    el.addEventListener('pointerdown', release, { passive: true })
    window.addEventListener('keydown', onKey, { passive: true })
    return () => {
      el.removeEventListener('wheel', release)
      el.removeEventListener('touchstart', release)
      el.removeEventListener('pointerdown', release)
      window.removeEventListener('keydown', onKey)
    }
  }, [conn === 'gone'])
  // 你发的那条话吸顶，点它往回跳（components/pin.tsx）。平滑滚动期间先松开贴底，且阻止 useLoadOlder 中途截断滚动；
  // 正常落定到目标消息后维持 pinHold、只更新回底按钮状态，直到用户主动滚动或点回底
  const pins = usePins(scrollRef, (active, settled) => {
    if (active) {
      pinHold.current = true
      stick.current = false
      setAtBottom(false)
    } else if (settled) {
      const el = scrollRef.current
      if (el) setAtBottom(el.scrollHeight - el.scrollTop - el.clientHeight < 80)
    } else {
      pinHold.current = false
      onScroll()
    }
  })
  pinsRef.current = pins

  // 快照只带了最后一页，往上翻到顶再要更早的
  const older = useLoadOlder(scrollRef, info && chat.start, chat.more, chat.loadOlder, pins, () => stick.current)
  // 这一轮太长、引出它的那句话单独带来的（chat.lead）：按钮摆在那句话下面，不在最上面。记住它，免得每次渲染都让记录重画
  const gap = useMemo(() => <LoadOlder more={chat.more} loading={older.loading} between onLoad={older.trigger} />, [chat.more, older.loading, older.trigger])
  const toBottom = () => {
    pinHold.current = false
    pins.stop('bottom')
    const el = scrollRef.current
    if (el) el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' })
  }
  // 点底部状态栏的「后台 N」：滚到后台任务面板（同时取消可能在进行中的吸顶跳转）
  useEffect(() => {
    const onJump = (e: Event) => {
      if ((e as CustomEvent<string>).detail !== id) return
      pinHold.current = false
      pins.stop()
      agentsPanelRef.current?.scrollIntoView({ behavior: 'smooth', block: 'center' })
    }
    window.addEventListener('rcweb:jump-tasks', onJump)
    return () => window.removeEventListener('rcweb:jump-tasks', onJump)
  }, [id, pins])

  const running = info?.state === 'running'
  // Orca 自己的对话（../../orca_chat.go）与原生协议直连对话（ACP / stream-json / app-server）：底下没有终端，切终端、回退、立即发送都没有
  const orcaChat = info?.via === 'orca-chat'
  const nativeChat = !!info?.via && !orcaChat
  const noTerm = orcaChat || nativeChat
  const where = orcaChat ? 'Orca 里' : nativeChat ? '网页里' : '终端里'
  // 有排着的消息（终端收下了、Claude 还没看到）：点中断会把它们马上发出去（和 TUI 的 Esc 一样）
  const queued = running && chat.queue.some((q) => q.state === 'queued')
  // 等你回答，但网页上没有卡片：TUI 自己弹了框（终端页开着时来的请求、rcweb 重启前挂着的、/model 这类选择列表），得去终端里处理。
  // 网页上有卡片时 TUI 可能也同时弹着同一个框，在这里答了它那边也就关了，不用提
  // 终端里那个框认得出来（选择列表）的话直接显示成卡片，在这里就能选；认不出来的才提示去终端
  const dialog = pending.length === 0 ? chat.dialog : undefined
  // 还没连上时摆的是浏览器里缓存的上次的样子，终端里现在有没有框、认不认得出来都还不知道，先不下结论。
  // 连着成立一会儿才说：请求刚来时 claude 先报「等你回答」、卡片随后才到，中间那一下不算
  const inTerminal = useSteady(conn === 'open' && pending.length === 0 && !dialog && (info?.status === 'waiting' || !!info?.dialog), 600)
  // 先摆着缓存（lib/chat-cache.ts，后台一直在预取，一般就是最新的），连上服务器要的那一下不标：
  // 节点上的对话经主机转，要一秒上下，标出来每切一次都闪一下。过了这么久还没连上才说
  const syncing = useSteady(conn === 'connecting', 1500)

  // 回退（components/rewind.tsx）：消息下面的「回退」、页头的「回退」/ 连按两下 Esc 打开的面板，都是请服务器在终端里
  // 选中那条，终端里的确认框作为 dialog（kind=rewind）推过来。只有 claude 有；在跑、在等你处理别的时候不行
  const targets = useMemo(() => (agent === 'claude' ? rewindTargets(entries, chat.start) : []), [agent, entries, chat.start])
  const [picking, setPicking] = useState(false)
  const [finding, setFinding] = useState<number>() // 点了哪条、服务器正在终端里找
  const canRewind = agent === 'claude' && !noTerm && conn === 'open' && !running && pending.length === 0 && !dialog && !inTerminal
  const startRewind = (ei: number) => {
    if (canRewind && finding === undefined && chat.rewind(ei)) setFinding(ei)
  }
  // 确认框来了 / 服务器报错了 / 等太久：放开
  useEffect(() => {
    if (dialog?.kind !== 'rewind') return
    setFinding(undefined)
    setPicking(false)
  }, [dialog?.kind, dialog?.id])
  useEffect(() => setFinding(undefined), [chat.errors])
  useEffect(() => {
    if (finding === undefined) return
    const t = setTimeout(() => setFinding(undefined), 20_000)
    return () => clearTimeout(t)
  }, [finding])
  useEffect(() => {
    if (!canRewind && finding === undefined) setPicking(false)
  }, [canRewind, finding])
  const rewindCtx = useMemo<RewindActions>(
    () => ({ targets: new Set(targets.map((t) => t.ei)), busy: finding, disabled: !canRewind, start: startRewind }),
    [targets, finding, canRewind],
  )
  // 和终端里一样：输入框空着时连按两下 Esc 打开回退面板。别的输入框、菜单、弹窗、终端里的 Esc 归它们自己
  useEffect(() => {
    if (!canRewind || picking) return
    let last = 0
    const onKey = (e: globalThis.KeyboardEvent) => {
      if (e.key !== 'Escape' || e.defaultPrevented || e.isComposing || e.repeat || !pane.active()) return
      const t = e.target as HTMLElement | null
      if (t?.closest('input, select, [contenteditable], [role=dialog], [role=menu], [role=listbox], .xterm') || (t instanceof HTMLTextAreaElement && t.value)) {
        last = 0
        return
      }
      if (Date.now() - last < 700) {
        last = 0
        setPicking(true)
      } else last = Date.now()
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [canRewind, picking])
  // 恢复了对话 / 还没回复就打断了（和 TUI 一样，那条从对话里拿掉）：那条消息放回输入框（终端输入框里的服务器已经清掉了）。
  // 附件没法原样放回去
  const [fill, setFill] = useState<{ text: string; seq: number }>()
  useEffect(() => {
    const r = chat.rewound
    if (!r) return
    const att = splitAttachments(r.text)
    setFill({ text: att ? att.text : r.text, seq: r.seq })
    const what = r.interrupted ? 'Claude 还没开始回复就打断了，那条消息撤回来放进了输入框' : '回退好了，那条消息放回了输入框'
    toast.info(att?.files.length ? `${what}；附件没跟着回来，要的话重新加上` : `${what}，改一改可以再发`)
  }, [chat.rewound?.seq])

  // 结束：关掉 tmux 里的 claude，会话记录还在；archive 再把记录归档，delete 再把记录挪进回收站
  const close = (how?: CloseHow) => closeChat({ name: id, title: info?.title, agent, status: running ? 'running' : info?.status }, how)

  // 同一个 tmux 会话、同一个 TUI，直接切过去；那边能用所有交互命令
  const toTerminal = () => navigate(href.term(id, { mode: 'attach' }))

  const webCommands = useMemo<WebCommand[]>(
    () => [
      { name: 'exit', description: noTerm ? `结束这个对话（关闭 ${who} 会话，会话记录还在）` : `结束这个对话（关掉 tmux 里的 ${who}，会话记录还在）`, run: () => close().then((ok) => ok && navigate(href.home())) },
      { name: 'resume', description: '打开这个项目的会话列表', run: () => info && navigate(href.project(info.project)) },
      ...(noTerm ? [] : [{ name: 'terminal', description: '切到网页终端（同一个 TUI，所有交互命令都能用）', run: toTerminal }]),
    ],
    [info],
  )

  const settings: Settings = {
    model: info?.model || 'default',
    effort: info?.effort ?? '',
    mode: info?.permissionMode ?? defaultMode[agent],
    ultracode: !!info?.ultracode,
  }
  function onSettings(next: Settings) {
    if (next.model !== settings.model) chat.setModel(next.model)
    if (next.mode !== settings.mode) chat.setMode(next.mode)
    if (next.effort && next.effort !== settings.effort) chat.setEffort(next.effort)
    if (!!next.ultracode !== settings.ultracode) chat.setUltracode(!!next.ultracode)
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
              // 接着说用底下的输入框；这里只是去看完整的记录
              <Button variant="outline" asChild>
                <a href={href.session(info.project, info.sessionId, agent)}>打开会话记录</a>
              </Button>
            ) : (
              <Button asChild>
                <a href={info ? href.project(info.project) : href.home()}>{info ? '去项目里找' : '回首页'}</a>
              </Button>
            )
          }
        >
          {info?.project
            ? `${noTerm ? who : `tmux 里的 ${who}`} 已经退出了（/exit、结束对话，或者机器重启过）。会话记录还在：在下面接着说（快捷命令也行），会重新起一个 ${who} 续上它。`
            : `${noTerm ? who : `tmux 里的 ${who}`} 已经退出了（/exit、结束对话，或者机器重启过）。会话记录还在，打开它就能接着说。`}
        </NotFound>
        {/* 和会话记录页底下的是同一个：续上以后多半还是同一个 tmux 名（地址不变），这一页自己重连 */}
        {info?.project && (
          <StartComposer
            project={info.project}
            sessionId={info.sessionId || undefined}
            agent={agent}
            placeholder={info.sessionId ? '接着这个会话说（/ 看命令）' : '在这个项目里开个新对话（/ 看命令）'}
            onStarted={(c) => (c.id === id ? chat.revive() : navigate(href.chat(c.id)))}
          />
        )}
      </>
    )
  }

  // 读屏软件：有请求等你、断线、这一轮做完时念一句
  const announce =
    pending.length > 0
      ? pending[0].tool === 'AskUserQuestion'
        ? `${who} 有问题想问你`
        : `${who} 等你批准：${pending[0].tool}`
      : dialog?.kind === 'rewind'
        ? '回退：选恢复对话、恢复代码，还是压缩'
        : inTerminal || dialog
        ? `${who} 在${where}等你处理`
        : conn === 'retrying'
        ? '连接断了，正在重连'
        : info?.status === 'error' && info.retry
        ? `${info.retry.what ?? '连接断了'}，${who} 这一轮停了，会自动重试`
        : result?.ok
          ? `${who} 这一轮做完了`
          : ''

  return (
    <>
      <PageHeader
        title={info?.title || '新对话'}
        subtitle={info && [agent !== 'claude' && who, projectName(info.project), shownModel && modelName(shownModel, chat.catalog)].filter(Boolean).join(' · ')}
        // 名称是 claude 自己起的；双击（或者右边菜单里的「重命名」）手动改，改了的优先
        rename={info?.sessionId ? { value: info.title, ...renaming, onSave: (title) => renameSession(info.sessionId, title) } : undefined}
      >
        {info && (
          <>
            <Badge variant="outline" className={cn('hidden gap-1 @2xl/header:inline-flex', chatStatus(info.status, info.asleep).className)}>
              <StatusDot status={info.status} agent={agent} />
              {chatStatus(info.status, info.asleep).label}
              {!!info.asleep && <AsleepMark />}
            </Badge>
            {/* 先摆的是浏览器里缓存的上次的样子，迟迟连不上服务器时标一下 */}
            {syncing && (
              <span className="flex items-center gap-1 text-xs text-muted-foreground" role="status">
                <Loader2Icon className="size-3 animate-spin" />
                <span className="hidden @2xl/header:inline">同步中</span>
              </span>
            )}
            {/* 手机上放不下徽标，至少留个点 */}
            <span className="@2xl/header:hidden" role="img" aria-label={chatStatus(info.status, info.asleep).label}>
              <StatusDot status={info.status} agent={agent} />
            </span>
          </>
        )}
        {running ? (
          <Button
            variant="outline"
            size="sm"
            onClick={chat.interrupt}
            aria-keyshortcuts="Escape"
            title={queued ? '中断（Esc）：这一轮停下，排着的消息马上发出去' : '中断（Esc）'}
          >
            <SquareIcon /> 中断
          </Button>
        ) : (
          agent === 'claude' &&
          info &&
          !noTerm && (
            // 没在跑的时候同一个位置是「回退」：终端里的 Esc Esc
            <Button
              variant="outline"
              size="sm"
              onClick={() => setPicking((p) => !p)}
              disabled={!canRewind && !picking}
              aria-expanded={picking}
              aria-label="回退到之前的某条消息"
              title="回退到之前的某条消息（终端里的 Esc Esc；输入框空着时连按两下 Esc）"
              className={cn(picking && 'text-(--rc-rewind)')}
            >
              <Undo2Icon /> <span className="hidden @2xl/header:inline">回退</span>
            </Button>
          )
        )}
        {/* 分栏里窄的那一栏先让出这个：右边「⋮」里也有 */}
        {!noTerm && (
          <Button variant="outline" size="sm" onClick={toTerminal} aria-label="切到终端" title="切到网页终端：同一个 TUI" className={cn(pane.compact && 'hidden @md/header:inline-flex')}>
            <SquareTerminalIcon /> <span className="hidden @2xl/header:inline">终端</span>
          </Button>
        )}
        <ViewToggles />
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="ghost" size="icon-sm" aria-label="对话操作">
              <EllipsisVerticalIcon />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className="max-sm:w-60" onCloseAutoFocus={renaming.onMenuClosed}>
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
            {!noTerm && (
              <DropdownMenuItem onClick={toTerminal}>
                <SquareTerminalIcon /> 切到终端
              </DropdownMenuItem>
            )}
            <DropdownMenuItem onClick={() => close().then((ok) => ok && navigate(href.home()))}>
              <XIcon /> 结束对话
            </DropdownMenuItem>
            {info?.sessionId && (
              <DropdownMenuItem onClick={() => close('archive').then((ok) => ok && navigate(href.home()))}>
                <ArchiveIcon /> 归档对话
              </DropdownMenuItem>
            )}
            <DropdownMenuItem variant="destructive" onClick={() => close('delete').then((ok) => ok && navigate(href.home()))}>
              <Trash2Icon /> 删除对话
            </DropdownMenuItem>
            <ViewMenuItems />
          </DropdownMenuContent>
        </DropdownMenu>
      </PageHeader>

      <div className="flex min-h-0 flex-1">
        {/* 手机上（和分栏里窄的那一栏）终端面板占满，对话先藏起来 */}
        <div className={cn('flex min-w-0 flex-1 flex-col', panelOpen && (pane.compact ? 'hidden' : 'max-md:hidden'))}>
          <div className="relative min-h-0 flex-1">
            <div ref={scrollRef} onScroll={onScroll} className="h-full overflow-y-auto">
              <div ref={contentRef} className="mx-auto flex max-w-3xl flex-col gap-3 px-4 py-6">
                {conn === 'connecting' && !info && <p className="text-center text-sm text-muted-foreground">连接中…</p>}
                {!chat.lead && <LoadOlder more={chat.more} loading={older.loading} onLoad={older.trigger} />}
                {info && entries.length === 0 && (
                  <div className="py-16 text-center text-sm text-muted-foreground">
                    <p>在 {info.cwd} 里</p>
                    <p className="mt-1">发条消息开始吧</p>
                  </div>
                )}
                {/* 子代理自己的过程：所有支持网页对话的 CLI 都挂同一个子代理日志接口 */}
                <SubagentSource.Provider value={hasChat(agent) ? `/api/chats/${encodeURIComponent(id)}/agent?` : undefined}>
                  <RewindContext.Provider value={rewindCtx}>
                    <PinContext.Provider value={pins}>
                      <Transcript
                        entries={entries}
                        offset={chat.start}
                        lead={chat.lead}
                        gap={gap}
                        tools={chat.tools}
                        cwd={info?.cwd}
                        live={running}
                        runningTasks={runningTaskIds}
                        animateFrom={chat.baseline}
                        thinkingOpen={view.thinking}
                        toolMode={view.tools}
                      />
                    </PinContext.Provider>
                  </RewindContext.Provider>
                  <AgentsPanel ref={agentsPanelRef} agents={chat.agents} cwd={info?.cwd} agent={agent} skew={chat.skew} />
                </SubagentSource.Provider>
                {live && (
                  <div className="animate-in text-sm leading-relaxed whitespace-pre-wrap duration-300 fade-in">
                    <StreamText text={live} />
                    <span className="ml-0.5 inline-block h-4 w-1.5 animate-pulse rounded-[1px] bg-primary align-text-bottom" />
                  </div>
                )}
                {running && pending.length === 0 && !inTerminal && !dialog && (
                  <Activity activity={activityOf(info?.activity, entries)} since={turnStart(entries)} skew={chat.skew} color={agentColor[agent]} agent={agent} />
                )}
                <QueuedMessages items={chat.queue} onSendNow={agent === 'claude' && !noTerm && running ? chat.sendNow : undefined} />
                {result?.ok && !running && (
                  <p className="text-xs text-muted-foreground">
                    完成 · {(result.durationMs / 1000).toFixed(1)}s{result.cost > 0 && ` · $${result.cost.toFixed(4)}`}
                  </p>
                )}
                {info?.status === 'error' &&
                  !running &&
                  (info.retry ? (
                    <AutoRetry key={info.retry.attempt} retry={info.retry} skew={chat.skew} onNow={chat.retryNow} onCancel={chat.retryCancel} />
                  ) : (
                    <Alert variant="destructive">
                      <TriangleAlertIcon />
                      <AlertTitle>这一轮出错停下了</AlertTitle>
                      {info.detail && <AlertDescription className="break-words">{info.detail}</AlertDescription>}
                    </Alert>
                  ))}
              </div>
            </div>
            {/* 一直挂着，离开底部才显出来：出现、收回去都有个过渡，不是一下子冒出来 */}
            <Button
              size="icon-sm"
              variant="secondary"
              aria-label="回到最下面"
              inert={atBottom}
              className={cn(
                'absolute right-4 bottom-4 rounded-full shadow transition-[color,background-color,opacity,scale,translate] ease-out-expo',
                atBottom && 'translate-y-2 scale-90 opacity-0',
              )}
              onClick={toBottom}
            >
              <ArrowDownIcon />
            </Button>
          </div>

          {conn === 'retrying' && (
            <div className="flex animate-in items-center justify-center gap-2 border-t bg-amber-500/10 px-4 py-2 text-xs text-amber-700 duration-300 fade-in-0 dark:text-amber-300">
              <Loader2Icon className="size-3.5 animate-spin" /> 连接断了，正在重连（{who} 在服务器上照常跑）
            </div>
          )}

          {inTerminal && (
            <div className="flex shrink-0 animate-in flex-wrap items-center justify-center gap-x-3 gap-y-1.5 border-t bg-amber-500/10 px-4 py-3 text-sm text-amber-800 duration-300 fade-in-0 dark:text-amber-200">
              <span className="min-w-0 text-center">
                {who} 在{where}等你处理{info?.detail ? `：${info.detail}` : '（权限确认、提问或者选择列表）'}
              </span>
              {!noTerm && (
                <Button size="sm" variant="outline" className="shrink-0 bg-background" onClick={toTerminal}>
                  <SquareTerminalIcon /> 去终端处理
                </Button>
              )}
            </div>
          )}

          {/* 休眠着（../../../chat_sleep.go）：记录照样能看，发一句话就按原样接上；接的那几秒换成转圈 */}
          {conn === 'open' && (info?.asleep || info?.waking) && (
            <div
              role="status"
              className="flex shrink-0 animate-in items-center justify-center gap-2 border-t bg-(--rc-asleep)/8 px-4 py-2.5 text-sm text-(--rc-asleep) duration-300 fade-in-0"
            >
              {info.waking ? <Loader2Icon className="size-4 shrink-0 animate-spin" /> : <MoonIcon className="size-4 shrink-0" />}
              <span className="min-w-0 text-center">
                {info.waking ? `正在唤醒 ${who}，接回原来的会话，几秒钟就好` : `停了太久没人用，${who} 先休眠了，省下内存。发一句话就自动接上，要几秒钟`}
              </span>
            </div>
          )}

          {/* 下面三块（回退面板、终端里的框、等你批准的卡片）不写 shrink-0：上下分栏里矮的那一栏放不下时自己缩、里面滚，
              不然会把卡片上的按钮和底下的输入框顶到栏外面去 */}
          {picking && !dialog && (
            <div className="max-h-[70dvh] min-h-24 overflow-y-auto border-t bg-muted/30 px-3 py-4 md:px-5">
              <div className="mx-auto max-w-3xl animate-in duration-300 ease-out-expo fade-in-0 slide-in-from-bottom-2">
                <RewindPicker targets={targets} busy={finding} onPick={startRewind} onClose={() => setPicking(false)} />
              </div>
            </div>
          )}

          {dialog && (
            <div className="max-h-[70dvh] min-h-24 overflow-y-auto border-t bg-muted/30 px-3 py-4 md:px-5">
              <div className="mx-auto max-w-3xl animate-in duration-300 ease-out-expo fade-in-0 slide-in-from-bottom-2">
                {dialog.kind === 'rewind' ? (
                  <RewindCard
                    key={dialog.id}
                    dialog={dialog}
                    target={targets.find((t) => t.ei === dialog.index)}
                    onChoose={chat.chooseDialog}
                    onCancel={chat.rewindCancel}
                    onTerminal={toTerminal}
                  />
                ) : dialog.kind === 'rewind-list' ? (
                  <RewindListCard onCancel={chat.rewindCancel} onTerminal={toTerminal} />
                ) : (
                  <TerminalDialogCard key={dialog.id} dialog={dialog} skew={chat.skew} agent={agent} onChoose={chat.chooseDialog} onHold={chat.hold} onTerminal={toTerminal} />
                )}
              </div>
            </div>
          )}

          {pending.length > 0 && (
            <div className="max-h-[60dvh] min-h-24 space-y-2 overflow-y-auto border-t bg-muted/30 px-3 py-4 md:px-5">
              <div className="mx-auto max-w-3xl space-y-2 animate-in duration-300 ease-out-expo fade-in-0 slide-in-from-bottom-2">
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
            // 还没连上不拦着：发的话（快捷命令也是）等连上了再发出去（hooks/use-chat.ts 的 sendText）
            disabled={pending.length > 0 || inTerminal || !!dialog}
            // 运行中不另写提示：输入框照常能发（claude 先排队，codex 当场插进这一轮），占位字留给 Claude 的建议
            placeholder={pending.length > 0 || dialog ? '先处理上面的请求' : inTerminal ? (orcaChat ? '先到 Orca 里回答它' : '先到终端里处理掉那个对话框') : undefined}
            running={running}
            onSend={chat.sendText}
            onInterrupt={chat.interrupt}
            onSendNow={agent === 'claude' && !noTerm ? chat.sendNow : undefined}
            queued={queued}
            suggestion={chat.suggestion}
            history={history}
            draftKey={`chat:${id}`}
            fill={fill}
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
function Activity({ activity, since, skew = 0, color, agent = 'claude' }: { activity: string; since?: number; skew?: number; color: string; agent?: Agent }) {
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
    const tick = () => document.visibilityState === 'visible' && setNow(Date.now())
    const t = setInterval(tick, 1000)
    document.addEventListener('visibilitychange', tick)
    return () => {
      clearInterval(t)
      document.removeEventListener('visibilitychange', tick)
    }
  }, [])
  const secs = since ? Math.max(0, Math.floor((now + skew - since) / 1000)) : undefined
  const beat = useBeat()
  const Mark = agent === 'claude' ? Spark : DrawnSpark
  return (
    <div className="flex animate-in items-center gap-2 py-1 text-sm duration-300 fade-in">
      <Mark state={activity.startsWith('tool:') ? 'tool' : activity === 'text' ? 'write' : 'think'} className="text-base" style={{ color }} />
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

// 这一轮从哪条用户消息开始：往回找最近一条真正说的话（过滤掉 <system-reminder>、<local-command-stdout>、<task-notification>）
function turnStart(entries: Entry[]) {
  for (let i = entries.length - 1; i >= 0; i--) {
    const e = entries[i]
    if (e.role === 'user' && !e.mid && e.ts && saysSomething(e)) return Date.parse(e.ts) || undefined
  }
}

// 一个条件连着成立了 ms 毫秒才算数，不成立了马上不算：只成立一下子的不值得摆出来（摆了就是一闪）
function useSteady(on: boolean, ms: number) {
  const [steady, setSteady] = useState(false)
  useEffect(() => {
    if (!on) return setSteady(false)
    const t = setTimeout(() => setSteady(true), ms)
    return () => clearTimeout(t)
  }, [on, ms])
  return on && steady
}
