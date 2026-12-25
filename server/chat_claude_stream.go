package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ============================================================================
// Claude Code 原生双向 stream-json 驱动（零 tmux / 零 hooks / 零外部 Node 桥）
//
// 协议（基于 claude 2.1.358 实测）：
//   启动：claude --print --verbose --input-format stream-json --output-format stream-json
//         --include-partial-messages --permission-prompt-tool stdio
//         --add-dir <uploadDir> [--model ...] [--effort ...]
//         [--dangerously-skip-permissions | --permission-mode <m> --allow-dangerously-skip-permissions]
//         [--settings '{"ultracode":true}'] (--resume <id> | --session-id <uuid>)
//   控制面（stdin control_request ↔ stdout control_response）：
//     - initialize / set_model / set_permission_mode / apply_flag_settings / interrupt / get_context_usage
//   反向审批（stdout control_request ↔ stdin control_response）：
//     - can_use_tool（含 AskUserQuestion updatedInput.answers 与 always updatedPermissions）
//     - control_cancel_request（服务端撤回待决卡片）
//     - 未知 subtype 立即回 error，绝不死锁
// ============================================================================

type claudeCtrlResp struct {
	OK   bool
	Data json.RawMessage
	Err  string
}

type claudeTurnDone struct {
	outcome nativeTurnOutcome
	err     error
}

type claudeNativeDriver struct {
	s      *Server
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *limitedBuffer
	exitedCh chan struct{}
	cb     nativeCallbacks

	writeMu        sync.Mutex
	mu             sync.Mutex
	closed         bool
	sid            string
	cwd            string
	model          string
	effort         string
	mode           string
	ultracode      bool
	ctrlPending    map[string]chan claudeCtrlResp
	turnCh         chan claudeTurnDone
	turnMsgUUID    string // 当前用户轮次消息 UUID（用于与 result.user_message_uuid[s] 精确对账）
	subs           map[string]*Subagent
	suppressUpdate atomic.Bool
	seq            atomic.Int64
}

func startClaudeNativeDriver(
	ctx context.Context,
	s *Server,
	dir, resume, newID, mode, model, effort string,
	ultracode bool,
	cb nativeCallbacks,
) (*claudeNativeDriver, string, string, error) {
	s.shareNewBinding()
	bin := s.claudeBin()
	if _, err := exec.LookPath(bin); err != nil {
		return nil, "", "", fmt.Errorf("未找到 %s CLI", bin)
	}

	args := []string{
		"--print",
		"--verbose",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--include-partial-messages",
		"--permission-prompt-tool", "stdio",
		"--add-dir", uploadDir(),
	}
	if model != "" && model != "default" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	if mode == "bypassPermissions" {
		args = append(args, "--dangerously-skip-permissions")
	} else {
		args = append(args, "--permission-mode", cmp.Or(mode, "default"), "--allow-dangerously-skip-permissions")
	}
	if ultracode {
		args = append(args, "--settings", `{"ultracode":true}`)
	}
	if resume != "" {
		args = append(args, "--resume", resume)
	} else if newID != "" {
		args = append(args, "--session-id", newID)
	}

	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = childEnv("IS_SANDBOX=1", "GIT_TERMINAL_PROMPT=0")
	setProcGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, "", "", err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", "", err
	}

	d := &claudeNativeDriver{
		s:           s,
		cmd:         cmd,
		stdin:       stdin,
		stderr:      newLimitedBuffer(256 << 10),
		exitedCh:    make(chan struct{}),
		cb:          cb,
		sid:         cmp.Or(resume, newID),
		cwd:         dir,
		model:       model,
		effort:      effort,
		mode:        cmp.Or(mode, "default"),
		ultracode:   ultracode,
		ctrlPending: map[string]chan claudeCtrlResp{},
		subs:        map[string]*Subagent{},
	}
	d.suppressUpdate.Store(true)
	cmd.Stderr = d.stderr

	if err := cmd.Start(); err != nil {
		return nil, "", "", fmt.Errorf("启动 Claude 原生流失败: %w", err)
	}
	go d.readLoop(stdout)

	// 握手 initialize：确认 CLI 就绪，并在未缓存目录时顺手热身目录
	initData, err := d.callControl(ctx, map[string]any{"subtype": "initialize"})
	if err != nil {
		d.close()
		detail := oneLine(d.stderrText(), 240)
		if detail != "" {
			return nil, "", "", fmt.Errorf("Claude 初始化失败: %v (%s)", err, detail)
		}
		return nil, "", "", fmt.Errorf("Claude 初始化失败: %w", err)
	}
	if len(initData) > 0 && s != nil && s.cachedCatalog(s.catalogDir(dir)) == nil {
		trimmed := trimCatalog(initData)
		cdir := s.catalogDir(dir)
		s.catalogs.mu.Lock()
		if it, exists := s.catalogs.items[cdir]; !exists || time.Since(it.at) >= catalogTTL {
			s.catalogs.items[cdir] = catalogItem{at: time.Now(), raw: trimmed}
		}
		s.catalogs.mu.Unlock()
	}

	return d, d.model, d.effort, nil
}

