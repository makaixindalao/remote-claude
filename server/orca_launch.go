package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// 在 Orca 里起 agent 的那段脚本（orca.go 的 create）。命令是 rcweb 按 sh 的写法拼的：
// Linux / macOS 上原样写进 .sh；Windows 上 Orca 的终端是 PowerShell，换成 .ps1。
// Windows 上不走 Git 自带的 sh：它起的程序认不回父进程（MSYS 的 exec 是另起一个再退出），顺着终端的进程就找不到 agent 了

type orcaLaunch struct {
	ext     string                                    // 脚本的扩展名
	shell   string                                    // 让 Orca 用哪个 shell 开终端，空的 = 它自己定
	script  func(dir, command string) (string, error) // 脚本内容
	command func(path string) string                  // 终端里敲的那一句
}

func newOrcaLaunch() orcaLaunch {
	if onWindows {
		return orcaLaunch{ext: ".ps1", shell: "powershell.exe",
			script: func(dir, command string) (string, error) { return psScript(dir, command, psResolve) },
			// 跑完就退出，标签页跟着关，和 exec sh 一样
			command: func(p string) string {
				return "powershell.exe -NoLogo -NoProfile -ExecutionPolicy Bypass -File " + psq(p) + "; exit"
			}}
	}
	return orcaLaunch{ext: ".sh",
		script: func(dir, command string) (string, error) {
			return "#!/bin/sh\nrm -f -- \"$0\"\ncd " + shq(dir) + " || exit 1\n" + command + "\n", nil
		},
		command: func(p string) string { return "exec sh " + shq(p) }}
}

// psScript：把 `env -u A B='c' prog args…` 换成 PowerShell 的写法。开头带 BOM：Windows PowerShell 没有它就按本地编码读，中文路径会乱
func psScript(dir, command string, resolve func(string) string) (string, error) {
	words, err := shWords(command)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("\ufeffRemove-Item -LiteralPath $PSCommandPath -ErrorAction SilentlyContinue\r\n")
	b.WriteString("Set-Location -LiteralPath " + psq(dir) + " -ErrorAction Stop\r\n")
	if len(words) > 0 && words[0] == "env" {
		words = words[1:]
		for len(words) > 0 {
			if words[0] == "-u" && len(words) > 1 {
				b.WriteString("Remove-Item -LiteralPath " + psq("Env:"+words[1]) + " -ErrorAction SilentlyContinue\r\n")
				words = words[2:]
				continue
			}
			k, v, ok := strings.Cut(words[0], "=")
			if !ok || k == "" || strings.ContainsAny(k, `\/: `) {
				break
			}
			b.WriteString("Set-Item -LiteralPath " + psq("Env:"+k) + " -Value " + psq(v) + "\r\n")
			words = words[1:]
		}
	}
	if len(words) == 0 {
		return "", errors.New("没有要跑的程序")
	}
	b.WriteString("& " + psq(resolve(words[0])))
	for _, w := range words[1:] {
		// Windows PowerShell 往外传参数时不替双引号转义，带着的会被拆开：这种内容要写进文件再传路径（claudeTail 的 --settings）
		if strings.Contains(w, `"`) {
			return "", fmt.Errorf("参数里有双引号，PowerShell 传不过去: %.40s", w)
		}
		b.WriteString(" " + psq(w))
	}
	b.WriteString("\r\nexit $LASTEXITCODE\r\n")
	return b.String(), nil
}

// psq：PowerShell 的单引号字符串。弯引号它也当单引号
func psq(s string) string {
	return "'" + strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛").Replace(s) + "'"
}

// psResolve：换成完整路径（Orca 终端里的 PATH 不一定有）。npm 装的有 .cmd 和 .ps1 两份，用 .ps1：少套一层 cmd.exe
func psResolve(bin string) string {
	p, err := exec.LookPath(bin)
	if err != nil {
		return bin
	}
	if stem, ok := strings.CutSuffix(p, filepath.Ext(p)); ok && strings.EqualFold(filepath.Ext(p), ".cmd") {
		if _, err := os.Stat(stem + ".ps1"); err == nil {
			return stem + ".ps1"
		}
	}
	return p
}

// shWords 把 rcweb 自己拼的命令拆回一个个参数：只认裸词、单引号（shq）和反斜杠转义，别的 shell 写法一律报错
func shWords(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	in := false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case ' ', '\t', '\n':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		case '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("单引号没有配对")
			}
			cur.WriteString(s[i+1 : i+1+end])
			i += end + 1
			in = true
		case '\\':
			if i+1 >= len(s) {
				return nil, errors.New("末尾多了个反斜杠")
			}
			i++
			cur.WriteByte(s[i])
			in = true
		case '"', '$', '`', ';', '&', '|', '<', '>', '(', ')', '*', '?':
			return nil, fmt.Errorf("不认识的 shell 写法: %c", c)
		default:
			cur.WriteByte(c)
			in = true
		}
	}
	if in {
		out = append(out, cur.String())
	}
	return out, nil
}

// settingsArg：claude --settings 后面跟的。Windows 上写成文件传路径（见 psScript），别的系统直接给 JSON
func settingsArg(name, js string) string {
	if !onWindows {
		return js
	}
	p := orcaSettingsPath(name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return ""
	}
	if err := os.WriteFile(p, []byte(js), 0o600); err != nil {
		return ""
	}
	return p
}

func orcaSettingsPath(name string) string {
	return filepath.Join(stateDir(), "orca", name+".settings.json")
}
