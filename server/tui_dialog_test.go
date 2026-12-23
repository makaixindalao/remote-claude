package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 窄窗格里一个比一屏高的 Bash 权限确认（上半截在滚动历史里），照 claude 2.1 的样子写的
const dialogBash = `  ⎿  Running…
     (ctrl+b ctrl+b (twice) to run in background)

───────────────────────────────────────────────────
 Bash command · from the general-purpose agent

   │ S=/tmp/scratch;
   │ for n in a b; do rm -f
   │ $S/$n/out.txt; done
   │   echo done
   清掉两棵树里的临时文件

 │ Dangerous rm operation on possibly-empty
 │ variable path: $S/$n/out.txt

 Do you want to proceed?
 ❯ 1. Yes
   2. No

 Esc to cancel · Tab to amend
`

func TestParseDialog(t *testing.T) {
	d, ok := parseDialog(dialogBash)
	if !ok {
		t.Fatal("没认出来")
	}
	if d.Title != "Bash command · from the general-purpose agent" || d.Question != "Do you want to proceed?" || d.Hint != "Esc to cancel · Tab to amend" {
		t.Fatalf("标题 %q 问句 %q 提示 %q", d.Title, d.Question, d.Hint)
	}
	wantBody := "S=/tmp/scratch;\nfor n in a b; do rm -f\n$S/$n/out.txt; done\n  echo done\n清掉两棵树里的临时文件\n\nDangerous rm operation on possibly-empty\nvariable path: $S/$n/out.txt"
	if d.Body != wantBody {
		t.Fatalf("正文 = %q", d.Body)
	}
	if len(d.Options) != 2 || d.Options[0] != (DialogOption{N: 1, Label: "Yes"}) || d.Options[1] != (DialogOption{N: 2, Label: "No"}) || d.Cursor != 0 {
		t.Fatalf("选项 = %+v 光标 %d", d.Options, d.Cursor)
	}
	if d.Approve != 1 {
		t.Fatalf("这是权限确认，同意是 1 号：%d", d.Approve)
	}

	// 光标挪到别的项上还是同一个对话框；内容变了就不是了
	moved := strings.Replace(strings.Replace(dialogBash, " ❯ 1. Yes", "   1. Yes", 1), "   2. No", " ❯ 2. No", 1)
	d2, ok := parseDialog(moved)
	if !ok || d2.ID != d.ID || d2.Cursor != 1 || d2.Approve != 1 {
		t.Fatalf("挪了光标：%+v %v", d2, ok)
	}
	if d3, _ := parseDialog(strings.Replace(dialogBash, "out.txt; done", "all.txt; done", 1)); d3.ID == d.ID {
		t.Fatal("命令不一样了，指纹该变")
	}

	// 选项折行、带说明；三个选项
	edit := `────────────────────────────────────────
 Edit file
 src/app.ts
╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌
 12 -  const a = 1
 12 +  const a = 2
╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌
 Do you want to make this edit to app.ts?
   1. Yes
 ❯ 2. Yes, allow all edits during this
      session (shift+tab)
   3. No

 Esc to cancel
`
	d, ok = parseDialog(edit)
	if !ok || d.Title != "Edit file" || d.Question != "Do you want to make this edit to app.ts?" || len(d.Options) != 3 || d.Cursor != 1 || d.Approve != 1 {
		t.Fatalf("改文件的确认：%+v %v", d, ok)
	}
	// 折下来的字接回选项里（窗格 40 格宽，"session" 在上一行放不下）
	if d.Options[1].Label != "Yes, allow all edits during this session (shift+tab)" || d.Options[1].Desc != "" || d.Options[2].Label != "No" {
		t.Fatalf("选项 = %+v", d.Options)
	}
	// 分隔用的虚线不留在正文里
	if d.Body != "src/app.ts\n\n12 -  const a = 1\n12 +  const a = 2" {
		t.Fatalf("正文 = %q", d.Body)
	}

	// 词中间硬折的直接接上；上一行没写满的是这一项的说明
	wrap := "──────────────────────────────\n Bash command\n ls\n Do you want to proceed?\n ❯ 1. Yes\n   2. Yes, and always allow /a/b\n      /c/d from this project\n   3. No\n"
	if d, _ := parseDialog(wrap); len(d.Options) != 3 || d.Options[1].Label != "Yes, and always allow /a/b/c/d from this project" || d.Options[1].Desc != "" {
		t.Fatalf("硬折：%+v", d.Options)
	}
	ask := "──────────────────────────────────────────────────\n ☐ 库\n\n 用哪个库？\n\n ❯ 1. React\n      生态最大\n   2. Vue\n      上手快，\n      文档好\n\n Enter to select\n"
	d, ok = parseDialog(ask)
	if !ok || d.Question != "用哪个库？" || d.Approve != 0 || len(d.Options) != 2 || d.Options[0] != (DialogOption{N: 1, Label: "React", Desc: "生态最大"}) || d.Options[1].Desc != "上手快， 文档好" {
		t.Fatalf("提问：%+v %v", d, ok)
	}

	// 不是权限确认的列表认得出来，但不会自动同意
	for name, text := range map[string]string{
		"选模型":       "──────────────────────────────\n Select model\n Switch between Claude models.\n\n ❯ 1. Default (recommended)  Opus\n   2. Sonnet                 Sonnet\n\n Enter to confirm · Esc to exit\n",
		"信任目录":      "──────────────────────────────\n Do you trust the files in this folder?\n\n ❯ 1. Yes, proceed\n   2. No, exit\n",
		"审批计划":      "──────────────────────────────\n Ready to code?\n\n Would you like to proceed?\n\n ❯ 1. Yes, and bypass permissions\n   2. Yes, manually approve edits\n   3. No, keep planning\n",
		"第一项不是 Yes": "──────────────────────────────\n Bash command\n\n   ls\n\n Do you want to proceed?\n ❯ 1. No\n   2. Yes\n",
	} {
		d, ok := parseDialog(text)
		if !ok || len(d.Options) < 2 || d.Approve != 0 {
			t.Fatalf("%s：%+v %v", name, d, ok)
		}
	}

	// 认不出来的：没有光标、编号不是从 1 开始、光标在很上面（那是对话内容，不是现在弹着的）
	for name, text := range map[string]string{
		"没有光标":    "──────────────────────────────\n Pick one\n   1. A\n   2. B\n",
		"不从 1 开始": "──────────────────────────────\n Pick one\n ❯ 3. C\n   4. D\n",
		"在上面":     " ❯ 1. Yes\n   2. No\n" + strings.Repeat("some output\n", dialogLookBack+5),
		"空的":      "",
	} {
		if d, ok := parseDialog(text); ok {
			t.Fatalf("%s：不该认出来 %+v", name, d)
		}
	}

	// 对话框的顶不在取到的范围里：没有标题，正文留问句上面那一段
	d, ok = parseDialog("   │ rm -f x\n   清理\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n")
	if !ok || d.Title != "" || d.Body != "rm -f x\n清理" || d.Approve != 1 {
		t.Fatalf("没有顶：%+v %v", d, ok)
	}

	// 正文太长留后面的
	long := "──────────────────────────────\n Bash command\n\n" + strings.Repeat("   │ echo line\n", dialogBodyMax+50) + "\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n"
	d, ok = parseDialog(long)
	if lines := strings.Split(d.Body, "\n"); !ok || len(lines) != dialogBodyMax+1 || !strings.HasPrefix(lines[0], "…（前面还有 50 行") {
		t.Fatalf("长正文：%d 行，第一行 %q", len(strings.Split(d.Body, "\n")), strings.Split(d.Body, "\n")[0])
	}
}

