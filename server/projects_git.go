package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 代码走 git：每台机器上各有自己的一份 clone，靠 push / pull 交换（不靠同步盘）。这里给页面三样东西：
//   - 在这台机器上从 git 地址克隆一个项目（POST /api/projects/clone，后台跑，页面轮询进度），克隆好的记进这台的
//     settings.json（extraProjects），和 RCWEB_PROJECTS 里配的一样出现在项目列表里
//   - 项目的 git 状态：分支、跟的远端、领先 / 落后几个提交、有几个没提交的改动（GET /api/project/git，可以先 fetch）
//   - 拉取：git pull --ff-only（POST /api/project/pull），只快进，有分叉就报出来让人自己处理
//
// 要网的命令不许问东问西（GIT_TERMINAL_PROMPT=0、ssh BatchMode）：凭据用这台机器上 git 本来就配好的那套

const (
	cloneTimeout = 30 * time.Minute
	cloneLogMax  = 40
)

var (
	// 项目名：相对 Root 的路径，一段一段的，不许 .. 和以 . 开头
	projectNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*(/[A-Za-z0-9_][A-Za-z0-9._-]*)*$`)
	// git 地址：https / ssh / git 协议，或者 scp 那种 user@host:path。本机路径、file://、以 - 开头的一律不收
	gitURLRe = regexp.MustCompile(`^((https?|ssh|git)://[^\s]+|[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[^\s]+)$`)
)

// CloneInfo：一次克隆的进度，页面轮询拿它
type CloneInfo struct {
	ID      string   `json:"id"`
	URL     string   `json:"url"`
	Project string   `json:"project"`
	State   string   `json:"state"` // running / done / failed
	Log     []string `json:"log"`   // git 报的进度，最后几十行
	Error   string   `json:"error,omitempty"`
	Existed bool     `json:"existed,omitempty"` // 目录本来就有（是同一个仓库），直接加进了列表
	Started int64    `json:"started"`
	Ended   int64    `json:"ended,omitempty"`
}

type cloneJob struct {
	mu sync.Mutex
	CloneInfo
}

func (j *cloneJob) snapshot() CloneInfo {
	j.mu.Lock()
	defer j.mu.Unlock()
	c := j.CloneInfo
	c.Log = slices.Clone(c.Log)
	return c
}

func (j *cloneJob) logLine(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	// 进度行（Receiving objects:  45% …）同一阶段只留最新的一行
	if n := len(j.Log); n > 0 {
		if a, _, ok := strings.Cut(j.Log[n-1], ":"); ok && strings.HasPrefix(line, a+":") && strings.Contains(line, "%") {
			j.Log[n-1] = line
			return
		}
	}
	j.Log = append(j.Log, line)
	if len(j.Log) > cloneLogMax {
		j.Log = j.Log[len(j.Log)-cloneLogMax:]
	}
}

type cloneJobs struct {
	mu sync.Mutex
	m  map[string]*cloneJob
}

func (c *cloneJobs) add(j *cloneJob) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]*cloneJob{}
	}
	for id, old := range c.m { // 做完一小时以上的不留
		if s := old.snapshot(); s.Ended > 0 && time.Since(time.UnixMilli(s.Ended)) > time.Hour {
			delete(c.m, id)
		}
	}
	c.m[j.ID] = j
}

func (c *cloneJobs) get(id string) *cloneJob {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[id]
}

// repoName：从 git 地址猜项目名（最后一段，去掉 .git）
func repoName(raw string) string {
	p := raw
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" {
		p = u.Path
	} else if _, after, ok := strings.Cut(raw, ":"); ok {
		p = after
	}
	return strings.TrimSuffix(path.Base(strings.TrimRight(p, "/")), ".git")
}

// redactURL：地址里带的用户名密码（https://user:token@…）不往页面上送
func redactURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		u.User = nil
		return u.String()
	}
	return raw
}

// gitNet：要网、要写的 git 命令（clone / fetch / pull）。不许弹提示等人输入
func gitNet(ctx context.Context, dir string, args ...string) *exec.Cmd {
	base := []string{"-c", "core.quotepath=off"}
	if dir != "" {
		base = append([]string{"-C", dir}, base...)
	}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.Env = childEnv("GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=ssh -o BatchMode=yes -o ConnectTimeout=20", "LC_ALL=C")
	return cmd
}

