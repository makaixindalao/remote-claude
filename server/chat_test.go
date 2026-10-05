package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestBuildDecision(t *testing.T) {
	req := &PermissionReq{Tool: "Bash", rawInput: json.RawMessage(`{"command":"ls"}`), CanAlways: true, suggestions: json.RawMessage(`[{"type":"addRules"}]`)}
	d := buildDecision(req, PermissionAnswer{Choice: "always"})
	if d["behavior"] != "allow" || d["updatedPermissions"] == nil || d["updatedInput"] != nil {
		t.Errorf("always: %v", d)
	}
	if d := buildDecision(req, PermissionAnswer{Choice: "deny"}); d["behavior"] != "deny" || d["message"] == "" {
		t.Errorf("deny: %v", d)
	}
	ask := &PermissionReq{Tool: "AskUserQuestion", rawInput: json.RawMessage(`{"questions":[{"question":"Q?"}]}`)}
	d = buildDecision(ask, PermissionAnswer{Choice: "allow", Answers: map[string]string{"Q?": "A"}})
	in := d["updatedInput"].(map[string]any)
	if in["answers"].(map[string]string)["Q?"] != "A" || in["questions"] == nil {
		t.Errorf("AskUserQuestion answers not merged: %v", in)
	}
}

func TestExpandPasted(t *testing.T) {
	h := historyLine{
		Display:        "看这个 [Pasted text #1 +2 lines] 和 [Pasted text #2]",
		PastedContents: map[string]json.RawMessage{"1": json.RawMessage(`{"id":1,"type":"text","content":"x\ny"}`)},
	}
	if got := expandPasted(h); got != "看这个 x\ny 和 [Pasted text #2]" {
		t.Errorf("got %q", got)
	}
}

