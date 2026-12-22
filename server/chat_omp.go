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
	"syscall"
	"time"
)

// omp（Oh My Pi）的网页对话：tmux 里跑交互式 omp TUI，
//
//	看：跟着读 JSONL v3 会话文件（omp.go 的 ompReader）；遇到分支回退 / 重写时重建活动分支
//	说：括号粘贴进输入框再回车；干活中途发的话作为 steering 消息插进这一轮
//	批：从窗格认出权限确认 / 选择对话框（parseOmpDialog），对话页显示成卡片，支持超时自动同意
//	状态：扫（omp_scan.go 的 probeOmp）
//	切模型 / effort：往输入框提交 /model、/effort（审批模式仅启动参数生效，不支持运行时切换）

// ---- 权限模式 ----

const (
	ompDefaultMode = "write"
	ompInlineKind  = "omp-inline"
)

var ompModes = []string{"write", "always-ask-cached", "always-ask", "yolo"}

func validOmpMode(mode string) bool { return slices.Contains(ompModes, mode) }

func ompModeFlags(mode string) []string {
	if mode == "yolo" {
		return []string{"--yolo"}
	}
	if validOmpMode(mode) {
		return []string{"--approval-mode", mode}
	}
	return nil
}

// ---- 窗格 ----

var (
	// omp / pi-tui 的横线分隔符或圆角/直角边框顶底线
	ompRuleRe = regexp.MustCompile(`^[╭╰┌└]?[─━╌┄]{15,}[╮╯┐┘]?$`)
	// 对话框 / 选择器的底部按键提示
	ompModalHintRe = regexp.MustCompile(`(?i)(?:↑/↓|enter\b.*\besc\b|press enter to confirm|\bselect\b.*\bcancel\b)`)
	// 编号选项：「❯ 1. Allow once」「> 1. Yes」「  2. Deny」
	ompNumOptRe = regexp.MustCompile(`^(\s*(?:│\s*)?)([❯>›]\s+)?(\d{1,2})\.\s+(\S.*)$`)
	// 无编号选项：「❯ Allow once」「> Allow」「  Deny」
	ompBulletOptRe = regexp.MustCompile(`^(\s*(?:│\s*)?)([❯>›]\s+)(\S.*)$`)
	// 选项名和右侧说明（两格以上空白分开）
	ompColsRe = regexp.MustCompile(`^(.*?\S)\s{2,}(\S.*)$`)
	// 首次进目录时的信任目录询问
	ompTrustRe = regexp.MustCompile(`(?im)^(?:\s*(?:│\s*)?)?[❯>›]\s*(?:\d+\.\s*)?(?:Yes,\s*I trust this folder|Trust (?:this folder|and continue))`)
	// 底部状态栏里的 thinking 档位
	ompFooterEffortWords = map[string]bool{"off": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "auto": true}
	// 正向识别工具/命令/文件权限审批的标题、问句或正文关键词（绝不因普通 Yes/No 问句或孤立的 permission/approve 误开自动同意）
	ompApprovalCtxRe = regexp.MustCompile(`(?i)(?:\b(?:allow\s+tool|tool\s+approval|tool\s+execution|tool\s+permission|permission\s+required|approval\s+required|requires\s+approval|needs\s+approval|approve\s+(?:tool|command|action|execution|edit|write)|run\s+(?:this\s+|shell\s+)?command|execute\s+(?:this\s+)?(?:command|tool)|shell\s+command|write\s+file|edit\s+file|apply\s+patch|do\s+you\s+want\s+to\s+(?:run\s+(?:this\s+)?command|execute\s+(?:this\s+)?(?:command|tool)|make\s+this\s+edit))\b|\bbash:(?:\s|$))`)
	// 正向识别权限审批选项标签（排除泛化裸 Approve / Approve plan，避免误自动同意计划或普通确认框）
	ompApprovalOptRe = regexp.MustCompile(`(?i)^(?:allow once|allow for session|always allow|allow tool|allow command|allow file|allow this|approve once|approve for session|approve tool|approve command|yes,\s*(?:allow|approve|run|execute|edit|write|create))`)
	// 无光标停靠审批块里的行内按钮切分（两格以上空白或 · / • / | / /）
	ompInlineActionSepRe = regexp.MustCompile(`\s{2,}|\s*[·•|]\s*|\s+/\s+`)
	// 按钮前缀快捷键标签，如 "[y] Approve"、"(n) Deny"、"y) Approve"
	ompActionKeyPrefixRe = regexp.MustCompile(`^(?:\[([A-Za-z0-9])\]\s*|\(([A-Za-z0-9])\)\s*|([A-Za-z0-9])\)\s+)`)
)

func ompStripBoxLeft(l string) string {
	t := strings.TrimLeft(l, " ")
	if rest, ok := strings.CutPrefix(t, "│"); ok {
		return strings.TrimLeft(rest, " ")
	}
	return t
}

func ompIsPromptLine(l string) bool {
	t := strings.TrimSpace(strings.TrimSuffix(ompStripBoxLeft(l), "│"))
	for _, g := range []string{"❯", ">", "›"} {
		if t == g || strings.HasPrefix(t, g+" ") {
			return true
		}
	}
	return false
}

// ompComposerBounds：检测 omp 交互式输入框所在行及其顶边（规则线或提示符本身）；没有返回 (-1, -1)。
func ompComposerBounds(lines []string) (promptIdx, topIdx int) {
	n := len(lines)
	if n == 0 {
		return -1, -1
	}
	// 最底部几行有选择器/确认框按键提示，说明弹窗开着
	for i := max(0, n-3); i < n; i++ {
		if ompModalHintRe.MatchString(lines[i]) {
			return -1, -1
		}
	}
	// 形态 A：两条 15+ 字符横线夹着输入框，下面最多 3 行状态栏
	bot := -1
	for i := n - 1; i >= max(0, n-4); i-- {
		if ompRuleRe.MatchString(strings.TrimSpace(lines[i])) {
			bot = i
			break
		}
	}
	if bot >= 2 {
		top := -1
		for i := bot - 1; i >= max(0, bot-40); i-- {
			if ompRuleRe.MatchString(strings.TrimSpace(lines[i])) {
				top = i
				break
			}
		}
		if top >= 0 && top+1 < bot {
			// 如果框内是编号审批选项列表（如 ❯ 1. Allow +   2. Deny），不当作输入框
			for i := top + 1; i < bot; i++ {
				if !ompIsPromptLine(lines[i]) {
					continue
				}
				if i > top+1 && ompNumOptRe.MatchString(lines[i]) {
					return -1, -1
				}
				if i+1 < bot && ompNumOptRe.MatchString(lines[i]) && ompNumOptRe.MatchString(lines[i+1]) {
					firstLow := strings.ToLower(lines[i])
					if strings.Contains(firstLow, "allow") || strings.Contains(firstLow, "yes") || strings.Contains(firstLow, "approve") || strings.Contains(firstLow, "trust") {
						return -1, -1
					}
				}
				return i, top
			}
		}
	}
	// 形态 B：底部提示符行（无横线包裹），上面不是编号选项且下面仅是续行或状态栏
	for i := n - 1; i >= max(0, n-25); i-- {
		l := lines[i]
		if ompNumOptRe.MatchString(l) && strings.ContainsAny(l, "❯>›") {
			return -1, -1
		}
		if ompIsPromptLine(l) {
			// 确认下方只有缩进续行、空行或最多两行底栏
			nonBlankBelow := 0
			for j := i + 1; j < n; j++ {
				if strings.TrimSpace(lines[j]) != "" {
					nonBlankBelow++
				}
			}
			if nonBlankBelow <= 3 {
				return i, i
			}
			return -1, -1
		}
		t := strings.TrimSpace(l)
		if t != "" && !strings.HasPrefix(l, " ") && i < n-3 {
			return -1, -1
		}
	}
	return -1, -1
}

