package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func commitFileForTest(t *testing.T, dir, name, content, msg string) string {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@local", "commit", "-m", msg},
	} {
		if _, err := wfGitCmd(ctx, dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	sha, err := wfGitCmd(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(sha)
}

// 截断点落在汉字中间时也必须是合法 UTF-8（Codex 对非法 UTF-8 整份拒读，同一候选重试永远失败）
func TestDiffRangeText_TruncatesOnRuneBoundary(t *testing.T) {
	_, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()
	base, _ := wfGitCmd(ctx, projDir, "rev-parse", "HEAD")
	head := commitFileForTest(t, projDir, "cn.txt", strings.Repeat("汉字内容", 400)+"\n", "cn")
	g := &wfGitManager{}
	for limit := 1000; limit < 1003; limit++ { // 连续 3 个上限必然覆盖切在汉字中间的情况
		_, patch, err := g.diffRangeText(ctx, projDir, strings.TrimSpace(base), head, limit)
		if err != nil {
			t.Fatal(err)
		}
		if !utf8.ValidString(patch) || !strings.Contains(patch, "diff truncated") {
			t.Fatalf("limit=%d: truncated patch must stay valid UTF-8", limit)
		}
	}
	if got := validPromptUTF8("ok\xe6\xb1尾"); !utf8.ValidString(got) || !strings.HasSuffix(got, "尾") {
		t.Fatalf("validPromptUTF8 must replace broken bytes only, got %q", got)
	}
}

// 单元为解冲突合入过集成分支后，审查 diff 只列本单元自己改动的文件
func TestUnitDiffText_ExcludesSyncedIntegrationFiles(t *testing.T) {
	_, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()
	g := &wfGitManager{}
	git := func(args ...string) {
		t.Helper()
		if _, err := wfGitCmd(ctx, projDir, args...); err != nil {
			t.Fatal(err)
		}
	}
	git("checkout", "-b", "unit")
	prev := commitFileForTest(t, projDir, "own [1].txt", "v1\n", "unit r1")
	git("checkout", "-b", "integ", "main")
	commitFileForTest(t, projDir, "other.txt", "other unit\n", "other unit")
	git("checkout", "unit")

	// 还没合入集成分支：完整 diff，不加说明
	stat, _, err := g.unitDiffText(ctx, projDir, "integ", "main", prev, 0)
	if err != nil || strings.Contains(stat, "合入过集成分支") || !strings.Contains(stat, "own [1].txt") {
		t.Fatalf("unsynced range must use the full diff: err=%v stat=%q", err, stat)
	}

	git("-c", "user.name=t", "-c", "user.email=t@local", "merge", "--no-edit", "integ")
	head := commitFileForTest(t, projDir, "own [1].txt", "v2\n", "unit r2")
	stat, patch, err := g.unitDiffText(ctx, projDir, "integ", prev, head, 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stat+patch, "other.txt") {
		t.Fatalf("other unit's files must not leak into this unit's review:\n%s\n%s", stat, patch)
	}
	if !strings.Contains(patch, "+v2") || !strings.Contains(stat, "合入过集成分支") {
		t.Fatalf("own change and sync note expected:\n%s\n%s", stat, patch)
	}
}

func takeoverU1(t *testing.T, s *Server, taskID string) *WorkflowUnit {
	t.Helper()
	tk, _, err := s.workflows.unitAction(context.Background(), taskID, "u1", UnitActionReq{Action: "takeover"})
	if err != nil {
		t.Fatal(err)
	}
	return tk.findUnit("u1")
}

// 审查员异常 → 接管 → 改了代码 → 交回复查：不再派编码，提交改动后全部审查员复查通过
func TestSubmitReview_CommitsTakeoverChangesWithoutCoding(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	h := &partialReviewHarness{agyFailUntil: 2}
	s := newTestWorkflowServer(t, rcRoot, h.factory())
	taskID := startArchEscalationTask(t, s, partialReviewPreset())
	blocked := waitUnitStatus(t, s, taskID, 10*time.Second, wfUnitRunnerError)
	oldCand := blocked.findUnit("u1").CandidateSHA

	if _, _, err := s.workflows.unitAction(context.Background(), taskID, "u1", UnitActionReq{Action: "submit_review"}); err == nil {
		t.Fatal("submit_review must require human takeover first")
	}
	u := takeoverU1(t, s, taskID)
	if err := os.WriteFile(filepath.Join(u.WorktreePath, "human.txt"), []byte("人工修复\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 程序员还在执行上一条指令时拒绝，且不改变接管状态
	key := taskID + ":u1"
	s.workflows.mu.Lock()
	s.workflows.unitActive[key] = &wfUnitHandle{token: "busy", cancel: func() {}, done: make(chan struct{})}
	s.workflows.mu.Unlock()
	if _, _, err := s.workflows.unitAction(context.Background(), taskID, "u1", UnitActionReq{Action: "submit_review"}); err == nil {
		t.Fatal("submit_review must be rejected while the developer turn is running")
	}
	if cur, _ := s.workflows.store.get(taskID); !cur.findUnit("u1").HumanTakeover {
		t.Fatal("rejected submit_review must keep the takeover")
	}
	s.workflows.mu.Lock()
	delete(s.workflows.unitActive, key)
	s.workflows.mu.Unlock()

	if _, _, err := s.workflows.unitAction(context.Background(), taskID, "u1", UnitActionReq{Action: "submit_review"}); err != nil {
		t.Fatal(err)
	}
	c := waitUnitStatus(t, s, taskID, 10*time.Second, wfTaskAwaitingMerge, wfUnitRunnerError, wfUnitWaitingHuman)
	got := c.findUnit("u1")
	if c.Status != wfTaskAwaitingMerge {
		t.Fatalf("expected approval after submit_review, got task=%s unit=%s %s", c.Status, got.Status, got.LastError)
	}
	if n := h.devCalls.Load(); n != 1 {
		t.Fatalf("submit_review must not send the developer back to coding: dev calls=%d", n)
	}
	if got.CandidateSHA == oldCand || got.CurrentRound != 2 || got.FailedPhase != "" || got.HumanTakeover {
		t.Fatalf("takeover changes must be locked as a new round: cand=%s round=%d phase=%q takeover=%v", got.CandidateSHA, got.CurrentRound, got.FailedPhase, got.HumanTakeover)
	}
	if out, err := wfGitCmd(context.Background(), projDir, "show", c.IntegrationBranch+":human.txt"); err != nil || !strings.Contains(out, "人工修复") {
		t.Fatalf("takeover change must reach the integration branch: %v %q", err, out)
	}
}

// 接管期间什么都没改：退出接管与交回复查都直接对原候选重跑审查，不开新轮次、不派编码
func TestTakeoverUnchanged_ResumesInterruptedReview(t *testing.T) {
	for _, action := range []string{"release_takeover", "submit_review", "retry"} {
		t.Run(action, func(t *testing.T) {
			rcRoot, _ := initTempWorkflowRepo(t)
			h := &partialReviewHarness{agyFailUntil: 2}
			s := newTestWorkflowServer(t, rcRoot, h.factory())
			taskID := startArchEscalationTask(t, s, partialReviewPreset())
			blocked := waitUnitStatus(t, s, taskID, 10*time.Second, wfUnitRunnerError)
			oldCand := blocked.findUnit("u1").CandidateSHA

			takeoverU1(t, s, taskID)
			if _, _, err := s.workflows.unitAction(context.Background(), taskID, "u1", UnitActionReq{Action: action}); err != nil {
				t.Fatal(err)
			}
			c := waitUnitStatus(t, s, taskID, 10*time.Second, wfTaskAwaitingMerge, wfUnitRunnerError, wfUnitWaitingHuman)
			u := c.findUnit("u1")
			if c.Status != wfTaskAwaitingMerge || h.devCalls.Load() != 1 || u.CandidateSHA != oldCand || u.CurrentRound != 1 {
				t.Fatalf("expected direct re-review of the same candidate: task=%s dev=%d cand=%s/%s round=%d err=%s",
					c.Status, h.devCalls.Load(), u.CandidateSHA, oldCand, u.CurrentRound, u.LastError)
			}
		})
	}
}

// 还没写出任何代码就接管：交回复查应拒绝，避免把空改动判通过
func TestSubmitReview_RejectsEmptyWork(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	h := &partialReviewHarness{}
	f := h.factory()
	origStart := f.onStart
	f.onStart = func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
		if opts.Role == wfRoleDeveloper {
			return nil, errors.New("developer cli unavailable")
		}
		return origStart(ctx, opts)
	}
	s := newTestWorkflowServer(t, rcRoot, f)
	taskID := startArchEscalationTask(t, s, partialReviewPreset())
	waitUnitStatus(t, s, taskID, 20*time.Second, wfUnitRunnerError)
	takeoverU1(t, s, taskID)
	if _, _, err := s.workflows.unitAction(context.Background(), taskID, "u1", UnitActionReq{Action: "submit_review"}); err == nil || !strings.Contains(err.Error(), "没有任何改动") {
		t.Fatalf("expected empty work to be rejected, got %v", err)
	}
}
