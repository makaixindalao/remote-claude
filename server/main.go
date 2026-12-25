// rcweb — remote-claude 的 Web 入口，跑在 VPS 上。
//
// 浏览器里能做三件事：翻看会话记录、和 VPS 上的 Claude / Codex / Grok 聊天（各自的 headless 协议，
// 工具权限在页面上点按钮批准）、接回 scc 开的 tmux 终端。
//
// 默认只监听 127.0.0.1，由 Tailscale 或 SSH 隧道把它带到浏览器；RCWEB_LISTEN=0.0.0.0:7681 则直接
// 用 http://<VPS IP>:7681 打开。登录靠 RCWEB_PASSWORD。
// 所有配置都走环境变量（见 .env.example）：systemd 用 EnvironmentFile 注入，
// 本地开发时读当前目录的 .env。
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type Config struct {
	Listen      string
	Password    string
	Secret      string   // 可选：参与 cookie 签名，换掉它等于让所有登录失效
	Root        string   // 项目根目录，对应 remote-claude 的 RC_REMOTE_ROOT
	Projects    []string // 相对 Root 的项目名，对应 RC_PROJECTS / RC_SESSION_PROJECTS
	ClaudeDir   string
	ClaudeBin   string
	ReclaudeBin string // 设置页打开「用 reclaude 代替 claude」后起的是它（见 reclaude.go）
	CodexDir    string // codex 的数据目录（CODEX_HOME），会话在 sessions/ 下
	CodexBin    string
	GrokDir     string // grok 的数据目录（GROK_HOME）
	GrokBin     string
	AgyDir      string // agy（Antigravity CLI）的数据目录，会话在 conversations/ 下（见 agy.go）
	AgyBin      string
	OmpDir      string // omp（Oh My Pi）的数据目录（默认 ~/.omp/agent），会话在 sessions/ 下（见 omp.go）
	OmpBin      string
	OpencodeDir string // opencode（OpenCode）的数据目录（默认 ~/.local/share/opencode），会话在 opencode.db（见 opencode.go）
	OpencodeBin string
	DshDir      string // dsh（DeepSeek Harness / dsh-tui）的数据目录（DSH_HOME，默认 ~/.dsh），会话在 sessions/ 下（见 dsh.go）
	DshBin      string // dsh CLI 路径（供 `dsh --profile acp` 使用）
	DshTuiBin   string // dsh-tui 路径（供终端模式使用）
	DshTuiDir   string // dsh-tui 自己的数据目录 ~/.dsh-tui（写死的，改不了）：哪个进程开着哪个会话记在这儿（见 dsh_tui.go）
	TmuxBin     string
	// 网页终端新建 tmux 会话时，是否像 scc 一样补 --dangerously-skip-permissions
	TermSkipPermissions bool

	// 多台机器（见 node.go）。Hub 空着 = 这台是主机，别的机器可以连上来；设了 = 这台是节点，连到那台上去
	Name         string // 这台机器在页面上叫什么
	NodeToken    string // 主机认节点的 token：主机上不设就自己生成一个存着，节点上不设就顺着 SSH 去主机上读
	Hub          string // 主机的地址（经 SSH 时写的是从主机上看到的地址）
	HubSSH       string // 经这台 SSH 主机连过去
	HubTokenFile string // 主机上存 token 的文件（相对那边的家目录）
	NodeKey      string // 节点：主机登记这台时给的钥匙（node_auth.go）。设了就签名连、不用 token
	Supervised   bool   // 节点：有 launchd / systemd 管着拉起来，可以自己升级（node_upgrade.go）
	// 只当网页主机（RCWEB_ROLE=hub）：自己不跑 claude、不扫 tmux，页面上也不算一台机器，只管登录、转发、通知、置顶、
	// 登记节点。主从部署时主机是它（比如公网那台），执行机全是节点
	HubOnly bool
	// 只当网页主机时，旧链接（#/c/…、#/s/… 这种没写机器的，以前主机自己就是执行机）算哪台的（RCWEB_DEFAULT_NODE）
	DefaultNode string
	// 直接用 https 提供页面（RCWEB_TLS_CERT / RCWEB_TLS_KEY，PEM 文件；证书换了自己重读）。同一个端口上来的明文 http 跳到 https
	TLSCert, TLSKey string
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "-version", "--version": // 自动升级换之前先让新版本报一下（node_upgrade.go）
			fmt.Println(cmp.Or(buildID, "dev"))
			return
		}
		if runPlatformCommand(os.Args[1:]) {
			return
		}
	}
	ensureHome()
	if err := loadDotEnv(); err != nil {
		log.Fatalf("读 .env 失败: %v", err)
	}
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	if cfg.Supervised && !cfg.HubOnly {
		ensureExtraPaths()
	}
	if host, _, err := net.SplitHostPort(cfg.Listen); err == nil {
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			if cfg.HubOnly {
				log.Printf("注意: 监听 %s 不是回环地址 —— 能用密码登录这个页面的人，就能操作连上来的每一台机器", cfg.Listen)
			} else {
				log.Printf("警告: 监听 %s 不是回环地址 —— 能连上这个端口的人都能用密码换到一个跑 Claude 的 shell", cfg.Listen)
			}
		}
	}
	if cfg.Hub != "" {
		checkUpgradeOnStart() // 是升级换上来的：起来又倒下太多次就换回旧的
	}

	s := newServer(cfg)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	onSelfStop(stop)
	if s.uplink != nil {
		go s.uplink.run(ctx)         // 这台是节点：连到主机上挂着
		go watchUpgradeDeadline(ctx) // 升级换上来的十分钟都没连上主机：换回旧的
	}
	if !cfg.HubOnly { // 只当网页主机的不跑对话，这些都没它的事
		s.shareReclaudeData()     // reclaude 各组织的配置目录接到同一份数据上（见 reclaude_share.go），先于下面读对话的那些
		s.recoverACPOnStart()     // 上次运行中的 ACP 网页对话（dsh / agy / opencode）转为休眠态，发消息即自动唤醒
		s.recoverNativeOnStart()  // 上次运行中的原生流网页对话（claude / codex）转为休眠态，发消息即自动唤醒
		go s.ensureRC()           // Remote Control 开着就拉起来（VPS 重启后）
		go s.watchTmux()          // 没开着页面也照样扫 tmux：认 CLI、发通知、关掉闲置的终端
		go s.chats.watchDialogs() // 终端里等着的权限确认：到点自动同意
		go s.chats.retryCatchUp() // 重启前后连接断了停下的对话：补上自动重试
		go s.restoreChats()       // 机器重启过：续上之前开着的对话
		s.workflows.recoverOnStart()
	}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	// 挂着等网页批准的 PermissionRequest hook 先回空，claude 在 TUI 里接着问，不然 Shutdown 要等它们
	srv.RegisterOnShutdown(s.chats.releaseAll)

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		log.Printf("收到退出信号")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		s.acp.shutdownAll()
		s.native.shutdownAll()
		s.workflows.shutdown()
	}()

	if cfg.HubOnly {
		log.Printf("rcweb 只当网页主机，监听 %s（%s），这台叫 %s，版本 %s", cfg.Listen, map[bool]string{true: "https", false: "http"}[cfg.TLSCert != ""], cfg.Name, cmp.Or(buildID, "dev"))
	} else {
		log.Printf("rcweb 监听 %s  root=%s  projects=%v  这台叫 %s  版本 %s", cfg.Listen, cfg.Root, cfg.Projects, cfg.Name, cmp.Or(buildID, "dev"))
	}
	var err2 error
	if cfg.TLSCert != "" {
		err2 = serveTLS(srv, cfg.TLSCert, cfg.TLSKey)
	} else {
		err2 = srv.ListenAndServe()
	}
	if err2 != nil && !errors.Is(err2, http.ErrServerClosed) {
		log.Fatal(err2)
	}
	if ctx.Err() != nil {
		select {
		case <-shutdownDone:
		case <-time.After(10 * time.Second):
		}
	} else {
		s.acp.shutdownAll()
		s.native.shutdownAll()
		s.workflows.shutdown()
	}
	if restartRequested.Load() {
		os.Exit(exitRestart) // 升级换好了：退出让 launchd / systemd 拉起新的
	}
}

