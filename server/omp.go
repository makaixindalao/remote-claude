package main

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// omp（Oh My Pi，https://github.com/can1357/oh-my-pi）的会话记录：
//
//	<OmpDir>/sessions/<编码后的 cwd>/<时间>_<id>.jsonl   JSONL v3，按 id / parentId 组成树
//	<会话文件去掉 .jsonl>/*.jsonl                        附属产物 / 子代理的会话文件
//
// 文件第一行可能是定长、原地覆盖的标题槽（{"type":"title","v":1,"title":"…","pad":"…"}），
// 后面是 session 头和树状条目（可能带 activeLeafId 指向当前活动分支）。标题优先级：
// 最新的 title_change / session_info > 第一行 title 槽 > session 头的 title > 第一句非合成用户消息。

type ompIndex struct {
	mu    sync.Mutex
	files map[string]*ompFile // 路径 → 元信息
	list  []*ompFile          // 去重后的有效会话列表
	byID  map[string]*ompFile // 小写 ID → 最新那份
	at    time.Time
	dir   string // 上次扫描的会话目录（环境变量变化时自动重扫）
}

type ompFile struct {
	path, id, cwd, title, parent string
	mtime, size, created         int64
	skip                         bool

	metaMtime, metaSize   int64
	titleMtime, titleSize int64
	cachedTitle           string
}

// ompSessionsDir：PI_CODING_AGENT_SESSION_DIR 优先，其次 <OmpDir>/sessions
func (s *Server) ompSessionsDir() string {
	if v := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_SESSION_DIR")); v != "" {
		return filepath.Clean(v)
	}
	if s == nil || s.cfg == nil || s.cfg.OmpDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.OmpDir, "sessions")
}

// ompInvalidate：清空 omp 会话索引缓存，下次查询立即重扫（删会话后调用）
func (s *Server) ompInvalidate() {
	if s == nil {
		return
	}
	s.omp.mu.Lock()
	s.omp.at = time.Time{}
	s.omp.mu.Unlock()
}

// ompAll：全部有效的 omp 会话（同一 ID 有续写副本时留最新一份），返回副本
func (s *Server) ompAll() []ompFile {
	ix := &s.omp
	ix.mu.Lock()
	defer ix.mu.Unlock()
	root := s.ompSessionsDir()
	if time.Since(ix.at) >= scanTTL || ix.files == nil || ix.dir != root {
		s.scanOmpLocked()
	}
	out := make([]ompFile, len(ix.list))
	for i, f := range ix.list {
		out[i] = *f
	}
	return out
}

func (s *Server) scanOmpLocked() {
	ix := &s.omp
	root := s.ompSessionsDir()
	if ix.files == nil || ix.dir != root {
		ix.files = map[string]*ompFile{}
	}
	ix.dir = root
	seen := map[string]bool{}
	if root != "" {
		projDirs, _ := os.ReadDir(root)
		for _, pd := range projDirs {
			if !pd.IsDir() || strings.HasPrefix(pd.Name(), ".") {
				continue
			}
			dir := filepath.Join(root, pd.Name())
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				name := e.Name()
				// 跳过子目录（产物 / 子代理）、隐藏文件、临时文件和非 jsonl
				if e.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".tmp") {
					continue
				}
				fi, err := e.Info()
				if err != nil || !fi.Mode().IsRegular() {
					continue
				}
				path := filepath.Join(dir, name)
				seen[path] = true
				mtime := fi.ModTime().UnixMilli()
				size := fi.Size()
				f := ix.files[path]
				if f == nil {
					f = &ompFile{path: path}
					readOmpMeta(f, fi.ModTime().UnixNano(), size)
					ix.files[path] = f
				} else if (f.skip || f.cwd == "" || f.id == "") && (f.metaMtime != fi.ModTime().UnixNano() || f.metaSize != size) {
					readOmpMeta(f, fi.ModTime().UnixNano(), size)
				}
				f.mtime, f.size = mtime, size
			}
		}
	}
	for p := range ix.files {
		if !seen[p] {
			delete(ix.files, p)
		}
	}
	byID := map[string]*ompFile{}
	for _, f := range ix.files {
		if f.skip || f.id == "" {
			continue
		}
		key := strings.ToLower(f.id)
		prev := byID[key]
		if prev == nil || f.mtime > prev.mtime || (f.mtime == prev.mtime && (f.size > prev.size || (f.size == prev.size && f.path > prev.path))) {
			byID[key] = f
		}
	}
	list := make([]*ompFile, 0, len(byID))
	for _, f := range byID {
		list = append(list, f)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].mtime != list[j].mtime {
			return list[i].mtime > list[j].mtime
		}
		return list[i].path < list[j].path
	})
	ix.list, ix.byID, ix.at = list, byID, time.Now()
}

// ompByID：按会话 ID 找（支持大小写无关或精确匹配）
func (s *Server) ompByID(id string) (ompFile, bool) {
	id = strings.TrimSpace(id)
	if !sessionIDRe.MatchString(id) {
		return ompFile{}, false
	}
	ix := &s.omp
	ix.mu.Lock()
	defer ix.mu.Unlock()
	root := s.ompSessionsDir()
	if time.Since(ix.at) >= scanTTL || ix.files == nil || ix.dir != root {
		s.scanOmpLocked()
	}
	if f := ix.byID[strings.ToLower(id)]; f != nil {
		return *f, true
	}
	return ompFile{}, false
}

