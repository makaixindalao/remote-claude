package main

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Orca（github.com/stablyai/orca）：管一堆 coding agent 的桌面应用，终端由它自己的 daemon 托管，不是 tmux。
// rcweb 把 Orca 里的终端当成另一种「tmux 会话」接进来：会话列表、对话页、状态、对话框、回退、网页终端都照旧，
// 只是底下那几个动作（列出、抓屏、打字、按键、关闭、新建）换成调 Orca 的接口。
//
//	连接   Orca 开着时在 <数据目录>/orca-runtime.json 里写着本地 socket 和 token（文件只有本用户能读）。
//	       一个请求一行 JSON {id, authToken, method, params}，回一行（之前可能夹着 {"_keepalive":true}）。
//	       orca 命令行走的就是这条路；不用命令行是因为它一次要 130ms，发消息时每 200ms 抓一次屏跟不上
//	列出   terminal.list；每个终端的进程号问一次 terminal.inspectProcess（shellPid：PTY 里的第一个进程）。
//	       只收里面跑着 claude / codex / grok 的（顺着进程认，和 tmux 一样），加上 rcweb 自己在 Orca 里开的
//	名字   rcweb 开的用 rcweb 定的名字（cc-<目录>-<ID>，和 tmux 的一样），别的叫 orca-<PTY 编号>。
//	       终端句柄（handle）Orca 一重启就换，PTY 编号（ptyId）不换（终端在 daemon 里）：名字按 ptyId 记
//	       （orca-names.json），句柄每次列出时重新对上
//	抓屏   terminal.read 的 screen：只有纯文字没有颜色，分不出输入框里是真打了字还是淡色的提示，
//	       所以 Orca 的会话一律当输入框是空的（captureStyled 给空的带色屏）。输入框里的字 Orca 另外给（draft，
//	       淡色的提示也算在里面）：claude 猜的下一句靠它加上「之后有没有人输入过」认（chat.go 的 orcaSuggestion）
//	打字   terminal.send 原样写进 PTY：粘贴自己包一层括号粘贴，按键按 tmux 的键名换成字节
//	新建   新建对话时 Orca 开着就开在 Orca 里（createSession）：开在包含那个目录的 Orca 工作区里，
//	       没有就先把仓库（不在 git 里就是那个目录）加进 Orca。命令写进脚本，终端里只敲一句 exec sh <脚本>：
//	       agent 退出时终端跟着结束，和 tmux 一样（不然会落回 shell，网页上再发的话就当命令执行了）
//	不碰   自动关闭、归档、休眠都跳过 Orca 的终端（那是 Orca 里的标签页）；页面上手动关闭照样关
//	对话   Orca 自己的聊天标签页（底下是 stream-json 的 claude，没有终端）也接进来，见 orca_chat.go

const (
	orcaTTL   = time.Second     // 终端列表多久重新问一次
	orcaGrace = 2 * time.Minute // 连不上 Orca（比如它在重启）多久以内还当终端都在：别一下把对话状态清掉
	orcaFresh = 15 * time.Second
)

type orcaHub struct {
	dir string // Orca 的数据目录（orca-runtime.json 在这儿）；空 = 不接 Orca

	fetchMu sync.Mutex // 同一时间只问一遍列表

	mu    sync.Mutex
	at    time.Time // 上次问列表的时间
	okAt  time.Time // 上次问到的时间
	down  time.Time // Orca 没开：这之前别再试
	terms map[string]*orcaTerm
	pids  map[string]int       // 句柄/化身 → shellPid（一个 PTY 的进程不会变，问一次就够）
	fresh map[string]time.Time // 刚开的：列表里一时还没有也先留着

	names    *orcaNames
	pidStore *orcaPids

	// Orca 的对话（orca_chat.go）：claude 的配置目录（认进程要读它的 sessions/<pid>.json），
	// 下面这几个只在 fetch 里用（fetchMu 管着）
	claudeDir func() string
	chats     map[string]*orcaChatMeta // Orca 会话 ID →
	wts       map[string]string        // 这台机器上的工作区：ID → 路径
	wtsAt     time.Time
	chatsErr  string // 上次问对话出的错（同样的错只记一次日志）
}

// orcaTerm：接进来的一个 Orca 终端，或者一个 Orca 对话（Chat 不空，见 orca_chat.go）
type orcaTerm struct {
	Name, Handle, PtyID, Incarnation string
	Path, Title, Agent               string
	Output                           int64 // 最后一次有输出（毫秒）
	pid                              int   // shellPid；对话是 claude 进程本身（没在跑是 0）
	ours                             bool  // rcweb 开的

	// Orca 对话：Orca 的会话 ID、对应的 claude 会话 ID，Orca 那边现在的模型 / effort / 权限（rcweb 的叫法）和问到它们的时间
	Chat, SessionID     string
	Model, Effort, Mode string
	SettingsAt          int64
	Background          bool   // Orca 说这一轮完了、后台还有活（orca_chat.go 的 orcaBackground）
	Lead                string // Orca 说的主代理状态：working / blocked（等批准）/ waiting（等回答）/ done；没报是空的
}

func orcaDataDir() string {
	if d := os.Getenv("RCWEB_ORCA_DIR"); d != "" {
		if d == "off" {
			return ""
		}
		return d
	}
	home, _ := os.UserHomeDir()
	return defaultOrcaDir(home)
}

// orcaConn：和 Orca 的一条连接（unix socket，或者 Windows 的命名管道）
type orcaConn interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
}

func newOrcaHub(dir string) *orcaHub {
	sd := stateDir()
	return &orcaHub{dir: dir, terms: map[string]*orcaTerm{}, pids: map[string]int{}, fresh: map[string]time.Time{},
		names:    loadOrcaNames(filepath.Join(sd, "orca-names.json")),
		pidStore: loadOrcaPids(filepath.Join(sd, "orca-pids.json"))}
}

