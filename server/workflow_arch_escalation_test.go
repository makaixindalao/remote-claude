package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// archEscalationHarness 单单元编排任务的可编程 mock：审查员 / 架构师兜底 / 程序员行为均可替换
type archEscalationHarness struct {
	devCalls     atomic.Int32
	archCalls    atomic.Int32
	reviewCalls  atomic.Int32
	mu           sync.Mutex
	devPrompts   []string
	archPrompts  []string
	revPrompts   []string
	onReview     func(n int32, prompt string) map[string]any
	onArch       func(n int32, prompt string) map[string]any
	onDevWrite   func(workDir, prompt string, n int32)
	arbCalls     atomic.Int32
	onArbitrate  func(n int32, prompt string) (map[string]any, error)
}

func (h *archEscalationHarness) factory() *mockRunnerFactory {
	return &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role + "-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{Text: "spec ok"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"write a.txt","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					case wfRoleDeveloper:
						n := h.devCalls.Add(1)
						h.mu.Lock()
						h.devPrompts = append(h.devPrompts, text)
						h.mu.Unlock()
						_ = os.WriteFile(filepath.Join(opts.WorkDir, "a.txt"), []byte(fmt.Sprintf("v%d\n", n)), 0o644)
						if h.onDevWrite != nil {
							h.onDevWrite(opts.WorkDir, text, n)
						}
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("done [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if strings.Contains(opts.Prompt, "终验合入") {
				return mockApproveHeadlessJSON(opts), nil
			}
			if opts.Schema == wfArbitrationSchemaJSON {
				n := h.arbCalls.Add(1)
				doc := map[string]any{"decision": "confirm_redesign", "reason": "off-track", "redesign_plan": "ARB-PLAN: restructure a.txt"}
				if h.onArbitrate != nil {
					d, err := h.onArbitrate(n, opts.Prompt)
					if err != nil {
						return HeadlessReviewOutput{}, err
					}
					doc = d
				}
				b, _ := json.Marshal(doc)
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			if opts.Schema == wfArchGuidanceSchemaJSON {
				n := h.archCalls.Add(1)
				h.mu.Lock()
				h.archPrompts = append(h.archPrompts, opts.Prompt)
				h.mu.Unlock()
				doc := map[string]any{"decision": "continue_fix", "diagnosis": "reviewer issue is real", "guidance": "GUIDE-STEP: fix a.txt properly", "redesign_plan": ""}
				if h.onArch != nil {
					doc = h.onArch(n, opts.Prompt)
				}
				b, _ := json.Marshal(doc)
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			if opts.Schema == wfReviewSchemaJSON {
				n := h.reviewCalls.Add(1)
				h.mu.Lock()
				h.revPrompts = append(h.revPrompts, opts.Prompt)
				h.mu.Unlock()
				if h.onReview != nil {
					if doc := h.onReview(n, opts.Prompt); doc != nil {
						b, _ := json.Marshal(doc)
						return HeadlessReviewOutput{StructuredOutput: b}, nil
					}
				}
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}
}

// approveDoc 第 2+ 轮通过时必须逐项核验上轮未关闭问题，否则会被判为漏报
func approveDoc(prompt string) map[string]any {
	resolutions := []map[string]any{}
	if strings.Contains(prompt, "ISS-001") {
		resolutions = append(resolutions, map[string]any{"issueId": "ISS-001", "status": "fixed", "note": "ok"})
	}
	return map[string]any{
		"verdict":           "approve",
		"scope_note":        "ok",
		"redesign_plan":     "",
		"issue_resolutions": resolutions,
		"issues":            []any{},
	}
}

func requestChangesDoc(prompt string) map[string]any {
	resolutions := []map[string]any{}
	if strings.Contains(prompt, "ISS-001") {
		resolutions = append(resolutions, map[string]any{"issueId": "ISS-001", "status": "not_fixed", "note": "still broken"})
	}
	return map[string]any{
		"verdict":           "request_changes",
		"scope_note":        "ok",
		"redesign_plan":     "",
		"issue_resolutions": resolutions,
		"issues":            []map[string]any{{"severity": "P1", "file": "a.txt", "line": 1, "title": "a.txt wrong", "evidence": "bad content", "fix_hint": "fix it"}},
	}
}

func startArchEscalationTask(t *testing.T, s *Server, preset WorkflowPresetConfig) string {
	t.Helper()
	ctx := context.Background()
	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "test", RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingConfirm
	})
	cur, _ := s.workflows.store.get(task.ID)
	if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "spec"}); err != nil {
		t.Fatal(err)
	}
	return task.ID
}