func (d *claudeNativeDriver) agent() string { return agentClaude }
func (d *claudeNativeDriver) via() string   { return viaStream }

func (d *claudeNativeDriver) pid() int {
	if d == nil || d.cmd == nil || d.cmd.Process == nil {
		return 0
	}
	return d.cmd.Process.Pid
}

func (d *claudeNativeDriver) alive() bool {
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

func (d *claudeNativeDriver) exited() <-chan struct{} { return d.exitedCh }
func (d *claudeNativeDriver) stderrText() string      { return d.stderr.String() }

func (d *claudeNativeDriver) sessionID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sid
}

func (d *claudeNativeDriver) capabilities() nativeCaps {
	return nativeCaps{
		SupportsSteer:     false,
		SupportsUltracode: true,
		SupportsImage:     true,
	}
}

func (d *claudeNativeDriver) setSuppressUpdates(suppress bool) {
	d.suppressUpdate.Store(suppress)
}

func (d *claudeNativeDriver) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.stdin == nil {
		return errors.New("claude stdin 已关闭")
	}
	_, err = d.stdin.Write(b)
	return err
}

func (d *claudeNativeDriver) callControl(ctx context.Context, req map[string]any) (json.RawMessage, error) {
	id := fmt.Sprintf("rc-ctrl-%d", d.seq.Add(1))
	ch := make(chan claudeCtrlResp, 1)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, errors.New("claude 会话已关闭")
	}
	d.ctrlPending[id] = ch
	d.mu.Unlock()

	if err := d.writeJSON(map[string]any{
		"type":       "control_request",
		"request_id": id,
		"request":    req,
	}); err != nil {
		d.mu.Lock()
		delete(d.ctrlPending, id)
		d.mu.Unlock()
		return nil, err
	}

	select {
	case resp := <-ch:
		if !resp.OK {
			return nil, errors.New(cmp.Or(resp.Err, fmt.Sprintf("claude 拒绝了 %v", req["subtype"])))
		}
		return resp.Data, nil
	case <-ctx.Done():
		d.mu.Lock()
		delete(d.ctrlPending, id)
		d.mu.Unlock()
		return nil, ctx.Err()
	case <-d.exitedCh:
		d.mu.Lock()
		delete(d.ctrlPending, id)
		d.mu.Unlock()
		return nil, fmt.Errorf("claude 在应答 %v 前退出了", req["subtype"])
	}
}

