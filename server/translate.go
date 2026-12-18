package main

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// 自动翻译模块：将英文思考过程与模型回复翻译为简体中文。
//
// 支持两种翻译引擎，存在主机的 settings.json（translate 下），所有机器与浏览器共用：
//   - google（默认）：内置免费 Google 翻译接口，开箱即用；自动保护代码块、行内代码、链接与路径
//   - openai：用户自配 OpenAI 兼容接口（Base URL + API Key + Model），适合 DeepSeek / GPT / Gemini / 本地 Ollama 等
//
// 为避免反复刷新或并发渲染打爆上游，服务端带单飞合并（singleflight）、有界 LRU 缓存与并发上限。

const (
	translateProviderGoogle = "google"
	translateProviderOpenAI = "openai"

	translateDisplayReplace   = "replace"
	translateDisplayBilingual = "bilingual"

	defaultGoogleTranslateURL = "https://translate.googleapis.com/translate_a/single?client=gtx&sl=auto&tl=zh-CN&dt=t"
	translateTestSample       = "Let's check `server/chat.go` and fix the race condition before running tests."

	translateCacheMax       = 512
	translateMaxConcurrency = 4
	translateMaxTextRunes   = 50000
	translateMaxBodyBytes   = 256 << 10
	googleChunkMaxBytes     = 3200
	openAIChunkMaxBytes     = 10000
	googleTimeout           = 15 * time.Second
	openAITimeout           = 45 * time.Second
)

// TranslateConfig 持久化在 settings.json 中；Thinking / Reply 为 nil 表示默认开启（true）。
type TranslateConfig struct {
	Enabled  bool   `json:"enabled"`
	Thinking *bool  `json:"thinking,omitempty"`
	Reply    *bool  `json:"reply,omitempty"`
	Provider string `json:"provider,omitempty"` // google | openai
	Display  string `json:"display,omitempty"`  // replace | bilingual
	BaseURL  string `json:"baseUrl,omitempty"`
	APIKey   string `json:"apiKey,omitempty"`
	Model    string `json:"model,omitempty"`
}

// translateConfigView 是下发给前端的视图，永远不返回明文 APIKey。
type translateConfigView struct {
	Enabled    bool   `json:"enabled"`
	Thinking   bool   `json:"thinking"`
	Reply      bool   `json:"reply"`
	Provider   string `json:"provider"`
	Display    string `json:"display"`
	BaseURL    string `json:"baseUrl"`
	Model      string `json:"model"`
	HasAPIKey  bool   `json:"hasApiKey"`
	APIKeyHint string `json:"apiKeyHint,omitempty"`
}

