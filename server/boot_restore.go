package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// 开机续对话：机器重启（宕机、断电、手动 reboot）以后 tmux 连同里面的 claude / codex 都没了。rcweb 自己开机会起来
// （systemd / launchd），这里再把重启前开着的网页对话按原样续上：同一个 tmux 会话名、同一个会话、
// 重启前用的模型 / effort / 权限模式。只是把对话接上，不替你发任何话 —— 断在半截的那一轮要不要接着干，你来定。
//
// 开着哪些对话另记在 $RCWEB_STATE_DIR/open-chats.json，不靠 agent-status.json：那张表里会话一没就删
// （开机后第一遍扫 tmux、正常关机时 claude 退出报的 SessionEnd），重启以后就不知道之前开着什么了。
// 这里扫到没了的先留 restoreGone 那么久再删：正常关机时 tmux 可能比 rcweb 先停，那一刻扫到它们没了，
// 但它们是被关机带走的，开机后也要接上。页面上关掉的、自动归档的马上删（forget），不会开机又冒出来。
//
// 怎么知道重启过：记着开机 ID（Linux 的 /proc/sys/kernel/random/boot_id，macOS 的 kern.bootsessionuuid），
// 和这次的不一样就是。只是 rcweb 自己重启（部署）开机 ID 不变，tmux 里的对话本来就还在，不用管。

// 扫到没了的对话在表里再留多久
const restoreGone = 2 * time.Minute

// 开机后一次起几个，别几十个 claude 一起抢
const restoreParallel = 3

