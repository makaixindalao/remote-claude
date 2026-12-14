package main

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- 造数据：最小的 protobuf 编码 ----

type pbw struct{ b []byte }

func pb() *pbw { return &pbw{} }

func (w *pbw) tag(n int, typ uint64) { w.b = binary.AppendUvarint(w.b, uint64(n)<<3|typ) }

func (w *pbw) num(n int, v uint64) *pbw {
	w.tag(n, 0)
	w.b = binary.AppendUvarint(w.b, v)
	return w
}

func (w *pbw) raw(n int, v []byte) *pbw {
	w.tag(n, 2)
	w.b = binary.AppendUvarint(w.b, uint64(len(v)))
	w.b = append(w.b, v...)
	return w
}

func (w *pbw) str(n int, s string) *pbw { return w.raw(n, []byte(s)) }
func (w *pbw) msg(n int, m *pbw) *pbw   { return w.raw(n, m.b) }
func ts(sec int64) *pbw                 { return pb().num(1, uint64(sec)) }
func stepMeta(sec int64, call *pbw) *pbw {
	m := pb().msg(pbMetaCreated, ts(sec))
	if call != nil {
		m.msg(pbMetaToolCall, call)
	}
	return m
}

func userStep(text string) *pbw {
	return pb().num(pbStepType, agyStepUser).num(pbStepStatus, agyStDone).msg(pbStepMeta, stepMeta(1795239737, nil)).
		msg(pbStepUser, pb().str(pbUserResponse, text).msg(pbUserItems, pb().str(1, text)))
}

func plannerStep(status uint64, thinking, text string) *pbw {
	p := pb()
	if text != "" {
		p.str(pbPlanResponse, text)
	}
	if thinking != "" {
		p.str(pbPlanThinking, thinking)
	}
	return pb().num(pbStepType, agyStepPlanner).num(pbStepStatus, status).msg(pbStepMeta, stepMeta(1795239740, nil)).msg(pbStepPlanner, p)
}

func toolStep(status uint64, id, name, args, result string) *pbw {
	call := pb().str(pbCallID, id).str(pbCallName, name).str(pbCallArgs, args)
	g := pb()
	if result != "" {
		g.msg(pbGenericResult, pb().str(1, result))
	}
	return pb().num(pbStepType, agyStepGeneric).num(pbStepStatus, status).msg(pbStepMeta, stepMeta(1795239741, call)).msg(pbStepGeneric, g)
}

// agyTestDB：照 agy 的表结构建一个会话库（WAL）。返回的连接一直开着：-wal 在，读的那边要照常加锁读
func agyTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(wal)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("CREATE TABLE `steps` (`idx` integer,`step_type` integer NOT NULL DEFAULT 0,`status` integer NOT NULL DEFAULT 0,`has_subtrajectory` numeric NOT NULL DEFAULT false,`metadata` blob,`error_details` blob,`permissions` blob,`task_details` blob,`render_info` blob,`step_payload` blob,`step_format` integer NOT NULL DEFAULT 0,PRIMARY KEY (`idx`))"); err != nil {
		t.Fatal(err)
	}
	return db
}

func putStep(t *testing.T, db *sql.DB, idx int, st *pbw) {
	t.Helper()
	m := pbParse(st.b)
	if _, err := db.Exec("INSERT OR REPLACE INTO steps (idx, step_type, status, step_payload) VALUES (?, ?, ?, ?)",
		idx, m.int(pbStepType), m.int(pbStepStatus), st.b); err != nil {
		t.Fatal(err)
	}
}

func blocksOf(es []Entry) []string {
	var out []string
	for _, e := range es {
		for _, b := range e.Blocks {
			s := e.Role + ":" + b.T
			switch b.T {
			case "tool_use":
				s += ":" + b.Name + ":" + string(b.Input)
			case "tool_result":
				s += ":" + b.Text
				if b.IsError {
					s += "!"
				}
			default:
				s += ":" + b.Text
			}
			out = append(out, s)
		}
	}
	return out
}

