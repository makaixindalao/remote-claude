package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 项目 = Root 下的一个目录；它的 Claude 会话在 <ClaudeDir>/projects/<mangle(路径)>/*.jsonl，
// Claude 自建 worktree 里的会话在 <mangle(路径)>--claude-worktrees-<名字>/ 下。
// 和 rcsync 同一套推导（见 bin/rcsync 的 mangle）。git worktree、本机克隆也归主仓库，见 worktrees.go。
//
// codex / grok 的会话不按项目分目录（见 codex.go / grok.go），按会话记录的 cwd 归到项目里：
// 在项目子目录里开的也算这个项目，嵌套的项目归里面那个。

var sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

// Claude Code 把项目路径里非字母数字的字符一律换成 -
func mangle(p string) string {
	b := []byte(p)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			b[i] = '-'
		}
	}
	return string(b)
}

const worktreeInfix = "--claude-worktrees-"

type Project struct {
	Name       string         `json:"name"`            // 相对 Root，接口里当 key；没改过名称的，界面上显示的也是它
	Title      string         `json:"title,omitempty"` // 手动改的显示名称（projects_manage.go 的 handleProjectRename）
	Path       string         `json:"path"`
	Exists     bool           `json:"exists"`
	Sessions   int            `json:"sessions"` // 没归档的
	Archived   int            `json:"archived"`
	Agents     map[string]int `json:"agents"`     // 没归档的会话按 CLI 分：claude / codex / grok
	Recent     int            `json:"recent"`     // 没归档的里面，近 7 天有过动静的（新对话页上的统计）
	LastActive int64          `json:"lastActive"` // unix 毫秒
	Discovered bool           `json:"discovered,omitempty"`
	Hidden     bool           `json:"hidden,omitempty"` // 页面上隐藏了（见 handleProjectHide）
}

type SessionInfo struct {
	ID       string `json:"id"`
	Agent    string `json:"agent"`
	Title    string `json:"title"`
	Cwd      string `json:"cwd"`
	Worktree string `json:"worktree,omitempty"`
	Mtime    int64  `json:"mtime"`
	Size     int64  `json:"size"`
	Archived bool   `json:"archived,omitempty"`
	Status   string `json:"status,omitempty"` // 正在终端里跑时的状态（hooks 报的，见 agent_status.go）
	Tmux     string `json:"tmux,omitempty"`   // 跑在哪个 tmux 会话里
	Via      string `json:"via,omitempty"`    // 原生协议标识（acp / stream / app-server / orca-chat），供会话页决定「在终端里继续」还是「接回终端」
	path     string // claude / codex：会话文件；grok：会话目录；agy：会话库（<id>.db）
}

type sessDir struct {
	dir      string
	worktree string
}

type metaCache struct {
	mu sync.Mutex
	m  map[string]cachedMeta
}

type cachedMeta struct {
	mtime, size int64
	title, cwd  string
}

func (s *Server) projectsDir() string { return filepath.Join(s.claudeDir(), "projects") }

type projRef struct {
	name, path string
	discovered bool
}

// projectList：配置里列的 + 从会话记录里发现的、位于 Root 下的项目，去掉页面上删了的（projects_manage.go）。
// 只要名字和路径，不做统计 —— 每个接口都要拿它校验项目名，得便宜
func (s *Server) projectList() []projRef {
	st, synced := s.settings.get(), syncedProjects(s.cfg.Root)
	removed := removedProjects(st, synced)
	seen := map[string]bool{}
	var out []projRef
	add := func(name string, discovered bool) {
		if !seen[name] && !removed[name] && !(discovered && internalDir(name)) {
			seen[name] = true
			out = append(out, projRef{name: name, path: filepath.Join(s.cfg.Root, name), discovered: discovered})
		}
	}
	for _, name := range s.cfg.Projects {
		add(name, false)
	}
	for _, name := range st.ExtraProjects { // 页面上新建的、克隆来的（projects_manage.go、projects_git.go）
		add(name, false)
	}
	for _, name := range synced {
		add(name, false)
	}
	for _, name := range s.discover() {
		add(name, true)
	}
	// codex / grok / omp / opencode：在已知项目子目录里开的会话就归那个项目，不另立门户；浅的先收，深的就落进它里面了
	set := map[string]bool{}
	for _, f := range s.codexAll() {
		set[f.cwd] = true
	}
	for _, g := range s.grokAll() {
		set[g.cwd] = true
	}
	for _, o := range s.ompAll() {
		if o.cwd != "" {
			set[o.cwd] = true
		}
	}
	for _, oc := range s.opencodeAll() {
		if oc.cwd != "" {
			set[oc.cwd] = true
		}
	}
	for _, ds := range s.dshAll() {
		if ds.cwd != "" {
			set[ds.cwd] = true
		}
	}
	// worktree / 克隆里开的换成主仓库，再按深浅排
	known := refPaths(out)
	cwds := make([]string, 0, len(set))
	for c := range set {
		if ownedBy(c, known) == "" {
			if main, _ := s.gitMain(c); main != "" {
				c = main
			}
		}
		cwds = append(cwds, c)
	}
	sort.Slice(cwds, func(i, j int) bool {
		return len(cwds[i]) < len(cwds[j]) || len(cwds[i]) == len(cwds[j]) && cwds[i] < cwds[j]
	})
	cwds = slices.Compact(cwds)
	// 在删掉了的项目的子目录里开的，跟着它一起不列，不然删了一个又冒出它的几个子目录来
	var gone []string
	for name := range removed {
		gone = append(gone, filepath.Join(s.cfg.Root, name))
	}
	for _, cwd := range cwds {
		rel, err := filepath.Rel(s.cfg.Root, cwd)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") || ownedBy(cwd, refPaths(out)) != "" || ownedBy(cwd, gone) != "" || !isDir(cwd) {
			continue
		}
		add(filepath.ToSlash(rel), true) // 项目名一律用 /，接口和页面上都拿它当 key
	}
	return out
}

// syncedProjects：sync.sh / sync.ps1 从别的电脑同步过来的项目，一行一个（相对 Root），由它们经 SSH 追加。
// 每次现读，加了项目不用重启；目录已经不在的不列
func syncedProjects(root string) []string {
	data, err := os.ReadFile(filepath.Join(stateDir(), "synced-projects"))
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(string(data), "\n") {
		l = strings.TrimSpace(l)
		if l != "" && l != "." && filepath.IsLocal(l) && isDir(filepath.Join(root, l)) {
			out = append(out, filepath.ToSlash(filepath.Clean(l)))
		}
	}
	return out
}

func refPaths(refs []projRef) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.path
	}
	return out
}

// ownedBy：cwd 归哪个项目（取最深的那个），都不是返回空串
func ownedBy(cwd string, paths []string) string {
	best := ""
	for _, p := range paths {
		if underPath(p, cwd) && len(p) > len(best) {
			best = p
		}
	}
	return best
}

// projects：项目列表带统计（会话数、最近活动），给首页和侧栏
// 「近 7 天」统计的窗口：会话文件最后一次写入落在这段时间里的算数
const recentWindow = 7 * 24 * time.Hour

func (s *Server) projects() []Project {
	refs := s.projectList()
	out := make([]Project, len(refs))
	byPath := map[string]*Project{}
	st := s.settings.get()
	since := time.Now().Add(-recentWindow).UnixMilli()
	for i, r := range refs {
		p := Project{Name: r.name, Title: st.ProjectTitles[r.name], Path: r.path, Discovered: r.discovered, Agents: map[string]int{}}
		p.Hidden = slices.Contains(st.HiddenProjects, r.name)
		p.Exists = isDir(p.Path)
		for _, d := range s.sessionDirs(p.Path) {
			entries, _ := os.ReadDir(d.dir)
			for _, e := range entries {
				id, ok := strings.CutSuffix(e.Name(), ".jsonl")
				if !ok {
					continue
				}
				if s.archive.has(id) {
					p.Archived++
					continue
				}
				p.Sessions++
				p.Agents[agentClaude]++
				if fi, err := e.Info(); err == nil {
					mtime := fi.ModTime().UnixMilli()
					p.LastActive = max(p.LastActive, mtime)
					if mtime >= since {
						p.Recent++
					}
				}
			}
		}
		out[i] = p
		byPath[p.Path] = &out[i]
	}
	paths := refPaths(refs)
	count := func(agent, id, cwd string, mtime int64) {
		own, _ := s.owner(cwd, paths)
		p := byPath[own]
		switch {
		case p == nil:
		case s.archive.has(id):
			p.Archived++
		default:
			p.Sessions++
			p.Agents[agent]++
			p.LastActive = max(p.LastActive, mtime)
			if mtime >= since {
				p.Recent++
			}
		}
	}
	for _, f := range s.codexAll() {
		count(agentCodex, f.id, f.cwd, f.mtime)
	}
	for _, g := range s.grokAll() {
		count(agentGrok, g.id, g.cwd, g.mtime)
	}
	for _, a := range s.agyAll() {
		count(agentAgy, a.id, a.cwd, a.mtime)
	}
	for _, o := range s.ompAll() {
		count(agentOmp, o.id, o.cwd, o.mtime)
	}
	for _, oc := range s.opencodeAll() {
		count(agentOpencode, oc.id, oc.cwd, oc.mtime)
	}
	for _, ds := range s.dshAll() {
		count(agentDsh, ds.id, ds.cwd, ds.mtime)
	}
	return out
}

// discover：Claude 会话目录对应的项目名（见 claudeDirs）；worktree / 克隆里的换成主仓库
func (s *Server) discover() []string {
	var out []string
	for _, d := range s.claudeDirs() {
		p := cmp.Or(d.main, d.cwd)
		if rel, err := filepath.Rel(s.cfg.Root, p); err == nil && isDir(p) {
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// projectPath 只认列表里有的项目名 —— 接口参数不能变成任意路径
func (s *Server) projectPath(name string) (string, bool) {
	for _, p := range s.projectList() {
		if p.name == name {
			return p.path, true
		}
	}
	return "", false
}

func (s *Server) sessionDirs(projectPath string) []sessDir {
	base := mangle(projectPath)
	entries, _ := os.ReadDir(s.projectsDir())
	var out []sessDir
	for _, e := range entries {
		switch name := e.Name(); {
		case !e.IsDir():
		case name == base:
			out = append(out, sessDir{dir: filepath.Join(s.projectsDir(), name)})
		case strings.HasPrefix(name, base+worktreeInfix):
			out = append(out, sessDir{dir: filepath.Join(s.projectsDir(), name), worktree: strings.TrimPrefix(name, base+worktreeInfix)})
		}
	}
	for _, d := range s.claudeDirs() {
		if d.main == projectPath {
			out = append(out, sessDir{dir: filepath.Join(s.projectsDir(), d.name), worktree: filepath.Base(d.top)})
		}
	}
	return out
}

// listSessions：这个项目下各个 CLI 的会话，最近活动的在前。
// codex 的标题要读文件才知道，这里先空着，由 withTitles 只给真要显示的那几条补上
func (s *Server) listSessions(projectPath string) []SessionInfo {
	out := s.claudeSessions(projectPath)
	paths := refPaths(s.projectList())
	for _, f := range s.codexAll() {
		if p, wt := s.owner(f.cwd, paths); p == projectPath {
			info := s.codexInfo(f)
			info.Worktree = wt
			out = append(out, info)
		}
	}
	for _, g := range s.grokAll() {
		if p, wt := s.owner(g.cwd, paths); p == projectPath {
			info := s.grokInfo(g)
			info.Worktree = wt
			out = append(out, info)
		}
	}
	for _, a := range s.agyAll() {
		if p, wt := s.owner(a.cwd, paths); p == projectPath {
			info := s.agyInfo(a)
			info.Worktree = wt
			out = append(out, info)
		}
	}
	for _, o := range s.ompAll() {
		if p, wt := s.owner(o.cwd, paths); p == projectPath {
			info := s.ompInfo(o)
			info.Worktree = wt
			out = append(out, info)
		}
	}
	for _, oc := range s.opencodeAll() {
		if p, wt := s.owner(oc.cwd, paths); p == projectPath {
			info := s.opencodeInfo(oc)
			info.Worktree = wt
			out = append(out, info)
		}
	}
	for _, ds := range s.dshAll() {
		if p, wt := s.owner(ds.cwd, paths); p == projectPath {
			info := s.dshInfo(ds)
			info.Worktree = wt
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Mtime > out[j].Mtime })
	return out
}

func (s *Server) withTitles(list []SessionInfo) {
	for i := range list {
		if list[i].Title != "" {
			continue
		}
		switch list[i].Agent {
		case agentCodex:
			list[i].Title = s.codexTitle(list[i].path)
		case agentOmp:
			list[i].Title = s.ompTitle(list[i].path)
		}
	}
}

func (s *Server) claudeSessions(projectPath string) []SessionInfo {
	var out []SessionInfo
	for _, d := range s.sessionDirs(projectPath) {
		entries, _ := os.ReadDir(d.dir)
		for _, e := range entries {
			id, ok := strings.CutSuffix(e.Name(), ".jsonl")
			if !ok || !sessionIDRe.MatchString(id) {
				continue
			}
			fi, err := e.Info()
			if err != nil {
				continue
			}
			path := filepath.Join(d.dir, e.Name())
			m := s.meta(path, fi)
			out = append(out, SessionInfo{
				ID: id, Agent: agentClaude, Title: m.title, Cwd: m.cwd, Worktree: d.worktree,
				Mtime: fi.ModTime().UnixMilli(), Size: fi.Size(), Archived: s.archive.has(id), path: path,
			})
		}
	}
	return out
}

// findSession 在项目里找某个 CLI 的某个会话（agent 为空当 claude）。标题：手动改的名称优先
func (s *Server) findSession(projectPath, agent, id string) (info SessionInfo, ok bool) {
	if !sessionIDRe.MatchString(id) {
		return SessionInfo{}, false
	}
	defer func() {
		if ok {
			info.Title = cmp.Or(s.titles.get(id), info.Title)
		}
	}()
	switch normAgent(agent) {
	case agentClaude:
		for _, d := range s.sessionDirs(projectPath) {
			path := filepath.Join(d.dir, id+".jsonl")
			if fi, err := os.Stat(path); err == nil {
				m := s.meta(path, fi)
				return SessionInfo{ID: id, Agent: agentClaude, Title: m.title, Cwd: m.cwd, Worktree: d.worktree,
					Mtime: fi.ModTime().UnixMilli(), Size: fi.Size(), Archived: s.archive.has(id), path: path}, true
			}
		}
	case agentCodex:
		for _, f := range s.codexAll() {
			if f.id != id {
				continue
			}
			if p, wt := s.owner(f.cwd, refPaths(s.projectList())); p == projectPath {
				info := s.codexInfo(f)
				info.Title, info.Worktree = s.codexTitle(f.path), wt
				return info, true
			}
		}
	case agentGrok:
		for _, g := range s.grokAll() {
			if g.id != id {
				continue
			}
			if p, wt := s.owner(g.cwd, refPaths(s.projectList())); p == projectPath {
				info := s.grokInfo(g)
				info.Worktree = wt
				return info, true
			}
		}
	case agentAgy:
		for _, a := range s.agyAll() {
			if a.id != id {
				continue
			}
			if p, wt := s.owner(a.cwd, refPaths(s.projectList())); p == projectPath {
				info := s.agyInfo(a)
				info.Worktree = wt
				return info, true
			}
		}
	case agentOmp:
		for _, o := range s.ompAll() {
			if o.id != id {
				continue
			}
			if p, wt := s.owner(o.cwd, refPaths(s.projectList())); p == projectPath {
				info := s.ompInfo(o)
				info.Title, info.Worktree = s.ompTitle(o.path), wt
				return info, true
			}
		}
	case agentOpencode:
		for _, oc := range s.opencodeAll() {
			if oc.id != id {
				continue
			}
			if p, wt := s.owner(oc.cwd, refPaths(s.projectList())); p == projectPath {
				info := s.opencodeInfo(oc)
				info.Worktree = wt
				return info, true
			}
		}
	case agentDsh:
		for _, ds := range s.dshAll() {
			if ds.id != id {
				continue
			}
			if p, wt := s.owner(ds.cwd, refPaths(s.projectList())); p == projectPath {
				info := s.dshInfo(ds)
				info.Worktree = wt
				return info, true
			}
		}
	}
	return SessionInfo{}, false
}

// sessionEntries：会话记录转成页面用的 Entry，太长的只留最后 limit 条
func sessionEntries(info SessionInfo, limit int) ([]Entry, bool, error) {
	switch info.Agent {
	case agentCodex:
		return readCodexEntries(info.path, limit)
	case agentGrok:
		return readGrokEntries(info.path, limit)
	case agentAgy:
		return readAgyEntries(info.path, limit)
	case agentOmp:
		return readOmpEntries(info.path, limit)
	case agentOpencode:
		return readOpencodeEntries(info, limit)
	case agentDsh:
		return readDshEntries(info.path, limit)
	}
	return readEntries(info.path, limit)
}

// meta 取会话的标题和 cwd，按 (mtime, size) 缓存。
// 标题优先级：/rename 的 custom-title > Claude 自动起的 ai-title > summary > 第一句提问。
// 前两种追加在文件末尾，所以读头（提问、cwd）和读尾（标题）各一小段就够，不整文件解析。
func (s *Server) meta(path string, fi os.FileInfo) cachedMeta {
	s.metas.mu.Lock()
	if c, ok := s.metas.m[path]; ok && c.mtime == fi.ModTime().UnixNano() && c.size == fi.Size() {
		s.metas.mu.Unlock()
		return c
	}
	s.metas.mu.Unlock()

	c := cachedMeta{mtime: fi.ModTime().UnixNano(), size: fi.Size()}
	f, err := os.Open(path)
	if err != nil {
		return c
	}
	defer f.Close()

	prompt := ""
	read := 0
	_ = eachLine(f, 1<<20, func(line []byte) bool {
		read += len(line)
		var r record
		if json.Unmarshal(line, &r) == nil {
			if c.cwd == "" && r.Cwd != "" {
				c.cwd = nativePath(r.Cwd)
			}
			if prompt == "" {
				prompt = promptTitle(&r)
			}
		}
		return (c.cwd == "" || prompt == "") && read < 4<<20
	})

	const tail = 256 << 10
	var custom, ai, summary string
	off := max(fi.Size()-tail, 0)
	if _, err := f.Seek(off, io.SeekStart); err == nil {
		data, _ := io.ReadAll(io.LimitReader(f, tail))
		lines := bytes.Split(data, []byte("\n"))
		if off > 0 && len(lines) > 0 {
			lines = lines[1:] // 第一行多半从中间切开
		}
		for _, line := range lines {
			// customTitle / aiTitle / summary 之外的行不值得反序列化
			if !bytes.Contains(line, []byte(`Title"`)) && !bytes.Contains(line, []byte(`"summary"`)) {
				continue
			}
			var r record
			if json.Unmarshal(line, &r) != nil {
				continue
			}
			switch r.Type {
			case "custom-title":
				custom = r.CustomTitle
			case "ai-title":
				ai = r.AITitle
			case "summary":
				summary = r.Summary
			}
		}
	}
	for _, t := range []string{custom, ai, summary, prompt} {
		if strings.TrimSpace(t) != "" {
			c.title = oneLine(t, 80)
			break
		}
	}

	s.metas.mu.Lock()
	s.metas.m[path] = c
	s.metas.mu.Unlock()
	return c
}

// readEntries 整个会话转成 Entry 列表；太长的只留最后 limit 条
func readEntries(path string, limit int) ([]Entry, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	var out []Entry
	fk := newForks() // 回退过的：只留现在这条分支（见 rewind.go）
	err = eachLine(f, 32<<20, func(line []byte) bool {
		var r record
		if json.Unmarshal(line, &r) == nil {
			if k := fk.at(&r); k >= 0 {
				out = out[:min(k, len(out))]
				fk.cut(k)
			}
			if e := entryFromRecord(&r); e != nil {
				out = append(out, *e)
				fk.note(&r, len(out)-1)
			}
		}
		return true
	})
	truncated := false
	if limit > 0 && len(out) > limit {
		out, truncated = out[len(out)-limit:], true
	}
	return out, truncated, err
}

// ---- HTTP ----

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.projects())
}

// handleProjectHide：POST /api/project/hide {project, hidden}。隐藏只是 rcweb 自己记的标记
// （settings.json 的 hiddenProjects，所有浏览器共用）：侧栏、首页、选项目的下拉里不再列它，
// 目录和会话都不动，按名字照样打得开，随时能改回来
func (s *Server) handleProjectHide(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project string `json:"project"`
		Hidden  bool   `json:"hidden"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	// 取消隐藏不查项目还在不在：目录没了、会话删光了的也得能从名单里拿掉
	if _, ok := s.projectPath(body.Project); body.Hidden && !ok {
		writeErr(w, http.StatusNotFound, "没有这个项目")
		return
	}
	err := s.settings.update(func(v *Settings) {
		var next []string
		for _, name := range v.HiddenProjects {
			if name != body.Project {
				next = append(next, name)
			}
		}
		if body.Hidden {
			next = append(next, body.Project)
		}
		v.HiddenProjects = next
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	path, ok := s.projectPath(r.URL.Query().Get("project"))
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个项目")
		return
	}
	// filter=active（默认）/ archived / all
	all := s.listSessions(path)
	list := make([]SessionInfo, 0, len(all)) // 从来没有会话的项目也回 []，不回 null
	for _, x := range all {
		switch r.URL.Query().Get("filter") {
		case "all":
		case "archived":
			if !x.Archived {
				continue
			}
		default:
			if x.Archived {
				continue
			}
		}
		list = append(list, x)
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n < len(list) {
		list = list[:n]
	}
	s.withTitles(list)
	running := s.status.bySession()
	for i := range list {
		if run, ok := running[list[i].ID]; ok {
			list[i].Status, list[i].Tmux = run.Status, run.Tmux
			// 正在跑的：和对话页、侧栏写同一个名称（claude 刚起的名可能还没写进会话文件）
			if a, ok := s.status.get(run.Tmux); ok && a.SessionID == list[i].ID {
				list[i].Title = cmp.Or(s.title(a), list[i].Title)
			}
		}
		list[i].Title = cmp.Or(s.titles.get(list[i].ID), list[i].Title)
	}
	writeJSON(w, list)
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path, ok := s.projectPath(q.Get("project"))
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个项目")
		return
	}
	info, ok := s.findSession(path, q.Get("agent"), q.Get("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个会话")
		return
	}
	if run, ok := s.status.bySession()[info.ID]; ok {
		info.Status, info.Tmux = run.Status, run.Tmux
		if a, ok := s.status.get(run.Tmux); ok {
			info.Via = s.chatVia(run.Tmux, a)
		}
	}
	s.writeSession(w, r, info) // 带 ETag 和服务端缓存，见 session_cache.go
}
