package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// OpenCode 的网页对话：tmux 里跑交互式 opencode TUI，
//
//	看：跟读 opencode.db（或 v1 存储），经 opencodeReader 增量产出 Entry 推给页面
//	说：括号粘贴进输入框再回车
//	批：TUI 弹出的权限确认 / 提问对话框从窗格认出（parseOpencodeDialog），对话页显示卡片并支持超时自动同意
//	状态：扫描 opencode_scan.go 的 probeOpencode（DB 状态 + TUI 状态栏 + 弹窗）
//	切模式：Shift+Tab（BTab）在 build / plan 之间切换；auto（--auto）需在开对话时选
//	切模型 / effort：/models 过滤选择模型、Ctrl+T 切换思考档位（variant）

// ---- 权限 / 代理模式 ----

const (
	opencodeDefaultMode = "build"
	opencodeHorizKind   = "opencode-horiz"
)

var opencodeModes = []string{"build", "plan", "auto"}

func validOpencodeMode(mode string) bool { return slices.Contains(opencodeModes, mode) }

// ---- 窗格解析（按 OpenCode v2.5.1 实测 TUI 校准） ----

var (
	// 输入框下边框：  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀
	opencodeBorderRe = regexp.MustCompile(`^\s*╹▀{8,}\s*$`)
	// 水平权限按钮行（OpenCode v2.5.1 实测）：Allow once   Always allow   Reject
	opencodeHorizBtnRe = regexp.MustCompile(`(?i)\b(Allow once|Always allow|Allow always|Reject)\b`)
	// 编号选项：> 1. Allow once / ❯ 1. Yes / › 1. ... /   2. Reject
	opencodeNumOptRe = regexp.MustCompile(`^(\s*)([>❯›▸●]\s+)?(\d{1,2})\.\s+(\S.*)$`)
	// 无编号选项（带光标或常见权限动作）：> Allow once /   Allow always /   Reject
	opencodeCursorOptRe = regexp.MustCompile(`^(\s*)([>❯›▸●])\s+(\S.*)$`)
	// 对话框按键提示（含 enter 和 esc，或 ↑/↓ / ←/→ 导航）
	opencodeDlgHintRe = regexp.MustCompile(`(?i)(\benter\b.*\besc\b|\besc\b.*\benter\b|↑/↓|←/→|j/k.*select)`)
	// 盒装弹窗边框
	opencodeBoxTopRe = regexp.MustCompile(`^\s*[╭┌][─━]{6,}[╮┐]\s*$`)
	opencodeBoxBotRe = regexp.MustCompile(`^\s*[╰└][─━]{6,}[╯┘]\s*$`)
	opencodeBoxRowRe = regexp.MustCompile(`^\s*[│┃](.*)[│┃]\s*$`)
	// 首页最底行独立版本号（如 2.5.1 / v2.5.1 / opencode v2.5.1）
	opencodeVersionFooterRe = regexp.MustCompile(`^\s*(?:opencode\s+)?v?\d+\.\d+(?:\.\d+)?(?:-[A-Za-z0-9._-]+)?\s*$`)
)

// opencodeBarLine：识别输入框左侧竖线 ┃ 开头的行，返回竖线后的内容
func opencodeBarLine(line string) (string, bool) {
	trimmed := strings.TrimLeft(line, " ")
	if rest, ok := strings.CutPrefix(trimmed, "┃"); ok {
		return rest, true
	}
	return "", false
}

// opencodeComposerBounds：定位输入框的上界 top、底部模式/模型行 footerIdx（没有为 -1）、下边框 borderIdx（没有为 -1）
//
//	┃
//	┃  Ask anything… "..."
//	┃
//	┃  Build · Gemini 4 Neon Google AI Ultra plan · xhigh
//	╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀
//	~/workspace/zmcc:main                         27.2K (3%)  ctrl+p commands
//
// opencodeComposerTailOK：确认下边框 i 之后的底部行只包含输入框状态栏（i+1）与空白/版本号/提示底栏，
// 从而支持 OpenCode 2.5.1 在 120x40 首页垂直居中（边框位于第 ~25 行、底部第 39 行显示版本号 2.5.1）的布局，
// 同时避免把正文中间的历史框误认成输入框。
func opencodeComposerTailOK(lines []string, borderIdx int) bool {
	for j := borderIdx + 2; j < len(lines); j++ {
		t := strings.TrimSpace(lines[j])
		if t == "" || opencodeVersionFooterRe.MatchString(t) {
			continue
		}
		// OpenCode 2.5.1 首页底栏在配置了 MCP 或插件时同排展示 "⊙ 2 MCP  /mcps  …  2.5.1" / "⊙ 1 plugin failed  /plugins"（窄屏隐藏版本号）
		if strings.HasPrefix(t, "⊙") {
			continue
		}
		low := strings.ToLower(t)
		if strings.Contains(low, "ctrl+p") || strings.Contains(low, "shift+tab") ||
			strings.Contains(low, "esc to interrupt") || strings.Contains(low, "again to interrupt") ||
			strings.HasPrefix(low, "tip") || strings.HasPrefix(low, "●") {
			continue
		}
		return false
	}
	return true
}

func opencodeComposerBounds(lines []string) (top, footerIdx, borderIdx int) {
	n := len(lines)
	top, footerIdx, borderIdx = -1, -1, -1
	if n < 2 {
		return
	}
	// 从底向上定位最靠下且上方紧邻 ┃ 竖线、下方仅剩状态栏/空白/版本号的输入框下边框
	for i := n - 1; i >= 1; i-- {
		if !opencodeBorderRe.MatchString(lines[i]) {
			continue
		}
		if _, ok := opencodeBarLine(lines[i-1]); !ok {
			continue
		}
		if !opencodeComposerTailOK(lines, i) {
			continue
		}
		borderIdx = i
		break
	}
	if borderIdx <= 0 {
		return -1, -1, -1
	}
	// 从下边框往上扫描连续的 ┃ 行
	i := borderIdx - 1
	for ; i >= 0 && borderIdx-i <= 35; i-- {
		if _, ok := opencodeBarLine(lines[i]); !ok {
			break
		}
		top = i
	}
	if top < 0 {
		return -1, -1, -1
	}
	// 最后一个非空 ┃ 行若是底栏（Build · ... / Plan · ... 或带 · 分隔）记为 footerIdx
	for j := borderIdx - 1; j >= top; j-- {
		body, _ := opencodeBarLine(lines[j])
		t := strings.TrimSpace(body)
		if t == "" {
			continue
		}
		low := strings.ToLower(t)
		if strings.HasPrefix(low, "build ·") || strings.HasPrefix(low, "plan ·") ||
			strings.HasPrefix(low, "build •") || strings.HasPrefix(low, "plan •") ||
			low == "build" || low == "plan" ||
			(j == borderIdx-1 && (strings.Contains(t, " · ") || strings.Contains(t, " • "))) {
			footerIdx = j
		}
		break
	}
	return top, footerIdx, borderIdx
}

// opencodeComposer：输入框起始行号，没有是 -1
func opencodeComposer(lines []string) int {
	top, _, _ := opencodeComposerBounds(lines)
	return top
}

// opencodeScreen：输入框能不能打字 + 认没认出弹着的选择/权限对话框
func opencodeScreen(pane string) (ready bool, dlg *TUIDialog) {
	if d, ok := parseOpencodeDialog(pane); ok {
		return false, &d
	}
	if opencodeComposer(paneLines(pane)) >= 0 {
		return true, nil
	}
	return false, nil
}

func opencodeInputReady(pane string) bool {
	ready, _ := opencodeScreen(pane)
	return ready
}

