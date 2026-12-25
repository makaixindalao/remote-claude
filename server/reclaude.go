package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// reclaude：claude 的一层外壳（本地 daemon 代理流量、管账号和组织）。不认识的参数原样转给 claude，
// 所以 `reclaude --print ...` 和 `claude --print ...` 是一回事，stdout 也一样干净（它自己的提示走 stderr）。
//
// 设置页能打开「用 reclaude 代替 claude」：网页对话、网页终端、Remote Control 里起 claude 的地方都换成 reclaude，
// 参数不变。开关存在 $RCWEB_STATE_DIR/settings.json，只影响之后新起的进程。
// 设置页还能看它的状态、切组织（reclaude org）、选网关（reclaude config gateway）。
//
// 小心：reclaude 不认识的子命令会整条当成 claude 的参数 —— `reclaude org use --help` 就成了让 claude
// 回答「org use --help」。所以这里只拼固定的几种形式，参数先校验、不许以 - 开头；stdin 给空，
// 交互式的（不带子命令的 `config gateway` 会等你选编号）读到 EOF 就退出，不会卡住。

// Settings 是设置页里存在 VPS 上的那些（$RCWEB_STATE_DIR/settings.json），所有浏览器共用
type Settings struct {
	UseReclaude   bool                  `json:"useReclaude"`
	RemoteControl *RemoteControl        `json:"remoteControl,omitempty"` // nil = 没设过，用 defaultRC（见 remote_control.go）
	Chat          map[string]*ChatPrefs `json:"chat,omitempty"`          // 新对话的默认模型 / effort / 权限模式（见 prefs.go），键是 CLI，现在只有 claude
	Notify        *NotifyConfig         `json:"notify,omitempty"`        // 通知发给谁、发哪些（见 notify.go）
	// 隐藏了的项目名：页面上的列表不列它，别的都不变（见 projects.go 的 handleProjectHide）
	HiddenProjects []string `json:"hiddenProjects,omitempty"`
	// 闲置多少小时的终端自动关掉（见 tmux_reap.go）。nil = 没设过，用 defaultTermIdleHours；0 = 不自动关
	TermIdleHours *int `json:"termIdleHours,omitempty"`
	// 停着的对话多少天没人用就自动归档（见 chat_archive.go）。nil = 没设过，用 defaultChatArchiveDays；0 = 不自动归档
	ChatArchiveDays *int `json:"chatArchiveDays,omitempty"`
	// 停着的对话多少小时没人用就休眠（见 chat_sleep.go）。nil = 没设过，用 defaultChatSleepHours；0 = 不休眠
	ChatSleepHours *int `json:"chatSleepHours,omitempty"`
	// 权限确认等多少秒没人处理就自动同意（见 tui_dialog.go）。nil = 没设过，用 defaultAutoApproveSecs；0 = 不自动
	AutoApproveSecs *int `json:"autoApproveSecs,omitempty"`
	// 输入框上方那一排快捷命令（见 quick_commands.go）。nil = 没设过，用 defaultQuickCommands；空数组 = 删光了
	QuickCommands *[]QuickCommand `json:"quickCommands,omitempty"`
	// 置顶的对话：侧栏最上面那一组，照这个顺序摆（见 pins.go）
	PinnedChats []PinnedChat `json:"pinnedChats,omitempty"`
	// 在页面上新建的、从 git 地址克隆到这台机器上的项目（相对 Root，见 projects_manage.go、projects_git.go），和 RCWEB_PROJECTS 一样列出来
	ExtraProjects []string `json:"extraProjects,omitempty"`
	// 在页面上删掉了的项目：配置里写着、会话记录里发现的都不再列（见 projects_manage.go）
	RemovedProjects []string `json:"removedProjects,omitempty"`
	// 项目的显示名称：项目名（相对 Root 的目录）→ 页面上显示的名称，没改过的不在里面（见 projects_manage.go 的 handleProjectRename）
	ProjectTitles map[string]string `json:"projectTitles,omitempty"`
	// 机器的排列顺序（只存在主机上，见 machine_order.go）：侧栏、机器菜单、设置 → 机器都照它摆，名单外的排后面按名字
	MachineOrder []string `json:"machineOrder,omitempty"`
	// 自动翻译英文思考过程和模型回复（只存在主机上，所有机器共用，见 translate.go）
	Translate *TranslateConfig `json:"translate,omitempty"`
	// 语音输入：说话转成文字放进输入框（只存在主机上，所有机器共用，见 voice.go）
	Voice *VoiceConfig `json:"voice,omitempty"`
	// 多角色工作流默认角色预设（全局与按项目覆写，见 workflow_store.go）
	Workflow                 *WorkflowPresetConfig            `json:"workflow,omitempty"`
	WorkflowProjects         map[string]*WorkflowPresetConfig `json:"workflowProjects,omitempty"`
	// AGY 无头只读模式（plan）下用户永久放行的额外命令前缀（全局生效，见 workflow_runner.go / workflow_store.go）
	WorkflowAgyAllowCommands []string `json:"workflowAgyAllowCommands,omitempty"`
	// 在设置页手动关闭的 CLI（仅隐藏新对话 / 工作流 / 默认设置入口，不影响已有会话与运行中对话；claude 不可关闭）
	DisabledAgents []string `json:"disabledAgents,omitempty"`
}

