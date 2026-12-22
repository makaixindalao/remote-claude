package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	wfPlanIDRe        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)
	wfReservedPlanIDs = map[string]bool{
		"pm":           true,
		"architect":    true,
		"_integration": true,
		"snapshots":    true,
		"system":       true,
	}
)

// normalizeWorkflowPermissionMode 按各 CLI 合法权限模式归一，确保交互流与 resume_terminal (ChatStart.validate) 完全一致
func normalizeWorkflowPermissionMode(agent, mode string, headlessReviewer bool) (string, error) {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		if headlessReviewer {
			switch agent {
			case agentCodex:
				return "read-only", nil
			case agentAgy:
				return "plan", nil
			default:
				return "dontAsk", nil
			}
		}
		return defaultMode(agent), nil
	}
	if headlessReviewer && agent == agentClaude && mode == "dontAsk" {
		return mode, nil
	}
	// AGY 原生结构化流不支持交互式 default（每次询问）模式，禁止静默提升为 auto
	if agent == agentAgy && (mode == "default" || mode == "ask-for-approval") {
		return "", errors.New("AGY 原生结构化流暂不支持 default（每次询问）权限模式，请选择 plan / accept-edits / auto / bypassPermissions")
	}
	if validMode(agent, mode) {
		return mode, nil
	}
	// 兼容跨 CLI 常见别名迁移
	switch agent {
	case agentAgy:
		if mode == "acceptEdits" {
			return "accept-edits", nil
		}
		if mode == "read-only" {
			return "plan", nil
		}
	case agentCodex:
		switch mode {
		case "auto", "acceptEdits", "accept-edits":
			return "approve-for-me", nil
		case "bypassPermissions":
			return "full-access", nil
		case "plan":
			return "read-only", nil
		case "default":
			return "ask-for-approval", nil
		}
	case agentClaude:
		switch mode {
		case "accept-edits":
			return "acceptEdits", nil
		case "read-only":
			return "plan", nil
		case "full-access":
			return "bypassPermissions", nil
		case "ask-for-approval":
			return "default", nil
		case "approve-for-me":
			return "auto", nil
		}
	}
	return "", fmt.Errorf("CLI %q 不支持权限模式 %q", agent, mode)
}

// 工作流编排领域模型（方式 2：纯 Go 直连 claude/reclaude、agy、codex 原生结构化流）。
//
// 固定 4 个角色：pm / architect / developer / reviewer（支持 1~K 个多方审查员并行）。
// 特性数（N）与执行单元数（M）不设任何硬上限，由架构师全权决定；
// MaxConcurrentAgents 仅限制同时活跃的 CLI 进程数，超出排队等待。

const (
	wfRolePM        = "pm"
	wfRoleArchitect = "architect"
	wfRoleDeveloper = "developer"
	wfRoleReviewer  = "reviewer"
)

const (
	wfTierAuto     = "auto"
	wfTierFast     = "fast"
	wfTierStandard = "standard"
	wfTierParallel = "parallel"
)

// Task 顶层生命周期状态
const (
	wfTaskIntake               = "intake"
	wfTaskAwaitingConfirm      = "awaiting_confirm"
	wfTaskPlanning             = "planning"
	wfTaskAwaitingPlanApproval = "awaiting_plan_approval"
	wfTaskExecuting            = "executing"
	wfTaskIntegrating          = "integrating"
	wfTaskFinalReview          = "final_review"
	wfTaskAwaitingMerge        = "awaiting_merge"
	wfTaskMerging              = "merging"
	wfTaskCompleted            = "completed"
	wfTaskPausing              = "pausing"
	wfTaskPaused               = "paused"
	wfTaskCancelling           = "cancelling"
	wfTaskCancelled            = "cancelled"
	wfTaskFailed               = "failed"
)

// 架构师预设 5 步
const (
	wfArchPending    = "pending"
	wfArchUnderstand = "understand"
	wfArchDesign     = "design"
	wfArchDispatch   = "dispatch"
	wfArchMonitor    = "monitor"
	wfArchAccept     = "accept"
	wfArchDone       = "done"
)

// PM 预设 4 步
const (
	wfPMClarify = "clarify"
	wfPMAlign   = "align"
	wfPMSpec    = "spec"
	wfPMConfirm = "confirm"
	wfPMDone    = "done"
)

// 单元互斥交替状态机（同一单元内程序员与审查员严禁同时工作）
const (
	wfUnitQueued             = "queued"
	wfUnitWaitingDeps        = "waiting_dependencies"
	wfUnitPreparing          = "preparing"
	wfUnitCoding             = "coding"
	wfUnitTesting            = "testing"
	wfUnitReviewing          = "reviewing"
	wfUnitAggregating        = "aggregating"
	wfUnitMerging            = "merging"
	wfUnitDone               = "done"
	wfUnitWaitingHuman       = "waiting_human"
	wfUnitEnvironmentBlocked = "environment_blocked"
	wfUnitRunnerError        = "runner_error"
	wfUnitMergeConflict      = "merge_conflict"
	wfUnitPaused             = "paused"
	wfUnitCancelled          = "cancelled"
)

// Run 生命周期
const (
	wfRunLaunching    = "launching"
	wfRunRunning      = "running"
	wfRunWaitingHuman = "waiting_human"
	wfRunDone         = "done"
	wfRunError        = "error"
	wfRunInterrupted  = "interrupted"
	wfRunSuperseded   = "superseded"
	wfRunCancelled    = "cancelled"
)

// RoleEndpoint 定义单个角色绑定的 CLI 与参数
type RoleEndpoint struct {
	Agent          string `json:"agent"`                    // claude | codex | agy
	Model          string `json:"model,omitempty"`          // 模型名（空 = 默认）
	Effort         string `json:"effort,omitempty"`         // low | medium | high | xhigh | max
	PermissionMode string `json:"permissionMode,omitempty"` // 权限档位
}

// ReviewerSlot 定义多方并行审查中的一个独立审查槽位
type ReviewerSlot struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Enabled bool         `json:"enabled"`
	Role    RoleEndpoint `json:"role"`
}

// CommandStep 结构化环境准备或测试命令（cwd 严格限定在 worktree 内部相对路径）
type CommandStep struct {
	Name           string   `json:"name,omitempty"`
	Cwd            string   `json:"cwd,omitempty"` // 相对 worktree 根路径，空 = worktree 根
	Argv           []string `json:"argv"`
	TimeoutSeconds int      `json:"timeoutSeconds,omitempty"`
}

