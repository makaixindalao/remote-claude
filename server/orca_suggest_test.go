package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// Orca 终端里 claude 猜的下一句：屏上没有颜色，输入框里的字 Orca 另外给（draft，淡色的提示也算在里面）。
// 上次看到输入框空着（或者这一轮做完）以后没人输入过的，是提示；有人输入过的，是打的字
func TestOrcaSuggestion(t *testing.T) {
	f := newFakeOrca(t)
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	root, claudeDir := t.TempDir(), t.TempDir()
	cmd := exec.Command("/bin/bash", "-c", "exec -a claude /bin/sleep 30")
	must(t, cmd.Start())
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	time.Sleep(100 * time.Millisecond)
	const sid = "11111111-2222-4333-8444-666666666666"
	must(t, os.MkdirAll(filepath.Join(claudeDir, "sessions"), 0o755))
	sess, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": sid, "cwd": root, "kind": "interactive", "status": "idle", "procStart": procStart(pid)})
	must(t, os.WriteFile(filepath.Join(claudeDir, "sessions", strconv.Itoa(pid)+".json"), sess, 0o600))

	// Orca 认出了输入框里的字以后，屏上那一行只剩 ❯
	input := int64(500)
	term := &fakeOrcaTerm{handle: "term_s", ptyID: "r::" + root + "@@5a660001", path: root, pid: pid, inputAt: &input,
		screen: []string{"● 改好了", "────────────────────", "❯", "────────────────────"}}
	f.terms = []*fakeOrcaTerm{term}
	s := newServer(&Config{Root: root, ClaudeDir: claudeDir, TmuxBin: noTmux(t), Password: "x"})
	const name = "orca-5a660001"
	if _, ok := s.orca.term(name); !ok {
		t.Fatal("没列出 Orca 的终端")
	}
	rm := s.chats.room(name)
	idle := agentState{Agent: agentClaude, Status: "idle", Since: 1000} // 1000 时这一轮做完，之后没人输入过
	look := func(draft string, a agentState) (string, int) {
		t.Helper()
		f.mu.Lock()
		term.draft = draft
		f.mu.Unlock()
		s.chats.lookAtPane(rm, a)
		rm.mu.Lock()
		defer rm.mu.Unlock()
		f.mu.Lock()
		defer f.mu.Unlock()
		return rm.suggestion, term.inputAsks
	}
	setInput := func(v int64) {
		f.mu.Lock()
		input = v
		f.mu.Unlock()
	}

	// 刚打开对话页就有字：这一轮做完以后没人输入过，是 claude 猜的
	if got, asks := look("把 P2 也都修了吧", idle); got != "把 P2 也都修了吧" || asks != 1 {
		t.Fatalf("没认出提示: %q（问了 %d 次）", got, asks)
	}
	// 同一句不再问
	if got, asks := look("把 P2 也都修了吧", idle); got != "把 P2 也都修了吧" || asks != 1 {
		t.Fatalf("同一句: %q（问了 %d 次）", got, asks)
	}
	// 发出去了：输入框空了
	if got, _ := look("", agentState{Agent: agentClaude, Status: "running", Since: 2000}); got != "" {
		t.Fatalf("空的输入框: %q", got)
	}
	// claude 还在做的时候在 Orca 的终端里打了字、没回车，这一轮做完了（看到空的输入框以后有输入）：不是提示
	setInput(time.Now().UnixMilli() + 50)
	if got, _ := look("我自己打的", agentState{Agent: agentClaude, Status: "idle", Since: time.Now().UnixMilli() + 100}); got != "" {
		t.Fatalf("打的字当成了提示: %q", got)
	}
	// 回车发出去（回车也是输入），这一轮做完，claude 又猜了一句（折成两行）
	setInput(time.Now().UnixMilli())
	time.Sleep(5 * time.Millisecond)
	if got, _ := look("", agentState{Agent: agentClaude, Status: "running", Since: time.Now().UnixMilli()}); got != "" {
		t.Fatalf("空的输入框: %q", got)
	}
	time.Sleep(5 * time.Millisecond)
	if got, _ := look("run the\ntests again", idle); got != "run the tests again" {
		t.Fatalf("折行的提示: %q", got)
	}
	// 对话页关了一阵（上次看到空的输入框不作数了）：期间在终端里发了一条、这一轮做完，回来时 claude 猜了一句
	_, _ = look("", agentState{Agent: agentClaude, Status: "idle", Since: 1000})
	rm.mu.Lock()
	rm.orcaLookAt -= 60_000
	rm.mu.Unlock()
	setInput(time.Now().UnixMilli() + 10)
	back := agentState{Agent: agentClaude, Status: "idle", Since: time.Now().UnixMilli() + 20}
	if got, _ := look("接着把文档也改了", back); got != "接着把文档也改了" {
		t.Fatalf("回来时的提示: %q", got)
	}
	// 还在做着、刚开始看就有字：边等边打的，不是提示
	rm.mu.Lock()
	rm.orcaLookAt -= 60_000
	rm.mu.Unlock()
	if got, _ := look("边等边打", agentState{Agent: agentClaude, Status: "running", Since: time.Now().UnixMilli() + 20}); got != "" {
		t.Fatalf("做着时的字: %q", got)
	}
	// 使用提示不算猜的下一句
	setInput(500)
	if got, _ := look("Press up to edit queued messages", idle); got != "" {
		t.Fatalf("使用提示: %q", got)
	}
	// 老版本的 Orca 没有 attention：问不到就不提示，也不记下（下次再问）
	f.mu.Lock()
	term.inputAt = nil
	f.mu.Unlock()
	if got, _ := look("另一句", idle); got != "" {
		t.Fatalf("问不到最后输入时: %q", got)
	}
	rm.mu.Lock()
	cached := rm.orcaDraft
	rm.mu.Unlock()
	if cached == "另一句" {
		t.Fatal("问不到也记下了")
	}

	// 别处照旧：Orca 的会话一律当输入框是空的
	if styled, _, _ := s.captureStyled(name); promptText(styled) != "" {
		t.Fatal("Orca 的会话应当一律当输入框是空的")
	}
}

func TestOrcaDraftSuggestion(t *testing.T) {
	for in, want := range map[string]string{
		"":                          "",
		"  \n ":                     "",
		"MPR7 交给 OAuth scope 线修":    "MPR7 交给 OAuth scope 线修",
		"要不要交给那条\n线去修":              "要不要交给那条线去修",
		"commit and\npush":          "commit and push",
		`Try "fix lint"`:            "",
		"Press up to edit queued x": "",
	} {
		if got := orcaDraftSuggestion(in); got != want {
			t.Errorf("%q → %q, 要 %q", in, got, want)
		}
	}
}