func boolDefault(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func boolPtr(v bool) *bool { return &v }

func normTranslateProvider(p string) string {
	switch strings.TrimSpace(strings.ToLower(p)) {
	case "", translateProviderGoogle:
		return translateProviderGoogle
	case translateProviderOpenAI:
		return translateProviderOpenAI
	default:
		return ""
	}
}

func normTranslateDisplay(d string) string {
	switch strings.TrimSpace(strings.ToLower(d)) {
	case "", translateDisplayReplace:
		return translateDisplayReplace
	case translateDisplayBilingual:
		return translateDisplayBilingual
	default:
		return ""
	}
}

func maskAPIKey(k string) string {
	k = strings.TrimSpace(k)
	if k == "" {
		return ""
	}
	r := []rune(k)
	if len(r) <= 8 {
		return "••••"
	}
	return string(r[:3]) + "•••" + string(r[len(r)-4:])
}

func (c TranslateConfig) view() translateConfigView {
	p := normTranslateProvider(c.Provider)
	if p == "" {
		p = translateProviderGoogle
	}
	d := normTranslateDisplay(c.Display)
	if d == "" {
		d = translateDisplayReplace
	}
	return translateConfigView{
		Enabled:    c.Enabled,
		Thinking:   boolDefault(c.Thinking, true),
		Reply:      boolDefault(c.Reply, true),
		Provider:   p,
		Display:    d,
		BaseURL:    strings.TrimSpace(c.BaseURL),
		Model:      strings.TrimSpace(c.Model),
		HasAPIKey:  strings.TrimSpace(c.APIKey) != "",
		APIKeyHint: maskAPIKey(c.APIKey),
	}
}

func validateTranslateConfig(c TranslateConfig) error {
	if normTranslateProvider(c.Provider) == "" {
		return fmt.Errorf("不支持的翻译引擎 %q", c.Provider)
	}
	if normTranslateDisplay(c.Display) == "" {
		return fmt.Errorf("不支持的展示方式 %q", c.Display)
	}
	if c.BaseURL != "" {
		if len(c.BaseURL) > 512 || strings.ContainsFunc(c.BaseURL, unicode.IsControl) {
			return errors.New("接口地址格式不对")
		}
		u, err := url.Parse(c.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("接口地址需要是有效的 http:// 或 https:// 地址")
		}
	}
	if len(c.Model) > 200 || strings.ContainsFunc(c.Model, unicode.IsControl) {
		return errors.New("模型名格式不对")
	}
	if len(c.APIKey) > 512 || strings.ContainsFunc(c.APIKey, unicode.IsControl) {
		return errors.New("API Key 格式不对")
	}
	if normTranslateProvider(c.Provider) == translateProviderOpenAI {
		if strings.TrimSpace(c.BaseURL) == "" {
			return errors.New("使用 OpenAI 兼容接口时请填写接口地址（Base URL）")
		}
		if strings.TrimSpace(c.Model) == "" {
			return errors.New("使用 OpenAI 兼容接口时请填写模型名")
		}
	}
	return nil
}

func (s *Server) translateConfig() TranslateConfig {
	if c := s.settings.get().Translate; c != nil {
		out := *c
		if p := normTranslateProvider(out.Provider); p != "" {
			out.Provider = p
		} else {
			out.Provider = translateProviderGoogle
		}
		if d := normTranslateDisplay(out.Display); d != "" {
			out.Display = d
		} else {
			out.Display = translateDisplayReplace
		}
		return out
	}
	return TranslateConfig{
		Provider: translateProviderGoogle,
		Display:  translateDisplayReplace,
	}
}

// ---- 翻译器：LRU 缓存 + 单飞去重 + 并发限制 ----

type translateCacheItem struct {
	key string
	val string
}

type translateFlight struct {
	done chan struct{}
	val  string
	err  error
}

type translator struct {
	googleURL  string
	httpClient *http.Client
	sem        chan struct{}

	mu       sync.Mutex
	cache    map[string]*list.Element
	order    *list.List
	inflight map[string]*translateFlight
}

func newTranslator() *translator {
	return &translator{
		googleURL:  defaultGoogleTranslateURL,
		httpClient: &http.Client{},
		sem:        make(chan struct{}, translateMaxConcurrency),
		cache:      map[string]*list.Element{},
		order:      list.New(),
		inflight:   map[string]*translateFlight{},
	}
}

func (tr *translator) cacheKey(cfg TranslateConfig, text string) string {
	h := sha256.New()
	provider := normTranslateProvider(cfg.Provider)
	h.Write([]byte(provider))
	h.Write([]byte{0})
	if provider == translateProviderOpenAI {
		h.Write([]byte(strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")))
		h.Write([]byte{0})
		h.Write([]byte(strings.TrimSpace(cfg.Model)))
		h.Write([]byte{0})
	}
	h.Write([]byte(text))
	return hex.EncodeToString(h.Sum(nil))
}

func (tr *translator) getCache(key string) (string, bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if el, ok := tr.cache[key]; ok {
		tr.order.MoveToFront(el)
		return el.Value.(*translateCacheItem).val, true
	}
	return "", false
}

func (tr *translator) putCache(key, val string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if el, ok := tr.cache[key]; ok {
		el.Value.(*translateCacheItem).val = val
		tr.order.MoveToFront(el)
		return
	}
	el := tr.order.PushFront(&translateCacheItem{key: key, val: val})
	tr.cache[key] = el
	for tr.order.Len() > translateCacheMax {
		back := tr.order.Back()
		if back == nil {
			break
		}
		tr.order.Remove(back)
		delete(tr.cache, back.Value.(*translateCacheItem).key)
	}
}

func (tr *translator) translate(ctx context.Context, cfg TranslateConfig, text string, bypassCache bool) (string, bool, error) {
	if strings.TrimSpace(text) == "" {
		return text, true, nil
	}
	if err := validateTranslateConfig(cfg); err != nil {
		return "", false, err
	}
	if bypassCache {
		out, err := tr.run(ctx, cfg, text)
		return out, false, err
	}

	key := tr.cacheKey(cfg, text)
	if v, ok := tr.getCache(key); ok {
		return v, true, nil
	}

	tr.mu.Lock()
	if el, ok := tr.cache[key]; ok {
		tr.order.MoveToFront(el)
		v := el.Value.(*translateCacheItem).val
		tr.mu.Unlock()
		return v, true, nil
	}
	if fl, ok := tr.inflight[key]; ok {
		tr.mu.Unlock()
		select {
		case <-fl.done:
			return fl.val, fl.err == nil, fl.err
		case <-ctx.Done():
			return "", false, ctx.Err()
		}
	}
	fl := &translateFlight{done: make(chan struct{})}
	tr.inflight[key] = fl
	tr.mu.Unlock()

	// 上游调用独立设超时，不因单个前端取消而连累合并等待的其它请求
	timeout := googleTimeout * 2
	if normTranslateProvider(cfg.Provider) == translateProviderOpenAI {
		timeout = openAITimeout * 2
	}
	go func() {
		runCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		out, err := tr.run(runCtx, cfg, text)
		if err == nil {
			tr.putCache(key, out)
		}
		tr.mu.Lock()
		fl.val, fl.err = out, err
		delete(tr.inflight, key)
		close(fl.done)
		tr.mu.Unlock()
	}()

	select {
	case <-fl.done:
		return fl.val, false, fl.err
	case <-ctx.Done():
		return "", false, ctx.Err()
	}
}

func (tr *translator) run(ctx context.Context, cfg TranslateConfig, text string) (string, error) {
	select {
	case tr.sem <- struct{}{}:
		defer func() { <-tr.sem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}

	switch normTranslateProvider(cfg.Provider) {
	case translateProviderOpenAI:
		return tr.translateOpenAI(ctx, cfg, text)
	default:
		return tr.translateGoogle(ctx, text)
	}
}

// ---- HTTP 接口 ----

// GET /api/translate/config
func (s *Server) handleTranslateConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.translateConfig().view())
}

// POST /api/translate/config：支持局部更新（如页头一键切换 enabled），未传 apiKey 时保留已存密钥
func (s *Server) handleTranslateConfigSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled     *bool   `json:"enabled"`
		Thinking    *bool   `json:"thinking"`
		Reply       *bool   `json:"reply"`
		Provider    *string `json:"provider"`
		Display     *string `json:"display"`
		BaseURL     *string `json:"baseUrl"`
		APIKey      *string `json:"apiKey"`
		ClearAPIKey bool    `json:"clearApiKey"`
		Model       *string `json:"model"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}

	next := s.translateConfig()
	if body.Enabled != nil {
		next.Enabled = *body.Enabled
	}
	if body.Thinking != nil {
		next.Thinking = boolPtr(*body.Thinking)
	}
	if body.Reply != nil {
		next.Reply = boolPtr(*body.Reply)
	}
	if body.Provider != nil {
		p := normTranslateProvider(*body.Provider)
		if p == "" {
			writeErr(w, http.StatusBadRequest, "不支持的翻译引擎")
			return
		}
		next.Provider = p
	}
	if body.Display != nil {
		d := normTranslateDisplay(*body.Display)
		if d == "" {
			writeErr(w, http.StatusBadRequest, "不支持的展示方式")
			return
		}
		next.Display = d
	}
	if body.BaseURL != nil {
		next.BaseURL = strings.TrimSpace(*body.BaseURL)
	}
	if body.Model != nil {
		next.Model = strings.TrimSpace(*body.Model)
	}
	if body.ClearAPIKey {
		next.APIKey = ""
	} else if body.APIKey != nil && strings.TrimSpace(*body.APIKey) != "" {
		next.APIKey = strings.TrimSpace(*body.APIKey)
	}

	if err := validateTranslateConfig(next); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	saved := next
	if err := s.settings.update(func(v *Settings) { v.Translate = &saved }); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, saved.view())
}

// POST /api/translate：{text} → {translated, cached, provider, model}
func (s *Server) handleTranslate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, translateMaxBodyBytes)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	if strings.TrimSpace(body.Text) == "" {
		writeErr(w, http.StatusBadRequest, "翻译内容为空")
		return
	}
	if utf8.RuneCountInString(body.Text) > translateMaxTextRunes {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("内容太长（最多 %d 字）", translateMaxTextRunes))
		return
	}
	cfg := s.translateConfig()
	if err := validateTranslateConfig(cfg); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	out, cached, err := s.translator.translate(r.Context(), cfg, body.Text, false)
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, context.Canceled) {
			code = 499
		}
		writeErr(w, code, err.Error())
		return
	}
	resp := map[string]any{
		"translated": out,
		"cached":     cached,
		"provider":   normTranslateProvider(cfg.Provider),
	}
	if normTranslateProvider(cfg.Provider) == translateProviderOpenAI {
		resp["model"] = cfg.Model
	}
	writeJSON(w, resp)
}

// POST /api/translate/test：用当前配置（或表单里的临时值）试译一句英文技术例句，不走缓存
func (s *Server) handleTranslateTest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider    *string `json:"provider"`
		BaseURL     *string `json:"baseUrl"`
		APIKey      *string `json:"apiKey"`
		ClearAPIKey bool    `json:"clearApiKey"`
		Model       *string `json:"model"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, "请求格式不对")
			return
		}
	}
	cfg := s.translateConfig()
	if body.Provider != nil {
		p := normTranslateProvider(*body.Provider)
		if p == "" {
			writeErr(w, http.StatusBadRequest, "不支持的翻译引擎")
			return
		}
		cfg.Provider = p
	}
	if body.BaseURL != nil {
		cfg.BaseURL = strings.TrimSpace(*body.BaseURL)
	}
	if body.Model != nil {
		cfg.Model = strings.TrimSpace(*body.Model)
	}
	if body.ClearAPIKey {
		cfg.APIKey = ""
	} else if body.APIKey != nil && strings.TrimSpace(*body.APIKey) != "" {
		cfg.APIKey = strings.TrimSpace(*body.APIKey)
	}
	if err := validateTranslateConfig(cfg); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	start := time.Now()
	out, _, err := s.translator.translate(r.Context(), cfg, translateTestSample, true)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	resp := map[string]any{
		"ok":         true,
		"sample":     translateTestSample,
		"translated": out,
		"provider":   normTranslateProvider(cfg.Provider),
		"durationMs": time.Since(start).Milliseconds(),
	}
	if normTranslateProvider(cfg.Provider) == translateProviderOpenAI {
		resp["model"] = cfg.Model
	}
	writeJSON(w, resp)
}

