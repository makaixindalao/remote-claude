package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// 目录（catalog）= claude 对 initialize 控制请求的应答：可选模型（带各自支持的 effort 档位）、
// 这个项目下能用的斜杠命令（内置 + skills + 自定义命令，带说明）、agents。
// 每个模型另带 defaultEffort：不指定 effort 时实际用哪一档，页面上显示具体的一档而不是「默认」。
//
// 网页对话里的 claude 跑在 tmux 里（见 chat.go），问不了它，所以另起一个短命的 `claude --print` 去问，
// 按项目目录缓存。命令表和项目里的 .claude/ 有关，所以按目录分开。codex 的不用问：它把模型表缓存在本地（见 chat_codex.go）

const catalogTTL = 10 * time.Minute

type catalogCache struct {
	fetch sync.Mutex             // 同时只起一个进程去问（一问好几秒）
	mu    sync.Mutex             // 只管 items，读写那一下拿着：问着的时候照样能读缓存
	items map[string]catalogItem // key：项目目录
}

type catalogItem struct {
	at  time.Time
	raw json.RawMessage
}

func (s *Server) catalog(cwd string) (json.RawMessage, error) {
	if raw := s.cachedCatalog(cwd); raw != nil {
		return raw, nil
	}
	s.catalogs.fetch.Lock()
	defer s.catalogs.fetch.Unlock()
	if raw := s.cachedCatalog(cwd); raw != nil { // 等的时候前一个刚问到
		return raw, nil
	}
	raw, err := s.fetchCatalog(cwd)
	if err != nil {
		return nil, err
	}
	s.catalogs.mu.Lock()
	s.catalogs.items[cwd] = catalogItem{at: time.Now(), raw: raw}
	s.catalogs.mu.Unlock()
	return s.withUserModel(raw), nil
}

// cachedCatalog：缓存里有就给，没有返回 nil（不起进程）。不等「正在问」的那把锁 —— 以前是抢不到就当没有，
// 几个对话页一起跟着的时候时有时无，页面上的模型名在别名和全名之间来回跳，状态每一拍都重推一遍
func (s *Server) cachedCatalog(cwd string) json.RawMessage {
	s.catalogs.mu.Lock()
	it, ok := s.catalogs.items[cwd]
	s.catalogs.mu.Unlock()
	if !ok || time.Since(it.at) >= catalogTTL {
		return nil
	}
	return s.withUserModel(it.raw)
}

