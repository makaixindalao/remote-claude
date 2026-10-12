package main

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// 连接断了自动重试。API 的流在回复中途断掉（代理重启、网络抖了一下）时，claude 这一轮就停在
// 「API Error: Connection lost mid-response. The response above may be incomplete.」上，等人来说一句「继续」——
// 连不上、限流这些它自己会退避着重试，流已经开始了才断的这种不会。挂着 hooks 的 claude 这时报 StopFailure，
// last_assistant_message 就是那句提示：认出是这一类，就替你等一会儿、往 TUI 里发一句 retryText。
//
//	等多久    第 n 次重试之前等 retryBase × 2^(n-1)：1、2、4 … 512 秒
//	最多几次  连着 retryMax 次都没接上就不再试，照常报「出错了」
//	算接上了  这一轮正常做完（Stop），或者重试以后跑完过一个工具（那次回复是整个收到了的）：下次断了从头数
//	不替你发  你自己发了话（网页上、终端里都算）、页面上点了取消、对话自己往下走了（后台任务做完，claude 接着处理）、
//	          输入框里有打了一半的字、终端里弹着对话框
//
// 都只记在内存里，rcweb 重启就没了；重启的那一两秒里 hook 也报不进来 —— 而重启本身就可能把流掐断（代理进程跟着
// rcweb 一起被重启的时候）。所以刚起来时补查一遍（retryCatchUp）：会话文件最后一条是刚出的那句提示，就当成刚收到
// StopFailure，从第 1 次数起。没挂 hooks 的 claude（扫出来的，见 tmux_scan.go）没有 StopFailure，不管。

const (
	retryBase = time.Second
	retryMax  = 10
	// 替你说的那句话。出错的那句提示不进模型的上下文，它不知道刚才断过，所以把原因说上；末尾标明不是人打的
	retryText = "刚才连接中断，回复没传完，请接着中断的地方继续。（自动重试）"
	// 发出去以后页面上先显示「正在重试」，等它的 UserPromptSubmit 把状态改成运行中；这么久还没等到就不显示了
	retryEcho = 10 * time.Second
	// rcweb 刚起来时补查：出错的那句是这么久以内的才算数，更早的是你早就看见、放着没管的
	retryFresh = 2 * time.Minute
)

// RetryInfo：对话页上那一条「N 秒后自动重试」
type RetryInfo struct {
	Attempt int   `json:"attempt"`      // 这是第几次重试（从 1 数）
	Max     int   `json:"max"`          // 最多几次
	At      int64 `json:"at,omitempty"` // 到这个时刻（服务器的毫秒）发；没有 = 正在发
}

type retryState struct {
	n     int         // 这一串断线里排过几次重试了
	seq   int         // 每排一次加一：定时器到点时对不上，就是被取消或者顶掉了
	timer *time.Timer // 等着发的那一次
	at    time.Time   // 它什么时候发；零值 = 没在等
	sent  time.Time   // 什么时候发出去的，还没见着它的 UserPromptSubmit；零值 = 没在等这个
}

// retrier：各个对话的自动重试数到哪了（tmux 会话名 →）
type retrier struct {
	mu   sync.Mutex
	m    map[string]*retryState
	base time.Duration                                // 0 = retryBase，测试里改短
	send func(name string, current func() bool) error // nil = chatHub.retrySend，测试里换掉
}

// retryable：这句出错提示是不是「流在中途断了」那一类。claude 2.1.296 里一共这些（前面都带 API Error）：
// 连接断了、服务端中途出错、流停了 / 坏了 / 少了一截、电脑睡了，各有两种结尾 —— 已经出了一部分字的
// 「The response above may be incomplete.」，一个字都没出来的「… response was produced. Try again.」
func retryable(msg string) bool {
	msg = strings.TrimSpace(msg)
	return strings.HasPrefix(msg, "API Error") &&
		(strings.HasSuffix(msg, "The response above may be incomplete.") || strings.HasSuffix(msg, "response was produced. Try again."))
}

func (r *retrier) dropLocked(name string) {
	if st := r.m[name]; st != nil {
		if st.timer != nil {
			st.timer.Stop()
		}
		delete(r.m, name)
	}
}