// ompComposer：检测 omp 交互式输入框所在行；没有返回 -1。
func ompComposer(lines []string) int {
	p, _ := ompComposerBounds(lines)
	return p
}

func ompInputReady(pane string) bool {
	ready, _ := ompScreen(pane)
	return ready
}

// ompPromptText：输入框里真正打进去的字（去掉 dim / gray 占位符文字与提示符）
func ompPromptText(styled string) string {
	lines := strings.Split(styled, "\n")
	plain := make([]string, len(lines))
	for i, l := range lines {
		plain[i] = ansiRe.ReplaceAllString(l, "")
	}
	trimmedPlain := paneLines(strings.Join(plain, "\n"))
	i := ompComposer(trimmedPlain)
	if i < 0 || i >= len(lines) {
		return ""
	}
	// 先同时滤掉淡色（SGR 2）和灰色（SGR 90）占位提示，再剥离左右边框与提示符
	s := strings.TrimSpace(ompWithoutDimGray(lines[i]))
	s = strings.TrimSpace(strings.TrimPrefix(s, "│"))
	s = strings.TrimSpace(strings.TrimSuffix(s, "│"))
	for _, g := range []string{"❯", ">", "›"} {
		if rest, ok := strings.CutPrefix(s, g); ok {
			s = strings.TrimSpace(rest)
			break
		}
	}
	return s
}

// ompWithoutDimGray：去掉一行里的淡色（SGR 2）、灰色（SGR 90）文字和全部 ANSI 控制序列；
// 光标反白（SGR 7）紧跟淡色/灰色占位符时一并丢弃（仿 withoutDim + withoutGray）
func ompWithoutDimGray(line string) string {
	var b strings.Builder
	dim, gray, rev := false, false, false
	cursor := ""
	for line != "" {
		loc := ansiRe.FindStringIndex(line)
		text := line
		if loc != nil {
			text = line[:loc[0]]
		}
		if text != "" {
			switch {
			case dim || gray:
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
				case "2":
					dim = true
				case "22":
					dim = false
				case "90":
					gray = true
				case "", "0":
					dim, gray, rev = false, false, false
				case "39":
					gray = false
				case "38", "48", "58":
					if i+1 < len(ps) && ps[i+1] == "5" {
						if ps[i] == "38" && i+2 < len(ps) {
							if c, err := strconv.Atoi(ps[i+2]); err == nil && c >= 238 && c <= 250 {
								gray = true
							} else {
								gray = false
							}
						}
						i += 2
					} else if i+1 < len(ps) && ps[i+1] == "2" {
						if ps[i] == "38" {
							gray = false
						}
						i += 4
					}
				default:
					if len(ps[i]) == 2 && (ps[i][0] == '3' || ps[i][0] == '9') {
						gray = false
					}
				}
			}
		}
		line = line[loc[1]:]
	}
	return b.String() + cursor
}

// parseOmpDialog：从窗格认出 omp 弹着的编号/无编号/停靠在输入框上方的审批或选择对话框。
// 仅当标题/问句/正文/选项正向标识工具、命令或文件权限审批时才设置 Approve = 1；普通 Yes/No 问句保持 Approve = 0。
func parseOmpDialog(pane string) (TUIDialog, bool) {
	lines := paneLines(pane)
	if len(lines) == 0 {
		return TUIDialog{}, false
	}
	compPrompt, compTop := ompComposerBounds(lines)
	dockTop := -1
	if compPrompt >= 0 {
		dockTop = compTop
	}
	if d, ok := parseOmpNumberedDialog(lines, dockTop); ok {
		return d, true
	}
	if d, ok := parseOmpBulletDialog(lines, dockTop); ok {
		return d, true
	}
	if dockTop > 0 {
		return parseOmpDockedApproval(lines, dockTop)
	}
	return TUIDialog{}, false
}

// ompDockedGapClean：当输入框可见时，确认候选对话框紧贴在输入框上方（两者之间只允许空行、边框横线或按键提示，不能隔着普通对话文本）
func ompDockedGapClean(lines []string, lastOpt, dockTop int) bool {
	if dockTop < 0 {
		return true
	}
	if lastOpt >= dockTop || dockTop-lastOpt > 6 {
		return false
	}
	for i := lastOpt + 1; i < dockTop; i++ {
		t := strings.TrimSpace(strings.Trim(lines[i], "│ "))
		if t == "" || ompRuleRe.MatchString(t) || ompModalHintRe.MatchString(t) {
			continue
		}
		return false
	}
	return true
}

func parseOmpNumberedDialog(lines []string, dockTop int) (TUIDialog, bool) {
	type opt struct {
		n, col int
		cursor bool
		label  string
	}
	at := func(i int) (opt, bool) {
		m := ompNumOptRe.FindStringSubmatch(lines[i])
		if m == nil {
			return opt{}, false
		}
		n, _ := strconv.Atoi(m[3])
		col := cellWidth(m[1] + m[2])
		return opt{n: n, col: col, cursor: m[2] != "", label: strings.TrimSpace(strings.TrimSuffix(m[4], "│"))}, true
	}
	end := len(lines) - 1
	if dockTop >= 0 {
		end = dockTop - 1
	}
	if end < 0 {
		return TUIDialog{}, false
	}
	cur := -1
	for i := end; i >= 0 && i >= end-dialogLookBack; i-- {
		if o, ok := at(i); ok && o.cursor {
			cur = i
			break
		}
	}
	if cur < 0 {
		return TUIDialog{}, false
	}
	c, _ := at(cur)
	indent := func(s string) int {
		s = strings.TrimPrefix(strings.TrimLeft(s, " "), "│")
		return len(s) - len(strings.TrimLeft(s, " "))
	}
	first, want := cur, c.n-1
	for i := cur - 1; i >= 0 && strings.TrimSpace(lines[i]) != "" && want >= 1; i-- {
		if o, ok := at(i); ok && !o.cursor && o.n == want {
			first, want = i, want-1
		} else if indent(lines[i]) <= 2 {
			break
		}
	}
	last, want := cur, c.n+1
	for i := cur + 1; i <= end && strings.TrimSpace(lines[i]) != ""; i++ {
		if o, ok := at(i); ok && !o.cursor && o.n == want {
			want++
			last = i
		} else if indent(lines[i]) > 2 && !ompModalHintRe.MatchString(lines[i]) && !ompRuleRe.MatchString(strings.TrimSpace(lines[i])) {
			last = i
		} else {
			break
		}
	}
	if !ompDockedGapClean(lines, last, dockTop) {
		return TUIDialog{}, false
	}
	d := TUIDialog{Cursor: -1}
	for i := first; i <= last; i++ {
		o, ok := at(i)
		if !ok {
			if k := len(d.Options) - 1; k >= 0 {
				more := strings.TrimSpace(strings.Trim(lines[i], "│ "))
				if more != "" {
					d.Options[k].Desc = strings.TrimSpace(d.Options[k].Desc + " " + more)
				}
			}
			continue
		}
		if o.cursor {
			d.Cursor = len(d.Options)
		}
		do := DialogOption{N: o.n, Label: o.label}
		if m := ompColsRe.FindStringSubmatch(o.label); m != nil {
			do.Label, do.Desc = m[1], m[2]
		}
		d.Options = append(d.Options, do)
	}
	if d.Cursor < 0 || len(d.Options) == 0 || d.Options[0].N != 1 {
		return TUIDialog{}, false
	}
	for k, o := range d.Options {
		if o.N != k+1 {
			return TUIDialog{}, false
		}
	}
	return finishOmpDialog(lines, first, last, dockTop, d, dockTop >= 0)
}

