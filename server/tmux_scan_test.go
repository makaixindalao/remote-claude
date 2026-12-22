package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAgentOfArgs(t *testing.T) {
	for _, c := range []struct {
		comm  string
		args  []string
		agent string
		cli   bool
	}{
		{"claude", []string{"/usr/local/bin/claude", "--resume", "abc"}, "claude", true},
		{"claude", []string{"claude"}, "claude", true},
		{"codex", []string{"/root/.codex/bin/codex", "resume", "x"}, "codex", true},
		{"grok", []string{"grok", "--always-approve"}, "grok", true},
		{"omp", []string{"/usr/local/bin/omp", "--resume", "019abc"}, "omp", true},
		{"omp", []string{"omp", "--yolo"}, "omp", true},
		{"bun", []string{"bun", "/root/.bun/install/global/node_modules/@oh-my-pi/pi-coding-agent/bin/omp.js"}, "omp", true},
		{"omp", []string{"omp", "--mode", "rpc"}, "", true},
		{"omp", []string{"omp", "-p", "hi"}, "", true},
		{"omp", []string{"omp", "gc"}, "", true},
		{"omp", []string{"omp", "--model", "anthropic/claude-sonnet", "stats"}, "", true},
		{"omp", []string{"omp", "-C", "/tmp", "config"}, "", true},
		{"opencode", []string{"/opt/homebrew/bin/opencode", "/tmp"}, "opencode", true},
		{"opencode", []string{"opencode", "--session", "ses_abc123", "--auto"}, "opencode", true},
		{"opencode", []string{"opencode", "mini"}, "opencode", true},
		{"opencode", []string{"opencode", "run", "--format", "json", "hi"}, "", true},
		{"opencode", []string{"opencode", "--log-level", "debug", "run", "--format", "json", "hi"}, "", true},
		{"opencode", []string{"opencode", "--server", "http://127.0.0.1:4096", "models"}, "", true},
		{"opencode", []string{"opencode", "--completions", "zsh"}, "", true},
		{"opencode", []string{"opencode", "serve", "--port", "4096"}, "", true},
		{"opencode", []string{"opencode", "models"}, "", true},
		// npm 装的：node / bun 跑包里的脚本，但不能误认含类似前缀的普通项目脚本
		{"node", []string{"node", "/usr/lib/node_modules/@openai/codex/bin/codex.js"}, "codex", true},
		{"bun", []string{"bun", "/root/.bun/install/global/node_modules/opencode-ai/bin/cli.js"}, "opencode", true},
		{"node", []string{"/usr/bin/node", "/srv/app/server.js"}, "", false},
		{"node", []string{"node", "/srv/opencode-ui/index.js"}, "", false},
		{"bun", []string{"bun", "/srv/omp-tools/run.ts"}, "", false},
		{"node", []string{"node", "/home/dev/opencode/server.js"}, "", false},
		// Remote Control、--print 不是对话，底下也不用再看
		{"claude", []string{"/usr/local/bin/claude", "rc", "--name", "x"}, "", true},
		{"claude", []string{"claude", "remote-control"}, "", true},
		{"claude", []string{"claude", "--model", "opus", "-p", "hi"}, "", true},
		{"bash", []string{"-bash"}, "", false},
		{"vim", []string{"vim", "claude.md"}, "", false},
		{"", nil, "", false},
	} {
		if agent, cli := agentOfArgs(c.comm, c.args); agent != c.agent || cli != c.cli {
			t.Errorf("%s %v: got %q %v, want %q %v", c.comm, c.args, agent, cli, c.agent, c.cli)
		}
	}
}

