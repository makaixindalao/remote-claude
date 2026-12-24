package main

import (
	"bufio"
	"bytes"
	"context"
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
	"syscall"
	"time"
	"unicode"
)

// 方式 2 执行器层：纯 Go 直连三家 CLI 的原生结构化流协议（零外部 Node/ACP 桥依赖）
//   - claude / reclaude: reclaude -p --input-format stream-json --output-format stream-json --verbose [--permission-prompt-tool stdio]
//   - agy:               agy --input-format stream-json --output-format stream-json -p ""
//   - codex:             codex app-server --listen stdio://
//
// 多方并行只读审查与终验统一使用原生无头 + 原生结构化 JSON Schema 输出：
//   - codex:             codex exec -s read-only --ephemeral --output-schema <f> -o <out> -   (stdin)
//   - claude / reclaude: reclaude -p --permission-mode dontAsk --output-format json --json-schema <schema>  (stdin)
//   - agy:               agy --mode plan --sandbox --settings <只读命令白名单> --output-format json --json-schema <schema> -p <prompt|file ref>

type StreamTurnResult struct {
	SessionID        string
	Text             string
	StructuredOutput json.RawMessage
	ActualModel      string
	IsError          bool
	Error            string
}

type StreamCallbacks struct {
	OnSessionID  func(id string)
	OnMsg        func(msg WorkflowMsg)
	OnDelta      func(msgID, text string)
	OnMsgDone    func(msgID string)
	OnActivity   func(activity string)
	OnSubagents  func(subs []WorkflowSubagent)
	OnPermission func(req WorkflowPermissionReq, respond func(allow bool, permanent bool, note string))
}

type StreamSession interface {
	SendTurn(ctx context.Context, text string) (StreamTurnResult, error)
	Interrupt() error
	Close() error
	SessionID() string
	Alive() bool
	WorkDir() string
}

type StreamStartOpts struct {
	TaskID               string
	UnitID               string
	RunID                string
	Role                 string
	WorkDir              string
	ResumeID             string
	Endpoint             RoleEndpoint
	AgyDir               string          // 用于 AGY 非 plan 模式合并用户已有 settings.json 白名单
	AgyExtraAllow        []string        // 额外放行的 AGY 命令前缀（仅 plan 模式读取全局只读白名单 + 本任务临时放行）
	AgyRefreshExtraAllow func() []string // 审批重启前拉取最新有效白名单，避免旧会话快照复活已撤销规则
	CB                   StreamCallbacks
}

type HeadlessReviewOpts struct {
	WorkDir       string
	Endpoint      RoleEndpoint
	Prompt        string
	Schema        string
	Timeout       time.Duration
	AgyExtraAllow []string // 额外放行的 AGY 命令前缀（永久白名单 + 本任务临时放行）
}

type HeadlessReviewOutput struct {
	RawLog           string
	StructuredOutput json.RawMessage
	ActualModel      string
}

type wfRunnerFactory interface {
	StartStream(ctx context.Context, opts StreamStartOpts) (StreamSession, error)
	RunHeadlessJSON(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error)
}

type realWfRunnerFactory struct {
	s *Server
}

func (f *realWfRunnerFactory) StartStream(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
	switch normAgent(opts.Endpoint.Agent) {
	case agentClaude:
		return startClaudeStreamSession(ctx, f.s.claudeBin(), opts)
	case agentAgy:
		if opts.AgyDir == "" && f.s != nil {
			opts.AgyDir = f.s.cfg.AgyDir
		}
		return startAgyStreamSession(ctx, f.s.agentBin(agentAgy), opts)
	case agentCodex:
		return startCodexAppServerSession(ctx, f.s.agentBin(agentCodex), opts)
	case agentOmp:
		return startOmpRpcSession(ctx, f.s, f.s.agentBin(agentOmp), opts)
	case agentOpencode:
		return startOpencodeStreamSession(ctx, f.s, f.s.agentBin(agentOpencode), opts)
	default:
		return nil, fmt.Errorf("不支持的工作流 CLI: %s", opts.Endpoint.Agent)
	}
}

func (f *realWfRunnerFactory) RunHeadlessJSON(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	// 提示词里会拼入 diff、测试日志等任意内容（含 GBK 等非 UTF-8 源文件），Codex 遇到非法 UTF-8 会直接拒读
	opts.Prompt = validPromptUTF8(opts.Prompt)
	switch normAgent(opts.Endpoint.Agent) {
	case agentClaude:
		return runClaudeHeadlessJSON(ctx, f.s.claudeBin(), opts)
	case agentAgy:
		return runAgyHeadlessJSON(ctx, f.s.agentBin(agentAgy), opts)
	case agentCodex:
		return runCodexHeadlessJSON(ctx, f.s.agentBin(agentCodex), opts)
	case agentOmp:
		return runOmpHeadlessJSON(ctx, f.s, f.s.agentBin(agentOmp), opts)
	case agentOpencode:
		return runOpencodeHeadlessJSON(ctx, f.s, f.s.agentBin(agentOpencode), opts)
	default:
		return HeadlessReviewOutput{}, fmt.Errorf("不支持的审查 CLI: %s", opts.Endpoint.Agent)
	}
}

// cleanChildEnv 复用项目既有 childEnv()：彻底剔除 RCWEB_* 机密与会话标记，再补上非交互沙箱标志。
func cleanChildEnv() []string {
	return childEnv("IS_SANDBOX=1", "GIT_TERMINAL_PROMPT=0")
}

// cleanAgentChildEnv 在 cleanChildEnv 基础上附加目标 CLI 的原生数据目录环境变量（如 OMP_AGENT_DIR / XDG_DATA_HOME）。
func cleanAgentChildEnv(s *Server, agent string) []string {
	if s != nil {
		return s.agentChildEnv(agent, "IS_SANDBOX=1", "GIT_TERMINAL_PROMPT=0")
	}
	return cleanChildEnv()
}

// terminateStreamProc 优雅终止并确定性回收常驻流式子进程组（绝不使用延迟 timer 避免 PID 复用误杀）。
func terminateStreamProc(cmd *exec.Cmd, exited <-chan struct{}) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case <-exited:
		return
	case <-time.After(600 * time.Millisecond):
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
	}
}

// ============================================================================
// 1. Claude / Reclaude 双向常驻 stream-json（含 stdio control_request 权限审批）
// ============================================================================

type claudeStreamSession struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	lines   chan string
	readErr chan error
	done    chan struct{}
	exited  chan struct{}
	mu      sync.Mutex // 仅保护生命周期状态（closed / sid / model），绝不包裹阻塞写
	writeMu sync.Mutex // 仅串行化 stdin 写入，Close() 无需等待 writeMu
	turnSem chan struct{}
	sid     string
	model   string
	closed  bool
	opts    StreamStartOpts
	subs    map[string]WorkflowSubagent
	stderr  *limitedBuffer
}

func startClaudeStreamSession(ctx context.Context, bin string, opts StreamStartOpts) (*claudeStreamSession, error) {
	args := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		// 边写边推文本增量：架构师输出几十 KB 规划块要好几分钟，没有增量时界面一直停在「思考中」像卡死
		"--include-partial-messages",
	}
	if opts.Endpoint.Model != "" && opts.Endpoint.Model != "default" {
		args = append(args, "--model", opts.Endpoint.Model)
	}
	if opts.Endpoint.Effort != "" {
		args = append(args, "--effort", opts.Endpoint.Effort)
	}
	if opts.ResumeID != "" {
		args = append(args, "--resume", opts.ResumeID)
	}
	mode := opts.Endpoint.PermissionMode
	switch mode {
	case "bypassPermissions":
		args = append(args, "--dangerously-skip-permissions")
	case "", "default":
		args = append(args, "--permission-mode", "default", "--permission-prompt-tool", "stdio")
	default:
		args = append(args, "--permission-mode", mode, "--permission-prompt-tool", "stdio")
	}

	cmd := exec.Command(bin, args...)
	cmd.Dir = opts.WorkDir
	cmd.Env = cleanChildEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	sess := &claudeStreamSession{
		cmd:     cmd,
		stdin:   stdin,
		lines:   make(chan string, 256),
		readErr: make(chan error, 1),
		done:    make(chan struct{}),
		exited:  make(chan struct{}),
		turnSem: make(chan struct{}, 1),
		sid:     opts.ResumeID,
		opts:    opts,
		subs:    map[string]WorkflowSubagent{},
		stderr:  newLimitedBuffer(256 << 10),
	}
	cmd.Stderr = sess.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 %s 失败: %w", bin, err)
	}
	go func() {
		defer close(sess.exited)
		defer close(sess.lines)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 8<<20)
		for sc.Scan() {
			line := sc.Text()
			select {
			case sess.lines <- line:
			case <-sess.done:
				goto finish
			}
		}
		if sc.Err() != nil && cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	finish:
		_, _ = io.Copy(io.Discard, stdout)
		waitErr := cmd.Wait()
		if err := sc.Err(); err != nil {
			sess.readErr <- err
		} else {
			sess.readErr <- waitErr
		}
	}()
	return sess, nil
}

func (c *claudeStreamSession) SessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sid
}

func (c *claudeStreamSession) WorkDir() string { return c.opts.WorkDir }

func (c *claudeStreamSession) Alive() bool {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return false
	}
	select {
	case <-c.exited:
		return false
	default:
		return true
	}
}

func (c *claudeStreamSession) writeLine(ctx context.Context, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return errors.New("claude 流式会话已关闭")
	}
	payload := append(raw, '\n')
	errCh := make(chan error, 1)
	go func() {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		c.mu.Lock()
		isClosed := c.closed
		c.mu.Unlock()
		if isClosed {
			errCh <- errors.New("claude 流式会话已关闭")
			return
		}
		_, werr := c.stdin.Write(payload)
		errCh <- werr
	}()
	select {
	case werr := <-errCh:
		return werr
	case <-ctx.Done():
		_ = c.Close()
		return ctx.Err()
	case <-c.done:
		return errors.New("claude 流式会话已关闭")
	}
}

func (c *claudeStreamSession) handleControlRequest(ctx context.Context, reqID string, rawReq json.RawMessage) {
	var req struct {
		Subtype  string          `json:"subtype"`
		ToolName string          `json:"tool_name"`
		Input    json.RawMessage `json:"input"`
	}
	_ = json.Unmarshal(rawReq, &req)
	reply := func(allow bool, msg string) {
		var body map[string]any
		if allow {
			var parsedIn any = map[string]any{}
			if len(req.Input) > 0 {
				_ = json.Unmarshal(req.Input, &parsedIn)
			}
			body = map[string]any{
				"behavior":     "allow",
				"updatedInput": parsedIn,
			}
		} else {
			if msg == "" {
				msg = "操作被拒绝"
			}
			body = map[string]any{
				"behavior": "deny",
				"message":  msg,
			}
		}
		_ = c.writeLine(ctx, map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": reqID,
				"response":   body,
			},
		})
	}
	if req.Subtype != "can_use_tool" {
		reply(false, "unsupported control_request subtype: "+req.Subtype)
		return
	}
	if c.opts.Endpoint.PermissionMode == "plan" {
		reply(false, "plan 只读模式拒绝修改操作")
		return
	}
	if c.opts.CB.OnPermission == nil {
		reply(false, "未挂载权限审批回调")
		return
	}
	perm := WorkflowPermissionReq{
		ID:        "perm-" + randHexStr(8),
		TaskID:    c.opts.TaskID,
		UnitID:    c.opts.UnitID,
		RunID:     c.opts.RunID,
		Role:      c.opts.Role,
		Agent:     agentClaude,
		Tool:      req.ToolName,
		Summary:   oneLine(string(req.Input), 180),
		Detail:    req.Input,
		CreatedAt: time.Now().UnixMilli(),
	}
	done := make(chan struct {
		allow bool
		note  string
	}, 1)
	c.opts.CB.OnPermission(perm, func(allow bool, _ bool, note string) {
		select {
		case done <- struct {
			allow bool
			note  string
		}{allow, note}:
		default:
		}
	})
	select {
	case ans := <-done:
		reply(ans.allow, ans.note)
	case <-ctx.Done():
		reply(false, "turn cancelled")
	case <-c.done:
		reply(false, "session closed")
	}
}

func (c *claudeStreamSession) SendTurn(ctx context.Context, text string) (StreamTurnResult, error) {
	if err := acquireTurnSem(ctx, c.turnSem, c.done); err != nil {
		return StreamTurnResult{SessionID: c.SessionID(), IsError: true, Error: err.Error()}, err
	}
	defer func() { <-c.turnSem }()

	if err := c.writeLine(ctx, map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": text,
		},
	}); err != nil {
		return StreamTurnResult{SessionID: c.SessionID(), IsError: true, Error: err.Error()}, fmt.Errorf("写入 claude stdin 失败: %w", err)
	}

	var lastText strings.Builder
	ts := newClaudeTextStream(c.opts.CB)
	defer ts.finish()
	for {
		select {
		case <-ctx.Done():
			_ = c.Close()
			return StreamTurnResult{SessionID: c.SessionID(), IsError: true, Error: ctx.Err().Error()}, ctx.Err()
		case line, ok := <-c.lines:
			if !ok {
				var rerr error
				select {
				case rerr = <-c.readErr:
				default:
				}
				errMsg := strings.TrimSpace(c.stderr.String())
				if rerr != nil && errMsg == "" {
					errMsg = rerr.Error()
				}
				if errMsg == "" {
					errMsg = "claude 进程提前退出"
				}
				return StreamTurnResult{SessionID: c.SessionID(), Text: lastText.String(), IsError: true, Error: errMsg}, errors.New(errMsg)
			}
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var ev struct {
				Type            string          `json:"type"`
				Subtype         string          `json:"subtype"`
				RequestID       string          `json:"request_id"`
				Request         json.RawMessage `json:"request"`
				SessionID       string          `json:"session_id"`
				Model           string          `json:"model"`
				IsError         bool            `json:"is_error"`
				Result          string          `json:"result"`
				Message         json.RawMessage `json:"message"`
				Event           json.RawMessage `json:"event"`
				ParentToolUseID string          `json:"parent_tool_use_id"`
			}
			if json.Unmarshal([]byte(line), &ev) != nil {
				continue
			}
			if ev.SessionID != "" {
				c.mu.Lock()
				changed := c.sid != ev.SessionID
				c.sid = ev.SessionID
				c.mu.Unlock()
				if changed && c.opts.CB.OnSessionID != nil {
					c.opts.CB.OnSessionID(ev.SessionID)
				}
			}
			if ev.Model != "" {
				c.mu.Lock()
				c.model = ev.Model
				c.mu.Unlock()
			}
			switch ev.Type {
			case "control_request":
				go c.handleControlRequest(ctx, ev.RequestID, ev.Request)
			case "system":
				if ev.Subtype == "thinking_tokens" && c.opts.CB.OnActivity != nil {
					c.opts.CB.OnActivity("深度思考中")
				}
			case "stream_event":
				// 只流式展示主线程；子代理（parent_tool_use_id 非空）仍按完整消息展示
				if ev.ParentToolUseID == "" {
					ts.handleEvent(ev.Event)
				}
			case "assistant":
				if ev.ParentToolUseID == "" {
					c.handleAssistantMessage(ev.Message, &lastText, ts)
				} else {
					c.handleAssistantMessage(ev.Message, &lastText, nil)
				}
			case "user":
				c.handleToolResults(ev.Message)
			case "result":
				resText := ev.Result
				if resText == "" || (!strings.Contains(resText, "<wf-plan>") && strings.Contains(lastText.String(), "<wf-plan>")) {
					if lastText.Len() > 0 {
						resText = lastText.String()
					}
				}
				c.mu.Lock()
				m := c.model
				sid := c.sid
				c.mu.Unlock()
				res := StreamTurnResult{
					SessionID:   sid,
					Text:        resText,
					ActualModel: m,
					IsError:     ev.IsError || ev.Subtype == "error_during_execution",
				}
				if res.IsError {
					res.Error = resText
				}
				return res, nil
			}
		}
	}
}

