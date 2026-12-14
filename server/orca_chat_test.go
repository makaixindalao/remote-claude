package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeOrcaChat：假 Orca 里的一个对话标签页
type fakeOrcaChat struct {
	id, worktree, agent, title, provider string
	model, effort, permission            string
	background                           bool   // Orca 报 working + monitoring：这一轮完了，后台还有活
	lead                                 string // Orca 报的主代理状态（mainAgent.state），空的 = 不报
}

// serveChat：假 Orca 里对话那几个接口（serve 拿着 f.mu 调进来）
func (f *fakeOrca) serveChat(method string, p map[string]any) (any, string, bool) {
	find := func() *fakeOrcaChat {
		id := p["sessionId"]
		if env, ok := p["envelope"].(map[string]any); ok {
			id = env["sessionId"]
		}
		for _, c := range f.chats {
			if c.id == id {
				return c
			}
		}
		return nil
	}
	switch method {
	case "session.tabs.listAll":
		snaps := map[string][]any{}
		for _, c := range f.chats {
			cs := map[string]any{"state": "done", "updatedAt": 5000}
			if c.background {
				cs = map[string]any{"state": "working", "workingMode": "monitoring", "updatedAt": 5000}
			}
			if c.lead != "" {
				cs["mainAgent"] = map[string]any{"state": c.lead}
			}
			snaps[c.worktree] = append(snaps[c.worktree], map[string]any{"type": "agent-session", "id": "agent-session:" + c.id,
				"sessionId": c.id, "agent": c.agent, "title": c.title, "chatStatus": cs})
		}
		var out []any
		for wt, tabs := range snaps {
			out = append(out, map[string]any{"worktree": wt, "tabs": append(tabs, map[string]any{"type": "terminal", "id": "x"})})
		}
		return map[string]any{"snapshots": out}, "", true
	case "agentSession.history":
		c := find()
		if c == nil {
			return nil, "not_found", true
		}
		return map[string]any{"ok": true, "page": map[string]any{"fence": 3, "working": false},
			"providerSession": map[string]any{"key": "session_id", "id": c.provider}}, "", true
	case "agentSession.options":
		c := find()
		if c == nil {
			return nil, "not_found", true
		}
		return map[string]any{"current": map[string]any{"model": c.model, "effort": c.effort, "permissionMode": c.permission, "interactionMode": "default"}}, "", true
	case "agentSession.send", "agentSession.cancel", "agentSession.setOption":
		c := find()
		env, _ := p["envelope"].(map[string]any)
		if c == nil || env == nil {
			return nil, "not_found", true
		}
		fields := map[string]any{}
		for k, v := range p {
			if k != "envelope" {
				fields[k] = v
			}
		}
		// 和 Orca 一样拿收到的字段重算指纹，对不上就拒收
		if env["payloadFingerprint"] != orcaFingerprint(method, c.id, fields) || env["expectedRuntimeFence"] != float64(3) {
			return map[string]any{"ok": false, "refusal": map[string]any{"code": "agent_session_operation_conflict", "message": "fingerprint"}}, "", true
		}
		f.muts = append(f.muts, map[string]any{"method": method, "params": p})
		if method == "agentSession.setOption" && p["key"] == "effort" {
			c.effort = fmt.Sprint(p["value"])
		}
		if method == "agentSession.send" && f.hold {
			return map[string]any{"ok": true, "value": map[string]any{"queued": map[string]any{"messageId": "m1", "position": 1, "state": "waiting"}}}, "", true
		}
		return map[string]any{"ok": true, "value": map[string]any{}}, "", true
	case "agentSession.close":
		c := find()
		if c == nil {
			return nil, "not_found", true
		}
		f.closed = append(f.closed, c.id)
		for i := range f.chats {
			if f.chats[i] == c {
				f.chats = append(f.chats[:i], f.chats[i+1:]...)
				break
			}
		}
		return map[string]any{"closed": true}, "", true
	}
	return nil, "", false
}

