package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestMachineName(t *testing.T) {
	for in, want := range map[string]string{
		"macs": "macs", "MacBook-Pro": "MacBook-Pro", "开心的 Mac Studio": "Mac-Studio", "a.b": "a-b",
		"-x-": "x", "!!!": "rcweb", strings.Repeat("a", 40): strings.Repeat("a", 32),
	} {
		if got := machineName(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	if got := machineName(""); !nodeNameRe.MatchString(got) {
		t.Errorf("主机名推出来的名字不合法: %q", got)
	}
}

func TestNodePath(t *testing.T) {
	for p, want := range map[string]bool{
		"/api/tmux": true, "/ws/term": true, "/api/chats/cc-x/entries": true, "/api/uploads/abc": true,
		"/api/hook": false, "/api/login": false, "/api/logout": false, "/ws/node/link": false,
		"/": false, "/assets/index.js": false, "/healthz": false, "/n/other/api/tmux": false,
	} {
		if nodePath(p) != want {
			t.Errorf("%s: want %v", p, want)
		}
	}
	if got := nodeRest("/n/macs/api/chats/a%2Fb/entries"); got != "/api/chats/a%2Fb/entries" {
		t.Errorf("nodeRest: %q", got)
	}
}

// 一台主机、一台节点：节点拨到主机上挂着，页面发给主机 /n/<节点名>/… 的请求原样到节点（接口、要校验来源的写操作、
// WebSocket 上的终端），节点的通知从主机发出去；节点掉了主机这边说得清楚
func TestNodeLink(t *testing.T) {
	newSide := func(cfg *Config) *Server {
		t.Helper()
		t.Setenv("RCWEB_STATE_DIR", t.TempDir()) // 各用各的状态目录
		cfg.ClaudeDir, cfg.CodexDir, cfg.GrokDir, cfg.TmuxBin = t.TempDir(), t.TempDir(), t.TempDir(), "tmux"
		return newServer(cfg)
	}
	tmuxTmp(t)
	hub := newSide(&Config{Password: "hub-pw", Name: "hub", Root: t.TempDir()})
	hubSrv := httptest.NewServer(hub.routes())
	defer hubSrv.Close()
	// 主机的通知发到这个假的 ntfy 上
	pushed := make(chan map[string]any, 4)
	ntfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		pushed <- m
	}))
	defer ntfy.Close()
	must(t, hub.settings.update(func(v *Settings) {
		v.Notify = &NotifyConfig{Ntfy: ntfy.URL + "/topic", PublicURL: "http://hub.example"}
	}))

	root := t.TempDir()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	node := newSide(&Config{Name: "mac1", Root: root, Hub: hubSrv.URL, NodeToken: hub.nodes.token, Password: "node-pw"})
	defer node.tmux("kill-server").Run()
	if node.nodes != nil || node.uplink == nil || hub.uplink != nil {
		t.Fatal("主机收节点、节点连主机，别反了")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	go func() { node.uplink.run(ctx); close(stopped) }()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for i := 0; i < 250 && !ok(); i++ {
			time.Sleep(20 * time.Millisecond)
		}
		if !ok() {
			t.Fatal(what)
		}
	}
	waitFor("节点没连上", func() bool { return hub.nodes.link("mac1") != nil })

	cookie := &http.Cookie{Name: cookieName, Value: hub.auth.token(time.Now().Add(time.Hour).Unix())}
	do := func(method, path, body string, login bool) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, hubSrv.URL+path, strings.NewReader(body))
		must(t, err)
		if login {
			req.AddCookie(cookie)
		}
		if method != http.MethodGet {
			req.Header.Set("Origin", hubSrv.URL)
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(data)
	}

	// 接口：到的是节点（名字是它的），不是主机
	resp, body := do("GET", "/n/mac1/api/me", "", true)
	if resp.StatusCode != 200 || !strings.Contains(body, `"name":"mac1"`) {
		t.Fatalf("转给节点: %d %s", resp.StatusCode, body)
	}
	if n := len(resp.Header.Values("Content-Security-Policy")); n != 1 {
		t.Errorf("安全头应该只有主机的那一份，有 %d 份", n)
	}
	if _, body := do("GET", "/api/me", "", true); !strings.Contains(body, `"name":"hub"`) {
		t.Fatalf("主机自己的: %s", body)
	}
	// 节点上的 HTML 预览：换地址要登录，换来的地址不带 cookie 也能取（沙箱里的页面带不了），CSP 是节点给的沙箱那份
	must(t, os.WriteFile(filepath.Join(root, "page.html"), []byte("<html><head></head><body>node page</body></html>"), 0o644))
	if resp, _ := do("GET", "/n/mac1/api/preview?path=page.html", "", false); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("没登录换节点的预览地址: %d", resp.StatusCode)
	}
	_, body = do("GET", "/n/mac1/api/preview?path=page.html", "", true)
	var minted struct{ URL string }
	must(t, json.Unmarshal([]byte(body), &minted))
	resp, body = do("GET", "/n/mac1"+minted.URL, "", false)
	if csp := resp.Header.Values("Content-Security-Policy"); resp.StatusCode != 200 || !strings.Contains(body, "node page") ||
		len(csp) != 1 || !strings.HasPrefix(csp[0], "sandbox allow-scripts") {
		t.Fatalf("节点上的预览: %d %q CSP=%q", resp.StatusCode, body, resp.Header.Values("Content-Security-Policy"))
	}
	// 不看登录的只有预览地址：拿 %2F 拼一个「主机看着像预览、转过去是别的接口」的不行，主机自己签的令牌节点也不认
	for _, p := range []string{"/n/mac1%2Fapi%2Fpreview%2Fx/api/me", "/n/mac1/api/preview/../me", "/n/mac1/api/me"} {
		if resp, body := do("GET", p, "", false); resp.StatusCode == 200 && strings.Contains(body, `"name"`) {
			t.Fatalf("%s 没登录就到了节点的接口: %s", p, body)
		}
	}
	if resp, _ := do("GET", "/n/mac1/api/preview/"+hub.previewToken(root, time.Now().Add(time.Hour))+"/page.html", "", false); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("主机签的令牌在节点上: %d", resp.StatusCode)
	}
	// 一个请求做完，那条数据连接留着给下一个用，不是每次都重新拨
	before := hub.nodes.link("mac1").dials.Load()
	for i := 0; i < 10; i++ {
		if resp, _ := do("GET", "/n/mac1/api/me", "", true); resp.StatusCode != 200 {
			t.Fatalf("第 %d 次: %d", i, resp.StatusCode)
		}
	}
	if n := hub.nodes.link("mac1").dials.Load() - before; n > 1 {
		t.Errorf("10 个请求拨了 %d 条连接，应该复用", n)
	}
	// 没登录主机的不转
	if resp, _ := do("GET", "/n/mac1/api/me", "", false); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("没登录: %d", resp.StatusCode)
	}
	// 不该转的：hooks 的回调、登录、页面文件、别的节点
	for _, p := range []string{"/n/mac1/api/hook", "/n/mac1/ws/node/link", "/n/mac1/", "/n/mac1/assets/x.js"} {
		if resp, _ := do("GET", p, "", true); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}
	if resp, _ := do("POST", "/n/mac1/api/login", `{"password":"node-pw"}`, true); resp.StatusCode != http.StatusNotFound {
		t.Errorf("登录接口不该转: %d", resp.StatusCode)
	}
	if resp, body := do("GET", "/n/nobody/api/me", "", true); resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "nobody 没连上") {
		t.Errorf("没有的节点: %d %s", resp.StatusCode, body)
	}
	// 节点自己那个端口：主机转来的不用登录，直接来的照样要
	rec := httptest.NewRecorder()
	node.routes().ServeHTTP(rec, httptest.NewRequest("GET", "/api/me", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("直接找节点没登录: %d", rec.Code)
	}

	// 写操作：记在节点上，主机上没有
	const sid = "11111111-2222-4333-8444-555555555555"
	if resp, body := do("POST", "/n/mac1/api/session/title", `{"id":"`+sid+`","title":"节点上改的"}`, true); resp.StatusCode != 200 {
		t.Fatalf("改名: %d %s", resp.StatusCode, body)
	}
	if node.titles.get(sid) != "节点上改的" || hub.titles.get(sid) != "" {
		t.Fatalf("改名记错了地方: 节点 %q 主机 %q", node.titles.get(sid), hub.titles.get(sid))
	}

	// 机器列表：主机自己 + 节点，各带各的 tmux 会话；页面正看着的那台不带
	var machines []Machine
	_, body = do("GET", "/api/machines?at=", "", true)
	must(t, json.Unmarshal([]byte(body), &machines))
	if len(machines) != 2 || machines[0].Host != "" || machines[0].Name != "hub" || machines[0].Sessions != nil ||
		machines[1].Host != "mac1" || !machines[1].Online || machines[1].Sessions == nil {
		t.Fatalf("机器列表: %s", body)
	}

	// 通知：节点报上来，主机按自己的设置发；标题里写着是哪台，点开是那台上的对话
	node.notify(Notice{Kind: "done", Title: "Claude 做完了", Body: "改好了", Tmux: "cc-app"})
	select {
	case m := <-pushed:
		if m["title"] != "Claude 做完了 · mac1" || m["click"] != "http://hub.example/#/@mac1/c/cc-app" {
			t.Fatalf("通知: %v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("节点的通知没从主机发出去")
	}

	// 终端：WebSocket 顺着同一条路过去，在节点上开一个 shell，打的字到了、输出回来了
	if _, err := exec.LookPath("tmux"); err == nil {
		t.Setenv("SHELL", "/bin/sh")
		wsURL := "ws" + strings.TrimPrefix(hubSrv.URL, "http") + "/n/mac1/ws/term?session=sh-node&mode=shell&cols=80&rows=20"
		conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Cookie": {cookie.String()}, "Origin": {hubSrv.URL}}})
		must(t, err)
		defer conn.CloseNow()
		conn.SetReadLimit(1 << 20)
		must(t, conn.Write(ctx, websocket.MessageBinary, []byte("echo node-$((40+2))-ok\n")))
		rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
		var seen bytes.Buffer
		for !strings.Contains(seen.String(), "node-42-ok") {
			_, data, err := conn.Read(rctx)
			if err != nil {
				t.Fatalf("终端输出没回来: %v（收到 %q）", err, seen.String())
			}
			seen.Write(data)
		}
		rcancel()
		if !node.tmuxHas("sh-node") {
			t.Fatal("会话应该开在节点的 tmux 里")
		}
		if out, _ := node.tmux("display-message", "-p", "-t", "=sh-node:", "#{pane_current_path}").Output(); strings.TrimSpace(string(out)) != root {
			t.Errorf("shell 应该开在节点的根目录 %s，实际 %s", root, out)
		}
	}

	// 另一台机器起了一样的名字：不收，原来那台不受影响
	twin := newSide(&Config{Name: "mac1", Root: t.TempDir(), Hub: hubSrv.URL, NodeToken: hub.nodes.token})
	if err := twin.uplink.connect(context.Background()); err == nil || !strings.Contains(err.Error(), "已经有一台叫 mac1") {
		t.Fatalf("重名: %v", err)
	}
	if resp, body := do("GET", "/n/mac1/api/me", "", true); resp.StatusCode != 200 || !strings.Contains(body, root) {
		t.Fatalf("重名的来过以后，原来那台: %d %s", resp.StatusCode, body)
	}

	// 节点掉了：主机这边说没连上，列表里标着掉线
	cancel()
	<-stopped
	waitFor("节点掉了主机没发现", func() bool { return hub.nodes.link("mac1") == nil })
	if resp, body := do("GET", "/n/mac1/api/me", "", true); resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "mac1 没连上") {
		t.Fatalf("节点掉线以后: %d %s", resp.StatusCode, body)
	}
	_, body = do("GET", "/api/machines", "", true)
	must(t, json.Unmarshal([]byte(body), &machines))
	if len(machines) != 2 || machines[1].Host != "mac1" || machines[1].Online || machines[0].Sessions == nil {
		t.Fatalf("掉线以后的机器列表: %s", body)
	}

	// token 不对的连不上
	bad := newSide(&Config{Name: "evil", Root: t.TempDir(), Hub: hubSrv.URL, NodeToken: strings.Repeat("x", 32)})
	if err := bad.uplink.connect(context.Background()); err == nil || !strings.Contains(err.Error(), "不认这个 token") {
		t.Fatalf("token 不对: %v", err)
	}
	if hub.nodes.link("evil") != nil {
		t.Fatal("token 不对的不该连上")
	}
}

// 没问出来不等于一个对话都没有：节点慢了、报错了、来问的页面走了，都接着给上次问到的，太久没问到才是不知道（nil）
func TestNodeSessionsKeepsLast(t *testing.T) {
	var asked atomic.Int64
	var mode atomic.Value // ok / slow / bad
	mode.Store("ok")
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		switch mode.Load() {
		case "slow":
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte(`[{"name":"b"},{"name":"c"}]`))
		case "bad":
			http.Error(w, "x", http.StatusBadGateway)
		default:
			_, _ = w.Write([]byte(`[{"name":"a"}]`))
		}
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	l := &nodeLink{name: "n", ctx: ctx, http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		}}}}
	age := func(d time.Duration) { l.mu.Lock(); l.tmuxAt = time.Now().Add(-d); l.mu.Unlock() }
	idle := func() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.asking == nil }
	names := func(list []TmuxSession) string {
		out := []string{}
		for _, x := range list {
			out = append(out, x.Name)
		}
		return strings.Join(out, ",")
	}

	// 从没问到过、又报错：不知道
	mode.Store("bad")
	if got := l.sessions(ctx); got != nil {
		t.Fatalf("没问到过: %v", got)
	}
	mode.Store("ok")
	if got := names(l.sessions(ctx)); got != "a" {
		t.Fatalf("问到了: %q", got)
	}
	// 报错：还是上次的
	mode.Store("bad")
	age(10 * time.Second)
	if got := names(l.sessions(ctx)); got != "a" {
		t.Fatalf("报错以后: %q", got)
	}
	// 慢：几个页面一起来只问一遍，等一小会儿就先给上次的；来问的页面走了不打断这一问，问到了下次就是新的
	mode.Store("slow")
	age(10 * time.Second)
	before, start := asked.Load(), time.Now()
	gone, leave := context.WithCancel(ctx)
	leave()
	if got := names(l.sessions(gone)); got != "a" {
		t.Fatalf("页面走了: %q", got)
	}
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := names(l.sessions(ctx)); got != "a" {
				t.Errorf("慢的时候: %q", got)
			}
		}()
	}
	wg.Wait()
	if d := time.Since(start); d > machinesWait-time.Second {
		t.Errorf("手里有上次的，不该等 %v", d)
	}
	if n := asked.Load() - before; n != 1 {
		t.Errorf("问了 %d 遍，应该 1 遍", n)
	}
	close(release)
	waitFor(t, idle, "慢的那一问没问完")
	if got := names(l.sessions(ctx)); got != "b,c" {
		t.Fatalf("问完以后: %q", got)
	}
	// 太久没问到：不知道，别拿老早的当现在的
	mode.Store("bad")
	age(machinesStale + time.Second)
	if got := l.sessions(ctx); got != nil {
		t.Fatalf("太久没问到: %v", got)
	}
}

// 主机第一次启动时生成 node-token，之后一直是它；自己定的太短不收
func TestLoadNodeToken(t *testing.T) {
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	a, err := loadNodeToken("")
	must(t, err)
	b, err := loadNodeToken("")
	must(t, err)
	if len(a) != 64 || a != b {
		t.Fatalf("%q %q", a, b)
	}
	if fi, err := os.Stat(filepath.Join(stateDir(), nodeTokenFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("token 文件: %v %v", fi, err)
	}
	if _, err := loadNodeToken("short"); err == nil {
		t.Fatal("太短的 token 不该收")
	}
	if tok, err := loadNodeToken(strings.Repeat("k", 24)); err != nil || tok != strings.Repeat("k", 24) {
		t.Fatalf("%q %v", tok, err)
	}
}
