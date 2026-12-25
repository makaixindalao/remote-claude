package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// DSH (DeepSeek Harness / dsh-tui) 的工作流原生 ACP 执行器与只读无头审查
//   - 常驻流式: dsh --profile acp [--patch <overlay>]（标准 ACP v1 JSON-RPC 2.0）
//   - 无头审查: dsh --profile acp --patch <temp-session-root> + DSH_PERMISSION_MODE=read-only
// ============================================================================

const dshHeadlessReadOnlyNote = "\n[READ-ONLY REVIEW CONSTRAINT]: You are in a strictly read-only review environment. Do NOT edit, write, delete files, or run mutating commands. Use only read/grep/glob/read-only git commands.\n"

type dshWorkflowStreamSession struct {
	s       *Server
	opts    StreamStartOpts
	client  *acpClient
	caps    acpCapabilities
	turnSem chan struct{}

	mu          sync.Mutex
	sid         string
	model       string
	closed      bool
	toolMeta    map[string]acpToolCallMeta
	seenTools   map[string]bool
	seenResults map[string]bool
	thoughtBuf  strings.Builder // 无损聚合思考流分片（不插 \n\n，不丢空白）
	msgBuf      strings.Builder // 当前正文段落缓冲（段切或轮次结束时提交单条 WorkflowMsg）
	turnBuf     strings.Builder // 整轮无损正文聚合（用于 SendTurn 返回与协议标记匹配）
	activePerms map[string]func()
	readOnly    bool
}

func isDshWorkflowReadOnly(opts StreamStartOpts) bool {
	if opts.Endpoint.PermissionMode == "read-only" {
		return true
	}
	switch opts.Role {
	case wfRoleGuardian, wfRoleReviewer:
		return true
	}
	return false
}

func startDshACPStreamSession(ctx context.Context, s *Server, opts StreamStartOpts) (*dshWorkflowStreamSession, error) {
	mode := opts.Endpoint.PermissionMode
	if !validDshMode(mode) {
		mode = dshDefaultMode
	}
	readOnly := isDshWorkflowReadOnly(opts)
	if readOnly {
		mode = "read-only"
	}
	resolvedModel := opts.Endpoint.Model
	if s != nil && resolvedModel != "" && resolvedModel != "default" {
		if slug, _, ok := s.dshResolve(resolvedModel); ok && slug != "" {
			resolvedModel = slug
		}
	}

	sess := &dshWorkflowStreamSession{
		s:           s,
		opts:        opts,
		turnSem:     make(chan struct{}, 1),
		sid:         opts.ResumeID,
		model:       resolvedModel,
		toolMeta:    map[string]acpToolCallMeta{},
		seenTools:   map[string]bool{},
		seenResults: map[string]bool{},
		activePerms: map[string]func(){},
		readOnly:    readOnly,
	}

	client, err := startDshACPClient(ctx, s, dshACPStartOpts{
		WorkDir:             opts.WorkDir,
		PermissionMode:      mode,
		Model:               resolvedModel,
		Effort:              opts.Endpoint.Effort,
		SuppressInitUpdates: true,
		OnUpdate:            sess.onUpdate,
		OnPermission:        sess.onPermission,
	})
	if err != nil {
		return nil, err
	}
	sess.client = client

	bootCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	caps, err := client.initialize(bootCtx)
	if err != nil {
		client.close()
		return nil, fmt.Errorf("DSH ACP 初始化失败: %w", err)
	}
	sess.caps = caps

	var sid string
	var meta acpSessionMeta
	if opts.ResumeID != "" {
		meta, err = client.resumeSession(bootCtx, caps, opts.ResumeID, opts.WorkDir)
		if err != nil {
			client.close()
			return nil, fmt.Errorf("DSH ACP 恢复会话失败: %w", err)
		}
		sid = opts.ResumeID
	} else {
		sid, meta, err = client.newSession(bootCtx, opts.WorkDir)
		if err != nil {
			client.close()
			return nil, fmt.Errorf("DSH ACP 创建会话失败: %w", err)
		}
	}
	cfgOpts := meta.ConfigOptions
	if s != nil {
		s.dshUpdateCatalogFromOptions(cfgOpts)
	}
	curModel, _, err := applyDshWorkflowConfig(bootCtx, client, sid, cfgOpts, resolvedModel, opts.Endpoint.Effort, "DSH 工作流")
	if err != nil {
		client.closeGraceful(sid, caps.Close)
		return nil, err
	}
	sess.mu.Lock()
	sess.sid = sid
	sess.model = cmp.Or(curModel, resolvedModel)
	sess.mu.Unlock()
	// 初始 sid / model 全部落定后再开放 session/update 派发（atomic release/acquire 屏障）
	client.suppressUpdate.Store(false)
	if opts.CB.OnSessionID != nil && sid != "" {
		opts.CB.OnSessionID(sid)
	}
	return sess, nil
}

