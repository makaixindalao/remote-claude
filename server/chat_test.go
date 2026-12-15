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
	// 排着队时的提示，光标反白压在第一个字上（claude 2.1.300 抓的）；光标在打了的字中间、末尾
	queued := border + "\x1b[38;5;246m❯\u00a0\x1b[7m\x1b[39mP\x1b[0;2mress up to edit queued messages\x1b[0m\n" + border
	mid := border + "\x1b[38;5;246m❯\u00a0\x1b[39mhel\x1b[7ml\x1b[27mo\x1b[39m\n" + border
	end := border + "\x1b[38;5;246m❯\u00a0\x1b[39mhello\x1b[7m \x1b[0m\n" + border
	if got := promptText(queued); got != "" {
		t.Fatalf("排队的提示不算: %q", got)
	}
	if got := promptSuggestion(queued); got != "" {
		t.Fatalf("排队的提示不是建议: %q", got)
	}
	if got, got2 := promptText(mid), promptText(end); got != "hello" || got2 != "hello" {
		t.Fatalf("光标在字中间 / 末尾: %q %q", got, got2)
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
	settings := func(args []string) map[string]any {
		t.Helper()
		v, _ := flag(args, "--settings")
		var m map[string]any
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			t.Fatalf("--settings %q: %v", v, err)
		}
		return m
	}
	if m := settings(args); m["ultracode"] != nil || m["hooks"] == nil {
		t.Errorf("没开 ultracode 就不提它: %v", m)
	}
	// ultracode 和 hooks 在同一份 --settings 里；effort 照样用选的那档（--effort ultracode 会顶掉它）
	args = run(ChatStart{Effort: "high", Ultracode: true, PermissionMode: "default"}, "", "0123abcd-4567-4890-abcd-0123456789ab")
	if m := settings(args); m["ultracode"] != true || m["hooks"] == nil || m["statusLine"] == nil {
		t.Errorf("ultracode 和 hooks 合在一起: %v", m)
	}
	if v, _ := flag(args, "--effort"); v != "high" || strings.Count(strings.Join(args, " "), "--settings") != 1 {
		t.Errorf("effort 不变、只有一份 --settings: %q", args)
	}
	// 挂不了 hooks 时只带 ultracode
	s.hookToken = ""
	if m := settings(run(ChatStart{Ultracode: true, PermissionMode: "default"}, "", "")); len(m) != 1 || m["ultracode"] != true {
		t.Errorf("没有 hooks: %v", m)
	}
	if _, ok := flag(run(ChatStart{PermissionMode: "default"}, "", ""), "--settings"); ok {
		t.Error("什么都没有就不带 --settings")
	}
}

