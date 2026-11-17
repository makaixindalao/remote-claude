package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// 节点这一头（主机那头和整个设计见 node.go）：配了 RCWEB_HUB 的 rcweb 除了照常在本机监听，还主动连到主机上挂着，
// 主机转过来的请求和本机来的走的是同一套接口 —— 只是不用再登录（主机已经验过页面的登录了）。
//
// 怎么连到主机：
//   - RCWEB_HUB_SSH 设了（推荐）：起一个 `ssh -L` 把主机上的 rcweb 引到本机一个临时端口，连接全走 SSH ——
//     加了密，认的是 SSH 密钥，主机的 rcweb 只监听回环也行。token 也顺着 SSH 去主机上读，不用自己抄
//   - 没设：直接连 RCWEB_HUB（主机开在公网上的地址）。http 是明文的：路上的人能看见、能改，拿到 token 还能冒充主机
//     往这台机器的终端里打字，只在信得过的网络里这么用
//
// 断了自己重连（节点重启、主机重启、网络断了、电脑睡了又醒）。

type nodeUplink struct {
	s      *Server
	inst   string // 这个进程的号：主机靠它分清「同一台重连」和「另一台起了一样的名字」
	ln     *linkListener
	client *http.Client

	mu      sync.Mutex
	ctl     *websocket.Conn // 连着时的控制连接
	ctx     context.Context // 这一次连接的
	token   string          // 顺着 SSH 读来的，记着；主机不认了就重读
	lastErr string

	upgrading atomic.Bool // 正在换新版本（node_upgrade.go）
}

func newNodeUplink(s *Server) *nodeUplink {
	return &nodeUplink{s: s, inst: randHex(8), ln: &linkListener{ch: make(chan net.Conn), closed: make(chan struct{})},
		// 不走环境变量里的代理：隧道在回环上，直连的也是自己定的地址
		client: &http.Client{Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
			ResponseHeaderTimeout: 20 * time.Second,
		}}}
}

// linkListener：主机顺着数据连接发来的请求，当成一个监听器交给 http.Server
type linkListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *linkListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *linkListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *linkListener) Addr() net.Addr { return linkAddr{} }

type linkedKey struct{}

// linked：这个请求是主机转过来的（不是本机监听的端口上来的）
func linked(r *http.Request) bool {
	v, _ := r.Context().Value(linkedKey{}).(bool)
	return v
}

// linkHandler：主机转过来的请求走的入口。和本机的是同一套接口，标上「主机来的」（Auth.require 据此不再要登录）；
// 不该从那边来的（hooks 的回调只认本机、页面文件用主机自己的）一律不给
func (s *Server) linkHandler() http.Handler {
	inner := s.routes()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !nodePath(r.URL.Path) {
			writeErr(w, http.StatusNotFound, "没有这个接口")
			return
		}
		inner.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), linkedKey{}, true)))
	})
}

// run：一直连着主机，断了重连。ctx 取消时返回
func (u *nodeUplink) run(ctx context.Context) {
	srv := &http.Server{Handler: u.s.linkHandler()}
	go func() { _ = srv.Serve(u.ln) }()
	defer srv.Close()
	wait := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := u.connect(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			wait = time.Second // 连上过一阵子：马上重连
		}
		// 一直连不上时同一句话不重复刷
		if msg := fmt.Sprint(err); msg != u.lastErr || wait == time.Second {
			log.Printf("和主机 %s 的连接断了，%s 后重连: %v", u.s.hubLabel(), wait, err)
			u.lastErr = msg
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
		wait = min(wait*2, 30*time.Second)
	}
}

func (s *Server) hubLabel() string {
	if s.cfg.HubSSH != "" {
		return s.cfg.HubSSH
	}
	return s.cfg.Hub
}

