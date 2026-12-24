// 够用的 Markdown：代码块、标题、列表、引用、表格、行内代码 / 粗体 / 斜体 / 链接。
// 先整体转义再加标签，任何输入都不会变成可执行的 HTML，所以可以放心 dangerouslySetInnerHTML。
//
// 额外做三件事（交互在 components/markdown.tsx 里接）：
//   - 代码块包成卡片，带语言名和复制按钮；```mermaid 留一个占位，渲染成流程图
//   - 看着像文件路径的（`a/b.go`、b.go:42、表格里的 service/x.go）变成可点的链接，点了在右侧打开
//   - 裸 URL 自动成链接

const escMap: Record<string, string> = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }
export const esc = (s: string) => s.replace(/[&<>"']/g, (c) => escMap[c])

// 认得这些扩展名才当文件：宁可漏，别把「e.g.」「v1.5」这种当成文件
const EXT =
  'go|mod|sum|ts|tsx|mts|cts|js|jsx|mjs|cjs|vue|svelte|astro|py|rb|rs|java|kt|kts|swift|c|h|cc|cpp|hpp|m|cs|php|lua|sh|bash|zsh|fish|ps1|' +
  'md|mdx|txt|json|jsonc|json5|jsonl|yaml|yml|toml|ini|conf|cfg|env|example|lock|xml|html|htm|css|scss|less|sql|proto|graphql|prisma|gradle|' +
  'dockerfile|makefile|mk|cmake|bazel|bzl|plist|service|ignore|tf|nix|dart|ex|exs|erl|hs|scala|clj|r|jl|zig|sol|ipynb|' +
  'svg|png|jpg|jpeg|gif|webp|ico|pdf|csv|tsv|log|diff|patch'
const pathRe = new RegExp(`^(?:~|\\.{1,2})?/?(?:[\\w@.+-]+/)*[\\w@+-][\\w@.+-]*\\.(?:${EXT})(?::\\d+(?:-\\d+)?)?$`, 'i')
const barePathRe = new RegExp(
  `(^|[\\s(（「“'"：:，,])((?:~|\\.{1,2})?/?(?:[\\w@.+-]+/)+[\\w@+-][\\w@.+-]*\\.(?:${EXT})(?::\\d+(?:-\\d+)?)?)(?=$|[\\s)）」”'"，,。；;:!?！？])`,
  'gi',
)

// Windows 的绝对路径：C:\a\b.go、C:/a/b.go:42
const winPathRe = new RegExp(`^[A-Za-z]:[\\\\/](?:[^\\\\/:*?"<>|\\n]+[\\\\/])*[^\\\\/:*?"<>|\\n]+\\.(?:${EXT})(?::\\d+(?:-\\d+)?)?$`, 'i')

export const isFilePath = (s: string) => pathRe.test(s) || winPathRe.test(s)

export const fileLink = (path: string, inner: string) => `<a class="file-link" data-path="${esc(path)}" role="button" tabindex="0">${inner}</a>`

function safeDecode(s: string) {
  try {
    return decodeURIComponent(s)
  } catch {
    return s
  }
}

// 识别 [label](file:///a/b.go#L10-L20) 或 [label](server/chat.go#L42) 这类文件链接，转成 openFile 认的 path:line
function parseFileHref(raw: string): string | null {
  const hashIdx = raw.indexOf('#')
  const base = hashIdx >= 0 ? raw.slice(0, hashIdx) : raw
  const hash = hashIdx >= 0 ? raw.slice(hashIdx + 1) : ''
  const lineMatch = /^L?(\d+)(?:-L?(\d+))?$/i.exec(hash)
  const suffix = lineMatch ? `:${lineMatch[1]}${lineMatch[2] ? `-${lineMatch[2]}` : ''}` : ''

  if (/^file:\/\//i.test(base)) {
    const p = safeDecode(base.replace(/^file:\/\/(?:localhost)?/i, ''))
    return p ? `${p}${suffix}` : null
  }
  const decoded = safeDecode(base)
  if ((/^[a-z][a-z0-9+.-]*:/i.test(base) && !winPathRe.test(decoded)) || base.startsWith('//') || !base) return null
  if (!isFilePath(decoded)) return null
  return suffix && !/:\d+(?:-\d+)?$/.test(decoded) ? `${decoded}${suffix}` : decoded
}

// 裸 URL 末尾的句子标点或不配对右括号剥回正文，避免把「见 https://a.com.」里的句号吃进链接
function trimBareUrl(u: string): [string, string] {
  let end = u.length
  while (end > 0) {
    const ch = u[end - 1]
    if (/[.,;:!?。，；：！？]/.test(ch)) {
      end--
      continue
    }
    if (ch === ')') {
      const sub = u.slice(0, end)
      const opens = (sub.match(/\(/g) ?? []).length
      const closes = (sub.match(/\)/g) ?? []).length
      if (closes > opens) {
        end--
        continue
      }
    }
    break
  }
  return [u.slice(0, end), u.slice(end)]
}

function formatTextMarks(escaped: string) {
  return escaped
    .replace(/\*\*\*([^*\n]+)\*\*\*/g, '<strong><em>$1</em></strong>')
    .replace(/\*\*((?:[^*\n]|\*(?!\*))+)\*\*/g, '<strong>$1</strong>')
    .replace(/(^|[^*\w])\*([^*\n]+)\*(?!\w)/g, '$1<em>$2</em>')
    .replace(/~~([^~\n]+)~~/g, '<del>$1</del>')
}

function expandHeld(s: string, table: string[]) {
  let out = s
  for (let pass = 0; pass < 8 && out.includes('\u0000'); pass++) {
    out = out.replace(/\u0000(\d+)\u0000/g, (_, i: string) => table[+i] ?? '')
  }
  return out
}

const MAX_LINK_URL_LEN = 4096

const isLinkBreak = (code: number, ch: string) =>
  code === 0 || code === 32 || (code >= 9 && code <= 13) || (code >= 128 && /\s/.test(ch))

// 线性扫描 Markdown 链接 `[label](url)`，支持 URL 内一层平衡括号（如 Wikipedia 链接），
// 避免嵌套量词正则在流式输出未闭合 URL（如 `[App.tsx](file:///Users/...`）时发生指数级回溯（ReDoS）。
function replaceMarkdownLinks(src: string, render: (label: string, url: string) => string | null): string {
  let out = ''
  let i = 0
  while (i < src.length) {
    const open = src.indexOf('[', i)
    if (open < 0) {
      out += src.slice(i)
      break
    }
    out += src.slice(i, open)

    let close = -1
    for (let j = open + 1; j < src.length; j++) {
      const ch = src[j]
      if (ch === '\n') break
      if (ch === ']') {
        close = j
        break
      }
    }
    if (close < 0) {
      const nl = src.indexOf('\n', open + 1)
      const end = nl < 0 ? src.length : nl + 1
      out += src.slice(open, end)
      i = end
      continue
    }

    const labelOpen = src.lastIndexOf('[', close - 1)
    if (labelOpen > open) {
      out += src.slice(open, labelOpen)
    }
    const label = src.slice(labelOpen + 1, close)
    if (!label || src[close + 1] !== '(') {
      out += src.slice(labelOpen, close + 1)
      i = close + 1
      continue
    }

    const urlStart = close + 2
    const urlLimit = Math.min(src.length, urlStart + MAX_LINK_URL_LEN)
    let j = urlStart
    let depth = 0
    let urlEnd = -1
    let seenCloseParen = false
    let seenOpenBracket = false
    while (j < urlLimit) {
      const ch = src[j]
      const code = src.charCodeAt(j)
      if (isLinkBreak(code, ch)) break
      if (ch === '[') {
        seenOpenBracket = true
      } else if (ch === '(') {
        if (depth > 0) break
        depth = 1
        j++
        continue
      } else if (ch === ')') {
        seenCloseParen = true
        if (depth === 0) {
          urlEnd = j
          break
        }
        depth = 0
        j++
        continue
      }
      j++
    }

    if (urlEnd > urlStart) {
      const replaced = render(label, src.slice(urlStart, urlEnd))
      if (replaced !== null) {
        out += replaced
        i = urlEnd + 1
        continue
      }
    }

    if (urlEnd < 0 && !seenCloseParen && !seenOpenBracket) {
      out += src.slice(labelOpen, j)
      i = j
    } else {
      out += src.slice(labelOpen, close + 1)
      i = close + 1
    }
  }
  return out
}

function inline(src: string) {
  const held: string[] = []
  const heldInLink: string[] = [] // 放进 <a> 标签内部时去掉嵌套的 .file-link，避免非法 <a><a> 嵌套
  const hold = (html: string, inLink = html) => {
    const idx = held.length
    held.push(html)
    heldInLink.push(inLink)
    return `\u0000${idx}\u0000`
  }

  // 行内代码（支持多反引号 ``a ` b``）：先占位，避免里面内容被当成链接或粗体；去掉原文里可能存在的 NUL 防止伪造占位符
  let s = src.replace(/\u0000/g, '').replace(/(?<!`)(`+)(?!`)([^\n]+?)(?<!`)\1(?!`)/g, (_, ticks: string, raw: string) => {
    const c = ticks.length > 1 && raw.startsWith(' ') && raw.endsWith(' ') && raw.trim() ? raw.slice(1, -1) : raw
    const plain = `<code>${esc(c)}</code>`
    return hold(isFilePath(c) ? `<code>${fileLink(c, esc(c))}</code>` : plain, plain)
  })

  // Markdown 链接：支持行内代码/粗体标签（如 [`foo`](url)）、URL 内一层平衡括号、file:// 和相对文件路径链接
  s = replaceMarkdownLinks(s, (t, u) => {
    const label = expandHeld(formatTextMarks(esc(t)), heldInLink)
    if (/^https?:\/\//i.test(u)) {
      return hold(`<a href="${esc(u)}" target="_blank" rel="noopener noreferrer">${label}</a>`)
    }
    const fp = parseFileHref(u)
    if (fp) return hold(fileLink(fp, label))
    return null
  })

  s = s.replace(/https?:\/\/[^\s<>"'`，。）\u0000]+/g, (raw) => {
    const [u, tail] = trimBareUrl(raw)
    if (!u) return raw
    return hold(`<a href="${esc(u)}" target="_blank" rel="noopener noreferrer">${esc(u)}</a>`) + tail
  })

  // 裸路径至少要带一个 /，免得把句子里的「README.md 很长」之外的词也当成文件
  s = s.replace(barePathRe, (_, pre: string, p: string) => pre + hold(fileLink(p, esc(p))))

  s = formatTextMarks(esc(s))
  return expandHeld(s, held)
}

// 整篇文件渲染（lib/doc.ts）用的也是这一份代码块 / mermaid 占位
export function codeBlock(lang: string, body: string) {
  if (lang.toLowerCase() === 'mermaid') {
    // 先把源码显示出来，lib/mermaid.ts 按需加载 mermaid 后换成图
    return `<div class="mermaid-block" data-src="${esc(body)}"><pre><code>${esc(body)}</code></pre></div>`
  }
  const langAttr = lang ? ` class="language-${esc(lang.toLowerCase())}"` : ''
  return (
    `<div class="code-block"><div class="code-head"><span>${esc(lang || 'text')}</span>` +
    `<button type="button" class="code-copy" aria-label="复制代码">复制</button></div>` +
    `<pre><code${langAttr}>${esc(body)}</code></pre></div>`
  )
}

const isTableSep = (l: string) => /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$/.test(l)
const isTableStart = (lines: string[], i: number) =>
  i + 1 < lines.length && lines[i].includes('|') && lines[i + 1].includes('|') && isTableSep(lines[i + 1])

// 按单元格切分表格行：尊重行内代码 `a | b` 和转义 \|，兼容不带首尾 | 的 GFM 表格
function cells(l: string): string[] {
  let s = l.trim()
  if (s.startsWith('|')) s = s.slice(1)
  if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1)
  const out: string[] = []
  let cur = ''
  let codeTicks = 0
  for (let i = 0; i < s.length; i++) {
    const ch = s[i]
    if (ch === '\\' && codeTicks === 0 && s[i + 1] === '|') {
      cur += '|'
      i++
      continue
    }
    if (ch === '`') {
      let n = 1
      while (s[i + n] === '`') n++
      if (codeTicks === 0) codeTicks = n
      else if (codeTicks === n) codeTicks = 0
      cur += s.slice(i, i + n)
      i += n - 1
      continue
    }
    if (ch === '|' && codeTicks === 0) {
      out.push(cur.trim())
      cur = ''
      continue
    }
    cur += ch
  }
  out.push(cur.trim())
  return out
}

const listRe = /^(\s*)([-*+]|\d+[.)])\s+(.*)$/
const hrRe = /^\s*([-*_])(\s*\1){2,}\s*$/
const fenceOpenRe = /^\s*(`{3,}|~{3,})\s*([\w+#.-]*)/
const blockStart = (l: string) => /^\s*(?:`{3,}|~{3,}|#{1,6}\s|>|[-*+]\s|\d+[.)]\s)/.test(l) || hrRe.test(l)

export function md(src: string): string {
  const lines = String(src ?? '')
    .replace(/\r\n?/g, '\n')
    .split('\n')
  const out: string[] = []
  let i = 0
  while (i < lines.length) {
    const line = lines[i]
    let m: RegExpMatchArray | null
    if ((m = line.match(fenceOpenRe))) {
      const fenceChar = m[1][0]
      const fenceLen = m[1].length
      const closeRe = new RegExp(`^\\s*${fenceChar}{${fenceLen},}\\s*$`)
      const body: string[] = []
      i++
      while (i < lines.length && !closeRe.test(lines[i])) body.push(lines[i++])
      i++
      out.push(codeBlock(m[2], body.join('\n')))
      continue
    }
    if ((m = line.match(/^(#{1,6})\s+(.*)$/))) {
      const n = Math.min(m[1].length + 1, 6) // 消息里的标题降一级，别比页面标题还大
      out.push(`<h${n}>${inline(m[2])}</h${n}>`)
      i++
      continue
    }
    if (hrRe.test(line)) {
      out.push('<hr>')
      i++
      continue
    }
    if (isTableStart(lines, i)) {
      const head = cells(line)
      i += 2
      const rows: string[][] = []
      while (i < lines.length && lines[i].trim() && lines[i].includes('|') && !fenceOpenRe.test(lines[i])) rows.push(cells(lines[i++]))
      out.push(
        '<div class="table-wrap"><table><thead><tr>' +
          head.map((c) => `<th>${inline(c)}</th>`).join('') +
          '</tr></thead><tbody>' +
          rows.map((r) => '<tr>' + r.map((c) => `<td>${inline(c)}</td>`).join('') + '</tr>').join('') +
          '</tbody></table></div>',
      )
      continue
    }
    if (/^\s*>/.test(line)) {
      const body: string[] = []
      while (i < lines.length && /^\s*>/.test(lines[i])) body.push(lines[i++].replace(/^\s*>\s?/, ''))
      out.push(`<blockquote>${md(body.join('\n'))}</blockquote>`)
      continue
    }
    if ((m = line.match(listRe))) {
      const ordered = /\d/.test(m[2])
      const items: { depth: number; text: string }[] = []
      while (i < lines.length) {
        const lm = lines[i].match(listRe)
        if (lm) {
          items.push({ depth: Math.floor(lm[1].replace(/\t/g, '  ').length / 2), text: lm[3] })
        } else if (lines[i].trim() && /^\s{2,}/.test(lines[i]) && items.length) {
          items[items.length - 1].text += ' ' + lines[i].trim() // 列表项的续行
        } else break
        i++
      }
      const tag = ordered ? 'ol' : 'ul'
      out.push(
        `<${tag}>` +
          items.map((it) => `<li${it.depth ? ` style="margin-left:${it.depth * 1.2}em"` : ''}>${inline(it.text)}</li>`).join('') +
          `</${tag}>`,
      )
      continue
    }
    if (!line.trim()) {
      i++
      continue
    }
    const para: string[] = []
    while (i < lines.length && lines[i].trim() && !(para.length && (blockStart(lines[i]) || isTableStart(lines, i)))) para.push(lines[i++])
    out.push(`<p>${para.map(inline).join('<br>')}</p>`)
  }
  return out.join('')
}
