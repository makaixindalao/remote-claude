import { slashed } from '@/lib/path'
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { CodeXmlIcon, CopyIcon, ExternalLinkIcon, EyeIcon, FileTextIcon, RotateCcwIcon, XIcon } from 'lucide-react'
import { toast } from 'sonner'
import { HtmlPreview, MarkdownDoc } from '@/components/doc-view'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { api } from '@/lib/api'
import { copyText } from '@/lib/clipboard'
import { closePanel } from '@/lib/file-panel'
import { langFromPath, loadHljs } from '@/lib/highlight'
import { hostPath } from '@/lib/host'
import { cn } from '@/lib/utils'

// 右侧的文件查看：面包屑路径、行号、语法高亮，带 :行号 的跳过去并高亮那一行。
// 内容来自服务端 /api/file（只读；相对路径按 cwd / 项目 / RCWEB_ROOT 找，绝对路径不限目录）。
//
// Markdown 和 HTML 默认看渲染出来的样子（components/doc-view.tsx），右上角切回带行号的原文；
// 点的是「README.md:42」这种带行号的，说明要看的是那一行，直接给原文

type FileData = { path: string; rel: string; size: number; content: string; truncated: boolean; binary: boolean }

type Kind = 'markdown' | 'html'
type Mode = 'render' | 'source'

const KIND: Record<string, Kind> = { md: 'markdown', markdown: 'markdown', mdown: 'markdown', mkd: 'markdown', mdx: 'markdown', html: 'html', htm: 'html' }
const kindOf = (path: string): Kind | undefined => KIND[/\.([^./]+)$/.exec(path)?.[1].toLowerCase() ?? '']

const LINE_H = 20 // 和下面的 leading-5 对齐，跳行用