// opencodePromptText：提取输入框里用户真正键入的文字，忽略占位符（Ask anything…）和底部的 Build · ... 行
func opencodePromptText(styled string) string {
	rawLines := strings.Split(styled, "\n")
	plainLines := make([]string, len(rawLines))
	for i, l := range rawLines {
		plainLines[i] = ansiRe.ReplaceAllString(l, "")
	}
	plain := paneLines(strings.Join(plainLines, "\n"))
	top, footerIdx, borderIdx := opencodeComposerBounds(plain)
	if top < 0 {
		return ""
	}
	end := borderIdx
	if footerIdx >= 0 && footerIdx < end {
		end = footerIdx
	}
	var parts []string
	for i := top; i < end && i < len(rawLines); i++ {
		raw := rawLines[i]
		idx := strings.Index(raw, "┃")
		if idx < 0 {
			continue
		}
		after := raw[idx+len("┃"):]
		// 去掉淡色（dim）与灰色（SGR 90）占位字
		cleaned := strings.TrimSpace(opencodeWithoutMuted(after))
		if cleaned == "" {
			continue
		}
		// 即使在无 ANSI 或 RGB 灰色的终端里，也明确过滤 OpenCode 默认占位符
		if strings.HasPrefix(cleaned, "Ask anything…") || strings.HasPrefix(cleaned, "Ask anything...") || cleaned == "Ask anything" {
			continue
		}
		parts = append(parts, cleaned)
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// opencodeWithoutMuted：去掉 SGR 2（淡色）与 SGR 90（灰色）文字及所有 ANSI 序列
func opencodeWithoutMuted(line string) string {
	var b strings.Builder
	muted, rev := false, false
	cursor := ""
	for line != "" {
		loc := ansiRe.FindStringIndex(line)
		text := line
		if loc != nil {
			text = line[:loc[0]]
		}
		if text != "" {
			switch {
			case muted:
				cursor = ""
			case rev:
				cursor += text
			default:
				b.WriteString(cursor + text)
				cursor = ""
			}
		}
		if loc == nil {
			break
		}
		if seq := line[loc[0]:loc[1]]; strings.HasSuffix(seq, "m") {
			ps := strings.Split(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b["), "m"), ";")
			for i := 0; i < len(ps); i++ {
				switch ps[i] {
				case "7":
					rev = true
				case "27":
					rev = false
				case "2", "90":
					muted = true
				case "", "0", "39":
					muted, rev = false, false
				case "22":
					muted = false
				case "38", "48", "58":
					if i+1 < len(ps) && ps[i+1] == "5" {
						i += 2
					} else if i+1 < len(ps) && ps[i+1] == "2" {
						i += 4
					}
				default:
					if len(ps[i]) == 2 && (ps[i][0] == '3' || ps[i][0] == '9') {
						muted = false
					}
				}
			}
		}
		line = line[loc[1]:]
	}
	return b.String() + cursor
}

// parseOpencodeDialog：识别 OpenCode TUI 弹出的权限确认 / 提问 / 选择框
//
// 支持三种形态（优先认 OpenCode v2.5.1 真实的水平权限弹窗）：
//  0. 水平权限确认（OpenCode v2.5.1 实测）：
//     ┃  △ Permission required
//     ┃  Run shell command: rm -rf tmp
//     ┃  Allow once   Always allow   Reject
//  1. 编号选项列表（可嵌在 ╭──╮ 边框内或底部区域，带 enter / esc 按键提示）：
//     > 1. Allow once
//  2. Allow always
//  3. Reject
//     enter confirm · esc cancel
//  2. 无编号的权限/确认选项列表（带光标标记 > / ❯ / › / ▸ / ● 与权限动作词或按键提示）：
//     Permission required
//     Run shell command: rm -rf tmp
//     > Allow once
//     Allow always
//     Reject
//     enter confirm · esc cancel
func parseOpencodeDialog(pane string) (TUIDialog, bool) {
	// 优先解析 OpenCode v2.5.1 真实水平 Permission required 弹窗（先于垂直解析器）
	if d, ok := parseOpencodeHorizDialog(pane); ok {
		return d, true
	}

	plain := ansiRe.ReplaceAllString(pane, "")
	lines := paneLines(plain)
	if len(lines) < 3 {
		return TUIDialog{}, false
	}

	// 若窗格里存在盒装弹窗（╭──╮ … ╰──╯），先抽出盒内文字单独解析
	if box, ok := opencodeExtractBox(lines); ok {
		if d, ok := parseOpencodeDialogLines(box, true); ok {
			return d, true
		}
	}
	return parseOpencodeDialogLines(lines, false)
}

func opencodeStripHorizBorder(line string) string {
	t := strings.TrimLeft(line, " ")
	if rest, ok := strings.CutPrefix(t, "┃"); ok {
		t = rest
	} else if rest, ok := strings.CutPrefix(t, "│"); ok {
		t = rest
	}
	t = strings.TrimRight(t, " ")
	t = strings.TrimSuffix(t, "┃")
	t = strings.TrimSuffix(t, "│")
	return t
}

func opencodeIsBtnDecorOnly(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		switch r {
		case '[', ']', '(', ')', '▸', '›', '❯', '>', '●', '·', '•', '|', '┃', '│', '-':
			continue
		default:
			return false
		}
	}
	return true
}

func opencodeCanonHorizLabel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "allow once":
		return "Allow once"
	case "always allow":
		return "Always allow"
	case "allow always":
		return "Allow always"
	case "reject":
		return "Reject"
	}
	return strings.TrimSpace(raw)
}

// opencodeHorizHighlightIdx：从带 ANSI 样式的一行里识别反白（SGR 7）或独立背景色高亮的按钮下标；认不出返回 -1
func opencodeHorizHighlightIdx(rawLine string, labels []string) int {
	if !strings.Contains(rawLine, "\x1b[") || len(labels) < 2 {
		return -1
	}
	type cellStyle struct {
		rev bool
		bg  string
	}
	var plainBuf strings.Builder
	var styles []cellStyle
	cur := cellStyle{}
	s := rawLine
	for s != "" {
		loc := ansiRe.FindStringIndex(s)
		text := s
		if loc != nil {
			text = s[:loc[0]]
		}
		for i := 0; i < len(text); i++ {
			plainBuf.WriteByte(text[i])
			styles = append(styles, cur)
		}
		if loc == nil {
			break
		}
		if seq := s[loc[0]:loc[1]]; strings.HasSuffix(seq, "m") {
			ps := strings.Split(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b["), "m"), ";")
			for i := 0; i < len(ps); i++ {
				switch ps[i] {
				case "", "0":
					cur = cellStyle{}
				case "7":
					cur.rev = true
				case "27":
					cur.rev = false
				case "49":
					cur.bg = ""
				case "48":
					if i+2 < len(ps) && ps[i+1] == "5" {
						cur.bg = "48;5;" + ps[i+2]
						i += 2
					} else if i+4 < len(ps) && ps[i+1] == "2" {
						cur.bg = "48;2;" + ps[i+2] + ";" + ps[i+3] + ";" + ps[i+4]
						i += 4
					}
				case "38", "58":
					if i+1 < len(ps) && ps[i+1] == "5" {
						i += 2
					} else if i+1 < len(ps) && ps[i+1] == "2" {
						i += 4
					}
				default:
					if n, err := strconv.Atoi(ps[i]); err == nil && ((n >= 40 && n <= 47) || (n >= 100 && n <= 107)) {
						cur.bg = ps[i]
					}
				}
			}
		}
		s = s[loc[1]:]
	}
	plain := plainBuf.String()
	lowPlain := strings.ToLower(plain)
	btnStyles := make([]cellStyle, len(labels))
	btnEnds := make([]int, len(labels))
	pos := 0
	for i, lbl := range labels {
		idx := strings.Index(lowPlain[pos:], strings.ToLower(lbl))
		if idx < 0 {
			return -1
		}
		off := pos + idx
		if off >= len(styles) {
			return -1
		}
		btnStyles[i] = styles[off]
		pos = off + len(lbl)
		btnEnds[i] = pos
	}
	// 统计各样式出现次数：若恰好一个按钮与其余所有按钮样式不同（或 2 按钮中仅 1 个与空隙/默认样式不同），它就是当前焦点
	if len(btnStyles) == 2 {
		if btnStyles[0] == btnStyles[1] {
			return -1
		}
		if btnStyles[0].rev != btnStyles[1].rev {
			if btnStyles[0].rev {
				return 0
			}
			return 1
		}
		if (btnStyles[0].bg != "") != (btnStyles[1].bg != "") {
			if btnStyles[0].bg != "" {
				return 0
			}
			return 1
		}
		if btnEnds[0] < len(styles) {
			gap := styles[btnEnds[0]]
			if btnStyles[0] != gap && btnStyles[1] == gap {
				return 0
			}
			if btnStyles[1] != gap && btnStyles[0] == gap {
				return 1
			}
		}
		return -1
	}
	counts := map[cellStyle]int{}
	for _, st := range btnStyles {
		counts[st]++
	}
	uniqueIdx := -1
	for i, st := range btnStyles {
		if counts[st] == 1 {
			if uniqueIdx >= 0 {
				return -1 // 超过一个按钮样式各异，无法唯一判定
			}
			uniqueIdx = i
		}
	}
	return uniqueIdx
}

// parseOpencodeHorizDialog：解析 OpenCode v2.5.1 真实的水平权限确认框（左边框 ┃/│ + △ Permission required + Allow once / Always allow / Reject 横排按钮）
func parseOpencodeHorizDialog(rawPane string) (TUIDialog, bool) {
	rawSplit := strings.Split(rawPane, "\n")
	plainLines := make([]string, len(rawSplit))
	for i, l := range rawSplit {
		plainLines[i] = strings.TrimRight(ansiRe.ReplaceAllString(l, ""), " \t\r")
	}
	for len(plainLines) > 0 && plainLines[len(plainLines)-1] == "" {
		plainLines = plainLines[:len(plainLines)-1]
	}
	if len(plainLines) < 2 {
		return TUIDialog{}, false
	}

	lookStart := max(0, len(plainLines)-35)
	btnIdx := -1
	var btnLabels []string
	var btnCursor = -1
	for i := len(plainLines) - 1; i >= lookStart; i-- {
		body := opencodeStripHorizBorder(plainLines[i])
		locs := opencodeHorizBtnRe.FindAllStringSubmatchIndex(body, -1)
		if len(locs) < 2 || len(locs) > 4 {
			continue
		}
		// 按钮之间的文本只能是空白或轻量装饰符，绝不能把正文句子里的 "Allow once or Reject" 误判成按钮行
		valid := true
		prevEnd := 0
		seen := map[string]bool{}
		hasAllowOnce, hasReject := false, false
		labels := make([]string, 0, len(locs))
		markerIdx := -1
		markerCount := 0
		for idx, loc := range locs {
			gap := body[prevEnd:loc[0]]
			if !opencodeIsBtnDecorOnly(gap) {
				valid = false
				break
			}
			if strings.ContainsAny(gap, "▸›❯>●") {
				markerIdx = idx
				markerCount++
			}
			lbl := opencodeCanonHorizLabel(body[loc[0]:loc[1]])
			key := strings.ToLower(lbl)
			if seen[key] {
				valid = false
				break
			}
			seen[key] = true
			if key == "allow once" {
				hasAllowOnce = true
			}
			if key == "reject" {
				hasReject = true
			}
			labels = append(labels, lbl)
			prevEnd = loc[1]
		}
		if !valid || !opencodeIsBtnDecorOnly(body[prevEnd:]) || !hasAllowOnce || !hasReject {
			continue
		}
		if markerCount != 1 {
			markerIdx = -1
		}
		// 若按钮行下方还存在正常输入框占位符 Ask anything，说明这是滚走的历史文本，不是当前弹窗
		stale := false
		for j := i + 1; j < len(plainLines); j++ {
			if strings.Contains(plainLines[j], "Ask anything") {
				stale = true
				break
			}
		}
		if stale {
			continue
		}
		btnIdx = i
		btnLabels = labels
		btnCursor = markerIdx
		break
	}
	if btnIdx < 0 {
		return TUIDialog{}, false
	}

	// 从按钮行往上找 Permission required 标题行（最多回溯 25 行，遇到前一块下边框则停止）
	hdrIdx := -1
	for i := btnIdx - 1; i >= 0 && btnIdx-i <= 25; i-- {
		if opencodeBorderRe.MatchString(plainLines[i]) {
			break
		}
		clean := strings.TrimSpace(opencodeStripHorizBorder(plainLines[i]))
		if strings.Contains(strings.ToLower(clean), "permission required") {
			hdrIdx = i
			break
		}
	}
	if hdrIdx < 0 {
		return TUIDialog{}, false
	}

	title := strings.TrimSpace(opencodeStripHorizBorder(plainLines[hdrIdx]))
	var bodyLines []string
	for i := hdrIdx + 1; i < btnIdx; i++ {
		bodyLines = append(bodyLines, opencodeStripHorizBorder(plainLines[i]))
	}
	bodyLines = trimIndent(bodyLines)
	for len(bodyLines) > 0 && strings.TrimSpace(bodyLines[0]) == "" {
		bodyLines = bodyLines[1:]
	}
	for len(bodyLines) > 0 && strings.TrimSpace(bodyLines[len(bodyLines)-1]) == "" {
		bodyLines = bodyLines[:len(bodyLines)-1]
	}

	cursor := -1
	if btnCursor >= 0 {
		cursor = btnCursor
	} else if btnIdx < len(rawSplit) {
		if hi := opencodeHorizHighlightIdx(rawSplit[btnIdx], btnLabels); hi >= 0 {
			cursor = hi
		}
	}

	d := TUIDialog{
		Kind:   opencodeHorizKind,
		Title:  title,
		Body:   strings.TrimSpace(strings.Join(bodyLines, "\n")),
		Cursor: cursor,
	}
	for i, lbl := range btnLabels {
		d.Options = append(d.Options, DialogOption{N: i + 1, Label: lbl})
		if strings.EqualFold(lbl, "Allow once") {
			d.Approve = i + 1
		}
	}
	if d.Approve == 0 {
		d.Approve = 1
	}
	for i := btnIdx + 1; i < len(plainLines) && i <= btnIdx+4; i++ {
		if opencodeBorderRe.MatchString(plainLines[i]) {
			continue
		}
		if h := strings.TrimSpace(opencodeStripHorizBorder(plainLines[i])); opencodeDlgHintRe.MatchString(h) {
			d.Hint = h
			break
		}
	}
	sum := sha1.New()
	fmt.Fprintf(sum, "opencode-horiz\x00%s\x00%s", d.Title, d.Body)
	for _, o := range d.Options {
		fmt.Fprintf(sum, "\x00%d.%s", o.N, o.Label)
	}
	d.ID = hex.EncodeToString(sum.Sum(nil))[:12]
	return d, true
}

// chooseOpencodeHoriz：在 OpenCode v2.5.1 水平权限确认框里用 Left/Right + Enter 选择第 n 项（调用方已持 sendMu）。
// 光标焦点未知（Cursor < 0）或移动后未能通过重抓确认落到目标按钮时一律 fail-closed，绝不盲按回车。
func (h *chatHub) chooseOpencodeHoriz(name string, d TUIDialog, n int) error {
	readHoriz := func() (TUIDialog, bool) {
		cur, ok := h.s.readDialog(name)
		if !ok {
			return TUIDialog{}, false
		}
		if cur.Kind == opencodeHorizKind {
			if styled, _, err := h.s.captureStyled(name); err == nil && styled != "" {
				if sd, sok := parseOpencodeHorizDialog(styled); sok {
					return sd, true
				}
				return TUIDialog{}, false
			}
		}
		return cur, true
	}
	d2, ok := readHoriz()
	if !ok {
		return errors.New("终端里的权限对话框已经不在了")
	}
	if d2.ID != d.ID || d2.Kind != opencodeHorizKind {
		return errors.New("终端里的权限对话框变了，看清楚新的再选")
	}
	idx := -1
	for i, o := range d2.Options {
		if o.N == n {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errors.New("没有这一项")
	}
	if d2.Cursor < 0 {
		return errors.New("无法确认 OpenCode 权限弹窗当前高亮按钮，请到终端里手动选择")
	}
	if steps := idx - d2.Cursor; steps != 0 {
		key := "Right"
		if steps < 0 {
			key, steps = "Left", -steps
		}
		if err := h.s.keys(name, slices.Repeat([]string{key}, steps)...); err != nil {
			return err
		}
		landed := false
		for i := 0; i < 12; i++ {
			time.Sleep(80 * time.Millisecond)
			d3, ok := readHoriz()
			if !ok {
				return errors.New("终端里的权限对话框已经不在了")
			}
			if d3.ID != d.ID || d3.Kind != opencodeHorizKind {
				return errors.New("终端里的权限对话框变了，看清楚新的再选")
			}
			if d3.Cursor == idx {
				landed = true
				break
			}
		}
		if !landed {
			return errors.New("无法确认 OpenCode 权限弹窗光标已移到目标按钮，已取消回车，请到终端里手动选择")
		}
	}
	if err := h.s.keys(name, "Enter"); err != nil {
		return err
	}
	for i := 0; i < 20; i++ {
		time.Sleep(100 * time.Millisecond)
		if d4, ok := h.s.readDialog(name); !ok || d4.ID != d.ID {
			h.changed(name)
			return nil
		}
	}
	return errors.New("回车按了，但终端里的权限对话框还在。到终端里看一眼")
}

func opencodeExtractBox(lines []string) ([]string, bool) {
	bot := -1
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-40; i-- {
		if opencodeBoxBotRe.MatchString(lines[i]) {
			bot = i
			break
		}
	}
	if bot < 2 {
		return nil, false
	}
	top := -1
	for i := bot - 1; i >= 0 && bot-i <= 40; i-- {
		if opencodeBoxTopRe.MatchString(lines[i]) {
			top = i
			break
		}
	}
	if top < 0 {
		return nil, false
	}
	var inner []string
	for i := top + 1; i < bot; i++ {
		if m := opencodeBoxRowRe.FindStringSubmatch(lines[i]); m != nil {
			inner = append(inner, strings.TrimRight(m[1], " "))
		} else {
			inner = append(inner, strings.TrimRight(lines[i], " "))
		}
	}
	return inner, len(inner) >= 2
}

func parseOpencodeDialogLines(lines []string, boxed bool) (TUIDialog, bool) {
	// 形态 1：带编号的选择列表
	if d, ok := parseOpencodeNumberedDialog(lines, boxed); ok {
		return d, true
	}
	// 形态 2：无编号的权限 / 确认选项列表（Allow once / Allow always / Reject / Yes / No）
	if d, ok := parseOpencodeActionDialog(lines, boxed); ok {
		return d, true
	}
	return TUIDialog{}, false
}

func parseOpencodeNumberedDialog(lines []string, boxed bool) (TUIDialog, bool) {
	type opt struct {
		n      int
		cursor bool
		label  string
	}
	at := func(i int) (opt, bool) {
		m := opencodeNumOptRe.FindStringSubmatch(lines[i])
		if m == nil {
			return opt{}, false
		}
		n, _ := strconv.Atoi(m[3])
		return opt{n: n, cursor: m[2] != "", label: strings.TrimSpace(m[4])}, true
	}

	lookBack := min(len(lines), 25)
	if boxed {
		lookBack = len(lines)
	}
	cur := -1
	for i := len(lines) - 1; i >= len(lines)-lookBack; i-- {
		if o, ok := at(i); ok && o.cursor {
			cur = i
			break
		}
	}
	if cur < 0 {
		return TUIDialog{}, false
	}
	c, _ := at(cur)
	first, want := cur, c.n-1
	for i := cur - 1; i >= 0 && want >= 1; i-- {
		if o, ok := at(i); ok && !o.cursor && o.n == want {
			first, want = i, want-1
		} else if strings.TrimSpace(lines[i]) == "" {
			break
		}
	}
	last, want := cur, c.n+1
	for i := cur + 1; i < len(lines); i++ {
		if o, ok := at(i); ok && !o.cursor && o.n == want {
			last, want = i, want+1
		} else if strings.TrimSpace(lines[i]) == "" || opencodeDlgHintRe.MatchString(lines[i]) {
			break
		}
	}

	d := TUIDialog{Cursor: -1}
	for i := first; i <= last; i++ {
		o, ok := at(i)
		if !ok {
			continue
		}
		if o.cursor {
			d.Cursor = len(d.Options)
		}
		d.Options = append(d.Options, DialogOption{N: o.n, Label: o.label})
	}
	if d.Cursor < 0 || len(d.Options) < 2 || d.Options[0].N != 1 {
		return TUIDialog{}, false
	}
	for k, o := range d.Options {
		if o.N != k+1 {
			return TUIDialog{}, false
		}
	}

	// 非盒装时要求底部附近有按键提示（enter + esc / ↑/↓），避免误把正文里的编号列表当对话框
	for i := last + 1; i < len(lines) && i <= last+4; i++ {
		if h := strings.TrimSpace(lines[i]); opencodeDlgHintRe.MatchString(h) {
			d.Hint = h
			break
		}
	}
	if !boxed && d.Hint == "" {
		return TUIDialog{}, false
	}
	return finishOpencodeDialog(d, lines, first, boxed), true
}

func parseOpencodeActionDialog(lines []string, boxed bool) (TUIDialog, bool) {
	// 找带有权限/确认动作词的选项组（必须有光标标记和按键提示或盒装）
	isPermOption := func(label string) bool {
		low := strings.ToLower(strings.TrimSpace(label))
		if low == "" || strings.HasSuffix(low, "?") || strings.HasSuffix(low, "？") {
			return false
		}
		for _, p := range []string{"allow once", "allow always", "allow", "always allow", "reject", "deny", "yes", "no", "approve", "cancel"} {
			if low == p || strings.HasPrefix(low, p+" ") || strings.HasPrefix(low, p+",") || strings.HasPrefix(low, p+"(") {
				return true
			}
		}
		return false
	}

	lookBack := min(len(lines), 20)
	if boxed {
		lookBack = len(lines)
	}
	cur := -1
	for i := len(lines) - 1; i >= len(lines)-lookBack; i-- {
		if m := opencodeCursorOptRe.FindStringSubmatch(lines[i]); m != nil && isPermOption(m[3]) {
			cur = i
			break
		}
	}
	if cur < 0 {
		return TUIDialog{}, false
	}

	// 向上下收集相邻的选项行
	first, last := cur, cur
	for i := cur - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" || !isPermOption(t) {
			break
		}
		first = i
	}
	for i := cur + 1; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" || opencodeDlgHintRe.MatchString(t) || !isPermOption(t) {
			break
		}
		last = i
	}
	if last-first+1 < 2 {
		return TUIDialog{}, false
	}

	d := TUIDialog{Cursor: cur - first}
	for i := first; i <= last; i++ {
		label := strings.TrimSpace(lines[i])
		if m := opencodeCursorOptRe.FindStringSubmatch(lines[i]); m != nil {
			label = strings.TrimSpace(m[3])
		}
		d.Options = append(d.Options, DialogOption{N: i - first + 1, Label: label})
	}
	for i := last + 1; i < len(lines) && i <= last+4; i++ {
		if h := strings.TrimSpace(lines[i]); opencodeDlgHintRe.MatchString(h) {
			d.Hint = h
			break
		}
	}
	if !boxed && d.Hint == "" {
		return TUIDialog{}, false
	}
	return finishOpencodeDialog(d, lines, first, boxed), true
}