// ---- Markdown 围栏代码块拆分 ----

type mdSegment struct {
	text   string
	isCode bool
}

var (
	fenceOpenRe = regexp.MustCompile(`^[ \t]{0,3}(` + "`{3,}|~{3,})")
	// 行内代码（单/多反引号，支持简单同行匹配）
	inlineCodeRe = regexp.MustCompile("`+[^`\n]+`+")
	// Markdown 链接的 ](url) 尾巴：保留 [标题] 可翻译，只保护 URL 部分
	mdLinkTailRe = regexp.MustCompile(`\]\(([^)\n]+)\)`)
	// 裸 URL
	bareURLRe = regexp.MustCompile(`https?://[^\s<>()]+`)
	// 文件路径 / API 路径（含可选行号）：避免误伤 read/write、and/or 这类英文斜杠词
	barePathRe = regexp.MustCompile(`(?:~|\.\.?)/[A-Za-z0-9_@.-]+(?:/[A-Za-z0-9_@.-]+)*(?::\d+(?:-\d+)?)?|/(?:[A-Za-z0-9_@.-]+/)+[A-Za-z0-9_@.-]+(?::\d+(?:-\d+)?)?|[A-Za-z0-9_@.-]+(?:/[A-Za-z0-9_@.-]+){2,}(?::\d+(?:-\d+)?)?|[A-Za-z0-9_@.-]+/[A-Za-z0-9_@.-]+\.[A-Za-z0-9]{1,10}(?::\d+(?:-\d+)?)?`)
	// 行首 Markdown 块级标记（引用、标题、无序/有序列表、任务列表）
	mdLinePrefixRe = regexp.MustCompile(`^([ \t]*(?:(?:>[ \t]*)+|#{1,6}[ \t]+|(?:[-*+]|\d+[.)])[ \t]+(?:\[[ xX]\][ \t]+)?))`)
	// 纯分隔线或表格对齐行
	mdRuleOrTableSepRe = regexp.MustCompile(`^[ \t]*(?:[-*_][ \t]*){3,}$|^[ \t]*\|?(?:[ \t]*:?-{2,}:?[ \t]*\|)+[ \t]*:?-{2,}:?[ \t]*\|?[ \t]*$`)
	// 推理模型可能带出的 <think>...</think>
	thinkTagRe = regexp.MustCompile(`(?is)<think>[\s\S]*?</think>\s*`)
)

