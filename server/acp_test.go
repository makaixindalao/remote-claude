package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeFakeUnifiedACPBin 构造支持 agy / opencode 真实线格式行为的伪 ACP 服务脚本（Python3）。
func writeFakeUnifiedACPBin(t *testing.T, dir, mode string) string {
	t.Helper()
	script := `#!/usr/bin/env python3
import json, os, sys

flavor = ` + dshJSONStr(mode) + `
cur_model = "gemini-4-neon" if flavor == "agy" else "cch/deepseek-flash-v4.1"
cur_effort = "high" if flavor == "agy" else "default"
cur_mode = "default" if flavor == "agy" else "build"
sid = "10671135-1812-4ddb-8a85-da1d3628d2b6" if flavor == "agy" else "ses_01testopencode9999"
args_joined = " ".join(sys.argv[1:])
tc_seq = 0

def cfg():
    if flavor == "agy":
        return [
            {"id":"model","name":"Model","category":"model","type":"select","currentValue":cur_model,
             "options":[{"value":"gemini-4-neon","name":"Gemini Neon"},{"value":"claude-opus-5-5","name":"Claude Opus 5.5"}]},
            {"id":"thought_level","name":"Thinking Level","category":"thought_level","type":"select","currentValue":cur_effort,
             "options":[{"value":"low","name":"Low"},{"value":"medium","name":"Medium"},{"value":"high","name":"High"}]},
            {"id":"mode","name":"Mode","category":"mode","type":"select","currentValue":cur_mode,
             "options":[{"value":"default","name":"Default"},{"value":"accept-edits","name":"Accept edits"},{"value":"auto","name":"Auto"},{"value":"plan","name":"Plan"}]},
        ]
    return [
        {"id":"model","name":"Model","category":"model","type":"select","currentValue":cur_model,
         "options":[{"value":"cch/deepseek-flash-v4.1","name":"CCH / DeepSeek V4.1 Flash"},{"value":"opencode/big-pickle","name":"OpenCode / Big Pickle"}]},
        {"id":"effort","name":"Effort","category":"thought_level","type":"select","currentValue":cur_effort,
         "options":[{"value":"low","name":"Low"},{"value":"high","name":"High"},{"value":"max","name":"Max"},{"value":"default","name":"Default"}]},
        {"id":"mode","name":"Session Mode","category":"mode","type":"select","currentValue":cur_mode,
         "options":[{"value":"build","name":"Build"},{"value":"plan","name":"Plan"}]},
    ]

def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    rid = req.get("id")
    m = req.get("method", "")
    p = req.get("params") or {}
    if m == "initialize":
        caps = {
            "loadSession": True,
            "promptCapabilities": {"image": True},
            "sessionCapabilities": {"close": {}, "delete": {}}
        }
        if flavor != "load-only":
            caps["sessionCapabilities"]["resume"] = {}
        send({"jsonrpc":"2.0","id":rid,"result":{"protocolVersion":1,"agentCapabilities":caps}})
    elif m == "session/new":
        send({"jsonrpc":"2.0","id":rid,"result":{"sessionId":sid,"configOptions":cfg()}})
    elif m == "session/resume":
        if flavor == "load-only":
            send({"jsonrpc":"2.0","id":rid,"error":{"code":-32601,"message":"method not found"}})
            continue
        send({"jsonrpc":"2.0","id":rid,"result":{"sessionId":p.get("sessionId", sid),"configOptions":cfg()}})
    elif m == "session/load":
        # 模拟 session/load 回放历史（客户端必须在 load 期间静默丢弃，不得重复落盘）
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":p.get("sessionId", sid),"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"REPLAYED_OLD"}}}})
        send({"jsonrpc":"2.0","id":rid,"result":{"sessionId":p.get("sessionId", sid),"configOptions":cfg()}})
    elif m == "session/set_config_option":
        cid = p.get("configId")
        val = p.get("value")
        if val == "FAIL_MODEL" or val == "FAIL_MODE":
            send({"jsonrpc":"2.0","id":rid,"error":{"code":-32602,"message":"rejected " + val}})
            continue
        if cid == "model":
            cur_model = val
        elif cid in ("thought_level", "effort"):
            cur_effort = val
        elif cid == "mode":
            cur_mode = val
        send({"jsonrpc":"2.0","id":rid,"result":{"configOptions":cfg()}})
    elif m == "session/prompt":
        tc_seq += 1
        oc_cid = f"tc_oc_{tc_seq}"
        agy_cid = f"tc_agy_{tc_seq}"
        txt = "".join(b.get("text","") for b in (p.get("prompt") or []))
        # 1. 多段思考碎片（应聚合为 1 条 thinking Entry）
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"step "}}}})
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"one"}}}})
        if flavor == "opencode":
            # OpenCode 真实行为：tool_call(pending, 仅 cwd) -> tool_call_update(in_progress, 补全 command) -> completed
            send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{
                "sessionUpdate":"tool_call","toolCallId":oc_cid,"name":"shell","title":"shell","status":"pending","rawInput":{"cwd":"/tmp"}}}})
            if "NEED_PERM" in txt:
                send({"jsonrpc":"2.0","id":f"perm-oc-{tc_seq}","method":"session/request_permission","params":{
                    "sessionId":sid,
                    "toolCall":{"toolCallId":oc_cid,"name":"shell","title":"echo ok","rawInput":{"command":"echo ok"}},
                    "options":[{"optionId":"oc-once","name":"Allow once","kind":"allow_once"},{"optionId":"oc-always","name":"Allow always","kind":"allow_always"},{"optionId":"oc-deny","name":"Reject","kind":"reject_once"}]
                }})
                ans = json.loads(sys.stdin.readline())
                oid = ans.get("result",{}).get("outcome",{}).get("optionId","")
                send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{
                    "sessionUpdate":"tool_call_update","toolCallId":oc_cid,"status":"completed",
                    "content":[{"type":"content","content":{"type":"text","text":"perm=" + oid}}]}}})
            else:
                send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{
                    "sessionUpdate":"tool_call_update","toolCallId":oc_cid,"status":"in_progress","title":"echo hi","rawInput":{"command":"echo hi","cwd":"/tmp"}}}})
                send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{
                    "sessionUpdate":"tool_call_update","toolCallId":oc_cid,"status":"completed",
                    "content":[{"type":"content","content":{"type":"text","text":"hi\n"}}],
                    "rawOutput":{"metadata":{"exit":0}}}}})
            send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"session_info_update","title":"Auto OpenCode Title"}}})
            send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"usage_update","used":6535,"size":1000000}}})
        else:
            # AGY 真实行为：tool_call(in_progress, run_command) -> request_permission(allow/deny) -> completed
            send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{
                "sessionUpdate":"tool_call","toolCallId":agy_cid,"name":"run_command","title":"echo agy","status":"in_progress",
                "rawInput":{"CommandLine":"echo agy"}}}})
            perm_res = "no-perm"
            if "NEED_PERM" in txt:
                send({"jsonrpc":"2.0","id":f"perm-agy-{tc_seq}","method":"session/request_permission","params":{
                    "sessionId":sid,
                    "toolCall":{"toolCallId":agy_cid,"name":"run_command","title":"echo agy","rawInput":{"CommandLine":"echo agy"}},
                    "options":[{"optionId":"allow","name":"Allow","kind":"allow_once"},{"optionId":"deny","name":"Deny","kind":"reject_once"}]
                }})
                ans = json.loads(sys.stdin.readline())
                perm_res = ans.get("result",{}).get("outcome",{}).get("optionId","")
            send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{
                "sessionUpdate":"tool_call_update","toolCallId":agy_cid,"status":"completed",
                "content":[{"type":"content","content":{"type":"text","text":"agy:" + perm_res + ":" + cur_mode + ":" + ("BYPASS" if "--dangerously-skip-permissions" in args_joined else "NORM")}}]}}})
            send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"session_info_update","title":"Auto AGY Title"}}})
            send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"usage_update","used":15093,"size":1048576}}})
        # 2. 多段回复碎片（应流式发 delta，并在轮次结束时合并为 1 条 text Entry）
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Hello, "}}}})
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ACP!"}}}})
        send({"jsonrpc":"2.0","id":rid,"result":{"stopReason":"end_turn"}})
    elif m == "session/close":
        send({"jsonrpc":"2.0","id":rid,"result":{}})
    elif m == "session/cancel":
        pass
`
	p := filepath.Join(dir, "fake-"+mode+"-acp")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func newTestACPServer(t *testing.T, root, agyBin, ocBin string) *Server {
	t.Helper()
	t.Setenv("RCWEB_STATE_DIR", filepath.Join(root, "state"))
	return newServer(&Config{
		Root:        root,
		Projects:    []string{"demo"},
		ClaudeDir:   filepath.Join(root, ".claude"),
		CodexDir:    filepath.Join(root, ".codex"),
		GrokDir:     filepath.Join(root, ".grok"),
		AgyDir:      filepath.Join(root, ".agy"),
		OmpDir:      filepath.Join(root, ".omp"),
		OpencodeDir: filepath.Join(root, "xdg", "opencode"),
		DshDir:      filepath.Join(root, ".dsh"),
		AgyBin:      agyBin,
		OpencodeBin: ocBin,
		Password:    "test",
	})
}

func TestOpencodeACPChatLifecycleAndModes(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeOC := writeFakeUnifiedACPBin(t, dir, "opencode")
	s := newTestACPServer(t, dir, "/nonexistent-agy", fakeOC)
	defer s.acp.shutdownAll()

	// 1. 启动 OpenCode ACP 对话（带 plan 模式）
	info, err := s.startChat(ChatStart{
		Agent:          agentOpencode,
		Project:        "demo",
		PermissionMode: "plan",
	})
	if err != nil {
		t.Fatalf("startChat opencode: %v", err)
	}
	if info.Agent != agentOpencode || info.Via != viaACP || info.PermissionMode != "plan" {
		t.Fatalf("unexpected ChatInfo: %+v", info)
	}
	if info.Effort != "" {
		t.Fatalf("opencode default effort should normalize to empty, got %q", info.Effort)
	}

	// 2. 订阅 WS 检查 delta 实时流式推送与最终聚合为单条 Entry
	rm, sub, _, ok := s.chats.subscribe(info.ID)
	if !ok {
		t.Fatalf("subscribe failed")
	}
	defer s.chats.unsubscribe(rm, sub)

	// 3. 发送普通消息：验证 OpenCode pending->in_progress 补全入参 + thinking/text 聚合 + session_info_update 标题
	if err := s.chats.send(info.ID, "run echo", nil, false); err != nil {
		t.Fatalf("send: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := s.chatInfoOf(info.ID); st.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := s.chatInfoOf(info.ID)
	if st.Status != "done" || st.Title != "Auto OpenCode Title" {
		t.Fatalf("expected done + auto title, got %+v", st)
	}
	rm.mu.Lock()
	entries := append([]Entry(nil), rm.entries...)
	usage := rm.usage
	rm.mu.Unlock()
	// 期望恰好 5 条：user + 1 条聚合 thinking("step one") + 1 条完整 tool_use(Bash command="echo hi") + tool_result("hi\n") + 1 条聚合 text("Hello, ACP!")
	if len(entries) != 5 {
		t.Fatalf("expected 5 coalesced entries, got %d: %+v", len(entries), entries)
	}
	if entries[1].Blocks[0].T != "thinking" || entries[1].Blocks[0].Text != "step one" {
		t.Fatalf("thinking not coalesced: %+v", entries[1])
	}
	if entries[2].Blocks[0].T != "tool_use" || entries[2].Blocks[0].Name != "Bash" || !strings.Contains(string(entries[2].Blocks[0].Input), `"echo hi"`) {
		t.Fatalf("pending tool_call was not enriched on in_progress: %+v", entries[2])
	}
	if entries[3].Blocks[0].T != "tool_result" || strings.TrimSpace(entries[3].Blocks[0].Text) != "hi" {
		t.Fatalf("unexpected tool_result: %+v", entries[3])
	}
	if entries[4].Blocks[0].T != "text" || entries[4].Blocks[0].Text != "Hello, ACP!" {
		t.Fatalf("text chunks not coalesced: %+v", entries[4])
	}
	if usage == nil || usage.TotalTokens != 6535 || usage.MaxTokens != 1000000 {
		t.Fatalf("unexpected usage: %+v", usage)
	}

	// 验证订阅通道收到了流式 delta
	var deltas strings.Builder
	for {
		select {
		case raw := <-sub.ch:
			var m struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(raw, &m) == nil && m.Type == "delta" {
				deltas.WriteString(m.Text)
			}
		default:
			goto checkedDeltas
		}
	}
checkedDeltas:
	if deltas.String() != "Hello, ACP!" {
		t.Fatalf("expected streamed deltas 'Hello, ACP!', got %q", deltas.String())
	}

	// 4. 在线切到 auto 模式：服务端切 build，客户端自动批准 NEED_PERM（不挂卡片）
	if err := s.chats.setMode(info.ID, "auto"); err != nil {
		t.Fatalf("setMode auto: %v", err)
	}
	if s.chatInfoOf(info.ID).PermissionMode != "auto" {
		t.Fatalf("mode not updated to auto: %+v", s.chatInfoOf(info.ID))
	}
	if err := s.chats.send(info.ID, "NEED_PERM auto test", nil, false); err != nil {
		t.Fatalf("send NEED_PERM in auto: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rm.mu.Lock()
		n := len(rm.entries)
		rm.mu.Unlock()
		if n >= 10 && s.chatInfoOf(info.ID).Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rm.mu.Lock()
	lastEntries := append([]Entry(nil), rm.entries...)
	rm.mu.Unlock()
	foundAutoPerm := false
	for _, e := range lastEntries {
		for _, b := range e.Blocks {
			if b.T == "tool_result" && strings.Contains(b.Text, "perm=oc-once") {
				foundAutoPerm = true
			}
		}
	}
	if !foundAutoPerm {
		t.Fatalf("expected auto mode to auto-select oc-once, entries=%+v", lastEntries)
	}

	// 5. 切回 build 模式后 NEED_PERM 应弹出带 CanAlways=true 的权限卡片
	if err := s.chats.setMode(info.ID, "build"); err != nil {
		t.Fatalf("setMode build: %v", err)
	}
	if err := s.chats.send(info.ID, "NEED_PERM card test", nil, false); err != nil {
		t.Fatalf("send NEED_PERM in build: %v", err)
	}
	var permReq *PermissionReq
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rm.mu.Lock()
		if len(rm.pending) > 0 {
			permReq = rm.pending[0]
		}
		rm.mu.Unlock()
		if permReq != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if permReq == nil || !permReq.CanAlways {
		t.Fatalf("expected pending PermissionReq with CanAlways=true, got %+v", permReq)
	}
	if err := s.chats.respond(info.ID, PermissionAnswer{ID: permReq.ID, Choice: "always"}); err != nil {
		t.Fatalf("respond always: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := s.chatInfoOf(info.ID); st.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 6. 验证 handleCloseChat 直接通过 ACP 关闭，不会误走 tmux interruptOpencode 报错
	req := httptest.NewRequest(http.MethodDelete, "/api/chats/"+info.ID, nil)
	req.SetPathValue("id", info.ID)
	rec := httptest.NewRecorder()
	s.handleCloseChat(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handleCloseChat failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if s.acp.has(info.ID) {
		t.Fatalf("expected ACP chat removed after close")
	}
}

func TestAgyACPChatPermissionsModesAndFailFast(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeAgy := writeFakeUnifiedACPBin(t, dir, "agy")
	s := newTestACPServer(t, dir, fakeAgy, "/nonexistent-oc")
	defer s.acp.shutdownAll()

	// 1. 显式指定被拒绝的模型时启动必须 fail-fast，不能静默用错误模型继续
	if _, err := s.startChat(ChatStart{
		Agent:          agentAgy,
		Project:        "demo",
		Model:          "FAIL_MODEL",
		PermissionMode: "auto",
	}); err == nil {
		t.Fatalf("expected fail-fast error when set_config_option model is rejected")
	}

	// 2. 正常启动 AGY ACP 对话（default 模式），验证在线切模型/thought_level/模式及 allow/deny 权限卡片
	info, err := s.startChat(ChatStart{
		Agent:          agentAgy,
		Project:        "demo",
		PermissionMode: "default",
	})
	if err != nil {
		t.Fatalf("startChat agy: %v", err)
	}
	if info.Agent != agentAgy || info.Via != viaACP || info.PermissionMode != "default" {
		t.Fatalf("unexpected AGY ChatInfo: %+v", info)
	}
	if err := s.chats.setModel(info.ID, "claude-opus-5-5"); err != nil {
		t.Fatalf("setModel agy: %v", err)
	}
	if err := s.chats.setEffort(info.ID, "low"); err != nil {
		t.Fatalf("setEffort agy: %v", err)
	}
	if err := s.chats.setMode(info.ID, "accept-edits"); err != nil {
		t.Fatalf("setMode agy accept-edits: %v", err)
	}
	// 运行中不允许切入 bypassPermissions
	if err := s.chats.setMode(info.ID, "bypassPermissions"); err == nil {
		t.Fatalf("expected error switching live AGY chat into bypassPermissions")
	}

	// 发送需要审批的命令，验证使用服务端提供的 optionId="allow" 且 CanAlways=false
	if err := s.chats.send(info.ID, "NEED_PERM agy", nil, false); err != nil {
		t.Fatalf("send agy: %v", err)
	}
	rm := s.chats.room(info.ID)
	var permReq *PermissionReq
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rm.mu.Lock()
		if len(rm.pending) > 0 {
			permReq = rm.pending[0]
		}
		rm.mu.Unlock()
		if permReq != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if permReq == nil || permReq.Tool != "Bash" || permReq.CanAlways {
		t.Fatalf("unexpected AGY permission req: %+v", permReq)
	}
	if err := s.chats.respond(info.ID, PermissionAnswer{ID: permReq.ID, Choice: "allow"}); err != nil {
		t.Fatalf("respond agy allow: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := s.chatInfoOf(info.ID); st.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rm.mu.Lock()
	gotResult := ""
	for _, e := range rm.entries {
		for _, b := range e.Blocks {
			if b.T == "tool_result" {
				gotResult = b.Text
			}
		}
	}
	rm.mu.Unlock()
	if gotResult != "agy:allow:accept-edits:NORM" {
		t.Fatalf("unexpected AGY tool_result: %q", gotResult)
	}

	// 3. 验证 bypassPermissions 启动携带 --dangerously-skip-permissions 且不可切出
	s.acp.closeChat(info.ID)
	info2, err := s.startChat(ChatStart{
		Agent:          agentAgy,
		Project:        "demo",
		PermissionMode: "bypassPermissions",
	})
	if err != nil {
		t.Fatalf("startChat agy bypass: %v", err)
	}
	if err := s.chats.setMode(info2.ID, "plan"); err == nil {
		t.Fatalf("expected error switching out of bypassPermissions")
	}
}

func TestACPLoadFallbackSuppressesReplayAndRecoverPreservesScanned(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	_ = os.MkdirAll(proj, 0o755)
	fakeLoadOnly := writeFakeUnifiedACPBin(t, dir, "load-only")

	// 1. 测试 session/resume 不支持时自动回退 session/load，且静默丢弃回放通知
	var updates int
	client, err := startACPClient(acpSpawnSpec{
		Agent:   agentOpencode,
		Bin:     fakeLoadOnly,
		WorkDir: proj,
		OnUpdate: func(_ string, _ json.RawMessage) {
			updates++
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	caps, err := client.initialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if caps.Resume || !caps.LoadSession {
		t.Fatalf("unexpected caps: %+v", caps)
	}
	meta, err := client.resumeSession(ctx, caps, "ses_old", proj)
	if err != nil {
		t.Fatalf("resumeSession fallback to session/load failed: %v", err)
	}
	if len(meta.ConfigOptions) == 0 {
		t.Fatalf("expected configOptions from session/load")
	}
	if updates != 0 {
		t.Fatalf("expected replay updates suppressed during session/load, got %d", updates)
	}

	// 2. 测试 recoverACPOnStart：把非 Scanned 的 ACP 对话标为休眠，但不误伤 Scanned（手动 tmux）会话
	s := newTestACPServer(t, dir, fakeLoadOnly, fakeLoadOnly)
	s.status.update("oc-demo-acp", true, func(a *agentState) {
		*a = agentState{Agent: agentOpencode, Scanned: false, SessionID: "ses_1", Cwd: proj, Status: "running"}
	})
	s.status.update("ag-demo-acp", true, func(a *agentState) {
		*a = agentState{Agent: agentAgy, Scanned: false, SessionID: "uuid-1", Cwd: proj, Status: "idle"}
	})
	s.status.update("oc-demo-manual", true, func(a *agentState) {
		*a = agentState{Agent: agentOpencode, Scanned: true, SessionID: "ses_2", Cwd: proj, Status: "idle"}
	})
	s.recoverACPOnStart()

	if a, _ := s.status.get("oc-demo-acp"); a.Asleep == 0 || a.Status != "idle" {
		t.Fatalf("expected oc-demo-acp marked asleep, got %+v", a)
	}
	if a, _ := s.status.get("ag-demo-acp"); a.Asleep == 0 {
		t.Fatalf("expected ag-demo-acp marked asleep, got %+v", a)
	}
	if a, _ := s.status.get("oc-demo-manual"); a.Asleep != 0 {
		t.Fatalf("expected manual tmux session untouched, got %+v", a)
	}
}

func TestLiveAgyAndOpencodeACPSmoke(t *testing.T) {
	if os.Getenv("RCWEB_LIVE_ACP") != "1" {
		t.Skip("set RCWEB_LIVE_ACP=1 to run live smoke test against installed opencode and agy")
	}
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	_ = os.MkdirAll(proj, 0o755)
	xdgOC := filepath.Join(dir, "xdg", "opencode")
	_ = os.MkdirAll(xdgOC, 0o755)

	home, _ := os.UserHomeDir()
	tmpAgyRel := "rcweb-smoke-agy-" + newID()[:8]
	tmpAgyAbs := filepath.Join(home, ".gemini", tmpAgyRel)
	defer os.RemoveAll(tmpAgyAbs)

	t.Setenv("RCWEB_STATE_DIR", filepath.Join(dir, "state"))
	s := newServer(&Config{
		Root:        dir,
		Projects:    []string{"demo"},
		AgyDir:      tmpAgyAbs,
		OpencodeDir: xdgOC,
		AgyBin:      "agy",
		OpencodeBin: "opencode",
		Password:    "test",
	})
	defer s.acp.shutdownAll()

	// 1. Live OpenCode ACP: startChat -> setMode(plan/auto/build) -> close
	t0 := time.Now()
	ocInfo, err := s.startChat(ChatStart{
		Agent:          agentOpencode,
		Project:        "demo",
		PermissionMode: "plan",
	})
	if err != nil {
		t.Fatalf("live opencode startChat: %v", err)
	}
	t.Logf("live opencode ACP boot=%v id=%s sid=%s model=%q mode=%q", time.Since(t0), ocInfo.ID, ocInfo.SessionID, ocInfo.Model, ocInfo.PermissionMode)
	if ocInfo.Via != viaACP || ocInfo.PermissionMode != "plan" {
		t.Fatalf("unexpected live opencode ChatInfo: %+v", ocInfo)
	}
	if err := s.chats.setMode(ocInfo.ID, "auto"); err != nil {
		t.Fatalf("live opencode setMode auto: %v", err)
	}
	if err := s.chats.setMode(ocInfo.ID, "build"); err != nil {
		t.Fatalf("live opencode setMode build: %v", err)
	}
	s.acp.closeChat(ocInfo.ID)

	// 2. Live AGY ACP: startChat -> setMode(plan/auto) -> setEffort(low) -> close
	t1 := time.Now()
	agyInfo, err := s.startChat(ChatStart{
		Agent:          agentAgy,
		Project:        "demo",
		PermissionMode: "auto",
	})
	if err != nil {
		t.Fatalf("live agy startChat: %v", err)
	}
	t.Logf("live agy ACP boot=%v id=%s sid=%s model=%q effort=%q mode=%q", time.Since(t1), agyInfo.ID, agyInfo.SessionID, agyInfo.Model, agyInfo.Effort, agyInfo.PermissionMode)
	if agyInfo.Via != viaACP || agyInfo.PermissionMode != "auto" {
		t.Fatalf("unexpected live agy ChatInfo: %+v", agyInfo)
	}
	if err := s.chats.setMode(agyInfo.ID, "plan"); err != nil {
		t.Fatalf("live agy setMode plan: %v", err)
	}
	if err := s.chats.setEffort(agyInfo.ID, "low"); err != nil {
		t.Fatalf("live agy setEffort low: %v", err)
	}
	s.acp.closeChat(agyInfo.ID)
}

func TestACPStreamOrderingInterruptQueueAndAutoRetry(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	// 专用伪 ACP：支持 BLOCK（可被 session/cancel 中断）、INTERLEAVE（文本与工具结果交错）、FAIL_503（触发自动重试）
	script := `#!/usr/bin/env python3
import json, sys, time, threading

sid = "ses_01retryqueueorder99"
cancel_ev = threading.Event()
prompt_count = 0

def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

def handle_prompt(rid, txt):
    global prompt_count
    prompt_count += 1
    cancel_ev.clear()
    if "BLOCK_TURN" in txt:
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"partial"}}}})
        cancel_ev.wait(timeout=5)
        send({"jsonrpc":"2.0","id":rid,"result":{"stopReason":"cancelled"}})
        return
    if "FAIL_ONCE" in txt and prompt_count == 1:
        send({"jsonrpc":"2.0","id":rid,"error":{"code":-32000,"message":"HTTP 503 service unavailable"}})
        return
    if "INTERLEAVE" in txt:
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{
            "sessionUpdate":"tool_call","toolCallId":"tc_i1","name":"shell","title":"shell","status":"in_progress","rawInput":{"command":"echo 1"}}}})
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{
            "sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"BeforeResult"}}}})
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{
            "sessionUpdate":"tool_call_update","toolCallId":"tc_i1","status":"completed","content":[{"type":"content","content":{"type":"text","text":"res1"}}]}}})
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{
            "sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"AfterResult"}}}})
        send({"jsonrpc":"2.0","id":rid,"result":{"stopReason":"end_turn"}})
        return
    send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"DONE:" + txt}}}})
    send({"jsonrpc":"2.0","id":rid,"result":{"stopReason":"end_turn"}})

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    rid = req.get("id")
    m = req.get("method", "")
    p = req.get("params") or {}
    if m == "initialize":
        send({"jsonrpc":"2.0","id":rid,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":True,"sessionCapabilities":{"resume":{},"close":{}}}}})
    elif m == "session/new":
        send({"jsonrpc":"2.0","id":rid,"result":{"sessionId":sid,"configOptions":[
            {"id":"model","category":"model","type":"select","currentValue":"cch/deepseek-flash-v4.1","options":[{"value":"cch/deepseek-flash-v4.1","name":"DS"}]},
            {"id":"mode","category":"mode","type":"select","currentValue":"auto","options":[{"value":"default","name":"Default"},{"value":"auto","name":"Auto"},{"value":"build","name":"Build"},{"value":"plan","name":"Plan"}]}
        ]}})
    elif m == "session/resume":
        send({"jsonrpc":"2.0","id":rid,"result":{"sessionId":p.get("sessionId", sid),"configOptions":[
            {"id":"model","category":"model","type":"select","currentValue":"cch/deepseek-flash-v4.1","options":[{"value":"cch/deepseek-flash-v4.1","name":"DS"}]},
            {"id":"mode","category":"mode","type":"select","currentValue":"auto","options":[{"value":"default","name":"Default"},{"value":"auto","name":"Auto"},{"value":"build","name":"Build"},{"value":"plan","name":"Plan"}]}
        ]}})
    elif m == "session/set_config_option":
        send({"jsonrpc":"2.0","id":rid,"result":{"configOptions":[
            {"id":"model","category":"model","type":"select","currentValue":"cch/deepseek-flash-v4.1","options":[{"value":"cch/deepseek-flash-v4.1","name":"DS"}]},
            {"id":"mode","category":"mode","type":"select","currentValue":p.get("value","auto"),"options":[{"value":"default","name":"Default"},{"value":"auto","name":"Auto"},{"value":"build","name":"Build"},{"value":"plan","name":"Plan"}]}
        ]}})
    elif m == "session/cancel":
        cancel_ev.set()
    elif m == "session/prompt":
        txt = "".join(b.get("text","") for b in (p.get("prompt") or []))
        threading.Thread(target=handle_prompt, args=(rid, txt), daemon=True).start()
    elif m == "session/close":
        send({"jsonrpc":"2.0","id":rid,"result":{}})
`
	fakeBin := filepath.Join(dir, "fake-oc-adv")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newTestACPServer(t, dir, "/nonexistent-agy", fakeBin)
	s.chats.retries.base = 30 * time.Millisecond
	defer s.acp.shutdownAll()

	info, err := s.startChat(ChatStart{Agent: agentOpencode, Project: "demo"})
	if err != nil {
		t.Fatalf("startChat: %v", err)
	}
	rm := s.chats.room(info.ID)

	// 1. 验证自动重试真正穿透 retrySend（不被 turnOpen 的 rm.offset==0 拦截）
	if err := s.chats.send(info.ID, "FAIL_ONCE", nil, false); err != nil {
		t.Fatalf("send FAIL_ONCE: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rm.mu.Lock()
		gotRetry := false
		for _, e := range rm.entries {
			for _, b := range e.Blocks {
				if b.T == "text" && strings.Contains(b.Text, "DONE:") && strings.Contains(b.Text, "自动重试") {
					gotRetry = true
				}
			}
		}
		rm.mu.Unlock()
		if gotRetry && s.chatInfoOf(info.ID).Status == "done" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if st := s.chatInfoOf(info.ID); st.Status != "done" {
		t.Fatalf("expected auto-retry to complete with status=done, got %+v", st)
	}

	// 2. 验证中断只停当前轮次，保留排队消息并自动接续执行
	if err := s.chats.send(info.ID, "BLOCK_TURN", nil, false); err != nil {
		t.Fatalf("send BLOCK_TURN: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	if err := s.chats.send(info.ID, "QUEUED_NEXT", nil, false); err != nil {
		t.Fatalf("send QUEUED_NEXT: %v", err)
	}
	if _, err := s.chats.interrupt(info.ID); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rm.mu.Lock()
		gotQueued := false
		for _, e := range rm.entries {
			for _, b := range e.Blocks {
				if b.T == "text" && b.Text == "DONE:QUEUED_NEXT" {
					gotQueued = true
				}
			}
		}
		rm.mu.Unlock()
		if gotQueued && s.chatInfoOf(info.ID).Status == "done" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	rm.mu.Lock()
	foundQueued := false
	for _, e := range rm.entries {
		for _, b := range e.Blocks {
			if b.T == "text" && b.Text == "DONE:QUEUED_NEXT" {
				foundQueued = true
			}
		}
	}
	rm.mu.Unlock()
	if !foundQueued {
		t.Fatalf("queued message was lost on interrupt instead of running next")
	}

	// 3. 验证 tool_call_update(completed) 先冲刷前序流式文本再落 tool_result，保持严格顺序
	if err := s.chats.send(info.ID, "INTERLEAVE", nil, false); err != nil {
		t.Fatalf("send INTERLEAVE: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rm.mu.Lock()
		n := len(rm.entries)
		last := ""
		if n > 0 && len(rm.entries[n-1].Blocks) > 0 {
			last = rm.entries[n-1].Blocks[0].Text
		}
		rm.mu.Unlock()
		if last == "AfterResult" && s.chatInfoOf(info.ID).Status == "done" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	rm.mu.Lock()
	var seq []string
	for _, e := range rm.entries {
		for _, b := range e.Blocks {
			if b.Text == "BeforeResult" || b.Text == "res1" || b.Text == "AfterResult" {
				seq = append(seq, b.T+":"+b.Text)
			}
		}
	}
	rm.mu.Unlock()
	if strings.Join(seq, " -> ") != "text:BeforeResult -> tool_result:res1 -> text:AfterResult" {
		t.Fatalf("unexpected interleaved order: %v", seq)
	}

	// 4. 验证 statusStore.sync 不会把长耗时(>90s)运行中的 ACP 会话误翻为 idle，也不会因快照遗漏删除存活 ACP 状态
	s.status.update(info.ID, false, func(a *agentState) {
		a.Status = "running"
		a.Since = time.Now().Add(-5 * time.Minute).UnixMilli()
	})
	s.status.sync(nil, map[string]int64{info.ID: time.Now().Add(-5 * time.Minute).UnixMilli()}, nil)
	if a, ok := s.status.get(info.ID); !ok || a.Status != "running" {
		t.Fatalf("status.sync corrupted live ACP running state: ok=%v state=%+v", ok, a)
	}

	// 5. 验证 archiveUnused 通过 killSession 成功关闭活跃 ACP 对话
	old := time.Now().Add(-10 * time.Minute).UnixMilli()
	s.status.update(info.ID, false, func(a *agentState) { a.Status = "idle" })
	s.status.update(info.ID, false, func(a *agentState) {
		a.Since = old
		a.Seen = old
	})
	now := time.Now().UnixMilli()
	tSess := TmuxSession{Name: info.ID, Agent: agentOpencode, Status: "idle", Used: now - 1000, ArchiveAt: now - 1, Via: viaACP}
	s.archiveUnused([]TmuxSession{tSess}, now)
	if s.acp.has(info.ID) {
		t.Fatalf("expected archiveUnused to close live ACP chat")
	}
}

func TestACPTerminalHandoffPreservesModeAndLegacySleepingSend(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	_ = os.MkdirAll(proj, 0o755)
	fakeOC := writeFakeUnifiedACPBin(t, dir, "opencode")
	s := newTestACPServer(t, dir, "/nonexistent-agy", fakeOC)
	s.cfg.TermSkipPermissions = true
	defer s.acp.shutdownAll()

	// 1. agentCommandFor 对 ACP 接力保留原模式，不被 TermSkipPermissions=true 提权
	dshCmd := s.agentCommandFor(agentDsh, "ds-demo-12345678", "12345678-1111-4111-8111-111111111111", "", "read-only")
	if !strings.Contains(dshCmd, "DSH_PERMISSION_MODE=read-only") || strings.Contains(dshCmd, "danger-full-access") {
		t.Fatalf("DSH handoff escalated mode: %s", dshCmd)
	}
	agyCmd := s.agentCommandFor(agentAgy, "ag-demo-12345678", "12345678-1111-4111-8111-111111111111", "", "plan")
	if !strings.Contains(agyCmd, "--mode plan") || strings.Contains(agyCmd, "--dangerously-skip-permissions") {
		t.Fatalf("AGY handoff escalated mode: %s", agyCmd)
	}
	ocCmd := s.agentCommandFor(agentOpencode, "oc-demo-99999999", "ses_01testopencode9999", "", "plan")
	if strings.Contains(ocCmd, "--auto") {
		t.Fatalf("OpenCode handoff escalated plan to --auto: %s", ocCmd)
	}

	// 2. 休眠中的 ACP 对话收到 mode=attach 时返回 409 且绝不误唤醒 ACP
	s.status.update("oc-demo-asleep", true, func(a *agentState) {
		*a = agentState{Agent: agentOpencode, Scanned: false, SessionID: "ses_01testopencode9999", Cwd: proj, Status: "idle", Asleep: time.Now().UnixMilli()}
	})
	rec := httptest.NewRecorder()
	s.handleTermWS(rec, httptest.NewRequest(http.MethodGet, "/ws/term?session=oc-demo-asleep&mode=attach", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for attach on asleep ACP chat, got %d body=%s", rec.Code, rec.Body.String())
	}
	if s.acp.has("oc-demo-asleep") {
		t.Fatalf("attach on asleep ACP chat must not wake ACP")
	}

	// 3. 升级前遗留的 Scanned=true 休眠 opencode 对话，首次 send 唤醒后直走 ACP 而不是报 tmux 不存在
	s.status.update("oc-demo-legacy", true, func(a *agentState) {
		*a = agentState{Agent: agentOpencode, Scanned: true, SessionID: "ses_01testopencode9999", Cwd: proj, Status: "idle", Asleep: time.Now().UnixMilli()}
	})
	if err := s.chats.send("oc-demo-legacy", "hello legacy", nil, false); err != nil {
		t.Fatalf("legacy sleeping send failed: %v", err)
	}
	if !s.acp.has("oc-demo-legacy") {
		t.Fatalf("expected legacy sleeping chat woken into ACP")
	}
}

func TestDshWorkflowSplitJSONChunksAndClosePermRace(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	_ = os.MkdirAll(proj, 0o755)
	// 故意把 JSON 拆成 5 个碎片（含纯空白分片）+ 发送 permission 请求同时 Close，验证无损拼接与零 panic
	script := `#!/usr/bin/env python3
import json, sys, threading, time

sid = "33333333-3333-4333-8333-333333333333"
def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    rid = req.get("id")
    m = req.get("method", "")
    p = req.get("params") or {}
    if m == "initialize":
        send({"jsonrpc":"2.0","id":rid,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":True,"sessionCapabilities":{"resume":{},"close":{}}}}})
    elif m == "session/new":
        send({"jsonrpc":"2.0","id":rid,"result":{"sessionId":sid,"configOptions":[{"id":"model","category":"model","type":"select","currentValue":"[\"cch\",\"deepseek-flash-v4.1\"]","options":[{"value":"[\"cch\",\"deepseek-flash-v4.1\"]","name":"DS"}]}]}})
    elif m == "session/prompt":
        txt = "".join(b.get("text","") for b in (p.get("prompt") or []))
        if "RACE_PERM" in txt:
            send({"jsonrpc":"2.0","id":"p1","method":"session/request_permission","params":{
                "sessionId":sid,"toolCall":{"toolCallId":"tc1","name":"shell","rawInput":{"command":"echo 1"}},
                "options":[{"optionId":"allow-once","name":"Allow","kind":"allow_once"},{"optionId":"reject-once","name":"Deny","kind":"reject_once"}]
            }})
            time.sleep(0.2)
            send({"jsonrpc":"2.0","id":rid,"result":{"stopReason":"cancelled"}})
            continue
        for chunk in ['{"ver', 'dict":', ' ', '"G', 'O"}']:
            send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":chunk}}}})
        send({"jsonrpc":"2.0","id":rid,"result":{"stopReason":"end_turn"}})
    elif m == "session/close":
        send({"jsonrpc":"2.0","id":rid,"result":{}})
`
	fakeBin := filepath.Join(dir, "fake-dsh-split")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newTestDshServer(t, dir, filepath.Join(dir, ".dsh"), fakeBin)
	defer s.acp.shutdownAll()

	// 1. 无头审查拆片 JSON 无损解析
	out, err := runDshHeadlessJSON(context.Background(), s, HeadlessReviewOpts{
		WorkDir:  proj,
		Endpoint: RoleEndpoint{Agent: agentDsh},
		Prompt:   "review",
		Timeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatalf("runDshHeadlessJSON split chunks failed: %v", err)
	}
	if string(out.StructuredOutput) != `{"verdict": "GO"}` {
		t.Fatalf("unexpected split JSON output: %s", string(out.StructuredOutput))
	}

	// 2. 流式工作流 onPermission 与 Close 并发无 panic/data race
	wf, err := startDshACPStreamSession(context.Background(), s, StreamStartOpts{
		TaskID:   "t1",
		RunID:    "r1",
		Role:     wfRoleDeveloper,
		WorkDir:  proj,
		Endpoint: RoleEndpoint{Agent: agentDsh, PermissionMode: "workspace-write"},
		CB: StreamCallbacks{
			OnPermission: func(_ WorkflowPermissionReq, reply func(bool, bool, string)) {
				time.Sleep(50 * time.Millisecond)
				reply(false, false, "closed")
			},
		},
	})
	if err != nil {
		t.Fatalf("startDshACPStreamSession: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = wf.SendTurn(context.Background(), "RACE_PERM")
	}()
	time.Sleep(25 * time.Millisecond)
	_ = wf.Close()
	<-done
}

func TestACPRound2ConvergenceRegressions(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	_ = os.MkdirAll(proj, 0o755)

	// 专用伪 ACP：STUCK_CANCEL 故意忽略 session/cancel（触发 2 秒隔离并重连恢复），其他消息正常回复
	script := `#!/usr/bin/env python3
import json, sys, threading, time

sid = "ses_01r2convergence88"
def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

def handle_prompt(rid, txt):
    if "STUCK_CANCEL" in txt:
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"stuck-part"}}}})
        time.sleep(30)
        return
    if "HOLD_BUSY" in txt:
        time.sleep(0.4)
        send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"DONE:" + txt}}}})
        send({"jsonrpc":"2.0","id":rid,"result":{"stopReason":"end_turn"}})
        return
    send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"DONE:" + txt}}}})
    send({"jsonrpc":"2.0","id":rid,"result":{"stopReason":"end_turn"}})

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    rid = req.get("id")
    m = req.get("method", "")
    p = req.get("params") or {}
    if m == "initialize":
        send({"jsonrpc":"2.0","id":rid,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":True,"sessionCapabilities":{"resume":{},"close":{}}}}})
    elif m == "session/new":
        send({"jsonrpc":"2.0","id":rid,"result":{"sessionId":sid,"configOptions":[
            {"id":"model","category":"model","type":"select","currentValue":"cch/deepseek-flash-v4.1","options":[{"value":"cch/deepseek-flash-v4.1","name":"DS"}]},
            {"id":"mode","category":"mode","type":"select","currentValue":"auto","options":[{"value":"default","name":"Default"},{"value":"auto","name":"Auto"},{"value":"build","name":"Build"},{"value":"plan","name":"Plan"}]}
        ]}})
    elif m == "session/resume":
        send({"jsonrpc":"2.0","id":rid,"result":{"sessionId":p.get("sessionId", sid),"configOptions":[
            {"id":"model","category":"model","type":"select","currentValue":"cch/deepseek-flash-v4.1","options":[{"value":"cch/deepseek-flash-v4.1","name":"DS"}]},
            {"id":"mode","category":"mode","type":"select","currentValue":"auto","options":[{"value":"default","name":"Default"},{"value":"auto","name":"Auto"},{"value":"build","name":"Build"},{"value":"plan","name":"Plan"}]}
        ]}})
    elif m == "session/set_config_option":
        send({"jsonrpc":"2.0","id":rid,"result":{"configOptions":[
            {"id":"model","category":"model","type":"select","currentValue":"cch/deepseek-flash-v4.1","options":[{"value":"cch/deepseek-flash-v4.1","name":"DS"}]},
            {"id":"mode","category":"mode","type":"select","currentValue":p.get("value","auto"),"options":[{"value":"default","name":"Default"},{"value":"auto","name":"Auto"},{"value":"build","name":"Build"},{"value":"plan","name":"Plan"}]}
        ]}})
    elif m == "session/prompt":
        txt = "".join(b.get("text","") for b in (p.get("prompt") or []))
        threading.Thread(target=handle_prompt, args=(rid, txt), daemon=True).start()
    elif m == "session/close":
        send({"jsonrpc":"2.0","id":rid,"result":{}})
`
	fakeBin := filepath.Join(dir, "fake-oc-r2")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newTestACPServer(t, dir, fakeBin, fakeBin)
	defer s.acp.shutdownAll()

	// 1. Scanned=true 休眠的 opencode/dsh 对话统一归属 ACP：isACPChat=true、Via=acp、mode=attach 返回 409 且不误唤醒
	s.status.update("oc-demo-scanned-asleep", true, func(a *agentState) {
		*a = agentState{Agent: agentOpencode, Scanned: true, SessionID: "ses_01r2convergence88", Cwd: proj, Status: "idle", Asleep: time.Now().UnixMilli()}
	})
	if !s.isACPChat("oc-demo-scanned-asleep") {
		t.Fatalf("expected Scanned=true sleeping opencode chat to be ACP-owned")
	}
	if ci := s.chatInfoOf("oc-demo-scanned-asleep"); ci.Via != viaACP {
		t.Fatalf("expected chatInfo.Via=acp for Scanned=true sleeping opencode chat, got %q", ci.Via)
	}
	rec := httptest.NewRecorder()
	s.handleTermWS(rec, httptest.NewRequest(http.MethodGet, "/ws/term?session=oc-demo-scanned-asleep&mode=attach", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for attach on Scanned=true sleeping ACP chat, got %d body=%s", rec.Code, rec.Body.String())
	}
	if s.acp.has("oc-demo-scanned-asleep") {
		t.Fatalf("attach on Scanned=true sleeping ACP chat must not wake ACP")
	}

	// 2. statusStore.scanned 正确落盘 DSH 的 read-only Mode / Model / Effort / ModelAt，
	//    且后续 probeDshTui 扫到更旧磁盘日志（workspace-write）时绝不借用新时间戳覆盖 read-only
	dshSID := "44444444-1111-4111-8111-111111111111"
	dshSessDir := filepath.Join(s.cfg.DshDir, "sessions", "proj-demo", dshSID)
	if err := os.MkdirAll(dshSessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dshLogPath := filepath.Join(dshSessDir, "session.v4.jsonl")
	oldLog := strings.Join([]string{
		`{"type":"session","id":"` + dshSID + `","cwd":` + dshJSONStr(proj) + `,"createdAt":1700000000000}`,
		`{"type":"permission/preset","data":{"preset":"workspace-write"}}`,
		`{"type":"user/message","data":{"content":"hi"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(dshLogPath, []byte(oldLog), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(dshLogPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	s.dshInvalidate()
	if sess, ok := s.dshByID(dshSID); !ok || sess.mode != "workspace-write" {
		t.Fatalf("expected fake stale DSH log parsed with mode=workspace-write, ok=%v sess=%+v", ok, sess)
	}

	now := time.Now().UnixMilli()
	s.status.scanned("ds-demo-handoff1", scanInfo{
		Agent:      agentDsh,
		Pid:        12345,
		SessionID:  dshSID,
		Cwd:        proj,
		Status:     "idle",
		Mode:       "read-only",
		Model:      "cch/deepseek-flash-v4.1",
		Effort:     "low",
		SettingsAt: now,
	}, "DSH ReadOnly")
	if st, ok := s.status.get("ds-demo-handoff1"); !ok || st.Mode != "read-only" || st.Model != "cch/deepseek-flash-v4.1" || st.Effort != "low" || st.ModelAt != now {
		t.Fatalf("DSH status.scanned dropped mode/model/effort: ok=%v st=%+v", ok, st)
	}
	prevSt, _ := s.status.get("ds-demo-handoff1")
	probe := s.probeDshTui(0, &TmuxSession{Name: "ds-demo-handoff1", Path: proj}, prevSt)
	s.status.scanned("ds-demo-handoff1", probe.scanInfo, probe.Title)
	if st, ok := s.status.get("ds-demo-handoff1"); !ok || st.Mode != "read-only" {
		t.Fatalf("stale DSH disk log overwrote handoff read-only mode: ok=%v st=%+v probe=%+v", ok, st, probe)
	}

	// 2b. 验证 writeJSONCtx 在 writeMu 被长时间阻塞时严格服从 ctx 超时不死锁，
	//     且 sendACPNoWake 在已持 waking.lock 且会话处于 Asleep 时立即报错绝不自死锁
	blockedClient := &acpClient{exited: make(chan struct{})}
	blockedClient.writeMu.Lock()
	ctxShort, cancelShort := context.WithTimeout(context.Background(), 50*time.Millisecond)
	errWrite := blockedClient.writeJSONCtx(ctxShort, map[string]string{"ping": "1"})
	cancelShort()
	blockedClient.writeMu.Unlock()
	if errWrite == nil || !strings.Contains(errWrite.Error(), "deadline exceeded") {
		t.Fatalf("expected writeJSONCtx to respect context deadline when writeMu blocked, got %v", errWrite)
	}
	unlockSelf := s.waking.lock("oc-demo-scanned-asleep")
	errNoWake := s.chats.sendACPNoWake("oc-demo-scanned-asleep", "no-deadlock", nil)
	unlockSelf()
	if errNoWake == nil {
		t.Fatalf("expected sendACPNoWake on sleeping chat to return error without waking/deadlocking")
	}
	// 同 SID 异名双休眠条目 A/B 时，原地恢复 A 绝不递归 wake(B) 引发 A↔B 互锁死锁
	dupSID := "55555555-1111-4111-8111-111111111111"
	if err := os.MkdirAll(filepath.Dir(s.agyDBPath(dupSID)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.agyDBPath(dupSID), []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.status.update("ag-demo-dup-a", true, func(a *agentState) {
		*a = agentState{Agent: agentAgy, SessionID: dupSID, Cwd: proj, Status: "idle", Asleep: now}
	})
	s.status.update("ag-demo-dup-b", true, func(a *agentState) {
		*a = agentState{Agent: agentAgy, SessionID: dupSID, Cwd: proj, Status: "idle", Asleep: now}
	})
	if err := s.wake("ag-demo-dup-a"); err != nil {
		t.Fatalf("wake duplicate-SID sleeping chat A should not deadlock or fail: %v", err)
	}
	s.acp.closeChat("ag-demo-dup-a")

	// 3. 活跃 ACP 正在运行或有排队消息时，终端接力返回 409 且不关闭连接、不丢失队列；
	//    同时验证 sendACPRetry 在运行中或 current()=false 时绝不入队
	info, err := s.startChat(ChatStart{Agent: agentAgy, Project: "demo", PermissionMode: "auto"})
	if err != nil {
		t.Fatalf("startChat: %v", err)
	}
	// 模拟真实 AGY 在磁盘落盘的会话 DB，使取消超时重置后 restoreChat 能按原 SID 恢复
	if err := os.MkdirAll(filepath.Dir(s.agyDBPath(info.SessionID)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.agyDBPath(info.SessionID), []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.chats.send(info.ID, "HOLD_BUSY", nil, false); err != nil {
		t.Fatalf("send HOLD_BUSY: %v", err)
	}
	if err := s.chats.send(info.ID, "KEEP_QUEUED", nil, false); err != nil {
		t.Fatalf("send KEEP_QUEUED: %v", err)
	}
	// 自动重试并发到达：正在运行，必须返回 errRetryMoot 且不增加队列长度
	if err := s.chats.sendACPRetry(info.ID, info.SessionID, "继续", func() bool { return true }); err != errRetryMoot {
		t.Fatalf("expected errRetryMoot for retry while running, got %v", err)
	}
	if q := s.chats.acpQueuedMsgs(info.ID); len(q) != 1 || q[0].Text != "KEEP_QUEUED" {
		t.Fatalf("auto-retry polluted queue or queue lost: %+v", q)
	}
	// 尝试终端接力忙碌中的 ACP 会话：必须返回 409，保持连接与队列完好
	recBusy := httptest.NewRecorder()
	s.handleTermWS(recBusy, httptest.NewRequest(http.MethodGet, "/ws/term?session="+info.ID+"&mode=agy&resume="+info.SessionID+"&project=demo", nil))
	if recBusy.Code != http.StatusConflict {
		t.Fatalf("expected 409 for handoff while busy/queued, got %d body=%s", recBusy.Code, recBusy.Body.String())
	}
	if !s.acp.has(info.ID) {
		t.Fatalf("rejected busy handoff must not close live ACP chat")
	}
	// 等待 HOLD_BUSY 和 KEEP_QUEUED 全部完成
	rm := s.chats.room(info.ID)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rm.mu.Lock()
		got := false
		for _, e := range rm.entries {
			for _, b := range e.Blocks {
				if b.T == "text" && b.Text == "DONE:KEEP_QUEUED" {
					got = true
				}
			}
		}
		rm.mu.Unlock()
		if got && s.chatInfoOf(info.ID).Status == "done" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	// 空闲但 current() 返回 false 时，sendACPRetry 同样必须返回 errRetryMoot
	if err := s.chats.sendACPRetry(info.ID, info.SessionID, "继续", func() bool { return false }); err != errRetryMoot {
		t.Fatalf("expected errRetryMoot when retry invalidated, got %v", err)
	}

	// 4. 异常退出窗口保护：即使 client.exited 已关（alive=false），只要仍在 hub 归属表内，status.sync 绝不删除状态
	ch, _ := s.acp.get(info.ID)
	if !s.acp.owned(info.ID) {
		t.Fatalf("expected s.acp.owned=true for registered chat")
	}
	fakeDead := &acpChat{name: "oc-demo-exiting", agent: agentOpencode, client: &acpClient{exited: make(chan struct{})}}
	close(fakeDead.client.exited)
	s.acp.mu.Lock()
	s.acp.chats[fakeDead.name] = fakeDead
	s.acp.mu.Unlock()
	s.status.update(fakeDead.name, true, func(a *agentState) {
		*a = agentState{Agent: agentOpencode, SessionID: "ses_exiting", Cwd: proj, Status: "idle", Asleep: 0}
	})
	s.status.sync(nil, nil, nil)
	if _, ok := s.status.get(fakeDead.name); !ok {
		t.Fatalf("status.sync deleted ACP chat during exiting window before Asleep was recorded")
	}
	s.acp.mu.Lock()
	delete(s.acp.chats, fakeDead.name)
	s.acp.mu.Unlock()

	// 5. 中断 2 秒取消超时隔离：旧进程不响应 session/cancel，隔离杀死旧进程并恢复新会话完成排队消息
	oldPID := ch.client.pid()
	if err := s.chats.send(info.ID, "STUCK_CANCEL", nil, false); err != nil {
		t.Fatalf("send STUCK_CANCEL: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := s.chats.send(info.ID, "AFTER_RESET_OK", nil, false); err != nil {
		t.Fatalf("send AFTER_RESET_OK: %v", err)
	}
	if _, err := s.chats.interrupt(info.ID); err != nil {
		t.Fatalf("interrupt STUCK_CANCEL: %v", err)
	}
	deadline = time.Now().Add(10 * time.Second)
	gotAfter := false
	for time.Now().Before(deadline) {
		rm.mu.Lock()
		for _, e := range rm.entries {
			for _, b := range e.Blocks {
				if b.T == "text" && b.Text == "DONE:AFTER_RESET_OK" {
					gotAfter = true
				}
			}
		}
		rm.mu.Unlock()
		if gotAfter && s.chatInfoOf(info.ID).Status == "done" {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !gotAfter {
		rm.mu.Lock()
		snap := append([]Entry(nil), rm.entries...)
		rm.mu.Unlock()
		t.Fatalf("queued message was not replayed on fresh ACP connection after cancel timeout; status=%+v entries=%+v", s.chatInfoOf(info.ID), snap)
	}
	if newCh, ok := s.acp.get(info.ID); !ok || newCh.client.pid() == oldPID {
		t.Fatalf("expected stuck ACP process (pid=%d) to be isolated and replaced, got ok=%v newCh=%v", oldPID, ok, newCh)
	}

	// 6. DSH 工作流严格配置校验（无效路由 / 不支持的 effort 必须 fail-fast，禁止静默跳过）
	dshBin := writeFakeDshACPBin(t, dir)
	ds := newTestDshServer(t, dir, filepath.Join(dir, ".dsh"), dshBin)
	defer ds.acp.shutdownAll()
	if _, err := startDshACPStreamSession(context.Background(), ds, StreamStartOpts{
		TaskID:   "t2",
		RunID:    "r2",
		Role:     wfRoleDeveloper,
		WorkDir:  proj,
		Endpoint: RoleEndpoint{Agent: agentDsh, Model: "invalid-no-slash"},
	}); err == nil {
		t.Fatalf("expected invalid DSH model route to fail-fast")
	}
	if _, err := startDshACPStreamSession(context.Background(), ds, StreamStartOpts{
		TaskID:   "t3",
		RunID:    "r3",
		Role:     wfRoleDeveloper,
		WorkDir:  proj,
		Endpoint: RoleEndpoint{Agent: agentDsh, Effort: "medium"},
	}); err == nil {
		t.Fatalf("expected unsupported DSH effort 'medium' to fail-fast")
	}
}

// TestACPBackgroundCommandsAndSubagents 验证原生 ACP（AGY / OpenCode / DSH）在未打开对话页时也能准确识别后台命令与子代理、
// 保持 background 状态不被休眠，以及后台结束后自动退场。
func TestACPBackgroundCommandsAndSubagents(t *testing.T) {
	// 1. AGY ACP：即使跳过 syncAgyLocked（保留 ACP 实时 entries），仍能同步主会话库里的后台命令与子代理调用映射
	g := newAgySubRig(t)
	s := newServer(&Config{Root: g.root, AgyDir: g.s.cfg.AgyDir, TmuxBin: noTmux(t), Password: "x"})
	defer s.workflows.shutdown()

	name := "ag-demo-bg"
	now := time.Now().UnixMilli()
	ch := &acpChat{
		s:      s,
		driver: agyACPDriver{},
		agent:  agentAgy,
		name:   name,
		sessionID: agyParentID,
		cwd:    g.root,
		client: &acpClient{exited: make(chan struct{})},
	}
	s.acp.mu.Lock()
	s.acp.chats[name] = ch
	s.acp.mu.Unlock()
	s.status.update(name, true, func(a *agentState) {
		*a = agentState{Agent: agentAgy, SessionID: agyParentID, Cwd: g.root, Status: "done", Since: now}
	})

	// 预先写入 1 条 ACP 实时 entry，验证 syncAgyTasksLocked 不会污染或清空 rm.entries
	rm := s.chats.room(name)
	rm.mu.Lock()
	rm.entries = []Entry{{Role: "assistant", Blocks: []Block{{T: "text", Text: "live-acp-entry"}}}}
	rm.mu.Unlock()

	// 无人订阅（未开对话页）时，hasBackground 直接刷新并同时识别出后台命令 + 子代理
	if !s.chats.hasBackground(name) {
		t.Fatal("AGY ACP 有后台命令和子代理时 hasBackground 必须为 true")
	}
	rm.mu.Lock()
	gotTasks := append([]Subagent(nil), rm.running...)
	entriesLen := len(rm.entries)
	entryText := rm.entries[0].Blocks[0].Text
	rm.mu.Unlock()
	if entriesLen != 1 || entryText != "live-acp-entry" {
		t.Fatalf("syncAgyTasksLocked 不得改动 ACP 实时 entries: len=%d text=%q", entriesLen, entryText)
	}
	if len(gotTasks) != 2 {
		t.Fatalf("AGY ACP 应同时识别出 1 个后台命令与 1 个子代理，got %+v", gotTasks)
	}
	var gotShell, gotSub Subagent
	for _, a := range gotTasks {
		if a.Kind == "shell" {
			gotShell = a
		} else {
			gotSub = a
		}
	}
	if gotShell.ToolUseID != "call_bg" || gotShell.Description != "Sleep" || gotShell.Step != "sleep 40 && echo bg-done" || !gotShell.Background {
		t.Fatalf("AGY ACP 后台命令字段不正确: %+v", gotShell)
	}
	if gotSub.ToolUseID != "call_a" || gotSub.AgentID != agyChildA || gotSub.Description != "Writer A" || gotSub.Step != "这就写" {
		t.Fatalf("AGY ACP 子代理应保留原始 call_a 映射与实时步骤: %+v", gotSub)
	}

	// statusStore.sync 结合 backgroundOf 应切到 background，且即使状态滞后为 done 时 sleepChat 仍拒绝休眠
	var agyNotices []Notice
	s.status.onNotice = func(n Notice) { agyNotices = append(agyNotices, n) }
	stDone, _ := s.status.get(name)
	if err := s.sleepChat(TmuxSession{Name: name, Used: now}, stDone); err != nil {
		t.Fatalf("sleepChat with stale done status: %v", err)
	}
	if s.asleep(name) || !s.acp.has(name) {
		t.Fatal("AGY ACP 状态滞后为 done 但有后台任务时绝不能休眠")
	}
	list := s.acpSessions()
	s.status.sync(list, nil, s.backgroundOf(list))
	if st, _ := s.status.get(name); st.Status != "background" {
		t.Fatalf("AGY ACP 后台运行中状态应为 background，got %+v", st)
	}
	st, _ := s.status.get(name)
	if err := s.sleepChat(TmuxSession{Name: name, Used: now}, st); err != nil {
		t.Fatalf("sleepChat: %v", err)
	}
	if s.asleep(name) || !s.acp.has(name) {
		t.Fatal("AGY ACP 存在后台任务时绝不能休眠")
	}

	// 后台命令完成且子代理停下后，hasBackground 变 false，sync 切回 done 并发 1 条「做完了」通知
	putStep(t, g.parent, 1, toolStep(agyStDone, "call_bg", "run_command", `{"CommandLine":"sleep 40 && echo bg-done"}`, "ok"))
	putSummary(t, g.sum, agyChildA, g.root, "CASCADE_RUN_STATUS_IDLE", "self", agyParentID)
	s.agy.mu.Lock()
	s.agy.stamp = ""
	s.agy.mu.Unlock()
	if s.chats.hasBackground(name) {
		t.Fatal("AGY ACP 后台命令和子代理都完成后 hasBackground 应为 false")
	}
	s.status.sync(list, nil, s.backgroundOf(list))
	if st, _ := s.status.get(name); st.Status != "done" {
		t.Fatalf("后台任务全完成后应从 background 切回 done，got %+v", st)
	}
	if len(agyNotices) != 1 || agyNotices[0].Kind != "done" {
		t.Fatalf("AGY 后台任务全完成后（未查看）应发 1 条 done 通知，got %+v", agyNotices)
	}
	// 若当前正在被查看（watched），background 结束切回 idle 且不发通知
	agyNotices = nil
	s.status.update(name, false, func(a *agentState) { a.Status = "background" })
	s.status.watch(name, true)
	s.status.sync(list, nil, s.backgroundOf(list))
	s.status.watch(name, false)
	if st, _ := s.status.get(name); st.Status != "idle" || len(agyNotices) != 0 {
		t.Fatalf("watched 状态下 background 结束应切回 idle 且不发通知: st=%+v notices=%+v", st, agyNotices)
	}

	// 2. OpenCode ACP：tool_call_update(task) 中返回 ses_ 子会话 ID 时跳过父 ID 并记录 callID → childID 映射
	ocName := "oc-demo-sub"
	ocCh := &acpChat{
		s:            s,
		driver:       opencodeACPDriver{},
		agent:        agentOpencode,
		name:         ocName,
		sessionID:    "ses_parent_oc",
		cwd:          g.root,
		client:       &acpClient{exited: make(chan struct{})},
		toolMeta:     map[string]acpToolCallMeta{},
		pendingTools: map[string]acpToolCallMeta{},
		seenTools:    map[string]bool{},
		seenResults:  map[string]bool{},
		activePerms:  map[string]func(){},
	}
	s.status.update(ocName, true, func(a *agentState) {
		*a = agentState{Agent: agentOpencode, SessionID: "ses_parent_oc", Cwd: g.root, Status: "running", Since: now}
	})
	ocCh.handleUpdate("ses_parent_oc", []byte(`{"sessionUpdate":"tool_call","toolCallId":"call_oc_task","name":"task","status":"in_progress","rawInput":{"description":"扫描"}}`))
	ocCh.handleUpdate("ses_parent_oc", []byte(`{"sessionUpdate":"tool_call_update","toolCallId":"call_oc_task","name":"task","status":"in_progress","rawOutput":{"childSessionID":"ses_child_123"}}`))
	// 后续 completed 文本提及另一条历史会话 ses_other_456，绝不能覆盖已有结构化子会话映射
	ocCh.handleUpdate("ses_parent_oc", []byte(`{"sessionUpdate":"tool_call_update","toolCallId":"call_oc_task","name":"task","status":"completed","rawOutput":{"output":"parent ses_parent_oc ref ses_other_456"}}`))
	ocRm := s.chats.room(ocName)
	ocRm.mu.Lock()
	mappedChild := ocRm.opencode.subs["call_oc_task"]
	ocRm.mu.Unlock()
	if mappedChild != "ses_child_123" {
		t.Fatalf("OpenCode ACP 应保留高可信结构化子会话映射，不被后续纯文本覆盖，got %q", mappedChild)
	}
	// 无结构化映射时纯文本仍可跳过父会话 ID 兜底提取
	ocCh.handleUpdate("ses_parent_oc", []byte(`{"sessionUpdate":"tool_call","toolCallId":"call_oc_fallback","name":"task","status":"in_progress","rawInput":{"description":"兜底"}}`))
	ocCh.handleUpdate("ses_parent_oc", []byte(`{"sessionUpdate":"tool_call_update","toolCallId":"call_oc_fallback","name":"task","status":"completed","rawOutput":{"output":"parent ses_parent_oc spawned ses_child_999"}}`))
	ocRm.mu.Lock()
	mappedFallback := ocRm.opencode.subs["call_oc_fallback"]
	ocRm.mu.Unlock()
	if mappedFallback != "ses_child_999" {
		t.Fatalf("OpenCode ACP 兜底文本提取应跳过父 ID，got %q", mappedFallback)
	}
	// writeOpencodeAgent 校验 room 映射子会话的实际父 ID：若指向非本父会话的其他会话，必须拒绝而非串号泄露
	s.acp.mu.Lock()
	s.acp.chats[ocName] = ocCh
	s.acp.mu.Unlock()
	s.opencode.mu.Lock()
	s.opencode.all = map[string]opencodeSession{
		"ses_other_456": {id: "ses_other_456", parentID: "ses_unrelated_parent", cwd: g.root},
	}
	s.opencode.at = time.Now()
	s.opencode.mu.Unlock()
	ocRm.mu.Lock()
	ocRm.opencode.subs["call_oc_poison"] = "ses_other_456"
	ocRm.mu.Unlock()
	recOc := httptest.NewRecorder()
	s.writeOpencodeAgent(recOc, httptest.NewRequest(http.MethodGet, "/api/chats/"+ocName+"/agent?tool=call_oc_poison", nil), "ses_parent_oc", "", g.root)
	if recOc.Code != http.StatusNotFound {
		t.Fatalf("writeOpencodeAgent 不得通过未校验 parentID 的 room 映射泄露无关会话: code=%d body=%s", recOc.Code, recOc.Body.String())
	}
	// 直接传 agent=ses_other_456（不属于 ses_parent_oc）同样必须被统一父归属校验拒绝
	recOcDirect := httptest.NewRecorder()
	s.writeOpencodeAgent(recOcDirect, httptest.NewRequest(http.MethodGet, "/api/chats/"+ocName+"/agent?agent=ses_other_456", nil), "ses_parent_oc", "", g.root)
	if recOcDirect.Code != http.StatusNotFound {
		t.Fatalf("writeOpencodeAgent 不得通过直接参数或 DB 回退泄露非本父会话的其他会话: code=%d body=%s", recOcDirect.Code, recOcDirect.Body.String())
	}

	// 3. DSH ACP：dshTasksFor 返回子代理最新步骤与 UpdatedAt、按 turn/start 重置跨轮旧步骤、
	//    在进程启动之后且 turnOpen=true 时即使静默超过 15 分钟也不被误淘汰，turn/end 后即时退场
	dshDir := t.TempDir()
	dshProj := filepath.Join(dshDir, "proj")
	if err := os.MkdirAll(dshProj, 0o755); err != nil {
		t.Fatal(err)
	}
	const dshParent = "11111111-1111-4111-8111-111111111111"
	const dshChild = "22222222-2222-4222-8222-222222222222"
	dshSubDir := filepath.Join(dshDir, ".dsh", "sessions", "p1", dshChild)
	if err := os.MkdirAll(dshSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	subLog := filepath.Join(dshSubDir, "session.v4.jsonl.zstd")
	subLines := strings.Join([]string{
		`{"type":"session","version":4,"id":"` + dshChild + `","createdAt":` + fmt.Sprintf("%d", now) + `,"cwd":` + dshJSONStr(dshProj) + `,"parentSession":"` + dshParent + `","origin":"subagent"}`,
		`{"type":"turn/start","seq":0,"time":` + fmt.Sprintf("%d", now+1) + `,"data":{"turn":1}}`,
		`{"type":"tool/call","seq":1,"time":` + fmt.Sprintf("%d", now+2) + `,"data":{"callId":"c1","name":"bash","arguments":"{\"command\":\"go test ./...\"}"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(subLog, compressZstdFrames(t, subLines), 0o600); err != nil {
		t.Fatal(err)
	}
	ds := newTestDshServer(t, dshDir, filepath.Join(dshDir, ".dsh"), "/nonexistent-dsh")
	defer ds.acp.shutdownAll()
	dtasks := ds.dshTasksFor(dshParent, os.Getpid())
	if len(dtasks) != 1 || dtasks[0].AgentID != dshChild || dtasks[0].UpdatedAt == 0 || !strings.Contains(dtasks[0].Step, "Bash · go test") {
		t.Fatalf("DSH 子代理应携带真实 Step 与 UpdatedAt: %+v", dtasks)
	}
	// 新轮次 turn/start 必须清空上一轮旧步骤，避免显示过时工具名
	subLinesTurn2 := subLines +
		`{"type":"turn/end","seq":2,"time":` + fmt.Sprintf("%d", now+5) + `,"data":{"turn":1}}` + "\n" +
		`{"type":"turn/start","seq":3,"time":` + fmt.Sprintf("%d", now+6) + `,"data":{"turn":2}}` + "\n"
	if err := os.WriteFile(subLog, compressZstdFrames(t, subLinesTurn2), 0o600); err != nil {
		t.Fatal(err)
	}
	if dtasks := ds.dshTasksFor(dshParent, os.Getpid()); len(dtasks) != 1 || dtasks[0].Step != "运行中" {
		t.Fatalf("DSH 子代理新轮次 turn/start 应清空上一轮旧 Step 并回落为「运行中」: %+v", dtasks)
	}
	// 早于当前存活进程启动秒（即使仅早 1 秒的快速重启场景）的僵尸 turnOpen，以及 pid=0 且超过 15 分钟静默的僵尸都应被过滤
	if startMS := procStartMs(os.Getpid()); startMS > 0 {
		justBeforeStart := time.UnixMilli(startMS - 1000)
		_ = os.Chtimes(subLog, justBeforeStart, justBeforeStart)
		if dtasks := ds.dshTasksFor(dshParent, os.Getpid()); len(dtasks) != 0 {
			t.Fatalf("早于当前进程启动秒 1s 的快速重启 DSH 历史僵尸应被过滤: %+v", dtasks)
		}
	}
	oldSub := time.Now().Add(-20 * time.Minute)
	_ = os.Chtimes(subLog, oldSub, oldSub)
	if dtasks := ds.dshTasksFor(dshParent, os.Getpid()); len(dtasks) != 0 {
		t.Fatalf("早于当前进程启动时间的 DSH 历史僵尸子代理应被 procStartMs 过滤: %+v", dtasks)
	}
	if dtasks := ds.dshTasksFor(dshParent, 0); len(dtasks) != 0 {
		t.Fatalf("无存活进程且超过 15 分钟静默的 DSH 僵尸子代理应被过滤: %+v", dtasks)
	}
	// 子代理写入 turn/end 后（即使尚未触发 scanTTL 全量重扫）应立刻从活跃列表退场
	subLinesDone := subLines + `{"type":"turn/end","seq":2,"time":` + fmt.Sprintf("%d", now+5) + `,"data":{"turn":1}}` + "\n"
	if err := os.WriteFile(subLog, compressZstdFrames(t, subLinesDone), 0o600); err != nil {
		t.Fatal(err)
	}
	if dtasks := ds.dshTasksFor(dshParent, os.Getpid()); len(dtasks) != 0 {
		t.Fatalf("DSH 子代理 turn/end 后应立即从活跃列表移除: %+v", dtasks)
	}
}