func (s *Server) ompInfo(f ompFile) SessionInfo {
	archived := s != nil && s.archive != nil && s.archive.has(f.id)
	return SessionInfo{
		ID:       f.id,
		Agent:    agentOmp,
		Title:    s.ompTitle(f.path),
		Cwd:      f.cwd,
		Mtime:    f.mtime,
		Size:     f.size,
		Archived: archived,
		path:     f.path,
	}
}

// readOmpMeta 读文件开头的 title 槽与 session 头（cwd、id、created、parentSession）
func readOmpMeta(f *ompFile, mtimeNano, size int64) {
	f.metaMtime, f.metaSize = mtimeNano, size
	f.skip = true
	fh, err := os.Open(f.path)
	if err != nil {
		return
	}
	defer fh.Close()
	lines := 0
	var slotTitle string
	_ = eachLine(fh, 2<<20, func(line []byte) bool {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			return true
		}
		lines++
		var h struct {
			Type          string          `json:"type"`
			ID            string          `json:"id"`
			Title         string          `json:"title"`
			Timestamp     json.RawMessage `json:"timestamp"`
			Cwd           string          `json:"cwd"`
			ParentSession string          `json:"parentSession"`
			Origin        string          `json:"origin"`
		}
		if json.Unmarshal(line, &h) != nil {
			return lines < 8
		}
		switch h.Type {
		case "title":
			if t := strings.TrimSpace(h.Title); t != "" {
				slotTitle = t
			}
			return lines < 8
		case "session":
			f.id = strings.TrimSpace(h.ID)
			if cwd := strings.TrimSpace(h.Cwd); cwd != "" {
				f.cwd = nativePath(filepath.Clean(cwd))
			}
			f.parent = strings.TrimSpace(h.ParentSession)
			f.title = cmp.Or(slotTitle, strings.TrimSpace(h.Title))
			_, f.created = ompParseTimestamp(h.Timestamp)
			f.skip = f.id == "" || !sessionIDRe.MatchString(f.id) || f.cwd == ""
			return false
		}
		return lines < 8
	})
}

// ompTitle：按 (mtime, size) 缓存标题。优先级：最新 title_change / session_info > 第一行 title 槽 > header title > 第一句用户提问
func (s *Server) ompTitle(path string) string {
	if path == "" {
		return ""
	}
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	mtime, size := fi.ModTime().UnixNano(), fi.Size()
	if s != nil {
		ix := &s.omp
		ix.mu.Lock()
		if f := ix.files[path]; f != nil && f.titleMtime == mtime && f.titleSize == size {
			t := f.cachedTitle
			ix.mu.Unlock()
			return t
		}
		ix.mu.Unlock()
	}
	title := readOmpTitle(path)
	if s != nil {
		ix := &s.omp
		ix.mu.Lock()
		if f := ix.files[path]; f != nil {
			f.cachedTitle, f.titleMtime, f.titleSize = title, mtime, size
		}
		ix.mu.Unlock()
	}
	return title
}

func readOmpTitle(path string) string {
	fh, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer fh.Close()
	var slotTitle, headerTitle, changeTitle, firstPrompt string
	scanLine := func(line []byte, wantPrompt bool) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			return
		}
		var l struct {
			Type      string          `json:"type"`
			Title     string          `json:"title"`
			Name      string          `json:"name"`
			Synthetic bool            `json:"synthetic"`
			Message   json.RawMessage `json:"message"`
		}
		if json.Unmarshal(line, &l) != nil {
			return
		}
		switch l.Type {
		case "title":
			if t := strings.TrimSpace(l.Title); t != "" {
				slotTitle = t
			}
		case "session":
			if t := strings.TrimSpace(l.Title); t != "" {
				headerTitle = t
			}
		case "title_change", "session_info":
			if t := cmp.Or(strings.TrimSpace(l.Title), strings.TrimSpace(l.Name)); t != "" {
				changeTitle = t
			}
		case "message":
			if !wantPrompt || firstPrompt != "" || l.Synthetic {
				return
			}
			var msg ompMessage
			if json.Unmarshal(l.Message, &msg) == nil && msg.Role == "user" && !msg.Synthetic {
				if t := ompTitleText(ompTextFromContent(msg.Content)); t != "" {
					firstPrompt = t
				}
			}
		}
	}
	const headMax = 4 << 20
	var read int64
	_ = eachLine(fh, 4<<20, func(line []byte) bool {
		inHead := read < headMax
		read += int64(len(line))
		if inHead {
			scanLine(line, firstPrompt == "")
			return true
		}
		// 超过 4MB 后继续流式轻量扫完剩余文件，避免漏掉 4MB 与 EOF-512KB 之间的 title_change / session_info
		if bytes.Contains(line, []byte(`"title_change"`)) || bytes.Contains(line, []byte(`"session_info"`)) {
			scanLine(line, false)
		}
		return true
	})
	for _, cand := range []string{changeTitle, slotTitle, headerTitle, firstPrompt} {
		if cand = strings.TrimSpace(cand); cand != "" {
			return oneLine(cand, 80)
		}
	}
	return ""
}

func ompTitleText(s string) string {
	s = strings.TrimSpace(stripAttachments(unwrapPasted(s)))
	if s == "" || strings.HasPrefix(s, "<") {
		return ""
	}
	return oneLine(s, 80)
}

// ---- JSONL v3 解析与树状分支重建 ----