// splitFencedCode 把 Markdown 拆成交替的正文段和围栏代码块，拼回来与原文一字不差。
func splitFencedCode(src string) []mdSegment {
	if src == "" {
		return nil
	}
	lines := strings.SplitAfter(src, "\n")
	var out []mdSegment
	var buf strings.Builder
	inCode := false
	var fenceChar byte
	fenceLen := 0

	flush := func(code bool) {
		if buf.Len() == 0 {
			return
		}
		out = append(out, mdSegment{text: buf.String(), isCode: code})
		buf.Reset()
	}

	for _, line := range lines {
		trimmed := strings.TrimRight(line, "\r\n")
		if !inCode {
			if m := fenceOpenRe.FindStringSubmatch(trimmed); m != nil {
				marker := m[1]
				// 反引号围栏的 info string 不能包含反引号（CommonMark 规则）
				rest := trimmed[strings.Index(trimmed, marker)+len(marker):]
				if marker[0] != '`' || !strings.ContainsRune(rest, '`') {
					flush(false)
					inCode = true
					fenceChar = marker[0]
					fenceLen = len(marker)
					buf.WriteString(line)
					continue
				}
			}
			buf.WriteString(line)
		} else {
			buf.WriteString(line)
			if isFenceClose(trimmed, fenceChar, fenceLen) {
				flush(true)
				inCode = false
			}
		}
	}
	flush(inCode)
	return out
}