// WorkflowPresetConfig 全局或项目级 4 角色默认配置
type WorkflowPresetConfig struct {
	PM                  RoleEndpoint   `json:"pm"`
	Architect           RoleEndpoint   `json:"architect"`
	Developer           RoleEndpoint   `json:"developer"`
	Reviewers           []ReviewerSlot `json:"reviewers"`
	MaxConcurrentAgents int            `json:"maxConcurrentAgents"` // 活跃 CLI 进程节流上限，不限制任务规模
	MaxFixRounds        int            `json:"maxFixRounds"`
	MaxRollbacks        int            `json:"maxRollbacks"`
	// MaxArchInterventions 超出修复轮次/测试失败预算或触发防发散止损时，由架构师兜底诊断指导并自动续修的次数上限（单元级，跨 attempt 累计）。
	// 指针区分「未配置」（旧预设与旧任务，按默认值启用）与显式 0（关闭兜底，超限直接转人工）。
	MaxArchInterventions *int         `json:"maxArchInterventions,omitempty"`
	RequirePlanApproval bool           `json:"requirePlanApproval"`
	RunBaselineTests    bool           `json:"runBaselineTests"`
	SetupSteps          []CommandStep  `json:"setupSteps,omitempty"`
	TestSteps           []CommandStep  `json:"testSteps,omitempty"`
}

// clone 深拷贝预设及嵌套切片，避免并发读写共享底层数组或 map 元素指针
func (c WorkflowPresetConfig) clone() WorkflowPresetConfig {
	out := c
	if c.Reviewers != nil {
		out.Reviewers = make([]ReviewerSlot, len(c.Reviewers))
		copy(out.Reviewers, c.Reviewers)
	}
	if c.SetupSteps != nil {
		out.SetupSteps = make([]CommandStep, len(c.SetupSteps))
		for i, st := range c.SetupSteps {
			st.Argv = append([]string(nil), st.Argv...)
			out.SetupSteps[i] = st
		}
	}
	if c.TestSteps != nil {
		out.TestSteps = make([]CommandStep, len(c.TestSteps))
		for i, st := range c.TestSteps {
			st.Argv = append([]string(nil), st.Argv...)
			out.TestSteps[i] = st
		}
	}
	if c.MaxArchInterventions != nil {
		n := *c.MaxArchInterventions
		out.MaxArchInterventions = &n
	}
	return out
}

const (
	wfDefaultArchInterventions = 3
	wfMaxArchInterventions     = 10
)

// archInterventionLimit 返回单元可用的架构师兜底介入次数；未配置时按默认值启用，0 表示关闭。
func (c WorkflowPresetConfig) archInterventionLimit() int {
	if c.MaxArchInterventions == nil {
		return wfDefaultArchInterventions
	}
	return min(max(*c.MaxArchInterventions, 0), wfMaxArchInterventions)
}

func defaultWorkflowPreset() WorkflowPresetConfig {
	return WorkflowPresetConfig{
		PM: RoleEndpoint{
			Agent:          agentAgy,
			Model:          "",
			Effort:         "high",
			PermissionMode: "plan",
		},
		Architect: RoleEndpoint{
			Agent:          agentClaude,
			Model:          "claude-fable-5-2",
			Effort:         "high",
			PermissionMode: "plan",
		},
		Developer: RoleEndpoint{
			Agent:          agentClaude,
			Model:          "claude-fable-5-2",
			Effort:         "high",
			PermissionMode: "acceptEdits",
		},
		Reviewers: []ReviewerSlot{
			{
				ID:      "codex-rev",
				Name:    "Codex 审查",
				Enabled: true,
				Role: RoleEndpoint{
					Agent:          agentCodex,
					Model:          "gpt-6.3-astra",
					Effort:         "high",
					PermissionMode: "read-only",
				},
			},
			{
				ID:      "claude-rev",
				Name:    "Claude 审查",
				Enabled: true,
				Role: RoleEndpoint{
					Agent:          agentClaude,
					Model:          "claude-fable-5-2",
					Effort:         "high",
					PermissionMode: "dontAsk",
				},
			},
			{
				ID:      "agy-rev",
				Name:    "AGY 审查",
				Enabled: false,
				Role: RoleEndpoint{
					Agent:          agentAgy,
					Model:          "",
					Effort:         "high",
					PermissionMode: "plan",
				},
			},
		},
		MaxConcurrentAgents: 4,
		MaxFixRounds:        3,
		MaxRollbacks:        1,
		MaxArchInterventions: func() *int { n := wfDefaultArchInterventions; return &n }(),
		RequirePlanApproval: true,
		RunBaselineTests:    false,
	}
}

func (c *WorkflowPresetConfig) normalize() error {
	def := defaultWorkflowPreset()
	normRole := func(r *RoleEndpoint, fallback RoleEndpoint, headlessReviewer bool) error {
		if r.Agent == "" {
			r.Agent = fallback.Agent
		}
		if !chatAgent(r.Agent) {
			return fmt.Errorf("工作流角色不支持 CLI %q（仅支持 claude / codex / agy）", r.Agent)
		}
		if r.Model != "" && !modelRe.MatchString(r.Model) {
			return fmt.Errorf("模型名 %q 不合法", r.Model)
		}
		if r.Effort != "" && !validEffort(r.Agent, r.Effort) {
			return fmt.Errorf("effort %q 不合法", r.Effort)
		}
		if r.Agent == agentCodex && r.Effort == "max" {
			return errors.New("Codex 不支持 effort=max，请改用 high 或 xhigh")
		}
		if r.PermissionMode == "" {
			r.PermissionMode = fallback.PermissionMode
		}
		pm, err := normalizeWorkflowPermissionMode(r.Agent, r.PermissionMode, headlessReviewer)
		if err != nil {
			return err
		}
		r.PermissionMode = pm
		return nil
	}
	if err := normRole(&c.PM, def.PM, false); err != nil {
		return fmt.Errorf("PM 配置无效: %w", err)
	}
	if err := normRole(&c.Architect, def.Architect, false); err != nil {
		return fmt.Errorf("Architect 配置无效: %w", err)
	}
	if err := normRole(&c.Developer, def.Developer, false); err != nil {
		return fmt.Errorf("Developer 配置无效: %w", err)
	}
	if c.Developer.PermissionMode == "plan" || c.Developer.PermissionMode == "read-only" {
		return errors.New("程序员角色不能配置为只读或 plan 权限模式，否则无法修改代码")
	}
	if len(c.Reviewers) == 0 {
		c.Reviewers = def.Reviewers
	}
	seen := map[string]bool{}
	for i := range c.Reviewers {
		slot := &c.Reviewers[i]
		slot.ID = strings.TrimSpace(slot.ID)
		if slot.ID == "" {
			slot.ID = fmt.Sprintf("rev-%d", i+1)
		}
		if seen[slot.ID] {
			return fmt.Errorf("审查员槽位 ID 重复: %s", slot.ID)
		}
		seen[slot.ID] = true
		if strings.TrimSpace(slot.Name) == "" {
			slot.Name = slot.ID
		}
		fallback := RoleEndpoint{Agent: agentCodex, PermissionMode: "read-only"}
		if err := normRole(&slot.Role, fallback, true); err != nil {
			return fmt.Errorf("审查员 %s 配置无效: %w", slot.Name, err)
		}
	}
	if c.MaxConcurrentAgents <= 0 {
		c.MaxConcurrentAgents = def.MaxConcurrentAgents
	}
	if c.MaxConcurrentAgents > 32 {
		c.MaxConcurrentAgents = 32
	}
	if c.MaxFixRounds <= 0 {
		c.MaxFixRounds = def.MaxFixRounds
	}
	if c.MaxFixRounds > 10 {
		c.MaxFixRounds = 10
	}
	if c.MaxRollbacks < 0 {
		c.MaxRollbacks = 0
	}
	if c.MaxRollbacks > 5 {
		c.MaxRollbacks = 5
	}
	archLimit := c.archInterventionLimit()
	c.MaxArchInterventions = &archLimit
	for i := range c.SetupSteps {
		if err := validateCommandStep(&c.SetupSteps[i]); err != nil {
			return fmt.Errorf("环境准备命令 #%d 无效: %w", i+1, err)
		}
	}
	for i := range c.TestSteps {
		if err := validateCommandStep(&c.TestSteps[i]); err != nil {
			return fmt.Errorf("测试命令 #%d 无效: %w", i+1, err)
		}
	}
	return nil
}