func TestLiveModelEffort(t *testing.T) {
	for in, want := range map[string]string{
		"Opus 5.5 (1M context)":           "claude-opus-5-5[1m]",
		"Opus 5.5 (1M context) (default)": "claude-opus-5-5[1m]",
		"Haiku 4.5":                       "claude-haiku-4-5",
		"Opus 5":                          "claude-opus-5",
		"Something New (default)":         "Something New",
	} {
		if got := modelFromDisplay(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
	m, e := switchEcho(json.RawMessage("\"<local-command-stdout>Set model to `Sonnet 5` and saved as your default for new sessions</local-command-stdout>\""))
	if m != "claude-sonnet-5" || e != "" {
		t.Fatalf("model echo: %q %q", m, e)
	}
	if _, e := switchEcho(json.RawMessage(`"<local-command-stdout>Set effort level to ultracode (saved as your default)</local-command-stdout>"`)); e != "ultracode" {
		t.Fatalf("effort echo: %q", e)
	}
	cat := json.RawMessage(`{"models":[{"value":"default","resolvedModel":"claude-opus-5-5"},{"value":"opus","resolvedModel":"claude-opus-5-5"},{"value":"haiku","resolvedModel":"claude-haiku-4-5-20251001"}]}`)
	if v := catalogValue(cat, "claude-opus-5-5"); v != "opus" {
		t.Errorf("具体的那项优先: %q", v)
	}
	if v := catalogValue(cat, "claude-opus-5-5[1m]"); v != "" {
		t.Errorf("1M 和目录里的 opus（200k）不是一个，留着全名: %q", v)
	}
	if v := catalogValue(cat, "claude-haiku-4-5"); v != "haiku" {
		t.Errorf("日期后缀不算: %q", v)
	}

	// 会话文件里：/effort 回显、之后一条回复带着实际用的 effort、再后面 /model；hooks 报的模型更早
	path := filepath.Join(t.TempDir(), "s.jsonl")
	lines := []string{
		`{"type":"user","timestamp":"2026-09-27T01:00:00Z","message":{"role":"user","content":"<local-command-stdout>Set effort level to low (saved as your default)</local-command-stdout>"}}`,
		`{"type":"assistant","timestamp":"2026-09-27T01:00:05Z","effort":"high","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"hi"}]}}`,
		"{\"type\":\"user\",\"timestamp\":\"2026-09-27T01:00:09Z\",\"message\":{\"role\":\"user\",\"content\":\"<local-command-stdout>Set model to `Opus 5.5 (1M context)` and saved</local-command-stdout>\"}}",
	}
	os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	rm := &room{}
	rm.syncLocked(path)
	if rm.effort.v != "high" || rm.model.v != "claude-opus-5-5[1m]" {
		t.Fatalf("会话文件里最新的: %+v %+v", rm.effort, rm.model)
	}
	s := &Server{cfg: &Config{Root: "/nope"}}
	hookAt := stampedAt("", "2026-09-27T00:59:00Z").t
	c, at := s.chatInfo("x", agentState{Model: "claude-haiku-4-5-20251001", ModelAt: hookAt, Effort: "medium", EffortAt: hookAt}, 0, rm.model, rm.effort)
	if c.ResolvedModel != "claude-opus-5-5[1m]" || c.Effort != "high" || at != rm.model.t {
		t.Fatalf("取最新的: %+v", c)
	}
	// 网页上刚切的比会话文件里的新
	c, _ = s.chatInfo("x", agentState{Model: "sonnet", ModelAt: rm.model.t + 1000, Effort: "max", EffortAt: rm.effort.t + 1000}, 0, rm.model, rm.effort)
	if c.Model != "sonnet" || c.Effort != "max" {
		t.Fatalf("网页上刚切的: %+v", c)
	}
}

func TestUnwrapPasted(t *testing.T) {
	raw := "\n\n<pasted_content id=\"1ce0\">\nWhat color?\n\n<attachments>\n- /u/a.png (image)\n</attachments>\n</pasted_content id=\"1ce0\">\n"
	if got := unwrapPasted(raw); got != "What color?\n\n<attachments>\n- /u/a.png (image)\n</attachments>" {
		t.Fatalf("%q", got)
	}
	e := entryFromRecord(rec(`{"type":"user","message":{"role":"user","content":` + mustString(raw) + `}}`))
	if e == nil || e.Blocks[0].Text != "What color?\n\n<attachments>\n- /u/a.png (image)\n</attachments>" {
		t.Fatalf("%+v", e)
	}
	if r := rec(`{"type":"user","message":{"role":"user","content":` + mustString(raw) + `}}`); promptTitle(r) != "What color?" {
		t.Fatalf("title: %q", promptTitle(r))
	}
	if s := "看 <pasted_content id=\"1\">x</pasted_content id=\"2\">"; unwrapPasted(s) != s {
		t.Fatal("对不上的不动")
	}
}

// 从真的 TUI 上抓下来的几屏
const (
	paneIdle = ` ▐▛███▛█   Claude Code v2.1.283
────────────────────────────────────────────────────────────
❯ Try "how do I log an error?"
────────────────────────────────────────────────────────────
  Model: Haiku 4.5 | Ctx: 0
  ⏵⏵ bypass permissions on (shift+tab to cycle) · ← for agents
`
	paneTrust = `────────────────────────────────────────────────────────────
 Accessing workspace:
 Quick safety check: Is this a project you created or one you trust?
 ❯ No, exit
   Yes, I trust this folder
 Enter to confirm · Esc to cancel
`
	paneManual = `────────────────────────────────────────────────────────────
❯ 
────────────────────────────────────────────────────────────
  ⏸ manual mode on · ← for agents
`
)

func TestPaneParsing(t *testing.T) {
	if !inputReady(paneIdle) || !inputReady(paneManual) || inputReady(paneTrust) {
		t.Fatal("inputReady")
	}
	if promptText(paneManual) != "" || promptText(strings.Replace(paneManual, "❯ ", "❯ [Pasted text #1 +4 lines]", 1)) != "[Pasted text #1 +4 lines]" {
		t.Fatal("promptText")
	}
	// 从真的 TUI 抓的（capture-pane -e）：淡色的是它猜的下一句，不算打了字；白色的是真打了的
	border := "\x1b[38;2;136;136;136m────────────────────────────────────\x1b[39m\n"
	ghost := border + "\x1b[39m❯ \x1b[2mUse the Bash tool to run: touch x\x1b[0m\n" + border
	typed := border + "\x1b[38;2;80;80;80m\x1b[48;2;55;55;55m❯ \x1b[38;2;255;255;255mWhat files did we create?\x1b[39m\n" + border
	if got := promptText(ghost); got != "" {
		t.Fatalf("淡色提示不算: %q", got)
	}
	if got := promptText(typed); got != "What files did we create?" {
		t.Fatalf("打了的字: %q", got)
	}
	if paneMode(paneFooter(paneIdle+"\n\n")) != "bypassPermissions" || paneMode(paneFooter("plan mode on\n"+paneManual)) != "default" {
		t.Fatal("paneFooter")
	}
	// 状态栏下面挂着后台子代理的列表（真 TUI 抓的）
	agents := paneIdle + "  ● main\n  ◯ general-purpose  Comparing baseline output   1h 19m · ↓ 750k tokens\n  ◯ general-purpose  Polling status files\n  ◯ general-purpose  Writing report\n"
	if m := paneMode(paneFooter(agents)); m != "bypassPermissions" {
		t.Fatalf("子代理列表下面: %s", m)
	}
	if paneMode(paneIdle) != "bypassPermissions" || paneMode(paneManual) != "default" ||
		paneMode(strings.Replace(paneManual, "manual mode on", "plan mode on (shift+tab to cycle)", 1)) != "plan" {
		t.Fatal("paneMode")
	}
}

func TestChatName(t *testing.T) {
	for path, want := range map[string]string{
		"/workspace/tool/remote-claude": "cc-remote-claude-0123abcd",
		"/w/.dotfiles":                  "cc-dotfiles-0123abcd",
		"/w/a.b:c":                      "cc-a-b-c-0123abcd",
	} {
		if got := chatName(path, "0123abcd-4567-4890-abcd-0123456789ab"); got != want {
			t.Errorf("%s: %s", path, got)
		}
	}
	for i := 0; i < 20; i++ {
		if id := uuid4(); !newSessionRe.MatchString(id) || id[14] != '4' || !strings.ContainsRune("89ab", rune(id[19])) {
			t.Fatalf("uuid4: %s", id)
		}
	}
}

func TestChatCommand(t *testing.T) {
	s := hookServer(t, "127.0.0.1:7681")
	echo := filepath.Join(t.TempDir(), "echo-args")
	if err := os.WriteFile(echo, []byte("#!/bin/sh\nfor a; do printf '%s\\0' \"$a\"; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.cfg.ClaudeBin = echo
	run := func(o ChatStart, resume, newID string) []string {
		out, err := exec.Command("sh", "-c", s.chatCommand("cc-x-1", resume, newID, o)).Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	}
	args := run(ChatStart{Model: "opus[1m]", Effort: "high", PermissionMode: "acceptEdits"}, "", "0123abcd-4567-4890-abcd-0123456789ab")
	j := strings.Join(args, " ")
	if v, _ := flag(args, "--model"); v != "opus[1m]" {
		t.Errorf("--model: %q", args)
	}
	if v, _ := flag(args, "--effort"); v != "high" {
		t.Errorf("--effort: %q", args)
	}
	if v, _ := flag(args, "--permission-mode"); v != "acceptEdits" || !strings.Contains(j, "--allow-dangerously-skip-permissions") {
		t.Errorf("权限模式，而且之后能切到 bypass: %q", args)
	}
	if strings.Contains(j, " --dangerously-skip-permissions") {
		t.Errorf("没选 bypass 不该跳过: %q", args)
	}
	args = run(ChatStart{Model: "default", PermissionMode: "bypassPermissions"}, "aaaa-bbbb", "")
	j = strings.Join(args, " ")
	if _, ok := flag(args, "--model"); ok || !strings.Contains(j, "--dangerously-skip-permissions") || strings.Contains(j, "--effort") {
		t.Errorf("default 不带 --model，bypass 直接跳过: %q", args)
	}
	if v, _ := flag(args, "--resume"); v != "aaaa-bbbb" {
		t.Errorf("--resume: %q", args)
	}
}

func TestRoomSync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	write := func(s string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(s)
		f.Close()
	}
	rm := &room{}
	if added, reset, _ := rm.syncLocked(path); !reset || len(added) != 0 {
		t.Fatalf("文件还没有: %v %v", added, reset)
	}
	write(`{"type":"permission-mode","permissionMode":"default"}` + "\n" +
		`{"type":"user","message":{"role":"user","content":"你好"},"timestamp":"2026-09-26T10:00:00Z"}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"在"}],"usage":{"input_tokens":3,"cache_creation_input_tokens":100,"cache_read_input_tokens":1000}}}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"半行`)
	added, reset, _ := rm.syncLocked(path)
	if reset || len(added) != 2 || added[1].Model != "claude-opus-5-5" {
		t.Fatalf("两条完整的，半行留着: %+v", added)
	}
	if rm.usage == nil || rm.usage.TotalTokens != 1103 || rm.actual != "claude-opus-5-5" {
		t.Fatalf("usage: %+v %q", rm.usage, rm.actual)
	}
	write(`"}]}}` + "\n" + `{"type":"system","subtype":"turn_duration","durationMs":4200}` + "\n")
	added, _, turns := rm.syncLocked(path)
	if len(added) != 1 || added[0].Blocks[0].Text != "半行" || len(turns) != 1 || turns[0] != 4200 {
		t.Fatalf("接上半行: %+v %v", added, turns)
	}
	if added, _, _ := rm.syncLocked(path); len(added) != 0 {
		t.Fatal("没新内容")
	}
	if _, reset, _ := rm.syncLocked(path + ".other"); !reset || len(rm.entries) != 0 {
		t.Fatal("换了文件（/clear）从头来")
	}
}

// 端到端：真的跑 PermissionRequest 的 hook 命令（阻塞的 curl），页面上答了它才返回
func TestPermissionHookEndToEnd(t *testing.T) {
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
	if err := json.Unmarshal([]byte(s.claudeHookSettings("cc-perm")), &settings); err != nil {
		t.Fatal(err)
	}
	command := settings.Hooks["PermissionRequest"][0].Hooks[0].Command
	start := func(input string) (chan string, *PermissionReq) {
		out := make(chan string, 1)
		cmd := exec.Command("sh", "-c", command)
		cmd.Stdin = strings.NewReader(input)
		go func() {
			b, err := cmd.Output()
			if err != nil {
				t.Errorf("hook 命令要成功: %v", err)
			}
			out <- string(b)
		}()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			rm := s.chats.room("cc-perm")
			rm.mu.Lock()
			var p *PermissionReq
			if len(rm.pending) > 0 {
				p = rm.pending[0]
			}
			rm.mu.Unlock()
			if p != nil {
				return out, p
			}
			select {
			case o := <-out:
				t.Fatalf("没等就返回了: %q", o)
			case <-time.After(20 * time.Millisecond):
			}
		}
		t.Fatal("请求没挂上")
		return nil, nil
	}

	// 回答提问：answers 进 updatedInput
	out, p := start(`{"session_id":"sid","hook_event_name":"PermissionRequest","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"哪个？","options":[{"label":"甲"}]}]}}`)
	if p.Tool != "AskUserQuestion" || s.status.m["cc-perm"].Status != "waiting" {
		t.Fatalf("%+v %+v", p, s.status.m["cc-perm"])
	}
	if err := s.chats.respond("cc-perm", PermissionAnswer{ID: p.ID, Choice: "allow", Answers: map[string]string{"哪个？": "甲"}}); err != nil {
		t.Fatal(err)
	}
	var got struct {
		H struct {
			Event    string `json:"hookEventName"`
			Decision struct {
				Behavior     string         `json:"behavior"`
				UpdatedInput map[string]any `json:"updatedInput"`
			} `json:"decision"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(<-out), &got); err != nil || got.H.Event != "PermissionRequest" || got.H.Decision.Behavior != "allow" ||
		got.H.Decision.UpdatedInput["answers"].(map[string]any)["哪个？"] != "甲" {
		t.Fatalf("决定不对: %+v %v", got, err)
	}
	if err := s.chats.respond("cc-perm", PermissionAnswer{ID: p.ID, Choice: "allow"}); err == nil {
		t.Fatal("答过的不能再答")
	}

	// 打开终端页：等着的交给 TUI（hook 什么也不输出）
	out, p = start(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"rm -rf build"},"permission_suggestions":[{"type":"addRules","behavior":"allow","rules":[{"toolName":"Bash","ruleContent":"rm:*"}],"destination":"localSettings"}]}`)
	if !p.CanAlways || p.Always == nil || p.Always.Label != "Bash(rm:*)" {
		t.Fatalf("总是允许: %+v", p)
	}
	s.chats.termVisible("cc-perm", true)
	if o := <-out; o != "" {
		t.Fatalf("交给 TUI 时不能输出决定: %q", o)
	}
	// 终端页开着时来的直接交给 TUI
	cmd := exec.Command("sh", "-c", command)
	cmd.Stdin = bytes.NewBufferString(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{}}`)
	if b, err := cmd.Output(); err != nil || len(b) != 0 {
		t.Fatalf("%v %q", err, b)
	}
	s.chats.termVisible("cc-perm", false)
	rm := s.chats.room("cc-perm")
	if len(rm.pending) != 0 {
		t.Fatalf("处理完的要清掉: %+v", rm.pending)
	}
}

// 真的 tmux：打进去的字（多行）原样到了窗格里的程序，回车也到了
func TestSubmitRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	s := &Server{cfg: &Config{TmuxBin: "tmux"}}
	s.chats = newChatHub(s)
	out := filepath.Join(t.TempDir(), "got")
	// 假 TUI：画一个输入框，然后把收到的东西存下来
	script := `printf '────────────────────\n❯ \n────────────────────\n'; stty -echo; cat > ` + shq(out)
	if b, err := s.tmux("new-session", "-d", "-s", "rc-chat", "-x", "80", "-y", "20", "sh -c "+shq(script)).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	defer s.tmux("kill-server").Run()
	if err := s.waitReady("rc-chat", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := s.chats.submit("rc-chat", "第一行\n第二行 'quote' $HOME"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		b, _ := os.ReadFile(out)
		if regexp.MustCompile(`第一行\s+第二行 'quote' \$HOME\s*\n$`).Match(b) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("窗格里收到的: %q", b)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 窗格停在 tmux 的复制模式里（在终端里往上翻过记录）：回车以前会被复制模式吃掉，消息只进了输入框、发不出去
func TestSubmitInCopyMode(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	s := &Server{cfg: &Config{TmuxBin: "tmux"}}
	s.chats = newChatHub(s)
	out := filepath.Join(t.TempDir(), "got")
	script := `printf '────────────────────\n❯ \n────────────────────\n'; stty -echo; cat > ` + shq(out)
	if b, err := s.tmux("new-session", "-d", "-s", "rc-copy", "-x", "80", "-y", "20", "sh -c "+shq(script)).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	defer s.tmux("kill-server").Run()
	if err := s.waitReady("rc-copy", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	inMode := func() string {
		b, _ := s.tmux("display-message", "-p", "-t", "=rc-copy:", "#{pane_in_mode}").Output()
		return strings.TrimSpace(string(b))
	}
	if b, err := s.tmux("copy-mode", "-t", "=rc-copy:").CombinedOutput(); err != nil || inMode() != "1" {
		t.Fatalf("进不了复制模式: %v %s", err, b)
	}
	if err := s.chats.submit("rc-copy", "复制模式里发的"); err != nil {
		t.Fatal(err)
	}
	if inMode() != "0" {
		t.Error("发消息前应该先退出复制模式")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		b, _ := os.ReadFile(out)
		if regexp.MustCompile(`复制模式里发的\s*\n$`).Match(b) { // 末尾的换行就是回车到了
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("窗格里收到的: %q", b)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 回车怎么都没被收下（字一直留在输入框里）：报错，不能当成发出去了
func TestSubmitNotSent(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	s := &Server{cfg: &Config{TmuxBin: "tmux"}}
	s.chats = newChatHub(s)
	// 假 TUI：光标停在 ❯ 后面，打进去的字回显在那儿，回车只是换行，输入框那行不会清
	script := `printf '────────────────────\n❯ '; cat > /dev/null`
	if b, err := s.tmux("new-session", "-d", "-s", "rc-stuck", "-x", "80", "-y", "20", "sh -c "+shq(script)).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	defer s.tmux("kill-server").Run()
	if err := s.waitReady("rc-stuck", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := s.chats.submit("rc-stuck", "发不出去的"); err != errNotSent {
		t.Fatalf("got %v", err)
	}
}

// 监视（Monitor 工具）算后台命令：中途报事件不算完，到点了 / 命令退出了 / 被停掉才算
func TestNoteMonitor(t *testing.T) {
	agents := map[string]*Subagent{}
	feed := func(lines ...string) {
		for _, l := range lines {
			noteAgents(agents, []byte(l))
		}
	}
	running := func() int {
		n := 0
		for _, a := range runningAgents("", agents) {
			if a.Kind == "shell" && a.Type == "monitor" && a.Background {
				n++
			}
		}
		return n
	}
	start := func(tool, task string) {
		feed(`{"type":"assistant","timestamp":"2026-10-05T03:11:29Z","message":{"content":[{"type":"tool_use","id":"`+tool+`","name":"Monitor","input":{"description":"第 29 轮审查结论","timeout_ms":1800000,"command":"while true; do sleep 5; done"}}]}}`,
			`{"type":"user","toolUseResult":{"taskId":"`+task+`","timeoutMs":1800000,"persistent":false},"message":{"content":[{"type":"tool_result","tool_use_id":"`+tool+`","content":"Monitor started"}]}}`)
	}
	start("tu1", "m1")
	if running() != 1 || agents["tu1"].AgentID != "m1" || agents["tu1"].Description != "第 29 轮审查结论" {
		t.Fatalf("%+v", agents["tu1"])
	}
	// 报事件：还在跑
	feed(`{"type":"user","message":{"content":"<task-notification>\n<task-id>m1</task-id>\n<summary>Monitor event: \"第 29 轮审查结论\"</summary>\n<event>codex r29: DONE</event>\n</task-notification>"}}`)
	if running() != 1 {
		t.Fatal("报事件不算完")
	}
	// 到点了
	feed(`{"type":"user","message":{"content":"<task-notification>\n<task-id>m1</task-id>\n<summary>Monitor event</summary>\n<event>[Monitor expired after 30m with 1 event delivered. Re-arm it if you still need the watch.]</event>\n</task-notification>"}}`)
	if running() != 0 {
		t.Fatal("到点了要算完")
	}
	// 命令自己退出了
	start("tu2", "m2")
	feed(`{"type":"user","message":{"content":"<task-notification>\n<task-id>m2</task-id>\n<tool-use-id>tu2</tool-use-id>\n<status>completed</status>\n</task-notification>"}}`)
	// 被 TaskStop 停掉
	start("tu3", "m3")
	feed(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu9","name":"TaskStop","input":{"task_id":"m3"}}]}}`)
	if running() != 0 {
		t.Fatalf("退出的、停掉的都要算完: %+v %+v", agents["tu2"], agents["tu3"])
	}
}

func TestNoteAgents(t *testing.T) {
	agents := map[string]*Subagent{}
	for _, l := range []string{
		// 同步的：发出去 → 结果回来就算完
		`{"type":"assistant","timestamp":"2026-09-27T01:00:00Z","message":{"content":[{"type":"tool_use","id":"tu1","name":"Agent","input":{"description":"查接口","subagent_type":"Explore"}}]}}`,
		// 后台的：结果只是「已启动」，带 agentId
		`{"type":"assistant","timestamp":"2026-09-27T01:00:01Z","message":{"content":[{"type":"tool_use","id":"tu2","name":"Agent","input":{"description":"跑全量","subagent_type":"general-purpose","run_in_background":"true"}}]}}`,
		`{"type":"user","toolUseResult":{"isAsync":true,"status":"async_launched","agentId":"a2"},"message":{"content":[{"type":"tool_result","tool_use_id":"tu2","content":"launched"}]}}`,
		`{"type":"assistant","timestamp":"2026-09-27T01:00:02Z","message":{"content":[{"type":"tool_use","id":"tu3","name":"Task","input":{"description":"第三个","run_in_background":true}}]}}`,
		`{"type":"user","toolUseResult":{"isAsync":true,"agentId":"a3"},"message":{"content":[{"type":"tool_result","tool_use_id":"tu3","content":"launched"}]}}`,
		`{"type":"user","toolUseResult":{"status":"completed"},"message":{"content":[{"type":"tool_result","tool_use_id":"tu1","content":"done"}]}}`,
	} {
		noteAgents(agents, []byte(l))
	}
	if !agents["tu1"].done || agents["tu2"].done || agents["tu2"].AgentID != "a2" || !agents["tu2"].Background || agents["tu1"].Type != "Explore" {
		t.Fatalf("%+v %+v", agents["tu1"], agents["tu2"])
	}
	noteAgents(agents, []byte(`{"type":"user","message":{"content":"<task-notification>\n<task-id>a2</task-id>\n<status>completed</status>\n</task-notification>"}}`))
	if !agents["tu2"].done || agents["tu3"].done {
		t.Fatal("通知里报了完成的才算完")
	}
	noteAgents(agents, []byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu9","name":"TaskStop","input":{"task_id":"a3"}}]}}`))
	if !agents["tu3"].done {
		t.Fatal("TaskStop 停掉的也算完")
	}
}

// 端到端：状态栏命令把 JSON 转给 rcweb，再交给用户自己的状态栏命令，TUI 上显示的还是用户的
func TestStatusLineTap(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("没有 curl")
	}
	var s *Server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.handleHook(w, r) }))
	defer srv.Close()
	s = hookServer(t, strings.TrimPrefix(srv.URL, "http://"))
	s.cfg.ClaudeDir = t.TempDir()
	os.WriteFile(filepath.Join(s.cfg.ClaudeDir, "settings.json"), []byte(`{"statusLine":{"type":"command","command":"cat >/dev/null; echo USER-SL","padding":0,"refreshInterval":10}}`), 0o644)
	var settings struct {
		StatusLine map[string]any `json:"statusLine"`
	}
	if err := json.Unmarshal([]byte(s.claudeHookSettings("cc-sl")), &settings); err != nil {
		t.Fatal(err)
	}
	if settings.StatusLine["refreshInterval"] != float64(10) || settings.StatusLine["padding"] != float64(0) {
		t.Fatalf("用户的 padding / 刷新间隔要照抄: %v", settings.StatusLine)
	}
	s.status.update("cc-sl", true, func(a *agentState) { a.Model, a.ModelAt = "sonnet", 1 })
	run := func(in string) string {
		cmd := exec.Command("sh", "-c", settings.StatusLine["command"].(string))
		cmd.Stdin = strings.NewReader(in)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	if out := run(`{"model":{"id":"claude-opus-5-5[1m]","display_name":"Opus 5.5 (1M context)"},"effort":{"level":"xhigh"},"context_window":{"context_window_size":1000000}}`); out != "USER-SL" {
		t.Fatalf("用户的状态栏输出: %q", out)
	}
	a, _ := s.status.get("cc-sl")
	if a.Model != "claude-opus-5-5[1m]" || a.Effort != "xhigh" || a.EffortAt == 0 || a.Window != 1_000_000 {
		t.Fatalf("没记上: %+v", a)
	}
	at := a.ModelAt
	run(`{"model":{"id":"claude-opus-5-5[1m]"},"effort":{"level":"xhigh"}}`)
	if a, _ = s.status.get("cc-sl"); a.ModelAt != at {
		t.Fatal("没变就别动时间")
	}
	// 会话里实际用上的具体模型记成「上次用的」，新对话默认用它
	s.settings = newSettingsStore(t.TempDir())
	s.status.onModel = s.rememberUsed
	run(`{"model":{"id":"claude-sonnet-5"},"effort":{"level":"high"}}`)
	if last := s.settings.get().Chat[agentClaude].Last; last == nil || last.Model != "claude-sonnet-5" || last.Effort != "high" {
		t.Fatalf("上次用的: %+v", last)
	}
	run(`{"model":{"id":"claude-haiku-4-5-20251001"}}`) // Haiku 不支持 effort
	if a, _ = s.status.get("cc-sl"); a.Effort != "" || a.Model != "claude-haiku-4-5-20251001" {
		t.Fatalf("换成不支持 effort 的模型: %+v", a)
	}
}

