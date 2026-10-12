package main

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

// 回退（rewind）：TUI 里输入框空着时连按两下 Esc 打开回退列表，
//
//	Rewind
//	Restore the code and/or conversation to the point before…
//	  ↑ 1 more
//	  Reply with only the word: two
//	  No code changes
//	❯ (current)
//	Enter to continue · Esc to cancel
//
// 一条消息占两行（第二行是这条之后改过的代码），只显示附近几条，光标从最底下的 (current) 开始；
// 多行的、太长的只显示第一行加「…」，斜杠命令不列，上次压缩之前的也不列。选一条回车是确认框：
//
//	Rewind
//	Confirm you want to restore to the point before you sent this message:
//	│ Reply with only the word: two
//	│ (48s ago)
//	The conversation will be forked.
//	The code will be restored +1 -1 in a.txt.
//	❯ 1. Restore code and conversation
//	  2. Restore conversation
//	  3. Restore code
//	  4. Summarize from here
//	↓ 5. Summarize up to here
//	⚠ Rewinding does not affect files edited manually or via bash.
//
// 选项一屏只放五个（↑ ↓ 是还有）。没改过代码时只有 Restore conversation / Summarize from here /
// Summarize up to here / Never mind，编号跟着变，所以按字认、不按编号认。在 Esc 是退回列表，再 Esc 才关掉。
// 恢复对话（含「从这里往后压缩」）以后那条消息退回输入框；压缩要等一会儿，确认框一直挂着，选项那块换成「✳ Summarizing…」。
//
// 网页上点某条消息下的「回退」：在终端里打开列表、一条一条往上挪到那条（认字，不数数）、回车，
// 确认框在对话页上显示成一张卡（TUIDialog.Kind = rewind），在卡上选和在终端里选一样。

// ---- 回退以后的分叉 ----

// forks：会话文件不删东西。回退以后再发的那句接在被回退那句的 parent 后面（同一个文件，parentUuid 指回去），
// 旧的那句和它后面的都还在文件里，只是不在现在这条分支上了，按行读会把两条分支接在一起。认法：人发的每句话
// 接在哪条记录后面记下来，又来一句接在同一条后面的，就是从旧的那句起分了叉，旧的那句起都作废。
// 「从这里往后压缩」写的压缩边界也一样：logicalParentUuid 指着被回退那句的 parent。
// 值是那句话在 entries 里的下标（按整个会话算）
type forks map[string]int

// at：这条记录让下标几起的都作废；不是分叉返回 -1
func (f forks) at(r *record) int {
	p := ""
	switch {
	case r.Type == "system" && r.Subtype == "compact_boundary":
		p = r.LogicalParentUUID
	case isPromptRecord(r):
		p = r.ParentUUID
	}
	if k, ok := f[p]; ok && p != "" {
		return k
	}
	return -1
}

// cut：下标 k 起的作废了，记着的也跟着去掉
func (f forks) cut(k int) {
	for p, i := range f {
		if i >= k {
			delete(f, p)
		}
	}
}

// note：这条记录转成了 entries 里的第 i 条；是人发的一句话就记下它接在哪后面
func (f forks) note(r *record, i int) {
	if r.ParentUUID != "" && isPromptRecord(r) {
		f[r.ParentUUID] = i
	}
}

// isPromptRecord：主对话里人发的一句话（回退列表里列的就是这些）。斜杠命令和它的输出、工具结果、系统注入、
// 「已中断」都不算；只带附件的算
func isPromptRecord(r *record) bool {
	if r.Type != "user" || r.Message == nil || r.IsMeta || r.IsSidechain || r.IsCompactSummary {
		return false
	}
	return promptTitle(r) != "" || strings.HasPrefix(strings.TrimSpace(recordText(r)), "<attachments>\n")
}

// promptLine：这条 Entry 是人发的一句话的话，返回它的正文和第一行（回退列表里显示的是第一行）。不是的返回 ok=false。
// 插进一轮中间的（mid）不算：TUI 的回退列表认不认它说不准
func promptLine(e Entry) (text, first string, ok bool) {
	if e.Role != "user" || e.Mid {
		return "", "", false
	}
	for _, b := range e.Blocks {
		if b.T != "text" {
			continue
		}
		t := strings.TrimSpace(b.Text)
		if t == "" || strings.HasPrefix(t, "[Request interrupted") || strings.HasPrefix(t, "Caveat:") ||
			(strings.HasPrefix(t, "<") && !strings.HasPrefix(t, "<attachments>")) {
			return "", "", false
		}
		first, _, _ = strings.Cut(t, "\n")
		return t, strings.TrimSpace(first), true
	}
	return "", "", false
}

