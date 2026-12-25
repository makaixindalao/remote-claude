package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ============================================================================
// Codex 原生 app-server JSON-RPC 2.0 驱动（零 tmux / 零屏爬 / 零外部桥）
//
// 协议（基于本机 codex-cli 0.178.0 官方 JSON Schema 验证）：
//   启动：codex app-server --listen stdio://
//   握手：initialize → initialized
//   会话：thread/start | thread/resume（归档线程自动 thread/unarchive 后重试）
//   轮次：turn/start（带 model / effort / approvalPolicy / approvalsReviewer / sandboxPolicy）
//         turn/steer（运行中实时插话） / turn/interrupt（中断）
//   服务端通知：宽松解析，覆盖 agentMessage/delta、reasoning/*Delta、item/started & completed、
//         thread/tokenUsage/updated、account/rateLimits/updated、thread/name/updated、
//         serverRequest/resolved、turn/completed（走独立可靠通道防丢帧）
//   反向请求：commandExecution/requestApproval、fileChange/requestApproval、
//         tool/requestUserInput（直连前端 AskUserQuestion 卡片）、permissions/requestApproval；
//         其他未知反向请求一律立即回 -32601，绝不死锁。
// ============================================================================

type codexNativeRPCErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *codexNativeRPCErr) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("codex RPC 错误(%d): %s", e.Code, e.Message)
}

type codexNativeRPCEnv struct {
	JSONRPC string             `json:"jsonrpc,omitempty"`
	ID      json.RawMessage    `json:"id,omitempty"`
	Method  string             `json:"method,omitempty"`
	Params  json.RawMessage    `json:"params,omitempty"`
	Result  json.RawMessage    `json:"result,omitempty"`
	Error   *codexNativeRPCErr `json:"error,omitempty"`
}

type codexNativeDriver struct {
	s        *Server
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stderr   *limitedBuffer
	exitedCh chan struct{}
	cb       nativeCallbacks

	writeMu        sync.Mutex
	mu             sync.Mutex
	closed         bool
	cwd            string
	threadID       string
	turnID         string
	model          string
	effort         string
	mode           string
	pending        map[string]chan codexNativeRPCEnv
	turnDoneCh     chan nativeTurnOutcome
	subs           map[string]*Subagent
	suppressUpdate atomic.Bool
	seq            atomic.Int64
}

type codexPolicySpec struct {
	threadSandbox     string
	turnSandboxPolicy map[string]any
	approvalPolicy    string
	approvalsReviewer string
}

// codexNativePolicies 将 rcweb 的 4 档 Codex 权限预设精确映射为 codex app-server 策略参数。
func codexNativePolicies(mode string) codexPolicySpec {
	switch mode {
	case "full-access":
		return codexPolicySpec{
			threadSandbox:     "danger-full-access",
			turnSandboxPolicy: map[string]any{"type": "dangerFullAccess"},
			approvalPolicy:    "never",
			approvalsReviewer: "user",
		}
	case "read-only":
		return codexPolicySpec{
			threadSandbox:     "read-only",
			turnSandboxPolicy: map[string]any{"type": "readOnly"},
			approvalPolicy:    "on-request",
			approvalsReviewer: "user",
		}
	case "approve-for-me":
		return codexPolicySpec{
			threadSandbox:     "workspace-write",
			turnSandboxPolicy: map[string]any{"type": "workspaceWrite"},
			approvalPolicy:    "on-request",
			approvalsReviewer: "auto_review",
		}
	default: // ask-for-approval
		return codexPolicySpec{
			threadSandbox:     "workspace-write",
			turnSandboxPolicy: map[string]any{"type": "workspaceWrite"},
			approvalPolicy:    "on-request",
			approvalsReviewer: "user",
		}
	}
}