type settingsStore struct {
	mu   sync.Mutex
	path string
	v    Settings
}

func newSettingsStore(dir string) *settingsStore {
	st := &settingsStore{path: filepath.Join(dir, "settings.json")}
	if data, err := os.ReadFile(st.path); err == nil {
		_ = json.Unmarshal(data, &st.v)
	}
	return st
}

func cloneWorkflowSettings(s Settings) Settings {
	if s.Workflow != nil {
		cp := s.Workflow.clone()
		s.Workflow = &cp
	}
	if s.WorkflowProjects != nil {
		m := make(map[string]*WorkflowPresetConfig, len(s.WorkflowProjects))
		for k, v := range s.WorkflowProjects {
			if v != nil {
				cp := v.clone()
				m[k] = &cp
			}
		}
		s.WorkflowProjects = m
	}
	if s.WorkflowAgyAllowCommands != nil {
		s.WorkflowAgyAllowCommands = append([]string(nil), s.WorkflowAgyAllowCommands...)
	}
	if s.DisabledAgents != nil {
		s.DisabledAgents = append([]string(nil), s.DisabledAgents...)
	}
	return s
}

func (st *settingsStore) get() Settings {
	if st == nil {
		return Settings{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return cloneWorkflowSettings(st.v)
}

func (st *settingsStore) update(fn func(*Settings)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	next := cloneWorkflowSettings(st.v)
	fn(&next)
	if err := os.MkdirAll(filepath.Dir(st.path), 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(next, "", "  ")
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, st.path); err != nil {
		return err
	}
	st.v = next
	return nil
}

// claudeBin：起 claude 时实际执行的程序
func (s *Server) claudeBin() string {
	if s.settings.get().UseReclaude {
		if p, ok := s.reclaudePath(); ok {
			return p
		}
		return s.cfg.ReclaudeBin // 开着但找不到：照样用它，启动失败的报错比悄悄换回 claude 好懂
	}
	return s.cfg.ClaudeBin
}

// reclaudePath：先按 RCWEB_RECLAUDE_BIN / PATH 找，再找 reclaude setup 默认装的 ~/.local/bin
func (s *Server) reclaudePath() (string, bool) {
	if p, err := exec.LookPath(s.cfg.ReclaudeBin); err == nil {
		return p, true
	}
	if s.cfg.ReclaudeBin == "reclaude" {
		home, _ := os.UserHomeDir()
		if p, err := exec.LookPath(filepath.Join(home, ".local", "bin", "reclaude")); err == nil {
			return p, true
		}
	}
	return "", false
}

// config 子命令会先「Syncing config…」（顺带修 ~/.claude 里的登录凭据），慢的时候要四五十秒，其余几条一两秒。所以：
//   - 超时给足；到点先发 SIGTERM 再等一会儿，别让它写凭据写到一半
//   - 不跟着请求走：页面关了、刷新了，已经开始的照样跑完
//   - config 和会改状态的命令一次只跑一条，免得两次同步撞在一起
const (
	reclaudeTimeout     = 90 * time.Second
	reclaudeSlowTimeout = 3 * time.Minute // gateway test / set 要挨个连网关，前面还可能先同步一遍
)

// runReclaude 跑一条 reclaude 管理命令，返回 stdout 和去掉进度提示的 stderr。
// 各命令往哪边打不一致：status、org 的结果在 stdout，gateway test 的结果却在 stderr。失败时错误信息优先取 stderr
func (s *Server) runReclaude(timeout time.Duration, args ...string) (stdout, stderr string, err error) {
	bin, ok := s.reclaudePath()
	if !ok {
		return "", "", errors.New("这台机器上找不到 reclaude")
	}
	if args[0] == "config" || (args[0] == "org" && len(args) > 1) {
		s.reclaudeMu.Lock()
		defer s.reclaudeMu.Unlock()
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = s.cfg.Root
	cmd.Env = childEnv()
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
	err = cmd.Run()
	stdout = strings.TrimSpace(outBuf.String())
	stderr = strings.TrimSpace(reclaudeNoise.ReplaceAllString(errBuf.String(), ""))
	switch {
	case err == nil:
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		err = fmt.Errorf("reclaude %s 超过 %s 没返回", strings.Join(args, " "), timeout)
	case stderr != "":
		err = errors.New(reclaudeHint(stderr))
	case stdout != "":
		err = errors.New(reclaudeHint(stdout))
	}
	return stdout, stderr, err
}

// 每次都可能打的提示，不算错误信息：进度；还有 claude 没退出时，每条命令都先说一句「多账号目录迁移推迟了」
var reclaudeNoise = regexp.MustCompile(`(?m)^(Syncing config…\s*|reclaude: Claude Code or the Claude desktop app is still running .*)$\n?`)

// reclaudeHint：几种常见的失败换成知道下一步该做什么的话，别的原样
func reclaudeHint(msg string) string {
	switch {
	case strings.Contains(msg, "is not bound on this machine yet"):
		return "这个组织还没在这台机器上绑定，先点「绑定」"
	case strings.Contains(msg, "multi-account layout migration has not finished"):
		return "reclaude 升级后要整理一次目录，要等这台机器上的 claude 全部退出才会做。先结束这台机器上的所有对话，再试一次"
	}
	return msg
}

type reclaudeOrg struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type,omitempty"`
	Email   string `json:"email,omitempty"`
	Current bool   `json:"current"`
	// 在这台机器上绑定了没有（v1.5 起一台机器可以绑好几个组织，只能切到绑定了的）。nil = 老版本，没有这一列
	Bound *bool `json:"bound,omitempty"`
	// 分给你的账号上次读到的 7 天用量，原样如「7d 27%」「7d -」（v1.8 起才有，不是实时的）
	Usage string `json:"usage,omitempty"`
}

// 列之间 v1.8 以前是 Tab，v1.8 起改成空格对齐（至少两个空格）。名字里可以有单个空格（「System Carpool 2026…」）
var (
	orgLineRe  = regexp.MustCompile(`^([* ]) (\S+)(?:\t| {2,})(.*)$`)
	orgColSep  = regexp.MustCompile(`\t| {2,}`)
	orgUsageRe = regexp.MustCompile(`^\d+d \S`)
)

// parseOrgs 解析 `reclaude org`。v1.5 起多了最后一列 bound / not bound，v1.8 起列间改成空格对齐、
// 倒数第二列多了 7 天用量：
//
//	Available organizations:
//	* 4216	name	personal	me@example.com	bound                         （v1.5–v1.7）
//	* 100     me@example.com    personal  me@example.com       7d 1%    bound   （v1.8）
//	  26265   Team X            team      boss@example.com     7d 27%   not bound
func parseOrgs(out string) []reclaudeOrg {
	orgs := []reclaudeOrg{}
	for _, line := range strings.Split(out, "\n") {
		m := orgLineRe.FindStringSubmatch(strings.TrimRight(line, "\r \t"))
		if m == nil {
			continue
		}
		f := orgColSep.Split(m[3], -1)
		o := reclaudeOrg{ID: m[2], Current: m[1] == "*"}
		if last := f[len(f)-1]; len(f) > 1 && (last == "bound" || last == "not bound") {
			bound := last == "bound"
			o.Bound = &bound
			f = f[:len(f)-1]
		}
		if last := f[len(f)-1]; len(f) > 1 && orgUsageRe.MatchString(last) {
			o.Usage = last
			f = f[:len(f)-1]
		}
		o.Name = f[0]
		if len(f) > 1 {
			o.Type = f[1]
		}
		if len(f) > 2 {
			o.Email = f[2]
		}
		orgs = append(orgs, o)
	}
	return orgs
}

type kv struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// parseKV 解析 `reclaude status` 和 `config gateway current` 那种「key: value」一行一项的输出，保持原顺序
func parseKV(out string) []kv {
	list := []kv{}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(line, ":")
		k = strings.TrimSpace(k)
		if !ok || k == "" || strings.ContainsAny(k, " \t") {
			continue
		}
		list = append(list, kv{Key: k, Value: strings.TrimSpace(v)})
	}
	return list
}

type gatewayResult struct {
	Status string `json:"status"` // OK 之外都算不通
	OK     bool   `json:"ok"`
	URL    string `json:"url"`
	Detail string `json:"detail"` // 通的是耗时，不通的是原因
}

var gatewayLineRe = regexp.MustCompile(`^(\S+)\s+(?:\d+\.\s+)?(https?://\S+)\s*(.*)$`)

// parseGatewayTest 解析 `reclaude config gateway test [url]`。测全部是一行一个网关（已按耗时排好），
// 只测一个地址是另一种写法：
//
//	OK      3. https://la.route.reclaude.ai           765ms
//	ok: https://la.route.reclaude.ai (1.747s)
//	fail: https://x.example.com (Post "https://x.example.com/proxy": EOF)
func parseGatewayTest(out string) []gatewayResult {
	list := []gatewayResult{}
	for _, line := range strings.Split(out, "\n") {
		m := gatewayLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		status := strings.ToUpper(strings.TrimSuffix(m[1], ":"))
		detail := strings.TrimSpace(m[3])
		if len(detail) >= 2 && detail[0] == '(' && detail[len(detail)-1] == ')' {
			detail = detail[1 : len(detail)-1]
		}
		list = append(list, gatewayResult{Status: status, OK: status == "OK", URL: m[2], Detail: detail})
	}
	return list
}

// GET /api/reclaude：只答不用跑 reclaude 就知道的（装没装、开没开）和版本号，页面据此先把开关画出来；
// 状态、网关、组织各自一个接口，页面分开取，慢的那块（多半是网关，要同步配置）不拖住别的
type reclaudeInfo struct {
	Installed bool   `json:"installed"`
	Path      string `json:"path,omitempty"`
	Enabled   bool   `json:"enabled"`
	Version   string `json:"version,omitempty"`
}

func (s *Server) handleReclaude(w http.ResponseWriter, r *http.Request) {
	info := reclaudeInfo{Enabled: s.settings.get().UseReclaude}
	info.Path, info.Installed = s.reclaudePath()
	if info.Installed {
		info.Version, _, _ = s.runReclaude(10*time.Second, "version")
	}
	writeJSON(w, info)
}

// reclaudeRead 跑一条只读的命令，stdout 解析成 key 下的内容
func (s *Server) reclaudeRead(w http.ResponseWriter, key string, parse func(string) any, args ...string) {
	out, _, err := s.runReclaude(reclaudeTimeout, args...)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{key: parse(out)})
}