func TestPbParse(t *testing.T) {
	m := pbParse(pb().num(1, 14).str(2, "hi").msg(3, pb().str(1, "a")).msg(3, pb().str(1, "b")).num(150, 7).b)
	if m.int(1) != 14 || m.str(2) != "hi" || m.int(150) != 7 || len(m.msgs(3)) != 2 || m.msgs(3)[1].str(1) != "b" {
		t.Fatalf("解析不对：%v", m)
	}
	// 截断的、乱的不 panic，前面能读的照样读出来
	bad := pb().num(1, 3).b
	bad = append(bad, 0x12, 0x50, 'x')
	if m := pbParse(bad); m.int(1) != 3 || m.has(2) {
		t.Fatalf("截断的：%v", m)
	}
}

func TestAgyEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	db := agyTestDB(t, path)
	putStep(t, db, 0, userStep("跑一下 ls"))
	putStep(t, db, 1, plannerStep(agyStDone, "先看看目录", ""))
	putStep(t, db, 2, toolStep(agyStDone, "call_1", "run_command", `{"CommandLine":"ls -la","WaitMsBeforeAsync":5000,"toolSummary":"List files"}`,
		"Created At: 2026-11-21T17:18:41+08:00\nCompleted At: 2026-11-21T17:18:42+08:00\nCommand exited with code 0.\n\nCommand output:\na.txt\r\nb.txt"))
	putStep(t, db, 3, toolStep(agyStCanceled, "call_2", "read_file", `{"Path":"/x/y.go","StartLine":10,"EndLine":19}`, ""))
	putStep(t, db, 4, plannerStep(agyStDone, "", "目录里有 a.txt 和 b.txt"))
	es, _, err := readAgyEntries(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"user:text:跑一下 ls",
		"assistant:thinking:先看看目录",
		`assistant:tool_use:Bash:{"command":"ls -la","description":"List files"}`,
		"user:tool_result:a.txt\nb.txt",
		`assistant:tool_use:Read:{"file_path":"/x/y.go","limit":10,"offset":10}`,
		"user:tool_result:已打断!",
		"assistant:text:目录里有 a.txt 和 b.txt",
	}
	if got := blocksOf(es); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("Entry 不对：\n%s\n想要：\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// limit：只留最后几条
	if es, trunc, _ := readAgyEntries(path, 2); len(es) != 2 || !trunc {
		t.Fatalf("limit 没生效：%d %v", len(es), trunc)
	}
}

// 跟读：一步原地从 RUNNING 变成 DONE，后面又加了一步。只往后出新的，不重复
func TestAgyReaderIncremental(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	db := agyTestDB(t, path)
	putStep(t, db, 0, userStep("hi"))
	putStep(t, db, 1, toolStep(agyStRunning, "call_1", "run_command", `{"CommandLine":"sleep 5"}`, ""))
	putStep(t, db, 2, toolStep(agyStWaiting, "call_2", "run_command", `{"CommandLine":"rm -rf x"}`, ""))
	var r agyReader
	steps, err := agySteps(path, r.next)
	if err != nil {
		t.Fatal(err)
	}
	got := blocksOf(r.steps(steps))
	if len(got) != 3 || r.users != 1 || r.next != 1 {
		t.Fatalf("第一遍：%v users=%d next=%d", got, r.users, r.next)
	}
	if w, tool, doing := r.pending(); !w || tool != "Bash" || doing != "运行 rm -rf x" {
		t.Fatalf("在等批准：%v %q %q", w, tool, doing)
	}
	// 什么都没变：再读一遍不出东西
	steps, _ = agySteps(path, r.next)
	if es := r.steps(steps); len(es) != 0 {
		t.Fatalf("没变也出了：%v", blocksOf(es))
	}
	putStep(t, db, 1, toolStep(agyStDone, "call_1", "run_command", `{"CommandLine":"sleep 5"}`, "ok"))
	putStep(t, db, 2, toolStep(agyStError, "call_2", "run_command", `{"CommandLine":"rm -rf x"}`, ""))
	putStep(t, db, 3, plannerStep(agyStGenerating, "", ""))
	steps, _ = agySteps(path, r.next)
	got = blocksOf(r.steps(steps))
	if strings.Join(got, "|") != "user:tool_result:ok|user:tool_result:出错了!" || r.next != 3 {
		t.Fatalf("第二遍：%v next=%d", got, r.next)
	}
	putStep(t, db, 3, plannerStep(agyStDone, "", "好了"))
	steps, _ = agySteps(path, r.next)
	if got := blocksOf(r.steps(steps)); strings.Join(got, "|") != "assistant:text:好了" || r.next != 4 {
		t.Fatalf("第三遍：%v next=%d", got, r.next)
	}
}

