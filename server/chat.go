package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// 网页对话：界面和以前一样（消息流、输入框、权限卡片），底下跑的是 tmux 里的交互式 claude ——
// rcweb 重启、网断、页面关掉都不影响它，同一个会话随时能切到网页终端里接着用（两边是同一个 TUI）。
//
//	看：读 claude 自己写的会话文件（hook 报的 transcript_path），新追加的行转成 Entry 推给页面
//	说：tmux load-buffer + paste-buffer -p（括号粘贴，多行、长文本原样进去），再按回车
//	批：PermissionRequest hook 是个阻塞的 curl（见 hooks.go）。rcweb 把请求挂在页面上等你点，点了把决定
//	    当 hook 的输出回给 claude；终端页开着（在前台）就立刻放行，让 TUI 自己弹框
//	状态：hooks 报（agent_status.go）。中断 = 按 Esc；切模型 / effort = 打 /model、/effort；
//	    切权限模式 = 按 Shift+Tab 直到状态栏对上
//
// 对话的 ID 就是 tmux 会话名。rcweb 起的、挂着 hooks 的 claude 都算对话，从「终端里继续」开的也一样。
// 只有 claude 有网页对话；codex / grok 只在终端里用。

var (
	modelRe = regexp.MustCompile(`^[A-Za-z0-9._\-\[\]]{0,64}$`)
	// effort 的档位随模型走（目录里的 supportedEffortLevels），TUI 另外还认 ultracode 这类，不在这里写死
	effortRe = regexp.MustCompile(`^[a-z]{2,16}$`)
)

func validMode(agent, mode string) bool { return agent == agentClaude && permissionModes[mode] }
func validEffort(agent, effort string) bool {
	return agent == agentClaude && effortRe.MatchString(effort) && effort != effortByModel // "model" 是设置页里「跟着模型」的记号
}

type ChatInfo struct {
	ID             string `json:"id"` // tmux 会话名
	Agent          string `json:"agent"`
	Project        string `json:"project"`
	Cwd            string `json:"cwd"`
	SessionID      string `json:"sessionId"`
	Title          string `json:"title"`
	State          string `json:"state"`  // idle | running（running / waiting 都算）
	Status         string `json:"status"` // running | waiting | done | idle | error（hooks 报的）
	Detail         string `json:"detail,omitempty"`
	Activity       string `json:"activity"` // 运行中在干嘛：thinking / tool:<名字>
	PermissionMode string `json:"permissionMode"`
	Model          string `json:"model"`                 // 选的（别名，如 opus / default）
	ResolvedModel  string `json:"resolvedModel"`         // 目录里查到的全名
	ActualModel    string `json:"actualModel,omitempty"` // 最近一条回复实际是哪个模型，和上面不一样就是被降级 / 换了
	Effort         string `json:"effort"`                // 没选时是模型自己的那一档（目录里查的）
	Pending        int    `json:"pending"`
	Dialog         bool   `json:"dialog,omitempty"` // TUI 里弹着对话框（没有输入框）：选择列表、终端里的权限确认，得去终端处理
}

type PermissionReq struct {
	ID        string            `json:"id"`
	Tool      string            `json:"tool"`
	Input     json.RawMessage   `json:"input"`
	CanAlways bool              `json:"canAlways"`
	Always    *PermissionAlways `json:"always,omitempty"` // 「总是允许」会写下的规则（见 permission_label.go）
	AutoAt    int64             `json:"autoAt,omitempty"` // 到这个时刻（毫秒）没人处理就自动允许（见 tui_dialog.go）；0 = 不会

	rawInput    json.RawMessage // 回 updatedInput 要用原文，Input 可能被截断过
	suggestions json.RawMessage
	answer      chan PermissionAnswer
	release     chan struct{} // 关掉 = 不在网页上等了，交给 TUI
	hold        chan struct{} // 关掉 = 页面上点了「先别自动同意」
}

type PermissionAnswer struct {
	ID      string            `json:"id"`
	Choice  string            `json:"choice"` // allow | always | deny
	Answers map[string]string `json:"answers"`
	Message string            `json:"message"`
}

// buildDecision 把页面上的选择翻成 PermissionRequest hook 的 decision：
//
//	allow  → {behavior:allow}（AskUserQuestion：updatedInput 里带上 answers）
//	always → 同上 + updatedPermissions:<claude 给的规则建议>
//	deny   → {behavior:deny, message}（把拒绝告诉模型，不打断这一轮）
func buildDecision(req *PermissionReq, a PermissionAnswer) map[string]any {
	if a.Choice == "deny" {
		msg := a.Message
		if msg == "" {
			msg = "The user declined this tool use."
		}
		return map[string]any{"behavior": "deny", "message": msg}
	}
	d := map[string]any{"behavior": "allow"}
	if req.Tool == "AskUserQuestion" && a.Answers != nil {
		var m map[string]any
		_ = json.Unmarshal(req.rawInput, &m)
		if m == nil {
			m = map[string]any{}
		}
		m["answers"] = a.Answers
		d["updatedInput"] = m
	}
	if a.Choice == "always" && req.CanAlways {
		d["updatedPermissions"] = req.suggestions
	}
	return d
}

// ---- 一个对话的订阅者、待批请求、会话文件读到哪了 ----

type chatHub struct {
	s       *Server
	mu      sync.Mutex
	rooms   map[string]*room
	termVis map[string]int          // 终端页在前台开着的数量：有人在终端里看着，权限就交给 TUI 问
	dialogs map[string]*dialogWatch // 终端里弹着的对话框各等了多久（超时自动同意，见 tui_dialog.go）
	// /model、/effort 会顺手存成以后新会话的默认值，网页上切只该影响这个对话：切完改回去（见 user_settings.go）
	defaults settingsGuard
}

type room struct {
	name string

	mu      sync.Mutex
	subs    map[*subscriber]struct{}
	pending []*PermissionReq
	stop    chan struct{} // 跟读会话文件的 goroutine，有人订阅时才跑
	poke    chan struct{}
	sendMu  sync.Mutex // 往 TUI 里打字一次只来一个

	// 会话文件
	path    string
	offset  int64
	entries []Entry
	base    int // entries[0] 在整个会话里是第几条
	usage   *ContextUsage
	peak    int    // 换到现在这个模型以后，上下文最多用到过多少（见 contextLocked）
	actual  string // 最近一条回复的模型
	actualT string // 那条回复的时间
	dialog  bool   // 上次看窗格时没有输入框
	// 没有输入框时终端里弹着的选择列表（认得出来的话），页面上显示成一张卡（见 tui_dialog.go）
	tui        *TUIDialog
	lastDialog string
	// 主对话这一轮开没开着：发了话 / 回了话是开着，写下 turn_duration 或被打断就是收尾了（见 turnOpen）
	turnOpen bool
	// 输入框空着时 TUI 淡色显示的「猜你下一句要说的」，原样给页面的输入框（见 lookAtPane）
	suggestion string
	shells     int // TUI 状态栏上的「N shells」：还在跑的后台命令数，-1 = 还没看过
	// 会话里现在用的模型、effort，按会话文件里出现的顺序记最新的（见 syncLocked）
	model  stamped
	effort stamped
	// 子代理（见 subagents.go）：派出去的全部，和上次推给页面的还在跑的那些
	agents     map[string]*Subagent
	running    []Subagent
	lastAgents string

	// 排队的消息（见 queue.go）：TUI 队里的、网页刚发还没打进去的
	tuiQueue  []tuiQueued
	qseq      int
	dequeues  int // dequeue 了还没见着对应的 user 消息
	outbox    []outMsg
	lastQueue string

	lastState string
	lastCtx   string
}

type subscriber struct {
	ch   chan []byte
	once sync.Once
}

func (s *subscriber) close() { s.once.Do(func() { close(s.ch) }) }

// ContextUsage：上下文用量，按最近一条回复的 usage 算（和 statusline 一样）
type ContextUsage struct {
	TotalTokens int     `json:"totalTokens"`
	MaxTokens   int     `json:"maxTokens"`
	Percentage  float64 `json:"percentage"`
	Model       string  `json:"model,omitempty"`
}

func newChatHub(s *Server) *chatHub {
	return &chatHub{s: s, rooms: map[string]*room{}, termVis: map[string]int{}, dialogs: map[string]*dialogWatch{}}
}

func (h *chatHub) room(name string) *room {
	h.mu.Lock()
	defer h.mu.Unlock()
	rm := h.rooms[name]
	if rm == nil {
		rm = &room{name: name, subs: map[*subscriber]struct{}{}, poke: make(chan struct{}, 1), shells: -1}
		h.rooms[name] = rm
	}
	return rm
}

