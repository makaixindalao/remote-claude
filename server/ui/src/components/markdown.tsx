import { memo, useEffect, useMemo, useRef, type KeyboardEvent, type MouseEvent } from 'react'
import { copyText } from '@/lib/clipboard'
import { openFile } from '@/lib/file-panel'
import { loadHljs } from '@/lib/highlight'
import { md } from '@/lib/md'
import { renderDiagrams } from '@/lib/mermaid'
import { cn } from '@/lib/utils'

// md() 先整体转义再加标签，输出不含任何来自输入的原始 HTML。
// 这里补上交互：代码块复制、文件名点开、代码高亮和 mermaid（都按需加载，mermaid 怎么画见 lib/mermaid.ts）。
// streaming=true 时保持实时 Markdown 渲染，但跳过每帧重复的代码高亮与 mermaid 绘图，流式结束后一次性增强。
export const Markdown = memo(function Markdown({
  text,
  className,
  streaming = false,
}: {
  text: string
  className?: string
  streaming?: boolean
}) {
  const html = useMemo(() => md(text), [text])
  const ref = useRef<HTMLDivElement>(null)

  useEffect(() => {
    if (streaming) return
    const root = ref.current
    if (!root) return
    let alive = true
    void enhance(root, () => alive)
    return () => {
      alive = false
    }
  }, [html, streaming])

  return (
    <div ref={ref} className={cn('markdown', className)} onClick={onMarkdownClick} onKeyDown={onMarkdownKeyDown} dangerouslySetInnerHTML={{ __html: html }} />
  )
})

// 代码块的「复制」、文件链接的点开。返回 true = 这一下已经处理了
export function onMarkdownClick(e: MouseEvent<HTMLElement>) {
  const t = e.target as HTMLElement
  const copy = t.closest<HTMLButtonElement>('.code-copy')
  if (copy) {
    const code = copy.closest('.code-block')?.querySelector('code')?.textContent ?? ''
    copyText(code).then(() => {
      copy.textContent = '已复制'
      setTimeout(() => (copy.textContent = '复制'), 1500)
    })
    return true
  }
  const link = t.closest<HTMLElement>('.file-link')
  if (link?.dataset.path) {
    e.preventDefault()
    openFile(link.dataset.path)
    return true
  }
  return false
}

export function onMarkdownKeyDown(e: KeyboardEvent<HTMLElement>) {
  const link = (e.target as HTMLElement).closest<HTMLElement>('.file-link')
  if (link?.dataset.path && (e.key === 'Enter' || e.key === ' ')) {
    e.preventDefault()
    openFile(link.dataset.path)
  }
}

// 代码块上色、mermaid 画成图。root 里的东西得是 lib/md.ts 的 codeBlock 那种结构；文件面板里渲染的 Markdown 也调这个
export async function enhance(root: HTMLElement, isAlive?: () => boolean) {
  renderDiagrams(root)
  const codes = root.querySelectorAll<HTMLElement>('.code-block code[class*="language-"]:not([data-hl])')
  if (!codes.length) return
  const hljs = await loadHljs()
  if (isAlive && !isAlive()) return
  codes.forEach((el) => {
    if (!el.isConnected) return
    const lang = /language-([\w+#.-]+)/.exec(el.className)?.[1]
    el.dataset.hl = '1'
    if (!lang || !hljs.getLanguage(lang) || (el.textContent?.length ?? 0) > 200_000) return
    el.innerHTML = hljs.highlight(el.textContent ?? '', { language: lang, ignoreIllegals: true }).value
  })
}
