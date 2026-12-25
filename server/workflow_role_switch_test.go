package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// switchFactory 记录每次启动 / 每轮收到的内容；hang(opts, turn) 为真的那一轮一直卡到被停下。
type switchFactory struct {
	mu       sync.Mutex
	starts   []StreamStartOpts
	prompts  []string
	closed   int
	running  chan struct{}
	hang     func(opts StreamStartOpts, start int) bool
	reply    func(opts StreamStartOpts, text string) string
	headless func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error)
}

func newSwitchFactory(hang func(StreamStartOpts, int) bool) *switchFactory {
	return &switchFactory{running: make(chan struct{}, 32), hang: hang}
}

func (f *switchFactory) StartStream(_ context.Context, opts StreamStartOpts) (StreamSession, error) {
	f.mu.Lock()
	f.starts = append(f.starts, opts)
	n := len(f.starts)
	f.mu.Unlock()
	sid := firstNonEmpty(opts.ResumeID, "sid-"+opts.Role+"-"+randHexStr(4))
	bs := &blockingTestSession{sid: sid, workDir: opts.WorkDir, alive: true, cb: opts.CB}
	bs.onTurn = func(ctx context.Context, text string, cb StreamCallbacks) (StreamTurnResult, error) {
		f.mu.Lock()
		f.prompts = append(f.prompts, text)
		f.mu.Unlock()
		if f.hang != nil && f.hang(opts, n) {
			cb.OnMsg(WorkflowMsg{ID: "m-" + randHexStr(4), Role: "assistant", Agent: normAgent(opts.Endpoint.Agent), Text: "做到一半", At: time.Now().UnixMilli()})
			f.running <- struct{}{}
			<-ctx.Done()
			return StreamTurnResult{SessionID: sid, IsError: true, Error: ctx.Err().Error()}, ctx.Err()
		}
		out := "完成"
		if f.reply != nil {
			out = f.reply(opts, text)
		}
		cb.OnMsg(WorkflowMsg{ID: "m-" + randHexStr(4), Role: "assistant", Agent: normAgent(opts.Endpoint.Agent), Text: out, At: time.Now().UnixMilli()})
		return StreamTurnResult{SessionID: sid, Text: out}, nil
	}
	return bs, nil
}

func (f *switchFactory) RunHeadlessJSON(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	if f.headless != nil {
		return f.headless(ctx, opts)
	}
	return mockApproveHeadlessJSON(opts), nil
}

func (f *switchFactory) snapshot() ([]StreamStartOpts, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]StreamStartOpts(nil), f.starts...), append([]string(nil), f.prompts...)
}

