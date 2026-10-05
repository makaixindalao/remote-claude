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
//	        只是没有 hooks：要批准的工具在 TUI 里问（页面上提示去终端），状态最多晚一个扫描周期
//	codex / grok（以及没有那个文件的老 claude）  只标出是哪个 CLI，活跃不活跃看终端最近有没有输出，点进去是终端

// 终端这么久以内有过输出就算在干活（TUI 干活时转圈那一行每秒都在刷新）
const outputActive = 10 * time.Second

func procArgs(pid int) []string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil || len(data) == 0 {
		return nil
	}
	return strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
}

func procComm(pid int) string {
	data, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	return strings.TrimSpace(string(data))
}

// procStart：进程的启动时间（/proc/<pid>/stat 第 22 项）。comm 里可能有空格和括号，从最后一个 ) 后面数
func procStart(pid int) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	i := strings.LastIndexByte(string(data), ')')
	if i < 0 {
		return ""
	}
	f := strings.Fields(string(data[i+1:]))
	if len(f) < 20 {
		return ""
	}
	return f[19]
}

func procAlive(pid int) bool {
	_, err := os.Stat("/proc/" + strconv.Itoa(pid))
	return err == nil
}

// procChildren：直接子进程。子进程挂在 fork 它的那个线程名下，所以每个线程都看。
// 读不了（内核没开 CONFIG_PROC_CHILDREN、不是 Linux）返回 ok=false：不知道有没有，别当成没有
func procChildren(pid int) (kids []int, ok bool) {
	tasks, err := os.ReadDir("/proc/" + strconv.Itoa(pid) + "/task")
	if err != nil {
		return nil, false
	}
	for _, t := range tasks {
		data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/task/" + t.Name() + "/children")
		if err != nil {
			return nil, false
		}
		for _, f := range strings.Fields(string(data)) {
			if n, err := strconv.Atoi(f); err == nil {
				kids = append(kids, n)
			}
		}
	}
	return kids, true
}

// procAgent：这个进程是不是某个 CLI。cli=true 但 agent 为空 = 是 CLI 但不算对话
// （claude rc / remote-control、--print），它底下的进程也不用再看
func procAgent(pid int) (agent string, cli bool) {
	return agentOfArgs(procComm(pid), procArgs(pid))
}

func agentOfArgs(comm string, args []string) (agent string, cli bool) {
	if len(args) == 0 {
		return "", false
	}
	names := []string{comm, filepath.Base(args[0])}
	rest := args[1:]
	// npm 装的是 node 跑脚本：按脚本所在的包认（…/@openai/codex/bin/codex.js）
	if n := names[1]; (n == "node" || n == "bun") && len(rest) > 0 {
		for _, a := range []string{agentClaude, agentCodex, agentGrok} {
			if strings.Contains(rest[0], "/"+a) {
				names = append(names, a)
			}
		}
		rest = rest[1:]
	}
	for _, n := range names {
		if n == agentClaude || n == agentCodex || n == agentGrok {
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
	data, err := os.ReadFile(filepath.Join(s.cfg.ClaudeDir, "sessions", strconv.Itoa(pid)+".json"))
	if err != nil || json.Unmarshal(data, &c) != nil {
		return c, false
	}
	if !sessionIDRe.MatchString(c.SessionID) || !filepath.IsAbs(c.Cwd) || (c.Kind != "" && c.Kind != "interactive") {
		return c, false
	}
	if c.ProcStart != "" && procStart(pid) != c.ProcStart {
		return c, false
	}
	c.Pid = pid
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
	Model     string // claude：命令行上的 --model
}

// scanAgents：给没挂 hooks 的 tmux 会话认 CLI，认出了会话的记进 statusStore（之后 sync 会把状态填回列表）。
// 认出是哪个 CLI、但找不到它的会话的（没有 sessions 文件的老 claude、还没说过话的 codex），只在这份列表上
// 标 Agent，codex / grok 按终端输出算个 running / idle
func (s *Server) scanAgents(list []TmuxSession) {
	now := time.Now().UnixMilli()
	claimed := map[string]bool{} // 这一遍里已经对上某个窗格的 codex 会话文件
	for i := range list {
		t := &list[i]
		a, known := s.status.get(t.Name)
		if known && !a.Scanned {
			continue // hooks 报着的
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
		case agentCodex, agentGrok:
			var p agentProbe
			var ok bool
			if agent == agentCodex {
				p, ok = s.probeCodex(pid, t, claimed)
			} else {
				p, ok = s.probeGrok(pid, t)
			}
			if ok {
				s.status.scanned(t.Name, p.scanInfo, p.Title)
				t.Doing, t.Health = p.Doing, p.Health
				continue
			}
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

// rescanClaude：对话页开着时扫勤一点（chat.go 的 follow），只重读那个文件，不用再问 tmux
func (s *Server) rescanClaude(name string) {
	a, ok := s.status.chat(name)
	if !ok || !a.Scanned || a.Pid <= 0 {
		return
	}
	if c, ok := s.claudeProc(a.Pid); ok {
		s.adoptClaude(name, a, true, c)
	}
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
		a.Title, a.Name, a.Detail, a.Transcript = "", "", "", ""
	}
	if a.Pid != c.Pid {
		// 起的时候选的模型；之后在会话里 /model 切的看会话文件里的回显（比这个新，见 chat.go 的 newer）
		a.Model, a.ModelAt = c.Model, 0
	}
	a.Pid, a.SessionID, a.Cwd = c.Pid, c.SessionID, c.Cwd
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
		if prev != "error" && !watched && !fresh {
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
			st.setLocked(a, "idle")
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