type openChat struct {
	Agent     string `json:"agent"`
	SessionID string `json:"sessionId,omitempty"`
	Cwd       string `json:"cwd"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
	Mode      string `json:"mode,omitempty"`
	Ultracode bool   `json:"ultracode,omitempty"` // 起的时候带的、网页上切的（终端里切的不知道）
	Title     string `json:"title,omitempty"`
	Name      string `json:"name,omitempty"`
	Gone      int64  `json:"gone,omitempty"` // 什么时候扫到它没了（毫秒）；0 = 还开着
}

type openChats struct {
	mu    sync.Mutex
	path  string
	Boot  string              `json:"boot"`
	Chats map[string]openChat `json:"chats"` // tmux 会话名 →
	todo  map[string]openChat // 重启前开着、等着续上的（restoreChats 取走）
}

// newOpenChats 读上次记下的。开机 ID 变了就是重启过：那时开着的交给 restoreChats，表从空的记起。
// 这里不写盘（测试里的 newServer 也走这儿），新的开机 ID 由 restoreChats 写下
func newOpenChats(dir string) *openChats {
	o := &openChats{path: filepath.Join(dir, "open-chats.json"), Boot: machineBootID()}
	var prev openChats
	if data, err := os.ReadFile(o.path); err == nil {
		_ = json.Unmarshal(data, &prev)
	}
	switch {
	case o.Boot != "" && prev.Boot != "" && prev.Boot != o.Boot:
		o.todo = prev.Chats
	case prev.Boot == o.Boot:
		o.Chats = prev.Chats
	}
	if o.Chats == nil {
		o.Chats = map[string]openChat{}
	}
	return o
}

// restorable：能按原样再起一遍的对话。claude 要是挂着 hooks 的（rcweb 起的），没挂的是别人在 tmux 里开的；
// codex / agy 要是 rcweb 起的网页对话（cx- / ag-）、已经有会话 ID（还没说过话的没东西可续）
func restorable(name string, a agentState) bool {
	switch normAgent(a.Agent) {
	case agentClaude:
		return !a.Scanned && a.Cwd != ""
	case agentCodex:
		return strings.HasPrefix(name, "cx-") && a.SessionID != "" && a.Cwd != ""
	case agentAgy:
		return strings.HasPrefix(name, "ag-") && a.SessionID != "" && a.Cwd != ""
	case agentOmp:
		return strings.HasPrefix(name, "om-") && a.SessionID != "" && a.Cwd != ""
	case agentOpencode:
		return strings.HasPrefix(name, "oc-") && a.SessionID != "" && a.Cwd != ""
	case agentDsh:
		return strings.HasPrefix(name, "ds-") && a.SessionID != "" && a.Cwd != ""
	}
	return false
}

// restoreModel：状态栏 / hook 报的全名不带 [1m]（claude-opus-5-5），上下文窗口是 100 万的要补上，
// 不然续上的就成了 200k 的
func restoreModel(model string, window int) string {
	if model != "" && window > 200_000 && !strings.HasSuffix(strings.ToLower(model), "[1m]") {
		return model + "[1m]"
	}
	return model
}

// openChatOf：按原样再起一遍要记的那些（开机续上、休眠了再接上都用它）
func openChatOf(a agentState) openChat {
	return openChat{Agent: normAgent(a.Agent), SessionID: a.SessionID, Cwd: a.Cwd, Model: restoreModel(a.Model, a.Window),
		Effort: a.Effort, Mode: a.Mode, Ultracode: a.Ultracode == "on" && normAgent(a.Agent) == agentClaude, Title: a.Title, Name: a.Name}
}

// note：刚扫完 tmux，states 是还在的那些（statusStore.sync 的结果）
func (o *openChats) note(states map[string]agentState) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now().UnixMilli()
	changed := false
	alive := map[string]bool{}
	for name, a := range states {
		if !restorable(name, a) || a.Asleep > 0 { // 正在睡下的（tmux 会话马上就结束）：睡着的开机不用续
			continue
		}
		alive[name] = true
		c := openChatOf(a)
		if o.Chats[name] != c {
			o.Chats[name] = c
			changed = true
		}
	}
	for name, c := range o.Chats {
		switch {
		case alive[name]:
		case c.Gone == 0:
			c.Gone = now
			o.Chats[name] = c
			changed = true
		case now-c.Gone > restoreGone.Milliseconds():
			delete(o.Chats, name)
			changed = true
		}
	}
	if changed {
		o.saveLocked()
	}
}

// forget：页面上关掉了 / 自动归档了，以后开机也不续它
func (o *openChats) forget(name string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.Chats[name]; ok {
		delete(o.Chats, name)
		o.saveLocked()
	}
}

func (o *openChats) saveLocked() {
	data, _ := json.Marshal(o)
	tmp := o.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		if err = os.Rename(tmp, o.path); err != nil {
			log.Printf("写 %s 失败: %v", o.path, err)
		}
	}
}

// take：取走等着续上的，顺带把这次的开机 ID 写下（之后 rcweb 再重启就不会又续一遍）
func (o *openChats) take() map[string]openChat {
	o.mu.Lock()
	defer o.mu.Unlock()
	todo := o.todo
	o.todo = nil
	if o.Boot != "" {
		o.saveLocked()
	}
	return todo
}

// restoreChats：rcweb 起来时跑一次。机器重启过就把重启前开着的对话续上
func (s *Server) restoreChats() {
	todo := s.open.take()
	if len(todo) == 0 {
		return
	}
	log.Printf("这台机器重启过，续上之前开着的 %d 个对话", len(todo))
	names := make([]string, 0, len(todo))
	for name := range todo {
		names = append(names, name)
	}
	slices.Sort(names)
	sem := make(chan struct{}, restoreParallel)
	var wg sync.WaitGroup
	for _, name := range names {
		c := todo[name]
		if s.tmuxHas(name) || s.asleep(name) {
			continue // 开机后已经有人把它开起来了；关机前刚睡下的照样睡着，要用时再接
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			if err := s.restoreChat(name, c); err != nil {
				log.Printf("对话 %s 没续上（%s）: %v", name, c.Cwd, err)
				if s.keepAsleep(name, c) {
					log.Printf("对话 %s 先休眠着，发消息时再接（权限模式 %s）", name, cmp.Or(c.Mode, "默认"))
				}
				return
			}
			log.Printf("续上了对话 %s（%s）", name, c.Cwd)
		}()
	}
	wg.Wait()
}

// keepAsleep：开机时没续上的（刚开机网络、代理还没通，agy 连不上就超时）留在侧栏里睡着，发消息时照原样再接，
// 模型 / effort / 权限模式都还是重启前的。不留的话这条就没了，只剩 Orca 自己续的那个，权限模式不一定对。
// 不留的：目录不在项目里了、会话记录找不到了（再接也接不上），同一个会话已经在别处开着
func (s *Server) keepAsleep(name string, c openChat) bool {
	project := s.projectOf(c.Cwd)
	if project == "" || c.SessionID == "" || !validTmuxName(name) || s.tmuxHas(name) {
		return false
	}
	path, _ := s.projectPath(project)
	if _, ok := s.findSession(path, c.Agent, c.SessionID); !ok {
		return false
	}
	if other := s.runningTmux(c.Agent, c.SessionID); other != "" && other != name {
		return false
	}
	now := time.Now().UnixMilli()
	st := agentState{Agent: c.Agent, SessionID: c.SessionID, Cwd: c.Cwd, Status: "idle", Model: c.Model, Effort: c.Effort,
		Mode: c.Mode, Title: c.Title, Name: c.Name, Since: now, ModelAt: now, EffortAt: now, Asleep: now}
	if c.Ultracode {
		st.Ultracode, st.UltracodeAt = "on", now
	}
	st.Transcript = s.transcriptPath(st) // 睡着的时候页面上的记录从会话文件读
	s.status.update(name, true, func(a *agentState) { *a = st })
	return true
}

// restoreChat：按记下的样子再起一遍，还用原来的 tmux 会话名（页面上开着的对话页、分栏接着能用）
func (s *Server) restoreChat(name string, c openChat) error {
	if !validTmuxName(name) {
		return errors.New("tmux 会话名不合法")
	}
	project := s.projectOf(c.Cwd)
	if project == "" {
		return errors.New("这个目录已经不在哪个项目里了")
	}
	o := ChatStart{Agent: c.Agent, Project: project, SessionID: c.SessionID, PermissionMode: c.Mode, Model: c.Model,
		Effort: c.Effort, Ultracode: c.Ultracode && normAgent(c.Agent) == agentClaude, name: name}
	if o.SessionID != "" {
		path, _ := s.projectPath(project)
		if _, ok := s.findSession(path, o.Agent, o.SessionID); !ok {
			if acpChatAgent(o.Agent) {
				if s.acpSessionOnDisk(o.Agent, o.SessionID) {
					// 已落盘但尚未产出首条用户消息（如空会话被休眠/重启）：保留 SID 原地 resume
				} else if c.Title == "" {
					// 尚未落盘任何消息的空 ACP 会话：沿用原 name 干净重开
					o.SessionID = ""
				} else {
					return errors.New("找不到会话记录")
				}
			} else if nativeStreamAgent(o.Agent) {
				if _, ok := s.resolveNativeSession(path, o.Agent, o.SessionID); ok {
					// 已落盘（含 Codex archived_sessions 或尚未产出首条用户消息的空会话）：保留 SID 原地 resume
				} else if c.Title == "" {
					// 尚未落盘任何消息的空原生流会话：沿用原 name 干净重开
					o.SessionID = ""
				} else {
					return errors.New("找不到会话记录")
				}
			} else if scannedAgent(o.Agent) {
				return errors.New("找不到会话记录")
			} else {
				o.SessionID = "" // 还没说过话，没有会话记录：起个空的
			}
		}
	}
	// 记下的是 hooks / 状态栏报的，起的时候不认就用默认的，别因为这个续不上
	if !validMode(o.Agent, o.PermissionMode) {
		o.PermissionMode = ""
	}
	if o.Effort != "" && !validEffort(o.Agent, o.Effort) {
		o.Effort = ""
	}
	if !modelRe.MatchString(o.Model) {
		o.Model = ""
	}
	if _, err := s.startChat(o); err != nil {
		return err
	}
	// 名称先用重启前的，claude 起来以后自己会再报
	s.status.update(name, false, func(a *agentState) {
		if a.Title == "" {
			a.Title = c.Title
		}
		if a.Name == "" {
			a.Name = c.Name
		}
	})
	return nil
}
