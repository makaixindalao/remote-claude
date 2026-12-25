package main

import (
	"bufio"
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

// agy（Antigravity CLI）的网页对话。做法和 codex 的一样（见 chat_codex.go）：tmux 里跑交互式的 agy TUI，
//
//	看：跟着读它的会话库（agy.go 的 agyReader），新出的 Entry 推给页面。回复是整段落盘的，没有逐字的流
//	说：括号粘贴进输入框再回车。这一轮开着时发的，agy 自己排着（记录里标 is_queued_message），这一轮完了接着做
//	批：没有 hooks。要批准的命令 / 改动是 TUI 自己弹的选择列表 —— 从窗格里认出来（parseAgyDialog），对话页上显示成卡片，
//	    点哪项就在终端里选哪项；超时自动同意也照样数
//	状态：扫（agy_scan.go 的 probeAgy）：会话目录里这一轮开没开着，最后几步在干什么；模型、effort、权限模式看状态栏
//	切模型 / effort：打 /model（只换 effort 打 /effort），上下键挪到那个模型、左右键挪 effort，回车。
//	    agy 会把选的存成以后的默认值（settings.json 的 model），切完写回去
//	切权限模式：Shift+Tab 转到状态栏上写着那个模式（auto → plan → 默认 → accept-edits → auto）；
//	    「全都不问」（--dangerously-skip-permissions）只能起的时候带，之后切不了
//
// 窗格的样子是在 agy 1.5.14 上量的。不是 rcweb 起的 agy（手动在 tmux 里开的）扫到了也一样能当网页对话用。

// ---- 权限模式 ----

// agy 的模式用它状态栏上的原话：auto（改文件和安全的命令不问）、accept-edits（改文件不问）、plan（只研究、出计划）；
// 什么都不写的那档是「每次都问」，这里叫 default。bypassPermissions 是起的时候带 --dangerously-skip-permissions
var agyModes = []string{"auto", "accept-edits", "plan", "default", "bypassPermissions"}

const agyDefaultMode = "auto" // agy 自己不带 --mode 起来就是这档

func validAgyMode(mode string) bool { return slices.Contains(agyModes, mode) }

// agyFooterMode：状态栏上的写法 → 模式名
func agyFooterMode(label string) string {
	if label == "" {
		return "default"
	}
	return label
}

// ---- 窗格 ----

var (
	agyRuleRe = regexp.MustCompile(`^─{20,}$`)
	// 选择列表的选项：「> 1. Yes, run command」「  2. No, cancel」。光标是 >，没光标的缩两格
	agyOptRe = regexp.MustCompile(`^(> |  )(\d{1,2})\.\s+(\S.*)$`)
	// 状态栏右边：「auto · Gemini 3.8 Flash · low」，默认模式没有前面那段
	agyEffortWords = map[string]bool{"minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true}
	// 第一次进一个目录先问信不信任
	agyTrustRe = regexp.MustCompile(`(?m)^> Yes, I trust this folder`)
)

// agyComposer：输入框的第一行（> 开头）在第几行，没有是 -1。agy 的输入框是夹在两条整宽横线中间的一块，
// 下面紧跟着状态栏（最后一行）；有后台任务时两者中间还夹着一块任务列表（也是两条横线夹着，每行缩两格：
// 「  ● [17:20:13] sleep 14 running」）。弹着选择列表、斜杠命令的菜单、/model 的列表时，最下面是它们，不是输入框
func agyComposer(lines []string) int {
	n := len(lines)
	if n < 3 || !agyRuleRe.MatchString(strings.TrimSpace(lines[n-2])) {
		return -1
	}
	end := n - 2 // 这一块下面那条横线
	for blocks := 0; blocks < 3; blocks++ {
		top := -1
		for i := end - 1; i >= 0 && i >= n-60; i-- {
			if agyRuleRe.MatchString(strings.TrimSpace(lines[i])) {
				top = i
				break
			}
		}
		if top < 0 || top+1 >= end {
			return -1
		}
		if first := lines[top+1]; first == ">" || strings.HasPrefix(first, "> ") {
			return top + 1
		}
		for _, l := range lines[top+1 : end] { // 不是输入框：是任务列表就接着往上找，别的不认
			if !strings.HasPrefix(l, "  ") {
				return -1
			}
		}
		end = top
	}
	return -1
}

func agyInputReady(pane string) bool { return agyComposer(paneLines(pane)) >= 0 }

// agyScreen：输入框在不在，弹着的选择列表认不认得出来
// 输入框在的时候也可能有张卡：子代理要你批准（parseAgySubCard），输入框照样能用
func agyScreen(pane string) (ready bool, dlg *TUIDialog) {
	lines := paneLines(pane)
	if c := agyComposer(lines); c >= 0 {
		if d, ok := parseAgySubCard(lines, c); ok {
			return true, &d
		}
		return true, nil
	}
	if d, ok := parseAgyDialog(pane); ok {
		return false, &d
	}
	return false, nil
}

// agySubKind：子代理要你批准的那张卡（TUIDialog.Kind）。主代理的是个选择列表，子代理的不是：
// 输入框上面一张卡，按 ctrl+k 同意；要拒绝得按 alt+j 进子代理的详情页、在里面选「No, deny」（见 chooseAgySub）
const agySubKind = "agy-sub"

var (
	agySubTitleRe = regexp.MustCompile(`^(.+?) needs approval for (.+)$`)
	agySubCallRe  = regexp.MustCompile(`^● ([A-Za-z_][\w.-]*)\((.*)\)?$`)
)

// parseAgySubCard：输入框（第 composer 行）上面那张子代理要你批准的卡（1.5.30），一次只摆一张：
//
//	 ┃ self needs approval for Bash
//	 ┃ ────────────
//	 ┃
//	 ┃ ● Bash(echo a > /tmp/a.txt)
//	 ┃
//	 ┃ ctrl+k approve · alt+j manage
//	──────────── （输入框上面的横线）
//	>
func parseAgySubCard(lines []string, composer int) (TUIDialog, bool) {
	i := composer - 1
	if i >= 0 && agyRuleRe.MatchString(strings.TrimSpace(lines[i])) {
		i--
	}
	var card []string
	for ; i >= 0 && composer-i < 40; i-- {
		l, ok := strings.CutPrefix(strings.TrimLeft(lines[i], " "), "┃")
		if !ok {
			break
		}
		card = append([]string{strings.TrimPrefix(l, " ")}, card...)
	}
	for len(card) > 0 && strings.TrimSpace(card[len(card)-1]) == "" {
		card = card[:len(card)-1]
	}
	if len(card) < 2 {
		return TUIDialog{}, false
	}
	hint := strings.TrimSpace(card[len(card)-1])
	m := agySubTitleRe.FindStringSubmatch(strings.TrimSpace(card[0]))
	if m == nil || !strings.Contains(hint, "ctrl+k") {
		return TUIDialog{}, false
	}
	who, tool := strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
	var body []string
	for _, l := range card[1 : len(card)-1] {
		if t := strings.TrimSpace(l); t != "" && !agyRuleRe.MatchString(t) {
			body = append(body, t)
		}
	}
	text := strings.Join(body, "\n")
	// ● Bash(命令)：长的会折成几行，拼回去再拆
	if c := agySubCallRe.FindStringSubmatch(strings.Join(body, " ")); c != nil && c[1] == tool {
		text = strings.TrimSuffix(c[2], ")")
	}
	// 字照终端里的原话（和别的终端对话框一样不翻译）；两项是详情页里那两项的原话
	d := TUIDialog{
		Kind:    agySubKind,
		Title:   strings.TrimSpace(card[0]),
		Body:    text,
		Options: []DialogOption{{N: 1, Label: "Yes, approve"}, {N: 2, Label: "No, deny"}},
		Cursor:  0,
		Hint:    hint,
		Approve: 1,
	}
	sum := sha1.New()
	fmt.Fprintf(sum, "agy-sub\x00%s\x00%s\x00%s", who, tool, strings.Join(body, "\n"))
	d.ID = hex.EncodeToString(sum.Sum(nil))[:12]
	return d, true
}

// chooseAgySub：子代理要你批准的那张卡（parseAgySubCard）上选第 n 项。sendMu 已经拿着。
//
//	1 同意  输入框空着就按 ctrl+k（卡上写的）；输入框里有打了一半的字时不按它（ctrl+k 在输入框里可能是删到行尾），走详情页
//	2 拒绝  alt+j 进这个子代理的详情页，「⚠ Approval Required」下面挪到「2. No, deny」回车，再 Esc 回到主界面
//
// 详情页里要批准的得还是卡上那条，不然不选
func (h *chatHub) chooseAgySub(name string, d TUIDialog, n int) error {
	if n != 1 && n != 2 {
		return errors.New("没有这一项")
	}
	settled := func() bool { // 卡收掉了（或者换成了下一个子代理的）
		for i := 0; i < 20; i++ {
			time.Sleep(100 * time.Millisecond)
			if d2, ok := h.s.readDialog(name); !ok || d2.ID != d.ID {
				h.changed(name)
				return true
			}
		}
		return false
	}
	typed := ""
	if styled, _, err := h.s.captureStyled(name); err == nil {
		typed = agyPromptText(styled)
	}
	if n == 1 && typed == "" {
		if err := h.s.keys(name, "C-k"); err != nil {
			return err
		}
		if settled() {
			return nil
		}
		return errors.New("按了 ctrl+k，终端里那张卡还在。到终端里看一眼")
	}
	if err := h.s.keys(name, "M-j"); err != nil {
		return err
	}
	// 回主界面：Esc 一下一下按（选项那儿按一下先退到浏览，再按一下才回去），直到输入框回来
	back := func() {
		for i := 0; i < 4; i++ {
			if pane, err := h.s.capturePane(name); err == nil && agyInputReady(pane) {
				return
			}
			_ = h.s.keys(name, "Escape")
			time.Sleep(250 * time.Millisecond)
		}
	}
	cursor, body, ok := -1, "", false
	for i := 0; i < 20 && !ok; i++ {
		time.Sleep(100 * time.Millisecond)
		if pane, err := h.s.capturePane(name); err == nil {
			cursor, body, ok = agySubDetail(pane)
		}
	}
	if !ok || cursor < 0 {
		back()
		return errors.New("没打开子代理的详情页（或者认不出光标在哪），没敢选。到终端里处理一下")
	}
	if !sameText(body, d.Body) {
		back()
		return errors.New("详情页里要批准的不是卡上那一条，没敢选。到终端里看一眼")
	}
	idx := n - 1
	if steps := idx - cursor; steps != 0 {
		key := "Down"
		if steps < 0 {
			key, steps = "Up", -steps
		}
		if err := h.s.keys(name, slices.Repeat([]string{key}, steps)...); err != nil {
			back()
			return err
		}
		moved := false
		for i := 0; i < 12 && !moved; i++ {
			time.Sleep(80 * time.Millisecond)
			if pane, err := h.s.capturePane(name); err == nil {
				c, _, ok := agySubDetail(pane)
				moved = ok && c == idx
			}
		}
		if !moved {
			back()
			return errors.New("详情页里的光标没挪到那一项，没敢回车。到终端里选一下")
		}
	}
	if err := h.s.keys(name, "Enter"); err != nil {
		back()
		return err
	}
	time.Sleep(300 * time.Millisecond)
	back()
	if settled() {
		return nil
	}
	return errors.New("选了，但终端里那张卡还在。到终端里看一眼")
}

// sameText：两段字去掉空白以后一样（终端按各自的宽度折行，折的地方不一样）
func sameText(a, b string) bool {
	strip := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, s)
	}
	return strip(a) == strip(b)
}

