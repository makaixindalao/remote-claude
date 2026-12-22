import { useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent, type ReactNode } from 'react'
import {
  ArrowUpIcon,
  ChevronDownIcon,
  CpuIcon,
  GaugeIcon,
  Loader2Icon,
  LockIcon,
  PaperclipIcon,
  ShieldIcon,
  SlidersHorizontalIcon,
  SquareIcon,
  TriangleAlertIcon,
  WorkflowIcon,
} from 'lucide-react'
import { AgentMark } from '@/components/agent-mark'
import { AttachmentTray, DropOverlay, useAttachments, useFileDrop } from '@/components/attachments'
import { MoreModelsItem, useModelSelect } from '@/components/model-options'
import { QuickBar } from '@/components/quick-commands'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Select, SelectContent, SelectItem, SelectSeparator, SelectTrigger } from '@/components/ui/select'
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle, SheetTrigger } from '@/components/ui/sheet'
import { Switch } from '@/components/ui/switch'
import { Textarea } from '@/components/ui/textarea'
import { VoiceButton } from '@/components/voice-button'
import { agentLabel, agentModes, dangerMode, modeHint, type Agent } from '@/lib/agents'
import type { Catalog, CommandInfo, ModelInfo } from '@/lib/api'
import { caretEdges } from '@/lib/caret'
import { loadDraft, saveDraft } from '@/lib/drafts'
import { isMac, isTouch } from '@/lib/format'
import { modelName, optionName, sameModel } from '@/lib/models'
import type { Settings } from '@/lib/prefs'
import { modeColor } from '@/lib/palette'
import { usePane } from '@/lib/panes'
import { cn } from '@/lib/utils'
import { useVoiceConfig, useVoiceInput } from '@/lib/voice'

// 输入框：打 / 弹出斜杠命令菜单（CLI 报的全部命令 + 网页自己的几个），
// 下面一排是模型 / effort / 权限模式（项目页上开新对话时，最前面还有选哪个 CLI）。新对话、续会话、聊天中共用这一个。
// 文件和图片可以粘贴、拖进窗口、点回形针选，选中就开始传，发的时候等它们传完（见 attachments.tsx）。
// 点麦克风可以用说的：认出来的字放到光标那里，不自动发（见 lib/voice.ts）。
// 三样都显示具体的值：模型是 Opus 5.5 (1M) 而不是「Default」，effort 没选也写出实际用的那一档；
// 对话里实际回复的模型和选的不一样（被降级）时，模型那一格标黄。

// 网页自己处理的命令（结束对话、切到终端这类不是发给 claude 的）
export type WebCommand = { name: string; description: string; argumentHint?: string; run: (args: string) => void }

type Item = CommandInfo & { web?: WebCommand }

const DEFAULT_EFFORT = '__default__' // Radix Select 不收空字符串
const ALL_EFFORTS = ['low', 'medium', 'high', 'xhigh', 'max']

// 对话里 CLI 报上来的模型：resolved 是请求发给谁，actual 是最近一条回复实际是谁
export type LiveModel = { resolved?: string; actual?: string }

// 权限模式的名字不翻译，但 claude / grok 的 default 读着像「默认」，后面补一句它具体是什么
export const modeText = (agent: Agent, mode: string) => (mode === 'default' && modeHint[agent].default ? `default · ${modeHint[agent].default}` : mode)

export type LiveModePolicy = {
  /** 当前活对话的权限模式是否已锁定（无法切换到任何其它档位） */
  locked: boolean
  /** 为什么锁定或受限（在触发器提示和下拉/底部面板说明中展示） */
  lockReason?: string
  /** 当前活对话中禁选的档位 */
  disabledModes: Set<string>
}

// 活对话中不可在线切换的权限档位约束（新对话 StartComposer 不受此限）：
// - agy：bypassPermissions（--dangerously-skip-permissions）仅启动时生效，活对话不能切入也不能切出
// - opencode：auto（--auto）仅启动时生效，活对话在 auto 下不能切回 build / plan，在 build / plan 下不能切入 auto
// - omp：审批模式在开对话时确定，活对话不能中途切换
export function liveModePolicy(agent: Agent, currentMode: string, isLive: boolean): LiveModePolicy {
  if (!isLive) return { locked: false, disabledModes: new Set() }
  if (agent === 'omp') {
    return {
      locked: true,
      lockReason: 'OMP 的审批模式仅在开对话时生效，当前对话无法中途切换；如需更改请新开对话',
      disabledModes: new Set(agentModes.omp.filter((m) => m !== currentMode)),
    }
  }
  if (agent === 'opencode') {
    if (currentMode === 'auto') {
      return {
        locked: true,
        lockReason: 'OpenCode 的 auto（--auto）仅在开对话时生效，无法切回 build / plan；如需更改请新开对话',
        disabledModes: new Set(agentModes.opencode.filter((m) => m !== 'auto')),
      }
    }
    return {
      locked: false,
      disabledModes: new Set(['auto']),
    }
  }
  if (agent === 'agy') {
    if (currentMode === 'bypassPermissions') {
      return {
        locked: true,
        lockReason: 'Antigravity 的 bypassPermissions 仅在开对话时生效，无法切出；如需更改请新开对话',
        disabledModes: new Set(agentModes.agy.filter((m) => m !== 'bypassPermissions')),
      }
    }
    return {
      locked: false,
      disabledModes: new Set(['bypassPermissions']),
    }
  }
  return { locked: false, disabledModes: new Set() }
}

