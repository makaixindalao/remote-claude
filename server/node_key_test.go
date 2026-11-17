package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// 主从部署：主机只当网页主机，节点各拿一把钥匙签名连上来（node_auth.go、node_registry.go）
func TestNodeKeyLink(t *testing.T) {
	tmuxTmp(t)
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	hub := newServer(&Config{Password: "hub-pw", Name: "hub", Root: t.TempDir(), HubOnly: true,
		ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), TmuxBin: "tmux"})
	hubSrv := httptest.NewServer(hub.routes())
	defer hubSrv.Close()

	cookie := &http.Cookie{Name: cookieName, Value: hub.auth.token(time.Now().Add(time.Hour).Unix())}
	do := func(method, path, body string, hdr http.Header) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, hubSrv.URL+path, strings.NewReader(body))
		must(t, err)
		if hdr == nil {
			req.AddCookie(cookie)
			if method != http.MethodGet {
				req.Header.Set("Origin", hubSrv.URL)
				req.Header.Set("Content-Type", "application/json")
			}
		}
		for k, v := range hdr {
			req.Header[k] = v
		}
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(data)
	}

	// 页面上加一台：回钥匙和安装命令
	resp, body := do("POST", "/api/nodes", `{"name":"mac1"}`, nil)
	var added struct{ Name, Key, Command string }
	must(t, json.Unmarshal([]byte(body), &added))
	if resp.StatusCode != 200 || len(added.Key) != 64 || !strings.Contains(added.Command, hubSrv.URL+"/install.sh") ||
		!strings.Contains(added.Command, "--key "+added.Key) {
		t.Fatalf("加机器: %d %s", resp.StatusCode, body)
	}
	if resp, _ := do("POST", "/api/nodes", `{"name":"mac1"}`, nil); resp.StatusCode != http.StatusConflict {
		t.Errorf("重名: %d", resp.StatusCode)
	}
	if resp, _ := do("POST", "/api/nodes", `{"name":"a b"}`, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("名字不合规: %d", resp.StatusCode)
	}
	if fi, err := os.Stat(filepath.Join(stateDir(), nodesFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("nodes.json 要只有自己能读: %v %v", fi.Mode(), err)
	}

	// 只当网页主机：机器列表里没有它自己，跑对话的接口一律不在这
	if _, body := do("GET", "/api/machines", "", nil); !strings.Contains(body, `"host":"mac1"`) || strings.Contains(body, `"host":""`) {
		t.Errorf("机器列表（mac1 登记了没连上，主机不算一台）: %s", body)
	}
	if _, body := do("GET", "/api/me", "", nil); !strings.Contains(body, `"hubOnly":true`) {
		t.Errorf("/api/me: %s", body)
	}
	for _, p := range []string{"/api/projects", "/api/tmux", "/api/chats", "/ws/term"} {
		if resp, body := do("GET", p, "", nil); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "只当网页主机") {
			t.Errorf("%s 在网页主机上: %d %s", p, resp.StatusCode, body)
		}
	}
	if resp, body := do("GET", "/install.sh", "", http.Header{}); resp.StatusCode != 200 || !strings.Contains(body, "HUB='"+hubSrv.URL+"'") {
		t.Errorf("安装脚本: %d %.200s", resp.StatusCode, body)
	}

	// 节点用钥匙连上来
	root := t.TempDir()
	node := newServer(&Config{Name: "mac1", Root: root, Hub: hubSrv.URL, NodeKey: added.Key, Password: "node-pw",
		ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), TmuxBin: "tmux"})
	defer node.tmux("kill-server").Run()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go node.uplink.run(ctx)
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for i := 0; i < 300 && !ok(); i++ {
			time.Sleep(20 * time.Millisecond)
		}
		if !ok() {
			t.Fatal(what)
		}
	}
	waitFor("节点没用钥匙连上", func() bool { l := hub.nodes.link("mac1"); return l != nil && l.sess != "" })
	// 数据连接（会话钥匙签名）通：请求到的是节点
	if resp, body := do("GET", "/n/mac1/api/me", "", nil); resp.StatusCode != 200 || !strings.Contains(body, `"name":"mac1"`) {
		t.Fatalf("转给节点: %d %s", resp.StatusCode, body)
	}
	if _, body := do("GET", "/api/nodes", "", nil); !strings.Contains(body, `"name":"mac1","registered":true,"online":true`) || strings.Contains(body, added.Key) {
		t.Errorf("机器列表（在线、不带钥匙）: %s", body)
	}

	link := func(hdr string) (*http.Response, string) {
		return do("GET", "/ws/node/link?name=mac1&inst=other", "", http.Header{"Authorization": {hdr}})
	}
	// 同一个签名只收一次：第一次过了签名（撞上已经连着的同名机器，409），第二次是重放
	h, _ := signNode(added.Key, "mac1", "link", time.Now())
	if resp, _ := link(h); resp.StatusCode != http.StatusConflict {
		t.Errorf("签名对、名字被占: %d", resp.StatusCode)
	}
	if resp, body := link(h); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "用过了") {
		t.Errorf("重放: %d %s", resp.StatusCode, body)
	}
	bad, _ := signNode(strings.Repeat("0", 64), "mac1", "link", time.Now())
	if resp, body := link(bad); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "钥匙不对") {
		t.Errorf("错的钥匙: %d %s", resp.StatusCode, body)
	}
	old, _ := signNode(added.Key, "mac1", "link", time.Now().Add(-time.Hour))
	if resp, body := link(old); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "时间差") {
		t.Errorf("一小时前的签名: %d %s", resp.StatusCode, body)
	}
	other, _ := signNode(added.Key, "mac1", "download:linux-amd64", time.Now())
	if resp, _ := link(other); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("下载的签名拿来连控制连接: %d", resp.StatusCode)
	}
	if resp, _ := do("GET", "/ws/node/conn?name=mac1&id=x", "", http.Header{"Authorization": {signConn("wrong", "mac1", "x")}}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("数据连接签错: %d", resp.StatusCode)
	}

	// 连到冒充的「主机」（不知道钥匙，回不出证明）：节点不往下走
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err == nil {
			time.Sleep(time.Second)
			c.CloseNow()
		}
	}))
	defer fake.Close()
	victim := newServer(&Config{Name: "mac1", Root: root, Hub: fake.URL, NodeKey: added.Key, Password: "x",
		ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), TmuxBin: "tmux"})
	cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
	if err := victim.uplink.connect(cctx); err == nil || !strings.Contains(err.Error(), "没能证明") {
		t.Errorf("假主机: %v", err)
	}
	ccancel()

	// 换钥匙：连着的断开，拿旧钥匙的再也连不上
	resp, body = do("POST", "/api/nodes/mac1/key", "", nil)
	var rekeyed struct{ Key string }
	must(t, json.Unmarshal([]byte(body), &rekeyed))
	if resp.StatusCode != 200 || rekeyed.Key == added.Key || len(rekeyed.Key) != 64 {
		t.Fatalf("换钥匙: %d %s", resp.StatusCode, body)
	}
	waitFor("换了钥匙还连着", func() bool { return hub.nodes.link("mac1") == nil })
	time.Sleep(1500 * time.Millisecond) // 节点一秒后重连，用的还是旧钥匙
	if hub.nodes.link("mac1") != nil {
		t.Fatal("旧钥匙又连上了")
	}
	// 删掉
	if resp, _ := do("DELETE", "/api/nodes/mac1", "", nil); resp.StatusCode != 200 {
		t.Errorf("删机器: %d", resp.StatusCode)
	}
	if _, body := do("GET", "/api/machines", "", nil); strings.Contains(body, "mac1") {
		t.Errorf("删了还在列表里: %s", body)
	}
}

