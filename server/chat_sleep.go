package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"
)

// 对话休眠。一个停着的 claude 也要占三四百 MB 内存，网页对话开了不关，几天就能攒出几十个、十几 GB。
// 停着够久没人用的先「睡下」：结束它的 tmux 会话（进程没了，内存放出来），但对话照样留在侧栏里，
// 会话记录、名称、模型这些都在（agent-status.json 里那条留着，标上 Asleep）。
// 要用的时候按开机续对话（boot_restore.go 的 restoreChat）那样原样接上：同一个 tmux 会话名、同一个会话、
// 睡前用的模型 / effort / 权限模式。什么时候接：
//   - 发消息、切模型 / effort / 权限模式 / ultracode、回退（要往 TUI 里打字的操作）
//   - 打开它的终端（终端页、「在终端里继续」）
//   - 会话记录页上点「继续对话」
//
// 光打开对话页看看不接：页面上的记录是从会话文件读的，用不着进程（浏览器还会在后台预取每个对话，一开就接等于没睡）。
//
// 「没人用」和自动归档（chat_archive.go）一个口径：停着（空闲、已完成、出错），没有终端连着，这会儿没有页面开着，
// 这么久没人操作、状态也没变、也没有页面打开过；另外得能按原样再起一遍（restorable，rcweb 起的对话才行）。
// 睡着的照样按归档的时间算：睡着也没人用，到点了就归档（archiveSleeping）。

const defaultChatSleepHours = 6

// chatSleep：停着多久没人用就休眠；0 = 不休眠
func (s *Server) chatSleep() time.Duration {
	h := defaultChatSleepHours
	if v := s.settings.get().ChatSleepHours; v != nil {
		h = *v
	}
	return time.Duration(h) * time.Hour
}

// sleepable：停着、能按原样再起的对话（看着的页面不在这儿算，到点了再看，见 sleepUnused）
func (s *Server) sleepable(t TmuxSession, a agentState) bool {
	return s.archivable(t) && restorable(t.Name, a) && s.projectOf(a.Cwd) != ""
}

// sleepUnused：list 是刚扫的 tmux 会话，到时间（now，毫秒）的对话睡下
func (s *Server) sleepUnused(list []TmuxSession, now int64) {
	slept := 0
	for _, t := range list {
		if t.SleepAt == 0 || t.SleepAt > now || s.status.watched(t.Name) {
			continue
		}
		// 扫完到这儿之间刚发了话、刚有人打开：不动
		a, ok := s.status.get(t.Name)
		if !ok || !stopped(a.Status) || max(a.Since, a.Seen) > t.Used || !s.sleepable(t, a) {
			continue
		}
		if err := s.sleepChat(t, a); err != nil {
			log.Printf("对话 %s 没睡下: %v", t.Name, err)
			continue
		}
		slept++
		log.Printf("对话 %s 停了 %s 没人用，先休眠（%s，%s）", t.Name,
			time.Duration(now-t.Used)*time.Millisecond/time.Minute*time.Minute, s.title(a), t.Path)
	}
	if slept > 0 {
		s.tmuxSessions() // 顺手把状态清掉
	}
}

// sleepChat：与 wake / handleCloseChat / 终端接力共用同一生命周期锁，先在状态里标上睡着了再结束会话 ——
// 反过来的话，退出事件或下一遍扫 tmux 都会把这条当成对话没了删掉；原生流会话进入休眠前还会原子复核运行态与队列，
// 防止与并发发送竞态误杀刚接受新消息的轮次。
func (s *Server) sleepChat(t TmuxSession, a agentState) error {
	unlock := s.waking.lock(t.Name)
	defer unlock()
	if cur, ok := s.status.get(t.Name); !ok || cur.Asleep > 0 || !stopped(cur.Status) {
		return nil
	}
	if ch, ok := s.native.get(t.Name); ok {
		if !ch.tryBeginSleep() {
			return nil // 刚收到新消息 / 有待决权限 / 正在接力 / 后台任务仍在跑：跳过本次休眠
		}
	} else if s.chats != nil && s.chats.hasBackground(t.Name) {
		return nil // ACP 或终端对话后台任务仍在跑：绝不休眠杀掉子进程
	}
	transcript := a.Transcript
	if transcript == "" {
		transcript = s.transcriptPath(a) // codex 的会话文件是扫到的，没了窗格就不好找了，先记下
	}
	now := time.Now().UnixMilli()
	s.status.update(t.Name, false, func(a *agentState) {
		a.Asleep = now
		a.Transcript = transcript
		a.Pid = 0 // 进程没了，pid 可能被别的程序用上
		// 最后一次有人按键的时间是 tmux 记的，会话没了就查不到了：并进 Seen，归档照样从那时算起
		a.Seen = max(a.Seen, t.Used)
	})
	if s.acp.owned(t.Name) {
		s.acp.closeChat(t.Name)
	} else if s.native.owned(t.Name) {
		s.native.closeChat(t.Name)
	} else if out, err := s.tmux("kill-session", "-t", "="+t.Name).CombinedOutput(); err != nil {
		s.status.update(t.Name, false, func(a *agentState) { a.Asleep = 0 })
		return errors.New(string(out))
	}
	s.open.forget(t.Name) // 睡着的不用开机续：agent-status.json 里那条一直留着
	return nil
}

