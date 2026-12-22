package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// partialReviewHarness 单单元任务：Codex 恒通过，AGY 的行为由 agyFailUntil 控制（前 N 次调用超时）
type partialReviewHarness struct {
	agyCalls     atomic.Int32
	devCalls     atomic.Int32
	agyFailUntil int32
}

func (h *partialReviewHarness) factory() *mockRunnerFactory {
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
						_ = os.WriteFile(filepath.Join(opts.WorkDir, "a.txt"), []byte(fmt.Sprintf("v%d\n", n)), 0o644)
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("done [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfReviewSchemaJSON && opts.Endpoint.Agent == agentAgy {
				if n := h.agyCalls.Add(1); n <= h.agyFailUntil {
					return HeadlessReviewOutput{}, errors.New("agy 审查超时：15 分钟内未完成已终止 (signal: killed)")
				}
				b, _ := json.Marshal(approveDoc(opts.Prompt))
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}
}

func partialReviewPreset() WorkflowPresetConfig {
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	var revs []ReviewerSlot
	for _, r := range preset.Reviewers {
		if r.Role.Agent == agentCodex {
			r.Enabled = true
			revs = append(revs, r)
		}
	}
	revs = append(revs, ReviewerSlot{ID: "agy-rev", Name: "AGY", Enabled: true, Role: RoleEndpoint{Agent: agentAgy}})
	preset.Reviewers = revs
	return preset
}

// 其余审查员都通过、只有 AGY 超时：自动只重跑 AGY 一次，重跑通过就直接批准，不转 runner_error
func TestPartialReview_FailedReviewerRerunOnceThenApproves(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	h := &partialReviewHarness{agyFailUntil: 1}
	s := newTestWorkflowServer(t, rcRoot, h.factory())
	taskID := startArchEscalationTask(t, s, partialReviewPreset())

	c := waitUnitStatus(t, s, taskID, 10*time.Second, wfTaskAwaitingMerge, wfUnitRunnerError, wfUnitWaitingHuman)
	if c.Status != wfTaskAwaitingMerge {
		b, _ := json.MarshalIndent(c.findUnit("u1"), "", "  ")
		t.Fatalf("expected awaiting_merge after automatic reviewer rerun, got task=%s\n%s", c.Status, b)
	}
	if n := h.agyCalls.Load(); n != 2 {
		t.Fatalf("AGY must be re-run exactly once: calls=%d", n)
	}
	if n := h.devCalls.Load(); n != 1 {
		t.Fatalf("approval after rerun must not send the developer back: dev calls=%d", n)
	}
	u := c.findUnit("u1")
	if len(u.Rounds) != 1 || u.Rounds[0].Verdict != "approve" {
		t.Fatalf("expected single approved round, got %+v", u.Rounds)
	}
	for _, rv := range u.Rounds[0].Reviews {
		if rv.Status != "done" {
			t.Fatalf("all reviews must be done after rerun: %+v", rv)
		}
	}
}

// 重跑后仍失败：绝不判通过，转 runner_error（说明已自动重跑过），等人工重试
func TestPartialReview_FailedReviewerRerunStillFailsBlocks(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	h := &partialReviewHarness{agyFailUntil: 100}
	s := newTestWorkflowServer(t, rcRoot, h.factory())
	taskID := startArchEscalationTask(t, s, partialReviewPreset())

	c := waitUnitStatus(t, s, taskID, 10*time.Second, wfTaskAwaitingMerge, wfUnitRunnerError, wfUnitWaitingHuman)
	u := c.findUnit("u1")
	if c.Status == wfTaskAwaitingMerge || u.Status != wfUnitRunnerError {
		t.Fatalf("a reviewer that keeps failing must block as runner_error, got task=%s unit=%s", c.Status, u.Status)
	}
	if n := h.agyCalls.Load(); n != 2 {
		t.Fatalf("AGY must be re-run exactly once before blocking: calls=%d", n)
	}
	if !strings.Contains(u.LastError, "自动重跑 1 次仍失败") {
		t.Fatalf("block reason must say the reviewer was already re-run: %q", u.LastError)
	}
	if u.ReviewRound != 0 || len(u.OpenIssues) != 0 {
		t.Fatalf("incomplete review must not advance ReviewRound/OpenIssues: round=%d open=%d", u.ReviewRound, len(u.OpenIssues))
	}
}

func TestCompletedReviewBlockers(t *testing.T) {
	open := []WorkflowIssue{
		{ID: "ISS-001", Severity: "P1", Status: "open"},
		{ID: "ISS-002", Severity: "P2", Status: "frozen_p2"},
	}
	reviews := []*WorkflowReview{
		{Status: "error", Issues: []WorkflowIssue{{Severity: "P0"}}},
		{Status: "done", Verdict: "approve", IssueResolutions: []IssueResolution{{IssueID: "ISS-001", Status: "fixed"}}},
		{Status: "done", Verdict: "approve", Issues: []WorkflowIssue{{Severity: "P2"}}, IssueResolutions: []IssueResolution{{IssueID: "ISS-002", Status: "not_fixed"}}},
	}
	if n := completedReviewBlockers(reviews, open); n != 0 {
		t.Fatalf("failed reviewers, P2 issues and non-blocking resolutions must not count: %d", n)
	}
	reviews[1].IssueResolutions[0].Status = "not_fixed"
	reviews[2].Issues = append(reviews[2].Issues, WorkflowIssue{Severity: " p1 "})
	if n := completedReviewBlockers(reviews, open); n != 2 {
		t.Fatalf("not_fixed open P1 and a new P1 must count: %d", n)
	}
}
