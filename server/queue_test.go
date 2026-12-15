package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 会话文件里的样子照抄 claude 2.1.283 写的（见 queue.go 开头）
func TestQueuedMessages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	write := func(lines ...string) {
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		for _, l := range lines {
			f.WriteString(l + "\n")
		}
		f.Close()
	}
	ts := func() string { return time.Now().UTC().Format(time.RFC3339Nano) }
	op := func(kind, content, reason string) string {
		s := fmt.Sprintf(`{"type":"queue-operation","operation":%q,"timestamp":%q,"sessionId":"x"`, kind, ts())
		if content != "" {
			s += fmt.Sprintf(`,"content":%q`, content)
		}
		if reason != "" {
			s += fmt.Sprintf(`,"reason":%q`, reason)
		}
		return s + "}"
	}
	texts := func(q []QueuedMsg) (out []string) {
		for _, m := range q {
			out = append(out, m.State+":"+m.Text)
		}
		return
	}
	rm := &room{}
	write(`{"type":"user","message":{"role":"user","content":"先跑个脚本"},"timestamp":"`+ts()+`"}`,
		`{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"sleep 60"}}]}}`,
		op("enqueue", "<pasted_content id=\"5944\">\n顺便看下日志\n</pasted_content id=\"5944\">", ""))
	rm.syncLocked(path)
	if q := texts(rm.queueLocked("running")); len(q) != 1 || q[0] != "queued:顺便看下日志" {
		t.Fatalf("排队中: %v", q)
	}

	// 插进这一轮：remove(absorbed_mid_turn) + attachment/queued_command
	write(`{"type":"attachment","isSidechain":false,"timestamp":"`+ts()+`","attachment":{"type":"queued_command","prompt":"<pasted_content id=\"5944\">\n顺便看下日志\n</pasted_content id=\"5944\">","commandMode":"prompt","origin":{"kind":"human"},"humanTurn":true}}`,
		op("remove", "<pasted_content id=\"5944\">\n顺便看下日志\n</pasted_content id=\"5944\">", "absorbed_mid_turn"))
	added, _, _ := rm.syncLocked(path)
	if len(added) != 1 || !added[0].Mid || added[0].Role != "user" || added[0].Blocks[0].Text != "顺便看下日志" {
		t.Fatalf("中途送达的那条: %+v", added)
	}
	if q := rm.queueLocked("running"); len(q) != 0 {
		t.Fatalf("送达了就不在队里: %v", q)
	}

	// 通知和人发的一起排着；dequeue 不带内容，看紧跟着的 user 消息是哪条（这里人发的先出队）
	write(op("enqueue", "<task-notification>\n<task-id>b1</task-id>\n<status>completed</status>\n</task-notification>", ""),
		op("enqueue", "再加个测试", ""))
	rm.syncLocked(path)
	if q := texts(rm.queueLocked("running")); len(q) != 1 || q[0] != "queued:再加个测试" {
		t.Fatalf("通知不显示: %v", q)
	}
	write(op("dequeue", "", ""), `{"type":"user","message":{"role":"user","content":"再加个测试"},"timestamp":"`+ts()+`"}`)
	added, _, _ = rm.syncLocked(path)
	if len(added) != 1 || added[0].Mid || len(rm.tuiQueue) != 1 || rm.tuiQueue[0].content[:19] != "<task-notification>" {
		t.Fatalf("出队的是人发的那条，通知还排着: %+v %+v", added, rm.tuiQueue)
	}
	// ↑ 拿回输入框改：remove 不带 reason
	write(op("enqueue", "写错了", ""), op("remove", "写错了", ""))
	rm.syncLocked(path)
	if q := rm.queueLocked("running"); len(q) != 0 {
		t.Fatalf("拿回去了: %v", q)
	}

	// 这一轮都结束了还排着的（换过进程留下的）过一会儿就不算了
	rm.tuiQueue = append(rm.tuiQueue, tuiQueued{id: "q-old", content: "旧的", at: time.Now().Add(-10 * time.Second).UnixMilli()})
	if q := rm.queueLocked("running"); len(q) != 1 {
		t.Fatalf("还在跑就还排着: %v", q)
	}
	if q := rm.queueLocked("idle"); len(q) != 0 {
		t.Fatalf("不跑了还排着的丢掉: %v", q)
	}

	// 网页发的：发送中 → 会话文件里见着 enqueue 就换成排队中
	rm.outbox = []outMsg{{QueuedMsg: QueuedMsg{ID: "o1", Text: "网页发的", State: "sending"}}}
	if q := texts(rm.queueLocked("running")); len(q) != 1 || q[0] != "sending:网页发的" {
		t.Fatalf("发送中: %v", q)
	}
	write(op("enqueue", "网页发的", ""))
	rm.syncLocked(path)
	if q := texts(rm.queueLocked("running")); len(q) != 1 || q[0] != "queued:网页发的" {
		t.Fatalf("到了 TUI 队里: %v", q)
	}
	// 闲着时发的不一定记 enqueue：直接进了记录也算到了；本地命令的输出不算
	rm.outbox = []outMsg{{QueuedMsg: QueuedMsg{ID: "o2", Text: "闲着发的", State: "sending"}, sent: time.Now().UnixMilli()}}
	write(`{"type":"user","message":{"role":"user","content":"<local-command-stdout>Set effort level to high</local-command-stdout>"},"timestamp":"` + ts() + `"}`)
	rm.syncLocked(path)
	if len(rm.outbox) != 1 {
		t.Fatal("本地命令的输出不算发出去的那条")
	}
	write(`{"type":"user","message":{"role":"user","content":"闲着发的"},"timestamp":"` + ts() + `"}`)
	rm.syncLocked(path)
	if len(rm.outbox) != 0 {
		t.Fatal("进了记录就不再是发送中")
	}
	// 打进去了但会话文件里一直没见着：过一会儿不再显示
	rm.outbox = []outMsg{{QueuedMsg: QueuedMsg{ID: "o3", Text: "x", State: "sending"}, sent: time.Now().Add(-outboxGrace - time.Second).UnixMilli()}}
	if q := rm.queueLocked("running"); len(q) != 1 || len(rm.outbox) != 0 {
		// 只剩 TUI 队里那条「网页发的」
		t.Fatalf("超时的发送中: %v %v", q, rm.outbox)
	}
}

