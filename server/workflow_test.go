package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// mockStreamSession 用于全流程编排引擎的确定性测试
type mockStreamSession struct {
	sid     string
	workDir string
	onTurn  func(ctx context.Context, text string) (StreamTurnResult, error)
	closed  atomic.Bool
}

func (m *mockStreamSession) SendTurn(ctx context.Context, text string) (StreamTurnResult, error) {
	if m.onTurn != nil {
		return m.onTurn(ctx, text)
	}
	return StreamTurnResult{SessionID: m.sid, Text: "ok"}, nil
}
func (m *mockStreamSession) Interrupt() error  { return nil }
func (m *mockStreamSession) Close() error      { m.closed.Store(true); return nil }
func (m *mockStreamSession) SessionID() string { return m.sid }
func (m *mockStreamSession) Alive() bool       { return !m.closed.Load() }
func (m *mockStreamSession) WorkDir() string   { return m.workDir }

func extractPromptToken(text, prefix, suffix string) string {
	idx := strings.Index(text, prefix)
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(prefix):]
	end := strings.Index(rest, suffix)
	if end < 0 {
		return ""
	}
	return rest[:end]
}

func mockApproveHeadlessJSON(opts HeadlessReviewOpts) HeadlessReviewOutput {
	if opts.Schema == wfPMReviewSchemaJSON || strings.Contains(opts.Prompt, "产品需求复审") {
		b, _ := json.Marshal(map[string]any{
			"verdict":         "approve",
			"summary":         "需求复审通过，全部冻结需求均已实现",
			"gap_resolutions": []any{},
			"gaps":            []any{},
			"fix_brief":       "",
			"fix_acceptance":  []string{},
			"replan_brief":    "",
		})
		return HeadlessReviewOutput{RawLog: "pm review ok", StructuredOutput: b}
	}
	if strings.Contains(opts.Prompt, "终验合入") {
		b, _ := json.Marshal(map[string]any{
			"verdict":  "approve",
			"summary":  "终验通过，全部验收标准已满足",
			"blockers": []string{},
		})
		return HeadlessReviewOutput{RawLog: "accept ok", StructuredOutput: b}
	}
	b, _ := json.Marshal(map[string]any{
		"verdict":           "approve",
		"scope_note":        "合理",
		"redesign_plan":     "",
		"issue_resolutions": []any{},
		"issues":            []any{},
	})
	return HeadlessReviewOutput{RawLog: "ok", StructuredOutput: b}
}

type mockRunnerFactory struct {
	mu           sync.Mutex
	onStart      func(ctx context.Context, opts StreamStartOpts) (StreamSession, error)
	onHeadless   func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error)
	activeCount  atomic.Int32
	peakActive   atomic.Int32
	headlessRuns atomic.Int32
}

func (m *mockRunnerFactory) StartStream(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
	if m.onStart != nil {
		return m.onStart(ctx, opts)
	}
	return &mockStreamSession{sid: "mock-" + randHexStr(6), workDir: opts.WorkDir}, nil
}

func (m *mockRunnerFactory) RunHeadlessJSON(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	m.headlessRuns.Add(1)
	if m.onHeadless != nil {
		return m.onHeadless(ctx, opts)
	}
	return mockApproveHeadlessJSON(opts), nil
}

