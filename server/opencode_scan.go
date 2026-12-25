package main

import (
	"cmp"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type opencodeProcKey struct {
	pid     int
	started int64
}

// opencodeClearedStore：记录某个 OpenCode 进程何时回到空首页（如执行 /clear），
// 之后该进程不再回弹启动命令行里的旧 --session，而是绑定该时刻之后同目录新建的未占用会话。
type opencodeClearedStore struct {
	mu sync.Mutex
	at map[opencodeProcKey]int64
}

func (c *opencodeClearedStore) mark(k opencodeProcKey, ts int64) {
	if c == nil || k.pid <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at == nil {
		c.at = map[opencodeProcKey]int64{}
	}
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	c.at[k] = ts
	// 防止长期运行无限累积已退出进程记录
	if len(c.at) > 256 {
		cutoff := ts - int64((24 * time.Hour).Milliseconds())
		for pk, v := range c.at {
			if v < cutoff {
				delete(c.at, pk)
			}
		}
	}
}

func (c *opencodeClearedStore) get(k opencodeProcKey) int64 {
	if c == nil || k.pid <= 0 {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at[k]
}

// tmux 里的 OpenCode 扫描与状态探测：
//
//	认会话    1) 命令行 --session / -s <id>
//	          2) 上一遍同 PID 认着的会话（除非 TUI 明显切到了空首页或别的标题）
//	          3) 窗格顶部标题匹配同目录会话
//	          4) 同目录下进程启动后最近写入的未被其它窗格占用的会话
//	认状态    结合 opencode.db 的 session_v2 / session_message / session_part 与 TUI 窗格状态
//	          （底栏 Build · <Model> · <variant>、上下文百分比、esc to interrupt、权限弹窗）

var (
	opencodeCtxPctRe        = regexp.MustCompile(`\b\d+(?:\.\d+)?[KMBkmb]?\s*\((\d{1,3})%\)`)
	opencodePctOnlyRe       = regexp.MustCompile(`\((\d{1,3})%\)`)
	opencodeSpinnerRe       = regexp.MustCompile(`[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏]`)
	opencodeTokenRe         = regexp.MustCompile(`\b\d+(?:\.\d+)?[KMBkmb]\s*\(\d{1,3}%\)`)
	opencodeBannerRe        = regexp.MustCompile(`[▄▀█▓▒░]{4,}`)
	opencodeHdrTrailTokenRe = regexp.MustCompile(`\s+\d+(?:\.\d+)?[KMBkmb]?\s*\(\d{1,3}%\)\s*$`)
	opencodeHdrTrailCostRe  = regexp.MustCompile(`\s+\$[\d.]+\s*$`)
	opencodeHdrTrailCtrlRe  = regexp.MustCompile(`(?i)\s{2,}ctrl\+p\b.*$`)
	opencodeHdrTrailAppRe   = regexp.MustCompile(`(?i)\s{2,}opencode\b.*$`)
	opencodeHdrTrailTokWRe  = regexp.MustCompile(`(?i)\s+\d+(?:\.\d+)?[KMBkmb]\s+tokens?\s*$`)
	opencodeHdrHashLeadRe   = regexp.MustCompile(`^#+\s+`)
)

var opencodeEffortWords = map[string]bool{
	"minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true, "fast": true,
}

// opencodeFooter：解析 OpenCode TUI 输入框底栏与最底下状态行：
//
//	┃  Build · Gemini 4 Neon Google AI Ultra plan · xhigh
//	╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀
//	~/workspace/zmcc:main                         27.2K (3%)  ctrl+p commands
//
// 返回 mode（build / plan）、model、effort（variant）、ctxPct（0–100）和是否识别成功
func opencodeFooter(pane string) (mode, model, effort string, ctxPct int, ok bool) {
	lines := paneLines(pane)
	if len(lines) == 0 {
		return "", "", "", 0, false
	}

	// 从底栏提取上下文百分比（27.2K (3%)）
	_, footerIdx, borderIdx := opencodeComposerBounds(lines)
	statusStart := max(0, len(lines)-3)
	if borderIdx >= 0 && borderIdx+1 < len(lines) {
		statusStart = borderIdx + 1
	}
	for i := statusStart; i < len(lines); i++ {
		if m := opencodeCtxPctRe.FindStringSubmatch(lines[i]); m != nil {
			if pct, err := strconv.Atoi(m[1]); err == nil && pct >= 0 && pct <= 100 {
				ctxPct = pct
				break
			}
		} else if m := opencodePctOnlyRe.FindStringSubmatch(lines[i]); m != nil {
			if pct, err := strconv.Atoi(m[1]); err == nil && pct >= 0 && pct <= 100 {
				ctxPct = pct
				break
			}
		}
	}

	if footerIdx < 0 || footerIdx >= len(lines) {
		return "", "", "", ctxPct, false
	}
	raw, isBar := opencodeBarLine(lines[footerIdx])
	if !isBar {
		return "", "", "", ctxPct, false
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", "", ctxPct, false
	}

	// 支持 " · " 与 " • " 分隔符
	sep := " · "
	if !strings.Contains(raw, sep) && strings.Contains(raw, " • ") {
		sep = " • "
	}
	parts := strings.Split(raw, sep)
	cleaned := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			cleaned = append(cleaned, t)
		}
	}
	if len(cleaned) == 0 {
		return "", "", "", ctxPct, false
	}

	// 第一段：模式（Build / Plan）
	first := strings.ToLower(cleaned[0])
	if first == "build" || first == "plan" {
		mode = first
		cleaned = cleaned[1:]
	}
	if len(cleaned) == 0 {
		return mode, "", "", ctxPct, mode != ""
	}

	// 最后一段：variant / effort（low / medium / high / xhigh / max …）
	if len(cleaned) >= 2 {
		last := strings.ToLower(cleaned[len(cleaned)-1])
		if opencodeEffortWords[last] {
			effort = last
			cleaned = cleaned[:len(cleaned)-1]
		}
	}
	model = strings.TrimSpace(strings.Join(cleaned, " · "))
	return mode, model, effort, ctxPct, mode != "" || model != ""
}

