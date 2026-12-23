package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

// PM / 架构师本轮回复尚未完成时，「确认需求」「批准计划」必须被后端拒绝且不得打断在途 turn；完成后立即放行。
func TestWorkflowGatesRejectWhileGenerating(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	pmStarted, pmRelease := make(chan struct{}, 4), make(chan struct{})
	archStarted, archRelease := make(chan struct{}, 4), make(chan struct{})
	var pmTurns, archTurns, cancelled atomic.Int32

	block := func(ctx context.Context, started, release chan struct{}) error {
		started <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			cancelled.Add(1)
			return ctx.Err()
		}
	}
	s := newTestWorkflowServer(t, root, &roleHookFactory{
		onStart: func(opts StreamStartOpts) StreamSession {
			bs := &blockingTestSession{sid: "sid-" + opts.Role, workDir: opts.WorkDir, alive: true, cb: opts.CB}
			bs.onTurn = func(ctx context.Context, text string, _ StreamCallbacks) (StreamTurnResult, error) {
				if opts.Role == wfRolePM {
					n := pmTurns.Add(1)
					if err := block(ctx, pmStarted, pmRelease); err != nil {
						return StreamTurnResult{SessionID: bs.sid, IsError: true, Error: err.Error()}, err
					}
					if n == 1 {
						return StreamTurnResult{SessionID: bs.sid, Text: "初版规格"}, nil
					}
					return StreamTurnResult{SessionID: bs.sid, Text: "更新后的规格"}, nil
				}
				if archTurns.Add(1) == 1 {
					nonce, err := extractNonceFromPrompt(text)
					if err != nil {
						return StreamTurnResult{SessionID: bs.sid, IsError: true, Error: err.Error()}, err
					}
					return StreamTurnResult{SessionID: bs.sid, Text: "<wf-plan>\n" +
						`{"nonce":"` + nonce + `","summary":"方案","architecture":"# Arch","features":[{"id":"f1","title":"特性1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"单元1","brief":"实现1","acceptance":["ok"],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}` +
						"\n</wf-plan>"}, nil
				}
				if err := block(ctx, archStarted, archRelease); err != nil {
					return StreamTurnResult{SessionID: bs.sid, IsError: true, Error: err.Error()}, err
				}
				return StreamTurnResult{SessionID: bs.sid, Text: "答复完毕"}, nil
			}
			return bs
		},
	})
	h := s.workflows
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = true
	task, err := h.createTask(context.Background(), CreateWorkflowReq{Project: "demo-app", Prompt: "门禁测试", RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	status := func() string {
		cur, _ := h.store.get(task.ID)
		return cur.Status
	}

	// 1. PM 首轮仍在生成（intake）
	waitSignal(t, pmStarted, "pm first turn")
	if _, err := h.confirmSpec(task.ID, ConfirmSpecReq{SpecText: "抢跑"}); !errors.Is(err, errPMGenerating) {
		t.Fatalf("confirm during first PM turn: want errPMGenerating, got %v", err)
	}
	pmRelease <- struct{}{}
	waitFor(t, func() bool { return status() == wfTaskAwaitingConfirm }, "awaiting_confirm")

	// 2. 追问期间状态仍是 awaiting_confirm，同样不可确认
	if _, err := h.sendChannelMessage(task.ID, "pm", "补充一点"); err != nil {
		t.Fatal(err)
	}
	waitSignal(t, pmStarted, "pm follow-up turn")
	if _, err := h.confirmSpec(task.ID, ConfirmSpecReq{}); !errors.Is(err, errPMGenerating) {
		t.Fatalf("confirm during PM follow-up: want errPMGenerating, got %v", err)
	}
	if got := status(); got != wfTaskAwaitingConfirm {
		t.Fatalf("rejected confirm must not change status, got %s", got)
	}
	pmRelease <- struct{}{}
	waitFor(t, func() bool {
		cur, _ := h.store.get(task.ID)
		return cur.SpecSummary == "更新后的规格"
	}, "follow-up spec committed")

	// 3. 规格一落库即可确认，不必等收尾清理
	if _, err := h.confirmSpec(task.ID, ConfirmSpecReq{}); err != nil {
		t.Fatalf("confirm after PM finished: %v", err)
	}
	waitFor(t, func() bool { return status() == wfTaskAwaitingPlanApproval }, "awaiting_plan_approval")

	// 4. 架构师答复追问期间不可批准计划
	if _, err := h.sendChannelMessage(task.ID, "architect", "这里为什么这样拆？"); err != nil {
		t.Fatal(err)
	}
	waitSignal(t, archStarted, "architect chat turn")
	if _, err := h.approvePlan(context.Background(), task.ID, ApprovePlanReq{}); !errors.Is(err, errArchitectGenerating) {
		t.Fatalf("approve during architect chat: want errArchitectGenerating, got %v", err)
	}
	if got := status(); got != wfTaskAwaitingPlanApproval {
		t.Fatalf("rejected approve must not change status, got %s", got)
	}
	archRelease <- struct{}{}
	waitFor(t, func() bool { return !h.channelGenerating(task.ID, "architect") }, "architect chat finished")
	if n := cancelled.Load(); n != 0 {
		t.Fatalf("rejected gate actions must not interrupt in-flight turns, cancelled=%d", n)
	}
	if _, err := h.approvePlan(context.Background(), task.ID, ApprovePlanReq{}); err != nil {
		t.Fatalf("approve after architect finished: %v", err)
	}
	_, _ = h.controlTask(task.ID, "cancel")
}

// PM 首轮没做完就遇到重启或暂停：不得变成待确认，恢复后续接原会话做完；没有任何产出时不能拿原始需求直接确认。
func TestWorkflowIntakeInterruptedContinuesPM(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	started, release := make(chan struct{}, 4), make(chan struct{})
	prompts, resumes := make(chan string, 8), make(chan string, 8)
	s := newTestWorkflowServer(t, root, &roleHookFactory{
		onStart: func(opts StreamStartOpts) StreamSession {
			resumes <- opts.ResumeID
			bs := &blockingTestSession{sid: "sid-pm", workDir: opts.WorkDir, alive: true, cb: opts.CB}
			bs.onTurn = func(ctx context.Context, text string, cb StreamCallbacks) (StreamTurnResult, error) {
				cb.OnSessionID("sid-pm")
				prompts <- text
				started <- struct{}{}
				select {
				case <-release:
					return StreamTurnResult{SessionID: "sid-pm", Text: "完整规格"}, nil
				case <-ctx.Done():
					return StreamTurnResult{SessionID: "sid-pm", IsError: true, Error: ctx.Err().Error()}, ctx.Err()
				}
			}
			return bs
		},
	})
	h := s.workflows
	task, err := h.createTask(context.Background(), CreateWorkflowReq{Project: "demo-app", Prompt: "原始需求"})
	if err != nil {
		t.Fatal(err)
	}
	get := func() *WorkflowTask { cur, _ := h.store.get(task.ID); return cur }
	waitSignal(t, started, "first turn")
	<-prompts
	<-resumes

	// 暂停 → 恢复：回到 intake 并续接原会话
	if _, err := h.controlTask(task.ID, "pause"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.confirmSpec(task.ID, ConfirmSpecReq{SpecText: "原始需求"}); err == nil {
		t.Fatal("raw prompt must not be confirmable before PM produced anything")
	}
	waitFor(t, func() bool { return !h.channelGenerating(task.ID, "pm") }, "paused turn exited")
	if _, err := h.confirmSpec(task.ID, ConfirmSpecReq{SpecText: "原始需求"}); !errors.Is(err, errPMNoSpec) {
		t.Fatalf("want errPMNoSpec, got %v", err)
	}
	if got, err := h.controlTask(task.ID, "resume"); err != nil || got.Status != wfTaskIntake {
		t.Fatalf("resume should return to intake: %v %+v", err, got)
	}
	waitSignal(t, started, "continued after resume")
	if p, r := <-prompts, <-resumes; p != pmContinuePrompt || r != "sid-pm" {
		t.Fatalf("should continue the original session, resume=%q prompt=%q", r, p)
	}

	// 服务重启：在途 turn 被掐断后按启动流程对账，仍是 intake 并自动续跑
	h.shutdown()
	waitFor(t, func() bool { return !h.channelGenerating(task.ID, "pm") }, "turn cut by shutdown")
	h.mu.Lock()
	h.shuttingDown = false // 复用同一个 hub 模拟新进程
	h.mu.Unlock()
	h.recoverOnStart()
	waitSignal(t, started, "continued after restart")
	if p, r := <-prompts, <-resumes; get().Status != wfTaskIntake || p != pmContinuePrompt || r != "sid-pm" {
		t.Fatalf("restart must keep intake and continue: status=%s resume=%q prompt=%q", get().Status, r, p)
	}
	release <- struct{}{}
	waitFor(t, func() bool { return get().Status == wfTaskAwaitingConfirm }, "awaiting_confirm")
	if get().SpecSummary != "完整规格" {
		t.Fatalf("unexpected spec %q", get().SpecSummary)
	}
	if _, err := h.confirmSpec(task.ID, ConfirmSpecReq{}); err != nil {
		t.Fatalf("confirm after PM finished: %v", err)
	}
	_, _ = h.controlTask(task.ID, "cancel")
}