// retryHook：claude 的每个 hook 事件在记状态之前先过一遍这里（见 hooks.go 的 handleHook）。
// 是连接断了的 StopFailure 就排上重试、标 in.retrying（先不发「出错了」的通知）；试满了写 in.note
func (h *chatHub) retryHook(name string, in *hookInput) {
	if in.AgentID != "" {
		return // 子代理里的事：主对话这一轮接没接上不看它
	}
	r := &h.retries
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.m[name]
	switch in.Event {
	case "StopFailure":
		if !retryable(in.LastMessage) {
			r.dropLocked(name) // 别的错（限流、登录失效……）：等多久也没用
			return
		}
		if st != nil && st.n >= retryMax {
			in.note = fmt.Sprintf("自动重试了 %d 次还是断", st.n)
			log.Printf("连接断了，%s 自动重试了 %d 次还是断，不再试了", name, st.n)
			r.dropLocked(name)
			return
		}
		if st == nil {
			st = &retryState{}
			if r.m == nil {
				r.m = map[string]*retryState{}
			}
			r.m[name] = st
		}
		if st.timer != nil {
			st.timer.Stop()
		}
		st.n++
		st.seq++
		base := r.base
		if base <= 0 {
			base = retryBase
		}
		wait := base << (st.n - 1)
		seq := st.seq
		st.at, st.sent = time.Now().Add(wait), time.Time{}
		st.timer = time.AfterFunc(wait, func() { h.retryFire(name, seq) })
		in.retrying = true
		log.Printf("连接断了，%s %v 后自动重试（第 %d / %d 次）：%s", name, wait, st.n, retryMax, oneLine(in.LastMessage, 120))
	case "UserPromptSubmit":
		if st == nil {
			return
		}
		if !st.sent.IsZero() && strings.TrimSpace(unwrapPasted(in.Prompt)) == retryText {
			st.sent = time.Time{} // 是替你发的那句：这一串还没完，再断了接着数
			return
		}
		r.dropLocked(name) // 你自己发话了
	case "PostToolUse", "PostToolUseFailure", "Stop", "SessionEnd":
		r.dropLocked(name) // 接上了 / 做完了 / 退出了
	case "SessionStart":
		if in.Source != "compact" { // 自动压缩是一轮中间的事，别的（/clear、/resume）都是换了个对话
			r.dropLocked(name)
		}
	}
}

// retryCatchUp：rcweb 刚起来时补查一遍每个挂着 hooks 的 claude（见文件开头）
func (h *chatHub) retryCatchUp() {
	for name, a := range h.s.status.chats() {
		if normAgent(a.Agent) == agentClaude && !a.Scanned && h.s.tmuxHas(name) {
			h.retryRecover(name)
		}
	}
}

// retryRecover：这个对话的记录最后一条是不是刚出的「连接断了」——是就补一个 StopFailure（状态改成出错、排上重试）
func (h *chatHub) retryRecover(name string) bool {
	var msg string
	var at int64
	h.withEntries(name, func(entries []Entry, _ int, _ string) {
		if n := len(entries); n > 0 {
			// CLI 自己补的那句：assistant、没有模型（<synthetic>）、只有一段字
			if e := entries[n-1]; e.Role == "assistant" && e.Model == "" && len(e.Blocks) == 1 && e.Blocks[0].T == "text" {
				msg, at = e.Blocks[0].Text, stampedAt("", e.TS).t
			}
		}
	})
	if !retryable(msg) || time.Since(time.UnixMilli(at)) > retryFresh {
		return false
	}
	in := hookInput{Event: "StopFailure", Error: []byte(`"server_error"`), LastMessage: msg}
	h.retryHook(name, &in)
	h.s.status.event(name, agentClaude, in)
	return in.retrying
}

// retryInfo：页面上要显示的。没在等、也不是刚发出去就是 nil
func (h *chatHub) retryInfo(name string) *RetryInfo {
	r := &h.retries
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.m[name]
	switch {
	case st == nil:
		return nil
	case !st.at.IsZero():
		return &RetryInfo{Attempt: st.n, Max: retryMax, At: st.at.UnixMilli()}
	case !st.sent.IsZero() && time.Since(st.sent) < retryEcho:
		return &RetryInfo{Attempt: st.n, Max: retryMax}
	}
	return nil
}