// sleepingSessions：睡着的对话，按 tmux 会话的样子列出来（侧栏、首页的对话列表都是 /api/tmux 给的）。
// live 是刚扫的 tmux 会话：同名的在里面就是正在接上（tmux 会话刚建好，状态还没改过来），不重复列
func (s *Server) sleepingSessions(live []TmuxSession) []TmuxSession {
	unused := s.chatArchive()
	out := []TmuxSession{}
	if s.status == nil {
		return out
	}
	up := make(map[string]bool, len(live))
	for _, t := range live {
		up[t.Name] = true
	}
	places := s.projectPlaces()
	for name, a := range s.status.asleep() {
		if up[name] {
			continue
		}
		t := TmuxSession{Name: name, Windows: 1, Created: a.Asleep, Activity: a.Asleep, Path: a.Cwd, Place: places[a.Cwd], Command: normAgent(a.Agent),
			Output: a.Asleep, LastActive: a.Asleep, Chat: true, Asleep: a.Asleep, Used: max(a.Since, a.Seen),
			Status: a.Status, Detail: a.Detail, Agent: a.Agent, SessionID: a.SessionID, Title: s.title(a), Since: a.Since}
		if unused > 0 && t.Used > 0 {
			t.ArchiveAt = t.Used + unused.Milliseconds()
		}
		out = append(out, t)
	}
	return out
}

// archiveSleeping：睡着的对话到了归档的时间，照「归档对话」处理（睡着的没有 tmux 会话，结束这一步省了）
func (s *Server) archiveSleeping(live []TmuxSession, now int64) {
	for _, t := range s.sleepingSessions(live) {
		if t.ArchiveAt == 0 || t.ArchiveAt > now || s.status.watched(t.Name) {
			continue
		}
		a, ok := s.status.get(t.Name)
		if !ok || a.Asleep == 0 || max(a.Since, a.Seen) > t.Used {
			continue
		}
		if !s.status.dropAsleep(t.Name) {
			continue // 刚好被接上了
		}
		if a.SessionID != "" {
			if err := s.archive.set(a.SessionID, true); err != nil {
				log.Printf("对话 %s 已经结束，但没归档上: %v", t.Name, err)
			}
		}
		log.Printf("自动归档 %d 天没用的对话 %s（休眠着，%s，%s）", (now-t.Used)/(24*time.Hour).Milliseconds(), t.Name, s.title(a), t.Path)
	}
}

// wakeLocks：同一个对话同时只接一次（发消息和打开终端可能前后脚到）
type wakeLocks struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
	busy  map[string]bool // 正在接的（页面上写「正在唤醒」）
}

func (w *wakeLocks) lock(name string) func() {
	w.mu.Lock()
	if w.locks == nil {
		w.locks, w.busy = map[string]*sync.Mutex{}, map[string]bool{}
	}
	l := w.locks[name]
	if l == nil {
		l = &sync.Mutex{}
		w.locks[name] = l
	}
	w.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (w *wakeLocks) set(name string, on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.busy == nil {
		w.busy = map[string]bool{}
	}
	if on {
		w.busy[name] = true
	} else {
		delete(w.busy, name)
	}
}

func (w *wakeLocks) waking(name string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.busy[name]
}

// asleep：name 这个对话是不是睡着
func (s *Server) asleep(name string) bool {
	a, ok := s.status.get(name)
	return ok && a.Asleep > 0
}

// wake：睡着的对话接上（没睡着的什么都不做）。要等 claude 出了输入框才返回，最多 40 秒左右
func (s *Server) wake(name string) error {
	if !s.asleep(name) {
		return nil
	}
	unlock := s.waking.lock(name)
	defer unlock()
	a, ok := s.status.get(name)
	if !ok || a.Asleep == 0 {
		return nil // 前面那个已经接上了
	}
	if s.tmuxHas(name) {
		// 有人用这个名字开了 tmux 会话（手动开的、老版本页面上的「在终端里继续」）：就当接上了，状态等 hooks / 扫描来报
		s.status.update(name, false, func(a *agentState) { a.Asleep = 0 })
		return nil
	}
	s.waking.set(name, true)
	defer s.waking.set(name, false)
	s.status.update(name, false, func(*agentState) {}) // 让开着的页面马上看到「正在唤醒」
	start := time.Now()
	if err := s.restoreChat(name, openChatOf(a)); err != nil {
		// 没起来的话那条还标着睡着，下回再接；tmux 会话建了但 claude 没出输入框的，就是醒着的（到终端里看）
		return errors.New("对话休眠了，没接上：" + err.Error())
	}
	log.Printf("接上了休眠的对话 %s（%.1fs，%s）", name, time.Since(start).Seconds(), a.Cwd)
	return nil
}

// GET /api/chat/sleep-unused：停着多少小时没人用就休眠（0 = 不休眠）
func (s *Server) handleChatSleep(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]int{"hours": int(s.chatSleep() / time.Hour), "defaultHours": defaultChatSleepHours})
}

func (s *Server) handleChatSleepSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Hours *int `json:"hours"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil || body.Hours == nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	h := *body.Hours
	if h < 0 || h > 24*365 {
		writeErr(w, http.StatusBadRequest, "小时数不对")
		return
	}
	if err := s.settings.update(func(v *Settings) { v.ChatSleepHours = &h }); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.handleChatSleep(w, r)
}