func TestIdleShell(t *testing.T) {
	if _, ok := procChildren(os.Getpid()); !ok {
		t.Skip("这台机器看不了 /proc/<pid>/task/*/children")
	}
	start := func(args ...string) (*exec.Cmd, func(string)) {
		cmd := exec.Command(args[0], args[1:]...)
		in, err := cmd.StdinPipe()
		must(t, err)
		must(t, cmd.Start())
		t.Cleanup(func() { in.Close(); cmd.Process.Kill(); cmd.Wait() })
		return cmd, func(s string) { in.Write([]byte(s)) }
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for i := 0; i < 100 && !ok(); i++ {
			time.Sleep(20 * time.Millisecond)
		}
		if !ok() {
			t.Fatal(what)
		}
	}
	// 交互式 shell，什么都没跑
	sh, typeIn := start("sh")
	wait("空 shell 应该算闲着", func() bool { return idleShell(sh.Process.Pid) })
	// 起了后台任务就不算
	typeIn("sleep 30 &\n")
	wait("有后台任务的 shell 不算闲着", func() bool { return !idleShell(sh.Process.Pid) })
	// 跑脚本 / 命令的 shell、不是 shell 的都不算
	c, _ := start("sh", "-c", "sleep 30; true")
	wait("起来", func() bool { return len(procArgs(c.Process.Pid)) > 0 })
	sl, _ := start("sleep", "30")
	wait("起来", func() bool { return len(procArgs(sl.Process.Pid)) > 0 })
	if idleShell(c.Process.Pid) || idleShell(sl.Process.Pid) || idleShell(1<<30) {
		t.Error("sh -c、sleep、不存在的进程都不该算闲着的 shell")
	}
}

