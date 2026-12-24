package main

import (
	"bufio"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// git worktree、本机克隆（审阅、快照用的那种）不单列成项目：里面开的会话归到主仓库那个项目，
// 会话上标 worktree 的名字 —— 和 Claude 自建的 worktree（--claude-worktrees-）一个待遇。
// 列在配置里的（RCWEB_PROJECTS）照旧是单独的项目。

// gitMain：dir 在某个 git worktree 或本机克隆里时，返回主仓库和这个 worktree / 克隆的根目录，不是就都返回空串。
// 从 dir 往上找第一个 .git，只在 root 下面找，主仓库也得在 root 下面（见 inRoot）：
//   - worktree 的 .git 是文件：gitdir: <主仓库>/.git/worktrees/<名字>
//   - 克隆的 .git 是目录，origin 是本机上的一个目录
func gitMain(root, dir string) (main, top string) {
	for d := dir; strictlyUnder(root, d); d = filepath.Dir(d) {
		g := filepath.Join(d, ".git")
		fi, err := os.Stat(g)
		if err != nil {
			continue
		}
		if fi.IsDir() {
			main = cloneOrigin(g)
		} else {
			main = worktreeOrigin(d, g)
		}
		main, ok := inRoot(root, main)
		if !ok || main == d || !isDir(main) {
			return "", ""
		}
		return main, d
	}
	return "", ""
}

// inRoot：p 在 root 下面时返回它在 root 下的写法。另一台机器上建、同步过来的 worktree 记的是那台的路径，
// 靠软链指到 root 下的也算（见 docs/04-claude-state.md 的「worktree 里的会话」）
func inRoot(root, p string) (string, bool) {
	if p == "" || strictlyUnder(root, p) {
		return p, p != ""
	}
	rp, err1 := filepath.EvalSymlinks(p)
	rr, err2 := filepath.EvalSymlinks(root)
	if err1 != nil || err2 != nil || !strictlyUnder(rr, rp) {
		return "", false
	}
	rel, _ := filepath.Rel(rr, rp)
	return filepath.Join(root, rel), true
}

// strictlyUnder：p 在 root 下面，root 自己不算。/ 不在谁下面（往上找到头就停）
func strictlyUnder(root, p string) bool {
	return filepath.Dir(p) != p && hasDirPrefix(root, p)
}

// worktreeOrigin：worktree 的 .git 文件指向 <主仓库>/.git/worktrees/<名字>（新版 git 可以写相对路径）。
// 子模块的 .git 文件指向 .git/modules/…，那是另一个仓库，不算
func worktreeOrigin(dir, gitFile string) string {
	b, err := os.ReadFile(gitFile)
	if err != nil {
		return ""
	}
	gd, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
	if !ok {
		return ""
	}
	gd = nativePath(strings.TrimSpace(gd))
	if !filepath.IsAbs(gd) {
		gd = filepath.Join(dir, gd)
	}
	gd = filepath.Clean(gd)
	if filepath.Base(filepath.Dir(gd)) != "worktrees" {
		return ""
	}
	// 裸仓库的 worktree：公共目录不叫 .git，没有能归过去的工作目录
	if common := filepath.Dir(filepath.Dir(gd)); filepath.Base(common) == ".git" {
		return filepath.Dir(common)
	}
	return ""
}

// cloneOrigin：.git/config 里 [remote "origin"] 的 url 是本机路径（/… 或 file:///…）的，返回那个目录
func cloneOrigin(gitDir string) string {
	f, err := os.Open(filepath.Join(gitDir, "config"))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	origin := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			origin = line == `[remote "origin"]`
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !origin || !ok || strings.TrimSpace(k) != "url" {
			continue
		}
		u := strings.TrimPrefix(strings.Trim(strings.TrimSpace(v), `"`), "file://")
		u = nativePath(u)
		if !filepath.IsAbs(u) {
			return ""
		}
		u = filepath.Clean(u)
		if filepath.Base(u) == ".git" {
			u = filepath.Dir(u)
		}
		return u
	}
	return ""
}

// gitMainCache：gitMain 的结果，一次页面刷新里的多个接口共用（按 scanTTL 整个清掉）
type gitMainCache struct {
	mu sync.Mutex
	m  map[string][2]string
	at time.Time
}

func (s *Server) gitMain(dir string) (main, top string) {
	c := &s.gitMains
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) >= scanTTL {
		c.m, c.at = map[string][2]string{}, time.Now()
	}
	r, ok := c.m[dir]
	if !ok {
		r[0], r[1] = gitMain(s.cfg.Root, dir)
		c.m[dir] = r
	}
	return r[0], r[1]
}

// owner：cwd 归哪个项目（见 ownedBy）。不在任何项目里、但在某个项目的 worktree / 克隆里的，
// 归主仓库所在的项目，worktree 是它的目录名
func (s *Server) owner(cwd string, paths []string) (project, worktree string) {
	if p := ownedBy(cwd, paths); p != "" {
		return p, ""
	}
	if main, top := s.gitMain(cwd); main != "" {
		if p := ownedBy(main, paths); p != "" {
			return p, filepath.Base(top)
		}
	}
	return "", ""
}

// ---- Claude 的会话目录 ----

type claudeDirIndex struct {
	mu   sync.Mutex
	dirs []claudeDir
	at   time.Time
}

type claudeDir struct {
	name, cwd string // 目录名、会话里记的 cwd（编码后正好是目录名的那份）
	main, top string // cwd 在 worktree / 克隆里：主仓库和它自己的根目录（见 gitMain）
}

// claudeDirs：<ClaudeDir>/projects 里属于 Root 下某个目录的那些（Claude 自建 worktree 的另算，见 sessionDirs）。
// 目录名本身反推不回去（_ 和 / 都被编成了 -），得读最新会话里记录的 cwd。按 scanTTL 缓存
func (s *Server) claudeDirs() []claudeDir {
	ix := &s.claude
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if time.Since(ix.at) < scanTTL {
		return ix.dirs
	}
	prefix := mangle(s.cfg.Root) + "-"
	configured := make([]string, len(s.cfg.Projects))
	for i, name := range s.cfg.Projects {
		configured[i] = filepath.Join(s.cfg.Root, name)
	}
	var out []claudeDir
	entries, _ := os.ReadDir(s.projectsDir())
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !strings.HasPrefix(name, prefix) || strings.Contains(name, worktreeInfix) {
			continue
		}
		dir := filepath.Join(s.projectsDir(), name)
		var files []os.FileInfo
		entries, _ := os.ReadDir(dir)
		for _, f := range entries {
			if fi, err := f.Info(); err == nil && strings.HasSuffix(f.Name(), ".jsonl") {
				files = append(files, fi)
			}
		}
		sort.Slice(files, func(i, j int) bool { return files[i].ModTime().After(files[j].ModTime()) })
		// rcsync 会把另一台机器的会话同步进来，它们记的 cwd 是那台机器的路径；
		// 往前多看几份，找一份 cwd 编码后正好是这个目录名的
		for _, fi := range files[:min(len(files), 8)] {
			cwd := s.meta(filepath.Join(dir, fi.Name()), fi).cwd
			if !hasDirPrefix(s.cfg.Root, cwd) || !strings.EqualFold(mangle(cwd), name) && onWindows || mangle(cwd) != name && !onWindows {
				continue
			}
			d := claudeDir{name: name, cwd: cwd}
			if ownedBy(cwd, configured) == "" {
				d.main, d.top = s.gitMain(cwd)
			}
			out = append(out, d)
			break
		}
	}
	ix.dirs, ix.at = slices.Clip(out), time.Now()
	return ix.dirs
}