// ensureHome：systemd 的系统服务没写 User= 时进程里没有 HOME（2026-11-14 装的 dev 节点就是这样），
// os.UserHomeDir 拿不到：找不到 ~/.rec（reclaude 的绑定，见 reclaude.go 的 claudeDir），各绑定也接不到共用数据上
// （reclaude_share.go），起的 tmux、claude 也没有 HOME。按当前账号补上
func ensureHome() {
	if os.Getenv("HOME") != "" || onWindows { // Windows 认的是 USERPROFILE，一直有
		return
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		_ = os.Setenv("HOME", u.HomeDir)
	}
}

// ensureExtraPaths：launchd / systemd 服务的 PATH 在安装节点那一刻就被写死了，用户之后新装的 CLI
// （例如 Bun 安装的 ~/.bun/bin/omp、官方脚本安装的 ~/.opencode/bin/opencode、~/.local/bin、~/.grok/bin）
// 往往不在旧 PATH 里。仅在缺失时把这些常见用户目录补到 PATH 末尾，既不覆盖显式配置，也让装完即可被 /api/me 识别。
func ensureExtraPaths() {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return
	}
	if merged := mergeExtraPaths(os.Getenv("PATH"), home); merged != os.Getenv("PATH") {
		_ = os.Setenv("PATH", merged)
	}
}

