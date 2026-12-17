package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// 5 小时 / 7 天额度，照 zhima-statusline 的原则：不为这个发任何网络请求，只读现成的数据。几个来源，用新的那份：
//   - 状态栏：claude 每次刷新状态栏都把 rate_limits 喂给状态栏命令，zhima-statusline 显示的就是它。
//     rcweb 起的 claude 的状态栏先经过 rcweb（hooks.go statusLineTap），这里记下最新一份（statusLimitStore）
//   - 开着 reclaude 时，它的后台服务给当前绑定抓的额度：~/.rec/claude/accounts/<绑定>/usage.json
//     （和 ~/.claude.json 一样的 utilization / resets_at，fetched_at_ms 是抓取时间）。切完组织马上就有
//   - Claude Code 以前缓存在 ~/.claude.json 的 cachedUsageUtilization（utilization 是百分比，
//     resets_at 是 ISO 时间，fetchedAtMs 是抓取时间）。2.1.29x 已经不写了，留着兼容
// 都没有时页面上就不显示
//
// 额度按账号算。开着 reclaude 时每个组织一个绑定（见 reclaude_share.go），各算各的：状态栏报上来的按
// 报的那个 claude 用的是哪个绑定分开记（transcript_path 在哪个绑定的配置目录下），页面上只显示当前绑定的。
// 不分开的话，切到额度刚重置的新组织以后，还开着的老对话照样报旧组织的 100%，新组织的又因为
// 窗口重置得比旧组织早，被当成陈快照丢掉（见 statusLimitStore.update）—— 页面上会一直停在旧组织的数上
// （2026-12-11 macs 换组织后 7d 一直显示 99%）。
//
// 窗口过了重置时间就当 0%：额度已经重新开始算了。

type limitWindow struct {
	Pct      float64 `json:"pct"`      // 0–100
	ResetsAt int64   `json:"resetsAt"` // unix 毫秒，0 = 不知道
}

type ExtraUsage struct {
	Enabled      bool     `json:"enabled"`
	Pct          *float64 `json:"pct,omitempty"`
	UsedCredits  *float64 `json:"usedCredits,omitempty"`
	MonthlyLimit *float64 `json:"monthlyLimit,omitempty"`
}

type limits struct {
	FiveHour       *limitWindow `json:"fiveHour,omitempty"`
	SevenDay       *limitWindow `json:"sevenDay,omitempty"`
	SevenDayOpus   *limitWindow `json:"sevenDayOpus,omitempty"`
	SevenDaySonnet *limitWindow `json:"sevenDaySonnet,omitempty"`
	Extra          *ExtraUsage  `json:"extra,omitempty"`
	UpdatedAt      int64        `json:"updatedAt"`     // unix 毫秒
	Now            int64        `json:"now,omitempty"` // 服务端当前时间（毫秒），供前端校准倒计时与陈旧时长
}

// resetsAt 在这个抖动范围内视为同一个窗口（不同会话/接口的重置时间戳偶有 1~2 秒误差，避免把旧快照误当成新窗口）
const resetJitterMs = 60_000

type rawExtraUsage struct {
	Enabled      bool     `json:"is_enabled"`
	Utilization  *float64 `json:"utilization"`
	UsedCredits  *float64 `json:"used_credits"`
	MonthlyLimit *float64 `json:"monthly_limit"`
}

func (e *rawExtraUsage) extra() *ExtraUsage {
	if e == nil || !e.Enabled {
		return nil
	}
	return &ExtraUsage{Enabled: true, Pct: e.Utilization, UsedCredits: e.UsedCredits, MonthlyLimit: e.MonthlyLimit}
}

// usageWindow：Claude 用量接口里一个窗口的样子（~/.claude.json 的缓存、reclaude 的 usage.json 都是它）
type usageWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    *string  `json:"resets_at"`
}

