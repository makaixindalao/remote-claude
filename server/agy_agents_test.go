package main

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// agy 1.5.30：命令结果的新样子、只出给人看的错、子代理 / 后台命令、子代理要批准的那张卡、自动续接

// errStep：报错的那一步。show = should_show_user（agy 自己还在重试的不设）
func errStep(sec int64, msg string, show bool) *pbw {
	m := pb().msg(pbErrMsgDetails, pb().str(pbErrShort, msg))
	if show {
		m.num(pbErrMsgShow, 1)
	}
	return pb().num(pbStepType, agyStepError).num(pbStepStatus, agyStDone).msg(pbStepMeta, stepMeta(sec, nil)).msg(pbStepErrMsg, m)
}

// waitingStep：要你批准运行 cmd 的那一步（WAITING，requested_interaction.permission）
func waitingStep(sec int64, id, cmd string) *pbw {
	call := pb().str(pbCallID, id).str(pbCallName, "run_command").str(pbCallArgs, `{"CommandLine":`+mustString(cmd)+`}`)
	perm := pb().msg(1, pb().str(1, "command").str(2, cmd)).str(2, cmd)
	return pb().num(pbStepType, agyStepGeneric).num(pbStepStatus, agyStWaiting).msg(pbStepMeta, stepMeta(sec, call)).
		msg(pbStepInteraction, pb().msg(21, perm))
}

// summariesDB：照 1.5.30 的表结构建 conversation_summaries（带 agent_name）
func summariesDB(t *testing.T, agyDir string) *sql.DB {
	t.Helper()
	must(t, os.MkdirAll(filepath.Join(agyDir, "conversations"), 0o755))
	db, err := sql.Open("sqlite", filepath.Join(agyDir, "conversation_summaries.db"))
	must(t, err)
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec("CREATE TABLE `conversation_summaries` (`conversation_id` text,`title` text NOT NULL DEFAULT \"\",`preview` text NOT NULL DEFAULT \"\",`step_count` integer NOT NULL DEFAULT 0,`last_modified_time` datetime NOT NULL,`workspace_uris` text NOT NULL,`status` text NOT NULL DEFAULT \"\",`agent_name` text NOT NULL DEFAULT \"\",`parent_conversation_id` text NOT NULL DEFAULT \"\",`nesting_depth` integer NOT NULL DEFAULT 0,PRIMARY KEY (`conversation_id`))")
	must(t, err)
	return db
}

func putSummary(t *testing.T, db *sql.DB, id, cwd, status, agent, parent string) {
	t.Helper()
	depth := 0
	if parent != "" {
		depth = 1
	}
	_, err := db.Exec("INSERT OR REPLACE INTO conversation_summaries (conversation_id, title, step_count, last_modified_time, workspace_uris, status, agent_name, parent_conversation_id, nesting_depth) VALUES (?,?,?,?,?,?,?,?,?)",
		id, "t-"+id[:4], 3, time.Now().UTC().Format("2006-01-02 15:04:05.000000+00:00"), `["file://`+cwd+`"]`, status, agent, parent, depth)
	must(t, err)
}

func TestAgyCommandOutput(t *testing.T) {
	for _, c := range []struct {
		what, in string
		out      string
		isErr    bool
	}{
		{"1.5.30 成功", "Command exited with code 0.\n\nCommand output:\na.txt\nb.txt", "a.txt\nb.txt", false},
		{"没有输出", "Command exited with code 0.\n\nNo output from the command.", "", false},
		{"退出码", "Command exited with code 2.\n\nCommand output:\nls: x: No such file", "ls: x: No such file\n（退出码 2）", true},
		{"后台跑完的", "Duration: 27m58s\nCommand exited with code 0.\n\nCommand output:\nbg-done", "bg-done", false},
		{"被终止", "Command was terminated by signal or canceled.\n\nCommand output:\npartial", "partial\n（命令被终止了）", true},
		{"沙箱", "Command exited with code 1.\n\nThere were sandbox errors while running this command. Retry with BypassSandbox if needed.\n\nCommand output:\nOperation not permitted",
			"Operation not permitted\n（在沙箱里跑的，报了沙箱错误）\n（退出码 1）", true},
		{"太长截断", "The tool's output was truncated due to being too long. You can find the full output in a file at file:///Users/x/.gemini/antigravity-cli/brain/c/steps/9/output.txt.\n\nHere is a preview with the middle of the output truncated:\nCommand exited with code 0.\n\nCommand output:\nhead\n...\ntail",
			"（输出太长，中间截掉了一段；全文在 /Users/x/.gemini/antigravity-cli/brain/c/steps/9/output.txt）\nhead\n...\ntail", false},
		{"1.5.14 的", "Created At: 2026-11-21T17:18:41+08:00\nCompleted At: 2026-11-21T17:18:42+08:00\nCommand exited with code 0.\n\nCommand output:\nok\r\n", "ok\n", false},
	} {
		st := agyStep{status: agyStDone, pb: pbParse(toolStep(agyStDone, "c", "run_command", `{}`, c.in).b)}
		out, isErr := agyResult(st)
		if out != c.out || isErr != c.isErr {
			t.Errorf("%s：得到 %q %v，该是 %q %v", c.what, out, isErr, c.out, c.isErr)
		}
	}
	// 别的工具的结果：老版本前面那两行时间去掉
	st := agyStep{status: agyStDone, pb: pbParse(toolStep(agyStDone, "c", "read_file", `{}`, "Created At: x\nCompleted At: y\nfile body").b)}
	if out, _ := agyResult(st); out != "file body" {
		t.Errorf("时间那两行：%q", out)
	}
}

