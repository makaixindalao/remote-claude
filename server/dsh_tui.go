package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// 终端里的 dsh-tui 现在开着哪个会话。直接敲 dsh-tui 开的，命令行上没有会话 ID；在里面 /new、/resume 换了会话，
// 命令行上的 --resume 也不准了。看它自己在 ~/.dsh-tui 里记的两个文件（目录写死的，不跟 DSH_HOME 走，各平台都一样）：
//
//	session-mounts.json  每个 dsh-tui 进程挂着哪些会话（正显示的，加上放到后台的；不含子代理），退出时自己删掉
//	last-used.json       会话 ID → 上次用的时间：新建、恢复、切换会话时都会记。挂着好几个的，最近用过的就是正显示的
//
// 不看会话目录里的 session.lock：Windows 上没有这个文件（用的是具名信号量），也分不出哪个是正显示的

// dshTuiSession：进程 pid 里的 dsh-tui 正显示的会话 ID；prev 是上一遍认的。没登记（刚起、老版本）是空串
func (s *Server) dshTuiSession(pid int, prev string) string {
	if pid <= 0 || s.cfg.DshTuiDir == "" {
		return ""
	}
	var mounts struct {
		Owners []struct {
			Pid        int      `json:"pid"`
			SessionIDs []string `json:"sessionIds"`
		} `json:"owners"`
	}
	data, err := os.ReadFile(filepath.Join(s.cfg.DshTuiDir, "session-mounts.json"))
	if err != nil || json.Unmarshal(data, &mounts) != nil {
		return ""
	}
	var ids []string
	for _, o := range mounts.Owners {
		// 登记的是 host-entry.js 那个进程，它是命令行上的 dsh-tui 起的子进程。异常退出的记录会留在文件里，对不上父进程就不算
		if len(o.SessionIDs) > 0 && (o.Pid == pid || procParent(o.Pid) == pid) {
			ids = o.SessionIDs
			break
		}
	}
	// 接的别家后端记成 claude:<id>，不是 dsh 的会话
	ids = slices.DeleteFunc(ids, func(id string) bool { return !sessionIDRe.MatchString(id) })
	if len(ids) == 0 {
		return ""
	}
	if len(ids) == 1 {
		return ids[0]
	}
	var used map[string]float64
	if data, err := os.ReadFile(filepath.Join(s.cfg.DshTuiDir, "last-used.json")); err == nil {
		_ = json.Unmarshal(data, &used)
	}
	best := ids[0]
	if slices.Contains(ids, prev) {
		best = prev
	}
	for _, id := range ids {
		if used[id] > used[best] {
			best = id
		}
	}
	return best
}

// dshArgsSession：命令行上 --resume 带的会话 ID
func dshArgsSession(args []string) string {
	for i, a := range args {
		if a == "--resume" && i+1 < len(args) {
			return strings.TrimSpace(args[i+1])
		}
		if v, ok := strings.CutPrefix(a, "--resume="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