// opencodeIsPermissionDialog：严格判定一个垂直弹窗是否确认为工具权限批准框，
// 绝不把普通 Yes/No 提问、计划审批（Approve plan / Plan approval）或泛化 Approve 标为自动同意。
func opencodeIsPermissionDialog(d TUIDialog, ctxText string) bool {
	if len(d.Options) < 2 {
		return false
	}
	firstLow := strings.ToLower(strings.TrimSpace(d.Options[0].Label))
	lowCtx := strings.ToLower(d.Title + "\n" + d.Question + "\n" + d.Body + "\n" + ctxText)

	// 1. d.Options[1:] 中必须存在明确的拒绝选项
	hasReject := false
	for _, o := range d.Options[1:] {
		low := strings.ToLower(strings.TrimSpace(o.Label))
		for _, r := range []string{"reject", "deny", "no", "cancel", "decline"} {
			if low == r || strings.HasPrefix(low, r+" ") || strings.HasPrefix(low, r+",") || strings.HasPrefix(low, r+"(") || strings.HasPrefix(low, r+":") {
				hasReject = true
				break
			}
		}
		if hasReject {
			break
		}
	}
	if !hasReject {
		return false
	}

	// 2. 严格排除计划审批（Approve plan / Plan approval）以及泛化 "approve ..." 前缀
	hasExplicitAllowFirst := strings.HasPrefix(firstLow, "allow once") ||
		strings.HasPrefix(firstLow, "always allow") ||
		strings.HasPrefix(firstLow, "allow always")
	hasExplicitAllowOpt := hasExplicitAllowFirst
	if !hasExplicitAllowOpt {
		for _, o := range d.Options {
			low := strings.ToLower(strings.TrimSpace(o.Label))
			if strings.Contains(low, "allow once") || strings.Contains(low, "always allow") || strings.Contains(low, "allow always") {
				hasExplicitAllowOpt = true
				break
			}
		}
	}
	hasHardToolPerm := strings.Contains(lowCtx, "permission required") ||
		strings.Contains(lowCtx, "allow tool") ||
		strings.Contains(lowCtx, "tool approval")

	if strings.Contains(firstLow, "approve plan") {
		return false
	}
	if (strings.Contains(lowCtx, "approve plan") || strings.Contains(lowCtx, "plan approval")) && !hasExplicitAllowOpt && !hasHardToolPerm {
		return false
	}

	firstAllowOrYes := hasExplicitAllowFirst ||
		firstLow == "allow" || strings.HasPrefix(firstLow, "allow ") || strings.HasPrefix(firstLow, "allow,") || strings.HasPrefix(firstLow, "allow(") ||
		firstLow == "yes" || strings.HasPrefix(firstLow, "yes ") || strings.HasPrefix(firstLow, "yes,") || strings.HasPrefix(firstLow, "yes(")
	if !firstAllowOrYes {
		return false
	}

	// 3. 必须具备正向工具权限证据（绝不用裸 "bash" 子串误命中 .bashrc 等普通提问）
	if hasExplicitAllowFirst || hasExplicitAllowOpt || hasHardToolPerm {
		return true
	}
	for _, kw := range []string{"run command", "execute command", "run bash", "bash command", "bash tool", "bash:", "shell command", "write file", "edit file", "apply patch"} {
		if strings.Contains(lowCtx, kw) {
			return true
		}
	}
	return false
}

func finishOpencodeDialog(d TUIDialog, lines []string, first int, boxed bool) TUIDialog {
	q := first - 1
	for q >= 0 && strings.TrimSpace(lines[q]) == "" {
		q--
	}
	if q >= 0 && !opencodeBorderRe.MatchString(lines[q]) {
		d.Question = strings.TrimSpace(lines[q])
		q--
	}
	limit := min(dialogBodyMax, 25)
	if boxed {
		limit = q + 1
	}
	var body []string
	for i := q; i >= 0 && q-i < limit; i-- {
		if opencodeBorderRe.MatchString(lines[i]) {
			break
		}
		if _, isBar := opencodeBarLine(lines[i]); !boxed && isBar {
			break
		}
		body = append([]string{lines[i]}, body...)
	}
	body = trimIndent(body)
	for len(body) > 0 && strings.TrimSpace(body[0]) == "" {
		body = body[1:]
	}
	for len(body) > 0 && strings.TrimSpace(body[len(body)-1]) == "" {
		body = body[:len(body)-1]
	}
	if len(body) > 0 {
		d.Title = strings.TrimSpace(body[0])
		body = body[1:]
		for len(body) > 0 && strings.TrimSpace(body[0]) == "" {
			body = body[1:]
		}
	}
	d.Body = strings.TrimSpace(strings.Join(body, "\n"))

	ctxText := d.Title + "\n" + d.Question + "\n" + d.Body
	if opencodeIsPermissionDialog(d, ctxText) {
		d.Approve = d.Options[0].N
	}
	sum := sha1.New()
	fmt.Fprintf(sum, "opencode\x00%s\x00%s\x00%s", d.Title, d.Question, d.Body)
	for _, o := range d.Options {
		fmt.Fprintf(sum, "\x00%d.%s", o.N, o.Label)
	}
	d.ID = hex.EncodeToString(sum.Sum(nil))[:12]
	return d
}

