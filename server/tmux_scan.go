package main

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 扫 tmux：不是 rcweb 起的 claude / codex / grok（Mac 上 scc 接的、手动在 tmux 里开的）没挂 hooks，
// 报不了状态。每次列 tmux 会话时顺着窗格的进程往下找，认出里面跑的是哪个 CLI，页面上自动列进「对话」。
//
//	claude  它自己在 <ClaudeDir>/sessions/<pid>.json 里记着会话 ID、目录和状态（busy / idle / waiting / shell），
//	        照着记进 statusStore（Scanned），之后和 rcweb 起的一样当网页对话用：看记录、往 TUI 里打字、切模型。
//	        只是没有 hooks：要批准的工具在 TUI 里问（对话页把那个选择列表显示成卡片），状态最多晚一个扫描周期
//	codex   读它的会话记录（tmux_agents.go），也记进 statusStore，一样当网页对话用（chat_codex.go）；rcweb 起的 codex 走的也是这条路
//	grok    读它的会话记录，只有状态，点进去是终端。认不出会话的 grok、没有那个文件的老 claude 只标出是哪个 CLI，
//	        活跃不活跃看终端最近有没有输出

// 终端这么久以内有过输出就算在干活（TUI 干活时转圈那一行每秒都在刷新）
const outputActive = 10 * time.Second

// procAgent：这个进程是不是某个 CLI。cli=true 但 agent 为空 = 是 CLI 但不算对话
// （claude rc / remote-control、--print），它底下的进程也不用再看
func procAgent(pid int) (agent string, cli bool) {
	return agentOfArgs(procComm(pid), procArgs(pid))
}

// wrapperScriptAgent：从 node / bun 运行的脚本路径精确识别 CLI（避免误把 /srv/opencode-ui/index.js、omp-tools 等项目脚本认成 CLI）
func wrapperScriptAgent(script string) string {
	p := filepath.ToSlash(strings.TrimSpace(script))
	if p == "" || strings.HasPrefix(p, "-") {
		return ""
	}
	base := filepath.Base(p)
	stem := base
	for _, ext := range []string{".js", ".mjs", ".cjs", ".ts"} {
		if trimmed, ok := strings.CutSuffix(stem, ext); ok {
			stem = trimmed
			break
		}
	}
	switch stem {
	case agentClaude, agentCodex, agentGrok, agentOmp, agentOpencode:
		return stem
	case "dsh-tui", "dst", "dsh":
		return agentDsh
	}
	// 仅在 node_modules 目录下按精确包名段识别（例如 .../node_modules/@oh-my-pi/pi-coding-agent/...）
	if idx := strings.Index(p, "/node_modules/"); idx >= 0 {
		segs := strings.Split(p[idx+len("/node_modules/"):], "/")
		for i, seg := range segs {
			switch seg {
			case "@oh-my-pi", "oh-my-pi", "pi-coding-agent":
				return agentOmp
			case "opencode", "opencode-ai":
				return agentOpencode
			case "@deepseek-harness-tui", "dsh-tui":
				return agentDsh
			case "@deepseek-ai":
				if i+1 < len(segs) && segs[i+1] == "dsh" {
					return agentDsh
				}
			case "@openai":
				if i+1 < len(segs) && segs[i+1] == "codex" {
					return agentCodex
				}
			case "codex":
				return agentCodex
			case "@anthropic-ai":
				if i+1 < len(segs) && (segs[i+1] == "claude-code" || segs[i+1] == "claude") {
					return agentClaude
				}
			case "grok":
				return agentGrok
			}
		}
	}
	return ""
}

// firstPositionalArg：跳过已知选项及其参数值，取出第一个位置参数（子命令）
func firstPositionalArg(args []string, valueFlags map[string]bool) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		if strings.HasPrefix(a, "-") {
			if strings.Contains(a, "=") {
				continue
			}
			if valueFlags[a] {
				i++
			}
			continue
		}
		return a
	}
	return ""
}

