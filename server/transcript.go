package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

// 会话 JSONL 的一行，和 stream-json 里 user / assistant 事件是同一个形状 ——
// 历史记录和实时聊天因此共用这一套解析，前端也只认一种 Entry。

type Block struct {
	T       string          `json:"t"` // text | thinking | tool_use | tool_result | image
	Text    string          `json:"text,omitempty"`
	ID      string          `json:"id,omitempty"`
	Name    string          `json:"name,omitempty"`
	Input   json.RawMessage `json:"input,omitempty"`
	IsError bool            `json:"isError,omitempty"`
	Lazy    bool            `json:"lazy,omitempty"` // 精简过：参数只剩摘要 / 输出拿掉了，全文按 id 另取（见 session_page.go）
	// 改文件的工具改了哪些文件、各增删几行（见 diff.go）。tool_use 上是按参数算的，只有行数；
	// Claude 的 tool_result 上是它自己给的 structuredPatch，带 hunks（精简版里拿掉）
	Files []FileChange `json:"files,omitempty"`
}

type Entry struct {
	Role   string  `json:"role"` // user | assistant | note
	Blocks []Block `json:"blocks"`
	TS     string  `json:"ts,omitempty"`
	// assistant：这条实际是哪个模型回的（API 应答里的 model）。选的是 Opus 5.5，也可能被降成 5 / 4.8 回，
	// 页面上据此标出来。只有 claude 有；CLI 自己合成的提示（<synthetic>）不算
	Model string `json:"model,omitempty"`
	// user：Claude 忙的时候发的，插进了这一轮（下一次工具调用回来时它看到的），不是新起一轮。见 queue.go
	Mid bool `json:"mid,omitempty"`
	// note「上下文已压缩」：是「压缩到这里为止」的话，原样留着的从第几条起（整个会话的下标），回退列表里还有它们
	Keep *int `json:"keep,omitempty"`
}

type record struct {
	Type    string `json:"type"`
	Message *struct {
		Role    string          `json:"role"`
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	// 技能正文、系统注入这类不给人看的消息：会话文件里标 isMeta，stream-json 里标 isSynthetic（压缩摘要也算）
	IsMeta           bool    `json:"isMeta"`
	IsSynthetic      bool    `json:"isSynthetic"`
	IsSidechain      bool    `json:"isSidechain"`
	IsCompactSummary bool    `json:"isCompactSummary"`
	ParentToolUseID  *string `json:"parent_tool_use_id"`
	Timestamp        string  `json:"timestamp"`
	Cwd              string  `json:"cwd"`
	// 工具结果的结构化版本：会话文件里叫 toolUseResult，stream-json 里叫 tool_use_result
	ToolUseResult  json.RawMessage `json:"toolUseResult"`
	ToolUseResult2 json.RawMessage `json:"tool_use_result"`

	// type=attachment：插进这一轮的消息（queued_command）、技能列表之类，只认人发的那种（见 midEntry）
	Attachment json.RawMessage `json:"attachment"`

	CustomTitle string `json:"customTitle"`
	AITitle     string `json:"aiTitle"`
	Summary     string `json:"summary"`

	// 每条记录接在哪条后面。回退以后再发的话一般接回被回退那句的 parent，两条分支都在同一个文件里（见 rewind.go 的 forks）
	UUID       string `json:"uuid"`
	ParentUUID string `json:"parentUuid"`
	// type=system：compact_boundary（压缩边界）的 parentUuid 是空的，压缩前接在哪条后面写在 logicalParentUuid
	Subtype           string `json:"subtype"`
	LogicalParentUUID string `json:"logicalParentUuid"`
	// 压缩以后原样留下的那段从哪条起（「Summarize up to here」留的是被选的那句和它后面的）
	CompactMetadata *struct {
		PreservedSegment *struct {
			HeadUUID string `json:"headUuid"`
		} `json:"preservedSegment"`
	} `json:"compactMetadata"`
	// 人发的话是这条分支上的第几句（claude 2.1.302 起有）。回退以后再发的那句和被回退的那句是同一个数
	TurnPosition *struct {
		PromptIndex int `json:"promptIndex"`
	} `json:"turnPosition"`
}

type rawBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Source    *struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	} `json:"source"`
}

const (
	maxTextLen   = 200 << 10
	maxResultLen = 32 << 10
	maxInputLen  = 48 << 10
	maxInputStr  = 16 << 10
	maxImageLen  = 2 << 20
)