// 真的 tmux：手动起的 claude（没挂 hooks）被认出来当对话，状态跟着它自己记的走；闲着的 shell 到时间关掉，别的不动
func TestScanAndReapRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	if _, ok := procChildren(os.Getpid()); !ok {
		t.Skip("这台机器看不了 /proc/<pid>/task/*/children")
	}
	tmuxTmp(t) // 自己的 tmux server，不碰机器上在跑的
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	t.Setenv("SHELL", "/bin/sh")
	root := t.TempDir()
	proj := filepath.Join(root, "app")
	must(t, os.MkdirAll(proj, 0o755))
	cfg := &Config{Root: root, Projects: []string{"app"}, ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), TmuxBin: "tmux", Password: "x"}
	s := newServer(cfg)
	var notices []Notice
	s.status.onNotice = func(n Notice) { notices = append(notices, n) }
	defer s.tmux("kill-server").Run()

	// 假 claude / codex：改了名的 sleep
	bin := t.TempDir()
	sleep, err := exec.LookPath("sleep")
	must(t, err)
	for _, name := range []string{"claude", "codex"} {
		if runtime.GOOS == "darwin" { // 系统自带的程序拷出来签名就对不上了，一起来就被杀；软链过去，命令行上照样是这个名字
			must(t, os.Symlink(sleep, filepath.Join(bin, name)))
			continue
		}
		data, err := os.ReadFile(sleep)
		must(t, err)
		must(t, os.WriteFile(filepath.Join(bin, name), data, 0o755))
	}
	newSession := func(name string, command ...string) {
		t.Helper()
		args := append([]string{"new-session", "-d", "-s", name, "-c", proj, "-x", "80", "-y", "20"}, command...)
		if out, err := s.tmux(args...).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	newSession("cc-app", filepath.Join(bin, "claude")+" 300")
	newSession("cx-app", filepath.Join(bin, "codex")+" 300")
	newSession("job", "sleep 300")
	newSession("idle") // 空 shell
	newSession("busy") // shell 里跑着东西
	must(t, s.tmux("send-keys", "-t", "=busy:", "sleep 300", "Enter").Run())

	find := func(name string) TmuxSession {
		t.Helper()
		for _, x := range s.tmuxSessions() {
			if x.Name == name {
				return x
			}
		}
		t.Fatalf("没有 tmux 会话 %s", name)
		return TmuxSession{}
	}
	// 等窗格里的程序都起来
	for i := 0; i < 100; i++ {
		kids, _ := procChildren(find("busy").pid)
		if a, _ := paneAgent(find("cc-app").pid); a == agentClaude && len(kids) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// claude 自己记的 sessions/<pid>.json
	_, pid := paneAgent(find("cc-app").pid)
	const sid = "11111111-2222-4333-8444-555555555555"
	writeProc := func(status, waitingFor string) {
		t.Helper()
		data, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": sid, "cwd": proj, "kind": "interactive",
			"status": status, "waitingFor": waitingFor, "procStart": procStart(pid)})
		must(t, os.MkdirAll(filepath.Join(cfg.ClaudeDir, "sessions"), 0o755))
		must(t, os.WriteFile(filepath.Join(cfg.ClaudeDir, "sessions", strconv.Itoa(pid)+".json"), data, 0o600))
	}
	transcript := filepath.Join(cfg.ClaudeDir, "projects", mangle(proj), sid+".jsonl")
	must(t, os.MkdirAll(filepath.Dir(transcript), 0o755))
	must(t, os.WriteFile(transcript, []byte(`{"type":"user","cwd":"`+proj+`","message":{"role":"user","content":"修一下登录"}}`+"\n"), 0o600))

	// 还没有那个文件：认得出是 claude，但当不了对话
	if c := find("cc-app"); c.Agent != agentClaude || c.Chat || c.Status != "" {
		t.Fatalf("没有 sessions 文件时: %+v", c)
	}
	// 进程号对不上（被别的进程重用了）的文件不认
	stale, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": sid, "cwd": proj, "status": "busy", "procStart": "1"})
	must(t, os.MkdirAll(filepath.Join(cfg.ClaudeDir, "sessions"), 0o755))
	must(t, os.WriteFile(filepath.Join(cfg.ClaudeDir, "sessions", strconv.Itoa(pid)+".json"), stale, 0o600))
	if c := find("cc-app"); c.Chat || c.Agent != agentClaude {
		t.Fatalf("对不上的文件: %+v", c)
	}
	writeProc("busy", "")
	c := find("cc-app")
	if !c.Chat || c.Agent != agentClaude || c.Status != "running" || c.SessionID != sid || c.Title != "修一下登录" {
		t.Fatalf("认出来的 claude: %+v", c)
	}
	// 名称：claude 设在窗格标题上的那个比会话文件里的第一句话优先；手动改的最优先，清掉回到自动的；
	// claude 还没起名（标题是 Claude Code）、标题不是它设的，都用会话文件里的
	paneTitle := func(title string) {
		t.Helper()
		must(t, s.tmux("select-pane", "-t", "=cc-app:", "-T", title).Run())
	}
	rename := func(title string) {
		t.Helper()
		rec := httptest.NewRecorder()
		body, _ := json.Marshal(map[string]string{"id": sid, "title": title})
		if s.handleSessionTitle(rec, httptest.NewRequest("POST", "/api/session/title", bytes.NewReader(body))); rec.Code != 200 {
			t.Fatalf("改名: %d %s", rec.Code, rec.Body)
		}
	}
	paneTitle("◐ 登录修复")
	if c := find("cc-app"); c.Title != "登录修复" || s.chatList()[0].Title != "登录修复" {
		t.Fatalf("claude 起的名称: %+v", c)
	}
	rename("我改的名字")
	if c := find("cc-app"); c.Title != "我改的名字" || s.chatList()[0].Title != "我改的名字" {
		t.Fatalf("手动改的名称: %+v", c)
	}
	if info, ok := s.findSession(proj, agentClaude, sid); !ok || info.Title != "我改的名字" {
		t.Fatalf("会话记录里的名称: %+v", info)
	}
	rename("")
	if c := find("cc-app"); c.Title != "登录修复" {
		t.Fatalf("清掉手动的: %+v", c)
	}
	for _, title := range []string{"✳ Claude Code", "dev"} {
		paneTitle(title)
		if c := find("cc-app"); c.Title != "修一下登录" {
			t.Fatalf("窗格标题 %q 时: %+v", title, c)
		}
	}
	paneTitle("✳ 登录修复")
	if a, _ := s.status.get("cc-app"); !a.Scanned || a.Pid != pid || s.transcriptPath(a) != transcript {
		t.Fatalf("状态: %+v", a)
	}
	// 对话列表：扫出来的 claude 和 codex（codex 还没说过话，也能当网页对话）
	if l := s.chatList(); len(l) != 2 || l[0].ID != "cc-app" || l[1].ID != "cx-app" || l[1].Agent != agentCodex || len(notices) != 0 {
		t.Fatalf("对话列表 %+v 通知 %+v", l, notices)
	}
	// 做完了 → 已完成 + 通知；等你 → 通知
	writeProc("idle", "")
	if c := find("cc-app"); c.Status != "done" || len(notices) != 1 || notices[0].Kind != "done" || notices[0].Tmux != "cc-app" {
		t.Fatalf("做完: %+v %+v", c, notices)
	}
	writeProc("waiting", "dialog open")
	if c := find("cc-app"); c.Status != "waiting" || len(notices) != 2 || notices[1].Kind != "waiting" || c.Detail != "有个对话框开着" {
		t.Fatalf("等你: %+v %+v", c, notices)
	}
	// 认出来以后那个文件一时读不成（claude 正在改写）：不当成对话没了
	must(t, os.WriteFile(filepath.Join(cfg.ClaudeDir, "sessions", strconv.Itoa(pid)+".json"), []byte(`{"pid":`), 0o600))
	if c := find("cc-app"); !c.Chat || c.Status != "waiting" {
		t.Fatalf("文件读不成时: %+v", c)
	}
	writeProc("idle", "")

	// 进程还忙着，但会话文件里这一轮已经收尾了（只剩后台的子代理在跑）：后台运行中，不是运行中
	appendLine := func(line string) {
		t.Helper()
		f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
		must(t, err)
		f.WriteString(line + "\n")
		f.Close()
	}
	appendLine(`{"type":"user","message":{"role":"user","content":"再修一个"}}`)
	writeProc("busy", "")
	if c := find("cc-app"); c.Status != "running" {
		t.Fatalf("这一轮在跑: %+v", c)
	}
	appendLine(`{"type":"assistant","message":{"role":"assistant","model":"claude-haiku-4-5","content":[{"type":"text","text":"派了个子代理"}]}}`)
	appendLine(`{"type":"system","subtype":"turn_duration","durationMs":900}`)
	n := len(notices)
	if c := find("cc-app"); c.Status != "background" || len(notices) != n {
		t.Fatalf("这一轮完了、进程还忙着: %+v 通知 %+v", c, notices[n:])
	}
	// claude 记成 shell（后台的命令 / 监视在跑）也是后台运行中，多扫几遍也不变
	writeProc("shell", "")
	find("cc-app")
	if c := find("cc-app"); c.Status != "background" || len(notices) != n {
		t.Fatalf("shell: %+v 通知 %+v", c, notices[n:])
	}
	writeProc("idle", "")
	if c := find("cc-app"); c.Status != "done" || len(notices) != n+1 {
		t.Fatalf("后台的也完了: %+v 通知 %+v", c, notices[n:])
	}

	// 开着对话页时，看后台任务那一下读到的新行也要推给页面（不能被它吃掉），而且只推一次
	rm, sub, _, ok := s.chats.subscribe("cc-app")
	if !ok {
		t.Fatal("订阅不上")
	}
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0)
	must(t, err)
	f.WriteString(`{"type":"assistant","message":{"role":"assistant","model":"claude-haiku-4-5","content":[{"type":"text","text":"修好了"}]}}` + "\n")
	f.Close()
	s.chats.hasBackground("cc-app")
	time.Sleep(900 * time.Millisecond) // follow 也转两轮
	s.chats.unsubscribe(rm, sub)
	pushed := 0
	for b := range sub.ch {
		if strings.Contains(string(b), `"type":"entry"`) && strings.Contains(string(b), "修好了") {
			pushed++
		}
	}
	if pushed != 1 {
		t.Fatalf("新的一条回复推了 %d 次", pushed)
	}

	// codex：还没说过话（没有会话文件）也记下来，是个能发消息的网页对话，闲着
	if x := find("cx-app"); x.Agent != agentCodex || !x.Chat || x.Status != "idle" || x.SessionID != "" {
		t.Fatalf("codex: %+v", x)
	}
	if a, ok := s.status.chat("cx-app"); !ok || !a.Scanned || a.Pid == 0 || a.Cwd == "" {
		t.Fatalf("codex 的状态: %+v %v", a, ok)
	}
	// 普通终端：只有空 shell 算闲着，会被自动关
	if x := find("idle"); x.Agent != "" || x.ExpiresAt != x.LastActive+(defaultTermIdleHours*time.Hour).Milliseconds() {
		t.Fatalf("空 shell: %+v", x)
	}
	for _, name := range []string{"busy", "job", "cc-app", "cx-app"} {
		if x := find(name); x.ExpiresAt != 0 {
			t.Errorf("%s 不该自动关: %+v", name, x)
		}
	}
	s.reapTerminals(time.Now().UnixMilli()) // 还没到时间
	if !s.tmuxHas("idle") {
		t.Fatal("没到时间就关了")
	}
	s.reapTerminals(time.Now().Add(25 * time.Hour).UnixMilli())
	for name, alive := range map[string]bool{"idle": false, "busy": true, "job": true, "cc-app": true, "cx-app": true} {
		if s.tmuxHas(name) != alive {
			t.Errorf("%s: 还在=%v，应该是 %v", name, !alive, alive)
		}
	}
	// 对话：停着的到时间自动归档（结束 tmux 会话，会话记录标成已归档）；有页面开着的不动
	week := (defaultChatArchiveDays * 24 * time.Hour).Milliseconds()
	for _, name := range []string{"cc-app", "cx-app"} {
		if x := find(name); x.Used == 0 || x.ArchiveAt != x.Used+week {
			t.Errorf("%s 该在 %d 天后归档: %+v", name, defaultChatArchiveDays, x)
		}
	}
	for _, name := range []string{"busy", "job"} {
		if x := find(name); x.ArchiveAt != 0 {
			t.Errorf("%s 是终端，不归档: %+v", name, x)
		}
	}
	// 报 hooks 的 claude（rcweb 起的那种）：有会话 ID，归档时记上
	newSession("cc-hook", filepath.Join(bin, "claude")+" 300")
	s.status.event("cc-hook", agentClaude, hookInput{Event: "SessionStart", SessionID: "hook-sid", Cwd: proj})
	if x := find("cc-hook"); x.Status != "idle" || x.ArchiveAt != x.Used+week {
		t.Fatalf("cc-hook: %+v", x)
	}
	s.status.watch("cc-app", true)
	s.reapTerminals(time.Now().UnixMilli() + week + time.Hour.Milliseconds())
	if s.tmuxHas("cx-app") || s.tmuxHas("cc-hook") || !s.archive.has("hook-sid") {
		t.Errorf("没归档: cx-app 还在=%v cc-hook 还在=%v", s.tmuxHas("cx-app"), s.tmuxHas("cc-hook"))
	}
	if _, ok := s.status.get("cc-hook"); ok {
		t.Error("cc-hook 的状态没清掉")
	}
	if !s.tmuxHas("cc-app") || s.archive.has(sid) {
		t.Error("开着对话页的 cc-app 不该归档")
	}
	s.status.watch("cc-app", false)
	if x := find("cc-app"); x.ArchiveAt < time.Now().UnixMilli()+week-time.Minute.Milliseconds() {
		t.Errorf("看过以后重新计时: %+v", x)
	}

	// 关掉自动清理
	newSession("idle2")
	for i := 0; i < 100 && find("idle2").ExpiresAt == 0; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	zero := 0
	must(t, s.settings.update(func(v *Settings) { v.TermIdleHours = &zero }))
	if x := find("idle2"); x.ExpiresAt != 0 {
		t.Errorf("关了自动清理: %+v", x)
	}

	// 手动关终端；Remote Control 的会话不让在这儿关
	kill := func(name string) int {
		r := httptest.NewRequest("DELETE", "/api/tmux/"+name, nil)
		r.SetPathValue("name", name)
		w := httptest.NewRecorder()
		s.handleTmuxKill(w, r)
		return w.Code
	}
	newSession(rcSession, "sleep 300")
	if kill("job") != 200 || s.tmuxHas("job") || kill("job") != 404 || kill(rcSession) != 409 || !s.tmuxHas(rcSession) {
		t.Error("手动关终端不对")
	}

	// 删除对话：关掉 tmux 会话，会话记录进回收站
	r := httptest.NewRequest("DELETE", "/api/chats/cc-app?delete=1", nil)
	r.SetPathValue("id", "cc-app")
	w := httptest.NewRecorder()
	s.handleCloseChat(w, r)
	var resp struct{ Trash string }
	json.Unmarshal(w.Body.Bytes(), &resp)
	if w.Code != 200 || s.tmuxHas("cc-app") || resp.Trash == "" {
		t.Fatalf("删除对话: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(transcript); err == nil {
		t.Error("会话记录还在原地")
	}
	if _, err := os.Stat(filepath.Join(resp.Trash, sid+".jsonl")); err != nil {
		t.Errorf("回收站里没有: %v", err)
	}
	if _, ok := s.status.get("cc-app"); ok {
		t.Error("状态没清掉")
	}
}

