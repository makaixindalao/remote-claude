package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ============================================================================
// 统一 ACP v1 协议引擎（dsh / agy / opencode 网页对话共用，工作流复用 acpClient）
//
// 设计目标：
//   - 单一真值源：JSON-RPC 2.0 stdio 传输、流式 delta/thinking 聚合、tool_call 生命周期、
//     session/request_permission 卡片桥接、排队/中断/休眠/重启恢复、动态模型/思考/模式切换
//     全部收敛在 acpClient + acpHub + acpChat，各 CLI 差异仅通过轻量 acpDriver 描述。
//   - 与手动终端会话并存：通过 rcweb 启动或休眠唤醒的 dsh / agy / opencode 网页对话
//     一律直走原生 ACP（Via = "acp"，Scanned = false）；用户在 tmux 中手动打开或点击
//     「在终端里继续」的 TUI 会话仍由扫描链路接管，互不干扰。
// ============================================================================

const viaACP = "acp"

// acpChatAgent：rcweb 网页对话默认直走原生 ACP 协议的 CLI
func acpChatAgent(agent string) bool {
	switch normAgent(agent) {
	case agentDsh, agentAgy, agentOpencode:
		return true
	}
	return false
}

// acpSessionOnDisk 检查 ACP 会话是否在磁盘上有持久化记录（包含尚未发消息的空会话），
// 供 restoreChat / startChat 区分「可原地 resume 的空会话」与「已丢失记录的历史会话」。
func (s *Server) acpSessionOnDisk(agent, sid string) bool {
	if s == nil || sid == "" || !sessionIDRe.MatchString(sid) {
		return false
	}
	switch normAgent(agent) {
	case agentDsh:
		s.dshInvalidate()
		_, ok := s.dshByID(sid)
		return ok
	case agentOpencode:
		s.opencodeInvalidate()
		_, ok := s.opencodeByID(sid)
		return ok
	case agentAgy:
		return isFile(s.agyDBPath(sid))
	}
	return false
}

// isACPChat：该对话是否归 ACP 托管（正在 ACP 中运行，或属于休眠中的 ACP 对话且不在真实 tmux / Orca 中）。
// 只要 acpChatAgent 处于休眠态且无真实终端，无论历史 Scanned 标记如何（含升级前遗留或终端接力后休眠），
// 唤醒路径都会将其恢复为原生 ACP，因此统一收口为真，避免 mode=attach 误唤醒后走 tmux attach 失败。
func (s *Server) isACPChat(name string) bool {
	if s == nil {
		return false
	}
	if s.acp.has(name) {
		return true
	}
	if s.status == nil {
		return false
	}
	a, ok := s.status.get(name)
	if !ok || !acpChatAgent(a.Agent) {
		return false
	}
	if _, ok := s.orca.chat(name); ok {
		return false
	}
	if _, ok := s.orca.term(name); ok {
		return false
	}
	if a.Asleep > 0 {
		return !s.realTermHas(name)
	}
	return false
}

// ============================================================================
// 1. 通用 ACP v1 JSON-RPC 2.0 stdio 客户端
// ============================================================================

type acpConfigOption struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Category     string          `json:"category"`
	Type         string          `json:"type"`
	CurrentValue string          `json:"currentValue"`
	Options      json.RawMessage `json:"options"`
}

type acpSelectChoice struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type acpSelectGroup struct {
	Group   string            `json:"group"`
	Name    string            `json:"name"`
	Options []acpSelectChoice `json:"options"`
}

type acpModesState struct {
	CurrentModeID  string `json:"currentModeId"`
	AvailableModes []struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
	} `json:"availableModes"`
}

type acpSessionMeta struct {
	ConfigOptions []acpConfigOption
	Modes         *acpModesState
}

type acpCapabilities struct {
	Image       bool
	LoadSession bool
	Resume      bool
	Close       bool
	Delete      bool
}

type acpPromptBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Data     string `json:"data,omitempty"`
}

type acpPermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type acpPermissionParams struct {
	SessionID string `json:"sessionId"`
	ToolCall  struct {
		ToolCallID string          `json:"toolCallId"`
		Name       string          `json:"name"`
		Title      string          `json:"title"`
		Kind       string          `json:"kind"`
		RawInput   json.RawMessage `json:"rawInput"`
		Args       json.RawMessage `json:"args"`
	} `json:"toolCall"`
	Options []acpPermissionOption `json:"options"`
}

type acpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *acpRPCError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

type acpRPCResponse struct {
	Result json.RawMessage
	Err    *acpRPCError
}

type acpSpawnSpec struct {
	Agent               string
	Bin                 string
	Args                []string
	WorkDir             string
	Env                 []string
	Cleanup             func()
	SuppressInitUpdates bool // 启动握手与初始配置期间静默 session/update，避免在会话尚未就绪/改名前产生竞态与幽灵 room
	OnUpdate            func(sessionID string, update json.RawMessage)
	OnPermission        func(reqID json.RawMessage, params acpPermissionParams)
}

type acpClient struct {
	agent       string
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	cleanup     func()
	cleanupOnce sync.Once
	stderr      *limitedBuffer

	writeMu        sync.Mutex
	mu             sync.Mutex
	pending        map[string]chan acpRPCResponse
	closed         bool
	exitErr        error
	exited         chan struct{}
	seq            atomic.Int64
	suppressUpdate atomic.Bool // 启动握手与 session/load 回放期间静默

	onUpdate     func(sessionID string, update json.RawMessage)
	onPermission func(reqID json.RawMessage, params acpPermissionParams)
}

func startACPClient(spec acpSpawnSpec) (*acpClient, error) {
	cleanup := spec.Cleanup
	if cleanup == nil {
		cleanup = func() {}
	}
	if _, err := exec.LookPath(spec.Bin); err != nil {
		cleanup()
		return nil, fmt.Errorf("未找到 %s CLI", spec.Bin)
	}
	cmd := exec.Command(spec.Bin, spec.Args...)
	if spec.WorkDir != "" {
		cmd.Dir = spec.WorkDir
	}
	if len(spec.Env) > 0 {
		cmd.Env = spec.Env
	} else {
		cmd.Env = childEnv("GIT_TERMINAL_PROMPT=0")
	}
	setProcGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cleanup()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cleanup()
		return nil, err
	}
	c := &acpClient{
		agent:        normAgent(spec.Agent),
		cmd:          cmd,
		stdin:        stdin,
		cleanup:      cleanup,
		stderr:       newLimitedBuffer(256 << 10),
		pending:      map[string]chan acpRPCResponse{},
		exited:       make(chan struct{}),
		onUpdate:     spec.OnUpdate,
		onPermission: spec.OnPermission,
	}
	if spec.SuppressInitUpdates {
		c.suppressUpdate.Store(true)
	}
	cmd.Stderr = c.stderr
	if err := cmd.Start(); err != nil {
		cleanup()
		return nil, fmt.Errorf("启动 %s ACP 失败: %w", agentName(c.agent), err)
	}
	go c.readLoop(stdout)
	return c, nil
}

func (c *acpClient) pid() int {
	if c == nil || c.cmd == nil || c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

func (c *acpClient) runCleanup() {
	if c == nil || c.cleanup == nil {
		return
	}
	c.cleanupOnce.Do(c.cleanup)
}

func (c *acpClient) readLoop(stdout io.ReadCloser) {
	defer c.runCleanup()
	defer close(c.exited)
	rerr := eachLine(stdout, 32<<20, func(raw []byte) bool {
		line := strings.TrimSpace(string(raw))
		if line == "" || line[0] != '{' {
			return true
		}
		var env struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
			Result  json.RawMessage `json:"result"`
			Error   *acpRPCError    `json:"error"`
		}
		if json.Unmarshal([]byte(line), &env) != nil {
			return true
		}
		// 1. 服务端响应（无 method，有 id）
		if env.Method == "" && len(env.ID) > 0 {
			key := string(env.ID)
			c.mu.Lock()
			ch := c.pending[key]
			delete(c.pending, key)
			c.mu.Unlock()
			if ch != nil {
				ch <- acpRPCResponse{Result: env.Result, Err: env.Error}
			}
			return true
		}
		// 2. 服务端通知：session/update（同步按序派发，保证 tool_call 先于 request_permission 落盘）
		if env.Method == "session/update" {
			if c.suppressUpdate.Load() {
				return true
			}
			var p struct {
				SessionID string          `json:"sessionId"`
				Update    json.RawMessage `json:"update"`
			}
			if json.Unmarshal(env.Params, &p) == nil && c.onUpdate != nil {
				c.onUpdate(p.SessionID, p.Update)
			}
			return true
		}
		// 3. 服务端反向请求：session/request_permission（异步处理以免阻塞后续 update 或 cancel）
		if env.Method == "session/request_permission" && len(env.ID) > 0 {
			var p acpPermissionParams
			if json.Unmarshal(env.Params, &p) == nil {
				idCopy := append(json.RawMessage(nil), env.ID...)
				if c.onPermission != nil {
					go c.onPermission(idCopy, p)
				} else {
					oid := pickACPOptionID(p.Options, "reject_once", "reject_always")
					go func() { _ = c.respondPermission(idCopy, oid, oid == "") }()
				}
			}
			return true
		}
		// 4. 未知反向请求：返回 MethodNotFound 防止对端永久等待
		if len(env.ID) > 0 && env.Method != "" {
			idCopy := append(json.RawMessage(nil), env.ID...)
			go func() {
				_ = c.writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      idCopy,
					"error":   map[string]any{"code": -32601, "message": "method not supported: " + env.Method},
				})
			}()
		}
		return true
	})
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := c.cmd.Wait()
	exitErr := waitErr
	if exitErr == nil {
		exitErr = rerr
	}
	if exitErr == nil {
		exitErr = io.EOF
	}
	c.mu.Lock()
	c.exitErr = exitErr
	c.closed = true
	for k, ch := range c.pending {
		detail := oneLine(c.stderr.String(), 240)
		msg := agentName(c.agent) + " ACP 进程已退出"
		if detail != "" {
			msg += ": " + detail
		}
		ch <- acpRPCResponse{Err: &acpRPCError{Code: -32000, Message: msg}}
		delete(c.pending, k)
	}
	c.mu.Unlock()
}

func (c *acpClient) alive() bool {
	if c == nil {
		return false
	}
	select {
	case <-c.exited:
		return false
	default:
		return true
	}
}

func (c *acpClient) writeJSON(v any) error {
	return c.writeJSONCtx(nil, v)
}

// writeJSONCtx 在单独写协程中持 writeMu 写 stdin，使 ctx 取消/超时或子进程退出能立即解除调用方阻塞；
// 若子进程卡死导致 OS 管道满缓冲，调用方随后触发 closeGraceful/close 强杀进程组折断管道即可回收写协程。
func (c *acpClient) writeJSONCtx(ctx context.Context, v any) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	done := make(chan error, 1)
	go func() {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		if ctx != nil {
			if cerr := ctx.Err(); cerr != nil {
				done <- cerr
				return
			}
		}
		if c.stdin == nil {
			done <- errors.New("acp stdin closed")
			return
		}
		_, werr := c.stdin.Write(b)
		done <- werr
	}()
	if ctx == nil {
		select {
		case err := <-done:
			return err
		case <-c.exited:
			return errors.New("acp process exited")
		}
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-c.exited:
		return errors.New("acp process exited")
	}
}

