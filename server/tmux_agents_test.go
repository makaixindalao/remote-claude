package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func jsonLines(s string) [][]byte {
	var out [][]byte
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		out = append(out, []byte(l))
	}
	return out
}

// 记录的样子是真 codex 0.156 / 0.160 上抓的（删掉了用不到的字段）
func TestParseCodexLive(t *testing.T) {
	const head = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"t1","model_context_window":258400}}
{"type":"turn_context","payload":{"turn_id":"t1","model":"gpt-6-astra","effort":"high","approval_policy":"never"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"运行 sleep 12 然后回复 done"}]}}
{"type":"response_item","payload":{"type":"reasoning","summary":[]}}`
	const call = `
{"type":"response_item","payload":{"type":"custom_tool_call","status":"completed","call_id":"c1","name":"exec","input":"text(await tools.exec_command({cmd:\"sleep 12\\necho \\\"hi\\\"\",yield_time_ms:1000,max_output_tokens:100}));\n"}}`
	const wait = `
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c1","output":[{"type":"input_text","text":"still running"}]}}
{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":232560},"model_context_window":258400},"rate_limits":{"primary":{"used_percent":8.0,"window_minutes":300,"resets_at":1791698242},"secondary":{"used_percent":93.5,"window_minutes":10080,"resets_at":1791700000},"rate_limit_reached_type":null}}}
{"type":"response_item","payload":{"type":"custom_tool_call","status":"completed","call_id":"c2","name":"exec","input":"text(await tools.write_stdin({session_id:20157,chars:\"\",yield_time_ms:20000}));\n"}}`
	const done = `
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c2","output":[]}}
{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"done"}]}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t1","last_agent_message":"done"}}`

	// 刚开始：在想
	l := parseCodexLive(jsonLines(head), false)
	if _, doing := l.doing(); !l.open || doing != "思考中" || l.model != "gpt-6-astra" || l.effort != "high" {
		t.Fatalf("%+v", l)
	}
	// 命令发出去了还没回来
	l = parseCodexLive(jsonLines(head+call), false)
	if act, doing := l.doing(); !l.open || act != "tool:sleep 12 echo \"hi\"" || doing != "运行 sleep 12 echo \"hi\"" {
		t.Fatalf("%q %q %+v", act, doing, l)
	}
	// 没跑完，接着等它：还是说在跑那条命令；限额同时保留两档（5h / 7d），live.limit 报用得多的那档
	l = parseCodexLive(jsonLines(head+call+wait), false)
	if _, doing := l.doing(); doing != "运行 sleep 12 echo \"hi\"" || l.ctxUsed != 232560 || l.ctxMax != 258400 || l.limit != 93.5 || l.limitResets != 1791700000000 {
		t.Fatalf("%q %+v", doing, l)
	}
	if len(l.limits) != 2 || l.limits[0].WindowMinutes != 300 || l.limits[0].Pct != 8 || l.limits[1].WindowMinutes != 10080 || l.limits[1].Pct != 93.5 {
		t.Fatalf("双档限额: %+v", l.limits)
	}
	// 做完了
	l = parseCodexLive(jsonLines(head+call+wait+done), false)
	if l.open || l.lastMsg != "done" || len(l.calls) != 0 {
		t.Fatalf("%+v", l)
	}
	// 一轮太长、头不在读到的这一截里：当它还开着；读到收尾就是完了
	if l := parseCodexLive(jsonLines(strings.TrimSpace(call)), true); !l.open {
		t.Fatalf("%+v", l)
	}
	if l := parseCodexLive(jsonLines(strings.TrimSpace(done)), true); l.open {
		t.Fatalf("%+v", l)
	}
	// 打断、出错、限额用完
	l = parseCodexLive(jsonLines(head+`
{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t1","reason":"interrupted"}}`), false)
	if l.open || l.abort != "interrupted" {
		t.Fatalf("%+v", l)
	}
	l = parseCodexLive(jsonLines(head+`
{"type":"event_msg","payload":{"type":"error","message":"stream disconnected"}}
{"type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":{"primary":{"used_percent":100,"resets_at":1},"rate_limit_reached_type":"workspace_member_usage_limit_reached"}}}
{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t1","reason":"error"}}`), false)
	if l.open || l.errMsg != "stream disconnected" || l.limitReached == "" || l.limit != 100 {
		t.Fatalf("%+v", l)
	}
	// 0.166：错只记在 task_complete 上（模型满载，codex 0.166 上抓的）。一上来就失败的没跑过东西；跑过工具的记着
	const capacity = `
{"timestamp":"2026-11-05T09:46:34.672Z","type":"event_msg","payload":{"type":"task_complete","root_turn_id":"t1","turn_id":"t1","last_agent_message":null,"error":{"message":"Selected model is at capacity. Please try a different model.","codex_error_info":"server_overloaded"},"duration_ms":3640482}}`
	l = parseCodexLive(jsonLines(head+capacity), false)
	if f := l.fail; l.open || l.errMsg != "Selected model is at capacity. Please try a different model." || f == nil || f.kind != "server_overloaded" || f.worked {
		t.Fatalf("%+v %+v", l, l.fail)
	}
	if want := time.Date(2026, 11, 5, 9, 46, 34, 672e6, time.UTC).UnixMilli(); l.fail.at != want || l.turnAt != want {
		t.Fatalf("出错时刻 %d，该是 %d", l.fail.at, want)
	}
	if l = parseCodexLive(jsonLines(head+call+wait+capacity), false); l.fail == nil || !l.fail.worked {
		t.Fatalf("跑过工具: %+v", l.fail)
	}
	if l = parseCodexLive(jsonLines(head+capacity+"\n"+strings.TrimSpace(head)), false); l.fail != nil || !l.open {
		t.Fatalf("又开了一轮，上一轮的错不算了: %+v", l.fail)
	}
	if k := codexErrorKind([]byte(`{"http_connection_failed":{"http_status_code":502}}`)); k != "http_connection_failed" {
		t.Fatal(k)
	}
}

