package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type projectRig struct {
	t *testing.T
	s *Server
}

func newProjectRig(t *testing.T, projects ...string) *projectRig {
	t.Helper()
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	cfg := &Config{Root: t.TempDir(), Projects: projects, ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), Password: "x"}
	for _, p := range projects {
		must(t, os.MkdirAll(filepath.Join(cfg.Root, p), 0o755))
	}
	s := newServer(cfg)
	t.Cleanup(func() { s.workflows.shutdown() })
	return &projectRig{t: t, s: s}
}

func (r *projectRig) post(h http.HandlerFunc, body map[string]any) (int, map[string]any) {
	r.t.Helper()
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest("POST", "/", strings.NewReader(string(b))))
	var v map[string]any
	must(r.t, json.Unmarshal(w.Body.Bytes(), &v))
	return w.Code, v
}

func (r *projectRig) create(name string) (int, map[string]any) {
	r.t.Helper()
	return r.post(r.s.handleProjectCreate, map[string]any{"name": name})
}

func (r *projectRig) remove(name string, trash bool) (int, map[string]any) {
	r.t.Helper()
	return r.post(r.s.handleProjectDelete, map[string]any{"project": name, "trash": trash})
}

func (r *projectRig) dir(name string) string { return filepath.Join(r.s.cfg.Root, name) }

