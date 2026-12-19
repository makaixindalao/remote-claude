package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type blockingTestSession struct {
	mu          sync.Mutex
	sid         string
	workDir     string
	alive       bool
	cb          StreamCallbacks
	started     chan struct{}
	release     chan struct{}
	turnSem     chan struct{}
	done        chan struct{}
	interrupts  atomic.Int32
	onTurn      func(ctx context.Context, text string, cb StreamCallbacks) (StreamTurnResult, error)
}

func (b *blockingTestSession) SessionID() string { return b.sid }
func (b *blockingTestSession) WorkDir() string   { return b.workDir }
func (b *blockingTestSession) Alive() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.alive
}
func (b *blockingTestSession) Interrupt() error {
	b.interrupts.Add(1)
	return nil
}
func (b *blockingTestSession) Close() error {
	b.mu.Lock()
	wasAlive := b.alive
	b.alive = false
	done := b.done
	b.mu.Unlock()
	if wasAlive && done != nil {
		select {
		case <-done:
		default:
			close(done)
		}
	}
	return nil
}
func (b *blockingTestSession) SendTurn(ctx context.Context, text string) (StreamTurnResult, error) {
	if b.turnSem != nil {
		if err := acquireTurnSem(ctx, b.turnSem, b.done); err != nil {
			return StreamTurnResult{SessionID: b.sid, IsError: true, Error: err.Error()}, err
		}
		defer func() { <-b.turnSem }()
	}
	if b.onTurn != nil {
		return b.onTurn(ctx, text, b.cb)
	}
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return StreamTurnResult{SessionID: b.sid, Text: "ok"}, nil
	case <-ctx.Done():
		return StreamTurnResult{SessionID: b.sid, IsError: true, Error: ctx.Err().Error()}, ctx.Err()
	}
}

type blockingTestFactory struct {
	mu       sync.Mutex
	sessions []*blockingTestSession
	started  chan struct{}
	release  chan struct{}
}

func (f *blockingTestFactory) StartStream(_ context.Context, opts StreamStartOpts) (StreamSession, error) {
	s := &blockingTestSession{
		sid:     "sid-" + randHexStr(6),
		workDir: opts.WorkDir,
		alive:   true,
		cb:      opts.CB,
		started: f.started,
		release: f.release,
	}
	f.mu.Lock()
	f.sessions = append(f.sessions, s)
	f.mu.Unlock()
	return s, nil
}

func (f *blockingTestFactory) RunHeadlessJSON(context.Context, HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	return HeadlessReviewOutput{}, nil
}

func initTestRepo(t *testing.T, root, proj string) string {
	t.Helper()
	dir := filepath.Join(root, proj)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		if _, err := git(context.Background(), dir, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "tester")
	runGit("add", ".")
	runGit("commit", "-m", "init")
	return dir
}

func waitFor(t *testing.T, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", desc)
}

func TestWorkflowChannelActivityLifecycle(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	factory := &blockingTestFactory{started: started, release: release}
	s := newTestWorkflowServer(t, root, factory)

	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{
		Project: "demo-app",
		Prompt:  "做一个看板",
	})
	if err != nil {
		t.Fatalf("createTask: %v", err)
	}
	if got := task.ChannelActivity["pm"]; got == "" {
		t.Fatalf("expected initial pm channelActivity immediately after createTask, got %#v", task.ChannelActivity)
	}

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("pm turn did not start")
	}

	// PM 正在运行时 OnActivity 应更新 pm 的 ChannelActivity
	factory.mu.Lock()
	sess := factory.sessions[0]
	factory.mu.Unlock()
	sess.cb.OnActivity("工具: read_file")
	waitFor(t, func() bool {
		cur, _ := s.workflows.store.get(task.ID)
		return cur != nil && cur.ChannelActivity["pm"] == "工具: read_file"
	}, "pm OnActivity update")

	// 放行后 pm ChannelActivity 应清空，且迟到的 OnActivity 不能复活它
	close(release)
	waitFor(t, func() bool {
		cur, _ := s.workflows.store.get(task.ID)
		return cur != nil && cur.Status == wfTaskAwaitingConfirm && cur.ChannelActivity["pm"] == ""
	}, "pm channelActivity cleared")

	sess.cb.OnActivity("工具: stale")
	time.Sleep(40 * time.Millisecond)
	cur, _ := s.workflows.store.get(task.ID)
	if cur.ChannelActivity["pm"] != "" {
		t.Fatalf("stale OnActivity resurrected channelActivity: %#v", cur.ChannelActivity)
	}
}

