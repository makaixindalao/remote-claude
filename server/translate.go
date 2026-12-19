package main

import (
	"bytes"
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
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
// 支持五种翻译引擎，存在主机的 settings.json（translate 下），所有机器与浏览器共用：
//   - google（默认）：内置免费 Google 翻译接口，开箱即用；自动保护代码块、行内代码、链接与路径
//   - microsoft：微软翻译，留空密钥走免费 Edge 接口开箱即用，填 Azure API Key（及可选区域）走官方接口
//   - mymemory：MyMemory 免费翻译，匿名每天 5000 字符，填邮箱（de 参数）提升到每天 5 万字符；可填多个，用完一个换下一个
//   - volc：字节跳动火山引擎机器翻译（HMAC-SHA256 签名），填入 AccessKey ID 与 AccessKey Secret
//   - openai：用户自配 OpenAI 兼容接口（Base URL + API Key + Model），适合 DeepSeek / GPT / Gemini / 本地 Ollama 等
//
// 为避免反复刷新或并发渲染打爆上游，服务端带单飞合并（singleflight）、有界 LRU 缓存与并发上限。

const (
	translateProviderGoogle    = "google"
	translateProviderMicrosoft = "microsoft"
	translateProviderVolc      = "volc"
	translateProviderOpenAI    = "openai"
	translateProviderMyMemory  = "mymemory"

	translateDisplayReplace   = "replace"
	translateDisplayBilingual = "bilingual"

	defaultGoogleTranslateURL  = "https://translate.googleapis.com/translate_a/single?client=gtx&sl=auto&tl=zh-CN&dt=t"
	defaultMSEdgeTranslateURL  = "https://edge.microsoft.com/translate/translatetext?from=&to=zh-Hans&isEnterpriseClient=false"
	defaultMSAzureTranslateURL = "https://api.cognitive.microsofttranslator.com/translate?api-version=3.0&to=zh-Hans"
	defaultVolcTranslateURL    = "https://translate.volcengineapi.com/?Action=TranslateText&Version=2020-06-01"
	defaultMyMemoryURL         = "https://api.mymemory.translated.net/get"
	myMemoryLangPair           = "en|zh-CN"
	myMemoryQuotaAnon          = 5000
	myMemoryQuotaEmail         = 50000
	myMemoryMaxEmails          = 20
	myMemoryDefaultCooldown    = time.Hour // 额度用完但没解析出恢复时间时，隔多久再试这个邮箱
	volcTranslateRegion        = "cn-north-1"
	volcTranslateService       = "translate"

	translateTestSample = "Let's check `server/chat.go` and fix the race condition before running tests."

	translateCacheMax       = 512
	translateMaxConcurrency = 4
	translateMaxTextRunes   = 50000
	translateMaxBodyBytes   = 256 << 10
	googleChunkMaxBytes     = 3200
	msBatchMaxItems         = 25
	msBatchMaxBytes         = 4000
	volcBatchMaxItems       = 16
	volcBatchMaxBytes       = 4000
	openAIChunkMaxBytes     = 10000
	myMemoryBatchMaxItems   = 16
	myMemoryBatchMaxBytes   = 4000
	myMemoryQueryMaxBytes   = 480 // 官方单次 q 上限 500 字符，留点余量
	myMemoryMaxParallel     = 4
	googleTimeout           = 15 * time.Second
	msTimeout               = 15 * time.Second
	volcTimeout             = 15 * time.Second
	myMemoryTimeout         = 15 * time.Second
	openAITimeout           = 45 * time.Second
)

// TranslateConfig 持久化在 settings.json 中；Thinking / Reply 为 nil 表示默认开启（true）。
type TranslateConfig struct {
	Enabled             bool     `json:"enabled"`
	Thinking            *bool    `json:"thinking,omitempty"`
	Reply               *bool    `json:"reply,omitempty"`
	Provider            string   `json:"provider,omitempty"` // google | microsoft | volc | openai
	Display             string   `json:"display,omitempty"`  // replace | bilingual
	BaseURL             string   `json:"baseUrl,omitempty"`
	APIKey              string   `json:"apiKey,omitempty"`
	Model               string   `json:"model,omitempty"`
	VolcAccessKeyID     string   `json:"volcAccessKeyId,omitempty"`
	VolcAccessKeySecret string   `json:"volcAccessKeySecret,omitempty"`
	MicrosoftAPIKey     string   `json:"microsoftApiKey,omitempty"`
	MicrosoftRegion     string   `json:"microsoftRegion,omitempty"`
	MyMemoryEmails      []string `json:"myMemoryEmails,omitempty"`
}

// translateConfigView 是下发给前端的视图，永远不返回任何明文密钥。
type translateConfigView struct {
	Enabled          bool     `json:"enabled"`
	Thinking         bool     `json:"thinking"`
	Reply            bool     `json:"reply"`
	Provider         string   `json:"provider"`
	Display          string   `json:"display"`
	BaseURL          string   `json:"baseUrl"`
	Model            string   `json:"model"`
	HasAPIKey        bool     `json:"hasApiKey"`
	APIKeyHint       string   `json:"apiKeyHint,omitempty"`
	VolcAccessKeyID  string   `json:"volcAccessKeyId"`
	HasVolcSecret    bool     `json:"hasVolcSecret"`
	VolcSecretHint   string   `json:"volcSecretHint,omitempty"`
	HasMicrosoftKey  bool     `json:"hasMicrosoftKey"`
	MicrosoftKeyHint string   `json:"microsoftKeyHint,omitempty"`
	MicrosoftRegion  string   `json:"microsoftRegion"`
	MyMemoryEmails   []string `json:"myMemoryEmails"`
	// 今天额度已用完、正在冷却的身份（email 为空 = 匿名），不落盘，重启后第一次请求会重新探到
	MyMemoryExhausted []myMemoryExhaustedView `json:"myMemoryExhausted,omitempty"`
}

type myMemoryExhaustedView struct {
	Email string    `json:"email"`
	Until time.Time `json:"until"`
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
	case translateProviderMicrosoft:
		return translateProviderMicrosoft
	case translateProviderVolc:
		return translateProviderVolc
	case translateProviderOpenAI:
		return translateProviderOpenAI
	case translateProviderMyMemory:
		return translateProviderMyMemory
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
		Enabled:          c.Enabled,
		Thinking:         boolDefault(c.Thinking, true),
		Reply:            boolDefault(c.Reply, true),
		Provider:         p,
		Display:          d,
		BaseURL:          strings.TrimSpace(c.BaseURL),
		Model:            strings.TrimSpace(c.Model),
		HasAPIKey:        strings.TrimSpace(c.APIKey) != "",
		APIKeyHint:       maskAPIKey(c.APIKey),
		VolcAccessKeyID:  strings.TrimSpace(c.VolcAccessKeyID),
		HasVolcSecret:    strings.TrimSpace(c.VolcAccessKeySecret) != "",
		VolcSecretHint:   maskAPIKey(c.VolcAccessKeySecret),
		HasMicrosoftKey:  strings.TrimSpace(c.MicrosoftAPIKey) != "",
		MicrosoftKeyHint: maskAPIKey(c.MicrosoftAPIKey),
		MicrosoftRegion:  strings.TrimSpace(c.MicrosoftRegion),
		MyMemoryEmails:   normMyMemoryEmails(c.MyMemoryEmails),
	}
}