func startCodexNativeDriver(
	ctx context.Context,
	s *Server,
	dir, resume, mode, model, effort string,
	cb nativeCallbacks,
) (*codexNativeDriver, string, string, error) {
	bin := s.agentBin(agentCodex)
	if _, err := exec.LookPath(bin); err != nil {
		return nil, "", "", errors.New("这台机器上没装 codex")
	}

	resolvedModel := ""
	if model != "" && model != "default" {
		if slug, _, _, ok := s.codexResolve(model); ok && slug != "" {
			resolvedModel = slug
		} else {
			resolvedModel = model
		}
	}

	cmd := exec.Command(bin, "app-server", "--listen", "stdio://")
	cmd.Dir = dir
	// 与 term.go 终端接力共享同一套 agentChildEnv（含 CODEX_HOME），避免自定义 RCWEB_CODEX_DIR 分裂
	if s != nil {
		cmd.Env = s.agentChildEnv(agentCodex, "GIT_TERMINAL_PROMPT=0")
	} else {
		cmd.Env = childEnv("GIT_TERMINAL_PROMPT=0")
	}
	setProcGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, "", "", err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", "", err
	}

	d := &codexNativeDriver{
		s:        s,
		cmd:      cmd,
		stdin:    stdin,
		stderr:   newLimitedBuffer(256 << 10),
		exitedCh: make(chan struct{}),
		cb:       cb,
		cwd:      dir,
		threadID: resume,
		model:    resolvedModel,
		effort:   effort,
		mode:     cmp.Or(mode, codexDefaultMode),
		pending:  map[string]chan codexNativeRPCEnv{},
		subs:     map[string]*Subagent{},
	}
	d.suppressUpdate.Store(true)
	cmd.Stderr = d.stderr

	if err := cmd.Start(); err != nil {
		return nil, "", "", fmt.Errorf("启动 codex app-server 失败: %w", err)
	}
	go d.readLoop(stdout)

	// 1. initialize → initialized 握手
	if _, err := d.call(ctx, "initialize", map[string]any{
		"clientInfo": map[string]any{
			"name":    "rcweb",
			"title":   "rcweb",
			"version": cmp.Or(buildID, "dev"),
		},
		"capabilities": map[string]any{
			"experimentalApi": true,
		},
	}); err != nil {
		d.close()
		return nil, "", "", fmt.Errorf("codex app-server 初始化失败: %w", err)
	}
	if err := d.notify("initialized", map[string]any{}); err != nil {
		d.close()
		return nil, "", "", fmt.Errorf("codex initialized 通知失败: %w", err)
	}

	pol := codexNativePolicies(d.mode)

	// 2. 打开或恢复线程
	var res json.RawMessage
	if resume != "" {
		params := map[string]any{
			"threadId":          resume,
			"cwd":               dir,
			"sandbox":           pol.threadSandbox,
			"approvalPolicy":    pol.approvalPolicy,
			"approvalsReviewer": pol.approvalsReviewer,
		}
		if resolvedModel != "" {
			params["model"] = resolvedModel
		}
		res, err = d.call(ctx, "thread/resume", params)
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "archived") {
			// 已归档线程先解档再恢复，并失效索引缓存以便后续 preloadHistory 立即在 sessions/ 找到移回的 rollout
			if _, uerr := d.call(ctx, "thread/unarchive", map[string]any{"threadId": resume}); uerr == nil {
				res, err = d.call(ctx, "thread/resume", params)
				if err == nil {
					d.invalidateCache(s)
				}
			}
		}
		if err != nil {
			d.close()
			return nil, "", "", fmt.Errorf("恢复 Codex 会话失败: %w", err)
		}
	} else {
		params := map[string]any{
			"cwd":               dir,
			"sandbox":           pol.threadSandbox,
			"approvalPolicy":    pol.approvalPolicy,
			"approvalsReviewer": pol.approvalsReviewer,
		}
		if resolvedModel != "" {
			params["model"] = resolvedModel
		}
		res, err = d.call(ctx, "thread/start", params)
		if err != nil {
			d.close()
			return nil, "", "", fmt.Errorf("创建 Codex 会话失败: %w", err)
		}
	}

	var opened struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
		ThreadID        string `json:"threadId"`
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoningEffort"`
	}
	_ = json.Unmarshal(res, &opened)
	tid := cmp.Or(opened.Thread.ID, opened.ThreadID, resume)
	if tid == "" {
		d.close()
		return nil, "", "", errors.New("codex app-server 未返回 threadId")
	}
	d.mu.Lock()
	d.threadID = tid
	if d.model == "" && opened.Model != "" {
		d.model = opened.Model
	}
	if d.effort == "" && opened.ReasoningEffort != "" {
		d.effort = opened.ReasoningEffort
	}
	initModel, initEffort := d.model, d.effort
	d.mu.Unlock()

	return d, initModel, initEffort, nil
}

func (d *codexNativeDriver) agent() string { return agentCodex }
func (d *codexNativeDriver) via() string   { return viaAppServer }

func (d *codexNativeDriver) pid() int {
	if d == nil || d.cmd == nil || d.cmd.Process == nil {
		return 0
	}
	return d.cmd.Process.Pid
}

func (d *codexNativeDriver) alive() bool {
	if d == nil {
		return false
	}
	select {
	case <-d.exitedCh:
		return false
	default:
		return true
	}
}

func (d *codexNativeDriver) exited() <-chan struct{} { return d.exitedCh }
func (d *codexNativeDriver) stderrText() string      { return d.stderr.String() }

func (d *codexNativeDriver) sessionID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.threadID
}

func (d *codexNativeDriver) capabilities() nativeCaps {
	return nativeCaps{
		SupportsSteer:     true,
		SupportsUltracode: false,
		SupportsImage:     true,
	}
}

func (d *codexNativeDriver) setSuppressUpdates(suppress bool) {
	d.suppressUpdate.Store(suppress)
}

func (d *codexNativeDriver) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.stdin == nil {
		return errors.New("codex app-server stdin 已关闭")
	}
	_, err = d.stdin.Write(b)
	return err
}

