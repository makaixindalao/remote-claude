package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// 统一原生结构化流对话托管层（Claude stream-json / Codex app-server 共用）
//
// 设计目标：
//   - 单一真值源：会话注册、实时 delta 推流、thinking/text 段落聚合、tool_use/tool_result 去重、
//     权限/提问卡片与超时自动同意、排队与运行中插话（steer）、优雅中断、自动重试、空闲休眠/
//     重启恢复全部收敛于 nativeHub + nativeChat，各 CLI 协议细节完全隔离在 nativeDriver 实现内。
//   - 与现有 ACP（acp.go）和手动 tmux 终端扫描链路完全正交共存，互不干扰。
// ============================================================================

const (
	viaStream    = "stream"
	viaAppServer = "app-server"
)

// nativeStreamAgent：网页对话默认直连原生结构化流协议（非 ACP、非 tmux TUI）的 CLI
func nativeStreamAgent(agent string) bool {
	switch normAgent(agent) {
	case agentClaude, agentCodex:
		return true
	}
	return false
}

// nativeViaFor 返回原生流对话对应的 Via 标识
func nativeViaFor(agent string) string {
	if normAgent(agent) == agentCodex {
		return viaAppServer
	}
	return viaStream
}

// isNativeVia：该 Via 标识是否代表无终端原生协议托管对话（ACP / Claude stream-json / Codex app-server）
func isNativeVia(via string) bool {
	return via == viaACP || via == viaStream || via == viaAppServer
}

// isNativeLive：该对话当前是否归原生协议托管中心持有（用于 statusStore.sync 防崩溃竞态删条）
func (s *Server) isNativeLive(name string) bool {
	if s == nil {
		return false
	}
	return s.acp.owned(name) || s.native.owned(name)
}

// isNativeStreamChat：该对话是否归 nativeHub 托管（正在原生流中运行，或属于原生流休眠对话且不在 tmux / Orca 中）。
// 兼容升级前由 tmux 托管的旧休眠 Codex/Claude 对话（Scanned=true, Asleep>0）：唤醒后即切为原生流。
func (s *Server) isNativeStreamChat(name string) bool {
	if s == nil {
		return false
	}
	if s.native.owned(name) {
		return true
	}
	if s.status == nil {
		return false
	}
	a, ok := s.status.get(name)
	if !ok || !nativeStreamAgent(a.Agent) {
		return false
	}
	if _, ok := s.orca.chat(name); ok {
		return false
	}
	if _, ok := s.orca.term(name); ok || (a.Asleep == 0 && s.orca.unsure(name)) {
		return false
	}
	if s.realTermHas(name) {
		return false
	}
	return !a.Scanned || a.Asleep > 0
}

// ---- 传输无关驱动契约 ----

type nativeCaps struct {
	SupportsSteer     bool
	SupportsUltracode bool
	SupportsImage     bool
}

type nativeTurnInput struct {
	Text        string
	Attachments []*Upload
	Model       string
	Effort      string
	Mode        string
	Ultracode   bool
}

type nativeTurnOutcome struct {
	StopReason  string // "end_turn" | "cancelled" | "error"
	CostUSD     float64
	DurationMS  int64
	ActualModel string
	ErrorMsg    string
	ErrorKind   string
	TimedOut    bool   // 中断宽限期超时未收到终帧：调用方必须隔离旧子进程，绝不复用继续发下一轮
	Ack         func() // 驱动可选回调：托管层完成本轮状态落定并释放 running 后调用，解除读协程阻塞防止跨轮抢跑
}

type nativePermRequest struct {
	ServerKey   string // 服务端原始请求 ID（用于服务端提前撤销卡片）
	Tool        string
	Input       json.RawMessage
	Suggestions json.RawMessage
	CanAlways   bool
	Respond     func(ans PermissionAnswer) error
	Cancel      func() // 中断、关闭或服务端撤回时通知驱动回复取消/拒绝
}

type nativeCallbacks struct {
	OnSessionID        func(sid string)
	OnThoughtDelta     func(text string)
	OnTextDelta        func(text string)
	OnCompleteThought  func(text, model, ts string)
	OnCompleteText     func(text, model, ts string)
	OnToolStart        func(callID, name string, input json.RawMessage, files []FileChange, ts string)
	OnToolResult       func(callID, text string, isErr bool, files []FileChange, ts string)
	OnEntry            func(e Entry)
	OnPermission       func(req nativePermRequest)
	OnPermissionCancel func(serverKey string)
	OnUsage            func(cu *ContextUsage)
	OnRateLimits       func(limits []*RateWindow, reached string)
	OnMeta             func(model, effort, mode string, ultracode *bool)
	OnTitle            func(title string)
	OnActivity         func(act string)
	OnSubagents        func(subs []Subagent)
	OnBgTurnDone       func(outcome nativeTurnOutcome)
	OnWorked           func()
}

type nativeDriver interface {
	agent() string
	via() string
	pid() int
	alive() bool
	exited() <-chan struct{}
	stderrText() string
	sessionID() string
	capabilities() nativeCaps

	// setSuppressUpdates 控制启动初始化期间是否静默事件派发（防竞态与重放污染）
	setSuppressUpdates(suppress bool)
	refreshSubagents() []Subagent

	runTurn(ctx context.Context, in nativeTurnInput) (nativeTurnOutcome, error)
	steer(ctx context.Context, in nativeTurnInput) (bool, error)
	interrupt() error

	setModel(ctx context.Context, model string) (resolvedModel, effort string, err error)
	setEffort(ctx context.Context, effort string) (applied string, err error)
	setMode(ctx context.Context, mode string) (applied string, err error)
	setUltracode(ctx context.Context, on bool) error

	preloadHistory(s *Server, rm *room, sessionID string) string
	invalidateCache(s *Server)
	close()
}

// ---- 活跃原生流对话与托管中心 ----

type nativeQueuedPrompt struct {
	outboxID    string
	text        string
	attachments []string
	at          int64
}

type nativeChat struct {
	s         *Server
	drv       nativeDriver
	agent     string
	via       string
	name      string
	cwd       string
	createdAt int64

	streamMu sync.Mutex // 串行化流式缓冲（thoughtBuf / textBuf）与 rm.liveText / Entry 的有序落盘（锁序：streamMu → mu / rm.mu）

	mu                  sync.Mutex
	sessionID           string
	mode                string
	activeTurnMode      string // 当前在途轮次实际启动时锁定的权限模式（防止 Codex 中途切换模式后跨权限 steer）
	model               string
	effort              string
	ultracode           bool
	lastActive          int64
	lastActivity        string // 上一次写入 statusStore 的 Activity，避免每个 token delta 重写 agent-status.json
	running             bool
	bgTurn              bool // Claude 后台任务完成后自启的后续轮次正在运行
	closing             bool
	handoff             bool // 正在执行终端接力：阻断并发发送/休眠
	turnGen             uint64
	turnWorked          bool
	turnCancelled       bool
	turnCancel          context.CancelFunc
	queue               []nativeQueuedPrompt
	seenTools           map[string]bool
	seenResults         map[string]bool
	activePerms         map[string]func() // permID → 本地取消函数（向 CLI 回取消/拒绝）
	dismissPerms        map[string]func() // permID → 服务端撤回函数（仅收卡片，不向 CLI 回多余帧）
	serverPermKeys      map[string]string // serverKey → permID
	cancelledServerKeys map[string]bool   // 先于异步登记到达的 serverKey 撤回标记（防卡片泄漏）
	thoughtBuf          strings.Builder
	thoughtTS           string
	textBuf             strings.Builder
	textTS              string
	limits              []*RateWindow
	limitReached        string
}

type nativeHub struct {
	s     *Server
	mu    sync.Mutex
	chats map[string]*nativeChat
}

func newNativeHub(s *Server) *nativeHub {
	return &nativeHub{s: s, chats: map[string]*nativeChat{}}
}