// 下拉项的第二行：claude 的 default 是「Claude Code 推荐的那个」，名字已经写成具体的模型，这里交代一句
export const optionHint = (agent: Agent, m: ModelInfo) =>
  m.value === 'default' && agent === 'claude' ? ['Claude Code 推荐', m.description].filter(Boolean).join(' · ') : m.description

type Props = {
  agent?: Agent
  // 给了 onAgent 就在最前面放一个选 CLI 的下拉框（只有新对话能换）
  agents?: Agent[]
  onAgent?: (a: Agent) => void
  catalog?: Catalog
  settings: Settings
  onSettings: (s: Settings) => void
  live?: LiveModel // 对话里才有
  // attachments：传好的附件 id；now = 立即发送（在跑的时候按 Ctrl+Enter）
  onSend: (text: string, attachments: string[], opts?: { now?: boolean }) => boolean | Promise<boolean>
  webCommands?: WebCommand[]
  running?: boolean
  onInterrupt?: () => void
  // 在跑的时候支持「立即发送」（TUI 的 Ctrl+Enter，只有 Claude 有）：输入框空着按就是把排着的现在送过去，
  // 有字就连这句一起。不传就是不支持，Ctrl+Enter 和回车一样
  onSendNow?: () => void
  queued?: boolean // 有排着的消息：中断以后它们会马上发出去（和 TUI 一样），按钮的提示里说一声
  disabled?: boolean
  // 聊天进行中不能把 effort 改回「默认」（没有对应的命令），新对话才给这个选项
  allowDefaultEffort?: boolean
  placeholder?: string
  autoFocus?: boolean
  suggestion?: string // CLI 预测的下一句：输入框空着时淡色显示，Tab 采纳
  history?: string[] // 以前发过的消息，最新的在前：↑ / ↓ 翻
  draftKey?: string // 没发出去的字按它存（lib/drafts.ts）：切走再回来、刷新页面都还在
  // 从外面放进输入框的字（回退以后退回来的那条消息）：seq 变了就放一次，原来打着的字接在后面
  fill?: { text: string; seq: number }
}

// 刚聚焦上的这个元素是「用键盘走到」的（浏览器给了可见的焦点环）—— 鼠标点出来的焦点不算。
// 只在 focusin 的那一刻问得准：按下键以后浏览器就把它当成键盘焦点了。
// 不认 :focus-visible 的浏览器当成是，让着它
function keyFocused(el: Element) {
  try {
    return el.matches(':focus-visible')
  } catch {
    return true
  }
}