// ---- 增量跟读房间 ----

// syncOpencodeLocked：增量跟读 sessionID 在 opencode.db（或 v1 存储）里的新消息与工具更新
func (rm *room) syncOpencodeLocked(s *Server, sessionID string, running bool) (added []Entry, reset bool, turns []int64) {
	if sessionID != rm.opencode.sessionID {
		rm.path = ""
		if sessionID != "" {
			if sess, ok := s.opencodeByID(sessionID); ok {
				rm.path = sess.path
			} else {
				rm.path = s.opencodeDBPath()
			}
		}
		rm.offset, rm.entries, rm.base, rm.usage, rm.peak, rm.actual, rm.actualT = 0, nil, 0, nil, 0, "", ""
		rm.opencode = opencodeReader{sessionID: sessionID}
		rm.opencodeStamp, rm.turnOpen, rm.opencodeTurnAt = "", false, 0
		reset = true
	}
	if sessionID == "" {
		return nil, reset, nil
	}
	defer func() {
		if running && rm.opencodeTurnAt == 0 {
			rm.opencodeTurnAt = time.Now().UnixMilli()
		}
		if !running && rm.turnOpen && rm.opencodeTurnAt > 0 {
			turns = append(turns, time.Now().UnixMilli()-rm.opencodeTurnAt)
		}
		if !running {
			rm.opencodeTurnAt = 0
		}
		rm.turnOpen = running
	}()

	path := rm.path
	if sess, ok := s.opencodeByID(sessionID); ok && sess.path != "" {
		path = sess.path
	}
	if path == "" {
		path = s.opencodeDBPath()
	}
	info := SessionInfo{ID: sessionID, Agent: agentOpencode, path: path}
	stamp := s.opencodeSessionKey(info)
	if stamp == "" {
		if st := agyStamp(path); st != "" {
			stamp = st + "\x00" + sessionID
		}
	}
	if stamp == "" || stamp == rm.opencodeStamp {
		return nil, reset, nil
	}

	msgs, err := opencodeLoadMessages(path, sessionID)
	if err != nil {
		return nil, reset, nil // 正好锁着，不提交 opencodeStamp，下一拍再读
	}
	if rm.opencode.diverged(msgs) {
		// 检测到 /undo 截断、消息顺序变更或已完成消息/part 被改写：整屋重建并通知前端 reset
		rm.offset, rm.entries, rm.base, rm.usage, rm.peak, rm.actual, rm.actualT = 0, nil, 0, nil, 0, "", ""
		rm.opencode = opencodeReader{sessionID: sessionID}
		reset = true
	}
	rm.opencodeStamp = stamp
	rm.path = path
	rm.offset = int64(len(msgs))
	rm.opencode.uTexts = nil
	es := rm.opencode.feed(msgs)
	rm.usage = rm.opencode.usage
	rm.peak = max(rm.peak, rm.opencode.peak)
	if rm.opencode.model != "" {
		rm.actual = rm.opencode.model
		rm.actualT = rm.opencode.lastModelTS
	}
	for _, ut := range rm.opencode.uTexts {
		rm.outboxDoneTextLocked(ut)
	}
	first := len(rm.entries)
	rm.entries = append(rm.entries, es...)
	added = rm.entries[first:]
	if n := len(rm.entries) - sessionLimit; n > 0 {
		rm.entries = append([]Entry(nil), rm.entries[n:]...)
		rm.base += n
		if len(added) > len(rm.entries) {
			added = rm.entries
		}
	}
	return added, reset, nil
}

// lookAtOpencodePane：检查 OpenCode 窗格的输入框状态和弹窗，有变化则广播 dialog
func (h *chatHub) lookAtOpencodePane(rm *room) {
	pane, err := h.s.capturePane(rm.name)
	if err != nil {
		return
	}
	ready, dlg := opencodeScreen(pane)
	h.trackDialog(rm.name, dlg)
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.dialog = !ready
	if j := mustString(dlg); j != rm.lastDialog {
		rm.lastDialog, rm.tui = j, dlg
		rm.broadcastLocked(map[string]any{"type": "dialog", "dialog": dlg, "now": time.Now().UnixMilli()})
	}
}

// ---- 模型目录与 model.json ----

type opencodeCatalogCache struct {
	mu          sync.Mutex
	models      []string // provider/model 列表（来自 `opencode models`）
	fetched     time.Time
	nextRetryAt time.Time
	fetching    bool
	stamp       string
	raw         json.RawMessage
}

type opencodeModelRef struct {
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
}

func (r opencodeModelRef) slug() string {
	return opencodeJoinModel(r.ProviderID, r.ModelID)
}

type opencodeModelState struct {
	Recent   []opencodeModelRef `json:"recent"`
	Favorite []opencodeModelRef `json:"favorite"`
	Variant  map[string]string  `json:"variant"`
}

var opencodeEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}

var opencodeCommands = []map[string]string{
	{"name": "clear", "description": "在这个终端里另开一个新会话"},
	{"name": "compact", "description": "压缩当前会话上下文"},
	{"name": "models", "description": "打开模型选择列表（在终端里显示）"},
	{"name": "agents", "description": "查看或切换代理模式（Build / Plan）"},
	{"name": "diff", "description": "查看当前会话改动（在终端里显示）"},
	{"name": "btw", "description": "不打断主线地快速问一个旁枝问题"},
	{"name": "undo", "description": "撤销上一轮修改"},
	{"name": "redo", "description": "重做已撤销的修改"},
}

const (
	opencodeModelsTTL           = 6 * time.Hour
	opencodeModelsRetryCooldown = 10 * time.Minute
)

func (s *Server) opencodeModelsFile() string {
	return filepath.Join(stateDir(), "opencode-models.txt")
}

// opencodeStateDir：OpenCode 的状态目录（存放 model.json）：$XDG_STATE_HOME/opencode 或 ~/.local/state/opencode。
// 测试里若只改了 cfg.OpencodeDir 而未设 XDG_STATE_HOME，不碰宿主机真实的 ~/.local/state/opencode
func (s *Server) opencodeStateDir() string {
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(filepath.Clean(xdg), "opencode")
	}
	home, _ := os.UserHomeDir()
	defData := opencodeDefaultDir(home)
	if s != nil && s.cfg != nil && s.cfg.OpencodeDir != "" && filepath.Clean(s.cfg.OpencodeDir) != filepath.Clean(defData) {
		return filepath.Join(s.cfg.OpencodeDir, ".state")
	}
	return filepath.Join(home, ".local", "state", "opencode")
}

func (s *Server) opencodeModelStateFile() string {
	return filepath.Join(s.opencodeStateDir(), "model.json")
}

func (s *Server) readOpencodeModelState() opencodeModelState {
	var st opencodeModelState
	if data, err := os.ReadFile(s.opencodeModelStateFile()); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	if st.Variant == nil {
		st.Variant = map[string]string{}
	}
	return st
}

// parseOpencodeModels：解析 `opencode models` 输出的每行 provider/model 列表
func parseOpencodeModels(out string) []string {
	seen := map[string]bool{}
	var list []string
	for _, line := range strings.Split(out, "\n") {
		slug := strings.TrimSpace(line)
		if slug == "" || !strings.Contains(slug, "/") || !modelRe.MatchString(slug) || seen[slug] {
			continue
		}
		seen[slug] = true
		list = append(list, slug)
	}
	return list
}

func opencodeModelDisplay(slug string) string {
	if prov, mod, ok := strings.Cut(slug, "/"); ok {
		return prov + " / " + mod
	}
	return slug
}

func opencodeVariantFor(st opencodeModelState, slug string) string {
	v := strings.ToLower(strings.TrimSpace(st.Variant[slug]))
	if v != "" && effortRe.MatchString(v) {
		return v
	}
	return ""
}

func (s *Server) opencodeCatalogLocked() *opencodeCatalogCache {
	c := &s.opencodeCat
	if c.models == nil {
		if data, err := os.ReadFile(s.opencodeModelsFile()); err == nil {
			if parsed := parseOpencodeModels(string(data)); len(parsed) > 0 {
				c.models = parsed
				if fi, err := os.Stat(s.opencodeModelsFile()); err == nil {
					c.fetched = fi.ModTime()
				}
			}
		}
	}
	if !c.fetching && (c.models == nil || time.Since(c.fetched) > opencodeModelsTTL) && time.Now().After(c.nextRetryAt) {
		c.fetching = true
		go s.fetchOpencodeModels()
	}

	stamp := fmt.Sprintf("%d:%d", c.fetched.UnixNano(), len(c.models))
	if fi, err := os.Stat(s.opencodeModelStateFile()); err == nil {
		stamp += fmt.Sprintf(";%d.%d", fi.ModTime().UnixNano(), fi.Size())
	}
	if stamp == c.stamp && c.raw != nil {
		return c
	}
	c.stamp = stamp

	st := s.readOpencodeModelState()
	seen := map[string]bool{}
	var ordered []string
	add := func(slug string) {
		if slug == "" || !modelRe.MatchString(slug) || seen[slug] {
			return
		}
		seen[slug] = true
		ordered = append(ordered, slug)
	}

	defSlug := ""
	if len(st.Recent) > 0 {
		defSlug = st.Recent[0].slug()
	}
	for _, fav := range st.Favorite {
		add(fav.slug())
	}
	for _, rec := range st.Recent {
		add(rec.slug())
	}
	for _, slug := range c.models {
		add(slug)
	}
	if defSlug == "" && len(ordered) > 0 {
		defSlug = ordered[0]
	}

	item := func(value, slug, desc string) map[string]any {
		return map[string]any{
			"value":                 value,
			"displayName":           opencodeModelDisplay(slug),
			"description":           desc,
			"resolvedModel":         slug,
			"supportedEffortLevels": append([]string{}, opencodeEffortLevels...),
			"defaultEffort":         opencodeVariantFor(st, slug),
		}
	}
	models := []map[string]any{}
	if defSlug != "" {
		models = append(models, item("default", defSlug, "OpenCode 默认模型（model.json）"))
	} else {
		models = append(models, map[string]any{
			"value":                 "default",
			"displayName":           "默认模型",
			"description":           "使用 OpenCode 当前默认模型",
			"resolvedModel":         "",
			"supportedEffortLevels": append([]string{}, opencodeEffortLevels...),
			"defaultEffort":         "",
		})
	}
	for _, slug := range ordered {
		models = append(models, item(slug, slug, ""))
	}
	c.raw, _ = json.Marshal(map[string]any{"models": models, "commands": opencodeCommands})
	return c
}

func (s *Server) fetchOpencodeModels() {
	succeeded := false
	defer func() {
		s.opencodeCat.mu.Lock()
		s.opencodeCat.fetching = false
		if s.opencodeCat.models == nil {
			s.opencodeCat.models = []string{}
		}
		if !succeeded {
			s.opencodeCat.nextRetryAt = time.Now().Add(opencodeModelsRetryCooldown)
		}
		s.opencodeCat.mu.Unlock()
	}()
	if s.agentEnvErr(agentOpencode) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.agentBin(agentOpencode), "models")
	if s.cfg != nil && s.cfg.Root != "" {
		cmd.Dir = s.cfg.Root
	}
	cmd.Env = s.agentChildEnv(agentOpencode)
	out, err := cmd.Output()
	models := parseOpencodeModels(string(out))
	if err != nil || len(models) == 0 {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.opencodeModelsFile()), 0o700)
	_ = os.WriteFile(s.opencodeModelsFile(), []byte(strings.Join(models, "\n")+"\n"), 0o600)
	s.opencodeCat.mu.Lock()
	s.opencodeCat.models = models
	s.opencodeCat.fetched = time.Now()
	s.opencodeCat.nextRetryAt = time.Time{}
	succeeded = true
	s.opencodeCat.mu.Unlock()
}

func (s *Server) opencodeCatalog() json.RawMessage {
	s.opencodeCat.mu.Lock()
	defer s.opencodeCat.mu.Unlock()
	return s.opencodeCatalogLocked().raw
}