type ompRawEntry struct {
	Type          string          `json:"type"`
	ID            string          `json:"id"`
	ParentID      string          `json:"parentId"`
	ActiveLeafRaw json.RawMessage `json:"activeLeafId"`
	Timestamp     json.RawMessage `json:"timestamp"`
	Synthetic     bool            `json:"synthetic"`
	Message       json.RawMessage `json:"message"`
	Provider      string          `json:"provider"`
	ModelID       string          `json:"modelId"`
	Model         string          `json:"model"`
	ThinkingLevel json.RawMessage `json:"thinkingLevel"`
	Mode          string          `json:"mode"`
	ApprovalMode  string          `json:"approvalMode"`
	Display       *bool           `json:"display"`
	Content       json.RawMessage `json:"content"`
	Summary       string          `json:"summary"`
	Title         string          `json:"title"`
	Name          string          `json:"name"`
	Cwd           string          `json:"cwd"`
}

// activeLeafSpec 区分 JSON 里显式给出的 "activeLeafId": null / "..." 与缺失该键。
func (e *ompRawEntry) activeLeafSpec() (val string, explicit bool) {
	if e == nil {
		return "", false
	}
	raw := bytes.TrimSpace(e.ActiveLeafRaw)
	if len(raw) == 0 {
		return "", false
	}
	if bytes.Equal(raw, []byte("null")) {
		return "", true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s), true
	}
	return "", false
}

// ompThinkingLevel 解析 thinking_level_change 的 thinkingLevel；显式 JSON null 视为 "off"。
func ompThinkingLevel(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	if bytes.Equal(raw, []byte("null")) {
		return "off"
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	return ""
}

type ompUsage struct {
	Input       int `json:"input"`
	Output      int `json:"output"`
	CacheRead   int `json:"cacheRead"`
	CacheWrite  int `json:"cacheWrite"`
	TotalTokens int `json:"totalTokens"`
}

type ompMessage struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	Provider     string          `json:"provider"`
	Model        string          `json:"model"`
	StopReason   string          `json:"stopReason"`
	ErrorMessage string          `json:"errorMessage"`
	Synthetic    bool            `json:"synthetic"`
	Steering     bool            `json:"steering"`
	ToolCallID   string          `json:"toolCallId"`
	ToolName     string          `json:"toolName"`
	IsError      bool            `json:"isError"`
	Details      json.RawMessage `json:"details"`
	Timestamp    json.RawMessage `json:"timestamp"`
	Usage        *ompUsage       `json:"usage"`
}

type ompContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Input     json.RawMessage `json:"input"`
}

// ompCall：一次尚未回来的工具调用
type ompCall struct {
	id, name, desc string
}

// ompSub：task 工具派出的子代理
type ompSub struct {
	call, agent, desc, prompt string
	at                        int64
	artifact                  string // toolResult details 里给的子代理文件/ID（若有）
	done                      bool
}

// ompUserMsg：一次落盘的非合成用户消息（保留条目 ID，用于分支切换后精确消掉 outbox）
type ompUserMsg struct {
	id   string
	text string
}

// ompReader：把 omp 活动分支上的条目转成页面 Entry，同时跟踪这一轮开没开着、上下文、模型、工具和子代理。
// 也保存 syncOmpLocked 增量跟读所需的树尾 ID、活动叶 ID、文件头标识与最近 mtime
type ompReader struct {
	open        bool
	turnStart   int64
	turns       []int64
	users       int
	uMsgs       []ompUserMsg    // 本次读取刚落盘的非合成用户消息，用于精确消掉 outbox
	seenUserIDs map[string]bool // 同会话文件历史上已见过的非合成 user 条目 ID（分支重置时保留）
	model       string
	effort      string
	mode        string
	usage       *ContextUsage
	peak        int
	calls       map[string]ompCall
	callOrder   []string
	subs        map[string]*ompSub
	lastKind    string // thinking | text
	lastMsg     string

	// syncOmpLocked 增量跟踪字段
	hasTree    bool
	lastID     string
	activeLeaf string
	lastRawID  string
	sessionID  string
	fileMtime  int64
}

func ompParseTimestamp(raw json.RawMessage) (string, int64) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return "", 0
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return "", 0
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC().Format(time.RFC3339Nano), t.UnixMilli()
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.UTC().Format(time.RFC3339Nano), t.UnixMilli()
		}
		return s, 0
	}
	var ms int64
	if json.Unmarshal(raw, &ms) == nil && ms > 0 {
		if ms < 1e12 { // 秒级时间戳兜底
			ms *= 1000
		}
		return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), ms
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil && f > 0 {
		ms = int64(f)
		if ms < 1e12 {
			ms *= 1000
		}
		return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), ms
	}
	return "", 0
}

func ompTextFromContent(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var out []string
	for _, p := range parts {
		switch strings.ToLower(p.Type) {
		case "text", "input_text", "output_text":
			if p.Text != "" {
				out = append(out, p.Text)
			}
		case "image", "image_url", "input_image":
			out = append(out, "[图片]")
		}
	}
	return strings.Join(out, "\n")
}

func ompModelName(provider, model string) string {
	provider = strings.TrimSpace(provider)
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	if provider != "" && !strings.HasPrefix(model, provider+"/") {
		return provider + "/" + model
	}
	return model
}

// ompContextWindow：按 omp 模型名推断上下文窗口大小
func ompContextWindow(model string, total, peak int) int {
	m := strings.ToLower(model)
	hi := max(total, peak)
	switch {
	case strings.Contains(m, "gemini"):
		return 1_000_000
	case strings.Contains(m, "claude"):
		if strings.Contains(m, "[1m]") || strings.Contains(m, ":1m") || hi > 200_000 {
			return 1_000_000
		}
		return 200_000
	case strings.Contains(m, "gpt-4.1"):
		return 1_000_000
	case strings.Contains(m, "gpt-5") || strings.Contains(m, "gpt-6"):
		return 400_000
	case strings.Contains(m, "o3") || strings.Contains(m, "o4") || strings.Contains(m, "o1"):
		if hi > 200_000 {
			return 400_000
		}
		return 200_000
	case strings.Contains(m, "gpt-4"):
		return 128_000
	case strings.Contains(m, "grok"):
		return 256_000
	case strings.Contains(m, "deepseek") || strings.Contains(m, "qwen") || strings.Contains(m, "glm") || strings.Contains(m, "kimi") || strings.Contains(m, "minimax"):
		if hi > 128_000 {
			return 256_000
		}
		return 128_000
	case hi > 200_000:
		return 1_000_000
	default:
		return 0
	}
}

