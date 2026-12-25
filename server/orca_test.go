package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeOrca：假的 Orca 本地接口（orca-runtime.json + unix socket，一行一个请求），记下收到的东西
type fakeOrca struct {
	dir string

	mu        sync.Mutex
	terms     []*fakeOrcaTerm
	worktrees []map[string]any
	writes    []string // handle + " " + text
	closed    []string
	added     []map[string]any
	created   []map[string]any
	n         int

	// Orca 的对话（orca_chat_test.go）
	chats []*fakeOrcaChat
	muts  []map[string]any // 带信封的请求：method + 参数
	hold  bool             // 发来的消息先扣着（对方在忙）

	oldCreate bool // 不认 launchConfig 的老版本
}

type fakeOrcaTerm struct {
	handle, ptyID, path  string
	tabID, leafID        string
	recordedPaneKey      string
	pid                  int
	unverifiable         bool // 模拟 Orca 回 verdict=unverifiable（tty_boundary），不给 fence.shellPid
	screen               []string
	draft                string // terminal.read 的 draft：Orca 从输入框里认出来的字
	inputAt              *int64 // 列表里 attention.lastInputAt；nil = 老版本的 Orca，没有 attention
	inputAsks            int    // 问了几次 attention
}

func newFakeOrca(t *testing.T) *fakeOrca {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "orca") // socket 路径不能太长（macOS 104 字节）
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := &fakeOrca{dir: dir}
	sock := filepath.Join(dir, "o.sock")
	ln, err := net.Listen("unix", sock)
	must(t, err)
	t.Cleanup(func() { ln.Close() })
	meta, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "authToken": "tok",
		"transports": []map[string]string{{"kind": "unix", "endpoint": sock}, {"kind": "websocket", "endpoint": "ws://127.0.0.1:1"}}})
	must(t, os.WriteFile(filepath.Join(dir, "orca-runtime.json"), meta, 0o600))
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	t.Setenv("RCWEB_ORCA_DIR", dir)
	return f
}

func (f *fakeOrca) serve(c net.Conn) {
	defer c.Close()
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return
	}
	var req struct {
		ID        string         `json:"id"`
		AuthToken string         `json:"authToken"`
		Method    string         `json:"method"`
		Params    map[string]any `json:"params"`
	}
	_ = json.Unmarshal(line, &req)
	reply := func(result any, code string) {
		resp := map[string]any{"id": req.ID, "ok": code == ""}
		if code == "" {
			resp["result"] = result
		} else {
			resp["error"] = map[string]string{"code": code, "message": code}
		}
		data, _ := json.Marshal(resp)
		c.Write([]byte("{\"_keepalive\":true}\n"))
		c.Write(append(data, '\n'))
	}
	if req.AuthToken != "tok" {
		reply(nil, "unauthorized")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	find := func() *fakeOrcaTerm {
		for _, t := range f.terms {
			if t.handle == req.Params["terminal"] {
				return t
			}
		}
		return nil
	}
	switch req.Method {
	case "terminal.list":
		var out []map[string]any
		handles, filtered := req.Params["handles"].([]any)
		for _, t := range f.terms {
			if filtered && !slices.Contains(handles, any(t.handle)) {
				continue
			}
			r := map[string]any{"handle": t.handle, "ptyId": t.ptyID, "incarnationId": "inc", "worktreePath": t.path,
				"connected": true, "lastOutputAt": 1000, "executionHostId": "local", "title": "修登录页"}
			if t.tabID != "" {
				r["tabId"] = t.tabID
			}
			if t.leafID != "" {
				r["leafId"] = t.leafID
			}
			if t.recordedPaneKey != "" {
				r["recordedPaneKey"] = t.recordedPaneKey
			}
			if req.Params["includeAttention"] == true && t.inputAt != nil {
				t.inputAsks++
				r["attention"] = map[string]any{"shownRemotely": false, "lastInputAt": *t.inputAt}
			}
			out = append(out, r)
		}
		reply(map[string]any{"terminals": out}, "")
	case "terminal.inspectProcess":
		if t := find(); t != nil {
			if t.unverifiable {
				reply(map[string]any{"process": map[string]any{"foregroundProcess": "agy",
					"foregroundProcessEvidence": map[string]any{"verdict": "unverifiable", "reason": "tty_boundary"}}}, "")
			} else {
				reply(map[string]any{"process": map[string]any{"foregroundProcessEvidence": map[string]any{"fence": map[string]any{"shellPid": t.pid}}}}, "")
			}
		} else {
			reply(nil, "terminal_not_found")
		}
	case "terminal.read":
		if t := find(); t != nil {
			r := map[string]any{"tail": t.screen, "status": "running", "source": "screen"}
			if t.draft != "" {
				r["draft"] = t.draft
			}
			reply(map[string]any{"terminal": r}, "")
		} else {
			reply(nil, "terminal_not_found")
		}
	case "terminal.send":
		f.writes = append(f.writes, fmt.Sprint(req.Params["terminal"], " ", req.Params["text"]))
		reply(map[string]any{"accepted": true}, "")
	case "terminal.close":
		f.closed = append(f.closed, fmt.Sprint(req.Params["terminal"]))
		for i, t := range f.terms {
			if t.handle == req.Params["terminal"] {
				f.terms = append(f.terms[:i], f.terms[i+1:]...)
				break
			}
		}
		reply(map[string]any{"close": map[string]any{"ptyKilled": true}}, "")
	case "worktree.list":
		reply(map[string]any{"worktrees": f.worktrees}, "")
	case "repo.add":
		f.added = append(f.added, req.Params)
		path := fmt.Sprint(req.Params["path"])
		f.worktrees = append(f.worktrees, map[string]any{"id": "repo" + strconv.Itoa(len(f.added)) + "::" + path, "path": path, "hostId": "local"})
		reply(map[string]any{"repo": map[string]any{"id": "repo"}}, "")
	case "terminal.create":
		f.created = append(f.created, req.Params)
		if f.oldCreate && req.Params["launchConfig"] != nil {
			reply(nil, "invalid_argument")
			return
		}
		f.n++
		t := &fakeOrcaTerm{handle: fmt.Sprintf("term_%d", f.n), ptyID: fmt.Sprintf("r::/x@@0000000%d", f.n), pid: os.Getpid(),
			screen: []string{"────────────────────", "❯ "}}
		f.terms = append(f.terms, t)
		reply(map[string]any{"terminal": map[string]any{"handle": t.handle, "ptyId": t.ptyID, "incarnationId": "inc", "processId": t.pid}}, "")
	default:
		if result, code, ok := f.serveChat(req.Method, req.Params); ok {
			reply(result, code)
			return
		}
		reply(nil, "method_not_found")
	}
}

