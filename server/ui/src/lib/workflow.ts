import { api } from '@/lib/api'
import type { Agent } from '@/lib/agents'

export type RoleEndpoint = {
  agent: Agent
  model?: string
  effort?: string
  permissionMode?: string
}

export type ReviewerSlot = {
  id: string
  name: string
  enabled: boolean
  role: RoleEndpoint
}

export type CommandStep = {
  name?: string
  cwd?: string
  argv: string[]
  timeoutSeconds?: number
}

export type GuardianMode = 'diagnose' | 'auto_recover'

export type GuardianConfig = {
  enabled: boolean
  role: RoleEndpoint
  mode?: GuardianMode
  hookWakeup?: boolean
  intervalMinutes?: number
  idleTimeoutMinutes?: number
  maxInterventions?: number
  cooldownSeconds?: number
}

export type WorkflowGuardianEvent = {
  id: string
  at: number
  trigger: string
  signal: string
  decision: 'noop_wait' | 'nudge_channel' | 'retry_unit' | 'resume_task' | 'escalate_human' | 'error' | 'skipped' | string
  target?: string
  diagnosis: string
  actionNote?: string
  recommendedStep?: string
  applied?: boolean
  artifactId?: string
}

export type WorkflowGuardianState = {
  active?: boolean
  activity?: string
  lastCheckAt?: number
  lastWakeAt?: number
  lastTrigger?: string
  interventionsUsed: number
  checksCount: number
  lastSummary?: string
  lastDecision?: string
  lastTarget?: string
  lastRecommended?: string
  lastError?: string
  nextCheckAt?: number
  mutedUntil?: number
  logs?: WorkflowGuardianEvent[]
}

export type WorkflowPresetConfig = {
  pm: RoleEndpoint
  architect: RoleEndpoint
  developer: RoleEndpoint
  reviewers: ReviewerSlot[]
  guardian?: GuardianConfig
  maxConcurrentAgents: number
  maxFixRounds: number
  maxRollbacks: number
  /** 超限后架构师兜底介入次数上限（单元级），0 表示关闭、超限直接转人工 */
  maxArchInterventions?: number
  /** 集成测试通过后产品经理需求复审最大自动补差轮次（0 表示关闭，fast 档默认跳过） */
  maxPmReviewRounds?: number
  requirePlanApproval: boolean
  runBaselineTests: boolean
  setupSteps?: CommandStep[]
  testSteps?: CommandStep[]
}

export type WorkflowFeature = {
  id: string
  seq: number
  title: string
  summary?: string
  dependsOn?: string[]
  status: 'pending' | 'running' | 'done' | 'failed' | 'blocked'
}

export type WorkflowSubagent = {
  id: string
  name?: string
  description?: string
  status: 'running' | 'done' | 'error'
  step?: string
  startedAt?: number
  updatedAt?: number
}

export type WorkflowIssue = {
  id: string
  severity: 'P0' | 'P1' | 'P2'
  file: string
  line?: number
  title: string
  evidence: string
  fixHint?: string
  sources?: string[]
  status?: 'open' | 'fixed' | 'frozen_p2' | 'waived'
  firstRound?: number
  lastRound?: number
}

export type IssueResolution = {
  issueId: string
  status: 'fixed' | 'not_fixed'
  note?: string
}

export type WorkflowPMGap = {
  id: string
  severity: 'blocking' | 'note'
  title: string
  specRef?: string
  evidence: string
  fixHint?: string
  status?: 'open' | 'fixed' | 'frozen_note' | 'waived'
  firstRound?: number
  lastRound?: number
}

export type PMGapResolution = {
  gapId: string
  status: 'fixed' | 'not_fixed'
  note?: string
}

export type WorkflowPMReviewRound = {
  round: number
  integrationSha: string
  prevReviewedSha?: string
  verdict: 'approve' | 'minor_fix' | 'major_replan' | 'skipped' | string
  summary: string
  blockingCount: number
  noteCount: number
  gaps?: WorkflowPMGap[]
  resolutions?: PMGapResolution[]
  fixBrief?: string
  fixAcceptance?: string[]
  replanBrief?: string
  actionTaken?: string
  spawnedUnitIds?: string[]
  artifactId?: string
  createdAt: number
  finishedAt?: number
}

export type WorkflowReview = {
  id: string
  slotId: string
  slotName: string
  agent: Agent
  model?: string
  effort?: string
  candidateSha: string
  status: 'queued' | 'running' | 'done' | 'error'
  verdict?: 'approve' | 'request_changes' | 'rollback_and_redesign'
  scopeNote?: string
  redesignPlan?: string
  issues?: WorkflowIssue[]
  issueResolutions?: IssueResolution[]
  logArtifactId?: string
  error?: string
  startedAt?: number
  finishedAt?: number
}

