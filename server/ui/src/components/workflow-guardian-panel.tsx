import { useEffect, useState } from 'react'
import {
  AlertCircleIcon,
  ArrowUpRightIcon,
  CheckCircle2Icon,
  ClockIcon,
  FileTextIcon,
  Loader2Icon,
  RadarIcon,
  RefreshCwIcon,
  Settings2Icon,
  ShieldAlertIcon,
  ShieldCheckIcon,
  ShieldIcon,
  ZapIcon,
} from 'lucide-react'
import { toast } from 'sonner'
import { AgentBadge } from '@/components/agent-badge'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'
import { agentLabel, type Agent } from '@/lib/agents'
import { timeAgo } from '@/lib/format'
import { cn } from '@/lib/utils'
import {
  GUARDIAN_DECISION_LABEL,
  GUARDIAN_TRIGGER_LABEL,
  defaultGuardianConfig,
  formatElapsedCompact,
  guardianSummaryText,
  isTaskArchived,
  workflowApi,
  type GuardianConfig,
  type GuardianMode,
  type WorkflowGuardianEvent,
  type WorkflowTask,
} from '@/lib/workflow'

const INTERVAL_OPTIONS = [
  { value: '0', label: '关闭定时（仅 Hook）' },
  { value: '3', label: '每 3 分钟' },
  { value: '5', label: '每 5 分钟' },
  { value: '10', label: '每 10 分钟' },
  { value: '15', label: '每 15 分钟' },
  { value: '30', label: '每 30 分钟' },
]

