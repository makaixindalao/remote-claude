package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ============================================================================
// OMP (oh-my-pi) 与 OpenCode 的工作流原生结构化流 & 无头审查执行器
//   - omp 流式:      omp --mode rpc [--no-ui] [--tools read,grep,find,ls]（stdin/stdout 双向 NDJSON）
//   - omp 无头审查:   omp --mode json --print --no-session --no-ui --tools read,grep,find,ls --output-schema <f>
//   - opencode 流式: opencode run --standalone --format json --thinking [--session <id>] [--agent build|plan] [--auto] [-m model#variant]
//   - opencode 审查: opencode run --standalone --format json --archived --agent plan [-m model#variant]
// ============================================================================

// extractLastJSONObject 从可能夹带 Markdown 代码块或说明文字的回复里抽出最后一个合法非空 JSON 对象。
// 直接按源码顺序扫描所有 '{'（同步覆盖围栏代码块与普通段落），用标准库 json.NewDecoder 完整解析外层对象后跳过其区间，
// 保证“先围栏 JSON、后裸 JSON 修正”这类场景始终返回最后一个合法非空对象。
func extractLastJSONObject(text string) json.RawMessage {
	s := strings.TrimSpace(text)
	if s == "" {
		return nil
	}
	if isNonEmptyJSONObject(json.RawMessage(s)) {
		return json.RawMessage(s)
	}
	lastClose := strings.LastIndexByte(s, '}')
	if lastClose < 0 {
		return nil
	}
	var best json.RawMessage
	for pos := 0; pos <= lastClose; {
		rel := strings.IndexByte(s[pos:lastClose+1], '{')
		if rel < 0 {
			break
		}
		start := pos + rel
		dec := json.NewDecoder(strings.NewReader(s[start:]))
		var raw json.RawMessage
		if err := dec.Decode(&raw); err == nil {
			if isNonEmptyJSONObject(raw) {
				best = raw
			}
			off := int(dec.InputOffset())
			if off > 0 {
				pos = start + off
				continue
			}
		}
		pos = start + 1
	}
	return best
}

func ompFormatProviderModel(provider, model string) string {
	p := strings.TrimSpace(provider)
	m := strings.TrimSpace(model)
	if p != "" && m != "" && !strings.HasPrefix(m, p+"/") {
		return p + "/" + m
	}
	return m
}

