package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// 多台机器：页面只开这一台（主机，比如 VPS）上的 rcweb，别的机器（节点，比如家里的 Mac）上的 tmux 也在这儿看、在这儿用。
//
// 节点在 NAT 后面，主机连不过去，所以反过来：节点上也跑一份 rcweb（配了 RCWEB_HUB，见 node_link.go），它主动连到主机上
// 挂着；页面要节点的东西时发到主机的 /n/<节点名>/api/…、/n/<节点名>/ws/…，主机顺着节点连过来的连接原样转过去。
// 节点那边接到的就是一个普通的 rcweb 请求 —— 对话、终端、会话记录、上传，全都是它自己那套，主机一行都不用懂。
//
// 连接是两种 WebSocket，都是节点拨出来的：
//
//	/ws/node/link  控制连接，一直挂着。主机要一条数据连接时在上面说一声（dial <id>），节点做完了 / 等你回答的通知也从这儿报上来
//	/ws/node/conn  数据连接，节点听到 dial 就拨一条回来。主机把它当成一条通往节点的 TCP 连接，在上面讲普通的 HTTP
//	                （空闲的留着复用），WebSocket 也从上面过
//
// 认节点靠 token：主机第一次启动时生成在 $RCWEB_STATE_DIR/node-token（或者自己定 RCWEB_NODE_TOKEN），节点连的时候带上。
// 页面这边的请求照常要登录：能登录主机的人，就能操作连上来的每一台节点。

const (
	nodeTokenFile = "node-token"
	nodeDialWait  = 10 * time.Second // 说了 dial 以后等节点拨回来多久
	nodePing      = 20 * time.Second // 控制连接上多久探一次活：节点合上盖子睡了不会说再见
	machinesFresh = 3 * time.Second  // 节点的 tmux 列表在主机上留多久

	// 问节点有哪些会话：页面最多等多久（手里有上次的就只等一小会儿，答到了下次再换上），这一问本身最多等多久，
	// 一直问不出来时上次的还能用多久
	machinesWait  = 5 * time.Second
	machinesSoon  = 1500 * time.Millisecond
	machinesAsk   = 20 * time.Second
	machinesStale = 2 * time.Minute
)

// 节点名出现在页面的地址里（#/@macs/…、/n/macs/…）
var nodeNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)

// machineName：这台机器在页面上叫什么。RCWEB_NAME 没设就用主机名的第一段
func machineName(configured string) string {
	name := configured
	if name == "" {
		host, _ := os.Hostname()
		name, _, _ = strings.Cut(host, ".")
	}
	name = strings.Trim(regexp.MustCompile(`[^A-Za-z0-9_-]+`).ReplaceAllString(name, "-"), "-_")
	if len(name) > 32 {
		name = name[:32]
	}
	if !nodeNameRe.MatchString(name) {
		return "rcweb"
	}
	return name
}

// loadNodeToken：主机认节点用的 token。环境变量里给了就用它，否则读 node-token，没有就生成一个
func loadNodeToken(configured string) (string, error) {
	if configured != "" {
		if len(configured) < 24 {
			return "", errors.New("RCWEB_NODE_TOKEN 太短（至少 24 个字符）")
		}
		return configured, nil
	}
	path := filepath.Join(stateDir(), nodeTokenFile)
	if data, err := os.ReadFile(path); err == nil {
		if tok := strings.TrimSpace(string(data)); len(tok) >= 24 {
			return tok, nil
		}
		return "", errors.New(path + " 格式不对，删掉它重启 rcweb 会重新生成")
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", err
	}
	return tok, nil
}

// linkMsg：控制连接上的一句话
type linkMsg struct {
	T      string  `json:"t"`                // dial（主机 → 节点）/ notice（节点 → 主机）
	ID     string  `json:"id,omitempty"`     // dial：这条数据连接的号，节点拨回来时带上
	Notice *Notice `json:"notice,omitempty"` // notice：节点上的 CLI 做完了 / 等你回答 / 出错了
}