// agySubDetail：alt+j 打开的子代理详情页里要你批准的那块（「⚠ Approval Required」下面）：
// 第几行是「1. Yes, approve」、光标在哪一项、要批准的命令。不在这一页 ok=false
//
//	⚠ Approval Required
//	  > Bash
//	    echo a > /tmp/a.txt
//	    > 1. Yes, approve
//	      2. No, deny
//	↑/↓ navigate · / select · enter confirm · esc cancel
func agySubDetail(pane string) (cursor int, body string, ok bool) {
	lines := paneLines(pane)
	at := -1
	for i, l := range lines {
		if strings.Contains(l, "Approval Required") {
			at = i
		}
	}
	if at < 0 {
		return 0, "", false
	}
	var cmd []string
	for k, l := range lines[at+1 : min(len(lines), at+40)] {
		t := strings.TrimSpace(l)
		switch {
		case strings.HasSuffix(t, "1. Yes, approve"):
			if strings.HasPrefix(t, ">") {
				cursor = 0
			}
		case strings.HasSuffix(t, "2. No, deny"):
			if strings.HasPrefix(t, ">") {
				cursor = 1
			}
			return cursor, strings.Join(cmd, "\n"), true
		case k == 0 && strings.HasPrefix(t, "> "): // 工具名那行（> Bash）
		case t != "" && !agyRuleRe.MatchString(t):
			cmd = append(cmd, t)
		}
	}
	return 0, "", false
}