func archTestPreset(maxFix int, archLimit int) WorkflowPresetConfig {
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	preset.Reviewers = preset.Reviewers[:1]
	preset.MaxFixRounds = maxFix
	preset.MaxArchInterventions = &archLimit
	return preset
}

func waitUnitStatus(t *testing.T, s *Server, taskID string, timeout time.Duration, want ...string) *WorkflowTask {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, _ := s.workflows.store.get(taskID)
		if c.Status == wfTaskAwaitingMerge {
			for _, w := range want {
				if w == wfTaskAwaitingMerge {
					return c
				}
			}
		}
		if u := c.findUnit("u1"); u != nil {
			for _, w := range want {
				if u.Status == w {
					return c
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	c, _ := s.workflows.store.get(taskID)
	b, _ := json.MarshalIndent(c.findUnit("u1"), "", "  ")
	t.Fatalf("timeout waiting for %v: task=%s\n%s", want, c.Status, string(b))
	return nil
}

// 审查轮次预算用尽 → 架构师兜底给出指导 → 程序员按指导继续修复 → 审查员看到裁定后通过，全程不转人工
func TestArchEscalation_ReviewBudgetExhaustedContinuesWithGuidance(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	h := &archEscalationHarness{}
	h.onReview = func(n int32, prompt string) map[string]any {
		if strings.Contains(prompt, "架构师兜底介入裁定") && strings.Contains(prompt, "GUIDE-STEP") {
			return approveDoc(prompt)
		}
		return requestChangesDoc(prompt)
	}
	s := newTestWorkflowServer(t, rcRoot, h.factory())
	taskID := startArchEscalationTask(t, s, archTestPreset(2, 3))

	c := waitUnitStatus(t, s, taskID, 15*time.Second, wfTaskAwaitingMerge, wfUnitWaitingHuman, wfUnitRunnerError)
	if c.Status != wfTaskAwaitingMerge {
		b, _ := json.MarshalIndent(c.findUnit("u1"), "", "  ")
		t.Fatalf("expected task to finish without human, got task=%s\n%s", c.Status, string(b))
	}
	u := c.findUnit("u1")
	if h.archCalls.Load() != 1 || u.ArchInterventions != 1 {
		t.Fatalf("expected exactly 1 architect intervention, calls=%d unit=%d", h.archCalls.Load(), u.ArchInterventions)
	}
	// 2 轮审查用尽预算 + 1 轮指导后复审通过
	if h.reviewCalls.Load() != 3 || h.devCalls.Load() != 3 {
		t.Fatalf("expected 3 reviews and 3 dev turns, got reviews=%d dev=%d", h.reviewCalls.Load(), h.devCalls.Load())
	}
	h.mu.Lock()
	lastDev := h.devPrompts[len(h.devPrompts)-1]
	archPrompt := h.archPrompts[0]
	h.mu.Unlock()
	if !strings.Contains(lastDev, "GUIDE-STEP") || !strings.Contains(lastDev, "a.txt wrong") {
		t.Fatalf("developer prompt after escalation must carry both review findings and architect guidance:\n%s", lastDev)
	}
	if !strings.Contains(archPrompt, "已达最大修复轮次 (2)") || !strings.Contains(archPrompt, "a.txt wrong") {
		t.Fatalf("architect prompt must state trigger and findings:\n%s", archPrompt)
	}
	guided := 0
	for _, rd := range u.Rounds {
		if rd.ArchGuidance != "" {
			guided++
			if rd.Round != 2 || !strings.Contains(rd.ArchGuidance, "GUIDE-STEP") {
				t.Fatalf("guidance should be recorded on round 2, got round=%d guidance=%q", rd.Round, rd.ArchGuidance)
			}
		}
	}
	if guided != 1 {
		t.Fatalf("expected guidance recorded on exactly one round, got %d", guided)
	}
	found := false
	for _, a := range c.Artifacts {
		if a.Kind == "arch_guidance" && a.UnitID == "u1" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected arch_guidance artifact")
	}
}

// 兜底次数用完 → 沿用原逻辑转人工，并在原因里说明
func TestArchEscalation_ExhaustedFallsBackToHuman(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	h := &archEscalationHarness{}
	h.onReview = func(n int32, prompt string) map[string]any { return requestChangesDoc(prompt) }
	s := newTestWorkflowServer(t, rcRoot, h.factory())
	taskID := startArchEscalationTask(t, s, archTestPreset(1, 1))

	c := waitUnitStatus(t, s, taskID, 15*time.Second, wfUnitWaitingHuman, wfUnitRunnerError, wfTaskAwaitingMerge)
	u := c.findUnit("u1")
	if u.Status != wfUnitWaitingHuman || u.FailedPhase != "review_changes" {
		t.Fatalf("expected waiting_human/review_changes, got %s/%s: %s", u.Status, u.FailedPhase, u.WaitingReason)
	}
	if !strings.Contains(u.WaitingReason, "架构师兜底介入 1 次后仍未收敛") {
		t.Fatalf("waiting reason should mention exhausted architect interventions: %s", u.WaitingReason)
	}
	// 轮次预算 1：第 1 轮审查即超限 → 兜底 1 次续修 → 第 2 轮审查再超限 → 兜底用完转人工
	if h.archCalls.Load() != 1 || u.ArchInterventions != 1 || h.reviewCalls.Load() != 2 {
		t.Fatalf("expected 1 architect call and 2 reviews, got arch=%d unit=%d reviews=%d", h.archCalls.Load(), u.ArchInterventions, h.reviewCalls.Load())
	}
	if !strings.Contains(u.PendingFeedback, "a.txt wrong") {
		t.Fatalf("pending feedback must keep latest review summary for the human: %q", u.PendingFeedback)
	}
}

// 兜底关闭（0）→ 行为与旧版本一致：超限直接转人工，不调用架构师
func TestArchEscalation_DisabledKeepsOldBehavior(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	h := &archEscalationHarness{}
	h.onReview = func(n int32, prompt string) map[string]any { return requestChangesDoc(prompt) }
	s := newTestWorkflowServer(t, rcRoot, h.factory())
	taskID := startArchEscalationTask(t, s, archTestPreset(1, 0))

	c := waitUnitStatus(t, s, taskID, 15*time.Second, wfUnitWaitingHuman, wfUnitRunnerError, wfTaskAwaitingMerge)
	u := c.findUnit("u1")
	if u.Status != wfUnitWaitingHuman || h.archCalls.Load() != 0 || h.reviewCalls.Load() != 1 {
		t.Fatalf("expected immediate human block without architect, got status=%s arch=%d reviews=%d", u.Status, h.archCalls.Load(), h.reviewCalls.Load())
	}
	if strings.Contains(u.WaitingReason, "架构师兜底") {
		t.Fatalf("disabled escalation must not mention architect: %s", u.WaitingReason)
	}
}

// 前置测试失败次数用尽 → 架构师兜底指导 → 重置测试失败预算 → 程序员按指导修好后测试通过
func TestArchEscalation_TestFailureBudgetExhausted(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	h := &archEscalationHarness{}
	h.onArch = func(n int32, prompt string) map[string]any {
		return map[string]any{"decision": "continue_fix", "diagnosis": "missing marker file", "guidance": "CREATE-FIXED-MARKER", "redesign_plan": ""}
	}
	h.onDevWrite = func(workDir, prompt string, n int32) {
		if strings.Contains(prompt, "CREATE-FIXED-MARKER") {
			_ = os.WriteFile(filepath.Join(workDir, "fixed.txt"), []byte("ok\n"), 0o644)
		}
	}
	s := newTestWorkflowServer(t, rcRoot, h.factory())
	preset := archTestPreset(2, 2)
	preset.TestSteps = []CommandStep{{Name: "marker", Argv: []string{"sh", "-c", "test -f fixed.txt"}}}
	taskID := startArchEscalationTask(t, s, preset)

	c := waitUnitStatus(t, s, taskID, 20*time.Second, wfTaskAwaitingMerge, wfUnitWaitingHuman, wfUnitRunnerError)
	if c.Status != wfTaskAwaitingMerge {
		u := c.findUnit("u1")
		t.Fatalf("expected task to finish, got task=%s unit=%s reason=%s", c.Status, u.Status, u.WaitingReason)
	}
	u := c.findUnit("u1")
	if h.archCalls.Load() != 1 || u.ArchInterventions != 1 || h.devCalls.Load() != 3 {
		t.Fatalf("expected 2 failed test rounds + 1 guided round, got arch=%d unit=%d dev=%d", h.archCalls.Load(), u.ArchInterventions, h.devCalls.Load())
	}
	h.mu.Lock()
	archPrompt := h.archPrompts[0]
	h.mu.Unlock()
	if !strings.Contains(archPrompt, "前置测试已失败 2 次") || !strings.Contains(archPrompt, "marker") {
		t.Fatalf("architect prompt must carry test failure context:\n%s", archPrompt)
	}
}

// 架构师兜底判定方向错误且仍有重设额度 → 无损重设进入 attempt 2 并通过
func TestArchEscalation_RedesignDecisionStartsNewAttempt(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	h := &archEscalationHarness{}
	h.onArch = func(n int32, prompt string) map[string]any {
		return map[string]any{"decision": "redesign", "diagnosis": "wrong approach", "guidance": "", "redesign_plan": "NEW-PLAN: rewrite a.txt"}
	}
	h.onReview = func(n int32, prompt string) map[string]any {
		if strings.Contains(prompt, "Attempt 2") {
			return approveDoc(prompt)
		}
		return requestChangesDoc(prompt)
	}
	s := newTestWorkflowServer(t, rcRoot, h.factory())
	preset := archTestPreset(1, 2)
	preset.MaxRollbacks = 1
	taskID := startArchEscalationTask(t, s, preset)

	c := waitUnitStatus(t, s, taskID, 20*time.Second, wfTaskAwaitingMerge, wfUnitWaitingHuman, wfUnitRunnerError)
	if c.Status != wfTaskAwaitingMerge {
		u := c.findUnit("u1")
		t.Fatalf("expected task to finish, got task=%s unit=%s reason=%s", c.Status, u.Status, u.WaitingReason)
	}
	u := c.findUnit("u1")
	if u.Attempt != 2 || u.RollbackCount != 1 || len(u.SupersededAttempt) != 1 || u.ArchInterventions != 1 {
		t.Fatalf("expected redesign into attempt 2, got attempt=%d rollbacks=%d superseded=%d arch=%d", u.Attempt, u.RollbackCount, len(u.SupersededAttempt), u.ArchInterventions)
	}
	if !strings.Contains(u.SupersededAttempt[0].RedesignPlan, "NEW-PLAN") {
		t.Fatalf("superseded attempt should keep the architect's plan: %q", u.SupersededAttempt[0].RedesignPlan)
	}
}

// 重设次数为 0 时，架构师即使选 redesign 也降级为在当前分支按方案继续修复
func TestArchEscalation_RedesignWithoutRollbackBudgetDegradesToFix(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	h := &archEscalationHarness{}
	h.onArch = func(n int32, prompt string) map[string]any {
		if !strings.Contains(prompt, "剩余可用重设次数：0（已用完") {
			t.Errorf("architect prompt must say no rollbacks remain")
		}
		return map[string]any{"decision": "redesign", "diagnosis": "wrong approach", "guidance": "", "redesign_plan": "INPLACE-PLAN"}
	}
	h.onReview = func(n int32, prompt string) map[string]any {
		if strings.Contains(prompt, "INPLACE-PLAN") {
			return approveDoc(prompt)
		}
		return requestChangesDoc(prompt)
	}
	s := newTestWorkflowServer(t, rcRoot, h.factory())
	preset := archTestPreset(1, 1)
	preset.MaxRollbacks = 0
	taskID := startArchEscalationTask(t, s, preset)

	c := waitUnitStatus(t, s, taskID, 20*time.Second, wfTaskAwaitingMerge, wfUnitWaitingHuman, wfUnitRunnerError)
	u := c.findUnit("u1")
	if c.Status != wfTaskAwaitingMerge || u.Attempt != 1 {
		t.Fatalf("expected in-place fix to finish on attempt 1, got task=%s attempt=%d unit=%s reason=%s", c.Status, u.Attempt, u.Status, u.WaitingReason)
	}
	h.mu.Lock()
	lastDev := h.devPrompts[len(h.devPrompts)-1]
	h.mu.Unlock()
	if !strings.Contains(lastDev, "INPLACE-PLAN") {
		t.Fatalf("developer should get the redesign plan as in-place guidance:\n%s", lastDev)
	}
}

// 审查员提议重设且架构师仲裁确认，但重设次数已用完 → 不转人工，由架构师兜底在当前分支按重设方向指导继续修复
func TestArchEscalation_ArbitratedRedesignWithoutRollbackBudget(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	h := &archEscalationHarness{}
	h.onArch = func(n int32, prompt string) map[string]any {
		return map[string]any{"decision": "continue_fix", "diagnosis": "apply arb plan in place", "guidance": "INPLACE-ARB-GUIDE", "redesign_plan": ""}
	}
	h.onReview = func(n int32, prompt string) map[string]any {
		if strings.Contains(prompt, "INPLACE-ARB-GUIDE") {
			return approveDoc(prompt)
		}
		return map[string]any{
			"verdict": "rollback_and_redesign", "scope_note": "off track", "redesign_plan": "start over",
			"issue_resolutions": []any{},
			"issues":            []map[string]any{{"severity": "P0", "file": "a.txt", "line": 1, "title": "wrong approach", "evidence": "bad", "fix_hint": "redesign"}},
		}
	}
	s := newTestWorkflowServer(t, rcRoot, h.factory())
	preset := archTestPreset(3, 1)
	preset.MaxRollbacks = 0
	taskID := startArchEscalationTask(t, s, preset)

	c := waitUnitStatus(t, s, taskID, 20*time.Second, wfTaskAwaitingMerge, wfUnitWaitingHuman, wfUnitRunnerError)
	u := c.findUnit("u1")
	if c.Status != wfTaskAwaitingMerge || u.Attempt != 1 || u.ArchInterventions != 1 {
		t.Fatalf("expected in-place guided fix on attempt 1, got task=%s attempt=%d arch=%d unit=%s reason=%s", c.Status, u.Attempt, u.ArchInterventions, u.Status, u.WaitingReason)
	}
	h.mu.Lock()
	archPrompt := h.archPrompts[0]
	lastDev := h.devPrompts[len(h.devPrompts)-1]
	h.mu.Unlock()
	if !strings.Contains(archPrompt, "已达最大无损重设次数 (0)") || !strings.Contains(archPrompt, "ARB-PLAN") {
		t.Fatalf("architect prompt must carry the arbitrated plan and trigger:\n%s", archPrompt)
	}
	if !strings.Contains(lastDev, "INPLACE-ARB-GUIDE") {
		t.Fatalf("developer should receive in-place guidance:\n%s", lastDev)
	}
}

func TestArchEscalation_ConfigAndOscillationReset(t *testing.T) {
	// 未配置（旧预设 / 旧任务）按默认启用；显式 0 关闭；超上限截断
	var cfg WorkflowPresetConfig
	if cfg.archInterventionLimit() != wfDefaultArchInterventions {
		t.Fatalf("nil should default to %d", wfDefaultArchInterventions)
	}
	zero, big := 0, 99
	cfg.MaxArchInterventions = &zero
	if cfg.archInterventionLimit() != 0 {
		t.Fatal("explicit 0 must disable")
	}
	cfg.MaxArchInterventions = &big
	if cfg.archInterventionLimit() != wfMaxArchInterventions {
		t.Fatal("must clamp to max")
	}
	var legacy WorkflowPresetConfig
	if err := json.Unmarshal([]byte(`{"maxFixRounds":3}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if err := legacy.normalize(); err != nil {
		t.Fatal(err)
	}
	if legacy.MaxArchInterventions == nil || *legacy.MaxArchInterventions != wfDefaultArchInterventions {
		t.Fatalf("legacy preset should normalize to default, got %v", legacy.MaxArchInterventions)
	}
	cl := legacy.clone()
	*cl.MaxArchInterventions = 7
	if *legacy.MaxArchInterventions != wfDefaultArchInterventions {
		t.Fatal("clone must deep copy MaxArchInterventions")
	}

	rd := func(round, total int, guide string) *WorkflowRound {
		return &WorkflowRound{Round: round, Attempt: 1, Verdict: "request_changes", P1Count: total, ArchGuidance: guide}
	}
	if !isOscillating([]*WorkflowRound{rd(1, 2, ""), rd(2, 2, ""), rd(3, 2, "")}, 1) {
		t.Fatal("three flat rounds should oscillate")
	}
	// 介入当轮及之前不计入新一段
	if isOscillating([]*WorkflowRound{rd(1, 2, ""), rd(2, 2, ""), rd(3, 2, "guide"), rd(4, 2, ""), rd(5, 2, "")}, 1) {
		t.Fatal("rounds before architect guidance must not count toward oscillation")
	}
	if !isOscillating([]*WorkflowRound{rd(1, 2, ""), rd(2, 2, "guide"), rd(3, 2, ""), rd(4, 2, ""), rd(5, 2, "")}, 1) {
		t.Fatal("three flat rounds after guidance should oscillate again")
	}

	// 审查员只看到当前 attempt 的架构师裁定
	u := &WorkflowUnit{ID: "u1", Title: "U1", Attempt: 2, Rounds: []*WorkflowRound{
		{Round: 1, Attempt: 1, ArchGuidance: "OLD-ATTEMPT-GUIDE"},
		{Round: 1, Attempt: 2},
	}}
	task := &WorkflowTask{Project: "demo"}
	if p := buildReviewerPrompt(task, u, 2, "", "", "", ""); strings.Contains(p, "OLD-ATTEMPT-GUIDE") || strings.Contains(p, "架构师兜底介入裁定") {
		t.Fatal("guidance from superseded attempt must not leak into reviewer prompt")
	}
	u.Rounds[1].ArchGuidance = "CUR-GUIDE"
	if p := buildReviewerPrompt(task, u, 2, "", "", "", ""); !strings.Contains(p, "CUR-GUIDE") {
		t.Fatal("reviewer prompt must include current attempt guidance")
	}
}

func redesignProposalDoc(prompt string) map[string]any {
	d := requestChangesDoc(prompt)
	d["verdict"] = "rollback_and_redesign"
	d["redesign_plan"] = "REV-PLAN: rebuild a.txt from scratch"
	return d
}

// 架构师仲裁瞬时失败一次 → 自动重试拿到裁定，不转人工
func TestArchEscalation_ArbitrationRetriesOnce(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	h := &archEscalationHarness{}
	h.onReview = func(n int32, prompt string) map[string]any {
		if n == 1 {
			return redesignProposalDoc(prompt)
		}
		return approveDoc(prompt)
	}
	h.onArbitrate = func(n int32, prompt string) (map[string]any, error) {
		if n == 1 {
			return nil, fmt.Errorf("claude 审查超时：15 分钟内未完成已终止 (signal: killed)")
		}
		return map[string]any{"decision": "fix_locally", "reason": "local fix is enough", "redesign_plan": ""}, nil
	}
	s := newTestWorkflowServer(t, rcRoot, h.factory())
	taskID := startArchEscalationTask(t, s, archTestPreset(5, 3))

	c := waitUnitStatus(t, s, taskID, 15*time.Second, wfTaskAwaitingMerge, wfUnitWaitingHuman, wfUnitRunnerError)
	if c.Status != wfTaskAwaitingMerge {
		b, _ := json.MarshalIndent(c.findUnit("u1"), "", "  ")
		t.Fatalf("expected task to finish after arbitration retry, got task=%s\n%s", c.Status, string(b))
	}
	if got := h.arbCalls.Load(); got != 2 {
		t.Fatalf("expected arbitration to be retried exactly once, calls=%d", got)
	}
	if u := c.findUnit("u1"); u.Attempt != 1 || u.RollbackCount != 0 {
		t.Fatalf("fix_locally must not start a new attempt, attempt=%d rollbacks=%d", u.Attempt, u.RollbackCount)
	}
}

// 仲裁重试后仍失败、但仍有 P1：不判通过、不重设，按审查意见继续修复（重设建议附在反馈里）
func TestArchEscalation_ArbitrationFailureWithBlockersKeepsFixing(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	h := &archEscalationHarness{}
	h.onReview = func(n int32, prompt string) map[string]any {
		if n == 1 {
			return redesignProposalDoc(prompt)
		}
		return approveDoc(prompt)
	}
	h.onArbitrate = func(n int32, prompt string) (map[string]any, error) {
		return nil, fmt.Errorf("claude 审查超时：15 分钟内未完成已终止 (signal: killed)")
	}
	s := newTestWorkflowServer(t, rcRoot, h.factory())
	taskID := startArchEscalationTask(t, s, archTestPreset(5, 3))

	c := waitUnitStatus(t, s, taskID, 15*time.Second, wfTaskAwaitingMerge, wfUnitWaitingHuman, wfUnitRunnerError)
	if c.Status != wfTaskAwaitingMerge {
		b, _ := json.MarshalIndent(c.findUnit("u1"), "", "  ")
		t.Fatalf("expected unit to keep fixing after arbitration failure, got task=%s\n%s", c.Status, string(b))
	}
	if got := h.arbCalls.Load(); got != 2 {
		t.Fatalf("expected 2 arbitration attempts, calls=%d", got)
	}
	u := c.findUnit("u1")
	if u.Attempt != 1 || u.RollbackCount != 0 {
		t.Fatalf("failed arbitration must not trigger redesign, attempt=%d rollbacks=%d", u.Attempt, u.RollbackCount)
	}
	if h.devCalls.Load() != 2 {
		t.Fatalf("expected one fix turn after round 1, dev turns=%d", h.devCalls.Load())
	}
	h.mu.Lock()
	fixPrompt := h.devPrompts[1]
	h.mu.Unlock()
	for _, want := range []string{"a.txt wrong", "架构师仲裁未完成", "REV-PLAN", "15 分钟内未完成"} {
		if !strings.Contains(fixPrompt, want) {
			t.Fatalf("fix prompt should contain %q:\n%s", want, fixPrompt)
		}
	}
	if u.Rounds[0].Verdict != "request_changes" {
		t.Fatalf("round 1 should be recorded as request_changes, got %q", u.Rounds[0].Verdict)
	}
}

func TestHeadlessRunErr_DistinguishesTimeout(t *testing.T) {
	parent := context.Background()
	rctx, cancel := context.WithTimeout(parent, time.Nanosecond)
	defer cancel()
	<-rctx.Done()
	err := headlessRunErr("claude", parent, rctx, 15*time.Minute, fmt.Errorf("signal: killed"), "Syncing config…")
	if !strings.Contains(err.Error(), "claude 审查超时：15 分钟内未完成已终止") {
		t.Fatalf("timeout should be explicit, got %v", err)
	}
	cancelled, cancelParent := context.WithCancel(parent)
	cancelParent()
	rctx2, cancel2 := context.WithTimeout(cancelled, time.Hour)
	defer cancel2()
	err = headlessRunErr("codex", cancelled, rctx2, 15*time.Minute, fmt.Errorf("signal: killed"), "boom")
	if !strings.Contains(err.Error(), "codex 审查失败: signal: killed (boom)") {
		t.Fatalf("parent cancellation must not be reported as timeout, got %v", err)
	}
}