func (c *claudeStreamSession) handleAssistantMessage(raw json.RawMessage, lastText *strings.Builder, ts *claudeTextStream) {
	var msg struct {
		Model   string `json:"model"`
		Content []struct {
			Type     string          `json:"type"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			Input    json.RawMessage `json:"input"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return
	}
	if msg.Model != "" {
		c.mu.Lock()
		c.model = msg.Model
		c.mu.Unlock()
	}
	now := time.Now().UnixMilli()
	for _, b := range msg.Content {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
			if lastText.Len() > 0 {
				lastText.WriteString("\n")
			}
			lastText.WriteString(b.Text)
			// 已经通过 stream_event 增量推送过的文本块：只收尾，不再重复追加一条完整消息
			if ts != nil && ts.complete(b.Text) {
				continue
			}
			if c.opts.CB.OnMsg != nil {
				c.opts.CB.OnMsg(WorkflowMsg{
					ID:    "m-" + randHexStr(8),
					Role:  "assistant",
					Agent: agentClaude,
					Text:  b.Text,
					At:    now,
				})
			}
		case "thinking":
			if c.opts.CB.OnActivity != nil {
				c.opts.CB.OnActivity("思考中")
			}
		case "tool_use":
			if c.opts.CB.OnMsg != nil {
				c.opts.CB.OnMsg(WorkflowMsg{
					ID:       "t-" + randHexStr(8),
					Role:     "tool",
					Agent:    agentClaude,
					ToolName: b.Name,
					Text:     oneLine(string(b.Input), 220),
					At:       now,
				})
			}
			if c.opts.CB.OnActivity != nil {
				c.opts.CB.OnActivity(formatToolActivity(b.Name, string(b.Input), c.opts.WorkDir))
			}
			if b.Name == "Agent" || b.Name == "Task" {
				var in struct {
					Description  string `json:"description"`
					SubagentType string `json:"subagent_type"`
				}
				_ = json.Unmarshal(b.Input, &in)
				c.subs[b.ID] = WorkflowSubagent{
					ID:          b.ID,
					Name:        in.SubagentType,
					Description: in.Description,
					Status:      "running",
					StartedAt:   now,
					UpdatedAt:   now,
				}
				c.emitSubagents()
			}
		}
	}
}

// claudeTextStream 把 --include-partial-messages 产生的文本增量实时推到对话里，
// 并与随后到达的完整 assistant 消息去重（实测 claude 先发完整 assistant 再发 content_block_stop）。
type claudeTextStream struct {
	cb        StreamCallbacks
	enabled   bool
	cur       *claudeStreamBlock   // 正在接收增量的文本块
	pending   []*claudeStreamBlock // 已结束但还没等到完整 assistant 消息的文本块（兼容另一种到达顺序）
	lastFlush time.Time
}

type claudeStreamBlock struct {
	id   string // 空表示尚未在对话里创建消息（只收到空白时不创建）
	text strings.Builder
	sent int // 已推送给对话的字节数
}

// claudeDeltaFlushInterval 增量合并推送间隔：避免逐 token 广播与反复拼接长字符串
const claudeDeltaFlushInterval = 250 * time.Millisecond

func newClaudeTextStream(cb StreamCallbacks) *claudeTextStream {
	return &claudeTextStream{cb: cb, enabled: cb.OnMsg != nil && cb.OnDelta != nil && cb.OnMsgDone != nil}
}

func (s *claudeTextStream) handleEvent(raw json.RawMessage) {
	if !s.enabled || len(raw) == 0 {
		return
	}
	var e struct {
		Type         string `json:"type"`
		ContentBlock struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content_block"`
		Delta struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return
	}
	switch e.Type {
	case "message_start":
		// 上一条消息的完整文本必先于下一条 message_start 到达；仍没等到的是上游断流后被丢弃的半截输出，
		// 先收尾，否则重新输出的完整文本会错配到这条残块上
		s.finish()
	case "content_block_start":
		s.closeCur()
		switch e.ContentBlock.Type {
		case "text":
			s.cur = &claudeStreamBlock{}
			s.add(e.ContentBlock.Text)
		case "thinking", "redacted_thinking":
			if s.cb.OnActivity != nil {
				s.cb.OnActivity("思考中")
			}
		}
	case "content_block_delta":
		if e.Delta.Type == "text_delta" && s.cur != nil {
			s.add(e.Delta.Text)
		}
	case "content_block_stop":
		s.closeCur()
	}
}

func (s *claudeTextStream) add(text string) {
	b := s.cur
	if b == nil || text == "" {
		return
	}
	b.text.WriteString(text)
	if b.id == "" {
		if strings.TrimSpace(b.text.String()) == "" {
			return
		}
		b.id = "m-" + randHexStr(8)
		b.sent = b.text.Len()
		s.lastFlush = time.Now()
		s.cb.OnMsg(WorkflowMsg{
			ID:        b.id,
			Role:      "assistant",
			Agent:     agentClaude,
			Text:      b.text.String(),
			Streaming: true,
			At:        time.Now().UnixMilli(),
		})
		if s.cb.OnActivity != nil {
			s.cb.OnActivity("正在输出回复…")
		}
		return
	}
	if time.Since(s.lastFlush) >= claudeDeltaFlushInterval {
		s.flush(b)
	}
}

func (s *claudeTextStream) flush(b *claudeStreamBlock) {
	if b.id == "" || b.sent >= b.text.Len() {
		return
	}
	s.cb.OnDelta(b.id, b.text.String()[b.sent:])
	b.sent = b.text.Len()
	s.lastFlush = time.Now()
}

func (s *claudeTextStream) closeCur() {
	if b := s.cur; b != nil {
		s.cur = nil
		if b.id != "" {
			s.flush(b)
			s.pending = append(s.pending, b)
		}
	}
}

// complete 用完整 assistant 文本收尾对应的流式消息；返回 false 表示该文本块没有被流式推送过，调用方照常追加。
func (s *claudeTextStream) complete(final string) bool {
	if !s.enabled {
		return false
	}
	var b *claudeStreamBlock
	if len(s.pending) > 0 {
		b = s.pending[0]
		s.pending = s.pending[1:]
	} else if s.cur != nil && s.cur.id != "" {
		b = s.cur
		s.cur = nil
	}
	if b == nil {
		return false
	}
	s.flush(b)
	if streamed := b.text.String(); final != streamed {
		if strings.HasPrefix(final, streamed) {
			s.cb.OnDelta(b.id, final[len(streamed):])
		} else {
			log.Printf("workflow claude 流式文本与完整消息不一致（流式 %d 字节 / 完整 %d 字节），以流式内容展示", len(streamed), len(final))
		}
	}
	s.cb.OnMsgDone(b.id)
	return true
}

// finish 收尾所有仍在流式中的消息（回合结束、取消、进程退出，或断流后重新输出），避免界面一直转圈
func (s *claudeTextStream) finish() {
	if !s.enabled {
		return
	}
	s.closeCur()
	for _, b := range s.pending {
		s.flush(b)
		s.cb.OnMsgDone(b.id)
	}
	s.pending = nil
}

