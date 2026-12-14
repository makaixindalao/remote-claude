package main

import (
	"encoding/json"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// 关终端。手动：页面上「关闭终端」= tmux kill-session，里面在跑的程序一起结束。
// 自动：闲着的终端攒多了没人收（会话记录页右侧的 shell、接进来看一眼就走的），过了设置的时间自动关掉。
//
// 「闲着的终端」定得很窄，宁可留着也不误关：
//   - 里面不是 claude / codex / grok（对话不自动关），也不是 Remote Control 的会话
//   - 没有人连着（网页终端开着也算连着）
//   - 只有一个窗口、一个窗格
//   - 窗格里是个交互式 shell 而且它底下什么都没在跑（后台任务也算在跑），或者程序已经退了只剩个空壳
//   - 这么久既没人操作也没有输出

const defaultTermIdleHours = 24

// defaultTermIdle：没设过时用多少小时。节点上默认不自动关：那台机器（自己的电脑）上的 tmux 多半是手动开的，
// 不像主机上攒着一堆网页开出来的 shell
func (s *Server) defaultTermIdle() int {
	if s.cfg.Hub != "" {
		return 0
	}
	return defaultTermIdleHours
}

// termIdle：闲置多久自动关；0 = 不自动关
func (s *Server) termIdle() time.Duration {
	h := s.defaultTermIdle()
	if v := s.settings.get().TermIdleHours; v != nil {
		h = *v
	}
	return time.Duration(h) * time.Hour
}

var shells = map[string]bool{"sh": true, "bash": true, "zsh": true, "fish": true, "dash": true, "ksh": true, "tcsh": true, "csh": true, "ash": true}

// idleShell：交互式 shell（没带脚本、没带 -c），底下一个子进程都没有。看不了子进程就当有
func idleShell(pid int) bool {
	args := procArgs(pid)
	if len(args) == 0 || !shells[strings.TrimPrefix(filepath.Base(args[0]), "-")] {
		return false
	}
	for _, a := range args[1:] {
		if !strings.HasPrefix(a, "-") || strings.HasSuffix(a, "c") { // 登录 shell 是 -bash / -l / -i；-c、-lc 后面跟的是命令
			return false
		}
	}
	kids, ok := procChildren(pid)
	return ok && len(kids) == 0
}

// reapable：算不算「闲着的终端」（Idle 在 tmuxSessions 里算，认出了 CLI 的不会有）
func reapable(t TmuxSession) bool {
	return t.Idle && t.Name != rcSession && t.Attached == 0 && t.Windows == 1 && t.panes == 1
}

// reapTerminals：到时间（now，毫秒）的闲置终端关掉，顺带把到时间的没人用的对话归档（chat_archive.go）、
// 休眠（chat_sleep.go）。先归档：到了归档时间的直接归档，不用先睡一下
func (s *Server) reapTerminals(now int64) {
	list := s.tmuxSessions()
	defer func() {
		s.archiveUnused(list, now)
		s.archiveSleeping(list, now)
		s.sleepUnused(list, now)
	}()
	for _, t := range list {
		if t.ExpiresAt == 0 || t.ExpiresAt > now {
			continue
		}
		if err := s.tmux("kill-session", "-t", "="+t.Name).Run(); err != nil {
			log.Printf("自动关闭闲置终端 %s 失败: %v", t.Name, err)
			continue
		}
		log.Printf("自动关掉闲置的终端 %s（%s，%s 没动静）", t.Name, t.Path,
			time.Duration(now-t.LastActive)*time.Millisecond/time.Minute*time.Minute)
	}
}

// watchTmux：没有页面开着时也隔一会儿扫一遍（扫出来的状态变了要发通知），每分钟顺带收一次闲置终端、归档 / 休眠没人用的对话
func (s *Server) watchTmux() {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for i := 0; ; i++ {
		<-tick.C
		if i%4 == 0 {
			s.reapTerminals(time.Now().UnixMilli())
			s.shareNewBinding() // reclaude 在终端里换了新绑定：接到共用数据上（见 reclaude_share.go）
		} else {
			s.tmuxSessions()
		}
	}
}

// DELETE /api/tmux/{name}：关掉一个 tmux 会话
func (s *Server) handleTmuxKill(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	// 休眠着的对话没有 tmux 会话：关掉就是不要这个对话了
	if validTmuxName(name) && s.status.dropAsleep(name) {
		s.open.forget(name)
		writeJSON(w, map[string]bool{"ok": true})
		return
	}
	if !validTmuxName(name) || !s.tmuxHas(name) {
		writeErr(w, http.StatusNotFound, "没有这个 tmux 会话")
		return
	}
	if name == rcSession {
		writeErr(w, http.StatusConflict, "这是 Remote Control 的会话，到 设置 → Remote Control 里关")
		return
	}
	if err := s.killSession(name); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.open.forget(name)
	s.tmuxSessions() // 里面要是 claude，顺手把状态清掉
	writeJSON(w, map[string]bool{"ok": true})
}

// GET /api/term/cleanup：闲置多少小时自动关（0 = 不自动关）
func (s *Server) handleTermCleanup(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]int{"idleHours": int(s.termIdle() / time.Hour), "defaultHours": s.defaultTermIdle()})
}

func (s *Server) handleTermCleanupSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IdleHours *int `json:"idleHours"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil || body.IdleHours == nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	h := *body.IdleHours
	if h < 0 || h > 24*365 {
		writeErr(w, http.StatusBadRequest, "小时数不对")
		return
	}
	if err := s.settings.update(func(v *Settings) { v.TermIdleHours = &h }); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.handleTermCleanup(w, r)
}