func isFenceClose(trimmed string, ch byte, minLen int) bool {
	i := 0
	for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t') && i < 3 {
		i++
	}
	count := 0
	for i < len(trimmed) && trimmed[i] == ch {
		count++
		i++
	}
	if count < minLen {
		return false
	}
	for i < len(trimmed) {
		if trimmed[i] != ' ' && trimmed[i] != '\t' {
			return false
		}
		i++
	}
	return true
}

func pickSentinel(text, base string) string {
	s := base
	lower := strings.ToLower(text)
	for strings.Contains(lower, strings.ToLower(s)) {
		s += "X"
	}
	return s
}

// ---- 引擎 1：内置免费 Google 翻译 ----

type placeholder struct {
	original      string
	trimLeftSpace bool
}

func protectInlineTokens(text, sentinel string) (string, []placeholder) {
	var held []placeholder
	add := func(orig string, trimLeft bool) string {
		idx := len(held)
		held = append(held, placeholder{original: orig, trimLeftSpace: trimLeft})
		return sentinel + strconv.Itoa(idx) + sentinel
	}

	// 1. 行内代码
	out := inlineCodeRe.ReplaceAllStringFunc(text, func(m string) string {
		return add(m, false)
	})
	// 2. Markdown 链接的 ](url) 尾巴
	out = mdLinkTailRe.ReplaceAllStringFunc(out, func(m string) string {
		return "]" + add(m[1:], true)
	})
	// 3. 裸 URL（不把末尾句子标点吃进去）
	out = bareURLRe.ReplaceAllStringFunc(out, func(m string) string {
		end := len(m)
		for end > 0 {
			c := m[end-1]
			if c == '.' || c == ',' || c == ';' || c == ':' || c == '!' || c == '?' {
				end--
				continue
			}
			break
		}
		if end == 0 {
			return m
		}
		return add(m[:end], false) + m[end:]
	})
	// 4. 文件路径（如 server/chat.go:42），跳过已替换的占位符
	out = barePathRe.ReplaceAllStringFunc(out, func(m string) string {
		if strings.Contains(m, sentinel) {
			return m
		}
		return add(m, false)
	})
	return out, held
}

func restoreInlineTokens(text, sentinel string, held []placeholder) string {
	if len(held) == 0 {
		return text
	}
	pat := regexp.MustCompile(`(?i)([ \t]*)` + regexp.QuoteMeta(sentinel) + `\s*(\d+)\s*` + regexp.QuoteMeta(sentinel))
	out := pat.ReplaceAllStringFunc(text, func(m string) string {
		sub := pat.FindStringSubmatch(m)
		if len(sub) < 3 {
			return m
		}
		idx, err := strconv.Atoi(sub[2])
		if err != nil || idx < 0 || idx >= len(held) {
			return m
		}
		if held[idx].trimLeftSpace {
			return held[idx].original
		}
		return sub[1] + held[idx].original
	})
	return out
}

func hasTranslatableLetters(s, sentinel string) bool {
	cleaned := s
	if sentinel != "" {
		pat := regexp.MustCompile(`(?i)` + regexp.QuoteMeta(sentinel) + `\d+` + regexp.QuoteMeta(sentinel))
		cleaned = pat.ReplaceAllString(cleaned, " ")
	}
	for _, r := range cleaned {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return true
		}
	}
	return false
}

