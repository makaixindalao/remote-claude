import { useEffect, useRef, useState, type KeyboardEvent } from 'react'
import { ArrowDownIcon, ArrowUpIcon, EllipsisVerticalIcon, PlusIcon, RotateCcwIcon, Trash2Icon } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import { SettingsSection as Section } from '@/components/settings-section'
import { quickLabel, saveQuickCommands, useQuickCommands, type QuickCommand } from '@/lib/quick-commands'

// 设置页的「快捷命令」一页：输入框上方那一排（components/quick-commands.tsx）有哪些、各叫什么缩写、谁在前。
// 直接在格子里改，离开格子（或者回车）就存；加、删、上移下移当场存。存的是整份（见 ../../quick_commands.go）。
// 删除、恢复默认都收得回来，所以不问，提示条上给「撤销」

// 和 ../../quick_commands.go 里的上限一致
const MAX = 24
const MAX_LABEL = 16
const MAX_COMMAND = 500

// id 只给 React 当 key：改着字的时候上移下移，格子里的焦点和内容跟着那一条走
type Row = QuickCommand & { id: number }
let seq = 0
const toRows = (cs: QuickCommand[]): Row[] => cs.map((c) => ({ ...c, id: ++seq }))
const same = (a: QuickCommand[], b: QuickCommand[]) => a.length === b.length && a.every((c, i) => c.label === b[i].label && c.command === b[i].command)
const COLS = 'grid grid-cols-[6rem_minmax(0,1fr)_auto] items-center gap-2 px-3 sm:grid-cols-[8rem_minmax(0,1fr)_auto] sm:px-4'