func (d *claudeNativeDriver) readLoop(stdout io.ReadCloser) {
	defer close(d.exitedCh)
	rerr := eachLine(stdout, 32<<20, func(raw []byte) bool {
		line := strings.TrimSpace(string(raw))
		if line == "" || line[0] != '{' {
			return true
		}
		d.handleLine([]byte(line))
		return true
	})
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := d.cmd.Wait()
	exitErr := waitErr
	if exitErr == nil {
		exitErr = rerr
	}
	if exitErr == nil {
		exitErr = errors.New("claude 进程已退出")
	}
	detail := oneLine(d.stderr.String(), 240)
	if detail != "" {
		exitErr = fmt.Errorf("claude 进程已退出: %s", detail)
	}

	d.mu.Lock()
	d.closed = true
	for k, ch := range d.ctrlPending {
		ch <- claudeCtrlResp{OK: false, Err: exitErr.Error()}
		delete(d.ctrlPending, k)
	}
	if d.turnCh != nil {
		select {
		case d.turnCh <- claudeTurnDone{err: exitErr}:
		default:
		}
		d.turnCh = nil
	}
	d.mu.Unlock()
}

func (d *claudeNativeDriver) handleLine(line []byte) {
	var ev struct {
		Type            string          `json:"type"`
		Subtype         string          `json:"subtype"`
		SessionID       string          `json:"session_id"`
		RequestID       string          `json:"request_id"`
		Request         json.RawMessage `json:"request"`
		Response        json.RawMessage `json:"response"`
		Event           json.RawMessage `json:"event"`
		Message         json.RawMessage `json:"message"`
		ParentToolUseID *string         `json:"parent_tool_use_id"`
		IsSidechain     bool            `json:"isSidechain"`
		IsMeta          bool            `json:"isMeta"`
		IsSynthetic     bool            `json:"isSynthetic"`
		IsCompact       bool            `json:"isCompactSummary"`
		ToolUseResult   json.RawMessage `json:"tool_use_result"`
		ToolUseResult2  json.RawMessage `json:"toolUseResult"`
		Timestamp       string          `json:"timestamp"`
		// result 字段
		IsError          bool     `json:"is_error"`
		Result           string   `json:"result"`
		Errors           []string `json:"errors"`
		UserMessageUUID  string   `json:"user_message_uuid"`
		UserMessageUUIDs []string `json:"user_message_uuids"`
		TotalCostUSD     float64  `json:"total_cost_usd"`
		DurationMS       int64    `json:"duration_ms"`
		// system 字段
		Model          string `json:"model"`
		PermissionMode string `json:"permissionMode"`
		Status         string `json:"status"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	if ev.SessionID != "" {
		d.mu.Lock()
		changed := d.sid != ev.SessionID
		d.sid = ev.SessionID
		d.mu.Unlock()
		if changed && d.cb.OnSessionID != nil {
			d.cb.OnSessionID(ev.SessionID)
		}
	}

	switch ev.Type {
	case "control_response":
		var r struct {
			Subtype   string          `json:"subtype"`
			RequestID string          `json:"request_id"`
			Response  json.RawMessage `json:"response"`
			Error     string          `json:"error"`
		}
		if json.Unmarshal(ev.Response, &r) == nil && r.RequestID != "" {
			d.mu.Lock()
			ch := d.ctrlPending[r.RequestID]
			delete(d.ctrlPending, r.RequestID)
			d.mu.Unlock()
			if ch != nil {
				ch <- claudeCtrlResp{OK: r.Subtype == "success", Data: r.Response, Err: r.Error}
			}
		}
		return

	case "control_request":
		if ev.RequestID != "" {
			go d.handleReverseControl(ev.RequestID, ev.Request)
		}
		return

	case "control_cancel_request":
		if ev.RequestID != "" && d.cb.OnPermissionCancel != nil {
			d.cb.OnPermissionCancel(ev.RequestID)
		}
		return
	}

	if d.suppressUpdate.Load() {
		return
	}

	ts := cmp.Or(ev.Timestamp, time.Now().UTC().Format(time.RFC3339Nano))
	isSub := (ev.ParentToolUseID != nil && *ev.ParentToolUseID != "") || ev.IsSidechain

	switch ev.Type {
	case "system":
		switch ev.Subtype {
		case "init":
			if ev.Model != "" || ev.PermissionMode != "" {
				if d.cb.OnMeta != nil {
					d.cb.OnMeta(ev.Model, "", ev.PermissionMode, nil)
				}
			}
		case "status":
			if ev.Status == "compacting" && d.cb.OnActivity != nil {
				d.cb.OnActivity("compacting")
			}
			if ev.PermissionMode != "" && d.cb.OnMeta != nil {
				d.cb.OnMeta("", "", ev.PermissionMode, nil)
			}
		case "compact_boundary":
			if d.cb.OnEntry != nil {
				d.cb.OnEntry(noteEntry("上下文已压缩", ts))
			}
		case "api_retry":
			if d.cb.OnActivity != nil {
				d.cb.OnActivity("thinking")
			}
		case "task_notification":
			// 后台命令或后台子代理完成通知：清理对应的后台任务跟踪条目
			var tn struct {
				TaskID string `json:"task_id"`
				ToolID string `json:"tool_use_id"`
			}
			_ = json.Unmarshal(line, &tn)
			d.noteBackgroundTaskDone(tn.ToolID, tn.TaskID)
		case "thinking_tokens":
			if d.cb.OnActivity != nil {
				d.cb.OnActivity("thinking")
			}
		}

	case "stream_event":
		if isSub {
			return
		}
		d.handleStreamEvent(ev.Event)

	case "assistant":
		if isSub || ev.IsMeta || ev.IsSynthetic {
			return
		}
		d.handleAssistant(ev.Message, ts)

	case "user":
		if isSub {
			return
		}
		if ev.IsCompact {
			if d.cb.OnEntry != nil {
				d.cb.OnEntry(noteEntry("上下文已压缩", ts))
			}
			return
		}
		// 后台任务完成时会以 <task-notification> 形式的 user 事件回送：同步销账后台任务列表
		if uText := userText(ev.Message); strings.Contains(uText, "<task-notification>") {
			d.clearBackgroundTasksFromNotification(uText)
		}
		resRaw := ev.ToolUseResult
		if len(resRaw) == 0 {
			resRaw = ev.ToolUseResult2
		}
		d.handleToolResults(ev.Message, resRaw, ts)

	case "result":
		d.mu.Lock()
		// 若 result 显式携带了 user_message_uuid[s] 且与当前等待的用户轮次不匹配（例如后台任务自启轮次的 result），忽略之，避免提前结束用户轮次
		if d.turnMsgUUID != "" {
			if len(ev.UserMessageUUIDs) > 0 && !slices.Contains(ev.UserMessageUUIDs, d.turnMsgUUID) {
				d.mu.Unlock()
				return
			}
			if ev.UserMessageUUID != "" && ev.UserMessageUUID != d.turnMsgUUID {
				d.mu.Unlock()
				return
			}
		}
		m := d.model
		ch := d.turnCh
		d.turnCh = nil
		d.turnMsgUUID = ""
		d.mu.Unlock()
		if ch != nil {
			out := nativeTurnOutcome{
				StopReason:  "end_turn",
				CostUSD:     ev.TotalCostUSD,
				DurationMS:  ev.DurationMS,
				ActualModel: m,
			}
			if ev.IsError || ev.Subtype == "error_during_execution" || ev.Subtype == "error_max_turns" {
				out.StopReason = "error"
				errMsg := ev.Result
				if errMsg == "" && len(ev.Errors) > 0 {
					errMsg = strings.Join(ev.Errors, "; ")
				}
				out.ErrorMsg = cmp.Or(errMsg, ev.Subtype, "claude 执行出错")
			}
			ch <- claudeTurnDone{outcome: out}
		}
	}
}

func (d *claudeNativeDriver) handleStreamEvent(raw json.RawMessage) {
	var e struct {
		Type         string `json:"type"`
		ContentBlock struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"content_block"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"delta"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return
	}
	switch e.Type {
	case "content_block_start":
		switch e.ContentBlock.Type {
		case "text":
			if e.ContentBlock.Text != "" && d.cb.OnTextDelta != nil {
				d.cb.OnTextDelta(e.ContentBlock.Text)
			}
		case "thinking", "redacted_thinking":
			if e.ContentBlock.Thinking != "" && d.cb.OnThoughtDelta != nil {
				d.cb.OnThoughtDelta(e.ContentBlock.Thinking)
			} else if d.cb.OnActivity != nil {
				d.cb.OnActivity("thinking")
			}
		}
	case "content_block_delta":
		switch e.Delta.Type {
		case "text_delta":
			if e.Delta.Text != "" && d.cb.OnTextDelta != nil {
				d.cb.OnTextDelta(e.Delta.Text)
			}
		case "thinking_delta":
			if e.Delta.Thinking != "" && d.cb.OnThoughtDelta != nil {
				d.cb.OnThoughtDelta(e.Delta.Thinking)
			}
		}
	}
}

func (d *claudeNativeDriver) handleAssistant(raw json.RawMessage, ts string) {
	var msg struct {
		Model   string     `json:"model"`
		Content []rawBlock `json:"content"`
		Usage   *struct {
			Input         int `json:"input_tokens"`
			CacheCreation int `json:"cache_creation_input_tokens"`
			CacheRead     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return
	}
	model := ""
	if msg.Model == "<synthetic>" {
		// 保留 <synthetic> 标记透传给 OnCompleteText，禁止将错误合成回复计为有效进展（turnWorked）
		model = "<synthetic>"
	} else if msg.Model != "" {
		model = msg.Model
		d.mu.Lock()
		d.model = model
		d.mu.Unlock()
	}
	if msg.Usage != nil && d.cb.OnUsage != nil {
		total := msg.Usage.Input + msg.Usage.CacheCreation + msg.Usage.CacheRead
		if total > 0 {
			d.cb.OnUsage(&ContextUsage{TotalTokens: total, Model: cmp.Or(model, d.model)})
		}
	}

	now := time.Now().UnixMilli()
	for _, b := range msg.Content {
		switch b.Type {
		case "thinking":
			if d.cb.OnCompleteThought != nil {
				d.cb.OnCompleteThought(b.Thinking, model, ts)
			}
		case "text":
			if d.cb.OnCompleteText != nil {
				d.cb.OnCompleteText(b.Text, model, ts)
			}
		case "tool_use":
			files := fileChanges(b.Name, b.Input, false)
			if d.cb.OnToolStart != nil {
				d.cb.OnToolStart(b.ID, b.Name, b.Input, files, ts)
			}
			d.noteSubagentStart(b.ID, b.Name, b.Input, now)
		}
	}
}

func (d *claudeNativeDriver) handleToolResults(raw, toolUseResult json.RawMessage, ts string) {
	var msg struct {
		Content []rawBlock `json:"content"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return
	}
	var results []rawBlock
	for _, b := range msg.Content {
		if b.Type == "tool_result" {
			results = append(results, b)
		}
	}
	if len(results) == 0 {
		return
	}
	var patchFiles []FileChange
	if len(results) == 1 && len(toolUseResult) > 0 && !results[0].IsError {
		patchFiles = resultChanges(toolUseResult)
	}
	for i, b := range results {
		var files []FileChange
		if i == 0 {
			files = patchFiles
		}
		resText := resultText(b.Content)
		if d.cb.OnToolResult != nil {
			d.cb.OnToolResult(b.ToolUseID, resText, b.IsError, files, ts)
		}
		d.noteSubagentToolResult(b.ToolUseID, resText, b.IsError)
	}
}