// entryFromRecord 把一条记录转成界面用的 Entry；不该显示的（元信息、子代理内部消息）返回 nil
func entryFromRecord(r *record) *Entry { return entryFrom(r, false) }

// entryFrom：sidechain=true 是读子代理自己的会话文件（subagents/agent-*.jsonl，里面每条都标着 isSidechain）
func entryFrom(r *record, sidechain bool) *Entry {
	if r.Type == "attachment" && !r.IsSidechain {
		return midEntry(r)
	}
	if (r.Type != "user" && r.Type != "assistant") || r.Message == nil {
		return nil
	}
	// isMeta / isSynthetic：技能正文、系统注入之类；isSidechain / parent_tool_use_id：子代理（Task）内部的来回。
	// 实时聊天的压缩摘要也是 isSynthetic，直接丢掉：compact_boundary 那边已经插了一行提示
	if r.IsMeta || r.IsSynthetic || (r.IsSidechain && !sidechain) || (r.ParentToolUseID != nil && *r.ParentToolUseID != "") {
		return nil
	}
	if r.IsCompactSummary {
		return &Entry{Role: "note", Blocks: []Block{{T: "text", Text: "上下文已压缩"}}, TS: r.Timestamp}
	}
	e := &Entry{Role: r.Type, TS: r.Timestamp}
	if r.Type == "assistant" && r.Message.Model != "<synthetic>" {
		e.Model = r.Message.Model
	}

	var s string
	if json.Unmarshal(r.Message.Content, &s) == nil {
		if r.Type == "user" {
			s = unwrapPasted(s)
		}
		if s != "" {
			e.Blocks = append(e.Blocks, Block{T: "text", Text: clip(s, maxTextLen)})
		}
	} else {
		var blocks []rawBlock
		if json.Unmarshal(r.Message.Content, &blocks) != nil {
			return nil
		}
		for _, b := range blocks {
			if r.Type == "user" && b.Type == "text" {
				b.Text = unwrapPasted(b.Text)
			}
			if nb, ok := convertBlock(b); ok {
				e.Blocks = append(e.Blocks, nb)
			}
		}
	}
	if len(e.Blocks) == 0 {
		return nil
	}
	attachResultFiles(r, e)
	return e
}

// attachResultFiles 把 Claude 改文件的结果（带行号的 diff）挂到 tool_result 上。
// 一条记录只对应一次工具调用，有好几个 tool_result 时对不上是哪个的，就不挂
func attachResultFiles(r *record, e *Entry) {
	raw := r.ToolUseResult
	if len(raw) == 0 {
		raw = r.ToolUseResult2
	}
	if r.Type != "user" || len(raw) == 0 {
		return
	}
	idx := -1
	for i, b := range e.Blocks {
		if b.T == "tool_result" {
			if idx >= 0 {
				return
			}
			idx = i
		}
	}
	if idx >= 0 && !e.Blocks[idx].IsError {
		e.Blocks[idx].Files = resultChanges(raw)
	}
}

func convertBlock(b rawBlock) (Block, bool) {
	switch b.Type {
	case "text":
		return Block{T: "text", Text: clip(b.Text, maxTextLen)}, b.Text != ""
	case "thinking":
		// 新模型的 thinking 常常是空串 + 签名（内容不外发），空的就不占位置
		return Block{T: "thinking", Text: clip(b.Thinking, maxTextLen)}, strings.TrimSpace(b.Thinking) != ""
	case "tool_use":
		return Block{T: "tool_use", ID: b.ID, Name: b.Name, Input: clipInput(b.Input), Files: fileChanges(b.Name, b.Input, false)}, true
	case "tool_result":
		return Block{T: "tool_result", ID: b.ToolUseID, Text: resultText(b.Content), IsError: b.IsError}, true
	case "image":
		return Block{T: "image", Text: imageSrc(b)}, true
	}
	return Block{}, false
}

func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return clip(s, maxResultLen)
	}
	var parts []rawBlock
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var sb strings.Builder
	for _, p := range parts {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		switch p.Type {
		case "text":
			sb.WriteString(p.Text)
		case "image":
			sb.WriteString("[图片]")
		}
	}
	return clip(sb.String(), maxResultLen)
}

