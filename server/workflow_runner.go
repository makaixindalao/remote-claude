package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	OnPermission func(req WorkflowPermissionReq, respond func(allow bool, note string))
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
	TaskID   string
	UnitID   string
	RunID    string
	Role     string
	WorkDir  string
	ResumeID string
	Endpoint RoleEndpoint
	CB       StreamCallbacks
}

type HeadlessReviewOpts struct {
	WorkDir  string
	Endpoint RoleEndpoint
	Prompt   string
	Schema   string
	Timeout  time.Duration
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
		return startAgyStreamSession(ctx, f.s.agentBin(agentAgy), opts)
	case agentCodex:
		return startCodexAppServerSession(ctx, f.s.agentBin(agentCodex), opts)
	default:
		return nil, fmt.Errorf("不支持的工作流 CLI: %s", opts.Endpoint.Agent)
	}
}

func (f *realWfRunnerFactory) RunHeadlessJSON(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	switch normAgent(opts.Endpoint.Agent) {
	case agentClaude:
		return runClaudeHeadlessJSON(ctx, f.s.claudeBin(), opts)
	case agentAgy:
		return runAgyHeadlessJSON(ctx, f.s.agentBin(agentAgy), opts)
	case agentCodex:
		return runCodexHeadlessJSON(ctx, f.s.agentBin(agentCodex), opts)
	default:
		return HeadlessReviewOutput{}, fmt.Errorf("不支持的审查 CLI: %s", opts.Endpoint.Agent)
	}
}

