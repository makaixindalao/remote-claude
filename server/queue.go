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
// 在 TUI 里按 ↑ 把排着的拿回输入框改是 remove 不带 reason。后台命令、子代理做完的通知（<task-notification>）
// 也走这个队列，不给人看。闲着的时候发的有时也记一对 enqueue / dequeue（同一毫秒），有时什么都不记。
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
		rm.qseq++
		rm.tuiQueue = append(rm.tuiQueue, tuiQueued{id: fmt.Sprintf("q%d", rm.qseq), content: content, at: stampedAt("", op.Timestamp).t})
		if !systemQueued(content) {
			rm.outboxDoneLocked() // 网页刚发的那条到了 TUI 队里
		}
	case "dequeue":
		// 不带内容：下一条 user 消息是哪条就是哪条（通知和人发的优先级不一样，不一定是队头），见 promptLocked
		rm.dequeues++
	case "remove":
		for i, q := range rm.tuiQueue {
			if content == "" || q.content == content {
				rm.tuiQueue = append(rm.tuiQueue[:i:i], rm.tuiQueue[i+1:]...)
				break
			}
		}
	}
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
	box := rm.outbox[:0]
	for _, m := range rm.outbox {
		if m.sent > 0 && now.Sub(time.UnixMilli(m.sent)) > outboxGrace {
			continue
		}
		box = append(box, m)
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
	for i := range rm.outbox {
		if rm.outbox[i].ID != id {
			continue
		}
		if err != nil {
			rm.outbox = append(rm.outbox[:i:i], rm.outbox[i+1:]...)
		} else {
			rm.outbox[i].sent = time.Now().UnixMilli()
		}
		break
	}
	h.pushQueueLocked(rm, h.infoLocked(rm, a).Status)
	rm.mu.Unlock()
	select { // 马上去读会话文件，别等下一拍
	case rm.poke <- struct{}{}:
	default:
	}
}

// pushQueueLocked：要显示的变了就推给页面
func (h *chatHub) pushQueueLocked(rm *room, status string) {
	q := rm.queueLocked(status)
	if j := mustString(q); j != rm.lastQueue {
		rm.lastQueue = j
		rm.broadcastLocked(map[string]any{"type": "queue", "queue": q})
	}
}