// 拿真终端里取下来的文字试解析：
//
//	tmux capture-pane -p -S -600 -t <会话> > /tmp/pane.txt
//	RCWEB_DIALOG_FILE=/tmp/pane.txt go test -run TestParseDialogFile -v
func TestParseDialogFile(t *testing.T) {
	path := os.Getenv("RCWEB_DIALOG_FILE")
	if path == "" {
		t.Skip("没给 RCWEB_DIALOG_FILE")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := parseDialog(string(data))
	if !ok {
		t.Fatal("没认出对话框")
	}
	body := strings.Split(d.Body, "\n")
	t.Logf("id=%s 标题=%q 问句=%q 提示=%q 同意=%d 光标=%d", d.ID, d.Title, d.Question, d.Hint, d.Approve, d.Cursor)
	for _, o := range d.Options {
		t.Logf("  %d. %q %q", o.N, o.Label, o.Desc)
	}
	t.Logf("正文 %d 行：开头 %q … 结尾 %q", len(body), body[0], body[len(body)-1])
}

// 假的 TUI：画一个三个选项的确认框，认上下键和回车；回车以后把选了几号写进 out，换成输入框（对话框关了）
func fakeDialogTUI(out, question string) string {
	return `cur=1
label() { case $1 in 1) echo Yes;; 2) echo "Yes, and don't ask again";; 3) echo No;; esac; }
draw() {
  printf '\033[2J\033[H'
  printf '%s\n' '────────────────────' ' Bash command' '' '   rm -f build/x' '   清理' '' ' ` + question + `'
  for i in 1 2 3; do
    if [ $i = $cur ]; then printf ' ❯ %s. %s\n' $i "$(label $i)"; else printf '   %s. %s\n' $i "$(label $i)"; fi
  done
  printf '\n Esc to cancel\n'
}
stty -icanon -echo min 1 time 0
while :; do
  draw
  c=$(dd bs=1 count=1 2>/dev/null)
  case "$c" in
    "$(printf '\033')") dd bs=1 count=1 >/dev/null 2>&1; d=$(dd bs=1 count=1 2>/dev/null)
      case "$d" in A) [ $cur -gt 1 ] && cur=$((cur-1));; B) [ $cur -lt 3 ] && cur=$((cur+1));; esac;;
    "") echo $cur > ` + shq(out) + `
      printf '\033[2J\033[H────────────────────\n❯ \n────────────────────\n'
      cat > /dev/null;;
  esac
done`
}

// 真 tmux 里：网页上选第几项 → 终端里光标挪过去回车；权限确认到点自动选 Yes，暂停 / 终端页开着 / 不是在等 都不选
func TestDialogRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	tmuxTmp(t)
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	s := &Server{cfg: &Config{TmuxBin: "tmux"}, settings: newSettingsStore(stateDir())}
	s.status = newStatusStore(stateDir())
	s.chats = newChatHub(s)
	s.status.onChange = s.chats.changed
	var notices []Notice
	s.status.onNotice = func(n Notice) { notices = append(notices, n) }
	defer s.tmux("kill-server").Run()
	h := s.chats
	dir := t.TempDir()

	// 起一个弹着确认框的假 TUI，等认出来
	start := func(name string) (TUIDialog, string) {
		t.Helper()
		out := filepath.Join(dir, name)
		if b, err := s.tmux("new-session", "-d", "-s", name, "-x", "80", "-y", "24", "sh -c "+shq(fakeDialogTUI(out, "Do you want to proceed?"))).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, b)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if d, ok := s.readDialog(name); ok && len(d.Options) == 3 {
				return d, out
			}
		}
		pane, _ := s.capturePane(name)
		t.Fatalf("没认出对话框：\n%s", pane)
		return TUIDialog{}, ""
	}
	chosen := func(out string) string {
		b, _ := os.ReadFile(out)
		return strings.TrimSpace(string(b))
	}
	waiting := func(name string) {
		s.status.update(name, true, func(a *agentState) { a.Status = "waiting" })
	}
	one := 1
	must(t, s.settings.update(func(v *Settings) { v.AutoApproveSecs = &one }))
	wait := func() { time.Sleep(1100 * time.Millisecond) }

	// ---- 在网页上选 ----
	d, out := start("cc-pick")
	if d.Title != "Bash command" || d.Body != "rm -f build/x\n清理" || d.Approve != 1 || d.Cursor != 0 || d.Options[1].Label != "Yes, and don't ask again" {
		t.Fatalf("对话框 = %+v", d)
	}
	if _, err := h.chooseDialog("cc-pick", "别的对话框", 1); err == nil || chosen(out) != "" {
		t.Fatalf("页面上看到的不是现在这个对话框，不能按：%v %q", err, chosen(out))
	}
	if _, err := h.chooseDialog("cc-pick", d.ID, 9); err == nil || chosen(out) != "" {
		t.Fatalf("没有第 9 项：%v", err)
	}
	if _, err := h.chooseDialog("cc-pick", d.ID, 3); err != nil || chosen(out) != "3" {
		t.Fatalf("选第 3 项：%v，终端里选的是 %q", err, chosen(out))
	}
	if _, ok := s.readDialog("cc-pick"); ok {
		t.Fatal("选完对话框应该关了")
	}
	if _, err := h.chooseDialog("cc-pick", d.ID, 1); err == nil {
		t.Fatal("对话框不在了要报错")
	}

	// ---- 超时自动同意 ----
	// 没标着「等你回答」的不碰；网页上有权限卡片（hook 那条路在管）时不碰；点了「先别自动同意」的不碰
	d, out = start("cc-skip")
	h.autoApproveDialog("cc-skip")
	wait()
	s.status.update("cc-skip", true, func(a *agentState) { a.Status = "running" })
	if h.autoApproveDialog("cc-skip"); chosen(out) != "" {
		t.Fatal("claude 没说在等，不能替它按")
	}
	waiting("cc-skip")
	rm := h.room("cc-skip")
	rm.mu.Lock()
	rm.pending = []*PermissionReq{{ID: "p1"}}
	rm.mu.Unlock()
	if h.autoApproveDialog("cc-skip"); chosen(out) != "" || h.dialogs["cc-skip"] != nil {
		t.Fatalf("网页上有卡片时这条路不管：%q %+v", chosen(out), h.dialogs["cc-skip"])
	}
	rm.mu.Lock()
	rm.pending = nil
	rm.mu.Unlock()
	h.autoApproveDialog("cc-skip") // 重新开始数
	h.hold("cc-skip", d.ID)
	wait()
	if h.autoApproveDialog("cc-skip"); chosen(out) != "" {
		t.Fatal("点了「先别自动同意」还是按了")
	}
	if got, _ := s.readDialog("cc-skip"); got.ID != d.ID {
		t.Fatal("对话框应该还在")
	}
	// 刚打开对话页：没人看着的时候没在跟，第一份快照里就得带着这个对话框，不能先当成认不出来的（闪一条「去终端处理」）
	_, sub, snap, ok := h.subscribe("cc-skip")
	var first struct {
		Chat   ChatInfo   `json:"chat"`
		Dialog *TUIDialog `json:"dialog"`
	}
	if !ok || json.Unmarshal(snap, &first) != nil || first.Dialog == nil || first.Dialog.ID != d.ID || !first.Chat.Dialog {
		t.Fatalf("第一份快照 = %s", snap)
	}
	h.unsubscribe(rm, sub)

	// 终端页在前台开着时不数；关了重新数，到点选 Yes，记一条通知
	d, out = start("cc-auto")
	waiting("cc-auto")
	h.termVisible("cc-auto", true)
	h.autoApproveDialog("cc-auto")
	wait()
	if h.autoApproveDialog("cc-auto"); chosen(out) != "" {
		t.Fatal("有人在终端页上看着，不能替他按")
	}
	h.termVisible("cc-auto", false)
	if h.autoApproveDialog("cc-auto"); chosen(out) != "" {
		t.Fatal("刚离开终端页，要重新数")
	}
	cp := d
	if h.trackDialog("cc-auto", &cp); cp.AutoAt == 0 || cp.AutoAt > time.Now().Add(time.Second).UnixMilli() {
		t.Fatalf("页面上要有自动同意的时刻：%d", cp.AutoAt)
	}
	wait()
	if h.autoApproveDialog("cc-auto"); chosen(out) != "1" {
		t.Fatalf("到点该选 Yes：%q", chosen(out))
	}
	if len(notices) != 1 || notices[0].Kind != "waiting" || !strings.Contains(notices[0].Title, "已自动同意") || !strings.Contains(notices[0].Body, "Bash command") || notices[0].Tmux != "cc-auto" {
		t.Fatalf("通知 = %+v", notices)
	}
	if h.autoApproveDialog("cc-auto"); h.dialogs["cc-auto"] != nil {
		t.Fatal("对话框没了，不该还记着")
	}

	// 不是权限确认的列表、设置里关掉了：都不会有自动同意的时刻
	list := TUIDialog{ID: "x", Options: []DialogOption{{N: 1, Label: "Default"}, {N: 2, Label: "Sonnet"}}}
	if h.trackDialog("cc-list", &list); list.AutoAt != 0 {
		t.Fatal("选择列表不能自动选")
	}
	zero := 0
	must(t, s.settings.update(func(v *Settings) { v.AutoApproveSecs = &zero }))
	off := TUIDialog{ID: "y", Approve: 1}
	if h.trackDialog("cc-off", &off); off.AutoAt != 0 || s.autoApprove() != 0 {
		t.Fatal("关掉了还在数")
	}
	if s.settings = newSettingsStore(t.TempDir()); s.autoApprove() != defaultAutoApproveSecs*time.Second {
		t.Fatalf("没设过用默认的：%v", s.autoApprove())
	}
}