func (c *claudeStreamSession) handleToolResults(raw json.RawMessage) {
	var msg struct {
		Content []struct {
			Type      string `json:"type"`
			ToolUseID string `json:"tool_use_id"`
			IsError   bool   `json:"is_error"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return
	}
	changed := false
	for _, b := range msg.Content {
		if b.Type != "tool_result" {
			continue
		}
		if sub, ok := c.subs[b.ToolUseID]; ok {
			sub.Status = "done"
			if b.IsError {
				sub.Status = "error"
			}
			sub.UpdatedAt = time.Now().UnixMilli()
			c.subs[b.ToolUseID] = sub
			changed = true
		}
	}
	if changed {
		c.emitSubagents()
	}
}

func (c *claudeStreamSession) emitSubagents() {
	if c.opts.CB.OnSubagents == nil {
		return
	}
	out := make([]WorkflowSubagent, 0, len(c.subs))
	for _, sub := range c.subs {
		out = append(out, sub)
	}
	slices.SortFunc(out, func(a, b WorkflowSubagent) int {
		if a.StartedAt != b.StartedAt {
			if a.StartedAt < b.StartedAt {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	c.opts.CB.OnSubagents(out)
}

func (c *claudeStreamSession) Interrupt() error {
	if c.cmd != nil && c.cmd.Process != nil {
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGINT)
	}
	return nil
}

func (c *claudeStreamSession) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.done)
	_ = c.stdin.Close()
	c.mu.Unlock()
	terminateStreamProc(c.cmd, c.exited)
	return nil
}

// ============================================================================
// 2. AGY (Antigravity / Gemini Neon) 双向常驻 stream-json
// ============================================================================

// agy 无头运行（-p）时没法弹窗要命令权限：没在 permissions.allow 里的 run_command 会被直接拒掉，
// 而且整轮立刻结束（result 仍是 SUCCESS，response 只有被拒前说的那句开场白、可能为空，另带 denied_actions）。
// PM / 架构师 / 审查员都跑在 plan + --sandbox 下，沙箱在系统层面挡写文件，agy 自己也会拦 find -delete、重定向这类写法，
// 所以这里放一份常用只读命令白名单（按词前缀匹配，复合命令逐段检查）。
// 注意 --settings 里的 permissions 会整个替换用户 settings.json 里那份 allow，正好不把用户给交互会话开的部署类命令带进来。
// 另外 agy 1.6.1 不管白名单怎么写都直接放行 `cd 任意目录`（实测）。白名单本来也管不住读哪个目录（cat 绝对路径就能读别处），
// 它只管「能跑哪些命令」；写入靠沙箱挡。
var agyPlanReadOnlyCommands = []string{
	"ls", "cat", "head", "tail", "wc", "pwd", "tree", "file", "stat", "du", "which", "echo",
	"basename", "dirname", "realpath", "readlink", "sort", "uniq", "cut", "tr", "diff", "cmp",
	"jq", "yq", "nl", "column",
	"grep", "egrep", "fgrep", "rg", "find", "fd",
	// 常见纯只读文档与二进制文本提取工具（--sandbox 在系统层拦截写盘，输出走 stdout）
	"strings", "pdftotext", "pdfinfo", "pdffonts", "textutil", "mdls",
	"zipinfo", "unzip -l", "unzip -p",
	"mutool info", "mutool show", "mutool draw", "docx2txt",
}

var agyPlanReadOnlyGitSubcommands = []string{
	"log", "show", "diff", "status", "ls-files", "ls-tree", "grep",
	"blame", "rev-parse", "describe", "shortlog", "cat-file", "merge-base", "rev-list",
}

// agyPlanBuiltInAllowCommands 返回内置只读白名单的展示列表（供设置页只读展示）。
func agyPlanBuiltInAllowCommands() []string {
	out := make([]string, 0, len(agyPlanReadOnlyCommands)+len(agyPlanReadOnlyGitSubcommands))
	out = append(out, agyPlanReadOnlyCommands...)
	for _, sub := range agyPlanReadOnlyGitSubcommands {
		out = append(out, "git "+sub)
	}
	return out
}

// agyGitCDirs 给 `git -C <dir> <子命令>` 白名单挑目录：`.`、工作目录的真实路径（agy 报给模型的 cwd 就是它），
// 以及调用方传进来的字面绝对路径；每个都要和系统实际进入的目录是同一个（os.SameFile）才放，目录进不去就只放 `.`。
// 真实路径要在真实 cwd 上逐段解析链接：`filepath.Abs` 用的 $PWD 可能经过符号链接，又会先按字面消掉 `..`，
// 碰上「链接/..」会算到别的目录去。
// 路径只允许字母、数字和 `/._-`，别的一律不生成——没核实过 agy 怎么解析带特殊字符的规则，
// 宁可让模型被拒后改用内置工具，也不冒规则被截短放宽的险。
func agyGitCDirs(workDir string) []string {
	dirs := []string{"."}
	if workDir == "" {
		return dirs
	}
	target, err := os.Stat(workDir)
	if err != nil {
		return dirs
	}
	var cands []string
	add := func(p string) {
		if !filepath.IsAbs(p) {
			return
		}
		p = filepath.Clean(p)
		for _, c := range cands {
			if c == p {
				return
			}
		}
		if fi, err := os.Stat(p); err == nil && os.SameFile(fi, target) {
			cands = append(cands, p)
		}
	}
	full := workDir
	if !filepath.IsAbs(full) {
		if wd, err := os.Getwd(); err == nil {
			if rwd, err := filepath.EvalSymlinks(wd); err == nil {
				full = rwd + string(filepath.Separator) + workDir
			}
		}
	}
	if real, err := filepath.EvalSymlinks(full); err == nil {
		add(real)
	}
	if lex, err := filepath.Abs(workDir); err == nil {
		add(lex)
	}
	for _, d := range cands {
		if agyRulePathSafe(d) {
			dirs = append(dirs, d)
		}
	}
	return dirs
}

func agyRulePathSafe(p string) bool {
	if p == "" {
		return false
	}
	for _, r := range p {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || strings.ContainsRune("/._-", r) {
			continue
		}
		return false
	}
	return true
}

var agyShellReservedKeywords = map[string]bool{
	"if": true, "then": true, "elif": true, "else": true, "fi": true,
	"for": true, "do": true, "done": true, "while": true, "until": true,
	"case": true, "esac": true, "in": true, "select": true, "function": true,
	"time": true, "!": true, "{": true, "}": true, "[": true, "[[": true, "]]": true,
}

var agyShellPrefixKeywords = map[string]bool{
	"if": true, "elif": true, "else": true, "then": true, "do": true,
	"while": true, "until": true, "time": true, "!": true, "{": true,
}

var agyShellSkipClauseHeads = map[string]bool{
	"for": true, "select": true, "case": true, "fi": true, "done": true,
	"esac": true, "in": true, "function": true, "}": true,
	"[": true, "[[": true, "]]": true, "test": true,
	"true": true, "false": true, ":": true, "cd": true,
	"break": true, "continue": true, "return": true, "shift": true,
	"export": true, "local": true, "readonly": true, "unset": true,
}

// normalizeAgyAllowRule 校验并规整单条 AGY 白名单命令前缀（仅允许安全词元，禁止括号、shell 元字符与流程关键字）。
func normalizeAgyAllowRule(raw string) (string, error) {
	if strings.ContainsAny(raw, "\r\n\t") {
		return "", fmt.Errorf("命令前缀 %q 不能包含换行或制表符", oneLine(raw, 60))
	}
	toks := strings.Fields(raw)
	if len(toks) == 0 {
		return "", errors.New("命令前缀不能为空")
	}
	if len(toks) > 6 {
		return "", fmt.Errorf("命令前缀 %q 词数过多（最多 6 个词）", oneLine(raw, 60))
	}
	if agyShellReservedKeywords[toks[0]] {
		return "", fmt.Errorf("命令前缀 %q 不能使用 shell 关键字", oneLine(raw, 60))
	}
	for _, tok := range toks {
		if !agyRulePathSafe(tok) {
			return "", fmt.Errorf("命令前缀 %q 包含不支持的字符（仅允许字母、数字、/._- 与空格，不要写括号或 shell 符号）", oneLine(raw, 60))
		}
	}
	rule := strings.Join(toks, " ")
	if len(rule) > 200 {
		return "", fmt.Errorf("命令前缀过长（最多 200 字符）")
	}
	return rule, nil
}

// normalizeAgyAllowRules 校验并去重一组用户配置的 AGY 白名单命令前缀（跳过纯空白项，任一非法项即报错）。
func normalizeAgyAllowRules(raw []string) ([]string, error) {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if strings.TrimSpace(item) == "" {
			continue
		}
		rule, err := normalizeAgyAllowRule(item)
		if err != nil {
			return nil, err
		}
		if !seen[rule] {
			seen[rule] = true
			out = append(out, rule)
		}
	}
	return out, nil
}

// filterValidAgyAllowRules 宽松过滤并去重（从磁盘旧配置或任务快照读取时静默跳过非法项）。
func filterValidAgyAllowRules(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		rule, err := normalizeAgyAllowRule(item)
		if err != nil || seen[rule] {
			continue
		}
		seen[rule] = true
		out = append(out, rule)
	}
	return out
}

// mergeAgyAllowRules 合并多组 AGY 命令前缀并保持首次出现顺序去重。
func mergeAgyAllowRules(groups ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, g := range groups {
		for _, item := range g {
			rule, err := normalizeAgyAllowRule(item)
			if err != nil || seen[rule] {
				continue
			}
			seen[rule] = true
			out = append(out, rule)
		}
	}
	return out
}

// agyPlanAllowPrefixes 生成 plan 模式完整放行前缀集合（不含 command(...) 包装），作为设置生成与未覆盖检测的单一真值源。
func agyPlanAllowPrefixes(workDir string, extraAllow []string) []string {
	dirs := agyGitCDirs(workDir)
	extra := filterValidAgyAllowRules(extraAllow)
	out := make([]string, 0, len(agyPlanReadOnlyCommands)+len(agyPlanReadOnlyGitSubcommands)*(1+len(dirs))+len(extra))
	seen := map[string]bool{}
	add := func(r string) {
		if r == "" || seen[r] {
			return
		}
		seen[r] = true
		out = append(out, r)
	}
	for _, c := range agyPlanReadOnlyCommands {
		add(c)
	}
	for _, sub := range agyPlanReadOnlyGitSubcommands {
		add("git " + sub)
		for _, d := range dirs {
			add("git -C " + d + " " + sub)
		}
	}
	for _, r := range extra {
		add(r)
	}
	return out
}

// agyPlanReadOnlySettings 生成只读白名单。agy 的白名单只认字面前缀、不支持通配符，
// 模型又很爱写 `git -C <仓库绝对路径> log`，所以把工作目录原样拼进 `git -C <dir> <子命令>`；
// 只放这一个目录，不放任意 `git -C`，免得 `git -C 别处 push` 之类也跟着过。
func agyPlanReadOnlySettings(workDir string) string {
	return agyPlanReadOnlySettingsWithExtra(workDir, nil)
}

func agyPlanReadOnlySettingsWithExtra(workDir string, extraAllow []string) string {
	prefixes := agyPlanAllowPrefixes(workDir, extraAllow)
	allow := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		allow = append(allow, "command("+p+")")
	}
	raw, _ := json.Marshal(map[string]any{"permissions": map[string]any{"allow": allow}})
	return string(raw)
}

// agyReadUserPermissions 读取用户 ~/.gemini/antigravity-cli/settings.json 已有 permissions 对象，
// 仅用于非 plan 模式（auto / accept-edits）动态追加审批放行时保留用户原有 allow/deny 等规则。
func agyReadUserPermissions(agyDir string) (map[string]any, []string) {
	if strings.TrimSpace(agyDir) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(filepath.Join(agyDir, "settings.json"))
	if err != nil {
		return nil, nil
	}
	var doc struct {
		Permissions map[string]any `json:"permissions"`
	}
	if json.Unmarshal(data, &doc) != nil || doc.Permissions == nil {
		return nil, nil
	}
	var allow []string
	if rawAllow, ok := doc.Permissions["allow"].([]any); ok {
		for _, v := range rawAllow {
			if s, ok := v.(string); ok && s != "" {
				allow = append(allow, s)
			}
		}
	}
	return doc.Permissions, allow
}

// agyNonPlanSettingsWithExtra 为非 plan 模式按需拼出 --settings；没有额外规则时返回空串（不覆盖用户配置）。
func agyNonPlanSettingsWithExtra(agyDir string, extraAllow []string) string {
	extra := filterValidAgyAllowRules(extraAllow)
	if len(extra) == 0 {
		return ""
	}
	perms, base := agyReadUserPermissions(agyDir)
	if perms == nil {
		perms = map[string]any{}
	}
	seen := make(map[string]bool, len(base)+len(extra))
	allow := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		if entry != "" && !seen[entry] {
			seen[entry] = true
			allow = append(allow, entry)
		}
	}
	for _, r := range extra {
		entry := "command(" + r + ")"
		if !seen[entry] {
			seen[entry] = true
			allow = append(allow, entry)
		}
	}
	perms["allow"] = allow
	raw, _ := json.Marshal(map[string]any{"permissions": perms})
	return string(raw)
}

var agySubcommandCLIs = map[string]bool{
	"go": true, "npm": true, "pnpm": true, "yarn": true, "bun": true,
	"cargo": true, "docker": true, "kubectl": true, "pip": true, "pip3": true,
	"uv": true, "brew": true, "mutool": true, "gh": true, "openssl": true,
	"systemctl": true, "service": true, "apt": true, "apt-get": true,
	"launchctl": true, "plutil": true, "defaults": true,
}

var agyFlagDistinguishedCLIs = map[string]bool{
	"unzip": true, "tar": true,
}

type agyHeredoc struct {
	delim     string
	stripTabs bool
}

// agyParseHeredocDelim 从 `<<` 或 `<<-` 之后的位置读取 heredoc 分隔符，返回分隔符文本、消耗后的结束索引与是否合法。
// 合法的空串分隔符（如 `<<”`、`<<""`）返回 ("", end, true)；缺失分隔符或引号/转义未闭合返回 ("", end, false)。
func agyParseHeredocDelim(cmd string, start int) (delim string, end int, ok bool) {
	i := start
	for i < len(cmd) && (cmd[i] == ' ' || cmd[i] == '\t') {
		i++
	}
	var b strings.Builder
	inSingle := false
	inDouble := false
	hasToken := false
	trailingEscape := false
	for i < len(cmd) {
		c := cmd[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
			} else {
				b.WriteByte(c)
			}
			i++
			continue
		}
		if inDouble {
			if c == '"' {
				inDouble = false
				i++
			} else if c == '\\' {
				if i+1 < len(cmd) {
					b.WriteByte(cmd[i+1])
					i += 2
				} else {
					trailingEscape = true
					i++
				}
			} else {
				b.WriteByte(c)
				i++
			}
			continue
		}
		if c == '\'' {
			inSingle = true
			hasToken = true
			i++
			continue
		}
		if c == '"' {
			inDouble = true
			hasToken = true
			i++
			continue
		}
		if c == '\\' {
			hasToken = true
			if i+1 < len(cmd) {
				b.WriteByte(cmd[i+1])
				i += 2
			} else {
				trailingEscape = true
				i++
			}
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' || c == '|' || c == '&' || c == '<' || c == '>' || c == '#' || c == '(' || c == ')' {
			break
		}
		hasToken = true
		b.WriteByte(c)
		i++
	}
	if !hasToken || inSingle || inDouble || trailingEscape {
		return "", i, false
	}
	return b.String(), i, true
}

// agySplitShellSegments 按未引用的 shell 连接符（&& / || / |& / | / ; / & / 换行）拆分复合命令，
// 保留 2>&1、&> 等重定向在同一段内，正确递归解析 $(...) 命令替换（含双引号内嵌 heredoc）与 # 注释。
// 遇到无法可靠定界的嵌套/未闭合结构或反引号命令替换时保守返回 nil，绝不把脚本正文提取进白名单。
func agySplitShellSegments(cmd string) []string {
	segs, _, ok := agyScanShellSegments(cmd, 0, false, 0)
	if !ok {
		return nil
	}
	return segs
}

func agyScanShellSegments(cmd string, start int, stopAtCloseParen bool, depth int) ([]string, int, bool) {
	if depth > 8 {
		return nil, start, false
	}
	var segs []string
	var cur strings.Builder
	var pending []agyHeredoc
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			segs = append(segs, s)
		}
		cur.Reset()
	}
	consumeHeredocs := func(i int) int {
		for len(pending) > 0 && i+1 < len(cmd) {
			lineStart := i + 1
			nl := strings.IndexByte(cmd[lineStart:], '\n')
			var line string
			if nl < 0 {
				line = cmd[lineStart:]
				i = len(cmd) - 1
			} else {
				line = cmd[lineStart : lineStart+nl]
				i = lineStart + nl
			}
			line = strings.TrimSuffix(line, "\r")
			check := line
			if pending[0].stripTabs {
				check = strings.TrimLeft(check, "\t")
			}
			if check == pending[0].delim {
				pending = pending[1:]
			}
		}
		pending = nil
		return i
	}
	inSingle := false
	inDouble := false
	parenDepth := 0
	for i := start; i < len(cmd); i++ {
		c := cmd[i]
		if inSingle {
			cur.WriteByte(c)
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < len(cmd) {
				cur.WriteByte(c)
				i++
				cur.WriteByte(cmd[i])
				continue
			}
			if c == '"' {
				cur.WriteByte(c)
				inDouble = false
				continue
			}
			if c == '`' {
				// 反引号命令替换含复杂转义与多行 heredoc 歧义，保守放弃提取
				return nil, i, false
			}
			if c == '$' && i+1 < len(cmd) && cmd[i+1] == '(' {
				// 跳过 $(( ... )) 算术展开（用非路径安全占位符 "$()" 防止拼出虚假命令/路径前缀）
				if i+2 < len(cmd) && cmd[i+2] == '(' {
					endArith := strings.Index(cmd[i+3:], "))")
					if endArith < 0 {
						return nil, i, false
					}
					cur.WriteString("$()")
					i = i + 3 + endArith + 1
					continue
				}
				inner, endIdx, ok := agyScanShellSegments(cmd, i+2, true, depth+1)
				if !ok {
					return nil, i, false
				}
				segs = append(segs, inner...)
				cur.WriteString("$()")
				i = endIdx
				continue
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case '\\':
			cur.WriteByte(c)
			if i+1 < len(cmd) {
				i++
				cur.WriteByte(cmd[i])
			}
		case '\'':
			inSingle = true
			cur.WriteByte(c)
		case '"':
			inDouble = true
			cur.WriteByte(c)
		case '`':
			return nil, i, false
		case '$':
			if i+1 < len(cmd) && cmd[i+1] == '(' {
				if i+2 < len(cmd) && cmd[i+2] == '(' {
					endArith := strings.Index(cmd[i+3:], "))")
					if endArith < 0 {
						return nil, i, false
					}
					cur.WriteString("$()")
					i = i + 3 + endArith + 1
					continue
				}
				inner, endIdx, ok := agyScanShellSegments(cmd, i+2, true, depth+1)
				if !ok {
					return nil, i, false
				}
				segs = append(segs, inner...)
				cur.WriteString("$()")
				i = endIdx
				continue
			}
			cur.WriteByte(c)
		case '(':
			parenDepth++
			cur.WriteByte(c)
		case ')':
			if stopAtCloseParen && parenDepth == 0 {
				flush()
				if len(pending) > 0 {
					return nil, i, false
				}
				return segs, i, true
			}
			if parenDepth > 0 {
				parenDepth--
			}
			cur.WriteByte(c)
		case '#':
			// 词首 # 开启 shell 注释，直到行尾（保留 \n 触发 flush 与 heredoc 消费）
			if cur.Len() == 0 || (i > start && (cmd[i-1] == ' ' || cmd[i-1] == '\t' || cmd[i-1] == '\n' || cmd[i-1] == ';' || cmd[i-1] == '|' || cmd[i-1] == '&')) {
				for i+1 < len(cmd) && cmd[i+1] != '\n' {
					i++
				}
				continue
			}
			cur.WriteByte(c)
		case '<':
			if i+1 < len(cmd) && cmd[i+1] == '<' {
				// 区分 <<< here-string 与 << / <<- heredoc
				if i+2 < len(cmd) && cmd[i+2] == '<' {
					cur.WriteString("<<<")
					i += 2
					continue
				}
				stripTabs := false
				delimStart := i + 2
				if delimStart < len(cmd) && cmd[delimStart] == '-' {
					stripTabs = true
					delimStart++
				}
				delim, endIdx, ok := agyParseHeredocDelim(cmd, delimStart)
				if !ok {
					return nil, i, false
				}
				cur.WriteString(cmd[i:endIdx])
				pending = append(pending, agyHeredoc{delim: delim, stripTabs: stripTabs})
				i = endIdx - 1
				continue
			}
			cur.WriteByte(c)
		case ';':
			flush()
		case '\n':
			flush()
			i = consumeHeredocs(i)
		case '|':
			flush()
			if i+1 < len(cmd) && (cmd[i+1] == '|' || cmd[i+1] == '&') {
				i++
			}
		case '&':
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				flush()
				i++
				continue
			}
			// 保留 >& / <& / &> 重定向
			if (i > start && (cmd[i-1] == '>' || cmd[i-1] == '<')) || (i+1 < len(cmd) && cmd[i+1] == '>') {
				cur.WriteByte(c)
				continue
			}
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	if inSingle || inDouble || stopAtCloseParen {
		return nil, len(cmd), false
	}
	flush()
	return segs, len(cmd), true
}

func agyIsRedirOp(tok string) bool {
	switch tok {
	case ">", ">>", "<", "<<", "<<-", "<<<", "&>", "&>>", "1>", "1>>", "2>", "2>>":
		return true
	}
	return false
}

func agyIsAttachedRedir(tok string) bool {
	if len(tok) < 2 {
		return false
	}
	i := 0
	for i < len(tok) && tok[i] >= '0' && tok[i] <= '9' {
		i++
	}
	if i >= len(tok) {
		return false
	}
	if tok[i] == '>' || tok[i] == '<' {
		return true
	}
	return tok[i] == '&' && i+1 < len(tok) && tok[i+1] == '>'
}

// agyTokenizeSegment 解析单段命令的词元（跳过重定向及其目标文件名，去除外层引号）。
func agyTokenizeSegment(seg string) []string {
	var raw []string
	var cur strings.Builder
	hasTok := false
	flush := func() {
		if hasTok {
			raw = append(raw, cur.String())
			cur.Reset()
			hasTok = false
		}
	}
	inSingle := false
	inDouble := false
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		if inDouble {
			if c == '"' {
				inDouble = false
			} else if c == '\\' && i+1 < len(seg) {
				i++
				cur.WriteByte(seg[i])
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		switch c {
		case ' ', '\t', '\r':
			flush()
		case '\'':
			inSingle = true
			hasTok = true
		case '"':
			inDouble = true
			hasTok = true
		case '\\':
			hasTok = true
			if i+1 < len(seg) {
				i++
				cur.WriteByte(seg[i])
			}
		default:
			hasTok = true
			cur.WriteByte(c)
		}
	}
	flush()

	out := make([]string, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		t := raw[i]
		if agyIsRedirOp(t) {
			i++ // 跳过重定向目标文件名
			continue
		}
		if agyIsAttachedRedir(t) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func agyIsEnvAssign(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		if i == 0 {
			if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_') {
				return false
			}
		} else if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func agyStripLeadingEnv(toks []string) []string {
	i := 0
	for i < len(toks) && agyIsEnvAssign(toks[i]) {
		i++
	}
	toks = toks[i:]
	// 若使用 `env [flags] [K=V ...] <cmd>`，跳到真实命令（绝不放行裸 env）
	if len(toks) > 0 && toks[0] == "env" {
		j := 1
		for j < len(toks) {
			if strings.HasPrefix(toks[j], "-") {
				if (toks[j] == "-u" || toks[j] == "-C" || toks[j] == "-S") && j+1 < len(toks) {
					j += 2
				} else {
					j++
				}
				continue
			}
			if agyIsEnvAssign(toks[j]) {
				j++
				continue
			}
			break
		}
		if j < len(toks) {
			return toks[j:]
		}
		return nil
	}
	return toks
}

func agyAllowPrefixesCover(allowPrefixes []string, segToks []string) bool {
	if len(segToks) == 0 {
		return true
	}
	for _, p := range allowPrefixes {
		ptoks := strings.Fields(p)
		if len(ptoks) == 0 || len(segToks) < len(ptoks) {
			continue
		}
		match := true
		for i := range ptoks {
			if segToks[i] != ptoks[i] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// agyPrepareSegmentTokens 剥离段首的 shell 流程控制前缀（if/then/do/while/time/! 等）与环境变量赋值，
// 对纯控制子句与 shell 内建（for/done/fi/[ / test 等）返回 nil，避免污染白名单或漏提真实命令。
func agyPrepareSegmentTokens(seg string) []string {
	toks := agyTokenizeSegment(seg)
	for len(toks) > 0 {
		if agyShellPrefixKeywords[toks[0]] {
			toks = toks[1:]
			continue
		}
		stripped := agyStripLeadingEnv(toks)
		if len(stripped) != len(toks) {
			toks = stripped
			continue
		}
		break
	}
	if len(toks) == 0 || agyShellSkipClauseHeads[toks[0]] || agyShellReservedKeywords[toks[0]] {
		return nil
	}
	return toks
}

// agyRuleForSegment 从单段命令词元提取最小且足够精准的放行前缀（例如 python3、git branch、go list）。
// 对子命令工具（npm/kubectl/docker 等）与 flag 区分工具（unzip/tar），无法确定精确子命令/选项时绝不回退裸命令。
func agyRuleForSegment(segToks []string) string {
	if len(segToks) == 0 {
		return ""
	}
	cmd := segToks[0]
	if cmd == "cd" || agyShellReservedKeywords[cmd] || agyShellSkipClauseHeads[cmd] || !agyRulePathSafe(cmd) {
		return ""
	}
	base := filepath.Base(cmd)
	if base == "git" {
		if len(segToks) >= 4 && segToks[1] == "-C" && agyRulePathSafe(segToks[2]) && !strings.HasPrefix(segToks[3], "-") && agyRulePathSafe(segToks[3]) {
			return cmd + " -C " + segToks[2] + " " + segToks[3]
		}
		if len(segToks) >= 2 && !strings.HasPrefix(segToks[1], "-") && agyRulePathSafe(segToks[1]) {
			return cmd + " " + segToks[1]
		}
		return ""
	}
	if agySubcommandCLIs[base] {
		if len(segToks) >= 2 && !strings.HasPrefix(segToks[1], "-") && agyRulePathSafe(segToks[1]) {
			return cmd + " " + segToks[1]
		}
		return ""
	}
	if agyFlagDistinguishedCLIs[base] {
		if len(segToks) >= 2 && strings.HasPrefix(segToks[1], "-") && agyRulePathSafe(segToks[1]) {
			return cmd + " " + segToks[1]
		}
		return ""
	}
	return cmd
}

// agyUncoveredAllowRules 从被拒命令列表中提取「尚未被当前白名单覆盖」的安全命令前缀。
// 若所有子段都在白名单内（说明被拒是因为重定向 / 沙箱 / find -delete 等结构性限制），返回空切片以免无限重复弹窗。
func agyUncoveredAllowRules(deniedCmds []string, allowPrefixes []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, cmd := range deniedCmds {
		for _, seg := range agySplitShellSegments(cmd) {
			toks := agyPrepareSegmentTokens(seg)
			if len(toks) == 0 {
				continue
			}
			if agyAllowPrefixesCover(allowPrefixes, toks) {
				continue
			}
			rule := agyRuleForSegment(toks)
			norm, err := normalizeAgyAllowRule(rule)
			if err != nil || norm == "" || seen[norm] {
				continue
			}
			if agyAllowPrefixesCover(allowPrefixes, strings.Fields(norm)) {
				continue
			}
			seen[norm] = true
			out = append(out, norm)
		}
	}
	return out
}

// agyDeniedToolTarget 从 state=ERROR 的工具步骤里认出「权限检查没过」那种，返回被拒的命令（别的工具就返回工具名）。
func agyDeniedToolTarget(toolName string, info json.RawMessage) (string, bool) {
	var ti struct {
		Parameters map[string]any `json:"parameters"`
		Error      *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(info, &ti) != nil || ti.Error == nil {
		return "", false
	}
	msg := strings.ToLower(ti.Error.Message)
	if !strings.Contains(msg, "permission check failed") && !strings.Contains(msg, "denied permission") {
		return "", false
	}
	if cl, ok := ti.Parameters["CommandLine"].(string); ok && strings.TrimSpace(cl) != "" {
		return strings.TrimSpace(cl), true
	}
	return toolName, true
}

// agyMaxDeniedContinues 一轮里因命令被自动拒绝而替模型续跑的最多次数
const agyMaxDeniedContinues = 3

// agyAttempt 记一次实际请求（原消息或一次续跑）里和「是不是被权限检查掐断」有关的信号。
//
// 实测 agy 1.6.1：
//   - 命令被拒时整轮立刻收掉，被拒的工具步骤以 ERROR 收尾，之后不再有正文；
//     result.response 是被拒前说的那句开场白（没说就是空），所以不能拿 response 空不空判断。
//   - denied_actions 是整个会话累计的，拒过一次之后每轮都带着，哪怕这一轮正常答完了。
//
// 所以看「收尾形态」：被拒的一轮停在出错的命令上；正常的一轮最后是正文。
// 实测 text_delta 只出现在 agent_response 步骤上，只有它算模型的正文；命令非零退出是 DONE 不是 ERROR。
type agyAttempt struct {
	denied     []string       // 本次被权限检查拒掉的命令
	stepTools  map[int]string // step_index → 工具名（ERROR 事件没带 tool_name 时用 ACTIVE 时记下的）
	errSteps   map[int]bool   // 已处理过的出错步骤（按 step_index 去重，重复下发的 ERROR 不再改状态）
	deniedTail bool           // 认得出的被拒之后模型还没再说过话
	cmdErrTail bool           // run_command 出错（文案认不出是不是被拒）之后模型还没再说过话，期间也没有认得出的被拒
	lastErrCmd string         // 那次出错的命令，续跑提示里列出来
	text       strings.Builder
}

func newAgyAttempt() *agyAttempt {
	return &agyAttempt{stepTools: map[int]string{}, errSteps: map[int]bool{}}
}

func (s *agyAttempt) onText(stepType, delta string) {
	if stepType != "" && stepType != "agent_response" {
		return
	}
	s.text.WriteString(delta)
	if strings.TrimSpace(delta) != "" {
		s.deniedTail = false
		s.cmdErrTail = false
	}
}

// onToolStep 处理每个工具步骤事件（不管带没带 tool_name），出错的交给 onToolError。
func (s *agyAttempt) onToolStep(stepIndex int, state, toolName string, info json.RawMessage) {
	if toolName == "" {
		toolName = s.stepTools[stepIndex]
	}
	if toolName == "" {
		var ti struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(info, &ti) == nil {
			toolName = ti.Name
		}
	}
	if toolName != "" {
		s.stepTools[stepIndex] = toolName
	}
	if state == "ERROR" {
		s.onToolError(stepIndex, toolName, info)
	}
}

func (s *agyAttempt) onToolError(stepIndex int, toolName string, info json.RawMessage) {
	if s.errSteps[stepIndex] {
		return
	}
	s.errSteps[stepIndex] = true
	if d, ok := agyDeniedToolTarget(toolName, info); ok {
		s.denied = append(s.denied, d)
		s.deniedTail = true
		s.cmdErrTail = false // 之前认不出的那次出错不再列成「被拒」，免得模型连本来能用的命令也不敢用
		return
	}
	// 只有命令出错可能是认不出文案的被拒；read_file 找不到文件这类普通出错不算
	if toolName == "run_command" {
		s.cmdErrTail = true
		s.lastErrCmd = agyCommandLine(info)
	}
}

// wasDenied 判断这次请求是不是被权限检查掐断了。
// 认得出的被拒：之后模型没再说话就算（说了就是它自己绕过去了）。
// 否则只要这次有过被拒迹象（认得出的被拒或带 denied_actions）：停在出错的命令上，
// 或者有工具出过错、整次又什么都没产出，才算——只调了成功的工具、没说话的不算命令被拒。
func (s *agyAttempt) wasDenied(deniedActions int, response string) bool {
	if s.deniedTail {
		return true
	}
	if len(s.denied) == 0 && deniedActions == 0 {
		return false
	}
	if s.cmdErrTail {
		return true
	}
	return len(s.errSteps) > 0 && strings.TrimSpace(response) == "" && strings.TrimSpace(s.text.String()) == ""
}

// deniedList 是续跑提示和界面里要列出的被拒命令：认得出的那些，再加上停在出错命令上时的那条。
func (s *agyAttempt) deniedList() []string {
	out := append([]string(nil), s.denied...)
	if s.cmdErrTail && s.lastErrCmd != "" {
		for _, d := range out {
			if d == s.lastErrCmd {
				return out
			}
		}
		out = append(out, s.lastErrCmd)
	}
	return out
}

// finalText 是这次请求要交给上层的回复：优先 result.response，空的话用本次流出来的正文（不含之前被拒那几次的）。
func (s *agyAttempt) finalText(response string) string {
	if strings.TrimSpace(response) != "" {
		return response
	}
	return s.text.String()
}

// exitText 是进程中途退出时交给上层的文本。sendTurnManaged 靠 Text 空不空区分「--resume 一启动就退」和「跑到一半断了」，
// 续跑换了新缓冲后这次还没说过话的话要退回之前最近一次非空的回复，免得被当成秒退、在新会话里把原请求重跑一遍。
func (s *agyAttempt) exitText(prevResp string) string {
	if strings.TrimSpace(s.text.String()) != "" {
		return s.text.String()
	}
	return prevResp
}

func agyCommandLine(info json.RawMessage) string {
	var ti struct {
		Parameters map[string]any `json:"parameters"`
	}
	if json.Unmarshal(info, &ti) != nil {
		return ""
	}
	cl, _ := ti.Parameters["CommandLine"].(string)
	return strings.TrimSpace(cl)
}

// agyMaxApprovalRestarts 单轮中用户交互式放行后重启 --resume 的安全上限，防止极端异常死循环。
const agyMaxApprovalRestarts = 8

func agyDeniedContinuePrompt(denied []string, planMode bool) string {
	var b strings.Builder
	b.WriteString("[系统提示] 刚才的命令被自动拒绝了：当前是无头运行，没法弹窗向用户申请命令权限，这一步没有执行。")
	if len(denied) > 0 {
		b.WriteString("被拒的命令：\n")
		for _, d := range denied {
			b.WriteString("- `" + oneLine(d, 300) + "`\n")
		}
	}
	b.WriteString("不要重试这些命令，也不要换个写法绕过。请改用内置工具（view_file、list_dir、grep_search、find_by_name）继续完成刚才的任务。")
	if planMode {
		b.WriteString("单条只读命令（ls、cat、head、grep、rg、find、pdftotext、strings、git log / show / diff / status 等）可以直接用，别用管道或 && 串上不在这个范围里的命令。")
		b.WriteString("命令本来就在当前工作目录执行，git 直接写 `git log ...` 就行，不用加 `-C`。")
	}
	b.WriteString("如果确实非跑某条命令不可，就在回复里说明需要哪条命令、为什么，然后结束本轮。")
	return b.String()
}

func agyApprovedContinuePrompt(rules, denied []string, planMode bool) string {
	var b strings.Builder
	b.WriteString("[系统提示] 用户已批准放行命令前缀：")
	b.WriteString(strings.Join(rules, "、"))
	b.WriteString("。当前会话已使用更新后的命令白名单恢复，请直接以已放行的命令前缀重新执行刚才需要的操作并继续完成任务。")
	if len(denied) > 0 {
		b.WriteString("\n刚才被拦下的命令：\n")
		for _, d := range denied {
			b.WriteString("- `" + oneLine(d, 300) + "`\n")
		}
	}
	if planMode {
		b.WriteString("\n注意：当前仍处于只读 plan 沙箱模式，不能写文件或使用输出重定向（如 `> file`）；如需提取或查看内容，请直接输出到标准输出（stdout）。")
	}
	return b.String()
}

func agyUserDeniedContinuePrompt(denied []string, note string, planMode bool) string {
	var b strings.Builder
	b.WriteString("[系统提示] 用户拒绝了刚才的命令执行申请，该命令没有执行。")
	if strings.TrimSpace(note) != "" {
		b.WriteString("用户说明：" + oneLine(note, 300) + "。")
	}
	if len(denied) > 0 {
		b.WriteString("\n被拒绝的命令：\n")
		for _, d := range denied {
			b.WriteString("- `" + oneLine(d, 300) + "`\n")
		}
	}
	b.WriteString("请不要再重试这些命令，改用内置只读工具或白名单内命令继续完成任务；如果确实无法继续，请简洁说明受阻原因后结束本轮。")
	if planMode {
		b.WriteString("（当前为只读 plan 沙箱模式。）")
	}
	return b.String()
}

// agyAllowChecker 供 workflowHub.getOrStartSession 判断空闲中的 AGY 会话是否与最新白名单一致。
type agyAllowChecker interface {
	ExtraAllowMatches(desired []string) bool
}

type agyProc struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	lines    chan string
	readErr  chan error
	stop     chan struct{}
	stopOnce sync.Once
	exited   chan struct{}
	stderr   *limitedBuffer
}

func (p *agyProc) close() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		close(p.stop)
		_ = p.stdin.Close()
	})
	terminateStreamProc(p.cmd, p.exited)
}

type agyStreamSession struct {
	bin        string
	done       chan struct{}
	mu         sync.Mutex // 保护生命周期状态（closed / sid / proc / extraAllow），绝不包裹阻塞 IO
	writeMu    sync.Mutex // 串行化 stdin 写入，Close() 无需等待 writeMu
	turnSem    chan struct{}
	proc       *agyProc
	sid        string
	closed     bool
	extraAllow []string
	opts       StreamStartOpts
	subs       map[string]WorkflowSubagent
}

func spawnAgyProc(bin string, opts StreamStartOpts, resumeID string, extraAllow []string) (*agyProc, error) {
	args := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
	}
	if opts.Endpoint.Model != "" && opts.Endpoint.Model != "default" {
		args = append(args, "--model", opts.Endpoint.Model)
	}
	if opts.Endpoint.Effort != "" {
		args = append(args, "--effort", opts.Endpoint.Effort)
	}
	if resumeID != "" {
		args = append(args, "--resume", resumeID)
	}
	switch opts.Endpoint.PermissionMode {
	case "bypassPermissions":
		args = append(args, "--dangerously-skip-permissions")
	case "plan":
		args = append(args, "--mode", "plan", "--sandbox", "--settings", agyPlanReadOnlySettingsWithExtra(opts.WorkDir, extraAllow))
	case "accept-edits", "acceptEdits":
		args = append(args, "--mode", "accept-edits")
		if settings := agyNonPlanSettingsWithExtra(opts.AgyDir, extraAllow); settings != "" {
			args = append(args, "--settings", settings)
		}
	case "", "auto":
		args = append(args, "--mode", "auto")
		if settings := agyNonPlanSettingsWithExtra(opts.AgyDir, extraAllow); settings != "" {
			args = append(args, "--settings", settings)
		}
	default:
		return nil, fmt.Errorf("AGY 原生结构化流不支持权限模式 %q（仅支持 plan / accept-edits / auto / bypassPermissions）", opts.Endpoint.PermissionMode)
	}
	// 关键：agy 的 -p 需要紧跟空串参数，否则会把下一个 flag 当作 prompt
	args = append(args, "-p", "")

	cmd := exec.Command(bin, args...)
	cmd.Dir = opts.WorkDir
	cmd.Env = cleanChildEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	proc := &agyProc{
		cmd:     cmd,
		stdin:   stdin,
		lines:   make(chan string, 256),
		readErr: make(chan error, 1),
		stop:    make(chan struct{}),
		exited:  make(chan struct{}),
		stderr:  newLimitedBuffer(256 << 10),
	}
	cmd.Stderr = proc.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 agy 失败: %w", err)
	}
	go func() {
		defer close(proc.exited)
		defer close(proc.lines)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 8<<20)
		for sc.Scan() {
			line := sc.Text()
			select {
			case proc.lines <- line:
			case <-proc.stop:
				goto finish
			}
		}
		if sc.Err() != nil && cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	finish:
		_, _ = io.Copy(io.Discard, stdout)
		waitErr := cmd.Wait()
		if err := sc.Err(); err != nil {
			proc.readErr <- err
		} else {
			proc.readErr <- waitErr
		}
	}()
	return proc, nil
}

func startAgyStreamSession(ctx context.Context, bin string, opts StreamStartOpts) (*agyStreamSession, error) {
	extra := filterValidAgyAllowRules(opts.AgyExtraAllow)
	if opts.Endpoint.PermissionMode == "plan" && opts.AgyRefreshExtraAllow != nil {
		extra = filterValidAgyAllowRules(opts.AgyRefreshExtraAllow())
	}
	proc, err := spawnAgyProc(bin, opts, opts.ResumeID, extra)
	if err != nil {
		return nil, err
	}
	return &agyStreamSession{
		bin:        bin,
		done:       make(chan struct{}),
		turnSem:    make(chan struct{}, 1),
		proc:       proc,
		sid:        opts.ResumeID,
		extraAllow: extra,
		opts:       opts,
		subs:       map[string]WorkflowSubagent{},
	}, nil
}

func (a *agyStreamSession) SessionID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sid
}

