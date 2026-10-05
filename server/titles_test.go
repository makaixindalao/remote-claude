package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// 窗格标题里 claude 起的名称：前面是它的状态符号；没有符号的（tmux 默认的主机名）、还没起名的不算
func TestClaudeName(t *testing.T) {
	for title, want := range map[string]string{
		"✳ Permission prompt 适配":        "Permission prompt 适配",
		"◐ Claude 260版本归一进度":            "Claude 260版本归一进度",
		"◑ 260 版本升级到 280":               "260 版本升级到 280",
		"⠂ 【紧急】修登录":                     "【紧急】修登录",
		"✳ Claude Code":                 "",
		"✳  ":                           "",
		"dev":                           "",
		"":                              "",
		"root@dev: /workspace":          "",
		"✳ " + strings.Repeat("长", 100): strings.Repeat("长", titleMax) + "…",
	} {
		if got := claudeName(title); got != want {
			t.Errorf("claudeName(%q) = %q, want %q", title, got, want)
		}
	}
}

// 手动改的名称：落盘，清空就没了；接口上太长的、会话 ID 不像样的不收
func TestSessionTitle(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", dir)
	s := &Server{titles: newTitleStore(dir), status: newStatusStore(dir)}
	post := func(body string) int {
		rec := httptest.NewRecorder()
		s.handleSessionTitle(rec, httptest.NewRequest("POST", "/api/session/title", strings.NewReader(body)))
		return rec.Code
	}
	const sid = "11111111-2222-4333-8444-555555555555"
	if code := post(`{"id":"` + sid + `","title":"  登录  改造 \n"}`); code != 200 || s.titles.get(sid) != "登录 改造" {
		t.Fatalf("改名: %d %q", code, s.titles.get(sid))
	}
	if got := newTitleStore(dir).get(sid); got != "登录 改造" {
		t.Fatalf("重启以后 = %q", got)
	}
	// 显示：手动的 > claude 起的 > 第一句话
	a := agentState{Agent: agentClaude, SessionID: sid, Title: "第一句话", Name: "claude 起的"}
	if got := s.title(a); got != "登录 改造" {
		t.Fatalf("手动的优先: %q", got)
	}
	if code := post(`{"id":"../x","title":"a"}`); code != 400 {
		t.Fatalf("不像样的会话 ID: %d", code)
	}
	if code := post(`{"id":"` + sid + `","title":"` + strings.Repeat("长", titleMax+1) + `"}`); code != 400 || s.titles.get(sid) != "登录 改造" {
		t.Fatalf("太长: %d %q", code, s.titles.get(sid))
	}
	if code := post(`{"id":"` + sid + `","title":" "}`); code != 200 || s.titles.get(sid) != "" || newTitleStore(dir).get(sid) != "" {
		t.Fatalf("清空: %d %q", code, s.titles.get(sid))
	}
	if got := s.title(a); got != "claude 起的" {
		t.Fatalf("清空以后回到 claude 起的: %q", got)
	}
	a.Name = ""
	if got := s.title(a); got != "第一句话" {
		t.Fatalf("claude 还没起名: %q", got)
	}
	// 没有名称表的 Server（别的测试里手搭的）不能崩
	if got := (&Server{}).title(agentState{Title: "x"}); got != "x" {
		t.Fatalf("没有名称表: %q", got)
	}
}
