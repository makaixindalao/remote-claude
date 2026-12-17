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
		if w := s.limits.get("").SevenDay; w != nil {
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
	l := s.limits.v[""]
	l.UpdatedAt = 1
	s.limits.v[""] = l
	report("38", week)
	if s.limits.get("").UpdatedAt != 1 {
		t.Fatal("陈快照不该刷新 updatedAt")
	}
	report("93", week)
	if s.limits.get("").UpdatedAt == 1 {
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
	// 同窗口内 resetsAt 有 ±1~30 秒抖动：不能把空闲会话的低值当成新窗口覆盖高值
	report("85", next)
	report("32", next+3) // 只漂移了 3 秒，还是同一个窗口，低值是陈快照
	if pct() != 85 {
		t.Fatalf("resetsAt 轻微抖动不该把陈快照当新窗口: %v", pct())
	}
	report("32", next-3)
	if pct() != 85 {
		t.Fatalf("resetsAt 负向轻微抖动不该覆盖: %v", pct())
	}
}

// newerLimits 按窗口分别合并，不会因为 5h 刚确认过就把另一来源更新的 7d 盖掉
func TestNewerLimitsPerWindow(t *testing.T) {
	now := time.Now().UnixMilli()
	r5 := now + int64(3*time.Hour/time.Millisecond)
	r7 := now + int64(4*24*time.Hour/time.Millisecond)
	r7New := now + int64(11*24*time.Hour/time.Millisecond)
	// a 来自 statusLine（UpdatedAt 更新，因为刚确认了 5h，但 7d 停在旧值 40%）
	a := limits{
		FiveHour:  &limitWindow{Pct: 22, ResetsAt: r5},
		SevenDay:  &limitWindow{Pct: 40, ResetsAt: r7},
		UpdatedAt: now,
	}
	// b 来自 reclaude usage.json（UpdatedAt 略早，但 7d 是同窗口更高的 68% 且带 opus 细分）
	b := limits{
		FiveHour:     &limitWindow{Pct: 18, ResetsAt: r5},
		SevenDay:     &limitWindow{Pct: 68, ResetsAt: r7 + 2000},
		SevenDayOpus: &limitWindow{Pct: 51, ResetsAt: r7},
		UpdatedAt:    now - 5000,
	}
	got := newerLimits(a, b)
	if got.FiveHour.Pct != 22 || got.SevenDay.Pct != 68 || got.SevenDayOpus == nil || got.SevenDayOpus.Pct != 51 {
		t.Fatalf("按窗口合并同窗口高值: %+v", got)
	}
	// b 的 7d 已经进入新窗口（resetsAt 延后一周，pct 归低），即使 UpdatedAt 更旧也应采用新窗口
	b.SevenDay = &limitWindow{Pct: 3, ResetsAt: r7New}
	got = newerLimits(a, b)
	if got.SevenDay.Pct != 3 || got.SevenDay.ResetsAt != r7New {
		t.Fatalf("按窗口合并新窗口: %+v", got.SevenDay)
	}
}

// extra_usage 解析与 /api/limits 返回服务端当前时间 now（供前端对表）
func TestExtraUsageAndServerNow(t *testing.T) {
	home := t.TempDir()
	doc := `{"cachedUsageUtilization":{"fetchedAtMs":1790216424573,"utilization":{
		"five_hour":{"utilization":12,"resets_at":null},
		"extra_usage":{"is_enabled":true,"utilization":35.5,"used_credits":1775,"monthly_limit":5000}}}}`
	must(t, os.WriteFile(filepath.Join(home, ".claude.json"), []byte(doc), 0o600))
	s := &Server{cfg: &Config{ClaudeDir: filepath.Join(home, ".claude")}}
	rec := httptest.NewRecorder()
	s.handleLimits(rec, httptest.NewRequest("GET", "/api/limits", nil))
	var v limits
	must(t, json.Unmarshal(rec.Body.Bytes(), &v))
	if v.Now <= 0 {
		t.Fatalf("应返回服务端当前时间 now: %+v", v)
	}
	if v.Extra == nil || !v.Extra.Enabled || v.Extra.Pct == nil || *v.Extra.Pct != 35.5 || v.Extra.UsedCredits == nil || *v.Extra.UsedCredits != 1775 {
		t.Fatalf("extra_usage 解析不对: %+v", v.Extra)
	}
}

// 开着 reclaude 时额度按绑定（组织）分开记：切到额度刚重置的新组织以后，还开着的老对话报的旧组织 100%
// 不能顶掉新组织的数，新组织窗口重置得比旧组织早也不能被当成陈快照（2026-12-11 macs 换组织后 7d 一直显示 99%）
func TestLimitsPerBinding(t *testing.T) {
	s := hookServer(t, "127.0.0.1:7681")
	home := t.TempDir()
	t.Setenv("HOME", home)
	s.cfg.ClaudeDir = filepath.Join(home, ".claude")
	s.settings = newSettingsStore(t.TempDir())
	must(t, s.settings.update(func(v *Settings) { v.UseReclaude = true }))
	s.limits = newStatusLimitStore(stateDir())
	rec := filepath.Join(home, ".rec", "claude")
	for _, id := range []string{"10002", "10001"} {
		must(t, os.MkdirAll(filepath.Join(rec, "accounts", id, "config"), 0o700))
	}
	writeFiles(t, rec, map[string]string{"current": "10002\n"})
	report := func(binding string, pct float64, resetsAt int64) {
		t.Helper()
		body := `{"transcript_path":"` + filepath.Join(rec, "accounts", binding, "config", "projects", "-p", "x.jsonl") +
			`","rate_limits":{"seven_day":{"used_percentage":` + strconv.FormatFloat(pct, 'f', -1, 64) + `,"resets_at":` + itoa(resetsAt) + `}}}`
		r := httptest.NewRequest("POST", "/api/hook?a=claude&t=cc-x&e=StatusLine", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set(hookHeaderName, s.hookToken)
		rec := httptest.NewRecorder()
		s.handleHook(rec, r)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("hook: %d", rec.Code)
		}
	}
	seven := func() float64 {
		t.Helper()
		rec := httptest.NewRecorder()
		s.handleLimits(rec, httptest.NewRequest("GET", "/api/limits", nil))
		var v limits
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		if v.SevenDay == nil {
			return -1
		}
		return v.SevenDay.Pct
	}
	oldReset := time.Now().Add(4 * 24 * time.Hour).Unix()
	newReset := time.Now().Add(3 * 24 * time.Hour).Unix() // 新组织的窗口比旧的早重置
	report("10002", 99, oldReset)
	if got := seven(); got != 99 {
		t.Fatalf("旧组织: %v", got)
	}

	// 切组织：还没有新组织的状态栏上报时，用 reclaude 刚给新绑定抓的 usage.json
	writeFiles(t, rec, map[string]string{
		"current": "10001\n",
		"accounts/10001/usage.json": `{"fetched_at_ms":` + itoa(time.Now().UnixMilli()) + `,"usage":{"five_hour":{"utilization":0,"resets_at":null},` +
			`"seven_day":{"utilization":1,"resets_at":"` + time.Unix(newReset, 0).UTC().Format(time.RFC3339Nano) + `"},"limits":[{"kind":"session"}]}}`,
	})
	if got := seven(); got != 1 {
		t.Fatalf("切过去以后该显示新组织的: %v", got)
	}
	// 老对话接着报旧组织的，新对话报新组织的：各记各的，页面上只看当前绑定
	time.Sleep(2 * time.Millisecond) // 状态栏这份要比 usage.json 新
	report("10001", 2, newReset)
	report("10002", 100, oldReset)
	if got := seven(); got != 2 {
		t.Fatalf("老对话报的旧组织额度不该顶掉新组织的: %v", got)
	}
	if got := s.limits.get("10002").SevenDay.Pct; got != 100 {
		t.Fatalf("旧组织那份: %v", got)
	}
	// 落盘、重启读回来
	s.limits = newStatusLimitStore(stateDir())
	if s.limits.get("10001").SevenDay.Pct != 2 || s.limits.get("10002").SevenDay.Pct != 100 {
		t.Fatalf("重启后: %+v", s.limits.v)
	}
	// 以前不分账号的 limits.json：读不出来就从空的记起，不能把那份当成哪个绑定的
	must(t, os.WriteFile(filepath.Join(stateDir(), "limits.json"), []byte(`{"sevenDay":{"pct":99,"resetsAt":1},"updatedAt":1}`), 0o600))
	if st := newStatusLimitStore(stateDir()); len(st.v) != 0 {
		t.Fatalf("旧格式: %+v", st.v)
	}
}

func TestBindingOf(t *testing.T) {
	for in, want := range map[string]string{
		"/Users/a/.rec/claude/accounts/10001/config/projects/-p/x.jsonl":   "10001",
		"/Users/a/.rec/claude/accounts/10001/config":                       "10001",
		"/Users/a/.rec/claude/accounts/org-200/config/projects/-p/x.jsonl": "org-200",
		"/Users/a/.rec/claude/accounts/org-/config":                        "",
		"/Users/a/.claude/projects/-p/x.jsonl":                             "",
		"/Users/a/.rec/claude/accounts/10001/configx/projects":             "",
		"": "",
	} {
		if got := bindingOf(in); got != want {
			t.Errorf("bindingOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
