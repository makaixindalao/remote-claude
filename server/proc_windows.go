package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 看进程的 Windows 版（Linux 的在 proc_linux.go，macOS 的在 proc_darwin.go）。
// 进程表用 Toolhelp 快照，命令行、工作目录、环境从目标进程的 PEB 里读（同一个用户的进程读得到）。
//
// Windows 上父进程退了，子进程记着的父进程号不变，那个号还会被别的进程重用：
// 父进程比子进程起得还晚的不算父子（procParent、procChildren 都这么筛）

const procTableTTL = 250 * time.Millisecond

type procRow struct {
	ppid int
	name string // 程序的文件名
}

var procTable struct {
	mu   sync.Mutex
	at   time.Time
	rows map[int]procRow
	kids map[int][]int
}

func procSnapshot(fresh bool) (rows map[int]procRow, kids map[int][]int, ok bool) {
	t := &procTable
	t.mu.Lock()
	defer t.mu.Unlock()
	if !fresh && t.rows != nil && time.Since(t.at) < procTableTTL {
		return t.rows, t.kids, true
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, nil, false
	}
	defer windows.CloseHandle(snap)
	rows, kids = map[int]procRow{}, map[int][]int{}
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		pid, ppid := int(e.ProcessID), int(e.ParentProcessID)
		rows[pid] = procRow{ppid: ppid, name: windows.UTF16ToString(e.ExeFile[:])}
		if pid != ppid {
			kids[ppid] = append(kids[ppid], pid)
		}
	}
	t.rows, t.kids, t.at = rows, kids, time.Now()
	return rows, kids, true
}

func procRowOf(pid int) (procRow, bool) {
	rows, _, _ := procSnapshot(false)
	if r, ok := rows[pid]; ok {
		return r, true
	}
	rows, _, _ = procSnapshot(true)
	r, ok := rows[pid]
	return r, ok
}

func procComm(pid int) string {
	r, _ := procRowOf(pid)
	return r.name
}

func procParent(pid int) int {
	r, ok := procRowOf(pid)
	if !ok || r.ppid <= 0 || !olderThan(r.ppid, pid) {
		return 0
	}
	return r.ppid
}

// olderThan：parent 起得不比 kid 晚。有一个问不到就当是（系统进程、别的用户的）
func olderThan(parent, kid int) bool {
	p, k := procCreated(parent), procCreated(kid)
	return p == 0 || k == 0 || p <= k
}

func procAllPids() []int {
	rows, _, ok := procSnapshot(false)
	if !ok {
		return nil
	}
	pids := make([]int, 0, len(rows))
	for pid := range rows {
		if pid > 4 { // 0 是空闲进程，4 是系统
			pids = append(pids, pid)
		}
	}
	return pids
}

func procChildren(pid int) (kids []int, ok bool) {
	_, all, ok := procSnapshot(false)
	for _, k := range all[pid] {
		if olderThan(pid, k) {
			kids = append(kids, k)
		}
	}
	return kids, ok
}

// procCreated：进程的启动时间（FILETIME，1601 年起的 100ns），问不到是 0
func procCreated(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(h)
	var c, x, k, u windows.Filetime
	if windows.GetProcessTimes(h, &c, &x, &k, &u) != nil {
		return 0
	}
	return int64(c.HighDateTime)<<32 | int64(c.LowDateTime)
}

func procStart(pid int) string {
	if t := procCreated(pid); t > 0 {
		return strconv.FormatInt(t, 10)
	}
	return ""
}

func procStartMs(pid int) int64 {
	t := procCreated(pid)
	if t == 0 {
		return 0
	}
	ft := windows.Filetime{HighDateTime: uint32(t >> 32), LowDateTime: uint32(t)}
	return ft.Nanoseconds() / 1e6
}

func procAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_ACCESS_DENIED) // 在，只是不归我们看
	}
	defer windows.CloseHandle(h)
	ev, err := windows.WaitForSingleObject(h, 0) // 退了的进程，还有人拿着句柄时照样打得开
	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}

// machineBootID：Windows 上先不做开机续对话（刚登录时 Orca 多半还没开，没地方续），空的就是不做
func machineBootID() string { return "" }

// ---- 读 PEB ----

type procDetail struct {
	start int64 // 这份是哪个进程的（进程号会重用）
	at    time.Time
	args  []string
	cwd   string
	env   []string
}

var procDetails struct {
	mu sync.Mutex
	m  map[int]procDetail
}

// 命令行和环境起来以后基本不变，工作目录会变：留短一点
const procDetailTTL = 2 * time.Second

