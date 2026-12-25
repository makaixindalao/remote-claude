package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- 测试夹具：真实 OpenCode v2.5.1 SQLite schema（WAL 模式） ----

func opencodeTestV2DB(t *testing.T, dir string) (*sql.DB, string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "opencode.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=journal_mode(wal)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	schema := `
CREATE TABLE session_v2 (
	id text PRIMARY KEY,
	project_id text NOT NULL DEFAULT 'proj_1',
	workspace_id text,
	parent_id text,
	directory text NOT NULL,
	path text,
	title text,
	version text NOT NULL DEFAULT '2.5.1',
	agent text,
	model text,
	cost real DEFAULT 0 NOT NULL,
	tokens_input integer DEFAULT 0 NOT NULL,
	tokens_output integer DEFAULT 0 NOT NULL,
	tokens_reasoning integer DEFAULT 0 NOT NULL,
	tokens_cache_read integer DEFAULT 0 NOT NULL,
	tokens_cache_write integer DEFAULT 0 NOT NULL,
	time_created integer NOT NULL,
	time_updated integer NOT NULL,
	time_busy integer,
	time_idle integer,
	idle_outcome text,
	time_compacting integer,
	time_archived integer,
	time_suspended integer
);
CREATE TABLE session_message (
	id text PRIMARY KEY,
	session_id text NOT NULL,
	type text NOT NULL,
	seq integer NOT NULL,
	time_created integer NOT NULL,
	time_updated integer NOT NULL,
	data text NOT NULL
);
CREATE TABLE session_part (
	message_id text NOT NULL,
	session_id text NOT NULL,
	ordinal integer NOT NULL,
	type text NOT NULL,
	call_id text,
	time_created integer NOT NULL,
	time_updated integer NOT NULL,
	data text NOT NULL,
	PRIMARY KEY (message_id, ordinal)
);
`
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	return db, dbPath
}

func opencodeExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func opencodeBlocksOf(es []Entry) []string {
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

// 真实 OpenCode v2.5.1 tmux 抓屏样本
const opencodeRealPaneIdle = `  ┃
  ┃  Ask anything… "..."
  ┃
  ┃  Build · Gemini 4 Neon Google AI Ultra plan · xhigh
  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀
  ~/workspace/zmcc:main                         27.2K (3%)  ctrl+p commands`

func TestOpencodeV2IndexAndInfo(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "ws")
	ocDir := filepath.Join(home, "opencode")
	db, dbPath := opencodeTestV2DB(t, ocDir)

	now := time.Now().UnixMilli()
	modelJSON := `{"id":"gemini-4-neon","providerID":"google-ai-plan","variant":"xhigh"}`

	// 1. 正常顶层会话（带标题）
	opencodeExec(t, db, `INSERT INTO session_v2 (id, project_id, parent_id, directory, title, agent, model, tokens_input, tokens_output, tokens_reasoning, tokens_cache_read, time_created, time_updated, time_busy, time_idle, idle_outcome)
		VALUES (?, 'p1', NULL, ?, '代理池复制按钮', 'build', ?, 33000, 270, 505, 9164, ?, ?, ?, ?, 'succeeded')`,
		"ses_d7d6bd079ffeU4onotwltnoK8y", root+"/app", modelJSON, now-5000, now-1000, now-4000, now-1000)

	// 2. 顶层会话（空标题 → 应回退到第一条 user 提问）
	opencodeExec(t, db, `INSERT INTO session_v2 (id, project_id, parent_id, directory, title, agent, model, time_created, time_updated)
		VALUES (?, 'p1', '', ?, '', 'plan', ?, ?, ?)`,
		"ses_untitled001", root+"/app", modelJSON, now-8000, now-3000)
	opencodeExec(t, db, `INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data)
		VALUES ('msg_u1', 'ses_untitled001', 'user', 1, ?, ?, ?)`,
		now-7000, now-7000, `{"text":"检查部署脚本有没有语法问题"}`)

	// 3. 子代理会话（parent_id 非空 → 不应进 opencodeAll，但 opencodeByID / opencodeChildren 能找到）
	opencodeExec(t, db, `INSERT INTO session_v2 (id, project_id, parent_id, directory, title, agent, model, time_created, time_updated, time_busy, time_idle)
		VALUES (?, 'p1', ?, ?, '代码审查子代理', 'explore', ?, ?, ?, ?, NULL)`,
		"ses_child001", "ses_d7d6bd079ffeU4onotwltnoK8y", root+"/app", modelJSON, now-3000, now-500, now-2000)

	// 4. 已归档会话（time_archived 非空 → 不应进 opencodeAll）
	opencodeExec(t, db, `INSERT INTO session_v2 (id, project_id, parent_id, directory, title, agent, time_created, time_updated, time_archived)
		VALUES (?, 'p1', NULL, ?, '旧会话', 'build', ?, ?, ?)`,
		"ses_archived001", root+"/app", now-20000, now-10000, now-9000)

	s := &Server{
		cfg:     &Config{OpencodeDir: ocDir, Root: root},
		archive: newArchiveStore(t.TempDir()),
	}

	all := s.opencodeAll()
	if len(all) != 2 {
		t.Fatalf("opencodeAll 期望 2 条顶层未归档会话，实际 %d: %+v", len(all), all)
	}
	if all[0].id != "ses_d7d6bd079ffeU4onotwltnoK8y" || all[0].model != "google-ai-plan/gemini-4-neon" || all[0].variant != "xhigh" {
		t.Fatalf("第一条会话字段不对：%+v", all[0])
	}
	info0 := s.opencodeInfo(all[0])
	if info0.Agent != agentOpencode || info0.Title != "代理池复制按钮" || info0.path != dbPath {
		t.Fatalf("opencodeInfo[0] 不对：%+v", info0)
	}
	info1 := s.opencodeInfo(all[1])
	if info1.Title != "检查部署脚本有没有语法问题" {
		t.Fatalf("空标题应回退到第一条 user 消息，实际 %q", info1.Title)
	}

	// opencodeByID 可查子代理和已归档会话
	child, ok := s.opencodeByID("ses_child001")
	if !ok || child.parentID != "ses_d7d6bd079ffeU4onotwltnoK8y" {
		t.Fatalf("opencodeByID 查不到子代理：ok=%v child=%+v", ok, child)
	}
	if _, ok := s.opencodeByID("ses_archived001"); !ok {
		t.Fatal("opencodeByID 应能查到已归档会话")
	}

	kids := s.opencodeChildren("ses_d7d6bd079ffeU4onotwltnoK8y")
	if len(kids) != 1 || kids[0].id != "ses_child001" {
		t.Fatalf("opencodeChildren 不对：%+v", kids)
	}
}

func TestOpencodeReadEntriesAndTools(t *testing.T) {
	ocDir := t.TempDir()
	db, dbPath := opencodeTestV2DB(t, ocDir)
	now := int64(1797487100000)

	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, agent, model, time_created, time_updated)
		VALUES ('ses_read01', '/ws/demo', '测试读取', 'build', '{"id":"gemini-4-neon","providerID":"google-ai-plan","variant":"xhigh"}', ?, ?)`, now, now+5000)

	// seq 1: user
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('m1', 'ses_read01', 'user', 1, ?, ?, ?)`,
		now, now, `{"time":{"created":1797487100000},"text":"修改 a.go 并运行测试"}`)

	// seq 2: assistant（包含空 reasoning 跳过、非空 reasoning、read、edit、shell error、text）
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('m2', 'ses_read01', 'assistant', 2, ?, ?, ?)`,
		now+100, now+4000, `{"time":{"created":1797487100100,"completed":1797487104000},"agent":"build","model":{"id":"gemini-4-neon","providerID":"google-ai-plan","variant":"xhigh"},"finish":"stop","tokens":{"input":3000,"output":200,"reasoning":100,"cache":{"read":12000,"write":0}}}`)

	parts := []struct {
		ord   int
		ptype string
		cid   string
		data  string
	}{
		{0, "reasoning", "", `{"type":"reasoning","text":"   \n\t  "}`}, // 空 reasoning 必须跳过
		{1, "reasoning", "", `{"type":"reasoning","text":"先读一下 a.go"}`},
		{2, "tool", "call_read", `{"type":"tool","id":"call_read","name":"read","state":{"status":"completed","input":{"path":"/ws/demo/a.go","offset":1,"limit":50},"content":[{"type":"text","text":"package main\nvar x = 1"}]}}`},
		{3, "tool", "call_edit", `{"type":"tool","id":"call_edit","name":"edit","state":{"status":"completed","input":{"path":"/ws/demo/a.go","oldString":"var x = 1","newString":"var x = 2"},"content":[{"type":"text","text":"Edited /ws/demo/a.go"}]}}`},
		{4, "tool", "call_sh", `{"type":"tool","id":"call_sh","name":"shell","state":{"status":"error","input":{"command":"go test ./..."},"error":{"type":"tool.execution","message":"exit status 1"}}}`},
		{5, "text", "", `{"type":"text","text":"已将 x 改为 2，但测试报退出码 1。"}`},
	}
	for _, p := range parts {
		opencodeExec(t, db, `INSERT INTO session_part VALUES ('m2', 'ses_read01', ?, ?, ?, ?, ?, ?)`,
			p.ord, p.ptype, p.cid, now+int64(p.ord*100), now+int64(p.ord*100+50), p.data)
	}

	// seq 3: idle（不应产出气泡）
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('m3', 'ses_read01', 'idle', 3, ?, ?, ?)`,
		now+4100, now+4100, `{"time":{"created":1797487104100},"outcome":"succeeded"}`)

	info := SessionInfo{ID: "ses_read01", Agent: agentOpencode, path: dbPath}
	es, trunc, err := readOpencodeEntries(info, 0)
	if err != nil {
		t.Fatal(err)
	}
	if trunc {
		t.Fatal("limit=0 时 truncated 不应为 true")
	}

	want := []string{
		"user:text:修改 a.go 并运行测试",
		"assistant:thinking:先读一下 a.go",
		`assistant:tool_use:Read:{"file_path":"/ws/demo/a.go","limit":50,"offset":1}`,
		"user:tool_result:package main\nvar x = 1",
		`assistant:tool_use:Edit:{"file_path":"/ws/demo/a.go","new_string":"var x = 2","old_string":"var x = 1"}`,
		"user:tool_result:Edited /ws/demo/a.go",
		`assistant:tool_use:Bash:{"command":"go test ./..."}`,
		"user:tool_result:exit status 1!",
		"assistant:text:已将 x 改为 2，但测试报退出码 1。",
	}
	if got := opencodeBlocksOf(es); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("Entry 不符：\n得到：\n%s\n期望：\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// 验证 Edit 工具挂上了 fileChanges（+1 -1）
	editEntry := es[4]
	if len(editEntry.Blocks) != 1 || len(editEntry.Blocks[0].Files) != 1 {
		t.Fatalf("Edit 工具缺少 fileChanges：%+v", editEntry)
	}
	fc := editEntry.Blocks[0].Files[0]
	if fc.Path != "/ws/demo/a.go" || fc.Add != 1 || fc.Del != 1 {
		t.Fatalf("Edit fileChanges 不对：%+v", fc)
	}

	// limit 截断验证
	limited, trunc2, err := readOpencodeEntries(info, 3)
	if err != nil || !trunc2 || len(limited) != 3 {
		t.Fatalf("limit=3 期望返回 3 条且 truncated=true，实际 len=%d trunc=%v err=%v", len(limited), trunc2, err)
	}

	// 其余工具名规范化检查
	for _, tc := range []struct {
		inName, inJSON, wantName, wantSub string
	}{
		{"write", `{"path":"/a.txt","content":"hi"}`, "Write", `"file_path":"/a.txt"`},
		{"execute", `{"code":"ls -la"}`, "Bash", `"command":"ls -la"`},
		{"grep", `{"pattern":"TODO","path":"/src"}`, "Grep", `"pattern":"TODO"`},
		{"glob", `{"pattern":"**/*.go"}`, "Glob", `"pattern":"**/*.go"`},
		{"webfetch", `{"url":"https://example.com"}`, "WebFetch", `"url":"https://example.com"`},
		{"websearch", `{"query":"opencode"}`, "WebSearch", `"query":"opencode"`},
		{"task", `{"prompt":"check","description":"审查"}`, "Agent", `"description":"审查"`},
		{"question", `{"questions":[{"question":"继续？","options":["是","否"]}]}`, "AskUserQuestion", `"label":"是"`},
		{"todowrite", `{"todos":[{"content":"step 1","status":"pending"}]}`, "TodoWrite", `"todos":[`},
	} {
		n, raw := opencodeTool(tc.inName, json.RawMessage(tc.inJSON))
		if n != tc.wantName || !strings.Contains(string(raw), tc.wantSub) {
			t.Errorf("opencodeTool(%q) = (%q, %s), want name=%q containing %q", tc.inName, n, string(raw), tc.wantName, tc.wantSub)
		}
	}
}

func TestOpencodeSyncIncremental(t *testing.T) {
	ocDir := t.TempDir()
	db, _ := opencodeTestV2DB(t, ocDir)
	now := time.Now().UnixMilli()

	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, agent, model, time_created, time_updated, time_busy)
		VALUES ('ses_inc01', '/ws/app', '增量测试', 'build', '{"id":"gemini-4-neon","providerID":"google-ai-plan","variant":"xhigh"}', ?, ?, ?)`, now, now, now)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('m1', 'ses_inc01', 'user', 1, ?, ?, ?)`,
		now, now, `{"text":"跑 ls"}`)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('m2', 'ses_inc01', 'assistant', 2, ?, ?, ?)`,
		now+10, now+10, `{"time":{"created":1797487100010},"agent":"build","model":{"id":"gemini-4-neon","providerID":"google-ai-plan"}}`)
	opencodeExec(t, db, `INSERT INTO session_part VALUES ('m2', 'ses_inc01', 0, 'tool', 'call_ls', ?, ?, ?)`,
		now+20, now+20, `{"type":"tool","id":"call_ls","name":"shell","state":{"status":"pending","input":{"command":"ls"}}}`)

	s := &Server{cfg: &Config{OpencodeDir: ocDir}}
	rm := &room{
		name:   "oc-app-1234",
		outbox: []outMsg{{QueuedMsg: QueuedMsg{ID: "o1", Text: "跑 ls", State: "sending"}}},
	}

	// 第 1 次同步：用户消息 + pending tool_use（outbox 消掉）
	added1, reset1, _ := rm.syncOpencodeLocked(s, "ses_inc01", true)
	if !reset1 {
		t.Fatal("首次同步期望 reset=true")
	}
	if len(rm.outbox) != 0 {
		t.Fatalf("outbox 应已清空，实际剩余 %+v", rm.outbox)
	}
	want1 := []string{"user:text:跑 ls", `assistant:tool_use:Bash:{"command":"ls"}`}
	if got := opencodeBlocksOf(added1); strings.Join(got, "|") != strings.Join(want1, "|") {
		t.Fatalf("第 1 次同步不对：%v", got)
	}

	// 第 2 次同步：tool 状态从 pending 变为 running，不应重复产出 tool_use
	opencodeExec(t, db, `UPDATE session_part SET time_updated = ?, data = ? WHERE message_id = 'm2' AND ordinal = 0`,
		now+30, `{"type":"tool","id":"call_ls","name":"shell","state":{"status":"running","input":{"command":"ls"}}}`)
	opencodeExec(t, db, `UPDATE session_v2 SET time_updated = ? WHERE id = 'ses_inc01'`, now+30)
	added2, reset2, _ := rm.syncOpencodeLocked(s, "ses_inc01", true)
	if reset2 || len(added2) != 0 {
		t.Fatalf("pending→running 不应重复出 Entry：reset=%v added=%v", reset2, opencodeBlocksOf(added2))
	}

	// 第 3 次同步：tool 变为 completed + assistant 补正文并结束，running: true → false 应产出 turn 耗时
	opencodeExec(t, db, `UPDATE session_part SET time_updated = ?, data = ? WHERE message_id = 'm2' AND ordinal = 0`,
		now+40, `{"type":"tool","id":"call_ls","name":"shell","state":{"status":"completed","input":{"command":"ls"},"content":[{"type":"text","text":"main.go"}]}}`)
	opencodeExec(t, db, `INSERT INTO session_part VALUES ('m2', 'ses_inc01', 1, 'text', NULL, ?, ?, ?)`,
		now+50, now+50, `{"type":"text","text":"目录里有 main.go"}`)
	opencodeExec(t, db, `UPDATE session_message SET time_updated = ?, data = ? WHERE id = 'm2'`,
		now+60, `{"time":{"created":1797487100010,"completed":1797487100060},"agent":"build","model":{"id":"gemini-4-neon","providerID":"google-ai-plan"},"finish":"stop","tokens":{"input":2000,"output":50,"cache":{"read":8000,"write":0}}}`)
	opencodeExec(t, db, `UPDATE session_v2 SET time_updated = ?, time_idle = ?, idle_outcome = 'succeeded' WHERE id = 'ses_inc01'`, now+60, now+60)

	added3, reset3, turns3 := rm.syncOpencodeLocked(s, "ses_inc01", false)
	if reset3 {
		t.Fatal("同一会话第 3 次同步不应 reset")
	}
	want3 := []string{"user:tool_result:main.go", "assistant:text:目录里有 main.go"}
	if got := opencodeBlocksOf(added3); strings.Join(got, "|") != strings.Join(want3, "|") {
		t.Fatalf("第 3 次同步不对：%v", got)
	}
	if len(turns3) != 1 {
		t.Fatalf("running true→false 应记录 1 次轮次耗时，实际 %v", turns3)
	}
	if rm.usage == nil || rm.usage.TotalTokens != 10000 {
		t.Fatalf("上下文用量应为 10000，实际 %+v", rm.usage)
	}
	// 全程不能出现重复 tool_use
	toolUseCount := 0
	for _, e := range rm.entries {
		for _, b := range e.Blocks {
			if b.T == "tool_use" {
				toolUseCount++
			}
		}
	}
	if toolUseCount != 1 {
		t.Fatalf("tool_use 只能出现 1 次，实际 %d", toolUseCount)
	}
}

