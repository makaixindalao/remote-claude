package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// git worktree、本机克隆不单列成项目：会话归主仓库，标上 worktree 名；配置里列了的照旧单列
func TestWorktreeProjects(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("没有 git")
	}
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	root := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	app := filepath.Join(root, "app")
	must(t, os.MkdirAll(app, 0o755))
	git(app, "init", "-q")
	git(app, "commit", "-q", "--allow-empty", "-m", "init")
	git(app, "worktree", "add", "-q", filepath.Join(root, "app-wt", "feat"))
	git(app, "worktree", "add", "-q", filepath.Join(root, "app-wt", "pinned"))
	git(app, "worktree", "add", "-q", filepath.Join(root, "app-wt", "claude-wt"))
	git(root, "clone", "-q", app, filepath.Join(root, "app-wt", "snap"))
	must(t, os.MkdirAll(filepath.Join(root, "app-wt", "feat", "sub"), 0o755))
	must(t, os.MkdirAll(filepath.Join(root, "plain"), 0o755))

	cfg := &Config{Root: root, Projects: []string{"app-wt/pinned"}, ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), Password: "x"}
	s := newServer(cfg)

	day := filepath.Join(cfg.CodexDir, "sessions", "2026", "10", "20")
	must(t, os.MkdirAll(day, 0o755))
	codex := func(id, cwd string) {
		must(t, os.WriteFile(filepath.Join(day, "rollout-2026-10-20T10-00-00-"+id+".jsonl"),
			[]byte(`{"type":"session_meta","payload":{"id":"`+id+`","cwd":"`+cwd+`","originator":"codex-tui","source":"cli"}}`+"\n"), 0o600))
	}
	codex("01a10a3d-b41d-72f1-992b-000000000001", filepath.Join(root, "app-wt", "feat"))
	codex("01a10a3d-b41d-72f1-992b-000000000002", filepath.Join(root, "app-wt", "feat", "sub"))
	codex("01a10a3d-b41d-72f1-992b-000000000003", filepath.Join(root, "app-wt", "snap"))
	codex("01a10a3d-b41d-72f1-992b-000000000004", filepath.Join(root, "app-wt", "pinned"))
	codex("01a10a3d-b41d-72f1-992b-000000000005", filepath.Join(root, "plain"))
	claude := func(id, cwd string) {
		dir := filepath.Join(s.projectsDir(), mangle(cwd))
		must(t, os.MkdirAll(dir, 0o755))
		must(t, os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(`{"type":"user","cwd":"`+cwd+`"}`+"\n"), 0o600))
	}
	claude("11111111-0000-4000-8000-000000000001", filepath.Join(root, "app-wt", "claude-wt"))
	claude("11111111-0000-4000-8000-000000000002", filepath.Join(root, "app-wt", "pinned"))

	var names []string
	for _, p := range s.projects() {
		names = append(names, p.Name)
	}
	slices.Sort(names)
	if got := strings.Join(names, ","); got != "app,app-wt/pinned,plain" {
		t.Fatalf("项目列表 = %s", got)
	}

	worktrees := map[string]string{}
	for _, si := range s.listSessions(app) {
		worktrees[si.ID] = si.Worktree
	}
	want := map[string]string{
		"01a10a3d-b41d-72f1-992b-000000000001": "feat",
		"01a10a3d-b41d-72f1-992b-000000000002": "feat", // worktree 的子目录
		"01a10a3d-b41d-72f1-992b-000000000003": "snap", // 本机克隆
		"11111111-0000-4000-8000-000000000001": "claude-wt",
	}
	if len(worktrees) != len(want) {
		t.Errorf("app 的会话 = %v", worktrees)
	}
	for id, wt := range want {
		if got, ok := worktrees[id]; !ok || got != wt {
			t.Errorf("%s: worktree = %q（在不在：%v），应该是 %q", id, got, ok, wt)
		}
	}
	// 配置里列了的 worktree 照旧单列，会话不重复算到主仓库里
	pinned := s.listSessions(filepath.Join(root, "app-wt", "pinned"))
	if len(pinned) != 2 || pinned[0].Worktree != "" || pinned[1].Worktree != "" {
		t.Errorf("app-wt/pinned 的会话 = %+v", pinned)
	}
	if info, ok := s.findSession(app, agentCodex, "01a10a3d-b41d-72f1-992b-000000000003"); !ok || info.Worktree != "snap" {
		t.Errorf("findSession 克隆里的会话: %+v %v", info, ok)
	}
	if info, ok := s.findSession(app, agentClaude, "11111111-0000-4000-8000-000000000001"); !ok || info.Worktree != "claude-wt" {
		t.Errorf("findSession worktree 里的 claude 会话: %+v %v", info, ok)
	}
	if got := s.projectOf(filepath.Join(root, "app-wt", "feat", "sub")); got != "app" {
		t.Errorf("projectOf worktree 子目录 = %q", got)
	}
}