// agy 自己重试着的错（流断了、503）不出「出错了」；重试完了还不行的、额度用完的出
func TestAgyErrorShown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	db := agyTestDB(t, path)
	putStep(t, db, 0, userStep("改一下"))
	putStep(t, db, 1, errStep(1795239742, "API error (attempt 1): stream reading error: unexpected EOF", false))
	putStep(t, db, 2, plannerStep(agyStDone, "", "改好了"))
	putStep(t, db, 3, errStep(1795239750, "RESOURCE_EXHAUSTED (code 429): Individual quota reached.", true))
	es, _, err := readAgyEntries(path, 0)
	must(t, err)
	got := strings.Join(blocksOf(es), "\n")
	if strings.Contains(got, "unexpected EOF") || !strings.Contains(got, "note:text:出错了：RESOURCE_EXHAUSTED (code 429): Individual quota reached.") {
		t.Fatalf("%s", got)
	}
	tail := agyTail(path, 12)
	if _, e := agyLastError(tail[:2]); e != "" {
		t.Fatalf("自己重试着的不算出错：%q", e)
	}
	if st, e := agyLastError(tail); !strings.Contains(e, "quota") || st.at() != 1795239750000 {
		t.Fatalf("%q %d", e, st.at())
	}
}

func TestAgyToolMapping(t *testing.T) {
	for _, c := range []struct{ name, args, want, wantIn string }{
		{"edit_file", `{"Path":"/a/b.go","Target":"x := 1","Replacement":"x := 2","toolSummary":"改"}`, "Edit", `{"file_path":"/a/b.go","new_string":"x := 2","old_string":"x := 1"}`},
		{"edit_file", `{"Path":"/a/b.go","Edits":[{"Target":"a","Replacement":"b"},{"Target":"c","Replacement":"d"}]}`, "MultiEdit",
			`{"edits":[{"new_string":"b","old_string":"a"},{"new_string":"d","old_string":"c"}],"file_path":"/a/b.go"}`},
		{"update_steps", `{"steps":[{"status":"done","title":"读代码"},{"status":"in_progress","title":"改"},{"status":"pending","title":"测"},{"status":"skipped","title":"发"},{"status":"failed","title":"部署"}]}`, "TodoWrite",
			`{"todos":[{"content":"读代码","status":"completed"},{"content":"改","status":"in_progress"},{"content":"测","status":"pending"},{"content":"发（跳过）","status":"completed"},{"content":"部署（失败）","status":"pending"}]}`},
		{"invoke_subagent", `{"Prompt":"写 a.txt","Role":"Writer A","TypeName":"self","toolSummary":"Spawn"}`, "Task", `{"description":"Writer A","prompt":"写 a.txt","subagent_type":"self"}`},
		{"run_command", `{"CommandLine":"rm -rf build","BypassSandbox":true}`, "Bash", `{"bypass_sandbox":true,"command":"rm -rf build"}`},
	} {
		n, in := agyTool(c.name, json.RawMessage(c.args))
		if n != c.want || string(in) != c.wantIn {
			t.Errorf("%s：%s %s", c.name, n, in)
		}
	}
	// 改文件的能算出改了哪些行（和 Claude 的 Edit 一样）
	n, in := agyTool("edit_file", json.RawMessage(`{"Path":"/a/b.go","Target":"x := 1","Replacement":"x := 2"}`))
	if fc := fileChanges(n, in, false); len(fc) != 1 {
		t.Errorf("改动：%+v", fc)
	}
}

