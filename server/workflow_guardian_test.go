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
)

func intPtr(v int) *int { return &v }

func newGuardianTestServer(t *testing.T) *Server {
	t.Helper()
	rcRoot, _ := initTempWorkflowRepo(t)
	return newTestWorkflowServer(t, rcRoot, nil)
}

func TestWorkflowGuardianConfigValidation(t *testing.T) {
	// 1. 默认预设：守护者默认关闭，参数合法且强制只读
	def := defaultWorkflowPreset()
	if err := def.normalize(); err != nil {
		t.Fatalf("default preset normalize failed: %v", err)
	}
	g := def.guardianConfig()
	if g.Enabled {
		t.Fatal("default guardian should be disabled")
	}
	if !g.hookWakeupEnabled() || g.intervalMinutesValue() != wfDefaultGuardianIntervalMin {
		t.Fatalf("unexpected defaults: hook=%v interval=%d", g.hookWakeupEnabled(), g.intervalMinutesValue())
	}
	if g.Role.PermissionMode != "dontAsk" {
		t.Fatalf("expected claude guardian read-only dontAsk, got %q", g.Role.PermissionMode)
	}

	// 2. 开启守护者但 Hook 与定时同时关闭 -> 拒绝
	bad := defaultGuardianConfig()
	bad.Enabled = true
	bad.HookWakeup = boolPtr(false)
	bad.IntervalMinutes = intPtr(0)
	if err := bad.normalize(); err == nil {
		t.Fatal("expected error when both hookWakeup and intervalMinutes are disabled")
	}

	// 3. 即使调用方传入 bypassPermissions，守护者仍强制降级为严格只读
	ro := defaultGuardianConfig()
	ro.Enabled = true
	ro.Role = RoleEndpoint{Agent: agentCodex, Effort: "high", PermissionMode: "full-access"}
	if err := ro.normalize(); err != nil {
		t.Fatalf("codex guardian normalize failed: %v", err)
	}
	if ro.Role.PermissionMode != "read-only" {
		t.Fatalf("expected codex guardian forced read-only, got %q", ro.Role.PermissionMode)
	}

	roAgy := defaultGuardianConfig()
	roAgy.Enabled = true
	roAgy.Role = RoleEndpoint{Agent: agentAgy, PermissionMode: "bypassPermissions"}
	if err := roAgy.normalize(); err != nil {
		t.Fatalf("agy guardian normalize failed: %v", err)
	}
	if roAgy.Role.PermissionMode != "plan" {
		t.Fatalf("expected agy guardian forced plan, got %q", roAgy.Role.PermissionMode)
	}

	// 4. 保留名校验：不允许规划出 id="guardian" 的特性或单元
	plan := &ArchitectPlanDoc{
		Features: []struct {
			ID        string   `json:"id"`
			Title     string   `json:"title"`
			Summary   string   `json:"summary,omitempty"`
			DependsOn []string `json:"dependsOn,omitempty"`
		}{{ID: "guardian", Title: "G"}},
		Units: []struct {
			ID             string        `json:"id"`
			FeatureID      string        `json:"featureId"`
			Title          string        `json:"title"`
			Brief          string        `json:"brief"`
			Acceptance     []string      `json:"acceptance,omitempty"`
			HintPaths      []string      `json:"hintPaths,omitempty"`
			DependsOn      []string      `json:"dependsOn,omitempty"`
			SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
		}{{ID: "u1", FeatureID: "guardian", Title: "U1", Brief: "b"}},
	}
	if err := validatePlanDAG(plan); err == nil {
		t.Fatal("expected reserved id 'guardian' to be rejected")
	}
}

func TestWorkflowL1TransientRetryStreamAndReview(t *testing.T) {
	s := newGuardianTestServer(t)
	s.workflows.retryBackoffBase = 5 * time.Millisecond

	var devAttempts atomic.Int32
	var revAttempts atomic.Int32

	s.workflows.factory = &mockRunnerFactory{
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
						n := devAttempts.Add(1)
						if n == 1 {
							return StreamTurnResult{
								SessionID: "s-dev-u1",
								IsError:   true,
								Error:     "API Error: Connection lost mid-response. The response above may be incomplete.",
							}, nil
						}
						_ = os.WriteFile(filepath.Join(opts.WorkDir, "a.txt"), []byte("ok\n"), 0o644)
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						if tok == "" {
							// 续接提示词里不含原 nonce 时应能从上一轮续上；这里直接写回原 token 需要从首轮保留
							return StreamTurnResult{Text: "finished"}, nil
						}
						return StreamTurnResult{Text: fmt.Sprintf("done [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfReviewSchemaJSON {
				if revAttempts.Add(1) == 1 {
					return HeadlessReviewOutput{}, errors.New("503 Service Unavailable")
				}
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	preset := archTestPreset(3, 0)
	taskID := startArchEscalationTask(t, s, preset)
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(taskID)
		return c.Status == wfTaskAwaitingMerge
	})

	if devAttempts.Load() < 2 {
		t.Fatalf("expected developer transient retry >= 2 attempts, got %d", devAttempts.Load())
	}
	if revAttempts.Load() != 2 {
		t.Fatalf("expected reviewer transient retry == 2 attempts, got %d", revAttempts.Load())
	}
}

func TestWorkflowL1PermissionAwareTimeout(t *testing.T) {
	s := newGuardianTestServer(t)
	h := s.workflows
	h.clockTickDur = 10 * time.Millisecond

	taskID := "wf-perm-timeout"
	ch := "u1"

	// 1. 等待权限期间暂停计时：超过 limit 2 倍后批复，不应触发超时
	h.mu.Lock()
	h.perms["p1"] = wfPermEntry{taskID: taskID, channel: ch}
	h.mu.Unlock()

	tCtx, cancel, timedOut := h.withActiveTurnTimeout(context.Background(), taskID, ch, 80*time.Millisecond, 0)
	time.Sleep(180 * time.Millisecond)
	if timedOut.Load() || tCtx.Err() != nil {
		cancel()
		t.Fatal("turn timed out while waiting on human permission approval")
	}
	// 释放权限后继续计时，很快到达超时
	h.mu.Lock()
	delete(h.perms, "p1")
	h.mu.Unlock()

	waitUntil(t, 2*time.Second, func() bool {
		return timedOut.Load() && tCtx.Err() != nil
	})
	cancel()
}

func TestWorkflowL1NotificationsAndDeepLinks(t *testing.T) {
	s := newGuardianTestServer(t)
	var mu sync.Mutex
	var notices []Notice
	s.workflows.notifyFn = func(n Notice) {
		mu.Lock()
		notices = append(notices, n)
		mu.Unlock()
	}

	h := &archEscalationHarness{}
	s.workflows.factory = h.factory()

	preset := archTestPreset(2, 0)
	preset.RequirePlanApproval = true
	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{
		Project:    "demo-app",
		Prompt:     "notify test",
		RoleConfig: &preset,
	})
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
	cur, _ = s.workflows.store.get(task.ID)
	if _, err := s.workflows.approvePlan(context.Background(), task.ID, ApprovePlanReq{ExpectedVersion: cur.Version, PlanDigest: cur.PlanDigest}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingMerge
	})
	waitUntil(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		var c1, c2, c3 bool
		for _, n := range notices {
			if n.WorkflowID != task.ID {
				continue
			}
			if strings.Contains(n.Title, "需求待确认") {
				c1 = true
			}
			if strings.Contains(n.Title, "架构计划待审批") {
				c2 = true
			}
			if strings.Contains(n.Title, "待合入主线") {
				c3 = true
			}
		}
		return c1 && c2 && c3
	})

	// 验证真实 ntfy 深链接生成（本机 + 远端节点 + unit 参数）
	var gotLinks []string
	var linkMu sync.Mutex
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if clk, _ := body["click"].(string); clk != "" {
			linkMu.Lock()
			gotLinks = append(gotLinks, clk)
			linkMu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	cfg := NotifyConfig{Ntfy: ts.URL + "/my-topic", PublicURL: "https://rc.example.com"}
	if errs := s.sendNotice(Notice{Kind: "waiting", Title: "t1", Body: "b1", WorkflowID: task.ID, UnitID: "u1"}, cfg, "ntfy"); len(errs) > 0 {
		t.Fatalf("sendNotice local workflow failed: %v", errs)
	}
	if errs := s.sendNotice(Notice{Kind: "waiting", Title: "t2", Body: "b2", WorkflowID: task.ID, Node: "dev-mac"}, cfg, "ntfy"); len(errs) > 0 {
		t.Fatalf("sendNotice node workflow failed: %v", errs)
	}
	linkMu.Lock()
	defer linkMu.Unlock()
	wantLocal := "https://rc.example.com/#/w/" + task.ID + "?unit=u1"
	wantNode := "https://rc.example.com/#/@dev-mac/w/" + task.ID
	if len(gotLinks) != 2 || gotLinks[0] != wantLocal || gotLinks[1] != wantNode {
		t.Fatalf("unexpected deep links: got=%v want=[%s %s]", gotLinks, wantLocal, wantNode)
	}
}

