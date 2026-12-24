package main

import (
	"cmp"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // 纯 Go 的 SQLite：agy 的会话记录是 SQLite，交叉编译四个平台也不用 cgo
)

// agy（Google 的 Antigravity CLI）的会话记录。和 claude / codex / grok 的 jsonl 不一样，是 SQLite + protobuf：
//
//	<AgyDir>/conversations/<id>.db        一个会话一个库（WAL 模式，agy 开着时最新的几步在 -wal 里）。
//	                                      steps 表一行一步（idx 从 0 起），step_payload 是一整个 protobuf（gemini_coder.Step）
//	<AgyDir>/conversation_summaries.db    全部会话的目录：标题、工作区（file:// URI）、跑没跑着、父会话（子代理）、改动时间
//	<AgyDir>/presence/<id>.lock           agy 开着哪个会话就拿着哪把锁（tmux_agents.go 据此认进程对应的会话）
//
// 一步是原地更新的（工具调用先是 RUNNING，等批准时是 WAITING，跑完改成 DONE），不像 jsonl 只往后追加，
// 所以跟读时记着「从哪一步起还没读完」（agyReader）。模型的回复是一整段写进去的（不逐字），所以没有流式的碎片。
//
// protobuf 只认线格式（pbParse），用到的字段号写在下面的常量里。字段号是从 agy 二进制里带的描述符抽出来的
// （1.5.13 / 1.5.14，1.5.30 上又对了一遍、补了后台任务和报错的几项），名字照原样写在注释里，以后它改了格式好对照。
//
// 子代理（invoke_subagent）各是一个自己的会话库，conversation_summaries 里 parent_conversation_id 指着派它的会话；
// 派它那一步的结果里写着它的 conversationId。它交回来的话是主会话里的一条系统消息（event_type = agent_message）。
// 转到后台的命令那一步带着 task_details，一直是 RUNNING，跑完才改成 DONE（见 agy_agents.go）。

// ---- protobuf 线格式 ----

// pbMsg：一条 protobuf 消息按字段号拆开（不认 schema）。同一个字段出现多次（repeated）都按顺序留着
type pbMsg map[int][]pbVal

type pbVal struct {
	n uint64 // varint / 定长
	b []byte // 长度前缀的（字符串、嵌套消息、bytes）
}

func pbParse(b []byte) pbMsg {
	m := pbMsg{}
	for len(b) > 0 {
		tag, k := binary.Uvarint(b)
		if k <= 0 {
			return m
		}
		b = b[k:]
		num := int(tag >> 3)
		switch tag & 7 {
		case 0:
			v, k := binary.Uvarint(b)
			if k <= 0 {
				return m
			}
			m[num] = append(m[num], pbVal{n: v})
			b = b[k:]
		case 1:
			if len(b) < 8 {
				return m
			}
			m[num] = append(m[num], pbVal{n: binary.LittleEndian.Uint64(b)})
			b = b[8:]
		case 2:
			l, k := binary.Uvarint(b)
			if k <= 0 || l > uint64(len(b)-k) {
				return m
			}
			m[num] = append(m[num], pbVal{b: b[k : k+int(l)]})
			b = b[k+int(l):]
		case 5:
			if len(b) < 4 {
				return m
			}
			m[num] = append(m[num], pbVal{n: uint64(binary.LittleEndian.Uint32(b))})
			b = b[4:]
		default: // group（3 / 4）早就没人用了，碰到就是格式不对，后面的不要了
			return m
		}
	}
	return m
}

func (m pbMsg) last(n int) (pbVal, bool) {
	if v := m[n]; len(v) > 0 {
		return v[len(v)-1], true
	}
	return pbVal{}, false
}

func (m pbMsg) int(n int) int64 {
	v, _ := m.last(n)
	return int64(v.n)
}

func (m pbMsg) bool(n int) bool { return m.int(n) != 0 }

func (m pbMsg) str(n int) string {
	v, _ := m.last(n)
	return string(v.b)
}

func (m pbMsg) has(n int) bool { return len(m[n]) > 0 }

func (m pbMsg) msg(n int) pbMsg {
	v, _ := m.last(n)
	return pbParse(v.b)
}

func (m pbMsg) msgs(n int) []pbMsg {
	out := make([]pbMsg, 0, len(m[n]))
	for _, v := range m[n] {
		out = append(out, pbParse(v.b))
	}
	return out
}

// timeOf：google.protobuf.Timestamp（1 seconds、2 nanos）→ RFC3339；没有是空串
func (m pbMsg) timeOf(n int) string {
	if !m.has(n) {
		return ""
	}
	t := m.msg(n)
	if t.int(1) <= 0 {
		return ""
	}
	return time.Unix(t.int(1), t.int(2)).UTC().Format(time.RFC3339Nano)
}

// ---- 字段号 ----

