package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Orca 的对话：Orca 自己的聊天界面（标签页类型 agent-session，Orca 里叫 chat），没有终端。底下 claude 是
// claude --output-format stream-json，agy 是 agy acp（ACP 服务，走 stdio）。rcweb 把它们也接成会话（orca.go 接的是 Orca 里的终端）：
//
//	列出   session.tabs.listAll 里 type=agent-session、agent=claude / antigravity 的标签页（codex 的以后再说）。
//	       名字 orca-<Orca 会话 ID 的前 8 位>，和终端的 orca-<PTY 编号> 一个样子
//	agy    agentSession.history 回的 providerSession.id 就是 agy 的会话 ID，会话库照常在 rcweb 读的 ~/.gemini/antigravity-cli 里，
//	       状态和 tmux 里的 agy 一样看会话库（agy_scan.go 的 agyConvState），只是没有状态栏：模型 / effort / 权限问 Orca。
//	       Orca 只给 agy 三档权限：ask（每次都问）、accept-edits、full-access（全都不问）。下面写 claude 的几条（进程、/clear）agy 没有
//	会话   agentSession.history（tail 一条）回的 providerSession.id 就是 claude 的会话 ID，会话文件照常写在 rcweb 读的目录里，
//	       所以对话记录、标题、子代理、上下文这些不用另外做
//	进程   claude 照常写 <ClaudeDir>/sessions/<pid>.json（entrypoint=orca）：按会话 ID 认出进程号，之后状态（busy / idle / waiting）
//	       和 tmux 里扫到的 claude 一样认（tmux_scan.go 的 adoptClaude），/clear 换了会话也跟着那个文件走。
//	       没在跑的（Orca 重启后还没点开过）没有进程：记成空闲，发消息时 Orca 自己会把它起起来
//	设置   模型、effort、权限模式以 Orca 的为准（agentSession.options 的 current），隔一会儿问一次
//	写     发消息 agentSession.send、打断 agentSession.cancel、切模型 / effort / 权限 agentSession.setOption：
//	       这几个要带一个「信封」：会话、操作 ID、运行时序号（fence）、请求字段的 sha256 指纹（orcaFingerprint，和 Orca 算的一字不差，
//	       不然它拒收）。Orca 那边在忙时发的话它自己排着，这一轮做完接着发（会话文件里记 enqueue，只是不带内容，见 queue.go）
//	关闭   agentSession.close：Orca 里那个标签页一起关
//	没有   终端（网页终端、回退、终端里的对话框）、立即发送、ultracode：这些要到 Orca 里做

const (
	viaOrcaChat     = "orca-chat"
	orcaChatMetaTTL = 15 * time.Second // 多久重问一次会话 ID 和设置
)

var errOrcaChat = errors.New("这是 Orca 里的对话，没有终端：这个要到 Orca 里做")

// orcaChatMeta：一个 Orca 对话问到的东西，按 Orca 会话 ID 记着（只在 fetch 里用，fetchMu 管着）
type orcaChatMeta struct {
	agent     string // claude / agy（rcweb 的叫法）
	sessionID string // claude / agy 的会话 ID
	pid       int    // 认出来的 claude 进程；0 = 没在跑（或者还没认出来）。agy 不认进程，一直是 0
	start     string // 那个进程的启动时间：进程号被别的进程重用了就对不上
	model     string
	effort    string
	mode      string
	at        time.Time // 上面这些是什么时候问的
}

// orcaChatName：Orca 对话的会话名。会话 ID 是 claude_<uuid，横线换成下划线>
func orcaChatName(id string) string {
	hexID := strings.TrimPrefix(id, "claude_")
	if i := strings.IndexByte(hexID, '_'); i >= 0 {
		hexID = hexID[:i]
	}
	if len(hexID) != 8 || strings.Trim(hexID, "0123456789abcdef") != "" {
		hexID = fmt.Sprintf("%08x", fnv32(id))
	}
	return "orca-" + hexID
}

// orcaChatAgent：Orca 标签页上写的 agent → rcweb 的叫法。不接的是空串
func orcaChatAgent(agent string) string {
	switch agent {
	case agentClaude:
		return agentClaude
	case "antigravity":
		return agentAgy
	}
	return ""
}

