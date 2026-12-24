//go:build !darwin && !windows

package main

import (
	"os"
	"strconv"
	"strings"
	"sync"
)

// 看进程：扫 tmux 时顺着窗格的进程往下找 CLI（tmux_scan.go），关闲置终端时看 shell 底下还有没有东西在跑
// （tmux_reap.go）。Linux 上读 /proc；macOS 没有 /proc，那一份在 proc_darwin.go（问 ps）

func procArgs(pid int) []string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil || len(data) == 0 {
		return nil
	}
	return strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
}

func procComm(pid int) string {
	data, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	return strings.TrimSpace(string(data))
}

func procParent(pid int) int {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	i := strings.LastIndexByte(string(data), ')')
	if i < 0 {
		return 0
	}
	f := strings.Fields(string(data[i+1:]))
	if len(f) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(f[1])
	return ppid
}

func procAllPids() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids
}

func procEnvs(pid int, keys ...string) map[string]string {
	if pid <= 0 || len(keys) == 0 {
		return nil
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
	if err != nil || len(data) == 0 {
		return nil
	}
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[k] = true
	}
	res := map[string]string{}
	for _, entry := range strings.Split(string(data), "\x00") {
		if k, v, ok := strings.Cut(entry, "="); ok && want[k] {
			res[k] = v
		}
	}
	return res
}

// procStart：进程的启动时间（/proc/<pid>/stat 第 22 项），和 claude 记在 sessions/<pid>.json 里的 procStart 是同一个写法。
// comm 里可能有空格和括号，从最后一个 ) 后面数
func procStart(pid int) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	i := strings.LastIndexByte(string(data), ')')
	if i < 0 {
		return ""
	}
	f := strings.Fields(string(data[i+1:]))
	if len(f) < 20 {
		return ""
	}
	return f[19]
}

func procAlive(pid int) bool {
	_, err := os.Stat("/proc/" + strconv.Itoa(pid))
	return err == nil
}

// procChildren：直接子进程。子进程挂在 fork 它的那个线程名下，所以每个线程都看。
// 读不了（内核没开 CONFIG_PROC_CHILDREN）返回 ok=false：不知道有没有，别当成没有
func procChildren(pid int) (kids []int, ok bool) {
	tasks, err := os.ReadDir("/proc/" + strconv.Itoa(pid) + "/task")
	if err != nil {
		return nil, false
	}
	for _, t := range tasks {
		data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/task/" + t.Name() + "/children")
		if err != nil {
			return nil, false
		}
		for _, f := range strings.Fields(string(data)) {
			if n, err := strconv.Atoi(f); err == nil {
				kids = append(kids, n)
			}
		}
	}
	return kids, true
}

// procStartMs：进程是什么时候起的（毫秒）。/proc/<pid>/stat 里是开机以来的 tick（USER_HZ 在 Linux 上是 100）
func procStartMs(pid int) int64 {
	ticks, err := strconv.ParseInt(procStart(pid), 10, 64)
	if err != nil {
		return 0
	}
	bootOnce.Do(func() {
		data, _ := os.ReadFile("/proc/stat")
		for _, line := range strings.Split(string(data), "\n") {
			if v, ok := strings.CutPrefix(line, "btime "); ok {
				bootTime, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			}
		}
	})
	if bootTime == 0 {
		return 0
	}
	return bootTime*1000 + ticks*10
}

var (
	bootOnce sync.Once
	bootTime int64
)

// procCwd：进程的工作目录
func procCwd(pid int) (string, error) {
	return os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
}

// machineBootID：这次开机的 ID，重启一次换一个（开机续对话用，见 boot_restore.go）。拿不到是空的
func machineBootID() string {
	data, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(data))
}

// procFiles：进程开着的文件里路径满足 match 的（agy 拿着哪个会话的锁，见 agy_scan.go）。roots（在哪几个目录底下找）只有 Windows 用
func procFiles(pid int, _ []string, match func(string) bool) []string {
	dir := "/proc/" + strconv.Itoa(pid) + "/fd"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if p, err := os.Readlink(dir + "/" + e.Name()); err == nil && strings.HasPrefix(p, "/") && match(p) {
			files = append(files, p)
		}
	}
	return files
}
