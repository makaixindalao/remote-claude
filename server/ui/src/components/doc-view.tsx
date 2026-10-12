import { useEffect, useRef, useState, type MouseEvent } from 'react'
import { Skeleton } from '@/components/ui/skeleton'
import { enhance, onMarkdownClick, onMarkdownKeyDown } from '@/components/markdown'

// 右侧文件面板里「渲染」出来的样子：Markdown 排成一篇文档，HTML 放进沙箱里的 iframe 跑。
// 切回「原文」是 file-viewer.tsx 里带行号的那个。

type DocLib = typeof import('@/lib/doc')

// Markdown 文件。解析、清洗在 lib/doc.ts（按需加载）；代码高亮、mermaid、复制、点文件名打开和对话里是同一套
export function MarkdownDoc({ text, path, cwd, project, truncated }: { text: string; path: string; cwd?: string; project?: string; truncated?: boolean }) {
  const ref = useRef<HTMLDivElement>(null)
  const lib = useRef<DocLib>(null)
  const [ready, setReady] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    let alive = true
    import('@/lib/doc')
      .then((doc) => {
        const root = ref.current
        if (!alive || !root) return
        lib.current = doc
        root.replaceChildren(doc.renderDoc(text, { path, cwd, project }))
        enhance(root)
        setReady(true)
      })
      .catch((e) => alive && setError(e instanceof Error ? e.message : String(e)))
    return () => {
      alive = false
    }
  }, [text, path, cwd, project])

  // 「#安装」这种文内链接：滚到那个标题。不拦的话地址栏的 # 一变，页面就被路由带走了
  const onClick = (e: MouseEvent<HTMLDivElement>) => {
    if (onMarkdownClick(e)) return
    const href = (e.target as HTMLElement).closest('a')?.getAttribute('href')
    if (!href?.startsWith('#')) return
    e.preventDefault()
    const calm = matchMedia('(prefers-reduced-motion: reduce)').matches
    if (ref.current) lib.current?.anchorTarget(ref.current, href)?.scrollIntoView({ block: 'start', behavior: calm ? 'auto' : 'smooth' })
  }

  return (
    <div className="min-h-0 flex-1 overflow-auto">
      {error && <p className="p-5 text-sm text-destructive">渲染不出来：{error}。右上角切到「原文」还能看。</p>}
      {!ready && !error && (
        <div className="mx-auto max-w-3xl space-y-3 px-6 py-7">
          <Skeleton className="h-7 w-2/5" />
          {[92, 84, 96, 60].map((w) => (
            <Skeleton key={w} className="h-4" style={{ width: `${w}%` }} />
          ))}
        </div>
      )}
      <div ref={ref} className="markdown doc" onClick={onClick} onKeyDown={onMarkdownKeyDown} />
      {ready && truncated && <p className="mx-auto max-w-3xl px-6 pb-8 text-xs text-muted-foreground">文件太大，只渲染了开头一部分。</p>}
    </div>
  )
}

// HTML 文件。url 是服务端给的带令牌的预览地址（../../preview.go）：页面在沙箱里，没有 allow-same-origin，
// 脚本照跑，但碰不到 rcweb 的登录态和接口，也不能把外面这层页面导航走。底色固定白的，和在浏览器里直接打开一样
export function HtmlPreview({ url, title }: { url: string; title: string }) {
  return (
    <iframe
      src={url}
      title={title}
      sandbox="allow-scripts allow-forms allow-modals allow-popups allow-popups-to-escape-sandbox allow-downloads"
      referrerPolicy="no-referrer"
      className="min-h-0 w-full flex-1 border-0 bg-white"
    />
  )
}
