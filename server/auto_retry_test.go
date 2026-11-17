package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const lostMid = "API Error: Connection lost mid-response. The response above may be incomplete."

func TestRetryable(t *testing.T) {
	for _, m := range []string{
		lostMid,
		"API Error: Connection lost before a response was produced. Try again.",
		"API Error: Server error mid-response. The response above may be incomplete.",
		"API Error: The response stopped arriving. The response above may be incomplete.",
		"API Error: Part of the response never arrived and no response was produced. Try again.",
		"  " + lostMid + "\n",
	} {
		if !retryable(m) {
			t.Errorf("该重试的没认出来: %q", m)
		}
	}
	for _, m := range []string{
		"",
		"API Error: Rate limit reached",
		"API Error: 401 authentication_error",
		"Prompt is too long",
		"上一条回复说：The response above may be incomplete.", // 模型自己写的话，不是 CLI 的出错提示
	} {
		if retryable(m) {
			t.Errorf("不该重试的: %q", m)
		}
	}
}

// retryRig：一个对话中心，发「继续」换成只记一笔
type retryRig struct {
	h     *chatHub
	mu    sync.Mutex
	sent  int
	texts []string // 发了哪几句
	err   error    // 下一次发的结果
}

func newRetryRig(t *testing.T, base time.Duration) *retryRig {
	g := &retryRig{h: newChatHub(&Server{status: newStatusStore(t.TempDir())})}
	g.h.retries.base = base
	g.h.retries.send = func(_, text string, _ func() bool) error {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.sent++
		g.texts = append(g.texts, text)
		return g.err
	}
	return g
}

func (g *retryRig) sends() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sent
}

// ev：来了一个 hook 事件，照 handleHook 的顺序先过重试、再记状态
func (g *retryRig) ev(event string, in hookInput) hookInput {
	in.Event = event
	g.h.retryHook("cc-x", &in)
	g.h.s.status.event("cc-x", agentClaude, in)
	return in
}

func (g *retryRig) lost() hookInput {
	return g.ev("StopFailure", hookInput{Error: []byte(`"server_error"`), LastMessage: lostMid})
}

func TestAutoRetryBackoff(t *testing.T) {
	g := newRetryRig(t, time.Minute)
	var notices []Notice
	g.h.s.status.onNotice = func(n Notice) { notices = append(notices, n) }
	g.ev("UserPromptSubmit", hookInput{Prompt: "修一下登录"})
	for n := 1; n <= retryMax; n++ {
		before := time.Now()
		if in := g.lost(); !in.retrying || in.note != "" {
			t.Fatalf("第 %d 次断线没排上重试: %+v", n, in)
		}
		info := g.h.retryInfo("cc-x")
		want := time.Minute << (n - 1)
		if info == nil || info.Attempt != n || info.Max != retryMax {
			t.Fatalf("第 %d 次: %+v", n, info)
		}
		if wait := time.UnixMilli(info.At).Sub(before); wait < want-time.Second || wait > want+time.Second {
			t.Fatalf("第 %d 次该等 %v，排的是 %v", n, want, wait)
		}
		if a, _ := g.h.s.status.get("cc-x"); a.Status != "error" {
			t.Fatalf("等着重试时状态: %+v", a)
		}
		g.h.retryNow("cc-x") // 不真等：直接到点
		if g.sends() != n {
			t.Fatalf("第 %d 次没发: 发了 %d 次", n, g.sends())
		}
		if info := g.h.retryInfo("cc-x"); info == nil || info.At != 0 || info.Attempt != n {
			t.Fatalf("刚发出去该显示正在重试: %+v", info)
		}
		// 那句话到了 claude 手里（网页上发的都是粘贴，包着一层的也认）
		prompt := retryText
		if n%2 == 0 {
			prompt = "<pasted_content id=\"a1\">\n" + retryText + "\n</pasted_content id=\"a1\">"
		}
		g.ev("UserPromptSubmit", hookInput{Prompt: prompt})
		if g.h.retryInfo("cc-x") != nil {
			t.Fatalf("已经在跑了，不该再显示: %+v", g.h.retryInfo("cc-x"))
		}
	}
	if len(notices) != 0 {
		t.Fatalf("自动重试期间不该发「出错了」: %+v", notices)
	}
	// 第 11 次断：不试了，照常报出错
	in := g.lost()
	if in.retrying || !strings.Contains(in.note, "10 次") || g.h.retryInfo("cc-x") != nil {
		t.Fatalf("试满了还在排: %+v %+v", in, g.h.retryInfo("cc-x"))
	}
	a, _ := g.h.s.status.get("cc-x")
	if a.Status != "error" || !strings.HasPrefix(a.Detail, "自动重试了 10 次还是断") || len(notices) != 1 || notices[0].Kind != "error" {
		t.Fatalf("试满了: %+v %+v", a, notices)
	}
	// 之后再断，是新的一串
	g.ev("UserPromptSubmit", hookInput{Prompt: "继续"})
	if in := g.lost(); !in.retrying || g.h.retryInfo("cc-x").Attempt != 1 {
		t.Fatalf("新的一串没从头数: %+v", g.h.retryInfo("cc-x"))
	}
}

