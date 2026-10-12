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
	h    *chatHub
	mu   sync.Mutex
	sent int
	err  error // 下一次发的结果
}

func newRetryRig(t *testing.T, base time.Duration) *retryRig {
	g := &retryRig{h: newChatHub(&Server{status: newStatusStore(t.TempDir())})}
	g.h.retries.base = base
	g.h.retries.send = func(string, func() bool) error {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.sent++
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
