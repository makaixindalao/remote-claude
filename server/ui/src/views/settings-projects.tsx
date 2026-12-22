import { useEffect, useId, useRef, useState, type FormEvent } from 'react'
import { EyeIcon, EyeOffIcon, FolderGit2Icon, FolderIcon, FolderXIcon, Loader2Icon, PencilIcon, PlusIcon, Trash2Icon, XIcon } from 'lucide-react'
import { toast } from 'sonner'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Skeleton } from '@/components/ui/skeleton'
import { CloneProjectDialog } from '@/components/clone-project'
import { liveByProject } from '@/components/project-picker'
import { SettingsSection as Section } from '@/components/settings-section'
import { StatusDot } from '@/components/state-dot'
import { TitleInput } from '@/components/title-input'
import { useData } from '@/hooks/use-data'
import { api, projectLabel, type Project } from '@/lib/api'
import { timeAgo } from '@/lib/format'
import { HOST } from '@/lib/host'
import { href, navigate } from '@/lib/route'
import { cn } from '@/lib/utils'

// 设置页的「项目」：这台机器上的项目新建、改名、删除（../../../projects_manage.go）、隐藏 / 显示（../../../projects.go 的 handleProjectHide）。
// 改名只改页面上显示的名称，目录不动，在哪儿都能改（侧栏、首页的「…」，项目页的标题）；这里写上原来的目录名。
// 隐藏随时能改回来，点了就做；删除要选目录留不留，在框里问一句。
// 「归档」是会话的事（../../../state.go），项目没有这个状态：不想看见就隐藏

type Live = { running: number; waiting: number }
type Created = { name: string; path: string; existed: boolean }

const createProject = (name: string) => api<Created>('/api/projects', { method: 'POST', body: { name } })

export function ProjectSettings() {
  const { projects, tmux, loaded, offline, name, root, hideProject, renameProject } = useData()
  const [creating, setCreating] = useState(false)
  const [cloneOpen, setCloneOpen] = useState(false)
  const [deleting, setDeleting] = useState<Project>()
  const here = name || HOST || '这台机器'

  if (offline) return <p className="text-sm text-muted-foreground">{here} 没连着，等它连上来再管它的项目。</p>

  const shown = projects.filter((p) => !p.hidden)
  const hidden = projects.filter((p) => p.hidden)
  const live = liveByProject(projects, tmux)
  const rows = (list: Project[]) => (
    <ul className="divide-y rounded-xl border">
      {list.map((p) => (
        <ProjectRow
          key={p.name}
          p={p}
          live={live.get(p.name)}
          onRename={(title) => void renameProject(p.name, title)}
          onHide={() => void hideProject(p.name, !p.hidden)}
          onDelete={() => setDeleting(p)}
        />
      ))}
    </ul>
  )

  return (
    <>
      <Section
        title="项目"
        desc={
          root ? (
            <>
              都在 {here} 的 <span className="font-mono break-all">{root}</span> 下面
            </>
          ) : undefined
        }
        action={
          !creating && (
            <>
              <Button variant="outline" size="sm" onClick={() => setCloneOpen(true)} title="从 git 地址克隆一份">
                <FolderGit2Icon /> <span className="max-sm:sr-only">从 git 克隆</span>
              </Button>
              <Button variant="cta" size="sm" onClick={() => setCreating(true)}>
                <PlusIcon /> 新建项目
              </Button>
            </>
          )
        }
      >
        {creating && <CreateProject root={root} here={here} onClose={() => setCreating(false)} />}
        {!loaded ? (
          <div className="space-y-2">
            {[0, 1, 2].map((i) => (
              <Skeleton key={i} className="h-16 rounded-xl" />
            ))}
          </div>
        ) : shown.length > 0 ? (
          rows(shown)
        ) : (
          !creating && (
            <div className="rounded-xl border border-dashed px-5 py-8 text-center text-sm text-muted-foreground">
              {hidden.length ? '项目都隐藏了，在下面点「显示」放回来。' : '还没有项目。点「新建项目」，目录会一起建好。'}
            </div>
          )
        )}
      </Section>
      {hidden.length > 0 && (
        <Section title="已隐藏" desc="侧栏、首页和选项目的地方不列它们；目录、会话和在跑的对话都照旧。">
          {rows(hidden)}
        </Section>
      )}
      <CloneProjectDialog open={cloneOpen} onOpenChange={setCloneOpen} />
      <DeleteProject p={deleting} root={root} onClose={() => setDeleting(undefined)} />
    </>
  )
}

