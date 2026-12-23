package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeFakeExec(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-cli.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExtractLastJSONObject(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain_object",
			in:   `{"verdict":"go","count":0}`,
			want: `{"verdict":"go","count":0}`,
		},
		{
			name: "prose_with_escaped_quotes_and_braces",
			in:   "Review result:\n" + `{"verdict":"pass","note":"has \"quoted } brace\" and \\\\ backslash","nested":{"x":"\"}"}}`,
			want: `{"verdict":"pass","note":"has \"quoted } brace\" and \\\\ backslash","nested":{"x":"\"}"}}`,
		},
		{
			name: "stray_quote_and_brace_in_prose",
			in:   "Line 10 has stray \" quote and { brace:\n" + `{"verdict":"go","ok":true}` + "\ntrailing prose",
			want: `{"verdict":"go","ok":true}`,
		},
		{
			name: "multiple_objects_picks_last",
			in:   `{"step":1} middle {"step":2,"quote":"a\"b"}`,
			want: `{"step":2,"quote":"a\"b"}`,
		},
		{
			name: "fenced_block",
			in:   "notes\n```json\n{\"a\":\"x\\\"y\"}\n```\n",
			want: `{"a":"x\"y"}`,
		},
		{
			name: "fenced_then_unfenced_correction_picks_last",
			in:   "```json\n{\"verdict\":\"approve\",\"issues\":[]}\n```\nCorrection:\n{\"verdict\":\"request_changes\",\"issues\":[{\"severity\":\"P1\"}]}",
			want: `{"verdict":"request_changes","issues":[{"severity":"P1"}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := string(extractLastJSONObject(tc.in))
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOmpRpcMultiTurnPromptResultCorrelation(t *testing.T) {
	// 模拟真实 OMP RPC：每轮同时发出 agent_end + prompt_result(id)，且多轮复用不串帧
	bin := writeFakeExec(t, `
echo '{"type":"ready"}'
while IFS= read -r line; do
  case "$line" in
    *'"type":"get_state"'*)
      echo '{"type":"response","id":"init-state","command":"get_state","success":true,"data":{"sessionId":"omp-sess-1"}}'
      ;;
    *'"type":"prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      msg=$(printf '%s' "$line" | sed -n 's/.*"message":"\([^"]*\)".*/\1/p')
      echo "{\"type\":\"response\",\"id\":\"$id\",\"command\":\"prompt\",\"success\":true}"
      echo "{\"type\":\"message_end\",\"message\":{\"role\":\"assistant\",\"provider\":\"openrouter\",\"model\":\"anthropic/claude-x\",\"content\":[{\"type\":\"text\",\"text\":\"reply:$msg\"}]}}"
      echo '{"type":"agent_end","isTerminal":true}'
      echo "{\"type\":\"prompt_result\",\"id\":\"$id\",\"agentInvoked\":true,\"status\":\"completed\",\"sessionSettled\":true}"
      ;;
  esac
done
`)
	s := &Server{cfg: &Config{OmpDir: t.TempDir()}}
	sess, err := startOmpRpcSession(context.Background(), s, bin, StreamStartOpts{
		WorkDir:  t.TempDir(),
		Role:     wfRoleDeveloper,
		Endpoint: RoleEndpoint{Agent: agentOmp, PermissionMode: "yolo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	r1, err := sess.SendTurn(context.Background(), "turn1")
	if err != nil {
		t.Fatalf("turn1 err: %v", err)
	}
	if r1.Text != "reply:turn1" || r1.ActualModel != "openrouter/anthropic/claude-x" || r1.SessionID != "omp-sess-1" {
		t.Fatalf("turn1 unexpected: %+v", r1)
	}

	r2, err := sess.SendTurn(context.Background(), "turn2")
	if err != nil {
		t.Fatalf("turn2 err: %v", err)
	}
	if r2.Text != "reply:turn2" {
		t.Fatalf("turn2 desynced: %+v", r2)
	}
}

func TestOmpRpcPrematureEOFIsError(t *testing.T) {
	bin := writeFakeExec(t, `
echo '{"type":"ready"}'
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"partial before crash"}]}}'
      exit 1
      ;;
  esac