func TestWorkflowGuardianHookAutoRetryUnit(t *testing.T) {
	s := newGuardianTestServer(t)
	s.workflows.guardianDebounceDur = 20 * time.Millisecond
	s.workflows.watchdogTickDur = 30 * time.Millisecond

	var devCalls atomic.Int32
	var guardianCalls atomic.Int32

	s.workflows.factory = &mockRunnerFactory{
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
						n := devCalls.Add(1)
						if n == 1 {
							// 非瞬时错误（不会被 L1 吞掉），直接进入 runner_error 触发 L2 守护者 Hook
							return StreamTurnResult{IsError: true, Error: "unexpected local tool failure"}, nil
						}
						_ = os.WriteFile(filepath.Join(opts.WorkDir, "a.txt"), []byte("recovered\n"), 0o644)
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("done [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfGuardianSchemaJSON {
				guardianCalls.Add(1)
				b, _ := json.Marshal(GuardianDecisionDoc{
					Decision:          "retry_unit",
					Target:            "u1",
					Diagnosis:         "u1 首轮工具异常退出，可安全重试",
					Message:           "请避开上次错误重新完成实现",
					DelaySeconds:      0,
					RecommendedAction: "重试单元 u1",
				})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	preset := archTestPreset(3, 0)
	gCfg := defaultGuardianConfig()
	gCfg.Enabled = true
	gCfg.Mode = wfGuardianModeAutoRecover
	gCfg.HookWakeup = boolPtr(true)
	gCfg.IntervalMinutes = intPtr(0)
	preset.Guardian = &gCfg

	taskID := startArchEscalationTask(t, s, preset)
	waitUntil(t, 8*time.Second, func() bool {
		c, _ := s.workflows.store.get(taskID)
		return c.Status == wfTaskAwaitingMerge
	})

	finalTask, _ := s.workflows.store.get(taskID)
	if guardianCalls.Load() != 1 {
		t.Fatalf("expected 1 guardian hook call, got %d", guardianCalls.Load())
	}
	if finalTask.Guardian == nil || finalTask.Guardian.InterventionsUsed != 1 || len(finalTask.Guardian.Logs) == 0 || !finalTask.Guardian.Logs[0].Applied {
		t.Fatalf("unexpected guardian state: %+v", finalTask.Guardian)
	}
	if !finalTask.summary().GuardianEnabled || finalTask.summary().GuardianInterventions != 1 {
		t.Fatalf("unexpected guardian summary: %+v", finalTask.summary())
	}
}

func TestWorkflowGuardianDiagnoseModeAndBudgetCap(t *testing.T) {
	t.Run("diagnose mode does not auto retry", func(t *testing.T) {
		s := newGuardianTestServer(t)
		s.workflows.guardianDebounceDur = 20 * time.Millisecond
		var devCalls atomic.Int32
		var noticeCount atomic.Int32
		s.workflows.notifyFn = func(n Notice) {
			if strings.Contains(n.Title, "守护者需要你处理") {
				noticeCount.Add(1)
			}
		}

		s.workflows.factory = &mockRunnerFactory{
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
							return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"b","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
						case wfRoleDeveloper:
							devCalls.Add(1)
							return StreamTurnResult{IsError: true, Error: "hard failure"}, nil
						}
						return StreamTurnResult{Text: "ok"}, nil
					},
				}, nil
			},
			onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
				if opts.Schema == wfGuardianSchemaJSON {
					b, _ := json.Marshal(GuardianDecisionDoc{
						Decision:          "retry_unit",
						Target:            "u1",
						Diagnosis:         "疑似可重试故障",
						RecommendedAction: "点击重试 u1",
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				}
				return mockApproveHeadlessJSON(opts), nil
			},
		}

		preset := archTestPreset(3, 0)
		gCfg := defaultGuardianConfig()
		gCfg.Enabled = true
		gCfg.Mode = wfGuardianModeDiagnose
		gCfg.IntervalMinutes = intPtr(0)
		preset.Guardian = &gCfg

		taskID := startArchEscalationTask(t, s, preset)
		waitUntil(t, 5*time.Second, func() bool {
			c, _ := s.workflows.store.get(taskID)
			return c.Guardian != nil && len(c.Guardian.Logs) >= 1 && !c.Guardian.Active
		})
		cur, _ := s.workflows.store.get(taskID)
		if devCalls.Load() != 1 {
			t.Fatalf("diagnose mode must NOT auto-retry developer, got %d calls", devCalls.Load())
		}
		if cur.Guardian.InterventionsUsed != 0 || cur.Guardian.Logs[0].Applied {
			t.Fatalf("diagnose mode must not mark applied or spend budget: %+v", cur.Guardian)
		}
		if cur.Guardian.LastDecision != "escalate_human" || cur.Guardian.Logs[0].Decision != "escalate_human" {
			t.Fatalf("diagnose mode intercepted decision must report escalate_human, got last=%q log=%q", cur.Guardian.LastDecision, cur.Guardian.Logs[0].Decision)
		}
		waitUntil(t, 2*time.Second, func() bool {
			return noticeCount.Load() > 0
		})
	})

	t.Run("budget cap prevents infinite retry loop", func(t *testing.T) {
		s := newGuardianTestServer(t)
		s.workflows.guardianDebounceDur = 15 * time.Millisecond
		s.workflows.guardianCooldownOverride = 5 * time.Millisecond

		var devCalls atomic.Int32
		s.workflows.factory = &mockRunnerFactory{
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
							return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"b","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
						case wfRoleDeveloper:
							devCalls.Add(1)
							return StreamTurnResult{IsError: true, Error: "persistent crash"}, nil
						}
						return StreamTurnResult{Text: "ok"}, nil
					},
				}, nil
			},
			onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
				if opts.Schema == wfGuardianSchemaJSON {
					b, _ := json.Marshal(GuardianDecisionDoc{
						Decision:          "retry_unit",
						Target:            "u1",
						Diagnosis:         "尝试重试",
						RecommendedAction: "人工排查",
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				}
				return mockApproveHeadlessJSON(opts), nil
			},
		}

		preset := archTestPreset(3, 0)
		gCfg := defaultGuardianConfig()
		gCfg.Enabled = true
		gCfg.Mode = wfGuardianModeAutoRecover
		gCfg.MaxInterventions = 1
		gCfg.IntervalMinutes = intPtr(0)
		preset.Guardian = &gCfg

		taskID := startArchEscalationTask(t, s, preset)
		waitUntil(t, 6*time.Second, func() bool {
			c, _ := s.workflows.store.get(taskID)
			return c.Guardian != nil && len(c.Guardian.Logs) >= 2 && !c.Guardian.Active
		})
		cur, _ := s.workflows.store.get(taskID)
		if devCalls.Load() != 2 {
			t.Fatalf("expected initial run + 1 retry = 2 dev calls, got %d", devCalls.Load())
		}
		if cur.Guardian.InterventionsUsed != 1 {
			t.Fatalf("expected InterventionsUsed == 1, got %d", cur.Guardian.InterventionsUsed)
		}
		lastLog := cur.Guardian.Logs[len(cur.Guardian.Logs)-1]
		if lastLog.Decision != "escalate_human" || lastLog.Applied {
			t.Fatalf("expected 2nd attempt to downgrade to escalate_human, got %+v", lastLog)
		}
	})
}