func (u *usageWindow) limit() *limitWindow {
	if u == nil || u.Utilization == nil {
		return nil
	}
	w := &limitWindow{Pct: *u.Utilization}
	if u.ResetsAt != nil {
		if t, err := time.Parse(time.RFC3339Nano, *u.ResetsAt); err == nil {
			w.ResetsAt = t.UnixMilli()
		}
	}
	return w
}

// fileLimits：从一个文件解析出来的额度，按路径和修改时间缓存（文件不小，页面隔一会儿就来要一次）
type fileLimits struct {
	mu    sync.Mutex
	path  string
	mtime time.Time
	v     limits
}

func (c *fileLimits) load(path string, parse func([]byte) limits) limits {
	fi, err := os.Stat(path)
	if err != nil {
		return limits{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if path == c.path && fi.ModTime().Equal(c.mtime) {
		return c.v
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return limits{}
	}
	c.path, c.mtime, c.v = path, fi.ModTime(), parse(data)
	return c.v
}

var claudeJSONCache, reclaudeUsageCache fileLimits

// claudeJSONLimits 读 ~/.claude.json 里 Claude Code 自己缓存的额度
func (s *Server) claudeJSONLimits() limits {
	return claudeJSONCache.load(s.claudeJSONPath(), func(data []byte) limits {
		// utilization 里还混着 limits 列表、extra_usage 之类别的形状，只按名字取这两个窗口
		var doc struct {
			Cached *struct {
				FetchedAtMs int64 `json:"fetchedAtMs"`
				Utilization struct {
					FiveHour       *usageWindow   `json:"five_hour"`
					SevenDay       *usageWindow   `json:"seven_day"`
					SevenDayOpus   *usageWindow   `json:"seven_day_opus"`
					SevenDaySonnet *usageWindow   `json:"seven_day_sonnet"`
					ExtraUsage     *rawExtraUsage `json:"extra_usage"`
				} `json:"utilization"`
			} `json:"cachedUsageUtilization"`
		}
		if json.Unmarshal(data, &doc) != nil || doc.Cached == nil {
			return limits{}
		}
		u := doc.Cached.Utilization
		return limits{
			FiveHour:       u.FiveHour.limit(),
			SevenDay:       u.SevenDay.limit(),
			SevenDayOpus:   u.SevenDayOpus.limit(),
			SevenDaySonnet: u.SevenDaySonnet.limit(),
			Extra:          u.ExtraUsage.extra(),
			UpdatedAt:      doc.Cached.FetchedAtMs,
		}
	})
}

// reclaudeUsageLimits 读 reclaude 给当前绑定抓的额度（没开 reclaude 就没有）
func (s *Server) reclaudeUsageLimits() limits {
	dir, ok := s.reclaudeConfigDir()
	if !ok {
		return limits{}
	}
	return reclaudeUsageCache.load(filepath.Join(filepath.Dir(dir), "usage.json"), func(data []byte) limits {
		var doc struct {
			FetchedAtMs int64 `json:"fetched_at_ms"`
			Usage       *struct {
				FiveHour       *usageWindow   `json:"five_hour"`
				SevenDay       *usageWindow   `json:"seven_day"`
				SevenDayOpus   *usageWindow   `json:"seven_day_opus"`
				SevenDaySonnet *usageWindow   `json:"seven_day_sonnet"`
				ExtraUsage     *rawExtraUsage `json:"extra_usage"`
			} `json:"usage"`
		}
		if json.Unmarshal(data, &doc) != nil || doc.Usage == nil {
			return limits{}
		}
		return limits{
			FiveHour:       doc.Usage.FiveHour.limit(),
			SevenDay:       doc.Usage.SevenDay.limit(),
			SevenDayOpus:   doc.Usage.SevenDayOpus.limit(),
			SevenDaySonnet: doc.Usage.SevenDaySonnet.limit(),
			Extra:          doc.Usage.ExtraUsage.extra(),
			UpdatedAt:      doc.FetchedAtMs,
		}
	})
}

var bindingPathRe = regexp.MustCompile(`/\.rec/claude/accounts/([0-9]+|org-[0-9]+)/config(?:/|$)`)

// bindingOf：路径在哪个 reclaude 绑定的配置目录下（绑定的目录名：设备编号，v1.10 起是 org-<组织编号>）；不在任何绑定下是空
func bindingOf(path string) string {
	if m := bindingPathRe.FindStringSubmatch(path); m != nil {
		return m[1]
	}
	return ""
}

// limitsKey：页面上该显示哪份额度。开着 reclaude 时是当前绑定，否则空（状态栏报上来时 transcript_path 不在绑定下的也记在空名下）
func (s *Server) limitsKey() string {
	if dir, ok := s.reclaudeConfigDir(); ok {
		return bindingOf(dir)
	}
	return ""
}

// statusLimitStore：状态栏报上来的额度，按账号（limitsKey，开着 reclaude 时是绑定编号）各记一份。
// 一个账号的额度是整个账号的，哪个会话报的都算，留最新的；
// 落盘到 $RCWEB_STATE_DIR/limits.json，rcweb 重启后、还没有 claude 刷新状态栏之前也有得看
type statusLimitStore struct {
	mu   sync.Mutex
	path string
	v    map[string]limits
}

// limits.json 的样子。以前是不分账号的一份（顶层就是 fiveHour / sevenDay），读不出 bindings 就从空的记起
type limitsFile struct {
	Bindings map[string]limits `json:"bindings"`
}

func newStatusLimitStore(dir string) *statusLimitStore {
	st := &statusLimitStore{path: filepath.Join(dir, "limits.json"), v: map[string]limits{}}
	var f limitsFile
	if data, err := os.ReadFile(st.path); err == nil && json.Unmarshal(data, &f) == nil && f.Bindings != nil {
		st.v = f.Bindings
	}
	return st
}

// statusLineLimits：状态栏 JSON 里的 rate_limits。used_percentage 是 0–100，resets_at 是 unix 秒；
// 会话第一次 API 响应之前没有这个字段，某个窗口过了重置时间 Claude Code 会把它删掉
type statusLineLimits struct {
	FiveHour       *statusLineWindow `json:"five_hour"`
	SevenDay       *statusLineWindow `json:"seven_day"`
	SevenDayOpus   *statusLineWindow `json:"seven_day_opus"`
	SevenDaySonnet *statusLineWindow `json:"seven_day_sonnet"`
}

type statusLineWindow struct {
	Used     *float64 `json:"used_percentage"`
	ResetsAt *float64 `json:"resets_at"`
}

// update 记下 key 这个账号的一份。只换报上来了的窗口：缺了的不当 0，留着上一份（过了重置时间 handleLimits 会当 0%）
//
// 额度是整个账号的，但十几个会话会同时报，而每个会话手里的 rate_limits 是它上一次 API 响应时的
// 快照：空闲会话冻在几小时前的老值上，状态栏每 10 秒照样刷一次、照样把那个老值报过来。
// 谁最后报的就算谁的话，7d 会在 38%~92% 之间乱跳（14 个会话同时跑时实测）。
// 同一个窗口（resetsAt 相同）里用量只增不减，所以报得比手里这份低的一律当陈快照丢掉、只认更大的；
// resetsAt 往后挪了才是新窗口开始，从它重新计——这时百分比掉下来是对的。
func (st *statusLimitStore) update(key string, rl *statusLineLimits) {
	if st == nil || rl == nil {
		return
	}
	now := time.Now().UnixMilli()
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
		// 旧窗口已经过了重置时间，且新报上来的不是更早的过期快照：以新的为准
		if old.ResetsAt > 0 && old.ResetsAt <= now && (nw.ResetsAt == 0 || nw.ResetsAt > now) {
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
		case nw.ResetsAt > old.ResetsAt+resetJitterMs: // 新窗口开始了，以它为基准
		case nw.ResetsAt+resetJitterMs < old.ResetsAt:
			return old, false, false // 已经重置过的那个旧窗口，陈快照
		case nw.Pct < old.Pct:
			return old, false, false // 同一个窗口（允许 ±60s 抖动）里用量不会退，是别的会话的陈快照
		case nw.Pct == old.Pct:
			return old, false, true // 同窗口同百分比（即使 resetsAt 差了几秒）：不用写盘，但算确认过
		}
		if *old == *nw {
			return old, false, true // 报的就是手里这份：不用写盘，但算确认过
		}
		return nw, true, true
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	cur := st.v[key]
	five, c1, k1 := win(cur.FiveHour, rl.FiveHour)
	seven, c2, k2 := win(cur.SevenDay, rl.SevenDay)
	opus, c3, k3 := win(cur.SevenDayOpus, rl.SevenDayOpus)
	sonnet, c4, k4 := win(cur.SevenDaySonnet, rl.SevenDaySonnet)
	if !k1 && !k2 && !k3 && !k4 {
		return // 一个窗口都没报、或者报上来的全是陈快照：值和时间都不动
	}
	// 窗口换成新指针、旧的不改：get 交出去的指针别人还在读
	st.v[key] = limits{FiveHour: five, SevenDay: seven, SevenDayOpus: opus, SevenDaySonnet: sonnet, UpdatedAt: now}
	if !c1 && !c2 && !c3 && !c4 {
		return // 每个 claude 每 10 秒报一次，数没变就不写盘
	}
	data, _ := json.Marshal(limitsFile{Bindings: st.v})
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		_ = os.Rename(tmp, st.path)
	}
}

func (st *statusLimitStore) get(key string) limits {
	if st == nil {
		return limits{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.v[key]
}

// newerLimits：按窗口分别合并两份同一账号的数据。
// 新窗口（resetsAt 更晚，超过抖动容忍）优先；同一窗口里用量只增不减，取更大的；其余按 UpdatedAt 新的那份。
// 避免某个空闲会话刷新了 5h 的 UpdatedAt，却把 reclaude usage.json 里更新的 7d 盖掉
func newerLimits(a, b limits) limits {
	aNewer := a.UpdatedAt >= b.UpdatedAt
	pick := func(wa, wb *limitWindow) *limitWindow {
		switch {
		case wa == nil:
			return wb
		case wb == nil:
			return wa
		case wa.ResetsAt > 0 && wb.ResetsAt > 0:
			if wa.ResetsAt > wb.ResetsAt+resetJitterMs {
				return wa
			}
			if wb.ResetsAt > wa.ResetsAt+resetJitterMs {
				return wb
			}
			if wa.Pct > wb.Pct {
				return wa
			}
			if wb.Pct > wa.Pct {
				return wb
			}
		}
		if aNewer {
			return wa
		}
		return wb
	}
	extra := a.Extra
	if !aNewer && b.Extra != nil || extra == nil {
		extra = b.Extra
	}
	return limits{
		FiveHour:       pick(a.FiveHour, b.FiveHour),
		SevenDay:       pick(a.SevenDay, b.SevenDay),
		SevenDayOpus:   pick(a.SevenDayOpus, b.SevenDayOpus),
		SevenDaySonnet: pick(a.SevenDaySonnet, b.SevenDaySonnet),
		Extra:          extra,
		UpdatedAt:      max(a.UpdatedAt, b.UpdatedAt),
	}
}

func (s *Server) handleLimits(w http.ResponseWriter, r *http.Request) {
	v := newerLimits(s.claudeJSONLimits(), s.reclaudeUsageLimits())
	v = newerLimits(v, s.limits.get(s.limitsKey()))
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
	v.SevenDayOpus, v.SevenDaySonnet = fresh(v.SevenDayOpus), fresh(v.SevenDaySonnet)
	v.Now = now
	writeJSON(w, v)
}