export type WorkflowRound = {
  round: number
  attempt: number
  baseSha: string
  prevSha?: string
  candidateSha?: string
  testStatus: 'pending' | 'running' | 'passed' | 'failed' | 'skipped' | 'unconfigured' | 'env_blocked'
  testArtifactId?: string
  testSummary?: string
  reviews?: WorkflowReview[]
  verdict?: string
  p0Count: number
  p1Count: number
  p2Count: number
  summaryArtifactId?: string
  redesignPlan?: string
  /** 本轮超限后架构师兜底介入的诊断与修复指导（Markdown） */
  archGuidance?: string
  createdAt: number
  finishedAt?: number
}

export type WorkflowAttempt = {
  attempt: number
  branchName: string
  worktreePath: string
  headSha: string
  reason: string
  redesignPlan?: string
  supersededAt: number
}

export type WorkflowUnit = {
  id: string
  featureId: string
  seq: number
  title: string
  brief: string
  acceptance?: string[]
  hintPaths?: string[]
  dependsOn?: string[]
  suggestedTests?: CommandStep[]
  approvedTests?: CommandStep[]
  devOverride?: RoleEndpoint
  source?: 'pm_minor_fix' | 'pm_major_replan' | 'arch_hold_replan' | ''
  pmReviewRound?: number
  status: string
  activeActor: string
  activity?: string
  humanTakeover?: boolean
  terminalChatId?: string
  generation: number
  attempt: number
  currentRound: number
  reviewRound?: number
  fixCount: number
  rollbackCount: number
  archInterventions?: number
  setupDone?: boolean
  baselineDone?: boolean
  failedPhase?: string
  baseSha?: string
  checkpointSha?: string
  candidateSha?: string
  prevReviewedSha?: string
  worktreePath?: string
  branchName?: string
  activeRunId?: string
  devSessionId?: string
  nativeSubagents?: WorkflowSubagent[]
  conflictFiles?: string[]
  supersededAttempts?: WorkflowAttempt[]
  rounds?: WorkflowRound[]
  openIssues?: WorkflowIssue[]
  lastError?: string
  waitingReason?: string
  startedAt?: number
  finishedAt?: number
  updatedAt: number
}

export type WorkflowRun = {
  id: string
  taskId: string
  unitId?: string
  role: string
  reviewerSlot?: string
  attempt: number
  round: number
  generation: number
  nonce: string
  agent: Agent
  transport: string
  nativeSessionId?: string
  workDir: string
  requestedCfg: RoleEndpoint
  actualModel?: string
  candidateSha?: string
  state: string
  error?: string
  startedAt: number
  finishedAt?: number
}

export type WorkflowArtifact = {
  id: string
  kind: string
  name: string
  unitId?: string
  round?: number
  mimeType: string
  size: number
  createdAt: number
}

export type WorkflowMsg = {
  id: string
  role: 'user' | 'assistant' | 'tool' | 'system' | 'thinking'
  author?: string
  agent?: Agent
  toolName?: string
  text: string
  isError?: boolean
  streaming?: boolean
  at: number
}

export type WorkflowPermissionReq = {
  id: string
  taskId: string
  unitId?: string
  runId: string
  role: string
  agent: Agent
  tool: string
  summary: string
  detail?: unknown
  allowRules?: string[]
  canPermanent?: boolean
  createdAt: number
}