// cutLocked：从会话里第 k 条起作废（回退了），页面要重新拿快照
func (rm *room) cutLocked(k int) {
	if i := k - rm.base; i <= 0 {
		rm.entries, rm.base = nil, k
	} else if i < len(rm.entries) {
		rm.entries = rm.entries[:i:i]
	}
	if rm.forks != nil {
		rm.forks.cut(k)
	}
}

// ---- 认终端里的回退界面 ----

var (
	rewindListRe    = regexp.MustCompile(`^\s*Restore the code and/or conversation to the point before`)
	rewindConfirmRe = regexp.MustCompile(`^\s*Confirm you want to restore to the point before you sent this message:`)
	rewindFootRe    = regexp.MustCompile(`^\s*Enter to continue · Esc to`)
	rewindMoreRe    = regexp.MustCompile(`^\s*[↑↓] \d+ more\s*$`)
	rewindOptRe     = regexp.MustCompile(`^\s*([❯↑↓])?\s*(\d)\.\s+(\S.*?)\s*$`)
	rewindBusyRe    = regexp.MustCompile(`^\s*\S\s+(Summarizing…|Restoring…|Compacting…)`)
	rewindCodeRe    = regexp.MustCompile(`^The code will be restored (.+?)\.?$`)
	rewindExtraRe   = regexp.MustCompile(`:\s*add context \(optional\)$`)
)

// 回退界面最多这么高，只在窗格最下面这些行里找（往上的滚动历史里可能留着上一次的）
const rewindLookBack = 40

func lastLines(pane string) []string {
	lines := strings.Split(strings.TrimRight(pane, "\n"), "\n")
	if len(lines) > rewindLookBack {
		lines = lines[len(lines)-rewindLookBack:]
	}
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t\r")
	}
	return lines
}

// rewindList：回退列表现在的样子
type rewindList struct {
	cursor  string // 光标那一条的字；最底下那个「现在」是 (current)
	changes string // 它下面那行：这条之后改过的代码（No code changes / a.txt +1 -1）
	block   string // 整个列表：光标挪没挪看它变没变（两条一样的字挨着时光标那行不变，别的行会变）
}

func parseRewindList(pane string) (rewindList, bool) {
	lines := lastLines(pane)
	head := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if rewindListRe.MatchString(lines[i]) {
			head = i
			break
		}
	}
	if head < 0 {
		return rewindList{}, false
	}
	l := rewindList{}
	for i := head + 1; i < len(lines); i++ {
		if rewindFootRe.MatchString(lines[i]) {
			l.block = strings.Join(lines[head:i], "\n")
			return l, l.cursor != ""
		}
		t := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(t, "❯") {
			continue
		}
		l.cursor = strings.TrimSpace(strings.TrimPrefix(t, "❯"))
		if l.cursor != "(current)" && i+1 < len(lines) && !rewindMoreRe.MatchString(lines[i+1]) && !rewindFootRe.MatchString(lines[i+1]) {
			l.changes = strings.TrimSpace(lines[i+1])
		}
	}
	return rewindList{}, false
}

// parseRewind：窗格最下面是回退的确认框（kind=rewind）或者回退列表（kind=rewind-list）的话认出来
func parseRewind(pane string) (TUIDialog, bool) {
	if d, ok := parseRewindConfirm(pane); ok {
		return d, true
	}
	if _, ok := parseRewindList(pane); ok {
		return TUIDialog{ID: "rewind-list", Kind: "rewind-list", Title: "Rewind", Options: []DialogOption{}}, true
	}
	return TUIDialog{}, false
}