// opencodePaneState：从 TUI 窗格底部判断正在跑（esc to interrupt / spinner）还是明确空闲（ctrl+p commands / Ask anything）
func opencodePaneState(pane string) (busy, idle bool) {
	lines := paneLines(pane)
	if len(lines) == 0 {
		return false, false
	}
	// 只看输入框及底下几行，避免把对话正文里提到的 "esc to interrupt" 当成状态栏
	top, _, border := opencodeComposerBounds(lines)
	start := max(0, len(lines)-8)
	if top >= 0 {
		start = max(0, top-2)
	}
	for i := start; i < len(lines); i++ {
		low := strings.ToLower(lines[i])
		if strings.Contains(low, "esc to interrupt") ||
			strings.Contains(low, "esc again to interrupt") ||
			strings.Contains(low, "esc interrupt") ||
			strings.Contains(low, "esc to cancel") ||
			strings.Contains(low, "ctrl+c to interrupt") ||
			strings.Contains(low, "compacting…") ||
			strings.Contains(low, "compacting...") {
			return true, false
		}
		if border >= 0 && i > border && opencodeSpinnerRe.MatchString(lines[i]) {
			return true, false
		}
	}
	if top >= 0 {
		for i := max(top, border); i < len(lines); i++ {
			low := strings.ToLower(lines[i])
			if strings.Contains(low, "ctrl+p commands") || strings.Contains(low, "shift+tab") {
				return false, true
			}
		}
		for i := top; i < border; i++ {
			if body, ok := opencodeBarLine(lines[i]); ok {
				t := strings.TrimSpace(body)
				if strings.HasPrefix(t, "Ask anything") {
					return false, true
				}
			}
		}
	}
	return false, false
}

// opencodeSessionArg：从进程命令行里取 --session / -s 参数
func opencodeSessionArg(args []string) string {
	for i := 1; i < len(args); i++ {
		a := args[i]
		if v, ok := strings.CutPrefix(a, "--session="); ok {
			if sessionIDRe.MatchString(v) {
				return v
			}
		} else if v, ok := strings.CutPrefix(a, "-s="); ok {
			if sessionIDRe.MatchString(v) {
				return v
			}
		} else if (a == "--session" || a == "-s") && i+1 < len(args) {
			if v := args[i+1]; sessionIDRe.MatchString(v) {
				return v
			}
		}
	}
	return ""
}

