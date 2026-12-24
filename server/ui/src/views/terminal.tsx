import { inDir } from '@/lib/path'
import { useEffect, useRef, useState } from 'react'
import { toast } from 'sonner'
import { EllipsisVerticalIcon, MessageSquareIcon, PaperclipIcon, PencilIcon, RotateCcwIcon, XIcon } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { HealthChips, HealthMark } from '@/components/agent-health'
import { DropOverlay, useFileDrop } from '@/components/attachments'
import { PageHeader } from '@/components/page-header'
import { useRenaming } from '@/components/title-input'
import { StatusDot, statusLabel } from '@/components/state-dot'
import { TerminalPane, termStatusLabel, type TerminalHandle, type TermStatus } from '@/components/terminal-pane'
import { useData } from '@/hooks/use-data'
import { isChat } from '@/lib/api'
import { MAX_FILE, pastedName, uploadFile } from '@/lib/attachments'
import { agentOf } from '@/lib/agents'
import { statusText } from '@/lib/palette'
import { usePane } from '@/lib/panes'
import { href } from '@/lib/route'
import { cn } from '@/lib/utils'

// 整页终端：tmux 会话里跑着 Claude TUI（或 codex / grok / shell），所有交互命令都能用。
// rcweb 起的 claude（挂着 hooks）同时也是网页对话，右上角「对话」切回去 —— 两边是同一个 TUI。
// 这个页面在前台时，claude 要批准的工具在 TUI 里问，不挂到对话页上（见 ../../chat.go 的 termVisible）。
// 文件：点回形针、粘贴截图、拖进窗口都行 —— 先传到服务器，再把服务器上的路径打进终端，
// claude 看到图片路径会当成图片附上
export function TermView({ session, project, mode, resume, newId }: { session: string; project?: string; mode?: string; resume?: string; newId?: string }) {
  const [status, setStatus] = useState<TermStatus>('connecting')
  const [sig, setSig] = useState(0)
  const pane = useRef<TerminalHandle>(null)
  const pick = useRef<HTMLInputElement>(null)
  const { tmux, projects, closeChat, closeTerminal, renameSession, projectName } = useData()
  const renaming = useRenaming()
  const here = usePane() // 分着栏（lib/panes.ts）时这一页只是其中一栏
  const t = tmux.find((x) => x.name === session)
  // 认出了会话的 codex / grok：能跳到它的会话记录（归哪个项目按目录算，嵌套的归里面那个）
  const owner = t?.sessionId && !isChat(t) ? projects.filter((p) => inDir(p.path, t.path)).sort((a, b) => b.path.length - a.path.length)[0] : undefined
  const upload = useUploadToTerminal(pane)
  const dragging = useFileDrop(upload)
  usePastedFiles(upload, here.active)

  return (
    <>
      <PageHeader
        title={t?.title || session}
        subtitle={[t?.title && session, project && projectName(project)].filter(Boolean).join(' · ')}
        // 认出了会话的 CLI 才有名称可改（普通终端显示的是 tmux 会话名）
        rename={t?.sessionId ? { value: t.title ?? '', ...renaming, onSave: (title) => renameSession(t.sessionId!, title) } : undefined}
      >
        {/* codex / grok：模型、上下文和限额用了多少，有毛病写原因（窄屏上、分栏里窄的那一栏只留一个小三角） */}
        <HealthChips health={t?.health} className={cn('hidden max-w-80', !here.compact && 'lg:flex')} />
        <HealthMark health={t?.health} className={cn(!here.compact && 'lg:hidden')} />
        {t?.status && (
          <Badge variant="outline" className="max-w-56 gap-1.5" title={[t.doing, t.detail].filter(Boolean).join('\n')}>
            <StatusDot status={t.status} agent={agentOf(t.agent)} />
            <span className={cn('hidden shrink-0 @2xl/header:inline', statusText[t.status])}>{statusLabel[t.status]}</span>
            {t.doing && <span className="hidden truncate text-muted-foreground @4xl/header:inline">{t.doing}</span>}
          </Badge>
        )}
        <Badge variant="outline" className="gap-1.5" title={termStatusLabel[status]}>
          <span className={`size-2 rounded-full ${status === 'open' ? 'bg-emerald-500' : status === 'connecting' || status === 'retrying' ? 'animate-pulse bg-amber-500' : 'bg-muted-foreground/40'}`} />
          <span className={cn(here.compact && 'sr-only @md/header:not-sr-only')}>{termStatusLabel[status]}</span>
        </Badge>
        {t && isChat(t) && (
          <Button size="sm" asChild>
            <a href={href.chat(session)} aria-label="切到对话">
              <MessageSquareIcon /> <span className="hidden @2xl/header:inline">对话</span>
            </a>
          </Button>
        )}
        <Button size="sm" variant="outline" onClick={() => pick.current?.click()} aria-label="上传文件">
          <PaperclipIcon /> <span className="hidden @2xl/header:inline">上传</span>
        </Button>
        <input
          ref={pick}
          type="file"
          multiple
          hidden
          onChange={(e) => {
            const files = Array.from(e.target.files ?? [])
            e.target.value = '' // 同一个文件再选一次也要触发
            if (files.length) upload(files)
          }}
        />
        <Button size="sm" variant="outline" onClick={() => setSig((n) => n + 1)} aria-label="重新连接">
          <RotateCcwIcon /> <span className="hidden @2xl/header:inline">重新连接</span>
        </Button>
        {/* 关掉这个 tmux 会话（里面的程序一起结束）；是对话的话会话记录还在 */}
        {t && (
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon-sm" aria-label="终端操作">
                <EllipsisVerticalIcon />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" onCloseAutoFocus={renaming.onMenuClosed}>
              {t.sessionId && (
                <DropdownMenuItem onClick={renaming.fromMenu}>
                  <PencilIcon /> 重命名
                </DropdownMenuItem>
              )}
              {owner && (
                <DropdownMenuItem asChild>
                  <a href={href.session(owner.name, t.sessionId!, agentOf(t.agent))}>查看会话记录</a>
                </DropdownMenuItem>
              )}
              <DropdownMenuItem variant="destructive" onClick={() => (isChat(t) ? closeChat(t) : closeTerminal(t)).then((ok) => ok && here.navigate(href.home()))}>
                <XIcon /> {isChat(t) ? '结束对话' : '关闭终端'}
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        )}
      </PageHeader>
      <TerminalPane ref={pane} session={session} project={project} mode={mode} resume={resume} newId={newId} follow="dark" reconnectSignal={sig} onStatus={setStatus} />
      {dragging && <DropOverlay title="松开，传到服务器" hint="传完把文件在服务器上的路径打进终端；图片 Claude 会直接看" />}
    </>
  )
}

