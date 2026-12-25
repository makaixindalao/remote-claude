package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	agyLogA = "aaaaaaaa-1111-2222-3333-444444444444"
	agyLogB = "bbbbbbbb-1111-2222-3333-444444444444"
	agyLogC = "cccccccc-1111-2222-3333-444444444444"
)

// 自己的日志里最后切到哪个会话；不是一个进程写的（对不上进程号、时间倒着走）不认
func TestReadAgyLog(t *testing.T) {
	line := func(at, src, text string) string { return fmt.Sprintf("I%s %7d %s] %s\n", at, 98, src, text) }
	pid := func(at string, n int) string {
		return line(at, "server.go:4119", fmt.Sprintf("Starting language server process with pid %d", n))
	}
	conv := func(at, id string) string {
		return line(at, "conversation_manager.go:2297", "Streaming conversation "+id)
	}
	cases := []struct {
		name, log, id string
		ours          bool
	}{
		{"还没说过话", pid("1225 17:33:47.210800", 42), "", true},
		{"切过一次", pid("1225 17:33:47.210800", 42) + conv("1225 17:33:50.226041", agyLogA) +
			line("1225 17:33:59.396797", "conversation_manager.go:2148", "Stopping conversation stream") + conv("1225 17:33:59.397358", agyLogB), agyLogB, true},
		{"别的进程的", pid("1225 17:33:47.210800", 7) + conv("1225 17:33:50.226041", agyLogA), "", false},
		{"没写进程号", conv("1225 17:33:50.226041", agyLogA), "", false},
		{"同一秒起来的两个写在一份里", pid("1225 17:33:47.210800", 42) + conv("1225 17:33:50.226041", agyLogA) +
			line("1225 17:40:00.000000", "a.go:1", "x") + "被盖掉一半的一行\n" + conv("1225 17:34:10.000000", agyLogB), "", false},
		{"几个线程差零点几秒", pid("1225 17:33:47.210800", 42) + line("1225 17:33:50.300000", "a.go:1", "x") + conv("1225 17:33:50.226041", agyLogA), agyLogA, true},
		{"跨年", pid("1231 23:59:58.000000", 42) + conv("1231 23:59:59.000000", agyLogA) + conv("0101 00:00:05.000000", agyLogB), agyLogB, true},
		{"你发的话里写着的不算", pid("1225 17:33:47.210800", 42) + conv("1225 17:33:50.226041", agyLogA) +
			line("1225 17:34:00.000000", "input_loop.go:225", `HandleUserInput called with text: "Streaming conversation `+agyLogB+`"`), agyLogA, true},
		{"最后半行还没写完", pid("1225 17:33:47.210800", 42) + conv("1225 17:33:50.226041", agyLogA) +
			strings.TrimSuffix(conv("1225 17:34:00.000000", agyLogB), "\n"), agyLogA, true},
	}
	for _, c := range cases {
		path := filepath.Join(t.TempDir(), "cli-20261225_173347.log")
		must(t, os.WriteFile(path, []byte(c.log), 0o600))
		if id, ours := readAgyLog(path, 42); id != c.id || ours != c.ours {
			t.Errorf("%s: %q %v，要 %q %v", c.name, id, ours, c.id, c.ours)
		}
	}
	if _, ours := readAgyLog(filepath.Join(t.TempDir(), "没有.log"), 42); ours {
		t.Error("没有这个文件")
	}
}

// agyHeldRig：这个测试进程自己当 agy，开着哪些文件由测试说了算
type agyHeldRig struct {
	*testing.T
	s   *Server
	dir string
	sum *sql.DB
}

func newAgyHeldRig(t *testing.T) *agyHeldRig {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上看的是字节锁，见 proc_windows_test.go")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir()) // lsof 给的是真实路径
	must(t, err)
	r := &agyHeldRig{T: t, dir: dir, sum: summariesDB(t, dir)}
	r.s = &Server{cfg: &Config{AgyDir: dir, Root: dir}}
	for _, d := range []string{"presence", "conversations", "log"} {
		must(t, os.MkdirAll(filepath.Join(dir, d), 0o755))
	}
	t.Cleanup(func() { r.forget() })
	return r
}