export type WorkflowTask = {
  id: string
  shortId: string
  version: number
  metaVersion?: number
  project: string
  projectPath: string
  title: string
  rawPrompt: string
  tier: string
  status: string
  pausedFromStatus?: string
  manualPaused?: boolean
  pauseKind?: 'manual' | 'hold' | 'abnormal' | ''
  baseBranch: string
  baseSha: string
  currentBaseSha?: string
  integrationBranch?: string
  integrationSha?: string
  integrationWorkDir?: string
  pmStep: string
  pmRunId?: string
  architectStep: string
  architectRunId?: string
  finalVerdict?: 'approve' | 'hold' | ''
  finalSummary?: string
  finalBlockers?: string[]
  holdSource?: 'architect' | 'pm_budget' | 'both' | ''
  archHoldRemediationsUsed?: number
  archHoldExtraBudget?: number
  pmReviewRound?: number
  pmRemediationsUsed?: number
  pmReviewExtraBudget?: number
  pmReviewVerdict?: 'approve' | 'minor_fix' | 'major_replan' | 'skipped' | 'waived' | ''
  pmReviewSummary?: string
  pmReviewArtifactId?: string
  pmReviewedSha?: string
  pmOpenGaps?: WorkflowPMGap[]
  pmReviews?: WorkflowPMReviewRound[]
  pendingDeltaNote?: string
  deltaAttachToLastPmReview?: boolean
  cleanupWarning?: string
  mergeSummary?: string // 合入主线的结果说明（冲突处理、未提交改动的去向）
  planDigest?: string
  roleConfig: WorkflowPresetConfig
  specSummary?: string
  specArtifactId?: string
  archArtifactId?: string
  planArtifactId?: string
  acceptArtifactId?: string
  suggestedTier?: string
  waitingReason?: string
  lastError?: string
  features: WorkflowFeature[]
  units: WorkflowUnit[]
  runs: WorkflowRun[]
  artifacts: WorkflowArtifact[]
  messages: Record<string, WorkflowMsg[]>
  channelActivity?: Record<string, string>
  channelStartedAt?: Record<string, number>
  channelSubagents?: Record<string, WorkflowSubagent[]>
  permissions?: WorkflowPermissionReq[]
  tempAgyAllowCommands?: string[]
  guardian?: WorkflowGuardianState
  createdAt: number
  updatedAt: number
  archivedAt?: number
}

export type ReviewBadgeInfo = {
  slotId: string
  slotName: string
  agent: Agent
  status: string
  verdict?: string
  p0: number
  p1: number
}

export type WorkflowUnitDigest = {
  id: string
  featureId: string
  seq: number
  title: string
  status: string
  activeActor: string
  activity?: string
  currentRound: number
  devAgent: Agent
  devModel?: string
  subagentCount: number
  openP0: number
  openP1: number
  reviews?: ReviewBadgeInfo[]
  dependsOn?: string[]
}

export type WorkflowTaskSummary = {
  id: string
  shortId: string
  version: number
  metaVersion?: number
  project: string
  title: string
  tier: string
  status: string
  pmStep: string
  architectStep: string
  baseBranch: string
  integrationBranch?: string
  waitingReason?: string
  waitingCount: number
  activeUnits: number
  reviewingUnits: number
  doneUnits: number
  totalUnits: number
  featureCount: number
  pendingPermissions: number
  activeChannel?: string
  liveActivity?: string
  liveNote?: string
  activeStartedAt?: number
  lastActivityAt?: number
  activeToolCount?: number
  activeSubagents?: number
  guardianEnabled?: boolean
  guardianActive?: boolean
  guardianInterventions?: number
  guardianLastDecision?: string
  pmReviewRound?: number
  pmReviewVerdict?: string
  holdSource?: string
  features?: WorkflowFeature[]
  units?: WorkflowUnitDigest[]
  createdAt: number
  updatedAt: number
  archivedAt?: number
}

export type WorkflowEvent = {
  seq: number
  taskId: string
  kind: string
  channel?: string
  payload?: unknown
  at: number
}

export const ARCH_STEPS = [
  { key: 'understand', label: '需求理解' },
  { key: 'design', label: '架构设计' },
  { key: 'dispatch', label: '分派任务' },
  { key: 'monitor', label: '等待完成' },
  { key: 'accept', label: '验收合入' },
] as const

export function archStepIndex(step: string): number {
  if (step === 'done') return ARCH_STEPS.length
  return ARCH_STEPS.findIndex((s) => s.key === step)
}

export const TASK_STATUS_LABEL: Record<string, string> = {
  intake: '需求沟通中',
  awaiting_confirm: '待确认需求',
  planning: '架构设计中',
  awaiting_plan_approval: '待审批计划',
  executing: '并行执行中',
  integrating: '集成验证中',
  final_review: '终验复审中',
  delta_planning: '缺失增量规划中',
  awaiting_merge: '待合入主线',
  merging: '合入主线中',
  completed: '已完成',
  pausing: '暂停中',
  paused: '已暂停',
  cancelling: '取消中',
  cancelled: '已取消',
  failed: '已失败',
}

type GateLiveFields = { status: string; liveActivity?: string; channelActivity?: Record<string, string> }

/** 状态停在待确认 / 待审批，但 PM / 架构师仍在回复：还轮不到用户操作（总览摘要看 liveActivity，详情看 channelActivity）。 */
export function isGateGenerating(t: GateLiveFields): boolean {
  if (t.status === 'awaiting_confirm') return Boolean(t.channelActivity?.pm || t.liveActivity)
  if (t.status === 'awaiting_plan_approval') return Boolean(t.channelActivity?.architect || t.liveActivity)
  return false
}