done
`)
	sess, err := startOmpRpcSession(context.Background(), nil, bin, StreamStartOpts{
		WorkDir:  t.TempDir(),
		Role:     wfRoleDeveloper,
		Endpoint: RoleEndpoint{Agent: agentOmp, PermissionMode: "yolo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	res, err := sess.SendTurn(context.Background(), "go")
	if err == nil || !res.IsError {
		t.Fatalf("expected error on premature EOF, got res=%+v err=%v", res, err)
	}
	if res.Text != "partial before crash" {
		t.Fatalf("expected partial text preserved, got %q", res.Text)
	}
}

func TestOmpRpcCancelClosesSession(t *testing.T) {
	bin := writeFakeExec(t, `
echo '{"type":"ready"}'
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      sleep 30
      ;;
  esac
done
`)
	sess, err := startOmpRpcSession(context.Background(), nil, bin, StreamStartOpts{
		WorkDir:  t.TempDir(),
		Role:     wfRoleDeveloper,
		Endpoint: RoleEndpoint{Agent: agentOmp, PermissionMode: "yolo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	_, err = sess.SendTurn(ctx, "slow")
	if err == nil {
		t.Fatal("expected context deadline exceeded")
	}
	if sess.Alive() {
		t.Fatal("expected ompRpcSession to close after ctx cancellation so stale frames cannot desync next turn")
	}
}

func TestOmpRpcApprovalAndReadOnlyFlags(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	envFile := filepath.Join(t.TempDir(), "env.txt")
	bin := writeFakeExec(t, `
printf '%s\n' "$@" > `+shq(argsFile)+`
printf '%s\n' "$OMP_AGENT_DIR" > `+shq(envFile)+`
echo '{"type":"ready"}'
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      echo '{"type":"extension_ui_request","id":"ui-1","method":"select","title":"Allow tool: bash","options":["Approve Once","Allow for session","Deny"],"approval":true,"toolCallId":"tc-1"}'
      ;;
    *'"type":"extension_ui_response"'*)
      val=$(printf '%s' "$line" | sed -n 's/.*"value":"\([^"]*\)".*/\1/p')
      echo "{\"type\":\"message_end\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"approved:$val\"}]}}"
      echo "{\"type\":\"prompt_result\",\"id\":\"prompt-1\",\"agentInvoked\":true,\"status\":\"completed\",\"sessionSettled\":true}"
      ;;
  esac
done
`)
	customOmpDir := t.TempDir()
	s := &Server{cfg: &Config{OmpDir: customOmpDir}}

	// 1. Developer write 模式：不传 --no-ui、不限 --tools，审批桥接到 OnPermission，
	// 且人工响应耗时超过 ompReplyWriteTimeout 时不能误杀 RPC 会话。
	origWriteTimeout := ompReplyWriteTimeout
	ompReplyWriteTimeout = 50 * time.Millisecond
	defer func() { ompReplyWriteTimeout = origWriteTimeout }()
	var gotPerm WorkflowPermissionReq
	sess, err := startOmpRpcSession(context.Background(), s, bin, StreamStartOpts{
		WorkDir:  t.TempDir(),
		Role:     wfRoleDeveloper,
		Endpoint: RoleEndpoint{Agent: agentOmp, PermissionMode: "write"},
		CB: StreamCallbacks{
			OnPermission: func(req WorkflowPermissionReq, respond func(allow bool, permanent bool, note string)) {
				gotPerm = req
				go func() {
					time.Sleep(120 * time.Millisecond)
					respond(true, false, "")
				}()
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := sess.SendTurn(context.Background(), "run tests")
	aliveAfterApproval := sess.Alive()
	sess.Close()
	if err != nil {
		t.Fatalf("dev approval err: %v", err)
	}
	if !aliveAfterApproval || res.Text != "approved:Approve Once" || gotPerm.Agent != agentOmp || gotPerm.Tool != "tc-1" {
		t.Fatalf("unexpected approval result: alive=%v res=%+v perm=%+v", aliveAfterApproval, res, gotPerm)
	}
	rawArgs, _ := os.ReadFile(argsFile)
	if strings.Contains(string(rawArgs), "--no-ui") || strings.Contains(string(rawArgs), "--tools") {
		t.Fatalf("developer write mode should omit --no-ui and --tools, got:\n%s", rawArgs)
	}
	rawEnv, _ := os.ReadFile(envFile)
	if strings.TrimSpace(string(rawEnv)) != customOmpDir {
		t.Fatalf("expected OMP_AGENT_DIR=%q, got %q", customOmpDir, strings.TrimSpace(string(rawEnv)))
	}

	// 2. 只读 PM always-ask 模式：传 --tools read,grep,find,ls，且自动拒绝写审批（不调用 OnPermission）
	permCalled := false
	roSess, err := startOmpRpcSession(context.Background(), s, bin, StreamStartOpts{
		WorkDir:  t.TempDir(),
		Role:     wfRolePM,
		Endpoint: RoleEndpoint{Agent: agentOmp, PermissionMode: "always-ask"},
		CB: StreamCallbacks{
			OnPermission: func(req WorkflowPermissionReq, respond func(allow bool, permanent bool, note string)) {
				permCalled = true
				respond(true, false, "")
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	roRes, err := roSess.SendTurn(context.Background(), "analyze")
	roSess.Close()
	if err != nil {
		t.Fatalf("ro err: %v", err)
	}
	if permCalled || roRes.Text != "approved:Deny" {
		t.Fatalf("read-only role must auto-deny without calling OnPermission: permCalled=%v res=%+v", permCalled, roRes)
	}
	rawArgs, _ = os.ReadFile(argsFile)
	if !strings.Contains(string(rawArgs), "--tools\nread,grep,find,ls") {
		t.Fatalf("read-only role must pass --tools read,grep,find,ls, got:\n%s", rawArgs)
	}
}

func TestHeadlessRejectsTerminalErrorAfterValidJSON(t *testing.T) {
	ompBin := writeFakeExec(t, `