func TestOpencodeRealTUI(t *testing.T) {
	lines := paneLines(opencodeRealPaneIdle)
	if pos := opencodeComposer(lines); pos < 0 {
		t.Fatalf("真实抓屏应识别出输入框，得到 %d", pos)
	}
	if !opencodeInputReady(opencodeRealPaneIdle) {
		t.Fatal("真实抓屏应判为可输入")
	}
	ready, dlg := opencodeScreen(opencodeRealPaneIdle)
	if !ready || dlg != nil {
		t.Fatalf("正常空闲屏不应判出弹窗：ready=%v dlg=%+v", ready, dlg)
	}

	mode, model, effort, ctxPct, ok := opencodeFooter(opencodeRealPaneIdle)
	if !ok || mode != "build" || model != "Gemini 4 Neon Google AI Ultra plan" || effort != "xhigh" || ctxPct != 3 {
		t.Fatalf("opencodeFooter 不对：mode=%q model=%q effort=%q ctxPct=%d ok=%v", mode, model, effort, ctxPct, ok)
	}

	busy, idle := opencodePaneState(opencodeRealPaneIdle)
	if busy || !idle {
		t.Fatalf("opencodePaneState 空闲屏：busy=%v idle=%v", busy, idle)
	}

	// 占位符不应被当成用户输入
	if txt := opencodePromptText(opencodeRealPaneIdle); txt != "" {
		t.Fatalf("占位符应过滤为空串，实际 %q", txt)
	}
	styledMuted := "  ┃\n  ┃  \x1b[90mAsk anything… \"Fix bugs\"\x1b[0m\n  ┃\n  ┃  Build · Gemini 4 Neon · xhigh\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  ~/ws  12K (1%)  ctrl+p commands"
	if txt := opencodePromptText(styledMuted); txt != "" {
		t.Fatalf("灰色占位符应过滤为空串，实际 %q", txt)
	}
	styledTyped := "  ┃\n  ┃  帮我检查一下 opencode_scan.go\n  ┃\n  ┃  Plan · Claude Sonnet 4 · high\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  ~/ws  120K (45%)  shift+tab agents  ctrl+p commands"
	if txt := opencodePromptText(styledTyped); txt != "帮我检查一下 opencode_scan.go" {
		t.Fatalf("已输入文字提取不对：%q", txt)
	}
	if m, mod, eff, pct, ok := opencodeFooter(styledTyped); !ok || m != "plan" || mod != "Claude Sonnet 4" || eff != "high" || pct != 45 {
		t.Fatalf("Plan 模式底栏解析不对：m=%q mod=%q eff=%q pct=%d ok=%v", m, mod, eff, pct, ok)
	}

	busyPane := "  ┃\n  ┃  Ask anything…\n  ┃\n  ┃  Build · Gemini 4 Neon · xhigh\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  ⠋ Running shell…  esc to interrupt"
	if b, id := opencodePaneState(busyPane); !b || id {
		t.Fatalf("运行中窗格判断不对：busy=%v idle=%v", b, id)
	}
}

func TestOpencodeDialogParsing(t *testing.T) {
	boxedPerm := `
  ╭────────────────────────────────────────────╮
  │  Permission required                       │
  │  shell: rm -rf /tmp/demo                   │
  │                                            │
  │  Allow this command?                       │
  │  > 1. Allow once                           │
  │    2. Allow always                         │
  │    3. Reject                               │
  │                                            │
  │  enter confirm · esc reject                │
  ╰────────────────────────────────────────────╯`
	d, ok := parseOpencodeDialog(boxedPerm)
	if !ok {
		t.Fatal("盒装权限对话框未识别")
	}
	if d.Approve != 1 || d.Cursor != 0 || len(d.Options) != 3 || d.Options[0].Label != "Allow once" || d.Options[2].Label != "Reject" {
		t.Fatalf("盒装权限对话框解析不对：%+v", d)
	}
	if d.Title != "Permission required" || d.Question != "Allow this command?" || !strings.Contains(d.Body, "rm -rf /tmp/demo") {
		t.Fatalf("盒装权限对话框元信息不对：%+v", d)
	}
	if ready, dlg := opencodeScreen(boxedPerm); ready || dlg == nil || dlg.ID != d.ID {
		t.Fatalf("有权限弹窗时 ready 应为 false：ready=%v dlg=%+v", ready, dlg)
	}

	unnumberedPerm := `
  Permission required
  Execute command: git push --force

  Allow this action?
  > Allow once
    Allow always
    Reject

  enter confirm · esc reject`
	d2, ok := parseOpencodeDialog(unnumberedPerm)
	if !ok || d2.Approve != 1 || len(d2.Options) != 3 || d2.Cursor != 0 {
		t.Fatalf("无编号权限弹窗解析不对：ok=%v d=%+v", ok, d2)
	}
}

func TestOpencodeCatalogAndResolve(t *testing.T) {
	stateTmp := t.TempDir()
	rcStateTmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateTmp)
	t.Setenv("RCWEB_STATE_DIR", rcStateTmp)

	ocStateDir := filepath.Join(stateTmp, "opencode")
	if err := os.MkdirAll(ocStateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	modelJSON := `{"recent":[{"providerID":"opencode","modelID":"deepseek-v4.1-flash-free"},{"providerID":"google-ai-plan","modelID":"gemini-4-neon"}],"favorite":[{"providerID":"anthropic","modelID":"claude-sonnet-4"}],"variant":{"opencode/deepseek-v4.1-flash-free":"max","google-ai-plan/gemini-4-neon":"xhigh"}}`
	if err := os.WriteFile(filepath.Join(ocStateDir, "model.json"), []byte(modelJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	rawModels := "google-ai-plan/gemini-4-neon\ngoogle-ai-plan/gemini-4-hydrogen\nopencode-go/claude-haiku-5-5\ninvalid line without slash\n"
	parsed := parseOpencodeModels(rawModels)
	if len(parsed) != 3 || parsed[0] != "google-ai-plan/gemini-4-neon" {
		t.Fatalf("parseOpencodeModels 不对：%v", parsed)
	}
	if err := os.WriteFile(filepath.Join(rcStateTmp, "opencode-models.txt"), []byte(rawModels), 0o600); err != nil {
		t.Fatal(err)
	}

	s := &Server{cfg: &Config{OpencodeDir: t.TempDir(), OpencodeBin: "opencode"}}
	// 防止后台触发真实 opencode 命令：预置 fetched 时间
	s.opencodeCat.models = parsed
	s.opencodeCat.fetched = time.Now()

	catRaw := s.opencodeCatalog()
	var cat struct {
		Models []struct {
			Value         string   `json:"value"`
			DisplayName   string   `json:"displayName"`
			ResolvedModel string   `json:"resolvedModel"`
			Efforts       []string `json:"supportedEffortLevels"`
			DefaultEffort string   `json:"defaultEffort"`
		} `json:"models"`
		Commands []map[string]string `json:"commands"`
	}
	if err := json.Unmarshal(catRaw, &cat); err != nil {
		t.Fatalf("目录 JSON 解析失败：%v", err)
	}
	if len(cat.Models) < 4 {
		t.Fatalf("目录模型数太少：%d", len(cat.Models))
	}
	if cat.Models[0].Value != "default" || cat.Models[0].ResolvedModel != "opencode/deepseek-v4.1-flash-free" || cat.Models[0].DefaultEffort != "max" {
		t.Fatalf("默认模型项不对：%+v", cat.Models[0])
	}
	// favorite 排在 default 之后、其余之前
	if cat.Models[1].ResolvedModel != "anthropic/claude-sonnet-4" {
		t.Fatalf("favorite 排序不对：%+v", cat.Models[1])
	}
	if len(cat.Commands) < 6 {
		t.Fatalf("斜杠命令数不对：%v", cat.Commands)
	}

	// opencodeResolve 各种输入
	if slug, eff, ok := s.opencodeResolve("default"); !ok || slug != "opencode/deepseek-v4.1-flash-free" || eff != "max" {
		t.Fatalf("resolve default 失败：%q %q %v", slug, eff, ok)
	}
	if slug, eff, ok := s.opencodeResolve("google-ai-plan/gemini-4-neon"); !ok || slug != "google-ai-plan/gemini-4-neon" || eff != "xhigh" {
		t.Fatalf("resolve exact 失败：%q %q %v", slug, eff, ok)
	}
	if slug, eff, ok := s.opencodeResolve("gemini-4-neon"); !ok || slug != "google-ai-plan/gemini-4-neon" || eff != "xhigh" {
		t.Fatalf("resolve modelID 失败：%q %q %v", slug, eff, ok)
	}
	if slug, eff, ok := s.opencodeResolve("Gemini 4 Neon Google AI Ultra plan"); !ok || slug != "google-ai-plan/gemini-4-neon" || eff != "xhigh" {
		t.Fatalf("resolve TUI 展示名失败：%q %q %v", slug, eff, ok)
	}
}

func TestOpencodeChatCommand(t *testing.T) {
	stateTmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateTmp)
	ocStateDir := filepath.Join(stateTmp, "opencode")
	_ = os.MkdirAll(ocStateDir, 0o755)
	_ = os.WriteFile(filepath.Join(ocStateDir, "model.json"),
		[]byte(`{"recent":[{"providerID":"opencode","modelID":"deepseek-v4.1-flash-free"}],"speed":{"fast":true}}`), 0o600)

	s := &Server{cfg: &Config{OpencodeDir: t.TempDir(), OpencodeBin: "/usr/local/bin/opencode"}}
	s.opencodeCat.models = []string{"google-ai-plan/gemini-4-neon"}
	s.opencodeCat.fetched = time.Now()

	cmd1 := s.opencodeChatCommand("", ChatStart{PermissionMode: "build"})
	if cmd1 != "env -u TMUX -u TMUX_PANE '/usr/local/bin/opencode'" {
		t.Fatalf("基础命令不对：%q", cmd1)
	}
	// opencodeChatCommand 必须是纯函数：不能顺手修改 model.json
	beforeData, _ := os.ReadFile(filepath.Join(ocStateDir, "model.json"))
	cmd2 := s.opencodeChatCommand("ses_abc123", ChatStart{
		PermissionMode: "auto",
		Model:          "google-ai-plan/gemini-4-neon",
		Effort:         "xhigh",
	})
	if !strings.Contains(cmd2, "--auto") || !strings.Contains(cmd2, "--session 'ses_abc123'") {
		t.Fatalf("带 auto/session 的命令不对：%q", cmd2)
	}
	afterPure, _ := os.ReadFile(filepath.Join(ocStateDir, "model.json"))
	if string(beforeData) != string(afterPure) {
		t.Fatalf("opencodeChatCommand 不应写磁盘：\nbefore=%s\nafter=%s", string(beforeData), string(afterPure))
	}

	// 自定义目录 basename == "opencode" 时注入 XDG_DATA_HOME
	customBase := t.TempDir()
	sCustom := &Server{cfg: &Config{OpencodeDir: filepath.Join(customBase, "opencode"), OpencodeBin: "/usr/local/bin/opencode"}}
	cmdCustom := sCustom.opencodeChatCommand("", ChatStart{PermissionMode: "build"})
	wantEnv := "XDG_DATA_HOME=" + shq(customBase)
	if !strings.Contains(cmdCustom, wantEnv) {
		t.Fatalf("opencodeChatCommand 应注入 %s，实际 %q", wantEnv, cmdCustom)
	}

	// 显式调用 seedOpencodeModelPref：验证原子预写且保留原有的 speed 字段
	if err := s.seedOpencodeModelPref("google-ai-plan/gemini-4-neon", "xhigh"); err != nil {
		t.Fatalf("seedOpencodeModelPref 失败：%v", err)
	}
	data, err := os.ReadFile(filepath.Join(ocStateDir, "model.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if _, hasSpeed := m["speed"]; !hasSpeed {
		t.Fatalf("原有 speed 字段被丢弃：%s", string(data))
	}
	st := s.readOpencodeModelState()
	if len(st.Recent) < 2 || st.Recent[0].slug() != "google-ai-plan/gemini-4-neon" || st.Variant["google-ai-plan/gemini-4-neon"] != "xhigh" {
		t.Fatalf("model.json 预写不对：%+v", st)
	}
}

func TestOpencodeSessionKeyIsolation(t *testing.T) {
	ocDir := t.TempDir()
	db, dbPath := opencodeTestV2DB(t, ocDir)
	now := time.Now().UnixMilli()

	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_A', '/ws/a', 'A', ?, ?)`, now, now)
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_B', '/ws/b', 'B', ?, ?)`, now, now)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('ma1', 'ses_A', 'user', 1, ?, ?, '{"text":"hello A"}')`, now, now)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('mb1', 'ses_B', 'user', 1, ?, ?, '{"text":"hello B"}')`, now, now)

	s := &Server{cfg: &Config{OpencodeDir: ocDir}}
	infoA := SessionInfo{ID: "ses_A", Agent: agentOpencode, path: dbPath}
	infoB := SessionInfo{ID: "ses_B", Agent: agentOpencode, path: dbPath}

	keyA1 := s.opencodeSessionKey(infoA)
	keyB1 := s.opencodeSessionKey(infoB)
	if keyA1 == "" || keyB1 == "" || keyA1 == keyB1 {
		t.Fatalf("两个会话的 key 应非空且不同：A=%q B=%q", keyA1, keyB1)
	}

	// 只往 ses_B 追加消息：ses_B key 必须变化，ses_A key 必须保持不变！
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('mb2', 'ses_B', 'assistant', 2, ?, ?, '{"time":{"completed":1}}')`, now+500, now+500)
	opencodeExec(t, db, `UPDATE session_v2 SET time_updated = ? WHERE id = 'ses_B'`, now+500)

	keyA2 := s.opencodeSessionKey(infoA)
	keyB2 := s.opencodeSessionKey(infoB)
	if keyA2 != keyA1 {
		t.Fatalf("更新 ses_B 不应使 ses_A 缓存失效：before=%q after=%q", keyA1, keyA2)
	}
	if keyB2 == keyB1 {
		t.Fatalf("更新 ses_B 后其缓存 key 应变化：before=%q after=%q", keyB1, keyB2)
	}
}

func TestOpencodeSubagentTasksAndWriteAgent(t *testing.T) {
	ocDir := t.TempDir()
	db, dbPath := opencodeTestV2DB(t, ocDir)
	now := time.Now().UnixMilli()

	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, agent, time_created, time_updated)
		VALUES ('ses_parent1', '/ws/app', '主任务', 'build', ?, ?)`, now-5000, now-1000)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('mp1', 'ses_parent1', 'assistant', 1, ?, ?, '{"time":{"created":1}}')`, now-4000, now-4000)
	opencodeExec(t, db, `INSERT INTO session_part VALUES ('mp1', 'ses_parent1', 0, 'tool', 'call_task_1', ?, ?, ?)`,
		now-3500, now-3500, `{"type":"tool","id":"call_task_1","name":"task","state":{"status":"running","input":{"prompt":"查源码","description":"源码调研"},"metadata":{"sessionId":"ses_sub_1"}}}`)

	// 活跃子代理会话
	opencodeExec(t, db, `INSERT INTO session_v2 (id, parent_id, directory, title, agent, time_created, time_updated, time_busy)
		VALUES ('ses_sub_1', 'ses_parent1', '/ws/app', '源码调研', 'explore', ?, ?, ?)`, now-3400, now-200, now-3400)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('ms1', 'ses_sub_1', 'user', 1, ?, ?, '{"text":"查源码"}')`, now-3300, now-3300)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('ms2', 'ses_sub_1', 'assistant', 2, ?, ?, '{"time":{"created":1}}')`, now-3000, now-200)
	opencodeExec(t, db, `INSERT INTO session_part VALUES ('ms2', 'ses_sub_1', 0, 'tool', 'call_sub_read', ?, ?, ?)`,
		now-2500, now-200, `{"type":"tool","id":"call_sub_read","name":"read","state":{"status":"completed","input":{"path":"/ws/app/main.go"},"content":[{"type":"text","text":"package main"}]}}`)
	opencodeExec(t, db, `INSERT INTO session_part VALUES ('ms2', 'ses_sub_1', 1, 'tool', 'call_sub_grep', ?, ?, ?)`,
		now-300, now-200, `{"type":"tool","id":"call_sub_grep","name":"grep","state":{"status":"running","input":{"pattern":"Server"}}}`)

	s := &Server{cfg: &Config{OpencodeDir: ocDir}}
	var rd opencodeReader
	pMsgs, err := opencodeLoadMessages(dbPath, "ses_parent1")
	if err != nil {
		t.Fatal(err)
	}
	rd.feed(pMsgs)

	tasks := s.opencodeTasks(&rd, "ses_parent1")
	if len(tasks) != 1 || tasks[0].AgentID != "ses_sub_1" || tasks[0].ToolUseID != "call_task_1" || !strings.Contains(tasks[0].Step, "Grep") {
		t.Fatalf("opencodeTasks 不对：%+v", tasks)
	}

	// writeOpencodeAgent 按 tool= 查找并分页
	req := httptest.NewRequest(http.MethodGet, "/api/session/agent?tool=call_task_1", nil)
	rec := httptest.NewRecorder()
	s.writeOpencodeAgent(rec, req, "ses_parent1", dbPath, "/ws/app")
	if rec.Code != http.StatusOK {
		t.Fatalf("writeOpencodeAgent 状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		AgentID string `json:"agentId"`
		Page    page   `json:"page"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.AgentID != "ses_sub_1" || len(resp.Page.Entries) < 3 {
		t.Fatalf("writeOpencodeAgent 分页不对：%+v", resp)
	}

	// writeOpencodeAgent 按 ids= 取工具全文
	req2 := httptest.NewRequest(http.MethodGet, "/api/session/agent?agent=ses_sub_1&ids=call_sub_read", nil)
	rec2 := httptest.NewRecorder()
	s.writeOpencodeAgent(rec2, req2, "ses_parent1", dbPath, "/ws/app")
	if rec2.Code != http.StatusOK {
		t.Fatalf("writeOpencodeAgent ids 状态码 %d: %s", rec2.Code, rec2.Body.String())
	}
	if !strings.Contains(rec2.Body.String(), "package main") {
		t.Fatalf("工具全文未包含预期输出：%s", rec2.Body.String())
	}
}