var ompValueFlags = map[string]bool{
	"-m": true, "--model": true, "--thinking": true, "--approval-mode": true, "--mode": true,
	"-r": true, "--resume": true, "--session": true, "--session-dir": true, "--tools": true,
	"--provider": true, "--api-key": true, "--system-prompt": true, "--append-system-prompt": true,
	"--output-schema": true, "--export": true, "--max-cost": true, "--max-turns": true,
	"-C": true, "--cwd": true, "--dir": true, "--config": true, "-e": true, "--extension": true,
	"--skill": true, "--models": true, "--smol": true, "--slow": true, "--plan": true,
}

var opencodeValueFlags = map[string]bool{
	"--server": true, "-s": true, "--session": true, "-p": true, "--prompt": true,
	"--completions": true, "--log-level": true, "-m": true, "--model": true,
	"--agent": true, "--variant": true, "--dir": true, "--title": true,
	"--port": true, "--hostname": true, "-f": true, "--file": true, "--format": true,
}

func agentOfArgs(comm string, args []string) (agent string, cli bool) {
	if len(args) == 0 {
		return "", false
	}
	names := []string{cliName(comm), cliName(filepath.Base(args[0]))}
	rest := args[1:]
	// npm / bun 装的是 node / bun 跑脚本：按脚本基名或 node_modules 包名精确识别
	if n := names[1]; (n == "node" || n == "bun") && len(rest) > 0 {
		if a := wrapperScriptAgent(rest[0]); a != "" {
			names = append(names, a)
		}
		rest = rest[1:]
	}
	for _, n := range names {
		if n == "dsh-tui" || n == "dst" {
			agent = agentDsh
			break
		}
		if validAgent(n) {
			agent = n
			break
		}
	}
	if agent == "" {
		return "", false
	}
	if agent == agentClaude {
		if len(rest) > 0 && (rest[0] == "rc" || rest[0] == "remote-control") {
			return "", true
		}
		for _, a := range rest {
			if a == "-p" || a == "--print" {
				return "", true
			}
		}
	}
	// codex 的常驻服务（TUI 背后那个 app-server）不是对话
	if agent == agentCodex && len(rest) > 0 && (rest[0] == "app-server" || rest[0] == "mcp-server") {
		return "", true
	}
	// agy 的子命令（acp 服务、remote-control、装插件……）和 -p 都不是对话；只有不带子命令的 TUI 是
	if agent == agentAgy {
		for i, a := range rest {
			if a == "-p" || a == "--print" || a == "--prompt" || strings.HasPrefix(a, "--print=") {
				return "", true
			}
			if i == 0 && !strings.HasPrefix(a, "-") {
				return "", true
			}
		}
	}
	// omp 的非交互模式（--print / -p / --mode json|rpc|acp|text / --export）与管理子命令不是 TUI 对话
	if agent == agentOmp {
		for i, a := range rest {
			if a == "-p" || a == "--print" || a == "--export" || a == "--version" || a == "-v" || a == "--help" || a == "-h" {
				return "", true
			}
			if v, ok := strings.CutPrefix(a, "--mode="); ok {
				if v != "interactive" && v != "tui" {
					return "", true
				}
			} else if a == "--mode" && i+1 < len(rest) {
				if v := rest[i+1]; v != "interactive" && v != "tui" {
					return "", true
				}
			}
		}
		switch firstPositionalArg(rest, ompValueFlags) {
		case "update", "gc", "setup", "config", "stats", "ssh", "plugin", "ext", "skill", "mcp", "login", "logout", "auth", "help":
			return "", true
		}
	}
	// opencode 的非交互子命令（run / serve / acp / api / models / session / service / debug …）不是 TUI 对话；mini 是极简 TUI
	if agent == agentOpencode {
		for _, a := range rest {
			if a == "--version" || a == "-v" || a == "--help" || a == "-h" || a == "--completions" || strings.HasPrefix(a, "--completions=") {
				return "", true
			}
		}
		switch firstPositionalArg(rest, opencodeValueFlags) {
		case "run", "serve", "acp", "api", "debug", "auth", "mcp", "plugin", "models", "stats",
			"session", "service", "reload", "machine", "pair", "upgrade", "update", "uninstall":
			return "", true
		}
	}
	// dsh / dsh-tui：acp / headless / web 等非 TUI profile 与管理子命令不算终端 TUI 对话
	if agent == agentDsh {
		for i, a := range rest {
			if a == "-p" || a == "--print" || a == "--version" || a == "-V" || a == "-v" || a == "--help" || a == "-h" ||
				a == "--dump-config" || a == "--dump-config-schema" || a == "--dump-default-config" {
				return "", true
			}
			if v, ok := strings.CutPrefix(a, "--profile="); ok {
				if v != "dsh-tui" && v != "tui" {
					return "", true
				}
			} else if a == "--profile" && i+1 < len(rest) {
				if v := rest[i+1]; v != "dsh-tui" && v != "tui" {
					return "", true
				}
			}
		}
		if len(rest) > 0 {
			switch rest[0] {
			case "acp", "headless", "web", "run", "cli", "plugin", "update", "migrate", "doctor", "safe", "version", "help":
				return "", true
			}
		}
	}
	return agent, true
}

