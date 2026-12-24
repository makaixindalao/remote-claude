package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows 上的看护进程，干 launchd / systemd 干的那点事：把节点拉起来，退出了（升级、崩了）再拉起来，日志写进文件。
//
//	rcweb-supervisor.exe supervise <rcweb-node.exe> <日志文件>
//
// 由计划任务在用户登录时启动（node_install.ps1），和 Orca 在同一个登录会话里、同一个用户。它是节点程序的一份拷贝：
// 节点升级要把自己的 exe 换掉，看护进程要是同一个文件就一直占着。拷贝时改成窗口程序（install-supervisor），
// 桌面上就不冒黑框；节点起在一个看不见的控制台里，它再起的 git、claude 都用那个控制台，也不冒。
// 看护进程没了（停掉计划任务、注销），节点跟着没（job object）。Orca 里的终端是 Orca 的，都不受影响

func runPlatformCommand(args []string) bool {
	switch {
	case args[0] == "supervise" && len(args) == 3:
		if err := supervise(args[1], args[2]); err != nil {
			log.Fatal(err)
		}
	case args[0] == "install-supervisor" && len(args) == 2:
		if err := copyAsGUI(args[1]); err != nil {
			log.Fatal(err)
		}
	default:
		return false
	}
	return true
}

const superviseLogMax = 10 << 20

func supervise(exe, logPath string) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	var lim windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	lim.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&lim)), uint32(unsafe.Sizeof(lim))); err != nil {
		return err
	}
	// 计划任务带不了环境变量：配置文件在哪写在同目录的 env-path 里
	env := os.Environ()
	if data, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "env-path")); err == nil {
		env = append(env, "RCWEB_ENV_FILE="+strings.TrimSpace(string(data)))
	}
	for {
		if fi, err := os.Stat(logPath); err == nil && fi.Size() > superviseLogMax {
			_ = os.Rename(logPath, logPath+".1")
		}
		out, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		note := func(format string, a ...any) {
			fmt.Fprintf(out, "%s 看护: %s\n", time.Now().Format("2006/01/02 15:04:05"), fmt.Sprintf(format, a...))
		}
		started := time.Now()
		cmd := exec.Command(exe)
		cmd.Env = env
		cmd.Stdout, cmd.Stderr = out, out
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
		if err := cmd.Start(); err != nil {
			note("起不来: %v", err)
		} else {
			if h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid)); err == nil {
				if err := windows.AssignProcessToJobObject(job, h); err != nil {
					note("没能和节点绑在一起（停任务时要另外结束它）: %v", err)
				}
				_ = windows.CloseHandle(h)
			}
			_ = cmd.Wait()
			if code := cmd.ProcessState.ExitCode(); code != exitRestart {
				note("节点退出了（%d），重新拉起", code)
			}
		}
		_ = out.Close()
		if time.Since(started) < 10*time.Second {
			time.Sleep(5 * time.Second)
		} else {
			time.Sleep(time.Second)
		}
	}
}

// copyAsGUI：把自己拷一份到 dst，PE 头里的子系统从控制台（3）改成窗口（2）
func copyAsGUI(dst string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	in, err := os.Open(self)
	if err != nil {
		return err
	}
	defer in.Close()
	data, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	if err := setGUISubsystem(data); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o755)
}

func setGUISubsystem(pe []byte) error {
	bad := errors.New("不是认识的 exe")
	if len(pe) < 0x40 || string(pe[:2]) != "MZ" {
		return bad
	}
	off := int(binary.LittleEndian.Uint32(pe[0x3c:]))
	const sub = 4 + 20 + 68 // PE 签名、COFF 头，可选头里第 68 字节（32 / 64 位一样）
	if off < 0 || off+sub+2 > len(pe) || string(pe[off:off+4]) != "PE\x00\x00" {
		return bad
	}
	if s := binary.LittleEndian.Uint16(pe[off+sub:]); s != 2 && s != 3 {
		return bad
	}
	binary.LittleEndian.PutUint16(pe[off+sub:], 2)
	return nil
}
