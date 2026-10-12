package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// 右侧文件面板的「渲染」要用的两个接口：把工作区里的文件按原样（原始字节、对应的 Content-Type）发出去。
//
//   GET /api/raw?path=&cwd=&project=        登录后取一个文件。Markdown 里的图片用
//   GET /api/preview?path=&cwd=&project=    登录后换一个预览地址 /api/preview/<令牌>/<文件名>
//   GET /api/preview/<令牌>/<相对路径>        不看登录，只认令牌。HTML 文件在 iframe 里渲染用
//
// 工作区里的 HTML 不能和 rcweb 的页面同源跑：它的脚本会拿着登录态调所有接口（开终端、发消息）。所以：
//   - 页面用 <iframe sandbox>（不给 allow-same-origin）装它；应答自己也带 CSP sandbox，
//     单独在新标签页里打开同一个地址照样在沙箱里
//   - 沙箱里的页面取它旁边的 css / js / 图片时带不了 cookie（SameSite=Strict，沙箱里发的请求算跨站），
//     所以把凭证放进地址：令牌只管 HTML 所在的那个目录（和它下面的），相对地址自然落在同一个前缀底下，
//     而「../」会把令牌那一段顶掉，出不了这个目录
//   - 令牌 = 过期时间 + 目录，HMAC 签名；key 每次启动随机生成，服务端什么都不用存，重启后旧的全部作废

const (
	previewTTL = 24 * time.Hour
	// 要往里塞脚本（见 previewShim）的 HTML 得整个读进来，太大的就原样发
	maxShimBytes = 16 << 20

	// 取来当图片看的：什么脚本都不给跑
	rawCSP = "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; sandbox"
	// 预览的页面：脚本、表单、弹窗照常，但没有 allow-same-origin（拿不到 rcweb 的登录态），也不能把外面的页面导航走
	previewCSP = "sandbox allow-scripts allow-forms allow-modals allow-popups allow-popups-to-escape-sandbox allow-downloads; " +
		"frame-ancestors 'self'"
)

func newPreviewKey() []byte {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err) // 没有随机数就没有安全可言
	}
	return key
}

// rawPath：这些路径发的是工作区里的文件本身，CSP 由它们自己定、不压缩（要支持 Range）
func rawPath(p string) bool {
	return p == "/api/raw" || strings.HasPrefix(p, "/api/preview/")
}

// previewFilePath：是不是「认令牌的预览地址」，而且写得规规矩矩（没有 . / .. / 连着的斜杠）。
// 主机对这种地址不看登录就转给节点，所以宁可严一点
func previewFilePath(escaped string) bool {
	return strings.HasPrefix(escaped, "/api/preview/") && path.Clean(escaped) == strings.TrimSuffix(escaped, "/")
}

func (s *Server) previewToken(dir string, exp time.Time) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(exp.Unix(), 10) + "\n" + dir))
	return payload + "." + base64.RawURLEncoding.EncodeToString(s.previewMAC(payload))
}

func (s *Server) previewMAC(payload string) []byte {
	m := hmac.New(sha256.New, s.previewKey)
	m.Write([]byte(payload))
	return m.Sum(nil)[:16]
}

// previewDir 验令牌，给出它管的目录
func (s *Server) previewDir(tok string) (string, bool) {
	payload, sig, ok := strings.Cut(tok, ".")
	if !ok {
		return "", false
	}
	mac, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(mac, s.previewMAC(payload)) {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return "", false
	}
	expStr, dir, ok := strings.Cut(string(raw), "\n")
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if !ok || err != nil || time.Now().Unix() > exp {
		return "", false
	}
	return dir, true
}

func (s *Server) handleRaw(w http.ResponseWriter, r *http.Request) {
	real, _, code, msg := s.resolveFile(r.URL.Query())
	if code != 0 {
		writeErr(w, code, msg)
		return
	}
	serveWorkspaceFile(w, r, real, rawCSP, false)
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	real, _, code, msg := s.resolveFile(r.URL.Query())
	if code != 0 {
		writeErr(w, code, msg)
		return
	}
	dir, name := filepath.Split(real)
	tok := s.previewToken(filepath.Clean(dir), time.Now().Add(previewTTL))
	writeJSON(w, map[string]string{"url": "/api/preview/" + tok + "/" + url.PathEscape(name)})
}

