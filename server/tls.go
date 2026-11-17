package main

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// 主机直接用 https 提供页面（RCWEB_TLS_CERT / RCWEB_TLS_KEY）。用在公网那台：443 被别的站占着、域名过不了备案，
// 只能拿 IP 证书（Let's Encrypt 的短期证书，几天一换），所以：
//   - 证书文件换了自己重读，不用重启（续期脚本只管把新文件放上去）
//   - 同一个端口上来的明文 http（以前存的 http:// 地址、手敲的）不报错，跳到 https 那个地址
//   - 可以挂几张证书（两个变量都用逗号隔开，一一对应）：按浏览器要的域名挑，用 IP 访问或者都对不上的用第一张

// testReloaders：测试里要拨证书检查的时间
var testReloaders sync.Map

// certReloader：按文件的修改时间重读证书，最多半分钟看一次
type certReloader struct {
	certFile, keyFile string

	mu      sync.Mutex
	cert    *tls.Certificate
	mtime   time.Time
	checked time.Time
}

func (c *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cert != nil && time.Since(c.checked) < 30*time.Second {
		return c.cert, nil
	}
	c.checked = time.Now()
	fi, err := os.Stat(c.certFile)
	if err != nil {
		if c.cert != nil {
			return c.cert, nil
		}
		return nil, err
	}
	if c.cert != nil && fi.ModTime().Equal(c.mtime) {
		return c.cert, nil
	}
	cert, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
	if err != nil {
		if c.cert != nil {
			log.Printf("新证书读不进来，接着用旧的: %v", err)
			return c.cert, nil
		}
		return nil, err
	}
	if cert.Leaf == nil {
		cert.Leaf, _ = x509.ParseCertificate(cert.Certificate[0])
	}
	if c.cert != nil {
		log.Printf("证书换了，用新的（%s）", c.certFile)
	}
	c.cert, c.mtime = &cert, fi.ModTime()
	return c.cert, nil
}

// certSet：几张证书，按浏览器要的域名（SNI）挑；没带域名（用 IP 访问）或者都对不上的，用第一张
type certSet []*certReloader

func newCertSet(certFiles, keyFiles string) (certSet, error) {
	certs, keys := strings.Split(certFiles, ","), strings.Split(keyFiles, ",")
	if len(certs) != len(keys) {
		return nil, errors.New("RCWEB_TLS_CERT 和 RCWEB_TLS_KEY 里的文件个数对不上")
	}
	var s certSet
	for i := range certs {
		rl := &certReloader{certFile: strings.TrimSpace(certs[i]), keyFile: strings.TrimSpace(keys[i])}
		if _, err := rl.get(nil); err != nil {
			return nil, errors.New("读不了证书 " + rl.certFile + ": " + err.Error())
		}
		s = append(s, rl)
	}
	return s, nil
}

func (s certSet) get(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if hello != nil && hello.ServerName != "" {
		for _, rl := range s[1:] {
			if c, err := rl.get(hello); err == nil && c.Leaf != nil && c.Leaf.VerifyHostname(hello.ServerName) == nil {
				return c, nil
			}
		}
	}
	return s[0].get(hello)
}

// chanListener：别人塞过来的连接，当成监听器交给 http.Server
type chanListener struct {
	ch     chan net.Conn
	addr   net.Addr
	closed chan struct{}
	once   sync.Once
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *chanListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *chanListener) Addr() net.Addr { return l.addr }

// peekConn：看过第一个字节的连接，读的时候先把它还回去
type peekConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// serveTLS：在 srv.Addr 上同时收 https 和明文 http —— 第一个字节是 0x16（TLS 握手）的走 https，别的回一个跳转
func serveTLS(srv *http.Server, certFiles, keyFiles string) error {
	set, err := newCertSet(certFiles, keyFiles)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	tlsLn := &chanListener{ch: make(chan net.Conn), addr: ln.Addr(), closed: make(chan struct{})}
	plainLn := &chanListener{ch: make(chan net.Conn), addr: ln.Addr(), closed: make(chan struct{})}
	srv.TLSConfig = &tls.Config{GetCertificate: set.get, MinVersion: tls.VersionTLS12}
	testReloaders.Store(srv.TLSConfig, set)
	// 不开 HTTP/2：终端、对话、节点连接都是 WebSocket，靠 HTTP/1.1 的升级（还要能接管连接）
	srv.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){}
	redirect := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Connection", "close")
			http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusPermanentRedirect)
		}),
	}
	go func() { _ = redirect.Serve(plainLn) }()
	srv.RegisterOnShutdown(func() { _ = redirect.Close(); _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				tlsLn.Close()
				plainLn.Close()
				return
			}
			go func() {
				_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
				br := bufio.NewReader(c)
				b, err := br.Peek(1)
				_ = c.SetReadDeadline(time.Time{})
				if err != nil {
					c.Close()
					return
				}
				pc := &peekConn{Conn: c, r: br}
				target := plainLn
				if b[0] == 0x16 {
					target = tlsLn
				}
				select {
				case target.ch <- pc:
				case <-target.closed:
					c.Close()
				}
			}()
		}
	}()
	return srv.ServeTLS(tlsLn, "", "")
}