func (a *agyStreamSession) WorkDir() string { return a.opts.WorkDir }

func (a *agyStreamSession) currentProc() *agyProc {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	return a.proc
}

func (a *agyStreamSession) currentAllowPrefixes() []string {
	a.mu.Lock()
	extra := append([]string(nil), a.extraAllow...)
	a.mu.Unlock()
	if a.opts.Endpoint.PermissionMode == "plan" {
		return agyPlanAllowPrefixes(a.opts.WorkDir, extra)
	}
	// 非 plan 模式：提取 user settings.json 中 command(...) 规则 + 本会话额外放行规则
	var out []string
	seen := map[string]bool{}
	add := func(r string) {
		if r == "" || seen[r] {
			return
		}
		seen[r] = true
		out = append(out, r)
	}
	_, userAllow := agyReadUserPermissions(a.opts.AgyDir)
	for _, entry := range userAllow {
		if strings.HasPrefix(entry, "command(") && strings.HasSuffix(entry, ")") {
			inner := strings.TrimSpace(entry[len("command(") : len(entry)-1])
			if norm, err := normalizeAgyAllowRule(inner); err == nil {
				add(norm)
			}
		}
	}
	for _, r := range extra {
		add(r)
	}
	return out
}

func (a *agyStreamSession) ExtraAllowMatches(desired []string) bool {
	want := filterValidAgyAllowRules(desired)
	a.mu.Lock()
	have := append([]string(nil), a.extraAllow...)
	a.mu.Unlock()
	if len(want) != len(have) {
		return false
	}
	set := make(map[string]bool, len(have))
	for _, r := range have {
		set[r] = true
	}
	for _, r := range want {
		if !set[r] {
			return false
		}
	}
	return true
}

