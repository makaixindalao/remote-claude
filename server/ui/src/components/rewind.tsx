import { createContext, useContext, useEffect, useLayoutEffect, useRef, useState, type CSSProperties, type KeyboardEvent } from 'react'
import { ChevronRightIcon, Loader2Icon, PaperclipIcon, SquareTerminalIcon, TriangleAlertIcon, Undo2Icon, XIcon } from 'lucide-react'
import { DiffStat } from '@/components/diff-view'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardFooter, CardHeader, CardTitle } from '@/components/ui/card'
import type { TuiDialog } from '@/lib/api'
import { isTouch, timeAgo } from '@/lib/format'
import { agoText, parseChanges, rewindOption, type RewindTarget } from '@/lib/rewind'
import { cn } from '@/lib/utils'
import { usePane } from '@/lib/panes'

// 回退（../../../rewind.go）。三处入口，走的是同一条路：
//   消息下面的「回退」（RewindButton）、页头的「回退」或者连按两下 Esc 打开的面板（RewindPicker）里选一条
//   → 服务器在终端里打开回退列表、挪到那条、回车 → 终端里的确认框推过来，显示成 RewindCard，在这里选和到终端里选一样。
// 颜色是 --rc-rewind：Claude Code 终端里回退界面用的那个淡蓝紫

// ---- 消息下面的按钮 ----

export type RewindActions = {
  targets: Set<number> // 能回退到的消息（会话里的下标）
  busy?: number // 点了哪条、正在终端里找
  disabled: boolean // 这会儿不能回退（在跑、在等你处理别的）
  start: (ei: number) => void
}

export const RewindContext = createContext<RewindActions | undefined>(undefined)

// 用户消息下面的「回退」：桌面上指到那条消息才显出来，手机上一直在
export function RewindButton({ ei }: { ei: number }) {
  const ctx = useContext(RewindContext)
  if (!ctx?.targets.has(ei)) return null
  const busy = ctx.busy === ei
  // 在跑、在等你处理别的、正在找另一条：别的按钮都先收起来
  if ((ctx.disabled || ctx.busy !== undefined) && !busy) return null
  return (
    <button
      type="button"
      onClick={() => ctx.start(ei)}
      disabled={busy}
      title="回退到这条消息之前：恢复对话、恢复代码，或者压缩"
      className={cn(
        'flex h-7 items-center gap-1.5 rounded-md px-2 text-xs text-muted-foreground transition-[opacity,color,background-color] duration-150 outline-none',
        'hover:bg-muted hover:text-(--rc-rewind) focus-visible:text-(--rc-rewind) focus-visible:ring-2 focus-visible:ring-ring/50',
        busy
          ? 'cursor-default text-(--rc-rewind) hover:bg-transparent'
          : 'opacity-0 group-hover/msg:opacity-100 focus-visible:opacity-100 pointer-coarse:h-9 pointer-coarse:px-2.5 pointer-coarse:opacity-100',
      )}
    >
      {busy ? <Loader2Icon className="size-3.5 animate-spin" /> : <Undo2Icon className="size-3.5" />}
      {busy ? '正在终端里找这条…' : '回退'}
    </button>
  )
}

// ---- 面板：选回退到哪条（终端里的 Esc Esc） ----

type PickerProps = {
  targets: RewindTarget[]
  busy?: number
  onPick: (ei: number) => void
  onClose: () => void
}

