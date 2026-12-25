package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// 排队的消息。Claude 在忙的时候发的话不会马上交给它：TUI 先收进队里（会话文件记一行 queue-operation enqueue），
// 之后两种走法：
//   - 下一次工具调用回来时插进这一轮（remove，reason=absorbed_mid_turn），会话文件里多一条
//     attachment/queued_command，模型在那条工具结果旁边看到它 —— 页面上这条气泡标「中途送达」
//   - 这一轮做完了还没插进去，就当成新的一轮发出去（dequeue，不带内容，接着是一条普通的 user 消息）
//
// 在 TUI 里按 ↑ 把排着的拿回输入框改是 popAll（一条一行，带内容；老版本记 remove 不带 reason）。
// 排着队时按 Esc：这一轮打断，排着的马上一起当成新的一轮发出去（每条一个 dequeue，接着各一条 user 消息），
// 不会退回输入框；Ctrl+Enter（chat:sendNow）不打断，回复到一半就停在那儿，跑着工具就把它转到后台，让排着的现在就送到。
// 后台命令、子代理做完的通知（<task-notification>）也走这个队列，不给人看。
// 闲着的时候发的有时也记一对 enqueue / dequeue（同一毫秒），有时什么都不记。
//
// 页面上一条消息：发送中（rcweb 还在往 TUI 里打字，outbox）→ 排队中（TUI 收下了，Claude 还没看到）→ 进记录。

// QueuedMsg：还没进记录的消息，推给页面显示在最下面
type QueuedMsg struct {
	ID    string `json:"id"`
	Text  string `json:"text"`
	Files int    `json:"files,omitempty"` // 网页发的附件数（发送中的；排队中的附件在 Text 的 <attachments> 里）
	State string `json:"state"`           // sending | queued
	At    int64  `json:"at"`              // 毫秒
}

// tuiQueued：TUI 队里的一条（按会话文件里的 queue-operation 记）
type tuiQueued struct {
	id      string
	content string
	at      int64
}

// outMsg：网页刚发、rcweb 还没打进 TUI（或者刚打进去、会话文件里还没见着）的
type outMsg struct {
	QueuedMsg
	sent int64 // 打进去的时间（毫秒）；0 = 还在打
	held bool  // Orca 的对话：Orca 收下了但先扣着（对方在忙），这一轮做完才交给 claude，会话文件里一时见不着（orca_chat.go）
}

const (
	outboxGrace = 4 * time.Second  // 打进去以后会话文件里一直没见着（闲着时不一定记 enqueue），过这么久就不再显示
	queueGrace  = 5 * time.Second  // 这一轮都结束了还排着的：TUI 早该交出去了，是换过进程（续会话）留下的
	queueStale  = 30 * time.Minute // 排了这么久的一概不算
)

type queueOp struct {
	Operation string          `json:"operation"`
	Content   json.RawMessage `json:"content"`
	Timestamp string          `json:"timestamp"`
}

// systemQueued：不是人发的（后台任务的通知、别的代理发来的消息）
func systemQueued(s string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(s, "<task-notification>") || strings.HasPrefix(s, "<agent-message") || strings.HasPrefix(s, "<cross-session-message")
}

// queueOpLocked：会话文件里一行 queue-operation
func (rm *room) queueOpLocked(line []byte) {
	var op queueOp
	if json.Unmarshal(line, &op) != nil {
		return
	}
	var content string
	_ = json.Unmarshal(op.Content, &content)
	switch op.Operation {
	case "enqueue":
		// stream-json 那条路（Orca 的对话，orca_chat.go）记的 enqueue 不带内容：就是网页刚发的那条（发送是一条一条来的），
		// 拿它的字显示「排队中」，不然这一轮做完之前页面上就看不到它了
		if content == "" && len(rm.outbox) > 0 {
			content = rm.outbox[0].Text
		}
		rm.qseq++
		rm.tuiQueue = append(rm.tuiQueue, tuiQueued{id: fmt.Sprintf("q%d", rm.qseq), content: content, at: stampedAt("", op.Timestamp).t})
		if !systemQueued(content) {
			rm.outboxDoneLocked() // 网页刚发的那条到了 TUI 队里
		}
	case "dequeue":
		// 不带内容：下一条 user 消息是哪条就是哪条（通知和人发的优先级不一样，不一定是队头），见 promptLocked
		rm.dequeues++
	case "remove", "popAll":
		for i, q := range rm.tuiQueue {
			if content == "" || q.content == content {
				rm.tuiQueue = append(rm.tuiQueue[:i:i], rm.tuiQueue[i+1:]...)
				break
			}
		}
	}
}