func (tr *translator) translateGoogle(ctx context.Context, text string) (string, error) {
	segs := splitFencedCode(text)
	var b strings.Builder
	b.Grow(len(text))
	for _, seg := range segs {
		if seg.isCode || strings.TrimSpace(seg.text) == "" {
			b.WriteString(seg.text)
			continue
		}
		translated, err := tr.translateGoogleProse(ctx, seg.text)
		if err != nil {
			return "", err
		}
		b.WriteString(translated)
	}
	return b.String(), nil
}

type proseLine struct {
	prefix string
	body   string
	suffix string // \n 或 \r\n 或 ""
	skip   bool
}

func (tr *translator) translateGoogleProse(ctx context.Context, prose string) (string, error) {
	sentinel := pickSentinel(prose, "ZXQ")
	protected, held := protectInlineTokens(prose, sentinel)

	rawLines := strings.SplitAfter(protected, "\n")
	lines := make([]proseLine, len(rawLines))
	var activeIdx []int
	for i, raw := range rawLines {
		suffix := ""
		core := raw
		if strings.HasSuffix(core, "\r\n") {
			core, suffix = core[:len(core)-2], "\r\n"
		} else if strings.HasSuffix(core, "\n") {
			core, suffix = core[:len(core)-1], "\n"
		}
		if strings.TrimSpace(core) == "" || mdRuleOrTableSepRe.MatchString(core) || !hasTranslatableLetters(core, sentinel) {
			lines[i] = proseLine{body: core, suffix: suffix, skip: true}
			continue
		}
		prefix := ""
		body := core
		if m := mdLinePrefixRe.FindStringSubmatch(core); m != nil {
			prefix = m[1]
			body = core[len(prefix):]
		}
		if strings.TrimSpace(body) == "" || !hasTranslatableLetters(body, sentinel) {
			lines[i] = proseLine{prefix: prefix, body: body, suffix: suffix, skip: true}
			continue
		}
		lines[i] = proseLine{prefix: prefix, body: body, suffix: suffix}
		activeIdx = append(activeIdx, i)
	}

	// 按字节上限分批调用 Google 翻译，减少往返次数
	for pos := 0; pos < len(activeIdx); {
		var batch []int
		batchBytes := 0
		for pos < len(activeIdx) {
			idx := activeIdx[pos]
			need := len(lines[idx].body) + 1
			if len(batch) > 0 && batchBytes+need > googleChunkMaxBytes {
				break
			}
			batch = append(batch, idx)
			batchBytes += need
			pos++
		}
		if err := tr.translateGoogleBatch(ctx, lines, batch); err != nil {
			return "", err
		}
	}

	var out strings.Builder
	out.Grow(len(protected))
	for _, l := range lines {
		out.WriteString(l.prefix)
		out.WriteString(l.body)
		out.WriteString(l.suffix)
	}
	return restoreInlineTokens(out.String(), sentinel, held), nil
}

func (tr *translator) translateGoogleBatch(ctx context.Context, lines []proseLine, batch []int) error {
	if len(batch) == 1 {
		idx := batch[0]
		res, err := tr.translateGoogleSingle(ctx, lines[idx].body)
		if err != nil {
			return err
		}
		lines[idx].body = res
		return nil
	}
	parts := make([]string, len(batch))
	for i, idx := range batch {
		parts[i] = lines[idx].body
	}
	joined := strings.Join(parts, "\n")
	res, err := tr.translateGoogleSingle(ctx, joined)
	if err != nil {
		return err
	}
	got := strings.Split(res, "\n")
	if len(got) == len(batch) {
		for i, idx := range batch {
			lines[idx].body = got[i]
		}
		return nil
	}
	// 极少数情况 Google 合并或拆开了换行：逐行翻译兜底，保证前缀绝不错位
	for _, idx := range batch {
		one, err := tr.translateGoogleSingle(ctx, lines[idx].body)
		if err != nil {
			return err
		}
		lines[idx].body = one
	}
	return nil
}

// translateGoogleSingle 翻译单段（超长时按句/空白二次切片）
func (tr *translator) translateGoogleSingle(ctx context.Context, text string) (string, error) {
	if len(text) <= googleChunkMaxBytes {
		return tr.callGoogle(ctx, text)
	}
	chunks := splitLongText(text, googleChunkMaxBytes)
	var b strings.Builder
	for _, ch := range chunks {
		part, err := tr.callGoogle(ctx, ch)
		if err != nil {
			return "", err
		}
		b.WriteString(part)
	}
	return b.String(), nil
}