// agyPromptText：输入框里真打了的字（第一行）。空着时那句灰色的说明（Auto mode: … shift+tab to cycle）不算
func agyPromptText(styled string) string {
	lines := strings.Split(styled, "\n")
	plain := make([]string, len(lines))
	for i, l := range lines {
		plain[i] = ansiRe.ReplaceAllString(l, "")
	}
	plain = paneLines(strings.Join(plain, "\n"))
	i := agyComposer(plain)
	if i < 0 || i >= len(lines) {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(withoutGray(lines[i])), ">"))
}

// withoutGray：去掉一行里灰色（SGR 90）的字和全部控制序列
func withoutGray(line string) string {
	var b strings.Builder
	gray := false
	for line != "" {
		loc := ansiRe.FindStringIndex(line)
		text := line
		if loc != nil {
			text = line[:loc[0]]
		}
		if !gray {
			b.WriteString(text)
		}
		if loc == nil {
			break
		}
		if seq := line[loc[0]:loc[1]]; strings.HasSuffix(seq, "m") {
			for _, p := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b["), "m"), ";") {
				switch p {
				case "90":
					gray = true
				case "", "0", "39":
					gray = false
				default:
					if len(p) == 2 && (p[0] == '3' || p[0] == '9') {
						gray = false // 换成了别的前景色
					}
				}
			}
		}
		line = line[loc[1]:]
	}
	return b.String()
}

// agyTasksRe：状态栏上「1 task(s)」：有后台任务在跑；agySubsRe：「1 subagent(s)」：有子代理在跑（1.5.30）
var (
	agyTasksRe = regexp.MustCompile(`· \d+ task\(s\)`)
	agySubsRe  = regexp.MustCompile(`· \d+ subagent\(s\)`)
)

// agyPaneState：从 agy TUI 窗格底栏认出有没有后台任务/子代理、主对话是否正在跑（左下写着 esc to cancel）或明确闲着（? for shortcuts）。
// 注意：只有子代理在跑/等批准时（如 agyPaneSubCard）左下也可能写 esc to cancel，所以有 subagent(s) 时不凭这一行断定主对话在跑
func agyPaneState(pane string) (tasks, subs, busy, idle bool) {
	lines := paneLines(pane)
	if len(lines) == 0 {
		return false, false, false, false
	}
	last := lines[len(lines)-1]
	tasks = agyTasksRe.MatchString(last)
	subs = agySubsRe.MatchString(last)
	if agyComposer(lines) < 0 {
		return tasks, subs, false, false
	}
	left := strings.TrimSpace(last)
	if i := strings.LastIndex(last, "   "); i >= 0 {
		left = strings.TrimSpace(last[:i])
	}
	escCancel := strings.Contains(left, "esc to cancel")
	shortcuts := strings.HasPrefix(left, "? for shortcuts")
	return tasks, subs, escCancel && !subs, shortcuts
}

// agyFooter：状态栏右边那段写的权限模式、模型、effort。认不出来 ok=false
func agyFooter(pane string) (mode, model, effort string, ok bool) {
	lines := paneLines(pane)
	if len(lines) == 0 {
		return "", "", "", false
	}
	last := lines[len(lines)-1]
	i := strings.LastIndex(last, "   ")
	if i < 0 {
		return "", "", "", false
	}
	parts := strings.Split(strings.TrimSpace(last[i:]), " · ")
	if len(parts) == 0 || parts[0] == "" {
		return "", "", "", false
	}
	if p := parts[0]; p == "auto" || p == "plan" || p == "accept-edits" {
		mode, parts = p, parts[1:]
	}
	// 接下来是模型、effort（不分档的模型没有），后面可能还跟着「1 task(s)」「/tasks」这些
	if len(parts) == 0 || parts[0] == "" {
		return "", "", "", false
	}
	model = parts[0]
	if len(parts) > 1 && agyEffortWords[parts[1]] {
		effort = parts[1]
	}
	return agyFooterMode(mode), model, effort, true
}

func isAgyDialogHint(l string) bool {
	t := strings.TrimSpace(l)
	low := strings.ToLower(t)
	return strings.Contains(low, "navigate") || strings.Contains(t, "↑/↓") || strings.Contains(t, "←/→") ||
		strings.Contains(low, "ctrl+g") || (strings.Contains(low, "enter") && strings.Contains(low, "esc"))
}

func isAgyDialogFooter(l string) bool {
	t := strings.TrimSpace(l)
	if strings.HasPrefix(t, "esc to cancel") || strings.HasPrefix(t, "? for shortcuts") {
		return true
	}
	_, _, _, ok := agyFooter(l)
	return ok
}