// ompErrorText 兼容字符串错误与 RPC prompt_result 的结构化 RpcPromptError 对象（{"message":"..."}）
func ompErrorText(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return strings.TrimSpace(str)
	}
	var obj struct {
		Message string `json:"message"`
		Error   string `json:"error"`
		Code    string `json:"code"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if msg := strings.TrimSpace(cmp.Or(obj.Message, obj.Error)); msg != "" {
			return msg
		}
		if obj.Code != "" {
			return obj.Code
		}
	}
	return strings.TrimSpace(jsonText(raw))
}

// isOmpReadOnly 判定该 OMP 工作流角色是否应严格只读（限制 --tools 并自动拒绝写/执行审批请求）
func isOmpReadOnly(opts StreamStartOpts) bool {
	if opts.Endpoint.PermissionMode != "always-ask" {
		return false
	}
	switch opts.Role {
	case wfRolePM, wfRoleArchitect, wfRoleGuardian, wfRoleReviewer:
		return true
	}
	return false
}

// ============================================================================
// 1. OMP (oh-my-pi) 双向常驻 RPC 流（omp --mode rpc）
// ============================================================================

type ompRpcSession struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	lines   chan string
	readErr chan error
	done    chan struct{}
	exited  chan struct{}
	mu      sync.Mutex
	writeMu sync.Mutex
	turnSem chan struct{}
	seq     int
	sid     string
	model   string
	closed  bool
	opts    StreamStartOpts
	stderr  *limitedBuffer
}

func startOmpRpcSession(ctx context.Context, s *Server, bin string, opts StreamStartOpts) (*ompRpcSession, error) {
	args := []string{"--mode", "rpc"}
	// 仅 yolo 模式加 --no-ui；非 yolo 模式保留 RPC extension_ui_request，使审批可经 OnPermission 桥接而不会静默 fail-closed
	if opts.Endpoint.PermissionMode == "yolo" {
		args = append(args, "--no-ui")
	}
	if isOmpReadOnly(opts) {
		args = append(args, "--tools", "read,grep,find,ls")
	}
	if opts.Endpoint.Model != "" && opts.Endpoint.Model != "default" {
		args = append(args, "--model", opts.Endpoint.Model)
	}
	if opts.Endpoint.Effort != "" {
		args = append(args, "--thinking", opts.Endpoint.Effort)
	}
	if opts.ResumeID != "" {
		args = append(args, "--resume", opts.ResumeID)
	}
	args = append(args, ompModeFlags(opts.Endpoint.PermissionMode)...)

	cmd := exec.Command(bin, args...)
	cmd.Dir = opts.WorkDir
	cmd.Env = cleanAgentChildEnv(s, agentOmp)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	sess := &ompRpcSession{
		cmd:     cmd,
		stdin:   stdin,
		lines:   make(chan string, 256),
		readErr: make(chan error, 1),
		done:    make(chan struct{}),
		exited:  make(chan struct{}),
		turnSem: make(chan struct{}, 1),
		sid:     opts.ResumeID,
		opts:    opts,
		stderr:  newLimitedBuffer(256 << 10),
	}
	cmd.Stderr = sess.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 %s 失败: %w", bin, err)
	}
	go func() {
		defer close(sess.exited)
		defer close(sess.lines)
		rerr := eachLine(stdout, 32<<20, func(b []byte) bool {
			line := strings.TrimRight(string(b), "\r\n")
			select {
			case sess.lines <- line:
				return true
			case <-sess.done:
				return false
			}
		})
		_, _ = io.Copy(io.Discard, stdout)
		waitErr := cmd.Wait()
		if rerr != nil {
			sess.readErr <- rerr
		} else {
			sess.readErr <- waitErr
		}
	}()

	// 等 ready 帧（最多 20 秒），再开启 delta 过滤并取一次 sessionId
	readyTimer := time.NewTimer(20 * time.Second)
	defer readyTimer.Stop()
	for {
		select {
		case line, ok := <-sess.lines:
			if !ok {
				_ = sess.Close()
				return nil, fmt.Errorf("omp rpc 启动失败: %s", oneLine(sess.stderr.String(), 200))
			}
			var hdr struct {
				Type string `json:"type"`
			}
			if json.Unmarshal([]byte(line), &hdr) == nil && hdr.Type == "ready" {
				_ = sess.writeLine(ctx, map[string]any{"id": "init-filter", "type": "set_event_filter", "events": nil, "messageUpdates": "delta"})
				_ = sess.writeLine(ctx, map[string]any{"id": "init-state", "type": "get_state"})
				return sess, nil
			}
		case <-readyTimer.C:
			_ = sess.Close()
			return nil, errors.New("等待 omp rpc ready 超时")
		case <-ctx.Done():
			_ = sess.Close()
			return nil, ctx.Err()
		}
	}
}

func (o *ompRpcSession) SessionID() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.sid
}

func (o *ompRpcSession) WorkDir() string { return o.opts.WorkDir }

func (o *ompRpcSession) Alive() bool {
	o.mu.Lock()
	closed := o.closed
	o.mu.Unlock()
	if closed {
		return false
	}
	select {
	case <-o.exited:
		return false
	default:
		return true
	}
}

func (o *ompRpcSession) writeLine(ctx context.Context, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	o.mu.Lock()
	closed := o.closed
	o.mu.Unlock()
	if closed {
		return errors.New("omp rpc 会话已关闭")
	}
	payload := append(raw, '\n')
	errCh := make(chan error, 1)
	go func() {
		o.writeMu.Lock()
		defer o.writeMu.Unlock()
		o.mu.Lock()
		isClosed := o.closed
		o.mu.Unlock()
		if isClosed {
			errCh <- errors.New("omp rpc 会话已关闭")
			return
		}
		_, werr := o.stdin.Write(payload)
		errCh <- werr
	}()
	select {
	case werr := <-errCh:
		return werr
	case <-ctx.Done():
		_ = o.Close()
		return ctx.Err()
	case <-o.done:
		return errors.New("omp rpc 会话已关闭")
	}
}

// ompPickApprovalChoice 从 OMP approvalChoiceLabels 生成的选项列表里挑出与 allow/permanent 对应的精确文案
func ompPickApprovalChoice(options []string, allow, permanent bool) (value string, ok bool) {
	if !allow {
		for _, opt := range options {
			if strings.EqualFold(strings.TrimSpace(opt), "deny") {
				return opt, true
			}
		}
		return "", false
	}
	if permanent {
		for _, opt := range options {
			low := strings.ToLower(strings.TrimSpace(opt))
			if low == "" || low == "deny" {
				continue
			}
			if strings.Contains(low, "always") || strings.Contains(low, "session") {
				return opt, true
			}
		}
	}
	for _, opt := range options {
		low := strings.ToLower(strings.TrimSpace(opt))
		if low == "approve once" || low == "approve" {
			return opt, true
		}
	}
	for _, opt := range options {
		low := strings.ToLower(strings.TrimSpace(opt))
		if low != "" && low != "deny" && !strings.HasPrefix(low, "cancel") && !strings.HasPrefix(low, "reject") {
			return opt, true
		}
	}
	return "", false
}

var ompReplyWriteTimeout = 5 * time.Second

// handleExtensionUIRequest 处理 OMP RPC 下发的 extension_ui_request（审批桥接 OnPermission，只读角色自动拒绝，其余弹窗及时取消防止挂死）
func (o *ompRpcSession) handleExtensionUIRequest(ctx context.Context, rawLine string) {
	var req struct {
		ID           string   `json:"id"`
		Method       string   `json:"method"`
		Title        string   `json:"title"`
		Message      string   `json:"message"`
		Options      []string `json:"options"`
		Approval     bool     `json:"approval"`
		ToolCallID   string   `json:"toolCallId"`
		PlanFilePath string   `json:"planFilePath"`
	}
	if json.Unmarshal([]byte(rawLine), &req) != nil || req.ID == "" {
		return
	}
	switch req.Method {
	case "notify", "setStatus", "setWidget", "setTitle", "set_editor_text", "open_url", "cancel":
		// 单向通知帧，无需回复
		return
	}

	// 写回复超时必须在拿到人工决定后才开始计时，绝不能覆盖等待人工点击审批卡片的时间（否则 >5s 即误杀 RPC 会话）
	writeReply := func(payload map[string]any) {
		writeCtx, cancel := context.WithTimeout(context.Background(), ompReplyWriteTimeout)
		defer cancel()
		_ = o.writeLine(writeCtx, payload)
	}
	sendCancel := func() {
		writeReply(map[string]any{
			"type":      "extension_ui_response",
			"id":        req.ID,
			"cancelled": true,
		})
	}
	sendDecision := func(allow, permanent bool) {
		if req.Method == "confirm" {
			writeReply(map[string]any{
				"type":      "extension_ui_response",
				"id":        req.ID,
				"confirmed": allow,
			})
			return
		}
		if val, ok := ompPickApprovalChoice(req.Options, allow, permanent); ok {
			writeReply(map[string]any{
				"type":  "extension_ui_response",
				"id":    req.ID,
				"value": val,
			})
			return
		}
		sendCancel()
	}

	isApproval := (req.Method == "select" && req.Approval) || req.Method == "confirm"
	if !isApproval {
		sendCancel()
		return
	}
	if isOmpReadOnly(o.opts) || o.opts.CB.OnPermission == nil {
		sendDecision(false, false)
		return
	}

	perm := WorkflowPermissionReq{
		ID:        "perm-" + randHexStr(8),
		TaskID:    o.opts.TaskID,
		UnitID:    o.opts.UnitID,
		RunID:     o.opts.RunID,
		Role:      o.opts.Role,
		Agent:     agentOmp,
		Tool:      cmp.Or(req.ToolCallID, oneLine(req.Title, 64), "omp"),
		Summary:   oneLine(cmp.Or(req.Title, req.Message), 180),
		Detail:    json.RawMessage(rawLine),
		CreatedAt: time.Now().UnixMilli(),
	}
	ansCh := make(chan struct {
		allow     bool
		permanent bool
	}, 1)
	o.opts.CB.OnPermission(perm, func(allow bool, permanent bool, _ string) {
		select {
		case ansCh <- struct {
			allow     bool
			permanent bool
		}{allow, permanent}:
		default:
		}
	})
	select {
	case ans := <-ansCh:
		sendDecision(ans.allow, ans.permanent)
	case <-ctx.Done():
		sendDecision(false, false)
	case <-o.done:
		return
	}
}

func (o *ompRpcSession) SendTurn(ctx context.Context, text string) (StreamTurnResult, error) {
	if err := acquireTurnSem(ctx, o.turnSem, o.done); err != nil {
		return StreamTurnResult{}, err
	}
	defer func() { <-o.turnSem }()

	o.mu.Lock()
	o.seq++
	cmdID := fmt.Sprintf("prompt-%d", o.seq)
	o.mu.Unlock()

	if err := o.writeLine(ctx, map[string]any{"id": cmdID, "type": "prompt", "message": text}); err != nil {
		return StreamTurnResult{}, err
	}
	if o.opts.CB.OnActivity != nil {
		o.opts.CB.OnActivity("思考中")
	}

	var res StreamTurnResult
	var textBuf strings.Builder
	streamMsgID := ""
	flushDelta := func() {
		if streamMsgID != "" && o.opts.CB.OnMsgDone != nil {
			o.opts.CB.OnMsgDone(streamMsgID)
		}
		streamMsgID = ""
	}

	for {
		select {
		case <-ctx.Done():
			_ = o.Interrupt()
			_ = o.Close()
			flushDelta()
			res.SessionID = o.SessionID()
			res.IsError = true
			res.Error = ctx.Err().Error()
			return res, ctx.Err()
		case <-o.done:
			flushDelta()
			res.SessionID = o.SessionID()
			res.IsError = true
			res.Error = "omp rpc 会话已关闭"
			return res, errors.New(res.Error)
		case line, ok := <-o.lines:
			if !ok {
				flushDelta()
				var waitErr error
				select {
				case waitErr = <-o.readErr:
				default:
				}
				// 未收到对应 cmdID 的权威 prompt_result 前进程即退出：一律视为异常终止（保留已收文本供排障）
				if res.Text == "" {
					res.Text = strings.TrimSpace(textBuf.String())
				}
				res.SessionID = o.SessionID()
				res.IsError = true
				res.Error = fmt.Sprintf("omp rpc 意外退出: %v (%s)", waitErr, oneLine(o.stderr.String(), 200))
				return res, errors.New(res.Error)
			}
			var env struct {
				Type                  string          `json:"type"`
				ID                    string          `json:"id"`
				Command               string          `json:"command"`
				Success               bool            `json:"success"`
				Status                string          `json:"status"`
				Error                 json.RawMessage `json:"error"`
				Data                  json.RawMessage `json:"data"`
				ToolCallID            string          `json:"toolCallId"`
				ToolName              string          `json:"toolName"`
				Args                  json.RawMessage `json:"args"`
				Result                json.RawMessage `json:"result"`
				IsError               bool            `json:"isError"`
				Message               json.RawMessage `json:"message"`
				AssistantMessageEvent json.RawMessage `json:"assistantMessageEvent"`
			}
			if json.Unmarshal([]byte(line), &env) != nil {
				continue
			}
			switch env.Type {
			case "extension_ui_request":
				go o.handleExtensionUIRequest(ctx, line)
			case "response":
				if env.Command == "get_state" && env.Success {
					var st struct {
						SessionID string `json:"sessionId"`
					}
					if json.Unmarshal(env.Data, &st) == nil && st.SessionID != "" {
						o.mu.Lock()
						o.sid = st.SessionID
						o.mu.Unlock()
						if o.opts.CB.OnSessionID != nil {
							o.opts.CB.OnSessionID(st.SessionID)
						}
					}
				}
				if env.ID == cmdID {
					if !env.Success {
						flushDelta()
						res.IsError = true
						res.Error = cmp.Or(ompErrorText(env.Error), "omp prompt 被拒绝")
						res.SessionID = o.SessionID()
						return res, errors.New(res.Error)
					}
					// 本地斜杠命令等不触发 agent 执行的 prompt 会在 response.data 里显式返回 agentInvoked: false
					var rd struct {
						AgentInvoked *bool `json:"agentInvoked"`
					}
					if json.Unmarshal(env.Data, &rd) == nil && rd.AgentInvoked != nil && !*rd.AgentInvoked {
						flushDelta()
						if res.Text == "" {
							res.Text = strings.TrimSpace(textBuf.String())
						}
						res.SessionID = o.SessionID()
						if res.ActualModel == "" {
							o.mu.Lock()
							res.ActualModel = o.model
							o.mu.Unlock()
						}
						return res, nil
					}
				}
			case "message_update":
				var ev struct {
					Type  string `json:"type"`
					Delta string `json:"delta"`
				}
				if json.Unmarshal(env.AssistantMessageEvent, &ev) != nil {
					continue
				}
				switch ev.Type {
				case "text_delta":
					if ev.Delta != "" {
						textBuf.WriteString(ev.Delta)
						if streamMsgID == "" {
							streamMsgID = "m-" + randHexStr(6)
							if o.opts.CB.OnMsg != nil {
								o.opts.CB.OnMsg(WorkflowMsg{ID: streamMsgID, Role: "assistant", Author: o.opts.Role, Agent: agentOmp, Text: ev.Delta, Streaming: true, At: time.Now().UnixMilli()})
							}
						} else if o.opts.CB.OnDelta != nil {
							o.opts.CB.OnDelta(streamMsgID, ev.Delta)
						}
						if o.opts.CB.OnActivity != nil {
							o.opts.CB.OnActivity("回复中")
						}
					}
				case "thinking_delta":
					if o.opts.CB.OnActivity != nil {
						o.opts.CB.OnActivity("思考中")
					}
				}
			case "tool_execution_start":
				flushDelta()
				name, input := ompTool(env.ToolName, env.Args)
				if o.opts.CB.OnActivity != nil {
					o.opts.CB.OnActivity(formatToolActivity(name, string(input), o.opts.WorkDir))
				}
				if o.opts.CB.OnMsg != nil {
					o.opts.CB.OnMsg(WorkflowMsg{
						ID: "t-" + cmp.Or(env.ToolCallID, randHexStr(6)), Role: "tool", Author: o.opts.Role, Agent: agentOmp,
						ToolName: name, Text: clip(string(input), 4000), At: time.Now().UnixMilli(),
					})
				}
			case "tool_execution_end":
				if o.opts.CB.OnMsg != nil {
					o.opts.CB.OnMsg(WorkflowMsg{
						ID: "tr-" + cmp.Or(env.ToolCallID, randHexStr(6)), Role: "tool", Author: o.opts.Role, Agent: agentOmp,
						ToolName: env.ToolName, Text: clip(ompExtractContentText(env.Result), 4000), IsError: env.IsError, At: time.Now().UnixMilli(),
					})
				}
			case "message_end":
				flushDelta()
				var msg struct {
					Role         string          `json:"role"`
					Provider     string          `json:"provider"`
					Model        string          `json:"model"`
					StopReason   string          `json:"stopReason"`
					ErrorMessage string          `json:"errorMessage"`
					Content      json.RawMessage `json:"content"`
				}
				if json.Unmarshal(env.Message, &msg) == nil && msg.Role == "assistant" {
					if m := ompFormatProviderModel(msg.Provider, msg.Model); m != "" {
						o.mu.Lock()
						o.model = m
						o.mu.Unlock()
						res.ActualModel = m
					}
					if msg.StopReason == "error" || msg.ErrorMessage != "" {
						res.IsError = true
						res.Error = cmp.Or(msg.ErrorMessage, "omp 执行出错")
					} else {
						res.IsError = false
						res.Error = ""
					}
					if t := ompExtractContentText(msg.Content); t != "" {
						res.Text = t
					}
				}
			case "agent_end":
				// 正常回合会先发 agent_end 再发带 id 的 prompt_result：绝不能在 agent_end 提前返回，否则下一轮会读到残余 prompt_result 错位
				flushDelta()
			case "prompt_result":
				if env.ID != cmdID {
					continue
				}
				flushDelta()
				errMsg := ompErrorText(env.Error)
				if env.Status == "error" || env.Status == "aborted" || errMsg != "" {
					res.IsError = true
					res.Error = cmp.Or(errMsg, res.Error, "omp prompt "+cmp.Or(env.Status, "error"))
				}
				if res.Text == "" {
					res.Text = strings.TrimSpace(textBuf.String())
				}
				res.SessionID = o.SessionID()
				if res.ActualModel == "" {
					o.mu.Lock()
					res.ActualModel = o.model
					o.mu.Unlock()
				}
				if res.IsError {
					return res, errors.New(cmp.Or(res.Error, "omp 执行出错"))
				}
				return res, nil
			}
		}
	}
}

func (o *ompRpcSession) Interrupt() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return o.writeLine(ctx, map[string]any{"type": "abort"})
}

func (o *ompRpcSession) Close() error {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil
	}
	o.closed = true
	close(o.done)
	o.mu.Unlock()
	_ = o.stdin.Close()
	terminateStreamProc(o.cmd, o.exited)
	return nil
}

func ompExtractContentText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	// AgentToolResult: {"content": [...]}
	var obj struct {
		Content json.RawMessage `json:"content"`
		Text    string          `json:"text"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if obj.Text != "" {
			return obj.Text
		}
		if len(obj.Content) > 0 {
			raw = obj.Content
		}
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if (b.Type == "text" || b.Type == "") && b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return string(raw)
}

