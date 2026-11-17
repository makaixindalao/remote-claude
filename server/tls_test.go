package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTestCert(t *testing.T, dir, cn string, mtime time.Time) (string, string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	if strings.Contains(cn, ".") {
		tpl.DNSNames = []string{cn}
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	must(t, err)
	kb, err := x509.MarshalECPrivateKey(k)
	must(t, err)
	cert, key := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	must(t, os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600))
	must(t, os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644))
	must(t, os.Chtimes(cert, mtime, mtime))
	return cert, key
}

// 同一个端口：https 照常，明文 http 跳到 https；证书文件换了自己用新的
func TestServeTLS(t *testing.T) {
	dir := t.TempDir()
	cert, key := writeTestCert(t, dir, "first", time.Now().Add(-time.Minute))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	addr := l.Addr().String()
	l.Close()
	srv := &http.Server{Addr: addr, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hello "+r.Proto) })}
	go func() { _ = serveTLS(srv, cert, key) }()
	defer srv.Close()

	insecure := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var resp *http.Response
	for i := 0; i < 50; i++ {
		if resp, err = insecure.Get("https://" + addr + "/x?y=1"); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	must(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "hello HTTP/1.1" || resp.TLS.PeerCertificates[0].Subject.CommonName != "first" {
		t.Fatalf("https: %q %s", body, resp.TLS.PeerCertificates[0].Subject.CommonName)
	}
	resp, err = insecure.Get("http://" + addr + "/x?y=1")
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPermanentRedirect || resp.Header.Get("Location") != "https://"+addr+"/x?y=1" {
		t.Fatalf("明文 http: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 续期：新证书放上去，半分钟内换上（测试里把上次检查的时间往前拨）
	writeTestCert(t, dir, "second", time.Now())
	fresh := func() string {
		c, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
		must(t, err)
		defer c.Close()
		return c.ConnectionState().PeerCertificates[0].Subject.CommonName
	}
	if cn := fresh(); cn != "first" {
		t.Fatalf("半分钟内不该重读: %s", cn)
	}
	rlOf(t, srv).checked = time.Time{}
	if cn := fresh(); cn != "second" {
		t.Fatalf("证书换了没用新的: %s", cn)
	}
	if !strings.Contains(fresh(), "second") {
		t.Fatal("换了以后又回去了")
	}
}

// rlOf：从 srv 的 TLS 配置里拿回 certReloader（测试用）
func rlOf(t *testing.T, srv *http.Server) *certReloader {
	t.Helper()
	for i := 0; i < 50 && srv.TLSConfig == nil; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	set, ok := testReloaders.Load(srv.TLSConfig)
	if !ok {
		t.Fatal("没找到证书重读器")
	}
	return set.(certSet)[0]
}

// 两张证书：带域名来的给域名那张，用 IP 来的（不带域名）、要的域名没有的给第一张
func TestServeTLSByName(t *testing.T) {
	ipCert, ipKey := writeTestCert(t, t.TempDir(), "ip", time.Now())
	nameCert, nameKey := writeTestCert(t, t.TempDir(), "claude.example.test", time.Now())
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	addr := l.Addr().String()
	l.Close()
	srv := &http.Server{Addr: addr, Handler: http.NotFoundHandler()}
	go func() { _ = serveTLS(srv, ipCert+", "+nameCert, ipKey+","+nameKey) }()
	defer srv.Close()
	cn := func(name string) string {
		var c *tls.Conn
		var err error
		for i := 0; i < 50; i++ {
			if c, err = tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, ServerName: name}); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		must(t, err)
		defer c.Close()
		return c.ConnectionState().PeerCertificates[0].Subject.CommonName
	}
	for name, want := range map[string]string{"": "ip", "claude.example.test": "claude.example.test", "other.example.test": "ip"} {
		if got := cn(name); got != want {
			t.Errorf("要 %q 给了 %s，应该是 %s", name, got, want)
		}
	}
	if _, err := newCertSet(ipCert+","+nameCert, ipKey); err == nil {
		t.Error("证书和私钥个数对不上，应该报错")
	}
}