function formatClock(ts?: number): string {
  if (!ts) return '—'
  const d = new Date(ts)
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

function decisionTone(decision: string): 'done' | 'running' | 'waiting' | 'error' | 'muted' {
  switch (decision) {
    case 'retry_unit':
    case 'resume_task':
    case 'nudge_channel':
      return 'running'
    case 'noop_wait':
      return 'done'
    case 'escalate_human':
      return 'waiting'
    case 'error':
      return 'error'
    default:
      return 'muted'
  }
}

export function WorkflowGuardianPanel({
  task,
  onTaskChange,
  onRefresh,
  onJumpTarget,
  onOpenArtifact,
}: {
  task: WorkflowTask
  onTaskChange: (t: WorkflowTask) => void
  onRefresh: () => Promise<void>
  onJumpTarget: (target: string) => void
  onOpenArtifact: (artifactId: string) => void
}) {
  const archived = isTaskArchived(task)
  const isTerminal = task.status === 'completed' || task.status === 'cancelled' || task.status === 'failed'
  const isMerging = task.status === 'merging'
  const canEdit = !archived && !isTerminal && !isMerging

  const currentCfg = defaultGuardianConfig(task.roleConfig.guardian)
  const gState = task.guardian
  const logs = gState?.logs ?? []
  const enabled = currentCfg.enabled
  const active = Boolean(gState?.active)

  const [draft, setDraft] = useState<GuardianConfig>(currentCfg)
  const [idleInput, setIdleInput] = useState(String(currentCfg.idleTimeoutMinutes ?? 6))
  const [maxIntervInput, setMaxIntervInput] = useState(String(currentCfg.maxInterventions ?? 6))
  const [cooldownInput, setCooldownInput] = useState(String(currentCfg.cooldownSeconds ?? 90))
  const [configOpen, setConfigOpen] = useState(false)
  const [saving, setSaving] = useState(false)
  const [checking, setChecking] = useState(false)
  const [now, setNow] = useState(() => Date.now())

  useEffect(() => {
    const synced = defaultGuardianConfig(task.roleConfig.guardian)
    setDraft(synced)
    setIdleInput(String(synced.idleTimeoutMinutes ?? 6))
    setMaxIntervInput(String(synced.maxInterventions ?? 6))
    setCooldownInput(String(synced.cooldownSeconds ?? 90))
  }, [
    task.id,
    task.roleConfig.guardian?.enabled,
    task.roleConfig.guardian?.mode,
    task.roleConfig.guardian?.hookWakeup,
    task.roleConfig.guardian?.intervalMinutes,
    task.roleConfig.guardian?.idleTimeoutMinutes,
    task.roleConfig.guardian?.maxInterventions,
    task.roleConfig.guardian?.cooldownSeconds,
    task.roleConfig.guardian?.role?.agent,
    task.roleConfig.guardian?.role?.model,
    task.roleConfig.guardian?.role?.effort,
  ])

  const clampNum = (raw: string, fallback: number, minVal: number, maxVal: number) => {
    const n = Number(raw)
    if (!Number.isFinite(n) || n <= 0) return fallback
    return Math.min(maxVal, Math.max(minVal, Math.round(n)))
  }

  useEffect(() => {
    if (!enabled || !canEdit) return
    setNow(Date.now())
    const id = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(id)
  }, [enabled, canEdit])

  const triggerInvalid = draft.enabled && !draft.hookWakeup && (draft.intervalMinutes ?? 0) <= 0

  const persistConfig = async (next: GuardianConfig, successMsg: string) => {
    if (!canEdit) return
    if (next.enabled && !next.hookWakeup && (next.intervalMinutes ?? 0) <= 0) {
      toast.error('启用守护者时，事件 Hook 唤醒与定时巡检至少开启一项')
      return
    }
    setSaving(true)
    try {
      const updated = await workflowApi.updateGuardian(task.id, next, task.version)
      onTaskChange(updated)
      toast.success(successMsg)
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e)
      toast.error(msg)
      if (msg.includes('期望版本') || msg.includes('状态已更新')) {
        void onRefresh()
      }
    } finally {
      setSaving(false)
    }
  }

  const toggleEnabled = (checked: boolean) => {
    const next: GuardianConfig = {
      ...draft,
      enabled: checked,
      idleTimeoutMinutes: clampNum(idleInput, 6, 2, 60),
      maxInterventions: clampNum(maxIntervInput, 6, 1, 30),
      cooldownSeconds: clampNum(cooldownInput, 90, 10, 3600),
      hookWakeup: checked && !draft.hookWakeup && (draft.intervalMinutes ?? 0) <= 0 ? true : draft.hookWakeup,
    }
    setDraft(next)
    void persistConfig(next, checked ? '已开启流程守护者' : '已关闭流程守护者')
  }

  const runManualCheck = async () => {
    if (!canEdit || checking || active) return
    setChecking(true)
    try {
      const updated = await workflowApi.checkGuardian(task.id)
      onTaskChange(updated)
      toast.success('已发起守护者实时巡检')
    } catch (e) {
      toast.error(e instanceof Error ? e.message : String(e))
    } finally {
      setChecking(false)
    }
  }

  const jumpIfReachable = (target?: string) => {
    if (!target || target === 'task') return
    if (target === 'pm' || target === 'architect' || task.units.some((u) => u.id === target)) {
      onJumpTarget(target)
    }
  }

  const isReachableTarget = (target?: string) =>
    Boolean(target && target !== 'task' && (target === 'pm' || target === 'architect' || task.units.some((u) => u.id === target)))

  const nextCheckRemain =
    enabled && !task.manualPaused && gState?.nextCheckAt && gState.nextCheckAt > now
      ? formatElapsedCompact(gState.nextCheckAt - now)
      : ''
  const mutedRemain = gState?.mutedUntil && gState.mutedUntil > now ? formatElapsedCompact(gState.mutedUntil - now) : ''
  const maxInterventions = currentCfg.maxInterventions ?? 6
  const usedInterventions = gState?.interventionsUsed ?? 0

  return (
    <div className="min-h-0 flex-1 space-y-4 overflow-y-auto p-3.5 text-xs">
      {/* 1. 状态与快捷操作头 */}
      <div className="space-y-3 rounded-xl border bg-card p-3.5">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="flex min-w-0 items-start gap-2.5">
            <div
              className={cn(
                'mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-lg border',
                active
                  ? 'border-(--rc-running)/40 bg-(--rc-running)/10 text-(--rc-running)'
                  : enabled
                    ? gState?.lastDecision === 'escalate_human' || gState?.lastDecision === 'error'
                      ? 'border-(--rc-waiting)/45 bg-(--rc-waiting)/10 text-(--rc-waiting)'
                      : 'border-(--rc-done)/35 bg-(--rc-done)/10 text-(--rc-done)'
                    : 'border-border bg-muted/50 text-muted-foreground',
              )}
            >
              {active ? (
                <Loader2Icon className="size-4 animate-spin" />
              ) : enabled ? (
                <ShieldCheckIcon className="size-4" />
              ) : (
                <ShieldIcon className="size-4" />
              )}
            </div>
            <div className="min-w-0">
              <div className="flex flex-wrap items-center gap-1.5">
                <h3 className="text-sm font-medium text-foreground">流程守护者</h3>
                <Badge variant={enabled ? 'secondary' : 'outline'} className="text-[10px]">
                  {active
                    ? '巡检中'
                    : !enabled
                      ? '未启用'
                      : task.manualPaused
                        ? '已随手动暂停静默'
                        : currentCfg.mode === 'diagnose'
                          ? '仅诊断通知'
                          : '守护中'}
                </Badge>
              </div>
              <p className="mt-1 text-muted-foreground">
                {active
                  ? gState?.activity || '正在只读分析当前阻塞与停滞信号…'
                  : enabled
                    ? `${guardianSummaryText(currentCfg)} · 只读诊断，严禁绕过人工门禁`
                    : '监听阻塞事件与静默卡顿，自动排查根因、执行安全恢复或推送告警。'}
              </p>
            </div>
          </div>

          <div className="flex shrink-0 items-center gap-2">
            <Switch
              checked={enabled}
              disabled={!canEdit || saving}
              onCheckedChange={toggleEnabled}
              aria-label="开关流程守护者"
            />
          </div>
        </div>

        {/* 遥测指标行（tabular-nums） */}
        <div className="flex flex-wrap items-center justify-between gap-2 border-t pt-2.5 text-[11px] text-muted-foreground tabular-nums">
          <div className="flex flex-wrap items-center gap-2">
            <span className="inline-flex items-center gap-1">
              <AgentBadge agent={currentCfg.role.agent} />
              <span className="font-mono text-foreground">{currentCfg.role.model || '默认'}</span>
            </span>
            <span>·</span>
            <span>
              自动介入 <strong className="font-mono text-foreground">{usedInterventions}/{maxInterventions}</strong>
            </span>
            <span>·</span>
            <span>
              巡检 <strong className="font-mono text-foreground">{gState?.checksCount ?? 0}</strong> 次
            </span>
            {gState?.lastCheckAt ? (
              <>
                <span>·</span>
                <span>上次 {timeAgo(gState.lastCheckAt)}</span>
              </>
            ) : null}
            {nextCheckRemain ? (
              <>
                <span>·</span>
                <span className="inline-flex items-center gap-1 text-foreground">
                  <ClockIcon className="size-3 text-muted-foreground" />
                  {nextCheckRemain} 后巡检
                </span>
              </>
            ) : null}
            {mutedRemain ? (
              <>
                <span>·</span>
                <span className="text-(--rc-waiting)">暂缓复查 {mutedRemain}</span>
              </>
            ) : null}
          </div>

          <div className="flex shrink-0 items-center gap-1.5">
            {canEdit && (
              <Button
                size="xs"
                variant="outline"
                disabled={checking || active}
                onClick={() => void runManualCheck()}
                title={enabled ? '立即运行一次守护者健康巡检' : '守护者未启用时仅执行只读诊断，不触发任何自动操作'}
              >
                {checking || active ? <Loader2Icon className="size-3 animate-spin" /> : <RadarIcon className="size-3" />}
                {enabled ? '立即巡检' : '只读诊断'}
              </Button>
            )}
            <Button size="xs" variant="ghost" onClick={() => setConfigOpen((v) => !v)}>
              <Settings2Icon className="size-3" />
              {configOpen ? '收起策略' : '配置策略'}
            </Button>
          </div>
        </div>

        {/* 展开式策略微调（无嵌套卡片，仅细分割线） */}
        <Collapsible open={configOpen} onOpenChange={setConfigOpen}>
          <CollapsibleTrigger className="sr-only">展开配置</CollapsibleTrigger>
          <CollapsibleContent className="space-y-3 border-t pt-3">
            <div className="grid gap-2.5 sm:grid-cols-2">
              <div className="space-y-1">
                <Label className="text-[11px] text-muted-foreground">介入策略</Label>
                <Select
                  value={draft.mode || 'auto_recover'}
                  disabled={!canEdit || saving}
                  onValueChange={(v) => setDraft((cur) => ({ ...cur, mode: v as GuardianMode }))}
                >
                  <SelectTrigger className="h-8 text-xs">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="auto_recover">安全自动恢复（推荐）</SelectItem>
                    <SelectItem value="diagnose">仅诊断与通知</SelectItem>
                  </SelectContent>
                </Select>
              </div>

              <div className="space-y-1">
                <Label className="text-[11px] text-muted-foreground">定时探针巡检周期</Label>
                <Select
                  value={String(draft.intervalMinutes ?? 5)}
                  disabled={!canEdit || saving}
                  onValueChange={(v) => setDraft((cur) => ({ ...cur, intervalMinutes: Number(v) }))}
                >
                  <SelectTrigger className="h-8 text-xs">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {INTERVAL_OPTIONS.map((opt) => (
                      <SelectItem key={opt.value} value={opt.value}>
                        {opt.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>

              <div className="space-y-1">
                <Label className="text-[11px] text-muted-foreground">守护者 CLI（强制只读）</Label>
                <Select
                  value={draft.role.agent}
                  disabled={!canEdit || saving}
                  onValueChange={(v) => {
                    const a = v as Agent
                    setDraft((cur) => ({
                      ...cur,
                      role: {
                        agent: a,
                        model: '',
                        effort: a === 'codex' && cur.role.effort === 'max' ? 'high' : cur.role.effort || 'medium',
                        permissionMode: a === 'codex' ? 'read-only' : a === 'agy' ? 'plan' : 'dontAsk',
                      },
                    }))
                  }}
                >
                  <SelectTrigger className="h-8 text-xs">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {(['claude', 'codex', 'agy'] as Agent[]).map((a) => (
                      <SelectItem key={a} value={a}>
                        {agentLabel[a]}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>

              <div className="space-y-1">
                <Label className="text-[11px] text-muted-foreground">静默卡顿阈值（分钟）</Label>
                <Input
                  type="number"
                  min={2}
                  max={60}
                  disabled={!canEdit || saving}
                  value={idleInput}
                  onChange={(e) => setIdleInput(e.target.value)}
                  onBlur={() => {
                    const v = clampNum(idleInput, 6, 2, 60)
                    setIdleInput(String(v))
                    setDraft((cur) => ({ ...cur, idleTimeoutMinutes: v }))
                  }}
                  className="h-8 text-xs tabular-nums"
                />
              </div>

              <div className="space-y-1">
                <Label className="text-[11px] text-muted-foreground">自动介入次数上限</Label>
                <Input
                  type="number"
                  min={1}
                  max={30}
                  disabled={!canEdit || saving}
                  value={maxIntervInput}
                  onChange={(e) => setMaxIntervInput(e.target.value)}
                  onBlur={() => {
                    const v = clampNum(maxIntervInput, 6, 1, 30)
                    setMaxIntervInput(String(v))
                    setDraft((cur) => ({ ...cur, maxInterventions: v }))
                  }}
                  className="h-8 text-xs tabular-nums"
                />
              </div>

              <div className="space-y-1">
                <Label className="text-[11px] text-muted-foreground">同目标冷却（秒）</Label>
                <Input
                  type="number"
                  min={10}
                  max={3600}
                  disabled={!canEdit || saving}
                  value={cooldownInput}
                  onChange={(e) => setCooldownInput(e.target.value)}
                  onBlur={() => {
                    const v = clampNum(cooldownInput, 90, 10, 3600)
                    setCooldownInput(String(v))
                    setDraft((cur) => ({ ...cur, cooldownSeconds: v }))
                  }}
                  className="h-8 text-xs tabular-nums"
                />
              </div>
            </div>

            <div className="flex items-center justify-between gap-3 rounded-lg bg-muted/40 px-3 py-2">
              <div className="min-w-0">
                <p className="font-medium text-foreground">事件 Hook 实时唤醒</p>
                <p className="text-[11px] text-muted-foreground">单元阻塞、异常暂停、静默超时或工具死循环时自动去抖唤醒</p>
              </div>
              <Switch
                checked={draft.hookWakeup ?? true}
                disabled={!canEdit || saving}
                onCheckedChange={(v) => setDraft((cur) => ({ ...cur, hookWakeup: v }))}
              />
            </div>

            {triggerInvalid && (
              <p className="text-[11px] text-(--rc-error)">启用守护者时，事件 Hook 唤醒与定时巡检至少开启一项。</p>
            )}

            <div className="flex items-center justify-between gap-2">
              <span className="text-[11px] text-muted-foreground">定时巡检先跑零 Token 健康探针，仅异常信号才唤醒模型。</span>
              <Button
                size="xs"
                variant="cta"
                disabled={!canEdit || saving || triggerInvalid}
                onClick={() => {
                  const normalized: GuardianConfig = {
                    ...draft,
                    idleTimeoutMinutes: clampNum(idleInput, 6, 2, 60),
                    maxInterventions: clampNum(maxIntervInput, 6, 1, 30),
                    cooldownSeconds: clampNum(cooldownInput, 90, 10, 3600),
                  }
                  setDraft(normalized)
                  setIdleInput(String(normalized.idleTimeoutMinutes))
                  setMaxIntervInput(String(normalized.maxInterventions))
                  setCooldownInput(String(normalized.cooldownSeconds))
                  void persistConfig(normalized, '已更新守护者策略')
                }}
              >
                {saving ? <Loader2Icon className="size-3 animate-spin" /> : null}
                保存策略
              </Button>
            </div>
          </CollapsibleContent>
        </Collapsible>
      </div>

      {/* 2. 最新诊断焦点提示条 */}
      {(gState?.lastSummary || gState?.lastError) && (
        <div
          className={cn(
            'space-y-1.5 rounded-xl border p-3',
            gState.lastError
              ? 'border-(--rc-error)/40 bg-(--rc-error)/[0.05]'
              : gState.lastDecision === 'escalate_human'
                ? 'border-(--rc-waiting)/45 bg-(--rc-waiting)/[0.05]'
                : gState.lastDecision === 'noop_wait'
                  ? 'border-(--rc-done)/35 bg-(--rc-done)/[0.04]'
                  : 'border-border bg-muted/30',
          )}
        >
          <div className="flex items-center justify-between gap-2">
            <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
              {gState.lastError ? (
                <AlertCircleIcon className="size-3.5 text-(--rc-error)" />
              ) : gState.lastDecision === 'escalate_human' ? (
                <ShieldAlertIcon className="size-3.5 text-(--rc-waiting)" />
              ) : (
                <CheckCircle2Icon className="size-3.5 text-(--rc-done)" />
              )}
              <span>最近结论：{GUARDIAN_DECISION_LABEL[gState.lastDecision || ''] ?? (gState.lastError ? '巡检异常' : '已巡检')}</span>
            </span>
            {isReachableTarget(gState.lastTarget) && (
              <Button size="xs" variant="ghost" onClick={() => jumpIfReachable(gState.lastTarget)}>
                定位 {gState.lastTarget}
                <ArrowUpRightIcon className="size-3" />
              </Button>
            )}
          </div>
          <p className="leading-relaxed text-foreground">{gState.lastError || gState.lastSummary}</p>
          {gState.lastRecommended && (
            <p className="text-[11px] text-muted-foreground">建议操作：{gState.lastRecommended}</p>
          )}
        </div>
      )}

      {/* 3. 巡检与介入审计时间线 */}
      <div className="space-y-2">
        <div className="flex items-center justify-between gap-2">
          <h4 className="font-medium text-muted-foreground tabular-nums">巡检与介入记录（{logs.length}）</h4>
          {enabled && (
            <span className="inline-flex items-center gap-1 text-[11px] text-muted-foreground">
              <ZapIcon className="size-3" />
              {currentCfg.hookWakeup ? 'Hook 监听中' : '仅定时巡检'}
            </span>
          )}
        </div>

        {logs.length === 0 ? (
          <div className="flex flex-col items-center justify-center gap-2 rounded-xl border border-dashed px-4 py-10 text-center">
            <ShieldIcon className="size-6 text-muted-foreground/60" />
            {enabled ? (
              <>
                <p className="font-medium text-foreground">当前流程健康，尚无异常介入记录</p>
                <p className="max-w-xs text-muted-foreground">
                  发生单元阻塞、异常暂停、静默超限或工具死循环时，守护者会自动诊断并在此留下完整审计轨迹。
                </p>
              </>
            ) : (
              <>
                <p className="font-medium text-foreground">守护者未开启</p>
                <p className="max-w-xs text-muted-foreground">
                  开启后可在长任务无人值守期间监督阻塞、静默与异常暂停，在安全红线内自动重试或推送根因告警。
                </p>
                {canEdit && (
                  <Button size="xs" variant="outline" disabled={saving} onClick={() => toggleEnabled(true)}>
                    <ShieldCheckIcon className="size-3" />
                    为当前任务开启守护者
                  </Button>
                )}
              </>
            )}
          </div>
        ) : (
          <div className="divide-y overflow-hidden rounded-xl border bg-card">
            {[...logs].reverse().map((ev) => (
              <GuardianLogRow
                key={ev.id}
                ev={ev}
                canJump={isReachableTarget(ev.target)}
                onJump={() => jumpIfReachable(ev.target)}
                onOpenArtifact={() => ev.artifactId && onOpenArtifact(ev.artifactId)}
              />
            ))}
          </div>
        )}
      </div>
    </div>
  )
}

function GuardianLogRow({
  ev,
  canJump,
  onJump,
  onOpenArtifact,
}: {
  ev: WorkflowGuardianEvent
  canJump: boolean
  onJump: () => void
  onOpenArtifact: () => void
}) {
  const tone = decisionTone(ev.decision)
  return (
    <div className="space-y-1.5 px-3.5 py-2.5">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-1.5">
          <span
            className={cn(
              'inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[10px] font-medium',
              tone === 'done'
                ? 'bg-(--rc-done)/12 text-(--rc-done)'
                : tone === 'running'
                  ? 'bg-(--rc-running)/12 text-(--rc-running)'
                  : tone === 'waiting'
                    ? 'bg-(--rc-waiting)/15 text-(--rc-waiting)'
                    : tone === 'error'
                      ? 'bg-(--rc-error)/12 text-(--rc-error)'
                      : 'bg-muted text-muted-foreground',
            )}
          >
            {ev.applied && <RefreshCwIcon className="size-2.5" />}
            {GUARDIAN_DECISION_LABEL[ev.decision] ?? ev.decision}
          </span>
          <span className="rounded bg-muted px-1.5 py-0.5 text-[10px] text-muted-foreground">
            {GUARDIAN_TRIGGER_LABEL[ev.trigger] ?? ev.trigger}
          </span>
          {ev.target && (
            canJump ? (
              <button
                type="button"
                onClick={onJump}
                className="inline-flex items-center gap-0.5 font-mono text-[11px] font-medium text-primary hover:underline"
              >
                {ev.target}
                <ArrowUpRightIcon className="size-2.5" />
              </button>
            ) : (
              <span className="font-mono text-[11px] text-muted-foreground">{ev.target}</span>
            )
          )}
        </div>
        <span className="font-mono text-[11px] text-muted-foreground tabular-nums">{formatClock(ev.at)}</span>
      </div>

      {ev.signal && <p className="text-[11px] text-muted-foreground">信号：{ev.signal}</p>}
      <p className="leading-relaxed text-foreground">{ev.diagnosis}</p>
      {ev.actionNote && <p className="text-[11px] text-muted-foreground">{ev.actionNote}</p>}
      {ev.recommendedStep && <p className="text-[11px] text-(--rc-waiting)">建议：{ev.recommendedStep}</p>}
      {ev.artifactId && (
        <div className="pt-0.5">
          <button
            type="button"
            onClick={onOpenArtifact}
            className="inline-flex items-center gap-1 text-[11px] text-muted-foreground hover:text-foreground hover:underline"
          >
            <FileTextIcon className="size-3" />
            在产物中查看完整报告
          </button>
        </div>
      )}
    </div>
  )
}