// Codex 双档限额（含 0%）、过期自动归零与上下文四舍五入
func TestProbeCodexLimitsAndExpiry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	future5h := time.Now().Add(2 * time.Hour).Unix()
	past7d := time.Now().Add(-time.Hour).Unix()
	// primary 0% 没过期，secondary 96% 已过期；ctx 199/1000 = 19.9% → 四舍五入 20%
	doc := `{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":199},"model_context_window":1000},"rate_limits":{"primary":{"used_percent":0.0,"window_minutes":300,"resets_at":` + itoa(future5h) + `},"secondary":{"used_percent":96.0,"window_minutes":10080,"resets_at":` + itoa(past7d) + `},"rate_limit_reached_type":null}}}` + "\n"
	must(t, os.WriteFile(path, []byte(doc), 0o600))
	s := &Server{cfg: &Config{CodexDir: dir}}
	p := s.probeCodexFile(codexFile{id: "s1", path: path, cwd: dir}, 1, &TmuxSession{Name: "cx-test"})
	if p.Health.Context != 20 {
		t.Fatalf("上下文四舍五入: %+v", p.Health)
	}
	if len(p.Health.Limits) != 2 || p.Health.Limits[0].Pct != 0 || p.Health.Limits[0].ResetsAt != future5h*1000 || p.Health.Limits[1].Pct != 0 || p.Health.Limits[1].ResetsAt != 0 {
		t.Fatalf("双档限额与过期归零: %+v", p.Health.Limits)
	}
	if p.Health.Limit != 0 || p.Health.Level != "ok" {
		t.Fatalf("过期的高占用不应触发告警: %+v", p.Health)
	}
}