// applyDshWorkflowConfig 严格应用并校验工作流显式请求的 DSH 模型与思考强度；
// 任何路由格式无效、服务端缺选项、档位不支持或服务端未生效的情形一律 fail-fast 返回错误，禁止静默跳过。
func applyDshWorkflowConfig(ctx context.Context, client *acpClient, sid string, cfgOpts []acpConfigOption, resolvedModel, effort, label string) (string, string, error) {
	curModel, curEffort, _, _ := parseACPConfigOptions(cfgOpts)
	if resolvedModel != "" && resolvedModel != "default" && !strings.EqualFold(resolvedModel, curModel) {
		p, m := dshSplitRoute(resolvedModel)
		if p == "" || m == "" {
			return curModel, curEffort, fmt.Errorf("%s模型路由 %q 格式无效（需要 provider/model）", label, resolvedModel)
		}
		modOpt := findACPConfigOpt(cfgOpts, "model", "model")
		if modOpt == nil {
			return curModel, curEffort, fmt.Errorf("%s ACP 未提供可切换的模型选项（目标 %s）", label, resolvedModel)
		}
		nextOpts, err := client.setConfigOption(ctx, sid, modOpt.ID, encodeACPModelValue(p, m))
		if err != nil {
			return curModel, curEffort, fmt.Errorf("%s切换模型 %s 失败: %w", label, resolvedModel, err)
		}
		if len(nextOpts) > 0 {
			cfgOpts = nextOpts
		}
		curModel, curEffort, _, _ = parseACPConfigOptions(cfgOpts)
		if !strings.EqualFold(curModel, resolvedModel) {
			return curModel, curEffort, fmt.Errorf("%s切换模型 %s 未生效（当前仍为 %q）", label, resolvedModel, curModel)
		}
	}
	effort = strings.TrimSpace(effort)
	if effort != "" && !strings.EqualFold(effort, curEffort) {
		effOpt := findACPConfigOpt(cfgOpts, "thought_level", "reasoning_effort", "effort", "thought_level")
		if effOpt == nil {
			return curModel, curEffort, fmt.Errorf("%s ACP 未提供可切换的思考强度选项（目标 %s）", label, effort)
		}
		if !acpOptHasValue(effOpt, effort) {
			return curModel, curEffort, fmt.Errorf("%s当前模型不支持思考强度 %q", label, effort)
		}
		nextOpts, err := client.setConfigOption(ctx, sid, effOpt.ID, effort)
		if err != nil {
			return curModel, curEffort, fmt.Errorf("%s切换思考强度 %s 失败: %w", label, effort, err)
		}
		if len(nextOpts) > 0 {
			cfgOpts = nextOpts
		}
		curModel, curEffort, _, _ = parseACPConfigOptions(cfgOpts)
		if !strings.EqualFold(curEffort, effort) {
			return curModel, curEffort, fmt.Errorf("%s切换思考强度 %s 未生效（当前仍为 %q）", label, effort, curEffort)
		}
	}
	return curModel, curEffort, nil
}