// 一条一行，最新的在最下面、光标也从最下面开始（和终端里一样）。↑ ↓ 挪，回车选，Esc 关
export function RewindPicker({ targets, busy, onPick, onClose }: PickerProps) {
  const [sel, setSel] = useState(targets.length - 1)
  const list = useRef<HTMLDivElement>(null)
  const touch = isTouch()
  useLayoutEffect(() => {
    const el = list.current
    if (!el) return
    el.scrollTop = el.scrollHeight
    if (!touch) el.focus({ preventScroll: true })
  }, [touch])
  useEffect(() => {
    list.current?.querySelector(`[data-i="${sel}"]`)?.scrollIntoView({ block: 'nearest' })
  }, [sel])

  function onKeyDown(e: KeyboardEvent<HTMLDivElement>) {
    if (e.nativeEvent.isComposing) return
    const last = targets.length - 1
    const move = { ArrowUp: -1, ArrowDown: 1, PageUp: -5, PageDown: 5 }[e.key]
    if (move !== undefined) setSel((i) => Math.min(last, Math.max(0, i + move)))
    else if (e.key === 'Home') setSel(0)
    else if (e.key === 'End') setSel(last)
    else if (e.key === 'Enter' && targets[sel] && busy === undefined) onPick(targets[sel].ei)
    else if (e.key === 'Escape') onClose()
    else return
    e.preventDefault()
    e.stopPropagation()
  }

  return (
    <Card size="sm" className="gap-2 ring-(--rc-rewind)/25">
      <CardHeader className="grid-cols-[1fr_auto] items-center">
        <CardTitle className="flex items-center gap-2 text-sm">
          <Undo2Icon className="size-4 shrink-0 text-(--rc-rewind)" />
          回退到哪条消息之前
        </CardTitle>
        <Button variant="ghost" size="icon-sm" className="-my-1 -mr-1 text-muted-foreground" onClick={onClose} aria-label="关掉回退面板">
          <XIcon />
        </Button>
        <CardDescription className="col-span-2 text-xs">选一条，下一步再决定恢复对话、恢复代码，还是压缩成摘要</CardDescription>
      </CardHeader>
      <CardContent className="px-2">
        {targets.length === 0 ? (
          <p className="px-2 py-6 text-center text-sm text-muted-foreground">还没有能回退的消息（上次压缩之前的不算）</p>
        ) : (
          <div
            ref={list}
            role="listbox"
            aria-label="你发过的消息"
            aria-activedescendant={`rewind-opt-${sel}`}
            tabIndex={0}
            onKeyDown={onKeyDown}
            className="max-h-[min(40dvh,22rem)] overflow-y-auto overscroll-contain rounded-lg outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
          >
            {targets.map((t, i) => (
              <div
                key={t.ei}
                id={`rewind-opt-${i}`}
                data-i={i}
                role="option"
                aria-selected={i === sel}
                aria-busy={busy === t.ei}
                onMouseMove={() => i !== sel && setSel(i)}
                onClick={() => busy === undefined && onPick(t.ei)}
                className={cn(
                  'flex cursor-pointer items-start gap-2 rounded-lg py-2.5 pr-3 pl-1.5 transition-colors duration-100',
                  i === sel ? 'bg-muted' : 'hover:bg-muted/60',
                  busy !== undefined && busy !== t.ei && 'cursor-default opacity-50',
                )}
              >
                {busy === t.ei ? (
                  <Loader2Icon className="mt-0.5 size-4 shrink-0 animate-spin text-(--rc-rewind)" />
                ) : (
                  <ChevronRightIcon className={cn('mt-0.5 size-4 shrink-0 text-(--rc-rewind) transition-opacity', i === sel ? 'opacity-100' : 'opacity-0')} />
                )}
                <div className="min-w-0 flex-1">
                  <p className="line-clamp-2 text-sm break-words whitespace-pre-wrap">{t.text || (t.files ? '（只有附件）' : '')}</p>
                  <TargetMeta target={t} busy={busy === t.ei} />
                </div>
              </div>
            ))}
          </div>
        )}
      </CardContent>
      {!touch && targets.length > 0 && (
        <p className="flex items-center gap-1.5 px-4 text-2xs text-muted-foreground">
          <Kbd>↑</Kbd>
          <Kbd>↓</Kbd> 选择 · <Kbd>Enter</Kbd> 继续 · <Kbd>Esc</Kbd> 关掉
        </p>
      )}
    </Card>
  )
}

function TargetMeta({ target: t, busy }: { target: RewindTarget; busy?: boolean }) {
  if (busy) return <p className="mt-0.5 text-xs text-(--rc-rewind)">正在终端里找这条…</p>
  return (
    <p className="mt-0.5 flex flex-wrap items-center gap-x-1.5 text-xs text-muted-foreground">
      {t.ts && <span>{timeAgo(Date.parse(t.ts))}</span>}
      {t.files > 0 && (
        <span className="flex items-center gap-0.5">
          · <PaperclipIcon className="size-3" />
          {t.files}
        </span>
      )}
      <span>·</span>
      {t.changed.files > 0 ? (
        <span className="flex items-center gap-1">
          这一轮改了 {t.changed.files} 个文件 <DiffStat add={t.changed.add} del={t.changed.del} />
        </span>
      ) : (
        <span>这一轮没改代码</span>
      )}
    </p>
  )
}