// 真等一次：到点自己发
func TestAutoRetryTimer(t *testing.T) {
	g := newRetryRig(t, 30*time.Millisecond)
	g.lost()
	if g.sends() != 0 {
		t.Fatal("还没到点就发了")
	}
	for i := 0; i < 100 && g.sends() == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if g.sends() != 1 {
		t.Fatalf("到点没发: %d", g.sends())
	}
}

func TestAutoRetryResets(t *testing.T) {
	g := newRetryRig(t, time.Minute)
	again := func(what string, want int) {
		t.Helper()
		g.lost()
		if info := g.h.retryInfo("cc-x"); info == nil || info.Attempt != want {
			t.Fatalf("%s：该是第 %d 次，是 %+v", what, want, info)
		}
		g.h.retryNow("cc-x")
		g.ev("UserPromptSubmit", hookInput{Prompt: retryText})
	}
	again("头一次", 1)
	again("没接上", 2)
	g.ev("PostToolUse", hookInput{ToolName: "Bash", AgentID: "a123"})
	again("子代理跑完工具不算接上", 3)
	g.ev("PostToolUse", hookInput{ToolName: "Bash"})
	again("跑完过工具算接上了", 1)
	g.ev("SessionStart", hookInput{Source: "compact"})
	again("自动压缩不算", 2)
	g.ev("Stop", hookInput{})
	again("做完了一轮", 1)
	sent := g.sends()

	// 等着的时候你自己发话了：不替你发
	g.lost()
	g.ev("UserPromptSubmit", hookInput{Prompt: "算了，换个做法"})
	if g.h.retryInfo("cc-x") != nil {
		t.Fatal("自己发话了还在等")
	}
	g.h.retryNow("cc-x")
	// 页面上点了取消
	g.lost()
	g.h.retryCancel("cc-x")
	g.h.retryNow("cc-x")
	// 别的错
	if in := g.ev("StopFailure", hookInput{Error: []byte(`"rate_limit"`), LastMessage: "API Error: Rate limit reached"}); in.retrying {
		t.Fatal("限流不该重试")
	}
	// 子代理里的 StopFailure
	if in := g.ev("StopFailure", hookInput{LastMessage: lostMid, AgentID: "a123"}); in.retrying {
		t.Fatal("子代理的不管")
	}
	if g.sends() != sent || g.h.retryInfo("cc-x") != nil {
		t.Fatalf("不该发的发了: %d → %d，%+v", sent, g.sends(), g.h.retryInfo("cc-x"))
	}
}

// 没发成：不再试，补一条「出错了」；用不着发了（对话自己往下走了）就什么都不说
func TestAutoRetrySendFails(t *testing.T) {
	g := newRetryRig(t, time.Minute)
	var notices []Notice
	g.h.s.status.onNotice = func(n Notice) { notices = append(notices, n) }
	g.ev("UserPromptSubmit", hookInput{Prompt: "x", Cwd: "/w/proj"})

	g.err = errRetryMoot
	g.lost()
	g.h.retryNow("cc-x")
	if g.h.retryInfo("cc-x") != nil || len(notices) != 0 {
		t.Fatalf("用不着发: %+v %+v", g.h.retryInfo("cc-x"), notices)
	}

	g.err = errRetryTyping
	g.lost()
	g.h.retryNow("cc-x")
	if g.h.retryInfo("cc-x") != nil {
		t.Fatal("没发成还在等")
	}
	if len(notices) != 1 || notices[0].Kind != "error" || !strings.Contains(notices[0].Body, errRetryTyping.Error()) {
		t.Fatalf("没发成该补一条通知: %+v", notices)
	}
	// 没发成以后再断：从头数
	g.err = nil
	g.lost()
	if info := g.h.retryInfo("cc-x"); info == nil || info.Attempt != 1 {
		t.Fatalf("%+v", info)
	}
}