// 路径打进终端前转义：空格、引号这类前面加反斜杠，和把文件拖进本地终端时一样
const shellEscape = (p: string) => p.replace(/[^\w./\-\u0080-￿]/g, '\\$&')

function useUploadToTerminal(pane: React.RefObject<TerminalHandle | null>) {
  return async (files: File[]) => {
    const tooBig = files.filter((f) => f.size > MAX_FILE)
    if (tooBig.length) toast.error(`${tooBig.map((f) => f.name).join('、')} 超过 100MB，传不了`)
    const todo = files.filter((f) => f.size <= MAX_FILE)
    if (!todo.length) return
    const id = toast.loading(`正在上传 ${todo.length} 个文件…`)
    const paths: string[] = []
    try {
      for (const [i, f] of todo.entries()) {
        const up = await uploadFile(pastedName(f), (p) =>
          toast.loading(`正在上传 ${todo.length > 1 ? `${i + 1}/${todo.length} ` : ''}${f.name} · ${Math.round(p * 100)}%`, { id }),
        )
        paths.push(up.path)
      }
    } catch (e) {
      toast.error((e as Error).message, { id })
      if (!paths.length) return
    }
    const text = paths.map(shellEscape).join(' ') + ' '
    if (pane.current?.paste(text)) toast.success(paths.length > 1 ? `传好了 ${paths.length} 个文件，路径已经打进终端` : '传好了，路径已经打进终端', { id })
    else toast.info(`传好了，但终端没连着。路径：${paths.join(' ')}`, { id, duration: 15_000 })
  }
}

// 粘贴：剪贴板里有文件（截图、复制的文件）就上传；纯文字照常交给终端。
// 从网页复制的富文本常常顺带一张图，有正经文字的时候当文字粘。
// active：分着栏时只有当前栏的终端接 —— 不然在旁边那一栏的输入框里贴图，也被这里截走
function usePastedFiles(upload: (files: File[]) => void, active: () => boolean) {
  const cb = useRef(upload)
  cb.current = upload
  useEffect(() => {
    const onPaste = (e: ClipboardEvent) => {
      const dt = e.clipboardData
      if (!dt?.files.length || !active()) return
      if (dt.types.includes('text/html') && dt.getData('text/plain').trim()) return
      e.preventDefault()
      e.stopPropagation()
      cb.current(Array.from(dt.files))
    }
    document.addEventListener('paste', onPaste, true) // 抢在 xterm 之前
    return () => document.removeEventListener('paste', onPaste, true)
  }, [])
}
