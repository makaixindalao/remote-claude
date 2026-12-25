package main

import (
	"cmp"
	"errors"
	"fmt"
	"log"
	"regexp"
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
//
// agy 也走这一套（agy_scan.go 的 agyConvState 填 p.fail，能续接的错见 agyPlan）。
//
// codex 也一样续接（codexRetry）：它这一轮因为「Selected model is at capacity. Please try a different model.」这类错停下时，
// 会话文件里那一轮的 task_complete 带着 error（见 tmux_agents.go 的 codexFailure）。codex 没有 hooks，是扫的时候看出来的
// （没开着页面也每 15 秒扫一遍），所以「你自己发了话」「接上了」也都按扫出来的状态算，见 codexRetry。重启后不用补查：
// 起来后第一遍扫就看得见，同样只认 retryFresh 以内出的错。

const (
	retryBase = time.Second
	retryMax  = 10
	// 替你说的那句话。出错的那句提示不进模型的上下文，它不知道刚才断过，所以把原因说上；末尾标明不是人打的
	retryText = "刚才连接中断，回复没传完，请接着中断的地方继续。（自动重试）"
	// 发出去以后页面上先显示「正在重试」，等它的 UserPromptSubmit 把状态改成运行中；这么久还没等到就不显示了
	retryEcho = 10 * time.Second
	// rcweb 刚起来时补查：出错的那句是这么久以内的才算数，更早的是你早就看见、放着没管的
	retryFresh = 2 * time.Minute
	// codex：模型满载往往要过一阵才好，codex 报出来之前自己也已经重试过几次了，所以起步晚一点、每次最多等 10 分钟：
	// 10、20、40 … 320 秒，之后都是 10 分钟，十次一共五十分钟上下
	codexRetryBase  = 10 * time.Second
	codexRetryLimit = 10 * time.Minute
)

// retryPlan：一类错怎么重试
type retryPlan struct {
	what  string        // 页面上、通知里怎么说这次停下：连接断了 / 模型满载
	text  string        // 替你说的那句
	base  time.Duration // 第 n 次之前等 base × 2^(n-1)
	limit time.Duration // 一次最多等这么久；0 = 不封顶
}

var claudeLost = retryPlan{what: "连接断了", text: retryText, base: retryBase}

func codexRetryPlan(what, why string) retryPlan {
	return retryPlan{what: what, text: "刚才" + why + "，这一轮中途停了，请接着停下的地方继续。（自动重试）", base: codexRetryBase, limit: codexRetryLimit}
}

// codex 的哪几类错替你续接（codex_error_info，0.166 的 CodexErrorInfo）：一会儿就可能好的 —— 模型满载、服务端出错、
// 连不上 / 流断了（codex 自己重试过几次才报出来的）。限额用完（usage_limit_exceeded，要等几个小时）、内容被拦（cyber_policy……）、
// 上下文满了、登录失效、请求有问题这些等多久也没用，不管；http_connection_failed 也不管：带的状态码可能是 4xx
var codexPlans = map[string]retryPlan{
	"server_overloaded":                 codexRetryPlan("模型满载", "模型满载"),
	"internal_server_error":             codexRetryPlan("服务端出错", "服务端出错"),
	"response_stream_disconnected":      codexRetryPlan("连接断了", "连接中断"),
	"response_stream_connection_failed": codexRetryPlan("连接断了", "连接中断"),
	"response_too_many_failed_attempts": codexRetryPlan("连接断了", "连接中断"),
}

// codexPlan：codex 的这次错要不要续接、怎么续。老版本没有 codex_error_info 的，认那句话
func codexPlan(kind, msg string) (retryPlan, bool) {
	if p, ok := codexPlans[kind]; ok {
		return p, true
	}
	if kind == "" {
		if strings.Contains(msg, "Selected model is at capacity") {
			return codexPlans["server_overloaded"], true
		}
		if strings.Contains(strings.ToLower(msg), "network issue connecting to the server") {
			return codexPlans["response_stream_connection_failed"], true
		}
	}
	return retryPlan{}, false
}

// agy 的错：agy 自己对 429 / 5xx / 断网会先重试几次，都不行了才把错给人看（should_show_user，见 agy.go 的 agyErrorText），
// 所以看得见的就是重试完了还不行的。模型满载 agy 不重试（「Do not retry quota or capacity errors」），一出就停下了。
// 额度用完（quota、usage limit，要等几个小时）、内容被拦、404、登录 / 权限的错等多久也没用，不管
var (
	agyCapacityRe   = regexp.MustCompile(`(?i)no capacity available|capacity[_ ]exhausted|overloaded|high demand|high traffic|temporarily (unavailable|disabled)|congest`)
	agyHopelessRe   = regexp.MustCompile(`(?i)quota|usage limit|rate limit|content safety|safety filter|NOT_FOUND|PERMISSION_DENIED|UNAUTHENTICATED|INVALID_ARGUMENT|FAILED_PRECONDITION|\b(code|HTTP) 4\d\d\b|log ?in|credential|auth`)
	agyServerRe     = regexp.MustCompile(`(?i)\bUNAVAILABLE\b|\bINTERNAL\b|DEADLINE_EXCEEDED|\b(code|HTTP) 5\d\d\b|server error|bad gateway`)
	agyConnLostRe   = regexp.MustCompile(`(?i)stream reading error|unexpected EOF|request failed|transport error|network (issue|error)|connection (lost|dropped|reset|refused|closed)|broken pipe|timed? ?out|context deadline exceeded|http2|\bEOF\b|API error \(attempt`)
	agyPlanOverload = codexRetryPlan("模型满载", "模型满载")
	agyPlanServer   = codexRetryPlan("服务端出错", "服务端出错")
	agyPlanLost     = codexRetryPlan("连接断了", "连接中断")
)

// agyPlan：agy 的这次错要不要续接、怎么续（msg 是给人看的那句报错）
func agyPlan(msg string) (retryPlan, bool) {
	switch {
	case agyCapacityRe.MatchString(msg):
		return agyPlanOverload, true
	case agyHopelessRe.MatchString(msg):
		return retryPlan{}, false
	case agyServerRe.MatchString(msg):
		return agyPlanServer, true
	case agyConnLostRe.MatchString(msg):
		return agyPlanLost, true
	}
	return retryPlan{}, false
}

// scanPlan：扫出来的这次错（codex、agy、omp、opencode）要不要续接
func scanPlan(agent, kind, msg string) (retryPlan, bool) {
	switch normAgent(agent) {
	case agentAgy:
		return agyPlan(msg)
	case agentOmp:
		return ompPlan(msg)
	case agentOpencode:
		return opencodePlan(msg)
	case agentDsh:
		return dshPlan(msg)
	}
	return codexPlan(kind, msg)
}

// RetryInfo：对话页上那一条「N 秒后自动重试」
type RetryInfo struct {
	Attempt int    `json:"attempt"`      // 这是第几次重试（从 1 数）
	Max     int    `json:"max"`          // 最多几次
	At      int64  `json:"at,omitempty"` // 到这个时刻（服务器的毫秒）发；没有 = 正在发
	What    string `json:"what"`         // 为什么停的：连接断了 / 模型满载 / 服务端出错
}

type retryState struct {
	plan  retryPlan
	n     int         // 这一串断线里排过几次重试了
	seq   int         // 每排一次加一：定时器到点时对不上，就是被取消或者顶掉了
	timer *time.Timer // 等着发的那一次
	at    time.Time   // 它什么时候发；零值 = 没在等
	sent  time.Time   // 什么时候发出去的，还没见着它的 UserPromptSubmit；零值 = 没在等这个

	// codex：正在续接的是哪个会话里、哪一刻出的错（毫秒）
	session string
	failAt  int64
}

// retrier：各个对话的自动重试数到哪了（tmux 会话名 →）
type retrier struct {
	mu   sync.Mutex
	m    map[string]*retryState
	seen map[string]int64                                   // codex：各个对话处理过的最近一次错是哪一刻出的。同一次错每遍扫都看得见，只认一次
	base time.Duration                                      // 0 = 各类错自己的（retryPlan.base），测试里改短
	send func(name, text string, current func() bool) error // nil = chatHub.retrySend，测试里换掉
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

// startLocked：这个对话开始一串新的重试
func (r *retrier) startLocked(name string, plan retryPlan) *retryState {
	st := &retryState{plan: plan}
	if r.m == nil {
		r.m = map[string]*retryState{}
	}
	r.m[name] = st
	return st
}

// scheduleLocked：排上下一次（st.n 加一），返回要等多久。到点调 retryFire
func (h *chatHub) scheduleLocked(name string, st *retryState) time.Duration {
	if st.timer != nil {
		st.timer.Stop()
	}
	st.n++
	st.seq++
	base := cmp.Or(h.retries.base, st.plan.base, retryBase)
	wait := base << (st.n - 1)
	if st.plan.limit > 0 && wait > st.plan.limit {
		wait = st.plan.limit
	}
	seq := st.seq
	st.at, st.sent = time.Now().Add(wait), time.Time{}
	st.timer = time.AfterFunc(wait, func() { h.retryFire(name, seq) })
	return wait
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
			st = r.startLocked(name, claudeLost)
		}
		wait := h.scheduleLocked(name, st)
		in.retrying = true
		log.Printf("连接断了，%s %v 后自动重试（第 %d / %d 次）：%s", name, wait, st.n, retryMax, oneLine(in.LastMessage, 120))
	case "UserPromptSubmit":
		if st == nil {
			return
		}
		if !st.sent.IsZero() && strings.TrimSpace(unwrapPasted(in.Prompt)) == st.plan.text {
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
		return &RetryInfo{Attempt: st.n, Max: retryMax, At: st.at.UnixMilli(), What: st.plan.what}
	case !st.sent.IsZero() && time.Since(st.sent) < retryEcho:
		return &RetryInfo{Attempt: st.n, Max: retryMax, What: st.plan.what}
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
	n, plan := st.n, st.plan
	st.timer, st.at, st.sent = nil, time.Time{}, time.Now()
	send := r.send
	r.mu.Unlock()
	if send == nil {
		send = h.retrySend
	}
	h.changed(name) // 页面上从倒计时换成「正在重试」
	err := send(name, plan.text, current)
	if err == nil {
		log.Printf("%s，替 %s 发了「继续」（第 %d / %d 次）", plan.what, name, n, retryMax)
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
	log.Printf("%s，替 %s 自动重试（第 %d 次）没发出去: %v", plan.what, name, n, err)
	h.mu.Lock()
	rm := h.rooms[name]
	h.mu.Unlock()
	if rm != nil {
		rm.mu.Lock()
		rm.broadcastLocked(map[string]string{"type": "notice", "message": plan.what + "，自动重试没发出去：" + err.Error()})
		rm.mu.Unlock()
	}
	if h.s.status != nil {
		a, _ := h.s.status.get(name)
		h.s.status.note(name, Notice{Kind: "error", Title: agentName(a.Agent) + " 出错了", Body: plan.what + "，自动重试没发出去：" + err.Error()})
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

// retrySend：往 TUI 里打 text 再回车。和 submit 不一样的两处：输入框里有字就不发（有人在终端里打了一半，
// 接在后面一回车就把他那半句也发出去了）；claude 的字是敲进去的，不是粘贴 —— 粘贴的会被包成 <pasted_content>，
// 模型不一定把它当成你说的话。codex 照常粘贴（它不包；一个个敲进去反倒会被它当成粘贴，回车成了换行）。
// current 说这一次还作不作数
func (h *chatHub) retrySend(name, text string, current func() bool) error {
	a, ok := h.s.status.chat(name)
	if !ok {
		return errRetryMoot
	}
	agent := normAgent(a.Agent)
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	// 等这把锁的工夫（你正好在发话）可能已经用不着了；会话文件里这一轮又开着也一样：
	// 你说了话，或者后台任务做完、claude 自己接着往下处理了
	if !current() {
		return errRetryMoot
	}
	// 原生 ACP / stream / app-server 对话不依赖磁盘 JSONL offset，直接以实时轮次状态判断是否就绪，避免被 turnOpen 的 rm.offset != 0 误拦
	if h.s.isACPChat(name) {
		return h.sendACPRetry(name, a.SessionID, text, current)
	}
	if h.s.isNativeStreamChat(name) {
		return h.sendNativeStreamRetry(name, a.SessionID, text, current)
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
	if !current() {
		return errRetryMoot
	}
	if t, ok := h.s.orca.chat(name); ok {
		_, err := h.s.orca.chatSend(t, text)
		return err
	}
	styled, plain, err := h.s.captureStyled(name)
	if err != nil {
		return errors.New("tmux 会话不在了")
	}
	if !inputReadyFor(agent, plain) {
		return errDialog
	}
	if promptTextFor(agent, styled) != "" {
		return errRetryTyping
	}
	if scannedAgent(agent) {
		err = h.s.paste(name, text)
	} else {
		err = h.s.keys(name, "-l", text)
	}
	if err != nil {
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
		if err != nil || !inputReadyFor(agent, plain) || promptTextFor(agent, styled) == "" {
			return nil
		}
		if i == 9 {
			_ = h.s.keys(name, "Enter")
		}
	}
	return errNotSent
}

// codexRetry：扫到一个 codex / agy 的样子、记进状态之前过一遍这里（tmux_scan.go 的 codexScanned），它们的 retryHook。
// 返回 true = 正在替它续接，这次「出错了」先不通知；试满了写进 p.Detail。按扫出来的状态：
//
//	出错了    是新出的错（同一次错每遍扫都看得见，只认一次）、能续接的那几类（codexPlans）就排上下一次；
//	          出错的这一轮里跑完过工具、说完过话的算接上过，从第 1 次数。起来以后才看见的、早就出了的错不管（retryFresh）
//	在跑      还在倒计时的：你自己发了话（网页上、终端里都算），或者对话自己往下走了，不替你发了；
//	          刚替你发出去的：那句话开始跑了，接着等它的结果
//	别的      做完了、你按 Esc 打断了：这一串到此为止
//
// 同一个对话可能有好几遍扫同时在跑，晚到的一份可能是更早的样子：比正在续接的那次错还早的不算数
func (h *chatHub) codexRetry(name string, p *agentProbe) bool {
	r := &h.retries
	r.mu.Lock()
	st := r.m[name]
	f := p.fail
	if p.Status != "error" {
		f = nil
	}
	retrying, poke, gaveUp := false, false, ""
	switch {
	case f != nil:
		if f.at <= r.seen[name] {
			retrying = st != nil // 这次错已经处理过了
			break
		}
		if r.seen == nil {
			r.seen = map[string]int64{}
		}
		r.seen[name] = f.at
		plan, ok := scanPlan(p.Agent, f.kind, f.msg)
		if !ok {
			r.dropLocked(name) // 别的错：等多久也没用
			break
		}
		if st != nil && st.session != p.SessionID {
			r.dropLocked(name)
			st = nil
		}
		if st == nil && time.Since(time.UnixMilli(f.at)) > retryFresh {
			break // 早就出的错：rcweb 刚起来才看见的，或者放着没管的
		}
		if st == nil {
			st = r.startLocked(name, plan)
		}
		st.plan, st.session, st.failAt = plan, p.SessionID, f.at
		if f.worked {
			st.n = 0 // 上次续上以后跑完过工具、说完过话：接上过了，这是新的一串
		}
		if st.n >= retryMax {
			gaveUp = fmt.Sprintf("自动重试了 %d 次还是%s", st.n, plan.what)
			p.Detail = oneLine(gaveUp+"："+f.msg, 180)
			r.dropLocked(name)
			break
		}
		wait := h.scheduleLocked(name, st)
		retrying, poke = true, true
		log.Printf("%s，%s %v 后自动续接（第 %d / %d 次）：%s", plan.what, name, wait, st.n, retryMax, oneLine(f.msg, 120))
	case st == nil:
	case st.session != p.SessionID:
		r.dropLocked(name) // 换了个会话（/new、/resume）
	case p.turnAt < st.failAt:
		// 比正在续接的那次错还早的样子（晚到的一遍扫）：不算数
	case p.Status == "busy" || p.Status == "waiting":
		if !st.at.IsZero() {
			r.dropLocked(name)
			log.Printf("%s 自己又开始跑了，不替它续接了", name)
		} else {
			st.sent = time.Time{} // 替你发的那句开始跑了：这一串还没完，再出错接着数
		}
	default:
		p.resumed = p.Status == "idle" && st.at.IsZero() // 替你发的那句跑完了
		r.dropLocked(name)                               // 做完了 / 打断了
	}
	r.mu.Unlock()
	if gaveUp != "" {
		log.Printf("%s，不再试了", gaveUp)
		// 替你发的那句一下子又出错了，扫的时候没见着它在跑：状态一直是「出错了」，记状态时不会再通知，这里补上
		if a, _ := h.s.status.get(name); a.Status == "error" {
			h.s.status.note(name, Notice{Kind: "error", Title: agentName(a.Agent) + " 出错了", Body: p.Detail})
		}
	}
	if poke {
		h.changed(name) // 状态一直是「出错了」时记状态那边没变化，页面上的倒计时得叫一声
	}
	return retrying
}

// acpRetry：ACP 对话一轮出错时复用 retrier 状态机排自动重试（连接断了 / 服务端 5xx / 模型满载）。
func (h *chatHub) acpRetry(name, agent, sessionID, msg string, worked bool) bool {
	plan, ok := scanPlan(agent, "", msg)
	if !ok {
		h.retries.mu.Lock()
		h.retries.dropLocked(name)
		h.retries.mu.Unlock()
		return false
	}
	r := &h.retries
	r.mu.Lock()
	st := r.m[name]
	if st != nil && st.session != sessionID {
		r.dropLocked(name)
		st = nil
	}
	if st == nil {
		st = r.startLocked(name, plan)
	}
	st.plan, st.session, st.failAt = plan, sessionID, time.Now().UnixMilli()
	if worked {
		st.n = 0
	}
	if st.n >= retryMax {
		r.dropLocked(name)
		r.mu.Unlock()
		log.Printf("自动重试了 %d 次还是%s，不再试了（%s）", retryMax, plan.what, name)
		return false
	}
	wait := h.scheduleLocked(name, st)
	n := st.n
	r.mu.Unlock()
	log.Printf("%s，%s %v 后自动续接（第 %d / %d 次）：%s", plan.what, name, wait, n, retryMax, oneLine(msg, 120))
	h.changed(name)
	return true
}

// nativeRetry：原生流对话（Claude stream-json / Codex app-server）一轮出错时复用 retrier 状态机排自动重试。
func (h *chatHub) nativeRetry(name, agent, sessionID, errKind, msg string, worked bool) bool {
	var plan retryPlan
	var ok bool
	switch normAgent(agent) {
	case agentClaude:
		if retryable(msg) {
			plan, ok = claudeLost, true
		}
	case agentCodex:
		plan, ok = codexPlan(errKind, msg)
	}
	if !ok {
		h.retries.mu.Lock()
		h.retries.dropLocked(name)
		h.retries.mu.Unlock()
		return false
	}
	r := &h.retries
	r.mu.Lock()
	st := r.m[name]
	if st != nil && st.session != sessionID {
		r.dropLocked(name)
		st = nil
	}
	if st == nil {
		st = r.startLocked(name, plan)
	}
	st.plan, st.session, st.failAt = plan, sessionID, time.Now().UnixMilli()
	if worked {
		st.n = 0
	}
	if st.n >= retryMax {
		r.dropLocked(name)
		r.mu.Unlock()
		log.Printf("自动重试了 %d 次还是%s，不再试了（%s）", retryMax, plan.what, name)
		return false
	}
	wait := h.scheduleLocked(name, st)
	n := st.n
	r.mu.Unlock()
	log.Printf("%s，%s %v 后自动续接（第 %d / %d 次）：%s", plan.what, name, wait, n, retryMax, oneLine(msg, 120))
	h.changed(name)
	return true
}
