package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// claude 2.1.296 在 120 列的 tmux 里原样抓下来的（2026-10-13）：先用 haiku 说了一句，再 /model claude-opus-5
const switchModelPane = `────────────────────────────────────────
❯ reply with just: ok

⏺ ok

❯ /model haiku
  ⎿  Set model to Haiku 5.5 and saved as your default for new sessions




▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
   Switch model?
   Your next response will be slower and use more tokens

   This conversation is cached for the current model. Switching to Opus 5 means the full history gets re-read on your
   next message.

   ❯ 1. Yes, switch to Opus 5
     2. No, go back
`

func TestSwitchConfirmParse(t *testing.T) {
	d, ok := parseDialog(switchModelPane)
	if !ok || d.Title != "Switch model?" || d.Body != "Your next response will be slower and use more tokens" ||
		!strings.HasPrefix(d.Question, "This conversation is cached for the current model.") || d.Cursor != 0 || d.Approve != 0 {
		t.Fatalf("对话框 = %+v", d)
	}
	if yes, ok := switchYes(d); !ok || yes.N != 1 || yes.Label != "Yes, switch to Opus 5" {
		t.Fatalf("是 = %+v %v", yes, ok)
	}
	effort := d
	effort.Title, effort.Options = "Change effort level?", []DialogOption{{N: 1, Label: "Yes, switch to high"}, {N: 2, Label: "No, go back"}}
	if _, ok := switchYes(effort); !ok {
		t.Fatal("换 effort 的也要认")
	}
	// 标题对不上的不碰：Claude 自己问的问题（AskUserQuestion）也可能有一项叫「Yes, switch to …」
	ask := d
	ask.Title = "Database"
	if _, ok := switchYes(ask); ok {
		t.Fatal("不是切换的确认框")
	}
	rewind := d
	rewind.Kind = "rewind"
	if _, ok := switchYes(rewind); ok {
		t.Fatal("回退的框不是")
	}
}

// claude 2.1.352 在 Orca 终端里抓下来的（2026-12-19，会话正忙时网页上切了 opus）：框里标题、正文、问句之间没有空行，
// 下面多了一行按键提示。以前问句一路往上收到框顶那道 ▔，标题是空的，switchYes 认不出，网页上一直弹卡片让人点
const switchModelCompactPane = `⏺ Write(voice_test.go)
  ⎿  Wrote 310 lines to voice_test.go
✳ Caramelizing… (8m 12s · ↓ 49.8k tokens · deep in thought with xhigh effort)
  ⎿  Tip: Use /btw to ask a side question without interrupting Claude
▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
  Switch model?
  Your next response will be slower and use more tokens
  This conversation is cached for the current model. Switching to Opus 5.5 means the full history gets re-read.
  ❯ 1. Yes, switch to Opus 5.5
    2. No, go back
  enter to confirm · esc to cancel
`

func TestSwitchConfirmParseCompact(t *testing.T) {
	d, ok := parseDialog(switchModelCompactPane)
	if !ok || d.Title != "Switch model?" || d.Body != "" || d.Hint != "enter to confirm · esc to cancel" ||
		d.Question != "Your next response will be slower and use more tokens This conversation is cached for the current model. Switching to Opus 5.5 means the full history gets re-read." {
		t.Fatalf("对话框 = %+v", d)
	}
	if yes, ok := switchYes(d); !ok || yes.N != 1 || yes.Label != "Yes, switch to Opus 5.5" {
		t.Fatalf("是 = %+v %v", yes, ok)
	}

	// 窄窗格里说明折成两行：问句收满四行停在标题上，标题照样要认出来
	narrow := strings.Replace(switchModelCompactPane, "current model. Switching", "current model.\n  Switching", 1)
	if d, ok := parseDialog(narrow); !ok || d.Title != "Switch model?" {
		t.Fatalf("折行的 = %+v", d)
	}
	// 框顶是 ─ 的紧凑框也一样
	rule := strings.ReplaceAll(switchModelCompactPane, "▔", "─")
	if d, ok := parseDialog(rule); !ok || d.Title != "Switch model?" {
		t.Fatalf("─ 框顶的 = %+v", d)
	}
	// 框里只有一句问句（没有标题）：还是问句，不当标题
	single := "▔▔▔▔▔▔▔▔▔▔▔▔\n  Do you want to proceed?\n  ❯ 1. Yes\n    2. No\n"
	if d, ok := parseDialog(single); !ok || d.Title != "" || d.Question != "Do you want to proceed?" || d.Approve != 1 {
		t.Fatalf("只有问句的 = %+v", d)
	}
}