// 挂着 hooks 的不扫；扫出来的之后收到 hook 就改按 hooks 记
func TestScannedVsHooks(t *testing.T) {
	st := newStatusStore(t.TempDir())
	c := scanInfo{Agent: agentClaude, Pid: 7, SessionID: "s1", Cwd: "/w/app", Status: "busy"}
	st.scanned("a", c, "标题")
	if a, _ := st.get("a"); !a.Scanned || a.Status != "running" || a.Title != "标题" {
		t.Fatalf("%+v", a)
	}
	st.event("a", agentClaude, hookInput{Event: "Stop", SessionID: "s1"})
	c.Status = "busy"
	st.scanned("a", c, "")
	if a, _ := st.get("a"); a.Scanned || a.Status != "done" {
		t.Fatalf("收到 hook 以后不该再按扫的改: %+v", a)
	}
	st.dropScanned("a")
	if _, ok := st.get("a"); !ok {
		t.Error("hooks 报着的不该被 dropScanned 删掉")
	}
	// 后台还有活：不算做完
	st.scanned("b", scanInfo{Agent: agentClaude, Pid: 8, SessionID: "s2", Status: "busy"}, "")
	st.scanned("b", scanInfo{Agent: agentClaude, Pid: 8, SessionID: "s2", Status: "shell"}, "")
	if a, _ := st.get("b"); a.Status != "background" {
		t.Fatalf("%+v", a)
	}
	// running 很久没输出：扫出来的不按输出猜
	st.scanned("c", scanInfo{Agent: agentClaude, Pid: 9, SessionID: "s3", Status: "busy"}, "")
	st.mu.Lock()
	st.m["c"].Since = time.Now().Add(-time.Hour).UnixMilli()
	st.mu.Unlock()
	old := time.Now().Add(-time.Hour).UnixMilli()
	out := st.sync([]TmuxSession{{Name: "a"}, {Name: "b"}, {Name: "c"}}, map[string]int64{"c": old}, nil)
	if out["c"].Status != "running" {
		t.Fatalf("%+v", out["c"])
	}
}