func TestAgySummaries(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "ws")
	conv := filepath.Join(home, "agy", "conversations")
	if err := os.MkdirAll(conv, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(home, "agy", "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE `conversation_summaries` (`conversation_id` text,`title` text NOT NULL DEFAULT \"\",`preview` text NOT NULL DEFAULT \"\",`step_count` integer NOT NULL DEFAULT 0,`last_modified_time` datetime NOT NULL,`workspace_uris` text NOT NULL,`status` text NOT NULL DEFAULT \"\",`source` text NOT NULL DEFAULT \"\",`project_id` text NOT NULL DEFAULT \"\",`agent_name` text NOT NULL DEFAULT \"\",`parent_conversation_id` text NOT NULL DEFAULT \"\",`nesting_depth` integer NOT NULL DEFAULT 0,PRIMARY KEY (`conversation_id`))"); err != nil {
		t.Fatal(err)
	}
	rows := [][]any{
		{"aaaaaaaa-1111-2222-3333-444444444444", "修登录", "", 5, "2026-11-21 05:44:14.194923+00:00", `["file://` + root + `/app"]`, "CASCADE_RUN_STATUS_RUNNING", "", 0},
		{"bbbbbbbb-1111-2222-3333-444444444444", "", "子代理", 9, "2026-11-21 05:40:00+00:00", `["file://` + root + `/app"]`, "CASCADE_RUN_STATUS_IDLE", "aaaaaaaa-1111-2222-3333-444444444444", 1},
		{"cccccccc-1111-2222-3333-444444444444", "", "别处的", 3, "2026-11-21 05:40:00+00:00", `["file:///elsewhere"]`, "CASCADE_RUN_STATUS_IDLE", "", 0},
		{"dddddddd-1111-2222-3333-444444444444", "", "空的", 0, "2026-11-21 05:40:00+00:00", `["file://` + root + `/app"]`, "CASCADE_RUN_STATUS_IDLE", "", 0},
		{"eeeeeeee-1111-2222-3333-444444444444", "", "库没了", 2, "2026-11-21 05:40:00+00:00", `["file://` + root + `/app"]`, "CASCADE_RUN_STATUS_IDLE", "", 0},
	}
	for _, r := range rows {
		if _, err := db.Exec("INSERT INTO conversation_summaries (conversation_id, title, preview, step_count, last_modified_time, workspace_uris, status, parent_conversation_id, nesting_depth) VALUES (?,?,?,?,?,?,?,?,?)", r...); err != nil {
			t.Fatal(err)
		}
		if id := r[0].(string); !strings.HasPrefix(id, "eeee") {
			_ = os.WriteFile(filepath.Join(conv, id+".db"), []byte("x"), 0o600)
		}
	}
	s := &Server{cfg: &Config{AgyDir: filepath.Join(home, "agy"), Root: root}}
	list := s.agyAll()
	if len(list) != 1 || list[0].title != "修登录" || list[0].cwd != root+"/app" || list[0].mtime != 1795239854194 {
		t.Fatalf("列表不对：%+v", list)
	}
	if sum, ok := s.agyLookup("bbbbbbbb-1111-2222-3333-444444444444"); !ok || sum.parent == "" || sum.title != "子代理" {
		t.Fatalf("子代理也查得到：%+v %v", sum, ok)
	}
	if !agyRunning(list[0].status) {
		t.Fatal("RUNNING 算开着")
	}
}

