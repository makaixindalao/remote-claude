package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// Windows 的那一份（别的系统在 sys_unix.go）。没有 tmux、没有信号、没有进程组

const hasTmux = false

func setProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
}

// killGroup：连它起的一起结束。Windows 没有能一起收掉的进程组，按进程树来
func killGroup(pid int) error {
	if pid <= 0 {
		return nil
	}
	return exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
}

func termGroup(pid int) error { return killGroup(pid) }

// interruptGroup：隐藏控制台里的子进程收不到 Ctrl-C，只能明说做不到，不替它换成杀进程
func interruptGroup(int) error { return errors.New("Windows 上不能打断正在跑的子进程") }

func ownAlive(pid int) bool { return procAlive(pid) }

// selfStop：terminateSelf 往这里递一下，main 的 ctx 跟着取消
var selfStop = make(chan os.Signal, 1)

func terminateSelf() {
	select {
	case selfStop <- os.Interrupt:
	default:
	}
}

const orcaTransport = "named-pipe"

func defaultOrcaDir(home string) string {
	if d := os.Getenv("APPDATA"); d != "" {
		return filepath.Join(d, "orca")
	}
	return filepath.Join(home, "AppData", "Roaming", "orca")
}

// dialOrca 连 Orca 的命名管道。管道名谁都能抢先建一个来骗 token：连上以后先看对面那个进程是不是
// orca-runtime.json 里写的那个（pid）、是不是当前用户起的，对不上就不送
func dialOrca(ep string, pid int, timeout time.Duration) (orcaConn, error) {
	if !strings.HasPrefix(ep, `\\.\pipe\`) || pid <= 0 {
		return nil, errors.New("不是本机的命名管道")
	}
	name, err := windows.UTF16PtrFromString(ep)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	for {
		// SECURITY_IDENTIFICATION：对面只能看我们是谁，不能拿我们的身份去做事
		h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if err == nil {
			if err := checkPipeServer(h, pid); err != nil {
				_ = windows.CloseHandle(h)
				return nil, err
			}
			return os.NewFile(uintptr(h), ep), nil
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(20 * time.Millisecond) // 管道的实例都占着：等一个空出来
	}
}

func checkPipeServer(h windows.Handle, pid int) error {
	var server uint32
	if err := windows.GetNamedPipeServerProcessId(h, &server); err != nil {
		return err
	}
	if int(server) != pid {
		return fmt.Errorf("管道是进程 %d 开的，不是 Orca（%d）", server, pid)
	}
	p, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, server)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(p)
	var tok windows.Token
	if err := windows.OpenProcessToken(p, windows.TOKEN_QUERY, &tok); err != nil {
		return err
	}
	defer tok.Close()
	theirs, err := tok.GetTokenUser()
	if err != nil {
		return err
	}
	mine, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	if !theirs.User.Sid.Equals(mine.User.Sid) {
		return errors.New("开管道的不是当前用户的进程")
	}
	return nil
}

// upgradeNewPath：要先跑一下新的（version），Windows 只认 .exe 结尾的
func upgradeNewPath(exe string) string { return strings.TrimSuffix(exe, ".exe") + ".new.exe" }

// replaceRunning：正在跑的程序不能覆盖，但能改名：先挪开，再把 from 放上去
func replaceRunning(from, exe string) error {
	aside := fmt.Sprintf("%s.old-%d", exe, time.Now().UnixMilli())
	if olds, _ := filepath.Glob(exe + ".old-*"); olds != nil {
		for _, o := range olds {
			_ = os.Remove(o) // 以前挪开的，已经没在跑了的就删得掉
		}
	}
	if err := os.Rename(exe, aside); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(from, exe); err != nil {
		_ = os.Rename(aside, exe)
		return err
	}
	return nil
}

// procStartMatches：claude 在 Windows 上记的 procStart 是什么写法没有约定，不按字面比：
// 那个文件是进程起来以后写的，文件比进程还老就说明进程号被别的进程重用了
func procStartMatches(pid int, _, file string) bool {
	start := procStartMs(pid)
	fi, err := os.Stat(file)
	return start > 0 && err == nil && fi.ModTime().UnixMilli() >= start-2000
}

// onSelfStop：terminateSelf 叫停时取消 main 的 ctx
func onSelfStop(stop func()) {
	go func() {
		<-selfStop
		stop()
	}()
}