const (
	// gemini_coder.Step
	pbStepType        = 1
	pbStepStatus      = 4
	pbStepMeta        = 5
	pbStepError       = 31  // exa.cortex_pb.CortexErrorDetails
	pbStepInteraction = 56  // requested_interaction：等你批准什么
	pbStepUser        = 19  // user_input
	pbStepPlanner     = 20  // planner_response
	pbStepGeneric     = 140 // generic：CLI 的工具调用都是这种（参数 + 结果）
	pbStepSystem      = 114 // system_message
	pbStepErrMsg      = 24  // error_message
	pbStepCheckpoint  = 30  // checkpoint：上下文压缩
	pbStepTask        = 148 // task_details（gemini_coder.TaskDetails）：这一步转到后台跑了（命令等不完就挪到后台）

	// exa.cortex_pb.CortexStepMetadata
	pbMetaCreated   = 1
	pbMetaToolCall  = 4  // exa.codeium_common_pb.ChatToolCall
	pbMetaUsage     = 9  // exa.codeium_common_pb.ModelUsageStats
	pbMetaCompleted = 8  // completed_at
	pbMetaInternal  = 26 // internal_metadata：1 是一串 status_transitions（1 status、2 什么时候）。created 是空的步骤（报错那种）拿最后一次当时间
	pbMetaSummary   = 30 // tool_summary：工具在干什么的一句话

	// gemini_coder.TaskDetails（1.5.30）
	pbTaskID      = 1 // <会话 ID>/task-<步骤号>：manage_task、完成通知里都用它
	pbTaskCommand = 4 // description：后台跑的那条命令
	pbTaskTitle   = 7 // title：toolSummary
	pbTaskBgAt    = 8 // moved_to_background_at

	// exa.cortex_pb.CortexStepErrorMessage
	pbErrMsgDetails = 3 // CortexErrorDetails
	pbErrMsgShow    = 5 // should_show_user：agy 自己重试着的（API error (attempt 1) …）不给人看，没设这一项

	// exa.codeium_common_pb.ChatToolCall
	pbCallID   = 1
	pbCallName = 2
	pbCallArgs = 3 // arguments_json

	// exa.cortex_pb.CortexStepUserInput
	pbUserQuery    = 1
	pbUserResponse = 2
	pbUserItems    = 3 // TextOrScopeItem：1 text
	pbUserImages   = 5 // ImageData
	pbUserMedia    = 9 // Media
	pbUserQueued   = 6 // is_queued_message：这一轮开着时发的，排着等这一轮完了才进去

	// exa.cortex_pb.CortexStepPlannerResponse
	pbPlanResponse = 1
	pbPlanThinking = 3
	pbPlanModified = 8

	// exa.cortex_pb.CortexStepGeneric：1 args（ArgsEntry：1 key、2 value）、2 result（GenericStepResult：1 result）
	pbGenericArgs   = 1
	pbGenericResult = 2

	// exa.cortex_pb.CortexErrorDetails
	pbErrUser  = 1
	pbErrShort = 2
	pbErrFull  = 3

	// exa.codeium_common_pb.ModelUsageStats
	pbUsageInput     = 2
	pbUsageOutput    = 3
	pbUsageCacheRead = 5
)

// exa.cortex_pb.CortexStepType 里用得到的
const (
	agyStepUser       = 14
	agyStepPlanner    = 15
	agyStepGeneric    = 132
	agyStepSystem     = 101
	agyStepError      = 17
	agyStepCheckpoint = 23
	agyStepEphemeral  = 90
)

// exa.cortex_pb.CortexStepStatus
const (
	agyStGenerating  = 8
	agyStQueued      = 11
	agyStPending     = 1
	agyStRunning     = 2
	agyStWaiting     = 9 // 等你批准（requested_interaction 里写着批什么）
	agyStDone        = 3
	agyStInvalid     = 4
	agyStCleared     = 5
	agyStCanceled    = 6
	agyStError       = 7
	agyStInterrupted = 12
)

// agyFinal：这一步不会再变了
func agyFinal(status int) bool {
	switch status {
	case agyStDone, agyStInvalid, agyStCleared, agyStCanceled, agyStError, agyStInterrupted:
		return true
	}
	return false
}

// ---- 读库 ----

// agyDSN：只读打开。agy 开着它（有 -wal）就照常加锁读，读得到 -wal 里最新的几步；
// 没有 -wal（agy 没开着它）用 immutable：不加锁、不在它的目录里留下 -wal / -shm 两个空文件
func agyDSN(path string) string {
	q := "mode=ro&_pragma=busy_timeout(2000)"
	if _, err := os.Stat(path + "-wal"); err != nil {
		q = "mode=ro&immutable=1"
	}
	return "file:" + strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path) + "?" + q
}

