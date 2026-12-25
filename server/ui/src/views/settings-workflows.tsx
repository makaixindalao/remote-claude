import { useCallback, useEffect, useRef, useState } from 'react'
import { ChevronDownIcon, PlusIcon, RotateCcwIcon, SaveIcon, ShieldCheckIcon, Trash2Icon, XIcon } from 'lucide-react'
import { toast } from 'sonner'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectSeparator, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Switch } from '@/components/ui/switch'
import { MoreModelsItem, useModelSelect } from '@/components/model-options'
import { SettingsSection as Section } from '@/components/settings-section'
import { useCatalog } from '@/hooks/use-catalog'
import { useData } from '@/hooks/use-data'
import { projectLabel } from '@/lib/api'
import { agentLabel, agentModes, type Agent } from '@/lib/agents'
import { modelName, optionName, sameModel } from '@/lib/models'
import {
  defaultGuardianConfig,
  defaultNewReviewerRole,
  effortsForAgent,
  pickableWorkflowAgents,
  readOnlyModeForAgent,
  roleDefaultModeForAgent,
  sanitizeEffortForAgent,
  workflowApi,
  type CommandStep,
  type GuardianConfig,
  type GuardianMode,
  type ReviewerSlot,
  type RoleEndpoint,
  type WorkflowPresetConfig,
} from '@/lib/workflow'

