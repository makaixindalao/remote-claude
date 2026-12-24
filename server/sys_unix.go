//go:build !windows

package main

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// 和系统打交道、Windows 上写法不一样的那几件事（Windows 的在 sys_windows.go）

// hasTmux：这个系统上有没有 tmux 这回事。Windows 没有：对话只开在 Orca 里
const hasTmux = true

// setProcGroup：子进程自成一个进程组，结束时连它起的一起收掉
func setProcGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

// killGroup / termGroup / interruptGroup：给 setProcGroup 起的那一组发 SIGKILL / SIGTERM / SIGINT
func killGroup(pid int) error      { return syscall.Kill(-pid, syscall.SIGKILL) }
func termGroup(pid int) error      { return syscall.Kill(-pid, syscall.SIGTERM) }
func interruptGroup(pid int) error { return syscall.Kill(-pid, syscall.SIGINT) }

// ownAlive：这个进程在跑，而且是自己的（能给它发信号）
func ownAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// terminateSelf：走正常的退出（main 里的 NotifyContext 收得到）
func terminateSelf() { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) }

// orcaTransport：Orca 本地接口在 orca-runtime.json 里的类型
const orcaTransport = "unix"

func defaultOrcaDir(home string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "orca")
	}
	return filepath.Join(home, ".config", "orca")
}

// dialOrca 连 Orca 的本地 socket。token 只往自己的目录里的 socket 送：别人能写的目录里可能是冒充的
func dialOrca(ep string, _ int, timeout time.Duration) (orcaConn, error) {
	if !filepath.IsAbs(ep) || !privateDir(filepath.Dir(ep)) {
		return nil, errors.New("socket 不在自己的目录里")
	}
	return net.DialTimeout("unix", ep, timeout)
}

// privateDir：目录是自己的，别人写不进去
func privateDir(dir string) bool {
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o022 != 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return !ok || int(st.Uid) == os.Getuid()
}

// 自动升级换程序时用的文件名（node_upgrade.go）
func upgradeNewPath(exe string) string { return exe + ".new" }

// replaceRunning：把 from 放到正在跑的程序 exe 的位置上
func replaceRunning(from, exe string) error { return os.Rename(from, exe) }

// procStartMatches：sessions/<pid>.json 里记的 procStart 是不是这个进程的
func procStartMatches(pid int, recorded, _ string) bool { return procStart(pid) == recorded }

// runPlatformCommand：只有某个系统才有的子命令（Windows 的看护进程）
func runPlatformCommand([]string) bool { return false }

// onSelfStop：terminateSelf 发的就是信号，NotifyContext 自己收得到，不用另外接
func onSelfStop(func()) {}