func agyQuery(path, query string, args []any, row func(*sql.Rows) error) error {
	if _, err := os.Stat(path); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", agyDSN(path))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// agyStep：steps 表里的一行
type agyStep struct {
	idx, typ, status int
	pb               pbMsg
}

// agySteps：从第 from 步起的全部步骤
func agySteps(path string, from int) ([]agyStep, error) {
	var out []agyStep
	err := agyQuery(path, "SELECT idx, step_type, status, step_payload, metadata FROM steps WHERE idx >= ? ORDER BY idx", []any{from},
		func(r *sql.Rows) error {
			var st agyStep
			var payload, meta []byte
			if err := r.Scan(&st.idx, &st.typ, &st.status, &payload, &meta); err != nil {
				return err
			}
			st.pb = pbParse(payload)
			if !st.pb.has(pbStepMeta) && len(meta) > 0 { // 老格式：元信息单独放一列
				st.pb[pbStepMeta] = []pbVal{{b: meta}}
			}
			out = append(out, st)
			return nil
		})
	return out, err
}

// agyStamp：库变没变（主文件和 -wal 的修改时间、大小）
func agyStamp(path string) string {
	stamp := ""
	for _, p := range []string{path, path + "-wal"} {
		if fi, err := os.Stat(p); err == nil {
			stamp += fmt.Sprintf("%d.%d;", fi.ModTime().UnixNano(), fi.Size())
		}
	}
	return stamp
}

// ---- 一步 → Entry ----

func (st agyStep) meta() pbMsg { return st.pb.msg(pbStepMeta) }

func (st agyStep) ts() string { return st.meta().timeOf(pbMetaCreated) }

// at：这一步什么时候的（毫秒）。created 是空的（报错那种步骤）拿最后一次改状态的时间；都没有是 0
func (st agyStep) at() int64 {
	meta := st.meta()
	if t := meta.msg(pbMetaCreated); t.int(1) > 0 {
		return t.int(1)*1000 + t.int(2)/1e6
	}
	if t := meta.msg(pbMetaCompleted); t.int(1) > 0 {
		return t.int(1)*1000 + t.int(2)/1e6
	}
	var last int64
	for _, tr := range meta.msg(pbMetaInternal).msgs(1) {
		if t := tr.msg(2); t.int(1) > 0 {
			last = max(last, t.int(1)*1000+t.int(2)/1e6)
		}
	}
	return last
}

// stampOf：毫秒 → Entry.TS 的写法；0 是空串
func stampOf(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

// agyAgentMessage：子代理交回来的话 / 主代理派给它的活（系统消息里的 agent_message）。
// 标题（Message from Writer A (self)）换成中文，后面接上开头一截；全文在子代理的过程里
func agyAgentMessage(title, content string) string {
	if who, ok := strings.CutPrefix(title, "Message from "); ok {
		if who == "Parent Agent" {
			title = "主代理派来的活"
		} else {
			title = "子代理 " + who + " 发来消息"
		}
	}
	if content = strings.TrimSpace(content); content == "" {
		return title
	}
	return title + "：" + content
}

// agyErrorText：报错的那一步给人看的那句。agy 自己还在重试的（should_show_user 没设）是空串 ——
// 「API error (attempt 1): stream reading error: unexpected EOF」这种，agy 下一步就接着做了
func agyErrorText(st agyStep) string {
	m := st.pb.msg(pbStepErrMsg)
	if !m.bool(pbErrMsgShow) {
		return ""
	}
	e := m.msg(pbErrMsgDetails)
	return strings.TrimSpace(cmp.Or(e.str(pbErrUser), e.str(pbErrShort), e.str(pbErrFull)))
}

// userText：人说的话。items 是富文本的几段（文字 / @ 的文件），拼起来；没有就用 user_response / query
func agyUserText(u pbMsg) string {
	var parts []string
	for _, it := range u.msgs(pbUserItems) {
		if t := it.str(1); t != "" {
			parts = append(parts, t)
		}
	}
	text := strings.Join(parts, "")
	if strings.TrimSpace(text) == "" {
		text = cmp.Or(u.str(pbUserResponse), u.str(pbUserQuery))
	}
	if n := len(u[pbUserImages]) + len(u[pbUserMedia]); n > 0 {
		text = strings.TrimSpace(text + "\n" + strings.Repeat("[图片]", n))
	}
	return text
}

// agyCall：工具调用（metadata 里的 tool_call）。参数以 arguments_json 为准，没有就拿 generic 的 args 拼一份
func agyCall(st agyStep) (id, name string, args json.RawMessage) {
	call := st.meta().msg(pbMetaToolCall)
	id, name = call.str(pbCallID), call.str(pbCallName)
	if raw := call.str(pbCallArgs); json.Valid([]byte(raw)) {
		args = json.RawMessage(raw)
	} else if g := st.pb.msg(pbStepGeneric); g.has(pbGenericArgs) {
		m := map[string]any{}
		for _, kv := range g.msgs(pbGenericArgs) {
			m[kv.str(1)] = kv.str(2)
		}
		args = mustJSON(m)
	}
	if id == "" {
		id = fmt.Sprintf("agy-step-%d", st.idx)
	}
	return id, name, args
}

// agyResult：工具结果的文字和是不是出错了
func agyResult(st agyStep) (string, bool) {
	text := st.pb.msg(pbStepGeneric).msg(pbGenericResult).str(1)
	e := st.pb.msg(pbStepError)
	errText := cmp.Or(e.str(pbErrUser), e.str(pbErrShort), e.str(pbErrFull))
	isErr := false
	if out, code, ok := agyCommandOutput(text); ok {
		switch {
		case code == agyKilled:
			out, isErr = strings.TrimSpace(strings.TrimRight(out, "\n")+"\n（命令被终止了）"), true
		case code != 0:
			out, isErr = strings.TrimRight(out, "\n")+fmt.Sprintf("\n（退出码 %d）", code), true
		}
		text = out
	} else {
		text = agyTrimStamps(text)
	}
	switch st.status {
	case agyStError:
		return cmp.Or(text, errText, "出错了"), true
	case agyStCanceled, agyStInterrupted:
		return cmp.Or(text, "已打断"), true
	case agyStCleared, agyStInvalid:
		return cmp.Or(text, errText, "没有执行"), true
	}
	if text == "" && errText != "" {
		return errText, true
	}
	return text, isErr
}

var (
	agyExitRe   = regexp.MustCompile(`(?m)^Command exited with code (-?\d+)\.`)
	agySpillRe  = regexp.MustCompile(`full output in a file at (file://\S+?)\.?\s*$`)
	agyStampRe  = regexp.MustCompile(`^(Created|Completed) At: [^\n]*\n`)
	agyKilledRe = regexp.MustCompile(`(?m)^Command was terminated by signal or canceled\.`)
)

const agyKilled = -1 << 20 // agyCommandOutput 的退出码：被信号终止 / 取消了（没有退出码）

// agyTrimStamps：老版本（1.5.14）每个工具结果前面都有「Created At: … / Completed At: …」两行，给模型看的，去掉
func agyTrimStamps(text string) string {
	for {
		loc := agyStampRe.FindStringIndex(text)
		if loc == nil || loc[0] != 0 {
			return text
		}
		text = text[loc[1]:]
	}
}

// agyCommandOutput：run_command 的结果是写给模型看的，页面上只留命令的输出和退出码。几种样子（1.5.14 → 1.5.30）：
//
//	Created At: … / Completed At: …          老版本才有的两行
//	Duration: 40s                            转到后台跑完的才有
//	Command exited with code 0.              或者 Command was terminated by signal or canceled.
//	There were sandbox errors …              沙箱里跑出错了的一段说明
//	Command output:\n…                       或者 No output from the command.
//
// 输出太长时整段前面是「The tool's output was truncated … full output in a file at file://…/output.txt.」和
// 「Here is a preview with the middle of the output truncated:」，后面才是上面这些。不是这个样子的原样返回 ok=false
func agyCommandOutput(text string) (out string, code int, ok bool) {
	note := ""
	if strings.HasPrefix(text, "The tool's output was truncated") {
		head, rest, found := strings.Cut(text, "\n\n")
		if !found {
			return "", 0, false
		}
		if m := agySpillRe.FindStringSubmatch(head); m != nil {
			note = "（输出太长，中间截掉了一段；全文在 " + strings.TrimPrefix(m[1], "file://") + "）"
		}
		text = strings.TrimPrefix(rest, "Here is a preview with the middle of the output truncated:\n")
	}
	text = agyTrimStamps(text)
	if strings.HasPrefix(text, "Duration: ") {
		_, text, _ = strings.Cut(text, "\n")
	}
	if !strings.HasPrefix(text, "Command exited with code ") && !strings.HasPrefix(text, "Command was terminated") {
		return "", 0, false
	}
	head, body, found := strings.Cut(text, "\nCommand output:\n")
	switch m := agyExitRe.FindStringSubmatch(head); {
	case m != nil:
		code, _ = strconv.Atoi(m[1])
	case agyKilledRe.MatchString(head):
		code = agyKilled
	default:
		return "", 0, false
	}
	if found {
		out = body
	}
	out = strings.ReplaceAll(out, "\r\n", "\n")
	if code != 0 && strings.Contains(head, "There were sandbox errors") {
		out = strings.TrimRight(out, "\n") + "\n（在沙箱里跑的，报了沙箱错误）"
	}
	if note != "" {
		out = note + "\n" + out
	}
	return strings.TrimLeft(out, "\n"), code, true
}

// agyReader：跟读一个会话库读到哪了。entries 只往后加：用户消息一见到就出，回复（思考 + 正文）这一步完了才出，
// 工具调用一见到就出 tool_use、跑完再出 tool_result
type agyReader struct {
	next  int           // 这一步以前都读完了（不会再变）
	used  map[int]bool  // 已经出过 tool_use、还没出结果的步骤
	done  map[int]bool  // next 以后已经出完了的步骤（排在还没完的步骤后面的）
	users int           // 读到的人发的话（网页发的那条进了记录就数一下，见 outboxDoneLocked）
	last  agyStep       // 读到的最后一步（看这一轮在干嘛）
	model string
	usage *ContextUsage // 最近一步 ModelUsageStats 的输入上下文（input + cache_read）
	peak  int           // 本会话上下文用量的峰值
	subs   map[string]*agySub // 派出去的子代理，按派它的那次调用（tool_use id）
	bg     map[int]agyBg      // 转到后台、还在跑的命令，按步骤号（跑完了那一步改成 DONE 就去掉）
	queued map[int]agyQueued  // steps 里 status=QUEUED、还没交给模型的用户消息，按步骤号
	uTexts []string           // 本次 steps() 刚落盘交给模型的用户消息文本（用于精确消掉 outbox）
}

// agyQueued：排队中、还没交给模型的用户消息（steps 里 status=QUEUED，或 brain/.../messages/undelivered 里 sender=user）
type agyQueued struct {
	id   string
	text string
	at   int64
}

// agyStepUsage：这一步 metadata.model_usage_stats 的上下文输入 token 数（input_tokens + cache_read_tokens）
func agyStepUsage(st agyStep) int {
	meta := st.meta()
	if !meta.has(pbMetaUsage) {
		return 0
	}
	u := meta.msg(pbMetaUsage)
	return int(u.int(pbUsageInput) + u.int(pbUsageCacheRead))
}

// agyContextWindow：按 agy 模型名推断上下文窗口大小；认不出的返回 0（前端只显示 token 数，不瞎猜百分比）
func agyContextWindow(model string, total, peak int) int {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "gemini"):
		return 1_000_000
	case strings.Contains(m, "claude"):
		if strings.Contains(m, "[1m]") || max(total, peak) > 200_000 {
			return 1_000_000
		}
		return 200_000
	case strings.Contains(m, "gpt-oss"):
		if max(total, peak) <= 128_000 {
			return 128_000
		}
		return 0
	case max(total, peak) > 200_000:
		return 1_000_000
	default:
		return 0
	}
}