// ---- 连接 ----

var errOrcaDown = errors.New("Orca 没开着")

type orcaError struct{ Code, Message string }

func (e *orcaError) Error() string { return "Orca: " + cmp.Or(e.Message, e.Code) }

// call 调一个接口，result 是返回的 result 部分
func (o *orcaHub) call(method string, params, result any, timeout time.Duration) error {
	if o == nil || o.dir == "" {
		return errOrcaDown
	}
	data, err := os.ReadFile(filepath.Join(o.dir, "orca-runtime.json"))
	if err != nil {
		return errOrcaDown
	}
	var meta struct {
		Transports []struct{ Kind, Endpoint string } `json:"transports"`
		AuthToken  string                            `json:"authToken"`
		Pid        int                               `json:"pid"`
	}
	if json.Unmarshal(data, &meta) != nil || meta.AuthToken == "" {
		return errOrcaDown
	}
	ep := ""
	for _, t := range meta.Transports {
		if t.Kind == orcaTransport {
			ep = t.Endpoint
		}
	}
	if ep == "" {
		return errOrcaDown
	}
	conn, err := dialOrca(ep, meta.Pid, 2*time.Second) // 对面是不是真的 Orca 在里面核对，token 不往别处送
	if err != nil {
		return errOrcaDown
	}
	defer conn.Close()
	if conn.SetDeadline(time.Now().Add(timeout)) != nil {
		t := time.AfterFunc(timeout, func() { _ = conn.Close() })
		defer t.Stop()
	}
	req, err := json.Marshal(map[string]any{"id": newID(), "authToken": meta.AuthToken, "method": method, "params": params})
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return fmt.Errorf("Orca %s: %v", method, err)
	}
	rd := bufio.NewReaderSize(conn, 64<<10)
	for {
		line, err := rd.ReadBytes('\n')
		if err != nil {
			return fmt.Errorf("Orca %s: %v", method, err)
		}
		if line = bytes.TrimSpace(line); len(line) == 0 {
			continue
		}
		var resp struct {
			Keepalive bool            `json:"_keepalive"`
			OK        bool            `json:"ok"`
			Result    json.RawMessage `json:"result"`
			Error     *orcaError      `json:"error"`
		}
		if err := json.Unmarshal(line, &resp); err != nil {
			return fmt.Errorf("Orca %s: 回的不是 JSON", method)
		}
		if resp.Keepalive {
			continue
		}
		if !resp.OK {
			if resp.Error == nil {
				resp.Error = &orcaError{Code: "unknown"}
			}
			return resp.Error
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(resp.Result, result)
	}
}

// up：Orca 开着（最近问得到）。新建对话时看它决定开在哪儿
func (o *orcaHub) up() bool {
	if o == nil || o.dir == "" {
		return false
	}
	o.list()
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.okAt.Equal(o.at) && !o.at.IsZero()
}

// ---- 列出 ----

// list：接进来的 Orca 终端（会话名 →）。过了 orcaTTL 才重新问
func (o *orcaHub) list() map[string]*orcaTerm {
	if o == nil || o.dir == "" {
		return nil
	}
	stale := func() bool { return time.Since(o.at) >= orcaTTL && time.Now().After(o.down) }
	o.mu.Lock()
	if !stale() {
		defer o.mu.Unlock()
		return o.terms
	}
	o.mu.Unlock()

	o.fetchMu.Lock()
	defer o.fetchMu.Unlock()
	o.mu.Lock()
	if !stale() { // 等锁的时候别人刚问过
		defer o.mu.Unlock()
		return o.terms
	}
	pids := o.pids
	o.mu.Unlock()

	terms, seen, livePty, err := o.fetch(pids)

	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	o.at = now
	if err != nil {
		if errors.Is(err, errOrcaDown) {
			o.down = now.Add(5 * time.Second)
		} else {
			log.Printf("问 Orca 的终端失败: %v", err)
		}
		if now.Sub(o.okAt) > orcaGrace {
			o.terms = map[string]*orcaTerm{}
		}
		return o.terms
	}
	o.okAt = now
	for name, at := range o.fresh {
		if now.Sub(at) > orcaFresh {
			delete(o.fresh, name)
		} else if t, ok := o.terms[name]; ok && terms[name] == nil {
			terms[name] = t
			if t.PtyID != "" {
				livePty[t.PtyID] = true
			}
		}
	}
	o.terms, o.pids = terms, seen
	o.names.prune(livePty)
	if o.pidStore != nil {
		o.pidStore.prune(livePty)
	}
	return terms
}