// connect：连一次，连着的时候不返回
func (u *nodeUplink) connect(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	base, err := u.route(ctx)
	if err != nil {
		return err
	}
	// 有自己的钥匙：签名连（node_auth.go），钥匙不上线；没有：旧方式，共用 token
	key := u.s.cfg.NodeKey
	var auth string
	var sig nodeSig
	if key != "" {
		auth, sig = signNode(key, u.s.cfg.Name, "link", time.Now())
	} else {
		token, err := u.loadToken(ctx)
		if err != nil {
			return err
		}
		auth = "Bearer " + token
	}
	opts := &websocket.DialOptions{HTTPClient: u.client, HTTPHeader: http.Header{"Authorization": {auth}}}
	q := url.Values{"name": {u.s.cfg.Name}, "inst": {u.inst}, "os": {runtime.GOOS}, "arch": {runtime.GOARCH}, "build": {buildID}}
	dctx, dcancel := context.WithTimeout(ctx, 30*time.Second)
	ctl, resp, err := websocket.Dial(dctx, base+"/ws/node/link?"+q.Encode(), opts)
	dcancel()
	if err != nil {
		if resp != nil {
			switch resp.StatusCode {
			case http.StatusUnauthorized:
				if key != "" {
					return fmt.Errorf("主机不收: %s", hubErr(resp))
				}
				u.mu.Lock()
				u.token = ""
				u.mu.Unlock()
				return errors.New("主机不认这个 token（RCWEB_NODE_TOKEN 要和主机上 node-token 文件里的一样）")
			case http.StatusConflict:
				return fmt.Errorf("主机上已经有一台叫 %s 的机器连着：要么是另一台起了一样的名字（用 RCWEB_NAME 换一个），要么是这台刚重启、那边还没发现旧的断了（等半分钟）", u.s.cfg.Name)
			default:
				// 旧版本不认识这个地址，回的是页面（200）；它自己也是个节点的话回 404
				return fmt.Errorf("主机上的 rcweb 不收节点（回的是 %d）—— 它还是旧版本，或者它自己也是个节点", resp.StatusCode)
			}
		}
		return err
	}
	defer ctl.CloseNow()
	ctl.SetReadLimit(1 << 20)
	connAuth := func(id string) string { return auth }
	if key != "" {
		// 对面得证明自己知道这把钥匙：连到了冒充主机的地方（明文 http 上有人在中间）就不往下走
		if !macEqual(resp.Header.Get(hubProofHeader), hubProof(key, sig)) {
			return errors.New("对面没能证明自己是主机（钥匙对不上）：地址填错了，或者路上有人冒充，不连")
		}
		sess := linkSessionKey(key, sig)
		connAuth = func(id string) string { return signConn(sess, u.s.cfg.Name, id) }
	}
	u.mu.Lock()
	u.ctl, u.ctx, u.lastErr = ctl, ctx, ""
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.ctl = nil
		u.mu.Unlock()
	}()
	log.Printf("已连上主机 %s，这台机器在那边叫 %s", u.s.hubLabel(), u.s.cfg.Name)
	confirmUpgrade()
	u.maybeUpgrade(base, resp.Header.Get(releaseHeader))

	go func() {
		t := time.NewTicker(nodePing)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, nodePing/2)
				err := ctl.Ping(pctx)
				pcancel()
				if err != nil {
					cancel()
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		_, data, err := ctl.Read(ctx)
		if err != nil {
			return err
		}
		var m linkMsg
		if json.Unmarshal(data, &m) != nil || m.T != "dial" || m.ID == "" {
			continue
		}
		go func() {
			q := url.Values{"name": {u.s.cfg.Name}, "id": {m.ID}}
			dctx, dcancel := context.WithTimeout(ctx, 20*time.Second)
			copts := &websocket.DialOptions{HTTPClient: u.client, HTTPHeader: http.Header{"Authorization": {connAuth(m.ID)}}}
			c, _, err := websocket.Dial(dctx, base+"/ws/node/conn?"+q.Encode(), copts)
			dcancel()
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("主机要的连接没拨成: %v", err)
				}
				return
			}
			// 这一次连接断了（ctx 取消），上面的请求跟着一起断：终端页的 tmux 客户端自己退出，别的请求报错
			nc := newWSConn(ctx, c)
			select {
			case u.ln.ch <- nc:
			case <-ctx.Done():
				nc.Close()
			}
		}()
	}
}

// forward：把一条通知报给主机。没连着就算了（返回 false）
func (u *nodeUplink) forward(n Notice) bool {
	u.mu.Lock()
	ctl, ctx := u.ctl, u.ctx
	u.mu.Unlock()
	if ctl == nil {
		return false
	}
	msg, _ := json.Marshal(linkMsg{T: "notice", Notice: &n})
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return ctl.Write(wctx, websocket.MessageText, msg) == nil
}

