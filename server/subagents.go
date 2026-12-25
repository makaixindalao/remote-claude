package main

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// 子代理（Agent / Task 工具派出去的）：claude 把每个子代理的来回写在
// <会话文件去掉 .jsonl>/subagents/agent-<agentId>.jsonl，旁边的 .meta.json 记着类型、描述和派它的那次 tool_use id。
//
//   - 哪些还在跑：跟着主会话文件读（见 room.syncLocked → noteAgents）。Agent 调用发出去算开始；同步的等到它的
//     tool_result 算完，后台的（run_in_background）tool_result 只是「已启动」，等 <task-notification> 报了状态才算完，
//     TaskStop 停掉的也算完；SendMessage 能把停了的子代理叫回来接着干（结果里带 resumedAgentId），那就又算在跑。
//     rcweb 起来之前就结束、又没留下通知的，看它的文件一刻钟没动就不算了
//   - 在干嘛：读它文件的最后一截，最近一次调用的工具（或者最近说的话）
//   - 点开看过程：/api/chats/{id}/agent、/api/session/agent 按 tool_use id 找到它的文件，和会话记录一样分页、精简

// 后台命令（Bash 的 run_in_background）也记在这张表里（Kind = shell）：结果里带 backgroundTaskId，完了同样有
// <task-notification>、也能被 TaskStop 停掉。它不写自己的会话文件、可以一跑一小时不出声，所以不按「一刻钟没动」判断，
// 而是看 TUI 状态栏上那个「N shells」（见 chat.go lookAtPane、runningTasks）。
// 监视（Monitor 工具：后台跑一条命令，有输出就叫 claude 一声）也是后台命令，Type = monitor；状态栏上写的是「N monitor」，
// 结果里的 id 叫 taskId，中途每条 <task-notification> 只是报事件（没有 status），到点了报一句 [Monitor expired …]
type Subagent struct {
	Kind        string `json:"kind,omitempty"` // 空 = 子代理，shell = 后台命令（Type = monitor 的是监视）
	ToolUseID   string `json:"toolUseId"`
	AgentID     string `json:"agentId,omitempty"`
	Type        string `json:"type,omitempty"` // subagent_type：general-purpose、Explore …
	Description string `json:"description,omitempty"`
	Background  bool   `json:"background,omitempty"`
	StartedAt   int64  `json:"startedAt"`
	Step        string `json:"step,omitempty"`      // 最近一次调用的工具：「Bash · go test ./...」，或者最近说的一句话
	UpdatedAt   int64  `json:"updatedAt,omitempty"` // 它的文件最后一次写入

	done      bool
	finalized bool            // 已收到明确终态（完成/失败/停止通知）：阻止迟到的 tool_result 或失败的 TaskStop 复活该任务
	stoppedBy string          // 被哪个 TaskStop tool_use 停掉的：若那次 TaskStop 返回 is_error 且未 finalized，恢复成还在跑
	resumedBy map[string]bool // 已消费过的 SendMessage tool_use id 集合：防止跨代重复/迟到回执复活已终结子代理
}

const agentStale = 15 * time.Minute

var (
	notifBlockRe     = regexp.MustCompile(`(?s)<task-notification>(.*?)</task-notification>`)
	notifTaskRe      = regexp.MustCompile(`<task-id>([^<]+)</task-id>`)
	notifToolRe      = regexp.MustCompile(`<tool-use-id>([^<]+)</tool-use-id>`)
	notifStatusRe    = regexp.MustCompile(`<status>([^<]+)</status>`)
	claudeBgLaunchRe = regexp.MustCompile(`^(?i)command running in background with ID:\s*([A-Za-z0-9_-]{3,})(?:[\s.,;]|$)`)
	claudeAgentIDRe  = regexp.MustCompile(`(?i)\bagentId\s*:\s*([A-Za-z0-9_-]{3,})`)
)

