package main

import (
	"bufio"
	"cmp"
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// tmux 里的 agy（扫 tmux 时认出来的，rcweb 起的也一样）：先认进程开着哪个会话，再看会话目录和会话库的最后几步。
//
//	哪个会话   agy 开着一个会话就拿着 presence/<id>.lock，看进程开着的文件就知道（macOS 问 lsof，几十毫秒，所以按进程记几秒）。
//	          也有拿不着的：打开会话时别的 agy 正开着它，之后那个退了它也不补拿。这种看它自己的日志（agyOwnLog）、
//	          开着的会话库（只在读写那一下开着），都没有就还是上一遍认出来的。还没说过话的没有会话，算空闲
//	开没开着   conversation_summaries 里的 status（CASCADE_RUN_STATUS_RUNNING …）
//	在干什么   最后一步还没完的：WAITING = 等你批准，工具调用 = 在跑它，别的 = 思考中
//	模型 / 权限 状态栏右边写着（auto · Gemini 4 Neon · xhigh）；--dangerously-skip-permissions 起的状态栏上照样写 auto，看命令行

// agyHeld：进程 → 它开着的会话 ID（和什么时候看的）
type agyHeld struct {
	mu sync.Mutex
	m  map[int]agyHeldEntry
}

type agyHeldEntry struct {
	id  string
	at  time.Time
	log agyLog // 没拿着锁的才去找
}

// agyLog：进程自己的那份日志，和上次读它读到的
type agyLog struct {
	path, id string
	size     int64
	mtime    time.Time
}

var agyHolds = agyHeld{m: map[int]agyHeldEntry{}}

const agyHeldTTL = 4 * time.Second

// agyConvOf：进程 pid 开着的会话 ID；还没有（没说过话）、认不出来是空串。先看它拿着的 presence/<id>.lock；
// 没拿着的看它自己的日志里最后切到了哪个会话；日志也说不准，再看开着的会话库
func (s *Server) agyConvOf(pid int) string {
	agyHolds.mu.Lock()
	e, ok := agyHolds.m[pid]
	agyHolds.mu.Unlock()
	if ok && time.Since(e.at) < agyHeldTTL {
		return e.id
	}
	sep := string(filepath.Separator)
	presence := filepath.Join(s.cfg.AgyDir, "presence") + sep
	conv := s.agyConvDir() + sep
	files := procFiles(pid, []string{filepath.Clean(presence), filepath.Clean(conv)}, func(p string) bool {
		return (strings.HasPrefix(p, presence) && strings.HasSuffix(p, ".lock")) || (strings.HasPrefix(p, conv) && strings.HasSuffix(p, ".db"))
	})
	e = agyHeldEntry{at: time.Now(), log: e.log}
	var dbs []string
	for _, f := range files { // 锁优先：会话库在退出、换会话的时候可能还开着上一个
		if strings.HasPrefix(f, presence) {
			e.id = strings.TrimSuffix(filepath.Base(f), ".lock")
			break
		}
		// 子代理的会话库也是这个进程开着的，不是它在显示的
		id := strings.TrimSuffix(filepath.Base(f), ".db")
		if sum, _ := s.agyLookup(id); sum.parent == "" && !slices.Contains(dbs, id) {
			dbs = append(dbs, id)
		}
	}
	if e.id == "" {
		e.log = s.agyOwnLog(pid, e.log)
		e.id = e.log.id
	}
	if e.id == "" && len(dbs) == 1 { // 一次开着好几个（/resume 的列表在读）：不知道是哪个，不猜
		e.id = dbs[0]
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

// agyOwnLog：进程 pid 自己的日志（它的标准输出，log/cli-<时间>.log）里最后切到了哪个会话。l 是上次的，没再写过就不重读。
// 开着的不只自己那份：它盯着整个目录，别的 agy 新开的日志也开着，所以每份都要对进程号
func (s *Server) agyOwnLog(pid int, l agyLog) agyLog {
	files := []string{l.path}
	if l.path == "" {
		dir := filepath.Join(s.cfg.AgyDir, "log")
		files = procFiles(pid, []string{dir}, func(p string) bool {
			return filepath.Dir(p) == dir && strings.HasSuffix(p, ".log")
		})
		slices.Sort(files)
		files = slices.Compact(files)
	}
	for _, f := range files {
		fi, err := os.Stat(f)
		if err != nil {
			continue
		}
		if l.path == f && l.size == fi.Size() && l.mtime.Equal(fi.ModTime()) {
			return l
		}
		if id, ours := readAgyLog(f, pid); ours {
			return agyLog{path: f, id: id, size: fi.Size(), mtime: fi.ModTime()}
		}
	}
	return agyLog{}
}

var (
	agyLogLineRe = regexp.MustCompile(`^[IWEF](\d{4} \d\d:\d\d:\d\d\.\d{6})\s+\d+ [^\s\]]+\] (.*?)\s*$`)
	agyLogPidRe  = regexp.MustCompile(`^Starting language server process with pid (\d+)$`)
	agyLogConvRe = regexp.MustCompile(`^Streaming conversation ([0-9a-fA-F-]{36})$`)
)

// readAgyLog：日志里最后切到的会话（还没有是空串）；ours = 这份日志是进程 pid 一个人写的。
//
// 日志按启动的那一秒起名，同一秒起来的几个 agy（机器重启后终端一起恢复）写的是同一份，还各写各的位置、互相盖掉，
// 照着认会把别人的会话当成它的。看得出来：进程号不是它，或者时间倒着走（一个进程写的最多差零点几秒）
func readAgyLog(path string, pid int) (id string, ours bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	var last time.Time
	rd := bufio.NewReader(f)
	for {
		line, err := rd.ReadBytes('\n')
		if err != nil { // 最后半行还没写完，下次再看
			if !ours {
				id = ""
			}
			return id, ours
		}
		m := agyLogLineRe.FindSubmatch(line)
		if m == nil {
			continue
		}
		if at, err := time.Parse("0102 15:04:05.000000", string(m[1])); err == nil {
			newYear := last.Month() == time.December && at.Month() == time.January // 日志里不写年份
			first := last.IsZero()                                                 // 没有年份的解析成公元 0 年，比零值还早
			if !first && !newYear && at.Before(last.Add(-2*time.Second)) {
				return "", false
			}
			if first || newYear || at.After(last) {
				last = at
			}
		}
		if p := agyLogPidRe.FindSubmatch(m[2]); p != nil {
			if string(p[1]) != strconv.Itoa(pid) {
				return "", false
			}
			ours = true
		} else if c := agyLogConvRe.FindSubmatch(m[2]); c != nil {
			id = string(c[1])
		}
	}
}

// agyTail：会话库的最后 n 步，按步骤号从小到大
func agyTail(path string, n int) []agyStep {
	var out []agyStep
	_ = agyQuery(path, "SELECT idx, step_type, status, step_payload, metadata FROM steps ORDER BY idx DESC LIMIT ?", []any{n},
		func(r *sql.Rows) error {
			var st agyStep
			var payload, meta []byte
			if err := r.Scan(&st.idx, &st.typ, &st.status, &payload, &meta); err != nil {
				return err
			}
			st.pb = pbParse(payload)
			if !st.pb.has(pbStepMeta) && len(meta) > 0 {
				st.pb[pbStepMeta] = []pbVal{{b: meta}}
			}
			out = append(out, st)
			return nil
		})
	slices.Reverse(out)
	return out
}

// agyDBMtime：会话库主文件与 -wal 中最新的修改时间（毫秒），不存在为 0
func agyDBMtime(path string) int64 {
	var mt int64
	for _, p := range []string{path, path + "-wal"} {
		if fi, err := os.Stat(p); err == nil {
			mt = max(mt, fi.ModTime().UnixMilli())
		}
	}
	return mt
}

// agyMidTurnStep：当会话目录 status 滞后/停在 IDLE 且没有 TUI / Orca 明确结论时，
// 判断最近一步是否明显处于一轮中途（刚收到用户消息/工具结果/后台唤醒/瞬时重试错误，模型还没写出下一段回复）
func agyMidTurnStep(st agyStep) bool {
	if st.pb == nil {
		return false
	}
	switch {
	case st.typ == agyStepError || st.pb.has(pbStepErrMsg):
		// agy 自己重试着的瞬时错误（should_show_user 未设）：还没停下
		return agyErrorText(st) == ""
	case st.typ == agyStepUser || st.pb.has(pbStepUser):
		return st.status == agyStDone
	case st.typ == agyStepSystem || st.pb.has(pbStepSystem):
		return st.status == agyStDone
	case st.typ == agyStepPlanner || st.pb.has(pbStepPlanner):
		if st.status != agyStDone {
			return false
		}
		pl := st.pb.msg(pbStepPlanner)
		// 只有思考/准备调工具、没有面向用户的回复文本：下一刻会写工具步
		return strings.TrimSpace(cmp.Or(pl.str(pbPlanModified), pl.str(pbPlanResponse))) == ""
	default:
		// 刚跑完一个工具（DONE，非取消/出错/打断），模型正在基于工具结果思考下一步
		if st.status != agyStDone {
			return false
		}
		_, name, _ := agyCall(st)
		return name != ""
	}
}

// agyStepDoing：从某个未完成步骤提取工具名与「正在做什么」描述
func agyStepDoing(st agyStep) (tool, doing string) {
	_, name, args := agyCall(st)
	if name == "" {
		return "", ""
	}
	n, input := agyTool(name, args)
	return n, agyDoing(n, input, st.meta().str(pbMetaSummary))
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
	tasks, paneBusy, paneIdle := false, false, false // 状态栏上写着有后台任务/子代理、esc to cancel、? for shortcuts
	if pane, err := s.capturePane(t.Name); err == nil {
		pt, ps, pb, pi := agyPaneState(pane)
		if warm {
			tasks, paneBusy, paneIdle = pt || ps, pb, pi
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
		} else {
			paneBusy = pb
		}
	}
	if slices.Contains(procArgs(pid), "--dangerously-skip-permissions") {
		p.Mode = "bypassPermissions"
	}
	id := s.agyConvOf(pid)
	if id == "" && prev.Pid == pid && normAgent(prev.Agent) == agentAgy {
		id = prev.SessionID // 还是那个进程，只是这一下没认出来：agy 有了会话就不会再回到没有（/clear 也是当场换个新的）
	}
	if id != "" {
		s.agyConvState(&p, id, agyLive{tasks: tasks, paneBusy: paneBusy, paneIdle: paneIdle, where: "终端里", pid: pid})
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
	tasks    bool   // 这一轮完了、后台还有任务在跑（TUI 状态栏上写着 / Orca 说在监视后台）
	paneBusy bool   // TUI 状态栏左下写着 esc to cancel（且不是只有子代理在跑）：主对话正在跑
	paneIdle bool   // TUI 状态栏左下写着 ? for shortcuts：TUI 明确闲着
	where    string // 要你批准时去哪儿处理：「终端里」/「 Orca 里」（跟在「在」后面）
	lead     string // Orca 说的主代理状态（working / blocked / waiting / done），以它为准；空的 = 看会话库
	pid      int    // 开着这个会话的 agy 进程；不知道是 0（Orca 的对话）。认子代理还在不在跑要用
}

// agyConvState：按会话库 id 填 p 的会话、状态（这一轮开没开着、在干什么、最后一句回复）
func (s *Server) agyConvState(p *agentProbe, id string, live agyLive) {
	if !sessionIDRe.MatchString(id) {
		return
	}
	sum, _ := s.agyLookup(id)
	path := s.agyDBPath(id)
	p.SessionID, p.Cwd, p.Transcript, p.Title = id, sum.cwd, path, sum.title
	tail := agyTail(path, 20)
	var r agyReader
	r.steps(tail)
	var procSince int64
	if live.pid > 0 {
		procSince = procStartMs(live.pid)
	}
	dbMtime := agyDBMtime(path)
	dbFresh := dbMtime > 0 && time.Since(time.UnixMilli(dbMtime)) < agentStale
	dbRecent := dbMtime > 0 && time.Since(time.UnixMilli(dbMtime)) < 2*time.Minute
	stepFromLive := func(st agyStep) bool {
		if procSince > 0 {
			return st.at() == 0 || st.at() >= procSince-2000
		}
		return dbFresh
	}
	// 扫整段 tail（不只是最后一步）：并行工具调用里前一个还在 WAITING/RUNNING、后一个先 DONE 了，也能准确认出
	var waitStep, activeStep, lastNonQueued *agyStep
	for i := len(tail) - 1; i >= 0; i-- {
		st := tail[i]
		if st.status != agyStQueued && lastNonQueued == nil {
			s := st
			lastNonQueued = &s
		}
		if agyFinal(st.status) || st.status == 0 || st.status == agyStQueued {
			continue
		}
		if !stepFromLive(st) {
			continue
		}
		if st.status == agyStWaiting {
			if waitStep == nil {
				s := st
				waitStep = &s
			}
			continue
		}
		// 带着 task_details 的是转到后台的命令（进 r.bg）；其余未完成步骤都是前台正在跑的（planner / checkpoint / 工具）
		if !st.pb.has(pbStepTask) && activeStep == nil {
			s := st
			activeStep = &s
		}
	}
	waiting := waitStep != nil
	tool, doing := "", ""
	if activeStep != nil {
		tool, doing = agyStepDoing(*activeStep)
	} else if waitStep != nil {
		tool, doing = agyStepDoing(*waitStep)
	}
	// 还在跑的后台命令（过滤掉上一个崩溃进程留下的）
	var liveBg []agyBg
	for _, b := range r.bg {
		if procSince > 0 && b.at > 0 && b.at < procSince-2000 {
			continue
		}
		if procSince == 0 && !dbFresh && !live.tasks {
			continue
		}
		liveBg = append(liveBg, b)
	}
	// 判断是否在跑：conversation_summaries 里的 status 在后台任务唤醒续跑后经常不改回 RUNNING，
	// 结合 TUI 的 esc to cancel、未完成前台步骤、以及刚写完工具结果/重试错误后的思考空档一起判断
	running := agyRunning(sum.status) || live.paneBusy
	if activeStep != nil {
		running = true
	} else if !running && live.lead == "" && !live.paneIdle && dbRecent && lastNonQueued != nil && stepFromLive(*lastNonQueued) && agyMidTurnStep(*lastNonQueued) {
		running = true
	}
	switch live.lead {
	case "working":
		running = true
	case "done":
		running, waiting = false, false
	}
	if r.last.pb != nil {
		p.turnAt = r.last.at()
	}
	if p.Health != nil && r.usage != nil && r.usage.TotalTokens > 0 {
		if win := agyContextWindow(cmp.Or(p.Model, p.Health.Model), r.usage.TotalTokens, r.peak); win > 0 {
			p.Health.Context = max(int(math.Round(float64(r.usage.TotalTokens)*100/float64(win))), 1)
		}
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
		p.Detail = "在" + live.where + "等你" + agyWaitingFor(*waitStep)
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
		case activeStep != nil && activeStep.typ == agyStepCheckpoint:
			p.Activity, p.Doing = "compacting", "正在压缩上下文"
		case tool != "":
			p.Activity, p.Doing = "tool:"+tool, doing
		default:
			p.Activity, p.Doing = "thinking", "思考中"
		}
	case live.tasks || len(kids) > 0 || (live.lead != "done" && len(liveBg) > 0):
		// 这一轮完了（输入框空着等你），转到后台的命令 / 子代理还在跑（跑完了 agy 会接着处理）：和 claude 的一样算「后台运行中」
		p.Status = "shell"
		p.Doing = doing
		if len(kids) > 0 {
			who := cmp.Or(kids[0].role, agyChildName(kids[0]))
			if len(kids) > 1 {
				p.Doing = cmp.Or(doing, fmt.Sprintf("%d 个子代理在跑（%s 等）", len(kids), who))
			} else {
				p.Doing = cmp.Or(doing, who+"在跑")
			}
		} else if len(liveBg) > 0 {
			b := liveBg[0]
			p.Doing = cmp.Or(doing, oneLine(cmp.Or(b.title, b.command), 100))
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
