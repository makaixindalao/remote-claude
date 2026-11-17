package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
)

// 对话的名称。
//
// 自动的：claude 自己起的 —— 它把终端的标题设成「✳ 名称」（干活时前面那个符号换成 ◐ ◑ 轮着转），tmux 里就是窗格的标题
// （pane_title），和接进 tmux 时看到的是同一个。/rename 改的、接着聊的老会话也都反映在这上面；/clear 之后它自己会重起。
// 还没起名时是 "Claude Code"，这时退回会话文件里的标题（/rename 的 > 自动起的 > 第一句话，见 projects.go 的 meta）。
//
// 手动的：页面上双击名称改的，比什么都优先，清空 = 回到自动的。记在 $RCWEB_STATE_DIR/titles.json（会话 ID → 名称），
// 不往 ~/.claude 里写，也不动终端里的标题。跟着会话走：会话记录里、结束以后接着聊都还是它；/clear 开的是新会话，重新用自动的

type titleStore struct {
	mu   sync.Mutex
	path string
	m    map[string]string
}

func newTitleStore(dir string) *titleStore {
	t := &titleStore{path: filepath.Join(dir, "titles.json"), m: map[string]string{}}
	if data, err := os.ReadFile(t.path); err == nil {
		_ = json.Unmarshal(data, &t.m)
	}
	return t
}

func (t *titleStore) get(id string) string {
	if t == nil || id == "" {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[id]
}

// set：title 为空 = 不要手动的名称了
func (t *titleStore) set(id, title string) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if title == t.m[id] {
		return nil
	}
	if title == "" {
		delete(t.m, id)
	} else {
		t.m[id] = title
	}
	if err := os.MkdirAll(filepath.Dir(t.path), 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(t.m, "", "  ")
	tmp := t.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, t.path)
}

// claude 设的终端标题：一个状态符号、空格、名称。没有那个符号的不是它设的（tmux 默认拿主机名当窗格标题）
var paneTitleRe = regexp.MustCompile(`^[^\p{L}\p{N}\s]{1,2}\s+(\S.*)$`)

// claudeName：窗格标题里 claude 起的名称；还没起（Claude Code）、不是 claude 设的标题，都是空
func claudeName(paneTitle string) string {
	m := paneTitleRe.FindStringSubmatch(strings.TrimSpace(paneTitle))
	if m == nil || m[1] == "Claude Code" {
		return ""
	}
	return oneLine(m[1], titleMax)
}

const titleMax = 80

// title：这个对话显示成什么名称 —— 手动改的 > claude 起的（窗格标题）> 会话文件里的标题 > hooks 记的第一句话
func (s *Server) title(a agentState) string {
	if t := s.titles.get(a.SessionID); t != "" {
		return t
	}
	if a.Name != "" {
		return a.Name
	}
	if normAgent(a.Agent) == agentClaude && a.SessionID != "" {
		if t := s.sessionTitle(a); t != "" {
			return t
		}
	}
	return a.Title
}

// paneTitle：这个 tmux 会话活动窗格现在的标题
func (s *Server) paneTitle(name string) (string, error) {
	if t, ok := s.orca.term(name); ok {
		return t.paneTitle(), nil
	}
	out, err := s.tmux("display-message", "-p", "-t", s.tmuxTarget(name), "#{pane_title}").Output()
	return strings.TrimRight(string(out), "\n"), err
}

// POST /api/session/title：手动改名。title 为空 = 回到自动的
func (s *Server) handleSessionTitle(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	title := strings.Join(strings.Fields(body.Title), " ")
	if !sessionIDRe.MatchString(body.ID) {
		writeErr(w, http.StatusBadRequest, "没有这个会话")
		return
	}
	if utf8.RuneCountInString(title) > titleMax {
		writeErr(w, http.StatusBadRequest, "名称太长了")
		return
	}
	if err := s.titles.set(body.ID, title); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 这个会话正开着对话页的话，马上把新名称推过去
	if run, ok := s.status.bySession()[body.ID]; ok && s.chats != nil {
		s.chats.changed(run.Tmux)
	}
	writeJSON(w, map[string]bool{"ok": true})
}