func runOmpHeadlessJSON(ctx context.Context, s *Server, bin string, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{
		"--mode", "json",
		"--print",
		"--no-session",
		"--no-ui",
		"--tools", "read,grep,find,ls",
	}
	if opts.Endpoint.Model != "" && opts.Endpoint.Model != "default" {
		args = append(args, "--model", opts.Endpoint.Model)
	}
	if opts.Endpoint.Effort != "" {
		args = append(args, "--thinking", opts.Endpoint.Effort)
	}
	var schemaFile string
	if strings.TrimSpace(opts.Schema) != "" {
		f, err := os.CreateTemp("", "rcweb-omp-schema-*.json")
		if err != nil {
			return HeadlessReviewOutput{}, err
		}
		schemaFile = f.Name()
		defer os.Remove(schemaFile)
		_, _ = f.WriteString(opts.Schema)
		_ = f.Close()
		args = append(args, "--output-schema", schemaFile)
	}

	cmd := exec.CommandContext(rctx, bin, args...)
	cmd.Dir = opts.WorkDir
	cmd.Env = cleanAgentChildEnv(s, agentOmp)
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
		return HeadlessReviewOutput{RawLog: rawOut + "\n" + rawErr}, headlessRunErr("omp", ctx, rctx, timeout, err, rawErr)
	}

	var lastText, actualModel, terminalErr string
	for _, line := range strings.Split(rawOut, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev struct {
			Type    string          `json:"type"`
			Status  string          `json:"status"`
			Error   json.RawMessage `json:"error"`
			Message *struct {
				Role         string          `json:"role"`
				Provider     string          `json:"provider"`
				Model        string          `json:"model"`
				StopReason   string          `json:"stopReason"`
				ErrorMessage string          `json:"errorMessage"`
				Content      json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "message_end":
			if ev.Message != nil && ev.Message.Role == "assistant" {
				if m := ompFormatProviderModel(ev.Message.Provider, ev.Message.Model); m != "" {
					actualModel = m
				}
				if ev.Message.StopReason == "error" || ev.Message.ErrorMessage != "" {
					terminalErr = cmp.Or(ev.Message.ErrorMessage, "omp 执行出错")
				} else {
					terminalErr = ""
				}
				if t := ompExtractContentText(ev.Message.Content); t != "" {
					lastText = t
				}
			}
		case "error":
			terminalErr = cmp.Or(ompErrorText(ev.Error), "omp 执行出错")
		case "prompt_result":
			if ev.Status == "error" || ev.Status == "aborted" || ompErrorText(ev.Error) != "" {
				terminalErr = cmp.Or(ompErrorText(ev.Error), terminalErr, "omp prompt "+cmp.Or(ev.Status, "error"))
			}
		}
	}
	if terminalErr != "" {
		return HeadlessReviewOutput{RawLog: rawOut}, fmt.Errorf("omp 审查报错: %s", oneLine(terminalErr, 200))
	}
	so := extractLastJSONObject(lastText)
	if !isNonEmptyJSONObject(so) {
		return HeadlessReviewOutput{RawLog: rawOut}, errors.New("omp 未返回合法非空 JSON 审查结果")
	}
	return HeadlessReviewOutput{
		RawLog:           rawOut,
		StructuredOutput: so,
		ActualModel:      cmp.Or(actualModel, opts.Endpoint.Model),
	}, nil
}