export function taskStatusLabel(t: GateLiveFields): string {
  if (isGateGenerating(t)) return t.status === 'awaiting_confirm' ? '产品经理回复中' : '架构师回复中'
  return TASK_STATUS_LABEL[t.status] ?? t.status
}

export const UNIT_STATUS_LABEL: Record<string, string> = {
  queued: '排队中',
  waiting_dependencies: '等待依赖',
  preparing: '准备环境',
  coding: '编码中',
  testing: '测试中',
  reviewing: '多方审查中',
  aggregating: '汇总裁决',
  merging: '合并中',
  done: '已合入',
  waiting_human: '待人工处理',
  environment_blocked: '环境阻塞',
  runner_error: '执行器异常',
  merge_conflict: '合并冲突',
  paused: '已暂停',
  cancelled: '已取消',
}

export function isUnitBlocked(status: string): boolean {
  return status === 'waiting_human' || status === 'environment_blocked' || status === 'runner_error' || status === 'merge_conflict'
}

export function isUnitActive(status: string): boolean {
  return status === 'preparing' || status === 'coding' || status === 'testing' || status === 'reviewing' || status === 'aggregating' || status === 'merging'
}

export function countOpenBlockingIssues(issues?: WorkflowIssue[]): { p0: number; p1: number } {
  let p0 = 0
  let p1 = 0
  for (const i of issues ?? []) {
    if (i.status === 'fixed' || i.status === 'waived') continue
    if (i.severity === 'P0') p0++
    else if (i.severity === 'P1') p1++
  }
  return { p0, p1 }
}

export function isTaskArchived(t: { archivedAt?: number }): boolean {
  return Boolean(t.archivedAt && t.archivedAt > 0)
}

export function isTaskWaiting(t: Pick<WorkflowTaskSummary, 'status' | 'waitingCount' | 'archivedAt' | 'liveActivity'>): boolean {
  if (isTaskArchived(t)) return false
  if (isGateGenerating(t)) return t.waitingCount > 0
  return (
    t.waitingCount > 0 ||
    t.status === 'awaiting_confirm' ||
    t.status === 'awaiting_plan_approval' ||
    t.status === 'awaiting_merge'
  )
}

export const WRAP_UP_PLAN_PROMPT =
  '请停止继续大范围扫描，基于目前已完成的代码调研，立即整理架构设计并按格式输出完整方案与 <wf-plan> 规划块。'

export const PM_CONTINUE_PROMPT =
  '你上一轮没有产出需求规格。请基于已经读过的内容继续，不用从头重查，完成需求梳理，并给出需要我确认的问题和规格摘要。'

/** 权限审批卡片归属的频道：单元 > 架构师 / 合入子代理 > PM */
export function permissionChannel(p: Pick<WorkflowPermissionReq, 'unitId' | 'role'>): string {
  return p.unitId || (p.role === 'architect' || p.role === 'merger' ? p.role : 'pm')
}

export function preferredChannelForTask(task: WorkflowTask): string {
  if (task.status === 'merging') return 'merger'
  if (task.channelActivity?.pm && !task.channelActivity?.architect) return 'pm'
  if (task.channelActivity?.architect) return 'architect'
  if (task.status === 'paused' && task.pauseKind === 'hold' && task.holdSource === 'pm_budget') return 'pm'
  if (
    task.status === 'planning' ||
    task.status === 'delta_planning' ||
    task.status === 'awaiting_plan_approval' ||
    task.status === 'integrating' ||
    task.status === 'final_review' ||
    task.status === 'awaiting_merge' ||
    (task.pmStep === 'done' && task.status !== 'intake' && task.status !== 'awaiting_confirm')
  ) {
    return 'architect'
  }
  return 'pm'
}

export function canReplanTask(
  task: Pick<WorkflowTask, 'status' | 'pausedFromStatus' | 'pmStep' | 'specArtifactId' | 'integrationBranch' | 'archivedAt'>,
): boolean {
  if (isTaskArchived(task) || task.integrationBranch) return false
  if (task.status === 'planning' || task.status === 'awaiting_plan_approval') return true
  if (task.status === 'paused') {
    if (task.pausedFromStatus === 'planning' || task.pausedFromStatus === 'awaiting_plan_approval') return true
    if (!task.pausedFromStatus) return task.pmStep === 'done' || Boolean(task.specArtifactId)
  }
  return false
}