func TestGitMain(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(root, rel)
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.WriteFile(p, []byte(content), 0o644))
	}
	must(t, os.MkdirAll(filepath.Join(root, "app", ".git", "worktrees", "a"), 0o755))
	write("wt/abs/.git", "gitdir: "+filepath.Join(root, "app", ".git", "worktrees", "a")+"\n")
	write("wt/rel/.git", "gitdir: ../../app/.git/worktrees/a\n")
	write("app/vendor/lib/.git", "gitdir: ../../.git/modules/lib\n") // 子模块
	write("bare-wt/.git", "gitdir: "+filepath.Join(root, "bare.git", "worktrees", "x")+"\n")
	must(t, os.MkdirAll(filepath.Join(root, "bare.git"), 0o755))
	write("clone/.git/config", "[core]\n\tbare = false\n[remote \"origin\"]\n\turl = "+filepath.Join(root, "app")+"/.git\n")
	write("fileurl/.git/config", "[remote \"origin\"]\n\turl = \"file://"+filepath.Join(root, "app")+"\"\n")
	write("github/.git/config", "[remote \"origin\"]\n\turl = git@github.com:a/b.git\n")
	write("outside/.git/config", "[remote \"origin\"]\n\turl = /somewhere/else\n")
	must(t, os.MkdirAll(filepath.Join(root, "wt", "abs", "deep", "er"), 0o755))
	// Mac 上建、同步过来的：记的是 Mac 的路径，靠软链指到 root 下
	alias := filepath.Join(t.TempDir(), "workspace")
	must(t, os.Symlink(root, alias))
	write("wt/synced/.git", "gitdir: "+filepath.Join(alias, "app", ".git", "worktrees", "a")+"\n")

	for rel, want := range map[string][2]string{
		"wt/abs":         {"app", "wt/abs"},
		"wt/abs/deep/er": {"app", "wt/abs"},
		"wt/rel":         {"app", "wt/rel"},
		"wt/synced":      {"app", "wt/synced"},
		"clone":          {"app", "clone"},
		"fileurl":        {"app", "fileurl"},
		"app":            {},
		"app/vendor/lib": {},
		"bare-wt":        {},
		"github":         {},
		"outside":        {},
		"nowhere":        {},
	} {
		main, top := gitMain(root, filepath.Join(root, rel))
		if want[0] != "" {
			want[0], want[1] = filepath.Join(root, want[0]), filepath.Join(root, want[1])
		}
		if main != want[0] || top != want[1] {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", rel, main, top, want[0], want[1])
		}
	}
	// Root 没设、设成 / 的：往上找到 / 就停，不能卡住
	for _, r := range []string{"", "/"} {
		if main, top := gitMain(r, filepath.Join(root, "nowhere", "deep")); main != "" || top != "" {
			t.Errorf("root=%q: got (%q, %q)", r, main, top)
		}
		if main, _ := gitMain(r, filepath.Join(root, "wt", "abs")); main != filepath.Join(root, "app") {
			t.Errorf("root=%q: worktree 的主仓库 = %q", r, main)
		}
	}
	// 根目录外面的不找
	if main, _ := gitMain(filepath.Join(root, "wt"), filepath.Join(root, "wt", "abs")); main != "" {
		t.Errorf("主仓库在根目录外面也认了: %q", main)
	}
}