// 窗格：1.5.14 上抓的
const agyPaneIdle = `      ▄▀▀▄        Antigravity CLI 1.5.14
     ▀▀▀▀▀▀       someone@example.com (Google AI Ultra)
────────────────────────────────────────────────────────────
> 1. Reply with exactly: pong.
  pong.
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
? for shortcuts                                                                            auto · Gemini 3.8 Flash · low
`

const agyPanePermission = `> Run the shell command ` + "`touch /tmp/demo/x.txt && ls /tmp/demo`" + `, then reply done.
● Ran (touch /tmp/demo/x.txt && ls /tmp/demo) (ctrl+o to expand)
Command
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
Requesting permission for:
   touch /tmp/demo/x.txt && ls /tmp/demo
Run this command?
> 1. Yes, run command
  2. Yes, and always allow in this conversation for commands that start with 'touch'
  3. Yes, and always allow for commands that start with 'touch' (Persist to settings.json)
  4. No, cancel
  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command
esc to cancel                                                                                     Gemini 3.8 Flash · low
`

const agyPaneModel = `────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
>
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
Switch Model
  Search:
          ────────────────────
  Gemini 4 Neon
  Gemini 4 Carbon
> Gemini 3.8 Flash      (current)
  Claude Opus 5.5
  GPT-OSS 120B (Medium)
  Effort  ◂        ●━━━━━━━━━━━━━━◉──────────────○        ▸
                  low          medium          high
            Balanced speed and reasoning quality for most tasks
Keyboard: ↑/↓ Navigate  ←/→ Effort  enter Select  esc Go Back
                                                                                                  Gemini 3.8 Flash · low
`

const agyPaneEffort = `────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
>
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
Set Effort
  ◂        ◉──────────────○──────────────○        ▸
          low          medium          high
    Faster responses, lighter reasoning — great for simpler tasks  (current)
Keyboard: ←/→ Effort  enter Select  esc Go Back
                                                                                               Gemini 3.8 Flash · medium
`

// 有后台任务时：输入框和状态栏中间夹着一块任务列表，状态栏后面多了「1 task(s) · /tasks」
const agyPaneTasks = `> Run the shell command ` + "`sleep 14 && echo bg-done`" + ` and then say ok.
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
>
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
  ● [17:20:13] sleep 14 && echo bg-done running
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
? for shortcuts                                                    auto · Gemini 3.8 Flash · medium · 1 task(s) · /tasks
`

func TestAgyTaskPanel(t *testing.T) {
	if ready, d := agyScreen(agyPaneTasks); !ready || d != nil {
		t.Fatalf("任务列表下面不是对话框，输入框在：%v %+v", ready, d)
	}
	mode, model, effort, ok := agyFooter(agyPaneTasks)
	if !ok || mode != "auto" || model != "Gemini 3.8 Flash" || effort != "medium" {
		t.Fatalf("状态栏：%q %q %q %v", mode, model, effort, ok)
	}
	lines := paneLines(agyPaneTasks)
	if !agyTasksRe.MatchString(lines[len(lines)-1]) {
		t.Fatal("认出有后台任务")
	}
}