func (d *claudeNativeDriver) noteSubagentStart(callID, name string, input json.RawMessage, now int64) {
	if callID == "" {
		return
	}
	switch name {
	case "Agent", "Task":
		var in struct {
			Description     string `json:"description"`
			SubagentType    string `json:"subagent_type"`
			RunInBackground bool   `json:"run_in_background"`
		}
		_ = json.Unmarshal(input, &in)
		d.mu.Lock()
		d.subs[callID] = &Subagent{
			ToolUseID:   callID,
			Type:        cmp.Or(in.SubagentType, "subagent"),
			Description: oneLine(in.Description, 80),
			Background:  in.RunInBackground,
			StartedAt:   now,
			UpdatedAt:   now,
		}
		snap := d.subagentSliceLocked()
		d.mu.Unlock()
		if d.cb.OnSubagents != nil {
			d.cb.OnSubagents(snap)
		}
	case "Bash":
		var in struct {
			Command         string `json:"command"`
			Description     string `json:"description"`
			RunInBackground bool   `json:"run_in_background"`
		}
		if json.Unmarshal(input, &in) == nil && in.RunInBackground {
			d.mu.Lock()
			d.subs[callID] = &Subagent{
				ToolUseID:   callID,
				Type:        "shell",
				Description: oneLine(cmp.Or(in.Description, in.Command), 80),
				Background:  true,
				StartedAt:   now,
				UpdatedAt:   now,
			}
			snap := d.subagentSliceLocked()
			d.mu.Unlock()
			if d.cb.OnSubagents != nil {
				d.cb.OnSubagents(snap)
			}
		}
	}
}

