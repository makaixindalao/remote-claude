package main

import (
	"database/sql"
	"encoding/base64"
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

// agy 1.6.3（Windows Orca 终端实测）：较长命令前缀导致选项 2、3 顶格折行到第 0 列，且状态栏带「⚑ 1 needs you · alt+[ agents」
const agyPaneWrappedWin = `● Ran 2 commands (Get-ChildItem -Path ... · Get-Process | Where-...) (ctrl+o to expand)
Command
──────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
Requesting permission for:
   Get-Process | Where-Object { $_.ProcessName -match 'node|bun|deno|agy|code|cursor|claude|codex|opencode|rust|cargo|powershell|pwsh|cmd' } |
Select-Object Id, ProcessName, StartTime, CPU | Format-Table -AutoSize; Write-Output "---NOW---"; Get-Date -Format "yyyy-MM-dd HH:mm:ss"
Run this command?
> 1. Yes, run command
  2. Yes, and always allow in this conversation for commands that start with 'Get-Process | Where-Object { $_.ProcessName -match
'node|bun|deno|agy|code|curso...'
  3. Yes, and always allow for commands that start with 'Get-Process | Where-Object { $_.ProcessName -match 'node|bun|deno|agy|code|curso...' (Persist to
settings.json)
  4. No, cancel
  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command
esc to cancel                                                                                           Gemini Neon · xhigh · ⚑ 1 needs you · alt+[ agents
`

func TestAgyWrappedDialog(t *testing.T) {
	ready, d := agyScreen(agyPaneWrappedWin)
	if ready || d == nil {
		t.Fatalf("顶格折行的 agy 权限框应当被识别：ready=%v d=%+v", ready, d)
	}
	if d.Title != "Command" || d.Question != "Run this command?" || d.Cursor != 0 || d.Approve != 1 || len(d.Options) != 4 {
		t.Fatalf("框信息不对：%+v", d)
	}
	if !strings.Contains(d.Body, "Get-Process | Where-Object") || !strings.Contains(d.Body, "Select-Object Id") {
		t.Fatalf("正文不对：%q", d.Body)
	}
	if !strings.HasSuffix(d.Options[1].Label, "'node|bun|deno|agy|code|curso...'") || d.Options[1].Desc != "" {
		t.Fatalf("选项 2 折行应拼回 Label：%+v", d.Options[1])
	}
	if !strings.HasSuffix(d.Options[2].Label, "(Persist to settings.json)") || d.Options[2].Desc != "" {
		t.Fatalf("选项 3 折行应拼回 Label：%+v", d.Options[2])
	}
	if d.Options[3].Label != "No, cancel" || !strings.Contains(d.Hint, "Navigate") {
		t.Fatalf("选项 4 或提示不对：opt4=%+v hint=%q", d.Options[3], d.Hint)
	}
	if mode, model, effort, ok := agyFooter(agyPaneWrappedWin); !ok || mode != "default" || model != "Gemini Neon" || effort != "xhigh" {
		t.Fatalf("1.6.3 状态栏：%q %q %q %v", mode, model, effort, ok)
	}

	// 第二组 Windows 实测：5 行折行命令正文 + 选项 2、3 顶格折行
	winSelect := `Command
──────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
Requesting permission for:
   Select-String -Path crates/tarkov-panels/src/settings.rs -Pattern "fn surface_panel|fn render_header_and_feedback|fn caption_note" -Context 0,18;
Write-Output "---BIG_MAP_RENDER---"; Select-String -Path crates/tarkov-panels/src/big_map.rs -Pattern "pub fn show\(|fn render_toolbar|fn
render_right" -Context 0,5; Write-Output "---LIBRARY_RENDER---"; Select-String -Path crates/tarkov-panels/src/library.rs -Pattern "pub fn show\(|fn
render_items_subtab|fn render_quest" -Context 0,5; Write-Output "---WEB_STYLE_SECTIONS---"; Select-String -Path web/style.css -Pattern "^/\* ===="
-Context 0,2
Run this command?
> 1. Yes, run command
  2. Yes, and always allow in this conversation for commands that start with 'Select-String -Path crates/tarkov-panels/src/settings.rs -Pattern "fn
surface_pa...'
  3. Yes, and always allow for commands that start with 'Select-String -Path crates/tarkov-panels/src/settings.rs -Pattern "fn surface_pa...' (Persist to
settings.json)
  4. No, cancel
  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command
esc to cancel                                                                                           Gemini Neon · xhigh · ⚑ 1 needs you · alt+[ agents
`
	if r, dw := agyScreen(winSelect); r || dw == nil || dw.Title != "Command" || dw.Question != "Run this command?" || dw.Approve != 1 || len(dw.Options) != 4 ||
		!strings.Contains(dw.Body, "-Context 0,2") || !strings.HasSuffix(dw.Options[1].Label, "surface_pa...'") || !strings.HasSuffix(dw.Options[2].Label, "(Persist to settings.json)") {
		t.Fatalf("多行命令 + 折行选项识别不对：ready=%v d=%+v", r, dw)
	}

	// 光标挪到第 2 项：ID 不变、Cursor 变成 1
	moved := strings.Replace(agyPaneWrappedWin, "> 1. Yes, run command\n  2. ", "  1. Yes, run command\n> 2. ", 1)
	_, d2 := agyScreen(moved)
	if d2 == nil || d2.ID != d.ID || d2.Cursor != 1 || len(d2.Options) != 4 {
		t.Fatalf("挪动光标后识别不对：%+v (orig ID=%q)", d2, d.ID)
	}

	// 最后一项本身折行 + 按键提示折行 + 标题横线滚出视口（仅剩 Requesting permission for:）
	wrappedLast := `Requesting permission for:
   Select-String -Path a.rs -Pattern "foo"
Run this command?
  1. Yes, run command
> 2. Yes, and always allow this very long option label that wraps
onto a second line at col 0
  3. No, cancel and tell Antigravity what to do instead on
multiple wrapped lines

  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand
command
esc to cancel                                     Gemini Neon · xhigh
`
	ready, d3 := agyScreen(wrappedLast)
	if ready || d3 == nil || d3.Cursor != 1 || d3.Approve != 1 || len(d3.Options) != 3 {
		t.Fatalf("最后一项折行应识别：ready=%v d=%+v", ready, d3)
	}
	if !strings.HasSuffix(d3.Options[2].Label, "multiple wrapped lines") {
		t.Fatalf("最后一项折行应拼回 Label：%+v", d3.Options[2])
	}
	if !strings.Contains(d3.Body, "Select-String") || !strings.Contains(d3.Hint, "Navigate") {
		t.Fatalf("正文或提示不对：body=%q hint=%q", d3.Body, d3.Hint)
	}

	// 缩进 5 格以上的说明行仍留在 Desc
	withDesc := `Command
────────────────────────────────────────
Run this command?
> 1. Yes, run command
     Runs in current workspace
  2. No, cancel
  ↑/↓ Navigate
esc to cancel                             Gemini Neon · xhigh
`
	if _, dd := agyScreen(withDesc); dd == nil || dd.Options[0].Desc != "Runs in current workspace" {
		t.Fatalf("缩进说明行应留在 Desc：%+v", dd)
	}

	// 对话正文里零散的编号或两个光标不能误认成选择框
	bogus := `Here is a list:
> 1. First item
> 2. Second item
esc to cancel                             Gemini Neon · xhigh
`
	if _, db := agyScreen(bogus); db != nil {
		t.Fatalf("两个光标不该误认：%+v", db)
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

// agy 上下文用量（ModelUsageStats: input + cache_read）、checkpoint 压缩清零、ask_question 映射
func TestAgyContextCheckpointAndAsk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	db := agyTestDB(t, path)
	putStep(t, db, 0, userStep("帮我看下"))
	metaUsage := stepMeta(1795239740, nil).msg(pbMetaUsage, pb().num(pbUsageInput, 4000).num(pbUsageOutput, 500).num(pbUsageCacheRead, 396000))
	putStep(t, db, 1, pb().num(pbStepType, agyStepPlanner).num(pbStepStatus, agyStDone).msg(pbStepMeta, metaUsage).msg(pbStepPlanner, pb().str(pbPlanResponse, "好的")))
	putStep(t, db, 2, toolStep(agyStDone, "call_q", "ask_question", `{"questions":[{"question":"用哪种？","options":["方案 A","方案 B"],"is_multi_select":false}]}`, "Answer: 方案 A"))

	rm := &room{}
	rm.syncAgyLocked(path, false)
	if rm.usage == nil || rm.usage.TotalTokens != 400_000 {
		t.Fatalf("agy 上下文用量不对: %+v", rm.usage)
	}
	h := newChatHub(&Server{})
	if u := h.contextLocked(rm, agentState{Agent: agentAgy}, ChatInfo{ResolvedModel: "gemini-4-neon"}); u == nil || u.MaxTokens != 1_000_000 || int(u.Percentage) != 40 {
		t.Fatalf("Gemini 1M 窗口: %+v", u)
	}
	if u := h.contextLocked(rm, agentState{Agent: agentAgy}, ChatInfo{ResolvedModel: "mystery-model"}); u == nil || u.TotalTokens != 400_000 || u.MaxTokens != 1_000_000 {
		t.Fatalf("超 200k 兜底 1M: %+v", u)
	}
	// ask_question 映射为 AskUserQuestion
	foundAsk := false
	for _, e := range rm.entries {
		for _, b := range e.Blocks {
			if b.T == "tool_use" && b.Name == "AskUserQuestion" && strings.Contains(string(b.Input), `"label":"方案 A"`) {
				foundAsk = true
			}
		}
	}
	if !foundAsk {
		t.Fatalf("ask_question 应映射为 AskUserQuestion: %+v", rm.entries)
	}
	// checkpoint 完成：清掉压缩前用量并输出 note
	putStep(t, db, 3, pb().num(pbStepType, agyStepCheckpoint).num(pbStepStatus, agyStDone).msg(pbStepMeta, stepMeta(1795239750, nil)))
	time.Sleep(10 * time.Millisecond)
	added, _, _ := rm.syncAgyLocked(path, false)
	if rm.usage != nil {
		t.Fatalf("checkpoint 后应清掉压缩前 usage: %+v", rm.usage)
	}
	if len(added) != 1 || added[0].Role != "note" || added[0].Blocks[0].Text != "上下文已压缩" {
		t.Fatalf("checkpoint note: %+v", added)
	}
}

// agy 状态防误报「已完成」：conversation_summaries 滞后停在 IDLE、并行工具调用、刚跑完工具/瞬时重试思考空档、
// 后台命令后面跟着已完成的 planner、以及 TUI 底栏 esc to cancel
func TestAgyRunningNotMarkedDone(t *testing.T) {
	root, agyDir := t.TempDir(), t.TempDir()
	sum := summariesDB(t, agyDir)
	const id = "660a468c-004a-44b8-9408-6cd8a6c6b2a7"
	putSummary(t, sum, id, root, "CASCADE_RUN_STATUS_IDLE", "", "")
	dbPath := filepath.Join(agyDir, "conversations", id+".db")
	db := agyTestDB(t, dbPath)
	s := &Server{cfg: &Config{AgyDir: agyDir, Root: root}}
	now := time.Now().Unix()
	at := func(st *pbw, sec int64) *pbw {
		return st.msg(pbStepMeta, stepMeta(sec, nil))
	}

	probe := func(live agyLive) agentProbe {
		var p agentProbe
		p.Health = &AgentHealth{Level: "ok"}
		p.scanInfo = scanInfo{Agent: agentAgy, Status: "idle"}
		s.agyConvState(&p, id, live)
		return p
	}

	// 1. summaries 停在 IDLE，但有前台 planner GENERATING：必须是 busy，不能算 shell 或 done
	putStep(t, db, 0, userStep("开始重构"))
	putStep(t, db, 1, at(plannerStep(agyStGenerating, "", ""), now))
	if p := probe(agyLive{where: "终端里"}); p.Status != "busy" {
		t.Fatalf("planner GENERATING 应为 busy: %+v", p.scanInfo)
	}

	// 2. 并行工具调用：step 2 还在 RUNNING，step 3 先 DONE 了 —— 仍应识别 step 2 在跑
	putStep(t, db, 1, at(plannerStep(agyStDone, "先查文件", ""), now))
	putStep(t, db, 2, toolStep(agyStRunning, "c_slow", "run_command", `{"CommandLine":"go test ./..."}`, ""))
	putStep(t, db, 3, toolStep(agyStDone, "c_fast", "read_file", `{"Path":"/a.go"}`, "pkg"))
	if p := probe(agyLive{where: "终端里"}); p.Status != "busy" || p.Activity != "tool:Bash" {
		t.Fatalf("并行调用未完成步应为 busy tool:Bash: %+v", p.scanInfo)
	}

	// 3. 并行工具调用：step 2 变成 WAITING 等批准，step 3 已 DONE —— 应识别 step 2 在等批准
	putStep(t, db, 2, waitingStep(now, "c_slow", "rm -rf dist"))
	if p := probe(agyLive{where: "终端里"}); p.Status != "waiting" || !strings.Contains(p.Detail, "rm -rf dist") {
		t.Fatalf("并行调用 WAITING 步应为 waiting: %+v", p.scanInfo)
	}

	// 4. step 2 跑完（DONE）进入模型思考空档，summaries 仍是 IDLE：不能误判成 idle/done
	putStep(t, db, 2, toolStep(agyStDone, "c_slow", "run_command", `{"CommandLine":"go test ./..."}`, "ok"))
	if p := probe(agyLive{where: "终端里"}); p.Status != "busy" {
		t.Fatalf("工具刚跑完思考空档应保持 busy: %+v", p.scanInfo)
	}

	// 5. 瞬时重试错误（should_show_user=false）同样仍在跑，不能误判为已完成
	putStep(t, db, 4, errStep(now, "API error (attempt 1): stream EOF", false))
	if p := probe(agyLive{where: "终端里"}); p.Status != "busy" {
		t.Fatalf("瞬时重试错误应保持 busy: %+v", p.scanInfo)
	}

	// 6. 真正输出最终回复后，回到 idle
	putStep(t, db, 5, at(plannerStep(agyStDone, "", "全部重构完成。"), now))
	if p := probe(agyLive{where: "终端里"}); p.Status != "idle" || p.Detail != "全部重构完成。" {
		t.Fatalf("最终回复完成后应为 idle: %+v", p.scanInfo)
	}

	// 7. 即使 summaries=IDLE 且最后是已完成回复，只要 TUI 底栏写着 esc to cancel（paneBusy），也保持 busy
	if p := probe(agyLive{where: "终端里", paneBusy: true}); p.Status != "busy" {
		t.Fatalf("paneBusy=true 应保持 busy: %+v", p.scanInfo)
	}

	// 8. 后台命令（带 task_details 且 RUNNING）后面跟着已完成 planner，即使 live.tasks=false 也应标 shell（后台运行中）
	bg := toolStep(agyStRunning, "c_bg", "run_command", `{"CommandLine":"sleep 60","toolSummary":"Long task"}`, "")
	bg.msg(pbStepTask, pb().str(pbTaskID, id+"/task-6").str(pbTaskCommand, "sleep 60").str(pbTaskTitle, "Long task").msg(pbTaskBgAt, ts(now)))
	putStep(t, db, 6, bg)
	putStep(t, db, 7, at(plannerStep(agyStDone, "", "已转入后台运行。"), now))
	if p := probe(agyLive{where: "终端里"}); p.Status != "shell" {
		t.Fatalf("后台任务仍在跑时应为 shell 而非 idle/done: %+v", p.scanInfo)
	}

	// 9. agyPaneState 识别各种 TUI 底栏
	const agyPaneRunning = "────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────\n" +
		"> \n" +
		"────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────\n" +
		"esc to cancel                                                                       auto · Gemini 4 Neon · xhigh\n"
	if tasks, subs, busy, idle := agyPaneState(agyPaneRunning); tasks || subs || !busy || idle {
		t.Fatalf("运行中窗格: tasks=%v subs=%v busy=%v idle=%v", tasks, subs, busy, idle)
	}
	if tasks, subs, busy, idle := agyPaneState(agyPaneIdle); tasks || subs || busy || !idle {
		t.Fatalf("空闲窗格: tasks=%v subs=%v busy=%v idle=%v", tasks, subs, busy, idle)
	}
	if tasks, subs, busy, idle := agyPaneState(agyPaneTasks); !tasks || subs || busy || !idle {
		t.Fatalf("后台任务窗格: tasks=%v subs=%v busy=%v idle=%v", tasks, subs, busy, idle)
	}
	if tasks, subs, busy, idle := agyPaneState(agyPaneSubCard); tasks || !subs || busy || idle {
		t.Fatalf("子代理审批窗格不应误判主代理 busy: tasks=%v subs=%v busy=%v idle=%v", tasks, subs, busy, idle)
	}
}

// agy 排队消息显示：网页发送时在忙立刻转「排队中」（不 4s 消失）、brain/.../messages/undelivered 待投递用户消息、
// steps 里 status=QUEUED、与 outbox 去重及落盘后精确消掉
func TestAgyQueuedMessages(t *testing.T) {
	root, agyDir := t.TempDir(), t.TempDir()
	sum := summariesDB(t, agyDir)
	const id = "770a468c-004a-44b8-9408-6cd8a6c6b2a7"
	putSummary(t, sum, id, root, "CASCADE_RUN_STATUS_RUNNING", "", "")
	dbPath := filepath.Join(agyDir, "conversations", id+".db")
	db := agyTestDB(t, dbPath)
	putStep(t, db, 0, userStep("先跑任务"))
	putStep(t, db, 1, toolStep(agyStRunning, "c1", "run_command", `{"CommandLine":"sleep 30"}`, ""))

	s := &Server{cfg: &Config{AgyDir: agyDir, Root: root}, status: newStatusStore(t.TempDir())}
	s.chats = newChatHub(s)
	s.status.scanned("ag-app", scanInfo{Agent: agentAgy, SessionID: id, Cwd: root, Transcript: dbPath, Status: "busy"}, "测试")

	texts := func(q []QueuedMsg) (out []string) {
		for _, m := range q {
			out = append(out, m.State+":"+m.Text)
		}
		return
	}

	// 1. 网页发两条消息到正在跑的 agy：发送中 → outboxSent 后立刻变成「排队中」，超过 outboxGrace 也不消失
	o1 := s.chats.outboxAdd("ag-app", "顺便跑下测试", 0)
	o2 := s.chats.outboxAdd("ag-app", "再提交一下", 0)
	s.chats.outboxSent("ag-app", o1, nil)
	s.chats.outboxSent("ag-app", o2, nil)
	rm := s.chats.room("ag-app")
	rm.mu.Lock()
	rm.outbox[0].sent -= (outboxGrace + 10*time.Second).Milliseconds()
	rm.outbox[1].sent -= (outboxGrace + 10*time.Second).Milliseconds()
	q := rm.queueLocked("running")
	rm.mu.Unlock()
	if got := strings.Join(texts(q), "|"); got != "queued:顺便跑下测试|queued:再提交一下" {
		t.Fatalf("agy 忙时发的消息应持续显示排队中: %s", got)
	}

	// 2. agy 写进 brain/<id>/.system_generated/messages/undelivered：与 outbox 同文自动去重，不重复显示；
	// 另外塞一条 TUI 直接排进来的用户消息 + 一条非 user 的 task 通知（应忽略）+ 一条已读（read.json，应忽略）
	msgDir := filepath.Join(agyDir, "brain", id, ".system_generated", "messages")
	undelDir := filepath.Join(msgDir, "undelivered")
	must(t, os.MkdirAll(undelDir, 0o755))
	writeUndel := func(mid, sender, text string, read bool) {
		payload := base64.StdEncoding.EncodeToString(userStep(text).b)
		rec := map[string]any{
			"id":          mid,
			"recipient":   id,
			"sender":      sender,
			"priority":    "MESSAGE_PRIORITY_HIGH",
			"timestamp":   time.Now().UTC().Format(time.RFC3339Nano),
			"stepPayload": payload,
		}
		data, _ := json.Marshal(rec)
		must(t, os.WriteFile(filepath.Join(msgDir, mid+".json"), data, 0o600))
		must(t, os.WriteFile(filepath.Join(undelDir, mid), nil, 0o600))
		if read {
			must(t, os.WriteFile(filepath.Join(msgDir, "read.json"), []byte(`{"`+mid+`":true}`), 0o600))
		}
	}
	// 带附件块的 undelivered 与 outbox 里的纯文本也应去重
	writeUndel("m-dup", "user", "顺便跑下测试\n\n<attachments>\n- a.png\n</attachments>", false)
	writeUndel("m-tui", "user", "终端里直接排的一条", false)
	writeUndel("m-task", id+"/task-1", "任务完了", false)
	writeUndel("m-read", "user", "早就读过了", true)

	a, _ := s.status.get("ag-app")
	rm.mu.Lock()
	s.chats.syncRoomLocked(rm, a)
	q = rm.queueLocked("running")
	rm.mu.Unlock()
	got := texts(q)
	if len(got) != 3 || !strings.HasPrefix(got[0], "queued:顺便跑下测试") || got[1] != "queued:终端里直接排的一条" || got[2] != "queued:再提交一下" {
		t.Fatalf("undelivered 与 outbox 合并去重不对: %v", got)
	}

	// 3. steps 表里 status=QUEUED 的用户步：暂不落成正式 Entry，显示在排队中；改成 DONE 后再进记录并消掉对应 outbox
	queuedStep := pb().num(pbStepType, agyStepUser).num(pbStepStatus, agyStQueued).msg(pbStepMeta, stepMeta(time.Now().Unix(), nil)).
		msg(pbStepUser, pb().str(pbUserResponse, "步骤里排着的").num(pbUserQueued, 1))
	putStep(t, db, 2, queuedStep)
	time.Sleep(10 * time.Millisecond)
	rm.mu.Lock()
	added, _, _ := s.chats.syncRoomLocked(rm, a)
	q = rm.queueLocked("running")
	rm.mu.Unlock()
	if len(added) != 0 {
		t.Fatalf("status=QUEUED 不应提前出正式 Entry: %+v", added)
	}
	if !strings.Contains(strings.Join(texts(q), "|"), "queued:步骤里排着的") {
		t.Fatalf("status=QUEUED 应在队列里显示排队中: %v", texts(q))
	}

	// 投递：删掉 m-dup 占位，把 step 2 改成 DONE，同时把「顺便跑下测试」落到 step 3
	_ = os.Remove(filepath.Join(undelDir, "m-dup"))
	doneStep := pb().num(pbStepType, agyStepUser).num(pbStepStatus, agyStDone).msg(pbStepMeta, stepMeta(time.Now().Unix(), nil)).
		msg(pbStepUser, pb().str(pbUserResponse, "步骤里排着的").num(pbUserQueued, 1))
	putStep(t, db, 2, doneStep)
	putStep(t, db, 3, userStep("顺便跑下测试"))
	time.Sleep(10 * time.Millisecond)
	rm.mu.Lock()
	added, _, _ = s.chats.syncRoomLocked(rm, a)
	q = rm.queueLocked("running")
	rm.mu.Unlock()
	if len(added) != 2 || !added[0].Mid || added[0].Blocks[0].Text != "步骤里排着的" || added[1].Blocks[0].Text != "顺便跑下测试" {
		t.Fatalf("投递后应进入正式记录: %+v", added)
	}
	// 「顺便跑下测试」已精确消掉，「再提交一下」与「终端里直接排的一条」仍在排队中
	if got := strings.Join(texts(q), "|"); got != "queued:终端里直接排的一条|queued:再提交一下" {
		t.Fatalf("投递第一条后剩余队列不对: %s", got)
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