type nodeHub struct {
	s      *Server
	token  string        // 旧方式（经 SSH）的节点共用的 token
	reg    *nodeRegistry // 登记了的机器，各有各的钥匙（node_registry.go）
	nonces nonceCache    // 收过的签名随机数（node_auth.go）
	rel    releaseCache  // 放着给节点升级用的新版本（node_upgrade.go）

	mu    sync.Mutex
	links map[string]*nodeLink
	seen  map[string]int64 // 连上过、现在不在线的节点 → 什么时候掉的（毫秒）。只记在内存里
}

// nodeLink：一台连着的节点
type nodeLink struct {
	name  string
	inst  string // 节点那个进程自己报的号：同一个号再连上来是重连，不同的号是另一台机器（或者那台的 rcweb 重启了）
	os    string
	arch  string
	build string // 节点跑的版本（自己报的）
	addr  string // 从哪个地址连上来的
	sess  string // 用钥匙签名连上来的：这一次连接的会话钥匙，数据连接拿它签（node_auth.go）；旧方式的是空
	since int64
	ctl   *websocket.Conn
	ctx   context.Context // 控制连接断了就取消，数据连接跟着一起断
	stop  context.CancelFunc
	proxy *httputil.ReverseProxy
	http  *http.Client // 主机自己问节点（列它的 tmux）

	dials atomic.Int64 // 一共要过几条数据连接（空闲的会复用，这个数应该远小于请求数）

	mu      sync.Mutex
	waiting map[string]chan net.Conn // 说了 dial、还没拨回来的
	tmux    []TmuxSession            // 上次问到的 tmux 会话（没问到过是 nil）
	tmuxAt  time.Time                // 什么时候问到的
	asking  chan struct{}            // 正在问：问完（不管成没成）关掉
}

func newNodeHub(s *Server) *nodeHub {
	h := &nodeHub{s: s, links: map[string]*nodeLink{}, seen: map[string]int64{}, reg: newNodeRegistry(stateDir())}
	tok, err := loadNodeToken(s.cfg.NodeToken)
	if err != nil {
		log.Printf("别的机器连不上来: %v", err)
	}
	h.token = tok
	return h
}

// authed：旧方式的共用 token（Authorization: Bearer …）
func (h *nodeHub) authed(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && h.token != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(h.token)) == 1
}

func (h *nodeHub) link(name string) *nodeLink {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.links[name]
}