func TestCodexCallDesc(t *testing.T) {
	last := ""
	for _, c := range []struct{ name, args, input, want string }{
		{"exec", ``, `"text(await tools.exec_command({cmd:\"cargo test -p core\",yield_time_ms:1000}));"`, "运行 cargo test -p core"},
		{"exec", ``, `"text(await tools.write_stdin({session_id:1,chars:\"\"}));"`, "运行 cargo test -p core"},
		{"exec", ``, `"text(await tools.view_image({path:\"a.png\"}));"`, "调用 view_image"},
		{"apply_patch", ``, `"*** Begin Patch\n*** Update File: server/chat.go\n@@\n"`, "改 chat.go"},
		{"shell", `"{\"command\":[\"bash\",\"-lc\",\"go build ./...\"]}"`, ``, "运行 go build ./..."},
		{"sleep", `"{\"duration_ms\":30000}"`, ``, "等 30 秒"},
		{"update_plan", `"{}"`, ``, "更新计划"},
		{"spawn_agent", `"{}"`, ``, "调用 spawn_agent"},
	} {
		if got := codexCallDesc(c.name, []byte(c.args), []byte(c.input), &last); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCodexChoice(t *testing.T) {
	pane := "  Would you like to run the following command?\n\n    $ rm -rf build\n\n› 1. Yes, proceed (y)\n  2. Yes, and don't ask again\n  3. No (esc)\n"
	if got := codexChoice(pane); got != "$ rm -rf build" {
		t.Errorf("%q", got)
	}
	if got := codexChoice("• Working (6s • esc to interrupt)\n› Ask Codex to do anything\n"); got != "" {
		t.Errorf("输入框不是选择列表: %q", got)
	}
}

// events.jsonl 的样子是真 grok 1.0.41 上抓的
func TestParseGrokLive(t *testing.T) {
	const start = `{"ts":"2026-10-05T04:07:40.410Z","type":"turn_started","turn_number":0,"model_id":"grok-4.7"}
{"ts":"2026-10-05T04:07:40.525Z","type":"phase_changed","phase":"waiting_for_model"}
{"ts":"2026-10-05T04:07:43.424Z","type":"phase_changed","phase":"streaming_reasoning"}
{"ts":"2026-10-05T04:07:49.164Z","type":"phase_changed","phase":"streaming_text"}`
	const tool = `
{"ts":"2026-10-05T04:07:49.787Z","type":"phase_changed","phase":"tool_execution"}
{"ts":"2026-10-05T04:07:49.787Z","type":"tool_started","tool_name":"run_terminal_command"}
{"ts":"2026-10-05T04:07:49.794Z","type":"phase_changed","phase":"permission_prompt"}
{"ts":"2026-10-05T04:07:49.794Z","type":"permission_requested","tool_name":"run_terminal_command"}`
	const allowed = `
{"ts":"2026-10-05T04:07:49.802Z","type":"permission_resolved","tool_name":"run_terminal_command","decision":"allow","wait_ms":8}
{"ts":"2026-10-05T04:07:49.802Z","type":"phase_changed","phase":"tool_execution"}`
	const end = `
{"ts":"2026-10-05T04:07:57.829Z","type":"tool_completed","tool_name":"run_terminal_command","outcome":"success"}
{"ts":"2026-10-05T04:07:58.957Z","type":"phase_changed","phase":"streaming_text"}
{"ts":"2026-10-05T04:07:59.040Z","type":"turn_ended","outcome":"completed"}`

	l := parseGrokLive(jsonLines(start), false)
	if !l.open || l.phase != "streaming_text" || l.asking != "" {
		t.Fatalf("%+v", l)
	}
	l = parseGrokLive(jsonLines(start+tool), false)
	if !l.open || l.asking != "run_terminal_command" || l.phase != "permission_prompt" {
		t.Fatalf("等批准: %+v", l)
	}
	l = parseGrokLive(jsonLines(start+tool+allowed), false)
	if !l.open || l.asking != "" || l.phase != "tool_execution" || len(l.tools) != 1 || l.tools[0] != "run_terminal_command" {
		t.Fatalf("在跑工具: %+v", l)
	}
	l = parseGrokLive(jsonLines(start+tool+allowed+end), false)
	if l.open || l.outcome != "completed" || len(l.tools) != 0 {
		t.Fatalf("做完: %+v", l)
	}
	if l := parseGrokLive(jsonLines(strings.TrimSpace(allowed)), true); !l.open {
		t.Fatalf("头不在这一截里: %+v", l)
	}
}

func TestGrokToolTitle(t *testing.T) {
	dir := t.TempDir()
	write := func(lines ...string) {
		must(t, os.WriteFile(filepath.Join(dir, "updates.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	}
	const done0 = `{"timestamp":1,"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"c0","status":"completed"}}}`
	const call0 = `{"timestamp":1,"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"c0","title":"write","rawInput":{"file_path":"/w/app/b.txt","content":"hello"}}}}`
	const call1 = `{"timestamp":1,"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"c1","title":"run_terminal_command","rawInput":{"command":"sleep 12","description":"wait"}}}}`
	const call2 = `{"timestamp":1,"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"c2","title":"web_search","rawInput":{"query":"tmux copy mode"}}}}`
	write(call0)
	if got := grokToolTitle(dir); got != "write b.txt" {
		t.Errorf("%q", got)
	}
	write(call0, call1, done0)
	if got := grokToolTitle(dir); got != "运行 sleep 12" {
		t.Errorf("%q", got)
	}
	write(call0, done0, call2)
	if got := grokToolTitle(dir); got != "web_search" {
		t.Errorf("%q", got)
	}
	// 命令转到后台了，grok 用另一个工具等它：还是说在跑那条命令
	const done1 = `{"timestamp":1,"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed"}}}`
	const wait = `{"timestamp":1,"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"c3","title":"get_command_or_subagent_output","rawInput":{"task_id":"t1"}}}}`
	write(call1, done1, wait)
	if got := grokToolTitle(dir); got != "运行 sleep 12" {
		t.Errorf("%q", got)
	}
	write(call0, done0)
	if got := grokToolTitle(dir); got != "" {
		t.Errorf("都完了: %q", got)
	}
}

// codex / grok 扫出来的也记状态、发通知；codex 能当网页对话用，grok 不能
func TestScannedOtherAgents(t *testing.T) {
	st := newStatusStore(t.TempDir())
	var notices []Notice
	st.onNotice = func(n Notice) { notices = append(notices, n) }
	c := scanInfo{Agent: agentCodex, Pid: 5, SessionID: "s1", Cwd: "/w/app", Status: "busy", Activity: "tool:exec"}
	st.scanned("cx-app", c, "修登录")
	a, _ := st.get("cx-app")
	if a.Agent != agentCodex || a.Status != "running" || a.Activity != "tool:exec" || a.Title != "修登录" {
		t.Fatalf("%+v", a)
	}
	if _, ok := st.chat("cx-app"); !ok {
		t.Error("codex 是网页对话")
	}
	if run := st.bySession()["s1"]; run.Tmux != "cx-app" {
		t.Errorf("会话列表里要能标出正在跑的: %+v", run)
	}
	c.Status, c.Detail = "idle", "改好了"
	st.scanned("cx-app", c, "修登录页的样式") // 标题是 codex 自己起的，会变
	if a, _ := st.get("cx-app"); a.Status != "done" || a.Detail != "改好了" || a.Title != "修登录页的样式" || len(notices) != 1 || notices[0].Title != "Codex 做完了" {
		t.Fatalf("%+v %+v", a, notices)
	}
	c.Status, c.Detail = "error", "stream disconnected"
	st.scanned("cx-app", c, "")
	if a, _ := st.get("cx-app"); a.Status != "error" || len(notices) != 2 || notices[1].Kind != "error" || notices[1].Title != "Codex 出错了" {
		t.Fatalf("%+v %+v", a, notices)
	}
	st.scanned("cx-app", c, "") // 还是那个错：不重复通知
	c.Status, c.Detail = "waiting", "在终端里等你批准 write"
	c.Agent = agentGrok // 窗格里换成了 grok：当新认出来的，不通知
	st.scanned("cx-app", c, "")
	if a, _ := st.get("cx-app"); a.Agent != agentGrok || a.Status != "waiting" || len(notices) != 2 {
		t.Fatalf("%+v %+v", a, notices)
	}
	if _, ok := st.chat("cx-app"); ok {
		t.Error("grok 不该算网页对话")
	}
}

func TestHealthNotes(t *testing.T) {
	p := agentProbe{Health: &AgentHealth{Level: "ok", Context: 91}}
	p.Status = "busy"
	tm := &TmuxSession{Output: time.Now().Add(-5 * time.Minute).UnixMilli()}
	p.finish(tm)
	if p.Health.Level != "warn" || len(p.Health.Notes) != 2 {
		t.Fatalf("%+v", p.Health)
	}
	p = agentProbe{Health: &AgentHealth{Level: "ok", Context: 20}}
	p.Status, p.Detail = "error", "上一轮没跑完：failed"
	p.Health.note("warn", "账号限额已经用了 95%")
	p.finish(&TmuxSession{})
	if p.Health.Level != "error" || len(p.Health.Notes) != 2 {
		t.Fatalf("%+v", p.Health)
	}
	p = agentProbe{Health: &AgentHealth{Level: "ok", Context: 20}}
	p.Status = "idle"
	p.finish(&TmuxSession{Output: time.Now().Add(-time.Hour).UnixMilli()})
	if p.Health.Level != "ok" || len(p.Health.Notes) != 0 {
		t.Fatalf("闲着没动静不算毛病: %+v", p.Health)
	}
}

// 窗格里的 codex 进程对应哪份会话文件：resume <ID> 直接对上；否则找同目录下、这个进程起来以后动过的、TUI 开的那份
func TestCodexFileOf(t *testing.T) {
	if procStartMs(os.Getpid()) == 0 {
		t.Skip("读不了 /proc")
	}
	codexDir, cwd := t.TempDir(), t.TempDir()
	day := filepath.Join(codexDir, "sessions", "2026", "10", "05")
	must(t, os.MkdirAll(day, 0o755))
	rollout := func(id, originator, dir string, mtime time.Time) string {
		path := filepath.Join(day, "rollout-2026-10-05T04-06-18-"+id+".jsonl")
		must(t, os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"`+id+`","cwd":"`+dir+`","originator":"`+originator+`","source":"vscode"}}`+"\n"), 0o600))
		must(t, os.Chtimes(path, mtime, mtime))
		return path
	}
	const tui, execID, old, other = "01a10a3d-b41d-72f1-992b-1bd7208a6e82", "01a10a3d-b41d-72f1-992b-000000000002", "01a10a3d-b41d-72f1-992b-000000000003", "01a10a3d-b41d-72f1-992b-000000000004"
	rollout(old, "codex-tui", cwd, time.Now().Add(-time.Hour)) // 这个进程起来之前的
	rollout(execID, "codex_exec", cwd, time.Now().Add(time.Second))
	rollout(other, "codex-tui", t.TempDir(), time.Now().Add(time.Second)) // 别的目录
	want := rollout(tui, "codex-tui", cwd, time.Now().Add(time.Second))
	s := &Server{cfg: &Config{CodexDir: codexDir}}

	start := func(args ...string) int {
		cmd := exec.Command("sh", args...)
		cmd.Dir = cwd
		must(t, cmd.Start())
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		return cmd.Process.Pid
	}
	pid := start("-c", "sleep 30")
	claimed := map[string]bool{}
	if f, ok := s.codexFileOf(codexPane{pid: pid}, claimed); !ok || f.path != want || f.id != tui {
		t.Fatalf("%+v %v", f, ok)
	}
	// 被别的窗格占了（这一遍里先认走的、别的窗格一直认着的）：不重复对上
	claimed[want] = true
	if f, ok := s.codexFileOf(codexPane{pid: pid}, claimed); ok {
		t.Fatalf("不该再对上: %+v", f)
	}
	if f, ok := s.codexFileOf(codexPane{pid: pid, held: map[string]bool{tui: true}}, map[string]bool{}); ok {
		t.Fatalf("别的窗格认着的不该抢: %+v", f)
	}
	// 命令行上有 resume <ID>：直接按它（哪怕文件很久没动过）
	pid = start("-c", "sleep 30; true", "codex", "resume", old) // 后面跟个 true，sh 才不会直接 exec 成 sleep
	for i := 0; i < 50 && len(procArgs(pid)) < 6; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if f, ok := s.codexFileOf(codexPane{pid: pid}, map[string]bool{}); !ok || f.id != old {
		t.Fatalf("%+v %v", f, ok)
	}
}

// 同一个目录里开着几个 codex：靠终端标题上的线程名、上一遍认的、线程是谁起来以后建的，各认各的；
// 在 TUI 里 /new 了跟得过去，标题短一下不会把认好的丢了
func TestCodexFileOfSeveral(t *testing.T) {
	if procStartMs(os.Getpid()) == 0 {
		t.Skip("读不了 /proc")
	}
	codexDir, cwd := t.TempDir(), t.TempDir()
	day := filepath.Join(codexDir, "sessions", "2026", "10", "10")
	must(t, os.MkdirAll(day, 0o755))
	s := &Server{cfg: &Config{CodexDir: codexDir}}
	cmd := exec.Command("sh", "-c", "sleep 30")
	cmd.Dir = cwd
	must(t, cmd.Start())
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	now := time.Now()
	rollout := func(id string, created time.Time, name string) {
		meta := `{"type":"session_meta","payload":{"id":"` + id + `","cwd":"` + cwd + `","originator":"codex-tui","timestamp":"` + created.UTC().Format(time.RFC3339Nano) + `"}}`
		must(t, os.WriteFile(filepath.Join(day, "rollout-2026-10-10T20-09-55-"+id+".jsonl"), []byte(meta+"\n"), 0o600))
		if name != "" {
			f, err := os.OpenFile(filepath.Join(codexDir, "session_index.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			must(t, err)
			f.WriteString(`{"id":"` + id + `","thread_name":"` + name + `"}` + "\n")
			f.Close()
		}
		s.codex.at = time.Time{} // 索引两秒才重扫一次，测试里等不起
	}
	const idA, idB, idC, idOld = "01a128f0-3e12-7e91-a4e9-00000000000a", "01a128f0-3e12-7e91-a4e9-00000000000b", "01a128f0-3e12-7e91-a4e9-00000000000c", "01a128f0-3e12-7e91-a4e9-00000000000d"
	rollout(idOld, now.Add(-time.Hour), "修登录") // 以前的会话，碰巧同名（这个进程起来之前建的）
	rollout(idA, now.Add(time.Second), "修登录")  // 这个窗格的线程，起了名
	rollout(idB, now.Add(3*time.Second), "")   // 另一个窗格刚开的，还没起名
	dir := filepath.Base(cwd)
	got := func(c codexPane) string {
		t.Helper()
		c.pid = pid
		f, _ := s.codexFileOf(c, map[string]bool{})
		return f.id
	}
	// 标题上的名字对得上两份：上一遍认的那份优先；没有上一遍就要最近动过的
	if id := got(codexPane{title: "⠙ 修登录 | " + dir, prev: idA}); id != idA {
		t.Errorf("按标题上的名字 + 上一遍认的: %s", id)
	}
	must(t, os.Chtimes(filepath.Join(day, "rollout-2026-10-10T20-09-55-"+idOld+".jsonl"), now.Add(-time.Hour), now.Add(-time.Hour)))
	s.codex.at = time.Time{}
	if id := got(codexPane{title: "[ ! ] Action Required | 修登录 | " + dir}); id != idA {
		t.Errorf("同名的要最近动过的: %s", id)
	}
	// 标题只剩目录名（新线程还没起名）、没有上一遍：认没起名的；它被别的窗格认着就没得认
	if id := got(codexPane{title: dir}); id != idB {
		t.Errorf("没起名的新线程: %s", id)
	}
	held := map[string]bool{idB: true}
	if id := got(codexPane{title: dir, held: held}); id != "" {
		t.Errorf("别的窗格认着的不抢: %s", id)
	}
	// 上一遍认的是 A，标题短了一下（只剩目录名），没有新线程的文件：不丢
	if id := got(codexPane{title: dir, prev: idA, held: held}); id != idA {
		t.Errorf("标题短一下不该丢: %s", id)
	}
	// 在 TUI 里 /new 了：新线程（没起名）的文件有了，跟过去
	rollout(idC, now.Add(5*time.Second), "")
	if id := got(codexPane{title: dir, prev: idA, held: held}); id != idC {
		t.Errorf("/new 以后: %s", id)
	}
	// 标题被 /title 改成了别的样子：照上一遍的
	if id := got(codexPane{title: "my title", prev: idA, held: held}); id != idA {
		t.Errorf("标题认不出来: %s", id)
	}
}
