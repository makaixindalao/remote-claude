package main

import (
	"cmp"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// codex 的网页对话。做法和 claude 的一样（见 chat.go）：tmux 里跑的是交互式的 codex TUI，
//
//	看：跟着读它的会话文件 rollout-*.jsonl（codex.go 的 codexReader），新的条目推给页面
//	说：括号粘贴进输入框再回车；这一轮开着时发的话 codex 当场插进去，不排队
//	批：codex 的 hooks 得在它的配置里登记信任，没法按次挂，所以要批准的命令是 TUI 自己弹的选择列表 ——
//	    从窗格里认出来（parseCodexDialog），对话页上显示成卡片，点哪项就在终端里选哪项；超时自动同意也照样数
//	状态：没有 hooks，全靠扫（tmux_agents.go 的 probeCodex）：会话文件的最后一截说明这一轮开没开着、在干什么
//	切模型 / effort：打 /model，在弹出来的两层列表里选，最后按 s（只改这个会话；回车会存成 codex 的默认值）
//	切权限：打 /permissions，在列表里选
//
// 窗格的样子是在 codex 0.162 上量的。不是 rcweb 起的 codex（手动在 tmux 里开的）扫到了也一样能当网页对话用。

// ---- 权限预设 ----

// codex 没有 claude 那样的权限模式，是「沙箱 × 什么时候问」的几档预设，TUI 的 /permissions 里就这四项。
// 名字照它列表里的原话（小写、连字符）
var codexModes = []struct {
	mode, label string
	flags       []string // 起的时候怎么指定
}{
	{"ask-for-approval", "Ask for approval", []string{"-s", "workspace-write", "-a", "on-request"}},
	{"approve-for-me", "Approve for me", []string{"--approve-for-me"}},
	{"full-access", "Full Access", []string{"--dangerously-bypass-approvals-and-sandbox"}},
	{"read-only", "Read Only", []string{"-s", "read-only", "-a", "on-request"}},
}

const codexDefaultMode = "ask-for-approval"

func codexMode(mode string) (label string, flags []string, ok bool) {
	for _, m := range codexModes {
		if m.mode == mode {
			return m.label, m.flags, true
		}
	}
	return "", nil, false
}

// codexPermissions：会话文件里记的权限（turn_context 和 thread_settings_applied 都带着这几项）
type codexPermissions struct {
	Approval string `json:"approval_policy"`
	Reviewer string `json:"approvals_reviewer"`
	Profile  *struct {
		ID string `json:"id"`
	} `json:"active_permission_profile"`
}

// mode：对应 /permissions 里的哪一档。sandbox 是老写法 sandbox_policy.type（没有 active_permission_profile 时看它）；
// 一项都没记就是空的（不知道）。四档以外的组合（命令行上自己配的）写成「沙箱/审批」
func (p codexPermissions) mode(sandbox string) string {
	if p.Profile != nil && p.Profile.ID != "" {
		sandbox = strings.TrimPrefix(p.Profile.ID, ":")
	}
	switch {
	case sandbox == "" && p.Approval == "":
		return ""
	case sandbox == "danger-full-access":
		return "full-access"
	case sandbox == "read-only":
		return "read-only"
	case p.Reviewer == "auto_review":
		return "approve-for-me"
	case p.Approval == "" || p.Approval == "on-request":
		return codexDefaultMode
	}
	return sandbox + "/" + p.Approval
}

// ---- 窗格 ----

var (
	// 选择列表最下面那行提示：enter select · esc back、Press enter to confirm or esc to cancel、enter default · s session · esc back
	codexHintRe = regexp.MustCompile(`(?i)\benter\b.*\besc\b`)
	// 选项：「› 1. Yes, proceed (y)」「  2. No」。光标是 ›，没光标的缩两格，数字在同一列
	codexOptRe = regexp.MustCompile(`^(› |  )(\d{1,2})\.\s+(\S.*)$`)
	// 选项里名字和说明排成两栏，中间至少隔两格
	codexColsRe = regexp.MustCompile(`^(.*?\S)\s{2,}(\S.*)$`)
	// 第一次进一个目录先问信不信任
	codexTrustRe = regexp.MustCompile(`(?m)^› 1\. Trust and continue`)
	// 浮在对话内容上面的确认框：光标那一项前面垫着别的字（见 codexOverlay）
	codexOverlayRe = regexp.MustCompile(`^(.{2,}?)› \d{1,2}\. \S`)
)

func paneLines(pane string) []string {
	lines := strings.Split(pane, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t\r")
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// codexComposer：输入框在第几行，没有是 -1。输入框是最下面那行以 › 开头的（对话里人说过的话也以 › 开头，所以从下往上找），
// 它下面只有输入的续行（缩两格）和状态栏；弹着选择列表时输入框不在，最下面是那行按键提示
func codexComposer(lines []string) int {
	if len(lines) == 0 || codexHintRe.MatchString(lines[len(lines)-1]) {
		return -1
	}
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-40; i-- {
		switch l := lines[i]; {
		case l == "›" || strings.HasPrefix(l, "› "):
			return i
		case l != "" && !strings.HasPrefix(l, " "):
			return -1 // 顶格写着别的：是对话内容，输入框不在
		}
	}
	return -1
}

// codexOverlay：有的确认框（切 Full Access 前那句「Enable full access?」）不占输入框的位置，是浮在对话内容上面的一块，
// 输入框还画在最下面，但按键都归它。认法：光标那一项（› 1.）不顶格，往下几行有那行按键提示，两样在同一列。
// 返回把那一块单独抠出来的字（左边垫着的对话内容裁掉），可以直接交给 parseCodexDialog
func codexOverlay(lines []string) (string, bool) {
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-dialogLookBack; i-- {
		m := codexOverlayRe.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		col := cellWidth(m[1])
		for j := i + 1; j < len(lines) && j <= i+8; j++ {
			hint := cropCells(lines[j], col)
			if !strings.HasPrefix(hint, "  ") || !codexHintRe.MatchString(hint) {
				continue
			}
			var out []string
			for _, l := range lines[max(0, i-dialogBodyMax) : j+1] {
				out = append(out, strings.TrimRight(cropCells(l, col), " "))
			}
			return strings.Join(out, "\n"), true
		}
	}
	return "", false
}

// cropCells：一行从第 col 格起的部分（中日韩文字占两格）
func cropCells(line string, col int) string {
	n := 0
	for i, r := range line {
		if n >= col {
			return line[i:]
		}
		n += cellWidth(string(r))
	}
	return ""
}

// codexScreen：窗格现在是什么样 —— 输入框在不在（能不能往里打字），弹着的选择列表认不认得出来
func codexScreen(pane string) (ready bool, dlg *TUIDialog) {
	lines := paneLines(pane)
	if text, ok := codexOverlay(lines); ok {
		if d, ok := parseCodexDialog(text); ok {
			return false, &d
		}
	}
	if codexComposer(lines) >= 0 {
		return true, nil
	}
	if d, ok := parseCodexDialog(pane); ok {
		return false, &d
	}
	return false, nil
}

func codexInputReady(pane string) bool {
	ready, _ := codexScreen(pane)
	return ready
}

// codexPromptText：输入框里现在真打了的字（第一行）。空着时那句淡色的 Ask Codex to do anything 不算
func codexPromptText(styled string) string {
	lines := strings.Split(styled, "\n")
	plain := make([]string, len(lines))
	for i, l := range lines {
		plain[i] = ansiRe.ReplaceAllString(l, "")
	}
	plain = paneLines(strings.Join(plain, "\n"))
	i := codexComposer(plain)
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(withoutDim(lines[i])), "›"))
}

// inputReadyFor / promptTextFor：各 CLI 的输入框长得不一样
func inputReadyFor(agent, pane string) bool {
	switch agent {
	case agentCodex:
		return codexInputReady(pane)
	case agentAgy:
		return agyInputReady(pane)
	case agentOmp:
		return ompInputReady(pane)
	case agentOpencode:
		return opencodeInputReady(pane)
	}
	return inputReady(pane)
}

func promptTextFor(agent, styled string) string {
	switch agent {
	case agentCodex:
		return codexPromptText(styled)
	case agentAgy:
		return agyPromptText(styled)
	case agentOmp:
		return ompPromptText(styled)
	case agentOpencode:
		return opencodePromptText(styled)
	}
	return promptText(styled)
}

// parseCodexDialog 从窗格的文字里认出 codex 弹着的选择列表：批准命令 / 改动、/model、/permissions、信任目录……
// 调用的人先确认过输入框不在。样子（0.162）：
//
//	  Would you like to run the following command?
//
//	  Reason: …
//
//	  $ curl -sI https://example.com
//
//	› 1. Yes, proceed (y)
//	  2. Yes, and don't ask again for commands that start with `curl` (p)
//	  3. No, and tell Codex what to do differently (esc)
//
//	  Press enter to confirm or esc to cancel
func parseCodexDialog(text string) (TUIDialog, bool) {
	lines := paneLines(text)
	type opt struct {
		n      int
		cursor bool
		label  string
	}
	at := func(i int) (opt, bool) {
		m := codexOptRe.FindStringSubmatch(lines[i])
		if m == nil {
			return opt{}, false
		}
		n, _ := strconv.Atoi(m[2])
		return opt{n: n, cursor: m[1] == "› ", label: strings.TrimSpace(m[3])}, true
	}
	cur := -1
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-dialogLookBack; i-- {
		if o, ok := at(i); ok && o.cursor {
			cur = i
			break
		}
	}
	if cur < 0 {
		return TUIDialog{}, false
	}
	// 往上、往下把整个列表收齐：编号一个接一个的是选项，缩得更深的是上一项说明折下来的字
	deeper := func(l string) bool { return strings.HasPrefix(l, "    ") }
	c, _ := at(cur)
	first, want := cur, c.n-1
	for i := cur - 1; i >= 0 && lines[i] != "" && want >= 1; i-- {
		if o, ok := at(i); ok && !o.cursor {
			if o.n != want {
				break
			}
			first, want = i, want-1
		} else if !deeper(lines[i]) {
			break
		}
	}
	last, want := cur, c.n+1
	for i := cur + 1; i < len(lines) && lines[i] != ""; i++ {
		if o, ok := at(i); ok && !o.cursor {
			if o.n != want {
				break
			}
			want++
		} else if !deeper(lines[i]) {
			break
		}
		last = i
	}
	d := TUIDialog{}
	for i := first; i <= last; i++ {
		o, ok := at(i)
		if !ok {
			if k := len(d.Options) - 1; k >= 0 {
				d.Options[k].Desc = strings.TrimSpace(d.Options[k].Desc + " " + strings.TrimSpace(lines[i]))
			}
			continue
		}
		if o.cursor {
			d.Cursor = len(d.Options)
		}
		do := DialogOption{N: o.n, Label: o.label}
		if m := codexColsRe.FindStringSubmatch(o.label); m != nil {
			do.Label, do.Desc = m[1], m[2]
		}
		d.Options = append(d.Options, do)
	}
	if len(d.Options) == 0 || d.Options[0].N != 1 {
		return TUIDialog{}, false
	}
	for i := last + 1; i < len(lines); i++ {
		if lines[i] != "" {
			d.Hint = strings.TrimSpace(lines[i])
			break
		}
	}
	// 列表上面那一段是这个框的正文：到顶格写的一行（对话内容）或者连着两个空行为止
	q := first - 1
	for q >= 0 && lines[q] == "" {
		q--
	}
	top := q
	for top >= 0 && q-top < dialogBodyMax {
		l := lines[top]
		if !strings.HasPrefix(l, " ") && !(l == "" && top > 0 && lines[top-1] != "") {
			break
		}
		top--
	}
	var body []string
	for _, l := range lines[top+1 : q+1] {
		body = append(body, strings.TrimPrefix(l, "  "))
	}
	for len(body) > 0 && body[0] == "" {
		body = body[1:]
	}
	if len(body) > 0 {
		// 第一行是问句（批准类的）或者标题（/model 这类列表）
		if head := strings.TrimSpace(body[0]); strings.HasSuffix(head, "?") {
			d.Question = head
		} else {
			d.Title = head
		}
		d.Body = strings.TrimSpace(strings.Join(body[1:], "\n"))
	}
	// 权限确认：超时自动同意只认这一种（Would you like to run the following command? / make the following edits? …）
	if strings.HasPrefix(d.Question, "Would you like to ") && len(d.Options) >= 2 && strings.HasPrefix(d.Options[0].Label, "Yes") {
		d.Approve = d.Options[0].N
	}
	sum := sha1.New()
	fmt.Fprintf(sum, "codex\x00%s\x00%s\x00%s", d.Title, d.Question, d.Body)
	for _, o := range d.Options {
		fmt.Fprintf(sum, "\x00%d.%s", o.N, o.Label)
	}
	d.ID = hex.EncodeToString(sum.Sum(nil))[:12]
	return d, true
}

// ---- 跟读会话文件 ----

// readAppended：文件从 offset 往后新追加的完整行。shrunk：文件比 offset 还短（换了一份），调用方从头来
func readAppended(path string, offset int64) (data []byte, shrunk bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == offset {
		return nil, false
	}
	if fi.Size() < offset {
		return nil, true
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, false
	}
	data, err = io.ReadAll(io.LimitReader(f, 512<<20))
	if err != nil {
		return nil, false
	}
	end := strings.LastIndexByte(string(data), '\n')
	if end < 0 {
		return nil, false // 最后一行还没写完
	}
	return data[:end+1], false
}

// syncCodexLocked：和 syncLocked 一样，读的是 codex 的 rollout。path 为空 = 还没说过话，没有会话文件
func (rm *room) syncCodexLocked(path string) (added []Entry, reset bool, turns []int64) {
	if path != rm.path {
		rm.path, rm.offset, rm.entries, rm.base, rm.usage = path, 0, nil, 0, nil
		rm.codex, rm.turnOpen = codexReader{}, false
		reset = true
	}
	if path == "" {
		return nil, reset, nil
	}
	data, shrunk := readAppended(path, rm.offset)
	if shrunk {
		rm.offset, rm.entries, rm.base, rm.codex = 0, nil, 0, codexReader{}
		reset = true
		data, _ = readAppended(path, 0)
	}
	if len(data) == 0 {
		return nil, reset, nil
	}
	rm.offset += int64(len(data))
	first := len(rm.entries)
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		users := rm.codex.users
		es, flip := rm.codex.line([]byte(line))
		if flip {
			rm.entries, rm.base, first, reset = nil, 0, 0, true
		}
		for ; users < rm.codex.users; users++ {
			rm.outboxDoneLocked() // 网页刚发的那条进了记录
		}
		rm.entries = append(rm.entries, es...)
	}
	rm.turnOpen, rm.usage = rm.codex.open, rm.codex.usage
	turns, rm.codex.turns = rm.codex.turns, nil
	added = rm.entries[first:]
	if n := len(rm.entries) - sessionLimit; n > 0 {
		rm.entries = append([]Entry(nil), rm.entries[n:]...)
		rm.base += n
		if len(added) > len(rm.entries) {
			added = rm.entries
		}
	}
	return added, reset, turns
}

