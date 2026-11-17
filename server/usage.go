package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 5 小时 / 7 天额度，照 zhima-statusline 的原则：不为这个发任何网络请求，只读现成的数据。两个来源，用新的那份：
//   - 状态栏：claude 每次刷新状态栏都把 rate_limits 喂给状态栏命令，zhima-statusline 显示的就是它。
//     rcweb 起的 claude 的状态栏先经过 rcweb（hooks.go statusLineTap），这里记下最新一份（statusLimitStore）
//   - Claude Code 以前缓存在 ~/.claude.json 的 cachedUsageUtilization（utilization 是百分比，
//     resets_at 是 ISO 时间，fetchedAtMs 是抓取时间）。2.1.29x 已经不写了，留着兼容
// 两边都没有时页面上就不显示
//
// 窗口过了重置时间就当 0%：额度已经重新开始算了。

type limitWindow struct {
	Pct      float64 `json:"pct"`      // 0–100
	ResetsAt int64   `json:"resetsAt"` // unix 毫秒，0 = 不知道
}

type limits struct {
	FiveHour  *limitWindow `json:"fiveHour,omitempty"`
	SevenDay  *limitWindow `json:"sevenDay,omitempty"`
	UpdatedAt int64        `json:"updatedAt"` // unix 毫秒
}

var cachedLimits struct {
	mu    sync.Mutex
	mtime time.Time
	v     limits
}

// claudeJSONLimits 读 ~/.claude.json 里 Claude Code 自己缓存的额度，按文件修改时间缓存解析结果
func (s *Server) claudeJSONLimits() limits {
	path := s.claudeJSONPath()
	fi, err := os.Stat(path)
	if err != nil {
		return limits{}
	}
	cachedLimits.mu.Lock()
	defer cachedLimits.mu.Unlock()
	if fi.ModTime().Equal(cachedLimits.mtime) {
		return cachedLimits.v
	}
	// utilization 里还混着 limits 列表、extra_usage 之类别的形状，只按名字取这两个窗口
	type window struct {
		Utilization *float64 `json:"utilization"`
		ResetsAt    string   `json:"resets_at"`
	}
	var doc struct {
		Cached *struct {
			FetchedAtMs int64 `json:"fetchedAtMs"`
			Utilization struct {
				FiveHour *window `json:"five_hour"`
				SevenDay *window `json:"seven_day"`
			} `json:"utilization"`
		} `json:"cachedUsageUtilization"`
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &doc) != nil || doc.Cached == nil {
		return limits{}
	}
	win := func(u *window) *limitWindow {
		if u == nil || u.Utilization == nil {
			return nil
		}
		w := &limitWindow{Pct: *u.Utilization}
		if t, err := time.Parse(time.RFC3339Nano, u.ResetsAt); err == nil {
			w.ResetsAt = t.UnixMilli()
		}
		return w
	}
	u := doc.Cached.Utilization
	cachedLimits.mtime = fi.ModTime()
	cachedLimits.v = limits{FiveHour: win(u.FiveHour), SevenDay: win(u.SevenDay), UpdatedAt: doc.Cached.FetchedAtMs}
	return cachedLimits.v
}

// statusLimitStore：状态栏报上来的额度。额度是整个账号的，哪个会话报的都算，留最新的；
// 落盘到 $RCWEB_STATE_DIR/limits.json，rcweb 重启后、还没有 claude 刷新状态栏之前也有得看
type statusLimitStore struct {
	mu   sync.Mutex
	path string
	v    limits
}

func newStatusLimitStore(dir string) *statusLimitStore {
	st := &statusLimitStore{path: filepath.Join(dir, "limits.json")}
	if data, err := os.ReadFile(st.path); err == nil {
		_ = json.Unmarshal(data, &st.v)
	}
	return st
}

// statusLineLimits：状态栏 JSON 里的 rate_limits。used_percentage 是 0–100，resets_at 是 unix 秒；
// 会话第一次 API 响应之前没有这个字段，某个窗口过了重置时间 Claude Code 会把它删掉
type statusLineLimits struct {
	FiveHour *statusLineWindow `json:"five_hour"`
	SevenDay *statusLineWindow `json:"seven_day"`
}

type statusLineWindow struct {
	Used     *float64 `json:"used_percentage"`
	ResetsAt *float64 `json:"resets_at"`
}

