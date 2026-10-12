package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestQuickCommands(t *testing.T) {
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	cfg := &Config{Root: t.TempDir(), ClaudeDir: t.TempDir(), CodexDir: t.TempDir(), GrokDir: t.TempDir(), Password: "x"}
	s := newServer(cfg)

	type reply struct {
		Commands []QuickCommand `json:"commands"`
		Defaults []QuickCommand `json:"defaults"`
		Error    string         `json:"error"`
	}
	read := func(w *httptest.ResponseRecorder) reply {
		var out reply
		must(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}
	get := func(s *Server) reply {
		w := httptest.NewRecorder()
		s.handleQuickCommands(w, httptest.NewRequest("GET", "/api/quick-commands", nil))
		return read(w)
	}
	post := func(body string) (int, reply) {
		w := httptest.NewRecorder()
		s.handleQuickCommandsSave(w, httptest.NewRequest("POST", "/api/quick-commands", strings.NewReader(body)))
		return w.Code, read(w)
	}
	show := func(cmds []QuickCommand) string {
		var out []string
		for _, c := range cmds {
			out = append(out, c.Label+"="+c.Command)
		}
		return strings.Join(out, ",")
	}

	// 没设过：默认的两条
	if got := show(get(s).Commands); got != "clear=/clear,commit=/git-commit" {
		t.Fatalf("默认: %q", got)
	}

	// 整份换掉：两头的空白掐掉，缩写可以空着
	code, out := post(`{"commands":[{"label":" 压缩 ","command":" /compact "},{"label":"","command":"继续"}]}`)
	if code != 200 || show(out.Commands) != "压缩=/compact,=继续" {
		t.Fatalf("保存: %d %q", code, show(out.Commands))
	}
	if show(out.Defaults) != "clear=/clear,commit=/git-commit" {
		t.Errorf("默认的那份跟着变了: %q", show(out.Defaults))
	}
	// 存在机器上：重启后还在
	if got := show(get(newServer(cfg)).Commands); got != "压缩=/compact,=继续" {
		t.Errorf("重启后: %q", got)
	}

	// 不合法的不存，原来的不动
	for name, body := range map[string]string{
		"没填命令":    `{"commands":[{"label":"x","command":"  "}]}`,
		"缩写太长":    `{"commands":[{"label":"` + strings.Repeat("长", maxQuickLabel+1) + `","command":"/x"}]}`,
		"命令太长":    `{"commands":[{"label":"x","command":"` + strings.Repeat("a", maxQuickCommand+1) + `"}]}`,
		"带换行":     `{"commands":[{"label":"x","command":"a\nb"}]}`,
		"太多条":     `{"commands":[` + strings.TrimSuffix(strings.Repeat(`{"label":"x","command":"/x"},`, maxQuickCommands+1), ",") + `]}`,
		"什么都没带":   `{}`,
		"不是 JSON": `nope`,
	} {
		if code, out := post(body); code != 400 || out.Error == "" {
			t.Errorf("%s: %d %q", name, code, out.Error)
		}
	}
	if got := show(get(s).Commands); got != "压缩=/compact,=继续" {
		t.Errorf("不合法的请求改了设置: %q", got)
	}

	// 删光了是空数组（那一排不显示），不是回到默认
	code, out = post(`{"commands":[]}`)
	if code != 200 || out.Commands == nil || len(out.Commands) != 0 {
		t.Fatalf("删光: %d %#v", code, out.Commands)
	}
	if got := get(newServer(cfg)).Commands; got == nil || len(got) != 0 {
		t.Errorf("删光了重启后: %#v", got)
	}

	// 恢复默认
	if code, out = post(`{"reset":true}`); code != 200 || show(out.Commands) != "clear=/clear,commit=/git-commit" {
		t.Errorf("恢复默认: %d %q", code, show(out.Commands))
	}
	if s.settings.get().QuickCommands != nil {
		t.Error("恢复默认应该是回到没设过")
	}
}