// GET /api/reclaude/status：status 是页面认的几个键（daemon_running、gateway_url…），raw 是全部输出。
// v1.8 起 `reclaude status` 默认只给本地快照（「记录为运行中（未验证）」），人读的格式也不再是 key: value，
// 所以用 `status --check --json`：现查一遍 daemon、登录、网关，只查不改，一两秒。
// 老版本不认 --json，退回去解析老的 key: value 输出
func (s *Server) handleReclaudeStatus(w http.ResponseWriter, r *http.Request) {
	out, _, err := s.runReclaude(reclaudeTimeout, "status", "--check", "--json")
	// 查出有毛病时可能以非 0 退出，但 JSON 照样打出来了，先认 JSON
	if st, raw, ok := parseStatusJSON(out); ok {
		writeJSON(w, map[string]any{"status": st, "raw": raw})
		return
	} else if err == nil {
		writeErr(w, http.StatusInternalServerError, "reclaude status --json 的输出看不懂："+firstLine(out))
		return
	}
	s.reclaudeRead(w, "status", func(out string) any { return parseKV(out) }, "status")
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// reclaude status --json 里用到的部分（schema_version 1，v1.8.12）。state 的取值：
// daemon / 网关 reachable、unreachable、unverified（没带 --check）；登录 valid、invalid、expired、missing、unverified
type recStatus struct {
	SchemaVersion int `json:"schema_version"`
	Global        struct {
		Version string `json:"version"`
		Daemon  struct {
			Status          struct{ State string } `json:"status"`
			RecordedRunning bool                   `json:"recorded_running"`
			PID             int                    `json:"pid"`
			Version         string                 `json:"version"`
			Port            int                    `json:"port"`
			StartedAtMs     int64                  `json:"started_at_ms"`
		} `json:"daemon"`
	} `json:"global"`
	Claude struct {
		Current *struct {
			OrgID   int64  `json:"org_id"`
			OrgName string `json:"org_name"`
		} `json:"current"`
		Login           struct{ State string } `json:"login"`
		GatewayURL      string                 `json:"gateway_url"`
		Gateway         struct{ State string } `json:"gateway"`
		RecordedGateway struct {
			URL           string `json:"url"`
			Healthy       bool   `json:"healthy"`
			LastCheckAtMs int64  `json:"last_check_at_ms"`
		} `json:"recorded_gateway"`
		CLI struct {
			Path    string `json:"path"`
			Version string `json:"version"`
		} `json:"cli"`
	} `json:"claude"`
}

// parseStatusJSON 把 `reclaude status --check --json` 换成页面认的键（和老版本 key: value 输出同名），
// 外加整份 JSON 摊平成「global.daemon.pid: 1887」这样的一行一项，给「全部输出」
func parseStatusJSON(out string) (st, raw []kv, ok bool) {
	var j recStatus
	if json.Unmarshal([]byte(out), &j) != nil || j.SchemaVersion == 0 {
		return nil, nil, false
	}
	add := func(k, v string) {
		if v != "" {
			st = append(st, kv{k, v})
		}
	}
	bools := map[string]string{"reachable": "true", "unreachable": "false"}
	d := j.Global.Daemon
	running := d.RecordedRunning || d.Status.State == "reachable"
	add("daemon_running", fmt.Sprint(running))
	if running {
		add("daemon_reachable", bools[d.Status.State])
		add("daemon_version", d.Version)
		if d.StartedAtMs > 0 {
			add("daemon_started_at", time.UnixMilli(d.StartedAtMs).Local().Format("2006-01-02 15:04:05"))
		}
	}
	c := j.Claude
	add("login", c.Login.State)
	if c.Current != nil {
		add("org", fmt.Sprintf("%s (#%d)", c.Current.OrgName, c.Current.OrgID))
	}
	// daemon 自动选的那条（auto 模式下和配置里的 url 不是一回事）；daemon 没在跑时那是旧记录，看配置的
	if g := c.RecordedGateway; running && g.URL != "" && g.LastCheckAtMs > 0 {
		add("gateway_url", g.URL)
		add("gateway_healthy", fmt.Sprint(g.Healthy))
	} else {
		add("gateway_url", c.GatewayURL)
		add("gateway_healthy", bools[c.Gateway.State])
	}
	add("claude_path", c.CLI.Path)
	add("claude_version", c.CLI.Version)
	return st, flattenJSON(out), true
}

// flattenJSON 按原顺序把 JSON 摊成「a.b.0.c: 值」一行一项；空对象、空数组不出现
func flattenJSON(src string) []kv {
	list := []kv{}
	dec := json.NewDecoder(strings.NewReader(src))
	dec.UseNumber()
	var walk func(prefix string) error
	walk = func(prefix string) error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		join := func(k string) string {
			if prefix == "" {
				return k
			}
			return prefix + "." + k
		}
		switch t := tok.(type) {
		case json.Delim:
			for i := 0; dec.More(); i++ {
				k := fmt.Sprint(i)
				if t == '{' {
					kt, err := dec.Token()
					if err != nil {
						return err
					}
					k = fmt.Sprint(kt)
				}
				if err := walk(join(k)); err != nil {
					return err
				}
			}
			_, err = dec.Token() // 收尾的 } 或 ]
			return err
		case nil:
			list = append(list, kv{prefix, "null"})
		default:
			list = append(list, kv{prefix, fmt.Sprint(t)})
		}
		return nil
	}
	_ = walk("")
	return list
}

