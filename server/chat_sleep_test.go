package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 停着够久的对话睡下：tmux 会话结束，状态留着（claude 退出报的 SessionEnd、扫 tmux 都不删），照样列在对话里、
// 对话页照样能开；有页面看着的不睡；接上时同一个 tmux 会话名、续同一个会话、模型 / effort / 权限模式照旧
func TestSleepAndWake(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	tmuxTmp(t)
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	root, claudeDir := t.TempDir(), t.TempDir()
	proj := filepath.Join(root, "app")
	must(t, os.MkdirAll(proj, 0o755))

	// 假 claude（原生 stream-json 协议）：参数写到 <pid>.args，响应 initialize 后保持常驻
	argsDir := t.TempDir()
	bin := filepath.Join(t.TempDir(), "claude")
	must(t, os.WriteFile(bin, []byte(`#!/usr/bin/env python3
import json, os, sys
with open(`+dshJSONStr(argsDir)+` + "/" + str(os.getpid()) + ".args", "w") as f:
    f.write("\n".join(sys.argv[1:]) + "\n")
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    if msg.get("type") == "control_request":
        rid = msg.get("request_id", "")
        sys.stdout.write(json.dumps({"type": "control_response", "response": {"subtype": "success", "request_id": rid, "response": {"models": [], "commands": []}}}) + "\n")
        sys.stdout.flush()
`), 0o755))

	const sid = "11111111-2222-4333-8444-555555555555"
	sessDir := filepath.Join(claudeDir, "projects", mangle(proj))
	must(t, os.MkdirAll(sessDir, 0o755))
	must(t, os.WriteFile(filepath.Join(sessDir, sid+".jsonl"),
		[]byte(`{"type":"user","sessionId":"`+sid+`","cwd":"`+proj+`","message":{"role":"user","content":"修一下登录页"}}`+"\n"), 0o600))

	s := newServer(&Config{Root: root, Projects: []string{"app"}, ClaudeDir: claudeDir, ClaudeBin: bin, TmuxBin: "tmux", Password: "x"})
	defer s.native.shutdownAll()
	defer s.tmux("kill-server").Run()

	c, err := s.startChat(ChatStart{Agent: agentClaude, Project: "app", SessionID: sid, Model: "opus[1m]", Effort: "xhigh",
		PermissionMode: "bypassPermissions"})
	must(t, err)
	name := c.ID
	args := func() []string {
		st, _ := s.status.chat(name)
		data, err := os.ReadFile(filepath.Join(argsDir, strconv.Itoa(st.Pid)+".args"))
		if err != nil {
			t.Fatalf("%s 没起: %v", name, err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	first := args()

	later := time.Now().Add(s.chatSleep() + time.Minute).UnixMilli()
	list := s.tmuxSessions()
	if len(list) != 1 || list[0].SleepAt == 0 || list[0].SleepAt > later {
		t.Fatalf("什么时候休眠: %+v", list)
	}

	// 有页面看着：不睡
	s.status.watch(name, true)
	s.sleepUnused(s.tmuxSessions(), later)
	if !s.tmuxHas(name) {
		t.Fatal("有页面看着的也睡了")
	}
	s.status.watch(name, false)
	// 刚看过（Seen 比扫的时候新）：也不睡，下一遍扫的时候从这里重新计时
	s.sleepUnused(list, later)
	if !s.tmuxHas(name) {
		t.Fatal("刚看过的也睡了")
	}

	// 名称是扫 tmux 时从窗格标题读的（假 claude 不设，扫一遍就清了）：扫完再记上
	list = s.tmuxSessions()
	s.status.update(name, false, func(a *agentState) { a.Name = "fix-login" })
	s.sleepUnused(list, later)
	if s.tmuxHas(name) {
		t.Fatal("到时间了没睡")
	}
	a, ok := s.status.chat(name)
	if !ok || a.Asleep == 0 || a.SessionID != sid {
		t.Fatalf("睡着的状态: %+v", a)
	}
	// claude 退出报的 SessionEnd、扫 tmux：都不删睡着的
	s.status.event(name, agentClaude, hookInput{Event: "SessionEnd", Reason: "other", SessionID: sid})
	live := s.tmuxSessions()
	if _, ok := s.status.chat(name); !ok {
		t.Fatal("睡着的被删了")
	}
	if _, ok := s.status.chats()[name]; ok {
		t.Error("睡着的不该在醒着的对话里（没有 TUI 可看）")
	}
	sleeping := s.sleepingSessions(live)
	if len(sleeping) != 1 || !sleeping[0].Chat || sleeping[0].Asleep == 0 || sleeping[0].Title != "fix-login" {
		t.Fatalf("列出来的睡着的对话: %+v", sleeping)
	}
	if chats := s.chatList(); len(chats) != 1 || chats[0].Asleep == 0 || chats[0].ID != name {
		t.Fatalf("对话列表: %+v", chats)
	}
	if _, ok := s.open.Chats[name]; ok {
		t.Error("睡着的不用开机续")
	}
	// 对话页照样能开（记录从会话文件读）
	rm, sub, _, ok := s.chats.subscribe(name)
	if !ok {
		t.Fatal("睡着的对话页打不开")
	}
	s.chats.unsubscribe(rm, sub)

	// 接上：同一个名字、续同一个会话，模型 / effort / 权限模式照旧
	must(t, s.wake(name))
	if !s.tmuxHas(name) {
		t.Fatal("没接上")
	}
	again := args()
	for _, f := range []string{"--resume", "--model", "--effort"} {
		want, _ := flag(first, f)
		if f == "--resume" {
			want = sid
		}
		if v, _ := flag(again, f); v != want {
			t.Errorf("%s: 接上的 %q，原来的 %q", f, again, first)
		}
	}
	if !strings.Contains(strings.Join(again, " "), "--dangerously-skip-permissions") {
		t.Errorf("权限模式: %q", again)
	}
	if a, _ := s.status.chat(name); a.Asleep != 0 || a.Name != "fix-login" {
		t.Errorf("接上以后的状态: %+v", a)
	}
	must(t, s.wake(name)) // 醒着的什么都不做
	if len(s.sleepingSessions(s.tmuxSessions())) != 0 {
		t.Error("接上了还列成睡着的")
	}
}

// 睡着的到了归档的时间就归档；刚看过的、有页面开着的不动。结束睡着的对话就是把那条状态去掉
func TestSleepingArchiveAndClose(t *testing.T) {
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	s := newServer(&Config{Root: t.TempDir(), TmuxBin: "true", Password: "x"})
	now := time.Now().UnixMilli()
	old := now - (s.chatArchive() + time.Hour).Milliseconds()
	put := func(name, sid string, seen int64) {
		s.status.update(name, true, func(a *agentState) {
			*a = agentState{Agent: agentClaude, SessionID: sid, Cwd: "/w/app", Status: "idle", Since: old, Seen: seen, Asleep: old}
		})
	}
	put("cc-app-old", "s-old", 0)
	put("cc-app-recent", "s-recent", now-time.Hour.Milliseconds())
	put("cc-app-watched", "s-watched", 0)
	s.status.watch("cc-app-watched", true)
	// watch 记了 Seen：改回去，只看「这会儿有页面开着」这一条
	s.status.update("cc-app-watched", false, func(a *agentState) { a.Seen = 0 })

	s.archiveSleeping(nil, now)
	if _, ok := s.status.get("cc-app-old"); ok || !s.archive.has("s-old") {
		t.Error("到时间的没归档")
	}
	if _, ok := s.status.get("cc-app-recent"); !ok || s.archive.has("s-recent") {
		t.Error("刚看过的归档了")
	}
	if _, ok := s.status.get("cc-app-watched"); !ok {
		t.Error("有页面开着的归档了")
	}

	// 结束对话（DELETE /api/chats/{id}）、关掉（DELETE /api/tmux/{name}）：去掉那条，会话记录不动
	r := httptest.NewRequest(http.MethodDelete, "/api/chats/cc-app-recent", nil)
	r.SetPathValue("id", "cc-app-recent")
	w := httptest.NewRecorder()
	s.handleCloseChat(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("结束睡着的对话: %d %s", w.Code, w.Body)
	}
	if _, ok := s.status.get("cc-app-recent"); ok {
		t.Error("结束了还在")
	}
	r = httptest.NewRequest(http.MethodDelete, "/api/tmux/cc-app-watched", nil)
	r.SetPathValue("name", "cc-app-watched")
	w = httptest.NewRecorder()
	s.handleTmuxKill(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("关掉睡着的对话: %d %s", w.Code, w.Body)
	}
	if _, ok := s.status.get("cc-app-watched"); ok {
		t.Error("关掉了还在")
	}
}