func (s *Server) fetchCatalog(cwd string) (json.RawMessage, error) {
	cmd := exec.Command(s.claudeBin(), "--print", "--verbose",
		"--input-format", "stream-json", "--output-format", "stream-json", "--permission-prompt-tool", "stdio")
	cmd.Dir = cwd
	cmd.Env = childEnv()
	setProcGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		_ = killGroup(cmd.Process.Pid)
		_ = cmd.Wait()
	}()

	// stdout 上的 control_response 按 request_id 交给在等它的那次 ask
	var mu sync.Mutex
	waiting := map[string]chan ctrlResult{}
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = eachLine(stdout, 16<<20, func(line []byte) bool {
			var v struct {
				Type     string `json:"type"`
				Response struct {
					Subtype   string          `json:"subtype"`
					RequestID string          `json:"request_id"`
					Response  json.RawMessage `json:"response"`
				} `json:"response"`
			}
			if json.Unmarshal(line, &v) != nil || v.Type != "control_response" {
				return true
			}
			mu.Lock()
			ch := waiting[v.Response.RequestID]
			delete(waiting, v.Response.RequestID)
			mu.Unlock()
			if ch != nil {
				ch <- ctrlResult{ok: v.Response.Subtype == "success", data: v.Response.Response}
			}
			return true
		})
	}()
	n := 0
	ask := func(req map[string]any, timeout time.Duration) (json.RawMessage, error) {
		n++
		id := fmt.Sprintf("rcweb-catalog-%d", n)
		ch := make(chan ctrlResult, 1)
		mu.Lock()
		waiting[id] = ch
		mu.Unlock()
		b, _ := json.Marshal(map[string]any{"type": "control_request", "request_id": id, "request": req})
		if _, err := stdin.Write(append(b, '\n')); err != nil {
			return nil, err
		}
		select {
		case r := <-ch:
			if !r.ok {
				return nil, fmt.Errorf("claude 拒绝了 %v", req["subtype"])
			}
			return r.data, nil // set_model 这种成功了也没有内容
		case <-exited:
			return nil, fmt.Errorf("claude 没有答 %v 就退出了", req["subtype"])
		case <-time.After(timeout):
			return nil, fmt.Errorf("等 claude 答 %v 超时", req["subtype"])
		}
	}

	raw, err := ask(map[string]any{"subtype": "initialize"}, time.Minute)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errors.New("claude 的 initialize 应答是空的")
	}
	// 各模型不指定 effort 时用哪一档：挨个 set_model 再 get_settings。只改这个短命进程里的状态，
	// 不写 settings.json、不开会话，一个模型几毫秒到一两秒；问不出来的就不带，页面上照样能用
	deadline := time.Now().Add(15 * time.Second)
	return withDefaultEfforts(trimCatalog(raw), func(model string) (string, bool) {
		if time.Now().After(deadline) {
			return "", false
		}
		if _, err := ask(map[string]any{"subtype": "set_model", "model": model}, 10*time.Second); err != nil {
			return "", false
		}
		got, err := ask(map[string]any{"subtype": "get_settings"}, 10*time.Second)
		if err != nil {
			return "", false
		}
		_, effort, ok := parseApplied(got)
		return effort, ok
	}), nil
}

// withDefaultEfforts 给目录里每个模型填上 defaultEffort（probe 问出来的，空 = 这个模型不支持 effort）。
// 第一个就问不出来（老版本 CLI 没有 get_settings）就不再往下问；后面个别问不出来的跳过
func withDefaultEfforts(raw json.RawMessage, probe func(model string) (string, bool)) json.RawMessage {
	cat, models, ok := catalogModels(raw)
	if !ok {
		return raw
	}
	for i, m := range models {
		var value string
		if json.Unmarshal(m["value"], &value) != nil || value == "" {
			continue
		}
		effort, ok := probe(value)
		if !ok && i == 0 {
			break
		}
		if ok {
			m["defaultEffort"] = mustJSON(effort)
		}
	}
	return withModels(cat, models, raw)
}

// catalogModels / withModels：拆开、装回目录里的 models，别的字段原样不动
func catalogModels(raw json.RawMessage) (map[string]json.RawMessage, []map[string]json.RawMessage, bool) {
	var cat map[string]json.RawMessage
	var models []map[string]json.RawMessage
	if json.Unmarshal(raw, &cat) != nil || json.Unmarshal(cat["models"], &models) != nil || len(models) == 0 {
		return nil, nil, false
	}
	return cat, models, true
}

func withModels(cat map[string]json.RawMessage, models []map[string]json.RawMessage, fallback json.RawMessage) json.RawMessage {
	b, err := json.Marshal(models)
	if err != nil {
		return fallback
	}
	cat["models"] = b
	if b, err = json.Marshal(cat); err != nil {
		return fallback
	}
	return b
}