// restartProc 关闭当前子进程并以 --resume <resumeID> + 最新白名单拉起新子进程，全程避免与 Close() 竞态或遗留孤儿进程。
func (a *agyStreamSession) restartProc(ctx context.Context, resumeID string) (*agyProc, error) {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil, errors.New("agy 流式会话已关闭")
	}
	old := a.proc
	a.mu.Unlock()

	if old != nil {
		old.close()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// 在旧进程完全退出之后、spawnAgyProc 之前最后时刻重新读取权威白名单，消除旧进程退出窗口内的撤销竞态
	var extra []string
	if a.opts.Endpoint.PermissionMode == "plan" && a.opts.AgyRefreshExtraAllow != nil {
		extra = filterValidAgyAllowRules(a.opts.AgyRefreshExtraAllow())
		a.mu.Lock()
		if a.closed {
			a.mu.Unlock()
			return nil, errors.New("agy 流式会话已关闭")
		}
		a.extraAllow = append([]string(nil), extra...)
		a.mu.Unlock()
	} else {
		a.mu.Lock()
		if a.closed {
			a.mu.Unlock()
			return nil, errors.New("agy 流式会话已关闭")
		}
		extra = append([]string(nil), a.extraAllow...)
		a.mu.Unlock()
	}

	next, err := spawnAgyProc(a.bin, a.opts, resumeID, extra)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		next.close()
		return nil, errors.New("agy 流式会话已关闭")
	}
	a.proc = next
	a.mu.Unlock()
	return next, nil
}

func (a *agyStreamSession) Alive() bool {
	a.mu.Lock()
	closed := a.closed
	proc := a.proc
	a.mu.Unlock()
	if closed || proc == nil {
		return false
	}
	select {
	case <-proc.exited:
		return false
	default:
		return true
	}
}

func (a *agyStreamSession) writeLine(ctx context.Context, proc *agyProc, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if proc == nil {
		return errors.New("agy 流式会话已关闭")
	}
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	if closed {
		return errors.New("agy 流式会话已关闭")
	}
	payload := append(raw, '\n')
	errCh := make(chan error, 1)
	go func() {
		a.writeMu.Lock()
		defer a.writeMu.Unlock()
		a.mu.Lock()
		isClosed := a.closed
		a.mu.Unlock()
		if isClosed {
			errCh <- errors.New("agy 流式会话已关闭")
			return
		}
		_, werr := proc.stdin.Write(payload)
		errCh <- werr
	}()
	select {
	case werr := <-errCh:
		return werr
	case <-ctx.Done():
		_ = a.Close()
		return ctx.Err()
	case <-a.done:
		return errors.New("agy 流式会话已关闭")
	case <-proc.stop:
		return errors.New("agy 子进程已切换")
	}
}