// Orca 自己的对话（没有终端）：列成对话，按 sessions 文件认出在跑的 claude，没在跑的记成空闲；
// 发消息、打断、切 effort / 权限、关闭都走 Orca 的 agentSession 接口；抓屏、网页终端没有
func TestOrcaChats(t *testing.T) {
	f := newFakeOrca(t)
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	root, claudeDir := t.TempDir(), t.TempDir()

	cmd := exec.Command("/bin/bash", "-c", "exec -a claude /bin/sleep 30")
	must(t, cmd.Start())
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	time.Sleep(100 * time.Millisecond)
	const sidA, sidB = "aaaaaaaa-2222-4333-8444-555555555555", "bbbbbbbb-2222-4333-8444-555555555555"
	must(t, os.MkdirAll(filepath.Join(claudeDir, "sessions"), 0o755))
	sess, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": sidA, "cwd": root, "kind": "interactive", "entrypoint": "orca",
		"status": "busy", "procStart": procStart(pid)})
	must(t, os.WriteFile(filepath.Join(claudeDir, "sessions", strconv.Itoa(pid)+".json"), sess, 0o600))

	f.worktrees = []map[string]any{{"id": "r::" + root, "path": root, "hostId": "local"}, {"id": "r::/remote", "path": "/remote", "hostId": "ssh-1"}}
	f.chats = []*fakeOrcaChat{
		{id: "claude_a1b2c3d4_1111_4111_8111_111111111111", worktree: "r::" + root, agent: "claude", title: "查 OOM", provider: sidA,
			model: "claude-sonnet-5-5", effort: "high", permission: "full-access"},
		{id: "claude_b1b2c3d4_1111_4111_8111_111111111111", worktree: "r::" + root, agent: "claude", title: "没在跑的", provider: sidB,
			model: "claude-opus-5-5", effort: "xhigh", permission: "ask"},
		{id: "claude_c1b2c3d4_1111_4111_8111_111111111111", worktree: "r::/remote", agent: "claude", title: "别的机器上的", provider: sidB},
		{id: "codex_d1b2c3d4", worktree: "r::" + root, agent: "codex", title: "codex 的", provider: sidB},
	}

	s := newServer(&Config{Root: root, ClaudeDir: claudeDir, TmuxBin: noTmux(t), Password: "x"})
	const a, b = "orca-a1b2c3d4", "orca-b1b2c3d4"
	got := map[string]TmuxSession{}
	for _, ts := range s.tmuxSessions() {
		got[ts.Name] = ts
	}
	if len(got) != 2 {
		t.Fatalf("要列出两个（别的机器上的、codex 的不接）: %v", got)
	}
	if ts := got[a]; ts.Via != viaOrcaChat || ts.SessionID != sidA || ts.Status != "running" || !ts.Chat || ts.pid != pid {
		t.Fatalf("在跑的: %+v", ts)
	}
	if ts := got[b]; ts.Via != viaOrcaChat || ts.SessionID != sidB || ts.Status != "idle" || !ts.Chat || ts.pid != 0 {
		t.Fatalf("没在跑的: %+v", ts)
	}
	st, _ := s.status.get(a)
	if st.Model != "claude-sonnet-5-5" || st.Effort != "high" || st.Mode != "bypassPermissions" {
		t.Fatalf("模型 / effort / 权限要以 Orca 的为准: %+v", st)
	}
	if st, _ := s.status.get(b); st.Mode != "default" {
		t.Fatalf("Orca 的 ask 是 default: %+v", st)
	}
	if info := s.chatInfoOf(a); info.Via != viaOrcaChat || info.Title != "查 OOM" {
		t.Fatalf("对话信息: %+v", info)
	}

	// 没有终端
	if _, err := s.capturePane(a); !errors.Is(err, errOrcaChat) {
		t.Fatalf("抓屏应当报没有终端: %v", err)
	}
	if err := s.paste(a, "x"); !errors.Is(err, errOrcaChat) {
		t.Fatalf("粘贴应当报没有终端: %v", err)
	}

	must(t, s.chats.send(b, "你好 \"Orca\"\n第二行  ", nil, false))
	_, err := s.chats.interrupt(a)
	must(t, err)
	must(t, s.chats.setEffort(a, "low"))
	must(t, s.chats.setMode(a, "plan"))
	if err := s.chats.sendNow(a); err == nil {
		t.Fatal("Orca 的对话没有立即发送")
	}
	f.mu.Lock()
	muts := f.muts
	f.mu.Unlock()
	var lines []string
	for _, m := range muts {
		p := m["params"].(map[string]any)
		delete(p, "envelope")
		data, _ := json.Marshal(p)
		lines = append(lines, fmt.Sprint(m["method"], " ", string(data)))
	}
	want := []string{
		`agentSession.send {"body":{"blocks":[{"text":"你好 \"Orca\"\n第二行","type":"text"}],"kind":"message","role":"user"},"delivery":"queue-if-active"}`,
		`agentSession.cancel {}`,
		`agentSession.setOption {"key":"effort","value":"low"}`,
		`agentSession.setOption {"key":"interactionMode","value":"plan"}`,
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("发给 Orca 的:\n%s\n要的:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if st, _ := s.status.get(a); st.Effort != "low" || st.Mode != "plan" {
		t.Fatalf("切完要马上记下: %+v", st)
	}

	// claude 自己记 idle、Orca 说后台还有活：算后台运行中（TUI 里 claude 记的是 shell）
	sess, _ = json.Marshal(map[string]any{"pid": pid, "sessionId": sidA, "cwd": root, "kind": "interactive", "entrypoint": "orca",
		"status": "idle", "procStart": procStart(pid)})
	must(t, os.WriteFile(filepath.Join(claudeDir, "sessions", strconv.Itoa(pid)+".json"), sess, 0o600))
	f.mu.Lock()
	f.chats[0].background = true
	f.mu.Unlock()
	s.orca.mu.Lock()
	s.orca.at = time.Time{}
	s.orca.mu.Unlock()
	for _, ts := range s.tmuxSessions() {
		if ts.Name == a && ts.Status != "background" {
			t.Fatalf("后台还有活应当是 background: %+v", ts)
		}
	}

	// 对方在忙，Orca 先扣着：页面上一直标「排队中」，过了 outboxGrace 也不消失
	f.mu.Lock()
	f.hold = true
	f.mu.Unlock()
	id := s.chats.outboxAdd(b, "等会儿再说", 0)
	err = s.chats.send(b, "等会儿再说", nil, false)
	s.chats.outboxSent(b, id, err)
	must(t, err)
	rm := s.chats.room(b)
	rm.mu.Lock()
	rm.outbox[0].sent -= (outboxGrace + time.Second).Milliseconds()
	q := rm.queueLocked("running")
	rm.mu.Unlock()
	if len(q) != 1 || q[0].State != "queued" || q[0].Text != "等会儿再说" {
		t.Fatalf("Orca 扣着的应当显示排队中: %+v", q)
	}

	must(t, s.killSession(b))
	if _, closed := f.snapshot(); len(closed) != 1 || closed[0] != "claude_b1b2c3d4_1111_4111_8111_111111111111" {
		t.Fatalf("关的: %v", closed)
	}
	if s.tmuxHas(b) {
		t.Fatal("关掉以后还在")
	}
}