// GET /ws/node/link?name=<节点名>&inst=<进程的号>&os=<系统>：节点的控制连接。同一个进程又连上来（网断了重连）就把旧的顶掉；
// 同名、不同进程的不收 —— 两台机器起了一样的名字的话，互相顶来顶去谁都用不了。那台的 rcweb 重启了也是不同进程，
// 要等旧连接探活失败（半分钟以内）才连得上，它自己会一直重试
func (h *nodeHub) handleLink(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := q.Get("name")
	sess := ""
	if !h.authed(r) {
		sig, key, err := h.verifyNode(r, "link")
		if err != nil {
			writeErr(w, http.StatusUnauthorized, err.Error())
			return
		}
		if sig.Name != name {
			writeErr(w, http.StatusUnauthorized, "签名里的名字和连接的名字不一样")
			return
		}
		// 回一句只有知道这把钥匙才算得出的话：节点据此确认连的真是主机
		w.Header().Set(hubProofHeader, hubProof(key, sig))
		sess = linkSessionKey(key, sig)
	}
	if !nodeNameRe.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "节点名只能是字母、数字、- 和 _（32 个以内）: "+name)
		return
	}
	if old := h.link(name); old != nil && old.inst != q.Get("inst") {
		writeErr(w, http.StatusConflict, "已经有一台叫 "+name+" 的机器连着")
		return
	}
	if rel := h.release(); rel.Build != "" {
		w.Header().Set(releaseHeader, rel.Build) // 版本不一样的节点自己升级（node_upgrade.go）
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	l := &nodeLink{name: name, inst: q.Get("inst"), os: oneLine(q.Get("os"), 20), arch: oneLine(q.Get("arch"), 20), build: oneLine(q.Get("build"), 80),
		addr: clientIP(r), sess: sess, since: time.Now().UnixMilli(), ctl: conn, ctx: ctx, stop: stop,
		waiting: map[string]chan net.Conn{}}
	h.reg.touch(name, l.os, l.arch, l.build)
	l.setup()

	h.mu.Lock()
	old := h.links[name]
	h.links[name] = l
	delete(h.seen, name)
	h.mu.Unlock()
	if old != nil {
		old.stop()
	}
	log.Printf("节点 %s 连上了（%s）", name, clientIP(r))
	defer func() {
		h.mu.Lock()
		if h.links[name] == l {
			delete(h.links, name)
			h.seen[name] = time.Now().UnixMilli()
		}
		h.mu.Unlock()
		l.http.CloseIdleConnections()
		log.Printf("节点 %s 断开了", name)
	}()

	go func() {
		t := time.NewTicker(nodePing)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				pctx, cancel := context.WithTimeout(ctx, nodePing/2)
				err := conn.Ping(pctx)
				cancel()
				if err != nil {
					stop()
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var m linkMsg
		if json.Unmarshal(data, &m) == nil && m.T == "notice" && m.Notice != nil {
			h.s.nodeNotice(name, *m.Notice)
		}
	}
}

// doneConn：数据连接用完（Close）时说一声，handleConn 好返回
type doneConn struct {
	net.Conn
	once sync.Once
	done chan struct{}
}

func (c *doneConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

// GET /ws/node/conn?name=<节点名>&id=<号>：节点听到 dial 拨回来的数据连接
func (h *nodeHub) handleConn(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	l := h.link(q.Get("name"))
	if !h.authed(r) {
		// 用钥匙连上来的节点：拿这一次控制连接的会话钥匙签主机给的那个一次性号
		sig, ok := parseNodeAuth(r.Header.Get("Authorization"))
		if !ok || l == nil || l.sess == "" || sig.ID != q.Get("id") || sig.Name != l.name || !macEqual(sig.Mac, nodeMAC(l.sess, "conn", sig.ID)) {
			writeErr(w, http.StatusUnauthorized, "token 不对")
			return
		}
	}
	var ch chan net.Conn
	if l != nil {
		l.mu.Lock()
		ch = l.waiting[q.Get("id")]
		delete(l.waiting, q.Get("id"))
		l.mu.Unlock()
	}
	if ch == nil {
		writeErr(w, http.StatusNotFound, "没人在等这条连接")
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	c := &doneConn{Conn: newWSConn(l.ctx, conn), done: make(chan struct{})}
	ch <- c // 有一格缓冲，等的人走了也不会卡在这（见 dial）
	select {
	case <-c.done:
	case <-l.ctx.Done():
	}
}

var errNodeGone = errors.New("节点断开了")

// dial：要一条通往节点的连接 —— 在控制连接上说一声，等它拨回来
func (l *nodeLink) dial(ctx context.Context) (net.Conn, error) {
	l.dials.Add(1)
	id := randHex(12)
	ch := make(chan net.Conn, 1)
	l.mu.Lock()
	l.waiting[id] = ch
	l.mu.Unlock()
	msg, _ := json.Marshal(linkMsg{T: "dial", ID: id})
	// 不能拿请求的 ctx 去写：页面那头一取消，库会把整条控制连接关掉
	wctx, cancel := context.WithTimeout(l.ctx, 5*time.Second)
	err := l.ctl.Write(wctx, websocket.MessageText, msg)
	cancel()
	if err == nil {
		t := time.NewTimer(nodeDialWait)
		defer t.Stop()
		select {
		case c := <-ch:
			return c, nil
		case <-ctx.Done():
			err = ctx.Err()
		case <-l.ctx.Done():
			err = errNodeGone
		case <-t.C:
			err = errors.New("节点没有拨回来")
		}
	}
	l.mu.Lock()
	delete(l.waiting, id)
	l.mu.Unlock()
	go func() { // 刚好这时候拨回来的：没人要了，关掉
		select {
		case c := <-ch:
			c.Close()
		case <-time.After(nodeDialWait):
		}
	}()
	return nil, err
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// 节点应答里这几个头主机自己已经设了（securityHeaders）。X-Rcweb-Build 尤其不能透传：页面跑的是主机这份前端，
// 拿节点那份的版本一比就会以为自己旧了、刷个不停
var nodeDropHeaders = []string{"Content-Security-Policy", "X-Content-Type-Options", "Referrer-Policy", "X-Rcweb-Build"}

func (l *nodeLink) setup() {
	tr := &http.Transport{
		DialContext:         func(ctx context.Context, _, _ string) (net.Conn, error) { return l.dial(ctx) },
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     time.Minute,
		DisableCompression:  true, // 压不压由页面和节点自己商量，主机原样转
	}
	l.http = &http.Client{Transport: tr, Timeout: machinesAsk}
	l.proxy = &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", "node"
			rest := nodeRest(pr.In.URL.EscapedPath())
			pr.Out.URL.RawPath = rest
			pr.Out.URL.Path, _ = url.PathUnescape(rest)
			pr.Out.Host = pr.In.Host
			pr.Out.Header.Del("Cookie") // 主机的登录 cookie 不往外带
			pr.Out.Header.Del(hookHeaderName)
		},
		ModifyResponse: func(resp *http.Response) error {
			for _, k := range nodeDropHeaders {
				// 节点上的文件本身（预览、图片）带的是它自己的沙箱 CSP，得留着；主机那份在 routes 里已经拿掉了
				if k == "Content-Security-Policy" && rawPath(resp.Request.URL.EscapedPath()) {
					continue
				}
				resp.Header.Del(k)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				log.Printf("转给节点 %s 失败: %s %v", l.name, r.URL.Path, err)
			}
			writeErr(w, http.StatusBadGateway, l.name+" 没连上")
		},
	}
}

// nodeRest：/n/<节点名>/api/… 里节点名后面那一截（还是转义着的）
func nodeRest(escaped string) string {
	rest := strings.TrimPrefix(escaped, "/n/")
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[i:]
	}
	return "/"
}

// nodePath：能转给节点 / 节点肯从主机那边收的路径。只有接口和 WebSocket；hooks 的回调、登录、节点自己的连接入口不算
func nodePath(p string) bool {
	if !strings.HasPrefix(p, "/api/") && !strings.HasPrefix(p, "/ws/") {
		return false
	}
	return p != "/api/hook" && p != "/api/login" && p != "/api/logout" && !strings.HasPrefix(p, "/ws/node/")
}

// /n/{node}/…：页面要节点的东西，转过去
func (h *nodeHub) handleProxy(w http.ResponseWriter, r *http.Request) {
	name, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/n/"), "/")
	if !nodePath("/" + rest) {
		writeErr(w, http.StatusNotFound, "没有这个接口")
		return
	}
	l := h.link(name)
	if l == nil {
		writeErr(w, http.StatusBadGateway, name+" 没连上")
		return
	}
	l.proxy.ServeHTTP(w, r)
}

// sessions：节点上的 tmux 会话，留一小会儿。没问出来（节点忙、网断了一下）不等于一个都没有：先给上次问到的，
// 太久没问到才是 nil（不知道）。几个页面同时来只问一遍，哪个页面走了也不打断这一问
func (l *nodeLink) sessions(ctx context.Context) []TmuxSession {
	l.mu.Lock()
	if l.tmux != nil && time.Since(l.tmuxAt) < machinesFresh {
		defer l.mu.Unlock()
		return l.tmux
	}
	if l.asking == nil {
		l.asking = make(chan struct{})
		go l.askSessions(l.asking)
	}
	done, wait := l.asking, machinesWait
	if l.tmux != nil && time.Since(l.tmuxAt) < machinesStale {
		wait = machinesSoon
	}
	l.mu.Unlock()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	case <-ctx.Done():
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Since(l.tmuxAt) > machinesStale {
		return nil
	}
	return l.tmux
}

func (l *nodeLink) askSessions(done chan struct{}) {
	list, err := l.fetchSessions()
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == nil {
		l.tmux, l.tmuxAt = list, time.Now()
	} else if l.ctx.Err() == nil {
		log.Printf("问节点 %s 有哪些会话失败: %v", l.name, err)
	}
	l.asking = nil
	close(done)
}

func (l *nodeLink) fetchSessions() ([]TmuxSession, error) {
	req, err := http.NewRequestWithContext(l.ctx, http.MethodGet, "http://node/api/tmux", nil)
	if err != nil {
		return nil, err
	}
	resp, err := l.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(resp.Status)
	}
	list := []TmuxSession{}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, err
	}
	if list == nil { // 节点回的是 null
		list = []TmuxSession{}
	}
	return list, nil
}

