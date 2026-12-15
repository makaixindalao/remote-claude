package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// rcweb 在 tmux 里起 claude 时，用 `--settings '<json>'` 额外挂一组 hooks：每个事件把 claude 给的 JSON
// 原样 POST 回本机的 /api/hook，agent_status.go 据此记状态、发通知。只对这一个 claude 进程生效，
// 不碰 ~/.claude/settings.json（那里的 hooks 照常一起跑）。
//
// /api/hook 不走登录：hook 里拿不到 cookie。换成三道关：
//   - 只收本机来的连接（回环地址，或 rcweb 监听的那个地址）
//   - 带代理头的一律不收：tailscale serve 之类的反向代理也是从 127.0.0.1 连进来的
//   - 请求头里要有 $RCWEB_STATE_DIR/hook-header 里的 token。curl 用 -H @文件 读，token 不出现在进程参数里；
//     文件第一次启动时生成、之后不变，rcweb 重启了已经在跑的 claude 照样能报
//
// hook 命令一声不吭、总是成功：UserPromptSubmit / SessionStart 的 stdout 会被塞进给模型的上下文，
// 失败了也不能挡住 claude 干活。只有 PermissionRequest 例外：它等网页上的决定，决定就是它的输出。

// PermissionRequest 最多等多久（秒）：人可能过好几个小时才看到通知
const permissionWait = 7 * 24 * 3600

const hookHeaderName = "X-Rcweb-Hook"

func hookHeaderPath() string { return filepath.Join(stateDir(), "hook-header") }

// loadHookToken 读 hook-header，没有就生成一个
func loadHookToken() (string, error) {
	path := hookHeaderPath()
	parse := func(data []byte) string {
		v, ok := strings.CutPrefix(strings.TrimSpace(string(data)), hookHeaderName+":")
		if !ok {
			return ""
		}
		return strings.TrimSpace(v)
	}
	if data, err := os.ReadFile(path); err == nil {
		if tok := parse(data); len(tok) >= 32 {
			return tok, nil
		}
		return "", errors.New(path + " 格式不对，删掉它重启 rcweb 会重新生成")
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) { // 另一个进程刚写好
			data, rerr := os.ReadFile(path)
			if tok := parse(data); rerr == nil && tok != "" {
				return tok, nil
			}
		}
		return "", err
	}
	defer f.Close()
	if _, err := f.WriteString(hookHeaderName + ": " + tok + "\n"); err != nil {
		return "", err
	}
	return tok, nil
}

// hookHost：hook 连哪个地址。监听所有地址或回环时连 127.0.0.1，监听某个具体地址就连它
func (s *Server) hookHost() (host, port string, ok bool) {
	h, p, err := net.SplitHostPort(s.cfg.Listen)
	if err != nil || p == "" {
		return "", "", false
	}
	if ip := net.ParseIP(h); h == "" || ip == nil || ip.IsUnspecified() || ip.IsLoopback() {
		return "127.0.0.1", p, true
	}
	return h, p, true
}

// claudeHookSettings：给 `claude --settings` 的 JSON。name 是这个 claude 所在的 tmux 会话，写进回调地址里。
// 拿不到 token、找不到 curl 时返回空串（不挂 hooks，claude 照常跑，只是没有状态和通知）
func (s *Server) claudeHookSettings(name string) string {
	return settingsJSON(s.claudeHookMap(name))
}