// names：重新起一个 Server 来列，确认都存住了
func (r *projectRig) names() string {
	var out []string
	for _, p := range newServer(r.s.cfg).projectList() {
		out = append(out, p.name)
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// claude 在 root 下的某个目录里开过会话：这个目录就会被发现成项目
func (r *projectRig) claude(name string) {
	d := filepath.Join(r.s.projectsDir(), mangle(r.dir(name)))
	must(r.t, os.MkdirAll(d, 0o755))
	must(r.t, os.WriteFile(filepath.Join(d, "11111111-0000-4000-8000-000000000001.jsonl"), []byte(`{"type":"user","cwd":"`+r.dir(name)+`"}`+"\n"), 0o600))
}

func (r *projectRig) codex(id, name string) {
	d := filepath.Join(r.s.cfg.CodexDir, "sessions", "2026", "10", "20")
	must(r.t, os.MkdirAll(d, 0o755))
	must(r.t, os.WriteFile(filepath.Join(d, "rollout-2026-10-20T10-00-00-"+id+".jsonl"),
		[]byte(`{"type":"session_meta","payload":{"id":"`+id+`","cwd":"`+r.dir(name)+`","originator":"codex-tui","source":"cli"}}`+"\n"), 0o600))
}

func TestCreateProject(t *testing.T) {
	r := newProjectRig(t, "app")

	// 目录一起建好，分层的也行；重启后还在
	code, v := r.create(" tools/demo/ ")
	if code != 200 || v["name"] != "tools/demo" || v["existed"] != false || !isDir(r.dir("tools/demo")) {
		t.Fatalf("新建: %d %v", code, v)
	}
	if got := r.names(); got != "app,tools/demo" {
		t.Fatalf("列表 = %s", got)
	}

	// 目录本来就有：直接加进来，里面的东西不动
	must(t, os.MkdirAll(r.dir("old"), 0o755))
	must(t, os.WriteFile(filepath.Join(r.dir("old"), "keep"), []byte("x"), 0o600))
	if code, v := r.create("old"); code != 200 || v["existed"] != true {
		t.Fatalf("目录本来就有: %d %v", code, v)
	}
	if _, err := os.Stat(filepath.Join(r.dir("old"), "keep")); err != nil {
		t.Error("动了里面的文件")
	}

	// 不收的名字，一个目录都不能建出来
	for _, bad := range []string{"", " / ", "..", "../out", "a/../../out", "a..b", ".hidden", "a b", "-x", "/etc/../x", "项目"} {
		if code, _ := r.create(bad); code != 400 {
			t.Errorf("%q: %d", bad, code)
		}
	}
	// 绝对路径不能剥掉开头 / 后拼到 Root 下面建出嵌套空目录
	absExisting := filepath.Join(r.s.cfg.Root, "old")
	for _, abs := range []string{"/abs/path", "/abs/path/", absExisting} {
		code, v := r.create(abs)
		if code != 400 || !strings.Contains(v["error"].(string), "不能以 / 开头") {
			t.Errorf("绝对路径 %q: %d %v", abs, code, v)
		}
		if isDir(r.dir(strings.Trim(abs, "/"))) {
			t.Errorf("绝对路径 %q 在 Root 下建出了嵌套目录", abs)
		}
	}
	if isDir(filepath.Join(filepath.Dir(r.s.cfg.Root), "out")) {
		t.Error("建到根目录外面去了")
	}

	if code, _ := r.create("app"); code != 409 {
		t.Errorf("已经在列表里的: %d", code)
	}
	must(t, os.Symlink(r.dir("app"), r.dir("alias")))
	if code, v := r.create("alias"); code != 409 || !strings.Contains(v["error"].(string), "app") {
		t.Errorf("软链指到已有的项目: %d %v", code, v)
	}
	must(t, os.WriteFile(r.dir("file"), nil, 0o600))
	if code, _ := r.create("file"); code != 409 {
		t.Errorf("是个文件: %d", code)
	}

	// 配置里写着、目录却没了的：新建就是把目录补上
	must(t, os.RemoveAll(r.dir("app")))
	if code, _ := r.create("app"); code != 200 || !isDir(r.dir("app")) {
		t.Errorf("补目录: %d", code)
	}
	if slices.Contains(r.s.settings.get().ExtraProjects, "app") {
		t.Error("配置里有的不用再记一份")
	}
}

// 只从列表移除：目录不动，配置里写着的、会话记录里发现的都不能自己再冒出来，明确加回来的才算
func TestDeleteProjectKeepsDir(t *testing.T) {
	r := newProjectRig(t, "app")
	must(t, os.MkdirAll(r.dir("found/sub"), 0o755))
	r.claude("found")
	r.codex("01a10a3d-b41d-72f1-992b-000000000001", "found/sub")
	r.create("mine")
	must(t, os.MkdirAll(r.dir("synced"), 0o755))
	must(t, os.WriteFile(filepath.Join(stateDir(), "synced-projects"), []byte("synced\nother\n"), 0o600))
	if got := r.names(); got != "app,found,mine,synced" {
		t.Fatalf("一开始 = %s", got)
	}

	r.post(r.s.handleProjectHide, map[string]any{"project": "app", "hidden": true})
	for _, name := range []string{"app", "found", "mine", "synced"} {
		if code, v := r.remove(name, false); code != 200 || v["trash"] != "" {
			t.Fatalf("删 %s: %d %v", name, code, v)
		}
		if !isDir(r.dir(name)) {
			t.Errorf("%s 的目录没了", name)
		}
	}
	if got := r.names(); got != "" {
		t.Fatalf("删完 = %s", got)
	}
	if code, _ := r.remove("app", false); code != 404 {
		t.Errorf("再删一次: %d", code)
	}

	// 发现来的名字不合新建的规矩（中文、空格），删了照样加得回来
	must(t, os.MkdirAll(r.dir("我的 项目"), 0o755))
	r.codex("01a10a3d-b41d-72f1-992b-000000000002", "我的 项目")
	r.s = newServer(r.s.cfg) // 会话列表有几秒缓存
	if code, _ := r.remove("我的 项目", false); code != 200 || r.names() != "" {
		t.Fatalf("删发现来的: %d %s", code, r.names())
	}
	if code, v := r.create("我的 项目"); code != 200 || r.names() != "我的 项目" {
		t.Fatalf("加回来: %d %v %s", code, v, r.names())
	}
	r.remove("我的 项目", false)

	// 新建同名的 = 加回来，以前的隐藏也不算了
	if code, v := r.create("app"); code != 200 || v["existed"] != true {
		t.Fatalf("加回来: %d %v", code, v)
	}
	if code, _ := r.create("found"); code != 200 {
		t.Fatal("加回来: found")
	}
	// sync.sh 又同步了一次：没在名单里就追加
	data, err := os.ReadFile(filepath.Join(stateDir(), "synced-projects"))
	must(t, err)
	if string(data) != "other\n" {
		t.Errorf("synced-projects = %q", data)
	}
	must(t, os.WriteFile(filepath.Join(stateDir(), "synced-projects"), append(data, "synced\n"...), 0o600))
	if got := r.names(); got != "app,found,synced" {
		t.Errorf("加回来以后 = %s", got)
	}
	if st := r.s.settings.get(); len(st.HiddenProjects) != 0 || slices.Contains(st.RemovedProjects, "app") {
		t.Errorf("没清干净: %+v %+v", st.HiddenProjects, st.RemovedProjects)
	}
}

func TestDeleteProjectTrashesDir(t *testing.T) {
	r := newProjectRig(t, "app", "tool", "tool/inner")
	must(t, os.WriteFile(filepath.Join(r.dir("app"), "main.go"), []byte("package main"), 0o600))

	code, v := r.remove("app", true)
	if code != 200 {
		t.Fatalf("删: %d %v", code, v)
	}
	dest := v["trash"].(string)
	if filepath.Dir(dest) != r.dir(projectTrashDir) || isDir(r.dir("app")) {
		t.Fatalf("没挪进回收站: %s", dest)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "app", "main.go")); string(b) != "package main" {
		t.Error("文件没跟着过去")
	}
	var meta map[string]string
	b, _ := os.ReadFile(filepath.Join(dest, "meta.json"))
	must(t, json.Unmarshal(b, &meta))
	if meta["originalPath"] != r.dir("app") {
		t.Errorf("meta = %v", meta)
	}
	if got := r.names(); got != "tool,tool/inner" {
		t.Errorf("删完 = %s", got)
	}

	// 里面套着别的项目：不许连带挪走；只从列表移除可以
	if code, v := r.remove("tool", true); code != 409 || !strings.Contains(v["error"].(string), "tool/inner") || !isDir(r.dir("tool")) {
		t.Errorf("套着别的项目: %d %v", code, v)
	}
	if code, _ := r.remove("tool", false); code != 200 {
		t.Errorf("只移除: %d", code)
	}
	if got := r.names(); got != "tool/inner" {
		t.Errorf("里面那个还在 = %s", got)
	}

	// 会话记录还在、目录已经没了的不会再冒出来；重新新建是个空目录
	if code, v := r.create("app"); code != 200 || v["existed"] != false {
		t.Errorf("重新新建: %d %v", code, v)
	}
	if entries, _ := os.ReadDir(r.dir("app")); len(entries) != 0 {
		t.Error("重新新建的不是空的")
	}
}

// 装着 CLI 数据、rcweb 状态的目录，和根目录外面的，不挪
func TestDeleteProjectRefusesDataDirs(t *testing.T) {
	r := newProjectRig(t, "home")
	r.s.cfg.CodexDir = filepath.Join(r.dir("home"), ".codex")
	must(t, os.MkdirAll(r.s.cfg.CodexDir, 0o755))
	if code, v := r.remove("home", true); code != 409 || !isDir(r.s.cfg.CodexDir) {
		t.Errorf("CLI 的数据目录: %d %v", code, v)
	}
	out := filepath.Join(filepath.Dir(r.s.cfg.Root), filepath.Base(r.s.cfg.Root)+"-out")
	must(t, os.MkdirAll(out, 0o755))
	r.s.cfg.Projects = []string{"../" + filepath.Base(out)}
	if code, v := r.remove(r.s.cfg.Projects[0], true); code != 409 || !isDir(out) {
		t.Errorf("根目录外面: %d %v", code, v)
	}
}

// 里面还开着对话（休眠着的也算）、还有没做完的编排任务：先不让删
func TestDeleteProjectInUse(t *testing.T) {
	r := newProjectRig(t, "app", "app2")
	r.s.status.m["cc-app"] = &agentState{Agent: agentClaude, SessionID: "11111111-0000-4000-8000-000000000009", Cwd: filepath.Join(r.dir("app"), "sub"), Status: "idle", Asleep: 1}
	for _, trash := range []bool{false, true} {
		if code, v := r.remove("app", trash); code != 409 || !strings.Contains(v["error"].(string), "cc-app") || !isDir(r.dir("app")) {
			t.Errorf("开着对话 trash=%v: %d %v", trash, code, v)
		}
	}
	if code, v := r.remove("app2", true); code != 200 { // 名字是前缀的不算
		t.Errorf("app2: %d %v", code, v)
	}
	delete(r.s.status.m, "cc-app")

	task := &WorkflowTask{ID: "wf-1", Title: "改登录", Project: "app", Status: wfTaskExecuting}
	_, err := r.s.workflows.store.put(task)
	must(t, err)
	if code, v := r.remove("app", true); code != 409 || !strings.Contains(v["error"].(string), "改登录") {
		t.Errorf("编排任务没做完: %d %v", code, v)
	}
	_, err = r.s.workflows.store.update("wf-1", 0, func(t *WorkflowTask) error { t.Status = wfTaskCompleted; return nil })
	must(t, err)
	if code, v := r.remove("app", true); code != 200 {
		t.Errorf("做完了: %d %v", code, v)
	}
}

// 主仓库进了回收站，工作流留下的 worktree 不能各自变成一个项目
func TestInternalDirsNotProjects(t *testing.T) {
	r := newProjectRig(t, "app")
	wt := workflowTreesDir + "/gone/abc/u1"
	must(t, os.MkdirAll(r.dir(wt), 0o755))
	r.claude(wt)
	r.codex("01a10a3d-b41d-72f1-992b-000000000001", wt)
	if got := r.names(); got != "app" {
		t.Errorf("列表 = %s", got)
	}
}

func (r *projectRig) rename(name, title string) (int, map[string]any) {
	r.t.Helper()
	return r.post(r.s.handleProjectRename, map[string]any{"project": name, "title": title})
}

// title：重新起一个 Server 来看，确认存住了
func (r *projectRig) title(name string) string {
	r.t.Helper()
	for _, p := range newServer(r.s.cfg).projects() {
		if p.Name == name {
			return p.Title
		}
	}
	r.t.Fatalf("列表里没有 %s", name)
	return ""
}

func TestProjectRename(t *testing.T) {
	r := newProjectRig(t, "app", "tool/x")
	if code, v := r.rename("app", "  我的  应用 "); code != 200 {
		t.Fatalf("改名: %d %v", code, v)
	}
	if got := r.title("app"); got != "我的 应用" {
		t.Errorf("名称 = %q", got)
	}
	// 目录、接口里认的名字都不变
	if r.names() != "app,tool/x" || !isDir(r.dir("app")) {
		t.Errorf("项目或目录变了: %s", r.names())
	}

	for _, c := range []struct {
		name, title string
		code        int
	}{
		{"nope", "x", 404},
		{"tool/x", "我的 应用", 409},                 // 和别的项目的显示名称一样
		{"tool/x", "app", 409},                   // 和别的项目的目录名一样
		{"tool/x", strings.Repeat("长", 81), 400}, // 太长
		{"app", "我的 应用", 200},                    // 没变
	} {
		if code, v := r.rename(c.name, c.title); code != c.code {
			t.Errorf("%s → %q: %d %v，要 %d", c.name, c.title, code, v, c.code)
		}
	}
	if got := r.title("tool/x"); got != "" {
		t.Errorf("没改成的也存了: %q", got)
	}

	// 写目录名的地方跟着换；子目录还是写自己的
	for dir, want := range map[string]string{"app": "修登录 · 我的 应用", "app/web": "修登录 · web"} {
		if got := r.s.status.where(&agentState{Title: "修登录", Cwd: r.dir(dir)}, "cc-app"); got != want {
			t.Errorf("通知里 %s: %q", dir, got)
		}
	}
	r.s.status.update("cc-app", true, func(a *agentState) {
		a.Agent, a.Status, a.Cwd, a.Asleep = agentClaude, "idle", r.dir("app"), 1
	})
	if list := r.s.sleepingSessions(nil); len(list) != 1 || list[0].Place != "我的 应用" {
		t.Errorf("会话列表里: %+v", list)
	}

	// 清空、填回目录名都是不要了
	for _, back := range []string{"", "app"} {
		must(t, r.s.settings.update(func(v *Settings) { v.setProjectTitle("app", "旧名") }))
		if code, _ := r.rename("app", back); code != 200 || r.title("app") != "" {
			t.Errorf("填 %q 没回到目录名: %d %q", back, code, r.title("app"))
		}
	}
}

// 只移出列表的，加回来还是改过的名称；目录移走了的不留
func TestProjectRenameThenDelete(t *testing.T) {
	r := newProjectRig(t, "app", "gone")
	for _, name := range []string{"app", "gone"} {
		if code, v := r.rename(name, name+" 改过"); code != 200 {
			t.Fatalf("改名: %d %v", code, v)
		}
	}
	if code, v := r.remove("app", false); code != 200 {
		t.Fatalf("移出列表: %d %v", code, v)
	}
	if code, v := r.create("app"); code != 200 || r.title("app") != "app 改过" {
		t.Errorf("加回来: %d %v", code, v)
	}
	if code, v := r.remove("gone", true); code != 200 {
		t.Fatalf("移走目录: %d %v", code, v)
	}
	if code, v := r.create("gone"); code != 200 || r.title("gone") != "" {
		t.Errorf("重新新建的不该带着旧名称: %d %v", code, v)
	}
}