func (tr *translator) callGoogle(ctx context.Context, text string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, googleTimeout)
	defer cancel()

	form := url.Values{}
	form.Set("q", text)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, tr.googleURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; rcweb/1.0)")

	resp, err := tr.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("连接 Google 翻译失败：%w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", fmt.Errorf("读取 Google 翻译响应失败：%w", err)
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusTooManyRequests {
			return "", errors.New("Google 翻译触发频控（429），请稍后再试或在设置中改用 OpenAI 兼容 API")
		}
		return "", fmt.Errorf("Google 翻译返回 %d：%s", resp.StatusCode, oneLine(string(raw), 160))
	}

	var parsed []any
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed) == 0 {
		return "", errors.New("Google 翻译返回格式异常")
	}
	sentences, ok := parsed[0].([]any)
	if !ok {
		return "", errors.New("Google 翻译返回内容为空")
	}
	var out strings.Builder
	for _, item := range sentences {
		pair, ok := item.([]any)
		if !ok || len(pair) == 0 {
			continue
		}
		if seg, ok := pair[0].(string); ok {
			out.WriteString(seg)
		}
	}
	return out.String(), nil
}

// ---- 引擎 2：OpenAI 兼容 API ----

const openAITranslateSystemPrompt = `你是专业的技术文档与软件工程翻译助手。将用户提供的英文内容准确、自然、简洁地翻译为简体中文。
严格遵守以下规则：
1. 完整保留原有的 Markdown 结构（标题、列表、粗体、斜体、引用、表格、链接等）。
2. 严禁翻译代码块、行内代码（反引号内的内容）、文件路径、命令行、变量名、函数名、URL、占位符标记以及专有技术名词。
3. 若原文中夹杂少量中文（例如引用用户原话），保留其原意并与中文译文自然衔接。
4. 只输出翻译结果本身，不要添加任何解释、前缀、总结或多余包裹标签。`

func openAIEndpoint(baseURL string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(u, "/chat/completions") {
		return u
	}
	return u + "/chat/completions"
}

func (tr *translator) translateOpenAI(ctx context.Context, cfg TranslateConfig, text string) (string, error) {
	segs := splitFencedCode(text)
	var codes []string
	for _, seg := range segs {
		if seg.isCode {
			codes = append(codes, seg.text)
		}
	}

	// 无围栏代码块：直接按段落分块翻译
	if len(codes) == 0 {
		return tr.translateOpenAIProse(ctx, cfg, text, "")
	}

	// 用占位符替掉围栏代码块：既省去大量代码 token，又保证模型不会改动代码内容
	sentinel := pickSentinel(text, "RCCODEBLOCK")
	var masked strings.Builder
	codeIdx := 0
	for _, seg := range segs {
		if seg.isCode {
			fmt.Fprintf(&masked, "\n%s_%d\n", sentinel, codeIdx)
			codeIdx++
		} else {
			masked.WriteString(seg.text)
		}
	}

	maskedStr := masked.String()
	if len(maskedStr) <= openAIChunkMaxBytes {
		extra := fmt.Sprintf("\n5. 原样保留形如 %s_0、%s_1 的占位符并让其独占一行，不要增删或改写。", sentinel, sentinel)
		out, err := tr.callOpenAI(ctx, cfg, openAITranslateSystemPrompt+extra, maskedStr)
		if err != nil {
			return "", err
		}
		if restored, ok := restoreCodeBlocks(out, sentinel, codes); ok {
			return restored, nil
		}
		// 模型意外漏掉占位符时，退回到逐段翻译非代码段，确保代码绝不丢失
	}

	var b strings.Builder
	for _, seg := range segs {
		if seg.isCode || strings.TrimSpace(seg.text) == "" {
			b.WriteString(seg.text)
			continue
		}
		core := strings.Trim(seg.text, "\r\n")
		part, err := tr.translateOpenAIProse(ctx, cfg, core, "")
		if err != nil {
			return "", err
		}
		// 保留原段落首尾换行，避免与紧随其后的围栏代码块粘连
		b.WriteString(preserveEdgeNewlines(seg.text, part))
	}
	return b.String(), nil
}

func restoreCodeBlocks(text, sentinel string, codes []string) (string, bool) {
	pat := regexp.MustCompile("(?m)^[ \t]*`?" + regexp.QuoteMeta(sentinel) + `_(\d+)` + "`?[ \t]*\\r?\\n?")
	seen := make([]bool, len(codes))
	out := pat.ReplaceAllStringFunc(text, func(m string) string {
		sub := pat.FindStringSubmatch(m)
		if len(sub) < 2 {
			return m
		}
		idx, err := strconv.Atoi(sub[1])
		if err != nil || idx < 0 || idx >= len(codes) {
			return m
		}
		seen[idx] = true
		return codes[idx]
	})
	for _, ok := range seen {
		if !ok {
			return "", false
		}
	}
	return out, true
}