// opencodeIsEmptyHome：窗格处于未打开任何对话的空首页（非 busy、无 token 计数含 <1K、输入框带 Ask anything、输入框上方存在 OpenCode 块状 Logo）。
// 兼容 OpenCode v2.5.1 在 120x40 首页垂直居中布局及顶部渲染的 tab strip（允许 Logo 上方至多 2 行标签栏），
// 严格排除纯 ▀/▄ 边框线伪装 Logo，并把加载中的 --session 视图（无首页 Logo）可靠排除在外。
func opencodeIsEmptyHome(pane string) bool {
	if pane == "" {
		return false
	}
	if opencodeBusyPane(pane) || opencodeTokenRe.MatchString(pane) || opencodeCtxPctRe.MatchString(pane) {
		return false
	}
	lines := paneLines(pane)
	top, _, _ := opencodeComposerBounds(lines)
	if top < 0 {
		return false
	}
	hasAsk := false
	for i := top; i < len(lines); i++ {
		if strings.Contains(lines[i], "Ask anything") {
			hasAsk = true
			break
		}
	}
	if !hasAsk {
		return false
	}
	// 正向识别输入框上方的 OpenCode 首页块状 Logo（必须含 █/▓/▒/░ 等非纯边框字符，绝不把 ╹▀▀▀▀/▄▄▄▄ 边框线当 Logo）；
	// 允许 Logo 之上存在至多 2 行 tab strip / 分隔线，但 Logo 之后直到输入框之间只能是 Logo、版本/提示行或空行。
	firstBanner := -1
	for i := 0; i < top; i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" || opencodeHeaderBorderOnly(t) {
			continue
		}
		if opencodeBannerRe.MatchString(t) {
			firstBanner = i
			break
		}
	}
	if firstBanner < 0 {
		return false
	}
	aboveBanner := 0
	for i := 0; i < firstBanner; i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" || opencodeHeaderBorderOnly(t) {
			continue
		}
		aboveBanner++
	}
	if aboveBanner > 2 {
		return false
	}
	for i := firstBanner; i < top; i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" || opencodeBannerRe.MatchString(t) || opencodeHeaderBorderOnly(t) || opencodeVersionFooterRe.MatchString(t) {
			continue
		}
		low := strings.ToLower(t)
		// OpenCode 2.5.1 首页在 Logo 与输入框之间可能渲染更新通知行
		if strings.HasPrefix(low, "tip") || strings.HasPrefix(low, "●") ||
			strings.Contains(low, "/update to install") ||
			strings.Contains(low, "/exit restart to use") ||
			strings.Contains(low, "remote server update available") {
			continue
		}
		return false
	}
	return true
}

// opencodeSessionOf：按优先级认出进程 pid 对应的 OpenCode 会话：
//  1. 窗格正停在空首页（如刚执行 /clear）→ 立即解绑并记录该进程已离开初始 --session，后续不再回弹旧 --session
//  2. 窗格顶部结构化标题栏精确匹配：优先确认 prev / --session，其次仅当具备明确标题栏结构且指向同目录另一条未占用会话时切换
//  3. 粘性保留 prev（或 prev 为空且未 /clear 时的 --session argID），绝不被同目录其它并发新建会话劫持
//  4. 仅当新开的未绑定对话（prev == "" && argID == ""）或已执行 /clear 清空后等待新建会话时，按起始/清空时间绑定同目录新建且未占用的会话
func (s *Server) opencodeSessionOf(pid int, cwd, pane, prev string, held map[string]bool) (opencodeSession, bool) {
	var argID string
	var started int64
	if pid > 0 {
		argID = opencodeSessionArg(procArgs(pid))
		started = procStartMs(pid)
	}
	return s.opencodeSessionOfWithProcKey(opencodeProcKey{pid: pid, started: started}, cwd, pane, prev, argID, started, time.Now().UnixMilli(), held)
}

func (s *Server) opencodeSessionOfWithProc(cwd, pane, prev, argID string, started int64, held map[string]bool) (opencodeSession, bool) {
	return s.opencodeSessionOfWithProcKey(opencodeProcKey{}, cwd, pane, prev, argID, started, time.Now().UnixMilli(), held)
}

