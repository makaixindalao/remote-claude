package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 右侧文件面板的「渲染」：HTML 走带令牌的预览地址（沙箱、只管自己那个目录），图片走 /api/raw
func TestPreview(t *testing.T) {
	root := t.TempDir()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	site := filepath.Join(root, "app", "site")
	must(t, os.MkdirAll(filepath.Join(site, "sub"), 0o755))
	write := func(rel, body string) {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644))
	}
	write("app/site/index.html", "<!doctype html>\n<html><head><title>x</title></head><body><script src=\"app.js\"></script></body></html>")
	write("app/site/app.js", "console.log(1)")
	write("app/site/sub/index.html", "<p>sub</p>")
	write("app/site/my page.html", "<p>hi</p>")
	write("app/secret.env", "TOKEN=1")
	write("app/logo.png", "\x89PNG\r\n\x1a\n")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	must(t, os.WriteFile(outside, []byte("no"), 0o644))
	must(t, os.Symlink(outside, filepath.Join(site, "leak.txt")))
	must(t, os.Symlink(filepath.Join(root, "app", "secret.env"), filepath.Join(site, "up.txt")))
	must(t, os.MkdirAll(filepath.Join(site, "trap"), 0o755))
	must(t, os.Symlink(filepath.Join(root, "app", "secret.env"), filepath.Join(site, "trap", "index.html")))

	s := newServer(&Config{Root: root, Password: "x"})
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	cookie := &http.Cookie{Name: cookieName, Value: s.auth.token(time.Now().Add(time.Hour).Unix())}
	get := func(path string, login bool) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest("GET", srv.URL+path, nil)
		must(t, err)
		if login {
			req.AddCookie(cookie)
		}
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(data)
	}

	// 换预览地址要登录；换来的地址不用
	if resp, _ := get("/api/preview?path=app/site/index.html", false); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("没登录也能换预览地址: %d", resp.StatusCode)
	}
	resp, body := get("/api/preview?path=app/site/index.html", true)
	var minted struct{ URL string }
	must(t, json.Unmarshal([]byte(body), &minted))
	if resp.StatusCode != 200 || !strings.HasPrefix(minted.URL, "/api/preview/") || !strings.HasSuffix(minted.URL, "/index.html") {
		t.Fatalf("预览地址: %d %s", resp.StatusCode, body)
	}
	base := strings.TrimSuffix(minted.URL, "index.html")

	resp, body = get(minted.URL, false)
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("预览页: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	// 沙箱：能跑脚本，但不能和页面同源；只有这一份 CSP（管页面的那份不能叠上来，否则内联脚本全被拦）
	csp := resp.Header.Values("Content-Security-Policy")
	if len(csp) != 1 || !strings.Contains(csp[0], "sandbox allow-scripts") || strings.Contains(csp[0], "allow-same-origin") ||
		strings.Contains(csp[0], "script-src") {
		t.Errorf("预览页的 CSP: %q", csp)
	}
	if resp.Header.Get("Content-Encoding") != "" {
		t.Errorf("预览的文件不该压缩（Range 会乱）: %s", resp.Header.Get("Content-Encoding"))
	}
	// 存储的替身放在 <head> 里最前面，<!doctype> 还在第一行
	if !strings.HasPrefix(body, "<!doctype html>\n<html><head><script>") || !strings.Contains(body, "localStorage") ||
		!strings.Contains(body, `<script src="app.js">`) {
		t.Errorf("往 HTML 里塞脚本的位置不对: %.120s", body)
	}

	// 旁边的文件、子目录、带空格的名字
	if resp, body := get(base+"app.js", false); resp.StatusCode != 200 || body != "console.log(1)" ||
		!strings.Contains(resp.Header.Get("Content-Type"), "javascript") {
		t.Errorf("相对地址的脚本: %d %q %s", resp.StatusCode, body, resp.Header.Get("Content-Type"))
	}
	if resp, body := get(base+"sub/", false); resp.StatusCode != 200 || !strings.Contains(body, "<p>sub</p>") {
		t.Errorf("目录给 index.html: %d %q", resp.StatusCode, body)
	}
	_, body = get("/api/preview?path="+strings.ReplaceAll(filepath.Join(site, "my page.html"), " ", "%20"), true)
	must(t, json.Unmarshal([]byte(body), &minted))
	if resp, body := get(minted.URL, false); resp.StatusCode != 200 || !strings.Contains(body, "<p>hi</p>") {
		t.Errorf("带空格的文件名: %s → %d", minted.URL, resp.StatusCode)
	}

	// 出不了这个目录：上一级的文件、指到外面的符号链接、指到目录外（哪怕还在根目录里）的链接、藏在 index.html 里的链接
	for _, p := range []string{"%2e%2e/secret.env", "..%2fsecret.env", "leak.txt", "up.txt", "trap/", "nope.js"} {
		if resp, body := get(base+p, false); resp.StatusCode != http.StatusNotFound || strings.Contains(body, "TOKEN") {
			t.Errorf("%s: %d %q", p, resp.StatusCode, body)
		}
	}
	// 「../」在浏览器里就把令牌顶掉了，落到没有令牌的地址上
	if resp, body := get("/api/preview/secret.env", false); resp.StatusCode == 200 && strings.Contains(body, "TOKEN") {
		t.Errorf("没有令牌也拿到了文件: %q", body)
	}

	// 令牌：改过的、过期的、别的进程签的都不认
	tok := strings.Split(strings.TrimPrefix(base, "/api/preview/"), "/")[0]
	bad := map[string]string{
		"改了目录": s.previewToken(filepath.Join(root, "app"), time.Now().Add(time.Hour))[:10] + tok[10:],
		"过期":   s.previewToken(site, time.Now().Add(-time.Minute)),
		"别人签的": newServer(&Config{Root: root, Password: "x"}).previewToken(site, time.Now().Add(time.Hour)),
		"没签名":  strings.Split(tok, ".")[0],
		"乱写的":  "abc.def",
	}
	for name, tk := range bad {
		if resp, _ := get("/api/preview/"+tk+"/index.html", false); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s的令牌: %d", name, resp.StatusCode)
		}
	}
	if dir, ok := s.previewDir(tok); !ok || dir != site {
		t.Errorf("令牌管的目录: %q %v", dir, ok)
	}

	// /api/raw：登录后取文件本身；直接打开也不跑脚本
	if resp, _ := get("/api/raw?path=app/logo.png", false); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("没登录取文件: %d", resp.StatusCode)
	}
	resp, body = get("/api/raw?path=app/logo.png", true)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || !strings.HasPrefix(body, "\x89PNG") {
		t.Errorf("图片: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	resp, body = get("/api/raw?path=app/site/index.html", true)
	csp = resp.Header.Values("Content-Security-Policy")
	if len(csp) != 1 || !strings.HasSuffix(csp[0], "sandbox") || strings.Contains(csp[0], "allow-scripts") || strings.Contains(body, "localStorage") {
		t.Errorf("/api/raw 的 HTML 不该能跑脚本、也不用塞东西: %q", csp)
	}
	// 根目录外的文件（~/.claude/plans、/tmp 里的）：绝对路径照样能看，面包屑写绝对路径而不是一串 ../
	if resp, body := get("/api/raw?path="+outside, true); resp.StatusCode != 200 || body != "no" {
		t.Errorf("根目录外的文件: %d %q", resp.StatusCode, body)
	}
	outsideReal, _ := filepath.EvalSymlinks(outside)
	resp, body = get("/api/file?path="+outside, true)
	var fd struct{ Path, Rel, Content string }
	must(t, json.Unmarshal([]byte(body), &fd))
	if resp.StatusCode != 200 || fd.Content != "no" || fd.Path != outsideReal || strings.Contains(fd.Rel, "..") {
		t.Errorf("/api/file 根目录外: %d %+v", resp.StatusCode, fd)
	}
	if resp, _ := get("/api/file?path="+filepath.Join(root, "nope.txt"), true); resp.StatusCode != http.StatusNotFound {
		t.Errorf("不存在的文件: %d", resp.StatusCode)
	}
	// 看文件内容的老接口照旧
	if resp, body := get("/api/file?path=app/site/app.js", true); resp.StatusCode != 200 || !strings.Contains(body, `"content":"console.log(1)"`) ||
		!strings.Contains(body, `"rel":"app/site/app.js"`) {
		t.Errorf("/api/file: %d %s", resp.StatusCode, body)
	}
}

func TestDisplayPath(t *testing.T) {
	home, _ := os.UserHomeDir()
	if h, err := filepath.EvalSymlinks(home); err == nil {
		home = h
	}
	root := filepath.Join(home, "workspace")
	for real, want := range map[string]string{
		filepath.Join(root, "a", "b.go"):                "a/b.go",
		filepath.Join(home, ".claude", "plans", "x.md"): "~/.claude/plans/x.md",
		"/etc/hosts": "/etc/hosts",
	} {
		if got := displayPath(root, real); got != want {
			t.Errorf("displayPath(%q) = %q, want %q", real, got, want)
		}
	}
}

func TestInjectShim(t *testing.T) {
	for in, wantBefore := range map[string]string{
		"<!DOCTYPE html><html lang=\"zh\"><HEAD data-x='1'><meta charset=utf-8>": "<!DOCTYPE html><html lang=\"zh\"><HEAD data-x='1'>",
		"<!doctype html><html><body>hi":                                          "<!doctype html><html>",
		"<!doctype html>\n<header>不是 head</header>":                              "<!doctype html>",
		"<p>裸的片段</p>":                                                            "",
	} {
		got := string(injectShim([]byte(in)))
		if !strings.HasPrefix(got, wantBefore+"<script>") || strings.Replace(got, previewShim, "", 1) != in {
			t.Errorf("%q → %.80q", in, got)
		}
	}
}

func TestPreviewFilePath(t *testing.T) {
	for p, want := range map[string]bool{
		"/api/preview/tok.sig/index.html": true, "/api/preview/tok.sig/a/b%20c.css": true, "/api/preview/tok.sig/sub/": true,
		"/api/preview": false, "/api/tmux": false, "/api/preview/../tmux": false, "/api/preview/t/./x": false,
		"/api/preview/t//x": false, "/api/previewx/t/x": false,
	} {
		if previewFilePath(p) != want {
			t.Errorf("%s: want %v", p, want)
		}
	}
}