func (a *agyStreamSession) SendTurn(ctx context.Context, text string) (StreamTurnResult, error) {
	if err := acquireTurnSem(ctx, a.turnSem, a.done); err != nil {
		return StreamTurnResult{SessionID: a.SessionID(), IsError: true, Error: err.Error()}, err
	}
	defer func() { <-a.turnSem }()

	proc := a.currentProc()
	if proc == nil {
		err := errors.New("agy 流式会话已关闭")
		return StreamTurnResult{SessionID: a.SessionID(), IsError: true, Error: err.Error()}, err
	}

	payload := map[string]any{
		"event": "user",
		"message": map[string]any{
			"role":    "user",
			"content": text,
		},
	}
	if err := a.writeLine(ctx, proc, payload); err != nil {
		return StreamTurnResult{SessionID: a.SessionID(), IsError: true, Error: err.Error()}, fmt.Errorf("写入 agy stdin 失败: %w", err)
	}

	var curMsgID string
	finishMsg := func() {
		if curMsgID != "" && a.opts.CB.OnMsgDone != nil {
			a.opts.CB.OnMsgDone(curMsgID)
		}
		curMsgID = ""
	}
	defer finishMsg()
	// 当前这次实际请求（原消息或某次续跑）的正文与被拒信号；每次续跑换一个新的
	att := newAgyAttempt()
	lastResp := "" // 之前被拒的那几次里最近一次非空的回复，进程中途退出 / 写不进 stdin 时兜底用，见 exitText
	continues := 0
	approvalRestarts := 0

	for {
		select {
		case <-ctx.Done():
			_ = a.Close()
			return StreamTurnResult{SessionID: a.SessionID(), IsError: true, Error: ctx.Err().Error()}, ctx.Err()
		case line, ok := <-proc.lines:
			if !ok {
				var rerr error
				select {
				case rerr = <-proc.readErr:
				default:
				}
				errMsg := strings.TrimSpace(proc.stderr.String())
				if rerr != nil && errMsg == "" {
					errMsg = rerr.Error()
				}
				if errMsg == "" {
					errMsg = "agy 进程提前退出"
				}
				return StreamTurnResult{SessionID: a.SessionID(), Text: att.exitText(lastResp), IsError: true, Error: errMsg}, errors.New(errMsg)
			}
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var ev struct {
				Event          string `json:"event"`
				ConversationID string `json:"conversation_id"`
				StepUpdate     *struct {
					ConversationID string          `json:"conversation_id"`
					StepIndex      int             `json:"step_index"`
					State          string          `json:"state"`
					StepType       string          `json:"step_type"`
					ToolName       string          `json:"tool_name"`
					TextDelta      string          `json:"text_delta"`
					ToolInfo       json.RawMessage `json:"tool_info"`
				} `json:"step_update"`
				Result *struct {
					ConversationID string `json:"conversation_id"`
					Status         string `json:"status"`
					Response       string `json:"response"`
					Error          string `json:"error"`
					DeniedActions  []struct {
						Action      string `json:"action"`
						DisplayName string `json:"display_name"`
					} `json:"denied_actions"`
				} `json:"result"`
			}
			if json.Unmarshal([]byte(line), &ev) != nil {
				continue
			}
			cid := ev.ConversationID
			if cid == "" && ev.StepUpdate != nil {
				cid = ev.StepUpdate.ConversationID
			}
			if cid == "" && ev.Result != nil {
				cid = ev.Result.ConversationID
			}
			if cid != "" {
				a.mu.Lock()
				changed := a.sid != cid
				a.sid = cid
				a.mu.Unlock()
				if changed && a.opts.CB.OnSessionID != nil {
					a.opts.CB.OnSessionID(cid)
				}
			}
			switch ev.Event {
			case "step_update":
				if ev.StepUpdate == nil {
					continue
				}
				su := ev.StepUpdate
				if su.TextDelta != "" {
					if curMsgID == "" {
						if a.opts.CB.OnActivity != nil {
							a.opts.CB.OnActivity("正在生成回复…")
						}
						curMsgID = "m-" + randHexStr(8)
						if a.opts.CB.OnMsg != nil {
							a.opts.CB.OnMsg(WorkflowMsg{
								ID:        curMsgID,
								Role:      "assistant",
								Agent:     agentAgy,
								Text:      su.TextDelta,
								Streaming: true,
								At:        time.Now().UnixMilli(),
							})
						}
					} else if a.opts.CB.OnDelta != nil {
						a.opts.CB.OnDelta(curMsgID, su.TextDelta)
					}
					att.onText(su.StepType, su.TextDelta)
				}
				if su.StepType == "agent_response" && su.State == "DONE" {
					finishMsg()
				}
				if su.StepType == "tool" {
					// 被拒判定不依赖 tool_name：ERROR 事件没带的话用同一步骤 ACTIVE 时的或 tool_info 里的
					att.onToolStep(su.StepIndex, su.State, su.ToolName, su.ToolInfo)
				}
				if su.StepType == "tool" && su.ToolName != "" {
					finishMsg()
					if su.State == "ACTIVE" && a.opts.CB.OnMsg != nil {
						a.opts.CB.OnMsg(WorkflowMsg{
							ID:       "t-" + randHexStr(8),
							Role:     "tool",
							Agent:    agentAgy,
							ToolName: su.ToolName,
							Text:     oneLine(string(su.ToolInfo), 220),
							At:       time.Now().UnixMilli(),
						})
					}
					if a.opts.CB.OnActivity != nil {
						if su.State == "DONE" || su.State == "ERROR" {
							a.opts.CB.OnActivity("正在思考与分析…")
						} else {
							a.opts.CB.OnActivity(formatToolActivity(su.ToolName, string(su.ToolInfo), a.opts.WorkDir))
						}
					}
					if su.ToolName == "invoke_subagent" {
						subID := fmt.Sprintf("agy-step-%d", su.StepIndex)
						st := "running"
						if su.State == "DONE" {
							st = "done"
						} else if su.State == "ERROR" {
							st = "error"
						}
						prev := a.subs[subID]
						subName := prev.Name
						if subName == "" {
							subName = "subagent"
						}
						subDesc := prev.Description
						var agyIn struct {
							Parameters struct {
								Role   string `json:"Role"`
								Prompt string `json:"Prompt"`
							} `json:"parameters"`
						}
						if json.Unmarshal(su.ToolInfo, &agyIn) == nil {
							if strings.TrimSpace(agyIn.Parameters.Role) != "" {
								subName = strings.TrimSpace(agyIn.Parameters.Role)
							}
							if strings.TrimSpace(agyIn.Parameters.Prompt) != "" {
								subDesc = oneLine(agyIn.Parameters.Prompt, 100)
							}
						}
						if subDesc == "" {
							subDesc = oneLine(string(su.ToolInfo), 100)
						}
						started := prev.StartedAt
						if started == 0 {
							started = time.Now().UnixMilli()
						}
						a.subs[subID] = WorkflowSubagent{
							ID:          subID,
							Name:        subName,
							Description: subDesc,
							Status:      st,
							Step:        subDesc,
							StartedAt:   started,
							UpdatedAt:   time.Now().UnixMilli(),
						}
						if a.opts.CB.OnSubagents != nil {
							list := make([]WorkflowSubagent, 0, len(a.subs))
							for _, v := range a.subs {
								list = append(list, v)
							}
							slices.SortFunc(list, func(x, y WorkflowSubagent) int {
								if x.StartedAt != y.StartedAt {
									if x.StartedAt < y.StartedAt {
										return -1
									}
									return 1
								}
								return strings.Compare(x.ID, y.ID)
							})
							a.opts.CB.OnSubagents(list)
						}
					}
				}
			case "result":
				if ev.Result == nil {
					continue
				}
				finishMsg()
				resp := att.finalText(ev.Result.Response)
				stUpper := strings.ToUpper(strings.TrimSpace(ev.Result.Status))
				isErr := stUpper == "ERROR" || stUpper == "CANCELED" || stUpper == "CANCELLED" || stUpper == "INTERRUPTED" || ev.Result.Error != ""
				errText := ev.Result.Error
				if isErr && errText == "" {
					errText = "agy turn status: " + ev.Result.Status
				}
				// 无头模式下命令被自动拒绝时 agy 会直接收掉整轮（仍报 SUCCESS），模型根本没机会接着干。
				// 若挂载了交互式审批回调且提取出未覆盖的安全命令前缀，则暂停弹窗让用户选「临时放行 / 永久放行 / 拒绝」：
				//   - 放行：把命令前缀加入白名单，优雅重启子进程 --resume <sid> 并让模型接着跑；
				//   - 拒绝：不重启子进程，通知模型改用其他只读方式继续。
				// 若未挂载回调或命令前缀已在白名单内（例如重定向/沙箱拦截），则沿用自动续跑提示让模型换只读工具。
				if !isErr && att.wasDenied(len(ev.Result.DeniedActions), ev.Result.Response) {
					denied := att.deniedList()
					what := strings.Join(denied, "；")
					if what == "" {
						for _, d := range ev.Result.DeniedActions {
							what += d.DisplayName + "(" + d.Action + ") "
						}
						what = strings.TrimSpace(what)
					}
					planMode := a.opts.Endpoint.PermissionMode == "plan"
					uncovered := agyUncoveredAllowRules(denied, a.currentAllowPrefixes())
					canAsk := a.opts.CB.OnPermission != nil &&
						a.opts.Endpoint.PermissionMode != "bypassPermissions" &&
						len(uncovered) > 0 &&
						a.SessionID() != "" &&
						approvalRestarts < agyMaxApprovalRestarts

					if canAsk {
						if a.opts.CB.OnActivity != nil {
							a.opts.CB.OnActivity("等待权限审批: " + strings.Join(uncovered, ", "))
						}
						detailRaw, _ := json.Marshal(map[string]any{
							"commands":   denied,
							"allowRules": uncovered,
							"mode":       a.opts.Endpoint.PermissionMode,
						})
						perm := WorkflowPermissionReq{
							ID:           "perm-" + randHexStr(8),
							TaskID:       a.opts.TaskID,
							UnitID:       a.opts.UnitID,
							RunID:        a.opts.RunID,
							Role:         a.opts.Role,
							Agent:        agentAgy,
							Tool:         "run_command",
							Summary:      oneLine(what, 300),
							Detail:       detailRaw,
							AllowRules:   append([]string(nil), uncovered...),
							CanPermanent: planMode,
							CreatedAt:    time.Now().UnixMilli(),
						}
						type permAnswer struct {
							allow     bool
							permanent bool
							note      string
						}
						ansCh := make(chan permAnswer, 1)
						a.opts.CB.OnPermission(perm, func(allow bool, permanent bool, note string) {
							select {
							case ansCh <- permAnswer{allow: allow, permanent: permanent, note: note}:
							default:
							}
						})
						var ans permAnswer
						select {
						case ans = <-ansCh:
						case <-ctx.Done():
							_ = a.Close()
							return StreamTurnResult{SessionID: a.SessionID(), Text: att.exitText(lastResp), IsError: true, Error: ctx.Err().Error()}, ctx.Err()
						case <-a.done:
							err := errors.New("agy 流式会话已关闭")
							return StreamTurnResult{SessionID: a.SessionID(), Text: att.exitText(lastResp), IsError: true, Error: err.Error()}, err
						}

						if strings.TrimSpace(resp) != "" {
							lastResp = resp
						}
						if ans.allow {
							// 非 plan 模式或未注入刷新钩子时本地合入本会话临时放行规则；plan 模式由 restartProc 在旧进程退出后统一刷新权威白名单
							if !planMode || a.opts.AgyRefreshExtraAllow == nil {
								a.mu.Lock()
								a.extraAllow = mergeAgyAllowRules(a.extraAllow, uncovered)
								a.mu.Unlock()
							}
							if a.opts.CB.OnMsg != nil {
								scopeLabel := "临时放行（本次会话有效）"
								if planMode {
									scopeLabel = "临时放行（本次任务有效）"
								}
								if ans.permanent && planMode {
									scopeLabel = "永久放行（已写入工作流只读白名单）"
								}
								a.opts.CB.OnMsg(WorkflowMsg{
									ID:    "s-" + randHexStr(8),
									Role:  "system",
									Agent: agentAgy,
									Text:  "已" + scopeLabel + "命令前缀：" + strings.Join(uncovered, "、") + "，正在恢复 AGY 会话继续执行。",
									At:    time.Now().UnixMilli(),
								})
							}
							if a.opts.CB.OnActivity != nil {
								a.opts.CB.OnActivity("权限已批准，正在恢复 AGY 会话…")
							}
							nextProc, rerr := a.restartProc(ctx, a.SessionID())
							if rerr != nil {
								return StreamTurnResult{SessionID: a.SessionID(), Text: lastResp, IsError: true, Error: rerr.Error()}, fmt.Errorf("重启 agy 应用新白名单失败: %w", rerr)
							}
							proc = nextProc
							approvalRestarts++
							att = newAgyAttempt()
							follow := agyApprovedContinuePrompt(uncovered, denied, planMode)
							if err := a.writeLine(ctx, proc, map[string]any{
								"event":   "user",
								"message": map[string]any{"role": "user", "content": follow},
							}); err != nil {
								return StreamTurnResult{SessionID: a.SessionID(), Text: lastResp, IsError: true, Error: err.Error()}, fmt.Errorf("写入 agy stdin 失败: %w", err)
							}
							if a.opts.CB.OnActivity != nil {
								a.opts.CB.OnActivity("正在思考与分析…")
							}
							continue
						}

						// 用户明确拒绝：不重启子进程；若已达连续拒绝上限直接中止，否则通知模型改用其他方式继续
						if continues >= agyMaxDeniedContinues {
							if a.opts.CB.OnMsg != nil {
								msg := "已拒绝命令权限：" + oneLine(what, 300)
								if strings.TrimSpace(ans.note) != "" {
									msg += "（" + oneLine(ans.note, 120) + "）"
								}
								msg += "。已达到本轮连续拒绝上限，停止继续执行。"
								a.opts.CB.OnMsg(WorkflowMsg{
									ID:      "s-" + randHexStr(8),
									Role:    "system",
									Agent:   agentAgy,
									Text:    msg,
									IsError: true,
									At:      time.Now().UnixMilli(),
								})
							}
							errText = fmt.Sprintf("agy 连续 %d 次命令权限被拒绝，最后被拒的是：%s", continues+1, oneLine(what, 300))
							return StreamTurnResult{SessionID: a.SessionID(), Text: resp, ActualModel: a.opts.Endpoint.Model, IsError: true, Error: errText}, nil
						}
						if a.opts.CB.OnMsg != nil {
							msg := "已拒绝命令权限：" + oneLine(what, 300)
							if strings.TrimSpace(ans.note) != "" {
								msg += "（" + oneLine(ans.note, 120) + "）"
							}
							msg += "。已通知模型改用其他方式继续。"
							a.opts.CB.OnMsg(WorkflowMsg{
								ID:      "s-" + randHexStr(8),
								Role:    "system",
								Agent:   agentAgy,
								Text:    msg,
								IsError: true,
								At:      time.Now().UnixMilli(),
							})
						}
						continues++
						att = newAgyAttempt()
						follow := agyUserDeniedContinuePrompt(denied, ans.note, planMode)
						if err := a.writeLine(ctx, proc, map[string]any{
							"event":   "user",
							"message": map[string]any{"role": "user", "content": follow},
						}); err != nil {
							return StreamTurnResult{SessionID: a.SessionID(), Text: lastResp, IsError: true, Error: err.Error()}, fmt.Errorf("写入 agy stdin 失败: %w", err)
						}
						if a.opts.CB.OnActivity != nil {
							a.opts.CB.OnActivity("正在思考与分析…")
						}
						continue
					}

					if continues >= agyMaxDeniedContinues {
						errText = fmt.Sprintf("agy 连续 %d 次因命令权限被自动拒绝（无头模式没法弹窗授权），最后被拒的是：%s", continues+1, oneLine(what, 300))
						return StreamTurnResult{SessionID: a.SessionID(), Text: resp, ActualModel: a.opts.Endpoint.Model, IsError: true, Error: errText}, nil
					}
					continues++
					if a.opts.CB.OnMsg != nil {
						a.opts.CB.OnMsg(WorkflowMsg{
							ID:      "s-" + randHexStr(8),
							Role:    "system",
							Agent:   agentAgy,
							Text:    "命令被自动拒绝（无头模式没法弹窗授权）：" + oneLine(what, 300) + "。已让它改用只读工具接着做。",
							IsError: true,
							At:      time.Now().UnixMilli(),
						})
					}
					follow := agyDeniedContinuePrompt(denied, planMode)
					if strings.TrimSpace(resp) != "" {
						lastResp = resp
					}
					att = newAgyAttempt()
					if err := a.writeLine(ctx, proc, map[string]any{
						"event":   "user",
						"message": map[string]any{"role": "user", "content": follow},
					}); err != nil {
						return StreamTurnResult{SessionID: a.SessionID(), Text: lastResp, IsError: true, Error: err.Error()}, fmt.Errorf("写入 agy stdin 失败: %w", err)
					}
					continue
				}
				return StreamTurnResult{
					SessionID:   a.SessionID(),
					Text:        resp,
					ActualModel: a.opts.Endpoint.Model,
					IsError:     isErr,
					Error:       errText,
				}, nil
			}
		}
	}
}

func (a *agyStreamSession) Interrupt() error {
	a.mu.Lock()
	proc := a.proc
	a.mu.Unlock()
	if proc != nil && proc.cmd != nil && proc.cmd.Process != nil {
		_ = syscall.Kill(-proc.cmd.Process.Pid, syscall.SIGINT)
	}
	return nil
}

func (a *agyStreamSession) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	close(a.done)
	proc := a.proc
	a.proc = nil
	a.mu.Unlock()
	if proc != nil {
		proc.close()
	}
	return nil
}

// ============================================================================
// 3. Codex 官方内置 app-server (JSON-RPC 2.0 over stdio)
// ============================================================================

type codexRPCEnvelope struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type codexAppServerSession struct {
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	writeMu    sync.Mutex
	turnSem    chan struct{}
	mu         sync.Mutex
	nextID     atomic.Int64
	pending    map[string]chan codexRPCEnvelope
	notifs     chan codexRPCEnvelope
	termNotifs chan codexRPCEnvelope // 独立终止通道：turn/completed 绝不因流式 delta 拥塞被丢弃
	done       chan struct{}
	exited     chan struct{}
	threadID   string
	turnID     string
	closed     bool
	opts       StreamStartOpts
	stderr     *limitedBuffer
}

func startCodexAppServerSession(ctx context.Context, bin string, opts StreamStartOpts) (*codexAppServerSession, error) {
	cmd := exec.Command(bin, "app-server", "--listen", "stdio://")
	cmd.Dir = opts.WorkDir
	cmd.Env = cleanChildEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	sess := &codexAppServerSession{
		cmd:        cmd,
		stdin:      stdin,
		pending:    map[string]chan codexRPCEnvelope{},
		notifs:     make(chan codexRPCEnvelope, 1024),
		termNotifs: make(chan codexRPCEnvelope, 32),
		done:       make(chan struct{}),
		exited:     make(chan struct{}),
		turnSem:    make(chan struct{}, 1),
		threadID:   opts.ResumeID,
		opts:       opts,
		stderr:     newLimitedBuffer(256 << 10),
	}
	cmd.Stderr = sess.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 codex app-server 失败: %w", err)
	}
	go sess.readLoop(stdout)

	initCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := sess.call(initCtx, "initialize", map[string]any{
		"clientInfo": map[string]any{"name": "rcweb-workflow", "version": "1.0.0"},
	}); err != nil {
		_ = sess.Close()
		return nil, fmt.Errorf("codex app-server initialize 失败: %w", err)
	}
	_ = sess.writeJSON(map[string]any{"jsonrpc": "2.0", "method": "initialized", "params": map[string]any{}})

	if opts.ResumeID != "" {
		res, err := sess.call(initCtx, "thread/resume", map[string]any{
			"threadId": opts.ResumeID,
			"cwd":      opts.WorkDir,
		})
		if err == nil {
			var parsed struct {
				Thread struct {
					ID string `json:"id"`
				} `json:"thread"`
				ThreadID string `json:"threadId"`
			}
			_ = json.Unmarshal(res, &parsed)
			if parsed.Thread.ID != "" {
				sess.threadID = parsed.Thread.ID
			} else if parsed.ThreadID != "" {
				sess.threadID = parsed.ThreadID
			}
		} else {
			opts.ResumeID = ""
		}
	}
	if opts.ResumeID == "" {
		sandbox, approval := codexAppPolicies(opts.Endpoint.PermissionMode)
		params := map[string]any{
			"cwd":            opts.WorkDir,
			"sandbox":        sandbox,
			"approvalPolicy": approval,
		}
		if opts.Endpoint.Model != "" && opts.Endpoint.Model != "default" {
			params["model"] = opts.Endpoint.Model
		}
		res, err := sess.call(initCtx, "thread/start", params)
		if err != nil {
			_ = sess.Close()
			return nil, fmt.Errorf("codex thread/start 失败: %w", err)
		}
		var parsed struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
			ThreadID string `json:"threadId"`
		}
		_ = json.Unmarshal(res, &parsed)
		tid := parsed.Thread.ID
		if tid == "" {
			tid = parsed.ThreadID
		}
		sess.mu.Lock()
		sess.threadID = tid
		sess.mu.Unlock()
		if tid != "" && opts.CB.OnSessionID != nil {
			opts.CB.OnSessionID(tid)
		}
	}
	return sess, nil
}