// paneAgent：窗格里跑的是哪个 CLI、进程号多少。从窗格的进程一层层往下找（scc 是 shell 里起的 claude，
// rcweb 是直接起的），先找到的算数；找到 CLI 就不再往它底下看（claude 自己会起 codex / grok 当工具用）
func paneAgent(pid int) (string, int) {
	queue := []int{pid}
	for depth := 0; depth < 4 && len(queue) > 0; depth++ {
		var next []int
		for _, p := range queue {
			agent, cli := procAgent(p)
			if agent != "" {
				return agent, p
			}
			if cli {
				continue
			}
			kids, _ := procChildren(p)
			next = append(next, kids...)
		}
		queue = next[:min(len(next), 64)]
	}
	return "", 0
}

// claudeProc：claude 自己写的 <ClaudeDir>/sessions/<pid>.json 里用得到的几项
type claudeProc struct {
	Pid        int    `json:"pid"`
	SessionID  string `json:"sessionId"`
	Cwd        string `json:"cwd"`
	Kind       string `json:"kind"`       // interactive = TUI
	Status     string `json:"status"`     // busy / idle / waiting / shell（这一轮完了，后台的命令、监视还在跑）
	WaitingFor string `json:"waitingFor"` // waiting 时在等什么
	ProcStart  string `json:"procStart"`  // 进程的启动时间：进程号被别的进程重用了就对不上

	model string // 命令行上的 --model（没带就是空的 = 用默认的）
}

func (s *Server) claudeProc(pid int) (claudeProc, bool) {
	var c claudeProc
	file := filepath.Join(s.claudeDir(), "sessions", strconv.Itoa(pid)+".json")
	data, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(data, &c) != nil {
		return c, false
	}
	if !sessionIDRe.MatchString(c.SessionID) || !filepath.IsAbs(c.Cwd) || (c.Kind != "" && c.Kind != "interactive") {
		return c, false
	}
	if c.ProcStart != "" && !procStartMatches(pid, c.ProcStart, file) {
		return c, false
	}
	c.Pid, c.Cwd = pid, nativePath(c.Cwd)
	args := procArgs(pid)
	for i, a := range args {
		if v, ok := strings.CutPrefix(a, "--model="); ok {
			c.model = v
		} else if a == "--model" && i+1 < len(args) {
			c.model = args[i+1]
		}
	}
	if !modelRe.MatchString(c.model) {
		c.model = ""
	}
	return c, true
}

// scanInfo：扫到的一个 CLI 现在的样子。三种 CLI 各有各的来源：claude 是它自己的 sessions/<pid>.json（上面），
// codex / grok 是它们的会话记录（tmux_agents.go）
type scanInfo struct {
	Agent     string
	Pid       int
	SessionID string
	Cwd       string
	Status    string // busy / waiting / shell（这一轮完了，后台还有活）/ idle / error
	Activity  string // busy：thinking / text / tool:<名字>
	Detail    string // waiting：在等什么；error：出错原因；idle：最后一句回复
	Model     string // claude：命令行上的 --model；codex：会话记录里现在用的

	// codex：会话文件在哪、会话记录里现在的 effort 和权限预设，以及这几项是哪一刻的（毫秒）
	Transcript string
	Effort     string
	Mode       string
	SettingsAt int64

	retrying bool // codex：这一轮出错停了，正替它自动续接（auto_retry.go 的 codexRetry），「出错了」先不通知
	resumed  bool // codex：替它续接的那一轮做完了。两遍扫之间就做完的，上一遍记的还是「出错了」，也照样报「做完了」
}

