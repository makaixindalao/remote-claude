package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 下面几段输出是照 reclaude v1.4.0 实际打印的抄的
func TestParseOrgs(t *testing.T) {
	out := "Available organizations:\n" +
		"* 4216\tme@example.com\tpersonal\tme@example.com\n" +
		"  1694\tSystem Carpool 20260507-030824\tteam\tboss@example.com\n" +
		"Switch organization: reclaude org use <org_id>\n"
	got := parseOrgs(out)
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if o := got[0]; o.ID != "4216" || !o.Current || o.Type != "personal" || o.Email != "me@example.com" {
		t.Fatalf("org0 = %+v", o)
	}
	if o := got[1]; o.ID != "1694" || o.Current || o.Name != "System Carpool 20260507-030824" || o.Type != "team" {
		t.Fatalf("org1 = %+v", o)
	}
}

// v1.5.2 多了最后一列：在这台机器上绑定了没有
func TestParseOrgsBound(t *testing.T) {
	out := "Available organizations:\n" +
		"* 4216\tme@example.com\tpersonal\tme@example.com\tbound\n" +
		"  1107\tSystem Carpool 20260505-004923\tteam\tboss@example.com\tnot bound\n" +
		"  58540\t2\tteam\tno account assigned\tnot bound\n" +
		"Switch organization: reclaude org use <org_id>\n"
	got := parseOrgs(out)
	if len(got) != 3 {
		t.Fatalf("got %+v", got)
	}
	if o := got[0]; o.Bound == nil || !*o.Bound || o.Email != "me@example.com" {
		t.Fatalf("org0 = %+v", o)
	}
	if o := got[1]; o.Bound == nil || *o.Bound || o.Email != "boss@example.com" {
		t.Fatalf("org1 = %+v", o)
	}
	// 老版本没有这一列：不知道，不当成没绑定
	if o := parseOrgs("* 4216\tme\tpersonal\tme@example.com\n"); len(o) != 1 || o[0].Bound != nil {
		t.Fatalf("old = %+v", o)
	}
}

// v1.8.12：列间改成空格对齐，倒数第二列多了 7 天用量
func TestParseOrgsAligned(t *testing.T) {
	out := "Available organizations:\n" +
		"* 100     me@example.com    personal  me@example.com               7d 1%    bound\n" +
		"  26265   System Carpool X  team      boss@example.com             7d 27%   not bound\n" +
		"  59215   aqiu2             team      x@example.com                7d 100%  bound\n" +
		"  274610  aqiu3             team      no account assigned          7d -     not bound\n" +
		"Switch organization: reclaude org use <org_id>\n"
	got := parseOrgs(out)
	if len(got) != 4 {
		t.Fatalf("got %+v", got)
	}
	if o := got[0]; o.ID != "100" || !o.Current || o.Name != "me@example.com" || o.Type != "personal" || o.Email != "me@example.com" || o.Usage != "7d 1%" || o.Bound == nil || !*o.Bound {
		t.Fatalf("org0 = %+v", o)
	}
	if o := got[1]; o.ID != "26265" || o.Current || o.Name != "System Carpool X" || o.Type != "team" || o.Usage != "7d 27%" || o.Bound == nil || *o.Bound {
		t.Fatalf("org1 = %+v", o)
	}
	if o := got[3]; o.ID != "274610" || o.Email != "no account assigned" || o.Usage != "7d -" || *o.Bound {
		t.Fatalf("org3 = %+v", o)
	}
}

// 照 v1.8.12 `reclaude status --check --json` 实际输出删减的（换掉了邮箱）
const statusJSONSample = `{
  "schema_version": 1,
  "checked": true,
  "global": {
    "version": "v1.8.12",
    "daemon": {
      "status": {"state": "reachable"},
      "recorded_running": true,
      "pid": 1887,
      "version": "v1.8.12",
      "port": 57652,
      "started_at_ms": 1796808053227
    },
    "capture": {"enabled": false, "exchanges": 0}
  },
  "claude": {
    "bindings": [{"device_id": 10001, "org_id": 100, "org_name": "me@example.com"}],
    "current": {"device_id": 10001, "org_id": 100, "org_name": "me@example.com"},
    "login": {"state": "valid"},
    "gateway_url": "https://www.reclaude.ai",
    "gateway": {"state": "reachable"},
    "recorded_gateway": {"url": "https://la.route.reclaude.ai", "healthy": true, "last_check_at_ms": 1796981035861},
    "cli": {"state": "present", "path": "/Users/me/.local/bin/claude", "version": "2.1.345"}
  },
  "chatgpt": {"bindings": [], "login": {"state": "missing"}}
}`