func TestContextWindow(t *testing.T) {
	h := newChatHub(&Server{})
	rm := &room{usage: &ContextUsage{TotalTokens: 437_000}}
	for _, c := range []struct {
		a    agentState
		info ChatInfo
		used int
		want int
	}{
		{agentState{Window: 200_000}, ChatInfo{}, 50_000, 200_000}, // 状态栏说了算
		{agentState{}, ChatInfo{Model: "opus", ResolvedModel: "claude-opus-5-5[1m]"}, 50_000, 1_000_000},
		{agentState{}, ChatInfo{Model: "opus", ResolvedModel: "claude-opus-5-5"}, 50_000, 200_000},
		// 老会话：会话文件里只有 claude-opus-5-5，但都用到 43.7 万了，窗口只能是 100 万
		{agentState{}, ChatInfo{Model: "opus", ResolvedModel: "claude-opus-5-5"}, 437_000, 1_000_000},
	} {
		rm.usage.TotalTokens = c.used
		u := h.contextLocked(rm, c.a, c.info)
		if u.MaxTokens != c.want || u.Percentage != float64(c.used)/float64(c.want)*100 {
			t.Fatalf("%+v %+v 用了 %d: %+v", c.a, c.info, c.used, u)
		}
	}
	// 压缩过：现在只用了 9 万，但之前到过 76 万
	rm.usage.TotalTokens, rm.peak = 94_000, 766_000
	if u := h.contextLocked(rm, agentState{}, ChatInfo{Model: "opus", ResolvedModel: "claude-opus-5-5"}); u.MaxTokens != 1_000_000 {
		t.Fatalf("压缩过的老会话: %+v", u)
	}
	// 从会话文件里算峰值：同一个模型到过 76 万，压缩后 9 万 → 峰值还在；换了模型重新算
	line := func(model string, n int) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"2026-09-27T07:00:00Z","message":{"model":%q,"role":"assistant","content":[{"type":"text","text":"x"}],"usage":{"input_tokens":%d,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1}}}`+"\n", model, n)
	}
	path := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(path, []byte(line("claude-opus-5-5", 766_000)+line("claude-opus-5-5", 94_000)), 0o600)
	fr := &room{}
	fr.syncLocked(path)
	if fr.peak != 766_000 || fr.usage.TotalTokens != 94_000 {
		t.Fatalf("峰值 %d 现在 %d", fr.peak, fr.usage.TotalTokens)
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(line("claude-haiku-4-5-20251001", 30_000))
	f.Close()
	fr.syncLocked(path)
	if fr.peak != 30_000 {
		t.Fatalf("换了模型峰值重算: %d", fr.peak)
	}
	if h.contextLocked(&room{}, agentState{}, ChatInfo{}) != nil {
		t.Fatal("还没有用量就不报")
	}
}

func TestBackgroundWork(t *testing.T) {
	// 状态栏上的 N shells（真 TUI 抓的那行）
	withShells := strings.Replace(paneIdle, "⏵⏵ bypass permissions on (shift+tab to cycle) · ← for agents", "⏵⏵ auto mode on · 5 shells · ← for agents", 1) + "  ● main\n  ◯ general-purpose  Updating verification results\n"
	if n, ok := paneShells(withShells); !ok || n != 5 {
		t.Fatalf("5 shells: %d %v", n, ok)
	}
	// 监视（Monitor）在状态栏上是「1 monitor」，和 shells 一起算
	for footer, want := range map[string]int{
		"⏵⏵ bypass permissions on · 1 monitor · ← for agents":            1,
		"⏵⏵ bypass permissions on · 2 shells · 1 monitor · ← for agents": 3,
		"⏵⏵ auto mode on · 1 shell":                                      1,
	} {
		p := strings.Replace(paneIdle, "⏵⏵ bypass permissions on (shift+tab to cycle) · ← for agents", footer, 1)
		if n, ok := paneShells(p); !ok || n != want {
			t.Errorf("%s: %d %v", footer, n, ok)
		}
	}
	if n, ok := paneShells(paneIdle); !ok || n != 0 {
		t.Fatalf("没有这段就是 0: %d %v", n, ok)
	}
	if _, ok := paneShells(paneTrust); ok {
		t.Fatal("看不到状态栏时不算数")
	}

	// 后台命令：发出去 → 结果带 backgroundTaskId → 通知报完
	agents := map[string]*Subagent{}
	for _, l := range []string{
		`{"type":"assistant","timestamp":"2026-09-27T01:00:00Z","message":{"content":[{"type":"tool_use","id":"b1","name":"Bash","input":{"command":"go test ./...","description":"跑测试","run_in_background":true}}]}}`,
		`{"type":"user","toolUseResult":{"stdout":"","backgroundTaskId":"bx1"},"message":{"content":[{"type":"tool_result","tool_use_id":"b1","content":"running"}]}}`,
		`{"type":"assistant","timestamp":"2026-09-27T01:00:01Z","message":{"content":[{"type":"tool_use","id":"b2","name":"Bash","input":{"command":"sleep 99","run_in_background":"true"}}]}}`,
		`{"type":"user","toolUseResult":{"stdout":""},"message":{"content":[{"type":"tool_result","tool_use_id":"b2","content":"blocked","is_error":true}]}}`,
		`{"type":"assistant","timestamp":"2026-09-27T01:00:02Z","message":{"content":[{"type":"tool_use","id":"b3","name":"Bash","input":{"command":"ls"}}]}}`,
	} {
		noteAgents(agents, []byte(l))
	}
	if a := agents["b1"]; a == nil || a.Kind != "shell" || a.AgentID != "bx1" || a.done || a.Step != "go test ./..." {
		t.Fatalf("后台命令: %+v", a)
	}
	if !agents["b2"].done || agents["b3"] != nil {
		t.Fatal("没真跑起来的算完；前台命令不记")
	}
	rm := &room{agents: agents, shells: 1}
	if got := rm.runningTasksLocked(); len(got) != 1 || got[0].ToolUseID != "b1" {
		t.Fatalf("在跑: %+v", got)
	}
	rm.shells = 0
	if got := rm.runningTasksLocked(); len(got) != 0 {
		t.Fatalf("状态栏说 0 个就都完了: %+v", got)
	}
	noteAgents(agents, []byte(`{"type":"user","message":{"content":"<task-notification>\n<task-id>bx1</task-id>\n<status>completed</status>\n</task-notification>"}}`))
	if !agents["b1"].done {
		t.Fatal("通知报完")
	}

	// 这一轮完了、后台还有活：标 background，不发「做完了」；后台的都完了算做完
	st := newStatusStore(t.TempDir())
	var got []Notice
	st.onNotice = func(n Notice) { got = append(got, n) }
	st.event("cc-b", agentClaude, hookInput{Event: "UserPromptSubmit", Prompt: "跑全量"})
	st.event("cc-b", agentClaude, hookInput{Event: "Stop", LastMessage: "在后台跑着", background: true})
	if a := st.m["cc-b"]; a.Status != "background" || len(got) != 0 {
		t.Fatalf("后台运行中、不发通知: %+v %+v", a, got)
	}
	st.watch("cc-b", true)
	st.watch("cc-b", false)
	if st.m["cc-b"].Status != "background" {
		t.Fatal("看过了也还是后台运行中（不是空闲）")
	}
	st.sync([]TmuxSession{{Name: "cc-b"}}, nil, map[string]bool{"cc-b": false})
	if st.m["cc-b"].Status != "done" {
		t.Fatalf("后台的都完了: %+v", st.m["cc-b"])
	}
	st.sync([]TmuxSession{{Name: "cc-b"}}, nil, map[string]bool{"cc-b": true})
	if st.m["cc-b"].Status != "background" {
		t.Fatalf("停着的又发现后台有活: %+v", st.m["cc-b"])
	}
}