const (
	agyParentID = "990a468c-004a-44b8-9408-6cd8a6c6b2a7"
	agyChildA   = "f98cb41d-177c-4e10-bd06-f85afb1ded15"
	agyChildB   = "0f834081-6462-4710-91ec-c65fe8b754dc"
)

// agySubRig：一个主会话（派了两个子代理、一条命令转到了后台）和两个子代理的会话库
type agySubRig struct {
	s              *Server
	sum            *sql.DB
	parent, a, b   *sql.DB
	root, parentDB string
}

func newAgySubRig(t *testing.T) *agySubRig {
	root, agyDir := t.TempDir(), t.TempDir()
	g := &agySubRig{root: root, sum: summariesDB(t, agyDir)}
	g.s = &Server{cfg: &Config{AgyDir: agyDir, Root: root}}
	conv := filepath.Join(agyDir, "conversations")
	g.parentDB = filepath.Join(conv, agyParentID+".db")
	g.parent = agyTestDB(t, g.parentDB)
	g.a = agyTestDB(t, filepath.Join(conv, agyChildA+".db"))
	g.b = agyTestDB(t, filepath.Join(conv, agyChildB+".db"))
	putSummary(t, g.sum, agyParentID, root, "CASCADE_RUN_STATUS_IDLE", "", "")
	putSummary(t, g.sum, agyChildA, root, "CASCADE_RUN_STATUS_RUNNING", "self", agyParentID)
	putSummary(t, g.sum, agyChildB, root, "CASCADE_RUN_STATUS_IDLE", "self", agyParentID)

	putStep(t, g.parent, 0, userStep("派两个子代理，再后台跑个 sleep"))
	bg := toolStep(agyStRunning, "call_bg", "run_command", `{"CommandLine":"sleep 40 && echo bg-done","toolSummary":"Sleep"}`, "")
	bg.msg(pbStepTask, pb().str(pbTaskID, agyParentID+"/task-1").str(pbTaskCommand, "sleep 40 && echo bg-done").str(pbTaskTitle, "Sleep").msg(pbTaskBgAt, ts(1795239745)))
	putStep(t, g.parent, 1, bg)
	created := func(id string) string {
		return "Created the following subagent:\n{\n  \"conversationId\": \"" + id + "\",\n  \"logAbsoluteUri\": \"file:///x\",\n  \"workspaceUris\": [\"file:///w\"]\n}"
	}
	putStep(t, g.parent, 2, toolStep(agyStDone, "call_a", "invoke_subagent", `{"Prompt":"写 a.txt","Role":"Writer A","TypeName":"self"}`, created(agyChildA)))
	putStep(t, g.parent, 3, toolStep(agyStDone, "call_b", "invoke_subagent", `{"Prompt":"写 b.txt","Role":"Writer B","TypeName":"self"}`, created(agyChildB)))
	putStep(t, g.parent, 4, plannerStep(agyStDone, "", "派出去了，等它们。"))

	putStep(t, g.a, 0, userStep("写 a.txt"))
	putStep(t, g.a, 1, plannerStep(agyStDone, "", "这就写"))
	putStep(t, g.b, 0, userStep("写 b.txt"))
	putStep(t, g.b, 1, plannerStep(agyStDone, "", "写好了"))
	return g
}