func (d *dshWorkflowStreamSession) flushWorkflowBuffers(now int64) {
	var thought, msg string
	d.mu.Lock()
	if d.thoughtBuf.Len() > 0 {
		thought = d.thoughtBuf.String()
		d.thoughtBuf.Reset()
	}
	if d.msgBuf.Len() > 0 {
		msg = d.msgBuf.String()
		d.msgBuf.Reset()
	}
	d.mu.Unlock()
	if d.opts.CB.OnMsg == nil {
		return
	}
	if strings.TrimSpace(thought) != "" {
		d.opts.CB.OnMsg(WorkflowMsg{
			ID:    "m-" + newID(),
			Role:  "thinking",
			Agent: agentDsh,
			Text:  clip(thought, maxTextLen),
			At:    now,
		})
	}
	if strings.TrimSpace(msg) != "" {
		d.opts.CB.OnMsg(WorkflowMsg{
			ID:    "m-" + newID(),
			Role:  "assistant",
			Agent: agentDsh,
			Text:  clip(msg, maxTextLen),
			At:    now,
		})
	}
}

func (d *dshWorkflowStreamSession) onUpdate(sessionID string, raw json.RawMessage) {
	d.mu.Lock()
	curSID := d.sid
	d.mu.Unlock()
	if sessionID != "" && curSID != "" && sessionID != curSID {
		return
	}
	var u struct {
		SessionUpdate string          `json:"sessionUpdate"`
		Content       json.RawMessage `json:"content"`
		ToolCallID    string          `json:"toolCallId"`
		Name          string          `json:"name"`
		Title         string          `json:"title"`
		Status        string          `json:"status"`
		RawInput      json.RawMessage `json:"rawInput"`
		RawOutput     json.RawMessage `json:"rawOutput"`
	}
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	now := time.Now().UnixMilli()
	switch u.SessionUpdate {
	case "agent_thought_chunk":
		txt := acpChunkText(u.Content)
		if txt == "" {
			return
		}
		var flushMsg string
		d.mu.Lock()
		if d.msgBuf.Len() > 0 {
			flushMsg = d.msgBuf.String()
			d.msgBuf.Reset()
		}
		d.thoughtBuf.WriteString(txt)
		d.mu.Unlock()
		if strings.TrimSpace(flushMsg) != "" && d.opts.CB.OnMsg != nil {
			d.opts.CB.OnMsg(WorkflowMsg{
				ID:    "m-" + newID(),
				Role:  "assistant",
				Agent: agentDsh,
				Text:  clip(flushMsg, maxTextLen),
				At:    now,
			})
		}
		if d.opts.CB.OnActivity != nil {
			d.opts.CB.OnActivity("thinking")
		}
	case "agent_message_chunk":
		txt := acpChunkText(u.Content)
		if txt == "" {
			return
		}
		var flushThought string
		d.mu.Lock()
		if d.thoughtBuf.Len() > 0 {
			flushThought = d.thoughtBuf.String()
			d.thoughtBuf.Reset()
		}
		d.msgBuf.WriteString(txt)
		d.turnBuf.WriteString(txt)
		d.mu.Unlock()
		if strings.TrimSpace(flushThought) != "" && d.opts.CB.OnMsg != nil {
			d.opts.CB.OnMsg(WorkflowMsg{
				ID:    "m-" + newID(),
				Role:  "thinking",
				Agent: agentDsh,
				Text:  clip(flushThought, maxTextLen),
				At:    now,
			})
		}
		if d.opts.CB.OnActivity != nil {
			d.opts.CB.OnActivity("text")
		}
	case "tool_call":
		if u.ToolCallID == "" {
			return
		}
		d.flushWorkflowBuffers(now)
		name, input := dshTool(cmp.Or(u.Name, u.Title), u.RawInput)
		d.mu.Lock()
		if d.seenTools[u.ToolCallID] {
			d.mu.Unlock()
			return
		}
		d.seenTools[u.ToolCallID] = true
		d.toolMeta[u.ToolCallID] = acpToolCallMeta{name: name, normIn: input}
		d.mu.Unlock()
		if d.opts.CB.OnActivity != nil {
			d.opts.CB.OnActivity("tool:" + name)
		}
		if d.opts.CB.OnMsg != nil {
			d.opts.CB.OnMsg(WorkflowMsg{
				ID:       "m-" + newID(),
				Role:     "tool",
				Agent:    agentDsh,
				ToolName: name,
				Text:     clip(cmp.Or(pendingText(name, input), string(input)), 2000),
				At:       now,
			})
		}
	case "tool_call_update":
		if u.ToolCallID == "" || (u.Status != "completed" && u.Status != "failed") {
			return
		}
		d.flushWorkflowBuffers(now)
		d.mu.Lock()
		if d.seenResults[u.ToolCallID] {
			d.mu.Unlock()
			return
		}
		d.seenResults[u.ToolCallID] = true
		meta := d.toolMeta[u.ToolCallID]
		d.mu.Unlock()
		if d.opts.CB.OnActivity != nil {
			d.opts.CB.OnActivity("thinking")
		}
		if u.Status == "failed" && d.opts.CB.OnMsg != nil {
			d.opts.CB.OnMsg(WorkflowMsg{
				ID:       "m-" + newID(),
				Role:     "tool",
				Agent:    agentDsh,
				ToolName: cmp.Or(meta.name, u.Title),
				Text:     clip(acpExtractResultText(raw), 2000),
				IsError:  true,
				At:       now,
			})
		}
	}
}