var (
	msRegionRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	simpleEmailRe   = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
	myMemoryRetryRe = regexp.MustCompile(`(?i)NEXT AVAILABLE IN\s+(\d+)\s+HOURS?\s+(\d+)\s+MINUTES?(?:\s+(\d+)\s+SECONDS?)?`)
)

func validateTranslateConfig(c TranslateConfig) error {
	p := normTranslateProvider(c.Provider)
	if p == "" {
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
	if len(c.VolcAccessKeyID) > 256 || strings.ContainsFunc(c.VolcAccessKeyID, unicode.IsControl) {
		return errors.New("AccessKey ID 格式不对")
	}
	if len(c.VolcAccessKeySecret) > 512 || strings.ContainsFunc(c.VolcAccessKeySecret, unicode.IsControl) {
		return errors.New("AccessKey Secret 格式不对")
	}
	if len(c.MicrosoftAPIKey) > 256 || strings.ContainsFunc(c.MicrosoftAPIKey, unicode.IsControl) {
		return errors.New("微软 API Key 格式不对")
	}
	if c.MicrosoftRegion != "" && !msRegionRe.MatchString(c.MicrosoftRegion) {
		return errors.New("微软区域（Region）格式不对，例如 eastasia 或 global")
	}
	if len(c.MyMemoryEmails) > myMemoryMaxEmails {
		return fmt.Errorf("MyMemory 邮箱最多填 %d 个", myMemoryMaxEmails)
	}
	for _, e := range c.MyMemoryEmails {
		if len(e) > 254 || !simpleEmailRe.MatchString(e) {
			return fmt.Errorf("邮箱格式不对：%q，例如 name@example.com", oneLine(e, 60))
		}
	}
	switch p {
	case translateProviderOpenAI:
		if strings.TrimSpace(c.BaseURL) == "" {
			return errors.New("使用 OpenAI 兼容接口时请填写接口地址（Base URL）")
		}
		if strings.TrimSpace(c.Model) == "" {
			return errors.New("使用 OpenAI 兼容接口时请填写模型名")
		}
	case translateProviderVolc:
		if strings.TrimSpace(c.VolcAccessKeyID) == "" {
			return errors.New("使用火山翻译时请填写 AccessKey ID")
		}
		if strings.TrimSpace(c.VolcAccessKeySecret) == "" {
			return errors.New("使用火山翻译时请填写 AccessKey Secret")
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
	msEdgeURL  string
	msAzureURL string
	volcURL    string
	mmURL      string
	now        func() time.Time
	httpClient *http.Client
	sem        chan struct{}
	mmSem      chan struct{} // MyMemory 不支持批量，一行一请求，单独限流免得被封 IP

	mmMu        sync.Mutex
	mmExhausted map[string]time.Time // 小写邮箱（"" = 匿名）→ 额度恢复时间

	mu       sync.Mutex
	cache    map[string]*list.Element
	order    *list.List
	inflight map[string]*translateFlight
}

func newTranslator() *translator {
	return &translator{
		googleURL:   defaultGoogleTranslateURL,
		msEdgeURL:   defaultMSEdgeTranslateURL,
		msAzureURL:  defaultMSAzureTranslateURL,
		volcURL:     defaultVolcTranslateURL,
		mmURL:       defaultMyMemoryURL,
		now:         time.Now,
		httpClient:  &http.Client{},
		sem:         make(chan struct{}, translateMaxConcurrency),
		mmSem:       make(chan struct{}, myMemoryMaxParallel),
		mmExhausted: map[string]time.Time{},
		cache:       map[string]*list.Element{},
		order:       list.New(),
		inflight:    map[string]*translateFlight{},
	}
}

func (tr *translator) cacheKey(cfg TranslateConfig, text string) string {
	h := sha256.New()
	provider := normTranslateProvider(cfg.Provider)
	h.Write([]byte(provider))
	h.Write([]byte{0})
	switch provider {
	case translateProviderOpenAI:
		h.Write([]byte(strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")))
		h.Write([]byte{0})
		h.Write([]byte(strings.TrimSpace(cfg.Model)))
		h.Write([]byte{0})
	case translateProviderMicrosoft:
		if strings.TrimSpace(cfg.MicrosoftAPIKey) != "" {
			h.Write([]byte("azure"))
		} else {
			h.Write([]byte("free"))
		}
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
	switch normTranslateProvider(cfg.Provider) {
	case translateProviderOpenAI, translateProviderMyMemory:
		// MyMemory 逐行请求，长回复要几十次往返，给足时间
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
	case translateProviderMicrosoft:
		return tr.translateMicrosoft(ctx, cfg, text)
	case translateProviderVolc:
		return tr.translateVolc(ctx, cfg, text)
	case translateProviderOpenAI:
		return tr.translateOpenAI(ctx, cfg, text)
	case translateProviderMyMemory:
		return tr.translateMyMemory(ctx, cfg, text)
	default:
		return tr.translateGoogle(ctx, text)
	}
}

// ---- HTTP 接口 ----

type translateConfigPatch struct {
	Enabled             *bool     `json:"enabled"`
	Thinking            *bool     `json:"thinking"`
	Reply               *bool     `json:"reply"`
	Provider            *string   `json:"provider"`
	Display             *string   `json:"display"`
	BaseURL             *string   `json:"baseUrl"`
	APIKey              *string   `json:"apiKey"`
	ClearAPIKey         bool      `json:"clearApiKey"`
	Model               *string   `json:"model"`
	VolcAccessKeyID     *string   `json:"volcAccessKeyId"`
	VolcAccessKeySecret *string   `json:"volcAccessKeySecret"`
	ClearVolcSecret     bool      `json:"clearVolcSecret"`
	MicrosoftAPIKey     *string   `json:"microsoftApiKey"`
	ClearMicrosoftKey   bool      `json:"clearMicrosoftKey"`
	MicrosoftRegion     *string   `json:"microsoftRegion"`
	MyMemoryEmails      *[]string `json:"myMemoryEmails"`
}

func applyTranslatePatch(base TranslateConfig, body translateConfigPatch) (TranslateConfig, error) {
	next := base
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
			return TranslateConfig{}, errors.New("不支持的翻译引擎")
		}
		next.Provider = p
	}
	if body.Display != nil {
		d := normTranslateDisplay(*body.Display)
		if d == "" {
			return TranslateConfig{}, errors.New("不支持的展示方式")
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
	if body.VolcAccessKeyID != nil {
		next.VolcAccessKeyID = strings.TrimSpace(*body.VolcAccessKeyID)
	}
	if body.ClearVolcSecret {
		next.VolcAccessKeySecret = ""
	} else if body.VolcAccessKeySecret != nil && strings.TrimSpace(*body.VolcAccessKeySecret) != "" {
		next.VolcAccessKeySecret = strings.TrimSpace(*body.VolcAccessKeySecret)
	}
	if body.ClearMicrosoftKey {
		next.MicrosoftAPIKey = ""
	} else if body.MicrosoftAPIKey != nil && strings.TrimSpace(*body.MicrosoftAPIKey) != "" {
		next.MicrosoftAPIKey = strings.TrimSpace(*body.MicrosoftAPIKey)
	}
	if body.MicrosoftRegion != nil {
		next.MicrosoftRegion = strings.TrimSpace(*body.MicrosoftRegion)
	}
	if body.MyMemoryEmails != nil {
		next.MyMemoryEmails = normMyMemoryEmails(*body.MyMemoryEmails)
	}
	if err := validateTranslateConfig(next); err != nil {
		return TranslateConfig{}, err
	}
	return next, nil
}

// translateView 在配置视图上补一份 MyMemory 各邮箱的冷却状态（只在内存里，配置本身不存）
func (s *Server) translateView(c TranslateConfig) translateConfigView {
	v := c.view()
	if normTranslateProvider(c.Provider) == translateProviderMyMemory {
		v.MyMemoryExhausted = s.translator.myMemoryExhaustedList(c)
	}
	return v
}

// GET /api/translate/config
func (s *Server) handleTranslateConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.translateView(s.translateConfig()))
}

// POST /api/translate/config：支持局部更新（如页头一键切换 enabled），未传密钥时保留已存密钥
func (s *Server) handleTranslateConfigSave(w http.ResponseWriter, r *http.Request) {
	var body translateConfigPatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	next, err := applyTranslatePatch(s.translateConfig(), body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	saved := next
	if err := s.settings.update(func(v *Settings) { v.Translate = &saved }); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, s.translateView(saved))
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
	var body translateConfigPatch
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, "请求格式不对")
			return
		}
	}
	cfg, err := applyTranslatePatch(s.translateConfig(), body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	start := time.Now()
	out, _, err := s.translator.translate(r.Context(), cfg, translateTestSample, true)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	p := normTranslateProvider(cfg.Provider)
	resp := map[string]any{
		"ok":         true,
		"sample":     translateTestSample,
		"translated": out,
		"provider":   p,
		"durationMs": time.Since(start).Milliseconds(),
	}
	if p == translateProviderOpenAI {
		resp["model"] = cfg.Model
	}
	if p == translateProviderMicrosoft && strings.TrimSpace(cfg.MicrosoftAPIKey) != "" {
		resp["azure"] = true
	}
	if p == translateProviderMyMemory {
		resp["dailyQuota"] = myMemoryDailyQuota(cfg)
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

// ---- 通用 Markdown 保护与分批管线（Google / 微软 / 火山 / MyMemory 共用） ----

type proseLine struct {
	prefix string
	body   string
	suffix string // \n 或 \r\n 或 ""
	skip   bool
}

// translateProtectedMarkdown 先拆分围栏代码块，再对正文段保护行内代码、链接与路径并保留行首 Markdown 标记，
// 按批调用 batchFn 翻译后精准还原。
func translateProtectedMarkdown(
	ctx context.Context,
	text string,
	maxItems int,
	maxBytes int,
	batchFn func(context.Context, []string) ([]string, error),
) (string, error) {
	segs := splitFencedCode(text)
	var b strings.Builder
	b.Grow(len(text))
	for _, seg := range segs {
		if seg.isCode || strings.TrimSpace(seg.text) == "" {
			b.WriteString(seg.text)
			continue
		}
		translated, err := translateProtectedProse(ctx, seg.text, maxItems, maxBytes, batchFn)
		if err != nil {
			return "", err
		}
		b.WriteString(translated)
	}
	return b.String(), nil
}

func translateProtectedProse(
	ctx context.Context,
	prose string,
	maxItems int,
	maxBytes int,
	batchFn func(context.Context, []string) ([]string, error),
) (string, error) {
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

	// 单行超长时按句/空白二次切分；常规行按条数与字节上限合并批量请求
	translateOversized := func(s string) (string, error) {
		chunks := splitLongText(s, maxBytes)
		var sb strings.Builder
		for _, ch := range chunks {
			res, err := batchFn(ctx, []string{ch})
			if err != nil {
				return "", err
			}
			if len(res) != 1 {
				return "", errors.New("翻译接口返回条数不匹配")
			}
			sb.WriteString(res[0])
		}
		return sb.String(), nil
	}

	for pos := 0; pos < len(activeIdx); {
		first := activeIdx[pos]
		if len(lines[first].body) > maxBytes {
			out, err := translateOversized(lines[first].body)
			if err != nil {
				return "", err
			}
			lines[first].body = out
			pos++
			continue
		}
		var batch []int
		batchBytes := 0
		for pos < len(activeIdx) {
			idx := activeIdx[pos]
			need := len(lines[idx].body) + 1
			if len(lines[idx].body) > maxBytes {
				break
			}
			if len(batch) > 0 && ((maxItems > 0 && len(batch) >= maxItems) || batchBytes+need > maxBytes) {
				break
			}
			batch = append(batch, idx)
			batchBytes += need
			pos++
		}
		parts := make([]string, len(batch))
		for i, idx := range batch {
			parts[i] = lines[idx].body
		}
		got, err := batchFn(ctx, parts)
		if err != nil {
			return "", err
		}
		if len(got) != len(batch) {
			return "", errors.New("翻译接口返回条数与请求不一致")
		}
		for i, idx := range batch {
			lines[idx].body = got[i]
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

// ---- 引擎 1：内置免费 Google 翻译 ----

func (tr *translator) translateGoogle(ctx context.Context, text string) (string, error) {
	return translateProtectedMarkdown(ctx, text, 0, googleChunkMaxBytes, tr.translateGoogleBatch)
}

func (tr *translator) translateGoogleBatch(ctx context.Context, parts []string) ([]string, error) {
	if len(parts) == 1 {
		res, err := tr.callGoogle(ctx, parts[0])
		if err != nil {
			return nil, err
		}
		return []string{res}, nil
	}
	res, err := tr.callGoogle(ctx, strings.Join(parts, "\n"))
	if err != nil {
		return nil, err
	}
	got := strings.Split(res, "\n")
	if len(got) == len(parts) {
		return got, nil
	}
	// 极少数情况 Google 合并或拆开了换行：逐行翻译兜底，保证前缀绝不错位
	out := make([]string, len(parts))
	for i, p := range parts {
		one, err := tr.callGoogle(ctx, p)
		if err != nil {
			return nil, err
		}
		out[i] = one
	}
	return out, nil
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
			return "", errors.New("Google 翻译触发频控（429），请稍后再试或在设置中改用微软、火山或 OpenAI 兼容 API")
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

// ---- 引擎 2：微软翻译（默认免费 Edge 接口，填 API Key 后自动切官方 Azure Translator） ----

func (tr *translator) translateMicrosoft(ctx context.Context, cfg TranslateConfig, text string) (string, error) {
	return translateProtectedMarkdown(ctx, text, msBatchMaxItems, msBatchMaxBytes, func(c context.Context, parts []string) ([]string, error) {
		return tr.callMicrosoft(c, cfg, parts)
	})
}

func (tr *translator) callMicrosoft(ctx context.Context, cfg TranslateConfig, parts []string) ([]string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, msTimeout)
	defer cancel()

	key := strings.TrimSpace(cfg.MicrosoftAPIKey)
	var (
		endpoint  string
		bodyBytes []byte
		err       error
	)
	if key != "" {
		endpoint = tr.msAzureURL
		items := make([]struct {
			Text string `json:"Text"`
		}, len(parts))
		for i, p := range parts {
			items[i].Text = p
		}
		bodyBytes, err = json.Marshal(items)
	} else {
		endpoint = tr.msEdgeURL
		bodyBytes, err = json.Marshal(parts)
	}
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Ocp-Apim-Subscription-Key", key)
		if region := strings.TrimSpace(cfg.MicrosoftRegion); region != "" {
			req.Header.Set("Ocp-Apim-Subscription-Region", region)
		}
	}

	resp, err := tr.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接微软翻译失败：%w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("读取微软翻译响应失败：%w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		switch resp.StatusCode {
		case http.StatusTooManyRequests:
			return nil, errors.New("微软翻译触发频控（429），请稍后再试或填写 Azure API Key / 切换其他引擎")
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, fmt.Errorf("微软翻译认证失败（%d），请检查 Azure API Key 与区域设置：%s", resp.StatusCode, extractOpenAIError(raw))
		default:
			return nil, fmt.Errorf("微软翻译返回 %d：%s", resp.StatusCode, extractOpenAIError(raw))
		}
	}

	var parsed []struct {
		Translations []struct {
			Text string `json:"text"`
		} `json:"translations"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("解析微软翻译响应失败：%w", err)
	}
	if len(parsed) != len(parts) {
		return nil, fmt.Errorf("微软翻译返回条数不匹配（期望 %d，收到 %d）", len(parts), len(parsed))
	}
	out := make([]string, len(parts))
	for i, item := range parsed {
		if len(item.Translations) == 0 {
			return nil, errors.New("微软翻译返回结果为空")
		}
		out[i] = item.Translations[0].Text
	}
	return out, nil
}

// ---- 引擎 3：MyMemory（GET /get?q=&langpair=en|zh-CN&de=邮箱） ----
//
// 免费额度按「源文字符数」每天计：匿名 5000，带 de=有效邮箱 提升到 5 万，无需注册。
// 可填多个邮箱：按填写顺序用，某个报额度用完就记下恢复时间、换下一个，全用完再退回匿名额度。
// 实测把多行用 \n 拼成一次请求时会漏译某些行，单次 q 又限 500 字符，所以每行（及长行切出的每段）
// 单独请求，并发由 mmSem 统一限流。额度按字符算，不做失败后逐行重试那种会重复计费的兜底。

// errMyMemoryQuota 表示当前身份今天的额度用完了，retryAfter 是 MyMemory 告诉的恢复等待时间（解析不出为 0）
type errMyMemoryQuota struct {
	retryAfter time.Duration
}

func (e *errMyMemoryQuota) Error() string { return "MyMemory 额度已用完" }

func normMyMemoryEmails(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range in {
		// 兼容一行里用逗号、分号或空格隔开好几个
		for _, e := range strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == ';' || r == '，' || r == '；' || unicode.IsSpace(r)
		}) {
			k := strings.ToLower(e)
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, e)
		}
	}
	return out
}

func myMemoryDailyQuota(cfg TranslateConfig) int {
	if n := len(normMyMemoryEmails(cfg.MyMemoryEmails)); n > 0 {
		return n * myMemoryQuotaEmail
	}
	return myMemoryQuotaAnon
}

// myMemoryIdentities 是按优先级排好的身份：先各个邮箱，最后匿名（""）
func myMemoryIdentities(cfg TranslateConfig) []string {
	return append(normMyMemoryEmails(cfg.MyMemoryEmails), "")
}

// pickMyMemoryIdentity 返回第一个还没用完的身份；都在冷却时 ok=false，earliest 是最早恢复的时间
func (tr *translator) pickMyMemoryIdentity(cfg TranslateConfig) (id string, ok bool, earliest time.Time) {
	now := tr.now()
	tr.mmMu.Lock()
	defer tr.mmMu.Unlock()
	for _, cand := range myMemoryIdentities(cfg) {
		until, cooling := tr.mmExhausted[strings.ToLower(cand)]
		if !cooling || !now.Before(until) {
			delete(tr.mmExhausted, strings.ToLower(cand))
			return cand, true, time.Time{}
		}
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	return "", false, earliest
}

func (tr *translator) markMyMemoryExhausted(id string, retryAfter time.Duration) {
	if retryAfter <= 0 {
		retryAfter = myMemoryDefaultCooldown
	}
	tr.mmMu.Lock()
	tr.mmExhausted[strings.ToLower(id)] = tr.now().Add(retryAfter)
	tr.mmMu.Unlock()
}

func (tr *translator) myMemoryExhaustedList(cfg TranslateConfig) []myMemoryExhaustedView {
	now := tr.now()
	tr.mmMu.Lock()
	defer tr.mmMu.Unlock()
	var out []myMemoryExhaustedView
	for _, id := range myMemoryIdentities(cfg) {
		if until, ok := tr.mmExhausted[strings.ToLower(id)]; ok && now.Before(until) {
			out = append(out, myMemoryExhaustedView{Email: id, Until: until})
		}
	}
	return out
}

func (tr *translator) translateMyMemory(ctx context.Context, cfg TranslateConfig, text string) (string, error) {
	return translateProtectedMarkdown(ctx, text, myMemoryBatchMaxItems, myMemoryBatchMaxBytes, func(c context.Context, parts []string) ([]string, error) {
		return tr.translateMyMemoryParts(c, cfg, parts)
	})
}

// translateMyMemoryParts 把每条再切成 ≤480 字节的小段，全部并发请求后按原顺序拼回。
func (tr *translator) translateMyMemoryParts(ctx context.Context, cfg TranslateConfig, parts []string) ([]string, error) {
	type piece struct {
		part int
		text string
		out  string
	}
	var pieces []*piece
	for i, p := range parts {
		for _, ch := range splitLongText(p, myMemoryQueryMaxBytes) {
			pieces = append(pieces, &piece{part: i, text: ch})
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	for _, pc := range pieces {
		if strings.TrimSpace(pc.text) == "" {
			pc.out = pc.text
			continue
		}
		wg.Add(1)
		go func(pc *piece) {
			defer wg.Done()
			select {
			case tr.mmSem <- struct{}{}:
				defer func() { <-tr.mmSem }()
			case <-ctx.Done():
				return
			}
			out, err := tr.translateMyMemoryOne(ctx, cfg, pc.text)
			if err != nil {
				errOnce.Do(func() {
					firstErr = err
					cancel()
				})
				return
			}
			pc.out = out
		}(pc)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	out := make([]strings.Builder, len(parts))
	for _, pc := range pieces {
		out[pc.part].WriteString(pc.out)
	}
	res := make([]string, len(parts))
	for i := range out {
		res[i] = out[i].String()
	}
	return res, nil
}

// translateMyMemoryOne 用当前可用的身份翻一段；撞上额度用完就记冷却、换下一个身份重试同一段
func (tr *translator) translateMyMemoryOne(ctx context.Context, cfg TranslateConfig, text string) (string, error) {
	for range len(myMemoryIdentities(cfg)) + 1 {
		id, ok, earliest := tr.pickMyMemoryIdentity(cfg)
		if !ok {
			return "", myMemoryAllExhaustedError(cfg, earliest.Sub(tr.now()))
		}
		out, err := tr.callMyMemory(ctx, id, text)
		var qe *errMyMemoryQuota
		if errors.As(err, &qe) {
			tr.markMyMemoryExhausted(id, qe.retryAfter)
			continue
		}
		return out, err
	}
	_, _, earliest := tr.pickMyMemoryIdentity(cfg)
	return "", myMemoryAllExhaustedError(cfg, earliest.Sub(tr.now()))
}

func (tr *translator) callMyMemory(ctx context.Context, email, text string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, myMemoryTimeout)
	defer cancel()

	q := url.Values{}
	q.Set("q", text)
	q.Set("langpair", myMemoryLangPair)
	if email != "" {
		q.Set("de", email)
	}
	endpoint := tr.mmURL
	if strings.Contains(endpoint, "?") {
		endpoint += "&" + q.Encode()
	} else {
		endpoint += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; rcweb/1.0)")

	resp, err := tr.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("连接 MyMemory 失败：%w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", fmt.Errorf("读取 MyMemory 响应失败：%w", err)
	}

	var parsed struct {
		ResponseData struct {
			TranslatedText string `json:"translatedText"`
		} `json:"responseData"`
		// 实测成功时是数字 200，出错时是字符串 "403"，两种都要接住
		ResponseStatus  json.RawMessage `json:"responseStatus"`
		ResponseDetails string          `json:"responseDetails"`
		QuotaFinished   *bool           `json:"quotaFinished"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		if resp.StatusCode == http.StatusTooManyRequests {
			return "", &errMyMemoryQuota{}
		}
		return "", fmt.Errorf("MyMemory 返回 %d：%s", resp.StatusCode, oneLine(string(raw), 160))
	}
	status, _ := strconv.Atoi(strings.Trim(strings.TrimSpace(string(parsed.ResponseStatus)), `"`))
	translated := parsed.ResponseData.TranslatedText
	detail := strings.TrimSpace(parsed.ResponseDetails)
	if detail == "" {
		detail = translated
	}
	quotaHit := status == http.StatusTooManyRequests || resp.StatusCode == http.StatusTooManyRequests ||
		(parsed.QuotaFinished != nil && *parsed.QuotaFinished) ||
		strings.HasPrefix(strings.ToUpper(strings.TrimSpace(translated)), "MYMEMORY WARNING")
	if quotaHit {
		return "", &errMyMemoryQuota{retryAfter: parseMyMemoryRetry(detail)}
	}
	if status != http.StatusOK {
		if strings.Contains(strings.ToUpper(detail), "INVALID EMAIL") {
			return "", fmt.Errorf("MyMemory 不认邮箱 %q（INVALID EMAIL PROVIDED），请换一个有效邮箱", email)
		}
		return "", fmt.Errorf("MyMemory 返回 %d：%s", status, oneLine(detail, 160))
	}
	// 个别结果会带 HTML 实体（&#39; 等）；原文本身含 & 时不动，免得误伤
	if !strings.Contains(text, "&") {
		translated = html.UnescapeString(translated)
	}
	return translated, nil
}

// parseMyMemoryRetry 从 "NEXT AVAILABLE IN  10 HOURS 22 MINUTES 33 SECONDS" 里取出等待时间
func parseMyMemoryRetry(detail string) time.Duration {
	m := myMemoryRetryRe.FindStringSubmatch(detail)
	if m == nil {
		return 0
	}
	h, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	sec, _ := strconv.Atoi(m[3])
	return time.Duration(h)*time.Hour + time.Duration(mi)*time.Minute + time.Duration(sec)*time.Second
}

func myMemoryAllExhaustedError(cfg TranslateConfig, wait time.Duration) error {
	when := "稍后恢复"
	if wait > 0 {
		h, m := int(wait/time.Hour), int(wait%time.Hour/time.Minute)
		when = fmt.Sprintf("约 %d 小时 %d 分钟后恢复", h, m)
	}
	n := len(normMyMemoryEmails(cfg.MyMemoryEmails))
	if n == 0 {
		return fmt.Errorf("MyMemory 今天的匿名额度（5000 字符）用完了，%s；在设置里填邮箱可提升到每天 5 万字符", when)
	}
	return fmt.Errorf("MyMemory 的 %d 个邮箱和匿名额度今天都用完了，%s；可先切换 Google / 微软翻译", n, when)
}

// ---- 引擎 4：火山翻译（Volcengine TranslateText 2020-06-01，HMAC-SHA256 V4 签名） ----

func (tr *translator) translateVolc(ctx context.Context, cfg TranslateConfig, text string) (string, error) {
	return translateProtectedMarkdown(ctx, text, volcBatchMaxItems, volcBatchMaxBytes, func(c context.Context, parts []string) ([]string, error) {
		return tr.callVolc(c, cfg, parts)
	})
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256Bytes(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func signVolcRequest(req *http.Request, body []byte, accessKeyID, accessKeySecret string, now time.Time) {
	t := now.UTC()
	xDate := t.Format("20060102T150405Z")
	shortDate := t.Format("20060102")
	payloadHash := sha256Hex(body)
	contentType := "application/json"

	host := req.URL.Host
	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	// url.Values.Encode() 自动按字典序排列 query 键
	canonicalQuery := req.URL.Query().Encode()

	canonicalHeaders := fmt.Sprintf(
		"content-type:%s\nhost:%s\nx-content-sha256:%s\nx-date:%s\n",
		contentType, host, payloadHash, xDate,
	)
	signedHeaders := "content-type;host;x-content-sha256;x-date"
	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	credScope := fmt.Sprintf("%s/%s/%s/request", shortDate, volcTranslateRegion, volcTranslateService)
	stringToSign := strings.Join([]string{
		"HMAC-SHA256",
		xDate,
		credScope,
		sha256Hex([]byte(canonicalReq)),
	}, "\n")

	// 火山引擎 V4 签名密钥链：首层直接以原始 AccessKeySecret 作为 HMAC 密钥（不加 AWS4 前缀）
	kDate := hmacSHA256Bytes([]byte(accessKeySecret), shortDate)
	kRegion := hmacSHA256Bytes(kDate, volcTranslateRegion)
	kService := hmacSHA256Bytes(kRegion, volcTranslateService)
	kSigning := hmacSHA256Bytes(kService, "request")
	signature := hex.EncodeToString(hmacSHA256Bytes(kSigning, stringToSign))

	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-Date", xDate)
	req.Header.Set("X-Content-Sha256", payloadHash)
	req.Header.Set("Authorization", fmt.Sprintf(
		"HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKeyID, credScope, signedHeaders, signature,
	))
}

func (tr *translator) callVolc(ctx context.Context, cfg TranslateConfig, parts []string) ([]string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, volcTimeout)
	defer cancel()

	bodyBytes, err := json.Marshal(struct {
		TargetLanguage string   `json:"TargetLanguage"`
		TextList       []string `json:"TextList"`
	}{
		TargetLanguage: "zh",
		TextList:       parts,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, tr.volcURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	nowFn := tr.now
	if nowFn == nil {
		nowFn = time.Now
	}
	signVolcRequest(req, bodyBytes, strings.TrimSpace(cfg.VolcAccessKeyID), strings.TrimSpace(cfg.VolcAccessKeySecret), nowFn())

	resp, err := tr.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接火山翻译失败：%w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("读取火山翻译响应失败：%w", err)
	}

	var parsed struct {
		TranslationList []struct {
			Translation string `json:"Translation"`
		} `json:"TranslationList"`
		ResponseMetadata struct {
			Error *struct {
				Code    string `json:"Code"`
				Message string `json:"Message"`
			} `json:"Error"`
		} `json:"ResponseMetadata"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("火山翻译返回 %d：%s", resp.StatusCode, oneLine(string(raw), 180))
		}
		return nil, fmt.Errorf("解析火山翻译响应失败：%w", err)
	}
	if e := parsed.ResponseMetadata.Error; e != nil {
		msg := oneLine(e.Message, 200)
		if e.Code != "" {
			return nil, fmt.Errorf("火山翻译报错（%s）：%s", e.Code, msg)
		}
		return nil, fmt.Errorf("火山翻译报错：%s", msg)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("火山翻译返回 %d：%s", resp.StatusCode, oneLine(string(raw), 180))
	}
	if len(parsed.TranslationList) != len(parts) {
		return nil, fmt.Errorf("火山翻译返回条数不匹配（期望 %d，收到 %d）", len(parts), len(parsed.TranslationList))
	}
	out := make([]string, len(parts))
	for i, item := range parsed.TranslationList {
		out[i] = item.Translation
	}
	return out, nil
}

// ---- 引擎 5：OpenAI 兼容 API ----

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