// queuedLocked：TUI 队里有没有人发的话排着（后台通知不算）
func (rm *room) queuedLocked() bool {
	for _, q := range rm.tuiQueue {
		if strings.TrimSpace(q.content) != "" && !systemQueued(q.content) && time.Since(time.UnixMilli(q.at)) < queueStale {
			return true
		}
	}
	return false
}

// promptLocked：会话文件里一条 user 消息（不是工具结果）的文字。刚 dequeue 过的话，它就是出队的那条
func (rm *room) promptLocked(text string) {
	if text == "" {
		return
	}
	t := strings.TrimSpace(text)
	if rm.dequeues > 0 {
		rm.dequeues--
		i := 0 // 找不到一样的（斜杠命令会变成 <command-name> 那种）就当是队头
		for j, q := range rm.tuiQueue {
			if strings.TrimSpace(q.content) == t {
				i = j
				break
			}
		}
		if i < len(rm.tuiQueue) {
			rm.tuiQueue = append(rm.tuiQueue[:i:i], rm.tuiQueue[i+1:]...)
			// 它 enqueue 的时候已经从「发送中」里拿掉了（queueOpLocked）：别再拿一条，不然后面那条
			// （还在打的、还扣在 Orca 里的）也被当成到了，页面上先没了、过一会儿才进记录
			return
		}
	}
	// 闲着的时候发的不一定记 enqueue：直接进了记录也算到了。本地命令的输出、通知、系统提醒不算
	for _, p := range []string{"<local-command-", "<task-notification>", "<system-reminder>", "[Request interrupted"} {
		if strings.HasPrefix(t, p) {
			return
		}
	}
	rm.outboxDoneLocked()
}

// userText：user 消息的文字（字符串，或者 text 块拼起来）；工具结果没有文字
func userText(content json.RawMessage) string {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(content, &blocks)
	var b strings.Builder
	for _, x := range blocks {
		if x.Type == "text" {
			b.WriteString(x.Text)
		}
	}
	return b.String()
}

// outboxDoneLocked：最早发的那条到了（发送是一条一条来的，顺序对得上）
func (rm *room) outboxDoneLocked() {
	if len(rm.outbox) > 0 {
		rm.outbox = rm.outbox[1:]
	}
}

// normQueuedText：比对 outbox 和会话记录 / 队列文件时的规范化文本（去掉粘贴包装和附件块）
func normQueuedText(s string) string {
	return strings.TrimSpace(stripAttachments(unwrapPasted(s)))
}

// outboxDoneTextLocked：按文本精确匹配消掉对应的那条 outbox（支持超长消息被 clip 的前缀匹配与纯附件消息）；
// 不匹配（比如终端/另一端直接发的消息进了记录）时不动其它还在排队的网页消息
func (rm *room) outboxDoneTextLocked(text string) {
	if len(rm.outbox) == 0 {
		return
	}
	want := normQueuedText(text)
	for i, m := range rm.outbox {
		got := normQueuedText(m.Text)
		if want == got {
			rm.outbox = append(rm.outbox[:i:i], rm.outbox[i+1:]...)
			return
		}
		if got != "" && want != "" && strings.HasPrefix(want, strings.TrimSuffix(got, "…")) && len(got) >= 3500 {
			rm.outbox = append(rm.outbox[:i:i], rm.outbox[i+1:]...)
			return
		}
	}
}

// queueLocked：现在要显示在最下面的。status 是对话的状态：不在跑了，TUI 的队里就不该还有人发的话
func (rm *room) queueLocked(status string) []QueuedMsg {
	now := time.Now()
	out := []QueuedMsg{}
	busy := status == "running" || status == "waiting"
	keep := rm.tuiQueue[:0]
	for _, q := range rm.tuiQueue {
		age := now.Sub(time.UnixMilli(q.at))
		if age > queueStale || (!busy && age > queueGrace) {
			continue
		}
		keep = append(keep, q)
		if strings.TrimSpace(q.content) != "" && !systemQueued(q.content) {
			out = append(out, QueuedMsg{ID: q.id, Text: clip(unwrapPasted(q.content), 4000), State: "queued", At: q.at})
		}
	}
	rm.tuiQueue = keep
	// agy 队列（steps 里 status=QUEUED + brain/.../messages/undelivered 里 sender=user）
	diskTexts := map[string]int{}
	for _, q := range rm.agyQueue {
		age := now.Sub(time.UnixMilli(q.at))
		if q.at > 0 && (age > queueStale || (!busy && status != "background" && age > queueGrace)) {
			continue
		}
		text := strings.TrimSpace(unwrapPasted(q.text))
		if text == "" {
			continue
		}
		out = append(out, QueuedMsg{ID: q.id, Text: clip(text, 4000), State: "queued", At: q.at})
		diskTexts[normQueuedText(q.text)]++
	}
	box := rm.outbox[:0]
	for _, m := range rm.outbox {
		age := now.Sub(time.UnixMilli(m.sent))
		if m.held {
			// Orca 扣着的 / agy & codex 在忙时打进去的：一直显示「排队中」，等它真正进会话记录。
			// 对话都停下来好一会儿了还没交出去，多半是那边丢了或被撤回，别一直挂着
			if age > queueStale || (!busy && status != "background" && age > 2*outboxGrace) {
				continue
			}
			box = append(box, m)
			norm := normQueuedText(m.Text)
			if diskTexts[norm] > 0 {
				diskTexts[norm]--
				continue
			}
			q := m.QueuedMsg
			q.State = "queued"
			out = append(out, q)
			continue
		}
		if m.sent > 0 && age > outboxGrace {
			continue
		}
		box = append(box, m)
		norm := normQueuedText(m.Text)
		if diskTexts[norm] > 0 {
			diskTexts[norm]--
			continue
		}
		out = append(out, m.QueuedMsg)
	}
	rm.outbox = box
	return out
}