// 挂着 hooks 的那条路：权限卡片到点回「允许」；提问不会；点了「先别自动同意」就一直等
func TestPermissionAutoApprove(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("没有 curl")
	}
	var s *Server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.handleHook(w, r) }))
	defer srv.Close()
	s = hookServer(t, strings.TrimPrefix(srv.URL, "http://"))
	s.settings = newSettingsStore(stateDir())
	one := 1
	must(t, s.settings.update(func(v *Settings) { v.AutoApproveSecs = &one }))
	var notices []Notice // 只数「已自动同意」的（请求刚来时那条「等你批准」照旧会发）
	s.status.onNotice = func(n Notice) {
		if strings.Contains(n.Title, "已自动同意") {
			notices = append(notices, n)
		}
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string } `json:"hooks"`
		} `json:"hooks"`
	}
	must(t, json.Unmarshal([]byte(s.claudeHookSettings("cc-auto")), &settings))
	command := settings.Hooks["PermissionRequest"][0].Hooks[0].Command
	start := func(input string) (chan string, *PermissionReq) {
		t.Helper()
		out := make(chan string, 1)
		cmd := exec.Command("sh", "-c", command)
		cmd.Stdin = strings.NewReader(input)
		go func() {
			b, _ := cmd.Output()
			out <- string(b)
		}()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			rm := s.chats.room("cc-auto")
			rm.mu.Lock()
			var p *PermissionReq
			if len(rm.pending) > 0 {
				p = rm.pending[0]
			}
			rm.mu.Unlock()
			if p != nil {
				return out, p
			}
		}
		t.Fatal("请求没挂上")
		return nil, nil
	}
	behavior := func(o string) string {
		var got struct {
			H struct {
				Decision struct {
					Behavior string `json:"behavior"`
				} `json:"decision"`
			} `json:"hookSpecificOutput"`
		}
		_ = json.Unmarshal([]byte(o), &got)
		return got.H.Decision.Behavior
	}
	autoAt := func(p *PermissionReq) int64 {
		rm := s.chats.room("cc-auto")
		rm.mu.Lock()
		defer rm.mu.Unlock()
		return p.AutoAt
	}

	// 没人处理：一秒后自己回「允许」
	begin := time.Now()
	out, p := start(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"rm -f build/x"}}`)
	if autoAt(p) == 0 {
		t.Fatal("卡片上要有自动允许的时刻")
	}
	select {
	case o := <-out:
		if behavior(o) != "allow" || time.Since(begin) < 900*time.Millisecond {
			t.Fatalf("到点回允许：%q，过了 %v", o, time.Since(begin))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("到点了没自动允许")
	}
	if len(notices) != 1 || notices[0].Kind != "waiting" || !strings.Contains(notices[0].Body, "Bash\nrm -f build/x") || notices[0].Tmux != "cc-auto" {
		t.Fatalf("通知 = %+v", notices)
	}

	// 点了「先别自动同意」：不数了，等到有人答
	out, p = start(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"ls"}}`)
	s.chats.hold("cc-auto", p.ID)
	select {
	case o := <-out:
		t.Fatalf("暂停了还是自己回了：%q", o)
	case <-time.After(1500 * time.Millisecond):
	}
	if autoAt(p) != 0 {
		t.Fatal("暂停以后卡片上不该还有时刻")
	}
	must(t, s.chats.respond("cc-auto", PermissionAnswer{ID: p.ID, Choice: "deny"}))
	if o := <-out; behavior(o) != "deny" {
		t.Fatalf("照答的回：%q", o)
	}

	// 提问得人来答，不自动
	out, p = start(`{"hook_event_name":"PermissionRequest","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"哪个？","options":[{"label":"甲"}]}]}}`)
	if autoAt(p) != 0 {
		t.Fatal("提问不能自动同意")
	}
	select {
	case o := <-out:
		t.Fatalf("提问自己回了：%q", o)
	case <-time.After(1500 * time.Millisecond):
	}
	must(t, s.chats.respond("cc-auto", PermissionAnswer{ID: p.ID, Choice: "deny"}))
	<-out
	if len(notices) != 1 {
		t.Fatalf("只有自动同意的那一次发通知：%+v", notices)
	}
}