func validateCommandStep(st *CommandStep) error {
	if len(st.Argv) == 0 || strings.TrimSpace(st.Argv[0]) == "" {
		return errors.New("命令 argv 不能为空")
	}
	if strings.HasPrefix(st.Cwd, "/") || strings.Contains(st.Cwd, "..") {
		return fmt.Errorf("cwd 必须是工作区内的相对路径: %q", st.Cwd)
	}
	if st.TimeoutSeconds <= 0 {
		st.TimeoutSeconds = 300
	}
	if st.TimeoutSeconds > 3600 {
		st.TimeoutSeconds = 3600
	}
	return nil
}

func (c WorkflowPresetConfig) enabledReviewers() []ReviewerSlot {
	out := make([]ReviewerSlot, 0, len(c.Reviewers))
	for _, r := range c.Reviewers {
		if r.Enabled {
			out = append(out, r)
		}
	}
	return out
}

// WorkflowTask 完整任务快照（持久化到 state.json，并直接作为 WebSocket 首帧快照下发）
type WorkflowTask struct {
	ID                 string               `json:"id"`
	ShortID            string               `json:"shortId"`
	Version            int64                `json:"version"` // 乐观并发版本，所有写操作校验 expectedVersion
	Project            string               `json:"project"`
	ProjectPath        string               `json:"projectPath"`
	Title              string               `json:"title"`
	RawPrompt          string               `json:"rawPrompt"`
	Tier               string               `json:"tier"`   // auto | fast | standard | parallel
	Status             string               `json:"status"` // wfTask*
	PausedFromStatus   string               `json:"pausedFromStatus,omitempty"`
	BaseBranch         string               `json:"baseBranch"`
	BaseSHA            string               `json:"baseSha"`
	CurrentBaseSHA     string               `json:"currentBaseSha,omitempty"`     // 主线实时 HEAD（供合入门禁检查主线是否前进）
	IntegrationBranch  string               `json:"integrationBranch,omitempty"`  // wf/<short>/main
	IntegrationSHA     string               `json:"integrationSha,omitempty"`     // 当前集成分支头
	IntegrationWorkDir string               `json:"integrationWorkDir,omitempty"` // 集成验收 worktree
	PMStep             string               `json:"pmStep"`                       // clarify | align | spec | confirm | done
	PMRunID            string               `json:"pmRunId,omitempty"`
	PMSessionID        string               `json:"pmSessionId,omitempty"`
	ArchitectStep      string               `json:"architectStep"` // pending | understand | design | dispatch | monitor | accept | done
	ArchitectRunID     string               `json:"architectRunId,omitempty"`
	ArchitectSessionID string               `json:"architectSessionId,omitempty"`
	FinalVerdict       string               `json:"finalVerdict,omitempty"` // approve | hold
	FinalSummary       string               `json:"finalSummary,omitempty"`
	CleanupWarning     string               `json:"cleanupWarning,omitempty"`
	PlanDigest         string               `json:"planDigest,omitempty"` // 计划审批幂等校验摘要
	RoleConfig         WorkflowPresetConfig `json:"roleConfig"`
	SpecSummary        string               `json:"specSummary,omitempty"`
	SpecArtifactID     string               `json:"specArtifactId,omitempty"`
	ArchArtifactID     string               `json:"archArtifactId,omitempty"`
	PlanArtifactID     string               `json:"planArtifactId,omitempty"`
	AcceptArtifactID   string               `json:"acceptArtifactId,omitempty"`
	SuggestedTier      string               `json:"suggestedTier,omitempty"`
	WaitingReason      string               `json:"waitingReason,omitempty"`
	LastError          string               `json:"lastError,omitempty"`

	Features    []*WorkflowFeature       `json:"features"`
	Units       []*WorkflowUnit          `json:"units"`
	Runs        []*WorkflowRun           `json:"runs"`
	Artifacts   []*WorkflowArtifact      `json:"artifacts"`
	Messages         map[string][]WorkflowMsg      `json:"messages"`                   // key = channel ("pm" | "architect" | unitID)
	ChannelActivity  map[string]string             `json:"channelActivity,omitempty"`  // key = channel；仅该频道正在执行 turn 时存在
	ChannelStartedAt map[string]int64              `json:"channelStartedAt,omitempty"` // key = channel；该频道当前活跃 turn 的开始时间(ms)
	ChannelSubagents     map[string][]WorkflowSubagent `json:"channelSubagents,omitempty"`     // key = channel ("pm" | "architect")；非单元角色派生的原生子代理
	Permissions          []*WorkflowPermissionReq      `json:"permissions,omitempty"`          // 待处理的结构化权限审批请求
	TempAgyAllowCommands []string                      `json:"tempAgyAllowCommands,omitempty"` // 仅本次任务有效的 AGY 临时放行命令前缀

	CreatedAt int64 `json:"createdAt"`
	UpdatedAt int64 `json:"updatedAt"`
	ArchivedAt int64 `json:"archivedAt,omitempty"`
}

// WorkflowFeature 逻辑特性分组（不设数量上限）
type WorkflowFeature struct {
	ID        string   `json:"id"`
	Seq       int      `json:"seq"`
	Title     string   `json:"title"`
	Summary   string   `json:"summary,omitempty"`
	DependsOn []string `json:"dependsOn,omitempty"`
	Status    string   `json:"status"` // pending | running | done | failed | blocked
}