// extractClaudeBgTaskID 仅从 Claude 明确的后台启动回执或显式后台 JSON 字段提取任务 ID，
// 绝不对普通前台命令的任意 stdout（如 grep 输出的历史日志）匹配子串或泛化 task_id。
func extractClaudeBgTaskID(text string, explicitBg bool) string {
	trimmed := strings.TrimSpace(text)
	var m map[string]any
	if json.Unmarshal([]byte(trimmed), &m) == nil {
		keys := []string{"backgroundTaskId", "background_task_id"}
		if explicitBg {
			keys = append(keys, "taskId", "task_id")
		}
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	if explicitBg {
		if sub := claudeBgLaunchRe.FindStringSubmatch(trimmed); sub != nil {
			return strings.TrimSpace(sub[1])
		}
	}
	return ""
}

func extractClaudeAgentID(text string, explicitBg bool) string {
	var m map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(text)), &m) == nil {
		for _, k := range []string{"agentId", "agent_id"} {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	if explicitBg {
		if sub := claudeAgentIDRe.FindStringSubmatch(text); sub != nil {
			return strings.TrimSpace(sub[1])
		}
	}
	return ""
}

// agentRecord：主会话文件一行里和子代理有关的
type agentRecord struct {
	Type          string          `json:"type"`
	IsSidechain   bool            `json:"isSidechain"`
	Timestamp     string          `json:"timestamp"`
	ToolUseResult json.RawMessage `json:"toolUseResult"`
	Message       *struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	// 插进这一轮的通知（queued_command）：后台任务在 Claude 忙的时候做完，通知就走这里，不是 user 消息
	Attachment *struct {
		Type   string          `json:"type"`
		Prompt json.RawMessage `json:"prompt"`
	} `json:"attachment"`
}

// noteAgents 按主会话文件的一行更新子代理表（key 是派它的 tool_use id）
func noteAgents(agents map[string]*Subagent, line []byte) {
	var r agentRecord
	if json.Unmarshal(line, &r) != nil || r.IsSidechain {
		return
	}
	noteRecord(agents, &r, false)
}

// noteSideAgents：子代理自己那个文件里的一行（整份都是 sidechain，见 room.syncAgentFilesLocked）。
// 只收它起的后台命令：子代理再派的子代理跟着它一起结束，用不着单独记
func noteSideAgents(agents map[string]*Subagent, line []byte) {
	var r agentRecord
	if json.Unmarshal(line, &r) != nil {
		return
	}
	noteRecord(agents, &r, true)
}

// noteRecord：shellsOnly = 只收后台命令
func noteRecord(agents map[string]*Subagent, r *agentRecord, shellsOnly bool) {
	if r.Type == "attachment" {
		var text string
		if r.Attachment != nil && r.Attachment.Type == "queued_command" && json.Unmarshal(r.Attachment.Prompt, &text) == nil {
			noteTaskDone(agents, text)
		}
		return
	}
	if r.Message == nil {
		return
	}
	var text string
	var blocks []struct {
		Type      string          `json:"type"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
		ToolUseID string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
		IsError   bool            `json:"is_error"`
		Text      string          `json:"text"`
	}
	if json.Unmarshal(r.Message.Content, &text) != nil {
		_ = json.Unmarshal(r.Message.Content, &blocks)
	}
	switch r.Type {
	case "assistant":
		for _, b := range blocks {
			if b.Type != "tool_use" {
				continue
			}
			switch b.Name {
			case "Bash":
				if existing := agents[b.ID]; existing != nil && existing.finalized {
					continue
				}
				var in struct {
					Command     string `json:"command"`
					Description string `json:"description"`
					Background  any    `json:"run_in_background"`
				}
				_ = json.Unmarshal(b.Input, &in)
				bg := in.Background == true || in.Background == "true"
				// 前台的也记一条，但先标成结束（done）：claude 等不动的前台命令会挪到后台接着跑，
				// 那时候才有 backgroundTaskId（见下面的 tool_result）。不记的话页面上只能说「认不出是哪条」
				agents[b.ID] = &Subagent{Kind: "shell", ToolUseID: b.ID, Description: in.Description, Step: oneLine(in.Command, 120),
					Background: bg, StartedAt: stampedAt("", r.Timestamp).t, done: !bg}
			case "Monitor":
				if existing := agents[b.ID]; existing != nil && existing.finalized {
					continue
				}
				var in struct {
					Command     string `json:"command"`
					Description string `json:"description"`
				}
				_ = json.Unmarshal(b.Input, &in)
				agents[b.ID] = &Subagent{Kind: "shell", Type: "monitor", ToolUseID: b.ID, Description: in.Description, Step: oneLine(in.Command, 120),
					Background: true, StartedAt: stampedAt("", r.Timestamp).t}
			case "Agent", "Task":
				if shellsOnly {
					continue
				}
				if existing := agents[b.ID]; existing != nil && existing.finalized {
					continue
				}
				var in struct {
					Description string `json:"description"`
					Type        string `json:"subagent_type"`
					Background  any    `json:"run_in_background"` // true，或者字符串 "true"
				}
				_ = json.Unmarshal(b.Input, &in)
				bg := in.Background == true || in.Background == "true"
				agents[b.ID] = &Subagent{ToolUseID: b.ID, Type: in.Type, Description: in.Description, Background: bg, StartedAt: stampedAt("", r.Timestamp).t}
			case "TaskStop":
				var in struct {
					TaskID string `json:"task_id"`
				}
				_ = json.Unmarshal(b.Input, &in)
				for _, a := range agents {
					if in.TaskID != "" && (a.AgentID == in.TaskID || a.ToolUseID == in.TaskID) && !a.done {
						a.done, a.stoppedBy = true, b.ID
					}
				}
			}
		}
	case "user":
		for _, b := range blocks {
			if b.Type == "text" {
				text += b.Text
			}
			if b.Type != "tool_result" {
				continue
			}
			var res struct {
				IsAsync      bool   `json:"isAsync"`
				AgentID      string `json:"agentId"`
				Resumed      string `json:"resumedAgentId"`
				TaskID       string `json:"backgroundTaskId"` // 后台命令
				Monitor      string `json:"taskId"`           // 监视
				IsAsyncSnake bool   `json:"is_async"`
				AgentIDSnake string `json:"agent_id"`
				ResumedSnake string `json:"resumed_agent_id"`
				TaskIDSnake  string `json:"background_task_id"`
				MonitorSnake string `json:"task_id"`
			}
			trimmedRes := bytes.TrimSpace(r.ToolUseResult)
			hasObjRes := len(trimmedRes) > 0 && trimmedRes[0] == '{'
			if hasObjRes {
				_ = json.Unmarshal(trimmedRes, &res)
			}
			resumed := cmp.Or(res.Resumed, res.ResumedSnake)
			if resumed != "" {
				if !shellsOnly {
					resumeAgent(agents, resumed, b.ToolUseID, stampedAt("", r.Timestamp).t)
				}
				continue
			}
			// TaskStop 被拒绝或执行出错：把刚才标成结束、且尚未收到真实终态通知的任务恢复成还在跑
			if b.ToolUseID != "" {
				for _, sa := range agents {
					if sa.stoppedBy == b.ToolUseID {
						sa.stoppedBy = ""
						if b.IsError {
							if !sa.finalized {
								sa.done = false
							}
						} else {
							sa.done, sa.finalized = true, true
						}
					}
				}
			}
			a := agents[b.ToolUseID]
			if a == nil || a.finalized {
				continue
			}
			if a.Kind == "shell" {
				if b.IsError {
					a.done, a.finalized = true, true
					continue
				}
				resTxt := resultText(b.Content)
				tid := cmp.Or(res.TaskID, res.TaskIDSnake, res.Monitor, res.MonitorSnake)
				if tid == "" && !hasObjRes {
					tid = extractClaudeBgTaskID(resTxt, a.Background)
				}
				if tid != "" {
					a.AgentID = tid
					if ph, ok := agents["task:"+tid]; ok && ph != a {
						if ph.finalized {
							a.done, a.finalized = true, true
						}
						delete(agents, "task:"+tid)
					}
					if !a.finalized && a.done {
						// 前台跑的，claude 等到超时就把它挪到后台（结果里带 backgroundTaskId）：从现在起是一条后台命令。
						// StartedAt 不动 —— 它从发出那一刻就在跑，页面上要显示的是这个
						a.done, a.Background = false, true
					}
				} else if a.AgentID != "" {
					// stream-json 的 system/task_started 可能先于 tool_result 填好了 task_id：保留在跑态
					a.done, a.Background = false, true
				} else if a.Background && !hasObjRes && strings.Contains(strings.ToLower(resTxt), "background") {
					// 显式后台启动且纯文本回报已在后台运行、无结构化 tool_use_result 时保留在跑
					a.done = false
				} else {
					// 真在后台跑起来了才有 task id；被拦下、出错或同步跑完的就没有
					a.done, a.finalized = true, true
				}
				continue
			}
			resTxt := resultText(b.Content)
			aid := cmp.Or(res.AgentID, res.AgentIDSnake)
			if aid == "" && !b.IsError {
				aid = extractClaudeAgentID(resTxt, a.Background)
			}
			if aid != "" {
				a.AgentID = aid
				if ph, ok := agents["task:"+aid]; ok && ph != a {
					if ph.finalized {
						a.done, a.finalized = true, true
					}
					delete(agents, "task:"+aid)
				}
			}
			if a.finalized {
				continue
			}
			isAsync := res.IsAsync || res.IsAsyncSnake ||
				(!hasObjRes && a.Background && !b.IsError && (a.AgentID != "" || strings.Contains(strings.ToLower(resTxt), "async")))
			if isAsync && !b.IsError {
				a.Background = true // 后台的：这只是「已启动」
			} else {
				a.done, a.finalized = true, true
			}
		}
		noteTaskDone(agents, text)
	}
}

// noteTaskDone：<task-notification> 报了做完（或失败、被停）的，标成结束。
// 一条消息里可能拼着多段 <task-notification>（比如一段 completed、一段 running / monitor 事件），逐段各自按本段状态处理
func noteTaskDone(agents map[string]*Subagent, text string) {
	if !strings.Contains(text, "<task-notification>") {
		return
	}
	var blocks []string
	for _, m := range notifBlockRe.FindAllStringSubmatch(text, -1) {
		blocks = append(blocks, m[1])
	}
	if len(blocks) == 0 {
		// 没闭合的退化成整段处理
		blocks = []string{text}
	}
	taskIDs := map[string]bool{}
	toolIDs := map[string]bool{}
	for _, blk := range blocks {
		// 监视中途报事件的通知没有 status，那不算完；到点了的那句 [Monitor expired …] 才算
		st := notifStatusRe.FindStringSubmatch(blk)
		if (st == nil || st[1] == "running") && !strings.Contains(blk, "<event>[Monitor expired") {
			continue
		}
		for _, m := range notifTaskRe.FindAllStringSubmatch(blk, -1) {
			taskIDs[m[1]] = true
		}
		for _, m := range notifToolRe.FindAllStringSubmatch(blk, -1) {
			toolIDs[m[1]] = true
		}
	}
	if len(taskIDs) == 0 && len(toolIDs) == 0 {
		return
	}
	matchedTask := map[string]bool{}
	matchedTool := map[string]bool{}
	for _, a := range agents {
		if toolIDs[a.ToolUseID] || taskIDs[a.ToolUseID] || (a.AgentID != "" && (taskIDs[a.AgentID] || toolIDs[a.AgentID])) {
			a.done, a.finalized, a.stoppedBy = true, true, ""
			if a.AgentID != "" {
				matchedTask[a.AgentID] = true
			}
			if a.ToolUseID != "" {
				matchedTool[a.ToolUseID] = true
			}
		}
	}
	// 终态通知早于 tool_result 关联 AgentID 时，留存墓碑记录供后续关联时立即合并销账
	for tid := range taskIDs {
		if !matchedTask[tid] {
			if existing := agents["task:"+tid]; existing != nil {
				existing.done, existing.finalized, existing.stoppedBy = true, true, ""
			} else {
				agents["task:"+tid] = &Subagent{ToolUseID: "task:" + tid, AgentID: tid, done: true, finalized: true}
			}
		}
	}
	for tuid := range toolIDs {
		if !matchedTool[tuid] {
			if existing := agents[tuid]; existing != nil {
				existing.done, existing.finalized, existing.stoppedBy = true, true, ""
			} else {
				agents[tuid] = &Subagent{ToolUseID: tuid, done: true, finalized: true}
			}
		}
	}
}

// resumeAgent：SendMessage 把一个子代理叫回来了。之前没见过它（派它的那次在更早的会话里）就按 agentId 记一条；
// 按 callID（SendMessage 的 tool_use_id）集合做跨代幂等保护，避免任何历史迟到/重复回执复活已经重新结束的子代理。
func resumeAgent(agents map[string]*Subagent, id, callID string, at int64) {
	for _, a := range agents {
		if a.AgentID == id && a.ToolUseID != "task:"+id {
			if callID != "" && a.resumedBy[callID] {
				return
			}
			delete(agents, "task:"+id)
			if callID != "" {
				if a.resumedBy == nil {
					a.resumedBy = map[string]bool{}
				}
				a.resumedBy[callID] = true
			}
			a.done, a.finalized, a.stoppedBy, a.StartedAt, a.UpdatedAt, a.Background = false, false, "", at, at, true
			return
		}
	}
	delete(agents, "task:"+id)
	sa := &Subagent{AgentID: id, Background: true, StartedAt: at, UpdatedAt: at}
	if callID != "" {
		sa.resumedBy = map[string]bool{callID: true}
	}
	agents["agent:"+id] = sa
}

// syncAgentFilesLocked：子代理自己那些文件（subagents/agent-*.jsonl）里起的后台命令也收进同一张表。
// 这些调用不写在主会话文件里，可子代理交完活结束以后它起的后台命令还在转，TUI 状态栏照样算在「N shells」里 ——
// 不收的话页面上就是标着「后台运行中」却一条也列不出来。
// 只在状态栏的数对不上时才来扫一遍（见 runningTasksLocked）：按文件记着读到哪儿了，之后每次只读新追加的那段。
// 返回这次有没有认出新东西
func (rm *room) syncAgentFilesLocked() bool {
	if rm.path == "" {
		return false
	}
	files, _ := filepath.Glob(filepath.Join(subagentDir(rm.path), "agent-*.jsonl"))
	if len(files) == 0 {
		return false
	}
	if rm.agentOff == nil {
		rm.agentOff = map[string]int64{}
	}
	if rm.agents == nil {
		rm.agents = map[string]*Subagent{}
	}
	noted := false
	for _, p := range files {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		off := rm.agentOff[p]
		if fi.Size() < off { // 文件变短了（不该发生）：从头来
			off = 0
		}
		if fi.Size() == off {
			continue
		}
		if noteSideFile(rm.agents, p, &off) {
			noted = true
		}
		rm.agentOff[p] = off
	}
	return noted
}

// noteSideFile 从 off 读到最后一个完整的行；行可能很长（几 MB），逐行读，不整份装进内存
func noteSideFile(agents map[string]*Subagent, path string, off *int64) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if _, err := f.Seek(*off, io.SeekStart); err != nil {
		return false
	}
	noted := false
	br := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			return noted // 最后一行还没写完：下次接着这儿读
		}
		*off += int64(len(line))
		for _, k := range sideKeys {
			if bytes.Contains(line, k) {
				noteSideAgents(agents, line)
				noted = true
				break
			}
		}
	}
}

// 子代理文件里只有这几种行要看：起后台命令 / 监视的，和报它们结束的
var sideKeys = [][]byte{[]byte("run_in_background"), []byte(`"Monitor"`), []byte("backgroundTaskId"), []byte(`"taskId"`), []byte("task-notification")}

// ---- 找子代理的文件 ----

func subagentDir(sessionFile string) string {
	return filepath.Join(strings.TrimSuffix(sessionFile, ".jsonl"), "subagents")
}

// agentMetas：tool_use id → agentId，按目录缓存，目录变了（多了子代理）再读
var agentMetas struct {
	sync.Mutex
	m map[string]agentMetaCache
}

type agentMetaCache struct {
	mtime  time.Time
	byTool map[string]string
	types  map[string]string // agentId → agentType（同步子代理的结果里没有 agentId 时也能显示类型）
}

func agentByTool(sessionFile, toolUseID string) string {
	dir := subagentDir(sessionFile)
	fi, err := os.Stat(dir)
	if err != nil {
		return ""
	}
	agentMetas.Lock()
	defer agentMetas.Unlock()
	if agentMetas.m == nil {
		agentMetas.m = map[string]agentMetaCache{}
	}
	c, ok := agentMetas.m[dir]
	if !ok || !c.mtime.Equal(fi.ModTime()) {
		c = agentMetaCache{mtime: fi.ModTime(), byTool: map[string]string{}, types: map[string]string{}}
		files, _ := filepath.Glob(filepath.Join(dir, "agent-*.meta.json"))
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			var m struct {
				ToolUseID string `json:"toolUseId"`
				AgentType string `json:"agentType"`
			}
			if json.Unmarshal(data, &m) != nil || m.ToolUseID == "" {
				continue
			}
			id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "agent-"), ".meta.json")
			c.byTool[m.ToolUseID] = id
			c.types[id] = m.AgentType
		}
		agentMetas.m[dir] = c
	}
	return c.byTool[toolUseID]
}

type agentMetaFile struct {
	ToolUseID   string `json:"toolUseId"`
	AgentType   string `json:"agentType"`
	Description string `json:"description"`
}

func agentMeta(sessionFile, agentID string) *agentMetaFile {
	p := agentFile(sessionFile, agentID)
	if p == "" {
		return nil
	}
	data, err := os.ReadFile(strings.TrimSuffix(p, ".jsonl") + ".meta.json")
	if err != nil {
		return nil
	}
	var m agentMetaFile
	if json.Unmarshal(data, &m) != nil {
		return nil
	}
	return &m
}

func agentFile(sessionFile, agentID string) string {
	if agentID == "" || strings.ContainsAny(agentID, "/\\.") {
		return ""
	}
	return filepath.Join(subagentDir(sessionFile), "agent-"+agentID+".jsonl")
}

// agentStep：子代理最近在干嘛 —— 文件最后一截里最近的一次工具调用，或者最近说的一句话
func agentStep(path string) (step string, updated int64) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", 0
	}
	const tail = 96 << 10
	if fi.Size() > tail {
		_, _ = f.Seek(fi.Size()-tail, io.SeekStart)
	}
	data, _ := io.ReadAll(f)
	lines := strings.Split(string(data), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		var r record
		if json.Unmarshal([]byte(lines[i]), &r) != nil || r.Type != "assistant" || r.Message == nil {
			continue
		}
		var blocks []rawBlock
		if json.Unmarshal(r.Message.Content, &blocks) != nil {
			continue
		}
		for j := len(blocks) - 1; j >= 0; j-- {
			b := blocks[j]
			switch {
			case b.Type == "tool_use":
				if hint := inputHint(b.Input); hint != "" {
					return b.Name + " · " + hint, fi.ModTime().UnixMilli()
				}
				return b.Name, fi.ModTime().UnixMilli()
			case b.Type == "text" && strings.TrimSpace(b.Text) != "":
				return oneLine(b.Text, 120), fi.ModTime().UnixMilli()
			}
		}
	}
	return "", fi.ModTime().UnixMilli()
}

// inputHint：工具参数里最能说明在干嘛的一个短字段
func inputHint(raw json.RawMessage) string {
	var in map[string]any
	if json.Unmarshal(raw, &in) != nil {
		return ""
	}
	for _, k := range []string{"description", "command", "file_path", "path", "pattern", "query", "url", "prompt"} {
		if v, ok := in[k].(string); ok && strings.TrimSpace(v) != "" {
			return oneLine(v, 100)
		}
	}
	return ""
}

// runningAgents：还在跑的子代理，补上文件、最近一步；按开始时间排（历史文件回放路径启用 15 分钟陈旧淘汰）
func runningAgents(sessionFile string, agents map[string]*Subagent) []Subagent {
	return runningAgentsWithOpts(sessionFile, agents, true)
}

// runningAgentsWithOpts：pruneStale=false 供当前存活的原生流驱动使用，
// 明确启动且未收到终态通知的活跃子代理绝不因静默 15 分钟被误判结束或触发休眠杀进程。
func runningAgentsWithOpts(sessionFile string, agents map[string]*Subagent, pruneStale bool) []Subagent {
	out := []Subagent{}
	now := time.Now()
	for _, a := range agents {
		if a.done || a.finalized {
			continue
		}
		if a.Kind == "shell" {
			c := *a
			c.resumedBy = nil
			out = append(out, c)
			continue
		}
		if a.AgentID == "" {
			a.AgentID = agentByTool(sessionFile, a.ToolUseID)
		}
		if a.ToolUseID == "" { // 叫回来的、派它的那次不在这个会话文件里：类型、描述从 .meta.json 补
			if m := agentMeta(sessionFile, a.AgentID); m != nil {
				a.ToolUseID, a.Type, a.Description = m.ToolUseID, m.AgentType, m.Description
			}
		}
		c := *a
		c.resumedBy = nil
		step, updated := agentStep(agentFile(sessionFile, a.AgentID))
		if step != "" && (c.Step == "" || updated >= c.UpdatedAt) {
			c.Step = step
		}
		if updated > c.UpdatedAt {
			c.UpdatedAt = updated
		}
		if pruneStale {
			last := max(c.UpdatedAt, c.StartedAt)
			if last > 0 && now.Sub(time.UnixMilli(last)) > agentStale {
				a.done = true // 早就不动了：多半是 rcweb 起来之前就结束了，又没留下通知
				continue
			}
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt < out[j].StartedAt })
	return out
}

// ---- HTTP：子代理的过程 ----

func readAgentEntries(path string) ([]Entry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Entry
	err = eachLine(f, 32<<20, func(line []byte) bool {
		var r record
		if json.Unmarshal(line, &r) == nil {
			if e := entryFrom(&r, true); e != nil {
				out = append(out, *e)
			}
		}
		return true
	})
	if n := len(out) - sessionLimit; n > 0 {
		out = out[n:]
	}
	return out, err
}

// writeCodexAgent：Codex 子代理的过程（rollout JSONL），按 tool=<派它的调用 id> 或 agent=<子线程 id>
func (s *Server) writeCodexAgent(w http.ResponseWriter, r *http.Request, sessionID, sessionFile, cwd string) {
	q := r.URL.Query()
	id := subagentParam(q)
	if id == "" {
		if tool := q.Get("tool"); tool != "" {
			if strings.HasPrefix(tool, "codex:") {
				id = strings.TrimPrefix(tool, "codex:")
			} else {
				id = s.codexNativeSubagentID(sessionID, tool)
				if id == "" && sessionFile != "" {
					if f, err := os.Open(sessionFile); err == nil {
						var cr codexReader
						_ = eachLine(f, 32<<20, func(line []byte) bool {
							cr.line(line)
							return true
						})
						_ = f.Close()
						if sub := cr.subs[tool]; sub != nil && len(sub.agents) > 0 {
							id = sub.agents[0]
						}
					}
				}
			}
		}
	}
	cf, ok := s.codexByID(id)
	if !ok && id != "" {
		s.codex.mu.Lock()
		s.codex.at = time.Time{}
		s.codex.mu.Unlock()
		cf, ok = s.codexByID(id)
	}
	if !ok {
		if id != "" && s.codexNativeSubagentLive(sessionID, id) {
			writeJSON(w, map[string]any{"agentId": id, "page": pageOf(nil, 0, 0, 1)})
			return
		}
		writeErr(w, http.StatusNotFound, "找不到这个子代理的记录")
		return
	}
	entries, _, err := readCodexEntries(cf.path, 0)
	if err != nil {
		writeErr(w, http.StatusNotFound, "读不了这个子代理的记录")
		return
	}
	if q.Get("ids") != "" {
		tools := findTools(entries, toolIDs(r))
		s.anchorTools(tools, cwd)
		writeJSON(w, map[string]any{"tools": tools})
		return
	}
	before, limit := pageParams(r)
	writeJSON(w, map[string]any{"agentId": cf.id, "page": pageOf(entries, 0, before, limit)})
}

// writeAgent：?tool=<派它的 tool_use id>（或 agent=<agentId>）给一页（before= 往上翻）；再带 ids= 就是取那几个工具的全文
func (s *Server) writeAgent(w http.ResponseWriter, r *http.Request, agent, sessionID, sessionFile, cwd string) {
	switch normAgent(agent) {
	case agentAgy:
		s.writeAgyAgent(w, r, sessionFile, cwd) // agy 的子代理各是一个会话库
		return
	case agentCodex:
		s.writeCodexAgent(w, r, sessionID, sessionFile, cwd) // codex 的子代理各是一份 rollout
		return
	case agentOmp:
		s.writeOmpAgent(w, r, sessionFile, cwd)
		return
	case agentOpencode:
		s.writeOpencodeAgent(w, r, sessionID, sessionFile, cwd)
		return
	case agentDsh:
		s.writeDshAgent(w, r, sessionID, cwd)
		return
	}
	q := r.URL.Query()
	id := subagentParam(q)
	if id == "" {
		id = agentByTool(sessionFile, q.Get("tool"))
	}
	path := agentFile(sessionFile, id)
	if path == "" {
		writeErr(w, http.StatusNotFound, "找不到这个子代理的记录")
		return
	}
	entries, err := readAgentEntries(path)
	if err != nil {
		writeErr(w, http.StatusNotFound, "读不了这个子代理的记录")
		return
	}
	if q.Get("ids") != "" {
		tools := findTools(entries, toolIDs(r))
		s.anchorTools(tools, cwd)
		writeJSON(w, map[string]any{"tools": tools})
		return
	}
	before, limit := pageParams(r)
	writeJSON(w, map[string]any{"agentId": id, "page": pageOf(entries, 0, before, limit)})
}

// subagentParam：要看哪个子代理（agent=）。会话记录页的查询串里本来就带着 agent=claude / agy / omp / opencode（是哪种 CLI 的会话），
// 那个不算：取最后一个不是 CLI 名字的
func subagentParam(q url.Values) string {
	vals := q["agent"]
	for i := len(vals) - 1; i >= 0; i-- {
		if v := vals[i]; v != "" && !validAgent(v) {
			return v
		}
	}
	return ""
}

// GET /api/chats/{id}/agent?tool=
func (s *Server) handleChatAgent(w http.ResponseWriter, r *http.Request) {
	a, ok := s.status.chat(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个对话")
		return
	}
	s.writeAgent(w, r, a.Agent, a.SessionID, s.transcriptPath(a), a.Cwd)
}

// GET /api/session/agent?project=&id=&tool=&agent=（会话记录页；agent 不写是 claude）
func (s *Server) handleSessionAgent(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path, ok := s.projectPath(q.Get("project"))
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个项目")
		return
	}
	kind := agentClaude
	if a := normAgent(q.Get("agent")); validAgent(a) {
		kind = a
	}
	info, ok := s.findSession(path, kind, q.Get("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个会话")
		return
	}
	cwd := info.Cwd
	if !isDir(cwd) || !underDir(path, cwd) {
		cwd = path
	}
	s.writeAgent(w, r, info.Agent, info.ID, info.path, cwd)
}
