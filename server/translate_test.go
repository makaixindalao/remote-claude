package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestTranslateServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	return newServer(&Config{
		Root:      t.TempDir(),
		ClaudeDir: t.TempDir(),
		CodexDir:  t.TempDir(),
		GrokDir:   t.TempDir(),
		Password:  "secret-pass-1234",
	})
}

func TestTranslateConfigAndMasking(t *testing.T) {
	s := newTestTranslateServer(t)

	get := func(srv *Server) translateConfigView {
		w := httptest.NewRecorder()
		srv.handleTranslateConfig(w, httptest.NewRequest(http.MethodGet, "/api/translate/config", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET config status=%d body=%s", w.Code, w.Body.String())
		}
		var out translateConfigView
		must(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}
	post := func(body string) (int, map[string]any) {
		w := httptest.NewRecorder()
		s.handleTranslateConfigSave(w, httptest.NewRequest(http.MethodPost, "/api/translate/config", strings.NewReader(body)))
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	// 默认配置：未开启，思考与回复默认勾选，Google 免费引擎，replace 展示模式
	v := get(s)
	if v.Enabled || !v.Thinking || !v.Reply || v.Provider != "google" || v.Display != "replace" || v.HasAPIKey {
		t.Fatalf("unexpected default config: %+v", v)
	}

	// 局部更新 enabled 不影响其他字段
	code, _ := post(`{"enabled":true}`)
	if code != http.StatusOK {
		t.Fatalf("toggle enabled failed: %d", code)
	}
	v = get(s)
	if !v.Enabled || !v.Thinking || !v.Reply || v.Provider != "google" {
		t.Fatalf("after toggle: %+v", v)
	}

	// 保存 OpenAI 配置，校验明文 Key 不泄露且掩码正确
	code, resp := post(`{"provider":"openai","display":"bilingual","baseUrl":"https://api.example.com/v1","apiKey":"sk-test-secret-9876","model":"gpt-4o-mini","thinking":true,"reply":false}`)
	if code != http.StatusOK {
		t.Fatalf("save openai failed: %d %+v", code, resp)
	}
	if _, leaked := resp["apiKey"]; leaked {
		t.Fatalf("apiKey must not be returned in response: %+v", resp)
	}
	v = get(s)
	if v.Provider != "openai" || v.Display != "bilingual" || !v.HasAPIKey || v.APIKeyHint != "sk-•••9876" || v.Reply || !v.Thinking {
		t.Fatalf("unexpected openai config view: %+v", v)
	}

	// 再次局部更新（未传 apiKey）时保留已有密钥
	code, _ = post(`{"enabled":false}`)
	if code != http.StatusOK {
		t.Fatalf("partial update failed: %d", code)
	}
	if got := s.translateConfig().APIKey; got != "sk-test-secret-9876" {
		t.Fatalf("apiKey was lost on partial update: %q", got)
	}

	// 清除 Key
	code, _ = post(`{"clearApiKey":true}`)
	if code != http.StatusOK {
		t.Fatalf("clear api key failed: %d", code)
	}
	v = get(s)
	if v.HasAPIKey || v.APIKeyHint != "" {
		t.Fatalf("api key should be cleared: %+v", v)
	}

	// 非法参数拦截
	for name, body := range map[string]string{
		"坏引擎":        `{"provider":"unknown"}`,
		"坏展示方式":      `{"display":"popup"}`,
		"非 HTTP URL": `{"provider":"openai","baseUrl":"ftp://example.com","model":"m"}`,
		"缺 BaseURL":  `{"provider":"openai","baseUrl":"","model":"m"}`,
		"缺 Model":    `{"provider":"openai","baseUrl":"https://api.example.com/v1","model":""}`,
	} {
		if code, out := post(body); code != http.StatusBadRequest || out["error"] == "" {
			t.Errorf("%s: got %d %+v", name, code, out)
		}
	}
}

func TestTranslateGoogleMarkdownProtectionAndFallback(t *testing.T) {
	var calls atomic.Int32
	var forceLineMismatch atomic.Bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = r.ParseForm()
		q := r.FormValue("q")
		var out string
		if forceLineMismatch.Load() && strings.Contains(q, "\n") {
			// 模拟 Google 偶尔吞掉换行的场景
			out = "ZH:" + strings.ReplaceAll(q, "\n", " ")
		} else {
			lines := strings.Split(q, "\n")
			for i, l := range lines {
				lines[i] = "ZH:" + l
			}
			out = strings.Join(lines, "\n")
		}
		// 返回 Google translate_a/single 的嵌套数组结构
		payload := []any{
			[]any{[]any{out, q, nil, nil, 10}},
			nil,
			"en",
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer upstream.Close()

	s := newTestTranslateServer(t)
	s.translator.googleURL = upstream.URL

	src := strings.Join([]string{
		"## Summary",
		"- Check `server/chat.go` and [the docs](https://example.com/docs) for details.",
		"- Also inspect server/translate.go:42 and read/write permissions.",
		"",
		"```go",
		"func main() {",
		`    println("keep english code untouched")`,
		"}",
		"```",
		"",
		"> Note: visit https://example.org/help.",
	}, "\n")

	w := httptest.NewRecorder()
	body, _ := json.Marshal(map[string]string{"text": src})
	s.handleTranslate(w, httptest.NewRequest(http.MethodPost, "/api/translate", strings.NewReader(string(body))))
	if w.Code != http.StatusOK {
		t.Fatalf("translate failed: %d %s", w.Code, w.Body.String())
	}
	var res struct {
		Translated string `json:"translated"`
		Cached     bool   `json:"cached"`
		Provider   string `json:"provider"`
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &res))
	if res.Cached || res.Provider != "google" {
		t.Fatalf("unexpected meta: %+v", res)
	}
	// 验证：代码块原封不动、行内代码与链接与路径恢复完整、Markdown 前缀保留、read/write 没有被当成文件路径吞掉
	if !strings.Contains(res.Translated, "```go\nfunc main() {\n    println(\"keep english code untouched\")\n}\n```") {
		t.Fatalf("fenced code block altered:\n%s", res.Translated)
	}
	if !strings.Contains(res.Translated, "## ZH:Summary") {
		t.Errorf("heading prefix broken:\n%s", res.Translated)
	}
	if !strings.Contains(res.Translated, "`server/chat.go`") {
		t.Errorf("inline code not restored:\n%s", res.Translated)
	}
	if !strings.Contains(res.Translated, "](https://example.com/docs)") {
		t.Errorf("markdown link broken:\n%s", res.Translated)
	}
	if !strings.Contains(res.Translated, "server/translate.go:42") {
		t.Errorf("file path not preserved:\n%s", res.Translated)
	}
	if !strings.Contains(res.Translated, "> ZH:Note: visit https://example.org/help.") {
		t.Errorf("blockquote/url broken:\n%s", res.Translated)
	}
	if calls.Load() != 2 { // 代码块前 1 批 + 代码块后 1 批
		t.Errorf("expected 2 batched upstream calls, got %d", calls.Load())
	}

	// 二次请求命中缓存，不再打上游
	w2 := httptest.NewRecorder()
	s.handleTranslate(w2, httptest.NewRequest(http.MethodPost, "/api/translate", strings.NewReader(string(body))))
	must(t, json.Unmarshal(w2.Body.Bytes(), &res))
	if !res.Cached || calls.Load() != 2 {
		t.Fatalf("expected cache hit with no new upstream calls: cached=%v calls=%d", res.Cached, calls.Load())
	}

	// 验证换行数不匹配时自动回退为逐行翻译，不丢前缀
	forceLineMismatch.Store(true)
	src2 := "- First line\n- Second line"
	out2, _, err := s.translator.translate(t.Context(), TranslateConfig{Provider: "google"}, src2, true)
	must(t, err)
	if out2 != "- ZH:First line\n- ZH:Second line" {
		t.Fatalf("line mismatch fallback failed: %q", out2)
	}
}

func TestTranslateOpenAIAndCodeFallback(t *testing.T) {
	var dropPlaceholder atomic.Bool
	var gotAuth string
	var gotPath string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		must(t, json.NewDecoder(r.Body).Decode(&req))
		user := req.Messages[len(req.Messages)-1].Content
		content := "<think>internal thought</think>\n中文：" + user
		if dropPlaceholder.Load() && strings.Contains(user, "RCCODEBLOCK_") {
			// 模拟不听话的模型删掉了代码块占位符
			content = "中文：占位符被吞了"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{
				map[string]any{
					"message": map[string]any{"content": content},
				},
			},
		})
	}))
	defer upstream.Close()

	s := newTestTranslateServer(t)
	cfg := TranslateConfig{
		Provider: "openai",
		BaseURL:  upstream.URL + "/v1",
		APIKey:   "sk-openai-demo",
		Model:    "gpt-4o-mini",
	}

	src := "Intro line.\n\n```ts\nconst x = 1\n```\n\nOutro line."
	out, _, err := s.translator.translate(t.Context(), cfg, src, true)
	must(t, err)
	if gotPath != "/v1/chat/completions" || gotAuth != "Bearer sk-openai-demo" {
		t.Fatalf("unexpected upstream request: path=%q auth=%q", gotPath, gotAuth)
	}
	if strings.Contains(out, "<think>") {
		t.Fatalf("<think> tag should be stripped: %q", out)
	}
	if !strings.Contains(out, "```ts\nconst x = 1\n```") {
		t.Fatalf("code block not restored: %q", out)
	}

	// 模型删掉占位符时，自动退回到逐段翻译并保留原代码块
	dropPlaceholder.Store(true)
	out2, _, err := s.translator.translate(t.Context(), cfg, src, true)
	must(t, err)
	if !strings.Contains(out2, "```ts\nconst x = 1\n```") || !strings.Contains(out2, "中文：Intro line.") || !strings.Contains(out2, "中文：Outro line.") {
		t.Fatalf("fallback failed: %q", out2)
	}

	// 测试接口支持临时覆盖配置并复用已存密钥
	must(t, s.settings.update(func(v *Settings) {
		c := cfg
		v.Translate = &c
	}))
	dropPlaceholder.Store(false)
	w := httptest.NewRecorder()
	s.handleTranslateTest(w, httptest.NewRequest(http.MethodPost, "/api/translate/test", strings.NewReader(`{"provider":"openai"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("test endpoint failed: %d %s", w.Code, w.Body.String())
	}
	var testRes struct {
		OK         bool   `json:"ok"`
		Translated string `json:"translated"`
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &testRes))
	if !testRes.OK || !strings.Contains(testRes.Translated, "server/chat.go") {
		t.Fatalf("unexpected test result: %+v", testRes)
	}
}

func TestTranslateSingleflightDedup(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(60 * time.Millisecond)
		_ = r.ParseForm()
		q := r.FormValue("q")
		_ = json.NewEncoder(w).Encode([]any{[]any{[]any{"译:" + q, q}}})
	}))
	defer upstream.Close()

	s := newTestTranslateServer(t)
	s.translator.googleURL = upstream.URL

	var wg sync.WaitGroup
	results := make([]string, 6)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			out, _, err := s.translator.translate(t.Context(), TranslateConfig{Provider: "google"}, "Hello concurrent world", false)
			if err != nil {
				t.Errorf("goroutine %d err: %v", idx, err)
				return
			}
			results[idx] = out
		}(i)
	}
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 deduplicated upstream call, got %d", calls.Load())
	}
	for i, got := range results {
		if got != "译:Hello concurrent world" {
			t.Errorf("result[%d]=%q", i, got)
		}
	}
}

func TestTranslateHubOnlyAllowed(t *testing.T) {
	for _, p := range []string{"/api/translate", "/api/translate/config", "/api/translate/test"} {
		if !hubOnlyAllowed(p) {
			t.Errorf("expected %s to be allowed in hubOnly mode", p)
		}
	}
}

func TestTranslateVolcengine(t *testing.T) {
	fixedTime := time.Date(2026, 12, 18, 17, 15, 0, 0, time.UTC)
	const (
		ak = "AKLTdemoAccessKeyID1234"
		sk = "SKdemoAccessKeySecret9876"
	)

	var returnAPIError atomic.Bool
	var verifiedSig atomic.Bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		must(t, err)

		// 独立验算火山引擎 V4 HMAC-SHA256 签名
		xDate := r.Header.Get("X-Date")
		if xDate != "20261218T171500Z" {
			t.Errorf("unexpected X-Date: %q", xDate)
		}
		sum := sha256.Sum256(body)
		payloadHash := hex.EncodeToString(sum[:])
		if got := r.Header.Get("X-Content-Sha256"); got != payloadHash {
			t.Errorf("X-Content-Sha256 mismatch: got=%q want=%q", got, payloadHash)
		}
		canonHeaders := "content-type:application/json\nhost:" + r.Host + "\nx-content-sha256:" + payloadHash + "\nx-date:" + xDate + "\n"
		signedHeaders := "content-type;host;x-content-sha256;x-date"
		canonReq := strings.Join([]string{
			"POST",
			"/",
			"Action=TranslateText&Version=2020-06-01",
			canonHeaders,
			signedHeaders,
			payloadHash,
		}, "\n")
		canonSum := sha256.Sum256([]byte(canonReq))
		scope := "20261218/cn-north-1/translate/request"
		sts := strings.Join([]string{"HMAC-SHA256", xDate, scope, hex.EncodeToString(canonSum[:])}, "\n")
		hm := func(k []byte, s string) []byte {
			m := hmac.New(sha256.New, k)
			m.Write([]byte(s))
			return m.Sum(nil)
		}
		kSign := hm(hm(hm(hm([]byte(sk), "20261218"), "cn-north-1"), "translate"), "request")
		wantSig := hex.EncodeToString(hm(kSign, sts))
		wantAuth := "HMAC-SHA256 Credential=" + ak + "/" + scope + ", SignedHeaders=" + signedHeaders + ", Signature=" + wantSig
		if got := r.Header.Get("Authorization"); got != wantAuth {
			t.Errorf("Authorization mismatch:\n got: %s\nwant: %s", got, wantAuth)
		} else {
			verifiedSig.Store(true)
		}

		if returnAPIError.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ResponseMetadata": map[string]any{
					"Error": map[string]string{"Code": "SignatureDoesNotMatch", "Message": "invalid signature"},
				},
			})
			return
		}

		var req struct {
			TargetLanguage string   `json:"TargetLanguage"`
			TextList       []string `json:"TextList"`
		}
		must(t, json.Unmarshal(body, &req))
		if req.TargetLanguage != "zh" {
			t.Errorf("unexpected TargetLanguage: %q", req.TargetLanguage)
		}
		list := make([]map[string]string, len(req.TextList))
		for i, s := range req.TextList {
			list[i] = map[string]string{"Translation": "火山:" + s}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"TranslationList": list})
	}))
	defer upstream.Close()

	s := newTestTranslateServer(t)
	s.translator.volcURL = upstream.URL + "/?Action=TranslateText&Version=2020-06-01"
	s.translator.now = func() time.Time { return fixedTime }

	// 缺少 AK / SK 校验拦截
	for name, body := range map[string]string{
		"缺 AK": `{"provider":"volc","volcAccessKeyId":"","volcAccessKeySecret":"secret"}`,
		"缺 SK": `{"provider":"volc","volcAccessKeyId":"AK123","volcAccessKeySecret":""}`,
	} {
		w := httptest.NewRecorder()
		s.handleTranslateConfigSave(w, httptest.NewRequest(http.MethodPost, "/api/translate/config", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d %s", name, w.Code, w.Body.String())
		}
	}

	// 保存火山配置并确认 Secret 不以明文回传
	w := httptest.NewRecorder()
	saveBody := `{"provider":"volc","volcAccessKeyId":"` + ak + `","volcAccessKeySecret":"` + sk + `"}`
	s.handleTranslateConfigSave(w, httptest.NewRequest(http.MethodPost, "/api/translate/config", strings.NewReader(saveBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("save volc failed: %d %s", w.Code, w.Body.String())
	}
	var rawResp map[string]any
	must(t, json.Unmarshal(w.Body.Bytes(), &rawResp))
	if _, leaked := rawResp["volcAccessKeySecret"]; leaked {
		t.Fatalf("volcAccessKeySecret leaked in response: %+v", rawResp)
	}
	var view translateConfigView
	must(t, json.Unmarshal(w.Body.Bytes(), &view))
	if view.Provider != "volc" || view.VolcAccessKeyID != ak || !view.HasVolcSecret || view.VolcSecretHint != "SKd•••9876" {
		t.Fatalf("unexpected volc config view: %+v", view)
	}

	// 翻译带代码块与行内代码的 Markdown
	src := "## Overview\n- Check `server/translate.go`.\n\n```go\nvar x = 1\n```\n"
	w2 := httptest.NewRecorder()
	reqJSON, _ := json.Marshal(map[string]string{"text": src})
	s.handleTranslate(w2, httptest.NewRequest(http.MethodPost, "/api/translate", strings.NewReader(string(reqJSON))))
	if w2.Code != http.StatusOK {
		t.Fatalf("volc translate failed: %d %s", w2.Code, w2.Body.String())
	}
	if !verifiedSig.Load() {
		t.Fatal("Volcengine V4 signature was not verified")
	}
	var res struct {
		Translated string `json:"translated"`
		Provider   string `json:"provider"`
	}
	must(t, json.Unmarshal(w2.Body.Bytes(), &res))
	if res.Provider != "volc" || !strings.Contains(res.Translated, "## 火山:Overview") || !strings.Contains(res.Translated, "`server/translate.go`") || !strings.Contains(res.Translated, "```go\nvar x = 1\n```") {
		t.Fatalf("unexpected volc translation:\n%s", res.Translated)
	}

	// 上游报错正确透传
	returnAPIError.Store(true)
	w3 := httptest.NewRecorder()
	s.handleTranslateTest(w3, httptest.NewRequest(http.MethodPost, "/api/translate/test", strings.NewReader(`{"provider":"volc"}`)))
	if w3.Code != http.StatusBadGateway || !strings.Contains(w3.Body.String(), "SignatureDoesNotMatch") {
		t.Fatalf("expected 502 with SignatureDoesNotMatch, got %d %s", w3.Code, w3.Body.String())
	}
}

func TestTranslateMicrosoft(t *testing.T) {
	var edgeCalls atomic.Int32
	var azureCalls atomic.Int32
	var gotAzureKey, gotAzureRegion string

	edgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		edgeCalls.Add(1)
		var texts []string
		must(t, json.NewDecoder(r.Body).Decode(&texts))
		out := make([]map[string]any, len(texts))
		for i, s := range texts {
			out[i] = map[string]any{
				"translations": []map[string]string{{"text": "微软免费:" + s, "to": "zh-Hans"}},
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer edgeSrv.Close()

	azureSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		azureCalls.Add(1)
		gotAzureKey = r.Header.Get("Ocp-Apim-Subscription-Key")
		gotAzureRegion = r.Header.Get("Ocp-Apim-Subscription-Region")
		var items []struct {
			Text string `json:"Text"`
		}
		must(t, json.NewDecoder(r.Body).Decode(&items))
		out := make([]map[string]any, len(items))
		for i, it := range items {
			out[i] = map[string]any{
				"translations": []map[string]string{{"text": "微软Azure:" + it.Text, "to": "zh-Hans"}},
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer azureSrv.Close()

	s := newTestTranslateServer(t)
	s.translator.msEdgeURL = edgeSrv.URL
	s.translator.msAzureURL = azureSrv.URL

	// 1. 免密免费模式直接切换生效
	w := httptest.NewRecorder()
	s.handleTranslateConfigSave(w, httptest.NewRequest(http.MethodPost, "/api/translate/config", strings.NewReader(`{"provider":"microsoft"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("save free microsoft failed: %d %s", w.Code, w.Body.String())
	}
	w2 := httptest.NewRecorder()
	s.handleTranslate(w2, httptest.NewRequest(http.MethodPost, "/api/translate", strings.NewReader(`{"text":"- Inspect `+"`main.go`"+` first."}`)))
	if w2.Code != http.StatusOK || edgeCalls.Load() != 1 || azureCalls.Load() != 0 {
		t.Fatalf("free microsoft translate failed: code=%d edge=%d azure=%d body=%s", w2.Code, edgeCalls.Load(), azureCalls.Load(), w2.Body.String())
	}
	if !strings.Contains(w2.Body.String(), "- 微软免费:Inspect `main.go` first.") {
		t.Fatalf("unexpected free microsoft output: %s", w2.Body.String())
	}

	// 2. 填入 Azure API Key + Region 后走官方接口且缓存与免费版隔离
	w3 := httptest.NewRecorder()
	s.handleTranslateConfigSave(w3, httptest.NewRequest(http.MethodPost, "/api/translate/config", strings.NewReader(`{"provider":"microsoft","microsoftApiKey":"ms-secret-key-4321","microsoftRegion":"eastasia"}`)))
	if w3.Code != http.StatusOK {
		t.Fatalf("save azure microsoft failed: %d %s", w3.Code, w3.Body.String())
	}
	var view translateConfigView
	must(t, json.Unmarshal(w3.Body.Bytes(), &view))
	if !view.HasMicrosoftKey || view.MicrosoftKeyHint != "ms-•••4321" || view.MicrosoftRegion != "eastasia" {
		t.Fatalf("unexpected microsoft view: %+v", view)
	}

	w4 := httptest.NewRecorder()
	s.handleTranslate(w4, httptest.NewRequest(http.MethodPost, "/api/translate", strings.NewReader(`{"text":"- Inspect `+"`main.go`"+` first."}`)))
	if w4.Code != http.StatusOK || azureCalls.Load() != 1 || gotAzureKey != "ms-secret-key-4321" || gotAzureRegion != "eastasia" {
		t.Fatalf("azure translate failed: code=%d calls=%d key=%q region=%q body=%s", w4.Code, azureCalls.Load(), gotAzureKey, gotAzureRegion, w4.Body.String())
	}
	if !strings.Contains(w4.Body.String(), "- 微软Azure:Inspect `main.go` first.") {
		t.Fatalf("unexpected azure output: %s", w4.Body.String())
	}

	// 3. 清除微软 Key 回到免费模式
	w5 := httptest.NewRecorder()
	s.handleTranslateConfigSave(w5, httptest.NewRequest(http.MethodPost, "/api/translate/config", strings.NewReader(`{"clearMicrosoftKey":true}`)))
	if w5.Code != http.StatusOK {
		t.Fatalf("clear microsoft key failed: %d", w5.Code)
	}
	var view2 translateConfigView
	must(t, json.Unmarshal(w5.Body.Bytes(), &view2))
	if view2.HasMicrosoftKey || view2.MicrosoftKeyHint != "" {
		t.Fatalf("microsoft key should be cleared: %+v", view2)
	}
}

func TestTranslateMyMemory(t *testing.T) {
	var calls atomic.Int32
	var mu sync.Mutex
	var gotEmails []string
	exhausted := map[string]bool{} // 上游视角里今天用完的身份（"" = 匿名）

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if q.Get("langpair") != "en|zh-CN" {
			t.Errorf("unexpected langpair: %q", q.Get("langpair"))
		}
		text := q.Get("q")
		if len(text) > 500 {
			t.Errorf("query too long for MyMemory: %d bytes", len(text))
		}
		if strings.Contains(text, "\n") {
			t.Errorf("MyMemory should get one line per request, got %q", text)
		}
		de := q.Get("de")
		mu.Lock()
		gotEmails = append(gotEmails, de)
		out := exhausted[de]
		mu.Unlock()
		if out {
			// 实测额度用完时 responseStatus 是字符串，译文字段塞的是警告
			warn := "MYMEMORY WARNING: YOU USED ALL AVAILABLE FREE TRANSLATIONS FOR TODAY. NEXT AVAILABLE IN  10 HOURS 22 MINUTES 33 SECONDS"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"responseData":    map[string]any{"translatedText": warn},
				"quotaFinished":   true,
				"responseStatus":  "429",
				"responseDetails": warn,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"responseData":   map[string]any{"translatedText": "译:" + text, "match": 0.85},
			"quotaFinished":  false,
			"responseStatus": 200,
		})
	}))
	defer upstream.Close()

	now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	s := newTestTranslateServer(t)
	s.translator.mmURL = upstream.URL + "/get"
	s.translator.now = func() time.Time { return now }

	save := func(body string) (int, translateConfigView) {
		w := httptest.NewRecorder()
		s.handleTranslateConfigSave(w, httptest.NewRequest(http.MethodPost, "/api/translate/config", strings.NewReader(body)))
		var v translateConfigView
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v
	}
	getView := func() translateConfigView {
		w := httptest.NewRecorder()
		s.handleTranslateConfig(w, httptest.NewRequest(http.MethodGet, "/api/translate/config", nil))
		var v translateConfigView
		must(t, json.Unmarshal(w.Body.Bytes(), &v))
		return v
	}
	translate := func(text string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]string{"text": text})
		w := httptest.NewRecorder()
		s.handleTranslate(w, httptest.NewRequest(http.MethodPost, "/api/translate", strings.NewReader(string(b))))
		return w
	}
	takeEmails := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := gotEmails
		gotEmails = nil
		return out
	}
	setExhausted := func(ids ...string) {
		mu.Lock()
		defer mu.Unlock()
		clear(exhausted)
		for _, id := range ids {
			exhausted[id] = true
		}
	}

	// 1. 不填邮箱直接切换生效（匿名额度），多行 + 超长段落按行、按 480 字节切开逐个请求
	if code, v := save(`{"provider":"mymemory"}`); code != http.StatusOK || v.Provider != "mymemory" || len(v.MyMemoryEmails) != 0 {
		t.Fatalf("switch to mymemory failed: %d %+v", code, v)
	}
	long := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 25) // ~1100 字节
	w := translate("## Plan\n\n- Inspect `main.go` first.\n\n" + long)
	if w.Code != http.StatusOK {
		t.Fatalf("mymemory translate failed: %d %s", w.Code, w.Body.String())
	}
	var res struct {
		Translated string `json:"translated"`
		Provider   string `json:"provider"`
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &res))
	if res.Provider != "mymemory" || !strings.HasPrefix(res.Translated, "## 译:Plan\n\n- 译:Inspect `main.go` first.\n\n译:The quick") {
		t.Fatalf("unexpected mymemory output: %+v", res)
	}
	if n := calls.Load(); n < 5 {
		t.Fatalf("expected long paragraph to be split into several requests, got %d calls", n)
	}
	for _, e := range takeEmails() {
		if e != "" {
			t.Fatalf("anonymous mode should not send de=, got %q", e)
		}
	}

	// 2. 邮箱校验：任何一个格式不对都拒绝
	if code, _ := save(`{"myMemoryEmails":["ok@example.com","not-an-email"]}`); code != http.StatusBadRequest {
		t.Fatalf("invalid email should be rejected, got %d", code)
	}

	// 3. 多个邮箱：逗号 / 换行都能分，忽略大小写去重；试译报告理论每日额度
	code, v := save(`{"myMemoryEmails":["a@example.com, b@example.com\nA@example.com"]}`)
	if code != http.StatusOK || strings.Join(v.MyMemoryEmails, ",") != "a@example.com,b@example.com" {
		t.Fatalf("save emails failed: %d %+v", code, v)
	}
	wt := httptest.NewRecorder()
	s.handleTranslateTest(wt, httptest.NewRequest(http.MethodPost, "/api/translate/test", strings.NewReader(`{}`)))
	if wt.Code != http.StatusOK || !strings.Contains(wt.Body.String(), `"dailyQuota":100000`) || !strings.Contains(wt.Body.String(), "`server/chat.go`") {
		t.Fatalf("mymemory test endpoint failed: %d %s", wt.Code, wt.Body.String())
	}
	for _, e := range takeEmails() {
		if e != "a@example.com" {
			t.Fatalf("should use the first email while it has quota, got %q", e)
		}
	}

	// 4. 第一个用完：同一段自动换第二个重试，并记下冷却时间，之后直接用第二个
	setExhausted("a@example.com")
	if w := translate("First rotation sentence."); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "译:First rotation sentence.") {
		t.Fatalf("failover to second email failed: %d %s", w.Code, w.Body.String())
	}
	if got := strings.Join(takeEmails(), ","); got != "a@example.com,b@example.com" {
		t.Fatalf("unexpected failover order: %s", got)
	}
	if w := translate("Second rotation sentence."); w.Code != http.StatusOK {
		t.Fatalf("translate after failover failed: %d %s", w.Code, w.Body.String())
	}
	if got := strings.Join(takeEmails(), ","); got != "b@example.com" {
		t.Fatalf("cooling email should be skipped, got %s", got)
	}
	cool := getView().MyMemoryExhausted
	wantUntil := now.Add(10*time.Hour + 22*time.Minute + 33*time.Second)
	if len(cool) != 1 || cool[0].Email != "a@example.com" || !cool[0].Until.Equal(wantUntil) {
		t.Fatalf("unexpected cooldown view: %+v", cool)
	}

	// 5. 全部用完（含匿名）：报中文错误，不把警告当译文缓存
	setExhausted("a@example.com", "b@example.com", "")
	wq := translate("Quota exhausted sentence.")
	if wq.Code != http.StatusBadGateway || !strings.Contains(wq.Body.String(), "2 个邮箱和匿名额度今天都用完了") || !strings.Contains(wq.Body.String(), "10 小时 22 分钟") {
		t.Fatalf("unexpected quota error: %d %s", wq.Code, wq.Body.String())
	}
	takeEmails()
	// 冷却期内不再打上游
	if wq2 := translate("Quota exhausted sentence."); wq2.Code != http.StatusBadGateway {
		t.Fatalf("expected quota error while cooling, got %d", wq2.Code)
	}
	if got := takeEmails(); len(got) != 0 {
		t.Fatalf("should not hit upstream while every identity is cooling, got %v", got)
	}

	// 6. 过了恢复时间，从第一个邮箱重新开始
	setExhausted()
	now = now.Add(11 * time.Hour)
	if wr := translate("Quota exhausted sentence."); wr.Code != http.StatusOK || !strings.Contains(wr.Body.String(), "译:Quota exhausted sentence.") {
		t.Fatalf("should recover after cooldown: %d %s", wr.Code, wr.Body.String())
	}
	if got := strings.Join(takeEmails(), ","); got != "a@example.com" {
		t.Fatalf("should restart from the first email, got %s", got)
	}
	if len(getView().MyMemoryExhausted) != 0 {
		t.Fatal("cooldown list should be empty after recovery")
	}
}