func (d *codexNativeDriver) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := d.seq.Add(1)
	key := fmt.Sprintf("%d", id)
	ch := make(chan codexNativeRPCEnv, 1)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, errors.New("codex app-server 已关闭")
	}
	d.pending[key] = ch
	d.mu.Unlock()

	if err := d.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}); err != nil {
		d.mu.Lock()
		delete(d.pending, key)
		d.mu.Unlock()
		return nil, err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			detail := oneLine(d.stderr.String(), 240)
			if detail != "" {
				return nil, fmt.Errorf("codex app-server 连接中断: %s", detail)
			}
			return nil, errors.New("codex app-server 连接中断")
		}
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		d.mu.Lock()
		delete(d.pending, key)
		d.mu.Unlock()
		return nil, ctx.Err()
	case <-d.exitedCh:
		d.mu.Lock()
		delete(d.pending, key)
		d.mu.Unlock()
		return nil, errors.New("codex app-server 已退出")
	}
}

func (d *codexNativeDriver) notify(method string, params any) error {
	return d.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (d *codexNativeDriver) readLoop(stdout io.ReadCloser) {
	defer close(d.exitedCh)
	rerr := eachLine(stdout, 32<<20, func(raw []byte) bool {
		line := strings.TrimSpace(string(raw))
		if line == "" || line[0] != '{' {
			return true
		}
		var env codexNativeRPCEnv
		if json.Unmarshal([]byte(line), &env) != nil {
			return true
		}
		// 1. 服务端响应（无 method，有 id）
		if env.Method == "" && len(env.ID) > 0 {
			key := string(bytes.TrimSpace(env.ID))
			d.mu.Lock()
			ch := d.pending[key]
			delete(d.pending, key)
			d.mu.Unlock()
			if ch != nil {
				ch <- env
			}
			return true
		}
		// 2. 服务端发起的反向请求（既有 method 又有 id）
		if env.Method != "" && len(env.ID) > 0 {
			envCopy := env
			envCopy.ID = append(json.RawMessage(nil), env.ID...)
			envCopy.Params = append(json.RawMessage(nil), env.Params...)
			go d.handleServerRequest(envCopy)
			return true
		}
		// 3. 服务端单向通知
		if env.Method != "" {
			d.handleNotification(env.Method, env.Params)
		}
		return true
	})
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := d.cmd.Wait()
	exitErr := waitErr
	if exitErr == nil {
		exitErr = rerr
	}
	msg := "codex app-server 已退出"
	if detail := oneLine(d.stderr.String(), 240); detail != "" {
		msg += ": " + detail
	} else if exitErr != nil {
		msg += ": " + exitErr.Error()
	}

	d.mu.Lock()
	d.closed = true
	for k, ch := range d.pending {
		close(ch)
		delete(d.pending, k)
	}
	if d.turnDoneCh != nil {
		select {
		case d.turnDoneCh <- nativeTurnOutcome{StopReason: "error", ErrorMsg: msg}:
		default:
		}
		d.turnDoneCh = nil
	}
	d.mu.Unlock()
}

func (d *codexNativeDriver) matchesMainThread(tid string) bool {
	if tid == "" {
		return true
	}
	d.mu.Lock()
	mainTID := d.threadID
	d.mu.Unlock()
	return mainTID == "" || strings.EqualFold(tid, mainTID)
}

func (d *codexNativeDriver) handleNotification(method string, params json.RawMessage) {
	// 所有携带 threadId 的服务端通知统一按主线程隔离，绝不让子代理线程事件污染主对话或提前结束主轮次
	var threadScope struct {
		ThreadID string `json:"threadId"`
	}
	_ = json.Unmarshal(params, &threadScope)
	if !d.matchesMainThread(threadScope.ThreadID) {
		return
	}

	// turn/completed 永远必须派发（不受 suppressUpdate 限制），且严格校验 turnId 匹配
	if method == "turn/completed" {
		var p struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID     string `json:"id"`
				Status string `json:"status"` // completed | interrupted | failed
				Error  *struct {
					Message        string          `json:"message"`
					CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
				} `json:"error"`
			} `json:"turn"`
		}
		if json.Unmarshal(params, &p) != nil {
			return
		}
		out := nativeTurnOutcome{StopReason: "end_turn"}
		switch p.Turn.Status {
		case "interrupted":
			out.StopReason = "cancelled"
		case "failed":
			out.StopReason = "error"
			if p.Turn.Error != nil {
				out.ErrorMsg = p.Turn.Error.Message
				out.ErrorKind = codexErrorKind(p.Turn.Error.CodexErrorInfo)
			}
		}
		d.mu.Lock()
		// 严格按 turnId 匹配：不匹配的旧轮次/子轮次终帧一律丢弃，绝不消费当前活跃轮次的 turnDoneCh
		if d.turnID != "" && p.Turn.ID != "" && p.Turn.ID != d.turnID {
			d.mu.Unlock()
			return
		}
		d.turnID = ""
		ch := d.turnDoneCh
		d.turnDoneCh = nil
		d.mu.Unlock()
		if ch != nil {
			select {
			case ch <- out:
			default:
			}
		}
		return
	}

	if d.suppressUpdate.Load() {
		return
	}

	ts := time.Now().UTC().Format(time.RFC3339Nano)

	switch method {
	case "turn/started":
		var p struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if json.Unmarshal(params, &p) == nil && p.Turn.ID != "" {
			d.mu.Lock()
			if d.turnDoneCh != nil {
				d.turnID = p.Turn.ID
			}
			d.mu.Unlock()
		}

	case "item/agentMessage/delta", "item/plan/delta":
		var p struct {
			Delta string `json:"delta"`
		}
		if json.Unmarshal(params, &p) == nil && p.Delta != "" && d.cb.OnTextDelta != nil {
			d.cb.OnTextDelta(p.Delta)
		}

	case "item/reasoning/textDelta", "item/reasoning/summaryTextDelta":
		var p struct {
			Delta string `json:"delta"`
		}
		if json.Unmarshal(params, &p) == nil && p.Delta != "" && d.cb.OnThoughtDelta != nil {
			d.cb.OnThoughtDelta(p.Delta)
		}

	case "item/started":
		var p struct {
			Item json.RawMessage `json:"item"`
		}
		if json.Unmarshal(params, &p) == nil {
			if it, ok := parseCodexItem(p.Item); ok && it.isTool() {
				b := it.toolUse()
				if d.cb.OnToolStart != nil {
					d.cb.OnToolStart(b.ID, b.Name, b.Input, b.Files, ts)
				}
				if it.Type == "collabAgentToolCall" {
					d.noteCodexSubagentStart(b.ID, it.Text, it.Tool)
				}
			}
		}

	case "item/completed":
		var p struct {
			Item json.RawMessage `json:"item"`
		}
		if json.Unmarshal(params, &p) != nil {
			return
		}
		it, ok := parseCodexItem(p.Item)
		if !ok {
			return
		}
		switch it.Type {
		case "userMessage":
			// 已在发送/steer 时本地记录，避免重复显示
		case "agentMessage", "plan":
			if d.cb.OnCompleteText != nil {
				d.cb.OnCompleteText(it.Text, d.currentModel(), ts)
			}
		case "reasoning":
			if d.cb.OnCompleteThought != nil {
				d.cb.OnCompleteThought(it.Text, d.currentModel(), ts)
			}
		case "contextCompaction":
			if d.cb.OnEntry != nil {
				d.cb.OnEntry(noteEntry("上下文已压缩", ts))
			}
		case "enteredReviewMode":
			if d.cb.OnEntry != nil {
				d.cb.OnEntry(noteEntry("进入审查模式", ts))
			}
		case "exitedReviewMode":
			if d.cb.OnEntry != nil {
				d.cb.OnEntry(noteEntry("审查结束", ts))
			}
		default:
			if it.isTool() {
				ub := it.toolUse()
				if d.cb.OnToolStart != nil {
					d.cb.OnToolStart(ub.ID, ub.Name, ub.Input, ub.Files, ts)
				}
				rb := it.toolResult()
				if d.cb.OnToolResult != nil {
					d.cb.OnToolResult(rb.ID, rb.Text, rb.IsError, ub.Files, ts)
				}
				if it.Type == "collabAgentToolCall" {
					d.noteCodexSubagentDone(ub.ID)
				}
			}
		}

	case "item/commandExecution/outputDelta":
		if d.cb.OnActivity != nil {
			d.cb.OnActivity("tool:Bash")
		}

	case "item/fileChange/patchUpdated":
		if d.cb.OnActivity != nil {
			d.cb.OnActivity("tool:Patch")
		}

	case "thread/tokenUsage/updated":
		var p struct {
			TokenUsage struct {
				Last struct {
					InputTokens int `json:"inputTokens"`
					TotalTokens int `json:"totalTokens"`
				} `json:"last"`
				ModelContextWindow *int `json:"modelContextWindow"`
			} `json:"tokenUsage"`
		}
		if json.Unmarshal(params, &p) == nil && d.cb.OnUsage != nil {
			used := p.TokenUsage.Last.InputTokens
			if used == 0 {
				used = p.TokenUsage.Last.TotalTokens
			}
			maxTok := 0
			if p.TokenUsage.ModelContextWindow != nil {
				maxTok = *p.TokenUsage.ModelContextWindow
			}
			if used > 0 || maxTok > 0 {
				cu := &ContextUsage{TotalTokens: used, MaxTokens: maxTok, Model: d.currentModel()}
				if maxTok > 0 {
					cu.Percentage = float64(used) / float64(maxTok) * 100
				}
				d.cb.OnUsage(cu)
			}
		}

	case "account/rateLimits/updated":
		type rlWin struct {
			UsedPercent        *float64 `json:"usedPercent"`
			ResetsAt           int64    `json:"resetsAt"`
			WindowDurationMins int      `json:"windowDurationMins"`
		}
		var p struct {
			RateLimits struct {
				Primary            *rlWin  `json:"primary"`
				Secondary          *rlWin  `json:"secondary"`
				RateLimitReached   *string `json:"rateLimitReachedType"`
			} `json:"rateLimits"`
		}
		if json.Unmarshal(params, &p) == nil && d.cb.OnRateLimits != nil {
			var wins []*RateWindow
			for _, w := range []*rlWin{p.RateLimits.Primary, p.RateLimits.Secondary} {
				if w == nil || w.UsedPercent == nil {
					continue
				}
				resets := w.ResetsAt
				if resets > 0 && resets < 1_000_000_000_000 {
					resets *= 1000
				}
				wins = append(wins, &RateWindow{
					Pct:           *w.UsedPercent,
					ResetsAt:      resets,
					WindowMinutes: w.WindowDurationMins,
				})
			}
			reached := ""
			if p.RateLimits.RateLimitReached != nil {
				reached = *p.RateLimits.RateLimitReached
			}
			d.cb.OnRateLimits(wins, reached)
		}

	case "thread/name/updated":
		var p struct {
			ThreadName string `json:"threadName"`
			Name       string `json:"name"`
		}
		if json.Unmarshal(params, &p) == nil && d.cb.OnTitle != nil {
			if name := cmp.Or(p.ThreadName, p.Name); name != "" {
				d.cb.OnTitle(name)
			}
		}

	case "serverRequest/resolved":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(params, &p) == nil && len(p.RequestID) > 0 && d.cb.OnPermissionCancel != nil {
			d.cb.OnPermissionCancel(string(bytes.TrimSpace(p.RequestID)))
		}
	}
}