func (s *Server) opencodeSessionOfWithProcKey(proc opencodeProcKey, cwd, pane, prev, argID string, started, now int64, held map[string]bool) (opencodeSession, bool) {
	// 1. 空首页（如 /clear 后尚未发消息）：立即解绑；仅当确实从已有绑定（prev != ""）或 --session（argID != ""）切回空首页时
	//    才标记 clearedAt，避免全新未绑定启动在首页切进已有保存标签页时被误过滤。
	if opencodeIsEmptyHome(pane) {
		if s != nil && (prev != "" || argID != "") {
			s.opencodeCleared.mark(proc, now)
		}
		return opencodeSession{}, false
	}

	clearedAt := int64(0)
	if s != nil {
		clearedAt = s.opencodeCleared.get(proc)
	}
	if clearedAt > 0 {
		// 该进程已执行 /clear 离开初始 --session，此后绝不再回弹到启动参数 argID
		argID = ""
	}

	free := func(sess opencodeSession) bool {
		return sess.id != "" && (held == nil || !held[sess.id])
	}

	// 同目录匹配（解开 macOS /var → /private/var 等符号链接）
	realCache := map[string]string{}
	resolvePath := func(p string) string {
		if p == "" {
			return ""
		}
		p = filepath.Clean(p)
		if r, ok := realCache[p]; ok {
			return r
		}
		r, err := filepath.EvalSymlinks(p)
		if err != nil || r == "" {
			r = p
		}
		r = filepath.Clean(r)
		realCache[p] = r
		return r
	}
	sameDir := func(a, b string) bool {
		if a == "" || b == "" {
			return false
		}
		if filepath.Clean(a) == filepath.Clean(b) {
			return true
		}
		return resolvePath(a) == resolvePath(b)
	}

	var prevSess opencodeSession
	var prevOK bool
	if prev != "" {
		if sess, ok := s.opencodeByID(prev); ok && free(sess) {
			prevSess, prevOK = sess, true
		}
	}

	var argSess opencodeSession
	var argOK bool
	if argID != "" && (prev == "" || prev == argID) {
		if sess, ok := s.opencodeByID(argID); ok && free(sess) {
			argSess, argOK = sess, true
		}
	}

	since := started
	if clearedAt > since {
		since = clearedAt
	}

	all := s.opencodeAll()
	var here []opencodeSession
	for _, sess := range all {
		if !free(sess) || !sameDir(sess.cwd, cwd) {
			continue
		}
		// 若该进程刚经 /clear 清空正在等待新会话（prev == ""），无论是标题栏匹配还是新建时间启发式，
		// 都只允许绑定清空时刻之后新建的会话，绝不回绑清空前的旧会话。
		if clearedAt > 0 && prev == "" {
			created := cmp.Or(sess.created, sess.mtime)
			if created < since-2000 {
				continue
			}
		}
		here = append(here, sess)
	}

	// 2. 严格窗格顶部结构化标题栏匹配（必须具备标题栏结构，绝不接受无装饰正文行）
	if headers := opencodeHeaderTitles(pane); len(headers) > 0 {
		matchesHeader := func(title string) bool {
			t := strings.TrimSpace(title)
			if len([]rune(t)) < 2 {
				return false
			}
			for _, h := range headers {
				if h == t {
					return true
				}
			}
			return false
		}
		if prevOK && matchesHeader(prevSess.title) {
			return prevSess, true
		}
		if argOK && matchesHeader(argSess.title) {
			return argSess, true
		}
		var titled opencodeSession
		bestLen := 0
		for _, sess := range here {
			if !matchesHeader(sess.title) {
				continue
			}
			n := len([]rune(strings.TrimSpace(sess.title)))
			if titled.id == "" || n > bestLen || (n == bestLen && (sess.mtime > titled.mtime || (sess.mtime == titled.mtime && sess.id < titled.id))) {
				titled = sess
				bestLen = n
			}
		}
		if titled.id != "" && titled.id != prev {
			return titled, true
		}
	}

	// 3. 粘性保持 prev 与未 /clear 时的 --session argID（绝不被同目录并发新建会话劫持）
	if prevOK {
		return prevSess, true
	}
	if prev == "" && argOK {
		return argSess, true
	}

	// 4. 仅当未绑定且不挂 --session（全新对话，或已 /clear 清空后等待新会话）时，
	//    绑定起始时刻（或 /clear 时刻）之后同目录新建且未占用的会话
	if prev == "" && argID == "" && since > 0 {
		var best opencodeSession
		for _, sess := range here {
			created := sess.created
			if created == 0 {
				created = sess.mtime
			}
			if created >= since-2000 && (best.id == "" || sess.mtime > best.mtime || (sess.mtime == best.mtime && sess.id < best.id)) {
				best = sess
			}
		}
		if best.id != "" {
			return best, true
		}
	}
	return opencodeSession{}, false
}

