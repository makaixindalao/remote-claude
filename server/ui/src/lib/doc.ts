import { slashed } from './path'
import createDOMPurify from 'dompurify'
import { Marked } from 'marked'
import { hostPath } from '@/lib/host'
import { codeBlock, esc, fileLink, isFilePath } from '@/lib/md'

// 把一整篇 Markdown 文件变成能放心插进页面的 DOM（右侧文件面板的「渲染」）。
//
// 对话里的消息用的是 lib/md.ts 那个自己写的小解析器；真实的文档（README、设计文档）里嵌套列表、图片、
// 内嵌 HTML、任务列表什么都有，那个撑不住。这里用现成的：marked 按 GFM 解析，DOMPurify 把能执行的东西全洗掉。
// 两个库 mermaid 本来就依赖着，装的是同一份。这个模块按需加载（components/doc-view.tsx），不进首屏。
//
// 产出的结构和 lib/md.ts 的对齐（.code-block、.mermaid-block、.file-link、.table-wrap），
// 样式和交互（components/markdown.tsx 的 enhance、onMarkdownClick）都是现成的。

export type DocContext = {
  path: string // 这篇文档的绝对路径：相对链接、图片照它所在的目录去找
  cwd?: string
  project?: string
}

// 自己的一份实例：mermaid 在全局那份上挂了它自己的钩子，别互相影响
const purify = createDOMPurify(window)

// GitHub 那套标题锚点：小写、去标点、空格换成连字符，重名的往后编号
function slugger() {
  const seen = new Map<string, number>()
  return (text: string) => {
    const base = text
      .toLowerCase()
      .trim()
      .replace(/[^\p{L}\p{N}\p{M}_\- ]/gu, '')
      .replace(/ /g, '-')
    const n = seen.get(base) ?? 0
    seen.set(base, n + 1)
    return n ? `${base}-${n}` : base
  }
}

// 中文文档习惯写到七八十列就手动折行，Markdown 把折行当成一个空格，渲染出来就是「，」后面平白多一截空。
// 折在全角标点边上的、两边都是中日韩文字的，接起来不留空；英文单词之间的照旧
const CJK = '\\u2e80-\\u9fff\\uf900-\\ufaff\\uff00-\\uffef\\u3000-\\u303f'
const PUNCT = '，。、；：？！（）「」『』《》〈〉【】'
const WRAP = '[ \\t]*\\n[ \\t]*'
const SOFT_WRAP = new RegExp(`(?<=[${PUNCT}])${WRAP}|${WRAP}(?=[${PUNCT}])|(?<=[${CJK}])${WRAP}(?=[${CJK}])`, 'g')

function parser() {
  const slug = slugger()
  return new Marked({
    gfm: true,
    walkTokens(token) {
      if (token.type === 'text' && !('tokens' in token && token.tokens)) {
        token.text = token.text.replace(SOFT_WRAP, '')
      }
    },
    renderer: {
      heading({ tokens, depth }) {
        const id = slug(this.parser.parseInline(tokens, this.parser.textRenderer))
        return `<h${depth} id="${esc(id)}">${this.parser.parseInline(tokens)}</h${depth}>\n`
      },
      code({ text, lang }) {
        return codeBlock((lang ?? '').trim().split(/\s+/)[0], text)
      },
      // 和对话里一样：行内代码看着像文件路径的，点一下在右侧打开
      codespan({ text }) {
        return isFilePath(text) ? `<code>${fileLink(text, esc(text))}</code>` : `<code>${esc(text)}</code>`
      },
    },
  })
}

const dirOf = (path: string) => slashed(path).slice(0, slashed(path).lastIndexOf('/')) || '/'

// 把相对地址按文档所在的目录算成绝对路径。「/docs/x.md」这种是相对仓库根的写法（GitHub 的习惯），
// 不是磁盘上的绝对路径：去掉开头的斜杠原样交给服务端，它会按对话的工作目录、项目目录去找
function resolve(ref: string, base: string) {
  if (ref.startsWith('/')) return ref.replace(/^\/+/, '')
  const out: string[] = []
  for (const part of `${base}/${ref}`.split('/')) {
    if (part === '..') out.pop()
    else if (part && part !== '.') out.push(part)
  }
  return (/^[A-Za-z]:$/.test(out[0] ?? '') ? '' : '/') + out.join('/') // C:/… 前面没有斜杠
}