// rcweb 刚起来时补查：记录最后一条是刚出的那句「连接断了」才算数
func TestAutoRetryRecover(t *testing.T) {
	g := newRetryRig(t, time.Minute)
	dir := t.TempDir()
	line := func(typ, model, text string, at time.Time) string {
		return fmt.Sprintf(`{"type":%q,"timestamp":%q,"message":{"role":%q,"model":%q,"content":[{"type":"text","text":%q}]}}`+"\n",
			typ, at.UTC().Format(time.RFC3339Nano), typ, model, text)
	}
	tail := `{"type":"system","subtype":"turn_duration","durationMs":12}` + "\n" + `{"type":"last-prompt"}` + "\n"
	now := time.Now()
	for i, c := range []struct {
		what  string
		lines string
		want  bool
	}{
		{"刚断的", line("user", "", "修一下", now) + line("assistant", "claude-opus-5-5", "先看看", now) + line("assistant", "<synthetic>", lostMid, now) + tail, true},
		{"十分钟前断的，早就放着了", line("user", "", "修一下", now) + line("assistant", "<synthetic>", lostMid, now.Add(-10*time.Minute)) + tail, false},
		{"断了以后你又说了话", line("assistant", "<synthetic>", lostMid, now) + tail + line("user", "", "继续", now), false},
		{"别的错", line("assistant", "<synthetic>", "API Error: Rate limit reached", now) + tail, false},
		{"模型自己说的话", line("assistant", "claude-opus-5-5", lostMid, now) + tail, false},
	} {
		name := fmt.Sprintf("cc-r%d", i)
		path := filepath.Join(dir, name+".jsonl")
		if err := os.WriteFile(path, []byte(c.lines), 0o600); err != nil {
			t.Fatal(err)
		}
		g.h.s.status.update(name, true, func(a *agentState) { a.Status, a.Transcript = "running", path })
		got := g.h.retryRecover(name)
		a, _ := g.h.s.status.get(name)
		info := g.h.retryInfo(name)
		if got != c.want || (info != nil) != c.want || (a.Status == "error") != c.want {
			t.Errorf("%s：排上重试 = %v，该是 %v（状态 %s，%+v）", c.what, got, c.want, a.Status, info)
		}
		if c.want && info.Attempt != 1 {
			t.Errorf("%s：该从第 1 次数起: %+v", c.what, info)
		}
	}
}

// ---- codex ----

const atCapacity = "Selected model is at capacity. Please try a different model."

// codexRig：一份 rollout，往里追加几行、扫一遍，和 scanAgents 走的是同一条路（probeCodexFile → codexScanned）
type codexRig struct {
	*retryRig
	t       *testing.T
	path    string
	session string
	notices []Notice
}

func newCodexRig(t *testing.T) *codexRig {
	g := &codexRig{retryRig: newRetryRig(t, time.Minute), t: t, path: filepath.Join(t.TempDir(), "rollout.jsonl"), session: "s1"}
	g.h.s.chats = g.h
	g.h.s.cfg = &Config{TmuxBin: "false"} // 窗格一律看不到（真 tmux 不碰）
	g.h.s.status.onNotice = func(n Notice) { g.notices = append(g.notices, n) }
	return g
}

func (g *codexRig) add(lines ...string) {
	g.t.Helper()
	f, err := os.OpenFile(g.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		g.t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		fmt.Fprintln(f, l)
	}
}

func codexEv(at time.Time, payload string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":%s}`, at.UTC().Format(time.RFC3339Nano), payload)
}