func (r *agyHeldRig) forget() {
	agyHolds.mu.Lock()
	delete(agyHolds.m, os.Getpid())
	agyHolds.mu.Unlock()
}

func (r *agyHeldRig) open(name, text string) *os.File {
	f, err := os.Create(filepath.Join(r.dir, name))
	must(r.T, err)
	r.Cleanup(func() { f.Close() })
	_, err = f.WriteString(text)
	must(r.T, err)
	return f
}

// expire：过了 agyHeldTTL（日志读到哪儿了还记着）
func (r *agyHeldRig) expire() {
	agyHolds.mu.Lock()
	e := agyHolds.m[os.Getpid()]
	e.at = e.at.Add(-agyHeldTTL)
	agyHolds.m[os.Getpid()] = e
	agyHolds.mu.Unlock()
}

func (r *agyHeldRig) want(when, id string) {
	r.Helper()
	r.expire()
	if got := r.s.agyConvOf(os.Getpid()); got != id {
		r.Errorf("%s: %q，要 %q", when, got, id)
	}
}

// 打开会话时别的 agy 正开着它：锁拿不着，那个退了也不补拿，闲着的时候什么都没开着。网页上不能变成空会话
func TestAgyConvWithoutLock(t *testing.T) {
	r := newAgyHeldRig(t)
	r.want("什么都没有", "")
	r.open("log/cli-20261225_192417.log", "I1225 19:24:17.000000      98 server.go:4119] Starting language server process with pid 1\n"+
		"I1225 19:24:18.000000      98 conversation_manager.go:2297] Streaming conversation "+agyLogC+"\n") // 盯着目录时开着的别人的日志
	r.want("只有别人的日志", "")
	log := r.open("log/cli-20261225_173347.log", fmt.Sprintf("I1225 17:33:47.210800      98 server.go:4119] Starting language server process with pid %d\n", os.Getpid()))
	r.want("还没说过话", "")
	fmt.Fprintf(log, "I1225 17:33:50.226041     654 conversation_manager.go:2297] Streaming conversation %s\n", agyLogA)
	r.want("没拿着锁，看日志", agyLogA)
	db := r.open("conversations/"+agyLogC+".db", "")
	fmt.Fprintf(log, "I1225 17:33:59.397358    1566 conversation_manager.go:2297] Streaming conversation %s\n", agyLogB)
	r.want("切走了，别的会话库还开着", agyLogB)
	db.Close()
	r.open("presence/"+agyLogC+".lock", "")
	r.want("拿着锁的以锁为准", agyLogC)
}

// 日志说不准时看开着的会话库：子代理的不算，开着好几个不猜
func TestAgyConvFromOpenDB(t *testing.T) {
	r := newAgyHeldRig(t)
	putSummary(t, r.sum, agyLogA, r.dir, "CASCADE_RUN_STATUS_IDLE", "", "")
	putSummary(t, r.sum, agyLogB, r.dir, "CASCADE_RUN_STATUS_RUNNING", "self", agyLogA)
	r.open("conversations/"+agyLogB+".db", "")
	r.want("只有子代理的", "")
	r.open("conversations/"+agyLogA+".db", "")
	r.want("主会话的", agyLogA)
	r.open("conversations/"+agyLogC+".db", "")
	r.want("/resume 的列表在读", "")
}

// 还是那个进程、只是这一下没认出来的，接着用上一遍的；换了进程、原来跑的是别的 CLI 的不用
func TestProbeAgyKeepsConversation(t *testing.T) {
	r := newAgyHeldRig(t)
	pid := os.Getpid()
	for _, c := range []struct {
		name string
		prev agentState
		want string
	}{
		{"同一个进程", agentState{Agent: agentAgy, Pid: pid, SessionID: agyLogA}, agyLogA},
		{"换了进程", agentState{Agent: agentAgy, Pid: pid + 1, SessionID: agyLogA}, ""},
		{"原来是 claude", agentState{Agent: agentClaude, Pid: pid, SessionID: agyLogA}, ""},
	} {
		r.forget()
		if p := r.s.probeAgy(pid, &TmuxSession{Name: "没有这个会话"}, c.prev); p.SessionID != c.want {
			t.Errorf("%s: %q，要 %q", c.name, p.SessionID, c.want)
		}
	}
}
