import { useEffect, useId, useRef, useState, type FormEvent } from 'react'
import { CheckIcon, Loader2Icon, TriangleAlertIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { useData } from '@/hooks/use-data'
import { api, type CloneJob } from '@/lib/api'
import { HOST } from '@/lib/host'
import { href, navigate } from '@/lib/route'
import { cn } from '@/lib/utils'

// 「从 git 克隆项目」（../../projects_git.go）：代码在机器之间靠 git 走，新机器上要哪个项目就从 git 地址拉一份。
// 克隆在那台机器上后台跑，这里每一小会儿看一眼进度；好了就加进那台的项目列表，点一下打开

// 从地址猜项目名（和后端 repoName 一样：最后一段，去掉 .git）
export function guessName(url: string) {
  const p = url.trim().replace(/\/+$/, '')
  const tail = p.includes('://') ? p.split('/').pop() : (p.split(':').pop() ?? '').split('/').pop()
  return (tail ?? '').replace(/\.git$/, '')
}

export function CloneProjectDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  const { name: machine, refresh } = useData()
  const [url, setUrl] = useState('')
  const [name, setName] = useState('')
  const [job, setJob] = useState<CloneJob>()
  const [err, setErr] = useState('')
  const [busy, setBusy] = useState(false)
  const logRef = useRef<HTMLPreElement>(null)
  const urlId = useId()
  const nameId = useId()
  const where = machine || HOST || '这台机器'

  // 关上再打开是一张新的
  useEffect(() => {
    if (open) return
    const t = window.setTimeout(() => {
      setUrl('')
      setName('')
      setJob(undefined)
      setErr('')
    }, 200)
    return () => window.clearTimeout(t)
  }, [open])

  // 跑着的时候看进度
  useEffect(() => {
    if (job?.state !== 'running') return
    const t = window.setInterval(async () => {
      try {
        const j = await api<CloneJob>(`/api/projects/clone/${job.id}`)
        setJob(j)
        if (j.state === 'done') void refresh()
      } catch (e) {
        setErr((e as Error).message)
        setJob((j) => j && { ...j, state: 'failed', error: (e as Error).message })
      }
    }, 800)
    return () => window.clearInterval(t)
  }, [job?.id, job?.state, refresh])

  useEffect(() => {
    logRef.current?.scrollTo({ top: logRef.current.scrollHeight })
  }, [job?.log])

  async function start(e: FormEvent) {
    e.preventDefault()
    setBusy(true)
    setErr('')
    try {
      const j = await api<CloneJob>('/api/projects/clone', { method: 'POST', body: { url: url.trim(), name: name.trim() } })
      setJob(j)
      if (j.state === 'done') void refresh()
    } catch (e) {
      setErr((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  function open_() {
    if (!job) return
    onOpenChange(false)
    navigate(href.project(job.project))
  }

  const guessed = guessName(url)
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>从 git 克隆项目</DialogTitle>
          <DialogDescription>
            克隆到 {where} 上，用的是它自己配好的 git 凭据。好了以后出现在它的项目列表里。
          </DialogDescription>
        </DialogHeader>
        {!job ? (
          <form id="clone-form" onSubmit={start} className="space-y-4">
            <div className="space-y-1.5">
              <label htmlFor={urlId} className="text-sm">
                git 地址
              </label>
              <Input
                id={urlId}
                value={url}
                onChange={(e) => setUrl(e.target.value)}
                placeholder="https://github.com/you/repo.git"
                autoFocus
                autoComplete="off"
                autoCapitalize="off"
                spellCheck={false}
                className="h-9 font-mono text-xs pointer-coarse:h-10"
              />
            </div>
            <div className="space-y-1.5">
              <label htmlFor={nameId} className="text-sm">
                项目名 <span className="text-xs text-muted-foreground">放在项目根目录下的哪个目录，可以用 / 分层</span>
              </label>
              <Input
                id={nameId}
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder={guessed || 'repo'}
                autoComplete="off"
                autoCapitalize="off"
                spellCheck={false}
                className="h-9 font-mono text-xs pointer-coarse:h-10"
              />
            </div>
            {err && <p className="text-sm text-(--rc-error)">{err}</p>}
          </form>
        ) : (
          <div className="space-y-3">
            <div
              className={cn(
                'flex items-center gap-2 text-sm font-medium',
                job.state === 'done' && 'text-(--rc-done)',
                job.state === 'failed' && 'text-(--rc-error)',
              )}
              role="status"
            >
              {job.state === 'running' ? (
                <Loader2Icon className="size-4 animate-spin" />
              ) : job.state === 'done' ? (
                <CheckIcon className="size-4" strokeWidth={2.5} />
              ) : (
                <TriangleAlertIcon className="size-4" />
              )}
              {job.state === 'running'
                ? `正在克隆 ${job.project}…`
                : job.state === 'done'
                  ? job.existed
                    ? `${job.project} 本来就在，加进了项目列表`
                    : `${job.project} 克隆好了`
                  : `没克隆成：${job.error ?? ''}`}
            </div>
            {!!job.log?.length && (
              <pre ref={logRef} className="max-h-48 overflow-auto rounded-lg bg-muted/60 p-3 font-mono text-2xs leading-relaxed whitespace-pre-wrap text-muted-foreground">
                {job.log.join('\n')}
              </pre>
            )}
          </div>
        )}
        <DialogFooter>
          {!job ? (
            <>
              <Button variant="ghost" onClick={() => onOpenChange(false)}>
                取消
              </Button>
              <Button type="submit" form="clone-form" disabled={busy || !url.trim()}>
                {busy && <Loader2Icon className="animate-spin" />}
                克隆到 {where}
              </Button>
            </>
          ) : job.state === 'done' ? (
            <Button onClick={open_}>打开 {job.project}</Button>
          ) : job.state === 'failed' ? (
            <>
              <Button variant="ghost" onClick={() => onOpenChange(false)}>
                关闭
              </Button>
              <Button variant="outline" onClick={() => setJob(undefined)}>
                改一下再试
              </Button>
            </>
          ) : (
            <Button variant="ghost" onClick={() => onOpenChange(false)}>
              放到后台
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