// stream-json 那条路（Orca 的对话）：enqueue 不带内容；对方在忙时 Orca 先扣着，两条都标「排队中」。
// 第一条进了记录，第二条（还扣在 Orca 里）要接着显示，不能跟着一起没了
func TestQueuedStreamJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	write := func(lines ...string) {
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		for _, l := range lines {
			f.WriteString(l + "\n")
		}
		f.Close()
	}
	ts := func() string { return time.Now().UTC().Format(time.RFC3339Nano) }
	op := func(kind string) string {
		return fmt.Sprintf(`{"type":"queue-operation","operation":%q,"timestamp":%q,"sessionId":"x"}`, kind, ts())
	}
	texts := func(q []QueuedMsg) (out []string) {
		for _, m := range q {
			out = append(out, m.State+":"+m.Text)
		}
		return
	}
	sent := time.Now().UnixMilli()
	rm := &room{outbox: []outMsg{
		{QueuedMsg: QueuedMsg{ID: "o1", Text: "数到 600", State: "sending"}, sent: sent, held: true},
		{QueuedMsg: QueuedMsg{ID: "o2", Text: "再回一句", State: "sending"}, sent: sent, held: true},
	}}
	if q := texts(rm.queueLocked("running")); len(q) != 2 || q[0] != "queued:数到 600" || q[1] != "queued:再回一句" {
		t.Fatalf("Orca 扣着的两条: %v", q)
	}
	write(op("enqueue"), op("dequeue"), `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"数到 600"}]},"timestamp":"`+ts()+`"}`)
	rm.syncLocked(path)
	if q := texts(rm.queueLocked("running")); len(q) != 1 || q[0] != "queued:再回一句" {
		t.Fatalf("第一条进了记录，第二条还排着: %v", q)
	}
	write(op("enqueue"), op("dequeue"), `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"再回一句"}]},"timestamp":"`+ts()+`"}`)
	rm.syncLocked(path)
	if q := rm.queueLocked("running"); len(q) != 0 || len(rm.outbox) != 0 || len(rm.tuiQueue) != 0 {
		t.Fatalf("都进了记录: %v %+v %+v", q, rm.outbox, rm.tuiQueue)
	}
	// enqueue 赶在 rcweb 记下「发完了」之前就到了：照样是它，再来一条「发送中」的不受影响
	rm.outbox = []outMsg{{QueuedMsg: QueuedMsg{ID: "o3", Text: "闲着发的", State: "sending"}}, {QueuedMsg: QueuedMsg{ID: "o4", Text: "后一条", State: "sending"}}}
	write(op("enqueue"))
	rm.syncLocked(path)
	if q := texts(rm.queueLocked("running")); len(q) != 2 || q[0] != "queued:闲着发的" || q[1] != "sending:后一条" {
		t.Fatalf("交出去的那条: %v", q)
	}
	write(op("dequeue"), `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"闲着发的"}]},"timestamp":"`+ts()+`"}`)
	rm.syncLocked(path)
	if q := texts(rm.queueLocked("running")); len(q) != 1 || q[0] != "sending:后一条" {
		t.Fatalf("进了记录的不再显示，后一条还在发: %v", q)
	}
	// 扣着的一直没交出去、对话也停了好一会儿：不再挂着
	rm.outbox = []outMsg{{QueuedMsg: QueuedMsg{ID: "o5", Text: "丢了的", State: "sending"}, sent: time.Now().Add(-3 * outboxGrace).UnixMilli(), held: true}}
	if q := rm.queueLocked("background"); len(q) != 1 {
		t.Fatalf("后台还在跑，Orca 可能还扣着: %v", q)
	}
	if q := rm.queueLocked("idle"); len(q) != 0 {
		t.Fatalf("停了好一会儿还没交出去的丢掉: %v", q)
	}
}