func TestWorkflowConcurrentChannelMessagesKeepActivityUntilLastEnds(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	turnStarted := make(chan string, 4)
	turn1Release := make(chan struct{})
	turn2Release := make(chan struct{})
	var turnCount int
	var mu sync.Mutex
	factory := &blockingTestFactory{started: make(chan struct{}, 4), release: make(chan struct{})}
	s := newTestWorkflowServer(t, root, factory)

	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{
		Project: "demo-app",
		Prompt:  "初始需求",
	})
	if err != nil {
		t.Fatalf("createTask: %v", err)
	}
	select {
	case <-factory.started:
	case <-time.After(3 * time.Second):
		t.Fatal("initial pm turn did not start")
	}
	close(factory.release)
	waitFor(t, func() bool {
		cur, _ := s.workflows.store.get(task.ID)
		return cur != nil && cur.Status == wfTaskAwaitingConfirm && cur.ChannelActivity["pm"] == ""
	}, "initial pm turn done")

	factory.mu.Lock()
	sess := factory.sessions[0]
	factory.mu.Unlock()
	sess.onTurn = func(ctx context.Context, text string, _ StreamCallbacks) (StreamTurnResult, error) {
		mu.Lock()
		turnCount++
		n := turnCount
		mu.Unlock()
		turnStarted <- text
		if n == 1 {
			<-turn1Release
		} else {
			<-turn2Release
		}
		return StreamTurnResult{SessionID: sess.sid, Text: "reply-" + text}, nil
	}

	if _, err := s.workflows.sendChannelMessage(task.ID, "pm", "msg1"); err != nil {
		t.Fatalf("send msg1: %v", err)
	}
	<-turnStarted
	if _, err := s.workflows.sendChannelMessage(task.ID, "pm", "msg2"); err != nil {
		t.Fatalf("send msg2: %v", err)
	}
	// 等第二条 goroutine 抢占 token 并阻塞在 sendTurnManaged / turnMu 前
	time.Sleep(40 * time.Millisecond)

	close(turn1Release)
	<-turnStarted
	time.Sleep(30 * time.Millisecond)
	mid, _ := s.workflows.store.get(task.ID)
	if mid.ChannelActivity["pm"] == "" {
		t.Fatalf("first turn cleared channelActivity while second turn is still running")
	}

	close(turn2Release)
	waitFor(t, func() bool {
		cur, _ := s.workflows.store.get(task.ID)
		return cur != nil && cur.ChannelActivity["pm"] == ""
	}, "second turn cleared channelActivity")
}

func TestWorkflowPauseMarksRunsInterruptedAndClearsActivity(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	factory := &blockingTestFactory{started: started, release: release}
	s := newTestWorkflowServer(t, root, factory)

	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{
		Project: "demo-app",
		Prompt:  "做一个看板",
	})
	if err != nil {
		t.Fatalf("createTask: %v", err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("pm turn did not start")
	}

	paused, err := s.workflows.controlTask(task.ID, "pause")
	if err != nil {
		t.Fatalf("controlTask pause: %v", err)
	}
	if paused.Status != wfTaskPaused {
		t.Fatalf("status = %s, want paused", paused.Status)
	}
	if len(paused.ChannelActivity) != 0 {
		t.Fatalf("expected channelActivity cleared on pause, got %#v", paused.ChannelActivity)
	}
	if paused.Runs[0].State != wfRunInterrupted || paused.Runs[0].FinishedAt == 0 {
		t.Fatalf("run[0] = %#v, want interrupted with finishedAt", paused.Runs[0])
	}
}

func TestWorkflowCancelMarksRunsCancelledNotInterruptedOnRestart(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	factory := &blockingTestFactory{started: started, release: release}
	s := newTestWorkflowServer(t, root, factory)

	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{
		Project: "demo-app",
		Prompt:  "做一个看板",
	})
	if err != nil {
		t.Fatalf("createTask: %v", err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("pm turn did not start")
	}

	cancelled, err := s.workflows.controlTask(task.ID, "cancel")
	if err != nil {
		t.Fatalf("controlTask cancel: %v", err)
	}
	if cancelled.Status != wfTaskCancelled {
		t.Fatalf("status = %s, want cancelled", cancelled.Status)
	}
	if len(cancelled.ChannelActivity) != 0 {
		t.Fatalf("expected channelActivity cleared on cancel, got %#v", cancelled.ChannelActivity)
	}
	if len(cancelled.Runs) == 0 {
		t.Fatalf("expected at least one run")
	}
	if cancelled.Runs[0].State != wfRunCancelled || cancelled.Runs[0].FinishedAt == 0 {
		t.Fatalf("run[0] = %#v, want state=cancelled and finishedAt>0", cancelled.Runs[0])
	}

	// 模拟重启恢复：已取消的 run 不应被改成 interrupted
	s.workflows.recoverOnStart()
	after, _ := s.workflows.store.get(task.ID)
	if after.Runs[0].State != wfRunCancelled {
		t.Fatalf("after recoverOnStart run[0].State = %s, want cancelled", after.Runs[0].State)
	}
}

