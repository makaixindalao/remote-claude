package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// tmux 里的 codex / grok：它们没有能按次挂的 hooks（见 docs/06-web.md），也不像 claude 那样把自己的状态写在一个文件里，
// 但各自的会话记录里什么都有。扫 tmux 时（tmux_scan.go）先找到窗格里那个进程对应哪个会话，再读记录的最后一截：
//
//	codex  会话文件 rollout-*.jsonl：task_started / task_complete / turn_aborted 是一轮的头尾，发出去还没回来的
//	       工具调用就是「正在干什么」，token_count 里有上下文用量和账号限额。TUI 只是个客户端（真正干活、写这个文件的是
//	       常驻的 app-server），进程和文件对不上号：命令行上有 resume <ID> 就按它，否则找同一个目录下、这个进程起来以后
//	       动过的那份
//	grok   active_sessions.json 记着进程号 → 会话 ID；会话目录里 events.jsonl 是一轮的头尾、阶段（等模型 / 思考 /
//	       回复 / 跑工具 / 等批准）和工具的起止，signals.json 有上下文用量，updates.jsonl 里有工具调用的标题
//
// 认出来以后和扫出来的 claude 一样记进 statusStore（状态、做完 / 等你 / 出错的通知、会话列表里标出正在跑的）。
// codex 还能当网页对话用（chat_codex.go）；grok 没有，点进去是终端。

// RateWindow：一个限额窗口（如 codex 的 5h primary / 7d secondary）
type RateWindow struct {
	Pct           float64 `json:"pct"`                     // 0–100（包含 0%）
	ResetsAt      int64   `json:"resetsAt,omitempty"`      // 限额什么时候重置（毫秒）；0 = 不知道
	WindowMinutes int     `json:"windowMinutes,omitempty"` // 窗口时长（分钟）：300 = 5h，10080 = 7d
}

// AgentHealth：一个 CLI 现在健康不健康。Level 不是 ok 时 Notes 里一条一句写为什么
type AgentHealth struct {
	Level   string        `json:"level"` // ok / warn / error
	Notes   []string      `json:"notes,omitempty"`
	Model   string        `json:"model,omitempty"`   // 模型，带 effort
	Context int           `json:"context,omitempty"` // 上下文用了百分之几；0 = 不知道
	Limit   int           `json:"limit,omitempty"`   // 账号限额用了百分之几（codex 最大那一档，兼容旧前端）；0 = 不知道或 0%
	Resets  int64         `json:"resets,omitempty"`  // 最大那一档限额什么时候重置（毫秒）
	Limits  []*RateWindow `json:"limits,omitempty"`  // 账号多档限额（codex：5h / 7d，按窗口短到长，保留 0%）
}

func (h *AgentHealth) note(level, text string) {
	if level == "error" || h.Level == "ok" {
		h.Level = level
	}
	h.Notes = append(h.Notes, text)
}

// agentProbe：扫一个 codex / grok 得到的全部
type agentProbe struct {
	scanInfo
	Title  string
	Doing  string // 在干什么，一句给人看的话：运行 sleep 8 / 思考中 / 正在回复
	Health *AgentHealth
	// codex：上一轮出错停了的话是什么错；最近一个一轮的头 / 尾是哪一刻。自动续接用（auto_retry.go 的 codexRetry）
	fail   *codexFailure
	turnAt int64
}

const (
	stalledAfter  = 3 * time.Minute // 标着在跑，终端却这么久没刷新过（干活时转圈那一行每秒都在动）
	contextWarnAt = 85              // 上下文、限额用到百分之多少提醒
	limitWarnAt   = 90
)

// finish：三种来源都一样的收尾 —— 按状态补健康状况
func (p *agentProbe) finish(t *TmuxSession) {
	h := p.Health
	if p.Status == "error" {
		h.note("error", cmp.Or(p.Detail, "上一轮出错停了"))
	}
	if p.Status == "busy" && t.Output > 0 {
		if quiet := time.Since(time.UnixMilli(t.Output)); quiet > stalledAfter {
			h.note("warn", fmt.Sprintf("标着在跑，但终端已经 %d 分钟没有刷新，可能卡住了", int(quiet.Minutes())))
		}
	}
	if h.Context >= contextWarnAt {
		h.note("warn", fmt.Sprintf("上下文已经用了 %d%%", h.Context))
	}
}