func TestPromptSuggestion(t *testing.T) {
	border := "\x1b[38;2;136;136;136m" + strings.Repeat("─", 40)
	pane := func(prompt ...string) string {
		return "● 改好了\n" + border + "\n" + strings.Join(prompt, "\n") + "\n" + border + "\n  [Haiku 4.5] │ alpha\n"
	}
	for _, c := range []struct{ pane, want string }{
		// 真 claude 上抓下来的：❯ 后面是不换行空格，建议是淡色（SGR 2）
		{pane("\x1b[39m❯ \x1b[2mpython3 hello.py Alice\x1b[0m"), "python3 hello.py Alice"},
		{pane("\x1b[39m❯ "), ""},
		{pane("\x1b[39m❯ \x1b[2mTry \"how do I log an error?\"\x1b[0m"), ""}, // 使用提示不是建议
		{pane("\x1b[39m❯ 打了一半的字"), ""},                                       // 真打了字
		{pane("\x1b[39m❯ \x1b[2mrun the tests and then\x1b[0m", "  \x1b[2mcommit the fix\x1b[0m"), "run the tests and then commit the fix"},
		{pane("\x1b[39m❯ \x1b[2m把这两个问题都修了，然后\x1b[0m", "  \x1b[2m跑一遍全量测试\x1b[0m"), "把这两个问题都修了，然后跑一遍全量测试"},
		{"没有输入框（弹着对话框）\n❯ 1. Yes\n", ""},
	} {
		if got := promptSuggestion(c.pane); got != c.want {
			t.Errorf("got %q, want %q\n%q", got, c.want, c.pane)
		}
	}
}