func TestFormatToolActivity(t *testing.T) {
	cases := []struct {
		name, raw, wd, want string
	}{
		{"Read", `{"file_path":"/repo/server/ui/src/views/workflow.tsx"}`, "/repo", "工具: Read · server/ui/src/views/workflow.tsx"},
		{"Bash", `{"command":"git status","description":"Check repo status"}`, "/repo", "工具: Bash · Check repo status"},
		{"read_file", `{"name":"read_file","parameters":{"Path":"/repo/README.md"}}`, "/repo", "工具: read_file · README.md"},
		{"Agent", `{"description":"UI audit","subagent_type":"Explore"}`, "/repo", "工具: Agent · UI audit"},
		{"commandExecution", `go test ./...`, "/repo", "工具: commandExecution · go test ./..."},
	}
	for _, tc := range cases {
		if got := formatToolActivity(tc.name, tc.raw, tc.wd); got != tc.want {
			t.Errorf("formatToolActivity(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestWorkflowArchitectLiveSummaryAndSubagents(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	pmStarted := make(chan struct{}, 2)
	pmRelease := make(chan struct{})
	archStarted := make(chan struct{}, 2)
	archRelease := make(chan struct{})

	var mu sync.Mutex
	var archSess *blockingTestSession
	factory := &blockingTestFactory{started: make(chan struct{}, 4), release: make(chan struct{})}
	s := newTestWorkflowServer(t, root, factory)
	// 用自定义钩子区分 pm 与 architect
	s.workflows.factory = &roleHookFactory{
		onStart: func(opts StreamStartOpts) StreamSession {
			bs := &blockingTestSession{
				sid:     "sid-" + opts.Role + "-" + randHexStr(4),
				workDir: opts.WorkDir,
				alive:   true,
				cb:      opts.CB,
			}
			if opts.Role == wfRolePM {
				bs.onTurn = func(ctx context.Context, _ string, _ StreamCallbacks) (StreamTurnResult, error) {
					pmStarted <- struct{}{}
					<-pmRelease
					return StreamTurnResult{SessionID: bs.sid, Text: "完整 PM 需求规格摘要，包含范围与验收标准。"}, nil
				}
			} else {
				mu.Lock()
				archSess = bs
				mu.Unlock()
				bs.onTurn = func(ctx context.Context, _ string, _ StreamCallbacks) (StreamTurnResult, error) {
					archStarted <- struct{}{}
					select {
					case <-archRelease:
						return StreamTurnResult{SessionID: bs.sid, Text: "done"}, nil
					case <-ctx.Done():
						return StreamTurnResult{SessionID: bs.sid, IsError: true, Error: ctx.Err().Error()}, ctx.Err()
					}
				}
			}
			return bs
		},
	}

	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{Project: "demo-app", Prompt: "优化 UI"})
	if err != nil {
		t.Fatalf("createTask: %v", err)
	}
	if task.ChannelStartedAt["pm"] == 0 {
		t.Fatalf("expected pm ChannelStartedAt set on createTask")
	}
	<-pmStarted
	close(pmRelease)
	waitFor(t, func() bool {
		cur, _ := s.workflows.store.get(task.ID)
		return cur != nil && cur.Status == wfTaskAwaitingConfirm
	}, "pm awaiting_confirm")

	cur, _ := s.workflows.store.get(task.ID)
	if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: cur.SpecSummary, Tier: wfTierStandard}); err != nil {
		t.Fatalf("confirmSpec: %v", err)
	}
	<-archStarted

	mu.Lock()
	as := archSess
	mu.Unlock()
	if as == nil {
		t.Fatal("missing architect session")
	}
	as.cb.OnActivity("工具: Read · views/workflow.tsx")
	as.cb.OnMsg(WorkflowMsg{ID: "t-1", Role: "tool", ToolName: "Read", Text: `{"file_path":"views/workflow.tsx"}`, At: time.Now().UnixMilli()})
	as.cb.OnMsg(WorkflowMsg{ID: "m-1", Role: "assistant", Text: "正在核对路由和状态栏，随后出方案。", At: time.Now().UnixMilli()})
	as.cb.OnSubagents([]WorkflowSubagent{
		{ID: "sub-1", Name: "Explore", Description: "UI 体检", Status: "running", StartedAt: time.Now().UnixMilli()},
		{ID: "sub-2", Name: "Explore", Description: "CSS 审查", Status: "done", StartedAt: time.Now().UnixMilli()},
	})

	waitFor(t, func() bool {
		latest, _ := s.workflows.store.get(task.ID)
		if latest == nil {
			return false
		}
		sum := latest.summary()
		return sum.ActiveChannel == "architect" &&
			sum.LiveActivity == "工具: Read · views/workflow.tsx" &&
			sum.LiveNote == "正在核对路由和状态栏，随后出方案。" &&
			sum.ActiveToolCount == 1 &&
			sum.ActiveSubagents == 1 &&
			sum.ActiveStartedAt > 0 &&
			len(latest.ChannelSubagents["architect"]) == 2
	}, "architect live summary and channel subagents")

	close(archRelease)
}

