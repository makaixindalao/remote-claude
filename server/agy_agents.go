package main

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// agy 的子代理和后台命令（对话页上「后台在跑的」那一栏、点开看子代理的过程、状态里的「子代理在等你批准」）。
//
//	子代理   invoke_subagent 派出去的，各有自己的会话库；conversation_summaries 里 parent_conversation_id 指着派它的会话，
//	         status 是 RUNNING 就是还在跑。派它那一步的结果里有它的会话 ID（agy.go 的 agyReader.noteSubagent），
//	         对得上就知道是哪次调用派的（工具卡片里点开看过程靠这个）、它的 Role
//	         要批准什么的时候它自己那个库的最后一步是 WAITING（和主会话一样），TUI 上是输入框上面的一张卡（chat_agy.go 的 parseAgySubCard）
//	后台命令 run_command 等不完转到后台的，那一步带着 task_details、一直 RUNNING，跑完改成 DONE（agyReader.noteBackground）
//
// agy 进程被杀掉时子代理的 RUNNING 不会改回来（之后 --resume 接着这个会话，那几个还挂着 RUNNING），所以知道是哪个进程的
// （tmux 里的）还得是这个进程起来以后动过的库才算；不知道进程的（Orca 的对话，底下是 agy acp）看库一刻钟内动没动过
// （在等批准的不算）。agy 只在读写的那一下开着会话库，看不出谁开着

// agyWaitStale：不知道进程时，在等你批准的子代理过了这么久还没人管就不算了（agy 被杀掉时它一直停在 WAITING）
const agyWaitStale = 24 * time.Hour

// agyChild：一个还在跑的子代理
type agyChild struct {
	sum   agySummary
	role  string // subagents/<id>.json 里的 role（对话页 / 列表优先显示）
	path  string
	last  agyStep // 它的库里正在等批准的那一步（或最后一步）：WAITING = 在等你批准
	step  string  // 最近在干嘛，一句话
	mtime int64
}

func (c agyChild) waiting() bool { return c.last.pb != nil && c.last.status == agyStWaiting }

type agySubMeta struct {
	ID     string
	Type   string
	Role   string
	Killed bool
}

// agySubagentMeta：读 <AgyDir>/brain/<parent>/.system_generated/subagents/*.json。
// agy 派出子代理时立刻落盘（比 conversation_summaries.db 更新更快），带角色名、类型和是否已被 kill
func (s *Server) agySubagentMeta(parentID string) map[string]agySubMeta {
	if s == nil || s.cfg == nil || s.cfg.AgyDir == "" || !sessionIDRe.MatchString(parentID) {
		return nil
	}
	dir := filepath.Join(s.cfg.AgyDir, "brain", parentID, ".system_generated", "subagents")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return nil
	}
	out := make(map[string]agySubMeta, len(entries))
	for _, de := range entries {
		name := de.Name()
		if de.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var doc struct {
			ConversationID string `json:"conversationId"`
			Descriptor     struct {
				TypeName string `json:"typeName"`
				Role     string `json:"role"`
			} `json:"subagentDescriptor"`
			State string `json:"state"`
		}
		if json.Unmarshal(data, &doc) != nil {
			continue
		}
		cid := strings.ToLower(strings.TrimSpace(cmp.Or(doc.ConversationID, strings.TrimSuffix(name, ".json"))))
		if !sessionIDRe.MatchString(cid) {
			continue
		}
		st := strings.ToUpper(doc.State)
		out[cid] = agySubMeta{
			ID:     cid,
			Type:   strings.TrimSpace(doc.Descriptor.TypeName),
			Role:   strings.TrimSpace(doc.Descriptor.Role),
			Killed: strings.Contains(st, "KILLED") || strings.Contains(st, "TERMINATED") || strings.Contains(st, "DEAD"),
		}
	}
	return out
}

// agyTailCache：已停下来的子代理会话库内容不再变，缓存最后几步避免每两秒重复打开 SQLite。
// 最近 2 秒内改动过的库不缓存，避免粗粒度文件系统 mtime 吞掉同一秒内的新步骤
type agyTailEntry struct {
	stamp string
	tail  []agyStep
	at    time.Time
}

var agyTailCache = struct {
	mu sync.Mutex
	m  map[string]agyTailEntry
}{m: map[string]agyTailEntry{}}