func TestParseStatusJSON(t *testing.T) {
	st, raw, ok := parseStatusJSON(statusJSONSample)
	if !ok {
		t.Fatal("没认出来")
	}
	get := func(list []kv, k string) string {
		for _, x := range list {
			if x.Key == k {
				return x.Value
			}
		}
		return "<none>"
	}
	want := map[string]string{
		"daemon_running": "true", "daemon_reachable": "true", "daemon_version": "v1.8.12",
		"login": "valid", "org": "me@example.com (#100)",
		// auto 模式下 daemon 自己选的那条，不是配置里兜底的 www
		"gateway_url": "https://la.route.reclaude.ai", "gateway_healthy": "true",
		"claude_path": "/Users/me/.local/bin/claude",
	}
	for k, v := range want {
		if got := get(st, k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if get(st, "daemon_started_at") == "<none>" {
		t.Error("没有 daemon_started_at")
	}
	if raw[0] != (kv{"schema_version", "1"}) || get(raw, "global.daemon.pid") != "1887" ||
		get(raw, "claude.bindings.0.org_id") != "100" || get(raw, "global.capture.enabled") != "false" {
		t.Errorf("raw = %+v", raw)
	}

	// 没带 --check 的快照、daemon 没在跑：不说连得上连不上，网关看配置的
	snap := strings.NewReplacer(`"reachable"`, `"unverified"`, `"recorded_running": true`, `"recorded_running": false`).Replace(statusJSONSample)
	st, _, _ = parseStatusJSON(snap)
	if get(st, "daemon_running") != "false" || get(st, "daemon_reachable") != "<none>" ||
		get(st, "gateway_url") != "https://www.reclaude.ai" || get(st, "gateway_healthy") != "<none>" {
		t.Errorf("snapshot = %+v", st)
	}
	// daemon 记着在跑但连不上
	down := strings.Replace(statusJSONSample, `"status": {"state": "reachable"}`, `"status": {"state": "unreachable"}`, 1)
	st, _, _ = parseStatusJSON(down)
	if get(st, "daemon_running") != "true" || get(st, "daemon_reachable") != "false" {
		t.Errorf("down = %+v", st)
	}
	// 老版本的 key: value 输出不是 JSON
	if _, _, ok := parseStatusJSON("daemon_running: true\n"); ok {
		t.Error("老输出不该当成 JSON")
	}
}

func TestReclaudeHint(t *testing.T) {
	use := "reclaude org use: organization 1107 is not bound on this machine yet; run reclaude org bind 1107 first"
	if got := reclaudeHint(use); !strings.Contains(got, "绑定") {
		t.Fatalf("got %q", got)
	}
	postponed := "reclaude: Claude Code or the Claude desktop app is still running (pid 1 (claude), …+3), so the multi-account layout migration is postponed; quit all of them and run reclaude once more to finish it\n"
	if got := reclaudeNoise.ReplaceAllString(postponed+"Syncing config…\n"+use, ""); got != use {
		t.Fatalf("noise left: %q", got)
	}
}

// reclaude 整理过目录后，它起的 claude 读写 ~/.rec/claude/accounts/<当前绑定>/config
func TestReclaudeConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := t.TempDir()
	s := &Server{cfg: &Config{ClaudeDir: filepath.Join(home, ".claude")}, settings: newSettingsStore(state)}
	check := func(dir, claudeJSON string) {
		t.Helper()
		if got := s.claudeDir(); got != dir {
			t.Fatalf("claudeDir = %q，应该是 %q", got, dir)
		}
		if got := s.claudeJSONPath(); got != claudeJSON {
			t.Fatalf("claudeJSONPath = %q，应该是 %q", got, claudeJSON)
		}
	}
	plain := filepath.Join(home, ".claude")
	check(plain, filepath.Join(home, ".claude.json"))

	binding := filepath.Join(home, ".rec", "claude", "accounts", "45204", "config")
	if err := os.MkdirAll(binding, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".rec", "claude", "current"), []byte("45204\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(plain, filepath.Join(home, ".claude.json")) // 没开 reclaude：起的是 claude，还是 ~/.claude

	if err := s.settings.update(func(v *Settings) { v.UseReclaude = true }); err != nil {
		t.Fatal(err)
	}
	check(binding, filepath.Join(binding, ".claude.json"))

	// 当前绑定的目录不在（刚绑上还没建、或者被删了）：退回 ~/.claude
	if err := os.WriteFile(filepath.Join(home, ".rec", "claude", "current"), []byte("1107"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(plain, filepath.Join(home, ".claude.json"))

	// RCWEB_CLAUDE_DIR 另外指定了：听它的
	other := filepath.Join(home, "elsewhere")
	s.cfg.ClaudeDir = other
	check(other, filepath.Join(home, ".claude.json"))
}

// 绑定组织：POST 拿到授权链接，授权完 GET 看到 done；失败时 POST 直接报错
func TestReclaudeOrgBind(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "reclaude")
	script := "#!/bin/sh\n" +
		"[ \"$3\" = 9 ] && { echo 'reclaude org bind: organization 9 not found' >&2; exit 1; }\n" +
		"echo 'Connecting to reclaude.ai…'\n" +
		"echo 'Open this URL in your browser to authorize this CLI session:'\n" +
		"echo 'https://example.com/cli/auth?state=abc&p=claude'\n" +
		"while [ ! -f " + filepath.Join(dir, "go") + " ]; do sleep 0.05; done\n" +
		"echo \"Bound organization $3\"\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &Config{Root: dir, ReclaudeBin: fake}, settings: newSettingsStore(dir)}
	bindMu.Lock()
	bindCur = nil
	bindMu.Unlock()

	post := func(id string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.handleReclaudeOrgBind(w, httptest.NewRequest(http.MethodPost, "/api/reclaude/org/bind", strings.NewReader(`{"id":"`+id+`"}`)))
		return w
	}
	state := func() *orgBind {
		w := httptest.NewRecorder()
		s.handleReclaudeOrgBindState(w, httptest.NewRequest(http.MethodGet, "/api/reclaude/org/bind", nil))
		var body struct{ Bind *orgBind }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Bind
	}

	w := post("1107")
	var got orgBind
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 {
		t.Fatalf("POST = %d %s", w.Code, w.Body)
	}
	if got.State != "waiting" || got.URL != "https://example.com/cli/auth?state=abc&p=claude" || got.ID != "1107" {
		t.Fatalf("POST = %+v", got)
	}
	// 再点一次同一个：还是这一个，不另起
	if w := post("1107"); !strings.Contains(w.Body.String(), "state=abc") {
		t.Fatalf("again = %s", w.Body)
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for b := state(); b == nil || b.State != "done"; b = state() {
		if time.Now().After(deadline) {
			t.Fatalf("没等到绑完：%+v", b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if b := state(); b.Output != "Bound organization 1107" {
		t.Fatalf("output = %q", b.Output)
	}

	if w := post("9"); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "organization 9 not found") {
		t.Fatalf("fail = %d %s", w.Code, w.Body)
	}
	if w := post("--help"); w.Code != http.StatusBadRequest {
		t.Fatalf("bad id = %d", w.Code)
	}
}

func TestParseKV(t *testing.T) {
	out := "url:    https://la.route.reclaude.ai\nsource: device.json\nmode:   manual\n" +
		"note:   running daemon may still use old URL; run reclaude status to inspect live state\n"
	got := parseKV(out)
	if len(got) != 4 || got[0] != (kv{"url", "https://la.route.reclaude.ai"}) || got[2] != (kv{"mode", "manual"}) {
		t.Fatalf("got %+v", got)
	}
	status := parseKV("daemon_running: true\ndaemon_started_at: 2026-09-22 07:01:10\nintercept_domains: v0:0 (0 dynamic)\n")
	if len(status) != 3 || status[1].Value != "2026-09-22 07:01:10" || status[2].Value != "v0:0 (0 dynamic)" {
		t.Fatalf("status = %+v", status)
	}
}

func TestParseGatewayTest(t *testing.T) {
	out := "OK      3. https://la.route.reclaude.ai           765ms\n" +
		"FAIL    2. https://asia.route.reclaude.ai         dial tcp: i/o timeout\n" +
		"Select gateway number (Enter=fastest, q=cancel): \n"
	got := parseGatewayTest(out)
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if g := got[0]; !g.OK || g.URL != "https://la.route.reclaude.ai" || g.Detail != "765ms" {
		t.Fatalf("g0 = %+v", g)
	}
	if g := got[1]; g.OK || g.Status != "FAIL" || g.Detail != "dial tcp: i/o timeout" {
		t.Fatalf("g1 = %+v", g)
	}
	// 只测一个地址是另一种写法
	if g := parseGatewayTest("ok: https://la.route.reclaude.ai (1.747s)"); len(g) != 1 || !g[0].OK || g[0].Detail != "1.747s" {
		t.Fatalf("single ok = %+v", g)
	}
	g := parseGatewayTest(`fail: https://nonexistent.invalid (Post "https://nonexistent.invalid/proxy": EOF)`)
	if len(g) != 1 || g[0].OK || g[0].Status != "FAIL" || g[0].Detail != `Post "https://nonexistent.invalid/proxy": EOF` {
		t.Fatalf("single fail = %+v", g)
	}
}

func TestValidGatewayURL(t *testing.T) {
	for _, u := range []string{"https://la.route.reclaude.ai", "http://127.0.0.1:8080/x"} {
		if !validGatewayURL(u) {
			t.Errorf("%q 应该合法", u)
		}
	}
	for _, u := range []string{"", "--help", "la.route.reclaude.ai", "ftp://x", "https://", "https://a b"} {
		if validGatewayURL(u) {
			t.Errorf("%q 不该合法", u)
		}
	}
	for _, id := range []string{"--help", "-1", "", "a b"} {
		if orgIDRe.MatchString(id) {
			t.Errorf("组织 ID %q 不该合法", id)
		}
	}
}

// 开关写进 settings.json，重启后还在；打开后起 claude 的地方都换成 reclaude
func TestReclaudeSwitch(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "reclaude")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &Config{ClaudeBin: "claude", ReclaudeBin: fake}, settings: newSettingsStore(dir)}
	if got := s.agentBin(agentClaude); got != "claude" {
		t.Fatalf("默认应该是 claude，得到 %q", got)
	}
	if err := s.settings.update(func(v *Settings) { v.UseReclaude = true }); err != nil {
		t.Fatal(err)
	}
	if got := s.agentBin(agentClaude); got != fake {
		t.Fatalf("打开后应该是 %q，得到 %q", fake, got)
	}
	if !newSettingsStore(dir).get().UseReclaude {
		t.Fatal("重新读 settings.json 后开关丢了")
	}
}

// reclaude v1.10 起绑定目录按组织命名：current 还是设备编号，目录是 org-<组织编号>，设备编号在 device.json 里
// （只按目录名找时认不出来，退回 ~/.claude，Orca 里自己开的 claude 一个都对不上会话）
func TestReclaudeConfigDirOrgLayout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	s := &Server{cfg: &Config{ClaudeDir: filepath.Join(home, ".claude")}, settings: newSettingsStore(t.TempDir())}
	must(t, s.settings.update(func(v *Settings) { v.UseReclaude = true }))
	rec := filepath.Join(home, ".rec", "claude")
	acc := filepath.Join(rec, "accounts")
	writeFiles(t, acc, map[string]string{
		"10001/config/projects/-p/a.jsonl": "a\n", // v1.10 以前的布局，留着没动的老绑定
		"org-200/device.json":              `{"device_id": 10003, "org_id": 200}`,
		"org-200/config/settings.json":     "{}",
		"org-300/device.json":              `{"device_id": 10002, "org_id": 300}`,
		"org-300/config/settings.json":     "{}",
		"8999999999999999/device.json":     `{"device_id": 8999999999999999, "note": "给老版本 rec 的占位"}`,
		"org-1/device.json":                `not json`,
	})
	writeFiles(t, rec, map[string]string{"current": "10003\n"})
	if got, want := s.claudeDir(), filepath.Join(acc, "org-200", "config"); got != want {
		t.Fatalf("claudeDir = %q，应该是 %q", got, want)
	}
	if got := s.limitsKey(); got != "org-200" {
		t.Fatalf("limitsKey = %q", got)
	}

	// 切了组织：跟着走（缓存不能把上一个留住）
	writeFiles(t, rec, map[string]string{"current": "10002"})
	if got, want := s.claudeDir(), filepath.Join(acc, "org-300", "config"); got != want {
		t.Fatalf("切组织后 claudeDir = %q，应该是 %q", got, want)
	}

	// 老布局的目录名就是设备编号，照旧认
	writeFiles(t, rec, map[string]string{"current": "10001"})
	if got, want := s.claudeDir(), filepath.Join(acc, "10001", "config"); got != want {
		t.Fatalf("老布局 claudeDir = %q，应该是 %q", got, want)
	}

	// 哪个目录都对不上（device.json 坏了、占位目录没有 config）：退回 ~/.claude
	for _, id := range []string{"1", "8999999999999999", "99999"} {
		writeFiles(t, rec, map[string]string{"current": id})
		if got := s.claudeDir(); got != s.cfg.ClaudeDir {
			t.Fatalf("current=%s：claudeDir = %q，应该退回 ~/.claude", id, got)
		}
	}

	// 目录被挪走了（缓存里那个不在了）：重新找
	writeFiles(t, rec, map[string]string{"current": "10003"})
	_ = s.claudeDir()
	must(t, os.Rename(filepath.Join(acc, "org-200"), filepath.Join(acc, "org-201")))
	if got, want := s.claudeDir(), filepath.Join(acc, "org-201", "config"); got != want {
		t.Fatalf("目录改名后 claudeDir = %q，应该是 %q", got, want)
	}

	// 共用数据：老绑定和 org- 目录都算，按设备编号排，主目录还是装着原来 ~/.claude 的最早那个
	if got := strings.Join(bindingIDs(acc), " "); got != "10001 org-300 org-201" {
		t.Fatalf("bindingIDs = %s", got)
	}
}