// scanAgents：给没挂 hooks 的 tmux 会话认 CLI，认出了会话的记进 statusStore（之后 sync 会把状态填回列表）。
// codex 一律记：还没说过话、没有会话文件的也是个能发消息的网页对话。认出是哪个 CLI、但找不到它的会话的
// （没有 sessions 文件的老 claude、active_sessions.json 里没有的 grok），只在这份列表上标 Agent，grok 按终端输出算个 running / idle
func (s *Server) scanAgents(list []TmuxSession) {
	now := time.Now().UnixMilli()
	claimed := map[string]bool{} // 这一遍里已经对上某个窗格的 codex 会话文件
	for i := range list {
		t := &list[i]
		a, known := s.status.get(t.Name)
		if known && !a.Scanned {
			continue // hooks 报着的
		}
		if isNativeVia(t.Via) {
			continue // 原生协议对话（ACP / stream / app-server）状态由驱动实时维护，无需扫描进程
		}
		if t.Via == viaOrcaChat {
			s.scanOrcaChat(t, a, known) // Orca 的对话（orca_chat.go）：t.pid 就是 claude 本身，没在跑是 0
			continue
		}
		agent, pid := "", 0
		if t.Name != rcSession && !t.dead && t.pid > 0 {
			agent, pid = paneAgent(t.pid)
		}
		switch agent {
		case agentClaude:
			if c, ok := s.claudeProc(pid); ok {
				s.adoptClaude(t.Name, a, known, c)
				continue
			}
			if known && a.Pid == pid && normAgent(a.Agent) == agentClaude {
				continue // 还是那个 claude，只是这一下没读成它的文件（正在改写）：下一轮再看
			}
		case agentCodex:
			// 还没说过话的 codex 没有会话文件，也照样记下来：它是个能发消息的网页对话
			p := s.probeCodex(pid, t, a, claimed)
			s.codexScanned(t.Name, &p)
			t.Doing, t.Health = p.Doing, p.Health
			continue
		case agentGrok:
			if p, ok := s.probeGrok(pid, t); ok {
				s.status.scanned(t.Name, p.scanInfo, p.Title)
				t.Doing, t.Health = p.Doing, p.Health
				continue
			}
		case agentAgy:
			// 和 codex 一样，还没说过话（没有会话库）的也记下来：它是个能发消息的网页对话
			p := s.probeAgy(pid, t, a)
			s.codexScanned(t.Name, &p) // 出错停了的和 codex 一样排上自动续接
			t.Doing, t.Health = p.Doing, p.Health
			continue
		case agentOmp:
			p := s.probeOmp(pid, t, a, claimed)
			s.codexScanned(t.Name, &p)
			t.Doing, t.Health = p.Doing, p.Health
			continue
		case agentOpencode:
			p := s.probeOpencode(pid, t, a, claimed)
			s.codexScanned(t.Name, &p)
			t.Doing, t.Health = p.Doing, p.Health
			continue
		case agentDsh:
			p := s.probeDshTui(pid, t, a)
			s.status.scanned(t.Name, p.scanInfo, p.Title)
			t.Doing, t.Health = p.Doing, p.Health
			continue
		}
		if known {
			s.status.dropScanned(t.Name) // 原来认出来的那个退出了，窗格里换了别的
		}
		if agent == "" {
			continue
		}
		t.Agent = agent
		if agent != agentClaude {
			t.Status = "idle"
			if now-t.Output < outputActive.Milliseconds() {
				t.Status = "running"
			}
		}
	}
}