// ============================================================================
// 2. OpenCode 原生 JSONL 流（opencode run --standalone --format json --thinking）与无头审查
// ============================================================================

type opencodeStreamSession struct {
	s       *Server
	bin     string
	opts    StreamStartOpts
	mu      sync.Mutex
	sid     string
	closed  bool
	turnSem chan struct{}
	done    chan struct{}
	curCmd  *exec.Cmd
	curExit chan struct{}
}

func startOpencodeStreamSession(_ context.Context, s *Server, bin string, opts StreamStartOpts) (*opencodeStreamSession, error) {
	return &opencodeStreamSession{
		s:       s,
		bin:     bin,
		opts:    opts,
		sid:     opts.ResumeID,
		turnSem: make(chan struct{}, 1),
		done:    make(chan struct{}),
	}, nil
}

func (oc *opencodeStreamSession) SessionID() string {
	oc.mu.Lock()
	defer oc.mu.Unlock()
	return oc.sid
}

func (oc *opencodeStreamSession) WorkDir() string { return oc.opts.WorkDir }

func (oc *opencodeStreamSession) Alive() bool {
	oc.mu.Lock()
	defer oc.mu.Unlock()
	return !oc.closed
}

func opencodeModelArg(model, effort string) string {
	m := strings.TrimSpace(model)
	if m == "" || m == "default" {
		return ""
	}
	if e := strings.TrimSpace(effort); e != "" && !strings.Contains(m, "#") {
		return m + "#" + e
	}
	return m
}