export function Composer({
  agent = 'claude',
  agents = [],
  onAgent,
  catalog,
  settings,
  onSettings,
  live,
  onSend,
  webCommands = [],
  running,
  onInterrupt,
  onSendNow,
  queued,
  disabled,
  allowDefaultEffort,
  placeholder,
  autoFocus,
  suggestion,
  history = [],
  draftKey,
  fill,
}: Props) {
  const [text, setText] = useState(() => (draftKey ? loadDraft(draftKey) : ''))
  const [busy, setBusy] = useState(false)
  const [sel, setSel] = useState(0)
  const [dismissed, setDismissed] = useState(false)
  const ref = useRef<HTMLTextAreaElement>(null)
  const listRef = useRef<HTMLDivElement>(null)
  const touch = isTouch()
  // 分着栏（lib/panes.ts）时一个页面里有好几个输入框：挂在整个页面上的 Esc、粘贴，还有自动聚焦，只有当前栏的那个管
  const pane = usePane()
  // ↑ / ↓ 翻历史：-1 表示在编辑自己的草稿，翻走前先存下来
  const [sent, setSent] = useState<string[]>([])
  const [hIdx, setHIdx] = useState(-1)
  const draft = useRef('')
  const hist = useMemo(() => [...sent, ...history].filter((h, i, a) => h !== a[i - 1]), [sent, history])
  const att = useAttachments()
  const attRef = useRef(att)
  attRef.current = att
  const fileRef = useRef<HTMLInputElement>(null)
  const showSuggestion = !text && !!suggestion && !att.items.length

  useEffect(() => {
    if (draftKey) saveDraft(draftKey, text)
  }, [draftKey, text])
  // 带着草稿回来：光标放到最后，接着打
  useEffect(() => {
    const el = ref.current
    if (el?.value) el.selectionStart = el.selectionEnd = el.value.length
  }, [])

  // 在跑的时候按 Esc = 点「中断」（和 TUI 一样）。弹窗、菜单、下拉、命令菜单开着时 Esc 先关它们（它们会 preventDefault），
  // 别的输入框、终端里的 Esc 归它们自己。连按只算一下：TUI 里两下 Esc 挨着是清空输入框 / 打开回退列表
  useEffect(() => {
    if (!running || !onInterrupt) return
    let last = 0
    const onKey = (e: globalThis.KeyboardEvent) => {
      if (e.key !== 'Escape' || e.defaultPrevented || e.isComposing || Date.now() - last < 1500 || !pane.active()) return
      const t = e.target as HTMLElement | null
      if (t !== ref.current && t?.closest('input, textarea, select, [contenteditable]')) return
      e.preventDefault()
      last = Date.now()
      onInterrupt()
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [running, onInterrupt])

  // 焦点不在输入框时按空格 = 聚焦输入框（这个空格不打进去，也不翻页）。带修饰键、按住不放的不管。
  // 让着真要用空格的：别的输入框、下拉、终端，弹窗 / 菜单 / 列表开着的时候；
  // 还有用键盘走到的按钮、链接、选项（那时空格 = 按下它）。
  // 鼠标点出来的焦点不算 —— 在页面上点过按钮再按空格，照样聚焦输入框
  const kbdFocus = useRef(false)
  useEffect(() => {
    const onFocus = (e: FocusEvent) => {
      const t = e.target as Element | null
      kbdFocus.current = !t || keyFocused(t)
    }
    const onKey = (e: globalThis.KeyboardEvent) => {
      if (e.key !== ' ' || e.defaultPrevented || e.isComposing || e.repeat || e.shiftKey || e.metaKey || e.ctrlKey || e.altKey || !pane.active()) return
      const t = e.target as HTMLElement | null
      const el = ref.current
      if (!el || t === el) return
      if (
        t?.closest('input, textarea, select, [contenteditable], [role=combobox], [role=listbox], [role=menu], [role=dialog], [role=alertdialog], .xterm') ||
        document.querySelector('[role="dialog"], [role="alertdialog"]') ||
        (kbdFocus.current &&
          t?.closest(
            'button, a[href], summary, [tabindex]:not([tabindex="-1"]), [role=button], [role=link], [role=checkbox], [role=radio], [role=switch], [role=tab], [role=option], [role=menuitem]',
          ))
      )
        return
      e.preventDefault()
      el.focus()
    }
    document.addEventListener('focusin', onFocus, true)
    document.addEventListener('keydown', onKey)
    return () => {
      document.removeEventListener('focusin', onFocus, true)
      document.removeEventListener('keydown', onKey)
    }
  }, [])

  const dragging = useFileDrop((files) => {
    attRef.current.add(files)
    if (!touch) ref.current?.focus()
  })

  // 粘贴文件、截图：输入框里，或者焦点不在任何输入框上的时候（别的输入框里粘贴照常）
  useEffect(() => {
    const onPaste = (e: ClipboardEvent) => {
      const t = e.target as HTMLElement | null
      if (t !== ref.current && (t?.closest('input, textarea, select, [contenteditable]') || !pane.active())) return
      const cd = e.clipboardData
      if (!cd?.files.length) return
      // 从表格、网页、Word 里复制的一段：浏览器顺带给一张渲染出来的图，要的其实是文字
      if (cd.types.includes('text/html') && cd.getData('text/plain').trim()) return
      e.preventDefault()
      attRef.current.add(Array.from(cd.files), true)
      if (!touch) ref.current?.focus()
    }
    document.addEventListener('paste', onPaste)
    return () => document.removeEventListener('paste', onPaste)
  }, [touch])

  useEffect(() => {
    if (!fill) return
    recall(text.trim() ? `${fill.text}\n\n${text}` : fill.text)
    if (!touch) ref.current?.focus()
  }, [fill?.seq])

  function recall(value: string) {
    settleVoice()
    setText(value)
    setDismissed(true) // 翻出来的 /命令 不要弹菜单
    requestAnimationFrame(() => {
      const el = ref.current
      if (el) el.selectionStart = el.selectionEnd = el.value.length
    })
  }

  // 语音输入（lib/voice.ts）：认出来的字放到光标那里（选中了一段就换掉那一段），不自动发。
  // 浏览器自带的识别边说边出字：开口那一刻记下光标前后各是什么（voiceAt），之后每次拿新的全文重拼中间那一段
  const voiceCfg = useVoiceConfig()
  const voiceAt = useRef<{ before: string; after: string } | null>(null)
  // 字换好以后光标放哪：识别结果多半是在 React 的事件外面到的（录音、请求回来），等新的字真画上去了再放，
  // 不然浏览器把字换掉的时候又把光标挪到最后
  const caretTo = useRef<{ pos: number; focus: boolean } | null>(null)
  useLayoutEffect(() => {
    const el = ref.current
    const want = caretTo.current
    if (!el || !want) return
    caretTo.current = null
    el.selectionStart = el.selectionEnd = want.pos
    if (want.focus) el.focus()
  }, [text])
  function setTextAt(value: string, pos: number, focus = false) {
    caretTo.current = { pos, focus }
    setText(value)
  }
  function caretSplit() {
    const el = ref.current
    const v = el?.value ?? text
    return { before: v.slice(0, el?.selectionStart ?? v.length), after: v.slice(el?.selectionEnd ?? v.length) }
  }
  function putSaid(at: { before: string; after: string }, said: string, done: boolean) {
    // 英文单词挨着英文单词才补空格，中文不用
    const gap = (a: string, b: string) => (/[A-Za-z0-9.,;:!?]$/.test(a) && /^[A-Za-z0-9]/.test(b) ? ' ' : '')
    const head = at.before + gap(at.before, said) + said
    setTextAt(head + gap(said, at.after) + at.after, head.length, done && !touch)
    setDismissed(true) // 说出来的话以 / 开头也不弹命令菜单
    setHIdx(-1)
  }
  const voice = useVoiceInput({
    onLive: (said) => putSaid((voiceAt.current ??= caretSplit()), said, false),
    onDone: (said) => {
      putSaid(voiceAt.current ?? caretSplit(), said, true)
      voiceAt.current = null
    },
    onAbort: (why) => {
      const at = voiceAt.current
      voiceAt.current = null
      if (!at || why !== 'cancel') return
      // Esc：边说边出的那些字也不要了，光标回到开口时的位置
      setTextAt(at.before + at.after, at.before.length)
    },
  })
  // 边说边出字的时候输入框被别的改了（自己动手打字、发出去了、翻历史）：到此为止，已经出来的字就算打进去的
  function settleVoice() {
    if (!voiceAt.current) return
    voiceAt.current = null
    voice.cancel()
  }

  // 只在敲命令名的时候弹菜单：以 / 开头、还没打空格
  const query = /^\/(\S*)$/.exec(text)?.[1]
  const items = useMemo<Item[]>(() => {
    if (query === undefined) return []
    const q = query.toLowerCase()
    const all: Item[] = [
      ...webCommands.map((w) => ({ name: w.name, description: w.description, argumentHint: w.argumentHint, web: w })),
      ...(catalog?.commands ?? []).filter((c) => !webCommands.some((w) => w.name === c.name)),
    ]
    // 一字不差的在前，再是开头对上的（短的在前：/cl 先是 /clear，再是 /claude-api），最后是中间带着的；只打了 / 时照原来的顺序
    const rank = (n: string) => (n === q ? 0 : n.startsWith(q) ? 1 : 2)
    return all
      .map((c) => ({ c, n: c.name.toLowerCase() }))
      .filter(({ n }) => n.includes(q))
      .sort((a, b) => rank(a.n) - rank(b.n) || (q && rank(a.n) === 1 ? a.n.length - b.n.length : 0))
      .map(({ c }) => c)
  }, [query, catalog, webCommands])
  // 命令列表（CLI 报的）还没到：打 / 也弹出来说一声，不然看着像不会补全
  const noCatalog = query !== undefined && !catalog
  const menuOpen = (items.length > 0 || noCatalog) && !dismissed

  useEffect(() => {
    setSel(0)
  }, [query])
  useEffect(() => {
    listRef.current?.querySelector(`[data-index="${sel}"]`)?.scrollIntoView({ block: 'nearest' })
  }, [sel])

  // 发出去了就清空。草稿当场删掉，不等下一次渲染：新对话发完马上跳到对话页，这个输入框等不到那一次
  function clearText() {
    settleVoice()
    setText('')
    if (draftKey) saveDraft(draftKey, '')
  }

  // 网页自己处理的命令（/exit 这类）：是的话当场执行，不发给 CLI
  function runWeb(t: string) {
    const m = /^\/(\S+)\s*([\s\S]*)$/.exec(t)
    const web = m && webCommands.find((w) => w.name === m[1])
    web?.run(m![2].trim())
    return !!web
  }

  // 快捷命令（输入框上面那一排，components/quick-commands.tsx）：点一下就发。输入框里打了一半的字、加好的附件都不动
  async function runQuick(command: string) {
    if (disabled || busy) return false
    return runWeb(command) || onSend(command, [])
  }

  async function submit(value = text, now = false) {
    const t = value.trim()
    if ((!t && !att.items.length) || disabled || busy) return
    if (runWeb(t)) {
      clearText()
      return
    }
    setBusy(true)
    try {
      const files = await att.settle() // 还在传的等它传完；有传失败的这条先不发
      if (!files) return
      if (await onSend(value, files.map((f) => f.id), now ? { now } : undefined)) {
        clearText()
        att.clear()
        if (t) setSent((s) => [value, ...s])
        setHIdx(-1)
      }
    } finally {
      setBusy(false)
    }
  }

  // Tab 补全；回车补全后，不带参数的命令直接执行（和 TUI 一样）
  function pick(item: Item, execute: boolean) {
    const value = `/${item.name}`
    if (execute && !item.argumentHint) {
      submit(value)
      return
    }
    setText(value + ' ')
    ref.current?.focus()
  }

  function onKeyDown(e: KeyboardEvent<HTMLTextAreaElement>) {
    if (e.nativeEvent.isComposing || e.keyCode === 229) return // 输入法选词
    if (menuOpen && items.length) {
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
        e.preventDefault()
        setSel((i) => (i + (e.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length)
        return
      }
      if (e.key === 'Tab' || (e.key === 'Enter' && !e.shiftKey)) {
        e.preventDefault()
        pick(items[sel], e.key === 'Enter')
        return
      }
    }
    if (menuOpen && e.key === 'Escape') {
      e.preventDefault()
      setDismissed(true)
      return
    }
    // 菜单里只有「还在取」那一行：Tab 没东西可补，也别把焦点挪走
    if (menuOpen && e.key === 'Tab') {
      e.preventDefault()
      return
    }
    if (e.key === 'Tab' && !e.shiftKey && showSuggestion) {
      e.preventDefault()
      recall(suggestion!)
      return
    }
    // 光标在第一行按 ↑ / 最后一行按 ↓ 才翻历史，多行编辑时照常移动光标（和 TUI 一样）。自动换行折出来的行也算一行
    if ((e.key === 'ArrowUp' || e.key === 'ArrowDown') && !e.shiftKey && !e.altKey && !e.metaKey && !e.ctrlKey) {
      const el = e.currentTarget
      if (e.key === 'ArrowUp' && hIdx < hist.length - 1 && caretEdges(el, el.selectionStart).first) {
        e.preventDefault()
        if (hIdx === -1) draft.current = text
        setHIdx(hIdx + 1)
        recall(hist[hIdx + 1])
        return
      }
      if (e.key === 'ArrowDown' && hIdx >= 0 && caretEdges(el, el.selectionEnd).last) {
        e.preventDefault()
        setHIdx(hIdx - 1)
        recall(hIdx - 1 < 0 ? draft.current : hist[hIdx - 1])
        return
      }
    }
    if (e.key !== 'Enter') return
    // 在跑的时候 Ctrl+Enter（Mac 上 ⌘↩ 也算）= TUI 的「立即发送」：不等 Claude 做完手上这一步，排着的连同这句现在就送到。
    // 闲着的时候和回车一样
    if ((e.metaKey || e.ctrlKey) && !e.shiftKey && running && onSendNow) {
      e.preventDefault()
      if (text.trim() || att.items.length) submit(text, true)
      else onSendNow()
      return
    }
    if (e.metaKey || e.ctrlKey || (!e.shiftKey && !touch)) {
      e.preventDefault()
      submit()
    }
  }

  const pickerProps: PickerProps = { agent, agents: onAgent ? agents : [], onAgent, catalog, settings, onSettings, live, allowDefaultEffort }

  return (
    <div className="shrink-0 border-t bg-background px-3 pt-3 pb-[max(0.75rem,env(safe-area-inset-bottom))] md:px-5 md:pt-4 md:pb-[max(1rem,env(safe-area-inset-bottom))]">
      <div className="relative mx-auto max-w-3xl">
        {menuOpen && (
          <div
            ref={listRef}
            className="absolute right-0 bottom-full left-0 z-20 mb-2 max-h-72 animate-in overflow-y-auto rounded-xl border bg-popover p-1.5 text-popover-foreground shadow-lg duration-150 ease-out-expo fade-in-0 slide-in-from-bottom-1"
          >
            {items.map((c, i) => (
              <button
                key={c.name}
                data-index={i}
                onMouseDown={(e) => e.preventDefault()} // 别抢走输入框的焦点
                onMouseEnter={() => setSel(i)}
                onClick={() => pick(c, true)}
                className={cn('flex w-full items-baseline gap-2.5 rounded-md px-3 py-2 text-left text-sm', i === sel && 'bg-muted')}
              >
                <span className="shrink-0 font-mono font-medium">/{c.name}</span>
                {c.argumentHint && <span className="shrink-0 font-mono text-xs text-muted-foreground">{c.argumentHint}</span>}
                <span className="min-w-0 flex-1 truncate text-xs text-muted-foreground">{c.description}</span>
                {c.web && (
                  <Badge variant="secondary" className="shrink-0 text-3xs">
                    网页
                  </Badge>
                )}
              </button>
            ))}
            {noCatalog && (
              <p className="flex items-center gap-2 px-3 py-2 text-xs text-muted-foreground">
                <Loader2Icon className="size-3.5 shrink-0 animate-spin" />
                {agentLabel[agent]} 的命令列表还在取，取到了就列出来；打完整的命令照样能发
              </p>
            )}
          </div>
        )}

        {dragging && <DropOverlay title="松开，加到消息里" hint={`文件传到服务器上，把路径告诉 ${agentLabel[agent]}；图片它会自己打开看`} />}
        <QuickBar disabled={disabled || busy} onRun={runQuick} />
        {/* 输入框一进页面就聚焦，焦点态常驻，所以只换边框色，不加一圈光晕 */}
        <div className="rounded-2xl border bg-card shadow-xs transition-colors focus-within:border-ring/70">
          <AttachmentTray att={att} />
          <Textarea
            ref={ref}
            value={text}
            autoFocus={autoFocus && !touch && pane.focused}
            onChange={(e) => {
              settleVoice()
              setText(e.target.value)
              setDismissed(false)
              setHIdx(-1)
            }}
            onKeyDown={onKeyDown}
            rows={1}
            placeholder={
              showSuggestion
                ? suggestion
                : att.items.length
                  ? '说说要拿它们做什么，也可以直接发'
                  : (placeholder ?? (touch ? `给 ${agentLabel[agent]} 发消息，/ 看命令` : `给 ${agentLabel[agent]} 发消息（Enter 发送，Shift+Enter 换行，/ 看命令）`))
            }
            className="max-h-[40dvh] min-h-12 resize-none border-0 bg-transparent px-4 pt-3.5 pb-2 shadow-none focus-visible:ring-0 dark:bg-transparent"
          />
          <div className="flex items-center gap-1 px-2 pb-2 sm:px-2.5 sm:pb-2.5">
            <Button
              size="icon-sm"
              variant="ghost"
              className="shrink-0 text-muted-foreground"
              onClick={() => fileRef.current?.click()}
              aria-label="添加文件或图片"
              title="添加文件或图片（也可以直接粘贴、拖进来）"
            >
              <PaperclipIcon />
            </Button>
            <input
              ref={fileRef}
              type="file"
              multiple
              hidden
              onChange={(e) => {
                att.add(Array.from(e.target.files ?? []))
                e.target.value = '' // 同一个文件去掉后还能再选
              }}
            />
            {/* 窄屏上一排放不下，收成一个按钮，点开从底下弹出来选 */}
            <div className="hidden min-w-0 sm:block">
              <Pickers {...pickerProps} />
            </div>
            <PickerSheet {...pickerProps} />
            <div className="ml-auto flex shrink-0 items-center gap-2">
              {showSuggestion && (
                <button
                  onMouseDown={(e) => e.preventDefault()}
                  onClick={() => recall(suggestion!)}
                  className="flex items-center gap-1.5 rounded-md px-2 py-1 text-xs text-muted-foreground hover:bg-muted hover:text-foreground"
                >
                  <kbd className="rounded border bg-muted px-1.5 font-mono text-3xs">Tab</kbd> 采纳建议
                </button>
              )}
              {voiceCfg.enabled && <VoiceButton voice={voice} disabled={disabled} />}
              {running && onInterrupt && (
                <Button
                  size="icon-sm"
                  variant="outline"
                  onClick={onInterrupt}
                  aria-label="中断"
                  aria-keyshortcuts="Escape"
                  title={queued ? '中断（Esc）：这一轮停下，排着的消息马上发出去' : '中断（Esc）'}
                >
                  <SquareIcon />
                </Button>
              )}
              <Button
                size="icon-sm"
                onClick={() => submit()}
                disabled={disabled || busy || (!text.trim() && !att.items.length)}
                aria-label={busy && att.uploading ? '等附件传完就发' : '发送'}
                title={running && onSendNow ? `发送（排在 Claude 手上这一步后面；${isMac() ? '⌘↩' : 'Ctrl+Enter'} 立即发送）` : undefined}
              >
                {busy ? <Loader2Icon className="animate-spin" /> : <ArrowUpIcon />}
              </Button>
            </div>
          </div>
        </div>
      </div>
    </div>
  )
}

const triggerCls =
  'h-8 gap-1.5 border-0 bg-transparent px-2.5 text-sm text-muted-foreground shadow-none hover:bg-muted hover:text-foreground dark:bg-transparent dark:hover:bg-muted'

type PickerProps = {
  agent: Agent
  agents: Agent[]
  onAgent?: (a: Agent) => void
  catalog?: Catalog
  settings: Settings
  onSettings: (s: Settings) => void
  live?: LiveModel
  allowDefaultEffort?: boolean
}

function pickerOptions(agent: Agent, catalog: Catalog | undefined, settings: Settings, live?: LiveModel) {
  const models = catalog?.models ?? []
  const current = models.find((m) => m.value === settings.model)
  // 全名（上次实际用的具体模型，比如 claude-opus-5-5[1m]）在目录里没有同名的一项：档位、默认 effort 看同一个模型的那项
  const family = current ?? findModel(models, settings.model)
  // 目录还没到时 claude 先给全部档位（codex / grok 的档位随模型变，等目录）；Haiku 这种不支持 effort 的就不显示
  const base = catalog?.models ? (family?.supportedEffortLevels ?? []) : agent === 'claude' ? ALL_EFFORTS : []
  // 对话里的 effort 是从会话里实时读的（../../chat.go），可能是目录里没列的档（比如 ultracode），照样列出来、显示它
  const efforts = live && settings.effort && !base.includes(settings.effort) ? [...base, settings.effort] : base
  // 模型：对话里是会话里现在用的那个（全名，带 1M），最近一条回复实际换了别的模型就显示实际的；
  // 还没开的新对话看目录里这一项是哪个模型
  const requested = live?.resolved || (isFullId(settings.model) ? settings.model : current?.resolvedModel)
  const shown = live?.actual && requested && sameModel(live.actual, requested) ? requested : live?.actual || requested
  const model = shown
    ? modelName(shown, catalog)
    : current
      ? optionName(current)
      : catalog || settings.model !== 'default'
        ? modelName(settings.model, catalog)
        : '…'
  const degraded = !!(live?.actual && requested && !sameModel(live.actual, requested))
  const degradedText = degraded ? `选的是 ${modelName(requested!, catalog)}，最近一条回复实际来自 ${modelName(live!.actual!, catalog)}` : ''
  // effort：没指定就是模型自己的那一档（对话里 CLI 会报具体值，新对话看目录里问来的）
  const effort = (settings.effort && efforts.includes(settings.effort) ? settings.effort : '') || family?.defaultEffort || ''
  const effortLabel = effort || (catalog ? 'effort' : '…')
  // ultracode：模型支持才给开；已经开着的（换到了不支持的模型）照样显示，好关掉
  const showUltracode = agent === 'claude' && (modelHasUltracode(family) || !!settings.ultracode)
  return { models, current, family, efforts, model, degraded, degradedText, effortLabel, showUltracode }
}

// CLI 里能开 ultracode 的模型就是支持 xhigh 的那些（同一个判断），目录里没有单独的一项
const modelHasUltracode = (m?: ModelInfo) => !!m?.supportedEffortLevels?.includes('xhigh')

// 新对话带不带 ultracode：模型不支持就不带（目录还没到时也不带，免得起不来）
export function effectiveUltracode(catalog: Catalog | undefined, s: Settings) {
  return !!s.ultracode && modelHasUltracode(catalog?.models?.find((x) => x.value === s.model) ?? findModel(catalog?.models ?? [], s.model))
}

const ultracodeHint = '每件事都编排成 workflow：多个子代理分头做、交叉核对，更彻底，token 用得多得多'

// 模型全名：claude-opus-5-5[1m] 或 provider/model 形式（别名是 opus、default）
const isFullId = (id: string) => id.startsWith('claude-') || id.includes('/')

// findModel：全名在目录里对应的模型（支持 claude 全名和 provider/model，用来查档位与显示名）
function findModel(models: ModelInfo[], id: string) {
  if (!id || id === 'default') return undefined
  return (
    models.find((m) => m.resolvedModel === id) ??
    models.find((m) => m.resolvedModel && sameModel(m.resolvedModel, id)) ??
    (id.includes('/') ? models.find((m) => sameModel(m.value, id)) : undefined)
  )
}

// 窄屏：一个按钮上写着现在的选择，点开从底下弹出同一套下拉框
function PickerSheet(props: PickerProps) {
  const { agent, agents, onAgent, catalog, settings, live } = props
  const { efforts, model, degraded, effortLabel, showUltracode } = pickerOptions(agent, catalog, settings, live)
  const summary = [
    onAgent && agents.length > 1 && agentLabel[agent],
    model,
    efforts.length > 0 && effortLabel,
    showUltracode && settings.ultracode && 'ultracode',
    modeText(agent, settings.mode),
  ]
    .filter(Boolean)
    .join(' · ')

  return (
    <Sheet>
      <SheetTrigger asChild>
        <button
          type="button"
          className={cn(
            triggerCls,
            'flex min-w-0 items-center gap-1 rounded-md px-1.5 text-xs pointer-coarse:h-9 sm:hidden',
            settings.mode === dangerMode[agent] ? 'text-destructive' : degraded && 'text-amber-600 dark:text-amber-400',
          )}
        >
          {degraded ? <TriangleAlertIcon className="size-3.5 shrink-0" /> : <SlidersHorizontalIcon className="size-3.5 shrink-0" />}
          <span className="truncate">{summary}</span>
          <ChevronDownIcon className="size-3.5 shrink-0 opacity-50" />
        </button>
      </SheetTrigger>
      <SheetContent side="bottom" className="gap-0 pb-[max(1rem,env(safe-area-inset-bottom))]">
        <SheetHeader>
          <SheetTitle>对话设置</SheetTitle>
          <SheetDescription>当场生效，下次打开还是这套</SheetDescription>
        </SheetHeader>
        <div className="px-5">
          <Pickers {...props} stacked />
        </div>
      </SheetContent>
    </Sheet>
  )
}

function Pickers({
  agent,
  agents,
  onAgent,
  catalog,
  settings,
  onSettings,
  live,
  allowDefaultEffort,
  stacked,
}: PickerProps & { stacked?: boolean }) {
  const { models, current, family, efforts, model, degraded, degradedText, effortLabel, showUltracode } = pickerOptions(
    agent,
    catalog,
    settings,
    live,
  )
  const set = (patch: Partial<Settings>) => onSettings({ ...settings, ...patch })
  const isLive = !!live || !allowDefaultEffort
  const modePolicy = liveModePolicy(agent, settings.mode, isLive)
  const ultracode = !!settings.ultracode
  // 模型下拉：常用的几个直接列，其余收在「更多」里（model-options.tsx）
  const picker = useModelSelect(agent, models, settings.model, (v) => set({ model: v }))
  const option = (m: ModelInfo) => {
    const hint = optionHint(agent, m)
    return (
      <SelectItem key={m.value} value={m.value}>
        <span className="grid">
          <span>{optionName(m)}</span>
          {hint && <span className="text-xs text-muted-foreground">{hint}</span>}
        </span>
      </SelectItem>
    )
  }
  // stacked：弹出面板里一项一行，前面带名字
  const trigger = stacked ? 'w-full data-[size=sm]:h-11 [&>span]:flex-1 [&>span]:text-left' : triggerCls
  const field = (label: string, control: ReactNode) =>
    stacked ? (
      <label className="grid gap-2">
        <span className="text-xs text-muted-foreground">{label}</span>
        {control}
      </label>
    ) : (
      control
    )

  return (
    <div className={stacked ? 'grid gap-4' : 'flex min-w-0 flex-wrap items-center'}>
      {onAgent &&
        agents.length > 1 &&
        field(
          'CLI',
          <Select value={agent} onValueChange={(v) => onAgent(v as Agent)}>
            <SelectTrigger size="sm" className={cn(trigger, 'font-medium text-foreground')} aria-label={`用哪个 CLI：${agentLabel[agent]}`}>
              <AgentMark agent={agent} className="size-4" />
              <span className="truncate">{agentLabel[agent]}</span>
            </SelectTrigger>
            <SelectContent position="popper" side="top" align="start">
              {agents.map((a) => (
                <SelectItem key={a} value={a}>
                  <AgentMark agent={a} className="size-4" />
                  {agentLabel[a]}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>,
        )}

      {field(
        '模型',
        <Select value={settings.model} {...picker.select}>
          <SelectTrigger
            size="sm"
            className={cn(trigger, degraded && 'text-amber-600 hover:text-amber-600 dark:text-amber-400 dark:hover:text-amber-400')}
            aria-label={degraded ? `模型：${degradedText}` : `模型：${model}`}
            title={degradedText || undefined}
          >
            {degraded ? <TriangleAlertIcon className="size-4" /> : <CpuIcon className="size-4" />}
            {/* 下拉项里带了说明文字，触发器上只显示名字 */}
            <span className="truncate">{model}</span>
          </SelectTrigger>
          <SelectContent position="popper" side="top" align="start">
            {/* 手机上没有悬停提示，降级的说明放在下拉的最上面 */}
            {degraded && (
              <div className="flex w-0 min-w-full items-start gap-2 px-2.5 py-2 text-xs text-amber-700 dark:text-amber-300">
                <TriangleAlertIcon className="mt-0.5 size-3 shrink-0" />
                {degradedText}
              </div>
            )}
            {!current && <SelectItem value={settings.model}>{model}</SelectItem>}
            {picker.main.map(option)}
            <MoreModelsItem count={picker.more.length} expanded={picker.expanded} />
            {picker.expanded && picker.more.map(option)}
          </SelectContent>
        </Select>,
      )}
      {stacked && degraded && <p className="-mt-2 text-xs text-amber-700 dark:text-amber-300">{degradedText}</p>}

      {efforts.length > 0 &&
        field(
          'effort',
          <Select
            value={settings.effort && efforts.includes(settings.effort) ? settings.effort : DEFAULT_EFFORT}
            onValueChange={(v) => v !== DEFAULT_EFFORT && set({ effort: v })}
          >
            <SelectTrigger size="sm" className={trigger} aria-label={`effort：${effortLabel}`}>
              {/* 大脑图标留给页头的「思考过程」开关 */}
              <GaugeIcon className="size-4" />
              <span className="truncate">{effortLabel}</span>
            </SelectTrigger>
            <SelectContent position="popper" side="top" align="start">
              {/* 不指定：各模型用自己的那一档（换模型时跟着变）。只有新对话能选回来，聊天中没有对应的命令 */}
              {(allowDefaultEffort || !settings.effort) && (
                <SelectItem value={DEFAULT_EFFORT}>跟着模型{family?.defaultEffort && `（${family.defaultEffort}）`}</SelectItem>
              )}
              {efforts.map((e) => (
                <SelectItem key={e} value={e}>
                  {e}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>,
        )}

      {/* ultracode 不是 effort 的一档，和它各管各的：单独一个开关。开着时用子代理的那个紫色 */}
      {showUltracode &&
        (stacked ? (
          field(
            'ultracode',
            <span
              className={cn(
                'flex min-h-11 items-center gap-3 rounded-md border px-3 py-2 transition-colors',
                ultracode && 'border-(--rc-tool-agent)/45 bg-(--rc-tool-agent)/8',
              )}
            >
              <WorkflowIcon className={cn('size-4 shrink-0', ultracode ? 'text-(--rc-tool-agent)' : 'text-muted-foreground')} />
              <span className="min-w-0 flex-1 text-xs text-muted-foreground">{ultracodeHint}</span>
              <Switch checked={ultracode} onCheckedChange={(v) => set({ ultracode: v })} className="data-checked:bg-(--rc-tool-agent)" />
            </span>,
          )
        ) : (
          <button
            type="button"
            aria-pressed={ultracode}
            onClick={() => set({ ultracode: !ultracode })}
            title={ultracode ? `ultracode 开着：${ultracodeHint}。点一下关掉` : `开 ultracode：${ultracodeHint}`}
            className={cn(
              triggerCls,
              'inline-flex shrink-0 items-center rounded-md transition-colors outline-none focus-visible:ring-3 focus-visible:ring-ring/50',
              ultracode && 'bg-(--rc-tool-agent)/10 text-(--rc-tool-agent) hover:bg-(--rc-tool-agent)/15 hover:text-(--rc-tool-agent) dark:bg-(--rc-tool-agent)/15 dark:hover:bg-(--rc-tool-agent)/20',
            )}
          >
            <WorkflowIcon className="size-4" />
            ultracode
          </button>
        ))}

      {field(
        '权限模式',
        <Select
          value={settings.mode}
          onValueChange={(v) => {
            if (!modePolicy.disabledModes.has(v)) set({ mode: v })
          }}
        >
          <SelectTrigger
            size="sm"
            className={cn(trigger, modePolicy.locked && 'opacity-75')}
            style={{ color: settings.mode === dangerMode[agent] ? 'var(--rc-error)' : modeColor[settings.mode] }}
            aria-label={modePolicy.lockReason ? `权限模式：${modeText(agent, settings.mode)}（${modePolicy.lockReason}）` : `权限模式：${modeText(agent, settings.mode)}`}
            title={modePolicy.lockReason || undefined}
          >
            {settings.mode === dangerMode[agent] ? <TriangleAlertIcon className="size-4" /> : <ShieldIcon className="size-4" />}
            {/* 下拉项里带了说明，触发器上只显示名字（default 除外，见 modeText） */}
            <span className="truncate">{modeText(agent, settings.mode)}</span>
            {modePolicy.locked && <LockIcon className="size-3 shrink-0 opacity-70" />}
          </SelectTrigger>
          <SelectContent position="popper" side="top" align="start">
            {modePolicy.lockReason && (
              <div className="flex w-0 min-w-full items-start gap-2 px-2.5 py-2 text-xs text-muted-foreground">
                <LockIcon className="mt-0.5 size-3 shrink-0" />
                {modePolicy.lockReason}
              </div>
            )}
            {agentModes[agent].map((m) => {
              // 不再逐个确认的那一档和别的隔开、标红（选它不弹确认，这是有意的）；dangerMode 优先于 modeColor（如 opencode 的 auto）
              const danger = m === dangerMode[agent]
              const modeDisabled = modePolicy.disabledModes.has(m)
              return [
                danger && <SelectSeparator key={`${m}-sep`} />,
                <SelectItem key={m} value={m} disabled={modeDisabled} className={cn(danger && 'text-destructive focus:text-destructive')}>
                  <span className="grid">
                    <span className="flex items-center gap-1 font-mono text-xs" style={{ color: danger ? 'var(--rc-error)' : modeColor[m] }}>
                      {danger ? <TriangleAlertIcon className="size-3" /> : <ShieldIcon className="size-3" />}
                      {m}
                    </span>
                    {modeHint[agent][m] && (
                      <span className={cn('text-xs', danger ? 'text-destructive/80' : 'text-muted-foreground')}>{modeHint[agent][m]}</span>
                    )}
                  </span>
                </SelectItem>,
              ]
            })}
          </SelectContent>
        </Select>,
      )}
      {stacked && modePolicy.lockReason && <p className="-mt-2 text-xs text-muted-foreground">{modePolicy.lockReason}</p>}
    </div>
  )
}

// 模型不支持当前 effort 时就不带 effort，免得 CLI 拒绝启动
export function effectiveEffort(catalog: Catalog | undefined, s: Settings) {
  const m = catalog?.models?.find((x) => x.value === s.model) ?? findModel(catalog?.models ?? [], s.model)
  if (catalog?.models && !m?.supportedEffortLevels?.includes(s.effort)) return ''
  return s.effort
}