// codexTasks：Codex 对话里还在跑的子代理（给对话页 AgentsPanel 用）。
// 优先读子代理自己的 rollout 最后一截看 open / doing()；在主会话里已经收到 completed / shutdown 的跳过
func (s *Server) codexTasks(r *codexReader, sessionID string) []Subagent {
	if s == nil {
		return []Subagent{}
	}
	byAgent := map[string]*codexSub{}
	for _, sub := range r.subs {
		for _, id := range sub.agents {
			byAgent[id] = sub
		}
	}
	seen := map[string]bool{}
	var files []codexFile
	for _, f := range s.codexChildren(sessionID) {
		seen[f.id] = true
		files = append(files, f)
	}
	for id := range byAgent {
		if !seen[id] {
			if f, ok := s.codexByID(id); ok {
				seen[id] = true
				files = append(files, f)
			}
		}
	}
	out := []Subagent{}
	now := time.Now()
	for _, f := range files {
		if r.subDone[f.id] {
			continue
		}
		if f.mtime > 0 && now.Sub(time.UnixMilli(f.mtime)) > agentStale {
			continue
		}
		live := readCodexLive(f.path)
		if !live.open {
			continue
		}
		_, doing := live.doing()
		sub := byAgent[f.id]
		sa := Subagent{
			ToolUseID:  "codex:" + f.id,
			AgentID:    f.id,
			Type:       cmp.Or(f.subRole, "subagent"),
			Background: true,
			StartedAt:  f.created,
			Step:       doing,
			UpdatedAt:  f.mtime,
		}
		if sub != nil {
			sa.ToolUseID = cmp.Or(sub.call, sa.ToolUseID)
			if sa.StartedAt == 0 {
				sa.StartedAt = sub.at
			}
			sa.Description = cmp.Or(f.subName, oneLine(sub.prompt, 80))
		} else {
			sa.Description = cmp.Or(f.subName, s.codexTitle(f.path))
		}
		out = append(out, sa)
	}
	slices.SortFunc(out, func(a, b Subagent) int { return cmp.Compare(a.StartedAt, b.StartedAt) })
	return out
}