function Kbd({ children }: { children: string }) {
  return <kbd className="rounded border bg-muted px-1 font-mono text-3xs leading-4">{children}</kbd>
}

// ---- 确认框：终端里的那个，显示成卡片 ----

type CardProps = {
  dialog: TuiDialog
  target?: RewindTarget // 页面上认得出是哪条：用全文、时间
  onChoose: (id: string, n: number) => boolean
  onCancel: () => void
  onTerminal: () => void
}

const knownHint = 'Rewinding does not affect files edited manually or via bash.'

export function RewindCard({ dialog: d, target, onChoose, onCancel, onTerminal }: CardProps) {
  const [busy, setBusy] = useState(0) // 点了第几项，正等终端那边收下
  useEffect(() => {
    if (!busy) return
    const t = setTimeout(() => setBusy(0), 6000)
    return () => clearTimeout(t)
  }, [busy])
  const choose = (n: number) => {
    if (!busy && onChoose(d.id, n)) setBusy(n)
  }
  const options = d.options.filter((o) => o.kind !== 'cancel')
  const hasCode = options.some((o) => o.kind === 'both' || o.kind === 'code')
  const restores = options.some((o) => o.kind === 'both' || o.kind === 'conversation' || o.kind === 'summarize-from')
  const changes = parseChanges(d.changes)
  const when = target?.ts ? timeAgo(Date.parse(target.ts)) : agoText(d.ago)

  const root = useRef<HTMLDivElement>(null)
  // 出现时没在打字就把焦点拿过来：直接按数字选，Esc 取消
  // 分着栏（lib/panes.ts）时只有当前栏里的卡片拿焦点，不是当前栏的等换过来再拿：不然旁边那一栏冒出一张卡片，这边正要打的字就按到它上面去了
  const { focused } = usePane()
  useEffect(() => {
    if (!focused) return
    const a = document.activeElement
    if (!a || a === document.body || (a instanceof HTMLTextAreaElement && !a.value)) root.current?.focus({ preventScroll: true })
  }, [d.id, focused])
  function onKeyDown(e: KeyboardEvent<HTMLDivElement>) {
    if (busy || e.metaKey || e.ctrlKey || e.altKey || d.busy) return
    if (e.key === 'Escape') {
      e.preventDefault()
      onCancel()
      return
    }
    const o = options.find((o) => String(o.n) === e.key)
    if (o) {
      e.preventDefault()
      choose(o.n)
    }
  }

  return (
    <Card ref={root} tabIndex={-1} onKeyDown={onKeyDown} size="sm" className="ring-(--rc-rewind)/30 outline-none focus-visible:ring-2">
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-sm">
          <Undo2Icon className="size-4 shrink-0 text-(--rc-rewind)" />
          回退到这条消息之前
        </CardTitle>
        <CardDescription className="text-xs">终端里的回退确认，在这里选和到终端里选是一回事</CardDescription>
      </CardHeader>
      <CardContent className="space-y-3">
        <figure className="rounded-lg bg-muted/60 px-3.5 py-2.5">
          <blockquote className="line-clamp-4 text-sm break-words whitespace-pre-wrap">{target?.text || d.quote}</blockquote>
          {(when || (target?.files ?? 0) > 0) && (
            <figcaption className="mt-1 flex items-center gap-1.5 text-xs text-muted-foreground">
              {when && <span>{when}发的</span>}
              {(target?.files ?? 0) > 0 && (
                <span className="flex items-center gap-0.5">
                  <PaperclipIcon className="size-3" />
                  {target!.files} 个附件
                </span>
              )}
            </figcaption>
          )}
        </figure>
        <p className="flex flex-wrap items-center gap-x-1.5 text-xs text-muted-foreground">
          {!hasCode ? (
            // 终端列表里写的「⚠ No code restore」：插在一轮中间的那种，代码恢复不了
            d.changes?.startsWith('⚠') ? '这条只能恢复对话，代码恢复不了' : '这条之后没改过代码'
          ) : changes ? (
            <>
              恢复代码会撤掉 <span className="font-mono text-foreground">{changes.where}</span> 的改动 <DiffStat add={changes.add} del={changes.del} />
            </>
          ) : d.changes && d.changes !== 'No code changes' ? (
            <>
              这条之后改过代码：<span className="font-mono">{d.changes}</span>
            </>
          ) : (
            '这条之后改过代码'
          )}
        </p>

        {d.busy ? (
          <div className="space-y-2 py-1" role="status">
            <p className="flex items-center gap-2 text-sm">
              <Loader2Icon className="size-4 animate-spin text-(--rc-rewind)" /> 正在压缩成摘要，压完这里会自己关掉…
            </p>
            <span className="progress-indeterminate w-full" style={{ '--primary': 'var(--rc-rewind)' } as CSSProperties} />
          </div>
        ) : (
          <div className="flex flex-col gap-2">
            {options.map((o, i) => {
              const text = o.kind ? rewindOption[o.kind] : { label: o.label, desc: '' }
              return (
                // 第一项是终端里光标停着的默认项：淡淡标出来，不做成实心的主按钮（恢复代码会改文件，不该像在推荐）
                <Button
                  key={o.n}
                  variant="outline"
                  size="sm"
                  disabled={!!busy}
                  onClick={() => choose(o.n)}
                  title={o.label}
                  className={cn(
                    'h-auto min-h-9 justify-start gap-2.5 py-2 text-left whitespace-normal pointer-coarse:h-auto pointer-coarse:min-h-11',
                    i === 0 && 'border-(--rc-rewind)/45 bg-(--rc-rewind)/6 hover:bg-(--rc-rewind)/12 dark:border-(--rc-rewind)/45 dark:bg-(--rc-rewind)/10',
                  )}
                >
                  {busy === o.n ? (
                    <Loader2Icon className="size-3.5 shrink-0 animate-spin" />
                  ) : (
                    <kbd className="shrink-0 rounded border border-current/25 px-1 font-mono text-3xs leading-4 opacity-70">{o.n}</kbd>
                  )}
                  <span className="min-w-0">
                    <span className="break-words">{text.label}</span>
                    {text.desc && <span className="block text-xs font-normal break-words opacity-75">{text.desc}</span>}
                  </span>
                </Button>
              )
            })}
          </div>
        )}

        {(restores || d.hint) && !d.busy && (
          <div className="space-y-1 text-xs text-muted-foreground">
            {restores && <p>恢复对话以后，这条消息会放回输入框，改一改可以再发</p>}
            {d.hint && (
              <p className="flex items-start gap-1.5">
                <TriangleAlertIcon className="mt-px size-3.5 shrink-0 text-(--rc-waiting)" />
                {d.hint === knownHint ? '手动改的、用 Bash 命令改的文件不会恢复' : d.hint}
              </p>
            )}
          </div>
        )}
      </CardContent>
      <CardFooter className="flex-wrap items-center gap-x-3 gap-y-1.5">
        {!d.busy && (
          <Button variant="ghost" size="sm" className="-ml-1 text-muted-foreground" onClick={onCancel} disabled={!!busy}>
            取消
            <kbd className="rounded border border-current/25 px-1 font-mono text-3xs leading-4 opacity-70 pointer-coarse:hidden">Esc</kbd>
          </Button>
        )}
        <Button variant="link" size="sm" className="ml-auto h-auto px-1 py-0 text-xs text-muted-foreground pointer-coarse:h-auto pointer-coarse:py-1.5" onClick={onTerminal}>
          <SquareTerminalIcon className="size-3.5" /> 去终端处理
        </Button>
      </CardFooter>
    </Card>
  )
}

// 终端里自己打开了回退列表（Esc Esc）：网页上不在列表里挪，告诉怎么办
export function RewindListCard({ onCancel, onTerminal }: { onCancel: () => void; onTerminal: () => void }) {
  return (
    <Card size="sm" className="ring-(--rc-rewind)/30">
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-sm">
          <Undo2Icon className="size-4 shrink-0 text-(--rc-rewind)" />
          终端里开着回退列表
        </CardTitle>
        <CardDescription className="text-xs">在对话里那条消息下面点「回退」，或者到终端里选</CardDescription>
      </CardHeader>
      <CardFooter className="flex-wrap items-center gap-x-3 gap-y-1.5">
        <Button variant="outline" size="sm" onClick={onCancel}>
          关掉列表
        </Button>
        <Button variant="link" size="sm" className="ml-auto h-auto px-1 py-0 text-xs text-muted-foreground pointer-coarse:h-auto pointer-coarse:py-1.5" onClick={onTerminal}>
          <SquareTerminalIcon className="size-3.5" /> 去终端处理
        </Button>
      </CardFooter>
    </Card>
  )
}