// fetch 问一遍 Orca 里有哪些终端。pids 是上一遍问到的进程号
func (o *orcaHub) fetch(pids map[string]int) (map[string]*orcaTerm, map[string]int, map[string]bool, error) {
	type termRow struct {
		Handle          string  `json:"handle"`
		PtyID           string  `json:"ptyId"`
		Incarnation     string  `json:"incarnationId"`
		WorktreePath    string  `json:"worktreePath"`
		TabID           string  `json:"tabId"`
		LeafID          string  `json:"leafId"`
		RecordedPaneKey string  `json:"recordedPaneKey"`
		Title           *string `json:"title"`
		Connected       bool    `json:"connected"`
		LastOutputAt    int64   `json:"lastOutputAt"`
		ExecutionHostID string  `json:"executionHostId"`
	}
	var res struct {
		Terminals []termRow `json:"terminals"`
	}
	if err := o.call("terminal.list", map[string]any{"includePreview": false, "includeVisualLayouts": false}, &res, 5*time.Second); err != nil {
		return nil, nil, nil, err
	}
	livePty := map[string]bool{}
	type pendingTerm struct {
		r   termRow
		key string
		pid int
	}
	rows := make([]pendingTerm, 0, len(res.Terminals))
	resolvedPids := map[int]bool{}
	missing := false
	for _, r := range res.Terminals {
		if r.PtyID != "" {
			livePty[r.PtyID] = true
		}
		// 别的机器上的（SSH、配对的服务器）：进程不在这台上，认不了
		if r.Handle == "" || r.PtyID == "" || !r.Connected || (r.ExecutionHostID != "" && r.ExecutionHostID != "local") {
			continue
		}
		key := r.Handle + "/" + r.Incarnation
		pid := pids[key]
		if pid > 0 && !procAlive(pid) {
			pid = 0
		}
		if pid <= 0 && o.pidStore != nil {
			pid = o.pidStore.get(r.PtyID, r.Incarnation)
		}
		if pid <= 0 {
			pid = o.shellPid(r.Handle)
		}
		if pid > 0 {
			resolvedPids[pid] = true
		} else {
			missing = true
		}
		rows = append(rows, pendingTerm{r: r, key: key, pid: pid})
	}
	// Orca 的 terminal.inspectProcess 在 agent 开着子 PTY 命令时会回 verdict=unverifiable（tty_boundary），
	// 不给 fence.shellPid；重启 rcweb 后内存缓存是空的，兜底从本机 agent 进程的环境和启动脚本里找回来
	var envByHandle, envByPane map[string]int
	if missing {
		envByHandle, envByPane = orcaEnvShellPids(resolvedPids)
	}
	terms := map[string]*orcaTerm{}
	seen := map[string]int{}
	for _, item := range rows {
		r, key, pid := item.r, item.key, item.pid
		name, ours := o.names.get(r.PtyID)
		if pid <= 0 {
			pid = envByHandle[r.Handle]
			if pid <= 0 {
				paneKey := r.RecordedPaneKey
				if paneKey == "" && r.TabID != "" && r.LeafID != "" {
					paneKey = r.TabID + ":" + r.LeafID
				}
				if paneKey != "" {
					pid = envByPane[paneKey]
				}
			}
			if pid <= 0 && ours {
				pid = orcaScriptShellPid(name)
			}
		}
		if pid <= 0 {
			continue
		}
		seen[key] = pid
		if o.pidStore != nil {
			o.pidStore.set(r.PtyID, r.Incarnation, pid)
		}
		if !ours {
			if recovered := orcaScriptName(pid); recovered != "" {
				name, ours = recovered, true
				o.names.set(r.PtyID, name)
			}
		}
		agent, apid := paneAgent(pid)
		if !ours && agent == "" {
			continue // 普通 shell：不是对话，不接
		}
		if !ours {
			name = orcaName(r.PtyID)
		}
		path := nativePath(r.WorktreePath)
		if apid > 0 {
			if cwd, err := procCwd(apid); err == nil && cwd != "" {
				path = cwd
			}
		}
		t := &orcaTerm{Name: name, Handle: r.Handle, PtyID: r.PtyID, Incarnation: r.Incarnation, Path: path,
			Agent: agent, Output: r.LastOutputAt, pid: pid, ours: ours}
		if r.Title != nil {
			t.Title = *r.Title
		}
		if old := terms[name]; old != nil && old.Output > t.Output {
			continue // 同名的两个（不该有）：留最近有输出的
		}
		terms[name] = t
	}
	// Orca 的对话：问不到（老版本的 Orca 没有这些接口、一时出错）不影响终端
	err := o.fetchChats(terms)
	if msg := fmt.Sprint(err); err != nil && msg != o.chatsErr {
		log.Printf("问 Orca 的对话失败: %v", err)
		o.chatsErr = msg
	} else if err == nil {
		o.chatsErr = ""
	}
	return terms, seen, livePty, nil
}

func (o *orcaHub) shellPid(handle string) int {
	var res struct {
		Process struct {
			Evidence struct {
				Fence struct {
					ShellPid int `json:"shellPid"`
				} `json:"fence"`
			} `json:"foregroundProcessEvidence"`
		} `json:"process"`
	}
	if err := o.call("terminal.inspectProcess", map[string]any{"terminal": handle}, &res, 3*time.Second); err != nil {
		return 0
	}
	return res.Process.Evidence.Fence.ShellPid
}

// orcaName：不是 rcweb 开的 Orca 终端叫什么。ptyId 是 <仓库>::<路径>@@<8 位十六进制>
func orcaName(ptyID string) string {
	id := ptyID
	if i := strings.LastIndex(id, "@@"); i >= 0 {
		id = id[i+2:]
	}
	if len(id) != 8 || strings.Trim(id, "0123456789abcdef") != "" {
		id = fmt.Sprintf("%08x", fnv32(ptyID))
	}
	return "orca-" + id
}

func fnv32(s string) uint32 {
	h := uint32(2166136261)
	for i := 0; i < len(s); i++ {
		h = (h ^ uint32(s[i])) * 16777619
	}
	return h
}

// term：会话名对应的 Orca 终端。不是 Orca 的（tmux 的）就是 false
func (o *orcaHub) term(name string) (*orcaTerm, bool) {
	t, ok := o.list()[name]
	return t, ok
}

// ---- 读写 ----

// screen：终端现在显示的样子（纯文字）
func (o *orcaHub) screen(t *orcaTerm) (string, error) {
	screen, _, err := o.screenDraft(t)
	return screen, err
}