// cleanChildEnv 复用项目既有 childEnv()：彻底剔除 RCWEB_* 机密与会话标记，再补上非交互沙箱标志。
func cleanChildEnv() []string {
	return childEnv("IS_SANDBOX=1", "GIT_TERMINAL_PROMPT=0")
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
	c.opts.CB.OnPermission(perm, func(allow bool, note string) {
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
				Type      string          `json:"type"`
				Subtype   string          `json:"subtype"`
				RequestID string          `json:"request_id"`
				Request   json.RawMessage `json:"request"`
				SessionID string          `json:"session_id"`
				Model     string          `json:"model"`
				IsError   bool            `json:"is_error"`
				Result    string          `json:"result"`
				Message   json.RawMessage `json:"message"`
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
			case "assistant":
				c.handleAssistantMessage(ev.Message, &lastText)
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

func (c *claudeStreamSession) handleAssistantMessage(raw json.RawMessage, lastText *strings.Builder) {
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
	"basename", "dirname", "realpath", "sort", "uniq", "cut", "diff", "cmp", "jq", "nl", "column",
	"grep", "egrep", "fgrep", "rg", "find", "fd",
}

var agyPlanReadOnlyGitSubcommands = []string{
	"log", "show", "diff", "status", "ls-files", "ls-tree", "grep",
	"blame", "rev-parse", "describe", "shortlog", "cat-file", "merge-base", "rev-list",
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

// agyPlanReadOnlySettings 生成只读白名单。agy 的白名单只认字面前缀、不支持通配符，
// 模型又很爱写 `git -C <仓库绝对路径> log`，所以把工作目录原样拼进 `git -C <dir> <子命令>`；
// 只放这一个目录，不放任意 `git -C`，免得 `git -C 别处 push` 之类也跟着过。
func agyPlanReadOnlySettings(workDir string) string {
	dirs := agyGitCDirs(workDir)
	allow := make([]string, 0, len(agyPlanReadOnlyCommands)+len(agyPlanReadOnlyGitSubcommands)*(1+len(dirs)))
	for _, c := range agyPlanReadOnlyCommands {
		allow = append(allow, "command("+c+")")
	}
	for _, sub := range agyPlanReadOnlyGitSubcommands {
		allow = append(allow, "command(git "+sub+")")
		for _, d := range dirs {
			allow = append(allow, "command(git -C "+d+" "+sub+")")
		}
	}
	raw, _ := json.Marshal(map[string]any{"permissions": map[string]any{"allow": allow}})
	return string(raw)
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
		b.WriteString("单条只读命令（ls、cat、head、grep、rg、find、git log / show / diff / status 等）可以直接用，别用管道或 && 串上不在这个范围里的命令。")
		b.WriteString("命令本来就在当前工作目录执行，git 直接写 `git log ...` 就行，不用加 `-C`。")
	}
	b.WriteString("如果确实非跑某条命令不可，就在回复里说明需要哪条命令、为什么，然后结束本轮。")
	return b.String()
}

type agyStreamSession struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	lines   chan string
	readErr chan error
	done    chan struct{}
	exited  chan struct{}
	mu      sync.Mutex // 仅保护生命周期状态（closed / sid），绝不包裹阻塞写
	writeMu sync.Mutex // 仅串行化 stdin 写入，Close() 无需等待 writeMu
	turnSem chan struct{}
	sid     string
	closed  bool
	opts    StreamStartOpts
	subs    map[string]WorkflowSubagent
	stderr  *limitedBuffer
}

func startAgyStreamSession(ctx context.Context, bin string, opts StreamStartOpts) (*agyStreamSession, error) {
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
	if opts.ResumeID != "" {
		args = append(args, "--resume", opts.ResumeID)
	}
	switch opts.Endpoint.PermissionMode {
	case "bypassPermissions":
		args = append(args, "--dangerously-skip-permissions")
	case "plan":
		args = append(args, "--mode", "plan", "--sandbox", "--settings", agyPlanReadOnlySettings(opts.WorkDir))
	case "accept-edits", "acceptEdits":
		args = append(args, "--mode", "accept-edits")
	case "", "auto":
		args = append(args, "--mode", "auto")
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
	sess := &agyStreamSession{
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
		return nil, fmt.Errorf("启动 agy 失败: %w", err)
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

func (a *agyStreamSession) SessionID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sid
}

func (a *agyStreamSession) WorkDir() string { return a.opts.WorkDir }

func (a *agyStreamSession) Alive() bool {
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	if closed {
		return false
	}
	select {
	case <-a.exited:
		return false
	default:
		return true
	}
}

func (a *agyStreamSession) writeLine(ctx context.Context, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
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
		_, werr := a.stdin.Write(payload)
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
	}
}

func (a *agyStreamSession) SendTurn(ctx context.Context, text string) (StreamTurnResult, error) {
	if err := acquireTurnSem(ctx, a.turnSem, a.done); err != nil {
		return StreamTurnResult{SessionID: a.SessionID(), IsError: true, Error: err.Error()}, err
	}
	defer func() { <-a.turnSem }()

	payload := map[string]any{
		"event": "user",
		"message": map[string]any{
			"role":    "user",
			"content": text,
		},
	}
	if err := a.writeLine(ctx, payload); err != nil {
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

	for {
		select {
		case <-ctx.Done():
			_ = a.Close()
			return StreamTurnResult{SessionID: a.SessionID(), IsError: true, Error: ctx.Err().Error()}, ctx.Err()
		case line, ok := <-a.lines:
			if !ok {
				var rerr error
				select {
				case rerr = <-a.readErr:
				default:
				}
				errMsg := strings.TrimSpace(a.stderr.String())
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
				// 这里替它续一句话让它换只读工具接着做；续够次数还被拒就当出错报上去，别把半截开场白当成回复。
				// denied_actions 是会话累计的、response 被拒时也可能有开场白，判断规则见 agyAttempt.wasDenied。
				if !isErr && att.wasDenied(len(ev.Result.DeniedActions), ev.Result.Response) {
					denied := att.deniedList()
					what := strings.Join(denied, "；")
					if what == "" {
						for _, d := range ev.Result.DeniedActions {
							what += d.DisplayName + "(" + d.Action + ") "
						}
						what = strings.TrimSpace(what)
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
					follow := agyDeniedContinuePrompt(denied, a.opts.Endpoint.PermissionMode == "plan")
					if strings.TrimSpace(resp) != "" {
						lastResp = resp
					}
					att = newAgyAttempt()
					if err := a.writeLine(ctx, map[string]any{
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
	if a.cmd != nil && a.cmd.Process != nil {
		_ = syscall.Kill(-a.cmd.Process.Pid, syscall.SIGINT)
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
	_ = a.stdin.Close()
	a.mu.Unlock()
	terminateStreamProc(a.cmd, a.exited)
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
		c.opts.CB.OnPermission(req, func(allow bool, _ string) {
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
		return HeadlessReviewOutput{RawLog: rawOut + "\n" + rawErr}, fmt.Errorf("claude 审查失败: %v (%s)", err, oneLine(rawErr, 200))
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
		"请改用内置只读文件工具（如 read_file / grep_search / find_by_name）结合已提供的 diff 与前置测试日志继续完成审查，" +
		"并严格按照提供的 JSON Schema 返回最终 JSON 结论。"
}

func runAgyHeadlessJSON(ctx context.Context, bin string, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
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
		"--settings", agyPlanReadOnlySettings(opts.WorkDir),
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
			return HeadlessReviewOutput{RawLog: rawLogs.String()}, fmt.Errorf("agy 审查失败: %v (%s)", err, oneLine(rawErr, 200))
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
		return HeadlessReviewOutput{RawLog: rawLog}, fmt.Errorf("codex 审查失败: %v (%s)", err, oneLine(errBuf.String(), 200))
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