// noTmux：一个说「没有 tmux server」的 tmux（Orca 的会话照样要列出来）
func noTmux(t *testing.T) string {
	bin := filepath.Join(t.TempDir(), "tmux")
	must(t, os.WriteFile(bin, []byte("#!/bin/sh\necho 'no server running on /tmp/tmux-x/default' >&2\nexit 1\n"), 0o755))
	return bin
}

func (f *fakeOrca) snapshot() (writes, closed []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...), append([]string(nil), f.closed...)
}

// Orca 里别人开的 claude：列进会话、按会话文件认出是对话；抓屏、粘贴、按键、关闭都走 Orca
func TestOrcaAdoptsExternalClaude(t *testing.T) {
	f := newFakeOrca(t)
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	root, claudeDir := t.TempDir(), t.TempDir()

	// 一个叫 claude 的进程（exec -a 改了 argv[0] 的 sleep），当成 Orca 终端里的 shell 进程。
	// 别复制 /bin/sleep 改名：macOS 会把签名对不上的系统程序直接杀掉
	cmd := exec.Command("/bin/bash", "-c", "exec -a claude /bin/sleep 30")
	must(t, cmd.Start())
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	time.Sleep(100 * time.Millisecond)
	const sid = "11111111-2222-4333-8444-555555555555"
	must(t, os.MkdirAll(filepath.Join(claudeDir, "sessions"), 0o755))
	sess, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": sid, "cwd": root, "kind": "interactive", "status": "idle", "procStart": procStart(pid)})
	must(t, os.WriteFile(filepath.Join(claudeDir, "sessions", strconv.Itoa(pid)+".json"), sess, 0o600))

	f.terms = []*fakeOrcaTerm{{handle: "term_a", ptyID: "r::" + root + "@@c6327852", path: root, pid: pid,
		screen: []string{"● 改好了", "────────────────────", "❯ Try \"fix lint\"", "────────────────────"}}}

	s := newServer(&Config{Root: root, ClaudeDir: claudeDir, TmuxBin: noTmux(t), Password: "x"})
	const name = "orca-c6327852"
	var got *TmuxSession
	for _, ts := range s.tmuxSessions() {
		if ts.Name == name {
			got = &ts
		}
	}
	if got == nil || got.Via != viaOrca || got.Agent != agentClaude || got.SessionID != sid || !got.Chat {
		t.Fatalf("没把 Orca 里的 claude 列成对话: %+v", got)
	}
	if !s.tmuxHas(name) || s.panePid(name) != pid {
		t.Fatal("tmuxHas / panePid 没走 Orca")
	}
	pane, err := s.capturePane(name)
	must(t, err)
	if !strings.Contains(pane, `❯ Try "fix lint"`) || strings.Contains(pane, " ") || !inputReady(pane) {
		t.Fatalf("抓屏: %q", pane)
	}
	if styled, _, _ := s.captureStyled(name); promptText(styled) != "" {
		t.Fatal("Orca 的会话应当一律当输入框是空的")
	}
	must(t, s.paste(name, "第一行\n第二行"))
	must(t, s.keys(name, "Enter", "C-x", "C-s", "Escape", "Down", "BTab", "-l", "C-x"))
	writes, _ := f.snapshot()
	want := []string{"term_a \x1b[200~第一行\n第二行\x1b[201~", "term_a \r", "term_a \x18", "term_a \x13", "term_a \x1b",
		"term_a \x1b[B", "term_a \x1b[Z", "term_a C-x"}
	if strings.Join(writes, "|") != strings.Join(want, "|") {
		t.Fatalf("写进去的:\n%q\n要的:\n%q", writes, want)
	}
	if title, _ := s.paneTitle(name); claudeName(title) != "修登录页" {
		t.Fatalf("标题: %q", title)
	}
	must(t, s.killSession(name))
	if _, closed := f.snapshot(); len(closed) != 1 || closed[0] != "term_a" {
		t.Fatalf("关的: %v", closed)
	}
	if s.tmuxHas(name) {
		t.Fatal("关掉以后还在")
	}
}