func (d *codexNativeDriver) currentModel() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.model
}

func (d *codexNativeDriver) noteCodexSubagentStart(callID, prompt, tool string) {
	if callID == "" {
		return
	}
	now := time.Now().UnixMilli()
	d.mu.Lock()
	d.subs[callID] = &Subagent{
		ToolUseID:   callID,
		Type:        cmp.Or(tool, "subagent"),
		Description: oneLine(prompt, 80),
		StartedAt:   now,
		UpdatedAt:   now,
	}
	snap := d.codexSubagentSliceLocked()
	d.mu.Unlock()
	if d.cb.OnSubagents != nil {
		d.cb.OnSubagents(snap)
	}
}

func (d *codexNativeDriver) noteCodexSubagentDone(callID string) {
	if callID == "" {
		return
	}
	d.mu.Lock()
	if _, ok := d.subs[callID]; !ok {
		d.mu.Unlock()
		return
	}
	delete(d.subs, callID)
	snap := d.codexSubagentSliceLocked()
	d.mu.Unlock()
	if d.cb.OnSubagents != nil {
		d.cb.OnSubagents(snap)
	}
}

func (d *codexNativeDriver) codexSubagentSliceLocked() []Subagent {
	out := make([]Subagent, 0, len(d.subs))
	for _, s := range d.subs {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b Subagent) int { return cmp.Compare(a.StartedAt, b.StartedAt) })
	return out
}