func TestWorkflowArchitectInterruptSteerAndReplan(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	turn1Started := make(chan struct{}, 2)
	turn1Cancelled := make(chan struct{}, 2)
	var mu sync.Mutex
	var resumedIDs []string
	var prompts []string
	archCalls := 0

	s := newTestWorkflowServer(t, root, &roleHookFactory{
		onStart: func(opts StreamStartOpts) StreamSession {
			if opts.Role == wfRoleArchitect {
				mu.Lock()
				resumedIDs = append(resumedIDs, opts.ResumeID)
				mu.Unlock()
			}
			sid := opts.ResumeID
			if sid == "" {
				sid = "sid-" + opts.Role + "-" + randHexStr(4)
			}
			bs := &blockingTestSession{sid: sid, workDir: opts.WorkDir, alive: true, cb: opts.CB}
			if opts.Role == wfRolePM {
				bs.onTurn = func(ctx context.Context, _ string, _ StreamCallbacks) (StreamTurnResult, error) {
					return StreamTurnResult{SessionID: sid, Text: "已对齐需求规格，建议标准档。"}, nil
				}
				return bs
			}
			bs.onTurn = func(ctx context.Context, text string, _ StreamCallbacks) (StreamTurnResult, error) {
				mu.Lock()
				archCalls++
				callNo := archCalls
				prompts = append(prompts, text)
				mu.Unlock()
				if callNo == 1 {
					turn1Started <- struct{}{}
					<-ctx.Done()
					turn1Cancelled <- struct{}{}
					return StreamTurnResult{SessionID: sid, IsError: true, Error: ctx.Err().Error()}, ctx.Err()
				}
				// 从 prompt 提取 nonce，返回合法 <wf-plan>
				nonce, err := extractNonceFromPrompt(text)
				if err != nil {
					return StreamTurnResult{SessionID: sid, IsError: true, Error: err.Error()}, err
				}
				if callNo == 2 {
					return StreamTurnResult{
						SessionID: sid,
						Text: "好的，立刻收敛并输出方案。\n<wf-plan>\n" +
							`{"nonce":"` + nonce + `","summary":"1单元方案","architecture":"# Arch","features":[{"id":"f1","title":"特性1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"单元1","brief":"实现1","acceptance":["ok"],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}` +
							"\n</wf-plan>",
					}, nil
				}
				return StreamTurnResult{
					SessionID: sid,
					Text: "按反馈重拆为2个单元。\n<wf-plan>\n" +
						`{"nonce":"` + nonce + `","summary":"2单元方案","architecture":"# Arch v2","features":[{"id":"f1","title":"特性1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"单元1","brief":"实现1","acceptance":["ok"],"hintPaths":[],"dependsOn":[],"suggestedTests":[]},{"id":"u2","featureId":"f1","title":"单元2","brief":"实现2","acceptance":["ok"],"hintPaths":[],"dependsOn":["u1"],"suggestedTests":[]}]}` +
						"\n</wf-plan>",
				}, nil
			}
			return bs
		},
	})

	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{Project: "demo-app", Prompt: "做全局看板"})
	if err != nil {
		t.Fatalf("createTask: %v", err)
	}
	waitFor(t, func() bool {
		cur, _ := s.workflows.store.get(task.ID)
		return cur != nil && cur.Status == wfTaskAwaitingConfirm
	}, "pm ready")

	cur, _ := s.workflows.store.get(task.ID)
	if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: cur.SpecSummary, Tier: wfTierStandard}); err != nil {
		t.Fatalf("confirmSpec: %v", err)
	}
	<-turn1Started

	// 1. 规划中发送 interrupt 插话催促产出方案
	if _, err := s.workflows.sendChannelMessageWithMode(task.ID, "architect", "停止扫描，立即产出方案", "interrupt"); err != nil {
		t.Fatalf("interrupt steer: %v", err)
	}
	select {
	case <-turn1Cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("expected turn 1 cancelled promptly")
	}

	waitFor(t, func() bool {
		latest, _ := s.workflows.store.get(task.ID)
		return latest != nil && latest.Status == wfTaskAwaitingPlanApproval && len(latest.Units) == 1
	}, "steered architect produced 1-unit plan")

	after1, _ := s.workflows.store.get(task.ID)
	if after1.LastError != "" {
		t.Fatalf("interrupted turn should not record error, got %q", after1.LastError)
	}
	digest1 := after1.PlanDigest

	// 2. 在 awaiting_plan_approval 阶段发送 replan 要求拆成 2 个单元
	if _, err := s.workflows.sendChannelMessageWithMode(task.ID, "architect", "请把工作拆成 u1 和 u2 两个单元", "replan"); err != nil {
		t.Fatalf("replan: %v", err)
	}
	waitFor(t, func() bool {
		latest, _ := s.workflows.store.get(task.ID)
		return latest != nil && latest.Status == wfTaskAwaitingPlanApproval && len(latest.Units) == 2
	}, "replan produced 2-unit plan")

	after2, _ := s.workflows.store.get(task.ID)
	if after2.PlanDigest == digest1 {
		t.Fatalf("expected new planDigest after replan, still %s", digest1)
	}
	mu.Lock()
	gotResumed := append([]string(nil), resumedIDs...)
	mu.Unlock()
	if len(gotResumed) < 2 || gotResumed[1] == "" {
		t.Fatalf("expected second architect start to resume ArchitectSessionID, got %v", gotResumed)
	}
}

