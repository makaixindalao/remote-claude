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

func TestIsHeadlessTimeout(t *testing.T) {
	parent := context.Background()
	rctx, cancel := context.WithTimeout(parent, time.Nanosecond)
	defer cancel()
	<-rctx.Done()
	err := headlessRunErr("agy", parent, rctx, 15*time.Minute, errors.New("signal: killed"), "")
	if !isHeadlessTimeout(err) || !isHeadlessTimeout(fmt.Errorf("wrapped: %w", err)) {
		t.Fatalf("own deadline must be recognised as a headless timeout: %v", err)
	}
	if !strings.Contains(err.Error(), "agy 审查超时：15 分钟内未完成已终止") {
		t.Fatalf("timeout message must stay unchanged: %v", err)
	}
	cancelled, cancelParent := context.WithCancel(parent)
	cancelParent()
	rctx2, cancel2 := context.WithTimeout(cancelled, time.Hour)
	defer cancel2()
	if isHeadlessTimeout(headlessRunErr("agy", cancelled, rctx2, time.Minute, errors.New("signal: killed"), "")) {
		t.Fatal("parent cancellation is not a headless timeout")
	}
	if isHeadlessTimeout(errors.New("agy 审查超时")) {
		t.Fatal("only the typed error counts, not look-alike strings")
	}
}

// 每个 agy 无头调用的提示词末尾都要带上「只执行单条简单命令」的运行须知
func TestAgyHeadlessJSONAppendsShellRules(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	script := `#!/bin/sh
printf '%s\n' "$@" > "$(dirname "$0")/args.txt"
printf '%s\n' '{"status":"SUCCESS","response":"","structured_output":{"verdict":"ok"}}'
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := runAgyHeadlessJSON(context.Background(), bin, HeadlessReviewOpts{
		WorkDir:  dir,
		Endpoint: RoleEndpoint{Agent: agentAgy, PermissionMode: "plan"},
		Prompt:   "PM-PROMPT-BODY",
		Schema:   `{"type":"object"}`,
		Timeout:  10 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "args.txt"))
	if err != nil {
		t.Fatal(err)
	}
	args := string(raw)
	if !strings.Contains(args, "PM-PROMPT-BODY") || !strings.Contains(args, "无头只读运行须知") || !strings.Contains(args, "每次只执行一条简单命令") {
		t.Fatalf("prompt must keep the body and append the shell rules, got:\n%s", args)
	}
}

// 终验时产品经理需求复审单次超时：自动再跑一次，通过后正常进入待合入，不暂停等人恢复
func TestFinalReview_PMReviewTimeoutRetriedOnce(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	var pmCalls atomic.Int32
	h := &partialReviewHarness{}
	f := h.factory()
	inner := f.onHeadless
	f.onHeadless = func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
		if opts.Schema == wfPMReviewSchemaJSON {
			if pmCalls.Add(1) == 1 {
				return HeadlessReviewOutput{}, &headlessTimeoutError{msg: "agy 审查超时：15 分钟内未完成已终止 (signal: killed)"}
			}
		}
		return inner(ctx, opts)
	}
	s := newTestWorkflowServer(t, rcRoot, f)
	preset := partialReviewPreset()
	preset.Reviewers = preset.Reviewers[:1]
	taskID := startArchEscalationTask(t, s, preset)

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		c, _ := s.workflows.store.get(taskID)
		if c.Status == wfTaskAwaitingMerge || c.Status == wfTaskPaused {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	c, _ := s.workflows.store.get(taskID)
	if c.Status != wfTaskAwaitingMerge {
		b, _ := json.MarshalIndent(map[string]any{"status": c.Status, "pauseKind": c.PauseKind, "waiting": c.WaitingReason, "lastError": c.LastError}, "", "  ")
		t.Fatalf("PM review timeout must be retried once and then pass, got:\n%s", b)
	}
	if n := pmCalls.Load(); n != 2 {
		t.Fatalf("PM review must run exactly twice (timeout + retry), got %d", n)
	}
}