// screenDraft：screen，再加上 Orca 从输入框里认出来的字（draft）。认出来的字 Orca 从屏上拿掉了，那一行只剩 ❯。
// 淡色的提示它也算进 draft（claude 猜的下一句），和真打的字分不出来；只有 Try "…" 这种它不算，留在屏上
func (o *orcaHub) screenDraft(t *orcaTerm) (screen, draft string, err error) {
	if t.Chat != "" {
		return "", "", errOrcaChat
	}
	var res struct {
		Terminal struct {
			Tail   []string `json:"tail"`
			Status string   `json:"status"`
			Draft  string   `json:"draft"`
		} `json:"terminal"`
	}
	if err := o.call("terminal.read", map[string]any{"terminal": t.Handle, "screen": true}, &res, 5*time.Second); err != nil {
		return "", "", err
	}
	if res.Terminal.Status == "exited" {
		return "", "", errors.New("Orca 的终端已经退出")
	}
	// Orca 把一些空格画成不换行空格（U+00A0）：换回来，不然按文字认的那些（输入框、状态栏、对话框）都对不上
	nbsp := func(s string) string { return strings.ReplaceAll(s, "\u00a0", " ") }
	return nbsp(strings.Join(res.Terminal.Tail, "\n")) + "\n", nbsp(res.Terminal.Draft), nil
}

// lastInput：最后一次有人往这个终端里输入（毫秒，0 = 没有过）：Orca 记的「驱动输入」，键盘、粘贴、terminal.send 都算，
// 终端自己回的查询应答不算。现问（按句柄只问这一个），不用列表里缓存的：刚打下第一个字就要分得出来。
// 老版本的 Orca 没有这项：报错
func (o *orcaHub) lastInput(t *orcaTerm) (int64, error) {
	var res struct {
		Terminals []struct {
			Handle    string `json:"handle"`
			Attention *struct {
				LastInputAt *int64 `json:"lastInputAt"`
			} `json:"attention"`
		} `json:"terminals"`
	}
	params := map[string]any{"handles": []string{t.Handle}, "includeAttention": true, "includePreview": false, "includeVisualLayouts": false}
	if err := o.call("terminal.list", params, &res, 5*time.Second); err != nil {
		return 0, err
	}
	for _, r := range res.Terminals {
		if r.Handle != t.Handle {
			continue
		}
		if r.Attention == nil {
			return 0, errors.New("Orca 没给最后输入的时间")
		}
		if r.Attention.LastInputAt == nil {
			return 0, nil
		}
		return *r.Attention.LastInputAt, nil
	}
	return 0, errors.New("Orca 里没有这个终端了")
}

// write 把这些字节原样写进终端（不带 --enter：Orca 不替它判断是不是一条提示词）
func (o *orcaHub) write(t *orcaTerm, text string) error {
	if t.Chat != "" {
		return errOrcaChat
	}
	if text == "" {
		return nil
	}
	var res struct {
		Accepted *bool `json:"accepted"`
	}
	if err := o.call("terminal.send", map[string]any{"terminal": t.Handle, "text": text}, &res, 10*time.Second); err != nil {
		return err
	}
	if res.Accepted != nil && !*res.Accepted {
		return errors.New("Orca 没收下这次输入")
	}
	return nil
}

// paste：括号粘贴，和 tmux paste-buffer -p 一样（多行原样进去，不会被当成回车）
func (o *orcaHub) paste(t *orcaTerm, text string) error {
	return o.write(t, "\x1b[200~"+text+"\x1b[201~")
}

// keys：tmux send-keys 的写法（键名，-l 后面的是原样的字）换成字节一个个写进去。
// Escape 单独一次写：和后面的字连在一起会被当成 Alt+那个键
func (o *orcaHub) keys(t *orcaTerm, keys ...string) error {
	literal := false
	for _, k := range keys {
		if !literal && k == "-l" {
			literal = true
			continue
		}
		b := k
		if !literal {
			b = tmuxKeyBytes(k)
		}
		if err := o.write(t, b); err != nil {
			return err
		}
	}
	return nil
}

var tmuxKeyNames = map[string]string{
	"Enter": "\r", "Escape": "\x1b", "Tab": "\t", "BTab": "\x1b[Z", "Space": " ", "BSpace": "\x7f",
	"Up": "\x1b[A", "Down": "\x1b[B", "Right": "\x1b[C", "Left": "\x1b[D",
	"Home": "\x1b[H", "End": "\x1b[F", "PageUp": "\x1b[5~", "PPage": "\x1b[5~", "PageDown": "\x1b[6~", "NPage": "\x1b[6~",
	"DC": "\x1b[3~", "Delete": "\x1b[3~",
}

// tmuxKeyBytes：一个 tmux 键名对应的字节。C-x 是控制字符，M-x 是 Alt 组合键；认不出的当成原样的字（"s"、"1"）
func tmuxKeyBytes(k string) string {
	if b, ok := tmuxKeyNames[k]; ok {
		return b
	}
	if rest, ok := strings.CutPrefix(k, "C-"); ok && len(rest) == 1 {
		c := rest[0] | 0x20 // 大小写都一样
		if c >= 'a' && c <= 'z' {
			return string(rune(c & 0x1f))
		}
	}
	if rest, ok := strings.CutPrefix(k, "M-"); ok && len(rest) == 1 {
		return "\x1b" + rest
	}
	return k
}

// close：关掉这个终端（Orca 里那个标签页一起关）
func (o *orcaHub) close(t *orcaTerm) error {
	if t.Chat != "" {
		return o.closeChat(t)
	}
	if err := o.call("terminal.close", map[string]any{"terminal": t.Handle}, nil, 10*time.Second); err != nil {
		return err
	}
	if onWindows && t.ours {
		_ = os.Remove(orcaSettingsPath(t.Name))
	}
	o.mu.Lock()
	o.setTermLocked(t.Name, nil)
	delete(o.fresh, t.Name)
	o.mu.Unlock()
	o.names.drop(t.PtyID)
	if o.pidStore != nil {
		o.pidStore.drop(t.PtyID)
	}
	return nil
}

