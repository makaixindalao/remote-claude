package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 下面几段是 claude 2.1.296 在 110 列的 tmux 里原样抓下来的（2026-10-10）

const rewindListTop = `✻ Worked for 10s · done 2:34 PM
▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
   Rewind

   Restore the code and/or conversation to the point before…

     ↑ 1 more
     Reply with only the word: two
     No code changes

     Overwrite a.txt so it contains just the word three. Reply briefly.
     a.txt +1 -1

   ❯ (current)

   Enter to continue · Esc to cancel
`

const rewindListMid = `▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
   Rewind

   Restore the code and/or conversation to the point before…

     Create a file a.txt containing just the word one. Reply briefly.
     a.txt +1

     Reply with only the word: two
     No code changes

   ❯ Overwrite a.txt so it contains just the word three. Reply briefly.
     a.txt +1 -1

     ↓ 1 more

   Enter to continue · Esc to cancel
`

const rewindConfirmCode = `⏺ I overwrote a.txt so it now contains just "three".
▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
   Rewind

   Confirm you want to restore to the point before you sent this message:

   │ Reply with only the word: two
   │ (48s ago)

   The conversation will be forked.
   The code will be restored +1 -1 in a.txt.

   ❯ 1. Restore code and conversation
     2. Restore conversation
     3. Restore code
     4. Summarize from here
   ↓ 5. Summarize up to here

   ⚠ Rewinding does not affect files edited manually or via bash.
`

const rewindConfirmPlain = `▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
   Rewind

   Confirm you want to restore to the point before you sent this message:

   │ Reply with only: seven
   │ (1m ago)

   Messages after this point will be summarized.

     1. Restore conversation
   ❯ 2. Summarize from here: add context (optional)
     3. Summarize up to here
     4. Never mind
`

const rewindSummarizing = `   Rewind

   Confirm you want to restore to the point before you sent this message:

   │ Reply with only: ten
   │ (8s ago)

   Preceding messages will be summarized. This and subsequent messages will remain unchanged — you will
   stay at the end of the conversation.

   ✳  Summarizing…
`

func TestParseRewind(t *testing.T) {
	l, ok := parseRewindList(rewindListTop)
	if !ok || l.cursor != "(current)" || l.changes != "" {
		t.Fatalf("%+v %v", l, ok)
	}
	l2, ok := parseRewindList(rewindListMid)
	if !ok || l2.cursor != "Overwrite a.txt so it contains just the word three. Reply briefly." || l2.changes != "a.txt +1 -1" || l2.block == l.block {
		t.Fatalf("%+v %v", l2, ok)
	}
	if d, ok := parseRewind(rewindListTop); !ok || d.Kind != "rewind-list" || d.Options == nil {
		t.Fatalf("%+v", d)
	}

	d, ok := parseRewind(rewindConfirmCode)
	if !ok || d.Kind != "rewind" || d.Quote != "Reply with only the word: two" || d.Ago != "48s ago" || d.Cursor != 0 ||
		d.Changes != "+1 -1 in a.txt" || d.Hint != "Rewinding does not affect files edited manually or via bash." {
		t.Fatalf("%+v", d)
	}
	var kinds []string
	for i, o := range d.Options {
		if o.N != i+1 {
			t.Fatalf("编号 %+v", d.Options)
		}
		kinds = append(kinds, o.Kind)
	}
	if strings.Join(kinds, " ") != "both conversation code summarize-from summarize-to" {
		t.Fatalf("选项 %v", kinds)
	}

	d2, ok := parseRewind(rewindConfirmPlain)
	if !ok || d2.Cursor != 1 || len(d2.Options) != 4 || d2.Options[1].Label != "Summarize from here" || d2.Options[3].Kind != "cancel" {
		t.Fatalf("%+v", d2)
	}
	// 光标挪了、时间变了，还是同一个确认框
	d3, _ := parseRewind(strings.Replace(rewindConfirmPlain, "1m ago", "2m ago", 1))
	if d3.ID != d2.ID || d.ID == d2.ID {
		t.Fatal("ID 只跟着引用的那条消息走")
	}

	b, ok := parseRewind(rewindSummarizing)
	if !ok || b.Busy != "Summarizing…" || len(b.Options) != 0 || b.Quote != "Reply with only: ten" {
		t.Fatalf("%+v", b)
	}
	// 普通的选择列表、输入框都不是
	if _, ok := parseRewind(dialogBash); ok {
		t.Fatal("权限确认不是回退")
	}
	if _, ok := parseRewind("─────────────\n❯ \n─────────────\n"); ok {
		t.Fatal("输入框不是回退")
	}
}

