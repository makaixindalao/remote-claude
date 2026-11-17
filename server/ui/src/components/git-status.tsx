import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react'
import { ArrowDownIcon, ArrowUpIcon, CheckIcon, GitBranchIcon, Loader2Icon, RefreshCwIcon, TriangleAlertIcon } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { api, type GitStatus } from '@/lib/api'
import { timeAgo } from '@/lib/format'
import { HOST, onHostChange } from '@/lib/host'
import { cn } from '@/lib/utils'

// 项目页上的 git 状态（../../projects_git.go）：代码靠 git 在机器之间走，所以一眼要看到这台上的这份和远端差多少。
// 打开时先拿本地的（快），再在后台 fetch 一次远端（同一个项目两分钟内只 fetch 一次）；落后了给「拉取」（只快进）。

const FETCH_EVERY = 2 * 60_000
const fetchedAt = new Map<string, number>() // 项目 → 上次 fetch 的时间（这台机器的）
onHostChange(() => fetchedAt.clear())

export function GitBar({ project, className }: { project: string; className?: string }) {
  const [st, setSt] = useState<GitStatus>()
  const [fetching, setFetching] = useState(false)
  const [pulling, setPulling] = useState(false)
  const alive = useRef(true)
  useEffect(() => () => void (alive.current = false), [])

  const load = useCallback(
    async (fetch: boolean) => {
      const q = `/api/project/git?project=${encodeURIComponent(project)}${fetch ? '&fetch=1' : ''}`
      if (fetch) setFetching(true)
      try {
        const s = await api<GitStatus>(q)
        if (!alive.current) return
        setSt(s)
        if (fetch) fetchedAt.set(project, Date.now())
      } catch {
        // 拿不到就不显示这一条，不打扰
      } finally {
        if (fetch && alive.current) setFetching(false)
      }
    },
    [project],
  )

  useEffect(() => {
    void load(false).then(() => {
      if (Date.now() - (fetchedAt.get(project) ?? 0) > FETCH_EVERY) void load(true)
    })
  }, [load, project])

  async function pull() {
    setPulling(true)
    try {
      const r = await api<{ output: string; status: GitStatus }>('/api/project/pull', { method: 'POST', body: { project } })
      if (!alive.current) return
      setSt(r.status)
      toast.success(`已拉取到 ${r.status.head ?? '最新'}`, { description: r.status.subject })
    } catch (e) {
      toast.error('没拉成', { description: (e as Error).message, duration: 10000 })
    } finally {
      if (alive.current) setPulling(false)
    }
  }

  if (!st?.repo) return null
  const synced = !!st.upstream && st.ahead === 0 && st.behind === 0
  return (
    <div className={cn('flex flex-wrap items-center gap-x-3 gap-y-2 rounded-xl border px-4 py-3 text-sm', className)}>
      <span className="flex min-w-0 items-center gap-1.5 font-medium" title={st.remote}>
        <GitBranchIcon className="size-4 shrink-0 text-muted-foreground" />
        <span className="truncate font-mono text-xs">{st.branch || '（没在分支上）'}</span>
      </span>
      <span className="flex flex-wrap items-center gap-1.5 text-xs">
        {!st.upstream ? (
          <Chip className="bg-muted text-muted-foreground">没跟踪远端分支</Chip>
        ) : synced ? (
          <Chip className="bg-(--rc-done)/10 text-(--rc-done)" title={`和 ${st.upstream} 一致`}>
            <CheckIcon className="size-3" strokeWidth={2.5} /> 和 {st.upstream} 一致
          </Chip>
        ) : (
          <>
            {st.behind > 0 && (
              <Chip className="bg-(--rc-waiting)/12 text-(--rc-waiting)" title={`${st.upstream} 上有 ${st.behind} 个提交这里还没有`}>
                <ArrowDownIcon className="size-3" strokeWidth={2.5} /> 落后 {st.behind}
              </Chip>
            )}
            {st.ahead > 0 && (
              <Chip className="bg-(--rc-mode-auto)/10 text-(--rc-mode-auto)" title={`有 ${st.ahead} 个提交还没推到 ${st.upstream}`}>
                <ArrowUpIcon className="size-3" strokeWidth={2.5} /> 领先 {st.ahead}
              </Chip>
            )}
          </>
        )}
        {st.dirty > 0 && (
          <Chip className="bg-(--rc-mode-edits)/10 text-(--rc-mode-edits)" title="改了还没提交的文件（含新文件）">
            {st.dirty} 个没提交
          </Chip>
        )}
      </span>
      {st.subject && (
        <span className="min-w-0 flex-1 basis-48 truncate text-xs text-muted-foreground" title={`${st.head} ${st.subject}`}>
          <span className="font-mono">{st.head}</span> {st.subject}
          {st.headTime ? ` · ${timeAgo(st.headTime)}` : ''}
        </span>
      )}
      <span className="ml-auto flex shrink-0 items-center gap-1.5">
        {st.fetchError && (
          <span className="flex items-center gap-1 text-xs text-(--rc-waiting)" title={st.fetchError}>
            <TriangleAlertIcon className="size-3.5" /> 远端没连上
          </span>
        )}
        <Button
          variant="ghost"
          size="icon-sm"
          onClick={() => void load(true)}
          disabled={fetching}
          aria-label="检查远端"
          title={`检查远端（git fetch）${HOST ? `，在 ${HOST} 上` : ''}`}
          className="pointer-coarse:size-9"
        >
          <RefreshCwIcon className={cn(fetching && 'animate-spin')} />
        </Button>
        {st.behind > 0 && (
          <Button variant="outline" size="sm" onClick={() => void pull()} disabled={pulling} className="pointer-coarse:h-9">
            {pulling ? <Loader2Icon className="animate-spin" /> : <ArrowDownIcon />}
            拉取
          </Button>
        )}
      </span>
    </div>
  )
}

function Chip({ className, title, children }: { className?: string; title?: string; children: ReactNode }) {
  return (
    <span title={title} className={cn('inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 font-medium whitespace-nowrap', className)}>
      {children}
    </span>
  )
}