// parseAgyDialog 从窗格里认出 agy 弹着的、带编号的选择列表（批准命令、改文件……）。调用的人先确认过输入框不在。样子（1.5.14 / 1.6.3）：
//
//	Command
//	────────────────────────────────
//	Requesting permission for:
//	   touch /tmp/demo/x.txt
//	Run this command?
//	> 1. Yes, run command
//	  2. Yes, and always allow in this conversation for commands that start with 'touch'
//	  3. Yes, and always allow for commands that start with 'touch' (Persist to settings.json)
//	  4. No, cancel
//	  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command
//	esc to cancel                                   Gemini 3.8 Flash · low
//
// 只认贴着窗格底部的那一块（下面最多是按键提示和状态栏），对话内容里人说过的「> 1. …」不算；
// 较长的选项文案会被 agy / 终端直接折到第 0 列续行（没有缩进），按连续递减的选项编号往上收齐
func parseAgyDialog(text string) (TUIDialog, bool) {
	lines := paneLines(text)
	type opt struct {
		n      int
		cursor bool
		label  string
	}
	at := func(i int) (opt, bool) {
		m := agyOptRe.FindStringSubmatch(lines[i])
		if m == nil {
			return opt{}, false
		}
		n, _ := strconv.Atoi(m[2])
		return opt{n: n, cursor: m[1] == "> ", label: strings.TrimSpace(m[3])}, true
	}
	// 最后一项：从底下往上，跳过状态栏、按键提示（可能折行）和最后一项自己的折行，碰上横线就停
	last, lastN := -1, 0
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-14; i-- {
		if agyRuleRe.MatchString(strings.TrimSpace(lines[i])) {
			break
		}
		if o, ok := at(i); ok && o.n >= 2 {
			last, lastN = i, o.n
			break
		}
	}
	if last < 0 {
		return TUIDialog{}, false
	}
	d := TUIDialog{Cursor: -1}
	optEnd := last
	inCont := true
	for i := last + 1; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" || agyRuleRe.MatchString(t) {
			inCont = false
			continue
		}
		if isAgyDialogHint(lines[i]) {
			d.Hint = t
			break
		}
		if isAgyDialogFooter(lines[i]) {
			break
		}
		if inCont {
			optEnd = i
		}
	}
	starts := make([]int, lastN)
	starts[lastN-1] = last
	want := lastN - 1
	gap := 0
	const maxOptionGap = 10
	for i := last - 1; i >= 0 && last-i < 80 && want >= 1; i-- {
		if o, ok := at(i); ok {
			if o.n != want {
				return TUIDialog{}, false
			}
			starts[want-1] = i
			want--
			gap = 0
			continue
		}
		t := strings.TrimSpace(lines[i])
		if t == "" || agyRuleRe.MatchString(t) {
			break
		}
		gap++
		if gap > maxOptionGap {
			break
		}
	}
	if want != 0 {
		return TUIDialog{}, false
	}
	cursors := 0
	for k, start := range starts {
		o, _ := at(start)
		if o.cursor {
			cursors++
			d.Cursor = k
		}
		opt := DialogOption{N: o.n, Label: o.label}
		end := optEnd
		if k+1 < len(starts) {
			end = starts[k+1] - 1
		}
		for j := start + 1; j <= end; j++ {
			more := strings.TrimSpace(lines[j])
			if more == "" {
				continue
			}
			// 缩进 5 格以上的是选项说明；顶格折行是选项文案本身被终端折下来的，接回 Label
			if strings.HasPrefix(lines[j], "     ") || opt.Desc != "" {
				opt.Desc = strings.TrimSpace(opt.Desc + " " + more)
			} else {
				opt.Label = strings.TrimSpace(opt.Label + " " + more)
			}
		}
		d.Options = append(d.Options, opt)
	}
	if cursors != 1 || len(d.Options) < 2 {
		return TUIDialog{}, false
	}
	first := starts[0]
	// 选项上面：紧挨着的一行是问句，再往上到横线是正文，横线上面那行是标题（Command / File …）
	q := first - 1
	for q >= 0 && strings.TrimSpace(lines[q]) == "" {
		q--
	}
	if q >= 0 && !agyRuleRe.MatchString(strings.TrimSpace(lines[q])) {
		d.Question = strings.TrimSpace(lines[q])
		q--
	}
	var body []string
	top := q
	for top >= 0 && q-top < dialogBodyMax && !agyRuleRe.MatchString(strings.TrimSpace(lines[top])) {
		body = append([]string{lines[top]}, body...)
		top--
	}
	if top >= 0 && agyRuleRe.MatchString(strings.TrimSpace(lines[top])) {
		if top > 0 {
			d.Title = strings.TrimSpace(lines[top-1])
		}
	} else if idx := slices.IndexFunc(body, func(l string) bool { return strings.TrimSpace(l) == "Requesting permission for:" }); idx >= 0 {
		body = body[idx:]
	} else {
		body = nil // 没找到横线：上面是对话内容，不当正文
	}
	d.Body = strings.TrimSpace(strings.Join(trimIndent(body), "\n"))
	if d.Question == "" && d.Title == "" {
		return TUIDialog{}, false
	}
	// 批准类的（第一项是 Yes）：超时自动同意认这一项
	if strings.HasPrefix(d.Options[0].Label, "Yes") {
		d.Approve = d.Options[0].N
	}
	sum := sha1.New()
	fmt.Fprintf(sum, "agy\x00%s\x00%s\x00%s", d.Title, d.Question, d.Body)
	for _, o := range d.Options {
		fmt.Fprintf(sum, "\x00%d.%s", o.N, o.Label)
	}
	d.ID = hex.EncodeToString(sum.Sum(nil))[:12]
	return d, true
}

// trimIndent：去掉几行共同的缩进
func trimIndent(lines []string) []string {
	common := -1
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		n := len(l) - len(strings.TrimLeft(l, " "))
		if common < 0 || n < common {
			common = n
		}
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		if len(l) >= common && common > 0 {
			l = l[common:]
		}
		out[i] = strings.TrimRight(l, " ")
	}
	return out
}

// ---- 跟读会话库 ----