func mcpSchemaHasRequiredFields(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var s struct {
		Required []string `json:"required"`
	}
	return json.Unmarshal(raw, &s) == nil && len(s.Required) > 0
}

func (d *codexNativeDriver) handleServerRequest(env codexNativeRPCEnv) {
	reqKey := string(bytes.TrimSpace(env.ID))
	var rawID any
	_ = json.Unmarshal(env.ID, &rawID)

	var once sync.Once
	replyResult := func(result any) error {
		var err error
		once.Do(func() {
			err = d.writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      rawID,
				"result":  result,
			})
		})
		return err
	}
	replyMethodNotFound := func() {
		once.Do(func() {
			_ = d.writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      rawID,
				"error": map[string]any{
					"code":    -32601,
					"message": "method not supported: " + env.Method,
				},
			})
		})
	}

	switch env.Method {
	case "item/commandExecution/requestApproval":
		var p struct {
			Command string `json:"command"`
			Cwd     string `json:"cwd"`
			Reason  string `json:"reason"`
		}
		_ = json.Unmarshal(env.Params, &p)
		inMap := map[string]any{"command": p.Command}
		if p.Cwd != "" {
			inMap["cwd"] = p.Cwd
		}
		if p.Reason != "" {
			inMap["description"] = p.Reason
		}
		inJSON, _ := json.Marshal(inMap)
		if d.cb.OnPermission == nil {
			_ = replyResult(map[string]any{"decision": "decline"})
			return
		}
		d.cb.OnPermission(nativePermRequest{
			ServerKey: reqKey,
			Tool:      "Bash",
			Input:     inJSON,
			CanAlways: true,
			Respond: func(ans PermissionAnswer) error {
				switch ans.Choice {
				case "allow":
					return replyResult(map[string]any{"decision": "accept"})
				case "always":
					return replyResult(map[string]any{"decision": "acceptForSession"})
				default:
					return replyResult(map[string]any{"decision": "decline"})
				}
			},
			Cancel: func() {
				_ = replyResult(map[string]any{"decision": "cancel"})
			},
		})

	case "item/fileChange/requestApproval":
		var p struct {
			Reason    string `json:"reason"`
			GrantRoot string `json:"grantRoot"`
		}
		_ = json.Unmarshal(env.Params, &p)
		inMap := map[string]any{}
		if p.Reason != "" {
			inMap["reason"] = p.Reason
		}
		if p.GrantRoot != "" {
			inMap["grant_root"] = p.GrantRoot
		}
		inJSON, _ := json.Marshal(inMap)
		if d.cb.OnPermission == nil {
			_ = replyResult(map[string]any{"decision": "decline"})
			return
		}
		d.cb.OnPermission(nativePermRequest{
			ServerKey: reqKey,
			Tool:      "Patch",
			Input:     inJSON,
			CanAlways: true,
			Respond: func(ans PermissionAnswer) error {
				switch ans.Choice {
				case "allow":
					return replyResult(map[string]any{"decision": "accept"})
				case "always":
					return replyResult(map[string]any{"decision": "acceptForSession"})
				default:
					return replyResult(map[string]any{"decision": "decline"})
				}
			},
			Cancel: func() {
				_ = replyResult(map[string]any{"decision": "cancel"})
			},
		})

	case "item/tool/requestUserInput":
		var p struct {
			Questions []struct {
				ID       string `json:"id"`
				Header   string `json:"header"`
				Question string `json:"question"`
				Options  []struct {
					Label       string `json:"label"`
					Description string `json:"description"`
				} `json:"options"`
			} `json:"questions"`
		}
		_ = json.Unmarshal(env.Params, &p)
		// 转换为前端既有 AskUserQuestion 组件识别的格式，按问题文本反查回填 question.id
		qList := make([]map[string]any, 0, len(p.Questions))
		textToID := map[string]string{}
		for _, q := range p.Questions {
			opts := make([]map[string]any, 0, len(q.Options))
			for _, o := range q.Options {
				opts = append(opts, map[string]any{"label": o.Label, "description": o.Description})
			}
			qList = append(qList, map[string]any{
				"header":      q.Header,
				"question":    q.Question,
				"options":     opts,
				"multiSelect": false,
			})
			textToID[q.Question] = q.ID
		}
		inJSON, _ := json.Marshal(map[string]any{"questions": qList})
		if d.cb.OnPermission == nil {
			_ = replyResult(map[string]any{"answers": map[string]any{}})
			return
		}
		d.cb.OnPermission(nativePermRequest{
			ServerKey: reqKey,
			Tool:      "AskUserQuestion",
			Input:     inJSON,
			CanAlways: false,
			Respond: func(ans PermissionAnswer) error {
				out := map[string]any{}
				if ans.Choice != "deny" && ans.Answers != nil {
					for qKey, val := range ans.Answers {
						id := textToID[qKey]
						if id == "" {
							id = qKey
						}
						out[id] = map[string]any{"answers": []string{val}}
					}
				}
				return replyResult(map[string]any{"answers": out})
			},
			Cancel: func() {
				_ = replyResult(map[string]any{"answers": map[string]any{}})
			},
		})

	case "item/permissions/requestApproval":
		var p struct {
			Reason      string          `json:"reason"`
			Permissions json.RawMessage `json:"permissions"`
		}
		_ = json.Unmarshal(env.Params, &p)
		if d.cb.OnPermission == nil {
			_ = replyResult(map[string]any{"permissions": map[string]any{}})
			return
		}
		d.cb.OnPermission(nativePermRequest{
			ServerKey: reqKey,
			Tool:      "Permissions",
			Input:     env.Params,
			CanAlways: true,
			Respond: func(ans PermissionAnswer) error {
				if ans.Choice != "allow" && ans.Choice != "always" {
					return replyResult(map[string]any{"permissions": map[string]any{}})
				}
				scope := "turn"
				if ans.Choice == "always" {
					scope = "session"
				}
				var perms any = map[string]any{}
				if len(p.Permissions) > 0 {
					_ = json.Unmarshal(p.Permissions, &perms)
				}
				return replyResult(map[string]any{"permissions": perms, "scope": scope})
			},
			Cancel: func() {
				_ = replyResult(map[string]any{"permissions": map[string]any{}})
			},
		})

	case "mcpServer/elicitation/request":
		var p struct {
			ThreadID        string          `json:"threadId"`
			ServerName      string          `json:"serverName"`
			Mode            string          `json:"mode"`
			Message         string          `json:"message"`
			URL             string          `json:"url"`
			RequestedSchema json.RawMessage `json:"requestedSchema"`
		}
		_ = json.Unmarshal(env.Params, &p)
		if !d.matchesMainThread(p.ThreadID) || d.cb.OnPermission == nil {
			_ = replyResult(map[string]any{"action": "cancel"})
			return
		}
		// 带必填表单字段的复杂 elicitation 暂不支持网页表单填报，显式 decline 并在对话提示，绝不瞎回空对象
		if p.Mode != "url" && mcpSchemaHasRequiredFields(p.RequestedSchema) {
			_ = replyResult(map[string]any{"action": "decline"})
			if d.cb.OnEntry != nil {
				d.cb.OnEntry(noteEntry("MCP 服务器 "+cmp.Or(p.ServerName, "unknown")+" 请求填写表单，网页暂不支持已自动拒绝："+oneLine(p.Message, 120), time.Now().UTC().Format(time.RFC3339Nano)))
			}
			return
		}
		inMap := map[string]any{
			"server":  p.ServerName,
			"message": p.Message,
		}
		if p.URL != "" {
			inMap["url"] = p.URL
		}
		inJSON, _ := json.Marshal(inMap)
		toolTitle := "MCP"
		if p.ServerName != "" {
			toolTitle = "MCP:" + p.ServerName
		}
		d.cb.OnPermission(nativePermRequest{
			ServerKey: reqKey,
			Tool:      toolTitle,
			Input:     inJSON,
			CanAlways: false,
			Respond: func(ans PermissionAnswer) error {
				if ans.Choice == "allow" || ans.Choice == "always" {
					if p.Mode == "url" {
						return replyResult(map[string]any{"action": "accept"})
					}
					return replyResult(map[string]any{"action": "accept", "content": map[string]any{}})
				}
				return replyResult(map[string]any{"action": "decline"})
			},
			Cancel: func() {
				_ = replyResult(map[string]any{"action": "cancel"})
			},
		})

	default:
		// 未知或服务端基础设施反向请求（如 chatgptAuthTokens/refresh、attestation/generate）：立即回 -32601 绝不挂死
		replyMethodNotFound()
	}
}