func TestAgySubagents(t *testing.T) {
	g := newAgySubRig(t)
	var r agyReader
	steps, err := agySteps(g.parentDB, 0)
	must(t, err)
	es := r.steps(steps)
	got := strings.Join(blocksOf(es), "\n")
	if !strings.Contains(got, `assistant:tool_use:Task:{"description":"Writer A","prompt":"写 a.txt","subagent_type":"self"}`) ||
		!strings.Contains(got, "user:tool_result:已派出子代理，会话 ID "+agyChildA) {
		t.Fatalf("%s", got)
	}
	if sub := r.subs["call_a"]; sub == nil || sub.role != "Writer A" || sub.typ != "self" || len(sub.convs) != 1 || sub.convs[0] != agyChildA {
		t.Fatalf("派出去的：%+v", r.subs)
	}
	if bg, ok := r.bg[1]; !ok || bg.task != agyParentID+"/task-1" || bg.command != "sleep 40 && echo bg-done" || bg.at != 1795239741000 {
		t.Fatalf("后台命令：%+v", r.bg)
	}

	// 对话页上「后台在跑的」：还在跑的子代理（B 已经停了）和后台命令
	tasks := g.s.agyTasks(&r, agyParentID, 0)
	if len(tasks) != 2 {
		t.Fatalf("%+v", tasks)
	}
	var sub, shell Subagent
	for _, a := range tasks {
		if a.Kind == "shell" {
			shell = a
		} else {
			sub = a
		}
	}
	if sub.ToolUseID != "call_a" || sub.AgentID != agyChildA || sub.Description != "Writer A" || sub.Type != "self" || !sub.Background || sub.Step != "这就写" {
		t.Fatalf("子代理：%+v", sub)
	}
	if shell.ToolUseID != "call_bg" || shell.Description != "Sleep" || shell.Step != "sleep 40 && echo bg-done" {
		t.Fatalf("后台命令：%+v", shell)
	}

	// 主会话闲着、子代理在跑：后台运行中
	var p agentProbe
	g.s.agyConvState(&p, agyParentID, agyLive{where: "终端里"})
	if p.Status != "shell" {
		t.Fatalf("子代理在跑该是后台运行中：%+v", p.scanInfo)
	}

	// 子代理要你批准：等你，说清楚是哪个子代理、要跑什么
	putStep(t, g.a, 2, waitingStep(1795239760, "c9", "echo a > /tmp/a.txt"))
	p = agentProbe{}
	g.s.agyConvState(&p, agyParentID, agyLive{where: "终端里"})
	if p.Status != "waiting" || p.Detail != "在终端里等你批准子代理（self）运行 echo a > /tmp/a.txt" {
		t.Fatalf("%+v", p.scanInfo)
	}
	if tasks := g.s.agyTasks(&r, agyParentID, 0); len(tasks) == 0 || tasks[0].Step != "等你批准运行 echo a > /tmp/a.txt" {
		t.Fatalf("%+v", tasks)
	}

	// 后台命令跑完了：那一步改成 DONE，列表里去掉
	putStep(t, g.parent, 1, toolStep(agyStDone, "call_bg", "run_command", `{"CommandLine":"sleep 40 && echo bg-done"}`, "Duration: 40s\nCommand exited with code 0.\n\nCommand output:\nbg-done"))
	steps, err = agySteps(g.parentDB, r.next)
	must(t, err)
	r.steps(steps)
	if len(r.bg) != 0 {
		t.Fatalf("跑完了还在：%+v", r.bg)
	}
}

