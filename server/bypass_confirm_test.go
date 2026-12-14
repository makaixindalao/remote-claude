package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 2026-11-17 dev 上 140 列 tmux 里原样抓的（reclaude 新绑定、设置还没接上时）
const bypassPane = `────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
  WARNING: Claude Code running in Bypass Permissions mode

  In Bypass Permissions mode, Claude Code will not ask for your approval before running potentially dangerous commands.
  This mode should only be used in a sandboxed container/VM that has restricted internet access and can easily be restored if damaged.

  By proceeding, you accept all responsibility for actions taken while running in Bypass Permissions mode.

  https://code.claude.com/docs/en/security

  ❯ No, exit
    Yes, I accept

  Enter to confirm · Esc to cancel
`

func TestBypassPrompt(t *testing.T) {
	if got := bypassPrompt(bypassPane); got != bypassOnNo {
		t.Fatalf("光标在 No 上：%v", got)
	}
	onYes := strings.Replace(strings.Replace(bypassPane, "❯ No, exit", "  No, exit", 1), "  Yes, I accept", "❯ Yes, I accept", 1)
	if got := bypassPrompt(onYes); got != bypassOnYes {
		t.Fatalf("光标在 Yes 上：%v", got)
	}
	if got := bypassPrompt(strings.Replace(bypassPane, "❯ No, exit", "  No, exit", 1)); got != bypassDim {
		t.Fatalf("还没亮：%v", got)
	}
	// 输入框、信任目录的框、说到 Bypass 模式的普通输出：都不是
	for _, pane := range []string{
		"────────\n❯ \n────────\n  ⏵⏵ bypass permissions on (shift+tab to cycle)\n",
		" Accessing workspace:\n /x\n ❯ No, exit\n   Yes, I trust this folder\n",
		"⏺ WARNING: Claude Code running in Bypass Permissions mode 是启动时的提示\n❯ \n",
	} {
		if got := bypassPrompt(pane); got != bypassNone {
			t.Fatalf("不是这个框：%v\n%s", got, pane)
		}
	}
}

// fakeBypassTUI：照 claude 2.1.321 的样子演这个框：头 0.6 秒选项是灰的、按键不收；光标默认在「No, exit」，↑↓ 绕圈；
// 回车在 Yes 上把 yes 写进 out、换成输入框，在 No 上写 no 退出
func fakeBypassTUI(out string) string {
	return `out=` + shq(out) + `
cur=0; armed=0
draw() {
  printf '\033[2J\033[H'
  printf '%s\n' '────────────────────' '  WARNING: Claude Code running in Bypass Permissions mode' '' '  In Bypass Permissions mode, Claude Code will not ask.' ''
  if [ $armed = 0 ]; then printf '    No, exit\n    Yes, I accept\n'
  elif [ $cur = 0 ]; then printf '  ❯ No, exit\n    Yes, I accept\n'
  else printf '    No, exit\n  ❯ Yes, I accept\n'; fi
  printf '\n  Enter to confirm · Esc to cancel\n'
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

// 真 tmux 里：起对话那一路（waitReady）替你选「Yes, I accept」，只按一次回车，然后等到输入框
func TestBypassConfirmRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("没有 bash")
	}
	tmuxTmp(t)
	s := &Server{cfg: &Config{TmuxBin: "tmux"}}
	defer s.tmux("kill-server").Run()
	out := filepath.Join(t.TempDir(), "answer")
	if b, err := s.tmux("new-session", "-d", "-s", "cc-bypass", "-x", "120", "-y", "30", "bash -c "+shq(fakeBypassTUI(out))).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	if err := s.waitReady("cc-bypass", 15*time.Second); err != nil {
		pane, _ := s.capturePane("cc-bypass")
		t.Fatalf("waitReady: %v\n%s", err, pane)
	}
	time.Sleep(300 * time.Millisecond)
	if b, _ := os.ReadFile(out); strings.TrimSpace(string(b)) != "yes" {
		t.Fatalf("该只选一次「Yes, I accept」：%q", b)
	}
}