// 指纹要和 Orca 自己算的一字不差（下面的值是拿 Orca 1.4.259 的 structured-agent-session-mutation.js 算的）
func TestOrcaFingerprint(t *testing.T) {
	send := func(text string) map[string]any {
		return map[string]any{"body": map[string]any{"kind": "message", "role": "user", "blocks": []any{map[string]any{"type": "text", "text": text}}},
			"delivery": "queue-if-active"}
	}
	for _, c := range []struct {
		method string
		fields map[string]any
		want   string
	}{
		{"agentSession.send", send("只回复两个字：收到"), "7252db6fde3611dc5244047e77303308a0f55e264479c120f765b5b76c8a8448"},
		{"agentSession.send", send("a\"b\\c\n\t\r\b\f\u0001\u001f end"), "90df162191ddef19bed4791690bff5d8511168f70f3c1510eb8253ea78775926"},
		{"agentSession.send", send("emoji 😀 <b>&amp;</b>    \u007f"), "b74c14e9b0b39997bc37fb9f9c153e451aaaf9f12fce35933d5c70040116ae3d"},
		{"agentSession.send", send("  trailing  "), "c8f97238af8c236eb17a9e2fb4ae7b62f99840659261fa2851c3ce863de7872f"},
		{"agentSession.cancel", map[string]any{}, "25a28ac48236d4a3de5395661216b991eb107ec6761375d60ef338a3ee6175d6"},
		{"agentSession.setOption", map[string]any{"key": "effort", "value": "low"}, "3f425a6626f1a6958cb8bd51e40d55b02a26a01ce52d136e647e15a99ce442f4"},
	} {
		if got := orcaFingerprint(c.method, "claude_x", c.fields); got != c.want {
			t.Errorf("%s %v: %s，要 %s", c.method, c.fields, got, c.want)
		}
	}
	for id, want := range map[string]string{"claude_ac6ad32c_b7f7_47c0_bc50_cc47e66d54fc": "orca-ac6ad32c", "claude_x": ""} {
		got := orcaChatName(id)
		if want != "" && got != want || !strings.HasPrefix(got, "orca-") || len(got) != 13 {
			t.Errorf("orcaChatName(%q) = %q", id, got)
		}
	}
	if !strings.HasPrefix(orcaOperationID(), strconv.FormatInt(time.Now().UnixMilli(), 10)[:10]) || len(orcaOperationID()) != 46 {
		t.Errorf("操作 ID: %q", orcaOperationID())
	}
}
