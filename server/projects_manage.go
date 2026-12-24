package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// 设置 → 项目：新建、改名、删除（隐藏 / 显示见 projects.go 的 handleProjectHide，从 git 克隆见 projects_git.go）。
//
// 新建 = 在 Root 下建好目录，记进这台机器的 settings.json（extraProjects）；目录本来就有的直接加进列表。
//
// 删除 = 从列表里拿掉。项目不只是配置里列的，还有从会话记录里发现的，光从名单上划掉它自己又会冒出来，
// 所以另记一份删掉了的（removedProjects），projectList 不再列它；用同一个名字新建、克隆、sync 过来就又回来了。
// 可以顺带把目录挪进 <Root>/.rcweb-trash/（和删会话一样是挪走，不真删）。会话记录两种都不动。
//
// 改名 = 只改页面上显示的名称（projectTitles），目录不动、接口里认的还是目录名：会话记录、worktree、同步、在跑的对话
// 全是按目录路径认项目的，目录一改名就都对不上了。

// 放在 Root 下、但不是项目的目录：回收站，工作流给各单元建的 worktree（workflow_git.go 的 worktreeBase）
const (
	projectTrashDir  = ".rcweb-trash"
	workflowTreesDir = ".rc-worktrees"
)

func internalDir(name string) bool {
	first, _, _ := strings.Cut(filepath.ToSlash(name), "/")
	return first == projectTrashDir || first == workflowTreesDir
}

// cleanProjectName 校验页面上填的项目名（相对 Root，可以用 / 分层，不收绝对路径）
func cleanProjectName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if onWindows {
		trimmed = strings.ReplaceAll(trimmed, `\`, "/")
	}
	if strings.HasPrefix(trimmed, "/") {
		return "", errors.New("项目名不能以 / 开头，请填相对项目根目录的路径: " + trimmed)
	}
	name := strings.TrimRight(trimmed, "/")
	if name == "" {
		return "", errors.New("要填项目名")
	}
	if !projectNameRe.MatchString(name) || strings.Contains(name, "..") {
		return "", errors.New("项目名只能是字母、数字、. _ -，可以用 / 分层: " + name)
	}
	return name, nil
}

// removedProjects：页面上删掉了的。之后又明确加回来的（新建、克隆、sync.sh 同步）不算
func removedProjects(st Settings, synced []string) map[string]bool {
	out := map[string]bool{}
	for _, name := range st.RemovedProjects {
		if !slices.Contains(st.ExtraProjects, name) && !slices.Contains(synced, name) {
			out[name] = true
		}
	}
	return out
}

func without(list []string, name string) []string {
	var out []string
	for _, v := range list {
		if v != name {
			out = append(out, v)
		}
	}
	return out
}

// POST /api/projects {"name": "…"}：新建项目，目录一起建好
func (s *Server) handleProjectCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	// 删掉了的加回来，名字照原样认：从会话记录里发现的项目，目录名可以有中文、空格、以 . 开头，不合新建的规矩
	name := strings.TrimSpace(body.Name)
	if !slices.Contains(s.settings.get().RemovedProjects, name) {
		var err error
		if name, err = cleanProjectName(name); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	dir := filepath.Join(s.cfg.Root, filepath.FromSlash(name))
	fi, err := os.Stat(dir)
	existed := err == nil
	if existed {
		if !fi.IsDir() {
			writeErr(w, http.StatusConflict, dir+" 已经有了，而且不是目录")
			return
		}
		// 按目录认，不按名字：macOS 上大小写不同的名字是同一个目录，软链也可能指到已有的项目上
		for _, p := range s.projectList() {
			if pi, err := os.Stat(p.path); err != nil || !os.SameFile(fi, pi) {
				continue
			}
			msg := p.name + " 已经在项目列表里了"
			if slices.Contains(s.settings.get().HiddenProjects, p.name) {
				msg += "，只是隐藏着，点「显示」就行"
			}
			writeErr(w, http.StatusConflict, msg)
			return
		}
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "建不了目录: "+err.Error())
		return
	}
	if err := s.addExtraProject(name); err != nil {
		writeErr(w, http.StatusInternalServerError, "存不下: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{"name": name, "path": dir, "existed": existed})
}

// POST /api/project/delete {"project": "…", "trash": true|false}：从列表里拿掉；trash 再把目录挪进回收站
func (s *Server) handleProjectDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project string `json:"project"`
		Trash   bool   `json:"trash"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	path, ok := s.projectPath(body.Project)
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个项目")
		return
	}
	trash := body.Trash && isDir(path)
	if msg := s.projectInUse(body.Project, path, trash); msg != "" {
		writeErr(w, http.StatusConflict, msg)
		return
	}
	dest := ""
	if trash {
		if err := s.projectTrashable(path); err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		var err error
		if dest, err = s.trashProject(body.Project, path); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	err := dropSyncedProject(body.Project)
	if err == nil {
		err = s.settings.update(func(v *Settings) {
			v.ExtraProjects = without(v.ExtraProjects, body.Project)
			v.HiddenProjects = without(v.HiddenProjects, body.Project)
			v.RemovedProjects = without(v.RemovedProjects, body.Project)
			// 只移出列表的留着改过的名称，加回来（撤销）还是它；目录都挪走了的，以后同名的是另一个项目
			if trash {
				v.setProjectTitle(body.Project, "")
			}
			// 目录挪走了，就只有配置里写死的还会列出来；目录还在的，会话记录也会把它再带出来
			if !trash || slices.Contains(s.cfg.Projects, body.Project) {
				v.RemovedProjects = append(v.RemovedProjects, body.Project)
			}
		})
	}
	if err != nil {
		msg := "存不下: " + err.Error()
		if dest != "" {
			if back := os.Rename(filepath.Join(dest, filepath.Base(path)), path); back != nil {
				msg += "；目录已经挪到 " + dest
			} else {
				_ = os.RemoveAll(dest)
			}
		}
		writeErr(w, http.StatusInternalServerError, msg)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "trash": dest})
}