func parseOmpBulletDialog(lines []string, dockTop int) (TUIDialog, bool) {
	end := len(lines) - 1
	if dockTop >= 0 {
		end = dockTop - 1
	}
	if end < 0 {
		return TUIDialog{}, false
	}
	for cur := end; cur >= 0 && cur >= end-dialogLookBack; cur-- {
		m := ompBulletOptRe.FindStringSubmatch(lines[cur])
		if m == nil || ompNumOptRe.MatchString(lines[cur]) {
			continue
		}
		curPrefix, curLabel := m[1], strings.TrimSpace(strings.TrimSuffix(m[3], "│"))
		optCol := cellWidth(curPrefix) + 2
		isSibling := func(l string) (string, bool) {
			if strings.TrimSpace(l) == "" || ompRuleRe.MatchString(strings.TrimSpace(l)) || ompModalHintRe.MatchString(l) {
				return "", false
			}
			if ompBulletOptRe.MatchString(l) {
				return "", false
			}
			stripped := strings.TrimPrefix(l, curPrefix)
			if stripped == l && curPrefix != "" {
				return "", false
			}
			lead := len(stripped) - len(strings.TrimLeft(stripped, " "))
			if lead < 1 || lead > 4 {
				return "", false
			}
			if cellWidth(curPrefix)+lead != optCol && lead != 2 {
				return "", false
			}
			t := strings.TrimSpace(strings.TrimSuffix(stripped, "│"))
			if t == "" || len(t) > 120 {
				return "", false
			}
			return t, true
		}

		first := cur
		for i := cur - 1; i >= 0 && cur-i < 12; i-- {
			if _, ok := isSibling(lines[i]); ok {
				first = i
			} else {
				break
			}
		}
		last := cur
		for i := cur + 1; i <= end && i-cur < 12; i++ {
			if _, ok := isSibling(lines[i]); ok {
				last = i
			} else {
				break
			}
		}
		if !ompDockedGapClean(lines, last, dockTop) {
			continue
		}
		// 向上扫描可能把选项上方同缩进的正文（如 "  server/omp.go"）误吞进选项列表；若整段未通过校验，
		// 逐步把起止点下移至 cur，把上方同缩进行归还给正文再试。
		for start := first; start <= cur; start++ {
			d := TUIDialog{Cursor: -1}
			for i := start; i <= last; i++ {
				label := curLabel
				if i == cur {
					d.Cursor = len(d.Options)
				} else {
					var ok bool
					label, ok = isSibling(lines[i])
					if !ok {
						continue
					}
				}
				do := DialogOption{N: len(d.Options) + 1, Label: label}
				if m := ompColsRe.FindStringSubmatch(label); m != nil {
					do.Label, do.Desc = m[1], m[2]
				}
				d.Options = append(d.Options, do)
			}
			if d.Cursor < 0 || len(d.Options) < 2 {
				continue
			}
			if dlg, ok := finishOmpDialog(lines, start, last, dockTop, d, true); ok {
				return dlg, true
			}
		}
	}
	return TUIDialog{}, false
}

// parseOmpDockedApproval：识别停靠在输入框横线上方、不带 ❯ 光标的审批提示块
// （例如 Allow tool: bash / Permission required / Run command 配无光标编号项或 [Approve] [Deny] 行内按钮）
func parseOmpDockedApproval(lines []string, dockTop int) (TUIDialog, bool) {
	last := dockTop - 1
	// 跳过输入框上方紧挨的至多 2 行空行或盒底边框
	for skipped := 0; last >= 0 && skipped < 2; skipped++ {
		t := strings.TrimSpace(lines[last])
		if t == "" || ompRuleRe.MatchString(t) {
			last--
			continue
		}
		break
	}
	if last < 0 {
		return TUIDialog{}, false
	}
	// 先检查是否紧贴输入框上方是一组无光标编号审批选项（1. Allow ... / 2. Deny）
	if m := ompNumOptRe.FindStringSubmatch(lines[last]); m != nil && m[2] == "" {
		n, _ := strconv.Atoi(m[3])
		if n >= 2 {
			first, want := last, n-1
			for i := last - 1; i >= 0 && want >= 1; i-- {
				if m2 := ompNumOptRe.FindStringSubmatch(lines[i]); m2 != nil && m2[2] == "" {
					n2, _ := strconv.Atoi(m2[3])
					if n2 == want {
						first, want = i, want-1
						continue
					}
				}
				break
			}
			if want == 0 {
				d := TUIDialog{Cursor: 0}
				for i := first; i <= last; i++ {
					mi := ompNumOptRe.FindStringSubmatch(lines[i])
					if mi == nil {
						continue
					}
					ni, _ := strconv.Atoi(mi[3])
					label := strings.TrimSpace(strings.TrimSuffix(mi[4], "│"))
					do := DialogOption{N: ni, Label: label}
					if cm := ompColsRe.FindStringSubmatch(label); cm != nil {
						do.Label, do.Desc = cm[1], cm[2]
					}
					d.Options = append(d.Options, do)
				}
				if dlg, ok := finishOmpDialog(lines, first, last, dockTop, d, true); ok && dlg.Approve > 0 {
					return dlg, true
				}
			}
		}
	}

	// 再检查停靠在输入框上方的行内审批按钮行（如 [y] Approve  [n] Deny、Allow once · Allow for session · Deny）
	actionIdx := last
	for i := last; i >= max(0, last-2); i-- {
		t := strings.TrimSpace(strings.Trim(lines[i], "│ "))
		if t == "" || ompRuleRe.MatchString(t) {
			continue
		}
		if opts := ompParseInlineApprovalActions(t); len(opts) >= 2 {
			actionIdx = i
			d := TUIDialog{Kind: ompInlineKind, Cursor: -1, Options: opts}
			if dlg, ok := finishOmpDialog(lines, actionIdx, actionIdx, dockTop, d, true); ok && dlg.Approve > 0 {
				return dlg, true
			}
		}
		if !ompModalHintRe.MatchString(t) {
			break
		}
	}
	return TUIDialog{}, false
}

func ompParseInlineApprovalActions(line string) []DialogOption {
	rawParts := ompInlineActionSepRe.Split(strings.TrimSpace(line), -1)
	if len(rawParts) < 2 || len(rawParts) > 5 {
		return nil
	}
	var opts []DialogOption
	for _, p := range rawParts {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil
		}
		key := ""
		if m := ompActionKeyPrefixRe.FindStringSubmatch(p); m != nil {
			key = cmp.Or(m[1], m[2], m[3])
			p = strings.TrimSpace(p[len(m[0]):])
		}
		if strings.HasPrefix(p, "[") && strings.HasSuffix(p, "]") && len(p) > 2 {
			p = strings.TrimSpace(p[1 : len(p)-1])
		}
		if p == "" || len(p) > 40 {
			return nil
		}
		opts = append(opts, DialogOption{N: len(opts) + 1, Label: p, Key: key})
	}
	if len(opts) < 2 {
		return nil
	}
	// 至少有一个允许/同意选项和一个拒绝/取消选项
	firstLow := strings.ToLower(opts[0].Label)
	if !strings.HasPrefix(firstLow, "allow") && !strings.HasPrefix(firstLow, "approve") && !strings.HasPrefix(firstLow, "yes") && !strings.HasPrefix(firstLow, "always allow") {
		return nil
	}
	hasDeny := false
	for _, o := range opts[1:] {
		l := strings.ToLower(o.Label)
		if strings.HasPrefix(l, "deny") || strings.HasPrefix(l, "reject") || strings.HasPrefix(l, "no") || strings.HasPrefix(l, "cancel") || strings.HasPrefix(l, "decline") {
			hasDeny = true
			break
		}
	}
	if !hasDeny {
		return nil
	}
	return opts
}