func buildCodexTurnInput(text string, ups []*Upload) []map[string]any {
	var inputs []map[string]any
	var fallback []*Upload
	var imgs []map[string]any

	for _, u := range ups {
		if u.Image && u.vision != "" {
			imgs = append(imgs, map[string]any{
				"type": "localImage",
				"path": u.vision,
			})
			continue
		}
		fallback = append(fallback, u)
	}
	promptText := text
	if len(fallback) > 0 {
		promptText = withAttachments(text, fallback)
	}
	if strings.TrimSpace(promptText) != "" {
		inputs = append(inputs, map[string]any{"type": "text", "text": promptText})
	}
	inputs = append(inputs, imgs...)
	return inputs
}

func (d *codexNativeDriver) runTurn(ctx context.Context, in nativeTurnInput) (nativeTurnOutcome, error) {
	inputs := buildCodexTurnInput(in.Text, in.Attachments)
	if len(inputs) == 0 {
		return nativeTurnOutcome{}, errors.New("消息是空的")
	}

	doneCh := make(chan nativeTurnOutcome, 1)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nativeTurnOutcome{}, errors.New("codex app-server 已关闭")
	}
	tid := d.threadID
	model := cmp.Or(in.Model, d.model)
	effort := cmp.Or(in.Effort, d.effort)
	mode := cmp.Or(in.Mode, d.mode)
	d.turnDoneCh = doneCh
	d.mu.Unlock()

	pol := codexNativePolicies(mode)
	params := map[string]any{
		"threadId":          tid,
		"input":             inputs,
		"approvalPolicy":    pol.approvalPolicy,
		"approvalsReviewer": pol.approvalsReviewer,
		"sandboxPolicy":     pol.turnSandboxPolicy,
	}
	if model != "" && model != "default" {
		params["model"] = model
	}
	if effort != "" {
		params["effort"] = effort
	}

	// 异步发起 turn/start：若启动阶段即收到 ctx 取消，最多等待 2s 拿到真实 turnId 并补发 turn/interrupt，
	// 避免留下未中断的孤儿轮次继续在服务端执行；若仍未确认终态则标 TimedOut 触发托管层隔离重建。
	type startRes struct {
		raw json.RawMessage
		err error
	}
	startCh := make(chan startRes, 1)
	rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 30*time.Second)
	go func() {
		raw, err := d.call(rpcCtx, "turn/start", params)
		startCh <- startRes{raw: raw, err: err}
	}()

	var res json.RawMessage
	var err error
	select {
	case sr := <-startCh:
		rpcCancel()
		res, err = sr.raw, sr.err
	case <-ctx.Done():
		// 等待一小会儿拿回 turnId 再发 turn/interrupt
		t := time.NewTimer(2 * time.Second)
		defer t.Stop()
		select {
		case sr := <-startCh:
			rpcCancel()
			if sr.err == nil {
				var startResp struct {
					Turn struct {
						ID string `json:"id"`
					} `json:"turn"`
				}
				_ = json.Unmarshal(sr.raw, &startResp)
				if startResp.Turn.ID != "" {
					d.mu.Lock()
					if d.turnDoneCh == doneCh {
						d.turnID = startResp.Turn.ID
					}
					d.mu.Unlock()
				}
				_ = d.interrupt()
				select {
				case out := <-doneCh:
					out.StopReason = "cancelled"
					return out, nil
				case <-time.After(1500 * time.Millisecond):
				}
			}
		case <-t.C:
			rpcCancel()
		}
		d.mu.Lock()
		if d.turnDoneCh == doneCh {
			d.turnDoneCh = nil
			d.turnID = ""
		}
		d.mu.Unlock()
		return nativeTurnOutcome{StopReason: "cancelled", TimedOut: true}, ctx.Err()
	case <-d.exitedCh:
		rpcCancel()
		return nativeTurnOutcome{StopReason: "error", ErrorMsg: "codex app-server 已退出"}, errors.New("codex app-server 已退出")
	}

	if err != nil {
		d.mu.Lock()
		if d.turnDoneCh == doneCh {
			d.turnDoneCh = nil
		}
		d.mu.Unlock()
		return nativeTurnOutcome{StopReason: "error", ErrorMsg: err.Error()}, err
	}

	var startResp struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	_ = json.Unmarshal(res, &startResp)
	if startResp.Turn.ID != "" {
		d.mu.Lock()
		if d.turnDoneCh == doneCh {
			d.turnID = startResp.Turn.ID
		}
		d.mu.Unlock()
	}

	select {
	case out := <-doneCh:
		return out, nil
	case <-ctx.Done():
		_ = d.interrupt()
		t := time.NewTimer(2 * time.Second)
		defer t.Stop()
		select {
		case out := <-doneCh:
			out.StopReason = "cancelled"
			return out, nil
		case <-t.C:
			d.mu.Lock()
			if d.turnDoneCh == doneCh {
				d.turnDoneCh = nil
				d.turnID = ""
			}
			d.mu.Unlock()
			return nativeTurnOutcome{StopReason: "cancelled", TimedOut: true}, ctx.Err()
		}
	case <-d.exitedCh:
		select {
		case out := <-doneCh:
			return out, nil
		default:
			return nativeTurnOutcome{StopReason: "error", ErrorMsg: "codex app-server 已退出"}, errors.New("codex app-server 已退出")
		}
	}
}