// fetchChats：问一遍 Orca 里有哪些对话，接进来的放进 terms（fetch 里调，拿着 fetchMu）
func (o *orcaHub) fetchChats(terms map[string]*orcaTerm) error {
	var res struct {
		Snapshots []struct {
			Worktree string `json:"worktree"`
			Tabs     []struct {
				Type       string `json:"type"`
				SessionID  string `json:"sessionId"`
				Title      string `json:"title"`
				Agent      string `json:"agent"`
				ChatStatus *struct {
					State       string `json:"state"`
					WorkingMode string `json:"workingMode"` // monitoring：这一轮完了，后台的命令 / 子代理还在跑
					UpdatedAt   int64  `json:"updatedAt"`
					MainAgent   *struct {
						State string `json:"state"` // working / blocked / waiting / done
					} `json:"mainAgent"`
				} `json:"chatStatus"`
			} `json:"tabs"`
		} `json:"snapshots"`
	}
	if err := o.call("session.tabs.listAll", map[string]any{}, &res, 5*time.Second); err != nil {
		return err
	}
	local, err := o.localWorktrees()
	if err != nil {
		return err
	}
	if o.chats == nil {
		o.chats = map[string]*orcaChatMeta{}
	}
	dir := ""
	if o.claudeDir != nil {
		dir = o.claudeDir()
	}
	var procs map[string]claudeProcFile // 按会话 ID：用到时才读一遍 sessions 目录
	seen := map[string]bool{}
	for _, snap := range res.Snapshots {
		path, ok := local[snap.Worktree]
		if !ok {
			continue // 别的机器上的工作区（SSH、配对的服务器）：进程不在这台上
		}
		for _, tab := range snap.Tabs {
			agent := orcaChatAgent(tab.Agent)
			if tab.Type != "agent-session" || agent == "" || tab.SessionID == "" {
				continue
			}
			seen[tab.SessionID] = true
			m := o.chats[tab.SessionID]
			if m == nil || m.agent != agent {
				m = &orcaChatMeta{agent: agent}
				o.chats[tab.SessionID] = m
			}
			// 认过的进程还是那个、还是 Orca 起的：会话 ID 以它的文件为准（/clear 以后换了的也跟得上）
			if m.pid > 0 {
				if c, ok := claudeProcOf(dir, m.pid); ok && c.Entrypoint == "orca" && c.ProcStart == m.start {
					m.sessionID = c.SessionID
				} else {
					m.pid, m.start = 0, ""
				}
			}
			if m.sessionID == "" || time.Since(m.at) > orcaChatMetaTTL {
				o.refreshChat(tab.SessionID, m)
			}
			if m.sessionID == "" {
				continue // 问不到它对应哪个 claude 会话：接进来也看不了记录
			}
			if m.pid == 0 && agent == agentClaude {
				if procs == nil {
					procs = orcaClaudeProcs(dir)
				}
				if c, ok := procs[m.sessionID]; ok {
					m.pid, m.start = c.Pid, c.ProcStart
				}
			}
			t := &orcaTerm{Name: orcaChatName(tab.SessionID), Chat: tab.SessionID, SessionID: m.sessionID,
				Path: path, Title: tab.Title, Agent: agent, pid: m.pid,
				Model: m.model, Effort: m.effort, Mode: m.mode, SettingsAt: m.at.UnixMilli()}
			if cs := tab.ChatStatus; cs != nil {
				t.Output = cs.UpdatedAt
				t.Background = cs.State == "working" && cs.WorkingMode == "monitoring"
				if cs.MainAgent != nil {
					t.Lead = cs.MainAgent.State
				}
				if t.Lead == "" && cs.State == "working" && !t.Background {
					t.Lead = "working"
				}
			}
			if terms[t.Name] != nil {
				continue // 和终端撞了名（不该有）：终端先来的，留着它
			}
			terms[t.Name] = t
		}
	}
	for id := range o.chats {
		if !seen[id] {
			delete(o.chats, id)
		}
	}
	return nil
}