func finishOmpDialog(lines []string, first, last, dockTop int, d TUIDialog, requireApprovalOrHint bool) (TUIDialog, bool) {
	hintEnd := len(lines)
	if dockTop >= 0 && dockTop < hintEnd {
		hintEnd = dockTop
	}
	crossedRule := false
	for i := last + 1; i < hintEnd && i <= last+4; i++ {
		t := strings.TrimSpace(strings.Trim(lines[i], "│ "))
		if t == "" {
			continue
		}
		if ompRuleRe.MatchString(t) {
			crossedRule = true
			continue
		}
		if ompIsPromptLine(lines[i]) {
			break
		}
		if crossedRule && !ompModalHintRe.MatchString(t) {
			break
		}
		d.Hint = t
		break
	}
	// 向上提取问句、正文和标题
	q := first - 1
	for q >= 0 && strings.TrimSpace(strings.Trim(lines[q], "│ ")) == "" {
		q--
	}
	var rawAbove []string
	top := q
	ruleFound := false
	for top >= 0 && q-top < dialogBodyMax {
		t := strings.TrimSpace(lines[top])
		if ompRuleRe.MatchString(t) {
			ruleFound = true
			break
		}
		if t == "" && top > 0 && strings.TrimSpace(lines[top-1]) == "" {
			break
		}
		rawAbove = append([]string{strings.TrimRight(strings.Trim(lines[top], "│"), " ")}, rawAbove...)
		top--
	}
	if ruleFound && top > 0 {
		ruleTrim := strings.TrimSpace(lines[top])
		if !strings.HasPrefix(ruleTrim, "╭") && !strings.HasPrefix(ruleTrim, "┌") {
			if title := strings.TrimSpace(strings.Trim(lines[top-1], "│ ")); title != "" && !ompRuleRe.MatchString(title) {
				d.Title = title
			}
		}
	}
	bodyLines := trimIndent(rawAbove)
	for len(bodyLines) > 0 && strings.TrimSpace(bodyLines[0]) == "" {
		bodyLines = bodyLines[1:]
	}
	for len(bodyLines) > 0 && strings.TrimSpace(bodyLines[len(bodyLines)-1]) == "" {
		bodyLines = bodyLines[:len(bodyLines)-1]
	}
	if len(bodyLines) > 0 {
		firstLine := strings.TrimSpace(bodyLines[0])
		lastLine := strings.TrimSpace(bodyLines[len(bodyLines)-1])
		switch {
		case strings.HasSuffix(lastLine, "?"):
			d.Question = lastLine
			d.Body = strings.TrimSpace(strings.Join(bodyLines[:len(bodyLines)-1], "\n"))
		case strings.HasSuffix(firstLine, "?"):
			d.Question = firstLine
			d.Body = strings.TrimSpace(strings.Join(bodyLines[1:], "\n"))
		case d.Title == "":
			d.Title = firstLine
			d.Body = strings.TrimSpace(strings.Join(bodyLines[1:], "\n"))
		default:
			d.Body = strings.TrimSpace(strings.Join(bodyLines, "\n"))
		}
	}
	if d.Title == "" && d.Question == "" && d.Hint == "" {
		return TUIDialog{}, false
	}
	approved := ompLooksLikeApproval(d, d.Title+"\n"+d.Question+"\n"+d.Body)
	if requireApprovalOrHint && !approved && !ompModalHintRe.MatchString(d.Hint) {
		return TUIDialog{}, false
	}
	if approved {
		d.Approve = d.Options[0].N
	}
	sum := sha1.New()
	fmt.Fprintf(sum, "omp\x00%s\x00%s\x00%s", d.Title, d.Question, d.Body)
	for _, o := range d.Options {
		fmt.Fprintf(sum, "\x00%d.%s", o.N, o.Label)
	}
	d.ID = hex.EncodeToString(sum.Sum(nil))[:12]
	return d, true
}

func ompLooksLikeApproval(d TUIDialog, ctxText string) bool {
	if len(d.Options) < 2 {
		return false
	}
	first := strings.ToLower(strings.TrimSpace(d.Options[0].Label))
	lowCtx := strings.ToLower(ctxText)
	if strings.Contains(first, "approve plan") {
		return false
	}
	okFirst := strings.HasPrefix(first, "allow") || strings.HasPrefix(first, "approve") || strings.HasPrefix(first, "yes") || strings.HasPrefix(first, "always allow") || strings.HasPrefix(first, "permit")
	if !okFirst {
		return false
	}
	hasDeny := false
	for _, o := range d.Options[1:] {
		l := strings.ToLower(strings.TrimSpace(o.Label))
		if strings.HasPrefix(l, "deny") || strings.HasPrefix(l, "no") || strings.HasPrefix(l, "reject") || strings.HasPrefix(l, "cancel") || strings.HasPrefix(l, "decline") || strings.HasPrefix(l, "skip") {
			hasDeny = true
			break
		}
	}
	if !hasDeny {
		return false
	}
	// 强排除计划审批（Plan approval / Approve plan），除非同时存在明确的工具权限硬标记，
	// 防止计划正文里出现 "edit file" / "run command" 或标题含 "Plan approval required" 时被自动同意。
	hasHardToolPerm := strings.Contains(lowCtx, "permission required") ||
		strings.Contains(lowCtx, "allow tool") ||
		strings.Contains(lowCtx, "tool approval") ||
		strings.Contains(lowCtx, "tool execution") ||
		strings.Contains(lowCtx, "tool permission")
	for _, o := range d.Options {
		if ompApprovalOptRe.MatchString(strings.TrimSpace(o.Label)) {
			hasHardToolPerm = true
			break
		}
	}
	if (strings.Contains(lowCtx, "approve plan") || strings.Contains(lowCtx, "plan approval")) && !hasHardToolPerm {
		return false
	}
	if hasHardToolPerm {
		return true
	}
	return ompApprovalCtxRe.MatchString(ctxText)
}

// ompScreen：先检查是否有弹着或停靠在输入框上方的审批/选择框，再判断输入框是否就绪。
// 上游 omp 会在保持底部输入框可见的同时把权限审批停靠在输入框上方，直接发消息会隐式拒绝所有待批请求。
func ompScreen(pane string) (ready bool, dlg *TUIDialog) {
	if d, ok := parseOmpDialog(pane); ok {
		return false, &d
	}
	lines := paneLines(pane)
	if ompComposer(lines) >= 0 {
		return true, nil
	}
	return false, nil
}