// WorkflowUnit 独立执行/审查单元（不设数量上限；同一时刻程序员与审查员严格互斥）
type WorkflowUnit struct {
	ID                string              `json:"id"`
	FeatureID         string              `json:"featureId"`
	Seq               int                 `json:"seq"`
	Title             string              `json:"title"`
	Brief             string              `json:"brief"`
	Acceptance        []string            `json:"acceptance,omitempty"`
	HintPaths         []string            `json:"hintPaths,omitempty"` // 软提示，非硬锁
	DependsOn         []string            `json:"dependsOn,omitempty"` // 依赖的其他 unit ID
	SuggestedTests    []CommandStep       `json:"suggestedTests,omitempty"`
	ApprovedTests     []CommandStep       `json:"approvedTests,omitempty"` // 经人工审批后可执行
	DevOverride       *RoleEndpoint       `json:"devOverride,omitempty"`
	Status            string              `json:"status"`           // wfUnit*
	ActiveActor       string              `json:"activeActor"`      // none | developer | tester | reviewer | architect | system | human
	Activity          string              `json:"activity,omitempty"`
	HumanTakeover     bool                `json:"humanTakeover,omitempty"` // 人工接管解锁输入
	TerminalChatID    string              `json:"terminalChatId,omitempty"` // 逃生舱转入 tmux 后的会话名
	Generation        int                 `json:"generation"`
	Attempt           int                 `json:"attempt"`
	CurrentRound      int                 `json:"currentRound"`
	ReviewRound       int                 `json:"reviewRound"` // 实际完成多方审查的轮次数（超时/测试失败不计入）
	FixCount          int                 `json:"fixCount"`
	ExtraFixBudget    int                 `json:"extraFixBudget,omitempty"` // 人工点击重试后授予的额外修复轮次预算
	RollbackCount     int                 `json:"rollbackCount"`
	ArchInterventions int                 `json:"archInterventions,omitempty"` // 已使用的架构师兜底介入次数（单元级，跨 attempt 累计）
	SetupDone         bool                `json:"setupDone,omitempty"`
	BaselineDone      bool                `json:"baselineDone,omitempty"`
	FailedPhase       string              `json:"failedPhase,omitempty"`     // setup | coding | testing | reviewing | merging
	PendingFeedback   string              `json:"pendingFeedback,omitempty"` // 持久化待投递给下一轮程序员的指导/重设方案/冲突提示
	BaseSHA           string              `json:"baseSha,omitempty"`          // 本单元起点 SHA
	CheckpointSHA     string              `json:"checkpointSha,omitempty"`    // 本 attempt 回滚基线 SHA
	CandidateSHA      string              `json:"candidateSha,omitempty"`     // 本轮提交锁定 SHA
	PrevReviewedSHA   string              `json:"prevReviewedSha,omitempty"`  // 上轮审查过的 SHA
	WorktreePath      string              `json:"worktreePath,omitempty"`
	BranchName        string              `json:"branchName,omitempty"`
	ActiveRunID       string              `json:"activeRunId,omitempty"`
	DevSessionID      string              `json:"devSessionId,omitempty"`
	NativeSubagents   []WorkflowSubagent  `json:"nativeSubagents,omitempty"` // Developer 内部派生的原生子代理
	ConflictFiles     []string            `json:"conflictFiles,omitempty"`
	SupersededAttempt []WorkflowAttempt   `json:"supersededAttempts,omitempty"` // 无损保留的失败 attempt 现场
	Rounds            []*WorkflowRound    `json:"rounds,omitempty"`
	OpenIssues        []WorkflowIssue     `json:"openIssues,omitempty"`
	LastError         string              `json:"lastError,omitempty"`
	WaitingReason     string              `json:"waitingReason,omitempty"`
	StartedAt         int64               `json:"startedAt,omitempty"`
	FinishedAt        int64               `json:"finishedAt,omitempty"`
	UpdatedAt         int64               `json:"updatedAt"`
}

// WorkflowAttempt 记录被止损重设后保留下来的失败现场（绝不 reset --hard 销毁）
type WorkflowAttempt struct {
	Attempt      int    `json:"attempt"`
	BranchName   string `json:"branchName"`
	WorktreePath string `json:"worktreePath"`
	HeadSHA      string `json:"headSha"`
	Reason       string `json:"reason"`
	RedesignPlan string `json:"redesignPlan,omitempty"`
	SupersededAt int64  `json:"supersededAt"`
}

// WorkflowSubagent 记录交互角色内部自行派生的原生子代理/后台任务
type WorkflowSubagent struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Status      string `json:"status"` // running | done | error
	Step        string `json:"step,omitempty"`
	StartedAt   int64  `json:"startedAt,omitempty"`
	UpdatedAt   int64  `json:"updatedAt,omitempty"`
}

// WorkflowRound 单轮开发/测试/多方审查快照
type WorkflowRound struct {
	Round          int               `json:"round"`
	Attempt        int               `json:"attempt"`
	BaseSHA        string            `json:"baseSha"`
	PrevSHA        string            `json:"prevSha,omitempty"`
	CandidateSHA   string            `json:"candidateSha,omitempty"`
	TestStatus     string            `json:"testStatus"` // pending | running | passed | failed | skipped | unconfigured | env_blocked
	TestArtifactID string            `json:"testArtifactId,omitempty"`
	TestSummary    string            `json:"testSummary,omitempty"`
	Reviews        []*WorkflowReview `json:"reviews,omitempty"`
	Verdict        string            `json:"verdict,omitempty"` // approve | request_changes | redesign | waiting_human
	P0Count        int               `json:"p0Count"`
	P1Count        int               `json:"p1Count"`
	P2Count        int               `json:"p2Count"`
	SummaryArtID   string            `json:"summaryArtifactId,omitempty"`
	RedesignPlan   string            `json:"redesignPlan,omitempty"`
	ArchGuidance   string            `json:"archGuidance,omitempty"` // 本轮超限后架构师兜底介入的诊断与修复指导（Markdown）；防震荡检测以此为分段起点
	CreatedAt      int64             `json:"createdAt"`
	FinishedAt     int64             `json:"finishedAt,omitempty"`
}

// WorkflowReview 单个审查槽位在一轮中的独立审查记录
type WorkflowReview struct {
	ID             string          `json:"id"`
	SlotID         string          `json:"slotId"`
	SlotName       string          `json:"slotName"`
	Agent          string          `json:"agent"`
	Model          string          `json:"model,omitempty"`
	Effort         string          `json:"effort,omitempty"`
	CandidateSHA   string          `json:"candidateSha"`
	Status         string          `json:"status"` // queued | running | done | error
	Verdict        string          `json:"verdict,omitempty"` // approve | request_changes | rollback_and_redesign
	ScopeNote      string          `json:"scopeNote,omitempty"`
	RedesignPlan   string          `json:"redesignPlan,omitempty"`
	Issues         []WorkflowIssue `json:"issues,omitempty"`
	IssueResolutions []IssueResolution `json:"issueResolutions,omitempty"`
	LogArtifactID  string          `json:"logArtifactId,omitempty"`
	Error          string          `json:"error,omitempty"`
	StartedAt      int64           `json:"startedAt,omitempty"`
	FinishedAt     int64           `json:"finishedAt,omitempty"`
}

