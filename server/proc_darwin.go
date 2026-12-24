//go:build darwin

package main

import (
	"errors"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// 看进程的 macOS 版（Linux 的在 proc_linux.go）：没有 /proc，问 ps。一次把整张进程表要回来（四十毫秒上下），
// 扫一遍 tmux 要问几十次，所以留一小会儿；对话页开着时每秒重读一次那个 claude，也是一秒一次 ps。
//
// 命令行只拿得到拼成一行的（ps 的 args），按空白切开：路径里带空格的会切错，但认 CLI 只看程序名、
// 子命令和几个开关（--model、resume <ID>），够用。

// 进程表留这么久。比一遍扫描长、比两遍之间的间隔短就行
const procTableTTL = 250 * time.Millisecond

type procRow struct {
	ppid  int
	start string // ps 的 lstart（UTC、C locale）：Thu Oct  8 00:39:06 2026
	args  []string
}

var procTable struct {
	mu   sync.Mutex
	at   time.Time
	rows map[int]procRow
	kids map[int][]int
}

// lstart 是定宽的 24 个字符，日期只有一位时前面补空格
var psLineRe = regexp.MustCompile(`^\s*(\d+)\s+(\d+)\s+(\w{3} \w{3} [ \d]\d \d\d:\d\d:\d\d \d{4})\s+(.*)$`)

func parsePS(out string) (rows map[int]procRow, kids map[int][]int) {
	rows, kids = map[int]procRow{}, map[int][]int{}
	for _, line := range strings.Split(out, "\n") {
		m := psLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		pid, _ := strconv.Atoi(m[1])
		ppid, _ := strconv.Atoi(m[2])
		rows[pid] = procRow{ppid: ppid, start: m[3], args: strings.Fields(m[4])}
		kids[ppid] = append(kids[ppid], pid)
	}
	return rows, kids
}

// procSnapshot：现在的进程表。fresh = 不用留着的那份，重新问。ps 跑不了返回 ok=false
func procSnapshot(fresh bool) (rows map[int]procRow, kids map[int][]int, ok bool) {
	t := &procTable
	t.mu.Lock()
	defer t.mu.Unlock()
	if !fresh && t.rows != nil && time.Since(t.at) < procTableTTL {
		return t.rows, t.kids, true
	}
	cmd := exec.Command("/bin/ps", "-axo", "pid=,ppid=,lstart=,args=")
	// claude 记的 procStart 就是 UTC 下的 lstart；星期和月份的写法跟着 locale 走，固定成 C
	cmd.Env = []string{"TZ=UTC", "LC_ALL=C"}
	out, err := cmd.Output()
	if err != nil {
		return nil, nil, false
	}
	t.rows, t.kids = parsePS(string(out))
	t.at = time.Now()
	return t.rows, t.kids, true
}

// procRowOf：留着的那份里没有这个进程（多半是刚起来的）就重新问一次
func procRowOf(pid int) procRow {
	rows, _, _ := procSnapshot(false)
	if r, ok := rows[pid]; ok {
		return r
	}
	rows, _, _ = procSnapshot(true)
	return rows[pid]
}

func procArgs(pid int) []string { return procRowOf(pid).args }

func procParent(pid int) int { return procRowOf(pid).ppid }

func procAllPids() []int {
	rows, _, ok := procSnapshot(false)
	if !ok {
		return nil
	}
	pids := make([]int, 0, len(rows))
	for pid := range rows {
		pids = append(pids, pid)
	}
	return pids
}

// procEnvs：取进程环境里指定的几个变量（给 Orca 兜底认终端用，见 orca.go）。
// macOS 上 /usr/bin/login、/bin/zsh 这类系统程序拿不到环境，用户装的 agent（agy / claude / codex / grok）可以
func procEnvs(pid int, keys ...string) map[string]string {
	if pid <= 0 || len(keys) == 0 {
		return nil
	}
	out, err := exec.Command("/bin/ps", "eww", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil || len(out) == 0 {
		return nil
	}
	return parsePSEnv(string(out), keys...)
}

func parsePSEnv(out string, keys ...string) map[string]string {
	want := make(map[string]string, len(keys))
	for _, k := range keys {
		want[k] = k + "="
	}
	res := map[string]string{}
	for _, tok := range strings.Fields(out) {
		for k, pref := range want {
			if v, ok := strings.CutPrefix(tok, pref); ok {
				res[k] = v
			}
		}
	}
	return res
}

// procComm：Linux 上是内核记的进程名；这里用程序的文件名，认 CLI 时两个名字本来就都看（agentOfArgs）
func procComm(pid int) string {
	if args := procArgs(pid); len(args) > 0 {
		return filepath.Base(args[0])
	}
	return ""
}

// procStart：和 claude 记在 sessions/<pid>.json 里的 procStart 是同一个写法（它也是问的 ps）
func procStart(pid int) string { return procRowOf(pid).start }

func procAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func procChildren(pid int) (kids []int, ok bool) {
	_, all, ok := procSnapshot(false)
	return all[pid], ok
}

func procStartMs(pid int) int64 {
	t, err := time.Parse("Mon Jan _2 15:04:05 2006", procStart(pid))
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// procCwd：进程的工作目录。ps 给不了，问 lsof（-Fn：一行一个字段，n 开头的是路径）
func procCwd(pid int) (string, error) {
	out, err := exec.Command("/usr/sbin/lsof", "-a", "-d", "cwd", "-Fn", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if dir, ok := strings.CutPrefix(line, "n"); ok && filepath.IsAbs(dir) {
			return dir, nil
		}
	}
	return "", errors.New("lsof 没给出工作目录")
}

// machineBootID：这次开机的 ID，重启一次换一个（开机续对话用，见 boot_restore.go）。拿不到是空的
func machineBootID() string {
	id, _ := syscall.Sysctl("kern.bootsessionuuid")
	return strings.TrimSpace(id)
}

// procFiles：进程开着的文件里路径满足 match 的（agy 拿着哪个会话的锁，见 agy_scan.go）。roots（在哪几个目录底下找）只有 Windows 用。问 lsof，几十毫秒
func procFiles(pid int, _ []string, match func(string) bool) []string {
	out, err := exec.Command("/usr/sbin/lsof", "-a", "-Fn", "-d", "0-65535", "-p", strconv.Itoa(pid)).Output()
	if err != nil && len(out) == 0 {
		return nil
	}
	var files []string
	for _, line := range strings.Split(string(out), "\n") {
		if p, ok := strings.CutPrefix(line, "n"); ok && filepath.IsAbs(p) && match(p) {
			files = append(files, p)
		}
	}
	return files
}