func (s *Server) opencodeCatalogWait(wait time.Duration) json.RawMessage {
	deadline := time.Now().Add(wait)
	for {
		s.opencodeCat.mu.Lock()
		c := s.opencodeCatalogLocked()
		raw, ready := c.raw, c.models != nil || !c.fetching
		s.opencodeCat.mu.Unlock()
		if ready || time.Now().After(deadline) {
			return raw
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// opencodeNormTokens：把模型名或底栏展示名规整成小写字母数字词串，便于将
// "Gemini 4 Neon Google AI Ultra plan" 匹配到 "google-ai-plan/gemini-4-neon"
func opencodeNormTokens(s string) string {
	var b strings.Builder
	prevSpace := true
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevSpace = false
		} else if !prevSpace {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

// opencodeAuthoritativeDefault：只从 model.json 的 recent[0] 读取权威默认 provider/model 与默认 effort，
// 绝不回退到 favorites 或完整目录首项（它们不代表 OpenCode 实际默认模型）。
func (s *Server) opencodeAuthoritativeDefault() (slug, defEffort string, ok bool) {
	if s == nil {
		return "", "", false
	}
	st := s.readOpencodeModelState()
	if len(st.Recent) == 0 {
		return "", "", false
	}
	def := st.Recent[0].slug()
	if def == "" || !strings.Contains(def, "/") || !modelRe.MatchString(def) {
		return "", "", false
	}
	return def, opencodeVariantFor(st, def), true
}

func (s *Server) opencodeAllKnownModels() []string {
	if s == nil {
		return nil
	}
	s.opencodeCat.mu.Lock()
	c := s.opencodeCatalogLocked()
	cached := append([]string(nil), c.models...)
	s.opencodeCat.mu.Unlock()

	st := s.readOpencodeModelState()
	seen := map[string]bool{}
	var all []string
	add := func(x string) {
		if x != "" && !seen[x] {
			seen[x] = true
			all = append(all, x)
		}
	}
	for _, r := range st.Recent {
		add(r.slug())
	}
	for _, f := range st.Favorite {
		add(f.slug())
	}
	for _, m := range cached {
		add(m)
	}
	return all
}

// opencodeResolve：把模型名（default / 空 / provider/model / modelID / TUI 展示名）解析成权威 provider/model 和默认 effort
func (s *Server) opencodeResolve(model string) (slug string, defEffort string, ok bool) {
	all := s.opencodeAllKnownModels()
	st := s.readOpencodeModelState()

	q := strings.TrimSpace(model)
	if q == "" || q == "default" {
		if len(st.Recent) > 0 {
			def := st.Recent[0].slug()
			if def != "" {
				return def, opencodeVariantFor(st, def), true
			}
		}
		if len(all) > 0 {
			return all[0], opencodeVariantFor(st, all[0]), true
		}
		return "", "", false
	}

	// 1. 显式 provider/model（含 "/"）：目录已加载时严格以权威目录（cached）校验，绝不让 recent/favorite 里残留的废弃模型绕过目录；
	//    仅当目录尚未拉取（无 cached models）时回查历史偏好或透传合法格式。
	if strings.Contains(q, "/") {
		s.opencodeCat.mu.Lock()
		cached := append([]string(nil), s.opencodeCat.models...)
		s.opencodeCat.mu.Unlock()
		if len(cached) > 0 {
			for _, cand := range cached {
				if strings.EqualFold(cand, q) {
					return cand, opencodeVariantFor(st, cand), true
				}
			}
			return "", "", false
		}
		for _, cand := range all {
			if strings.EqualFold(cand, q) {
				return cand, opencodeVariantFor(st, cand), true
			}
		}
		if modelRe.MatchString(q) {
			return q, opencodeVariantFor(st, q), true
		}
		return "", "", false
	}
	// 2. 精确匹配 modelID（不含 provider 前缀）
	for _, cand := range all {
		if _, mid, has := strings.Cut(cand, "/"); has && strings.EqualFold(mid, q) {
			return cand, opencodeVariantFor(st, cand), true
		}
	}
	// 3. 展示名匹配（如 "Gemini 4 Neon Google AI Ultra plan" → "google-ai-plan/gemini-4-neon"）
	if m := opencodeMatchDisplay(q, all); m.slug != "" {
		return m.slug, opencodeVariantFor(st, m.slug), true
	}
	return "", "", false
}

// opencodeDisplayMatch：展示名对到的 provider/model
type opencodeDisplayMatch struct {
	slug      string
	provider  bool // 展示名里点名了这个 provider；没点名时 slug 只是按模型名猜的
	ambiguous bool // 还有别的候选同样吻合
	exact     bool // 除模型名和 provider 外没有多出变体词或数字（多出来的可能是目录里没有的另一个模型）
}

// opencodeMatchDisplay：把底栏展示名（"模型名 提供方名"）对到 all 里的 provider/model。
// 展示名是提供方自己起的，词序可以和 modelID 不同（cch/deepseek-flash-v4.1 显示成 "DeepSeek V4.1 Flash CCH"），
// 所以按词比对、不看先后；先比 provider 吻合程度，再比词序和模型名长度，免得错配到别家名字更像的模型。
func opencodeMatchDisplay(display string, all []string) opencodeDisplayMatch {
	var best opencodeDisplayMatch
	normQ := opencodeNormTokens(display)
	if normQ == "" {
		return best
	}
	var bestRank [3]int
	for _, cand := range all {
		prov, mid, ok := strings.Cut(cand, "/")
		if !ok || mid == "" {
			prov, mid = "", cand
		}
		names := []string{mid}
		if _, tail, ok := strings.Cut(mid, "/"); ok { // openrouter/anthropic/claude-… 的展示名不带中间那段
			names = append(names, tail)
		}
		for _, name := range names {
			normM := opencodeNormTokens(name)
			rest, ok := opencodeTokensMinus(normQ, normM)
			if !ok {
				continue
			}
			inOrder := 0
			if opencodeTokensContain(normQ, normM) {
				inOrder = 1
			}
			// 在去掉模型名之后的词里找 provider：deepseek/… 不能因为模型名里有 DeepSeek 就算点了名
			provScore := opencodeProviderMatchScore(rest, prov)
			rank := [3]int{provScore, len(normM), inOrder}
			switch c := slices.Compare(rank[:], bestRank[:]); {
			case c > 0:
				bestRank = rank
				best = opencodeDisplayMatch{slug: cand, provider: provScore > 0, exact: !opencodeHasVariantToken(rest, prov)}
			case c == 0 && best.slug != cand:
				best.ambiguous = true
			}
		}
	}
	return best
}

// opencodeFooterNamesModel：底栏文字是否明确指向 slug（写了完整 provider/model，或展示名点了 provider 的名且没有别的候选）
func (s *Server) opencodeFooterNamesModel(footModel, slug string) bool {
	if strings.Contains(footModel, "/") {
		return strings.EqualFold(strings.TrimSpace(footModel), slug)
	}
	m := opencodeMatchDisplay(footModel, s.opencodeAllKnownModels())
	return m.provider && !m.ambiguous && m.slug == slug
}

// opencodeTokensMinus：从 normText 里去掉 normSub 的每个词（不看先后，重复的词按次数算）；有词不在里面时 ok 为 false
func opencodeTokensMinus(normText, normSub string) (rest string, ok bool) {
	words := strings.Fields(normText)
	sub := strings.Fields(normSub)
	if len(sub) == 0 {
		return normText, false
	}
	for _, w := range sub {
		i := slices.Index(words, w)
		if i < 0 {
			return normText, false
		}
		words = slices.Delete(words, i, i+1)
	}
	return strings.Join(words, " "), true
}

// opencodeHasVariantToken：去掉模型名剩下的词里，除 provider 名外还有没有 mini / pro 这类变体词或纯数字
func opencodeHasVariantToken(rest, prov string) bool {
	provWords := strings.Fields(opencodeNormTokens(prov))
	for _, w := range strings.Fields(rest) {
		if slices.Contains(provWords, w) {
			continue
		}
		if opencodeModelVariantSuffixes[w] || strings.Trim(w, "0123456789") == "" {
			return true
		}
	}
	return false
}

// seedOpencodeModelPref：启动前按用户选定的 model / effort 串行、原子更新 model.json，保留全部原有字段；
// 模型无法解析、缺少权威默认模型或文件损坏/根节点为非对象时一律报错，绝不静默跳过或覆盖。
func (s *Server) seedOpencodeModelPref(model, effort string) error {
	model = strings.TrimSpace(model)
	effort = strings.ToLower(strings.TrimSpace(effort))
	if (model == "" || model == "default") && effort == "" {
		return nil
	}
	if effort != "" && !effortRe.MatchString(effort) {
		return fmt.Errorf("不合法的 opencode 思考档位 %q", effort)
	}
	s.opencodePrefMu.Lock()
	defer s.opencodePrefMu.Unlock()

	slug := ""
	if model != "" && model != "default" {
		if resolved, _, ok := s.opencodeResolve(model); ok {
			slug = resolved
		} else {
			return fmt.Errorf("无法解析 opencode 模型 %q（目录中不存在或需为有效的 provider/model）", model)
		}
	} else {
		resolved, _, ok := s.opencodeAuthoritativeDefault()
		if !ok {
			return fmt.Errorf("无法确定 opencode 权威默认模型（model.json 的 recent 为空），无法预设思考档位 %q", effort)
		}
		slug = resolved
	}
	prov, mid, ok := strings.Cut(slug, "/")
	if !ok || prov == "" || mid == "" {
		return fmt.Errorf("opencode 模型 %q 缺少合法的 provider/model 拆分，无法写入 model.json", slug)
	}

	path := s.opencodeModelStateFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	rawMap := map[string]json.RawMessage{}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("读取 %s 失败: %w", path, err)
		}
	} else if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 {
		if err := json.Unmarshal(trimmed, &rawMap); err != nil || rawMap == nil {
			if err == nil {
				err = errors.New("根节点不是 JSON 对象")
			}
			return fmt.Errorf("解析 %s 失败，拒绝覆盖: %w", path, err)
		}
	}

	// 更新 recent：把选中的模型挪到首位（去重，保留其余）
	if model != "" && model != "default" {
		var recent []opencodeModelRef
		if raw, exists := rawMap["recent"]; exists {
			trimmed := bytes.TrimSpace(raw)
			if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
				if err := json.Unmarshal(trimmed, &recent); err != nil {
					return fmt.Errorf("%s 的 recent 字段格式错误，拒绝覆盖: %w", path, err)
				}
			}
		}
		next := []opencodeModelRef{{ProviderID: prov, ModelID: mid}}
		for _, r := range recent {
			if !strings.EqualFold(r.slug(), slug) {
				next = append(next, r)
			}
		}
		b, err := json.Marshal(next)
		if err != nil {
			return err
		}
		rawMap["recent"] = b
	}
	// 更新 variant[slug]（missing 或 null 初始化为空对象；非对象报错拒绝覆盖）
	if effort != "" && effortRe.MatchString(effort) {
		variants := map[string]any{}
		if raw, exists := rawMap["variant"]; exists {
			trimmed := bytes.TrimSpace(raw)
			if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
				if err := json.Unmarshal(trimmed, &variants); err != nil || variants == nil {
					return fmt.Errorf("%s 的 variant 字段不是 JSON 对象，拒绝覆盖", path)
				}
			}
		}
		variants[slug] = effort
		b, err := json.Marshal(variants)
		if err != nil {
			return err
		}
		rawMap["variant"] = b
	}
	out, err := json.Marshal(rawMap)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "model.json.*.tmp")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(out); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	committed = true
	return nil
}

// ---- 启动与交互控制 ----

// opencodeChatCommand：纯函数，组装在 tmux 中运行 OpenCode TUI 的命令（不做磁盘写入，model.json 由调用方先通过 seedOpencodeModelPref 预写）
func (s *Server) opencodeChatCommand(resume string, o ChatStart) string {
	parts := []string{"env", "-u", "TMUX", "-u", "TMUX_PANE"}
	parts = append(parts, s.agentEnvArgs(agentOpencode)...)
	parts = append(parts, shq(s.agentBin(agentOpencode)))
	if o.PermissionMode == "auto" {
		parts = append(parts, "--auto")
	}
	if resume != "" {
		parts = append(parts, "--session", shq(resume))
	}
	return strings.Join(parts, " ")
}