// 新建对话开在 Orca 里：没有包含那个目录的工作区就先加进去；命令写进脚本；名字按 rcweb 定的记下，
// rcweb 重启（新的 Server）以后照样认得
func TestOrcaCreatesSession(t *testing.T) {
	f := newFakeOrca(t)
	state := t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", state)
	root := t.TempDir()
	app := filepath.Join(root, "app")
	must(t, os.MkdirAll(filepath.Join(app, ".git"), 0o755))
	// Orca 里只加了外层的 root（文件夹）：app 是个 git 仓库，要单独加进去，别开到 root 里
	f.worktrees = []map[string]any{{"id": "fold::" + root, "path": root, "hostId": "local"}}

	s := newServer(&Config{Root: root, TmuxBin: noTmux(t), Password: "x"})
	const name = "cc-app-11111111"
	must(t, s.createSession(name, app, "env -u TMUX claude --session-id x", 120, 40))
	f.mu.Lock()
	added, created := f.added, f.created
	f.mu.Unlock()
	if len(added) != 1 || added[0]["path"] != app || added[0]["kind"] != "git" {
		t.Fatalf("加进 Orca 的: %v", added)
	}
	if len(created) != 1 || created[0]["worktree"] != "id:repo1::"+app {
		t.Fatalf("开终端: %v", created)
	}
	command := fmt.Sprint(created[0]["command"])
	script, ok := strings.CutPrefix(command, "exec sh ")
	if !ok {
		t.Fatalf("终端里敲的: %q", command)
	}
	body, err := os.ReadFile(strings.Trim(script, "'"))
	must(t, err)
	if !strings.Contains(string(body), "cd '"+app+"' || exit 1\nenv -u TMUX claude --session-id x\n") {
		t.Fatalf("脚本: %s", body)
	}
	if !s.tmuxHas(name) {
		t.Fatal("开好了却找不到")
	}
	// 对话页的连接自检：问 ping 回 pong（见 ui/src/hooks/use-chat.ts）
	s.status.event(name, agentClaude, hookInput{Event: "SessionStart", SessionID: "11111111-2222-4333-8444-555555555555", Cwd: app})
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cookie := &http.Cookie{Name: cookieName, Value: s.auth.token(time.Now().Add(time.Hour).Unix())}
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/chats/"+name,
		&websocket.DialOptions{HTTPHeader: http.Header{"Cookie": {cookie.String()}, "Origin": {srv.URL}}})
	must(t, err)
	defer conn.CloseNow()
	conn.SetReadLimit(4 << 20)
	must(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)))
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("没等到 pong: %v", err)
		}
		if string(data) == `{"type":"pong"}` {
			break
		}
	}
	conn.Close(websocket.StatusNormalClosure, "")
	// 新的 Server（rcweb 重启了）：按 orca-names.json 认回来，仍然叫 rcweb 定的名字
	s2 := newServer(&Config{Root: root, TmuxBin: noTmux(t), Password: "x"})
	found := false
	for _, ts := range s2.tmuxSessions() {
		found = found || (ts.Name == name && ts.Via == viaOrca)
	}
	if !found {
		t.Fatal("rcweb 重启以后认不回 Orca 里开的对话")
	}

	// 普通 shell 不开在 Orca 里
	if err := s.createSession("sh-x", app, "", 80, 24); err == nil {
		t.Fatal("shell 应当走 tmux（这里的 tmux 起不来，应当报错）")
	}
	f.mu.Lock()
	n := len(f.created)
	f.mu.Unlock()
	if n != 1 {
		t.Fatalf("shell 也开到 Orca 里了: %d", n)
	}
}

