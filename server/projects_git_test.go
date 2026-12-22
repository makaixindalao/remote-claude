package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRepoName(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/you/demo-apis.git": "demo-apis",
		"https://github.com/you/dev-tools":     "dev-tools",
		"git@github.com:you/remote-claude.git": "remote-claude",
		"ssh://git@host:2222/a/b/c.git/":       "c",
	} {
		if got := repoName(in); got != want {
			t.Errorf("%s → %s，应该是 %s", in, got, want)
		}
	}
	if got := redactURL("https://me:tok@github.com/a/b.git"); got != "https://github.com/a/b.git" {
		t.Errorf("密码没去掉: %s", got)
	}
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "init.defaultBranch=main"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestProjectGit(t *testing.T) {
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	root := t.TempDir()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	s := newServer(&Config{Password: "pw", Name: "n", Root: root, ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), TmuxBin: "tmux"})
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	cookie := &http.Cookie{Name: cookieName, Value: s.auth.token(time.Now().Add(time.Hour).Unix())}
	post := func(path, body string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
		req.AddCookie(cookie)
		req.Header.Set("Origin", srv.URL)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		defer resp.Body.Close()
		var v map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&v)
		return resp.StatusCode, v
	}
	get := func(path string, v any) {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		defer resp.Body.Close()
		must(t, json.NewDecoder(resp.Body).Decode(v))
	}

	// 地址、名字不合规的不收
	for _, body := range []string{`{"url":"/etc"}`, `{"url":"file:///tmp/x"}`, `{"url":"--upload-pack=x"}`, `{"url":"https://h/a.git","name":"../x"}`, `{"url":"https://h/a.git","name":".hidden"}`} {
		if code, _ := post("/api/projects/clone", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, code)
		}
	}
	for _, body := range []string{`{"url":"https://h/a.git","name":"/abs/path"}`, `{"url":"https://h/a.git","name":"/"}`} {
		code, v := post("/api/projects/clone", body)
		if code != http.StatusBadRequest || !strings.Contains(v["error"].(string), "不能以 / 开头") {
			t.Errorf("%s: %d %v", body, code, v)
		}
	}
	if isDir(filepath.Join(root, "abs")) {
		t.Error("绝对路径在 Root 下建出了嵌套目录")
	}

	// 远端：一个裸仓库，带一个提交
	work := t.TempDir()
	bare := filepath.Join(t.TempDir(), "demo.git")
	gitT(t, work, "init", "-q")
	must(t, os.WriteFile(filepath.Join(work, "a.txt"), []byte("1\n"), 0o644))
	gitT(t, work, "add", ".")
	gitT(t, work, "commit", "-qm", "first")
	gitT(t, work, "clone", "-q", "--bare", work, bare)
	gitT(t, work, "remote", "add", "origin", bare)
	gitT(t, work, "fetch", "-q", "origin")
	gitT(t, work, "branch", "-q", "--set-upstream-to=origin/main")

	// 克隆（地址检查在 handler 里，本地裸仓库直接走 runClone）
	j := &cloneJob{CloneInfo: CloneInfo{ID: "j1", URL: bare, Project: "tools/demo", State: "running", Started: time.Now().UnixMilli()}}
	s.clones.add(j)
	dir := filepath.Join(root, "tools", "demo")
	must(t, os.MkdirAll(filepath.Dir(dir), 0o755))
	s.runClone(j, bare, dir)
	var snap CloneInfo
	get("/api/projects/clone/j1", &snap)
	if snap.State != "done" || !slices.Contains(s.settings.get().ExtraProjects, "tools/demo") {
		t.Fatalf("克隆: %+v %v", snap, s.settings.get().ExtraProjects)
	}
	if p, ok := s.projectPath("tools/demo"); !ok || p != dir {
		t.Fatalf("项目列表里没有它: %s %v", p, ok)
	}

	// 目录已经有了、是同一个仓库：直接加进列表（地址最后一段对得上就算）
	must(t, s.settings.update(func(v *Settings) { v.ExtraProjects = nil }))
	code, v := post("/api/projects/clone", `{"url":"https://example.com/someone/demo.git","name":"tools/demo"}`)
	if code != 200 || v["existed"] != true || !slices.Contains(s.settings.get().ExtraProjects, "tools/demo") {
		t.Fatalf("已有的目录: %d %v", code, v)
	}
	if code, v := post("/api/projects/clone", `{"url":"https://example.com/someone/other.git","name":"tools/demo"}`); code != http.StatusConflict {
		t.Errorf("同名目录是别的仓库: %d %v", code, v)
	}

	// 状态：远端多了一个提交、本地有一个没提交的改动
	must(t, os.WriteFile(filepath.Join(work, "b.txt"), []byte("2\n"), 0o644))
	gitT(t, work, "add", ".")
	gitT(t, work, "commit", "-qm", "second")
	gitT(t, work, "push", "-q", "origin", "main")
	must(t, os.WriteFile(filepath.Join(dir, "local.txt"), []byte("x\n"), 0o644))
	var st GitStatus
	get("/api/project/git?project=tools/demo&fetch=1", &st)
	if !st.Repo || st.Branch != "main" || st.Upstream != "origin/main" || st.Behind != 1 || st.Ahead != 0 || st.Dirty != 1 || st.Fetched == 0 || st.Subject != "first" {
		t.Fatalf("git 状态: %+v", st)
	}
	// 拉取：快进到 second
	code, v = post("/api/project/pull", `{"project":"tools/demo"}`)
	if code != 200 {
		t.Fatalf("拉取: %d %v", code, v)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if st := gitStatusOf(ctx, dir); st.Behind != 0 || st.Subject != "second" {
		t.Fatalf("拉完: %+v", st)
	}
	// 分叉了：不快进，说清楚
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-qm", "local")
	must(t, os.WriteFile(filepath.Join(work, "c.txt"), []byte("3\n"), 0o644))
	gitT(t, work, "add", ".")
	gitT(t, work, "commit", "-qm", "third")
	gitT(t, work, "push", "-q", "origin", "main")
	if code, v := post("/api/project/pull", `{"project":"tools/demo"}`); code != http.StatusConflict || !strings.Contains(v["error"].(string), "分叉") {
		t.Errorf("分叉: %d %v", code, v)
	}
	var notRepo GitStatus
	must(t, os.MkdirAll(filepath.Join(root, "plain"), 0o755))
	must(t, s.addExtraProject("plain"))
	get("/api/project/git?project=plain", &notRepo)
	if notRepo.Repo {
		t.Error("不是仓库的目录报成了仓库")
	}
}