func (d *dshWorkflowStreamSession) onPermission(reqID json.RawMessage, params acpPermissionParams) {
	if d.readOnly {
		oid := pickACPOptionID(params.Options, "reject_once", "reject_always")
		_ = d.client.respondPermission(reqID, oid, oid == "")
		return
	}
	if d.opts.Endpoint.PermissionMode == "danger-full-access" {
		oid := pickACPOptionID(params.Options, "allow_once", "allow_always")
		_ = d.client.respondPermission(reqID, oid, oid == "")
		return
	}
	if d.opts.CB.OnPermission == nil {
		oid := pickACPOptionID(params.Options, "reject_once", "reject_always")
		_ = d.client.respondPermission(reqID, oid, oid == "")
		return
	}

	permID := "wfp-" + newID()
	done := make(chan bool, 1)
	cancelCh := make(chan struct{})
	var once sync.Once
	var cancelOnce sync.Once
	finish := func(allow, cancelled bool) {
		once.Do(func() {
			if cancelled {
				_ = d.client.respondPermission(reqID, "", true)
			} else if allow {
				oid := pickACPOptionID(params.Options, "allow_once", "allow_always")
				_ = d.client.respondPermission(reqID, oid, oid == "")
			} else {
				oid := pickACPOptionID(params.Options, "reject_once", "reject_always")
				_ = d.client.respondPermission(reqID, oid, oid == "")
			}
			select {
			case done <- true:
			default:
			}
		})
	}
	cancelFn := func() { cancelOnce.Do(func() { close(cancelCh) }) }

	// 单次持锁原子完成 closed 校验 + 元数据读取 + activePerms 登记，彻底消除 Close 并发写 nil map panic；
	// cancelFn 仅关闭通知通道，绝不在 Close()/Interrupt() 调用栈上同步写 stdin 阻塞 writeMu
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		_ = d.client.respondPermission(reqID, "", true)
		return
	}
	meta := d.toolMeta[params.ToolCall.ToolCallID]
	if d.activePerms == nil {
		d.activePerms = map[string]func(){}
	}
	d.activePerms[permID] = cancelFn
	d.mu.Unlock()

	defer func() {
		d.mu.Lock()
		delete(d.activePerms, permID)
		d.mu.Unlock()
	}()

	rawName := cmp.Or(meta.name, params.ToolCall.Name, params.ToolCall.Title)
	rawIn := acpFirstNonEmptyJSON(meta.normIn, params.ToolCall.RawInput, params.ToolCall.Args)
	toolName, mappedIn := dshTool(cmp.Or(rawName, "Tool"), rawIn)
	if len(mappedIn) == 0 {
		mappedIn = json.RawMessage("{}")
	}

	req := WorkflowPermissionReq{
		ID:        permID,
		TaskID:    d.opts.TaskID,
		UnitID:    d.opts.UnitID,
		RunID:     d.opts.RunID,
		Role:      d.opts.Role,
		Agent:     agentDsh,
		Tool:      toolName,
		Summary:   cmp.Or(pendingText(toolName, mappedIn), toolName),
		Detail:    clipInput(mappedIn),
		CreatedAt: time.Now().UnixMilli(),
	}
	d.opts.CB.OnPermission(req, func(allow bool, _ bool, _ string) {
		finish(allow, false)
	})
	select {
	case <-done:
	case <-cancelCh:
		finish(false, true)
	case <-d.client.exited:
	}
}

