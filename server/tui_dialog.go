package main

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// 终端里的对话框：TUI 自己弹的选择列表 —— 没挂 hooks 的 claude 要批准工具、终端页开着时来的请求、
// rcweb 重启前挂着的请求、/model 这类选择列表。网页上以前只能提示「去终端处理」；这里把它从窗格里认出来
// （标题、正文、问句、编号的选项、光标在哪一项），对话页显示成一张卡，点哪一项就在终端里把光标挪过去回车。
//
// 超时自动同意：权限确认（问句是 "Do you want to …?"、第一项是 Yes）等够了时间没人处理，就替你选 Yes。
// 挂着 hooks 的那条路（网页上的权限卡片，见 chat.go 的 permission）也一样，到点回「允许」。
// 提问（AskUserQuestion）、审批计划、/model 这类列表不会自动选。时间在 设置 → 对话 里改，0 = 关掉。
// 切模型 / effort 前问的「Switch model?」不等，一弹就替你选是（switch_confirm.go）

type TUIDialog struct {
	ID       string         `json:"id"` // 内容的指纹（不含光标位置）：对话框变了就是另一个
	Title    string         `json:"title,omitempty"`
	Body     string         `json:"body,omitempty"`
	Question string         `json:"question,omitempty"`
	Options  []DialogOption `json:"options"`
	Cursor   int            `json:"cursor"` // 光标（❯）在第几项（下标）
	Hint     string         `json:"hint,omitempty"`
	Approve  int            `json:"approve,omitempty"` // 是权限确认的话，「同意」是几号；0 = 不是
	AutoAt   int64          `json:"autoAt,omitempty"`  // 到这个时刻（毫秒）还没人处理就自动同意；0 = 不会

	// 回退（见 rewind.go）：rewind 是确认框，rewind-list 是回退列表；空的是普通的选择列表
	Kind    string `json:"kind,omitempty"`
	Quote   string `json:"quote,omitempty"`   // 要回退到的那条消息（终端里引用的第一行）
	Ago     string `json:"ago,omitempty"`     // 它是多久以前发的（终端里的原话：48s ago）
	Changes string `json:"changes,omitempty"` // 这条之后改过的代码（a.txt +1 -1、No code changes）
	Busy    string `json:"busy,omitempty"`    // 选了压缩，正在做（Summarizing…）
	Index   *int   `json:"index,omitempty"`   // 那条在会话里的下标；认不出是哪条时没有
}

type DialogOption struct {
	N     int    `json:"n"`
	Label string `json:"label"`
	Desc  string `json:"desc,omitempty"` // 折到下一行的字、选项的说明
	Kind  string `json:"kind,omitempty"` // 回退确认框里的选项：both | conversation | code | summarize-from | summarize-to | cancel
	Key   string `json:"-"`              // 行内快捷键弹窗（如 OMP `[y] Approve [n] Deny`）对应的按键
}

// 选项：「 ❯ 1. Yes」「   2. No」。光标（❯ 加一个空格）占掉两格缩进，所以数字都在同一列
var (
	dialogOptRe  = regexp.MustCompile(`^(\s*)(❯\s)?(\d{1,2})\.\s+(\S.*)$`)
	dialogBarRe  = regexp.MustCompile(`^\s*│ ?`)
	dialogRuleRe = regexp.MustCompile(`^\s*[─╌━┄-]{10,}\s*$`)
	// 对话框的顶：一道横线，新样式的框（Switch model? 这些）是一排 ▔
	dialogTopRe = regexp.MustCompile(`^(─{10,}|▔{10,})\s*$`)
)

const (
	dialogHistory  = 600 // 对话框比一屏高时上半截在滚动历史里：往上最多找这么多行
	dialogBodyMax  = 300 // 正文最多留多少行（留后面的：离问句近的最要紧）
	dialogLookBack = 60  // 光标那一项只会在最下面这么多行里
)