func initTempWorkflowRepo(t *testing.T) (rcRoot, projDir string) {
	t.Helper()
	rcRoot = t.TempDir()
	projDir = filepath.Join(rcRoot, "demo-app")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := wfGitCmd(ctx, projDir, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := wfGitCmd(ctx, projDir, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := wfGitCmd(ctx, projDir, "-c", "user.name=test", "-c", "user.email=test@local", "commit", "-m", "initial"); err != nil {
		t.Fatal(err)
	}
	return rcRoot, projDir
}

func newTestWorkflowServer(t *testing.T, rcRoot string, factory wfRunnerFactory) *Server {
	t.Helper()
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	cfg := &Config{
		Listen:   "127.0.0.1:0",
		Password: "secret",
		Secret:   "test-secret-key",
		Root:     rcRoot,
		Projects: []string{"demo-app"},
	}
	s := newServer(cfg)
	if factory != nil {
		s.workflows.factory = factory
	}
	t.Cleanup(func() { s.workflows.shutdown() })
	return s
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timeout waiting for condition")
}

func TestValidatePlanDAG_ArbitraryScaleAndCycles(t *testing.T) {
	// 5 个特性、20 个执行单元（完全不设数量上限）
	plan := &ArchitectPlanDoc{Summary: "large"}
	for f := 1; f <= 5; f++ {
		plan.Features = append(plan.Features, struct {
			ID        string   `json:"id"`
			Title     string   `json:"title"`
			Summary   string   `json:"summary,omitempty"`
			DependsOn []string `json:"dependsOn,omitempty"`
		}{ID: fmt.Sprintf("f%d", f), Title: fmt.Sprintf("Feature %d", f)})
	}
	for i := 1; i <= 20; i++ {
		var deps []string
		if i > 5 {
			deps = []string{fmt.Sprintf("u%d", i-5)}
		}
		plan.Units = append(plan.Units, struct {
			ID             string        `json:"id"`
			FeatureID      string        `json:"featureId"`
			Title          string        `json:"title"`
			Brief          string        `json:"brief"`
			Acceptance     []string      `json:"acceptance,omitempty"`
			HintPaths      []string      `json:"hintPaths,omitempty"`
			DependsOn      []string      `json:"dependsOn,omitempty"`
			SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
		}{
			ID:        fmt.Sprintf("u%d", i),
			FeatureID: fmt.Sprintf("f%d", ((i-1)%5)+1),
			Title:     fmt.Sprintf("Unit %d", i),
			Brief:     "do work",
			DependsOn: deps,
		})
	}
	if err := validatePlanDAG(plan); err != nil {
		t.Fatalf("expected valid 5x20 DAG, got: %v", err)
	}

	// 引入循环依赖：u1 -> u6 -> u1
	plan.Units[0].DependsOn = []string{"u6"}
	if err := validatePlanDAG(plan); err == nil || !strings.Contains(err.Error(), "循环") {
		t.Fatalf("expected cycle error, got: %v", err)
	}
}

func TestAggregateRoundIssues_FreezeP2AndFinalRoundApprove(t *testing.T) {
	r1Reviews := []*WorkflowReview{
		{
			SlotID: "codex", SlotName: "Codex", Status: "done", Verdict: "request_changes",
			Issues: []WorkflowIssue{
				{Severity: "P1", File: "server/a.go", Line: 42, Title: "nil deref", Evidence: "x can be nil"},
				{Severity: "P2", File: "server/a.go", Line: 10, Title: "naming", Evidence: "minor"},
			},
		},
		{
			SlotID: "claude", SlotName: "Claude", Status: "done", Verdict: "request_changes",
			Issues: []WorkflowIssue{
				{Severity: "P1", File: "server/a.go", Line: 44, Title: "nil pointer", Evidence: "same bug"},
			},
		},
	}
	issues1, p0, p1, p2 := aggregateRoundIssues(nil, r1Reviews, 1)
	if p0 != 0 || p1 != 1 || p2 != 1 {
		t.Fatalf("R1 expected 0/1/1 after dedup, got %d/%d/%d (issues=%+v)", p0, p1, p2, issues1)
	}
	if len(issues1[0].Sources) != 2 {
		t.Fatalf("expected merged 2 sources on ISS-001, got %v", issues1[0].Sources)
	}

	// R2: ISS-001 fixed, new P2 added (must be frozen, not blocking!), old P2 frozen
	r2Reviews := []*WorkflowReview{
		{
			SlotID: "codex", SlotName: "Codex", Status: "done", Verdict: "approve",
			IssueResolutions: []IssueResolution{{IssueID: "ISS-001", Status: "fixed"}},
			Issues:           []WorkflowIssue{{Severity: "P2", File: "server/b.go", Line: 5, Title: "style"}},
		},
		{
			SlotID: "claude", SlotName: "Claude", Status: "done", Verdict: "approve",
			IssueResolutions: []IssueResolution{{IssueID: "ISS-001", Status: "fixed"}},
		},
	}
	issues2, p0, p1, p2 := aggregateRoundIssues(issues1, r2Reviews, 2)
	if p0 != 0 || p1 != 0 {
		t.Fatalf("R2 expected 0 P0 / 0 P1 approval, got %d/%d (issues=%+v)", p0, p1, issues2)
	}
	if p2 != 2 {
		t.Fatalf("R2 expected 2 frozen P2s recorded, got %d", p2)
	}
}

func TestWorkflowEndToEnd_MultiUnitParallelAndMergeAndDiffRange(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()

	var revCall atomic.Int32
	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "sess-" + opts.Role + "-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{SessionID: "pm-1", Text: "已确认需求。建议档位：parallel"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						planJSON := fmt.Sprintf(`<wf-plan>
{"nonce":"%s","summary":"2 units","architecture":"# Arch","features":[{"id":"f1","title":"核心功能","summary":"","dependsOn":[]}],"units":[
  {"id":"u1","featureId":"f1","title":"写 file1","brief":"create file1.txt","acceptance":["file1 exists"],"hintPaths":["file1.txt"],"dependsOn":[],"suggestedTests":[]},
  {"id":"u2","featureId":"f1","title":"写 file2","brief":"create file2.txt","acceptance":["file2 exists"],"hintPaths":["file2.txt"],"dependsOn":[],"suggestedTests":[]}
]}
</wf-plan>`, nonce)
						return StreamTurnResult{SessionID: "arch-1", Text: planJSON}, nil
					case wfRoleDeveloper:
						// 在独立 worktree 里写各自的文件 + 写一个 .rc-wf/tmp.txt 验证排除规则生效
						_ = os.MkdirAll(filepath.Join(opts.WorkDir, ".rc-wf"), 0o755)
						_ = os.WriteFile(filepath.Join(opts.WorkDir, ".rc-wf", "scratch.txt"), []byte("internal"), 0o644)
						content := fmt.Sprintf("unit %s done\n", opts.UnitID)
						if err := os.WriteFile(filepath.Join(opts.WorkDir, opts.UnitID+".txt"), []byte(content), 0o644); err != nil {
							return StreamTurnResult{IsError: true, Error: err.Error()}, err
						}
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{SessionID: "dev-" + opts.UnitID, Text: fmt.Sprintf("implemented %s [WF_DONE:%s]", opts.UnitID, tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			revCall.Add(1)
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	preset.MaxConcurrentAgents = 2
	preset.RequirePlanApproval = true

	// 1. 创建任务并等 PM 首轮回复
	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{
		Project:    "demo-app",
		Prompt:     "新增 file1 和 file2",
		RoleConfig: &preset,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		cur, _ := s.workflows.store.get(task.ID)
		return cur.Status == wfTaskAwaitingConfirm
	})

	// 2. 确认需求 → 架构师拆解 → 等待计划审批
	cur, _ := s.workflows.store.get(task.ID)
	if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{
		ExpectedVersion: cur.Version,
		SpecText:        "需要创建 file1.txt 和 file2.txt",
		Tier:            wfTierParallel,
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingPlanApproval && len(c.Units) == 2
	})

	// 3. 批准计划 → 两单元并行开发、审查、反向合并 → 架构师终验 → awaiting_merge
	cur, _ = s.workflows.store.get(task.ID)
	if _, err := s.workflows.approvePlan(ctx, task.ID, ApprovePlanReq{
		ExpectedVersion: cur.Version,
		PlanDigest:      cur.PlanDigest,
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c, _ := s.workflows.store.get(task.ID)
		if c.Status == wfTaskAwaitingMerge {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if c, _ := s.workflows.store.get(task.ID); c.Status != wfTaskAwaitingMerge {
		b, _ := json.MarshalIndent(c, "", "  ")
		t.Fatalf("did not reach awaiting_merge: status=%s err=%s\n%s", c.Status, c.LastError, string(b))
	}

	// 确认 .rc-wf 没有被误提交到集成分支
	cur, _ = s.workflows.store.get(task.ID)
	lsTree, err := wfGitCmd(ctx, projDir, "ls-tree", "-r", "--name-only", cur.IntegrationSHA)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(lsTree, ".rc-wf") {
		t.Fatalf(".rc-wf leaked into integration commit:\n%s", lsTree)
	}
	if !strings.Contains(lsTree, "u1.txt") || !strings.Contains(lsTree, "u2.txt") {
		t.Fatalf("expected u1.txt and u2.txt in integration branch, got:\n%s", lsTree)
	}

	// 验证扩展的 /api/diff?base=&head= 能查到已提交范围的改动
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", fmt.Sprintf("/api/diff?project=demo-app&base=%s&head=%s", cur.BaseSHA, cur.IntegrationSHA), nil)
	s.handleDiff(rec, req)
	if rec.Code != 200 {
		t.Fatalf("commit range diff failed: %d %s", rec.Code, rec.Body.String())
	}
	var ds diffSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &ds); err != nil {
		t.Fatal(err)
	}
	if len(ds.Files) != 2 {
		t.Fatalf("expected 2 files in base..integration diff, got %d: %+v", len(ds.Files), ds.Files)
	}

	// 4. 人工合入主线并清理工作流命名空间
	merged, err := s.workflows.mergeMain(ctx, task.ID, MergeMainReq{
		ExpectedVersion: cur.Version,
		ExpectedBaseSHA: cur.BaseSHA,
		Cleanup:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if merged.Status != wfTaskCompleted {
		t.Fatalf("expected completed, got %s", merged.Status)
	}
	if _, err := os.Stat(filepath.Join(projDir, "u1.txt")); err != nil {
		t.Fatalf("u1.txt missing on main after merge: %v", err)
	}
	if _, err := os.Stat(filepath.Join(projDir, "u2.txt")); err != nil {
		t.Fatalf("u2.txt missing on main after merge: %v", err)
	}
}

func TestWorkflowReviewerErrorNeverApproves_AndNonDestructiveRedesign(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	ctx := context.Background()

	var attemptSeen atomic.Int32
	var reviewMode atomic.Int32 // 0=timeout/error, 1=redesign, 2=approve
	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{Text: "spec ok"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"write a.txt","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					case wfRoleDeveloper:
						n := attemptSeen.Add(1)
						_ = os.WriteFile(filepath.Join(opts.WorkDir, "a.txt"), []byte(fmt.Sprintf("v%d\n", n)), 0o644)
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
			// 架构师仲裁调用
			if strings.Contains(opts.Prompt, "方向偏离/建议撤回重设") {
				b, _ := json.Marshal(map[string]any{"decision": "confirm_redesign", "reason": "off-track", "redesign_plan": "rewrite cleanly"})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			mode := reviewMode.Load()
			if mode == 0 {
				// 模拟一个审查员超时失败
				if opts.Endpoint.Agent == agentCodex {
					return HeadlessReviewOutput{}, errors.New("reviewer timeout")
				}
				return mockApproveHeadlessJSON(opts), nil
			}
			if mode == 1 {
				reviewMode.Store(2)
				b, _ := json.Marshal(map[string]any{
					"verdict": "rollback_and_redesign", "scope_note": "off track", "redesign_plan": "use clean design",
					"issue_resolutions": []any{},
					"issues":            []map[string]any{{"severity": "P0", "file": "a.txt", "line": 1, "title": "wrong approach", "evidence": "v1 bad", "fix_hint": "redesign"}},
				})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	preset.MaxRollbacks = 1

	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "test", RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingConfirm
	})
	cur, _ := s.workflows.store.get(task.ID)
	_, err = s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "spec"})
	if err != nil {
		t.Fatal(err)
	}

	// 场景 A：codex 审查超时 → 单元进入 runner_error，绝对不会误判通过
	waitUntil(t, 8*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		u := c.findUnit("u1")
		return u != nil && u.Status == wfUnitRunnerError
	})

	// 场景 B：切到 redesign 模式后重试 → 直接对原候选重审（不重跑程序员编码！）→ 架构师确认重设 → 无损保留 attempt 1，新建 attempt 2 并通过
	curBeforeRetry, _ := s.workflows.store.get(task.ID)
	candBeforeRetry := curBeforeRetry.findUnit("u1").CandidateSHA
	if attemptSeen.Load() != 1 {
		t.Fatalf("expected 1 dev coding call before retry, got %d", attemptSeen.Load())
	}
	reviewMode.Store(1)
	if _, _, err := s.workflows.unitAction(ctx, task.ID, "u1", UnitActionReq{Action: "retry"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c, _ := s.workflows.store.get(task.ID)
		if c.Status == wfTaskAwaitingMerge {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if c, _ := s.workflows.store.get(task.ID); c.Status != wfTaskAwaitingMerge {
		b, _ := json.MarshalIndent(c, "", "  ")
		t.Fatalf("did not reach awaiting_merge: status=%s err=%s\n%s", c.Status, c.LastError, string(b))
	}
	// 总计编码次数应为 2（attempt 1 编码 1 次 + 重试审查不重编码 + attempt 2 编码 1 次），而不是 3！
	if attemptSeen.Load() != 2 {
		t.Fatalf("reviewer timeout retry must NOT re-run developer coding; expected total dev calls=2, got %d", attemptSeen.Load())
	}
	cur, _ = s.workflows.store.get(task.ID)
	u1 := cur.findUnit("u1")
	if u1.Attempt != 2 || len(u1.SupersededAttempt) != 1 || u1.SupersededAttempt[0].HeadSHA != candBeforeRetry {
		t.Fatalf("expected non-destructive attempt 2 with 1 preserved superseded attempt (%s), got attempt=%d superseded=%+v", candBeforeRetry, u1.Attempt, u1.SupersededAttempt)
	}
	if !isDir(u1.SupersededAttempt[0].WorktreePath) {
		t.Fatalf("expected superseded worktree preserved on disk: %s", u1.SupersededAttempt[0].WorktreePath)
	}
}

func TestWorkflowSetupEnvBlocked_DoesNotConsumeFixRounds(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	ctx := context.Background()

	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					if opts.Role == wfRolePM {
						return StreamTurnResult{Text: "spec"}, nil
					}
					nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
					return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"do","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
				},
			}, nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	preset.SetupSteps = []CommandStep{{Name: "missing-env", Argv: []string{"sh", "-c", "exit 42"}}}

	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "env test", RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingConfirm
	})
	cur, _ := s.workflows.store.get(task.ID)
	_, _ = s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "spec"})

	waitUntil(t, 8*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		u := c.findUnit("u1")
		return u != nil && u.Status == wfUnitEnvironmentBlocked
	})
	cur, _ = s.workflows.store.get(task.ID)
	if u := cur.findUnit("u1"); u.FixCount != 0 || u.CurrentRound != 0 {
		t.Fatalf("environment_blocked must not consume fix rounds, got fix=%d round=%d", u.FixCount, u.CurrentRound)
	}
}

func TestWorkflowWebSocket_BypassGzipAndImmediateSnapshot(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	s := newTestWorkflowServer(t, rcRoot, &mockRunnerFactory{})

	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	// 先登录拿 cookie
	loginBody, _ := json.Marshal(map[string]string{"password": "secret"})
	resp, err := http.Post(ts.URL+"/api/login", "application/json", bytes.NewReader(loginBody))
	if err != nil {
		t.Fatalf("login failed: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("login unexpected status: %d", resp.StatusCode)
	}
	cookies := resp.Cookies()
	resp.Body.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{}
	for _, c := range cookies {
		hdr.Add("Cookie", c.Name+"="+c.Value)
	}
	hdr.Set("Origin", ts.URL)
	hdr.Set("Accept-Encoding", "gzip") // 显式携带 gzip，验证 WebSocket 不被 gzipAPI 阻塞
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/workflows"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer conn.CloseNow()

	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("ws snapshot read failed: %v", err)
	}
	var ev WorkflowEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Kind != "snapshot" {
		t.Fatalf("expected snapshot first frame, got %s", ev.Kind)
	}
}

func TestWorkflowConcurrencyCap_SixUnitsMaxTwoActive(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	ctx := context.Background()

	var curActive atomic.Int32
	var peakActive atomic.Int32

	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{Text: "spec ok"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"6u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]},{"id":"f2","title":"F2","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"u1","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]},{"id":"u2","featureId":"f1","title":"U2","brief":"u2","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]},{"id":"u3","featureId":"f1","title":"U3","brief":"u3","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]},{"id":"u4","featureId":"f2","title":"U4","brief":"u4","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]},{"id":"u5","featureId":"f2","title":"U5","brief":"u5","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]},{"id":"u6","featureId":"f2","title":"U6","brief":"u6","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					case wfRoleDeveloper:
						n := curActive.Add(1)
						for {
							old := peakActive.Load()
							if n <= old || peakActive.CompareAndSwap(old, n) {
								break
							}
						}
						time.Sleep(60 * time.Millisecond)
						base := filepath.Base(opts.WorkDir)
						_ = os.WriteFile(filepath.Join(opts.WorkDir, base+".txt"), []byte("ok\n"), 0o644)
						curActive.Add(-1)
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("done [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	preset.MaxConcurrentAgents = 2
	preset.Reviewers = []ReviewerSlot{{ID: "r1", Name: "R1", Enabled: true, Role: RoleEndpoint{Agent: agentCodex}}}

	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "6 parallel", RoleConfig: &preset})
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
	waitUntil(t, 15*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingMerge
	})
	if peak := peakActive.Load(); peak > 2 {
		t.Fatalf("MaxConcurrentAgents=2 violated: peak concurrent developers = %d", peak)
	}
}

func TestWorkflowRecoverOnStart_InterruptedRunsBecomeResumable(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	s := newTestWorkflowServer(t, rcRoot, &mockRunnerFactory{})

	// 模拟服务崩溃重启前的持久化状态：task 正在 executing，u1 正在 coding
	task := &WorkflowTask{
		ID:          "wf-recover-1",
		ShortID:     "recov1",
		Version:     3,
		Project:     "demo-app",
		ProjectPath: projDir,
		Title:       "Crash recovery test",
		Status:      wfTaskExecuting,
		RoleConfig:  defaultWorkflowPreset(),
		Units: []*WorkflowUnit{
			{ID: "u1", FeatureID: "f1", Seq: 1, Title: "U1", Status: wfUnitCoding, ActiveActor: wfRoleDeveloper, ActiveRunID: "run-dead"},
			{ID: "u2", FeatureID: "f1", Seq: 2, Title: "U2", Status: wfUnitDone},
			{ID: "u3", FeatureID: "f1", Seq: 3, Title: "U3", Status: wfUnitReviewing, ActiveActor: "reviewer", CandidateSHA: "abc123"},
		},
		Runs: []*WorkflowRun{
			{ID: "run-dead", TaskID: "wf-recover-1", UnitID: "u1", Role: wfRoleDeveloper, State: wfRunRunning},
		},
		Messages: map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(task); err != nil {
		t.Fatal(err)
	}

	s.workflows.recoverOnStart()

	got, ok := s.workflows.store.get(task.ID)
	if !ok {
		t.Fatal("recovered task missing from store")
	}
	u1 := got.findUnit("u1")
	if u1 == nil || u1.Status != wfUnitWaitingHuman || u1.ActiveRunID != "" {
		t.Fatalf("expected interrupted coding unit to recover as waiting_human with cleared ActiveRunID, got %+v", u1)
	}
	if got.Runs[0].State != wfRunInterrupted {
		t.Fatalf("expected orphaned run marked interrupted, got %s", got.Runs[0].State)
	}
	if u1.FailedPhase != "" {
		t.Fatalf("interrupted coding unit must not be marked as review failure, got %q", u1.FailedPhase)
	}
	// 审查中被打断：重试应直接重跑审查（retryReviewOnly 依赖 FailedPhase=reviewing）
	if u3 := got.findUnit("u3"); u3 == nil || u3.Status != wfUnitWaitingHuman || u3.FailedPhase != "reviewing" {
		t.Fatalf("expected interrupted reviewing unit to recover with FailedPhase=reviewing, got %+v", u3)
	}
}

func TestWorkflowRound1Hardening_GatesCandidateHoldAndSlots(t *testing.T) {
	// 1. validatePlanDAG 严格拦截路径穿越、保留名与大小写碰撞
	badPlans := []*ArchitectPlanDoc{
		{Units: []struct {
			ID             string        `json:"id"`
			FeatureID      string        `json:"featureId"`
			Title          string        `json:"title"`
			Brief          string        `json:"brief"`
			Acceptance     []string      `json:"acceptance,omitempty"`
			HintPaths      []string      `json:"hintPaths,omitempty"`
			DependsOn      []string      `json:"dependsOn,omitempty"`
			SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
		}{{ID: "../../evil", FeatureID: "f1", Title: "x", Brief: "x"}}},
		{Units: []struct {
			ID             string        `json:"id"`
			FeatureID      string        `json:"featureId"`
			Title          string        `json:"title"`
			Brief          string        `json:"brief"`
			Acceptance     []string      `json:"acceptance,omitempty"`
			HintPaths      []string      `json:"hintPaths,omitempty"`
			DependsOn      []string      `json:"dependsOn,omitempty"`
			SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
		}{{ID: "pm", FeatureID: "f1", Title: "x", Brief: "x"}}},
		{Units: []struct {
			ID             string        `json:"id"`
			FeatureID      string        `json:"featureId"`
			Title          string        `json:"title"`
			Brief          string        `json:"brief"`
			Acceptance     []string      `json:"acceptance,omitempty"`
			HintPaths      []string      `json:"hintPaths,omitempty"`
			DependsOn      []string      `json:"dependsOn,omitempty"`
			SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
		}{
			{ID: "API", FeatureID: "f1", Title: "a", Brief: "a"},
			{ID: "api", FeatureID: "f1", Title: "b", Brief: "b"},
		}},
	}
	for i, bp := range badPlans {
		if err := validatePlanDAG(bp); err == nil {
			t.Fatalf("badPlan #%d expected validation error, got nil", i)
		}
	}

	// 2. wfSlotPool 取消竞态不会丢失唤醒或死锁
	pool := newWfSlotPool()
	if err := pool.acquire(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	wait2Done := make(chan error, 1)
	go func() { _ = pool.acquire(ctx1, 1) }()
	go func() { wait2Done <- pool.acquire(context.Background(), 1) }()
	time.Sleep(30 * time.Millisecond)
	cancel1()
	pool.release()
	select {
	case err := <-wait2Done:
		if err != nil {
			t.Fatalf("waiter 2 failed: %v", err)
		}
		pool.release()
	case <-time.After(2 * time.Second):
		t.Fatal("wfSlotPool waiter 2 deadlocked after waiter 1 cancel")
	}

	// 3. 完整端到端验证：
	//   - awaiting_plan_approval 暂停+恢复不绕过审批门
	//   - 流式消息不推高任务 Version（问答后审批 CAS 不冲突）
	//   - 架构师终验 verdict="hold" 阻断合入主线
	//   - 主线前进后合入需要确认最新 CurrentBaseSHA，合并清理后历史 commit-range Diff 仍可用
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()
	var acceptHold atomic.Bool
	acceptHold.Store(true)
	var deltaPlanSeq atomic.Int32

	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{Text: "spec ready"}, nil
					case wfRoleArchitect:
						if !strings.Contains(text, "<wf-plan>") {
							return StreamTurnResult{Text: "架构问答回复：方案安全可行。"}, nil
						}
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"write h.txt","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					case wfRoleDeveloper:
						fname := "h.txt"
						if opts.UnitID != "" && opts.UnitID != "u1" {
							fname = opts.UnitID + ".txt"
						}
						_ = os.WriteFile(filepath.Join(opts.WorkDir, fname), []byte("hello "+opts.UnitID+"\n"), 0o644)
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("ok [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfDeltaPlanSchemaJSON {
				n := deltaPlanSeq.Add(1)
				b, _ := json.Marshal(map[string]any{
					"summary":            fmt.Sprintf("终验阻断自动补差第 %d 轮", n),
					"architecture_delta": "",
					"features":           []map[string]any{},
					"units": []map[string]any{{
						"id":              fmt.Sprintf("holdfix%d-u1", n),
						"featureId":       fmt.Sprintf("gap-r%d", n),
						"title":           fmt.Sprintf("补齐终验文档 #%d", n),
						"brief":           "补充文档更新",
						"acceptance":      []string{"更新文档"},
						"hintPaths":       []string{},
						"dependsOn":       []string{},
						"suggestedTests":  []any{},
					}},
				})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			if strings.Contains(opts.Prompt, "终验合入") {
				if acceptHold.Load() {
					b, _ := json.Marshal(map[string]any{
						"verdict":  "hold",
						"summary":  "存在集成缺口，暂缓合入",
						"blockers": []string{"缺少文档更新"},
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				}
				return mockApproveHeadlessJSON(opts), nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = true
	preset.Reviewers = []ReviewerSlot{{ID: "r1", Name: "R1", Enabled: true, Role: RoleEndpoint{Agent: agentCodex}}}

	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "hardening", RoleConfig: &preset})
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
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingPlanApproval
	})

	// 暂停 + 恢复必须回到 awaiting_plan_approval，绝不跳进 executing！
	if _, err := s.workflows.controlTask(task.ID, "pause"); err != nil {
		t.Fatal(err)
	}
	resumed, err := s.workflows.controlTask(task.ID, "resume")
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Status != wfTaskAwaitingPlanApproval {
		t.Fatalf("pause+resume bypassed plan approval gate: got status=%s", resumed.Status)
	}

	// 流式消息不推高 Version：追加消息后，用旧 version 审批计划依然成功
	verBeforeMsg := resumed.Version
	s.workflows.appendMsg(task.ID, "architect", WorkflowMsg{ID: "m-chat", Role: "user", Text: "追问一个问题"})
	s.workflows.appendMsgDelta(task.ID, "architect", "m-chat", " 补充")
	afterMsg, _ := s.workflows.store.get(task.ID)
	if afterMsg.Version != verBeforeMsg {
		t.Fatalf("streaming message unexpectedly bumped task version: %d -> %d", verBeforeMsg, afterMsg.Version)
	}

	// 未创建 worktree 前禁止人工接管（防主工作区写操作）
	if _, _, err := s.workflows.unitAction(ctx, task.ID, "u1", UnitActionReq{Action: "takeover"}); err == nil {
		t.Fatal("expected takeover without worktree to be rejected")
	}

	// 批准计划 → 进入终验，因 acceptHold=true 被拦在 paused(hold)
	if _, err := s.workflows.approvePlan(ctx, task.ID, ApprovePlanReq{ExpectedVersion: verBeforeMsg, PlanDigest: resumed.PlanDigest}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskPaused && c.FinalVerdict == "hold"
	})
	// hold 状态下直接调 mergeMain 必须被拒绝
	cur, _ = s.workflows.store.get(task.ID)
	if _, err := s.workflows.mergeMain(ctx, task.ID, MergeMainReq{ExpectedVersion: cur.Version}); err == nil {
		t.Fatal("expected mergeMain rejected when final verdict is hold")
	}

	// 放行终验后恢复 → 抵达 awaiting_merge
	acceptHold.Store(false)
	if _, err := s.workflows.controlTask(task.ID, "resume"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingMerge && c.FinalVerdict == "approve"
	})

	// 模拟主线分支前进一个无关提交：用旧 baseSha 合入应被拒，传入最新 main HEAD 应成功 --no-ff 合入
	if err := os.WriteFile(filepath.Join(projDir, "OTHER.md"), []byte("main advanced\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = wfGitCmd(ctx, projDir, "add", "OTHER.md")
	_, _ = wfGitCmd(ctx, projDir, "-c", "user.name=test", "-c", "user.email=test@local", "commit", "-m", "main advance")
	liveMainSHA, err := s.workflows.git.headSHA(ctx, projDir)
	if err != nil {
		t.Fatal(err)
	}

	cur, _ = s.workflows.store.get(task.ID)
	if _, err := s.workflows.mergeMain(ctx, task.ID, MergeMainReq{ExpectedVersion: cur.Version, ExpectedBaseSHA: cur.BaseSHA, Cleanup: true}); err == nil {
		t.Fatal("expected mergeMain with stale baseSha to be rejected after main advanced")
	}
	cur, _ = s.workflows.store.get(task.ID)
	merged, err := s.workflows.mergeMain(ctx, task.ID, MergeMainReq{ExpectedVersion: cur.Version, ExpectedBaseSHA: liveMainSHA, Cleanup: true})
	if err != nil {
		t.Fatalf("mergeMain with live baseSha failed: %v", err)
	}
	if merged.Status != wfTaskCompleted || merged.IntegrationWorkDir != "" || merged.Units[0].WorktreePath != "" {
		t.Fatalf("expected completed with cleared worktree paths after cleanup, got status=%s intDir=%q wt=%q", merged.Status, merged.IntegrationWorkDir, merged.Units[0].WorktreePath)
	}

	// 清理后传已删除 cwd + base/head 仍可回退主仓库查看历史提交 Diff
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", fmt.Sprintf("/api/diff?project=demo-app&cwd=%s/nonexistent-wt&base=%s&head=%s", rcRoot, merged.BaseSHA, merged.IntegrationSHA), nil)
	s.handleDiff(rec, req)
	var ds diffSummary
	_ = json.Unmarshal(rec.Body.Bytes(), &ds)
	if ds.NotRepo != "" || len(ds.Files) == 0 {
		t.Fatalf("expected historical commit-range diff to fallback to project repo after cleanup, got notRepo=%q files=%d", ds.NotRepo, len(ds.Files))
	}
}

func TestWorkflowGitGuards_ConflictMarkersAndPostReviewDirtyWorktree(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()
	g := newWfGitManager()

	intBr, baseSHA, err := g.createIntegrationBranch(ctx, projDir, "tguard", func() string {
		s, _ := g.headSHA(ctx, projDir)
		return s
	}())
	if err != nil {
		t.Fatal(err)
	}
	_, wtDir, err := g.createAttemptWorktree(ctx, rcRoot, projDir, "demo-app", "tguard", "u1", 1, 1, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	// 写冲突标记必须被 stageAndCommitWorktree 拒绝
	if err := os.WriteFile(filepath.Join(wtDir, "README.md"), []byte("<<<<<<< HEAD\nfoo\n=======\nbar\n>>>>>>> other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.stageAndCommitWorktree(ctx, wtDir, "bad conflict", false); err == nil {
		t.Fatal("expected stageAndCommitWorktree to reject conflict markers")
	}

	// 正常提交产生候选 SHA，然后模拟测试阶段产生脏改动 → reverseMergeAndAdvance 必须拒绝隐式 git add -A
	if err := os.WriteFile(filepath.Join(wtDir, "README.md"), []byte("# clean change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	candSHA, _, err := g.stageAndCommitWorktree(ctx, wtDir, "clean cand", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "README.md"), []byte("# unreviewed edit after review\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.reverseMergeAndAdvance(ctx, projDir, wtDir, intBr, candSHA, "u1"); err == nil {
		t.Fatal("expected reverseMergeAndAdvance to reject unreviewed dirty changes instead of implicitly committing them")
	}
}

func TestWorkflowSettings_ConcurrentPresetMapAccess(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	s := newTestWorkflowServer(t, rcRoot, nil)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				proj := fmt.Sprintf("proj-%d", (id+j)%3)
				preset := defaultWorkflowPreset()
				preset.MaxConcurrentAgents = 2 + (j % 4)
				if _, err := s.saveWorkflowPreset(proj, preset); err != nil {
					t.Errorf("saveWorkflowPreset failed: %v", err)
					return
				}
				got := s.workflowPreset(proj)
				if len(got.Reviewers) == 0 {
					t.Errorf("expected reviewers in preset")
					return
				}
				// 写入方/读取方修改返回副本不应污染内部存储
				got.Reviewers[0].Name = "mutated"
				_ = s.hasProjectWorkflowPreset(proj)
				if j%5 == 0 {
					if err := s.deleteProjectWorkflowPreset(proj); err != nil {
						t.Errorf("deleteProjectWorkflowPreset failed: %v", err)
						return
					}
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestWorkflowGitGuards_Round2Hardening(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()
	g := newWfGitManager()

	baseSHA, err := g.headSHA(ctx, projDir)
	if err != nil {
		t.Fatal(err)
	}
	intBr, _, err := g.createIntegrationBranch(ctx, projDir, "r2git", baseSHA)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 提前 git add 暂存含冲突标记的文件必须被 stageAndCommitWorktree 拒绝
	_, wt1, err := g.createAttemptWorktree(ctx, rcRoot, projDir, "demo-app", "r2git", "u1", 1, 1, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1, "README.md"), []byte("<<<<<<< HEAD\nleft\n=======\nright\n>>>>>>> other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := wfGitCmd(ctx, wt1, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.stageAndCommitWorktree(ctx, wt1, "staged marker", true); err == nil {
		t.Fatal("expected stageAndCommitWorktree to reject pre-staged conflict markers")
	}
	// 恢复干净并提交，测试审查后新增未跟踪文件必须被 reverseMergeAndAdvance 拒绝
	if err := os.WriteFile(filepath.Join(wt1, "README.md"), []byte("# u1 clean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cand1, _, err := g.stageAndCommitWorktree(ctx, wt1, "u1 clean", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1, "new_untracked.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.reverseMergeAndAdvance(ctx, projDir, wt1, intBr, cand1, "u1"); err == nil {
		t.Fatal("expected reverseMergeAndAdvance to reject untracked file added after review")
	}
	_ = os.Remove(filepath.Join(wt1, "new_untracked.go"))
	// 正常推进 intBr（修改 README.md）
	if _, conflicts, err := g.reverseMergeAndAdvance(ctx, projDir, wt1, intBr, cand1, "u1"); err != nil || len(conflicts) > 0 {
		t.Fatalf("expected clean advance for u1, err=%v conflicts=%v", err, conflicts)
	}

	// 2. modify/delete 冲突（无任何文本冲突标记）：在未显式 git add/rm 前，allowFinishMerge=true 仍必须拒绝提交！
	_, wt2, err := g.createAttemptWorktree(ctx, rcRoot, projDir, "demo-app", "r2git", "u2", 2, 1, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wfGitCmd(ctx, wt2, "rm", "README.md"); err != nil {
		t.Fatal(err)
	}
	cand2, _, err := g.stageAndCommitWorktree(ctx, wt2, "u2 delete readme", false)
	if err != nil {
		t.Fatal(err)
	}
	_, conflicts, err := g.reverseMergeAndAdvance(ctx, projDir, wt2, intBr, cand2, "u2")
	if err != nil || len(conflicts) == 0 {
		t.Fatalf("expected modify/delete merge conflict, got err=%v conflicts=%v", err, conflicts)
	}
	// 存在未合并索引项时，即使 allowFinishMerge=true 也必须拒绝 git add -A 吞并冲突
	if _, _, err := g.stageAndCommitWorktree(ctx, wt2, "swallow conflict", true); err == nil {
		t.Fatal("expected stageAndCommitWorktree to reject unresolved modify/delete unmerged index entry")
	}
	// 显式解决（git add README.md）后再提交合并才允许成功
	if _, err := wfGitCmd(ctx, wt2, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	resolvedSHA, _, err := g.stageAndCommitWorktree(ctx, wt2, "resolved conflict", true)
	if err != nil || resolvedSHA == "" {
		t.Fatalf("expected commit after explicit conflict resolution, got err=%v", err)
	}

	// 3. _integration worktree 复用校验：人工切换分支或存在未提交改动时拒绝静默重置
	intDir, _, err := g.createIntegrationWorktree(ctx, rcRoot, projDir, "demo-app", "r2git", intBr)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(intDir, "manual.txt"), []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.createIntegrationWorktree(ctx, rcRoot, projDir, "demo-app", "r2git", intBr); err == nil {
		t.Fatal("expected createIntegrationWorktree to refuse discarding dirty files")
	}
	_ = os.Remove(filepath.Join(intDir, "manual.txt"))
	if _, err := wfGitCmd(ctx, intDir, "checkout", "-b", "user-temp-branch"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.createIntegrationWorktree(ctx, rcRoot, projDir, "demo-app", "r2git", intBr); err == nil {
		t.Fatal("expected createIntegrationWorktree to refuse resetting switched branch")
	}
}

func TestWorkflowRound2Hardening_PermissionsActionsAndVerdicts(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()

	// 1. AGY 不允许静默把 default 提升成 auto
	if _, err := normalizeWorkflowPermissionMode(agentAgy, "default", false); err == nil {
		t.Fatal("expected AGY default permission mode to be rejected")
	}

	// 2. ReviewResultDoc 校验：缺少 issues / 空 request_changes / 无证据 redesign 均报错
	if err := validateReviewResultDoc(&ReviewResultDoc{Verdict: "approve"}); err == nil {
		t.Fatal("expected missing issues array to fail validation")
	}
	if err := validateReviewResultDoc(&ReviewResultDoc{
		Verdict: "request_changes",
		Issues: make([]struct {
			Severity string `json:"severity"`
			File     string `json:"file"`
			Line     int    `json:"line,omitempty"`
			Title    string `json:"title"`
			Evidence string `json:"evidence"`
			FixHint  string `json:"fix_hint,omitempty"`
		}, 0),
	}); err == nil {
		t.Fatal("expected empty request_changes to fail validation")
	}
	if err := validateReviewResultDoc(&ReviewResultDoc{
		Verdict: "rollback_and_redesign",
		Issues: make([]struct {
			Severity string `json:"severity"`
			File     string `json:"file"`
			Line     int    `json:"line,omitempty"`
			Title    string `json:"title"`
			Evidence string `json:"evidence"`
			FixHint  string `json:"fix_hint,omitempty"`
		}, 0),
	}); err == nil {
		t.Fatal("expected rollback_and_redesign without redesign_plan or P0/P1 to fail validation")
	}

	// 3. validatePlanDAG 清洗缺失 argv 的 suggestedTests，防止前端 .join() 崩溃
	var plan ArchitectPlanDoc
	if err := json.Unmarshal([]byte(`{
		"features":[{"id":"f1","title":"F1"}],
		"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"B1","suggestedTests":[{"name":"broken","argv":null},{"name":"ok","argv":["go","test"]}]}]
	}`), &plan); err != nil {
		t.Fatal(err)
	}
	if err := validatePlanDAG(&plan); err != nil {
		t.Fatalf("validatePlanDAG failed: %v", err)
	}
	if len(plan.Units[0].SuggestedTests) != 1 || len(plan.Units[0].SuggestedTests[0].Argv) != 2 {
		t.Fatalf("expected invalid suggestedTest to be sanitized, got %+v", plan.Units[0].SuggestedTests)
	}

	// 4. 权限审批隔离、force_approve 候选绑定、resume_terminal 禁止 done/awaiting_merge、paused 恢复同步 sibling、terminal 停止、merging 禁 cancel/delete、主线前进禁省略 expectedBaseSha
	s := newTestWorkflowServer(t, rcRoot, nil)
	baseSHA, err := s.workflows.git.headSHA(ctx, projDir)
	if err != nil {
		t.Fatal(err)
	}
	intBr, intSHA, err := s.workflows.git.createIntegrationBranch(ctx, projDir, "r2act", baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	u1Br, u1Wt, err := s.workflows.git.createAttemptWorktree(ctx, rcRoot, projDir, "demo-app", "r2act", "u1", 1, 1, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(u1Wt, "u1.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	u1Cand, _, err := s.workflows.git.stageAndCommitWorktree(ctx, u1Wt, "u1 cand", false)
	if err != nil {
		t.Fatal(err)
	}

	taskA := &WorkflowTask{
		ID:                "wf-r2-a",
		ShortID:           "r2act",
		Title:             "R2 Guard Task",
		Project:           "demo-app",
		ProjectPath:       projDir,
		BaseBranch:        "main",
		BaseSHA:           baseSHA,
		CurrentBaseSHA:    baseSHA,
		IntegrationBranch: intBr,
		IntegrationSHA:    intSHA,
		Status:            wfTaskPaused,
		RoleConfig:        defaultWorkflowPreset(),
		Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1", Status: "running"}},
		Units: []*WorkflowUnit{
			{
				ID:             "u1",
				FeatureID:      "f1",
				Seq:            1,
				Title:          "U1",
				Status:         wfUnitWaitingHuman,
				Attempt:        1,
				Generation:     3,
				BranchName:     u1Br,
				WorktreePath:   u1Wt,
				CandidateSHA:   u1Cand,
				HumanTakeover:  true,
				TerminalChatID: "chat-term-u1",
				FailedPhase:    "reviewing",
			},
			{
				ID:        "u2",
				FeatureID: "f1",
				Seq:       2,
				Title:     "U2",
				Status:    wfUnitPaused,
				Attempt:   1,
			},
		},
		Messages: map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(taskA); err != nil {
		t.Fatal(err)
	}

	// 4a. respondPermission 跨任务拒绝且不删除另一任务的权限
	var resolvedOther atomic.Bool
	s.workflows.mu.Lock()
	s.workflows.perms["perm-other"] = wfPermEntry{
		taskID: "wf-other-task",
		resolve: func(bool, bool, string) {
			resolvedOther.Store(true)
		},
	}
	s.workflows.mu.Unlock()
	if err := s.workflows.respondPermission(taskA.ID, "perm-other", true, false, ""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotExist for cross-task permission, got %v", err)
	}
	if resolvedOther.Load() {
		t.Fatal("cross-task permission must not be resolved")
	}
	if err := s.workflows.respondPermission(taskA.ID, "perm-missing", true, false, ""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotExist for missing permission, got %v", err)
	}

	// 4b. force_approve 校验 ExpectedCandidateSHA & ExpectedGeneration，不匹配必须拒绝
	if _, _, err := s.workflows.unitAction(ctx, taskA.ID, "u1", UnitActionReq{
		Action:               "force_approve",
		ExpectedCandidateSHA: "deadbeef",
		ExpectedGeneration:   3,
	}); err == nil {
		t.Fatal("expected force_approve with stale candidate SHA to be rejected")
	}
	if _, _, err := s.workflows.unitAction(ctx, taskA.ID, "u1", UnitActionReq{
		Action:               "force_approve",
		ExpectedCandidateSHA: u1Cand,
		ExpectedGeneration:   2,
	}); err == nil {
		t.Fatal("expected force_approve with stale generation to be rejected")
	}

	// 4c. 暂停状态下对 u1 执行 release_takeover：必须先停止 TerminalChatID，清除 FailedPhase，并同步恢复 sibling u2 的 paused 状态
	var stoppedTerms []string
	s.workflows.stopTerminalFn = func(chatID string) error {
		stoppedTerms = append(stoppedTerms, chatID)
		return nil
	}
	// 先把 factory 设为不会立即结束的空实现？不，直接设为 nil？release_takeover 会调 scheduleUnits；为了确定性检查，我们先验证 force_approve 和 retry！
	// 用 force_approve 验证停止 terminal + 匹配 SHA/Gen 成功合入 u1
	afterFA, _, err := s.workflows.unitAction(ctx, taskA.ID, "u1", UnitActionReq{
		Action:               "force_approve",
		ExpectedCandidateSHA: u1Cand,
		ExpectedGeneration:   3,
	})
	if err != nil {
		t.Fatalf("expected force_approve with matching candidate & gen to succeed, got %v", err)
	}
	if len(stoppedTerms) != 1 || stoppedTerms[0] != "chat-term-u1" {
		t.Fatalf("expected terminal chat-term-u1 to be stopped, got %v", stoppedTerms)
	}
	if afterFA.findUnit("u1").Status != wfUnitDone {
		t.Fatalf("expected u1 done after force_approve, got %s", afterFA.findUnit("u1").Status)
	}

	// 4d. done 单元禁止 resume_terminal
	if _, _, err := s.workflows.unitAction(ctx, taskA.ID, "u1", UnitActionReq{Action: "resume_terminal"}); err == nil {
		t.Fatal("expected resume_terminal on done unit to be rejected")
	}

	// 4e. 模拟主线前进后进入 awaiting_merge：省略 expectedBaseSha 必须拒绝；merging 状态禁止 cancel 和 delete
	if err := os.WriteFile(filepath.Join(projDir, "ADVANCE.md"), []byte("moved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = wfGitCmd(ctx, projDir, "add", "ADVANCE.md")
	_, _ = wfGitCmd(ctx, projDir, "-c", "user.name=t", "-c", "user.email=t@local", "commit", "-m", "advance main")
	movedBase, _ := s.workflows.git.headSHA(ctx, projDir)

	updatedTask, err := s.workflows.store.update(taskA.ID, 0, func(tk *WorkflowTask) error {
		tk.Status = wfTaskAwaitingMerge
		tk.FinalVerdict = "approve"
		tk.CurrentBaseSHA = movedBase
		tk.findUnit("u2").Status = wfUnitDone
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// awaiting_merge 阶段禁止 resume_terminal
	if _, _, err := s.workflows.unitAction(ctx, taskA.ID, "u2", UnitActionReq{Action: "resume_terminal"}); err == nil {
		t.Fatal("expected resume_terminal during awaiting_merge to be rejected")
	}
	// 主线已前进时省略 expectedBaseSha 必须被后端拒绝
	if _, err := s.workflows.mergeMain(ctx, taskA.ID, MergeMainReq{ExpectedVersion: updatedTask.Version}); err == nil {
		t.Fatal("expected mergeMain without expectedBaseSha to be rejected when main advanced")
	}
	// merging 状态禁止 cancel 与 deleteTask
	_, _ = s.workflows.store.update(taskA.ID, 0, func(tk *WorkflowTask) error {
		tk.Status = wfTaskMerging
		return nil
	})
	if _, err := s.workflows.controlTask(taskA.ID, "cancel"); err == nil {
		t.Fatal("expected cancel during merging to be rejected")
	}
	if _, err := s.workflows.deleteTask(ctx, taskA.ID, false); err == nil {
		t.Fatal("expected deleteTask during merging to be rejected")
	}
}

func TestWorkflowRound2Hardening_RedesignAndAcceptanceAndSiblingUnpause(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()

	var arbitrateCalled atomic.Int32
	var acceptWithBlockers atomic.Bool
	acceptWithBlockers.Store(true)
	var reviewRound atomic.Int32

	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "mock-" + opts.Role + "-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, prompt string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{SessionID: "pm-r2", Text: "规格确认（fast）"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(prompt, `nonce 必须原样填 "`, `"`)
						plan := ArchitectPlanDoc{Nonce: nonce, Summary: "R2 test", Architecture: "R2 arch"}
						plan.Features = append(plan.Features, struct {
							ID        string   `json:"id"`
							Title     string   `json:"title"`
							Summary   string   `json:"summary,omitempty"`
							DependsOn []string `json:"dependsOn,omitempty"`
						}{ID: "f1", Title: "F1"})
						plan.Units = append(plan.Units, struct {
							ID             string        `json:"id"`
							FeatureID      string        `json:"featureId"`
							Title          string        `json:"title"`
							Brief          string        `json:"brief"`
							Acceptance     []string      `json:"acceptance,omitempty"`
							HintPaths      []string      `json:"hintPaths,omitempty"`
							DependsOn      []string      `json:"dependsOn,omitempty"`
							SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
						}{ID: "u1", FeatureID: "f1", Title: "U1", Brief: "Implement u1"})
						b, _ := json.Marshal(plan)
						return StreamTurnResult{SessionID: "arch-r2", Text: "<wf-plan>" + string(b) + "</wf-plan>"}, nil
					case wfRoleDeveloper:
						nonce := extractPromptToken(prompt, "[WF_DONE:", "]")
						_ = os.WriteFile(filepath.Join(opts.WorkDir, opts.UnitID+"-r2.txt"), []byte(fmt.Sprintf("round-%d\n", reviewRound.Load())), 0o644)
						return StreamTurnResult{SessionID: "dev-" + opts.UnitID, Text: "done [WF_DONE:" + nonce + "]"}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfArbitrationSchemaJSON {
				arbitrateCalled.Add(1)
				b, _ := json.Marshal(map[string]any{"decision": "fix_locally", "redesign_plan": ""})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			if strings.Contains(opts.Prompt, "终验合入") {
				if acceptWithBlockers.Load() {
					b, _ := json.Marshal(map[string]any{
						"verdict":  "approve",
						"summary":  "looks fine",
						"blockers": []string{"critical regression found"},
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				}
				return mockApproveHeadlessJSON(opts), nil
			}
			if reviewRound.Add(1) == 1 {
				// rollback_and_redesign 携带 redesign_plan 但 issues=[]：绝不可跳过架构师仲裁直接 approve
				b, _ := json.Marshal(map[string]any{
					"verdict":           "rollback_and_redesign",
					"scope_note":        "architecture drift",
					"redesign_plan":     "rethink interface",
					"issue_resolutions": []any{},
					"issues":            []any{},
				})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	preset.Reviewers = preset.Reviewers[:1]

	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "r2", RoleConfig: &preset})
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

	// 应经过架构师仲裁（arbitrateCalled >= 1），随后进入终验，并因 approve+blockers 矛盾被拦在 paused
	waitUntil(t, 12*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskPaused && strings.Contains(c.LastError, "自相矛盾")
	})
	if arbitrateCalled.Load() < 1 {
		t.Fatalf("expected rollback_and_redesign with empty issues to trigger architect arbitration, got count=%d", arbitrateCalled.Load())
	}

	// 另测 paused 状态下 retry 单元必须同时唤醒其他 paused 兄弟单元
	baseSHA, _ := s.workflows.git.headSHA(ctx, projDir)
	intBr, intSHA, err := s.workflows.git.createIntegrationBranch(ctx, projDir, "r2sib", baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	tSib := &WorkflowTask{
		ID:                "wf-r2-sib",
		ShortID:           "r2sib",
		Title:             "Sibling Unpause",
		Project:           "demo-app",
		ProjectPath:       projDir,
		BaseBranch:        "main",
		BaseSHA:           baseSHA,
		IntegrationBranch: intBr,
		IntegrationSHA:    intSHA,
		Status:            wfTaskPaused,
		RoleConfig:        preset,
		Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1"}},
		Units: []*WorkflowUnit{
			{ID: "u1", FeatureID: "f1", Seq: 1, Title: "U1", Status: wfUnitRunnerError, Attempt: 1},
			{ID: "u2", FeatureID: "f1", Seq: 2, Title: "U2", Status: wfUnitPaused, Attempt: 1},
		},
		Messages: map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(tSib); err != nil {
		t.Fatal(err)
	}
	afterRetry, _, err := s.workflows.unitAction(ctx, tSib.ID, "u1", UnitActionReq{Action: "retry"})
	if err != nil {
		t.Fatalf("retry on paused task failed: %v", err)
	}
	if afterRetry.Status != wfTaskExecuting {
		t.Fatalf("expected task executing after retry, got %s", afterRetry.Status)
	}
	if afterRetry.findUnit("u2").Status == wfUnitPaused {
		t.Fatalf("expected sibling unit u2 to be unpaused when task woke up, still paused")
	}
	// 等待两单元自然跑完（避免测试结束残留后台 goroutine）
	acceptWithBlockers.Store(false)
	waitUntil(t, 12*time.Second, func() bool {
		c, _ := s.workflows.store.get(tSib.ID)
		return c.Status == wfTaskAwaitingMerge
	})
}

func TestWorkflowRound3Hardening_AllP1Closures(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()

	// 1. Codex P1-05: 首轮或无效 not_fixed issue_id 不能绕过 request_changes + issues=[] 校验
	bogusReq := &ReviewResultDoc{
		Verdict: "request_changes",
		Issues: make([]struct {
			Severity string `json:"severity"`
			File     string `json:"file"`
			Line     int    `json:"line,omitempty"`
			Title    string `json:"title"`
			Evidence string `json:"evidence"`
			FixHint  string `json:"fix_hint,omitempty"`
		}, 0),
		IssueResolutions: []IssueResolution{{IssueID: "FAKE-999", Status: "not_fixed"}},
	}
	if err := validateReviewResultDoc(bogusReq); err == nil {
		t.Fatal("expected bogus not_fixed on round 1 to fail validation")
	}
	if err := validateReviewResultDocWithOpen(bogusReq, map[string]bool{"ISS-001": true}); err == nil {
		t.Fatal("expected bogus not_fixed not in open set to fail validation")
	}
	validR2Req := *bogusReq
	validR2Req.IssueResolutions = []IssueResolution{{IssueID: "ISS-001", Status: "not_fixed"}}
	if err := validateReviewResultDocWithOpen(&validR2Req, map[string]bool{"ISS-001": true}); err != nil {
		t.Fatalf("expected valid open not_fixed to pass validation, got %v", err)
	}

	// 2. Codex P1-04 & AGY P1-01: 架构师仲裁失败时绝不自动通过，必须进入 runner_error
	arbFailFactory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "mock-r3-" + opts.Role,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, prompt string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{SessionID: "pm-r3", Text: "规格确认（fast）"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(prompt, `nonce 必须原样填 "`, `"`)
						plan := ArchitectPlanDoc{Nonce: nonce, Summary: "R3 arb", Architecture: "R3 arch"}
						plan.Features = append(plan.Features, struct {
							ID        string   `json:"id"`
							Title     string   `json:"title"`
							Summary   string   `json:"summary,omitempty"`
							DependsOn []string `json:"dependsOn,omitempty"`
						}{ID: "f1", Title: "F1"})
						plan.Units = append(plan.Units, struct {
							ID             string        `json:"id"`
							FeatureID      string        `json:"featureId"`
							Title          string        `json:"title"`
							Brief          string        `json:"brief"`
							Acceptance     []string      `json:"acceptance,omitempty"`
							HintPaths      []string      `json:"hintPaths,omitempty"`
							DependsOn      []string      `json:"dependsOn,omitempty"`
							SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
						}{ID: "u1", FeatureID: "f1", Title: "U1", Brief: "Implement u1"})
						b, _ := json.Marshal(plan)
						return StreamTurnResult{SessionID: "arch-r3", Text: "<wf-plan>" + string(b) + "</wf-plan>"}, nil
					case wfRoleDeveloper:
						nonce := extractPromptToken(prompt, "[WF_DONE:", "]")
						_ = os.WriteFile(filepath.Join(opts.WorkDir, "arb.txt"), []byte("v1\n"), 0o644)
						return StreamTurnResult{SessionID: "dev-r3", Text: "done [WF_DONE:" + nonce + "]"}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfArbitrationSchemaJSON {
				return HeadlessReviewOutput{}, errors.New("architect timeout 5m")
			}
			b, _ := json.Marshal(map[string]any{
				"verdict":           "rollback_and_redesign",
				"scope_note":        "wrong design",
				"redesign_plan":     "redesign cleanly",
				"issue_resolutions": []any{},
				"issues":            []any{},
			})
			return HeadlessReviewOutput{StructuredOutput: b}, nil
		},
	}
	sArb := newTestWorkflowServer(t, rcRoot, arbFailFactory)
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	preset.Reviewers = preset.Reviewers[:1]
	arbTask, err := sArb.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "r3-arb", RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := sArb.workflows.store.get(arbTask.ID)
		return c.Status == wfTaskAwaitingConfirm
	})
	curArb, _ := sArb.workflows.store.get(arbTask.ID)
	if _, err := sArb.workflows.confirmSpec(arbTask.ID, ConfirmSpecReq{ExpectedVersion: curArb.Version, SpecText: "spec"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		c, _ := sArb.workflows.store.get(arbTask.ID)
		u := c.findUnit("u1")
		return u != nil && u.Status == wfUnitRunnerError && strings.Contains(u.WaitingReason, "仲裁失败")
	})
	if curNow, _ := sArb.workflows.store.get(arbTask.ID); curNow.findUnit("u1").Status == wfUnitDone {
		t.Fatal("unit must NOT auto-approve when architect arbitration fails")
	}

	// 3. force_approve 缺参拒、unitOps 互斥阻断并发 pause/delete、redesign 切错分支拒提交、resume_terminal 部分失败落库 ID、tmux 接管期间禁发原生流消息、停终端失败拒删除/取消
	s := newTestWorkflowServer(t, rcRoot, nil)
	baseSHA, err := s.workflows.git.headSHA(ctx, projDir)
	if err != nil {
		t.Fatal(err)
	}
	intBr, intSHA, err := s.workflows.git.createIntegrationBranch(ctx, projDir, "r3ops", baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	u1Br, u1Wt, err := s.workflows.git.createAttemptWorktree(ctx, rcRoot, projDir, "demo-app", "r3ops", "u1", 1, 1, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(u1Wt, "f.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	candSHA, _, err := s.workflows.git.stageAndCommitWorktree(ctx, u1Wt, "u1 cand", false)
	if err != nil {
		t.Fatal(err)
	}

	tk := &WorkflowTask{
		ID:                "wf-r3-ops",
		ShortID:           "r3ops",
		Title:             "R3 Ops",
		Project:           "demo-app",
		ProjectPath:       projDir,
		BaseBranch:        "main",
		BaseSHA:           baseSHA,
		IntegrationBranch: intBr,
		IntegrationSHA:    intSHA,
		Status:            wfTaskExecuting,
		RoleConfig:        preset,
		Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1", Status: "running"}},
		Units: []*WorkflowUnit{{
			ID:           "u1",
			FeatureID:    "f1",
			Seq:          1,
			Title:        "U1",
			Status:       wfUnitWaitingHuman,
			Attempt:      1,
			Generation:   2,
			BranchName:   u1Br,
			WorktreePath: u1Wt,
			CandidateSHA: candSHA,
		}},
		Messages: map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(tk); err != nil {
		t.Fatal(err)
	}

	// 3a. Codex P1-01: force_approve 省略 SHA 或 Generation 必须被拒绝
	if _, _, err := s.workflows.unitAction(ctx, tk.ID, "u1", UnitActionReq{Action: "force_approve"}); err == nil {
		t.Fatal("expected force_approve without expectedCandidateSha/expectedGeneration to be rejected")
	}
	if _, _, err := s.workflows.unitAction(ctx, tk.ID, "u1", UnitActionReq{Action: "force_approve", ExpectedCandidateSHA: candSHA}); err == nil {
		t.Fatal("expected force_approve without expectedGeneration to be rejected")
	}

	// 3b. Claude P1-R3-01 & Codex P1-06 & P1-07: resume_terminal 启动中阻断并发 pause/retry/delete/send；部分失败保留 ci.ID；tmux 接管期间禁止 sendChannelMessage
	inFlightStarted := make(chan struct{})
	releaseStart := make(chan struct{})
	s.workflows.startTerminalFn = func(o ChatStart) (ChatInfo, error) {
		close(inFlightStarted)
		<-releaseStart
		return ChatInfo{ID: "cc-partial-1"}, errors.New("wait claude ready timeout")
	}
	var stopped []string
	var failStop atomic.Bool
	s.workflows.stopTerminalFn = func(chatID string) error {
		if failStop.Load() {
			return errors.New("tmux kill failed")
		}
		stopped = append(stopped, chatID)
		return nil
	}

	resumeDone := make(chan error, 1)
	go func() {
		_, _, rerr := s.workflows.unitAction(ctx, tk.ID, "u1", UnitActionReq{Action: "resume_terminal"})
		resumeDone <- rerr
	}()
	<-inFlightStarted
	// 在途启动期间，pause / cancel / deleteTask / retry / sendChannelMessage 全部必须被互斥拒绝
	if _, err := s.workflows.controlTask(tk.ID, "pause"); err == nil {
		t.Fatal("expected pause rejected while resume_terminal in flight")
	}
	if _, err := s.workflows.deleteTask(ctx, tk.ID, false); err == nil {
		t.Fatal("expected deleteTask rejected while resume_terminal in flight")
	}
	if _, _, err := s.workflows.unitAction(ctx, tk.ID, "u1", UnitActionReq{Action: "retry"}); err == nil {
		t.Fatal("expected retry rejected while resume_terminal in flight")
	}
	if _, err := s.workflows.sendChannelMessage(tk.ID, "u1", "hi"); err == nil {
		t.Fatal("expected sendChannelMessage rejected while resume_terminal in flight")
	}
	close(releaseStart)
	if rerr := <-resumeDone; rerr == nil {
		t.Fatal("expected resume_terminal to return startChat timeout error")
	}
	// 部分失败但已创建 cc-partial-1：必须写入 TerminalChatID
	afterPartial, _ := s.workflows.store.get(tk.ID)
	if got := afterPartial.findUnit("u1").TerminalChatID; got != "cc-partial-1" {
		t.Fatalf("expected partial-failure TerminalChatID=cc-partial-1 to be persisted, got %q", got)
	}
	// tmux 接管期间禁止发原生流消息（Codex P1-07）
	if _, err := s.workflows.sendChannelMessage(tk.ID, "u1", "concurrent native msg"); err == nil {
		t.Fatal("expected sendChannelMessage to be rejected while unit has TerminalChatID")
	}
	// 停终端失败时，deleteTask 和 cancel 均必须中止并保留终端引用（Codex P1-06）
	failStop.Store(true)
	if _, err := s.workflows.controlTask(tk.ID, "cancel"); err == nil {
		t.Fatal("expected cancel to fail when stopUnitTerminalChat fails")
	}
	if _, err := s.workflows.deleteTask(ctx, tk.ID, false); err == nil {
		t.Fatal("expected deleteTask to fail when stopUnitTerminalChat fails")
	}
	if stillThere, ok := s.workflows.store.get(tk.ID); !ok || stillThere.findUnit("u1").TerminalChatID != "cc-partial-1" {
		t.Fatal("task and TerminalChatID must be retained when stopping terminal fails")
	}
	failStop.Store(false)

	// 3c. Codex P1-03: 人工切到错误分支后，redesign 必须拒绝向错误分支暂存提交
	if _, err := wfGitCmd(ctx, u1Wt, "checkout", "-b", "user-personal-branch"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(u1Wt, "personal.txt"), []byte("do not commit"), 0o644); err != nil {
		t.Fatal(err)
	}
	personalHeadBefore, _ := s.workflows.git.headSHA(ctx, u1Wt)
	if _, _, err := s.workflows.unitAction(ctx, tk.ID, "u1", UnitActionReq{Action: "redesign", RedesignPlan: "new plan"}); err == nil {
		t.Fatal("expected redesign to reject worktree switched to wrong branch")
	}
	personalHeadAfter, _ := s.workflows.git.headSHA(ctx, u1Wt)
	if personalHeadAfter != personalHeadBefore {
		t.Fatalf("redesign unexpectedly committed onto personal branch: %s -> %s", personalHeadBefore, personalHeadAfter)
	}
	// 验证 redesign 确实先停止了 cc-partial-1
	if len(stopped) == 0 || stopped[0] != "cc-partial-1" {
		t.Fatalf("expected cc-partial-1 to be stopped on handback, got %v", stopped)
	}
}

func TestWorkflowRound4Hardening_BidirectionalMutexQueuedWebMsgAndStopOrder(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()

	// 1. 反向并发互斥：takeover 先进入停终端窗口时，并发 force_approve / resume_terminal / pause / resume / cancel / delete 均被双向互斥拒绝
	var streamStarts atomic.Int32
	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			streamStarts.Add(1)
			return &mockStreamSession{
				sid:     "dev-sess-r4",
				workDir: opts.WorkDir,
				onTurn: func(tctx context.Context, text string) (StreamTurnResult, error) {
					<-tctx.Done()
					return StreamTurnResult{IsError: true, Error: tctx.Err().Error()}, tctx.Err()
				},
			}, nil
		},
	}
	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	preset.MaxConcurrentAgents = 1

	baseSHA, err := s.workflows.git.headSHA(ctx, projDir)
	if err != nil {
		t.Fatal(err)
	}
	intBr, intSHA, err := s.workflows.git.createIntegrationBranch(ctx, projDir, "r4mtx", baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	u1Br, u1Wt, err := s.workflows.git.createAttemptWorktree(ctx, rcRoot, projDir, "demo-app", "r4mtx", "u1", 1, 1, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(u1Wt, "r4.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	candSHA, _, err := s.workflows.git.stageAndCommitWorktree(ctx, u1Wt, "r4 cand", false)
	if err != nil {
		t.Fatal(err)
	}

	tk := &WorkflowTask{
		ID:                "wf-r4-mtx",
		ShortID:           "r4mtx",
		Title:             "R4 Mutex",
		Project:           "demo-app",
		ProjectPath:       projDir,
		BaseBranch:        "main",
		BaseSHA:           baseSHA,
		IntegrationBranch: intBr,
		IntegrationSHA:    intSHA,
		Status:            wfTaskExecuting,
		RoleConfig:        preset,
		Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1", Status: "running"}},
		Units: []*WorkflowUnit{
			{
				ID:             "u1",
				FeatureID:      "f1",
				Seq:            1,
				Title:          "U1",
				Status:         wfUnitWaitingHuman,
				Attempt:        1,
				Generation:     4,
				BranchName:     u1Br,
				WorktreePath:   u1Wt,
				CandidateSHA:   candSHA,
				DevSessionID:   "dev-sess-r4",
				HumanTakeover:  true,
				TerminalChatID: "cc-r4-1",
			},
			{
				ID:        "u2",
				FeatureID: "f1",
				Seq:       2,
				Title:     "U2",
				Status:    wfUnitCoding,
				Attempt:   1,
			},
		},
		Messages: map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(tk); err != nil {
		t.Fatal(err)
	}

	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	s.workflows.stopTerminalFn = func(chatID string) error {
		close(stopEntered)
		<-releaseStop
		return nil
	}
	takeoverDone := make(chan error, 1)
	go func() {
		_, _, terr := s.workflows.unitAction(ctx, tk.ID, "u1", UnitActionReq{Action: "takeover"})
		takeoverDone <- terr
	}()
	<-stopEntered
	if _, _, err := s.workflows.unitAction(ctx, tk.ID, "u1", UnitActionReq{Action: "force_approve", ExpectedCandidateSHA: candSHA, ExpectedGeneration: 4}); err == nil {
		t.Fatal("expected force_approve rejected while takeover holds unitOp")
	}
	if _, _, err := s.workflows.unitAction(ctx, tk.ID, "u1", UnitActionReq{Action: "resume_terminal"}); err == nil {
		t.Fatal("expected resume_terminal rejected while takeover holds unitOp")
	}
	if _, err := s.workflows.controlTask(tk.ID, "pause"); err == nil {
		t.Fatal("expected pause rejected while takeover holds unitOp")
	}
	if _, err := s.workflows.controlTask(tk.ID, "cancel"); err == nil {
		t.Fatal("expected cancel rejected while takeover holds unitOp")
	}
	if _, err := s.workflows.deleteTask(ctx, tk.ID, false); err == nil {
		t.Fatal("expected deleteTask rejected while takeover holds unitOp")
	}
	close(releaseStop)
	if err := <-takeoverDone; err != nil {
		t.Fatalf("takeover failed: %v", err)
	}

	// 2. 槽位占满时发送网页接管消息，在排队期间转入 tmux 终端，随后释放槽位：排队消息必须被 cancelUnit 彻底取消，绝不启动原生流！
	if err := s.workflows.slots.acquire(ctx, 1); err != nil {
		t.Fatal(err)
	}
	s.workflows.stopTerminalFn = func(chatID string) error { return nil }
	s.workflows.startTerminalFn = func(o ChatStart) (ChatInfo, error) {
		return ChatInfo{ID: "cc-r4-tmux"}, nil
	}
	if _, err := s.workflows.sendChannelMessage(tk.ID, "u1", "queued web prompt"); err != nil {
		s.workflows.slots.release()
		t.Fatalf("sendChannelMessage failed: %v", err)
	}
	// 等待后台 goroutine 进入 slots.acquire，再触发 resume_terminal
	time.Sleep(40 * time.Millisecond)
	if _, ci, err := s.workflows.unitAction(ctx, tk.ID, "u1", UnitActionReq{Action: "resume_terminal"}); err != nil || ci == nil || ci.ID != "cc-r4-tmux" {
		s.workflows.slots.release()
		t.Fatalf("resume_terminal failed: err=%v ci=%+v", err, ci)
	}
	// 释放槽位并稍等，确认被取消的网页接管消息绝不会拉起任何原生流进程
	s.workflows.slots.release()
	time.Sleep(80 * time.Millisecond)
	if starts := streamStarts.Load(); starts != 0 {
		t.Fatalf("queued web message must NOT start native stream after resume_terminal, got starts=%d", starts)
	}

	// 3. 多单元停终端失败保护：u2 有活跃执行器，u1 绑定 cc-r4-tmux；当停终端失败时，cancel/delete 必须在不取消 u2 执行器的前提下中止！
	u2Ctx, u2Cancel := context.WithCancel(s.workflows.taskContext(tk.ID))
	defer u2Cancel()
	u2Done := make(chan struct{})
	defer close(u2Done)
	s.workflows.mu.Lock()
	s.workflows.unitActive[tk.ID+":u2"] = &wfUnitHandle{token: "u2-live", cancel: u2Cancel, done: u2Done}
	s.workflows.mu.Unlock()

	s.workflows.stopTerminalFn = func(chatID string) error {
		return errors.New("simulated tmux kill failure")
	}
	if _, err := s.workflows.controlTask(tk.ID, "cancel"); err == nil {
		t.Fatal("expected cancel to fail when stopTerminalFn fails")
	}
	if u2Ctx.Err() != nil {
		t.Fatal("cancel must NOT kill running sibling unit u2 when stopping u1 terminal fails")
	}
	if _, err := s.workflows.deleteTask(ctx, tk.ID, false); err == nil {
		t.Fatal("expected deleteTask to fail when stopTerminalFn fails")
	}
	if u2Ctx.Err() != nil {
		t.Fatal("deleteTask must NOT kill running sibling unit u2 when stopping u1 terminal fails")
	}
	// 清理测试模拟句柄，避免 shutdown 等待
	s.workflows.mu.Lock()
	delete(s.workflows.unitActive, tk.ID+":u2")
	s.workflows.mu.Unlock()
}

func TestWorkflowRound5Hardening_AllFourP1Closures(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()

	// 1. P1-R5-01: supersedeAndCreateNextAttempt 必须拒绝 wfUnitDone 且绝不改写已完成单元字段
	s := newTestWorkflowServer(t, rcRoot, nil)
	baseSHA, err := s.workflows.git.headSHA(ctx, projDir)
	if err != nil {
		t.Fatal(err)
	}
	intBr, intSHA, err := s.workflows.git.createIntegrationBranch(ctx, projDir, "r5p1", baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	u1Br, u1Wt, err := s.workflows.git.createAttemptWorktree(ctx, rcRoot, projDir, "demo-app", "r5p1", "u1", 1, 1, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(u1Wt, "done.txt"), []byte("merged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	candSHA, _, err := s.workflows.git.stageAndCommitWorktree(ctx, u1Wt, "done cand", false)
	if err != nil {
		t.Fatal(err)
	}
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	preset.Reviewers = preset.Reviewers[:1]

	doneTask := &WorkflowTask{
		ID:                "wf-r5-done",
		ShortID:           "r5p1",
		Title:             "R5 Done Immutability",
		Project:           "demo-app",
		ProjectPath:       projDir,
		BaseBranch:        "main",
		BaseSHA:           baseSHA,
		IntegrationBranch: intBr,
		IntegrationSHA:    intSHA,
		Status:            wfTaskExecuting,
		RoleConfig:        preset,
		Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1", Status: "done"}},
		Units: []*WorkflowUnit{{
			ID:           "u1",
			FeatureID:    "f1",
			Seq:          1,
			Title:        "U1",
			Status:       wfUnitDone,
			Attempt:      1,
			Generation:   2,
			BranchName:   u1Br,
			WorktreePath: u1Wt,
			CandidateSHA: candSHA,
		}},
		Messages: map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(doneTask); err != nil {
		t.Fatal(err)
	}
	if err := s.workflows.supersedeAndCreateNextAttempt(ctx, doneTask.ID, "u1", 2, "try mutate done"); err == nil {
		t.Fatal("expected supersedeAndCreateNextAttempt to reject wfUnitDone")
	}
	afterDone, _ := s.workflows.store.get(doneTask.ID)
	du := afterDone.findUnit("u1")
	if du.Attempt != 1 || du.CandidateSHA != candSHA || du.WorktreePath != u1Wt || du.BranchName != u1Br {
		t.Fatalf("wfUnitDone fields were mutated: %+v", du)
	}

	// 2. P1-R5-02: cancelUnit 超时必须返回错误、保留 unitActive 占位阻止移交；且 closeSessionIfSame 不误关新会话
	s.workflows.cancelUnitTimeout = 80 * time.Millisecond
	wedgedDone := make(chan struct{})
	wedgedCtx, wedgedCancel := context.WithCancel(context.Background())
	s.workflows.mu.Lock()
	s.workflows.unitActive["wf-wedged:u1"] = &wfUnitHandle{token: "wedged", cancel: wedgedCancel, done: wedgedDone}
	s.workflows.mu.Unlock()
	if err := s.workflows.cancelUnit("wf-wedged", "u1"); err == nil {
		t.Fatal("expected cancelUnit to return timeout error when old runner does not exit")
	}
	if wedgedCtx.Err() == nil {
		t.Fatal("expected cancelUnit to cancel handle context")
	}
	s.workflows.mu.Lock()
	_, stillHeld := s.workflows.unitActive["wf-wedged:u1"]
	delete(s.workflows.unitActive, "wf-wedged:u1")
	s.workflows.mu.Unlock()
	close(wedgedDone)
	if !stillHeld {
		t.Fatal("expected cancelUnit timeout to retain unitActive handle")
	}

	oldSess := &mockStreamSession{sid: "old-s"}
	newSess := &mockStreamSession{sid: "new-s"}
	s.workflows.mu.Lock()
	s.workflows.sessions[doneTask.ID+":u1"] = newSess
	s.workflows.mu.Unlock()
	s.workflows.closeSessionIfSame(doneTask.ID, "u1", oldSess)
	if !oldSess.closed.Load() {
		t.Fatal("expected oldSess to be closed")
	}
	if newSess.closed.Load() {
		t.Fatal("closeSessionIfSame must NOT close newer session on same channel")
	}
	s.workflows.mu.Lock()
	curSess := s.workflows.sessions[doneTask.ID+":u1"]
	delete(s.workflows.sessions, doneTask.ID+":u1")
	s.workflows.mu.Unlock()
	if curSess != newSess {
		t.Fatal("expected newer session to remain registered")
	}

	// 3. P1-R5-03 & AGY P1-R5-02: paused 任务下网页接管消息正在执行 SendTurn 时，controlTask("resume") 必须取消该消息并成功调度单元跑完
	webTurnEntered := make(chan struct{})
	var webTurnCanceled atomic.Bool
	var autoDevRan atomic.Bool
	resumeFactory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "sess-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(tctx context.Context, prompt string) (StreamTurnResult, error) {
					if strings.Contains(prompt, "web takeover in progress") {
						close(webTurnEntered)
						<-tctx.Done()
						webTurnCanceled.Store(true)
						return StreamTurnResult{IsError: true, Error: tctx.Err().Error()}, tctx.Err()
					}
					autoDevRan.Store(true)
					nonce := extractPromptToken(prompt, "[WF_DONE:", "]")
					_ = os.WriteFile(filepath.Join(opts.WorkDir, "resumed.txt"), []byte("auto dev ok\n"), 0o644)
					return StreamTurnResult{SessionID: "sess-auto", Text: "done [WF_DONE:" + nonce + "]"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			return mockApproveHeadlessJSON(opts), nil
		},
	}
	sRes := newTestWorkflowServer(t, rcRoot, resumeFactory)
	intBr2, intSHA2, err := sRes.workflows.git.createIntegrationBranch(ctx, projDir, "r5res", baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	u1Br2, u1Wt2, err := sRes.workflows.git.createAttemptWorktree(ctx, rcRoot, projDir, "demo-app", "r5res", "u1", 1, 1, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	resTask := &WorkflowTask{
		ID:                "wf-r5-resume",
		ShortID:           "r5res",
		Title:             "R5 Resume Cancels Web Turn",
		Project:           "demo-app",
		ProjectPath:       projDir,
		BaseBranch:        "main",
		BaseSHA:           baseSHA,
		IntegrationBranch: intBr2,
		IntegrationSHA:    intSHA2,
		Status:            wfTaskPaused,
		RoleConfig:        preset,
		Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1", Status: "running"}},
		Units: []*WorkflowUnit{{
			ID:            "u1",
			FeatureID:     "f1",
			Seq:           1,
			Title:         "U1",
			Status:        wfUnitWaitingHuman,
			Attempt:       1,
			Generation:    1,
			BranchName:    u1Br2,
			WorktreePath:  u1Wt2,
			HumanTakeover: true,
		}},
		Messages: map[string][]WorkflowMsg{},
	}
	if _, err := sRes.workflows.store.put(resTask); err != nil {
		t.Fatal(err)
	}
	if _, err := sRes.workflows.sendChannelMessage(resTask.ID, "u1", "web takeover in progress"); err != nil {
		t.Fatalf("sendChannelMessage failed: %v", err)
	}
	<-webTurnEntered
	if _, err := sRes.workflows.controlTask(resTask.ID, "resume"); err != nil {
		t.Fatalf("controlTask resume failed: %v", err)
	}
	if !webTurnCanceled.Load() {
		t.Fatal("expected in-flight web takeover message to be cancelled by resume")
	}
	waitUntil(t, 10*time.Second, func() bool {
		c, _ := sRes.workflows.store.get(resTask.ID)
		return c.Status == wfTaskAwaitingMerge && c.findUnit("u1").Status == wfUnitDone
	})
	if !autoDevRan.Load() {
		t.Fatal("expected auto-developer to be scheduled after resume instead of hanging in queued")
	}

	// 4. P1-R5-04: cancel 在停终端阶段（未提交 taskCancelling）且停终端将失败时，兄弟单元 u2 的 getOrStartSession 不应被误杀
	sStop := newTestWorkflowServer(t, rcRoot, &mockRunnerFactory{})
	stopGate := make(chan struct{})
	releaseStopGate := make(chan struct{})
	sStop.workflows.stopTerminalFn = func(chatID string) error {
		close(stopGate)
		<-releaseStopGate
		return errors.New("terminal stop failed")
	}
	stopTask := &WorkflowTask{
		ID:                "wf-r5-stopfail",
		ShortID:           "r5sf",
		Title:             "R5 Stop Fail Sibling Safe",
		Project:           "demo-app",
		ProjectPath:       projDir,
		BaseBranch:        "main",
		BaseSHA:           baseSHA,
		IntegrationBranch: intBr2,
		IntegrationSHA:    intSHA2,
		Status:            wfTaskExecuting,
		RoleConfig:        preset,
		Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1", Status: "running"}},
		Units: []*WorkflowUnit{
			{ID: "u1", FeatureID: "f1", Seq: 1, Title: "U1", Status: wfUnitWaitingHuman, HumanTakeover: true, TerminalChatID: "cc-fail-stop"},
			{ID: "u2", FeatureID: "f1", Seq: 2, Title: "U2", Status: wfUnitCoding, WorktreePath: u1Wt2},
		},
		Messages: map[string][]WorkflowMsg{},
	}
	if _, err := sStop.workflows.store.put(stopTask); err != nil {
		t.Fatal(err)
	}
	cancelDone := make(chan error, 1)
	go func() {
		_, cerr := sStop.workflows.controlTask(stopTask.ID, "cancel")
		cancelDone <- cerr
	}()
	<-stopGate
	// 此时 taskOps="cancel" 正在停 u1 终端但尚未提交 taskCancelling：兄弟单元 u2 拉起会话必须成功而不被误杀
	sess2, _, serr := sStop.workflows.getOrStartSession(ctx, stopTask, "u2", wfRoleDeveloper, "u2", u1Wt2, "", preset.Developer)
	close(releaseStopGate)
	if cerr := <-cancelDone; cerr == nil {
		t.Fatal("expected cancel to fail when stopTerminalFn fails")
	}
	if serr != nil || sess2 == nil || !sess2.Alive() {
		t.Fatalf("sibling unit u2 session must NOT be killed during un-committed terminal stop, err=%v sess=%v", serr, sess2)
	}
}

func TestWorkflowRound6Hardening_PausePreservesUnitActiveUntilExit(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()

	webStarted := make(chan struct{})
	allowWebExit := make(chan struct{})
	var autoDevStarted atomic.Bool
	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "r6-sess-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(tctx context.Context, prompt string) (StreamTurnResult, error) {
					if strings.Contains(prompt, "slow exiting web msg") {
						close(webStarted)
						<-tctx.Done()
						<-allowWebExit // 模拟取消后延迟退出
						return StreamTurnResult{IsError: true, Error: tctx.Err().Error()}, tctx.Err()
					}
					autoDevStarted.Store(true)
					nonce := extractPromptToken(prompt, "[WF_DONE:", "]")
					_ = os.WriteFile(filepath.Join(opts.WorkDir, "r6.txt"), []byte("after clean exit\n"), 0o644)
					return StreamTurnResult{SessionID: "r6-auto", Text: "done [WF_DONE:" + nonce + "]"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	s.workflows.cancelUnitTimeout = 100 * time.Millisecond
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	preset.Reviewers = preset.Reviewers[:1]

	baseSHA, err := s.workflows.git.headSHA(ctx, projDir)
	if err != nil {
		t.Fatal(err)
	}
	intBr, intSHA, err := s.workflows.git.createIntegrationBranch(ctx, projDir, "r6pr", baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	u1Br, u1Wt, err := s.workflows.git.createAttemptWorktree(ctx, rcRoot, projDir, "demo-app", "r6pr", "u1", 1, 1, baseSHA)
	if err != nil {
		t.Fatal(err)
	}

	tk := &WorkflowTask{
		ID:                "wf-r6-pause-resume",
		ShortID:           "r6pr",
		Title:             "R6 Pause Resume Gate",
		Project:           "demo-app",
		ProjectPath:       projDir,
		BaseBranch:        "main",
		BaseSHA:           baseSHA,
		IntegrationBranch: intBr,
		IntegrationSHA:    intSHA,
		Status:            wfTaskExecuting,
		RoleConfig:        preset,
		Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1", Status: "running"}},
		Units: []*WorkflowUnit{{
			ID:            "u1",
			FeatureID:     "f1",
			Seq:           1,
			Title:         "U1",
			Status:        wfUnitWaitingHuman,
			Attempt:       1,
			Generation:    1,
			BranchName:    u1Br,
			WorktreePath:  u1Wt,
			HumanTakeover: true,
		}},
		Messages: map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(tk); err != nil {
		t.Fatal(err)
	}

	// 1. executing 状态下发送网页接管消息，进入 SendTurn
	if _, err := s.workflows.sendChannelMessage(tk.ID, "u1", "slow exiting web msg"); err != nil {
		t.Fatalf("sendChannelMessage failed: %v", err)
	}
	<-webStarted

	// 2. 点击 pause：cancelActiveForTask 取消该消息，但绝不提前删除 unitActive 句柄
	if _, err := s.workflows.controlTask(tk.ID, "pause"); err != nil {
		t.Fatalf("pause failed: %v", err)
	}

	// 3. 在旧执行器尚未退出（allowWebExit 未放行）前点击 resume：必须因等待超时被拒绝，且绝不重新调度自动执行器
	if _, err := s.workflows.controlTask(tk.ID, "resume"); err == nil {
		close(allowWebExit)
		t.Fatal("expected resume to fail while paused unit's old runner has not exited yet")
	}
	if autoDevStarted.Load() {
		close(allowWebExit)
		t.Fatal("auto-developer must NOT start while old runner is still exiting")
	}

	// 4. 放行旧执行器退出闸门后，再次 resume 必须成功并正常调度跑完单元
	close(allowWebExit)
	if _, err := s.workflows.controlTask(tk.ID, "resume"); err != nil {
		t.Fatalf("resume after old runner exited failed: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		c, _ := s.workflows.store.get(tk.ID)
		return c.Status == wfTaskAwaitingMerge && c.findUnit("u1").Status == wfUnitDone
	})
	if !autoDevStarted.Load() {
		t.Fatal("expected auto-developer to run cleanly after old runner exited")
	}
}

func TestWorkflowRound7Hardening_WakeDrainsQueuedAndSiblingHandles(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()

	var u1AutoRan, u2AutoRan atomic.Bool
	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "r7-sess-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(tctx context.Context, prompt string) (StreamTurnResult, error) {
					if opts.UnitID == "u1" {
						u1AutoRan.Store(true)
					} else if opts.UnitID == "u2" {
						u2AutoRan.Store(true)
					}
					nonce := extractPromptToken(prompt, "[WF_DONE:", "]")
					_ = os.WriteFile(filepath.Join(opts.WorkDir, opts.UnitID+"-r7.txt"), []byte("ok\n"), 0o644)
					return StreamTurnResult{SessionID: "r7-" + opts.UnitID, Text: "done [WF_DONE:" + nonce + "]"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	s.workflows.cancelUnitTimeout = 100 * time.Millisecond
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	preset.Reviewers = preset.Reviewers[:1]

	baseSHA, err := s.workflows.git.headSHA(ctx, projDir)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Codex P1-R7-01 & AGY P1-R7-02: queued 单元在 pause 后仍残留旧句柄延迟退出时，resume 必须等待退出（超时拒绝），退出后成功调度
	intBr1, intSHA1, err := s.workflows.git.createIntegrationBranch(ctx, projDir, "r7q", baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	tkQ := &WorkflowTask{
		ID:                "wf-r7-queued",
		ShortID:           "r7q",
		Title:             "R7 Queued Drain",
		Project:           "demo-app",
		ProjectPath:       projDir,
		BaseBranch:        "main",
		BaseSHA:           baseSHA,
		IntegrationBranch: intBr1,
		IntegrationSHA:    intSHA1,
		Status:            wfTaskPaused,
		RoleConfig:        preset,
		Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1", Status: "running"}},
		Units:             []*WorkflowUnit{{ID: "u1", FeatureID: "f1", Seq: 1, Title: "U1", Status: wfUnitQueued, Attempt: 1}},
		Messages:          map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(tkQ); err != nil {
		t.Fatal(err)
	}
	qGate := make(chan struct{})
	qDone := make(chan struct{})
	qCtx, qCancel := context.WithCancel(context.Background())
	s.workflows.mu.Lock()
	s.workflows.unitActive[tkQ.ID+":u1"] = &wfUnitHandle{token: "old-q", cancel: qCancel, done: qDone}
	s.workflows.mu.Unlock()
	go func() {
		<-qCtx.Done()
		<-qGate
		s.workflows.mu.Lock()
		if cur := s.workflows.unitActive[tkQ.ID+":u1"]; cur != nil && cur.token == "old-q" {
			delete(s.workflows.unitActive, tkQ.ID+":u1")
		}
		s.workflows.mu.Unlock()
		close(qDone)
	}()

	if _, err := s.workflows.controlTask(tkQ.ID, "resume"); err == nil {
		close(qGate)
		t.Fatal("expected resume to reject while queued unit still has exiting unitActive handle")
	}
	if cur, _ := s.workflows.store.get(tkQ.ID); cur.Status != wfTaskPaused {
		close(qGate)
		t.Fatalf("task must remain paused when queued unit cancelUnit times out, got %s", cur.Status)
	}
	close(qGate)
	<-qDone
	if _, err := s.workflows.controlTask(tkQ.ID, "resume"); err != nil {
		t.Fatalf("resume after queued handle exited failed: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		c, _ := s.workflows.store.get(tkQ.ID)
		return c.Status == wfTaskAwaitingMerge && c.findUnit("u1").Status == wfUnitDone
	})
	if !u1AutoRan.Load() {
		t.Fatal("expected queued unit u1 to be scheduled after resume")
	}

	// 2. AGY P1-R7-01: paused 任务中 retry u1 唤醒兄弟 u2(paused) 时，若 u2 残留旧句柄未退出，必须拒绝唤醒；退出后 retry u1 同时成功调度 u1 和 u2
	u1AutoRan.Store(false)
	u2AutoRan.Store(false)
	intBr2, intSHA2, err := s.workflows.git.createIntegrationBranch(ctx, projDir, "r7sib", baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	tkSib := &WorkflowTask{
		ID:                "wf-r7-sib",
		ShortID:           "r7sib",
		Title:             "R7 Sibling Drain",
		Project:           "demo-app",
		ProjectPath:       projDir,
		BaseBranch:        "main",
		BaseSHA:           baseSHA,
		IntegrationBranch: intBr2,
		IntegrationSHA:    intSHA2,
		Status:            wfTaskPaused,
		RoleConfig:        preset,
		Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1", Status: "running"}},
		Units: []*WorkflowUnit{
			{ID: "u1", FeatureID: "f1", Seq: 1, Title: "U1", Status: wfUnitRunnerError, Attempt: 1},
			{ID: "u2", FeatureID: "f1", Seq: 2, Title: "U2", Status: wfUnitPaused, Attempt: 1},
		},
		Messages: map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(tkSib); err != nil {
		t.Fatal(err)
	}
	sibGate := make(chan struct{})
	sibDone := make(chan struct{})
	sibCtx, sibCancel := context.WithCancel(context.Background())
	s.workflows.mu.Lock()
	s.workflows.unitActive[tkSib.ID+":u2"] = &wfUnitHandle{token: "old-u2", cancel: sibCancel, done: sibDone}
	s.workflows.mu.Unlock()
	go func() {
		<-sibCtx.Done()
		<-sibGate
		s.workflows.mu.Lock()
		if cur := s.workflows.unitActive[tkSib.ID+":u2"]; cur != nil && cur.token == "old-u2" {
			delete(s.workflows.unitActive, tkSib.ID+":u2")
		}
		s.workflows.mu.Unlock()
		close(sibDone)
	}()

	if _, _, err := s.workflows.unitAction(ctx, tkSib.ID, "u1", UnitActionReq{Action: "retry"}); err == nil {
		close(sibGate)
		t.Fatal("expected retry waking paused task to reject while sibling u2 still has exiting handle")
	}
	if cur, _ := s.workflows.store.get(tkSib.ID); cur.Status != wfTaskPaused || cur.findUnit("u2").Status != wfUnitPaused {
		close(sibGate)
		t.Fatalf("expected task and sibling u2 to stay paused on timeout, got task=%s u2=%s", cur.Status, cur.findUnit("u2").Status)
	}
	close(sibGate)
	<-sibDone
	if _, _, err := s.workflows.unitAction(ctx, tkSib.ID, "u1", UnitActionReq{Action: "retry"}); err != nil {
		t.Fatalf("retry after sibling exited failed: %v", err)
	}
	waitUntil(t, 12*time.Second, func() bool {
		c, _ := s.workflows.store.get(tkSib.ID)
		return c.Status == wfTaskAwaitingMerge && c.findUnit("u1").Status == wfUnitDone && c.findUnit("u2").Status == wfUnitDone
	})
	if !u1AutoRan.Load() || !u2AutoRan.Load() {
		t.Fatalf("expected both u1 and sibling u2 to run after wake, got u1=%v u2=%v", u1AutoRan.Load(), u2AutoRan.Load())
	}
}

func TestWorkflowRound8Hardening_ConcurrentPausedWakeSerializedByTaskOp(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()

	var u1Done, u2Done atomic.Bool
	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "r8-sess-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(tctx context.Context, prompt string) (StreamTurnResult, error) {
					if opts.UnitID == "u1" {
						u1Done.Store(true)
					} else if opts.UnitID == "u2" {
						u2Done.Store(true)
					}
					nonce := extractPromptToken(prompt, "[WF_DONE:", "]")
					_ = os.WriteFile(filepath.Join(opts.WorkDir, opts.UnitID+"-r8.txt"), []byte("ok\n"), 0o644)
					return StreamTurnResult{SessionID: "r8-" + opts.UnitID, Text: "done [WF_DONE:" + nonce + "]"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	preset.Reviewers = preset.Reviewers[:1]

	baseSHA, err := s.workflows.git.headSHA(ctx, projDir)
	if err != nil {
		t.Fatal(err)
	}
	intBr, intSHA, err := s.workflows.git.createIntegrationBranch(ctx, projDir, "r8wake", baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	u1Br, u1Wt, err := s.workflows.git.createAttemptWorktree(ctx, rcRoot, projDir, "demo-app", "r8wake", "u1", 1, 1, baseSHA)
	if err != nil {
		t.Fatal(err)
	}

	tk := &WorkflowTask{
		ID:                "wf-r8-concurrent-wake",
		ShortID:           "r8wake",
		Title:             "R8 Concurrent Paused Wake",
		Project:           "demo-app",
		ProjectPath:       projDir,
		BaseBranch:        "main",
		BaseSHA:           baseSHA,
		IntegrationBranch: intBr,
		IntegrationSHA:    intSHA,
		Status:            wfTaskPaused,
		RoleConfig:        preset,
		Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1", Status: "running"}},
		Units: []*WorkflowUnit{
			{
				ID:             "u1",
				FeatureID:      "f1",
				Seq:            1,
				Title:          "U1",
				Status:         wfUnitWaitingHuman,
				Attempt:        1,
				Generation:     1,
				BranchName:     u1Br,
				WorktreePath:   u1Wt,
				HumanTakeover:  true,
				TerminalChatID: "cc-r8-u1",
			},
			{
				ID:        "u2",
				FeatureID: "f1",
				Seq:       2,
				Title:     "U2",
				Status:    wfUnitPaused,
				Attempt:   1,
			},
		},
		Messages: map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(tk); err != nil {
		t.Fatal(err)
	}

	// U1 执行 release_takeover 唤醒 paused 任务并停在停终端阶段（持有 taskOps="wake_release_takeover"）
	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	s.workflows.stopTerminalFn = func(chatID string) error {
		close(stopEntered)
		<-releaseStop
		return nil
	}

	u1WakeDone := make(chan error, 1)
	go func() {
		_, _, werr := s.workflows.unitAction(ctx, tk.ID, "u1", UnitActionReq{Action: "release_takeover"})
		u1WakeDone <- werr
	}()
	<-stopEntered

	// 并发期间，U2 的 retry / takeover / redesign 以及任务级 resume 全部必须被 taskOps 互斥拒绝，绝不出现双唤醒互杀
	if _, _, err := s.workflows.unitAction(ctx, tk.ID, "u2", UnitActionReq{Action: "retry"}); err == nil {
		close(releaseStop)
		t.Fatal("expected concurrent sibling retry to be rejected while U1 holds taskOp waking paused task")
	}
	if _, _, err := s.workflows.unitAction(ctx, tk.ID, "u2", UnitActionReq{Action: "redesign"}); err == nil {
		close(releaseStop)
		t.Fatal("expected concurrent sibling redesign to be rejected while U1 holds taskOp waking paused task")
	}
	if _, err := s.workflows.controlTask(tk.ID, "resume"); err == nil {
		close(releaseStop)
		t.Fatal("expected concurrent task resume to be rejected while U1 holds taskOp waking paused task")
	}

	// 放行 U1 停终端后，U1 完成唤醒并同步调度 U1 与 U2 全部自然完成
	close(releaseStop)
	if err := <-u1WakeDone; err != nil {
		t.Fatalf("U1 release_takeover wake failed: %v", err)
	}
	waitUntil(t, 12*time.Second, func() bool {
		c, _ := s.workflows.store.get(tk.ID)
		return c.Status == wfTaskAwaitingMerge && c.findUnit("u1").Status == wfUnitDone && c.findUnit("u2").Status == wfUnitDone
	})
	if !u1Done.Load() || !u2Done.Load() {
		t.Fatalf("expected both u1 and u2 to complete cleanly without mutual cancellation, got u1=%v u2=%v", u1Done.Load(), u2Done.Load())
	}
}

func TestWorkflowRound9Hardening_FailedWakeTaskOpReschedulesExecutingTask(t *testing.T) {
	runCase := func(t *testing.T, name string, clearU2TerminalOnWake bool, trigger func(s *Server, tk *WorkflowTask) error, wantErrSubstr string) {
		t.Helper()
		rcRoot, projDir := initTempWorkflowRepo(t)
		ctx := context.Background()

		var u1Done, u2Done, u3Done atomic.Bool
		factory := &mockRunnerFactory{
			onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
				return &mockStreamSession{
					sid:     "r9-sess-" + opts.UnitID,
					workDir: opts.WorkDir,
					onTurn: func(tctx context.Context, prompt string) (StreamTurnResult, error) {
						switch opts.UnitID {
						case "u1":
							u1Done.Store(true)
						case "u2":
							u2Done.Store(true)
						case "u3":
							u3Done.Store(true)
						}
						nonce := extractPromptToken(prompt, "[WF_DONE:", "]")
						_ = os.WriteFile(filepath.Join(opts.WorkDir, opts.UnitID+"-r9.txt"), []byte("ok\n"), 0o644)
						return StreamTurnResult{SessionID: "r9-" + opts.UnitID, Text: "done [WF_DONE:" + nonce + "]"}, nil
					},
				}, nil
			},
			onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
				return mockApproveHeadlessJSON(opts), nil
			},
		}

		s := newTestWorkflowServer(t, rcRoot, factory)
		preset := defaultWorkflowPreset()
		preset.RequirePlanApproval = false
		preset.Reviewers = preset.Reviewers[:1]

		baseSHA, err := s.workflows.git.headSHA(ctx, projDir)
		if err != nil {
			t.Fatal(err)
		}
		intBr, intSHA, err := s.workflows.git.createIntegrationBranch(ctx, projDir, "r9"+name[:4], baseSHA)
		if err != nil {
			t.Fatal(err)
		}

		u2Status := wfUnitWaitingHuman
		if clearU2TerminalOnWake {
			u2Status = wfUnitQueued
		}
		tk := &WorkflowTask{
			ID:                "wf-r9-" + name,
			ShortID:           "r9" + name[:4],
			Title:             "R9 " + name,
			Project:           "demo-app",
			ProjectPath:       projDir,
			BaseBranch:        "main",
			BaseSHA:           baseSHA,
			IntegrationBranch: intBr,
			IntegrationSHA:    intSHA,
			Status:            wfTaskPaused,
			RoleConfig:        preset,
			Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1", Status: "running"}},
			Units: []*WorkflowUnit{
				{
					ID:        "u1",
					FeatureID: "f1",
					Seq:       1,
					Title:     "U1",
					Status:    wfUnitQueued,
					Attempt:   1,
				},
				{
					ID:             "u2",
					FeatureID:      "f1",
					Seq:            2,
					Title:          "U2",
					Status:         u2Status,
					Attempt:        1,
					RollbackCount:  preset.MaxRollbacks,
					HumanTakeover:  !clearU2TerminalOnWake,
					TerminalChatID: "cc-r9-u2",
				},
				{
					ID:        "u3",
					FeatureID: "f1",
					Seq:       3,
					Title:     "U3",
					Status:    wfUnitQueued,
					Attempt:   1,
				},
			},
			Messages: map[string][]WorkflowMsg{},
		}
		if _, err := s.workflows.store.put(tk); err != nil {
			t.Fatal(err)
		}

		stopEntered := make(chan struct{})
		releaseStop := make(chan struct{})
		s.workflows.stopTerminalFn = func(chatID string) error {
			close(stopEntered)
			<-releaseStop
			return nil
		}

		opErrCh := make(chan error, 1)
		go func() {
			opErrCh <- trigger(s, tk)
		}()
		<-stopEntered

		// 模拟前序唤醒已将任务推入 executing 且在释放锁后、调度前被本操作抢到 taskOps：
		// 此时前序 scheduleUnits 因 taskOps 非空跳过所有 queued 单元
		if _, err := s.workflows.store.update(tk.ID, 0, func(cur *WorkflowTask) error {
			cur.Status = wfTaskExecuting
			if clearU2TerminalOnWake {
				cur.findUnit("u2").TerminalChatID = ""
			}
			return nil
		}); err != nil {
			close(releaseStop)
			t.Fatal(err)
		}
		s.workflows.scheduleUnits(tk.ID)

		s.workflows.mu.Lock()
		activeWhileLocked := len(s.workflows.unitActive)
		s.workflows.mu.Unlock()
		if activeWhileLocked != 0 {
			close(releaseStop)
			t.Fatalf("expected scheduleUnits to skip launching units while taskOp is held, got %d active", activeWhileLocked)
		}

		// 放行停终端后，本操作按预期失败返回，但 defer 释放 taskOps 后必须自动补触发 scheduleUnits 恢复执行
		close(releaseStop)
		opErr := <-opErrCh
		if opErr == nil || !strings.Contains(opErr.Error(), wantErrSubstr) {
			t.Fatalf("expected operation error containing %q, got %v", wantErrSubstr, opErr)
		}

		if clearU2TerminalOnWake {
			waitUntil(t, 12*time.Second, func() bool {
				c, _ := s.workflows.store.get(tk.ID)
				return c.Status == wfTaskAwaitingMerge &&
					c.findUnit("u1").Status == wfUnitDone &&
					c.findUnit("u2").Status == wfUnitDone &&
					c.findUnit("u3").Status == wfUnitDone
			})
			if !u1Done.Load() || !u2Done.Load() || !u3Done.Load() {
				t.Fatalf("expected all queued units to complete after failed resume, got u1=%v u2=%v u3=%v", u1Done.Load(), u2Done.Load(), u3Done.Load())
			}
		} else {
			waitUntil(t, 12*time.Second, func() bool {
				c, _ := s.workflows.store.get(tk.ID)
				return c.findUnit("u1").Status == wfUnitDone && c.findUnit("u3").Status == wfUnitDone
			})
			c, _ := s.workflows.store.get(tk.ID)
			if c.findUnit("u2").Status != wfUnitWaitingHuman || u2Done.Load() {
				t.Fatalf("expected failed redesign unit u2 to remain waiting_human without launching, got status=%s ran=%v", c.findUnit("u2").Status, u2Done.Load())
			}
			if !u1Done.Load() || !u3Done.Load() {
				t.Fatalf("expected sibling queued units u1 and u3 to be rescheduled and completed, got u1=%v u3=%v", u1Done.Load(), u3Done.Load())
			}
		}
	}

	t.Run("stale_wake_redesign_failure_reschedules", func(t *testing.T) {
		runCase(t, "redesign", false, func(s *Server, tk *WorkflowTask) error {
			_, _, err := s.workflows.unitAction(context.Background(), tk.ID, "u2", UnitActionReq{Action: "redesign"})
			return err
		}, "最大止损重设次数")
	})

	t.Run("failed_resume_on_executing_task_reschedules", func(t *testing.T) {
		runCase(t, "resume", true, func(s *Server, tk *WorkflowTask) error {
			_, err := s.workflows.controlTask(tk.ID, "resume")
			return err
		}, "不需要恢复")
	})
}

func TestWorkflowArchiveAndDelete(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	factory := &mockRunnerFactory{}
	s := newTestWorkflowServer(t, rcRoot, factory)
	ctx := context.Background()

	// 1. 静止态 awaiting_confirm 归档保留原状态、WaitingCount 归零，取消归档后恢复
	_, baseBranch, baseSHA, err := s.workflows.git.ensureGitRepoWithCommit(ctx, rcRoot, projDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	awaitTask := &WorkflowTask{
		ID:            "wf-arch-await",
		ShortID:       "aa11bb",
		Project:       "demo-app",
		ProjectPath:   projDir,
		Title:         "待确认归档测试",
		RawPrompt:     "test await",
		Tier:          wfTierStandard,
		Status:        wfTaskAwaitingConfirm,
		BaseBranch:    baseBranch,
		BaseSHA:       baseSHA,
		PMStep:        wfPMConfirm,
		ArchitectStep: wfArchPending,
		RoleConfig:    defaultWorkflowPreset(),
		Features:      []*WorkflowFeature{},
		Units:         []*WorkflowUnit{},
		Runs:          []*WorkflowRun{},
		Artifacts:     []*WorkflowArtifact{},
		Messages:      map[string][]WorkflowMsg{},
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if _, err := s.workflows.store.put(awaitTask); err != nil {
		t.Fatal(err)
	}
	if got := awaitTask.summary(); got.WaitingCount != 1 {
		t.Fatalf("expected WaitingCount=1 before archive, got %d", got.WaitingCount)
	}

	archivedAwait, err := s.workflows.archiveTask(awaitTask.ID, true)
	if err != nil {
		t.Fatalf("archive awaiting_confirm task: %v", err)
	}
	if archivedAwait.ArchivedAt == 0 || archivedAwait.Status != wfTaskAwaitingConfirm {
		t.Fatalf("expected awaiting_confirm kept and ArchivedAt>0, got status=%s archivedAt=%d", archivedAwait.Status, archivedAwait.ArchivedAt)
	}
	if got := archivedAwait.summary(); got.WaitingCount != 0 {
		t.Fatalf("expected WaitingCount=0 when archived, got %d", got.WaitingCount)
	}
	// 归档幂等
	if again, err := s.workflows.archiveTask(awaitTask.ID, true); err != nil || again.ArchivedAt != archivedAwait.ArchivedAt {
		t.Fatalf("expected idempotent archive, err=%v", err)
	}
	// 归档后拦截业务写操作
	if _, err := s.workflows.sendChannelMessage(awaitTask.ID, "pm", "hi"); !errors.Is(err, errTaskArchived) {
		t.Fatalf("expected errTaskArchived on sendChannelMessage, got %v", err)
	}
	if _, err := s.workflows.confirmSpec(awaitTask.ID, ConfirmSpecReq{SpecText: "spec"}); !errors.Is(err, errTaskArchived) {
		t.Fatalf("expected errTaskArchived on confirmSpec, got %v", err)
	}
	if _, err := s.workflows.approvePlan(ctx, awaitTask.ID, ApprovePlanReq{}); !errors.Is(err, errTaskArchived) {
		t.Fatalf("expected errTaskArchived on approvePlan, got %v", err)
	}
	if _, err := s.workflows.controlTask(awaitTask.ID, "pause"); !errors.Is(err, errTaskArchived) {
		t.Fatalf("expected errTaskArchived on controlTask pause, got %v", err)
	}
	if _, err := s.workflows.controlTask(awaitTask.ID, "cancel"); !errors.Is(err, errTaskArchived) {
		t.Fatalf("expected errTaskArchived on controlTask cancel, got %v", err)
	}
	if _, _, err := s.workflows.unitAction(ctx, awaitTask.ID, "u1", UnitActionReq{Action: "retry"}); !errors.Is(err, errTaskArchived) {
		t.Fatalf("expected errTaskArchived on unitAction, got %v", err)
	}
	if _, err := s.workflows.mergeMain(ctx, awaitTask.ID, MergeMainReq{}); !errors.Is(err, errTaskArchived) {
		t.Fatalf("expected errTaskArchived on mergeMain, got %v", err)
	}

	// 取消归档恢复原样，WaitingCount 恢复
	unarchivedAwait, err := s.workflows.archiveTask(awaitTask.ID, false)
	if err != nil {
		t.Fatalf("unarchive awaiting_confirm task: %v", err)
	}
	if unarchivedAwait.ArchivedAt != 0 || unarchivedAwait.Status != wfTaskAwaitingConfirm || unarchivedAwait.summary().WaitingCount != 1 {
		t.Fatalf("unexpected state after unarchive: status=%s archivedAt=%d waiting=%d", unarchivedAwait.Status, unarchivedAwait.ArchivedAt, unarchivedAwait.summary().WaitingCount)
	}
	// 取消归档幂等
	if _, err := s.workflows.archiveTask(awaitTask.ID, false); err != nil {
		t.Fatalf("expected idempotent unarchive, got %v", err)
	}

	// 2. 活跃执行中任务归档：停接管终端失败中止；成功后停终端、暂停、中断 running run、生成递增
	intBranch, intSHA, err := s.workflows.git.createIntegrationBranch(ctx, projDir, "cc22dd", baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	execTask := &WorkflowTask{
		ID:                "wf-arch-exec",
		ShortID:           "cc22dd",
		Project:           "demo-app",
		ProjectPath:       projDir,
		Title:             "执行中归档测试",
		RawPrompt:         "test exec",
		Tier:              wfTierStandard,
		Status:            wfTaskExecuting,
		BaseBranch:        baseBranch,
		BaseSHA:           baseSHA,
		IntegrationBranch: intBranch,
		IntegrationSHA:    intSHA,
		PMStep:            wfPMDone,
		ArchitectStep:     wfArchMonitor,
		RoleConfig:        defaultWorkflowPreset(),
		Features:          []*WorkflowFeature{{ID: "f1", Seq: 1, Title: "F1", Status: "running"}},
		Units: []*WorkflowUnit{
			{ID: "u1", FeatureID: "f1", Seq: 1, Title: "U1", Status: wfUnitCoding, ActiveActor: "developer", Generation: 1, ActiveRunID: "r1"},
			{ID: "u2", FeatureID: "f1", Seq: 2, Title: "U2", Status: wfUnitWaitingHuman, ActiveActor: "human", Generation: 1, HumanTakeover: true, TerminalChatID: "term-u2"},
		},
		Runs:      []*WorkflowRun{{ID: "r1", TaskID: "wf-arch-exec", UnitID: "u1", Role: wfRoleDeveloper, State: wfRunRunning, StartedAt: now}},
		Artifacts: []*WorkflowArtifact{},
		Messages:  map[string][]WorkflowMsg{},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if _, err := s.workflows.store.put(execTask); err != nil {
		t.Fatal(err)
	}

	// 停终端失败时中止归档并保留终端引用与原状态
	s.workflows.stopTerminalFn = func(chatID string) error {
		return errors.New("mock stop terminal failed")
	}
	if _, err := s.workflows.archiveTask(execTask.ID, true); err == nil || !strings.Contains(err.Error(), "mock stop terminal failed") {
		t.Fatalf("expected archive to abort on terminal stop failure, got %v", err)
	}
	stillExec, _ := s.workflows.store.get(execTask.ID)
	if stillExec.ArchivedAt != 0 || stillExec.Status != wfTaskExecuting || stillExec.findUnit("u2").TerminalChatID != "term-u2" {
		t.Fatalf("expected task untouched after failed terminal stop, got archivedAt=%d status=%s term=%q", stillExec.ArchivedAt, stillExec.Status, stillExec.findUnit("u2").TerminalChatID)
	}

	var stopped []string
	s.workflows.stopTerminalFn = func(chatID string) error {
		stopped = append(stopped, chatID)
		return nil
	}
	archivedExec, err := s.workflows.archiveTask(execTask.ID, true)
	if err != nil {
		t.Fatalf("archive exec task: %v", err)
	}
	if len(stopped) != 1 || stopped[0] != "term-u2" {
		t.Fatalf("expected term-u2 stopped, got %v", stopped)
	}
	if archivedExec.Status != wfTaskPaused || archivedExec.PausedFromStatus != wfTaskExecuting || archivedExec.ArchivedAt == 0 {
		t.Fatalf("unexpected archived exec state: status=%s from=%s archivedAt=%d", archivedExec.Status, archivedExec.PausedFromStatus, archivedExec.ArchivedAt)
	}
	u1 := archivedExec.findUnit("u1")
	u2 := archivedExec.findUnit("u2")
	if u1.Status != wfUnitPaused || u1.Generation != 2 || u1.ActiveRunID != "" {
		t.Fatalf("expected u1 paused gen=2 activeRun='', got %+v", u1)
	}
	if u2.TerminalChatID != "" || u2.HumanTakeover {
		t.Fatalf("expected u2 terminal cleared, got term=%q takeover=%v", u2.TerminalChatID, u2.HumanTakeover)
	}
	if archivedExec.findRun("r1").State != wfRunInterrupted {
		t.Fatalf("expected r1 interrupted, got %s", archivedExec.findRun("r1").State)
	}
	// scheduleUnits 与 recoverOnStart 不得调度已归档任务
	s.workflows.scheduleUnits(execTask.ID)
	if cur, _ := s.workflows.store.get(execTask.ID); cur.Status != wfTaskPaused {
		t.Fatalf("expected scheduleUnits to skip archived task, got %s", cur.Status)
	}

	// 取消归档后不自动拉起，保持 paused 并给出友好提示
	unarchivedExec, err := s.workflows.archiveTask(execTask.ID, false)
	if err != nil {
		t.Fatalf("unarchive exec task: %v", err)
	}
	if unarchivedExec.ArchivedAt != 0 || unarchivedExec.Status != wfTaskPaused || !strings.Contains(unarchivedExec.WaitingReason, "归档") {
		t.Fatalf("unexpected unarchived exec state: status=%s reason=%q", unarchivedExec.Status, unarchivedExec.WaitingReason)
	}

	// 重新归档并通过 HTTP API 验证 list filter / archive 参数校验 / merging 拒绝 / 删除清理分支
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/workflows", s.handleWorkflowsList)
	mux.HandleFunc("POST /api/workflows/{id}/archive", s.handleWorkflowArchive)
	mux.HandleFunc("DELETE /api/workflows/{id}", s.handleWorkflowDelete)

	reqArchive := func(id, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/workflows/"+id+"/archive", strings.NewReader(body))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, r)
		return rr
	}
	if rr := reqArchive(execTask.ID, `{}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing archived field, got %d", rr.Code)
	}
	if rr := reqArchive("wf-missing", `{"archived":true}`); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing task, got %d", rr.Code)
	}
	if rr := reqArchive(execTask.ID, `{"archived":true}`); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 archiving execTask via API, got %d: %s", rr.Code, rr.Body.String())
	}

	listFilter := func(filter string) (int, []WorkflowTaskSummary) {
		u := "/api/workflows"
		if filter != "" {
			u += "?filter=" + filter
		}
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, u, nil))
		var resp struct {
			Tasks []WorkflowTaskSummary `json:"tasks"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		return rr.Code, resp.Tasks
	}
	if code, _ := listFilter("bogus"); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid filter, got %d", code)
	}
	if code, tasks := listFilter("active"); code != http.StatusOK || len(tasks) != 1 || tasks[0].ID != awaitTask.ID {
		t.Fatalf("expected only awaitTask in active filter, got code=%d tasks=%v", code, tasks)
	}
	if code, tasks := listFilter("archived"); code != http.StatusOK || len(tasks) != 1 || tasks[0].ID != execTask.ID {
		t.Fatalf("expected only execTask in archived filter, got code=%d tasks=%v", code, tasks)
	}
	if code, tasks := listFilter("all"); code != http.StatusOK || len(tasks) != 2 {
		t.Fatalf("expected 2 tasks in all filter, got code=%d len=%d", code, len(tasks))
	}

	// merging 状态拒绝归档和删除
	mergingTask := &WorkflowTask{
		ID:          "wf-arch-merging",
		ShortID:     "ee33ff",
		Project:     "demo-app",
		ProjectPath: projDir,
		Title:       "合入中测试",
		Status:      wfTaskMerging,
		RoleConfig:  defaultWorkflowPreset(),
		Messages:    map[string][]WorkflowMsg{},
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if _, err := s.workflows.store.put(mergingTask); err != nil {
		t.Fatal(err)
	}
	if rr := reqArchive(mergingTask.ID, `{"archived":true}`); rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 archiving merging task, got %d", rr.Code)
	}
	rrDelMerge := httptest.NewRecorder()
	mux.ServeHTTP(rrDelMerge, httptest.NewRequest(http.MethodDelete, "/api/workflows/"+mergingTask.ID+"?cleanup=1", nil))
	if rrDelMerge.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting merging task, got %d", rrDelMerge.Code)
	}

	// 删除已归档任务并清理专属分支 wf/cc22dd/*
	rrDel := httptest.NewRecorder()
	mux.ServeHTTP(rrDel, httptest.NewRequest(http.MethodDelete, "/api/workflows/"+execTask.ID+"?cleanup=1", nil))
	if rrDel.Code != http.StatusOK {
		t.Fatalf("expected 200 deleting archived task, got %d: %s", rrDel.Code, rrDel.Body.String())
	}
	if _, ok := s.workflows.store.get(execTask.ID); ok {
		t.Fatal("expected execTask removed from store")
	}
	if _, err := s.workflows.git.refSHA(ctx, projDir, intBranch); err == nil {
		t.Fatalf("expected integration branch %s cleaned up on delete", intBranch)
	}
	if _, err := os.Stat(s.workflows.store.taskDir(execTask.ID)); !os.IsNotExist(err) {
		t.Fatalf("expected task dir removed, stat err=%v", err)
	}

	// recoverOnStart 不会拉起仍处于 executing 且 ArchivedAt > 0 的异常落盘任务
	staleArchived := &WorkflowTask{
		ID:          "wf-arch-recover",
		ShortID:     "112233",
		Project:     "demo-app",
		ProjectPath: projDir,
		Title:       "重启不自动调度测试",
		Status:      wfTaskExecuting,
		ArchivedAt:  now,
		RoleConfig:  defaultWorkflowPreset(),
		Units:       []*WorkflowUnit{{ID: "u1", Status: wfUnitQueued}},
		Messages:    map[string][]WorkflowMsg{},
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if _, err := s.workflows.store.put(staleArchived); err != nil {
		t.Fatal(err)
	}
	s.workflows.recoverOnStart()
	time.Sleep(150 * time.Millisecond)
	if cur, _ := s.workflows.store.get(staleArchived.ID); cur.findUnit("u1").Status != wfUnitQueued {
		t.Fatalf("expected recoverOnStart to skip archived executing task, got u1=%s", cur.findUnit("u1").Status)
	}
}

func TestWorkflowPromptsArchNotTruncatedAndUTF8Safe(t *testing.T) {
	task := &WorkflowTask{Project: "demo-app"}
	u := &WorkflowUnit{ID: "u3", Title: "纯逻辑层", BranchName: "wf/1/u3", Attempt: 1, Brief: "实现契约"}

	// 18KB 中文架构稿（大于原 12KB 硬截断上限）：开发者与审查员提示词都必须完整保留末尾契约
	arch18K := strings.Repeat("布局与契约说明文字。", 660) + "\n## 6. 持久化契约 C5\nexport type BoardPersist = { v: 1 }\n"
	if len(arch18K) <= 12000 || len(arch18K) >= wfMaxDevArchBytes {
		t.Fatalf("unexpected arch18K byte size: %d", len(arch18K))
	}
	devP := buildDeveloperPrompt(task, u, arch18K, "nonce123", 1, "")
	if !strings.Contains(devP, "export type BoardPersist = { v: 1 }") || strings.Contains(devP, "...(已截断)...") {
		t.Fatalf("developer prompt should preserve 18KB architecture without truncation")
	}
	revP := buildReviewerPrompt(task, u, 1, arch18K, "1 file", "+ok", "")
	if !strings.Contains(revP, "export type BoardPersist = { v: 1 }") || strings.Contains(revP, "...(已截断)...") {
		t.Fatalf("reviewer prompt should preserve 18KB architecture without truncation")
	}

	// 超过 64KB 的中文架构稿与超过 16KB 的中文测试日志截断后必须保持合法 UTF-8
	hugeArch := strings.Repeat("汉", wfMaxDevArchBytes/3+100)
	hugeLog := strings.Repeat("测", wfMaxReviewerTestLogBytes/3+100)
	devHuge := buildDeveloperPrompt(task, u, hugeArch, "nonce123", 1, "")
	revHuge := buildReviewerPrompt(task, u, 1, hugeArch, "1 file", "+ok", hugeLog)
	if !utf8.ValidString(devHuge) {
		t.Fatal("truncated developer prompt contains invalid UTF-8")
	}
	if !utf8.ValidString(revHuge) {
		t.Fatal("truncated reviewer prompt contains invalid UTF-8")
	}
	if !strings.Contains(devHuge, "...(已截断)...") || !strings.Contains(revHuge, "...(前文已截断)...") {
		t.Fatal("expected truncation markers for oversized arch/log")
	}
}

// 一位审查员异常、其余审查员已发现 P0：本轮怎么都不可能通过，直接按已有意见转修复，不再卡在 runner_error 等人点重试；
// 异常的审查员不自动重跑（省掉一次 15 分钟超时），下一轮照常重审。
func TestWorkflowPartialReviewerErrorWithBlockersProceedsToFix(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	ctx := context.Background()

	var devRound atomic.Int32
	var devRound2Prompt atomic.Value
	var agyCalls atomic.Int32
	var agyShouldFail atomic.Bool
	var sawRunnerError atomic.Bool
	agyShouldFail.Store(true)

	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role + "-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{Text: "需求规格"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"完整架构契约 C5","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"实现 C5","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					case wfRoleDeveloper:
						n := devRound.Add(1)
						if n == 2 {
							devRound2Prompt.Store(text)
							agyShouldFail.Store(false)
						}
						if err := os.WriteFile(filepath.Join(opts.WorkDir, "store.ts"), []byte(fmt.Sprintf("export const v = %d\n", n)), 0o644); err != nil {
							return StreamTurnResult{IsError: true, Error: err.Error()}, err
						}
						nonce := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("done r%d [WF_DONE:%s]", n, nonce)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfPMReviewSchemaJSON || strings.Contains(opts.Prompt, "终验合入") {
				return mockApproveHeadlessJSON(opts), nil
			}
			if opts.Endpoint.Agent == agentAgy {
				agyCalls.Add(1)
			}
			// 第 1 轮审查：AGY 超时，Codex / Claude 报出 P0（未导出 BoardPersist）
			if agyShouldFail.Load() {
				if opts.Endpoint.Agent == agentAgy {
					return HeadlessReviewOutput{}, errors.New("agy 审查超时：15 分钟内未完成已终止 (signal: killed)")
				}
				return HeadlessReviewOutput{StructuredOutput: json.RawMessage(`{
					"verdict":"request_changes",
					"scope_note":"契约不匹配",
					"redesign_plan":"",
					"issue_resolutions":[],
					"issues":[{"severity":"P0","file":"store.ts","line":1,"title":"缺少 BoardPersist 导出","evidence":"架构 C5 要求导出 BoardPersist","fix_hint":"导出 BoardPersist 并使用 v: 1"}]
				}`)}, nil
			}
			return HeadlessReviewOutput{StructuredOutput: json.RawMessage(`{"verdict":"approve","scope_note":"已修复","redesign_plan":"","issue_resolutions":[{"issueId":"ISS-001","status":"fixed","note":"ok"}],"issues":[]}`)}, nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	for i := range preset.Reviewers {
		preset.Reviewers[i].Enabled = true
	}

	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "test partial review", RoleConfig: &preset})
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

	waitUntil(t, 10*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		if u := c.findUnit("u1"); u != nil && u.Status == wfUnitRunnerError {
			sawRunnerError.Store(true)
		}
		return c.Status == wfTaskAwaitingMerge
	})
	if sawRunnerError.Load() {
		t.Fatal("reviewer failure with blockers from the others must go straight to fixing, not runner_error")
	}
	if n := agyCalls.Load(); n != 2 {
		t.Fatalf("failed reviewer must not be re-run when others already found blockers: agy calls=%d want 2 (round 1 + round 2)", n)
	}
	p2, _ := devRound2Prompt.Load().(string)
	if !strings.Contains(p2, "缺少 BoardPersist 导出") || !strings.Contains(p2, "本轮未完成的审查员") {
		t.Fatalf("round 2 developer prompt must carry the completed reviewers' P0 and the partial-review note, got:\n%s", p2)
	}
	cur, _ = s.workflows.store.get(task.ID)
	u1 := cur.findUnit("u1")
	if len(u1.Rounds) < 1 || u1.Rounds[0].Verdict != "request_changes" {
		t.Fatalf("round 1 must be recorded as request_changes: %+v", u1.Rounds)
	}
}

func TestWorkflowMergeIntegrationToBase_DirtyReportingAndRcWfExclusion(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()
	g := newWfGitManager()

	baseBranchOut, err := wfGitCmd(ctx, projDir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	baseBranch := strings.TrimSpace(baseBranchOut)
	baseSHA, err := g.headSHA(ctx, projDir)
	if err != nil {
		t.Fatal(err)
	}
	intBr, _, err := g.createIntegrationBranch(ctx, projDir, "merge-dirty", baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	_, wtDir, err := g.createAttemptWorktree(ctx, rcRoot, projDir, "demo-app", "merge-dirty", "u1", 1, 1, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "feature.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	candSHA, _, err := g.stageAndCommitWorktree(ctx, wtDir, "add feature", false)
	if err != nil {
		t.Fatal(err)
	}
	intSHA, conflicts, err := g.reverseMergeAndAdvance(ctx, projDir, wtDir, intBr, candSHA, "u1")
	if err != nil || len(conflicts) > 0 {
		t.Fatalf("advance integration branch failed: err=%v conflicts=%v", err, conflicts)
	}

	// 1. 已追踪文件有未提交改动：报错必须明确带出主工作区路径、具体文件名与集成分支名
	origReadme, err := os.ReadFile(filepath.Join(projDir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "README.md"), []byte("dirty edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.mergeIntegrationToBase(ctx, projDir, baseBranch, baseSHA, intBr, intSHA); err == nil {
		t.Fatal("expected mergeIntegrationToBase to reject dirty tracked file")
	} else {
		msg := err.Error()
		if !strings.Contains(msg, projDir) || !strings.Contains(msg, "M README.md") || !strings.Contains(msg, intBr) {
			t.Fatalf("expected error to include repoDir, dirty file and integration branch, got: %s", msg)
		}
	}
	if err := os.WriteFile(filepath.Join(projDir, "README.md"), origReadme, 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. 未跟踪中文目录：报错必须以可读 UTF-8 展示而非八进制转义
	cnDir := filepath.Join(projDir, "参考文档")
	if err := os.MkdirAll(cnDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cnDir, "说明.md"), []byte("note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.mergeIntegrationToBase(ctx, projDir, baseBranch, baseSHA, intBr, intSHA); err == nil {
		t.Fatal("expected mergeIntegrationToBase to reject untracked directory")
	} else {
		msg := err.Error()
		if !strings.Contains(msg, "?? 参考文档/") {
			t.Fatalf("expected readable UTF-8 untracked dir in error, got: %s", msg)
		}
		if strings.Contains(msg, `\345`) {
			t.Fatalf("expected no octal-escaped UTF-8 path in error, got: %s", msg)
		}
	}
	if err := os.RemoveAll(cnDir); err != nil {
		t.Fatal(err)
	}

	// 3. 主工作区残留 .rc-wf/ 内部目录（即便 info/exclude 未排除）：不应误判为脏改动，应正常合入
	commonDir, err := g.gitCommonDir(ctx, projDir)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(commonDir, "info", "exclude"), []byte(""), 0o644)
	if err := os.MkdirAll(filepath.Join(projDir, ".rc-wf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".rc-wf", "tmp.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mergedSHA, err := g.mergeIntegrationToBase(ctx, projDir, baseBranch, baseSHA, intBr, intSHA)
	if err != nil {
		t.Fatalf("expected mergeIntegrationToBase to ignore .rc-wf/ and succeed, got: %v", err)
	}
	if mergedSHA != intSHA {
		t.Fatalf("expected fast-forward mergedSHA=%s, got %s", intSHA, mergedSHA)
	}
}

func TestWorkflowDirtyStatusHelpers(t *testing.T) {
	lines := parseDirtyStatusLines("?? .rc-wf/\n?? .rc-wf/scratch.txt\n?? .rc-wf\n?? .rc-wf-extra/a.txt\n M deploy.sh\nR  .rc-wf/a -> keep.txt\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 dirty lines, got %d: %q", len(lines), lines)
	}
	if lines[0] != "?? .rc-wf-extra/a.txt" || lines[1] != " M deploy.sh" || lines[2] != "R  .rc-wf/a -> keep.txt" {
		t.Fatalf("unexpected parsed dirty lines: %q", lines)
	}
	short := formatDirtySummary([]string{" M deploy.sh", "?? 参考文档/"}, 180)
	if short != "M deploy.sh; ?? 参考文档/" {
		t.Fatalf("unexpected short summary: %q", short)
	}
	long := formatDirtySummary([]string{" M file-one.go", " M file-two.go", " M file-three.go"}, 20)
	if !strings.HasSuffix(long, "… 等共 3 项") {
		t.Fatalf("expected truncated count suffix, got: %q", long)
	}
}
