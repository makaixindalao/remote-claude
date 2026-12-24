package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// tmux 里的 omp（Oh My Pi）：先找进程对应的会话文件（打开的文件描述符 > 上一遍已绑定的 prev >
// 命令行 --resume/--session-id > 同目录下进程启动后动过的最新一份），再读文件尾部的实时状态并结合窗格判断弹窗与状态栏。

type ompHeld struct {
	mu sync.Mutex
	m  map[int]ompHeldEntry
}

type ompHeldEntry struct {
	path string
	at   time.Time
}

var ompHolds = ompHeld{m: map[int]ompHeldEntry{}}

const ompHeldTTL = 4 * time.Second

// ompOpenFileOf：进程 pid 当前打开着的 omp 主会话 jsonl 路径（4 秒缓存，仿 agyHolds）
func (s *Server) ompOpenFileOf(pid int) string {
	if pid <= 0 {
		return ""
	}
	ompHolds.mu.Lock()
	e, ok := ompHolds.m[pid]
	ompHolds.mu.Unlock()
	if ok && time.Since(e.at) < ompHeldTTL {
		return e.path
	}
	root := s.ompSessionsDir()
	var prefixes []string
	if root != "" {
		c := filepath.Clean(root)
		prefixes = append(prefixes, c+string(filepath.Separator))
		if real := ompRealPath(c); real != c {
			prefixes = append(prefixes, real+string(filepath.Separator))
		}
	}
	var found string
	if len(prefixes) > 0 {
		files := procFiles(pid, []string{filepath.Clean(root)}, func(p string) bool {
			if !strings.HasSuffix(p, ".jsonl") || strings.HasPrefix(filepath.Base(p), ".") {
				return false
			}
			for _, pref := range prefixes {
				if rel, ok := strings.CutPrefix(p, pref); ok {
					// 主会话位于 <sessionsDir>/<encoded-cwd>/<file>.jsonl（恰有一层目录），排除子目录里的子代理文件
					if strings.Count(rel, string(filepath.Separator)) == 1 {
						return true
					}
				}
			}
			return false
		})
		if len(files) > 0 {
			found = files[0]
		}
	}
	e = ompHeldEntry{path: found, at: time.Now()}
	ompHolds.mu.Lock()
	ompHolds.m[pid] = e
	for p, old := range ompHolds.m {
		if time.Since(old.at) > time.Minute {
			delete(ompHolds.m, p)
		}
	}
	ompHolds.mu.Unlock()
	return e.path
}

// ompArgsSessionHint：从命令行提取 --resume / -r / --session / --session-id 的值
func ompArgsSessionHint(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		for _, flag := range []string{"--resume=", "-r=", "--session=", "--session-id="} {
			if v, ok := strings.CutPrefix(a, flag); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		switch a {
		case "--resume", "-r", "--session", "--session-id":
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				return strings.TrimSpace(args[i+1])
			}
		}
	}
	return ""
}

// ompArgsSettings：从命令行提取 --yolo / --auto-approve / --approval-mode / --model / --thinking
func ompArgsSettings(args []string) (model, effort, mode string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--yolo" || a == "--auto-approve":
			mode = "yolo"
		case strings.HasPrefix(a, "--approval-mode="):
			mode = strings.TrimSpace(strings.TrimPrefix(a, "--approval-mode="))
		case a == "--approval-mode" && i+1 < len(args):
			i++
			mode = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--model="):
			model = strings.TrimSpace(strings.TrimPrefix(a, "--model="))
		case (a == "--model" || a == "-m") && i+1 < len(args):
			i++
			model = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--thinking="):
			effort = strings.TrimSpace(strings.TrimPrefix(a, "--thinking="))
		case a == "--thinking" && i+1 < len(args):
			i++
			effort = strings.TrimSpace(args[i])
		}
	}
	if !modelRe.MatchString(model) {
		model = ""
	}
	if !effortRe.MatchString(effort) {
		effort = ""
	}
	if !validOmpMode(mode) {
		mode = ""
	}
	return model, effort, mode
}