// doingOf：claude 现在在干什么（hooks 报的 / 扫出来的 Activity），和 codex / grok 的 Doing 是同一个用处
func doingOf(a agentState) string {
	if a.Status != "running" {
		return ""
	}
	if name, ok := strings.CutPrefix(a.Activity, "tool:"); ok {
		return "运行 " + name
	}
	if a.Activity == "text" {
		return "正在回复"
	}
	if a.Activity == "compacting" {
		return "正在压缩上下文"
	}
	return "思考中"
}

// tailLines：文件最后 limit 字节里的完整行。truncated = 前面还有没读的（第一行多半是从中间切开的，已经丢掉）
func tailLines(path string, limit int64) (lines [][]byte, truncated bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, false
	}
	off := max(fi.Size()-limit, 0)
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, false
	}
	data, _ := io.ReadAll(io.LimitReader(f, limit))
	lines = bytes.Split(data, []byte("\n"))
	if off > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	return lines, off > 0
}

// ---- codex ----

// codexLive：一份 codex 会话文件最后一截说明的现状
type codexLive struct {
	open    bool   // 这一轮开着
	lastMsg string // 上一轮最后说的
	abort   string // 上一轮是怎么断的（interrupted = 你按的 Esc，不算出错）
	errMsg  string
	fail    *codexFailure // 上一轮是出错收的尾（task_complete 带着 error）：自动续接看它（auto_retry.go 的 codexRetry）
	worked  bool          // 这一轮里跑完过工具、说完过一段话（模型那头至少整个回过一次）
	turnAt  int64         // 最近一个一轮的头 / 尾是哪一刻（毫秒）：扫的结果谁新谁旧
	kind    string        // 最近在：thinking / text
	lastCmd string        // 这一轮里最近跑的那条命令：之后「等它跑完」的调用（write_stdin）靠它说明在等什么
	calls   []codexCall   // 发出去还没回来的工具调用，按先后

	model, effort   string
	mode            string // 权限预设（见 chat_codex.go 的 codexModeOf）
	settingsAt      int64  // 上面三项是哪一刻的（毫秒）：和网页上刚切的比谁新
	ctxUsed, ctxMax int
	limit           float64
	limitResets     int64
	limitReached    string
	limits          []*RateWindow // primary / secondary 全部保留（支持 0% 与双窗口）
}

type codexCall struct{ id, name, desc string }

// codexFailure：一轮出错停了。0.166 上 rollout 里只有这一处记着错（单独的 error 事件不落盘）：
//
//	{"type":"event_msg","payload":{"type":"task_complete","turn_id":"…","last_agent_message":null,
//	  "error":{"message":"Selected model is at capacity. Please try a different model.","codex_error_info":"server_overloaded"}}}
type codexFailure struct {
	kind   string // codex_error_info：server_overloaded、usage_limit_exceeded……（见 codexErrorKind）
	msg    string
	at     int64 // 出错的那一刻（毫秒）：同一次错扫到好几遍，靠它认
	worked bool  // 出错之前这一轮跑完过工具、说完过话
}

// codexErrorKind：codex_error_info 是哪一类。不带参数的是个字符串（"server_overloaded" / "serverOverloaded"），
// 带参数的是只有一个键的对象（{"http_connection_failed":{"http_status_code":502}} / {"responseStreamDisconnected":…}）。
// rollout JSONL 用 snake_case，codex app-server v2 用 camelCase，这里统一归一为 snake_case。
func codexErrorKind(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return camelToSnake(s)
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) == nil && len(m) == 1 {
		for k := range m {
			return camelToSnake(k)
		}
	}
	return ""
}