// WorkflowIssue 带稳定 ID 的审查问题，用于跨轮核验 fixed/not_fixed 与防震荡判定
type WorkflowIssue struct {
	ID         string   `json:"id"`                 // 稳定 ID，如 ISS-001
	Severity   string   `json:"severity"`           // P0 | P1 | P2
	File       string   `json:"file"`
	Line       int      `json:"line,omitempty"`
	Title      string   `json:"title"`
	Evidence   string   `json:"evidence"`
	FixHint    string   `json:"fixHint,omitempty"`
	Sources    []string `json:"sources,omitempty"`  // 提出该问题的审查员 SlotName 列表
	Status     string   `json:"status,omitempty"`   // open | fixed | frozen_p2 | waived
	FirstRound int      `json:"firstRound,omitempty"`
	LastRound  int      `json:"lastRound,omitempty"`
}

type IssueResolution struct {
	IssueID string `json:"issueId"`
	Status  string `json:"status"` // fixed | not_fixed
	Note    string `json:"note,omitempty"`
}

// WorkflowRun 单次 CLI 执行身份（支持重启恢复与幂等防重）
type WorkflowRun struct {
	ID              string       `json:"id"`
	TaskID          string       `json:"taskId"`
	UnitID          string       `json:"unitId,omitempty"`
	Role            string       `json:"role"`
	ReviewerSlot    string       `json:"reviewerSlot,omitempty"`
	Attempt         int          `json:"attempt"`
	Round           int          `json:"round"`
	Generation      int          `json:"generation"`
	Nonce           string       `json:"nonce"`
	Agent           string       `json:"agent"`
	Transport       string       `json:"transport"` // stream-json | codex-app-server | headless | tmux
	NativeSessionID string       `json:"nativeSessionId,omitempty"`
	WorkDir         string       `json:"workDir"`
	RequestedCfg    RoleEndpoint `json:"requestedCfg"`
	ActualModel     string       `json:"actualModel,omitempty"`
	CandidateSHA    string       `json:"candidateSha,omitempty"`
	State           string       `json:"state"`
	Error           string       `json:"error,omitempty"`
	StartedAt       int64        `json:"startedAt"`
	FinishedAt      int64        `json:"finishedAt,omitempty"`
}

// WorkflowArtifact 登记在任务中的结构化或文本产物（按 ID 访问，禁止原始路径拼接）
type WorkflowArtifact struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"` // spec | arch | plan | test_log | review_raw | review_summary | arch_guidance | acceptance | diff
	Name      string `json:"name"`
	UnitID    string `json:"unitId,omitempty"`
	Round     int    `json:"round,omitempty"`
	MimeType  string `json:"mimeType"`
	Size      int64  `json:"size"`
	CreatedAt int64  `json:"createdAt"`
}

// WorkflowMsg 统一流式对话消息（左侧对话与检验舱直接渲染）
type WorkflowMsg struct {
	ID        string `json:"id"`
	Role      string `json:"role"`      // user | assistant | tool | system | thinking
	Author    string `json:"author,omitempty"`
	Agent     string `json:"agent,omitempty"`
	ToolName  string `json:"toolName,omitempty"`
	Text      string `json:"text"`
	IsError   bool   `json:"isError,omitempty"`
	Streaming bool   `json:"streaming,omitempty"`
	At        int64  `json:"at"`
}

// WorkflowPermissionReq 来自原生流式通道的结构化权限审批请求
type WorkflowPermissionReq struct {
	ID           string          `json:"id"`
	TaskID       string          `json:"taskId"`
	UnitID       string          `json:"unitId,omitempty"`
	RunID        string          `json:"runId"`
	Role         string          `json:"role"`
	Agent        string          `json:"agent"`
	Tool         string          `json:"tool"`
	Summary      string          `json:"summary"`
	Detail       json.RawMessage `json:"detail,omitempty"`
	AllowRules   []string        `json:"allowRules,omitempty"`   // 拟放行的命令前缀列表（AGY 交互式放行使用）
	CanPermanent bool            `json:"canPermanent,omitempty"` // 是否支持「永久放行」写入全局工作流白名单
	CreatedAt    int64           `json:"createdAt"`
}

// WorkflowEvent 审计时间线与 WebSocket 增量推送事件
type WorkflowEvent struct {
	Seq     int64  `json:"seq"`
	TaskID  string `json:"taskId"`
	Kind    string `json:"kind"` // snapshot | task.updated | msg.append | msg.delta | permission.opened | permission.resolved
	Channel string `json:"channel,omitempty"`
	Payload any    `json:"payload,omitempty"`
	At      int64  `json:"at"`
}

// WorkflowTaskSummary 列表页、L1 总览看板与无边画布使用的轻量摘要
type WorkflowTaskSummary struct {
	ID                 string               `json:"id"`
	ShortID            string               `json:"shortId"`
	Version            int64                `json:"version"`
	Project            string               `json:"project"`
	Title              string               `json:"title"`
	Tier               string               `json:"tier"`
	Status             string               `json:"status"`
	PMStep             string               `json:"pmStep"`
	ArchitectStep      string               `json:"architectStep"`
	BaseBranch         string               `json:"baseBranch"`
	IntegrationBranch  string               `json:"integrationBranch,omitempty"`
	WaitingReason      string               `json:"waitingReason,omitempty"`
	WaitingCount       int                  `json:"waitingCount"`
	ActiveUnits        int                  `json:"activeUnits"`
	ReviewingUnits     int                  `json:"reviewingUnits"`
	DoneUnits          int                  `json:"doneUnits"`
	TotalUnits         int                  `json:"totalUnits"`
	FeatureCount       int                  `json:"featureCount"`
	PendingPermissions int                  `json:"pendingPermissions"`
	ActiveChannel      string               `json:"activeChannel,omitempty"`
	LiveActivity       string               `json:"liveActivity,omitempty"`
	LiveNote           string               `json:"liveNote,omitempty"`
	ActiveStartedAt    int64                `json:"activeStartedAt,omitempty"`
	LastActivityAt     int64                `json:"lastActivityAt,omitempty"`
	ActiveToolCount    int                  `json:"activeToolCount,omitempty"`
	ActiveSubagents    int                  `json:"activeSubagents,omitempty"`
	Features           []*WorkflowFeature   `json:"features,omitempty"`
	Units              []WorkflowUnitDigest `json:"units,omitempty"`
	CreatedAt          int64                `json:"createdAt"`
	UpdatedAt          int64                `json:"updatedAt"`
	ArchivedAt         int64                `json:"archivedAt,omitempty"`
}

// WorkflowUnitDigest L1 全局画布近景展示用的轻量单元摘要
type WorkflowUnitDigest struct {
	ID            string            `json:"id"`
	FeatureID     string            `json:"featureId"`
	Seq           int               `json:"seq"`
	Title         string            `json:"title"`
	Status        string            `json:"status"`
	ActiveActor   string            `json:"activeActor"`
	Activity      string            `json:"activity,omitempty"`
	CurrentRound  int               `json:"currentRound"`
	DevAgent      string            `json:"devAgent"`
	DevModel      string            `json:"devModel,omitempty"`
	SubagentCount int               `json:"subagentCount"`
	OpenP0        int               `json:"openP0"`
	OpenP1        int               `json:"openP1"`
	Reviews       []ReviewBadgeInfo `json:"reviews,omitempty"`
	DependsOn     []string          `json:"dependsOn,omitempty"`
}