// parseDialog 从窗格的文字里认出最下面那个选择列表。认不出来（没有带光标的编号选项、编号不是从 1 连着的）是 false。
// 调用的人先确认过输入框不在（inputReady）：平时对话内容里也可能有长得像选项的字
func parseDialog(text string) (TUIDialog, bool) {
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t\r")
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	type opt struct {
		n, col int
		cursor bool
		label  string
	}
	at := func(i int) (opt, bool) {
		m := dialogOptRe.FindStringSubmatch(lines[i])
		if m == nil {
			return opt{}, false
		}
		n, _ := strconv.Atoi(m[3])
		return opt{n: n, col: len([]rune(m[1] + m[2])), cursor: m[2] != "", label: strings.TrimSpace(m[4])}, true
	}
	indent := func(s string) int { return len([]rune(s)) - len([]rune(strings.TrimLeft(s, " "))) }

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
	c, _ := at(cur)
	// 往上、往下把整个列表收齐：数字在同一列、一个接一个的是选项，缩进更深的是上一项折下来的字 / 说明
	first, want := cur, c.n-1
	for i := cur - 1; i >= 0 && lines[i] != "" && want >= 1; i-- {
		if o, ok := at(i); ok && o.col == c.col && !o.cursor {
			if o.n != want {
				break
			}
			first, want = i, want-1
		} else if indent(lines[i]) <= c.col {
			break
		}
	}
	last, want := cur, c.n+1
	for i := cur + 1; i < len(lines) && lines[i] != ""; i++ {
		if o, ok := at(i); ok && o.col == c.col && !o.cursor {
			if o.n != want {
				break
			}
			want++
		} else if indent(lines[i]) <= c.col {
			break
		}
		last = i
	}
	d := TUIDialog{}
	for i := first; i <= last; i++ {
		if o, ok := at(i); ok && o.col == c.col {
			if o.cursor {
				d.Cursor = len(d.Options)
			}
			d.Options = append(d.Options, DialogOption{N: o.n, Label: o.label})
		}
	}
	if len(d.Options) == 0 || d.Options[0].N != 1 {
		return TUIDialog{}, false
	}

	// 问句：选项上面紧挨着的那一小段（中间可以空一两行）
	q := first - 1
	for q >= 0 && lines[q] == "" && first-q <= 2 {
		q--
	}
	qEnd := q
	for q >= 0 && lines[q] != "" && qEnd-q < 4 && !dialogRuleRe.MatchString(lines[q]) && !dialogBarRe.MatchString(lines[q]) && !dialogTopRe.MatchString(lines[q]) {
		q--
	}
	// 紧凑的框（2.1.352 起的「Switch model?」这些，窄一点的窗格里也会这样）：标题、正文、问句之间没有空行，
	// 一路收到了框顶那道线。线下面第一行是标题，不算进问句：不然标题是空的，switchYes 认不出，切模型一直等人点
	if q >= 0 && dialogTopRe.MatchString(lines[q]) && qEnd > q+1 {
		q++
	}
	var qs []string
	for i := q + 1; i <= qEnd; i++ {
		qs = append(qs, strings.TrimSpace(lines[i]))
	}
	d.Question = strings.Join(qs, " ")

	// 往上到那道横线是对话框的顶：线下面第一行是标题，再往下到问句之前是正文
	top := -1
	for i := q; i >= 0 && i >= q-dialogHistory; i-- {
		if dialogTopRe.MatchString(lines[i]) {
			top = i
			break
		}
	}
	// 选项下面缩进更深的行：上一行写到了窗格边上（下一个词放不下）的是折下来的，接回去；不然是这一项的说明。
	// 窗格多宽看顶上那道线（它是通栏的）
	width := 0
	if top >= 0 {
		width = cellWidth(lines[top])
	}
	for i, k, prev := first, -1, ""; i <= last; i++ {
		if o, ok := at(i); ok && o.col == c.col {
			k, prev = k+1, lines[i]
			continue
		}
		o, more := &d.Options[k], strings.TrimSpace(lines[i])
		word, _, _ := strings.Cut(more, " ")
		switch room := width - cellWidth(prev); {
		case width > 0 && o.Desc == "" && room <= 0: // 写满了，词中间硬折的
			o.Label += more
		case width > 0 && o.Desc == "" && room < cellWidth(word)+1:
			o.Label += " " + more
		default:
			o.Desc = strings.TrimSpace(o.Desc + " " + more)
		}
		prev = lines[i]
	}

	from := top + 1
	if top < 0 { // 顶不在取到的范围里：只留问句上面的一小段
		from = max(0, q-40)
	}
	for from <= q && lines[from] == "" {
		from++
	}
	if top >= 0 && from <= q {
		d.Title = strings.TrimSpace(lines[from])
		from++
	}
	d.Body = dialogBody(lines[from:max(from, q+1)])

	for i := last + 1; i < len(lines); i++ {
		if lines[i] != "" {
			d.Hint = strings.TrimSpace(lines[i])
			break
		}
	}
	if strings.HasPrefix(d.Question, "Do you want to ") && len(d.Options) >= 2 && d.Options[0].Label == "Yes" {
		d.Approve = d.Options[0].N
	}
	sum := sha1.New()
	fmt.Fprintf(sum, "%s\x00%s\x00%s", d.Title, d.Question, d.Body)
	for _, o := range d.Options {
		fmt.Fprintf(sum, "\x00%d.%s", o.N, o.Label)
	}
	d.ID = hex.EncodeToString(sum.Sum(nil))[:12]
	return d, true
}