func TestAgyScreen(t *testing.T) {
	if ready, d := agyScreen(agyPaneIdle); !ready || d != nil {
		t.Fatalf("空闲：输入框在，没有框（对话里的「> 1.」不算）：%v %+v", ready, d)
	}
	ready, d := agyScreen(agyPanePermission)
	if ready || d == nil {
		t.Fatalf("批准命令：%v %+v", ready, d)
	}
	if d.Title != "Command" || d.Question != "Run this command?" || d.Body != "Requesting permission for:\n   touch /tmp/demo/x.txt && ls /tmp/demo" ||
		len(d.Options) != 4 || d.Cursor != 0 || d.Approve != 1 || d.Options[3].Label != "No, cancel" || !strings.Contains(d.Hint, "Navigate") || d.ID == "" {
		t.Fatalf("框认得不对：%+v", d)
	}
	if ready, d := agyScreen(agyPaneModel); ready || d != nil {
		t.Fatalf("/model 的列表：输入框不在最下面，也不是带编号的框：%v %+v", ready, d)
	}
	if mode, model, effort, ok := agyFooter(agyPaneIdle); !ok || mode != "auto" || model != "Gemini 3.8 Flash" || effort != "low" {
		t.Fatalf("状态栏：%q %q %q %v", mode, model, effort, ok)
	}
	if mode, model, effort, ok := agyFooter(agyPanePermission); !ok || mode != "default" || model != "Gemini 3.8 Flash" || effort != "low" {
		t.Fatalf("默认模式的状态栏：%q %q %q %v", mode, model, effort, ok)
	}
}

func TestAgyPromptText(t *testing.T) {
	rule := "\x1b[90m" + strings.Repeat("─", 120)
	placeholder := rule + "\n\x1b[94m>\x1b[39m \x1b[90mAuto mode: edits & safe commands auto-approved (shift+tab to cycle)\x1b[39m\n" + rule +
		"\n? for shortcuts\x1b[39m          \x1b[33mauto\x1b[2m\x1b[39m · Gemini 3.8 Flash · low\n"
	if got := agyPromptText(placeholder); got != "" {
		t.Fatalf("灰色的说明不算字：%q", got)
	}
	typed := rule + "\n\x1b[94m>\x1b[39m hello typed\n" + rule + "\n\x1b[39m          \x1b[33mauto\x1b[2m\x1b[39m · Gemini 3.8 Flash · low\n"
	if got := agyPromptText(typed); got != "hello typed" {
		t.Fatalf("打了的字：%q", got)
	}
}

func TestParseAgyPicker(t *testing.T) {
	p, ok := parseAgyPicker(agyPaneModel)
	if !ok || p.title != "Switch Model" || p.cursor != 2 || p.current != "Gemini 3.8 Flash" || len(p.items) != 5 ||
		p.items[4] != "GPT-OSS 120B (Medium)" || strings.Join(p.levels, ",") != "low,medium,high" || p.level != 1 {
		t.Fatalf("/model：%+v %v", p, ok)
	}
	p, ok = parseAgyPicker(agyPaneEffort)
	if !ok || p.title != "Set Effort" || p.level != 0 || len(p.levels) != 3 {
		t.Fatalf("/effort：%+v %v", p, ok)
	}
}

const agyModelsOut = `Fetching available models...
gemini-4-neon-high	Gemini 4 Neon (High)
gemini-4-neon-xhigh	Gemini 4 Neon (XHigh)
gemini-4-neon-medium	Gemini 4 Neon (Medium)
gemini-4-neon-low	Gemini 4 Neon (Low)
gemini-pro-orchestrator-neon	Orchestrator (Neon)
gemini-3.8-flash-high	Gemini 3.8 Flash (High)
gemini-3.8-flash-low	Gemini 3.8 Flash (Low)
gpt-oss-120b-medium	GPT-OSS 120B (Medium)
`

func TestParseAgyModels(t *testing.T) {
	ms := parseAgyModels(agyModelsOut)
	if len(ms) != 4 {
		t.Fatalf("合成四个：%+v", ms)
	}
	neon := ms[0]
	if neon.Slug != "gemini-4-neon" || neon.Name != "Gemini 4 Neon" || strings.Join(neon.Efforts, ",") != "low,medium,high,xhigh" || neon.id("xhigh") != "gemini-4-neon-xhigh" {
		t.Fatalf("Neon：%+v", neon)
	}
	if o := ms[1]; o.Slug != "gemini-pro-orchestrator-neon" || o.Name != "Orchestrator (Neon)" || len(o.Efforts) != 0 {
		t.Fatalf("括号里不是 effort 的：%+v", o)
	}
	if g := ms[3]; g.Slug != "gpt-oss-120b-medium" || g.Name != "GPT-OSS 120B (Medium)" || len(g.Efforts) != 0 {
		t.Fatalf("只有一档的：%+v", g)
	}
	if m, e, ok := agyFind(ms, "Gemini 4 Neon (XHigh)"); !ok || m.Slug != "gemini-4-neon" || e != "xhigh" {
		t.Fatalf("按 settings.json 的写法找：%+v %q %v", m, e, ok)
	}
	if m, _, ok := agyFind(ms, "Gemini 3.8 Flash"); !ok || m.Slug != "gemini-3.8-flash" {
		t.Fatalf("按状态栏的写法找：%+v %v", m, ok)
	}
}