// paneTitle：按 tmux 窗格标题的样子给（claudeName 认的是「符号 空格 名称」）。
// Orca 报的标题是程序自己设的（claude 起的名称）或者标签页的名字，前面的状态符号 Orca 已经去掉了
func (t *orcaTerm) paneTitle() string {
	title := strings.TrimSpace(t.Title)
	if t.Agent != agentClaude || title == "" || strings.ContainsAny(title, "/\\") || strings.EqualFold(title, agentClaude) {
		return ""
	}
	if r, _ := utf8.DecodeRuneInString(title); r == '✳' || r == '·' || r == '*' {
		return title // 带着符号的：原样
	}
	return "✳ " + title
}

// ---- 新建 ----

// create 在 Orca 里新开一个终端跑 command（rcweb 拼的那条，和 tmux 里跑的一样），会话名记成 name
func (o *orcaHub) create(s *Server, name, dir, command string) error {
	ws, err := o.workspace(s, dir)
	if err != nil {
		return err
	}
	// 命令写进脚本：hooks 的设置有好几 KB，直接敲进交互 shell 太长，也会留在终端的滚动记录里。脚本跑起来先把自己删了
	scripts := filepath.Join(stateDir(), "orca")
	if err := os.MkdirAll(scripts, 0o700); err != nil {
		return err
	}
	launch := newOrcaLaunch()
	body, err := launch.script(dir, command)
	if err != nil {
		return err
	}
	script := filepath.Join(scripts, name+launch.ext)
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		return err
	}
	var res struct {
		Terminal struct {
			Handle      string `json:"handle"`
			PtyID       string `json:"ptyId"`
			Incarnation string `json:"incarnationId"`
			ProcessID   int    `json:"processId"`
		} `json:"terminal"`
	}
	params := map[string]any{"worktree": ws, "command": launch.command(script), "startupCommandDelivery": "shell-ready",
		"presentation": "background"}
	if launch.shell != "" {
		params["shell"] = launch.shell
	}
	if agent, cfg := orcaLaunchConfig(command); agent != "" {
		params["launchAgent"], params["launchConfig"] = agent, cfg
	}
	err = o.call("terminal.create", params, &res, 30*time.Second)
	if oe := (*orcaError)(nil); errors.As(err, &oe) && oe.Code == "invalid_argument" && params["launchConfig"] != nil {
		// 这个版本的 Orca 不认这两样（参数没过校验，终端还没建）：不带着再开一次，只是它以后自己恢复时不带权限
		log.Printf("Orca 不收 %s 的启动参数，不带着开: %v", name, err)
		delete(params, "launchAgent")
		delete(params, "launchConfig")
		err = o.call("terminal.create", params, &res, 30*time.Second)
	}
	if err != nil || res.Terminal.Handle == "" || res.Terminal.PtyID == "" {
		_ = os.Remove(script)
		return cmp.Or(err, errors.New("Orca 没给终端句柄"))
	}
	r := res.Terminal
	o.names.set(r.PtyID, name)
	t := &orcaTerm{Name: name, Handle: r.Handle, PtyID: r.PtyID, Incarnation: r.Incarnation, Path: dir,
		pid: r.ProcessID, ours: true, Output: time.Now().UnixMilli()}
	o.mu.Lock()
	if t.pid > 0 {
		o.pids[r.Handle+"/"+r.Incarnation] = t.pid
	}
	o.setTermLocked(name, t)
	o.fresh[name] = time.Now()
	o.mu.Unlock()
	if t.pid > 0 && o.pidStore != nil {
		o.pidStore.set(r.PtyID, r.Incarnation, t.pid)
	}
	return nil
}

// orcaAgents：各 CLI 在 Orca 里叫什么，管权限的参数是哪些（flags 单独一个词，pairs 后面还跟一个值）
var orcaAgents = map[string]struct {
	id           string
	flags, pairs []string
}{
	agentClaude:   {"claude", []string{"--dangerously-skip-permissions", "--allow-dangerously-skip-permissions"}, []string{"--permission-mode"}},
	agentCodex:    {"codex", []string{"--dangerously-bypass-approvals-and-sandbox", "--approve-for-me"}, []string{"-s", "-a"}},
	agentAgy:      {"antigravity", []string{"--dangerously-skip-permissions"}, []string{"--mode"}},
	agentGrok:     {"grok", []string{"--always-approve"}, nil},
	agentOmp:      {"omp", []string{"--yolo"}, []string{"--approval-mode"}},
	agentOpencode: {"opencode", []string{"--auto"}, nil},
	agentDsh:      {"dsh", nil, nil}, // 权限在环境变量 DSH_PERMISSION_MODE 里
}

