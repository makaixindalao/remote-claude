package main

import (
	"encoding/json"
	"log"
	"net/http"
	"time"
)

// 自动归档没人用的对话。对话（tmux 里认出来的 claude / codex / grok）开着不关也会越攒越多，侧栏里拖一长串空闲的。
// 停着够久没人用的，照侧栏「…」里的「归档对话」那样处理：结束 tmux 会话，会话记录标成已归档
// —— 项目的「已归档」里找得到，取消归档、接着聊都行（见 state.go）。
//
// 「没人用」定得窄，宁可留着：
//   - 停着：空闲、已完成、出错。在跑的、后台在跑的、等你回答的不动
//   - 没有终端连着（网页终端开着也算），这会儿也没有页面开着它，也不是 Remote Control 的会话
//   - 这么久（TmuxSession.Used 起算）既没人操作、状态也没变过、也没有页面打开过它

const defaultChatArchiveDays = 7

// chatArchive：停着多久没人用就归档；0 = 不自动归档。节点上也一样默认开着：侧栏按机器分组列对话，哪台攒多了都一样难找
func (s *Server) chatArchive() time.Duration {
	d := defaultChatArchiveDays
	if v := s.settings.get().ChatArchiveDays; v != nil {
		d = *v
	}
	return time.Duration(d) * 24 * time.Hour
}

func stopped(status string) bool {
	return status == "idle" || status == "done" || status == "error"
}

// archivable：算不算停着、能自动归档的对话（看着的页面不在这儿算，到点了再看，见 archiveUnused）
func (s *Server) archivable(t TmuxSession) bool {
	return t.Agent != "" && stopped(t.Status) && t.Name != rcSession && t.Attached == 0 && t.Used > 0
}

func (st *statusStore) watched(name string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.watchers[name] > 0
}

// archiveUnused：list 是刚扫的 tmux 会话，到时间（now，毫秒）的对话归档
func (s *Server) archiveUnused(list []TmuxSession, now int64) {
	ended := 0
	for _, t := range list {
		if t.ArchiveAt == 0 || t.ArchiveAt > now || s.status.watched(t.Name) {
			continue
		}
		// 扫完到这儿之间刚发了话、刚有人打开：不动
		a, ok := s.status.get(t.Name)
		if !ok || !stopped(a.Status) || max(a.Since, a.Seen) > t.Used {
			continue
		}
		if err := s.tmux("kill-session", "-t", "="+t.Name).Run(); err != nil {
			log.Printf("自动归档对话 %s 失败: %v", t.Name, err)
			continue
		}
		ended++
		s.open.forget(t.Name)
		// 还没说过话的没有会话记录，结束就够了
		if a.SessionID != "" {
			if err := s.archive.set(a.SessionID, true); err != nil {
				log.Printf("对话 %s 已经结束，但没归档上: %v", t.Name, err)
			}
		}
		log.Printf("自动归档 %d 天没用的对话 %s（%s，%s）", (now-t.Used)/(24*time.Hour).Milliseconds(), t.Name, s.title(a), t.Path)
	}
	if ended > 0 {
		s.tmuxSessions() // 顺手把状态清掉
	}
}

// GET /api/chat/archive-unused：停着多少天没人用就自动归档（0 = 不自动归档）
func (s *Server) handleChatArchive(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]int{"days": int(s.chatArchive() / (24 * time.Hour)), "defaultDays": defaultChatArchiveDays})
}

func (s *Server) handleChatArchiveSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Days *int `json:"days"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil || body.Days == nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	d := *body.Days
	if d < 0 || d > 365 {
		writeErr(w, http.StatusBadRequest, "天数不对")
		return
	}
	if err := s.settings.update(func(v *Settings) { v.ChatArchiveDays = &d }); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.handleChatArchive(w, r)
}