// chooseOmpInline：在 omp 行内审批框里按快捷键（如 y / n）选择第 n 项（调用方已持 sendMu）
func (h *chatHub) chooseOmpInline(name string, d TUIDialog, n int) error {
	var target *DialogOption
	for i := range d.Options {
		if d.Options[i].N == n {
			target = &d.Options[i]
			break
		}
	}
	if target == nil {
		return errors.New("没有这一项")
	}
	d2, ok := h.s.readDialog(name)
	if !ok {
		return errors.New("终端里的对话框已经不在了")
	}
	if d2.ID != d.ID || d2.Kind != ompInlineKind {
		return errors.New("终端里的对话框变了，看清楚新的再选")
	}
	key := target.Key
	for _, o := range d2.Options {
		if o.N == n {
			key = o.Key
			break
		}
	}
	if key == "" {
		return errors.New("终端里的行内审批没有可发送的快捷键，请到终端里手动选择")
	}
	if err := h.s.keys(name, key); err != nil {
		return err
	}
	for i := 0; i < 20; i++ {
		time.Sleep(100 * time.Millisecond)
		if d3, ok := h.s.readDialog(name); !ok || d3.ID != d.ID {
			h.changed(name)
			return nil
		}
	}
	return errors.New("快捷键按了，但终端里的审批框还在。到终端里看一眼")
}

// ompPaneRunning：会话文件尚未写入时，检查窗格底部是否在运行提示
func ompPaneRunning(pane string) bool {
	lines := paneLines(pane)
	start := max(0, len(lines)-6)
	for _, l := range lines[start:] {
		low := strings.ToLower(l)
		if strings.Contains(low, "esc to interrupt") || strings.Contains(low, "esc to cancel") || strings.Contains(low, "ctrl+c to cancel") {
			return true
		}
	}
	return false
}

// ompFooter：尝试从窗格底栏提取可见的模型名、thinking 档位或审批模式（认不出来返回空串）
func ompFooter(pane string) (model, effort, mode string) {
	lines := paneLines(pane)
	if len(lines) == 0 {
		return "", "", ""
	}
	start := max(0, len(lines)-3)
	for i := len(lines) - 1; i >= start; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" || ompRuleRe.MatchString(l) {
			continue
		}
		for _, seg := range strings.FieldsFunc(l, func(r rune) bool { return r == '·' || r == '|' || r == '•' }) {
			seg = strings.TrimSpace(seg)
			if seg == "" {
				continue
			}
			low := strings.ToLower(seg)
			switch {
			case validOmpMode(low):
				if mode == "" {
					mode = low
				}
			case ompFooterEffortWords[low]:
				if effort == "" {
					effort = low
				}
			case strings.Contains(seg, "/") && !strings.HasPrefix(seg, "/") && !strings.HasPrefix(seg, "~") && modelRe.MatchString(seg):
				if model == "" {
					model = seg
				}
			}
		}
	}
	return model, effort, mode
}

// ---- 跟读会话文件 ----

// syncOmpLocked：跟读 omp JSONL v3 会话文件。
// 普通追加走 readAppended 增量解析；遇到文件变短、会话头替换或分支回退（activeLeafId / parentId 跳变）时重建活动分支。
func (rm *room) syncOmpLocked(path string) (added []Entry, reset bool, turns []int64) {
	if path != rm.path {
		rm.path, rm.offset, rm.entries, rm.base, rm.usage, rm.peak = path, 0, nil, 0, nil, 0
		rm.omp, rm.turnOpen = ompReader{}, false
		reset = true
	}
	if path == "" {
		return nil, reset, nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, reset, nil
	}

	needFull := false
	var data []byte
	switch {
	case rm.offset == 0 || fi.Size() < rm.offset:
		needFull = true
	case fi.Size() > rm.offset:
		var shrunk bool
		data, shrunk = readAppended(path, rm.offset)
		if shrunk {
			needFull = true
		} else if len(data) == 0 {
			return nil, reset, nil
		} else {
			// 检测新追加行是否发生分支跳转 / 根级回退 / activeLeafId 切换（含显式 null）
			lastID := rm.omp.lastID
			hasTree := rm.omp.hasTree
			for _, rawLine := range bytes.Split(data, []byte("\n")) {
				rawLine = bytes.TrimSpace(rawLine)
				if len(rawLine) == 0 {
					continue
				}
				var probe struct {
					Type          string          `json:"type"`
					ID            string          `json:"id"`
					ParentID      string          `json:"parentId"`
					ActiveLeafRaw json.RawMessage `json:"activeLeafId"`
				}
				if json.Unmarshal(rawLine, &probe) != nil {
					continue
				}
				if probe.Type == "session" || probe.Type == "title" {
					continue
				}
				if len(bytes.TrimSpace(probe.ActiveLeafRaw)) > 0 {
					needFull = true
					break
				}
				if probe.ParentID != "" {
					if probe.ParentID != lastID {
						needFull = true
						break
					}
				} else if hasTree && lastID != "" && probe.ID != "" {
					// 根级分支回退：已有树节点后追加了 parentId 为空的新根节点
					needFull = true
					break
				}
				if probe.ID != "" {
					lastID = probe.ID
					hasTree = true
				}
			}
		}
	default:
		// 大小未变但 mtime 变了：检查会话头与活动叶 ID（第一行 title 槽原地覆盖不变，同大小改写 activeLeafId 需全量重建）
		if fi.ModTime().UnixNano() == rm.omp.fileMtime {
			return nil, reset, nil
		}
		var meta ompFile
		meta.path = path
		readOmpMeta(&meta, fi.ModTime().UnixNano(), fi.Size())
		leaf, lastRawID, leafOK := ompProbeFileLeaf(path)
		rm.omp.fileMtime = fi.ModTime().UnixNano()
		headerChanged := (rm.omp.sessionID != "" && meta.id != "" && meta.id != rm.omp.sessionID) ||
			(rm.omp.sessionID == "" && meta.id != "")
		leafChanged := !leafOK || leaf != rm.omp.activeLeaf || lastRawID != rm.omp.lastRawID
		if headerChanged || leafChanged {
			needFull = true
		} else {
			return nil, reset, nil
		}
	}

	if needFull {
		prevUsers := rm.omp.users
		prevSeen := rm.omp.seenUserIDs
		prevSessionID := rm.omp.sessionID
		entries, rd, consumed, err := readOmpEntriesWithReader(path, true)
		if err != nil {
			return nil, reset, nil
		}
		if prevSessionID != "" && rd.sessionID != "" && rd.sessionID != prevSessionID {
			prevSeen = nil
			prevUsers = 0
		}
		mergedSeen := make(map[string]bool, len(prevSeen)+len(rd.seenUserIDs))
		for id := range prevSeen {
			mergedSeen[id] = true
		}
		for i, um := range rd.uMsgs {
			if um.id != "" {
				if !prevSeen[um.id] {
					rm.outboxDoneTextLocked(um.text)
				}
				mergedSeen[um.id] = true
			} else if i >= prevUsers {
				rm.outboxDoneTextLocked(um.text)
			}
		}
		rd.seenUserIDs = mergedSeen
		rd.uMsgs = nil
		rm.omp = rd
		rm.offset = consumed
		rm.entries = entries
		rm.base = 0
		reset = true
		rm.turnOpen = rm.omp.open
		rm.usage = rm.omp.usage
		rm.peak = max(rm.peak, rm.omp.peak)
		turns, rm.omp.turns = rm.omp.turns, nil
		if n := len(rm.entries) - sessionLimit; n > 0 {
			rm.entries = append([]Entry(nil), rm.entries[n:]...)
			rm.base += n
		}
		return rm.entries, reset, turns
	}

	rm.offset += int64(len(data))
	rm.omp.fileMtime = fi.ModTime().UnixNano()
	rm.omp.uMsgs = nil
	first := len(rm.entries)
	for _, rawLine := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(rawLine)) == 0 {
			continue
		}
		es := rm.omp.feedLine(rawLine)
		rm.entries = append(rm.entries, es...)
	}
	for _, um := range rm.omp.uMsgs {
		rm.outboxDoneTextLocked(um.text)
	}
	rm.omp.uMsgs = nil
	rm.turnOpen = rm.omp.open
	rm.usage = rm.omp.usage
	rm.peak = max(rm.peak, rm.omp.peak)
	turns, rm.omp.turns = rm.omp.turns, nil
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