// adoptClaude：按 claude 自己记的状态更新。后台还有活的两种情况都归成 shell（后台运行中）：
// 它记的就是 shell（后台的命令、监视在跑）；记的是 busy、但会话文件里这一轮已经收尾了（后台的子代理在跑）——
// 这两种主对话都是空着等你的。真在跑的，在干嘛（跑哪个工具 / 正在回复 / 思考中）也是从会话文件里看出来的：
// claude 自己只记 busy，不看的话一轮跑上一个多小时，页面上从头到尾都写着「思考中」
func (s *Server) adoptClaude(name string, a agentState, known bool, c claudeProc) {
	activity := ""
	if c.Status == "busy" && s.chats != nil {
		open, doing := s.chats.turnOpen(name, agentState{SessionID: c.SessionID, Cwd: c.Cwd})
		if !open {
			c.Status = "shell"
		}
		activity = doing
	}
	title := ""
	if !known || a.Title == "" || a.SessionID != c.SessionID {
		title = s.sessionTitle(agentState{SessionID: c.SessionID, Cwd: c.Cwd})
	}
	info := scanInfo{Agent: agentClaude, Pid: c.Pid, SessionID: c.SessionID, Cwd: c.Cwd, Status: c.Status, Activity: activity, Model: c.model}
	if c.Status == "waiting" {
		info.Detail = waitingText(c.WaitingFor)
	}
	s.status.scanned(name, info, title)
}

// claude 记的 waitingFor 是英文短语，换成页面上的说法；不认识的原样。只说在等什么，不说去哪处理：
// 认得出来的对话框网页上直接能选（tui_dialog.go），认不出来的对话页自己会提示去终端
var waitingFor = map[string]string{
	"permission prompt": "权限确认",
	"sandbox request":   "沙箱权限确认",
	"input needed":      "有问题要你回答",
	"dialog open":       "有个对话框开着",
	"goal proposal":     "目标要你确认",
}

func waitingText(what string) string {
	return cmp.Or(waitingFor[what], oneLine(what, 80))
}

// rescan：对话页开着时扫勤一点（chat.go 的 follow），只重看这一个，不用再把 tmux 会话列一遍
func (s *Server) rescan(name string) {
	a, ok := s.status.chat(name)
	if !ok || !a.Scanned {
		return
	}
	if normAgent(a.Agent) == agentAgy {
		// Orca 里的 agy 对话没有进程号可认（底下的 agy acp 归 Orca 管）：看会话库
		if o, ok := s.orca.chat(name); ok && o.Agent == agentAgy {
			p := s.probeOrcaAgy(o, &TmuxSession{Name: name, Output: o.Output})
			s.codexScanned(name, &p)
			return
		}
	}
	if a.Pid <= 0 {
		return
	}
	if normAgent(a.Agent) == agentCodex {
		s.rescanCodex(name, a)
		return
	}
	if normAgent(a.Agent) == agentAgy {
		if agent, _ := procAgent(a.Pid); agent == agentAgy {
			p := s.probeAgy(a.Pid, &TmuxSession{Name: name}, a)
			s.codexScanned(name, &p)
		}
		return
	}
	if normAgent(a.Agent) == agentOmp {
		s.rescanOmp(name, a)
		return
	}
	if normAgent(a.Agent) == agentOpencode {
		s.rescanOpencode(name, a)
		return
	}
	if c, ok := s.claudeProc(a.Pid); ok {
		if o, ok := s.orca.chat(name); ok {
			orcaBackground(o, &c)
		}
		s.adoptClaude(name, a, true, c)
	}
}

// rescanCodex：已经认了会话文件的只重读它的最后一截；还没认到的（刚起、还没说话）再认一次
func (s *Server) rescanCodex(name string, a agentState) {
	if agent, _ := procAgent(a.Pid); agent != agentCodex {
		return // 进程换了：等下一遍完整的扫描
	}
	title, _ := s.paneTitle(name)
	t := &TmuxSession{Name: name, paneTitle: title}
	p := s.probeCodex(a.Pid, t, a, map[string]bool{})
	s.codexScanned(name, &p)
}