func TestOpencodeV1FallbackAndTrashSafety(t *testing.T) {
	// 1. v1 JSON 存储读取 + 安全挪进回收站
	v1Dir := t.TempDir()
	sessDir := filepath.Join(v1Dir, "storage", "session", "proj1")
	msgDir := filepath.Join(v1Dir, "storage", "message", "ses_v1json")
	partDirU := filepath.Join(v1Dir, "storage", "part", "msg_u1")
	partDirA := filepath.Join(v1Dir, "storage", "part", "msg_a1")
	for _, d := range []string{sessDir, msgDir, partDirU, partDirA} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sessFile := filepath.Join(sessDir, "ses_v1json.json")
	_ = os.WriteFile(sessFile, []byte(`{"id":"ses_v1json","projectID":"proj1","directory":"/ws/legacy","title":"V1 JSON 会话","time":{"created":1700000001000,"updated":1700000005000}}`), 0o600)
	_ = os.WriteFile(filepath.Join(msgDir, "msg_u1.json"), []byte(`{"id":"msg_u1","sessionID":"ses_v1json","role":"user","time":{"created":1700000001000}}`), 0o600)
	_ = os.WriteFile(filepath.Join(partDirU, "prt_1.json"), []byte(`{"id":"prt_1","type":"text","text":"你好 v1","time":{"start":1700000001000,"end":1700000001000}}`), 0o600)
	_ = os.WriteFile(filepath.Join(msgDir, "msg_a1.json"), []byte(`{"id":"msg_a1","sessionID":"ses_v1json","role":"assistant","providerID":"anthropic","modelID":"claude-sonnet-4","finish":"stop","time":{"created":1700000002000,"completed":1700000004000}}`), 0o600)
	_ = os.WriteFile(filepath.Join(partDirA, "prt_2.json"), []byte(`{"id":"prt_2","type":"text","text":"收到 v1 请求","time":{"start":1700000002500,"end":1700000004000}}`), 0o600)

	sV1 := &Server{
		cfg:     &Config{OpencodeDir: v1Dir},
		archive: newArchiveStore(t.TempDir()),
		titles:  newTitleStore(t.TempDir()),
	}
	allV1 := sV1.opencodeAll()
	if len(allV1) != 1 || !allV1[0].v1JSON || allV1[0].title != "V1 JSON 会话" {
		t.Fatalf("v1 JSON opencodeAll 不对：%+v", allV1)
	}
	esV1, _, err := readOpencodeEntries(sV1.opencodeInfo(allV1[0]), 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(opencodeBlocksOf(esV1), "|"); got != "user:text:你好 v1|assistant:text:收到 v1 请求" {
		t.Fatalf("v1 JSON 读取不对：%s", got)
	}

	// 1a. 拒绝删除 storage 目录之外的 v1 JSON 路径
	outsideJSON := filepath.Join(t.TempDir(), "ses_evil01.json")
	_ = os.WriteFile(outsideJSON, []byte(`{"id":"ses_evil01"}`), 0o600)
	if _, err := sV1.trashOpencodeSession("legacy", SessionInfo{ID: "ses_evil01", Agent: agentOpencode, path: outsideJSON}); err == nil {
		t.Fatal("storage 目录之外的 v1 JSON 路径必须拒绝删除")
	}
	if !isFile(outsideJSON) {
		t.Fatal("被拒绝的外部文件不应被移动")
	}

	trashV1, err := sV1.trashOpencodeSession("legacy", sV1.opencodeInfo(allV1[0]))
	if err != nil {
		t.Fatalf("v1 JSON 删除失败：%v", err)
	}
	if isFile(sessFile) {
		t.Fatal("v1 JSON 原文件应已移走")
	}
	if _, err := os.Stat(partDirU); !os.IsNotExist(err) {
		t.Fatalf("v1 JSON part/msg_u1 原目录应已移走：%v", err)
	}
	if _, err := os.Stat(partDirA); !os.IsNotExist(err) {
		t.Fatalf("v1 JSON part/msg_a1 原目录应已移走：%v", err)
	}
	if !isFile(filepath.Join(trashV1, "ses_v1json.json")) ||
		!isFile(filepath.Join(trashV1, "meta.json")) ||
		!isFile(filepath.Join(trashV1, "message", "ses_v1json", "msg_u1.json")) ||
		!isFile(filepath.Join(trashV1, "part", "msg_u1", "prt_1.json")) ||
		!isFile(filepath.Join(trashV1, "part", "msg_a1", "prt_2.json")) {
		t.Fatalf("v1 JSON 回收站内容缺失（须含 session/message/part/meta）：%s", trashV1)
	}

	// 2. v1 SQLite 存储兼容读取（session / message / part 表）
	v1SQLDir := t.TempDir()
	v1DBPath := filepath.Join(v1SQLDir, "opencode.db")
	v1DB, err := sql.Open("sqlite", "file:"+v1DBPath+"?_pragma=journal_mode(wal)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v1DB.Close() })
	opencodeExec(t, v1DB, `CREATE TABLE session (id text PRIMARY KEY, project_id text, parent_id text, directory text, title text, time_created integer, time_updated integer, time_archived integer)`)
	opencodeExec(t, v1DB, `CREATE TABLE message (id text PRIMARY KEY, session_id text, time_created integer, time_updated integer, data text)`)
	opencodeExec(t, v1DB, `CREATE TABLE part (id text PRIMARY KEY, message_id text, session_id text, time_created integer, time_updated integer, data text)`)
	opencodeExec(t, v1DB, `INSERT INTO session VALUES ('ses_v1sql', 'p1', NULL, '/ws/v1sql', 'V1 SQLite 会话', 1700000001000, 1700000005000, NULL)`)
	opencodeExec(t, v1DB, `INSERT INTO message VALUES ('m1', 'ses_v1sql', 1700000001000, 1700000001000, '{"role":"user"}')`)
	opencodeExec(t, v1DB, `INSERT INTO part VALUES ('p1', 'm1', 'ses_v1sql', 1700000001000, 1700000001000, '{"type":"text","text":"查一下日志"}')`)
	opencodeExec(t, v1DB, `INSERT INTO message VALUES ('m2', 'ses_v1sql', 1700000002000, 1700000004000, '{"role":"assistant","providerID":"openai","modelID":"gpt-5","finish":"stop"}')`)
	opencodeExec(t, v1DB, `INSERT INTO part VALUES ('p2', 'm2', 'ses_v1sql', 1700000002500, 1700000003500, '{"type":"tool","callID":"c1","tool":"bash","state":{"status":"completed","input":{"command":"tail -n 5 app.log"},"output":"ok"}}')`)
	opencodeExec(t, v1DB, `INSERT INTO part VALUES ('p3', 'm2', 'ses_v1sql', 1700000003600, 1700000004000, '{"type":"text","text":"日志正常"}')`)

	sV1SQL := &Server{cfg: &Config{OpencodeDir: v1SQLDir}, archive: newArchiveStore(t.TempDir())}
	allV1SQL := sV1SQL.opencodeAll()
	if len(allV1SQL) != 1 || !allV1SQL[0].v1SQLite || allV1SQL[0].title != "V1 SQLite 会话" {
		t.Fatalf("v1 SQLite opencodeAll 不对：%+v", allV1SQL)
	}
	esV1SQL, _, err := readOpencodeEntries(sV1SQL.opencodeInfo(allV1SQL[0]), 0)
	if err != nil {
		t.Fatal(err)
	}
	wantV1SQL := `user:text:查一下日志|assistant:tool_use:Bash:{"command":"tail -n 5 app.log"}|user:tool_result:ok|assistant:text:日志正常`
	if got := strings.Join(opencodeBlocksOf(esV1SQL), "|"); got != wantV1SQL {
		t.Fatalf("v1 SQLite 读取不对：\n得到：%s\n期望：%s", got, wantV1SQL)
	}

	// 3. SQLite v2 会话删除：无损导出主会话 + 全部递归子会话后再删除，绝不挪动/删除 opencode.db！
	ocBase := t.TempDir()
	ocDir := filepath.Join(ocBase, "opencode")
	db, dbPath := opencodeTestV2DB(t, ocDir)
	now := time.Now().UnixMilli()
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_del01', '/ws/app', '待删会话', ?, ?)`, now-3000, now)
	opencodeExec(t, db, `INSERT INTO session_v2 (id, parent_id, directory, title, time_created, time_updated) VALUES ('ses_del01_c1', 'ses_del01', '/ws/app', '子会话', ?, ?)`, now-2000, now)
	opencodeExec(t, db, `INSERT INTO session_v2 (id, parent_id, directory, title, time_created, time_updated) VALUES ('ses_del01_gc1', 'ses_del01_c1', '/ws/app', '孙会话', ?, ?)`, now-1000, now)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('md1', 'ses_del01', 'user', 1, ?, ?, '{"text":"bye"}')`, now, now)

	// 3a. 二进制不存在时返回明确错误且 opencode.db 完好无损
	sMissing := &Server{
		cfg:    &Config{OpencodeDir: ocDir, OpencodeBin: "/nonexistent-opencode-bin-xyz"},
		titles: newTitleStore(t.TempDir()),
	}
	if _, err := sMissing.trashOpencodeSession("app", SessionInfo{ID: "ses_del01", Agent: agentOpencode, path: dbPath}); err == nil {
		t.Fatal("缺少 opencode 二进制时应报错")
	}
	if !isFile(dbPath) {
		t.Fatal("绝不能删除或移动 opencode.db！")
	}

	// 3b. 自定义目录 basename != "opencode" 必须直接拒绝删除（绝不静默删默认库）
	badDir := filepath.Join(t.TempDir(), "custom-oc-data")
	_, badDBPath := opencodeTestV2DB(t, badDir)
	badCalled := filepath.Join(t.TempDir(), "bad_called.txt")
	badBin := filepath.Join(t.TempDir(), "opencode")
	_ = os.WriteFile(badBin, []byte("#!/bin/sh\necho called > "+shq(badCalled)+"\nexit 0\n"), 0o755)
	sBadDir := &Server{cfg: &Config{OpencodeDir: badDir, OpencodeBin: badBin}}
	if _, err := sBadDir.trashOpencodeSession("app", SessionInfo{ID: "ses_del01", Agent: agentOpencode, path: badDBPath}); err == nil {
		t.Fatal("自定义目录名不为 opencode 时必须拒绝删除")
	}
	if isFile(badCalled) {
		t.Fatal("自定义目录名不合法时绝不应调用 opencode CLI")
	}

	// 3c. 假 opencode 脚本验证：先 export 主会话+子会话+孙会话，全部成功落盘后才 delete，且注入 XDG_DATA_HOME
	binDir := t.TempDir()
	argsLog := filepath.Join(binDir, "args.txt")
	xdgLog := filepath.Join(binDir, "xdg.txt")
	fakeBin := filepath.Join(binDir, "opencode")
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + shq(argsLog) + "\n" +
		"echo \"$XDG_DATA_HOME\" >> " + shq(xdgLog) + "\n" +
		"if [ \"$1\" = \"session\" ] && [ \"$2\" = \"export\" ]; then\n" +
		"  echo \"{\\\"session\\\":{\\\"id\\\":\\\"$3\\\"},\\\"messages\\\":[{\\\"text\\\":\\\"bye\\\"}]}\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sSQL := &Server{
		cfg:     &Config{OpencodeDir: ocDir, OpencodeBin: fakeBin},
		archive: newArchiveStore(t.TempDir()),
		titles:  newTitleStore(t.TempDir()),
	}
	trashSQL, err := sSQL.trashOpencodeSession("app", SessionInfo{ID: "ses_del01", Agent: agentOpencode, Title: "待删会话", path: dbPath})
	if err != nil {
		t.Fatalf("SQLite 会话删除失败：%v", err)
	}
	if !isFile(dbPath) {
		t.Fatal("删除会话后 opencode.db 必须保留在原位！")
	}
	for _, sid := range []string{"ses_del01", "ses_del01_c1", "ses_del01_gc1"} {
		expPath := filepath.Join(trashSQL, sid+".export.json")
		raw, err := os.ReadFile(expPath)
		if err != nil || !json.Valid(raw) || !strings.Contains(string(raw), sid) {
			t.Fatalf("导出文件 %s 缺失或无效：err=%v raw=%q", expPath, err, string(raw))
		}
	}
	metaRaw, err := os.ReadFile(filepath.Join(trashSQL, "meta.json"))
	if err != nil {
		t.Fatalf("缺少 meta.json: %v", err)
	}
	var metaDoc struct {
		SessionID     string   `json:"sessionId"`
		DescendantIDs []string `json:"descendantIds"`
		ExportedFiles []string `json:"exportedFiles"`
	}
	if err := json.Unmarshal(metaRaw, &metaDoc); err != nil {
		t.Fatal(err)
	}
	if metaDoc.SessionID != "ses_del01" || len(metaDoc.DescendantIDs) != 2 || len(metaDoc.ExportedFiles) != 3 {
		t.Fatalf("meta.json 记录不对：%+v", metaDoc)
	}
	calledLines := strings.Split(strings.TrimSpace(string(mustReadFile(t, argsLog))), "\n")
	wantCalls := []string{
		"session export ses_del01",
		"session export ses_del01_c1",
		"session export ses_del01_gc1",
		"session delete ses_del01",
	}
	if strings.Join(calledLines, "|") != strings.Join(wantCalls, "|") {
		t.Fatalf("opencode 调用序列不对：\n得到：%v\n期望：%v", calledLines, wantCalls)
	}
	xdgLines := strings.Split(strings.TrimSpace(string(mustReadFile(t, xdgLog))), "\n")
	for _, x := range xdgLines {
		if x != ocBase {
			t.Fatalf("XDG_DATA_HOME 应为 %q，实际 %q", ocBase, x)
		}
	}

	// 3d. 子会话导出失败（非零退出码或非法 JSON）：必须立刻中止且绝不调用 session delete，并清理残余回收站目录
	for _, tc := range []struct {
		name   string
		script string
	}{
		{
			name:   "export_exit_1",
			script: "#!/bin/sh\necho \"$@\" >> %s\nif [ \"$2\" = \"export\" ] && [ \"$3\" = \"ses_del01_c1\" ]; then echo boom >&2; exit 1; fi\nif [ \"$2\" = \"export\" ]; then echo '{\"ok\":true}'; exit 0; fi\nexit 0\n",
		},
		{
			name:   "export_invalid_json",
			script: "#!/bin/sh\necho \"$@\" >> %s\nif [ \"$2\" = \"export\" ] && [ \"$3\" = \"ses_del01_c1\" ]; then echo 'NOT-JSON'; exit 0; fi\nif [ \"$2\" = \"export\" ]; then echo '{\"ok\":true}'; exit 0; fi\nexit 0\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fDir := t.TempDir()
			fLog := filepath.Join(fDir, "calls.txt")
			fBin := filepath.Join(fDir, "opencode")
			_ = os.WriteFile(fBin, []byte(fmt.Sprintf(tc.script, shq(fLog))), 0o755)
			trashRoot := filepath.Join(ocDir, ".rcweb-trash")
			_ = os.RemoveAll(trashRoot)
			sFail := &Server{cfg: &Config{OpencodeDir: ocDir, OpencodeBin: fBin}}
			if _, err := sFail.trashOpencodeSession("app", SessionInfo{ID: "ses_del01", Agent: agentOpencode, path: dbPath}); err == nil {
				t.Fatalf("%s 应报错中止删除", tc.name)
			}
			calls := string(mustReadFile(t, fLog))
			if strings.Contains(calls, "session delete") {
				t.Fatalf("%s 导出失败后绝不能调用 session delete：%s", tc.name, calls)
			}
			if ents, err := os.ReadDir(trashRoot); err == nil && len(ents) > 0 {
				t.Fatalf("%s 中止后应清理残余回收站目录，剩余 %d 项", tc.name, len(ents))
			}
		})
	}
}

func TestOpencodePlanContextAndSessionOf(t *testing.T) {
	// 错误重试分类
	if plan, ok := opencodePlan("gemini-4-neon is currently experiencing high demand"); !ok || plan.what != "模型满载" {
		t.Fatalf("high demand 应触发模型满载重试：ok=%v plan=%+v", ok, plan)
	}
	if plan, ok := opencodePlan("provider.internal: HTTP 503 service unavailable"); !ok || plan.what != "服务端出错" {
		t.Fatalf("503 应触发服务端出错重试：ok=%v plan=%+v", ok, plan)
	}
	if plan, ok := opencodePlan("stream disconnected: unexpected EOF"); !ok || plan.what != "连接断了" {
		t.Fatalf("unexpected EOF 应触发连接断了重试：ok=%v plan=%+v", ok, plan)
	}
	for _, hopeless := range []string{"Step interrupted", "aborted", "HTTP 402 payment required", "quota exceeded", "invalid_api_key"} {
		if _, ok := opencodePlan(hopeless); ok {
			t.Errorf("%q 不应触发自动重试", hopeless)
		}
	}

	// 上下文窗口推断
	if w := opencodeContextWindow("google-ai-plan/gemini-4-neon", 30000, 30000); w != 1_000_000 {
		t.Fatalf("gemini 窗口应为 1M，实际 %d", w)
	}
	if w := opencodeContextWindow("anthropic/claude-sonnet-4", 50000, 50000); w != 200_000 {
		t.Fatalf("claude 默认窗口应为 200k，实际 %d", w)
	}
	if w := opencodeContextWindow("opencode/deepseek-v4.1-flash-free", 50000, 50000); w != 128_000 {
		t.Fatalf("deepseek 默认窗口应为 128k，实际 %d", w)
	}
	if w := opencodeContextWindow("openai/gpt-5.6-luna", 250000, 250000); w != 400_000 {
		t.Fatalf("gpt-5 >200k 窗口应为 400k，实际 %d", w)
	}

	// opencodeSessionOf：标题匹配、prev 保留、held 互斥
	ocDir := t.TempDir()
	db, _ := opencodeTestV2DB(t, ocDir)
	now := time.Now().UnixMilli()
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_s1', '/ws/proj', '登录页面优化', ?, ?)`, now-2000, now-1000)
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_s2', '/ws/proj', '数据库迁移', ?, ?)`, now-1500, now-500)

	s := &Server{cfg: &Config{OpencodeDir: ocDir}}
	paneWithTitle := "  # 数据库迁移\n" + opencodeRealPaneIdle
	got, ok := s.opencodeSessionOf(0, "/ws/proj", paneWithTitle, "", nil)
	if !ok || got.id != "ses_s2" {
		t.Fatalf("应通过标题认出 ses_s2：ok=%v got=%+v", ok, got)
	}
	// ses_s2 被别的窗格占用时不再抢
	gotHeld, ok := s.opencodeSessionOf(0, "/ws/proj", paneWithTitle, "ses_s1", map[string]bool{"ses_s2": true})
	if !ok || gotHeld.id != "ses_s1" {
		t.Fatalf("ses_s2 被占用时应保住 prev ses_s1：ok=%v got=%+v", ok, gotHeld)
	}
}

func mustReadFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return b
}