function ProjectRow({
  p,
  live,
  onRename,
  onHide,
  onDelete,
}: {
  p: Project
  live?: Live
  onRename: (title: string) => void
  onHide: () => void
  onDelete: () => void
}) {
  const [editing, setEditing] = useState(false)
  const label = projectLabel(p)
  const Icon = p.exists ? FolderIcon : FolderXIcon
  const HideIcon = p.hidden ? EyeIcon : EyeOffIcon
  const meta = [
    p.sessions ? `${p.sessions} 个会话` : p.archived ? '' : '还没有会话',
    p.archived > 0 && `${p.archived} 个会话已归档`,
    p.lastActive > 0 && `${timeAgo(p.lastActive)}用过`,
  ].filter(Boolean)
  return (
    <li className="flex items-center gap-3.5 px-4 py-3.5">
      <Icon className={cn('size-5 shrink-0', p.exists ? 'text-muted-foreground' : 'text-(--rc-waiting)')} />
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1">
          {editing ? (
            <TitleInput value={label} project={p.name} onSave={onRename} onClose={() => setEditing(false)} className="max-w-96 font-medium" />
          ) : (
            <a
              href={href.project(p.name)}
              title={p.path}
              className={cn('min-w-0 font-medium break-words underline-offset-4 hover:underline', p.hidden && 'text-muted-foreground')}
            >
              {label}
            </a>
          )}
          {!p.exists && <span className="text-xs font-medium text-(--rc-waiting)">目录不存在</span>}
          {!!live?.waiting && (
            <span className="flex items-center gap-1.5 text-xs font-medium text-(--rc-waiting)">
              <StatusDot status="waiting" /> 等你 {live.waiting}
            </span>
          )}
          {!!live?.running && (
            <span className="flex items-center gap-1.5 text-xs font-medium text-(--rc-running)">
              <StatusDot status="running" /> 在跑 {live.running}
            </span>
          )}
        </div>
        <div className="mt-0.5 text-xs text-muted-foreground tabular-nums">
          {/* 改过名称的写上是哪个目录 */}
          {p.title && (
            <>
              <span className="font-mono break-all">{p.name}</span> ·{' '}
            </>
          )}
          {meta.join(' · ')}
        </div>
      </div>
      {/* 手机上放不下：改名时这排按钮先让出位置 */}
      <div className={cn('flex shrink-0 items-center gap-1', editing && 'max-sm:hidden')}>
        <Button
          variant="ghost"
          size="icon-sm"
          onClick={() => setEditing(true)}
          aria-label={`重命名 ${label}`}
          title="重命名"
          // 正在改的时候点它：先失焦存下，再点就又打开了，干脆收起来
          className={cn('text-muted-foreground', editing && 'invisible')}
        >
          <PencilIcon />
        </Button>
        <Button variant="ghost" size="sm" onClick={onHide} aria-label={`${p.hidden ? '显示' : '隐藏'} ${label}`}>
          <HideIcon /> <span className="max-sm:hidden">{p.hidden ? '显示' : '隐藏'}</span>
        </Button>
        <Button
          variant="ghost"
          size="icon-sm"
          onClick={onDelete}
          aria-label={`删除 ${label}`}
          title="删除"
          className="text-muted-foreground hover:bg-destructive/10 hover:text-destructive"
        >
          <Trash2Icon />
        </Button>
      </div>
    </li>
  )
}

function CreateProject({ root, here, onClose }: { root: string; here: string; onClose: () => void }) {
  const { refresh } = useData()
  const [name, setName] = useState('')
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const id = useId()
  const trimmed = name.trim()
  const typed = trimmed.replace(/\/+$/, '')
  const base = root.replace(/\/+$/, '')
  const relHint = base && typed.startsWith(`${base}/`) ? typed.slice(base.length + 1).replace(/^\/+/, '') : ''
  const absErr = trimmed.startsWith('/')
    ? relHint
      ? `项目名不能以 / 开头；要添加已有目录，请直接填 ${relHint}`
      : '项目名不能以 / 开头，请填相对根目录的路径'
    : ''
  const shownErr = err || absErr

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (!typed || absErr) return
    setBusy(true)
    setErr('')
    try {
      const r = await createProject(typed)
      toast.success(r.existed ? `${r.name} 的目录本来就有，加进了列表` : `已新建 ${r.name}`, {
        description: r.path,
        action: { label: '打开', onClick: () => navigate(href.project(r.name)) },
      })
      void refresh()
      onClose()
    } catch (e) {
      setErr((e as Error).message)
      setBusy(false)
    }
  }

  return (
    <div className="animate-in rounded-xl border bg-muted/30 p-4 duration-300 ease-out-expo fade-in-0 slide-in-from-top-1 md:p-5">
      <div className="mb-3 flex items-center gap-2">
        <h3 className="flex-1 text-sm font-medium">新建项目</h3>
        <Button variant="ghost" size="icon-sm" aria-label="收起" onClick={onClose} className="-my-1 -mr-1.5">
          <XIcon />
        </Button>
      </div>
      <form onSubmit={submit} className="space-y-2">
        <label htmlFor={id} className="text-xs text-muted-foreground">
          项目名，也是目录名；可以用 / 分层
        </label>
        <div className="flex flex-col gap-2 sm:flex-row">
          <Input
            id={id}
            value={name}
            onChange={(e) => {
              setName(e.target.value)
              setErr('')
            }}
            placeholder="比如 my-app、tool/my-app"
            autoFocus
            autoComplete="off"
            autoCapitalize="off"
            spellCheck={false}
            aria-invalid={!!shownErr || undefined}
            aria-describedby={`${id}-note`}
            className="font-mono sm:flex-1"
          />
          <Button type="submit" disabled={busy || !typed || !!absErr}>
            {busy && <Loader2Icon className="animate-spin" />}
            新建
          </Button>
        </div>
        <p id={`${id}-note`} role={shownErr ? 'alert' : undefined} className={cn('text-xs break-words', shownErr ? 'text-(--rc-error)' : 'text-muted-foreground')}>
          {shownErr || (
            <>
              会在 {here} 上建好目录{' '}
              <span className="font-mono break-all">
                {root}/{typed || '…'}
              </span>
              ；已经有这个目录就直接加进列表
            </>
          )}
        </p>
      </form>
    </div>
  )
}

