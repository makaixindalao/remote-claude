package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type blockingTestSession struct {
	mu      sync.Mutex
	sid     string
	workDir string
	alive   bool
	cb      StreamCallbacks
	started chan struct{}
	release chan struct{}
	onTurn  func(ctx context.Context, text string, cb StreamCallbacks) (StreamTurnResult, error)
}

func (b *blockingTestSession) SessionID() string { return b.sid }
func (b *blockingTestSession) WorkDir() string   { return b.workDir }
func (b *blockingTestSession) Alive() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.alive
}
func (b *blockingTestSession) Interrupt() error { return nil }
func (b *blockingTestSession) Close() error {
	b.mu.Lock()
	b.alive = false
	b.mu.Unlock()
	return nil
}
func (b *blockingTestSession) SendTurn(ctx context.Context, text string) (StreamTurnResult, error) {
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