type ReviewBadgeInfo struct {
	SlotID   string `json:"slotId"`
	SlotName string `json:"slotName"`
	Agent    string `json:"agent"`
	Status   string `json:"status"`
	Verdict  string `json:"verdict,omitempty"`
	P0       int    `json:"p0"`
	P1       int    `json:"p1"`
}

func (t *WorkflowTask) summary() WorkflowTaskSummary {
	s := WorkflowTaskSummary{
		ID:                 t.ID,
		ShortID:            t.ShortID,
		Version:            t.Version,
		Project:            t.Project,
		Title:              t.Title,
		Tier:               t.Tier,
		Status:             t.Status,
		PMStep:             t.PMStep,
		ArchitectStep:      t.ArchitectStep,
		BaseBranch:         t.BaseBranch,
		IntegrationBranch:  t.IntegrationBranch,
		WaitingReason:      t.WaitingReason,
		TotalUnits:         len(t.Units),
		FeatureCount:       len(t.Features),
		PendingPermissions: len(t.Permissions),
		Features:           t.Features,
		CreatedAt:          t.CreatedAt,
		UpdatedAt:          t.UpdatedAt,
		ArchivedAt:         t.ArchivedAt,
	}
	if t.ArchivedAt == 0 {
		if t.Status == wfTaskAwaitingConfirm || t.Status == wfTaskAwaitingPlanApproval || t.Status == wfTaskAwaitingMerge {
			s.WaitingCount++
		}
		s.WaitingCount += len(t.Permissions)
	}
	s.Units = make([]WorkflowUnitDigest, 0, len(t.Units))
	for _, u := range t.Units {
		devCfg := t.RoleConfig.Developer
		if u.DevOverride != nil {
			devCfg = *u.DevOverride
		}
		d := WorkflowUnitDigest{
			ID:            u.ID,
			FeatureID:     u.FeatureID,
			Seq:           u.Seq,
			Title:         u.Title,
			Status:        u.Status,
			ActiveActor:   u.ActiveActor,
			Activity:      u.Activity,
			CurrentRound:  u.CurrentRound,
			DevAgent:      devCfg.Agent,
			DevModel:      devCfg.Model,
			SubagentCount: len(u.NativeSubagents),
			DependsOn:     u.DependsOn,
		}
		for _, iss := range u.OpenIssues {
			if iss.Status != "fixed" && iss.Status != "waived" {
				if iss.Severity == "P0" {
					d.OpenP0++
				} else if iss.Severity == "P1" {
					d.OpenP1++
				}
			}
		}
		if len(u.Rounds) > 0 {
			last := u.Rounds[len(u.Rounds)-1]
			for _, rv := range last.Reviews {
				b := ReviewBadgeInfo{
					SlotID:   rv.SlotID,
					SlotName: rv.SlotName,
					Agent:    rv.Agent,
					Status:   rv.Status,
					Verdict:  rv.Verdict,
				}
				for _, iss := range rv.Issues {
					if iss.Severity == "P0" {
						b.P0++
					} else if iss.Severity == "P1" {
						b.P1++
					}
				}
				d.Reviews = append(d.Reviews, b)
			}
		}
		s.Units = append(s.Units, d)
		switch u.Status {
		case wfUnitDone:
			s.DoneUnits++
		case wfUnitPreparing, wfUnitCoding, wfUnitTesting, wfUnitMerging:
			s.ActiveUnits++
		case wfUnitReviewing, wfUnitAggregating:
			s.ActiveUnits++
			s.ReviewingUnits++
		case wfUnitWaitingHuman, wfUnitEnvironmentBlocked, wfUnitRunnerError, wfUnitMergeConflict:
			if t.ArchivedAt == 0 {
				s.WaitingCount++
			}
		}
	}
	t.fillSummaryLive(&s)
	return s
}

func (t *WorkflowTask) fillSummaryLive(s *WorkflowTaskSummary) {
	if t.ArchivedAt > 0 || t.Status == wfTaskCompleted || t.Status == wfTaskCancelled || t.Status == wfTaskFailed {
		return
	}
	activeCh := ""
	switch t.Status {
	case wfTaskPlanning, wfTaskIntegrating, wfTaskFinalReview, wfTaskAwaitingPlanApproval, wfTaskAwaitingMerge:
		activeCh = "architect"
	case wfTaskIntake, wfTaskAwaitingConfirm:
		activeCh = "pm"
	}
	if activeCh == "" {
		if t.ChannelActivity["architect"] != "" {
			activeCh = "architect"
		} else if t.ChannelActivity["pm"] != "" {
			activeCh = "pm"
		} else {
			var best *WorkflowUnit
			for _, u := range t.Units {
				if t.ChannelActivity[u.ID] != "" || isWorkflowUnitActive(u.Status) {
					if best == nil || u.UpdatedAt > best.UpdatedAt {
						best = u
					}
				}
			}
			if best != nil {
				activeCh = best.ID
			}
		}
	}
	if activeCh == "" {
		return
	}
	s.ActiveChannel = activeCh
	if act := strings.TrimSpace(t.ChannelActivity[activeCh]); act != "" {
		s.LiveActivity = act
	} else if u := t.findUnit(activeCh); u != nil && strings.TrimSpace(u.Activity) != "" {
		s.LiveActivity = strings.TrimSpace(u.Activity)
	}
	if s.LiveActivity != "" || t.Status == wfTaskIntake || t.Status == wfTaskPlanning || t.Status == wfTaskIntegrating || t.Status == wfTaskFinalReview {
		s.ActiveStartedAt = t.channelActiveStartedAt(activeCh)
	}
	if msgs := t.Messages[activeCh]; len(msgs) > 0 {
		for _, m := range msgs {
			if m.Role == "tool" {
				s.ActiveToolCount++
			}
		}
		if lastAt := msgs[len(msgs)-1].At; lastAt > 0 {
			s.LastActivityAt = lastAt
		}
		s.LiveNote = extractLiveNote(msgs)
	}
	if t.UpdatedAt > s.LastActivityAt {
		s.LastActivityAt = t.UpdatedAt
	}
	var subs []WorkflowSubagent
	if u := t.findUnit(activeCh); u != nil {
		subs = u.NativeSubagents
	} else {
		subs = t.ChannelSubagents[activeCh]
	}
	for _, sa := range subs {
		if sa.Status == "running" {
			s.ActiveSubagents++
		}
	}
}

func isWorkflowUnitActive(status string) bool {
	switch status {
	case wfUnitPreparing, wfUnitCoding, wfUnitTesting, wfUnitReviewing, wfUnitAggregating, wfUnitMerging:
		return true
	}
	return false
}