func TestWorkflowPMErrorPreservesSpecCandidate(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	longSpec := "以下是完整的 UI 优化需求规格摘要：1. 精简页头工具栏并提升层级清晰度；2. 为多角色工作流增加自动聚焦活跃频道与实时进展面板；3. 侧栏与首页卡片展示当前角色、耗时、工具调用数与最新进度播报；4. 建议档位：parallel 并发档，分基础件与各页面并行落地。"

	s := newTestWorkflowServer(t, root, &roleHookFactory{
		onStart: func(opts StreamStartOpts) StreamSession {
			bs := &blockingTestSession{sid: "sid-pm", workDir: opts.WorkDir, alive: true, cb: opts.CB}
			bs.onTurn = func(ctx context.Context, _ string, cb StreamCallbacks) (StreamTurnResult, error) {
				cb.OnMsg(WorkflowMsg{ID: "m-spec", Role: "assistant", Text: longSpec, At: time.Now().UnixMilli()})
				return StreamTurnResult{SessionID: "sid-pm", IsError: true, Error: "agy 连续 4 次命令被拒"}, nil
			}
			return bs
		},
	})

	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{Project: "demo-app", Prompt: "全面优化 UI"})
	if err != nil {
		t.Fatalf("createTask: %v", err)
	}
	waitFor(t, func() bool {
		cur, _ := s.workflows.store.get(task.ID)
		return cur != nil && cur.Status == wfTaskAwaitingConfirm
	}, "pm errored to awaiting_confirm")

	cur, _ := s.workflows.store.get(task.ID)
	if cur.SpecSummary != longSpec {
		t.Fatalf("SpecSummary = %q, want preserved PM spec", cur.SpecSummary)
	}
	if cur.SuggestedTier != wfTierParallel {
		t.Fatalf("SuggestedTier = %q, want %q", cur.SuggestedTier, wfTierParallel)
	}
}

func TestWorkflowResumePlanningReusesArchitectSession(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	archStarted := make(chan struct{}, 2)
	var mu sync.Mutex
	var archResumes []string
	archCalls := 0

	s := newTestWorkflowServer(t, root, &roleHookFactory{
		onStart: func(opts StreamStartOpts) StreamSession {
			sid := opts.ResumeID
			if sid == "" {
				sid = "sid-" + opts.Role + "-orig"
			}
			if opts.Role == wfRoleArchitect {
				mu.Lock()
				archResumes = append(archResumes, opts.ResumeID)
				mu.Unlock()
			}
			bs := &blockingTestSession{sid: sid, workDir: opts.WorkDir, alive: true, cb: opts.CB}
			if opts.Role == wfRolePM {
				bs.onTurn = func(context.Context, string, StreamCallbacks) (StreamTurnResult, error) {
					return StreamTurnResult{SessionID: sid, Text: "已确认规格"}, nil
				}
				return bs
			}
			bs.onTurn = func(ctx context.Context, text string, _ StreamCallbacks) (StreamTurnResult, error) {
				mu.Lock()
				archCalls++
				n := archCalls
				mu.Unlock()
				if n == 1 {
					archStarted <- struct{}{}
					<-ctx.Done()
					return StreamTurnResult{SessionID: sid, IsError: true, Error: ctx.Err().Error()}, ctx.Err()
				}
				nonce, err := extractNonceFromPrompt(text)
				if err != nil {
					return StreamTurnResult{SessionID: sid, IsError: true, Error: err.Error()}, err
				}
				return StreamTurnResult{
					SessionID: sid,
					Text: "<wf-plan>\n" +
						`{"nonce":"` + nonce + `","summary":"续跑方案","architecture":"# Arch","features":[{"id":"f1","title":"特性1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"单元1","brief":"实现1","acceptance":["ok"],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}` +
						"\n</wf-plan>",
				}, nil
			}
			return bs
		},
	})

	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{Project: "demo-app", Prompt: "测试续跑"})
	if err != nil {
		t.Fatalf("createTask: %v", err)
	}
	waitFor(t, func() bool {
		cur, _ := s.workflows.store.get(task.ID)
		return cur != nil && cur.Status == wfTaskAwaitingConfirm
	}, "pm ready")
	cur, _ := s.workflows.store.get(task.ID)
	if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: cur.SpecSummary, Tier: wfTierStandard}); err != nil {
		t.Fatalf("confirmSpec: %v", err)
	}
	waitSignal(t, archStarted, "archStarted")

	if _, err := s.workflows.controlTask(task.ID, "pause"); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if _, err := s.workflows.controlTask(task.ID, "resume"); err != nil {
		t.Fatalf("resume: %v", err)
	}

	waitFor(t, func() bool {
		latest, _ := s.workflows.store.get(task.ID)
		return latest != nil && latest.Status == wfTaskAwaitingPlanApproval && len(latest.Units) == 1
	}, "resumed architect produced plan")

	mu.Lock()
	got := append([]string(nil), archResumes...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "" || got[1] != "sid-architect-orig" {
		t.Fatalf("architect resume IDs = %v, want ['', 'sid-architect-orig']", got)
	}
}