// ---- Round 1 审查回归测试 ----

func TestOpencodeSeedModelPrefSafetyAndConcurrency(t *testing.T) {
	stateTmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateTmp)
	ocStateDir := filepath.Join(stateTmp, "opencode")
	if err := os.MkdirAll(ocStateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(ocStateDir, "model.json")

	s := &Server{cfg: &Config{OpencodeDir: t.TempDir()}}
	s.opencodeCat.models = []string{"openrouter/anthropic/claude-sonnet-4", "google-ai-plan/gemini-4-neon"}
	s.opencodeCat.fetched = time.Now()

	// 1. JSON null 根节点必须报错且不覆盖原文件
	_ = os.WriteFile(modelPath, []byte("null"), 0o600)
	if err := s.seedOpencodeModelPref("google-ai-plan/gemini-4-neon", "high"); err == nil {
		t.Fatal("model.json 为 null 时必须报错拒绝覆盖")
	}
	if string(mustReadFile(t, modelPath)) != "null" {
		t.Fatal("model.json 为 null 时原文件不应被改写")
	}

	// 2. 损坏 JSON 必须报错且不覆盖原文件
	_ = os.WriteFile(modelPath, []byte("{broken json"), 0o600)
	if err := s.seedOpencodeModelPref("google-ai-plan/gemini-4-neon", "high"); err == nil {
		t.Fatal("model.json 损坏时必须报错拒绝覆盖")
	}
	if string(mustReadFile(t, modelPath)) != "{broken json" {
		t.Fatal("model.json 损坏时原文件不应被改写")
	}

	// 3. variant 为非对象时报错且不覆盖
	_ = os.WriteFile(modelPath, []byte(`{"variant":"bad"}`), 0o600)
	if err := s.seedOpencodeModelPref("google-ai-plan/gemini-4-neon", "high"); err == nil {
		t.Fatal("variant 为非对象时必须报错拒绝覆盖")
	}
	if string(mustReadFile(t, modelPath)) != `{"variant":"bad"}` {
		t.Fatal("variant 为非对象时原文件不应被改写")
	}

	// 4. variant 为 JSON null 不应 panic，且能正确切分含 "/" 的 modelID（openrouter/anthropic/claude-sonnet-4）
	_ = os.WriteFile(modelPath, []byte(`{"recent":null,"variant":null,"custom":42}`), 0o600)
	if err := s.seedOpencodeModelPref("openrouter/anthropic/claude-sonnet-4", "xhigh"); err != nil {
		t.Fatalf("variant=null 应正常初始化并写入：%v", err)
	}
	st := s.readOpencodeModelState()
	if len(st.Recent) != 1 || st.Recent[0].ProviderID != "openrouter" || st.Recent[0].ModelID != "anthropic/claude-sonnet-4" {
		t.Fatalf("provider/modelID 切分丢失斜杠：%+v", st.Recent)
	}
	if st.Recent[0].slug() != "openrouter/anthropic/claude-sonnet-4" {
		t.Fatalf("slug 拼接丢掉 provider：%q", st.Recent[0].slug())
	}
	if st.Variant["openrouter/anthropic/claude-sonnet-4"] != "xhigh" {
		t.Fatalf("variant 写入不对：%+v", st.Variant)
	}
	// opencodeParseModelSpec：保留含斜杠的 modelID 的 provider，且 JSON 字符串去引号
	if m, v := opencodeParseModelSpec(`{"providerID":"openrouter","id":"anthropic/claude-sonnet-4","variant":"HIGH"}`); m != "openrouter/anthropic/claude-sonnet-4" || v != "high" {
		t.Fatalf("opencodeParseModelSpec 丢了 provider：m=%q v=%q", m, v)
	}
	if m, _ := opencodeParseModelSpec(`"google-ai-plan/gemini-4-neon"`); m != "google-ai-plan/gemini-4-neon" {
		t.Fatalf("opencodeParseModelSpec 应解开 JSON 字符串引号，实际 %q", m)
	}

	// 5. 并发 goroutine 写入安全性（无数据损坏、无残留 .tmp 文件）
	for i := 0; i < 16; i++ {
		s.opencodeCat.models = append(s.opencodeCat.models, fmt.Sprintf("openrouter/anthropic/claude-m%d", i))
	}
	var wg sync.WaitGroup
	efforts := []string{"low", "medium", "high", "xhigh", "max"}
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			mod := fmt.Sprintf("openrouter/anthropic/claude-m%d", idx)
			eff := efforts[idx%len(efforts)]
			if err := s.seedOpencodeModelPref(mod, eff); err != nil {
				t.Errorf("并发 seedOpencodeModelPref(%s) 失败：%v", mod, err)
			}
		}(i)
	}
	wg.Wait()
	finalRaw := mustReadFile(t, modelPath)
	var finalDoc map[string]any
	if err := json.Unmarshal(finalRaw, &finalDoc); err != nil {
		t.Fatalf("并发写完 model.json 不是合法 JSON：%v\n%s", err, string(finalRaw))
	}
	variants, _ := finalDoc["variant"].(map[string]any)
	for i := 0; i < 16; i++ {
		mod := fmt.Sprintf("openrouter/anthropic/claude-m%d", i)
		if variants[mod] == nil {
			t.Fatalf("并发写入丢了 %s 的 variant：%+v", mod, variants)
		}
	}
	ents, _ := os.ReadDir(ocStateDir)
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("发现未清理的临时文件：%s", e.Name())
		}
	}
}

func TestOpencodeSessionOfUnpinAfterClearAndSwitch(t *testing.T) {
	ocDir := t.TempDir()
	db, _ := opencodeTestV2DB(t, ocDir)
	now := time.Now().UnixMilli()
	started := now - 5000

	// 启动时 --session ses_oldA（早于进程启动创建）
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_oldA', '/ws/proj', '旧会话 A', ?, ?)`, now-20000, now-10000)
	// 同目录另一个并发进程（新网页对话 / 工作流）新建了 ses_newB（晚于进程启动创建，且 mtime 更新）
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_newB', '/ws/proj', '新会话 B', ?, ?)`, now-3000, now-1000)
	// 另一条旧会话 ses_otherC
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_otherC', '/ws/proj', '排查线上故障', ?, ?)`, now-30000, now-15000)

	s := &Server{cfg: &Config{OpencodeDir: ocDir}}

	// 1. 窗格为空首页（刚 /clear，无 token 计数）：即使启动带了 --session ses_oldA 也必须返回 false
	emptyHomePane := `
  ▄▀▀▀▄ █▀▀█ █▀▀█ █▀▀▄
  █   █ █  █ █▀▀▀ █  █
   opencode v2.5.1
  ┃
  ┃  Ask anything…
  ┃
  ┃  Build · Gemini 4 Neon · xhigh
  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀
  ~/ws/proj                                     ctrl+p commands`
	if got, ok := s.opencodeSessionOfWithProc("/ws/proj", emptyHomePane, "ses_oldA", "ses_oldA", started, nil); ok {
		t.Fatalf("空首页不应继续绑定旧 --session，实际返回 %+v", got)
	}

	// 2. 启动带 --session ses_oldA，同目录新建并发会话 ses_newB：
	//    无论窗格是否显示 A 的标题，ses_oldA 都绝不能被 ses_newB 劫持！
	titledAPane := "  ┃  # 旧会话 A                         27.2K (3%)\n\n" + opencodeRealPaneIdle
	if got, ok := s.opencodeSessionOfWithProc("/ws/proj", titledAPane, "ses_oldA", "ses_oldA", started, nil); !ok || got.id != "ses_oldA" {
		t.Fatalf("带 A 标题的续聊绝不能被同目录新建会话 B 劫持，实际 ok=%v got=%+v", ok, got)
	}
	if got, ok := s.opencodeSessionOfWithProc("/ws/proj", opencodeRealPaneIdle, "ses_oldA", "ses_oldA", started, nil); !ok || got.id != "ses_oldA" {
		t.Fatalf("无标题的续聊（prev==argID==A）绝不能被同目录新建会话 B 劫持，实际 ok=%v got=%+v", ok, got)
	}
	if got, ok := s.opencodeSessionOfWithProc("/ws/proj", opencodeRealPaneIdle, "", "ses_oldA", started, nil); !ok || got.id != "ses_oldA" {
		t.Fatalf("启动带 --session A 且 prev 为空时应优先绑定 A 而非被 B 劫持，实际 ok=%v got=%+v", ok, got)
	}

	// 3. 顶部标题栏明确切换到另一条会话：/clear 清空 prev 后切到标题为「新会话 B」的 ses_newB，或直接切到「排查线上故障」的 ses_otherC
	titledCPane := "  # 排查线上故障\n" + opencodeRealPaneIdle
	if got, ok := s.opencodeSessionOfWithProc("/ws/proj", titledCPane, "ses_oldA", "ses_oldA", started, nil); !ok || got.id != "ses_otherC" {
		t.Fatalf("顶部标题明确指向 ses_otherC 时应切到 ses_otherC，实际 ok=%v got=%+v", ok, got)
	}
	titledBPane := "  ┃  # 新会话 B                         12.0K (1%)\n\n" + opencodeRealPaneIdle
	if got, ok := s.opencodeSessionOfWithProc("/ws/proj", titledBPane, "", "ses_oldA", started, nil); !ok || got.id != "ses_newB" {
		t.Fatalf("/clear 清掉 prev 后顶部标题切到 B 时应绑定 ses_newB，实际 ok=%v got=%+v", ok, got)
	}

	// 4. 全新未带 --session 的对话（prev=="" && argID==""）：按进程启动后新建时间绑定 ses_newB
	if got, ok := s.opencodeSessionOfWithProc("/ws/proj", opencodeRealPaneIdle, "", "", started, nil); !ok || got.id != "ses_newB" {
		t.Fatalf("全新无 --session 对话应绑定启动后新建的 ses_newB，实际 ok=%v got=%+v", ok, got)
	}

	// 5. prev 已切换为 ses_otherC（prev != argID）：绝不能回弹到 argID (ses_oldA)
	if got, ok := s.opencodeSessionOfWithProc("/ws/proj", opencodeRealPaneIdle, "ses_otherC", "ses_oldA", started, nil); !ok || got.id != "ses_otherC" {
		t.Fatalf("用户切离 argID 后绝不应回弹到 argID，实际 ok=%v got=%+v", ok, got)
	}

	// 6. 对话正文里提到另一条会话的标题（非顶部标题栏精确匹配）：绝不能劫持当前 prev！
	bodyMentionWithHdr := "  ┃  # 旧会话 A\n  ┃\n  排查线上故障\n  User: 请看一下 排查线上故障 的日志\n" + opencodeRealPaneIdle
	if got, ok := s.opencodeSessionOfWithProc("/ws/proj", bodyMentionWithHdr, "ses_oldA", "ses_oldA", started, nil); !ok || got.id != "ses_oldA" {
		t.Fatalf("正文出现其它会话标题时绝不能劫持 prev，实际 ok=%v got=%+v", ok, got)
	}
	bodyProseNoHdr := "  User: 请帮我一起看看 排查线上故障 的原因\n  Assistant: 好的，我马上查 排查线上故障\n" + opencodeRealPaneIdle
	if got, ok := s.opencodeSessionOfWithProc("/ws/proj", bodyProseNoHdr, "ses_oldA", "ses_oldA", started, nil); !ok || got.id != "ses_oldA" {
		t.Fatalf("无标题栏时正文子串包含其它会话标题绝不能劫持 prev，实际 ok=%v got=%+v", ok, got)
	}
	// 7. 无标题栏装饰的纯正文首行即使恰好与另一条会话标题完全相等，也绝不能覆盖已绑定的 prev！
	bareBodyExactTitle := "排查线上故障\n以下是检查结果……\n\n" + opencodeRealPaneIdle
	if got, ok := s.opencodeSessionOfWithProc("/ws/proj", bareBodyExactTitle, "ses_oldA", "ses_oldA", started, nil); !ok || got.id != "ses_oldA" {
		t.Fatalf("无标题栏装饰的纯正文首行绝不能劫持 prev，实际 ok=%v got=%+v", ok, got)
	}

	// 8. 续接 --session A 的进程在执行 /clear（进入空首页，含真实 120x40 垂直居中与其它已保存 tab strip 场景）后：
	//    - 真实 120x40 首页（输入框垂直居中位于第 25 行、第 39 行显示版本号 2.5.1）必须被 opencodeComposerBounds / opencodeInputReady / opencodeIsEmptyHome / opencodeIdlePane 全部识别；
	//    - 正在加载中的会话视图（无首页 Logo）、纯 ╹▀▀▀▀/▀▀▀▀/▄▄▄▄ 边框卡片、busy 窗格、<1K token 计数绝不能误判为空首页；
	//    - 全新未绑定启动（prev=="" && argID==""）停在首页后点开已保存旧标签 ses_otherC 时绝不能误过滤 ses_otherC；
	//    - 清空后即使窗格再出现旧标题栏，也绝不能回绑清空前的 ses_oldA；
	//    - 120 列窄屏无顶部标题栏发新消息创建 ses_afterClear 后必须绑定到 ses_afterClear。
	realHome120x40 := strings.Join([]string{
		"", "", "", "", "", "", "", "", "", "", "", "", "", "",
		"                                                                          ▄",
		"                                         █▀▀█ █▀▀█ █▀▀█ █▀▀▄ █▀▀▀ █▀▀█ █▀▀█ █▀▀█",
		"                                         █  █ █  █ █▀▀▀ █  █ █    █  █ █  █ █▀▀▀",
		"                                         ▀▀▀▀ █▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀",
		"", "",
		"                       ┃",
		"                       ┃  Ask anything… \"Fix a TODO in the codebase\"",
		"                       ┃",
		"                       ┃  Build · DeepSeek V4.1 Flash Free OpenCode · max",
		"                       ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀",
		"                       /tmp/proj  shift+tab agents  ctrl+p commands",
		"", "", "", "", "", "", "", "", "", "", "", "",
		"                                                                                                                 2.5.1",
		"",
	}, "\n")
	if !opencodeInputReady(realHome120x40) || !opencodeIsEmptyHome(realHome120x40) || !opencodeIdlePane(realHome120x40) {
		t.Fatal("真实 120x40 居中首页必须同时被 opencodeInputReady / opencodeIsEmptyHome / opencodeIdlePane 识别")
	}
	realHome120x40WithTabs := "  1 排查线上故障  │  2 另一个标签\n" + realHome120x40
	if !opencodeInputReady(realHome120x40WithTabs) || !opencodeIsEmptyHome(realHome120x40WithTabs) {
		t.Fatal("带顶部 tab strip 的真实 120x40 居中首页必须被识别为空首页")
	}
	// OpenCode 2.5.1 配置了 MCP/插件时的底行（带版本号 / 窄屏不带版本号）以及 Logo 下方的更新通知行
	realHomeMCPWithVer := strings.Replace(realHome120x40,
		"                                                                                                                 2.5.1",
		"  ⊙ 2 MCP  /mcps                                                                                                 2.5.1", 1)
	if !opencodeInputReady(realHomeMCPWithVer) || !opencodeIsEmptyHome(realHomeMCPWithVer) || !opencodeIdlePane(realHomeMCPWithVer) {
		t.Fatal("带 MCP 状态+版本号底行的 120x40 首页必须被识别为可输入空首页")
	}
	realHomeMCPNoVer := strings.Replace(realHome120x40,
		"                                                                                                                 2.5.1",
		"  ⊙ 1 plugin failed  /plugins", 1)
	if !opencodeInputReady(realHomeMCPNoVer) || !opencodeIsEmptyHome(realHomeMCPNoVer) {
		t.Fatal("窄屏隐藏版本号、仅剩 ⊙ MCP/plugin 底行的首页必须被识别为可输入空首页")
	}
	for _, notice := range []string{
		"  /update to install v2.5.2",
		"  /exit restart to use v2.5.2",
		"  remote server update available",
	} {
		homeNotice := strings.Replace(realHome120x40WithTabs,
			"                                         ▀▀▀▀ █▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀\n\n",
			"                                         ▀▀▀▀ █▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀ ▀▀▀▀\n"+notice+"\n", 1)
		if !opencodeIsEmptyHome(homeNotice) {
			t.Fatalf("带更新提示 %q 的首页必须被识别为空首页", notice)
		}
		noticeProc := opencodeProcKey{pid: 6262, started: started}
		if got, ok := s.opencodeSessionOfWithProcKey(noticeProc, "/ws/proj", homeNotice, "ses_oldA", "ses_oldA", started, now+5000, nil); ok {
			t.Fatalf("带更新提示 %q 执行 /clear 后必须解绑旧会话，实际返回 %+v", notice, got)
		}
	}

	loadingSessionPane := `
  1 旧会话 A  │  2 排查线上故障
  ┃
  ┃  Ask anything…
  ┃
  ┃  Build · Gemini 4 Neon · xhigh
  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀
  ~/ws/proj                                     ctrl+p commands`
	if opencodeIsEmptyHome(loadingSessionPane) {
		t.Fatal("无 OpenCode 块状 Logo 的加载中会话视图绝不能被判为空首页")
	}
	// 纯 ▀/▄ 边框线卡片绝不能伪装成首页 Logo
	borderCardPane := `
  ┃  # 旧会话 A
  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀
  ┃
  ┃  Ask anything…
  ┃
  ┃  Build · Gemini 4 Neon · xhigh
  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀
  ~/ws/proj                                     ctrl+p commands`
	if opencodeIsEmptyHome(borderCardPane) {
		t.Fatal("纯 ╹▀▀▀▀ 边框线卡片绝不能被误判为 OpenCode 首页 Logo")
	}
	// busy 窗格与 <1K token 计数窗格绝不能判为空首页
	busyHomeLike := strings.Replace(realHome120x40, "shift+tab agents  ctrl+p commands", "esc to interrupt", 1)
	if opencodeIsEmptyHome(busyHomeLike) {
		t.Fatal("busy 窗格（esc to interrupt）绝不能判为空首页")
	}
	smallTokenHomeLike := strings.Replace(realHome120x40, "shift+tab agents  ctrl+p commands", "540 (0%)  ctrl+p commands", 1)
	if opencodeIsEmptyHome(smallTokenHomeLike) {
		t.Fatal("含 <1K token 计数（540 (0%)）的窗格绝不能判为空首页")
	}

	// 全新未绑定启动（prev=="" && argID==""）先停在带 tab strip 的空首页，再点击已保存旧标签 ses_otherC：
	// 绝不能因误标 clearedAt 而过滤掉 ses_otherC 并误绑同目录新建的 ses_newB！
	freshProc := opencodeProcKey{pid: 5151, started: started}
	if got, ok := s.opencodeSessionOfWithProcKey(freshProc, "/ws/proj", realHome120x40WithTabs, "", "", started, started+1000, nil); ok {
		t.Fatalf("全新空首页不应绑定任何会话，实际返回 %+v", got)
	}
	if got, ok := s.opencodeSessionOfWithProcKey(freshProc, "/ws/proj", titledCPane, "", "", started, started+2000, nil); !ok || got.id != "ses_otherC" {
		t.Fatalf("全新未绑定启动从首页点开已保存旧标签 ses_otherC 必须绑定 ses_otherC 而非 ses_newB，实际 ok=%v got=%+v", ok, got)
	}

	proc := opencodeProcKey{pid: 4242, started: started}
	clearAt := now + 5000
	if got, ok := s.opencodeSessionOfWithProcKey(proc, "/ws/proj", realHome120x40WithTabs, "ses_oldA", "ses_oldA", started, clearAt, nil); ok {
		t.Fatalf("/clear 空首页必须解绑并记录清空时刻，实际返回 %+v", got)
	}
	// 清空后尚未创建新会话前，即使窗格短暂含旧标题栏也绝不能回绑清空前的 ses_oldA
	if got, ok := s.opencodeSessionOfWithProcKey(proc, "/ws/proj", titledAPane, "", "ses_oldA", started, clearAt+500, nil); ok {
		t.Fatalf("/clear 后等待新会话期间绝不能回绑清空前的旧会话 ses_oldA，实际返回 %+v", got)
	}
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_afterClear', '/ws/proj', '清空后新会话', ?, ?)`, clearAt+1000, clearAt+2000)
	s.opencodeInvalidate()
	if got, ok := s.opencodeSessionOfWithProcKey(proc, "/ws/proj", opencodeRealPaneIdle, "", "ses_oldA", started, clearAt+3000, nil); !ok || got.id != "ses_afterClear" {
		t.Fatalf("/clear 后 120 列无标题栏发新消息必须绑定 ses_afterClear 而非回弹 ses_oldA，实际 ok=%v got=%+v", ok, got)
	}
}

