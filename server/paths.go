package main

import (
	"path/filepath"
	"runtime"
	"strings"
)

// 路径的写法。Linux / macOS 上这里什么都不改；Windows 上同一个目录有好几种写法（C:\x、c:\x、C:/x、\\?\C:\x），
// 各家 CLI 记的不一样，读进来先换成一种，比的时候不分大小写

const onWindows = runtime.GOOS == "windows"

// nativePath：CLI 记的目录换成这个系统的写法
func nativePath(p string) string {
	if !onWindows || p == "" {
		return p
	}
	return winPath(p)
}

// winPath：nativePath 在 Windows 上做的事。单独拿出来，别的系统上也测得到
func winPath(p string) string {
	p = strings.ReplaceAll(p, "/", `\`)
	if rest, ok := strings.CutPrefix(p, `\\?\`); ok && !strings.HasPrefix(rest, `UNC\`) {
		p = rest
	}
	if len(p) >= 3 && p[0] == '\\' && p[2] == ':' { // file:///C:/x 解出来的 /C:/x
		p = p[1:]
	}
	if len(p) >= 2 && p[1] == ':' && p[0] >= 'a' && p[0] <= 'z' {
		p = string(p[0]-'a'+'A') + p[1:]
	}
	if len(p) > 3 {
		p = strings.TrimRight(p, `\`)
	}
	return p
}

func samePath(a, b string) bool {
	if onWindows {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// underPath：p 就是 dir，或者在它下面。只按字面比，不解软链（要解的用 underDir）
func underPath(dir, p string) bool {
	if samePath(dir, p) {
		return true
	}
	return hasDirPrefix(dir, p)
}

// hasDirPrefix：p 在 dir 下面，dir 自己不算
func hasDirPrefix(dir, p string) bool {
	sep := string(filepath.Separator)
	pre := strings.TrimSuffix(dir, sep) + sep
	return len(p) > len(pre) && samePath(p[:len(pre)], pre)
}

// cliName：进程的程序名 → 认 CLI 用的名字：claude.exe、Claude.EXE 都是 claude
func cliName(name string) string {
	low := strings.ToLower(name)
	for _, ext := range []string{".exe", ".cmd"} {
		if stem, ok := strings.CutSuffix(low, ext); ok {
			return stem
		}
	}
	return name
}
