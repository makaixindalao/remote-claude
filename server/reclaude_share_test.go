package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// 照 dev 上 2026-10-26 的样子：100 装着原来的 ~/.claude，200 是后来绑的、已经用了一阵，300 刚绑上、有 claude 正在用
func TestShareBindings(t *testing.T) {
	acc := t.TempDir()
	main := filepath.Join(acc, "100", "config")
	b200 := filepath.Join(acc, "200", "config")
	b300 := filepath.Join(acc, "300", "config")
	writeFiles(t, main, map[string]string{
		"projects/-p1/a.jsonl": "a\n",
		"history.jsonl":        "h1\n",
		"settings.json":        `{"who":"main","hooks":{"Stop":[]},"statusLine":{"command":"x"}}`,
		"CLAUDE.md":            "main memo",
		"skills/s1/SKILL.md":   "s1",
		"plugins/same.json":    `{"same":true}`,
		".credentials.json":    "c100",
		".claude.json":         `{"oauthAccount":{"a":1},"mcpServers":{"m1":{"command":"x"}},"projects":{"/x":{"hasTrustDialogAccepted":true}}}`,
	})
	writeFiles(t, b200, map[string]string{
		"projects/-p1/b.jsonl":             "b\n",
		"projects/-p1/b/subagents/s.jsonl": "s\n",
		"projects/-p2/c.jsonl":             "c\n",
		"history.jsonl":                    "h2\n",
		"settings.json":                    `{"who":"200","env":{"HTTPS_PROXY":"http://127.0.0.1:1"}}`,
		"CLAUDE.md":                        "old memo",
		"skills/synced/x":                  "x",
		"plugins/same.json":                `{"same":true}`,
		"plans/plan.md":                    "plan",
		"sessions/999999999.json":          "{}", // 早就退出了的
		".credentials.json":                "c200",
		".claude.json":                     `{"oauthAccount":{"b":2},"projects":{"/y":{}}}`,
	})
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(main, "settings.json"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(b200, "CLAUDE.md"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../target", filepath.Join(b200, "skills", "rel")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, b300, map[string]string{"sessions/" + strconv.Itoa(os.Getpid()) + ".json": "{}"})

	if err := shareBindings(acc); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"projects", "history.jsonl", "settings.json", "skills", "plans", "sessions"} {
		if target, err := os.Readlink(filepath.Join(b200, name)); err != nil || target != filepath.Join(main, name) {
			t.Fatalf("200/%s 应该链到主目录，得到 %q %v", name, target, err)
		}
	}
	for _, f := range []string{"projects/-p1/a.jsonl", "projects/-p1/b.jsonl", "projects/-p1/b/subagents/s.jsonl", "projects/-p2/c.jsonl", "plans/plan.md", "skills/s1/SKILL.md", "skills/synced/x", "sessions/999999999.json"} {
		if _, err := os.Stat(filepath.Join(main, f)); err != nil {
			t.Fatalf("主目录里少了 %s", f)
		}
	}
	if got := readFile(t, filepath.Join(main, "history.jsonl")); got != "h1\nh2\n" {
		t.Fatalf("history = %q", got)
	}
	if target, _ := os.Readlink(filepath.Join(main, "skills", "rel")); target != filepath.Join(b200, "..", "..", "target") && target != filepath.Clean(filepath.Join(b200, "skills", "../../target")) {
		t.Fatalf("相对链接搬过去后应该改成绝对的，得到 %q", target)
	}
	// 两边都有的 settings.json：按键并起来，同名键听主目录的（200 的虽然新，那边 /model 换的不算数）；
	// 主目录的 hooks、statusLine 不能丢（reclaude 给新绑定写的只有代理那几项），200 多出来的 env 补上。两份原样都收进 200 的 backups
	var st map[string]any
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(main, "settings.json"))), &st); err != nil {
		t.Fatal(err)
	}
	if st["who"] != "main" || st["hooks"] == nil || st["statusLine"] == nil || st["env"] == nil {
		t.Fatalf("settings = %v", st)
	}
	if stashed, _ := filepath.Glob(filepath.Join(b200, "backups", "settings.json.rcweb-*")); len(stashed) != 2 {
		t.Fatalf("settings 原样应该收两份：%v", stashed)
	}
	// 一模一样的不收
	if stashed, _ := filepath.Glob(filepath.Join(b200, "backups", "plugins__same.json.rcweb-*")); len(stashed) != 0 {
		t.Fatalf("一样的文件不用收：%v", stashed)
	}
	// 不是 JSON 的：新的留下。200 那份旧，收起来
	if got := readFile(t, filepath.Join(main, "CLAUDE.md")); got != "main memo" {
		t.Fatalf("CLAUDE.md = %q", got)
	}
	if stashed, _ := filepath.Glob(filepath.Join(b200, "backups", "CLAUDE.md.rcweb-*")); len(stashed) != 1 || readFile(t, stashed[0]) != "old memo" {
		t.Fatalf("旧 CLAUDE.md 没收好：%v", stashed)
	}
	// 账号相关的各自留着；.claude.json 补上了 MCP 和项目记录，账号信息没动
	if got := readFile(t, filepath.Join(b200, ".credentials.json")); got != "c200" {
		t.Fatalf("凭据被动了：%q", got)
	}
	var cj struct {
		OAuth    map[string]int             `json:"oauthAccount"`
		MCP      map[string]json.RawMessage `json:"mcpServers"`
		Projects map[string]json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(b200, ".claude.json"))), &cj); err != nil {
		t.Fatal(err)
	}
	if cj.OAuth["b"] != 2 || cj.OAuth["a"] != 0 || cj.MCP["m1"] == nil || cj.Projects["/x"] == nil || cj.Projects["/y"] == nil {
		t.Fatalf(".claude.json = %+v", cj)
	}

	// 300 有 claude 在用：这次没动
	if fi, err := os.Lstat(filepath.Join(b300, "projects")); err == nil {
		t.Fatalf("300 不该动，却有了 projects（%v）", fi.Mode())
	}

	// 再来一次：什么都不变；300 的 claude 退出了，这次接上
	if err := os.Remove(filepath.Join(b300, "sessions", strconv.Itoa(os.Getpid())+".json")); err != nil {
		t.Fatal(err)
	}
	if err := shareBindings(acc); err != nil {
		t.Fatal(err)
	}
	if target, _ := os.Readlink(filepath.Join(b200, "projects")); target != filepath.Join(main, "projects") {
		t.Fatalf("第二次后 200/projects = %q", target)
	}
	for _, name := range []string{"projects", "settings.json", "sessions", "skills"} {
		if target, err := os.Readlink(filepath.Join(b300, name)); err != nil || target != filepath.Join(main, name) {
			t.Fatalf("300/%s = %q %v", name, target, err)
		}
	}
	if _, err := os.Stat(filepath.Join(b300, ".claude.json")); err != nil {
		t.Fatal("300 应该得到一份补了 MCP 的 .claude.json")
	}
	if ents, _ := os.ReadDir(filepath.Join(main, "projects", "-p1")); len(ents) != 3 { // a.jsonl b.jsonl b/
		t.Fatalf("主目录 -p1 = %d 项", len(ents))
	}
	if strings.Contains(readFile(t, filepath.Join(main, "history.jsonl")), "h2\nh2") {
		t.Fatal("history 重复接了")
	}
}

