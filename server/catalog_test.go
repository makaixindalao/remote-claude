package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWithDefaultEfforts(t *testing.T) {
	raw := json.RawMessage(`{"commands":[{"name":"x"}],"models":[{"value":"default"},{"value":"sonnet"},{"value":"haiku"},{"value":"broken"}]}`)
	got := withDefaultEfforts(raw, func(m string) (string, bool) {
		switch m {
		case "default":
			return "medium", true
		case "sonnet":
			return "high", true
		case "haiku":
			return "", true // 不支持 effort
		}
		return "", false
	})
	var cat struct {
		Commands []map[string]string `json:"commands"`
		Models   []map[string]any    `json:"models"`
	}
	if err := json.Unmarshal(got, &cat); err != nil {
		t.Fatal(err)
	}
	if len(cat.Commands) != 1 {
		t.Fatalf("别的字段不该动: %s", got)
	}
	want := map[string]any{"default": "medium", "sonnet": "high", "haiku": ""}
	for _, m := range cat.Models {
		e, ok := m["defaultEffort"]
		if w, has := want[m["value"].(string)]; has != ok || e != w {
			t.Errorf("%v: defaultEffort=%v(%v) want %v", m["value"], e, ok, w)
		}
	}

	// 第一个就问不出来（老版本 CLI）：原样返回，后面的也不问
	asked := 0
	got = withDefaultEfforts(raw, func(string) (string, bool) { asked++; return "", false })
	if asked != 1 || string(got) != string(raw) {
		t.Fatalf("asked=%d got=%s", asked, got)
	}
}

func TestParseApplied(t *testing.T) {
	m, e, ok := parseApplied(json.RawMessage(`{"effective":{},"applied":{"model":"claude-opus-5-5[1m]","effort":"medium"}}`))
	if !ok || m != "claude-opus-5-5[1m]" || e != "medium" {
		t.Fatalf("%q %q %v", m, e, ok)
	}
	if _, e, ok = parseApplied(json.RawMessage(`{"applied":{"model":"claude-haiku-4-5","effort":null}}`)); !ok || e != "" {
		t.Fatalf("null effort: %q %v", e, ok)
	}
	if _, _, ok = parseApplied(json.RawMessage(`{"effective":{}}`)); ok {
		t.Fatal("没有 applied 应该 ok=false")
	}
}

func TestChatChoiceValidate(t *testing.T) {
	ok := []struct {
		agent    string
		c        ChatChoice
		defaults bool
	}{
		{agentClaude, ChatChoice{}, true},
		{agentClaude, ChatChoice{Model: "opus[1m]", Effort: "xhigh", Mode: "acceptEdits"}, false},
		{agentClaude, ChatChoice{Effort: "ultracode"}, false}, // TUI 认的档位不止目录里那几个
		{agentClaude, ChatChoice{Effort: effortByModel}, true},
	}
	for _, c := range ok {
		if err := c.c.validate(c.agent, c.defaults); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	bad := []struct {
		agent    string
		c        ChatChoice
		defaults bool
	}{
		{agentClaude, ChatChoice{Effort: effortByModel}, false}, // 只有默认值里能写「跟着模型」
		{agentClaude, ChatChoice{Effort: "Ultra Code"}, true},
		{agentClaude, ChatChoice{Mode: "full-access"}, true},
		{agentClaude, ChatChoice{Model: "a b"}, true},
	}
	for _, c := range bad {
		if err := c.c.validate(c.agent, c.defaults); err == nil {
			t.Errorf("%+v 应该不合法", c)
		}
	}
}

func TestWithUserModel(t *testing.T) {
	dir := t.TempDir()
	s := &Server{cfg: &Config{ClaudeDir: dir}}
	raw := json.RawMessage(`{"models":[{"value":"default","displayName":"Default (recommended)","resolvedModel":"claude-opus-5-5","supportedEffortLevels":["low","medium"]},{"value":"opus","displayName":"Opus 5.5","resolvedModel":"claude-opus-5-5","supportedEffortLevels":["low","medium"],"defaultEffort":"medium"},{"value":"haiku","resolvedModel":"claude-haiku-4-5"}]}`)
	if got := s.withUserModel(raw); string(got) != string(raw) {
		t.Fatal("没有 settings.json 就原样")
	}
	os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"model":"opus[1m]"}`), 0o644)
	var cat struct {
		Models []struct {
			Value, DisplayName, ResolvedModel, DefaultEffort string
			SupportedEffortLevels                            []string
		} `json:"models"`
	}
	if err := json.Unmarshal(s.withUserModel(raw), &cat); err != nil {
		t.Fatal(err)
	}
	if len(cat.Models) != 4 || cat.Models[2].Value != "claude-opus-5-5[1m]" || cat.Models[2].DisplayName != "Opus 5.5 (1M)" ||
		cat.Models[2].DefaultEffort != "medium" || len(cat.Models[2].SupportedEffortLevels) != 2 {
		t.Fatalf("补上 1M 那项，紧跟在 opus 后面、档位照抄: %+v", cat.Models)
	}
	if cat.Models[0].ResolvedModel != "claude-opus-5-5[1m]" {
		t.Fatalf("default 指向 1M: %+v", cat.Models[0])
	}
	if v := catalogValue(s.withUserModel(raw), "claude-opus-5-5[1m]"); v != "claude-opus-5-5[1m]" {
		t.Fatalf("对话里的 1M 模型选中补上的那项: %q", v)
	}
	os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"model":"sonnet"}`), 0o644)
	if got := s.withUserModel(raw); string(got) != string(raw) {
		t.Fatal("默认不是 1M 就不补")
	}
}

// 正在起进程问目录（一问好几秒）的时候，缓存里有的照样给：以前抢不到锁就当没有，
// 几个对话页一起跟着时模型名在别名和全名之间来回跳，状态每一拍重推一遍
func TestCachedCatalogWhileFetching(t *testing.T) {
	s := &Server{cfg: &Config{ClaudeDir: t.TempDir()}, catalogs: catalogCache{items: map[string]catalogItem{}}}
	raw := json.RawMessage(`{"models":[{"value":"default","resolvedModel":"claude-opus-5-5"}]}`)
	s.catalogs.items["/p"] = catalogItem{at: time.Now(), raw: raw}
	s.catalogs.fetch.Lock() // 另一个目录正在问
	defer s.catalogs.fetch.Unlock()
	if got := s.cachedCatalog("/p"); string(got) != string(raw) {
		t.Fatalf("问着别的目录时读不到缓存: %s", got)
	}
	if got, err := s.catalog("/p"); err != nil || string(got) != string(raw) {
		t.Fatalf("缓存里有的不用等着问: %s %v", got, err)
	}
	s.catalogs.items["/old"] = catalogItem{at: time.Now().Add(-catalogTTL), raw: raw}
	if got := s.cachedCatalog("/old"); got != nil {
		t.Fatal("过期的不给")
	}
}