func canReplanTask(t *WorkflowTask) bool {
	if t == nil || t.ArchivedAt > 0 || strings.TrimSpace(t.IntegrationBranch) != "" {
		return false
	}
	switch t.Status {
	case wfTaskPlanning, wfTaskAwaitingPlanApproval:
		return true
	case wfTaskPaused:
		switch t.PausedFromStatus {
		case wfTaskPlanning, wfTaskAwaitingPlanApproval:
			return true
		case "":
			return t.PMStep == wfPMDone || strings.TrimSpace(t.SpecArtifactID) != ""
		}
	}
	return false
}

func (t *WorkflowTask) channelActiveStartedAt(ch string) int64 {
	if t.ChannelStartedAt != nil && t.ChannelStartedAt[ch] > 0 {
		return t.ChannelStartedAt[ch]
	}
	runActive := func(r *WorkflowRun) bool {
		return r != nil && r.StartedAt > 0 && (r.State == wfRunRunning || r.State == wfRunLaunching)
	}
	if ch == "pm" {
		if r := t.findRun(t.PMRunID); runActive(r) {
			return r.StartedAt
		}
		for i := len(t.Runs) - 1; i >= 0; i-- {
			r := t.Runs[i]
			if r.Role == wfRolePM && runActive(r) {
				return r.StartedAt
			}
		}
	} else if ch == "architect" {
		if r := t.findRun(t.ArchitectRunID); runActive(r) {
			return r.StartedAt
		}
		for i := len(t.Runs) - 1; i >= 0; i-- {
			r := t.Runs[i]
			if r.Role == wfRoleArchitect && runActive(r) {
				return r.StartedAt
			}
		}
	} else if u := t.findUnit(ch); u != nil {
		if r := t.findRun(u.ActiveRunID); runActive(r) {
			return r.StartedAt
		}
		for i := len(t.Runs) - 1; i >= 0; i-- {
			r := t.Runs[i]
			if r.UnitID == ch && runActive(r) {
				return r.StartedAt
			}
		}
		if u.StartedAt > 0 {
			return u.StartedAt
		}
	}
	return 0
}

// planBlockStart 返回回复里真正的 <wf-plan> 规划块起点：取最后一个独占行首的开标签。
// 架构师常在正文里顺口提到 `<wf-plan>`（行内），按第一次出现截断会把说明文字切成半句；
// 没有行首开标签时，只认后面跟着闭标签的那一个（同 extractTaggedBlock 取最后一块），都没有返回 -1。
func planBlockStart(text string) int {
	const openTag = "<wf-plan>"
	last := -1
	for i := 0; i < len(text); {
		j := strings.Index(text[i:], openTag)
		if j < 0 {
			break
		}
		pos := i + j
		lineStart := strings.LastIndexByte(text[:pos], '\n') + 1
		if strings.TrimSpace(text[lineStart:pos]) == "" {
			last = pos
		}
		i = pos + len(openTag)
	}
	if last >= 0 {
		return last
	}
	if end := strings.LastIndex(text, "</wf-plan>"); end >= 0 {
		return strings.LastIndex(text[:end], openTag)
	}
	return -1
}

func extractLiveNote(msgs []WorkflowMsg) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != "assistant" {
			continue
		}
		txt := strings.TrimSpace(m.Text)
		if txt == "" {
			continue
		}
		if idx := planBlockStart(txt); idx >= 0 {
			txt = strings.TrimSpace(txt[:idx])
		}
		if txt == "" {
			continue
		}
		inFence := false
		for _, line := range strings.Split(txt, "\n") {
			l := strings.TrimSpace(line)
			if strings.HasPrefix(l, "```") {
				inFence = !inFence
				continue
			}
			if inFence || l == "" || l == "---" || l == "***" {
				continue
			}
			l = strings.TrimLeft(l, "#>-* ")
			l = strings.TrimSpace(l)
			if l != "" {
				return oneLine(l, 120)
			}
		}
	}
	return ""
}

// extractLatestPMSpecCandidate 仅提取具备实质篇幅（>=120 字符）的 PM 方案回复，绝不把简短开场白误当正式规格。
func extractLatestPMSpecCandidate(msgs []WorkflowMsg) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != "assistant" {
			continue
		}
		txt := strings.TrimSpace(m.Text)
		if len([]rune(txt)) >= 120 {
			return txt
		}
	}
	return ""
}

func quiesceSubagentList(subs []WorkflowSubagent, now int64) bool {
	changed := false
	for i := range subs {
		if subs[i].Status == "running" {
			subs[i].Status = "error"
			subs[i].UpdatedAt = now
			changed = true
		}
	}
	return changed
}

func (t *WorkflowTask) findUnit(unitID string) *WorkflowUnit {
	for _, u := range t.Units {
		if u.ID == unitID {
			return u
		}
	}
	return nil
}

func (t *WorkflowTask) findFeature(featureID string) *WorkflowFeature {
	for _, f := range t.Features {
		if f.ID == featureID {
			return f
		}
	}
	return nil
}

func (t *WorkflowTask) findRun(runID string) *WorkflowRun {
	for _, r := range t.Runs {
		if r.ID == runID {
			return r
		}
	}
	return nil
}

func (t *WorkflowTask) findArtifact(artID string) *WorkflowArtifact {
	for _, a := range t.Artifacts {
		if a.ID == artID {
			return a
		}
	}
	return nil
}

// ArchitectPlanDoc 架构师输出的 03-plan.json 结构（不限制特性和单元数量）
type ArchitectPlanDoc struct {
	Nonce        string `json:"nonce,omitempty"`
	Summary      string `json:"summary"`
	Architecture string `json:"architecture"`
	Features     []struct {
		ID        string   `json:"id"`
		Title     string   `json:"title"`
		Summary   string   `json:"summary,omitempty"`
		DependsOn []string `json:"dependsOn,omitempty"`
	} `json:"features"`
	Units []struct {
		ID             string        `json:"id"`
		FeatureID      string        `json:"featureId"`
		Title          string        `json:"title"`
		Brief          string        `json:"brief"`
		Acceptance     []string      `json:"acceptance,omitempty"`
		HintPaths      []string      `json:"hintPaths,omitempty"`
		DependsOn      []string      `json:"dependsOn,omitempty"`
		SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
	} `json:"units"`
}

// ReviewResultDoc 无头只读审查员按原生 JSON Schema 返回的严格结构
type ReviewResultDoc struct {
	Verdict          string            `json:"verdict"` // approve | request_changes | rollback_and_redesign
	ScopeNote        string            `json:"scope_note"`
	RedesignPlan     string            `json:"redesign_plan,omitempty"`
	IssueResolutions []IssueResolution `json:"issue_resolutions,omitempty"`
	Issues           []struct {
		Severity string `json:"severity"` // P0 | P1 | P2
		File     string `json:"file"`
		Line     int    `json:"line,omitempty"`
		Title    string `json:"title"`
		Evidence string `json:"evidence"`
		FixHint  string `json:"fix_hint,omitempty"`
	} `json:"issues"`
}