// ompFileOf：按优先级找进程 pid 对应的 omp 会话文件：
//  1. 进程当前打开的 FD（procFiles，4 秒缓存；最权威真值，立即感知 /new 或 /resume 切换）
//  2. 上一遍已绑定的 prev 会话（只要文件仍在且未被占用，绝不被同目录的其它并发会话劫持）
//  3. 仅在 prev == "" 时查命令行 --resume / -r / --session / --session-id
//  4. 兜底：仅在 prev == "" 且命令行未匹配到会话文件时，找同目录（解开软链比对）里、进程启动后动过的最新一份未占用文件
func (s *Server) ompFileOf(pid int, cwd, prev string, held map[string]bool) (ompFile, bool) {
	args := procArgs(pid)
	if cwd == "" && pid > 0 {
		cwd, _ = procCwd(pid)
	}
	started := int64(0)
	if pid > 0 {
		started = procStartMs(pid)
	}
	return s.ompFileOfWith(pid, args, cwd, started, prev, held)
}

func (s *Server) ompFileOfWith(pid int, args []string, cwd string, started int64, prev string, held map[string]bool) (ompFile, bool) {
	free := func(f ompFile) bool {
		if f.path == "" {
			return false
		}
		if held[f.id] || held[strings.ToLower(f.id)] || held[f.path] {
			return false
		}
		return true
	}
	files := s.ompAll()
	matchPath := func(target string) (ompFile, bool) {
		realTarget := ompRealPath(target)
		for _, f := range files {
			if (f.path == target || ompRealPath(f.path) == realTarget) && free(f) {
				return f, true
			}
		}
		// 刚新建还没进 2 秒索引缓存的文件：直接 stat 读头
		if fi, err := os.Stat(target); err == nil && fi.Mode().IsRegular() {
			f := ompFile{path: target, mtime: fi.ModTime().UnixMilli(), size: fi.Size()}
			readOmpMeta(&f, fi.ModTime().UnixNano(), fi.Size())
			if !f.skip && free(f) {
				return f, true
			}
		}
		return ompFile{}, false
	}

	// 1. 进程打开的文件描述符（最权威真值：实时感知 /new 与 /resume）
	if pid > 0 {
		if fdPath := s.ompOpenFileOf(pid); fdPath != "" {
			if f, ok := matchPath(fdPath); ok {
				return f, true
			}
		}
	}

	// 2. 已绑定的 prev 会话：open-FD 未命中时优先保留，绝不被同目录其它并发会话劫持
	if prev != "" {
		if f, ok := s.ompByID(prev); ok && free(f) {
			return f, true
		}
		if strings.ContainsRune(prev, filepath.Separator) || strings.HasSuffix(prev, ".jsonl") {
			if f, ok := matchPath(prev); ok {
				return f, true
			}
		}
		return ompFile{}, false
	}

	// 3. 命令行 --resume / -r / --session / --session-id（仅在 prev == "" 时采信）
	if hint := ompArgsSessionHint(args); hint != "" {
		var argFile ompFile
		var foundArg bool
		if strings.ContainsAny(hint, "/"+string(filepath.Separator)) || strings.HasSuffix(hint, ".jsonl") {
			argFile, foundArg = matchPath(hint)
		} else {
			if f, ok := s.ompByID(hint); ok && free(f) {
				argFile, foundArg = f, true
			} else {
				// 前缀匹配（如短 ID）
				low := strings.ToLower(hint)
				for _, f := range files {
					if strings.HasPrefix(strings.ToLower(f.id), low) && free(f) && f.mtime >= argFile.mtime {
						argFile, foundArg = f, true
					}
				}
			}
		}
		if foundArg {
			return argFile, true
		}
	}

	// 4. 兜底：仅在 prev == "" 且 CLI 参数未匹配到会话文件时，找同目录、进程启动后修改过的最新一份未占用文件
	if cwd == "" {
		return ompFile{}, false
	}
	realCwd := ompRealPath(cwd)
	var best ompFile
	for _, f := range files {
		if !free(f) {
			continue
		}
		if f.cwd != cwd && ompRealPath(f.cwd) != realCwd {
			continue
		}
		if started > 0 && f.mtime < started-2000 {
			continue
		}
		if best.path == "" || f.mtime > best.mtime {
			best = f
		}
	}
	return best, best.path != ""
}