// lookAtOmpPane：检查 omp 窗格是否就绪或弹出审批/选择框，有变化时广播 dialog 事件
func (h *chatHub) lookAtOmpPane(rm *room) {
	pane, err := h.s.capturePane(rm.name)
	if err != nil {
		return
	}
	ready, dlg := ompScreen(pane)
	h.trackDialog(rm.name, dlg)
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.dialog = !ready
	if j := mustString(dlg); j != rm.lastDialog {
		rm.lastDialog, rm.tui = j, dlg
		rm.broadcastLocked(map[string]any{"type": "dialog", "dialog": dlg, "now": time.Now().UnixMilli()})
	}
}

// ---- 目录：模型列表与斜杠命令 ----

type ompModel struct {
	Slug          string `json:"slug"`
	Provider      string `json:"provider,omitempty"`
	ID            string `json:"id,omitempty"`
	Name          string `json:"name,omitempty"`
	Desc          string `json:"description,omitempty"`
	Reasoning     bool   `json:"reasoning,omitempty"`
	ContextWindow int    `json:"contextWindow,omitempty"`
}

type ompCatalogCache struct {
	mu        sync.Mutex
	models    []ompModel // RPC 缓存的模型
	all       []ompModel // RPC + 本地 models.json 合并后的模型
	fetched   time.Time
	fetching  bool
	stamp     string
	defModel  string
	defEffort string
	raw       json.RawMessage
}

var ompEffortLevels = []string{"off", "minimal", "low", "medium", "high", "xhigh", "auto"}

var ompCommands = []map[string]string{
	{"name": "compact", "description": "压缩上下文：总结历史对话，释放上下文窗口"},
	{"name": "new", "description": "开启一个新会话（当前会话保留在记录中）"},
	{"name": "clear", "description": "清空当前对话并开启新会话"},
	{"name": "branch", "description": "从历史节点创建分支继续对话"},
	{"name": "tree", "description": "查看或切换会话树分支"},
	{"name": "model", "description": "切换当前对话使用的模型"},
	{"name": "effort", "description": "调整思考强度（off / minimal / low / medium / high / xhigh / auto）"},
	{"name": "plan", "description": "切换计划模式"},
	{"name": "review", "description": "审查当前代码改动"},
	{"name": "diff", "description": "查看工作区改动"},
}

const ompModelsTTL = 6 * time.Hour

func (s *Server) ompModelsFile() string { return filepath.Join(stateDir(), "omp-models.json") }

func parseOmpSettingsJSON(data []byte) (model, effort string) {
	var st struct {
		DefaultProvider      string `json:"defaultProvider"`
		DefaultModel         string `json:"defaultModel"`
		Model                string `json:"model"`
		DefaultThinkingLevel string `json:"defaultThinkingLevel"`
		ThinkingLevel        string `json:"thinkingLevel"`
		Thinking             string `json:"thinking"`
		ModelRoles           struct {
			Default string `json:"default"`
		} `json:"modelRoles"`
	}
	if json.Unmarshal(data, &st) != nil {
		return "", ""
	}
	m := cmp.Or(strings.TrimSpace(st.ModelRoles.Default), strings.TrimSpace(st.DefaultModel), strings.TrimSpace(st.Model))
	model = ompModelName(st.DefaultProvider, m)
	effort = cmp.Or(strings.TrimSpace(st.DefaultThinkingLevel), strings.TrimSpace(st.ThinkingLevel), strings.TrimSpace(st.Thinking))
	return model, effort
}

// parseOmpConfigYAML：轻量解析 config.yml 里的默认模型与 thinking 档位
func parseOmpConfigYAML(data []byte) (model, effort string) {
	var provider, rawModel string
	inRoles := false
	for _, rawLine := range strings.Split(string(data), "\n") {
		if idx := strings.IndexByte(rawLine, '#'); idx >= 0 {
			rawLine = rawLine[:idx]
		}
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		indented := len(rawLine) > 0 && (rawLine[0] == ' ' || rawLine[0] == '\t')
		if !indented {
			inRoles = trimmed == "modelRoles:" || trimmed == "model_roles:"
			if inRoles {
				continue
			}
		}
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if inRoles && indented {
			if k == "default" && v != "" {
				rawModel = v
			}
			continue
		}
		switch k {
		case "defaultProvider", "default_provider", "provider":
			if v != "" {
				provider = v
			}
		case "defaultModel", "default_model", "model":
			if v != "" && rawModel == "" {
				rawModel = v
			}
		case "defaultThinkingLevel", "default_thinking_level", "thinkingLevel", "thinking_level", "thinking":
			if v != "" {
				effort = v
			}
		}
	}
	return ompModelName(provider, rawModel), effort
}

func parseOmpModelsJSON(data []byte) []ompModel {
	var out []ompModel
	seen := map[string]bool{}
	add := func(provider, id, name, desc string, reasoning bool, ctxWin int) {
		slug := ompModelName(provider, id)
		if slug == "" {
			return
		}
		key := strings.ToLower(slug)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, ompModel{
			Slug:          slug,
			Provider:      strings.TrimSpace(provider),
			ID:            strings.TrimSpace(id),
			Name:          cmp.Or(strings.TrimSpace(name), slug),
			Desc:          strings.TrimSpace(desc),
			Reasoning:     reasoning,
			ContextWindow: ctxWin,
		})
	}
	type rawModel struct {
		Slug          string `json:"slug"`
		Provider      string `json:"provider"`
		ID            string `json:"id"`
		Name          string `json:"name"`
		Desc          string `json:"description"`
		Reasoning     bool   `json:"reasoning"`
		ContextWindow int    `json:"contextWindow"`
	}
	var doc struct {
		Providers map[string]struct {
			Models []rawModel `json:"models"`
		} `json:"providers"`
		Models []rawModel `json:"models"`
	}
	if json.Unmarshal(data, &doc) == nil {
		provNames := make([]string, 0, len(doc.Providers))
		for p := range doc.Providers {
			provNames = append(provNames, p)
		}
		slices.Sort(provNames)
		for _, p := range provNames {
			for _, m := range doc.Providers[p].Models {
				add(cmp.Or(m.Provider, p), cmp.Or(m.ID, m.Slug), m.Name, m.Desc, m.Reasoning, m.ContextWindow)
			}
		}
		for _, m := range doc.Models {
			add(m.Provider, cmp.Or(m.ID, m.Slug), m.Name, m.Desc, m.Reasoning, m.ContextWindow)
		}
	}
	if len(out) == 0 {
		var list []rawModel
		if json.Unmarshal(data, &list) == nil {
			for _, m := range list {
				add(m.Provider, cmp.Or(m.ID, m.Slug), m.Name, m.Desc, m.Reasoning, m.ContextWindow)
			}
		}
	}
	return out
}