// 网页上的权限卡片和终端里弹着的框是同一个请求的两半：卡片挂着、刚答掉（终端里的还没来得及关）时都不能再显示成另一张卡，
// 也不能让页面以为「得去终端处理」。真 tmux 里放一个不会自己关的假确认框，走真的 hook 命令
func TestCardTwinDialog(t *testing.T) {
	for _, bin := range []string{"tmux", "curl"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip("没有 " + bin)
		}
	}
	tmuxTmp(t)
	var s *Server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.handleHook(w, r) }))
	defer srv.Close()
	s = hookServer(t, strings.TrimPrefix(srv.URL, "http://"))
	s.cfg.TmuxBin = "tmux"
	s.settings = newSettingsStore(stateDir())
	defer s.tmux("kill-server").Run()
	h := s.chats
	dir := t.TempDir()

	// 起一个弹着确认框的假 TUI（它不认 hook 的决定，框一直在，除非按回车），订上这间屋子推出来的消息
	open := func(name string) (*room, TUIDialog, chan []byte, string) {
		t.Helper()
		out := filepath.Join(dir, name)
		if b, err := s.tmux("new-session", "-d", "-s", name, "-x", "80", "-y", "24", "sh -c "+shq(fakeDialogTUI(out, "Do you want to proceed?"))).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, b)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if d, ok := s.readDialog(name); ok && len(d.Options) == 3 {
				rm := h.room(name)
				sub := &subscriber{ch: make(chan []byte, 256)}
				rm.mu.Lock()
				rm.subs[sub] = struct{}{}
				rm.mu.Unlock()
				return rm, d, sub.ch, out
			}
		}
		t.Fatal("没认出对话框")
		return nil, TUIDialog{}, nil, ""
	}
	type pushed struct {
		Type   string     `json:"type"`
		ID     string     `json:"id"`
		Dialog *TUIDialog `json:"dialog"`
		Chat   *ChatInfo  `json:"chat"`
	}
	// 到现在为止推了哪些（不等）
	drain := func(ch chan []byte) (msgs []pushed) {
		for {
			select {
			case b := <-ch:
				var m pushed
				_ = json.Unmarshal(b, &m)
				msgs = append(msgs, m)
			default:
				return msgs
			}
		}
	}
	types := func(msgs []pushed) (out []string) {
		for _, m := range msgs {
			out = append(out, m.Type)
		}
		return out
	}
	hookCmd := func(name string) string {
		var settings struct {
			Hooks map[string][]struct {
				Hooks []struct{ Command string } `json:"hooks"`
			} `json:"hooks"`
		}
		must(t, json.Unmarshal([]byte(s.claudeHookSettings(name)), &settings))
		return settings.Hooks["PermissionRequest"][0].Hooks[0].Command
	}
	// claude 来问了（hook 挂上，等网页上的决定）；返回 hook 的输出、挂上的那张卡片
	ask := func(name, tool string, rm *room, n int) (chan string, *PermissionReq) {
		t.Helper()
		out := make(chan string, 1)
		cmd := exec.Command("sh", "-c", hookCmd(name))
		cmd.Stdin = strings.NewReader(`{"hook_event_name":"PermissionRequest","tool_name":"` + tool + `","tool_input":{"command":"rm -f build/x"}}`)
		go func() {
			b, _ := cmd.Output()
			out <- string(b)
		}()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			rm.mu.Lock()
			var p *PermissionReq
			if len(rm.pending) == n {
				p = rm.pending[n-1]
			}
			rm.mu.Unlock()
			if p != nil {
				return out, p
			}
		}
		t.Fatal("请求没挂上")
		return nil, nil
	}
	// 在卡片上答，等 hook 那头收到、卡片撤掉
	answer := func(name string, rm *room, out chan string, p *PermissionReq, choice string, left int) {
		t.Helper()
		must(t, h.respond(name, PermissionAnswer{ID: p.ID, Choice: choice}))
		if o := <-out; !strings.Contains(o, `"behavior":"`+choice+`"`) {
			t.Fatalf("hook 收到的决定 = %q", o)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			rm.mu.Lock()
			n := len(rm.pending)
			rm.mu.Unlock()
			if n == left {
				return
			}
		}
		t.Fatal("卡片没撤掉")
	}
	look := func(name string, rm *room) {
		t.Helper()
		a, ok := s.status.chat(name)
		if !ok {
			t.Fatal("没有这个对话的状态")
		}
		h.lookAtPane(rm, a)
	}
	// 屋子里记的：页面上那张「终端里的选择」卡、「终端里弹着框」的标记
	shown := func(rm *room) (string, bool) {
		rm.mu.Lock()
		defer rm.mu.Unlock()
		if rm.tui == nil {
			return "", rm.dialog
		}
		return rm.tui.ID, rm.dialog
	}
	state := func(name string) agentState {
		a, _ := s.status.get(name)
		return a
	}

	// ---- 卡片挂着：终端里那个框不重复显示 ----
	rm, d, ch, picked := open("cc-twin")
	out, p := ask("cc-twin", "Bash", rm, 1)
	look("cc-twin", rm)
	if id, alone := shown(rm); id != "" || alone {
		t.Fatalf("网页上有卡片时不该再显示终端里的：%q %v", id, alone)
	}
	drain(ch)

	// ---- 答掉了，终端里的框还没关（真的 claude 要等 hook 的输出回去才关）----
	answer("cc-twin", rm, out, p, "allow", 0)
	msgs := drain(ch)
	last := msgs[len(msgs)-1]
	// 「卡片没了」带着新的状态：不再是等你回答，也没有「终端里弹着框」
	if last.Type != "permission_done" || last.ID != p.ID || last.Chat == nil || last.Chat.Status != "running" || last.Chat.Pending != 0 || last.Chat.Dialog {
		t.Fatalf("推了 %v，最后一条 = %+v %+v", types(msgs), last, last.Chat)
	}
	if a := state("cc-twin"); a.Status != "running" || a.Pending != "" || a.Detail != "" {
		t.Fatalf("答完状态要当场改成在跑：%+v", a)
	}
	look("cc-twin", rm)
	h.autoApproveDialog("cc-twin")
	if id, alone := shown(rm); id != "" || alone || h.dialogs["cc-twin"] != nil {
		t.Fatalf("刚答掉，终端里那个还没关的框不能当成新的：%q %v %+v", id, alone, h.dialogs["cc-twin"])
	}
	for _, m := range drain(ch) {
		if m.Dialog != nil || (m.Chat != nil && (m.Chat.Dialog || m.Chat.Status == "waiting")) {
			t.Fatalf("不该推这条：%+v %+v", m, m.Chat)
		}
	}
	if b, _ := os.ReadFile(picked); len(b) != 0 {
		t.Fatalf("没人在终端里按过键：%q", b)
	}

	// ---- 过了宽限还在：决定没送到，照常显示出来让人处理 ----
	rm.mu.Lock()
	rm.settled = time.Now().Add(-settleGrace - time.Second)
	rm.mu.Unlock()
	look("cc-twin", rm)
	if id, alone := shown(rm); id != d.ID || !alone {
		t.Fatalf("过了宽限要显示：%q %v", id, alone)
	}
	if msgs := drain(ch); len(msgs) == 0 || msgs[0].Type != "dialog" || msgs[0].Dialog == nil || msgs[0].Dialog.ID != d.ID {
		t.Fatalf("推了 %v", types(msgs))
	}

	// ---- 终端里的框先被认出来、显示成卡了，hook 的请求随后才到：收掉那张，留卡片 ----
	out, p = ask("cc-twin", "Bash", rm, 1)
	msgs = drain(ch)
	if len(msgs) < 2 || msgs[0].Type != "dialog" || msgs[0].Dialog != nil || msgs[1].Type != "permission" {
		t.Fatalf("请求来了要先收掉终端那张：%v", types(msgs))
	}
	if id, alone := shown(rm); id != "" || alone {
		t.Fatalf("收掉以后：%q %v", id, alone)
	}
	// 没来得及再看一眼窗格就答了：还是它
	answer("cc-twin", rm, out, p, "deny", 0)
	look("cc-twin", rm)
	if id, alone := shown(rm); id != "" || alone {
		t.Fatalf("答得再快，终端里那个也不能闪出来：%q %v", id, alone)
	}
	// 拒绝了：claude 不会再报这个工具的事，状态也得当场改
	if a := state("cc-twin"); a.Status != "running" || a.Activity != "thinking" {
		t.Fatalf("拒绝以后：%+v", a)
	}

	// ---- 刚答掉、终端里换了一个别的框：是新弹的，不等宽限 ----
	rm.mu.Lock()
	rm.twin = "别的框"
	rm.mu.Unlock()
	look("cc-twin", rm)
	if id, alone := shown(rm); id != d.ID || !alone {
		t.Fatalf("换了一个框要马上显示：%q %v", id, alone)
	}

	// ---- 并行的两个请求：答掉一个，另一个还挂着，还是等你回答 ----
	rm, _, ch, _ = open("cc-two")
	out1, p1 := ask("cc-two", "Bash", rm, 1)
	out2, p2 := ask("cc-two", "Edit", rm, 2)
	drain(ch)
	answer("cc-two", rm, out1, p1, "allow", 1)
	msgs = drain(ch)
	if last = msgs[len(msgs)-1]; last.Type != "permission_done" || last.Chat == nil || last.Chat.Status != "waiting" || last.Chat.Pending != 1 {
		t.Fatalf("还有一张卡片：%v %+v", types(msgs), last.Chat)
	}
	look("cc-two", rm)
	if id, alone := shown(rm); id != "" || alone {
		t.Fatalf("还有卡片挂着：%q %v", id, alone)
	}
	answer("cc-two", rm, out2, p2, "allow", 0)
	if a := state("cc-two"); a.Status != "running" {
		t.Fatalf("都答完了：%+v", a)
	}

	// ---- 框关了（输入框回来了）：记的那些清掉，之后再弹的是新的 ----
	must(t, s.keys("cc-two", "Enter"))
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, ok := s.readDialog("cc-two"); !ok {
			break
		}
	}
	look("cc-two", rm)
	rm.mu.Lock()
	twin, settled := rm.twin, rm.settled
	rm.mu.Unlock()
	if twin != "" || !settled.IsZero() {
		t.Fatalf("框关了还记着：%q %v", twin, settled)
	}
}