export function WorkflowSettings() {
  const { projects, agents } = useData()
  const [scope, setScope] = useState('') // '' = 全局默认，非空 = 项目覆写
  const [preset, setPreset] = useState<WorkflowPresetConfig | null>(null)
  const [agyAllowCommands, setAgyAllowCommands] = useState<string[]>([])
  const [agyBuiltInAllowCommands, setAgyBuiltInAllowCommands] = useState<string[]>([])
  const [newAllowRule, setNewAllowRule] = useState('')
  const [showBuiltInAllow, setShowBuiltInAllow] = useState(false)
  const [inherited, setInherited] = useState(false)
  const [useReclaude, setUseReclaude] = useState(false)
  const [applyToActive, setApplyToActive] = useState(true)
  const [saving, setSaving] = useState(false)
  const loadSeqRef = useRef(0)
  const loadedAllowRef = useRef<string[]>([])
  const allowDirtyRef = useRef(false)

  const load = useCallback(async (proj: string) => {
    const mySeq = ++loadSeqRef.current
    setPreset(null)
    try {
      const res = await workflowApi.getPreset(proj)
      if (loadSeqRef.current !== mySeq) return
      const loadedAllow = res.agyAllowCommands ?? []
      loadedAllowRef.current = loadedAllow
      allowDirtyRef.current = false
      setPreset(res.preset)
      setAgyAllowCommands(loadedAllow)
      setAgyBuiltInAllowCommands(res.agyBuiltInAllowCommands ?? [])
      setInherited(res.inherited)
      setUseReclaude(res.useReclaude)
    } catch (e) {
      if (loadSeqRef.current !== mySeq) return
      toast.error(e instanceof Error ? e.message : String(e))
    }
  }, [])

  useEffect(() => {
    void load(scope)
  }, [scope, load])

  function normalizeDraftRule(raw: string): string {
    return raw.trim().replace(/\s+/g, ' ')
  }

  function addAllowRule() {
    const rule = normalizeDraftRule(newAllowRule)
    if (!rule) return
    if (agyAllowCommands.includes(rule)) {
      setNewAllowRule('')
      return
    }
    allowDirtyRef.current = true
    setAgyAllowCommands((cur) => [...cur, rule])
    setNewAllowRule('')
  }

  function removeAllowRule(rule: string) {
    allowDirtyRef.current = true
    setAgyAllowCommands((cur) => cur.filter((x) => x !== rule))
  }

  async function save() {
    if (!preset) return
    const reqScope = scope
    const pendingRule = normalizeDraftRule(newAllowRule)
    const nextAllow = pendingRule && !agyAllowCommands.includes(pendingRule) ? [...agyAllowCommands, pendingRule] : agyAllowCommands
    let allowPatch: { add?: string[]; remove?: string[] } | undefined
    if (allowDirtyRef.current || pendingRule) {
      const prevSet = new Set(loadedAllowRef.current)
      const nextSet = new Set(nextAllow)
      const add = nextAllow.filter((r) => !prevSet.has(r))
      const remove = loadedAllowRef.current.filter((r) => !nextSet.has(r))
      if (add.length > 0 || remove.length > 0) {
        allowPatch = { add, remove }
      }
    }
    const mySeq = ++loadSeqRef.current
    setSaving(true)
    try {
      const res = await workflowApi.savePreset(reqScope, preset, false, allowPatch, applyToActive)
      if (loadSeqRef.current !== mySeq) return
      const latestAllow = res.agyAllowCommands ?? nextAllow
      loadedAllowRef.current = latestAllow
      allowDirtyRef.current = false
      setPreset(res.preset)
      setAgyAllowCommands(latestAllow)
      setAgyBuiltInAllowCommands(res.agyBuiltInAllowCommands ?? agyBuiltInAllowCommands)
      setNewAllowRule('')
      setInherited(res.inherited)
      const syncNote = res.syncedTasks ? `（已同步到 ${res.syncedTasks} 个进行中的编排任务）` : ''
      toast.success((reqScope ? `已保存项目 ${reqScope} 的工作流配置` : '已保存全局工作流角色配置') + syncNote)
    } catch (e) {
      if (loadSeqRef.current !== mySeq) return
      toast.error(e instanceof Error ? e.message : String(e))
    } finally {
      setSaving(false)
    }
  }

  async function resetProjectOverride() {
    if (!scope || !preset) return
    const reqScope = scope
    const mySeq = ++loadSeqRef.current
    setSaving(true)
    try {
      const res = await workflowApi.savePreset(reqScope, preset, true, undefined, applyToActive)
      if (loadSeqRef.current !== mySeq) return
      setPreset(res.preset)
      if (res.agyAllowCommands) {
        loadedAllowRef.current = res.agyAllowCommands
        allowDirtyRef.current = false
        setAgyAllowCommands(res.agyAllowCommands)
      }
      if (res.agyBuiltInAllowCommands) setAgyBuiltInAllowCommands(res.agyBuiltInAllowCommands)
      setInherited(res.inherited)
      const syncNote = res.syncedTasks ? `（已同步到 ${res.syncedTasks} 个进行中的编排任务）` : ''
      toast.success(`项目 ${reqScope} 已恢复继承全局默认配置${syncNote}`)
    } catch (e) {
      if (loadSeqRef.current !== mySeq) return
      toast.error(e instanceof Error ? e.message : String(e))
    } finally {
      setSaving(false)
    }
  }

  function updateRole(key: 'pm' | 'architect' | 'developer', patch: Partial<RoleEndpoint>) {
    setPreset((cur) => (cur ? { ...cur, [key]: { ...cur[key], ...patch } } : cur))
  }

  function updateGuardian(patch: Partial<GuardianConfig>) {
    setPreset((cur) => {
      if (!cur) return cur
      const base = defaultGuardianConfig(cur.guardian)
      return { ...cur, guardian: { ...base, ...patch } }
    })
  }

  function updateGuardianRole(patch: Partial<RoleEndpoint>) {
    setPreset((cur) => {
      if (!cur) return cur
      const base = defaultGuardianConfig(cur.guardian)
      return { ...cur, guardian: { ...base, role: { ...base.role, ...patch } } }
    })
  }

  function updateReviewer(idx: number, patch: Partial<ReviewerSlot>) {
    setPreset((cur) => {
      if (!cur) return cur
      const next = cur.reviewers.slice()
      next[idx] = { ...next[idx], ...patch }
      return { ...cur, reviewers: next }
    })
  }

  function updateReviewerRole(idx: number, patch: Partial<RoleEndpoint>) {
    setPreset((cur) => {
      if (!cur) return cur
      const next = cur.reviewers.slice()
      next[idx] = { ...next[idx], role: { ...next[idx].role, ...patch } }
      return { ...cur, reviewers: next }
    })
  }

  function addReviewer() {
    setPreset((cur) => {
      if (!cur) return cur
      const used = new Set(cur.reviewers.map((r) => r.id))
      let n = cur.reviewers.length + 1
      while (used.has(`rev-${n}`)) n++
      return {
        ...cur,
        reviewers: [
          ...cur.reviewers,
          {
            id: `rev-${n}`,
            name: `审查员 ${n}`,
            enabled: true,
            role: defaultNewReviewerRole(agents),
          },
        ],
      }
    })
  }

  function removeReviewer(idx: number) {
    setPreset((cur) => (cur ? { ...cur, reviewers: cur.reviewers.filter((_, i) => i !== idx) } : cur))
  }

  function updateSteps(kind: 'setupSteps' | 'testSteps', steps: CommandStep[]) {
    setPreset((cur) => (cur ? { ...cur, [kind]: steps } : cur))
  }

  return (
    <div className="space-y-8">
      <Section title="配置范围" desc="可设置全局默认，或为特定项目覆盖专属角色模型与前置测试命令">
        <div className="flex flex-wrap items-center gap-3">
          <Select value={scope || '__global__'} disabled={saving} onValueChange={(v) => setScope(v === '__global__' ? '' : v)}>
            <SelectTrigger className="w-64">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="__global__">全局默认（所有项目）</SelectItem>
              {projects
                .filter((p) => !p.hidden)
                .map((p) => (
                  <SelectItem key={p.name} value={p.name}>
                    项目：{projectLabel(p)}
                  </SelectItem>
                ))}
            </SelectContent>
          </Select>
          {scope && (
            <span className="text-xs text-muted-foreground">
              {inherited ? '当前继承全局默认（保存后将生成项目独立配置）' : '已启用项目独立配置'}
            </span>
          )}
          {scope && !inherited && (
            <Button variant="outline" size="sm" onClick={() => void resetProjectOverride()} disabled={saving}>
              <RotateCcwIcon className="size-3.5" />
              恢复继承全局
            </Button>
          )}
        </div>
      </Section>

      {!preset ? (
        <div className="space-y-3">
          <Skeleton className="h-28 rounded-xl" />
          <Skeleton className="h-28 rounded-xl" />
        </div>
      ) : (
        <>
          <Section
            title="核心三角色模型配置"
            desc={`Claude 角色将自动遵循「reclaude」开关（当前：${useReclaude ? '已启用 reclaude' : '原生 claude'}）。程序员禁止选择只读或 plan 权限模式；主线前进或有冲突时派出的合入子代理也用程序员的配置。`}
          >
            <div className="space-y-3">
              <RoleRow
                title="产品经理（PM）"
                desc="负责与用户多轮对齐需求、建议研发档位，并在集成测试后对开发内容做最终需求复审"
                project={scope}
                value={preset.pm}
                onChange={(p) => updateRole('pm', p)}
              />
              <RoleRow
                title="架构师（Architect）"
                desc="制定架构、自由拆解任意 N 特性 × M 单元、处理争议仲裁与最终验收"
                project={scope}
                value={preset.architect}
                onChange={(p) => updateRole('architect', p)}
              />
              <RoleRow
                title="程序员（Developer）"
                desc="在独立 worktree 中编码与修复，支持按单任务或单单元临时覆写"
                project={scope}
                value={preset.developer}
                disallowReadOnly
                onChange={(p) => updateRole('developer', p)}
              />
            </div>
          </Section>

          <Section
            title="测试 + 多方独立审查员"
            desc="同一个执行单元完成前置测试后，将并行拉起全部已启用的审查员在冻结只读快照上独立审阅（例如同时开启 Codex + Claude + AGY）。"
          >
            <div className="space-y-3">
              {preset.reviewers.map((slot, idx) => (
                <div key={slot.id} className="rounded-xl border bg-card p-3.5">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex items-center gap-2.5">
                      <Switch checked={slot.enabled} onCheckedChange={(checked) => updateReviewer(idx, { enabled: checked })} />
                      <Input
                        value={slot.name}
                        onChange={(e) => updateReviewer(idx, { name: e.target.value })}
                        className="h-8 w-44 text-sm font-medium"
                        placeholder="审查员名称"
                      />
                    </div>
                    {preset.reviewers.length > 1 && (
                      <Button variant="ghost" size="icon-xs" aria-label="删除审查员" onClick={() => removeReviewer(idx)}>
                        <Trash2Icon className="size-3.5 text-muted-foreground" />
                      </Button>
                    )}
                  </div>
                  <div className="mt-3 grid gap-2.5 sm:grid-cols-3">
                    <div className="space-y-1">
                      <Label className="text-xs text-muted-foreground">CLI</Label>
                      <Select
                        value={slot.role.agent}
                        onValueChange={(v) => {
                          const nextAgent = v as Agent
                          const nextEffort = sanitizeEffortForAgent(nextAgent, slot.role.effort, 'xhigh')
                          updateReviewerRole(idx, {
                            agent: nextAgent,
                            model: '',
                            effort: nextEffort,
                            permissionMode: readOnlyModeForAgent(nextAgent),
                          })
                        }}
                      >
                        <SelectTrigger className="h-8 text-xs">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {pickableWorkflowAgents(agents, slot.role.agent).map((a) => (
                            <SelectItem key={a} value={a}>
                              {agentLabel[a]}
                              {!agents.includes(a) && '（已关闭）'}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                    <div className="space-y-1">
                      <Label className="text-xs text-muted-foreground">模型</Label>
                      <ModelSelect
                        agent={slot.role.agent}
                        project={scope}
                        value={slot.role.model ?? ''}
                        onChange={(m) => updateReviewerRole(idx, { model: m })}
                      />
                    </div>
                    <div className="space-y-1">
                      <Label className="text-xs text-muted-foreground">推理强度</Label>
                      <Select
                        value={slot.role.effort || '__default__'}
                        onValueChange={(v) => updateReviewerRole(idx, { effort: v === '__default__' ? '' : v })}
                      >
                        <SelectTrigger className="h-8 text-xs">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {effortsForAgent(slot.role.agent).map((e) => (
                            <SelectItem key={e.value} value={e.value}>
                              {e.label}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                  </div>
                </div>
              ))}
              <Button variant="outline" size="sm" onClick={addReviewer}>
                <PlusIcon className="size-3.5" />
                增加一方审查员
              </Button>
            </div>
          </Section>

          <Section title="并发调度与收敛护栏" desc="特性数与执行单元数无硬上限；最大并发数仅控制同时活跃的 CLI 进程数以保护服务器内存与速率限制。">
            <div className="grid gap-4 rounded-xl border bg-card p-4 sm:grid-cols-2 lg:grid-cols-5">
              <div className="space-y-1.5">
                <Label htmlFor="wf-max-conc" className="text-xs">
                  最大同时活跃 CLI 数
                </Label>
                <Input
                  id="wf-max-conc"
                  type="number"
                  min={1}
                  max={32}
                  value={preset.maxConcurrentAgents}
                  onChange={(e) => setPreset({ ...preset, maxConcurrentAgents: Math.max(1, Number(e.target.value) || 1) })}
                  className="h-8 tabular-nums"
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="wf-max-fix" className="text-xs">
                  单单元最大修复轮次
                </Label>
                <Input
                  id="wf-max-fix"
                  type="number"
                  min={1}
                  max={10}
                  value={preset.maxFixRounds}
                  onChange={(e) => setPreset({ ...preset, maxFixRounds: Math.max(1, Number(e.target.value) || 1) })}
                  className="h-8 tabular-nums"
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="wf-max-rb" className="text-xs">
                  最大无损重设次数
                </Label>
                <Input
                  id="wf-max-rb"
                  type="number"
                  min={0}
                  max={5}
                  value={preset.maxRollbacks}
                  onChange={(e) => setPreset({ ...preset, maxRollbacks: Math.max(0, Number(e.target.value) || 0) })}
                  className="h-8 tabular-nums"
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="wf-max-arch" className="text-xs">
                  超限架构师兜底次数
                </Label>
                <Input
                  id="wf-max-arch"
                  type="number"
                  min={0}
                  max={10}
                  value={preset.maxArchInterventions ?? 3}
                  onChange={(e) =>
                    setPreset({ ...preset, maxArchInterventions: Math.min(10, Math.max(0, Number(e.target.value) || 0)) })
                  }
                  className="h-8 tabular-nums"
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="wf-max-pmrev" className="text-xs">
                  PM 需求复审补差上限
                </Label>
                <Input
                  id="wf-max-pmrev"
                  type="number"
                  min={0}
                  max={5}
                  value={preset.maxPmReviewRounds ?? 2}
                  onChange={(e) =>
                    setPreset({ ...preset, maxPmReviewRounds: Math.min(5, Math.max(0, Number(e.target.value) || 0)) })
                  }
                  className="h-8 tabular-nums"
                />
              </div>
              <p className="text-xs text-muted-foreground sm:col-span-2 lg:col-span-5">
                单元超限或不收敛时先由架构师兜底诊断续修；全部单元合入集成分支后，架构师技术终验与产品经理需求复审并行自动执行——架构师判暂缓（hold）自动增量补差（最多 2 轮），PM 判小缺失直派程序员快修、大缺失交架构师增量拆解，最多自动打回 N 轮（fast 快速档跳过 PM 复审，填 0 关闭 PM 复审）。
              </p>
            </div>

            <div className="mt-3 space-y-2.5 rounded-xl border bg-card p-4">
              <div className="flex items-center justify-between gap-4">
                <div>
                  <p className="text-sm font-medium">架构拆分后先暂停由我确认（推荐开启）</p>
                  <p className="text-xs text-muted-foreground">审批架构师拆出的 N 特性 × M 单元与建议测试命令后再批量启动程序员</p>
                </div>
                <Switch
                  checked={preset.requirePlanApproval}
                  onCheckedChange={(checked) => setPreset({ ...preset, requirePlanApproval: checked })}
                />
              </div>
              <div className="flex items-center justify-between gap-4 border-t pt-2.5">
                <div>
                  <p className="text-sm font-medium">新 worktree 开工前运行基线测试冒烟</p>
                  <p className="text-xs text-muted-foreground">若干净分支测试就挂，自动标为「环境阻塞」而不消耗程序员修复轮次</p>
                </div>
                <Switch
                  checked={preset.runBaselineTests}
                  onCheckedChange={(checked) => setPreset({ ...preset, runBaselineTests: checked })}
                />
              </div>
            </div>
          </Section>

          {(() => {
            const g = defaultGuardianConfig(preset.guardian)
            const triggerInvalid = g.enabled && !g.hookWakeup && (g.intervalMinutes ?? 0) <= 0
            return (
              <Section
                title="流程守护者（可选）"
                desc="启动编排任务时可按需开启，用只读模型监督异常阻塞、静默卡顿与工具死循环；严禁替人批权限、强制放行或合入主线。"
              >
                <div className="space-y-4 rounded-xl border bg-card p-4">
                  <div className="flex items-center justify-between gap-4">
                    <div>
                      <p className="text-sm font-medium">新建任务默认启用守护者</p>
                      <p className="text-xs text-muted-foreground">
                        可在新建任务弹窗或任务详情页随时开关与微调；使用独立并发槽位，不与开发/审查进程争抢额度
                      </p>
                    </div>
                    <Switch
                      checked={g.enabled}
                      onCheckedChange={(checked) =>
                        updateGuardian({
                          enabled: checked,
                          hookWakeup: checked && !g.hookWakeup && (g.intervalMinutes ?? 0) <= 0 ? true : g.hookWakeup,
                        })
                      }
                    />
                  </div>

                  <div className="grid gap-2.5 border-t pt-3.5 sm:grid-cols-3">
                    <div className="space-y-1">
                      <Label className="text-xs text-muted-foreground">守护者 CLI（强制只读）</Label>
                      <Select
                        value={g.role.agent}
                        onValueChange={(v) => {
                          const nextAgent = v as Agent
                          const nextEffort = sanitizeEffortForAgent(nextAgent, g.role.effort, 'high')
                          updateGuardianRole({
                            agent: nextAgent,
                            model: '',
                            effort: nextEffort,
                            permissionMode: readOnlyModeForAgent(nextAgent),
                          })
                        }}
                      >
                        <SelectTrigger className="h-8 text-xs">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {pickableWorkflowAgents(agents, g.role.agent).map((a) => (
                            <SelectItem key={a} value={a}>
                              {agentLabel[a]}
                              {!agents.includes(a) && '（已关闭）'}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                    <div className="space-y-1">
                      <Label className="text-xs text-muted-foreground">模型（推荐轻量快模型）</Label>
                      <ModelSelect
                        agent={g.role.agent}
                        project={scope}
                        value={g.role.model ?? ''}
                        onChange={(m) => updateGuardianRole({ model: m })}
                      />
                    </div>
                    <div className="space-y-1">
                      <Label className="text-xs text-muted-foreground">推理强度</Label>
                      <Select
                        value={g.role.effort || '__default__'}
                        onValueChange={(v) => updateGuardianRole({ effort: v === '__default__' ? '' : v })}
                      >
                        <SelectTrigger className="h-8 text-xs">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {effortsForAgent(g.role.agent).map((e) => (
                            <SelectItem key={e.value} value={e.value}>
                              {e.label}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                  </div>

                  <div className="grid gap-3 border-t pt-3.5 sm:grid-cols-2 lg:grid-cols-5">
                    <div className="space-y-1">
                      <Label className="text-xs text-muted-foreground">介入策略</Label>
                      <Select
                        value={g.mode || 'auto_recover'}
                        onValueChange={(v) => updateGuardian({ mode: v as GuardianMode })}
                      >
                        <SelectTrigger className="h-8 text-xs">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="auto_recover">安全自动恢复</SelectItem>
                          <SelectItem value="diagnose">仅诊断与通知</SelectItem>
                        </SelectContent>
                      </Select>
                    </div>
                    <div className="space-y-1">
                      <Label className="text-xs text-muted-foreground">定时巡检周期</Label>
                      <Select
                        value={String(g.intervalMinutes ?? 5)}
                        onValueChange={(v) => updateGuardian({ intervalMinutes: Number(v) })}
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
                      <Label htmlFor="wf-guard-idle" className="text-xs text-muted-foreground">
                        静默阈值（分钟）
                      </Label>
                      <Input
                        id="wf-guard-idle"
                        type="number"
                        min={2}
                        max={60}
                        value={g.idleTimeoutMinutes || ''}
                        onChange={(e) =>
                          updateGuardian({ idleTimeoutMinutes: e.target.value === '' ? 0 : Number(e.target.value) })
                        }
                        onBlur={() =>
                          updateGuardian({
                            idleTimeoutMinutes: Math.min(60, Math.max(2, Math.round(g.idleTimeoutMinutes || 6))),
                          })
                        }
                        className="h-8 text-xs tabular-nums"
                      />
                    </div>
                    <div className="space-y-1">
                      <Label htmlFor="wf-guard-max" className="text-xs text-muted-foreground">
                        最大自动介入次数
                      </Label>
                      <Input
                        id="wf-guard-max"
                        type="number"
                        min={1}
                        max={30}
                        value={g.maxInterventions || ''}
                        onChange={(e) =>
                          updateGuardian({ maxInterventions: e.target.value === '' ? 0 : Number(e.target.value) })
                        }
                        onBlur={() =>
                          updateGuardian({
                            maxInterventions: Math.min(30, Math.max(1, Math.round(g.maxInterventions || 6))),
                          })
                        }
                        className="h-8 text-xs tabular-nums"
                      />
                    </div>
                    <div className="space-y-1">
                      <Label htmlFor="wf-guard-cd" className="text-xs text-muted-foreground">
                        同目标冷却（秒）
                      </Label>
                      <Input
                        id="wf-guard-cd"
                        type="number"
                        min={10}
                        max={3600}
                        value={g.cooldownSeconds || ''}
                        onChange={(e) =>
                          updateGuardian({ cooldownSeconds: e.target.value === '' ? 0 : Number(e.target.value) })
                        }
                        onBlur={() =>
                          updateGuardian({
                            cooldownSeconds: Math.min(3600, Math.max(10, Math.round(g.cooldownSeconds || 90))),
                          })
                        }
                        className="h-8 text-xs tabular-nums"
                      />
                    </div>
                  </div>

                  <div className="flex items-center justify-between gap-4 border-t pt-3">
                    <div>
                      <p className="text-sm font-medium">事件 Hook 实时唤醒</p>
                      <p className="text-xs text-muted-foreground">
                        单元阻塞、异常暂停、静默卡顿或工具死循环时经去抖合并实时唤醒；定时巡检则先跑零 Token 探针，命中异常才调模型
                      </p>
                    </div>
                    <Switch
                      checked={g.hookWakeup ?? true}
                      onCheckedChange={(checked) => updateGuardian({ hookWakeup: checked })}
                    />
                  </div>
                  {triggerInvalid && (
                    <p className="text-xs text-(--rc-error)">启用守护者时，事件 Hook 唤醒与定时巡检至少开启一项。</p>
                  )}
                </div>
              </Section>
            )
          })()}

          <Section
            title="AGY 无头只读命令白名单（全局）"
            desc="AGY 在 plan 只读模式（PM / 架构师 / AGY 审查）下运行于系统沙箱内；此处配置的命令前缀全局自动放行，不随单个项目配置重置。编排任务中点击「永久放行」也会自动添加到这里。"
          >
            <div className="space-y-3 rounded-xl border bg-card p-4">
              <div className="flex flex-wrap items-center gap-2">
                <Input
                  value={newAllowRule}
                  onChange={(e) => setNewAllowRule(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') {
                      e.preventDefault()
                      addAllowRule()
                    }
                  }}
                  placeholder="添加命令前缀，例如 python3、swift、go list"
                  className="h-8 flex-1 min-w-48 font-mono text-xs"
                />
                <Button type="button" variant="outline" size="sm" onClick={addAllowRule} disabled={!newAllowRule.trim()}>
                  <PlusIcon className="size-3.5" />
                  添加
                </Button>
              </div>

              {agyAllowCommands.length === 0 ? (
                <p className="text-xs text-muted-foreground">
                  暂未添加自定义永久放行命令。AGY 执行白名单外命令时会在编排页弹出审批卡，可按需选择「临时放行」或「永久放行」。
                </p>
              ) : (
                <div className="flex flex-wrap gap-1.5">
                  {agyAllowCommands.map((rule) => (
                    <Badge key={rule} variant="secondary" className="gap-1 pr-1 font-mono text-xs font-normal">
                      <ShieldCheckIcon className="size-3 text-muted-foreground" />
                      <span>{rule}</span>
                      <button
                        type="button"
                        aria-label={`移除 ${rule}`}
                        onClick={() => removeAllowRule(rule)}
                        className="ml-0.5 rounded-sm p-0.5 text-muted-foreground hover:bg-muted-foreground/15 hover:text-foreground"
                      >
                        <XIcon className="size-3" />
                      </button>
                    </Badge>
                  ))}
                </div>
              )}

              {agyBuiltInAllowCommands.length > 0 && (
                <Collapsible open={showBuiltInAllow} onOpenChange={setShowBuiltInAllow} className="border-t pt-2.5">
                  <CollapsibleTrigger className="flex items-center gap-1.5 text-xs text-muted-foreground hover:text-foreground">
                    <ChevronDownIcon className={`size-3.5 transition-transform ${showBuiltInAllow ? 'rotate-180' : ''}`} />
                    <span>内置只读命令白名单（默认放行，共 {agyBuiltInAllowCommands.length} 项）</span>
                  </CollapsibleTrigger>
                  <CollapsibleContent className="mt-2 flex flex-wrap gap-1.5">
                    {agyBuiltInAllowCommands.map((cmd) => (
                      <code key={cmd} className="rounded bg-muted/60 px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
                        {cmd}
                      </code>
                    ))}
                  </CollapsibleContent>
                </Collapsible>
              )}
            </div>
          </Section>

          <Section
            title="Worktree 环境准备与前置测试命令"
            desc="新建 worktree 缺少被 .gitignore 忽略的产物（如 ui/dist、node_modules）时，可在此配置 setup；未填测试命令时由架构师在计划中建议并经你确认。"
          >
            <div className="space-y-4">
              <CommandStepsEditor
                title="环境准备步骤（Setup）"
                steps={preset.setupSteps ?? []}
                onChange={(s) => updateSteps('setupSteps', s)}
                placeholderCmd="npm ci && npm run build"
              />
              <CommandStepsEditor
                title="前置测试步骤（Tests）"
                steps={preset.testSteps ?? []}
                onChange={(s) => updateSteps('testSteps', s)}
                placeholderCmd="go test ./..."
              />
            </div>
          </Section>

          <div className="flex flex-wrap items-center gap-4 pt-2">
            <Button variant="cta" onClick={() => void save()} disabled={saving}>
              <SaveIcon className="size-3.5" />
              {saving ? '保存中…' : '保存工作流配置'}
            </Button>
            <label className="flex cursor-pointer items-center gap-2 text-xs text-muted-foreground">
              <Switch checked={applyToActive} onCheckedChange={setApplyToActive} />
              <span>同时同步到进行中的编排任务（自动切用新审查员并重试审查异常单元）</span>
            </label>
          </div>
        </>
      )}
    </div>
  )
}

function RoleRow({
  title,
  desc,
  project,
  value,
  disallowReadOnly,
  onChange,
}: {
  title: string
  desc: string
  project: string
  value: RoleEndpoint
  disallowReadOnly?: boolean
  onChange: (patch: Partial<RoleEndpoint>) => void
}) {
  const { agents } = useData()
  const modes = agentModes[value.agent].filter(
    (m) => (value.agent === 'agy' ? m !== 'default' : true) && (!disallowReadOnly || (m !== 'plan' && m !== 'read-only')),
  )
  return (
    <div className="rounded-xl border bg-card p-3.5">
      <div className="mb-3">
        <p className="text-sm font-medium">{title}</p>
        <p className="text-xs text-muted-foreground">{desc}</p>
      </div>
      <div className="grid gap-2.5 sm:grid-cols-4">
        <div className="space-y-1">
          <Label className="text-xs text-muted-foreground">CLI</Label>
          <Select
            value={value.agent}
            onValueChange={(v) => {
              const a = v as Agent
              const defMode = roleDefaultModeForAgent(a, disallowReadOnly)
              const nextEffort = sanitizeEffortForAgent(a, value.effort, 'xhigh')
              onChange({ agent: a, model: '', effort: nextEffort, permissionMode: defMode })
            }}
          >
            <SelectTrigger className="h-8 text-xs">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {pickableWorkflowAgents(agents, value.agent).map((a) => (
                <SelectItem key={a} value={a}>
                  {agentLabel[a]}
                  {!agents.includes(a) && '（已关闭）'}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <div className="space-y-1">
          <Label className="text-xs text-muted-foreground">模型</Label>
          <ModelSelect agent={value.agent} project={project} value={value.model ?? ''} onChange={(m) => onChange({ model: m })} />
        </div>
        <div className="space-y-1">
          <Label className="text-xs text-muted-foreground">推理强度</Label>
          <Select value={value.effort || '__default__'} onValueChange={(v) => onChange({ effort: v === '__default__' ? '' : v })}>
            <SelectTrigger className="h-8 text-xs">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {effortsForAgent(value.agent).map((e) => (
                <SelectItem key={e.value} value={e.value}>
                  {e.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <div className="space-y-1">
          <Label className="text-xs text-muted-foreground">权限档位</Label>
          <Select value={value.permissionMode || modes[0]} onValueChange={(v) => onChange({ permissionMode: v })}>
            <SelectTrigger className="h-8 text-xs">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {modes.map((m) => (
                <SelectItem key={m} value={m}>
                  {m}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      </div>
    </div>
  )
}

const DEFAULT_MODEL = '__default__' // Select 的选项值不能是空串；存的时候还是空串（= CLI 自己的默认）

// 模型下拉：选项是这台机器上那个 CLI 报的模型（/api/catalog，和输入框下面、设置 → 对话用的是同一份），
// 常用的几个直接列，其余收在「更多」里（components/model-options.tsx）。目录里的 default 不单列，并进最上面的「默认」。
// 存的值可能是全名（预设里的 claude-fable-5-2），目录里那一项却是别名（fable）：按全名认出是哪一项来打勾，存的值不动；
// 认不出来的（这台机器的 CLI 没报这个模型）也列出来，不然下拉里看不到现在选的是什么
function ModelSelect({ agent, project, value, onChange }: { agent: Agent; project: string; value: string; onChange: (v: string) => void }) {
  const catalog = useCatalog(project, agent)
  const all = catalog?.models ?? []
  const def = all.find((m) => m.value === 'default')
  const models = all.filter((m) => m.value !== 'default')
  const isDefault = !value || value === 'default'
  const match = isDefault
    ? undefined
    : (models.find((m) => m.value === value) ?? models.find((m) => !!m.resolvedModel && sameModel(m.resolvedModel, value)))
  const selected = isDefault ? DEFAULT_MODEL : (match?.value ?? value)
  const picker = useModelSelect(agent, models, selected, (v) => onChange(v === DEFAULT_MODEL ? '' : v))
  const defName = def ? optionName(def) : ''
  const label = isDefault ? `默认${defName ? `（${defName}）` : ''}` : match ? optionName(match) : modelName(value, catalog)
  return (
    <Select value={selected} {...picker.select}>
      <SelectTrigger className="h-8 w-full text-xs">
        <SelectValue>
          <span className="truncate">{label}</span>
        </SelectValue>
      </SelectTrigger>
      <SelectContent>
        <ModelOption value={DEFAULT_MODEL} title="默认" hint={defName ? `${agentLabel[agent]} 自己的默认：${defName}` : `${agentLabel[agent]} 自己的默认模型`} />
        <SelectSeparator />
        {picker.main.map((m) => (
          <ModelOption key={m.value} value={m.value} title={optionName(m)} hint={m.description} />
        ))}
        {!catalog && <div className="px-2.5 py-2 text-xs text-muted-foreground">正在问 {agentLabel[agent]} 有哪些模型…</div>}
        {catalog && !models.length && <div className="px-2.5 py-2 text-xs text-muted-foreground">这台机器上的 {agentLabel[agent]} 没报模型列表</div>}
        {!isDefault && !match && <ModelOption value={value} title={modelName(value, catalog)} hint="这台机器上的 CLI 没报这个模型" />}
        <MoreModelsItem count={picker.more.length} expanded={picker.expanded} />
        {picker.expanded && picker.more.map((m) => <ModelOption key={m.value} value={m.value} title={optionName(m)} hint={m.description} />)}
      </SelectContent>
    </Select>
  )
}

function ModelOption({ value, title, hint }: { value: string; title: string; hint?: string }) {
  return (
    <SelectItem value={value}>
      <span className="grid">
        <span>{title}</span>
        {hint && <span className="text-xs text-muted-foreground">{hint}</span>}
      </span>
    </SelectItem>
  )
}

function CommandStepsEditor({
  title,
  steps,
  onChange,
  placeholderCmd,
}: {
  title: string
  steps: CommandStep[]
  onChange: (steps: CommandStep[]) => void
  placeholderCmd: string
}) {
  function add() {
    onChange([...steps, { name: '', cwd: '', argv: ['sh', '-c', ''], timeoutSeconds: 300 }])
  }
  function update(idx: number, patch: Partial<CommandStep>) {
    const next = steps.slice()
    next[idx] = { ...next[idx], ...patch }
    onChange(next)
  }
  function cmdText(st: CommandStep) {
    if (st.argv.length === 3 && st.argv[0] === 'sh' && st.argv[1] === '-c') return st.argv[2]
    return st.argv.join(' ')
  }
  return (
    <div className="rounded-xl border bg-card p-3.5">
      <div className="mb-2.5 flex items-center justify-between gap-2">
        <span className="text-sm font-medium">{title}</span>
        <Button variant="outline" size="xs" onClick={add}>
          <PlusIcon className="size-3" />
          添加步骤
        </Button>
      </div>
      {steps.length === 0 ? (
        <p className="text-xs text-muted-foreground">暂未配置步骤</p>
      ) : (
        <div className="space-y-2">
          {steps.map((st, idx) => (
            <div key={idx} className="grid gap-2 sm:grid-cols-[120px_1fr_90px_auto]">
              <Input
                value={st.cwd ?? ''}
                onChange={(e) => update(idx, { cwd: e.target.value })}
                placeholder="相对目录 (如 server)"
                className="h-8 font-mono text-xs"
              />
              <Input
                value={cmdText(st)}
                onChange={(e) => update(idx, { argv: ['sh', '-c', e.target.value], name: e.target.value.slice(0, 32) })}
                placeholder={placeholderCmd}
                className="h-8 font-mono text-xs"
              />
              <Input
                type="number"
                min={10}
                max={3600}
                value={st.timeoutSeconds || 300}
                onChange={(e) => update(idx, { timeoutSeconds: Number(e.target.value) || 300 })}
                className="h-8 font-mono text-xs tabular-nums"
                title="超时秒数"
              />
              <Button variant="ghost" size="icon-xs" aria-label="删除步骤" onClick={() => onChange(steps.filter((_, i) => i !== idx))}>
                <Trash2Icon className="size-3.5 text-muted-foreground" />
              </Button>
            </div>
          ))}
        </div>
      )}
    </div>
  )
}