func TestShownAs(t *testing.T) {
	cases := []struct {
		item, first  string
		single, want bool
	}{
		{"Reply with only the word: two", "Reply with only the word: two", true, true},
		{"Reply with only: five…", "Reply with only: five", false, true}, // 多行的
		{"Reply with only: five…", "Reply with only: five", true, false}, // 一行的不会带「…」
		{"Reply with only: five", "Reply with only: five", false, false}, // 多行的一定带「…」
		{"This message is long so it will not fit…", "This message is long so it will not fit on one line", true, true},
		{"继续…", "继续做下一步", true, false}, // 「继续…」是第一行就叫「继续」的多行消息，不是这句
		{"…", "anything", true, false},
		{"a  b", "a b", true, true},
	}
	for _, c := range cases {
		if got := shownAs(c.item, c.first, c.single); got != c.want {
			t.Errorf("shownAs(%q, %q, %v) = %v", c.item, c.first, c.single, got)
		}
	}
}

// 一条会话记录（JSONL 的一行）
func jline(typ, uuid, parent, text string) string {
	p := "null"
	if parent != "" {
		p = fmt.Sprintf("%q", parent)
	}
	role := typ
	return fmt.Sprintf(`{"type":%q,"uuid":%q,"parentUuid":%s,"timestamp":"2026-10-10T06:00:00Z","message":{"role":%q,"content":[{"type":"text","text":%q}]}}`, typ, uuid, p, role, text)
}

func texts(es []Entry) string {
	var out []string
	for _, e := range es {
		for _, b := range e.Blocks {
			out = append(out, b.Text)
		}
	}
	return strings.Join(out, " | ")
}

// 回退以后再发的话接回被回退那句的 parent：读出来只留现在这条分支
func TestForks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	lines := []string{
		`{"type":"attachment","uuid":"a0","parentUuid":null,"attachment":{"type":"environment"}}`,
		jline("user", "u1", "a0", "one"),
		jline("assistant", "r1", "u1", "1"),
		`{"type":"system","subtype":"turn_duration","uuid":"t1","parentUuid":"r1","durationMs":10}`,
		jline("user", "u2", "t1", "two"),
		jline("assistant", "r2", "u2", "2"),
		`{"type":"system","subtype":"turn_duration","uuid":"t2","parentUuid":"r2","durationMs":10}`,
		jline("user", "c1", "t2", "<command-name>/cost</command-name>"),
		jline("user", "u3", "c1", "three"),
		jline("assistant", "r3", "u3", "3"),
		// 回退到 two 之前，再发 four
		jline("user", "u4", "t1", "four"),
		jline("assistant", "r4", "u4", "4"),
	}
	write := func(ls ...string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		must(t, err)
		for _, l := range ls {
			fmt.Fprintln(f, l)
		}
		f.Close()
	}
	write(lines...)
	got, _, err := readEntries(path, 0)
	must(t, err)
	if texts(got) != "one | 1 | four | 4" {
		t.Fatalf("got %s", texts(got))
	}

	// 跟着读（对话页）：读到分叉那一下要求重新拿快照，下标和整个读的一样
	rm := &room{}
	os.Remove(path)
	write(lines[:10]...)
	if _, reset, _ := rm.syncLocked(path); !reset || texts(rm.entries) != "one | 1 | two | 2 | <command-name>/cost</command-name> | three | 3" {
		t.Fatalf("got %s", texts(rm.entries))
	}
	write(lines[10:]...)
	added, reset, _ := rm.syncLocked(path)
	if !reset || texts(rm.entries) != "one | 1 | four | 4" || rm.base != 0 {
		t.Fatalf("reset=%v added=%s entries=%s", reset, texts(added), texts(rm.entries))
	}
	// 回退到第一句之前：新的第一句和旧的接在同一条后面
	write(jline("user", "u5", "a0", "five"))
	if _, reset, _ := rm.syncLocked(path); !reset || texts(rm.entries) != "five" {
		t.Fatalf("got %s", texts(rm.entries))
	}
	// 「从这里往后压缩」：压缩边界的 logicalParentUuid 指着被回退那句的 parent；「压缩到这里为止」指着最后一条，不剪
	write(jline("assistant", "r5", "u5", "5"), jline("user", "u6", "r5", "six"), jline("assistant", "r6", "u6", "6"),
		`{"type":"system","subtype":"compact_boundary","uuid":"b1","parentUuid":null,"logicalParentUuid":"r6"}`,
		`{"type":"user","uuid":"s1","parentUuid":"b1","isCompactSummary":true,"message":{"role":"user","content":"summary"}}`)
	if _, reset, _ := rm.syncLocked(path); reset || texts(rm.entries) != "five | 5 | six | 6 | 上下文已压缩" {
		t.Fatalf("got %s", texts(rm.entries))
	}
	write(`{"type":"system","subtype":"compact_boundary","uuid":"b2","parentUuid":null,"logicalParentUuid":"r5"}`,
		`{"type":"user","uuid":"s2","parentUuid":"b2","isCompactSummary":true,"message":{"role":"user","content":"summary"}}`)
	if _, reset, _ := rm.syncLocked(path); !reset || texts(rm.entries) != "five | 5 | 上下文已压缩" {
		t.Fatalf("got %s", texts(rm.entries))
	}
	all, _, _ := readEntries(path, 0)
	if texts(all) != texts(rm.entries) {
		t.Fatalf("整个读 %s ≠ 跟着读 %s", texts(all), texts(rm.entries))
	}
}