// lookAtCodexPane：codex 的 lookAtPane —— 输入框在不在、弹着的选择列表是什么。
// 名称、模型、权限都不从窗格上读：会话记录里有（扫的时候记进状态里了）
func (h *chatHub) lookAtCodexPane(rm *room) {
	pane, err := h.s.capturePane(rm.name)
	if err != nil {
		return
	}
	ready, dlg := codexScreen(pane)
	h.trackDialog(rm.name, dlg)
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.dialog = !ready
	if j := mustString(dlg); j != rm.lastDialog {
		rm.lastDialog, rm.tui = j, dlg
		rm.broadcastLocked(map[string]any{"type": "dialog", "dialog": dlg, "now": time.Now().UnixMilli()})
	}
}

// ---- 目录：有哪些模型、各有哪几档 effort ----

type codexModel struct {
	Slug    string `json:"slug"`
	Name    string `json:"display_name"`
	Desc    string `json:"description"`
	Default string `json:"default_reasoning_level"`
	Levels  []struct {
		Effort string `json:"effort"`
	} `json:"supported_reasoning_levels"`
	Visibility string `json:"visibility"`
	Priority   int    `json:"priority"`
}

func (m codexModel) supports(effort string) bool {
	for _, l := range m.Levels {
		if l.Effort == effort {
			return true
		}
	}
	return false
}

