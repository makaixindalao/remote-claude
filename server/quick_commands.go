package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 快捷命令：输入框上方常驻的一排，点一下就把那条命令当一条消息发出去（页面那头见 ui/src/components/quick-commands.tsx）。
// 栏里显示的是缩写（Label），发出去的是 Command。在设置 → 快捷命令里增删改、调顺序，存在 settings.json 的 quickCommands 下，
// 手机和电脑是同一套。连着几台机器时页面只问主机、只存到主机（所有机器共用一套），节点上的这份用不上。
// 没设过用 defaultQuickCommands；删光了存的是空数组，那一排就不显示

// QuickCommand 的 Label 空着 = 栏里直接显示命令本身
type QuickCommand struct {
	Label   string `json:"label"`
	Command string `json:"command"` // 斜杠命令，或者随便一句话
}

var defaultQuickCommands = []QuickCommand{
	{Label: "clear", Command: "/clear"},
	{Label: "commit", Command: "/git-commit"},
}

const (
	maxQuickCommands = 24
	maxQuickLabel    = 16 // 字数：栏里一格放得下
	maxQuickCommand  = 500
)

// cleanQuickCommands：掐掉两头的空白、校验。提示里的「第 N 条」是给设置页看的
func cleanQuickCommands(in []QuickCommand) ([]QuickCommand, error) {
	if len(in) > maxQuickCommands {
		return nil, fmt.Errorf("最多 %d 条", maxQuickCommands)
	}
	out := make([]QuickCommand, 0, len(in))
	for i, c := range in {
		c.Label, c.Command = strings.TrimSpace(c.Label), strings.TrimSpace(c.Command)
		switch {
		case c.Command == "":
			return nil, fmt.Errorf("第 %d 条没填命令", i+1)
		case utf8.RuneCountInString(c.Command) > maxQuickCommand:
			return nil, fmt.Errorf("第 %d 条的命令太长（最多 %d 个字）", i+1, maxQuickCommand)
		case utf8.RuneCountInString(c.Label) > maxQuickLabel:
			return nil, fmt.Errorf("第 %d 条的缩写太长（最多 %d 个字）", i+1, maxQuickLabel)
		case strings.ContainsFunc(c.Label+c.Command, unicode.IsControl):
			return nil, fmt.Errorf("第 %d 条里有换行或控制字符", i+1)
		}
		out = append(out, c)
	}
	return out, nil
}

func (s *Server) quickCommands() []QuickCommand {
	if p := s.settings.get().QuickCommands; p != nil {
		return *p
	}
	return defaultQuickCommands
}

// GET /api/quick-commands：现在的那一排，和默认的（设置页的「恢复默认」拿它比）
func (s *Server) handleQuickCommands(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string][]QuickCommand{"commands": s.quickCommands(), "defaults": defaultQuickCommands})
}

// handleQuickCommandsSave：POST /api/quick-commands {commands} 整份换掉（增删改、调顺序都是它）；{reset: true} 回到默认
func (s *Server) handleQuickCommandsSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Commands *[]QuickCommand `json:"commands"`
		Reset    bool            `json:"reset"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || (body.Commands == nil && !body.Reset) {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	var next *[]QuickCommand // nil = 没设过，跟着默认的走
	if !body.Reset {
		cmds, err := cleanQuickCommands(*body.Commands)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		next = &cmds
	}
	if err := s.settings.update(func(v *Settings) { v.QuickCommands = next }); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.handleQuickCommands(w, r)
}