// addExtraProject：新建、克隆好的项目记进这台机器的设置。以前删过、隐藏过同名的，这下都不算了
func (s *Server) addExtraProject(name string) error {
	return s.settings.update(func(v *Settings) {
		v.RemovedProjects = without(v.RemovedProjects, name)
		v.HiddenProjects = without(v.HiddenProjects, name)
		if !slices.Contains(s.cfg.Projects, name) && !slices.Contains(v.ExtraProjects, name) {
			v.ExtraProjects = append(v.ExtraProjects, name)
		}
	})
}

// POST /api/projects/clone {"url": "…", "name": "可选，相对项目根目录"}
func (s *Server) handleProjectClone(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL  string `json:"url"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	raw := strings.TrimSpace(body.URL)
	if !gitURLRe.MatchString(raw) || strings.HasPrefix(raw, "-") {
		writeErr(w, http.StatusBadRequest, "git 地址要像 https://github.com/you/repo.git 或 git@github.com:you/repo.git")
		return
	}
	name, err := cleanProjectName(cmp.Or(strings.Trim(strings.TrimSpace(body.Name), "/"), repoName(raw)))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	dir := filepath.Join(s.cfg.Root, filepath.FromSlash(name))
	j := &cloneJob{CloneInfo: CloneInfo{ID: randHex(8), URL: redactURL(raw), Project: name, State: "running", Started: time.Now().UnixMilli()}}

	if fi, err := os.Stat(dir); err == nil {
		// 目录已经有了：是同一个仓库的话直接加进列表，别的不碰
		if !fi.IsDir() {
			writeErr(w, http.StatusConflict, dir+" 已经有了，而且不是目录")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		remote, gerr := git(ctx, dir, "remote", "get-url", "origin")
		cancel()
		if gerr != nil {
			writeErr(w, http.StatusConflict, dir+" 已经有了，但不是 git 仓库（或者没有 origin），换个名字")
			return
		}
		if repoName(strings.TrimSpace(remote)) != repoName(raw) {
			writeErr(w, http.StatusConflict, dir+" 已经有了，是另一个仓库（"+redactURL(strings.TrimSpace(remote))+"），换个名字")
			return
		}
		if err := s.addExtraProject(name); err != nil {
			writeErr(w, http.StatusInternalServerError, "存不下: "+err.Error())
			return
		}
		j.State, j.Existed, j.Ended = "done", true, time.Now().UnixMilli()
		j.Log = []string{dir + " 已经是这个仓库，直接加进了项目列表"}
		s.clones.add(j)
		writeJSON(w, j.snapshot())
		return
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "建不了目录: "+err.Error())
		return
	}
	s.clones.add(j)
	go s.runClone(j, raw, dir)
	writeJSON(w, j.snapshot())
}

func (s *Server) runClone(j *cloneJob, raw, dir string) {
	ctx, cancel := context.WithTimeout(context.Background(), cloneTimeout)
	defer cancel()
	cmd := gitNet(ctx, "", "clone", "--progress", "--", raw, dir)
	stderr, err := cmd.StderrPipe()
	finish := func(state, msg string) {
		j.mu.Lock()
		j.State, j.Error, j.Ended = state, msg, time.Now().UnixMilli()
		j.mu.Unlock()
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		finish("failed", err.Error())
		return
	}
	sc := bufio.NewScanner(stderr)
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	// git 的进度用 \r 刷同一行
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		for i, b := range data {
			if b == '\n' || b == '\r' {
				return i + 1, data[:i], nil
			}
		}
		if atEOF && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	for sc.Scan() {
		j.logLine(strings.ReplaceAll(sc.Text(), raw, j.URL)) // 地址里的密码不进日志
	}
	if err := cmd.Wait(); err != nil {
		msg := "git clone 失败"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			msg = "克隆超过 30 分钟，停了"
		} else if snap := j.snapshot(); len(snap.Log) > 0 {
			msg = snap.Log[len(snap.Log)-1]
		}
		finish("failed", msg)
		return
	}
	if err := s.addExtraProject(j.Project); err != nil {
		finish("failed", "克隆好了，但记不进项目列表: "+err.Error())
		return
	}
	finish("done", "")
}

// GET /api/projects/clone/{id}：克隆进行到哪了
func (s *Server) handleProjectCloneStatus(w http.ResponseWriter, r *http.Request) {
	j := s.clones.get(r.PathValue("id"))
	if j == nil {
		writeErr(w, http.StatusNotFound, "没有这个克隆任务（rcweb 重启过？）")
		return
	}
	writeJSON(w, j.snapshot())
}

// GitStatus：项目页头上那一行
type GitStatus struct {
	Repo       bool   `json:"repo"`
	Branch     string `json:"branch,omitempty"`
	Upstream   string `json:"upstream,omitempty"` // 跟的远端分支；空 = 没设
	Ahead      int    `json:"ahead"`
	Behind     int    `json:"behind"`
	Dirty      int    `json:"dirty"` // 没提交的改动（含没跟踪的新文件）
	Remote     string `json:"remote,omitempty"`
	Head       string `json:"head,omitempty"` // 最新提交：短哈希
	Subject    string `json:"subject,omitempty"`
	HeadTime   int64  `json:"headTime,omitempty"` // 毫秒
	FetchError string `json:"fetchError,omitempty"`
	Fetched    int64  `json:"fetched,omitempty"` // 这次 fetch 过（毫秒）
}

func gitStatusOf(ctx context.Context, dir string) GitStatus {
	var st GitStatus
	out, err := git(ctx, dir, "status", "--porcelain=v2", "--branch", "--untracked-files=normal")
	if err != nil {
		return st
	}
	st.Repo = true
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "# branch.head "):
			st.Branch = strings.TrimPrefix(line, "# branch.head ")
		case strings.HasPrefix(line, "# branch.upstream "):
			st.Upstream = strings.TrimPrefix(line, "# branch.upstream ")
		case strings.HasPrefix(line, "# branch.ab "):
			for _, f := range strings.Fields(strings.TrimPrefix(line, "# branch.ab ")) {
				n, _ := strconv.Atoi(f[1:])
				if f[0] == '+' {
					st.Ahead = n
				} else {
					st.Behind = n
				}
			}
		case line != "" && !strings.HasPrefix(line, "#"):
			st.Dirty++
		}
	}
	if st.Branch == "(detached)" {
		st.Branch = ""
	}
	if remote, err := git(ctx, dir, "remote", "get-url", "origin"); err == nil {
		st.Remote = redactURL(strings.TrimSpace(remote))
	}
	if head, err := git(ctx, dir, "log", "-1", "--format=%h%x00%s%x00%ct"); err == nil {
		if p := strings.SplitN(strings.TrimSpace(head), "\x00", 3); len(p) == 3 {
			st.Head, st.Subject = p[0], oneLine(p[1], 200)
			if t, err := strconv.ParseInt(p[2], 10, 64); err == nil {
				st.HeadTime = t * 1000
			}
		}
	}
	return st
}

// GET /api/project/git?project=<名字>[&fetch=1]
func (s *Server) handleProjectGit(w http.ResponseWriter, r *http.Request) {
	dir, ok := s.projectPath(r.URL.Query().Get("project"))
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个项目")
		return
	}
	var fetchErr string
	var fetched int64
	if r.URL.Query().Get("fetch") == "1" {
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		if out, err := gitNet(ctx, dir, "fetch", "--quiet", "--no-tags", "--prune").CombinedOutput(); err != nil {
			fetchErr = oneLine(strings.TrimSpace(string(out)), 300)
			if fetchErr == "" {
				fetchErr = err.Error()
			}
		} else {
			fetched = time.Now().UnixMilli()
		}
		cancel()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st := gitStatusOf(ctx, dir)
	st.FetchError, st.Fetched = fetchErr, fetched
	writeJSON(w, st)
}

// POST /api/project/pull {"project": "…"}：git pull --ff-only
func (s *Server) handleProjectPull(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project string `json:"project"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	dir, ok := s.projectPath(body.Project)
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个项目")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	out, err := gitNet(ctx, dir, "pull", "--ff-only", "--no-rebase").CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if err != nil {
		switch {
		case strings.Contains(msg, "Not possible to fast-forward") || strings.Contains(msg, "diverge"):
			msg = "本地和远端分叉了，不能快进：在终端里自己合并或变基。\n" + msg
		case strings.Contains(msg, "would be overwritten"):
			msg = "有没提交的改动会被这次拉取覆盖：先提交，或者 git stash 收起来再拉。\n" + msg
		}
		writeErr(w, http.StatusConflict, oneLine(msg, 1000))
		return
	}
	sctx, scancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer scancel()
	writeJSON(w, map[string]any{"output": msg, "status": gitStatusOf(sctx, dir)})
}