func (c *acpClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.seq.Add(1)
	key := fmt.Sprintf("%d", id)
	ch := make(chan acpRPCResponse, 1)
	c.mu.Lock()
	if c.closed {
		err := c.exitErr
		c.mu.Unlock()
		return nil, cmp.Or(err, errors.New(agentName(c.agent)+" ACP 连接已关闭"))
	}
	c.pending[key] = ch
	c.mu.Unlock()

	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if err := c.writeJSONCtx(ctx, req); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, err
	}
	select {
	case resp := <-ch:
		if resp.Err != nil {
			return nil, resp.Err
		}
		return resp.Result, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *acpClient) notify(method string, params any) error {
	return c.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (c *acpClient) notifyCtx(ctx context.Context, method string, params any) error {
	return c.writeJSONCtx(ctx, map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (c *acpClient) initialize(ctx context.Context) (acpCapabilities, error) {
	raw, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": "rcweb", "version": cmp.Or(buildID, "dev")},
	})
	if err != nil {
		return acpCapabilities{}, err
	}
	var res struct {
		AgentCapabilities struct {
			LoadSession        bool `json:"loadSession"`
			PromptCapabilities struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
			SessionCapabilities struct {
				Resume json.RawMessage `json:"resume"`
				Close  json.RawMessage `json:"close"`
				Delete json.RawMessage `json:"delete"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	_ = json.Unmarshal(raw, &res)
	ac := res.AgentCapabilities
	return acpCapabilities{
		Image:       ac.PromptCapabilities.Image,
		LoadSession: ac.LoadSession,
		Resume:      len(ac.SessionCapabilities.Resume) > 0 && string(ac.SessionCapabilities.Resume) != "null",
		Close:       len(ac.SessionCapabilities.Close) > 0 && string(ac.SessionCapabilities.Close) != "null",
		Delete:      len(ac.SessionCapabilities.Delete) > 0 && string(ac.SessionCapabilities.Delete) != "null",
	}, nil
}

func (c *acpClient) newSession(ctx context.Context, cwd string) (string, acpSessionMeta, error) {
	raw, err := c.call(ctx, "session/new", map[string]any{
		"cwd":        cwd,
		"mcpServers": []any{},
	})
	if err != nil {
		return "", acpSessionMeta{}, err
	}
	var res struct {
		SessionID     string            `json:"sessionId"`
		ConfigOptions []acpConfigOption `json:"configOptions"`
		Modes         *acpModesState    `json:"modes"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", acpSessionMeta{}, err
	}
	if res.SessionID == "" {
		return "", acpSessionMeta{}, errors.New(agentName(c.agent) + " ACP session/new 未返回 sessionId")
	}
	return res.SessionID, acpSessionMeta{ConfigOptions: res.ConfigOptions, Modes: res.Modes}, nil
}

// resumeSession 优先走不回放历史的 session/resume；若对端不支持再回退到静默回放的 session/load。
func (c *acpClient) resumeSession(ctx context.Context, caps acpCapabilities, sessionID, cwd string) (acpSessionMeta, error) {
	params := map[string]any{
		"sessionId":  sessionID,
		"cwd":        cwd,
		"mcpServers": []any{},
	}
	tryLoad := func() (acpSessionMeta, error) {
		prev := c.suppressUpdate.Swap(true)
		defer c.suppressUpdate.Store(prev)
		raw, err := c.call(ctx, "session/load", params)
		if err != nil {
			return acpSessionMeta{}, err
		}
		var res struct {
			ConfigOptions []acpConfigOption `json:"configOptions"`
			Modes         *acpModesState    `json:"modes"`
		}
		_ = json.Unmarshal(raw, &res)
		return acpSessionMeta{ConfigOptions: res.ConfigOptions, Modes: res.Modes}, nil
	}
	if !caps.Resume && caps.LoadSession {
		return tryLoad()
	}
	raw, err := c.call(ctx, "session/resume", params)
	if err != nil {
		var rpcErr *acpRPCError
		if caps.LoadSession && errors.As(err, &rpcErr) && rpcErr.Code == -32601 {
			return tryLoad()
		}
		return acpSessionMeta{}, err
	}
	var res struct {
		ConfigOptions []acpConfigOption `json:"configOptions"`
		Modes         *acpModesState    `json:"modes"`
	}
	_ = json.Unmarshal(raw, &res)
	return acpSessionMeta{ConfigOptions: res.ConfigOptions, Modes: res.Modes}, nil
}

func (c *acpClient) setConfigOption(ctx context.Context, sessionID, configID, value string) ([]acpConfigOption, error) {
	raw, err := c.call(ctx, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  configID,
		"value":     value,
	})
	if err != nil {
		return nil, err
	}
	var res struct {
		ConfigOptions []acpConfigOption `json:"configOptions"`
	}
	_ = json.Unmarshal(raw, &res)
	return res.ConfigOptions, nil
}

func (c *acpClient) setMode(ctx context.Context, sessionID, modeID string) error {
	_, err := c.call(ctx, "session/set_mode", map[string]any{
		"sessionId": sessionID,
		"modeId":    modeID,
	})
	return err
}

func (c *acpClient) prompt(ctx context.Context, sessionID string, blocks []acpPromptBlock) (string, error) {
	raw, err := c.call(ctx, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    blocks,
	})
	if err != nil {
		return "", err
	}
	var res struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(raw, &res)
	return res.StopReason, nil
}

func (c *acpClient) cancel(sessionID string) error {
	// 限时发送 session/cancel：若子进程卡死且 stdin 管道写满，绝不阻塞 Interrupt() / AfterFunc 调用栈
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return c.notifyCtx(ctx, "session/cancel", map[string]any{"sessionId": sessionID})
}

func (c *acpClient) closeSession(ctx context.Context, sessionID string) error {
	_, err := c.call(ctx, "session/close", map[string]any{"sessionId": sessionID})
	return err
}

func (c *acpClient) respondPermission(reqID json.RawMessage, optionID string, cancelled bool) error {
	var outcome map[string]any
	if cancelled || optionID == "" {
		outcome = map[string]any{"outcome": "cancelled"}
	} else {
		outcome = map[string]any{"outcome": "selected", "optionId": optionID}
	}
	return c.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"result":  map[string]any{"outcome": outcome},
	})
}

// closeGraceful 在有界超时内尝试发送 session/cancel 与可选 session/close，
// 随后无条件调用 close()（含异步关 stdin + 1.5s 强杀进程组 watchdog），
// 确保即使子进程卡死且 stdin 管道写满也绝不在 writeMu 阻塞死锁。
func (c *acpClient) closeGraceful(sessionID string, canClose bool) {
	if c == nil {
		return
	}
	if c.alive() && sessionID != "" {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = c.cancel(sessionID)
			if canClose {
				ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
				_ = c.closeSession(ctx, sessionID)
				cancel()
			}
		}()
		select {
		case <-done:
		case <-time.After(1800 * time.Millisecond):
		}
	}
	c.close()
}

func (c *acpClient) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	// 异步尝试关闭 stdin；即便某次写管道因卡死子进程正持着 writeMu，
	// 也不阻塞 1.5s watchdog 强杀进程组（强杀立即折断管道并唤醒阻塞写入）
	go func() {
		c.writeMu.Lock()
		if c.stdin != nil {
			_ = c.stdin.Close()
			c.stdin = nil
		}
		c.writeMu.Unlock()
	}()
	select {
	case <-c.exited:
	case <-time.After(1500 * time.Millisecond):
		terminateStreamProc(c.cmd, c.exited)
	}
	c.runCleanup()
}

// ============================================================================
// 2. 标准 ACP ConfigOptions & Permission Option 辅助
// ============================================================================

func findACPConfigOpt(opts []acpConfigOption, category string, fallbackIDs ...string) *acpConfigOption {
	for i := range opts {
		if category != "" && opts[i].Category == category {
			return &opts[i]
		}
	}
	for _, id := range fallbackIDs {
		for i := range opts {
			if opts[i].ID == id {
				return &opts[i]
			}
		}
	}
	return nil
}

func parseACPFlatChoices(raw json.RawMessage) []acpSelectChoice {
	var groups []acpSelectGroup
	if json.Unmarshal(raw, &groups) == nil && len(groups) > 0 && groups[0].Group != "" {
		var out []acpSelectChoice
		for _, g := range groups {
			out = append(out, g.Options...)
		}
		return out
	}
	var flat []acpSelectChoice
	if json.Unmarshal(raw, &flat) == nil {
		return flat
	}
	return nil
}

func acpOptHasValue(opt *acpConfigOption, want string) bool {
	if opt == nil || want == "" {
		return false
	}
	choices := parseACPFlatChoices(opt.Options)
	if len(choices) == 0 {
		return true
	}
	for _, ch := range choices {
		if ch.Value == want {
			return true
		}
	}
	return false
}

func pickACPOptionID(opts []acpPermissionOption, kinds ...string) string {
	for _, want := range kinds {
		for _, o := range opts {
			if o.Kind == want && o.OptionID != "" {
				return o.OptionID
			}
		}
	}
	return ""
}

func hasACPOptionKind(opts []acpPermissionOption, kind string) bool {
	return pickACPOptionID(opts, kind) != ""
}

// ============================================================================
// 3. Per-Agent ACP 驱动（仅封装各 CLI 真正存在协议差异的极少量钩子）
// ============================================================================

type acpPermAction int

const (
	acpPermAsk acpPermAction = iota
	acpPermAllow
	acpPermDeny
)

type acpDriver interface {
	agent() string
	defaultMode() string
	validMode(mode string) bool
	// spawnSpec 构造启动该 CLI ACP 子进程的参数、环境与清理函数
	spawnSpec(s *Server, dir, mode, resolvedModel, effort string) (acpSpawnSpec, error)
	// resolveModel 把用户输入（含 default / 简写）解析为展示/存储模型 ID（若无需显式切换可返回 ""）
	resolveModel(s *Server, model string) string
	// decodeModelValue / encodeModelValue 在 rcweb 模型名与 ACP configOption.value 间转换
	decodeModelValue(raw string) string
	encodeModelValue(s *Server, model string) (string, error)
	// normalizeEffort 规整 ACP 返回的 thought_level（如 OpenCode 的 "default" → ""）
	normalizeEffort(raw string) string
	// serverMode 把 rcweb 权限模式映射为 ACP 服务端 mode；canSet=false 表示仅启动时生效（不可动态切）
	serverMode(mode string) (serverModeID string, canSet bool)
	// validateLiveModeSwitch 校验能否在当前对话中从 curMode 切到 nextMode
	validateLiveModeSwitch(curMode, nextMode string) error
	// autoPermission 决定该模式下是否自动放行/拒绝权限请求（不弹卡片）
	autoPermission(mode, toolName string) acpPermAction
	// normalizeTool 把 ACP tool_call 名称和入参规整成前端统一工具名与 JSON
	normalizeTool(name string, rawInput json.RawMessage) (string, json.RawMessage)
	// onConfigOptions 收到新的 configOptions 时顺手刷新目录缓存
	onConfigOptions(s *Server, opts []acpConfigOption)
	// preloadHistory 恢复旧会话时将磁盘历史载入 room（持 rm.mu 调用），返回恢复出的标题
	preloadHistory(s *Server, rm *room, sessionID string) string
	// invalidateCache 会话变化/结束后失效磁盘索引缓存
	invalidateCache(s *Server)
}