func TestWorkflowQueueThenInterruptAndSubagentQuiesce(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	turn1Started := make(chan struct{}, 2)
	var mu sync.Mutex
	archCalls := 0

	s := newTestWorkflowServer(t, root, &roleHookFactory{
		onStart: func(opts StreamStartOpts) StreamSession {
			sid := opts.ResumeID
			if sid == "" {
				sid = "sid-" + opts.Role + "-" + randHexStr(4)
			}
			bs := &blockingTestSession{
				sid:     sid,
				workDir: opts.WorkDir,
				alive:   true,
				cb:      opts.CB,
				turnSem: make(chan struct{}, 1),
				done:    make(chan struct{}),
			}
			if opts.Role == wfRolePM {
				bs.onTurn = func(context.Context, string, StreamCallbacks) (StreamTurnResult, error) {
					return StreamTurnResult{SessionID: sid, Text: "完整规格"}, nil
				}
				return bs
			}
			bs.onTurn = func(ctx context.Context, text string, cb StreamCallbacks) (StreamTurnResult, error) {
				mu.Lock()
				archCalls++
				n := archCalls
				mu.Unlock()
				if n == 1 {
					cb.OnSubagents([]WorkflowSubagent{{ID: "sub-a", Name: "Explore", Description: "扫描 UI", Status: "running", StartedAt: time.Now().UnixMilli()}})
					turn1Started <- struct{}{}
					<-ctx.Done()
					return StreamTurnResult{SessionID: sid, IsError: true, Error: ctx.Err().Error()}, ctx.Err()
				}
				nonce, err := extractNonceFromPrompt(text)
				if err != nil {
					return StreamTurnResult{SessionID: sid, IsError: true, Error: err.Error()}, err
				}
				return StreamTurnResult{
					SessionID: sid,
					Text: "<wf-plan>\n" +
						`{"nonce":"` + nonce + `","summary":"打断后收敛方案","architecture":"# Arch","features":[{"id":"f1","title":"特性1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"单元1","brief":"实现1","acceptance":["ok"],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}` +
						"\n</wf-plan>",
				}, nil
			}
			return bs
		},
	})

	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{Project: "demo-app", Prompt: "测试排队再打断"})
	if err != nil {
		t.Fatalf("createTask: %v", err)
	}
	waitFor(t, func() bool {
		cur, _ := s.workflows.store.get(task.ID)
		return cur != nil && cur.Status == wfTaskAwaitingConfirm
	}, "pm ready")
	cur, _ := s.workflows.store.get(task.ID)
	if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: cur.SpecSummary, Tier: wfTierStandard}); err != nil {
		t.Fatalf("confirmSpec: %v", err)
	}
	waitSignal(t, turn1Started, "turn1Started")
	waitFor(t, func() bool {
		latest, _ := s.workflows.store.get(task.ID)
		return latest != nil && len(latest.ChannelSubagents["architect"]) == 1 && latest.ChannelSubagents["architect"][0].Status == "running"
	}, "running architect subagent recorded")

	// 先发 queue（会阻塞在 turnSem 上），再发 interrupt 催促收尾：两个旧 turn 均应被静默取消，不能报错或卡死规划
	if _, err := s.workflows.sendChannelMessageWithMode(task.ID, "architect", "本轮后顺便看下测试", "queue"); err != nil {
		t.Fatalf("queue msg: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if _, err := s.workflows.sendChannelMessageWithMode(task.ID, "architect", "立刻收敛输出方案", "interrupt"); err != nil {
		t.Fatalf("interrupt after queue: %v", err)
	}

	waitFor(t, func() bool {
		latest, _ := s.workflows.store.get(task.ID)
		return latest != nil && latest.Status == wfTaskAwaitingPlanApproval && len(latest.Units) == 1
	}, "plan produced cleanly after queue+interrupt")

	finalTask, _ := s.workflows.store.get(task.ID)
	if finalTask.LastError != "" {
		t.Fatalf("expected no LastError after queue+interrupt, got %q", finalTask.LastError)
	}
	for _, sa := range finalTask.ChannelSubagents["architect"] {
		if sa.Status == "running" {
			t.Fatalf("expected architect subagent quiesced after interrupt/completion, got %+v", sa)
		}
	}
}