func putSwitchTask(t *testing.T, s *Server, status string, units ...*WorkflowUnit) *WorkflowTask {
	t.Helper()
	cfg := defaultWorkflowPreset()
	cfg.PM = RoleEndpoint{Agent: agentClaude, Model: "opus", Effort: "high", PermissionMode: "plan"}
	cfg.Developer = RoleEndpoint{Agent: agentClaude, Model: "opus", Effort: "high", PermissionMode: "acceptEdits"}
	task, err := s.workflows.store.put(&WorkflowTask{
		ID: "wf-switch", ShortID: "sw01", Project: "demo", ProjectPath: t.TempDir(), Status: status,
		RoleConfig: cfg, Messages: map[string][]WorkflowMsg{}, Units: units,
	})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

type turnOutcome struct {
	res StreamTurnResult
	err error
}

func startPMTurn(h *workflowHub, task *WorkflowTask, prompt string) <-chan turnOutcome {
	ch := make(chan turnOutcome, 1)
	go func() {
		res, err := h.sendTurnManaged(context.Background(), task, "pm", wfRolePM, "", task.ProjectPath, task.PMSessionID, task.RoleConfig.PM, prompt)
		ch <- turnOutcome{res, err}
	}()
	return ch
}

func waitTurn(t *testing.T, ch <-chan turnOutcome) StreamTurnResult {
	t.Helper()
	select {
	case o := <-ch:
		if o.err != nil || o.res.IsError {
			t.Fatalf("turn failed: %v %s", o.err, o.res.Error)
		}
		return o.res
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not finish after switching")
	}
	return StreamTurnResult{}
}

// 正在执行时只换模型：当前这轮马上停下，用新模型续接同一个会话把活做完，调用方看到的是一次正常完成。
func TestRoleSwitch_ModelChangeMidTurnResumesSameSession(t *testing.T) {
	f := newSwitchFactory(func(_ StreamStartOpts, n int) bool { return n == 1 })
	s := newTestWorkflowServer(t, t.TempDir(), f)
	h := s.workflows
	task := putSwitchTask(t, s, wfTaskIntake)
	ch := startPMTurn(h, task, "梳理需求")
	waitSignal(t, f.running, "first turn")

	if _, err := h.updateTaskRoles(task.ID, WorkflowRolesPatch{PM: &RoleEndpoint{Agent: agentClaude, Model: "sonnet", Effort: "high", PermissionMode: "plan"}}); err != nil {
		t.Fatal(err)
	}
	if res := waitTurn(t, ch); res.Text != "完成" {
		t.Fatalf("unexpected result %q", res.Text)
	}
	starts, prompts := f.snapshot()
	if len(starts) != 2 || starts[1].Endpoint.Model != "sonnet" || !strings.HasPrefix(starts[1].ResumeID, "sid-pm-") {
		t.Fatalf("want one restart on sonnet resuming the old session, got %d starts, last=%+v", len(starts), starts[len(starts)-1].Endpoint)
	}
	if !strings.Contains(prompts[1], "梳理需求") || !strings.Contains(prompts[1], "更换了 CLI 或模型") || strings.Contains(prompts[1], "交接说明") {
		t.Fatalf("resumed prompt should repeat the request without a handover, got %q", prompts[1])
	}
	cur, _ := h.store.get(task.ID)
	found := false
	for _, m := range cur.Messages["pm"] {
		found = found || (m.Role == "system" && strings.Contains(m.Text, "sonnet"))
	}
	if !found {
		t.Fatal("the channel should say which model took over")
	}
}

// 正在执行时换 CLI：旧会话 ID 不能传给新 CLI，新会话要带上之前的对话。
func TestRoleSwitch_CLIChangeMidTurnHandsOver(t *testing.T) {
	f := newSwitchFactory(func(_ StreamStartOpts, n int) bool { return n == 1 })
	s := newTestWorkflowServer(t, t.TempDir(), f)
	h := s.workflows
	task := putSwitchTask(t, s, wfTaskAwaitingConfirm)
	h.appendMsg(task.ID, "pm", WorkflowMsg{ID: "u0", Role: "user", Author: "你", Text: "要支持导出"})
	h.appendMsg(task.ID, "pm", WorkflowMsg{ID: "a0", Role: "assistant", Author: roleDisplayName(wfRolePM), Agent: agentClaude, Text: "规格：导出 CSV [WF_DONE:old]"})
	ch := startPMTurn(h, task, "再加上 Excel")
	waitSignal(t, f.running, "first turn")

	if _, err := h.updateTaskRoles(task.ID, WorkflowRolesPatch{PM: &RoleEndpoint{Agent: agentCodex, Model: "gpt-6.3-astra", Effort: "high"}}); err != nil {
		t.Fatal(err)
	}
	waitTurn(t, ch)
	starts, prompts := f.snapshot()
	if len(starts) != 2 || starts[1].Endpoint.Agent != agentCodex || starts[1].ResumeID != "" {
		t.Fatalf("want a fresh codex session, got %d starts, last=%+v resume=%q", len(starts), starts[len(starts)-1].Endpoint, starts[len(starts)-1].ResumeID)
	}
	p := prompts[1]
	for _, want := range []string{"交接说明", "要支持导出", "规格：导出 CSV", "做到一半", "再加上 Excel"} {
		if !strings.Contains(p, want) {
			t.Fatalf("handover prompt misses %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "WF_DONE:old") {
		t.Fatal("stale done tokens must not leak into the handover")
	}
	cur, _ := h.store.get(task.ID)
	if cur.PMSessionID != starts[1].ResumeID && !strings.HasPrefix(cur.PMSessionID, "sid-pm-") {
		t.Fatalf("PM session should now be the codex one, got %q", cur.PMSessionID)
	}
}

// 空闲时换模型：存活的旧会话不能再被复用（原来的缺陷：只比对 CLI 和权限，换模型后一直用旧进程）。
func TestRoleSwitch_IdleSessionRebuiltOnNextTurn(t *testing.T) {
	f := newSwitchFactory(nil)
	s := newTestWorkflowServer(t, t.TempDir(), f)
	h := s.workflows
	task := putSwitchTask(t, s, wfTaskAwaitingConfirm)
	first := waitTurn(t, startPMTurn(h, task, "一"))
	task, _ = h.store.get(task.ID)
	waitTurn(t, startPMTurn(h, task, "二"))
	if starts, _ := f.snapshot(); len(starts) != 1 {
		t.Fatalf("unchanged config must reuse the session, got %d starts", len(starts))
	}
	for i, ep := range []RoleEndpoint{
		{Agent: agentClaude, Model: "sonnet", Effort: "high", PermissionMode: "plan"},
		{Agent: agentClaude, Model: "sonnet", Effort: "low", PermissionMode: "plan"},
	} {
		if _, err := h.updateTaskRoles(task.ID, WorkflowRolesPatch{PM: &ep}); err != nil {
			t.Fatal(err)
		}
		task, _ = h.store.get(task.ID)
		waitTurn(t, startPMTurn(h, task, "三"))
		starts, _ := f.snapshot()
		if len(starts) != i+2 || starts[i+1].Endpoint.Model != ep.Model || starts[i+1].Endpoint.Effort != ep.Effort || starts[i+1].ResumeID != first.SessionID {
			t.Fatalf("change %d should rebuild and resume, got %d starts, last=%+v", i, len(starts), starts[len(starts)-1])
		}
	}
}

// 排队等着执行时换了配置：轮到它时直接用新的，不会先用旧的跑一次。
func TestRoleSwitch_StaleSnapshotUsesLatestConfig(t *testing.T) {
	f := newSwitchFactory(nil)
	s := newTestWorkflowServer(t, t.TempDir(), f)
	h := s.workflows
	old := putSwitchTask(t, s, wfTaskIntake)
	if _, err := h.updateTaskRoles(old.ID, WorkflowRolesPatch{PM: &RoleEndpoint{Agent: agentAgy, Effort: "high", PermissionMode: "plan"}}); err != nil {
		t.Fatal(err)
	}
	waitTurn(t, startPMTurn(h, old, "用旧快照发起"))
	if starts, _ := f.snapshot(); len(starts) != 1 || starts[0].Endpoint.Agent != agentAgy {
		t.Fatalf("queued turn should start on the new CLI, got %+v", starts[0].Endpoint)
	}
}

// 没改到的角色不受影响：换别的角色、原样保存都不打断正在执行的轮次。设置页同步则和任务里直接改一样立刻生效。
func TestRoleSwitch_OnlyAffectedRoleInterrupted(t *testing.T) {
	f := newSwitchFactory(func(_ StreamStartOpts, n int) bool { return n == 1 })
	s := newTestWorkflowServer(t, t.TempDir(), f)
	h := s.workflows
	task := putSwitchTask(t, s, wfTaskIntake)
	ch := startPMTurn(h, task, "梳理需求")
	waitSignal(t, f.running, "first turn")

	if _, err := h.updateTaskRoles(task.ID, WorkflowRolesPatch{Developer: &RoleEndpoint{Agent: agentCodex, Effort: "high"}}); err != nil {
		t.Fatal(err)
	}
	cur, _ := h.store.get(task.ID)
	if n := h.syncActiveWorkflowPresets("", cur.RoleConfig); n != 1 {
		t.Fatalf("synced %d tasks", n)
	}
	select {
	case o := <-ch:
		t.Fatalf("PM turn must keep running, ended with %+v", o)
	case <-time.After(150 * time.Millisecond):
	}

	next := cur.RoleConfig.clone()
	next.PM.Model = "sonnet"
	if n := h.syncActiveWorkflowPresets("", next); n != 1 {
		t.Fatalf("synced %d tasks", n)
	}
	waitTurn(t, ch)
	if starts, _ := f.snapshot(); len(starts) != 2 || starts[1].Endpoint.Model != "sonnet" {
		t.Fatal("saving settings should switch the running turn")
	}
}

// 无头调用（审查、终验等）：换配置就停掉重跑；审查员被停用则直接退出。
func TestRoleSwitch_HeadlessRestartAndWithdraw(t *testing.T) {
	var mu sync.Mutex
	var used []RoleEndpoint
	running := make(chan struct{}, 8)
	f := newSwitchFactory(nil)
	f.headless = func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
		mu.Lock()
		used = append(used, opts.Endpoint)
		mu.Unlock()
		if opts.Endpoint.Model == "fast" {
			return mockApproveHeadlessJSON(opts), nil
		}
		running <- struct{}{}
		<-ctx.Done()
		return HeadlessReviewOutput{}, ctx.Err()
	}
	s := newTestWorkflowServer(t, t.TempDir(), f)
	h := s.workflows
	task := putSwitchTask(t, s, wfTaskExecuting)
	run := func(slot ReviewerSlot) <-chan error {
		ch := make(chan error, 1)
		go func() {
			_, _, err := h.runRoleHeadless(context.Background(), task, pickReviewer(slot.ID), HeadlessReviewOpts{Endpoint: slot.Role}, nil)
			ch <- err
		}()
		waitSignal(t, running, "headless "+slot.ID)
		return ch
	}
	wait := func(ch <-chan error) error {
		select {
		case err := <-ch:
			return err
		case <-time.After(3 * time.Second):
			t.Fatal("headless call did not react")
			return nil
		}
	}
	slots := task.RoleConfig.enabledReviewers()
	first, second := run(slots[0]), run(slots[1])
	revs := append([]ReviewerSlot(nil), task.RoleConfig.Reviewers...)
	revs[0].Role.Model = "fast"
	revs[1].Enabled = false
	if _, err := h.updateTaskRoles(task.ID, WorkflowRolesPatch{Reviewers: revs}); err != nil {
		t.Fatal(err)
	}
	if err := wait(first); err != nil {
		t.Fatalf("switched reviewer should finish on the new model: %v", err)
	}
	if err := wait(second); !errors.Is(err, errRoleWithdrawn) {
		t.Fatalf("disabled reviewer: want errRoleWithdrawn, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(used) != 3 || used[2].Model != "fast" {
		t.Fatalf("unexpected calls: %+v", used)
	}
}

// 因为原来的 CLI / 模型出错而停下的单元：换掉出错的角色就自动重新排队，其余停着的不动。
func TestRoleSwitch_RequeuesUnitsFailedOnOldModel(t *testing.T) {
	override := &RoleEndpoint{Agent: agentAgy, PermissionMode: "accept-edits"}
	units := func() []*WorkflowUnit {
		return []*WorkflowUnit{
			{ID: "code", Status: wfUnitRunnerError, FailedPhase: "coding", LastError: "程序员执行失败: 额度用完", DevSessionID: "old"},
			{ID: "own", Status: wfUnitRunnerError, FailedPhase: "coding", LastError: "程序员执行失败", DevOverride: override, DevSessionID: "own"},
			{ID: "human", Status: wfUnitWaitingHuman, FailedPhase: "coding", LastError: "提交失败"},
			{ID: "taken", Status: wfUnitRunnerError, FailedPhase: "coding", HumanTakeover: true},
			{ID: "arb", Status: wfUnitRunnerError, FailedPhase: "reviewing", LastError: "架构师重设仲裁失败: x"},
			{ID: "rev", Status: wfUnitRunnerError, FailedPhase: "reviewing", LastError: "审查员执行失败: x"},
		}
	}
	base := defaultWorkflowPreset()
	base.Developer = RoleEndpoint{Agent: agentClaude, Model: "opus", PermissionMode: "acceptEdits"}
	dev, arch, rev := base.clone(), base.clone(), base.clone()
	dev.Developer = RoleEndpoint{Agent: agentCodex, PermissionMode: "approve-for-me"}
	arch.Architect.Model = "opus"
	rev.Reviewers[0].Role.Model = "other"
	for name, c := range map[string]struct {
		cfg    WorkflowPresetConfig
		status string
		want   string
	}{
		"developer": {dev, wfTaskExecuting, "code"},
		"architect": {arch, wfTaskExecuting, "arb"},
		"reviewer":  {rev, wfTaskExecuting, "arb,rev"},
		"unchanged": {base, wfTaskExecuting, ""},
		"paused":    {dev, wfTaskPaused, ""},
	} {
		task := &WorkflowTask{Status: c.status, RoleConfig: c.cfg, Units: units()}
		requeueAfterRoleChange(task, base)
		var got []string
		for _, u := range task.Units {
			if u.Status == wfUnitQueued {
				got = append(got, u.ID)
			}
		}
		if strings.Join(got, ",") != c.want {
			t.Errorf("%s: requeued %v, want %q", name, got, c.want)
		}
	}
}

// 从接口到落地走一遍：编码中把程序员换成另一个 CLI，审查中给审查员换模型，任务照常走到待合入。
func TestRoleSwitch_EndToEndThroughAPI(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	f := newSwitchFactory(func(o StreamStartOpts, _ int) bool {
		return o.Role == wfRoleDeveloper && normAgent(o.Endpoint.Agent) == agentClaude
	})
	f.reply = func(o StreamStartOpts, text string) string {
		switch o.Role {
		case wfRoleArchitect:
			nonce, _ := extractNonceFromPrompt(text)
			return testPlanBlock(nonce, 1)
		case wfRoleDeveloper:
			_ = os.WriteFile(filepath.Join(o.WorkDir, "a.txt"), []byte("ok\n"), 0o644)
			return "改好了 [WF_DONE:" + extractPromptToken(text, "[WF_DONE:", "]") + "]"
		}
		return "规格"
	}
	reviewing := make(chan struct{}, 8)
	f.headless = func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
		if opts.Schema == wfReviewSchemaJSON && opts.Endpoint.Model == "slow" {
			reviewing <- struct{}{}
			<-ctx.Done()
			return HeadlessReviewOutput{}, ctx.Err()
		}
		return mockApproveHeadlessJSON(opts), nil
	}
	s := newTestWorkflowServer(t, rcRoot, f)
	h := s.workflows
	put := func(id, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPut, "/api/workflows/"+id+"/roles", strings.NewReader(body))
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		s.handleWorkflowRoles(w, r)
		return w
	}

	preset := defaultWorkflowPreset()
	preset.PM = RoleEndpoint{Agent: agentClaude, PermissionMode: "plan"}
	preset.RequirePlanApproval = false
	preset.Reviewers = []ReviewerSlot{{ID: "r1", Name: "审查员", Enabled: true, Role: RoleEndpoint{Agent: agentCodex, Model: "slow", PermissionMode: "read-only"}}}
	task, err := h.createTask(context.Background(), CreateWorkflowReq{Project: "demo-app", Prompt: "写 a.txt", RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	get := func() *WorkflowTask { cur, _ := h.store.get(task.ID); return cur }
	waitFor(t, func() bool { return get().Status == wfTaskAwaitingConfirm }, "awaiting_confirm")
	if _, err := h.confirmSpec(task.ID, ConfirmSpecReq{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.running:
	case <-time.After(10 * time.Second):
		t.Fatal("developer did not start")
	}

	if w := put(task.ID, `{"developer":{"agent":"codex","permissionMode":"read-only"}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("read-only developer must be rejected, got %d", w.Code)
	}
	if w := put("wf-missing", `{"pm":{"agent":"codex"}}`); w.Code != http.StatusNotFound {
		t.Fatalf("missing task: got %d", w.Code)
	}
	if w := put(task.ID, `{}`); w.Code != http.StatusBadRequest {
		t.Fatalf("empty patch: got %d", w.Code)
	}
	if w := put(task.ID, `{"developer":{"agent":"codex","model":"gpt-6.3-astra","permissionMode":"full-access"}}`); w.Code != http.StatusOK {
		t.Fatalf("switch developer: %d %s", w.Code, w.Body)
	}
	select {
	case <-reviewing:
	case <-time.After(10 * time.Second):
		t.Fatalf("unit did not reach review on the new developer: %+v", get().Units[0])
	}
	if u := get().Units[0]; !strings.HasPrefix(u.DevSessionID, "sid-developer-") || u.CurrentRound != 1 {
		t.Fatalf("switch must stay within round 1: round=%d sid=%q", u.CurrentRound, u.DevSessionID)
	}
	if w := put(task.ID, `{"reviewers":[{"id":"r1","name":"审查员","enabled":true,"role":{"agent":"claude","model":"opus"}}]}`); w.Code != http.StatusOK {
		t.Fatalf("switch reviewer: %d %s", w.Code, w.Body)
	}
	waitUntil(t, 15*time.Second, func() bool { return get().Status == wfTaskAwaitingMerge })
	rv := get().Units[0].Rounds[0].Reviews[0]
	if rv.Status != "done" || rv.Agent != agentClaude || rv.Model != "opus" {
		t.Fatalf("review should be signed by the new reviewer, got %+v", rv)
	}
}
