package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// 网页对话：界面和以前一样（消息流、输入框、权限卡片），底下跑的是 tmux 里的交互式 claude（codex 见 chat_codex.go）——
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
// claude 和 codex 有网页对话（新对话里选，默认 claude）；grok 没有能跟着读的会话记录，只在终端里用。
// 这个文件里写的是 claude 的做法，codex 不一样的地方（没有 hooks、窗格的样子、会话文件的格式）在 chat_codex.go。

var (
	// 允许 provider/model、provider/model#variant、provider:model 等格式（OpenCode / OMP）
	modelRe = regexp.MustCompile(`^$|^[A-Za-z0-9][A-Za-z0-9._\-\[\]/:@#]{0,127}$`)
	// effort 的档位随模型走（目录里的 supportedEffortLevels），TUI 另外还认 ultracode / off / auto 这类，不在这里写死
	effortRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,15}$`)
)

func validMode(agent, mode string) bool {
	switch agent {
	case agentCodex:
		_, _, ok := codexMode(mode)
		return ok
	case agentAgy:
		return validAgyMode(mode)
	case agentOmp:
		return validOmpMode(mode)
	case agentOpencode:
		return validOpencodeMode(mode)
	case agentDsh:
		return validDshMode(mode)
	}
	return agent == agentClaude && permissionModes[mode]
}

func validEffort(agent, effort string) bool {
	return chatAgent(agent) && effortRe.MatchString(effort) && effort != effortByModel // "model" 是设置页里「跟着模型」的记号
}

// defaultMode：没选权限模式时用哪个
func defaultMode(agent string) string {
	switch agent {
	case agentCodex:
		return codexDefaultMode
	case agentAgy:
		return agyDefaultMode
	case agentOmp:
		return ompDefaultMode
	case agentOpencode:
		return opencodeDefaultMode
	case agentDsh:
		return dshDefaultMode
	}
	return "default"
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
	Ultracode      bool   `json:"ultracode,omitempty"`   // 开着 ultracode：每件事都编排成 workflow 去做（见 setUltracode）
	Pending        int    `json:"pending"`
	Dialog         bool   `json:"dialog,omitempty"` // TUI 里弹着对话框（没有输入框）：选择列表、终端里的权限确认，得去终端处理
	// 这一轮是连接断了停下的，正等着自动重试（见 auto_retry.go）
	Retry *RetryInfo `json:"retry,omitempty"`
	// 休眠着（见 chat_sleep.go）：什么时候睡下的；发消息时接上。Waking = 正在接
	Asleep int64 `json:"asleep,omitempty"`
	Waking bool  `json:"waking,omitempty"`
	// 在哪儿跑："orca-chat" 是 Orca 里的对话（orca_chat.go）：没有终端，回退、立即发送这些都没有；空着是终端（tmux / Orca）
	Via string `json:"via,omitempty"`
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
	retries  retrier     // 连接断了自动重试，各个对话数到第几次了（见 auto_retry.go）
	switches switchState // 切模型 / effort 的确认框，正在替你选是（见 switch_confirm.go）
	addDirs  addDirState // 起来时问要不要加上传目录，正在替你选是（见 add_dir_confirm.go）
}

type room struct {
	name string

	mu      sync.Mutex
	subs    map[*subscriber]struct{}
	pending []*PermissionReq
	stop    chan struct{} // 跟读会话文件的 goroutine，有人订阅时才跑
	poke    chan struct{}
	sendMu  sync.Mutex // 往 TUI 里打字一次只来一个
	lastEsc time.Time  // 上次往 TUI 里按 Esc 的时候（sendMu 管着，见 interrupt）

	// 会话文件
	path    string
	offset  int64
	entries []Entry
	base    int         // entries[0] 在整个会话里是第几条
	codex   codexReader // codex 的会话文件读到哪了、这一轮开没开着（见 chat_codex.go 的 syncCodexLocked）
	// agy 的会话库读到哪一步了、库上次是什么样（没变就不读）、这一轮从什么时候开着（见 chat_agy.go 的 syncAgyLocked）
	agy            agyReader
	agyStamp       string
	agyTurnAt      int64
	omp            ompReader      // omp 的会话文件读到哪了（见 chat_omp.go 的 syncOmpLocked）
	opencode       opencodeReader // opencode 的会话库读到哪了（见 chat_opencode.go 的 syncOpencodeLocked）
	opencodeStamp  string
	opencodeTurnAt int64
	dshStamp       string     // dsh 休眠/冷载入时记录的会话文件签名（活对话由 ACP 实时流维护）
	agyRun         []Subagent // agy / codex / omp / opencode / dsh：还在跑的子代理和后台命令，隔一会儿重算一次；nil = claude 对话
	agyRunAt       time.Time
	usage          *ContextUsage
	usageAt        int64  // usage 对应那条记录的时间（毫秒），用于和状态栏的实时上下文比谁新
	peak           int    // 换到现在这个模型以后，上下文最多用到过多少（见 contextLocked）
	actual         string // 最近一条回复的模型
	actualT        string // 那条回复的时间
	dialog         bool   // 上次看窗格时没有输入框
	// 没有输入框时终端里弹着的选择列表（认得出来的话），页面上显示成一张卡（见 tui_dialog.go）
	tui        *TUIDialog
	lastDialog string
	// 网页上的权限卡片和终端里的框是同一个请求的两半（见 tui_dialog.go 的 onCardLocked）：
	// twin 是卡片挂着时终端里弹着的那个框，settled 是最后一张卡片答掉的时候
	twin    string
	settled time.Time
	// 回退（见 rewind.go）：会话文件里人发的每句话接在哪条后面（认分叉用）；网页上正在终端里挪光标找那条；
	// 网页上点的那条（确认框弹出来以后，卡片上要知道是哪条）
	forks         *forks
	keep          *int // 刚读到「压缩到这里为止」的边界：原样留着的从哪条起，标在紧跟着的摘要上（Entry.Keep）
	rewinding     bool
	rewindAt      *rewindTarget
	rewindChanges [2]string // 确认框的 ID、上面写的恢复代码会撤掉的改动（见 rewindLabelLocked）
	// 主对话这一轮开没开着：发了话 / 回了话是开着，写下 turn_duration 或被打断就是收尾了（见 turnOpen）
	turnOpen bool
	// 输入框空着时 TUI 淡色显示的「猜你下一句要说的」，原样给页面的输入框（见 lookAtPane）
	suggestion string
	// Orca 的终端：输入框里上次看到的字、它是不是 claude 猜的下一句、上次看到输入框空着和上次看是什么时候（毫秒，见 orcaSuggestion）
	orcaDraft   string
	orcaHint    bool
	orcaEmptyAt int64
	orcaLookAt  int64
	shells      int  // TUI 状态栏上的「N shells」：还在跑的后台命令数，-1 = 还没看过
	monitors    int  // TUI 状态栏上的「N monitors」：还在跑的监视数
	hasMonitors bool // 是否由 paneBgCounts 分开统计了 shells 与 monitors（兼容旧调用只设 shells）
	// 会话里现在用的模型、effort、ultracode（on / off），按会话文件里出现的顺序记最新的（见 syncLocked）
	model     stamped
	effort    stamped
	ultracode stamped
	// 子代理（见 subagents.go）：派出去的全部，和上次推给页面的还在跑的那些。
	// agentOff：子代理各自的文件读到哪儿了（只有去认它们起的后台命令时才读，见 syncAgentFilesLocked）
	agents     map[string]*Subagent
	agentOff   map[string]int64
	running    []Subagent
	lastAgents string

	// 排队的消息（见 queue.go）：TUI 队里的、agy 待投递的、网页刚发还没打进去的
	tuiQueue  []tuiQueued
	agyQueue  []agyQueued
	qseq      int
	dequeues  int // dequeue 了还没见着对应的 user 消息
	outbox    []outMsg
	lastQueue string

	lastState string
	lastCtx   string
	liveText  string // ACP 实时流式输出中的未落盘文本（随 rm.mu 严格线性化，断线重连时补发 delta）
}

type subscriber struct {
	ch   chan []byte
	once sync.Once
}

func (s *subscriber) close() { s.once.Do(func() { close(s.ch) }) }

// ContextUsage：上下文用量，按最近一条回复的 usage 算（和 statusline 一样）
type ContextUsage struct {
	TotalTokens          int     `json:"totalTokens"`
	MaxTokens            int     `json:"maxTokens,omitempty"`
	Percentage           float64 `json:"percentage,omitempty"`
	AutoCompactThreshold int     `json:"autoCompactThreshold,omitempty"`
	IsAutoCompactEnabled bool    `json:"isAutoCompactEnabled,omitempty"`
	Model                string  `json:"model,omitempty"`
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
	// attachment：开着 ultracode 时每句话后面跟一条 ultra_effort_enter，关掉后的第一句话跟 ultra_effort_exit
	Attachment *struct {
		Type string `json:"type"`
	} `json:"attachment"`
	Message *struct {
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
		rm.path, rm.offset, rm.entries, rm.base, rm.usage, rm.usageAt, rm.peak, rm.actual, rm.actualT = path, 0, nil, 0, nil, 0, 0, "", ""
		rm.model, rm.effort, rm.ultracode = stamped{}, stamped{}, stamped{}
		rm.agents, rm.agentOff, rm.running, rm.lastAgents = map[string]*Subagent{}, nil, nil, ""
		rm.tuiQueue, rm.dequeues = nil, 0
		rm.turnOpen = false
		rm.forks, rm.rewindAt, rm.keep = newForks(), nil, nil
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
		rm.offset, rm.entries, rm.base, rm.forks = 0, nil, 0, newForks()
		reset = true
	}
	if rm.forks == nil {
		rm.forks = newForks()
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
			strings.Contains(line, `"Bash"`) || strings.Contains(line, "run_in_background") ||
			strings.Contains(line, "tool_result") || strings.Contains(line, "task-notification") {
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
				rm.usageAt = stampedAt("", u.Timestamp).t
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
			if uc := ultracodeEcho(u.Message.Content); uc != "" {
				rm.ultracode = stampedAt(uc, u.Timestamp)
			}
		case u.Type == "attachment" && !u.IsSidechain && u.Attachment != nil:
			switch u.Attachment.Type {
			case "ultra_effort_enter":
				rm.ultracode = stampedAt("on", u.Timestamp)
			case "ultra_effort_exit":
				rm.ultracode = stampedAt("off", u.Timestamp)
			}
		}
		// 回退过：从旧的那句起都不在现在这条分支上了，页面重新拿快照
		if k := rm.forks.at(&r); k >= 0 {
			rm.cutLocked(k)
			first, reset = min(first, len(rm.entries)), true
		}
		if k := rm.forks.kept(&r); k >= 0 {
			rm.keep = &k
		}
		if e := entryFromRecord(&r); e != nil {
			if r.IsCompactSummary {
				e.Keep, rm.keep = rm.keep, nil
				// 刚压缩完：清掉压缩前那轮的高占用，避免进度条一直停在 85%~95% 直到下次回复
				rm.usage = nil
				rm.usageAt = stampedAt("", u.Timestamp).t
			}
			rm.entries = append(rm.entries, *e)
			rm.forks.note(&r, rm.base+len(rm.entries)-1)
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

// refreshNativeTasksLocked 统一刷新原生协议（stream / app-server / ACP）对话的活跃子代理与后台命令列表。
// 调用方须持有 rm.mu。
func (h *chatHub) refreshNativeTasksLocked(rm *room, a agentState) bool {
	if h.s.native.has(rm.name) {
		if ch, ok := h.s.native.get(rm.name); ok && ch.drv != nil {
			rm.agyRun = ch.drv.refreshSubagents()
			rm.agyRunAt = time.Now()
			rm.running = rm.agyRun
			return true
		}
		return false
	}
	if h.s.acp.has(rm.name) {
		switch normAgent(a.Agent) {
		case agentAgy:
			if a.SessionID == "" {
				rm.agyRun = []Subagent{}
			} else {
				rm.syncAgyTasksLocked(h.s.transcriptPath(a))
				rm.agyRun = h.s.agyTasks(&rm.agy, a.SessionID, a.Pid)
			}
		case agentOpencode:
			if a.SessionID == "" {
				rm.agyRun = []Subagent{}
			} else {
				rm.agyRun = h.s.opencodeTasks(&rm.opencode, a.SessionID)
			}
		case agentDsh:
			if a.SessionID == "" {
				rm.agyRun = []Subagent{}
			} else {
				rm.agyRun = h.s.dshTasksFor(a.SessionID, a.Pid)
			}
		default:
			return false
		}
		rm.agyRunAt = time.Now()
		rm.running = rm.agyRun
		return true
	}
	return false
}

// syncRoomLocked：跟一遍这个对话的会话文件。各 CLI 的会话文件格式不一样，读出来的 Entry 是同一种
func (h *chatHub) syncRoomLocked(rm *room, a agentState) (added []Entry, reset bool, turns []int64) {
	// 活跃原生协议（stream / app-server / ACP）对话的消息由协议实时写入 rm.entries，此处统一收口到任务状态刷新
	if h.s.native.has(rm.name) || h.s.acp.has(rm.name) {
		if rm.agyRun == nil || time.Since(rm.agyRunAt) > 2*time.Second {
			h.refreshNativeTasksLocked(rm, a)
		}
		return nil, false, nil
	}
	if normAgent(a.Agent) == agentCodex {
		added, reset, turns = rm.syncCodexLocked(h.s.transcriptPath(a))
		switch {
		case rm.path == "":
			rm.agyRun = []Subagent{}
		case reset || len(added) > 0 || rm.agyRun == nil || time.Since(rm.agyRunAt) > 2*time.Second:
			rm.agyRun, rm.agyRunAt = h.s.codexTasks(&rm.codex, a.SessionID), time.Now()
		}
		return added, reset, turns
	}
	if normAgent(a.Agent) == agentAgy {
		// 运行状态以扫出来的综合结果（Orca / TUI / 未完成步骤）或会话目录为准，避免 summaries 滞后时误推一轮完成
		running := a.Status == "running"
		if !running {
			if o, ok := h.s.orca.chat(rm.name); !ok || o.Lead != "done" {
				sum, _ := h.s.agyLookup(a.SessionID)
				running = agyRunning(sum.status)
			}
		}
		added, reset, turns = rm.syncAgyLocked(h.s.transcriptPath(a), running)
		rm.agyQueue = h.s.agyQueued(a.SessionID, &rm.agy)
		// 子代理、后台命令：会话库变了马上重算，没变也隔两秒看一眼（子代理写的是它自己的库）
		switch {
		case a.SessionID == "":
			rm.agyRun = []Subagent{}
		case reset || len(added) > 0 || rm.agyRun == nil || time.Since(rm.agyRunAt) > 2*time.Second:
			rm.agyRun, rm.agyRunAt = h.s.agyTasks(&rm.agy, a.SessionID, a.Pid), time.Now()
		}
		return added, reset, turns
	}
	if normAgent(a.Agent) == agentOmp {
		added, reset, turns = rm.syncOmpLocked(h.s.transcriptPath(a))
		switch {
		case rm.path == "":
			rm.agyRun = []Subagent{}
		case reset || len(added) > 0 || rm.agyRun == nil || time.Since(rm.agyRunAt) > 2*time.Second:
			rm.agyRun, rm.agyRunAt = h.s.ompTasks(&rm.omp, rm.path), time.Now()
		}
		return added, reset, turns
	}
	if normAgent(a.Agent) == agentOpencode {
		running := a.Status == "running"
		added, reset, turns = rm.syncOpencodeLocked(h.s, a.SessionID, running)
		switch {
		case a.SessionID == "":
			rm.agyRun = []Subagent{}
		case reset || len(added) > 0 || rm.agyRun == nil || time.Since(rm.agyRunAt) > 2*time.Second:
			rm.agyRun, rm.agyRunAt = h.s.opencodeTasks(&rm.opencode, a.SessionID), time.Now()
		}
		return added, reset, turns
	}
	if normAgent(a.Agent) == agentDsh {
		added, reset, turns = rm.syncDshLocked(h.s, h.s.transcriptPath(a), false)
		switch {
		case a.SessionID == "":
			rm.agyRun = []Subagent{}
		case reset || len(added) > 0 || rm.agyRun == nil || time.Since(rm.agyRunAt) > 2*time.Second:
			rm.agyRun, rm.agyRunAt = h.s.dshTasksFor(a.SessionID, a.Pid), time.Now()
		}
		return added, reset, turns
	}
	rm.agyRun = nil
	return rm.syncLocked(h.s.transcriptPath(a))
}

// agentOf：这个对话里跑的是哪个 CLI（往终端里打字、认输入框的时候要分）。没记过的当 claude
func (h *chatHub) agentOf(name string) string {
	if h.s.status == nil {
		return agentClaude
	}
	a, _ := h.s.status.get(name)
	return normAgent(a.Agent)
}

// chatCatalog：这个对话能选的模型和斜杠命令。claude 的要另起进程去问，这里只给缓存里有的（没有是 nil）
func (s *Server) chatCatalog(a agentState) json.RawMessage {
	switch normAgent(a.Agent) {
	case agentCodex:
		return s.codexCatalog()
	case agentAgy:
		return s.agyCatalog()
	case agentOmp:
		return s.ompCatalog()
	case agentOpencode:
		return s.opencodeCatalog()
	case agentDsh:
		return s.dshCatalog()
	}
	if a.Cwd == "" {
		return nil
	}
	return s.cachedCatalog(s.catalogDir(a.Cwd))
}

// ---- 对话信息 ----

func (s *Server) projectOf(cwd string) string {
	refs := s.projectList()
	best, _ := s.owner(cwd, refPaths(refs))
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
	if normAgent(a.Agent) == agentCodex {
		// codex 的会话文件不按目录放，扫到了才知道在哪（记在 Transcript 里）；刚续上、还没扫过的按 ID 找
		for _, f := range s.codexAll() {
			if a.SessionID != "" && f.id == a.SessionID {
				return f.path
			}
		}
		return ""
	}
	if normAgent(a.Agent) == agentAgy {
		// agy 的会话库按 ID 放；还没说过话的没有
		if a.SessionID == "" || !sessionIDRe.MatchString(a.SessionID) {
			return ""
		}
		if p := s.agyDBPath(a.SessionID); isFile(p) {
			return p
		}
		return ""
	}
	if normAgent(a.Agent) == agentOmp {
		if a.SessionID != "" {
			if f, ok := s.ompByID(a.SessionID); ok {
				return f.path
			}
		}
		return ""
	}
	if normAgent(a.Agent) == agentOpencode {
		if a.SessionID != "" {
			if sess, ok := s.opencodeByID(a.SessionID); ok {
				return sess.path
			}
		}
		return ""
	}
	if normAgent(a.Agent) == agentDsh {
		if a.SessionID != "" {
			if sess, ok := s.dshByID(a.SessionID); ok {
				return sess.path
			}
		}
		return ""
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

// echoText：一条用户记录的正文（字符串，或者几段 text 拼起来）
func echoText(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) != nil {
		var blocks []rawBlock
		if json.Unmarshal(content, &blocks) != nil {
			return ""
		}
		for _, b := range blocks {
			text += b.Text
		}
	}
	return text
}

// /effort ultracode on|off 的回显：「Ultracode on (this session only): …」「Ultracode off. Effort stays high.」；
// 开不了时是「Ultracode needs dynamic workflows enabled…」「Ultracode isn't available on …」；
// 光打 /effort 看现在的档位，开着时后面跟「 · Ultracode on」
var ultracodeEchoRe = regexp.MustCompile(`<local-command-stdout>(?:[^<]* · )?Ultracode (on|off|needs|isn't)\b`)

// ultracodeEcho：这条记录说 ultracode 现在开着（on）还是关着（off），不相干的是空的
func ultracodeEcho(content json.RawMessage) string {
	text := echoText(content)
	if !strings.Contains(text, "Ultracode ") {
		return ""
	}
	m := ultracodeEchoRe.FindStringSubmatch(text)
	switch {
	case m == nil:
		return ""
	case m[1] == "on":
		return "on"
	}
	return "off"
}

// switchEcho 从一条用户记录里认出 /model、/effort 的回显，返回模型全名（认不出就原样）和 effort
func switchEcho(content json.RawMessage) (model, effort string) {
	text := echoText(content)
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

// chatVia 返回对话的传输协议标识（单一真值源，供 chatInfo 与 /api/session 共用）。
func (s *Server) chatVia(name string, a agentState) string {
	agent := normAgent(a.Agent)
	if _, ok := s.orca.chat(name); ok {
		return viaOrcaChat
	}
	if s.acp.owned(name) || (acpChatAgent(agent) && (!a.Scanned || (a.Asleep > 0 && !s.realTermHas(name)))) {
		return viaACP
	}
	if s.native.owned(name) || (nativeStreamAgent(agent) && (!a.Scanned || a.Asleep > 0) && !s.realTermHas(name)) {
		return nativeViaFor(agent)
	}
	return ""
}

// chatInfo：tm / te 是会话文件里读到的模型、effort（没读就是空的），和 hooks / 起的时候 / 网页上刚切的比，取最新的。
// 返回的第二个值是现在这个模型是什么时候定的：那之前的回复是旧模型回的，不算「实际回复的模型」
func (s *Server) chatInfo(name string, a agentState, pending int, tm, te stamped) (ChatInfo, int64) {
	agent := normAgent(a.Agent)
	c := ChatInfo{
		ID: name, Agent: agent, Cwd: a.Cwd, SessionID: a.SessionID, Title: s.title(a),
		Status: a.Status, Detail: a.Detail, Activity: a.Activity, PermissionMode: a.Mode,
		Pending: pending, State: "idle", Asleep: a.Asleep, Waking: s.waking.waking(name),
		Via: s.chatVia(name, a),
	}
	model := newer(stamped{a.Model, a.ModelAt}, tm)
	effort := newer(stamped{a.Effort, a.EffortAt}, te)
	c.Model, c.Effort = model.v, effort.v
	c.Ultracode = agent == agentClaude && a.Ultracode == "on" // 会话文件里的在 infoLocked 里再比
	if c.Model == "" {
		c.Model = "default"
	}
	if c.PermissionMode == "" {
		c.PermissionMode = defaultMode(agent)
	}
	if c.Status == "running" || c.Status == "waiting" {
		c.State = "running"
	}
	if c.Status != "running" {
		c.Activity = ""
	}
	if a.Cwd != "" {
		c.Project = s.projectOf(a.Cwd)
	}
	if agent == agentCodex {
		// 模型、effort 是扫的时候从会话记录里读的（起的时候选的在它们之前）；default / 没指定的在模型表里查出具体的
		slug, defEffort, _, _ := s.codexResolve(c.Model)
		c.ResolvedModel = slug
		if c.Effort == "" {
			c.Effort = defEffort
		}
		return c, model.t
	}
	if agent == agentAgy {
		// 模型、effort 是扫的时候从状态栏上读的；default / 状态栏上的名字在模型表里查出是哪个
		if m, defEffort, ok := s.agyResolve(c.Model); ok {
			c.ResolvedModel = m.Slug
			if c.Model != "default" {
				c.Model = m.Slug
			}
			if c.Effort == "" {
				c.Effort = defEffort
			}
		} else {
			c.ResolvedModel = c.Model
		}
		return c, model.t
	}
	if agent == agentOmp {
		if slug, defEffort, ok := s.ompResolve(c.Model); ok {
			c.ResolvedModel = slug
			if c.Effort == "" {
				c.Effort = defEffort
			}
		} else {
			c.ResolvedModel = c.Model
		}
		return c, model.t
	}
	if agent == agentOpencode {
		if slug, defEffort, ok := s.opencodeResolve(c.Model); ok {
			c.ResolvedModel = slug
			if c.Effort == "" {
				c.Effort = defEffort
			}
		} else {
			c.ResolvedModel = c.Model
		}
		return c, model.t
	}
	if agent == agentDsh {
		if slug, defEffort, ok := s.dshResolve(c.Model); ok {
			c.ResolvedModel = slug
			if c.Effort == "" {
				c.Effort = defEffort
			}
		} else {
			c.ResolvedModel = c.Model
		}
		return c, model.t
	}
	var cat json.RawMessage
	if a.Cwd != "" {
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
	if p, _ := s.owner(cwd, refPaths(s.projectList())); p != "" && isDir(p) {
		return p
	}
	return cwd
}

// infoLocked：加上会话文件里才有的（实际回复的模型）
func (h *chatHub) infoLocked(rm *room, a agentState) ChatInfo {
	c, modelAt := h.s.chatInfo(rm.name, a, len(rm.pending), rm.model, rm.effort)
	c.Dialog = rm.dialog
	if c.Agent == agentClaude {
		c.Ultracode = newer(stamped{a.Ultracode, a.UltracodeAt}, rm.ultracode).v == "on"
	}
	if c.Status == "error" {
		c.Retry = h.retryInfo(rm.name)
	}
	// 这一轮完了，后台命令 / 子代理还在跑：跑完 claude 会接着处理，页面上标「后台运行中」（状态表那边也会跟着改，见 statusStore.sync）
	if c.Status == "idle" || c.Status == "done" {
		for _, ag := range rm.running {
			if ag.Background {
				c.Status = "background"
				break
			}
		}
	} else if !a.Scanned && c.Status == "background" && len(rm.running) == 0 && rm.shells <= 0 && rm.monitors <= 0 {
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

// claudeSettingsMeta：~/.claude/settings.json 里与上下文窗口/自动压缩有关的设置，按路径和修改时间缓存
type claudeSettingsMeta struct {
	default1M          bool
	autoCompactEnabled bool
	autoCompactPct     float64 // CLAUDE_AUTOCOMPACT_PCT_OVERRIDE（1–100）；0 = 未覆盖
}

var claudeSettingsCache struct {
	mu    sync.Mutex
	path  string
	mtime time.Time
	v     claudeSettingsMeta
}

func (s *Server) claudeSettings() claudeSettingsMeta {
	def := claudeSettingsMeta{autoCompactEnabled: true}
	if s == nil || s.cfg == nil || s.cfg.ClaudeDir == "" {
		return def
	}
	path := s.userSettingsPath()
	fi, err := os.Stat(path)
	if err != nil {
		return def
	}
	claudeSettingsCache.mu.Lock()
	defer claudeSettingsCache.mu.Unlock()
	if claudeSettingsCache.path == path && fi.ModTime().Equal(claudeSettingsCache.mtime) {
		return claudeSettingsCache.v
	}
	out := def
	if data, err := os.ReadFile(path); err == nil {
		var doc struct {
			Model              string            `json:"model"`
			AutoCompactEnabled *bool             `json:"autoCompactEnabled"`
			Env                map[string]string `json:"env"`
		}
		if json.Unmarshal(data, &doc) == nil {
			out.default1M = strings.HasSuffix(strings.ToLower(strings.TrimSpace(doc.Model)), "[1m]")
			if doc.AutoCompactEnabled != nil {
				out.autoCompactEnabled = *doc.AutoCompactEnabled
			}
			if raw := strings.TrimSpace(doc.Env["CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"]); raw != "" {
				if p, err := strconv.ParseFloat(raw, 64); err == nil && p > 0 && p <= 100 {
					out.autoCompactPct = p
				}
			}
		}
	}
	claudeSettingsCache.path, claudeSettingsCache.mtime, claudeSettingsCache.v = path, fi.ModTime(), out
	return out
}

// contextLocked：上下文用了多少。窗口多大按这个顺序定：
//  1. codex：会话文件里写着 model_context_window
//  2. agy：按模型推断（Gemini 1M / Claude 200k 或 1M / GPT-OSS 128k）；未知模型只报 TotalTokens
//  3. claude：状态栏 JSON 里的 context_window_size > 模型带 [1m]（或 settings.json 默认带 [1m]）> 峰值超过 20 万 → 1M > 默认 200k
func (h *chatHub) contextLocked(rm *room, a agentState, info ChatInfo) *ContextUsage {
	agent := normAgent(a.Agent)
	var u ContextUsage
	hasJSONL := rm.usage != nil
	if hasJSONL {
		u = *rm.usage
	}
	// 状态栏 JSON 的 context_window 比会话文件更新（例如刚压缩完还没发下一轮）时优先采用
	slFresh := agent == agentClaude && a.CtxAt > rm.usageAt && (a.CtxUsed > 0 || (a.CtxPct != nil && *a.CtxPct > 0 && a.Window > 0))
	if slFresh {
		if a.CtxUsed > 0 {
			u.TotalTokens = a.CtxUsed
		} else if a.CtxPct != nil && a.Window > 0 {
			u.TotalTokens = int(math.Round(*a.CtxPct / 100 * float64(a.Window)))
		}
		if u.Model == "" {
			u.Model = cmp.Or(info.ActualModel, info.ResolvedModel, info.Model)
		}
	} else if !hasJSONL {
		return nil
	}
	if agent == agentAgy || agent == agentOmp || agent == agentOpencode || agent == agentDsh {
		u.Model = cmp.Or(u.Model, info.ResolvedModel, info.Model)
		if u.MaxTokens == 0 {
			switch agent {
			case agentOmp:
				u.MaxTokens = ompContextWindow(u.Model, u.TotalTokens, rm.peak)
			case agentOpencode:
				u.MaxTokens = opencodeContextWindow(u.Model, u.TotalTokens, rm.peak)
			case agentDsh:
				u.MaxTokens = dshContextWindow(u.Model, u.TotalTokens, rm.peak)
			default:
				u.MaxTokens = agyContextWindow(u.Model, u.TotalTokens, rm.peak)
			}
		}
		if u.MaxTokens > 0 {
			u.Percentage = float64(u.TotalTokens) / float64(u.MaxTokens) * 100
		}
		return &u
	}
	cs := h.s.claudeSettings()
	switch {
	case u.MaxTokens > 0: // codex：窗口多大会话文件里写着
	case a.Window > 0:
		u.MaxTokens = a.Window
	case strings.Contains(strings.ToLower(info.ResolvedModel), "[1m]") ||
		strings.Contains(strings.ToLower(info.Model), "[1m]") ||
		max(u.TotalTokens, rm.peak) > 200_000 ||
		(info.Model == "default" && info.ResolvedModel == "" && cs.default1M):
		u.MaxTokens = 1_000_000
	default:
		u.MaxTokens = 200_000
	}
	if slFresh && a.CtxPct != nil && a.CtxUsed == 0 {
		u.Percentage = *a.CtxPct
	} else {
		u.Percentage = float64(u.TotalTokens) / float64(u.MaxTokens) * 100
	}
	if agent == agentClaude && u.MaxTokens > 0 {
		u.IsAutoCompactEnabled = cs.autoCompactEnabled
		if cs.autoCompactEnabled {
			if cs.autoCompactPct > 0 {
				u.AutoCompactThreshold = int(math.Round(float64(u.MaxTokens) * cs.autoCompactPct / 100))
			} else {
				u.AutoCompactThreshold = max(u.MaxTokens-33_000, int(float64(u.MaxTokens)*0.8))
			}
		}
	}
	return &u
}

func (h *chatHub) snapshotLocked(rm *room, a agentState) map[string]any {
	info := h.infoLocked(rm, a)
	p := pageOf(rm.entries, rm.base, 0, pageSize)
	rm.lastState = mustString(info)
	ctx := h.contextLocked(rm, a, info)
	rm.lastCtx = mustString(ctx)
	cat := h.s.chatCatalog(a)
	rm.lastAgents = mustString(rm.running)
	queue := h.roomQueueLocked(rm, info.Status)
	rm.lastQueue = mustString(queue)
	return map[string]any{
		"type": "snapshot", "chat": info, "catalog": cat, "context": ctx, "agents": rm.running, "queue": queue,
		"entries": p.Entries, "start": p.Start, "more": p.More, "lead": p.Lead, "pending": rm.pending, "suggestion": rm.suggestion,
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
	if !ok || (a.Asleep == 0 && !h.s.tmuxHas(name)) { // 休眠着的照样能看（记录从会话文件读），发消息时再接上
		return nil, nil, nil, false
	}
	rm := h.room(name)
	rm.mu.Lock()
	cold := rm.stop == nil
	rm.mu.Unlock()
	if cold {
		// 没人看着的时候没在跟：屋子里记的对话框、扫出来的状态都是上次有人看时的。先看一眼，快照里才是现在的 ——
		// 不然刚打开那一下，等你回答的对话会先闪一条「去终端处理」，或者一张早就答掉了的卡
		h.s.rescan(name)
		h.lookAtPane(rm, a)
		if a, ok = h.s.status.chat(name); !ok {
			return nil, nil, nil, false
		}
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if !h.refreshNativeTasksLocked(rm, a) {
		h.syncRoomLocked(rm, a)
	}
	rm.running = rm.runningTasksLocked()
	sub := &subscriber{ch: make(chan []byte, 1024)}
	rm.subs[sub] = struct{}{}
	snap, _ := json.Marshal(h.snapshotLocked(rm, a))
	if rm.liveText != "" {
		if b, err := json.Marshal(map[string]any{"type": "delta", "text": rm.liveText}); err == nil {
			sub.ch <- b
		}
	}
	if rm.stop == nil {
		rm.stop = make(chan struct{})
		go h.follow(rm, rm.stop)
	}
	if normAgent(a.Agent) == agentClaude && a.Cwd != "" && h.s.cachedCatalog(h.s.catalogDir(a.Cwd)) == nil {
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
	var lastScan time.Time
	for tick := 0; ; tick++ {
		poked := false
		select {
		case <-stop:
			return
		case <-t.C:
		case <-rm.poke:
			poked = true
		}
		if tick%3 == 0 || (poked && time.Since(lastScan) >= 350*time.Millisecond) {
			lastScan = time.Now()
			h.s.rescan(rm.name) // 没挂 hooks 的状态靠扫，开着对话页时扫勤一点
		}
		a, ok := h.s.status.chat(rm.name)
		if !ok || (tick%5 == 0 && a.Asleep == 0 && !h.s.tmuxHas(rm.name)) {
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
		if tick%3 == 0 && a.Asleep == 0 {
			h.lookAtPane(rm, a)
		}
		rm.mu.Lock()
		added, reset, turns := h.syncRoomLocked(rm, a)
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
		if c := mustString(ctx); c != rm.lastCtx {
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
	if h.s.acp.has(rm.name) || (!a.Scanned && acpChatAgent(a.Agent)) || h.s.isNativeStreamChat(rm.name) {
		return // 原生协议对话（ACP / stream / app-server）没有 TUI 窗格
	}
	if normAgent(a.Agent) == agentCodex {
		h.lookAtCodexPane(rm)
		return
	}
	if normAgent(a.Agent) == agentAgy {
		h.lookAtAgyPane(rm)
		return
	}
	if normAgent(a.Agent) == agentOmp {
		h.lookAtOmpPane(rm)
		return
	}
	if normAgent(a.Agent) == agentOpencode {
		h.lookAtOpencodePane(rm)
		return
	}
	// Orca 的终端：抓屏没有颜色（styled 是空的），输入框里的字另外给（draft）。at：抓屏之前的时间
	ot, viaOrca := h.s.orca.term(rm.name)
	at := time.Now().UnixMilli()
	var styled, pane, draft string
	var err error
	if viaOrca {
		pane, draft, err = h.s.orca.screenDraft(ot)
	} else {
		styled, pane, err = h.s.captureStyled(rm.name)
	}
	if err != nil {
		return
	}
	ready := inputReady(pane)
	rm.mu.Lock()
	rewinding := rm.rewinding
	rm.mu.Unlock()
	if rewinding { // 网页上点了回退、正在终端里挪光标：列表一直在变，挪完了再看
		return
	}
	suggestion := ""
	var dlg *TUIDialog
	alone := !ready // 终端里弹着框，而且网页上没有它的卡片：得在页面上那张卡里选，或者去终端处理
	switch {
	case ready && viaOrca:
		suggestion = h.orcaSuggestion(rm, a, ot, draft, at)
	case ready:
		suggestion = promptSuggestion(styled)
	default:
		d, ok := h.s.dialogOf(rm.name, pane) // 认不出来的 d.ID 是空的
		switch {
		case ok && d.Kind != "":
			dlg = &d
		case ok && h.acceptSwitch(rm.name, d):
			// 切模型 / effort 的确认框：正在替你选是，页面上不提它
			alone = false
		case h.onCard(rm.name, d.ID):
			// 网页上已经有权限卡片（hook 在等）、或者刚在卡片上答掉：不重复显示，终端里那个自己会关
			alone = false
		case ok:
			dlg = &d
		}
	}
	h.trackDialog(rm.name, dlg)
	// claude 起的名称（窗格的标题）：列 tmux 会话时也会看，对话页开着时看勤一点，刚起好名页面上就换
	if title, err := h.s.paneTitle(rm.name); err == nil {
		if n := claudeName(title); n != a.Name {
			h.s.status.update(rm.name, false, func(a *agentState) { a.Name = n })
		}
	}
	rm.mu.Lock()
	rm.dialog = alone
	if ready && len(rm.pending) == 0 {
		rm.twin, rm.settled = "", time.Time{} // 框关了：之后再弹的是新的
	}
	if dlg != nil && dlg.Kind == "rewind" {
		rm.rewindLabelLocked(dlg)
	}
	old := rm.tui
	if j := mustString(dlg); j != rm.lastDialog {
		rm.lastDialog, rm.tui = j, dlg
		rm.broadcastLocked(map[string]any{"type": "dialog", "dialog": dlg, "now": time.Now().UnixMilli()})
	}
	// 回退的确认框没了、输入框里有字：在终端里选了恢复对话，那条消息退回了输入框（见 rewind.go 的 restoredLocked）
	if old != nil && old.Kind == "rewind" && dlg == nil && ready && promptText(styled) != "" {
		h.restoredLocked(rm, a, *old)
	}
	if sh, mo, ok := paneBgCounts(pane); ok {
		rm.shells, rm.monitors, rm.hasMonitors = sh, mo, true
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
var shellsRe = regexp.MustCompile(`· (\d+) (shells?|monitors?)\b`)

// paneBgCounts：分别认出状态栏上的 shells 数和 monitors 数；输入框在（能看到状态栏）时才算数
func paneBgCounts(pane string) (shells, monitors int, ok bool) {
	if !inputReady(pane) {
		return 0, 0, false
	}
	for _, m := range shellsRe.FindAllStringSubmatch(paneFooter(pane), -1) {
		k, _ := strconv.Atoi(m[1])
		if strings.HasPrefix(m[2], "monitor") {
			monitors += k
		} else {
			shells += k
		}
	}
	return shells, monitors, true
}

// paneShells：shells + monitors 总数（供 hasBackground 与测试用）
func paneShells(pane string) (int, bool) {
	sh, mo, ok := paneBgCounts(pane)
	return sh + mo, ok
}

// trimShellList：当识别出的后台任务比状态栏多时裁到 want 条：优先保留已拿到 backgroundTaskId/taskId 的，其次按启动时间留最新的
func trimShellList(list []Subagent, want int) []Subagent {
	if want <= 0 {
		return nil
	}
	if len(list) <= want {
		return list
	}
	var confirmed, pending []Subagent
	for _, x := range list {
		if x.AgentID != "" {
			confirmed = append(confirmed, x)
		} else {
			pending = append(pending, x)
		}
	}
	if len(confirmed) >= want {
		return confirmed[len(confirmed)-want:]
	}
	need := want - len(confirmed)
	return append(confirmed, pending[len(pending)-need:]...)
}

// runningTasksLocked：还在跑的子代理和后台命令。后台命令与监视各自以状态栏上的数为准：显示 0 就都完了；
// 会话文件里没等到通知的比这个数多，优先保留已拿到任务 ID 的记录；比这个数少的去子代理文件里再认一遍，还差的补占位
func (rm *room) runningTasksLocked() []Subagent {
	if rm.agyRun != nil {
		return rm.agyRun // agy / codex 的另算（syncRoomLocked）
	}
	agents, shells := rm.tasksLocked()
	if rm.hasMonitors {
		var bash, mons []Subagent
		for _, s := range shells {
			if s.Type == "monitor" {
				mons = append(mons, s)
			} else {
				bash = append(bash, s)
			}
		}
		if (rm.shells > len(bash) || rm.monitors > len(mons)) && rm.syncAgentFilesLocked() {
			agents, shells = rm.tasksLocked()
			bash, mons = nil, nil
			for _, s := range shells {
				if s.Type == "monitor" {
					mons = append(mons, s)
				} else {
					bash = append(bash, s)
				}
			}
		}
		if rm.shells >= 0 && len(bash) > rm.shells {
			bash = trimShellList(bash, rm.shells)
		}
		for i := len(bash); i < rm.shells; i++ {
			bash = append(bash, Subagent{Kind: "shell", ToolUseID: fmt.Sprintf("shell-%d", i), Background: true})
		}
		if len(mons) > rm.monitors {
			mons = trimShellList(mons, rm.monitors)
		}
		for i := len(mons); i < rm.monitors; i++ {
			mons = append(mons, Subagent{Kind: "shell", Type: "monitor", ToolUseID: fmt.Sprintf("monitor-%d", i), Background: true})
		}
		return append(append(agents, mons...), bash...)
	}
	if rm.shells > len(shells) && rm.syncAgentFilesLocked() {
		agents, shells = rm.tasksLocked()
	}
	if rm.shells >= 0 && len(shells) > rm.shells {
		shells = trimShellList(shells, rm.shells)
	}
	// 还是对不上：rcweb 起来之前就在跑的、或者会话文件里压根没记下的。只知道有几条
	for i := len(shells); i < rm.shells; i++ {
		shells = append(shells, Subagent{Kind: "shell", ToolUseID: fmt.Sprintf("shell-%d", i), Background: true})
	}
	return append(agents, shells...)
}

// tasksLocked：把还在跑的分成子代理和后台命令两摞
func (rm *room) tasksLocked() (agents, shells []Subagent) {
	for _, a := range runningAgents(rm.path, rm.agents) {
		if a.Kind == "shell" {
			shells = append(shells, a)
		} else {
			agents = append(agents, a)
		}
	}
	return agents, shells
}

// hasBackground：这一轮完了以后还有活在后台跑（后台命令、子代理）—— 跑完 claude 会接着处理，不算做完。
// 看一眼窗格（状态栏上的 N shells），再跟一遍会话文件（子代理），没开着对话页也能算
func (h *chatHub) hasBackground(name string) bool {
	a, ok := h.s.status.chat(name)
	if !ok {
		return false
	}
	if h.s.acp.has(name) || h.s.native.has(name) {
		rm := h.room(name)
		rm.mu.Lock()
		defer rm.mu.Unlock()
		h.refreshNativeTasksLocked(rm, a)
		if j := mustString(rm.running); j != rm.lastAgents {
			rm.lastAgents = j
			rm.broadcastLocked(map[string]any{"type": "agents", "agents": rm.running})
		}
		for _, ag := range rm.running {
			if ag.Background {
				return true
			}
		}
		return false
	}
	pane, err := h.s.capturePane(name)
	rm := h.room(name)
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if err == nil {
		if sh, mo, ok := paneBgCounts(pane); ok {
			rm.shells, rm.monitors, rm.hasMonitors = sh, mo, true
		}
	}
	h.catchUpLocked(rm, a)
	rm.running = rm.runningTasksLocked()
	// 状态栏上的数就是准的：会话文件里对不上是哪几条命令（比如 rcweb 起来之前开的）也算后台有活
	return len(rm.running) > 0 || rm.shells > 0 || rm.monitors > 0
}

// catchUpLocked：在 follow 之外跟一遍会话文件（对话页没开着时、或者它的两拍之间）。这里读到的新行也得推给
// 开着的对话页：follow 下一轮再读就没有它们了
func (h *chatHub) catchUpLocked(rm *room, a agentState) {
	added, reset, turns := h.syncRoomLocked(rm, a)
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
	if h.s.isACPChat(name) {
		if ch, ok := h.s.acp.get(name); ok && ch.isRunning() {
			return true, a.Activity
		}
		return false, ""
	}
	if h.s.isNativeStreamChat(name) {
		if h.s.native.isRunning(name) {
			return true, a.Activity
		}
		return false, ""
	}
	rm := h.room(name)
	rm.mu.Lock()
	defer rm.mu.Unlock()
	h.catchUpLocked(rm, a)
	if !rm.turnOpen && rm.offset != 0 && len(rm.outbox) == 0 && !rm.queuedLocked() {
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
		if strings.HasPrefix(lines[i], "❯") && promptTop(lines[i-1]) {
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
	h.syncRoomLocked(rm, a)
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
	// 终端里那个框先一步被认出来、已经显示成卡了：它和这张是同一个请求，收掉，留这张
	if rm.tui != nil && rm.tui.Kind == "" {
		rm.twin, rm.tui, rm.lastDialog = rm.tui.ID, nil, "null"
		rm.broadcastLocked(map[string]any{"type": "dialog", "dialog": nil, "now": time.Now().UnixMilli()})
	}
	rm.dialog = false
	rm.broadcastLocked(map[string]any{"type": "permission", "req": req, "now": time.Now().UnixMilli()})
	rm.mu.Unlock()
	h.changed(name)
	decided, denied := false, false // 在网页上有了决定（点的、到点自动允许的），不是交回给终端 / claude 不等了
	defer func() {
		rm.mu.Lock()
		for i, p := range rm.pending {
			if p == req {
				rm.pending = append(rm.pending[:i:i], rm.pending[i+1:]...)
				break
			}
		}
		last := decided && len(rm.pending) == 0
		if last {
			rm.settled = time.Now()
		}
		rm.mu.Unlock()
		if last {
			// claude 要到下一个 hook（PostToolUse）才报「接着干了」，拒绝的话这一轮里都不一定再报。这里当场改：
			// 不然卡片没了、状态还是「等你回答」，页面上会闪一条「去终端处理」
			h.s.status.update(name, false, func(a *agentState) {
				if a.Status != "waiting" {
					return
				}
				a.Status, a.Pending, a.Detail = "running", "", ""
				if denied || mustAsk[in.ToolName] {
					a.Activity = "thinking" // 允许的普通工具接着跑它，PreToolUse 时已经记了
				}
			})
		}
		a, ok := h.s.status.chat(name)
		rm.mu.Lock()
		// 卡片没了和新的状态放在一条消息里：分两条的话，中间那一下页面上对不上
		done := map[string]any{"type": "permission_done", "id": req.ID}
		if ok {
			info := h.infoLocked(rm, a)
			rm.lastState, done["chat"] = mustString(info), info
		}
		rm.broadcastLocked(done)
		rm.mu.Unlock()
		h.changed(name)
	}()

	decide := func(a PermissionAnswer) {
		decided, denied = true, a.Choice == "deny"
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
	if t, ok := s.orca.term(name); ok {
		return s.orca.screen(t)
	}
	out, err := s.tmux("capture-pane", "-p", "-t", s.tmuxTarget(name)).Output()
	return string(out), err
}

// 输入框：上沿一道横线，下面紧跟着以 ❯ 开头的一行。弹着对话框（权限确认、选择列表）时没有。
// pane 是去掉颜色的
func inputReady(pane string) bool {
	lines := strings.Split(pane, "\n")
	for i := 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "❯") && promptTop(lines[i-1]) {
			return true
		}
	}
	return false
}

var (
	ansiRe   = regexp.MustCompile(`\x1b\[[0-9;:]*[A-Za-z]`)
	borderRe = regexp.MustCompile(`^─{10,}\s*$`)
	// 会话有名称（/rename、Desktop 里起的）时，2.1.325 把它嵌进输入框上沿靠右：「──────── 名称 ─」。
	// 只认得纯横线的话，输入框就当成不在了，整个对话一直显示「在终端里等你处理」
	titledBorderRe = regexp.MustCompile(`^─{2,} \S.* ─+\s*$`)
)

// promptTop：输入框上沿那道横线（line 去掉了颜色），带不带会话名称都算
func promptTop(line string) bool {
	return borderRe.MatchString(line) || titledBorderRe.MatchString(line)
}

// captureStyled：带颜色的（capture-pane -e），另外给一份去掉颜色的
func (s *Server) captureStyled(name string) (styled, plain string, err error) {
	// Orca 抓到的屏没有颜色，分不出输入框里是真打了字还是淡色的提示：带色的给空的 = 一律当输入框是空的（见 orca.go）
	if t, ok := s.orca.term(name); ok {
		plain, err = s.orca.screen(t)
		return "", plain, err
	}
	out, err := s.tmux("capture-pane", "-e", "-p", "-t", s.tmuxTarget(name)).Output()
	return string(out), ansiRe.ReplaceAllString(string(out), ""), err
}

// promptText：输入框里现在真打了的字（第一行）。styled 是 capture-pane -e 的输出（带颜色）：
// 空着时 TUI 会在输入框里淡色（SGR 2）显示一句提示（Try "…"、猜你下一句要说的），那不算
func promptText(styled string) string {
	lines := strings.Split(styled, "\n")
	for i := len(lines) - 1; i > 0; i-- {
		plain := ansiRe.ReplaceAllString(lines[i], "")
		if strings.HasPrefix(plain, "❯") && promptTop(ansiRe.ReplaceAllString(lines[i-1], "")) {
			return strings.TrimSpace(strings.TrimPrefix(withoutDim(lines[i]), "❯"))
		}
	}
	return ""
}

// promptSuggestion：输入框空着时 TUI 淡色显示的那句「猜你下一句要说的」（TUI 里 Tab 采纳）。
// 真打了字就没有；Try "…"、排着队时的 Press up to edit queued messages 这些是使用提示，不算。
// 长的会折成几行，一直收到输入框下沿那道横线
func promptSuggestion(styled string) string {
	lines := strings.Split(styled, "\n")
	for i := len(lines) - 1; i > 0; i-- {
		plain := ansiRe.ReplaceAllString(lines[i], "")
		if !strings.HasPrefix(plain, "❯") || !promptTop(ansiRe.ReplaceAllString(lines[i-1], "")) {
			continue
		}
		if strings.TrimSpace(strings.TrimPrefix(withoutDim(lines[i]), "❯")) != "" {
			return ""
		}
		var more []string
		for _, l := range lines[i+1:] {
			m := strings.TrimSpace(ansiRe.ReplaceAllString(l, ""))
			if m == "" || borderRe.MatchString(m) {
				break
			}
			more = append(more, m)
		}
		return joinSuggestion(strings.TrimSpace(strings.TrimPrefix(plain, "❯")), more)
	}
	return ""
}

// joinSuggestion：折成几行的提示接回一句；是使用提示（Try "…"、排着队时的 Press up to…）不是猜的下一句的，给空的
func joinSuggestion(out string, more []string) string {
	for _, m := range more {
		// 折行处：英文是在空格上折的，补回一个；中文直接接上
		if last, _ := utf8.DecodeLastRuneInString(out); last < utf8.RuneSelf || m[0] < utf8.RuneSelf {
			out += " "
		}
		out += m
	}
	for _, hint := range []string{`Try "`, "Press up to ", "Press Enter to edit ", "Message @"} {
		if strings.HasPrefix(out, hint) {
			return ""
		}
	}
	return out
}

// orcaSuggestion：Orca 终端里 claude 猜的下一句。Orca 的屏没有颜色，输入框里的字它单独给（draft），
// 淡色的提示也算在里面，和真打的字分不出来。分法：上次看到输入框空着以后没人往这个终端里输入过，
// 字就是 claude 自己放进去的提示；有人输入过就当是打的字，不提示。中间有一阵没在看（对话页关着、弹着框）的话，
// 那时看到的「空着」不作数，换成这一轮做完的时间。at 是抓屏之前的时间。
// 同一句只问一次「最后输入」：在终端里按 Tab 采纳了、一个字没改的，页面上接着当提示显示，反正是同一句
func (h *chatHub) orcaSuggestion(rm *room, a agentState, t *orcaTerm, draft string, at int64) string {
	draft = strings.TrimSpace(draft)
	rm.mu.Lock()
	if at-rm.orcaLookAt > orcaLookGap {
		rm.orcaEmptyAt = 0
	}
	rm.orcaLookAt = at
	if draft == "" {
		rm.orcaDraft, rm.orcaHint, rm.orcaEmptyAt = "", false, at
		rm.mu.Unlock()
		return ""
	}
	if draft == rm.orcaDraft {
		hint := rm.orcaHint
		rm.mu.Unlock()
		if !hint {
			return ""
		}
		return orcaDraftSuggestion(draft)
	}
	ref := rm.orcaEmptyAt
	rm.mu.Unlock()
	// 刚开始看、还没看到过空的输入框：用这一轮做完的时间（之后没人输入过就是提示）。还在做着就没有：多半是边等边打的字
	if ref == 0 && a.Status != "running" && a.Status != "waiting" {
		ref = a.Since
	}
	input, err := h.s.orca.lastInput(t)
	if err != nil {
		return "" // 问不到（老版本的 Orca）：和以前一样不提示，下次再问
	}
	hint := input <= ref
	rm.mu.Lock()
	rm.orcaDraft, rm.orcaHint = draft, hint
	rm.mu.Unlock()
	if !hint {
		return ""
	}
	return orcaDraftSuggestion(draft)
}

// 对话页开着时每 1.2 秒看一次（follow）：隔得比这久就是中间没在看
const orcaLookGap = 5000

// orcaDraftSuggestion：Orca 给的 draft 按行分开（输入框里折的行），接成一句
func orcaDraftSuggestion(draft string) string {
	var lines []string
	for _, l := range strings.Split(draft, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return joinSuggestion(lines[0], lines[1:])
}

// withoutDim：去掉淡色的字和所有控制序列。
// 光标是反白（SGR 7）的一个字：输入框空着时它压在淡色提示的第一个字上（❯ \e[7mP\e[0;2mress up to…），
// 那个字也是提示的一部分，不算打了的字。所以反白的字先攒着，后面紧跟淡色的就扔掉
func withoutDim(line string) string {
	var b strings.Builder
	dim, rev := false, false
	cursor := ""
	for line != "" {
		loc := ansiRe.FindStringIndex(line)
		text := line
		if loc != nil {
			text = line[:loc[0]]
		}
		if text != "" {
			switch {
			case dim:
				cursor = ""
			case rev:
				cursor += text
			default:
				b.WriteString(cursor + text)
				cursor = ""
			}
		}
		if loc == nil {
			break
		}
		if seq := line[loc[0]:loc[1]]; strings.HasSuffix(seq, "m") {
			ps := strings.Split(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b["), "m"), ";")
			for i := 0; i < len(ps); i++ {
				switch ps[i] {
				case "7":
					rev = true
				case "27":
					rev = false
				case "2":
					dim = true
				case "", "0":
					dim, rev = false, false
				case "22":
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
	return b.String() + cursor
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
	if t, ok := s.orca.term(name); ok {
		return s.orca.paste(t, text)
	}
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
	if t, ok := s.orca.term(name); ok {
		return s.orca.keys(t, keys...)
	}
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
func (h *chatHub) submit(name, text string) error { return h.submitWith(name, text, "Enter") }

// submitWith：打进去以后按 enter 这几个键交出去（回车；立即发送是 sendNowKeys）
func (h *chatHub) submitWith(name, text string, enter ...string) error {
	agent := h.agentOf(name)
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	if t, ok := h.s.orca.chat(name); ok {
		// Orca 的对话没有输入框，直接交给 Orca。它在忙就先扣着：页面上这条一直标「排队中」（queue.go 的 held）
		held, err := h.s.orca.chatSend(t, text)
		if held {
			rm.mu.Lock()
			for i := range rm.outbox {
				if rm.outbox[i].sent == 0 { // 正在发的就是最早那条还没发完的（发送一条一条来）
					rm.outbox[i].held = true
					break
				}
			}
			rm.mu.Unlock()
		}
		return err
	}
	// 上一条（尤其是 /effort 这类本地命令）还在处理时输入框会被清一次，这时打进去的字会丢：等输入框空了再打，
	// 等不到（有人在终端里打了一半）就接在后面
	var pane string
	for i := 0; ; i++ {
		styled, plain, err := h.s.captureStyled(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		pane = plain
		if !inputReadyFor(agent, pane) || promptTextFor(agent, styled) == "" || i >= 10 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !inputReadyFor(agent, pane) {
		return errDialog
	}
	if err := h.s.paste(name, text); err != nil {
		return err
	}
	// 粘贴完稍等一下再回车：TUI 处理完粘贴之前来的回车会被当成粘贴内容的一部分
	time.Sleep(submitPause(text))
	if err := h.s.keys(name, enter...); err != nil {
		return err
	}
	// 等它真的交出去了（输入框空了、或者弹了对话框）再放下一条进来。字一直还在输入框里就是回车没被收下
	// （被当成粘贴的一部分吞了）：再按一次；还不行就报出来，别当成发出去了
	for i := 0; i < 20; i++ {
		time.Sleep(200 * time.Millisecond)
		styled, plain, err := h.s.captureStyled(name)
		if err != nil || !inputReadyFor(agent, plain) || promptTextFor(agent, styled) == "" && !(checkOrcaDraft && h.s.draftHolds(name, text)) {
			return nil
		}
		if i == 9 || checkOrcaDraft && i == 3 {
			_ = h.s.keys(name, enter...)
		}
	}
	return errNotSent
}

// checkOrcaDraft：回车以后再看一眼 Orca 说的输入框（draft）里是不是还有刚打的字。Orca 的屏没有颜色，上面按颜色看的
// promptTextFor 一律是空的，回车被吞了也看不出来。Windows 的控制台不给程序报「这是粘贴」，codex 靠来得快不快猜，
// 紧跟着的回车常被当成粘贴里的换行（2026-12-23 实测），所以那边要看；别的系统上没有这回事，不多问这一次
var checkOrcaDraft = onWindows

// submitPause：打完字到按回车之间等多久。Windows 上长的要多等：字是一个个键送进去的
func submitPause(text string) time.Duration {
	if !onWindows {
		return 150 * time.Millisecond
	}
	return min(400*time.Millisecond+time.Duration(len(text)/20)*time.Millisecond, 2*time.Second)
}

// draftHolds：Orca 终端的输入框里还留着 text（刚打进去的）
func (s *Server) draftHolds(name, text string) bool {
	t, ok := s.orca.term(name)
	if !ok || t.Chat != "" {
		return false
	}
	_, draft, err := s.orca.screenDraft(t)
	return err == nil && draftIs(draft, text)
}

// draftIs：draft 里是不是 text：对上开头那一小段就算。长的 codex / claude 收成一个「[Pasted …]」
func draftIs(draft, text string) bool {
	squash := func(s string) string { return strings.Join(strings.Fields(s), "") }
	d, head := squash(draft), []rune(squash(text))
	if d == "" || len(head) == 0 {
		return false
	}
	return strings.HasPrefix(d, "[Pasted") || strings.HasPrefix(d, string(head[:min(len(head), 16)]))
}

// send：网页上发的一条。now = 立即发送（Ctrl+Enter）：Claude 在忙的话不等它做完手上这一步，
// 连同排着的一起马上送到（见 queue.go 开头）；闲着的时候和回车一样
func (h *chatHub) send(name, text string, attachments []string, now bool) error {
	ups, err := loadUploads(attachments)
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" && len(ups) == 0 {
		return errors.New("消息是空的")
	}
	// 先唤醒休眠对话再判定最终传输方式：升级前由 tmux 托管的旧休眠 agy/opencode（Scanned=true）唤醒后已切为原生 ACP
	if err := h.s.wake(name); err != nil {
		return err
	}
	if h.s.isACPChat(name) {
		return h.sendACP(name, text, attachments, false)
	}
	if h.s.isNativeStreamChat(name) {
		return h.sendNativeStream(name, text, attachments, false)
	}
	if len(ups) > 0 {
		text = withAttachments(text, ups)
	}
	if now && h.agentOf(name) == agentClaude {
		return h.submitWith(name, text, sendNowKeys...)
	}
	return h.submit(name, text)
}

// TUI 里的「立即发送」（chat:sendNow）默认绑在 ctrl+enter 和 ctrl+x ctrl+s 上。tmux 没开 extended-keys 时
// Ctrl+Enter 和回车分不出来，按后面那个。输入框里有字就是先把它排进队再立即发送；闲着的时候和回车一样，空着就什么都不做
var sendNowKeys = []string{"C-x", "C-s"}

// 排着队、这一轮还在跑的时候，排着的那几条下面有一行「ctrl+enter to send now」（按键随绑定变）
var sendNowHintRe = regexp.MustCompile(`(?m)^\s+\S.* to send now\s*$`)

// sendNow：输入框空着按 Ctrl+Enter —— 排着的现在就送到，不等 Claude 做完手上这一步
func (h *chatHub) sendNow(name string) error {
	if h.agentOf(name) != agentClaude {
		return nil
	}
	if _, ok := h.s.orca.chat(name); ok {
		return errors.New("Orca 里的对话没有「立即发送」：排着的会在这一轮做完后发出去")
	}
	if h.s.isNativeStreamChat(name) {
		return errors.New("原生流对话没有「立即发送」：排着的会在这一轮做完后自动发出去")
	}
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	styled, plain, err := h.s.captureStyled(name)
	if err != nil {
		return errors.New("tmux 会话不在了")
	}
	if !inputReady(plain) {
		return errDialog
	}
	// 终端的输入框里有人打了一半：按下去会把那半句也排进队一起发出去
	if promptText(styled) != "" {
		return errors.New("终端的输入框里有字（有人在终端里打了一半），立即发送会把它一起发出去。先到终端里处理一下")
	}
	return h.s.keys(name, sendNowKeys...)
}

var errRestoredStuck = errors.New("打断以后终端输入框里退回了刚才那条消息，没清掉：下一条会接在它后面发出去。先到终端里把输入框清空")

// TUI 里两下 Esc 隔得比这短就算连按（量出来不到一秒）
const escPair = time.Second

// interrupt：按 Esc。和 TUI 一样分两种（claude 2.1.300 抓的）：
//   - 有排着的消息：这一轮打断，排着的马上一起当成新的一轮发出去，Claude 接着干活（不退回输入框）。
//     点中断之前网页上已经发了、还在往终端里打的（「发送中」）也算排着的：在 TUI 里那是先回车后按的 Esc，
//     所以先等它们打进去，别让 Esc 插到前面去
//   - 没有排着的：刚发出去、claude 还没开始回复就打断的话，TUI 会把那条消息从对话里拿掉、退回输入框让你改了再发
//     （会话文件里那条还在，下一条发出去才看得出分了叉，见 rewind.go 的 forks）。终端里的输入框网页上看不见：
//     它留在那儿，下一条（比如 /clear）粘贴进去就接在它后面，一回车两条拼成一条发出去了。所以按之前看一眼输入框，
//     按完从空的变成有字的，就是退回来的，清掉（按之前就有字的是有人在终端里打的，不动），再照 TUI 的样子
//     把那条从页面上的对话里拿掉，返回给点中断的页面放进它的输入框
//
// 和 submit 用同一把锁：不能在别的消息粘贴和回车之间按，下一条也得等清完了再打
func (h *chatHub) interrupt(name string) (*rewound, error) {
	if h.s.isACPChat(name) {
		return nil, h.interruptACP(name)
	}
	if h.s.isNativeStreamChat(name) {
		return nil, h.interruptNativeStream(name)
	}
	rm := h.room(name)
	if t, ok := h.s.orca.chat(name); ok {
		// Orca 的停止按钮：这一轮停下，发出去的那句留在对话里。状态等 claude 自己记的变过来（扫的时候跟上）
		return nil, h.s.orca.chatCancel(t)
	}
	codex := scannedAgent(h.agentOf(name))
	if !codex {
		h.waitTyped(rm, typedWait)
	}
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	if codex {
		// opencode 2.5.1 需要 5 秒内连按两次 Escape 才真正中断后台常驻服务
		if h.agentOf(name) == agentOpencode {
			if err := h.s.interruptOpencode(name); err != nil {
				return nil, err
			}
			h.s.status.update(name, false, func(a *agentState) {
				if a.Status == "running" {
					a.Status, a.Activity = "idle", ""
				}
			})
			return nil, nil
		}
		// codex / agy / omp 按一下 Esc 就停，发出去的那句留在对话里，不会退回输入框。闲着的时候不按：
		// codex 那边 Esc 是「再按一下改上一条消息」，这一轮刚好自己做完的话别误进去
		if a, _ := h.s.status.get(name); a.Status != "running" && a.Status != "waiting" {
			return nil, nil
		}
		if err := h.esc(rm, name); err != nil {
			return nil, err
		}
		h.s.status.update(name, false, func(a *agentState) {
			if a.Status == "running" {
				a.Status, a.Activity = "idle", ""
			}
		})
		return nil, nil
	}
	// 连着点了两次中断：两下 Esc 挨得太近，TUI 当成连按，输入框空着就打开回退列表（下一条就发不进去了）。隔开再按
	if d := time.Until(rm.lastEsc.Add(escPair)); d > 0 {
		time.Sleep(d)
	}
	styled, plain, err := h.s.captureStyled(name)
	if err != nil {
		return nil, errors.New("tmux 会话不在了")
	}
	empty := inputReady(plain) && promptText(styled) == ""
	rm.mu.Lock()
	queued := rm.queuedLocked() || sendNowHintRe.MatchString(plain)
	rm.mu.Unlock()
	if err := h.esc(rm, name); err != nil {
		return nil, err
	}
	if queued {
		// 排着的马上发出去了，Claude 没停：状态别改成空闲（新的一轮有 UserPromptSubmit hook）
		return nil, nil
	}
	// Esc 打断不触发任何 hook，自己把状态改掉
	h.s.status.update(name, false, func(a *agentState) {
		if a.Status == "running" {
			a.Status, a.Activity = "idle", ""
		}
	})
	if !empty {
		return nil, nil
	}
	cleared, err := h.clearRestored(rm, name)
	if !cleared {
		return nil, err
	}
	if r := h.withdrawLast(rm, name); r != nil {
		return r, nil
	}
	rm.mu.Lock()
	rm.broadcastLocked(map[string]string{"type": "notice", "message": "Claude 还没开始回复就打断了，那条消息撤回了，不会接到下一条前面（要重发按 ↑ 翻出来）"})
	rm.mu.Unlock()
	return nil, nil
}

// withdrawLast：刚发出去就打断、TUI 把它退回了输入框的那条（最后一句人发的话，后面还没有回复）从对话里拿掉，
// 页面重新拿快照。那条一般早就写进会话文件了，没读到的话等一小会儿；后面已经有回复的不是它，不动
func (h *chatHub) withdrawLast(rm *room, name string) *rewound {
	a, ok := h.s.status.chat(name)
	if !ok {
		return nil
	}
	for try := 0; try < 10; try++ {
		if try > 0 {
			time.Sleep(100 * time.Millisecond)
		}
		rm.mu.Lock()
		h.catchUpLocked(rm, a)
		for i := len(rm.entries) - 1; i >= 0; i-- {
			e := rm.entries[i]
			if text, _, ok := promptLine(e); ok && !e.Mid {
				k := rm.base + i
				rm.cutLocked(k)
				rm.broadcastLocked(h.snapshotLocked(rm, a))
				rm.mu.Unlock()
				return &rewound{Index: k, Text: text, Interrupted: true}
			}
			if e.Role == "assistant" {
				break
			}
		}
		rm.mu.Unlock()
	}
	return nil
}

func (h *chatHub) esc(rm *room, name string) error {
	rm.lastEsc = time.Now()
	return h.s.keys(name, "Escape")
}

// clearRestored：等一会儿看 TUI 有没有把消息退回输入框（几百毫秒内的事），退回来了就清空。
// 清空靠 TUI 的「有字时连按两下 Esc」；输入框空着时连按两下是打开回退列表，所以一下一下按，按一下看一眼，空了就停
func (h *chatHub) clearRestored(rm *room, name string) (bool, error) {
	look := func() (ready, empty bool) {
		styled, plain, err := h.s.captureStyled(name)
		if err != nil || !inputReady(plain) {
			return false, false
		}
		return true, promptText(styled) == ""
	}
	restored := false
	for i := 0; i < 15 && !restored; i++ {
		time.Sleep(100 * time.Millisecond)
		ready, empty := look()
		restored = ready && !empty
	}
	if !restored {
		return false, nil
	}
	for i := 0; i < 3; i++ {
		if err := h.esc(rm, name); err != nil {
			return false, err
		}
		// 每按一下只看一小会儿，下一下得赶在 escPair 之内才算连按
		for j := 0; j < 2; j++ {
			time.Sleep(150 * time.Millisecond)
			ready, empty := look()
			if !ready {
				return false, errRestoredStuck
			}
			if empty {
				return true, nil
			}
		}
	}
	return false, errRestoredStuck
}

func (h *chatHub) setModel(name, model string) error {
	if model == "" || !modelRe.MatchString(model) {
		return errors.New("模型名不合法")
	}
	if err := h.s.wake(name); err != nil {
		return err
	}
	if h.s.isACPChat(name) {
		return h.setACPModel(name, model, "")
	}
	if h.s.isNativeStreamChat(name) {
		return h.setNativeStreamModel(name, model)
	}
	if h.agentOf(name) == agentCodex {
		return h.setCodexModel(name, model, "")
	}
	if h.agentOf(name) == agentAgy {
		if t, ok := h.s.orca.chat(name); ok {
			return h.setOrcaAgyModel(name, t, model, "")
		}
		return h.setAgyModel(name, model, "")
	}
	if h.agentOf(name) == agentOmp {
		return h.setOmpModel(name, model, "")
	}
	if h.agentOf(name) == agentOpencode {
		return h.setOpencodeModel(name, model, "")
	}
	if t, ok := h.s.orca.chat(name); ok {
		// Orca 认全名和 opus 这类别名，不认 default、不带 [1m]（它的 Opus 5.5 本来就是 100 万上下文）：别名在目录里查成全名
		id := model
		if a, ok := h.s.status.get(name); ok && a.Cwd != "" && !strings.HasPrefix(id, "claude-") {
			if r, _ := catalogModel(h.s.cachedCatalog(h.s.catalogDir(a.Cwd)), id); r != "" {
				id = r
			}
		}
		if err := h.s.orca.chatSet(t, "model", strings.TrimSuffix(id, "[1m]")); err != nil {
			return err
		}
		h.s.status.update(name, false, func(a *agentState) { a.Model, a.ModelAt = model, time.Now().UnixMilli() })
		return nil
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
	agent := h.agentOf(name)
	if !validEffort(agent, effort) {
		return fmt.Errorf("不认识的 effort %q", effort)
	}
	if err := h.s.wake(name); err != nil {
		return err
	}
	if h.s.isACPChat(name) {
		return h.setACPModel(name, "", effort)
	}
	if h.s.isNativeStreamChat(name) {
		return h.setNativeStreamEffort(name, effort)
	}
	if agent == agentCodex {
		return h.setCodexModel(name, "", effort)
	}
	if agent == agentAgy {
		if t, ok := h.s.orca.chat(name); ok {
			return h.setOrcaAgyModel(name, t, "", effort)
		}
		return h.setAgyModel(name, "", effort)
	}
	if agent == agentOmp {
		return h.setOmpModel(name, "", effort)
	}
	if agent == agentOpencode {
		return h.setOpencodeModel(name, "", effort)
	}
	if t, ok := h.s.orca.chat(name); ok {
		if err := h.s.orca.chatSet(t, "effort", effort); err != nil {
			return err
		}
		h.s.status.update(name, false, func(a *agentState) { a.Effort, a.EffortAt = effort, time.Now().UnixMilli() })
		return nil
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

// setUltracode：开 / 关 ultracode（每件事都编排成 workflow 去做）。它不是 effort 的一档，和 effort 各管各的，
// 换 effort、换模型都不动它；只管这个会话，TUI 不会把它存成以后的默认值，所以不用像 /effort 那样改回去。
// 时间在打命令之前记：TUI 不肯开（模型不支持、没开 workflows）会在会话文件里回一句，比这里记的新，页面上以它为准
func (h *chatHub) setUltracode(name string, on bool) error {
	if h.agentOf(name) != agentClaude {
		return errors.New("只有 claude 有 ultracode")
	}
	if _, ok := h.s.orca.chat(name); ok {
		return errors.New("Orca 里的对话在这里开不了 ultracode，到 Orca 里切")
	}
	if err := h.s.wake(name); err != nil {
		return err
	}
	if h.s.isNativeStreamChat(name) {
		return h.setNativeStreamUltracode(name, on)
	}
	at, arg := time.Now().UnixMilli(), "off"
	if on {
		arg = "on"
	}
	if err := h.submit(name, "/effort ultracode "+arg); err != nil {
		return err
	}
	if err := h.confirmSwitch(name); err != nil {
		return err
	}
	h.s.status.update(name, false, func(a *agentState) { a.Ultracode, a.UltracodeAt = arg, at })
	return nil
}

// setOrcaAgyModel：Orca 里的 agy 对话换模型 / effort（空的那项不变）。Orca 的模型是去掉 effort 的那截
// （gemini-4-neon，和 agy 模型表里的 Slug 一样），effort 是另一项
func (h *chatHub) setOrcaAgyModel(name string, t *orcaTerm, model, effort string) error {
	if model != "" {
		id := model
		if m, _, ok := h.s.agyResolve(model); ok {
			id = m.Slug // default、状态栏上的名字：查成具体的
		}
		if err := h.s.orca.chatSet(t, "model", id); err != nil {
			return err
		}
		h.s.status.update(name, false, func(a *agentState) { a.Model, a.ModelAt = id, time.Now().UnixMilli() })
	}
	if effort != "" {
		if err := h.s.orca.chatSet(t, "effort", effort); err != nil {
			return err
		}
		// 扫到的 agy 设置按 ModelAt 比新旧（statusStore.scanned）：只换 effort 也得记，不然 Orca 那边还没重问时会被旧的盖回去
		now := time.Now().UnixMilli()
		h.s.status.update(name, false, func(a *agentState) { a.Effort, a.EffortAt, a.ModelAt = effort, now, now })
	}
	return nil
}

// confirmSwitch：对话里已经有缓存时，TUI 换模型 / effort 会先问一句，替你选是（见 switch_confirm.go）。
// claude 正忙时命令排在后面，框要等它忙完才弹：这里看到的还是输入框，先回去，后台的轮询看到了照样替你选
func (h *chatHub) confirmSwitch(name string) error {
	for i := 0; i < 12; i++ {
		pane, err := h.s.capturePane(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		if inputReady(pane) {
			return nil
		}
		if d, ok := h.s.dialogOf(name, pane); ok {
			h.acceptSwitch(name, d)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return errDialog
}

// setMode：按 Shift+Tab 直到状态栏上是要的那个模式（转一圈最多五六下）
func (h *chatHub) setMode(name, mode string) error {
	if err := h.s.wake(name); err != nil {
		return err
	}
	if h.s.isACPChat(name) {
		return h.setACPMode(name, mode)
	}
	if h.s.isNativeStreamChat(name) {
		return h.setNativeStreamMode(name, mode)
	}
	if h.agentOf(name) == agentCodex {
		return h.setCodexMode(name, mode)
	}
	if h.agentOf(name) == agentAgy {
		if t, ok := h.s.orca.chat(name); ok {
			if !validAgyMode(mode) {
				return fmt.Errorf("不认识的权限模式 %q", mode)
			}
			if err := h.s.orca.chatMode(t, mode); err != nil {
				return err
			}
			h.s.status.update(name, false, func(a *agentState) { a.Mode, a.ModelAt = mode, time.Now().UnixMilli() })
			return nil
		}
		return h.setAgyMode(name, mode)
	}
	if h.agentOf(name) == agentOmp {
		return h.setOmpMode(name, mode)
	}
	if h.agentOf(name) == agentOpencode {
		return h.setOpencodeMode(name, mode)
	}
	if !validMode(agentClaude, mode) {
		return fmt.Errorf("不认识的权限模式 %q", mode)
	}
	if t, ok := h.s.orca.chat(name); ok {
		if err := h.s.orca.chatMode(t, mode); err != nil {
			return err
		}
		h.s.status.update(name, false, func(a *agentState) { a.Mode = mode })
		return nil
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
	Agent          string   `json:"agent"` // claude（不写就是它）/ codex
	Project        string   `json:"project"`
	SessionID      string   `json:"sessionId"` // 续这个会话
	PermissionMode string   `json:"permissionMode"`
	Model          string   `json:"model"`
	Effort         string   `json:"effort"`
	Ultracode      bool     `json:"ultracode"` // 只有 claude 有
	Prompt         string   `json:"prompt"`
	Attachments    []string `json:"attachments"`

	name    string // 用这个 tmux 会话名（开机续对话还用原来的，见 boot_restore.go）；空 = 按 chatNameFor 起
	workDir string // 仅内部使用（如工作流逃生舱在指定 worktree 接回终端），不暴露给 HTTP Body
}

func (o *ChatStart) validate() error {
	o.Agent = normAgent(o.Agent)
	if !chatAgent(o.Agent) {
		return fmt.Errorf("%s 没有网页对话，到终端里用", agentName(o.Agent))
	}
	if o.PermissionMode == "" {
		o.PermissionMode = defaultMode(o.Agent)
	}
	if !validMode(o.Agent, o.PermissionMode) {
		return fmt.Errorf("不认识的权限模式 %q", o.PermissionMode)
	}
	if !modelRe.MatchString(o.Model) {
		return errors.New("模型名不合法")
	}
	if o.Effort != "" && !validEffort(o.Agent, o.Effort) {
		return fmt.Errorf("不认识的 effort %q", o.Effort)
	}
	if o.Ultracode && o.Agent != agentClaude {
		return fmt.Errorf("%s 没有 ultracode", agentName(o.Agent))
	}
	if o.SessionID != "" && !sessionIDRe.MatchString(o.SessionID) {
		return errors.New("会话 ID 不合法")
	}
	return nil
}

// chatName：和前端「终端里继续」拼的一样（lib/route.ts 的 termName）：cc-<目录名>-<会话 ID 前 8 位>
func chatName(projectPath, sessionID string) string {
	return chatNameFor(agentClaude, projectPath, sessionID)
}

// chatNameFor：codex 的是 cx-<目录名>-<8 位>。它的新会话没法预先定 ID（要到说了第一句话才有），那 8 位是随机的
func chatNameFor(agent, projectPath, id string) string {
	base := strings.TrimLeft(filepath.Base(projectPath), ".")
	base = strings.NewReplacer(".", "-", ":", "-").Replace(base)
	name := "cc"
	switch agent {
	case agentCodex:
		name = "cx"
	case agentAgy:
		name = "ag"
	case agentOmp:
		name = "om"
	case agentOpencode:
		name = "oc"
	case agentDsh:
		name = "ds"
	}
	if base != "" && base != string(filepath.Separator) {
		name += "-" + base
	}
	return name + "-" + sessionNameToken(id)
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
	// ultracode 没有单独的命令行参数（--effort ultracode 会顶掉选的 effort），和 hooks 放在同一份 --settings 里
	var extra map[string]any
	if o.Ultracode {
		extra = map[string]any{"ultracode": true}
	}
	parts = append(parts, s.claudeTail(name, resume, newID, extra)...)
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
		case bypassPrompt(pane) != bypassNone:
			// 网页上选的就是 bypassPermissions：那个警告框替你选「Yes, I accept」（见 bypass_confirm.go）
			switch bypassPrompt(pane) {
			case bypassOnYes:
				_ = s.keys(name, "Enter")
			case bypassOnNo:
				_ = s.keys(name, "Down")
			}
			time.Sleep(400 * time.Millisecond)
			continue
		case s.chats != nil && addDirPrompt(pane, addDirDirs()) != addDirNone:
			// 接着问要不要加上传目录（--add-dir）：也替你选是。后台巡检那一路正在按的话这里先不动，等它按完
			s.chats.acceptAddDir(name)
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
	if o.workDir != "" && isDir(o.workDir) && underDir(s.cfg.Root, o.workDir) {
		dir = o.workDir
	}
	resume, newID, resumeTitle := "", "", ""
	if o.SessionID != "" {
		info, ok := s.findSession(path, o.Agent, o.SessionID)
		if !ok && acpChatAgent(o.Agent) && s.acpSessionOnDisk(o.Agent, o.SessionID) {
			// 已落盘但尚未产出用户消息的空 ACP 会话允许按 SID 原地恢复
			info, ok = SessionInfo{ID: o.SessionID, Agent: o.Agent, Cwd: dir}, true
		}
		if !ok && nativeStreamAgent(o.Agent) {
			if resolved, found := s.resolveNativeSession(path, o.Agent, o.SessionID); found {
				info, ok = resolved, true
			}
		}
		if !ok {
			return ChatInfo{}, errors.New("没有这个会话")
		}
		resumeTitle = info.Title
		// 正在某个 tmux 里跑：直接在那儿接着说。休眠着的（会话记录页上点了「继续对话」）先接上；
		// 正要按原样再起的就是它自己（开机续上、休眠了接上，o.name 是它），往下走
		if name := s.runningTmux(o.Agent, o.SessionID); name != "" && name != o.name {
			if a, ok := s.status.chat(name); ok && normAgent(a.Agent) == o.Agent && a.SessionID == o.SessionID {
				if o.name != "" {
					// 正在持 waking.lock(o.name) 原地恢复 o.name：绝不递归 wake(name) 避免同 SID 异名双休眠条目 A↔B 互锁死锁；
					// 若异名条目正在活跃运行则显式报错，若同样处于休眠则忽略该重复条目继续原地恢复 o.name
					if a.Asleep == 0 {
						return ChatInfo{}, fmt.Errorf("会话 %s 已在 %s 中运行", o.SessionID, name)
					}
				} else {
					if a.Asleep > 0 {
						if err := s.wake(name); err != nil {
							return s.chatInfoOf(name), err
						}
					}
					return s.chatAfterStart(name, o)
				}
			} else if a, ok := s.status.get(name); !ok || (normAgent(a.Agent) == o.Agent && (a.SessionID == "" || a.SessionID == o.SessionID)) {
				return ChatInfo{}, fmt.Errorf("这个会话正在终端里跑（tmux %s，没挂 hooks），到终端里接着用", name)
			}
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
	name := chatNameFor(o.Agent, path, sid)
	if o.name != "" {
		name = o.name
	}
	if s.tmuxHas(name) {
		return ChatInfo{}, fmt.Errorf("tmux 会话 %s 已经在了", name)
	}
	now := time.Now().UnixMilli()
	if nativeStreamAgent(o.Agent) {
		return s.startNativeStreamChat(name, dir, resume, newID, resumeTitle, o)
	}
	if acpChatAgent(o.Agent) {
		return s.startACPChat(name, dir, resume, resumeTitle, o)
	}
	if o.Agent == agentOmp {
		if _, err := exec.LookPath(s.agentBin(agentOmp)); err != nil {
			return ChatInfo{}, errors.New("这台机器上没装 omp")
		}
		if err := s.createSession(name, dir, s.ompChatCommand(resume, newID, o), 120, 40); err != nil {
			return ChatInfo{}, errors.New("建会话失败: " + err.Error())
		}
		_, pid := paneAgent(s.panePid(name))
		s.status.update(name, true, func(a *agentState) {
			*a = agentState{Agent: agentOmp, Scanned: true, Pid: pid, SessionID: sid, Cwd: dir, Status: "idle",
				Model: o.Model, Effort: o.Effort, Mode: o.PermissionMode, Since: now, ModelAt: now, EffortAt: now}
			if a.Model == "default" {
				a.Model = ""
			}
			a.Title = resumeTitle
		})
		if err := s.waitOmpReady(name, 45*time.Second); err != nil {
			return s.chatInfoOf(name), err
		}
		return s.chatAfterStart(name, o)
	}
	s.shareNewBinding() // reclaude 在终端里换了新绑定：先接到共用数据上，不然起来的 claude 没有原来的设置（见 reclaude_share.go）
	if err := s.createSession(name, dir, s.chatCommand(name, resume, newID, o), 120, 40); err != nil {
		return ChatInfo{}, errors.New("建会话失败: " + err.Error())
	}
	s.status.update(name, true, func(a *agentState) {
		*a = agentState{Agent: agentClaude, SessionID: sid, Cwd: dir, Status: "idle", Model: o.Model, Effort: o.Effort,
			Mode: o.PermissionMode, Since: now, ModelAt: now, EffortAt: now, Ultracode: "off", UltracodeAt: now}
		// 续的会话里以前开过 ultracode 也不算：新起的进程只看这回带没带
		if o.Ultracode {
			a.Ultracode = "on"
		}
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
		err = s.chats.send(name, o.Prompt, o.Attachments, false)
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

// chats：tmux 里正跑着的、rcweb 知道会话的 claude / codex，加上休眠着的（见 chat_sleep.go）
func (s *Server) chatList() []ChatInfo {
	out := []ChatInfo{}
	list := s.tmuxSessions()
	for _, t := range append(list, s.sleepingSessions(list)...) {
		if t.Status == "" || !chatAgent(t.Agent) {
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

// DELETE /api/chats/{id}[?archive=1|delete=1]：结束对话 = 关掉这个 tmux 会话（会话记录还在，之后能续）。
// 带 archive=1 是归档：再把会话记录标成已归档，和会话列表里的「归档」一样，项目的「已归档」里找得到、能取消；
// 带 delete=1 是删除：再把会话记录挪进回收站，和会话列表里的「删除」一样（见 state.go）
func (s *Server) handleCloseChat(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("id")
	if !validTmuxName(name) {
		writeErr(w, http.StatusNotFound, "没有这个对话")
		return
	}
	// 与 wake 串行持锁，防止休眠唤醒（session/resume）与关闭/删除并发复活已结束会话
	unlock := s.waking.lock(name)
	defer unlock()
	a, ok := s.status.chat(name)
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个对话")
		return
	}
	pid := a.Pid
	if a.Asleep > 0 {
		// 休眠着的（见 chat_sleep.go）：进程早就没了，把那条状态去掉就是结束了
		s.status.dropAsleep(name)
	} else {
		if pid == 0 {
			pid = s.panePid(name) // rcweb 起的：窗格里直接就是 claude
		}
		if normAgent(a.Agent) == agentAgy && a.Transcript == "" {
			a.Transcript = s.transcriptPath(a)
		}
		if normAgent(a.Agent) == agentOmp && a.Transcript == "" {
			a.Transcript = s.transcriptPath(a)
		}
		if normAgent(a.Agent) == agentDsh && a.Transcript == "" {
			a.Transcript = s.transcriptPath(a)
		}
		if normAgent(a.Agent) == agentOpencode {
			if a.Transcript == "" {
				a.Transcript = s.transcriptPath(a)
			}
			// 仅 tmux TUI 会话需要连按两次 Escape 打断后台 service；ACP 对话在 killSession 中直接 cancel + close
			if !s.acp.has(name) {
				if err := s.interruptOpencode(name); err != nil {
					writeErr(w, http.StatusConflict, "无法中断正在运行的 OpenCode 后台轮次，已取消关闭: "+err.Error())
					return
				}
			}
		}
		if normAgent(a.Agent) == agentCodex {
			if a.Transcript == "" {
				a.Transcript = s.transcriptPath(a) // 会话没了以后就按 ID 找不到是哪个窗格的了，先记下
			}
			// 仅 tmux TUI 会话需要先按 Escape 打断；原生 app-server 对话在 killSession 中直接 turn/interrupt + 关闭连接
			if !s.native.has(name) && (a.Status == "running" || a.Status == "waiting") {
				_ = s.keys(name, "Escape")
				time.Sleep(500 * time.Millisecond)
			}
		}
		if err := s.killSession(name); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.open.forget(name)
	s.tmuxSessions() // 顺手把状态清掉
	resp := map[string]any{"ok": true}
	switch q := r.URL.Query(); {
	case q.Get("delete") == "1":
		dest, err := s.trashChat(a, pid)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "对话已经结束，但会话记录没删掉: "+err.Error())
			return
		}
		resp["trash"] = dest
	case q.Get("archive") == "1" && a.SessionID != "":
		// 还没说过话的没有会话记录，结束就够了
		if err := s.archive.set(a.SessionID, true); err != nil {
			writeErr(w, http.StatusInternalServerError, "对话已经结束，但没归档上: "+err.Error())
			return
		}
		// 页面上「撤销」要用：按项目 + 会话取消归档
		resp["archived"] = map[string]string{"project": s.projectOf(a.Cwd), "agent": normAgent(a.Agent), "id": a.SessionID}
	}
	writeJSON(w, resp)
}

func (s *Server) panePid(name string) int {
	if t, ok := s.orca.term(name); ok {
		return t.pid
	}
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
	if normAgent(a.Agent) == agentAgy {
		// agy 退出时会把 -wal 并回主库：等它真退了再挪
		if a.SessionID == "" || path == "" || !underDir(s.agyConvDir(), path) {
			return "", nil
		}
		for i := 0; i < 30 && pid > 0 && procAlive(pid); i++ {
			time.Sleep(100 * time.Millisecond)
		}
		if _, err := os.Stat(path); err != nil {
			return "", nil
		}
		dest, err := s.trashSession(s.projectOf(a.Cwd), SessionInfo{ID: a.SessionID, Agent: agentAgy, Title: s.title(a), path: path})
		if err == nil {
			_ = s.archive.set(a.SessionID, false)
		}
		return dest, err
	}
	if normAgent(a.Agent) == agentCodex {
		// codex 的会话文件是它的常驻服务写的，TUI 退了就不会再动
		if a.SessionID == "" || path == "" || !underDir(s.codexSessionsDir(), path) {
			return "", nil
		}
		if _, err := os.Stat(path); err != nil {
			return "", nil
		}
		dest, err := s.trashSession(s.projectOf(a.Cwd), SessionInfo{ID: a.SessionID, Agent: agentCodex, Title: s.title(a), path: path})
		if err == nil {
			_ = s.archive.set(a.SessionID, false)
		}
		return dest, err
	}
	if normAgent(a.Agent) == agentOmp {
		if a.SessionID == "" || path == "" || !underDir(s.ompSessionsDir(), path) {
			return "", nil
		}
		for i := 0; i < 30 && pid > 0 && procAlive(pid); i++ {
			time.Sleep(100 * time.Millisecond)
		}
		if _, err := os.Stat(path); err != nil {
			return "", nil
		}
		dest, err := s.trashSession(s.projectOf(a.Cwd), SessionInfo{ID: a.SessionID, Agent: agentOmp, Title: s.title(a), path: path})
		if err == nil {
			_ = s.archive.set(a.SessionID, false)
		}
		return dest, err
	}
	if normAgent(a.Agent) == agentOpencode {
		if a.SessionID == "" {
			return "", nil
		}
		for i := 0; i < 30 && pid > 0 && procAlive(pid); i++ {
			time.Sleep(100 * time.Millisecond)
		}
		dest, err := s.trashSession(s.projectOf(a.Cwd), SessionInfo{ID: a.SessionID, Agent: agentOpencode, Title: s.title(a), path: path})
		if err == nil {
			_ = s.archive.set(a.SessionID, false)
		}
		return dest, err
	}
	if normAgent(a.Agent) == agentDsh {
		if a.SessionID == "" || path == "" || !underDir(s.dshSessionsDir(), path) {
			return "", nil
		}
		if _, err := os.Stat(path); err != nil {
			return "", nil
		}
		dest, err := s.trashSession(s.projectOf(a.Cwd), SessionInfo{ID: a.SessionID, Agent: agentDsh, Title: s.title(a), path: path})
		if err == nil {
			_ = s.archive.set(a.SessionID, false)
		}
		return dest, err
	}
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
	// 这个连接的打字操作排成一队，由一个 goroutine 挨个做。中断插队（只等正在打的那一条打完，见 interrupt）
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
			On          bool     `json:"on"` // set_ultracode：开还是关
			Visible     bool     `json:"visible"`
			Option      int      `json:"option"`
			Index       int      `json:"index"`
			Now         bool     `json:"now"` // send：立即发送（Ctrl+Enter）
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
			text, files, now := msg.Text, msg.Attachments, msg.Now
			if !queue(func() error {
				err := s.chats.send(name, text, files, now)
				s.chats.outboxSent(name, id, err)
				return err
			}) {
				s.chats.outboxSent(name, id, errors.New("没排上"))
			}
		case "send_now": // 排着的现在就送到（输入框空着按 Ctrl+Enter、排队气泡下面的「立即发送」）
			queue(func() error { return s.chats.sendNow(name) })
		case "permission":
			fail(s.chats.respond(name, msg.PermissionAnswer))
		case "dialog": // 终端里弹着的选择列表：在网页上选了第几项（见 tui_dialog.go）
			id, n := msg.ID, msg.Option
			queue(func() error {
				r, err := s.chats.chooseDialog(name, id, n)
				if r != nil { // 回退了：那条消息交给这个页面的输入框
					b, _ := json.Marshal(map[string]any{"type": "rewound", "index": r.Index, "text": r.Text})
					_ = write(b)
				}
				return err
			})
		case "rewind": // 第 index 条消息下面点了「回退」（见 rewind.go）
			index := msg.Index
			queue(func() error { return s.chats.rewindOpen(name, index) })
		case "rewind_cancel":
			queue(func() error { return s.chats.rewindCancel(name) })
		case "hold": // 先别自动同意（终端对话框或者权限卡片）
			s.chats.hold(name, msg.ID)
		case "retry_now": // 连接断了、正等着自动重试（见 auto_retry.go）：不等了
			queue(func() error { s.chats.retryNow(name); return nil })
		case "retry_cancel": // 不用替我试了
			s.chats.retryCancel(name)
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
		case "ping":
			// 页面自检连接（回到页面、隔一阵子问一声，见 ui/src/hooks/use-chat.ts）：连接悄悄断了（电脑睡过、换了网络、
			// 代理掐了）页面自己看不出来，什么都不推、也不报断，只有刷新才好。不排队：前面在打字也马上回
			_ = write([]byte(`{"type":"pong"}`))
		case "interrupt":
			go func() {
				r, err := s.chats.interrupt(name)
				if r != nil { // 还没回复就打断了：那条消息交给这个页面的输入框
					b, _ := json.Marshal(map[string]any{"type": "rewound", "index": r.Index, "text": r.Text, "interrupted": true})
					_ = write(b)
				}
				fail(err)
			}()
		case "set_model":
			queue(func() error { return s.chats.setModel(name, msg.Model) })
		case "set_mode":
			queue(func() error { return s.chats.setMode(name, msg.Mode) })
		case "set_effort":
			queue(func() error { return s.chats.setEffort(name, msg.Effort) })
		case "set_ultracode":
			on := msg.On
			queue(func() error { return s.chats.setUltracode(name, on) })
		}
	}
}