// syncAgyLocked：和 syncLocked 一样，读的是 agy 的会话库。path 为空 = 还没说过话，没有会话。
// running 是会话目录里记的「这一轮开着」
func (rm *room) syncAgyLocked(path string, running bool) (added []Entry, reset bool, turns []int64) {
	if path != rm.path {
		rm.path, rm.offset, rm.entries, rm.base, rm.usage, rm.peak = path, 0, nil, 0, nil, 0
		rm.agy, rm.agyStamp, rm.turnOpen, rm.agyTurnAt, rm.agyQueue = agyReader{}, "", false, 0, nil
		reset = true
	}
	if path == "" {
		return nil, reset, nil
	}
	defer func() {
		// 这一轮的头尾看会话目录：开着 → 关了就是做完一轮（页面上收起「思考中」）
		if running && rm.agyTurnAt == 0 {
			rm.agyTurnAt = time.Now().UnixMilli()
		}
		if !running && rm.turnOpen && rm.agyTurnAt > 0 {
			turns = append(turns, time.Now().UnixMilli()-rm.agyTurnAt)
		}
		if !running {
			rm.agyTurnAt = 0
		}
		rm.turnOpen = running
	}()
	stamp := agyStamp(path)
	if stamp == "" || stamp == rm.agyStamp {
		return nil, reset, nil
	}
	steps, err := agySteps(path, rm.agy.next)
	if err != nil {
		return nil, reset, nil // 正在写、锁着：下一轮再读
	}
	rm.agyStamp = stamp
	if len(steps) > 0 {
		rm.offset = int64(steps[len(steps)-1].idx) + 1 // 不是 0 = 有记录了（turnOpen 看这个）
	}
	rm.agy.uTexts = nil
	es := rm.agy.steps(steps)
	rm.usage = rm.agy.usage
	rm.peak = max(rm.peak, rm.agy.peak)
	for _, ut := range rm.agy.uTexts {
		rm.outboxDoneTextLocked(ut) // 网页刚发的那条进了记录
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

// syncAgyTasksLocked 专供原生 ACP 模式增量同步主会话库里的后台命令（rm.agy.bg）与子代理调用映射（rm.agy.subs），
// 不修改由 ACP 实时流维护的 rm.entries / rm.usage / rm.turnOpen。
func (rm *room) syncAgyTasksLocked(path string) {
	if path == "" {
		return
	}
	if rm.path != path {
		rm.path, rm.agy, rm.agyStamp = path, agyReader{}, ""
	}
	stamp := agyStamp(path)
	if stamp == "" || stamp == rm.agyStamp {
		return
	}
	steps, err := agySteps(path, rm.agy.next)
	if err != nil {
		return
	}
	rm.agyStamp = stamp
	rm.agy.uTexts = nil
	rm.agy.steps(steps)
	rm.agy.uTexts = nil
}

// lookAtAgyPane：agy 的 lookAtPane —— 输入框在不在、弹着的选择列表是什么
func (h *chatHub) lookAtAgyPane(rm *room) {
	pane, err := h.s.capturePane(rm.name)
	if err != nil {
		return
	}
	ready, dlg := agyScreen(pane)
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

// agy 的模型表是 `agy models` 问服务端要的（几秒钟）：一个模型的几档 effort 各是一项
// （gemini-4-neon-high	Gemini 4 Neon (High)）。这里合成一个模型带几档 effort，和 /model 里列的一样
type agyModel struct {
	Slug    string            // gemini-4-neon：去掉 effort 的那截；只有一档的就是它的 ID
	Name    string            // Gemini 4 Neon：/model 列表里写的名字
	Efforts []string          // 有哪几档，从低到高
	IDs     map[string]string // effort → --model 用的 ID
}

func (m agyModel) id(effort string) string {
	if id := m.IDs[effort]; id != "" {
		return id
	}
	return m.Slug
}

type agyCatalogCache struct {
	mu       sync.Mutex
	models   []agyModel
	fetched  time.Time
	fetching bool
	stamp    string // settings.json 的修改时间（默认模型在里面）
	raw      json.RawMessage
}

var agyEffortOrder = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

var agyLevelRe = regexp.MustCompile(`^(.*\S)\s+\(([^()]+)\)$`)

// parseAgyModels：`agy models` 的输出（ID<Tab>名字，一行一个）合成模型表，顺序照它列的
func parseAgyModels(out string) []agyModel {
	var list []agyModel
	idx := map[string]int{}
	for _, line := range strings.Split(out, "\n") {
		id, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		id, name = strings.TrimSpace(id), strings.TrimSpace(name)
		if !ok || id == "" || name == "" || !modelRe.MatchString(id) {
			continue
		}
		slug, family, level := id, name, ""
		if m := agyLevelRe.FindStringSubmatch(name); m != nil {
			if l := strings.ToLower(m[2]); agyEffortWords[l] && strings.HasSuffix(id, "-"+l) {
				slug, family, level = strings.TrimSuffix(id, "-"+l), m[1], l
			}
		}
		i, ok := idx[slug]
		if !ok {
			i = len(list)
			idx[slug] = i
			list = append(list, agyModel{Slug: slug, Name: family, IDs: map[string]string{}})
		}
		if level != "" {
			list[i].Efforts = append(list[i].Efforts, level)
			list[i].IDs[level] = id
		}
	}
	for i := range list {
		m := &list[i]
		if len(m.Efforts) == 1 { // 只有一档（GPT-OSS 120B (Medium)）：/model 里整个名字是一项，没有 effort 可调
			l := m.Efforts[0]
			m.Slug, m.Name = m.IDs[l], m.Name+" ("+agyLevelLabel(l)+")"
			m.Efforts, m.IDs = nil, map[string]string{}
		}
		slices.SortFunc(m.Efforts, func(a, b string) int {
			return slices.Index(agyEffortOrder, a) - slices.Index(agyEffortOrder, b)
		})
	}
	return list
}

// agyLevelLabel：effort 在名字里的写法（xhigh → XHigh）
func agyLevelLabel(l string) string {
	if l == "xhigh" {
		return "XHigh"
	}
	if l == "" {
		return ""
	}
	return strings.ToUpper(l[:1]) + l[1:]
}

// agyDefault：settings.json 里的默认模型（"Gemini 4 Neon (XHigh)"）
func (s *Server) agyDefault() string {
	var st struct {
		Model string `json:"model"`
	}
	if data, err := os.ReadFile(filepath.Join(s.cfg.AgyDir, "settings.json")); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return strings.TrimSpace(st.Model)
}

// agyFind：按名字找模型（"Gemini 4 Neon (XHigh)"、"Gemini 4 Neon"、"GPT-OSS 120B (Medium)" 都认），连同名字里写的 effort
func agyFind(models []agyModel, name string) (agyModel, string, bool) {
	for _, m := range models {
		if strings.EqualFold(m.Name, name) || m.Slug == name {
			return m, "", true
		}
	}
	if mm := agyLevelRe.FindStringSubmatch(name); mm != nil {
		for _, m := range models {
			if strings.EqualFold(m.Name, mm[1]) {
				return m, strings.ToLower(mm[2]), true
			}
		}
	}
	return agyModel{}, "", false
}

// agyCommands：输入框里打 / 能选的 agy 命令。只列在网页上发了有用的
var agyCommands = []map[string]string{
	{"name": "clear", "description": "在这个终端里另开一个新会话（现在这个留在会话记录里）"},
	{"name": "context", "description": "看上下文用了多少（在终端里显示）"},
	{"name": "diff", "description": "看没提交的改动和每一轮的改动（在终端里显示）"},
}

const agyModelsTTL = 6 * time.Hour

func (s *Server) agyModelsFile() string { return filepath.Join(stateDir(), "agy-models.txt") }

// agyCatalogLocked：模型表 + 默认模型。模型表先用存下来的（上次问到的），过期了后台再问一次
func (s *Server) agyCatalogLocked() *agyCatalogCache {
	c := &s.agyCat
	if c.models == nil {
		if data, err := os.ReadFile(s.agyModelsFile()); err == nil {
			c.models = parseAgyModels(string(data))
			if fi, err := os.Stat(s.agyModelsFile()); err == nil {
				c.fetched = fi.ModTime()
			}
		}
	}
	if (c.models == nil || time.Since(c.fetched) > agyModelsTTL) && !c.fetching {
		c.fetching = true
		go s.fetchAgyModels()
	}
	stamp := fmt.Sprint(c.fetched.UnixNano())
	if fi, err := os.Stat(filepath.Join(s.cfg.AgyDir, "settings.json")); err == nil {
		stamp += fmt.Sprintf(";%d", fi.ModTime().UnixNano())
	}
	if stamp == c.stamp && c.raw != nil {
		return c
	}
	c.stamp = stamp
	def, defEffort, hasDef := agyFind(c.models, s.agyDefault())
	item := func(value string, m agyModel, desc string) map[string]any {
		return map[string]any{"value": value, "displayName": m.Name, "description": desc, "resolvedModel": m.Slug,
			"supportedEffortLevels": append([]string{}, m.Efforts...), "defaultEffort": agyDefEffort(m, def, defEffort)}
	}
	models := []map[string]any{}
	if hasDef {
		models = append(models, item("default", def, "agy 的默认模型（settings.json）"))
	}
	for _, m := range c.models {
		models = append(models, item(m.Slug, m, ""))
	}
	c.raw, _ = json.Marshal(map[string]any{"models": models, "commands": agyCommands})
	return c
}

// agyDefEffort：不指定 effort 时用哪档 —— 默认模型就是 settings.json 里那档，别的取 high（没有就取中间那档）
func agyDefEffort(m, def agyModel, defEffort string) string {
	if len(m.Efforts) == 0 {
		return ""
	}
	if m.Slug == def.Slug && slices.Contains(m.Efforts, defEffort) {
		return defEffort
	}
	if slices.Contains(m.Efforts, "high") {
		return "high"
	}
	return m.Efforts[len(m.Efforts)/2]
}

// fetchAgyModels：问一遍 `agy models`（要联网、要登录，几秒钟），问到了存下来
func (s *Server) fetchAgyModels() {
	defer func() {
		s.agyCat.mu.Lock()
		s.agyCat.fetching = false
		s.agyCat.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.agentBin(agentAgy), "models")
	cmd.Dir = s.cfg.Root
	out, err := cmd.Output()
	models := parseAgyModels(string(out))
	if err != nil || len(models) == 0 {
		s.agyCat.mu.Lock()
		s.agyCat.fetched = time.Now().Add(-agyModelsTTL + 10*time.Minute) // 没问到：十分钟后再试
		s.agyCat.mu.Unlock()
		return
	}
	var buf bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if strings.Contains(sc.Text(), "\t") {
			buf.WriteString(sc.Text() + "\n")
		}
	}
	_ = os.WriteFile(s.agyModelsFile(), buf.Bytes(), 0o600)
	s.agyCat.mu.Lock()
	s.agyCat.models, s.agyCat.fetched = models, time.Now()
	s.agyCat.mu.Unlock()
}

func (s *Server) agyCatalog() json.RawMessage {
	s.agyCat.mu.Lock()
	defer s.agyCat.mu.Unlock()
	return s.agyCatalogLocked().raw
}

// agyCatalogWait：模型表一次都没问到过（刚装上 agy、状态目录里也没存）就等后台那次问完再回，
// 省得页面先拿到一份空的、缓存住
func (s *Server) agyCatalogWait(wait time.Duration) json.RawMessage {
	deadline := time.Now().Add(wait)
	for {
		s.agyCat.mu.Lock()
		c := s.agyCatalogLocked()
		raw, ready := c.raw, c.models != nil || !c.fetching
		s.agyCat.mu.Unlock()
		if ready || time.Now().After(deadline) {
			return raw
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// agyResolve：选的模型（slug / default / 空 / 状态栏上的名字）是哪个、没指定 effort 时用哪档
func (s *Server) agyResolve(model string) (m agyModel, defEffort string, ok bool) {
	s.agyCat.mu.Lock()
	defer s.agyCat.mu.Unlock()
	c := s.agyCatalogLocked()
	def, de, hasDef := agyFind(c.models, s.agyDefault())
	if model == "" || model == "default" {
		if !hasDef {
			return agyModel{}, "", false
		}
		return def, agyDefEffort(def, def, de), true
	}
	if m, _, ok = agyFind(c.models, model); !ok {
		return agyModel{}, "", false
	}
	return m, agyDefEffort(m, def, de), true
}

// agyModelID：起的时候 --model 带什么（模型 + effort 合成的 ID）。默认模型、默认 effort 不带
func (s *Server) agyModelID(model, effort string) string {
	if (model == "" || model == "default") && effort == "" {
		return ""
	}
	m, defEffort, ok := s.agyResolve(model)
	if !ok {
		if model != "" && model != "default" && modelRe.MatchString(model) {
			return model // 模型表还没问到：原样交给 agy，认不认它说了算
		}
		return ""
	}
	if len(m.Efforts) == 0 {
		return m.Slug
	}
	if !slices.Contains(m.Efforts, effort) {
		effort = defEffort
	}
	return m.id(effort)
}

// ---- 起 ----

// agyChatCommand：tmux 里跑的 agy。模型（连 effort）、权限模式在命令行上指定；resume 是续哪个会话。
// 「每次都问」那档没有对应的 --mode，起来以后在 TUI 里转过去（见 startChat）
func (s *Server) agyChatCommand(resume string, o ChatStart) string {
	parts := []string{"env", "-u", "TMUX", "-u", "TMUX_PANE", shq(s.agentBin(agentAgy))}
	if id := s.agyModelID(o.Model, o.Effort); id != "" {
		parts = append(parts, "--model", shq(id))
	}
	switch o.PermissionMode {
	case "bypassPermissions":
		parts = append(parts, "--dangerously-skip-permissions")
	case "auto", "accept-edits", "plan":
		parts = append(parts, "--mode", o.PermissionMode)
	}
	if resume != "" {
		parts = append(parts, "--conversation", resume)
	}
	return strings.Join(parts, " ")
}

// agyLaunchMode：照这个权限模式起的 agy，起好了状态栏上写的是哪档（「每次都问」和 bypass 不带 --mode，起来是 auto）
func agyLaunchMode(mode string) string {
	switch mode {
	case "accept-edits", "plan":
		return mode
	}
	return "auto"
}

// agyWarmup：agy 起来以后先画出输入框，过几秒才真的好：状态栏先只有「? for shortcuts」，再出模型（还没有模式，
// 看着和「每次都问」一样），最后才出 auto 这些。这段时间里状态栏上的模式、模型都不作数
const agyWarmup = 10 * time.Second

// waitAgyReady：等 agy 出现输入框、状态栏上出了起的时候带的那个模式（expect，见 agyLaunchMode）。
// 第一次进这个目录会先问信不信任 —— 在网页上选了这个项目开对话就是信任，替你选「是」
func (s *Server) waitAgyReady(name, expect string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var since time.Time // 输入框第一次出来的时候
	for time.Now().Before(deadline) {
		pane, err := s.capturePane(name)
		if err != nil {
			return errors.New("agy 没起来（tmux 会话已经退出），到终端里看看")
		}
		switch {
		case agyTrustRe.MatchString(pane):
			_ = s.keys(name, "Enter")
			time.Sleep(400 * time.Millisecond)
			continue
		case strings.Contains(pane, "You are currently not signed in") && !strings.Contains(pane, "Signing in"):
			return errors.New("agy 没登录：到终端里按它的提示登录一次")
		case agyInputReady(pane):
			if since.IsZero() {
				since = time.Now()
			}
			// 状态栏上出了那个模式才算好了；一直不出（以后的版本状态栏改了样子）等够了也算，后面切模式时再看
			if mode, _, _, ok := agyFooter(pane); (ok && mode == expect) || time.Since(since) > agyWarmup+5*time.Second {
				time.Sleep(300 * time.Millisecond)
				if again, err := s.capturePane(name); err == nil && agyInputReady(again) {
					return nil
				}
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("agy 半天没出输入框，到终端里看看")
}

// ---- 在对话里切模型 / effort / 权限模式 ----

var errAgySwitch = errors.New("终端里的列表和预想的不一样，没敢选。到终端里切")

// agyOpen：在输入框里打一个斜杠命令（/model、/effort）。输入框不在、里面有字都不打
func (h *chatHub) agyOpen(name, command string) error {
	styled, plain, err := h.s.captureStyled(name)
	if err != nil {
		return errors.New("tmux 会话不在了")
	}
	if !agyInputReady(plain) {
		return errDialog
	}
	if agyPromptText(styled) != "" {
		return errors.New("终端的输入框里有没发出去的字，先发掉或者清掉再切")
	}
	if err := h.s.paste(name, command); err != nil {
		return err
	}
	time.Sleep(300 * time.Millisecond) // 等斜杠命令的菜单出来
	return h.s.keys(name, "Enter")
}

// agyBackOut：选到一半不对劲，按 Esc 一层层退出来，直到输入框回来
func (h *chatHub) agyBackOut(name string) {
	for i := 0; i < 4; i++ {
		pane, err := h.s.capturePane(name)
		if err != nil || agyInputReady(pane) {
			return
		}
		_ = h.s.keys(name, "Escape")
		time.Sleep(300 * time.Millisecond)
	}
}

// agyPicker：/model、/effort 弹出来的选择器现在的样子
type agyPicker struct {
	title   string   // Switch Model / Set Effort
	items   []string // 模型列表（/effort 没有）
	cursor  int      // 光标在第几个模型上
	levels  []string // 滑杆下面写的几档
	level   int      // 滑杆现在停在第几档；-1 = 没有滑杆
	current string   // 标着 (current) 的那个模型
}

var agyCurrentRe = regexp.MustCompile(`\s+\(current\)\s*$`)

// parseAgyPicker：认 /model（Switch Model）和 /effort（Set Effort）的选择器。样子（1.5.14）：
//
//	Switch Model
//	  Search:
//	          ────────────────────
//	  Gemini 4 Neon
//	> Gemini 3.8 Flash      (current)
//	  Claude Opus 5.5
//	  Effort  ◂        ◉──────────────○──────────────○        ▸
//	                  low          medium          high
//	            Faster responses, lighter reasoning — great for simpler tasks
//	Keyboard: ↑/↓ Navigate  ←/→ Effort  enter Select  esc Go Back
func parseAgyPicker(pane string) (agyPicker, bool) {
	lines := paneLines(pane)
	start := -1
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-60; i-- {
		if t := strings.TrimSpace(lines[i]); t == "Switch Model" || t == "Set Effort" {
			start = i
			break
		}
	}
	if start < 0 {
		return agyPicker{}, false
	}
	p := agyPicker{title: strings.TrimSpace(lines[start]), cursor: -1, level: -1}
	slider := -1
	for i := start + 1; i < len(lines); i++ {
		l := lines[i]
		t := strings.TrimSpace(l)
		switch {
		case strings.Contains(l, "◂") && strings.Contains(l, "▸"):
			slider = i
		case slider >= 0 || t == "" || strings.HasPrefix(t, "Search:") || agyRuleRe.MatchString(t) || strings.HasPrefix(t, "Keyboard:"):
		case p.title == "Switch Model" && (strings.HasPrefix(l, "> ") || strings.HasPrefix(l, "  ")):
			name := strings.TrimSpace(strings.TrimPrefix(l, "> "))
			if agyCurrentRe.MatchString(name) {
				name = agyCurrentRe.ReplaceAllString(name, "")
				p.current = name
			}
			if strings.HasPrefix(l, "> ") {
				p.cursor = len(p.items)
			}
			p.items = append(p.items, name)
		}
		if slider >= 0 && i == slider+1 {
			break
		}
	}
	if slider >= 0 && slider+1 < len(lines) {
		mark := strings.IndexRune(lines[slider], '◉')
		labels := lines[slider+1]
		best, bestDist := -1, 1<<30
		for _, f := range strings.Fields(labels) {
			col := strings.Index(labels, f)
			labels = labels[:col] + strings.Repeat(" ", len(f)) + labels[col+len(f):] // 同名的下一个从后面找
			p.levels = append(p.levels, f)
			if mark >= 0 {
				// ◉ 对着这一档名字的中间
				pos := cellWidth(lines[slider][:mark])
				center := col + len(f)/2
				if d := abs(pos - center); d < bestDist {
					best, bestDist = len(p.levels)-1, d
				}
			}
		}
		p.level = best
	}
	if p.title == "Switch Model" && (len(p.items) == 0 || p.cursor < 0) {
		return agyPicker{}, false
	}
	return p, true
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// agyWaitPicker：等终端里出现标题是 title 的选择器
func (h *chatHub) agyWaitPicker(name, title string, wait time.Duration) (agyPicker, bool) {
	deadline := time.Now().Add(wait)
	for {
		if pane, err := h.s.capturePane(name); err == nil {
			if p, ok := parseAgyPicker(pane); ok && p.title == title {
				return p, true
			}
		}
		if time.Now().After(deadline) {
			return agyPicker{}, false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// agyPress：按 times 下 key，等选择器变成 ok 说的样子（按完确认真的到了）
func (h *chatHub) agyPress(name, title, key string, times int, ok func(agyPicker) bool) (agyPicker, error) {
	var p agyPicker
	for i := 0; i < times; i++ {
		if err := h.s.keys(name, key); err != nil {
			return p, err
		}
		time.Sleep(60 * time.Millisecond)
	}
	for i := 0; i < 15; i++ {
		var found bool
		if p, found = h.agyWaitPicker(name, title, 0); found && ok(p) {
			return p, nil
		}
		time.Sleep(80 * time.Millisecond)
	}
	return p, errors.New("终端里的选择器没挪到那一项，没敢选。到终端里切")
}

// setAgyModel：把这个对话换到 model + effort（空的那项不变）。只换 effort 打 /effort，换模型打 /model；
// agy 会把选的存成默认值，切完把 settings.json 里的 model 写回去
func (h *chatHub) setAgyModel(name, model, effort string) error {
	a, ok := h.s.status.chat(name)
	if !ok {
		return errors.New("对话不在了")
	}
	target, defEffort, ok := h.s.agyResolve(cmp.Or(model, a.Model))
	if !ok {
		return fmt.Errorf("agy 的模型表里没有 %q（模型表还没问到的话，过一会儿再试）", cmp.Or(model, a.Model))
	}
	effort = cmp.Or(effort, a.Effort)
	if len(target.Efforts) > 0 && !slices.Contains(target.Efforts, effort) {
		effort = defEffort
	}
	if len(target.Efforts) == 0 {
		effort = ""
	}
	cur, _, _ := h.s.agyResolve(a.Model)
	onlyEffort := model == "" || target.Slug == cur.Slug
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	defer h.s.guardAgyDefault()()
	title := "Switch Model"
	if onlyEffort && effort != "" {
		title = "Set Effort"
		if err := h.agyOpen(name, "/effort"); err != nil {
			return err
		}
	} else if err := h.agyOpen(name, "/model"); err != nil {
		return err
	}
	fail := func(err error) error {
		h.agyBackOut(name)
		return err
	}
	p, ok := h.agyWaitPicker(name, title, 4*time.Second)
	if !ok {
		return fail(errAgySwitch)
	}
	if title == "Switch Model" {
		idx := slices.IndexFunc(p.items, func(s string) bool { return strings.EqualFold(s, target.Name) })
		if idx < 0 {
			return fail(fmt.Errorf("终端的列表里没有「%s」这一项", target.Name))
		}
		key, steps := "Down", idx-p.cursor
		if steps < 0 {
			key, steps = "Up", -steps
		}
		var err error
		if p, err = h.agyPress(name, title, key, steps, func(p agyPicker) bool { return p.cursor == idx }); err != nil {
			return fail(err)
		}
	}
	if effort != "" {
		want := slices.Index(p.levels, effort)
		if want < 0 || p.level < 0 {
			return fail(errAgySwitch)
		}
		key, steps := "Right", want-p.level
		if steps < 0 {
			key, steps = "Left", -steps
		}
		var err error
		if p, err = h.agyPress(name, title, key, steps, func(p agyPicker) bool { return p.level == want }); err != nil {
			return fail(err)
		}
	}
	if err := h.s.keys(name, "Enter"); err != nil {
		return err
	}
	for i := 0; i < 30; i++ {
		time.Sleep(100 * time.Millisecond)
		pane, err := h.s.capturePane(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		if agyInputReady(pane) {
			now := time.Now().UnixMilli()
			h.s.status.update(name, false, func(a *agentState) { a.Model, a.Effort, a.ModelAt, a.EffortAt = target.Slug, effort, now, now })
			return nil
		}
	}
	return errDialog
}

// setAgyMode：按 Shift+Tab 直到状态栏上是要的那个模式（一圈四档）。「全都不问」只能起的时候带
func (h *chatHub) setAgyMode(name, mode string) error {
	if !validAgyMode(mode) {
		return fmt.Errorf("不认识的权限模式 %q", mode)
	}
	a, _ := h.s.status.chat(name)
	if mode == "bypassPermissions" || a.Mode == "bypassPermissions" {
		return errors.New("agy 的 bypassPermissions（--dangerously-skip-permissions）只能在开对话时选：结束这个对话，新开一个再选")
	}
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	for i := 0; i < 6; i++ {
		pane, err := h.s.capturePane(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		if !agyInputReady(pane) {
			return errDialog
		}
		cur, _, _, ok := agyFooter(pane)
		if !ok {
			return errors.New("认不出状态栏上的权限模式，到终端里按 Shift+Tab 切")
		}
		if cur == mode {
			h.s.status.update(name, false, func(a *agentState) { a.Mode, a.ModelAt = mode, time.Now().UnixMilli() })
			return nil
		}
		if err := h.s.keys(name, "BTab"); err != nil {
			return err
		}
		time.Sleep(350 * time.Millisecond)
	}
	return errors.New("Shift+Tab 转了一圈也没转到这个模式，到终端里看看")
}

// guardAgyDefault：记下 settings.json 里现在的默认模型，返回的函数在切完以后对一遍 ——
// 被 /model、/effort 改了就把那一项改回去，别的不动
func (s *Server) guardAgyDefault() func() {
	path := filepath.Join(s.cfg.AgyDir, "settings.json")
	before := s.agyDefault()
	if before == "" {
		return func() {}
	}
	return func() {
		time.Sleep(300 * time.Millisecond) // TUI 存设置是切完以后的事
		if s.agyDefault() == before {
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(data, &m) != nil {
			return
		}
		m["model"] = mustJSON(before)
		out, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return
		}
		_ = os.WriteFile(path, append(out, '\n'), 0o600)
	}
}