// opencodeWorkflowModelArg 在用户仅指定 effort（模型为默认）时仅按权威默认模型（model.json recent[0]）拼 #variant，
// 绝不用任意模型目录首项冒充默认模型，也绝不静默丢弃用户显式配置的 effort。
func opencodeWorkflowModelArg(s *Server, model, effort string) (string, error) {
	m := strings.TrimSpace(model)
	e := strings.TrimSpace(effort)
	if m == "" || m == "default" {
		if e == "" {
			return "", nil
		}
		if s != nil {
			if resolved, _, ok := s.opencodeAuthoritativeDefault(); ok && resolved != "" {
				m = resolved
			}
		}
		if m == "" || m == "default" {
			return "", fmt.Errorf("OpenCode 未配置具体模型且 model.json 中无权威默认模型，无法应用 effort=%q", e)
		}
	}
	if e != "" && !strings.Contains(m, "#") {
		return m + "#" + e, nil
	}
	return m, nil
}

func opencodeStreamContentText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func (oc *opencodeStreamSession) SendTurn(ctx context.Context, text string) (StreamTurnResult, error) {
	if err := acquireTurnSem(ctx, oc.turnSem, oc.done); err != nil {
		return StreamTurnResult{}, err
	}
	defer func() { <-oc.turnSem }()

	oc.mu.Lock()
	if oc.closed {
		oc.mu.Unlock()
		return StreamTurnResult{}, errors.New("opencode 流式会话已关闭")
	}
	oc.mu.Unlock()

	if err := oc.s.agentEnvErr(agentOpencode); err != nil {
		return StreamTurnResult{SessionID: oc.SessionID(), IsError: true, Error: err.Error()}, err
	}
	modelArg, err := opencodeWorkflowModelArg(oc.s, oc.opts.Endpoint.Model, oc.opts.Endpoint.Effort)
	if err != nil {
		return StreamTurnResult{SessionID: oc.SessionID(), IsError: true, Error: err.Error()}, err
	}

	// --standalone 使用独立私有服务，确保暂停/取消/超时终止进程组时立即中断代理，不让后台常驻服务继续改 worktree
	args := []string{"run", "--standalone", "--format", "json", "--thinking"}
	if sid := oc.SessionID(); sid != "" {
		args = append(args, "--session", sid)
	}
	if modelArg != "" {
		args = append(args, "-m", modelArg)
	}
	switch oc.opts.Endpoint.PermissionMode {
	case "plan":
		args = append(args, "--agent", "plan")
	case "auto":
		args = append(args, "--agent", "build", "--auto")
	default:
		args = append(args, "--agent", "build")
	}

	cmd := exec.CommandContext(ctx, oc.bin, args...)
	cmd.Dir = oc.opts.WorkDir
	cmd.Env = cleanAgentChildEnv(oc.s, agentOpencode)
	cmd.Stdin = strings.NewReader(validPromptUTF8(text))
	configureProcGroupCancel(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return StreamTurnResult{}, err
	}
	errBuf := newLimitedBuffer(256 << 10)
	cmd.Stderr = errBuf
	if err := cmd.Start(); err != nil {
		return StreamTurnResult{}, fmt.Errorf("启动 %s 失败: %w", oc.bin, err)
	}
	exited := make(chan struct{})
	oc.mu.Lock()
	if oc.closed {
		oc.mu.Unlock()
		go func() {
			_, _ = io.Copy(io.Discard, stdout)
			_ = cmd.Wait()
			close(exited)
		}()
		terminateStreamProc(cmd, exited)
		return StreamTurnResult{SessionID: oc.SessionID(), IsError: true, Error: "opencode 流式会话已关闭"}, errors.New("opencode 流式会话已关闭")
	}
	oc.curCmd, oc.curExit = cmd, exited
	oc.mu.Unlock()
	defer func() {
		oc.mu.Lock()
		if oc.curCmd == cmd {
			oc.curCmd, oc.curExit = nil, nil
		}
		oc.mu.Unlock()
	}()

	if oc.opts.CB.OnActivity != nil {
		oc.opts.CB.OnActivity("思考中")
	}

	var res StreamTurnResult
	var textParts []string
	readErr := eachLine(stdout, 32<<20, func(b []byte) bool {
		line := strings.TrimSpace(string(b))
		if line == "" {
			return true
		}
		var ev struct {
			Type      string          `json:"type"`
			SessionID string          `json:"sessionID"`
			Part      json.RawMessage `json:"part"`
			Error     json.RawMessage `json:"error"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			return true
		}
		if ev.SessionID != "" {
			oc.mu.Lock()
			changed := oc.sid != ev.SessionID
			oc.sid = ev.SessionID
			oc.mu.Unlock()
			if changed && oc.opts.CB.OnSessionID != nil {
				oc.opts.CB.OnSessionID(ev.SessionID)
			}
		}
		switch ev.Type {
		case "reasoning":
			if oc.opts.CB.OnActivity != nil {
				oc.opts.CB.OnActivity("思考中")
			}
		case "text":
			var p struct {
				ID   string `json:"id"`
				Text string `json:"text"`
			}
			if json.Unmarshal(ev.Part, &p) == nil && p.Text != "" {
				textParts = append(textParts, p.Text)
				if oc.opts.CB.OnActivity != nil {
					oc.opts.CB.OnActivity("回复中")
				}
				if oc.opts.CB.OnMsg != nil {
					oc.opts.CB.OnMsg(WorkflowMsg{
						ID: "m-" + cmp.Or(p.ID, randHexStr(6)), Role: "assistant", Author: oc.opts.Role, Agent: agentOpencode,
						Text: p.Text, At: time.Now().UnixMilli(),
					})
				}
			}
		case "tool_use":
			var p struct {
				ID    string `json:"id"`
				Tool  string `json:"tool"`
				Name  string `json:"name"`
				State struct {
					Status  string          `json:"status"`
					Input   json.RawMessage `json:"input"`
					Output  string          `json:"output"`
					Content json.RawMessage `json:"content"`
					Error   json.RawMessage `json:"error"`
				} `json:"state"`
			}
			if json.Unmarshal(ev.Part, &p) == nil {
				name, input := opencodeTool(cmp.Or(p.Tool, p.Name), p.State.Input)
				if oc.opts.CB.OnActivity != nil {
					oc.opts.CB.OnActivity(formatToolActivity(name, string(input), oc.opts.WorkDir))
				}
				if oc.opts.CB.OnMsg != nil {
					callID := cmp.Or(p.ID, randHexStr(6))
					oc.opts.CB.OnMsg(WorkflowMsg{
						ID: "t-" + callID, Role: "tool", Author: oc.opts.Role, Agent: agentOpencode,
						ToolName: name, Text: clip(string(input), 4000), At: time.Now().UnixMilli(),
					})
					if outText := cmp.Or(p.State.Output, opencodeStreamContentText(p.State.Content), jsonText(p.State.Error)); outText != "" {
						oc.opts.CB.OnMsg(WorkflowMsg{
							ID: "tr-" + callID, Role: "tool", Author: oc.opts.Role, Agent: agentOpencode,
							ToolName: name, Text: clip(outText, 4000), IsError: p.State.Status == "error", At: time.Now().UnixMilli(),
						})
					}
				}
			}
		case "error":
			res.IsError = true
			res.Error = cmp.Or(strings.TrimSpace(jsonText(ev.Error)), "opencode 执行出错")
		}
		return true
	})
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	close(exited)
	res.SessionID = oc.SessionID()
	res.ActualModel = cmp.Or(oc.opts.Endpoint.Model, strings.Split(modelArg, "#")[0])
	res.Text = strings.TrimSpace(strings.Join(textParts, "\n"))
	if waitErr != nil {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if res.Error == "" {
			res.Error = fmt.Sprintf("opencode 退出失败: %v (%s)", waitErr, oneLine(errBuf.String(), 200))
		}
		res.IsError = true
		return res, errors.New(res.Error)
	}
	if readErr != nil {
		res.IsError = true
		res.Error = fmt.Sprintf("读取 opencode 输出失败: %v", readErr)
		return res, errors.New(res.Error)
	}
	if res.IsError {
		return res, errors.New(cmp.Or(res.Error, "opencode 执行出错"))
	}
	return res, nil
}

func (oc *opencodeStreamSession) Interrupt() error {
	oc.mu.Lock()
	cmd, exited := oc.curCmd, oc.curExit
	oc.mu.Unlock()
	if cmd != nil && exited != nil {
		terminateStreamProc(cmd, exited)
	}
	return nil
}

func (oc *opencodeStreamSession) Close() error {
	oc.mu.Lock()
	if oc.closed {
		oc.mu.Unlock()
		return nil
	}
	oc.closed = true
	close(oc.done)
	cmd, exited := oc.curCmd, oc.curExit
	oc.mu.Unlock()
	if cmd != nil && exited != nil {
		terminateStreamProc(cmd, exited)
	}
	return nil
}

var (
	// OpenCode 无头审查默认静默超时：连续 5 分钟无任何事件/错误输出即判定卡死，提前终止进程组释放并发槽位（仍受总硬上限约束）。
	opencodeHeadlessIdleTimeout = 5 * time.Minute
	// OpenCode standalone 进程在发出 step_finish(reason="stop") 且已拿到合法 JSON 后的最大收尾宽限期，防止私有 server 挂住不退出。
	opencodePostStopGrace = 15 * time.Second
)

const opencodeHeadlessReadOnlyNote = "\n\n---\n[只读无头审查约束] 当前为非交互只读代码审查：严禁修改或新建任何文件（含 plan 目录），严禁运行完整构建或测试套件（如 go test / cargo test / npm test / pytest）及任何交互式或耗时命令；请仅使用只读工具核查代码与已提供的 diff/测试日志，不要向用户提问。\n"

// wfHeadTailLog 保留日志头部与尾部（防止 opencode read 双份回显超过 4MB 时截断末尾的最终 JSON 结论与错误）。
type wfHeadTailLog struct {
	mu       sync.Mutex
	headMax  int
	tailMax  int
	head     bytes.Buffer
	tail     []byte
	dropped  int
	overflow bool
}

func newWfHeadTailLog(headMax, tailMax int) *wfHeadTailLog {
	return &wfHeadTailLog{headMax: headMax, tailMax: tailMax}
}

func (l *wfHeadTailLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	orig := len(p)
	if !l.overflow {
		rem := l.headMax - l.head.Len()
		if len(p) <= rem {
			l.head.Write(p)
			return orig, nil
		}
		if rem > 0 {
			l.head.Write(p[:rem])
			p = p[rem:]
		}
		l.overflow = true
	}
	if l.tailMax <= 0 {
		l.dropped += len(p)
		return orig, nil
	}
	if len(p) >= l.tailMax {
		l.dropped += len(l.tail) + (len(p) - l.tailMax)
		l.tail = append(l.tail[:0], p[len(p)-l.tailMax:]...)
		return orig, nil
	}
	need := len(l.tail) + len(p) - l.tailMax
	if need > 0 {
		l.dropped += need
		copy(l.tail, l.tail[need:])
		l.tail = l.tail[:len(l.tail)-need]
	}
	l.tail = append(l.tail, p...)
	return orig, nil
}

func (l *wfHeadTailLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.overflow {
		return l.head.String()
	}
	var sb strings.Builder
	sb.Write(l.head.Bytes())
	fmt.Fprintf(&sb, "\n... [omitted %d bytes in middle of opencode log] ...\n", l.dropped)
	sb.Write(l.tail)
	return sb.String()
}

type wfActivityWriter struct {
	dst  io.Writer
	last *atomic.Int64
}

func (w wfActivityWriter) Write(p []byte) (int, error) {
	if len(p) > 0 && w.last != nil {
		w.last.Store(time.Now().UnixNano())
	}
	return w.dst.Write(p)
}

func runOpencodeHeadlessJSON(ctx context.Context, s *Server, bin string, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := s.agentEnvErr(agentOpencode); err != nil {
		return HeadlessReviewOutput{}, err
	}
	modelArg, err := opencodeWorkflowModelArg(s, opts.Endpoint.Model, opts.Endpoint.Effort)
	if err != nil {
		return HeadlessReviewOutput{}, err
	}

	prompt := opts.Prompt + opencodeHeadlessReadOnlyNote
	if strings.TrimSpace(opts.Schema) != "" {
		prompt += "\nSTRICT OUTPUT REQUIREMENT: Reply ONLY with a single valid JSON object matching this JSON Schema (no markdown fences or commentary outside JSON):\n" + opts.Schema + "\n"
	}
	args := []string{"run", "--standalone", "--format", "json", "--archived", "--agent", "plan"}
	if modelArg != "" {
		args = append(args, "-m", modelArg)
	}

	cmd := exec.CommandContext(rctx, bin, args...)
	cmd.Dir = opts.WorkDir
	cmd.Env = cleanAgentChildEnv(s, agentOpencode)
	cmd.Stdin = strings.NewReader(prompt)
	configureProcGroupCancel(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return HeadlessReviewOutput{}, err
	}
	var lastAct atomic.Int64
	lastAct.Store(time.Now().UnixNano())
	errBuf := newLimitedBuffer(512 << 10)
	cmd.Stderr = wfActivityWriter{dst: errBuf, last: &lastAct}
	if err := cmd.Start(); err != nil {
		return HeadlessReviewOutput{}, fmt.Errorf("启动 opencode 失败: %w", err)
	}

	idleLim := opencodeHeadlessIdleTimeout
	if idleLim <= 0 || idleLim > timeout {
		idleLim = timeout
	}
	postStopGrace := opencodePostStopGrace
	if postStopGrace <= 0 {
		postStopGrace = 15 * time.Second
	}

	var (
		idleTimedOut atomic.Bool
		gracefulStop atomic.Bool
		stopSeen     atomic.Bool
		stopAt       atomic.Int64
		hasValidJSON atomic.Bool
		hasErrEvent  atomic.Bool
		watchDone    = make(chan struct{})
	)
	go func() {
		tick := idleLim / 4
		if postStopGrace/2 > 0 && postStopGrace/2 < tick {
			tick = postStopGrace / 2
		}
		if tick > 2*time.Second {
			tick = 2 * time.Second
		}
		if tick < 20*time.Millisecond {
			tick = 20 * time.Millisecond
		}
		ticker := time.NewTicker(tick)
		defer ticker.Stop()
		for {
			select {
			case <-watchDone:
				return
			case <-rctx.Done():
				return
			case now := <-ticker.C:
				if stopSeen.Load() && hasValidJSON.Load() && !hasErrEvent.Load() {
					if sa := stopAt.Load(); sa > 0 && now.Sub(time.Unix(0, sa)) >= postStopGrace {
						gracefulStop.Store(true)
						cancel()
						return
					}
				}
				if la := lastAct.Load(); la > 0 && now.Sub(time.Unix(0, la)) >= idleLim {
					idleTimedOut.Store(true)
					cancel()
					return
				}
			}
		}
	}()

	rawLog := newWfHeadTailLog(512<<10, 1536<<10)
	var texts []string
	var errMsg string
	readErr := eachLine(stdout, 32<<20, func(b []byte) bool {
		lastAct.Store(time.Now().UnixNano())
		_, _ = rawLog.Write(b)
		_, _ = rawLog.Write([]byte{'\n'})
		line := strings.TrimSpace(string(b))
		if line == "" {
			return true
		}
		var ev struct {
			Type  string          `json:"type"`
			Part  json.RawMessage `json:"part"`
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			return true
		}
		switch ev.Type {
		case "step_start":
			stopSeen.Store(false)
			stopAt.Store(0)
		case "text":
			var p struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(ev.Part, &p) == nil && p.Text != "" {
				texts = append(texts, p.Text)
				if isNonEmptyJSONObject(extractLastJSONObject(strings.Join(texts, "\n"))) {
					hasValidJSON.Store(true)
				}
			}
		case "step_finish":
			var p struct {
				Reason string `json:"reason"`
			}
			if json.Unmarshal(ev.Part, &p) == nil && p.Reason == "stop" {
				stopAt.Store(time.Now().UnixNano())
				stopSeen.Store(true)
			}
		case "error":
			errMsg = cmp.Or(strings.TrimSpace(jsonText(ev.Error)), "opencode 执行出错")
			hasErrEvent.Store(true)
		}
		return true
	})
	close(watchDone)
	waitErr := cmd.Wait()
	rawOut := rawLog.String()
	rawErr := errBuf.String()

	if gracefulStop.Load() && errMsg == "" {
		joined := strings.TrimSpace(strings.Join(texts, "\n"))
		if so := extractLastJSONObject(joined); isNonEmptyJSONObject(so) {
			return HeadlessReviewOutput{
				RawLog:           rawOut,
				StructuredOutput: so,
				ActualModel:      cmp.Or(opts.Endpoint.Model, strings.Split(modelArg, "#")[0]),
			}, nil
		}
	}
	if idleTimedOut.Load() && ctx.Err() == nil {
		return HeadlessReviewOutput{RawLog: rawOut + "\n" + rawErr}, &headlessTimeoutError{
			msg: fmt.Sprintf("opencode 审查静默超时：连续 %s 无输出已终止", formatCompactDuration(idleLim)),
		}
	}
	if waitErr != nil {
		return HeadlessReviewOutput{RawLog: rawOut + "\n" + rawErr}, headlessRunErr("opencode", ctx, rctx, timeout, waitErr, rawErr)
	}
	if readErr != nil && len(texts) == 0 && errMsg == "" {
		return HeadlessReviewOutput{RawLog: rawOut + "\n" + rawErr}, fmt.Errorf("读取 opencode 输出失败: %w", readErr)
	}
	if errMsg != "" {
		return HeadlessReviewOutput{RawLog: rawOut}, fmt.Errorf("opencode 审查报错: %s", oneLine(errMsg, 200))
	}
	joined := strings.TrimSpace(strings.Join(texts, "\n"))
	so := extractLastJSONObject(joined)
	if !isNonEmptyJSONObject(so) {
		return HeadlessReviewOutput{RawLog: rawOut}, errors.New("opencode 未返回合法非空 JSON 审查结果")
	}
	return HeadlessReviewOutput{
		RawLog:           rawOut,
		StructuredOutput: so,
		ActualModel:      cmp.Or(opts.Endpoint.Model, strings.Split(modelArg, "#")[0]),
	}, nil
}