// orcaLaunchConfig：从 rcweb 拼的命令里挑出「哪个 CLI、带什么权限起的」，开终端时一起告诉 Orca。
//
// Orca 重启、机器重启以后会自己把标签页里的对话续上，用的是它记着的启动参数。rcweb 的命令藏在脚本里（exec sh …），
// 它看不到，记的就是空的：除了 claude（会话自己报权限模式），一律不带参数续 —— 原来全都不问的 agy / codex，
// 断开再回来就变成每一步都要点同意，而且空参数会被它存下来，以后每次都这样。
//
// 只给权限相关的：模型、会话 ID、hooks 不给（会话 ID Orca 自己加；hooks 的设置有好几 KB）。认不出是哪个 CLI 就返回空
func orcaLaunchConfig(command string) (agent string, cfg map[string]any) {
	words, err := shWords(command)
	if err != nil {
		return "", nil
	}
	env := map[string]string{}
	if len(words) > 0 && words[0] == "env" {
		words = words[1:]
		for len(words) > 0 {
			if words[0] == "-u" && len(words) > 1 {
				words = words[2:]
				continue
			}
			k, v, ok := strings.Cut(words[0], "=")
			if !ok || k == "" || strings.ContainsAny(k, `\/: `) {
				break
			}
			switch k { // 别的环境变量里可能有密钥，Orca 是明文存的
			case "IS_SANDBOX", "DSH_PERMISSION_MODE":
				env[k] = v
			}
			words = words[1:]
		}
	}
	if len(words) == 0 {
		return "", nil
	}
	kind, _ := agentOfArgs("", words)
	if cliName(filepath.Base(words[0])) == "reclaude" { // 包着 claude 的壳，扫进程时看的是它底下的 claude
		kind = agentClaude
	}
	a, ok := orcaAgents[kind]
	if !ok {
		return "", nil
	}
	var perm []string
	for i := 1; i < len(words); i++ {
		switch w := words[i]; {
		case slices.Contains(a.flags, w):
			perm = append(perm, w)
		case slices.Contains(a.pairs, w) && i+1 < len(words):
			perm = append(perm, w, words[i+1])
			i++
		}
	}
	return a.id, map[string]any{"agentArgs": strings.Join(perm, " "), "agentEnv": env}
}

// setTermLocked：换一张新表（list 给出去的表别人还在读，不能原地改）。t 是 nil 就是去掉
func (o *orcaHub) setTermLocked(name string, t *orcaTerm) {
	m := make(map[string]*orcaTerm, len(o.terms)+1)
	for k, v := range o.terms {
		m[k] = v
	}
	if t == nil {
		delete(m, name)
	} else {
		m[name] = t
	}
	o.terms = m
}

// workspace：在哪个 Orca 工作区里开终端（选择器）。包含 dir 的工作区里挑路径最长的；
// dir 在一个 git 仓库里、而那个仓库还没加进 Orca（只有更外层的目录在）：先把仓库加进去，终端开在仓库下面，
// 别开到外层那个文件夹里。不在 git 里、也没有包含它的：把 dir 当文件夹加进去
func (o *orcaHub) workspace(s *Server, dir string) (string, error) {
	top, repo := orcaGitTop(s, dir)
	ws, path, err := o.findWorkspace(dir)
	if err != nil {
		return "", err
	}
	if ws != "" && (top == "" || len(path) >= len(top)) {
		return ws, nil
	}
	add := map[string]any{"path": dir, "kind": "folder"}
	if top != "" {
		add = map[string]any{"path": repo, "kind": "git"}
	}
	if err := o.call("repo.add", add, nil, 30*time.Second); err != nil {
		return "", fmt.Errorf("把 %s 加进 Orca 失败: %w", add["path"], err)
	}
	log.Printf("Orca 里没有 %s 的工作区，加进去了: %s", dir, add["path"])
	if ws, _, err = o.findWorkspace(dir); err != nil || ws == "" {
		return "", cmp.Or(err, fmt.Errorf("加进 Orca 以后还是找不到 %s 的工作区", dir))
	}
	return ws, nil
}

// findWorkspace：包含 dir 的 Orca 工作区里路径最长的那个（选择器和路径）
func (o *orcaHub) findWorkspace(dir string) (sel, path string, err error) {
	var res struct {
		Worktrees []struct {
			ID         string `json:"id"`
			Path       string `json:"path"`
			HostID     string `json:"hostId"`
			IsArchived bool   `json:"isArchived"`
		} `json:"worktrees"`
	}
	if err := o.call("worktree.list", map[string]any{"limit": 10000}, &res, 10*time.Second); err != nil {
		return "", "", err
	}
	for _, w := range res.Worktrees {
		if w.ID == "" || w.IsArchived || (w.HostID != "" && w.HostID != "local") {
			continue
		}
		p := nativePath(filepath.Clean(w.Path))
		if (samePath(p, dir) || underDir(p, dir)) && len(p) > len(path) {
			sel, path = "id:"+w.ID, p
		}
	}
	return sel, path, nil
}

// orcaGitTop：dir 在 git 里时，它所在的工作树根目录，和要加进 Orca 的仓库（worktree 的话是主仓库）。不在 git 里都是空的
func orcaGitTop(s *Server, dir string) (top, repo string) {
	for d := dir; filepath.Dir(d) != d; d = filepath.Dir(d) {
		fi, err := os.Stat(filepath.Join(d, ".git"))
		if err != nil {
			continue
		}
		if !fi.IsDir() { // worktree：.git 是个文件，指向主仓库
			if main, _ := s.gitMain(dir); main != "" {
				return d, main
			}
		}
		return d, d
	}
	return "", ""
}

// ---- 名字 ----

// orcaNames：rcweb 在 Orca 里开的终端叫什么（ptyId → 会话名），存在 $RCWEB_STATE_DIR/orca-names.json
type orcaNames struct {
	path string
	mu   sync.Mutex
	M    map[string]orcaNameEntry `json:"names"`
}

type orcaNameEntry struct {
	Name string `json:"name"`
	At   int64  `json:"at"` // 什么时候开的（毫秒）
}

func loadOrcaNames(path string) *orcaNames {
	n := &orcaNames{path: path, M: map[string]orcaNameEntry{}}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, n)
		if n.M == nil {
			n.M = map[string]orcaNameEntry{}
		}
	}
	return n
}

func (n *orcaNames) get(ptyID string) (string, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	e, ok := n.M[ptyID]
	return e.Name, ok && e.Name != ""
}