// ompTool：把 omp 工具名和参数归一成前端卡片认识的 Claude 工具名与字段
func ompTool(name string, args json.RawMessage) (string, json.RawMessage) {
	rawTrim := bytes.TrimSpace(args)
	var in map[string]any
	hasObj := len(rawTrim) > 0 && json.Unmarshal(rawTrim, &in) == nil && in != nil

	clone := func() map[string]any {
		out := make(map[string]any, len(in))
		for k, v := range in {
			out[k] = v
		}
		return out
	}
	rename := func(m map[string]any, dst string, srcs ...string) {
		if _, exists := m[dst]; exists {
			return
		}
		for _, src := range srcs {
			if v, ok := m[src]; ok {
				m[dst] = v
				delete(m, src)
				return
			}
		}
	}

	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash":
		return "Bash", clipInput(args)
	case "read":
		if !hasObj {
			return "Read", clipInput(args)
		}
		out := clone()
		rename(out, "file_path", "path")
		return "Read", clipInput(mustJSON(out))
	case "write":
		if !hasObj {
			return "Write", clipInput(args)
		}
		out := clone()
		rename(out, "file_path", "path")
		return "Write", clipInput(mustJSON(out))
	case "edit":
		if !hasObj {
			return "Edit", clipInput(args)
		}
		out := clone()
		rename(out, "file_path", "path")
		rename(out, "old_string", "old_text", "oldText")
		rename(out, "new_string", "new_text", "newText")
		return "Edit", clipInput(mustJSON(out))
	case "grep":
		return "Grep", clipInput(args)
	case "find", "glob":
		return "Glob", clipInput(args)
	case "ls":
		return "LS", clipInput(args)
	case "web_search", "websearch":
		return "WebSearch", clipInput(args)
	case "fetch", "webfetch":
		return "WebFetch", clipInput(args)
	case "task":
		if !hasObj {
			return "Agent", clipInput(args)
		}
		out := clone()
		rename(out, "subagent_type", "agent")
		return "Agent", clipInput(mustJSON(out))
	case "ask":
		return "AskUserQuestion", clipInput(args)
	case "todo_write":
		return "TodoWrite", clipInput(args)
	default:
		return name, clipInput(args)
	}
}