// noteSubagentToolResult 处理工具返回：前台子代理此时已完成直接移除；
// 后台任务（run_in_background）的首次非报错 tool_result 仅代表「已启动」，保留直到收到 task-notification 或报错。
func (d *claudeNativeDriver) noteSubagentToolResult(callID, resText string, isErr bool) {
	if callID == "" {
		return
	}
	d.mu.Lock()
	sub, ok := d.subs[callID]
	if !ok {
		d.mu.Unlock()
		return
	}
	if sub.Background && !isErr {
		// 提取返回的 agentId / task_id（若有），供后续 task-notification 精确销账
		if id := extractTagOrField(resText, "agentId", "task_id"); id != "" {
			sub.AgentID = id
		}
		d.mu.Unlock()
		return
	}
	delete(d.subs, callID)
	snap := d.subagentSliceLocked()
	d.mu.Unlock()
	if d.cb.OnSubagents != nil {
		d.cb.OnSubagents(snap)
	}
}

func (d *claudeNativeDriver) noteBackgroundTaskDone(toolID, taskID string) {
	d.mu.Lock()
	changed := false
	for k, sub := range d.subs {
		if (toolID != "" && k == toolID) || (taskID != "" && sub.AgentID == taskID) {
			delete(d.subs, k)
			changed = true
		}
	}
	if !changed {
		d.mu.Unlock()
		return
	}
	snap := d.subagentSliceLocked()
	d.mu.Unlock()
	if d.cb.OnSubagents != nil {
		d.cb.OnSubagents(snap)
	}
}

