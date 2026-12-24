package main

import (
	"fmt"
	"strings"
	"testing"
)

func sprint(v any) string { return fmt.Sprint(v) }

func TestWinPath(t *testing.T) {
	for in, want := range map[string]string{
		`c:/workspace/x/`: `C:\workspace\x`, `\\?\C:\a`: `C:\a`, `/C:/a b`: `C:\a b`, `C:\`: `C:\`, `\\srv\share\x`: `\\srv\share\x`,
	} {
		if got := winPath(in); got != want {
			t.Errorf("%s → %s，要 %s", in, got, want)
		}
	}
}

func TestCliName(t *testing.T) {
	for in, want := range map[string]string{"claude.exe": "claude", "Codex.EXE": "codex", "claude": "claude", "npm.cmd": "npm", "-zsh": "-zsh"} {
		if got := cliName(in); got != want {
			t.Errorf("%s → %s", in, got)
		}
	}
}

func TestShWords(t *testing.T) {
	want := []string{"env", "-u", "TMUX", "K=a'b c", "cl", "", `C:\x y`}
	got, err := shWords("env -u TMUX K=" + shq("a'b c") + " cl '' " + shq(`C:\x y`))
	if err != nil || strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("%q %v", got, err)
	}
	for _, bad := range []string{"a; b", "a $(b)", "'a", "a | b", `a "b"`} {
		if _, err := shWords(bad); err == nil {
			t.Errorf("该拒掉: %s", bad)
		}
	}
}

func TestPSScript(t *testing.T) {
	got, err := psScript(`C:\w\it's`, "env -u TMUX IS_SANDBOX=1 'claude' --model 'x[1m]'", func(s string) string { return `C:\bin\` + s + ".exe" })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\ufeff", `Set-Location -LiteralPath 'C:\w\it''s'`, `Remove-Item -LiteralPath 'Env:TMUX'`,
		`Set-Item -LiteralPath 'Env:IS_SANDBOX' -Value '1'`, `& 'C:\bin\claude.exe' '--model' 'x[1m]'`} {
		if !strings.Contains(got, want) {
			t.Errorf("没有 %q:\n%s", want, got)
		}
	}
	if _, err := psScript(`C:\w`, `claude --settings '{"a":1}'`, func(s string) string { return s }); err == nil {
		t.Error("带双引号的参数该拒掉")
	}
}

func TestDraftIs(t *testing.T) {
	for _, c := range []struct {
		draft, text string
		want        bool
	}{
		{"只回复 OK 两个字母", "只回复 OK 两个字母", true},
		{"第一行 第二行", "第一行\n第二行", true},
		{"[Pasted Content 2048 chars]", "很长", true},
		{"", "只回复 OK", false},
		{"Ask Codex to do anything", "只回复 OK", false},
	} {
		if got := draftIs(c.draft, c.text); got != c.want {
			t.Errorf("%q / %q → %v", c.draft, c.text, got)
		}
	}
}