func (s *Server) handleReclaudeGateway(w http.ResponseWriter, r *http.Request) {
	s.reclaudeRead(w, "gateway", func(out string) any { return parseKV(out) }, "config", "gateway", "current")
}

func (s *Server) handleReclaudeOrgs(w http.ResponseWriter, r *http.Request) {
	s.reclaudeRead(w, "orgs", func(out string) any { return parseOrgs(out) }, "org")
}

func (s *Server) handleReclaudeEnabled(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	if _, ok := s.reclaudePath(); body.Enabled && !ok {
		writeErr(w, http.StatusBadRequest, "这台机器上找不到 reclaude，先装上再打开")
		return
	}
	if err := s.settings.update(func(v *Settings) { v.UseReclaude = body.Enabled }); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"enabled": body.Enabled})
}

var orgIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func (s *Server) handleReclaudeOrg(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil || !orgIDRe.MatchString(body.ID) {
		writeErr(w, http.StatusBadRequest, "组织 ID 不合法")
		return
	}
	s.reclaudeAction(w, reclaudeTimeout, "org", "use", body.ID)
	go s.shareReclaudeData() // 一般绑定时就接好了；reclaude 要是把链接换回了真目录，再接一次
}

// 网关地址：只收 http(s)，不带空白（exec 不过 shell，挡的是被 reclaude 当成别的参数）
func validGatewayURL(raw string) bool {
	if raw == "" || len(raw) > 512 || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

func (s *Server) handleReclaudeGatewayTest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	args := []string{"config", "gateway", "test"}
	if body.URL = strings.TrimSpace(body.URL); body.URL != "" {
		if !validGatewayURL(body.URL) {
			writeErr(w, http.StatusBadRequest, "网关地址要是 http(s):// 开头的完整地址")
			return
		}
		args = append(args, body.URL)
	}
	// 结果打在 stderr 上，两边都看
	stdout, stderr, err := s.runReclaude(reclaudeSlowTimeout, args...)
	out := strings.TrimSpace(stdout + "\n" + stderr)
	results := parseGatewayTest(out)
	if err != nil && len(results) == 0 {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"results": results, "output": out})
}