func (d *claudeNativeDriver) clearBackgroundTasksFromNotification(text string) {
	taskID := extractXMLTag(text, "task-id")
	d.mu.Lock()
	changed := false
	for k, sub := range d.subs {
		if !sub.Background {
			continue
		}
		if taskID == "" || sub.AgentID == "" || sub.AgentID == taskID || k == taskID {
			delete(d.subs, k)
			changed = true
		}
	}
	if !changed {
		d.mu.Unlock()
		return
	}
	snap := d.subagentSliceLocked()
	d.mu.Unlock()
	if d.cb.OnSubagents != nil {
		d.cb.OnSubagents(snap)
	}
}

func extractXMLTag(s, tag string) string {
	open := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	i := strings.Index(s, open)
	if i < 0 {
		return ""
	}
	rest := s[i+len(open):]
	j := strings.Index(rest, closeTag)
	if j < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:j])
}

func extractTagOrField(s string, keys ...string) string {
	var m map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(s)), &m) == nil {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && v != "" {
				return v
			}
		}
	}
	return ""
}

func (d *claudeNativeDriver) subagentSliceLocked() []Subagent {
	out := make([]Subagent, 0, len(d.subs))
	for _, s := range d.subs {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b Subagent) int { return cmp.Compare(a.StartedAt, b.StartedAt) })
	return out
}