func acpDriverFor(agent string) acpDriver {
	switch normAgent(agent) {
	case agentDsh:
		return dshACPDriver{}
	case agentAgy:
		return agyACPDriver{}
	case agentOpencode:
		return opencodeACPDriver{}
	}
	return nil
}

// ---- agyACPDriver ----

type agyACPDriver struct{}

func (agyACPDriver) agent() string                    { return agentAgy }
func (agyACPDriver) defaultMode() string              { return agyDefaultMode }
func (agyACPDriver) validMode(m string) bool          { return validAgyMode(m) }
func (agyACPDriver) decodeModelValue(v string) string { return strings.TrimSpace(v) }
func (agyACPDriver) normalizeEffort(v string) string  { return strings.TrimSpace(v) }

func (agyACPDriver) spawnSpec(s *Server, dir, mode, _, _ string) (acpSpawnSpec, error) {
	bin := s.agentBin(agentAgy)
	if _, err := exec.LookPath(bin); err != nil {
		return acpSpawnSpec{}, errors.New("这台机器上没装 agy")
	}
	args := []string{"acp"}
	if mode == "bypassPermissions" {
		args = append(args, "--dangerously-skip-permissions")
	}
	if up := uploadDir(); up != "" {
		args = append(args, "--add-dir", up)
	}
	// 自定义 AgyDir 落在 ~/.gemini/<subdir> 且非默认名时，通过相对 --app-data-dir 传递（agy 禁止绝对路径）
	if home, err := os.UserHomeDir(); err == nil && s.cfg != nil && s.cfg.AgyDir != "" {
		gemDir := filepath.Join(home, ".gemini")
		if filepath.Dir(filepath.Clean(s.cfg.AgyDir)) == gemDir {
			if base := filepath.Base(filepath.Clean(s.cfg.AgyDir)); base != "" && base != "antigravity-cli" {
				args = append(args, "--app-data-dir", base)
			}
		}
	}
	return acpSpawnSpec{
		Agent:   agentAgy,
		Bin:     bin,
		Args:    args,
		WorkDir: dir,
		Env:     s.agentChildEnv(agentAgy, "GIT_TERMINAL_PROMPT=0"),
	}, nil
}

func (agyACPDriver) resolveModel(s *Server, model string) string {
	model = strings.TrimSpace(model)
	if model == "" || model == "default" {
		return ""
	}
	if m, _, ok := s.agyResolve(model); ok && m.Slug != "" {
		return m.Slug
	}
	return model
}

func (agyACPDriver) encodeModelValue(s *Server, model string) (string, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", errors.New("模型名不能为空")
	}
	if m, _, ok := s.agyResolve(model); ok && m.Slug != "" {
		return m.Slug, nil
	}
	return model, nil
}

func (agyACPDriver) serverMode(mode string) (string, bool) {
	if mode == "bypassPermissions" {
		return "", false
	}
	if validAgyMode(mode) {
		return mode, true
	}
	return agyDefaultMode, true
}

func (agyACPDriver) validateLiveModeSwitch(curMode, nextMode string) error {
	if !validAgyMode(nextMode) {
		return fmt.Errorf("不认识的权限模式 %q", nextMode)
	}
	if nextMode == "bypassPermissions" || curMode == "bypassPermissions" {
		return errors.New("agy 的 bypassPermissions（--dangerously-skip-permissions）只能在开对话时选：结束这个对话，新开一个再选")
	}
	return nil
}

func (agyACPDriver) autoPermission(mode, toolName string) acpPermAction {
	if mode == "bypassPermissions" && !isACPQuestionTool(toolName) {
		return acpPermAllow
	}
	return acpPermAsk
}

func (agyACPDriver) normalizeTool(name string, raw json.RawMessage) (string, json.RawMessage) {
	return agyTool(name, raw)
}

func (agyACPDriver) onConfigOptions(s *Server, opts []acpConfigOption) {}

func (agyACPDriver) preloadHistory(s *Server, rm *room, sessionID string) string {
	path := s.agyDBPath(sessionID)
	if path != "" {
		rm.syncAgyLocked(path, false)
	}
	if sum, ok := s.agyLookup(sessionID); ok {
		return sum.title
	}
	return ""
}

func (agyACPDriver) invalidateCache(s *Server) {
	if s == nil {
		return
	}
	s.agy.mu.Lock()
	s.agy.stamp = ""
	s.agy.mu.Unlock()
}

// ---- opencodeACPDriver ----

type opencodeACPDriver struct{}

func (opencodeACPDriver) agent() string                    { return agentOpencode }
func (opencodeACPDriver) defaultMode() string              { return opencodeDefaultMode }
func (opencodeACPDriver) validMode(m string) bool          { return validOpencodeMode(m) }
func (opencodeACPDriver) decodeModelValue(v string) string { return strings.TrimSpace(v) }

func (opencodeACPDriver) normalizeEffort(v string) string {
	v = strings.TrimSpace(v)
	if strings.EqualFold(v, "default") {
		return ""
	}
	return v
}

func (opencodeACPDriver) spawnSpec(s *Server, dir, _, _, _ string) (acpSpawnSpec, error) {
	bin := s.agentBin(agentOpencode)
	if _, err := exec.LookPath(bin); err != nil {
		return acpSpawnSpec{}, errors.New("这台机器上没装 opencode")
	}
	if err := s.agentEnvErr(agentOpencode); err != nil {
		return acpSpawnSpec{}, err
	}
	return acpSpawnSpec{
		Agent:   agentOpencode,
		Bin:     bin,
		Args:    []string{"acp"},
		WorkDir: dir,
		Env:     s.agentChildEnv(agentOpencode, "GIT_TERMINAL_PROMPT=0"),
	}, nil
}

func (opencodeACPDriver) resolveModel(s *Server, model string) string {
	model = strings.TrimSpace(model)
	if model == "" || model == "default" {
		return ""
	}
	if slug, _, ok := s.opencodeResolve(model); ok && slug != "" {
		return slug
	}
	return model
}

func (opencodeACPDriver) encodeModelValue(s *Server, model string) (string, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", errors.New("模型名不能为空")
	}
	if slug, _, ok := s.opencodeResolve(model); ok && slug != "" {
		return slug, nil
	}
	return model, nil
}

func (opencodeACPDriver) serverMode(mode string) (string, bool) {
	if mode == "plan" {
		return "plan", true
	}
	// OpenCode ACP 的 mode 选项仅含 build / plan；auto 在服务端保持 build，由客户端自动放行权限请求
	return "build", true
}

func (opencodeACPDriver) validateLiveModeSwitch(_, nextMode string) error {
	if !validOpencodeMode(nextMode) {
		return fmt.Errorf("不认识的权限模式 %q", nextMode)
	}
	return nil
}

func (opencodeACPDriver) autoPermission(mode, toolName string) acpPermAction {
	if mode == "auto" && !isACPQuestionTool(toolName) {
		return acpPermAllow
	}
	return acpPermAsk
}

func (opencodeACPDriver) normalizeTool(name string, raw json.RawMessage) (string, json.RawMessage) {
	return opencodeTool(name, raw)
}

func (opencodeACPDriver) onConfigOptions(s *Server, opts []acpConfigOption) {}

func (opencodeACPDriver) preloadHistory(s *Server, rm *room, sessionID string) string {
	s.opencodeInvalidate()
	rm.syncOpencodeLocked(s, sessionID, false)
	if sess, ok := s.opencodeByID(sessionID); ok {
		return sess.title
	}
	return ""
}

func (opencodeACPDriver) invalidateCache(s *Server) {
	s.opencodeInvalidate()
}

func isACPQuestionTool(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	return low == "askuserquestion" || low == "ask_question" || low == "question" || low == "exitplanmode"
}

// ============================================================================
// 4. 统一活跃 ACP 对话托管中心（acpHub & acpChat）
// ============================================================================

type acpToolCallMeta struct {
	rawName  string
	name     string
	rawInput json.RawMessage
	normIn   json.RawMessage
	ts       string
}

type acpQueuedPrompt struct {
	outboxID    string
	text        string
	attachments []string
	at          int64
}

type acpChat struct {
	s         *Server
	driver    acpDriver
	agent     string
	name      string
	sessionID string
	cwd       string
	client    *acpClient
	caps      acpCapabilities
	createdAt int64

	streamMu sync.Mutex // 串行化流式缓冲（thoughtBuf / textBuf）与 rm.liveText / Entry 的有序落盘（锁序：streamMu → mu / rm.mu）

	mu            sync.Mutex
	mode          string
	model         string
	effort        string
	lastActive    int64
	running       bool
	closing       bool
	handoff       bool // 正在移交到终端 TUI，拒绝新的并发发送入队
	turnGen       uint64
	turnCancel    context.CancelFunc
	turnCancelled bool
	turnWorked    bool // 本轮是否已经跑完过工具/说过话（供 auto_retry 判断是否重置计数）
	queue         []acpQueuedPrompt
	toolMeta      map[string]acpToolCallMeta
	pendingTools  map[string]acpToolCallMeta // status=pending 尚未落盘为 tool_use 的工具调用（如 OpenCode）
	seenTools     map[string]bool
	seenResults   map[string]bool
	activePerms   map[string]func() // permID → cancel function
	configOpts    []acpConfigOption
	thoughtBuf    strings.Builder
	thoughtTS     string
	textBuf       strings.Builder
	textTS        string
}