// 会话文件里看主对话这一轮收尾了没有：claude 自己记的 busy 在「只剩后台子代理在跑」时也是 busy
func TestTurnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	rm := &room{}
	add := func(line string, want bool) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		must(t, err)
		f.WriteString(line + "\n")
		f.Close()
		rm.syncLocked(path)
		if rm.turnOpen != want {
			t.Fatalf("%s\nturnOpen = %v, want %v", line, rm.turnOpen, want)
		}
	}
	add(`{"type":"user","message":{"role":"user","content":"修一下"}}`, true)
	add(`{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"tool_use","id":"t1","name":"Agent","input":{"run_in_background":true}}]}}`, true)
	add(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"launched"}]}}`, true)
	add(`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"子代理在干活"}]}}`, true)
	add(`{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"派出去了"}]}}`, true)
	add(`{"type":"system","subtype":"turn_duration","durationMs":1200}`, false)
	// 这一轮完了以后：子代理还在写、本地命令的回显、杂项记录都不算又开了一轮
	add(`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"还在干"}]}}`, false)
	add(`{"type":"user","message":{"role":"user","content":"<command-name>/effort</command-name>\n<command-args>xhigh</command-args>"}}`, false)
	add(`{"type":"user","message":{"role":"user","content":"<local-command-stdout>Set effort level to xhigh</local-command-stdout>"}}`, false)
	add(`{"type":"last-prompt"}`, false)
	// 后台的做完了，通知进来，claude 接着处理：又开了一轮
	add(`{"type":"user","message":{"role":"user","content":"<task-notification>\n<task-id>a1</task-id>\n<status>completed</status>\n</task-notification>"}}`, true)
	add(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`, false)
	// 监视（Monitor）那一行也要过得了 syncLocked 的筛子、记进后台任务的表
	add(`{"type":"assistant","timestamp":"2026-10-05T03:11:29Z","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"tool_use","id":"m1","name":"Monitor","input":{"description":"盯着审查","command":"sleep 99"}}]}}`, true)
	add(`{"type":"user","toolUseResult":{"taskId":"b1"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"m1","content":"started"}]}}`, true)
	rm.shells = 1
	if got := rm.runningTasksLocked(); len(got) != 1 || got[0].Type != "monitor" || got[0].Description != "盯着审查" {
		t.Fatalf("后台任务: %+v", got)
	}
}