func TestMidEntry(t *testing.T) {
	for _, c := range []struct {
		line string
		want string // "" = 不显示
	}{
		{`{"type":"attachment","attachment":{"type":"queued_command","prompt":"M2 可以提交了","commandMode":"prompt","origin":{"kind":"human"}}}`, "M2 可以提交了"},
		{`{"type":"attachment","attachment":{"type":"queued_command","prompt":[{"text":"老版本没有 origin","type":"text"}],"commandMode":"prompt"}}`, "老版本没有 origin"},
		{`{"type":"attachment","attachment":{"type":"queued_command","prompt":"<task-notification>\n<task-id>b1</task-id>\n</task-notification>","commandMode":"task-notification"}}`, ""},
		{`{"type":"attachment","attachment":{"type":"queued_command","prompt":"<agent-message from=\"a1\">撞车了</agent-message>","commandMode":"prompt","isMeta":true,"origin":{"kind":"peer"}}}`, ""},
		{`{"type":"attachment","attachment":{"type":"queued_command","prompt":"情报","isMeta":true,"origin":{"kind":"coordinator"}}}`, ""},
		{`{"type":"attachment","attachment":{"type":"skill_listing","content":"..."}}`, ""},
	} {
		var r record
		if err := json.Unmarshal([]byte(c.line), &r); err != nil {
			t.Fatal(err)
		}
		e := entryFromRecord(&r)
		got := ""
		if e != nil {
			if !e.Mid || e.Role != "user" {
				t.Fatalf("%s: %+v", c.line, e)
			}
			got = e.Blocks[0].Text
		}
		if got != c.want {
			t.Fatalf("%s: %q，要 %q", c.line, got, c.want)
		}
	}
}

// 后台命令在 Claude 忙的时候做完：通知是插进这一轮的 attachment，不是 user 消息
func TestTaskDoneMidTurn(t *testing.T) {
	agents := map[string]*Subagent{}
	noteAgents(agents, []byte(`{"type":"assistant","timestamp":"2026-09-27T07:00:00Z","message":{"content":[{"type":"tool_use","id":"toolu_bg","name":"Bash","input":{"command":"sleep 300","run_in_background":true}}]}}`))
	noteAgents(agents, []byte(`{"type":"user","timestamp":"2026-09-27T07:00:01Z","toolUseResult":{"backgroundTaskId":"b8mhq8esw"},"message":{"content":[{"type":"tool_result","tool_use_id":"toolu_bg","content":"started"}]}}`))
	if a := agents["toolu_bg"]; a == nil || a.done || a.AgentID != "b8mhq8esw" {
		t.Fatalf("在跑: %+v", a)
	}
	noteAgents(agents, []byte(`{"type":"attachment","attachment":{"type":"queued_command","prompt":"<task-notification>\n<task-id>b8mhq8esw</task-id>\n<tool-use-id>toolu_bg</tool-use-id>\n<status>completed</status>\n</task-notification>","commandMode":"task-notification"}}`))
	if !agents["toolu_bg"].done {
		t.Fatal("插进这一轮的通知也算做完")
	}
}

