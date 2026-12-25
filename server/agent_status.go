package main

import (
	"cmp"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 终端里 claude 的运行状态。rcweb 在 tmux 里起 claude 时用 --settings 注入一组 hooks（见 hooks.go），
// 每个事件 POST 到 /api/hook，这里按事件改状态、决定发不发通知（notify.go）。
//
// 按 tmux 会话名记：一个 tmux 会话里跑一个 claude。同时记下 claude 的会话 ID，会话列表据此标出哪条正在跑。
// 落盘到 $RCWEB_STATE_DIR/agent-status.json：rcweb 重启了，tmux 里的 claude 还在跑，状态接着用。
// 不是 rcweb 起的 claude（Mac 上 scc 接的 cc-<目录名>、手动在 tmux 里开的）没注入 hooks，状态靠扫（见 tmux_scan.go）。
//
//	running  在干活（发了话、在跑工具）
//	waiting  等你：批准工具、回答提问、审批计划
//	done     这一轮做完了，还没人看过；有人打开终端看了就变 idle
//	background  这一轮完了，但后台命令 / 子代理还在跑（跑完 claude 会接着处理）。不发「做完了」的通知，
//	            等后台的都完了、claude 接着处理完那一轮（又一次 Stop）才算做完
//	idle     闲着
//	error    这一轮因为 API 出错停了

type agentState struct {
	Agent     string `json:"agent"`
	SessionID string `json:"sessionId,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Status    string `json:"status"`
	Detail    string `json:"detail,omitempty"`   // 在等什么 / 最后一句回复 / 出错原因
	Title     string `json:"title,omitempty"`    // 这个会话的第一句话
	Name      string `json:"name,omitempty"`     // claude 自己给它起的名称（终端的标题，见 titles.go）；显示时比 Title 优先
	Pending   string `json:"pending,omitempty"`  // 正在等批准的工具
	Since     int64  `json:"since"`              // 进入当前状态的时间（毫秒）
	Seen      int64  `json:"seen,omitempty"`     // 最后一次有页面开着它（对话页、终端页）的时间：算「多久没用了」（见 chat_archive.go）
	Activity  string `json:"activity,omitempty"` // running 时在干嘛：thinking / tool:<工具名>

	// 网页对话用（见 chat.go）
	Transcript string `json:"transcript,omitempty"` // 会话文件（hook 给的 transcript_path）
	Model      string `json:"model,omitempty"`      // 起的时候选的 / 后来切的（别名，如 opus / default；空 = default）
	Effort     string `json:"effort,omitempty"`     // 空 = 没指定，用模型自己的那一档
	Mode       string `json:"mode,omitempty"`       // 权限模式：每个 hook 都带着 permission_mode
	ModelAt    int64  `json:"modelAt,omitempty"`    // Model 是什么时候定的（毫秒）：和会话文件里 /model 的回显比谁新
	EffortAt   int64  `json:"effortAt,omitempty"`   // 同上，Effort 的
	Window     int    `json:"window,omitempty"`     // 上下文窗口多大（状态栏 JSON 的 context_window_size）；0 = 不知道
	// 状态栏 JSON 的 context_window.current_usage / used_percentage：实时上下文用量（刚压缩完也能立刻更新，不落盘）
	CtxUsed int      `json:"-"`
	CtxPct  *float64 `json:"-"`
	CtxAt   int64    `json:"-"`
	// PreCompact 之前的状态（手动 /compact 时 PostCompact 恢复回去；自动压缩中则继续 thinking）
	beforeCompact string
	// ultracode：on / off，起的时候定的、网页上切的；空 = 没定过（扫出来的 claude），只看会话文件。
	// 和会话文件里的回显、ultra_effort_enter/exit 比谁新（chat.go infoLocked）
	Ultracode   string `json:"ultracode,omitempty"`
	UltracodeAt int64  `json:"ultracodeAt,omitempty"`

	// 没挂 hooks 的 claude：状态是扫出来的（tmux_scan.go），Pid 是那个 claude 进程
	Scanned bool `json:"scanned,omitempty"`
	Pid     int  `json:"pid,omitempty"`

	// 休眠了（见 chat_sleep.go）：什么时候睡下的（毫秒）。tmux 会话结束了，这条留着，要用时原样接上；0 = 醒着
	Asleep int64 `json:"asleep,omitempty"`
}

// hookInput：claude 传给 hook 的 JSON（stdin），只取用得到的字段
type hookInput struct {
	SessionID    string          `json:"session_id"`
	Transcript   string          `json:"transcript_path"`
	Cwd          string          `json:"cwd"`
	Mode         string          `json:"permission_mode"`
	Model        string          `json:"model"` // SessionStart：这个 claude 起来时用的模型（全名）
	Event        string          `json:"hook_event_name"`
	Prompt       string          `json:"prompt"`
	Message      string          `json:"message"`
	ToolName     string          `json:"tool_name"`
	ToolInput    json.RawMessage `json:"tool_input"`
	LastMessage  string          `json:"last_assistant_message"`
	Error        json.RawMessage `json:"error"`
	ErrorDetails json.RawMessage `json:"error_details"`
	Source       string          `json:"source"`
	Reason       string          `json:"reason"`
	Trigger      string          `json:"trigger"`  // PreCompact：manual / auto
	AgentID      string          `json:"agent_id"` // 子代理里触发的 hook 才有
	// PermissionRequest：「总是允许」会写下的规则（PermissionUpdate 数组，见 permission_label.go）
	Suggestions json.RawMessage `json:"permission_suggestions"`

	background bool // Stop：后台还有活（handleHook 看窗格和会话文件算的）
	// StopFailure，连接断了的那一类（见 auto_retry.go）：排上自动重试了，先不发「出错了」；试满了，note 写在出错原因前面
	retrying bool
	note     string
}

// 状态是 running 但终端这么久没有任何输出，就当它停了：Esc 打断这一轮不会触发任何 hook，
// 而 claude 干活时转圈的那一行每秒都在刷新
const staleRunning = 90 * time.Second

type statusStore struct {
	mu       sync.Mutex
	path     string
	m        map[string]*agentState // tmux 会话名 →
	watchers map[string]int         // 正开着这个终端 / 对话、页面在前台的浏览器数
	onNotice func(Notice)
	onChange func(name string)             // 状态变了（网页对话据此马上推给页面，见 chat.go）
	onModel  func(model, effort string)    // 某个会话实际换了模型 / effort（状态栏报的）：记成「上次用的」，新对话默认用它
	onSync   func(map[string]agentState)   // 扫完 tmux，还在的那些（记下开着哪些对话，开机续上用，见 boot_restore.go）
	manual   func(sessionID string) string // 手动改的对话名称（titles.go）；通知里写是哪个会话时用
	places   func() map[string]string      // 改过显示名称的项目：目录 → 名称（projects_manage.go）；同上
	isLive   func(name string) bool        // 实时检查某对话是否由原生 ACP 托管存活，防止 tmux 快照竞态误删刚建状态
}

func newStatusStore(dir string) *statusStore {
	st := &statusStore{path: filepath.Join(dir, "agent-status.json"), m: map[string]*agentState{}, watchers: map[string]int{}}
	if data, err := os.ReadFile(st.path); err == nil {
		_ = json.Unmarshal(data, &st.m)
	}
	return st
}

func (st *statusStore) saveLocked() {
	data, _ := json.Marshal(st.m)
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		err = os.Rename(tmp, st.path)
		if err != nil {
			log.Printf("写 %s 失败: %v", st.path, err)
		}
	}
}

func (st *statusStore) setLocked(a *agentState, status string) {
	if a.Status != status {
		a.Status = status
		a.Since = time.Now().UnixMilli()
	}
}

// event 按一个 hook 事件改状态；要发通知的在锁外发
func (st *statusStore) event(name, agent string, in hookInput) {
	st.mu.Lock()
	a := st.m[name]
	if a == nil {
		if in.Event == "SessionEnd" {
			st.mu.Unlock()
			return
		}
		a = &agentState{Agent: agent, Status: "idle", Since: time.Now().UnixMilli()}
		st.m[name] = a
	}
	a.Scanned, a.Pid = false, 0 // 会报 hook 的就按 hooks 记，不用扫
	if in.SessionID != "" {
		a.SessionID = in.SessionID
	}
	if in.Cwd != "" {
		a.Cwd = nativePath(in.Cwd)
	}
	if in.Transcript != "" {
		a.Transcript = in.Transcript
	}
	if in.Mode != "" {
		a.Mode = in.Mode
	}
	prev := a.Status
	watched := st.watchers[name] > 0
	var notice *Notice
	who := agentName(a.Agent)
	switch in.Event {
	case "SessionStart":
		if in.Model != "" {
			a.Model, a.ModelAt = in.Model, time.Now().UnixMilli()
		}
		if in.Source == "clear" {
			a.Title, a.Name, a.Detail, a.Pending, a.Activity, a.beforeCompact = "", "", "", "", "", ""
			a.CtxUsed, a.CtxPct, a.CtxAt = 0, nil, 0
			st.setLocked(a, "idle")
		}
	case "UserPromptSubmit":
		a.Pending, a.Detail, a.Activity, a.beforeCompact = "", "", "thinking", ""
		if a.Title == "" {
			a.Title = oneLine(strings.TrimSpace(stripAttachments(unwrapPasted(in.Prompt))), 80)
		}
		st.setLocked(a, "running")
	case "PreCompact":
		// 手动 /compact（或空闲时触发的压缩）：记下之前的状态，PostCompact 时恢复，避免压缩完了卡在 running
		if prev != "running" {
			a.beforeCompact = prev
		} else if in.Trigger == "manual" {
			a.beforeCompact = "idle"
		}
		a.Activity = "compacting"
		if prev != "waiting" {
			st.setLocked(a, "running")
		}
	case "PostCompact":
		// 压缩完立刻清掉压缩前的状态栏上下文快照（时间推进到此刻，避免旧值再顶回来）
		a.CtxUsed, a.CtxPct, a.CtxAt = 0, nil, time.Now().UnixMilli()
		if a.beforeCompact != "" {
			back := a.beforeCompact
			a.beforeCompact = ""
			if back == "done" {
				back = "idle"
			}
			a.Activity = ""
			st.setLocked(a, back)
		} else if a.Activity == "compacting" {
			a.Activity = "thinking"
		}
	case "PreToolUse":
		if !mustAsk[in.ToolName] {
			// 普通工具：只记在跑什么。并行调用里另一个还在等批准时别盖掉 waiting
			a.Activity = "tool:" + in.ToolName
			if prev != "waiting" {
				st.setLocked(a, "running")
			}
			break
		}
		fallthrough
	case "PermissionRequest":
		// AskUserQuestion / ExitPlanMode 一定要人来答；别的工具要不要批准看权限模式，要批才有 PermissionRequest
		a.Pending = in.ToolName
		a.Detail = pendingText(in.ToolName, in.ToolInput)
		st.setLocked(a, "waiting")
		if prev != "waiting" && !watched { // 有人正看着这个对话 / 终端，卡片就在眼前
			notice = &Notice{Kind: "waiting", Title: pendingTitle(who, in.ToolName)}
		}
	case "Notification":
		if a.Detail == "" || prev != "waiting" {
			a.Detail = oneLine(in.Message, 160)
		}
		st.setLocked(a, "waiting")
		if prev != "waiting" && !watched {
			notice = &Notice{Kind: "waiting", Title: who + " 等你回答"}
		}
	case "PostToolUse", "PostToolUseFailure", "PermissionDenied":
		// 批了 / 答了 / 拒了，接着干活；跑长命令时状态被 staleRunning 误判成 idle 的也在这里纠正
		if prev == "waiting" && a.Pending != "" && in.ToolName != "" && in.ToolName != a.Pending {
			break // 等的是别的工具（并行调用），还在等
		}
		a.Activity = "thinking"
		if prev != "running" {
			a.Pending, a.Detail = "", ""
			st.setLocked(a, "running")
		}
	case "Stop":
		a.Pending, a.Activity, a.beforeCompact = "", "", ""
		a.Detail = oneLine(in.LastMessage, 180)
		if in.background {
			st.setLocked(a, "background")
		} else if watched {
			st.setLocked(a, "idle")
		} else {
			st.setLocked(a, "done")
			notice = &Notice{Kind: "done", Title: who + " 做完了"}
		}
	case "StopFailure":
		a.Pending, a.Activity, a.beforeCompact = "", "", ""
		a.Detail = oneLine(in.note+" "+jsonText(in.Error)+" "+jsonText(in.ErrorDetails), 180)
		st.setLocked(a, "error")
		if !watched && !in.retrying {
			notice = &Notice{Kind: "error", Title: who + " 出错了"}
		}
	case "SessionEnd":
		// /clear 和会话里 /resume 换会话也会先发 SessionEnd，紧跟着 SessionStart，不算结束；
		// 休眠时结束 tmux 会话，claude 退出也会报，那条要留着
		if in.Reason != "clear" && in.Reason != "resume" && a.Asleep == 0 {
			delete(st.m, name)
		}
	}
	if notice != nil {
		notice.Tmux = name
		notice.Body = strings.TrimSpace(a.Detail + "\n" + st.where(a, name))
	}
	st.saveLocked()
	send, changed := st.onNotice, st.onChange
	st.mu.Unlock()
	if notice != nil && send != nil {
		send(*notice)
	}
	if changed != nil {
		changed(name)
	}
}

// 这两个工具一定要人来答（其余工具要不要批准看权限模式）
var mustAsk = map[string]bool{"AskUserQuestion": true, "ExitPlanMode": true}

type statusLineUpdate struct {
	HasModel bool
	Model    string
	Effort   string
	Window   int
	CtxUsed  int      // < 0 表示未上报 current_usage
	CtxPct   *float64 // nil 表示未上报 used_percentage
}

// statusLine：状态栏报上来的模型、effort 和实时上下文（见 hooks.go statusLineTap）。变了才记时间 ——
// 页面上按时间和会话文件里的 /model、/effort 回显比谁新（chat.go chatInfo）。effort 是空的 = 这个模型不支持 effort
func (st *statusStore) statusLine(name string, u statusLineUpdate) {
	st.mu.Lock()
	a := st.m[name]
	if a == nil {
		st.mu.Unlock()
		return
	}
	now := time.Now().UnixMilli()
	modelChanged := false
	ctxChanged := false
	if u.HasModel {
		if u.Model != "" && u.Model != a.Model {
			a.Model, a.ModelAt, modelChanged = u.Model, now, true
		}
		if u.Effort != a.Effort {
			a.Effort, a.EffortAt, modelChanged = u.Effort, now, true
		}
	}
	if u.Window > 0 && u.Window != a.Window {
		a.Window, modelChanged = u.Window, true
	}
	if u.CtxUsed >= 0 {
		if u.CtxUsed != a.CtxUsed {
			a.CtxUsed, ctxChanged = u.CtxUsed, true
		}
		if u.CtxPct != nil {
			pct := *u.CtxPct
			if a.CtxPct == nil || *a.CtxPct != pct {
				a.CtxPct, ctxChanged = &pct, true
			}
		} else if a.CtxPct != nil {
			a.CtxPct, ctxChanged = nil, true
		}
		a.CtxAt = now
	} else if u.CtxPct != nil {
		pct := *u.CtxPct
		if a.CtxPct == nil || *a.CtxPct != pct {
			a.CtxPct, ctxChanged = &pct, true
		}
		a.CtxAt = now
	}
	if modelChanged {
		st.saveLocked()
	}
	fn, used := st.onChange, st.onModel
	model, effort := a.Model, a.Effort
	st.mu.Unlock()
	if (modelChanged || ctxChanged) && fn != nil {
		fn(name)
	}
	if modelChanged && used != nil && strings.HasPrefix(model, "claude-") {
		used(model, effort)
	}
}

// get：tmux 会话 name 里那个 claude 的状态
func (st *statusStore) get(name string) (agentState, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	a, ok := st.m[name]
	if !ok {
		return agentState{}, false
	}
	return *a, true
}

// chat：name 里是个能当网页对话用的 claude / codex（grok 扫出来的也记在这张表里，但只有状态，没有网页对话）
func (st *statusStore) chat(name string) (agentState, bool) {
	a, ok := st.get(name)
	return a, ok && chatAgent(a.Agent)
}

// chats：现在所有醒着的网页对话（tmux 会话名 → 状态）。睡着的没有 TUI 可看，见 asleep
func (st *statusStore) chats() map[string]agentState {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := map[string]agentState{}
	for name, a := range st.m {
		if chatAgent(a.Agent) && a.Asleep == 0 {
			out[name] = *a
		}
	}
	return out
}

// asleep：休眠着的网页对话（见 chat_sleep.go）
func (st *statusStore) asleep() map[string]agentState {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := map[string]agentState{}
	for name, a := range st.m {
		if chatAgent(a.Agent) && a.Asleep > 0 {
			out[name] = *a
		}
	}
	return out
}

// dropAsleep：睡着的对话不要了（结束、归档、删除）。不是睡着的不动，返回 false
func (st *statusStore) dropAsleep(name string) bool {
	st.mu.Lock()
	a := st.m[name]
	if a == nil || a.Asleep == 0 {
		st.mu.Unlock()
		return false
	}
	delete(st.m, name)
	delete(st.watchers, name)
	st.saveLocked()
	changed := st.onChange
	st.mu.Unlock()
	if changed != nil {
		changed(name)
	}
	return true
}

// codexHeld：别的窗格里的 codex 现在认着的会话（会话 ID）。给 except 这个窗格认会话文件时不能抢它们的
func (st *statusStore) codexHeld(except string) map[string]bool {
	return st.agentHeld(agentCodex, except)
}

// ompHeld：别的窗格里的 omp 现在认着的会话（会话 ID）
func (st *statusStore) ompHeld(except string) map[string]bool {
	return st.agentHeld(agentOmp, except)
}

// opencodeHeld：别的窗格里的 opencode 现在认着的会话（会话 ID）
func (st *statusStore) opencodeHeld(except string) map[string]bool {
	return st.agentHeld(agentOpencode, except)
}

func (st *statusStore) agentHeld(agent, except string) map[string]bool {
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	out := map[string]bool{}
	for name, a := range st.m {
		if name != except && a.Agent == agent && a.SessionID != "" {
			out[a.SessionID] = true
		}
	}
	return out
}

// note：不是状态变化带出来的通知（超时自动同意了什么）。正文后面带上是哪个会话；有人正开着它的页面就不发
func (st *statusStore) note(name string, n Notice) {
	st.mu.Lock()
	a := st.m[name]
	if a == nil || st.watchers[name] > 0 {
		st.mu.Unlock()
		return
	}
	n.Tmux = name
	n.Body = strings.TrimSpace(n.Body + "\n" + st.where(a, name))
	send := st.onNotice
	st.mu.Unlock()
	if send != nil {
		send(n)
	}
}

// update 改一个会话的状态（网页对话起 claude、切模型、按 Esc 打断时用）；没有这个会话且 create=false 就不动
func (st *statusStore) update(name string, create bool, fn func(a *agentState)) {
	st.mu.Lock()
	a := st.m[name]
	if a == nil {
		if !create {
			st.mu.Unlock()
			return
		}
		a = &agentState{Agent: agentClaude, Status: "idle", Since: time.Now().UnixMilli()}
		st.m[name] = a
	}
	prev := a.Status
	fn(a)
	if a.Status != prev {
		a.Since = time.Now().UnixMilli()
	}
	st.saveLocked()
	changed := st.onChange
	st.mu.Unlock()
	if changed != nil {
		changed(name)
	}
}

// where：通知里写是哪个会话 —— 对话的名称（手动改的 > claude 起的 > 第一句话，都没有就用 tmux 名）· 目录名（项目改过名称的写那个名称）
func (st *statusStore) where(a *agentState, name string) string {
	w := cmp.Or(a.Name, a.Title, name)
	if st.manual != nil {
		w = cmp.Or(st.manual(a.SessionID), w)
	}
	if a.Cwd != "" {
		place := ""
		if st.places != nil {
			place = st.places()[a.Cwd]
		}
		w += " · " + cmp.Or(place, filepath.Base(a.Cwd))
	}
	return w
}

// jsonText：error 字段可能是字符串也可能是对象
func jsonText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// watch：终端页 / 对话页在前台打开着这个会话（visible）/ 不看了。看过了的 done 变成 idle
func (st *statusStore) watch(name string, on bool) {
	st.mu.Lock()
	seen := false
	if on {
		st.watchers[name]++
		if a := st.m[name]; a != nil && a.Status == "done" {
			st.setLocked(a, "idle")
			seen = true
		}
	} else if st.watchers[name]--; st.watchers[name] <= 0 {
		delete(st.watchers, name)
	}
	// 打开、关掉（看到什么时候为止）都记一笔：光看不说话也算用着，不会被当成没人用的自动归档
	if a := st.m[name]; a != nil {
		a.Seen = time.Now().UnixMilli()
		st.saveLocked()
	}
	changed := st.onChange
	st.mu.Unlock()
	if seen && changed != nil {
		changed(name)
	}
}

// sync 用 tmux list-sessions 的结果对一遍：会话没了的删掉；running 但很久没输出的改成 idle；
// bg 是「后台还有没有活」（只算了停着的那几个）：有就标 background，background 的活都完了就算做完（done，不另发通知 ——
// 一般 claude 会接着处理后台的结果，那一轮的 Stop 才发）。返回每个还在的会话的状态
// drop 显式删除一条状态记录（用于终端接力将 ACP 归属移交回 tmux 扫描链路时清理旧 Scanned=false 条目）
func (st *statusStore) drop(name string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, ok := st.m[name]; ok {
		delete(st.m, name)
		st.saveLocked()
	}
}

func (st *statusStore) sync(list []TmuxSession, activity map[string]int64, bg map[string]bool) map[string]agentState {
	st.mu.Lock()
	alive := map[string]bool{}
	viaNativeSet := map[string]bool{}
	for _, t := range list {
		alive[t.Name] = true
		if isNativeVia(t.Via) {
			viaNativeSet[t.Name] = true
		}
	}
	changed := false
	out := map[string]agentState{}
	var notices []Notice
	now := time.Now()
	for name, a := range st.m {
		nativeLive := viaNativeSet[name] || (st.isLive != nil && st.isLive(name))
		if !alive[name] && !nativeLive {
			if a.Asleep > 0 {
				continue // 睡着的本来就没有 tmux 会话（也不算「还在的」：开机不用续，见 boot_restore.go）
			}
			delete(st.m, name)
			changed = true
			continue
		}
		// 扫出来的状态是 claude 自己记的，不用按输出猜；原生 ACP / stream / app-server 会话运行态由协议生命周期唯一驱动，不套用 tmux 90s staleRunning 推断
		if !a.Scanned && !nativeLive && !acpChatAgent(a.Agent) && a.Status == "running" && activity[name] > 0 && now.Sub(time.UnixMilli(activity[name])) > staleRunning &&
			now.Sub(time.UnixMilli(a.Since)) > staleRunning {
			st.setLocked(a, "idle")
			changed = true
		}
		if busy, ok := bg[name]; ok {
			switch {
			case busy && (a.Status == "done" || a.Status == "idle"):
				st.setLocked(a, "background")
				changed = true
			case !busy && a.Status == "background":
				if st.watchers[name] > 0 {
					st.setLocked(a, "idle")
				} else {
					st.setLocked(a, "done")
					// 非 Claude（Codex / AGY / OpenCode / DSH）后台任务结束后不会自动触发后续结果轮次，在此补发「做完了」通知
					if normAgent(a.Agent) != agentClaude && st.onNotice != nil {
						notices = append(notices, Notice{
							Kind:  "done",
							Title: agentName(a.Agent) + " 做完了",
							Body:  strings.TrimSpace(a.Detail + "\n" + st.where(a, name)),
							Tmux:  name,
						})
					}
				}
				changed = true
			}
		}
		out[name] = *a
	}
	if changed {
		st.saveLocked()
	}
	if st.onSync != nil {
		st.onSync(out)
	}
	send := st.onNotice
	st.mu.Unlock()
	if send != nil {
		for _, n := range notices {
			send(n)
		}
	}
	return out
}

// named：claude 给各个窗格起的名称（tmux 会话名 → 名称，见 titles.go），变了的记下来。
// 只管 claude：codex / grok 的标题是从它们自己的会话记录里读的
func (st *statusStore) named(names map[string]string) {
	st.mu.Lock()
	var changed []string
	for name, a := range st.m {
		if n, ok := names[name]; ok && normAgent(a.Agent) == agentClaude && a.Name != n {
			a.Name = n
			changed = append(changed, name)
		}
	}
	if len(changed) > 0 {
		st.saveLocked()
	}
	fn := st.onChange
	st.mu.Unlock()
	for _, name := range changed {
		if fn != nil {
			fn(name)
		}
	}
}

// bySession：claude 会话 ID → 在哪个 tmux 会话里、什么状态
func (st *statusStore) bySession() map[string]sessionRun {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := map[string]sessionRun{}
	for name, a := range st.m {
		if a.SessionID != "" {
			out[a.SessionID] = sessionRun{Tmux: name, Status: a.Status}
		}
	}
	return out
}

type sessionRun struct{ Tmux, Status string }

// tmuxForSession：按 CLI 类型与完整 SessionID 精确查正在运行的 tmux 会话名
func (st *statusStore) tmuxForSession(agent, id string) string {
	if id == "" {
		return ""
	}
	wantAgent := normAgent(agent)
	st.mu.Lock()
	defer st.mu.Unlock()
	for name, a := range st.m {
		if a.SessionID == id && (agent == "" || normAgent(a.Agent) == wantAgent) {
			return name
		}
	}
	return ""
}