export function FileViewer({ path, line, cwd, project }: { path: string; line?: number; cwd?: string; project?: string }) {
  const [data, setData] = useState<FileData | null>(null)
  const [error, setError] = useState('')
  const [html, setHtml] = useState<string | null>(null)
  const [mode, setMode] = useState<Mode>(line ? 'source' : 'render')
  const [preview, setPreview] = useState<{ url?: string; error?: string; seq?: number }>({})
  const [nonce, setNonce] = useState(0) // 点「刷新」加一：文件重新取，预览的页面重新载入
  const scrollRef = useRef<HTMLDivElement>(null)

  const query = useMemo(() => {
    const q = new URLSearchParams({ path })
    if (cwd) q.set('cwd', cwd)
    if (project) q.set('project', project)
    return q.toString()
  }, [path, cwd, project])

  // 刷新时旧内容先留着，新的到了再换：整块闪成骨架屏再回来，滚动位置就丢了
  useEffect(() => {
    let alive = true
    setError('')
    api<FileData>(`/api/file?${query}`)
      .then((d) => {
        if (!alive) return
        setHtml(null)
        setData(d)
      })
      .catch((e) => alive && setError(e.message))
    return () => {
      alive = false
    }
  }, [query, nonce])

  const kind = kindOf(data?.path ?? path)
  const rendered = !!kind && mode === 'render'

  // 同一个文件又被点了一次、这回带着行号：切到原文去看那一行
  useEffect(() => {
    if (line) setMode('source')
  }, [line])

  // HTML 的预览地址要另外换（带令牌的，见 ../../preview.go）。要看渲染了才去换
  const wantPreview = kind === 'html' && rendered && !!data && !data.binary
  useEffect(() => {
    if (!wantPreview) return
    let alive = true
    api<{ url?: string }>(`/api/preview?${query}`)
      // seq 跟着地址一起换：iframe 等新地址到了才重新载入，不会先拿旧地址白载一遍
      .then((r) => alive && setPreview(r.url ? { url: hostPath(r.url), seq: nonce } : { error: '这台机器上的 rcweb 还不会预览 HTML，更新它之后再试' }))
      .catch((e) => alive && setPreview({ error: e.message }))
    return () => {
      alive = false
    }
  }, [wantPreview, query, nonce])

  // 高亮放到下一拍：大文件先把纯文本显示出来
  useEffect(() => {
    if (!data || data.binary || rendered || data.content.length > 300_000) return
    const lang = langFromPath(data.path)
    if (!lang) return
    let alive = true
    loadHljs().then((hljs) => {
      if (alive && hljs.getLanguage(lang)) setHtml(hljs.highlight(data.content, { language: lang, ignoreIllegals: true }).value)
    })
    return () => {
      alive = false
    }
  }, [data, rendered])

  const lines = useMemo(() => (data ? data.content.split('\n').length : 0), [data])

  useLayoutEffect(() => {
    if (data && line && !rendered && scrollRef.current) scrollRef.current.scrollTop = Math.max(0, (line - 6) * LINE_H)
  }, [data, line, rendered])

  const crumbs = slashed(data?.rel ?? path).split('/').filter(Boolean)
  const name = crumbs.pop() ?? path
  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="@container/file flex h-11 shrink-0 items-center gap-2 border-b pr-2 pl-3.5 text-xs text-muted-foreground">
        <FileTextIcon className="size-3.5 shrink-0" />
        {/* 放不下时先收目录（从左边裁），文件名留到最后才截 */}
        <div className="flex min-w-0 flex-1 items-center gap-1" title={data?.path ?? path}>
          {crumbs.length > 0 && (
            <span className="flex min-w-0 shrink-[999] justify-end gap-1 overflow-hidden whitespace-nowrap">
              {crumbs.map((c, i) => (
                <span key={i} className="shrink-0">
                  {c}
                  <span className="ml-1 opacity-50">/</span>
                </span>
              ))}
            </span>
          )}
          <span className="min-w-0 truncate font-medium text-foreground">{name}</span>
          {line && !rendered && <span className="shrink-0 font-mono">:{line}</span>}
        </div>
        {kind && <ModeToggle mode={mode} onChange={setMode} />}
        <div className="flex shrink-0 items-center gap-0.5">
          {rendered && preview.url && (
            <Button size="icon-xs" variant="ghost" aria-label="在新标签页打开" title="在新标签页打开" asChild>
              <a href={preview.url} target="_blank" rel="noopener noreferrer">
                <ExternalLinkIcon />
              </a>
            </Button>
          )}
          <Button size="icon-xs" variant="ghost" aria-label="刷新" title="重新读取文件" onClick={() => setNonce((n) => n + 1)}>
            <RotateCcwIcon />
          </Button>
          <Button
            size="icon-xs"
            variant="ghost"
            aria-label="复制路径"
            title="复制路径"
            onClick={() => copyText(data?.path ?? path).then(() => toast.success('路径已复制'))}
          >
            <CopyIcon />
          </Button>
          <Button size="icon-xs" variant="ghost" aria-label="关闭文件" title="关闭" onClick={closePanel}>
            <XIcon />
          </Button>
        </div>
      </div>

      {error && <p className="p-4 text-sm text-destructive">{error}</p>}
      {!data && !error && (
        <div className="space-y-2 p-4">
          {[0, 1, 2, 3, 4].map((i) => (
            <Skeleton key={i} className="h-4" style={{ width: `${40 + ((i * 17) % 50)}%` }} />
          ))}
        </div>
      )}
      {data?.binary && <p className="p-4 text-sm text-muted-foreground">二进制文件（{data.size} 字节），不显示内容。</p>}
      {data && !data.binary && rendered && kind === 'markdown' && (
        <MarkdownDoc text={data.content} path={data.path} cwd={cwd} project={project} truncated={data.truncated} />
      )}
      {data && !data.binary && rendered && kind === 'html' && (
        <>
          {preview.error && <p className="p-4 text-sm text-destructive">预览不了：{preview.error}。右上角切到「原文」还能看。</p>}
          {preview.url && <HtmlPreview key={preview.seq} url={preview.url} title={name} />}
        </>
      )}
      {data && !data.binary && !rendered && (
        <div ref={scrollRef} className="relative min-h-0 flex-1 overflow-auto font-mono text-xs leading-5">
          {line && line <= lines && (
            <div className="pointer-events-none absolute right-0 left-0 bg-primary/10" style={{ top: 8 + (line - 1) * LINE_H, height: LINE_H }} />
          )}
          <div className="flex min-w-max py-2">
            <pre className="sticky left-0 shrink-0 bg-background pr-3 pl-3 text-right text-muted-foreground/60 select-none">
              {Array.from({ length: lines }, (_, i) => i + 1).join('\n')}
            </pre>
            {html !== null ? <pre className="pr-6" dangerouslySetInnerHTML={{ __html: html }} /> : <pre className="pr-6">{data.content}</pre>}
          </div>
          {data.truncated && <p className="px-4 pb-3 font-sans text-xs text-muted-foreground">文件太大，只显示了开头一部分。</p>}
        </div>
      )}
    </div>
  )
}

const MODES = [
  ['render', '渲染', EyeIcon],
  ['source', '原文', CodeXmlIcon],
] as const

// 渲染 / 原文。面板窄的时候只留图标（@container/file 看的是标题这一行的宽度）
function ModeToggle({ mode, onChange }: { mode: Mode; onChange: (m: Mode) => void }) {
  return (
    <div role="radiogroup" aria-label="怎么显示" className="inline-flex shrink-0 gap-0.5 rounded-lg border p-0.5">
      {MODES.map(([value, label, Icon]) => (
        <button
          key={value}
          type="button"
          role="radio"
          aria-checked={mode === value}
          aria-label={label}
          title={value === 'render' ? '看渲染出来的样子' : '看带行号的原文'}
          onClick={() => onChange(value)}
          className={cn(
            'flex h-6 items-center gap-1.5 rounded-md px-2 text-muted-foreground outline-none hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring/60 pointer-coarse:h-7 @md/file:px-2.5',
            mode === value && 'bg-muted font-medium text-foreground [&_svg]:text-primary',
          )}
        >
          <Icon className="size-3.5 shrink-0" />
          <span className="hidden @md/file:inline">{label}</span>
        </button>
      ))}
    </div>
  )
}