func parseOmpRPCModels(line []byte) ([]ompModel, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return nil, false
	}
	var resp struct {
		ID      string          `json:"id"`
		Type    string          `json:"type"`
		Command string          `json:"command"`
		Success *bool           `json:"success"`
		Data    json.RawMessage `json:"data"`
		Result  json.RawMessage `json:"result"`
		Models  json.RawMessage `json:"models"`
	}
	if json.Unmarshal(line, &resp) != nil {
		return nil, false
	}
	if resp.ID != "1" && resp.Command != "get_available_models" {
		return nil, false
	}
	if resp.Success != nil && !*resp.Success {
		return nil, true
	}
	for _, raw := range []json.RawMessage{resp.Data, resp.Result, resp.Models} {
		if len(raw) == 0 {
			continue
		}
		if ms := parseOmpModelsJSON(raw); len(ms) > 0 {
			return ms, true
		}
	}
	return nil, true
}

func (s *Server) ompLocalConfig() (defModel, defEffort string, custom []ompModel) {
	if s == nil || s.cfg == nil || s.cfg.OmpDir == "" {
		return "", "", nil
	}
	if data, err := os.ReadFile(filepath.Join(s.cfg.OmpDir, "settings.json")); err == nil {
		defModel, defEffort = parseOmpSettingsJSON(data)
	}
	for _, name := range []string{"config.yml", "config.yaml"} {
		if data, err := os.ReadFile(filepath.Join(s.cfg.OmpDir, name)); err == nil {
			m, e := parseOmpConfigYAML(data)
			if defModel == "" {
				defModel = m
			}
			if defEffort == "" {
				defEffort = e
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(s.cfg.OmpDir, "models.json")); err == nil {
		custom = parseOmpModelsJSON(data)
	}
	return defModel, defEffort, custom
}

func ompMergeModels(lists ...[]ompModel) []ompModel {
	var out []ompModel
	seen := map[string]bool{}
	for _, list := range lists {
		for _, m := range list {
			key := strings.ToLower(m.Slug)
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, m)
		}
	}
	return out
}

func ompFindModel(models []ompModel, query string) (ompModel, bool) {
	q := strings.TrimSpace(query)
	if q == "" {
		return ompModel{}, false
	}
	for _, m := range models {
		if m.Slug == q || strings.EqualFold(m.Slug, q) {
			return m, true
		}
	}
	for _, m := range models {
		if (m.ID != "" && strings.EqualFold(m.ID, q)) || strings.EqualFold(m.Name, q) {
			return m, true
		}
	}
	return ompModel{}, false
}

func (s *Server) ompCatalogLocked() *ompCatalogCache {
	c := &s.ompCat
	cachePath := s.ompModelsFile()
	if c.models == nil {
		if data, err := os.ReadFile(cachePath); err == nil {
			c.models = parseOmpModelsJSON(data)
			if fi, err := os.Stat(cachePath); err == nil {
				c.fetched = fi.ModTime()
			}
		}
	}
	if s != nil && s.cfg != nil && (c.models == nil || time.Since(c.fetched) > ompModelsTTL) && !c.fetching {
		bin := s.agentBin(agentOmp)
		if bin != "" {
			if _, err := exec.LookPath(bin); err == nil {
				c.fetching = true
				go s.fetchOmpModels()
			} else {
				if c.models == nil {
					c.models = []ompModel{}
				}
				c.fetched = time.Now().Add(-ompModelsTTL + 10*time.Minute)
			}
		}
	}
	var stampBuf strings.Builder
	fmt.Fprintf(&stampBuf, "%d;", c.fetched.UnixNano())
	if s != nil && s.cfg != nil && s.cfg.OmpDir != "" {
		for _, name := range []string{"settings.json", "config.yml", "config.yaml", "models.json"} {
			if fi, err := os.Stat(filepath.Join(s.cfg.OmpDir, name)); err == nil {
				fmt.Fprintf(&stampBuf, "%s:%d.%d;", name, fi.ModTime().UnixNano(), fi.Size())
			}
		}
	}
	if fi, err := os.Stat(cachePath); err == nil {
		fmt.Fprintf(&stampBuf, "cache:%d.%d;", fi.ModTime().UnixNano(), fi.Size())
	}
	stamp := stampBuf.String()
	if stamp == c.stamp && c.raw != nil {
		return c
	}
	c.stamp = stamp
	defModel, defEffort, custom := s.ompLocalConfig()
	merged := ompMergeModels(c.models, custom)
	c.all, c.defModel, c.defEffort = merged, defModel, defEffort

	eff := cmp.Or(defEffort, "auto")
	if !slices.Contains(ompEffortLevels, eff) {
		eff = "auto"
	}

	defItem := map[string]any{
		"value":                 "default",
		"displayName":           "Default",
		"description":           "omp 的默认模型",
		"resolvedModel":         defModel,
		"supportedEffortLevels": append([]string{}, ompEffortLevels...),
		"defaultEffort":         eff,
	}
	if m, ok := ompFindModel(merged, defModel); ok {
		defItem["displayName"] = cmp.Or(m.Name, m.Slug)
		defItem["resolvedModel"] = m.Slug
		defItem["description"] = strings.TrimSpace("omp 的默认模型 · " + m.Slug)
	} else if defModel != "" {
		defItem["displayName"] = defModel
		defItem["description"] = "omp 的默认模型 · " + defModel
	}

	models := []map[string]any{defItem}
	for _, m := range merged {
		desc := m.Desc
		if desc == "" && m.Provider != "" {
			desc = m.Provider
		}
		models = append(models, map[string]any{
			"value":                 m.Slug,
			"displayName":           cmp.Or(m.Name, m.Slug),
			"description":           desc,
			"resolvedModel":         m.Slug,
			"supportedEffortLevels": append([]string{}, ompEffortLevels...),
			"defaultEffort":         eff,
		})
	}
	c.raw, _ = json.Marshal(map[string]any{"models": models, "commands": ompCommands})
	return c
}

// fetchOmpModels：通过短命 `omp --mode rpc --no-session --no-ui` 查询可用模型列表并落盘缓存（6h TTL）
func (s *Server) fetchOmpModels() {
	defer func() {
		s.ompCat.mu.Lock()
		s.ompCat.fetching = false
		if s.ompCat.models == nil {
			s.ompCat.models = []ompModel{}
		}
		s.ompCat.mu.Unlock()
	}()
	bin := s.agentBin(agentOmp)
	if bin == "" {
		return
	}
	if _, err := exec.LookPath(bin); err != nil {
		s.ompCat.mu.Lock()
		s.ompCat.fetched = time.Now().Add(-ompModelsTTL + 10*time.Minute)
		s.ompCat.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.Command(bin, "--mode", "rpc", "--no-session", "--no-ui")
	if s.cfg != nil && isDir(s.cfg.Root) {
		cmd.Dir = s.cfg.Root
	}
	cmd.Env = s.agentChildEnv(agentOmp)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	if err := cmd.Start(); err != nil {
		return
	}

	ready := make(chan struct{}, 1)
	done := make(chan []ompModel, 1)
	go func() {
		var found []ompModel
		_ = eachLine(stdout, 8<<20, func(line []byte) bool {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 && trimmed[0] == '{' {
				var hdr struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(trimmed, &hdr) == nil && hdr.Type == "ready" {
					select {
					case ready <- struct{}{}:
					default:
					}
					return true
				}
			}
			if ms, ok := parseOmpRPCModels(trimmed); ok {
				found = ms
				return false
			}
			return true
		})
		done <- found
	}()

	var models []ompModel
	readerDone := false
	// 等 ready 帧（若 1.5s 内未收到也直接发请求以兼容不发 ready 的实现），且收到应答或超时前绝不关闭 stdin
	readyTimer := time.NewTimer(1500 * time.Millisecond)
	select {
	case <-ready:
	case models = <-done:
		readerDone = true
	case <-readyTimer.C:
	case <-ctx.Done():
	}
	readyTimer.Stop()

	if !readerDone && ctx.Err() == nil {
		_, _ = stdin.Write([]byte(`{"id":"1","type":"get_available_models"}` + "\n"))
		select {
		case models = <-done:
			readerDone = true
		case <-ctx.Done():
		}
	}

	// 先杀进程组并关 stdin，等待 stdout 读协程彻底退出后再 cmd.Wait()，杜绝 StdoutPipe/Wait 竞态
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	_ = stdin.Close()
	if !readerDone {
		<-done
	}
	_ = cmd.Wait()
	if len(models) == 0 {
		s.ompCat.mu.Lock()
		s.ompCat.fetched = time.Now().Add(-ompModelsTTL + 10*time.Minute)
		s.ompCat.mu.Unlock()
		return
	}
	cachePath := s.ompModelsFile()
	_ = os.MkdirAll(filepath.Dir(cachePath), 0o700)
	if b, err := json.Marshal(map[string]any{"models": models}); err == nil {
		_ = os.WriteFile(cachePath, b, 0o600)
	}
	s.ompCat.mu.Lock()
	s.ompCat.models, s.ompCat.fetched = models, time.Now()
	s.ompCat.mu.Unlock()
}

func (s *Server) ompCatalog() json.RawMessage {
	s.ompCat.mu.Lock()
	defer s.ompCat.mu.Unlock()
	return s.ompCatalogLocked().raw
}

func (s *Server) ompCatalogWait(wait time.Duration) json.RawMessage {
	deadline := time.Now().Add(wait)
	for {
		s.ompCat.mu.Lock()
		c := s.ompCatalogLocked()
		raw, ready := c.raw, c.models != nil || !c.fetching
		s.ompCat.mu.Unlock()
		if ready || time.Now().After(deadline) {
			return raw
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// ompResolve：解析模型（含 default / 空串）对应的规范 slug 与默认 thinking 档位
func (s *Server) ompResolve(model string) (slug, defEffort string, ok bool) {
	s.ompCat.mu.Lock()
	defer s.ompCat.mu.Unlock()
	c := s.ompCatalogLocked()
	eff := cmp.Or(c.defEffort, "auto")
	if model == "" || model == "default" {
		if m, found := ompFindModel(c.all, c.defModel); found {
			return m.Slug, eff, true
		}
		if c.defModel != "" {
			return c.defModel, eff, true
		}
		return "", eff, false
	}
	if m, found := ompFindModel(c.all, model); found {
		return m.Slug, eff, true
	}
	return "", "", false
}

// ---- 启动与交互控制 ----

// ompChatCommand：构造在 tmux 中启动 omp 的命令行
func (s *Server) ompChatCommand(resume, newID string, o ChatStart) string {
	parts := []string{"env", "-u", "TMUX", "-u", "TMUX_PANE"}
	parts = append(parts, s.agentEnvArgs(agentOmp)...)
	parts = append(parts, shq(s.agentBin(agentOmp)))
	if o.Model != "" && o.Model != "default" {
		parts = append(parts, "--model", shq(o.Model))
	}
	if o.Effort != "" {
		parts = append(parts, "--thinking", shq(o.Effort))
	}
	if flags := ompModeFlags(o.PermissionMode); len(flags) > 0 {
		parts = append(parts, flags...)
	}
	if resume != "" {
		parts = append(parts, "--resume", shq(resume))
	} else if newID != "" {
		parts = append(parts, "--session-id", shq(newID))
	}
	return strings.Join(parts, " ")
}

// waitOmpReady：轮询窗格直到 omp 输入框就绪（自动确认首次目录信任弹窗）
func (s *Server) waitOmpReady(name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pane, err := s.capturePane(name)
		if err != nil {
			return errors.New("omp 没起来（tmux 会话已经退出），到终端里看看")
		}
		switch {
		case ompTrustRe.MatchString(pane):
			_ = s.keys(name, "Enter")
			time.Sleep(400 * time.Millisecond)
			continue
		case ompInputReady(pane):
			time.Sleep(400 * time.Millisecond)
			if again, err := s.capturePane(name); err == nil && ompInputReady(again) {
				return nil
			}
			continue
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("omp 半天没出输入框，到终端里看看")
}

func (h *chatHub) ompSubmitSlash(name, cmd string) error {
	styled, plain, err := h.s.captureStyled(name)
	if err != nil {
		return errors.New("tmux 会话不在了")
	}
	if !ompInputReady(plain) {
		return errDialog
	}
	if ompPromptText(styled) != "" {
		return errors.New("终端的输入框里有没发出去的字，先发掉或者清掉再切")
	}
	if err := h.s.paste(name, cmd); err != nil {
		return err
	}
	time.Sleep(200 * time.Millisecond)
	if err := h.s.keys(name, "Enter"); err != nil {
		return err
	}
	return h.ompSettled(name)
}

func (h *chatHub) ompSettled(name string) error {
	for i := 0; i < 30; i++ {
		time.Sleep(100 * time.Millisecond)
		pane, err := h.s.capturePane(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		if ompInputReady(pane) {
			return nil
		}
	}
	return errDialog
}

// setOmpModel：在 omp TUI 中提交 /model 和/或 /effort 切换模型与思考强度
func (h *chatHub) setOmpModel(name, model, effort string) error {
	a, ok := h.s.status.chat(name)
	if !ok {
		return errors.New("对话不在了")
	}
	targetModel := ""
	if model != "" {
		if !modelRe.MatchString(model) {
			return errors.New("模型名不合法")
		}
		if slug, _, ok := h.s.ompResolve(model); ok && slug != "" {
			targetModel = slug
		} else if model != "default" {
			targetModel = model
		} else if a.Model != "" {
			targetModel = a.Model
		}
	}
	if effort != "" && !effortRe.MatchString(effort) {
		return fmt.Errorf("不认识的 effort %q", effort)
	}
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()

	if targetModel != "" {
		if err := h.ompSubmitSlash(name, "/model "+targetModel); err != nil {
			return err
		}
	}
	if effort != "" {
		if err := h.ompSubmitSlash(name, "/effort "+effort); err != nil {
			return err
		}
	}
	now := time.Now().UnixMilli()
	h.s.status.update(name, false, func(st *agentState) {
		if targetModel != "" {
			st.Model, st.ModelAt = targetModel, now
		}
		if effort != "" {
			st.Effort, st.EffortAt, st.ModelAt = effort, now, now
		}
	})
	return nil
}

// setOmpMode：omp 没有运行时切换审批模式的斜杠命令（仅启动参数 --yolo / --approval-mode 生效）
func (h *chatHub) setOmpMode(name, mode string) error {
	if !validOmpMode(mode) {
		return fmt.Errorf("不认识的权限模式 %q", mode)
	}
	a, ok := h.s.status.chat(name)
	if !ok {
		return errors.New("对话不在了")
	}
	if mode == cmp.Or(a.Mode, ompDefaultMode) {
		return nil
	}
	return errors.New("OMP 不支持在运行中切换审批模式，请新建对话选择权限模式")
}