func TestWorkflowGuardianTimerZeroTokenProbeAndDedupe(t *testing.T) {
	s := newGuardianTestServer(t)
	s.workflows.watchdogTickDur = 15 * time.Millisecond
	s.workflows.guardianTimerOverride = 30 * time.Millisecond

	var guardianCalls atomic.Int32
	s.workflows.factory = &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					return StreamTurnResult{Text: "spec ready"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfGuardianSchemaJSON {
				guardianCalls.Add(1)
				b, _ := json.Marshal(GuardianDecisionDoc{
					Decision:          "escalate_human",
					Target:            "u1",
					Diagnosis:         "真实环境缺依赖，需人工安装",
					RecommendedAction: "安装缺失依赖后点击重试",
				})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	gCfg := defaultGuardianConfig()
	gCfg.Enabled = true
	gCfg.HookWakeup = boolPtr(false)
	gCfg.IntervalMinutes = intPtr(1)
	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{
		Project:  "demo-app",
		Prompt:   "timer probe test",
		Guardian: &gCfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingConfirm
	})

	// 健康状态下多次定时巡检，必须 0 次调用 LLM，且 LastCheckAt 被刷新
	waitUntil(t, 2*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Guardian != nil && c.Guardian.LastCheckAt > 0
	})
	time.Sleep(100 * time.Millisecond)
	if guardianCalls.Load() != 0 {
		t.Fatalf("healthy timer probe must invoke 0 LLM calls, got %d", guardianCalls.Load())
	}

	// 注入阻塞单元 -> 定时探针命中并唤醒一次 LLM -> escalate_human 后同快照不再重复调用 LLM
	_, err = s.workflows.store.update(task.ID, 0, func(wt *WorkflowTask) error {
		wt.Status = wfTaskExecuting
		wt.Units = []*WorkflowUnit{{
			ID:            "u1",
			FeatureID:     "f1",
			Title:         "U1",
			Status:        wfUnitEnvironmentBlocked,
			FailedPhase:   "setup",
			Generation:    1,
			WaitingReason: "missing go toolchain",
		}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 3*time.Second, func() bool {
		return guardianCalls.Load() >= 1
	})
	time.Sleep(120 * time.Millisecond)
	if guardianCalls.Load() != 1 {
		t.Fatalf("expected escalated snapshot to dedupe timer calls to 1, got %d", guardianCalls.Load())
	}
}

func TestWorkflowGuardianIdleStallAndManualPauseIsolation(t *testing.T) {
	s := newGuardianTestServer(t)
	s.workflows.watchdogTickDur = 15 * time.Millisecond
	s.workflows.guardianDebounceDur = 15 * time.Millisecond
	s.workflows.guardianIdleDur = 50 * time.Millisecond

	var devCalls atomic.Int32
	var guardianCalls atomic.Int32
	stuckReleased := make(chan struct{})

	s.workflows.factory = &mockRunnerFactory{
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
						n := devCalls.Add(1)
						if n == 1 {
							// 首轮彻底静默卡住，等待被守护者 nudge_channel 安全取消
							<-ctx.Done()
							close(stuckReleased)
							return StreamTurnResult{IsError: true, Error: ctx.Err().Error()}, ctx.Err()
						}
						_ = os.WriteFile(filepath.Join(opts.WorkDir, "a.txt"), []byte("nudged\n"), 0o644)
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("done [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfGuardianSchemaJSON {
				guardianCalls.Add(1)
				b, _ := json.Marshal(GuardianDecisionDoc{
					Decision:          "nudge_channel",
					Target:            "u1",
					Diagnosis:         "u1 静默超时疑似卡死，中止并携带提示续跑",
					Message:           "请直接完成 a.txt 并输出完成令牌",
					RecommendedAction: "重启编码轮次",
				})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	preset := archTestPreset(3, 0)
	gCfg := defaultGuardianConfig()
	gCfg.Enabled = true
	gCfg.HookWakeup = boolPtr(true)
	gCfg.IntervalMinutes = intPtr(0)
	preset.Guardian = &gCfg

	taskID := startArchEscalationTask(t, s, preset)
	select {
	case <-stuckReleased:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for guardian to nudge stalled coding unit")
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(taskID)
		return c.Status == wfTaskAwaitingMerge
	})
	if guardianCalls.Load() < 1 || devCalls.Load() < 2 {
		t.Fatalf("expected guardian nudge recovery, guardianCalls=%d devCalls=%d", guardianCalls.Load(), devCalls.Load())
	}

	// 验证手动暂停绝不被守护者自动恢复
	if _, err := s.workflows.controlTask(taskID, "pause"); err != nil {
		t.Fatal(err)
	}
	pausedSnap, _ := s.workflows.store.get(taskID)
	if !pausedSnap.ManualPaused {
		t.Fatal("expected ManualPaused=true after user pause")
	}
	sigs := s.workflows.probeTaskHealth(pausedSnap, time.Now(), time.Second)
	if len(sigs) != 0 {
		t.Fatalf("manual paused task must produce 0 health signals, got %+v", sigs)
	}
}

func TestWorkflowGuardianIndependentSlotPoolAndHTTPAPIs(t *testing.T) {
	s := newGuardianTestServer(t)
	s.workflows.factory = &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					return StreamTurnResult{Text: "spec ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfGuardianSchemaJSON {
				b, _ := json.Marshal(GuardianDecisionDoc{
					Decision:          "noop_wait",
					Target:            "task",
					Diagnosis:         "当前处于等待用户确认需求阶段，流程健康",
					DelaySeconds:      300,
					RecommendedAction: "确认需求进入架构阶段",
				})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	preset := archTestPreset(2, 0)
	preset.MaxConcurrentAgents = 1
	task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{
		Project:    "demo-app",
		Prompt:     "api and slot isolation test",
		RoleConfig: &preset,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingConfirm
	})

	// 占满业务并发槽位（MaxConcurrentAgents=1），验证守护者仍可在独立槽位上完成手动巡检
	if err := s.workflows.slots.acquire(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	defer s.workflows.slots.release()

	mux := s.routes()
	cookie := loginCookie(t, mux)

	// 1. PUT /api/workflows/{id}/guardian 非法配置（Hook+定时全关）返回 400
	badBody, _ := json.Marshal(map[string]any{
		"enabled":         true,
		"hookWakeup":      false,
		"intervalMinutes": 0,
	})
	reqBad := httptest.NewRequest(http.MethodPut, "http://example.com/api/workflows/"+task.ID+"/guardian", bytes.NewReader(badBody))
	reqBad.Header.Set("Origin", "http://example.com")
	reqBad.AddCookie(cookie)
	recBad := httptest.NewRecorder()
	mux.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid guardian config, got %d: %s", recBad.Code, recBad.Body.String())
	}

	// 2. PUT /api/workflows/{id}/guardian 合法启用
	okBody, _ := json.Marshal(map[string]any{
		"enabled":            true,
		"mode":               "auto_recover",
		"hookWakeup":         true,
		"intervalMinutes":    5,
		"idleTimeoutMinutes": 6,
		"maxInterventions":   4,
		"cooldownSeconds":    60,
		"role":               map[string]any{"agent": "codex", "effort": "high"},
	})
	reqOK := httptest.NewRequest(http.MethodPut, "http://example.com/api/workflows/"+task.ID+"/guardian", bytes.NewReader(okBody))
	reqOK.Header.Set("Origin", "http://example.com")
	reqOK.AddCookie(cookie)
	recOK := httptest.NewRecorder()
	mux.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 updating guardian config, got %d: %s", recOK.Code, recOK.Body.String())
	}

	// 3. POST /api/workflows/{id}/guardian/check 即使业务槽位已满也立即完成
	reqChk := httptest.NewRequest(http.MethodPost, "http://example.com/api/workflows/"+task.ID+"/guardian/check", nil)
	reqChk.Header.Set("Origin", "http://example.com")
	reqChk.AddCookie(cookie)
	recChk := httptest.NewRecorder()
	mux.ServeHTTP(recChk, reqChk)
	if recChk.Code != http.StatusOK {
		t.Fatalf("expected 200 triggering manual check, got %d: %s", recChk.Code, recChk.Body.String())
	}

	waitUntil(t, 4*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Guardian != nil && !c.Guardian.Active && c.Guardian.ChecksCount == 1 && c.Guardian.LastDecision == "noop_wait"
	})
}

func TestWorkflowGuardianAbnormalPauseAutoResumeAndToolLoop(t *testing.T) {
	s := newGuardianTestServer(t)
	s.workflows.guardianDebounceDur = 20 * time.Millisecond

	var planCalls atomic.Int32
	var guardianCalls atomic.Int32

	s.workflows.factory = &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role + "-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{Text: "spec ok"}, nil
					case wfRoleArchitect:
						if planCalls.Add(1) == 1 {
							return StreamTurnResult{IsError: true, Error: "architect crashed on first try"}, nil
						}
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"write a.txt","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					case wfRoleDeveloper:
						_ = os.WriteFile(filepath.Join(opts.WorkDir, "a.txt"), []byte("ok\n"), 0o644)
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("done [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfGuardianSchemaJSON {
				guardianCalls.Add(1)
				b, _ := json.Marshal(GuardianDecisionDoc{
					Decision:          "resume_task",
					Target:            "task",
					Diagnosis:         "架构规划因异常暂停，非手动暂停，自动恢复继续规划",
					RecommendedAction: "恢复任务",
				})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	preset := archTestPreset(3, 0)
	gCfg := defaultGuardianConfig()
	gCfg.Enabled = true
	gCfg.HookWakeup = boolPtr(true)
	gCfg.IntervalMinutes = intPtr(0)
	preset.Guardian = &gCfg

	taskID := startArchEscalationTask(t, s, preset)
	waitUntil(t, 8*time.Second, func() bool {
		c, _ := s.workflows.store.get(taskID)
		return c.Status == wfTaskAwaitingMerge
	})
	if guardianCalls.Load() != 1 || planCalls.Load() < 2 {
		t.Fatalf("expected guardian auto-resume of abnormal planning pause: guardian=%d plan=%d", guardianCalls.Load(), planCalls.Load())
	}

	// 验证连续 6 次相同工具调用检测（不同工具、空参数、长公共前缀不误报）
	if hasConsecutiveToolLoop([]string{"Read|a.go", "Read|b.go", "Read|c.go", "Read|d.go", "Read|e.go", "Read|f.go"}, wfToolLoopThreshold) {
		t.Fatal("distinct tool targets must not trigger tool loop")
	}
	if hasConsecutiveToolLoop([]string{"fileChange|", "fileChange|", "fileChange|", "fileChange|", "fileChange|", "fileChange|"}, wfToolLoopThreshold) {
		t.Fatal("empty tool detail (e.g. codex fileChange) must not trigger tool loop")
	}
	longPrefix := strings.Repeat("a", 130)
	if hasConsecutiveToolLoop([]string{
		"Bash|" + longPrefix + "1",
		"Bash|" + longPrefix + "2",
		"Bash|" + longPrefix + "3",
		"Bash|" + longPrefix + "4",
		"Bash|" + longPrefix + "5",
		"Bash|" + longPrefix + "6",
	}, wfToolLoopThreshold) {
		t.Fatal("distinct long-prefix commands must not collide and trigger tool loop")
	}
	if !hasConsecutiveToolLoop([]string{"Read|a.go", "Bash|go test", "Bash|go test", "Bash|go test", "Bash|go test", "Bash|go test", "Bash|go test"}, wfToolLoopThreshold) {
		t.Fatal("6 identical consecutive tool signatures must trigger tool loop")
	}
}

func TestWorkflowGuardianSafetyRedlinesRegression(t *testing.T) {
	t.Run("never auto-retries budget-exhausted waiting_human or increments ExtraFixBudget", func(t *testing.T) {
		s := newGuardianTestServer(t)
		s.workflows.guardianDebounceDur = 15 * time.Millisecond
		var devCalls atomic.Int32
		s.workflows.factory = &mockRunnerFactory{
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
							return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"b","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
						case wfRoleDeveloper:
							devCalls.Add(1)
							_ = os.WriteFile(filepath.Join(opts.WorkDir, "a.txt"), []byte(fmt.Sprintf("v%d\n", devCalls.Load())), 0o644)
							tok := extractPromptToken(text, "[WF_DONE:", "]")
							return StreamTurnResult{Text: fmt.Sprintf("done [WF_DONE:%s]", tok)}, nil
						}
						return StreamTurnResult{Text: "ok"}, nil
					},
				}, nil
			},
			onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
				if opts.Schema == wfGuardianSchemaJSON {
					// 即使模型误返回 retry_unit，引擎安全红线必须拦截
					b, _ := json.Marshal(GuardianDecisionDoc{
						Decision:          "retry_unit",
						Target:            "u1",
						Diagnosis:         "尝试重试",
						RecommendedAction: "人工检查",
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				}
				if opts.Schema == wfReviewSchemaJSON {
					b, _ := json.Marshal(requestChangesDoc(opts.Prompt))
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				}
				return mockApproveHeadlessJSON(opts), nil
			},
		}

		preset := archTestPreset(1, 0) // MaxFixRounds=1, ArchInterventions=0 -> 1 轮后立刻触发人工止损
		gCfg := defaultGuardianConfig()
		gCfg.Enabled = true
		gCfg.Mode = wfGuardianModeAutoRecover
		gCfg.IntervalMinutes = intPtr(0)
		preset.Guardian = &gCfg

		taskID := startArchEscalationTask(t, s, preset)
		waitUntil(t, 6*time.Second, func() bool {
			c, _ := s.workflows.store.get(taskID)
			return c.Guardian != nil && len(c.Guardian.Logs) >= 1 && !c.Guardian.Active
		})
		cur, _ := s.workflows.store.get(taskID)
		u1 := cur.findUnit("u1")
		if devCalls.Load() != 1 || u1.ExtraFixBudget != 0 || !u1.NeedsHumanDecision {
			t.Fatalf("guardian must NOT auto-retry budget-exhausted unit or bump ExtraFixBudget: devCalls=%d extra=%d needsHuman=%v", devCalls.Load(), u1.ExtraFixBudget, u1.NeedsHumanDecision)
		}
		if cur.Guardian.InterventionsUsed != 0 || cur.Guardian.LastDecision != "escalate_human" {
			t.Fatalf("expected escalate_human with 0 interventions, got %+v", cur.Guardian)
		}
	})

	t.Run("disabled guardian manual check forces read-only diagnose", func(t *testing.T) {
		s := newGuardianTestServer(t)
		var devCalls atomic.Int32
		s.workflows.factory = &mockRunnerFactory{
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
							return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"b","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
						case wfRoleDeveloper:
							devCalls.Add(1)
							return StreamTurnResult{IsError: true, Error: "boom"}, nil
						}
						return StreamTurnResult{Text: "ok"}, nil
					},
				}, nil
			},
			onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
				if opts.Schema == wfGuardianSchemaJSON {
					b, _ := json.Marshal(GuardianDecisionDoc{
						Decision:          "retry_unit",
						Target:            "u1",
						Diagnosis:         "u1 失败可重试",
						RecommendedAction: "点重试",
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				}
				return mockApproveHeadlessJSON(opts), nil
			},
		}

		preset := archTestPreset(3, 0) // Guardian 默认关闭
		taskID := startArchEscalationTask(t, s, preset)
		waitUnitStatus(t, s, taskID, 5*time.Second, wfUnitRunnerError)

		if _, err := s.workflows.triggerGuardianManualCheck(taskID); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 4*time.Second, func() bool {
			c, _ := s.workflows.store.get(taskID)
			return c.Guardian != nil && !c.Guardian.Active && c.Guardian.ChecksCount == 1
		})
		cur, _ := s.workflows.store.get(taskID)
		if devCalls.Load() != 1 || cur.Guardian.InterventionsUsed != 0 || cur.Guardian.LastDecision != "escalate_human" {
			t.Fatalf("disabled guardian manual check must NOT execute retry: devCalls=%d guardian=%+v", devCalls.Load(), cur.Guardian)
		}
	})

	t.Run("final acceptance hold, legacy pause, late failIntegration, takeover & disable preserve L1", func(t *testing.T) {
		s := newGuardianTestServer(t)
		s.workflows.factory = &mockRunnerFactory{
			onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
				return &mockStreamSession{
					sid:     "s-" + opts.Role,
					workDir: opts.WorkDir,
					onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
						return StreamTurnResult{Text: "spec ok"}, nil
					},
				}, nil
			},
		}
		gCfg := defaultGuardianConfig()
		gCfg.Enabled = true
		task, err := s.workflows.createTask(context.Background(), CreateWorkflowReq{
			Project:  "demo-app",
			Prompt:   "redlines test",
			Guardian: &gCfg,
		})
		if err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 3*time.Second, func() bool {
			c, _ := s.workflows.store.get(task.ID)
			return c.Status == wfTaskAwaitingConfirm
		})

		// 1. 终验 hold 与历史无 PauseKind 任务均不可被守护者自动恢复
		holdTask := &WorkflowTask{ID: task.ID, Status: wfTaskPaused, PausedFromStatus: wfTaskFinalReview, FinalVerdict: "hold", PauseKind: wfPauseHold}
		if isTaskGuardianResumable(holdTask) || len(s.workflows.probeTaskHealth(holdTask, time.Now(), time.Minute)) != 0 {
			t.Fatal("final acceptance hold task must not be resumable or flagged as abnormal pause")
		}
		legacyTask := &WorkflowTask{ID: task.ID, Status: wfTaskPaused, PausedFromStatus: wfTaskPlanning, PauseKind: ""}
		if isTaskGuardianResumable(legacyTask) || len(s.workflows.probeTaskHealth(legacyTask, time.Now(), time.Minute)) != 0 {
			t.Fatal("legacy paused task without PauseKind must conservatively require human resume")
		}

		// 2. 迟到 failIntegration 不得覆盖已手动暂停的任务
		if _, err := s.workflows.controlTask(task.ID, "pause"); err != nil {
			t.Fatal(err)
		}
		s.workflows.failIntegration(task.ID, wfTaskIntegrating, 0, "late cancel error")
		afterFail, _ := s.workflows.store.get(task.ID)
		if !afterFail.ManualPaused || afterFail.PauseKind != wfPauseManual {
			t.Fatalf("late failIntegration must not overwrite manual pause: manual=%v kind=%q", afterFail.ManualPaused, afterFail.PauseKind)
		}

		// 3. 关闭守护者不删除业务频道的 L1 channelLive 心跳表，且 updateMetaNoVersion 不刷新 UpdatedAt 且递增 MetaVersion
		s.workflows.beginChannelLive(task.ID, "u1", wfRoleDeveloper, "u1")
		offCfg := defaultGuardianConfig()
		offCfg.Enabled = false
		cur, _ := s.workflows.store.get(task.ID)
		// 过期版本必须被 CAS 拒绝
		if _, err := s.workflows.updateGuardianConfig(task.ID, cur.Version-1, offCfg); err == nil {
			t.Fatal("expected CAS error on stale expectedVersion")
		}
		updated, err := s.workflows.updateGuardianConfig(task.ID, cur.Version, offCfg)
		if err != nil {
			t.Fatalf("disable guardian failed: %v", err)
		}
		s.workflows.mu.Lock()
		_, liveStillPresent := s.workflows.channelLive[task.ID+":u1"]
		s.workflows.mu.Unlock()
		if !liveStillPresent {
			t.Fatal("disabling L2 guardian must NOT clear active L1 channelLive telemetry")
		}
		prevUpd := updated.UpdatedAt
		prevVer := updated.Version
		prevMeta := updated.MetaVersion
		time.Sleep(15 * time.Millisecond)
		metaUpdated, err := s.workflows.store.updateMetaNoVersion(task.ID, func(wt *WorkflowTask) bool {
			ensureGuardianState(wt).LastCheckAt = time.Now().UnixMilli()
			return true
		})
		if err != nil {
			t.Fatal(err)
		}
		if metaUpdated.Version != prevVer || metaUpdated.MetaVersion != prevMeta+1 || metaUpdated.UpdatedAt != prevUpd {
			t.Fatalf("updateMetaNoVersion contract violated: ver %d->%d meta %d->%d upd %d->%d",
				prevVer, metaUpdated.Version, prevMeta, metaUpdated.MetaVersion, prevUpd, metaUpdated.UpdatedAt)
		}
	})

	t.Run("hook-only mode cooldown skip schedules followup recheck", func(t *testing.T) {
		s := newGuardianTestServer(t)
		s.workflows.guardianDebounceDur = 15 * time.Millisecond
		s.workflows.guardianCooldownOverride = 120 * time.Millisecond

		var devCalls atomic.Int32
		s.workflows.factory = &mockRunnerFactory{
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
							return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"b","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
						case wfRoleDeveloper:
							n := devCalls.Add(1)
							if n <= 2 {
								return StreamTurnResult{IsError: true, Error: "non-transient crash"}, nil
							}
							_ = os.WriteFile(filepath.Join(opts.WorkDir, "a.txt"), []byte("ok3\n"), 0o644)
							tok := extractPromptToken(text, "[WF_DONE:", "]")
							return StreamTurnResult{Text: fmt.Sprintf("done [WF_DONE:%s]", tok)}, nil
						}
						return StreamTurnResult{Text: "ok"}, nil
					},
				}, nil
			},
			onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
				if opts.Schema == wfGuardianSchemaJSON {
					b, _ := json.Marshal(GuardianDecisionDoc{
						Decision:          "retry_unit",
						Target:            "u1",
						Diagnosis:         "再次尝试恢复 u1",
						RecommendedAction: "重试",
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				}
				return mockApproveHeadlessJSON(opts), nil
			},
		}

		preset := archTestPreset(3, 0)
		gCfg := defaultGuardianConfig()
		gCfg.Enabled = true
		gCfg.HookWakeup = boolPtr(true)
		gCfg.IntervalMinutes = intPtr(0) // 仅 Hook 模式（定时关闭）
		gCfg.MaxInterventions = 3
		preset.Guardian = &gCfg

		taskID := startArchEscalationTask(t, s, preset)
		// 第 1 次失败 -> 立即重试；第 2 次失败落入 120ms 冷却被跳过 -> 自动排复查 -> 冷却到期后复查并重试成功进入 awaiting_merge
		waitUntil(t, 6*time.Second, func() bool {
			c, _ := s.workflows.store.get(taskID)
			return c.Status == wfTaskAwaitingMerge
		})
		if devCalls.Load() != 3 {
			t.Fatalf("expected 3 dev calls (initial + retry + post-cooldown followup retry), got %d", devCalls.Load())
		}
	})

	t.Run("stop-loss merge_conflict/merging and runner_error/testing rejected by retry and blocked nudge", func(t *testing.T) {
		rcRoot, repoPath := initTempWorkflowRepo(t)
		s := newTestWorkflowServer(t, rcRoot, nil)
		now := time.Now().UnixMilli()
		gCfg := defaultGuardianConfig()
		gCfg.Enabled = true
		gCfg.Mode = wfGuardianModeAutoRecover
		gCfg.MaxInterventions = 5
		preset := defaultWorkflowPreset()
		preset.Guardian = &gCfg

		task := &WorkflowTask{
			ID:                "wf-stoploss-phases",
			ShortID:           "stp01",
			Project:           "demo-app",
			ProjectPath:       repoPath,
			Title:             "止损阶段回归",
			Status:            wfTaskExecuting,
			BaseBranch:        "main",
			IntegrationBranch: "wf/int",
			RoleConfig:        preset,
			Units: []*WorkflowUnit{
				{ID: "u-merge", Title: "MergeStop", Status: wfUnitCoding, Generation: 1},
				{ID: "u-test", Title: "TestStop", Status: wfUnitCoding, Generation: 1},
			},
			CreatedAt: now,
			UpdatedAt: now,
		}
		if _, err := s.workflows.store.put(task); err != nil {
			t.Fatal(err)
		}

		// 1. 通过真实 markUnitBlocked 进入 merge_conflict/merging 与 runner_error/testing
		s.workflows.markUnitBlocked(task.ID, "u-merge", 1, wfUnitMergeConflict, "merging", "多次尝试解决合并冲突仍未完成，请人工介入")
		s.workflows.markUnitBlocked(task.ID, "u-test", 1, wfUnitRunnerError, "testing", "前置测试已达最大修复轮次，架构师兜底介入失败")

		snap, _ := s.workflows.store.get(task.ID)
		for _, uid := range []string{"u-merge", "u-test"} {
			u := snap.findUnit(uid)
			if !u.NeedsHumanDecision {
				t.Fatalf("expected %s NeedsHumanDecision=true, got false", uid)
			}
			if isUnitGuardianAutoRecoverable(u) {
				t.Fatalf("expected %s not auto-recoverable", uid)
			}
		}

		s.workflows.mu.Lock()
		cfgGen := s.workflows.guardianCfgGen[task.ID]
		s.workflows.mu.Unlock()

		// 2. retry_unit 与阻塞态 nudge_channel 均必须拒绝两类止损单元，且不递增预算
		for _, uid := range []string{"u-merge", "u-test"} {
			for _, dec := range []string{"retry_unit", "nudge_channel"} {
				applied, _, err := s.workflows.executeGuardianSafeAction(context.Background(), task.ID, nil, cfgGen, GuardianDecisionDoc{
					Decision: dec,
					Target:   uid,
					Message:  "尝试自动续跑",
				})
				if err != nil {
					t.Fatalf("%s on %s returned unexpected err: %v", dec, uid, err)
				}
				if applied {
					t.Fatalf("guardian must NOT %s stop-loss unit %s", dec, uid)
				}
			}
		}
		after, _ := s.workflows.store.get(task.ID)
		if after.findUnit("u-merge").Status != wfUnitMergeConflict || after.findUnit("u-test").Status != wfUnitRunnerError {
			t.Fatalf("stop-loss units must remain blocked, got %s / %s", after.findUnit("u-merge").Status, after.findUnit("u-test").Status)
		}
		if after.Guardian != nil && after.Guardian.InterventionsUsed != 0 {
			t.Fatalf("expected 0 interventions used, got %d", after.Guardian.InterventionsUsed)
		}
	})

	t.Run("atomic intervention budget deduction survives concurrent tighten and cancel", func(t *testing.T) {
		rcRoot, repoPath := initTempWorkflowRepo(t)
		s := newTestWorkflowServer(t, rcRoot, nil)
		now := time.Now().UnixMilli()
		gCfg := defaultGuardianConfig()
		gCfg.Enabled = true
		gCfg.Mode = wfGuardianModeAutoRecover
		gCfg.MaxInterventions = 2
		preset := defaultWorkflowPreset()
		preset.Guardian = &gCfg

		task := &WorkflowTask{
			ID:                "wf-atomic-budget",
			ShortID:           "bud01",
			Project:           "demo-app",
			ProjectPath:       repoPath,
			Title:             "原子预算扣减",
			Status:            wfTaskExecuting,
			BaseBranch:        "main",
			IntegrationBranch: "wf/int",
			RoleConfig:        preset,
			Units: []*WorkflowUnit{
				{ID: "u1", Title: "U1", Status: wfUnitRunnerError, FailedPhase: "coding", Generation: 1, WaitingReason: "err1"},
				{ID: "u2", Title: "U2", Status: wfUnitRunnerError, FailedPhase: "coding", Generation: 1, WaitingReason: "err2"},
			},
			CreatedAt: now,
			UpdatedAt: now,
		}
		if _, err := s.workflows.store.put(task); err != nil {
			t.Fatal(err)
		}

		// 1. guardianRetryUnit 必须在同一 store.update 事务中原子递增 InterventionsUsed
		s.workflows.mu.Lock()
		cfgGen := s.workflows.guardianCfgGen[task.ID]
		s.workflows.mu.Unlock()
		applied, _, err := s.workflows.guardianRetryUnit(context.Background(), task.ID, "u1", 1, cfgGen, "", 0)
		if err != nil || !applied {
			t.Fatalf("expected guardianRetryUnit applied=true, got applied=%v err=%v", applied, err)
		}
		after1, _ := s.workflows.store.get(task.ID)
		if after1.Guardian == nil || after1.Guardian.InterventionsUsed != 1 {
			t.Fatalf("expected InterventionsUsed=1 committed atomically with retry, got %+v", after1.Guardian)
		}

		// 2. 并发将预算收紧为 1 后，即便立刻再次重试 u2 也必须被上限阻断
		tight := gCfg.clone()
		tight.MaxInterventions = 1
		if _, err := s.workflows.updateGuardianConfig(task.ID, after1.Version, tight); err != nil {
			t.Fatalf("tighten budget failed: %v", err)
		}
		s.workflows.mu.Lock()
		cfgGen2 := s.workflows.guardianCfgGen[task.ID]
		s.workflows.mu.Unlock()
		applied2, _, err := s.workflows.guardianRetryUnit(context.Background(), task.ID, "u2", 1, cfgGen2, "", 0)
		if err != nil {
			t.Fatalf("unexpected err on budget-capped retry: %v", err)
		}
		if applied2 {
			t.Fatal("expected second retry to be rejected after budget tightened to 1")
		}
		after2, _ := s.workflows.store.get(task.ID)
		if after2.findUnit("u2").Status != wfUnitRunnerError {
			t.Fatalf("expected u2 to remain runner_error, got %s", after2.findUnit("u2").Status)
		}
		if after2.Guardian.InterventionsUsed != 1 {
			t.Fatalf("expected InterventionsUsed to stay 1, got %d", after2.Guardian.InterventionsUsed)
		}
	})

	t.Run("hook-only config update mid-check and multi-unit mixed block both reschedule followup", func(t *testing.T) {
		s := newGuardianTestServer(t)
		s.workflows.guardianDebounceDur = 15 * time.Millisecond

		var noticesMu sync.Mutex
		var notices []Notice
		s.workflows.notifyFn = func(n Notice) {
			noticesMu.Lock()
			notices = append(notices, n)
			noticesMu.Unlock()
		}

		// 场景：仅 Hook 模式（intervalMinutes=0），同批产生 u1（可恢复 runner_error）与 u2（止损 merge_conflict/merging）；
		// 第 1 次 Guardian 推理在途期间热更新配置 -> 旧决策作废并自动补排复查 -> 第 2 次重试 u1 成功 ->
		// 剩余阻塞止损单元 u2 触发自动跟进复查 -> 第 3 次升级 u2 并下发人工通知。
		inFlightEntered := make(chan struct{}, 1)
		releaseFirst := make(chan struct{})
		var u1DevCalls atomic.Int32
		var guardCalls atomic.Int32
		s.workflows.factory = &mockRunnerFactory{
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
							return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"2u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"b1","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]},{"id":"u2","featureId":"f1","title":"U2","brief":"b2","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
						case wfRoleDeveloper:
							if opts.UnitID == "u1" {
								n := u1DevCalls.Add(1)
								if n == 1 {
									return StreamTurnResult{IsError: true, Error: "non-transient u1 crash"}, nil
								}
								_ = os.WriteFile(filepath.Join(opts.WorkDir, "u1.txt"), []byte("u1 ok\n"), 0o644)
								tok := extractPromptToken(text, "[WF_DONE:", "]")
								return StreamTurnResult{Text: fmt.Sprintf("done [WF_DONE:%s]", tok)}, nil
							}
							// u2 等待测试主线程显式标记为 merge_conflict/merging 止损
							<-ctx.Done()
							return StreamTurnResult{}, ctx.Err()
						}
						return StreamTurnResult{Text: "ok"}, nil
					},
				}, nil
			},
			onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
				if opts.Schema == wfGuardianSchemaJSON {
					n := guardCalls.Add(1)
					if n == 1 {
						select {
						case inFlightEntered <- struct{}{}:
						default:
						}
						<-releaseFirst
					}
					dec := GuardianDecisionDoc{
						Decision:          "escalate_human",
						Target:            "u2",
						Diagnosis:         "u2 合并冲突止损需人工介入",
						RecommendedAction: "人工处理合并冲突",
					}
					if strings.Contains(opts.Prompt, "- u1 (") && strings.Contains(opts.Prompt, "autoRecoverable=true") {
						dec = GuardianDecisionDoc{
							Decision:          "retry_unit",
							Target:            "u1",
							Diagnosis:         "先自动恢复可重试的 u1",
							RecommendedAction: "重试 u1",
						}
					}
					b, _ := json.Marshal(dec)
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				}
				return mockApproveHeadlessJSON(opts), nil
			},
		}

		preset := archTestPreset(3, 0)
		preset.MaxConcurrentAgents = 2
		gCfg := defaultGuardianConfig()
		gCfg.Enabled = true
		gCfg.Mode = wfGuardianModeAutoRecover
		gCfg.HookWakeup = boolPtr(true)
		gCfg.IntervalMinutes = intPtr(0) // 仅 Hook 模式
		gCfg.MaxInterventions = 4
		preset.Guardian = &gCfg

		taskID := startArchEscalationTask(t, s, preset)

		// 等待 u1 进入 runner_error 且 u2 正在编码，随后将 u2 标记为 merge_conflict/merging 止损并等第 1 次 Guardian 进入在途
		waitUntil(t, 5*time.Second, func() bool {
			c, _ := s.workflows.store.get(taskID)
			u1, u2 := c.findUnit("u1"), c.findUnit("u2")
			return u1 != nil && u1.Status == wfUnitRunnerError && u2 != nil && u2.Status == wfUnitCoding
		})
		select {
		case <-inFlightEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first guardian check")
		}
		// 取消 u2 编码并经 markUnitBlocked 进入 merge_conflict/merging 止损，同时在途热更新配置
		_ = s.workflows.cancelUnit(taskID, "u2")
		cur0, _ := s.workflows.store.get(taskID)
		s.workflows.markUnitBlocked(taskID, "u2", cur0.findUnit("u2").Generation, wfUnitMergeConflict, "merging", "多次合并冲突，需人工处理")

		cur, _ := s.workflows.store.get(taskID)
		tweaked := gCfg.clone()
		tweaked.IdleTimeoutMinutes = 8
		if _, err := s.workflows.updateGuardianConfig(taskID, cur.Version, tweaked); err != nil {
			t.Fatalf("updateGuardianConfig mid-check failed: %v", err)
		}
		close(releaseFirst)

		// 期望：
		// 1) 配置热更新补排复查 -> 第 2 次巡检重试 u1（u1 跑通变 done）
		// 2) 重试 u1 后识别剩余阻塞止损单元 u2 -> 自动补排巡检 -> 为 u2 升级转人工并发送人工通知
		waitUntil(t, 6*time.Second, func() bool {
			c, _ := s.workflows.store.get(taskID)
			u1 := c.findUnit("u1")
			if u1 == nil || u1.Status != wfUnitDone {
				return false
			}
			noticesMu.Lock()
			defer noticesMu.Unlock()
			for _, n := range notices {
				if n.WorkflowID == taskID && n.UnitID == "u2" {
					return true
				}
			}
			return false
		})
		finalTask, _ := s.workflows.store.get(taskID)
		if finalTask.findUnit("u2").Status != wfUnitMergeConflict {
			t.Fatalf("expected stop-loss u2 to remain merge_conflict, got %s", finalTask.findUnit("u2").Status)
		}
		if guardCalls.Load() < 3 {
			t.Fatalf("expected >=3 guardian calls (discarded + retry u1 + escalate u2), got %d", guardCalls.Load())
		}
	})

	t.Run("hook-only config update during delayed retry backoff does not poison escalation signature", func(t *testing.T) {
		s := newGuardianTestServer(t)
		s.workflows.guardianDebounceDur = 15 * time.Millisecond

		var devCalls atomic.Int32
		var guardCalls atomic.Int32
		s.workflows.factory = &mockRunnerFactory{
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
							return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"b","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
						case wfRoleDeveloper:
							if devCalls.Add(1) == 1 {
								return StreamTurnResult{IsError: true, Error: "non-transient crash"}, nil
							}
							_ = os.WriteFile(filepath.Join(opts.WorkDir, "a.txt"), []byte("ok-after-delay-cfg\n"), 0o644)
							tok := extractPromptToken(text, "[WF_DONE:", "]")
							return StreamTurnResult{Text: fmt.Sprintf("done [WF_DONE:%s]", tok)}, nil
						}
						return StreamTurnResult{Text: "ok"}, nil
					},
				}, nil
			},
			onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
				if opts.Schema == wfGuardianSchemaJSON {
					n := guardCalls.Add(1)
					delay := 0
					if n == 1 {
						delay = 1 // 1 秒退避窗口，用于模拟退避期间热更新配置
					}
					b, _ := json.Marshal(GuardianDecisionDoc{
						Decision:          "retry_unit",
						Target:            "u1",
						DelaySeconds:      delay,
						Diagnosis:         "u1 可退避重试",
						RecommendedAction: "重试",
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				}
				return mockApproveHeadlessJSON(opts), nil
			},
		}

		preset := archTestPreset(3, 0)
		gCfg := defaultGuardianConfig()
		gCfg.Enabled = true
		gCfg.Mode = wfGuardianModeAutoRecover
		gCfg.HookWakeup = boolPtr(true)
		gCfg.IntervalMinutes = intPtr(0) // 仅 Hook 模式
		gCfg.MaxInterventions = 3
		preset.Guardian = &gCfg

		taskID := startArchEscalationTask(t, s, preset)
		// 等待第 1 次 Guardian 进入 1 秒延迟重试退避状态
		waitUntil(t, 5*time.Second, func() bool {
			c, _ := s.workflows.store.get(taskID)
			return c.Guardian != nil && strings.Contains(c.Guardian.Activity, "等待 1 秒后自动重试")
		})
		// 在退避期间调整静默阈值（不取消上下文，仅递增 cfgGen）
		cur, _ := s.workflows.store.get(taskID)
		tweaked := gCfg.clone()
		tweaked.IdleTimeoutMinutes = 9
		if _, err := s.workflows.updateGuardianConfig(taskID, cur.Version, tweaked); err != nil {
			t.Fatalf("updateGuardianConfig during delay backoff failed: %v", err)
		}
		// 退避结束后旧动作必须作废且不写 guardianEscSig，随后新配置复查自动重试并推进至 awaiting_merge
		waitUntil(t, 6*time.Second, func() bool {
			c, _ := s.workflows.store.get(taskID)
			return c.Status == wfTaskAwaitingMerge
		})
		if guardCalls.Load() < 2 {
			t.Fatalf("expected >=2 guardian calls (aborted delayed retry + followup retry), got %d", guardCalls.Load())
		}
		if devCalls.Load() != 2 {
			t.Fatalf("expected 2 dev calls, got %d", devCalls.Load())
		}
	})
}

func loginCookie(t *testing.T, h http.Handler) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://example.com/api/login", strings.NewReader(`{"password":"secret"}`))
	req.Header.Set("Origin", "http://example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		return c
	}
	t.Fatal("missing auth cookie")
	return nil
}