func TestOpencodeHorizPermissionDialogAndApproveGating(t *testing.T) {
	// 1. OpenCode v2.5.1 真实 3 按钮水平权限弹窗（无色且无光标符号时 Cursor 必须为 -1，绝不猜 0）
	horiz3 := `  ┃  △ Permission required
  ┃
  ┃  Run bash command
  ┃  rm -rf /tmp/demo
  ┃
  ┃  Allow once   Always allow   Reject
  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀
  ~/ws/proj                                     ←/→ select · enter confirm · esc reject`
	d, ok := parseOpencodeDialog(horiz3)
	if !ok {
		t.Fatal("OpenCode v2.5.1 水平 3 按钮权限弹窗未识别")
	}
	if d.Kind != opencodeHorizKind || d.Approve != 1 || d.Cursor != -1 {
		t.Fatalf("无色且无光标标记的水平权限弹窗 Cursor 必须为 -1：%+v", d)
	}
	if len(d.Options) != 3 || d.Options[0].Label != "Allow once" || d.Options[1].Label != "Always allow" || d.Options[2].Label != "Reject" {
		t.Fatalf("水平权限弹窗选项不对：%+v", d.Options)
	}
	if !strings.Contains(d.Title, "Permission required") || !strings.Contains(d.Body, "rm -rf /tmp/demo") {
		t.Fatalf("水平权限弹窗标题/正文不对：%+v", d)
	}
	if ready, dlg := opencodeScreen(horiz3); ready || dlg == nil || dlg.Kind != opencodeHorizKind {
		t.Fatalf("有水平权限弹窗时 opencodeScreen 必须判 ready=false：ready=%v dlg=%+v", ready, dlg)
	}

	// 1b. 带 ANSI 高亮的 3 按钮水平权限弹窗：正确识别聚焦下标
	horiz3Styled0 := "  ┃  △ Permission required\n  ┃  Run bash command\n  ┃  \x1b[7mAllow once\x1b[27m   Always allow   Reject\n"
	if ds0, ok := parseOpencodeDialog(horiz3Styled0); !ok || ds0.Kind != opencodeHorizKind || ds0.Cursor != 0 || ds0.Approve != 1 {
		t.Fatalf("ANSI 高亮第 0 项应识别 Cursor=0：ok=%v d=%+v", ok, ds0)
	}
	horiz3Styled1 := "  ┃  △ Permission required\n  ┃  Run bash command\n  ┃  Allow once   \x1b[44mAlways allow\x1b[49m   Reject\n"
	if ds1, ok := parseOpencodeDialog(horiz3Styled1); !ok || ds1.Kind != opencodeHorizKind || ds1.Cursor != 1 {
		t.Fatalf("ANSI 背景高亮第 1 项应识别 Cursor=1：ok=%v d=%+v", ok, ds1)
	}
	horiz3Marker := "  ┃  △ Permission required\n  ┃  Run bash command\n  ┃  ▸ Allow once   Always allow   Reject\n"
	if dm, ok := parseOpencodeDialog(horiz3Marker); !ok || dm.Kind != opencodeHorizKind || dm.Cursor != 0 {
		t.Fatalf("显式光标符 ▸ 应识别 Cursor=0：ok=%v d=%+v", ok, dm)
	}

	// 2. 2 按钮水平权限弹窗（Allow once / Reject）+ ANSI 反白聚焦在 Reject
	horiz2Styled := "  │  Permission required\n  │  Edit /etc/hosts\n  │\n  │  Allow once   \x1b[7mReject\x1b[27m\n"
	d2, ok := parseOpencodeDialog(horiz2Styled)
	if !ok || d2.Kind != opencodeHorizKind || d2.Approve != 1 || len(d2.Options) != 2 || d2.Cursor != 1 {
		t.Fatalf("2 按钮 ANSI 聚焦解析不对：ok=%v d=%+v", ok, d2)
	}

	// 3. 普通 Yes/No 询问对话框（非 Permission required）：绝对不能设置 Approve=1！
	genericYesNo := `
  ╭────────────────────────────────────────────╮
  │  Confirm migration                         │
  │  Drop unused table legacy_logs?            │
  │                                            │
  │  Proceed with destructive change?          │
  │  > 1. Yes                                  │
  │    2. No                                   │
  │                                            │
  │  enter confirm · esc cancel                │
  ╰────────────────────────────────────────────╯`
	dYN, ok := parseOpencodeDialog(genericYesNo)
	if !ok {
		t.Fatal("普通 Yes/No 对话框应可被识别用于展示")
	}
	if dYN.Approve != 0 {
		t.Fatalf("普通 Yes/No 提问绝不能自动批准（Approve 必须为 0），实际 %d", dYN.Approve)
	}

	unnumberedYesNo := `
  Delete branch?
  Branch feature/x has unmerged commits.

  Continue?
  > Yes
    No

  enter confirm · esc cancel`
	dYN2, ok := parseOpencodeDialog(unnumberedYesNo)
	if !ok || dYN2.Approve != 0 {
		t.Fatalf("无编号普通 Yes/No 提问 Approve 必须为 0：ok=%v d=%+v", ok, dYN2)
	}

	// 4. 计划审批（Approve plan / Request changes / Reject）绝不能被当成工具权限自动同意！
	approvePlan1 := `
  ╭────────────────────────────────────────────╮
  │  Plan approval                             │
  │  Step 1: edit file server/chat.go          │
  │  Step 2: run command go test ./...         │
  │                                            │
  │  Review implementation plan?               │
  │  > 1. Approve plan                         │
  │    2. Request changes                      │
  │                                            │
  │  enter confirm · esc cancel                │
  ╰────────────────────────────────────────────╯`
	if dp1, ok := parseOpencodeDialog(approvePlan1); !ok || dp1.Approve != 0 {
		t.Fatalf("Approve plan / Request changes 必须 Approve=0：ok=%v d=%+v", ok, dp1)
	}
	approvePlan2 := `
  ╭────────────────────────────────────────────╮
  │  Plan approval                             │
  │  Step 1: edit file server/chat.go          │
  │                                            │
  │  Proceed with plan?                        │
  │  > 1. Approve plan                         │
  │    2. Reject                               │
  │                                            │
  │  enter confirm · esc reject                │
  ╰────────────────────────────────────────────╯`
	if dp2, ok := parseOpencodeDialog(approvePlan2); !ok || dp2.Approve != 0 {
		t.Fatalf("Approve plan / Reject 即使正文含 edit file 也必须 Approve=0：ok=%v d=%+v", ok, dp2)
	}
	genericApprove := `
  ╭────────────────────────────────────────────╮
  │  Release gate                              │
  │  Deploy v2.0 to production?                │
  │                                            │
  │  Confirm?                                  │
  │  > 1. Approve                              │
  │    2. Cancel                               │
  │                                            │
  │  enter confirm · esc cancel                │
  ╰────────────────────────────────────────────╯`
	if dga, ok := parseOpencodeDialog(genericApprove); !ok || dga.Approve != 0 {
		t.Fatalf("泛化 Approve / Cancel 必须 Approve=0：ok=%v d=%+v", ok, dga)
	}
	// 正向工具权限审批（Tool approval + Yes / No）应允许 Approve=1
	toolApprovalYN := `
  ╭────────────────────────────────────────────╮
  │  Tool approval                             │
  │  Run command: ls -la                       │
  │                                            │
  │  Allow this tool?                          │
  │  > 1. Yes                                  │
  │    2. No                                   │
  │                                            │
  │  enter confirm · esc cancel                │
  ╰────────────────────────────────────────────╯`
	if dta, ok := parseOpencodeDialog(toolApprovalYN); !ok || dta.Approve != 1 {
		t.Fatalf("明确 Tool approval + Yes/No 应允许 Approve=1：ok=%v d=%+v", ok, dta)
	}
}

