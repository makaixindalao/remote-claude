package main

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// dshTuiRig：一份会话目录、一份 ~/.dsh-tui，外加一对和真的一样的进程：
// 命令行上的 dsh-tui（tui），和它起的、登记会话的那个子进程（host）
type dshTuiRig struct {
	t                *testing.T
	root, dsh, state string
	tui, host        int
}

func newDshTuiRig(t *testing.T, args ...string) *dshTuiRig {
	t.Helper()
	if onWindows {
		t.Skip("用 bash 摆出来的进程")
	}
	dir := t.TempDir()
	g := &dshTuiRig{t: t, root: filepath.Join(dir, "demo"), dsh: filepath.Join(dir, ".dsh"), state: filepath.Join(dir, ".dsh-tui")}
	must(t, os.MkdirAll(g.root, 0o755))
	must(t, os.MkdirAll(g.state, 0o755))
	cmd := exec.Command("/bin/bash", append([]string{"-c", `exec -a dsh-tui /bin/bash -c '/bin/sleep 30 & echo $!; wait' "$@"`, "_"}, args...)...)
	out, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	line, err := bufio.NewReader(out).ReadString('\n')
	must(t, err)
	g.tui = cmd.Process.Pid
	g.host, err = strconv.Atoi(strings.TrimSpace(line))
	must(t, err)
	t.Cleanup(func() {
		if p, err := os.FindProcess(g.host); err == nil {
			_ = p.Kill()
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	for range 60 { // 等进程表里看得到子进程（快照有缓存）
		if procParent(g.host) == g.tui {
			return g
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("子进程 %d 的父进程是 %d，要 %d", g.host, procParent(g.host), g.tui)
	return nil
}

func (g *dshTuiRig) config() *Config {
	return &Config{Root: g.root, DshDir: g.dsh, DshTuiDir: g.state, TmuxBin: noTmux(g.t), Password: "x"}
}

func (g *dshTuiRig) session(sid, title, model string, at time.Time) {
	g.t.Helper()
	dir := filepath.Join(g.dsh, "sessions", "--demo--", sid)
	must(g.t, os.MkdirAll(dir, 0o755))
	p := filepath.Join(dir, "session.v4.jsonl")
	must(g.t, os.WriteFile(p, []byte(strings.Join([]string{
		`{"type":"session","version":4,"id":"` + sid + `","createdAt":1700000000000,"cwd":` + dshJSONStr(g.root) + `}`,
		`{"type":"model/selection","seq":1,"data":{"provider":"cch","model":"` + model + `","reasoningEffort":"max"}}`,
		`{"type":"user/message","seq":2,"data":{"id":"u1","role":"user","source":{"kind":"user"},"content":[{"type":"text","text":"hi"}]}}`,
		`{"type":"session/title","seq":3,"data":{"title":"` + title + `"}}`,
	}, "\n")+"\n"), 0o600))
	must(g.t, os.Chtimes(p, at, at))
}

type dshOwner struct {
	Pid        int      `json:"pid"`
	SessionIDs []string `json:"sessionIds"`
}

func (g *dshTuiRig) mounts(owners ...dshOwner) {
	g.t.Helper()
	data, _ := json.Marshal(map[string]any{"version": 1, "owners": owners})
	must(g.t, os.WriteFile(filepath.Join(g.state, "session-mounts.json"), data, 0o600))
}

func (g *dshTuiRig) used(m map[string]int64) {
	g.t.Helper()
	data, _ := json.Marshal(m)
	must(g.t, os.WriteFile(filepath.Join(g.state, "last-used.json"), data, 0o600))
}

func TestDshTuiSession(t *testing.T) {
	g := newDshTuiRig(t, "--resume", "from-args")
	s := &Server{cfg: g.config()}
	probe := func(prev agentState) string {
		return s.probeDshTui(g.tui, &TmuxSession{Name: "x", Path: g.root}, prev).SessionID
	}
	bound := agentState{Agent: agentDsh, Pid: g.tui, SessionID: "a"}

	// 没有登记（老版本、刚起）：看命令行；已经认过的还是认它
	if got := probe(agentState{}); got != "from-args" {
		t.Errorf("没登记时: %q", got)
	}
	if got := probe(bound); got != "a" {
		t.Errorf("没读到登记，同一个进程该沿用上一遍的: %q", got)
	}
	if got := probe(agentState{Agent: agentClaude, Pid: g.tui, SessionID: "claude-sid"}); got != "from-args" {
		t.Errorf("别的 CLI 的会话 ID 不能沿用: %q", got)
	}

	// 别的 dsh-tui 的、已经退了的：不算
	g.mounts(dshOwner{Pid: os.Getpid(), SessionIDs: []string{"other"}}, dshOwner{Pid: 1 << 30, SessionIDs: []string{"dead"}})
	if got := probe(agentState{}); got != "from-args" {
		t.Errorf("拿了别的进程的会话: %q", got)
	}

	// 登记的是子进程。里面换过会话，比命令行上的、上一遍认的都准
	g.mounts(dshOwner{Pid: 1 << 30, SessionIDs: []string{"dead"}}, dshOwner{Pid: g.host, SessionIDs: []string{"claude:zz", "b"}})
	if got := probe(bound); got != "b" {
		t.Errorf("登记的会话: %q", got)
	}

	// 挂着好几个：最近用过的是正显示的；都没用过的记录就沿用上一遍的
	g.mounts(dshOwner{Pid: g.host, SessionIDs: []string{"b", "a", "c"}})
	if got := probe(bound); got != "a" {
		t.Errorf("没有使用记录: %q", got)
	}
	g.used(map[string]int64{"a": 100, "b": 200, "c": 300, "elsewhere": 900})
	if got := probe(bound); got != "c" {
		t.Errorf("最近用过的: %q", got)
	}
}

// Orca 里直接敲 dsh-tui 开的：认得出会话，标题、模型、内容都有；在里面换到一个更旧的会话也跟得上
func TestOrcaDshTuiTranscript(t *testing.T) {
	f := newFakeOrca(t)
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	g := newDshTuiRig(t)
	const cur, old = "bbe54e4b-2a2c-4def-a0cd-a3d6bd3a70d5", "5d9c41bf-aa9d-4ea9-abea-2b5d92e1b442"
	now := time.Now()
	g.session(cur, "修复适配器", "model-new", now.Add(-time.Minute))
	g.session(old, "更早的会话", "model-old", now.Add(-time.Hour))
	g.mounts(dshOwner{Pid: g.host, SessionIDs: []string{cur}})
	f.terms = []*fakeOrcaTerm{{handle: "term_d", ptyID: "r::" + g.root + "@@c6ec46b1", path: g.root, pid: g.tui}}

	s := newServer(g.config())
	check := func(sid, title, model string) {
		t.Helper()
		for _, ts := range s.tmuxSessions() {
			if ts.Name != "orca-c6ec46b1" {
				continue
			}
			a, _ := s.status.get(ts.Name)
			if ts.Agent != agentDsh || ts.SessionID != sid || a.Title != title || !strings.Contains(a.Model, model) {
				t.Fatalf("要 %s / %s / %s，得到 %+v %+v", sid, title, model, ts, a)
			}
			if p := s.transcriptPath(a); filepath.Base(filepath.Dir(p)) != sid {
				t.Fatalf("会话记录: %q", p)
			}
			return
		}
		t.Fatal("没列出 Orca 里的 dsh-tui")
	}
	check(cur, "修复适配器", "model-new")
	g.mounts(dshOwner{Pid: g.host, SessionIDs: []string{cur, old}})
	g.used(map[string]int64{cur: 100, old: 200})
	check(old, "更早的会话", "model-old")
}
