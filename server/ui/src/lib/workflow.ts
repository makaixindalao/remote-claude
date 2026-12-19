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

export type WorkflowPresetConfig = {
  pm: RoleEndpoint
  architect: RoleEndpoint
  developer: RoleEndpoint
  reviewers: ReviewerSlot[]
  maxConcurrentAgents: number
  maxFixRounds: number
  maxRollbacks: number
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
  createdAt: number
}

export type WorkflowTask = {
  id: string
  shortId: string
  version: number
  project: string
  projectPath: string
  title: string
  rawPrompt: string
  tier: string
  status: string
  pausedFromStatus?: string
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
  cleanupWarning?: string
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
  permissions?: WorkflowPermissionReq[]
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
  final_review: '架构终验中',
  awaiting_merge: '待合入主线',
  merging: '合入主线中',
  completed: '已完成',
  pausing: '暂停中',
  paused: '已暂停',
  cancelling: '取消中',
  cancelled: '已取消',
  failed: '已失败',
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

export function isTaskWaiting(t: Pick<WorkflowTaskSummary, 'status' | 'waitingCount' | 'archivedAt'>): boolean {
  if (isTaskArchived(t)) return false
  return (
    t.waitingCount > 0 ||
    t.status === 'awaiting_confirm' ||
    t.status === 'awaiting_plan_approval' ||
    t.status === 'awaiting_merge'
  )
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

export const workflowApi = {
  getPreset: (project = '') =>
    api<{ project: string; inherited: boolean; preset: WorkflowPresetConfig; agents: Agent[]; useReclaude: boolean }>(
      `/api/workflows/presets${project ? `?project=${encodeURIComponent(project)}` : ''}`,
    ),
  savePreset: (project: string, preset: WorkflowPresetConfig, reset = false) =>
    api<{ ok: boolean; preset: WorkflowPresetConfig; inherited: boolean }>('/api/workflows/presets', {
      method: 'PUT',
      body: { project, preset, reset },
    }),
  list: (project = '', filter?: 'active' | 'archived' | 'all') => {
    const params = new URLSearchParams()
    if (project) params.set('project', project)
    if (filter) params.set('filter', filter)
    const qs = params.toString()
    return api<{ tasks: WorkflowTaskSummary[] }>(`/api/workflows${qs ? `?${qs}` : ''}`)
  },
  create: (body: { project: string; title?: string; prompt: string; tier?: string; roleConfig?: WorkflowPresetConfig }) =>
    api<WorkflowTask>('/api/workflows', { method: 'POST', body }),
  get: (id: string) => api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}`),
  archive: (id: string, archived: boolean) =>
    api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/archive`, { method: 'POST', body: { archived } }),
  remove: (id: string, cleanup = false) =>
    api<{ ok: boolean; cleanupWarning?: string }>(`/api/workflows/${encodeURIComponent(id)}${cleanup ? '?cleanup=1' : ''}`, { method: 'DELETE' }),
  sendMessage: (id: string, channel: string, text: string) =>
    api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/message`, { method: 'POST', body: { channel, text } }),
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
  control: (id: string, action: 'pause' | 'resume' | 'cancel') =>
    api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/control`, { method: 'POST', body: { action } }),
  mergeMain: (id: string, body: { expectedVersion: number; expectedBaseSha?: string; cleanup: boolean }) =>
    api<WorkflowTask>(`/api/workflows/${encodeURIComponent(id)}/merge-main`, { method: 'POST', body }),
  unitAction: (
    id: string,
    unitId: string,
    body: {
      action: 'retry' | 'takeover' | 'release_takeover' | 'redesign' | 'force_approve' | 'resume_terminal'
      redesignPlan?: string
      expectedCandidateSha?: string
      expectedGeneration?: number
    },
  ) =>
    api<{ task: WorkflowTask; chat?: { id: string; agent: Agent } }>(
      `/api/workflows/${encodeURIComponent(id)}/units/${encodeURIComponent(unitId)}/action`,
      { method: 'POST', body },
    ),
  respondPermission: (id: string, permId: string, allow: boolean, note = '') =>
    api<{ ok: boolean }>(`/api/workflows/${encodeURIComponent(id)}/permission`, {
      method: 'POST',
      body: { permId, allow, note },
    }),
  artifactText: async (id: string, artifactId: string): Promise<string> => {
    const { hostPath } = await import('@/lib/host')
    const res = await fetch(hostPath(`/api/workflows/${encodeURIComponent(id)}/artifacts/${encodeURIComponent(artifactId)}`))
    if (!res.ok) throw new Error('读取产物失败')
    return res.text()
  },
}