// 自动升级：主机放新版本，节点下载、校验、试跑、换上、记一笔；起来又倒下太多次换回旧的
func TestNodeUpgrade(t *testing.T) {
	tmuxTmp(t)
	state := t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", state) // 主机和节点共用一个：放新版本的目录和升级记录不打架

	// 「新版本」是个只会报版本的脚本
	file := runtime.GOOS + "-" + runtime.GOARCH
	newBin := []byte("#!/bin/sh\necho build-new\n")
	sum := sha256.Sum256(newBin)
	must(t, os.MkdirAll(releaseDir(), 0o755))
	must(t, os.WriteFile(filepath.Join(releaseDir(), "rcweb-"+file), newBin, 0o755))
	idx, _ := json.Marshal(releaseInfo{Build: "build-new", Files: map[string]releaseFile{file: {SHA256: hex.EncodeToString(sum[:]), Size: int64(len(newBin))}}})
	must(t, os.WriteFile(filepath.Join(releaseDir(), releaseIndex), idx, 0o644))

	exe := filepath.Join(t.TempDir(), "rcweb-node")
	must(t, os.WriteFile(exe, []byte("old binary"), 0o755))
	exe, _ = filepath.EvalSymlinks(exe) // macOS 的临时目录在软链接后面，升级时认的是真路径
	oldBuild, oldExe, oldRestart, oldExit := buildID, selfExe, requestRestart, exitProcess
	defer func() { buildID, selfExe, requestRestart, exitProcess = oldBuild, oldExe, oldRestart, oldExit }()
	buildID = "build-old"
	selfExe = func() (string, error) { return exe, nil }
	restarted := make(chan struct{}, 1)
	requestRestart = func() { restarted <- struct{}{} }

	hub := newServer(&Config{Password: "hub-pw", Name: "hub", Root: t.TempDir(), HubOnly: true,
		ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), TmuxBin: "tmux"})
	hubSrv := httptest.NewServer(hub.routes())
	defer hubSrv.Close()
	e, err := hub.nodes.reg.add("mac1")
	must(t, err)

	// 没签名的拿不到
	if resp, err := http.Get(hubSrv.URL + "/node/download/" + file); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("没签名下载: %v %v", resp.StatusCode, err)
	}

	// 没人管着拉起来的（前台跑的）不升级
	node := newServer(&Config{Name: "mac1", Root: t.TempDir(), Hub: hubSrv.URL, NodeKey: e.Key, Password: "x",
		ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), TmuxBin: "tmux"})
	node.uplink.maybeUpgrade("ws"+strings.TrimPrefix(hubSrv.URL, "http"), "build-new")
	if node.uplink.upgrading.Load() {
		t.Fatal("没有 RCWEB_SUPERVISED 也去升级了")
	}
	node.cfg.Supervised = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go node.uplink.run(ctx)
	select {
	case <-restarted:
	case <-time.After(10 * time.Second):
		t.Fatal("没升级")
	}
	if b, _ := os.ReadFile(exe); string(b) != string(newBin) {
		t.Errorf("新版本没换上: %q", b)
	}
	if b, _ := os.ReadFile(exe + ".prev"); string(b) != "old binary" {
		t.Errorf("旧版本没留着: %q", b)
	}
	m, ok := readMarker()
	if !ok || m.From != "build-old" || m.To != "build-new" || m.Exe != exe {
		t.Fatalf("升级记录: %+v %v", m, ok)
	}

	// 新版本起来了：前三次只记数，连上主机就算成了
	buildID = "build-new"
	for i := 1; i <= upgradeMaxTries; i++ {
		checkUpgradeOnStart()
		if m, _ := readMarker(); m.Tries != i {
			t.Fatalf("第 %d 次起来记的是 %d", i, m.Tries)
		}
	}
	// 第四次：换回旧的、记下这个版本别再试、退出让人拉起旧的
	exited := -1
	exitProcess = func(code int) { exited = code }
	checkUpgradeOnStart()
	if exited != exitRestart {
		t.Errorf("退出码 %d", exited)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old binary" {
		t.Errorf("没换回旧的: %q", b)
	}
	if !skippedBuild("build-new") {
		t.Error("坏的版本没记下来")
	}
	if _, ok := readMarker(); ok {
		t.Error("升级记录没删")
	}
	// 记下了的版本不再试
	buildID = "build-old"
	node2 := newServer(&Config{Name: "mac1", Root: t.TempDir(), Hub: hubSrv.URL, NodeKey: e.Key, Password: "x", Supervised: true,
		ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), TmuxBin: "tmux"})
	node2.uplink.maybeUpgrade("ws"+strings.TrimPrefix(hubSrv.URL, "http"), "build-new")
	if node2.uplink.upgrading.Load() {
		t.Error("试坏过的版本又去升级")
	}

	// 换上来以后连上了主机：这次升级算成了
	must(t, writeMarker(upgradeState{From: "build-old", To: "build-old", Exe: exe, Prev: exe + ".prev", At: time.Now().UnixMilli()}))
	confirmUpgrade()
	if _, ok := readMarker(); ok {
		t.Error("连上了还留着升级记录")
	}
}