export function channelStartedAtOf(task: WorkflowTask, ch: string): number {
  const direct = task.channelStartedAt?.[ch]
  if (direct && direct > 0) return direct
  const runs = task.runs ?? []
  const isRunActive = (r?: WorkflowRun) => Boolean(r && r.startedAt && (r.state === 'running' || r.state === 'launching'))
  if (ch === 'pm') {
    const byId = task.pmRunId ? runs.find((r) => r.id === task.pmRunId) : undefined
    if (isRunActive(byId)) return byId!.startedAt
    for (let i = runs.length - 1; i >= 0; i--) {
      if (runs[i].role === 'pm' && isRunActive(runs[i])) {
        return runs[i].startedAt
      }
    }
  } else if (ch === 'architect') {
    const byId = task.architectRunId ? runs.find((r) => r.id === task.architectRunId) : undefined
    if (isRunActive(byId)) return byId!.startedAt
    for (let i = runs.length - 1; i >= 0; i--) {
      if (runs[i].role === 'architect' && isRunActive(runs[i])) {
        return runs[i].startedAt
      }
    }
  } else {
    const u = task.units.find((x) => x.id === ch)
    const byId = u?.activeRunId ? runs.find((r) => r.id === u.activeRunId) : undefined
    if (isRunActive(byId)) return byId!.startedAt
    for (let i = runs.length - 1; i >= 0; i--) {
      if (runs[i].unitId === ch && isRunActive(runs[i])) {
        return runs[i].startedAt
      }
    }
    if (u?.startedAt) return u.startedAt
  }
  return 0
}

export const GUARDIAN_DECISION_LABEL: Record<string, string> = {
  noop_wait: '正常等待',
  nudge_channel: '纠偏催促',
  retry_unit: '自动重试',
  resume_task: '自动恢复',
  escalate_human: '转人工处理',
  error: '巡检异常',
  skipped: '已跳过',
}

export const GUARDIAN_TRIGGER_LABEL: Record<string, string> = {
  'hook:unit_blocked': 'Hook · 单元阻塞',
  'hook:task_paused': 'Hook · 异常暂停',
  'hook:idle_stall': 'Hook · 静默卡顿',
  'hook:tool_loop': 'Hook · 工具循环',
  'hook:restart_interrupted': 'Hook · 重启中断',
  'hook:followup': 'Hook · 复查',
  timer: '定时巡检',
  manual: '手动巡检',
}

export const WORKFLOW_AGENTS: Agent[] = ['claude', 'codex', 'agy', 'omp', 'opencode', 'dsh']

// 按机器当前已启用的 CLI 过滤工作流可选列表；若已有角色正指着被关闭的 CLI，仍保留在列表末尾以防下拉变成空白
export function pickableWorkflowAgents(enabled: readonly Agent[], current?: Agent): Agent[] {
  const base = WORKFLOW_AGENTS.filter((a) => enabled.includes(a))
  if (current && WORKFLOW_AGENTS.includes(current) && !base.includes(current)) {
    return [...base, current]
  }
  return base.length ? base : ['claude']
}

// 新增工作流审查员时按当前已启用 CLI 选择默认角色配置（绝不硬编码已关闭的 codex）
export function defaultNewReviewerRole(enabled: readonly Agent[]): RoleEndpoint {
  const pickable = pickableWorkflowAgents(enabled)
  const agent: Agent = pickable.includes('codex') ? 'codex' : pickable[0]
  return { agent, model: '', effort: 'high', permissionMode: readOnlyModeForAgent(agent) }
}