func parseRewindConfirm(pane string) (TUIDialog, bool) {
	lines := lastLines(pane)
	head := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if rewindConfirmRe.MatchString(lines[i]) {
			head = i
			break
		}
	}
	if head < 0 {
		return TUIDialog{}, false
	}
	d := TUIDialog{Kind: "rewind", Title: "Rewind", Question: strings.TrimSpace(lines[head]), Options: []DialogOption{}}
	var quote []string
	for _, line := range lines[head+1:] {
		t := strings.TrimSpace(line)
		if q, ok := strings.CutPrefix(t, "│"); ok {
			quote = append(quote, strings.TrimSpace(q))
			continue
		}
		if m := rewindOptRe.FindStringSubmatch(line); m != nil {
			if m[1] == "❯" {
				d.Cursor = len(d.Options)
			}
			label := rewindExtraRe.ReplaceAllString(m[3], "")
			d.Options = append(d.Options, DialogOption{N: int(m[2][0] - '0'), Label: label, Kind: rewindKind(label)})
			continue
		}
		switch {
		case strings.HasPrefix(t, "⚠"):
			d.Hint = strings.TrimSpace(strings.TrimPrefix(t, "⚠"))
		case rewindBusyRe.MatchString(line):
			d.Busy = rewindBusyRe.FindStringSubmatch(line)[1]
		case rewindCodeRe.MatchString(t):
			d.Changes = rewindCodeRe.FindStringSubmatch(t)[1]
		}
	}
	// 引用的最后一行是「(48s ago)」
	if n := len(quote); n > 1 && strings.HasPrefix(quote[n-1], "(") && strings.HasSuffix(quote[n-1], ")") {
		d.Ago = strings.TrimSuffix(strings.TrimPrefix(quote[n-1], "("), ")")
		quote = quote[:n-1]
	}
	d.Quote = strings.Join(quote, "\n")
	if d.Quote == "" || (len(d.Options) == 0 && d.Busy == "") {
		return TUIDialog{}, false
	}
	sum := sha1.Sum([]byte("rewind\x00" + d.Quote))
	d.ID = hex.EncodeToString(sum[:])[:12]
	return d, true
}

func rewindKind(label string) string {
	switch {
	case strings.HasPrefix(label, "Restore code and conversation"):
		return "both"
	case strings.HasPrefix(label, "Restore conversation"):
		return "conversation"
	case strings.HasPrefix(label, "Restore code"):
		return "code"
	case strings.HasPrefix(label, "Summarize from here"):
		return "summarize-from"
	case strings.HasPrefix(label, "Summarize up to here"):
		return "summarize-to"
	case strings.HasPrefix(label, "Never mind"):
		return "cancel"
	}
	return ""
}

// restoresConversation：选了这项，对话回到那条之前（那条消息会退回输入框）
func restoresConversation(kind string) bool {
	return kind == "both" || kind == "conversation" || kind == "summarize-from"
}

// ---- 认列表里的那一条 ----

func squash(s string) string { return strings.Join(strings.Fields(s), " ") }

// shownAs：回退列表里的这一项（item）是不是这句话。single：这句话只有一行。
// 列表里放不下的（多行的、太长的）是第一行的开头加「…」，放得下的是原样
func shownAs(item, first string, single bool) bool {
	item, first = squash(item), squash(first)
	if head, ok := strings.CutSuffix(item, "…"); ok {
		head = strings.TrimSpace(head)
		// 一行的话是写不下才截的，截剩的不会太短（窗格再窄也有二十来格）；「继续…」是第一行叫「继续」的多行消息
		return head != "" && strings.HasPrefix(first, head) && (!single || (len(first) > len(head) && cellWidth(head) >= 20))
	}
	return single && item == first
}

// rewindTarget：网页上点的那条（会话里的第 index 条）
type rewindTarget struct {
	index   int
	text    string // 全文：退回输入框的就是它
	first   string
	single  bool
	nth     int    // 列表里从下往上数，长得和它一样的第几个是它（同一句话发过好几次，「继续」之类）
	changes string // 列表里它下面那行
}

// targetLocked：会话里第 index 条，得是人发的一句话
func (rm *room) targetLocked(index int) (rewindTarget, error) {
	i := index - rm.base
	if i < 0 || i >= len(rm.entries) {
		return rewindTarget{}, errors.New("这条消息太早了，不在内存里，到终端里按 Esc Esc 回退")
	}
	text, first, ok := promptLine(rm.entries[i])
	if !ok {
		return rewindTarget{}, errors.New("只能回退到你发的消息")
	}
	t := rewindTarget{index: index, text: text, first: first, single: !strings.Contains(text, "\n")}
	for _, e := range rm.entries[i:] {
		if txt, f, ok := promptLine(e); ok && squash(f) == squash(first) && !strings.Contains(txt, "\n") == t.single {
			t.nth++
		}
	}
	return t, nil
}