// 扫出来的 claude 在干嘛：没有 hooks 报，按会话文件的尾巴算
func TestScannedActivity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	rm := &room{}
	add := func(line, want string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		must(t, err)
		f.WriteString(line + "\n")
		f.Close()
		rm.syncLocked(path)
		if got := rm.activityLocked(); got != want {
			t.Fatalf("%s\nactivity = %q, want %q", line, got, want)
		}
	}
	use := func(id, name string) string {
		return `{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":{}}]}}`
	}
	result := func(id string) string {
		return `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"ok"}]}}`
	}
	// 上一轮留下的没回结果的调用（被打断的）不算这一轮的
	add(use("t0", "Read"), "tool:Read")
	add(`{"type":"user","message":{"role":"user","content":"修一下"}}`, "thinking")
	add(`{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"thinking","thinking":"想想"}]}}`, "thinking")
	add(use("t1", "Bash"), "tool:Bash")
	add(result("t1"), "thinking")
	// 并行调用：回来一个，另一个还在跑
	add(use("t2", "Grep"), "tool:Grep")
	add(use("t3", "Agent"), "tool:Agent")
	add(result("t2"), "tool:Agent")
	// 子代理内部的来回、插进这一轮的话都不改变主对话在等 Agent
	add(`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"子代理在干活"}]}}`, "tool:Agent")
	add(`{"type":"attachment","attachment":{"type":"queued_command","commandMode":"prompt","prompt":"顺便看下日志"}}`, "tool:Agent")
	add(result("t3"), "thinking")
	add(`{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"改好了"}]}}`, "text")
}

func TestScannedBackground(t *testing.T) {
	st := newStatusStore(t.TempDir())
	var notices []Notice
	st.onNotice = func(n Notice) { notices = append(notices, n) }
	c := scanInfo{Agent: agentClaude, Pid: 7, SessionID: "s1", Cwd: "/w/app", Status: "busy"}
	step := func(status, want string, wantNotices int) {
		t.Helper()
		c.Status = status
		st.scanned("a", c, "")
		if a, _ := st.get("a"); a.Status != want || len(notices) != wantNotices {
			t.Fatalf("%s: %+v 通知 %+v", status, a, notices)
		}
	}
	step("busy", "running", 0)
	// 这一轮完了、后台的命令 / 监视还在跑（claude 记成 shell）：后台运行中，不发「做完了」
	step("shell", "background", 0)
	// 后台的做完了，claude 接着处理 → 运行中 → 做完（这时才通知）
	step("busy", "running", 0)
	step("idle", "done", 1)
	// 做完以后后台又有活（已经看过、标成空闲的也一样）：照样标后台运行中；后台的也完了才算做完
	step("shell", "background", 1)
	step("idle", "done", 2)
	st.watch("a", true) // 看过了 → 空闲
	step("shell", "background", 2)
	step("idle", "idle", 2) // 正看着：不通知
	// 刚认出来时就是后台运行中的：不通知
	st.scanned("z", scanInfo{Agent: agentClaude, Pid: 9, SessionID: "s9", Status: "shell"}, "")
	if a, _ := st.get("z"); a.Status != "background" || len(notices) != 2 {
		t.Fatalf("%+v %+v", a, notices)
	}
}
