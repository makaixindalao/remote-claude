package main

import (
	"strings"
	"testing"
)

// 会话有名称时（/rename、Desktop 里起的），claude 2.1.325 把它嵌进输入框上沿靠右。
// 下面的样子是从真 claude（43 列宽的窗格）上抓的：上沿带名称，下沿还是纯横线
func TestTitledPromptBorder(t *testing.T) {
	top := "\x1b[38;2;129;162;190m───────────────────── Claude CLI 最新版本 ─"
	bottom := "\x1b[38;2;129;162;190m" + strings.Repeat("─", 43)
	footer := "  [Opus 5.5] │ demo-apis git:(main*)...\n  Ctx ██░░░░  40% │ 7d ███░░░  43%\n  ⏵⏵ bypass permissions on · 1 shell\n"
	styled := func(prompt ...string) string {
		return "⏺ 跑完了\n" + top + "\n" + strings.Join(prompt, "\n") + "\n" + bottom + "\n" + footer
	}
	plain := func(s string) string { return ansiRe.ReplaceAllString(s, "") }

	empty := styled("\x1b[38;2;169;171;174m❯ \x1b[39m")
	if !inputReady(plain(empty)) {
		t.Fatal("带名称的上沿：输入框没认出来")
	}
	if got := paneMode(paneFooter(plain(empty))); got != "bypassPermissions" {
		t.Fatalf("paneFooter 读到的权限模式 = %q", got)
	}
	if got := promptText(styled("\x1b[39m❯ 打了一半的字")); got != "打了一半的字" {
		t.Fatalf("promptText = %q", got)
	}
	if got := promptSuggestion(styled("\x1b[39m❯ \x1b[2m跑一遍全量测试\x1b[0m")); got != "跑一遍全量测试" {
		t.Fatalf("promptSuggestion = %q", got)
	}

	for _, line := range []string{
		strings.Repeat("─", 40),
		"──────── 325 版本适配 ─",
		"── a ─",
		"──────────── 名字 里 有 空格 ───",
	} {
		if !promptTop(line) {
			t.Errorf("应该算输入框上沿: %q", line)
		}
	}
	for _, line := range []string{
		"─ 太短 ─",            // 前面只有一个横线
		"──────── 名称",       // 后面没有横线收尾
		"──────── ─",        // 中间没有字
		"文字 ──────────",     // 不是横线打头
		"────────名称紧贴着横线 ─", // 名称前没有空格
	} {
		if promptTop(line) {
			t.Errorf("不该算输入框上沿: %q", line)
		}
	}

	// 弹着对话框时没有 ❯ 打头的输入行，带名称的横线也不能让它变成「输入框在」
	if inputReady("──────── 名称 ─\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n") {
		t.Fatal("对话框被当成了输入框")
	}
}