type codexCatalogCache struct {
	mu     sync.Mutex
	stamp  string // 两个文件的修改时间
	models []codexModel
	model  string // config.toml 里的默认模型、effort
	effort string
	raw    json.RawMessage
}

// 输入框里打 / 能选的 codex 命令。只列在网页上发了有用的：弹选择列表的会显示成卡片，
// 只在终端里出字的（/status、/diff）、要在终端里接着打字的不列，那些切到终端用
var codexCommands = []map[string]string{
	{"name": "compact", "description": "压缩上下文：把前面的对话总结一遍，腾出窗口"},
	{"name": "init", "description": "让 Codex 看一遍项目，写一份 AGENTS.md"},
	{"name": "review", "description": "审查改动：选和哪个分支比、没提交的改动，还是某个提交"},
	{"name": "new", "description": "在这个终端里另开一个新会话（现在这个留在会话记录里）"},
}

var codexTopKeyRe = regexp.MustCompile(`^\s*(model|model_reasoning_effort)\s*=\s*"([^"]*)"`)

// codexDefaults：config.toml 最上面（第一个 [表] 之前）写的默认模型和 effort
func codexDefaults(data []byte) (model, effort string) {
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "[") {
			break
		}
		if m := codexTopKeyRe.FindStringSubmatch(line); m != nil {
			if m[1] == "model" {
				model = m[2]
			} else {
				effort = m[2]
			}
		}
	}
	return model, effort
}