func (s *Server) handleReclaudeGatewaySet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL   string `json:"url"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	body.URL = strings.TrimSpace(body.URL)
	if !validGatewayURL(body.URL) {
		writeErr(w, http.StatusBadRequest, "网关地址要是 http(s):// 开头的完整地址")
		return
	}
	args := []string{"config", "gateway", "set"}
	if body.Force {
		args = append(args, "--force")
	}
	s.reclaudeAction(w, reclaudeSlowTimeout, append(args, body.URL)...)
}

func (s *Server) handleReclaudeGatewayReset(w http.ResponseWriter, r *http.Request) {
	s.reclaudeAction(w, reclaudeTimeout, "config", "gateway", "reset")
}

// reclaudeAction 跑一条会改状态的命令，把它说的话原样带回页面（stdout 没有就用 stderr）
func (s *Server) reclaudeAction(w http.ResponseWriter, timeout time.Duration, args ...string) {
	stdout, stderr, err := s.runReclaude(timeout, args...)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if stdout == "" {
		stdout = stderr
	}
	writeJSON(w, map[string]string{"output": stdout})
}

// 绑定组织（reclaude org bind）：它先打出一个授权链接，然后一直等，直到有人在浏览器里点了授权。
// 所以放到后台跑：POST 等到链接出来就交给页面，页面隔几秒 GET 一次看绑完没有。同一时间只绑一个，
// 再点别的组织就把前一个停掉。不拿 reclaudeMu：等授权可能要好几分钟，别把切组织、网关那些堵住
type orgBind struct {
	ID     string `json:"id"`
	State  string `json:"state"` // waiting / done / failed
	URL    string `json:"url,omitempty"`
	Output string `json:"output,omitempty"` // 绑完它说的话；失败了是原因
	cancel context.CancelFunc
	ready  chan struct{} // 链接出来了，或者已经退出了
}

const reclaudeBindTimeout = 15 * time.Minute

var (
	bindMu    sync.Mutex
	bindCur   *orgBind
	bindURLRe = regexp.MustCompile(`https?://\S+`)
)