func TestWorkflowReplanGateAndFailureRecovery(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	var mu sync.Mutex
	var idleSess *blockingTestSession
	var freshPromptSeen string
	archStartCount := 0
	failNextPlan := false

	s := newTestWorkflowServer(t, root, &roleHookFactory{
		onStart: func(opts StreamStartOpts) StreamSession {
			sid := opts.ResumeID
			if sid == "" {
				sid = "sid-" + opts.Role + "-" + randHexStr(4)
			}
			bs := &blockingTestSession{
				sid:     sid,
				workDir: opts.WorkDir,
				alive:   true,
				cb:      opts.CB,
				turnSem: make(chan struct{}, 1),
				done:    make(chan struct{}),
			}
			if opts.Role == wfRolePM {
				bs.onTurn = func(context.Context, string, StreamCallbacks) (StreamTurnResult, error) {
					return StreamTurnResult{SessionID: sid, Text: "已对齐规格"}, nil
				}
				return bs
			}
			mu.Lock()
			archStartCount++
			startNo := archStartCount
			if startNo == 1 {
				idleSess = bs
			}
			mu.Unlock()
			bs.onTurn = func(ctx context.Context, text string, _ StreamCallbacks) (StreamTurnResult, error) {
				mu.Lock()
				shouldFail := failNextPlan
				mu.Unlock()
				if shouldFail {
					return StreamTurnResult{SessionID: sid, IsError: true, Error: "模拟重规划失败"}, errors.New("模拟重规划失败")
				}
				if opts.ResumeID == "" && startNo > 1 {
					mu.Lock()
					freshPromptSeen = text
					mu.Unlock()
				}
				nonce, err := extractNonceFromPrompt(text)
				if err != nil {
					return StreamTurnResult{SessionID: sid, IsError: true, Error: err.Error()}, err
				}
				return StreamTurnResult{
					SessionID: sid,
					Text: "<wf-plan>\n" +
						`{"nonce":"` + nonce + `","summary":"初始方案","architecture":"# Arch","features":[{"id":"f1","title":"特性1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"单元1","brief":"实现1","acceptance":["ok"],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}` +
						"\n</wf-plan>",
				}, nil
			}
			return bs
		},
	})

	// 1. intake/awaiting_confirm 暂停后严禁绕过需求确认门禁直接 replan
	task1, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{Project: "demo-app", Prompt: "不能绕过门禁"})
	if err != nil {
		t.Fatalf("createTask: %v", err)
	}
	waitFor(t, func() bool {
		cur, _ := s.workflows.store.get(task1.ID)
		return cur != nil && cur.Status == wfTaskAwaitingConfirm
	}, "task1 awaiting_confirm")
	if _, err := s.workflows.controlTask(task1.ID, "pause"); err != nil {
		t.Fatalf("pause task1: %v", err)
	}
	if _, err := s.workflows.sendChannelMessageWithMode(task1.ID, "architect", "绕过需求确认直接规划", "replan"); err == nil {
		t.Fatalf("expected replan rejected for paused task before spec confirmation")
	}

	// 2. 正常确认进入规划并产出有效方案后：空闲会话 replan 不应收到 SIGINT，且重规划失败应回退到 awaiting_plan_approval 保留原方案
	if _, err := s.workflows.controlTask(task1.ID, "resume"); err != nil {
		t.Fatalf("resume task1: %v", err)
	}
	cur1, _ := s.workflows.store.get(task1.ID)
	if _, err := s.workflows.confirmSpec(task1.ID, ConfirmSpecReq{ExpectedVersion: cur1.Version, SpecText: "完整需求规格正文", Tier: wfTierStandard}); err != nil {
		t.Fatalf("confirmSpec: %v", err)
	}
	waitFor(t, func() bool {
		latest, _ := s.workflows.store.get(task1.ID)
		return latest != nil && latest.Status == wfTaskAwaitingPlanApproval && len(latest.Units) == 1
	}, "initial plan awaiting approval")

	beforeReplan, _ := s.workflows.store.get(task1.ID)
	origDigest := beforeReplan.PlanDigest
	mu.Lock()
	failNextPlan = true
	sIdle := idleSess
	mu.Unlock()

	if _, err := s.workflows.sendChannelMessageWithMode(task1.ID, "architect", "按意见重拆", "replan"); err != nil {
		t.Fatalf("replan: %v", err)
	}
	if sIdle != nil && sIdle.interrupts.Load() != 0 {
		t.Fatalf("idle architect session should not receive Interrupt() on replan, got %d", sIdle.interrupts.Load())
	}
	waitFor(t, func() bool {
		latest, _ := s.workflows.store.get(task1.ID)
		return latest != nil && latest.Status == wfTaskAwaitingPlanApproval && strings.Contains(latest.LastError, "模拟重规划失败")
	}, "failed replan restores awaiting_plan_approval")

	afterFail, _ := s.workflows.store.get(task1.ID)
	if afterFail.PlanDigest != origDigest || len(afterFail.Units) != 1 {
		t.Fatalf("expected original plan preserved after failed replan, digest=%s units=%d", afterFail.PlanDigest, len(afterFail.Units))
	}

	// 3. 模拟会话失效后再次 replan：fresh session 必须收到完整 buildArchitectPlanPrompt（含 hintPaths/suggestedTests 字段与原规格）
	mu.Lock()
	failNextPlan = false
	mu.Unlock()
	_, _ = s.workflows.store.update(task1.ID, 0, func(t *WorkflowTask) error {
		t.ArchitectSessionID = ""
		for _, r := range t.Runs {
			if r.Role == wfRoleArchitect {
				r.NativeSessionID = ""
			}
		}
		return nil
	})
	if _, err := s.workflows.sendChannelMessageWithMode(task1.ID, "architect", "再试一次重规划", "replan"); err != nil {
		t.Fatalf("replan fresh: %v", err)
	}
	waitFor(t, func() bool {
		latest, _ := s.workflows.store.get(task1.ID)
		return latest != nil && latest.Status == wfTaskAwaitingPlanApproval && latest.LastError == ""
	}, "fresh replan succeeded")

	mu.Lock()
	gotPrompt := freshPromptSeen
	mu.Unlock()
	if !strings.Contains(gotPrompt, "完整需求规格正文") || !strings.Contains(gotPrompt, "suggestedTests") {
		t.Fatalf("expected fresh replan prompt to include full spec and schema, got: %s", oneLine(gotPrompt, 200))
	}
}