func TestOpencodeSubagentToolV2(t *testing.T) {
	// opencodeTool 识别 subagent → Agent
	name, raw := opencodeTool("subagent", json.RawMessage(`{"prompt":"audit auth","description":"安全审查","agent":"reviewer"}`))
	if name != "Agent" || !strings.Contains(string(raw), `"subagent_type":"reviewer"`) || !strings.Contains(string(raw), `"description":"安全审查"`) {
		t.Fatalf("opencodeTool(subagent) 不对：name=%q raw=%s", name, string(raw))
	}

	// opencodeToolChildID 覆盖 childSessionID / child_session_id / sessionID / output 正则
	if id := opencodeToolChildID(map[string]any{"childSessionID": "ses_subA1"}, nil, "", nil); id != "ses_subA1" {
		t.Fatalf("state.childSessionID 未提取：%q", id)
	}
	if id := opencodeToolChildID(nil, map[string]any{"child_session_id": "ses_subA2"}, "", nil); id != "ses_subA2" {
		t.Fatalf("meta.child_session_id 未提取：%q", id)
	}
	if id := opencodeToolChildID(nil, nil, "spawned session ses_subA3 done", nil); id != "ses_subA3" {
		t.Fatalf("output 正则未提取：%q", id)
	}

	// DB 中 subagent 工具调用 → opencodeReader.subs + writeOpencodeAgent
	ocDir := t.TempDir()
	db, dbPath := opencodeTestV2DB(t, ocDir)
	now := time.Now().UnixMilli()
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, agent, time_created, time_updated) VALUES ('ses_p2', '/ws/app', '主任务', 'build', ?, ?)`, now-4000, now-1000)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('mp2', 'ses_p2', 'assistant', 1, ?, ?, '{"time":{"created":1}}')`, now-3000, now-3000)
	opencodeExec(t, db, `INSERT INTO session_part VALUES ('mp2', 'ses_p2', 0, 'tool', 'call_sub_v2', ?, ?, ?)`,
		now-2500, now-2500, `{"type":"tool","id":"call_sub_v2","name":"subagent","state":{"status":"running","input":{"prompt":"查权限","description":"权限审查"},"childSessionID":"ses_child_v2"}}`)
	opencodeExec(t, db, `INSERT INTO session_v2 (id, parent_id, directory, title, agent, time_created, time_updated, time_busy) VALUES ('ses_child_v2', 'ses_p2', '/ws/app', '权限审查', 'explore', ?, ?, ?)`, now-2400, now-100, now-2400)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('mc2', 'ses_child_v2', 'user', 1, ?, ?, '{"text":"查权限"}')`, now-2300, now-2300)

	s := &Server{cfg: &Config{OpencodeDir: ocDir}}
	req := httptest.NewRequest(http.MethodGet, "/api/session/agent?tool=call_sub_v2", nil)
	rec := httptest.NewRecorder()
	s.writeOpencodeAgent(rec, req, "ses_p2", dbPath, "/ws/app")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"agentId":"ses_child_v2"`) {
		t.Fatalf("writeOpencodeAgent 未识别 subagent 工具：code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestOpencodeUndoParallelPendingAndStaleInspect(t *testing.T) {
	ocDir := t.TempDir()
	db, dbPath := opencodeTestV2DB(t, ocDir)
	now := time.Now().UnixMilli()

	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, agent, model, time_created, time_updated)
		VALUES ('ses_undo1', '/ws/app', '回退测试', 'build', '{"id":"gemini-4-neon","providerID":"google-ai-plan"}', ?, ?)`, now-5000, now-4000)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('m1', 'ses_undo1', 'user', 1, ?, ?, '{"text":"第一句"}')`, now-4500, now-4500)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('m2', 'ses_undo1', 'assistant', 2, ?, ?, '{"time":{"created":1797487100000,"completed":1797487101000},"model":{"id":"gemini-4-neon","providerID":"google-ai-plan"},"finish":"stop"}')`, now-4400, now-4300)
	opencodeExec(t, db, `INSERT INTO session_part VALUES ('m2', 'ses_undo1', 0, 'text', NULL, ?, ?, '{"type":"text","text":"第一轮回答"}')`, now-4350, now-4300)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('m3', 'ses_undo1', 'user', 3, ?, ?, '{"text":"第二句"}')`, now-4200, now-4200)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('m4', 'ses_undo1', 'assistant', 4, ?, ?, '{"time":{"created":1797487102000,"completed":1797487103000},"model":{"id":"gemini-4-neon","providerID":"google-ai-plan"},"finish":"stop"}')`, now-4100, now-4000)
	opencodeExec(t, db, `INSERT INTO session_part VALUES ('m4', 'ses_undo1', 0, 'text', NULL, ?, ?, '{"type":"text","text":"第二轮回答"}')`, now-4050, now-4000)

	s := &Server{cfg: &Config{OpencodeDir: ocDir}}
	rm := &room{name: "oc-undo"}
	added1, reset1, _ := rm.syncOpencodeLocked(s, "ses_undo1", false)
	if !reset1 || len(added1) != 4 {
		t.Fatalf("首次同步不对：reset=%v len=%d", reset1, len(added1))
	}
	if rm.actual != "google-ai-plan/gemini-4-neon" || rm.actualT == "" {
		t.Fatalf("应同时设置 actual 与 actualT：actual=%q actualT=%q", rm.actual, rm.actualT)
	}

	// 1. /undo 删除 m3 / m4：必须触发 reset=true 并只保留前两条
	opencodeExec(t, db, `DELETE FROM session_part WHERE message_id IN ('m3','m4')`)
	opencodeExec(t, db, `DELETE FROM session_message WHERE id IN ('m3','m4')`)
	opencodeExec(t, db, `UPDATE session_v2 SET time_updated = ? WHERE id = 'ses_undo1'`, now-3000)
	s.opencodeInvalidate()
	added2, reset2, _ := rm.syncOpencodeLocked(s, "ses_undo1", false)
	if !reset2 || len(rm.entries) != 2 || len(added2) != 2 {
		t.Fatalf("/undo 截断必须触发 reset=true 并重建 2 条 Entry：reset=%v entries=%d added=%d", reset2, len(rm.entries), len(added2))
	}

	// 2. 替换/改写已完成消息 m2 的正文：也必须触发 reset=true
	opencodeExec(t, db, `UPDATE session_part SET time_updated = ?, data = '{"type":"text","text":"改写后的回答"}' WHERE message_id = 'm2' AND ordinal = 0`, now-2000)
	opencodeExec(t, db, `UPDATE session_v2 SET time_updated = ? WHERE id = 'ses_undo1'`, now-2000)
	s.opencodeInvalidate()
	_, reset3, _ := rm.syncOpencodeLocked(s, "ses_undo1", false)
	if !reset3 || !strings.Contains(strings.Join(opencodeBlocksOf(rm.entries), "|"), "改写后的回答") {
		t.Fatalf("改写已完成 part 必须触发 reset=true：reset=%v blocks=%v", reset3, opencodeBlocksOf(rm.entries))
	}

	// 3. 并行 pending 工具（input 为 {}）即使后面还有另一个 part，也不得提前输出空参 tool_use
	var rd opencodeReader
	parallelMsg := []opencodeRawMsg{{
		id:          "mp_par",
		msgType:     "assistant",
		seq:         1,
		timeCreated: now,
		timeUpdated: now,
		data:        json.RawMessage(`{"time":{"created":1797487200000}}`),
		parts: []opencodeRawPart{
			{key: "mp_par:0", ordinal: 0, partType: "tool", callID: "c_par0", data: json.RawMessage(`{"type":"tool","id":"c_par0","name":"read","state":{"status":"pending","input":{}}}`)},
			{key: "mp_par:1", ordinal: 1, partType: "tool", callID: "c_par1", data: json.RawMessage(`{"type":"tool","id":"c_par1","name":"grep","state":{"status":"running","input":{"pattern":"Server"}}}`)},
		},
	}}
	esPar1 := rd.feed(parallelMsg)
	gotPar1 := strings.Join(opencodeBlocksOf(esPar1), "|")
	if strings.Contains(gotPar1, "Read") {
		t.Fatalf("并行 pending 空参工具不得因存在后续 part 提前输出：%s", gotPar1)
	}
	if !strings.Contains(gotPar1, "Grep") {
		t.Fatalf("已有参数的并行工具应正常输出：%s", gotPar1)
	}
	// 等参数补齐后，再输出真实参数的 Read
	parallelMsg[0].parts[0].data = json.RawMessage(`{"type":"tool","id":"c_par0","name":"read","state":{"status":"running","input":{"path":"/ws/a.go"}}}`)
	esPar2 := rd.feed(parallelMsg)
	if got := strings.Join(opencodeBlocksOf(esPar2), "|"); !strings.Contains(got, `Read:{"file_path":"/ws/a.go"}`) {
		t.Fatalf("参数补齐后应输出真实 Read tool_use，实际 %s", got)
	}

	// 4. opencodeInspectSession：早先轮次的未完成工具不得污染后续已完成轮次
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated, time_busy, time_idle, idle_outcome)
		VALUES ('ses_stale1', '/ws/app', '旧工具不污染', ?, ?, ?, ?, 'succeeded')`, now-5000, now-100, now-4000, now-100)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('ms_u1', 'ses_stale1', 'user', 1, ?, ?, '{"text":"轮次1"}')`, now-4500, now-4500)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('ms_a1', 'ses_stale1', 'assistant', 2, ?, ?, '{"time":{"created":1},"finish":"tool-calls"}')`, now-4400, now-4400)
	opencodeExec(t, db, `INSERT INTO session_part VALUES ('ms_a1', 'ses_stale1', 0, 'tool', 'c_abandoned', ?, ?, '{"type":"tool","id":"c_abandoned","name":"shell","state":{"status":"running","input":{"command":"sleep 99"}}}')`, now-4300, now-4300)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('ms_u2', 'ses_stale1', 'user', 3, ?, ?, '{"text":"轮次2"}')`, now-2000, now-2000)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('ms_a2', 'ses_stale1', 'assistant', 4, ?, ?, '{"time":{"created":2,"completed":3},"finish":"stop"}')`, now-1500, now-500)
	opencodeExec(t, db, `INSERT INTO session_part VALUES ('ms_a2', 'ses_stale1', 0, 'text', NULL, ?, ?, '{"type":"text","text":"轮次2已完成"}')`, now-1000, now-500)
	opencodeExec(t, db, `INSERT INTO session_message VALUES ('ms_idle', 'ses_stale1', 'idle', 5, ?, ?, '{"outcome":"succeeded"}')`, now-100, now-100)

	ins := opencodeInspectSession(opencodeSession{id: "ses_stale1", path: dbPath, mtime: now - 100, timeBusy: now - 4000, timeIdle: now - 100})
	if ins.activeTool != "" || ins.doing != "" || ins.running {
		t.Fatalf("早先轮次未完成工具不应污染已完成轮次：%+v", ins)
	}
}