func (h *nativeHub) get(name string) (*nativeChat, bool) {
	if h == nil {
		return nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	ch, ok := h.chats[name]
	return ch, ok
}

func (h *nativeHub) owned(name string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	_, ok := h.chats[name]
	h.mu.Unlock()
	return ok
}

func (h *nativeHub) has(name string) bool {
	ch, ok := h.get(name)
	return ok && ch.drv != nil && ch.drv.alive()
}

func (h *nativeHub) isRunning(name string) bool {
	ch, ok := h.get(name)
	if !ok || ch.drv == nil || !ch.drv.alive() {
		return false
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.running || ch.bgTurn
}

func (h *nativeHub) liveText(name string) string {
	ch, ok := h.get(name)
	if !ok || ch.drv == nil || !ch.drv.alive() {
		return ""
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.textBuf.String()
}

func (h *nativeHub) bySessionID(agent, sid string) (*nativeChat, bool) {
	if h == nil || sid == "" {
		return nil, false
	}
	agent = normAgent(agent)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ch := range h.chats {
		if ch.agent != agent || ch.drv == nil || !ch.drv.alive() {
			continue
		}
		ch.mu.Lock()
		curSID := ch.sessionID
		ch.mu.Unlock()
		if curSID == sid {
			return ch, true
		}
	}
	return nil, false
}

// nativeSessions 返回所有运行中的原生流对话（Claude / Codex），合入 tmuxSessions() 供侧栏与首页展示。
// 注意：此处只读过滤，绝不在此删除死条目，避免与退出监听器先标 Asleep 再删 hub 的顺序竞态。
func (s *Server) nativeSessions() []TmuxSession {
	if s == nil || s.native == nil {
		return nil
	}
	s.native.mu.Lock()
	list := make([]*nativeChat, 0, len(s.native.chats))
	for _, ch := range s.native.chats {
		if ch.drv == nil || !ch.drv.alive() {
			continue
		}
		list = append(list, ch)
	}
	s.native.mu.Unlock()

	out := make([]TmuxSession, 0, len(list))
	for _, ch := range list {
		ch.mu.Lock()
		last := ch.lastActive
		sid := ch.sessionID
		model := ch.model
		effort := ch.effort
		limits := append([]*RateWindow(nil), ch.limits...)
		limitReached := ch.limitReached
		ch.mu.Unlock()
		ts := TmuxSession{
			Name:       ch.name,
			Windows:    1,
			Created:    ch.createdAt,
			Activity:   last,
			Path:       ch.cwd,
			Command:    ch.agent + "-" + ch.via,
			Via:        ch.via,
			Output:     last,
			LastActive: max(last, ch.createdAt),
			Chat:       true,
			Agent:      ch.agent,
			SessionID:  sid,
		}
		if len(limits) > 0 || limitReached != "" {
			ts.Health = buildNativeHealth(model, effort, limits, limitReached)
		}
		out = append(out, ts)
	}
	return out
}

func buildNativeHealth(model, effort string, limits []*RateWindow, reached string) *AgentHealth {
	h := &AgentHealth{Level: "ok", Model: strings.TrimSpace(model + " " + effort)}
	now := time.Now().UnixMilli()
	allExpired := len(limits) > 0
	var maxPct float64
	var maxResets int64
	for _, w := range limits {
		if w == nil {
			continue
		}
		cp := *w
		if cp.ResetsAt > 0 && cp.ResetsAt <= now {
			cp.Pct, cp.ResetsAt = 0, 0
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
		h.Limit = max(int(maxPct+0.5), 1)
		h.Resets = maxResets
	}
	if reached != "" && !allExpired {
		h.note("error", "账号限额用完了（"+reached+"）")
	} else if h.Limit >= limitWarnAt {
		h.note("warn", fmt.Sprintf("账号限额已经用了 %d%%", h.Limit))
	}
	return h
}

// recoverNativeOnStart：rcweb 重启后旧的原生流子进程已随旧服务退出，把状态表里未休眠的原生流网页对话
// （!a.Scanned 且不存在真实 tmux / Orca 会话）标记为休眠（Asleep），发消息即原地 resume 唤醒。
func (s *Server) recoverNativeOnStart() {
	if s == nil || s.status == nil {
		return
	}
	now := time.Now().UnixMilli()
	for name, a := range s.status.chats() {
		if !nativeStreamAgent(a.Agent) || a.Scanned {
			continue
		}
		if a.Cwd == "" {
			continue
		}
		if _, ok := s.orca.chat(name); ok {
			continue
		}
		if _, ok := s.orca.term(name); ok || s.orca.unsure(name) {
			continue
		}
		if s.realTermHas(name) {
			continue
		}
		s.status.update(name, false, func(st *agentState) {
			st.Asleep = now
			st.Status = "idle"
			st.Activity = ""
			st.Pid = 0
		})
	}
}

func (h *nativeHub) shutdownAll() {
	if h == nil {
		return
	}
	h.mu.Lock()
	chats := make([]*nativeChat, 0, len(h.chats))
	for _, ch := range h.chats {
		chats = append(chats, ch)
	}
	h.chats = map[string]*nativeChat{}
	h.mu.Unlock()
	var wg sync.WaitGroup
	for _, ch := range chats {
		wg.Add(1)
		go func(c *nativeChat) {
			defer wg.Done()
			c.close()
		}(ch)
	}
	wg.Wait()
}

func (h *nativeHub) closeBySessionID(agent, sid string) {
	ch, ok := h.bySessionID(agent, sid)
	if !ok {
		return
	}
	h.closeChat(ch.name)
}

func (h *nativeHub) closeChat(name string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	ch := h.chats[name]
	delete(h.chats, name)
	h.mu.Unlock()
	if ch != nil {
		ch.close()
	}
}

func (ch *nativeChat) resetRoomDiskSync() {
	if ch == nil || ch.s == nil || ch.s.chats == nil {
		return
	}
	rm := ch.s.chats.room(ch.name)
	rm.mu.Lock()
	rm.path = ""
	rm.offset = 0
	rm.codex = codexReader{}
	rm.liveText = ""
	rm.turnOpen = false
	rm.mu.Unlock()
}

// tryBeginSleep 原子检查原生流对话是否空闲可休眠，并在确认后立即置 closing 阻断并发发送。
func (ch *nativeChat) tryBeginSleep() bool {
	if ch == nil {
		return true
	}
	ch.mu.Lock()
	if ch.closing || ch.handoff || ch.running || ch.bgTurn || len(ch.queue) > 0 || len(ch.activePerms) > 0 {
		ch.mu.Unlock()
		return false
	}
	ch.mu.Unlock()
	if ch.s != nil && ch.s.chats != nil && ch.s.chats.hasBackground(ch.name) {
		return false
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.closing || ch.handoff || ch.running || ch.bgTurn || len(ch.queue) > 0 || len(ch.activePerms) > 0 {
		return false
	}
	ch.closing = true
	return true
}

func (ch *nativeChat) close() {
	ch.mu.Lock()
	alreadyClosing := ch.closing
	ch.closing = true
	turnCancel := ch.turnCancel
	ch.turnCancel = nil
	cancels := make([]func(), 0, len(ch.activePerms))
	for _, fn := range ch.activePerms {
		cancels = append(cancels, fn)
	}
	clear(ch.activePerms)
	clear(ch.dismissPerms)
	clear(ch.serverPermKeys)
	clear(ch.cancelledServerKeys)
	ch.queue = nil
	ch.mu.Unlock()

	if alreadyClosing && ch.drv != nil && !ch.drv.alive() {
		return
	}
	if turnCancel != nil {
		turnCancel()
	}
	for _, fn := range cancels {
		fn()
	}
	if ch.drv != nil {
		if ch.drv.alive() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = ch.drv.interrupt()
			}()
			select {
			case <-done:
			case <-time.After(1500 * time.Millisecond):
			}
		}
		ch.drv.close()
		ch.resetRoomDiskSync()
		ch.drv.invalidateCache(ch.s)
	}
}

// resolveNativeSession 在指定项目归属下按完整 SID 解析磁盘上的 Claude / Codex 原生主会话
// （支持尚未产出首条用户消息的空会话以及 Codex archived_sessions/ 归档线程），严格校验项目归属并排除子代理。
func (s *Server) resolveNativeSession(projectPath, agent, sid string) (SessionInfo, bool) {
	if s == nil || sid == "" || projectPath == "" || !sessionIDRe.MatchString(sid) {
		return SessionInfo{}, false
	}
	switch normAgent(agent) {
	case agentClaude:
		for _, d := range s.sessionDirs(projectPath) {
			p := filepath.Join(d.dir, sid+".jsonl")
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				m := s.meta(p, fi)
				cwd := cmp.Or(m.cwd, projectPath)
				return SessionInfo{
					ID: sid, Agent: agentClaude, Title: m.title, Cwd: cwd, Worktree: d.worktree,
					Mtime: fi.ModTime().UnixMilli(), Size: fi.Size(), Archived: s.archive.has(sid), path: p,
				}, true
			}
		}
	case agentCodex:
		if f, _, ok := s.codexFindForProject(projectPath, sid); ok {
			_, wt := s.owner(f.cwd, refPaths(s.projectList()))
			info := s.codexInfo(f)
			info.Title, info.Worktree = s.codexTitle(f.path), wt
			return info, true
		}
	}
	return SessionInfo{}, false
}

// startNativeStreamChat 启动全新或续接已有会话的原生结构化流网页对话（Claude stream-json / Codex app-server）。
func (s *Server) startNativeStreamChat(name, dir, resume, newID, resumeTitle string, o ChatStart) (ChatInfo, error) {
	agent := normAgent(o.Agent)
	if !nativeStreamAgent(agent) {
		return ChatInfo{}, fmt.Errorf("%s 不支持原生流对话", agentName(agent))
	}
	mode := o.PermissionMode
	if mode == "" || !validMode(agent, mode) {
		mode = defaultMode(agent)
	}
	if s.native.has(name) {
		return ChatInfo{}, fmt.Errorf("对话 %s 已经在了", name)
	}
	if resume != "" {
		if existing, ok := s.native.bySessionID(agent, resume); ok && existing.name != name {
			return s.chatAfterStart(existing.name, o)
		}
	}

	now := time.Now().UnixMilli()
	ch := &nativeChat{
		s:                   s,
		agent:               agent,
		name:                name,
		cwd:                 dir,
		createdAt:           now,
		lastActive:          now,
		mode:                mode,
		model:               o.Model,
		effort:              o.Effort,
		ultracode:           o.Ultracode && agent == agentClaude,
		seenTools:           map[string]bool{},
		seenResults:         map[string]bool{},
		activePerms:         map[string]func(){},
		dismissPerms:        map[string]func(){},
		serverPermKeys:      map[string]string{},
		cancelledServerKeys: map[string]bool{},
	}
	if ch.model == "default" {
		ch.model = ""
	}

	cb := ch.callbacks()
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer bootCancel()

	var drv nativeDriver
	var initModel, initEffort string
	var err error
	switch agent {
	case agentClaude:
		drv, initModel, initEffort, err = startClaudeNativeDriver(bootCtx, s, dir, resume, newID, mode, o.Model, o.Effort, ch.ultracode, cb)
	case agentCodex:
		drv, initModel, initEffort, err = startCodexNativeDriver(bootCtx, s, dir, resume, mode, o.Model, o.Effort, cb)
	default:
		return ChatInfo{}, fmt.Errorf("%s 暂未实现原生流驱动", agentName(agent))
	}
	if err != nil {
		return ChatInfo{}, err
	}
	ch.drv = drv
	ch.via = drv.via()

	sid := cmp.Or(drv.sessionID(), resume, newID)
	if resume == "" && o.name == "" && sid != "" {
		if projPath, ok := s.projectPath(o.Project); ok {
			cand := chatNameFor(agent, projPath, sid)
			// 仅当目标名称在原生/休眠/终端空间均未冲突时改名；否则沿用唯一 UUIDv4 派生的原 name，防止覆盖或串历史
			if cand != "" && !s.native.owned(cand) && !s.acp.owned(cand) && !s.asleep(cand) && !s.realTermHas(cand) {
				ch.name = cand
			}
		}
	}
	ch.sessionID = sid
	if initModel != "" && ch.model == "" {
		ch.model = initModel
	}
	if initEffort != "" && ch.effort == "" {
		ch.effort = initEffort
	}

	// 先在 nativeHub 中完成原子占位校验，确认归属后再操作共享 room，防止碰撞对话污染彼此 room.entries。
	s.native.mu.Lock()
	if existing, ok := s.native.chats[ch.name]; ok && existing.drv != nil && existing.drv.alive() {
		s.native.mu.Unlock()
		drv.close()
		return ChatInfo{}, fmt.Errorf("对话 %s 已经在了", ch.name)
	}
	s.native.chats[ch.name] = ch
	s.native.mu.Unlock()

	// 初始化 rm.agyRun 为非 nil 空切片；全新会话彻底清空可能残留的旧 room 历史，恢复会话则预载入磁盘记录。
	rm := s.chats.room(ch.name)
	rm.mu.Lock()
	rm.agyRun = []Subagent{}
	if resume == "" {
		rm.entries = nil
		rm.base = 0
		rm.path = ""
		rm.offset = 0
		rm.codex = codexReader{}
		rm.usage = nil
		rm.usageAt = 0
		rm.peak = 0
		rm.liveText = ""
		rm.turnOpen = false
		rm.actual = ""
		rm.actualT = ""
		rm.running = []Subagent{}
	} else {
		loadedTitle := drv.preloadHistory(s, rm, sid)
		if resumeTitle == "" {
			resumeTitle = loadedTitle
		}
	}
	rm.mu.Unlock()

	// 子进程非主动关闭退出时由单一监听器顺序收尾：先取消在途轮次/权限并标记休眠，再移除 hub 注册，防止 status.sync 竞态删条
	go func() {
		<-drv.exited()
		ch.mu.Lock()
		wasClosing := ch.closing
		ch.closing = true
		turnCancel := ch.turnCancel
		ch.turnCancel = nil
		cancels := make([]func(), 0, len(ch.activePerms))
		for _, fn := range ch.activePerms {
			cancels = append(cancels, fn)
		}
		clear(ch.activePerms)
		clear(ch.dismissPerms)
		clear(ch.serverPermKeys)
		clear(ch.cancelledServerKeys)
		ch.mu.Unlock()
		if turnCancel != nil {
			turnCancel()
		}
		for _, fn := range cancels {
			fn()
		}
		ch.resetRoomDiskSync()
		if !wasClosing {
			log.Printf("%s 原生流会话 %s 意外退出: %s", agentName(agent), ch.name, oneLine(drv.stderrText(), 240))
			s.status.update(ch.name, false, func(a *agentState) {
				if a.Asleep == 0 {
					a.Asleep = time.Now().UnixMilli()
					a.Status = "idle"
					a.Activity = ""
					a.Pid = 0
				}
			})
		}
		s.native.mu.Lock()
		if s.native.chats[ch.name] == ch {
			delete(s.native.chats, ch.name)
		}
		s.native.mu.Unlock()
		drv.invalidateCache(s)
	}()

	uc := ""
	if agent == agentClaude {
		if ch.ultracode {
			uc = "on"
		} else {
			uc = "off"
		}
	}
	transcript := ""
	if sid != "" {
		transcript = s.transcriptPath(agentState{Agent: agent, SessionID: sid, Cwd: dir})
	}
	win := 0
	if agent == agentClaude && strings.Contains(strings.ToLower(ch.model), "[1m]") {
		win = 1_000_000
	}
	s.status.update(ch.name, true, func(a *agentState) {
		*a = agentState{
			Agent:       agent,
			Scanned:     false,
			Pid:         drv.pid(),
			SessionID:   sid,
			Cwd:         dir,
			Transcript:  transcript,
			Status:      "idle",
			Model:       ch.model,
			Effort:      ch.effort,
			Mode:        mode,
			Window:      win,
			Ultracode:   uc,
			UltracodeAt: now,
			Title:       resumeTitle,
			Since:       now,
			ModelAt:     now,
			EffortAt:    now,
		}
	})
	drv.setSuppressUpdates(false)
	return s.chatAfterStart(ch.name, o)
}

// ---- 统一回调实现（将驱动事件汇流至 room & statusStore） ----

func (ch *nativeChat) callbacks() nativeCallbacks {
	return nativeCallbacks{
		OnSessionID:        ch.onSessionID,
		OnThoughtDelta:     ch.onThoughtDelta,
		OnTextDelta:        ch.onTextDelta,
		OnCompleteThought:  ch.onCompleteThought,
		OnCompleteText:     ch.onCompleteText,
		OnToolStart:        ch.onToolStart,
		OnToolResult:       ch.onToolResult,
		OnEntry:            ch.onEntry,
		OnPermission:       ch.onPermission,
		OnPermissionCancel: ch.onPermissionCancel,
		OnUsage:            ch.onUsage,
		OnRateLimits:       ch.onRateLimits,
		OnMeta:             ch.onMeta,
		OnTitle:            ch.onTitle,
		OnActivity:         ch.onActivity,
		OnSubagents:        ch.onSubagents,
		OnBgTurnDone:       ch.onBgTurnDone,
		OnWorked:           ch.onWorked,
	}
}

func (ch *nativeChat) onSessionID(sid string) {
	sid = strings.TrimSpace(sid)
	if sid == "" {
		return
	}
	ch.mu.Lock()
	changed := ch.sessionID != sid
	ch.sessionID = sid
	ch.mu.Unlock()
	if !changed {
		return
	}
	transcript := ch.s.transcriptPath(agentState{Agent: ch.agent, SessionID: sid, Cwd: ch.cwd})
	ch.s.status.update(ch.name, false, func(a *agentState) {
		a.SessionID = sid
		if transcript != "" {
			a.Transcript = transcript
		}
	})
}

func (ch *nativeChat) emitEntries(entries []Entry, ctxUpdated bool) {
	if len(entries) == 0 && !ctxUpdated {
		return
	}
	rm := ch.s.chats.room(ch.name)
	a, ok := ch.s.status.chat(ch.name)
	rm.mu.Lock()
	for _, e := range entries {
		rm.entries = append(rm.entries, e)
		if e.Role == "assistant" && e.Model != "" {
			rm.actual, rm.actualT = e.Model, e.TS
		}
		if e.Role == "user" || slices.ContainsFunc(e.Blocks, func(b Block) bool { return b.T == "text" }) {
			rm.liveText = ""
		}
	}
	if len(rm.entries) > sessionLimit {
		cut := len(rm.entries) - sessionLimit
		rm.entries = rm.entries[cut:]
		rm.base += cut
	}
	for _, e := range liteEntries(entries) {
		rm.broadcastLocked(map[string]any{"type": "entry", "entry": e})
	}
	if ok {
		info := ch.s.chats.infoLocked(rm, a)
		if st := mustString(info); st != rm.lastState {
			rm.lastState = st
			rm.broadcastLocked(map[string]any{"type": "state", "chat": info})
		}
		if ctxUpdated {
			cu := ch.s.chats.contextLocked(rm, a, info)
			if cs := mustString(cu); cs != rm.lastCtx {
				rm.lastCtx = cs
				rm.broadcastLocked(map[string]any{"type": "context", "context": cu})
			}
		}
	}
	rm.mu.Unlock()
}

func (ch *nativeChat) flushThoughtLocked(fallbackTS string) (Entry, bool) {
	txt := ch.thoughtBuf.String()
	ch.thoughtBuf.Reset()
	ts := cmp.Or(ch.thoughtTS, fallbackTS)
	ch.thoughtTS = ""
	if strings.TrimSpace(txt) == "" {
		return Entry{}, false
	}
	return Entry{
		Role:   "assistant",
		TS:     ts,
		Model:  ch.model,
		Blocks: []Block{{T: "thinking", Text: clip(txt, maxTextLen)}},
	}, true
}

func (ch *nativeChat) flushTextLocked(fallbackTS string) (Entry, bool) {
	txt := ch.textBuf.String()
	ch.textBuf.Reset()
	ts := cmp.Or(ch.textTS, fallbackTS)
	ch.textTS = ""
	if strings.TrimSpace(txt) == "" {
		return Entry{}, false
	}
	ch.turnWorked = true
	return Entry{
		Role:   "assistant",
		TS:     ts,
		Model:  ch.model,
		Blocks: []Block{{T: "text", Text: clip(txt, maxTextLen)}},
	}, true
}

func (ch *nativeChat) flushStreams() {
	ch.streamMu.Lock()
	defer ch.streamMu.Unlock()
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	var out []Entry
	ch.mu.Lock()
	if e, ok := ch.flushThoughtLocked(ts); ok {
		out = append(out, e)
	}
	if e, ok := ch.flushTextLocked(ts); ok {
		out = append(out, e)
	}
	ch.mu.Unlock()
	ch.emitEntries(out, false)
}

func (ch *nativeChat) onThoughtDelta(txt string) {
	if txt == "" {
		return
	}
	now := time.Now()
	ts := now.UTC().Format(time.RFC3339Nano)
	var flushed []Entry
	ch.streamMu.Lock()
	ch.mu.Lock()
	ch.lastActive = now.UnixMilli()
	if e, ok := ch.flushTextLocked(ts); ok {
		flushed = append(flushed, e)
	}
	if ch.thoughtTS == "" {
		ch.thoughtTS = ts
	}
	ch.thoughtBuf.WriteString(txt)
	ch.mu.Unlock()
	ch.emitEntries(flushed, false)
	ch.streamMu.Unlock()
	ch.onActivity("thinking")
}

func (ch *nativeChat) onTextDelta(txt string) {
	if txt == "" {
		return
	}
	now := time.Now()
	ts := now.UTC().Format(time.RFC3339Nano)
	var flushed []Entry
	ch.streamMu.Lock()
	ch.mu.Lock()
	ch.lastActive = now.UnixMilli()
	if e, ok := ch.flushThoughtLocked(ts); ok {
		flushed = append(flushed, e)
	}
	if ch.textTS == "" {
		ch.textTS = ts
	}
	ch.textBuf.WriteString(txt)
	ch.mu.Unlock()
	if len(flushed) > 0 {
		ch.emitEntries(flushed, false)
	}
	rm := ch.s.chats.room(ch.name)
	rm.mu.Lock()
	rm.liveText += txt
	rm.broadcastLocked(map[string]any{"type": "delta", "text": txt})
	rm.mu.Unlock()
	ch.streamMu.Unlock()
	ch.onActivity("text")
}

func (ch *nativeChat) onCompleteThought(txt, model, ts string) {
	now := time.Now()
	ts = cmp.Or(ts, now.UTC().Format(time.RFC3339Nano))
	var out []Entry
	ch.streamMu.Lock()
	ch.mu.Lock()
	ch.lastActive = now.UnixMilli()
	if e, ok := ch.flushTextLocked(ts); ok {
		out = append(out, e)
	}
	buffered := ch.thoughtBuf.String()
	ch.thoughtBuf.Reset()
	bts := cmp.Or(ch.thoughtTS, ts)
	ch.thoughtTS = ""
	final := strings.TrimSpace(txt)
	if final == "" {
		final = strings.TrimSpace(buffered)
	}
	if final != "" {
		m := cmp.Or(model, ch.model)
		out = append(out, Entry{
			Role:   "assistant",
			TS:     bts,
			Model:  m,
			Blocks: []Block{{T: "thinking", Text: clip(final, maxTextLen)}},
		})
	}
	ch.mu.Unlock()
	ch.emitEntries(out, false)
	ch.streamMu.Unlock()
	if len(out) > 0 {
		ch.onActivity("thinking")
	}
}

func (ch *nativeChat) onCompleteText(txt, model, ts string) {
	now := time.Now()
	ts = cmp.Or(ts, now.UTC().Format(time.RFC3339Nano))
	var out []Entry
	ch.streamMu.Lock()
	ch.mu.Lock()
	ch.lastActive = now.UnixMilli()
	if e, ok := ch.flushThoughtLocked(ts); ok {
		out = append(out, e)
	}
	buffered := ch.textBuf.String()
	ch.textBuf.Reset()
	bts := cmp.Or(ch.textTS, ts)
	ch.textTS = ""
	final := txt
	if strings.TrimSpace(final) == "" {
		final = buffered
	}
	if strings.TrimSpace(final) != "" {
		// Claude 断线/错误产生的 <synthetic> 合成文本不算有效进展，避免重置自动重试计数造成无限 1s 重试
		isSynthetic := model == "<synthetic>" || retryable(final)
		if !isSynthetic {
			ch.turnWorked = true
		}
		m := cmp.Or(model, ch.model)
		if model == "<synthetic>" {
			m = ""
		}
		out = append(out, Entry{
			Role:   "assistant",
			TS:     bts,
			Model:  m,
			Blocks: []Block{{T: "text", Text: clip(final, maxTextLen)}},
		})
	}
	ch.mu.Unlock()
	ch.emitEntries(out, false)
	ch.streamMu.Unlock()
	if len(out) > 0 && model != "<synthetic>" {
		ch.onActivity("text")
	}
}

func (ch *nativeChat) onToolStart(callID, name string, input json.RawMessage, files []FileChange, ts string) {
	if callID == "" {
		callID = "tc-" + newID()
	}
	now := time.Now()
	ts = cmp.Or(ts, now.UTC().Format(time.RFC3339Nano))
	var out []Entry
	ch.streamMu.Lock()
	ch.mu.Lock()
	ch.lastActive = now.UnixMilli()
	if e, ok := ch.flushThoughtLocked(ts); ok {
		out = append(out, e)
	}
	if e, ok := ch.flushTextLocked(ts); ok {
		out = append(out, e)
	}
	if !ch.seenTools[callID] {
		ch.seenTools[callID] = true
		if len(files) == 0 {
			files = fileChanges(name, input, false)
		}
		out = append(out, Entry{
			Role: "assistant",
			TS:   ts,
			Blocks: []Block{{
				T:     "tool_use",
				ID:    callID,
				Name:  name,
				Input: clipInput(input),
				Files: files,
			}},
		})
	}
	ch.mu.Unlock()
	ch.emitEntries(out, false)
	ch.streamMu.Unlock()
	if len(out) > 0 {
		ch.setActivity("tool:"+name, true)
	}
}

func (ch *nativeChat) onToolResult(callID, text string, isErr bool, files []FileChange, ts string) {
	now := time.Now()
	ts = cmp.Or(ts, now.UTC().Format(time.RFC3339Nano))
	var out []Entry
	ch.streamMu.Lock()
	ch.mu.Lock()
	ch.lastActive = now.UnixMilli()
	if e, ok := ch.flushThoughtLocked(ts); ok {
		out = append(out, e)
	}
	if e, ok := ch.flushTextLocked(ts); ok {
		out = append(out, e)
	}
	if callID == "" || !ch.seenResults[callID] {
		if callID != "" {
			ch.seenResults[callID] = true
		}
		ch.turnWorked = true
		out = append(out, Entry{
			Role: "user",
			TS:   ts,
			Blocks: []Block{{
				T:       "tool_result",
				ID:      callID,
				Text:    clip(text, maxResultLen),
				IsError: isErr,
				Files:   files,
			}},
		})
	}
	ch.mu.Unlock()
	ch.emitEntries(out, false)
	ch.streamMu.Unlock()
	// tool_result 属于工具回报而非模型新生成：仅在已有活跃轮次时更新活动提示，绝不因迟到/重复结果凭空建立 bgTurn
	if len(out) > 0 {
		ch.setActivity("thinking", false)
	}
}

func (ch *nativeChat) onEntry(e Entry) {
	ch.streamMu.Lock()
	defer ch.streamMu.Unlock()
	ts := cmp.Or(e.TS, time.Now().UTC().Format(time.RFC3339Nano))
	var out []Entry
	ch.mu.Lock()
	if fe, ok := ch.flushThoughtLocked(ts); ok {
		out = append(out, fe)
	}
	if fe, ok := ch.flushTextLocked(ts); ok {
		out = append(out, fe)
	}
	ch.mu.Unlock()
	out = append(out, e)
	ch.emitEntries(out, false)
}

func (ch *nativeChat) onUsage(cu *ContextUsage) {
	if cu == nil {
		return
	}
	nowMS := time.Now().UnixMilli()
	rm := ch.s.chats.room(ch.name)
	rm.mu.Lock()
	if cu.TotalTokens > 0 || rm.usage == nil {
		cp := *cu
		if cp.Model == "" {
			ch.mu.Lock()
			cp.Model = ch.model
			ch.mu.Unlock()
		}
		rm.usage = &cp
		rm.usageAt = nowMS
		if cp.TotalTokens > rm.peak {
			rm.peak = cp.TotalTokens
		}
	}
	rm.mu.Unlock()
	ch.emitEntries(nil, true)
}

func (ch *nativeChat) onRateLimits(limits []*RateWindow, reached string) {
	ch.mu.Lock()
	ch.limits = limits
	ch.limitReached = reached
	ch.mu.Unlock()
}

func (ch *nativeChat) onMeta(model, effort, mode string, ultracode *bool) {
	nowMS := time.Now().UnixMilli()
	ch.mu.Lock()
	applyModel := ""
	if model != "" {
		// Claude system/init 回报的基础模型名不含 [1m]（如 claude-opus-5-6）：
		// 若用户选了 default（ch.model==""）或已选带 [1m] 规格，绝不覆写剥离 [1m]，避免上下文错算为 200k 且休眠恢复降级
		preserve := ch.agent == agentClaude && (ch.model == "" ||
			(strings.Contains(strings.ToLower(ch.model), "[1m]") && !strings.Contains(strings.ToLower(model), "[1m]")))
		if !preserve {
			ch.model = model
			applyModel = model
		}
	}
	if effort != "" {
		ch.effort = effort
	}
	if mode != "" && validMode(ch.agent, mode) {
		ch.mode = mode
	}
	if ultracode != nil && ch.agent == agentClaude {
		ch.ultracode = *ultracode
	}
	ch.mu.Unlock()
	if applyModel == "" && effort == "" && (mode == "" || !validMode(ch.agent, mode)) && ultracode == nil {
		return
	}
	ch.s.status.update(ch.name, false, func(a *agentState) {
		if applyModel != "" {
			a.Model, a.ModelAt = applyModel, nowMS
		}
		if effort != "" {
			a.Effort, a.EffortAt = effort, nowMS
		}
		if mode != "" && validMode(ch.agent, mode) {
			a.Mode = mode
		}
		if ultracode != nil && ch.agent == agentClaude {
			if *ultracode {
				a.Ultracode = "on"
			} else {
				a.Ultracode = "off"
			}
			a.UltracodeAt = nowMS
		}
	})
}

func (ch *nativeChat) onTitle(title string) {
	title = strings.TrimSpace(title)
	if title == "" {
		return
	}
	ch.s.status.update(ch.name, false, func(a *agentState) {
		if a.Name == "" {
			a.Title = oneLine(title, 80)
		}
	})
}

func (ch *nativeChat) isBusyLocked() bool {
	return ch.running || ch.bgTurn
}

func (ch *nativeChat) onActivity(act string) {
	ch.setActivity(act, true)
}

func (ch *nativeChat) setActivity(act string, allowBgStart bool) {
	if act == "" {
		return
	}
	ch.mu.Lock()
	enterBg := allowBgStart && !ch.running && !ch.closing && ch.agent == agentClaude
	wasBg := ch.bgTurn
	if enterBg {
		ch.bgTurn = true
	}
	if !ch.isBusyLocked() {
		ch.mu.Unlock()
		return
	}
	if ch.lastActivity == act && (!enterBg || wasBg) {
		ch.mu.Unlock()
		return
	}
	ch.lastActivity = act
	ch.mu.Unlock()
	if enterBg && !wasBg {
		rm := ch.s.chats.room(ch.name)
		rm.mu.Lock()
		rm.turnOpen = true
		rm.mu.Unlock()
	}
	ch.s.status.update(ch.name, false, func(a *agentState) {
		if enterBg {
			if a.Status != "waiting" {
				a.Status = "running"
				a.Detail = ""
			}
			a.Activity = act
			return
		}
		if a.Status == "running" {
			a.Activity = act
		}
	})
}

func (ch *nativeChat) onSubagents(subs []Subagent) {
	if subs == nil {
		subs = []Subagent{}
	}
	rm := ch.s.chats.room(ch.name)
	a, ok := ch.s.status.chat(ch.name)
	rm.mu.Lock()
	rm.agyRun = subs
	rm.running = subs
	rm.agyRunAt = time.Now()
	if j := mustString(subs); j != rm.lastAgents {
		rm.lastAgents = j
		rm.broadcastLocked(map[string]any{"type": "agents", "agents": subs})
	}
	if ok {
		info := ch.s.chats.infoLocked(rm, a)
		if st := mustString(info); st != rm.lastState {
			rm.lastState = st
			rm.broadcastLocked(map[string]any{"type": "state", "chat": info})
		}
	}
	rm.mu.Unlock()
	ch.syncIdleBackgroundStatus()
}

func (ch *nativeChat) syncIdleBackgroundStatus() {
	ch.mu.Lock()
	busy := ch.isBusyLocked() || ch.closing || len(ch.activePerms) > 0
	ch.mu.Unlock()
	if busy || ch.s == nil || ch.s.status == nil {
		return
	}
	rm := ch.s.chats.room(ch.name)
	rm.mu.Lock()
	hasBg := slices.ContainsFunc(rm.running, func(ag Subagent) bool { return ag.Background })
	rm.mu.Unlock()
	cur, ok := ch.s.status.get(ch.name)
	if !ok {
		return
	}
	watched := ch.s.status.watched(ch.name)
	// Claude 收到最后一个 <task-notification> 后紧接着会自启后续处理轮次并由 onBgTurnDone 收尾，
	// 此处不提前把 background 翻成 done，避免 background → done → running → done 闪变；
	// 非 Claude（Codex）不会自启后续轮次，在此原子切出 background 并对未查看会话补发 1 条「做完了」通知。
	needEnterBg := hasBg && (cur.Status == "idle" || cur.Status == "done")
	needLeaveBg := !hasBg && cur.Status == "background" && ch.agent != agentClaude
	if !needEnterBg && !needLeaveBg {
		return
	}
	notifyDone := false
	ch.s.status.update(ch.name, false, func(a *agentState) {
		switch {
		case hasBg && (a.Status == "idle" || a.Status == "done"):
			a.Status = "background"
		case !hasBg && a.Status == "background" && ch.agent != agentClaude:
			if watched {
				a.Status = "idle"
			} else {
				a.Status = "done"
				notifyDone = true
			}
		}
	})
	if notifyDone {
		ch.s.status.note(ch.name, Notice{
			Kind:  "done",
			Title: agentName(ch.agent) + " 做完了",
			Tmux:  ch.name,
		})
	}
}

// finalizeTurnOutcome 统一收口用户轮次与后台自启轮次的取消裁决、状态提交、通知与 result 广播。
func (ch *nativeChat) finalizeTurnOutcome(outcome nativeTurnOutcome, err error, durMS, endMS int64, isBgTurn, worked, wasCancelled bool, sid string) {
	rm := ch.s.chats.room(ch.name)
	// 统一取消裁决：只要本轮由用户主动中断且子进程存活，无论 CLI 回传何种 subtype（如 Claude 的 error_during_execution），一律归为 cancelled
	if wasCancelled && ch.drv != nil && ch.drv.alive() {
		err = nil
		outcome.StopReason = "cancelled"
	}

	switch {
	case err != nil || outcome.StopReason == "error":
		msg := outcome.ErrorMsg
		if msg == "" && err != nil {
			msg = err.Error()
		}
		msg = oneLine(cmp.Or(msg, "执行出错"), 240)
		retrying := false
		if !isBgTurn {
			retrying = ch.s.chats.nativeRetry(ch.name, ch.agent, sid, outcome.ErrorKind, msg, worked)
		}
		ch.s.status.update(ch.name, false, func(a *agentState) {
			a.Status = "error"
			a.Activity = ""
			a.Detail = msg
			a.Since = endMS
		})
		rm.mu.Lock()
		rm.broadcastLocked(map[string]any{"type": "result", "ok": false, "subtype": "error", "cost": outcome.CostUSD, "durationMs": durMS})
		rm.mu.Unlock()
		if !retrying && ch.s.status != nil {
			ch.s.status.note(ch.name, Notice{
				Kind:  "error",
				Title: agentName(ch.agent) + " 出错了",
				Body:  msg,
				Tmux:  ch.name,
			})
		}
	case outcome.StopReason == "cancelled":
		ch.s.chats.retries.mu.Lock()
		ch.s.chats.retries.dropLocked(ch.name)
		ch.s.chats.retries.mu.Unlock()
		ch.mu.Lock()
		hasQueued := len(ch.queue) > 0
		ch.mu.Unlock()
		if !hasQueued {
			hasBg := ch.s.chats != nil && ch.s.chats.hasBackground(ch.name)
			nextStatus := "idle"
			if hasBg {
				nextStatus = "background"
			}
			ch.s.status.update(ch.name, false, func(a *agentState) {
				a.Status = nextStatus
				a.Activity = ""
				a.Detail = ""
				a.Since = endMS
			})
		}
		rm.mu.Lock()
		rm.broadcastLocked(map[string]any{"type": "result", "ok": false, "subtype": "cancelled", "cost": outcome.CostUSD, "durationMs": durMS})
		rm.mu.Unlock()
	default:
		ch.s.chats.retries.mu.Lock()
		ch.s.chats.retries.dropLocked(ch.name)
		ch.s.chats.retries.mu.Unlock()
		ch.mu.Lock()
		hasQueued := len(ch.queue) > 0
		ch.mu.Unlock()
		if !hasQueued {
			hasBg := ch.s.chats != nil && ch.s.chats.hasBackground(ch.name)
			watched := ch.s.status != nil && ch.s.status.watched(ch.name)
			nextStatus := "done"
			if hasBg {
				nextStatus = "background"
			} else if watched {
				nextStatus = "idle"
			}
			ch.s.status.update(ch.name, false, func(a *agentState) {
				a.Status = nextStatus
				a.Activity = ""
				a.Detail = ""
				a.Since = endMS
			})
			if !hasBg && !watched && ch.s.status != nil {
				ch.s.status.note(ch.name, Notice{
					Kind:  "done",
					Title: agentName(ch.agent) + " 做完了",
					Tmux:  ch.name,
				})
			}
		}
		rm.mu.Lock()
		rm.broadcastLocked(map[string]any{
			"type":       "result",
			"ok":         true,
			"subtype":    "success",
			"cost":       outcome.CostUSD,
			"durationMs": durMS,
		})
		rm.mu.Unlock()
	}
}

func (ch *nativeChat) onBgTurnDone(outcome nativeTurnOutcome) {
	ch.flushStreams()

	endMS := time.Now().UnixMilli()
	ch.mu.Lock()
	if ch.running || ch.closing {
		ch.mu.Unlock()
		return
	}
	wasCancelled := ch.turnCancelled
	ch.bgTurn = true // 收尾期间保持忙态，阻止并发发送抢跑覆写状态
	ch.lastActive = endMS
	ch.lastActivity = ""
	sid := ch.sessionID
	leftoverPerms := make([]func(), 0, len(ch.activePerms))
	for _, fn := range ch.activePerms {
		leftoverPerms = append(leftoverPerms, fn)
	}
	clear(ch.activePerms)
	clear(ch.dismissPerms)
	clear(ch.serverPermKeys)
	ch.mu.Unlock()

	for _, fn := range leftoverPerms {
		fn()
	}

	rm := ch.s.chats.room(ch.name)
	rm.mu.Lock()
	rm.turnOpen = false
	rm.liveText = ""
	if outcome.ActualModel != "" {
		rm.actual, rm.actualT = outcome.ActualModel, time.Now().UTC().Format(time.RFC3339Nano)
	}
	rm.mu.Unlock()

	// 凡到达此处的均是 Claude 在无活跃用户轮次时发出的真实 result 帧（含零 token 自启轮次），统一走终态收尾
	ch.finalizeTurnOutcome(outcome, nil, outcome.DurationMS, endMS, true, false, wasCancelled, sid)

	// 原子释放 bgTurn；若后台自启轮次收尾期间有新消息排队，直接无缝接续启动用户轮次
	var next *nativeQueuedPrompt
	ch.mu.Lock()
	ch.bgTurn = false
	ch.turnCancelled = false
	if !ch.closing && len(ch.queue) > 0 && ch.drv != nil && ch.drv.alive() {
		q := ch.queue[0]
		ch.queue = ch.queue[1:]
		next = &q
		ch.running = true
		ch.turnGen++
		ch.turnWorked = false
		ch.turnCancelled = false
		ch.activeTurnMode = ch.mode
	}
	ch.mu.Unlock()
	if next != nil {
		ch.s.chats.pushNativeQueue(ch.name)
		go ch.runTurnLoop(*next, false)
	}
}

func (ch *nativeChat) onWorked() {
	ch.mu.Lock()
	ch.turnWorked = true
	ch.mu.Unlock()
}

func (ch *nativeChat) onPermissionCancel(serverKey string) {
	if serverKey == "" {
		return
	}
	ch.mu.Lock()
	permID := ch.serverPermKeys[serverKey]
	var dismissFn func()
	if permID != "" {
		dismissFn = ch.dismissPerms[permID]
		delete(ch.activePerms, permID)
		delete(ch.dismissPerms, permID)
		delete(ch.serverPermKeys, serverKey)
	} else {
		// 服务端撤回先于异步 goroutine 登记到达：记录撤回标记，阻止后续泄漏悬挂卡片
		if ch.cancelledServerKeys == nil {
			ch.cancelledServerKeys = map[string]bool{}
		}
		ch.cancelledServerKeys[serverKey] = true
	}
	ch.mu.Unlock()
	if dismissFn != nil {
		dismissFn()
	}
}

func (ch *nativeChat) onPermission(p nativePermRequest) {
	ch.flushStreams()

	ch.mu.Lock()
	if p.ServerKey != "" && ch.cancelledServerKeys[p.ServerKey] {
		delete(ch.cancelledServerKeys, p.ServerKey)
		ch.mu.Unlock()
		return // 服务端已提前撤回：既不挂卡片，也不回多余响应帧
	}
	permGen := ch.turnGen
	// 允许活跃用户轮次以及未被取消的 Claude 后台任务自启轮次弹出审批卡片
	turnActive := !ch.closing && !ch.handoff && !ch.turnCancelled && (ch.running || ch.agent == agentClaude)
	wasUserTurn := ch.running
	ch.mu.Unlock()
	if !turnActive {
		if p.Cancel != nil {
			p.Cancel()
		}
		return
	}

	permID := "nat-" + newID()
	rawIn := p.Input
	if len(rawIn) == 0 {
		rawIn = json.RawMessage("{}")
	}
	req := &PermissionReq{
		ID:        permID,
		Tool:      cmp.Or(p.Tool, "Tool"),
		Input:     clipInput(rawIn),
		CanAlways: p.CanAlways,
		rawInput:  rawIn,
		answer:    make(chan PermissionAnswer, 1),
		release:   make(chan struct{}),
		hold:      make(chan struct{}),
	}
	if s := strings.TrimSpace(string(p.Suggestions)); s != "" && s != "null" && s != "[]" {
		req.suggestions = p.Suggestions
		req.Always = describeSuggestions(p.Suggestions)
		req.CanAlways = true
	}

	var fire <-chan time.Time
	var timer *time.Timer
	if auto := ch.s.autoApprove(); auto > 0 && !mustAsk[req.Tool] && !isACPQuestionTool(req.Tool) {
		req.AutoAt = time.Now().Add(auto).UnixMilli()
		timer = time.NewTimer(auto)
		fire = timer.C
	}

	cancelCh := make(chan struct{})
	cancelOnce := sync.Once{}
	cancelFn := func() { cancelOnce.Do(func() { close(cancelCh) }) }

	dismissCh := make(chan struct{})
	dismissOnce := sync.Once{}
	dismissFn := func() { dismissOnce.Do(func() { close(dismissCh) }) }

	ch.mu.Lock()
	if p.ServerKey != "" && ch.cancelledServerKeys[p.ServerKey] {
		delete(ch.cancelledServerKeys, p.ServerKey)
		ch.mu.Unlock()
		if timer != nil {
			timer.Stop()
		}
		return
	}
	invalid := ch.closing || ch.handoff || ch.turnCancelled || (wasUserTurn && (!ch.running || ch.turnCancel == nil || ch.turnGen != permGen))
	if invalid {
		ch.mu.Unlock()
		if timer != nil {
			timer.Stop()
		}
		if p.Cancel != nil {
			p.Cancel()
		}
		return
	}
	if ch.activePerms == nil {
		ch.activePerms = map[string]func(){}
	}
	if ch.dismissPerms == nil {
		ch.dismissPerms = map[string]func(){}
	}
	if ch.serverPermKeys == nil {
		ch.serverPermKeys = map[string]string{}
	}
	ch.activePerms[permID] = cancelFn
	ch.dismissPerms[permID] = dismissFn
	if p.ServerKey != "" {
		ch.serverPermKeys[p.ServerKey] = permID
	}
	ch.lastActivity = ""
	ch.mu.Unlock()

	rm := ch.s.chats.room(ch.name)
	rm.mu.Lock()
	rm.pending = append(rm.pending, req)
	rm.broadcastLocked(map[string]any{"type": "permission", "req": req, "now": time.Now().UnixMilli()})
	rm.mu.Unlock()

	before := ""
	ch.s.status.update(ch.name, false, func(a *agentState) {
		if a.Status != "waiting" {
			before = a.Status
		}
		a.Status = "waiting"
		a.Pending = req.Tool
		a.Detail = pendingTitle(agentName(ch.agent), req.Tool)
		a.Since = time.Now().UnixMilli()
	})
	if ch.s.status != nil {
		ch.s.status.note(ch.name, Notice{
			Kind:  "waiting",
			Title: pendingTitle(agentName(ch.agent), req.Tool),
			Body:  pendingText(req.Tool, rawIn),
			Tmux:  ch.name,
		})
	}

	defer func() {
		if timer != nil {
			timer.Stop()
		}
		ch.mu.Lock()
		delete(ch.activePerms, permID)
		delete(ch.dismissPerms, permID)
		if p.ServerKey != "" && ch.serverPermKeys[p.ServerKey] == permID {
			delete(ch.serverPermKeys, p.ServerKey)
		}
		ch.lastActivity = ""
		turnLive := ch.turnCancel != nil || ch.bgTurn
		ch.mu.Unlock()

		// 无在途主轮次（例如 background 态下后台子代理审批，或主轮次已收尾后卡片才撤回）时一律恢复原态（background/idle），绝不误写 running 卡死主会话
		next := "running"
		if !turnLive {
			next = cmp.Or(before, "idle")
			if next == "running" {
				next = "idle"
			}
		}

		rm.mu.Lock()
		for i, item := range rm.pending {
			if item.ID == permID {
				rm.pending = append(rm.pending[:i], rm.pending[i+1:]...)
				break
			}
		}
		stillWaiting := len(rm.pending) > 0
		rm.mu.Unlock()

		if !stillWaiting {
			ch.s.status.update(ch.name, false, func(a *agentState) {
				if a.Status == "waiting" {
					a.Status = next
					a.Pending = ""
					a.Detail = ""
				}
			})
		}
		a, ok := ch.s.status.chat(ch.name)
		rm.mu.Lock()
		done := map[string]any{"type": "permission_done", "id": permID}
		if ok {
			info := ch.s.chats.infoLocked(rm, a)
			rm.lastState, done["chat"] = mustString(info), info
		}
		rm.broadcastLocked(done)
		rm.mu.Unlock()
	}()

	hold := req.hold
	for {
		select {
		case ans := <-req.answer:
			// 严格校验枚举，未知或空 choice 默认拒绝
			if ans.Choice != "allow" && ans.Choice != "always" {
				ans.Choice = "deny"
			}
			if p.Respond != nil {
				_ = p.Respond(ans)
			}
			return
		case <-hold:
			hold, fire = nil, nil
			if timer != nil {
				timer.Stop()
			}
			rm.mu.Lock()
			req.AutoAt = 0
			rm.broadcastLocked(map[string]any{"type": "permission", "req": req, "now": time.Now().UnixMilli()})
			rm.mu.Unlock()
		case <-fire:
			if p.Respond != nil {
				_ = p.Respond(PermissionAnswer{ID: permID, Choice: "allow"})
			}
			ch.s.chats.autoApproved(ch.name, req.Tool, pendingText(req.Tool, rawIn))
			return
		case <-dismissCh:
			// 服务端已通过 control_cancel_request / serverRequest/resolved 主动撤回：仅收卡片，绝不再向 CLI 回帧
			return
		case <-req.release:
			if p.Cancel != nil {
				p.Cancel()
			}
			return
		case <-cancelCh:
			if p.Cancel != nil {
				p.Cancel()
			}
			return
		case <-ch.drv.exited():
			return
		}
	}
}

// ---- 发送 / 排队 / 运行中插话（Steer）/ 中断 / 动态切换 ----

func (h *chatHub) sendNativeStream(name, text string, attachments []string, isAutoRetry bool) error {
	return h.sendNativeStreamInternal(name, text, attachments, isAutoRetry, "", nil)
}

func (h *chatHub) sendNativeStreamRetry(name, expectedSID, text string, current func() bool) error {
	return h.sendNativeStreamInternal(name, text, nil, true, expectedSID, current)
}

func (h *chatHub) sendNativeStreamInternal(name, text string, attachments []string, isAutoRetry bool, expectedSID string, current func() bool) error {
	ups, err := loadUploads(attachments)
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" && len(ups) == 0 {
		return errors.New("消息是空的")
	}
	if !isAutoRetry {
		h.retries.mu.Lock()
		h.retries.dropLocked(name)
		h.retries.mu.Unlock()
	}
	if err := h.s.wake(name); err != nil {
		return err
	}
	ch, ok := h.s.native.get(name)
	if !ok || ch.drv == nil || !ch.drv.alive() {
		if isAutoRetry {
			return errRetryMoot
		}
		return errors.New("原生对话连接已断开，请重新发消息或重开对话")
	}

	displayText := text
	if len(ups) > 0 {
		displayText = withAttachments(text, ups)
	}
	item := nativeQueuedPrompt{
		outboxID:    "nq-" + newID(),
		text:        text,
		attachments: append([]string(nil), attachments...),
		at:          time.Now().UnixMilli(),
	}

	ch.mu.Lock()
	if ch.closing || ch.handoff || !ch.drv.alive() {
		ch.mu.Unlock()
		if isAutoRetry {
			return errRetryMoot
		}
		return errors.New("对话正在切换、休眠或关闭，请稍候重试")
	}
	if isAutoRetry {
		if ch.isBusyLocked() || (current != nil && !current()) || (expectedSID != "" && ch.sessionID != expectedSID) {
			ch.mu.Unlock()
			return errRetryMoot
		}
	}
	if ch.isBusyLocked() {
		// 仅当用户轮次运行中且权限模式未变更、未被取消时，才允许 Codex 原生 turn/steer，严防降权后跨权限注入高权轮次
		canSteer := ch.running && ch.drv.capabilities().SupportsSteer && !ch.turnCancelled && ch.mode == ch.activeTurnMode
		in := nativeTurnInput{
			Text:        text,
			Attachments: ups,
			Model:       ch.model,
			Effort:      ch.effort,
			Mode:        ch.mode,
			Ultracode:   ch.ultracode,
		}
		ch.mu.Unlock()

		if canSteer {
			sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
			steered, _ := ch.drv.steer(sctx, in)
			scancel()
			if steered {
				ch.appendUserEntry(displayText, text, true)
				return nil
			}
		}

		ch.mu.Lock()
		if ch.closing || ch.handoff || !ch.drv.alive() {
			ch.mu.Unlock()
			return errors.New("对话正在切换、休眠或关闭，请稍候重试")
		}
		if ch.isBusyLocked() {
			ch.queue = append(ch.queue, item)
			ch.mu.Unlock()
			h.pushNativeQueue(name)
			return nil
		}
		// 尝试 steer 期间上一轮刚好结束了，直接启动新轮次
		ch.running = true
		ch.turnGen++
		ch.turnWorked = false
		ch.turnCancelled = false
		ch.activeTurnMode = ch.mode
		ch.mu.Unlock()
		ch.appendUserEntry(displayText, text, false)
		go ch.runTurnLoop(item, true)
		return nil
	}

	ch.running = true
	ch.turnGen++
	ch.turnWorked = false
	ch.turnCancelled = false
	ch.activeTurnMode = ch.mode
	ch.mu.Unlock()
	ch.appendUserEntry(displayText, text, false)
	go ch.runTurnLoop(item, true)
	return nil
}

func (h *chatHub) nativeStreamQueuedMsgs(name string) []QueuedMsg {
	ch, ok := h.s.native.get(name)
	if !ok {
		return nil
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if len(ch.queue) == 0 {
		return nil
	}
	out := make([]QueuedMsg, 0, len(ch.queue))
	for _, q := range ch.queue {
		out = append(out, QueuedMsg{
			ID:    q.outboxID,
			Text:  clip(q.text, 4000),
			Files: len(q.attachments),
			State: "queued",
			At:    q.at,
		})
	}
	return out
}

func (h *chatHub) pushNativeQueue(name string) {
	rm := h.room(name)
	a, _ := h.s.status.get(name)
	rm.mu.Lock()
	h.pushQueueLocked(rm, h.infoLocked(rm, a).Status)
	rm.mu.Unlock()
}

func (ch *nativeChat) appendUserEntry(displayText, rawText string, mid bool) {
	now := time.Now()
	nowMS := now.UnixMilli()
	ts := now.UTC().Format(time.RFC3339Nano)
	if mid {
		ch.streamMu.Lock()
		defer ch.streamMu.Unlock()
	}
	ch.mu.Lock()
	ch.lastActive = nowMS
	if !mid {
		ch.lastActivity = "thinking"
	}
	ch.mu.Unlock()
	userEntry := Entry{
		Role:   "user",
		TS:     ts,
		Mid:    mid,
		Blocks: []Block{{T: "text", Text: clip(displayText, maxTextLen)}},
	}
	rm := ch.s.chats.room(ch.name)
	rm.mu.Lock()
	rm.turnOpen = true
	if mid {
		rm.liveText = ""
	}
	rm.entries = append(rm.entries, userEntry)
	if len(rm.entries) > sessionLimit {
		cut := len(rm.entries) - sessionLimit
		rm.entries = rm.entries[cut:]
		rm.base += cut
	}
	rm.broadcastLocked(map[string]any{"type": "entry", "entry": liteEntries([]Entry{userEntry})[0]})
	rm.mu.Unlock()
	ch.s.status.update(ch.name, false, func(a *agentState) {
		if !mid || a.Status != "waiting" {
			a.Status = "running"
		}
		if !mid {
			a.Activity = "thinking"
		}
		a.Detail = ""
		a.Since = nowMS
		if a.Title == "" {
			a.Title = titleText(rawText)
		}
	})
}

func (ch *nativeChat) runTurnLoop(first nativeQueuedPrompt, alreadyAppended bool) {
	cur := first
	appended := alreadyAppended
	for {
		timedOut, ack := ch.runOneTurn(cur, appended)
		appended = false
		if timedOut {
			if ack != nil {
				ack()
			}
			// 中断宽限期超时未收到终帧：绝不向可能残留旧轮次的子进程续发队列，隔离重启后重放剩余排队消息
			ch.isolateAndReplayAfterCancelTimeout()
			return
		}
		ch.mu.Lock()
		if ch.closing || len(ch.queue) == 0 || ch.drv == nil || !ch.drv.alive() {
			dropped := 0
			alive := ch.drv != nil && ch.drv.alive()
			if ch.closing || !alive {
				dropped = len(ch.queue)
				ch.queue = nil
			}
			ch.running = false
			ch.turnCancel = nil
			ch.turnCancelled = false
			ch.mu.Unlock()
			if ack != nil {
				ack()
			}
			ch.s.chats.pushNativeQueue(ch.name)
			if dropped > 0 && !alive {
				rm := ch.s.chats.room(ch.name)
				rm.mu.Lock()
				rm.broadcastLocked(map[string]string{"type": "notice", "message": fmt.Sprintf("%s 原生连接已断开，排队中的 %d 条消息未发出，请重发", agentName(ch.agent), dropped)})
				rm.mu.Unlock()
			}
			return
		}
		cur = ch.queue[0]
		ch.queue = ch.queue[1:]
		ch.turnGen++
		ch.turnWorked = false
		ch.turnCancelled = false
		ch.activeTurnMode = ch.mode
		ch.mu.Unlock()
		if ack != nil {
			ack()
		}
		ch.s.chats.pushNativeQueue(ch.name)
	}
}

func (ch *nativeChat) isolateAndReplayAfterCancelTimeout() {
	ch.mu.Lock()
	remaining := append([]nativeQueuedPrompt(nil), ch.queue...)
	ch.queue = nil
	ch.running = false
	ch.turnCancel = nil
	ch.mu.Unlock()
	ch.s.chats.pushNativeQueue(ch.name)

	unlock := ch.s.waking.lock(ch.name)
	ch.s.status.update(ch.name, false, func(a *agentState) {
		a.Asleep = time.Now().UnixMilli()
		a.Status = "idle"
		a.Activity = ""
		a.Pid = 0
	})
	ch.s.native.closeChat(ch.name)
	unlock()

	for _, q := range remaining {
		if err := ch.s.chats.sendNativeStream(ch.name, q.text, q.attachments, false); err != nil {
			rm := ch.s.chats.room(ch.name)
			rm.mu.Lock()
			rm.broadcastLocked(map[string]string{"type": "notice", "message": "中断超时重建会话后，排队消息未能自动发出：" + err.Error()})
			rm.mu.Unlock()
			return
		}
	}
}

func (ch *nativeChat) runOneTurn(item nativeQueuedPrompt, alreadyAppended bool) (timedOut bool, ack func()) {
	ups, _ := loadUploads(item.attachments)
	displayText := item.text
	if len(ups) > 0 {
		displayText = withAttachments(item.text, ups)
	}
	if strings.TrimSpace(item.text) == "" && len(ups) == 0 {
		return false, nil
	}
	if !alreadyAppended {
		ch.appendUserEntry(displayText, item.text, false)
	}

	turnCtx, turnCancel := context.WithCancel(context.Background())
	ch.mu.Lock()
	ch.turnCancel = turnCancel
	ch.bgTurn = false
	ch.activeTurnMode = ch.mode
	ch.lastActivity = ""
	alreadyCancelled := ch.turnCancelled || ch.closing
	in := nativeTurnInput{
		Text:        item.text,
		Attachments: ups,
		Model:       ch.model,
		Effort:      ch.effort,
		Mode:        ch.mode,
		Ultracode:   ch.ultracode,
	}
	ch.seenTools = map[string]bool{}
	ch.seenResults = map[string]bool{}
	ch.cancelledServerKeys = map[string]bool{}
	ch.mu.Unlock()
	if alreadyCancelled {
		turnCancel()
	}

	start := time.Now()
	var outcome nativeTurnOutcome
	var err error
	if turnCtx.Err() != nil {
		outcome.StopReason = "cancelled"
	} else {
		outcome, err = ch.drv.runTurn(turnCtx, in)
	}
	// 必须在清理 turnCancel() 之前采集真实 ctx 取消态，否则正常轮次也会被误判为 cancelled
	ctxCancelled := turnCtx.Err() != nil
	turnCancel()
	durMS := outcome.DurationMS
	if durMS <= 0 {
		durMS = time.Since(start).Milliseconds()
	}

	ch.flushStreams()

	endMS := time.Now().UnixMilli()
	ch.mu.Lock()
	ch.lastActive = endMS
	ch.lastActivity = ""
	ch.turnCancel = nil
	wasClosing := ch.closing
	wasCancelled := ch.turnCancelled || ctxCancelled
	worked := ch.turnWorked
	sid := ch.sessionID
	leftoverPerms := make([]func(), 0, len(ch.activePerms))
	for _, fn := range ch.activePerms {
		leftoverPerms = append(leftoverPerms, fn)
	}
	clear(ch.activePerms)
	clear(ch.dismissPerms)
	clear(ch.serverPermKeys)
	// cancelledServerKeys 留到下一轮开始再清：撤回已到、卡片还没处理到的，之后要靠它认出来
	ch.mu.Unlock()

	for _, fn := range leftoverPerms {
		fn()
	}

	rm := ch.s.chats.room(ch.name)
	rm.mu.Lock()
	rm.turnOpen = false
	rm.liveText = ""
	if outcome.ActualModel != "" {
		rm.actual, rm.actualT = outcome.ActualModel, time.Now().UTC().Format(time.RFC3339Nano)
	}
	rm.mu.Unlock()

	ch.drv.invalidateCache(ch.s)
	if wasClosing {
		return false, outcome.Ack
	}
	ch.finalizeTurnOutcome(outcome, err, durMS, endMS, false, worked, wasCancelled, sid)
	return outcome.TimedOut, outcome.Ack
}

func (h *chatHub) interruptNativeStream(name string) error {
	h.retries.mu.Lock()
	h.retries.dropLocked(name)
	h.retries.mu.Unlock()
	ch, ok := h.s.native.get(name)
	if !ok || ch.drv == nil || !ch.drv.alive() {
		return nil
	}
	// 协议级中断收口到单一发起点：
	//   - 若有在途用户轮次（turnCancel != nil），仅取消 turnCancel 与待决权限，由 runTurn 的 <-ctx.Done() 精确发一次 interrupt，避免双重 interrupt 误杀下一条排队轮次；
	//   - 若无在途用户轮次（如 Claude 后台任务自启轮次），直接向驱动发一次 interrupt。
	ch.mu.Lock()
	if ch.isBusyLocked() {
		ch.turnCancelled = true
	}
	turnCancel := ch.turnCancel
	cancels := make([]func(), 0, len(ch.activePerms))
	for _, fn := range ch.activePerms {
		cancels = append(cancels, fn)
	}
	clear(ch.activePerms)
	clear(ch.dismissPerms)
	clear(ch.serverPermKeys)
	ch.mu.Unlock()
	if turnCancel != nil {
		turnCancel()
	}
	for _, fn := range cancels {
		fn()
	}
	if turnCancel == nil {
		return ch.drv.interrupt()
	}
	return nil
}

func (h *chatHub) setNativeStreamModel(name, model string) error {
	if err := h.s.wake(name); err != nil {
		return err
	}
	ch, ok := h.s.native.get(name)
	if !ok || ch.drv == nil || !ch.drv.alive() {
		return errors.New("对话已断开")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resolved, effort, err := ch.drv.setModel(ctx, model)
	if err != nil {
		return err
	}
	stored := model
	if stored == "default" {
		stored = ""
	}
	if resolved != "" && ch.agent == agentCodex {
		stored = resolved
	}
	now := time.Now().UnixMilli()
	ch.mu.Lock()
	ch.model = stored
	if effort != "" {
		ch.effort = effort
	}
	ch.mu.Unlock()
	h.s.status.update(name, false, func(a *agentState) {
		a.Model, a.ModelAt = cmp.Or(stored, "default"), now
		if ch.agent == agentClaude {
			if strings.Contains(strings.ToLower(stored), "[1m]") {
				a.Window = 1_000_000
			} else {
				a.Window = 0
			}
		}
		if effort != "" {
			a.Effort, a.EffortAt = effort, now
		}
	})
	return nil
}

func (h *chatHub) setNativeStreamEffort(name, effort string) error {
	if err := h.s.wake(name); err != nil {
		return err
	}
	ch, ok := h.s.native.get(name)
	if !ok || ch.drv == nil || !ch.drv.alive() {
		return errors.New("对话已断开")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	applied, err := ch.drv.setEffort(ctx, effort)
	if err != nil {
		return err
	}
	applied = cmp.Or(applied, effort)
	now := time.Now().UnixMilli()
	ch.mu.Lock()
	ch.effort = applied
	ch.mu.Unlock()
	h.s.status.update(name, false, func(a *agentState) {
		a.Effort, a.EffortAt = applied, now
	})
	return nil
}

func (h *chatHub) setNativeStreamMode(name, mode string) error {
	if err := h.s.wake(name); err != nil {
		return err
	}
	ch, ok := h.s.native.get(name)
	if !ok || ch.drv == nil || !ch.drv.alive() {
		return errors.New("对话已断开")
	}
	if !validMode(ch.agent, mode) {
		return fmt.Errorf("不认识的权限模式 %q", mode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	applied, err := ch.drv.setMode(ctx, mode)
	if err != nil {
		return err
	}
	applied = cmp.Or(applied, mode)
	now := time.Now().UnixMilli()
	ch.mu.Lock()
	ch.mode = applied
	ch.mu.Unlock()
	h.s.status.update(name, false, func(a *agentState) {
		a.Mode = applied
		a.ModelAt = now
	})
	return nil
}

func (h *chatHub) setNativeStreamUltracode(name string, on bool) error {
	if err := h.s.wake(name); err != nil {
		return err
	}
	ch, ok := h.s.native.get(name)
	if !ok || ch.drv == nil || !ch.drv.alive() {
		return errors.New("对话已断开")
	}
	if !ch.drv.capabilities().SupportsUltracode {
		return fmt.Errorf("%s 没有 ultracode", agentName(ch.agent))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := ch.drv.setUltracode(ctx, on); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	ch.mu.Lock()
	ch.ultracode = on
	ch.mu.Unlock()
	val := "off"
	if on {
		val = "on"
	}
	h.s.status.update(name, false, func(a *agentState) {
		a.Ultracode, a.UltracodeAt = val, now
	})
	return nil
}
