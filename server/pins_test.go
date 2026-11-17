package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// 置顶名单：整份存、整份取，顺序就是页面摆出来的顺序；重启后还在
func TestPinnedChats(t *testing.T) {
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	cfg := &Config{Root: t.TempDir(), ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), Password: "x"}
	s := newServer(cfg)

	save := func(pins []PinnedChat) int {
		body, _ := json.Marshal(map[string]any{"pins": pins})
		w := httptest.NewRecorder()
		s.handlePinsSave(w, httptest.NewRequest("POST", "/api/pins", strings.NewReader(string(body))))
		return w.Code
	}
	list := func(s *Server) string {
		w := httptest.NewRecorder()
		s.handlePins(w, httptest.NewRequest("GET", "/api/pins", nil))
		var got []PinnedChat
		must(t, json.Unmarshal(w.Body.Bytes(), &got))
		var out []string
		for _, p := range got {
			out = append(out, p.Host+"/"+p.Name)
		}
		return strings.Join(out, ",")
	}

	// 没置顶过回 []，不回 null（页面拿它当数组用）
	if got := strings.TrimSpace(list(s)); got != "" {
		t.Errorf("一开始: %q", got)
	}

	if code := save([]PinnedChat{{Name: "cc-foo"}, {Host: "macs", Name: "cc-bar"}}); code != 200 {
		t.Fatalf("置顶: %d", code)
	}
	if got := list(s); got != "/cc-foo,macs/cc-bar" {
		t.Fatalf("名单: %q", got)
	}
	// 存在机器上：重启后还在
	if got := list(newServer(cfg)); got != "/cc-foo,macs/cc-bar" {
		t.Errorf("重启后: %q", got)
	}
	// 调顺序、取消置顶都是整份换掉
	if code := save([]PinnedChat{{Host: "macs", Name: "cc-bar"}}); code != 200 || list(s) != "macs/cc-bar" {
		t.Errorf("取消置顶: %d %q", code, list(s))
	}
	// 同一个对话记两遍只留一条
	if code := save([]PinnedChat{{Name: "cc-foo"}, {Name: "cc-foo"}}); code != 200 || list(s) != "/cc-foo" {
		t.Errorf("去重: %d %q", code, list(s))
	}

	bad := []struct {
		what string
		pins []PinnedChat
	}{
		{"空会话名", []PinnedChat{{Name: ""}}},
		{"会话名里有冒号", []PinnedChat{{Name: "cc:foo"}}},
		{"机器名不对", []PinnedChat{{Host: "../x", Name: "cc-foo"}}},
		{"太多", make([]PinnedChat, maxPinnedChats+1)},
	}
	for _, c := range bad {
		if code := save(c.pins); code != 400 {
			t.Errorf("%s: %d", c.what, code)
		}
	}
	// 没通过校验的一条都不存
	if got := list(s); got != "/cc-foo" {
		t.Errorf("校验失败后名单变了: %q", got)
	}
	// {} 这种（没带 pins）不当成「清空」
	w := httptest.NewRecorder()
	s.handlePinsSave(w, httptest.NewRequest("POST", "/api/pins", strings.NewReader(`{}`)))
	if w.Code != 400 || list(s) != "/cc-foo" {
		t.Errorf("没带 pins: %d %q", w.Code, list(s))
	}
}