func (d *codexNativeDriver) steer(ctx context.Context, in nativeTurnInput) (bool, error) {
	d.mu.Lock()
	tid, turnID := d.threadID, d.turnID
	d.mu.Unlock()
	if tid == "" || turnID == "" {
		return false, nil
	}
	inputs := buildCodexTurnInput(in.Text, in.Attachments)
	if len(inputs) == 0 {
		return false, nil
	}
	if _, err := d.call(ctx, "turn/steer", map[string]any{
		"threadId":       tid,
		"expectedTurnId": turnID,
		"input":          inputs,
	}); err != nil {
		return false, err
	}
	return true, nil
}

func (d *codexNativeDriver) interrupt() error {
	d.mu.Lock()
	tid, turnID := d.threadID, d.turnID
	d.mu.Unlock()
	if tid == "" || turnID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := d.call(ctx, "turn/interrupt", map[string]any{
		"threadId": tid,
		"turnId":   turnID,
	})
	return err
}

func (d *codexNativeDriver) setModel(_ context.Context, model string) (string, string, error) {
	slug, defEffort, m, ok := d.s.codexResolve(model)
	if !ok && model != "" && model != "default" {
		return "", "", fmt.Errorf("codex 的模型表里没有 %q", model)
	}
	d.mu.Lock()
	d.model = slug
	eff := d.effort
	if eff != "" && ok && !m.supports(eff) {
		eff = defEffort
		d.effort = eff
	}
	d.mu.Unlock()
	return slug, eff, nil
}