func (s *Server) handlePreviewFile(w http.ResponseWriter, r *http.Request) {
	dir, ok := s.previewDir(r.PathValue("tok"))
	if !ok {
		writeErr(w, http.StatusForbidden, "预览地址失效了，回到页面上重新打开这个文件")
		return
	}
	// Clean("/"+…) 先把 .. 压在目录里面；真正防跳出去的是解开符号链接后的比对
	real, ok := resolveIn(dir, filepath.Join(dir, filepath.FromSlash(path.Clean("/"+r.PathValue("rest")))))
	if ok {
		if fi, err := os.Stat(real); err == nil && fi.IsDir() {
			real, ok = resolveIn(dir, filepath.Join(real, "index.html")) // index.html 也可能是个指到外面的链接
		}
	}
	if !ok {
		writeErr(w, http.StatusNotFound, "找不到文件")
		return
	}
	serveWorkspaceFile(w, r, real, previewCSP, true)
}

// resolveIn 解开 p 的符号链接，解开后还在 dir 里才算数
func resolveIn(dir, p string) (string, bool) {
	real, err := filepath.EvalSymlinks(p)
	return real, err == nil && within(dir, real)
}

// serveWorkspaceFile 把一个文件原样发出去。shim：是 HTML 的话往里塞 previewShim
func serveWorkspaceFile(w http.ResponseWriter, r *http.Request, real, csp string, shim bool) {
	f, err := os.Open(real)
	if err != nil {
		writeErr(w, http.StatusNotFound, "找不到文件")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		writeErr(w, http.StatusNotFound, "找不到文件")
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", csp)
	h.Set("Cache-Control", "private, no-cache") // 文件随时在改：每次都问一下，没变就 304
	ctype := mime.TypeByExtension(strings.ToLower(filepath.Ext(real)))
	if ctype != "" {
		h.Set("Content-Type", ctype) // 认不出扩展名的留给 ServeContent 按内容猜
	}
	if shim && strings.HasPrefix(ctype, "text/html") && fi.Size() <= maxShimBytes {
		doc, err := io.ReadAll(f)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		http.ServeContent(w, r, "", fi.ModTime(), bytes.NewReader(injectShim(doc)))
		return
	}
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

// 沙箱里（没有 allow-same-origin）一碰 localStorage / sessionStorage / document.cookie 就抛异常，
// 记个主题、存个草稿的页面会整个白掉。给一份只活在内存里的顶上，页面照常跑，只是刷新后不记得
const previewShim = `<script>/* rcweb 预览：沙箱里没有存储，用内存里的顶一下 */(function(){` +
	`function mem(){var m=Object.create(null);return{getItem:function(k){return k in m?m[k]:null},` +
	`setItem:function(k,v){m[k]=String(v)},removeItem:function(k){delete m[k]},clear:function(){m=Object.create(null)},` +
	`key:function(i){var k=Object.keys(m)[i];return k===undefined?null:k},get length(){return Object.keys(m).length}}}` +
	`["localStorage","sessionStorage"].forEach(function(n){try{void window[n]}catch(e){` +
	`try{Object.defineProperty(window,n,{value:mem(),configurable:true})}catch(e2){}}});` +
	`try{void document.cookie}catch(e){try{Object.defineProperty(document,"cookie",` +
	`{get:function(){return""},set:function(){},configurable:true})}catch(e2){}}})()</script>`

var (
	headTagRe    = regexp.MustCompile(`(?i)<head(\s[^>]*)?>`)
	htmlTagRe    = regexp.MustCompile(`(?i)<html(\s[^>]*)?>`)
	doctypeTagRe = regexp.MustCompile(`(?i)<!doctype[^>]*>`)
)

// injectShim 把 previewShim 放到页面自己的脚本之前：<head> 里最前面；没写 <head> 就紧跟 <html>、<!doctype>
// （放在 <!doctype> 前面会让页面掉进怪异模式）；都没有就放最前面
func injectShim(doc []byte) []byte {
	head := doc[:min(len(doc), 64<<10)]
	at := 0
	for _, re := range []*regexp.Regexp{headTagRe, htmlTagRe, doctypeTagRe} {
		if loc := re.FindIndex(head); loc != nil {
			at = loc[1]
			break
		}
	}
	out := make([]byte, 0, len(doc)+len(previewShim))
	out = append(out, doc[:at]...)
	out = append(out, previewShim...)
	return append(out, doc[at:]...)
}