export const OMP_WORKFLOW_EFFORTS = ['off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'auto'] as const
export const DSH_WORKFLOW_EFFORTS = ['off', 'low', 'medium', 'high', 'max'] as const
export const STANDARD_WORKFLOW_EFFORTS = ['low', 'medium', 'high', 'xhigh', 'max'] as const

export function effortLevelsForAgent(agent: Agent): readonly string[] {
  if (agent === 'omp') return OMP_WORKFLOW_EFFORTS
  if (agent === 'dsh') return DSH_WORKFLOW_EFFORTS
  if (agent === 'codex') return STANDARD_WORKFLOW_EFFORTS.filter((e) => e !== 'max')
  return STANDARD_WORKFLOW_EFFORTS
}

export function effortsForAgent(agent: Agent): { value: string; label: string }[] {
  return [
    { value: '__default__', label: '跟随默认' },
    ...effortLevelsForAgent(agent).map((v) => ({ value: v, label: v })),
  ]
}

export function sanitizeEffortForAgent(agent: Agent, effort: string | undefined, maxFallback = 'xhigh'): string {
  const e = effort?.trim() ?? ''
  if (!e) return ''
  const levels = effortLevelsForAgent(agent)
  if (levels.includes(e)) return e
  if (e === 'max' && levels.includes(maxFallback)) return maxFallback
  return ''
}

export function readOnlyModeForAgent(agent: Agent): string {
  switch (agent) {
    case 'codex':
    case 'dsh':
      return 'read-only'
    case 'agy':
    case 'opencode':
      return 'plan'
    case 'omp':
      return 'always-ask'
    default:
      return 'dontAsk'
  }
}

export function roleDefaultModeForAgent(agent: Agent, disallowReadOnly?: boolean): string {
  if (disallowReadOnly) {
    switch (agent) {
      case 'codex':
        return 'approve-for-me'
      case 'agy':
        return 'auto'
      case 'omp':
        return 'yolo'
      case 'opencode':
        return 'build'
      case 'dsh':
        return 'workspace-write'
      default:
        return 'acceptEdits'
    }
  }
  switch (agent) {
    case 'codex':
    case 'dsh':
      return 'read-only'
    case 'omp':
      return 'always-ask'
    default:
      return 'plan'
  }
}

export function defaultGuardianConfig(base?: GuardianConfig): GuardianConfig {
  const agent = base?.role?.agent ?? 'claude'
  return {
    enabled: base?.enabled ?? false,
    role: {
      agent,
      model: base?.role?.model ?? '',
      effort: base?.role?.effort === undefined ? 'medium' : sanitizeEffortForAgent(agent, base.role.effort, 'high'),
      permissionMode: readOnlyModeForAgent(agent),
    },
    mode: base?.mode === 'diagnose' ? 'diagnose' : 'auto_recover',
    hookWakeup: base?.hookWakeup ?? true,
    intervalMinutes: base?.intervalMinutes ?? 5,
    idleTimeoutMinutes: base?.idleTimeoutMinutes ?? 6,
    maxInterventions: base?.maxInterventions ?? 6,
    cooldownSeconds: base?.cooldownSeconds ?? 90,
  }
}

export function guardianSummaryText(cfg?: GuardianConfig): string {
  const g = defaultGuardianConfig(cfg)
  if (!g.enabled) return '未启用'
  const triggers: string[] = []
  if (g.hookWakeup) triggers.push('Hook')
  if ((g.intervalMinutes ?? 0) > 0) triggers.push(`每 ${g.intervalMinutes}m`)
  const modeText = g.mode === 'diagnose' ? '仅诊断通知' : '安全自动恢复'
  return `${triggers.join(' + ') || '未设触发'} · ${modeText}`
}

export function channelRoleShortLabel(ch?: string): string {
  if (!ch || ch === 'pm') return 'PM'
  if (ch === 'architect') return '架构师'
  if (ch === 'guardian') return '守护者'
  if (ch === 'merger') return '合入'
  return ch
}

export function taskStageProgress(t: Pick<WorkflowTaskSummary, 'status' | 'doneUnits' | 'totalUnits'>): number {
  if (t.status === 'completed') return 100
  if (t.status === 'awaiting_merge' || t.status === 'merging') return 95
  if (t.status === 'final_review' || t.status === 'integrating') return 88
  if (t.status === 'delta_planning') return 80
  if (t.totalUnits > 0) return Math.min(85, 30 + Math.round((t.doneUnits / t.totalUnits) * 55))
  if (t.status === 'awaiting_plan_approval') return 30
  if (t.status === 'planning') return 22
  if (t.status === 'awaiting_confirm') return 14
  if (t.status === 'intake') return 8
  return 0
}

export function formatElapsedCompact(ms: number): string {
  const sec = Math.max(0, Math.floor(ms / 1000))
  if (sec < 60) return `${sec}s`
  const min = Math.floor(sec / 60)
  const remS = sec % 60
  if (min < 60) return `${min}m ${remS}s`
  const hr = Math.floor(min / 60)
  const remM = min % 60
  return `${hr}h ${remM}m`
}

export function formatHeartbeat(lastAt: number | undefined, now: number): { text: string; quiet: boolean } {
  if (!lastAt || lastAt <= 0) return { text: '', quiet: false }
  const sec = Math.max(0, Math.floor((now - lastAt) / 1000))
  if (sec < 6) return { text: '刚刚活跃', quiet: false }
  if (sec < 60) return { text: `${sec}s 前活跃`, quiet: sec >= 45 }
  const min = Math.floor(sec / 60)
  const remS = sec % 60
  return { text: `${min}m ${remS}s 前活跃`, quiet: true }
}

// 与后端保持一致：按 Unicode 码点计数 >= 120 才视为实质方案候选，绝不把短开场白误当正式规格
export function extractLatestPMSpecCandidate(msgs?: WorkflowMsg[]): string {
  if (!msgs || msgs.length === 0) return ''
  for (let i = msgs.length - 1; i >= 0; i--) {
    const m = msgs[i]
    if (m.role !== 'assistant') continue
    const txt = m.text.trim()
    if ([...txt].length >= 120) return txt
  }
  return ''
}

// 4 段极细微进度轨：0=未开始, 1=进行中, 2=已完成, -1=受阻
export function unitMicroSteps(status: string): [number, number, number, number] {
  switch (status) {
    case 'queued':
    case 'waiting_dependencies':
      return [0, 0, 0, 0]
    case 'preparing':
    case 'coding':
      return [1, 0, 0, 0]
    case 'testing':
      return [2, 1, 0, 0]
    case 'reviewing':
    case 'aggregating':
      return [2, 2, 1, 0]
    case 'merging':
      return [2, 2, 2, 1]
    case 'done':
      return [2, 2, 2, 2]
    case 'environment_blocked':
      return [-1, 0, 0, 0]
    case 'merge_conflict':
      return [2, 2, 2, -1]
    case 'waiting_human':
    case 'runner_error':
      return [2, 2, -1, 0]
    default:
      return [0, 0, 0, 0]
  }
}

export type WorkflowRolesPatch = {
  pm?: RoleEndpoint
  architect?: RoleEndpoint
  developer?: RoleEndpoint
  reviewers?: ReviewerSlot[]
}

const sameRole = (a: RoleEndpoint, b: RoleEndpoint) =>
  a.agent === b.agent &&
  (a.model || '') === (b.model || '') &&
  (a.effort || '') === (b.effort || '') &&
  (a.permissionMode || '') === (b.permissionMode || '')

/** 草稿里相对任务当前配置改过的角色；没有改动返回 null */
export function rolesPatch(cur: WorkflowRolesPatch, draft: WorkflowRolesPatch): WorkflowRolesPatch | null {
  const patch: WorkflowRolesPatch = {}
  for (const k of ['pm', 'architect', 'developer'] as const) {
    const a = cur[k]
    const b = draft[k]
    if (a && b && !sameRole(a, b)) patch[k] = b
  }
  const before = cur.reviewers ?? []
  const after = draft.reviewers ?? []
  if (after.some((r, i) => !before[i] || r.enabled !== before[i].enabled || !sameRole(r.role, before[i].role))) patch.reviewers = after
  return Object.keys(patch).length ? patch : null
}

/** 此刻正在执行的角色：换掉它们会停下当前这一轮 */
export function busyRoles(task: Pick<WorkflowTask, 'status' | 'units' | 'channelActivity'>) {
  const act = task.channelActivity ?? {}
  const reviewers = new Set<string>()
  for (const u of task.units) {
    if (u.status !== 'reviewing') continue
    for (const rv of u.rounds?.[u.rounds.length - 1]?.reviews ?? []) if (rv.status === 'running') reviewers.add(rv.slotId)
  }
  return {
    pm: Boolean(act.pm),
    architect: Boolean(act.architect),
    developer: Boolean(act.merger) || task.units.some((u) => u.status === 'coding' || Boolean(act[u.id])),
    reviewers,
  }
}

export const workflowApi = {
  getPreset: (project = '') =>
    api<{
      project: string
      inherited: boolean
      preset: WorkflowPresetConfig
      agyAllowCommands?: string[]
      agyBuiltInAllowCommands?: string[]
      agents: Agent[]
      useReclaude: boolean
    }>(`/api/workflows/presets${project ? `?project=${encodeURIComponent(project)}` : ''}`),
  savePreset: (
    project: string,
    preset: WorkflowPresetConfig,
    reset = false,
    allowPatch?: { add?: string[]; remove?: string[]; replace?: string[] },
    applyToActive = false,
  ) => {
    const body: Record<string, unknown> = { project, preset, reset, applyToActive }
    if (allowPatch?.replace !== undefined) {
      body.agyAllowCommands = allowPatch.replace
    } else if (allowPatch && ((allowPatch.add?.length ?? 0) > 0 || (allowPatch.remove?.length ?? 0) > 0)) {
      if (allowPatch.add?.length) body.agyAllowAdd = allowPatch.add
      if (allowPatch.remove?.length) body.agyAllowRemove = allowPatch.remove
    }
    return api<{
      ok: boolean
      preset: WorkflowPresetConfig
      inherited: boolean
      syncedTasks?: number
      agyAllowCommands?: string[]
      agyBuiltInAllowCommands?: string[]
    }>('/api/workflows/presets', {
      method: 'PUT',
      body,
    })
  },
  list: (project = '', filter?: 'active' | 'archived' | 'all') => {
    const params = new URLSearchParams()
    if (project) params.set('project', project)
    if (filter) params.set('filter', filter)
    const qs = params.toString()
    return api<{ tasks: WorkflowTaskSummary[] }>(`/api/workflows${qs ? `?${qs}` : ''}`)
  },
  create: (body: {
    project: string
    title?: string
    prompt: string
    tier?: string
    roleConfig?: WorkflowPresetConfig
    guardian?: GuardianConfig
  }) => api<WorkflowTask>('/api/workflows', { method: 'POST', body }),
  get: (id: string) => api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}`),
  archive: (id: string, archived: boolean) =>
    api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/archive`, { method: 'POST', body: { archived } }),
  remove: (id: string, cleanup = false) =>
    api<{ ok: boolean; cleanupWarning?: string }>(`/api/workflows/${encodeURIComponent(id)}${cleanup ? '?cleanup=1' : ''}`, { method: 'DELETE' }),
  sendMessage: (id: string, channel: string, text: string, mode?: 'queue' | 'interrupt' | 'replan') =>
    api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/message`, {
      method: 'POST',
      body: mode ? { channel, text, mode } : { channel, text },
    }),
  confirmSpec: (
    id: string,
    body: { expectedVersion: number; specText: string; tier?: string; roleConfig?: WorkflowPresetConfig },
  ) => api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/confirm-spec`, { method: 'POST', body }),
  approvePlan: (
    id: string,
    body: {
      expectedVersion: number
      planDigest?: string
      roleConfig?: WorkflowPresetConfig
      approveAllSuggestedTests?: boolean
      unitOverrides?: { unitId: string; devOverride?: RoleEndpoint; approveSuggestedTest?: boolean }[]
    },
  ) => api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/approve-plan`, { method: 'POST', body }),
  control: (id: string, action: 'pause' | 'resume' | 'cancel' | 'stop_merge') =>
    api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/control`, { method: 'POST', body: { action } }),
  acceptanceAction: (
    id: string,
    body: {
      expectedVersion: number
      action: 'waive_and_merge' | 'continue_minor_fix' | 'continue_major_replan' | 'reverify'
      note?: string
    },
  ) => api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/acceptance-action`, { method: 'POST', body }),
  mergeMain: (id: string, body: { expectedVersion: number; cleanup: boolean }) =>
    api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/merge-main`, { method: 'POST', body }),
  unitAction: (
    id: string,
    unitId: string,
    body: {
      action: 'retry' | 'takeover' | 'release_takeover' | 'submit_review' | 'redesign' | 'force_approve' | 'resume_terminal'
      redesignPlan?: string
      expectedCandidateSha?: string
      expectedGeneration?: number
    },
  ) =>
    api<{ task: WorkflowTask; chat?: { id: string; agent: Agent } }>(
      `/api/workflows/${encodeURIComponent(id)}/units/${encodeURIComponent(unitId)}/action`,
      { method: 'POST', body },
    ),
  respondPermission: (id: string, permId: string, allow: boolean, note = '', permanent = false) =>
    api<{ ok: boolean }>(`/api/workflows/${encodeURIComponent(id)}/permission`, {
      method: 'POST',
      body: { permId, allow, permanent, note },
    }),
  updateRoles: (id: string, patch: WorkflowRolesPatch) =>
    api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/roles`, { method: 'PUT', body: patch }),
  updateGuardian: (id: string, cfg: GuardianConfig, expectedVersion?: number) =>
    api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/guardian`, {
      method: 'PUT',
      body: expectedVersion && expectedVersion > 0 ? { ...cfg, expectedVersion } : cfg,
    }),
  checkGuardian: (id: string) =>
    api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/guardian/check`, {
      method: 'POST',
    }),
  artifactText: async (id: string, artifactId: string): Promise<string> => {
    const { hostPath } = await import('@/lib/host')
    const res = await fetch(hostPath(`/api/workflows/${encodeURIComponent(id)}/artifacts/${encodeURIComponent(artifactId)}`))
    if (!res.ok) throw new Error('读取产物失败')
    return res.text()
  },
}