func (d *codexNativeDriver) setEffort(_ context.Context, effort string) (string, error) {
	d.mu.Lock()
	curModel := d.model
	d.mu.Unlock()
	if _, _, m, ok := d.s.codexResolve(curModel); ok && len(m.Levels) > 0 && !m.supports(effort) {
		return "", fmt.Errorf("模型 %s 不支持思考强度 %q", m.Slug, effort)
	}
	d.mu.Lock()
	d.effort = effort
	d.mu.Unlock()
	return effort, nil
}

func (d *codexNativeDriver) setMode(_ context.Context, mode string) (string, error) {
	if _, _, ok := codexMode(mode); !ok {
		return "", fmt.Errorf("不认识的 Codex 权限预设 %q", mode)
	}
	d.mu.Lock()
	d.mode = mode
	d.mu.Unlock()
	return mode, nil
}

func (d *codexNativeDriver) setUltracode(_ context.Context, _ bool) error {
	return errors.New("Codex 没有 ultracode")
}

func (d *codexNativeDriver) preloadHistory(s *Server, rm *room, sessionID string) string {
	f, ok := s.codexByID(sessionID)
	if !ok || f.path == "" {
		return ""
	}
	rm.syncCodexLocked(f.path)
	return s.codexTitle(f.path)
}

func (d *codexNativeDriver) invalidateCache(s *Server) {
	if s == nil {
		return
	}
	s.codex.mu.Lock()
	s.codex.at = time.Time{}
	s.codex.mu.Unlock()
}

func (d *codexNativeDriver) close() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	go func() {
		d.writeMu.Lock()
		if d.stdin != nil {
			_ = d.stdin.Close()
			d.stdin = nil
		}
		d.writeMu.Unlock()
	}()
	select {
	case <-d.exitedCh:
	case <-time.After(1500 * time.Millisecond):
		terminateStreamProc(d.cmd, d.exitedCh)
	}
}