func (n *orcaNames) has(name string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, e := range n.M {
		if e.Name == name {
			return true
		}
	}
	return false
}

// unsure：这个对话开在 Orca 里，而 Orca 这会儿问不到（在更新、刚重启、临时报错）：终端多半还活着，
// 不能当成没有终端 —— 标成休眠、另起进程续上，同一个会话就有两个进程在写
func (o *orcaHub) unsure(name string) bool {
	return o != nil && o.names != nil && o.names.has(name) && !o.up()
}

func (n *orcaNames) set(ptyID, name string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.M[ptyID] = orcaNameEntry{Name: name, At: time.Now().UnixMilli()}
	n.saveLocked()
}

func (n *orcaNames) drop(ptyID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, ok := n.M[ptyID]; ok {
		delete(n.M, ptyID)
		n.saveLocked()
	}
}

// prune：Orca 列表里已经没有的终端忘掉（刚开的先留着：列表里一时可能还没有）。
// alive 是 terminal.list 回来的所有 ptyId，不是筛完进程后的 —— 拿不到 shellPid 时绝不能顺手把名字清掉
func (n *orcaNames) prune(alive map[string]bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	changed := false
	for id, e := range n.M {
		if !alive[id] && time.Since(time.UnixMilli(e.At)) > orcaFresh {
			delete(n.M, id)
			changed = true
		}
	}
	if changed {
		n.saveLocked()
	}
}

func (n *orcaNames) saveLocked() {
	data, _ := json.Marshal(n)
	tmp := n.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		if err = os.Rename(tmp, n.path); err != nil {
			log.Printf("写 %s 失败: %v", n.path, err)
		}
	}
}

// orcaPids：每个 Orca 终端对应的 shellPid（ptyId →），存在 $RCWEB_STATE_DIR/orca-pids.json。
// 部署重启 rcweb 后不用再依赖 terminal.inspectProcess（agent 跑子 PTY 命令时它会回 tty_boundary 拿不到 shellPid）
type orcaPids struct {
	path string
	mu   sync.Mutex
	M    map[string]orcaPidEntry `json:"pids"`
}

type orcaPidEntry struct {
	Pid         int    `json:"pid"`
	Start       string `json:"start,omitempty"`       // 进程启动时间，防 PID 被重用
	Incarnation string `json:"incarnation,omitempty"` // PTY 化身 ID
	At          int64  `json:"at"`
}

func loadOrcaPids(path string) *orcaPids {
	p := &orcaPids{path: path, M: map[string]orcaPidEntry{}}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, p)
		if p.M == nil {
			p.M = map[string]orcaPidEntry{}
		}
	}
	return p
}

func (p *orcaPids) get(ptyID, incarnation string) int {
	p.mu.Lock()
	e, ok := p.M[ptyID]
	p.mu.Unlock()
	if !ok || e.Pid <= 0 {
		return 0
	}
	if e.Incarnation != "" && incarnation != "" && e.Incarnation != incarnation {
		return 0
	}
	if !procAlive(e.Pid) {
		return 0
	}
	if e.Start != "" && procStart(e.Pid) != e.Start {
		return 0
	}
	return e.Pid
}

func (p *orcaPids) set(ptyID, incarnation string, pid int) {
	if ptyID == "" || pid <= 0 {
		return
	}
	start := procStart(pid)
	p.mu.Lock()
	defer p.mu.Unlock()
	if cur, ok := p.M[ptyID]; ok && cur.Pid == pid && cur.Start == start && cur.Incarnation == incarnation {
		return
	}
	p.M[ptyID] = orcaPidEntry{Pid: pid, Start: start, Incarnation: incarnation, At: time.Now().UnixMilli()}
	p.saveLocked()
}

func (p *orcaPids) drop(ptyID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.M[ptyID]; ok {
		delete(p.M, ptyID)
		p.saveLocked()
	}
}

func (p *orcaPids) prune(alive map[string]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	changed := false
	for id, e := range p.M {
		if !alive[id] && time.Since(time.UnixMilli(e.At)) > orcaFresh {
			delete(p.M, id)
			changed = true
		}
	}
	if changed {
		p.saveLocked()
	}
}

func (p *orcaPids) saveLocked() {
	data, _ := json.Marshal(p)
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		if err = os.Rename(tmp, p.path); err != nil {
			log.Printf("写 %s 失败: %v", p.path, err)
		}
	}
}

// orcaEnvShellPids：兜底认 Orca 终端的 shellPid。从本机正在跑的交互式 agent 进程的环境里读
// ORCA_TERMINAL_HANDLE / ORCA_PANE_KEY，顺着父进程找回所在终端的根进程（login / shell）。
// known 是这一遍已经认出来的 shellPid，它们底下的进程跳过
func orcaEnvShellPids(known map[int]bool) (byHandle, byPane map[string]int) {
	byHandle, byPane = map[string]int{}, map[string]int{}
	for _, pid := range procAllPids() {
		agent, _ := procAgent(pid)
		if agent == "" {
			continue
		}
		spid := shellAncestor(pid)
		if known[spid] {
			continue
		}
		env := procEnvs(pid, "ORCA_TERMINAL_HANDLE", "ORCA_PANE_KEY", "TMUX")
		if env["TMUX"] != "" {
			continue // 跑在 tmux 会话里，不属于 Orca 终端本身
		}
		h, pk := env["ORCA_TERMINAL_HANDLE"], env["ORCA_PANE_KEY"]
		if h == "" && pk == "" {
			continue
		}
		if hasSameOrcaAgentAncestor(pid, h, pk) {
			continue // 同一个 Orca 终端里主 agent 底下起的子进程（测试、子代理等），不能冒充主 agent
		}
		if h != "" && byHandle[h] == 0 {
			byHandle[h] = spid
		}
		if pk != "" && byPane[pk] == 0 {
			byPane[pk] = spid
		}
	}
	return byHandle, byPane
}