function DeleteProject({ p, root, onClose }: { p?: Project; root: string; onClose: () => void }) {
  const { deleteProject, refresh } = useData()
  const [shown, setShown] = useState(p) // 关上以后内容留着：退场动画里还要画
  const [trash, setTrash] = useState(false)
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const action = useRef<HTMLButtonElement>(null)
  useEffect(() => {
    if (!p) return
    setShown(p)
    setTrash(false)
    setErr('')
  }, [p])

  async function undo(p: Project) {
    try {
      await createProject(p.name)
      toast.success(`${projectLabel(p)} 加回来了`)
    } catch (e) {
      toast.error(`没加回来：${(e as Error).message}`)
    }
    void refresh()
  }

  async function submit() {
    if (!p || busy) return
    setBusy(true)
    setErr('')
    try {
      const dest = await deleteProject(p.name, trash)
      if (dest) toast.success(`已删除 ${projectLabel(p)}`, { description: `目录在 ${dest}` })
      // 目录本来就没了的，加回来会凭空建一个，不给撤销
      else toast.success(`已从列表移除 ${projectLabel(p)}`, { action: p.exists ? { label: '撤销', onClick: () => void undo(p) } : undefined })
      onClose()
    } catch (e) {
      setErr((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  const close = () => !busy && onClose()
  return (
    <AlertDialog open={!!p} onOpenChange={(o) => !o && close()}>
      <AlertDialogContent
        overlay={{ onClick: close }}
        onOpenAutoFocus={(e) => {
          e.preventDefault()
          action.current?.focus({ preventScroll: true })
        }}
      >
        <AlertDialogHeader>
          <AlertDialogTitle>删除项目？</AlertDialogTitle>
          <div className="rounded-lg bg-muted px-3 py-2">
            <p className="font-medium break-words">{shown && projectLabel(shown)}</p>
            <p className="font-mono text-xs break-all text-muted-foreground">{shown?.path}</p>
          </div>
          <AlertDialogDescription>
            {trash
              ? '整个目录一起挪走，没提交、没推送的改动也在里面。会话记录不动。'
              : shown?.exists
                ? '只是不再列出来，目录和会话记录都不动；以后用同一个目录名新建就加回来了。'
                : '目录已经不在了，这里把它从列表里去掉；会话记录不动。'}
          </AlertDialogDescription>
        </AlertDialogHeader>
        {shown?.exists && (
          <label className="flex cursor-pointer items-start gap-3 rounded-lg border px-3 py-2.5 transition-colors hover:bg-muted/50 has-data-[state=checked]:border-destructive/40 has-data-[state=checked]:bg-destructive/5">
            <Checkbox checked={trash} onCheckedChange={(v) => setTrash(v === true)} disabled={busy} className="mt-0.5" />
            <span className="min-w-0">
              同时把目录移到回收站
              <span className="mt-0.5 block text-xs text-muted-foreground">
                放进 <span className="font-mono break-all">{root}/.rcweb-trash</span>，要找回来挪回去就行
              </span>
            </span>
          </label>
        )}
        {err && (
          <p role="alert" className="text-sm break-words text-(--rc-error)">
            {err}
          </p>
        )}
        <AlertDialogFooter>
          <AlertDialogCancel disabled={busy}>取消</AlertDialogCancel>
          <AlertDialogAction
            ref={action}
            disabled={busy}
            className={trash ? 'bg-destructive text-primary-foreground hover:bg-destructive/85 focus-visible:border-destructive focus-visible:ring-destructive/30' : undefined}
            onClick={(e) => {
              e.preventDefault() // 成了才关：没删成的原因写在框里
              void submit()
            }}
            onKeyDown={(e) => e.repeat && e.preventDefault()}
          >
            {busy && <Loader2Icon className="animate-spin" />}
            {trash ? '删除并移走目录' : '从列表移除'}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  )
}