func procDetailOf(pid int) (procDetail, error) {
	start := procCreated(pid)
	if start == 0 {
		return procDetail{}, errors.New("进程不在，或者没权限看")
	}
	c := &procDetails
	c.mu.Lock()
	d, ok := c.m[pid]
	c.mu.Unlock()
	if ok && d.start == start && time.Since(d.at) < procDetailTTL {
		return d, nil
	}
	d, err := readPEB(pid)
	if err != nil {
		return d, err
	}
	d.start, d.at = start, time.Now()
	c.mu.Lock()
	if c.m == nil || len(c.m) > 2000 {
		c.m = map[int]procDetail{}
	}
	c.m[pid] = d
	c.mu.Unlock()
	return d, nil
}

func readPEB(pid int) (procDetail, error) {
	var d procDetail
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_VM_READ, false, uint32(pid))
	if err != nil {
		return d, err
	}
	defer windows.CloseHandle(h)
	var info windows.PROCESS_BASIC_INFORMATION
	if err := windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&info), uint32(unsafe.Sizeof(info)), nil); err != nil {
		return d, err
	}
	if info.PebBaseAddress == nil {
		return d, errors.New("没有 PEB")
	}
	read := func(addr uintptr, p unsafe.Pointer, n uintptr) error {
		var got uintptr
		if err := windows.ReadProcessMemory(h, addr, (*byte)(p), n, &got); err != nil {
			return err
		}
		if got != n {
			return errors.New("只读到一部分")
		}
		return nil
	}
	var peb windows.PEB
	if err := read(uintptr(unsafe.Pointer(info.PebBaseAddress)), unsafe.Pointer(&peb), unsafe.Sizeof(peb)); err != nil {
		return d, err
	}
	var par windows.RTL_USER_PROCESS_PARAMETERS
	if err := read(uintptr(unsafe.Pointer(peb.ProcessParameters)), unsafe.Pointer(&par), unsafe.Sizeof(par)); err != nil {
		return d, err
	}
	str := func(s windows.NTUnicodeString) string {
		n := int(s.Length) / 2
		if n == 0 || s.Buffer == nil {
			return ""
		}
		buf := make([]uint16, n)
		if read(uintptr(unsafe.Pointer(s.Buffer)), unsafe.Pointer(&buf[0]), uintptr(n*2)) != nil {
			return ""
		}
		return windows.UTF16ToString(buf)
	}
	if line := str(par.CommandLine); line != "" {
		if d.args, err = windows.DecomposeCommandLine(line); err != nil {
			d.args = strings.Fields(line)
		}
	}
	if cwd := str(par.CurrentDirectory.DosPath); cwd != "" {
		d.cwd = nativePath(cwd)
	}
	if n := par.EnvironmentSize; par.Environment != nil && n > 1 && n < 1<<20 {
		buf := make([]uint16, n/2)
		if read(uintptr(par.Environment), unsafe.Pointer(&buf[0]), uintptr(len(buf)*2)) == nil {
			for len(buf) > 0 && buf[0] != 0 {
				i := 0
				for i < len(buf) && buf[i] != 0 {
					i++
				}
				d.env = append(d.env, windows.UTF16ToString(buf[:i]))
				buf = buf[min(i+1, len(buf)):]
			}
		}
	}
	return d, nil
}

func procArgs(pid int) []string {
	d, err := procDetailOf(pid)
	if err != nil || len(d.args) == 0 {
		return nil
	}
	return d.args
}

func procCwd(pid int) (string, error) {
	d, err := procDetailOf(pid)
	if err == nil && d.cwd == "" {
		err = errors.New("没读到工作目录")
	}
	return d.cwd, err
}

func procEnvs(pid int, keys ...string) map[string]string {
	d, err := procDetailOf(pid)
	if err != nil {
		return nil
	}
	res := map[string]string{}
	for _, kv := range d.env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		for _, want := range keys {
			if strings.EqualFold(k, want) {
				res[want] = v
			}
		}
	}
	return res
}

// ---- 谁开着哪个文件 ----

// 从进程问它开着哪些文件，要把它的句柄一个个复制过来看，碰上管道会卡死；反过来问「这个文件谁开着」
// 就一次系统调用（FileProcessIdsUsingFileInformation）。所以在 roots 底下找 match 的文件，挨个问。
//
// 这一问要十几毫秒（内核把所有进程的句柄翻一遍），上百个文件挨个问就是好几秒，列一次对话跟着慢好几秒，
// 主机等不及就当这台上没有对话了。所以能不问的先筛掉：
//
//	roots  按要紧的排：前一个目录里找到了，后面的就不看了
//	.lock  没人锁着的不问（lockFree）
//	.db    那个进程起来以后没动过的不问（dbTouched）
//	.log   同上：自己的日志是起来以后才建的
const (
	fileProcessIDsUsingFile = 47
	openFileMax             = 300 // 一个目录里最多问这么多个，最近动过的先问
	openFileTTL             = 2 * time.Second
)