// waitOpencodeReady：等待 OpenCode TUI 画出可输入的输入框
func (s *Server) waitOpencodeReady(name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pane, err := s.capturePane(name)
		if err != nil {
			return errors.New("opencode 没起来（tmux 会话已经退出），到终端里看看")
		}
		if opencodeInputReady(pane) {
			time.Sleep(250 * time.Millisecond)
			if again, err := s.capturePane(name); err == nil && opencodeInputReady(again) {
				return nil
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("opencode 半天没出输入框，到终端里看看")
}

// setOpencodeMode：按 Shift+Tab（BTab）在 build / plan 之间切换，auto 启动后不可关闭、也需在开对话时选
func (h *chatHub) setOpencodeMode(name, mode string) error {
	if !validOpencodeMode(mode) {
		return fmt.Errorf("不认识的权限模式 %q", mode)
	}
	if h.s != nil && h.s.status != nil {
		if a, ok := h.s.status.chat(name); ok && a.Mode == "auto" {
			if mode == "auto" {
				return nil
			}
			return errors.New("OpenCode 启动时启用了 --auto，无法在运行中关闭；请新建对话选择 build 或 plan")
		}
	}
	if mode == "auto" {
		return errors.New("切不到 auto：OpenCode 的自动批准模式需在开对话时选")
	}
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	for i := 0; i < 5; i++ {
		pane, err := h.s.capturePane(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		if !opencodeInputReady(pane) {
			return errDialog
		}
		cur, _, _, _, ok := opencodeFooter(pane)
		if !ok {
			return errors.New("认不出状态栏上的模式，到终端里按 Shift+Tab 切")
		}
		if cur == mode {
			h.s.status.update(name, false, func(a *agentState) { a.Mode, a.ModelAt = mode, time.Now().UnixMilli() })
			return nil
		}
		if i == 4 {
			break
		}
		if err := h.s.keys(name, "BTab"); err != nil {
			return err
		}
		time.Sleep(350 * time.Millisecond)
	}
	return fmt.Errorf("Shift+Tab 切了几次也没切到 %s 模式，到终端里看看", mode)
}

func (h *chatHub) opencodeBackOut(name string) {
	for i := 0; i < 4; i++ {
		pane, err := h.s.capturePane(name)
		if err != nil || opencodeInputReady(pane) {
			return
		}
		_ = h.s.keys(name, "Escape")
		time.Sleep(250 * time.Millisecond)
	}
}

func opencodePickerNoResults(pane string) bool {
	low := strings.ToLower(pane)
	return strings.Contains(low, "no results") || strings.Contains(low, "no matching") || strings.Contains(low, "no models found")
}

func opencodeTokensContain(normHaystack, normNeedle string) bool {
	if normHaystack == "" || normNeedle == "" {
		return false
	}
	return strings.Contains(" "+normHaystack+" ", " "+normNeedle+" ")
}

func opencodeFootMentionsProvider(normFoot, prov string) bool {
	normP := opencodeNormTokens(prov)
	if normFoot == "" || normP == "" {
		return false
	}
	if opencodeTokensContain(normFoot, normP) {
		return true
	}
	words := strings.Fields(normP)
	if len(words) < 2 {
		return false
	}
	hasSig := false
	for _, w := range words {
		if !opencodeTokensContain(normFoot, w) {
			return false
		}
		if len(w) >= 3 {
			hasSig = true
		}
	}
	return hasSig
}

func opencodeStripTokenSubseq(normText, normSub string) string {
	if normText == "" || normSub == "" {
		return normText
	}
	padded := " " + normText + " "
	target := " " + normSub + " "
	if idx := strings.Index(padded, target); idx >= 0 {
		joined := padded[:idx] + " " + padded[idx+len(target):]
		return strings.Join(strings.Fields(joined), " ")
	}
	return normText
}

func opencodeLineHasANSIHighlight(rawLine string) bool {
	if !strings.Contains(rawLine, "\x1b[") {
		return false
	}
	s := rawLine
	for s != "" {
		loc := ansiRe.FindStringIndex(s)
		if loc == nil {
			break
		}
		seq := s[loc[0]:loc[1]]
		if strings.HasSuffix(seq, "m") {
			ps := strings.Split(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b["), "m"), ";")
			for i := 0; i < len(ps); i++ {
				switch ps[i] {
				case "7":
					return true
				case "48":
					return true
				case "38", "58":
					if i+1 < len(ps) && ps[i+1] == "5" {
						i += 2
					} else if i+1 < len(ps) && ps[i+1] == "2" {
						i += 4
					}
				default:
					if n, err := strconv.Atoi(ps[i]); err == nil && ((n >= 40 && n <= 47) || (n >= 100 && n <= 107)) {
						return true
					}
				}
			}
		}
		s = s[loc[1]:]
	}
	return false
}

func opencodePickerRowMatchesTarget(rowText, groupText, targetSlug string) bool {
	prov, mid, hasProv := strings.Cut(targetSlug, "/")
	if !hasProv {
		normRow := opencodeNormTokens(rowText)
		normM := opencodeNormTokens(targetSlug)
		return opencodeTokensContain(normRow, normM)
	}
	// 若行本身带 provider/model，绝不允许跨 provider 误配
	if rowProv, rowMod, hasSlash := strings.Cut(strings.TrimSpace(rowText), "/"); hasSlash {
		rowProv = strings.TrimSpace(rowProv)
		if rowProv != "" && !strings.ContainsAny(rowProv, " \t") {
			if !strings.EqualFold(rowProv, prov) {
				return false
			}
			normRM := opencodeNormTokens(rowMod)
			normTM := opencodeNormTokens(mid)
			return opencodeTokensContain(normRM, normTM)
		}
	}
	normRow := opencodeNormTokens(rowText)
	normM := opencodeNormTokens(mid)
	rowHasModel := opencodeTokensContain(normRow, normM)
	if !rowHasModel && strings.Contains(mid, "/") {
		if _, tail, ok := strings.Cut(mid, "/"); ok {
			rowHasModel = opencodeTokensContain(normRow, opencodeNormTokens(tail))
		}
	}
	if !rowHasModel {
		return false
	}
	normCombined := opencodeNormTokens(groupText + " " + rowText)
	return opencodeFootMentionsProvider(normCombined, prov)
}

func opencodePickerMatchesTarget(pane, targetSlug string) bool {
	targetSlug = strings.TrimSpace(targetSlug)
	if targetSlug == "" || pane == "" {
		return false
	}
	rawLines := strings.Split(pane, "\n")
	plainLines := make([]string, len(rawLines))
	for i, l := range rawLines {
		plainLines[i] = strings.TrimRight(ansiRe.ReplaceAllString(l, ""), " \t\r")
	}

	// 若弹窗嵌在 ╭──╮…╰──╯ 边框内，只提取框内行，隔离背景对话文本与旧底栏
	startRow, endRow := 0, len(plainLines)
	if bot := -1; len(plainLines) >= 3 {
		for i := len(plainLines) - 1; i >= 0 && i >= len(plainLines)-45; i-- {
			if opencodeBoxBotRe.MatchString(plainLines[i]) {
				bot = i
				break
			}
		}
		if bot >= 2 {
			for i := bot - 1; i >= 0 && bot-i <= 45; i-- {
				if opencodeBoxTopRe.MatchString(plainLines[i]) {
					startRow, endRow = i+1, bot
					break
				}
			}
		}
	}

	type pickerLine struct {
		plain       string
		clean       string
		textCol     int
		cursor      bool
		highlighted bool
	}
	stripRowDecor := func(s string) (clean string, textCol int, cursor bool) {
		if m := opencodeBoxRowRe.FindStringSubmatch(s); m != nil {
			s = m[1]
		} else {
			s = opencodeStripHorizBorder(s)
		}
		trimmedLeft := strings.TrimLeft(s, " \t")
		textCol = len(s) - len(trimmedLeft)
		body := strings.TrimSpace(trimmedLeft)
		for _, g := range []string{">", "❯", "›", "▸", "●"} {
			if rest, ok := strings.CutPrefix(body, g); ok && (rest == "" || strings.HasPrefix(rest, " ")) {
				cursor = true
				restTrimmed := strings.TrimLeft(rest, " \t")
				textCol += len(g) + (len(rest) - len(restTrimmed))
				body = strings.TrimSpace(restTrimmed)
				break
			}
		}
		return body, textCol, cursor
	}

	var modal []pickerLine
	for i := startRow; i < endRow; i++ {
		raw := rawLines[i]
		pl := plainLines[i]
		if m := opencodeBoxRowRe.FindStringSubmatch(raw); m != nil {
			raw = m[1]
		}
		clean, textCol, cursor := stripRowDecor(pl)
		modal = append(modal, pickerLine{
			plain:       pl,
			clean:       clean,
			textCol:     textCol,
			cursor:      cursor,
			highlighted: opencodeLineHasANSIHighlight(raw),
		})
	}
	if len(modal) == 0 {
		return false
	}

	// 定位并排除顶部搜索输入行：绝不允许搜索框里自己粘贴的 targetSlug 自欺欺人地通过校验
	altTarget := strings.ReplaceAll(targetSlug, "/", " ")
	normTarget := opencodeNormTokens(targetSlug)
	searchIdx := -1
	nonEmptySeen := 0
	for i, ml := range modal {
		if ml.clean == "" || opencodeHeaderBorderOnly(ml.plain) {
			continue
		}
		low := strings.ToLower(ml.clean)
		if low == "select model" || low == "models" || strings.HasPrefix(low, "select model ") {
			continue
		}
		nonEmptySeen++
		if strings.Contains(low, "search") || strings.Contains(low, "filter") || strings.Contains(ml.clean, "🔍") {
			searchIdx = i
			break
		}
		if nonEmptySeen <= 3 {
			normClean := opencodeNormTokens(ml.clean)
			if strings.EqualFold(ml.clean, targetSlug) || strings.EqualFold(ml.clean, altTarget) ||
				(normTarget != "" && normClean == normTarget) {
				searchIdx = i
				break
			}
		}
	}
	// 未找到显式搜索行时，若前面已跳过标题且仍无搜索行，则从 0 开始（但如果有查询回显，上面已命中 searchIdx）
	rowStart := searchIdx + 1

	isHintLine := func(s string) bool {
		low := strings.ToLower(s)
		return opencodeDlgHintRe.MatchString(s) ||
			strings.Contains(low, "ctrl+p") ||
			strings.HasPrefix(low, "esc ") ||
			strings.HasPrefix(low, "enter ") ||
			strings.Contains(low, "navigate") ||
			strings.Contains(low, "no results") ||
			strings.Contains(low, "no matching") ||
			strings.Contains(low, "no models found")
	}

	type candidateRow struct {
		text        string
		group       string
		textCol     int
		cursor      bool
		highlighted bool
	}
	var rows []candidateRow
	for i := rowStart; i < len(modal); i++ {
		ml := modal[i]
		if ml.clean == "" || opencodeHeaderBorderOnly(ml.plain) || isHintLine(ml.clean) {
			continue
		}
		rows = append(rows, candidateRow{
			text:        ml.clean,
			textCol:     ml.textCol,
			cursor:      ml.cursor,
			highlighted: ml.highlighted,
		})
	}
	if len(rows) == 0 {
		return false
	}

	// 判断是否只有唯一/少数 ANSI 高亮行（避免整个弹窗统一背景色把所有行都标成 highlighted）
	hiCount := 0
	for _, r := range rows {
		if r.highlighted {
			hiCount++
		}
	}
	if hiCount == len(rows) {
		for i := range rows {
			rows[i].highlighted = false
		}
	}

	// 关联分组标题（如 "OpenRouter" 后面跟着缩进或带光标的模型行）
	prov, mid, hasProv := strings.Cut(targetSlug, "/")
	normM := opencodeNormTokens(cmp.Or(mid, targetSlug))
	normMTail := ""
	if hasProv && strings.Contains(mid, "/") {
		if _, tail, ok := strings.Cut(mid, "/"); ok {
			normMTail = opencodeNormTokens(tail)
		}
	}
	isGroupHeader := func(r candidateRow, idx int) bool {
		if r.cursor || r.highlighted || strings.Contains(r.text, "/") {
			return false
		}
		nt := opencodeNormTokens(r.text)
		if opencodeTokensContain(nt, normM) || (normMTail != "" && opencodeTokensContain(nt, normMTail)) {
			return false
		}
		if idx+1 < len(rows) {
			next := rows[idx+1]
			if next.textCol > r.textCol || next.cursor || next.highlighted {
				return true
			}
			if hasProv && opencodeFootMentionsProvider(nt, prov) {
				nextNorm := opencodeNormTokens(next.text)
				if opencodeTokensContain(nextNorm, normM) || (normMTail != "" && opencodeTokensContain(nextNorm, normMTail)) {
					return true
				}
			}
		}
		return false
	}

	currentGroup := ""
	var selectedRows []candidateRow
	var firstResult *candidateRow
	for i := range rows {
		r := rows[i]
		if isGroupHeader(r, i) {
			currentGroup = r.text
			continue
		}
		r.group = currentGroup
		if r.cursor || r.highlighted {
			selectedRows = append(selectedRows, r)
		}
		if firstResult == nil {
			cp := r
			firstResult = &cp
		}
	}

	// 优先校验当前被光标/高亮选中的结果行（按 Enter 会直接选它）
	if len(selectedRows) > 0 {
		for _, r := range selectedRows {
			if opencodePickerRowMatchesTarget(r.text, r.group, targetSlug) {
				return true
			}
		}
		return false
	}
	// 无显式光标/ANSI 高亮时，只核验排在第一位的候选结果行（Enter 默认选中首项）
	if firstResult != nil {
		return opencodePickerRowMatchesTarget(firstResult.text, firstResult.group, targetSlug)
	}
	return false
}

var opencodeModelVariantSuffixes = map[string]bool{
	"mini": true, "nano": true, "micro": true, "lite": true, "light": true,
	"flash": true, "pro": true, "ultra": true, "max": true, "plus": true,
	"turbo": true, "codex": true, "fast": true, "thinking": true, "preview": true,
	"exp": true, "haiku": true, "sonnet": true, "opus": true, "instant": true, "reasoning": true,
}

func opencodeProviderMatchScore(normRest, prov string) int {
	if !opencodeFootMentionsProvider(normRest, prov) {
		return 0
	}
	normP := opencodeNormTokens(prov)
	return len(strings.Fields(normP))*100 + len(normP)
}

// opencodeModelVariantMismatch 检测底栏展示名是否实际指向一个更长的变体模型（例如底栏是 "GPT-5 Mini" 而目标是 "openai/gpt-5"）
func opencodeModelVariantMismatch(normF, matchedModSub, targetProv string, all []string) bool {
	// 1. 已知模型列表里存在比 matchedModSub 更长且同样命中 normF 的变体模型（如 gpt-5-mini 命中 "gpt 5 mini"）
	for _, cand := range all {
		_, cm, ok := strings.Cut(cand, "/")
		if !ok || cm == "" {
			cm = cand
		}
		checkCand := func(raw string) bool {
			nc := opencodeNormTokens(raw)
			return len(nc) > len(matchedModSub) && opencodeTokensContain(normF, nc) && opencodeTokensContain(nc, matchedModSub)
		}
		if checkCand(cm) {
			return true
		}
		if strings.Contains(cm, "/") {
			if _, tail, ok := strings.Cut(cm, "/"); ok && checkCand(tail) {
				return true
			}
		}
	}
	// 2. 紧跟在 matchedModSub 后面的下一个词若是典型模型变体后缀（且不是目标 provider 的首词），视为不同模型
	padded := " " + normF + " "
	needle := " " + matchedModSub + " "
	if idx := strings.Index(padded, needle); idx >= 0 {
		rest := strings.TrimSpace(padded[idx+len(needle):])
		if fields := strings.Fields(rest); len(fields) > 0 {
			nextTok := fields[0]
			provFirst := ""
			if pf := strings.Fields(opencodeNormTokens(targetProv)); len(pf) > 0 {
				provFirst = pf[0]
			}
			if nextTok != provFirst {
				if opencodeModelVariantSuffixes[nextTok] {
					return true
				}
				allDigits := true
				for _, r := range nextTok {
					if r < '0' || r > '9' {
						allDigits = false
						break
					}
				}
				if allDigits {
					return true
				}
			}
		}
	}
	return false
}

func (s *Server) opencodeFooterMatchDetail(footModel, targetSlug string, allowAmbiguousDisplay bool) bool {
	footModel = strings.TrimSpace(footModel)
	targetSlug = strings.TrimSpace(targetSlug)
	if footModel == "" || targetSlug == "" {
		return false
	}
	if strings.EqualFold(footModel, targetSlug) {
		return true
	}

	targetProv, targetMod, hasTargetProv := strings.Cut(targetSlug, "/")
	if !hasTargetProv {
		targetMod = targetSlug
	}

	// 1. 底栏显式含 "/"（provider/model）：绝不放过矛盾的 provider，也绝不用子串把 gpt-5-mini 误判为 gpt-5
	if footProv, footMod, hasFootSlash := strings.Cut(footModel, "/"); hasFootSlash {
		footProv = strings.TrimSpace(footProv)
		footMod = strings.TrimSpace(footMod)
		if hasTargetProv && !strings.EqualFold(footProv, targetProv) {
			return false
		}
		if strings.EqualFold(footMod, targetMod) {
			return true
		}
		normFM, normTM := opencodeNormTokens(footMod), opencodeNormTokens(targetMod)
		return normFM != "" && normTM != "" && normFM == normTM
	}

	normF := opencodeNormTokens(footModel)
	normM := opencodeNormTokens(targetMod)
	if normF == "" || normM == "" {
		return false
	}

	all := s.opencodeAllKnownModels()
	// 底栏点名了 provider 且只对得上目标这一个模型：直接认，不要求展示名词序和 modelID 一致
	if m := opencodeMatchDisplay(footModel, all); m.provider && m.exact && !m.ambiguous && strings.EqualFold(m.slug, targetSlug) {
		return true
	}

	matchedModSub := ""
	if opencodeTokensContain(normF, normM) {
		matchedModSub = normM
	} else if strings.Contains(targetMod, "/") {
		if _, tail, ok := strings.Cut(targetMod, "/"); ok {
			if normTail := opencodeNormTokens(tail); normTail != "" && opencodeTokensContain(normF, normTail) {
				matchedModSub = normTail
			}
		}
	}
	if matchedModSub == "" {
		return false
	}

	if opencodeModelVariantMismatch(normF, matchedModSub, targetProv, all) {
		return false
	}
	if !hasTargetProv {
		return true
	}

	targetProvLow := strings.ToLower(targetProv)
	sameModProvs := map[string]bool{targetProvLow: true}
	otherProvs := map[string]string{}
	for _, cand := range all {
		cp, cm, ok := strings.Cut(cand, "/")
		if !ok || cp == "" || cm == "" {
			continue
		}
		cpLow := strings.ToLower(cp)
		if cpLow != targetProvLow {
			otherProvs[cpLow] = cp
		}
		normCM := opencodeNormTokens(cm)
		sameMod := strings.EqualFold(cm, targetMod) || (normCM != "" && normCM == normM)
		if !sameMod && strings.Contains(cm, "/") {
			if _, tail, ok := strings.Cut(cm, "/"); ok {
				if nt := opencodeNormTokens(tail); nt != "" && nt == normM {
					sameMod = true
				}
			}
		}
		if !sameMod && strings.Contains(targetMod, "/") {
			if _, tail, ok := strings.Cut(targetMod, "/"); ok {
				if nt := opencodeNormTokens(tail); nt != "" && nt == normCM {
					sameMod = true
				}
			}
		}
		if sameMod {
			sameModProvs[cpLow] = true
		}
	}

	// 2. 在剥离模型名后的剩余词里按匹配粒度打分比较目标 provider 与所有其它 provider：
	//    重叠名称（如 google vs google-ai-plan）由更具体/词数更多的 provider 胜出，防止短前缀误放过矛盾 provider。
	normFWithoutMod := opencodeStripTokenSubseq(normF, matchedModSub)
	targetScore := opencodeProviderMatchScore(normFWithoutMod, targetProv)
	bestOtherScore := 0
	for _, otherProv := range otherProvs {
		if sc := opencodeProviderMatchScore(normFWithoutMod, otherProv); sc > bestOtherScore {
			bestOtherScore = sc
		}
	}
	if bestOtherScore > targetScore {
		return false
	}
	mentionsTargetProv := targetScore > 0 && targetScore > bestOtherScore

	// 3. 多个 provider 暴露同名模型时，仅靠无 provider 特征词（或与其它 provider 打平）的展示名无法消歧
	if len(sameModProvs) > 1 {
		if mentionsTargetProv {
			return true
		}
		return allowAmbiguousDisplay
	}
	return true
}

func (s *Server) opencodeFooterMatchesSlug(footModel, targetSlug string) bool {
	return s.opencodeFooterMatchDetail(footModel, targetSlug, false)
}

// opencodeFooterMatchesRequest：启动就绪后核验底栏显示的模型与思考档位是否满足本次请求的 reqModel / reqEffort
func (s *Server) opencodeFooterMatchesRequest(pane, reqModel, reqEffort string) bool {
	_, footModel, footEffort, _, ok := opencodeFooter(pane)
	if !ok {
		return false
	}
	reqModel = strings.TrimSpace(reqModel)
	reqEffort = strings.TrimSpace(reqEffort)
	if reqModel != "" && reqModel != "default" {
		targetSlug := reqModel
		if r, _, found := s.opencodeResolve(reqModel); found {
			targetSlug = r
		}
		if !s.opencodeFooterMatchesSlug(footModel, targetSlug) {
			return false
		}
	}
	if reqEffort != "" && !strings.EqualFold(strings.TrimSpace(footEffort), reqEffort) {
		return false
	}
	return true
}

func opencodeAgainHint(pane string) bool {
	lines := paneLines(pane)
	if len(lines) == 0 {
		return false
	}
	top, _, _ := opencodeComposerBounds(lines)
	start := max(0, len(lines)-8)
	if top >= 0 {
		start = max(0, top-2)
	}
	for i := start; i < len(lines); i++ {
		low := strings.ToLower(lines[i])
		if strings.Contains(low, "again to interrupt") || strings.Contains(low, "esc again") {
			return true
		}
	}
	return false
}

func opencodeBusyPane(pane string) bool {
	busy, _ := opencodePaneState(pane)
	return busy || opencodeAgainHint(pane)
}

// opencodeIdlePane：只有明确观察到底栏空闲特征且无 busy/again 提示时才判为空闲；
// 状态未知（!busy && !idle）绝不视为空闲，防止中断流程过早放行。
func opencodeIdlePane(pane string) bool {
	busy, idle := opencodePaneState(pane)
	return !busy && idle && !opencodeAgainHint(pane)
}

// opencodeNarrowIdleCheck：窄屏（如手机终端）的空闲会话会隐藏 "ctrl+p commands" 且无 "Ask anything" 占位符；
// 仅当输入框与 Build/Plan 底栏同时明确可见、无 busy/again/弹窗且 DB（以及初始检查时的 status）确认为空闲时才返回 true。
// 无法识别输入框的 indeterminate 窗格一律返回 false。
func (s *Server) opencodeNarrowIdleCheck(name, pane string, requireStatusIdle bool) bool {
	if _, dlg := opencodeScreen(pane); dlg != nil {
		return false
	}
	if opencodeBusyPane(pane) {
		return false
	}
	lines := paneLines(pane)
	top, footerIdx, borderIdx := opencodeComposerBounds(lines)
	if top < 0 || footerIdx < 0 || borderIdx <= footerIdx {
		return false
	}
	var sid string
	if s.status != nil {
		if a, ok := s.status.get(name); ok {
			if requireStatusIdle && (a.Status == "running" || a.Status == "waiting" || a.Status == "busy") {
				return false
			}
			sid = a.SessionID
		}
	}
	if sid != "" {
		s.opencodeInvalidate()
		if sess, ok := s.opencodeByID(sid); ok {
			if sess.timeBusy > sess.timeIdle {
				return false
			}
			if insp := opencodeInspectSession(sess); insp.running {
				return false
			}
		}
	}
	return true
}

// interruptOpencode：按 OpenCode v2.5.1 真实双击 Escape 协议打断正在运行的会话；
// 初始早退与终态确认均要求明确观察到空闲证据（opencodeIdlePane，或连续两帧窄屏输入框+底栏+DB 空闲确认），
// 绝不把无法识别输入框的 indeterminate 窗格当作空闲；且仅当中断前输入框明确可见且为空时才清理被还原的残余文本。
func (s *Server) interruptOpencode(name string) error {
	styledBefore, pane, err := s.captureStyled(name)
	if err != nil {
		return err
	}
	if styledBefore == "" {
		styledBefore = pane
	}
	_, dlg := opencodeScreen(pane)
	beforeComposerVisible := dlg == nil && opencodeInputReady(pane)
	beforePrompt := ""
	if beforeComposerVisible {
		beforePrompt = opencodePromptText(styledBefore)
	}
	statusActive := false
	if s.status != nil {
		if a, ok := s.status.get(name); ok && (a.Status == "running" || a.Status == "waiting" || a.Status == "busy") {
			statusActive = true
		}
	}
	if opencodeIdlePane(pane) && dlg == nil && !statusActive {
		return nil
	}
	if !statusActive && s.opencodeNarrowIdleCheck(name, pane, true) {
		time.Sleep(120 * time.Millisecond)
		if p2, err := s.capturePane(name); err == nil && s.opencodeNarrowIdleCheck(name, p2, true) {
			return nil
		}
	}

	// 1. 发送第 1 次 Escape（OpenCode v2.5.1 首次按下会提示 "esc again to interrupt"）
	if err := s.keys(name, "Escape"); err != nil {
		return err
	}

	// 2. 轮询最多 800ms（10 x 80ms）：见到 "again to interrupt" 立即发第 2 次；仅在明确空闲（非 indeterminate）且无弹窗时提前退出
	curPane := pane
	needSecond := false
	for i := 0; i < 10; i++ {
		time.Sleep(80 * time.Millisecond)
		p, err := s.capturePane(name)
		if err != nil {
			return err
		}
		curPane = p
		if opencodeAgainHint(p) {
			needSecond = true
			break
		}
		_, curDlg := opencodeScreen(p)
		if opencodeIdlePane(p) && curDlg == nil {
			break
		}
	}

	// 3. 若未观察到明确空闲（包括仍忙、状态不明、出现 again 提示或弹窗未退），补发第 2 次 Escape
	_, curDlg := opencodeScreen(curPane)
	if needSecond || !opencodeIdlePane(curPane) || curDlg != nil {
		if err := s.keys(name, "Escape"); err != nil {
			return err
		}
	}

	// 4. 轮询最多 ~3.2s（25 x 125ms）直到明确观察到空闲且无弹窗（或连续两帧窄屏输入框+底栏+DB 均确认空闲）；
	//    仅清理中断前输入框明确可见且为空时被还原出来的文本，并严格核验清空结果
	narrowStable := 0
	for i := 0; i <= 25; i++ {
		if i > 0 {
			time.Sleep(125 * time.Millisecond)
		}
		p, err := s.capturePane(name)
		if err != nil {
			return err
		}
		_, d := opencodeScreen(p)
		stopped := opencodeIdlePane(p) && d == nil
		if !stopped && s.opencodeNarrowIdleCheck(name, p, false) {
			narrowStable++
			if narrowStable >= 2 {
				stopped = true
			}
		} else if !stopped {
			narrowStable = 0
		}
		if stopped {
			if beforeComposerVisible && beforePrompt == "" {
				for attempt := 0; attempt < 2; attempt++ {
					styled, plainAfter, err := s.captureStyled(name)
					if err != nil {
						return err
					}
					if styled == "" {
						styled = plainAfter
					}
					if opencodePromptText(styled) == "" {
						return nil
					}
					if err := s.keys(name, "C-u"); err != nil {
						return err
					}
					time.Sleep(80 * time.Millisecond)
				}
				styled, plainAfter, err := s.captureStyled(name)
				if err != nil {
					return err
				}
				if styled == "" {
					styled = plainAfter
				}
				if opencodePromptText(styled) != "" {
					return errors.New("opencode 已停止，但清空中断还原的输入框文本失败")
				}
			}
			return nil
		}
	}
	return errors.New("opencode 中断超时，仍在运行中")
}

// verifyOpencodeActiveModel：切模型回车后，仅以本会话专属证据（DB 中本会话模型或本窗格严格无歧义底栏）确认生效，
// 绝不把全局共享的 model.json recent[0] 当作独立凭证，避免其它并发启动写入 model.json 造成假阳确认。
func (s *Server) verifyOpencodeActiveModel(pane, sessionID, targetSlug string) bool {
	_, footModel, _, _, footOK := opencodeFooter(pane)

	// 1. 本会话在 DB 中记录的模型精确命中目标 provider/model，且底栏不矛盾
	if sessionID != "" {
		s.opencodeInvalidate()
		if sess, ok := s.opencodeByID(sessionID); ok && strings.EqualFold(sess.model, targetSlug) {
			if !footOK || footModel == "" || s.opencodeFooterMatchDetail(footModel, targetSlug, true) {
				return true
			}
		}
	}

	// 2. 本窗格底栏通过严格无歧义校验（覆盖精确 provider/model、单 provider 展示名、以及带目标 provider 词的展示名）
	if footOK && footModel != "" && s.opencodeFooterMatchesSlug(footModel, targetSlug) {
		return true
	}
	return false
}

// setOpencodeModel：在对话中切换模型（/models + 完整 provider/model 过滤 + 切后核验）或思考档位（Ctrl+T 循环 variant）
func (h *chatHub) setOpencodeModel(name, model, effort string) error {
	a, ok := h.s.status.chat(name)
	if !ok {
		return errors.New("对话不在了")
	}
	targetSlug := a.Model
	if model != "" {
		if resolved, _, found := h.s.opencodeResolve(model); found {
			targetSlug = resolved
		} else {
			return fmt.Errorf("opencode 的模型表里没有 %q", model)
		}
	}
	targetEffort := cmp.Or(effort, a.Effort)

	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()

	styled, plain, err := h.s.captureStyled(name)
	if err != nil {
		return errors.New("tmux 会话不在了")
	}
	if !opencodeInputReady(plain) {
		return errDialog
	}
	if opencodePromptText(styled) != "" {
		return errors.New("终端的输入框里有没发出去的字，先发掉或者清掉再切")
	}

	// 1. 切换模型：输入 /models 打开模型选择器，用完整 targetSlug（含 provider）过滤并回车，切完核验生效
	if model != "" && targetSlug != "" {
		if err := h.s.paste(name, "/models"); err != nil {
			return err
		}
		time.Sleep(250 * time.Millisecond)
		if err := h.s.keys(name, "Enter"); err != nil {
			return err
		}
		// 等选择器打开（输入框消失或出现搜索框）
		opened := false
		for i := 0; i < 20; i++ {
			time.Sleep(150 * time.Millisecond)
			pane, err := h.s.capturePane(name)
			if err != nil {
				return errors.New("tmux 会话不在了")
			}
			low := strings.ToLower(pane)
			if !opencodeInputReady(pane) || strings.Contains(low, "select model") || strings.Contains(low, "search") {
				opened = true
				break
			}
		}
		if !opened {
			h.opencodeBackOut(name)
			return errors.New("没打开 OpenCode 的模型选择列表，到终端里用 /models 切")
		}
		if err := h.s.paste(name, targetSlug); err != nil {
			h.opencodeBackOut(name)
			return err
		}
		time.Sleep(300 * time.Millisecond)
		capturePicker := func() (string, string, error) {
			st, pl, err := h.s.captureStyled(name)
			if err != nil {
				return "", "", err
			}
			if st != "" {
				return st, pl, nil
			}
			return pl, pl, nil
		}
		pickerStyled, pickerPlain, err := capturePicker()
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		// 若带 "/" 的完整过滤无结果，改用空格分隔的 "provider model" 重试（始终保留 provider）
		if opencodePickerNoResults(pickerPlain) && strings.Contains(targetSlug, "/") {
			_ = h.s.keys(name, "C-u")
			time.Sleep(100 * time.Millisecond)
			altFilter := strings.ReplaceAll(targetSlug, "/", " ")
			if err := h.s.paste(name, altFilter); err != nil {
				h.opencodeBackOut(name)
				return err
			}
			time.Sleep(300 * time.Millisecond)
			pickerStyled, pickerPlain, err = capturePicker()
			if err != nil {
				return errors.New("tmux 会话不在了")
			}
		}
		if opencodePickerNoResults(pickerPlain) || !opencodePickerMatchesTarget(pickerStyled, targetSlug) {
			h.opencodeBackOut(name)
			return fmt.Errorf("在 /models 列表里找不到匹配的模型 %q，已取消以免误选", targetSlug)
		}
		if err := h.s.keys(name, "Enter"); err != nil {
			h.opencodeBackOut(name)
			return err
		}
		returned := false
		var afterPane string
		for i := 0; i < 25; i++ {
			time.Sleep(120 * time.Millisecond)
			pane, err := h.s.capturePane(name)
			if err != nil {
				return errors.New("tmux 会话不在了")
			}
			if opencodeInputReady(pane) {
				returned = true
				afterPane = pane
				break
			}
		}
		if !returned {
			h.opencodeBackOut(name)
			return errors.New("选完模型后没回到输入框，到终端里看一眼")
		}
		verified := false
		var footModel, footEff string
		for i := 0; i < 8; i++ {
			if i > 0 {
				time.Sleep(150 * time.Millisecond)
				if p, err := h.s.capturePane(name); err == nil {
					afterPane = p
				}
			}
			if _, fm, fe, _, fok := opencodeFooter(afterPane); fok {
				footModel, footEff = fm, fe
			}
			if h.s.verifyOpencodeActiveModel(afterPane, a.SessionID, targetSlug) {
				verified = true
				break
			}
		}
		if !verified {
			return fmt.Errorf("切换模型 %q 后未能确认生效（当前显示 %q），请到终端里确认", targetSlug, cmp.Or(footModel, "未知"))
		}
		if effort == "" && footEff != "" {
			targetEffort = footEff
		}
	}

	// 2. 切换 effort（OpenCode 的 variant：Ctrl+T 循环切换）
	if effort != "" {
		pane, err := h.s.capturePane(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		_, _, curEff, _, _ := opencodeFooter(pane)
		if curEff != effort {
			startEff := curEff
			matched := false
			for i := 0; i < 8; i++ {
				if err := h.s.keys(name, "C-t"); err != nil {
					return err
				}
				time.Sleep(250 * time.Millisecond)
				pane, err := h.s.capturePane(name)
				if err != nil {
					return errors.New("tmux 会话不在了")
				}
				_, _, curEff, _, ok := opencodeFooter(pane)
				if ok && curEff == effort {
					matched = true
					break
				}
				if i >= 1 && curEff == startEff {
					break // 绕回起点或当前模型不支持 variant 切换
				}
			}
			if !matched {
				return fmt.Errorf("切不到思考档位 %q（当前模型可能不支持该 variant）", effort)
			}
		}
		targetEffort = effort
	}

	now := time.Now().UnixMilli()
	h.s.status.update(name, false, func(a *agentState) {
		if targetSlug != "" {
			a.Model = targetSlug
		}
		if targetSlug != "" || model != "" || effort != "" {
			a.ModelAt = now
		}
		if effort != "" || model != "" {
			a.Effort = targetEffort
			a.EffortAt = now
		}
	})
	return nil
}