func TestOpencodeCatalogCooldownModeGuardAndProviderResolve(t *testing.T) {
	rcStateTmp := t.TempDir()
	stateTmp := t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", rcStateTmp)
	t.Setenv("XDG_STATE_HOME", stateTmp)

	// 1. fetchOpencodeModels 失败后应进入 10 分钟冷却期，不能反复拉起子进程
	binDir := t.TempDir()
	countFile := filepath.Join(binDir, "count.txt")
	failBin := filepath.Join(binDir, "opencode")
	_ = os.WriteFile(failBin, []byte("#!/bin/sh\necho x >> "+shq(countFile)+"\nexit 1\n"), 0o755)

	s := &Server{cfg: &Config{OpencodeDir: filepath.Join(t.TempDir(), "opencode"), OpencodeBin: failBin}}
	raw := s.opencodeCatalogWait(2 * time.Second)
	// 目录为空时仍必须包含 default 兜底项
	var cat struct {
		Models []struct {
			Value string `json:"value"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &cat); err != nil {
		t.Fatal(err)
	}
	if len(cat.Models) == 0 || cat.Models[0].Value != "default" {
		t.Fatalf("空目录时必须包含 default 兜底项：%+v", cat.Models)
	}
	// 连续多次读取目录，不应再次触发 fetchOpencodeModels
	for i := 0; i < 5; i++ {
		_ = s.opencodeCatalog()
	}
	time.Sleep(150 * time.Millisecond)
	calls := strings.Split(strings.TrimSpace(string(mustReadFile(t, countFile))), "\n")
	if len(calls) != 1 {
		t.Fatalf("fetch 失败后应受 10 分钟冷却限制只调用 1 次，实际调用 %d 次", len(calls))
	}
	s.opencodeCat.mu.Lock()
	if s.opencodeCat.models == nil || time.Until(s.opencodeCat.nextRetryAt) < 9*time.Minute {
		s.opencodeCat.mu.Unlock()
		t.Fatalf("冷却状态未正确设置：models=%#v nextRetryAt=%v", s.opencodeCat.models, s.opencodeCat.nextRetryAt)
	}
	s.opencodeCat.mu.Unlock()

	// 1b. 非 opencode 末级目录名时，fetchOpencodeModels 必须跳过拉起子进程并设置冷却与空列表
	badCountFile := filepath.Join(binDir, "bad_count.txt")
	badFetchBin := filepath.Join(binDir, "opencode-bad")
	_ = os.WriteFile(badFetchBin, []byte("#!/bin/sh\necho x >> "+shq(badCountFile)+"\nexit 0\n"), 0o755)
	sBadEnv := &Server{cfg: &Config{OpencodeDir: filepath.Join(t.TempDir(), "not-opencode"), OpencodeBin: badFetchBin}}
	_ = sBadEnv.opencodeCatalogWait(2 * time.Second)
	if isFile(badCountFile) {
		t.Fatal("agentEnvErr 非空时绝不能拉起 opencode models 子进程")
	}
	sBadEnv.opencodeCat.mu.Lock()
	if sBadEnv.opencodeCat.models == nil || len(sBadEnv.opencodeCat.models) != 0 || time.Until(sBadEnv.opencodeCat.nextRetryAt) < 9*time.Minute {
		sBadEnv.opencodeCat.mu.Unlock()
		t.Fatalf("agentEnvErr 跳过拉取后应置空 models 并设置冷却：models=%#v nextRetryAt=%v", sBadEnv.opencodeCat.models, sBadEnv.opencodeCat.nextRetryAt)
	}
	sBadEnv.opencodeCat.mu.Unlock()

	// 2. opencodeResolve 显式 provider/model 绝不跨 provider 模糊匹配
	s2 := &Server{cfg: &Config{OpencodeDir: t.TempDir()}}
	s2.opencodeCat.models = []string{"google-ai-plan/gemini-4-neon", "anthropic/claude-sonnet-4"}
	s2.opencodeCat.fetched = time.Now()
	if slug, _, ok := s2.opencodeResolve("openrouter/claude-sonnet-4"); ok || slug != "" {
		t.Fatalf("显式不同 provider 不应跨 provider 模糊匹配，实际 ok=%v slug=%q", ok, slug)
	}
	if slug, _, ok := s2.opencodeResolve("ANTHROPIC/CLAUDE-SONNET-4"); !ok || slug != "anthropic/claude-sonnet-4" {
		t.Fatalf("精确大小写无关 provider/model 应命中：ok=%v slug=%q", ok, slug)
	}

	// 3. setOpencodeMode：auto 模式下禁止切回 build / plan
	s3 := &Server{
		cfg:    &Config{OpencodeDir: t.TempDir()},
		status: newStatusStore(t.TempDir()),
	}
	s3.chats = newChatHub(s3)
	s3.status.update("oc-auto-1", true, func(a *agentState) {
		*a = agentState{Agent: agentOpencode, Mode: "auto", Status: "idle"}
	})
	if err := s3.chats.setOpencodeMode("oc-auto-1", "build"); err == nil || !strings.Contains(err.Error(), "--auto") {
		t.Fatalf("auto 模式切回 build 必须报错并提示 --auto，实际 err=%v", err)
	}
	if err := s3.chats.setOpencodeMode("oc-auto-1", "plan"); err == nil || !strings.Contains(err.Error(), "--auto") {
		t.Fatalf("auto 模式切回 plan 必须报错并提示 --auto，实际 err=%v", err)
	}
}

func TestOpencodeV1PartCacheKeyAndSQLiteErrorHandling(t *testing.T) {
	// 1. v1 JSON：只改 storage/part/<msgID>/*.json 时 opencodeSessionKey 必须变化
	v1Dir := t.TempDir()
	sessDir := filepath.Join(v1Dir, "storage", "session", "p1")
	msgDir := filepath.Join(v1Dir, "storage", "message", "ses_v1part")
	partDir := filepath.Join(v1Dir, "storage", "part", "msg_1")
	for _, d := range []string{sessDir, msgDir, partDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sessFile := filepath.Join(sessDir, "ses_v1part.json")
	partFile := filepath.Join(partDir, "prt_1.json")
	_ = os.WriteFile(sessFile, []byte(`{"id":"ses_v1part","directory":"/ws/p","time":{"created":1000,"updated":1000}}`), 0o600)
	_ = os.WriteFile(filepath.Join(msgDir, "msg_1.json"), []byte(`{"id":"msg_1","role":"assistant","time":{"created":1000}}`), 0o600)
	_ = os.WriteFile(partFile, []byte(`{"id":"prt_1","type":"text","text":"part v1"}`), 0o600)

	sV1 := &Server{cfg: &Config{OpencodeDir: v1Dir}}
	info := SessionInfo{ID: "ses_v1part", Agent: agentOpencode, path: sessFile}
	k1 := sV1.opencodeSessionKey(info)
	if k1 == "" {
		t.Fatal("v1 session key 不应为空")
	}
	// 只更新 part 文件（不碰 session.json 和 message/*.json）
	_ = os.WriteFile(partFile, []byte(`{"id":"prt_1","type":"text","text":"part v2 with longer streaming content"}`), 0o600)
	k2 := sV1.opencodeSessionKey(info)
	if k2 == k1 {
		t.Fatalf("仅更新 part/<msgID>/*.json 时 opencodeSessionKey 必须失效：before=%q after=%q", k1, k2)
	}

	// 2. SQLite 损坏/读取失败时绝不提交 ix.stamp 或 rm.opencodeStamp，恢复后立刻能读到
	ocDir := t.TempDir()
	dbPath := filepath.Join(ocDir, "opencode.db")
	_ = os.WriteFile(dbPath, []byte("corrupt-not-sqlite"), 0o600)

	sErr := &Server{cfg: &Config{OpencodeDir: ocDir}}
	if all := sErr.opencodeAll(); len(all) != 0 {
		t.Fatalf("损坏 DB 不应返回会话：%+v", all)
	}
	if sErr.opencode.stamp != "" {
		t.Fatalf("SQLite 读取失败后绝不能提交 ix.stamp，实际 %q", sErr.opencode.stamp)
	}
	rm := &room{name: "oc-err"}
	_, _, _ = rm.syncOpencodeLocked(sErr, "ses_ok1", false)
	if rm.opencodeStamp != "" {
		t.Fatalf("SQLite 读取失败后绝不能提交 rm.opencodeStamp，实际 %q", rm.opencodeStamp)
	}

	// 恢复合法 SQLite DB（同时放一个遗留 v1 JSON 会话验证不会复活）
	_ = os.Remove(dbPath)
	db, _ := opencodeTestV2DB(t, ocDir)
	now := time.Now().UnixMilli()
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_ok1', '/ws/ok', 'SQLite 正常会话', ?, ?)`, now, now)
	leftoverDir := filepath.Join(ocDir, "storage", "session", "p1")
	_ = os.MkdirAll(leftoverDir, 0o755)
	_ = os.WriteFile(filepath.Join(leftoverDir, "ses_ghost1.json"), []byte(`{"id":"ses_ghost1","directory":"/ws/ok","title":"已删迁移残留"}`), 0o600)

	allRecovered := sErr.opencodeAll()
	if len(allRecovered) != 1 || allRecovered[0].id != "ses_ok1" {
		t.Fatalf("恢复后应只读到 SQLite 会话且跳过遗留 v1 JSON：%+v", allRecovered)
	}
}

// ---- Round 2 审查回归测试 ----

func TestOpencodeR2TrashConcurrencyFailClosedAndStrictExport(t *testing.T) {
	// 1. 同一秒内并发删除同一会话：独占临时目录 + 串行锁，第 2 次 export 失败的 cleanup 绝不破坏第 1 次成功备份
	ocBase := t.TempDir()
	ocDir := filepath.Join(ocBase, "opencode")
	db, dbPath := opencodeTestV2DB(t, ocDir)
	now := time.Now().UnixMilli()
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_conc01', '/ws/app', '并发删', ?, ?)`, now-2000, now)

	binDir := t.TempDir()
	stateFile := filepath.Join(binDir, "export_count")
	fakeBin := filepath.Join(binDir, "opencode")
	// 第 1 次 export 成功，第 2 次 export 失败（模拟并发第 2 个请求落入失败并触发 cleanup）
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"session\" ] && [ \"$2\" = \"export\" ]; then\n" +
		"  if [ ! -f " + shq(stateFile) + " ]; then\n" +
		"    echo 1 > " + shq(stateFile) + "\n" +
		"    sleep 0.15\n" +
		"    echo '{\"session\":{\"id\":\"ses_conc01\"},\"messages\":[]}'\n" +
		"    exit 0\n" +
		"  fi\n" +
		"  echo 'already deleted' >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	s := &Server{cfg: &Config{OpencodeDir: ocDir, OpencodeBin: fakeBin}}
	type res struct {
		dest string
		err  error
	}
	ch := make(chan res, 2)
	for i := 0; i < 2; i++ {
		go func() {
			d, err := s.trashOpencodeSession("app", SessionInfo{ID: "ses_conc01", Agent: agentOpencode, path: dbPath})
			ch <- res{dest: d, err: err}
		}()
	}
	r1, r2 := <-ch, <-ch
	var okRes, failRes res
	if r1.err == nil && r2.err != nil {
		okRes, failRes = r1, r2
	} else if r2.err == nil && r1.err != nil {
		okRes, failRes = r2, r1
	} else {
		t.Fatalf("期望一次成功一次失败：r1=%+v r2=%+v", r1, r2)
	}
	if failRes.dest != "" {
		t.Fatalf("失败删除不应返回目录：%q", failRes.dest)
	}
	if !isFile(filepath.Join(okRes.dest, "ses_conc01.export.json")) || !isFile(filepath.Join(okRes.dest, "meta.json")) {
		t.Fatalf("并发第 2 次失败的 cleanup 绝不能破坏第 1 次成功备份目录：%s", okRes.dest)
	}
	if base := filepath.Base(okRes.dest); len(base) <= len("20060102-150405-ses_conc01-") {
		t.Fatalf("备份目录应由 os.MkdirTemp 带随机后缀独占分配，实际 %q", base)
	}

	// 2. SQLite 实时直连后代查询 fail-closed：即使内存缓存曾有旧数据，DB 损坏或主会话缺失时必须中止且绝不调用 session delete
	ocBase2 := t.TempDir()
	ocDir2 := filepath.Join(ocBase2, "opencode")
	db2, dbPath2 := opencodeTestV2DB(t, ocDir2)
	opencodeExec(t, db2, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_fc01', '/ws/app', '主会话', ?, ?)`, now-2000, now)
	callLog := filepath.Join(t.TempDir(), "fc_calls.txt")
	fcBin := filepath.Join(t.TempDir(), "opencode")
	_ = os.WriteFile(fcBin, []byte("#!/bin/sh\necho \"$@\" >> "+shq(callLog)+"\necho '{\"ok\":true}'\nexit 0\n"), 0o755)
	sFC := &Server{cfg: &Config{OpencodeDir: ocDir2, OpencodeBin: fcBin}}
	// 先预热缓存，让内存里已有 ses_fc01（此时尚无子会话）
	if _, ok := sFC.opencodeByID("ses_fc01"); !ok {
		t.Fatal("预热缓存应读到 ses_fc01")
	}
	// 缓存后新插入一个子会话：opencodeSQLiteDescendants 直连 DB 必须实时发现它
	opencodeExec(t, db2, `INSERT INTO session_v2 (id, parent_id, directory, title, time_created, time_updated) VALUES ('ses_fc01_kid', 'ses_fc01', '/ws/app', '新子会话', ?, ?)`, now-1000, now)
	if rootOK, kids, err := sFC.opencodeSQLiteDescendants("ses_fc01"); err != nil || !rootOK || len(kids) != 1 || kids[0] != "ses_fc01_kid" {
		t.Fatalf("opencodeSQLiteDescendants 应直连 DB 实时发现新子会话：rootOK=%v kids=%v err=%v", rootOK, kids, err)
	}

	// 2a. 主会话在 DB 中不存在：opencodeSQLiteDescendants 返回 rootExists=false + error，绝不调用 CLI
	if rootOK, _, err := sFC.opencodeSQLiteDescendants("ses_missing_999"); rootOK || err == nil {
		t.Fatalf("缺失主会话必须返回 rootExists=false 且报错：rootOK=%v err=%v", rootOK, err)
	}
	if _, err := sFC.trashOpencodeSession("app", SessionInfo{ID: "ses_missing_999", Agent: agentOpencode, path: dbPath2}); err == nil {
		t.Fatal("DB 中不存在主会话时必须拒绝删除")
	}
	if isFile(callLog) {
		t.Fatalf("DB 中不存在主会话时绝不能调用 opencode CLI：%s", string(mustReadFile(t, callLog)))
	}

	// 2b. DB 文件损坏：即使此前缓存过 ses_fc01，也必须 fail-closed 中止且绝不调用 session delete
	_ = db2.Close()
	if err := os.WriteFile(dbPath2, []byte("not-a-sqlite-db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sFC.opencodeSQLiteDescendants("ses_fc01"); err == nil {
		t.Fatal("损坏 DB 时 opencodeSQLiteDescendants 必须报错")
	}
	if _, err := sFC.trashOpencodeSession("app", SessionInfo{ID: "ses_fc01", Agent: agentOpencode, path: dbPath2}); err == nil {
		t.Fatal("损坏 DB 时 trashOpencodeSession 必须报错中止")
	}
	if isFile(callLog) {
		t.Fatalf("损坏 DB 时绝不能调用 opencode CLI：%s", string(mustReadFile(t, callLog)))
	}

	// 3. 导出返回 null 或空对象 {} 必须拒绝（isNonEmptyJSONObject），绝不调用 session delete
	for _, tc := range []struct {
		name string
		body string
	}{
		{"null_export", "null"},
		{"empty_obj_export", "{}"},
		{"array_export", "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := t.TempDir()
			d := filepath.Join(b, "opencode")
			tdb, tdbPath := opencodeTestV2DB(t, d)
			opencodeExec(t, tdb, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated) VALUES ('ses_exp01', '/ws/app', '测试', ?, ?)`, now, now)
			logPath := filepath.Join(t.TempDir(), "calls.txt")
			bin := filepath.Join(t.TempDir(), "opencode")
			_ = os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" >> "+shq(logPath)+"\nif [ \"$2\" = \"export\" ]; then echo '"+tc.body+"'; exit 0; fi\nexit 0\n"), 0o755)
			sv := &Server{cfg: &Config{OpencodeDir: d, OpencodeBin: bin}}
			if _, err := sv.trashOpencodeSession("app", SessionInfo{ID: "ses_exp01", Agent: agentOpencode, path: tdbPath}); err == nil {
				t.Fatalf("%s 应拒绝导出并中止删除", tc.name)
			}
			if strings.Contains(string(mustReadFile(t, logPath)), "session delete") {
				t.Fatalf("%s 导出校验失败后绝不能调用 session delete", tc.name)
			}
		})
	}
}

func TestOpencodeR2ModelPrefAndAuthoritativeDefault(t *testing.T) {
	stateTmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateTmp)
	ocStateDir := filepath.Join(stateTmp, "opencode")
	if err := os.MkdirAll(ocStateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(ocStateDir, "model.json")

	// 1. recent 为空、但 favorite 与目录均有模型：opencodeAuthoritativeDefault 必须返回 false
	_ = os.WriteFile(modelPath, []byte(`{"recent":[],"favorite":[{"providerID":"anthropic","modelID":"claude-sonnet-4"}]}`), 0o600)
	s := &Server{cfg: &Config{OpencodeDir: filepath.Join(t.TempDir(), "opencode")}}
	s.opencodeCat.models = []string{"google-ai-plan/gemini-4-neon", "anthropic/claude-sonnet-4"}
	s.opencodeCat.fetched = time.Now()

	if slug, eff, ok := s.opencodeAuthoritativeDefault(); ok || slug != "" || eff != "" {
		t.Fatalf("recent 为空时 opencodeAuthoritativeDefault 必须返回 false，实际 ok=%v slug=%q eff=%q", ok, slug, eff)
	}

	// 2. 仅指定 effort 且无权威默认模型时，seedOpencodeModelPref 必须报错（绝不静默返回 nil）
	if err := s.seedOpencodeModelPref("", "high"); err == nil {
		t.Fatal("无权威默认模型时仅设 effort 必须报错")
	}
	if err := s.seedOpencodeModelPref("default", "high"); err == nil {
		t.Fatal("无权威默认模型时 default + effort 必须报错")
	}

	// 3. 显式指定无法解析或无法拆分为 provider/model 的模型，必须报错（绝不静默返回 nil）
	for _, bad := range []string{"nonexistent-model-name", "prov/", "/model", "/", "bad model with space"} {
		if err := s.seedOpencodeModelPref(bad, "high"); err == nil {
			t.Errorf("无效模型 %q 必须报错", bad)
		}
	}

	// 4. recent[0] 有效时：opencodeAuthoritativeDefault 返回 recent[0]，且 effort-only 预写成功更新该模型的 variant
	_ = os.WriteFile(modelPath, []byte(`{"recent":[{"providerID":"opencode","modelID":"deepseek-v4.1-flash-free"}],"variant":{"opencode/deepseek-v4.1-flash-free":"max"}}`), 0o600)
	if slug, eff, ok := s.opencodeAuthoritativeDefault(); !ok || slug != "opencode/deepseek-v4.1-flash-free" || eff != "max" {
		t.Fatalf("opencodeAuthoritativeDefault 返回不对：ok=%v slug=%q eff=%q", ok, slug, eff)
	}
	if err := s.seedOpencodeModelPref("default", "high"); err != nil {
		t.Fatalf("有权威默认模型时 default + effort 应成功：%v", err)
	}
	st := s.readOpencodeModelState()
	if st.Variant["opencode/deepseek-v4.1-flash-free"] != "high" {
		t.Fatalf("权威默认模型的 variant 未更新：%+v", st.Variant)
	}
}

func TestOpencodeR2FooterProviderPickerAndRequestMatch(t *testing.T) {
	stateTmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateTmp)
	s := &Server{cfg: &Config{OpencodeDir: filepath.Join(t.TempDir(), "opencode")}}
	s.opencodeCat.models = []string{
		"providerA/model-x",
		"providerB/model-x",
		"google-ai-plan/gemini-4-neon",
	}
	s.opencodeCat.fetched = time.Now()

	// 1. opencodeFooterMatchesSlug：跨 provider 矛盾必须拒绝；多 provider 同名模型的纯展示名必须拒绝
	if s.opencodeFooterMatchesSlug("providerB/model-x", "providerA/model-x") {
		t.Fatal("矛盾 provider (providerB/model-x vs providerA/model-x) 必须返回 false")
	}
	if !s.opencodeFooterMatchesSlug("providerA/model-x", "providerA/model-x") {
		t.Fatal("完全相同的 providerA/model-x 必须返回 true")
	}
	if s.opencodeFooterMatchesSlug("Model X providerB", "providerA/model-x") {
		t.Fatal("展示名包含冲突 providerB 时必须返回 false")
	}
	if s.opencodeFooterMatchesSlug("Model X", "providerA/model-x") {
		t.Fatal("2 个 provider 共享 model-x 时，无 provider 信息的纯展示名 Model X 必须返回 false")
	}
	if s.opencodeFooterMatchesSlug("Model X", "providerB/model-x") {
		t.Fatal("2 个 provider 共享 model-x 时，无 provider 信息的纯展示名 Model X 对 providerB 也必须返回 false")
	}
	if !s.opencodeFooterMatchesSlug("Model X providerA", "providerA/model-x") {
		t.Fatal("含目标 providerA 词的展示名应匹配 providerA/model-x")
	}
	if !s.opencodeFooterMatchesSlug("Gemini 4 Neon", "google-ai-plan/gemini-4-neon") {
		t.Fatal("仅单一 provider 暴露 gemini-4-neon 时，纯展示名应安全匹配")
	}
	if !s.opencodeFooterMatchesSlug("Gemini 4 Neon Google AI Ultra plan", "google-ai-plan/gemini-4-neon") {
		t.Fatal("带 Google AI Ultra plan 的展示名应匹配 google-ai-plan/gemini-4-neon")
	}

	// 2. opencodePickerMatchesTarget：必须排除搜索输入行本身，仅校验下方结果行（优先光标/高亮行）
	searchEchoOnly := `
  ╭────────────────────────────────────────────╮
  │  Select model                              │
  │  Search: providerB/model-x                 │
  │                                            │
  │  providerA/model-y                         │
  │                                            │
  │  enter select · esc close                  │
  ╰────────────────────────────────────────────╯`
	if opencodePickerMatchesTarget(searchEchoOnly, "providerB/model-x") {
		t.Fatal("仅搜索输入框回显 targetSlug、下方无匹配结果行时必须返回 false")
	}
	rawEchoOnly := "Select model\nproviderB/model-x\n\nAnthropic\n> Claude Sonnet 4\nenter select · esc close"
	if opencodePickerMatchesTarget(rawEchoOnly, "providerB/model-x") {
		t.Fatal("无 Search 前缀但顶部输入行回显 targetSlug、下方无匹配结果时必须返回 false")
	}
	wrongCursorRow := `
  Select model
  Search: model-x

  providerA
  > Model X
  providerB
    Model X
  enter select · esc close`
	if opencodePickerMatchesTarget(wrongCursorRow, "providerB/model-x") {
		t.Fatal("光标落在 providerA/Model X 上时，目标 providerB/model-x 必须返回 false")
	}
	rightCursorRow := `
  Select model
  Search: providerB/model-x

  providerB
  > Model X
  enter select · esc close`
	if !opencodePickerMatchesTarget(rightCursorRow, "providerB/model-x") {
		t.Fatal("光标落在 providerB 分组下的 Model X 上时应返回 true")
	}
	rightANSIRow := "Select model\nSearch: providerB/model-x\n\nproviderB\n  \x1b[7mModel X\x1b[27m\nenter select · esc close"
	if !opencodePickerMatchesTarget(rightANSIRow, "providerB/model-x") {
		t.Fatal("ANSI 高亮落在 providerB 分组下的 Model X 上时应返回 true")
	}

	// 3. opencodeFooterMatchesRequest：综合核验模型与 effort
	if !s.opencodeFooterMatchesRequest(opencodeRealPaneIdle, "google-ai-plan/gemini-4-neon", "xhigh") {
		t.Fatal("匹配真实底栏模型与 xhigh 档位应返回 true")
	}
	if s.opencodeFooterMatchesRequest(opencodeRealPaneIdle, "google-ai-plan/gemini-4-neon", "high") {
		t.Fatal("effort 不一致（high vs xhigh）必须返回 false")
	}
	if s.opencodeFooterMatchesRequest(opencodeRealPaneIdle, "providerA/model-x", "xhigh") {
		t.Fatal("模型不一致必须返回 false")
	}
	if !s.opencodeFooterMatchesRequest(opencodeRealPaneIdle, "default", "xhigh") {
		t.Fatal("reqModel=default 且 effort 匹配应返回 true")
	}
	if s.opencodeFooterMatchesRequest(opencodeRealPaneIdle, "default", "low") {
		t.Fatal("reqModel=default 但 effort 不匹配必须返回 false")
	}
	ambigPane := "  ┃\n  ┃  Ask anything…\n  ┃\n  ┃  Build · Model X · high\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  ~/ws  ctrl+p commands"
	if s.opencodeFooterMatchesRequest(ambigPane, "providerA/model-x", "high") {
		t.Fatal("双 provider 共享 model-x 时，纯展示名底栏对 opencodeFooterMatchesRequest 必须返回 false")
	}
	contradictPane := "  ┃\n  ┃  Ask anything…\n  ┃\n  ┃  Build · providerB/model-x · high\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  ~/ws  ctrl+p commands"
	if s.opencodeFooterMatchesRequest(contradictPane, "providerA/model-x", "high") {
		t.Fatal("矛盾 provider 底栏对 opencodeFooterMatchesRequest 必须返回 false")
	}

	// 4. 模型变体后缀区分（gpt-5 vs gpt-5-mini）与重叠 provider 名称消歧（google vs google-ai-plan）
	s.opencodeCat.models = append(s.opencodeCat.models, "openai/gpt-5", "openai/gpt-5-mini", "google/gemini-4-neon")
	if s.opencodeFooterMatchesSlug("openai/gpt-5-mini", "openai/gpt-5") {
		t.Fatal("openai/gpt-5-mini 绝不能匹配 openai/gpt-5")
	}
	if s.opencodeFooterMatchesSlug("GPT-5 Mini", "openai/gpt-5") {
		t.Fatal("展示名 GPT-5 Mini 绝不能匹配 openai/gpt-5")
	}
	if !s.opencodeFooterMatchesSlug("GPT-5 Mini", "openai/gpt-5-mini") {
		t.Fatal("展示名 GPT-5 Mini 应匹配 openai/gpt-5-mini")
	}
	if s.opencodeFooterMatchesSlug("Gemini 4 Neon Google AI Ultra plan", "google/gemini-4-neon") {
		t.Fatal("重叠 provider 名称：带 Google AI Ultra plan 的展示名绝不能误匹配更短的 google/gemini-4-neon")
	}
	if !s.opencodeFooterMatchesSlug("Gemini 4 Neon Google AI Ultra plan", "google-ai-plan/gemini-4-neon") {
		t.Fatal("重叠 provider 名称：更具体的 google-ai-plan/gemini-4-neon 必须匹配")
	}

	// 5. 目录已拉取时 seedOpencodeModelPref / opencodeResolve 必须拒绝不存在或仅残留于 recent/favorite 的已下线显式 provider/model
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	if err := os.MkdirAll(filepath.Join(stateHome, "opencode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateHome, "opencode", "model.json"),
		[]byte(`{"recent":[{"providerID":"providerA","modelID":"retired-model"},{"providerID":"providerA","modelID":"model-x"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.opencodeResolve("providerA/retired-model"); ok {
		t.Fatal("目录已加载时，即使 retired-model 残留在 model.json recent 中，opencodeResolve 也必须拒绝")
	}
	if err := s.seedOpencodeModelPref("providerA/retired-model", "high"); err == nil {
		t.Fatal("目录已加载时，seedOpencodeModelPref 必须拒绝残留于 recent 的已下线 providerA/retired-model")
	}

	// 6. verifyOpencodeActiveModel 绝不能把全局共享的 model.json recent[0] 当作独立证据放行多 provider 歧义展示名
	if err := os.WriteFile(filepath.Join(stateHome, "opencode", "model.json"),
		[]byte(`{"recent":[{"providerID":"providerA","modelID":"model-x"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if s.verifyOpencodeActiveModel(ambigPane, "", "providerA/model-x") {
		t.Fatal("共享 model.json recent[0] 不能放行多 provider 歧义展示名，verifyOpencodeActiveModel 必须返回 false")
	}
	unambigPane := "  ┃\n  ┃  Ask anything…\n  ┃\n  ┃  Build · Model X providerA · high\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  ~/ws  ctrl+p commands"
	if !s.verifyOpencodeActiveModel(unambigPane, "", "providerA/model-x") {
		t.Fatal("含明确 providerA 的无歧义底栏应通过 verifyOpencodeActiveModel")
	}

	// 7. OpenCode 权限误判回归：.bashrc 普通 Yes/No 提问绝不能标为 Approve；未知状态窗格不视为明确空闲
	bashrcDlg := "Update .bashrc?\n> 1. Yes\n  2. No\nenter confirm · esc cancel"
	if d, ok := parseOpencodeDialog(bashrcDlg); !ok || d.Approve != 0 {
		t.Fatalf(".bashrc 普通确认框绝不能设置 Approve，实际 ok=%v dlg=%+v", ok, d)
	}
	if opencodeIdlePane("some output without composer or busy bar\nline 2") {
		t.Fatal("状态未知（indeterminate）窗格绝不能被 opencodeIdlePane 视为空闲")
	}
	if !opencodeIdlePane(opencodeRealPaneIdle) {
		t.Fatal("真实空闲窗格应被 opencodeIdlePane 识别为空闲")
	}
}

func TestOpencodeInterruptBehavior(t *testing.T) {
	// 用可脚本化的假 tmux 校验 interruptOpencode 的 4 条真实行为路径：
	// 1. 窄屏空闲会话（无 ctrl+p / 无 Ask anything、但输入框+底栏可见且 DB 空闲）直接返回 nil，不发 Escape；
	// 2. 正在运行的会话：第 1 次 Escape 出现 "esc again to interrupt"，第 2 次 Escape 停止并清理恢复到空输入框里的残余文本；
	// 3. 中断前已有用户草稿（或被弹窗遮挡）时绝不发送 C-u；
	// 4. 无法识别输入框的 indeterminate 窗格绝不提前返回 nil，补发 2 次 Escape 后超时报错。
	makeFakeTmux := func(t *testing.T, panes []string) (bin string, keysLog string) {
		t.Helper()
		dir := t.TempDir()
		for i, p := range panes {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("pane-%d.txt", i)), []byte(p), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		stateFile := filepath.Join(dir, "idx.txt")
		_ = os.WriteFile(stateFile, []byte("0"), 0o600)
		keysLog = filepath.Join(dir, "keys.log")
		bin = filepath.Join(dir, "fake-tmux.sh")
		script := fmt.Sprintf(`#!/bin/sh
STATE=%s
KEYS=%s
DIR=%s
MAX=%d
if [ "$1" = "copy-mode" ]; then
  while [ $# -gt 0 ] && [ "$1" != ";" ]; do shift; done
  if [ "$1" = ";" ]; then shift; fi
fi
case "$1" in
  capture-pane)
    idx=$(cat "$STATE")
    cat "$DIR/pane-$idx.txt"
    ;;
  send-keys)
    shift
    while [ "$1" = "-t" ] || [ "$1" = "-l" ]; do
      if [ "$1" = "-t" ]; then shift 2; else shift; fi
    done
    printf '%%s\n' "$*" >> "$KEYS"
    idx=$(cat "$STATE")
    if [ "$idx" -lt "$MAX" ]; then
      echo $((idx + 1)) > "$STATE"
    fi
    ;;
esac
`, shq(stateFile), shq(keysLog), shq(dir), len(panes)-1)
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return bin, keysLog
	}

	ocDir := filepath.Join(t.TempDir(), "opencode")
	db, _ := opencodeTestV2DB(t, ocDir)
	now := time.Now().UnixMilli()
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, time_created, time_updated, time_busy, time_idle) VALUES ('ses_idle_narrow', '/ws/proj', '窄屏空闲', ?, ?, ?, ?)`, now-5000, now-1000, now-4000, now-2000)

	// 1. 窄屏空闲会话（隐藏了 ctrl+p commands 且无 Ask anything 占位符，但输入框+底栏可见且 DB 空闲）
	narrowIdle := "  ┃\n  ┃  \n  ┃  Build · Gemini 4 Neon · xhigh\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  ~/ws/proj  27.2K (3%)"
	bin1, log1 := makeFakeTmux(t, []string{narrowIdle})
	s1 := &Server{
		cfg:    &Config{OpencodeDir: ocDir, TmuxBin: bin1},
		status: newStatusStore(t.TempDir()),
	}
	s1.status.update("oc-narrow", true, func(a *agentState) {
		*a = agentState{Agent: agentOpencode, SessionID: "ses_idle_narrow", Status: "idle"}
	})
	if err := s1.interruptOpencode("oc-narrow"); err != nil {
		t.Fatalf("窄屏空闲会话应直接返回 nil，实际 err=%v", err)
	}
	if b, _ := os.ReadFile(log1); len(b) > 0 {
		t.Fatalf("窄屏空闲会话不应发送任何按键，实际发送:\n%s", string(b))
	}

	// 2. 运行中会话：第 1 次 Escape 出现 again 提示 -> 第 2 次 Escape 停止并还原提示词 -> C-u 清空
	busyPane := "  ┃\n  ┃  Ask anything…\n  ┃  Build · Gemini 4 Neon · xhigh\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  ~/ws/proj  esc to interrupt"
	againPane := "  ┃\n  ┃  Ask anything…\n  ┃  Build · Gemini 4 Neon · xhigh\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  ~/ws/proj  esc again to interrupt"
	restoredIdle := "  ┃\n  ┃  restored unsent prompt\n  ┃  Build · Gemini 4 Neon · xhigh\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  ~/ws/proj  ctrl+p commands"
	bin2, log2 := makeFakeTmux(t, []string{busyPane, againPane, restoredIdle, opencodeRealPaneIdle})
	s2 := &Server{cfg: &Config{OpencodeDir: ocDir, TmuxBin: bin2}, status: newStatusStore(t.TempDir())}
	if err := s2.interruptOpencode("oc-busy"); err != nil {
		t.Fatalf("双击 Escape 正常中断应成功，实际 err=%v", err)
	}
	sent2 := string(mustReadFile(t, log2))
	if strings.Count(sent2, "Escape") != 2 || !strings.Contains(sent2, "C-u") {
		t.Fatalf("预期发送 2 次 Escape 与 1 次 C-u 清理还原文本，实际:\n%s", sent2)
	}

	// 3. 中断前输入框已有用户草稿：绝不能发送 C-u 清掉草稿
	busyWithDraft := "  ┃\n  ┃  my unfinished draft\n  ┃  Build · Gemini 4 Neon · xhigh\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  ~/ws/proj  esc to interrupt"
	idleWithDraft := "  ┃\n  ┃  my unfinished draft\n  ┃  Build · Gemini 4 Neon · xhigh\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  ~/ws/proj  ctrl+p commands"
	bin3, log3 := makeFakeTmux(t, []string{busyWithDraft, againPane, idleWithDraft})
	s3 := &Server{cfg: &Config{OpencodeDir: ocDir, TmuxBin: bin3}, status: newStatusStore(t.TempDir())}
	if err := s3.interruptOpencode("oc-draft"); err != nil {
		t.Fatalf("带草稿中断应成功，实际 err=%v", err)
	}
	sent3 := string(mustReadFile(t, log3))
	if strings.Contains(sent3, "C-u") {
		t.Fatalf("中断前已有用户草稿时绝不能发送 C-u，实际:\n%s", sent3)
	}

	// 4. 无法识别输入框的 indeterminate 窗格：绝不提前返回 nil，必须补发 2 次 Escape 并超时失败
	indetPane := "random terminal output\nwithout composer or footer"
	bin4, log4 := makeFakeTmux(t, []string{indetPane})
	s4 := &Server{cfg: &Config{OpencodeDir: ocDir, TmuxBin: bin4}, status: newStatusStore(t.TempDir())}
	if err := s4.interruptOpencode("oc-indet"); err == nil {
		t.Fatal("indeterminate 窗格绝不能静默返回 nil")
	}
	sent4 := string(mustReadFile(t, log4))
	if strings.Count(sent4, "Escape") != 2 {
		t.Fatalf("indeterminate 窗格应尝试发送 2 次 Escape 再 fail-closed，实际:\n%s", sent4)
	}
}

// 展示名词序和 modelID 不同的自定义提供方（cch/deepseek-flash-v4.1 → "DeepSeek V4.1 Flash CCH"）：
// 不能错配到名字更像的 opencode-go/deepseek-v4.1-flash。底栏和选择器文字取自真实的 OpenCode v2.5.1
func TestOpencodeDisplayNameProvider(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	dir := t.TempDir()
	db, _ := opencodeTestV2DB(t, dir)
	s := &Server{cfg: &Config{OpencodeDir: dir, OpencodeBin: "opencode"}}
	s.opencodeCat.models = []string{
		"opencode-go/deepseek-v4.1-flash", "opencode-go/deepseek-v4.1-flash-fast", "opencode-go/glm-5.4",
		"cch/deepseek-flash-v4.1", "google-ai-plan/gemini-4-neon", "opencode/deepseek-v4.1-flash-free",
		"deepseek/deepseek-v4.1-flash", "openrouter/anthropic/claude-sonnet-4",
	}
	s.opencodeCat.fetched = time.Now()

	for display, want := range map[string]string{
		"DeepSeek V4.1 Flash CCH":                    "cch/deepseek-flash-v4.1",
		"DeepSeek V4.1 Flash DeepSeek":               "deepseek/deepseek-v4.1-flash",
		"DeepSeek V4.1 Flash 1214 OpenCode Go":       "opencode-go/deepseek-v4.1-flash",
		"DeepSeek V4.1 Flash 1214 Fast OpenCode Go":  "opencode-go/deepseek-v4.1-flash-fast",
		"DeepSeek V4.1 Flash 1214 Free OpenCode API": "opencode/deepseek-v4.1-flash-free",
		"Gemini 4 Neon Google AI Ultra plan":         "google-ai-plan/gemini-4-neon",
		"Claude Sonnet 4 OpenRouter":                 "openrouter/anthropic/claude-sonnet-4",
	} {
		slug, _, ok := s.opencodeResolve(display)
		if !ok || slug != want || !s.opencodeFooterNamesModel(display, slug) {
			t.Errorf("%q 应对到 %s，实际 %q（ok=%v）", display, want, slug, ok)
		}
	}
	if s.opencodeFooterNamesModel("DeepSeek V4.1 Flash My Relay", "opencode-go/deepseek-v4.1-flash") {
		t.Error("没点名任何已知 provider 的展示名不能算明确指向")
	}

	// 启动后核验：指定 cch 起来的对话要认得出，别家的同名模型和 cch 的变体不能放过
	footer := func(model string) string {
		return "  ┃\n  ┃\n  ┃\n  ┃  Build · " + model + " · max\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n  /tmp/proj                 34.7K (3%)  ctrl+p commands\n"
	}
	if !s.opencodeFooterMatchesRequest(footer("DeepSeek V4.1 Flash CCH"), "cch/deepseek-flash-v4.1", "max") {
		t.Error("底栏显示 CCH 时应认得出 cch/deepseek-flash-v4.1")
	}
	if s.opencodeFooterMatchesRequest(footer("DeepSeek V4.1 Flash CCH"), "opencode-go/deepseek-v4.1-flash", "") {
		t.Error("底栏显示 CCH 时不能当成 opencode-go")
	}
	if s.opencodeFooterMatchesRequest(footer("DeepSeek V4.1 Flash Pro CCH"), "cch/deepseek-flash-v4.1", "") {
		t.Error("底栏多出 Pro 时不能当成 cch/deepseek-flash-v4.1")
	}

	// 整条探测：底栏明确时跟底栏走，认不出提供方时以会话库为准
	cwd := t.TempDir()
	now := time.Now().UnixMilli()
	opencodeExec(t, db, `INSERT INTO session_v2 (id, directory, title, model, time_created, time_updated) VALUES (?,?,?,?,?,?)`,
		"ses_cch", cwd, "cch 会话", `{"id":"deepseek-flash-v4.1","providerID":"cch","variant":"max"}`, now, now)
	paneFile := filepath.Join(t.TempDir(), "pane")
	bin := filepath.Join(t.TempDir(), "fake-tmux")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncase \"$*\" in *capture-pane*) cat '"+paneFile+"';; esac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.cfg.TmuxBin = bin
	for display, want := range map[string]string{
		"DeepSeek V4.1 Flash CCH":              "cch/deepseek-flash-v4.1",
		"DeepSeek V4.1 Flash My Relay":         "cch/deepseek-flash-v4.1",         // 提供方名认不出：不猜，用会话库的
		"DeepSeek V4.1 Flash 1214 OpenCode Go": "opencode-go/deepseek-v4.1-flash", // 刚在终端里切过去、还没发消息
	} {
		if err := os.WriteFile(paneFile, []byte(footer(display)), 0o600); err != nil {
			t.Fatal(err)
		}
		p := s.probeOpencode(0, &TmuxSession{Name: "oc"}, agentState{Agent: agentOpencode, SessionID: "ses_cch", Cwd: cwd}, map[string]bool{})
		if p.SessionID != "ses_cch" || p.Model != want || p.Effort != "max" {
			t.Errorf("底栏 %q：应为 %s max，实际会话 %q 模型 %q %q", display, want, p.SessionID, p.Model, p.Effort)
		}
	}
}
