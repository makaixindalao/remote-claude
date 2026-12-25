import { useEffect, useState, type ReactNode } from 'react'
import { Loader2Icon } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Switch } from '@/components/ui/switch'
import { RoleFields } from '@/components/workflow-role-fields'
import { cn } from '@/lib/utils'
import {
  busyRoles,
  rolesPatch,
  workflowApi,
  type ReviewerSlot,
  type RoleEndpoint,
  type WorkflowRolesPatch,
  type WorkflowTask,
} from '@/lib/workflow'

type Draft = Required<WorkflowRolesPatch>

const CORE = [
  { key: 'pm', title: '产品经理' },
  { key: 'architect', title: '架构师' },
  { key: 'developer', title: '程序员' },
] as const

function draftOf(task: WorkflowTask): Draft {
  const { pm, architect, developer, reviewers } = task.roleConfig
  return { pm, architect, developer, reviewers: reviewers ?? [] }
}

// 任务进行中更换角色的 CLI / 模型：保存即生效，只影响这个任务
export function WorkflowRolesDialog({
  task,
  open,
  onOpenChange,
  onTaskChange,
}: {
  task: WorkflowTask
  open: boolean
  onOpenChange: (open: boolean) => void
  onTaskChange: (t: WorkflowTask) => void
}) {
  // base 是打开那一刻的配置：任务一直在推送更新，拿它比对才不会冲掉正在编辑的内容
  const [base, setBase] = useState<Draft>(() => draftOf(task))
  const [draft, setDraft] = useState<Draft>(base)
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    if (!open) return
    const cur = draftOf(task)
    setBase(cur)
    setDraft(cur)
    // 只在打开时取一次
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, task.id])

  const patch = rolesPatch(base, draft)
  const busy = busyRoles(task)
  const reviewerChanged = (r: ReviewerSlot) => {
    const before = base.reviewers.find((b) => b.id === r.id)
    return Boolean(before && rolesPatch({ reviewers: [before] }, { reviewers: [r] }))
  }
  const willStop =
    CORE.some(({ key }) => patch?.[key] && busy[key]) || draft.reviewers.some((r) => busy.reviewers.has(r.id) && reviewerChanged(r))

  const setRole = (key: (typeof CORE)[number]['key'], p: Partial<RoleEndpoint>) =>
    setDraft((d) => ({ ...d, [key]: { ...d[key], ...p } }))
  const setReviewer = (id: string, fn: (r: ReviewerSlot) => ReviewerSlot) =>
    setDraft((d) => ({ ...d, reviewers: d.reviewers.map((r) => (r.id === id ? fn(r) : r)) }))

  async function save() {
    if (!patch) return
    setSaving(true)
    try {
      onTaskChange(await workflowApi.updateRoles(task.id, patch))
      onOpenChange(false)
      toast.success(willStop ? '已更换：正在执行的这一轮停下，由新配置接着做' : '已更换，立刻生效')
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e))
    } finally {
      setSaving(false)
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="flex max-h-[min(90dvh,46rem)] flex-col sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>更换角色模型</DialogTitle>
          <DialogDescription>
            保存后立刻生效，只影响这个任务。正在执行的角色会停下当前这一轮，由新配置接着做，已写的代码和之前的对话都保留。
          </DialogDescription>
        </DialogHeader>
        <div className="-mx-6 -mb-5 min-h-0 flex-1 divide-y overflow-y-auto border-t px-6">
          {CORE.map(({ key, title }) => (
            <RoleBlock key={key} title={title} busy={busy[key]} changed={Boolean(patch?.[key])}>
              <RoleFields
                kind={key === 'developer' ? 'developer' : 'role'}
                className="grid-cols-2"
                project={task.project}
                value={draft[key]}
                onChange={(p) => setRole(key, p)}
              />
            </RoleBlock>
          ))}
          {draft.reviewers.map((r) => (
            <RoleBlock
              key={r.id}
              title={r.name}
              busy={busy.reviewers.has(r.id)}
              changed={reviewerChanged(r)}
              action={
                <Switch
                  checked={r.enabled}
                  aria-label={`启用${r.name}`}
                  onCheckedChange={(enabled) => setReviewer(r.id, (cur) => ({ ...cur, enabled }))}
                />
              }
            >
              {r.enabled && (
                <RoleFields
                  kind="reviewer"
                  className="grid-cols-2"
                  project={task.project}
                  value={r.role}
                  onChange={(p) => setReviewer(r.id, (cur) => ({ ...cur, role: { ...cur.role, ...p } }))}
                />
              )}
            </RoleBlock>
          ))}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)}>
            取消
          </Button>
          <Button variant="cta" disabled={!patch || saving} onClick={() => void save()}>
            {saving && <Loader2Icon className="size-3.5 animate-spin" />}
            保存并生效
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function RoleBlock({
  title,
  busy,
  changed,
  action,
  children,
}: {
  title: string
  busy: boolean
  changed: boolean
  action?: ReactNode
  children: ReactNode
}) {
  return (
    <div className="space-y-2.5 py-3.5">
      <div className="flex min-h-5 items-center gap-2">
        {action}
        <span className="truncate text-sm font-medium">{title}</span>
        {(busy || changed) && (
          <span className={cn('shrink-0 text-xs', changed ? 'text-(--rc-waiting)' : 'text-(--rc-running)')}>
            {changed ? (busy ? '保存后停下当前这一轮' : '已修改') : '正在执行'}
          </span>
        )}
      </div>
      {children}
    </div>
  )
}