func (ch *acpChat) isRunning() bool {
	if ch == nil {
		return false
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.running && !ch.closing
}

type acpHub struct {
	s     *Server
	mu    sync.Mutex
	chats map[string]*acpChat
}

func newACPHub(s *Server) *acpHub {
	return &acpHub{s: s, chats: map[string]*acpChat{}}
}

func (d *acpHub) get(name string) (*acpChat, bool) {
	if d == nil {
		return nil, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	ch, ok := d.chats[name]
	return ch, ok
}

func (d *acpHub) has(name string) bool {
	ch, ok := d.get(name)
	return ok && ch.client.alive()
}

// owned 返回 hub 是否仍持有该会话归属（不要求子进程仍存活）：
// 供 statusStore.isLive 使用，确保子进程异常退出在写完 Asleep 之前绝不被并发 status.sync 误删。
func (d *acpHub) owned(name string) bool {
	_, ok := d.get(name)
	return ok
}

func (d *acpHub) liveText(name string) string {
	ch, ok := d.get(name)
	if !ok || !ch.client.alive() {
		return ""
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.textBuf.String()
}

func (d *acpHub) bySessionID(agent, sid string) (*acpChat, bool) {
	if d == nil || sid == "" {
		return nil, false
	}
	agent = normAgent(agent)
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, ch := range d.chats {
		if ch.agent == agent && ch.sessionID == sid && ch.client.alive() {
			return ch, true
		}
	}
	return nil, false
}

// acpSessions 返回所有运行中的 ACP 网页对话，供 tmuxSessions() 统一合入侧栏与首页。
// 注意：此处只读过滤，绝不在此删除死条目，避免与退出监听器先标 Asleep 再删 hub 的顺序竞态。
func (s *Server) acpSessions() []TmuxSession {
	if s == nil || s.acp == nil {
		return nil
	}
	s.acp.mu.Lock()
	list := make([]*acpChat, 0, len(s.acp.chats))
	for _, ch := range s.acp.chats {
		if !ch.client.alive() {
			continue
		}
		list = append(list, ch)
	}
	s.acp.mu.Unlock()

	out := make([]TmuxSession, 0, len(list))
	for _, ch := range list {
		ch.mu.Lock()
		last := ch.lastActive
		ch.mu.Unlock()
		out = append(out, TmuxSession{
			Name:       ch.name,
			Windows:    1,
			Created:    ch.createdAt,
			Activity:   last,
			Path:       ch.cwd,
			Command:    ch.agent + "-acp",
			Via:        viaACP,
			Output:     last,
			LastActive: max(last, ch.createdAt),
			Chat:       true,
			Agent:      ch.agent,
			SessionID:  ch.sessionID,
		})
	}
	return out
}

// recoverACPOnStart：rcweb 重启后旧的 ACP 子进程已随旧服务退出，把状态表里未休眠的 ACP 网页对话
// （!a.Scanned 且不存在真实 tmux / Orca 会话）标记为休眠（Asleep），保留在侧栏中，发消息即原地 resume 唤醒。
func (s *Server) recoverACPOnStart() {
	if s == nil || s.status == nil {
		return
	}
	now := time.Now().UnixMilli()
	for name, a := range s.status.chats() {
		if !acpChatAgent(a.Agent) || a.Scanned {
			continue
		}
		if a.SessionID == "" || a.Cwd == "" {
			continue
		}
		if _, ok := s.orca.chat(name); ok {
			continue
		}
		if _, ok := s.orca.term(name); ok || s.orca.unsure(name) {
			continue
		}
		if hasTmux && s.tmux("has-session", "-t", "="+name).Run() == nil {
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

func (d *acpHub) shutdownAll() {
	if d == nil {
		return
	}
	d.mu.Lock()
	chats := make([]*acpChat, 0, len(d.chats))
	for _, ch := range d.chats {
		chats = append(chats, ch)
	}
	d.chats = map[string]*acpChat{}
	d.mu.Unlock()
	var wg sync.WaitGroup
	for _, ch := range chats {
		wg.Add(1)
		go func(c *acpChat) {
			defer wg.Done()
			c.close()
		}(ch)
	}
	wg.Wait()
}

func (d *acpHub) closeBySessionID(agent, sid string) {
	ch, ok := d.bySessionID(agent, sid)
	if !ok {
		return
	}
	d.closeChat(ch.name)
}

func (d *acpHub) closeChat(name string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	ch := d.chats[name]
	delete(d.chats, name)
	d.mu.Unlock()
	if ch != nil {
		ch.close()
	}
}

func (ch *acpChat) resetRoomDiskSync() {
	if ch == nil || ch.s == nil || ch.s.chats == nil {
		return
	}
	rm := ch.s.chats.room(ch.name)
	rm.mu.Lock()
	rm.path = ""
	rm.agy = agyReader{}
	rm.agyStamp = ""
	rm.opencode = opencodeReader{}
	rm.opencodeStamp = ""
	rm.dshStamp = ""
	rm.liveText = ""
	rm.turnOpen = false
	rm.mu.Unlock()
}

func (ch *acpChat) close() {
	ch.mu.Lock()
	if ch.closing {
		ch.mu.Unlock()
		return
	}
	ch.closing = true
	turnCancel := ch.turnCancel
	ch.turnCancel = nil
	cancels := make([]func(), 0, len(ch.activePerms))
	for _, fn := range ch.activePerms {
		cancels = append(cancels, fn)
	}
	clear(ch.activePerms)
	ch.queue = nil
	ch.mu.Unlock()

	if turnCancel != nil {
		turnCancel()
	}
	for _, fn := range cancels {
		fn()
	}
	if ch.client != nil {
		ch.client.closeGraceful(ch.sessionID, ch.caps.Close)
	}
	ch.resetRoomDiskSync()
	ch.driver.invalidateCache(ch.s)
}

// startACPChat 启动全新或续接已有会话的原生 ACP 网页对话（dsh / agy / opencode 共用）。
func (s *Server) startACPChat(name, dir, resume, resumeTitle string, o ChatStart) (ChatInfo, error) {
	agent := normAgent(o.Agent)
	drv := acpDriverFor(agent)
	if drv == nil {
		return ChatInfo{}, fmt.Errorf("%s 不支持原生 ACP 对话", agentName(agent))
	}
	mode := o.PermissionMode
	if !drv.validMode(mode) {
		mode = drv.defaultMode()
	}
	if s.acp.has(name) {
		return ChatInfo{}, fmt.Errorf("对话 %s 已经在了", name)
	}
	if resume != "" {
		if existing, ok := s.acp.bySessionID(agent, resume); ok && existing.name != name {
			if o.name != "" {
				return ChatInfo{}, fmt.Errorf("会话 %s 已在 %s 中运行", resume, existing.name)
			}
			return s.chatAfterStart(existing.name, o)
		}
	}

	resolvedModel := drv.resolveModel(s, o.Model)
	spec, err := drv.spawnSpec(s, dir, mode, resolvedModel, o.Effort)
	if err != nil {
		return ChatInfo{}, err
	}

	now := time.Now().UnixMilli()
	ch := &acpChat{
		s:            s,
		driver:       drv,
		agent:        agent,
		name:         name,
		cwd:          dir,
		mode:         mode,
		createdAt:    now,
		lastActive:   now,
		toolMeta:     map[string]acpToolCallMeta{},
		pendingTools: map[string]acpToolCallMeta{},
		seenTools:    map[string]bool{},
		seenResults:  map[string]bool{},
		activePerms:  map[string]func(){},
	}
	spec.SuppressInitUpdates = true
	spec.OnUpdate = ch.handleUpdate
	spec.OnPermission = ch.handlePermission

	client, err := startACPClient(spec)
	if err != nil {
		return ChatInfo{}, err
	}
	ch.client = client

	bootCtx, bootCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer bootCancel()
	caps, err := client.initialize(bootCtx)
	if err != nil {
		client.close()
		return ChatInfo{}, fmt.Errorf("%s ACP 初始化失败: %w", agentName(agent), err)
	}
	ch.caps = caps

	var sid string
	var meta acpSessionMeta
	if resume != "" {
		resumeDir := dir
		// DSH session/resume 按 header 原始 cwd 校验；切换过工作目录的会话必须用 headerCwd 恢复
		if agent == agentDsh {
			if sess, ok := s.dshByID(resume); ok && sess.headerCwd != "" {
				resumeDir = sess.headerCwd
			}
		}
		meta, err = client.resumeSession(bootCtx, caps, resume, resumeDir)
		if err != nil {
			client.close()
			return ChatInfo{}, fmt.Errorf("%s ACP 恢复会话失败: %w", agentName(agent), err)
		}
		sid = resume
	} else {
		sid, meta, err = client.newSession(bootCtx, dir)
		if err != nil {
			client.close()
			return ChatInfo{}, fmt.Errorf("%s ACP 创建会话失败: %w", agentName(agent), err)
		}
		if o.name == "" {
			if projPath, ok := s.projectPath(o.Project); ok {
				name = chatNameFor(agent, projPath, sid)
				ch.name = name
			}
		}
	}
	ch.sessionID = sid
	opts := meta.ConfigOptions
	drv.onConfigOptions(s, opts)

	// 1. 严格应用权限模式（防止显式请求 plan/default 等只读或审批模式静默回落成更宽松的模式）
	if wantSrvMode, canSet := drv.serverMode(mode); canSet && wantSrvMode != "" {
		curSrvMode := currentACPMode(opts, meta.Modes)
		if curSrvMode != wantSrvMode {
			nextOpts, err := applyACPMode(bootCtx, client, sid, opts, wantSrvMode)
			if err != nil {
				client.close()
				return ChatInfo{}, fmt.Errorf("%s ACP 设置权限模式 %s 失败: %w", agentName(agent), mode, err)
			}
			if len(nextOpts) > 0 {
				opts = nextOpts
				drv.onConfigOptions(s, opts)
			}
		}
	}

	// 2. 应用显式指定的模型（非 default）
	curModel := currentACPModel(drv, opts)
	if resolvedModel != "" && !strings.EqualFold(resolvedModel, curModel) {
		encoded, err := drv.encodeModelValue(s, resolvedModel)
		if err != nil {
			client.close()
			return ChatInfo{}, fmt.Errorf("%s 解析模型 %q 失败: %w", agentName(agent), resolvedModel, err)
		}
		modelOpt := findACPConfigOpt(opts, "model", "model")
		if modelOpt == nil {
			client.close()
			return ChatInfo{}, fmt.Errorf("%s ACP 未提供可切换的模型选项", agentName(agent))
		}
		if encoded != modelOpt.CurrentValue {
			nextOpts, err := client.setConfigOption(bootCtx, sid, modelOpt.ID, encoded)
			if err != nil {
				client.close()
				return ChatInfo{}, fmt.Errorf("%s ACP 切换模型 %s 失败: %w", agentName(agent), resolvedModel, err)
			}
			if len(nextOpts) > 0 {
				opts = nextOpts
				drv.onConfigOptions(s, opts)
			}
		}
	}

	// 3. 应用显式指定的思考强度（仅当该模型确实提供对应档位时）
	curEffort := currentACPEffort(drv, opts)
	if o.Effort != "" && o.Effort != curEffort {
		if effOpt := findACPConfigOpt(opts, "thought_level", "thought_level", "effort", "reasoning_effort"); effOpt != nil && acpOptHasValue(effOpt, o.Effort) {
			nextOpts, err := client.setConfigOption(bootCtx, sid, effOpt.ID, o.Effort)
			if err != nil {
				client.close()
				return ChatInfo{}, fmt.Errorf("%s ACP 设置思考强度 %s 失败: %w", agentName(agent), o.Effort, err)
			}
			if len(nextOpts) > 0 {
				opts = nextOpts
				drv.onConfigOptions(s, opts)
			}
		}
	}

	ch.configOpts = opts
	ch.model = cmp.Or(currentACPModel(drv, opts), resolvedModel)
	if findACPConfigOpt(opts, "thought_level", "thought_level", "effort", "reasoning_effort") != nil {
		ch.effort = currentACPEffort(drv, opts)
	} else {
		ch.effort = ""
	}

	// 初始化/恢复历史会话时同步重置旧任务缓存（必须在向 s.acp 注册并开放订阅前完成）
	rm := s.chats.room(ch.name)
	rm.mu.Lock()
	rm.agyRun, rm.agyRunAt, rm.running = nil, time.Time{}, nil
	if resume != "" {
		loadedTitle := drv.preloadHistory(s, rm, sid)
		if resumeTitle == "" {
			resumeTitle = loadedTitle
		}
	}
	rm.mu.Unlock()

	s.acp.mu.Lock()
	if existing, ok := s.acp.chats[ch.name]; ok && existing.client.alive() {
		s.acp.mu.Unlock()
		client.close()
		return ChatInfo{}, fmt.Errorf("对话 %s 已经在了", ch.name)
	}
	s.acp.chats[ch.name] = ch
	s.acp.mu.Unlock()

	// 子进程异常退出时由单一监听器顺序收尾：先取消在途轮次/权限并标记休眠，再移除 hub 注册，防止 status.sync 竞态删条
	go func() {
		<-client.exited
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
		ch.mu.Unlock()

		if turnCancel != nil {
			turnCancel()
		}
		for _, fn := range cancels {
			fn()
		}

		// 先写休眠态再释放 hub 归属（owned 保护期间 status.sync 不会删除状态记录）
		if !wasClosing {
			log.Printf("%s ACP 会话 %s 意外退出: %s", agentName(agent), ch.name, oneLine(client.stderr.String(), 200))
			s.status.update(ch.name, false, func(a *agentState) {
				if a.Asleep == 0 {
					a.Asleep = time.Now().UnixMilli()
					a.Status = "idle"
					a.Activity = ""
					a.Pid = 0
				}
			})
		}
		s.acp.mu.Lock()
		if s.acp.chats[ch.name] == ch {
			delete(s.acp.chats, ch.name)
		}
		s.acp.mu.Unlock()
		ch.resetRoomDiskSync()
		ch.driver.invalidateCache(s)
	}()

	s.status.update(ch.name, true, func(a *agentState) {
		*a = agentState{
			Agent:     agent,
			Scanned:   false,
			Pid:       client.pid(),
			SessionID: sid,
			Cwd:       dir,
			Status:    "idle",
			Model:     ch.model,
			Effort:    ch.effort,
			Mode:      mode,
			Title:     resumeTitle,
			Since:     now,
			ModelAt:   now,
			EffortAt:  now,
		}
	})
	// 所有初始字段、room 历史与状态表均已落定，现在开放实时 session/update 派发（atomic release/acquire 屏障）
	client.suppressUpdate.Store(false)
	return s.chatAfterStart(ch.name, o)
}

func currentACPModel(drv acpDriver, opts []acpConfigOption) string {
	opt := findACPConfigOpt(opts, "model", "model")
	if opt == nil {
		return ""
	}
	return drv.decodeModelValue(opt.CurrentValue)
}

func currentACPEffort(drv acpDriver, opts []acpConfigOption) string {
	opt := findACPConfigOpt(opts, "thought_level", "thought_level", "effort", "reasoning_effort")
	if opt == nil {
		return ""
	}
	return drv.normalizeEffort(opt.CurrentValue)
}

func currentACPMode(opts []acpConfigOption, modes *acpModesState) string {
	if opt := findACPConfigOpt(opts, "mode", "mode"); opt != nil && opt.CurrentValue != "" {
		return opt.CurrentValue
	}
	if modes != nil {
		return modes.CurrentModeID
	}
	return ""
}

func applyACPMode(ctx context.Context, client *acpClient, sessionID string, opts []acpConfigOption, wantMode string) ([]acpConfigOption, error) {
	if opt := findACPConfigOpt(opts, "mode", "mode"); opt != nil {
		next, err := client.setConfigOption(ctx, sessionID, opt.ID, wantMode)
		if err == nil {
			return next, nil
		}
		// 部分实现仅支持 session/set_mode，兜底尝试一次
		if err2 := client.setMode(ctx, sessionID, wantMode); err2 == nil {
			return opts, nil
		}
		return nil, err
	}
	if err := client.setMode(ctx, sessionID, wantMode); err != nil {
		return nil, err
	}
	return opts, nil
}

// ============================================================================
// 5. 实时 ACP 事件流 → delta 流式输出 / 聚合 Entry / ContextUsage / PermissionReq
// ============================================================================

func (ch *acpChat) emitEntries(entries []Entry, ctxUpdated bool) {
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

// flushThoughtLocked 取出已聚合的思考段落；调用方须持有 ch.mu，返回后在锁外 emitEntries。
func (ch *acpChat) flushThoughtLocked(fallbackTS string) (Entry, bool) {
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

// flushTextLocked 取出已聚合的回复段落；调用方须持有 ch.mu，返回后在锁外 emitEntries。
func (ch *acpChat) flushTextLocked(fallbackTS string) (Entry, bool) {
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

// flushStreams 把尚未落盘的 thinking / text 流式缓冲完整提交为 Entry（每段各 1 条，绝不按 token 碎片落盘）。
func (ch *acpChat) flushStreams() {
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

func acpFirstNonEmptyJSON(candidates ...json.RawMessage) json.RawMessage {
	for _, c := range candidates {
		t := strings.TrimSpace(string(c))
		if t != "" && t != "null" && t != "{}" {
			return c
		}
	}
	for _, c := range candidates {
		t := strings.TrimSpace(string(c))
		if t != "" && t != "null" {
			return c
		}
	}
	return nil
}

func acpExtractResultText(raw json.RawMessage) string {
	var au acpUpdate
	if json.Unmarshal(raw, &au) != nil {
		return ""
	}
	if txt := acpResultText(&au); txt != "" {
		return txt
	}
	// 兜底提取 AGY / OpenCode 常见的 rawOutput.output 或纯字符串 rawOutput
	if len(au.RawOutput) > 0 {
		var s string
		if json.Unmarshal(au.RawOutput, &s) == nil && s != "" {
			return s
		}
		var m struct {
			Output string `json:"output"`
			Stdout string `json:"stdout"`
			Stderr string `json:"stderr"`
		}
		if json.Unmarshal(au.RawOutput, &m) == nil {
			return cmp.Or(m.Output, m.Stdout, m.Stderr)
		}
	}
	return ""
}

func (ch *acpChat) handleUpdate(sessionID string, raw json.RawMessage) {
	if sessionID != "" && sessionID != ch.sessionID {
		return
	}
	var u struct {
		SessionUpdate string            `json:"sessionUpdate"`
		Content       json.RawMessage   `json:"content"`
		ToolCallID    string            `json:"toolCallId"`
		Name          string            `json:"name"`
		Title         string            `json:"title"`
		Status        string            `json:"status"`
		RawInput      json.RawMessage   `json:"rawInput"`
		Args          json.RawMessage   `json:"args"`
		RawOutput     json.RawMessage   `json:"rawOutput"`
		Used          int               `json:"used"`
		Size          int               `json:"size"`
		CurrentModeID string            `json:"currentModeId"`
		ConfigOptions []acpConfigOption `json:"configOptions"`
	}
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	now := time.Now()
	nowMS := now.UnixMilli()
	ts := now.UTC().Format(time.RFC3339Nano)
	ch.mu.Lock()
	ch.lastActive = nowMS
	curModel := ch.model
	ch.mu.Unlock()

	var added []Entry
	var activity string
	var ctxUpdated bool

	switch u.SessionUpdate {
	case "agent_thought_chunk":
		txt := acpChunkText(u.Content)
		if txt != "" {
			ch.streamMu.Lock()
			ch.mu.Lock()
			if e, ok := ch.flushTextLocked(ts); ok {
				added = append(added, e)
			}
			if ch.thoughtTS == "" {
				ch.thoughtTS = ts
			}
			ch.thoughtBuf.WriteString(txt)
			ch.mu.Unlock()
			ch.emitEntries(added, false)
			added = nil
			ch.streamMu.Unlock()
			activity = "thinking"
		}

	case "agent_message_chunk":
		txt := acpChunkText(u.Content)
		if txt != "" {
			ch.streamMu.Lock()
			ch.mu.Lock()
			if e, ok := ch.flushThoughtLocked(ts); ok {
				added = append(added, e)
			}
			if ch.textTS == "" {
				ch.textTS = ts
			}
			ch.textBuf.WriteString(txt)
			ch.mu.Unlock()
			if len(added) > 0 {
				ch.emitEntries(added, false)
				added = nil
			}
			// 实时流式推送给页面 StreamText（段尾或工具调用前再合并为 1 条完整 Entry）
			rm := ch.s.chats.room(ch.name)
			rm.mu.Lock()
			rm.liveText += txt
			rm.broadcastLocked(map[string]any{"type": "delta", "text": txt})
			rm.mu.Unlock()
			ch.streamMu.Unlock()
			activity = "text"
		}

	case "tool_call":
		if u.ToolCallID == "" {
			return
		}
		rawName := cmp.Or(u.Name, u.Title)
		rawIn := acpFirstNonEmptyJSON(u.RawInput, u.Args)
		mappedName, mappedInput := ch.driver.normalizeTool(rawName, rawIn)
		ch.streamMu.Lock()
		ch.mu.Lock()
		if e, ok := ch.flushThoughtLocked(ts); ok {
			added = append(added, e)
		}
		if e, ok := ch.flushTextLocked(ts); ok {
			added = append(added, e)
		}
		meta := acpToolCallMeta{rawName: rawName, name: mappedName, rawInput: rawIn, normIn: mappedInput, ts: ts}
		ch.toolMeta[u.ToolCallID] = meta
		if u.Status == "pending" && !ch.seenTools[u.ToolCallID] {
			// OpenCode 首次 tool_call(status=pending) 常只有 {cwd}，待 in_progress/permission 补全入参后再落盘 1 条干净的 tool_use
			ch.pendingTools[u.ToolCallID] = meta
			ch.mu.Unlock()
		} else if !ch.seenTools[u.ToolCallID] {
			ch.seenTools[u.ToolCallID] = true
			delete(ch.pendingTools, u.ToolCallID)
			ch.mu.Unlock()
			added = append(added, makeACPToolUseEntry(ts, u.ToolCallID, mappedName, mappedInput))
		} else {
			ch.mu.Unlock()
		}
		ch.emitEntries(added, false)
		added = nil
		ch.streamMu.Unlock()
		activity = "tool:" + mappedName

	case "tool_call_update":
		if u.ToolCallID == "" {
			return
		}
		ch.streamMu.Lock()
		ch.mu.Lock()
		prev := ch.toolMeta[u.ToolCallID]
		pend, hasPend := ch.pendingTools[u.ToolCallID]
		rawName := cmp.Or(u.Name, prev.rawName, pend.rawName, u.Title)
		rawIn := acpFirstNonEmptyJSON(u.RawInput, u.Args, prev.rawInput, pend.rawInput)
		mappedName, mappedInput := ch.driver.normalizeTool(rawName, rawIn)
		meta := acpToolCallMeta{rawName: rawName, name: mappedName, rawInput: rawIn, normIn: mappedInput, ts: cmp.Or(prev.ts, pend.ts, ts)}
		ch.toolMeta[u.ToolCallID] = meta

		needEmitUse := false
		if !ch.seenTools[u.ToolCallID] && (u.Status == "in_progress" || u.Status == "completed" || u.Status == "failed") {
			if e, ok := ch.flushThoughtLocked(ts); ok {
				added = append(added, e)
			}
			if e, ok := ch.flushTextLocked(ts); ok {
				added = append(added, e)
			}
			ch.seenTools[u.ToolCallID] = true
			delete(ch.pendingTools, u.ToolCallID)
			needEmitUse = true
		} else if hasPend && u.Status == "pending" {
			ch.pendingTools[u.ToolCallID] = meta
		}
		needEmitRes := false
		if (u.Status == "completed" || u.Status == "failed") && !ch.seenResults[u.ToolCallID] {
			// 工具结果发出前必须先冲刷前序思考/文本缓冲，防止 tool_result(Role="user") 清空 rm.liveText 造成丢字乱序
			if e, ok := ch.flushThoughtLocked(ts); ok {
				added = append(added, e)
			}
			if e, ok := ch.flushTextLocked(ts); ok {
				added = append(added, e)
			}
			ch.seenResults[u.ToolCallID] = true
			ch.turnWorked = true
			needEmitRes = true
		}
		ch.mu.Unlock()

		if needEmitUse {
			added = append(added, makeACPToolUseEntry(meta.ts, u.ToolCallID, mappedName, mappedInput))
			activity = "tool:" + mappedName
		}
		if ch.agent == agentOpencode && opencodeIsSubagentTool(rawName) {
			if childID, structured := opencodeACPChildID(u.RawOutput, acpExtractResultText(raw), ch.sessionID); childID != "" {
				rm := ch.s.chats.room(ch.name)
				rm.mu.Lock()
				if rm.opencode.subs == nil {
					rm.opencode.subs = map[string]string{}
				}
				// 结构化字段始终优先；纯文本正则推断仅在尚未建立映射时作为兜底，绝不覆盖已有映射
				if structured || rm.opencode.subs[u.ToolCallID] == "" {
					rm.opencode.subs[u.ToolCallID] = childID
				}
				rm.mu.Unlock()
			}
		}
		if needEmitRes {
			added = append(added, Entry{
				Role: "user",
				TS:   ts,
				Blocks: []Block{{
					T:       "tool_result",
					ID:      u.ToolCallID,
					Text:    clip(acpExtractResultText(raw), maxResultLen),
					IsError: u.Status == "failed",
				}},
			})
			activity = "thinking"
		}
		ch.emitEntries(added, false)
		added = nil
		ch.streamMu.Unlock()

	case "session_info_update":
		if title := strings.TrimSpace(u.Title); title != "" {
			ch.s.status.update(ch.name, false, func(a *agentState) {
				if a.Name == "" { // 不覆盖用户手动重命名的标题
					a.Title = title
				}
			})
		}

	case "usage_update":
		if u.Used > 0 || u.Size > 0 {
			rm := ch.s.chats.room(ch.name)
			rm.mu.Lock()
			// AGY 首拍可能推 used=0；已有非零用量时忽略 0 覆盖
			if u.Used > 0 || rm.usage == nil {
				cu := &ContextUsage{
					TotalTokens: u.Used,
					MaxTokens:   u.Size,
					Model:       curModel,
				}
				if cu.MaxTokens > 0 {
					cu.Percentage = float64(cu.TotalTokens) / float64(cu.MaxTokens) * 100
				}
				rm.usage = cu
				rm.usageAt = nowMS
				if cu.TotalTokens > rm.peak {
					rm.peak = cu.TotalTokens
				}
				ctxUpdated = true
			}
			rm.mu.Unlock()
		}

	case "current_mode_update":
		if m := strings.TrimSpace(u.CurrentModeID); m != "" {
			ch.syncServerModeUpdate(m, nowMS)
		}

	case "config_option_update":
		if len(u.ConfigOptions) > 0 {
			ch.driver.onConfigOptions(ch.s, u.ConfigOptions)
			m := currentACPModel(ch.driver, u.ConfigOptions)
			eff := currentACPEffort(ch.driver, u.ConfigOptions)
			srvMode := currentACPMode(u.ConfigOptions, nil)
			ch.mu.Lock()
			ch.configOpts = u.ConfigOptions
			if m != "" {
				ch.model = m
			}
			if eff != "" || findACPConfigOpt(u.ConfigOptions, "thought_level", "thought_level", "effort", "reasoning_effort") != nil {
				ch.effort = eff
			}
			ch.mu.Unlock()
			ch.s.status.update(ch.name, false, func(a *agentState) {
				if m != "" {
					a.Model, a.ModelAt = m, nowMS
				}
				if eff != "" {
					a.Effort, a.EffortAt = eff, nowMS
				}
			})
			if srvMode != "" {
				ch.syncServerModeUpdate(srvMode, nowMS)
			}
		}
	}

	if activity != "" {
		ch.s.status.update(ch.name, false, func(a *agentState) {
			if a.Status == "running" {
				a.Activity = activity
			}
		})
	}
	ch.emitEntries(added, ctxUpdated)
}

func (ch *acpChat) syncServerModeUpdate(srvMode string, nowMS int64) {
	ch.mu.Lock()
	cur := ch.mode
	// OpenCode 客户端 auto 模式对应服务端 build，服务端上报 build 时保留 auto；
	// AGY bypassPermissions 走启动 flag，服务端上报 default 时保留 bypassPermissions。
	if (ch.agent == agentOpencode && cur == "auto" && srvMode == "build") ||
		(ch.agent == agentAgy && cur == "bypassPermissions") {
		ch.mu.Unlock()
		return
	}
	if !ch.driver.validMode(srvMode) || cur == srvMode {
		ch.mu.Unlock()
		return
	}
	ch.mode = srvMode
	ch.mu.Unlock()
	ch.s.status.update(ch.name, false, func(a *agentState) {
		a.Mode = srvMode
		a.ModelAt = nowMS
	})
}

func makeACPToolUseEntry(ts, callID, name string, input json.RawMessage) Entry {
	return Entry{
		Role: "assistant",
		TS:   ts,
		Blocks: []Block{{
			T:     "tool_use",
			ID:    callID,
			Name:  name,
			Input: input,
			Files: fileChanges(name, input, false),
		}},
	}
}

func acpChunkText(raw json.RawMessage) string {
	var c struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return ""
	}
	if c.Type == "image" {
		return "[图片]"
	}
	return c.Text
}

// handlePermission 把 ACP 的 session/request_permission 桥接成 rcweb 原生网页权限卡片。
func (ch *acpChat) handlePermission(reqID json.RawMessage, params acpPermissionParams) {
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	callID := params.ToolCall.ToolCallID

	// 合并已有 toolMeta 与 permission 报文里自带的 toolCall 信息，并在 streamMu 下有序冲刷未落盘的流式内容/待定 tool_use
	var flushed []Entry
	ch.streamMu.Lock()
	ch.mu.Lock()
	mode := ch.mode
	permGen := ch.turnGen
	turnActive := !ch.closing && ch.running && !ch.turnCancelled
	prev := ch.toolMeta[callID]
	pend := ch.pendingTools[callID]
	rawName := cmp.Or(params.ToolCall.Name, prev.rawName, pend.rawName, params.ToolCall.Title)
	rawIn := acpFirstNonEmptyJSON(params.ToolCall.RawInput, params.ToolCall.Args, prev.rawInput, pend.rawInput)
	mappedName, mappedInput := ch.driver.normalizeTool(cmp.Or(rawName, "Tool"), rawIn)
	if len(mappedInput) == 0 {
		mappedInput = json.RawMessage("{}")
	}
	if callID != "" {
		ch.toolMeta[callID] = acpToolCallMeta{rawName: rawName, name: mappedName, rawInput: rawIn, normIn: mappedInput, ts: cmp.Or(prev.ts, pend.ts, ts)}
	}
	if e, ok := ch.flushThoughtLocked(ts); ok {
		flushed = append(flushed, e)
	}
	if e, ok := ch.flushTextLocked(ts); ok {
		flushed = append(flushed, e)
	}
	if callID != "" && !ch.seenTools[callID] {
		ch.seenTools[callID] = true
		delete(ch.pendingTools, callID)
		flushed = append(flushed, makeACPToolUseEntry(ts, callID, mappedName, mappedInput))
	}
	ch.mu.Unlock()
	ch.emitEntries(flushed, false)
	ch.streamMu.Unlock()

	if !turnActive {
		_ = ch.client.respondPermission(reqID, "", true)
		return
	}

	// 按驱动权限策略自动放行或拒绝（如 DSH danger-full-access/read-only、OpenCode auto、AGY bypassPermissions）
	switch ch.driver.autoPermission(mode, mappedName) {
	case acpPermAllow:
		oid := pickACPOptionID(params.Options, "allow_once", "allow_always")
		if oid != "" {
			_ = ch.client.respondPermission(reqID, oid, false)
			return
		}
	case acpPermDeny:
		oid := pickACPOptionID(params.Options, "reject_once", "reject_always")
		_ = ch.client.respondPermission(reqID, oid, oid == "")
		return
	}

	permID := "acp-" + newID()
	canAlways := hasACPOptionKind(params.Options, "allow_always")
	req := &PermissionReq{
		ID:        permID,
		Tool:      mappedName,
		Input:     clipInput(mappedInput),
		CanAlways: canAlways,
		rawInput:  mappedInput,
		answer:    make(chan PermissionAnswer, 1),
		release:   make(chan struct{}),
		hold:      make(chan struct{}),
	}

	var fire <-chan time.Time
	var timer *time.Timer
	if auto := ch.s.autoApprove(); auto > 0 && !isACPQuestionTool(mappedName) {
		req.AutoAt = time.Now().Add(auto).UnixMilli()
		timer = time.NewTimer(auto)
		fire = timer.C
	}

	cancelCh := make(chan struct{})
	cancelOnce := sync.Once{}
	cancelFn := func() { cancelOnce.Do(func() { close(cancelCh) }) }

	ch.mu.Lock()
	if ch.closing || !ch.running || ch.turnCancelled || ch.turnGen != permGen {
		ch.mu.Unlock()
		if timer != nil {
			timer.Stop()
		}
		_ = ch.client.respondPermission(reqID, "", true)
		return
	}
	if ch.activePerms == nil {
		ch.activePerms = map[string]func(){}
	}
	ch.activePerms[permID] = cancelFn
	ch.mu.Unlock()

	rm := ch.s.chats.room(ch.name)
	rm.mu.Lock()
	rm.pending = append(rm.pending, req)
	rm.broadcastLocked(map[string]any{"type": "permission", "req": req, "now": time.Now().UnixMilli()})
	rm.mu.Unlock()

	ch.s.status.update(ch.name, false, func(a *agentState) {
		a.Status = "waiting"
		a.Detail = pendingTitle(agentName(ch.agent), mappedName)
		a.Since = time.Now().UnixMilli()
	})
	if ch.s.status != nil {
		ch.s.status.note(ch.name, Notice{
			Kind:  "waiting",
			Title: pendingTitle(agentName(ch.agent), mappedName),
			Body:  pendingText(mappedName, mappedInput),
			Tmux:  ch.name,
		})
	}

	defer func() {
		if timer != nil {
			timer.Stop()
		}
		ch.mu.Lock()
		delete(ch.activePerms, permID)
		ch.mu.Unlock()
		rm.mu.Lock()
		for i, p := range rm.pending {
			if p.ID == permID {
				rm.pending = append(rm.pending[:i], rm.pending[i+1:]...)
				break
			}
		}
		stillWaiting := len(rm.pending) > 0
		rm.mu.Unlock()
		if !stillWaiting {
			ch.s.status.update(ch.name, false, func(a *agentState) {
				if a.Status == "waiting" {
					a.Status = "running"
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
			switch ans.Choice {
			case "deny":
				oid := pickACPOptionID(params.Options, "reject_once", "reject_always")
				_ = ch.client.respondPermission(reqID, oid, oid == "")
			case "always":
				oid := pickACPOptionID(params.Options, "allow_always", "allow_once")
				_ = ch.client.respondPermission(reqID, oid, oid == "")
			default:
				oid := pickACPOptionID(params.Options, "allow_once", "allow_always")
				_ = ch.client.respondPermission(reqID, oid, oid == "")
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
			oid := pickACPOptionID(params.Options, "allow_once", "allow_always")
			_ = ch.client.respondPermission(reqID, oid, oid == "")
			ch.s.chats.autoApproved(ch.name, mappedName, pendingText(mappedName, mappedInput))
			return
		case <-req.release:
			_ = ch.client.respondPermission(reqID, "", true)
			return
		case <-cancelCh:
			_ = ch.client.respondPermission(reqID, "", true)
			return
		case <-ch.client.exited:
			return
		}
	}
}

// ============================================================================
// 6. 发送消息 / 排队 / 中断 / 动态切换模型、思考强度与权限模式
// ============================================================================

func (h *chatHub) sendACP(name, text string, attachments []string, isAutoRetry bool) error {
	return h.sendACPInternal(name, "", text, attachments, isAutoRetry, nil, true)
}

// sendACPNoWake 供已持有 s.waking.lock(name) 的调用方（如取消超时隔离重放）使用：
// 绝不调用 s.wake(name) 或按 asleep 重试，彻底杜绝非重入 waking.lock 自死锁。
func (h *chatHub) sendACPNoWake(name, text string, attachments []string) error {
	return h.sendACPInternal(name, "", text, attachments, false, nil, false)
}

// sendACPRetry 专供 auto_retry 路径使用：在单把 ch.mu 下原子核验重试仍有效、会话身份一致且当前空闲无队列，
// 防止与并发手动发送竞态导致自动续接被误塞进普通队列。
func (h *chatHub) sendACPRetry(name, wantSID, text string, current func() bool) error {
	return h.sendACPInternal(name, wantSID, text, nil, true, current, true)
}

func (h *chatHub) sendACPInternal(name, wantSID, text string, attachments []string, isAutoRetry bool, retryValid func() bool, allowWake bool) error {
	ups, err := loadUploads(attachments)
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" && len(ups) == 0 {
		return errors.New("消息是空的")
	}
	if isAutoRetry {
		if retryValid != nil && !retryValid() {
			return errRetryMoot
		}
	} else {
		h.retries.mu.Lock()
		h.retries.dropLocked(name)
		h.retries.mu.Unlock()
	}
	maxAttempts := 1
	if allowWake {
		maxAttempts = 2
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if allowWake {
			if err := h.s.wake(name); err != nil {
				return err
			}
		}
		ch, ok := h.s.acp.get(name)
		if !ok || !ch.client.alive() {
			if allowWake && attempt == 0 && h.s.asleep(name) {
				continue
			}
			return errors.New("ACP 会话已断开，请重新发消息或重开对话")
		}

		item := acpQueuedPrompt{
			outboxID:    "aq-" + newID(),
			text:        text,
			attachments: append([]string(nil), attachments...),
			at:          time.Now().UnixMilli(),
		}
		ch.mu.Lock()
		if ch.closing || ch.handoff || !ch.client.alive() {
			handoff := ch.handoff
			ch.mu.Unlock()
			if handoff {
				return errors.New("对话正在切换到终端")
			}
			if allowWake && attempt == 0 && h.s.asleep(name) {
				// 恰逢取消超时隔离刚落盘休眠态：重试一次 wake 等待 waking.lock 后平滑落入新连接
				continue
			}
			return errors.New("对话正在关闭或已断开")
		}
		if isAutoRetry {
			if (retryValid != nil && !retryValid()) || (wantSID != "" && ch.sessionID != wantSID) || ch.running || len(ch.queue) > 0 {
				ch.mu.Unlock()
				return errRetryMoot
			}
		} else if ch.running {
			ch.queue = append(ch.queue, item)
			ch.mu.Unlock()
			h.pushACPQueue(name)
			return nil
		}
		ch.running = true
		ch.turnGen++
		ch.turnCancelled = false
		ch.turnWorked = false
		turnCtx, turnCancel := context.WithCancel(context.Background())
		ch.turnCancel = turnCancel
		ch.toolMeta = map[string]acpToolCallMeta{}
		ch.pendingTools = map[string]acpToolCallMeta{}
		ch.seenTools = map[string]bool{}
		ch.seenResults = map[string]bool{}
		ch.mu.Unlock()
		_, displayText := acpBuildPromptBlocks(item.text, ups, ch.caps.Image)
		ch.appendUserEntry(displayText, item.text)
		go ch.runTurnLoop(item, turnCtx, turnCancel, true)
		return nil
	}
	return errors.New("ACP 会话已断开，请重新发消息或重开对话")
}

func (h *chatHub) acpQueuedMsgs(name string) []QueuedMsg {
	ch, ok := h.s.acp.get(name)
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

func (h *chatHub) pushACPQueue(name string) {
	rm := h.room(name)
	a, _ := h.s.status.get(name)
	rm.mu.Lock()
	h.pushQueueLocked(rm, h.infoLocked(rm, a).Status)
	rm.mu.Unlock()
}

func acpBuildPromptBlocks(text string, ups []*Upload, imageEnabled bool) ([]acpPromptBlock, string) {
	var blocks []acpPromptBlock
	var fallbackUps []*Upload
	var inlineImgs []acpPromptBlock

	for _, u := range ups {
		if imageEnabled && u.Image && u.vision != "" && isACPRasterMIME(u.mime) {
			if data, err := os.ReadFile(u.vision); err == nil && len(data) > 0 && len(data) <= 8<<20 {
				inlineImgs = append(inlineImgs, acpPromptBlock{
					Type:     "image",
					MimeType: u.mime,
					Data:     base64.StdEncoding.EncodeToString(data),
				})
				continue
			}
		}
		fallbackUps = append(fallbackUps, u)
	}
	displayText := text
	if len(ups) > 0 {
		displayText = withAttachments(text, ups)
	}
	promptText := text
	if len(fallbackUps) > 0 {
		promptText = withAttachments(text, fallbackUps)
	}
	if strings.TrimSpace(promptText) != "" {
		blocks = append(blocks, acpPromptBlock{Type: "text", Text: promptText})
	}
	blocks = append(blocks, inlineImgs...)
	return blocks, displayText
}

func isACPRasterMIME(m string) bool {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return true
	}
	return false
}

func (ch *acpChat) appendUserEntry(displayText, rawText string) {
	now := time.Now()
	nowMS := now.UnixMilli()
	ts := now.UTC().Format(time.RFC3339Nano)
	ch.mu.Lock()
	ch.lastActive = nowMS
	ch.mu.Unlock()
	userEntry := Entry{
		Role:   "user",
		TS:     ts,
		Blocks: []Block{{T: "text", Text: clip(displayText, maxTextLen)}},
	}
	rm := ch.s.chats.room(ch.name)
	rm.mu.Lock()
	rm.turnOpen = true
	rm.entries = append(rm.entries, userEntry)
	if len(rm.entries) > sessionLimit {
		cut := len(rm.entries) - sessionLimit
		rm.entries = rm.entries[cut:]
		rm.base += cut
	}
	rm.broadcastLocked(map[string]any{"type": "entry", "entry": liteEntries([]Entry{userEntry})[0]})
	rm.mu.Unlock()
	ch.s.status.update(ch.name, false, func(a *agentState) {
		a.Status = "running"
		a.Activity = "thinking"
		a.Detail = ""
		a.Since = nowMS
		if a.Title == "" {
			a.Title = titleText(rawText)
		}
	})
}

func (ch *acpChat) runTurnLoop(first acpQueuedPrompt, turnCtx context.Context, turnCancel context.CancelFunc, alreadyAppended bool) {
	cur := first
	ctx := turnCtx
	cancel := turnCancel
	appended := alreadyAppended
	for {
		cancelTimedOut := ch.runOneTurn(cur, ctx, appended)
		cancel()
		appended = false
		if cancelTimedOut {
			// 取消后 2 秒内未收到对端 prompt 终态响应：保持 running/queue 受保护状态直进 waking.lock，
			// 先写 Asleep 再杀旧进程并在同一把 waking.lock 内恢复重放，彻底消除删条、跟发报错与接力抢占窗口
			ch.isolateAndReplayAfterCancelTimeout()
			return
		}
		ch.mu.Lock()
		if ch.closing || !ch.client.alive() || len(ch.queue) == 0 {
			dropped := 0
			if ch.closing || !ch.client.alive() {
				dropped = len(ch.queue)
				ch.queue = nil
			}
			ch.running = false
			ch.turnCancel = nil
			ch.mu.Unlock()
			ch.s.chats.pushACPQueue(ch.name)
			if dropped > 0 && !ch.client.alive() {
				rm := ch.s.chats.room(ch.name)
				rm.mu.Lock()
				rm.broadcastLocked(map[string]string{"type": "notice", "message": fmt.Sprintf("%s ACP 连接已断开，排队中的 %d 条消息未发出，请重发", agentName(ch.agent), dropped)})
				rm.mu.Unlock()
			}
			return
		}
		cur = ch.queue[0]
		ch.queue = ch.queue[1:]
		ch.turnGen++
		ch.turnCancelled = false
		ch.turnWorked = false
		ctx, cancel = context.WithCancel(context.Background())
		ch.turnCancel = cancel
		ch.toolMeta = map[string]acpToolCallMeta{}
		ch.pendingTools = map[string]acpToolCallMeta{}
		ch.seenTools = map[string]bool{}
		ch.seenResults = map[string]bool{}
		ch.mu.Unlock()
		ch.s.chats.pushACPQueue(ch.name)
	}
}

// isolateAndReplayAfterCancelTimeout 在取消超时后持 waking.lock 原子完成：
//  1. 冻结旧连接并收走全部待重放排队消息（含隔离前刚入队的消息）；
//  2. 先落休眠态 Asleep 再终止旧子进程，避免退出监听器删 hub 后被 status.sync 删条，同时让并发跟发排队等待 waking.lock；
//  3. 若仍有排队消息，在释放 waking.lock 前原地恢复新 ACP 会话并直接注入全部排队消息，消除并发终端接力抢占窗口。
func (ch *acpChat) isolateAndReplayAfterCancelTimeout() {
	unlock := ch.s.waking.lock(ch.name)
	defer unlock()

	ch.s.acp.mu.Lock()
	stillOwned := ch.s.acp.chats[ch.name] == ch
	ch.s.acp.mu.Unlock()

	ch.mu.Lock()
	wasClosing := ch.closing
	if wasClosing || !stillOwned {
		ch.running = false
		ch.turnCancel = nil
		ch.queue = nil
		ch.mu.Unlock()
		ch.s.chats.pushACPQueue(ch.name)
		return
	}
	ch.mu.Unlock()

	// 先落休眠态 Asleep 再置 closing 并杀进程：
	// 1. 防止退出监听器看到 wasClosing=true 提前删 hub 引发 status.sync 删条；
	// 2. 并发跟发见到 Asleep>0 进入 s.wake() 排队等待我们手里的 waking.lock，绝不误报关闭或错落 tmux 分支。
	ch.s.status.update(ch.name, false, func(a *agentState) {
		if a.Asleep == 0 {
			a.Asleep = time.Now().UnixMilli()
			a.Status = "idle"
			a.Activity = ""
			a.Pid = 0
		}
	})

	ch.mu.Lock()
	ch.closing = true
	ch.running = false
	ch.turnCancel = nil
	remaining := append([]acpQueuedPrompt(nil), ch.queue...)
	ch.queue = nil
	ch.mu.Unlock()
	ch.s.chats.pushACPQueue(ch.name)

	if ch.client != nil {
		ch.client.closeGraceful(ch.sessionID, false)
	}
	ch.s.acp.mu.Lock()
	if ch.s.acp.chats[ch.name] == ch {
		delete(ch.s.acp.chats, ch.name)
	}
	ch.s.acp.mu.Unlock()
	ch.resetRoomDiskSync()
	ch.driver.invalidateCache(ch.s)

	a, ok := ch.s.status.get(ch.name)
	if !ok || len(remaining) == 0 {
		return
	}
	if err := ch.s.restoreChat(ch.name, openChatOf(a)); err != nil {
		rm := ch.s.chats.room(ch.name)
		rm.mu.Lock()
		rm.broadcastLocked(map[string]string{
			"type":    "notice",
			"message": fmt.Sprintf("%s 中断重置连接后恢复失败，排队中的 %d 条消息未发出：%v", agentName(ch.agent), len(remaining), err),
		})
		rm.mu.Unlock()
		return
	}
	// restoreChat 已完成新 ACP 注册：趁仍持 waking.lock 走 sendACPNoWake 直接注入并启动首条；
	// 即便新子进程在此瞬间异常退出被写回 Asleep，sendACPNoWake 也绝不重入 waking.lock 导致自死锁
	for i, it := range remaining {
		if err := ch.s.chats.sendACPNoWake(ch.name, it.text, it.attachments); err != nil {
			rm := ch.s.chats.room(ch.name)
			rm.mu.Lock()
			rm.broadcastLocked(map[string]string{
				"type":    "notice",
				"message": fmt.Sprintf("%s 中断重置连接后重放失败，排队中的 %d 条消息未发出：%v", agentName(ch.agent), len(remaining)-i, err),
			})
			rm.mu.Unlock()
			return
		}
	}
}

func (ch *acpChat) runOneTurn(item acpQueuedPrompt, turnCtx context.Context, alreadyAppended bool) bool {
	ups, _ := loadUploads(item.attachments)
	blocks, displayText := acpBuildPromptBlocks(item.text, ups, ch.caps.Image)
	if len(blocks) == 0 {
		return false
	}
	if !alreadyAppended {
		ch.appendUserEntry(displayText, item.text)
	}
	rm := ch.s.chats.room(ch.name)

	start := time.Now()
	var stopReason string
	var err error
	var cancelTimedOut atomic.Bool
	// 中断先于 prompt 提交到达时直接按取消收尾，绝不再向对端发出已取消轮次的 prompt
	if turnCtx.Err() != nil {
		stopReason = "cancelled"
	} else {
		promptCtx, promptCancel := context.WithCancel(context.Background())
		promptDone := make(chan struct{})
		stopWatch := context.AfterFunc(turnCtx, func() {
			// 给 session/cancel 2 秒优雅收尾窗口，超时后强制解除本地等待并标记隔离旧连接
			go func() {
				t := time.NewTimer(2 * time.Second)
				defer t.Stop()
				select {
				case <-t.C:
					cancelTimedOut.Store(true)
					promptCancel()
				case <-promptDone:
				}
			}()
		})
		stopReason, err = ch.client.prompt(promptCtx, ch.sessionID, blocks)
		close(promptDone)
		stopWatch()
		promptCancel()
	}
	timedOut := cancelTimedOut.Load() && errors.Is(err, context.Canceled)
	durMS := time.Since(start).Milliseconds()

	// 无论成功、取消还是出错，先把已收到的 thinking / text 缓冲完整落盘，并清掉残留权限卡片与前端 live 光标
	ch.flushStreams()

	endMS := time.Now().UnixMilli()
	ch.mu.Lock()
	ch.lastActive = endMS
	wasClosing := ch.closing
	wasCancelled := ch.turnCancelled || turnCtx.Err() != nil
	worked := ch.turnWorked
	leftoverPerms := make([]func(), 0, len(ch.activePerms))
	for _, fn := range ch.activePerms {
		leftoverPerms = append(leftoverPerms, fn)
	}
	clear(ch.activePerms)
	ch.mu.Unlock()

	for _, fn := range leftoverPerms {
		fn()
	}

	rm.mu.Lock()
	rm.turnOpen = false
	rm.liveText = ""
	rm.mu.Unlock()

	ch.driver.invalidateCache(ch.s)
	if wasClosing {
		return false
	}
	if errors.Is(err, context.Canceled) && wasCancelled {
		err = nil
		stopReason = "cancelled"
	}

	switch {
	case err != nil:
		msg := oneLine(err.Error(), 240)
		retrying := ch.s.chats.acpRetry(ch.name, ch.agent, ch.sessionID, msg, worked)
		ch.s.status.update(ch.name, false, func(a *agentState) {
			a.Status = "error"
			a.Activity = ""
			a.Detail = msg
			a.Since = endMS
		})
		rm.mu.Lock()
		rm.broadcastLocked(map[string]any{"type": "result", "ok": false, "subtype": "error", "cost": 0, "durationMs": durMS})
		rm.mu.Unlock()
		if !retrying && ch.s.status != nil {
			ch.s.status.note(ch.name, Notice{
				Kind:  "error",
				Title: agentName(ch.agent) + " 出错了",
				Body:  msg,
				Tmux:  ch.name,
			})
		}
	case stopReason == "cancelled":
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
		rm.broadcastLocked(map[string]any{"type": "result", "ok": false, "subtype": "cancelled", "cost": 0, "durationMs": durMS})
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
			"cost":       0,
			"durationMs": durMS,
		})
		rm.mu.Unlock()
	}
	return timedOut
}

func (h *chatHub) interruptACP(name string) error {
	h.retries.mu.Lock()
	h.retries.dropLocked(name)
	h.retries.mu.Unlock()
	ch, ok := h.s.acp.get(name)
	if !ok || !ch.client.alive() {
		return nil
	}
	// 中断只停止当前轮次与本轮权限请求，保留 ch.queue 中已接受的排队消息在当前轮次收尾后继续发出
	ch.mu.Lock()
	ch.turnCancelled = true
	turnCancel := ch.turnCancel
	cancels := make([]func(), 0, len(ch.activePerms))
	for _, fn := range ch.activePerms {
		cancels = append(cancels, fn)
	}
	clear(ch.activePerms)
	ch.mu.Unlock()
	if turnCancel != nil {
		turnCancel()
	}
	for _, fn := range cancels {
		fn()
	}
	return ch.client.cancel(ch.sessionID)
}

func (h *chatHub) setACPModel(name, model, effort string) error {
	if err := h.s.wake(name); err != nil {
		return err
	}
	ch, ok := h.s.acp.get(name)
	if !ok || !ch.client.alive() {
		return errors.New("ACP 会话不在了")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	now := time.Now().UnixMilli()

	ch.mu.Lock()
	curOpts := append([]acpConfigOption(nil), ch.configOpts...)
	ch.mu.Unlock()

	if model != "" {
		encoded, err := ch.driver.encodeModelValue(h.s, model)
		if err != nil {
			return fmt.Errorf("无法解析 %s 模型 %q: %w", agentName(ch.agent), model, err)
		}
		modelOpt := findACPConfigOpt(curOpts, "model", "model")
		configID := "model"
		if modelOpt != nil {
			configID = modelOpt.ID
		}
		opts, err := ch.client.setConfigOption(ctx, ch.sessionID, configID, encoded)
		if err != nil {
			return fmt.Errorf("切换 %s 模型失败: %w", agentName(ch.agent), err)
		}
		if len(opts) > 0 {
			curOpts = opts
			ch.driver.onConfigOptions(h.s, opts)
		}
		curModel := cmp.Or(currentACPModel(ch.driver, curOpts), ch.driver.decodeModelValue(encoded))
		curEffort := currentACPEffort(ch.driver, curOpts)
		hasEffOpt := findACPConfigOpt(curOpts, "thought_level", "thought_level", "effort", "reasoning_effort") != nil
		ch.mu.Lock()
		ch.configOpts = curOpts
		ch.model = curModel
		if hasEffOpt {
			ch.effort = curEffort
		}
		ch.mu.Unlock()
		h.s.status.update(name, false, func(a *agentState) {
			a.Model, a.ModelAt = curModel, now
			if hasEffOpt {
				a.Effort, a.EffortAt = curEffort, now
			}
		})
	}
	if effort != "" {
		effOpt := findACPConfigOpt(curOpts, "thought_level", "thought_level", "effort", "reasoning_effort")
		if effOpt == nil {
			return fmt.Errorf("%s 当前模型不支持切换思考强度", agentName(ch.agent))
		}
		opts, err := ch.client.setConfigOption(ctx, ch.sessionID, effOpt.ID, effort)
		if err != nil {
			return fmt.Errorf("切换 %s 思考强度失败: %w", agentName(ch.agent), err)
		}
		if len(opts) > 0 {
			curOpts = opts
			ch.driver.onConfigOptions(h.s, opts)
		}
		curEffort := cmp.Or(currentACPEffort(ch.driver, curOpts), effort)
		ch.mu.Lock()
		ch.configOpts = curOpts
		ch.effort = curEffort
		ch.mu.Unlock()
		h.s.status.update(name, false, func(a *agentState) {
			a.Effort, a.EffortAt = curEffort, now
		})
	}
	return nil
}

func (h *chatHub) setACPMode(name, mode string) error {
	if err := h.s.wake(name); err != nil {
		return err
	}
	ch, ok := h.s.acp.get(name)
	if !ok || !ch.client.alive() {
		return errors.New("ACP 会话不在了")
	}
	ch.mu.Lock()
	curMode := ch.mode
	curOpts := append([]acpConfigOption(nil), ch.configOpts...)
	ch.mu.Unlock()
	if curMode == mode {
		return nil
	}
	if err := ch.driver.validateLiveModeSwitch(curMode, mode); err != nil {
		return err
	}
	srvMode, canSet := ch.driver.serverMode(mode)
	if !canSet {
		return fmt.Errorf("%s ACP 当前对话无法中途切换权限模式", agentName(ch.agent))
	}
	if srvMode != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		nextOpts, err := applyACPMode(ctx, ch.client, ch.sessionID, curOpts, srvMode)
		if err != nil {
			return fmt.Errorf("切换 %s 权限模式失败: %w", agentName(ch.agent), err)
		}
		if len(nextOpts) > 0 {
			ch.driver.onConfigOptions(h.s, nextOpts)
			ch.mu.Lock()
			ch.configOpts = nextOpts
			ch.mu.Unlock()
		}
	}
	now := time.Now().UnixMilli()
	ch.mu.Lock()
	ch.mode = mode
	ch.mu.Unlock()
	h.s.status.update(name, false, func(a *agentState) {
		a.Mode = mode
		a.ModelAt = now
	})
	return nil
}