// changed：hooks 报了新状态，马上推一次，不等下一轮轮询
func (h *chatHub) changed(name string) {
	h.mu.Lock()
	rm := h.rooms[name]
	h.mu.Unlock()
	if rm != nil {
		select {
		case rm.poke <- struct{}{}:
		default:
		}
	}
}

func (rm *room) broadcastLocked(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	for sub := range rm.subs {
		select {
		case sub.ch <- b:
		default: // 跟不上就断开，重连会收到新快照
			delete(rm.subs, sub)
			sub.close()
		}
	}
}

// ---- 读会话文件 ----

// usageRecord：会话文件一行里除了 Entry 以外要用的
type usageRecord struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	DurationMs  int64  `json:"durationMs"`
	IsSidechain bool   `json:"isSidechain"`
	IsMeta      bool   `json:"isMeta"`
	Timestamp   string `json:"timestamp"`
	Effort      string `json:"effort"` // assistant：这条回复实际用的 effort
	Message     *struct {
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
		Usage   *struct {
			Input         int `json:"input_tokens"`
			CacheCreation int `json:"cache_creation_input_tokens"`
			CacheRead     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

// syncLocked 把会话文件新追加的完整行读进来。换了文件（新对话第一次、/clear）就从头读，reset=true。
// turns 是这次读到的「一轮结束」（system/turn_duration）的耗时
func (rm *room) syncLocked(path string) (added []Entry, reset bool, turns []int64) {
	if path != rm.path {
		rm.path, rm.offset, rm.entries, rm.base, rm.usage, rm.peak, rm.actual, rm.actualT = path, 0, nil, 0, nil, 0, "", ""
		rm.model, rm.effort = stamped{}, stamped{}
		rm.agents, rm.running, rm.lastAgents = map[string]*Subagent{}, nil, ""
		rm.tuiQueue, rm.dequeues = nil, 0
		rm.turnOpen = false
		reset = true
	}
	if path == "" {
		return nil, reset, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, reset, nil // 还没发第一条消息，claude 还没建这个文件
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == rm.offset {
		return nil, reset, nil
	}
	if fi.Size() < rm.offset { // 文件变短了（不该发生）：从头来
		rm.offset, rm.entries, rm.base = 0, nil, 0
		reset = true
	}
	if _, err := f.Seek(rm.offset, io.SeekStart); err != nil {
		return nil, reset, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, 512<<20))
	if err != nil {
		return nil, reset, nil
	}
	end := strings.LastIndexByte(string(data), '\n')
	if end < 0 {
		return nil, reset, nil // 最后一行还没写完
	}
	data = data[:end+1]
	rm.offset += int64(len(data))
	first := len(rm.entries)
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		var r record
		if json.Unmarshal([]byte(line), &r) != nil {
			continue
		}
		var u usageRecord
		_ = json.Unmarshal([]byte(line), &u)
		if rm.agents == nil {
			rm.agents = map[string]*Subagent{}
		}
		if strings.Contains(line, `"Agent"`) || strings.Contains(line, `"Task`) || strings.Contains(line, `"Monitor"`) ||
			strings.Contains(line, "run_in_background") || strings.Contains(line, "tool_result") || strings.Contains(line, "task-notification") {
			noteAgents(rm.agents, []byte(line))
		}
		if !u.IsSidechain {
			switch {
			case u.Type == "system" && u.Subtype == "turn_duration":
				rm.turnOpen = false
			case u.Type == "assistant":
				rm.turnOpen = u.Message == nil || u.Message.Model != "<synthetic>" // <synthetic>：出错 / 被打断时补的一句，这一轮到此为止
			case u.Type == "user" && !u.IsMeta && u.Message != nil:
				switch text := strings.TrimSpace(userText(u.Message.Content)); {
				case strings.HasPrefix(text, "[Request interrupted by user"):
					rm.turnOpen = false
				case strings.HasPrefix(text, "<command-name>"), strings.HasPrefix(text, "<command-message>"), strings.HasPrefix(text, "<local-command-"):
					// 本地命令（/effort 这类）和它的回显：不算一轮
				default:
					rm.turnOpen = true
				}
			}
		}
		switch {
		case u.Type == "queue-operation":
			rm.queueOpLocked([]byte(line))
		case u.Type == "system" && u.Subtype == "turn_duration":
			turns = append(turns, u.DurationMs)
		case u.Type == "assistant" && !u.IsSidechain && u.Message != nil && u.Message.Model != "" && u.Message.Model != "<synthetic>":
			if u.Message.Model != rm.actual {
				rm.peak = 0
			}
			rm.actual, rm.actualT = u.Message.Model, u.Timestamp
			if us := u.Message.Usage; us != nil {
				rm.usage = &ContextUsage{TotalTokens: us.Input + us.CacheCreation + us.CacheRead, Model: u.Message.Model}
				rm.peak = max(rm.peak, rm.usage.TotalTokens)
			}
			if u.Effort != "" {
				rm.effort = stampedAt(u.Effort, u.Timestamp)
			}
		case u.Type == "user" && !u.IsSidechain && u.Message != nil:
			if !u.IsMeta {
				rm.promptLocked(userText(u.Message.Content))
			}
			// /model、/effort 的回显（网页上切的、终端里打的、选择列表里选的都有）
			if m, e := switchEcho(u.Message.Content); m != "" || e != "" {
				if m != "" {
					rm.model = stampedAt(m, u.Timestamp)
				}
				if e != "" {
					rm.effort = stampedAt(e, u.Timestamp)
				}
			}
		}
		if e := entryFromRecord(&r); e != nil {
			rm.entries = append(rm.entries, *e)
		}
	}
	added = rm.entries[first:]
	if n := len(rm.entries) - sessionLimit; n > 0 {
		rm.entries = append([]Entry(nil), rm.entries[n:]...)
		rm.base += n
		if len(added) > len(rm.entries) {
			added = rm.entries
		}
	}
	return added, reset, turns
}

// ---- 对话信息 ----

func (s *Server) projectOf(cwd string) string {
	refs := s.projectList()
	best := ownedBy(cwd, refPaths(refs))
	for _, r := range refs {
		if r.path == best {
			return r.name
		}
	}
	return ""
}

// transcriptPath：hook 报过就用报的；还没报（刚起、还没发话）就按 claude 的规则拼
func (s *Server) transcriptPath(a agentState) string {
	if a.Transcript != "" {
		return a.Transcript
	}
	if a.SessionID == "" || a.Cwd == "" {
		return ""
	}
	return filepath.Join(s.projectsDir(), mangle(a.Cwd), a.SessionID+".jsonl")
}

// catalogModel 在目录里找选的那个模型：全名、不指定 effort 时用的那档
func catalogModel(raw json.RawMessage, model string) (resolved, defEffort string) {
	_, models, ok := catalogModels(raw)
	if !ok {
		return "", ""
	}
	if model == "" {
		model = "default"
	}
	for _, m := range models {
		var v, r, e string
		_ = json.Unmarshal(m["value"], &v)
		_ = json.Unmarshal(m["resolvedModel"], &r)
		_ = json.Unmarshal(m["defaultEffort"], &e)
		if v == model || r == model {
			return r, e
		}
	}
	return "", ""
}

// stamped：一个值和它是什么时候定的（毫秒）。模型 / effort 有好几个来源（会话文件、hooks、网页上刚切的），取最新的
type stamped struct {
	v string
	t int64
}

func stampedAt(v, ts string) stamped {
	t, _ := time.Parse(time.RFC3339Nano, ts)
	return stamped{v, t.UnixMilli()}
}

// newer：b 有值、而且比 a 新（或者 a 从来没定过）就用 b。a 定过但是空的（状态栏报了「这个模型不支持 effort」）也算数
func newer(a, b stamped) stamped {
	if b.v != "" && (a.t == 0 || b.t >= a.t) {
		return b
	}
	return a
}

var (
	setModelRe  = regexp.MustCompile("<local-command-stdout>Set model to `([^`]+)`")
	setEffortRe = regexp.MustCompile(`<local-command-stdout>Set effort level to ([a-z]+)`)
	// TUI 回显里的模型名：Opus 5.5 (1M context)、Haiku 4.5、Sonnet 5，后面可能还跟着 (default)
	displayModelRe = regexp.MustCompile(`^(Opus|Sonnet|Haiku|Fable)\s+(\d+)(?:\.(\d+))?(\s*\(1M context\))?`)
	dateSuffixRe   = regexp.MustCompile(`-\d{8}$`)
)

// switchEcho 从一条用户记录里认出 /model、/effort 的回显，返回模型全名（认不出就原样）和 effort
func switchEcho(content json.RawMessage) (model, effort string) {
	var text string
	if json.Unmarshal(content, &text) != nil {
		var blocks []rawBlock
		if json.Unmarshal(content, &blocks) != nil {
			return "", ""
		}
		for _, b := range blocks {
			text += b.Text
		}
	}
	if !strings.Contains(text, "<local-command-stdout>Set ") {
		return "", ""
	}
	if m := setModelRe.FindStringSubmatch(text); m != nil {
		model = modelFromDisplay(m[1])
	}
	if m := setEffortRe.FindStringSubmatch(text); m != nil {
		effort = m[1]
	}
	return model, effort
}

// modelFromDisplay：Opus 5.5 (1M context) → claude-opus-5-5[1m]；认不出的原样返回（页面上照样能显示）
func modelFromDisplay(name string) string {
	name = strings.TrimSpace(name)
	m := displayModelRe.FindStringSubmatch(name)
	if m == nil {
		return strings.TrimSpace(strings.TrimSuffix(name, "(default)"))
	}
	id := "claude-" + strings.ToLower(m[1]) + "-" + m[2]
	if m[3] != "" {
		id += "-" + m[3]
	}
	if m[4] != "" {
		id += "[1m]"
	}
	return id
}

// sameModelID：不看 [1m] 和日期后缀（请求发的是 claude-opus-5-5[1m]，应答里写的是 claude-opus-5-5）
func sameModelID(a, b string) bool {
	base := func(s string) string {
		return dateSuffixRe.ReplaceAllString(strings.TrimSuffix(strings.ToLower(s), "[1m]"), "")
	}
	return a != "" && base(a) == base(b)
}

// catalogValue：模型全名在目录里对应哪一项（下拉框按 value 选中）。优先具体的那项，只有 default 对得上才用 default。
// [1m] 要对得上：claude-opus-5-5[1m] 和目录里的 opus（claude-opus-5-5）是两个上下文窗口，不能当成一个，
// 对不上就留着全名，页面上显示成 Opus 5.5 (1M)
func catalogValue(raw json.RawMessage, id string) string {
	_, models, ok := catalogModels(raw)
	if !ok {
		return ""
	}
	oneM := strings.HasSuffix(strings.ToLower(id), "[1m]")
	found := ""
	for _, m := range models {
		var v, r string
		_ = json.Unmarshal(m["value"], &v)
		_ = json.Unmarshal(m["resolvedModel"], &r)
		if v == id {
			return v
		}
		if sameModelID(r, id) && strings.HasSuffix(strings.ToLower(r), "[1m]") == oneM && (found == "" || found == "default") {
			found = v
		}
	}
	return found
}

// chatInfo：tm / te 是会话文件里读到的模型、effort（没读就是空的），和 hooks / 起的时候 / 网页上刚切的比，取最新的。
// 返回的第二个值是现在这个模型是什么时候定的：那之前的回复是旧模型回的，不算「实际回复的模型」
func (s *Server) chatInfo(name string, a agentState, pending int, tm, te stamped) (ChatInfo, int64) {
	c := ChatInfo{
		ID: name, Agent: agentClaude, Cwd: a.Cwd, SessionID: a.SessionID, Title: s.title(a),
		Status: a.Status, Detail: a.Detail, Activity: a.Activity, PermissionMode: a.Mode,
		Pending: pending, State: "idle",
	}
	model := newer(stamped{a.Model, a.ModelAt}, tm)
	effort := newer(stamped{a.Effort, a.EffortAt}, te)
	c.Model, c.Effort = model.v, effort.v
	if c.Model == "" {
		c.Model = "default"
	}
	if c.PermissionMode == "" {
		c.PermissionMode = "default"
	}
	if c.Status == "running" || c.Status == "waiting" {
		c.State = "running"
	}
	if c.Status != "running" {
		c.Activity = ""
	}
	var cat json.RawMessage
	if a.Cwd != "" {
		c.Project = s.projectOf(a.Cwd)
		cat = s.cachedCatalog(s.catalogDir(a.Cwd))
	}
	// 全名（claude-opus-5-5[1m]，会话文件 / hook 报的）：原样当全名，下拉框选中目录里对应的那项；
	// 别名（opus、default，起的时候选的）：在目录里查全名
	if strings.HasPrefix(c.Model, "claude-") {
		c.ResolvedModel = c.Model
		if v := catalogValue(cat, c.Model); v != "" {
			c.Model = v
		}
	} else {
		c.ResolvedModel, _ = catalogModel(cat, c.Model)
	}
	if c.Effort == "" {
		_, c.Effort = catalogModel(cat, c.Model)
	}
	return c, model.t
}

// catalogDir：目录按项目缓存（worktree、子目录里的对话用项目的那份）
func (s *Server) catalogDir(cwd string) string {
	if p := ownedBy(cwd, refPaths(s.projectList())); p != "" && isDir(p) {
		return p
	}
	return cwd
}

// infoLocked：加上会话文件里才有的（实际回复的模型）
func (h *chatHub) infoLocked(rm *room, a agentState) ChatInfo {
	c, modelAt := h.s.chatInfo(rm.name, a, len(rm.pending), rm.model, rm.effort)
	c.Dialog = rm.dialog
	// 这一轮完了，后台命令 / 子代理还在跑：跑完 claude 会接着处理，页面上标「后台运行中」（状态表那边也会跟着改，见 statusStore.sync）
	if c.Status == "idle" || c.Status == "done" {
		for _, ag := range rm.running {
			if ag.Background {
				c.Status = "background"
				break
			}
		}
	} else if !a.Scanned && c.Status == "background" && len(rm.running) == 0 && rm.shells == 0 {
		c.Status = "idle" // 扫出来的不这么猜：后台有没有活是 claude 自己记的（tmux_scan.go）
	}
	// 切模型之前的回复不算：它是旧模型回的，留着会被当成「降级」
	if rm.actual != "" && stampedAt(rm.actual, rm.actualT).t >= modelAt {
		c.ActualModel = rm.actual
	}
	return c
}

// sessionTitle：会话文件里的标题（/rename 的 > claude 自动起的 > 第一句话）
func (s *Server) sessionTitle(a agentState) string {
	path := s.transcriptPath(a)
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return s.meta(path, fi).title
}

// contextLocked：上下文用了多少。窗口多大按这个顺序定：
//  1. claude 状态栏 JSON 里的 context_window_size（最准，/model 切了也跟着变）
//  2. 模型带 [1m] → 100 万
//  3. 换到这个模型以后用到过 20 万以上 → 只能是 100 万的窗口（20 万的早自动压缩了），压缩完回到 20 万以下也一样。
//     状态栏接进来之前起的老会话、只在会话文件里看得到 claude-opus-5-5（不带 [1m]）的，靠这条
func (h *chatHub) contextLocked(rm *room, a agentState, info ChatInfo) *ContextUsage {
	if rm.usage == nil {
		return nil
	}
	u := *rm.usage
	switch {
	case a.Window > 0:
		u.MaxTokens = a.Window
	case strings.Contains(info.ResolvedModel, "[1m]") || strings.Contains(info.Model, "[1m]") || max(u.TotalTokens, rm.peak) > 200_000:
		u.MaxTokens = 1_000_000
	default:
		u.MaxTokens = 200_000
	}
	u.Percentage = float64(u.TotalTokens) / float64(u.MaxTokens) * 100
	return &u
}

func (h *chatHub) snapshotLocked(rm *room, a agentState) map[string]any {
	info := h.infoLocked(rm, a)
	p := pageOf(rm.entries, rm.base, 0, pageSize)
	rm.lastState = mustString(info)
	ctx := h.contextLocked(rm, a, info)
	rm.lastCtx = mustString(ctx)
	var cat json.RawMessage
	if a.Cwd != "" {
		cat = h.s.cachedCatalog(h.s.catalogDir(a.Cwd))
	}
	rm.lastAgents = mustString(rm.running)
	queue := rm.queueLocked(info.Status)
	rm.lastQueue = mustString(queue)
	return map[string]any{
		"type": "snapshot", "chat": info, "catalog": cat, "context": ctx, "agents": rm.running, "queue": queue,
		"entries": p.Entries, "start": p.Start, "more": p.More, "pending": rm.pending, "suggestion": rm.suggestion,
		"dialog": rm.tui, "now": time.Now().UnixMilli(), // now：页面拿它和自己的钟对表，倒计时才准
	}
}

func mustString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// ---- 订阅、轮询 ----

// subscribe 返回订阅者和第一份快照；这个对话的 tmux 会话不在了返回 nil
func (h *chatHub) subscribe(name string) (*room, *subscriber, []byte, bool) {
	a, ok := h.s.status.chat(name)
	if !ok || !h.s.tmuxHas(name) {
		return nil, nil, nil, false
	}
	rm := h.room(name)
	rm.mu.Lock()
	cold := rm.stop == nil
	rm.mu.Unlock()
	if cold {
		// 没人看着的时候没在跟：屋子里记的对话框、扫出来的状态都是上次有人看时的。先看一眼，快照里才是现在的 ——
		// 不然刚打开那一下，等你回答的对话会先闪一条「去终端处理」，或者一张早就答掉了的卡
		h.s.rescanClaude(name)
		h.lookAtPane(rm, a)
		if a, ok = h.s.status.chat(name); !ok {
			return nil, nil, nil, false
		}
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.syncLocked(h.s.transcriptPath(a))
	rm.running = rm.runningTasksLocked()
	sub := &subscriber{ch: make(chan []byte, 1024)}
	rm.subs[sub] = struct{}{}
	snap, _ := json.Marshal(h.snapshotLocked(rm, a))
	if rm.stop == nil {
		rm.stop = make(chan struct{})
		go h.follow(rm, rm.stop)
	}
	if a.Cwd != "" && h.s.cachedCatalog(h.s.catalogDir(a.Cwd)) == nil {
		go h.loadCatalog(rm, h.s.catalogDir(a.Cwd))
	}
	return rm, sub, snap, true
}

func (h *chatHub) unsubscribe(rm *room, sub *subscriber) {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	delete(rm.subs, sub)
	sub.close()
	if len(rm.subs) == 0 && rm.stop != nil {
		close(rm.stop)
		rm.stop = nil
	}
}

// loadCatalog：目录第一次要起一个短命的 claude 去问，好几秒，问到了再推给页面
func (h *chatHub) loadCatalog(rm *room, dir string) {
	raw, err := h.s.catalog(dir)
	if err != nil {
		log.Printf("取 claude 的模型和命令列表失败: %v", err)
		return
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.broadcastLocked(map[string]any{"type": "catalog", "catalog": raw})
	rm.lastState = "" // 全名、默认 effort 要从目录里查，下一轮重推一次
	select {
	case rm.poke <- struct{}{}:
	default:
	}
}

// follow：有人订阅时每 400ms 看一眼会话文件和状态，有变化就推；hooks 报了新状态会立刻叫醒它
func (h *chatHub) follow(rm *room, stop chan struct{}) {
	t := time.NewTicker(400 * time.Millisecond)
	defer t.Stop()
	for tick := 0; ; tick++ {
		select {
		case <-stop:
			return
		case <-t.C:
		case <-rm.poke:
		}
		if tick%3 == 0 {
			h.s.rescanClaude(rm.name) // 没挂 hooks 的状态靠扫，开着对话页时扫勤一点
		}
		a, ok := h.s.status.chat(rm.name)
		if !ok || (tick%5 == 0 && !h.s.tmuxHas(rm.name)) {
			rm.mu.Lock()
			rm.broadcastLocked(map[string]string{"type": "closed"})
			for sub := range rm.subs {
				delete(rm.subs, sub)
				sub.close()
			}
			if rm.stop == stop {
				rm.stop = nil
			}
			idle := len(rm.pending) == 0
			rm.mu.Unlock()
			if idle { // 对话没了，这间屋子也不用留着
				h.mu.Lock()
				if h.rooms[rm.name] == rm {
					delete(h.rooms, rm.name)
				}
				h.mu.Unlock()
			}
			return
		}
		if tick%3 == 0 {
			h.lookAtPane(rm, a)
		}
		rm.mu.Lock()
		added, reset, turns := rm.syncLocked(h.s.transcriptPath(a))
		if reset {
			rm.broadcastLocked(h.snapshotLocked(rm, a))
			rm.mu.Unlock()
			continue
		}
		for _, e := range liteEntries(added) {
			rm.broadcastLocked(map[string]any{"type": "entry", "entry": e})
		}
		if tick%3 == 0 || len(added) > 0 {
			rm.running = rm.runningTasksLocked()
			if j := mustString(rm.running); j != rm.lastAgents {
				rm.lastAgents = j
				rm.broadcastLocked(map[string]any{"type": "agents", "agents": rm.running})
			}
		}
		for _, ms := range turns {
			rm.broadcastLocked(map[string]any{"type": "result", "ok": true, "subtype": "success", "cost": 0, "durationMs": ms})
		}
		info := h.infoLocked(rm, a)
		if st := mustString(info); st != rm.lastState {
			rm.lastState = st
			rm.broadcastLocked(map[string]any{"type": "state", "chat": info})
		}
		ctx := h.contextLocked(rm, a, info)
		if c := mustString(ctx); c != rm.lastCtx && ctx != nil {
			rm.lastCtx = c
			rm.broadcastLocked(map[string]any{"type": "context", "context": ctx})
		}
		h.pushQueueLocked(rm, info.Status)
		rm.mu.Unlock()
	}
}

// lookAtPane：看一眼 TUI —— 有没有弹着对话框（/model 的选择列表之类，网页上答不了）；
// 状态栏上的权限模式（在终端里按 Shift+Tab 切的也能跟上）
func (h *chatHub) lookAtPane(rm *room, a agentState) {
	styled, pane, err := h.s.captureStyled(rm.name)
	if err != nil {
		return
	}
	ready := inputReady(pane)
	suggestion := ""
	var dlg *TUIDialog
	if ready {
		suggestion = promptSuggestion(styled)
	} else if d, ok := h.s.dialogOf(rm.name); ok && h.pendingCount(rm.name) == 0 {
		dlg = &d // 网页上已经有权限卡片（hook 在等）时不重复显示：在卡片上答，终端里那个也就关了
	}
	h.trackDialog(rm.name, dlg)
	// claude 起的名称（窗格的标题）：列 tmux 会话时也会看，对话页开着时看勤一点，刚起好名页面上就换
	if title, err := h.s.paneTitle(rm.name); err == nil {
		if n := claudeName(title); n != a.Name {
			h.s.status.update(rm.name, false, func(a *agentState) { a.Name = n })
		}
	}
	rm.mu.Lock()
	rm.dialog = !ready
	if j := mustString(dlg); j != rm.lastDialog {
		rm.lastDialog, rm.tui = j, dlg
		rm.broadcastLocked(map[string]any{"type": "dialog", "dialog": dlg, "now": time.Now().UnixMilli()})
	}
	if n, ok := paneShells(pane); ok {
		rm.shells = n
	}
	if suggestion != rm.suggestion {
		rm.suggestion = suggestion
		rm.broadcastLocked(map[string]string{"type": "suggestion", "text": suggestion})
	}
	pending := len(rm.pending)
	rm.mu.Unlock()
	if !ready {
		return
	}
	if m := paneMode(paneFooter(pane)); m != a.Mode {
		h.s.status.update(rm.name, false, func(a *agentState) { a.Mode = m })
	}
	// 标着「等你回答」，可网页上没有卡片、TUI 里也没弹框：在终端里选了「No」这一轮就停了，不触发任何 hook。
	// 扫出来的状态不用管：claude 自己记的会跟着变
	if !a.Scanned && a.Status == "waiting" && pending == 0 && time.Since(time.UnixMilli(a.Since)) > 3*time.Second {
		h.s.status.update(rm.name, false, func(a *agentState) {
			if a.Status == "waiting" {
				a.Status, a.Pending, a.Detail, a.Activity = "idle", "", "", ""
			}
		})
	}
}

// 状态栏那行的「· 5 shells」「· 1 monitor」：还在后台跑的命令 / 监视的数（一个都没有时这段不显示）
var shellsRe = regexp.MustCompile(`· (\d+) (?:shells?|monitors?)\b`)

// paneShells：输入框在（能看到状态栏）时才算数；没有这段就是 0
func paneShells(pane string) (int, bool) {
	if !inputReady(pane) {
		return 0, false
	}
	n := 0
	for _, m := range shellsRe.FindAllStringSubmatch(paneFooter(pane), -1) {
		k, _ := strconv.Atoi(m[1])
		n += k
	}
	return n, true
}

// runningTasksLocked：还在跑的子代理和后台命令。后台命令以状态栏上的数为准：显示 0 就都完了；
// 会话文件里没等到通知的比这个数多（rcweb 起来前就完了、或者通知还没写进来），只留最近的那几个
func (rm *room) runningTasksLocked() []Subagent {
	all := runningAgents(rm.path, rm.agents)
	var agents, shells []Subagent
	for _, a := range all {
		if a.Kind == "shell" {
			shells = append(shells, a)
		} else {
			agents = append(agents, a)
		}
	}
	if rm.shells >= 0 && len(shells) > rm.shells {
		shells = shells[len(shells)-rm.shells:]
	}
	return append(agents, shells...)
}

// hasBackground：这一轮完了以后还有活在后台跑（后台命令、子代理）—— 跑完 claude 会接着处理，不算做完。
// 看一眼窗格（状态栏上的 N shells），再跟一遍会话文件（子代理），没开着对话页也能算
func (h *chatHub) hasBackground(name string) bool {
	a, ok := h.s.status.chat(name)
	if !ok {
		return false
	}
	pane, err := h.s.capturePane(name)
	if err != nil {
		return false
	}
	rm := h.room(name)
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if n, ok := paneShells(pane); ok {
		rm.shells = n
	}
	h.catchUpLocked(rm, a)
	rm.running = rm.runningTasksLocked()
	// 状态栏上的数就是准的：会话文件里对不上是哪几条命令（比如 rcweb 起来之前开的）也算后台有活
	return len(rm.running) > 0 || rm.shells > 0
}

// catchUpLocked：在 follow 之外跟一遍会话文件（对话页没开着时、或者它的两拍之间）。这里读到的新行也得推给
// 开着的对话页：follow 下一轮再读就没有它们了
func (h *chatHub) catchUpLocked(rm *room, a agentState) {
	added, reset, turns := rm.syncLocked(h.s.transcriptPath(a))
	if reset {
		rm.broadcastLocked(h.snapshotLocked(rm, a))
		return
	}
	for _, e := range liteEntries(added) {
		rm.broadcastLocked(map[string]any{"type": "entry", "entry": e})
	}
	for _, ms := range turns {
		rm.broadcastLocked(map[string]any{"type": "result", "ok": true, "subtype": "success", "cost": 0, "durationMs": ms})
	}
}

// turnOpen：主对话这一轮还在跑吗。扫出来的 claude（tmux_scan.go）自己记的 busy 分不出「这一轮在跑」和
// 「这一轮完了，只是后台的子代理 / 命令还在跑」—— 后一种输入框是空着等你的，得看会话文件里最后一轮收尾了没有。
// 会话文件还没有（刚起、第一句还没落盘）就当在跑。在跑的顺带说出在干嘛（activityLocked）：扫出来的没有 hooks 报
func (h *chatHub) turnOpen(name string, a agentState) (open bool, activity string) {
	rm := h.room(name)
	rm.mu.Lock()
	defer rm.mu.Unlock()
	h.catchUpLocked(rm, a)
	if !rm.turnOpen && rm.offset != 0 {
		return false, ""
	}
	return true, rm.activityLocked()
}

// activityLocked：这一轮现在在干嘛，按会话文件的尾巴算 —— 有还没回结果的工具调用就是在跑它（并行的算最后发起的那个），
// 最后一条是写出来的字就是正在回复，其余算思考中。只往回看到这一轮开头的那句话；子代理内部的来回不在 entries 里，
// 前台子代理没回来之前一直算在跑 Agent
func (rm *room) activityLocked() string {
	returned := map[string]bool{}
	for i := len(rm.entries) - 1; i >= 0; i-- {
		e := rm.entries[i]
		results := 0
		for j := len(e.Blocks) - 1; j >= 0; j-- {
			switch b := e.Blocks[j]; {
			case b.T == "tool_result":
				returned[b.ID] = true
				results++
			case b.T == "tool_use" && e.Role == "assistant" && !returned[b.ID]:
				return "tool:" + b.Name
			}
		}
		if e.Role == "user" && !e.Mid && results == 0 {
			break // 这一轮是从这句话开始的
		}
	}
	if n := len(rm.entries); n > 0 && rm.entries[n-1].Role == "assistant" {
		for _, b := range rm.entries[n-1].Blocks {
			if b.T == "text" {
				return "text"
			}
		}
	}
	return "thinking"
}

// paneFooter：输入框下沿那道横线下面的几行（状态栏、权限模式那一行）。只看这里：
// 对话内容里可能有同样的字样，状态栏下面还可能挂着后台子代理的列表（所以不能按「最后几行」取）
func paneFooter(pane string) string {
	lines := strings.Split(pane, "\n")
	for i := len(lines) - 1; i > 0; i-- {
		if strings.HasPrefix(lines[i], "❯") && borderRe.MatchString(lines[i-1]) {
			for j := i + 1; j < len(lines); j++ {
				if borderRe.MatchString(lines[j]) {
					return strings.Join(lines[j+1:min(len(lines), j+5)], "\n")
				}
			}
			return ""
		}
	}
	return ""
}

// page：往上翻时要更早的一页；tools：展开工具卡片时要全文
func (h *chatHub) withEntries(name string, fn func(entries []Entry, base int, cwd string)) bool {
	a, ok := h.s.status.chat(name)
	if !ok {
		return false
	}
	rm := h.room(name)
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.syncLocked(h.s.transcriptPath(a))
	fn(rm.entries, rm.base, a.Cwd)
	return true
}

// ---- 权限请求（PermissionRequest hook 在等） ----

// permission：hook 的请求挂在这里，等页面上点了把决定写回去；终端页开着、或者 hook 那头放弃了就回空
func (h *chatHub) permission(w http.ResponseWriter, r *http.Request, name string, in hookInput) {
	if h.terminalOpen(name) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	req := &PermissionReq{
		ID: newID(), Tool: in.ToolName, Input: clipInput(in.ToolInput), rawInput: in.ToolInput,
		answer: make(chan PermissionAnswer, 1), release: make(chan struct{}), hold: make(chan struct{}),
	}
	// 超时自动同意：提问和审批计划得你自己来，别的工具到点回「允许」
	var fire <-chan time.Time
	if auto := h.s.autoApprove(); auto > 0 && !mustAsk[in.ToolName] {
		t := time.NewTimer(auto)
		defer t.Stop()
		fire, req.AutoAt = t.C, time.Now().Add(auto).UnixMilli()
	}
	if s := strings.TrimSpace(string(in.Suggestions)); s != "" && s != "null" && s != "[]" {
		req.suggestions = in.Suggestions
		req.Always = describeSuggestions(in.Suggestions)
		req.CanAlways = true
	}
	rm := h.room(name)
	rm.mu.Lock()
	rm.pending = append(rm.pending, req)
	rm.broadcastLocked(map[string]any{"type": "permission", "req": req, "now": time.Now().UnixMilli()})
	rm.mu.Unlock()
	h.changed(name)
	defer func() {
		rm.mu.Lock()
		for i, p := range rm.pending {
			if p == req {
				rm.pending = append(rm.pending[:i:i], rm.pending[i+1:]...)
				break
			}
		}
		rm.broadcastLocked(map[string]any{"type": "permission_done", "id": req.ID})
		rm.mu.Unlock()
		h.changed(name)
	}()

	decide := func(a PermissionAnswer) {
		writeJSON(w, map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName": "PermissionRequest", "decision": buildDecision(req, a),
		}})
	}
	hold := req.hold
	for {
		select {
		case a := <-req.answer:
			decide(a)
			return
		case <-hold: // 「先别自动同意」：接着等，不再数
			hold, fire = nil, nil
			rm.mu.Lock()
			req.AutoAt = 0
			rm.broadcastLocked(map[string]any{"type": "permission", "req": req, "now": time.Now().UnixMilli()})
			rm.mu.Unlock()
		case <-fire:
			decide(PermissionAnswer{ID: req.ID, Choice: "allow"})
			h.autoApproved(name, in.ToolName, pendingText(in.ToolName, in.ToolInput))
			return
		case <-req.release:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-r.Context().Done(): // claude 不等了（按了 Esc、进程退出）
			return
		}
	}
}

func (h *chatHub) respond(name string, a PermissionAnswer) error {
	rm := h.room(name)
	rm.mu.Lock()
	defer rm.mu.Unlock()
	for _, p := range rm.pending {
		if p.ID == a.ID {
			select {
			case p.answer <- a:
				return nil
			default:
				return errors.New("这个请求已经处理过了")
			}
		}
	}
	return errors.New("这个请求已经不在了（可能已经在终端里处理了）")
}

// releaseLocked：不在网页上等了，都交给 TUI 自己弹框
func (rm *room) releaseLocked() {
	for _, p := range rm.pending {
		select {
		case <-p.release:
		default:
			close(p.release)
		}
	}
}

// termVisible：终端页在前台打开 / 关掉。打开时把网页上等着的权限请求交给 TUI
func (h *chatHub) termVisible(name string, on bool) {
	h.mu.Lock()
	if on {
		h.termVis[name]++
	} else if h.termVis[name]--; h.termVis[name] <= 0 {
		delete(h.termVis, name)
	}
	rm := h.rooms[name]
	h.mu.Unlock()
	if on && rm != nil {
		rm.mu.Lock()
		rm.releaseLocked()
		rm.mu.Unlock()
	}
}

func (h *chatHub) terminalOpen(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.termVis[name] > 0
}

// releaseAll：rcweb 要退出了，挂着的 hook 请求都回空，claude 在 TUI 里接着问
func (h *chatHub) releaseAll() {
	h.mu.Lock()
	rooms := make([]*room, 0, len(h.rooms))
	for _, rm := range h.rooms {
		rooms = append(rooms, rm)
	}
	h.mu.Unlock()
	for _, rm := range rooms {
		rm.mu.Lock()
		rm.releaseLocked()
		rm.mu.Unlock()
	}
}

// ---- 往 TUI 里打字 ----

func (s *Server) tmuxTarget(name string) string { return "=" + name + ":" }

func (s *Server) capturePane(name string) (string, error) {
	out, err := s.tmux("capture-pane", "-p", "-t", s.tmuxTarget(name)).Output()
	return string(out), err
}

// 输入框：一行横线下面紧跟着以 ❯ 开头的一行。弹着对话框（权限确认、选择列表）时没有
var promptLineRe = regexp.MustCompile(`(?m)^─{10,}\s*\n❯(.*)$`)

func inputReady(pane string) bool { return promptLineRe.MatchString(pane) }

var (
	ansiRe   = regexp.MustCompile(`\x1b\[[0-9;:]*[A-Za-z]`)
	borderRe = regexp.MustCompile(`^─{10,}\s*$`)
)

// captureStyled：带颜色的（capture-pane -e），另外给一份去掉颜色的
func (s *Server) captureStyled(name string) (styled, plain string, err error) {
	out, err := s.tmux("capture-pane", "-e", "-p", "-t", s.tmuxTarget(name)).Output()
	return string(out), ansiRe.ReplaceAllString(string(out), ""), err
}

// promptText：输入框里现在真打了的字（第一行）。styled 是 capture-pane -e 的输出（带颜色）：
// 空着时 TUI 会在输入框里淡色（SGR 2）显示一句提示（Try "…"、猜你下一句要说的），那不算
func promptText(styled string) string {
	lines := strings.Split(styled, "\n")
	for i := len(lines) - 1; i > 0; i-- {
		plain := ansiRe.ReplaceAllString(lines[i], "")
		if strings.HasPrefix(plain, "❯") && borderRe.MatchString(ansiRe.ReplaceAllString(lines[i-1], "")) {
			return strings.TrimSpace(strings.TrimPrefix(withoutDim(lines[i]), "❯"))
		}
	}
	return ""
}

// promptSuggestion：输入框空着时 TUI 淡色显示的那句「猜你下一句要说的」（TUI 里 Tab 采纳）。
// 真打了字就没有；Try "…" 是使用提示，不算。长的会折成几行，一直收到输入框下沿那道横线
func promptSuggestion(styled string) string {
	lines := strings.Split(styled, "\n")
	for i := len(lines) - 1; i > 0; i-- {
		plain := ansiRe.ReplaceAllString(lines[i], "")
		if !strings.HasPrefix(plain, "❯") || !borderRe.MatchString(ansiRe.ReplaceAllString(lines[i-1], "")) {
			continue
		}
		if strings.TrimSpace(strings.TrimPrefix(withoutDim(lines[i]), "❯")) != "" {
			return ""
		}
		out := strings.TrimSpace(strings.TrimPrefix(plain, "❯"))
		for _, l := range lines[i+1:] {
			more := strings.TrimSpace(ansiRe.ReplaceAllString(l, ""))
			if more == "" || borderRe.MatchString(more) {
				break
			}
			// 折行处：英文是在空格上折的，补回一个；中文直接接上
			if last, _ := utf8.DecodeLastRuneInString(out); last < utf8.RuneSelf || more[0] < utf8.RuneSelf {
				out += " "
			}
			out += more
		}
		if strings.HasPrefix(out, `Try "`) {
			return ""
		}
		return out
	}
	return ""
}

// withoutDim：去掉淡色的字和所有控制序列
func withoutDim(line string) string {
	var b strings.Builder
	dim := false
	for line != "" {
		loc := ansiRe.FindStringIndex(line)
		text := line
		if loc != nil {
			text = line[:loc[0]]
		}
		if !dim {
			b.WriteString(text)
		}
		if loc == nil {
			break
		}
		if seq := line[loc[0]:loc[1]]; strings.HasSuffix(seq, "m") {
			ps := strings.Split(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b["), "m"), ";")
			for i := 0; i < len(ps); i++ {
				switch ps[i] {
				case "2":
					dim = true
				case "", "0", "22":
					dim = false
				case "38", "48", "58": // 颜色：5;n 或 2;r;g;b，后面几个数不是独立的属性
					if i+1 < len(ps) && ps[i+1] == "5" {
						i += 2
					} else if i+1 < len(ps) && ps[i+1] == "2" {
						i += 4
					}
				}
			}
		}
		line = line[loc[1]:]
	}
	return b.String()
}

// 状态栏上的权限模式（Shift+Tab 在这几个之间转）；都没有就是 default
var modeLabels = []struct{ label, mode string }{
	{"bypass permissions on", "bypassPermissions"},
	{"accept edits on", "acceptEdits"},
	{"plan mode on", "plan"},
	{"auto mode on", "auto"},
	{"don't ask on", "dontAsk"},
}

func paneMode(pane string) string {
	for _, m := range modeLabels {
		if strings.Contains(pane, m.label) {
			return m.mode
		}
	}
	return "default"
}

// paste 把一段文字当成粘贴打进 TUI（括号粘贴：换行不会被当成回车）
func (s *Server) paste(name, text string) error {
	buf := "rcweb-" + newID()
	load := s.tmux("load-buffer", "-b", buf, "-")
	load.Stdin = strings.NewReader(text)
	if out, err := load.CombinedOutput(); err != nil {
		return fmt.Errorf("tmux load-buffer: %v %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := s.tmux("paste-buffer", "-p", "-d", "-b", buf, "-t", s.tmuxTarget(name)).CombinedOutput(); err != nil {
		_ = s.tmux("delete-buffer", "-b", buf).Run()
		return fmt.Errorf("tmux paste-buffer: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// keys 往 TUI 里按键。窗格要是停在 tmux 的复制模式里（在终端里往上翻过记录、没翻回底就走了），
// send-keys 的键会被复制模式吃掉、到不了 TUI（粘贴倒是照样进去），所以先退出来（copy-mode -q，不在模式里就什么都不做）
func (s *Server) keys(name string, keys ...string) error {
	send := append([]string{"send-keys", "-t", s.tmuxTarget(name)}, keys...)
	if s.tmux(append([]string{"copy-mode", "-q", "-t", s.tmuxTarget(name), ";"}, send...)...).Run() == nil {
		return nil
	}
	// 老版本 tmux 没有 copy-mode -q：照原样直接按
	if out, err := s.tmux(send...).CombinedOutput(); err != nil {
		return fmt.Errorf("tmux send-keys: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

var (
	errDialog  = errors.New("终端里有个对话框在等你（权限确认、选择列表之类），先到终端里处理掉")
	errNotSent = errors.New("字打进了终端的输入框，但回车没被收下，消息没发出去。到终端里看一眼")
)

// submit：把一段话打进输入框再回车
func (h *chatHub) submit(name, text string) error {
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	// 上一条（尤其是 /effort 这类本地命令）还在处理时输入框会被清一次，这时打进去的字会丢：等输入框空了再打，
	// 等不到（有人在终端里打了一半）就接在后面
	var pane string
	for i := 0; ; i++ {
		styled, plain, err := h.s.captureStyled(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		pane = plain
		if !inputReady(pane) || promptText(styled) == "" || i >= 10 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !inputReady(pane) {
		return errDialog
	}
	if err := h.s.paste(name, text); err != nil {
		return err
	}
	// 粘贴完稍等一下再回车：TUI 处理完粘贴之前来的回车会被当成粘贴内容的一部分
	time.Sleep(150 * time.Millisecond)
	if err := h.s.keys(name, "Enter"); err != nil {
		return err
	}
	// 等它真的交出去了（输入框空了、或者弹了对话框）再放下一条进来。字一直还在输入框里就是回车没被收下
	// （被当成粘贴的一部分吞了）：再按一次；还不行就报出来，别当成发出去了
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

func (h *chatHub) send(name, text string, attachments []string) error {
	ups, err := loadUploads(attachments)
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" && len(ups) == 0 {
		return errors.New("消息是空的")
	}
	if len(ups) > 0 {
		text = withAttachments(text, ups)
	}
	return h.submit(name, text)
}

func (h *chatHub) interrupt(name string) error {
	if err := h.s.keys(name, "Escape"); err != nil {
		return err
	}
	// Esc 打断不触发任何 hook，自己把状态改掉
	h.s.status.update(name, false, func(a *agentState) {
		if a.Status == "running" {
			a.Status, a.Activity = "idle", ""
		}
	})
	return nil
}

func (h *chatHub) setModel(name, model string) error {
	if model == "" || !modelRe.MatchString(model) {
		return errors.New("模型名不合法")
	}
	defer h.defaults.begin(h.s)()
	if err := h.submit(name, "/model "+model); err != nil {
		return err
	}
	if err := h.confirmSwitch(name); err != nil {
		return err
	}
	h.s.status.update(name, false, func(a *agentState) { a.Model, a.ModelAt = model, time.Now().UnixMilli() })
	return nil
}

func (h *chatHub) setEffort(name, effort string) error {
	if !validEffort(agentClaude, effort) {
		return fmt.Errorf("不认识的 effort %q", effort)
	}
	defer h.defaults.begin(h.s)()
	if err := h.submit(name, "/effort "+effort); err != nil {
		return err
	}
	if err := h.confirmSwitch(name); err != nil {
		return err
	}
	h.s.status.update(name, false, func(a *agentState) { a.Effort, a.EffortAt = effort, time.Now().UnixMilli() })
	return nil
}

// 对话里已经有缓存时，TUI 换模型 / effort 会先问一句（「Switch model?」「Change effort level?」：换了要整段重读），
// 第一项是「Yes, switch to …」。网页上选了就是要换，替你选是
var switchYesRe = regexp.MustCompile(`❯\s*1\.\s*Yes, switch to`)

func (h *chatHub) confirmSwitch(name string) error {
	for i := 0; i < 10; i++ {
		pane, err := h.s.capturePane(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		if switchYesRe.MatchString(pane) {
			if err := h.s.keys(name, "Enter"); err != nil {
				return err
			}
			time.Sleep(300 * time.Millisecond)
			continue
		}
		if inputReady(pane) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return errDialog
}

// setMode：按 Shift+Tab 直到状态栏上是要的那个模式（转一圈最多五六下）
func (h *chatHub) setMode(name, mode string) error {
	if !validMode(agentClaude, mode) {
		return fmt.Errorf("不认识的权限模式 %q", mode)
	}
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	for i := 0; i < 8; i++ {
		pane, err := h.s.capturePane(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		if !inputReady(pane) {
			return errDialog
		}
		if paneMode(paneFooter(pane)) == mode {
			h.s.status.update(name, false, func(a *agentState) { a.Mode = mode })
			return nil
		}
		if err := h.s.keys(name, "BTab"); err != nil {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
	if mode == "bypassPermissions" {
		return errors.New("切不到 bypassPermissions：这个 claude 起的时候没允许跳过权限，开个新对话选它")
	}
	return fmt.Errorf("切不到 %s（这个模型可能不支持）", mode)
}

// ---- 新对话 ----

type ChatStart struct {
	Project        string   `json:"project"`
	SessionID      string   `json:"sessionId"` // 续这个会话
	PermissionMode string   `json:"permissionMode"`
	Model          string   `json:"model"`
	Effort         string   `json:"effort"`
	Prompt         string   `json:"prompt"`
	Attachments    []string `json:"attachments"`
}

func (o *ChatStart) validate() error {
	if o.PermissionMode == "" {
		o.PermissionMode = "default"
	}
	if !validMode(agentClaude, o.PermissionMode) {
		return fmt.Errorf("不认识的权限模式 %q", o.PermissionMode)
	}
	if !modelRe.MatchString(o.Model) {
		return errors.New("模型名不合法")
	}
	if o.Effort != "" && !validEffort(agentClaude, o.Effort) {
		return fmt.Errorf("不认识的 effort %q", o.Effort)
	}
	if o.SessionID != "" && !sessionIDRe.MatchString(o.SessionID) {
		return errors.New("会话 ID 不合法")
	}
	return nil
}

// chatName：和前端「终端里继续」拼的一样（lib/route.ts 的 termName）：cc-<目录名>-<会话 ID 前 8 位>
func chatName(projectPath, sessionID string) string {
	base := strings.TrimLeft(filepath.Base(projectPath), ".")
	base = strings.NewReplacer(".", "-", ":", "-").Replace(base)
	name := "cc"
	if base != "" && base != "/" {
		name += "-" + base
	}
	return name + "-" + sessionID[:8]
}

// chatCommand：tmux 里跑的 claude。选了什么模式就用什么模式起，但都允许之后切到 bypassPermissions
// （--allow-dangerously-skip-permissions，root 下要配 IS_SANDBOX=1）
func (s *Server) chatCommand(name, resume, newID string, o ChatStart) string {
	parts := []string{"env", "-u", "TMUX", "-u", "TMUX_PANE", "IS_SANDBOX=1", shq(s.claudeBin())}
	if o.Model != "" && o.Model != "default" {
		parts = append(parts, "--model", shq(o.Model))
	}
	if o.Effort != "" {
		parts = append(parts, "--effort", o.Effort)
	}
	if o.PermissionMode == "bypassPermissions" {
		parts = append(parts, "--dangerously-skip-permissions")
	} else {
		parts = append(parts, "--permission-mode", o.PermissionMode, "--allow-dangerously-skip-permissions")
	}
	parts = append(parts, s.claudeTail(name, resume, newID)...)
	return strings.Join(parts, " ")
}

// waitReady：等 TUI 出现输入框。第一次进这个目录会先问信不信任 —— 在网页上选了这个项目开对话就是信任，替你选「是」
func (s *Server) waitReady(name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pane, err := s.capturePane(name)
		if err != nil {
			return errors.New("claude 没起来（tmux 会话已经退出），到终端里看看")
		}
		switch {
		case strings.Contains(pane, "Yes, I trust this folder"):
			if regexp.MustCompile(`❯\s*\d*\.?\s*Yes, I trust this folder`).MatchString(pane) {
				_ = s.keys(name, "Enter")
			} else {
				_ = s.keys(name, "Down")
			}
			time.Sleep(400 * time.Millisecond)
			continue
		case inputReady(pane):
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("claude 半天没出输入框，到终端里看看")
}

func (s *Server) startChat(o ChatStart) (ChatInfo, error) {
	if err := o.validate(); err != nil {
		return ChatInfo{}, err
	}
	path, ok := s.projectPath(o.Project)
	if !ok {
		return ChatInfo{}, errors.New("没有这个项目")
	}
	// 附件不在了就别起：起来之后第一条消息发不出去，页面上只看到一个空对话
	if _, err := loadUploads(o.Attachments); err != nil {
		return ChatInfo{}, err
	}
	dir := path
	resume, newID := "", ""
	if o.SessionID != "" {
		info, ok := s.findSession(path, agentClaude, o.SessionID)
		if !ok {
			return ChatInfo{}, errors.New("没有这个会话")
		}
		// 正在某个 tmux 里跑：直接在那儿接着说
		if name := s.runningTmux(o.SessionID); name != "" {
			if _, ok := s.status.chat(name); ok {
				return s.chatAfterStart(name, o)
			}
			return ChatInfo{}, fmt.Errorf("这个会话正在终端里跑（tmux %s，没挂 hooks），到终端里接着用", name)
		}
		// worktree / 子目录里的会话要回到那个目录里续，否则 claude 按 cwd 找不到它
		if isDir(info.Cwd) && underDir(s.cfg.Root, info.Cwd) {
			dir = info.Cwd
		}
		resume = o.SessionID
	} else {
		newID = uuid4()
	}
	if !isDir(dir) {
		return ChatInfo{}, errors.New("目录不存在: " + dir)
	}
	sid := resume + newID
	name := chatName(path, sid)
	if s.tmuxHas(name) {
		return ChatInfo{}, fmt.Errorf("tmux 会话 %s 已经在了", name)
	}
	if err := s.tmuxCreate(name, dir, s.chatCommand(name, resume, newID, o), 120, 40); err != nil {
		return ChatInfo{}, errors.New("建 tmux 会话失败: " + err.Error())
	}
	s.status.update(name, true, func(a *agentState) {
		now := time.Now().UnixMilli()
		*a = agentState{Agent: agentClaude, SessionID: sid, Cwd: dir, Status: "idle", Model: o.Model, Effort: o.Effort,
			Mode: o.PermissionMode, Since: now, ModelAt: now, EffortAt: now}
		if resume != "" {
			a.Title = s.sessionTitle(*a)
		}
	})
	if err := s.waitReady(name, 40*time.Second); err != nil {
		return s.chatInfoOf(name), err
	}
	return s.chatAfterStart(name, o)
}

// chatAfterStart：起好了，把第一条消息发出去
func (s *Server) chatAfterStart(name string, o ChatStart) (ChatInfo, error) {
	var err error
	if strings.TrimSpace(o.Prompt) != "" || len(o.Attachments) > 0 {
		err = s.chats.send(name, o.Prompt, o.Attachments)
	}
	return s.chatInfoOf(name), err
}

func (s *Server) chatInfoOf(name string) ChatInfo {
	a, _ := s.status.get(name)
	c, _ := s.chatInfo(name, a, 0, stamped{}, stamped{})
	return c
}

// uuid4：claude 的 --session-id 要标准 UUID
func uuid4() string {
	b := []byte(newID() + newID())
	h := string(b)
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-" + string("89ab"[h[16]%4]) + h[17:20] + "-" + h[20:32]
}

// ---- HTTP / WebSocket ----

// chats：tmux 里正跑着的、挂着 hooks 的 claude
func (s *Server) chatList() []ChatInfo {
	out := []ChatInfo{}
	for _, t := range s.tmuxSessions() {
		if t.Status == "" || normAgent(t.Agent) != agentClaude {
			continue
		}
		a, ok := s.status.get(t.Name)
		if !ok {
			continue
		}
		c, _ := s.chatInfo(t.Name, a, 0, stamped{}, stamped{})
		out = append(out, c)
	}
	return out
}

func (s *Server) handleChats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.chatList())
}

func (s *Server) handleStartChat(w http.ResponseWriter, r *http.Request) {
	var o ChatStart
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&o); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	c, err := s.startChat(o)
	if err != nil && c.ID == "" {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// 起来了但第一条没发出去：照样跳过去，页面上提示
	resp := map[string]any{"chat": c}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, resp)
}

// DELETE /api/chats/{id}[?delete=1]：结束对话 = 关掉这个 tmux 会话（会话记录还在，之后能续）。
// 带 delete=1 是删除：再把会话记录挪进回收站，和会话列表里的「删除」一样（见 state.go）
func (s *Server) handleCloseChat(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("id")
	a, ok := s.status.chat(name)
	if !ok || !validTmuxName(name) {
		writeErr(w, http.StatusNotFound, "没有这个对话")
		return
	}
	pid := a.Pid
	if pid == 0 {
		pid = s.panePid(name) // rcweb 起的：窗格里直接就是 claude
	}
	if out, err := s.tmux("kill-session", "-t", "="+name).CombinedOutput(); err != nil {
		writeErr(w, http.StatusInternalServerError, strings.TrimSpace(string(out)))
		return
	}
	s.tmuxSessions() // 顺手把状态清掉
	resp := map[string]any{"ok": true}
	if r.URL.Query().Get("delete") == "1" {
		dest, err := s.trashChat(a, pid)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "对话已经结束，但会话记录没删掉: "+err.Error())
			return
		}
		resp["trash"] = dest
	}
	writeJSON(w, resp)
}

func (s *Server) panePid(name string) int {
	out, err := s.tmux("display-message", "-p", "-t", s.tmuxTarget(name), "#{pane_pid}").Output()
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return pid
}

// trashChat：把刚结束的对话的会话记录挪进回收站；还没说过话（没有记录）就什么都不做。
// 先等 claude 真退了：它退出时还会往会话文件里写几行，挪早了原地又会生出一个文件
func (s *Server) trashChat(a agentState, pid int) (string, error) {
	path := s.transcriptPath(a)
	if a.SessionID == "" || filepath.Base(path) != a.SessionID+".jsonl" || !underDir(s.projectsDir(), path) {
		return "", nil
	}
	for i := 0; i < 30 && pid > 0 && procAlive(pid); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := os.Stat(path); err != nil {
		return "", nil
	}
	dest, err := s.trashSession(s.projectOf(a.Cwd), SessionInfo{ID: a.SessionID, Agent: agentClaude, Title: s.title(a), path: path})
	if err == nil {
		_ = s.archive.set(a.SessionID, false)
	}
	return dest, err
}

// GET /api/chats/{id}/entries?before=&limit= —— 往上翻时要更早的一页
func (s *Server) handleChatEntries(w http.ResponseWriter, r *http.Request) {
	before, limit := pageParams(r)
	if !s.chats.withEntries(r.PathValue("id"), func(entries []Entry, base int, _ string) {
		writeJSON(w, pageOf(entries, base, before, limit))
	}) {
		writeErr(w, http.StatusNotFound, "没有这个对话")
	}
}

// GET /api/chats/{id}/tools?ids=a,b
func (s *Server) handleChatTools(w http.ResponseWriter, r *http.Request) {
	var tools map[string]*toolDetail
	cwd := ""
	if !s.chats.withEntries(r.PathValue("id"), func(entries []Entry, _ int, dir string) {
		tools, cwd = findTools(entries, toolIDs(r)), dir
	}) {
		writeErr(w, http.StatusNotFound, "没有这个对话")
		return
	}
	s.anchorTools(tools, cwd)
	writeJSON(w, map[string]any{"tools": tools})
}

func (s *Server) handleChatWS(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("id")
	rm, sub, snap, ok := s.chats.subscribe(name)
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个对话")
		return
	}
	defer s.chats.unsubscribe(rm, sub)
	// Origin 已经在 Auth.require 里按 Host / X-Forwarded-Host 校验过；库自带的校验只认 Host，放行
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionNoContextTakeover,
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var wmu sync.Mutex // 读循环里回错误提示也要写
	write := func(b []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		wctx, wcancel := context.WithTimeout(ctx, 30*time.Second)
		defer wcancel()
		return conn.Write(wctx, websocket.MessageText, b)
	}
	go func() {
		defer cancel()
		if write(snap) != nil {
			return
		}
		ping := time.NewTicker(25 * time.Second)
		defer ping.Stop()
		for {
			select {
			case b, ok := <-sub.ch:
				if !ok {
					conn.Close(websocket.StatusTryAgainLater, "resync")
					return
				}
				if write(b) != nil {
					return
				}
			case <-ping.C:
				pctx, pcancel := context.WithTimeout(ctx, 20*time.Second)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	watching := false
	defer func() {
		if watching {
			s.status.watch(name, false)
		}
	}()
	// 打字要等 TUI（粘贴、回车之间有停顿），不能卡住读循环（pong 也靠它收），又得按页面发来的顺序做：
	// 这个连接的打字操作排成一队，由一个 goroutine 挨个做。中断插队，马上按
	jobs := make(chan func() error, 64)
	go func() {
		for {
			select {
			case job := <-jobs:
				if err := job(); err != nil {
					b, _ := json.Marshal(map[string]string{"type": "error", "message": err.Error()})
					_ = write(b)
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	queue := func(job func() error) bool {
		select {
		case jobs <- job:
			return true
		default:
			b, _ := json.Marshal(map[string]string{"type": "error", "message": "操作太多了，等前面的做完"})
			_ = write(b)
			return false
		}
	}
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var msg struct {
			Type        string   `json:"type"`
			Text        string   `json:"text"`
			Attachments []string `json:"attachments"`
			Model       string   `json:"model"`
			Mode        string   `json:"mode"`
			Effort      string   `json:"effort"`
			Visible     bool     `json:"visible"`
			Option      int      `json:"option"`
			PermissionAnswer
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		fail := func(err error) {
			if err != nil {
				b, _ := json.Marshal(map[string]string{"type": "error", "message": err.Error()})
				_ = write(b)
			}
		}
		switch msg.Type {
		case "send":
			// 页面上先显示成「发送中」，打进 TUI 以后看会话文件：排队中 / 进了记录（见 queue.go）
			id := s.chats.outboxAdd(name, msg.Text, len(msg.Attachments))
			text, files := msg.Text, msg.Attachments
			if !queue(func() error {
				err := s.chats.send(name, text, files)
				s.chats.outboxSent(name, id, err)
				return err
			}) {
				s.chats.outboxSent(name, id, errors.New("没排上"))
			}
		case "permission":
			fail(s.chats.respond(name, msg.PermissionAnswer))
		case "dialog": // 终端里弹着的选择列表：在网页上选了第几项（见 tui_dialog.go）
			id, n := msg.ID, msg.Option
			queue(func() error { return s.chats.chooseDialog(name, id, n) })
		case "hold": // 先别自动同意（终端对话框或者权限卡片）
			s.chats.hold(name, msg.ID)
		case "seen": // 页面开着、看得见：「已完成」算读过了
			s.status.update(name, false, func(a *agentState) {
				if a.Status == "done" {
					a.Status = "idle"
				}
			})
		case "presence":
			if msg.Visible != watching {
				watching = msg.Visible
				s.status.watch(name, watching)
			}
		case "interrupt":
			go func() { fail(s.chats.interrupt(name)) }()
		case "set_model":
			queue(func() error { return s.chats.setModel(name, msg.Model) })
		case "set_mode":
			queue(func() error { return s.chats.setMode(name, msg.Mode) })
		case "set_effort":
			queue(func() error { return s.chats.setEffort(name, msg.Effort) })
		}
	}
}