func preserveEdgeNewlines(orig, translated string) string {
	lead := 0
	for lead < len(orig) && orig[lead] == '\n' {
		lead++
	}
	trail := 0
	for trail < len(orig)-lead && orig[len(orig)-1-trail] == '\n' {
		trail++
	}
	core := strings.Trim(translated, "\r\n")
	return strings.Repeat("\n", lead) + core + strings.Repeat("\n", trail)
}

func (tr *translator) translateOpenAIProse(ctx context.Context, cfg TranslateConfig, prose, extraPrompt string) (string, error) {
	sys := openAITranslateSystemPrompt + extraPrompt
	if len(prose) <= openAIChunkMaxBytes {
		return tr.callOpenAI(ctx, cfg, sys, prose)
	}
	chunks := splitParagraphChunks(prose, openAIChunkMaxBytes)
	parts := make([]string, 0, len(chunks))
	for _, ch := range chunks {
		if strings.TrimSpace(ch) == "" {
			parts = append(parts, ch)
			continue
		}
		out, err := tr.callOpenAI(ctx, cfg, sys, ch)
		if err != nil {
			return "", err
		}
		parts = append(parts, out)
	}
	return strings.Join(parts, "\n\n"), nil
}

func (tr *translator) callOpenAI(ctx context.Context, cfg TranslateConfig, systemPrompt, userText string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, openAITimeout)
	defer cancel()

	payload := map[string]any{
		"model": strings.TrimSpace(cfg.Model),
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userText},
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	endpoint := openAIEndpoint(cfg.BaseURL)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("构造请求失败：%w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key := strings.TrimSpace(cfg.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := tr.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("请求翻译接口失败：%w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", fmt.Errorf("读取翻译接口响应失败：%w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("翻译接口返回 %d：%s", resp.StatusCode, extractOpenAIError(raw))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("解析翻译接口响应失败：%w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("翻译接口未返回结果（choices 为空）")
	}

	content, err := decodeOpenAIContent(parsed.Choices[0].Message.Content)
	if err != nil || strings.TrimSpace(content) == "" {
		return "", errors.New("翻译接口返回内容为空")
	}
	content = thinkTagRe.ReplaceAllString(content, "")
	return strings.TrimSpace(content), nil
}

func decodeOpenAIContent(raw json.RawMessage) (string, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Text != "" {
				b.WriteString(p.Text)
			}
		}
		return b.String(), nil
	}
	return "", errors.New("无法解析 content")
}

func extractOpenAIError(raw []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil {
		if msg := strings.TrimSpace(e.Error.Message); msg != "" {
			return oneLine(msg, 200)
		}
		if msg := strings.TrimSpace(e.Message); msg != "" {
			return oneLine(msg, 200)
		}
	}
	if s := oneLine(string(raw), 200); s != "" {
		return s
	}
	return "上游无详细信息"
}

// ---- 长文本切分工具 ----

func splitParagraphChunks(text string, limit int) []string {
	paras := strings.Split(text, "\n\n")
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, p := range paras {
		if len(p) > limit {
			flush()
			out = append(out, splitLongText(p, limit)...)
			continue
		}
		if cur.Len() > 0 && cur.Len()+2+len(p) > limit {
			flush()
		}
		if cur.Len() > 0 {
			cur.WriteString("\n\n")
		}
		cur.WriteString(p)
	}
	flush()
	return out
}

func splitLongText(text string, limit int) []string {
	var out []string
	for len(text) > limit {
		cut := limit
		// 尽量不从 UTF-8 多字节字符中间切开
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		// 优先在换行、句末标点或空格处断开
		best := -1
		if i := strings.LastIndexByte(text[:cut], '\n'); i > limit/2 {
			best = i + 1
		} else if i := strings.LastIndex(text[:cut], ". "); i > limit/2 {
			best = i + 2
		} else if i := strings.LastIndexByte(text[:cut], ' '); i > limit/2 {
			best = i + 1
		}
		if best > 0 {
			cut = best
		}
		if cut == 0 {
			_, size := utf8.DecodeRuneInString(text)
			cut = size
		}
		out = append(out, text[:cut])
		text = text[cut:]
	}
	if text != "" {
		out = append(out, text)
	}
	return out
}