// agySub：invoke_subagent 派出去的子代理（结果里写着它们的会话 ID）
type agySub struct {
	call, role, typ string
	convs           []string
	at              int64 // 派的时候（毫秒）
}

// agyBg：转到后台的一条命令（那一步带着 task_details）
type agyBg struct {
	call, task, title, command string
	at                         int64
}

// steps：处理新读到的一批步骤（从 r.next 起），返回新出的 Entry
func (r *agyReader) steps(list []agyStep) []Entry {
	if r.used == nil {
		r.used, r.done = map[int]bool{}, map[int]bool{}
	}
	seen := map[int]bool{}
	var out []Entry
	next := -1 // 第一个还没完的步骤
	for _, st := range list {
		seen[st.idx] = true
		if st.idx < r.next || r.done[st.idx] {
			continue
		}
		r.last = st
		es, final := r.step(st)
		out = append(out, es...)
		if final {
			r.done[st.idx] = true
			delete(r.used, st.idx)
		} else if next < 0 {
			next = st.idx
		}
	}
	// 被用户在 TUI 里删除/撤回的 QUEUED 步骤（不再出现在 steps 表里）：清掉
	for idx := range r.queued {
		if idx >= r.next && !seen[idx] {
			delete(r.queued, idx)
		}
	}
	if len(list) > 0 {
		if next < 0 {
			next = list[len(list)-1].idx + 1
		}
		for i := range r.done {
			if i < next {
				delete(r.done, i)
			}
		}
		r.next = max(r.next, next)
	}
	return out
}

