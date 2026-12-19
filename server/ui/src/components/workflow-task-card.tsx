import { AlertCircleIcon, CheckCircle2Icon, EllipsisIcon, FolderIcon, LayersIcon, Loader2Icon, Trash2Icon } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { Card, CardAction, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { confirm } from '@/components/confirm'
import { timeAgo } from '@/lib/format'
import { href } from '@/lib/route'
import { cn } from '@/lib/utils'
import { TASK_STATUS_LABEL, isTaskWaiting, workflowApi, type WorkflowTaskSummary } from '@/lib/workflow'

export function WorkflowTaskCard({ task, showProject = true, onDeleted }: { task: WorkflowTaskSummary; showProject?: boolean; onDeleted?: () => void }) {
  const waiting = isTaskWaiting(task)
  const done = task.status === 'completed'
  const active = task.activeUnits > 0 || task.status === 'intake' || task.status === 'planning' || task.status === 'integrating' || task.status === 'final_review'
  const pct = task.totalUnits > 0 ? Math.round((task.doneUnits / task.totalUnits) * 100) : done ? 100 : 0

  const handleDelete = async () => {
    const ok = await confirm({
      title: '删除该编排任务？',
      subject: task.title,
      description: '将删除任务记录并清理其专属临时分支和 worktree（不改动主线代码）。',
      action: '删除任务',
      destructive: true,
    })
    if (!ok) return
    try {
      await workflowApi.remove(task.id, true)
      toast.success('已删除任务')
      onDeleted?.()
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e))
    }
  }

  return (
    <Card
      size="sm"
      className={cn(
        'relative transition-colors duration-200 hover:bg-muted/45 hover:duration-75',
        waiting && 'border-(--rc-waiting)/55 bg-(--rc-waiting)/[0.03]',
        done && 'border-(--rc-done)/35',
      )}
    >
      <CardHeader>
        <CardTitle className="flex min-w-0 items-center gap-2">
          {done ? (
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
          <span className={cn(waiting && 'font-medium text-(--rc-waiting)', done && 'text-(--rc-done)')}>
            {TASK_STATUS_LABEL[task.status] ?? task.status}
          </span>
          <span>·</span>
          <span className="shrink-0">{timeAgo(task.updatedAt)}</span>
        </CardDescription>

        <CardAction className="relative z-10 -mt-1 -mr-1.5">
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon-sm" aria-label="任务操作" className="text-muted-foreground">
                <EllipsisIcon />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              <DropdownMenuItem variant="destructive" disabled={task.status === 'merging'} onClick={() => void handleDelete()}>
                <Trash2Icon /> {task.status === 'merging' ? '主线合入中不可删除' : '删除并清理分支'}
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
              done ? 'bg-(--rc-done)' : waiting ? 'bg-(--rc-waiting)' : 'bg-primary',
            )}
            style={{ width: `${pct}%` }}
          />
        </div>
        <div className="flex items-center justify-between gap-2 text-xs text-muted-foreground tabular-nums">
          <span>
            {task.totalUnits > 0 ? `${task.featureCount} 特性 · ${task.doneUnits}/${task.totalUnits} 单元` : `分支 ${task.baseBranch}`}
          </span>
          <div className="flex items-center gap-2">
            {task.activeUnits > 0 && <span className="font-medium text-(--rc-running)">{task.activeUnits} 活跃</span>}
            {task.waitingCount > 0 && <span className="font-medium text-(--rc-waiting)">{task.waitingCount} 待处理</span>}
          </div>
        </div>
      </div>
    </Card>
  )
}