// codexCatalogLocked：读 codex 自己缓存的模型表（models_cache.json）和 config.toml，文件没变就用上次的
func (s *Server) codexCatalogLocked() *codexCatalogCache {
	c := &s.codexCat
	cachePath, confPath := filepath.Join(s.cfg.CodexDir, "models_cache.json"), filepath.Join(s.cfg.CodexDir, "config.toml")
	stamp := ""
	for _, p := range []string{cachePath, confPath} {
		if fi, err := os.Stat(p); err == nil {
			stamp += fmt.Sprintf("%d.%d;", fi.ModTime().UnixNano(), fi.Size())
		}
	}
	if stamp == c.stamp && c.raw != nil {
		return c
	}
	var file struct {
		Models []codexModel `json:"models"`
	}
	if data, err := os.ReadFile(cachePath); err == nil {
		_ = json.Unmarshal(data, &file)
	}
	conf, _ := os.ReadFile(confPath)
	c.stamp, c.models = stamp, nil
	c.model, c.effort = codexDefaults(conf)
	for _, m := range file.Models {
		if m.Slug != "" && (m.Visibility == "" || m.Visibility == "list" || m.Slug == c.model) {
			c.models = append(c.models, m)
		}
	}
	slices.SortStableFunc(c.models, func(a, b codexModel) int { return a.Priority - b.Priority })
	if c.model == "" && len(c.models) > 0 {
		c.model = c.models[0].Slug
	}
	item := func(value string, m codexModel, desc string) map[string]any {
		levels := []string{}
		for _, l := range m.Levels {
			levels = append(levels, l.Effort)
		}
		return map[string]any{"value": value, "displayName": m.Name, "description": desc, "resolvedModel": m.Slug,
			"supportedEffortLevels": levels, "defaultEffort": c.defaultEffort(m)}
	}
	models := []map[string]any{}
	for _, m := range c.models {
		if m.Slug == c.model { // default：不带 -m 起，用的就是 config.toml 里这个
			models = append(models, item("default", m, strings.TrimSpace("Codex 的默认模型（config.toml） · "+m.Desc)))
		}
	}
	for _, m := range c.models {
		models = append(models, item(m.Slug, m, m.Desc))
	}
	c.raw, _ = json.Marshal(map[string]any{"models": models, "commands": codexCommands})
	return c
}

// defaultEffort：不指定 effort 时这个模型实际用哪一档 —— config.toml 里写了、这个模型又支持就是它，否则是模型自己的
func (c *codexCatalogCache) defaultEffort(m codexModel) string {
	if m.supports(c.effort) {
		return c.effort
	}
	return m.Default
}

// find：按 slug 找模型；空的、default 是 config.toml 里的那个
func (c *codexCatalogCache) find(model string) (codexModel, bool) {
	if model == "" || model == "default" {
		model = c.model
	}
	for _, m := range c.models {
		if m.Slug == model {
			return m, true
		}
	}
	return codexModel{}, false
}

func (s *Server) codexCatalog() json.RawMessage {
	s.codexCat.mu.Lock()
	defer s.codexCat.mu.Unlock()
	return s.codexCatalogLocked().raw
}