// step：一步出哪些 Entry，以及这一步是不是读完了（以后不用再看）
func (r *agyReader) step(st agyStep) ([]Entry, bool) {
	ts := st.ts()
	final := agyFinal(st.status)
	if tok := agyStepUsage(st); tok > 0 {
		r.usage = &ContextUsage{TotalTokens: tok, Model: r.model}
		r.peak = max(r.peak, tok)
	}
	switch {
	case st.typ == agyStepUser || st.pb.has(pbStepUser):
		u := st.pb.msg(pbStepUser)
		text := agyUserText(u)
		if st.status == agyStQueued {
			if strings.TrimSpace(text) != "" {
				if r.queued == nil {
					r.queued = map[int]agyQueued{}
				}
				r.queued[st.idx] = agyQueued{id: fmt.Sprintf("aq%d", st.idx), text: text, at: st.at()}
			}
			return nil, false
		}
		delete(r.queued, st.idx)
		if st.status == agyStCanceled || st.status == agyStCleared || st.status == agyStInvalid {
			return nil, true
		}
		r.users++
		r.uTexts = append(r.uTexts, text)
		if strings.TrimSpace(text) == "" {
			return nil, true
		}
		return []Entry{{Role: "user", TS: ts, Blocks: []Block{{T: "text", Text: clip(text, maxTextLen)}}, Mid: u.bool(pbUserQueued)}}, true
	case st.typ == agyStepPlanner || st.pb.has(pbStepPlanner):
		if !final {
			return nil, false
		}
		p := st.pb.msg(pbStepPlanner)
		var blocks []Block
		if t := strings.TrimSpace(p.str(pbPlanThinking)); t != "" {
			blocks = append(blocks, Block{T: "thinking", Text: clip(t, maxTextLen)})
		}
		if t := strings.TrimSpace(cmp.Or(p.str(pbPlanModified), p.str(pbPlanResponse))); t != "" {
			blocks = append(blocks, Block{T: "text", Text: clip(t, maxTextLen)})
		}
		if len(blocks) == 0 {
			return nil, true
		}
		return []Entry{{Role: "assistant", TS: ts, Blocks: blocks, Model: r.model}}, true
	case st.typ == agyStepSystem || st.pb.has(pbStepSystem):
		// 系统消息：后台任务跑完了、子代理交回了报告（给模型看的，message 里是「[Message] timestamp=… content=…」），
		// 页面上留一行标题就够；标着不给人看的不出
		m := st.pb.msg(pbStepSystem)
		render, agent := m.msg(2), m.msg(4)
		if render.bool(4) || agent.bool(11) { // render_info.hidden、agent_message.hide_from_user
			return nil, true
		}
		text := cmp.Or(strings.TrimSpace(render.str(1)), strings.TrimSpace(agent.msg(10).str(1)), // render_info.title、render_details.message_title
			strings.TrimSpace(agent.str(4)), strings.TrimSpace(m.str(1)))
		switch m.str(3) {
		case "agent_message":
			if agent.str(3) != "" {
				text = agyAgentMessage(text, agent.str(4)) // 子代理交回来的话（或者主代理派给子代理的活）：标题之外带上开头一段
			}
		case "task_notification": // 后台命令跑完了：标题是「<toolSummary> finished」/「… was canceled」
			if what, ok := strings.CutSuffix(text, " finished"); ok {
				text = "后台命令跑完了：" + what
			} else if what, ok := strings.CutSuffix(text, " was canceled"); ok {
				text = "后台命令被取消了：" + what
			}
		}
		if text != "" {
			return []Entry{noteEntry(oneLine(text, 200), ts)}, true
		}
		return nil, true
	case st.typ == agyStepError || st.pb.has(pbStepErrMsg):
		if !final {
			return nil, false
		}
		// 只出给人看的那种：agy 自己重试着的（流断了、503……下一步它就接着做了）不出
		if t := agyErrorText(st); t != "" {
			return []Entry{noteEntry("出错了："+oneLine(t, 300), cmp.Or(ts, stampOf(st.at())))}, true
		}
		return nil, true
	case st.typ == agyStepCheckpoint:
		if !final {
			return nil, false
		}
		r.usage = nil // 压缩完成，清掉压缩前的上下文占用
		return []Entry{noteEntry("上下文已压缩", cmp.Or(ts, stampOf(st.at())))}, true
	case st.typ == agyStepEphemeral:
		return nil, final
	}
	// 其余的都当工具调用：CLI 里的工具都是 generic 这种（参数 + 结果），别的类型有 tool_call 也照此显示
	id, name, args := agyCall(st)
	if name == "" {
		return nil, final
	}
	var out []Entry
	if !r.used[st.idx] {
		r.used[st.idx] = true
		n, input := agyTool(name, args)
		out = append(out, Entry{Role: "assistant", TS: ts, Model: r.model, Blocks: []Block{{T: "tool_use", ID: id, Name: n, Input: input, Files: fileChanges(n, input, false)}}})
	}
	r.noteBackground(st, id, final)
	if !final {
		return out, false
	}
	text, isErr := agyResult(st)
	if name == "invoke_subagent" {
		text = r.noteSubagent(st, id, args, text)
	}
	out = append(out, Entry{Role: "user", TS: ts, Blocks: []Block{{T: "tool_result", ID: id, Text: clip(text, maxResultLen), IsError: isErr}}})
	return out, true
}

// noteBackground：这一步是转到后台的命令（带着 task_details）。还在跑就记着，完了就去掉
func (r *agyReader) noteBackground(st agyStep, call string, final bool) {
	if final || !st.pb.has(pbStepTask) {
		delete(r.bg, st.idx)
		return
	}
	t := st.pb.msg(pbStepTask)
	at := st.at()
	if bg := t.msg(pbTaskBgAt); bg.int(1) > 0 && at == 0 {
		at = bg.int(1)*1000 + bg.int(2)/1e6
	}
	if r.bg == nil {
		r.bg = map[int]agyBg{}
	}
	r.bg[st.idx] = agyBg{call: call, task: t.str(pbTaskID), title: strings.TrimSpace(t.str(pbTaskTitle)), command: strings.TrimSpace(t.str(pbTaskCommand)), at: at}
}

var agyConvIDRe = regexp.MustCompile(`"conversationId":\s*"([0-9a-fA-F-]{36})"`)