// targetByQuote：终端里自己打开的确认框，引用的是哪条（同样的话取最近那条）。找不到是 -1
func (rm *room) targetByQuote(quote string) int {
	first, _, _ := strings.Cut(quote, "\n")
	for i := len(rm.entries) - 1; i >= 0; i-- {
		if text, f, ok := promptLine(rm.entries[i]); ok && shownAs(first, f, !strings.Contains(text, "\n")) {
			return rm.base + i
		}
	}
	return -1
}

// rewindLabelLocked：确认框是哪条消息的、恢复代码会撤掉哪些改动，补到卡片上。
// 改动写在确认框里光标那一项的说明里（The code will be restored +1 -1 in a.txt.），光标刚出来时在第一项、
// 有改动的话第一项就是恢复代码：看到一次就记下，光标挪走了照样给。没看到的，用回退列表里那条下面写的（网页上点的才有）
func (rm *room) rewindLabelLocked(d *TUIDialog) {
	if d.Changes != "" {
		rm.rewindChanges = [2]string{d.ID, d.Changes}
	} else if rm.rewindChanges[0] == d.ID {
		d.Changes = rm.rewindChanges[1]
	}
	q, _, _ := strings.Cut(d.Quote, "\n")
	if t := rm.rewindAt; t != nil && shownAs(q, t.first, t.single) {
		index := t.index
		d.Index = &index
		if d.Changes == "" {
			d.Changes = t.changes
		}
		return
	}
	if index := rm.targetByQuote(d.Quote); index >= 0 {
		d.Index = &index
	}
}

// ---- 在终端里操作 ----

var errRewindBusy = errors.New("Claude 还在跑，先中断再回退")

// waitPane：每隔一小会儿看一眼窗格，ok 了就返回那时的样子；超时返回最后一次的
func (s *Server) waitPane(name string, timeout time.Duration, ok func(pane string) bool) (string, bool) {
	deadline := time.Now().Add(timeout)
	for {
		pane, err := s.capturePane(name)
		if err != nil {
			return "", false
		}
		if ok(pane) {
			return pane, true
		}
		if time.Now().After(deadline) {
			return pane, false
		}
		time.Sleep(30 * time.Millisecond)
	}
}