func mergeExtraPaths(pathEnv, home string) string {
	if home == "" {
		return pathEnv
	}
	extras := []string{
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, ".bun", "bin"),
		filepath.Join(home, ".opencode", "bin"),
		filepath.Join(home, ".grok", "bin"),
	}
	if onWindows { // npm 的全局程序、agy 的安装器放的地方
		if d := os.Getenv("APPDATA"); d != "" {
			extras = append(extras, filepath.Join(d, "npm"))
		}
		if d := os.Getenv("LOCALAPPDATA"); d != "" {
			extras = append(extras, filepath.Join(d, "agy", "bin"))
		}
	}
	parts := filepath.SplitList(pathEnv)
	seen := make(map[string]bool, len(parts))
	for _, p := range parts {
		if p != "" {
			seen[filepath.Clean(p)] = true
		}
	}
	for _, d := range extras {
		c := filepath.Clean(d)
		if !seen[c] {
			parts = append(parts, c)
			seen[c] = true
		}
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

func loadConfig() (*Config, error) {
	home, _ := os.UserHomeDir()
	cfg := &Config{
		Listen:              env("RCWEB_LISTEN", "127.0.0.1:7681"),
		Password:            os.Getenv("RCWEB_PASSWORD"),
		Secret:              os.Getenv("RCWEB_SECRET"),
		Root:                filepath.Clean(env("RCWEB_ROOT", home)),
		ClaudeDir:           filepath.Clean(env("RCWEB_CLAUDE_DIR", filepath.Join(home, ".claude"))),
		ClaudeBin:           env("RCWEB_CLAUDE_BIN", "claude"),
		ReclaudeBin:         env("RCWEB_RECLAUDE_BIN", "reclaude"),
		CodexDir:            agentDir("RCWEB_CODEX_DIR", "CODEX_HOME", home, ".codex"),
		CodexBin:            env("RCWEB_CODEX_BIN", "codex"),
		GrokDir:             agentDir("RCWEB_GROK_DIR", "GROK_HOME", home, ".grok"),
		GrokBin:             env("RCWEB_GROK_BIN", "grok"),
		AgyDir:              filepath.Clean(env("RCWEB_AGY_DIR", filepath.Join(home, ".gemini", "antigravity-cli"))),
		AgyBin:              env("RCWEB_AGY_BIN", "agy"),
		OmpDir:              ompDefaultDir(home),
		OmpBin:              env("RCWEB_OMP_BIN", "omp"),
		OpencodeDir:         opencodeDefaultDir(home),
		OpencodeBin:         env("RCWEB_OPENCODE_BIN", "opencode"),
		DshDir:              agentDir("RCWEB_DSH_DIR", "DSH_HOME", home, ".dsh"),
		DshBin:              env("RCWEB_DSH_BIN", "dsh"),
		DshTuiBin:           env("RCWEB_DSH_TUI_BIN", "dsh-tui"),
		DshTuiDir:           filepath.Join(home, ".dsh-tui"),
		TmuxBin:             env("RCWEB_TMUX_BIN", "tmux"),
		TermSkipPermissions: env("RCWEB_TERM_SKIP_PERMISSIONS", "1") == "1",
		Name:                machineName(os.Getenv("RCWEB_NAME")),
		NodeToken:           os.Getenv("RCWEB_NODE_TOKEN"),
		Hub:                 strings.TrimRight(os.Getenv("RCWEB_HUB"), "/"),
		HubSSH:              os.Getenv("RCWEB_HUB_SSH"),
		HubTokenFile:        env("RCWEB_HUB_TOKEN_FILE", ".local/state/rcweb/"+nodeTokenFile),
		NodeKey:             os.Getenv("RCWEB_NODE_KEY"),
		Supervised:          os.Getenv("RCWEB_SUPERVISED") == "1",
		HubOnly:             os.Getenv("RCWEB_ROLE") == "hub",
		DefaultNode:         os.Getenv("RCWEB_DEFAULT_NODE"),
		TLSCert:             os.Getenv("RCWEB_TLS_CERT"),
		TLSKey:              os.Getenv("RCWEB_TLS_KEY"),
	}
	if cfg.HubOnly && cfg.Hub != "" {
		return nil, errors.New("RCWEB_ROLE=hub（只当网页主机）和 RCWEB_HUB（连到别的主机上当节点）只能选一个")
	}
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		return nil, errors.New("RCWEB_TLS_CERT 和 RCWEB_TLS_KEY 要一起设")
	}
	if cfg.Password == "" && cfg.Hub != "" {
		// 节点可以不设密码：页面开的是主机，本机这个端口只留给 hooks 回调，谁也登录不了
		cfg.Password = randHex(24)
	}
	if cfg.Password == "" {
		return nil, errors.New("没有设置 RCWEB_PASSWORD（写在 .env 里，参考 .env.example）")
	}
	for _, p := range strings.FieldsFunc(os.Getenv("RCWEB_PROJECTS"), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n'
	}) {
		if p = strings.Trim(p, "/"); p != "" {
			cfg.Projects = append(cfg.Projects, p)
		}
	}
	return cfg, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// ompDefaultDir：解析 omp（Oh My Pi）的数据目录，尊重 RCWEB_OMP_DIR > OMP_AGENT_DIR > PI_CODING_AGENT_DIR > OMP_PROFILE/PI_PROFILE > ~/.omp/agent