// noteSubagent：派子代理那一步做完了，结果里写着派出去的会话 ID（「Created the following subagent: {"conversationId": …}」）。
// 记下来（对话页列出在跑的、点开看它的过程都要），页面上的结果换成一句人话
func (r *agyReader) noteSubagent(st agyStep, call string, args json.RawMessage, text string) string {
	var in struct {
		Role     string `json:"Role"`
		TypeName string `json:"TypeName"`
	}
	_ = json.Unmarshal(args, &in)
	sub := &agySub{call: call, role: strings.TrimSpace(in.Role), typ: strings.TrimSpace(in.TypeName), at: st.at()}
	for _, m := range agyConvIDRe.FindAllStringSubmatch(text, -1) {
		if id := strings.ToLower(m[1]); sessionIDRe.MatchString(id) && !slices.Contains(sub.convs, id) {
			sub.convs = append(sub.convs, id)
		}
	}
	if len(sub.convs) == 0 {
		return text
	}
	if r.subs == nil {
		r.subs = map[string]*agySub{}
	}
	r.subs[call] = sub
	if !strings.HasPrefix(text, "Created the following subagent") {
		return text
	}
	return "已派出子代理，会话 ID " + strings.Join(sub.convs, "、") + "。它做完会把结果发回来（点「子代理的过程」看它在做什么）"
}

// pending：现在还没完的那一步在干嘛 —— 等批准 / 跑哪个工具。都完了是空的
func (r *agyReader) pending() (waiting bool, tool string, doing string) {
	st := r.last
	if st.pb == nil || agyFinal(st.status) {
		return false, "", ""
	}
	_, name, args := agyCall(st)
	if name == "" {
		return st.status == agyStWaiting, "", ""
	}
	n, input := agyTool(name, args)
	return st.status == agyStWaiting, n, agyDoing(n, input, st.meta().str(pbMetaSummary))
}

// agyDoing：工具在干什么，一句给人看的话
func agyDoing(name string, input json.RawMessage, summary string) string {
	var in struct {
		Command string `json:"command"`
		File    string `json:"file_path"`
		Path    string `json:"path"`
		Pattern string `json:"pattern"`
		Query   string `json:"query"`
		URL     string `json:"url"`
	}
	_ = json.Unmarshal(input, &in)
	switch {
	case in.Command != "":
		return oneLine("运行 "+in.Command, 100)
	case in.File != "" || in.Path != "":
		return oneLine(name+" "+filepath.Base(cmp.Or(in.File, in.Path)), 100)
	case summary != "":
		return oneLine(summary, 100)
	case in.Pattern != "" || in.Query != "" || in.URL != "":
		return oneLine(name+" "+cmp.Or(in.Pattern, in.Query, in.URL), 100)
	}
	return "运行 " + name
}

// readAgyEntries：整个会话转成 Entry，太长的只留最后 limit 条
func readAgyEntries(path string, limit int) ([]Entry, bool, error) {
	steps, err := agySteps(path, 0)
	if err != nil {
		return nil, false, err
	}
	var r agyReader
	out := r.steps(steps)
	truncated := false
	if limit > 0 && len(out) > limit {
		out, truncated = out[len(out)-limit:], true
	}
	return out, truncated, nil
}

// agyTool 把 agy 的工具名和参数换成 Claude 的（Bash / Read / Write …），前端按名字挑渲染方式。认不出的原样保留，
// 参数名首字母小写（CommandLine → commandLine），toolSummary 这种给人看的说明去掉
func agyTool(name string, raw json.RawMessage) (string, json.RawMessage) {
	var in map[string]any
	if json.Unmarshal(raw, &in) != nil || in == nil {
		return name, clipInput(raw)
	}
	str := func(k string) string { s, _ := in[k].(string); return s }
	num := func(k string) (int, bool) {
		switch v := in[k].(type) {
		case float64:
			return int(v), true
		case string:
			n, err := strconv.Atoi(v)
			return n, err == nil
		}
		return 0, false
	}
	path := cmp.Or(str("AbsolutePath"), str("TargetFile"), str("Path"), str("FilePath"), str("File"))
	out := map[string]any{}
	switch name {
	case "run_command":
		name = "Bash"
		out["command"] = str("CommandLine")
		if d := str("toolSummary"); d != "" {
			out["description"] = d
		}
		if c := str("Cwd"); c != "" {
			out["cwd"] = c
		}
		if in["BypassSandbox"] == true || str("BypassSandbox") == "true" {
			out["bypass_sandbox"] = true // 要在沙箱外跑（要你批准的多半是这种）
		}
	case "read_file", "view_file":
		name = "Read"
		out["file_path"] = path
		if a, ok := num("StartLine"); ok && a > 0 {
			out["offset"] = a
			if b, ok := num("EndLine"); ok && b >= a {
				out["limit"] = b - a + 1
			}
		}
	case "write_file", "write_to_file", "create_file":
		name = "Write"
		out["file_path"] = path
		out["content"] = cmp.Or(str("Content"), str("CodeContent"))
	case "list_dir", "list_directory":
		name = "LS"
		out["path"] = cmp.Or(path, str("DirectoryPath"))
	case "grep_search":
		name = "Grep"
		out["pattern"] = cmp.Or(str("Query"), str("Pattern"))
		if p := cmp.Or(path, str("SearchPath")); p != "" {
			out["path"] = p
		}
	case "search_web", "web_search":
		name = "WebSearch"
		out["query"] = cmp.Or(str("query"), str("Query"))
	case "read_url_content":
		name = "WebFetch"
		out["url"] = cmp.Or(str("Url"), str("URL"), str("url"))
	case "edit_file", "replace_file_content":
		// 一处：Target → Replacement；好几处：Edits 里一项一处（1.5.30）
		edits, _ := in["Edits"].([]any)
		if len(edits) == 0 {
			name = "Edit"
			out["file_path"] = path
			out["old_string"] = cmp.Or(str("Target"), str("TargetContent"))
			out["new_string"] = cmp.Or(str("Replacement"), str("ReplacementContent"))
			break
		}
		name = "MultiEdit"
		out["file_path"] = path
		list := []map[string]any{}
		for _, e := range edits {
			m, _ := e.(map[string]any)
			old, _ := m["Target"].(string)
			repl, _ := m["Replacement"].(string)
			list = append(list, map[string]any{"old_string": old, "new_string": repl})
		}
		out["edits"] = list
	case "update_steps":
		// 计划的几步：和 Claude 的 TodoWrite 一样显示成勾选清单
		steps, _ := in["steps"].([]any)
		todos := []map[string]any{}
		for _, st := range steps {
			m, _ := st.(map[string]any)
			title, _ := m["title"].(string)
			status, _ := m["status"].(string)
			switch status {
			case "done":
				status = "completed"
			case "skipped":
				status, title = "completed", title+"（跳过）"
			case "failed":
				status, title = "pending", title+"（失败）"
			case "in_progress":
			default:
				status = "pending"
			}
			todos = append(todos, map[string]any{"content": title, "status": status})
		}
		name = "TodoWrite"
		out["todos"] = todos
	case "ask_question":
		// Antigravity 的选择题卡片：转成 Claude 的 AskUserQuestion 形状，会话流里用 AskedQuestion 展示
		name = "AskUserQuestion"
		qs, _ := in["questions"].([]any)
		list := make([]map[string]any, 0, len(qs))
		for _, rawQ := range qs {
			qm, _ := rawQ.(map[string]any)
			qtext, _ := qm["question"].(string)
			if qtext == "" {
				continue
			}
			item := map[string]any{"question": qtext}
			if qm["is_multi_select"] == true || qm["multiSelect"] == true {
				item["multiSelect"] = true
			}
			if rawOpts, ok := qm["options"].([]any); ok {
				opts := make([]map[string]any, 0, len(rawOpts))
				for _, o := range rawOpts {
					switch v := o.(type) {
					case string:
						opts = append(opts, map[string]any{"label": v})
					case map[string]any:
						opts = append(opts, v)
					}
				}
				item["options"] = opts
			}
			list = append(list, item)
		}
		out["questions"] = list
	case "invoke_subagent":
		name = "Task"
		out["prompt"] = str("Prompt")
		out["description"] = cmp.Or(str("Role"), str("toolSummary"), str("Name"), str("AgentName"), "子代理")
		if t := str("TypeName"); t != "" {
			out["subagent_type"] = t
		}
		if m := str("Model"); m != "" {
			out["model"] = m
		}
	default:
		for k, v := range in {
			if k == "toolSummary" || k == "WaitMsBeforeAsync" || k == "" {
				continue
			}
			out[strings.ToLower(k[:1])+k[1:]] = v
		}
	}
	return name, clipInput(mustJSON(out))
}

