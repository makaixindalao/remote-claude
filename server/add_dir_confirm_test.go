package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// claude 2.1.326 在 120 列的 tmux 里原样抓下来的（2026-11-16，claude --add-dir /tmp/adt/up），目录换成 DIR
const addDirPane = `
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
 Adding a new directory:

 DIR

 This session hasn't worked here before. Is this a directory you created or one you trust?

 Claude Code'll be able to read, edit, and execute files here. Its skills, commands, and agents load and can run
 commands, and so can the git settings of its repository. Your answer holds for this session. Starting Claude Code in
 this directory and trusting it there lasts, and covers its whole repository or everything below it.

 Security guide

 ❯ No, exit
   Yes, add it

 Enter to confirm · Esc to cancel
`

func TestAddDirPrompt(t *testing.T) {
	dir := "/Users/me/.local/state/rcweb/uploads"
	pane := strings.Replace(addDirPane, "DIR", dir, 1)
	dirs := []string{dir}
	if got := addDirPrompt(pane, dirs); got != addDirOnNo {
		t.Fatalf("光标在 No 上：%v", got)
	}
	yes := strings.Replace(strings.Replace(pane, " ❯ No, exit", "   No, exit", 1), "   Yes, add it", " ❯ Yes, add it", 1)
	if got := addDirPrompt(yes, dirs); got != addDirOnYes {
		t.Fatalf("光标在 Yes 上：%v", got)
	}
	// 刚弹出来的半秒：选项是灰的，没有 ❯
	dim := strings.Replace(pane, " ❯ No, exit", "   No, exit", 1)
	if got := addDirPrompt(dim, dirs); got != addDirDim {
		t.Fatalf("还没亮：%v", got)
	}
	// 窄窗格里长路径折成两行
	wrapped := strings.Replace(addDirPane, "DIR", "/Users/me/.local/state/\n rcweb/uploads", 1)
	if got := addDirPrompt(wrapped, dirs); got != addDirOnNo {
		t.Fatalf("折行的路径：%v", got)
	}
	// 家目录写成 ~
	home, _ := os.UserHomeDir()
	tilde := strings.Replace(addDirPane, "DIR", "~/x/uploads", 1)
	if got := addDirPrompt(tilde, []string{filepath.Join(home, "x", "uploads")}); got != addDirOnNo {
		t.Fatalf("~ 开头的路径：%v", got)
	}
	// 问的是别的目录：不碰
	other := strings.Replace(addDirPane, "DIR", "/Users/me/somewhere", 1)
	if got := addDirPrompt(other, dirs); got != addDirNone {
		t.Fatalf("别的目录：%v", got)
	}
	// /cd 换目录问的（Moving to a new directory:）、输入框：都不是
	if got := addDirPrompt(strings.Replace(pane, addDirTitle, "Moving to a new directory:", 1), dirs); got != addDirNone {
		t.Fatalf("/cd 的框：%v", got)
	}
	if got := addDirPrompt("────────\n❯ \n────────\n", dirs); got != addDirNone {
		t.Fatalf("输入框：%v", got)
	}
}

// fakeAddDirTUI：照 claude 2.1.326 的样子演这个框（真 TUI 上量过的）：头 0.6 秒选项是灰的、按键不收；
// 光标默认在「No, exit」，↑↓ 绕圈；回车在 Yes 上把 yes 写进 out、换成输入框，在 No 上写 no 退出
func fakeAddDirTUI(dir, out string) string {
	return `dir=` + shq(dir) + `; out=` + shq(out) + `
cur=0; armed=0
draw() {
  printf '\033[2J\033[H'
  printf '%s\n' '────────────────────' ' Adding a new directory:' '' " $dir" '' " This session hasn't worked here before." '' ' Security guide' ''
  if [ $armed = 0 ]; then printf '   No, exit\n   Yes, add it\n'
  elif [ $cur = 0 ]; then printf ' ❯ No, exit\n   Yes, add it\n'
  else printf '   No, exit\n ❯ Yes, add it\n'; fi
  printf '\n Enter to confirm · Esc to cancel\n'
}
stty -icanon -echo
draw
sleep 0.6
while IFS= read -rsn1 -d '' -t 0.01 c; do :; done
armed=1; draw
while IFS= read -rsn1 -d '' c; do
  case "$c" in
    $'\e') IFS= read -rsn2 -d '' d; case "$d" in '[A'|'[B') cur=$((1-cur)); draw;; esac;;
    $'\r'|$'\n')
      if [ $cur = 1 ]; then echo yes >> "$out"; printf '\033[2J\033[H────────────────────\n❯ \n────────────────────\n'; cat >/dev/null
      else echo no >> "$out"; exit; fi;;
  esac
done`
}