// codexResolve：选的模型（可能是 default / 空）是哪个、没指定 effort 时是哪一档
func (s *Server) codexResolve(model string) (slug, defEffort string, m codexModel, ok bool) {
	s.codexCat.mu.Lock()
	defer s.codexCat.mu.Unlock()
	c := s.codexCatalogLocked()
	if m, ok = c.find(model); !ok {
		return model, "", m, false
	}
	return m.Slug, c.defaultEffort(m), m, true
}

// ---- 起 ----

// codexChatCommand：tmux 里跑的 codex。模型、权限预设在命令行上指定；resume 是续哪个会话。
// effort 不在这里：命令行上只能用 -c model_reasoning_effort=… 指定，而带了 -c 的 TUI 不走 codex 的常驻服务、自己另起一套，
// 续一个刚结束的会话时会撞上常驻服务还占着的锁（This conversation is open in another app）。起来以后在 TUI 里切（见 startChat）
func (s *Server) codexChatCommand(resume string, o ChatStart) string {
	parts := []string{"env", "-u", "TMUX", "-u", "TMUX_PANE", shq(s.agentBin(agentCodex))}
	if o.Model != "" && o.Model != "default" {
		parts = append(parts, "-m", shq(o.Model))
	}
	if _, flags, ok := codexMode(o.PermissionMode); ok {
		parts = append(parts, flags...)
	}
	if resume != "" {
		parts = append(parts, "resume", resume)
	}
	return strings.Join(parts, " ")
}