func ompDefaultDir(home string) string {
	absClean := func(p string) string {
		if a, err := filepath.Abs(p); err == nil {
			return filepath.Clean(a)
		}
		return filepath.Clean(p)
	}
	if v := os.Getenv("RCWEB_OMP_DIR"); v != "" {
		return absClean(v)
	}
	if v := os.Getenv("OMP_AGENT_DIR"); v != "" {
		return absClean(v)
	}
	if v := os.Getenv("PI_CODING_AGENT_DIR"); v != "" {
		return absClean(v)
	}
	profile := strings.TrimSpace(os.Getenv("OMP_PROFILE"))
	if profile == "" && os.Getenv("OMP_PROFILE") == "" {
		profile = strings.TrimSpace(os.Getenv("PI_PROFILE"))
	}
	if profile != "" && profile != "default" && !strings.ContainsAny(profile, "/\\") && profile != "." && profile != ".." {
		return absClean(filepath.Join(home, ".omp", "profiles", profile, "agent"))
	}
	return absClean(filepath.Join(home, ".omp", "agent"))
}

// opencodeDefaultDir：解析 OpenCode 的数据目录，尊重 RCWEB_OPENCODE_DIR > XDG_DATA_HOME/opencode > ~/.local/share/opencode
func opencodeDefaultDir(home string) string {
	absClean := func(p string) string {
		if a, err := filepath.Abs(p); err == nil {
			return filepath.Clean(a)
		}
		return filepath.Clean(p)
	}
	if v := os.Getenv("RCWEB_OPENCODE_DIR"); v != "" {
		return absClean(v)
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return absClean(filepath.Join(filepath.Clean(xdg), "opencode"))
	}
	return absClean(filepath.Join(home, ".local", "share", "opencode"))
}

// loadDotEnv 把 $RCWEB_ENV_FILE（默认 ./.env）里的 KEY=VALUE 读进环境变量。
// 已经存在的环境变量不覆盖 —— 显式 export 的优先级最高，和 remote-claude 其余脚本一致。
func loadDotEnv() error {
	path := env("RCWEB_ENV_FILE", ".env")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && os.Getenv("RCWEB_ENV_FILE") == "" {
		return nil
	}
	if err != nil {
		return err
	}
	for k, v := range parseDotEnv(string(data)) {
		if _, ok := os.LookupEnv(k); !ok {
			os.Setenv(k, v)
		}
	}
	return nil
}

func parseDotEnv(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out
}

// childEnv 是给 claude / codex / grok / tmux 子进程的环境：
//   - 去掉 RCWEB_*，密码不能漏进 Claude 跑的 shell 里（systemd 的 EnvironmentFile 会把它放进本进程环境）
//   - 去掉 Claude Code 自己的会话标记，否则在 Claude 里启动的 rcweb（开发时）会让子 claude 以为自己是嵌套会话
//   - 去掉 TMUX：claude 一见它就把颜色降到 256 色（见 docs/03-scc.md）
func childEnv(extra ...string) []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "RCWEB_") || sessionMarkers[k] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

// 只摘会话标记，不碰 CLAUDE_CODE_OAUTH_TOKEN / CLAUDE_CODE_USE_BEDROCK 这类真配置
var sessionMarkers = map[string]bool{
	"CLAUDECODE": true, "CLAUDE_PID": true, "CLAUDE_EFFORT": true,
	"CLAUDE_CODE_ENTRYPOINT": true, "CLAUDE_CODE_SESSION_ID": true,
	"CLAUDE_CODE_CHILD_SESSION": true, "CLAUDE_CODE_SESSION_ATTENDED": true,
	"CLAUDE_CODE_MESSAGING_SOCKET": true, "CLAUDE_CODE_MESSAGING_TOKEN": true,
	"CLAUDE_CODE_EXECPATH": true, "CLAUDE_CODE_SSE_PORT": true,
	"TMUX": true, "TMUX_PANE": true,
}