func TestAutoApproveShortDurations(t *testing.T) {
	s := &Server{cfg: &Config{Hub: "https://hub.example"}, settings: newSettingsStore(t.TempDir())}
	if got := s.autoApprove(); got != 0 {
		t.Fatalf("节点未设置时默认应为 0，得到 %v", got)
	}
	h := &chatHub{s: s, dialogs: map[string]*dialogWatch{}, termVis: map[string]int{}}
	for _, secs := range []int{3, 5, 15} {
		body := fmt.Sprintf(`{"secs":%d}`, secs)
		req := httptest.NewRequest(http.MethodPost, "/api/chat/auto-approve", strings.NewReader(body))
		rec := httptest.NewRecorder()
		s.handleAutoApproveSave(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("save %ds: code=%d body=%s", secs, rec.Code, rec.Body.String())
		}
		if got := s.autoApprove(); got != time.Duration(secs)*time.Second {
			t.Fatalf("autoApprove = %v, want %ds", got, secs)
		}
		d := TUIDialog{ID: fmt.Sprintf("dlg-%d", secs), Approve: 1}
		before := time.Now()
		h.trackDialog("ag-test", &d)
		wantMin := before.Add(time.Duration(secs)*time.Second - 200*time.Millisecond).UnixMilli()
		wantMax := time.Now().Add(time.Duration(secs)*time.Second + 200*time.Millisecond).UnixMilli()
		if d.AutoAt < wantMin || d.AutoAt > wantMax {
			t.Fatalf("secs=%d AutoAt=%d not in [%d,%d]", secs, d.AutoAt, wantMin, wantMax)
		}
	}
}