func agyTailCached(path string, n int, mtime int64) []agyStep {
	fresh := mtime > 0 && time.Since(time.UnixMilli(mtime)) < 2*time.Second
	if !fresh {
		stamp := agyStamp(path)
		agyTailCache.mu.Lock()
		if e, ok := agyTailCache.m[path]; ok && e.stamp == stamp {
			agyTailCache.mu.Unlock()
			return e.tail
		}
		agyTailCache.mu.Unlock()
		tail := agyTail(path, n)
		agyTailCache.mu.Lock()
		if len(agyTailCache.m) > 256 {
			now := time.Now()
			for k, v := range agyTailCache.m {
				if now.Sub(v.at) > 5*time.Minute {
					delete(agyTailCache.m, k)
				}
			}
		}
		agyTailCache.m[path] = agyTailEntry{stamp: stamp, tail: tail, at: time.Now()}
		agyTailCache.mu.Unlock()
		return tail
	}
	return agyTail(path, n)
}

// agyChildren：会话 id 派出去的子代理（会话目录里记着的全部，不管还跑不跑），按会话 ID
func (s *Server) agyChildren(id string) []agySummary {
	ix := &s.agy
	ix.mu.Lock()
	defer ix.mu.Unlock()
	s.agyRefreshLocked()
	var out []agySummary
	for _, sum := range ix.all {
		if sum.parent == id {
			out = append(out, sum)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

// agyLiveChildren：会话 id 派出去、还在跑的子代理。pid 是开着这个会话的 agy 进程（不知道是 0）。
// 注意：新版 agy 里子代理在 conversation_summaries.db 中的 status 经常一直写 CASCADE_RUN_STATUS_IDLE，
// 不能只看 sum.status，还要看子代理自己的会话库里是否有未完成步骤（WAITING / GENERATING / RUNNING）或一轮中途刚跑完工具
func (s *Server) agyLiveChildren(id string, pid int) []agyChild {
	if !sessionIDRe.MatchString(id) {
		return nil
	}
	var since int64 // agy 进程什么时候起来的（毫秒）
	if pid > 0 {
		since = procStartMs(pid)
	}
	cands := map[string]agySummary{}
	for _, sum := range s.agyChildren(id) {
		cands[sum.id] = sum
	}
	meta := s.agySubagentMeta(id)
	for cid, m := range meta {
		if sum, ok := cands[cid]; ok {
			if m.Killed {
				sum.killed = true
			}
			if sum.agent == "" && m.Type != "" {
				sum.agent = m.Type
			}
			cands[cid] = sum
		} else {
			cands[cid] = agySummary{id: cid, parent: id, agent: m.Type, killed: m.Killed}
		}
	}
	ids := make([]string, 0, len(cands))
	for cid := range cands {
		ids = append(ids, cid)
	}
	sort.Strings(ids)
	var out []agyChild
	for _, cid := range ids {
		sum := cands[cid]
		if sum.killed {
			continue
		}
		path := s.agyDBPath(cid)
		mtime := agyDBMtime(path)
		if mtime == 0 {
			continue // 库没了
		}
		if since > 0 && mtime < since-2000 {
			continue // 这个 agy 起来以后就没动过：上一个 agy 派的，进程没了状态没改回来
		}
		idle := time.Since(time.UnixMilli(mtime))
		if since == 0 && idle > agyWaitStale {
			continue
		}
		tail := agyTailCached(path, 12, mtime)
		live, waitStep := agyChildIsLive(sum, tail, mtime, since)
		if !live {
			continue
		}
		c := agyChild{sum: sum, role: meta[cid].Role, path: path, mtime: mtime}
		if waitStep != nil {
			c.last = *waitStep
		} else if len(tail) > 0 {
			c.last = tail[len(tail)-1]
		}
		c.step = agyChildStep(tail)
		out = append(out, c)
	}
	return out
}

// agyChildIsLive：判断一个子代理此刻是否还在跑或等批准。
// 满足以下任一即视为活跃：
//  1. 会话库末尾有 WAITING 步骤（等批准）
//  2. 会话库末尾有未完成步骤（GENERATING / RUNNING / PENDING，且非陈旧进程遗留）
//  3. conversation_summaries.status 标着 RUNNING（且未超过 stale）
//  4. 末尾最后一步处于一轮中途（刚跑完工具 / 刚收到派活消息 / 瞬时重试错误，且 3 分钟内有写入）
func agyChildIsLive(sum agySummary, tail []agyStep, mtime, since int64) (live bool, waitStep *agyStep) {
	idle := time.Since(time.UnixMilli(mtime))
	stepFromLive := func(st agyStep) bool {
		if since > 0 {
			return st.at() == 0 || st.at() >= since-2000
		}
		return idle < agentStale
	}
	var activeStep, lastNonQueued *agyStep
	for i := len(tail) - 1; i >= 0; i-- {
		st := tail[i]
		if st.status != agyStQueued && lastNonQueued == nil {
			s := st
			lastNonQueued = &s
		}
		if agyFinal(st.status) || st.status == 0 || st.status == agyStQueued {
			continue
		}
		if st.status == agyStWaiting {
			if since > 0 && st.at() > 0 && st.at() < since-2000 {
				continue
			}
			if since == 0 && idle > agyWaitStale {
				continue
			}
			if waitStep == nil {
				s := st
				waitStep = &s
			}
			continue
		}
		if !stepFromLive(st) {
			continue
		}
		if activeStep == nil {
			s := st
			activeStep = &s
		}
	}
	if waitStep != nil {
		return true, waitStep
	}
	if activeStep != nil {
		return true, nil
	}
	if agyRunning(sum.status) && (since > 0 || idle < agentStale) {
		return true, nil
	}
	if lastNonQueued != nil && idle < 3*time.Minute && stepFromLive(*lastNonQueued) && agyMidTurnStep(*lastNonQueued) {
		return true, nil
	}
	return false, nil
}

// agyChildStep：子代理最近在干嘛 —— 优先显示在等批准什么、正在跑的工具/思考内容，其次最近一次工具调用或回复
func agyChildStep(tail []agyStep) string {
	for i := len(tail) - 1; i >= 0; i-- {
		if tail[i].status == agyStWaiting {
			return "等你" + agyWaitingFor(tail[i])
		}
	}
	for i := len(tail) - 1; i >= 0; i-- {
		st := tail[i]
		if agyFinal(st.status) || st.status == 0 || st.status == agyStQueued {
			continue
		}
		if _, name, args := agyCall(st); name != "" {
			n, input := agyTool(name, args)
			if hint := inputHint(input); hint != "" {
				return n + " · " + hint
			}
			return n
		}
		if st.typ == agyStepCheckpoint {
			return "正在压缩上下文"
		}
		if st.typ == agyStepPlanner || st.pb.has(pbStepPlanner) {
			p := st.pb.msg(pbStepPlanner)
			if t := strings.TrimSpace(cmp.Or(p.str(pbPlanModified), p.str(pbPlanResponse), p.str(pbPlanThinking))); t != "" {
				return oneLine(t, 120)
			}
			return "思考中"
		}
	}
	for i := len(tail) - 1; i >= 0; i-- {
		st := tail[i]
		if _, name, args := agyCall(st); name != "" {
			n, input := agyTool(name, args)
			if hint := inputHint(input); hint != "" {
				return n + " · " + hint
			}
			return n
		}
		if st.typ == agyStepPlanner {
			p := st.pb.msg(pbStepPlanner)
			if t := strings.TrimSpace(cmp.Or(p.str(pbPlanModified), p.str(pbPlanResponse))); t != "" {
				return oneLine(t, 120)
			}
		}
	}
	return ""
}

// agyTasks：对话页上「后台在跑的」：还在跑的子代理和转到后台的命令。r 是跟着主会话读到现在的（谁派的、后台命令）
func (s *Server) agyTasks(r *agyReader, id string, pid int) []Subagent {
	out := []Subagent{}
	byConv := map[string]*agySub{}
	for _, sub := range r.subs {
		for _, c := range sub.convs {
			byConv[c] = sub
		}
	}
	for _, c := range s.agyLiveChildren(id, pid) {
		a := Subagent{ToolUseID: "agy:" + c.sum.id, AgentID: c.sum.id, Type: c.sum.agent, Description: cmp.Or(c.role, c.sum.title),
			Background: true, Step: c.step, UpdatedAt: c.mtime}
		if sub := byConv[c.sum.id]; sub != nil {
			a.ToolUseID, a.Description, a.StartedAt = sub.call, cmp.Or(sub.role, a.Description), sub.at
			a.Type = cmp.Or(sub.typ, a.Type)
		}
		if a.StartedAt == 0 {
			a.StartedAt = agyFirstAt(c.path)
		}
		out = append(out, a)
	}
	var since int64
	if pid > 0 {
		since = procStartMs(pid)
	}
	idx := make([]int, 0, len(r.bg))
	for i, b := range r.bg {
		if since > 0 && b.at > 0 && b.at < since-2000 {
			continue // 上一个 agy 起的：进程没了，那一步一直是 RUNNING
		}
		idx = append(idx, i)
	}
	slices.Sort(idx)
	for _, i := range idx {
		b := r.bg[i]
		out = append(out, Subagent{Kind: "shell", ToolUseID: b.call, AgentID: b.task, Description: b.title, Step: oneLine(b.command, 120),
			Background: true, StartedAt: b.at})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartedAt < out[j].StartedAt })
	return out
}

// agyFirstAt：会话库第一步的时间（毫秒）
func agyFirstAt(path string) int64 {
	var at int64
	_ = agyQuery(path, "SELECT idx, step_type, status, step_payload FROM steps ORDER BY idx LIMIT 1", nil, func(r *sql.Rows) error {
		var st agyStep
		var payload []byte
		if err := r.Scan(&st.idx, &st.typ, &st.status, &payload); err != nil {
			return err
		}
		st.pb = pbParse(payload)
		at = st.at()
		return nil
	})
	return at
}

// agySubagentOf：主会话库里 tool_use id 是 call 的那次 invoke_subagent 派出去的子代理（第一个）。
// 「agy:<会话 ID>」是对话页上那一栏给的（派它的那次不在这个会话里，直接是子代理的会话 ID）
func agySubagentOf(parentDB, call string) string {
	if id, ok := strings.CutPrefix(call, "agy:"); ok {
		return strings.ToLower(id)
	}
	if call == "" {
		return ""
	}
	child := ""
	// 只取 payload 里有这个 id 的几步（会话库可能有几十 MB）
	_ = agyQuery(parentDB, "SELECT idx, step_type, status, step_payload FROM steps WHERE instr(step_payload, CAST(? AS BLOB)) > 0 ORDER BY idx",
		[]any{call}, func(r *sql.Rows) error {
			var st agyStep
			var payload []byte
			if err := r.Scan(&st.idx, &st.typ, &st.status, &payload); err != nil {
				return err
			}
			st.pb = pbParse(payload)
			id, name, args := agyCall(st)
			if child != "" || id != call || name != "invoke_subagent" || !agyFinal(st.status) {
				return nil
			}
			var rd agyReader
			text, _ := agyResult(st)
			rd.noteSubagent(st, id, args, text)
			if sub := rd.subs[id]; sub != nil && len(sub.convs) > 0 {
				child = sub.convs[0]
			}
			return nil
		})
	return child
}

// writeAgyAgent：agy 的子代理的过程（它自己的会话库），和 writeAgent 一样分页、取工具全文
func (s *Server) writeAgyAgent(w http.ResponseWriter, r *http.Request, parentDB, cwd string) {
	q := r.URL.Query()
	id := strings.ToLower(subagentParam(q))
	if id == "" {
		id = agySubagentOf(parentDB, q.Get("tool"))
	}
	if !sessionIDRe.MatchString(id) {
		writeErr(w, http.StatusNotFound, "找不到这个子代理的记录")
		return
	}
	path := s.agyDBPath(id)
	if !isFile(path) {
		writeErr(w, http.StatusNotFound, "这个子代理的会话库不在了")
		return
	}
	entries, _, err := readAgyEntries(path, sessionLimit)
	if err != nil {
		writeErr(w, http.StatusNotFound, "读不了这个子代理的记录")
		return
	}
	if q.Get("ids") != "" {
		tools := findTools(entries, toolIDs(r))
		s.anchorTools(tools, cwd)
		writeJSON(w, map[string]any{"tools": tools})
		return
	}
	before, limit := pageParams(r)
	writeJSON(w, map[string]any{"agentId": id, "page": pageOf(entries, 0, before, limit)})
}

// agyChildWaiting：还在跑的子代理里，在等你批准的那个（第一个）
func agyChildWaiting(kids []agyChild) (agyChild, bool) {
	for _, c := range kids {
		if c.waiting() {
			return c, true
		}
	}
	return agyChild{}, false
}

// agyWaitingCount：在等你批准的子代理有几个（终端里一次只摆一张卡，批完一个出下一个）
func agyWaitingCount(kids []agyChild) int {
	n := 0
	for _, c := range kids {
		if c.waiting() {
			n++
		}
	}
	return n
}

// agyChildName：页面上怎么称呼这个子代理：子代理（self）
func agyChildName(c agyChild) string {
	if c.sum.agent != "" {
		return "子代理（" + c.sum.agent + "）"
	}
	return "子代理"
}