// 点开工具卡片 / 那一栏里的子代理：它自己的会话库
func TestAgySubagentLog(t *testing.T) {
	g := newAgySubRig(t)
	for _, q := range []string{"tool=call_b", "agent=" + agyChildB, "tool=agy:" + agyChildB, "agent=agy&id=x&tool=call_b"} {
		w := httptest.NewRecorder()
		g.s.writeAgent(w, httptest.NewRequest("GET", "/api/chats/x/agent?"+q, nil), agentAgy, "", g.parentDB, g.root)
		var out struct {
			AgentID string `json:"agentId"`
			Page    page   `json:"page"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.AgentID != agyChildB {
			t.Fatalf("%s：%d %s", q, w.Code, w.Body)
		}
		if got := strings.Join(blocksOf(out.Page.Entries), "\n"); got != "user:text:写 b.txt\nassistant:text:写好了" {
			t.Fatalf("%s：%s", q, got)
		}
	}
	w := httptest.NewRecorder()
	g.s.writeAgent(w, httptest.NewRequest("GET", "/api/chats/x/agent?tool=nope", nil), agentAgy, "", g.parentDB, g.root)
	if w.Code != 404 {
		t.Fatalf("没有的：%d", w.Code)
	}
}

// 子代理要你批准的那张卡（1.5.30 实测的样子，路径缩短了）
const agyPaneSubCard = `> Do exactly these steps, nothing else.
● Ran (sleep 40 && echo bg-done)
● Spawned 1 subagent (ctrl+o to expand)
  Launched the background command and the Echo Tester subagent. Waiting for both to finish.
 ┃ self needs approval for Bash
 ┃ ────────────────────────────────────────────────────────────────────────────────────────
 ┃
 ┃ ● Bash(echo hello-from-subagent > /tmp/ws/sub.txt)
 ┃
 ┃ ctrl+k approve · alt+j manage
──────────────────────────────────────────────────────────────────────────────────────────────
>
──────────────────────────────────────────────────────────────────────────────────────────────
  ● Agent(self: Echo Tester) · Gemini 4 Carbon  Blocked · Bash · 40s
──────────────────────────────────────────────────────────────────────────────────────────────
esc to cancel                                                    Gemini 4 Carbon · low · 1 subagent(s)
`

// alt+j 打开的子代理详情页
const agyPaneSubDetail = `  main › self
  ● running · Gemini 4 Carbon (Low) · 41s · 3 steps
  ID: f98cb41d-177c-4e10-bd06-f85afb1ded15
  ────────────────────────────────────────────────────────────
  Prompt
  Do only this and nothing else: run the shell command ` + "`echo hello-from-subagent > /tmp/ws/sub.txt`" + `
  and then send your result back to me.
  ────────────────────────────────────────────────────────────
  Tools
    Bash
  ────────────────────────────────────────────────────────────
  ⚠ Approval Required
    > Bash
      echo hello-from-subagent >
      /tmp/ws/sub.txt
      > 1. Yes, approve
        2. No, deny
  ────────────────────────────────────────────────────────────
  Trajectory — self (3 steps)
  ● Bash(echo hello-from-subagent > /tmp/ws/sub.txt) (ctrl+o to expand)
  ↑/↓ navigate · / select · enter confirm · esc cancel
esc to cancel                                                    Gemini 4 Carbon · low · 1 subagent(s)
`

// 主代理要批准的（1.5.30：最后一项和按键提示之间空着一行）
const agyPaneMainApprove = `● Ran (sleep 40 && echo bg-done)
Command
──────────────────────────────────────────────────────────────────────────────────────────────
Requesting permission for:
   sleep 40 && echo bg-done
Run this command?
> 1. Yes, run command
  2. Yes, and always allow in this conversation for commands that start with 'sleep'
  3. Yes, and always allow for commands that start with 'sleep' (Persist to settings.json)
  4. No, cancel

  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command
esc to cancel                                                                  Gemini 4 Carbon · low
`

func TestAgySubCard(t *testing.T) {
	ready, d := agyScreen(agyPaneSubCard)
	if !ready || d == nil {
		t.Fatalf("输入框照样能用，上面有张卡：%v %+v", ready, d)
	}
	if d.Kind != agySubKind || d.Title != "self needs approval for Bash" || d.Body != "echo hello-from-subagent > /tmp/ws/sub.txt" ||
		d.Approve != 1 || len(d.Options) != 2 || d.Options[1].Label != "No, deny" || d.ID == "" {
		t.Fatalf("%+v", d)
	}
	if !agySubsRe.MatchString(agyPaneSubCard) {
		t.Fatal("状态栏上的子代理数")
	}
	// 卡收掉了：没有对话框
	clean := strings.Replace(agyPaneSubCard, " ┃ self needs approval for Bash\n", "", 1)
	if _, d := agyScreen(clean); d != nil {
		t.Fatalf("不是那张卡的不认：%+v", d)
	}

	cursor, body, ok := agySubDetail(agyPaneSubDetail)
	if !ok || cursor != 0 || !sameText(body, d.Body) {
		t.Fatalf("详情页：%v %d %q", ok, cursor, body)
	}
	moved := strings.Replace(strings.Replace(agyPaneSubDetail, "      > 1. Yes", "        1. Yes", 1), "        2. No", "      > 2. No", 1)
	if cursor, _, ok := agySubDetail(moved); !ok || cursor != 1 {
		t.Fatalf("光标挪到第 2 项：%v %d", ok, cursor)
	}
	if _, _, ok := agySubDetail(agyPaneSubCard); ok {
		t.Fatal("主界面不是详情页")
	}
	// 详情页不当成选择列表（选项缩进得深）
	if ready, d := agyScreen(agyPaneSubDetail); ready || d != nil {
		t.Fatalf("%v %+v", ready, d)
	}

	ready, d = agyScreen(agyPaneMainApprove)
	if ready || d == nil || d.Kind != "" || d.Approve != 1 || len(d.Options) != 4 || !strings.Contains(d.Hint, "Navigate") {
		t.Fatalf("主代理的：%v %+v", ready, d)
	}
}

func TestAgyPlan(t *testing.T) {
	for _, c := range []struct {
		msg  string
		what string // 空 = 不续接
	}{
		{"UNAVAILABLE (code 503): The service is currently unavailable.", "服务端出错"},
		{"INTERNAL (code 500): Internal error encountered.", "服务端出错"},
		{"API error (attempt 3): stream reading error: unexpected EOF", "连接断了"},
		{"API error (attempt 3): request failed: Post \"https://x\": EOF", "连接断了"},
		{"There was a network issue connecting to the server, please try again.", "连接断了"},
		{"stream reading error: stream idle timeout (5m0s): context deadline exceeded", "连接断了"},
		{"RESOURCE_EXHAUSTED (code 429): No capacity available for model gemini-4-neon on the server", "模型满载"},
		{"The model API is currently overloaded and may experience intermittent errors.", "模型满载"},
		{"RESOURCE_EXHAUSTED (code 429): Individual quota reached. Please upgrade.", ""},
		{"RESOURCE_EXHAUSTED (code 429): 5-hour third-party usage limit reached.", ""},
		{"RESOURCE_EXHAUSTED (code 429): Third-party quota reached. Please switch models.", ""},
		{"NOT_FOUND (code 404): Requested entity was not found.", ""},
		{"agent executor error: generating and executing: A response attempt was blocked by content safety filters", ""},
		{"UNAUTHENTICATED (code 401): Request had invalid authentication credentials.", ""},
	} {
		p, ok := scanPlan(agentAgy, "", c.msg)
		if ok != (c.what != "") || p.what != c.what {
			t.Errorf("%q：%v %q，该是 %q", c.msg, ok, p.what, c.what)
		}
	}
}

// agy 出错停了：和 codex 一样排上续接，替你发「继续」；跑起来了接着等，做完了收掉
func TestAgyAutoRetry(t *testing.T) {
	g := newRetryRig(t, time.Minute)
	g.h.s.chats = g.h
	agyDir := t.TempDir()
	root := t.TempDir()
	g.h.s.cfg = &Config{TmuxBin: "false", AgyDir: agyDir, Root: root}
	sum := summariesDB(t, agyDir)
	const id = "7009c739-7f5f-4372-91b1-c8a5b8e6ca68"
	putSummary(t, sum, id, root, "CASCADE_RUN_STATUS_IDLE", "", "")
	db := agyTestDB(t, filepath.Join(agyDir, "conversations", id+".db"))
	now := time.Now().Unix()
	putStep(t, db, 0, userStep("修一下解析器"))
	putStep(t, db, 1, errStep(now, "UNAVAILABLE (code 503): The service is currently unavailable.", true))
	scan := func() agentState {
		t.Helper()
		g.h.s.agy = agyIndex{} // 会话目录按修改时间缓存，测试里一秒内改好几次
		p := agentProbe{Health: &AgentHealth{Level: "ok"}}
		p.scanInfo = scanInfo{Agent: agentAgy, Pid: 7, Status: "idle"}
		g.h.s.agyConvState(&p, id, agyLive{where: "终端里"})
		p.finish(&TmuxSession{Name: "ag-app"})
		g.h.s.codexScanned("ag-app", &p)
		a, _ := g.h.s.status.get("ag-app")
		return a
	}
	a := scan()
	info := g.h.retryInfo("ag-app")
	if a.Status != "error" || info == nil || info.Attempt != 1 || info.What != "服务端出错" {
		t.Fatalf("%+v %+v", a, info)
	}
	scan()
	if info := g.h.retryInfo("ag-app"); info == nil || info.Attempt != 1 {
		t.Fatalf("同一次错扫两遍不重复数：%+v", info)
	}
	g.h.retryNow("ag-app")
	if g.sends() != 1 || !strings.Contains(g.texts[0], "继续") {
		t.Fatalf("%d %q", g.sends(), g.texts)
	}
	// 发的那句开始跑了（时间比出错的那一步晚）
	later := func(st *pbw) *pbw { return st.msg(pbStepMeta, pb().msg(pbMetaCreated, ts(now+5))) }
	putStep(t, db, 2, userStep(g.texts[0]))
	putStep(t, db, 3, later(plannerStep(agyStRunning, "接着看", "")))
	putSummary(t, sum, id, root, "CASCADE_RUN_STATUS_RUNNING", "", "")
	if a := scan(); a.Status != "running" {
		t.Fatalf("%+v", a)
	}
	// 做完了：这一串收掉
	putStep(t, db, 3, later(plannerStep(agyStDone, "", "修好了")))
	putSummary(t, sum, id, root, "CASCADE_RUN_STATUS_IDLE", "", "")
	if a := scan(); a.Status != "done" && a.Status != "idle" {
		t.Fatalf("%+v", a)
	}
	if info := g.h.retryInfo("ag-app"); info != nil {
		t.Fatalf("做完了还在等：%+v", info)
	}
	// 额度用完的不续接
	putStep(t, db, 4, userStep("再来"))
	putStep(t, db, 5, errStep(time.Now().Unix()+1, "RESOURCE_EXHAUSTED (code 429): Individual quota reached.", true))
	if a := scan(); a.Status != "error" || g.h.retryInfo("ag-app") != nil {
		t.Fatalf("%+v", a)
	}
}

// 系统消息：后台命令跑完的通知、子代理交回来的话、主代理派给子代理的活
func TestAgySystemNotes(t *testing.T) {
	sys := func(event, title string, agent *pbw) *pbw {
		m := pb().str(1, "[Message] …").msg(2, pb().str(1, title)).str(3, event)
		if agent != nil {
			m.msg(4, agent)
		}
		return pb().num(pbStepType, agyStepSystem).num(pbStepStatus, agyStDone).msg(pbStepMeta, stepMeta(1795239750, nil)).msg(pbStepSystem, m)
	}
	path := filepath.Join(t.TempDir(), "c.db")
	db := agyTestDB(t, path)
	putStep(t, db, 0, sys("task_notification", "Sleep and echo finished", nil))
	putStep(t, db, 1, sys("task_notification", "Long build was canceled", nil))
	putStep(t, db, 2, sys("agent_message", "Message from Writer A (self)", pb().str(1, "m1").str(3, agyChildA).str(4, "Ran `echo a` successfully.")))
	putStep(t, db, 3, sys("agent_message", "Message from Parent Agent", pb().str(1, "m2").str(3, agyParentID).str(4, "写 a.txt")))
	es, _, err := readAgyEntries(path, 0)
	must(t, err)
	want := "note:text:后台命令跑完了：Sleep and echo\nnote:text:后台命令被取消了：Long build\n" +
		"note:text:子代理 Writer A (self) 发来消息：Ran `echo a` successfully.\nnote:text:主代理派来的活：写 a.txt"
	if got := strings.Join(blocksOf(es), "\n"); got != want {
		t.Fatalf("%s", got)
	}
}

// 新版 agy 里子代理在 conversation_summaries.db 的 status 一直写 CASCADE_RUN_STATUS_IDLE：
// 仍要按子代理会话库的未完成步骤 / 一轮中途步骤 / subagents/*.json 元信息正确识别在跑与等批准，
// 同时过滤掉已结束、报错停下和已 KILLED 的子代理
func TestAgySubagentsIdleSummaryAndMeta(t *testing.T) {
	root, agyDir := t.TempDir(), t.TempDir()
	sum := summariesDB(t, agyDir)
	s := &Server{cfg: &Config{AgyDir: agyDir, Root: root}}
	conv := filepath.Join(agyDir, "conversations")
	metaDir := filepath.Join(agyDir, "brain", agyParentID, ".system_generated", "subagents")
	must(t, os.MkdirAll(metaDir, 0o755))

	const (
		cidGen    = "00a74986-b1a1-4f91-8ae1-aa0ab6812070" // summary=IDLE，库里正在 GENERATING
		cidMid    = "a49a124c-a83e-4f2c-a1b3-1a8e3f9e647b" // summary=IDLE，库里刚跑完工具（一轮中途）
		cidNew    = "11111111-2222-4333-8444-555555555555" // summary 里还没有，只写在 subagents/*.json，且并行里前一步 WAITING
		cidKilled = "22222222-2222-4333-8444-555555555555" // SUBAGENT_STATE_KILLED，即使库里留着 GENERATING 也不算
		cidDone   = "33333333-2222-4333-8444-555555555555" // summary=IDLE，最终回复 DONE
		cidErr    = "44444444-2222-4333-8444-555555555555" // summary=IDLE，可见报错停下
	)
	writeMeta := func(cid, typ, role, state string) {
		body := `{"conversationId":"` + cid + `","subagentDescriptor":{"typeName":"` + typ + `","role":"` + role + `"},"state":"` + state + `"}`
		must(t, os.WriteFile(filepath.Join(metaDir, cid+".json"), []byte(body), 0o600))
	}

	parentDB := agyTestDB(t, filepath.Join(conv, agyParentID+".db"))
	putSummary(t, sum, agyParentID, root, "CASCADE_RUN_STATUS_IDLE", "", "")
	putStep(t, parentDB, 0, userStep("并行派子代理"))
	putStep(t, parentDB, 1, plannerStep(agyStDone, "", "派好了，等它们。"))

	// 1. GENERATING（带 thinking）
	dbGen := agyTestDB(t, filepath.Join(conv, cidGen+".db"))
	putSummary(t, sum, cidGen, root, "CASCADE_RUN_STATUS_IDLE", "self", agyParentID)
	writeMeta(cidGen, "self", "Round 5 Announce Slot Fixer", "SUBAGENT_STATE_ALIVE")
	putStep(t, dbGen, 0, userStep("fix slot"))
	putStep(t, dbGen, 1, plannerStep(agyStGenerating, "Switching sticky bind triggers...", ""))

	// 2. 一轮中途刚跑完工具
	dbMid := agyTestDB(t, filepath.Join(conv, cidMid+".db"))
	putSummary(t, sum, cidMid, root, "CASCADE_RUN_STATUS_IDLE", "self", agyParentID)
	writeMeta(cidMid, "self", "Round 5 Admin Fixer", "SUBAGENT_STATE_ALIVE")
	putStep(t, dbMid, 0, userStep("fix admin"))
	putStep(t, dbMid, 1, toolStep(agyStDone, "c1", "run_command", `{"CommandLine":"go test ./..."}`, "ok"))

	// 3. 刚派出还没进 summaries，库里并行调用前一步 WAITING、后一步 DONE
	dbNew := agyTestDB(t, filepath.Join(conv, cidNew+".db"))
	writeMeta(cidNew, "research", "Security Auditor", "SUBAGENT_STATE_ALIVE")
	putStep(t, dbNew, 0, userStep("audit"))
	putStep(t, dbNew, 1, waitingStep(time.Now().Unix(), "cw", "rm -rf /tmp/x"))
	putStep(t, dbNew, 2, toolStep(agyStDone, "c2", "read_file", `{"Path":"/a.go"}`, "pkg"))

	// 4. 已 kill
	dbKill := agyTestDB(t, filepath.Join(conv, cidKilled+".db"))
	putSummary(t, sum, cidKilled, root, "CASCADE_RUN_STATUS_IDLE", "self", agyParentID)
	writeMeta(cidKilled, "self", "Killed Worker", "SUBAGENT_STATE_KILLED")
	putStep(t, dbKill, 0, plannerStep(agyStGenerating, "stuck", ""))

	// 5. 正常结束
	dbDone := agyTestDB(t, filepath.Join(conv, cidDone+".db"))
	putSummary(t, sum, cidDone, root, "CASCADE_RUN_STATUS_IDLE", "self", agyParentID)
	writeMeta(cidDone, "self", "Done Worker", "SUBAGENT_STATE_ALIVE")
	putStep(t, dbDone, 0, userStep("done"))
	putStep(t, dbDone, 1, plannerStep(agyStDone, "", "Completed fixes."))

	// 6. 可见报错结束
	dbErr := agyTestDB(t, filepath.Join(conv, cidErr+".db"))
	putSummary(t, sum, cidErr, root, "CASCADE_RUN_STATUS_IDLE", "self", agyParentID)
	writeMeta(cidErr, "self", "Errored Worker", "SUBAGENT_STATE_ALIVE")
	putStep(t, dbErr, 0, userStep("err"))
	putStep(t, dbErr, 1, errStep(time.Now().Unix(), "quota exceeded", true))

	var r agyReader
	tasks := s.agyTasks(&r, agyParentID, 0)
	byID := map[string]Subagent{}
	for _, tk := range tasks {
		byID[tk.AgentID] = tk
	}
	if len(byID) != 3 {
		t.Fatalf("应认出 3 个活跃子代理，实际 %d: %+v", len(byID), tasks)
	}
	if a := byID[cidGen]; a.Description != "Round 5 Announce Slot Fixer" || a.Step != "Switching sticky bind triggers..." {
		t.Fatalf("GENERATING 子代理不正确: %+v", a)
	}
	if a := byID[cidMid]; a.Description != "Round 5 Admin Fixer" || !strings.Contains(a.Step, "go test ./...") {
		t.Fatalf("一轮中途子代理不正确: %+v", a)
	}
	if a := byID[cidNew]; a.Description != "Security Auditor" || a.Type != "research" || a.Step != "等你批准运行 rm -rf /tmp/x" {
		t.Fatalf("仅在 subagents/*.json 里的等批准子代理不正确: %+v", a)
	}

	// 主会话扫描：因为 cidNew 在等批准，主会话状态应为 waiting
	var p agentProbe
	s.agyConvState(&p, agyParentID, agyLive{where: "终端里"})
	if p.Status != "waiting" || p.Detail != "在终端里等你批准子代理（research）运行 rm -rf /tmp/x" {
		t.Fatalf("子代理等批准时主会话应为 waiting: %+v", p.scanInfo)
	}

	// cidNew 完成后，剩下 2 个在跑的子代理：主会话状态应为 shell 且 Doing 写明 2 个子代理
	putStep(t, dbNew, 1, toolStep(agyStDone, "cw", "run_command", `{"CommandLine":"rm -rf /tmp/x"}`, "ok"))
	putStep(t, dbNew, 3, plannerStep(agyStDone, "", "Audit finished."))
	p = agentProbe{}
	s.agyConvState(&p, agyParentID, agyLive{where: "终端里"})
	if p.Status != "shell" || p.Doing != "2 个子代理在跑（Round 5 Announce Slot Fixer 等）" {
		t.Fatalf("2 个子代理在跑时主会话应为 shell: %+v doing=%q", p.scanInfo, p.Doing)
	}
}