func (s *Server) handleReclaudeOrgBind(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil || !orgIDRe.MatchString(body.ID) {
		writeErr(w, http.StatusBadRequest, "组织 ID 不合法")
		return
	}
	bin, ok := s.reclaudePath()
	if !ok {
		writeErr(w, http.StatusBadRequest, "这台机器上找不到 reclaude")
		return
	}
	bindMu.Lock()
	b := bindCur
	if b == nil || b.ID != body.ID || b.State != "waiting" {
		if b != nil && b.State == "waiting" {
			b.cancel()
		}
		b = s.startOrgBind(bin, body.ID)
		bindCur = b
	}
	bindMu.Unlock()

	select {
	case <-b.ready:
	case <-time.After(30 * time.Second):
	case <-r.Context().Done():
		return
	}
	bindMu.Lock()
	defer bindMu.Unlock()
	if b.State == "failed" {
		writeErr(w, http.StatusInternalServerError, b.Output)
		return
	}
	if b.State == "waiting" && b.URL == "" {
		writeErr(w, http.StatusGatewayTimeout, "reclaude 30 秒内没给出授权链接")
		return
	}
	writeJSON(w, b)
}

// GET：现在绑到哪一步了；没在绑也没绑过就是 null
func (s *Server) handleReclaudeOrgBindState(w http.ResponseWriter, r *http.Request) {
	bindMu.Lock()
	defer bindMu.Unlock()
	writeJSON(w, map[string]*orgBind{"bind": bindCur})
}