cat >/dev/null
echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"verdict\":\"go\"}"}]}}'
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"rate limit exceeded"}}'
`)
	if _, err := runOmpHeadlessJSON(context.Background(), nil, ompBin, HeadlessReviewOpts{
		WorkDir:  t.TempDir(),
		Endpoint: RoleEndpoint{Agent: agentOmp},
		Prompt:   "review",
	}); err == nil || !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Fatalf("expected omp headless error, got %v", err)
	}

	ocBin := writeFakeExec(t, `
cat >/dev/null
echo '{"type":"text","part":{"text":"{\"verdict\":\"go\"}"}}'
echo '{"type":"error","error":{"message":"provider crashed"}}'
`)
	if _, err := runOpencodeHeadlessJSON(context.Background(), nil, ocBin, HeadlessReviewOpts{
		WorkDir:  t.TempDir(),
		Endpoint: RoleEndpoint{Agent: agentOpencode, Model: "anthropic/claude-sonnet"},
		Prompt:   "review",
	}); err == nil || !strings.Contains(err.Error(), "provider crashed") {
		t.Fatalf("expected opencode headless error, got %v", err)
	}
}

func TestOpencodeWorkflowStandaloneEffortAndContentBlocks(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	bin := writeFakeExec(t, `
printf '%s\n' "$@" > `+shq(argsFile)+`
cat >/dev/null
echo '{"type":"tool_use","sessionID":"ses_1234567890abcdef","part":{"id":"p1","tool":"subagent","state":{"status":"completed","input":{"description":"inspect"},"content":[{"type":"text","text":"from-content-block"}]}}}'
echo '{"type":"text","sessionID":"ses_1234567890abcdef","part":{"id":"p2","text":"done"}}'
`)

	// 无默认模型时显式指定 effort 必须报错而非静默丢弃；仅有 catalog/favorite 而无 recent[0] 也必须拒绝（不能捏造默认模型）
	if _, err := opencodeWorkflowModelArg(nil, "", "high"); err == nil {
		t.Fatal("expected error when effort is set without resolvable default model")
	}
	emptyRecentHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", emptyRecentHome)
	if err := os.MkdirAll(filepath.Join(emptyRecentHome, "opencode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyRecentHome, "opencode", "model.json"),
		[]byte(`{"favorite":[{"providerID":"anthropic","modelID":"claude-sonnet"}],"recent":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sNoRecent := &Server{cfg: &Config{Root: t.TempDir(), OpencodeDir: filepath.Join(t.TempDir(), "opencode"), OpencodeBin: "/nonexistent"}}
	sNoRecent.opencodeCat.models = []string{"anthropic/claude-sonnet"}
	if _, err := opencodeWorkflowModelArg(sNoRecent, "", "high"); err == nil {
		t.Fatal("expected error when model.json has no recent[0], must not fabricate default from catalog/favorites")
	}

	// 有 model.json 默认模型时应自动解析并拼接 #effort
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	if err := os.MkdirAll(filepath.Join(stateHome, "opencode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateHome, "opencode", "model.json"),
		[]byte(`{"recent":[{"providerID":"openrouter","modelID":"anthropic/claude-4"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &Config{Root: t.TempDir(), OpencodeDir: filepath.Join(t.TempDir(), "opencode"), OpencodeBin: "/nonexistent"}}

	var msgs []WorkflowMsg
	sess, err := startOpencodeStreamSession(context.Background(), s, bin, StreamStartOpts{
		WorkDir:  t.TempDir(),
		Role:     wfRoleDeveloper,
		Endpoint: RoleEndpoint{Agent: agentOpencode, Model: "", Effort: "high", PermissionMode: "build"},
		CB: StreamCallbacks{
			OnMsg: func(m WorkflowMsg) { msgs = append(msgs, m) },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := sess.SendTurn(context.Background(), "hi")
	if err != nil {
		t.Fatalf("SendTurn err: %v", err)
	}
	if res.Text != "done" || res.SessionID != "ses_1234567890abcdef" {
		t.Fatalf("unexpected res: %+v", res)
	}
	rawArgs, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(rawArgs), "--standalone") {
		t.Fatalf("expected --standalone in opencode run args:\n%s", rawArgs)
	}
	if !strings.Contains(string(rawArgs), "-m\nopenrouter/anthropic/claude-4#high") {
		t.Fatalf("expected resolved default model with #high variant:\n%s", rawArgs)
	}
	foundContent := false
	for _, m := range msgs {
		if m.ID == "tr-p1" && strings.Contains(m.Text, "from-content-block") {
			foundContent = true
		}
	}
	if !foundContent {
		t.Fatalf("expected state.content text block to be emitted, got msgs=%+v", msgs)
	}
}

func TestOpencodeStreamCloseRace(t *testing.T) {
	bin := writeFakeExec(t, `
cat >/dev/null
sleep 30
`)
	sess, err := startOpencodeStreamSession(context.Background(), nil, bin, StreamStartOpts{
		WorkDir:  t.TempDir(),
		Role:     wfRoleDeveloper,
		Endpoint: RoleEndpoint{Agent: agentOpencode, Model: "anthropic/claude-sonnet", PermissionMode: "build"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(30 * time.Millisecond)
		_ = sess.Close()
	}()
	start := time.Now()
	_, err = sess.SendTurn(context.Background(), "hello")
	wg.Wait()
	if err == nil {
		t.Fatal("expected error when closed mid-turn")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("Close did not terminate opencode promptly: %v", time.Since(start))
	}
	// 关闭后再次 SendTurn 立即拒绝，不启动新进程
	if _, err := sess.SendTurn(context.Background(), "again"); err == nil {
		t.Fatal("expected SendTurn after Close to fail immediately")
	}
}

func TestWorkflowOmpRejectsMaxEffort(t *testing.T) {
	p := defaultWorkflowPreset()
	p.Developer = RoleEndpoint{Agent: agentOmp, Effort: "max", PermissionMode: "yolo"}
	if err := p.normalize(); err == nil {
		t.Fatal("expected OMP preset with effort=max to be rejected")
	}
	g := defaultGuardianConfig()
	g.Role = RoleEndpoint{Agent: agentOmp, Effort: "max"}
	if err := g.normalize(); err == nil {
		t.Fatal("expected OMP guardian with effort=max to be rejected")
	}
	// 合法 effort (xhigh / minimal / off) 应通过
	g.Role.Effort = "xhigh"
	if err := g.normalize(); err != nil {
		t.Fatalf("expected OMP guardian with effort=xhigh to pass, got %v", err)
	}
	if _, err := json.Marshal(g); err != nil {
		t.Fatal(err)
	}
}

func TestOpencodeHeadlessJSONLargeOutputPreservesTailJSON(t *testing.T) {
	// 模拟 opencode read 工具输出超过 5MB 后再吐出最终 JSON 结论，不得被 4MB 缓冲截断丢弃
	ocBin := writeFakeExec(t, `
cat >/dev/null
python3 -c '
import json
pad = "X" * 65536
for i in range(85):
    print(json.dumps({"type":"tool_use","part":{"tool":"read","state":{"status":"completed","output":pad}}}), flush=True)
print(json.dumps({"type":"text","part":{"text":json.dumps({"verdict":"approve","summary":"ok","issues":[]})}}), flush=True)
print(json.dumps({"type":"step_finish","part":{"reason":"stop"}}), flush=True)
'
`)
	out, err := runOpencodeHeadlessJSON(context.Background(), nil, ocBin, HeadlessReviewOpts{
		WorkDir:  t.TempDir(),
		Endpoint: RoleEndpoint{Agent: agentOpencode, Model: "cch/deepseek-flash-v4.1", Effort: "max"},
		Prompt:   "review",
	})
	if err != nil {
		t.Fatalf("expected large opencode output to succeed, got err=%v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.StructuredOutput, &parsed); err != nil || parsed["verdict"] != "approve" {
		t.Fatalf("unexpected structured output: %s (err=%v)", string(out.StructuredOutput), err)
	}
	if !strings.Contains(out.RawLog, "omitted") || !strings.Contains(out.RawLog, "approve") {
		t.Fatalf("expected RawLog to preserve tail verdict after omission marker")
	}
}

func TestOpencodeHeadlessJSONIdleTimeout(t *testing.T) {
	prevIdle := opencodeHeadlessIdleTimeout
	opencodeHeadlessIdleTimeout = 200 * time.Millisecond
	defer func() { opencodeHeadlessIdleTimeout = prevIdle }()

	ocBin := writeFakeExec(t, `
cat >/dev/null
echo '{"type":"step_start","part":{"type":"step-start"}}'
sleep 30
`)
	start := time.Now()
	_, err := runOpencodeHeadlessJSON(context.Background(), nil, ocBin, HeadlessReviewOpts{
		WorkDir:  t.TempDir(),
		Endpoint: RoleEndpoint{Agent: agentOpencode, Model: "cch/deepseek-flash-v4.1"},
		Prompt:   "review",
		Timeout:  10 * time.Second,
	})
	if err == nil {
		t.Fatal("expected idle timeout error")
	}
	if !isHeadlessTimeout(err) || !strings.Contains(err.Error(), "静默超时") {
		t.Fatalf("expected headless idle timeout error, got %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("idle timeout took too long: %v", time.Since(start))
	}
}

func TestOpencodeHeadlessJSONPostStopGrace(t *testing.T) {
	prevGrace := opencodePostStopGrace
	prevIdle := opencodeHeadlessIdleTimeout
	opencodePostStopGrace = 150 * time.Millisecond
	opencodeHeadlessIdleTimeout = 5 * time.Second
	defer func() {
		opencodePostStopGrace = prevGrace
		opencodeHeadlessIdleTimeout = prevIdle
	}()

	// 模拟 opencode standalone 输出最终 JSON 和 step_finish(stop) 后私有服务挂住不退出
	ocBin := writeFakeExec(t, `
cat >/dev/null
echo '{"type":"text","part":{"text":"{\"verdict\":\"approve\",\"summary\":\"done\",\"issues\":[]}"}}'
echo '{"type":"step_finish","part":{"reason":"stop"}}'
sleep 30
`)
	start := time.Now()
	out, err := runOpencodeHeadlessJSON(context.Background(), nil, ocBin, HeadlessReviewOpts{
		WorkDir:  t.TempDir(),
		Endpoint: RoleEndpoint{Agent: agentOpencode, Model: "cch/deepseek-flash-v4.1"},
		Prompt:   "review",
		Timeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatalf("expected post-stop graceful capture, got err=%v", err)
	}
	if !strings.Contains(string(out.StructuredOutput), `"verdict":"approve"`) {
		t.Fatalf("unexpected structured output: %s", string(out.StructuredOutput))
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("post-stop grace took too long: %v", time.Since(start))
	}
}

func TestWorkflowPresetsSyncToActiveTasks(t *testing.T) {
	stateDir := t.TempDir()
	s := &Server{
		cfg:      &Config{Root: t.TempDir()},
		settings: newSettingsStore(stateDir),
	}
	h := &workflowHub{
		s:                s,
		store:            newWorkflowStore(stateDir),
		ws:               newWfWSHub(),
		slots:            newWfSlotPool(),
		guardianSlots:    newWfSlotPool(),
		taskRoots:        map[string]*wfTaskRoot{},
		unitActive:       map[string]*wfUnitHandle{},
		sessions:         map[string]StreamSession{},
		sessionMeta:      map[string]wfSessionMeta{},
		sessLocks:        map[string]*sync.Mutex{},
		channelTurnSems:  map[string]chan struct{}{},
		perms:            map[string]wfPermEntry{},
		taskWgs:          map[string]*sync.WaitGroup{},
		taskOps:          map[string]string{},
		taskCancelling:   map[string]bool{},
		schedulePending:  map[string]bool{},
		unitOps:          map[string]string{},
		channelGen:       map[string]uint64{},
		channelTok:       map[string]uint64{},
		channelTurns:     map[string]map[*wfChannelTurn]struct{}{},
		channelLive:      map[string]*wfChannelLive{},
		planGen:          map[string]uint64{},
		acceptGen:        map[string]uint64{},
		acceptActive:     map[string]*wfUnitHandle{},
		guardianRunning:  map[string]bool{},
		guardianCancel:   map[string]context.CancelFunc{},
		guardianPending:  map[string]*wfGuardianPending{},
		guardianFollowup: map[string]*wfGuardianFollowup{},
		guardianCfgGen:   map[string]uint64{},
		guardianCooldown: map[string]time.Time{},
		guardianEscSig:   map[string]string{},
		notifiedKeys:     map[string]time.Time{},
		shuttingDown:     true, // 阻止测试中真实拉起后台调度 goroutine
	}
	s.workflows = h

	task := &WorkflowTask{
		ID:                 "wf-sync-test",
		ShortID:            "sync01",
		Project:            "zhima-browser",
		Status:             wfTaskExecuting,
		ArchitectSessionID: "old-claude-arch-sid",
		RoleConfig:         defaultWorkflowPreset(),
		Units: []*WorkflowUnit{
			{
				ID:           "u19",
				Status:       wfUnitRunnerError,
				FailedPhase:  "reviewing",
				CandidateSHA: "abc1234",
				LastError:    "Claude 审查失败",
			},
		},
	}
	if _, err := h.store.put(task); err != nil {
		t.Fatal(err)
	}

	next := defaultWorkflowPreset()
	next.Architect = RoleEndpoint{Agent: agentAgy, Effort: "xhigh", PermissionMode: "plan"}
	next.Reviewers = []ReviewerSlot{
		{ID: "codex-rev", Name: "Codex 审查", Enabled: true, Role: RoleEndpoint{Agent: agentCodex, Model: "gpt-6.3-astra", Effort: "xhigh", PermissionMode: "read-only"}},
		{ID: "claude-rev", Name: "Claude 审查", Enabled: false, Role: RoleEndpoint{Agent: agentClaude, Model: "opus", Effort: "xhigh", PermissionMode: "dontAsk"}},
		{ID: "rev-4", Name: "opencode", Enabled: true, Role: RoleEndpoint{Agent: agentOpencode, Model: "cch/deepseek-flash-v4.1", Effort: "max", PermissionMode: "plan"}},
	}
	synced := h.syncActiveWorkflowPresets("", next)
	if synced != 1 {
		t.Fatalf("expected 1 synced task, got %d", synced)
	}
	got, ok := h.store.get("wf-sync-test")
	if !ok {
		t.Fatal("task missing")
	}
	if got.ArchitectSessionID != "" {
		t.Fatalf("expected ArchitectSessionID cleared on agent change, got %q", got.ArchitectSessionID)
	}
	if got.RoleConfig.Architect.Agent != agentAgy {
		t.Fatalf("expected architect=agy, got %q", got.RoleConfig.Architect.Agent)
	}
	enabled := got.RoleConfig.enabledReviewers()
	if len(enabled) != 2 || enabled[1].Role.Agent != agentOpencode || enabled[1].Role.Model != "cch/deepseek-flash-v4.1" {
		t.Fatalf("unexpected enabled reviewers: %+v", enabled)
	}
	if got.Units[0].Status != wfUnitQueued || got.Units[0].FailedPhase != "reviewing" {
		t.Fatalf("expected u19 requeued for reviewing, got status=%s failedPhase=%s", got.Units[0].Status, got.Units[0].FailedPhase)
	}
}
