package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 子进程的命令行、工作目录、环境、父子关系、启动时间都看得对
func TestProcWindows(t *testing.T) {
	dir := t.TempDir()
	const wait = "'up'; [Console]::In.ReadLine()"
	cmd := exec.Command("powershell.exe", "-NoProfile", "-Command", wait)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "RCTEST_X=中文 值")
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	must(t, cmd.Start())
	defer func() { _ = in.Close(); _ = cmd.Wait() }()
	_, _ = bufio.NewReader(out).ReadString('\n')
	pid := cmd.Process.Pid
	if args := procArgs(pid); len(args) != 4 || args[3] != wait {
		t.Errorf("命令行: %q", args)
	}
	if cwd, err := procCwd(pid); err != nil || !samePath(cwd, nativePath(dir)) {
		t.Errorf("工作目录: %q %v，要 %q", cwd, err, dir)
	}
	if v := procEnvs(pid, "RCTEST_X")["RCTEST_X"]; v != "中文 值" {
		t.Errorf("环境: %q", v)
	}
	if procParent(pid) != os.Getpid() {
		t.Errorf("父进程: %d", procParent(pid))
	}
	kids, ok := procChildren(os.Getpid())
	if !ok || !strings.Contains(strings.Trim(strings.Join(strings.Fields(sprint(kids)), ","), "[]"), sprint(pid)) {
		t.Errorf("子进程: %v", kids)
	}
	if ms := procStartMs(pid); time.Since(time.UnixMilli(ms)).Abs() > time.Minute {
		t.Errorf("启动时间: %d", ms)
	}
	if cliName(procComm(pid)) != "powershell" || !procAlive(pid) {
		t.Errorf("%q alive=%v", procComm(pid), procAlive(pid))
	}
	_ = in.Close()
	_ = cmd.Wait()
	if procAlive(pid) {
		t.Error("退了还算活着")
	}
}

// 谁开着哪个文件
func TestProcFilesWindows(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.lock")
	must(t, os.WriteFile(p, nil, 0o600))
	cmd := exec.Command("powershell.exe", "-NoProfile", "-Command",
		"$f=[IO.File]::Open('"+p+"','Open','ReadWrite','None'); 'up'; [Console]::In.ReadLine(); $f.Close()")
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	must(t, cmd.Start())
	defer func() { _ = in.Close(); _ = cmd.Wait() }()
	_, _ = bufio.NewReader(out).ReadString('\n')
	got := procFiles(cmd.Process.Pid, []string{dir}, func(p string) bool { return strings.HasSuffix(p, ".lock") })
	if len(got) != 1 || got[0] != p {
		t.Errorf("拿着的文件: %v", got)
	}
}

// agy 那样的：锁文件上加了字节锁。没人锁着的不用问内核；锁找到了就不再去翻会话库；没有锁才看会话库，进程起来以后没动过的不问
func TestProcFilesSkipsWindows(t *testing.T) {
	presence, conv := t.TempDir(), t.TempDir()
	held, free := filepath.Join(presence, "a.lock"), filepath.Join(presence, "b.lock")
	db, oldDB := filepath.Join(conv, "a.db"), filepath.Join(conv, "b.db")
	for _, p := range []string{held, free, db, oldDB} {
		must(t, os.WriteFile(p, nil, 0o600))
	}
	hour := time.Now().Add(-time.Hour)
	must(t, os.Chtimes(oldDB, hour, hour))
	open := func(p string) string { return "[IO.File]::Open('" + p + "','Open','ReadWrite','ReadWrite,Delete')" }
	cmd := exec.Command("powershell.exe", "-NoProfile", "-Command",
		"$l="+open(held)+"; $l.Lock(0,[long]::MaxValue); $a="+open(db)+"; $b="+open(oldDB)+"; 'up'; [Console]::In.ReadLine(); "+
			"$l.Close(); 'unlocked'; [Console]::In.ReadLine()")
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	must(t, cmd.Start())
	defer func() { _ = in.Close(); _ = cmd.Wait() }()
	rd := bufio.NewReader(out)
	_, _ = rd.ReadString('\n')
	if lockFree(held) || !lockFree(free) {
		t.Errorf("锁着的 free=%v，没锁的 free=%v", lockFree(held), lockFree(free))
	}
	all := func(string) bool { return true }
	if got := procFiles(cmd.Process.Pid, []string{presence, conv}, all); len(got) != 1 || got[0] != held {
		t.Errorf("有锁: %v", got)
	}
	_, _ = in.Write([]byte("\n"))
	_, _ = rd.ReadString('\n') // ReadLine 的回显（空行）
	if l, _ := rd.ReadString('\n'); !strings.Contains(l, "unlocked") {
		t.Fatalf("没放开锁: %q", l)
	}
	if got := procFiles(cmd.Process.Pid, []string{presence, conv}, all); len(got) != 1 || got[0] != db {
		t.Errorf("没有锁: %v", got)
	}
}

// 启动脚本真能把参数、环境、目录传到
func TestPSScriptRuns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "带 空格's")
	must(t, os.MkdirAll(dir, 0o755))
	js := filepath.Join(dir, "a.js")
	must(t, os.WriteFile(js, []byte("console.log(JSON.stringify([process.cwd(),process.env.K,process.env.TMUX||'',process.argv.slice(2)]))"), 0o600))
	body, err := psScript(dir, "env -u TMUX K="+shq("v '1' 中")+" node "+shq(js)+" --model "+shq("claude-opus-5-6[1m]")+" "+shq("it's a b"), psResolve)
	must(t, err)
	script := filepath.Join(dir, "s.ps1")
	must(t, os.WriteFile(script, []byte(body), 0o600))
	cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script)
	cmd.Env = append(os.Environ(), "TMUX=x")
	out, err := cmd.CombinedOutput()
	if s := string(out); err != nil || !strings.Contains(s, `"claude-opus-5-6[1m]","it's a b"`) || !strings.Contains(s, `,"",[`) || !strings.Contains(s, "带 空格's") {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Stat(script); err == nil {
		t.Error("脚本没把自己删掉")
	}
}

func TestReplaceRunning(t *testing.T) {
	dir := t.TempDir()
	exe, prev := filepath.Join(dir, "n.exe"), filepath.Join(dir, "n.exe.prev")
	self, _ := os.Executable()
	data, _ := os.ReadFile(self)
	must(t, os.WriteFile(exe, data, 0o755))
	must(t, os.WriteFile(prev, []byte("old"), 0o755))
	cmd := exec.Command(exe, "-test.run", "TestHelperSleep")
	cmd.Env = append(os.Environ(), "RCTEST_SLEEP=1")
	must(t, cmd.Start())
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	must(t, replaceRunning(prev, exe))
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Error("没换上去")
	}
}

func TestHelperSleep(t *testing.T) {
	if os.Getenv("RCTEST_SLEEP") == "1" {
		time.Sleep(10 * time.Second)
	}
}