func (s *Server) startOrgBind(bin, id string) *orgBind {
	ctx, cancel := context.WithTimeout(context.Background(), reclaudeBindTimeout)
	b := &orgBind{ID: id, State: "waiting", cancel: cancel, ready: make(chan struct{})}
	cmd := exec.CommandContext(ctx, bin, "org", "bind", id)
	cmd.Dir = s.cfg.Root
	cmd.Env = childEnv()
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	pr, pw, err := os.Pipe()
	if err == nil {
		cmd.Stdout, cmd.Stderr = pw, pw
		err = cmd.Start()
		pw.Close()
	}
	if err != nil {
		cancel()
		b.State, b.Output = "failed", err.Error()
		close(b.ready)
		return b
	}
	go func() {
		defer cancel()
		var out bytes.Buffer
		buf := make([]byte, 4096)
		readyOnce := sync.OnceFunc(func() { close(b.ready) })
		for {
			n, rerr := pr.Read(buf)
			out.Write(buf[:n])
			if u := bindURLRe.FindString(out.String()); u != "" {
				bindMu.Lock()
				if b.URL == "" {
					b.URL = u
				}
				bindMu.Unlock()
				readyOnce()
			}
			if rerr != nil {
				break
			}
		}
		pr.Close()
		werr := cmd.Wait()
		text := strings.TrimSpace(reclaudeNoise.ReplaceAllString(out.String(), ""))
		if loc := bindURLRe.FindStringIndex(text); loc != nil {
			text = text[loc[1]:] // 授权链接和它前面的引导语，页面早就显示过了
		}
		if werr == nil {
			s.shareReclaudeData() // 新绑定的组织是空目录：接到共用数据上，页面看到「绑好了」时已经接好
		}
		bindMu.Lock()
		switch {
		case werr == nil:
			b.State, b.Output = "done", lastNonEmpty(text, 3)
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			b.State, b.Output = "failed", fmt.Sprintf("等了 %s 还没授权，这次绑定作废了，再点一次「绑定」", reclaudeBindTimeout)
		case errors.Is(ctx.Err(), context.Canceled):
			b.State, b.Output = "failed", "绑定被取消了"
		default:
			b.State, b.Output = "failed", reclaudeHint(lastNonEmpty(text, 3))
		}
		bindMu.Unlock()
		readyOnce()
	}()
	return b
}