// 真 tmux 里：起来时问要不要加上传目录，起对话那一路（waitReady）、后台巡检那一路（watchSwitch）都替你选「Yes, add it」，
// 两路同时看到也只答一次（多按一下 ↓ 光标就绕回 No、回车就退了）；问别的目录的不碰
func TestAddDirConfirmRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("没有 bash")
	}
	tmuxTmp(t)
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	must(t, os.MkdirAll(uploadDir(), 0o700))
	shown, err := filepath.EvalSymlinks(uploadDir()) // claude 显示的是解开链接的路径（macOS 上 /var → /private/var）
	must(t, err)
	s := &Server{cfg: &Config{TmuxBin: "tmux"}, settings: newSettingsStore(stateDir())}
	s.status = newStatusStore(stateDir())
	s.chats = newChatHub(s)
	defer s.tmux("kill-server").Run()
	h := s.chats
	outs := t.TempDir()

	start := func(name, dir string) string {
		t.Helper()
		out := filepath.Join(outs, name)
		if b, err := s.tmux("new-session", "-d", "-s", name, "-x", "100", "-y", "30", "bash -c "+shq(fakeAddDirTUI(dir, out))).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, b)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if pane, _ := s.capturePane(name); strings.Contains(pane, "Yes, add it") {
				return out // 一出来就开始答：还是灰的，按了也不算
			}
		}
		pane, _ := s.capturePane(name)
		t.Fatalf("框没出来：\n%s", pane)
		return ""
	}
	answered := func(out string) string {
		b, _ := os.ReadFile(out)
		return strings.TrimSpace(string(b))
	}

	// 起对话那一路：选完等到输入框
	out := start("cc-wait", shown)
	if err := s.waitReady("cc-wait", 15*time.Second); err != nil {
		pane, _ := s.capturePane("cc-wait")
		t.Fatalf("waitReady: %v\n%s", err, pane)
	}
	if got := answered(out); got != "yes" {
		t.Fatalf("该选「Yes, add it」：%q", got)
	}

	// 后台巡检那一路
	out = start("cc-watch", shown)
	h.watchSwitch("cc-watch")
	for deadline := time.Now().Add(10 * time.Second); answered(out) == "" && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
	}
	if got := answered(out); got != "yes" {
		t.Fatalf("后台该选「Yes, add it」：%q", got)
	}

	// 两路同时：只答一次，不会把光标绕回 No
	out = start("cc-both", shown)
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() { defer wg.Done(); h.watchSwitch("cc-both") }()
	}
	if err := s.waitReady("cc-both", 15*time.Second); err != nil {
		t.Fatalf("waitReady: %v", err)
	}
	wg.Wait()
	time.Sleep(500 * time.Millisecond)
	if got := answered(out); got != "yes" {
		t.Fatalf("两路同时也只该答一次「Yes」：%q", got)
	}

	// 问的不是上传目录：不碰
	out = start("cc-other", "/somewhere/else")
	time.Sleep(800 * time.Millisecond)
	h.watchSwitch("cc-other")
	if h.acceptAddDir("cc-other") {
		t.Fatal("别的目录不该替你答")
	}
	time.Sleep(500 * time.Millisecond)
	if got := answered(out); got != "" {
		t.Fatalf("别的目录不该按：%q", got)
	}
	if pane, _ := s.capturePane("cc-other"); !strings.Contains(pane, "❯ No, exit") {
		t.Fatalf("光标不该动：\n%s", pane)
	}
}