// ---- 会话目录 ----

type agyIndex struct {
	mu    sync.Mutex
	stamp string
	at    time.Time
	all   map[string]agySummary // conversation_summaries 的全部（含子代理），按 ID
	list  []agySummary          // 列得出来的：Root 下、主会话、说过话、库还在
}

type agySummary struct {
	id, title, cwd, status, parent string
	agent                          string // agent_name：子代理的类型（self、research …），主会话一般是空的
	killed                         bool   // killed：已被 manage_subagents kill 停掉的子代理
	steps                          int
	mtime, size                    int64
	path                           string // 会话库
}

func (s *Server) agyConvDir() string         { return filepath.Join(s.cfg.AgyDir, "conversations") }
func (s *Server) agyDBPath(id string) string { return filepath.Join(s.agyConvDir(), id+".db") }

// agyAll：Root 下的全部 agy 会话（子代理、没说过话的除外）
func (s *Server) agyAll() []agySummary {
	ix := &s.agy
	ix.mu.Lock()
	defer ix.mu.Unlock()
	s.agyRefreshLocked()
	return ix.list
}

// agyLookup：按 ID 找（不管在不在 Root 下）
func (s *Server) agyLookup(id string) (agySummary, bool) {
	ix := &s.agy
	ix.mu.Lock()
	defer ix.mu.Unlock()
	s.agyRefreshLocked()
	sum, ok := ix.all[id]
	return sum, ok
}

func (s *Server) agyRefreshLocked() {
	ix := &s.agy
	path := filepath.Join(s.cfg.AgyDir, "conversation_summaries.db")
	stamp := agyStamp(path)
	if stamp == ix.stamp && ix.all != nil && time.Since(ix.at) < scanTTL {
		return
	}
	ix.at = time.Now()
	if stamp == ix.stamp && ix.all != nil {
		s.agyListLocked() // 目录没变，库文件可能被删了 / 变大了
		return
	}
	all := map[string]agySummary{}
	// agent_name / killed 是后来的版本才有的列，老的库里没有：查不了就降级
	query := func(extraCols string) error {
		return agyQuery(path, `SELECT conversation_id, title, preview, step_count, CAST(last_modified_time AS TEXT), workspace_uris,
		status, parent_conversation_id, nesting_depth, `+extraCols+` FROM conversation_summaries`, nil, func(r *sql.Rows) error {
			var sum agySummary
			var title, preview, modified, uris string
			var depth, killed int
			if err := r.Scan(&sum.id, &title, &preview, &sum.steps, &modified, &uris, &sum.status, &sum.parent, &depth, &sum.agent, &killed); err != nil {
				return nil // 一行读不出来不影响别的
			}
			if !sessionIDRe.MatchString(sum.id) {
				return nil
			}
			if depth > 0 && sum.parent == "" {
				sum.parent = "?"
			}
			sum.killed = killed != 0
			sum.title = oneLine(cmp.Or(strings.TrimSpace(title), strings.TrimSpace(preview)), 80)
			sum.cwd = agyWorkspace(uris)
			sum.mtime = agyTime(modified)
			all[sum.id] = sum
			return nil
		})
	}
	err := query("agent_name, CAST(killed AS INTEGER)")
	if err != nil && strings.Contains(err.Error(), "no such column") {
		err = query("agent_name, 0")
	}
	if err != nil && strings.Contains(err.Error(), "no such column") {
		err = query("'', 0")
	}
	if err != nil && ix.all != nil {
		return // 正好在写、锁着：用上次的
	}
	ix.all, ix.stamp = all, stamp
	s.agyListLocked()
}