// ---- 实时状态（读尾部 1MB） ----

type ompLive struct {
	open       bool
	calls      []ompCall
	kind       string // thinking | text
	lastMsg    string
	errMsg     string
	abort      bool
	fail       *codexFailure
	worked     bool
	turnAt     int64
	model      string
	effort     string
	mode       string
	settingsAt int64
	ctxUsed    int
	ctxMax     int
}

type ompLiveCache struct {
	mu sync.Mutex
	m  map[string]cachedOmpLive
}

type cachedOmpLive struct {
	size, mtime int64
	live        ompLive
	truncOpen   bool
}

var ompLives = ompLiveCache{m: map[string]cachedOmpLive{}}

const (
	ompTail      = 1 << 20
	ompTailLarge = 8 << 20
)

// readOmpLive：按 (size, mtime) 缓存读取 omp 会话文件活动分支的实时状态。
// 按 resolveSessionLeafId + parentId 重建活动分支（叶节点落在 1MB 尾部之外时回退全量读取），
// 避免非活动兄弟分支上的报错或未结束工具调用误报 busy / 触发自动重试。
func readOmpLive(path string) ompLive {
	fi, err := os.Stat(path)
	if err != nil {
		return ompLive{}
	}
	fresh := time.Since(fi.ModTime()) < agentStale
	ompLives.mu.Lock()
	if c, ok := ompLives.m[path]; ok && c.size == fi.Size() && c.mtime == fi.ModTime().UnixNano() && (!c.truncOpen || fresh) {
		ompLives.mu.Unlock()
		return c.live
	}
	ompLives.mu.Unlock()

	lines, truncated := tailLines(path, ompTail)
	rawEntries := parseOmpRawLines(lines)
	if truncated && len(rawEntries) == 0 {
		lines, truncated = tailLines(path, ompTailLarge)
		rawEntries = parseOmpRawLines(lines)
	}

	var live ompLive
	truncOpen := false
	if len(rawEntries) == 0 {
		if truncated && fresh {
			live.open = true
			truncOpen = true
		}
	} else {
		active, needFull := selectOmpLiveBranch(rawEntries, truncated)
		if needFull {
			if fullEntries, err := readOmpAllRawEntries(path); err == nil {
				rawEntries = fullEntries
				truncated = false
				active, _ = selectOmpLiveBranch(rawEntries, false)
			}
		}
		initOpen := truncated && fresh && len(active) > 0
		live, truncOpen = parseOmpLiveEntries(active, initOpen)
	}

	ompLives.mu.Lock()
	if len(ompLives.m) > 200 {
		ompLives.m = map[string]cachedOmpLive{}
	}
	ompLives.m[path] = cachedOmpLive{size: fi.Size(), mtime: fi.ModTime().UnixNano(), live: live, truncOpen: truncOpen}
	ompLives.mu.Unlock()
	return live
}

func selectOmpLiveBranch(entries []ompRawEntry, truncated bool) (active []ompRawEntry, needFull bool) {
	var nonHeader []*ompRawEntry
	byID := map[string]int{}
	for i := range entries {
		e := &entries[i]
		if e.Type == "title" || e.Type == "session" {
			continue
		}
		nonHeader = append(nonHeader, e)
		if e.ID != "" {
			byID[e.ID] = i
		}
	}
	if len(nonHeader) == 0 {
		return nil, false
	}
	last := nonHeader[len(nonHeader)-1]
	_, lastExplicit := last.activeLeafSpec()
	if len(byID) == 0 && !lastExplicit {
		return entries, false
	}
	if truncated {
		leaf, ok := sessionEntryLeafId(last)
		if !ok {
			if lastExplicit {
				// 显式 activeLeafId: null → 空分支
				return nil, false
			}
			if lastSelfSelectedLeafId(nonHeader) == "" {
				return nil, true
			}
		} else if leaf != last.ID {
			if _, inTail := byID[leaf]; !inTail {
				// activeLeafId 指向 1MB 尾部之外的节点，回退全量读取
				return nil, true
			}
		}
	}
	active = ompSelectActiveBranch(entries)
	if truncated && len(active) > 0 {
		// 尾部截断时，若活动分支在尾部中不含任何消息且首节点还有更早父节点，回退全量读取
		hasMsg := false
		firstParent := ""
		for i := range active {
			if active[i].Type == "message" {
				hasMsg = true
				break
			}
			if firstParent == "" && active[i].ParentID != "" {
				firstParent = active[i].ParentID
			}
		}
		if !hasMsg && firstParent != "" {
			return nil, true
		}
	}
	return active, false
}

