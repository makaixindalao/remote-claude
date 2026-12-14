package main

import (
	"cmp"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// tmux 里的 agy（扫 tmux 时认出来的，rcweb 起的也一样）：先认进程开着哪个会话，再看会话目录和会话库的最后几步。
//
//	哪个会话   agy 开着一个会话就拿着 presence/<id>.lock（也开着 conversations/<id>.db），看进程开着的文件就知道
//	          （macOS 问 lsof，几十毫秒，所以按进程记几秒）。还没说过话的没有会话，算空闲
//	开没开着   conversation_summaries 里的 status（CASCADE_RUN_STATUS_RUNNING …）
//	在干什么   最后一步还没完的：WAITING = 等你批准，工具调用 = 在跑它，别的 = 思考中
//	模型 / 权限 状态栏右边写着（auto · Gemini 4 Neon · xhigh）；--dangerously-skip-permissions 起的状态栏上照样写 auto，看命令行

// agyHeld：进程 → 它开着的会话 ID（和什么时候看的）
type agyHeld struct {
	mu sync.Mutex
	m  map[int]agyHeldEntry
}

type agyHeldEntry struct {
	id string
	at time.Time
}

var agyHolds = agyHeld{m: map[int]agyHeldEntry{}}

const agyHeldTTL = 4 * time.Second

// agyConvOf：进程 pid 开着的会话 ID；还没有（没说过话）是空串。看它拿着的 presence/<id>.lock（一直拿着），
// 没有的话看开着的会话库（agy 只在读写的那一下开着库，主会话空闲时不开）
func (s *Server) agyConvOf(pid int) string {
	agyHolds.mu.Lock()
	e, ok := agyHolds.m[pid]
	agyHolds.mu.Unlock()
	if ok && time.Since(e.at) < agyHeldTTL {
		return e.id
	}
	presence := filepath.Join(s.cfg.AgyDir, "presence") + "/"
	conv := s.agyConvDir() + "/"
	files := procFiles(pid, func(p string) bool {
		return (strings.HasPrefix(p, presence) && strings.HasSuffix(p, ".lock")) || (strings.HasPrefix(p, conv) && strings.HasSuffix(p, ".db"))
	})
	e = agyHeldEntry{at: time.Now()}
	for _, f := range files { // 锁优先：会话库在退出、换会话的时候可能还开着上一个
		if strings.HasPrefix(f, presence) {
			e.id = strings.TrimSuffix(filepath.Base(f), ".lock")
			break
		}
	}
	if e.id == "" {
		for _, f := range files {
			if strings.HasPrefix(f, conv) {
				e.id = strings.TrimSuffix(filepath.Base(f), ".db")
				break
			}
		}
	}
	if !sessionIDRe.MatchString(e.id) {
		e.id = ""
	}
	agyHolds.mu.Lock()
	agyHolds.m[pid] = e
	for p, old := range agyHolds.m {
		if time.Since(old.at) > time.Minute {
			delete(agyHolds.m, p)
		}
	}
	agyHolds.mu.Unlock()
	return e.id
}

// agyTail：会话库的最后 n 步，按步骤号从小到大
func agyTail(path string, n int) []agyStep {
	var out []agyStep
	_ = agyQuery(path, "SELECT idx, step_type, status, step_payload FROM steps ORDER BY idx DESC LIMIT ?", []any{n},
		func(r *sql.Rows) error {
			var st agyStep
			var payload []byte
			if err := r.Scan(&st.idx, &st.typ, &st.status, &payload); err != nil {
				return err
			}
			st.pb = pbParse(payload)
			out = append(out, st)
			return nil
		})
	slices.Reverse(out)
	return out
}

// agyWaitingFor：等批准的那一步在等什么（requested_interaction 里的 permission：action + target）
func agyWaitingFor(st agyStep) string {
	in := st.pb.msg(pbStepInteraction)
	perm := in.msg(21).msg(1) // permission（PermissionInteractionSpec）.resource（1 action、2 target）
	action, target := perm.str(1), perm.str(2)
	switch {
	case action == "command" && target != "":
		return oneLine("批准运行 "+target, 120)
	case action != "" && target != "":
		return oneLine("批准 "+action+" "+target, 120)
	case in.has(22):
		return "有问题要你回答"
	}
	if _, name, _ := agyCall(st); name != "" {
		return "批准 " + name
	}
	return "权限确认"
}

// probeAgy：tmux 会话 t 里那个 agy（进程 pid）现在的样子。prev 是上一遍记的
func (s *Server) probeAgy(pid int, t *TmuxSession, prev agentState) agentProbe {
	p := agentProbe{Health: &AgentHealth{Level: "ok"}}
	p.scanInfo = scanInfo{Agent: agentAgy, Pid: pid, Status: "idle"}
	h := p.Health
	// 状态栏：模型、effort、权限模式。网页上刚切的（3 秒内）比它新，先留着（见 statusStore.scanned）；
	// 刚起来那几秒状态栏还没画全（见 agyWarmup），不看
	warm := procStartMs(pid) == 0 || time.Since(time.UnixMilli(procStartMs(pid))) > agyWarmup
	tasks := false // 状态栏上写着有后台任务 / 子代理在跑
	if pane, err := s.capturePane(t.Name); err == nil && warm {
		if lines := paneLines(pane); len(lines) > 0 {
			tasks = agyTasksRe.MatchString(lines[len(lines)-1]) || agySubsRe.MatchString(lines[len(lines)-1])
		}
		if mode, model, effort, ok := agyFooter(pane); ok {
			if m, _, ok := s.agyResolve(model); ok {
				model = m.Slug
			}
			p.Model, p.Effort, p.Mode = model, effort, mode
			p.SettingsAt = time.Now().Add(-3 * time.Second).UnixMilli()
			h.Model = strings.TrimSpace(model + " " + effort)
			if mm, _, ok := s.agyResolve(model); ok {
				h.Model = strings.TrimSpace(mm.Name + " " + effort)
			}
		}
	}
	if slices.Contains(procArgs(pid), "--dangerously-skip-permissions") {
		p.Mode = "bypassPermissions"
	}
	if id := s.agyConvOf(pid); id != "" {
		s.agyConvState(&p, id, agyLive{tasks: tasks, where: "终端里", pid: pid})
	}
	if p.Cwd == "" {
		p.Cwd, _ = procCwd(pid)
		p.Cwd = cmp.Or(p.Cwd, prev.Cwd)
	}
	p.finish(t)
	return p
}

// agyLive：会话库以外看得到的这个 agy 现在的样子
type agyLive struct {
	tasks bool   // 这一轮完了、后台还有任务在跑（TUI 状态栏上写着 / Orca 说在监视后台）
	where string // 要你批准时去哪儿处理：「终端里」/「 Orca 里」（跟在「在」后面）
	lead  string // Orca 说的主代理状态（working / blocked / waiting / done），以它为准；空的 = 看会话库
	pid   int    // 开着这个会话的 agy 进程；不知道是 0（Orca 的对话）。认子代理还在不在跑要用
}

// agyConvState：按会话库 id 填 p 的会话、状态（这一轮开没开着、在干什么、最后一句回复）
func (s *Server) agyConvState(p *agentProbe, id string, live agyLive) {
	if !sessionIDRe.MatchString(id) {
		return
	}
	sum, _ := s.agyLookup(id)
	path := s.agyDBPath(id)
	p.SessionID, p.Cwd, p.Transcript, p.Title = id, sum.cwd, path, sum.title
	tail := agyTail(path, 12)
	var r agyReader
	r.steps(tail)
	waiting, tool, doing := r.pending()
	running := agyRunning(sum.status)
	switch live.lead {
	case "working":
		running = true
	case "done":
		running, waiting = false, false
	}
	if r.last.pb != nil {
		p.turnAt = r.last.at()
	}
	// 子代理要批准什么的时候主会话自己是闲着的（在等它们）：看还在跑的子代理，有在等你的就是「等你」
	var kids []agyChild
	if live.lead != "done" {
		kids = s.agyLiveChildren(id, live.pid)
	}
	child, childWaits := agyChildWaiting(kids)
	switch {
	case waiting:
		p.Status = "waiting"
		p.Detail = "在" + live.where + "等你" + agyWaitingFor(r.last)
	case childWaits:
		p.Status = "waiting"
		who := agyChildName(child)
		if n := agyWaitingCount(kids); n > 1 {
			who = fmt.Sprintf("%d 个子代理（一个是%s）", n, strings.TrimPrefix(who, "子代理"))
			if child.sum.agent == "" {
				who = fmt.Sprintf("%d 个子代理", n)
			}
		}
		if w := agyWaitingFor(child.last); strings.HasPrefix(w, "批准") {
			p.Detail = oneLine("在"+live.where+"等你批准"+who+strings.TrimPrefix(w, "批准"), 160)
		} else {
			p.Detail = "在" + live.where + "等你处理" + who + "的请求"
		}
	case live.lead == "blocked":
		p.Status, p.Detail = "waiting", "在"+live.where+"等你批准"
	case live.lead == "waiting":
		p.Status, p.Detail = "waiting", "在"+live.where+"有问题等你回答"
	case running:
		p.Status = "busy"
		switch {
		case tool != "":
			p.Activity, p.Doing = "tool:"+tool, doing
		default:
			p.Activity, p.Doing = "thinking", "思考中"
		}
	case live.tasks || len(kids) > 0 || (live.lead == "" && r.last.pb != nil && !agyFinal(r.last.status) && r.last.status != 0):
		// 这一轮完了（输入框空着等你），转到后台的命令 / 子代理还在跑（跑完了 agy 会接着处理）：和 claude 的一样算「后台运行中」
		p.Status = "shell"
		p.Doing = doing
		if len(kids) > 0 {
			p.Doing = cmp.Or(doing, agyChildName(kids[0])+"在跑")
		}
	default:
		p.Status = "idle"
		p.Detail = agyLastReply(tail)
		if st, e := agyLastError(tail); e != "" {
			p.Status, p.Detail = "error", oneLine(e, 180)
			p.fail = &codexFailure{msg: e, at: st.at(), worked: agyTurnWorked(tail)}
		}
	}
}

// agyLastReply：最后一句回复（空闲时列表里显示的那句）
func agyLastReply(tail []agyStep) string {
	for i := len(tail) - 1; i >= 0; i-- {
		st := tail[i]
		if st.typ == agyStepUser {
			return ""
		}
		if st.typ == agyStepPlanner {
			pl := st.pb.msg(pbStepPlanner)
			if t := strings.TrimSpace(cmp.Or(pl.str(pbPlanModified), pl.str(pbPlanResponse))); t != "" {
				return oneLine(t, 180)
			}
		}
	}
	return ""
}

// agyLastError：这一轮是出错停下的（最后一步是报错）就是出错的原因
func agyLastError(tail []agyStep) (agyStep, string) {
	if len(tail) == 0 {
		return agyStep{}, ""
	}
	st := tail[len(tail)-1]
	if st.typ != agyStepError && !st.pb.has(pbStepErrMsg) {
		return agyStep{}, ""
	}
	return st, agyErrorText(st) // agy 自己重试着的不算（should_show_user 没设）
}

// agyTurnWorked：出错收尾的这一轮里，出错之前跑完过工具、说完过话（自动续接看它：接上过就从第 1 次数）
func agyTurnWorked(tail []agyStep) bool {
	for i := len(tail) - 2; i >= 0; i-- {
		st := tail[i]
		switch {
		case st.typ == agyStepUser:
			return false
		case st.status != agyStDone:
		case st.typ == agyStepGeneric, st.typ == agyStepPlanner && (st.pb.msg(pbStepPlanner).str(pbPlanResponse) != "" || st.pb.msg(pbStepPlanner).str(pbPlanModified) != ""):
			return true
		default:
			if _, name, _ := agyCall(st); name != "" {
				return true
			}
		}
	}
	return false
}