type openFileEntry struct {
	at   time.Time
	pids []int
}

var ntQueryInformationFile = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtQueryInformationFile")

var openFiles struct {
	mu sync.Mutex
	m  map[string]openFileEntry
}

func procFiles(pid int, roots []string, match func(string) bool) []string {
	for _, root := range roots {
		if out := procFilesIn(pid, root, match); len(out) > 0 {
			return out
		}
	}
	return nil
}

func procFilesIn(pid int, root string, match func(string) bool) []string {
	type cand struct {
		path  string
		mtime time.Time
	}
	var cands []cand
	add := func(dir string, e os.DirEntry) {
		p := filepath.Join(dir, e.Name())
		if e.IsDir() || !match(p) {
			return
		}
		if fi, err := e.Info(); err == nil {
			cands = append(cands, cand{p, fi.ModTime()})
		}
	}
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		add(root, e)
		if e.IsDir() { // 再往下一层（omp：<会话目录>/<编码的目录>/<会话>.jsonl）
			sub := filepath.Join(root, e.Name())
			subs, _ := os.ReadDir(sub)
			for _, se := range subs {
				add(sub, se)
			}
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mtime.After(cands[j].mtime) })
	since := procStartMs(pid)
	var out []string
	asked := 0
	for _, c := range cands {
		switch filepath.Ext(c.path) {
		case ".lock":
			if lockFree(c.path) {
				continue
			}
		case ".db":
			if !dbTouched(c.path, c.mtime, since) {
				continue
			}
		case ".log":
			if since > 0 && c.mtime.UnixMilli() < since-2000 {
				continue
			}
		}
		if asked++; asked > openFileMax {
			break
		}
		if slices.Contains(pidsUsingFile(c.path), pid) {
			out = append(out, c.path)
		}
	}
	return out
}

// lockFree：这个锁文件肯定没人锁着。拿着锁的（agy 的 presence/<id>.lock）给它加了字节锁，别人读第一个字节就会被拒；
// 读得动（空文件就是读到头）= 没人锁。打不开的说不准，当有人拿着。只试着读，不去加锁：不会抢了正要拿锁的
func lockFree(path string) bool {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var b [1]byte
	var n uint32
	err = windows.ReadFile(h, b[:], &n, nil)
	return err == nil || errors.Is(err, windows.ERROR_HANDLE_EOF)
}

// dbTouched：会话库（连同 -wal、-shm）在 since（毫秒）以后动过。打开一个 WAL 的库至少会动它的 -shm，
// 所以进程起来以后一直没动过的，不会是它开着的。since 是 0 = 不知道什么时候起的，都算动过
func dbTouched(path string, mtime time.Time, since int64) bool {
	since -= 2000
	if since <= 0 || mtime.UnixMilli() >= since {
		return true
	}
	for _, ext := range []string{"-wal", "-shm"} {
		if fi, err := os.Stat(path + ext); err == nil && fi.ModTime().UnixMilli() >= since {
			return true
		}
	}
	return false
}

func pidsUsingFile(path string) []int {
	c := &openFiles
	c.mu.Lock()
	e, ok := c.m[path]
	c.mu.Unlock()
	if ok && time.Since(e.at) < openFileTTL {
		return e.pids
	}
	e = openFileEntry{at: time.Now(), pids: queryFilePids(path)}
	c.mu.Lock()
	if c.m == nil || len(c.m) > 5000 {
		c.m = map[string]openFileEntry{}
	}
	c.m[path] = e
	c.mu.Unlock()
	return e.pids
}

func queryFilePids(path string) []int {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil
	}
	// 只要读属性：不碰内容，也不受对方的共享方式限制，不会挡着它
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(h)
	buf := make([]uintptr, 1+256) // ULONG 个数（按指针对齐），后面是一个个 ULONG_PTR
	var iosb windows.IO_STATUS_BLOCK
	st, _, _ := ntQueryInformationFile.Call(uintptr(h), uintptr(unsafe.Pointer(&iosb)), uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf))*unsafe.Sizeof(buf[0]), fileProcessIDsUsingFile)
	if st != 0 {
		return nil
	}
	n := int(uint32(buf[0]))
	var pids []int
	for i := 0; i < n && 1+i < len(buf); i++ {
		if p := int(buf[1+i]); p != os.Getpid() {
			pids = append(pids, p)
		}
	}
	return pids
}