// FinalAcceptanceDoc 架构师最终集成验收结构化结论
type FinalAcceptanceDoc struct {
	Verdict  string   `json:"verdict"` // approve | hold
	Summary  string   `json:"summary"`
	Blockers []string `json:"blockers"`
}

func validateReviewResultDoc(doc *ReviewResultDoc) error {
	return validateReviewResultDocWithOpen(doc, nil)
}

func validateReviewResultDocWithOpen(doc *ReviewResultDoc, openBlockingIDs map[string]bool) error {
	if doc == nil {
		return errors.New("审查结果为空")
	}
	switch doc.Verdict {
	case "approve", "request_changes", "rollback_and_redesign":
	default:
		return fmt.Errorf("非法审查 verdict: %q", doc.Verdict)
	}
	if doc.Issues == nil {
		return errors.New("审查结果缺少必填字段 issues 数组")
	}
	hasBlocking := false
	for i, iss := range doc.Issues {
		sev := strings.ToUpper(strings.TrimSpace(iss.Severity))
		if sev != "P0" && sev != "P1" && sev != "P2" {
			return fmt.Errorf("审查 issue #%d severity 非法: %q", i+1, iss.Severity)
		}
		if sev == "P0" || sev == "P1" {
			hasBlocking = true
		}
		if strings.TrimSpace(iss.Title) == "" || strings.TrimSpace(iss.File) == "" {
			return fmt.Errorf("审查 issue #%d 缺少 file 或 title", i+1)
		}
	}
	hasValidNotFixed := false
	for _, r := range doc.IssueResolutions {
		if r.Status == "not_fixed" && openBlockingIDs[r.IssueID] {
			hasValidNotFixed = true
			break
		}
	}
	if doc.Verdict == "request_changes" && len(doc.Issues) == 0 && !hasValidNotFixed {
		return errors.New("审查 verdict=request_changes 但未提供任何 issue 或指向真实未关闭 P0/P1 的 not_fixed 记录")
	}
	if doc.Verdict == "rollback_and_redesign" && strings.TrimSpace(doc.RedesignPlan) == "" && !hasBlocking {
		return errors.New("审查 verdict=rollback_and_redesign 必须提供 redesign_plan 或 P0/P1 阻断证据")
	}
	return nil
}

// ValidatePlanDAG 验证架构师计划是否存在非法 ID、保留名/大小写碰撞、缺失引用或循环依赖
func validatePlanDAG(plan *ArchitectPlanDoc) error {
	if len(plan.Units) == 0 {
		return errors.New("架构计划中至少需要 1 个执行单元")
	}
	featSet := map[string]bool{}
	featSlugSet := map[string]bool{}
	for i := range plan.Features {
		f := &plan.Features[i]
		id := strings.TrimSpace(f.ID)
		if id == "" {
			return fmt.Errorf("特性 #%d 缺少 id", i+1)
		}
		if !wfPlanIDRe.MatchString(id) || wfReservedPlanIDs[strings.ToLower(id)] {
			return fmt.Errorf("特性 id 不合法或使用了保留名: %q（仅允许 [A-Za-z0-9_-]，首字符为字母或数字）", id)
		}
		slug := strings.ToLower(id)
		if featSet[id] || featSlugSet[slug] {
			return fmt.Errorf("特性 id 重复或大小写冲突: %s", id)
		}
		f.ID = id
		f.Title = strings.TrimSpace(f.Title)
		featSet[id] = true
		featSlugSet[slug] = true
	}
	// 如果没填 features 但填了 units，自动兜底一个默认特性
	if len(plan.Features) == 0 {
		featSet["f1"] = true
	}
	unitDeps := map[string][]string{}
	unitSlugSet := map[string]bool{}
	for i := range plan.Units {
		u := &plan.Units[i]
		id := strings.TrimSpace(u.ID)
		if id == "" {
			return fmt.Errorf("执行单元 #%d 缺少 id", i+1)
		}
		if !wfPlanIDRe.MatchString(id) || wfReservedPlanIDs[strings.ToLower(id)] {
			return fmt.Errorf("执行单元 id 不合法或使用了保留名: %q（仅允许 [A-Za-z0-9_-]，首字符为字母或数字）", id)
		}
		slug := strings.ToLower(id)
		if _, dup := unitDeps[id]; dup || unitSlugSet[slug] {
			return fmt.Errorf("执行单元 id 重复或规范化后冲突: %s", id)
		}
		fid := strings.TrimSpace(u.FeatureID)
		if fid == "" {
			fid = "f1"
		}
		if !featSet[fid] {
			return fmt.Errorf("执行单元 %s 引用了不存在的特性 %s", id, fid)
		}
		u.ID = id
		u.FeatureID = fid
		u.Title = strings.TrimSpace(u.Title)
		cleanedDeps := make([]string, 0, len(u.DependsOn))
		seenDep := make(map[string]bool, len(u.DependsOn))
		for _, d := range u.DependsOn {
			d = strings.TrimSpace(d)
			if d != "" && !seenDep[d] {
				seenDep[d] = true
				cleanedDeps = append(cleanedDeps, d)
			}
		}
		u.DependsOn = cleanedDeps
		if len(u.SuggestedTests) > 0 {
			cleanedTests := make([]CommandStep, 0, len(u.SuggestedTests))
			for _, st := range u.SuggestedTests {
				if len(st.Argv) == 0 {
					continue
				}
				argv := make([]string, 0, len(st.Argv))
				for _, a := range st.Argv {
					if a = strings.TrimSpace(a); a != "" {
						argv = append(argv, a)
					}
				}
				if len(argv) == 0 {
					continue
				}
				st.Argv = argv
				st.Name = strings.TrimSpace(st.Name)
				if st.Name == "" {
					st.Name = argv[0]
				}
				cleanedTests = append(cleanedTests, st)
			}
			u.SuggestedTests = cleanedTests
		}
		unitDeps[id] = cleanedDeps
		unitSlugSet[slug] = true
	}
	for id, deps := range unitDeps {
		for _, dep := range deps {
			if dep == id {
				return fmt.Errorf("执行单元 %s 不能依赖自身", id)
			}
			if _, ok := unitDeps[dep]; !ok {
				return fmt.Errorf("执行单元 %s 依赖了不存在的单元 %s", id, dep)
			}
		}
	}
	// Kahn / DFS 环检测
	color := map[string]int{} // 0=unvisited, 1=visiting, 2=done
	var dfs func(string) error
	dfs = func(u string) error {
		color[u] = 1
		for _, dep := range unitDeps[u] {
			if color[dep] == 1 {
				return fmt.Errorf("执行单元依赖存在循环: %s -> %s", u, dep)
			}
			if color[dep] == 0 {
				if err := dfs(dep); err != nil {
					return err
				}
			}
		}
		color[u] = 2
		return nil
	}
	for id := range unitDeps {
		if color[id] == 0 {
			if err := dfs(id); err != nil {
				return err
			}
		}
	}
	return nil
}
