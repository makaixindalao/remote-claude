package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/creack/pty"
)

// 网页终端：WebSocket ↔ PTY ↔ `tmux attach`。
//
// 断线恢复交给 tmux —— 页面关了只是 tmux 客户端退出，会话和里面的 claude 照跑，
// 而且和 Mac 上 scc 接回的是同一个会话（默认名同样是 cc-<目录名>），两边看到的完全一样。
// codex / grok 的终端同理，会话名是 cx-<目录名> / gk-<目录名>（前端拼）。

type TmuxSession struct {
	Name     string `json:"name"`
	Attached int    `json:"attached"`
	Windows  int    `json:"windows"`
	Created  int64  `json:"created"`
	Activity int64  `json:"activity"` // 最后一次有人操作（按键、接进来）
	Path     string `json:"path"`
	Place    string `json:"place,omitempty"` // Path 是改过显示名称的项目时，那个名称（页面上本来写目录名的地方写它）
	Command  string `json:"command"`         // 活动窗格里在跑的程序
	Via      string `json:"via,omitempty"`   // 在哪儿跑："orca" 是 Orca 里的终端（见 orca.go），空着是 tmux

	Output     int64 `json:"output"`              // 最后一次有输出
	LastActive int64 `json:"lastActive"`          // 上面两个里新的那个：多久没动静了
	Idle       bool  `json:"idle,omitempty"`      // 里面什么都没在跑：空 shell，或者程序已经退了的空壳（关掉不用确认）
	ExpiresAt  int64 `json:"expiresAt,omitempty"` // 闲着的终端到这个时间自动关掉（见 tmux_reap.go）
	Chat       bool  `json:"chat,omitempty"`      // 能当网页对话打开：claude / codex，rcweb 知道它的会话（hooks 报的或扫出来的）

	// 认出了 CLI 的：最后一次用它（有人操作、状态变了、有页面开着它）。不算输出 —— claude 的状态栏一直在刷新
	Used      int64 `json:"used,omitempty"`
	ArchiveAt int64 `json:"archiveAt,omitempty"` // 停着没人用的对话到这个时间自动归档（见 chat_archive.go）
	SleepAt   int64 `json:"sleepAt,omitempty"`   // 停着没人用的对话到这个时间休眠（见 chat_sleep.go）
	Asleep    int64 `json:"asleep,omitempty"`    // 休眠着的对话：什么时候睡下的。这时没有 tmux 会话，发消息、开终端时接上

	// 认出了会话的 CLI（三种都有）：现在在干什么，一句给人看的话；codex / grok 另有健康状况（见 tmux_agents.go）
	Doing  string       `json:"doing,omitempty"`
	Health *AgentHealth `json:"health,omitempty"`

	// 状态：rcweb 起的 claude 用 hooks 报（见 agent_status.go），别处起的 claude 和 codex / grok 靠扫
	// （见 tmux_scan.go、tmux_agents.go）；找不到会话记录的 codex / grok 只有按输出算的 running / idle
	Status    string `json:"status,omitempty"`
	Detail    string `json:"detail,omitempty"`
	Agent     string `json:"agent,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
	Title     string `json:"title,omitempty"`
	Since     int64  `json:"since,omitempty"`

	pid       int    // 活动窗格的进程
	dead      bool   // 窗格里的程序已经退了（remain-on-exit 留着的）
	panes     int    // 活动窗口里有几个窗格
	paneTitle string // 活动窗格的标题：claude 把自己起的名称设在这上面（见 titles.go）
}

// 新对话预先定好的会话 ID（claude / grok 的 --session-id），只收标准 UUID
var newSessionRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// tmux 会话名不能含 . 和 :，也别以 - 开头（会被当成参数）
func validTmuxName(s string) bool {
	if s == "" || len(s) > 100 || !utf8.ValidString(s) || s[0] == '-' {
		return false
	}
	for _, r := range s {
		if r == '.' || r == ':' || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func (s *Server) tmux(args ...string) *exec.Cmd {
	cmd := exec.Command(s.cfg.TmuxBin, args...)
	cmd.Env = s.termEnv()
	return cmd
}

func (s *Server) termEnv() []string {
	extra := []string{"TERM=xterm-256color", "COLORTERM=truecolor"}
	// systemd 下没有 LANG，tmux 会把中文当成非 UTF-8 显示成下划线
	if os.Getenv("LANG") == "" && os.Getenv("LC_ALL") == "" {
		extra = append(extra, "LANG=C.UTF-8")
	}
	return childEnv(extra...)
}

func (s *Server) tmuxSessions() []TmuxSession {
	// 用制表符分隔：tmux 3.4 起会把输出里的其它控制字符（比如 \x1f）转义成 \037，按它切就切不开了。
	// 制表符只在 UTF-8 环境下原样输出（termEnv 保证了 LANG）；路径里什么都可能有，放最后、只切前面几个
	const sep = "\t"
	format := strings.Join([]string{"#{session_name}", "#{session_attached}", "#{session_windows}",
		"#{session_created}", "#{session_activity}", "#{pane_current_command}", "#{window_activity}",
		"#{pane_pid}", "#{pane_dead}", "#{window_panes}", "#{pane_title}", "#{session_path}"}, sep)
	var out []byte
	var err error
	if hasTmux {
		out, err = s.tmux("list-sessions", "-F", format).Output()
	}
	if err != nil {
		// 没有 tmux server 在跑 = 确实一个 tmux 会话都没有（Orca 里的照样列）；别的错（tmux 出毛病了）不能拿空列表去清状态
		var ee *exec.ExitError
		if !errors.As(err, &ee) || !(strings.Contains(string(ee.Stderr), "no server running") || strings.Contains(string(ee.Stderr), "error connecting")) {
			return []TmuxSession{}
		}
		out = nil
	}
	list := []TmuxSession{}
	output := map[string]int64{} // 窗口最后一次有输出的时间：判断 running 是不是其实早停了
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.SplitN(line, sep, 12)
		if len(f) != 12 {
			continue
		}
		atoi := func(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }
		t := TmuxSession{
			Name: f[0], Attached: int(atoi(f[1])), Windows: int(atoi(f[2])),
			Created: atoi(f[3]) * 1000, Activity: atoi(f[4]) * 1000, Command: f[5], Output: atoi(f[6]) * 1000,
			pid: int(atoi(f[7])), dead: f[8] == "1", panes: int(atoi(f[9])), paneTitle: f[10], Path: f[11],
		}
		t.LastActive = max(t.Activity, t.Output, t.Created)
		list = append(list, t)
		output[t.Name] = t.Output
	}
	// 有输出却一行都没认出来：格式对不上（见上面分隔符的事），别当成会话全没了
	tmuxOK := len(list) > 0 || strings.TrimSpace(string(out)) == ""
	for _, t := range s.orcaSessions() {
		list = append(list, t)
		output[t.Name] = t.Output
	}
	if s.status != nil && tmuxOK {
		s.scanAgents(list)
		names := make(map[string]string, len(list))
		for _, t := range list {
			names[t.Name] = claudeName(t.paneTitle)
		}
		s.status.named(names)
		states := s.status.sync(list, output, s.backgroundOf(list))
		for i := range list {
			if a, ok := states[list[i].Name]; ok {
				t := &list[i]
				t.Status, t.Detail, t.Agent, t.SessionID, t.Title, t.Since = a.Status, a.Detail, a.Agent, a.SessionID, s.title(a), a.Since
				t.Used = max(t.Activity, t.Created, a.Since, a.Seen)
				t.Chat = chatAgent(a.Agent)
				if t.Doing == "" {
					t.Doing = doingOf(a)
				}
			}
		}
	}
	idle, unused, sleep := s.termIdle(), s.chatArchive(), s.chatSleep()
	places := s.projectPlaces()
	for i := range list {
		t := &list[i]
		t.Place = places[t.Path]
		if t.Via == viaOrca || t.Via == viaOrcaChat {
			continue // Orca 里的终端、对话是 Orca 的标签页：不替它自动关、归档、休眠（页面上手动关照样关）
		}
		if t.Agent != "" || t.Status != "" {
			if unused > 0 && s.archivable(*t) {
				t.ArchiveAt = t.Used + unused.Milliseconds()
			}
			if sleep > 0 && s.status != nil {
				if a, ok := s.status.get(t.Name); ok && s.sleepable(*t, a) {
					t.SleepAt = t.Used + sleep.Milliseconds()
				}
			}
			continue
		}
		t.Idle = t.dead || (t.pid > 0 && idleShell(t.pid))
		if idle > 0 && reapable(*t) {
			t.ExpiresAt = t.LastActive + idle.Milliseconds()
		}
	}
	return list
}

// backgroundOf：停着（done / idle / background）的那些 claude，后台还有没有命令、子代理在跑
func (s *Server) backgroundOf(list []TmuxSession) map[string]bool {
	if s.chats == nil {
		return nil
	}
	out := map[string]bool{}
	for _, t := range list {
		// 扫出来的不在这儿算：后台有没有活 claude 自己记着，scanned 直接按它定状态（tmux_scan.go）
		if a, ok := s.status.get(t.Name); ok && !a.Scanned && (a.Status == "done" || a.Status == "idle" || a.Status == "background") {
			out[t.Name] = s.chats.hasBackground(t.Name)
		}
	}
	return out
}

func (s *Server) tmuxHas(name string) bool {
	if _, ok := s.orca.term(name); ok {
		return true
	}
	return hasTmux && s.tmux("has-session", "-t", "="+name).Run() == nil
}

// agentCommand 是 tmux 会话 name 里跑的那条命令。claude 和 scc 拼的是同一条：摘掉 TMUX（否则 claude 降到 256 色），
// 默认补 --dangerously-skip-permissions，root 下配 IS_SANDBOX=1（见 docs/03-scc.md）。
// codex / grok 照此补各自「不再逐个确认」的开关，续会话各用各的参数。
// newID 是新对话预先定好的会话 ID（claude / grok 的 --session-id），和 resume 二选一。
// claude 另外：--add-dir 网页上传目录（上传的文件在这，见 uploads.go），--settings 挂上报状态的 hooks（见 hooks.go）
func (s *Server) agentCommand(agent, name, resume, newID string) string {
	skip := s.cfg.TermSkipPermissions
	parts := []string{"env", "-u", "TMUX", "-u", "TMUX_PANE"}
	if skip && agent == agentClaude {
		parts = append(parts, "IS_SANDBOX=1")
	}
	parts = append(parts, s.agentEnvArgs(agent)...)
	parts = append(parts, shq(s.agentBin(agent)))
	switch agent {
	case agentCodex:
		if skip {
			parts = append(parts, "--dangerously-bypass-approvals-and-sandbox")
		}
		if resume != "" {
			parts = append(parts, "resume", resume)
		}
	case agentGrok:
		if newID != "" {
			parts = append(parts, "--session-id", newID)
		}
		if skip {
			parts = append(parts, "--always-approve")
		}
		if resume != "" {
			parts = append(parts, "--resume", resume)
		}
	case agentAgy:
		if skip {
			parts = append(parts, "--dangerously-skip-permissions")
		}
		if resume != "" {
			parts = append(parts, "--conversation", resume)
		}
	case agentOmp:
		if skip {
			parts = append(parts, "--yolo")
		}
		if resume != "" {
			parts = append(parts, "--resume", shq(resume))
		} else if newID != "" {
			parts = append(parts, "--session-id", shq(newID))
		}
	case agentOpencode:
		if skip {
			parts = append(parts, "--auto")
		}
		if resume != "" {
			parts = append(parts, "--session", shq(resume))
		}
	default:
		if skip {
			parts = append(parts, "--dangerously-skip-permissions")
		}
		parts = append(parts, s.claudeTail(name, resume, newID, nil)...)
	}
	return strings.Join(parts, " ")
}

// claudeTail：claude 命令行的后半截 —— 续哪个会话 / 新会话的 ID，上传目录，上报状态的 hooks。
// extra 是另外要放进 --settings 的（只能给一份 --settings，和 hooks 合在一起）
func (s *Server) claudeTail(name, resume, newID string, extra map[string]any) []string {
	var parts []string
	if resume != "" {
		parts = append(parts, "--resume", resume)
	}
	if newID != "" {
		parts = append(parts, "--session-id", newID)
	}
	// --add-dir 后面能跟好几个目录，所以放在最后几个，后面只能再跟 --xxx 形式的参数
	parts = append(parts, "--add-dir", shq(uploadDir()))
	settings := s.claudeHookMap(name)
	if len(extra) > 0 && settings == nil {
		settings = map[string]any{}
	}
	maps.Copy(settings, extra)
	if js := settingsJSON(settings); js != "" {
		if arg := settingsArg(name, js); arg != "" {
			parts = append(parts, "--settings", shq(arg))
		}
	}
	return parts
}

// 新建会话。在 systemd 服务里跑时，第一次起 tmux 会连 tmux server 一起起，而 server 会落在
// rcweb.service 的 cgroup 里 —— 下次 systemctl restart rcweb 就把所有 tmux 会话连同里面的
// claude 一起杀了。所以套一层 systemd-run --scope，让它有自己的 cgroup。
// then 是紧跟着在同一次 tmux 调用里执行的命令（用 ; 隔开），赶在窗格里的程序退出之前生效
func (s *Server) tmuxCreate(name, dir, command string, cols, rows int, then ...string) error {
	if !hasTmux {
		return errors.New("这台机器没有 tmux")
	}
	args := []string{"new-session", "-d", "-s", name, "-c", dir,
		"-x", strconv.Itoa(cols), "-y", strconv.Itoa(rows)}
	if command != "" {
		args = append(args, command)
	}
	if len(then) > 0 {
		args = append(append(args, ";"), then...)
	}
	var cmd *exec.Cmd
	if runner, err := exec.LookPath("systemd-run"); err == nil && os.Getenv("INVOCATION_ID") != "" {
		sargs := []string{"--scope", "--quiet", "--collect"}
		if os.Geteuid() != 0 {
			sargs = append([]string{"--user"}, sargs...)
		}
		cmd = exec.Command(runner, append(append(sargs, s.cfg.TmuxBin), args...)...)
		cmd.Env = s.termEnv()
	} else {
		cmd = s.tmux(args...)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// 休眠着的对话也列上（没有 tmux 会话，但侧栏、首页的对话列表都从这里来，见 chat_sleep.go）
func (s *Server) handleTmuxList(w http.ResponseWriter, r *http.Request) {
	list := s.tmuxSessions()
	writeJSON(w, append(list, s.sleepingSessions(list)...))
}

// /ws/term?session=<名字>&mode=attach|claude|codex|grok|shell&project=<项目>&resume=<会话 ID>&new=<UUID>&dir=<目录>&status=off&cols=&rows=
//
//	attach             只接回已有会话，不存在就报错（从会话列表点进来的）
//	claude/codex/grok  不存在就新建并在里面跑对应的 CLI（默认 claude），resume 是那个 CLI 的会话 ID
//	shell              不存在就新建一个普通 shell
//
// new 是「新对话」预先定好的会话 ID：claude / grok 用 --session-id 起，tmux 名和「终端里继续」拼的一样
// （cc-<目录名>-<ID 前 8 位>）。这个 ID 的会话已经有记录了（刷新页面时 claude 已经退出）就改成续它。
// 连上以后页面发 {"type":"presence","visible":true|false}：在前台看着这个终端时不发通知（见 agent_status.go）
//
// dir 指定新建时的工作目录（必须在 RCWEB_ROOT 下，比如 worktree 里的对话）；
// status=off 关掉 tmux 状态栏：会话记录页右侧的终端面板要看起来像一个普通 shell
func (s *Server) handleTermWS(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name, mode, resume, newID := q.Get("session"), q.Get("mode"), q.Get("resume"), q.Get("new")
	if !validTmuxName(name) {
		writeErr(w, http.StatusBadRequest, "会话名不合法")
		return
	}
	if resume != "" && !sessionIDRe.MatchString(resume) {
		writeErr(w, http.StatusBadRequest, "会话 ID 不合法")
		return
	}
	if newID != "" && (!newSessionRe.MatchString(newID) || resume != "") {
		writeErr(w, http.StatusBadRequest, "new 要是 UUID，而且不能和 resume 一起用")
		return
	}
	agent := agentClaude
	if validAgent(mode) {
		agent = mode
	}
	cols := clampInt(q.Get("cols"), 20, 500, 100)
	rows := clampInt(q.Get("rows"), 5, 200, 30)

	if _, ok := s.orca.chat(name); ok {
		writeErr(w, http.StatusConflict, "这是 Orca 里的对话，没有终端：在对话页里聊，或者到 Orca 里看")
		return
	}

	// 休眠着的对话：先原样接上再接进去（别在这个名字上另起一个 —— 那样模型、权限模式都不对了）
	if err := s.wake(name); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.tmuxHas(name) {
		if resume != "" && mode != "attach" && mode != "shell" {
			// 已有同名 tmux 会话且本次请求明确要 resume 指定会话：先刷新并核验该窗格当前的 CLI 与会话 ID，
			// 防止窗格里已切到别的会话或无法确认归属时盲目 attach 进错误会话。
			s.tmuxSessions()
			if a, ok := s.status.get(name); ok {
				if normAgent(a.Agent) != agent || a.SessionID != resume {
					actualSID := a.SessionID
					if actualSID == "" {
						actualSID = "空"
					}
					writeErr(w, http.StatusConflict, fmt.Sprintf("终端 %s 当前运行的不是目标会话（当前: %s / %s），已拒绝盲接", name, normAgent(a.Agent), actualSID))
					return
				}
			} else if _, ok := s.orca.term(name); !ok {
				writeErr(w, http.StatusConflict, fmt.Sprintf("终端 %s 当前无法确认属于会话 %s，已拒绝盲接", name, resume))
				return
			}
		}
	} else {
		if mode == "attach" {
			writeErr(w, http.StatusNotFound, "tmux 会话不存在: "+name)
			return
		}
		dir := s.cfg.Root
		if p := q.Get("project"); p != "" {
			path, ok := s.projectPath(p)
			if !ok {
				writeErr(w, http.StatusNotFound, "没有这个项目")
				return
			}
			dir = path
			if newID != "" {
				if _, ok := s.findSession(path, agent, newID); ok {
					resume, newID = newID, ""
				}
			}
			if resume != "" {
				if info, ok := s.findSession(path, agent, resume); ok && isDir(info.Cwd) {
					dir = info.Cwd
				}
			}
		}
		if d := q.Get("dir"); d != "" {
			d = filepath.Clean(d)
			if !underDir(s.cfg.Root, d) {
				writeErr(w, http.StatusBadRequest, "目录不在项目根目录下: "+d)
				return
			}
			dir = d
		}
		if !isDir(dir) {
			writeErr(w, http.StatusNotFound, "目录不存在: "+dir)
			return
		}
		command := ""
		if mode != "shell" {
			if err := s.agentEnvErr(agent); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			if agent == agentCodex || agent == agentAgy || agent == agentOpencode {
				newID = "" // codex、agy、opencode 不用 UUID 作为 --session-id
			}
			command = s.agentCommand(agent, name, resume, newID)
		}
		if mode != "shell" && agent == agentOpencode {
			// 与 startChat 共用 opencodeLaunchMu，避免直开 OpenCode 终端在就绪前读到并发写入的 model.json
			s.opencodeLaunchMu.Lock()
			err := s.createSession(name, dir, command, cols, rows)
			if err == nil {
				_ = s.waitOpencodeReady(name, 10*time.Second)
			}
			s.opencodeLaunchMu.Unlock()
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "建 tmux 会话失败: "+err.Error())
				return
			}
		} else if err := s.createSession(name, dir, command, cols, rows); err != nil {
			writeErr(w, http.StatusInternalServerError, "建 tmux 会话失败: "+err.Error())
			return
		}
	}

	// term：网页终端的另一头。tmux 的是 PTY 里的 tmux attach；Orca 的是抓屏、写字（见 orca_term.go）
	var term io.ReadWriter
	var resize func(cols, rows int)
	if _, ok := s.orca.term(name); ok {
		ot := s.newOrcaPTY(name, rows)
		defer ot.Close()
		term, resize = ot, ot.resize
	} else {
		if q.Get("status") == "off" {
			// set-option 的 -t 是窗格目标，精确匹配会话名要写成 "=名字:"（has-session 那种会话目标才能省掉冒号）
			_ = s.tmux("set-option", "-t", "="+name+":", "status", "off").Run()
		}
		// -T：告诉 tmux 这个客户端（浏览器里的 xterm.js）支持 24 位色，不然 claude 的配色会被降级
		cmd := s.tmux("-u", "-T", "256,RGB", "attach-session", "-t", "="+name)
		ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "打开终端失败: "+err.Error())
			return
		}
		defer func() {
			_ = ptmx.Close() // tmux 客户端收到 SIGHUP 自行 detach，会话本身不受影响
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_ = cmd.Process.Signal(syscall.SIGKILL)
			}
		}()
		term = ptmx
		resize = func(cols, rows int) {
			_ = pty.Setsize(ptmx, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
		}
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	go func() {
		defer cancel()
		buf := make([]byte, 32<<10)
		for {
			n, err := term.Read(buf)
			if n > 0 {
				if conn.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				conn.Close(websocket.StatusNormalClosure, "tmux 客户端已退出")
				return
			}
		}
	}()
	go func() {
		t := time.NewTicker(25 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, 20*time.Second)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil {
					cancel()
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
			s.chats.termVisible(name, false)
		}
	}()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if typ == websocket.MessageBinary {
			if _, err := term.Write(data); err != nil {
				return
			}
			continue
		}
		var msg struct {
			Type       string `json:"type"`
			Cols, Rows int
			Visible    bool `json:"visible"`
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		switch msg.Type {
		case "resize":
			if msg.Cols > 0 && msg.Rows > 0 {
				resize(min(msg.Cols, 500), min(msg.Rows, 200))
			}
		case "presence":
			if msg.Visible != watching {
				watching = msg.Visible
				s.status.watch(name, watching)
				s.chats.termVisible(name, watching) // 终端页在前台：等着的权限请求交给 TUI 自己问
			}
		}
	}
}

func clampInt(s string, lo, hi, def int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return max(lo, min(hi, n))
}

// underDir：p 在 root 下（含 root 本身），两边先解开软链再比。rcsync 同步来的会话记的是 Mac 路径
// （/Users/…/workspace/x），VPS 上靠 /Users/…/workspace -> /workspace 软链才落在根目录下；
// 按字面比会把它们全拒掉。p 解不开（不存在）两边都按字面比，交给后面的 isDir 报「目录不存在」
func underDir(root, p string) bool {
	if rp, err := filepath.EvalSymlinks(p); err == nil {
		p = rp
		if r, err := filepath.EvalSymlinks(root); err == nil {
			root = r
		}
	}
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isDir(p string) bool {
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