// 忙的时候收到的后台任务完成/失败/监视到期通知，会转成一行简洁的 note 补齐对话时间线
func TestQueuedTaskNotificationNote(t *testing.T) {
	cases := []struct {
		prompt string
		want   string
	}{
		{"<task-notification><task-id>b1</task-id><status>completed</status><summary>Build ok</summary></task-notification>", "后台任务已完成：Build ok"},
		{"<task-notification><task-id>b2</task-id><status>failed</status><summary>Tests failed</summary></task-notification>", "后台任务失败：Tests failed"},
		{"<task-notification><task-id>m1</task-id><summary>Monitor event: \"ci\"</summary><event>[Monitor expired after 30m]</event></task-notification>", "监视已到期：ci"},
		{"<task-notification><task-id>b3</task-id><status>running</status></task-notification>", ""},
	}
	for _, c := range cases {
		var r record
		line := `{"type":"attachment","timestamp":"2026-10-01T00:00:00Z","attachment":{"type":"queued_command","commandMode":"task-notification","prompt":` + string(mustJSON(c.prompt)) + `}}`
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		e := entryFromRecord(&r)
		if c.want == "" {
			if e != nil {
				t.Fatalf("不该显示: %+v", e)
			}
			continue
		}
		if e == nil || e.Role != "note" || e.Blocks[0].Text != c.want {
			t.Fatalf("got %+v, want note %q", e, c.want)
		}
	}
}

// codex 在忙时发出去的消息应保持「排队中」，闲着时发的不误标「排队中」；底部 esc to interrupt 识别运行中
func TestCodexOutboxHeldAndPaneRunning(t *testing.T) {
	s := &Server{cfg: &Config{CodexDir: t.TempDir()}, status: newStatusStore(t.TempDir())}
	s.chats = newChatHub(s)
	s.status.scanned("cx-busy", scanInfo{Agent: agentCodex, Status: "busy"}, "忙")
	s.status.scanned("cx-idle", scanInfo{Agent: agentCodex, Status: "idle"}, "闲")

	id1 := s.chats.outboxAdd("cx-busy", "补一个单测", 0)
	s.chats.outboxSent("cx-busy", id1, nil)
	rmBusy := s.chats.room("cx-busy")
	rmBusy.mu.Lock()
	rmBusy.outbox[0].sent -= (outboxGrace + 5*time.Second).Milliseconds()
	qBusy := rmBusy.queueLocked("running")
	rmBusy.mu.Unlock()
	if len(qBusy) != 1 || qBusy[0].State != "queued" || qBusy[0].Text != "补一个单测" {
		t.Fatalf("codex 忙时发的消息应保持排队中: %+v", qBusy)
	}

	id2 := s.chats.outboxAdd("cx-idle", "你好", 0)
	s.chats.outboxSent("cx-idle", id2, nil)
	rmIdle := s.chats.room("cx-idle")
	rmIdle.mu.Lock()
	heldIdle := rmIdle.outbox[0].held
	rmIdle.mu.Unlock()
	if heldIdle {
		t.Fatal("codex 闲着时发的首条消息不应标成 held/排队中")
	}

	if !codexPaneRunning("line1\nline2\n• Working (12s • esc to interrupt)\n› \n") {
		t.Fatal("底部 esc to interrupt 应识别为运行中")
	}
	if codexPaneRunning("旧记录提到了 esc to interrupt\na\nb\nc\nd\ne\nf\n› \n") {
		t.Fatal("滚动历史里提到的 esc to interrupt 不应误判")
	}
}