// waitCodexReady：等 codex 出现输入框。第一次进这个目录会先问信不信任 —— 在网页上选了这个项目开对话就是信任，替你选「是」
func (s *Server) waitCodexReady(name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pane, err := s.capturePane(name)
		if err != nil {
			return errors.New("codex 没起来（tmux 会话已经退出），到终端里看看")
		}
		switch {
		case codexTrustRe.MatchString(pane):
			_ = s.keys(name, "Enter")
			time.Sleep(400 * time.Millisecond)
			continue
		case strings.Contains(pane, codexLockedText):
			return errors.New("这个会话在别处开着（另一个 codex 占着它），codex 不让两边同时写。关掉那边再试，或者到终端里按 R 重试、按 F 另开一份接着聊")
		case codexInputReady(pane):
			// 续会话时输入框会先出来一下，再去接那个会话（接不上就换成上面那句）：稳住了才算
			time.Sleep(700 * time.Millisecond)
			if again, err := s.capturePane(name); err == nil && codexInputReady(again) {
				return nil
			}
			continue
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("codex 半天没出输入框，到终端里看看")
}

// 续会话时那个会话还被别的 codex 进程（另一个终端、IDE 插件）开着，TUI 停在这句上
const codexLockedText = "This conversation is open in another app"

var codexFooterRe = regexp.MustCompile(`^  (\S.*?) · `)

// codexFooterEffort：输入框下面状态栏上写的 effort（「GPT-6-Astra xhigh · ~/proj」里的 xhigh）；
// 状态栏被 /statusline 改成了别的样子、认不出来是空的
func codexFooterEffort(pane string) string {
	lines := paneLines(pane)
	i := codexComposer(lines)
	if i < 0 {
		return ""
	}
	for _, l := range lines[i+1:] {
		if m := codexFooterRe.FindStringSubmatch(l); m != nil {
			f := strings.Fields(m[1])
			if e := f[len(f)-1]; len(f) > 1 && codexEffortLabel[e] != "" {
				return e
			}
			return ""
		}
	}
	return ""
}

// ---- 在对话里切模型 / effort / 权限 ----

// TUI 的 effort 列表里写的是给人看的名字；max、ultra 收在「More reasoning…」下面的第二层
var codexEffortLabel = map[string]string{"minimal": "Minimal", "low": "Low", "medium": "Medium", "high": "High", "xhigh": "Extra high", "max": "Max", "ultra": "Ultra"}

var codexMarkRe = regexp.MustCompile(`\s*\((?:current|default)\)`)

// codexLabel：选项的名字，去掉后面的 (current) / (default)
func codexLabel(label string) string {
	return strings.TrimSpace(codexMarkRe.ReplaceAllString(label, ""))
}

var errCodexSwitch = errors.New("终端里的列表和预想的不一样，没敢选。到终端里切")

// codexWaitDialog：等终端里弹出标题以 title 开头的选择列表。输入框先回来了（没弹）是 ok=false
func (h *chatHub) codexWaitDialog(name, title string, wait time.Duration) (TUIDialog, bool, error) {
	deadline := time.Now().Add(wait)
	for {
		pane, err := h.s.capturePane(name)
		if err != nil {
			return TUIDialog{}, false, errors.New("tmux 会话不在了")
		}
		if _, d := codexScreen(pane); d != nil && strings.HasPrefix(cmp.Or(d.Title, d.Question), title) {
			return *d, true, nil
		}
		if time.Now().After(deadline) {
			return TUIDialog{}, false, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// codexMoveTo：把光标挪到名字是 label 的那一项，确认真的到了。返回挪完以后的列表
func (h *chatHub) codexMoveTo(name string, d TUIDialog, label string) (TUIDialog, error) {
	idx := slices.IndexFunc(d.Options, func(o DialogOption) bool { return codexLabel(o.Label) == label })
	if idx < 0 {
		return d, fmt.Errorf("终端的列表里没有「%s」这一项", label)
	}
	steps := idx - d.Cursor
	if steps == 0 {
		return d, nil
	}
	key := "Down"
	if steps < 0 {
		key, steps = "Up", -steps
	}
	if err := h.s.keys(name, slices.Repeat([]string{key}, steps)...); err != nil {
		return d, err
	}
	for i := 0; i < 15; i++ {
		time.Sleep(80 * time.Millisecond)
		pane, err := h.s.capturePane(name)
		if err != nil {
			return d, errors.New("tmux 会话不在了")
		}
		if _, d2 := codexScreen(pane); d2 != nil && d2.Title == d.Title && len(d2.Options) == len(d.Options) && d2.Cursor == idx {
			return *d2, nil
		}
	}
	return d, errors.New("终端里的光标没挪到那一项，没敢选。到终端里切")
}

// codexOpen：在输入框里打一个斜杠命令（/model、/permissions）。输入框不在、里面有字（有人在终端里打了一半）都不打
func (h *chatHub) codexOpen(name, command string) error {
	styled, plain, err := h.s.captureStyled(name)
	if err != nil {
		return errors.New("tmux 会话不在了")
	}
	if !codexInputReady(plain) {
		return errDialog
	}
	if codexPromptText(styled) != "" {
		return errors.New("终端的输入框里有没发出去的字，先发掉或者清掉再切")
	}
	if err := h.s.paste(name, command); err != nil {
		return err
	}
	time.Sleep(250 * time.Millisecond) // 等斜杠命令的菜单出来
	return h.s.keys(name, "Enter")
}

// codexBackOut：选到一半不对劲，按 Esc 一层层退出来，直到输入框回来
func (h *chatHub) codexBackOut(name string) {
	for i := 0; i < 4; i++ {
		pane, err := h.s.capturePane(name)
		if err != nil || codexInputReady(pane) {
			return
		}
		_ = h.s.keys(name, "Escape")
		time.Sleep(300 * time.Millisecond)
	}
}

func (h *chatHub) codexSettled(name string) error {
	for i := 0; i < 30; i++ {
		pane, err := h.s.capturePane(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		if codexInputReady(pane) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errDialog
}

// setCodexModel：把这个对话换到 model + effort（空的那项不变）。打 /model，第一层选模型，第二层选 effort 按 s ——
// 只改这个会话。那一层的回车是「存成默认」，会改掉 config.toml，所以只认提示里写着 s session 的列表，
// 事后再对一遍 config.toml，万一被改了就写回去
func (h *chatHub) setCodexModel(name, model, effort string) error {
	a, ok := h.s.status.chat(name)
	if !ok {
		return errors.New("对话不在了")
	}
	slug, defEffort, m, ok := h.s.codexResolve(cmp.Or(model, a.Model))
	if !ok {
		return fmt.Errorf("codex 的模型表里没有 %q", cmp.Or(model, a.Model))
	}
	effort = cmp.Or(effort, a.Effort)
	if !m.supports(effort) {
		effort = defEffort // 换到的模型没有现在这一档：用它不指定时的那档
	}
	label := codexEffortLabel[effort]
	if label == "" {
		return fmt.Errorf("不认识的 effort %q", effort)
	}
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	defer h.s.guardCodexDefaults()()
	if err := h.codexOpen(name, "/model"); err != nil {
		return err
	}
	fail := func(err error) error {
		h.codexBackOut(name)
		return err
	}
	d, ok, err := h.codexWaitDialog(name, "Select Model", 4*time.Second)
	if err != nil || !ok {
		return fail(cmp.Or(err, errCodexSwitch))
	}
	if d, err = h.codexMoveTo(name, d, m.Name); err != nil {
		return fail(err)
	}
	if err := h.s.keys(name, "Enter"); err != nil {
		return err
	}
	d, ok, err = h.codexWaitDialog(name, "Select Reasoning Level", 4*time.Second)
	if err != nil || !ok {
		return fail(cmp.Or(err, errCodexSwitch))
	}
	if effort == "max" || effort == "ultra" {
		if d, err = h.codexMoveTo(name, d, "More reasoning…"); err != nil {
			return fail(err)
		}
		if err := h.s.keys(name, "Enter"); err != nil {
			return err
		}
		if d, ok, err = h.codexWaitDialog(name, "Advanced Reasoning", 4*time.Second); err != nil || !ok {
			return fail(cmp.Or(err, errCodexSwitch))
		}
	}
	if d, err = h.codexMoveTo(name, d, label); err != nil {
		return fail(err)
	}
	if !strings.Contains(d.Hint, "s session") {
		return fail(errCodexSwitch)
	}
	if err := h.s.keys(name, "s"); err != nil {
		return err
	}
	if err := h.codexSettled(name); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	h.s.status.update(name, false, func(a *agentState) { a.Model, a.Effort, a.ModelAt, a.EffortAt = slug, effort, now, now })
	return nil
}

// setCodexMode：打 /permissions，在列表里选那一档。Full Access 会再问一句，网页上选了就是要切，替你答是
func (h *chatHub) setCodexMode(name, mode string) error {
	label, _, ok := codexMode(mode)
	if !ok {
		return fmt.Errorf("不认识的权限预设 %q", mode)
	}
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	if err := h.codexOpen(name, "/permissions"); err != nil {
		return err
	}
	d, ok, err := h.codexWaitDialog(name, "Update Model Permissions", 4*time.Second)
	if err != nil || !ok {
		h.codexBackOut(name)
		return cmp.Or(err, errCodexSwitch)
	}
	if _, err = h.codexMoveTo(name, d, label); err != nil {
		h.codexBackOut(name)
		return err
	}
	if err := h.s.keys(name, "Enter"); err != nil {
		return err
	}
	// Full Access 会再弹一个确认框（Enable full access?），它是浮着的，要等一下才出来：出来了答是，
	// 等了一会儿没出来（这个版本不问）也算切好了
	confirmed := false
	for i := 0; i < 40; i++ {
		time.Sleep(100 * time.Millisecond)
		pane, err := h.s.capturePane(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		ready, d := codexScreen(pane)
		switch {
		case d != nil && strings.HasPrefix(d.Question, "Enable full access") && codexLabel(d.Options[d.Cursor].Label) == "Yes, continue anyway":
			if err := h.s.keys(name, "Enter"); err != nil {
				return err
			}
			confirmed = true
			time.Sleep(200 * time.Millisecond)
		case ready && (mode != "full-access" || confirmed || i >= 15):
			now := time.Now().UnixMilli()
			h.s.status.update(name, false, func(a *agentState) { a.Mode, a.ModelAt = mode, now })
			return nil
		}
	}
	return errDialog
}

// guardCodexDefaults：记下 config.toml 里现在的默认模型和 effort，返回的函数在切完以后对一遍 ——
// 被改了（TUI 的按键和预想的不一样，存成了默认）就把那两行改回去，别的行不动
func (s *Server) guardCodexDefaults() func() {
	path := filepath.Join(s.cfg.CodexDir, "config.toml")
	before, err := os.ReadFile(path)
	if err != nil {
		return func() {}
	}
	model, effort := codexDefaults(before)
	return func() {
		time.Sleep(200 * time.Millisecond) // TUI 存配置是切完以后的事
		after, err := os.ReadFile(path)
		if m, e := codexDefaults(after); err != nil || (m == model && e == effort) {
			return
		}
		_ = os.WriteFile(path, withCodexDefaults(after, model, effort), 0o600)
	}
}

// withCodexDefaults：把 config.toml 最上面的 model / model_reasoning_effort 改成给的值（空 = 没有这一行）
func withCodexDefaults(data []byte, model, effort string) []byte {
	want := map[string]string{"model": model, "model_reasoning_effort": effort}
	lines := strings.Split(string(data), "\n")
	var out []string
	top := true
	for _, line := range lines {
		if top && strings.HasPrefix(strings.TrimSpace(line), "[") {
			top = false
			for _, k := range []string{"model", "model_reasoning_effort"} { // 原来有、现在没了的补回来
				if want[k] != "" {
					out = append(out, k+` = "`+want[k]+`"`)
				}
			}
		}
		if m := codexTopKeyRe.FindStringSubmatch(line); top && m != nil {
			if v := want[m[1]]; v != "" {
				out = append(out, m[1]+` = "`+v+`"`)
				want[m[1]] = ""
			}
			continue
		}
		out = append(out, line)
	}
	if top {
		for _, k := range []string{"model", "model_reasoning_effort"} {
			if want[k] != "" {
				out = append(out, k+` = "`+want[k]+`"`)
			}
		}
	}
	return []byte(strings.Join(out, "\n"))
}
