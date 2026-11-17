import type { Block, Entry, RewindKind } from '@/lib/api'
import { splitAttachments } from '@/lib/attachments'

// 回退（../../rewind.go）：能回退到哪些消息、选项怎么说。终端里的回退列表列的是人发的话（插进一轮中间的也列），
// 页面上照这个规矩挑，挑出来的消息下面才有「回退」。斜杠命令终端里也列，页面上不给：退回到它之前没什么用。
// 上次压缩之前的：一直开着的 TUI 列，--resume 接上的不列（只读了压缩以后的），页面上分不出来，按不列算；
// 「压缩到这里为止」原样留着的那段两种都列

export type RewindTarget = {
  ei: number // 在整个会话里的下标
  text: string // 正文（附件那段去掉）
  files: number // 附件个数
  ts?: string
  changed: { files: number; add: number; del: number } // 这一轮改了几个文件、加删几行
}

// 和 rewind.go 的 promptLine 一样的规矩
function promptText(e: Entry) {
  if (e.role !== 'user') return undefined
  const b = e.blocks.find((b) => b.t === 'text')
  const t = b?.text?.trim()
  if (!t || t.startsWith('[Request interrupted') || t.startsWith('Caveat:') || (t.startsWith('<') && !t.startsWith('<attachments>'))) return undefined
  return t
}

const compacted = (e: Entry) => e.role === 'note' && e.blocks[0]?.text === '上下文已压缩'

export function rewindTargets(entries: Entry[], offset: number): RewindTarget[] {
  let from = 0
  entries.forEach((e, i) => compacted(e) && (from = e.keep !== undefined ? Math.max(0, e.keep - offset) : i + 1))
  // 行数优先用工具结果里的（Claude 给的 diff，和每轮末尾的改动卡片一样），没有才用参数算的；出错的不算
  const results = new Map<string, Block>()
  for (const e of entries) for (const b of e.blocks) if (b.t === 'tool_result' && b.id) results.set(b.id, b)
  const out: RewindTarget[] = []
  let paths = new Set<string>()
  for (let i = from; i < entries.length; i++) {
    const e = entries[i]
    const text = promptText(e)
    if (text !== undefined) {
      const att = splitAttachments(text)
      paths = new Set()
      out.push({ ei: offset + i, text: att ? att.text : text, files: att?.files.length ?? 0, ts: e.ts, changed: { files: 0, add: 0, del: 0 } })
      continue
    }
    const cur = out.at(-1)
    if (!cur || e.role !== 'assistant') continue
    for (const b of e.blocks) {
      const res = results.get(b.id ?? '')
      if (b.t !== 'tool_use' || !b.files?.length || res?.isError) continue
      for (const f of res?.files?.length ? res.files : b.files) {
        paths.add(f.path)
        cur.changed.add += f.add
        cur.changed.del += f.del
      }
      cur.changed.files = paths.size
    }
  }
  return out
}

// 选项：终端里是英文原话，这里说清楚各自会怎样
export const rewindOption: Record<RewindKind, { label: string; desc: string }> = {
  both: { label: '恢复代码和对话', desc: '对话回到这条之前，之后的文件改动也一起撤掉' },
  conversation: { label: '只恢复对话', desc: '对话回到这条之前，文件保持现在的样子' },
  code: { label: '只恢复代码', desc: '撤掉这条之后的文件改动，对话不动' },
  'summarize-from': { label: '从这条起压缩成摘要', desc: '这条和之后的来回压成一段摘要，腾出上下文' },
  'summarize-to': { label: '把这条之前的压缩成摘要', desc: '之前的来回压成摘要，这条和之后的原样留着' },
  cancel: { label: '算了', desc: '' },
}

// 终端里的「48s ago」「3m ago」
export function agoText(ago?: string) {
  const m = ago && /^(\d+)\s*([smhd])\w* ago$/.exec(ago)
  if (!m) return ago ?? ''
  if (m[2] === 's') return '刚刚'
  return `${m[1]} ${{ m: '分钟', h: '小时', d: '天' }[m[2]]}前`
}

// 「+1 -1 in a.txt」「+12 -3 in 4 files」：拆成行数和文件
export function parseChanges(changes?: string) {
  const m = changes && /^\+(\d+)(?:\s+-(\d+))?\s+in\s+(.+)$|^-(\d+)\s+in\s+(.+)$/.exec(changes)
  if (!m) return undefined
  return m[3] !== undefined ? { add: Number(m[1]), del: Number(m[2] ?? 0), where: m[3] } : { add: 0, del: Number(m[4]), where: m[5] }
}