// refreshChat：问一遍这个对话对应的 claude 会话、现在的模型 / effort / 权限
func (o *orcaHub) refreshChat(id string, m *orcaChatMeta) {
	m.at = time.Now()
	if m.pid == 0 { // 有进程的以它的 sessions 文件为准
		if sid, _, err := o.chatTail(id); err == nil && sid != "" {
			m.sessionID = sid
		}
	}
	var res struct {
		Current struct {
			Model           string `json:"model"`
			Effort          string `json:"effort"`
			PermissionMode  string `json:"permissionMode"`
			InteractionMode string `json:"interactionMode"`
		} `json:"current"`
	}
	if o.call("agentSession.options", map[string]any{"sessionId": id}, &res, 5*time.Second) == nil {
		c := res.Current
		m.model, m.effort, m.mode = c.Model, c.Effort, orcaToMode(c.PermissionMode, c.InteractionMode)
		if m.agent == agentAgy {
			m.mode = orcaToAgyMode(c.PermissionMode, c.InteractionMode)
		}
	}
}

// chatTail：对话最后的样子：对应的 claude 会话 ID、运行时序号（发消息的信封要带）
func (o *orcaHub) chatTail(id string) (sessionID string, fence *int64, err error) {
	var res struct {
		Page struct {
			Fence *int64 `json:"fence"`
		} `json:"page"`
		ProviderSession *struct {
			ID string `json:"id"`
		} `json:"providerSession"`
	}
	if err := o.call("agentSession.history", map[string]any{"sessionId": id, "direction": "tail", "limit": 1}, &res, 5*time.Second); err != nil {
		return "", nil, err
	}
	if res.ProviderSession != nil && sessionIDRe.MatchString(res.ProviderSession.ID) {
		sessionID = res.ProviderSession.ID
	}
	return sessionID, res.Page.Fence, nil
}

// localWorktrees：这台机器上的 Orca 工作区（ID → 路径）。半分钟问一次
func (o *orcaHub) localWorktrees() (map[string]string, error) {
	if o.wts != nil && time.Since(o.wtsAt) < 30*time.Second {
		return o.wts, nil
	}
	var res struct {
		Worktrees []struct {
			ID     string `json:"id"`
			Path   string `json:"path"`
			HostID string `json:"hostId"`
		} `json:"worktrees"`
	}
	if err := o.call("worktree.list", map[string]any{"limit": 10000}, &res, 10*time.Second); err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, w := range res.Worktrees {
		if w.ID != "" && filepath.IsAbs(w.Path) && (w.HostID == "" || w.HostID == "local") {
			m[w.ID] = nativePath(filepath.Clean(w.Path))
		}
	}
	o.wts, o.wtsAt = m, time.Now()
	return m, nil
}

// claudeProcFile：claude 写的 <ClaudeDir>/sessions/<pid>.json 里认进程要用的几项
type claudeProcFile struct {
	Pid        int    `json:"pid"`
	SessionID  string `json:"sessionId"`
	Entrypoint string `json:"entrypoint"`
	ProcStart  string `json:"procStart"`
}

func claudeProcOf(dir string, pid int) (claudeProcFile, bool) {
	var c claudeProcFile
	if dir == "" {
		return c, false
	}
	file := filepath.Join(dir, "sessions", strconv.Itoa(pid)+".json")
	data, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(data, &c) != nil || c.Pid != pid || !sessionIDRe.MatchString(c.SessionID) {
		return c, false
	}
	if c.ProcStart != "" && !procStartMatches(pid, c.ProcStart, file) {
		return c, false // 进程号被别的进程重用了
	}
	return c, true
}

// orcaClaudeProcs：Orca 起的、还在跑的 claude（按会话 ID）。dir 是 claude 的配置目录
func orcaClaudeProcs(dir string) map[string]claudeProcFile {
	out := map[string]claudeProcFile{}
	if dir == "" {
		return out
	}
	files, _ := filepath.Glob(filepath.Join(dir, "sessions", "*.json"))
	for _, f := range files {
		pid, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(f), ".json"))
		if err != nil || pid <= 0 {
			continue
		}
		if c, ok := claudeProcOf(dir, pid); ok && c.Entrypoint == "orca" && procAlive(pid) {
			out[c.SessionID] = c
		}
	}
	return out
}

// chat：会话名对应的 Orca 对话（不是 Orca 对话的就是 false）
func (o *orcaHub) chat(name string) (*orcaTerm, bool) {
	t, ok := o.term(name)
	if !ok || t.Chat == "" {
		return nil, false
	}
	return t, true
}