export function QuickCommandSettings() {
  const store = useQuickCommands()
  const [rows, setRows] = useState<Row[]>([])
  const rowsRef = useRef(rows)
  rowsRef.current = rows
  // 服务器上现在存着的那份，和 rows 一条对一条。格子里改了没改、命令删空了退回成什么，都拿它比
  const base = useRef<QuickCommand[]>(undefined)
  const [draft, setDraft] = useState<QuickCommand>({ label: '', command: '' })
  const draftLabel = useRef<HTMLInputElement>(null)
  const draftCommand = useRef<HTMLInputElement>(null)

  // 服务器上的那份到了、别处改了：照它摆。自己刚存的那份回来时和 base 一样，不动 —— 不然别的格子里打了一半的字就被冲掉了
  const saved = store?.commands
  useEffect(() => {
    if (!saved || (base.current && same(saved, base.current))) return
    base.current = saved
    setRows(toRows(saved))
  }, [saved])

  // 一次存一份，按点的先后排着存
  const storeRef = useRef(store)
  storeRef.current = store
  const chain = useRef(Promise.resolve())
  function commit(next: Row[]) {
    const list = next.map(({ label, command }) => ({ label, command }))
    base.current = list
    setRows(next)
    chain.current = chain.current.then(() =>
      saveQuickCommands(list).catch((e) => {
        toast.error(`没存上：${(e as Error).message}`)
        // 服务器上还是原来的：照它摆回去，免得页面上看着像存了
        const was = storeRef.current?.commands ?? []
        base.current = was
        setRows(toRows(was))
      }),
    )
  }

  // 两头的空白掐掉；命令删空了的退回原来的（要去掉这一条用删除）
  const tidy = (rs: Row[]): Row[] => rs.map((r, i) => ({ ...r, label: r.label.trim(), command: r.command.trim() || base.current?.[i]?.command || '' }))
  const edit = (id: number, patch: Partial<QuickCommand>) => setRows((rs) => rs.map((r) => (r.id === id ? { ...r, ...patch } : r)))
  // 离开格子：有变化才存
  function settle() {
    const next = tidy(rowsRef.current)
    if (base.current && same(next, base.current)) setRows(next)
    else commit(next)
  }
  function onKey(e: KeyboardEvent<HTMLInputElement>, i: number, field: keyof QuickCommand) {
    if (e.nativeEvent.isComposing || e.keyCode === 229) return // 输入法选词
    if (e.key === 'Enter') e.currentTarget.blur()
    if (e.key === 'Escape') {
      // 不改了：这一格退回存着的值
      const was = base.current?.[i]?.[field]
      if (was !== undefined) edit(rowsRef.current[i].id, { [field]: was })
      const el = e.currentTarget
      requestAnimationFrame(() => el.blur())
    }
  }

  function move(i: number, by: -1 | 1) {
    const next = tidy(rowsRef.current)
    const j = i + by
    if (j < 0 || j >= next.length) return
    ;[next[i], next[j]] = [next[j], next[i]]
    commit(next)
  }
  function remove(i: number) {
    const next = tidy(rowsRef.current)
    const [gone] = next.splice(i, 1)
    commit(next)
    toast(`删掉了「${quickLabel(gone)}」`, {
      action: {
        label: '撤销',
        onClick: () => {
          const now = tidy(rowsRef.current)
          if (now.length >= MAX) return void toast.error(`最多 ${MAX} 条，放不回去了`)
          now.splice(Math.min(i, now.length), 0, gone)
          commit(now)
        },
      },
    })
  }
  function add() {
    const command = draft.command.trim()
    if (!command) return draftCommand.current?.focus()
    commit([...tidy(rowsRef.current), { id: ++seq, label: draft.label.trim(), command }])
    setDraft({ label: '', command: '' })
    draftLabel.current?.focus() // 接着加下一条
  }
  async function reset() {
    const before = tidy(rowsRef.current)
    try {
      await chain.current
      await saveQuickCommands(null)
      toast('已恢复成默认的那几条', { action: { label: '撤销', onClick: () => commit(before) } })
    } catch (e) {
      toast.error(`没恢复成：${(e as Error).message}`)
    }
  }

  const loaded = !!store
  const isDefault = !store || same(store.commands, store.defaults)

  return (
    <Section
      title="快捷命令"
      desc="输入框上方常驻的一排，点一下就把命令发出去，不经过输入框。那一排上显示的是缩写。"
      action={
        !isDefault && (
          <Button size="sm" variant="ghost" className="text-muted-foreground" onClick={reset}>
            <RotateCcwIcon /> 恢复默认
          </Button>
        )
      }
    >
      <div className="rounded-xl border">
        <div className={`${COLS} border-b py-2.5 text-xs text-muted-foreground`}>
          <span>缩写</span>
          <span>命令</span>
        </div>
        {loaded && rows.length === 0 && (
          <p className="border-b px-4 py-6 text-center text-sm text-muted-foreground">一条都没有，输入框上方那一排就不显示。在下面加一条，或者恢复默认。</p>
        )}
        {rows.map((r, i) => (
          <div key={r.id} className={`${COLS} border-b py-2.5`}>
            <Input
              value={r.label}
              maxLength={MAX_LABEL}
              placeholder="缩写"
              aria-label={`第 ${i + 1} 条的缩写`}
              onChange={(e) => edit(r.id, { label: e.target.value })}
              onBlur={settle}
              onKeyDown={(e) => onKey(e, i, 'label')}
            />
            <Input
              value={r.command}
              maxLength={MAX_COMMAND}
              placeholder="命令"
              aria-label={`第 ${i + 1} 条的命令`}
              spellCheck={false}
              autoCapitalize="off"
              autoCorrect="off"
              className="font-mono"
              onChange={(e) => edit(r.id, { command: e.target.value })}
              onBlur={settle}
              onKeyDown={(e) => onKey(e, i, 'command')}
            />
            {/* 窄屏上三个按钮放不下，收进一个菜单 */}
            <div className="hidden items-center gap-0.5 sm:flex">
              <Button size="icon-sm" variant="ghost" className="text-muted-foreground" disabled={i === 0} onClick={() => move(i, -1)} aria-label="上移" title="上移">
                <ArrowUpIcon />
              </Button>
              <Button size="icon-sm" variant="ghost" className="text-muted-foreground" disabled={i === rows.length - 1} onClick={() => move(i, 1)} aria-label="下移" title="下移">
                <ArrowDownIcon />
              </Button>
              <Button size="icon-sm" variant="ghost" className="text-muted-foreground hover:bg-destructive/10 hover:text-destructive" onClick={() => remove(i)} aria-label="删除" title="删除">
                <Trash2Icon />
              </Button>
            </div>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button size="icon-sm" variant="ghost" className="text-muted-foreground sm:hidden" aria-label={`第 ${i + 1} 条：上移、下移、删除`}>
                  <EllipsisVerticalIcon />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem disabled={i === 0} onClick={() => move(i, -1)}>
                  <ArrowUpIcon /> 上移
                </DropdownMenuItem>
                <DropdownMenuItem disabled={i === rows.length - 1} onClick={() => move(i, 1)}>
                  <ArrowDownIcon /> 下移
                </DropdownMenuItem>
                <DropdownMenuItem variant="destructive" onClick={() => remove(i)}>
                  <Trash2Icon /> 删除
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
        ))}
        {rows.length >= MAX ? (
          <p className="px-4 py-3.5 text-xs text-muted-foreground">最多 {MAX} 条，删掉一条才能再加。</p>
        ) : (
          <form
            className={`${COLS} rounded-b-xl bg-muted/40 py-2.5`}
            onSubmit={(e) => {
              e.preventDefault()
              add()
            }}
          >
            <Input
              ref={draftLabel}
              value={draft.label}
              maxLength={MAX_LABEL}
              placeholder="缩写"
              aria-label="新的一条：缩写"
              disabled={!loaded}
              className="bg-background"
              onChange={(e) => setDraft({ ...draft, label: e.target.value })}
            />
            <Input
              ref={draftCommand}
              value={draft.command}
              maxLength={MAX_COMMAND}
              placeholder="比如 /compact"
              aria-label="新的一条：命令"
              disabled={!loaded}
              spellCheck={false}
              autoCapitalize="off"
              autoCorrect="off"
              className="bg-background font-mono"
              onChange={(e) => setDraft({ ...draft, command: e.target.value })}
            />
            <Button type="submit" variant="outline" disabled={!loaded || !draft.command.trim()} aria-label="添加" className="max-sm:size-9 max-sm:px-0 max-sm:pointer-coarse:size-10">
              <PlusIcon /> <span className="max-sm:hidden">添加</span>
            </Button>
          </form>
        )}
      </div>
      <p className="text-xs text-muted-foreground">
        缩写空着就直接显示命令。命令可以是斜杠命令，也可以是一句常说的话（比如「继续」）。在格子里直接改，离开格子或者按回车就存。
      </p>
    </Section>
  )
}