// codexScanned：扫到的 codex / agy 记进状态之前先过一遍自动续接（出错停了的排上重试，见 auto_retry.go 的 codexRetry）
func (s *Server) codexScanned(name string, p *agentProbe) {
	if s.chats != nil {
		p.retrying = s.chats.codexRetry(name, p)
	}
	s.status.scanned(name, p.scanInfo, p.Title)
}

// scanned：没挂 hooks 的 CLI 按扫到的记一笔；状态变了该发的通知照发（刚认出来时已经是这样的不算）。
// 挂着 hooks 的不动。后台运行中不发「做完了」，等后台的也完了（claude 多半还会接着处理一轮）才发
func (st *statusStore) scanned(name string, c scanInfo, title string) {
	st.mu.Lock()
	a := st.m[name]
	if a != nil && !a.Scanned {
		st.mu.Unlock()
		return
	}
	fresh := a == nil || normAgent(a.Agent) != c.Agent // 窗格里换了一种 CLI 也当新认出来的
	if fresh {
		a = &agentState{Agent: c.Agent, Scanned: true, Status: "idle", Since: time.Now().UnixMilli()}
		st.m[name] = a
	}
	before := *a
	if a.SessionID != c.SessionID { // 窗格里换了会话（/clear、/resume、退出后又开了一个）
		if c.Agent == agentDsh && a.SessionID != "" {
			a.Model, a.Effort, a.ModelAt, a.EffortAt = "", "", 0, 0 // 换到的会话可能比原来那个旧，别让原来的模型压着它
		}
		a.Title, a.Name, a.Detail, a.Transcript = "", "", "", ""
	}
	if scannedAgent(c.Agent) || c.Agent == agentDsh {
		// 模型、effort、权限以会话记录或终端接力已确认的最新值为准；网页上刚选的（起的时候、刚切的）比它新就先留着
		if c.SettingsAt > 0 && c.SettingsAt >= a.ModelAt {
			a.Model, a.Effort, a.Mode = c.Model, c.Effort, cmp.Or(c.Mode, a.Mode)
			if fresh || c.SettingsAt > a.ModelAt {
				a.ModelAt = c.SettingsAt
			}
			if c.Effort != "" && (fresh || c.SettingsAt > a.EffortAt) {
				a.EffortAt = c.SettingsAt
			}
		}
		a.Transcript = cmp.Or(c.Transcript, a.Transcript)
	} else if a.Pid != c.Pid {
		// 起的时候选的模型；之后在会话里 /model 切的看会话文件里的回显（比这个新，见 chat.go 的 newer）
		a.Model, a.ModelAt = c.Model, 0
	}
	a.Pid, a.SessionID, a.Cwd = c.Pid, c.SessionID, cmp.Or(c.Cwd, a.Cwd)
	if title != "" && (a.Title == "" || c.Agent != agentClaude) { // codex / grok 的标题是它们自己起的，会变
		a.Title = title
	}
	prev := a.Status
	watched := st.watchers[name] > 0
	who := agentName(a.Agent)
	var notice *Notice
	switch c.Status {
	case "busy":
		if prev != "running" {
			a.Detail, a.Pending = "", ""
		}
		a.Activity = cmp.Or(c.Activity, "thinking")
		st.setLocked(a, "running")
	case "shell": // 这一轮完了，后台还有活（见 adoptClaude）
		a.Activity = ""
		if prev == "running" || prev == "waiting" {
			a.Detail, a.Pending = "", ""
		}
		st.setLocked(a, "background")
	case "waiting":
		a.Activity = ""
		a.Detail = c.Detail
		st.setLocked(a, "waiting")
		if prev != "waiting" && !watched && !fresh {
			notice = &Notice{Kind: "waiting", Title: who + " 等你回答"}
		}
	case "error":
		a.Activity = ""
		a.Detail = c.Detail
		st.setLocked(a, "error")
		if prev != "error" && !watched && !fresh && !c.retrying {
			notice = &Notice{Kind: "error", Title: who + " 出错了"}
		}
	default:
		a.Activity = ""
		switch prev {
		case "running", "waiting", "background":
			if prev != "background" || c.Detail != "" {
				a.Detail = c.Detail
			}
			if watched || fresh {
				st.setLocked(a, "idle")
			} else {
				st.setLocked(a, "done")
				notice = &Notice{Kind: "done", Title: who + " 做完了"}
			}
		case "error": // 出错那一轮之后又正常了（重开了一轮、已经做完）
			a.Detail = c.Detail
			if c.resumed && !watched && !fresh {
				st.setLocked(a, "done")
				notice = &Notice{Kind: "done", Title: who + " 做完了"}
			} else {
				st.setLocked(a, "idle")
			}
		}
	}
	if notice != nil {
		notice.Tmux = name
		notice.Body = strings.TrimSpace(a.Detail + "\n" + st.where(a, name))
	}
	changed := *a != before
	if changed {
		st.saveLocked()
	}
	send, onChange := st.onNotice, st.onChange
	st.mu.Unlock()
	if notice != nil && send != nil {
		send(*notice)
	}
	if changed && onChange != nil {
		onChange(name)
	}
}

