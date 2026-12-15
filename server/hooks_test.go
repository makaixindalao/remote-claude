package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// hookServer：状态目录放在临时目录里，带好 token 的 Server
func hookServer(t *testing.T, listen string) *Server {
	t.Helper()
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	tok, err := loadHookToken()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &Config{Listen: listen, ClaudeBin: "claude", CodexBin: "codex", GrokBin: "grok", TermSkipPermissions: true}, hookToken: tok}
	s.status = newStatusStore(stateDir())
	s.chats = newChatHub(s)
	s.status.onChange = s.chats.changed
	return s
}

// argv：让 sh 按 tmux 的方式跑一遍 agentCommand，拿到 CLI 实际收到的参数（程序换成把参数原样吐出来的脚本）
func argv(t *testing.T, s *Server, agent, name, resume, newID string) []string {
	t.Helper()
	echo := filepath.Join(t.TempDir(), "echo-args")
	if err := os.WriteFile(echo, []byte("#!/bin/sh\nfor a; do printf '%s\\0' \"$a\"; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.cfg.ClaudeBin, s.cfg.CodexBin, s.cfg.GrokBin = echo, echo, echo
	out, err := exec.Command("sh", "-c", s.agentCommand(agent, name, resume, newID)).Output()
	if err != nil {
		t.Fatalf("%s: %v", s.agentCommand(agent, name, resume, newID), err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

func flag(args []string, name string) (string, bool) {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

func TestAgentCommand(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("没有 curl：不挂 hooks")
	}
	s := hookServer(t, "0.0.0.0:7681")
	const id = "0123abcd-4567-4890-abcd-0123456789ab"
	name := "cc-项目 x-0123abcd" // 名字里有中文和空格，也得原样传到回调地址里

	args := argv(t, s, agentClaude, name, "", id)
	if v, _ := flag(args, "--session-id"); v != id {
		t.Errorf("--session-id: %q", args)
	}
	if v, _ := flag(args, "--add-dir"); v != uploadDir() {
		t.Errorf("--add-dir: %q", args)
	}
	if !strings.Contains(strings.Join(args, " "), "--dangerously-skip-permissions") {
		t.Errorf("默认要跳过权限: %q", args)
	}
	raw, ok := flag(args, "--settings")
	if !ok {
		t.Fatalf("没有 --settings: %q", args)
	}
	var settings struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		t.Fatalf("--settings 不是合法 JSON: %v\n%s", err, raw)
	}
	for _, e := range []string{"UserPromptSubmit", "PreToolUse", "PermissionRequest", "Notification", "PostToolUse", "PreCompact", "PostCompact", "Stop", "StopFailure", "SessionEnd"} {
		h := settings.Hooks[e]
		if len(h) != 1 || len(h[0].Hooks) != 1 {
			t.Fatalf("%s: %+v", e, h)
		}
		cmd := h[0].Hooks[0].Command
		if !strings.Contains(cmd, "http://127.0.0.1:7681/api/hook?a=claude&t=cc-%E9%A1%B9%E7%9B%AE+x-0123abcd&e="+e) ||
			!strings.Contains(cmd, hookHeaderPath()) || strings.Contains(cmd, s.hookToken) {
			t.Errorf("%s 的命令不对（token 不能出现在命令里）: %s", e, cmd)
		}
	}
	if settings.Hooks["PreToolUse"][0].Matcher != "*" {
		t.Errorf("PreToolUse 要挂所有工具（网页对话显示在跑什么）: %+v", settings.Hooks["PreToolUse"])
	}
	if cmd := settings.Hooks["PermissionRequest"][0].Hooks[0].Command; !strings.Contains(cmd, "&w=1") || strings.Contains(cmd, "/dev/null -H") {
		t.Errorf("PermissionRequest 要等网页上的决定、把应答打到 stdout: %s", cmd)
	}

	args = argv(t, s, agentClaude, "cc-x-aaaa", "aaaa-bbbb", "")
	if v, _ := flag(args, "--resume"); v != "aaaa-bbbb" {
		t.Errorf("--resume: %q", args)
	}
	if _, ok := flag(args, "--session-id"); ok {
		t.Errorf("续会话不该带 --session-id: %q", args)
	}

	args = argv(t, s, agentGrok, "gk-x-0123abcd", "", id)
	if v, _ := flag(args, "--session-id"); v != id || strings.Contains(strings.Join(args, " "), "--settings") {
		t.Errorf("grok: %q", args)
	}
	args = argv(t, s, agentCodex, "cx-x-1234", "", "")
	if strings.Contains(strings.Join(args, " "), "--session-id") || strings.Contains(strings.Join(args, " "), "--settings") {
		t.Errorf("codex: %q", args)
	}
}

func TestHookAllowed(t *testing.T) {
	s := hookServer(t, "0.0.0.0:7681")
	post := func(remote, name string, hdr map[string]string) int {
		r := httptest.NewRequest("POST", "/api/hook?a=claude&t="+name+"&e=Stop", strings.NewReader(`{"hook_event_name":"Stop"}`))
		r.RemoteAddr = remote
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.handleHook(rec, r)
		return rec.Code
	}
	ok := map[string]string{hookHeaderName: s.hookToken}
	if c := post("127.0.0.1:5555", "cc-x", ok); c != http.StatusNoContent {
		t.Errorf("本机带 token: %d", c)
	}
	if c := post("[::1]:5555", "cc-x", ok); c != http.StatusNoContent {
		t.Errorf("IPv6 回环: %d", c)
	}
	if c := post("127.0.0.1:5555", "cc-x", map[string]string{hookHeaderName: "nope"}); c != http.StatusForbidden {
		t.Errorf("token 不对: %d", c)
	}
	if c := post("127.0.0.1:5555", "cc-x", nil); c != http.StatusForbidden {
		t.Errorf("没带 token: %d", c)
	}
	if c := post("8.8.8.8:5555", "cc-x", ok); c != http.StatusForbidden {
		t.Errorf("外面来的: %d", c)
	}
	if c := post("127.0.0.1:5555", "cc-x", map[string]string{hookHeaderName: s.hookToken, "X-Forwarded-For": "1.2.3.4"}); c != http.StatusForbidden {
		t.Errorf("经过代理的: %d", c)
	}
	if c := post("127.0.0.1:5555", "-x", ok); c != http.StatusBadRequest {
		t.Errorf("会话名不合法: %d", c)
	}
	if st := s.status.m["cc-x"]; st == nil || st.Status != "done" {
		t.Errorf("状态没记上: %+v", st)
	}
}

func TestStatusTransitions(t *testing.T) {
	st := newStatusStore(t.TempDir())
	var got []Notice
	st.onNotice = func(n Notice) { got = append(got, n) }
	ev := func(e string, in hookInput) *agentState {
		in.Event = e
		st.event("cc-p-1234", agentClaude, in)
		return st.m["cc-p-1234"]
	}
	a := ev("SessionStart", hookInput{SessionID: "sid-1", Cwd: "/w/proj", Source: "startup"})
	if a.Status != "idle" || a.SessionID != "sid-1" {
		t.Fatalf("开始: %+v", a)
	}
	if a = ev("UserPromptSubmit", hookInput{Prompt: "  修一下\n登录 bug  "}); a.Status != "running" || a.Title != "修一下 登录 bug" {
		t.Fatalf("发话: %+v", a)
	}
	ask := json.RawMessage(`{"questions":[{"question":"用哪个方案？"}]}`)
	if a = ev("PreToolUse", hookInput{ToolName: "AskUserQuestion", ToolInput: ask}); a.Status != "waiting" || a.Detail != "用哪个方案？" {
		t.Fatalf("提问: %+v", a)
	}
	ev("Notification", hookInput{Message: "Claude needs your input"})
	if len(got) != 1 || got[0].Kind != "waiting" || got[0].Title != "Claude 有问题问你" || got[0].Tmux != "cc-p-1234" ||
		!strings.Contains(got[0].Body, "修一下 登录 bug · proj") {
		t.Fatalf("等你回答只发一次: %+v", got)
	}
	if a = ev("PostToolUse", hookInput{ToolName: "Bash"}); a.Status != "waiting" {
		t.Fatalf("别的工具跑完了不算答了: %+v", a)
	}
	if a = ev("PostToolUse", hookInput{ToolName: "AskUserQuestion"}); a.Status != "running" || a.Pending != "" {
		t.Fatalf("答了: %+v", a)
	}
	if a = ev("Stop", hookInput{LastMessage: "修好了，测试都过了"}); a.Status != "done" || len(got) != 2 || got[1].Kind != "done" ||
		!strings.HasPrefix(got[1].Body, "修好了，测试都过了") {
		t.Fatalf("做完: %+v %+v", a, got)
	}
	st.watch("cc-p-1234", true)
	if a.Status != "idle" {
		t.Fatalf("看过了就不算未读: %+v", a)
	}
	ev("UserPromptSubmit", hookInput{Prompt: "再跑一遍"})
	if a = ev("Stop", hookInput{}); a.Status != "idle" || len(got) != 2 {
		t.Fatalf("有人看着不发通知: %+v %+v", a, got)
	}
	st.watch("cc-p-1234", false)
	if a = ev("StopFailure", hookInput{Error: json.RawMessage(`"rate_limit"`)}); a.Status != "error" || len(got) != 3 || got[2].Kind != "error" {
		t.Fatalf("出错: %+v %+v", a, got)
	}
	if run := st.bySession()["sid-1"]; run.Tmux != "cc-p-1234" || run.Status != "error" {
		t.Fatalf("按会话 ID 查: %+v", run)
	}
	ev("SessionEnd", hookInput{Reason: "clear"})
	if st.m["cc-p-1234"] == nil {
		t.Fatal("/clear 不算结束")
	}
	ev("SessionEnd", hookInput{Reason: "prompt_input_exit"})
	if st.m["cc-p-1234"] != nil {
		t.Fatal("退出了还留着")
	}

	// PreCompact / PostCompact：自动压缩（运行中）完成后回到 thinking；手动 /compact（空闲时）完成后回到 idle
	ev("UserPromptSubmit", hookInput{Prompt: "压缩测试"})
	if a = ev("PreCompact", hookInput{Trigger: "auto"}); a.Status != "running" || a.Activity != "compacting" {
		t.Fatalf("自动压缩开始: %+v", a)
	}
	if a = ev("PostCompact", hookInput{}); a.Status != "running" || a.Activity != "thinking" {
		t.Fatalf("自动压缩结束应继续 thinking: %+v", a)
	}
	ev("Stop", hookInput{})
	st.watch("cc-p-1234", true) // idle
	if a = ev("PreCompact", hookInput{Trigger: "manual"}); a.Status != "running" || a.Activity != "compacting" {
		t.Fatalf("手动压缩开始: %+v", a)
	}
	if a = ev("PostCompact", hookInput{}); a.Status != "idle" || a.Activity != "" {
		t.Fatalf("手动压缩结束应回到 idle: %+v", a)
	}

	// 落盘，重开还在
	ev("UserPromptSubmit", hookInput{Prompt: "x"})
	if again := newStatusStore(filepath.Dir(st.path)); again.m["cc-p-1234"] == nil || again.m["cc-p-1234"].Status != "running" {
		t.Fatalf("重开没读回来: %+v", again.m)
	}
}

func TestStatusSync(t *testing.T) {
	st := newStatusStore(t.TempDir())
	old := time.Now().Add(-2 * staleRunning)
	st.m["a"] = &agentState{Status: "running", Since: old.UnixMilli()}
	st.m["b"] = &agentState{Status: "running", Since: old.UnixMilli()}
	st.m["gone"] = &agentState{Status: "done"}
	out := st.sync([]TmuxSession{{Name: "a"}, {Name: "b"}}, map[string]int64{"a": old.UnixMilli(), "b": time.Now().UnixMilli()}, nil)
	if out["a"].Status != "idle" {
		t.Errorf("很久没输出的 running 当它停了: %+v", out["a"])
	}
	if out["b"].Status != "running" {
		t.Errorf("还在输出的照旧: %+v", out["b"])
	}
	if _, ok := st.m["gone"]; ok {
		t.Error("tmux 会话没了，状态也该删")
	}
}

// 端到端：真的用 hook 命令（curl）打到一个 HTTP 服务上
func TestHookCommandEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("没有 curl")
	}
	var s *Server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.handleHook(w, r) }))
	defer srv.Close()
	s = hookServer(t, strings.TrimPrefix(srv.URL, "http://"))
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string } `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(s.claudeHookSettings("cc-e2e")), &settings); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", settings.Hooks["UserPromptSubmit"][0].Hooks[0].Command)
	cmd.Stdin = bytes.NewBufferString(`{"session_id":"sid-e2e","hook_event_name":"UserPromptSubmit","prompt":"你好"}`)
	out, err := cmd.CombinedOutput()
	if err != nil || len(out) != 0 {
		t.Fatalf("hook 命令要一声不吭地成功: %v %q", err, out)
	}
	if a := s.status.m["cc-e2e"]; a == nil || a.Status != "running" || a.Title != "你好" || a.SessionID != "sid-e2e" {
		t.Fatalf("没收到: %+v", a)
	}
	// rcweb 没在跑时也不能报错（claude 那边会显示 hook 失败）
	srv.Close()
	cmd = exec.Command("sh", "-c", settings.Hooks["Stop"][0].Hooks[0].Command)
	cmd.Stdin = strings.NewReader(`{}`)
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("连不上时也要安静地成功: %v %q", err, out)
	}
}

// tmux 3.4 起会把 -F 输出里的控制字符转义（\x1f → \037），分隔符选错了列表就是空的
func TestTmuxSessionsReal(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	tmuxTmp(t) // 自己的 tmux server，不碰机器上在跑的
	s := &Server{cfg: &Config{TmuxBin: "tmux"}}
	dir := filepath.Join(t.TempDir(), "a b")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := s.tmux("new-session", "-d", "-s", "rc-test", "-c", dir, "sleep 30").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	defer s.tmux("kill-server").Run()
	list := s.tmuxSessions()
	if len(list) != 1 || list[0].Name != "rc-test" || list[0].Path != dir || list[0].Command != "sleep" || list[0].Created == 0 {
		t.Fatalf("%+v", list)
	}
}