func camelToSnake(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if i > 0 && s[i-1] != '_' && (s[i-1] < 'A' || s[i-1] > 'Z') {
				b.WriteByte('_')
			}
			b.WriteByte(c - 'A' + 'a')
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

type codexLiveCache struct {
	mu sync.Mutex
	m  map[string]cachedCodexLive
}

type cachedCodexLive struct {
	size, mtime int64
	live        codexLive
}

var codexLives = codexLiveCache{m: map[string]cachedCodexLive{}}

// 读最后这么多：够盖住一轮里最近的调用；一轮太长、头不在这一截里时，就当这一轮还开着（两轮之间不会写东西）
const codexTail = 1 << 20

func readCodexLive(path string) codexLive {
	fi, err := os.Stat(path)
	if err != nil {
		return codexLive{}
	}
	codexLives.mu.Lock()
	if c, ok := codexLives.m[path]; ok && c.size == fi.Size() && c.mtime == fi.ModTime().UnixNano() {
		codexLives.mu.Unlock()
		return c.live
	}
	codexLives.mu.Unlock()

	lines, truncated := tailLines(path, codexTail)
	live := parseCodexLive(lines, truncated)

	codexLives.mu.Lock()
	if len(codexLives.m) > 200 { // 只有正在跑的才会来读，不会多；真多了就清掉重来
		codexLives.m = map[string]cachedCodexLive{}
	}
	codexLives.m[path] = cachedCodexLive{size: fi.Size(), mtime: fi.ModTime().UnixNano(), live: live}
	codexLives.mu.Unlock()
	return live
}

func parseCodexLive(lines [][]byte, truncated bool) codexLive {
	live := codexLive{open: truncated}
	type limit struct {
		Used          *float64 `json:"used_percent"`
		Resets        int64    `json:"resets_at"`
		WindowMinutes int      `json:"window_minutes"`
	}
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		var l struct {
			Timestamp string `json:"timestamp"`
			Type      string `json:"type"`
			Payload   struct {
				Type string `json:"type"`
				// event_msg
				LastMessage string `json:"last_agent_message"`
				Reason      string `json:"reason"`
				Message     string `json:"message"`
				Error       *struct {
					Message string          `json:"message"`
					Kind    json.RawMessage `json:"codex_error_info"`
				} `json:"error"`
				Info *struct {
					Last struct {
						Input int `json:"input_tokens"`
					} `json:"last_token_usage"`
					Window int `json:"model_context_window"`
				} `json:"info"`
				RateLimits *struct {
					Primary   *limit  `json:"primary"`
					Secondary *limit  `json:"secondary"`
					Reached   *string `json:"rate_limit_reached_type"`
				} `json:"rate_limits"`
				// response_item
				Name      string          `json:"name"`
				CallID    string          `json:"call_id"`
				Arguments json.RawMessage `json:"arguments"`
				Input     json.RawMessage `json:"input"`
				Role      string          `json:"role"`
				// turn_context
				Model  string `json:"model"`
				Effort string `json:"effort"`
				codexPermissions
				Sandbox *struct {
					Type string `json:"type"`
				} `json:"sandbox_policy"`
				// event_msg / thread_settings_applied：在 TUI 里切了模型、权限（不用等下一轮）
				Settings *struct {
					Model  string `json:"model"`
					Effort string `json:"reasoning_effort"`
					codexPermissions
				} `json:"thread_settings"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &l) != nil {
			continue
		}
		p := &l.Payload
		switch l.Type {
		case "turn_context":
			live.model, live.effort, live.settingsAt = p.Model, p.Effort, stampedAt("", l.Timestamp).t
			sandbox := ""
			if p.Sandbox != nil {
				sandbox = p.Sandbox.Type
			}
			live.mode = p.codexPermissions.mode(sandbox)
		case "event_msg":
			switch p.Type {
			case "thread_settings_applied":
				if ts := p.Settings; ts != nil {
					live.model, live.effort, live.settingsAt = ts.Model, ts.Effort, stampedAt("", l.Timestamp).t
					live.mode = ts.codexPermissions.mode("")
				}
			case "task_started":
				live.open, live.abort, live.errMsg, live.kind, live.calls, live.lastCmd = true, "", "", "thinking", nil, ""
				live.lastMsg = "" // 这一轮要是被打断了，就没有「最后说的」，别拿上一轮的顶
				live.fail, live.worked, live.turnAt = nil, false, stampedAt("", l.Timestamp).t
			case "task_complete":
				live.open, live.lastMsg, live.turnAt = false, p.LastMessage, stampedAt("", l.Timestamp).t
				if e := p.Error; e != nil && e.Message != "" {
					live.errMsg = e.Message
					live.fail = &codexFailure{kind: codexErrorKind(e.Kind), msg: e.Message, at: live.turnAt, worked: live.worked}
				}
			case "turn_aborted":
				live.open, live.abort, live.turnAt = false, p.Reason, stampedAt("", l.Timestamp).t
			case "error", "stream_error":
				live.errMsg = p.Message
			case "token_count":
				if p.Info != nil && p.Info.Window > 0 {
					live.ctxUsed, live.ctxMax = p.Info.Last.Input, p.Info.Window
				}
				if rl := p.RateLimits; rl != nil {
					live.limitReached, live.limit, live.limitResets, live.limits = "", 0, 0, nil
					if rl.Reached != nil {
						live.limitReached = *rl.Reached
					}
					// 两档限额（比如 5 小时和 7 天）全部记下，同时把用得多的那档留在 live.limit（兼容旧逻辑）
					for _, x := range []*limit{rl.Primary, rl.Secondary} {
						if x == nil || x.Used == nil {
							continue
						}
						rw := &RateWindow{Pct: *x.Used, ResetsAt: x.Resets * 1000, WindowMinutes: x.WindowMinutes}
						live.limits = append(live.limits, rw)
						if len(live.limits) == 1 || rw.Pct > live.limit {
							live.limit, live.limitResets = rw.Pct, rw.ResetsAt
						}
					}
				}
			}
		case "response_item":
			switch p.Type {
			case "reasoning":
				live.kind = "thinking"
			case "message":
				if p.Role == "assistant" {
					live.kind, live.worked = "text", true
				}
			case "function_call", "custom_tool_call":
				if p.CallID != "" {
					live.calls = append(live.calls, codexCall{p.CallID, cmp.Or(p.Name, "tool"), codexCallDesc(p.Name, p.Arguments, p.Input, &live.lastCmd)})
				}
			case "function_call_output", "custom_tool_call_output":
				live.calls = slices.DeleteFunc(live.calls, func(c codexCall) bool { return c.id == p.CallID })
				live.kind, live.worked = "thinking", true
			}
		}
	}
	return live
}

var (
	// 新的 exec 工具是一段 JS：text(await tools.exec_command({cmd:"…",…}))
	codexCmdRe   = regexp.MustCompile(`cmd:\s*("(?:[^"\\]|\\.)*")`)
	codexToolRe  = regexp.MustCompile(`tools\.(\w+)\(`) // 命令没跑完就接着 tools.write_stdin({…}) 等它
	codexPatchRe = regexp.MustCompile(`\*\*\* (?:Update|Add|Delete) File: (\S+)`)
)

// codexCallDesc：一次工具调用在干什么。认得出命令的写命令，改文件的写文件名，其余写工具名
func codexCallDesc(name string, args, input json.RawMessage, lastCmd *string) string {
	var text string // custom_tool_call 的 input 是一个字符串
	_ = json.Unmarshal(input, &text)
	if m := codexCmdRe.FindStringSubmatch(text); m != nil {
		if cmd, err := strconv.Unquote(m[1]); err == nil {
			*lastCmd = oneLine(cmd, 100) // lastCmd：这一轮最近跑的命令
			return "运行 " + *lastCmd
		}
	}
	if m := codexPatchRe.FindStringSubmatch(text); m != nil {
		return "改 " + filepath.Base(m[1])
	}
	if m := codexToolRe.FindStringSubmatch(text); m != nil {
		switch m[1] {
		case "write_stdin": // 等刚才那条命令跑完
			if *lastCmd != "" {
				return "运行 " + *lastCmd
			}
			return "等命令跑完"
		case "apply_patch":
			return "改文件"
		case "update_plan":
			return "更新计划"
		}
		return "调用 " + m[1]
	}
	// function_call 的 arguments 是一个 JSON 字符串
	var raw string
	if json.Unmarshal(args, &raw) == nil {
		var a struct {
			Cmd      string          `json:"cmd"`
			Command  json.RawMessage `json:"command"`
			Duration int             `json:"duration_ms"`
		}
		if json.Unmarshal([]byte(raw), &a) == nil {
			if c := cmp.Or(a.Cmd, commandText(a.Command)); c != "" {
				return "运行 " + oneLine(c, 100)
			}
			if name == "sleep" && a.Duration > 0 {
				return fmt.Sprintf("等 %d 秒", a.Duration/1000)
			}
		}
	}
	switch name {
	case "apply_patch":
		return "改文件"
	case "update_plan":
		return "更新计划"
	case "":
		return "跑工具"
	}
	return "调用 " + name
}

func (l *codexLive) doing() (activity, doing string) {
	if n := len(l.calls); n > 0 {
		c := l.calls[n-1]
		// 对话页那一行写「正在运行 <这个>」：认得出命令的写命令（codex 的工具名就一个 exec，写出来没意思），其余写工具名
		what := c.name
		if cmd, ok := strings.CutPrefix(c.desc, "运行 "); ok {
			what = oneLine(cmd, 60)
		}
		if n > 1 {
			return "tool:" + what, fmt.Sprintf("%s（共 %d 个调用在跑）", c.desc, n)
		}
		return "tool:" + what, c.desc
	}
	if l.kind == "text" {
		return "text", "正在回复"
	}
	return "thinking", "思考中"
}

// codexPane：认一个窗格里的 codex 对应哪份会话文件时手上有的线索
type codexPane struct {
	pid   int
	title string          // 窗格的标题：codex 把「线程名 | 目录名」设在上面
	prev  string          // 上一遍给这个窗格认的会话 ID（还是同一个进程的话）
	held  map[string]bool // 别的窗格现在认着的会话：不能抢
}

// codexFileOf：窗格里这个 codex 进程对应哪份会话文件。TUI 只是个客户端，进程和文件对不上号，按线索从硬到软地认：
//
//  1. 终端标题上的线程名在这个目录下只对得上一份 —— 就是它（在 TUI 里 /new、/resume 换了会话也跟得上）
//  2. 上一遍认的那份、命令行上 resume <ID> 的那份：照旧。除非标题说现在是个还没起名的新线程（只剩目录名），
//     那份是起了名的，而且新线程的文件已经有了 —— 在 TUI 里 /new 了
//  3. 这个进程起来以后建的线程里最早的那个（同一个目录先后开两个，各认各的）
//  4. 都对不上：同目录下、这个进程起来以后动过的、最近的那份（老办法）
//
// 会话文件要到说了第一句话才有，所以刚起的 codex 认不到是正常的。claimed 是这一遍里别的窗格已经占了的
func (s *Server) codexFileOf(c codexPane, claimed map[string]bool) (codexFile, bool) {
	args := procArgs(c.pid)
	files := s.codexAll()
	byID := map[string]codexFile{}
	for _, f := range files {
		byID[f.id] = f
	}
	free := func(f codexFile) bool { return f.path != "" && !claimed[f.path] && !c.held[f.id] }
	var resumed codexFile
	for i, a := range args {
		if a == "resume" && i+1 < len(args) && sessionIDRe.MatchString(args[i+1]) {
			resumed = byID[strings.ToLower(args[i+1])]
		}
	}
	known := []codexFile{byID[c.prev], resumed} // 手上已经有的两条线索，先上一遍认的
	cwd, err := procCwd(c.pid)
	started := procStartMs(c.pid)
	if err != nil || started == 0 {
		for _, k := range known {
			if free(k) {
				return k, true
			}
		}
		return codexFile{}, false
	}
	origin := "codex-tui"
	if slices.Contains(args, "exec") {
		origin = "codex_exec"
	}
	// 进程的工作目录是解开软链以后的（macOS 上 /tmp 其实是 /private/tmp），会话文件里记的不一定，两边解开再比
	real := map[string]string{}
	resolved := func(p string) string {
		r, ok := real[p]
		if !ok {
			if r, _ = filepath.EvalSymlinks(p); r == "" {
				r = p
			}
			real[p] = r
		}
		return r
	}
	var here []codexFile // 这个目录下、TUI 开的、没被别的窗格占着的
	for _, f := range files {
		if f.originator == origin && free(f) && (f.cwd == cwd || resolved(f.cwd) == resolved(cwd)) {
			here = append(here, f)
		}
	}
	name, unnamed := codexPaneName(c.title, cwd)
	if name != "" {
		var named []codexFile
		for _, f := range here {
			if s.codexThreadName(f.id) == name {
				named = append(named, f)
			}
		}
		for _, k := range known {
			if len(named) > 1 && slices.ContainsFunc(named, func(f codexFile) bool { return f.id == k.id }) {
				return k, true
			}
		}
		if len(named) > 0 {
			return slices.MaxFunc(named, func(a, b codexFile) int { return cmp.Compare(a.mtime, b.mtime) }), true
		}
	}
	// 标题只剩目录名 = 现在这个线程还没起名：这时候只看没起名的
	fits := func(f codexFile) bool { return !unnamed || s.codexThreadName(f.id) == "" }
	var fresh codexFile
	for _, f := range here {
		if f.created >= started-5000 && (fresh.path == "" || f.created < fresh.created) && fits(f) {
			fresh = f
		}
	}
	for _, k := range known {
		if !free(k) {
			continue
		}
		// 手上这份是起了名的，标题却说现在是个没起名的新线程，那个新线程的文件也有了：在 TUI 里 /new 了，跟过去。
		// 光凭标题不换：它偶尔会短一下（刚续上、还没把线程读进来），那时候把认好的会话丢了，对话页会空一下
		if !fits(k) && fresh.path != "" {
			break
		}
		return k, true
	}
	if fresh.path != "" {
		return fresh, true
	}
	var best codexFile
	for _, f := range here {
		if f.mtime >= started-5000 && f.mtime > best.mtime && fits(f) {
			best = f
		}
	}
	return best, best.path != ""
}

// codex 设的终端标题：干活时前面有个转圈的盲文点，等你处理时是「[ ! ] Action Required」，都不是名字的一部分
var codexTitleMarkRe = regexp.MustCompile(`^(?:[\x{2800}-\x{28FF}]\s+|\[ ! \] Action Required \| )+`)

// codexPaneName：标题里的线程名（「回复收到 | demo」→ 回复收到）。unnamed：标题只剩目录名 —— 现在这个线程还没起名
// （刚开的、/new 出来的）。标题被 /title 改成了别的样子的，两样都认不出来
func codexPaneName(title, cwd string) (name string, unnamed bool) {
	title = codexTitleMarkRe.ReplaceAllString(strings.TrimSpace(title), "")
	dir := filepath.Base(cwd)
	if title == dir {
		return "", true
	}
	if n, ok := strings.CutSuffix(title, " | "+dir); ok {
		return strings.TrimSpace(n), false
	}
	return "", false
}

// 这一轮开着、终端上却没有「esc to interrupt」：多半是弹了个选择列表在等你（批准命令、选模型）
var codexChoiceRe = regexp.MustCompile(`^\s*›\s*1\.\s+\S`)

func codexChoice(pane string) string {
	lines := strings.Split(pane, "\n")
	for i, line := range lines {
		if !codexChoiceRe.MatchString(line) {
			continue
		}
		for j := i - 1; j >= 0; j-- {
			if q := strings.TrimSpace(lines[j]); q != "" {
				return oneLine(q, 80)
			}
		}
		return "要你选一项"
	}
	return ""
}

// codexPaneRunning：rollout 还没落盘 task_started 之前，Codex 终端底部的提示行已经写着「esc to interrupt」
func codexPaneRunning(pane string) bool {
	lines := paneLines(pane)
	start := max(0, len(lines)-6)
	for _, l := range lines[start:] {
		if strings.Contains(l, "esc to interrupt") {
			return true
		}
	}
	return false
}

// probeCodex：tmux 会话 t 里那个 codex（进程 pid）现在的样子。prev 是上一遍记的（没有就是零值）。
// 认不到会话文件（还没说过话）也算认出来了：没有会话 ID，闲着
func (s *Server) probeCodex(pid int, t *TmuxSession, prev agentState, claimed map[string]bool) agentProbe {
	c := codexPane{pid: pid, title: t.paneTitle, held: s.status.codexHeld(t.Name)}
	if normAgent(prev.Agent) == agentCodex && prev.Pid == pid {
		c.prev = prev.SessionID
	}
	f, ok := s.codexFileOf(c, claimed)
	if !ok {
		cwd, _ := procCwd(pid)
		return agentProbe{scanInfo: scanInfo{Agent: agentCodex, Pid: pid, Cwd: cmp.Or(cwd, prev.Cwd), Status: "idle"}, Health: &AgentHealth{Level: "ok"}}
	}
	claimed[f.path] = true
	return s.probeCodexFile(f, pid, t)
}

// probeCodexFile：已经知道是哪份会话文件了，读它的最后一截
func (s *Server) probeCodexFile(f codexFile, pid int, t *TmuxSession) agentProbe {
	live := readCodexLive(f.path)
	p := agentProbe{Title: s.codexTitle(f.path), Health: &AgentHealth{Level: "ok"}, fail: live.fail, turnAt: live.turnAt}
	p.scanInfo = scanInfo{Agent: agentCodex, Pid: pid, SessionID: f.id, Cwd: f.cwd, Transcript: f.path,
		Model: live.model, Effort: live.effort, Mode: live.mode, SettingsAt: live.settingsAt}
	h := p.Health
	h.Model = strings.TrimSpace(live.model + " " + live.effort)
	if live.ctxMax > 0 && live.ctxUsed > 0 {
		h.Context = max(int(math.Round(float64(live.ctxUsed)*100/float64(live.ctxMax))), 1)
	}
	now := time.Now().UnixMilli()
	allExpired := len(live.limits) > 0
	var maxPct float64
	var maxResets int64
	for _, w := range live.limits {
		cp := *w
		if cp.ResetsAt > 0 && cp.ResetsAt <= now {
			cp.Pct, cp.ResetsAt = 0, 0 // 已经过了重置时间，当 0%
		} else {
			allExpired = false
		}
		h.Limits = append(h.Limits, &cp)
		if cp.Pct > maxPct {
			maxPct, maxResets = cp.Pct, cp.ResetsAt
		}
	}
	if len(h.Limits) > 1 {
		slices.SortStableFunc(h.Limits, func(a, b *RateWindow) int {
			return cmp.Compare(a.WindowMinutes, b.WindowMinutes)
		})
	}
	if maxPct > 0 {
		h.Limit, h.Resets = max(int(math.Round(maxPct)), 1), maxResets
	}
	switch {
	case live.open:
		p.Status = "busy"
		p.Activity, p.Doing = live.doing()
		if pane, err := s.capturePane(t.Name); err == nil && !strings.Contains(pane, "esc to interrupt") {
			if q := codexChoice(pane); q != "" {
				p.Status, p.Doing, p.Detail = "waiting", "", q
			}
		}
	case live.errMsg != "" || (live.abort != "" && live.abort != "interrupted"):
		p.Status = "error"
		p.Detail = oneLine(cmp.Or(live.errMsg, "上一轮中断了："+live.abort), 180)
	default:
		if t != nil && t.Name != "" {
			if pane, err := s.capturePane(t.Name); err == nil && codexPaneRunning(pane) {
				p.Status = "busy"
				p.Activity, p.Doing = "thinking", "思考中"
				break
			}
		}
		p.Status = "idle"
		p.Detail = oneLine(live.lastMsg, 180)
	}
	if live.limitReached != "" && !allExpired {
		h.note("error", "账号限额用完了（"+live.limitReached+"）")
	} else if h.Limit >= limitWarnAt {
		h.note("warn", fmt.Sprintf("账号限额已经用了 %d%%", h.Limit))
	}
	p.finish(t)
	return p
}

// ---- grok ----

// grokActive：active_sessions.json 里这个进程开着的会话
func (s *Server) grokActive(pid int) (id, cwd string, ok bool) {
	data, err := os.ReadFile(filepath.Join(s.cfg.GrokDir, "active_sessions.json"))
	if err != nil {
		return "", "", false
	}
	var list []struct {
		ID  string `json:"session_id"`
		Pid int    `json:"pid"`
		Cwd string `json:"cwd"`
	}
	if json.Unmarshal(data, &list) != nil {
		return "", "", false
	}
	for _, x := range list {
		if x.Pid == pid && sessionIDRe.MatchString(x.ID) {
			return x.ID, x.Cwd, true
		}
	}
	return "", "", false
}

func (s *Server) grokSessionDir(id string) string {
	groups, _ := os.ReadDir(s.grokSessionsDir())
	for _, g := range groups {
		dir := filepath.Join(s.grokSessionsDir(), g.Name(), id)
		if g.IsDir() && isDir(dir) {
			return dir
		}
	}
	return ""
}

// grokLive：events.jsonl 最后一截说明的现状
type grokLive struct {
	open     bool
	outcome  string // 上一轮怎么收的：completed / interrupted / …
	phase    string // waiting_for_model / streaming_reasoning / streaming_text / tool_execution / permission_prompt
	phaseAt  int64  // 进这个阶段的时间（毫秒）
	asking   string // 在等批准的工具
	tools    []string
	lastTool string
}

// phase_changed 一秒能写几十条，取的这一截要够盖住最近几个工具的起止
const grokTail = 256 << 10

func parseGrokLive(lines [][]byte, truncated bool) grokLive {
	live := grokLive{open: truncated}
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		var e struct {
			TS      string `json:"ts"`
			Type    string `json:"type"`
			Phase   string `json:"phase"`
			Tool    string `json:"tool_name"`
			Outcome string `json:"outcome"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		switch e.Type {
		case "turn_started":
			live = grokLive{open: true, phase: "waiting_for_model", phaseAt: stampedAt("", e.TS).t}
		case "turn_ended":
			live.open, live.outcome, live.asking, live.tools = false, e.Outcome, "", nil
		case "phase_changed":
			if e.Phase != live.phase {
				live.phase, live.phaseAt = e.Phase, stampedAt("", e.TS).t
			}
		case "tool_started":
			live.tools = append(live.tools, e.Tool)
			live.lastTool = e.Tool
		case "tool_completed":
			if i := slices.Index(live.tools, e.Tool); i >= 0 {
				live.tools = slices.Delete(live.tools, i, i+1)
			}
		case "permission_requested":
			live.asking = e.Tool
		case "permission_resolved":
			live.asking = ""
		}
	}
	return live
}

// grokToolTitle：updates.jsonl 里还没完的最后一个工具调用在干什么。调用刚发出去时只有工具名和参数
// （run_terminal_command + {"command":"sleep 8"}），好看的标题（Execute `sleep 8`）有时要等它跑完才补上，
// 所以认得出参数的自己拼一句
func grokToolTitle(dir string) string {
	lines, _ := tailLines(filepath.Join(dir, "updates.jsonl"), 128<<10)
	var order []string
	titles := map[string]string{}
	lastCmd := "" // 最近跑的那条命令：命令转到后台以后，grok 是用另一个工具等它跑完的
	for _, line := range lines {
		if !bytes.Contains(line, []byte(`"tool_call`)) {
			continue
		}
		var l struct {
			Params struct {
				Update acpUpdate `json:"update"`
			} `json:"params"`
		}
		if json.Unmarshal(line, &l) != nil || l.Params.Update.ToolCallID == "" {
			continue
		}
		u := &l.Params.Update
		if u.Status == "completed" || u.Status == "failed" {
			delete(titles, u.ToolCallID)
			continue
		}
		if _, ok := titles[u.ToolCallID]; !ok {
			order = append(order, u.ToolCallID)
		}
		var in struct {
			Command string `json:"command"`
			File    string `json:"file_path"`
			Path    string `json:"path"`
		}
		_ = json.Unmarshal(u.RawInput, &in)
		switch file := cmp.Or(in.File, in.Path); {
		case in.Command != "":
			lastCmd = in.Command
			titles[u.ToolCallID] = "运行 " + in.Command
		case u.Title == "get_command_or_subagent_output":
			titles[u.ToolCallID] = "等后台任务跑完"
			if lastCmd != "" {
				titles[u.ToolCallID] = "运行 " + lastCmd
			}
		case file != "" && u.Title != "":
			titles[u.ToolCallID] = strings.Fields(u.Title)[0] + " " + filepath.Base(file)
		case u.Title != "":
			titles[u.ToolCallID] = u.Title
		}
	}
	for i := len(order) - 1; i >= 0; i-- {
		if t, ok := titles[order[i]]; ok {
			return oneLine(t, 100)
		}
	}
	return ""
}

func (s *Server) probeGrok(pid int, t *TmuxSession) (agentProbe, bool) {
	id, cwd, ok := s.grokActive(pid)
	if !ok {
		return agentProbe{}, false
	}
	dir := s.grokSessionDir(id)
	if dir == "" {
		return agentProbe{}, false
	}
	meta := s.grokMeta(dir)
	live := parseGrokLive(tailLines(filepath.Join(dir, "events.jsonl"), grokTail))
	p := agentProbe{Title: meta.title, Health: &AgentHealth{Level: "ok"}}
	p.scanInfo = scanInfo{Agent: agentGrok, Pid: pid, SessionID: id, Cwd: cmp.Or(meta.cwd, cwd)}
	h := p.Health
	h.Model = strings.TrimSpace(meta.model + " " + meta.effort)
	var signals struct {
		Context int `json:"contextWindowUsage"`
	}
	if data, err := os.ReadFile(filepath.Join(dir, "signals.json")); err == nil && json.Unmarshal(data, &signals) == nil {
		h.Context = signals.Context
	}
	switch {
	case live.open && live.asking != "":
		p.Status = "waiting"
		p.Detail = "在终端里等你批准 " + live.asking
	case live.open:
		p.Status = "busy"
		switch live.phase {
		case "tool_execution", "permission_prompt":
			tool := cmp.Or(live.lastTool, "工具")
			if len(live.tools) > 0 {
				tool = live.tools[len(live.tools)-1]
			}
			p.Activity, p.Doing = "tool:"+tool, cmp.Or(grokToolTitle(dir), "运行 "+tool)
		case "streaming_text":
			p.Activity, p.Doing = "text", "正在回复"
		default:
			p.Activity, p.Doing = "thinking", "思考中"
			if wait := time.Since(time.UnixMilli(live.phaseAt)); live.phase == "waiting_for_model" && live.phaseAt > 0 && wait > stalledAfter {
				h.note("warn", fmt.Sprintf("等模型响应已经 %d 分钟了", int(wait.Minutes())))
			}
		}
	case live.outcome != "" && live.outcome != "completed" && live.outcome != "interrupted" && live.outcome != "cancelled":
		p.Status = "error"
		p.Detail = "上一轮没跑完：" + live.outcome
	default:
		p.Status = "idle"
		p.Detail = meta.lastTurn
	}
	p.finish(t)
	return p, true
}