func TestAgyTool(t *testing.T) {
	cases := []struct{ name, in, want, wantIn string }{
		{"run_command", `{"CommandLine":"go test","Cwd":"/w","toolSummary":"Run tests"}`, "Bash", `{"command":"go test","cwd":"/w","description":"Run tests"}`},
		{"write_file", `{"Path":"/a.md","Content":"hi"}`, "Write", `{"content":"hi","file_path":"/a.md"}`},
		{"invoke_subagent", `{"Prompt":"看看","toolSummary":"Review"}`, "Task", `{"description":"Review","prompt":"看看"}`},
		{"manage_task", `{"Action":"status","TaskId":"t-1"}`, "manage_task", `{"action":"status","taskId":"t-1"}`},
	}
	for _, c := range cases {
		name, in := agyTool(c.name, json.RawMessage(c.in))
		if name != c.want || string(in) != c.wantIn {
			t.Errorf("%s → %s %s，想要 %s %s", c.name, name, in, c.want, c.wantIn)
		}
	}
}

func TestAgentOfArgsAgy(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"/Users/x/.local/bin/agy"}, agentAgy},
		{[]string{"agy", "--conversation", "abc", "--model", "gemini-4-neon-high"}, agentAgy},
		{[]string{"agy", "-p", "hi"}, ""},
		{[]string{"agy", "acp"}, ""},
		{[]string{"agy", "remote-control", "status"}, ""},
	}
	for _, c := range cases {
		if got, _ := agentOfArgs("agy", c.args); got != c.want {
			t.Errorf("%v → %q，想要 %q", c.args, got, c.want)
		}
	}
}

func TestAgyChatCommand(t *testing.T) {
	s := &Server{cfg: &Config{AgyBin: "agy", AgyDir: t.TempDir()}}
	s.agyCat.models = parseAgyModels(agyModelsOut)
	s.agyCat.fetched = time.Now()
	got := s.agyChatCommand("abc-123", ChatStart{Model: "gemini-4-neon", Effort: "low", PermissionMode: "accept-edits"})
	if want := "env -u TMUX -u TMUX_PANE 'agy' --model 'gemini-4-neon-low' --mode accept-edits --conversation abc-123"; got != want {
		t.Fatalf("命令：\n%s\n想要：\n%s", got, want)
	}
	got = s.agyChatCommand("", ChatStart{Model: "default", PermissionMode: "bypassPermissions"})
	if want := "env -u TMUX -u TMUX_PANE 'agy' --dangerously-skip-permissions"; got != want {
		t.Fatalf("默认模型 + bypass：%s", got)
	}
}

// 拿真的 agy 会话库看一眼（RCWEB_AGY_REAL_DB=<id>.db 才跑）
func TestAgyRealDB(t *testing.T) {
	path := os.Getenv("RCWEB_AGY_REAL_DB")
	if path == "" {
		t.Skip("RCWEB_AGY_REAL_DB 没设")
	}
	es, _, err := readAgyEntries(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		for _, b := range e.Blocks {
			text := b.Text
			if len(text) > 120 {
				text = text[:120]
			}
			in := string(b.Input)
			if len(in) > 160 {
				in = in[:160]
			}
			t.Logf("%-9s %-11s %s %s %s err=%v mid=%v", e.Role, b.T, b.Name, in, text, b.IsError, e.Mid)
		}
	}
}