func (s *Server) agyListLocked() {
	ix := &s.agy
	var list []agySummary
	for id, sum := range ix.all {
		if sum.parent != "" || sum.steps == 0 || sum.cwd == "" {
			continue
		}
		if !underPath(s.cfg.Root, sum.cwd) {
			continue
		}
		path := s.agyDBPath(id)
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}
		sum.path, sum.size = path, fi.Size()
		if wal, err := os.Stat(path + "-wal"); err == nil {
			sum.size += wal.Size()
		}
		if sum.mtime == 0 {
			sum.mtime = fi.ModTime().UnixMilli()
		}
		ix.all[id] = sum
		list = append(list, sum)
	}
	ix.list = list
}

// agyWorkspace：workspace_uris（JSON 数组，file:// URI）里的第一个目录
func agyWorkspace(uris string) string {
	var list []string
	if json.Unmarshal([]byte(uris), &list) != nil {
		return ""
	}
	for _, u := range list {
		if p, err := url.Parse(u); err == nil && p.Scheme == "file" {
			if dir := nativePath(p.Path); filepath.IsAbs(dir) { // Windows 上是 file:///c:/x
				return filepath.Clean(dir)
			}
		}
	}
	return ""
}

// agyTime：summaries 里的时间（2026-11-21 05:44:14.194923+00:00）→ 毫秒；读不出是 0
func agyTime(s string) int64 {
	for _, layout := range []string{"2006-01-02 15:04:05.999999999-07:00", "2006-01-02T15:04:05.999999999-07:00", time.RFC3339Nano} {
		if t, err := time.Parse(layout, strings.TrimSpace(s)); err == nil && t.Year() > 1 {
			return t.UnixMilli()
		}
	}
	return 0
}

func (s *Server) agyInfo(sum agySummary) SessionInfo {
	return SessionInfo{ID: sum.id, Agent: agentAgy, Title: sum.title, Cwd: sum.cwd,
		Mtime: sum.mtime, Size: sum.size, Archived: s.archive.has(sum.id), path: sum.path}
}

// agyRunning：summaries 里记的「这一轮开着」
func agyRunning(status string) bool {
	switch status {
	case "CASCADE_RUN_STATUS_RUNNING", "CASCADE_RUN_STATUS_BUSY", "CASCADE_RUN_STATUS_CANCELING":
		return true
	}
	return false
}

// agyQueued：这个会话现在还在排着队、没交给模型的用户消息（合并 steps 里 status=QUEUED 与
// brain/<id>/.system_generated/messages/undelivered 里 sender=user 的待投递消息）
func (s *Server) agyQueued(id string, r *agyReader) []agyQueued {
	var out []agyQueued
	seenText := map[string]int{}
	if r != nil && len(r.queued) > 0 {
		idxs := make([]int, 0, len(r.queued))
		for idx := range r.queued {
			idxs = append(idxs, idx)
		}
		slices.Sort(idxs)
		for _, idx := range idxs {
			q := r.queued[idx]
			if t := strings.TrimSpace(q.text); t != "" {
				out = append(out, q)
				seenText[t]++
			}
		}
	}
	if s != nil && s.cfg != nil && s.cfg.AgyDir != "" && sessionIDRe.MatchString(id) {
		for _, q := range agyUndeliveredQueued(s.cfg.AgyDir, id) {
			t := strings.TrimSpace(q.text)
			if t == "" {
				continue
			}
			if seenText[t] > 0 {
				seenText[t]--
				continue
			}
			out = append(out, q)
		}
	}
	return out
}

// agyUndeliveredQueued：读 <AgyDir>/brain/<id>/.system_generated/messages/undelivered 里待投递的用户排队消息
// （agy 1.5.30+ 把运行中收到的用户消息写进 messages/<msgId>.json，sender="user"，stepPayload 为 base64 编码的 Step protobuf，
// 并在 undelivered/<msgId> 放占位文件；投递后删除占位并记进 read.json）
func agyUndeliveredQueued(agyDir, id string) []agyQueued {
	msgDir := filepath.Join(agyDir, "brain", id, ".system_generated", "messages")
	undelDir := filepath.Join(msgDir, "undelivered")
	entries, err := os.ReadDir(undelDir)
	if err != nil || len(entries) == 0 {
		return nil
	}
	read := map[string]bool{}
	if data, err := os.ReadFile(filepath.Join(msgDir, "read.json")); err == nil {
		_ = json.Unmarshal(data, &read)
	}
	var out []agyQueued
	for _, de := range entries {
		name := de.Name()
		if de.IsDir() || name == "" || strings.HasPrefix(name, ".") || read[name] {
			continue
		}
		jp := filepath.Join(msgDir, name+".json")
		data, err := os.ReadFile(jp)
		if err != nil {
			continue
		}
		var m struct {
			ID          string `json:"id"`
			Sender      string `json:"sender"`
			Timestamp   string `json:"timestamp"`
			Content     string `json:"content"`
			StepPayload string `json:"stepPayload"`
		}
		if json.Unmarshal(data, &m) != nil || m.Sender != "user" {
			continue
		}
		text := ""
		if m.StepPayload != "" {
			if raw, err := base64.StdEncoding.DecodeString(m.StepPayload); err == nil {
				st := pbParse(raw)
				if st.has(pbStepUser) {
					text = agyUserText(st.msg(pbStepUser))
				}
			}
		}
		if strings.TrimSpace(text) == "" {
			text = m.Content
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		at := stampedAt("", m.Timestamp).t
		if at == 0 {
			if fi, err := de.Info(); err == nil {
				at = fi.ModTime().UnixMilli()
			}
		}
		out = append(out, agyQueued{id: "au:" + cmp.Or(m.ID, name), text: text, at: at})
	}
	slices.SortFunc(out, func(a, b agyQueued) int {
		if c := cmp.Compare(a.at, b.at); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	return out
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}