// lastNonEmpty：最后几行非空的，reclaude 的结论都在最后
func lastNonEmpty(text string, n int) string {
	var keep []string
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			keep = append(keep, l)
		}
	}
	if len(keep) > n {
		keep = keep[len(keep)-n:]
	}
	return strings.Join(keep, "\n")
}

// claudeDir：claude 的数据目录（会话记录、sessions/<pid>.json、history.jsonl、settings.json）。
// 平常就是 RCWEB_CLAUDE_DIR（默认 ~/.claude）。reclaude v1.5 起改成一台机器绑多个组织，第一次整理目录时把
// ~/.claude 整个搬到 ~/.rec/claude/accounts/<绑定>/config，它起的 claude 之后只读写那里（原地留下的 ~/.claude
// 给不经 reclaude 的 claude 用）。所以开着 reclaude、目录又没另外指定时，跟着它当前的绑定走
func (s *Server) claudeDir() string {
	if d, ok := s.reclaudeConfigDir(); ok {
		return d
	}
	return s.cfg.ClaudeDir
}

// claudeJSONPath：Claude Code 的全局配置。指定了配置目录（reclaude 的绑定就是）时在目录里面，否则在它旁边
func (s *Server) claudeJSONPath() string {
	if d, ok := s.reclaudeConfigDir(); ok {
		return filepath.Join(d, ".claude.json")
	}
	return filepath.Join(filepath.Dir(s.cfg.ClaudeDir), ".claude.json")
}

var bindingIDRe = regexp.MustCompile(`^[0-9]+$`)

// orgBindingRe：reclaude v1.10 起绑定目录按组织命名（accounts/org-<组织编号>/），不再用设备编号
var orgBindingRe = regexp.MustCompile(`^org-[0-9]+$`)

func (s *Server) reclaudeConfigDir() (string, bool) {
	home, err := os.UserHomeDir()
	if err != nil || s.cfg.ClaudeDir != filepath.Join(home, ".claude") || !s.settings.get().UseReclaude {
		return "", false
	}
	root := filepath.Join(home, ".rec", "claude")
	cur, err := os.ReadFile(filepath.Join(root, "current"))
	id := strings.TrimSpace(string(cur))
	if err != nil || !bindingIDRe.MatchString(id) {
		return "", false
	}
	dir := bindingConfigDir(filepath.Join(root, "accounts"), id)
	return dir, dir != ""
}

// bindingConfigDir：current 里记的绑定（设备编号）的配置目录，没有是空。v1.10 以前目录名就是设备编号；
// v1.10 起改成 org-<组织编号>，设备编号只在里面的 device.json 里（升级后 current 还是设备编号，目录却改了名：
// 只按目录名找就找不到，退回 ~/.claude，Orca 里自己开的 claude 全都认不出是哪个会话）
func bindingConfigDir(accounts, id string) string {
	if dir := filepath.Join(accounts, id, "config"); isDir(dir) {
		return dir
	}
	c := &bindingDirCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.accounts == accounts && c.id == id && isDir(c.dir) {
		return c.dir // 每扫一遍终端都要问好几次：别次次翻 device.json
	}
	dir := ""
	ents, _ := os.ReadDir(accounts)
	for _, e := range ents {
		if orgBindingRe.MatchString(e.Name()) && bindingDevice(filepath.Join(accounts, e.Name())) == id {
			if d := filepath.Join(accounts, e.Name(), "config"); isDir(d) {
				dir = d
				break
			}
		}
	}
	c.accounts, c.id, c.dir = accounts, id, dir
	return dir
}

var bindingDirCache struct {
	mu                sync.Mutex
	accounts, id, dir string
}

// bindingDevice：org-<组织编号> 目录是哪个设备编号的绑定（device.json 的 device_id），读不出来是空
func bindingDevice(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "device.json"))
	if err != nil {
		return ""
	}
	var d struct {
		DeviceID json.Number `json:"device_id"`
	}
	if json.Unmarshal(data, &d) != nil || !bindingIDRe.MatchString(d.DeviceID.String()) {
		return ""
	}
	return d.DeviceID.String()
}
