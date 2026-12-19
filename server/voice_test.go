package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 一段最小的 WAV：44 字节的头 + 一点采样
func testWAV() []byte {
	b := []byte("RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00")
	return append(b, bytes.Repeat([]byte{0x01, 0x02}, 64)...)
}

// voiceRequest 拼一个 /api/voice/transcribe 的请求；config 不空就带上（设置页「试一下」）
func voiceRequest(t *testing.T, audio []byte, config string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if config != "" {
		must(t, mw.WriteField("config", config))
	}
	part, err := mw.CreateFormFile("audio", "voice.wav")
	must(t, err)
	part.Write(audio)
	must(t, mw.Close())
	r := httptest.NewRequest(http.MethodPost, "/api/voice/transcribe", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func voiceTranscribe(t *testing.T, s *Server, audio []byte, config string) (int, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleVoiceTranscribe(w, voiceRequest(t, audio, config))
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestVoiceConfigAndMasking(t *testing.T) {
	s := newTestTranslateServer(t)
	get := func(srv *Server) voiceConfigView {
		w := httptest.NewRecorder()
		srv.handleVoiceConfig(w, httptest.NewRequest(http.MethodGet, "/api/voice/config", nil))
		var out voiceConfigView
		must(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}
	post := func(body string) (int, map[string]any) {
		w := httptest.NewRecorder()
		s.handleVoiceConfigSave(w, httptest.NewRequest(http.MethodPost, "/api/voice/config", strings.NewReader(body)))
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	// 没设过：开着，用浏览器自带的识别
	if v := get(s); !v.Enabled || v.Provider != "browser" || v.HasAPIKey {
		t.Fatalf("默认配置不对: %+v", v)
	}

	// 换成接口却没填地址、模型：不给存
	if code, _ := post(`{"provider":"transcribe"}`); code != http.StatusBadRequest {
		t.Fatalf("没填地址也存上了: %d", code)
	}
	if code, _ := post(`{"provider":"chat","baseUrl":"ftp://x","model":"m"}`); code != http.StatusBadRequest {
		t.Fatalf("地址不是 http 也存上了: %d", code)
	}
	if v := get(s); v.Provider != "browser" {
		t.Fatalf("没存上的不该生效: %+v", v)
	}

	code, resp := post(`{"provider":"transcribe","baseUrl":" https://api.example.com/v1/ ","apiKey":"sk-voice-secret-4321","model":"whisper-1","language":"zh","hint":"rcweb   tmux\nworktree"}`)
	if code != http.StatusOK {
		t.Fatalf("保存失败: %d %+v", code, resp)
	}
	if _, leaked := resp["apiKey"]; leaked {
		t.Fatalf("应答里不该带明文密钥: %+v", resp)
	}
	v := get(s)
	if v.Provider != "transcribe" || v.BaseURL != "https://api.example.com/v1/" || v.Model != "whisper-1" || !v.HasAPIKey ||
		v.APIKeyHint != "sk-•••4321" || v.Language != "zh" || v.Hint != "rcweb tmux worktree" {
		t.Fatalf("存下来的不对: %+v", v)
	}

	// 只关掉开关：别的不动，密钥还在
	if code, _ := post(`{"enabled":false}`); code != http.StatusOK {
		t.Fatalf("关不掉: %d", code)
	}
	if v := get(s); v.Enabled || !v.HasAPIKey || v.Provider != "transcribe" {
		t.Fatalf("局部更新动了别的: %+v", v)
	}
	if s.voiceConfig().APIKey != "sk-voice-secret-4321" {
		t.Fatal("密钥丢了")
	}

	// 存在 settings.json 里：重开一个 Server 还在
	s2 := newServer(s.cfg)
	if v := get(s2); v.Provider != "transcribe" || !v.HasAPIKey || v.Enabled {
		t.Fatalf("重开后没读回来: %+v", v)
	}

	if code, _ := post(`{"clearApiKey":true}`); code != http.StatusOK {
		t.Fatalf("清不掉密钥: %d", code)
	}
	if v := get(s); v.HasAPIKey {
		t.Fatalf("密钥没清掉: %+v", v)
	}
	if code, _ := post(`{"language":"中文"}`); code != http.StatusBadRequest {
		t.Fatalf("语言乱写也存上了: %d", code)
	}
}

func TestVoiceTranscriptions(t *testing.T) {
	s := newTestTranslateServer(t)
	wav := testWAV()
	var got struct {
		path, auth, model, lang, prompt, fileName, fileType string
		file                                                []byte
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.auth = r.URL.Path, r.Header.Get("Authorization")
		must(t, r.ParseMultipartForm(1<<20))
		got.model, got.lang, got.prompt = r.FormValue("model"), r.FormValue("language"), r.FormValue("prompt")
		f, fh, err := r.FormFile("file")
		must(t, err)
		got.fileName, got.fileType = fh.Filename, fh.Header.Get("Content-Type")
		got.file, _ = io.ReadAll(f)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"text":"  把 server/chat.go 里的竞态修一下。\n"}`)
	}))
	defer up.Close()

	cfg := VoiceConfig{Provider: "transcribe", BaseURL: up.URL + "/v1", APIKey: "sk-up", Model: "whisper-1", Language: "zh-CN", Hint: "rcweb tmux"}
	must(t, s.settings.update(func(v *Settings) { v.Voice = &cfg }))

	code, out := voiceTranscribe(t, s, wav, "")
	if code != http.StatusOK || out["text"] != "把 server/chat.go 里的竞态修一下。" || out["provider"] != "transcribe" || out["model"] != "whisper-1" {
		t.Fatalf("转写结果不对: %d %+v", code, out)
	}
	if got.path != "/v1/audio/transcriptions" || got.auth != "Bearer sk-up" || got.model != "whisper-1" || got.lang != "zh" || got.prompt != "rcweb tmux" ||
		got.fileName != "audio.wav" || got.fileType != "audio/wav" || !bytes.Equal(got.file, wav) {
		t.Fatalf("发给上游的不对: %+v", got)
	}

	// 认不出的格式、空的：不往上游发
	got.path = ""
	for _, bad := range [][]byte{nil, []byte("RIFF"), bytes.Repeat([]byte("not audio "), 20)} {
		if code, out := voiceTranscribe(t, s, bad, ""); code != http.StatusBadRequest || got.path != "" {
			t.Fatalf("坏录音没拦住: %d %+v", code, out)
		}
	}
}

func TestVoiceTranscribeUpstreamReplies(t *testing.T) {
	s := newTestTranslateServer(t)
	var status int
	var ctype, reply string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ctype)
		w.WriteHeader(status)
		io.WriteString(w, reply)
	}))
	defer up.Close()
	// 填的是完整地址也行
	cfg := VoiceConfig{Provider: "transcribe", BaseURL: up.URL + "/v1/audio/transcriptions", Model: "m"}
	must(t, s.settings.update(func(v *Settings) { v.Voice = &cfg }))

	// 上游报错：把它的话带回来
	status, ctype, reply = 401, "application/json", `{"error":{"message":"Incorrect API key provided"}}`
	if code, out := voiceTranscribe(t, s, testWAV(), ""); code != http.StatusBadGateway || !strings.Contains(out["error"].(string), "Incorrect API key") {
		t.Fatalf("上游报错没带回来: %d %+v", code, out)
	}
	// 自建服务直接回文字
	status, ctype, reply = 200, "text/plain; charset=utf-8", "hello world\n"
	if code, out := voiceTranscribe(t, s, testWAV(), ""); code != http.StatusOK || out["text"] != "hello world" {
		t.Fatalf("纯文字应答没认: %d %+v", code, out)
	}
	// 回了个网页（地址填错了）：不能当成转写结果塞进输入框
	status, ctype, reply = 200, "text/html", "<html>welcome</html>"
	if code, out := voiceTranscribe(t, s, testWAV(), ""); code != http.StatusBadGateway {
		t.Fatalf("网页被当成了转写结果: %d %+v", code, out)
	}
	// 没听到说话：空的，不算出错
	status, ctype, reply = 200, "application/json", `{"text":""}`
	if code, out := voiceTranscribe(t, s, testWAV(), ""); code != http.StatusOK || out["text"] != "" {
		t.Fatalf("空结果: %d %+v", code, out)
	}
}

func TestVoiceChat(t *testing.T) {
	s := newTestTranslateServer(t)
	wav := testWAV()
	var path string
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	reply := `{"choices":[{"message":{"content":"<think>先听一遍</think>\n帮我跑一下 go test。"}}]}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		must(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
	}))
	defer up.Close()

	cfg := VoiceConfig{Provider: "chat", BaseURL: up.URL + "/v1beta/openai/", Model: "gemini-flash", Language: "zh", Hint: "rcweb"}
	must(t, s.settings.update(func(v *Settings) { v.Voice = &cfg }))

	code, out := voiceTranscribe(t, s, wav, "")
	if code != http.StatusOK || out["text"] != "帮我跑一下 go test。" {
		t.Fatalf("转写结果不对: %d %+v", code, out)
	}
	if path != "/v1beta/openai/chat/completions" || req.Model != "gemini-flash" || len(req.Messages) != 2 || req.Messages[0].Role != "system" {
		t.Fatalf("请求不对: %s %+v", path, req)
	}
	var sys string
	must(t, json.Unmarshal(req.Messages[0].Content, &sys))
	if !strings.Contains(sys, "不要回答") || !strings.Contains(sys, "主要说中文") || !strings.Contains(sys, "rcweb") {
		t.Fatalf("提示词里少东西: %s", sys)
	}
	var parts []struct {
		Type       string `json:"type"`
		InputAudio struct {
			Data, Format string
		} `json:"input_audio"`
	}
	must(t, json.Unmarshal(req.Messages[1].Content, &parts))
	if len(parts) != 2 || parts[1].Type != "input_audio" || parts[1].InputAudio.Format != "wav" {
		t.Fatalf("音频那一段不对: %+v", parts)
	}
	if data, _ := base64.StdEncoding.DecodeString(parts[1].InputAudio.Data); !bytes.Equal(data, wav) {
		t.Fatal("音频内容对不上")
	}

	// 没人说话：模型照约定什么都不回
	reply = `{"choices":[{"message":{"content":null}}]}`
	if code, out := voiceTranscribe(t, s, wav, ""); code != http.StatusOK || out["text"] != "" {
		t.Fatalf("空结果: %d %+v", code, out)
	}
}

// 上游不认 language（当成参数错误退回来）：去掉它再发一次
func TestVoiceTranscriptionsRetryWithoutLanguage(t *testing.T) {
	s := newTestTranslateServer(t)
	var langs []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		must(t, r.ParseMultipartForm(1<<20))
		_, has := r.MultipartForm.Value["language"]
		langs = append(langs, r.FormValue("language"))
		if has {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"Unknown parameter: 'language'"}}`)
			return
		}
		io.WriteString(w, `{"text":"好了"}`)
	}))
	defer up.Close()
	cfg := VoiceConfig{Provider: "transcribe", BaseURL: up.URL, Model: "gpt-transcribe", Language: "zh"}
	must(t, s.settings.update(func(v *Settings) { v.Voice = &cfg }))

	if code, out := voiceTranscribe(t, s, testWAV(), ""); code != http.StatusOK || out["text"] != "好了" || len(langs) != 2 || langs[0] != "zh" || langs[1] != "" {
		t.Fatalf("没有去掉 language 重试: %d %+v %q", code, out, langs)
	}
	// 没设语言的：报错就是报错，不重试
	cfg.Language, langs = "", nil
	must(t, s.settings.update(func(v *Settings) { v.Voice = &cfg }))
	if code, _ := voiceTranscribe(t, s, testWAV(), ""); code != http.StatusOK || len(langs) != 1 {
		t.Fatalf("不该多发: %d %q", code, langs)
	}
}

// 设置页「试一下」：用表单里还没保存的值，不动存着的
func TestVoiceTranscribeWithDraftConfig(t *testing.T) {
	s := newTestTranslateServer(t)
	var auth string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		io.WriteString(w, `{"text":"ok"}`)
	}))
	defer up.Close()

	// 存着的是浏览器自带的识别：直接传录音上来是用错了
	if code, _ := voiceTranscribe(t, s, testWAV(), ""); code != http.StatusBadRequest {
		t.Fatalf("浏览器引擎不该走服务器: %d", code)
	}
	draft, _ := json.Marshal(map[string]any{"provider": "transcribe", "baseUrl": up.URL, "model": "m", "apiKey": "sk-draft"})
	if code, out := voiceTranscribe(t, s, testWAV(), string(draft)); code != http.StatusOK || out["text"] != "ok" || auth != "Bearer sk-draft" {
		t.Fatalf("没用上表单里的值: %d %+v auth=%q", code, out, auth)
	}
	if c := s.voiceConfig(); c.Provider != "browser" || c.APIKey != "" {
		t.Fatalf("试一下不该存: %+v", c)
	}
	if code, _ := voiceTranscribe(t, s, testWAV(), `{"provider":"transcribe"}`); code != http.StatusBadRequest {
		t.Fatalf("表单没填全也发了: %d", code)
	}
}

func TestSniffAudioAndEndpoint(t *testing.T) {
	pad := func(head string) []byte { return append([]byte(head), make([]byte, 64)...) }
	for _, c := range []struct {
		data []byte
		ext  string
	}{
		{testWAV(), "wav"},
		{pad("\x1a\x45\xdf\xa3"), "webm"},
		{pad("\x00\x00\x00\x1cftypisom"), "mp4"},
		{pad("OggS"), "ogg"},
		{pad("ID3\x04"), "mp3"},
		{pad("\xff\xfb\x90"), "mp3"},
		{pad("RIFF\x00\x00\x00\x00AVI "), ""},
		{pad("<html>"), ""},
		{[]byte("RIFF"), ""},
	} {
		if f, ok := sniffAudio(c.data); f.ext != c.ext || ok != (c.ext != "") {
			t.Errorf("sniffAudio(%q…) = %+v %v，应该是 %q", c.data[:4], f, ok, c.ext)
		}
	}
	for _, c := range [][3]string{
		{"https://api.openai.com/v1", "/audio/transcriptions", "https://api.openai.com/v1/audio/transcriptions"},
		{"https://api.openai.com/v1/", "/chat/completions", "https://api.openai.com/v1/chat/completions"},
		{" https://x.test/v1/chat/completions ", "/audio/transcriptions", "https://x.test/v1/audio/transcriptions"},
		{"https://x.test/v1/audio/transcriptions/", "/audio/transcriptions", "https://x.test/v1/audio/transcriptions"},
	} {
		if got := voiceEndpoint(c[0], c[1]); got != c[2] {
			t.Errorf("voiceEndpoint(%q, %q) = %q，应该是 %q", c[0], c[1], got, c[2])
		}
	}
}