// scanOrcaChat：Orca 对话的状态。claude 在跑就和 tmux 里扫到的一样按它自己记的（adoptClaude）；
// 没在跑的按 Orca 报的会话记成空闲。agy 看它的会话库（probeOrcaAgy）。模型 / effort / 权限以 Orca 的为准
func (s *Server) scanOrcaChat(t *TmuxSession, a agentState, known bool) {
	o, ok := s.orca.chat(t.Name)
	if !ok {
		return
	}
	if o.Agent == agentAgy {
		p := s.probeOrcaAgy(o, t)
		s.codexScanned(t.Name, &p)
		t.Doing, t.Health = p.Doing, p.Health
		return
	}
	if c, ok := s.claudeProc(t.pid); t.pid > 0 && ok {
		orcaBackground(o, &c)
		s.adoptClaude(t.Name, a, known, c)
	} else if t.pid > 0 && known && a.Pid == t.pid && normAgent(a.Agent) == agentClaude && procAlive(t.pid) {
		// 还是那个 claude，只是 sessions/<pid>.json 正在改写一时没读成：别误标成 idle/done
	} else {
		title := ""
		if !known || a.Title == "" || a.SessionID != o.SessionID {
			title = s.sessionTitle(agentState{SessionID: o.SessionID, Cwd: o.Path})
		}
		status, detail := "idle", ""
		switch {
		case o.Lead == "working":
			status = "busy"
		case o.Lead == "blocked":
			status, detail = "waiting", "在 Orca 里等你批准"
		case o.Lead == "waiting":
			status, detail = "waiting", "在 Orca 里有问题等你回答"
		case o.Background:
			status = "shell"
		}
		s.status.scanned(t.Name, scanInfo{Agent: agentClaude, SessionID: o.SessionID, Cwd: o.Path, Status: status, Detail: detail}, title)
	}
	s.orcaSettings(t.Name, o)
}

// probeOrcaAgy：Orca 里的 agy 对话现在的样子。在干什么（哪个工具、思考中、最后一句回复）和 tmux 里的一样看会话库；
// 在不在跑、等不等你以 Orca 报的为准：agy acp 在后台命令跑完后接着干活时不会把会话库里的状态改回 RUNNING，
// Orca 那边从发出去到这一轮真的结束一直是 working。后台还有活也看 Orca 的（working + monitoring）。
// 模型 / effort / 权限是 Orca 的（问到的那一刻算数，网页上刚切的比它新就先留着）
func (s *Server) probeOrcaAgy(o *orcaTerm, t *TmuxSession) agentProbe {
	p := agentProbe{Health: &AgentHealth{Level: "ok"}}
	p.scanInfo = scanInfo{Agent: agentAgy, Status: "idle", Cwd: o.Path}
	s.agyConvState(&p, o.SessionID, agyLive{tasks: o.Background, where: " Orca 里", lead: o.Lead})
	p.Cwd = cmp.Or(p.Cwd, o.Path)
	p.Title = cmp.Or(o.Title, p.Title) // Orca 标签页上的名字：和在 Orca 里看到的一样
	if o.SettingsAt > 0 && o.Model != "" {
		p.Model, p.Effort, p.Mode, p.SettingsAt = o.Model, o.Effort, o.Mode, o.SettingsAt
		p.Health.Model = strings.TrimSpace(o.Model + " " + o.Effort)
		if m, _, ok := s.agyResolve(o.Model); ok {
			p.Health.Model = strings.TrimSpace(m.Name + " " + o.Effort)
		}
	}
	p.finish(t)
	return p
}

// orcaBackground：stream-json 的 claude 这一轮完了、后台命令 / 子代理还在跑时，自己记的还是 idle（TUI 记 shell），
// Orca 看得出来（working + monitoring）：照 TUI 的算成后台运行中
func orcaBackground(o *orcaTerm, c *claudeProc) {
	if o.Background && c.Status == "idle" {
		c.Status = "shell"
	}
}

// orcaSettings：Orca 那边的模型 / effort / 权限记进状态（变了才记）
func (s *Server) orcaSettings(name string, o *orcaTerm) {
	a, ok := s.status.get(name)
	if !ok || o.SettingsAt == 0 {
		return
	}
	model := o.Model != "" && o.Model != a.Model && o.SettingsAt >= a.ModelAt
	effort := o.Effort != "" && o.Effort != a.Effort && o.SettingsAt >= a.EffortAt
	mode := o.Mode != "" && o.Mode != a.Mode
	if !model && !effort && !mode {
		return
	}
	s.status.update(name, false, func(a *agentState) {
		if model {
			a.Model, a.ModelAt = o.Model, o.SettingsAt
		}
		if effort {
			a.Effort, a.EffortAt = o.Effort, o.SettingsAt
		}
		if mode {
			a.Mode = o.Mode
		}
	})
}

