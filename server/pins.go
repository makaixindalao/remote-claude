package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// 置顶的对话：侧栏最上面那一组「置顶」按这份名单、照这个顺序摆（页面那头见 ui/src/components/pinned-chats.tsx）。
// 一条 = 哪台机器上的哪个 tmux 会话（Host 空着 = 主机自己）。存在 settings.json 的 pinnedChats 下，手机和电脑是同一份。
// 连着几台机器时页面只问主机、只存到主机：哪台机器上的对话都能置顶，名单不能各存一份。
//
// 名单里的对话没了（结束了、那台机器还没连上），置顶那一组里就不摆它，名单不动 —— 机器重启后自动续上的对话
// （boot_restore.go）还是原来的会话名，接着置顶。确实没了的由页面在你增删置顶时顺手清掉（hooks/use-data.tsx 的 livePins）

// PinnedChat：置顶名单里的一条
type PinnedChat struct {
	Host string `json:"host"` // 机器名（ui/src/lib/host.ts 里的 host），'' = 主机自己
	Name string `json:"name"` // tmux 会话名
}

const maxPinnedChats = 30

// cleanPins 校验、去重，顺序照页面给的
func cleanPins(in []PinnedChat) ([]PinnedChat, error) {
	if len(in) > maxPinnedChats {
		return nil, fmt.Errorf("最多置顶 %d 个对话", maxPinnedChats)
	}
	out := make([]PinnedChat, 0, len(in))
	seen := map[PinnedChat]bool{}
	for _, p := range in {
		if !validTmuxName(p.Name) {
			return nil, errors.New("对话名不对")
		}
		if p.Host != "" && !nodeNameRe.MatchString(p.Host) {
			return nil, errors.New("机器名不对")
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out, nil
}

// GET /api/pins：置顶名单（没置顶过也回 []）
func (s *Server) handlePins(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, append([]PinnedChat{}, s.settings.get().PinnedChats...))
}

// handlePinsSave：POST /api/pins {pins} 整份换掉 —— 置顶、取消置顶、调顺序都是它
func (s *Server) handlePinsSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Pins *[]PinnedChat `json:"pins"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil || body.Pins == nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	pins, err := cleanPins(*body.Pins)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.settings.update(func(v *Settings) { v.PinnedChats = pins }); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.handlePins(w, r)
}