// Machine：页面上能选的一台机器。Host 是地址里用的那个：空 = 打开的这台自己，别的是节点名
type Machine struct {
	Host   string `json:"host"`
	Name   string `json:"name"`
	Online bool   `json:"online"`
	OS     string `json:"os,omitempty"`
	Build  string `json:"build,omitempty"`
	Since  int64  `json:"since,omitempty"` // 节点：什么时候连上 / 掉线的
	// 上面的 tmux 会话。没有（null）= 没取：页面正看着的那台（它自己另拉一份更全的）、掉线的、没问出来的
	Sessions []TmuxSession `json:"sessions"`
}

// GET /api/machines?at=<页面正看着的那台>：这台和连上来的节点，各自有哪些 tmux 会话。
// 侧栏的机器列表、别的机器上的对话、标签页上的「等你回答」都靠它
func (s *Server) handleMachines(w http.ResponseWriter, r *http.Request) {
	at, skip := "", false
	if v, ok := r.URL.Query()["at"]; ok && len(v) > 0 {
		at, skip = v[0], true
	}
	var out []Machine
	if !s.cfg.HubOnly { // 只当网页主机的不算一台机器：它不跑对话
		self := Machine{Name: s.cfg.Name, Online: true, OS: runtime.GOOS, Build: buildID}
		if !skip || at != "" {
			self.Sessions = s.tmuxSessions()
		}
		out = append(out, self)
	}
	if s.nodes == nil {
		writeJSON(w, out)
		return
	}
	h := s.nodes
	h.mu.Lock()
	var links []*nodeLink
	for _, l := range h.links {
		links = append(links, l)
	}
	listed := map[string]bool{}
	for name, gone := range h.seen {
		out = append(out, Machine{Host: name, Name: name, Since: gone})
		listed[name] = true
	}
	for _, l := range links {
		listed[l.name] = true
	}
	h.mu.Unlock()
	// 登记了、主机这次起来以后还没连上过的：也列出来，标着没连上
	for _, e := range h.reg.list() {
		if !listed[e.Name] {
			out = append(out, Machine{Host: e.Name, Name: e.Name, OS: e.OS, Build: e.Build, Since: e.Seen})
		}
	}
	ms := make([]Machine, len(links))
	var wg sync.WaitGroup
	for i, l := range links {
		ms[i] = Machine{Host: l.name, Name: l.name, Online: true, OS: l.os, Build: l.build, Since: l.since}
		if skip && at == l.name {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ms[i].Sessions = l.sessions(r.Context())
		}()
	}
	wg.Wait()
	out = append(out, ms...)
	from := 1 // 主机自己（列着的话）排第一个，节点按设置 → 机器里排的顺序（machine_order.go）
	if s.cfg.HubOnly {
		from = 0
	}
	byOrder := s.machineCmp()
	slices.SortStableFunc(out[from:], func(a, b Machine) int { return byOrder(a.Name, b.Name) })
	if out == nil {
		out = []Machine{}
	}
	writeJSON(w, out)
}

// nodeNotice：节点报上来的通知，按主机的设置发出去。点开是那台节点上的对话
func (s *Server) nodeNotice(node string, n Notice) {
	if !slices.Contains(noticeKinds, n.Kind) {
		return
	}
	if !validTmuxName(n.Tmux) {
		n.Tmux = ""
	}
	n.Node = node
	n.Title = oneLine(n.Title, 120) + " · " + node
	if body := []rune(n.Body); len(body) > 600 {
		n.Body = string(body[:600])
	}
	s.notify(n)
}