// ---- 写 ----

// orcaMutation：要带信封的接口回的。Orca 收下了请求但不照办（会话正忙着换主人之类）是 {ok:false, refusal}
type orcaMutation struct {
	OK      bool            `json:"ok"`
	Refusal *orcaError      `json:"refusal"`
	Value   json.RawMessage `json:"value"`
}

// mutate：调一个要带信封的接口。fields 是除信封以外的参数，指纹按它算
func (o *orcaHub) mutate(method, id string, fields map[string]any) (json.RawMessage, error) {
	_, fence, err := o.chatTail(id)
	if err != nil {
		return nil, err
	}
	params := map[string]any{"envelope": map[string]any{
		"sessionId": id, "clientOperationId": orcaOperationID(), "expectedRuntimeFence": fence,
		"payloadFingerprint": orcaFingerprint(method, id, fields),
	}}
	for k, v := range fields {
		params[k] = v
	}
	var res orcaMutation
	if err := o.call(method, params, &res, 15*time.Second); err != nil {
		return nil, err
	}
	if !res.OK {
		if res.Refusal == nil {
			res.Refusal = &orcaError{Code: "refused"}
		}
		return nil, res.Refusal
	}
	return res.Value, nil
}

// chatSend：往 Orca 的对话里发一条。Orca 那边在忙就由它扣着（held），这一轮做完接着发
func (o *orcaHub) chatSend(t *orcaTerm, text string) (held bool, err error) {
	text = strings.TrimRight(strings.ToValidUTF8(text, "�"), " \t\r\n")
	if text == "" {
		return false, errors.New("消息是空的")
	}
	body := map[string]any{"kind": "message", "role": "user", "blocks": []any{map[string]any{"type": "text", "text": text}}}
	value, err := o.mutate("agentSession.send", t.Chat, map[string]any{"body": body, "delivery": "queue-if-active"})
	if err != nil {
		return false, orcaWriteErr(err)
	}
	var v struct {
		Queued json.RawMessage `json:"queued"` // 扣着的：{messageId, position, state}；马上交出去的是 submission
	}
	_ = json.Unmarshal(value, &v)
	return len(v.Queued) > 0 && string(v.Queued) != "null", nil
}

// chatCancel：打断这一轮（Orca 里的停止按钮）
func (o *orcaHub) chatCancel(t *orcaTerm) error {
	_, err := o.mutate("agentSession.cancel", t.Chat, map[string]any{})
	return orcaWriteErr(err)
}

// chatSet：切模型（model）、effort、权限（permissionMode）、计划模式（interactionMode）
func (o *orcaHub) chatSet(t *orcaTerm, key, value string) error {
	_, err := o.mutate("agentSession.setOption", t.Chat, map[string]any{"key": key, "value": value})
	if err == nil {
		o.fetchMu.Lock() // chats 只在 fetch 里用，fetchMu 管着
		if m := o.chats[t.Chat]; m != nil {
			m.at = time.Time{} // 下一遍列的时候重问一次设置
		}
		o.fetchMu.Unlock()
		o.mu.Lock()
		o.at = time.Time{} // 下一次要列表时就重新问，别等 orcaTTL
		o.mu.Unlock()
	}
	return orcaWriteErr(err)
}

// chatMode：按 rcweb 的权限模式名切（claude 的、agy 的叫法不一样）
func (o *orcaHub) chatMode(t *orcaTerm, mode string) error {
	if t.Agent == agentAgy {
		pm, ok := agyModeToOrca[mode]
		if !ok {
			return fmt.Errorf("Orca 里的 agy 对话切不到 %s：Orca 只给 agy 三档（default 每次都问、accept-edits、bypassPermissions 全都不问）", mode)
		}
		return o.chatSet(t, "permissionMode", pm)
	}
	if mode == "plan" {
		return o.chatSet(t, "interactionMode", "plan")
	}
	pm, ok := modeToOrca[mode]
	if !ok {
		return fmt.Errorf("Orca 的对话切不到 %s", mode)
	}
	if t.Mode == "plan" {
		if err := o.chatSet(t, "interactionMode", "default"); err != nil {
			return err
		}
	}
	return o.chatSet(t, "permissionMode", pm)
}