func (d *claudeNativeDriver) handleReverseControl(reqID string, rawReq json.RawMessage) {
	var req struct {
		Subtype     string          `json:"subtype"`
		ToolName    string          `json:"tool_name"`
		Input       json.RawMessage `json:"input"`
		Suggestions json.RawMessage `json:"permission_suggestions"`
	}
	_ = json.Unmarshal(rawReq, &req)

	sendResp := func(body any) error {
		return d.writeJSON(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": reqID,
				"response":   body,
			},
		})
	}
	sendErr := func(msg string) error {
		return d.writeJSON(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "error",
				"request_id": reqID,
				"error":      msg,
			},
		})
	}

	if req.Subtype != "can_use_tool" {
		_ = sendErr("unsupported control_request subtype: " + req.Subtype)
		return
	}

	if d.cb.OnPermission == nil {
		_ = sendResp(map[string]any{"behavior": "deny", "message": "未挂载权限审批回调"})
		return
	}

	var once sync.Once
	reply := func(ans PermissionAnswer) error {
		var err error
		once.Do(func() {
			if ans.Choice != "allow" && ans.Choice != "always" {
				msg := cmp.Or(ans.Message, "The user declined this tool use.")
				err = sendResp(map[string]any{"behavior": "deny", "message": msg})
				return
			}
			var parsedIn any = map[string]any{}
			if len(req.Input) > 0 {
				_ = json.Unmarshal(req.Input, &parsedIn)
			}
			if req.ToolName == "AskUserQuestion" && ans.Answers != nil {
				m, ok := parsedIn.(map[string]any)
				if !ok || m == nil {
					m = map[string]any{}
				}
				m["answers"] = ans.Answers
				parsedIn = m
			}
			decision := map[string]any{
				"behavior":     "allow",
				"updatedInput": parsedIn,
			}
			if ans.Choice == "always" && len(req.Suggestions) > 0 && string(req.Suggestions) != "null" && string(req.Suggestions) != "[]" {
				decision["updatedPermissions"] = req.Suggestions
			}
			err = sendResp(decision)
		})
		return err
	}

	hasSugg := strings.TrimSpace(string(req.Suggestions)) != "" &&
		strings.TrimSpace(string(req.Suggestions)) != "null" &&
		strings.TrimSpace(string(req.Suggestions)) != "[]"

	d.cb.OnPermission(nativePermRequest{
		ServerKey:   reqID,
		Tool:        req.ToolName,
		Input:       req.Input,
		Suggestions: req.Suggestions,
		CanAlways:   hasSugg,
		Respond:     reply,
		Cancel: func() {
			_ = reply(PermissionAnswer{Choice: "deny", Message: "turn interrupted or cancelled"})
		},
	})
}

func buildClaudeUserContent(text string, ups []*Upload) any {
	if len(ups) == 0 {
		return text
	}
	var blocks []map[string]any
	var fallback []*Upload
	for _, u := range ups {
		if u.Image && u.vision != "" && isACPRasterMIME(u.mime) {
			if data, err := os.ReadFile(u.vision); err == nil && len(data) > 0 && len(data) <= 8<<20 {
				blocks = append(blocks, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": u.mime,
						"data":       base64.StdEncoding.EncodeToString(data),
					},
				})
				continue
			}
		}
		fallback = append(fallback, u)
	}
	promptText := text
	if len(fallback) > 0 {
		promptText = withAttachments(text, fallback)
	}
	if len(blocks) == 0 {
		return promptText
	}
	if strings.TrimSpace(promptText) != "" {
		blocks = append([]map[string]any{{"type": "text", "text": promptText}}, blocks...)
	}
	return blocks
}