// hasSameOrcaAgentAncestor：这个进程是不是同一个 Orca 终端里另一个 agent CLI 底下起出来的
func hasSameOrcaAgentAncestor(pid int, handle, paneKey string) bool {
	p := procParent(pid)
	for range 16 {
		if p <= 1 {
			return false
		}
		if _, cli := procAgent(p); cli {
			penv := procEnvs(p, "ORCA_TERMINAL_HANDLE", "ORCA_PANE_KEY")
			ph, ppk := penv["ORCA_TERMINAL_HANDLE"], penv["ORCA_PANE_KEY"]
			if (handle != "" && ph == handle) || (paneKey != "" && ppk == paneKey) || (ph == "" && ppk == "") {
				return true
			}
		}
		p = procParent(p)
	}
	return false
}

// shellAncestor：从 agent 进程往上找它所在终端的根进程（login / shell），最多跨 3 层（匹配 paneAgent 的深度限制）
func shellAncestor(pid int) int {
	cur := pid
	for range 3 {
		pp := procParent(cur)
		if pp <= 1 || !isShellWrapper(pp) {
			break
		}
		cur = pp
	}
	return cur
}

func isShellWrapper(pid int) bool {
	args := procArgs(pid)
	if len(args) == 0 {
		return false
	}
	name := strings.TrimPrefix(cliName(filepath.Base(args[0])), "-")
	switch name {
	case "powershell", "pwsh", "cmd":
		return onWindows
	case "login", "sh", "bash", "zsh", "fish", "dash", "ash", "ksh", "tcsh", "csh", "env":
		return true
	}
	return false
}

// orcaScriptName：rcweb 在 Orca 里开的终端跑的是 exec sh <stateDir>/orca/<name>.sh，
// 顺着进程命令行找回原来的会话名（比如 orca-names.json 之前被误清掉的情况）
func orcaScriptName(pid int) string {
	dir, ext := filepath.Join(stateDir(), "orca")+string(filepath.Separator), newOrcaLaunch().ext
	queue := []int{pid}
	for depth := 0; depth < 3 && len(queue) > 0; depth++ {
		var next []int
		for _, p := range queue {
			for _, arg := range procArgs(p) {
				if rest, ok := strings.CutPrefix(arg, dir); ok {
					if name, ok := strings.CutSuffix(rest, ext); ok && validTmuxName(name) {
						return name
					}
				}
			}
			kids, _ := procChildren(p)
			next = append(next, kids...)
		}
		queue = next[:min(len(next), 32)]
	}
	return ""
}

// orcaScriptShellPid：rcweb 自己开的终端还没认出 agent 且 inspectProcess 失败时，按启动脚本路径找回 shellPid
func orcaScriptShellPid(name string) int {
	if name == "" {
		return 0
	}
	target := filepath.Join(stateDir(), "orca", name+newOrcaLaunch().ext)
	for _, pid := range procAllPids() {
		for _, arg := range procArgs(pid) {
			if arg == target {
				return shellAncestor(pid)
			}
		}
	}
	return 0
}

// ---- 接到 rcweb 上 ----

// orcaSessions：Orca 里接进来的终端，按 tmux 会话的样子列出来（并进 tmuxSessions 的结果）
func (s *Server) orcaSessions() []TmuxSession {
	terms := s.orca.list()
	out := make([]TmuxSession, 0, len(terms))
	for _, t := range terms {
		created := procStartMs(t.pid)
		ts := TmuxSession{Name: t.Name, Windows: 1, Created: created, Activity: created, Output: t.Output,
			Path: t.Path, Command: cmp.Or(t.Agent, "sh"), pid: t.pid, panes: 1, paneTitle: t.paneTitle(), Via: viaOrca}
		if t.Chat != "" {
			ts.Via = viaOrcaChat
		}
		ts.LastActive = max(ts.Activity, ts.Output, ts.Created)
		out = append(out, ts)
	}
	return out
}

const viaOrca = "orca"

// createSession：新建一个会话跑 command。agent 对话（claude / codex / grok）Orca 开着就开在 Orca 里，
// 开不成（Orca 没开、出错）再开在 tmux 里；普通 shell 一律 tmux
func (s *Server) createSession(name, dir, command string, cols, rows int) error {
	if command != "" && s.orca.up() {
		err := s.orca.create(s, name, dir, command)
		if err == nil {
			return nil
		}
		if !hasTmux {
			return fmt.Errorf("在 Orca 里没开成: %w", err)
		}
		log.Printf("在 Orca 里开 %s 失败，改开在 tmux 里: %v", name, err)
	}
	if !hasTmux && command == "" {
		return errors.New("这台是 Windows，没有 tmux，开不了普通终端：到 Orca 里开")
	}
	if !hasTmux {
		return errors.New("这台是 Windows，对话都开在 Orca 里，Orca 现在没开着：先把它打开")
	}
	return s.tmuxCreate(name, dir, command, cols, rows)
}

// killSession：关掉一个会话：tmux 的 kill-session，Orca 的让 Orca 关终端，原生协议对话直接关闭连接
func (s *Server) killSession(name string) error {
	if s.acp.owned(name) {
		s.acp.closeChat(name)
		return nil
	}
	if s.native.owned(name) {
		s.native.closeChat(name)
		return nil
	}
	if t, ok := s.orca.term(name); ok {
		return s.orca.close(t)
	}
	if out, err := s.tmux("kill-session", "-t", "="+name).CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