// trimCatalog 只留页面用得上的几项，账号、遥测开关之类不往浏览器发
func trimCatalog(raw json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return raw
	}
	out := map[string]json.RawMessage{}
	for _, k := range []string{"models", "commands", "agents", "output_style", "available_output_styles"} {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return raw
	}
	return b
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	switch agent := normAgent(r.URL.Query().Get("agent")); agent {
	case agentClaude:
	case agentCodex: // 模型表是 codex 自己缓存在本地的，不用起进程问（见 chat_codex.go）
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(s.codexCatalog())
		return
	case agentAgy: // 模型表是问 `agy models` 要的，存在状态目录里（见 chat_agy.go）
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(s.agyCatalogWait(10 * time.Second))
		return
	case agentOmp: // 模型表从 omp RPC / 本地配置读，存在状态目录里（见 chat_omp.go）
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(s.ompCatalogWait(10 * time.Second))
		return
	case agentOpencode: // 模型表问 `opencode models` + model.json，存在状态目录里（见 chat_opencode.go）
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(s.opencodeCatalogWait(10 * time.Second))
		return
	case agentDsh: // 模型表问 `dsh --profile acp` + cordis.patch.yml，存在状态目录里（见 chat_dsh.go）
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(s.dshCatalogWait(10 * time.Second))
		return
	default:
		writeErr(w, http.StatusBadRequest, agentName(agent)+" 没有网页对话")
		return
	}
	cwd := s.cfg.Root
	if p := r.URL.Query().Get("project"); p != "" {
		path, ok := s.projectPath(p)
		if !ok {
			writeErr(w, http.StatusNotFound, "没有这个项目")
			return
		}
		if isDir(path) {
			cwd = path
		}
	}
	raw, err := s.catalog(cwd)
	if err != nil {
		writeErr(w, http.StatusBadGateway, strings.TrimSpace(err.Error()))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}

// withUserModel：短命的 claude --print 报的目录里没有 1M 的那一项，default 也解析成 200k 的 claude-opus-5-5；
// 可用户在 ~/.claude/settings.json 里的默认是 opus[1m] 时，TUI 里的 default 其实是 Opus 5.5 (1M context)。
// 照用户的默认补上那一项（全名带 [1m]，档位抄它的 200k 兄弟），default 也指过去 —— 页面上显示的、能选的都和 TUI 一致
func (s *Server) withUserModel(raw json.RawMessage) json.RawMessage {
	data, ok, err := readSettingKey(s.userSettingsPath(), "model")
	var want string
	if err != nil || !ok || json.Unmarshal(data, &want) != nil || !strings.HasSuffix(strings.ToLower(want), "[1m]") {
		return raw
	}
	alias := strings.TrimSuffix(strings.TrimSuffix(want, "[1m]"), "[1M]")
	cat, models, ok := catalogModels(raw)
	if !ok {
		return raw
	}
	str := func(m map[string]json.RawMessage, k string) string {
		var v string
		_ = json.Unmarshal(m[k], &v)
		return v
	}
	at := -1
	for i, m := range models {
		if str(m, "value") == alias || str(m, "resolvedModel") == alias {
			at = i
			break
		}
	}
	if at < 0 {
		return raw
	}
	full := str(models[at], "resolvedModel") + "[1m]"
	for _, m := range models {
		if str(m, "value") == full {
			return raw // 已经有了
		}
	}
	variant := map[string]json.RawMessage{}
	for k, v := range models[at] {
		variant[k] = v
	}
	name := str(models[at], "displayName")
	variant["value"], variant["resolvedModel"], variant["displayName"] = mustJSON(full), mustJSON(full), mustJSON(name+" (1M)")
	variant["description"] = mustJSON("1M 上下文 · 你在 settings.json 里的默认")
	next := append(append(append([]map[string]json.RawMessage{}, models[:at+1]...), variant), models[at+1:]...)
	for _, m := range next {
		if str(m, "value") == "default" {
			m["resolvedModel"] = mustJSON(full)
		}
	}
	return withModels(cat, next, raw)
}

type ctrlResult struct {
	ok   bool
	data json.RawMessage
}

// parseApplied：get_settings 应答里实际生效的模型和 effort
func parseApplied(raw json.RawMessage) (model, effort string, ok bool) {
	var v struct {
		Applied *struct {
			Model  string `json:"model"`
			Effort any    `json:"effort"` // 字符串，或 null（模型不支持 effort）
		} `json:"applied"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Applied == nil {
		return "", "", false
	}
	effort, _ = v.Applied.Effort.(string)
	return v.Applied.Model, effort, true
}
