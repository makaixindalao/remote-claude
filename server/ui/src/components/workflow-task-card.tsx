import { AlertCircleIcon, ArchiveIcon, ArchiveRestoreIcon, CheckCircle2Icon, EllipsisIcon, FolderIcon, LayersIcon, Loader2Icon, Trash2Icon } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardAction, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { archiveWorkflowTask, deleteWorkflowTask } from '@/hooks/use-workflows'
import { timeAgo } from '@/lib/format'
import { href } from '@/lib/route'
import { cn } from '@/lib/utils'
import { TASK_STATUS_LABEL, isTaskArchived, isTaskWaiting, type WorkflowTaskSummary } from '@/lib/workflow'

export function WorkflowTaskCard({
  task,
  showProject = true,
  onDeleted,
  onChanged,
}: {
  task: WorkflowTaskSummary
  showProject?: boolean
  onDeleted?: () => void
  onChanged?: () => void
}) {
  const archived = isTaskArchived(task)
  const waiting = isTaskWaiting(task)
  const done = task.status === 'completed'
  const merging = task.status === 'merging'
  const active =
    !archived &&
    (task.activeUnits > 0 || task.status === 'intake' || task.status === 'planning' || task.status === 'integrating' || task.status === 'final_review' || merging)
  const pct = task.totalUnits > 0 ? Math.round((task.doneUnits / task.totalUnits) * 100) : done ? 100 : 0

  const handleArchive = async () => {
    const updated = await archiveWorkflowTask(task, !archived)
    if (updated) onChanged?.()
  }

  const handleDelete = async () => {
    if (await deleteWorkflowTask(task)) {
      onDeleted?.()
      onChanged?.()
    }
  }

  return (
    <Card
      size="sm"
      className={cn(
        'relative transition-colors duration-200 hover:bg-muted/45 hover:duration-75',
        archived && 'bg-card/60 opacity-85',
        !archived && waiting && 'border-(--rc-waiting)/55 bg-(--rc-waiting)/[0.03]',
        !archived && done && 'border-(--rc-done)/35',
      )}
    >
      <CardHeader>
        <CardTitle className={cn('flex min-w-0 items-center gap-2', archived && 'text-muted-foreground')}>
          {archived ? (
            <ArchiveIcon className="size-4 shrink-0 text-muted-foreground" />
          ) : done ? (
            <CheckCircle2Icon className="size-4 shrink-0 text-(--rc-done)" />
          ) : waiting ? (
            <AlertCircleIcon className="size-4 shrink-0 text-(--rc-waiting)" />
          ) : active ? (
            <Loader2Icon className="size-4 shrink-0 animate-spin text-(--rc-running)" />
          ) : (
            <LayersIcon className="size-4 shrink-0 text-muted-foreground" />
          )}
          <a href={href.workflow(task.id)} className="truncate after:absolute after:inset-0">
            {task.title}
          </a>
          {archived && (
            <Badge variant="secondary" className="relative z-10 shrink-0 text-[10px]">
              已归档
            </Badge>
          )}
        </CardTitle>

        <CardDescription className="flex min-w-0 items-center gap-1.5 truncate text-xs">
          {showProject && (
            <>
              <span className="inline-flex items-center gap-1 truncate">
                <FolderIcon className="size-3 shrink-0" />
                {task.project}
              </span>
              <span>·</span>
            </>
          )}
          <span className={cn(!archived && waiting && 'font-medium text-(--rc-waiting)', !archived && done && 'text-(--rc-done)')}>
            {TASK_STATUS_LABEL[task.status] ?? task.status}
          </span>
          <span>·</span>
          <span className="shrink-0">{timeAgo(archived ? (task.archivedAt ?? task.updatedAt) : task.updatedAt)}</span>
        </CardDescription>

        <CardAction className="relative z-10 -mt-1 -mr-1.5">
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon-sm" aria-label="任务操作" className="text-muted-foreground">
                <EllipsisIcon />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              <DropdownMenuItem disabled={merging} onClick={() => void handleArchive()}>
                {archived ? <ArchiveRestoreIcon /> : <ArchiveIcon />}
                {merging ? '主线合入中不可归档' : archived ? '取消归档' : '归档'}
              </DropdownMenuItem>
              <DropdownMenuItem variant="destructive" disabled={merging} onClick={() => void handleDelete()}>
                <Trash2Icon /> {merging ? '主线合入中不可删除' : '删除并清理分支'}
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </CardAction>
      </CardHeader>

      <div className="space-y-2 px-4 pb-1">
        <div className="h-1.5 overflow-hidden rounded-full bg-muted">
          <div
            className={cn(
              'h-full rounded-full transition-all',
              archived ? 'bg-muted-foreground/45' : done ? 'bg-(--rc-done)' : waiting ? 'bg-(--rc-waiting)' : 'bg-primary',
            )}
            style={{ width: `${pct}%` }}
          />
        </div>
        <div className="flex items-center justify-between gap-2 text-xs text-muted-foreground tabular-nums">
          <span>
            {task.totalUnits > 0 ? `${task.featureCount} 特性 · ${task.doneUnits}/${task.totalUnits} 单元` : `分支 ${task.baseBranch}`}
          </span>
          <div className="flex items-center gap-2">
            {!archived && task.activeUnits > 0 && <span className="font-medium text-(--rc-running)">{task.activeUnits} 活跃</span>}
            {!archived && task.waitingCount > 0 && <span className="font-medium text-(--rc-waiting)">{task.waitingCount} 待处理</span>}
          </div>
        </div>
      </div>
    </Card>
  )
}
