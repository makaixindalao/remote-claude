import { useEffect, useMemo, useRef, useState } from 'react'
import { ChevronDownIcon, LayersIcon, PlayIcon, Settings2Icon, ShieldCheckIcon } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'
import { Textarea } from '@/components/ui/textarea'
import { AgentBadge } from '@/components/agent-badge'
import { useData } from '@/hooks/use-data'
import { projectLabel } from '@/lib/api'
import { href, navigate } from '@/lib/route'
import { cn } from '@/lib/utils'
import {
  defaultGuardianConfig,
  guardianSummaryText,
  workflowApi,
  type GuardianConfig,
  type GuardianMode,
  type WorkflowPresetConfig,
} from '@/lib/workflow'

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
  const [presetProject, setPresetProject] = useState('')
  const [guardian, setGuardian] = useState<GuardianConfig>(() => defaultGuardianConfig())
  const [guardianTouched, setGuardianTouched] = useState(false)
  const guardianTouchedRef = useRef(false)
  const [idleInput, setIdleInput] = useState('6')
  const [showGuardianOpts, setShowGuardianOpts] = useState(false)
  const [submitting, setSubmitting] = useState(false)
  const wasOpen = useRef(false)

  const markGuardianTouched = () => {
    guardianTouchedRef.current = true
    setGuardianTouched(true)
  }

  const handleProjectChange = (nextProject: string) => {
    setProject(nextProject)
    guardianTouchedRef.current = false
    setGuardianTouched(false)
    setShowGuardianOpts(false)
    setPreset(null)
    setPresetProject('')
    const defG = defaultGuardianConfig()
    setGuardian(defG)
    setIdleInput(String(defG.idleTimeoutMinutes ?? 6))
  }

  useEffect(() => {
    const justOpened = open && !wasOpen.current
    wasOpen.current = open
    if (!open) return
    if (justOpened) {
      guardianTouchedRef.current = false
      setGuardianTouched(false)
      setShowGuardianOpts(false)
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
    const reqProject = project
    workflowApi
      .getPreset(reqProject)
      .then((res) => {
        if (cancelled) return
        setPreset(res.preset)
        setPresetProject(reqProject)
        if (!guardianTouchedRef.current) {
          const nextG = defaultGuardianConfig(res.preset.guardian)
          setGuardian(nextG)
          setIdleInput(String(nextG.idleTimeoutMinutes ?? 6))
        }
      })
      .catch(() => {
        if (cancelled) return
        setPreset(null)
        setPresetProject('')
      })
    return () => {
      cancelled = true
    }
  }, [open, project])

  const clampIdleMinutes = (raw: string): number => {
    const n = Number(raw)
    if (!Number.isFinite(n) || n <= 0) return 6
    return Math.min(60, Math.max(2, Math.round(n)))
  }

  const guardianTriggerInvalid = guardian.enabled && !guardian.hookWakeup && (guardian.intervalMinutes ?? 0) <= 0

  async function submit() {
    if (!project) {
      toast.error('请先选择一个项目')
      return
    }
    if (!prompt.trim()) {
      toast.error('请描述你的需求')
      return
    }
    if (guardianTriggerInvalid) {
      toast.error('启用守护者时，事件 Hook 唤醒与定时巡检至少开启一项')
      return
    }
    setSubmitting(true)
    try {
      const normalizedGuardian: GuardianConfig | undefined =
        guardianTouched || presetProject === project
          ? { ...guardian, idleTimeoutMinutes: clampIdleMinutes(idleInput) }
          : undefined
      const task = await workflowApi.create({
        project,
        title: title.trim() || undefined,
        prompt: prompt.trim(),
        tier,
        guardian: normalizedGuardian,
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
      <DialogContent className="max-h-[calc(100dvh-2rem-env(safe-area-inset-top)-env(safe-area-inset-bottom))] overflow-y-auto sm:max-w-xl">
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
              <Select value={project} onValueChange={handleProjectChange}>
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

          <Collapsible open={showGuardianOpts} onOpenChange={setShowGuardianOpts} className="rounded-xl border bg-card px-3.5 py-2.5 text-xs">
            <div className="flex items-center justify-between gap-3">
              <div className="flex min-w-0 items-center gap-2">
                <ShieldCheckIcon className={cn('size-4 shrink-0', guardian.enabled ? 'text-(--rc-done)' : 'text-muted-foreground')} />
                <div className="min-w-0">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <span className="font-medium text-foreground">流程守护者（可选）</span>
                    {guardian.enabled && (
                      <span className="truncate text-[11px] text-muted-foreground">{guardianSummaryText(guardian)}</span>
                    )}
                  </div>
                  {!guardian.enabled && (
                    <p className="truncate text-[11px] text-muted-foreground">监督异常阻塞与静默卡顿，支持事件 Hook 与定时巡检</p>
                  )}
                </div>
              </div>
              <div className="flex shrink-0 items-center gap-2">
                {guardian.enabled && (
                  <CollapsibleTrigger asChild>
                    <button
                      type="button"
                      className="inline-flex items-center gap-1 rounded-md px-1.5 py-1 text-[11px] text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
                    >
                      <span>调整策略</span>
                      <ChevronDownIcon className={cn('size-3 transition-transform', showGuardianOpts && 'rotate-180')} />
                    </button>
                  </CollapsibleTrigger>
                )}
                <Switch
                  checked={guardian.enabled}
                  onCheckedChange={(checked) => {
                    markGuardianTouched()
                    setGuardian((cur) => ({
                      ...cur,
                      enabled: checked,
                      hookWakeup: checked && !cur.hookWakeup && (cur.intervalMinutes ?? 0) <= 0 ? true : cur.hookWakeup,
                    }))
                    if (!checked) setShowGuardianOpts(false)
                  }}
                  aria-label="启用流程守护者"
                />
              </div>
            </div>

            <CollapsibleContent className="mt-3 space-y-2.5 border-t pt-3">
              <div className="grid gap-2.5 sm:grid-cols-3">
                <div className="space-y-1">
                  <Label className="text-[11px] text-muted-foreground">介入策略</Label>
                  <Select
                    value={guardian.mode || 'auto_recover'}
                    onValueChange={(v) => {
                      markGuardianTouched()
                      setGuardian((cur) => ({ ...cur, mode: v as GuardianMode }))
                    }}
                  >
                    <SelectTrigger className="h-8 text-xs">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="auto_recover">安全自动恢复</SelectItem>
                      <SelectItem value="diagnose">仅诊断通知</SelectItem>
                    </SelectContent>
                  </Select>
                </div>

                <div className="space-y-1">
                  <Label className="text-[11px] text-muted-foreground">定时巡检周期</Label>
                  <Select
                    value={String(guardian.intervalMinutes ?? 5)}
                    onValueChange={(v) => {
                      markGuardianTouched()
                      setGuardian((cur) => ({ ...cur, intervalMinutes: Number(v) }))
                    }}
                  >
                    <SelectTrigger className="h-8 text-xs">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="0">关闭（仅 Hook）</SelectItem>
                      <SelectItem value="3">每 3 分钟</SelectItem>
                      <SelectItem value="5">每 5 分钟</SelectItem>
                      <SelectItem value="10">每 10 分钟</SelectItem>
                      <SelectItem value="15">每 15 分钟</SelectItem>
                      <SelectItem value="30">每 30 分钟</SelectItem>
                    </SelectContent>
                  </Select>
                </div>

                <div className="space-y-1">
                  <Label className="text-[11px] text-muted-foreground">静默阈值（分钟）</Label>
                  <Input
                    type="number"
                    min={2}
                    max={60}
                    value={idleInput}
                    onChange={(e) => {
                      markGuardianTouched()
                      setIdleInput(e.target.value)
                    }}
                    onBlur={() => {
                      const clamped = clampIdleMinutes(idleInput)
                      setIdleInput(String(clamped))
                      setGuardian((cur) => ({ ...cur, idleTimeoutMinutes: clamped }))
                    }}
                    className="h-8 tabular-nums md:text-xs"
                  />
                </div>
              </div>

              <div className="flex items-center justify-between gap-3 rounded-lg bg-muted/40 px-2.5 py-2">
                <span className="text-[11px] text-foreground">事件 Hook 实时唤醒（阻塞 / 异常暂停 / 静默超时立即触发）</span>
                <Switch
                  checked={guardian.hookWakeup ?? true}
                  onCheckedChange={(checked) => {
                    markGuardianTouched()
                    setGuardian((cur) => ({ ...cur, hookWakeup: checked }))
                  }}
                />
              </div>

              {guardianTriggerInvalid && (
                <p className="text-[11px] text-(--rc-error)">启用守护者时，事件 Hook 唤醒与定时巡检至少开启一项。</p>
              )}
            </CollapsibleContent>
          </Collapsible>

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
                <div className="flex items-center gap-1.5 text-muted-foreground">
                  <span className="w-12 shrink-0">复审</span>
                  <span className="truncate text-foreground tabular-nums">
                    {tier === 'fast'
                      ? '快速档默认跳过 PM 需求复审'
                      : (preset.maxPmReviewRounds ?? 2) > 0
                        ? `PM 需求复审 · 最多自动补差 ${preset.maxPmReviewRounds ?? 2} 轮`
                        : '已关闭 PM 需求复审'}
                  </span>
                </div>
                {guardian.enabled && (
                  <div className="flex items-center gap-1.5 text-muted-foreground sm:col-span-2">
                    <span className="w-12 shrink-0">守护</span>
                    <AgentBadge agent={guardian.role.agent} />
                    <span className="truncate font-mono">{guardian.role.model || '默认'}</span>
                    <span className="truncate text-foreground">· {guardianSummaryText(guardian)}</span>
                  </div>
                )}
              </div>
            </div>
          )}
        </div>

        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)} disabled={submitting}>
            取消
          </Button>
          <Button variant="cta" onClick={() => void submit()} disabled={submitting || !project || !prompt.trim() || guardianTriggerInvalid}>
            <PlayIcon className="size-3.5" />
            {submitting ? '正在启动 PM…' : '创建并开始沟通'}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