func parseOmpLiveEntries(entries []ompRawEntry, initOpen bool) (ompLive, bool) {
	live := ompLive{open: initOpen}
	sawTurnState := false
	peak := 0
	for i := range entries {
		e := &entries[i]
		_, ms := ompParseTimestamp(e.Timestamp)
		switch e.Type {
		case "model_change":
			if m := ompModelName(e.Provider, cmp.Or(e.ModelID, e.Model)); m != "" {
				live.model = m
				if ms > 0 {
					live.settingsAt = max(live.settingsAt, ms)
				}
			}
		case "thinking_level_change":
			if tl := ompThinkingLevel(e.ThinkingLevel); tl != "" {
				live.effort = tl
				if ms > 0 {
					live.settingsAt = max(live.settingsAt, ms)
				}
			}
		case "mode_change":
			if m := cmp.Or(strings.TrimSpace(e.Mode), strings.TrimSpace(e.ApprovalMode)); m != "" {
				live.mode = m
				if ms > 0 {
					live.settingsAt = max(live.settingsAt, ms)
				}
			}
		case "compaction":
			live.ctxUsed = 0
		case "message":
			if e.Synthetic {
				continue
			}
			var msg ompMessage
			if json.Unmarshal(e.Message, &msg) != nil {
				continue
			}
			if ms == 0 {
				_, ms = ompParseTimestamp(msg.Timestamp)
			}
			switch msg.Role {
			case "user":
				if msg.Synthetic {
					continue
				}
				sawTurnState = true
				if !msg.Steering {
					live.open = true
					live.calls = nil
					live.kind = "thinking"
					live.lastMsg = ""
					live.errMsg = ""
					live.abort = false
					live.fail = nil
					live.worked = false
					live.turnAt = ms
				} else {
					live.open = true
				}
			case "assistant":
				if m := ompModelName(msg.Provider, msg.Model); m != "" {
					live.model = m
					if ms > 0 {
						live.settingsAt = max(live.settingsAt, ms)
					}
				}
				if u := msg.Usage; u != nil {
					tok := u.Input + u.CacheRead + u.CacheWrite
					if tok == 0 {
						tok = u.TotalTokens
					}
					if tok > 0 {
						peak = max(peak, tok)
						live.ctxUsed = tok
						live.ctxMax = ompContextWindow(live.model, tok, peak)
					}
				}
				var rawBlocks []ompContentBlock
				if json.Unmarshal(msg.Content, &rawBlocks) == nil {
					for _, b := range rawBlocks {
						switch b.Type {
						case "thinking":
							if strings.TrimSpace(cmp.Or(b.Thinking, b.Text)) != "" {
								live.kind = "thinking"
							}
						case "text":
							if strings.TrimSpace(b.Text) != "" {
								live.kind = "text"
								live.lastMsg = b.Text
								live.worked = true
							}
						case "toolCall", "tool_use":
							rawArgs := b.Arguments
							if len(rawArgs) == 0 {
								rawArgs = b.Input
							}
							n, input := ompTool(b.Name, rawArgs)
							live.calls = append(live.calls, ompCall{id: b.ID, name: n, desc: ompCallDesc(n, input)})
						}
					}
				} else if s := ompTextFromContent(msg.Content); strings.TrimSpace(s) != "" {
					live.kind = "text"
					live.lastMsg = s
					live.worked = true
				}
				switch msg.StopReason {
				case "toolUse":
					sawTurnState = true
					live.open = true
				case "stop", "length":
					sawTurnState = true
					live.open = false
					live.calls = nil
					live.errMsg = ""
					live.abort = false
					live.fail = nil
					live.turnAt = ms
				case "aborted":
					sawTurnState = true
					live.open = false
					live.calls = nil
					live.abort = true
					live.errMsg = ""
					live.fail = nil
					live.turnAt = ms
				case "error":
					sawTurnState = true
					live.open = false
					live.calls = nil
					live.abort = false
					live.errMsg = cmp.Or(strings.TrimSpace(msg.ErrorMessage), "未知错误")
					live.turnAt = ms
					live.fail = &codexFailure{msg: live.errMsg, at: ms, worked: live.worked}
				default:
					if len(live.calls) > 0 {
						sawTurnState = true
						live.open = true
					}
				}
			case "toolResult":
				sawTurnState = true
				live.calls = slices.DeleteFunc(live.calls, func(c ompCall) bool { return c.id == msg.ToolCallID })
				live.kind = "thinking"
				live.worked = true
				live.open = true
			}
		}
	}
	return live, initOpen && !sawTurnState && live.open
}

