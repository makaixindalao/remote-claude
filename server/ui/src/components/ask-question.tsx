import { useEffect, useRef, useState, type KeyboardEvent } from 'react'
import { CheckIcon, ChevronRightIcon, Loader2Icon, MessageCircleQuestionIcon, PenLineIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { CheckMark } from '@/components/ui/check-mark'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import type { Block, ToolDetail } from '@/lib/api'
import type { ToolDetails } from '@/lib/tool-details'
import { cn } from '@/lib/utils'
import { usePane } from '@/lib/panes'

// AskUserQuestion（codex 的 request_user_input 也翻成它）：
//   - QuestionForm：等你回答时的卡片。和 TUI 一样一次一题，上面一排是题目的小标签（选好了就写上选了什么，顺便当回顾），
//     选项是一张紧凑的列表：单选点一下就选中并跳到下一题，多选可勾多个，最后一行「其他」自己写。
//     只有一题、而且是单选时，点一下就答了（TUI 里也是这样）。卡片有焦点时 1–9 选、←/→ 换题、Enter 下一题 / 提交
//   - AskedQuestion：会话记录里的这次提问，收成一行「标签：答案」，点开看每题选了什么、没选什么
// 答案格式跟 CLI 的约定走：answers[问题原文] = 选中的 label，多选用 ", " 连起来，「其他」的自填文本也放进去

export type AskOption = { label: string; description?: string; preview?: string }
export type AskQuestion = { question: string; header?: string; multiSelect?: boolean; options?: AskOption[] }

export const questionsOf = (input?: Record<string, unknown>): AskQuestion[] =>
  (Array.isArray(input?.questions) ? input.questions : []).filter((q): q is AskQuestion => typeof q?.question === 'string')

// 模型有时把 label 原样抄一遍当说明，那就不显示了
const descOf = (o: AskOption) => (o.description && o.description.trim() !== o.label.trim() ? o.description : '')

// 单选时选项可以带 preview（界面草图、代码片段），选中哪个就在下面显示哪个的
function Preview({ q, picked }: { q: AskQuestion; picked: string[] }) {
  const p = q.options?.find((o) => picked.includes(o.label))?.preview
  if (!p) return null
  return <pre className="max-h-64 overflow-auto rounded-md border bg-muted/40 p-3 font-mono text-xs leading-relaxed whitespace-pre">{p}</pre>
}

// 选项前面的圆 / 方框：单选是圆点，多选是勾
function Mark({ multi, on }: { multi?: boolean; on: boolean }) {
  return (
    <span
      aria-hidden
      className={cn(
        'mt-0.5 flex size-4 shrink-0 items-center justify-center border transition-colors duration-150',
        multi ? 'rounded-[5px]' : 'rounded-full',
        on ? 'border-primary bg-primary text-primary-foreground' : 'border-muted-foreground/45 bg-background',
      )}
    >
      {on && (multi ? <CheckMark className="size-3" strokeWidth={3} /> : <span className="size-1.5 animate-in rounded-full bg-current duration-200 ease-out-expo zoom-in-50" />)}
    </span>
  )
}

// ---- 等你回答 ----

export function QuestionForm({
  questions,
  who,
  busy,
  onSubmit,
  onSkip,
}: {
  questions: AskQuestion[]
  who: string
  busy?: boolean
  onSubmit: (answers: Record<string, string>) => void
  onSkip: () => void
}) {
  const [picked, setPicked] = useState<Record<number, string[]>>({})
  const [other, setOther] = useState<Record<number, string>>({})
  const [cur, setCur] = useState(0)
  const root = useRef<HTMLDivElement>(null)
  const otherRef = useRef<HTMLInputElement>(null)
  const total = questions.length
  const q = questions[cur]
  const opts = q?.options ?? []
  const multi = !!q?.multiSelect
  // 只有一题的单选：点一下就答了，不用再按提交
  const instant = total === 1 && !multi

  const partsOf = (qi: number) => {
    const parts = [...(picked[qi] ?? [])]
    const o = other[qi]?.trim()
    if (o) parts.push(o)
    return parts
  }
  const answered = (qi: number) => partsOf(qi).length > 0
  const done = questions.filter((_, i) => answered(i)).length

  function answersWith(over?: Record<number, string[]>) {
    const answers: Record<string, string> = {}
    questions.forEach((qq, i) => {
      const parts = over?.[i] ?? partsOf(i)
      if (parts.length) answers[qq.question] = parts.join(', ')
    })
    return answers
  }

  function submit(over?: Record<number, string[]>) {
    if (busy) return
    const answers = answersWith(over)
    if (!Object.keys(answers).length) return
    onSubmit(answers)
  }

  function go(i: number) {
    setCur(Math.max(0, Math.min(total - 1, i)))
    root.current?.focus({ preventScroll: true })
  }

  function pick(label: string) {
    if (busy) return
    if (multi) {
      setPicked((p) => {
        const c = p[cur] ?? []
        return { ...p, [cur]: c.includes(label) ? c.filter((l) => l !== label) : [...c, label] }
      })
      return
    }
    setOther((o) => ({ ...o, [cur]: '' }))
    setPicked((p) => ({ ...p, [cur]: [label] }))
    if (instant) submit({ 0: [label] })
    else if (cur + 1 < total) setTimeout(() => go(cur + 1), 160) // 看得见选中了再翻页
  }

  function typeOther(v: string) {
    setOther((o) => ({ ...o, [cur]: v }))
    if (!multi && v.trim()) setPicked((p) => ({ ...p, [cur]: [] }))
  }

  const last = cur === total - 1
  const next = () => (last ? submit() : go(cur + 1))

  function onKeyDown(e: KeyboardEvent<HTMLDivElement>) {
    if (e.nativeEvent.isComposing) return
    if (e.target instanceof HTMLInputElement) {
      if (e.key === 'Enter') {
        e.preventDefault()
        if (other[cur]?.trim()) next()
      }
      return
    }
    if (e.metaKey || e.ctrlKey || e.altKey) return
    const n = Number(e.key)
    if (n >= 1 && n <= opts.length) {
      e.preventDefault()
      pick(opts[n - 1].label)
    } else if (e.key === 'ArrowRight' && total > 1) {
      e.preventDefault()
      go(cur + 1)
    } else if (e.key === 'ArrowLeft' && total > 1) {
      e.preventDefault()
      go(cur - 1)
    } else if (e.key === 'Enter' && answered(cur)) {
      e.preventDefault()
      next()
    }
  }

  // 出现的时候如果没在打字（焦点在空白处，或者输入框是空的），就把焦点拿过来，直接按数字就能选
  // 分着栏（lib/panes.ts）时只有当前栏里的卡片拿焦点，不是当前栏的等换过来再拿：不然旁边那一栏冒出一张卡片，这边正要打的字就按到它上面去了
  const { focused } = usePane()
  useEffect(() => {
    if (!focused) return
    const a = document.activeElement
    if (!a || a === document.body || (a instanceof HTMLTextAreaElement && !a.value)) root.current?.focus({ preventScroll: true })
  }, [focused])

  if (!q) return null
  const kbdHint = Math.min(9, opts.length)
  return (
    <div ref={root} tabIndex={-1} onKeyDown={onKeyDown} className="space-y-3 outline-none" aria-busy={busy}>
      <div className="flex min-w-0 items-center gap-2">
        <MessageCircleQuestionIcon className="size-4 shrink-0 text-primary" />
        {total > 1 ? (
          <div role="tablist" aria-label="问题" className="flex min-w-0 flex-1 gap-1 overflow-x-auto [scrollbar-width:none]">
            {questions.map((qq, i) => {
              const ans = partsOf(i)
              return (
                <button
                  key={i}
                  type="button"
                  role="tab"
                  aria-selected={i === cur}
                  onClick={() => go(i)}
                  className={cn(
                    'flex max-w-56 shrink-0 items-center gap-1.5 rounded-md px-2.5 py-1 text-xs transition-colors pointer-coarse:py-2',
                    i === cur ? 'bg-primary/12 font-medium text-primary' : 'text-muted-foreground hover:bg-muted hover:text-foreground',
                  )}
                >
                  {ans.length > 0 && <CheckIcon className="size-3 shrink-0" strokeWidth={2.5} />}
                  <span className="truncate">
                    {qq.header || `第 ${i + 1} 题`}
                    {ans.length > 0 && <span className={cn('font-normal', i === cur ? 'text-primary/75' : 'text-muted-foreground/80')}> · {ans.join('、')}</span>}
                  </span>
                </button>
              )
            })}
          </div>
        ) : (
          <span className="min-w-0 flex-1 truncate text-xs text-muted-foreground">
            {who} 问你{q.header && <span className="font-medium text-primary"> · {q.header}</span>}
            {multi && ' · 可多选'}
          </span>
        )}
        <Button variant="ghost" size="sm" className="shrink-0 text-muted-foreground" disabled={busy} onClick={onSkip}>
          跳过
        </Button>
      </div>

      <p className="text-[0.95rem] leading-snug font-medium text-balance break-words">
        {q.question}
        {total > 1 && multi && <span className="ml-1.5 text-xs font-normal text-muted-foreground">可多选</span>}
      </p>

      <div role={multi ? 'group' : 'radiogroup'} aria-label={q.question} className="divide-y overflow-hidden rounded-xl border bg-background">
        {opts.map((o, oi) => {
          const on = (picked[cur] ?? []).includes(o.label)
          const desc = descOf(o)
          return (
            <button
              key={o.label}
              type="button"
              role={multi ? 'checkbox' : 'radio'}
              aria-checked={on}
              disabled={busy}
              onClick={() => pick(o.label)}
              className={cn(
                'flex w-full items-start gap-3 px-4 py-3 text-left text-sm transition-colors duration-150 focus-visible:bg-muted focus-visible:outline-none disabled:opacity-60',
                on ? 'bg-primary/8' : 'hover:bg-muted/60',
              )}
            >
              <Mark multi={multi} on={on} />
              <span className="min-w-0 flex-1">
                <span className={cn('block font-medium break-words', on && 'text-primary')}>{o.label}</span>
                {desc && <span className="mt-0.5 block text-xs leading-snug break-words text-muted-foreground">{desc}</span>}
              </span>
              {oi < 9 && <kbd className="mt-0.5 hidden font-mono text-2xs text-muted-foreground/70 tabular-nums sm:block">{oi + 1}</kbd>}
            </button>
          )
        })}
        <label className={cn('flex items-center gap-3 px-4 py-2.5 text-sm', other[cur]?.trim() && 'bg-primary/8')}>
          <PenLineIcon className="size-4 shrink-0 text-muted-foreground" />
          <input
            ref={otherRef}
            value={other[cur] ?? ''}
            onChange={(e) => typeOther(e.target.value)}
            disabled={busy}
            placeholder={multi ? '其他（可以和上面的一起选）' : '其他，自己写'}
            className="h-7 min-w-0 flex-1 bg-transparent outline-none placeholder:text-muted-foreground"
          />
        </label>
      </div>

      <Preview q={q} picked={picked[cur] ?? []} />

      {!(instant && !other[cur]?.trim()) && (
        <div className="flex items-center gap-2">
          <span className="mr-auto hidden text-xs text-muted-foreground sm:inline">
            1–{kbdHint} 选择{total > 1 && ' · ←→ 换题'} · Enter {last ? '提交' : '下一题'}
          </span>
          {total > 1 && cur > 0 && (
            <Button variant="ghost" size="sm" disabled={busy} onClick={() => go(cur - 1)}>
              上一题
            </Button>
          )}
          <Button size="sm" className="ml-auto sm:ml-0" disabled={busy || (last ? done === 0 : !answered(cur))} onClick={next}>
            {busy && <Loader2Icon className="animate-spin" />}
            {last ? (done < total && total > 1 ? `提交（${total - done} 题没答）` : '提交') : '下一题'}
          </Button>
        </div>
      )}
    </div>
  )
}

// ---- 会话记录里：当时问了什么、选了什么 ----

// tool_result 的正文像这样（两种措辞都见过）：
//   User has answered your questions: "问题1"="答案1", "问题2"="答案2". You can now continue with the user's answers in mind.
//   Your questions have been answered: "问题"="答案". You can now continue with these answers in mind.
// 问题原文是知道的，按它定位，答案里有引号、逗号也不会切错
export function parseAnswers(text: string, questions: AskQuestion[]): Record<string, string> {
  const found = questions
    .map((q) => {
      const key = `"${q.question}"="`
      const at = text.indexOf(key)
      return { q: q.question, at, start: at + key.length }
    })
    .filter((f) => f.at >= 0)
    .sort((a, b) => a.at - b.at)
  const out: Record<string, string> = {}
  found.forEach((f, k) => {
    const next = found[k + 1]
    let seg = text.slice(f.start, next ? next.at : undefined)
    if (next) seg = seg.replace(/"\s*,\s*$/, '')
    else {
      const end = seg.search(/"\.\s+(You can|用户)/)
      seg = end >= 0 ? seg.slice(0, end) : seg.slice(0, Math.max(0, seg.lastIndexOf('"')))
    }
    out[f.q] = seg
  })
  if (Object.keys(out).length > 0) return out

  // 兼容 JSON 形态的问答结果（如 {"answers":{"问题":"答案"}} 或 {"问题":"答案"}）
  const trimmed = text.trim()
  if (trimmed.startsWith('{') && trimmed.endsWith('}')) {
    try {
      const obj = JSON.parse(trimmed) as Record<string, unknown>
      const map = (obj.answers && typeof obj.answers === 'object' ? obj.answers : obj) as Record<string, unknown>
      for (const q of questions) {
        const v = map[q.question]
        if (typeof v === 'string' && v.trim()) out[q.question] = v.trim()
        else if (Array.isArray(v) && v.length) out[q.question] = v.map(String).join(', ')
      }
      if (Object.keys(out).length > 0) return out
    } catch {
      /* 不是合法 JSON，继续走文本匹配 */
    }
  }

  // 兼容 agy ask_question 等文本形态（如 "Q: 问题\nA: 答案" 或 "Question: ...\nAnswer: ..."）
  for (const q of questions) {
    const at = text.indexOf(q.question)
    if (at < 0) continue
    const after = text.slice(at + q.question.length)
    const m = /^\s*(?:\n\s*)?(?:Answer|Answers|A|回答|答案|Selected)\s*[:：]\s*([^\n]+)/i.exec(after)
    if (m?.[1]?.trim()) out[q.question] = m[1].trim()
  }
  if (Object.keys(out).length > 0) return out

  // 单题且输出直接就是某个选项原文
  if (questions.length === 1 && questions[0].options?.some((o) => o.label === trimmed)) {
    out[questions[0].question] = trimmed
  }
  return out
}

// 一个答案拆回选项：先整串比（label 里本身可能带逗号），再按 ", " 拆；对不上的就是「其他」里写的
function splitAnswer(q: AskQuestion, answer: string) {
  const labels = (q.options ?? []).map((o) => o.label)
  if (labels.includes(answer)) return { chosen: [answer], other: '' }
  const parts = q.multiSelect ? answer.split(', ') : [answer]
  const chosen = parts.filter((p) => labels.includes(p))
  return { chosen, other: parts.filter((p) => !labels.includes(p)).join(', ') }
}

type Outcome = { kind: 'pending' } | { kind: 'skipped' } | { kind: 'answered'; answers: Record<string, string>; raw: string }

export function AskedQuestion({
  block,
  result,
  live,
  tools,
  defaultOpen,
}: {
  block: Block
  result?: Block
  live?: boolean
  tools?: ToolDetails
  defaultOpen: boolean
}) {
  // 精简过的（老服务端 / 分页边界）按 id 取全文
  const [detail, setDetail] = useState<ToolDetail>()
  const needs = (block.lazy || result?.lazy) && !!block.id && !!tools
  useEffect(() => {
    if (!needs) return
    let alive = true
    tools!.load(block.id!).then((d) => alive && d && setDetail(d))
    return () => {
      alive = false
    }
  }, [needs, tools, block.id])

  const questions = questionsOf(detail?.input ?? block.input)
  const res = result && !result.lazy ? { text: result.text ?? '', isError: result.isError } : detail?.result
  const outcome: Outcome = !res
    ? { kind: 'pending' }
    : res.isError
      ? { kind: 'skipped' }
      : { kind: 'answered', answers: parseAnswers(res.text, questions), raw: res.text }
  const [open, setOpen] = useState(defaultOpen)

  // 还在等你回答：下面的卡片（或者终端里的框）就是这个问题，这里不再重复一遍
  if (outcome.kind === 'pending' && live) return null

  const pairs = questions.map((q) => ({ q, ans: outcome.kind === 'answered' ? outcome.answers[q.question] : undefined }))
  const got = pairs.filter((p) => p.ans)
  // 认不出格式（CLI 改了措辞之类）就把原文摆出来，别显示成「没选」
  const unparsed = outcome.kind === 'answered' && got.length === 0

  return (
    <Collapsible open={open} onOpenChange={setOpen} className="rounded-lg border bg-card">
      <CollapsibleTrigger className="flex w-full min-w-0 items-center gap-2.5 px-3.5 py-2.5 text-left text-xs">
        <MessageCircleQuestionIcon className="size-3.5 shrink-0 text-primary" />
        <span className="shrink-0 font-medium">{questions.length > 1 ? `问了 ${questions.length} 个问题` : '问了你'}</span>
        <span className="min-w-0 flex-1 truncate text-muted-foreground">
          {outcome.kind === 'skipped'
            ? '没回答，跳过了'
            : got.length
              ? got.map(({ q, ans }, i) => (
                  <span key={i}>
                    {i > 0 && <span className="mx-1.5 opacity-50">·</span>}
                    {q.header && `${q.header}：`}
                    <span className="text-foreground">{ans}</span>
                  </span>
                ))
              : outcome.kind === 'pending'
                ? '没有收到回答'
                : questions[0]?.question}
        </span>
        <ChevronRightIcon className={cn('size-3.5 shrink-0 text-muted-foreground transition-transform', open && 'rotate-90')} />
      </CollapsibleTrigger>
      <CollapsibleContent className="space-y-3 border-t px-3.5 py-3">
        {questions.length === 0 && needs && !detail && (
          <p className="flex items-center gap-1.5 text-xs text-muted-foreground">
            <Loader2Icon className="size-3 animate-spin" /> 加载中…
          </p>
        )}
        {pairs.map(({ q, ans }, qi) => {
          const { chosen, other } = ans !== undefined ? splitAnswer(q, ans) : { chosen: [], other: '' }
          const rest = (q.options ?? []).filter((o) => !chosen.includes(o.label))
          return (
            <div key={qi} className="space-y-1 text-sm">
              <p className="text-muted-foreground">
                {q.header && <span className="mr-1.5 font-medium text-primary">{q.header}</span>}
                {q.question}
              </p>
              {chosen.length > 0 || other ? (
                <ul className="space-y-0.5">
                  {chosen.map((label) => {
                    const desc = descOf(q.options?.find((o) => o.label === label) ?? { label })
                    return (
                      <li key={label} className="flex items-start gap-1.5">
                        <CheckIcon className="mt-0.5 size-3.5 shrink-0 text-primary" strokeWidth={2.5} />
                        <span className="min-w-0 break-words">
                          <span className="font-medium">{label}</span>
                          {desc && <span className="ml-2 text-xs text-muted-foreground">{desc}</span>}
                        </span>
                      </li>
                    )
                  })}
                  {other && (
                    <li className="flex items-start gap-1.5">
                      <PenLineIcon className="mt-0.5 size-3.5 shrink-0 text-primary" />
                      <span className="min-w-0 font-medium break-words">{other}</span>
                    </li>
                  )}
                </ul>
              ) : (
                outcome.kind === 'answered' && !unparsed && <p className="text-xs text-muted-foreground">这题没选</p>
              )}
              {rest.length > 0 && (chosen.length > 0 || other) && (
                <p className="text-xs break-words text-muted-foreground/80">没选：{rest.map((o) => o.label).join(' · ')}</p>
              )}
              <Preview q={q} picked={chosen} />
            </div>
          )
        })}
        {unparsed && <p className="text-xs break-words whitespace-pre-wrap text-muted-foreground">{outcome.raw}</p>}
      </CollapsibleContent>
    </Collapsible>
  )
}