// rewindOpen：网页上点了第 index 条下面的「回退」。在终端里打开回退列表，挪到那条，回车：确认框弹出来，
// 对话页上显示成卡片（lookAtPane 认出来的）。挪不到就关掉列表报错，不会停在别的消息上
func (h *chatHub) rewindOpen(name string, index int) error {
	a, ok := h.s.status.chat(name)
	if !ok {
		return errors.New("对话不在了")
	}
	if normAgent(a.Agent) != agentClaude {
		return errors.New("回退只有 Claude 的对话有，" + agentName(a.Agent) + " 的到终端里按两下 Esc")
	}
	if a.Status == "running" {
		return errRewindBusy
	}
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	rm.mu.Lock()
	h.catchUpLocked(rm, a)
	t, err := rm.targetLocked(index)
	rm.rewinding = err == nil // 挪光标的这一会儿列表一直在变，别把它推给页面
	rm.mu.Unlock()
	if err != nil {
		return err
	}
	defer func() {
		rm.mu.Lock()
		rm.rewinding = false
		rm.mu.Unlock()
		h.lookAtPane(rm, a)
	}()

	// 终端里已经开着回退界面（自己在终端里打开的、上次没关）：先关掉，从头来
	if _, ok := parseRewind(mustPane(h.s, name)); ok {
		if err := h.rewindClose(rm, name); err != nil {
			return err
		}
	}
	styled, plain, err := h.s.captureStyled(name)
	if err != nil {
		return errors.New("tmux 会话不在了")
	}
	if !inputReady(plain) {
		return errDialog
	}
	if promptText(styled) != "" {
		return errors.New("终端的输入框里有没发出去的字（有字时 Esc Esc 是清空它），先发掉或者清掉再回退")
	}
	if d := time.Until(rm.lastEsc.Add(escPair)); d > 0 { // 刚按过 Esc（中断），隔开，别和下面两下连成三下
		time.Sleep(d)
	}
	if err := h.esc(rm, name); err != nil {
		return err
	}
	time.Sleep(120 * time.Millisecond)
	if err := h.esc(rm, name); err != nil {
		return err
	}
	pane, ok := h.s.waitPane(name, 2*time.Second, func(p string) bool { _, ok := parseRewindList(p); return ok })
	if !ok {
		if !inputReady(pane) {
			_ = h.rewindClose(rm, name)
		}
		return errors.New("终端里没打开回退列表（Esc Esc 没反应）。到终端里看一眼")
	}
	list, _ := parseRewindList(pane)

	// 从最底下往上一条一条挪，挪一下看一眼光标停在哪条
	found, seen := false, 0
	for step := 0; step < 1000 && !found; step++ {
		if err := h.s.keys(name, "Up"); err != nil {
			return err
		}
		before := list.block
		pane, moved := h.s.waitPane(name, 700*time.Millisecond, func(p string) bool {
			l, ok := parseRewindList(p)
			return !ok || l.block != before
		})
		l, ok := parseRewindList(pane)
		if !ok {
			return errors.New("回退列表自己关掉了。到终端里看一眼")
		}
		if !moved { // 到顶了
			break
		}
		list = l
		if shownAs(l.cursor, t.first, t.single) {
			if seen++; seen == t.nth {
				found = true
			}
		}
	}
	if !found {
		_ = h.rewindClose(rm, name)
		return errors.New("终端的回退列表里没有这条消息（上次压缩之前的不列）。到终端里按 Esc Esc 看看")
	}
	t.changes = list.changes
	if err := h.s.keys(name, "Enter"); err != nil {
		return err
	}
	pane, ok = h.s.waitPane(name, 2*time.Second, func(p string) bool { _, ok := parseRewindConfirm(p); return ok })
	if !ok {
		_ = h.rewindClose(rm, name)
		return errors.New("回车以后终端里没出确认框。到终端里看一眼")
	}
	d, _ := parseRewindConfirm(pane)
	if q, _, _ := strings.Cut(d.Quote, "\n"); !shownAs(q, t.first, t.single) {
		_ = h.rewindClose(rm, name)
		return errors.New("终端里选中的不是这条消息，没敢往下走。到终端里看一眼")
	}
	rm.mu.Lock()
	rm.rewindAt = &t
	rm.mu.Unlock()
	return nil
}

func mustPane(s *Server, name string) string {
	pane, _ := s.capturePane(name)
	return pane
}

// rewindClose：关掉回退界面（确认框按 Esc 退回列表，列表再按 Esc 关掉）。一下一下按，按完看到变了再按下一下：
// 界面已经关了还按，两下 Esc 挨着就又把列表打开了
func (h *chatHub) rewindClose(rm *room, name string) error {
	for i := 0; i < 4; i++ {
		pane, err := h.s.capturePane(name)
		if err != nil {
			return errors.New("tmux 会话不在了")
		}
		d, ok := parseRewind(pane)
		if !ok {
			if inputReady(pane) {
				return nil
			}
			return errDialog
		}
		if d.Busy != "" {
			return errors.New("正在" + d.Busy + "，这会儿关不掉。等它做完")
		}
		if err := h.esc(rm, name); err != nil {
			return err
		}
		h.s.waitPane(name, time.Second, func(p string) bool { return p != pane })
	}
	return errors.New("回退界面关不掉。到终端里看一眼")
}

// rewindCancel：卡片上点了「取消」
func (h *chatHub) rewindCancel(name string) error {
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	defer h.changed(name)
	rm.mu.Lock()
	rm.rewindAt = nil
	rm.mu.Unlock()
	return h.rewindClose(rm, name)
}