// 开终端时把 CLI 和权限参数告诉 Orca：它重启以后自己续上对话时照着带，不会变回每一步都要点同意
func TestOrcaLaunchConfig(t *testing.T) {
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	claude := filepath.Join(t.TempDir(), "my bin", "reclaude") // 路径里有空格
	must(t, os.MkdirAll(filepath.Dir(claude), 0o755))
	must(t, os.WriteFile(claude, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	s := newServer(&Config{Root: t.TempDir(), TmuxBin: noTmux(t), Password: "x", ClaudeBin: claude, CodexBin: "codex",
		AgyBin: "agy", OmpBin: "omp", OpencodeBin: "opencode", GrokBin: "grok", DshTuiBin: "dsh-tui"})
	const sid = "11111111-2222-4333-8444-555555555555"
	for _, c := range []struct{ name, command, agent, args, env string }{
		{"agy 全都不问", s.agentCommandFor(agentAgy, "ag-a-1", sid, "", "bypassPermissions"), "antigravity", "--dangerously-skip-permissions", ""},
		{"agy 计划模式", s.agentCommandFor(agentAgy, "ag-a-1", sid, "", "plan"), "antigravity", "--mode plan", ""},
		{"agy 每次都问", s.agentCommandFor(agentAgy, "ag-a-1", sid, "", "default"), "antigravity", "", ""},
		{"codex 全放开", s.agentCommandFor(agentCodex, "cx-a-1", sid, "", "full-access"), "codex", "--dangerously-bypass-approvals-and-sandbox", ""},
		{"codex 只读", s.agentCommandFor(agentCodex, "cx-a-1", sid, "", "read-only"), "codex", "-s read-only -a on-request", ""},
		{"claude 全都不问", s.agentCommandFor(agentClaude, "cc-a-1", sid, "", "bypassPermissions"), "claude", "--dangerously-skip-permissions", "IS_SANDBOX=1"},
		{"claude 计划模式", s.agentCommandFor(agentClaude, "cc-a-1", sid, "", "plan"), "claude", "--permission-mode plan", ""},
		{"opencode auto", s.agentCommandFor(agentOpencode, "oc-a-1", "ses_1", "", "auto"), "opencode", "--auto", ""},
		{"dsh 只读", s.agentCommandFor(agentDsh, "ds-a-1", sid, "", "read-only"), "dsh", "", "DSH_PERMISSION_MODE=read-only"},
		{"omp yolo", s.ompChatCommand("", sid, ChatStart{PermissionMode: "yolo"}), "omp", "--yolo", ""},
		{"别的程序", "htop", "", "", ""},
		{"看不懂的命令", "agy --dangerously-skip-permissions; rm x", "", "", ""},
	} {
		agent, cfg := orcaLaunchConfig(c.command)
		if agent != c.agent {
			t.Errorf("%s: agent = %q（%s）", c.name, agent, c.command)
			continue
		}
		if agent == "" {
			continue
		}
		var env []string
		for k, v := range cfg["agentEnv"].(map[string]string) {
			env = append(env, k+"="+v)
		}
		if cfg["agentArgs"] != c.args || strings.Join(env, " ") != c.env {
			t.Errorf("%s: %v（%s）", c.name, cfg, c.command)
		}
	}
	// 环境变量里别的东西不往 Orca 里存
	if _, cfg := orcaLaunchConfig("env -u TMUX API_KEY=secret agy --mode auto"); strings.Contains(fmt.Sprint(cfg), "secret") {
		t.Errorf("密钥带出去了: %v", cfg)
	}
}

// 开终端时真的带上了；老版本的 Orca 不收，就不带着再开一次（别改开到 tmux 里）
func TestOrcaCreateSendsLaunchConfig(t *testing.T) {
	f := newFakeOrca(t)
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	root := t.TempDir()
	f.worktrees = []map[string]any{{"id": "fold::" + root, "path": root, "hostId": "local"}}
	s := newServer(&Config{Root: root, TmuxBin: noTmux(t), Password: "x"})
	const command = "env -u TMUX agy --dangerously-skip-permissions --conversation 11111111-2222-4333-8444-555555555555"
	must(t, s.createSession("ag-app-11111111", root, command, 120, 40))
	f.mu.Lock()
	created := f.created
	f.created, f.oldCreate = nil, true
	f.mu.Unlock()
	if len(created) != 1 || created[0]["launchAgent"] != "antigravity" ||
		mustString(created[0]["launchConfig"]) != `{"agentArgs":"--dangerously-skip-permissions","agentEnv":{}}` {
		t.Fatalf("开终端: %v", created)
	}
	must(t, s.createSession("ag-app-22222222", root, command, 120, 40))
	f.mu.Lock()
	created = f.created
	f.mu.Unlock()
	if len(created) != 2 || created[1]["launchConfig"] != nil || created[1]["launchAgent"] != nil || !s.tmuxHas("ag-app-22222222") {
		t.Fatalf("老版本: %v", created)
	}
}

func TestOrcaHelpers(t *testing.T) {
	for k, want := range map[string]string{"Enter": "\r", "C-x": "\x18", "C-S": "\x13", "M-j": "\x1bj", "BTab": "\x1b[Z", "Up": "\x1b[A", "s": "s", "1": "1"} {
		if got := tmuxKeyBytes(k); got != want {
			t.Errorf("tmuxKeyBytes(%q) = %q, 要 %q", k, got, want)
		}
	}
	if got := orcaName("c8::/Users/x/demo-apis@@c6327852"); got != "orca-c6327852" {
		t.Errorf("orcaName = %q", got)
	}
	if got := orcaName("weird"); !strings.HasPrefix(got, "orca-") || len(got) != 13 {
		t.Errorf("orcaName(weird) = %q", got)
	}
	frame := string(orcaFrame("a\nb\nc\nd\n", 2))
	if strings.Contains(frame, "a") || strings.Contains(frame, "b\x1b") || !strings.HasSuffix(frame, "c\x1b[K\r\nd\x1b[K\x1b[J") {
		t.Errorf("orcaFrame 应当只画最下面两行: %q", frame)
	}
	for title, want := range map[string]string{"修登录页": "✳ 修登录页", "": "", "claude": "", "sh /tmp/x.sh": "", "✳ 已带符号": "✳ 已带符号"} {
		if got := (&orcaTerm{Agent: agentClaude, Title: title}).paneTitle(); got != want {
			t.Errorf("paneTitle(%q) = %q, 要 %q", title, got, want)
		}
	}
	if got := (&orcaTerm{Agent: agentCodex, Title: "x"}).paneTitle(); got != "" {
		t.Errorf("codex 的标题不该当成 claude 起的名称: %q", got)
	}
}

// 给子进程测试用：只睡着等测试结束（直接跑测试二进制本身，macOS 上不受 SIP 限制，ps eww 读得到它的环境）
func TestOrcaSleepHelper(t *testing.T) {
	if os.Getenv("RCWEB_TEST_SLEEP") != "1" {
		return
	}
	time.Sleep(30 * time.Second)
}

// rcweb 重启（部署升级）时，如果 Orca 的 terminal.inspectProcess 因为 agent 正在跑子命令回 tty_boundary 拿不到 shellPid，
// 靠落盘的 orca-pids.json 仍然能立刻认回终端，orca-names.json 也不会被误清
func TestOrcaPersistsPidAcrossRestart(t *testing.T) {
	f := newFakeOrca(t)
	state := t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", state)
	root, claudeDir := t.TempDir(), t.TempDir()

	cmd := exec.Command("/bin/bash", "-c", "exec -a claude /bin/sleep 30")
	must(t, cmd.Start())
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	time.Sleep(100 * time.Millisecond)
	const sid = "22222222-2222-4333-8444-555555555555"
	must(t, os.MkdirAll(filepath.Join(claudeDir, "sessions"), 0o755))
	sess, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": sid, "cwd": root, "kind": "interactive", "status": "idle", "procStart": procStart(pid)})
	must(t, os.WriteFile(filepath.Join(claudeDir, "sessions", strconv.Itoa(pid)+".json"), sess, 0o600))

	ptyID := "r::" + root + "@@3011b358"
	f.terms = []*fakeOrcaTerm{{handle: "term_persist", ptyID: ptyID, path: root, pid: pid}}

	s1 := newServer(&Config{Root: root, ClaudeDir: claudeDir, TmuxBin: noTmux(t), Password: "x"})
	s1.orca.names.set(ptyID, "cc-app-3011b358")
	// 第一遍能拿到 shellPid：记进 orca-pids.json
	if !s1.tmuxHas("cc-app-3011b358") {
		t.Fatal("第一遍没认出 Orca 终端")
	}

	// 现在模拟部署重启 + inspectProcess 报 tty_boundary（不给 fence.shellPid）
	f.mu.Lock()
	f.terms[0].unverifiable = true
	f.mu.Unlock()
	s2 := newServer(&Config{Root: root, ClaudeDir: claudeDir, TmuxBin: noTmux(t), Password: "x"})
	var got *TmuxSession
	for _, ts := range s2.tmuxSessions() {
		if ts.Name == "cc-app-3011b358" {
			got = &ts
		}
	}
	if got == nil || got.Via != viaOrca || got.Agent != agentClaude || got.SessionID != sid {
		t.Fatalf("重启后 inspectProcess 回 unverifiable 时丢掉了 Orca 对话: %+v", got)
	}
	if name, ok := s2.orca.names.get(ptyID); !ok || name != "cc-app-3011b358" {
		t.Fatalf("orca-names.json 被误删了: %q %v", name, ok)
	}
}

// 就算还没有 orca-pids.json（首次启动 / 之前没缓存过），inspectProcess 回 tty_boundary 时
// 也能从交互式 agent 的环境变量 ORCA_TERMINAL_HANDLE / ORCA_PANE_KEY 兜底找回，并跳过 TMUX 里的进程
func TestOrcaEnvFallbackWhenInspectUnverifiable(t *testing.T) {
	f := newFakeOrca(t)
	state := t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", state)
	root, claudeDir := t.TempDir(), t.TempDir()
	exe, err := os.Executable()
	must(t, err)

	baseEnv := func(extra ...string) []string {
		var out []string
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "ORCA_TERMINAL_HANDLE=") || strings.HasPrefix(kv, "ORCA_PANE_KEY=") || strings.HasPrefix(kv, "TMUX=") {
				continue
			}
			out = append(out, kv)
		}
		return append(out, extra...)
	}

	// 启动一个不受 SIP 限制的假 claude 进程（带 ORCA_TERMINAL_HANDLE 和 ORCA_PANE_KEY）
	cmd := exec.Command("/bin/bash", "-c", `exec -a claude "$1" -test.run=^TestOrcaSleepHelper$`, "_", exe)
	cmd.Env = baseEnv("RCWEB_TEST_SLEEP=1", "ORCA_TERMINAL_HANDLE=term_unv", "ORCA_PANE_KEY=tab1:leaf1")
	must(t, cmd.Start())
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid

	// 再启动一个带 TMUX 的假 claude：绝不能被认成 Orca 终端
	tmuxCmd := exec.Command("/bin/bash", "-c", `exec -a claude "$1" -test.run=^TestOrcaSleepHelper$`, "_", exe)
	tmuxCmd.Env = baseEnv("RCWEB_TEST_SLEEP=1", "ORCA_TERMINAL_HANDLE=term_tmux", "ORCA_PANE_KEY=tab2:leaf2", "TMUX=/tmp/tmux-1/default,1,0")
	must(t, tmuxCmd.Start())
	t.Cleanup(func() { tmuxCmd.Process.Kill(); tmuxCmd.Wait() })

	// 等子进程 exec 成 claude
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		procSnapshotFresh := func() bool {
			agent, _ := procAgent(pid)
			return agent == agentClaude
		}
		if procSnapshotFresh() {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	const sid = "33333333-2222-4333-8444-555555555555"
	must(t, os.MkdirAll(filepath.Join(claudeDir, "sessions"), 0o755))
	sess, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": sid, "cwd": root, "kind": "interactive", "status": "idle", "procStart": procStart(pid)})
	must(t, os.WriteFile(filepath.Join(claudeDir, "sessions", strconv.Itoa(pid)+".json"), sess, 0o600))

	f.terms = []*fakeOrcaTerm{
		{handle: "term_unv", ptyID: "r::" + root + "@@92eb6b4b", tabID: "tab1", leafID: "leaf1", path: root, unverifiable: true},
		{handle: "term_tmux", ptyID: "r::" + root + "@@12345678", tabID: "tab2", leafID: "leaf2", path: root, unverifiable: true},
	}

	s := newServer(&Config{Root: root, ClaudeDir: claudeDir, TmuxBin: noTmux(t), Password: "x"})
	var foundMain, foundTmux bool
	for _, ts := range s.tmuxSessions() {
		if ts.Name == "orca-92eb6b4b" && ts.Agent == agentClaude && ts.SessionID == sid {
			foundMain = true
		}
		if ts.Name == "orca-12345678" {
			foundTmux = true
		}
	}
	if !foundMain {
		t.Fatal("环境兜底没有按 ORCA_TERMINAL_HANDLE 找回 unverifiable 的 Orca 终端")
	}
	if foundTmux {
		t.Fatal("跑在 TMUX 里的进程不该被认成 Orca 终端")
	}

	// 模拟 Orca 重启导致 handle 换了（term_unv → term_rotated），且清掉持久化缓存：按 ORCA_PANE_KEY 仍应找回
	must(t, os.Remove(filepath.Join(state, "orca-pids.json")))
	f.mu.Lock()
	f.terms[0].handle = "term_rotated"
	f.mu.Unlock()
	s2 := newServer(&Config{Root: root, ClaudeDir: claudeDir, TmuxBin: noTmux(t), Password: "x"})
	if !s2.tmuxHas("orca-92eb6b4b") {
		t.Fatal("handle 换掉后按 ORCA_PANE_KEY 兜底没有找回终端")
	}
}

// 终端仍在 terminal.list 里但拿不到 shellPid 时，orca-names.json 里的名字不能被误清；
// 以及就算 orca-names.json 没记录，rcweb 起的 exec sh <stateDir>/orca/<name>.sh 也能自愈找回原名
func TestOrcaNamesPreservedAndScriptNameRecovered(t *testing.T) {
	f := newFakeOrca(t)
	state := t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", state)
	root := t.TempDir()

	ptyID := "r::" + root + "@@aaaaaaaa"
	f.terms = []*fakeOrcaTerm{{handle: "term_nopid", ptyID: ptyID, path: root, unverifiable: true}}

	s := newServer(&Config{Root: root, TmuxBin: noTmux(t), Password: "x"})
	// 故意放一条超过 orcaFresh 的老记录，验证 prune 看的是 terminal.list 而不是筛完 pid 后的 terms
	s.orca.names.mu.Lock()
	s.orca.names.M[ptyID] = orcaNameEntry{Name: "ag-demoapp-f413ab80", At: time.Now().Add(-time.Hour).UnixMilli()}
	s.orca.names.saveLocked()
	s.orca.names.mu.Unlock()

	_ = s.tmuxSessions()
	if name, ok := s.orca.names.get(ptyID); !ok || name != "ag-demoapp-f413ab80" {
		t.Fatalf("终端还在 terminal.list 里，orca-names.json 不该被 prune: %q %v", name, ok)
	}

	// 验证 orcaScriptName：跑着 sh <stateDir>/orca/<name>.sh 的进程能恢复会话名
	scripts := filepath.Join(state, "orca")
	must(t, os.MkdirAll(scripts, 0o700))
	script := filepath.Join(scripts, "ag-demoapp-f413ab80.sh")
	must(t, os.WriteFile(script, []byte("#!/bin/sh\n/bin/sleep 30\n"), 0o700))
	cmd := exec.Command("/bin/sh", script)
	must(t, cmd.Start())
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	time.Sleep(100 * time.Millisecond)
	if got := orcaScriptName(cmd.Process.Pid); got != "ag-demoapp-f413ab80" {
		t.Fatalf("orcaScriptName = %q, 要 ag-demoapp-f413ab80", got)
	}
}