func (d *dshWorkflowStreamSession) SendTurn(ctx context.Context, text string) (StreamTurnResult, error) {
	select {
	case d.turnSem <- struct{}{}:
	case <-ctx.Done():
		return StreamTurnResult{}, ctx.Err()
	}
	defer func() { <-d.turnSem }()

	d.mu.Lock()
	d.thoughtBuf.Reset()
	d.msgBuf.Reset()
	d.turnBuf.Reset()
	d.toolMeta = map[string]acpToolCallMeta{}
	d.seenTools = map[string]bool{}
	d.seenResults = map[string]bool{}
	sid := d.sid
	model := d.model
	d.mu.Unlock()

	if d.opts.CB.OnActivity != nil {
		d.opts.CB.OnActivity("thinking")
	}

	// 监听 ctx 取消，向 ACP 发 session/cancel
	stopCancel := context.AfterFunc(ctx, func() {
		_ = d.Interrupt()
	})
	defer stopCancel()

	stopReason, err := d.client.prompt(ctx, sid, []acpPromptBlock{{Type: "text", Text: text}})
	d.flushWorkflowBuffers(time.Now().UnixMilli())

	d.mu.Lock()
	outText := strings.TrimSpace(d.turnBuf.String())
	actualModel := cmp.Or(d.model, model)
	d.mu.Unlock()

	res := StreamTurnResult{
		SessionID:   sid,
		Text:        outText,
		ActualModel: actualModel,
	}
	if err != nil {
		res.IsError = true
		res.Error = err.Error()
		return res, err
	}
	if stopReason == "cancelled" && ctx.Err() != nil {
		return res, ctx.Err()
	}
	return res, nil
}

func (d *dshWorkflowStreamSession) Interrupt() error {
	d.mu.Lock()
	cancels := make([]func(), 0, len(d.activePerms))
	for _, fn := range d.activePerms {
		cancels = append(cancels, fn)
	}
	sid := d.sid
	d.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	if d.client != nil && d.client.alive() {
		return d.client.cancel(sid)
	}
	return nil
}

func (d *dshWorkflowStreamSession) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	cancels := make([]func(), 0, len(d.activePerms))
	for _, fn := range d.activePerms {
		cancels = append(cancels, fn)
	}
	clear(d.activePerms)
	sid := d.sid
	d.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	if d.client != nil {
		d.client.closeGraceful(sid, d.caps.Close)
	}
	return nil
}

func (d *dshWorkflowStreamSession) SessionID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sid
}

func (d *dshWorkflowStreamSession) WorkDir() string { return d.opts.WorkDir }

func (d *dshWorkflowStreamSession) Alive() bool {
	d.mu.Lock()
	closed := d.closed
	d.mu.Unlock()
	return !closed && d.client != nil && d.client.alive()
}

// ============================================================================
// DSH 无头只读审查（runDshHeadlessJSON）
// ============================================================================