func TestUltracode(t *testing.T) {
	for in, want := range map[string]string{
		"<local-command-stdout>Ultracode on (this session only): dynamic workflows on every task. Effort stays high.</local-command-stdout>":           "on",
		"<local-command-stdout>Ultracode off. Effort stays high.</local-command-stdout>":                                                               "off",
		"<local-command-stdout>Ultracode needs dynamic workflows enabled (see /config). Valid options are: low, high</local-command-stdout>":           "off",
		"<local-command-stdout>Ultracode isn't available on claude-haiku-4-5. Valid options are: low, high, auto</local-command-stdout>":               "off",
		"<local-command-stdout>Current effort level: high (Comprehensive implementation with extensive testing) · Ultracode on</local-command-stdout>": "on",
		"<local-command-stdout>Effort level set to auto · Ultracode off</local-command-stdout>":                                                        "off",
		"<local-command-stdout>Set effort level to high (this session only): Comprehensive implementation</local-command-stdout>":                      "",
		"Ultracode on 的时候会怎样？": "",
	} {
		if got := ultracodeEcho(json.RawMessage(mustString(in))); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}

	// 会话文件里：网页上开了（回显）→ 说话（ultra_effort_enter）→ 终端里关了 → 再说话（ultra_effort_exit）
	path := filepath.Join(t.TempDir(), "s.jsonl")
	write := func(lines ...string) {
		os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	}
	on := `{"type":"user","timestamp":"2026-11-14T04:36:26Z","message":{"role":"user","content":"<local-command-stdout>Ultracode on (this session only): dynamic workflows on every task. Effort stays high.</local-command-stdout>"}}`
	enter := `{"type":"attachment","timestamp":"2026-11-14T04:37:00Z","attachment":{"type":"ultra_effort_enter","reminderType":"full"}}`
	off := `{"type":"user","timestamp":"2026-11-14T04:38:00Z","message":{"role":"user","content":"<local-command-stdout>Ultracode off. Effort stays high.</local-command-stdout>"}}`
	exit := `{"type":"attachment","timestamp":"2026-11-14T04:39:00Z","attachment":{"type":"ultra_effort_exit"}}`
	side := `{"type":"attachment","isSidechain":true,"timestamp":"2026-11-14T04:40:00Z","attachment":{"type":"ultra_effort_enter","reminderType":"full"}}`
	rm := &room{}
	write(on)
	rm.syncLocked(path)
	if rm.ultracode.v != "on" {
		t.Fatalf("回显开了: %+v", rm.ultracode)
	}
	write(on, enter, off)
	rm.syncLocked(path)
	if rm.ultracode.v != "off" {
		t.Fatalf("回显关了: %+v", rm.ultracode)
	}
	write(on, enter, off, exit, side)
	rm.syncLocked(path)
	if rm.ultracode.v != "off" || rm.ultracode.t != stampedAt("", "2026-11-14T04:39:00Z").t {
		t.Fatalf("子代理的不算: %+v", rm.ultracode)
	}
	rm2 := &room{}
	write(enter)
	rm2.syncLocked(path)
	if rm2.ultracode.v != "on" {
		t.Fatalf("没有回显（起的时候带的、终端里按快捷键开的），看 ultra_effort_enter: %+v", rm2.ultracode)
	}

	// 页面上看到的：网页上 / 起的时候定的和会话文件里的比谁新
	s := &Server{cfg: &Config{Root: "/nope"}}
	h := &chatHub{s: s}
	rm.name = "x"
	before, after := rm.ultracode.t-1000, rm.ultracode.t+1000
	if c := h.infoLocked(rm, agentState{Agent: agentClaude, Ultracode: "on", UltracodeAt: before}); c.Ultracode {
		t.Error("会话文件里后来关了")
	}
	if c := h.infoLocked(rm, agentState{Agent: agentClaude, Ultracode: "on", UltracodeAt: after}); !c.Ultracode {
		t.Error("网页上刚开的")
	}
	if c := h.infoLocked(rm2, agentState{Agent: agentClaude, Ultracode: "off", UltracodeAt: after}); c.Ultracode {
		t.Error("续的会话以前开过，新起的进程没带")
	}
	if c := h.infoLocked(rm2, agentState{Agent: agentClaude}); !c.Ultracode {
		t.Error("扫出来的 claude：只看会话文件")
	}
	if c := h.infoLocked(&room{name: "x"}, agentState{Agent: agentCodex, Ultracode: "on", UltracodeAt: after}); c.Ultracode {
		t.Error("codex 没有 ultracode")
	}
	if err := (&ChatStart{Agent: agentCodex, Ultracode: true}).validate(); err == nil {
		t.Error("codex 新对话不能带 ultracode")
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
	tmuxTmp(t)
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
	tmuxTmp(t)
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
	tmuxTmp(t)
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

// 测试二进制在 tmux 里当假 TUI 用（见 fakeTUI）
func TestMain(m *testing.M) {
	if out := os.Getenv("RC_FAKE_TUI"); out != "" {
		fakeTUI(out)
		return
	}
	// 别连这台机器上真开着的 Orca：新建对话会开到它里面去（见 orca.go）。要测 Orca 的自己设 RCWEB_ORCA_DIR
	if os.Getenv("RCWEB_ORCA_DIR") == "" {
		os.Setenv("RCWEB_ORCA_DIR", "off")
	}
	os.Exit(m.Run())
}

// fakeTUI：照 claude 的样子画输入框，按 claude 的规矩处理按键（真 TUI 上量过的）——
// 括号粘贴进输入框；回车把输入框里的字记一行到 out、开始「回复」；回复中按 Esc 打断，还没回复的那条退回输入框；
// 一秒内连按两下 Esc：输入框有字就清空，空着就打开回退列表（没有输入框了）。终端得是 raw 模式（stty raw -echo）
func fakeTUI(out string) {
	input, last, rewind, running := "", "", false, false
	// RC_FAKE_REWIND：照真 TUI 的样子演回退列表和确认框（见 fakeRewind），发出去的消息马上算回完了
	full := os.Getenv("RC_FAKE_REWIND") != ""
	rw := &fakeRewind{out: out}
	// RC_FAKE_QUEUE：在跑的时候回车是排进队（照 claude 2.1.300 抓的样子，见 queue.go 开头）：
	// 排着队时 Esc 打断并把排着的当新的一轮发出去，Ctrl+X Ctrl+S 立即发送。收到的记在 out 里，前面标 [interrupted] / [sendnow]
	queueing := os.Getenv("RC_FAKE_QUEUE") != ""
	var queue []string
	record := func(lines ...string) {
		f, _ := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		for _, l := range lines {
			fmt.Fprintln(f, l)
		}
		f.Close()
	}
	flush := func(mark string) {
		record(append([]string{mark}, queue...)...)
		queue = nil
	}
	var lastEsc time.Time
	esc := func() {
		// 真 TUI 的连按不到一秒（见 escPair）；正好一秒的话和服务端隔开的那一秒压线比，测试时好时坏
		pair := time.Since(lastEsc) < escPair-200*time.Millisecond
		lastEsc = time.Now()
		switch {
		case running && len(queue) > 0:
			flush("[interrupted]")
			lastEsc = time.Time{}
		case rw.mode != "":
			rw.esc()
			lastEsc = time.Time{}
		case rewind:
			rewind = false
		case running:
			running, input, lastEsc = false, last+input, time.Time{}
		case pair && input != "":
			input, lastEsc = "", time.Time{}
		case pair && full:
			rw.open()
			lastEsc = time.Time{}
		case pair:
			rewind, lastEsc = true, time.Time{}
		}
	}
	draw := func() {
		if rw.mode != "" {
			fmt.Print("\x1b[H\x1b[2J" + strings.ReplaceAll(rw.draw(), "\n", "\r\n"))
			return
		}
		if rewind {
			fmt.Print("\x1b[H\x1b[2J Rewind\r\n Esc to cancel\r\n")
			return
		}
		fmt.Print("\x1b[H\x1b[2J")
		for _, q := range queue {
			fmt.Printf("❯ %s\r\n", q)
		}
		shown := strings.ReplaceAll(input, "\n", "\r\n  ")
		if len(queue) > 0 {
			fmt.Print("  ctrl+x ctrl+s to send now\r\n")
			if input == "" { // 光标反白压在淡色提示的第一个字上
				shown = "\x1b[7mP\x1b[0;2mress up to edit queued messages\x1b[0m"
			}
		}
		fmt.Printf("────────────────────\r\n❯ %s\r\n────────────────────\r\n", shown)
	}
	fmt.Print("\x1b[?2004h") // 要括号粘贴（真 TUI 也要）：不然 tmux 把粘贴里的换行当回车
	draw()
	buf, pending := make([]byte, 4096), ""
	for {
		n, err := os.Stdin.Read(buf)
		if err != nil {
			return
		}
		pending += string(buf[:n])
	parse:
		for pending != "" {
			switch {
			case strings.HasPrefix(pending, "\x1b[200~"):
				end := strings.Index(pending, "\x1b[201~")
				if end < 0 {
					break parse // 粘贴还没收全
				}
				input += strings.ReplaceAll(pending[6:end], "\r", "\n") // tmux 粘贴时把换行换成了回车
				pending = pending[end+6:]
			case rw.mode != "" && (strings.HasPrefix(pending, "\x1b[A") || strings.HasPrefix(pending, "\x1bOA")):
				pending = pending[3:]
				rw.move(-1)
			case rw.mode != "" && (strings.HasPrefix(pending, "\x1b[B") || strings.HasPrefix(pending, "\x1bOB")):
				pending = pending[3:]
				rw.move(1)
			case strings.HasPrefix(pending, "\x1b["):
				if len(pending) < 6 {
					break parse
				}
				pending = pending[2:] // 别的转义序列：不认，扔掉
			case pending[0] == 0x1b:
				pending = pending[1:]
				esc()
			case queueing && pending == "\x18":
				break parse // Ctrl+X 后面那个键还没到
			case queueing && strings.HasPrefix(pending, "\x18\x13"):
				pending = pending[2:]
				switch {
				case input != "" && running:
					queue, input = append(queue, input), ""
				case input != "":
					record(input)
					last, input, running = input, "", true
				}
				if running && len(queue) > 0 {
					flush("[sendnow]")
				}
			case rw.mode != "":
				c := pending[0]
				pending = pending[1:]
				if restored, ok := rw.key(c, draw); ok {
					input = restored
				}
			case pending[0] == '\r':
				pending = pending[1:]
				if queueing && running && input != "" {
					queue, input = append(queue, input), ""
					break
				}
				if input != "" && !rewind {
					f, _ := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
					fmt.Fprintln(f, input)
					f.Close()
					if full {
						rw.msgs = append(rw.msgs, input)
						input = ""
					} else {
						last, input, running = input, "", true
					}
				}
			default:
				input += pending[:1]
				pending = pending[1:]
			}
		}
		draw()
	}
}

// fakeRewind：假 TUI 里的回退，样子照 claude 2.1.302 抓下来的写（见 rewind.go 开头）。以 edit 开头的消息算改过代码
type fakeRewind struct {
	out         string
	msgs        []string
	mode        string // "" | list | confirm | busy
	cur, top    int    // 列表：光标在第几条（len(msgs) 是 (current)），一屏从第几条开始
	sel, optTop int    // 确认框：光标在第几个选项，一屏从第几个开始
}

func (r *fakeRewind) open() { r.mode, r.cur, r.top = "list", len(r.msgs), max(0, len(r.msgs)-2) }

func (r *fakeRewind) esc() {
	switch r.mode {
	case "confirm":
		r.mode = "list"
	case "list":
		r.mode = ""
	}
}

func (r *fakeRewind) options() []string {
	if strings.HasPrefix(r.msgs[r.cur], "edit") {
		return []string{"Restore code and conversation", "Restore conversation", "Restore code", "Summarize from here", "Summarize up to here", "Never mind"}
	}
	return []string{"Restore conversation", "Summarize from here", "Summarize up to here", "Never mind"}
}

func (r *fakeRewind) move(d int) {
	switch r.mode {
	case "list":
		r.cur = min(max(r.cur+d, 0), len(r.msgs))
		r.top = min(r.top, r.cur)
		r.top = max(r.top, r.cur-2)
	case "confirm":
		r.sel = min(max(r.sel+d, 0), len(r.options())-1)
		r.optTop = min(r.optTop, r.sel)
		r.optTop = max(r.optTop, r.sel-4)
	}
}

// key：列表、确认框里按了一个键（回车、数字）。恢复了对话的话返回退回输入框的字
func (r *fakeRewind) key(c byte, draw func()) (string, bool) {
	switch {
	case r.mode == "list" && c == '\r':
		if r.cur < len(r.msgs) {
			r.mode, r.sel, r.optTop = "confirm", 0, 0
		}
	case r.mode == "confirm" && c == '\r':
		return r.choose(r.sel, draw)
	case r.mode == "confirm" && c >= '1' && c <= '9' && int(c-'1') < len(r.options()):
		return r.choose(int(c-'1'), draw)
	}
	return "", false
}

func (r *fakeRewind) choose(i int, draw func()) (string, bool) {
	opt := r.options()[i]
	kind := rewindKind(opt)
	if kind == "cancel" {
		r.mode = ""
		return "", false
	}
	f, _ := os.OpenFile(r.out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	fmt.Fprintf(f, "rewind %s %d\n", kind, r.cur)
	f.Close()
	if strings.HasPrefix(kind, "summarize") {
		r.mode = "busy"
		draw()
		time.Sleep(600 * time.Millisecond)
	}
	r.mode = ""
	if !restoresConversation(kind) {
		return "", false
	}
	text := r.msgs[r.cur]
	r.msgs = r.msgs[:r.cur]
	return text, true
}

func (r *fakeRewind) shown(m string) string {
	first, _, multi := strings.Cut(m, "\n")
	if len([]rune(first)) > 50 {
		return string([]rune(first)[:50]) + "…"
	}
	if multi {
		return first + "…"
	}
	return first
}

// quote：确认框里引的全文，按 40 格折行，最多四行，不加「…」
func (r *fakeRewind) quote(m string) []string {
	var out []string
	for _, l := range strings.Split(m, "\n") {
		rs := []rune(l)
		for len(rs) > 40 {
			out, rs = append(out, string(rs[:40])), rs[40:]
		}
		out = append(out, string(rs))
	}
	return out[:min(len(out), 4)]
}

func (r *fakeRewind) draw() string {
	var b strings.Builder
	b.WriteString("▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔\n   Rewind\n")
	if r.mode == "list" {
		b.WriteString("   Restore the code and/or conversation to the point before…\n")
		if r.top > 0 {
			fmt.Fprintf(&b, "     ↑ %d more\n", r.top)
		}
		end := min(r.top+3, len(r.msgs)+1)
		for i := r.top; i < end; i++ {
			mark := "  "
			if i == r.cur {
				mark = "❯ "
			}
			if i == len(r.msgs) {
				fmt.Fprintf(&b, "   %s(current)\n", mark)
				continue
			}
			changes := "No code changes"
			if strings.HasPrefix(r.msgs[i], "edit") {
				changes = "a.txt +1 -1"
			}
			fmt.Fprintf(&b, "   %s%s\n     %s\n", mark, r.shown(r.msgs[i]), changes)
		}
		if end <= len(r.msgs) {
			fmt.Fprintf(&b, "     ↓ %d more\n", len(r.msgs)+1-end)
		}
		b.WriteString("   Enter to continue · Esc to cancel\n")
		return b.String()
	}
	b.WriteString("   Confirm you want to restore to the point before you sent this message:\n")
	for _, l := range r.quote(r.msgs[r.cur]) {
		fmt.Fprintf(&b, "   │ %s\n", l)
	}
	b.WriteString("   │ (5s ago)\n")
	if r.mode == "busy" {
		b.WriteString("   ✳  Summarizing…\n")
		return b.String()
	}
	opts := r.options()
	switch rewindKind(opts[r.sel]) {
	case "both", "code":
		b.WriteString("   The conversation will be forked.\n   The code will be restored +1 -1 in a.txt.\n")
	default:
		b.WriteString("   The conversation will be forked.\n   The code will be unchanged.\n")
	}
	end := min(r.optTop+5, len(opts))
	for i := r.optTop; i < end; i++ {
		mark := "  "
		switch {
		case i == r.sel:
			mark = "❯ "
		case i == r.optTop && i > 0:
			mark = "↑ "
		case i == end-1 && end < len(opts):
			mark = "↓ "
		}
		label := opts[i]
		if i == r.sel && strings.HasPrefix(label, "Summarize") {
			label += ": add context (optional)"
		}
		fmt.Fprintf(&b, "   %s%d. %s\n", mark, i+1, label)
	}
	b.WriteString("   ⚠ Rewinding does not affect files edited manually or via bash.\n")
	return b.String()
}

func startFakeTUI(t *testing.T, name string) (*Server, string) {
	t.Helper()
	return startFakeTUIEnv(t, name, "")
}

// startFakeTUIEnv：env 是给假 TUI 的额外环境变量（K=V，空格隔开）
func startFakeTUIEnv(t *testing.T, name, env string) (*Server, string) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	tmuxTmp(t)
	s := &Server{cfg: &Config{TmuxBin: "tmux"}, status: newStatusStore(t.TempDir())}
	s.chats = newChatHub(s)
	out := filepath.Join(t.TempDir(), "got")
	exe, err := os.Executable()
	must(t, err)
	script := "stty raw -echo; " + env + " RC_FAKE_TUI=" + shq(out) + " exec " + shq(exe)
	if b, err := s.tmux("new-session", "-d", "-s", name, "-x", "80", "-y", "20", "sh -c "+shq(script)).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	t.Cleanup(func() { s.tmux("kill-server").Run() })
	must(t, s.waitReady(name, 5*time.Second))
	return s, out
}

// 刚发出去就点中断：TUI 把那条退回了输入框。不清掉的话下一条（/clear）粘贴进去接在它后面，
// 一回车发出去的是「上一条消息/clear」
func TestInterruptClearsRestored(t *testing.T) {
	s, out := startFakeTUI(t, "rc-int")
	must(t, s.chats.submit("rc-int", "上一条消息"))
	interruptT(t, s, "rc-int")
	must(t, s.chats.submit("rc-int", "/clear"))
	deadline := time.Now().Add(3 * time.Second)
	for {
		b, _ := os.ReadFile(out)
		if string(b) == "上一条消息\n/clear\n" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("TUI 收到的: %q", b)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// 紧接着又点了一次中断（这时输入框空着）：不能弄出回退列表（没了输入框，下一条就发不进去）
	interruptT(t, s, "rc-int")
	time.Sleep(300 * time.Millisecond)
	if pane, _ := s.capturePane("rc-int"); !inputReady(pane) {
		t.Fatalf("连着中断两次以后没有输入框了:\n%s", pane)
	}
}

// 中断之前输入框里就有字（有人在终端里打了一半）：不是退回来的，不动它。
// 连着点两次中断也不能动：两下 Esc 挨着按，TUI 当成连按，把字清了
func TestInterruptKeepsTyped(t *testing.T) {
	s, _ := startFakeTUI(t, "rc-typed")
	must(t, s.paste("rc-typed", "终端里打了一半"))
	time.Sleep(200 * time.Millisecond)
	interruptT(t, s, "rc-typed")
	interruptT(t, s, "rc-typed")
	time.Sleep(300 * time.Millisecond)
	styled, _, err := s.captureStyled("rc-typed")
	must(t, err)
	if got := promptText(styled); got != "终端里打了一半" {
		t.Fatalf("输入框里: %q", got)
	}
}

// waitOut：等假 TUI 收到的正好是 want
func waitOut(t *testing.T, out, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		b, _ := os.ReadFile(out)
		if string(b) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("TUI 收到的: %q，要的是 %q", b, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 排着队时输入框里那句提示（光标反白压在第一个字上）不算打了字：
// 当成有字的话每排一条都要等两秒、多按一次回车，最后还报「回车没被收下」
func TestQueuedSubmit(t *testing.T) {
	s, out := startFakeTUIEnv(t, "rc-q", "RC_FAKE_QUEUE=1")
	must(t, s.chats.submit("rc-q", "第一条"))
	start := time.Now()
	must(t, s.chats.submit("rc-q", "排队一"))
	must(t, s.chats.submit("rc-q", "排队二"))
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("排两条用了 %v", d)
	}
	styled, plain, err := s.captureStyled("rc-q")
	must(t, err)
	if got := promptText(styled); got != "" || !sendNowHintRe.MatchString(plain) {
		t.Fatalf("输入框 %q，屏幕:\n%s", got, plain)
	}
	if got := promptSuggestion(styled); got != "" {
		t.Fatalf("排队的提示当成了建议: %q", got)
	}
	waitOut(t, out, "第一条\n")
}

// 排着队时点中断：和 TUI 一样，这一轮打断，排着的马上一起发出去，Claude 接着干活（状态不改成空闲）
func TestInterruptSendsQueued(t *testing.T) {
	s, out := startFakeTUIEnv(t, "rc-iq", "RC_FAKE_QUEUE=1")
	must(t, s.chats.submit("rc-iq", "第一条"))
	must(t, s.chats.submit("rc-iq", "排队一"))
	must(t, s.chats.submit("rc-iq", "排队二"))
	s.status.update("rc-iq", true, func(a *agentState) { a.Status = "running" })
	interruptT(t, s, "rc-iq")
	waitOut(t, out, "第一条\n[interrupted]\n排队一\n排队二\n")
	if a, _ := s.status.get("rc-iq"); a.Status != "running" {
		t.Fatalf("状态: %s", a.Status)
	}
	styled, plain, err := s.captureStyled("rc-iq")
	must(t, err)
	if !inputReady(plain) || promptText(styled) != "" {
		t.Fatalf("输入框:\n%s", plain)
	}
}

// 立即发送：输入框空着就是把排着的送过去；带着字就是先排进队再一起送；闲着的时候和回车一样
func TestSendNow(t *testing.T) {
	s, out := startFakeTUIEnv(t, "rc-now", "RC_FAKE_QUEUE=1")
	must(t, s.chats.sendNow("rc-now")) // 闲着、没排着：什么都不做
	must(t, s.chats.send("rc-now", "第一条", nil, true))
	must(t, s.chats.submit("rc-now", "排队一"))
	must(t, s.chats.sendNow("rc-now"))
	waitOut(t, out, "第一条\n[sendnow]\n排队一\n")
	must(t, s.chats.submit("rc-now", "排队二"))
	must(t, s.chats.send("rc-now", "现在就要", nil, true))
	waitOut(t, out, "第一条\n[sendnow]\n排队一\n[sendnow]\n排队二\n现在就要\n")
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
	if out := run(`{"model":{"id":"claude-opus-5-5[1m]","display_name":"Opus 5.5 (1M context)"},"effort":{"level":"xhigh"},"context_window":{"context_window_size":1000000,"used_percentage":12.5,"current_usage":{"input_tokens":1000,"cache_creation_input_tokens":4000,"cache_read_input_tokens":120000}}}`); out != "USER-SL" {
		t.Fatalf("用户的状态栏输出: %q", out)
	}
	a, _ := s.status.get("cc-sl")
	if a.Model != "claude-opus-5-5[1m]" || a.Effort != "xhigh" || a.EffortAt == 0 || a.Window != 1_000_000 || a.CtxUsed != 125_000 || a.CtxPct == nil || *a.CtxPct != 12.5 {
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
	// 压缩摘要写入后清掉压缩前高占用；状态栏若有更新的实时上下文则立刻显示
	compactPath := filepath.Join(t.TempDir(), "c.jsonl")
	os.WriteFile(compactPath, []byte(
		line("claude-opus-5-5", 180_000)+
			`{"type":"user","isCompactSummary":true,"timestamp":"2026-09-27T07:05:00Z","message":{"role":"user","content":"summary"}}`+"\n",
	), 0o600)
	cr := &room{}
	cr.syncLocked(compactPath)
	if cr.usage != nil {
		t.Fatalf("压缩摘要后应清掉压缩前 usage: %+v", cr.usage)
	}
	if u := h.contextLocked(cr, agentState{Agent: agentClaude, Window: 200_000, CtxUsed: 16_000, CtxAt: cr.usageAt + 1000}, ChatInfo{ResolvedModel: "claude-opus-5-5"}); u == nil || u.TotalTokens != 16_000 || u.MaxTokens != 200_000 {
		t.Fatalf("压缩后应采用状态栏更新的上下文: %+v", u)
	}
	// settings.json 里的自动压缩阈值配置（CLAUDE_AUTOCOMPACT_PCT_OVERRIDE）
	cdir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(cdir, "settings.json"), []byte(`{"autoCompactEnabled":true,"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"75"}}`), 0o600))
	h2 := newChatHub(&Server{cfg: &Config{ClaudeDir: cdir}})
	if u := h2.contextLocked(&room{usage: &ContextUsage{TotalTokens: 100_000}}, agentState{Agent: agentClaude, Window: 200_000}, ChatInfo{}); u == nil || !u.IsAutoCompactEnabled || u.AutoCompactThreshold != 150_000 {
		t.Fatalf("自动压缩阈值: %+v", u)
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
	if !agents["b2"].done || agents["b3"] == nil || !agents["b3"].done {
		// 前台的先记下来、但不算在跑：claude 等不动了会把它挪到后台，那时候才认得出是哪条
		t.Fatal("没真跑起来的算完；前台命令记下来但不算在跑")
	}
	rm := &room{agents: agents, shells: 1}
	if got := rm.runningTasksLocked(); len(got) != 1 || got[0].ToolUseID != "b1" {
		t.Fatalf("在跑: %+v", got)
	}
	// shells 和 monitors 分开对账：1 条已拿到 taskId 的常驻 shell + 1 个未确认的临时 shell + 1 个 monitor，
	// 当状态栏说 1 shell · 1 monitor 时，必须保留已确认的常驻 shell 和 monitor，不会互相误裁
	agents["m1"] = &Subagent{Kind: "shell", Type: "monitor", ToolUseID: "m1", AgentID: "mon_1", Background: true, StartedAt: 100}
	agents["b_unconfirmed"] = &Subagent{Kind: "shell", ToolUseID: "b_unconfirmed", Background: true, StartedAt: 999}
	rmSplit := &room{agents: agents, shells: 1, monitors: 1, hasMonitors: true}
	gotSplit := rmSplit.runningTasksLocked()
	if len(gotSplit) != 2 || gotSplit[0].ToolUseID != "m1" || gotSplit[1].ToolUseID != "b1" {
		t.Fatalf("shells/monitors 分开对账应保留已确认任务: %+v", gotSplit)
	}
	delete(agents, "m1")
	delete(agents, "b_unconfirmed")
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

// 归档对话：关掉 tmux 会话，会话记录标成已归档（项目的「已归档」里能找到、能取消），回给页面撤销用的项目和会话
func TestArchiveChat(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	tmuxTmp(t) // 自己的 tmux server，不碰机器上在跑的
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	root := t.TempDir()
	proj := filepath.Join(root, "app")
	must(t, os.MkdirAll(proj, 0o755))
	s := newServer(&Config{Root: root, Projects: []string{"app"}, ClaudeDir: t.TempDir(), TmuxBin: "tmux", Password: "x"})
	defer s.tmux("kill-server").Run()
	const sid = "11111111-2222-4333-8444-666666666666"
	start := func(name, session string) {
		t.Helper()
		if out, err := s.tmux("new-session", "-d", "-s", name, "-c", proj, "sleep 300").CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		s.status.update(name, true, func(a *agentState) { a.Agent, a.SessionID, a.Cwd = agentClaude, session, proj })
	}
	archive := func(name string) (int, map[string]string) {
		r := httptest.NewRequest("DELETE", "/api/chats/"+name+"?archive=1", nil)
		r.SetPathValue("id", name)
		w := httptest.NewRecorder()
		s.handleCloseChat(w, r)
		var resp struct{ Archived map[string]string }
		json.Unmarshal(w.Body.Bytes(), &resp)
		return w.Code, resp.Archived
	}

	start("cc-a", sid)
	code, got := archive("cc-a")
	if code != 200 || s.tmuxHas("cc-a") {
		t.Fatalf("归档对话: %d，tmux 还在=%v", code, s.tmuxHas("cc-a"))
	}
	if !s.archive.has(sid) {
		t.Error("会话记录没标成已归档")
	}
	if got["project"] != "app" || got["agent"] != agentClaude || got["id"] != sid {
		t.Errorf("撤销用的信息: %v", got)
	}
	if code, _ := archive("cc-a"); code != 404 {
		t.Errorf("已经没了的对话: %d", code)
	}

	// 还没说过话（没有会话 ID）：结束就行，不记归档
	start("cc-b", "")
	if code, got := archive("cc-b"); code != 200 || got != nil || s.tmuxHas("cc-b") {
		t.Errorf("没说过话的: %d %v", code, got)
	}
}

// 从来没有过会话的项目：回 []，不回 null（页面拿它 .slice）
func TestSessionsEmptyProject(t *testing.T) {
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	root := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(root, "app"), 0o755))
	s := newServer(&Config{Root: root, Projects: []string{"app"}, ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), Password: "x"})
	w := httptest.NewRecorder()
	s.handleSessions(w, httptest.NewRequest("GET", "/api/sessions?project=app", nil))
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