func (d *claudeNativeDriver) runTurn(ctx context.Context, in nativeTurnInput) (nativeTurnOutcome, error) {
	ch := make(chan claudeTurnDone, 1)
	msgUUID := uuid4()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nativeTurnOutcome{}, errors.New("claude 会话已关闭")
	}
	d.turnCh = ch
	d.turnMsgUUID = msgUUID
	d.mu.Unlock()

	content := buildClaudeUserContent(in.Text, in.Attachments)
	if err := d.writeJSON(map[string]any{
		"type": "user",
		"uuid": msgUUID,
		"message": map[string]any{
			"role":    "user",
			"content": content,
		},
	}); err != nil {
		d.mu.Lock()
		if d.turnCh == ch {
			d.turnCh = nil
			d.turnMsgUUID = ""
		}
		d.mu.Unlock()
		return nativeTurnOutcome{}, fmt.Errorf("写入 claude stdin 失败: %w", err)
	}

	select {
	case res := <-ch:
		return res.outcome, res.err
	case <-ctx.Done():
		_ = d.interrupt()
		// 给 CLI 最多 2 秒优雅收敛并返回最终 result；超时标 TimedOut 触发托管层隔离重建，防止迟到 result 污染下一轮
		t := time.NewTimer(2 * time.Second)
		defer t.Stop()
		select {
		case res := <-ch:
			if res.err == nil {
				res.outcome.StopReason = "cancelled"
			}
			return res.outcome, res.err
		case <-t.C:
			d.mu.Lock()
			if d.turnCh == ch {
				d.turnCh = nil
				d.turnMsgUUID = ""
			}
			d.mu.Unlock()
			return nativeTurnOutcome{StopReason: "cancelled", TimedOut: true}, ctx.Err()
		}
	case <-d.exitedCh:
		select {
		case res := <-ch:
			return res.outcome, res.err
		default:
			return nativeTurnOutcome{StopReason: "error", ErrorMsg: "claude 进程已退出"}, errors.New("claude 进程已退出")
		}
	}
}

func (d *claudeNativeDriver) steer(_ context.Context, _ nativeTurnInput) (bool, error) {
	return false, nil
}

func (d *claudeNativeDriver) interrupt() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := d.callControl(ctx, map[string]any{"subtype": "interrupt"})
	return err
}

func (d *claudeNativeDriver) setModel(ctx context.Context, model string) (string, string, error) {
	raw, err := d.callControl(ctx, map[string]any{"subtype": "set_model", "model": model})
	if err != nil {
		return "", "", fmt.Errorf("切换 Claude 模型失败: %w", err)
	}
	var res struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(raw, &res)
	resolved := cmp.Or(res.Model, model)
	d.mu.Lock()
	d.model = resolved
	d.mu.Unlock()
	return resolved, "", nil
}

func (d *claudeNativeDriver) setEffort(ctx context.Context, effort string) (string, error) {
	if _, err := d.callControl(ctx, map[string]any{
		"subtype":  "apply_flag_settings",
		"settings": map[string]any{"effortLevel": effort},
	}); err != nil {
		return "", fmt.Errorf("切换 Claude effort 失败: %w", err)
	}
	d.mu.Lock()
	d.effort = effort
	d.mu.Unlock()
	return effort, nil
}

func (d *claudeNativeDriver) setMode(ctx context.Context, mode string) (string, error) {
	if _, err := d.callControl(ctx, map[string]any{
		"subtype": "set_permission_mode",
		"mode":    mode,
	}); err != nil {
		return "", fmt.Errorf("切换 Claude 权限模式失败: %w", err)
	}
	d.mu.Lock()
	d.mode = mode
	d.mu.Unlock()
	return mode, nil
}

func (d *claudeNativeDriver) setUltracode(ctx context.Context, on bool) error {
	if _, err := d.callControl(ctx, map[string]any{
		"subtype":  "apply_flag_settings",
		"settings": map[string]any{"ultracode": on},
	}); err != nil {
		return fmt.Errorf("切换 Claude ultracode 失败: %w", err)
	}
	d.mu.Lock()
	d.ultracode = on
	d.mu.Unlock()
	return nil
}

func (d *claudeNativeDriver) preloadHistory(s *Server, rm *room, sessionID string) string {
	path := s.transcriptPath(agentState{Agent: agentClaude, SessionID: sessionID, Cwd: d.cwd})
	if path != "" {
		rm.syncLocked(path)
	}
	return s.sessionTitle(agentState{Agent: agentClaude, SessionID: sessionID, Cwd: d.cwd})
}

func (d *claudeNativeDriver) invalidateCache(_ *Server) {}

func (d *claudeNativeDriver) close() {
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