// cellWidth：这一行在终端里占几格（中日韩文字、全角符号算两格，够用就行）
func cellWidth(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x1100 && (r <= 0x115f || (r >= 0x2e80 && r <= 0xa4cf) || (r >= 0xac00 && r <= 0xd7a3) || (r >= 0xf900 && r <= 0xfaff) || (r >= 0xfe30 && r <= 0xfe4f) || (r >= 0xff00 && r <= 0xff60) || (r >= 0xffe0 && r <= 0xffe6)) {
			n++
		}
		n++
	}
	return n
}

// dialogBody 收拾正文：去掉左边那道竖线和公共的缩进，分隔用的虚线换成空行，首尾的空行、连着的空行并掉；太长留后面的
func dialogBody(src []string) string {
	lines := make([]string, len(src))
	for i, l := range src {
		if !dialogRuleRe.MatchString(l) {
			lines[i] = l
		}
	}
	margin := -1
	for _, l := range lines {
		if l == "" || dialogBarRe.MatchString(l) {
			continue
		}
		if n := len(l) - len(strings.TrimLeft(l, " ")); margin < 0 || n < margin {
			margin = n
		}
	}
	var out []string
	for _, l := range lines {
		if loc := dialogBarRe.FindStringIndex(l); loc != nil {
			l = l[loc[1]:]
		} else if l != "" {
			l = l[margin:]
		}
		if l == "" && (len(out) == 0 || out[len(out)-1] == "") {
			continue
		}
		out = append(out, l)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if cut := len(out) - dialogBodyMax; cut > 0 {
		out = append([]string{fmt.Sprintf("…（前面还有 %d 行，到终端里看）", cut)}, out[cut:]...)
	}
	return strings.Join(out, "\n")
}

// readDialog 看一眼终端：弹着认得出来的选择列表就返回它。输入框在（没弹框）、认不出来都是 false
func (s *Server) readDialog(name string) (TUIDialog, bool) {
	pane, err := s.capturePane(name)
	if err != nil {
		return TUIDialog{}, false
	}
	if s.chats != nil {
		switch s.chats.agentOf(name) {
		case agentCodex:
			if _, d := codexScreen(pane); d != nil {
				return *d, true
			}
			return TUIDialog{}, false
		case agentAgy:
			if _, d := agyScreen(pane); d != nil {
				return *d, true
			}
			return TUIDialog{}, false
		case agentOmp:
			if _, d := ompScreen(pane); d != nil {
				return *d, true
			}
			return TUIDialog{}, false
		case agentOpencode:
			if _, d := opencodeScreen(pane); d != nil {
				return *d, true
			}
			return TUIDialog{}, false
		}
	}
	if inputReady(pane) {
		return TUIDialog{}, false
	}
	return s.dialogOf(name, pane)
}

// dialogOf：已经知道输入框不在了，pane 是那时窗格里看得见的部分。回退界面（rewind.go）只看这部分；
// 别的连滚动历史一起取，对话框比一屏高也能拿到标题和正文
func (s *Server) dialogOf(name, pane string) (TUIDialog, bool) {
	if d, ok := parseRewind(pane); ok {
		return d, true
	}
	if _, ok := s.orca.term(name); ok {
		return parseDialog(pane) // Orca 的只抓得到这一屏，没有滚动历史
	}
	out, err := s.tmux("capture-pane", "-p", "-S", "-"+strconv.Itoa(dialogHistory), "-t", s.tmuxTarget(name)).Output()
	if err != nil {
		return TUIDialog{}, false
	}
	return parseDialog(string(out))
}

// ---- 在网页上选 ----

// chooseDialog：把终端里的光标挪到第 n 项再回车。id 是页面上看到的那个对话框：终端里已经换了一个就不按。
// 回退的确认框另有一套（rewind.go），恢复了对话的话返回退回来的那条消息
func (h *chatHub) chooseDialog(name, id string, n int) (*rewound, error) {
	rm := h.room(name)
	rm.sendMu.Lock()
	defer rm.sendMu.Unlock()
	d, ok := h.s.readDialog(name)
	if !ok {
		return nil, errors.New("终端里的对话框已经不在了")
	}
	if d.ID != id {
		return nil, errors.New("终端里的对话框变了，看清楚新的再选")
	}
	switch d.Kind {
	case "rewind":
		return h.rewindChoose(rm, name, d, n)
	case "rewind-list":
		return nil, errors.New("回退列表里选消息：在对话里那条消息下面点「回退」，或者到终端里选")
	case agySubKind:
		return nil, h.chooseAgySub(name, d, n)
	case opencodeHorizKind:
		return nil, h.chooseOpencodeHoriz(name, d, n)
	case ompInlineKind:
		return nil, h.chooseOmpInline(name, d, n)
	}
	return nil, h.chooseOption(name, id, d, n)
}

func (h *chatHub) chooseOption(name, id string, d TUIDialog, n int) error {
	idx := -1
	for i, o := range d.Options {
		if o.N == n {
			idx = i
		}
	}
	if idx < 0 {
		return errors.New("没有这一项")
	}
	if steps := idx - d.Cursor; steps != 0 {
		key := "Down"
		if steps < 0 {
			key, steps = "Up", -steps
		}
		if err := h.s.keys(name, slices.Repeat([]string{key}, steps)...); err != nil {
			return err
		}
		// 光标确实到了那一项才回车：按键丢了、列表不是照预想的挪的，都不能按
		moved := false
		for i := 0; i < 12 && !moved; i++ {
			time.Sleep(80 * time.Millisecond)
			d2, ok := h.s.readDialog(name)
			moved = ok && d2.Cursor == idx && d2.Title == d.Title && d2.Question == d.Question && len(d2.Options) == len(d.Options)
		}
		if !moved {
			return errors.New("终端里的光标没挪到那一项，没敢回车。到终端里选一下")
		}
	}
	if err := h.s.keys(name, "Enter"); err != nil {
		return err
	}
	for i := 0; i < 20; i++ {
		time.Sleep(100 * time.Millisecond)
		if d2, ok := h.s.readDialog(name); !ok || d2.ID != id {
			h.changed(name)
			return nil
		}
	}
	return errors.New("回车按了，但终端里的对话框还在。到终端里看一眼")
}

// ---- 超时自动同意 ----

const defaultAutoApproveSecs = 60

// defaultAutoApprove：没设过时等多少秒。节点上默认不自动同意：那是自己的电脑，要开得在设置里明着开
func (s *Server) defaultAutoApprove() int {
	if s.cfg.Hub != "" {
		return 0
	}
	return defaultAutoApproveSecs
}

// autoApprove：权限确认等多久没人处理就自动同意；0 = 不自动
func (s *Server) autoApprove() time.Duration {
	secs := s.defaultAutoApprove()
	if v := s.settings.get().AutoApproveSecs; v != nil {
		secs = *v
	}
	if secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// dialogWatch：终端里的一个对话框从什么时候开始等的
type dialogWatch struct {
	id    string
	since time.Time
	held  bool // 页面上点了「先别自动同意」
}

// trackDialog 记这个对话框等了多久，算出什么时候自动同意（写进 d.AutoAt）。d == nil：对话框没了。
// 终端页在前台开着时不数：有人正在终端里看着它，等他走了重新数
func (h *chatHub) trackDialog(name string, d *TUIDialog) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if d == nil {
		delete(h.dialogs, name)
		return
	}
	w := h.dialogs[name]
	if w == nil || w.id != d.ID {
		w = &dialogWatch{id: d.ID, since: time.Now()}
		h.dialogs[name] = w
	}
	if h.termVis[name] > 0 {
		w.since = time.Now()
		return
	}
	if auto := h.s.autoApprove(); auto > 0 && d.Approve > 0 && !w.held {
		d.AutoAt = w.since.Add(auto).UnixMilli()
	}
}

// hold：页面上点了「先别自动同意」。id 是终端对话框的，或者网页权限卡片的
func (h *chatHub) hold(name, id string) {
	h.mu.Lock()
	if w := h.dialogs[name]; w != nil && w.id == id {
		w.held = true
	}
	rm := h.rooms[name]
	h.mu.Unlock()
	if rm == nil {
		return
	}
	rm.mu.Lock()
	for _, p := range rm.pending {
		if p.ID == id {
			select {
			case <-p.hold:
			default:
				close(p.hold)
			}
		}
	}
	rm.mu.Unlock()
	h.changed(name)
}

// 卡片答掉以后，终端里那个一样的框最多再等这么久：决定要经 hook 的 curl 送回去，claude 收到了才关。
// 过了还在就是没送到（hook 超时了、curl 没了），照常显示出来让人处理
const settleGrace = 3 * time.Second

// onCard：终端里现在这个框（id 是它的指纹，认不出来的是空的）是不是网页上那张权限卡片的另一半 ——
// 卡片还挂着（hook 在等），或者刚在卡片上答掉、终端里的还没来得及关。是的话页面上不提它，也不替它数自动同意：
// 在卡片上答，它自己就关（不为了问这个去建一间屋子）
func (h *chatHub) onCard(name, id string) bool {
	h.mu.Lock()
	rm := h.rooms[name]
	h.mu.Unlock()
	if rm == nil {
		return false
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	return rm.onCardLocked(id)
}

func (rm *room) onCardLocked(id string) bool {
	if len(rm.pending) > 0 {
		if id != "" {
			rm.twin = id // 记下来：卡片答掉以后看到的还是它，就是还没关
		}
		return true
	}
	if rm.settled.IsZero() {
		return false
	}
	// 刚答掉：还是那个框（卡片挂着时没来得及看的话，这一小段里的都算）。换了一个就是新弹的，不等
	if time.Since(rm.settled) < settleGrace && (id == "" || rm.twin == "" || id == rm.twin) {
		return true
	}
	rm.twin, rm.settled = "", time.Time{}
	return false
}

func (h *chatHub) watching(name string) bool {
	h.mu.Lock()
	rm := h.rooms[name]
	h.mu.Unlock()
	if rm == nil {
		return false
	}
	rm.mu.Lock()
	active := rm.stop != nil
	rm.mu.Unlock()
	return active
}

// watchDialogs：没人开着对话页也得数着 —— 终端里等着的权限确认到点了替你选 Yes。
// 只碰标着「等你回答」的对话（claude 自己说它在等），加上已经在数的（看它还在不在）。
// 切模型 / effort 的确认框不标「等你回答」，每个对话都看一眼
func (h *chatHub) watchDialogs() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for tick := 0; ; tick++ {
		<-t.C
		chats := h.s.status.chats()
		h.mu.Lock()
		tracked := make(map[string]bool, len(h.dialogs))
		for name := range h.dialogs {
			if _, ok := chats[name]; !ok {
				delete(h.dialogs, name) // 对话没了
				continue
			}
			tracked[name] = true
		}
		h.mu.Unlock()
		if tick%3 == 0 {
			for name, a := range chats {
				if normAgent(a.Agent) == agentClaude {
					h.watchSwitch(name)
				}
			}
		}
		auto := h.s.autoApprove()
		if auto == 0 {
			continue
		}
		// 没人开着对话页时 watchTmux 15 秒才扫一次，开启自动同意时加快重扫正在跑的扫态对话（3/5/15s 档位及时生效）
		rescanEvery := 3
		if auto <= 15*time.Second {
			rescanEvery = 2
		}
		for name, a := range chats {
			if a.Status == "waiting" || tracked[name] {
				h.autoApproveDialog(name)
				continue
			}
			if tick%rescanEvery == 0 && a.Scanned && a.Asleep == 0 && a.Status == "running" && !h.watching(name) {
				h.s.rescan(name)
				if fresh, ok := h.s.status.chat(name); ok && fresh.Status == "waiting" {
					h.autoApproveDialog(name)
				}
			}
		}
	}
}

func (h *chatHub) autoApproveDialog(name string) {
	d, ok := h.s.readDialog(name)
	// 网页上有卡片（hook 在等）、或者刚在卡片上答掉：那条路自己数，这里不管，免得同一个请求按两次
	if !ok || h.onCard(name, d.ID) {
		h.trackDialog(name, nil)
		return
	}
	h.trackDialog(name, &d)
	if d.AutoAt == 0 || time.Now().UnixMilli() < d.AutoAt {
		return
	}
	// 到点了。按之前再确认一遍 claude 自己也说在等（没挂 hooks 的重新读一次它记的状态）
	h.s.rescan(name)
	if a, ok := h.s.status.chat(name); !ok || a.Status != "waiting" {
		return
	}
	if _, err := h.chooseDialog(name, d.ID, d.Approve); err != nil {
		log.Printf("超时自动同意 %s 没按成: %v", name, err)
		return
	}
	h.trackDialog(name, nil)
	what := d.Title
	if what == "" {
		what = d.Question
	}
	h.autoApproved(name, what, oneLine(d.Body, 160))
}

// autoApproved：记一笔（日志、开着的对话页、通知），事后查得到替你同意了什么
func (h *chatHub) autoApproved(name, what, detail string) {
	secs := int(h.s.autoApprove() / time.Second)
	log.Printf("超时自动同意 %s：%s %s", name, what, detail)
	h.mu.Lock()
	rm := h.rooms[name]
	h.mu.Unlock()
	if rm != nil {
		rm.mu.Lock()
		rm.broadcastLocked(map[string]string{"type": "notice", "message": fmt.Sprintf("%d 秒没人处理，已自动同意：%s", secs, what)})
		rm.mu.Unlock()
	}
	h.s.status.note(name, Notice{Kind: "waiting", Title: fmt.Sprintf("%d 秒没人处理，已自动同意", secs), Body: strings.TrimSpace(what + "\n" + detail)})
}

// GET /api/chat/auto-approve：等多少秒自动同意（0 = 不自动）
func (s *Server) handleAutoApprove(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]int{"secs": int(s.autoApprove() / time.Second), "defaultSecs": s.defaultAutoApprove()})
}

func (s *Server) handleAutoApproveSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Secs *int `json:"secs"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil || body.Secs == nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	secs := *body.Secs
	if secs < 0 || secs > 24*3600 {
		writeErr(w, http.StatusBadRequest, "秒数不对")
		return
	}
	if err := s.settings.update(func(v *Settings) { v.AutoApproveSecs = &secs }); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.handleAutoApprove(w, r)
}
