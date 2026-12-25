package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 记着开着哪些对话：还在的跟着最新的模型 / 名称走；没了的留一会儿再删；页面上关掉的马上删；不能按原样再起的不记
func TestOpenChatsNote(t *testing.T) {
	dir := t.TempDir()
	o := newOpenChats(dir)
	a := agentState{Agent: agentClaude, SessionID: "s1", Cwd: "/w/app", Model: "claude-opus-5-5", Window: 1_000_000, Mode: "default"}
	o.note(map[string]agentState{
		"cc-app-1":   a,
		"cc-app-2":   {Agent: agentClaude, Cwd: "/w/app"},
		"cc-manual":  {Agent: agentClaude, Cwd: "/w/app", Scanned: true}, // 别人在 tmux 里开的，没挂 hooks
		"cx-app-3":   {Agent: agentCodex, Scanned: true, Cwd: "/w/app"},  // codex 还没说过话：没东西可续
		"cx-app-4":   {Agent: agentCodex, Scanned: true, Cwd: "/w/app", SessionID: "c4"},
		"gk-app-5":   {Agent: agentGrok, Scanned: true, Cwd: "/w/app", SessionID: "g5"},
		"codex-term": {Agent: agentCodex, Scanned: true, Cwd: "/w/app", SessionID: "c6"},
	})
	if got := len(o.Chats); got != 3 || o.Chats["cc-app-1"].Model != "claude-opus-5-5[1m]" {
		t.Fatalf("记下的: %+v", o.Chats)
	}
	a.Model, a.Window = "sonnet", 200_000
	o.note(map[string]agentState{"cc-app-1": a, "cx-app-4": {Agent: agentCodex, Scanned: true, Cwd: "/w/app", SessionID: "c4"}})
	if c := o.Chats["cc-app-1"]; c.Model != "sonnet" || c.Gone != 0 {
		t.Errorf("切了模型: %+v", c)
	}
	gone := o.Chats["cc-app-2"].Gone
	if gone == 0 {
		t.Fatal("没了的要记下什么时候没的")
	}
	// 没了太久的删掉
	c := o.Chats["cc-app-2"]
	c.Gone = time.Now().Add(-restoreGone - time.Second).UnixMilli()
	o.Chats["cc-app-2"] = c
	o.note(map[string]agentState{"cc-app-1": a})
	if _, ok := o.Chats["cc-app-2"]; ok {
		t.Error("没了两分钟以上的还在")
	}
	if o.Chats["cx-app-4"].Gone == 0 {
		t.Error("刚没的 codex 要标上")
	}
	o.forget("cc-app-1")
	if _, ok := o.Chats["cc-app-1"]; ok {
		t.Error("页面上关掉的要马上删")
	}
	var onDisk openChats
	data, _ := os.ReadFile(filepath.Join(dir, "open-chats.json"))
	must(t, json.Unmarshal(data, &onDisk))
	if _, ok := onDisk.Chats["cc-app-1"]; ok || onDisk.Boot != machineBootID() {
		t.Errorf("盘上的: %s", data)
	}
}

// 开机 ID 变了才续；没变（只是 rcweb 重启）接着记；第一次跑（没有记录）不续
func TestOpenChatsBoot(t *testing.T) {
	if machineBootID() == "" {
		t.Skip("拿不到开机 ID")
	}
	dir := t.TempDir()
	write := func(boot string) {
		data, _ := json.Marshal(openChats{Boot: boot, Chats: map[string]openChat{"cc-a": {Agent: agentClaude, Cwd: "/w"}}})
		must(t, os.WriteFile(filepath.Join(dir, "open-chats.json"), data, 0o600))
	}
	if o := newOpenChats(dir); len(o.todo) != 0 || len(o.Chats) != 0 {
		t.Fatalf("没有记录: %+v", o)
	}
	write(machineBootID())
	if o := newOpenChats(dir); len(o.todo) != 0 || len(o.Chats) != 1 {
		t.Fatalf("同一次开机: %+v", o)
	}
	write("another-boot")
	o := newOpenChats(dir)
	if len(o.todo) != 1 || len(o.Chats) != 0 {
		t.Fatalf("重启过: %+v", o)
	}
	if todo := o.take(); len(todo) != 1 || o.take() != nil {
		t.Fatal("续一遍就够了")
	}
	if o := newOpenChats(dir); len(o.todo) != 0 {
		t.Fatal("取走以后新的开机 ID 写下了，rcweb 再重启不会又续一遍")
	}
}