// 只有一个绑定、或者还没整理成多组织布局：什么都不做
func TestShareBindingsNoop(t *testing.T) {
	acc := t.TempDir()
	if err := shareBindings(filepath.Join(acc, "missing")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, filepath.Join(acc, "1", "config"), map[string]string{"projects/-p/a.jsonl": "a"})
	if err := shareBindings(acc); err != nil {
		t.Fatal(err)
	}
}

// reclaude 在终端里重新登录出来的新绑定（2026-11-17 dev：52976 被解绑，重新登录成 56641）：
// rcweb 不重启也要接到共用数据上，不然新对话的 claude 没有原来的设置，卡在 Bypass 模式的警告框上
func TestShareNewBinding(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	rec := filepath.Join(home, ".rec", "claude")
	main := filepath.Join(rec, "accounts", "100", "config")
	nb := filepath.Join(rec, "accounts", "300", "config")
	writeFiles(t, main, map[string]string{
		"projects/-p/a.jsonl": "a\n",
		"settings.json":       `{"skipDangerousModePermissionPrompt":true}`,
		".claude.json":        `{"projects":{"/x":{"hasTrustDialogAccepted":true}}}`,
	})
	writeFiles(t, nb, map[string]string{
		"projects/-q/b.jsonl": "b\n",
		"settings.json":       `{"env":{"HTTPS_PROXY":"http://127.0.0.1:1"}}`,
		".credentials.json":   "c300",
		".claude.json":        `{"oauthAccount":{"b":3}}`,
	})
	writeFiles(t, rec, map[string]string{"current": "100\n"})
	s := &Server{cfg: &Config{ClaudeDir: filepath.Join(home, ".claude")}, settings: newSettingsStore(t.TempDir())}
	must(t, s.settings.update(func(v *Settings) { v.UseReclaude = true }))
	linked := func() bool {
		fi, err := os.Lstat(filepath.Join(nb, "projects"))
		return err == nil && fi.Mode()&os.ModeSymlink != 0
	}

	// 当前就是主目录：别的绑定不归这里管（启动时、页面上绑定 / 切组织时接）
	s.shareNewBinding()
	if linked() {
		t.Fatal("当前是主目录时不该动别的绑定")
	}

	// 切到了新绑定，终端里有 claude 正用着：先不动
	writeFiles(t, rec, map[string]string{"current": "300\n"})
	live := filepath.Join(nb, "sessions", strconv.Itoa(os.Getpid())+".json")
	writeFiles(t, nb, map[string]string{"sessions/" + strconv.Itoa(os.Getpid()) + ".json": "{}"})
	s.shareNewBinding()
	if linked() {
		t.Fatal("有 claude 在用时不该动")
	}

	// 退了：接上，原来的设置、对话、信任记录都在；登录凭据留在自己那儿
	must(t, os.Remove(live))
	s.shareNewBinding()
	if !linked() {
		t.Fatal("新绑定没接上")
	}
	if got := s.claudeDir(); got != nb {
		t.Fatalf("claudeDir = %s", got)
	}
	settings := readFile(t, filepath.Join(nb, "settings.json"))
	if !strings.Contains(settings, "skipDangerousModePermissionPrompt") || !strings.Contains(settings, "HTTPS_PROXY") {
		t.Fatalf("settings.json 没并好：%s", settings)
	}
	if readFile(t, filepath.Join(main, "projects", "-q", "b.jsonl")) != "b\n" {
		t.Fatal("新绑定自己的对话没并进主目录")
	}
	if !strings.Contains(readFile(t, filepath.Join(nb, ".claude.json")), "hasTrustDialogAccepted") {
		t.Fatal("信任记录没补过去")
	}
	if fi, err := os.Lstat(filepath.Join(nb, ".credentials.json")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("登录凭据该留在自己目录里")
	}

	// 已经接好了：再看也不动
	s.shareNewBinding()
	if !linked() {
		t.Fatal("接好了又被改了")
	}
}