const decode = (s: string) => {
  try {
    return decodeURIComponent(s)
  } catch {
    return s
  }
}

const hasScheme = (url: string) => /^[a-z][a-z0-9+.-]*:/i.test(url) || url.startsWith('//')

// 链接和图片在 DOMPurify 自己那份不联网的文档里就改好：等节点进了页面再改，图片已经照着原来的相对地址发出请求了
function rewire(ctx: DocContext) {
  const base = dirOf(ctx.path)
  return (node: Element) => {
    if (node.tagName === 'A') {
      const href = node.getAttribute('href') ?? ''
      if (/^https?:/i.test(href) || href.startsWith('//')) {
        node.setAttribute('target', '_blank')
        node.setAttribute('rel', 'noopener noreferrer')
      } else if (href && !href.startsWith('#') && !hasScheme(href)) {
        // 指向别的文件：点了在右侧打开。「x.go#L12」跳到那一行，别的锚点先不管
        const [file, frag = ''] = href.split('#')
        const line = /^L(\d+)/.exec(frag)?.[1]
        node.removeAttribute('href')
        node.classList.add('file-link')
        node.setAttribute('role', 'button')
        node.setAttribute('tabindex', '0')
        node.setAttribute('data-path', resolve(decode(file.split('?')[0]), base) + (line ? `:${line}` : ''))
      }
    } else if (node.tagName === 'IMG') {
      const src = node.getAttribute('src') ?? ''
      node.removeAttribute('srcset')
      node.setAttribute('loading', 'lazy')
      if (src && !hasScheme(src)) {
        const q = new URLSearchParams({ path: resolve(decode(src.split(/[?#]/)[0]), base) })
        if (ctx.cwd) q.set('cwd', ctx.cwd)
        if (ctx.project) q.set('project', ctx.project)
        node.setAttribute('src', hostPath(`/api/raw?${q}`))
      }
    }
  }
}

// 文档里内嵌的 HTML 能带 class，而页面的样式表里全是 Tailwind 的工具类：写个 class="fixed inset-0 z-50" 的链接
// 就能盖住整个页面。所以 class 只留这边自己产出的那几个（lib/md.ts 的 codeBlock、fileLink，上面的 front-matter）
const OWN_CLASS = /^(code-block|code-head|code-copy|mermaid-block|file-link|front-matter|language-[\w+#.-]+)$/

// GitHub 的提示块：> [!NOTE] 开头的引用。图标是 lucide 的同名图标（info、lightbulb、message-square-warning、triangle-alert、octagon-alert）
const ALERTS: Record<string, { label: string; icon: string }> = {
  note: { label: '说明', icon: '<circle cx="12" cy="12" r="10"/><path d="M12 16v-4"/><path d="M12 8h.01"/>' },
  tip: {
    label: '提示',
    icon: '<path d="M15 14c.2-1 .7-1.7 1.5-2.5 1-.9 1.5-2.2 1.5-3.5A6 6 0 0 0 6 8c0 1 .2 2.2 1.5 3.5.7.7 1.3 1.5 1.5 2.5"/><path d="M9 18h6"/><path d="M10 22h4"/>',
  },
  important: {
    label: '重要',
    icon: '<path d="M22 17a2 2 0 0 1-2 2H6.828a2 2 0 0 0-1.414.586l-2.202 2.202A.71.71 0 0 1 2 21.286V5a2 2 0 0 1 2-2h16a2 2 0 0 1 2 2z"/><path d="M12 7v4"/><path d="M12 15h.01"/>',
  },
  warning: {
    label: '注意',
    icon: '<path d="m21.73 18-8-14a2 2 0 0 0-3.48 0l-8 14A2 2 0 0 0 4 21h16a2 2 0 0 0 1.73-3"/><path d="M12 9v4"/><path d="M12 17h.01"/>',
  },
  caution: {
    label: '小心',
    icon: '<path d="M12 16h.01"/><path d="M12 8v4"/><path d="M15.312 2a2 2 0 0 1 1.414.586l4.688 4.688A2 2 0 0 1 22 8.688v6.624a2 2 0 0 1-.586 1.414l-4.688 4.688a2 2 0 0 1-1.414.586H8.688a2 2 0 0 1-1.414-.586l-4.688-4.688A2 2 0 0 1 2 15.312V8.688a2 2 0 0 1 .586-1.414l4.688-4.688A2 2 0 0 1 8.688 2z"/>',
  },
}

function alerts(root: DocumentFragment) {
  for (const quote of root.querySelectorAll('blockquote')) {
    const first = quote.firstElementChild
    const lead = first?.tagName === 'P' ? first.firstChild : null
    const m = lead?.nodeType === Node.TEXT_NODE ? /^\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]\s*/i.exec(lead.textContent ?? '') : null
    if (!first || !lead || !m) continue
    const kind = m[1].toLowerCase()
    lead.textContent = (lead.textContent ?? '').slice(m[0].length)
    if (first.firstChild?.nodeName === 'BR') first.firstChild.remove()
    if (!first.textContent?.trim() && !first.children.length) first.remove()
    const box = document.createElement('div')
    box.className = `md-alert md-alert-${kind}`
    box.innerHTML =
      `<p class="md-alert-title"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">` +
      `${ALERTS[kind].icon}</svg>${ALERTS[kind].label}</p>`
    box.append(...quote.childNodes)
    quote.replaceWith(box)
  }
}

// 文件开头 --- 包着的那段元数据（front matter）：不是正文，单独显示成一块 yaml。
// 第一行得长得像「键:」，免得把拿分隔线开头的普通文档也当成它
const FRONT_MATTER = /^﻿?---[ \t]*\r?\n(?=[\w-]+[ \t]*:)([\s\S]*?)\r?\n---[ \t]*(?:\r?\n|$)/

export function renderDoc(src: string, ctx: DocContext): DocumentFragment {
  let head = ''
  const fm = FRONT_MATTER.exec(src)
  if (fm) {
    src = src.slice(fm[0].length)
    if (fm[1].trim()) head = `<div class="front-matter">${codeBlock('yaml', fm[1])}</div>`
  }
  const html = head + (parser().parse(src, { async: false }) as string)

  purify.removeAllHooks()
  purify.addHook('uponSanitizeAttribute', (_, attr) => {
    if (attr.attrName !== 'class') return
    attr.attrValue = attr.attrValue.split(/\s+/).filter((c) => OWN_CLASS.test(c)).join(' ')
    attr.keepAttr = attr.attrValue !== ''
  })
  purify.addHook('afterSanitizeAttributes', rewire(ctx))
  const root = purify.sanitize(html, {
    USE_PROFILES: { html: true },
    // 文档里用不着、留着只会捣乱的：<style> 会改到整个页面，style 属性能把内容盖到面板外面去，表单会把页面带走
    FORBID_TAGS: ['style', 'form', 'textarea', 'select', 'option'],
    FORBID_ATTR: ['style'],
    SANITIZE_NAMED_PROPS: true, // id / name 前面加 user-content-，文档里的 id 撞不到页面自己的
    RETURN_DOM_FRAGMENT: true,
  })

  // 任务列表的勾：只留复选框，而且点不动（文件是只读的）
  for (const input of root.querySelectorAll('input')) {
    if (input.type !== 'checkbox') input.remove()
    else input.disabled = true
  }
  // 宽表格自己横着滚，别把整篇撑宽
  for (const table of root.querySelectorAll('table')) {
    if (table.parentElement?.classList.contains('table-wrap')) continue
    const wrap = document.createElement('div')
    wrap.className = 'table-wrap'
    table.replaceWith(wrap)
    wrap.append(table)
  }
  alerts(root)
  return root
}

// 「#安装」这种文内锚点指的是哪个元素（id 都被加了 user-content- 前缀）
export function anchorTarget(root: ParentNode, hash: string) {
  const id = 'user-content-' + decode(hash.replace(/^#/, ''))
  return root.querySelector<HTMLElement>(`[id="${CSS.escape(id)}"], [name="${CSS.escape(id)}"]`)
}