// rewindChoose：确认框里选第 n 项（chooseDialog 认出是回退的确认框转过来的，sendMu 已经拿着、d 是刚看到的）。
// 挪光标再回车（「Summarize …」那两项光标到了会变成输入框，按数字不一定直接选）。返回值：恢复了对话、那条消息
// 退回了输入框又被清掉的话，是那条在会话里的下标和全文，页面放进自己的输入框
func (h *chatHub) rewindChoose(rm *room, name string, d TUIDialog, n int) (*rewound, error) {
	idx := slices.IndexFunc(d.Options, func(o DialogOption) bool { return o.N == n })
	if idx < 0 {
		return nil, errors.New("没有这一项")
	}
	kind := d.Options[idx].Kind
	if kind == "cancel" {
		rm.mu.Lock()
		rm.rewindAt = nil
		rm.mu.Unlock()
		return nil, h.rewindClose(rm, name)
	}
	if steps := idx - d.Cursor; steps != 0 {
		key := "Down"
		if steps < 0 {
			key, steps = "Up", -steps
		}
		if err := h.s.keys(name, slices.Repeat([]string{key}, steps)...); err != nil {
			return nil, err
		}
		_, ok := h.s.waitPane(name, time.Second, func(p string) bool {
			d2, ok := parseRewindConfirm(p)
			return ok && d2.ID == d.ID && d2.Cursor < len(d2.Options) && d2.Options[d2.Cursor].N == n
		})
		if !ok {
			return nil, errors.New("终端里的光标没挪到那一项，没敢回车。到终端里选一下")
		}
	}

	// 要回退的是哪条：网页上点的（引用对得上），不然按引用的字找最近那条
	rm.mu.Lock()
	index := -1
	text := ""
	if t := rm.rewindAt; t != nil {
		if q, _, _ := strings.Cut(d.Quote, "\n"); shownAs(q, t.first, t.single) {
			index, text = t.index, t.text
		}
	}
	if index < 0 {
		if index = rm.targetByQuote(d.Quote); index >= 0 {
			text, _, _ = promptLine(rm.entries[index-rm.base])
		}
	}
	rm.rewindAt = nil
	rm.mu.Unlock()

	if err := h.s.keys(name, "Enter"); err != nil {
		return nil, err
	}
	// 压缩要等模型写摘要（几秒到几十秒），不占着打字的锁干等：后台等它做完再收尾
	if kind == "summarize-from" || kind == "summarize-to" {
		go h.afterSummarize(rm, name, kind, index, text)
		return nil, nil
	}
	if _, ok := h.s.waitPane(name, 3*time.Second, func(p string) bool { return inputReady(p) }); !ok {
		return nil, errors.New("回车按了，但终端里的回退界面还在。到终端里看一眼")
	}
	return h.afterRewind(rm, name, kind, index, text)
}

// rewound：恢复了对话，那条消息从终端输入框里拿了出来，交给页面的输入框
type rewound struct {
	Index int    `json:"index"`
	Text  string `json:"text"`
}

// afterRewind：回退做完了（输入框回来了）。恢复了对话的：页面上从那条起的都去掉；
// 退回终端输入框的那条清掉（不然网页上再发的话会接在它后面），交给页面的输入框。不知道是哪条的不清，留在终端里
func (h *chatHub) afterRewind(rm *room, name, kind string, index int, text string) (*rewound, error) {
	if !restoresConversation(kind) {
		h.changed(name)
		return nil, nil
	}
	if a, ok := h.s.status.chat(name); ok && index >= 0 {
		rm.mu.Lock()
		h.catchUpLocked(rm, a)
		rm.cutLocked(index)
		rm.broadcastLocked(h.snapshotLocked(rm, a))
		rm.mu.Unlock()
	}
	if index < 0 {
		return nil, nil
	}
	cleared, err := h.clearRestored(rm, name)
	if err != nil || !cleared {
		return nil, err
	}
	return &rewound{Index: index, Text: text}, nil
}

// afterSummarize：等压缩做完（确认框没了、输入框回来了），再像别的回退一样收尾。结果推给所有开着的页面
func (h *chatHub) afterSummarize(rm *room, name, kind string, index int, text string) {
	h.changed(name)
	if _, ok := h.s.waitPane(name, 5*time.Minute, func(p string) bool { return inputReady(p) }); !ok {
		return
	}
	rm.sendMu.Lock()
	r, err := h.afterRewind(rm, name, kind, index, text)
	rm.sendMu.Unlock()
	rm.mu.Lock()
	defer rm.mu.Unlock()
	switch {
	case err != nil:
		rm.broadcastLocked(map[string]string{"type": "error", "message": err.Error()})
	case r != nil:
		rm.broadcastLocked(map[string]any{"type": "rewound", "index": r.Index, "text": r.Text})
	}
}