func codexAppPolicies(mode string) (sandbox, approval string) {
	switch mode {
	case "read-only", "plan":
		return "read-only", "never"
	case "full-access", "bypassPermissions":
		return "danger-full-access", "never"
	case "approve-for-me", "auto":
		return "workspace-write", "never"
	default:
		return "workspace-write", "on-request"
	}
}

func (c *codexAppServerSession) readLoop(stdout io.Reader) {
	defer close(c.exited)
	defer close(c.termNotifs)
	defer close(c.notifs)
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var env codexRPCEnvelope
		if json.Unmarshal([]byte(line), &env) != nil {
			continue
		}
		// 客户端发起请求的响应（无 method，有 id）
		if env.Method == "" && len(env.ID) > 0 {
			key := string(bytes.TrimSpace(env.ID))
			c.mu.Lock()
			ch := c.pending[key]
			delete(c.pending, key)
			c.mu.Unlock()
			if ch != nil {
				ch <- env
			}
			continue
		}
		// 服务端发起的权限审批 ServerRequest（既有 id 又有 method）
		if env.Method != "" && len(env.ID) > 0 {
			go c.handleServerRequest(env)
			continue
		}
		// 关键终态通知（turn/completed）走独立可靠通道，严禁丢弃！
		if env.Method == "turn/completed" {
			select {
			case c.termNotifs <- env:
			case <-c.done:
				goto finish
			}
			continue
		}
		// 文本与工具流式通知：阻塞等待消费或会话关闭（不丢帧，防止 <wf-plan> 缺字）
		select {
		case c.notifs <- env:
		case <-c.done:
			goto finish
		}
	}
	if sc.Err() != nil && c.cmd != nil && c.cmd.Process != nil {
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
	}
finish:
	_, _ = io.Copy(io.Discard, stdout)
	_ = c.cmd.Wait()
	c.mu.Lock()
	for k, ch := range c.pending {
		close(ch)
		delete(c.pending, k)
	}
	c.mu.Unlock()
}

func (c *codexAppServerSession) writeJSONCtx(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return errors.New("codex app-server 已关闭")
	}
	payload := append(b, '\n')
	errCh := make(chan error, 1)
	go func() {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		c.mu.Lock()
		isClosed := c.closed
		c.mu.Unlock()
		if isClosed {
			errCh <- errors.New("codex app-server 已关闭")
			return
		}
		_, werr := c.stdin.Write(payload)
		errCh <- werr
	}()
	select {
	case werr := <-errCh:
		return werr
	case <-ctx.Done():
		_ = c.Close()
		return ctx.Err()
	case <-c.done:
		return errors.New("codex app-server 已关闭")
	}
}

func (c *codexAppServerSession) writeJSON(v any) error {
	return c.writeJSONCtx(context.Background(), v)
}

func (c *codexAppServerSession) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	key := fmt.Sprintf("%d", id)
	ch := make(chan codexRPCEnvelope, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("codex app-server 已关闭")
	}
	c.pending[key] = ch
	c.mu.Unlock()

	if err := c.writeJSONCtx(ctx, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, err
	}
	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, ctx.Err()
	case <-c.done:
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, errors.New("codex app-server 已关闭")
	case resp, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("codex app-server 连接中断: %s", strings.TrimSpace(c.stderr.String()))
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("codex RPC %s 错误(%d): %s", method, resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	}
}

func (c *codexAppServerSession) handleServerRequest(env codexRPCEnvelope) {
	reply := func(result any) {
		var rawID any
		_ = json.Unmarshal(env.ID, &rawID)
		_ = c.writeJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      rawID,
			"result":  result,
		})
	}
	switch env.Method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		mode := c.opts.Endpoint.PermissionMode
		if mode == "full-access" || mode == "bypassPermissions" || mode == "approve-for-me" {
			reply(map[string]any{"decision": "accept"})
			return
		}
		if mode == "read-only" || mode == "plan" {
			reply(map[string]any{"decision": "decline"})
			return
		}
		if c.opts.CB.OnPermission == nil {
			reply(map[string]any{"decision": "decline"})
			return
		}
		toolName := "Command"
		if strings.Contains(env.Method, "fileChange") {
			toolName = "FileChange"
		}
		req := WorkflowPermissionReq{
			ID:        "perm-" + randHexStr(8),
			TaskID:    c.opts.TaskID,
			UnitID:    c.opts.UnitID,
			RunID:     c.opts.RunID,
			Role:      c.opts.Role,
			Agent:     agentCodex,
			Tool:      toolName,
			Summary:   oneLine(string(env.Params), 180),
			Detail:    env.Params,
			CreatedAt: time.Now().UnixMilli(),
		}
		done := make(chan bool, 1)
		c.opts.CB.OnPermission(req, func(allow bool, _ bool, _ string) {
			select {
			case done <- allow:
			default:
			}
		})
		select {
		case allow := <-done:
			if allow {
				reply(map[string]any{"decision": "accept"})
			} else {
				reply(map[string]any{"decision": "decline"})
			}
		case <-c.done:
			reply(map[string]any{"decision": "decline"})
		}
	default:
		reply(map[string]any{"decision": "decline"})
	}
}

func (c *codexAppServerSession) SessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.threadID
}

func (c *codexAppServerSession) WorkDir() string { return c.opts.WorkDir }

func (c *codexAppServerSession) Alive() bool {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return false
	}
	select {
	case <-c.exited:
		return false
	default:
		return true
	}
}

func (c *codexAppServerSession) SendTurn(ctx context.Context, text string) (StreamTurnResult, error) {
	if err := acquireTurnSem(ctx, c.turnSem, c.done); err != nil {
		return StreamTurnResult{SessionID: c.SessionID(), IsError: true, Error: err.Error()}, err
	}
	defer func() { <-c.turnSem }()

	params := map[string]any{
		"threadId": c.SessionID(),
		"input": []map[string]any{
			{"type": "text", "text": text},
		},
	}
	if c.opts.Endpoint.Model != "" && c.opts.Endpoint.Model != "default" {
		params["model"] = c.opts.Endpoint.Model
	}
	if c.opts.Endpoint.Effort != "" {
		params["effort"] = c.opts.Endpoint.Effort
	}
	res, err := c.call(ctx, "turn/start", params)
	if err != nil {
		return StreamTurnResult{SessionID: c.SessionID(), IsError: true, Error: err.Error()}, err
	}
	var startResp struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	_ = json.Unmarshal(res, &startResp)
	myTurnID := startResp.Turn.ID
	c.mu.Lock()
	c.turnID = myTurnID
	c.mu.Unlock()

	var curMsgID string
	var fullText strings.Builder
	var lastAct time.Time
	finishMsg := func() {
		if curMsgID != "" && c.opts.CB.OnMsgDone != nil {
			c.opts.CB.OnMsgDone(curMsgID)
		}
		curMsgID = ""
	}
	defer finishMsg()

	handleNotif := func(ev codexRPCEnvelope) {
		switch ev.Method {
		case "item/agentMessage/delta":
			var p struct {
				Delta string `json:"delta"`
			}
			if json.Unmarshal(ev.Params, &p) == nil && p.Delta != "" {
				if curMsgID == "" {
					curMsgID = "m-" + randHexStr(8)
					if c.opts.CB.OnMsg != nil {
						c.opts.CB.OnMsg(WorkflowMsg{
							ID:        curMsgID,
							Role:      "assistant",
							Agent:     agentCodex,
							Text:      p.Delta,
							Streaming: true,
							At:        time.Now().UnixMilli(),
						})
					}
				} else if c.opts.CB.OnDelta != nil {
					c.opts.CB.OnDelta(curMsgID, p.Delta)
				}
				fullText.WriteString(p.Delta)
			}
		case "item/reasoning/textDelta", "item/reasoning/summaryTextDelta":
			if c.opts.CB.OnActivity != nil && time.Since(lastAct) > 2*time.Second {
				lastAct = time.Now()
				c.opts.CB.OnActivity("推理中")
			}
		case "item/started":
			var p struct {
				Item struct {
					Type    string `json:"type"`
					Command string `json:"command"`
					Name    string `json:"name"`
				} `json:"item"`
			}
			if json.Unmarshal(ev.Params, &p) == nil && p.Item.Type != "" && p.Item.Type != "agentMessage" && p.Item.Type != "reasoning" {
				finishMsg()
				label := p.Item.Name
				if label == "" {
					label = p.Item.Type
				}
				if c.opts.CB.OnMsg != nil {
					c.opts.CB.OnMsg(WorkflowMsg{
						ID:       "t-" + randHexStr(8),
						Role:     "tool",
						Agent:    agentCodex,
						ToolName: label,
						Text:     oneLine(p.Item.Command, 220),
						At:       time.Now().UnixMilli(),
					})
				}
				if c.opts.CB.OnActivity != nil {
					c.opts.CB.OnActivity(formatToolActivity(label, p.Item.Command, c.opts.WorkDir))
				}
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			_ = c.Interrupt()
			_ = c.Close()
			return StreamTurnResult{SessionID: c.SessionID(), Text: fullText.String(), IsError: true, Error: ctx.Err().Error()}, ctx.Err()
		case ev, ok := <-c.notifs:
			if !ok {
				msg := strings.TrimSpace(c.stderr.String())
				if msg == "" {
					msg = "codex app-server 进程退出"
				}
				return StreamTurnResult{SessionID: c.SessionID(), Text: fullText.String(), IsError: true, Error: msg}, errors.New(msg)
			}
			handleNotif(ev)
		case ev, ok := <-c.termNotifs:
			if !ok {
				msg := strings.TrimSpace(c.stderr.String())
				if msg == "" {
					msg = "codex app-server 进程退出"
				}
				return StreamTurnResult{SessionID: c.SessionID(), Text: fullText.String(), IsError: true, Error: msg}, errors.New(msg)
			}
			// 排空在 turn/completed 之前到达的残留 delta
			for {
				select {
				case nev, nok := <-c.notifs:
					if nok {
						handleNotif(nev)
						continue
					}
				default:
				}
				break
			}
			var p struct {
				ThreadID string `json:"threadId"`
				Turn     struct {
					ID     string `json:"id"`
					Status string `json:"status"`
					Error  *struct {
						Message string `json:"message"`
					} `json:"error"`
				} `json:"turn"`
			}
			_ = json.Unmarshal(ev.Params, &p)
			// 核对 turnId 与 threadId，忽略之前已中断轮次迟到的完成帧
			if myTurnID != "" && p.Turn.ID != "" && p.Turn.ID != myTurnID {
				continue
			}
			if tid := c.SessionID(); tid != "" && p.ThreadID != "" && p.ThreadID != tid {
				continue
			}
			finishMsg()
			isErr := p.Turn.Status == "failed" || p.Turn.Status == "interrupted" || p.Turn.Error != nil
			errMsg := ""
			if p.Turn.Error != nil {
				errMsg = p.Turn.Error.Message
			} else if isErr {
				errMsg = "codex turn 状态: " + p.Turn.Status
			}
			return StreamTurnResult{
				SessionID:   c.SessionID(),
				Text:        fullText.String(),
				ActualModel: c.opts.Endpoint.Model,
				IsError:     isErr,
				Error:       errMsg,
			}, nil
		}
	}
}

func (c *codexAppServerSession) Interrupt() error {
	c.mu.Lock()
	tid, turn := c.threadID, c.turnID
	c.mu.Unlock()
	if tid != "" && turn != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = c.call(ctx, "turn/interrupt", map[string]any{"threadId": tid, "turnId": turn})
	}
	return nil
}

func (c *codexAppServerSession) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.done)
	_ = c.stdin.Close()
	c.mu.Unlock()
	terminateStreamProc(c.cmd, c.exited)
	return nil
}

// ============================================================================
// 4. 三家原生只读无头审查与终验（原生 JSON Schema 输出，彻底规避 Linux argv E2BIG）
// ============================================================================

func isNonEmptyJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return false
	}
	var m map[string]json.RawMessage
	return json.Unmarshal(trimmed, &m) == nil && len(m) > 0
}

// headlessRunErr 把无头调用的进程错误转成可读原因：自身超时被终止时明确写出时限，
// 避免只看到 "signal: killed" 难以判断是超时还是被外部杀掉。
// headlessTimeoutError 无头调用自身时限耗尽（不是上层取消）。调用方据此决定是否值得自动再跑一次。
type headlessTimeoutError struct{ msg string }

func (e *headlessTimeoutError) Error() string { return e.msg }

func isHeadlessTimeout(err error) bool {
	var te *headlessTimeoutError
	return errors.As(err, &te)
}

func headlessRunErr(agent string, parent, rctx context.Context, timeout time.Duration, err error, stderr string) error {
	if parent.Err() == nil && errors.Is(rctx.Err(), context.DeadlineExceeded) {
		limit := timeout.String()
		if timeout >= time.Minute && timeout%time.Minute == 0 {
			limit = fmt.Sprintf("%d 分钟", int(timeout/time.Minute))
		}
		return &headlessTimeoutError{msg: fmt.Sprintf("%s 审查超时：%s内未完成已终止 (%v)", agent, limit, err)}
	}
	return fmt.Errorf("%s 审查失败: %v (%s)", agent, err, oneLine(stderr, 200))
}

func runClaudeHeadlessJSON(ctx context.Context, bin string, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Prompt 统一走 stdin（-p 不带 prompt 参数），彻底避免 Linux 128KiB MAX_ARG_STRLEN E2BIG；
	// 工具白名单严格收紧为纯只读子命令（移除 Bash(git *) / Bash(sed *) 写命令隐患）。
	args := []string{
		"-p",
		"--no-session-persistence",
		"--permission-mode", "dontAsk",
		"--permission-prompts", "none",
		"--tools", "Read,Grep,Glob,Bash",
		"--allowedTools", "Read,Grep,Glob,Bash(git status*),Bash(git diff*),Bash(git log*),Bash(git show*),Bash(grep *),Bash(head *),Bash(tail *),Bash(ls *),Bash(wc *)",
		"--output-format", "json",
		"--json-schema", opts.Schema,
	}
	if opts.Endpoint.Model != "" && opts.Endpoint.Model != "default" {
		args = append(args, "--model", opts.Endpoint.Model)
	}
	if opts.Endpoint.Effort != "" {
		args = append(args, "--effort", opts.Endpoint.Effort)
	}

	cmd := exec.CommandContext(rctx, bin, args...)
	cmd.Dir = opts.WorkDir
	cmd.Env = cleanChildEnv()
	cmd.Stdin = strings.NewReader(opts.Prompt)
	configureProcGroupCancel(cmd)
	out := newLimitedBuffer(4 << 20)
	errBuf := newLimitedBuffer(512 << 10)
	cmd.Stdout = out
	cmd.Stderr = errBuf
	err := cmd.Run()
	rawOut := out.String()
	rawErr := errBuf.String()
	if err != nil {
		return HeadlessReviewOutput{RawLog: rawOut + "\n" + rawErr}, headlessRunErr("claude", ctx, rctx, timeout, err, rawErr)
	}
	var doc struct {
		IsError          bool            `json:"is_error"`
		Result           string          `json:"result"`
		StructuredOutput json.RawMessage `json:"structured_output"`
	}
	if err := json.Unmarshal([]byte(rawOut), &doc); err != nil {
		return HeadlessReviewOutput{RawLog: rawOut}, fmt.Errorf("解析 claude 审查 JSON 失败: %w", err)
	}
	if doc.IsError {
		return HeadlessReviewOutput{RawLog: rawOut}, fmt.Errorf("claude 审查报错: %s", oneLine(doc.Result, 200))
	}
	so := doc.StructuredOutput
	if !isNonEmptyJSONObject(so) && strings.HasPrefix(strings.TrimSpace(doc.Result), "{") {
		so = json.RawMessage(strings.TrimSpace(doc.Result))
	}
	if !isNonEmptyJSONObject(so) {
		return HeadlessReviewOutput{RawLog: rawOut}, errors.New("claude 未返回合法非空 structured_output")
	}
	return HeadlessReviewOutput{
		RawLog:           rawOut,
		StructuredOutput: so,
		ActualModel:      opts.Endpoint.Model,
	}, nil
}