func (g *codexRig) started(at time.Time, prompt string) {
	g.add(codexEv(at, `{"type":"task_started","turn_id":"t"}`),
		fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}}`, at.UTC().Format(time.RFC3339Nano), prompt))
}

func (g *codexRig) tool(at time.Time) {
	ts := at.UTC().Format(time.RFC3339Nano)
	g.add(fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call","call_id":"c1","name":"shell","arguments":"{}"}}`, ts),
		fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"ok"}}`, ts))
}

func (g *codexRig) failed(at time.Time, kind string) {
	g.add(codexEv(at, fmt.Sprintf(`{"type":"task_complete","turn_id":"t","last_agent_message":null,"error":{"message":%q,"codex_error_info":%s}}`, atCapacity, kind)))
}

func (g *codexRig) scan() agentState {
	g.t.Helper()
	p := g.h.s.probeCodexFile(codexFile{path: g.path, id: g.session, cwd: "/w/app"}, 7, &TmuxSession{Name: "cx-app"})
	g.h.s.codexScanned("cx-app", &p)
	a, _ := g.h.s.status.get("cx-app")
	return a
}

func (g *codexRig) attempt(what string, want int) *RetryInfo {
	g.t.Helper()
	info := g.h.retryInfo("cx-app")
	if want == 0 {
		if info != nil {
			g.t.Fatalf("%s：不该在等重试: %+v", what, info)
		}
		return nil
	}
	if info == nil || info.Attempt != want || info.At == 0 {
		g.t.Fatalf("%s：该在等第 %d 次，是 %+v", what, want, info)
	}
	return info
}

// 模型满载：认出来、排上、发出去、接着数、接上了从头数、等着的时候你自己说了话、取消、别的错、试满了
func TestCodexAutoRetry(t *testing.T) {
	g := newCodexRig(t)
	now := time.Now()
	at := func(sec int) time.Time { return now.Add(time.Duration(sec) * time.Millisecond * 10) }

	g.started(at(0), "修一下解析器")
	g.tool(at(1))
	if a := g.scan(); a.Status != "running" {
		t.Fatalf("%+v", a)
	}
	g.attempt("在跑", 0)

	// 跑了一阵以后模型满载停了
	g.failed(at(2), `"server_overloaded"`)
	before := time.Now()
	a := g.scan()
	info := g.attempt("满载了", 1)
	if a.Status != "error" || !strings.Contains(a.Detail, "at capacity") || info.What != "模型满载" {
		t.Fatalf("%+v %+v", a, info)
	}
	if wait := time.UnixMilli(info.At).Sub(before); wait < time.Minute-time.Second || wait > time.Minute+time.Second {
		t.Fatalf("第 1 次该等 1 分钟，排的是 %v", wait)
	}
	g.scan() // 同一次错又扫到一遍：不重复数
	g.attempt("又扫了一遍", 1)
	if len(g.notices) != 0 {
		t.Fatalf("排上续接了不该发「出错了」: %+v", g.notices)
	}

	g.h.retryNow("cx-app")
	if g.sends() != 1 || !strings.Contains(g.texts[0], "模型满载") || !strings.Contains(g.texts[0], "继续") {
		t.Fatalf("发的: %d %q", g.sends(), g.texts)
	}
	if info := g.h.retryInfo("cx-app"); info == nil || info.At != 0 {
		t.Fatalf("刚发出去该显示正在重试: %+v", info)
	}
	// 发的那句开始跑了，又满载
	g.started(at(3), g.texts[0])
	if a := g.scan(); a.Status != "running" {
		t.Fatalf("%+v", a)
	}
	g.attempt("续上的那一轮在跑", 0)
	g.failed(at(4), `"server_overloaded"`)
	g.scan()
	g.attempt("又满载", 2)

	// 一下子又失败了，两遍扫之间没见着它在跑：照样接着数
	g.h.retryNow("cx-app")
	g.started(at(5), g.texts[1])
	g.failed(at(6), `"server_overloaded"`)
	g.scan()
	g.attempt("没见着在跑就又满载", 3)

	// 晚到的一遍扫（续接之前在跑的样子）不算数
	stale := agentProbe{scanInfo: scanInfo{Agent: agentCodex, SessionID: "s1", Status: "busy"}, turnAt: at(5).UnixMilli()}
	g.h.codexRetry("cx-app", &stale)
	g.attempt("晚到的扫", 3)

	// 续上以后跑完过工具：接上过了，再满载从头数
	g.h.retryNow("cx-app")
	g.started(at(7), g.texts[2])
	g.tool(at(8))
	g.failed(at(9), `"server_overloaded"`)
	g.scan()
	g.attempt("接上过", 1)

	// 替你发的那句两遍扫之间就做完了：上一遍记的还是「出错了」，照样报「做完了」
	g.h.retryNow("cx-app")
	g.started(at(9), g.texts[3])
	g.add(codexEv(at(9).Add(time.Millisecond), `{"type":"task_complete","turn_id":"t","last_agent_message":"接上了"}`))
	if a := g.scan(); a.Status != "done" || len(g.notices) != 1 || g.notices[0].Title != "Codex 做完了" {
		t.Fatalf("%+v %+v", a, g.notices)
	}
	g.attempt("续上了", 0)
	g.started(at(9).Add(2*time.Millisecond), "再改改")
	g.failed(at(9).Add(3*time.Millisecond), `"server_overloaded"`)
	g.scan()
	g.attempt("又满载", 1)

	// 页面上点了取消：这次错不再管，再扫也不排
	g.h.retryCancel("cx-app")
	g.scan()
	g.attempt("取消了", 0)

	// 等着的时候你自己发了话
	g.started(at(10), "换个做法")
	g.failed(at(11), `{"response_stream_disconnected":{"http_status_code":null}}`)
	g.scan()
	if info := g.attempt("流断了", 1); info.What != "连接断了" {
		t.Fatalf("%+v", info)
	}
	g.started(at(12), "算了，我自己看")
	g.scan()
	g.attempt("自己发话了", 0)
	sent := g.sends()
	g.h.retryNow("cx-app")
	// 正常做完
	g.add(codexEv(at(13), `{"type":"task_complete","turn_id":"t","last_agent_message":"好了"}`))
	if a := g.scan(); a.Status == "error" || g.sends() != sent {
		t.Fatalf("%+v，发了 %d → %d", a, sent, g.sends())
	}

	// 限额用完：等多久也没用，照常报出错
	g.started(at(14), "再来")
	g.scan()
	n0 := len(g.notices)
	g.failed(at(15), `"usage_limit_exceeded"`)
	if a := g.scan(); a.Status != "error" || len(g.notices) != n0+1 || g.notices[n0].Title != "Codex 出错了" {
		t.Fatalf("%+v %+v", a, g.notices)
	}
	g.attempt("限额用完", 0)

	// 一直满载：试满 10 次（每次最多等 10 分钟），第 11 次照常报出错
	g.started(at(16), "接着来")
	g.scan()
	n0 = len(g.notices)
	for n := 1; n <= retryMax; n++ {
		g.failed(at(16+2*n), `"server_overloaded"`)
		before := time.Now()
		g.scan()
		info := g.attempt(fmt.Sprintf("一直满载第 %d 次", n), n)
		want := min(time.Minute<<(n-1), codexRetryLimit)
		if wait := time.UnixMilli(info.At).Sub(before); wait < want-time.Second || wait > want+time.Second {
			t.Fatalf("第 %d 次该等 %v，排的是 %v", n, want, wait)
		}
		g.h.retryNow("cx-app")
		g.started(at(17+2*n), "x")
	}
	g.failed(at(40), `"server_overloaded"`)
	a = g.scan()
	g.attempt("试满了", 0)
	if !strings.HasPrefix(a.Detail, "自动重试了 10 次还是模型满载") || len(g.notices) != n0+1 || g.notices[n0].Kind != "error" {
		t.Fatalf("%+v %+v", a, g.notices[n0:])
	}
}

// rcweb 刚起来（或者刚装上这个功能）才看见的错：两分钟以内的接着续，更早的不管
func TestCodexAutoRetryFresh(t *testing.T) {
	g := newCodexRig(t)
	g.started(time.Now().Add(-time.Hour), "x")
	g.failed(time.Now().Add(-30*time.Minute), `"server_overloaded"`)
	g.scan()
	g.attempt("半小时前的", 0)

	g = newCodexRig(t)
	g.started(time.Now().Add(-time.Hour), "x")
	g.failed(time.Now().Add(-time.Minute), `"server_overloaded"`)
	g.scan()
	g.attempt("一分钟前的", 1)
	// 换了个会话：不接着替原来那个发
	g.session = "s2"
	os.Remove(g.path)
	g.started(time.Now(), "新的")
	g.scan()
	g.attempt("换了会话", 0)
}

func TestCodexPlan(t *testing.T) {
	for _, c := range []struct {
		kind, msg string
		ok        bool
	}{
		{"server_overloaded", atCapacity, true},
		{"", atCapacity, true}, // 老版本没有 codex_error_info
		{"response_stream_disconnected", "stream disconnected before completion", true},
		{"internal_server_error", "500", true},
		{"usage_limit_exceeded", "You’ve hit your usage limit.", false},
		{"cyber_policy", "This content was flagged", false},
		{"http_connection_failed", "unexpected status 400", false},
		{"other", "workspace routing discovery failed", false},
	} {
		if _, ok := codexPlan(c.kind, c.msg); ok != c.ok {
			t.Errorf("%s %q：该 %v", c.kind, c.msg, c.ok)
		}
	}
}
