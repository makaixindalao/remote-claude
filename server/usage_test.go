package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ~/.claude.json 的 utilization 里混着列表和别的对象，不能因为它们整个解析失败
func TestClaudeJSONLimits(t *testing.T) {
	home := t.TempDir()
	doc := `{"cachedUsageUtilization":{"fetchedAtMs":1790216424573,"utilization":{
		"five_hour":{"utilization":8,"resets_at":"2026-09-24T04:29:59.538739+00:00"},
		"seven_day":{"utilization":0,"resets_at":"2026-10-01T01:59:59.538765+00:00"},
		"seven_day_opus":null,
		"extra_usage":{"is_enabled":false,"utilization":null},
		"limits":[{"kind":"session","percent":8}]}}}`
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &Config{ClaudeDir: filepath.Join(home, ".claude")}}
	got := s.claudeJSONLimits()
	if got.FiveHour == nil || got.FiveHour.Pct != 8 || got.FiveHour.ResetsAt != 1790224199538 {
		t.Fatalf("five_hour = %+v", got.FiveHour)
	}
	if got.SevenDay == nil || got.SevenDay.Pct != 0 {
		t.Fatalf("seven_day = %+v", got.SevenDay)
	}
	if got.UpdatedAt != 1790216424573 {
		t.Fatalf("updatedAt = %d", got.UpdatedAt)
	}
}

// 状态栏 JSON 里的 rate_limits（zhima-statusline 显示的那份）：记下、缺了的窗口留着上一份、落盘、重启读回来
func TestStatusLineLimits(t *testing.T) {
	s := hookServer(t, "127.0.0.1:7681")
	s.cfg.ClaudeDir = filepath.Join(t.TempDir(), ".claude") // 旁边没有 .claude.json
	s.limits = newStatusLimitStore(stateDir())
	report := func(body string) {
		r := httptest.NewRequest("POST", "/api/hook?a=claude&t=cc-x&e=StatusLine", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set(hookHeaderName, s.hookToken)
		rec := httptest.NewRecorder()
		s.handleHook(rec, r)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("hook: %d", rec.Code)
		}
	}
	get := func() limits {
		rec := httptest.NewRecorder()
		s.handleLimits(rec, httptest.NewRequest("GET", "/api/limits", nil))
		var v limits
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := get(); v.FiveHour != nil || v.SevenDay != nil {
		t.Fatalf("还没报过就不该有: %+v", v)
	}
	later := time.Now().Add(3 * time.Hour).Unix()
	week := time.Now().Add(4 * 24 * time.Hour).Unix()
	// 没有 model 的也收（额度和是哪个会话无关）
	report(`{"rate_limits":{"five_hour":{"used_percentage":15.5,"resets_at":` + itoa(later) + `},"seven_day":{"used_percentage":71,"resets_at":` + itoa(week) + `}}}`)
	v := get()
	if v.FiveHour == nil || v.FiveHour.Pct != 15.5 || v.FiveHour.ResetsAt != later*1000 {
		t.Fatalf("five_hour = %+v", v.FiveHour)
	}
	if v.SevenDay == nil || v.SevenDay.Pct != 71 || v.UpdatedAt == 0 {
		t.Fatalf("seven_day = %+v / %d", v.SevenDay, v.UpdatedAt)
	}
	// 会话第一次 API 响应之前没有 rate_limits；5h 窗口刚重置被删掉了；used_percentage 是 null —— 都不动上一份
	report(`{"model":{"id":"claude-opus-5-5"}}`)
	report(`{"rate_limits":{"seven_day":{"used_percentage":72,"resets_at":` + itoa(week) + `}}}`)
	report(`{"rate_limits":{"five_hour":{"used_percentage":null}}}`)
	if v = get(); v.FiveHour == nil || v.FiveHour.Pct != 15.5 || v.SevenDay.Pct != 72 {
		t.Fatalf("缺了的窗口要留着: %+v %+v", v.FiveHour, v.SevenDay)
	}
	// 重启：从 limits.json 读回来
	s.limits = newStatusLimitStore(stateDir())
	if v = get(); v.FiveHour == nil || v.FiveHour.Pct != 15.5 || v.SevenDay == nil || v.SevenDay.Pct != 72 {
		t.Fatalf("重启后: %+v %+v", v.FiveHour, v.SevenDay)
	}
	// 过了重置时间就当 0%。换个空 store 再报：接在上面那份还没过期的 5h 后面的话，
	// 这份过期窗口会被当成陈快照丢掉（见 TestStatusLineLimitsStale）
	s.limits = newStatusLimitStore(t.TempDir())
	report(`{"rate_limits":{"five_hour":{"used_percentage":90,"resets_at":` + itoa(time.Now().Add(-time.Minute).Unix()) + `}}}`)
	if v = get(); v.FiveHour.Pct != 0 || v.FiveHour.ResetsAt != 0 {
		t.Fatalf("过期的窗口: %+v", v.FiveHour)
	}
}

// 一个账号的额度被十几个会话同时报，空闲会话手里是几小时前的陈快照：
// 同一个窗口里报得低的要丢掉，别让 7d 在 38%~92% 之间乱跳
func TestStatusLineLimitsStale(t *testing.T) {
	s := hookServer(t, "127.0.0.1:7681")
	s.cfg.ClaudeDir = filepath.Join(t.TempDir(), ".claude") // 旁边没有 .claude.json
	s.limits = newStatusLimitStore(stateDir())
	report := func(pct string, resetsAt int64) {
		t.Helper()
		body := `{"rate_limits":{"seven_day":{"used_percentage":` + pct + `,"resets_at":` + itoa(resetsAt) + `}}}`
		r := httptest.NewRequest("POST", "/api/hook?a=claude&t=cc-x&e=StatusLine", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set(hookHeaderName, s.hookToken)
		rec := httptest.NewRecorder()
		s.handleHook(rec, r)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("hook: %d", rec.Code)
		}
	}
	pct := func() float64 {
		t.Helper()
		if w := s.limits.get().SevenDay; w != nil {
			return w.Pct
		}
		return -1
	}
	week := time.Now().Add(4 * 24 * time.Hour).Unix()
	report("92", week)
	report("38", week) // 跑了十几个小时、一直空闲的那个会话
	report("90", week)
	if pct() != 92 {
		t.Fatalf("陈快照不该顶掉手里的: %v", pct())
	}
	report("93", week) // 真涨了
	if pct() != 93 {
		t.Fatalf("涨了要跟上: %v", pct())
	}
	// 陈快照不刷新 updatedAt（前端靠它提示「X 前的数据」）；报的和手里一样算确认过，要刷新
	s.limits.v.UpdatedAt = 1
	report("38", week)
	if s.limits.get().UpdatedAt != 1 {
		t.Fatal("陈快照不该刷新 updatedAt")
	}
	report("93", week)
	if s.limits.get().UpdatedAt == 1 {
		t.Fatal("确认了手里这份就该刷新 updatedAt")
	}
	// 窗口重置：resetsAt 往后挪了就从新窗口重新计，百分比掉下来是对的
	next := time.Now().Add(11 * 24 * time.Hour).Unix()
	report("4", next)
	if pct() != 4 {
		t.Fatalf("新窗口要从头计: %v", pct())
	}
	report("93", week) // 还冻在旧窗口的会话继续报，不能把新窗口顶回去
	if pct() != 4 {
		t.Fatalf("旧窗口的陈快照: %v", pct())
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
