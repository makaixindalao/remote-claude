import { useEffect, useRef, useState } from 'react'
import { ChevronDownIcon, ChevronRightIcon, GitCompareArrowsIcon, RotateCcwIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { DiffStat, DiffView } from '@/components/diff-view'
import { api, type DiffSummary, type FileChange } from '@/lib/api'
import { cn } from '@/lib/utils'

// 按提交区间（base..head）或当前工作区查看工作流代码改动，复用现有 DiffView 渲染器
export function WorkflowCommitDiff({ project, base, head, cwd }: { project: string; base?: string; head?: string; cwd?: string }) {
  const [summary, setSummary] = useState<DiffSummary | null>(null)
  const [error, setError] = useState('')
  const [open, setOpen] = useState<Record<string, boolean>>({})
  const [files, setFiles] = useState<Record<string, FileChange>>({})
  const [loadingFile, setLoadingFile] = useState<Record<string, boolean>>({})
  const [nonce, setNonce] = useState(0)
  const reqGenRef = useRef(0)

  const hasRange = Boolean(base && head && base !== head)

  function buildBaseQuery(): URLSearchParams {
    const q = new URLSearchParams({ project })
    // 有提交区间时优先按主仓库对象库查询（合入清理 worktree 后仍可查看历史提交）；仅工作区实时 Diff 传 cwd
    if (hasRange) {
      q.set('base', base!)
      q.set('head', head!)
    } else if (cwd) {
      q.set('cwd', cwd)
    }
    return q
  }

  useEffect(() => {
    const myGen = ++reqGenRef.current
    if (!hasRange && !cwd) {
      setSummary({ root: '', branch: '', files: [] })
      setError('')
      return
    }
    setSummary(null)
    setError('')
    setOpen({})
    setFiles({})
    setLoadingFile({})
    const q = buildBaseQuery()
    api<DiffSummary>(`/api/diff?${q}`)
      .then((res) => {
        if (reqGenRef.current !== myGen) return
        setSummary(res)
        if (!res.notRepo && res.files.length > 0 && res.files.length <= 4) {
          // 文件很少时自动展开第一个，省一次点击
          const first = res.files[0]
          void loadFileDetail(first, myGen, q)
        }
      })
      .catch((e) => {
        if (reqGenRef.current !== myGen) return
        setError(e instanceof Error ? e.message : String(e))
      })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [project, base, head, cwd, hasRange, nonce])

  async function loadFileDetail(f: FileChange, myGen: number, baseQuery: URLSearchParams) {
    setOpen((p) => ({ ...p, [f.path]: true }))
    setLoadingFile((p) => ({ ...p, [f.path]: true }))
    try {
      const q = new URLSearchParams(baseQuery)
      q.set('path', f.path)
      if (f.oldPath) q.set('oldPath', f.oldPath)
      if (f.status) q.set('status', f.status)
      const detail = await api<FileChange>(`/api/diff/file?${q}`)
      if (reqGenRef.current !== myGen) return
      setFiles((p) => ({ ...p, [f.path]: detail }))
    } catch {
      /* keep collapsed */
    } finally {
      if (reqGenRef.current === myGen) {
        setLoadingFile((p) => ({ ...p, [f.path]: false }))
      }
    }
  }

  async function toggleFile(f: FileChange) {
    const nextOpen = !open[f.path]
    setOpen((p) => ({ ...p, [f.path]: nextOpen }))
    if (!nextOpen || files[f.path]) return
    await loadFileDetail(f, reqGenRef.current, buildBaseQuery())
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex items-center justify-between gap-2 border-b px-3.5 py-2 text-xs text-muted-foreground">
        <div className="flex min-w-0 items-center gap-1.5">
          <GitCompareArrowsIcon className="size-3.5 shrink-0" />
          {hasRange ? (
            <span className="truncate font-mono tabular-nums text-foreground">
              {base!.slice(0, 8)}..{head!.slice(0, 8)}
            </span>
          ) : (
            <span className="truncate">当前工作区改动</span>
          )}
          {summary && !summary.notRepo && <span className="shrink-0 tabular-nums">· {summary.files.length} 个文件</span>}
        </div>
        <Button variant="ghost" size="icon-xs" aria-label="刷新 Diff" onClick={() => setNonce((n) => n + 1)}>
          <RotateCcwIcon className="size-3.5" />
        </Button>
      </div>

      <div className="min-h-0 flex-1 overflow-y-auto p-3">
        {error && <p className="rounded-lg border border-(--rc-error)/30 bg-(--rc-error)/5 px-3 py-2 text-xs text-(--rc-error)">{error}</p>}
        {!error && summary?.notRepo && (
          <p className="rounded-lg border border-(--rc-waiting)/35 bg-(--rc-waiting)/6 px-3 py-2 text-xs text-(--rc-waiting)">
            无法读取 Diff：{summary.notRepo}
          </p>
        )}
        {!error && !summary && (
          <div className="space-y-2">
            <Skeleton className="h-9 rounded-lg" />
            <Skeleton className="h-9 rounded-lg" />
          </div>
        )}
        {!error && summary && !summary.notRepo && summary.files.length === 0 && (
          <p className="py-10 text-center text-xs text-muted-foreground">当前提交范围内暂无文件改动</p>
        )}
        {summary && !summary.notRepo && summary.files.length > 0 && (
          <div className="space-y-2">
            {summary.files.map((f) => {
              const isOpen = !!open[f.path]
              const detail = files[f.path]
              return (
                <div key={f.path} className="overflow-hidden rounded-xl border bg-card">
                  <button
                    type="button"
                    onClick={() => void toggleFile(f)}
                    className="flex w-full items-center gap-2 px-3 py-2 text-left text-xs transition-colors hover:bg-muted/50"
                  >
                    {isOpen ? <ChevronDownIcon className="size-3.5 shrink-0 text-muted-foreground" /> : <ChevronRightIcon className="size-3.5 shrink-0 text-muted-foreground" />}
                    <span className="min-w-0 flex-1 truncate font-mono text-foreground">{f.path}</span>
                    {f.status && (
                      <span className={cn('shrink-0 rounded-full px-1.5 py-0.5 text-[10px] font-medium', f.status === 'delete' ? 'bg-(--rc-error)/10 text-(--rc-error)' : 'bg-muted text-muted-foreground')}>
                        {f.status}
                      </span>
                    )}
                    <DiffStat add={f.add} del={f.del} />
                  </button>
                  {isOpen && (
                    <div className="border-t bg-background/60 p-2">
                      {loadingFile[f.path] ? (
                        <Skeleton className="h-24 rounded-md" />
                      ) : detail?.binary ? (
                        <p className="px-2 py-3 text-xs text-muted-foreground">二进制文件，暂不展示逐行差异</p>
                      ) : detail?.hunks?.length ? (
                        <DiffView hunks={detail.hunks} path={f.path} />
                      ) : (
                        <p className="px-2 py-3 text-xs text-muted-foreground">无文本差异</p>
                      )}
                    </div>
                  )}
                </div>
              )
            })}
          </div>
        )}
      </div>
    </div>
  )
}