// POST /api/project/rename {"project": "…", "title": "…"}：改显示名称。title 为空、或者就是目录名 = 回到显示目录名
func (s *Server) handleProjectRename(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project string `json:"project"`
		Title   string `json:"title"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	title := strings.Join(strings.Fields(body.Title), " ")
	if title == body.Project {
		title = ""
	}
	if utf8.RuneCountInString(title) > titleMax {
		writeErr(w, http.StatusBadRequest, "名称太长了")
		return
	}
	refs, titles := s.projectList(), s.settings.get().ProjectTitles
	if !slices.ContainsFunc(refs, func(p projRef) bool { return p.name == body.Project }) {
		writeErr(w, http.StatusNotFound, "没有这个项目")
		return
	}
	// 选项目的地方只看得到名称，两个一样的就分不出来了
	for _, p := range refs {
		if title != "" && p.name != body.Project && (title == p.name || title == titles[p.name]) {
			writeErr(w, http.StatusConflict, "已经有项目叫「"+title+"」了")
			return
		}
	}
	if err := s.settings.update(func(v *Settings) { v.setProjectTitle(body.Project, title) }); err != nil {
		writeErr(w, http.StatusInternalServerError, "存不下: "+err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// setProjectTitle：title 为空 = 不要了。换一份新的 map，不改原来那份：settings.get 给出去的和它是同一份，别处可能正在读
func (v *Settings) setProjectTitle(name, title string) {
	next := maps.Clone(v.ProjectTitles)
	if title == "" {
		delete(next, name)
	} else {
		if next == nil {
			next = map[string]string{}
		}
		next[name] = title
	}
	v.ProjectTitles = next
}

// projectPlaces：改过显示名称的项目，目录 → 名称。会话列表、通知里写目录名的地方用
func (s *Server) projectPlaces() map[string]string {
	titles := s.settings.get().ProjectTitles
	out := make(map[string]string, len(titles))
	for name, title := range titles {
		out[filepath.Join(s.cfg.Root, filepath.FromSlash(name))] = title
	}
	return out
}

// projectInUse：项目还在用就说清楚是什么占着，没有返回空串。
// 从列表里拿掉以后，里面的对话就认不出是哪个项目的（休眠了接不上、归档了找不到），所以只移出列表也要先结束它们；
// 空着的 shell 不算。
func (s *Server) projectInUse(name, path string, trash bool) string {
	refs := s.projectList()
	if trash {
		var inner []string
		for _, r := range refs {
			if strictlyUnder(path, r.path) {
				inner = append(inner, r.name)
			}
		}
		if len(inner) > 0 {
			return "目录里还有别的项目（" + strings.Join(inner, "、") + "），会被一起移走：先把它们删掉，或者只从列表移除"
		}
	}
	var open []string
	live := s.tmuxSessions()
	paths := refPaths(refs)
	for _, t := range append(live, s.sleepingSessions(live)...) {
		if t.Idle {
			continue
		}
		cwds := []string{t.Path}
		if a, ok := s.status.get(t.Name); ok && a.Cwd != "" {
			cwds = append(cwds, a.Cwd)
		}
		if slices.ContainsFunc(cwds, func(cwd string) bool {
			own, _ := s.owner(cwd, paths)
			return own == path || trash && cwd != "" && underDir(path, cwd)
		}) {
			open = append(open, cmp.Or(t.Title, t.Name))
		}
	}
	if len(open) > 0 {
		return fmt.Sprintf("里面还开着 %d 个对话或终端（%s），先结束或归档再删", len(open), someOf(open, 3))
	}
	var tasks []string
	for _, t := range s.workflows.store.list(name, "", "active") {
		if t.Status != wfTaskCompleted && t.Status != wfTaskCancelled && t.Status != wfTaskFailed {
			tasks = append(tasks, cmp.Or(t.Title, t.ID))
		}
	}
	if len(tasks) > 0 {
		return fmt.Sprintf("里面还有 %d 个没做完的编排任务（%s），先取消或归档再删", len(tasks), someOf(tasks, 3))
	}
	return ""
}

func someOf(list []string, n int) string {
	if len(list) <= n {
		return strings.Join(list, "、")
	}
	return strings.Join(list[:n], "、") + " 等"
}

// projectTrashable：有些目录挪走会出大事 —— 不在 Root 下面的，装着各个 CLI 的数据或者 rcweb 自己状态的
// （Root 是家目录时，在 ~/.claude 里开过会话，它也会被认成项目）
func (s *Server) projectTrashable(path string) error {
	if !strictlyUnder(s.cfg.Root, path) {
		return errors.New(path + " 不在项目根目录下，不挪它的目录")
	}
	for _, d := range []string{s.claudeDir(), s.cfg.CodexDir, s.cfg.GrokDir, s.cfg.AgyDir, s.cfg.OmpDir, s.cfg.OpencodeDir, stateDir()} {
		if d != "" && underDir(path, d) {
			return errors.New(path + " 里有 " + d + "（对话记录或 rcweb 的数据），不挪它的目录")
		}
	}
	return nil
}

// trashProject 把项目目录挪进 <Root>/.rcweb-trash/<时间>-<名字>/，旁边留一份 meta.json 记原来的位置。
// 放在 Root 下是为了同一个文件系统里改个名就行：不在一个盘上的（项目目录是单独挂载的）挪不动，报错，不去逐个拷
func (s *Server) trashProject(name, path string) (string, error) {
	base := filepath.Join(s.cfg.Root, projectTrashDir, time.Now().Format("20060102-150405")+"-"+strings.ReplaceAll(name, "/", "-"))
	if err := os.MkdirAll(filepath.Dir(base), 0o700); err != nil {
		return "", err
	}
	dest := base
	for i := 2; ; i++ { // 同一秒里删了两个拼出来一样的（a/b 和 a-b）
		err := os.Mkdir(dest, 0o700)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		dest = fmt.Sprintf("%s-%d", base, i)
	}
	if err := os.Rename(path, filepath.Join(dest, filepath.Base(path))); err != nil {
		_ = os.Remove(dest)
		return "", fmt.Errorf("挪 %s 失败: %w", path, err)
	}
	meta, _ := json.MarshalIndent(map[string]any{
		"project": name, "originalPath": path, "deletedAt": time.Now().Format(time.RFC3339),
	}, "", "  ")
	_ = os.WriteFile(filepath.Join(dest, "meta.json"), meta, 0o600)
	return dest, nil
}

// dropSyncedProject 从 sync.sh 追加的名单里去掉一个（见 syncedProjects）；以后再同步过来，它会重新加上
func dropSyncedProject(name string) error {
	path := filepath.Join(stateDir(), "synced-projects")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var keep []string
	found := false
	for _, l := range strings.SplitAfter(string(data), "\n") {
		if t := strings.TrimSpace(l); t != "" && filepath.Clean(t) == name {
			found = true
			continue
		}
		keep = append(keep, l)
	}
	if !found {
		return nil
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(keep, "")), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