func opencodeHeaderBorderOnly(line string) bool {
	for _, r := range line {
		switch r {
		case ' ', '\t', '\r', '─', '━', '═', '▀', '▄', '╭', '╮', '╰', '╯', '┌', '┐', '└', '┘', '╹', '╻', '┃', '│':
			continue
		default:
			return false
		}
	}
	return true
}

func opencodeCleanHeaderLine(line string) string {
	s := ansiRe.ReplaceAllString(line, "")
	s = strings.TrimSpace(s)
	if s == "" || opencodeHeaderBorderOnly(s) {
		return ""
	}
	hasBorder := false
	// 剥离左右框线（┃ / │）
	for {
		trimmed := s
		if rest, ok := strings.CutPrefix(trimmed, "┃"); ok {
			hasBorder = true
			trimmed = strings.TrimSpace(rest)
		} else if rest, ok := strings.CutPrefix(trimmed, "│"); ok {
			hasBorder = true
			trimmed = strings.TrimSpace(rest)
		}
		if rest, ok := strings.CutSuffix(trimmed, "┃"); ok {
			hasBorder = true
			trimmed = strings.TrimSpace(rest)
		} else if rest, ok := strings.CutSuffix(trimmed, "│"); ok {
			hasBorder = true
			trimmed = strings.TrimSpace(rest)
		}
		if trimmed == s {
			break
		}
		s = trimmed
	}
	if s == "" || opencodeHeaderBorderOnly(s) {
		return ""
	}
	hasMeta := false
	// 循环剥离标题栏右侧附带的 token 统计、费用、ctrl+p / OpenCode 状态标签
	for {
		prev := s
		s = opencodeHdrTrailCtrlRe.ReplaceAllString(s, "")
		s = opencodeHdrTrailAppRe.ReplaceAllString(s, "")
		s = opencodeHdrTrailTokenRe.ReplaceAllString(s, "")
		s = opencodeHdrTrailTokWRe.ReplaceAllString(s, "")
		s = opencodeHdrTrailCostRe.ReplaceAllString(s, "")
		s = strings.TrimSpace(s)
		if s == prev {
			break
		}
		hasMeta = true
	}
	hasHash := opencodeHdrHashLeadRe.MatchString(s)
	// 必须具备可辨识的标题栏结构（# 前缀、框线+元数据、或框线+#），绝不把无装饰的正文第一行当成标题栏覆盖已绑定会话
	if !hasHash && !(hasBorder && hasMeta) {
		return ""
	}
	s = opencodeHdrHashLeadRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// opencodeHeaderTitles：提取窗格最顶部（输入框上方、正文分隔空行之前）1-2 行标题栏文本
func opencodeHeaderTitles(pane string) []string {
	if pane == "" {
		return nil
	}
	plain := ansiRe.ReplaceAllString(pane, "")
	lines := paneLines(plain)
	if len(lines) == 0 {
		return nil
	}
	limit := len(lines)
	if top, _, _ := opencodeComposerBounds(lines); top >= 0 {
		limit = top
	}
	var out []string
	blockLines := 0
	for i := 0; i < limit; i++ {
		if opencodeHeaderBorderOnly(lines[i]) {
			if blockLines > 0 {
				break
			}
			continue
		}
		blockLines++
		if cleaned := opencodeCleanHeaderLine(lines[i]); cleaned != "" {
			out = append(out, cleaned)
		}
		if blockLines >= 2 {
			break
		}
	}
	return out
}

// probeOpencode：扫 tmux 会话 t 里的 OpenCode 进程 pid
func (s *Server) probeOpencode(pid int, t *TmuxSession, prev agentState, claimed map[string]bool) agentProbe {
	p := agentProbe{Health: &AgentHealth{Level: "ok"}}
	p.scanInfo = scanInfo{Agent: agentOpencode, Pid: pid, Status: "idle"}
	h := p.Health

	var cwd string
	if pid > 0 {
		cwd, _ = procCwd(pid)
	}
	cwd = cmp.Or(cwd, prev.Cwd)

	var pane string
	var paneErr error
	if t != nil && t.Name != "" {
		pane, paneErr = s.capturePane(t.Name)
	} else {
		paneErr = fmt.Errorf("no tmux session")
	}

	paneBusy, paneIdle := false, false
	paneCtxPct := 0
	modelSure := false // 底栏的展示名确实对上了 p.Model，不是按模型名猜的
	var tuiDlg *TUIDialog
	if paneErr == nil {
		paneBusy, paneIdle = opencodePaneState(pane)
		_, tuiDlg = opencodeScreen(pane)
		if mode, model, effort, ctxPct, ok := opencodeFooter(pane); ok {
			resolved := model
			if slug, _, found := s.opencodeResolve(model); found && slug != "" {
				resolved = slug
			}
			modelSure = s.opencodeFooterNamesModel(model, resolved)
			p.Model, p.Effort, p.Mode = resolved, effort, mode
			p.SettingsAt = time.Now().Add(-3 * time.Second).UnixMilli()
			h.Model = strings.TrimSpace(cmp.Or(model, resolved) + " " + effort)
			paneCtxPct = ctxPct
		} else if ctxPct > 0 {
			paneCtxPct = ctxPct
		}
	}

	if pid > 0 && slices.Contains(procArgs(pid), "--auto") {
		p.Mode = "auto"
	}

	held := map[string]bool{}
	if s.status != nil && t != nil {
		for k, v := range s.status.opencodeHeld(t.Name) {
			if v {
				held[k] = true
			}
		}
	}
	for k, v := range claimed {
		if v {
			held[k] = true
		}
	}

	prevID := ""
	if normAgent(prev.Agent) == agentOpencode && prev.Pid == pid {
		prevID = prev.SessionID
	}

	if sess, ok := s.opencodeSessionOf(pid, cwd, pane, prevID, held); ok {
		if claimed != nil {
			claimed[sess.id] = true
		}
		p.SessionID = sess.id
		p.Cwd = cmp.Or(sess.cwd, cwd)
		p.Transcript = sess.path
		p.Title = sess.title
		if p.Title == "" {
			p.Title = opencodeFallbackTitle(sess)
		}

		ins := opencodeInspectSession(sess)
		p.turnAt = ins.turnAt

		// DB 里的模型名是权威的 provider/model ID；底栏只有明确对上某个模型时才优先（刚在终端里切了、还没发消息，DB 还是旧的）
		if ins.model != "" && !modelSure {
			p.Model = ins.model
			p.SettingsAt = max(p.SettingsAt, ins.turnAt)
		}
		if ins.variant != "" && p.Effort == "" {
			p.Effort = ins.variant
		}
		if p.Mode == "" && validOpencodeMode(ins.agent) {
			p.Mode = ins.agent
		}
		if h.Model == "" || strings.Contains(p.Model, "/") {
			h.Model = strings.TrimSpace(cmp.Or(p.Model, ins.model) + " " + cmp.Or(p.Effort, ins.variant))
		}

		// 上下文百分比：优先用 TUI 算出来的真实百分比，其次按最新一轮 token 推算
		if paneCtxPct > 0 {
			h.Context = paneCtxPct
		} else if ins.ctxTokens > 0 {
			if win := opencodeContextWindow(cmp.Or(p.Model, ins.model), ins.ctxTokens, ins.peakTokens); win > 0 {
				h.Context = max(int(math.Round(float64(ins.ctxTokens)*100/float64(win))), 1)
			}
		}

		kids := s.opencodeLiveChildren(sess.id)
		switch {
		case tuiDlg != nil:
			p.Status = "waiting"
			p.Detail = "在终端里等你" + cmp.Or(oneLine(tuiDlg.Question, 120), oneLine(tuiDlg.Title, 120), "确认")
		case paneBusy || (ins.running && !paneIdle):
			p.Status = "busy"
			switch {
			case ins.compacting:
				p.Activity, p.Doing = "compacting", "正在压缩上下文"
			case ins.activeTool != "":
				p.Activity, p.Doing = "tool:"+ins.activeTool, cmp.Or(ins.doing, "运行 "+ins.activeTool)
			default:
				p.Activity, p.Doing = "thinking", "思考中"
			}
		case len(kids) > 0:
			p.Status = "shell"
			if len(kids) > 1 {
				p.Doing = fmt.Sprintf("%d 个子代理在跑（%s 等）", len(kids), cmp.Or(kids[0].title, "子代理"))
			} else {
				p.Doing = cmp.Or(kids[0].title, "子代理") + "在跑"
			}
		case ins.lastErr != "" && !ins.aborted:
			p.Status = "error"
			p.Detail = oneLine(ins.lastErr, 180)
			p.fail = &codexFailure{msg: ins.lastErr, at: ins.lastErrAt, worked: ins.worked}
		default:
			p.Status = "idle"
			p.Detail = ins.lastReply
		}
	} else {
		p.Cwd = cwd
		if paneCtxPct > 0 {
			h.Context = paneCtxPct
		}
		switch {
		case tuiDlg != nil:
			p.Status = "waiting"
			p.Detail = "在终端里等你" + cmp.Or(oneLine(tuiDlg.Question, 120), oneLine(tuiDlg.Title, 120), "确认")
		case paneBusy:
			p.Status, p.Activity, p.Doing = "busy", "thinking", "思考中"
		}
	}

	if t != nil {
		p.finish(t)
	}
	return p
}

// rescanOpencode：对话页开着时单会话快速重扫（tmux_scan.go:rescan）
func (s *Server) rescanOpencode(name string, a agentState) {
	if agent, _ := procAgent(a.Pid); agent != agentOpencode {
		return
	}
	t := &TmuxSession{Name: name}
	p := s.probeOpencode(a.Pid, t, a, map[string]bool{})
	s.codexScanned(name, &p)
}

// ---- 自动续接错误分类 ----

var (
	opencodeCapacityRe = regexp.MustCompile(`(?i)no capacity|at capacity|high demand|high traffic|overloaded|temporarily (unavailable|overloaded)|congest|\b529\b`)
	opencodeHopelessRe = regexp.MustCompile(`(?i)\baborted\b|step interrupted|interrupted by user|quota|usage limit|rate limit|payment|credit|billing|content safety|safety filter|context length|token limit|invalid_api_key|unauthorized|unauthenticated|permission[_ ]denied|bad request|invalid_argument|\b(code|http|status) 4\d\d\b|\b40[1234]\b`)
	opencodeServerRe   = regexp.MustCompile(`(?i)provider\.internal|internal_server_error|\binternal error\b|server error|bad gateway|service unavailable|gateway timeout|\b(code|http|status) 5\d\d\b|\b50[0234]\b`)
	opencodeConnLostRe = regexp.MustCompile(`(?i)stream (error|disconnected|closed|ended|reading)|unexpected eof|\beof\b|network (issue|error)|connection (lost|dropped|reset|refused|closed)|econnreset|etimedout|socket hang up|fetch failed|timed? ?out|broken pipe|deadline exceeded`)
	opencodePlanLoad   = codexRetryPlan("模型满载", "模型满载")
	opencodePlanServer = codexRetryPlan("服务端出错", "服务端出错")
	opencodePlanLost   = codexRetryPlan("连接断了", "连接中断")
)

// opencodePlan：判断 OpenCode 出错停下是否属于瞬态错误、该用哪套自动续接策略
func opencodePlan(msg string) (retryPlan, bool) {
	switch {
	case opencodeCapacityRe.MatchString(msg):
		return opencodePlanLoad, true
	case opencodeHopelessRe.MatchString(msg):
		return retryPlan{}, false
	case opencodeServerRe.MatchString(msg):
		return opencodePlanServer, true
	case opencodeConnLostRe.MatchString(msg):
		return opencodePlanLost, true
	}
	return retryPlan{}, false
}
