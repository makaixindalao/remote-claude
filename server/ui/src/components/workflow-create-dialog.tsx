import { useEffect, useMemo, useRef, useState } from 'react'
import { LayersIcon, PlayIcon, Settings2Icon } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Textarea } from '@/components/ui/textarea'
import { AgentBadge } from '@/components/agent-badge'
import { useData } from '@/hooks/use-data'
import { projectLabel } from '@/lib/api'
import { href, navigate } from '@/lib/route'
import { workflowApi, type WorkflowPresetConfig } from '@/lib/workflow'

type Props = {
  open: boolean
  onOpenChange: (open: boolean) => void
  defaultProject?: string
}

const TIERS = [
  { value: 'auto', label: '自动判级', hint: '由产品经理评估后建议' },
  { value: 'fast', label: '快速直出', hint: '收敛为单单元直接交付' },
  { value: 'standard', label: '标准流水线', hint: '架构设计 + 有序实现与审查' },
  { value: 'parallel', label: '多特性并发', hint: '架构师自由拆 N 特性 × M 单元并行' },
]

export function WorkflowCreateDialog({ open, onOpenChange, defaultProject }: Props) {
  const { projects } = useData()
  const visibleProjects = useMemo(() => projects.filter((p) => !p.hidden && p.exists), [projects])
  const [project, setProject] = useState(defaultProject || visibleProjects[0]?.name || '')
  const [title, setTitle] = useState('')
  const [prompt, setPrompt] = useState('')
  const [tier, setTier] = useState('auto')
  const [preset, setPreset] = useState<WorkflowPresetConfig | null>(null)
  const [submitting, setSubmitting] = useState(false)
  const wasOpen = useRef(false)

  useEffect(() => {
    const justOpened = open && !wasOpen.current
    wasOpen.current = open
    if (!open) return
    if (justOpened) {
      if (defaultProject) {
        setProject(defaultProject)
      } else if (!project && visibleProjects[0]) {
        setProject(visibleProjects[0].name)
      }
    } else if (!project && visibleProjects[0]) {
      setProject(visibleProjects[0].name)
    }
  }, [open, defaultProject, project, visibleProjects])

  useEffect(() => {
    if (!open || !project) return
    let cancelled = false
    workflowApi
      .getPreset(project)
      .then((res) => {
        if (!cancelled) setPreset(res.preset)
      })
      .catch(() => {
        if (!cancelled) setPreset(null)
      })
    return () => {
      cancelled = true
    }
  }, [open, project])

  async function submit() {
    if (!project) {
      toast.error('请先选择一个项目')
      return
    }
    if (!prompt.trim()) {
      toast.error('请描述你的需求')
      return
    }
    setSubmitting(true)
    try {
      const task = await workflowApi.create({
        project,
        title: title.trim() || undefined,
        prompt: prompt.trim(),
        tier,
      })
      toast.success('已启动产品经理分析需求')
      setTitle('')
      setPrompt('')
      onOpenChange(false)
      navigate(href.workflow(task.id))
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e))
    } finally {
      setSubmitting(false)
    }
  }

  const enabledReviewers = preset?.reviewers.filter((r) => r.enabled) ?? []

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-xl">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <LayersIcon className="size-4 text-primary" />
            新建多角色编排任务
          </DialogTitle>
          <DialogDescription>创建后将先由产品经理与你对齐需求，确认后交由架构师拆分执行单元并自动调度。</DialogDescription>
        </DialogHeader>

        <div className="space-y-4 py-1">
          <div className="grid gap-3 sm:grid-cols-2">
            <div className="space-y-1.5">
              <Label htmlFor="wf-create-project">所属项目</Label>
              <Select value={project} onValueChange={setProject}>
                <SelectTrigger id="wf-create-project" className="w-full">
                  <SelectValue placeholder="选择 git 项目" />
                </SelectTrigger>
                <SelectContent>
                  {visibleProjects.map((p) => (
                    <SelectItem key={p.name} value={p.name}>
                      {projectLabel(p)}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>

            <div className="space-y-1.5">
              <Label htmlFor="wf-create-tier">研发档位</Label>
              <Select value={tier} onValueChange={setTier}>
                <SelectTrigger id="wf-create-tier" className="w-full">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {TIERS.map((t) => (
                    <SelectItem key={t.value} value={t.value}>
                      {t.label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          </div>

          <div className="space-y-1.5">
            <Label htmlFor="wf-create-title">任务标题（可选）</Label>
            <Input
              id="wf-create-title"
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              placeholder="留空将自动从需求首行提取"
            />
          </div>

          <div className="space-y-1.5">
            <Label htmlFor="wf-create-prompt">需求描述</Label>
            <Textarea
              id="wf-create-prompt"
              rows={5}
              value={prompt}
              onChange={(e) => setPrompt(e.target.value)}
              placeholder="描述你想实现的功能、目标效果与已知约束；细节可以直接在启动后与产品经理继续确认…"
              className="field-sizing-fixed max-h-64 min-h-24 resize-y overflow-y-auto"
            />
          </div>

          {preset && (
            <div className="rounded-xl border bg-muted/35 px-3.5 py-2.5 text-xs">
              <div className="flex items-center justify-between gap-2">
                <span className="font-medium text-foreground">当前角色配置</span>
                <a
                  href={href.settings('workflows')}
                  onClick={() => onOpenChange(false)}
                  className="inline-flex items-center gap-1 text-muted-foreground transition-colors hover:text-foreground"
                >
                  <Settings2Icon className="size-3" />
                  调整角色与模型
                </a>
              </div>
              <div className="mt-2 grid gap-1.5 sm:grid-cols-2">
                <div className="flex items-center gap-1.5 text-muted-foreground">
                  <span className="w-12 shrink-0">产品</span>
                  <AgentBadge agent={preset.pm.agent} />
                  <span className="truncate font-mono">{preset.pm.model || '默认'}</span>
                </div>
                <div className="flex items-center gap-1.5 text-muted-foreground">
                  <span className="w-12 shrink-0">架构</span>
                  <AgentBadge agent={preset.architect.agent} />
                  <span className="truncate font-mono">{preset.architect.model || '默认'}</span>
                </div>
                <div className="flex items-center gap-1.5 text-muted-foreground">
                  <span className="w-12 shrink-0">开发</span>
                  <AgentBadge agent={preset.developer.agent} />
                  <span className="truncate font-mono">{preset.developer.model || '默认'}</span>
                </div>
                <div className="flex items-center gap-1.5 text-muted-foreground">
                  <span className="w-12 shrink-0">审查</span>
                  <span className="truncate text-foreground tabular-nums">
                    {enabledReviewers.length > 0 ? enabledReviewers.map((r) => r.name).join(' · ') : '未启用审查员'}
                  </span>
                </div>
              </div>
            </div>
          )}
        </div>

        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)} disabled={submitting}>
            取消
          </Button>
          <Button variant="cta" onClick={() => void submit()} disabled={submitting || !project || !prompt.trim()}>
            <PlayIcon className="size-3.5" />
            {submitting ? '正在启动 PM…' : '创建并开始沟通'}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