// 真 tmux 里的假 TUI（照真的回退列表、确认框演）：网页上点某条消息的「回退」→ 终端里挪到那条、弹出确认框 →
// 卡片上选 → 终端里选上，对话去掉那条起的，退回输入框的字清掉交给页面
func TestRewindRealTmux(t *testing.T) {
	name := "rc-rw"
	s, out := startFakeTUIEnv(t, name, "RC_FAKE_REWIND=1")
	msgs := []string{
		"first message",
		"edit the file please",
		"继续",
		"继续",
		"multi line\nsecond line",
		"this message is quite long and the list only shows the first fifty characters of it",
	}
	var lines []string
	parent := "a0"
	for i, m := range msgs {
		must(t, s.chats.submit(name, m))
		u, r := fmt.Sprintf("u%d", i), fmt.Sprintf("r%d", i)
		lines = append(lines, jline("user", u, parent, m), jline("assistant", r, u, fmt.Sprintf("reply %d", i)))
		parent = r
	}
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	must(t, os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	s.status.update(name, true, func(a *agentState) { a.Status, a.Transcript, a.Cwd = "idle", transcript, "/tmp" })
	rm := s.chats.room(name)
	got := func() string {
		b, _ := os.ReadFile(out)
		return string(b)
	}
	dialog := func() TUIDialog {
		t.Helper()
		d, ok := s.readDialog(name)
		if !ok {
			pane, _ := s.capturePane(name)
			t.Fatalf("终端里没有确认框：\n%s", pane)
		}
		rm.mu.Lock()
		rm.rewindLabelLocked(&d)
		rm.mu.Unlock()
		return d
	}
	option := func(d TUIDialog, kind string) int {
		for _, o := range d.Options {
			if o.Kind == kind {
				return o.N
			}
		}
		t.Fatalf("没有 %s：%+v", kind, d.Options)
		return 0
	}

	// 只能回退到人发的话
	if err := s.chats.rewindOpen(name, 1); err == nil {
		t.Fatal("回复不能回退")
	}

	// 同样的「继续」发了两次：点的是前面那个（第 4 条 Entry），终端里要停在从下往上数第二个「继续」
	must(t, s.chats.rewindOpen(name, 4))
	d := dialog()
	if d.Kind != "rewind" || d.Quote != "继续" || d.Index == nil || *d.Index != 4 || d.Changes != "No code changes" || len(d.Options) != 4 {
		t.Fatalf("%+v", d)
	}
	// 取消：确认框、列表都关掉，回到输入框
	must(t, s.chats.rewindCancel(name))
	if pane, _ := s.capturePane(name); !inputReady(pane) {
		t.Fatalf("取消以后没回到输入框：\n%s", pane)
	}

	must(t, s.chats.rewindOpen(name, 4))
	r, err := s.chats.chooseDialog(name, d.ID, option(dialog(), "conversation"))
	must(t, err)
	if !strings.HasSuffix(got(), "rewind conversation 2\n") {
		t.Fatalf("TUI 收到的：%q", got())
	}
	if r == nil || r.Index != 4 || r.Text != "继续" {
		t.Fatalf("退回来的 %+v", r)
	}
	rm.mu.Lock()
	kept := texts(rm.entries)
	rm.mu.Unlock()
	if kept != "first message | reply 0 | edit the file please | reply 1" {
		t.Fatalf("对话里留下的 %s", kept)
	}
	styled, plain, _ := s.captureStyled(name)
	if !inputReady(plain) || promptText(styled) != "" {
		t.Fatalf("退回终端输入框的字要清掉：\n%s", plain)
	}

	// 改过代码的那条：选「只恢复代码」，对话不动
	must(t, s.chats.rewindOpen(name, 2))
	d = dialog()
	if d.Quote != "edit the file please" || d.Changes != "+1 -1 in a.txt" || len(d.Options) != 5 || d.Options[0].Kind != "both" {
		t.Fatalf("%+v", d)
	}
	r, err = s.chats.chooseDialog(name, d.ID, option(d, "code"))
	must(t, err)
	if r != nil || !strings.HasSuffix(got(), "rewind code 1\n") {
		t.Fatalf("%+v %q", r, got())
	}

	// 终端里先打了半句：不能连按 Esc（那是清空输入框）
	must(t, s.paste(name, "半句"))
	time.Sleep(200 * time.Millisecond)
	if err := s.chats.rewindOpen(name, 2); err == nil || !strings.Contains(err.Error(), "输入框里有") {
		t.Fatalf("got %v", err)
	}
}

// 多行的、太长的（列表里只显示开头加「…」，确认框里引全文、折行，太长的只引前四行），
// 还有「从这里往后压缩」（要等一会儿，后台收尾）
func TestRewindLongAndSummarize(t *testing.T) {
	name := "rc-rw2"
	s, out := startFakeTUIEnv(t, name, "RC_FAKE_REWIND=1")
	msgs := []string{
		"first",
		"multi line\nsecond line",
		"this message is quite long and the list only shows the first fifty characters of it",
		"last",
		"l1\nl2\nl3\nl4\nl5\nl6",
	}
	var lines []string
	parent := "a0"
	for i, m := range msgs {
		must(t, s.chats.submit(name, m))
		u, r := fmt.Sprintf("u%d", i), fmt.Sprintf("r%d", i)
		lines = append(lines, jline("user", u, parent, m), jline("assistant", r, u, fmt.Sprintf("reply %d", i)))
		parent = r
	}
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	must(t, os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	s.status.update(name, true, func(a *agentState) { a.Status, a.Transcript, a.Cwd = "idle", transcript, "/tmp" })

	for _, c := range []struct {
		index int
		quote string
	}{
		{2, "multi line\nsecond line"},
		{4, "this message is quite long and the list\nonly shows the first fifty characters of\nit"},
		{8, "l1\nl2\nl3\nl4"},
	} {
		if err := s.chats.rewindOpen(name, c.index); err != nil {
			pane, _ := s.capturePane(name)
			t.Fatalf("%d: %v\n%s", c.index, err, pane)
		}
		d, ok := s.readDialog(name)
		if !ok || d.Quote != c.quote {
			t.Fatalf("%d: %+v", c.index, d)
		}
		must(t, s.chats.rewindCancel(name))
	}

	must(t, s.chats.rewindOpen(name, 2))
	d, _ := s.readDialog(name)
	r, err := s.chats.chooseDialog(name, d.ID, d.Options[1].N) // Summarize from here
	if err != nil || r != nil || d.Options[1].Kind != "summarize-from" {
		t.Fatalf("%v %+v %+v", err, r, d.Options)
	}
	rm := s.chats.room(name)
	deadline := time.Now().Add(5 * time.Second)
	for {
		rm.mu.Lock()
		kept := texts(rm.entries)
		rm.mu.Unlock()
		styled, plain, _ := s.captureStyled(name)
		b, _ := os.ReadFile(out)
		if kept == "first | reply 0" && inputReady(plain) && promptText(styled) == "" && strings.HasSuffix(string(b), "rewind summarize-from 1\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("压缩完没收好尾：对话 %s，终端：\n%s\nTUI 收到 %q", kept, plain, b)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func interruptT(t *testing.T, s *Server, name string) *rewound {
	t.Helper()
	r, err := s.chats.interrupt(name)
	must(t, err)
	return r
}

// 下面几段是 claude 2.1.302 在 120 列的 tmux 里原样抓下来的（2026-10-19）

// 长的一行：引全文，按窗格宽度折行，不加「…」
const rewindConfirmWrapped = `▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
   Rewind

   Confirm you want to restore to the point before you sent this message:

   │ 第二条：我感觉会退功能还是有很大问题，你来帮我修复。你自己试试，回退到最近的一条，回退多条，都会异常，包括发送请
   │ 求后点退出，也与 tui 中不一致，你帮我详细检查并修复
   │ (33s ago)

   The conversation will be forked.
   The code will be unchanged.

   ❯ 1. Restore conversation
     2. Summarize from here
     3. Summarize up to here
     4. Never mind
`

// 插在一轮中间的那句：改不了代码，问法不一样
const rewindConfirmMid = `▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
   Rewind

   Confirm you want to restore the conversation to the point before you sent this message:

   │ p10 queued mid tool
   │ (29s ago)

   The conversation will be forked.
   The code will be unchanged.

   ❯ 1. Restore conversation
     2. Summarize from here
     3. Summarize up to here
     4. Never mind
`

const rewindListMidTurn = `▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
   Rewind

   Restore the code and/or conversation to the point before…

     ↑ 2 more
     p6 queued while running b
     No code changes

     p9 [bash]
     No code changes

   ❯ p10 queued mid tool
     ⚠ No code restore

     ↓ 1 more

   Enter to continue · Esc to cancel
`

func TestParseRewind302(t *testing.T) {
	long := "第二条：我感觉会退功能还是有很大问题，你来帮我修复。你自己试试，回退到最近的一条，回退多条，都会异常，包括发送请求后点退出，也与 tui 中不一致，你帮我详细检查并修复"
	d, ok := parseRewind(rewindConfirmWrapped)
	if !ok || d.Kind != "rewind" || !strings.Contains(d.Quote, "\n") || d.Ago != "33s ago" || len(d.Options) != 4 || !quotes(d.Quote, long) {
		t.Fatalf("%+v", d)
	}
	m, ok := parseRewind(rewindConfirmMid)
	if !ok || m.Kind != "rewind" || m.Quote != "p10 queued mid tool" || len(m.Options) != 4 {
		t.Fatalf("%+v", m)
	}
	l, ok := parseRewindList(rewindListMidTurn)
	if !ok || l.cursor != "p10 queued mid tool" || l.changes != "⚠ No code restore" {
		t.Fatalf("%+v %v", l, ok)
	}
}

func TestQuotes(t *testing.T) {
	long := strings.Repeat("很长的一行，", 120)
	cases := []struct {
		quote, text string
		want        bool
	}{
		{"继续", "继续", true},
		{"继续", "继续做下一步", false}, // 短的得一字不差：引得不全的只会是很长的
		{"line one of three\nline two\nline three", "line one of three\nline two\nline three", true},
		{"第 1 行：    some indented\n第 2 行", "第 1 行：\tsome indented\n第 2 行", true}, // tab 显示成空格
		{"this message is quite long and the list\nonly shows", "this message is quite long and the list only shows", true},
		{"l1\nl2\nl3\nl4", "l1\nl2\nl3\nl4\nl5\nl6", true}, // 只引前四行
		{"l1\nl2\nl3", "l1\nl2\nl3\nl4", false},            // 三行就是全文
		{string([]rune(long)[:500]), long, true},           // 太长的只引开头
		{"multi line…", "multi line\nsecond line", true},   // 2.1.296：只引第一行
		{"this message is quite long and the list only shows…", "this message is quite long and the list only shows the first fifty characters of it", true},
		{"hmm…", "hmm…", true},
		{"two", "one", false},
		{"", "one", false},
	}
	for _, c := range cases {
		if got := quotes(c.quote, c.text); got != c.want {
			t.Errorf("quotes(%q, %q) = %v", c.quote, c.text, got)
		}
	}
}

// 2.1.302 的人发的话带 turnPosition.promptIndex；回退到第一句之前再发的那句接在旧分支的最后一条后面
func pline(uuid, parent string, n int, text string) string {
	l := jline("user", uuid, parent, text)
	return strings.TrimSuffix(l, "}") + fmt.Sprintf(`,"turnPosition":{"promptIndex":%d,"turnIndex":%d}}`, n, n)
}

func TestForks302(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	write := func(ls ...string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		must(t, err)
		for _, l := range ls {
			fmt.Fprintln(f, l)
		}
		f.Close()
	}
	rm := &room{}
	sync := func(want string) {
		t.Helper()
		rm.syncLocked(path)
		if got := texts(rm.entries); got != want {
			t.Fatalf("跟着读 %s，要的是 %s", got, want)
		}
		all, _, _ := readEntries(path, 0)
		if texts(all) != want {
			t.Fatalf("整个读 %s，要的是 %s", texts(all), want)
		}
	}
	write(pline("u1", "", 1, "one"), jline("assistant", "r1", "u1", "1"),
		pline("u2", "r1", 2, "two"), jline("assistant", "r2", "u2", "2"))
	sync("one | 1 | two | 2")
	// 回退到第一句之前：新的第一句 parent 是旧分支的最后一条，靠 promptIndex 认
	write(pline("u3", "r2", 1, "uno"), jline("assistant", "r3", "u3", "1"))
	sync("uno | 1")
	// 刚发出去就打断（退回了输入框）：文件里只有那句，下一句和它同一个数、同一个 parent
	write(pline("u4", "r3", 2, "dos"), pline("u5", "r3", 2, "zwei"), jline("assistant", "r5", "u5", "2"))
	sync("uno | 1 | zwei | 2")
	// 插在一轮中间的那句（attachment）：回退到它以后再发的接在它的 parent 后面，promptIndex 是新的
	write(pline("u6", "r5", 3, "drei [bash]"), jline("assistant", "r6", "u6", "tool"),
		`{"type":"attachment","uuid":"a7","parentUuid":"r6","attachment":{"type":"queued_command","prompt":"mid","commandMode":"prompt"}}`,
		jline("assistant", "r7", "a7", "3"))
	sync("uno | 1 | zwei | 2 | drei [bash] | tool | mid | 3")
	write(pline("u8", "r6", 4, "mid again"), jline("assistant", "r8", "u8", "3b"))
	sync("uno | 1 | zwei | 2 | drei [bash] | tool | mid again | 3b")
	// 「压缩到这里为止」：边界的 logicalParentUuid 指着 zwei 的 parent，可 zwei 起的原样留着
	write(`{"type":"system","subtype":"compact_boundary","uuid":"b1","parentUuid":null,"logicalParentUuid":"r3","compactMetadata":{"preservedSegment":{"headUuid":"u5","tailUuid":"r8"}}}`,
		`{"type":"user","uuid":"s1","parentUuid":"b1","isCompactSummary":true,"message":{"role":"user","content":"summary"}}`)
	sync("uno | 1 | zwei | 2 | drei [bash] | tool | mid again | 3b | 上下文已压缩")
	if k := rm.entries[len(rm.entries)-1].Keep; k == nil || *k != 2 {
		t.Fatalf("压缩的提示上要标着从 zwei（第 2 条）起原样留着：%v", k)
	}
	// 「从这里往后压缩」：从 drei 起的都压掉了
	write(`{"type":"system","subtype":"compact_boundary","uuid":"b2","parentUuid":null,"logicalParentUuid":"r5","compactMetadata":{"preservedSegment":{"headUuid":"b1","tailUuid":"r5"}}}`,
		`{"type":"user","uuid":"s2","parentUuid":"b2","isCompactSummary":true,"message":{"role":"user","content":"summary"}}`)
	sync("uno | 1 | zwei | 2 | 上下文已压缩")
	// 同一条记录又写了一遍不算分叉；压缩以后接着数
	write(pline("u9", "s2", 6, "seis"), pline("u9", "s2", 6, "seis"))
	sync("uno | 1 | zwei | 2 | 上下文已压缩 | seis | seis")
}

// 刚发出去、还没回复就打断：TUI 把那条退回输入框，页面上也照样从对话里拿掉，那条的字交给页面
func TestInterruptWithdraws(t *testing.T) {
	name := "rc-wd"
	s, _ := startFakeTUI(t, name)
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	must(t, os.WriteFile(transcript, []byte(strings.Join([]string{
		pline("u1", "", 1, "first"), jline("assistant", "r1", "u1", "reply"),
		pline("u2", "r1", 2, "刚发的\n第二行"),
	}, "\n")+"\n"), 0o600))
	s.status.update(name, true, func(a *agentState) { a.Status, a.Transcript, a.Cwd = "running", transcript, "/tmp" })
	must(t, s.chats.submit(name, "刚发的\n第二行"))
	r := interruptT(t, s, name)
	if r == nil || r.Index != 2 || r.Text != "刚发的\n第二行" || !r.Interrupted {
		t.Fatalf("%+v", r)
	}
	rm := s.chats.room(name)
	rm.mu.Lock()
	kept := texts(rm.entries)
	rm.mu.Unlock()
	if kept != "first | reply" {
		t.Fatalf("对话里留下的 %s", kept)
	}
	if styled, _, _ := s.captureStyled(name); promptText(styled) != "" {
		t.Fatal("终端输入框里退回来的要清掉")
	}
}

// 网页上开了确认框，到终端里去选的「恢复对话」：页面上也从那条起去掉，退回来的字留在终端里
func TestRewindChosenInTerminal(t *testing.T) {
	name := "rc-rwt"
	s, _ := startFakeTUIEnv(t, name, "RC_FAKE_REWIND=1")
	var lines []string
	parent := ""
	for i, m := range []string{"one", "two", "three"} {
		must(t, s.chats.submit(name, m))
		u, r := fmt.Sprintf("u%d", i), fmt.Sprintf("r%d", i)
		lines = append(lines, pline(u, parent, i+1, m), jline("assistant", r, u, fmt.Sprintf("reply %d", i)))
		parent = r
	}
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	must(t, os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	s.status.update(name, true, func(a *agentState) { a.Status, a.Transcript, a.Cwd = "idle", transcript, "/tmp" })
	rm := s.chats.room(name)
	must(t, s.chats.rewindOpen(name, 2))
	rm.mu.Lock()
	d := rm.tui
	rm.mu.Unlock()
	if d == nil || d.Kind != "rewind" || d.Index == nil || *d.Index != 2 {
		t.Fatalf("%+v", d)
	}
	must(t, s.keys(name, "Enter")) // 光标在 Restore conversation 上
	time.Sleep(300 * time.Millisecond)
	a, _ := s.status.chat(name)
	s.chats.lookAtPane(rm, a)
	rm.mu.Lock()
	kept := texts(rm.entries)
	rm.mu.Unlock()
	if kept != "one | reply 0" {
		t.Fatalf("对话里留下的 %s", kept)
	}
	if styled, _, _ := s.captureStyled(name); promptText(styled) != "two" {
		t.Fatalf("终端输入框里: %q", promptText(styled))
	}
}