func runDshHeadlessJSON(ctx context.Context, s *Server, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 无头审查使用临时会话根目录，不污染 ~/.dsh/sessions
	tmpSessions, err := os.MkdirTemp("", "rcweb-dsh-review-*")
	if err != nil {
		return HeadlessReviewOutput{}, err
	}
	defer os.RemoveAll(tmpSessions)

	resolvedModel := opts.Endpoint.Model
	if s != nil && resolvedModel != "" && resolvedModel != "default" {
		if slug, _, ok := s.dshResolve(resolvedModel); ok && slug != "" {
			resolvedModel = slug
		}
	}

	var mu sync.Mutex
	var assistantBuf strings.Builder
	rawLog := newWfHeadTailLog(512<<10, 1536<<10)

	var client *acpClient
	client, err = startDshACPClient(rctx, s, dshACPStartOpts{
		WorkDir:             opts.WorkDir,
		PermissionMode:      "read-only",
		Model:               resolvedModel,
		Effort:              opts.Endpoint.Effort,
		TempSessionRoot:     tmpSessions,
		SuppressInitUpdates: true,
		OnUpdate: func(_ string, raw json.RawMessage) {
			_, _ = rawLog.Write(append(append([]byte(nil), raw...), '\n'))
			var u struct {
				SessionUpdate string          `json:"sessionUpdate"`
				Content       json.RawMessage `json:"content"`
			}
			if json.Unmarshal(raw, &u) == nil && u.SessionUpdate == "agent_message_chunk" {
				if txt := acpChunkText(u.Content); txt != "" {
					mu.Lock()
					assistantBuf.WriteString(txt)
					mu.Unlock()
				}
			}
		},
		OnPermission: func(reqID json.RawMessage, params acpPermissionParams) {
			if client != nil {
				oid := pickACPOptionID(params.Options, "reject_once", "reject_always")
				_ = client.respondPermission(reqID, oid, oid == "")
			}
		},
	})
	if err != nil {
		return HeadlessReviewOutput{}, err
	}
	var closeSID string
	var canClose bool
	defer func() { client.closeGraceful(closeSID, canClose) }()

	caps, err := client.initialize(rctx)
	if err != nil {
		return HeadlessReviewOutput{RawLog: rawLog.String()}, fmt.Errorf("DSH 无头审查初始化失败: %w", err)
	}
	canClose = caps.Close
	sid, meta, err := client.newSession(rctx, opts.WorkDir)
	if err != nil {
		return HeadlessReviewOutput{RawLog: rawLog.String()}, fmt.Errorf("DSH 无头审查建会话失败: %w", err)
	}
	closeSID = sid
	cfgOpts := meta.ConfigOptions

	curModel, _, err := applyDshWorkflowConfig(rctx, client, sid, cfgOpts, resolvedModel, opts.Endpoint.Effort, "DSH 无头审查")
	if err != nil {
		return HeadlessReviewOutput{RawLog: rawLog.String()}, err
	}
	client.suppressUpdate.Store(false)

	prompt := opts.Prompt + dshHeadlessReadOnlyNote
	if strings.TrimSpace(opts.Schema) != "" {
		prompt += "\nSTRICT OUTPUT REQUIREMENT: Reply ONLY with a single valid JSON object matching this JSON Schema (no markdown fences or commentary outside JSON):\n" + opts.Schema + "\n"
	}

	stopCancel := context.AfterFunc(rctx, func() {
		_ = client.cancel(sid)
	})
	defer stopCancel()

	_, promptErr := client.prompt(rctx, sid, []acpPromptBlock{{Type: "text", Text: prompt}})

	mu.Lock()
	finalText := strings.TrimSpace(assistantBuf.String())
	mu.Unlock()

	out := HeadlessReviewOutput{
		RawLog:      rawLog.String(),
		ActualModel: cmp.Or(curModel, resolvedModel),
	}
	if promptErr != nil {
		return out, fmt.Errorf("DSH 无头审查失败: %w", promptErr)
	}
	if obj := extractLastJSONObject(finalText); len(obj) > 0 {
		out.StructuredOutput = obj
		return out, nil
	}
	if finalText == "" {
		return out, errors.New("DSH 无头审查未产出任何回复内容")
	}
	return out, fmt.Errorf("DSH 无头审查未输出合法 JSON 对象: %s", oneLine(finalText, 240))
}