// retryFire：到点了（或者页面上点了「现在重试」），发那句话。seq 对不上 = 这一次已经被取消或者顶掉了
func (h *chatHub) retryFire(name string, seq int) {
	r := &h.retries
	current := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		st := r.m[name]
		return st != nil && st.seq == seq
	}
	r.mu.Lock()
	st := r.m[name]
	if st == nil || st.seq != seq || st.at.IsZero() {
		r.mu.Unlock()
		return
	}
	if st.timer != nil {
		st.timer.Stop()
	}
	n := st.n
	st.timer, st.at, st.sent = nil, time.Time{}, time.Now()
	send := r.send
	r.mu.Unlock()
	if send == nil {
		send = h.retrySend
	}
	h.changed(name) // 页面上从倒计时换成「正在重试」
	err := send(name, current)
	if err == nil {
		log.Printf("连接断了，替 %s 发了「继续」（第 %d / %d 次）", name, n, retryMax)
		return
	}
	r.mu.Lock()
	if st := r.m[name]; st != nil && st.seq == seq {
		r.dropLocked(name)
	}
	r.mu.Unlock()
	h.changed(name)
	if errors.Is(err, errRetryMoot) {
		return // 用不着发了，不是没发成
	}
	// 没发成就不再试：多半是有人正在终端里（打了一半的字、开着对话框）。排上重试时没发「出错了」，这里补上
	log.Printf("连接断了，替 %s 自动重试（第 %d 次）没发出去: %v", name, n, err)
	h.mu.Lock()
	rm := h.rooms[name]
	h.mu.Unlock()
	if rm != nil {
		rm.mu.Lock()
		rm.broadcastLocked(map[string]string{"type": "notice", "message": "连接断了，自动重试没发出去：" + err.Error()})
		rm.mu.Unlock()
	}
	if h.s.status != nil {
		a, _ := h.s.status.get(name)
		h.s.status.note(name, Notice{Kind: "error", Title: agentName(a.Agent) + " 出错了", Body: "连接断了，自动重试没发出去：" + err.Error()})
	}
}

// retryNow：页面上点了「现在重试」，不等了
func (h *chatHub) retryNow(name string) {
	r := &h.retries
	r.mu.Lock()
	st := r.m[name]
	if st == nil || st.at.IsZero() {
		r.mu.Unlock()
		return
	}
	seq := st.seq
	r.mu.Unlock()
	h.retryFire(name, seq)
}

// retryCancel：页面上点了「取消」。这一串到此为止，状态还是「出错了」，要接着做自己说一句
func (h *chatHub) retryCancel(name string) {
	r := &h.retries
	r.mu.Lock()
	r.dropLocked(name)
	r.mu.Unlock()
	h.changed(name)
}

var (
	errRetryMoot   = errors.New("用不着重试了")
	errRetryTyping = errors.New("终端的输入框里有没发出去的字")
)

// retrySend：往 TUI 里敲 retryText 再回车。和 submit 不一样的两处：输入框里有字就不发（有人在终端里打了一半，
// 接在后面一回车就把他那半句也发出去了）；字是敲进去的，不是粘贴 —— 粘贴的会被包成 <pasted_content>，
// 模型不一定把它当成你说的话。current 说这一次还作不作数
func (h *chatHub) retrySend(name string, current func() bool) error {
	a, ok := h.s.status.chat(name)
	if !ok || normAgent(a.Agent) != agentClaude {
		return errRetryMoot
	}
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	// 等这把锁的工夫（你正好在发话）可能已经用不着了；会话文件里这一轮又开着也一样：
	// 你说了话，或者后台任务做完、claude 自己接着往下处理了
	if !current() {
		return errRetryMoot
	}
	// StopFailure 比会话文件里出错的那一行早到一点：刚报上来就发（页面上点了「现在重试」）时文件里这一轮还开着，等几下再算数
	for i := 0; ; i++ {
		if open, _ := h.turnOpen(name, a); !open {
			break
		}
		if i >= 10 {
			return errRetryMoot
		}
		time.Sleep(200 * time.Millisecond)
	}
	styled, plain, err := h.s.captureStyled(name)
	if err != nil {
		return errors.New("tmux 会话不在了")
	}
	if !inputReady(plain) {
		return errDialog
	}
	if promptText(styled) != "" {
		return errRetryTyping
	}
	if err := h.s.keys(name, "-l", retryText); err != nil {
		return err
	}
	time.Sleep(150 * time.Millisecond)
	if err := h.s.keys(name, "Enter"); err != nil {
		return err
	}
	// 和 submit 一样：字一直还在输入框里就是回车没被收下，再按一次；还不行就报出来
	for i := 0; i < 20; i++ {
		time.Sleep(200 * time.Millisecond)
		styled, plain, err := h.s.captureStyled(name)
		if err != nil || !inputReady(plain) || promptText(styled) == "" {
			return nil
		}
		if i == 9 {
			_ = h.s.keys(name, "Enter")
		}
	}
	return errNotSent
}