// closeChat：关掉这个对话（Orca 里那个标签页一起关）
func (o *orcaHub) closeChat(t *orcaTerm) error {
	if err := o.call("agentSession.close", map[string]any{"sessionId": t.Chat}, nil, 15*time.Second); err != nil {
		return err
	}
	o.mu.Lock()
	o.setTermLocked(t.Name, nil)
	o.mu.Unlock()
	return nil
}

// orcaWriteErr：Orca 拒收的原因换成页面上看得懂的
func orcaWriteErr(err error) error {
	var oe *orcaError
	if !errors.As(err, &oe) {
		return err
	}
	switch oe.Code {
	case "agent_session_ownership_unknown", "execution_owner_reconciling":
		return errors.New("这个 Orca 对话现在没在跑，Orca 没收下。先在 Orca 里点开它一下再发")
	case "agent_session_conflict":
		return fmt.Errorf("Orca 没收下：%s", cmp.Or(oe.Message, oe.Code))
	}
	log.Printf("Orca 拒收: %s %s", oe.Code, oe.Message)
	return err
}

// rcweb（claude）的权限模式 ↔ Orca 的。计划模式在 Orca 里是另一个开关（interactionMode）
var modeToOrca = map[string]string{
	"default": "ask", "acceptEdits": "accept-edits", "auto": "auto", "bypassPermissions": "full-access",
}

// agy 的权限模式（chat_agy.go 的 agyModes）↔ Orca 的。Orca 只给 agy 这三档
var agyModeToOrca = map[string]string{"default": "ask", "accept-edits": "accept-edits", "bypassPermissions": "full-access"}

func orcaToAgyMode(permission, interaction string) string {
	if interaction == "plan" || permission == "plan" {
		return "plan"
	}
	if permission == "auto" {
		return "auto"
	}
	for k, v := range agyModeToOrca {
		if v == permission {
			return k
		}
	}
	return ""
}

func orcaToMode(permission, interaction string) string {
	if interaction == "plan" || permission == "plan" {
		return "plan"
	}
	for k, v := range modeToOrca {
		if v == permission {
			return k
		}
	}
	return ""
}

// orcaOperationID：<13 位毫秒>-<32 位十六进制>，和 Orca 自己起的一个格式
func orcaOperationID() string {
	return strconv.FormatInt(time.Now().UnixMilli(), 10) + "-" + strings.ReplaceAll(uuid4(), "-", "")
}

// orcaFingerprint：信封里的 payloadFingerprint。Orca 把 {method, sessionId, fields} 按键排好序拼成 JSON 再 sha256，
// 和收到的参数重算一遍比，对不上就拒收（agentSessionFingerprintConflict）
func orcaFingerprint(method, id string, fields map[string]any) string {
	var b strings.Builder
	orcaCanonical(&b, map[string]any{"method": method, "sessionId": id, "fields": fields})
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// orcaCanonical：和 Orca 的 canonicalize 一样：对象的键排好序、去掉值是 undefined 的（Go 这边没有），
// 别的照 JavaScript 的 JSON.stringify 写（字符串只转义引号、反斜杠和控制字符，中文、U+2028 都原样）
func orcaCanonical(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case string:
		jsString(b, x)
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case int:
		b.WriteString(strconv.Itoa(x))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case *int64:
		if x == nil {
			b.WriteString("null")
		} else {
			b.WriteString(strconv.FormatInt(*x, 10))
		}
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			orcaCanonical(b, e)
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys) // JavaScript 比的是 UTF-16 码元，键都是 ASCII，和按字节排一样
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			jsString(b, k)
			b.WriteByte(':')
			orcaCanonical(b, x[k])
		}
		b.WriteByte('}')
	default:
		// 用不到的类型：照 encoding/json 写，至少别静默丢掉
		data, _ := json.Marshal(x)
		b.Write(data)
	}
}

// jsString：JSON.stringify 一个字符串
func jsString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			// 不合法的 UTF-8 在这里是 U+FFFD（一个字节一个），发出去时 encoding/json 也是这么换的，两边算的一样
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}