// fakeSwitchTUI：弹着「Switch model?」的假 TUI，回车就把光标所在的号写进 out、换成输入框。stuck = 回车没反应
func fakeSwitchTUI(out string, stuck bool) string {
	enter := `echo $cur > ` + shq(out) + `
      printf '\033[2J\033[H────────────────────\n❯ \n────────────────────\n'
      cat > /dev/null;;`
	if stuck {
		enter = `;;`
	}
	return `cur=1
label() { case $1 in 1) echo "Yes, switch to Opus 5";; 2) echo "No, go back";; esac; }
draw() {
  printf '\033[2J\033[H'
  printf '%s\n' '▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔' '   Switch model?' '   Your next response will be slower and use more tokens' '' '   This conversation is cached for the current model.' ''
  for i in 1 2; do
    if [ $i = $cur ]; then printf '   ❯ %s. %s\n' $i "$(label $i)"; else printf '     %s. %s\n' $i "$(label $i)"; fi
  done
}
stty -icanon -echo min 1 time 0
while :; do
  draw
  c=$(dd bs=1 count=1 2>/dev/null)
  case "$c" in
    "$(printf '\033')") dd bs=1 count=1 >/dev/null 2>&1; d=$(dd bs=1 count=1 2>/dev/null)
      case "$d" in A) [ $cur -gt 1 ] && cur=$((cur-1));; B) [ $cur -lt 2 ] && cur=$((cur+1));; esac;;
    "") ` + enter + `
  esac
done`
}

// 真 tmux 里：切换的确认框一弹就替你选是（不管有没有开自动同意），按不下去的留给人选
func TestSwitchConfirmRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	tmuxTmp(t)
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	s := &Server{cfg: &Config{TmuxBin: "tmux"}, settings: newSettingsStore(stateDir())}
	s.status = newStatusStore(stateDir())
	s.chats = newChatHub(s)
	defer s.tmux("kill-server").Run()
	h := s.chats
	dir := t.TempDir()
	zero := 0
	must(t, s.settings.update(func(v *Settings) { v.AutoApproveSecs = &zero }))

	start := func(name string, stuck bool) (TUIDialog, string) {
		t.Helper()
		out := filepath.Join(dir, name)
		if b, err := s.tmux("new-session", "-d", "-s", name, "-x", "80", "-y", "24", "sh -c "+shq(fakeSwitchTUI(out, stuck))).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, b)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if d, ok := s.readDialog(name); ok && len(d.Options) == 2 {
				return d, out
			}
		}
		pane, _ := s.capturePane(name)
		t.Fatalf("没认出对话框：\n%s", pane)
		return TUIDialog{}, ""
	}
	chosen := func(out string) string {
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if b, _ := os.ReadFile(out); len(b) > 0 {
				return strings.TrimSpace(string(b))
			}
		}
		return ""
	}

	// 后台轮询看到就选（自动同意关着也选）
	d, out := start("cc-switch", false)
	if d.Title != "Switch model?" {
		t.Fatalf("对话框 = %+v", d)
	}
	h.watchSwitch("cc-switch")
	if got := chosen(out); got != "1" {
		t.Fatalf("该替你选「Yes, switch to」：%q", got)
	}
	if _, ok := s.readDialog("cc-switch"); ok {
		t.Fatal("选完对话框应该关了")
	}

	// 光标不在「是」上：挪过去再回车
	d, out = start("cc-moved", false)
	must(t, s.keys("cc-moved", "Down"))
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline) && d.Cursor != 1; time.Sleep(50 * time.Millisecond) {
		d, _ = s.readDialog("cc-moved")
	}
	if !h.acceptSwitch("cc-moved", d) || chosen(out) != "1" {
		t.Fatalf("光标在「No」上也得选「是」：%q", chosen(out))
	}

	// 网页上切的那条（confirmSwitch）：选完、输入框回来了才算切好
	_, out = start("cc-set", false)
	if err := h.confirmSwitch("cc-set"); err != nil || chosen(out) != "1" {
		t.Fatalf("confirmSwitch：%v %q", err, chosen(out))
	}

	// 回车按不下去：这回算没成，之后一阵子不再按，留给人在卡片上选
	d, _ = start("cc-stuck", true)
	if !h.acceptSwitch("cc-stuck", d) {
		t.Fatal("第一次要试")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		h.switches.mu.Lock()
		busy := h.switches.busy["cc-stuck"]
		h.switches.mu.Unlock()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("一直在按")
		}
	}
	if h.acceptSwitch("cc-stuck", d) {
		t.Fatal("按不下去的不要接着按")
	}
}