func imageSrc(b rawBlock) string {
	if b.Source == nil {
		return ""
	}
	switch {
	case b.Source.Type == "base64" && len(b.Source.Data) <= maxImageLen:
		return "data:" + b.Source.MediaType + ";base64," + b.Source.Data
	case b.Source.Type == "url" && strings.HasPrefix(b.Source.URL, "https://"):
		return b.Source.URL
	}
	return ""
}

// clipInput 限制工具参数的体积：Write 一个大文件时 content 能有几百 KB，
// 页面只需要看个开头。超限时逐个截断里面的长字符串，保持 JSON 结构不变。
func clipInput(raw json.RawMessage) json.RawMessage {
	if len(raw) <= maxInputLen {
		return raw
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	out, err := json.Marshal(clipStrings(v))
	if err != nil {
		return nil
	}
	return out
}

func clipStrings(v any) any {
	switch t := v.(type) {
	case string:
		return clip(t, maxInputStr)
	case []any:
		for i := range t {
			t[i] = clipStrings(t[i])
		}
	case map[string]any:
		for k := range t {
			t[k] = clipStrings(t[k])
		}
	}
	return v
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n…（已截断，原长 %d 字节）", len(s))
}

// eachLine 逐行回调，超过 maxLine 的行（多半是内嵌大图）整行跳过而不是把内存撑爆；
// fn 返回 false 提前结束。
func eachLine(r io.Reader, maxLine int, fn func([]byte) bool) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var buf []byte
	skipping := false
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 && !skipping {
			if len(buf)+len(chunk) > maxLine {
				skipping, buf = true, buf[:0]
			} else {
				buf = append(buf, chunk...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if !skipping && len(buf) > 0 {
			if !fn(buf) {
				return nil
			}
		}
		buf, skipping = buf[:0], false
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// promptTitle 从一条用户记录里取可当标题的文字：跳过 <command-name> 这类命令包装和系统注入
func promptTitle(r *record) string {
	if r.Type != "user" || r.Message == nil || r.IsMeta || r.IsSidechain || r.IsCompactSummary {
		return ""
	}
	text := strings.TrimSpace(stripAttachments(recordText(r)))
	if text == "" || strings.HasPrefix(text, "<") || strings.HasPrefix(text, "Caveat:") ||
		strings.HasPrefix(text, "[Request interrupted") {
		return ""
	}
	return oneLine(text, 80)
}

// recordText：一条 user / assistant 记录的第一段文字（粘贴的包装拆掉）
func recordText(r *record) string {
	if r.Message == nil {
		return ""
	}
	var s string
	if json.Unmarshal(r.Message.Content, &s) == nil {
		return unwrapPasted(s)
	}
	var blocks []rawBlock
	_ = json.Unmarshal(r.Message.Content, &blocks)
	for _, b := range blocks {
		if b.Type == "text" {
			return unwrapPasted(b.Text)
		}
	}
	return ""
}

// TUI 里粘贴的一大段（网页对话发的消息都是粘贴进去的，见 chat.go）在会话文件里包成
// <pasted_content id="N">…</pasted_content id="N">，页面上、标题里只要里面的原文
var pastedRe = regexp.MustCompile(`(?s)<pasted_content id="([0-9A-Za-z]+)">\n?(.*?)\n?</pasted_content id="([0-9A-Za-z]+)">`)

func unwrapPasted(s string) string {
	if !strings.Contains(s, "<pasted_content id=") {
		return s
	}
	out := pastedRe.ReplaceAllStringFunc(s, func(m string) string {
		g := pastedRe.FindStringSubmatch(m)
		if g[1] != g[3] {
			return m
		}
		return g[2]
	})
	if out == s {
		return s
	}
	return strings.TrimSpace(out)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > n {
		s = string([]rune(s)[:n]) + "…"
	}
	return s
}

// 一行提示（「上下文已压缩」之类），不是哪一方说的话
func noteEntry(text, ts string) Entry {
	return Entry{Role: "note", Blocks: []Block{{T: "text", Text: text}}, TS: ts}
}

var (
	notifSummaryRe = regexp.MustCompile(`(?s)<summary>(.*?)</summary>`)
	notifEventRe   = regexp.MustCompile(`(?s)<event>(.*?)</event>`)
)

// formatTaskNotificationNote：把插进这一轮的后台任务通知转成一行简洁提示；无状态或运行中返回空串
func formatTaskNotificationNote(text string) string {
	if !strings.Contains(text, "<task-notification>") {
		return ""
	}
	var blocks []string
	for _, m := range notifBlockRe.FindAllStringSubmatch(text, -1) {
		blocks = append(blocks, m[1])
	}
	if len(blocks) == 0 {
		blocks = []string{text}
	}
	var items []string
	for _, blk := range blocks {
		status := ""
		if m := notifStatusRe.FindStringSubmatch(blk); m != nil {
			status = strings.ToLower(strings.TrimSpace(m[1]))
		}
		summary := ""
		if m := notifSummaryRe.FindStringSubmatch(blk); m != nil {
			summary = strings.TrimSpace(m[1])
		}
		event := ""
		if m := notifEventRe.FindStringSubmatch(blk); m != nil {
			event = strings.TrimSpace(m[1])
		}
		taskID := ""
		if m := notifTaskRe.FindStringSubmatch(blk); m != nil {
			taskID = strings.TrimSpace(m[1])
		}
		if strings.Contains(event, "[Monitor expired") {
			label := strings.Trim(strings.TrimPrefix(summary, "Monitor event: "), `"`)
			if label != "" {
				items = append(items, "监视已到期："+oneLine(label, 100))
			} else {
				items = append(items, "监视已到期")
			}
			continue
		}
		if event != "" && status == "" {
			label := strings.Trim(strings.TrimPrefix(summary, "Monitor event: "), `"`)
			firstLine, _, _ := strings.Cut(event, "\n")
			msg := "监视事件"
			if label != "" {
				msg += "（" + oneLine(label, 60) + "）"
			}
			if firstLine = oneLine(firstLine, 80); firstLine != "" {
				msg += "：" + firstLine
			}
			items = append(items, msg)
			continue
		}
		if status == "" || status == "running" {
			continue
		}
		prefix := "后台任务通知"
		switch status {
		case "completed":
			prefix = "后台任务已完成"
		case "failed", "error":
			prefix = "后台任务失败"
		case "killed", "stopped", "canceled", "cancelled":
			prefix = "后台任务已停止"
		}
		detail := oneLine(summary, 120)
		if detail == "" {
			detail = taskID
		}
		if detail != "" {
			items = append(items, prefix+"："+detail)
		} else {
			items = append(items, prefix)
		}
	}
	return strings.Join(items, " · ")
}

// midEntry：Claude 忙的时候你发的、插进这一轮的那条（attachment/queued_command）。
// 后台任务完成通知（commandMode=task-notification）转成简洁 note 行补齐时间线；
// 别的代理 / 协调者发来的（isMeta，origin 是 peer、coordinator）不是你说的，不显示
func midEntry(r *record) *Entry {
	var a struct {
		Type        string          `json:"type"`
		Prompt      json.RawMessage `json:"prompt"`
		CommandMode string          `json:"commandMode"`
		IsMeta      bool            `json:"isMeta"`
		Origin      *struct {
			Kind string `json:"kind"`
		} `json:"origin"`
	}
	if json.Unmarshal(r.Attachment, &a) != nil || a.Type != "queued_command" {
		return nil
	}
	if a.CommandMode == "task-notification" {
		var s string
		if json.Unmarshal(a.Prompt, &s) == nil {
			if note := formatTaskNotificationNote(s); note != "" {
				e := noteEntry(note, r.Timestamp)
				return &e
			}
		}
		return nil
	}
	if a.CommandMode != "prompt" || a.IsMeta || (a.Origin != nil && a.Origin.Kind != "human") {
		return nil
	}
	e := &Entry{Role: "user", TS: r.Timestamp, Mid: true}
	var s string
	if json.Unmarshal(a.Prompt, &s) == nil {
		if s = unwrapPasted(s); strings.TrimSpace(s) != "" {
			e.Blocks = append(e.Blocks, Block{T: "text", Text: clip(s, maxTextLen)})
		}
	} else {
		var blocks []rawBlock // 带图的：[{text}, {image}]
		_ = json.Unmarshal(a.Prompt, &blocks)
		for _, b := range blocks {
			if b.Type == "text" {
				b.Text = unwrapPasted(b.Text)
			}
			if nb, ok := convertBlock(b); ok {
				e.Blocks = append(e.Blocks, nb)
			}
		}
	}
	if len(e.Blocks) == 0 {
		return nil
	}
	return e
}
