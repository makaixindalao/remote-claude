package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func compressZstdFrames(t *testing.T, frames ...string) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderCRC(true))
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	defer enc.Close()
	var buf bytes.Buffer
	for _, f := range frames {
		buf.Write(enc.EncodeAll([]byte(f), nil))
	}
	return buf.Bytes()
}

func TestDshZstdMultiFrameAndTornRecovery(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	dshHome := filepath.Join(dir, ".dsh")
	sid := "11111111-2222-4333-8444-555555555555"
	subID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	sdir := filepath.Join(dshHome, "sessions", "--demo--", sid)
	subDir := filepath.Join(dshHome, "sessions", "--demo--", subID)
	if err := os.MkdirAll(sdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	frame1 := strings.Join([]string{
		`{"type":"session","version":4,"id":"` + sid + `","createdAt":1700000000000,"cwd":` + dshJSONStr(proj) + `,"isSeeded":false,"delegationDepth":0,"agentPreset":"standard"}`,
		`{"type":"permission/preset","seq":0,"time":1700000000010,"data":{"preset":"workspace-write"}}`,
		`{"type":"model/selection","seq":1,"time":1700000000020,"data":{"provider":"cch","model":"deepseek-flash-v4.1","reasoningEffort":"max"}}`,
		`{"type":"request/context","seq":2,"time":1700000000030,"data":{"provider":"cch","model":"deepseek-flash-v4.1","contextWindow":1000000}}`,
		`{"type":"turn/start","seq":3,"time":1700000000040,"data":{"turn":1}}`,
		`{"type":"user/message","seq":4,"time":1700000000050,"data":{"id":"u1","role":"user","source":{"kind":"user"},"content":[{"type":"text","text":"帮我看下 main.go"}]}}`,
		`{"type":"user/message","seq":5,"time":1700000000051,"data":{"id":"sys1","role":"user","source":{"kind":"runtime-context"},"content":[{"type":"text","text":"<system-reminder>internal</system-reminder>"}]}}`,
		`{"type":"session/title","seq":6,"time":1700000000060,"data":{"title":"检查 main.go"}}`,
	}, "\n") + "\n"

	frame2 := strings.Join([]string{
		`{"type":"assistant/message","seq":7,"time":1700000001000,"data":{"turn":1,"step":1,"message":{"role":"assistant","content":[{"type":"reasoning","text":"先读文件"},{"type":"text","text":"我来读取 main.go。"}]},"usage":{"uncachedInputTokens":1200,"cacheReadTokens":300,"outputTokens":150}}}`,
		`{"type":"tool/call","seq":8,"time":1700000001100,"data":{"turn":1,"step":1,"callId":"call_1","name":"read","arguments":"{\"file_path\":\"main.go\"}"}}`,
		`{"type":"tool/result","seq":9,"time":1700000001200,"data":{"turn":1,"step":1,"message":{"role":"tool","toolCallId":"call_1","content":[{"type":"text","text":"package main"}]}}}`,
		`{"type":"compaction/summary","seq":10,"time":1700000001300,"data":{}}`,
		`{"type":"turn/end","seq":11,"time":1700000001500,"data":{"turn":1,"reason":{"kind":"completed"}}}`,
	}, "\n") + "\n"

	// 串联两个合法 zstd 帧，再在末尾拼接一个半截损坏帧，验证自动截断恢复
	blob := compressZstdFrames(t, frame1, frame2)
	tornTail := []byte{0x28, 0xB5, 0x2F, 0xFD, 0x20, 0x10} // valid magic + incomplete header
	logPath := filepath.Join(sdir, "session.v4.jsonl.zstd")
	if err := os.WriteFile(logPath, append(blob, tornTail...), 0o600); err != nil {
		t.Fatal(err)
	}

	// 写一个子代理会话（origin: subagent, parentSession: sid, turnOpen: true）
	subFrame := strings.Join([]string{
		`{"type":"session","version":4,"id":"` + subID + `","createdAt":1700000000500,"cwd":` + dshJSONStr(proj) + `,"parentSession":"` + sid + `","origin":"subagent","isSeeded":false,"delegationDepth":1}`,
		`{"type":"turn/start","seq":0,"time":1700000000501,"data":{"turn":1}}`,
		`{"type":"user/message","seq":1,"time":1700000000502,"data":{"id":"su1","role":"user","source":{"kind":"user"},"content":[{"type":"text","text":"子代理检查测试"}]}}`,
		`{"type":"assistant/message","seq":2,"time":1700000000600,"data":{"turn":1,"step":1,"message":{"role":"assistant","content":[{"type":"text","text":"子代理执行中"}]}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(subDir, "session.v4.jsonl.zstd"), compressZstdFrames(t, subFrame), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newTestDshServer(t, dir, dshHome, "/nonexistent-dsh")
	all := s.dshAll()
	if len(all) != 1 {
		t.Fatalf("expected 1 top-level dsh session (subagent excluded), got %d", len(all))
	}
	if all[0].id != sid || all[0].title != "检查 main.go" || all[0].model != "cch/deepseek-flash-v4.1" || all[0].effort != "max" || all[0].mode != "workspace-write" {
		t.Fatalf("unexpected dsh meta: %+v", all[0])
	}

	parsed, err := parseDshLog(logPath)
	if err != nil {
		t.Fatalf("parseDshLog: %v", err)
	}
	// 期望：user(1) + assistant(thinking+text, 1) + tool_use(Read, 1) + tool_result(1) + compaction note(1) = 5 条（sys1 被过滤）
	if len(parsed.entries) != 5 {
		t.Fatalf("expected 5 entries, got %d: %+v", len(parsed.entries), parsed.entries)
	}
	if parsed.entries[0].Role != "user" || parsed.entries[0].Blocks[0].Text != "帮我看下 main.go" {
		t.Fatalf("unexpected user entry: %+v", parsed.entries[0])
	}
	if parsed.entries[1].Role != "assistant" || len(parsed.entries[1].Blocks) != 2 ||
		parsed.entries[1].Blocks[0].T != "thinking" || parsed.entries[1].Blocks[1].T != "text" {
		t.Fatalf("unexpected assistant entry: %+v", parsed.entries[1])
	}
	if parsed.entries[2].Blocks[0].Name != "Read" {
		t.Fatalf("expected normalized tool Read, got %+v", parsed.entries[2].Blocks[0])
	}
	if parsed.entries[3].Blocks[0].T != "tool_result" || parsed.entries[3].Blocks[0].Text != "package main" {
		t.Fatalf("unexpected tool_result: %+v", parsed.entries[3])
	}
	if parsed.entries[4].Role != "note" || parsed.entries[4].Blocks[0].Text != "上下文已压缩" {
		t.Fatalf("unexpected compaction note: %+v", parsed.entries[4])
	}
	if parsed.usage == nil || parsed.usage.TotalTokens != 1650 || parsed.usage.MaxTokens != 1000000 {
		t.Fatalf("unexpected usage: %+v", parsed.usage)
	}

	// 子代理任务追踪与详情接口
	tasks := s.dshTasks(sid)
	if len(tasks) != 1 || tasks[0].AgentID != subID {
		t.Fatalf("expected 1 running subagent %s, got %+v", subID, tasks)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/session/agent?agent=dsh&agent="+subID, nil)
	s.writeDshAgent(rec, req, sid, proj)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "子代理执行中") {
		t.Fatalf("writeDshAgent failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 删除进回收站并验证会话目录被完整迁走
	projCacheDir := filepath.Join(dshHome, "storages", "session_projcache", "sessions")
	_ = os.MkdirAll(projCacheDir, 0o755)
	_ = os.WriteFile(filepath.Join(projCacheDir, sid+".json"), []byte(`{}`), 0o600)
	dest, err := s.trashSession("demo", s.dshInfo(all[0]))
	if err != nil {
		t.Fatalf("trashSession: %v", err)
	}
	if _, err := os.Stat(sdir); !os.IsNotExist(err) {
		t.Fatalf("expected session dir moved out of %s", sdir)
	}
	if _, err := os.Stat(filepath.Join(dest, sid, "session.v4.jsonl.zstd")); err != nil {
		t.Fatalf("expected trashed log in %s: %v", dest, err)
	}
	if len(s.dshAll()) != 0 {
		t.Fatalf("expected 0 sessions after trash, got %d", len(s.dshAll()))
	}
}

func TestDshConfigOverlayInheritance(t *testing.T) {
	dir := t.TempDir()
	dshHome := filepath.Join(dir, ".dsh")
	tuiDir := filepath.Join(dshHome, "profiles", "dsh-tui")
	acpDir := filepath.Join(dshHome, "profiles", "acp")
	_ = os.MkdirAll(tuiDir, 0o755)
	_ = os.MkdirAll(acpDir, 0o755)

	tuiPatch := `# User patch layer
- id: llm-pi-ai
  config:
    providers:
      cch:
        displayName: CCH Gateway
        apiKeyEnv: CCH_API_KEY
        api: openai-completions
        baseURL: https://example.com/v1
        reasoning: max
        models:
          - id: deepseek-flash-v4.1
            name: DeepSeek V4.1 Flash
            contextWindow: 1000000
            reasoningEfforts:
              off: null
              low: low
              high: high
              max: max

- id: agent-default-model
  config:
    provider: cch
    model: deepseek-flash-v4.1
    reasoningEffort: max

- id: dsh-tui
  config:
    fullscreen: true
    provider: cch
    model: deepseek-flash-v4.1
`
	if err := os.WriteFile(filepath.Join(tuiDir, "cordis.patch.yml"), []byte(tuiPatch), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acpDir, "cordis.patch.yml"), []byte("[]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newTestDshServer(t, dir, dshHome, "/nonexistent-dsh")
	ucfg := s.readDshUserConfig()
	if ucfg.defaultProvider != "cch" || ucfg.defaultModel != "deepseek-flash-v4.1" || ucfg.defaultEffort != "max" {
		t.Fatalf("unexpected defaults: %+v", ucfg)
	}
	if len(ucfg.models) != 1 || ucfg.models[0].ID != "deepseek-flash-v4.1" || len(ucfg.models[0].Efforts) != 4 {
		t.Fatalf("unexpected models: %+v", ucfg.models)
	}
	patchPath, cleanup, err := s.dshWritePatchOverlay("", "", filepath.Join(dir, "tmp-sess"))
	if err != nil {
		t.Fatalf("dshWritePatchOverlay: %v", err)
	}
	defer cleanup()
	raw, err := os.ReadFile(patchPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, "- id: llm-pi-ai") || !strings.Contains(text, "- id: acp") || !strings.Contains(text, "deepseek-flash-v4.1") {
		t.Fatalf("expected inherited provider & acp config in overlay:\n%s", text)
	}
	if strings.Contains(text, "- id: dsh-tui") {
		t.Fatalf("overlay must not leak dsh-tui UI row:\n%s", text)
	}
	if !strings.Contains(text, "session-persistence-jsonl") {
		t.Fatalf("expected temp session root override:\n%s", text)
	}
}

func TestDshAgentOfArgsAndWorkflowModes(t *testing.T) {
	cases := []struct {
		comm string
		args []string
		want string
		cli  bool
	}{
		{"dsh-tui", []string{"dsh-tui"}, agentDsh, true},
		{"dst", []string{"dst", "--resume", "abc"}, agentDsh, true},
		{"node", []string{"node", "/opt/homebrew/lib/node_modules/@deepseek-harness-tui/dsh-tui/bin/dsh-tui.js"}, agentDsh, true},
		{"dsh", []string{"dsh", "--profile", "dsh-tui"}, agentDsh, true},
		{"dsh", []string{"dsh", "--profile", "acp"}, "", true},
		{"dsh", []string{"dsh", "acp"}, "", true},
		{"dsh", []string{"dsh", "headless", "hello"}, "", true},
		{"dsh-tui", []string{"dsh-tui", "-p", "hello"}, "", true},
		{"dsh-tui", []string{"dsh-tui", "cli", "capabilities"}, "", true},
	}
	for _, tc := range cases {
		got, cli := agentOfArgs(tc.comm, tc.args)
		if got != tc.want || cli != tc.cli {
			t.Errorf("agentOfArgs(%q, %v) = (%q, %v), want (%q, %v)", tc.comm, tc.args, got, cli, tc.want, tc.cli)
		}
	}

	// 工作流权限模式归一与双向迁移
	m, err := normalizeWorkflowPermissionMode(agentDsh, "", true)
	if err != nil || m != "read-only" {
		t.Fatalf("dsh headless default = (%q, %v), want read-only", m, err)
	}
	m, err = normalizeWorkflowPermissionMode(agentDsh, "bypassPermissions", false)
	if err != nil || m != "danger-full-access" {
		t.Fatalf("dsh migrate bypassPermissions = (%q, %v)", m, err)
	}
	m, err = normalizeWorkflowPermissionMode(agentClaude, "workspace-write", false)
	if err != nil || m != "acceptEdits" {
		t.Fatalf("claude migrate workspace-write = (%q, %v)", m, err)
	}
}

func TestDshACPLiveChatPermissionsAndWorkflow(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	dshHome := filepath.Join(dir, ".dsh")
	_ = os.MkdirAll(dshHome, 0o755)
	fakeBin := writeFakeDshACPBin(t, dir)

	s := newTestDshServer(t, dir, dshHome, fakeBin)
	defer s.acp.shutdownAll()

	// 1. 启动新 ACP 网页对话（无需发送首条消息，先验目录、模型与初始状态）
	info, err := s.startChat(ChatStart{
		Agent:          agentDsh,
		Project:        "demo",
		PermissionMode: "workspace-write",
	})
	if err != nil {
		t.Fatalf("startChat dsh: %v", err)
	}
	if info.Agent != agentDsh || info.Via != viaACP || info.SessionID == "" || !strings.HasPrefix(info.ID, "ds-demo-") {
		t.Fatalf("unexpected ChatInfo: %+v", info)
	}
	if info.ResolvedModel != "cch/deepseek-flash-v4.1" || info.Effort != "max" {
		t.Fatalf("unexpected model/effort: model=%q resolved=%q effort=%q", info.Model, info.ResolvedModel, info.Effort)
	}

	// 2. 切换模型与 effort（session/set_config_option）
	if err := s.chats.setModel(info.ID, "cch/deepseek-v4-pro"); err != nil {
		t.Fatalf("setModel: %v", err)
	}
	if err := s.chats.setEffort(info.ID, "high"); err != nil {
		t.Fatalf("setEffort: %v", err)
	}
	updated := s.chatInfoOf(info.ID)
	if updated.ResolvedModel != "cch/deepseek-v4-pro" || updated.Effort != "high" {
		t.Fatalf("model/effort not updated: %+v", updated)
	}

	// 3. 发送触发权限审批的提示词，验证 PermissionReq 卡片挂起与 allow 放行
	if err := s.chats.send(info.ID, "NEED_PERM run check", nil, false); err != nil {
		t.Fatalf("send NEED_PERM: %v", err)
	}
	rm := s.chats.room(info.ID)
	var permID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rm.mu.Lock()
		if len(rm.pending) > 0 {
			permID = rm.pending[0].ID
			if rm.pending[0].Tool != "Bash" {
				t.Fatalf("expected mapped tool Bash, got %q", rm.pending[0].Tool)
			}
		}
		rm.mu.Unlock()
		if permID != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if permID == "" {
		t.Fatalf("expected pending PermissionReq for NEED_PERM")
	}
	if err := s.chats.respond(info.ID, PermissionAnswer{ID: permID, Choice: "allow"}); err != nil {
		t.Fatalf("respond permission: %v", err)
	}

	// 等本轮完成
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := s.chatInfoOf(info.ID); st.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st := s.chatInfoOf(info.ID); st.Status != "done" {
		t.Fatalf("expected status done, got %+v", st)
	}
	rm.mu.Lock()
	entries := append([]Entry(nil), rm.entries...)
	usage := rm.usage
	rm.mu.Unlock()
	if len(entries) < 4 {
		t.Fatalf("expected user + thinking + tool_use + tool_result + text entries, got %d: %+v", len(entries), entries)
	}
	if usage == nil || usage.TotalTokens != 4200 || usage.MaxTokens != 1000000 {
		t.Fatalf("unexpected live usage_update: %+v", usage)
	}

	// 4. 休眠后唤醒（session/resume）
	a, _ := s.status.get(info.ID)
	if err := s.sleepChat(TmuxSession{Name: info.ID, Used: time.Now().UnixMilli()}, a); err != nil {
		t.Fatalf("sleepChat: %v", err)
	}
	if s.acp.has(info.ID) {
		t.Fatalf("expected ACP process closed after sleep")
	}
	if !s.asleep(info.ID) {
		t.Fatalf("expected chat marked asleep")
	}
	// 模拟已落盘的 session 文件供 findSession 定位，然后发消息唤醒
	fakeSessDir := filepath.Join(dshHome, "sessions", "--demo--", info.SessionID)
	_ = os.MkdirAll(fakeSessDir, 0o755)
	hdr := `{"type":"session","version":4,"id":"` + info.SessionID + `","createdAt":1700000000000,"cwd":` + dshJSONStr(proj) + `,"isSeeded":false,"delegationDepth":0}` + "\n" +
		`{"type":"user/message","seq":0,"time":1700000000001,"data":{"id":"u0","role":"user","source":{"kind":"user"},"content":[{"type":"text","text":"NEED_PERM run check"}]}}` + "\n"
	_ = os.WriteFile(filepath.Join(fakeSessDir, "session.v4.jsonl.zstd"), compressZstdFrames(t, hdr), 0o600)
	s.dshInvalidate()
	if err := s.chats.send(info.ID, "hello after wake", nil, false); err != nil {
		t.Fatalf("wake & send failed: %v", err)
	}
	if !s.acp.has(info.ID) {
		t.Fatalf("expected ACP reconnected after wake")
	}

	// 5. 工作流常驻 ACP 流式执行器
	wfSess, err := startDshACPStreamSession(context.Background(), s, StreamStartOpts{
		TaskID:   "t1",
		RunID:    "r1",
		Role:     wfRoleDeveloper,
		WorkDir:  proj,
		Endpoint: RoleEndpoint{Agent: agentDsh, Model: "cch/deepseek-flash-v4.1", Effort: "max", PermissionMode: "danger-full-access"},
	})
	if err != nil {
		t.Fatalf("startDshACPStreamSession: %v", err)
	}
	turnRes, err := wfSess.SendTurn(context.Background(), "hello workflow")
	if err != nil {
		t.Fatalf("wfSess.SendTurn: %v", err)
	}
	if !strings.Contains(turnRes.Text, "ACK: hello workflow") {
		t.Fatalf("unexpected workflow text: %+v", turnRes)
	}
	_ = wfSess.Close()

	// 6. 工作流无头只读审查（runDshHeadlessJSON）
	revOut, err := runDshHeadlessJSON(context.Background(), s, HeadlessReviewOpts{
		WorkDir:  proj,
		Endpoint: RoleEndpoint{Agent: agentDsh, Model: "cch/deepseek-flash-v4.1", Effort: "max"},
		Prompt:   "RETURN_JSON review this",
		Schema:   `{"type":"object"}`,
		Timeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatalf("runDshHeadlessJSON: %v", err)
	}
	if !strings.Contains(string(revOut.StructuredOutput), `"verdict":"GO"`) {
		t.Fatalf("unexpected headless JSON: %s", string(revOut.StructuredOutput))
	}
}

func TestDshLiveACPSmoke(t *testing.T) {
	if os.Getenv("RCWEB_LIVE_DSH") != "1" {
		t.Skip("set RCWEB_LIVE_DSH=1 to run live smoke test against installed dsh")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, "workspace")
	dshHome := filepath.Join(home, ".dsh")
	state := t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", state)

	s := newServer(&Config{
		Root:      root,
		DshDir:    dshHome,
		DshBin:    "dsh",
		DshTuiBin: "dsh-tui",
		Password:  "test",
	})
	defer s.acp.shutdownAll()

	// 1. 实测真实 dsh --profile acp 目录探测耗时与 dsh-tui 配置继承（临时 session 目录不污染 ~/.dsh/sessions）
	t0 := time.Now()
	rawCat := s.dshCatalogWait(15 * time.Second)
	elapsed := time.Since(t0)
	t.Logf("live dshCatalogWait elapsed=%v catalog=%s", elapsed, string(rawCat))
	if !strings.Contains(string(rawCat), "deepseek-flash-v4.1") {
		t.Fatalf("expected inherited dsh-tui model in live catalog, got: %s", string(rawCat))
	}

	// 2. 实测解析本机真实 ~/.dsh/sessions 下的 zstd 会话日志
	all := s.dshAll()
	t.Logf("live dshAll count=%d", len(all))
	for _, sess := range all {
		parsed, err := parseDshLog(sess.path)
		if err != nil {
			t.Fatalf("parseDshLog(%s): %v", sess.path, err)
		}
		t.Logf("session %s title=%q model=%q entries=%d usage=%+v", sess.id, sess.title, sess.model, len(parsed.entries), parsed.usage)
	}

	// 3. 实测在临时目录走真实 dsh --profile acp 完整握手：initialize -> session/new -> set_config_option -> session/close
	tmpWork := t.TempDir()
	tmpSess := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	t1 := time.Now()
	client, err := startDshACPClient(ctx, s, dshACPStartOpts{
		WorkDir:         tmpWork,
		PermissionMode:  "workspace-write",
		TempSessionRoot: tmpSess,
	})
	if err != nil {
		t.Fatalf("startDshACPClient: %v", err)
	}
	defer client.close()
	caps, err := client.initialize(ctx)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	sid, meta, err := client.newSession(ctx, tmpWork)
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	curM, curE, models, efforts := parseACPConfigOptions(meta.ConfigOptions)
	t.Logf("live ACP boot+newSession=%v image=%v sid=%s model=%q effort=%q models=%d efforts=%v",
		time.Since(t1), caps.Image, sid, curM, curE, len(models), efforts)
	if len(models) == 0 {
		t.Fatalf("expected at least 1 live model from dsh acp")
	}
	if _, err := client.setConfigOption(ctx, sid, "reasoning_effort", "high"); err != nil {
		t.Fatalf("setConfigOption reasoning_effort=high: %v", err)
	}
	if err := client.closeSession(ctx, sid); err != nil {
		t.Fatalf("closeSession: %v", err)
	}
}

func newTestDshServer(t *testing.T, root, dshHome, dshBin string) *Server {
	t.Helper()
	t.Setenv("RCWEB_STATE_DIR", filepath.Join(root, "state"))
	cfg := &Config{
		Root:        root,
		Projects:    []string{"demo"},
		ClaudeDir:   filepath.Join(root, ".claude"),
		CodexDir:    filepath.Join(root, ".codex"),
		GrokDir:     filepath.Join(root, ".grok"),
		AgyDir:      filepath.Join(root, ".agy"),
		OmpDir:      filepath.Join(root, ".omp"),
		OpencodeDir: filepath.Join(root, ".opencode"),
		DshDir:      dshHome,
		DshBin:      dshBin,
		DshTuiBin:   dshBin,
		Password:    "test",
	}
	return newServer(cfg)
}

func dshJSONStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// writeFakeDshACPBin 构造一个纯 Node 的模拟 `dsh --profile acp` 可执行脚本，完整演练 ACP v1 JSON-RPC 2.0 协议。
func writeFakeDshACPBin(t *testing.T, dir string) string {
	t.Helper()
	script := `#!/usr/bin/env node
const readline = require("readline");
const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
let curModel = JSON.stringify(["cch", "deepseek-flash-v4.1"]);
let curEffort = "max";
let pendingPerm = null;
let sid = "22222222-3333-4444-8555-666666666666";

function send(obj) {
  process.stdout.write(JSON.stringify(obj) + "\n");
}
function cfgOpts() {
  return [
    {
      id: "model", name: "Model", category: "model", type: "select", currentValue: curModel,
      options: [{ group: "cch", name: "CCH", options: [
        { value: JSON.stringify(["cch", "deepseek-flash-v4.1"]), name: "DeepSeek V4.1 Flash" },
        { value: JSON.stringify(["cch", "deepseek-v4-pro"]), name: "DeepSeek V4 Pro" }
      ]}]
    },
    {
      id: "reasoning_effort", name: "Reasoning effort", category: "thought_level", type: "select", currentValue: curEffort,
      options: [{ value: "off", name: "Off" }, { value: "low", name: "Low" }, { value: "high", name: "High" }, { value: "max", name: "Max" }]
    }
  ];
}

rl.on("line", (line) => {
  if (!line.trim()) return;
  const msg = JSON.parse(line);
  if (msg.id && !msg.method && pendingPerm && String(msg.id) === String(pendingPerm.permId)) {
    const p = pendingPerm;
    pendingPerm = null;
    const allowed = msg.result?.outcome?.optionId === "allow-once";
    send({ jsonrpc: "2.0", method: "session/update", params: { sessionId: sid, update: {
      sessionUpdate: "tool_call_update", toolCallId: "tc_1", status: allowed ? "completed" : "failed",
      content: [{ type: "content", content: { type: "text", text: allowed ? "ok-allowed" : "denied" } }]
    }}});
    send({ jsonrpc: "2.0", method: "session/update", params: { sessionId: sid, update: {
      sessionUpdate: "agent_message_chunk", content: { type: "text", text: allowed ? "PERM_OK" : "PERM_DENIED" }
    }}});
    send({ jsonrpc: "2.0", method: "session/update", params: { sessionId: sid, update: {
      sessionUpdate: "usage_update", used: 4200, size: 1000000
    }}});
    send({ jsonrpc: "2.0", id: p.promptId, result: { stopReason: "end_turn" } });
    return;
  }
  switch (msg.method) {
    case "initialize":
      send({ jsonrpc: "2.0", id: msg.id, result: {
        protocolVersion: 1,
        agentInfo: { name: "fake-dsh-acp", version: "0.0.1" },
        agentCapabilities: { promptCapabilities: { image: false }, sessionCapabilities: { close: {}, list: {}, resume: {} } },
        authMethods: []
      }});
      break;
    case "session/new":
      send({ jsonrpc: "2.0", id: msg.id, result: { sessionId: sid, configOptions: cfgOpts() } });
      break;
    case "session/resume":
      sid = msg.params.sessionId || sid;
      send({ jsonrpc: "2.0", id: msg.id, result: { configOptions: cfgOpts() } });
      break;
    case "session/set_config_option":
      if (msg.params.configId === "model") curModel = msg.params.value;
      if (msg.params.configId === "reasoning_effort") curEffort = msg.params.value;
      send({ jsonrpc: "2.0", id: msg.id, result: { configOptions: cfgOpts() } });
      break;
    case "session/close":
      send({ jsonrpc: "2.0", id: msg.id, result: {} });
      break;
    case "session/cancel":
      if (pendingPerm) {
        const p = pendingPerm;
        pendingPerm = null;
        send({ jsonrpc: "2.0", id: p.promptId, result: { stopReason: "cancelled" } });
      }
      break;
    case "session/prompt": {
      const txt = (msg.params.prompt || []).map(b => b.text || "").join("\n");
      send({ jsonrpc: "2.0", method: "session/update", params: { sessionId: sid, update: {
        sessionUpdate: "agent_thought_chunk", content: { type: "text", text: "thinking..." }
      }}});
      if (txt.includes("NEED_PERM")) {
        send({ jsonrpc: "2.0", method: "session/update", params: { sessionId: sid, update: {
          sessionUpdate: "tool_call", toolCallId: "tc_1", title: "bash", status: "in_progress", rawInput: { command: "echo hi" }
        }}});
        pendingPerm = { promptId: msg.id, permId: 9001 };
        send({ jsonrpc: "2.0", id: 9001, method: "session/request_permission", params: {
          sessionId: sid, toolCall: { toolCallId: "tc_1" },
          options: [{ optionId: "allow-once", name: "Allow once", kind: "allow_once" }, { optionId: "reject-once", name: "Reject", kind: "reject_once" }]
        }});
        return;
      }
      const reply = txt.includes("RETURN_JSON") ? '{"verdict":"GO","summary":"ok"}' : ("ACK: " + txt);
      send({ jsonrpc: "2.0", method: "session/update", params: { sessionId: sid, update: {
        sessionUpdate: "agent_message_chunk", content: { type: "text", text: reply }
      }}});
      send({ jsonrpc: "2.0", id: msg.id, result: { stopReason: "end_turn" } });
      break;
    }
  }
});
`
	p := filepath.Join(dir, "fake-dsh")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}
