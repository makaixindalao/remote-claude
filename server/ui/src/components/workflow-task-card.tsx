import { useEffect, useState } from 'react'
import { AlertCircleIcon, ArchiveIcon, ArchiveRestoreIcon, CheckCircle2Icon, EllipsisIcon, FolderIcon, LayersIcon, Loader2Icon, ShieldCheckIcon, Trash2Icon } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardAction, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { useData } from '@/hooks/use-data'
import { archiveWorkflowTask, deleteWorkflowTask } from '@/hooks/use-workflows'
import { timeAgo } from '@/lib/format'
import { href } from '@/lib/route'
import { cn } from '@/lib/utils'
import {
  TASK_STATUS_LABEL,
  channelRoleShortLabel,
  formatElapsedCompact,
  formatHeartbeat,
  isTaskArchived,
  isTaskWaiting,
  taskStageProgress,
  type WorkflowTaskSummary,
} from '@/lib/workflow'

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
  const { projectName } = useData()
  const archived = isTaskArchived(task)
  const waiting = isTaskWaiting(task)
  const done = task.status === 'completed'
  const merging = task.status === 'merging'
  const active =
    !archived &&
    (task.activeUnits > 0 ||
      Boolean(task.liveActivity) ||
      task.status === 'intake' ||
      task.status === 'planning' ||
      task.status === 'integrating' ||
      task.status === 'final_review' ||
      task.status === 'delta_planning' ||
      merging)
  const pct = taskStageProgress(task)

  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (!active) return
    setNow(Date.now())
    const id = window.setInterval(() => setNow(Date.now()), 5000)
    return () => window.clearInterval(id)
  }, [active, task.activeStartedAt, task.lastActivityAt])

  const hb = active ? formatHeartbeat(task.lastActivityAt || task.updatedAt, now) : { text: '', quiet: false }
  const rolePrefix = task.activeChannel ? channelRoleShortLabel(task.activeChannel) : ''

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
                {projectName(task.project)}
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
              active && task.totalUnits === 0 && 'animate-pulse',
            )}
            style={{ width: `${pct}%` }}
          />
        </div>

        {/* 活跃阶段的实时状态与心跳，避免 0% 静默让用户无从判断进展 */}
        {active && (task.liveActivity || task.activeToolCount || task.activeStartedAt) && (
          <div className="flex items-center justify-between gap-2 text-[11px] tabular-nums">
            <span className="min-w-0 flex-1 truncate font-medium text-(--rc-running)" title={task.liveActivity}>
              {rolePrefix ? `${rolePrefix} · ` : ''}
              {task.liveActivity || '处理中…'}
            </span>
            <span className="shrink-0 font-mono text-muted-foreground">
              {[
                task.activeStartedAt ? `已跑 ${formatElapsedCompact(now - task.activeStartedAt)}` : '',
                task.activeToolCount ? `${task.activeToolCount}工具` : '',
                task.activeSubagents ? `${task.activeSubagents}子代理` : '',
              ]
                .filter(Boolean)
                .join(' · ')}
            </span>
          </div>
        )}

        {!archived && task.liveNote && task.totalUnits === 0 && (
          <p className="line-clamp-1 text-[11px] text-muted-foreground" title={task.liveNote}>
            {task.liveNote}
          </p>
        )}

        <div className="flex items-center justify-between gap-2 text-xs text-muted-foreground tabular-nums">
          <span>
            {task.totalUnits > 0 ? `${task.featureCount} 特性 · ${task.doneUnits}/${task.totalUnits} 单元` : `分支 ${task.baseBranch}`}
          </span>
          <div className="flex items-center gap-2">
            {!archived && (task.pmReviewRound ?? 0) > 0 && (
              <span
                className={cn(
                  'inline-flex items-center gap-1 font-mono text-[11px]',
                  task.pmReviewVerdict === 'approve'
                    ? 'text-(--rc-done)'
                    : task.pmReviewVerdict === 'minor_fix' || task.pmReviewVerdict === 'major_replan'
                      ? 'font-medium text-(--rc-waiting)'
                      : 'text-muted-foreground',
                )}
                title={`已执行 ${task.pmReviewRound} 轮产品经理需求复审`}
              >
                复审·R{task.pmReviewRound}
              </span>
            )}
            {!archived && task.guardianEnabled && (
              <span
                className={cn(
                  'inline-flex items-center gap-1 text-[11px]',
                  task.guardianActive
                    ? 'font-medium text-(--rc-running)'
                    : task.guardianLastDecision === 'escalate_human' || task.guardianLastDecision === 'error'
                      ? 'font-medium text-(--rc-waiting)'
                      : 'text-(--rc-done)',
                )}
                title={task.guardianActive ? '守护者巡检中' : '已启用流程守护者'}
              >
                <ShieldCheckIcon className="size-3" />
                {task.guardianActive ? '巡检中' : task.guardianInterventions ? `守护·${task.guardianInterventions}` : '守护'}
              </span>
            )}
            {active && hb.text && task.totalUnits === 0 && (
              <span className={cn('font-mono text-[11px]', hb.quiet ? 'text-(--rc-waiting)' : 'text-(--rc-done)')}>{hb.text}</span>
            )}
            {!archived && task.activeUnits > 0 && <span className="font-medium text-(--rc-running)">{task.activeUnits} 活跃</span>}
            {!archived && task.waitingCount > 0 && <span className="font-medium text-(--rc-waiting)">{task.waitingCount} 待处理</span>}
          </div>
        </div>
      </div>
    </Card>
  )
}