func TestWorkflowPMInterruptBeforeSessionAndShortPreambleSafety(t *testing.T) {
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	pm1Started := make(chan struct{}, 2)
	var mu sync.Mutex
	var pm2Prompt string
	pmCalls := 0

	s := newTestWorkflowServer(t, root, &roleHookFactory{
		onStart: func(opts StreamStartOpts) StreamSession {
			bs := &blockingTestSession{
				sid:     "", // 首轮尚未拿到 sessionID
				workDir: opts.WorkDir,
				alive:   true,
				cb:      opts.CB,
				turnSem: make(chan struct{}, 1),
				done:    make(chan struct{}),
			}
			bs.onTurn = func(ctx context.Context, text string, cb StreamCallbacks) (StreamTurnResult, error) {
				mu.Lock()
				pmCalls++
				n := pmCalls
				mu.Unlock()
				if n == 1 {
					pm1Started <- struct{}{}
					<-ctx.Done()
					return StreamTurnResult{IsError: true, Error: ctx.Err().Error()}, ctx.Err()
				}
				mu.Lock()
				pm2Prompt = text
				mu.Unlock()
				// 输出一句简短开场白然后报错，不能覆盖原始需求
				cb.OnMsg(WorkflowMsg{ID: "m-short", Role: "assistant", Text: "先只读了解下仓库。", At: time.Now().UnixMilli()})
				return StreamTurnResult{IsError: true, Error: "模拟短开场白后失败"}, nil
			}
			return bs
		},
	})

	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{Project: "demo-app", Prompt: "实现全新全局看板页面"})
	if err != nil {
		t.Fatalf("createTask: %v", err)
	}
	waitSignal(t, pm1Started, "pm1Started")

	if _, err := s.workflows.sendChannelMessageWithMode(task.ID, "pm", "补充：支持按项目筛选", "interrupt"); err != nil {
		t.Fatalf("interrupt pm before sid: %v", err)
	}
	waitFor(t, func() bool {
		cur, _ := s.workflows.store.get(task.ID)
		return cur != nil && cur.Status == wfTaskAwaitingConfirm && cur.LastError != ""
	}, "pm2 errored to awaiting_confirm")

	mu.Lock()
	gotPM2 := pm2Prompt
	mu.Unlock()
	if !strings.Contains(gotPM2, "实现全新全局看板页面") || !strings.Contains(gotPM2, "补充：支持按项目筛选") {
		t.Fatalf("expected interrupted PM turn without sessionID to keep initial prompt + supplement, got: %q", gotPM2)
	}
	cur, _ := s.workflows.store.get(task.ID)
	if cur.SpecSummary != "" {
		t.Fatalf("short preamble should NOT populate SpecSummary, got %q", cur.SpecSummary)
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timeout waiting for %s", desc)
	}
}

type roleHookFactory struct {
	onStart func(opts StreamStartOpts) StreamSession
}

func (f *roleHookFactory) StartStream(_ context.Context, opts StreamStartOpts) (StreamSession, error) {
	return f.onStart(opts), nil
}

func (f *roleHookFactory) RunHeadlessJSON(context.Context, HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	return HeadlessReviewOutput{}, nil
}

func extractNonceFromPrompt(prompt string) (string, error) {
	const marker = `nonce 必须原样填 "`
	idx := strings.Index(prompt, marker)
	if idx < 0 {
		return "", errors.New("nonce marker not found in prompt")
	}
	rest := prompt[idx+len(marker):]
	end := strings.Index(rest, `"`)
	if end <= 0 {
		return "", errors.New("nonce end quote not found in prompt")
	}
	return rest[:end], nil
}