// ---- 网页发的：发送中 ----

// outboxAdd：网页发了一条，还没打进 TUI。返回它的 id，打完了用 outboxSent 报
func (h *chatHub) outboxAdd(name, text string, files int) string {
	a, _ := h.s.status.get(name)
	rm := h.room(name)
	id := "o" + newID()
	rm.mu.Lock()
	rm.outbox = append(rm.outbox, outMsg{QueuedMsg: QueuedMsg{ID: id, Text: clip(text, 4000), Files: files, State: "sending", At: time.Now().UnixMilli()}})
	h.pushQueueLocked(rm, h.infoLocked(rm, a).Status)
	rm.mu.Unlock()
	return id
}

// outboxSent：打完了。出错了（终端里有对话框之类）就不再显示，页面另外弹错误
func (h *chatHub) outboxSent(name, id string, err error) {
	a, _ := h.s.status.get(name)
	rm := h.room(name)
	rm.mu.Lock()
	info := h.infoLocked(rm, a)
	agent := normAgent(a.Agent)
	busy := info.Status == "running" || info.Status == "waiting" || rm.turnOpen
	for i := range rm.outbox {
		if rm.outbox[i].ID != id {
			continue
		}
		if err != nil || h.s.isACPChat(name) || h.s.isNativeStreamChat(name) {
			rm.outbox = append(rm.outbox[:i:i], rm.outbox[i+1:]...)
		} else {
			rm.outbox[i].sent = time.Now().UnixMilli()
			// 扫出来的 CLI（agy / codex / omp / opencode）不写 claude 的 queue-operation enqueue：
			// 对方在忙（或前面还有没落盘的消息）时，打进去后立刻转成「排队中」（held），一直留到会话记录里真正出现这条 user 消息
			if scannedAgent(agent) && (busy || i > 0) {
				rm.outbox[i].held = true
			}
		}
		break
	}
	h.pushQueueLocked(rm, info.Status)
	rm.mu.Unlock()
	select { // 马上去读会话文件，别等下一拍
	case rm.poke <- struct{}{}:
	default:
	}
}

// 点中断时等「发送中」的那几条打进终端，最多等这么久（一条一般不到半秒）
const typedWait = 5 * time.Second

// waitTyped：等网页发的、还在往终端里打的都打完（见 interrupt）
func (h *chatHub) waitTyped(rm *room, max time.Duration) {
	for deadline := time.Now().Add(max); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		rm.mu.Lock()
		typing := false
		for _, m := range rm.outbox {
			typing = typing || m.sent == 0
		}
		rm.mu.Unlock()
		if !typing {
			return
		}
	}
}

// pushQueueLocked：要显示的变了就推给页面
func (h *chatHub) pushQueueLocked(rm *room, status string) {
	q := h.roomQueueLocked(rm, status)
	if j := mustString(q); j != rm.lastQueue {
		rm.lastQueue = j
		rm.broadcastLocked(map[string]any{"type": "queue", "queue": q})
	}
}

func (h *chatHub) roomQueueLocked(rm *room, status string) []QueuedMsg {
	q := rm.queueLocked(status)
	if aq := h.acpQueuedMsgs(rm.name); len(aq) > 0 {
		q = append(q, aq...)
	}
	if nq := h.nativeStreamQueuedMsgs(rm.name); len(nq) > 0 {
		q = append(q, nq...)
	}
	return q
}