// settingsJSON：给 --settings 的那一串；空的就是空串
func settingsJSON(settings map[string]any) string {
	if len(settings) == 0 {
		return ""
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // 回调地址里的 & 别变成 &
	_ = enc.Encode(settings)
	return strings.TrimSpace(buf.String())
}

// claudeHookMap：claudeHookSettings 的那份设置，挂不了 hooks 时是 nil
func (s *Server) claudeHookMap(name string) map[string]any {
	if s.hookToken == "" {
		return nil
	}
	if _, err := exec.LookPath("curl"); err != nil {
		log.Printf("找不到 curl，终端里的 claude 不报状态")
		return nil
	}
	host, port, ok := s.hookHost()
	if !ok {
		return nil
	}
	base := "http://" + net.JoinHostPort(host, port) + "/api/hook?a=claude&t=" + url.QueryEscape(name) + "&e="
	hook := func(event string) []map[string]any {
		cmd := "curl -sS -m 2 -o /dev/null -H @" + shq(hookHeaderPath()) + " -H 'Content-Type: application/json' --data-binary @- " +
			shq(base+event) + " >/dev/null 2>&1 || true"
		return []map[string]any{{"type": "command", "timeout": 5, "command": cmd}}
	}
	plain := func(event string) []map[string]any { return []map[string]any{{"hooks": hook(event)}} }
	matched := func(event, matcher string) []map[string]any {
		return []map[string]any{{"matcher": matcher, "hooks": hook(event)}}
	}
	// PermissionRequest 要等网页上点了才返回（w=1，见 chat.go 的 permission），rcweb 的应答原样打到 stdout
	// 就是给 claude 的决定；应答是空的（终端页开着、rcweb 重启了、连不上）就什么也不输出，TUI 照常弹框问
	askCmd := "curl -sS -m " + strconv.Itoa(permissionWait) + " -H @" + shq(hookHeaderPath()) +
		" -H 'Content-Type: application/json' --data-binary @- " + shq(base+"PermissionRequest&w=1") + " 2>/dev/null || true"
	settings := map[string]any{"statusLine": s.statusLineTap(base), "hooks": map[string]any{
		"SessionStart":     plain("SessionStart"),
		"UserPromptSubmit": plain("UserPromptSubmit"),
		// 所有工具：网页对话要显示「正在运行 Bash」；AskUserQuestion / ExitPlanMode 另外标成等你回答
		"PreToolUse": matched("PreToolUse", "*"),
		"PermissionRequest": []map[string]any{{"matcher": "*", "hooks": []map[string]any{
			{"type": "command", "timeout": permissionWait + 60, "command": askCmd},
		}}},
		"PermissionDenied":   matched("PermissionDenied", "*"),
		"Notification":       matched("Notification", "permission_prompt|elicitation_dialog|elicitation_url_dialog|agent_needs_input"),
		"PostToolUse":        matched("PostToolUse", "*"),
		"PostToolUseFailure": matched("PostToolUseFailure", "*"),
		"PreCompact":         plain("PreCompact"),
		"PostCompact":        plain("PostCompact"),
		"Stop":               plain("Stop"),
		"StopFailure":        plain("StopFailure"),
		"SessionEnd":         plain("SessionEnd"),
	}}
	return settings
}

// statusLineTap：claude 喂给状态栏命令的 JSON 里有它现在用的模型（model.id，带 [1m]）和 effort（effort.level），
// 在 TUI 里换了（包括经确认框换的，会话文件里不留痕）也会马上跟着变 —— 网页上显示的就以它为准（见 agent_status.go statusLine）。
// --settings 里的 statusLine 会顶掉用户自己配的，所以先把 JSON 转给 rcweb，再原样交给用户的状态栏命令（padding、刷新间隔照抄），
// TUI 里看起来和原来一样；用户没配状态栏就什么也不显示
func (s *Server) statusLineTap(base string) map[string]any {
	user := s.userStatusLine()
	post := "curl -sS -m 1 -o /dev/null -H @" + shq(hookHeaderPath()) + " -H 'Content-Type: application/json' --data-binary @- " +
		shq(base+"StatusLine") + " >/dev/null 2>&1"
	cmd := `IN=$(cat); printf '%s' "$IN" | ` + post
	if c, _ := user["command"].(string); c != "" {
		cmd += `; printf '%s' "$IN" | ` + c
	}
	out := map[string]any{"type": "command", "command": cmd}
	for _, k := range []string{"padding", "refreshInterval"} {
		if v, ok := user[k]; ok {
			out[k] = v
		}
	}
	return out
}

// userStatusLine：~/.claude/settings.json 里用户自己的 statusLine
func (s *Server) userStatusLine() map[string]any {
	raw, ok, err := readSettingKey(s.userSettingsPath(), "statusLine")
	if err != nil || !ok {
		return nil
	}
	var v map[string]any
	_ = json.Unmarshal(raw, &v)
	return v
}

// hookAllowed：本机来的、没经过代理、token 对得上
func (s *Server) hookAllowed(r *http.Request) bool {
	if s.hookToken == "" {
		return false
	}
	for _, h := range []string{"X-Forwarded-For", "Forwarded", "X-Real-Ip", "Tailscale-User-Login"} {
		if r.Header.Get(h) != "" {
			return false
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if !ip.IsLoopback() {
		lh, _, _ := s.hookHost()
		if lip := net.ParseIP(lh); lip == nil || !lip.Equal(ip) {
			return false
		}
	}
	got := r.Header.Get(hookHeaderName)
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.hookToken)) == 1
}

// POST /api/hook?a=<agent>&t=<tmux 会话名>&e=<事件>，body 是 claude 给 hook 的 JSON
func (s *Server) handleHook(w http.ResponseWriter, r *http.Request) {
	if !s.hookAllowed(r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	name := q.Get("t")
	if !validTmuxName(name) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if q.Get("e") == "StatusLine" { // 状态栏的 JSON，不是 hook（见 statusLineTap）
		var sl struct {
			Transcript string `json:"transcript_path"` // 在哪个配置目录下：开着 reclaude 时就知道是哪个绑定（组织）的额度
			Model      *struct {
				ID string `json:"id"`
			} `json:"model"`
			Effort *struct {
				Level string `json:"level"`
			} `json:"effort"`
			Context struct {
				Size    int      `json:"context_window_size"`
				UsedPct *float64 `json:"used_percentage"`
				Current *struct {
					Input         int `json:"input_tokens"`
					CacheCreation int `json:"cache_creation_input_tokens"`
					CacheRead     int `json:"cache_read_input_tokens"`
				} `json:"current_usage"`
			} `json:"context_window"`
			RateLimits *statusLineLimits `json:"rate_limits"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&sl) == nil {
			s.limits.update(bindingOf(sl.Transcript), sl.RateLimits)
			ctxUsed := -1
			if cur := sl.Context.Current; cur != nil {
				ctxUsed = cur.Input + cur.CacheCreation + cur.CacheRead
			}
			if sl.Model != nil || sl.Context.Size > 0 || ctxUsed >= 0 || sl.Context.UsedPct != nil {
				u := statusLineUpdate{
					HasModel: sl.Model != nil,
					Window:   sl.Context.Size,
					CtxUsed:  ctxUsed,
					CtxPct:   sl.Context.UsedPct,
				}
				if sl.Model != nil {
					u.Model = sl.Model.ID
				}
				if sl.Effort != nil {
					u.Effort = sl.Effort.Level
				}
				s.status.statusLine(name, u)
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var in hookInput
	// PostToolUse 带着整段工具输出，给大一点；解析失败也照样按 URL 里的事件名处理
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&in)
	if in.Event == "" {
		in.Event = q.Get("e")
	}
	agent := normAgent(q.Get("a"))
	if !validAgent(agent) {
		agent = agentClaude
	}
	if in.Event == "Stop" {
		in.background = s.chats.hasBackground(name) // 后台还有命令 / 子代理在跑：不算做完
	}
	if agent == agentClaude {
		s.chats.retryHook(name, &in) // 连接断了的 StopFailure：排上自动重试
	}
	s.status.event(name, agent, in)
	if in.Event == "PermissionRequest" && q.Get("w") == "1" {
		s.chats.permission(w, r, name, in) // 等网页上的决定
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