func (st *statusStore) dropScanned(name string) {
	st.mu.Lock()
	a := st.m[name]
	if a == nil || !a.Scanned {
		st.mu.Unlock()
		return
	}
	delete(st.m, name)
	st.saveLocked()
	onChange := st.onChange
	st.mu.Unlock()
	if onChange != nil {
		onChange(name)
	}
}

// probeDshTui 扫描终端（tmux / Orca）里的 dsh-tui 进程，不管是手动开的还是「在终端里继续」打开的，
// 认出它正显示的会话并关联磁盘日志，使终端刷新/重连可核验归属。
func (s *Server) probeDshTui(pid int, t *TmuxSession, prev agentState) agentProbe {
	if normAgent(prev.Agent) != agentDsh {
		prev = agentState{Cwd: prev.Cwd} // 这个终端里原来跑的是别的 CLI
	}
	sid := s.dshTuiSession(pid, prev.SessionID)
	if sid == "" && pid > 0 && prev.Pid == pid {
		sid = prev.SessionID // 还是那个进程，只是这一下没读到登记：别退回命令行上的，里面可能换过会话了
	}
	if sid == "" {
		sid = cmp.Or(dshArgsSession(procArgs(pid)), prev.SessionID)
	}
	if prev.SessionID != "" && prev.SessionID != sid { // 换了会话：标题、模型都是上一个会话的
		prev = agentState{Cwd: prev.Cwd}
	}
	p := agentProbe{
		scanInfo: scanInfo{
			Agent:     agentDsh,
			Pid:       pid,
			SessionID: sid,
			Cwd:       cmp.Or(prev.Cwd, t.Path),
			Status:    "idle",
			Mode:      prev.Mode,
			Model:     prev.Model,
			Effort:    prev.Effort,
		},
		Title: prev.Title,
	}
	if sid != "" {
		if sess, ok := s.dshByID(sid); ok {
			p.Cwd = cmp.Or(sess.cwd, p.Cwd)
			p.Title = cmp.Or(sess.title, p.Title)
			if prev.ModelAt == 0 || sess.mtime > prev.ModelAt {
				p.Model = cmp.Or(sess.model, p.Model)
				p.Effort = cmp.Or(sess.effort, p.Effort)
				p.Mode = cmp.Or(sess.mode, p.Mode)
				p.SettingsAt = sess.mtime
			} else {
				// 磁盘日志比已确认状态（如终端接力刚落盘的 read-only）更旧：绝不借用新时间戳覆盖已有值，只补空字段
				p.Model = cmp.Or(p.Model, sess.model)
				p.Effort = cmp.Or(p.Effort, sess.effort)
				p.Mode = cmp.Or(p.Mode, sess.mode)
			}
			if sess.turnOpen {
				p.Status = "busy"
			}
		}
	} else if time.Now().UnixMilli()-t.Output < outputActive.Milliseconds() {
		p.Status = "busy"
	}
	return p
}