// update 记下一份。只换报上来了的窗口：缺了的不当 0，留着上一份（过了重置时间 handleLimits 会当 0%）
//
// 额度是整个账号的，但十几个会话会同时报，而每个会话手里的 rate_limits 是它上一次 API 响应时的
// 快照：空闲会话冻在几小时前的老值上，状态栏每 10 秒照样刷一次、照样把那个老值报过来。
// 谁最后报的就算谁的话，7d 会在 38%~92% 之间乱跳（14 个会话同时跑时实测）。
// 同一个窗口（resetsAt 相同）里用量只增不减，所以报得比手里这份低的一律当陈快照丢掉、只认更大的；
// resetsAt 往后挪了才是新窗口开始，从它重新计——这时百分比掉下来是对的。
func (st *statusLimitStore) update(rl *statusLineLimits) {
	if st == nil || rl == nil {
		return
	}
	// 返回：这个窗口该留的值、数变没变（变了才写盘）、手里这份有没有被这次上报确认过。
	// 前端靠 UpdatedAt 提示「X 前的数据」，陈快照不算确认，不能让它把时间刷新了
	win := func(old *limitWindow, w *statusLineWindow) (*limitWindow, bool, bool) {
		if w == nil || w.Used == nil {
			return old, false, false
		}
		nw := &limitWindow{Pct: *w.Used}
		if w.ResetsAt != nil {
			nw.ResetsAt = int64(*w.ResetsAt * 1000)
		}
		if old == nil {
			return nw, true, true
		}
		switch {
		case nw.ResetsAt == 0 || old.ResetsAt == 0:
			// 有一边不知道什么时候重置，退化成取大的；已知的 resetsAt 别丢
			if nw.Pct < old.Pct {
				return old, false, false
			}
			if nw.ResetsAt == 0 {
				nw.ResetsAt = old.ResetsAt
			}
		case nw.ResetsAt > old.ResetsAt: // 新窗口开始了，以它为基准
		case nw.ResetsAt < old.ResetsAt:
			return old, false, false // 已经重置过的那个旧窗口，陈快照
		case nw.Pct < old.Pct:
			return old, false, false // 同一个窗口里用量不会退，是别的会话的陈快照
		}
		if *old == *nw {
			return old, false, true // 报的就是手里这份：不用写盘，但算确认过
		}
		return nw, true, true
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	five, c1, k1 := win(st.v.FiveHour, rl.FiveHour)
	seven, c2, k2 := win(st.v.SevenDay, rl.SevenDay)
	if !k1 && !k2 {
		return // 一个窗口都没报、或者报上来的全是陈快照：值和时间都不动
	}
	// 窗口换成新指针、旧的不改：get 交出去的指针别人还在读
	st.v = limits{FiveHour: five, SevenDay: seven, UpdatedAt: time.Now().UnixMilli()}
	if !c1 && !c2 {
		return // 每个 claude 每 10 秒报一次，数没变就不写盘
	}
	data, _ := json.Marshal(st.v)
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		_ = os.Rename(tmp, st.path)
	}
}

func (st *statusLimitStore) get() limits {
	if st == nil {
		return limits{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.v
}

func (s *Server) handleLimits(w http.ResponseWriter, r *http.Request) {
	v := s.claudeJSONLimits()
	// 状态栏的更新就用它，它缺的窗口拿 ~/.claude.json 的补上
	if sl := s.limits.get(); sl.UpdatedAt > v.UpdatedAt {
		if sl.FiveHour == nil {
			sl.FiveHour = v.FiveHour
		}
		if sl.SevenDay == nil {
			sl.SevenDay = v.SevenDay
		}
		v = sl
	}
	// 拷一份再改：v 里的指针指向缓存，别动缓存本身
	now := time.Now().UnixMilli()
	fresh := func(win *limitWindow) *limitWindow {
		if win == nil {
			return nil
		}
		cp := *win
		if cp.ResetsAt > 0 && cp.ResetsAt < now {
			cp.Pct, cp.ResetsAt = 0, 0 // 已经重置过了
		}
		return &cp
	}
	v.FiveHour, v.SevenDay = fresh(v.FiveHour), fresh(v.SevenDay)
	writeJSON(w, v)
}