func ompCallDesc(name string, input json.RawMessage) string {
	var in struct {
		Command     string `json:"command"`
		FilePath    string `json:"file_path"`
		Path        string `json:"path"`
		Pattern     string `json:"pattern"`
		Query       string `json:"query"`
		URL         string `json:"url"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(input, &in)
	switch {
	case in.Command != "":
		return oneLine("运行 "+in.Command, 100)
	case in.FilePath != "" || in.Path != "":
		return oneLine(name+" "+filepath.Base(cmp.Or(in.FilePath, in.Path)), 100)
	case in.Description != "":
		return oneLine(in.Description, 100)
	case in.Pattern != "" || in.Query != "" || in.URL != "":
		return oneLine(name+" "+cmp.Or(in.Pattern, in.Query, in.URL), 100)
	}
	return "运行 " + cmp.Or(name, "工具")
}

func (r *ompReader) feedLine(line []byte) []Entry {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil
	}
	var e ompRawEntry
	if json.Unmarshal(line, &e) != nil {
		return nil
	}
	return r.feed(&e)
}

func (r *ompReader) feed(e *ompRawEntry) []Entry {
	if e == nil {
		return nil
	}
	if e.Type == "session" {
		if e.ID != "" {
			r.sessionID = strings.TrimSpace(e.ID)
		}
		return nil
	}
	if e.Type == "title" {
		return nil
	}
	if e.ID != "" {
		r.lastID = e.ID
		r.hasTree = true
		r.activeLeaf = e.ID
		r.lastRawID = e.ID
	}
	ts, ms := ompParseTimestamp(e.Timestamp)
	switch e.Type {
	case "model_change":
		if m := ompModelName(e.Provider, cmp.Or(e.ModelID, e.Model)); m != "" {
			r.model = m
		}
		return nil
	case "thinking_level_change":
		if tl := ompThinkingLevel(e.ThinkingLevel); tl != "" {
			r.effort = tl
		}
		return nil
	case "mode_change":
		if m := cmp.Or(strings.TrimSpace(e.Mode), strings.TrimSpace(e.ApprovalMode)); m != "" {
			r.mode = m
		}
		return nil
	case "compaction":
		r.usage = nil
		return []Entry{noteEntry("上下文已压缩", ts)}
	case "branch_summary":
		return []Entry{noteEntry("分支摘要", ts)}
	case "custom_message":
		if e.Display != nil && !*e.Display {
			return nil
		}
		if text := strings.TrimSpace(ompTextFromContent(e.Content)); text != "" {
			return []Entry{noteEntry(oneLine(text, 300), ts)}
		}
		return nil
	case "message":
		if e.Synthetic {
			return nil
		}
		var msg ompMessage
		if json.Unmarshal(e.Message, &msg) != nil {
			return nil
		}
		if ts == "" {
			ts, ms = ompParseTimestamp(msg.Timestamp)
		}
		return r.feedMessage(e.ID, &msg, ts, ms)
	}
	return nil
}

func (r *ompReader) feedMessage(entryID string, msg *ompMessage, ts string, ms int64) []Entry {
	switch msg.Role {
	case "user":
		if msg.Synthetic {
			return nil
		}
		text := ompTextFromContent(msg.Content)
		if strings.TrimSpace(text) == "" {
			return nil
		}
		r.users++
		r.uMsgs = append(r.uMsgs, ompUserMsg{id: entryID, text: text})
		if entryID != "" {
			if r.seenUserIDs == nil {
				r.seenUserIDs = map[string]bool{}
			}
			r.seenUserIDs[entryID] = true
		}
		if !msg.Steering {
			r.open = true
			r.turnStart = ms
			r.lastKind = "thinking"
			r.calls = nil
			r.callOrder = nil
		} else {
			r.open = true
		}
		return []Entry{{
			Role:   "user",
			TS:     ts,
			Mid:    msg.Steering,
			Blocks: []Block{{T: "text", Text: clip(text, maxTextLen)}},
		}}

	case "assistant":
		if m := ompModelName(msg.Provider, msg.Model); m != "" {
			r.model = m
		}
		if u := msg.Usage; u != nil {
			tok := u.Input + u.CacheRead + u.CacheWrite
			if tok == 0 {
				tok = u.TotalTokens
			}
			if tok > 0 {
				r.peak = max(r.peak, tok)
				r.usage = &ContextUsage{
					TotalTokens: tok,
					MaxTokens:   ompContextWindow(r.model, tok, r.peak),
					Model:       r.model,
				}
			}
		}
		var rawBlocks []ompContentBlock
		var blocks []Block
		if json.Unmarshal(msg.Content, &rawBlocks) == nil {
			for _, b := range rawBlocks {
				switch b.Type {
				case "thinking":
					t := cmp.Or(b.Thinking, b.Text)
					if strings.TrimSpace(t) != "" {
						blocks = append(blocks, Block{T: "thinking", Text: clip(t, maxTextLen)})
						r.lastKind = "thinking"
					}
				case "text":
					if strings.TrimSpace(b.Text) != "" {
						blocks = append(blocks, Block{T: "text", Text: clip(b.Text, maxTextLen)})
						r.lastKind = "text"
						r.lastMsg = b.Text
					}
				case "toolCall", "tool_use":
					rawArgs := b.Arguments
					if len(rawArgs) == 0 {
						rawArgs = b.Input
					}
					n, input := ompTool(b.Name, rawArgs)
					blocks = append(blocks, Block{
						T:     "tool_use",
						ID:    b.ID,
						Name:  n,
						Input: input,
						Files: fileChanges(n, input, false),
					})
					if b.ID != "" {
						if r.calls == nil {
							r.calls = map[string]ompCall{}
						}
						if _, exists := r.calls[b.ID]; !exists {
							r.callOrder = append(r.callOrder, b.ID)
						}
						r.calls[b.ID] = ompCall{id: b.ID, name: n, desc: ompCallDesc(n, input)}
						if n == "Agent" {
							r.noteSubCall(b.ID, input, ms)
						}
					}
				}
			}
		} else if s := ompTextFromContent(msg.Content); strings.TrimSpace(s) != "" {
			blocks = append(blocks, Block{T: "text", Text: clip(s, maxTextLen)})
			r.lastKind = "text"
			r.lastMsg = s
		}
		var out []Entry
		if len(blocks) > 0 {
			out = append(out, Entry{Role: "assistant", TS: ts, Model: r.model, Blocks: blocks})
		}
		switch msg.StopReason {
		case "toolUse":
			r.open = true
		case "stop", "length":
			if r.open && r.turnStart > 0 && ms >= r.turnStart {
				r.turns = append(r.turns, ms-r.turnStart)
			}
			r.open = false
			r.turnStart = 0
			r.calls, r.callOrder = nil, nil
		case "error":
			r.open = false
			r.turnStart = 0
			r.calls, r.callOrder = nil, nil
			errText := cmp.Or(strings.TrimSpace(msg.ErrorMessage), "未知错误")
			out = append(out, noteEntry("出错了："+oneLine(errText, 300), ts))
		case "aborted":
			r.open = false
			r.turnStart = 0
			r.calls, r.callOrder = nil, nil
			out = append(out, noteEntry("已中断", ts))
		default:
			if len(r.calls) > 0 {
				r.open = true
			}
		}
		return out

	case "toolResult":
		text := ompTextFromContent(msg.Content)
		if msg.ToolCallID != "" {
			delete(r.calls, msg.ToolCallID)
			r.callOrder = slices.DeleteFunc(r.callOrder, func(id string) bool { return id == msg.ToolCallID })
			if sub := r.subs[msg.ToolCallID]; sub != nil {
				sub.done = true
				if art := ompExtractArtifact(msg.Details); art != "" {
					sub.artifact = art
				}
			}
		}
		r.lastKind = "thinking"
		return []Entry{{
			Role: "user",
			TS:   ts,
			Blocks: []Block{{
				T:       "tool_result",
				ID:      msg.ToolCallID,
				Text:    clip(text, maxResultLen),
				IsError: msg.IsError,
			}},
		}}
	}
	return nil
}

func (r *ompReader) noteSubCall(callID string, input json.RawMessage, at int64) {
	var in struct {
		SubagentType string `json:"subagent_type"`
		Agent        string `json:"agent"`
		Description  string `json:"description"`
		Prompt       string `json:"prompt"`
		Context      string `json:"context"`
	}
	_ = json.Unmarshal(input, &in)
	if r.subs == nil {
		r.subs = map[string]*ompSub{}
	}
	r.subs[callID] = &ompSub{
		call:   callID,
		agent:  cmp.Or(strings.TrimSpace(in.SubagentType), strings.TrimSpace(in.Agent)),
		desc:   strings.TrimSpace(in.Description),
		prompt: cmp.Or(strings.TrimSpace(in.Prompt), strings.TrimSpace(in.Context)),
		at:     at,
	}
}

func ompExtractArtifact(details json.RawMessage) string {
	if len(details) == 0 {
		return ""
	}
	var d struct {
		SessionFile string `json:"sessionFile"`
		Artifact    string `json:"artifact"`
		OutputFile  string `json:"outputFile"`
		SessionID   string `json:"sessionId"`
		AgentID     string `json:"agentId"`
	}
	if json.Unmarshal(details, &d) == nil {
		return cmp.Or(d.SessionFile, d.Artifact, d.OutputFile, d.SessionID, d.AgentID)
	}
	return ""
}

// sessionEntryLeafId：与上游 can1357/oh-my-pi 保持一致——条目显式带 activeLeafId 键时取该值
// （JSON null 返回 "", false），否则返回条目自身 id。
func sessionEntryLeafId(e *ompRawEntry) (string, bool) {
	if e == nil {
		return "", false
	}
	if val, explicit := e.activeLeafSpec(); explicit {
		if val == "" {
			return "", false
		}
		return val, true
	}
	if e.ID == "" {
		return "", false
	}
	return e.ID, true
}

// lastSelfSelectedLeafId：从末尾往前找第一条 sessionEntryLeafId(e) == e.ID 的条目 ID。
func lastSelfSelectedLeafId(entries []*ompRawEntry) string {
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.ID == "" {
			continue
		}
		if leaf, ok := sessionEntryLeafId(e); ok && leaf == e.ID {
			return e.ID
		}
	}
	return ""
}

// resolveSessionLeafId：严格按上游 can1357/oh-my-pi 语义解析活动叶节点 ID。
// 只检查最后一条非头（非 title/session）条目 last：
//   - 若 last 显式设置 "activeLeafId": null，返回 ("", true) 表示已清空活动叶（空分支）；
//   - 若 leaf == last.ID 或 byID[leaf] 存在，返回 (leaf, true)；
//   - 否则回退到 lastSelfSelectedLeafId(entries)。
//
// 若文件没有非头条目或没有任何树节点标识，返回 ("", false)。
func resolveSessionLeafId(entries []ompRawEntry) (leafID string, hasTree bool) {
	var nonHeader []*ompRawEntry
	byID := map[string]bool{}
	for i := range entries {
		e := &entries[i]
		if e.Type == "title" || e.Type == "session" {
			continue
		}
		nonHeader = append(nonHeader, e)
		if e.ID != "" {
			byID[e.ID] = true
		}
	}
	if len(nonHeader) == 0 {
		return "", false
	}
	last := nonHeader[len(nonHeader)-1]
	_, lastExplicit := last.activeLeafSpec()
	if len(byID) == 0 && !lastExplicit {
		return "", false
	}
	leaf, ok := sessionEntryLeafId(last)
	if !ok {
		if lastExplicit {
			return "", true
		}
		return lastSelfSelectedLeafId(nonHeader), true
	}
	if leaf == last.ID || byID[leaf] {
		return leaf, true
	}
	return lastSelfSelectedLeafId(nonHeader), true
}

// ompSelectActiveBranch：按 resolveSessionLeafId 与 parentId 从叶回到根，重建当前活动线性分支；
// 若文件没有树结构，退回文件顺序；若活动叶被显式清空（activeLeafId: null），仅保留 session 头。
func ompSelectActiveBranch(entries []ompRawEntry) []ompRawEntry {
	leaf, hasTree := resolveSessionLeafId(entries)
	if !hasTree {
		return entries
	}
	if leaf == "" {
		var out []ompRawEntry
		for _, e := range entries {
			if e.Type == "session" {
				out = append(out, e)
			}
		}
		return out
	}
	byID := map[string]int{}
	for i := range entries {
		e := &entries[i]
		if e.Type == "title" || e.Type == "session" {
			continue
		}
		if e.ID != "" {
			byID[e.ID] = i
		}
	}
	visited := map[string]bool{}
	var chain []int
	for cur := leaf; cur != "" && !visited[cur]; {
		idx, ok := byID[cur]
		if !ok {
			break
		}
		visited[cur] = true
		chain = append(chain, idx)
		cur = entries[idx].ParentID
	}
	if len(chain) == 0 {
		return entries
	}
	slices.Reverse(chain)
	// 保留 session 头以及活动分支首节点之前不带 id 的状态行（如老格式 model_change）
	firstIdx := chain[0]
	out := make([]ompRawEntry, 0, len(chain)+2)
	for i := 0; i < firstIdx; i++ {
		e := entries[i]
		if e.Type == "session" || (e.ID == "" && (e.Type == "model_change" || e.Type == "thinking_level_change" || e.Type == "mode_change")) {
			out = append(out, e)
		}
	}
	for _, idx := range chain {
		out = append(out, entries[idx])
	}
	return out
}

func parseOmpRawLines(lines [][]byte) []ompRawEntry {
	var out []ompRawEntry
	for _, line := range lines {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var e ompRawEntry
		if json.Unmarshal(line, &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

// readOmpRawEntries：流式读取 JSONL 条目并精确统计已消费的完整行字节数（包含超过 maxLine 被跳过的超大行及其换行符）。
func readOmpRawEntries(r io.Reader, maxLine int, completeOnly bool) ([]ompRawEntry, int64, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var buf []byte
	var lineBytes int64
	skipping := false
	var rawEntries []ompRawEntry
	var consumed int64
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			lineBytes += int64(len(chunk))
			if !skipping {
				if len(buf)+len(chunk) > maxLine {
					skipping, buf = true, buf[:0]
				} else {
					buf = append(buf, chunk...)
				}
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		hasNL := len(chunk) > 0 && chunk[len(chunk)-1] == '\n'
		if hasNL {
			consumed += lineBytes
		}
		if !skipping && len(buf) > 0 && (hasNL || !completeOnly) {
			trimmed := bytes.TrimSpace(buf)
			if len(trimmed) > 0 {
				var e ompRawEntry
				if json.Unmarshal(trimmed, &e) == nil {
					rawEntries = append(rawEntries, e)
				}
			}
		}
		buf, lineBytes, skipping = buf[:0], 0, false
		if err == io.EOF {
			return rawEntries, consumed, nil
		}
		if err != nil {
			return nil, 0, err
		}
	}
}

func readOmpAllRawEntries(path string) ([]ompRawEntry, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	rawEntries, _, err := readOmpRawEntries(fh, 32<<20, false)
	return rawEntries, err
}

// ompProbeFileLeaf：快速探测文件当前的活动叶 ID 与最后一条非头条目 ID（用于同大小原地改写检测）。
func ompProbeFileLeaf(path string) (leaf, lastRawID string, ok bool) {
	lines, truncated := tailLines(path, ompTail)
	rawEntries := parseOmpRawLines(lines)
	if len(rawEntries) == 0 {
		if truncated {
			return "", "", false
		}
		return "", "", true
	}
	var nonHeader []*ompRawEntry
	byID := map[string]bool{}
	for i := range rawEntries {
		e := &rawEntries[i]
		if e.Type == "title" || e.Type == "session" {
			continue
		}
		nonHeader = append(nonHeader, e)
		if e.ID != "" {
			byID[e.ID] = true
		}
	}
	if len(nonHeader) == 0 {
		if truncated {
			return "", "", false
		}
		return "", "", true
	}
	last := nonHeader[len(nonHeader)-1]
	lastRawID = last.ID
	if truncated {
		l, hasLeaf := sessionEntryLeafId(last)
		if !hasLeaf {
			if _, explicit := last.activeLeafSpec(); explicit {
				return "", lastRawID, true
			}
			if fb := lastSelfSelectedLeafId(nonHeader); fb != "" {
				return fb, lastRawID, true
			}
			return "", lastRawID, false
		}
		if l != last.ID && !byID[l] {
			full, err := readOmpAllRawEntries(path)
			if err != nil {
				return "", lastRawID, false
			}
			resolved, _ := resolveSessionLeafId(full)
			return resolved, lastRawID, true
		}
		return l, lastRawID, true
	}
	resolved, _ := resolveSessionLeafId(rawEntries)
	return resolved, lastRawID, true
}

// readOmpEntriesWithReader：完整解析一份 omp 会话文件，重建活动分支并返回全部 Entry、同步后的 ompReader 及消费的字节偏移量。
// completeOnly=true 时跳过末尾尚未写完（无换行符）的半行，避免增量跟读重复消费。
func readOmpEntriesWithReader(path string, completeOnly bool) ([]Entry, ompReader, int64, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, ompReader{}, 0, err
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil {
		return nil, ompReader{}, 0, err
	}
	rawEntries, consumed, err := readOmpRawEntries(fh, 32<<20, completeOnly)
	if err != nil {
		return nil, ompReader{}, 0, err
	}
	leaf, hasTree := resolveSessionLeafId(rawEntries)
	lastRawID := ""
	for i := len(rawEntries) - 1; i >= 0; i-- {
		if rawEntries[i].Type != "title" && rawEntries[i].Type != "session" {
			lastRawID = rawEntries[i].ID
			break
		}
	}
	active := ompSelectActiveBranch(rawEntries)
	var rd ompReader
	rd.fileMtime = fi.ModTime().UnixNano()
	var out []Entry
	for i := range active {
		out = append(out, rd.feed(&active[i])...)
	}
	rd.hasTree = hasTree
	rd.activeLeaf = leaf
	rd.lastRawID = lastRawID
	if hasTree && leaf == "" {
		rd.lastID = ""
	}
	return out, rd, consumed, nil
}

// readOmpEntries：整个 omp 会话的活动分支转成 Entry 列表；太长的只留最后 limit 条（匹配 readCodexEntries / readAgyEntries）
func readOmpEntries(path string, limit int) ([]Entry, bool, error) {
	out, _, _, err := readOmpEntriesWithReader(path, false)
	if err != nil {
		return nil, false, err
	}
	truncated := false
	if limit > 0 && len(out) > limit {
		out, truncated = out[len(out)-limit:], true
	}
	return out, truncated, nil
}

// ---- 子代理 ----

// ompSubagentFiles：找会话同名的产物目录（去掉 .jsonl 后缀）里的子代理 jsonl 文件（跳过隐藏 / tmp）
func ompSubagentFiles(sessionPath string) []string {
	stem, ok := strings.CutSuffix(sessionPath, ".jsonl")
	if !ok || stem == "" {
		return nil
	}
	var out []string
	scanDir := func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".tmp") {
				continue
			}
			if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() {
				out = append(out, filepath.Join(dir, name))
			}
		}
	}
	scanDir(stem)
	scanDir(filepath.Join(stem, "subagents"))
	sort.Strings(out)
	return out
}

func ompSubagentMeta(path string) (id, title string, created int64) {
	id = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	var f ompFile
	f.path = path
	readOmpMeta(&f, 0, 0)
	if f.id != "" {
		id = f.id
	}
	created = f.created
	title = cmp.Or(f.title, readOmpTitle(path))
	return id, title, created
}

// ompTasks：omp 对话里还在跑的子代理（给对话页 AgentsPanel 用）
func (s *Server) ompTasks(r *ompReader, sessionPath string) []Subagent {
	out := []Subagent{}
	now := time.Now()
	seenAgent := map[string]bool{}
	seenCall := map[string]bool{}

	for _, p := range ompSubagentFiles(sessionPath) {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		mtime := fi.ModTime().UnixMilli()
		if mtime > 0 && now.Sub(time.UnixMilli(mtime)) > agentStale {
			continue
		}
		live := readOmpLive(p)
		if !live.open {
			continue
		}
		id, title, created := ompSubagentMeta(p)
		if created == 0 {
			created = mtime
		}
		_, doing := live.doing()
		sa := Subagent{
			ToolUseID:   "omp:" + id,
			AgentID:     id,
			Type:        "subagent",
			Description: cmp.Or(title, strings.TrimSuffix(filepath.Base(p), ".jsonl")),
			Background:  true,
			StartedAt:   created,
			Step:        doing,
			UpdatedAt:   mtime,
		}
		// 尝试关联主会话里未结束的 task 调用
		if r != nil {
			base := strings.TrimSuffix(filepath.Base(p), ".jsonl")
			for _, sub := range r.subs {
				if sub.call != "" && (strings.Contains(base, sub.call) || strings.EqualFold(sub.artifact, id) || strings.EqualFold(sub.artifact, p)) {
					sa.ToolUseID = sub.call
					sa.Type = cmp.Or(sub.agent, sa.Type)
					sa.Description = cmp.Or(sub.desc, sa.Description, oneLine(sub.prompt, 80))
					if sub.at > 0 {
						sa.StartedAt = sub.at
					}
					seenCall[sub.call] = true
					break
				}
			}
		}
		seenAgent[strings.ToLower(id)] = true
		out = append(out, sa)
	}
	if r != nil {
		for _, sub := range r.subs {
			if sub.done || seenCall[sub.call] {
				continue
			}
			if sub.at > 0 && now.Sub(time.UnixMilli(sub.at)) > agentStale {
				continue
			}
			if sub.artifact != "" && seenAgent[strings.ToLower(sub.artifact)] {
				continue
			}
			out = append(out, Subagent{
				ToolUseID:   sub.call,
				AgentID:     sub.artifact,
				Type:        cmp.Or(sub.agent, "subagent"),
				Description: cmp.Or(sub.desc, oneLine(sub.prompt, 80)),
				Background:  false,
				StartedAt:   sub.at,
				Step:        "运行中",
			})
		}
	}
	slices.SortFunc(out, func(a, b Subagent) int { return cmp.Compare(a.StartedAt, b.StartedAt) })
	return out
}

func ompFindSubagentFile(sessionFile, id, tool string) (path, agentID string) {
	files := ompSubagentFiles(sessionFile)
	matchKey := func(want string) (string, string) {
		want = strings.TrimSpace(want)
		if want == "" || strings.ContainsAny(want, "/\\") || want == "." || want == ".." {
			return "", ""
		}
		wantLow := strings.ToLower(want)
		for _, p := range files {
			stem := strings.TrimSuffix(filepath.Base(p), ".jsonl")
			sid, _, _ := ompSubagentMeta(p)
			if strings.EqualFold(stem, want) || strings.EqualFold(sid, want) {
				return p, cmp.Or(sid, stem)
			}
			if strings.Contains(strings.ToLower(stem), wantLow) {
				return p, cmp.Or(sid, stem)
			}
		}
		return "", ""
	}
	if id != "" {
		if p, aid := matchKey(id); p != "" {
			return p, aid
		}
	}
	if tool != "" {
		if stripped, ok := strings.CutPrefix(tool, "omp:"); ok {
			if p, aid := matchKey(stripped); p != "" {
				return p, aid
			}
		}
		if p, aid := matchKey(tool); p != "" {
			return p, aid
		}
		// 从主会话里找这次 toolCall 的 toolResult details 是否指明了子代理产物/ID
		if _, rd, _, err := readOmpEntriesWithReader(sessionFile, false); err == nil {
			if sub := rd.subs[tool]; sub != nil && sub.artifact != "" {
				artBase := strings.TrimSuffix(filepath.Base(sub.artifact), ".jsonl")
				if p, aid := matchKey(artBase); p != "" {
					return p, aid
				}
			}
		}
	}
	return "", ""
}

// writeOmpAgent：omp 的子代理过程（产物目录下的 .jsonl），与 writeCodexAgent / writeAgyAgent 一致
func (s *Server) writeOmpAgent(w http.ResponseWriter, r *http.Request, sessionFile, cwd string) {
	q := r.URL.Query()
	id := subagentParam(q)
	tool := q.Get("tool")
	path, agentID := ompFindSubagentFile(sessionFile, id, tool)
	if path == "" && id != "" && s != nil {
		if f, ok := s.ompByID(id); ok {
			path, agentID = f.path, f.id
		}
	}
	if path == "" {
		writeErr(w, http.StatusNotFound, "找不到这个子代理的记录")
		return
	}
	entries, _, err := readOmpEntries(path, sessionLimit)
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
	writeJSON(w, map[string]any{"agentId": agentID, "page": pageOf(entries, 0, before, limit)})
}

func ompRealPath(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil && r != "" {
		return filepath.Clean(r)
	}
	return p
}