func agyHeadlessDeniedContinuePrompt() string {
	return "[系统提示] 刚才的命令被无头权限检查自动拒绝了（当前为只读无头审查，无法弹窗申请权限），该命令没有执行。" +
		"不要重试刚才的命令，也不要执行 node / npm / go / python 等白名单外的命令（包括 --version / -v 版本探测）。" +
		"请改用内置只读文件工具（如 read_file / grep_search / find_by_name）结合已提供的 diff 与前置测试日志继续完成审查；" +
		"确需 shell 时每次只执行一条简单命令（不要用 &&、||、;、管道、循环、子 shell、重定向或多行脚本拼接，git 后也不要加 --no-optional-locks 等全局参数），" +
		"并严格按照提供的 JSON Schema 返回最终 JSON 结论。"
}

// agyHeadlessShellRules 附在每个 agy 无头只读调用（审查 / 需求复审 / 仲裁 / 兜底 / 终验）的提示词末尾。
// agy 很爱把多条命令用 && / for / $(...) 拼成一条，只读白名单按前缀匹配，这类命令一律被拒；
// 每被拒一次就要续跑一轮，常常把 15 分钟时限耗光。
const agyHeadlessShellRules = "\n\n## 无头只读运行须知（务必遵守）\n" +
	"当前是无头只读运行，无法弹窗申请权限。查看代码优先用内置只读工具（read_file / grep_search / find_by_name / list_dir）。" +
	"确需执行 shell 时每次只执行一条简单命令：不要用 &&、||、;、管道、for / while 循环、$(...) 命令替换、子 shell、重定向或多行脚本，" +
	"git 后也不要加 --no-optional-locks 等全局参数；也不要执行 node / npm / go / python / dotnet 等构建、测试或解释器命令。" +
	"这类命令会被自动拒绝，反复被拒会导致本次任务超时失败。\n"

func runAgyHeadlessJSON(ctx context.Context, bin string, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	opts.Prompt += agyHeadlessShellRules
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tmpDir, err := os.MkdirTemp("", "rcweb-agy-rev-*")
	if err != nil {
		return HeadlessReviewOutput{}, err
	}
	defer os.RemoveAll(tmpDir)
	schemaFile := filepath.Join(tmpDir, "schema.json")
	if err := os.WriteFile(schemaFile, []byte(opts.Schema), 0o600); err != nil {
		return HeadlessReviewOutput{}, err
	}

	baseArgs := []string{
		"--mode", "plan",
		"--sandbox",
		"--settings", agyPlanReadOnlySettingsWithExtra(opts.WorkDir, opts.AgyExtraAllow),
		"--output-format", "json",
		"--json-schema", schemaFile,
	}
	if opts.Endpoint.Model != "" && opts.Endpoint.Model != "default" {
		baseArgs = append(baseArgs, "--model", opts.Endpoint.Model)
	}
	if opts.Endpoint.Effort != "" {
		baseArgs = append(baseArgs, "--effort", opts.Endpoint.Effort)
	}
	// 大体积提示词写入临时只读文件并通过 --add-dir 引用，彻底避免 Linux argv 128KiB E2BIG
	promptArg := opts.Prompt
	if len(opts.Prompt) > 32<<10 {
		promptFile := filepath.Join(tmpDir, "review-prompt.md")
		if err := os.WriteFile(promptFile, []byte(opts.Prompt), 0o400); err != nil {
			return HeadlessReviewOutput{}, err
		}
		baseArgs = append(baseArgs, "--add-dir", tmpDir)
		promptArg = fmt.Sprintf("Read the complete review instructions and diff in %s, inspect the repository in the current working directory (read-only), and output ONLY the JSON object matching the provided schema.", promptFile)
	}

	var rawLogs strings.Builder
	resumeID := ""
	for attempt := 0; attempt <= agyMaxDeniedContinues; attempt++ {
		args := make([]string, 0, len(baseArgs)+4)
		args = append(args, baseArgs...)
		if attempt == 0 {
			args = append(args, "-p", promptArg)
		} else {
			args = append(args, "--resume", resumeID, "-p", agyHeadlessDeniedContinuePrompt())
		}

		cmd := exec.CommandContext(rctx, bin, args...)
		cmd.Dir = opts.WorkDir
		cmd.Env = cleanChildEnv()
		cmd.Stdin = nil
		configureProcGroupCancel(cmd)
		out := newLimitedBuffer(4 << 20)
		errBuf := newLimitedBuffer(512 << 10)
		cmd.Stdout = out
		cmd.Stderr = errBuf
		err = cmd.Run()
		rawOut := out.String()
		rawErr := errBuf.String()
		if attempt > 0 {
			fmt.Fprintf(&rawLogs, "\n--- agy 无头被拒自动续跑 #%d (resume=%s) ---\n", attempt, resumeID)
		}
		rawLogs.WriteString(rawOut)
		if rawErr != "" {
			rawLogs.WriteString("\n")
			rawLogs.WriteString(rawErr)
		}
		if err != nil {
			return HeadlessReviewOutput{RawLog: rawLogs.String()}, headlessRunErr("agy", ctx, rctx, timeout, err, rawErr)
		}
		var doc struct {
			ConversationID   string          `json:"conversation_id"`
			Status           string          `json:"status"`
			Response         string          `json:"response"`
			Error            string          `json:"error"`
			StructuredOutput json.RawMessage `json:"structured_output"`
			DeniedActions    []struct {
				Action      string `json:"action"`
				DisplayName string `json:"display_name"`
			} `json:"denied_actions"`
		}
		if err := json.Unmarshal([]byte(rawOut), &doc); err != nil {
			return HeadlessReviewOutput{RawLog: rawLogs.String()}, fmt.Errorf("解析 agy 审查 JSON 失败: %w", err)
		}
		stUpper := strings.ToUpper(strings.TrimSpace(doc.Status))
		if stUpper == "ERROR" || stUpper == "CANCELED" || stUpper == "CANCELLED" || stUpper == "INTERRUPTED" || doc.Error != "" {
			return HeadlessReviewOutput{RawLog: rawLogs.String()}, fmt.Errorf("agy 审查异常(%s): %s", doc.Status, oneLine(doc.Error, 200))
		}
		so := doc.StructuredOutput
		if !isNonEmptyJSONObject(so) && strings.HasPrefix(strings.TrimSpace(doc.Response), "{") {
			so = json.RawMessage(strings.TrimSpace(doc.Response))
		}
		if isNonEmptyJSONObject(so) {
			return HeadlessReviewOutput{
				RawLog:           rawLogs.String(),
				StructuredOutput: so,
				ActualModel:      opts.Endpoint.Model,
			}, nil
		}
		if len(doc.DeniedActions) > 0 {
			if cid := strings.TrimSpace(doc.ConversationID); cid != "" && attempt < agyMaxDeniedContinues && rctx.Err() == nil {
				resumeID = cid
				continue
			}
			return HeadlessReviewOutput{RawLog: rawLogs.String()}, fmt.Errorf("agy 审查中途有命令被自动拒绝（无头模式没法弹窗授权），自动续跑 %d 次后仍未产出结果: %s", attempt, oneLine(rawErr, 200))
		}
		return HeadlessReviewOutput{RawLog: rawLogs.String()}, errors.New("agy 未返回合法非空 structured_output")
	}
	return HeadlessReviewOutput{RawLog: rawLogs.String()}, errors.New("agy 未返回合法非空 structured_output")
}

func runCodexHeadlessJSON(ctx context.Context, bin string, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tmpDir, err := os.MkdirTemp("", "rcweb-codex-rev-*")
	if err != nil {
		return HeadlessReviewOutput{}, err
	}
	defer os.RemoveAll(tmpDir)

	schemaFile := filepath.Join(tmpDir, "schema.json")
	outFile := filepath.Join(tmpDir, "out.json")
	if err := os.WriteFile(schemaFile, []byte(opts.Schema), 0o600); err != nil {
		return HeadlessReviewOutput{}, err
	}

	args := []string{
		"exec",
		"-s", "read-only",
		"--ephemeral",
		"--skip-git-repo-check",
		"-C", opts.WorkDir,
		"--output-schema", schemaFile,
		"-o", outFile,
	}
	if opts.Endpoint.Model != "" && opts.Endpoint.Model != "default" {
		args = append(args, "-m", opts.Endpoint.Model)
	}
	if opts.Endpoint.Effort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", opts.Endpoint.Effort))
	}
	args = append(args, "-")

	cmd := exec.CommandContext(rctx, bin, args...)
	cmd.Dir = opts.WorkDir
	cmd.Env = cleanChildEnv()
	cmd.Stdin = strings.NewReader(opts.Prompt)
	configureProcGroupCancel(cmd)
	out := newLimitedBuffer(4 << 20)
	errBuf := newLimitedBuffer(512 << 10)
	cmd.Stdout = out
	cmd.Stderr = errBuf
	err = cmd.Run()
	rawLog := out.String() + "\n" + errBuf.String()
	if err != nil {
		return HeadlessReviewOutput{RawLog: rawLog}, headlessRunErr("codex", ctx, rctx, timeout, err, errBuf.String())
	}
	data, err := os.ReadFile(outFile)
	if err != nil || !isNonEmptyJSONObject(data) {
		return HeadlessReviewOutput{RawLog: rawLog}, errors.New("codex 未产出合法非空结构化输出文件")
	}
	return HeadlessReviewOutput{
		RawLog:           rawLog,
		StructuredOutput: bytes.TrimSpace(data),
		ActualModel:      opts.Endpoint.Model,
	}, nil
}

// ============================================================================
// 5. 动态并发槽位信号量（广播唤醒：彻底消除取消丢失唤醒与跨任务异构 limit 饥饿死锁）
// ============================================================================

type wfSlotPool struct {
	mu      sync.Mutex
	inUse   int
	changed chan struct{}
}

func newWfSlotPool() *wfSlotPool {
	return &wfSlotPool{changed: make(chan struct{})}
}

func (p *wfSlotPool) acquire(ctx context.Context, limit int) error {
	if limit <= 0 {
		limit = 4
	}
	for {
		p.mu.Lock()
		if p.inUse < limit {
			p.inUse++
			p.mu.Unlock()
			return nil
		}
		ch := p.changed
		p.mu.Unlock()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

func (p *wfSlotPool) release() {
	p.mu.Lock()
	if p.inUse > 0 {
		p.inUse--
	}
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
}

func acquireTurnSem(ctx context.Context, sem chan struct{}, done <-chan struct{}) error {
	if sem == nil {
		return nil
	}
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return errors.New("流式会话已关闭")
	}
}

// formatToolActivity 从三家 CLI 的工具参数中提取精简目标摘要，生成如 "工具: Read views/workflow.tsx" 的实时活动文案。
func formatToolActivity(toolName, rawDetail, workDir string) string {
	name := strings.TrimSpace(toolName)
	if name == "" {
		return "工具调用中"
	}
	target := extractToolTarget(name, rawDetail, workDir)
	if target == "" {
		return "工具: " + name
	}
	return "工具: " + name + " · " + target
}

func extractToolTarget(toolName, rawDetail, workDir string) string {
	trimmed := strings.TrimSpace(rawDetail)
	if trimmed == "" {
		return ""
	}
	var obj map[string]any
	if strings.HasPrefix(trimmed, "{") && json.Unmarshal([]byte(trimmed), &obj) == nil && obj != nil {
		if params, ok := obj["parameters"].(map[string]any); ok && len(params) > 0 {
			obj = params
		} else if args, ok := obj["args"].(map[string]any); ok && len(args) > 0 {
			obj = args
		} else if input, ok := obj["input"].(map[string]any); ok && len(input) > 0 {
			obj = input
		}
		strVal := func(keys ...string) string {
			for _, k := range keys {
				if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
					return strings.TrimSpace(v)
				}
			}
			return ""
		}
		shortFile := func(p string) string {
			p = strings.TrimSpace(p)
			if p == "" {
				return ""
			}
			if wd := strings.TrimRight(strings.TrimSpace(workDir), "/"); wd != "" && strings.HasPrefix(p, wd+"/") {
				p = strings.TrimPrefix(p, wd+"/")
			}
			runes := []rune(p)
			if len(runes) > 48 {
				return "…" + string(runes[len(runes)-45:])
			}
			return p
		}
		switch toolName {
		case "Read", "read_file", "Edit", "edit_file", "Write", "write_file", "MultiEdit":
			return shortFile(strVal("file_path", "Path", "path", "notebook_path"))
		case "Bash", "run_command", "commandExecution", "command_execution", "shell":
			if d := strVal("description", "toolSummary"); d != "" {
				return oneLine(d, 48)
			}
			return oneLine(strVal("command", "CommandLine", "cmd"), 48)
		case "Grep", "grep", "grep_search", "Glob", "glob", "find_by_name":
			pat := strVal("pattern", "Query", "query")
			p := shortFile(strVal("path", "SearchPath", "SearchDirectory"))
			if pat != "" && p != "" {
				return oneLine(pat+" ("+p+")", 48)
			}
			return oneLine(pat+p, 48)
		case "Agent", "Task", "invoke_subagent":
			if d := strVal("description", "Role", "subagent_type"); d != "" {
				return oneLine(d, 48)
			}
			return oneLine(strVal("Prompt", "prompt"), 48)
		case "WebFetch", "WebSearch", "search_web":
			return oneLine(strVal("url", "query", "Query"), 48)
		case "LS":
			return shortFile(strVal("path", "Path"))
		default:
			if v := strVal("description", "file_path", "Path", "command", "CommandLine", "pattern", "query", "Query", "url", "Role"); v != "" {
				return oneLine(v, 48)
			}
		}
		return ""
	}
	return oneLine(trimmed, 48)
}