func (l *ompLive) doing() (activity, doing string) {
	if n := len(l.calls); n > 0 {
		c := l.calls[n-1]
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

// ---- 扫描 tmux 里的 omp ----

// probeOmp：扫 tmux 会话 t 里跑着的 omp 进程 pid
func (s *Server) probeOmp(pid int, t *TmuxSession, prev agentState, claimed map[string]bool) agentProbe {
	args := procArgs(pid)
	cwd, _ := procCwd(pid)
	started := int64(0)
	if pid > 0 {
		started = procStartMs(pid)
	}
	return s.probeOmpArgs(pid, args, cwd, started, t, prev, claimed)
}

func (s *Server) probeOmpArgs(pid int, args []string, cwd string, started int64, t *TmuxSession, prev agentState, claimed map[string]bool) agentProbe {
	cliModel, cliEffort, cliMode := ompArgsSettings(args)
	cwd = cmp.Or(cwd, prev.Cwd)

	held := map[string]bool{}
	if t != nil && s.status != nil {
		for id := range s.status.ompHeld(t.Name) {
			held[id] = true
		}
	}
	for k := range claimed {
		held[k] = true
	}
	prevID := ""
	if normAgent(prev.Agent) == agentOmp && prev.Pid == pid {
		prevID = prev.SessionID
	}

	p := agentProbe{Health: &AgentHealth{Level: "ok"}}
	p.scanInfo = scanInfo{
		Agent:  agentOmp,
		Pid:    pid,
		Cwd:    cwd,
		Status: "idle",
	}

	var live ompLive
	if f, ok := s.ompFileOfWith(pid, args, cwd, started, prevID, held); ok {
		if claimed != nil {
			claimed[f.path] = true
		}
		live = readOmpLive(f.path)
		p.Title = s.ompTitle(f.path)
		p.SessionID = f.id
		p.Cwd = cmp.Or(f.cwd, cwd)
		p.Transcript = f.path
		p.fail = live.fail
		p.turnAt = live.turnAt
		if live.ctxMax > 0 && live.ctxUsed > 0 {
			p.Health.Context = max(int(math.Round(float64(live.ctxUsed)*100/float64(live.ctxMax))), 1)
		}
		switch {
		case live.open:
			p.Status = "busy"
			p.Activity, p.Doing = live.doing()
		case live.errMsg != "":
			p.Status = "error"
			p.Detail = oneLine(live.errMsg, 180)
		default:
			p.Status = "idle"
			p.Detail = oneLine(live.lastMsg, 180)
		}
	}

	var fm, fe, fmode string
	if t != nil && t.Name != "" {
		if pane, err := s.capturePane(t.Name); err == nil {
			ready, dlg := ompScreen(pane)
			if dlg != nil {
				p.Status = "waiting"
				p.Doing = ""
				p.Detail = oneLine(cmp.Or(dlg.Question, dlg.Title, "要你选一项"), 160)
			} else if !ready && p.Status == "idle" && ompPaneRunning(pane) {
				p.Status = "busy"
				p.Activity, p.Doing = "thinking", "思考中"
			}
			fm, fe, fmode = ompFooter(pane)
		}
	}

	prevModel, prevEffort := "", ""
	if normAgent(prev.Agent) == agentOmp && (prev.Pid == 0 || pid == 0 || prev.Pid == pid) {
		prevModel, prevEffort = prev.Model, prev.Effort
	}

	// 优先级：JSONL 实时记录 > 窗格底栏实时显示 > 既有状态（防止半截底栏把网页切好的设置回退或清空）> 启动 CLI 参数
	p.Model = cmp.Or(live.model, fm, prevModel, cliModel)
	p.Effort = cmp.Or(live.effort, fe, prevEffort, cliEffort)
	p.Mode = cmp.Or(live.mode, fmode, cliMode)
	p.SettingsAt = live.settingsAt
	if p.SettingsAt == 0 {
		if fm != "" || fe != "" || fmode != "" {
			p.SettingsAt = time.Now().Add(-3 * time.Second).UnixMilli()
		} else if cliModel != "" || cliEffort != "" || cliMode != "" {
			// 仅来自不可变启动参数时用进程启动时刻作 SettingsAt：外部启动（prev.ModelAt == 0）可立即采纳，
			// 而网页 startChat / setOmpModel 的后续更新（ModelAt >= started）绝不会被回退。
			p.SettingsAt = cmp.Or(started, int64(1))
		}
	}

	p.Health.Model = strings.TrimSpace(p.Model + " " + p.Effort)
	if t != nil {
		p.finish(t)
	}
	return p
}

// rescanOmp：对话页开着时的单会话快扫（见 tmux_scan.go:rescan）
func (s *Server) rescanOmp(name string, a agentState) {
	if agent, _ := procAgent(a.Pid); agent != agentOmp {
		return
	}
	title, _ := s.paneTitle(name)
	t := &TmuxSession{Name: name, paneTitle: title}
	p := s.probeOmp(a.Pid, t, a, map[string]bool{})
	s.codexScanned(name, &p)
}

// ---- 瞬态错误自动重试分类 ----

var (
	ompHopelessRe   = regexp.MustCompile(`(?i)quota|usage limit|billing|insufficient[_ ](?:quota|funds|credits)|context[_ ]length|context window|maximum context|too many tokens|token limit|invalid[_ ]api[_ ]key|unauthorized|forbidden|authentication|unauthenticated|permission[_ ]denied|invalid[_ ]request|invalid[_ ]argument|bad request|content[_ ]policy|safety filter|\b(?:status|code|HTTP)\s*4(?:0[0134]|22)\b|\b40[0134]\b`)
	ompCapacityRe   = regexp.MustCompile(`(?i)overloaded|at capacity|no capacity|capacity[_ ]exhausted|high demand|high traffic|temporarily (?:unavailable|disabled)|\b529\b`)
	ompServerRe     = regexp.MustCompile(`(?i)\b50[0234]\b|\b(?:status|code|HTTP)\s*5\d\d\b|internal[_ ]server[_ ]error|server error|bad gateway|service unavailable|gateway timeout|\bUNAVAILABLE\b|\bINTERNAL\b`)
	ompConnLostRe   = regexp.MustCompile(`(?i)connection (?:lost|dropped|reset|refused|closed|terminated)|unexpected EOF|\bEOF\b|ECONNRESET|ETIMEDOUT|EPIPE|broken pipe|socket hang up|fetch failed|network (?:error|issue)|stream (?:ended|closed|interrupted|error|disconnected)|timed? ?out|deadline exceeded`)
	ompPlanOverload = codexRetryPlan("模型满载", "模型满载")
	ompPlanServer   = codexRetryPlan("服务端出错", "服务端出错")
	ompPlanLost     = codexRetryPlan("连接断了", "连接中断")
)

// ompPlan：判断 omp 这一轮报错是否属于可自动续接的瞬态错误（拒绝鉴权/400/额度/上下文超限）
func ompPlan(msg string) (retryPlan, bool) {
	if strings.TrimSpace(msg) == "" {
		return retryPlan{}, false
	}
	if ompHopelessRe.MatchString(msg) {
		return retryPlan{}, false
	}
	switch {
	case ompCapacityRe.MatchString(msg):
		return ompPlanOverload, true
	case ompServerRe.MatchString(msg):
		return ompPlanServer, true
	case ompConnLostRe.MatchString(msg):
		return ompPlanLost, true
	}
	return retryPlan{}, false
}
