package main

import (
	"encoding/json"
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