// 重启前开着的对话：同一个 tmux 会话名、续同一个会话、模型 / effort / 权限模式照旧；
// 还没说过话的起个空的；目录不在项目里的、已经在跑的不动
func TestRestoreChats(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	if machineBootID() == "" {
		t.Skip("拿不到开机 ID")
	}
	tmuxTmp(t)
	state := t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", state)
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

	data, _ := json.Marshal(openChats{Boot: "before-reboot", Chats: map[string]openChat{
		"cc-app-11111111": {Agent: agentClaude, SessionID: sid, Cwd: proj, Model: "opus[1m]", Effort: "xhigh",
			Mode: "bypassPermissions", Title: "修一下登录页", Name: "fix-login"},
		"cc-app-99999999": {Agent: agentClaude, SessionID: "99999999-2222-4333-8444-555555555555", Cwd: proj, Mode: "plan"},
		"cc-gone-1":       {Agent: agentClaude, SessionID: sid, Cwd: "/nowhere"},
		"cc-up":           {Agent: agentClaude, Cwd: proj, Gone: time.Now().UnixMilli()},
	}})
	must(t, os.WriteFile(filepath.Join(state, "open-chats.json"), data, 0o600))

	s := newServer(&Config{Root: root, Projects: []string{"app"}, ClaudeDir: claudeDir, ClaudeBin: bin, TmuxBin: "tmux", Password: "x"})
	defer s.native.shutdownAll()
	defer s.tmux("kill-server").Run()
	// 开机后 rcweb 起来之前已经有人开了的：不动它
	must(t, s.tmux("new-session", "-d", "-s", "cc-up", "-c", proj, "sleep 300").Run())

	s.restoreChats()

	args := func(name string) []string {
		st, _ := s.status.chat(name)
		data, err := os.ReadFile(filepath.Join(argsDir, strconv.Itoa(st.Pid)+".args"))
		if err != nil {
			t.Fatalf("%s 没起: %v", name, err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	a := args("cc-app-11111111")
	if v, _ := flag(a, "--resume"); v != sid {
		t.Errorf("续同一个会话: %q", a)
	}
	if v, _ := flag(a, "--model"); v != "opus[1m]" {
		t.Errorf("模型: %q", a)
	}
	if v, _ := flag(a, "--effort"); v != "xhigh" {
		t.Errorf("effort: %q", a)
	}
	if !strings.Contains(strings.Join(a, " "), "--dangerously-skip-permissions") {
		t.Errorf("权限模式: %q", a)
	}
	st, ok := s.status.chat("cc-app-11111111")
	if !ok || st.SessionID != sid || st.Name != "fix-login" || st.Title == "" {
		t.Errorf("状态: %+v", st)
	}

	// 没有会话记录（还没说过话）：起个空的，还是这个名字
	b := args("cc-app-99999999")
	if _, ok := flag(b, "--resume"); ok {
		t.Errorf("没有会话记录还去续: %q", b)
	}
	if v, _ := flag(b, "--permission-mode"); v != "plan" {
		t.Errorf("权限模式: %q", b)
	}

	if s.tmuxHas("cc-gone-1") {
		t.Error("目录不在项目里了还起")
	}
	if files, _ := os.ReadDir(argsDir); len(files) != 2 {
		t.Errorf("起了 %d 个（已经在跑的、目录不在项目里的不该起）", len(files))
	}

	// 续上的接着记着；同一次开机里 rcweb 再起来不会又续一遍
	s.tmuxSessions()
	if _, ok := s.open.Chats["cc-app-11111111"]; !ok {
		t.Errorf("续上的没记着: %+v", s.open.Chats)
	}
	if again := newOpenChats(state); len(again.todo) != 0 {
		t.Errorf("又要续: %+v", again.todo)
	}
}

// 开机时没续上的（网络还没通，CLI 起不来）：留着休眠，权限模式照旧，之后能照原样接上；
// 会话记录没了的、同一个会话已经在别处开着的不留
func TestRestoreFailedKeepsAsleep(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	if machineBootID() == "" {
		t.Skip("拿不到开机 ID")
	}
	tmuxTmp(t)
	state := t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", state)
	root, claudeDir := t.TempDir(), t.TempDir()
	proj := filepath.Join(root, "app")
	must(t, os.MkdirAll(proj, 0o755))
	bin := filepath.Join(t.TempDir(), "claude")
	must(t, os.WriteFile(bin, []byte("#!/bin/sh\necho 'network is unreachable' >&2\nexit 1\n"), 0o755))
	const sid, busy = "11111111-2222-4333-8444-555555555555", "22222222-2222-4333-8444-555555555555"
	sessDir := filepath.Join(claudeDir, "projects", mangle(proj))
	must(t, os.MkdirAll(sessDir, 0o755))
	for _, id := range []string{sid, busy} {
		must(t, os.WriteFile(filepath.Join(sessDir, id+".jsonl"),
			[]byte(`{"type":"user","sessionId":"`+id+`","cwd":"`+proj+`","message":{"role":"user","content":"修一下登录页"}}`+"\n"), 0o600))
	}
	open := func(id, mode string) openChat {
		return openChat{Agent: agentClaude, SessionID: id, Cwd: proj, Model: "opus[1m]", Effort: "xhigh", Mode: mode, Title: "修一下登录页"}
	}
	data, _ := json.Marshal(openChats{Boot: "before-reboot", Chats: map[string]openChat{
		"cc-app-11111111": open(sid, "bypassPermissions"),
		"cc-app-22222222": open(busy, "bypassPermissions"),
		"cc-app-33333333": open("33333333-2222-4333-8444-555555555555", "plan"), // 说过话但会话记录没了
	}})
	must(t, os.WriteFile(filepath.Join(state, "open-chats.json"), data, 0o600))
	s := newServer(&Config{Root: root, Projects: []string{"app"}, ClaudeDir: claudeDir, ClaudeBin: bin, TmuxBin: "tmux", Password: "x"})
	defer s.native.shutdownAll()
	defer s.tmux("kill-server").Run()
	must(t, s.tmux("new-session", "-d", "-s", "other-1", "-c", proj, "sleep 300").Run())
	s.status.update("other-1", true, func(a *agentState) {
		*a = agentState{Agent: agentClaude, SessionID: busy, Cwd: proj, Status: "idle"}
	})

	s.restoreChats()

	a, ok := s.status.get("cc-app-11111111")
	if !ok || a.Asleep == 0 || a.SessionID != sid || a.Mode != "bypassPermissions" || a.Model != "opus[1m]" || a.Effort != "xhigh" {
		t.Fatalf("没续上的要留着休眠、权限照旧: %+v", a)
	}
	if c := openChatOf(a); c.Mode != "bypassPermissions" || c.SessionID != sid {
		t.Errorf("再接的时候用的: %+v", c)
	}
	for _, name := range []string{"cc-app-22222222", "cc-app-33333333"} {
		if a, ok := s.status.get(name); ok {
			t.Errorf("%s 不该留: %+v", name, a)
		}
	}
}