// route：主机的地址（ws:// 或 wss:// 开头，后面接路径）。经 SSH 的话先把隧道架起来，ctx 取消时拆掉
func (u *nodeUplink) route(ctx context.Context) (string, error) {
	hub, err := url.Parse(u.s.cfg.Hub)
	if err != nil || hub.Host == "" || (hub.Scheme != "http" && hub.Scheme != "https") {
		return "", errors.New("RCWEB_HUB 要写成 http://地址:端口 的样子: " + u.s.cfg.Hub)
	}
	scheme := map[string]string{"http": "ws", "https": "wss"}[hub.Scheme]
	prefix := strings.TrimRight(hub.Path, "/")
	if u.s.cfg.HubSSH == "" {
		return scheme + "://" + hub.Host + prefix, nil
	}
	if hub.Scheme != "http" {
		return "", errors.New("经 SSH 连主机时 RCWEB_HUB 写主机上本地的地址（http://127.0.0.1:端口）")
	}
	target := hub.Host
	if hub.Port() == "" {
		target = net.JoinHostPort(hub.Hostname(), "80")
	}
	port, err := freePort()
	if err != nil {
		return "", err
	}
	local := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	// 远端跑一个 cat、标准输入接在本进程上：rcweb 怎么死的（哪怕被 kill -9）管道都会关，cat 读到头退出，ssh 跟着退，
	// 不会留一个占着端口的孤儿。ControlMaster=no：隧道自己一条连接，不挂在别人共用的那条上
	cmd := exec.Command("ssh", "-T", "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes", "-o", "ConnectTimeout=20",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3", "-o", "ControlMaster=no", "-o", "ControlPath=none",
		"-L", local+":"+target, u.s.cfg.HubSSH, "cat")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("起 ssh 失败: %w", err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	go func() {
		select {
		case <-ctx.Done():
			stdin.Close()
			_ = cmd.Process.Kill()
		case <-exited:
		}
	}()
	deadline := time.After(45 * time.Second)
	for {
		if c, err := net.DialTimeout("tcp", local, time.Second); err == nil {
			c.Close()
			return "ws://" + local + prefix, nil
		}
		select {
		case <-exited:
			return "", fmt.Errorf("ssh %s 没连上: %s", u.s.cfg.HubSSH, oneLine(stderr.String(), 200))
		case <-deadline:
			return "", fmt.Errorf("ssh %s 一直没把隧道架起来", u.s.cfg.HubSSH)
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// authHeader：别的请求（下载新版本）带的 Authorization
func (u *nodeUplink) authHeader(ctx context.Context, what string) (string, error) {
	if u.s.cfg.NodeKey != "" {
		h, _ := signNode(u.s.cfg.NodeKey, u.s.cfg.Name, what, time.Now())
		return h, nil
	}
	tok, err := u.loadToken(ctx)
	if err != nil {
		return "", err
	}
	return "Bearer " + tok, nil
}

// hubErr：主机应答里的那句错误（{"error": …}）
func hubErr(resp *http.Response) string {
	if resp.Body == nil {
		return resp.Status
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
	var v struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &v) == nil && v.Error != "" {
		return v.Error
	}
	return resp.Status
}

// loadToken：主机认节点的 token。RCWEB_NODE_TOKEN 给了就用它；经 SSH 连的顺着 SSH 去主机上读那个文件
func (u *nodeUplink) loadToken(ctx context.Context) (string, error) {
	if t := u.s.cfg.NodeToken; t != "" {
		return t, nil
	}
	u.mu.Lock()
	tok := u.token
	u.mu.Unlock()
	if tok != "" {
		return tok, nil
	}
	if u.s.cfg.HubSSH == "" {
		return "", errors.New("没有 RCWEB_NODE_TOKEN（主机上 ~/.local/state/rcweb/node-token 里的那一串）")
	}
	tctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	// 路径是相对主机上的家目录的；ssh 会把参数拼成一行交给那边的 shell
	out, err := exec.CommandContext(tctx, "ssh", "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=20",
		u.s.cfg.HubSSH, "cat -- "+shq(u.s.cfg.HubTokenFile)).Output()
	tok = strings.TrimSpace(string(out))
	if err != nil || len(tok) < 24 {
		return "", fmt.Errorf("在 %s 上没读到 %s（那边的 rcweb 升级到支持节点的版本了吗？）", u.s.cfg.HubSSH, u.s.cfg.HubTokenFile)
	}
	u.mu.Lock()
	u.token = tok
	u.mu.Unlock()
	return tok, nil
}
