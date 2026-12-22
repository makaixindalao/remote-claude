package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ompTestServer(t *testing.T, ompDir string) *Server {
	t.Helper()
	state := t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", state)
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
	return &Server{
		cfg: &Config{
			Root:   t.TempDir(),
			OmpDir: ompDir,
			OmpBin: "/nonexistent/omp-test-bin",
		},
		archive: newArchiveStore(state),
	}
}

func writeOmpLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOmpIndexAndTitle(t *testing.T) {
	ompDir := t.TempDir()
	s := ompTestServer(t, ompDir)
	projDir := filepath.Join(ompDir, "sessions", "--tmp-proj--")

	// 1. 仅首条用户消息（跳过 synthetic）
	p1 := filepath.Join(projDir, "2026-12-22T10-00-00-000Z_sess-prompt.jsonl")
	writeOmpLines(t, p1,
		`{"type":"session","version":3,"id":"sess-prompt","timestamp":"2026-12-22T10:00:00Z","cwd":"/tmp/proj"}`,
		`{"type":"message","id":"m0","parentId":null,"message":{"role":"user","synthetic":true,"content":"system bootstrap"}}`,
		`{"type":"message","id":"m1","parentId":"m0","message":{"role":"user","content":"修复登录接口超时的 bug"}}`,
	)

	// 2. header title 优于首条用户消息
	p2 := filepath.Join(projDir, "2026-12-22T10-01-00-000Z_sess-hdr.jsonl")
	writeOmpLines(t, p2,
		`{"type":"session","version":3,"id":"sess-hdr","title":"Header Title","timestamp":"2026-12-22T10:01:00Z","cwd":"/tmp/proj"}`,
		`{"type":"message","id":"m1","parentId":null,"message":{"role":"user","content":"first prompt"}}`,
	)

	// 3. 第一行 title 槽优于 header title
	p3 := filepath.Join(projDir, "2026-12-22T10-02-00-000Z_sess-slot.jsonl")
	writeOmpLines(t, p3,
		`{"type":"title","v":1,"title":"Slot Auto Title","source":"auto","pad":"        "}`,
		`{"type":"session","version":3,"id":"sess-slot","title":"Header Title","timestamp":"2026-12-22T10:02:00Z","cwd":"/tmp/proj"}`,
		`{"type":"message","id":"m1","parentId":null,"message":{"role":"user","content":"first prompt"}}`,
	)

	// 4. title_change / session_info 优于第一行 title 槽
	p4 := filepath.Join(projDir, "2026-12-22T10-03-00-000Z_sess-change.jsonl")
	writeOmpLines(t, p4,
		`{"type":"title","v":1,"title":"Slot Title","source":"auto","pad":"   "}`,
		`{"type":"session","version":3,"id":"sess-change","title":"Header Title","timestamp":"2026-12-22T10:03:00Z","cwd":"/tmp/proj"}`,
		`{"type":"session_info","id":"si1","parentId":null,"name":"Renamed via session_info"}`,
		`{"type":"title_change","id":"tc1","parentId":"si1","title":"Latest Title Change"}`,
	)

	// 5. 同 ID 的旧副本应被去重（保留 mtime 更新的那份）
	pDupOld := filepath.Join(projDir, "2026-12-22T09-00-00-000Z_sess-dup.jsonl")
	pDupNew := filepath.Join(projDir, "2026-12-22T11-00-00-000Z_sess-dup.jsonl")
	writeOmpLines(t, pDupOld, `{"type":"session","version":3,"id":"Sess_Dup","title":"Old Copy","timestamp":"2026-12-22T09:00:00Z","cwd":"/tmp/proj"}`)
	writeOmpLines(t, pDupNew, `{"type":"session","version":3,"id":"Sess_Dup","title":"New Copy","timestamp":"2026-12-22T11:00:00Z","cwd":"/tmp/proj"}`)
	oldTime := time.Now().Add(-10 * time.Minute)
	newTime := time.Now()
	_ = os.Chtimes(pDupOld, oldTime, oldTime)
	_ = os.Chtimes(pDupNew, newTime, newTime)

	// 6. 应被忽略的文件：隐藏文件、tmp 文件、非 jsonl、子目录里的子代理文件
	writeOmpLines(t, filepath.Join(projDir, ".hidden.jsonl"), `{"type":"session","version":3,"id":"hidden-1","cwd":"/tmp/proj"}`)
	writeOmpLines(t, filepath.Join(projDir, ".writing.jsonl.tmp"), `{"type":"session","version":3,"id":"tmp-1","cwd":"/tmp/proj"}`)
	writeOmpLines(t, filepath.Join(projDir, "notes.txt"), `not jsonl`)
	writeOmpLines(t, filepath.Join(projDir, "2026-12-22T10-00-00-000Z_sess-prompt", "sub-1.jsonl"),
		`{"type":"session","version":3,"id":"sub-1","cwd":"/tmp/proj"}`)

	all := s.ompAll()
	if len(all) != 5 {
		t.Fatalf("ompAll got %d sessions, want 5: %+v", len(all), all)
	}

	// 验证去重保留的是新副本与大小写无关查找
	dup, ok := s.ompByID("sess_dup")
	if !ok {
		t.Fatal("ompByID(sess_dup) not found")
	}
	if dup.path != pDupNew {
		t.Fatalf("ompByID picked %s, want newer %s", dup.path, pDupNew)
	}
	if info := s.ompInfo(dup); info.Agent != agentOmp || info.Title != "New Copy" || info.ID != "Sess_Dup" {
		t.Fatalf("ompInfo mismatch: %+v", info)
	}

	// 验证四级标题优先级
	cases := map[string]string{
		p1: "修复登录接口超时的 bug",
		p2: "Header Title",
		p3: "Slot Auto Title",
		p4: "Latest Title Change",
	}
	for p, want := range cases {
		if got := s.ompTitle(p); got != want {
			t.Errorf("ompTitle(%s) = %q, want %q", filepath.Base(p), got, want)
		}
	}

	// 验证原地更新标题槽（改变 mtime）后缓存自动失效
	writeOmpLines(t, p3,
		`{"type":"title","v":1,"title":"Updated Slot   ","source":"user","pad":"        "}`,
		`{"type":"session","version":3,"id":"sess-slot","title":"Header Title","timestamp":"2026-12-22T10:02:00Z","cwd":"/tmp/proj"}`,
		`{"type":"message","id":"m1","parentId":null,"message":{"role":"user","content":"first prompt"}}`,
	)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(p3, future, future)
	if got := s.ompTitle(p3); got != "Updated Slot" {
		t.Fatalf("ompTitle after update = %q, want %q", got, "Updated Slot")
	}

	// 验证 PI_CODING_AGENT_SESSION_DIR 环境变量覆盖
	altDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", altDir)
	writeOmpLines(t, filepath.Join(altDir, "proj", "only.jsonl"),
		`{"type":"session","version":3,"id":"env-only","cwd":"/tmp/env"}`,
	)
	envAll := s.ompAll()
	if len(envAll) != 1 || envAll[0].id != "env-only" {
		t.Fatalf("env override ompAll = %+v, want [env-only]", envAll)
	}
}

func TestReadOmpEntriesTreeAndTools(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "tree.jsonl")
	// 构造 v3 树：
	//   e1 (user) -> e2 (assistant + bash/read/edit/task) -> e3 (toolResult ok) -> e4 (toolResult err)
	//             -> e_dead (被抛弃的分支)
	//   e4 -> e5 (model_change) -> e6 (thinking_level_change) -> e7 (steering user) -> e8 (compaction)
	//      -> e9 (assistant stop + custom_message)
	writeOmpLines(t, p,
		`{"type":"title","v":1,"title":"Tree Test","source":"auto"}`,
		`{"type":"session","version":3,"id":"tree-1","cwd":"/tmp/repo","timestamp":"2026-12-22T10:00:00Z"}`,
		`{"type":"message","id":"e0","parentId":null,"timestamp":"2026-12-22T10:00:01Z","message":{"role":"user","synthetic":true,"content":"hidden"}}`,
		`{"type":"message","id":"e1","parentId":"e0","timestamp":"2026-12-22T10:00:02Z","message":{"role":"user","content":[{"type":"text","text":"看看 main.go"},{"type":"image"}]}}`,
		`{"type":"message","id":"e_dead","parentId":"e1","timestamp":"2026-12-22T10:00:03Z","message":{"role":"assistant","content":[{"type":"text","text":"OLD BRANCH REPLY"}],"stopReason":"stop"}}`,
		`{"type":"message","id":"e2","parentId":"e1","timestamp":"2026-12-22T10:00:04Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","stopReason":"toolUse","usage":{"input":1000,"cacheRead":2000,"cacheWrite":500,"output":200},"content":[{"type":"thinking","thinking":"let me inspect"},{"type":"text","text":"我先看一下文件"},{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"git status"}},{"type":"toolCall","id":"c2","name":"read","arguments":{"path":"main.go","offset":1}},{"type":"toolCall","id":"c3","name":"edit","arguments":{"path":"main.go","old_text":"foo","new_text":"bar"}},{"type":"toolCall","id":"c4","name":"task","arguments":{"agent":"explore","description":"search code","prompt":"find refs"}}]}}`,
		`{"type":"message","id":"e3","parentId":"e2","timestamp":"2026-12-22T10:00:05Z","message":{"role":"toolResult","toolCallId":"c1","toolName":"bash","isError":false,"content":[{"type":"text","text":"On branch main"}]}}`,
		`{"type":"message","id":"e4","parentId":"e3","timestamp":"2026-12-22T10:00:06Z","message":{"role":"toolResult","toolCallId":"c2","toolName":"read","isError":true,"content":"ENOENT"}}`,
		`{"type":"model_change","id":"e5","parentId":"e4","timestamp":"2026-12-22T10:00:07Z","provider":"openai","modelId":"gpt-5"}`,
		`{"type":"thinking_level_change","id":"e6","parentId":"e5","timestamp":"2026-12-22T10:00:08Z","thinkingLevel":"high"}`,
		`{"type":"message","id":"e7","parentId":"e6","timestamp":"2026-12-22T10:00:09Z","message":{"role":"user","steering":true,"content":"顺便也检查测试"}}`,
		`{"type":"compaction","id":"e8","parentId":"e7","timestamp":"2026-12-22T10:00:10Z"}`,
		`{"type":"custom_message","id":"e8b","parentId":"e8","timestamp":"2026-12-22T10:00:10.5Z","display":false,"content":"invisible"}`,
		`{"type":"custom_message","id":"e8c","parentId":"e8b","timestamp":"2026-12-22T10:00:10.8Z","display":true,"content":"plugin notice"}`,
		`{"type":"message","id":"e9","parentId":"e8c","timestamp":"2026-12-22T10:00:11Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"全部检查完了"}]}}`,
	)

	entries, trunc, err := readOmpEntries(p, 0)
	if err != nil {
		t.Fatalf("readOmpEntries error: %v", err)
	}
	if trunc {
		t.Fatal("unexpected truncated=true when limit=0")
	}

	// 确认被抛弃分支 e_dead 不在结果里
	for _, e := range entries {
		for _, b := range e.Blocks {
			if strings.Contains(b.Text, "OLD BRANCH REPLY") || strings.Contains(b.Text, "hidden") || strings.Contains(b.Text, "invisible") {
				t.Fatalf("unexpected off-branch or hidden text in entries: %+v", e)
			}
		}
	}

	// 预期 8 条 Entry：user(e1), assistant(e2), toolResult(e3), toolResult(e4), steering user(e7), compaction(e8), custom_message(e8c), assistant(e9)
	if len(entries) != 8 {
		t.Fatalf("got %d entries, want 8: %+v", len(entries), entries)
	}
	if entries[0].Role != "user" || entries[0].Blocks[0].Text != "看看 main.go\n[图片]" {
		t.Fatalf("entry[0] = %+v", entries[0])
	}
	// 检查 assistant(e2) 的模型、thinking、text、工具名映射与 edit fileChanges
	e2 := entries[1]
	if e2.Role != "assistant" || e2.Model != "anthropic/claude-sonnet-4-5" || len(e2.Blocks) != 6 {
		t.Fatalf("entry[1] = %+v", e2)
	}
	if e2.Blocks[0].T != "thinking" || e2.Blocks[1].T != "text" {
		t.Fatalf("unexpected first blocks: %+v", e2.Blocks[:2])
	}
	if e2.Blocks[2].Name != "Bash" || e2.Blocks[3].Name != "Read" || e2.Blocks[4].Name != "Edit" || e2.Blocks[5].Name != "Agent" {
		t.Fatalf("unexpected tool names: %s, %s, %s, %s", e2.Blocks[2].Name, e2.Blocks[3].Name, e2.Blocks[4].Name, e2.Blocks[5].Name)
	}
	if !strings.Contains(string(e2.Blocks[3].Input), `"file_path":"main.go"`) {
		t.Fatalf("Read input not normalized: %s", e2.Blocks[3].Input)
	}
	if len(e2.Blocks[4].Files) != 1 || e2.Blocks[4].Files[0].Path != "main.go" || e2.Blocks[4].Files[0].Add != 1 || e2.Blocks[4].Files[0].Del != 1 {
		t.Fatalf("Edit fileChanges mismatch: %+v", e2.Blocks[4].Files)
	}
	if !strings.Contains(string(e2.Blocks[5].Input), `"subagent_type":"explore"`) {
		t.Fatalf("Agent input not normalized: %s", e2.Blocks[5].Input)
	}
	// 检查 toolResult 正常与出错
	if entries[2].Blocks[0].T != "tool_result" || entries[2].Blocks[0].IsError || entries[2].Blocks[0].Text != "On branch main" {
		t.Fatalf("entry[2] = %+v", entries[2])
	}
	if entries[3].Blocks[0].T != "tool_result" || !entries[3].Blocks[0].IsError || entries[3].Blocks[0].Text != "ENOENT" {
		t.Fatalf("entry[3] = %+v", entries[3])
	}
	// steering user -> Mid: true
	if entries[4].Role != "user" || !entries[4].Mid {
		t.Fatalf("steering entry = %+v", entries[4])
	}
	// compaction + custom_message
	if entries[5].Role != "note" || entries[5].Blocks[0].Text != "上下文已压缩" {
		t.Fatalf("compaction entry = %+v", entries[5])
	}
	if entries[6].Role != "note" || entries[6].Blocks[0].Text != "plugin notice" {
		t.Fatalf("custom_message entry = %+v", entries[6])
	}
	// e9 继承 model_change 后的 openai/gpt-5
	if entries[7].Role != "assistant" || entries[7].Model != "openai/gpt-5" {
		t.Fatalf("entry[7] = %+v", entries[7])
	}

	// 测试 limit 截断
	limited, trunc, err := readOmpEntries(p, 3)
	if err != nil || !trunc || len(limited) != 3 || limited[2].Blocks[0].Text != "全部检查完了" {
		t.Fatalf("limited read = len %d trunc=%v err=%v", len(limited), trunc, err)
	}

	// 测试末尾条目 activeLeafId 切回到 e_dead 分支（符合上游 oh-my-pi 语义）
	pLeaf := filepath.Join(dir, "leaf.jsonl")
	writeOmpLines(t, pLeaf,
		`{"type":"session","version":3,"id":"tree-2","cwd":"/tmp/repo"}`,
		`{"type":"message","id":"e1","parentId":null,"message":{"role":"user","content":"hi"}}`,
		`{"type":"message","id":"e_dead","parentId":"e1","message":{"role":"assistant","content":[{"type":"text","text":"picked branch"}],"stopReason":"stop"}}`,
		`{"type":"message","id":"e2","parentId":"e1","message":{"role":"assistant","content":[{"type":"text","text":"other branch"}],"stopReason":"stop"}}`,
		`{"type":"label","id":"l1","parentId":"e2","activeLeafId":"e_dead"}`,
	)
	leafEntries, _, err := readOmpEntries(pLeaf, 0)
	if err != nil || len(leafEntries) != 2 || leafEntries[1].Blocks[0].Text != "picked branch" {
		t.Fatalf("activeLeafId branch mismatch: %+v err=%v", leafEntries, err)
	}
}

func TestReadOmpLiveAndPlan(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "live.jsonl")

	// 1. 工具运行中
	writeOmpLines(t, p,
		`{"type":"session","version":3,"id":"live-1","cwd":"/tmp/proj"}`,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-22T10:00:00Z","message":{"role":"user","content":"run tests"}}`,
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-22T10:00:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","stopReason":"toolUse","usage":{"input":10000,"cacheRead":30000,"cacheWrite":0,"output":500},"content":[{"type":"toolCall","id":"t1","name":"bash","arguments":{"command":"go test ./..."}}]}}`,
	)
	live := readOmpLive(p)
	if !live.open || len(live.calls) != 1 || live.model != "anthropic/claude-sonnet-4-5" || live.ctxUsed != 40000 || live.ctxMax != 200000 {
		t.Fatalf("open tool live mismatch: %+v", live)
	}
	act, doing := live.doing()
	if !strings.HasPrefix(act, "tool:") || !strings.Contains(doing, "go test") {
		t.Fatalf("doing() = (%q, %q)", act, doing)
	}

	// 2. 完成一轮
	writeOmpLines(t, p,
		`{"type":"session","version":3,"id":"live-1","cwd":"/tmp/proj"}`,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-22T10:00:00Z","message":{"role":"user","content":"run tests"}}`,
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-22T10:00:02Z","message":{"role":"assistant","provider":"google","model":"gemini-2.5-pro","stopReason":"stop","usage":{"input":50000,"cacheRead":0,"output":200},"content":[{"type":"text","text":"All tests passed."}]}}`,
	)
	future := time.Now().Add(time.Second)
	_ = os.Chtimes(p, future, future)
	live = readOmpLive(p)
	if live.open || live.lastMsg != "All tests passed." || live.ctxMax != 1_000_000 {
		t.Fatalf("completed live mismatch: %+v", live)
	}

	// 3. 中断
	writeOmpLines(t, p,
		`{"type":"session","version":3,"id":"live-1","cwd":"/tmp/proj"}`,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-22T10:00:00Z","message":{"role":"user","content":"long task"}}`,
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-22T10:00:03Z","message":{"role":"assistant","stopReason":"aborted","content":[]}}`,
	)
	future = future.Add(time.Second)
	_ = os.Chtimes(p, future, future)
	live = readOmpLive(p)
	if live.open || !live.abort || live.errMsg != "" {
		t.Fatalf("aborted live mismatch: %+v", live)
	}

	// 4. 出错（且本轮已跑完过工具：worked=true）
	writeOmpLines(t, p,
		`{"type":"session","version":3,"id":"live-1","cwd":"/tmp/proj"}`,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-22T10:00:00Z","message":{"role":"user","content":"fix it"}}`,
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-22T10:00:01Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"t1","name":"read","arguments":{"path":"a.go"}}]}}`,
		`{"type":"message","id":"tr1","parentId":"a1","timestamp":"2026-12-22T10:00:02Z","message":{"role":"toolResult","toolCallId":"t1","toolName":"read","content":"package main"}}`,
		`{"type":"message","id":"a2","parentId":"tr1","timestamp":"2026-12-22T10:00:05Z","message":{"role":"assistant","stopReason":"error","errorMessage":"529 Overloaded: provider temporarily unavailable","content":[]}}`,
	)
	future = future.Add(time.Second)
	_ = os.Chtimes(p, future, future)
	live = readOmpLive(p)
	if live.open || live.fail == nil || !live.fail.worked || !strings.Contains(live.errMsg, "529") {
		t.Fatalf("error live mismatch: %+v", live)
	}

	// 5. ompPlan 瞬态错误分类
	retryableMsgs := []string{
		"529 Overloaded: model is at capacity",
		"HTTP 502 Bad Gateway",
		"internal_server_error from upstream",
		"stream ended unexpectedly: unexpected EOF",
		"network error: ECONNRESET",
		"request timed out",
	}
	for _, msg := range retryableMsgs {
		if _, ok := ompPlan(msg); !ok {
			t.Errorf("ompPlan(%q) = false, want true", msg)
		}
	}
	nonRetryableMsgs := []string{
		"",
		"401 Unauthorized: invalid_api_key",
		"HTTP 400 Bad Request: invalid_request_error",
		"insufficient_quota: billing limit reached",
		"context_length_exceeded: maximum context window",
		"permission_denied",
	}
	for _, msg := range nonRetryableMsgs {
		if plan, ok := ompPlan(msg); ok {
			t.Errorf("ompPlan(%q) = %+v, want false", msg, plan)
		}
	}
}

func TestOmpPaneParsing(t *testing.T) {
	idleBoxed := strings.Join([]string{
		"Done editing server/omp.go.",
		"",
		"────────────────────────────────────────────────────────────",
		"❯ ",
		"────────────────────────────────────────────────────────────",
		"anthropic/claude-sonnet-4-5 · high · write",
	}, "\n")
	if !ompInputReady(idleBoxed) {
		t.Fatal("boxed idle pane should be input ready")
	}
	if ready, dlg := ompScreen(idleBoxed); !ready || dlg != nil {
		t.Fatalf("boxed idle ompScreen = (%v, %+v)", ready, dlg)
	}
	if m, e, mode := ompFooter(idleBoxed); m != "anthropic/claude-sonnet-4-5" || e != "high" || mode != "write" {
		t.Fatalf("ompFooter = (%q, %q, %q)", m, e, mode)
	}

	// 淡色 / 灰色占位符不算用户输入；真打的字算
	dimStyled := "────────────────────────────────────────\n❯ \x1b[2mType a message...\x1b[0m\n────────────────────────────────────────\n"
	grayStyled := "────────────────────────────────────────\n❯ \x1b[90mAsk anything...\x1b[0m\n────────────────────────────────────────\n"
	typedStyled := "────────────────────────────────────────\n❯ hello omp\n────────────────────────────────────────\n"
	if got := ompPromptText(dimStyled); got != "" {
		t.Fatalf("dim placeholder = %q, want empty", got)
	}
	if got := ompPromptText(grayStyled); got != "" {
		t.Fatalf("gray placeholder = %q, want empty", got)
	}
	if got := ompPromptText(typedStyled); got != "hello omp" {
		t.Fatalf("typed prompt = %q, want %q", got, "hello omp")
	}

	// 编号权限确认框
	numApprove := strings.Join([]string{
		"Tool Approval",
		"────────────────────────────────────────",
		"  bash: rm -rf /tmp/demo",
		"Allow bash to run this command?",
		"",
		"❯ 1. Allow once",
		"  2. Allow for session",
		"  3. Deny",
		"",
		"↑/↓ navigate · enter confirm · esc cancel",
	}, "\n")
	if ompInputReady(numApprove) {
		t.Fatal("numbered approval pane must not be input ready")
	}
	ready, dlg := ompScreen(numApprove)
	if ready || dlg == nil {
		t.Fatalf("ompScreen(numApprove) = (%v, %+v)", ready, dlg)
	}
	if dlg.Approve != 1 || dlg.Cursor != 0 || len(dlg.Options) != 3 || dlg.Title != "Tool Approval" || !strings.Contains(dlg.Question, "Allow bash") {
		t.Fatalf("numbered dialog mismatch: %+v", dlg)
	}

	// 无编号权限确认框
	bulletApprove := strings.Join([]string{
		"Allow tool execution?",
		"  edit server/main.go",
		"",
		"> Allow once",
		"  Allow for session",
		"  Deny",
		"",
		"enter confirm · esc cancel",
	}, "\n")
	ready, dlg = ompScreen(bulletApprove)
	if ready || dlg == nil || dlg.Approve != 1 || len(dlg.Options) != 3 {
		t.Fatalf("bullet dialog mismatch: ready=%v dlg=%+v", ready, dlg)
	}

	// 普通模型选择框不应设置 Approve
	modelPicker := strings.Join([]string{
		"Select Model",
		"────────────────────────────────────────",
		"❯ 1. anthropic/claude-opus-4-5    Best reasoning",
		"  2. openai/gpt-5                 Fast coding",
		"  3. google/gemini-2.5-pro        1M context",
		"",
		"enter select · esc cancel",
	}, "\n")
	ready, dlg = ompScreen(modelPicker)
	if ready || dlg == nil || dlg.Approve != 0 || len(dlg.Options) != 3 || dlg.Options[0].Desc != "Best reasoning" {
		t.Fatalf("model picker dialog mismatch: ready=%v dlg=%+v", ready, dlg)
	}
}

func TestOmpSyncLockedIncrementalAndBranchReset(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "chat.jsonl")
	writeOmpLines(t, p,
		`{"type":"title","v":1,"title":"Initial  ","source":"auto","pad":"    "}`,
		`{"type":"session","version":3,"id":"sync-1","cwd":"/tmp/proj"}`,
		`{"type":"message","id":"e1","parentId":null,"timestamp":"2026-12-22T10:00:00Z","message":{"role":"user","content":"hello"}}`,
	)

	rm := &room{name: "om-test"}
	rm.outbox = []outMsg{{QueuedMsg: QueuedMsg{ID: "o1", Text: "hello"}}}

	added, reset, _ := rm.syncOmpLocked(p)
	if !reset || len(added) != 1 || !rm.turnOpen || len(rm.outbox) != 0 {
		t.Fatalf("initial sync = added:%d reset:%v open:%v outbox:%d", len(added), reset, rm.turnOpen, len(rm.outbox))
	}

	// 追加助手回复（线性增量，不应 reset）
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"message","id":"e2","parentId":"e1","timestamp":"2026-12-22T10:00:05Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"hi there"}]}}` + "\n")
	_ = f.Close()

	added, reset, turns := rm.syncOmpLocked(p)
	if reset || len(added) != 1 || rm.turnOpen || len(turns) != 1 || turns[0] != 5000 {
		t.Fatalf("append sync = added:%d reset:%v open:%v turns:%v", len(added), reset, rm.turnOpen, turns)
	}

	// 追加分支跳转（parentId 指回 e1）：应触发 reset 并丢弃 e2
	f, err = os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"message","id":"e3","parentId":"e1","timestamp":"2026-12-22T10:00:10Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"rewound reply"}]}}` + "\n")
	_ = f.Close()

	added, reset, _ = rm.syncOmpLocked(p)
	if !reset || len(added) != 2 || len(rm.entries) != 2 || rm.entries[1].Blocks[0].Text != "rewound reply" {
		t.Fatalf("branch rewind sync = reset:%v added:%d entries:%+v", reset, len(added), rm.entries)
	}
}

func TestOmpChatCommand(t *testing.T) {
	ompDir := t.TempDir()
	s := ompTestServer(t, ompDir)
	s.cfg.OmpBin = "/usr/local/bin/omp"

	cmdNew := s.ompChatCommand("", "sess-new-1234", ChatStart{
		Agent:          agentOmp,
		Model:          "anthropic/claude-sonnet-4-5",
		Effort:         "high",
		PermissionMode: "write",
	})
	wantPrefix := "env -u TMUX -u TMUX_PANE OMP_AGENT_DIR=" + shq(ompDir) + " PI_CODING_AGENT_DIR=" + shq(ompDir) + " '/usr/local/bin/omp'"
	for _, want := range []string{
		wantPrefix,
		"--model 'anthropic/claude-sonnet-4-5'",
		"--thinking 'high'",
		"--approval-mode write",
		"--session-id 'sess-new-1234'",
	} {
		if !strings.Contains(cmdNew, want) {
			t.Errorf("cmdNew missing %q: %s", want, cmdNew)
		}
	}

	// OmpDir 为空时不注入自定义目录环境变量
	sNoDir := ompTestServer(t, "")
	sNoDir.cfg.OmpBin = "/usr/local/bin/omp"
	cmdNoDir := sNoDir.ompChatCommand("", "sess-plain", ChatStart{Agent: agentOmp})
	if !strings.HasPrefix(cmdNoDir, "env -u TMUX -u TMUX_PANE '/usr/local/bin/omp'") {
		t.Errorf("cmdNoDir unexpected prefix: %s", cmdNoDir)
	}

	cmdResume := s.ompChatCommand("sess-old-5678", "", ChatStart{
		Agent:          agentOmp,
		Model:          "default",
		PermissionMode: "yolo",
	})
	if strings.Contains(cmdResume, "--model") || strings.Contains(cmdResume, "--session-id") {
		t.Errorf("cmdResume should omit default model and session-id: %s", cmdResume)
	}
	if !strings.Contains(cmdResume, "--yolo") || !strings.Contains(cmdResume, "--resume 'sess-old-5678'") {
		t.Errorf("cmdResume mismatch: %s", cmdResume)
	}
	if !validOmpMode("always-ask-cached") || validOmpMode("bogus") {
		t.Fatal("validOmpMode check failed")
	}
}

func TestOmpCatalogAndResolve(t *testing.T) {
	ompDir := t.TempDir()
	s := ompTestServer(t, ompDir)

	_ = os.WriteFile(filepath.Join(ompDir, "settings.json"), []byte(`{
		"defaultProvider": "anthropic",
		"defaultModel": "claude-sonnet-4-5",
		"defaultThinkingLevel": "high"
	}`), 0o600)
	_ = os.WriteFile(filepath.Join(ompDir, "models.json"), []byte(`{
		"providers": {
			"anthropic": {
				"models": [
					{"id": "claude-sonnet-4-5", "name": "Claude Sonnet 4.5", "reasoning": true, "contextWindow": 200000}
				]
			},
			"openai": {
				"models": [
					{"id": "gpt-5", "name": "GPT-5", "reasoning": true, "contextWindow": 400000}
				]
			}
		}
	}`), 0o600)

	raw := s.ompCatalog()
	var cat struct {
		Models []struct {
			Value                 string   `json:"value"`
			DisplayName           string   `json:"displayName"`
			ResolvedModel         string   `json:"resolvedModel"`
			SupportedEffortLevels []string `json:"supportedEffortLevels"`
			DefaultEffort         string   `json:"defaultEffort"`
		} `json:"models"`
		Commands []struct {
			Name string `json:"name"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(raw, &cat); err != nil {
		t.Fatalf("invalid catalog json: %v (%s)", err, string(raw))
	}
	if len(cat.Models) != 3 || cat.Models[0].Value != "default" || cat.Models[0].ResolvedModel != "anthropic/claude-sonnet-4-5" || cat.Models[0].DefaultEffort != "high" {
		t.Fatalf("catalog models mismatch: %+v", cat.Models)
	}
	if len(cat.Models[0].SupportedEffortLevels) != len(ompEffortLevels) {
		t.Fatalf("effort levels mismatch: %+v", cat.Models[0].SupportedEffortLevels)
	}
	if len(cat.Commands) < 8 {
		t.Fatalf("commands too short: %+v", cat.Commands)
	}

	if slug, eff, ok := s.ompResolve("default"); !ok || slug != "anthropic/claude-sonnet-4-5" || eff != "high" {
		t.Fatalf("ompResolve(default) = (%q, %q, %v)", slug, eff, ok)
	}
	if slug, _, ok := s.ompResolve("gpt-5"); !ok || slug != "openai/gpt-5" {
		t.Fatalf("ompResolve(gpt-5) = (%q, %v)", slug, ok)
	}
	if _, _, ok := s.ompResolve("nonexistent-model"); ok {
		t.Fatal("ompResolve(nonexistent-model) should be false")
	}

	// 验证 RPC get_available_models 应答解析
	rpcLine := []byte(`{"id":"1","type":"response","command":"get_available_models","success":true,"data":{"models":[{"provider":"google","id":"gemini-2.5-pro","name":"Gemini 2.5 Pro"}]}}`)
	ms, ok := parseOmpRPCModels(rpcLine)
	if !ok || len(ms) != 1 || ms[0].Slug != "google/gemini-2.5-pro" {
		t.Fatalf("parseOmpRPCModels = (%+v, %v)", ms, ok)
	}

	// 验证 config.yml 解析
	ym, ye := parseOmpConfigYAML([]byte("modelRoles:\n  default: openai/gpt-5\nthinkingLevel: xhigh\n"))
	if ym != "openai/gpt-5" || ye != "xhigh" {
		t.Fatalf("parseOmpConfigYAML = (%q, %q)", ym, ye)
	}
}

func TestOmpSubagentsAndWriteOmpAgent(t *testing.T) {
	ompDir := t.TempDir()
	s := ompTestServer(t, ompDir)
	sessDir := filepath.Join(ompDir, "sessions", "--tmp-proj--")
	parentPath := filepath.Join(sessDir, "2026-12-22T10-00-00-000Z_parent-1.jsonl")
	artDir := strings.TrimSuffix(parentPath, ".jsonl")

	writeOmpLines(t, parentPath,
		`{"type":"session","version":3,"id":"parent-1","cwd":"/tmp/proj"}`,
		`{"type":"message","id":"m1","parentId":null,"timestamp":"2026-12-22T10:00:00Z","message":{"role":"user","content":"delegate"}}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-22T10:00:01Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"call-sub-1","name":"task","arguments":{"agent":"research","description":"inspect auth","prompt":"read auth.go"}}]}}`,
	)

	// 活跃子代理文件（open=true）
	subOpen := filepath.Join(artDir, "call-sub-1.jsonl")
	writeOmpLines(t, subOpen,
		`{"type":"session","version":3,"id":"sub-open-1","title":"Inspect Auth","cwd":"/tmp/proj","timestamp":"2026-12-22T10:00:02Z"}`,
		`{"type":"message","id":"s1","parentId":null,"timestamp":"2026-12-22T10:00:02Z","message":{"role":"user","content":"read auth.go"}}`,
		`{"type":"message","id":"s2","parentId":"s1","timestamp":"2026-12-22T10:00:03Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"st1","name":"read","arguments":{"path":"auth.go"}}]}}`,
	)
	// 已完成子代理文件（open=false）：ompTasks 应跳过，但 writeOmpAgent 仍可查历史
	subDone := filepath.Join(artDir, "sub-done-2.jsonl")
	writeOmpLines(t, subDone,
		`{"type":"session","version":3,"id":"sub-done-2","title":"Done Sub","cwd":"/tmp/proj"}`,
		`{"type":"message","id":"d1","parentId":null,"message":{"role":"user","content":"check"}}`,
		`{"type":"message","id":"d2","parentId":"d1","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"all clear"}]}}`,
	)
	// 隐藏文件应被忽略
	writeOmpLines(t, filepath.Join(artDir, ".hidden.jsonl"), `{"type":"session","version":3,"id":"h","cwd":"/tmp/proj"}`)

	files := ompSubagentFiles(parentPath)
	if len(files) != 2 {
		t.Fatalf("ompSubagentFiles got %d, want 2: %v", len(files), files)
	}

	_, rd, _, err := readOmpEntriesWithReader(parentPath, false)
	if err != nil {
		t.Fatal(err)
	}
	tasks := s.ompTasks(&rd, parentPath)
	if len(tasks) != 1 || tasks[0].ToolUseID != "call-sub-1" || tasks[0].AgentID != "sub-open-1" || tasks[0].Type != "research" {
		t.Fatalf("ompTasks mismatch: %+v", tasks)
	}

	// writeOmpAgent 按 tool= 查询分页
	req := httptest.NewRequest(http.MethodGet, "/api/session/agent?agent=omp&tool=call-sub-1", nil)
	rec := httptest.NewRecorder()
	s.writeOmpAgent(rec, req, parentPath, "/tmp/proj")
	if rec.Code != http.StatusOK {
		t.Fatalf("writeOmpAgent(tool) status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		AgentID string `json:"agentId"`
		Page    page   `json:"page"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.AgentID != "sub-open-1" || len(resp.Page.Entries) != 2 {
		t.Fatalf("writeOmpAgent(tool) resp=%+v err=%v", resp, err)
	}

	// writeOmpAgent 按 ids= 查询工具详情
	reqTools := httptest.NewRequest(http.MethodGet, "/api/session/agent?agent=sub-open-1&ids=st1", nil)
	recTools := httptest.NewRecorder()
	s.writeOmpAgent(recTools, reqTools, parentPath, "/tmp/proj")
	if recTools.Code != http.StatusOK || !strings.Contains(recTools.Body.String(), `"file_path":"auth.go"`) {
		t.Fatalf("writeOmpAgent(ids) status=%d body=%s", recTools.Code, recTools.Body.String())
	}

	// writeOmpAgent 找不到时回 404
	req404 := httptest.NewRequest(http.MethodGet, "/api/session/agent?agent=../etc/passwd", nil)
	rec404 := httptest.NewRecorder()
	s.writeOmpAgent(rec404, req404, parentPath, "/tmp/proj")
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("writeOmpAgent traversal status=%d, want 404", rec404.Code)
	}
}

func TestOmpArgsHelpers(t *testing.T) {
	if got := ompArgsSessionHint([]string{"omp", "--resume", "abc-123"}); got != "abc-123" {
		t.Fatalf("hint --resume = %q", got)
	}
	if got := ompArgsSessionHint([]string{"omp", "-r=def-456"}); got != "def-456" {
		t.Fatalf("hint -r= = %q", got)
	}
	if got := ompArgsSessionHint([]string{"omp", "--session-id", "sid-789"}); got != "sid-789" {
		t.Fatalf("hint --session-id = %q", got)
	}
	m, e, mode := ompArgsSettings([]string{"omp", "--model=anthropic/claude-opus-4-5", "--thinking", "xhigh", "--yolo"})
	if m != "anthropic/claude-opus-4-5" || e != "xhigh" || mode != "yolo" {
		t.Fatalf("ompArgsSettings = (%q, %q, %q)", m, e, mode)
	}
	_, _, mode2 := ompArgsSettings([]string{"omp", "--approval-mode=always-ask-cached"})
	if mode2 != "always-ask-cached" {
		t.Fatalf("ompArgsSettings approval-mode = %q", mode2)
	}
}

func TestOmpResolveSessionLeafIdSemantics(t *testing.T) {
	dir := t.TempDir()

	// 1. 文件中段出现 activeLeafId，但后面又追加了普通条目：不得冻死在中段旧 activeLeafId 上
	pMid := filepath.Join(dir, "mid-leaf.jsonl")
	writeOmpLines(t, pMid,
		`{"type":"session","version":3,"id":"leaf-mid","cwd":"/tmp/repo"}`,
		`{"type":"message","id":"e1","parentId":null,"message":{"role":"user","content":"start"}}`,
		`{"type":"message","id":"e_old","parentId":"e1","message":{"role":"assistant","content":[{"type":"text","text":"old branch"}],"stopReason":"stop"}}`,
		`{"type":"label","id":"l1","parentId":"e_old","activeLeafId":"e_old"}`,
		`{"type":"message","id":"e2","parentId":"e1","message":{"role":"assistant","content":[{"type":"text","text":"new branch"}],"stopReason":"stop"}}`,
	)
	entries, _, err := readOmpEntries(pMid, 0)
	if err != nil || len(entries) != 2 || entries[1].Blocks[0].Text != "new branch" {
		t.Fatalf("mid-file activeLeafId froze branch: entries=%+v err=%v", entries, err)
	}

	// 2. 最后一条显式设置 "activeLeafId": null → 清空活动叶（空分支）
	pNull := filepath.Join(dir, "null-leaf.jsonl")
	writeOmpLines(t, pNull,
		`{"type":"session","version":3,"id":"leaf-null","cwd":"/tmp/repo"}`,
		`{"type":"message","id":"e1","parentId":null,"message":{"role":"user","content":"hello"}}`,
		`{"type":"message","id":"e2","parentId":"e1","message":{"role":"assistant","content":[{"type":"text","text":"world"}],"stopReason":"stop"}}`,
		`{"type":"label","id":"l_clear","parentId":"e2","activeLeafId":null}`,
	)
	entries, rd, _, err := readOmpEntriesWithReader(pNull, false)
	if err != nil || len(entries) != 0 || rd.activeLeaf != "" || !rd.hasTree || rd.sessionID != "leaf-null" {
		t.Fatalf("explicit null activeLeafId mismatch: entries=%+v rd=%+v err=%v", entries, rd, err)
	}

	// 3. 最后一条指向不存在的 activeLeafId → 回退到 lastSelfSelectedLeafId（跳过其它 off-branch 条目）
	pMissing := filepath.Join(dir, "missing-leaf.jsonl")
	writeOmpLines(t, pMissing,
		`{"type":"session","version":3,"id":"leaf-miss","cwd":"/tmp/repo"}`,
		`{"type":"message","id":"e1","parentId":null,"message":{"role":"user","content":"q1"}}`,
		`{"type":"message","id":"e2","parentId":"e1","message":{"role":"assistant","content":[{"type":"text","text":"self-selected"}],"stopReason":"stop"}}`,
		`{"type":"label","id":"l1","parentId":"e2","activeLeafId":"e1"}`,
		`{"type":"label","id":"l2","parentId":"e2","activeLeafId":"nonexistent-node"}`,
	)
	entries, _, err = readOmpEntries(pMissing, 0)
	if err != nil || len(entries) != 2 || entries[1].Blocks[0].Text != "self-selected" {
		t.Fatalf("missing activeLeafId fallback mismatch: entries=%+v err=%v", entries, err)
	}

	// 4. 根级分支回退（新条目 parentId: null）：readOmpEntries 与 syncOmpLocked 均重置为新根分支
	pRoot := filepath.Join(dir, "root-rewind.jsonl")
	writeOmpLines(t, pRoot,
		`{"type":"session","version":3,"id":"leaf-root","cwd":"/tmp/repo"}`,
		`{"type":"message","id":"r1","parentId":null,"timestamp":"2026-12-22T10:00:00Z","message":{"role":"user","content":"old root"}}`,
		`{"type":"message","id":"a1","parentId":"r1","timestamp":"2026-12-22T10:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"old answer"}],"stopReason":"stop"}}`,
	)
	rm := &room{name: "om-root"}
	if added, reset, _ := rm.syncOmpLocked(pRoot); !reset || len(added) != 2 {
		t.Fatalf("initial root sync failed: reset=%v len=%d", reset, len(added))
	}
	f, err := os.OpenFile(pRoot, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"message","id":"r2","parentId":null,"timestamp":"2026-12-22T10:00:05Z","message":{"role":"user","content":"brand new root"}}` + "\n")
	_ = f.Close()

	added, reset, _ := rm.syncOmpLocked(pRoot)
	if !reset || len(added) != 1 || added[0].Blocks[0].Text != "brand new root" {
		t.Fatalf("root-level rewind sync mismatch: reset=%v added=%+v", reset, added)
	}
}

func TestOmpSyncSameSizeRewriteAndOutboxBranchReconcile(t *testing.T) {
	dir := t.TempDir()

	// 1. 同大小原地改写 activeLeafId：size 不变、mtime 变化 → 触发 reset 切分支
	pSame := filepath.Join(dir, "same-size.jsonl")
	writeOmpLines(t, pSame,
		`{"type":"title","v":1,"title":"SameSize","pad":"    "}`,
		`{"type":"session","version":3,"id":"same-1","cwd":"/tmp/repo"}`,
		`{"type":"message","id":"u1","parentId":null,"message":{"role":"user","content":"hi"}}`,
		`{"type":"message","id":"b1","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"branch-one"}],"stopReason":"stop"}}`,
		`{"type":"message","id":"b2","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"branch-two"}],"stopReason":"stop"}}`,
		`{"type":"label","id":"l1","parentId":"b2","activeLeafId":"b1"}`,
	)
	rm := &room{name: "om-same"}
	if added, reset, _ := rm.syncOmpLocked(pSame); !reset || len(added) != 2 || added[1].Blocks[0].Text != "branch-one" {
		t.Fatalf("initial same-size sync mismatch: reset=%v added=%+v", reset, added)
	}
	fi1, err := os.Stat(pSame)
	if err != nil {
		t.Fatal(err)
	}
	// 仅原地改写 title 槽（同大小、mtime 变大）：不应触发 reset
	writeOmpLines(t, pSame,
		`{"type":"title","v":1,"title":"Renamed ","pad":"    "}`,
		`{"type":"session","version":3,"id":"same-1","cwd":"/tmp/repo"}`,
		`{"type":"message","id":"u1","parentId":null,"message":{"role":"user","content":"hi"}}`,
		`{"type":"message","id":"b1","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"branch-one"}],"stopReason":"stop"}}`,
		`{"type":"message","id":"b2","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"branch-two"}],"stopReason":"stop"}}`,
		`{"type":"label","id":"l1","parentId":"b2","activeLeafId":"b1"}`,
	)
	t1 := fi1.ModTime().Add(2 * time.Second)
	_ = os.Chtimes(pSame, t1, t1)
	if added, reset, _ := rm.syncOmpLocked(pSame); reset || len(added) != 0 {
		t.Fatalf("title-slot same-size rewrite should not reset: reset=%v added=%+v", reset, added)
	}
	// 原地改写 activeLeafId 从 "b1" → "b2"（字节数完全一致、mtime 变化）：必须触发 reset 并切到 branch-two
	writeOmpLines(t, pSame,
		`{"type":"title","v":1,"title":"Renamed ","pad":"    "}`,
		`{"type":"session","version":3,"id":"same-1","cwd":"/tmp/repo"}`,
		`{"type":"message","id":"u1","parentId":null,"message":{"role":"user","content":"hi"}}`,
		`{"type":"message","id":"b1","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"branch-one"}],"stopReason":"stop"}}`,
		`{"type":"message","id":"b2","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"branch-two"}],"stopReason":"stop"}}`,
		`{"type":"label","id":"l1","parentId":"b2","activeLeafId":"b2"}`,
	)
	t2 := t1.Add(2 * time.Second)
	_ = os.Chtimes(pSame, t2, t2)
	fi2, _ := os.Stat(pSame)
	if fi2.Size() != fi1.Size() {
		t.Fatalf("test setup error: sizes differ %d vs %d", fi2.Size(), fi1.Size())
	}
	added, reset, _ := rm.syncOmpLocked(pSame)
	if !reset || len(added) != 2 || added[1].Blocks[0].Text != "branch-two" {
		t.Fatalf("same-size activeLeafId rewrite failed: reset=%v added=%+v", reset, added)
	}

	// 2. 分支切换 [U1, U2] -> [U1, U3]（用户条数相同=2）：新分支的 U3 必须从 outbox 消掉，已见过的 U1 不得重复消费新 outbox
	pOutbox := filepath.Join(dir, "outbox-branch.jsonl")
	writeOmpLines(t, pOutbox,
		`{"type":"session","version":3,"id":"ob-1","cwd":"/tmp/repo"}`,
		`{"type":"message","id":"u1","parentId":null,"message":{"role":"user","content":"first msg"}}`,
		`{"type":"message","id":"a1","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"r1"}],"stopReason":"stop"}}`,
		`{"type":"message","id":"u2","parentId":"a1","message":{"role":"user","content":"second msg"}}`,
		`{"type":"message","id":"a2","parentId":"u2","message":{"role":"assistant","content":[{"type":"text","text":"r2"}],"stopReason":"stop"}}`,
	)
	rm2 := &room{name: "om-outbox"}
	if _, reset, _ := rm2.syncOmpLocked(pOutbox); !reset || rm2.omp.users != 2 {
		t.Fatalf("initial outbox branch sync failed: users=%d", rm2.omp.users)
	}
	rm2.outbox = []outMsg{
		{QueuedMsg: QueuedMsg{ID: "o-dup-u1", Text: "first msg"}},
		{QueuedMsg: QueuedMsg{ID: "o-u3", Text: "third msg on new branch"}},
	}
	f, err := os.OpenFile(pOutbox, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"message","id":"u3","parentId":"a1","message":{"role":"user","content":"third msg on new branch"}}` + "\n")
	_ = f.Close()

	added, reset, _ = rm2.syncOmpLocked(pOutbox)
	if !reset || len(added) != 3 {
		t.Fatalf("branch switch sync failed: reset=%v len=%d", reset, len(added))
	}
	if len(rm2.outbox) != 1 || rm2.outbox[0].ID != "o-dup-u1" {
		t.Fatalf("outbox reconciliation mismatch after same-count branch switch: outbox=%+v", rm2.outbox)
	}
}

func TestOmpLiveBranchAwareAndTruncatedSafety(t *testing.T) {
	dir := t.TempDir()

	// 1. 非活动兄弟分支上有未结束工具调用与报错，活动分支已完成 → readOmpLive 不得报 open / error / fail
	pBranch := filepath.Join(dir, "live-branch.jsonl")
	writeOmpLines(t, pBranch,
		`{"type":"session","version":3,"id":"lb-1","cwd":"/tmp/repo"}`,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-22T10:00:00Z","message":{"role":"user","content":"start"}}`,
		`{"type":"message","id":"a_err","parentId":"u1","timestamp":"2026-12-22T10:00:01Z","message":{"role":"assistant","stopReason":"error","errorMessage":"529 Overloaded","content":[]}}`,
		`{"type":"message","id":"a_open","parentId":"u1","timestamp":"2026-12-22T10:00:02Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"c_dead","name":"bash","arguments":{"command":"sleep 999"}}]}}`,
		`{"type":"message","id":"a_ok","parentId":"u1","timestamp":"2026-12-22T10:00:03Z","message":{"role":"assistant","provider":"openrouter","model":"anthropic/claude-sonnet-4","stopReason":"stop","content":[{"type":"text","text":"all good on active branch"}]}}`,
		`{"type":"thinking_level_change","id":"t_off","parentId":"a_ok","timestamp":"2026-12-22T10:00:04Z","thinkingLevel":null}`,
	)
	live := readOmpLive(pBranch)
	if live.open || len(live.calls) != 0 || live.errMsg != "" || live.fail != nil {
		t.Fatalf("inactive sibling branch leaked into readOmpLive: %+v", live)
	}
	if live.lastMsg != "all good on active branch" || live.model != "openrouter/anthropic/claude-sonnet-4" || live.effort != "off" {
		t.Fatalf("active branch live state mismatch: %+v", live)
	}

	// 2. activeLeafId 指向 1MB 尾部之外的早先完成节点（尾部全是兄弟分支的报错）→ 回退全量读取后仍应为 idle
	pFar := filepath.Join(dir, "live-far-leaf.jsonl")
	var farLines []string
	farLines = append(farLines,
		`{"type":"session","version":3,"id":"lb-far","cwd":"/tmp/repo"}`,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-22T10:00:00Z","message":{"role":"user","content":"start"}}`,
		`{"type":"message","id":"a_early","parentId":"u1","timestamp":"2026-12-22T10:00:01Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"early clean answer"}]}}`,
	)
	pad := strings.Repeat("x", 80<<10)
	prev := "u1"
	for i := 0; i < 16; i++ { // >1.2MB 的非活动兄弟分支，把 a_early 挤出 1MB 尾部
		id := "dead-" + string(rune('a'+i))
		farLines = append(farLines, `{"type":"message","id":"`+id+`","parentId":"`+prev+`","timestamp":"2026-12-22T10:01:00Z","message":{"role":"assistant","stopReason":"error","errorMessage":"502 Bad Gateway","content":[{"type":"text","text":"`+pad+`"}]}}`)
		prev = id
	}
	farLines = append(farLines, `{"type":"label","id":"l_back","parentId":"`+prev+`","activeLeafId":"a_early"}`)
	writeOmpLines(t, pFar, farLines...)
	liveFar := readOmpLive(pFar)
	if liveFar.open || liveFar.errMsg != "" || liveFar.fail != nil || liveFar.lastMsg != "early clean answer" {
		t.Fatalf("far activeLeafId fallback mismatch: %+v", liveFar)
	}

	// 3. 尾部截断且无消息条目（仅 metadata）的陈旧文件不得盲目判 open=true
	pStale := filepath.Join(dir, "live-stale-trunc.jsonl")
	var staleLines []string
	staleLines = append(staleLines, `{"type":"session","version":3,"id":"lb-stale","cwd":"/tmp/repo"}`)
	for i := 0; i < 16; i++ {
		staleLines = append(staleLines, `{"type":"custom","payload":"`+pad+`"}`)
	}
	writeOmpLines(t, pStale, staleLines...)
	old := time.Now().Add(-30 * time.Minute)
	_ = os.Chtimes(pStale, old, old)
	liveStale := readOmpLive(pStale)
	if liveStale.open {
		t.Fatalf("stale truncated file must not report open=true: %+v", liveStale)
	}
}

func TestOmpDockedApprovalStrictApproveAndBoxPrompt(t *testing.T) {
	// 1. 审批弹窗停靠在可见输入框上方（编号形式）→ ompScreen 必须先返回 ready=false, dlg!=nil, Approve=1
	dockedNumbered := strings.Join([]string{
		"Tool Approval",
		"────────────────────────────────────────",
		"  bash: rm -rf /tmp/demo",
		"Allow bash to run this command?",
		"",
		"❯ 1. Allow once",
		"  2. Allow for session",
		"  3. Deny",
		"────────────────────────────────────────",
		"❯ ",
		"────────────────────────────────────────",
		"anthropic/claude-sonnet-4-5 · high · write",
	}, "\n")
	ready, dlg := ompScreen(dockedNumbered)
	if ready || dlg == nil || dlg.Approve != 1 || len(dlg.Options) != 3 {
		t.Fatalf("docked numbered approval mismatch: ready=%v dlg=%+v", ready, dlg)
	}

	// 2. 审批弹窗停靠在带占位符文字的输入框上方（无编号形式）
	dockedBullet := strings.Join([]string{
		"Allow tool: edit",
		"  server/omp.go",
		"❯ Allow once",
		"  Allow for session",
		"  Deny",
		"────────────────────────────────────────",
		"❯ Type a message...",
		"────────────────────────────────────────",
	}, "\n")
	ready, dlg = ompScreen(dockedBullet)
	if ready || dlg == nil || dlg.Approve != 1 || len(dlg.Options) != 3 {
		t.Fatalf("docked bullet approval mismatch: ready=%v dlg=%+v", ready, dlg)
	}

	// 3. 无光标停靠在输入框横线上方的行内审批块（[y] Approve  [n] Deny）→ ompInlineKind + 快捷键提取
	dockedInline := strings.Join([]string{
		"I will run the migration script.",
		"╭────────────────────────────────────────╮",
		"│ Allow tool: bash                       │",
		"│ Run command: ./migrate.sh              │",
		"│ [y] Approve  [n] Deny                  │",
		"╰────────────────────────────────────────╯",
		"──────────────────────────────────────────",
		"❯ ",
		"──────────────────────────────────────────",
	}, "\n")
	ready, dlg = ompScreen(dockedInline)
	if ready || dlg == nil || dlg.Approve != 1 || dlg.Kind != ompInlineKind || dlg.Cursor != -1 || len(dlg.Options) != 2 || dlg.Title != "Allow tool: bash" {
		t.Fatalf("docked inline approval mismatch: ready=%v dlg=%+v", ready, dlg)
	}
	if dlg.Options[0].Key != "y" || dlg.Options[0].Label != "Approve" || dlg.Options[1].Key != "n" || dlg.Options[1].Label != "Deny" {
		t.Fatalf("docked inline hotkeys mismatch: opts=%+v", dlg.Options)
	}

	// 3b. 括号后缀快捷键（y) Approve  n) Deny）与无快捷键行内按钮（[Approve]  [Deny]）
	dockedInlineParen := strings.Join([]string{
		"╭────────────────────────────────────────╮",
		"│ Allow tool: bash                       │",
		"│ Run command: ./deploy.sh               │",
		"│ y) Approve  n) Deny                    │",
		"╰────────────────────────────────────────╯",
		"──────────────────────────────────────────",
		"❯ ",
		"──────────────────────────────────────────",
	}, "\n")
	ready, dlg = ompScreen(dockedInlineParen)
	if ready || dlg == nil || dlg.Kind != ompInlineKind || len(dlg.Options) != 2 || dlg.Options[0].Key != "y" || dlg.Options[1].Key != "n" {
		t.Fatalf("docked inline paren hotkeys mismatch: ready=%v dlg=%+v", ready, dlg)
	}

	dockedInlineNoKey := strings.Join([]string{
		"╭────────────────────────────────────────╮",
		"│ Allow tool: bash                       │",
		"│ Run command: ./deploy.sh               │",
		"│ [Approve]  [Deny]                      │",
		"╰────────────────────────────────────────╯",
		"──────────────────────────────────────────",
		"❯ ",
		"──────────────────────────────────────────",
	}, "\n")
	ready, dlg = ompScreen(dockedInlineNoKey)
	if ready || dlg == nil || dlg.Kind != ompInlineKind || dlg.Cursor != -1 || len(dlg.Options) != 2 || dlg.Options[0].Key != "" || dlg.Options[1].Key != "" {
		t.Fatalf("docked inline no-key mismatch: ready=%v dlg=%+v", ready, dlg)
	}

	// 4. 普通 Yes/No 问句（含提及 "permission" 的普通问句）：可识别为对话框，但 Approve 必须保持为 0（绝不超时自动同意）
	ordinaryYesNo := strings.Join([]string{
		"Confirm Action",
		"────────────────────────────────────────",
		"Discard your unsaved draft?",
		"",
		"❯ 1. Yes",
		"  2. No",
		"",
		"enter confirm · esc cancel",
	}, "\n")
	ready, dlg = ompScreen(ordinaryYesNo)
	if ready || dlg == nil || dlg.Approve != 0 || len(dlg.Options) != 2 {
		t.Fatalf("ordinary Yes/No must leave Approve=0: ready=%v dlg=%+v", ready, dlg)
	}

	ordinaryPermProse := strings.Join([]string{
		"Config Update",
		"────────────────────────────────────────",
		"Change file permission bit in config?",
		"",
		"❯ 1. Yes",
		"  2. No",
		"",
		"enter confirm · esc cancel",
	}, "\n")
	ready, dlg = ompScreen(ordinaryPermProse)
	if ready || dlg == nil || dlg.Approve != 0 || len(dlg.Options) != 2 {
		t.Fatalf("ordinary Yes/No mentioning permission must leave Approve=0: ready=%v dlg=%+v", ready, dlg)
	}

	planApproveDlg := strings.Join([]string{
		"Plan Review",
		"────────────────────────────────────────",
		"Ready to proceed with this plan?",
		"",
		"❯ 1. Approve plan",
		"  2. Reject",
		"",
		"enter confirm · esc cancel",
	}, "\n")
	ready, dlg = ompScreen(planApproveDlg)
	if ready || dlg == nil || dlg.Approve != 0 || len(dlg.Options) != 2 {
		t.Fatalf("plan approval must leave Approve=0: ready=%v dlg=%+v", ready, dlg)
	}

	planApprovalRequiredDlg := strings.Join([]string{
		"Plan approval required",
		"────────────────────────────────────────",
		"Proceed with this plan? Steps: edit file server/omp.go and run command go test.",
		"",
		"❯ 1. Approve",
		"  2. Reject",
		"",
		"enter confirm · esc cancel",
	}, "\n")
	ready, dlg = ompScreen(planApprovalRequiredDlg)
	if ready || dlg == nil || dlg.Approve != 0 || len(dlg.Options) != 2 {
		t.Fatalf("plan approval required with coding body must leave Approve=0: ready=%v dlg=%+v", ready, dlg)
	}

	planApprovalYesNoDlg := strings.Join([]string{
		"Plan approval",
		"────────────────────────────────────────",
		"Plan: write file a.go and run command go test. Approve plan?",
		"",
		"❯ 1. Yes",
		"  2. No",
		"",
		"enter confirm · esc cancel",
	}, "\n")
	ready, dlg = ompScreen(planApprovalYesNoDlg)
	if ready || dlg == nil || dlg.Approve != 0 || len(dlg.Options) != 2 {
		t.Fatalf("plan approval Yes/No with coding body must leave Approve=0: ready=%v dlg=%+v", ready, dlg)
	}

	bareApproveDlg := strings.Join([]string{
		"Release Confirmation",
		"────────────────────────────────────────",
		"Publish draft notes?",
		"",
		"❯ 1. Approve",
		"  2. Cancel",
		"",
		"enter confirm · esc cancel",
	}, "\n")
	ready, dlg = ompScreen(bareApproveDlg)
	if ready || dlg == nil || dlg.Approve != 0 || len(dlg.Options) != 2 {
		t.Fatalf("bare Approve without tool-permission context must leave Approve=0: ready=%v dlg=%+v", ready, dlg)
	}

	ordinaryBulletYesNo := strings.Join([]string{
		"Continue refactoring?",
		"",
		"> Yes",
		"  No",
		"",
		"enter confirm · esc cancel",
	}, "\n")
	ready, dlg = ompScreen(ordinaryBulletYesNo)
	if ready || dlg == nil || dlg.Approve != 0 {
		t.Fatalf("ordinary bullet Yes/No must leave Approve=0: ready=%v dlg=%+v", ready, dlg)
	}

	// 4b. 正向工具权限短语（Permission required / Run command）的 Yes/No 弹窗仍正确设为 Approve=1
	toolPermYesNo := strings.Join([]string{
		"Permission required",
		"────────────────────────────────────────",
		"Run command: git status",
		"",
		"❯ 1. Yes",
		"  2. No",
		"",
		"enter confirm · esc cancel",
	}, "\n")
	ready, dlg = ompScreen(toolPermYesNo)
	if ready || dlg == nil || dlg.Approve != 1 || len(dlg.Options) != 2 {
		t.Fatalf("positive tool permission Yes/No should set Approve=1: ready=%v dlg=%+v", ready, dlg)
	}

	// 5. 正常空闲窗格（含普通对话文本提到 permission/approve）仍为 ready=true, dlg=nil
	idleProse := strings.Join([]string{
		"I checked the permission check in server/auth.go.",
		"Users can approve or deny requests via the API.",
		"",
		"────────────────────────────────────────",
		"❯ ",
		"────────────────────────────────────────",
	}, "\n")
	if ready, dlg := ompScreen(idleProse); !ready || dlg != nil {
		t.Fatalf("idle prose pane falsely detected dialog: ready=%v dlg=%+v", ready, dlg)
	}

	// 6. ompPromptText 剥离右侧边框 │（空方框输入框返回空串，有字时返回原文）
	boxedEmpty := "╭────────────────────────────────────────╮\n│ ❯                                      │\n╰────────────────────────────────────────╯\n"
	boxedPlaceholder := "╭────────────────────────────────────────╮\n│ ❯ \x1b[2mType a message...\x1b[0m                   │\n╰────────────────────────────────────────╯\n"
	boxedTyped := "╭────────────────────────────────────────╮\n│ ❯ fix tests                            │\n╰────────────────────────────────────────╯\n"
	if got := ompPromptText(boxedEmpty); got != "" {
		t.Fatalf("boxed empty prompt = %q, want empty", got)
	}
	if got := ompPromptText(boxedPlaceholder); got != "" {
		t.Fatalf("boxed placeholder prompt = %q, want empty", got)
	}
	if got := ompPromptText(boxedTyped); got != "fix tests" {
		t.Fatalf("boxed typed prompt = %q, want %q", got, "fix tests")
	}
}

func TestOmpModelNameThinkingNullConsumedAndInvalidate(t *testing.T) {
	// 1. ompModelName（openrouter + 带斜杠模型名必须保留 provider/ 前缀，已带同前缀时不重复拼接）
	if got := ompModelName("openrouter", "anthropic/claude-sonnet-4"); got != "openrouter/anthropic/claude-sonnet-4" {
		t.Fatalf("ompModelName(openrouter, anthropic/claude-sonnet-4) = %q", got)
	}
	if got := ompModelName("openrouter", "openrouter/anthropic/claude-sonnet-4"); got != "openrouter/anthropic/claude-sonnet-4" {
		t.Fatalf("ompModelName duplicate prefix = %q", got)
	}

	// 2. thinking_level_change 显式 null → "off"
	var rd ompReader
	rd.feedLine([]byte(`{"type":"thinking_level_change","id":"t1","thinkingLevel":"high"}`))
	if rd.effort != "high" {
		t.Fatalf("effort after high = %q", rd.effort)
	}
	rd.feedLine([]byte(`{"type":"thinking_level_change","id":"t2","parentId":"t1","thinkingLevel":null}`))
	if rd.effort != "off" {
		t.Fatalf("effort after null = %q, want off", rd.effort)
	}

	// 3. 超过 maxLine 的超大行被跳过时，consumed 仍须计入跳过行长度 + 换行符
	line1 := `{"type":"session","version":3,"id":"big-1","cwd":"/tmp/repo"}` + "\n"
	bigLine := `{"type":"custom","blob":"` + strings.Repeat("A", 200) + `"}` + "\n"
	line3 := `{"type":"message","id":"m1","parentId":null,"message":{"role":"user","content":"after big"}}` + "\n"
	raw := line1 + bigLine + line3
	entries, consumed, err := readOmpRawEntries(strings.NewReader(raw), 120, true)
	if err != nil {
		t.Fatalf("readOmpRawEntries error: %v", err)
	}
	if consumed != int64(len(raw)) {
		t.Fatalf("consumed = %d, want exact %d (skipped line must be counted)", consumed, len(raw))
	}
	if len(entries) != 2 || entries[1].ID != "m1" {
		t.Fatalf("entries after skipped big line = %+v", entries)
	}

	// 4. ompInvalidate 立即清空索引缓存
	ompDir := t.TempDir()
	s := ompTestServer(t, ompDir)
	p := filepath.Join(ompDir, "sessions", "--tmp-p--", "s1.jsonl")
	writeOmpLines(t, p, `{"type":"session","version":3,"id":"inv-1","cwd":"/tmp/p"}`)
	if len(s.ompAll()) != 1 {
		t.Fatal("expected 1 session before delete")
	}
	_ = os.Remove(p)
	// 不失效前在 scanTTL 内仍返回旧缓存，调用 ompInvalidate 后立刻重扫为空
	s.ompInvalidate()
	if got := s.ompAll(); len(got) != 0 {
		t.Fatalf("ompAll after ompInvalidate = %+v, want empty", got)
	}

	// 5. 大文件（>4MB）在 4MB 与 EOF-512KB 之间的 title_change 不得漏读
	pBigTitle := filepath.Join(t.TempDir(), "big-title.jsonl")
	bf, err := os.Create(pBigTitle)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bf.WriteString(`{"type":"session","version":3,"id":"bt-1","title":"Header Title","cwd":"/tmp/p"}` + "\n")
	chunk := `{"type":"custom","pad":"` + strings.Repeat("z", 60<<10) + `"}` + "\n"
	for i := 0; i < 72; i++ { // ~4.3MB
		_, _ = bf.WriteString(chunk)
	}
	_, _ = bf.WriteString(`{"type":"title_change","id":"tc-mid","title":"MidFile Title Change"}` + "\n")
	for i := 0; i < 16; i++ { // 再写 ~1MB，把 title_change 推到 EOF-512KB 之前
		_, _ = bf.WriteString(chunk)
	}
	_ = bf.Close()
	if got := readOmpTitle(pBigTitle); got != "MidFile Title Change" {
		t.Fatalf("readOmpTitle large file = %q, want %q", got, "MidFile Title Change")
	}
}

func TestOmpProbeSettingsAtFileSwitchAndSetMode(t *testing.T) {
	ompDir := t.TempDir()
	s := ompTestServer(t, ompDir)
	s.status = newStatusStore(t.TempDir())
	s.chats = newChatHub(s)

	// 1. 外部以 --yolo 启动且尚无会话文件时，probeOmpArgs 必须设置 SettingsAt == started，
	// 使 statusStore.scanned 采纳外部启动（ModelAt == 0），且绝不回退后续 setOmpModel（ModelAt > started）
	workDir := t.TempDir()
	procStarted := time.Now().Add(-30 * time.Second).UnixMilli()
	probe := s.probeOmpArgs(0, []string{"omp", "--yolo", "--model", "anthropic/claude-opus-4-5", "--thinking", "high"}, workDir, procStarted, nil, agentState{}, nil)
	if probe.SettingsAt != procStarted || probe.Mode != "yolo" || probe.Model != "anthropic/claude-opus-4-5" || probe.Effort != "high" {
		t.Fatalf("probeOmpArgs --yolo mismatch: %+v (want SettingsAt=%d)", probe, procStarted)
	}
	s.status.scanned("om-ext", probe.scanInfo, probe.Title)
	st, ok := s.status.get("om-ext")
	if !ok || st.Mode != "yolo" || st.Model != "anthropic/claude-opus-4-5" || st.Effort != "high" {
		t.Fatalf("statusStore.scanned did not adopt --yolo CLI launch: %+v", st)
	}
	// 网页 setOmpModel 切到新模型与新思考档位（ModelAt > started）后，仅 CLI 参数的后续扫描绝不能回退
	switchedAt := time.Now().Add(-10 * time.Second).UnixMilli()
	s.status.update("om-ext", false, func(a *agentState) {
		a.Model = "openai/gpt-5"
		a.Effort = "xhigh"
		a.ModelAt = switchedAt
		a.EffortAt = switchedAt
	})
	// 即便不带 prev（纯 launch CLI 探测），SettingsAt == procStarted < switchedAt 也绝不覆盖
	probeLater := s.probeOmpArgs(0, []string{"omp", "--yolo", "--model", "anthropic/claude-opus-4-5", "--thinking", "high"}, workDir, procStarted, nil, agentState{}, nil)
	if probeLater.SettingsAt != procStarted {
		t.Fatalf("launch-CLI-only SettingsAt = %d, want %d", probeLater.SettingsAt, procStarted)
	}
	s.status.scanned("om-ext", probeLater.scanInfo, probeLater.Title)
	st, _ = s.status.get("om-ext")
	if st.Model != "openai/gpt-5" || st.Effort != "xhigh" || st.Mode != "yolo" {
		t.Fatalf("launch-CLI-only probe reverted web setOmpModel: %+v", st)
	}

	// 1b. 实时底栏（ompFooter）优先于启动 CLI 参数，且半截底栏保留 prev.Model / prev.Effort（不回退到旧 CLI 或清空）
	paneFile := filepath.Join(t.TempDir(), "pane.txt")
	fakeTmux := filepath.Join(t.TempDir(), "fake-tmux")
	tmuxScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"capture-pane\" ]; then\n" +
		"  cat \"" + paneFile + "\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(fakeTmux, []byte(tmuxScript), 0o755); err != nil {
		t.Fatal(err)
	}
	s.cfg.TmuxBin = fakeTmux

	fullFooterPane := strings.Join([]string{
		"────────────────────────────────────────",
		"❯ ",
		"────────────────────────────────────────",
		"google/gemini-2.5-pro · medium · write",
	}, "\n")
	if err := os.WriteFile(paneFile, []byte(fullFooterPane), 0o600); err != nil {
		t.Fatal(err)
	}
	probeFooter := s.probeOmpArgs(0, []string{"omp", "--yolo", "--model", "anthropic/claude-opus-4-5", "--thinking", "high"}, workDir, procStarted, &TmuxSession{Name: "om-ext"}, st, nil)
	if probeFooter.Model != "google/gemini-2.5-pro" || probeFooter.Effort != "medium" || probeFooter.Mode != "write" || probeFooter.SettingsAt <= switchedAt {
		t.Fatalf("live footer should override launch CLI args: %+v", probeFooter)
	}

	// 半截底栏（仅含审批模式 write，不含模型与 effort）：不得把 prev.Model / prev.Effort 回退到旧 CLI 或清空
	partialFooterPane := strings.Join([]string{
		"────────────────────────────────────────",
		"❯ ",
		"────────────────────────────────────────",
		"write",
	}, "\n")
	if err := os.WriteFile(paneFile, []byte(partialFooterPane), 0o600); err != nil {
		t.Fatal(err)
	}
	probePartial := s.probeOmpArgs(0, []string{"omp", "--yolo", "--model", "anthropic/claude-opus-4-5", "--thinking", "high"}, workDir, procStarted, &TmuxSession{Name: "om-ext"}, st, nil)
	if probePartial.Model != "openai/gpt-5" || probePartial.Effort != "xhigh" || probePartial.Mode != "write" {
		t.Fatalf("partial footer failed to preserve prev.Model/prev.Effort: %+v", probePartial)
	}
	s.status.scanned("om-ext", probePartial.scanInfo, probePartial.Title)
	stAfterPartial, _ := s.status.get("om-ext")
	if stAfterPartial.Model != "openai/gpt-5" || stAfterPartial.Effort != "xhigh" || stAfterPartial.Mode != "write" {
		t.Fatalf("statusStore.scanned wiped or reverted settings on partial footer: %+v", stAfterPartial)
	}

	// 2. setOmpMode：同模式返回 nil，切换模式清晰报错（不发 /approval）
	if err := s.chats.setOmpMode("om-ext", "write"); err != nil {
		t.Fatalf("setOmpMode same mode returned error: %v", err)
	}
	if err := s.chats.setOmpMode("om-ext", "yolo"); err == nil || !strings.Contains(err.Error(), "OMP 不支持在运行中切换审批模式") {
		t.Fatalf("setOmpMode live switch = %v, want clear unsupported error", err)
	}

	// 3. ompCommands 暴露的是 /effort 而非 /thinking
	hasEffort, hasThinking := false, false
	for _, cmd := range ompCommands {
		if cmd["name"] == "effort" {
			hasEffort = true
		}
		if cmd["name"] == "thinking" {
			hasThinking = true
		}
	}
	if !hasEffort || hasThinking {
		t.Fatalf("ompCommands effort/thinking mismatch: hasEffort=%v hasThinking=%v", hasEffort, hasThinking)
	}

	// 4. ompFileOfWith：open-FD 未命中时，已绑定的 prev（或 --resume argFile）绝不被同目录的并发新会话劫持；
	// 而进程真实打开的新 FD 仍能立刻感知 /new 切换。
	projDir := filepath.Join(ompDir, "sessions", "--work--")
	pOld := filepath.Join(projDir, "2026-12-22T09-00-00-000Z_old-sess.jsonl")
	pNew := filepath.Join(projDir, "2026-12-22T10-00-00-000Z_new-sess.jsonl")
	writeOmpLines(t, pOld, `{"type":"session","version":3,"id":"old-sess","cwd":"`+workDir+`"}`)
	oldTime := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(pOld, oldTime, oldTime)
	started := time.Now().Add(-2 * time.Minute).UnixMilli()
	s.ompInvalidate()

	// 尚未有其它新文件时，--resume 命中 old-sess
	f1, ok := s.ompFileOfWith(0, []string{"omp", "--resume", "old-sess"}, workDir, started, "", nil)
	if !ok || f1.id != "old-sess" {
		t.Fatalf("before concurrent session expected old-sess, got %+v ok=%v", f1, ok)
	}
	// 同目录出现另一个更新的未占用会话 pNew：open-FD 为空时，已绑定的 prev == "old-sess" 不得被 pNew 劫持
	writeOmpLines(t, pNew, `{"type":"session","version":3,"id":"new-sess","cwd":"`+workDir+`"}`)
	newTime := time.Now()
	_ = os.Chtimes(pNew, newTime, newTime)
	s.ompInvalidate()
	f2, ok := s.ompFileOfWith(0, []string{"omp", "--resume", "old-sess"}, workDir, started, "old-sess", nil)
	if !ok || f2.id != "old-sess" {
		t.Fatalf("bound prev was hijacked by concurrent newer session: got %+v ok=%v", f2, ok)
	}
	// prev == "" 但 CLI 指定了 --resume old-sess：同样命中 argFile 而不被 pNew 劫持
	fArg, ok := s.ompFileOfWith(0, []string{"omp", "--resume", "old-sess"}, workDir, started, "", nil)
	if !ok || fArg.id != "old-sess" {
		t.Fatalf("--resume argFile was hijacked by concurrent newer session: got %+v ok=%v", fArg, ok)
	}
	// 仅在 prev == "" 且无 CLI argFile 时才走同目录更新文件兜底
	fFallback, ok := s.ompFileOfWith(0, []string{"omp"}, workDir, started, "", nil)
	if !ok || fFallback.id != "new-sess" {
		t.Fatalf("unbound fallback without argFile expected new-sess, got %+v ok=%v", fFallback, ok)
	}
	// 进程 open-FD（ompHolds）切到 pNew 时（真实 /new）：即使 prev == "old-sess" 且带 --resume old-sess，立刻切到 new-sess
	const fakePid = 999991
	ompHolds.mu.Lock()
	ompHolds.m[fakePid] = ompHeldEntry{path: pNew, at: time.Now()}
	ompHolds.mu.Unlock()
	t.Cleanup(func() {
		ompHolds.mu.Lock()
		delete(ompHolds.m, fakePid)
		ompHolds.mu.Unlock()
	})
	fFD, ok := s.ompFileOfWith(fakePid, []string{"omp", "--resume", "old-sess"}, workDir, started, "old-sess", nil)
	if !ok || fFD.id != "new-sess" {
		t.Fatalf("open-FD switch expected new-sess immediately, got %+v ok=%v", fFD, ok)
	}
	// prev 已切到 new-sess 后，即使 open-FD 未命中也保持 new-sess 而不弹回 --resume old-sess
	f3, ok := s.ompFileOfWith(0, []string{"omp", "--resume", "old-sess"}, workDir, started, "new-sess", nil)
	if !ok || f3.id != "new-sess" {
		t.Fatalf("after prev moved away expected new-sess, got %+v ok=%v", f3, ok)
	}
}

func TestOmpChooseInlineDispatch(t *testing.T) {
	ompDir := t.TempDir()
	s := ompTestServer(t, ompDir)
	s.status = newStatusStore(t.TempDir())
	s.chats = newChatHub(s)
	s.status.update("om-inline", true, func(a *agentState) { a.Agent = agentOmp })

	tmp := t.TempDir()
	paneFile := filepath.Join(tmp, "pane.txt")
	keysLog := filepath.Join(tmp, "keys.log")
	idlePane := strings.Join([]string{
		"──────────────────────────────────────────",
		"❯ ",
		"──────────────────────────────────────────",
	}, "\n")
	idleFile := filepath.Join(tmp, "idle.txt")
	if err := os.WriteFile(idleFile, []byte(idlePane), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeTmux := filepath.Join(tmp, "fake-tmux")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"capture-pane\" ]; then\n" +
		"  cat \"" + paneFile + "\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"printf '%s\\n' \"$*\" >> \"" + keysLog + "\"\n" +
		"cp \"" + idleFile + "\" \"" + paneFile + "\"\n" +
		"exit 0\n"
	if err := os.WriteFile(fakeTmux, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s.cfg.TmuxBin = fakeTmux

	// 1. 点击 [y] Approve  [n] Deny 的第 2 项（Deny）→ 发送快捷键 "n" 并成功关闭
	inlinePane := strings.Join([]string{
		"╭────────────────────────────────────────╮",
		"│ Allow tool: bash                       │",
		"│ Run command: ./migrate.sh              │",
		"│ [y] Approve  [n] Deny                  │",
		"╰────────────────────────────────────────╯",
		"──────────────────────────────────────────",
		"❯ ",
		"──────────────────────────────────────────",
	}, "\n")
	if err := os.WriteFile(paneFile, []byte(inlinePane), 0o600); err != nil {
		t.Fatal(err)
	}
	d, ok := s.readDialog("om-inline")
	if !ok || d.Kind != ompInlineKind || len(d.Options) != 2 || d.Options[1].Key != "n" {
		t.Fatalf("readDialog inline mismatch: ok=%v d=%+v", ok, d)
	}
	if _, err := s.chats.chooseDialog("om-inline", d.ID, 2); err != nil {
		t.Fatalf("chooseDialog(omp-inline, Deny) failed: %v", err)
	}
	gotKeys, err := os.ReadFile(keysLog)
	if err != nil {
		t.Fatalf("read keysLog: %v", err)
	}
	if !strings.Contains(string(gotKeys), "send-keys -t =om-inline: n") {
		t.Fatalf("expected hotkey 'n' sent, got %q", string(gotKeys))
	}

	// 2. 无快捷键的行内按钮（[Approve]  [Deny]）→ fail closed，不发按键
	_ = os.Remove(keysLog)
	noKeyPane := strings.Join([]string{
		"╭────────────────────────────────────────╮",
		"│ Allow tool: bash                       │",
		"│ Run command: ./migrate.sh              │",
		"│ [Approve]  [Deny]                      │",
		"╰────────────────────────────────────────╯",
		"──────────────────────────────────────────",
		"❯ ",
		"──────────────────────────────────────────",
	}, "\n")
	if err := os.WriteFile(paneFile, []byte(noKeyPane), 0o600); err != nil {
		t.Fatal(err)
	}
	dNoKey, ok := s.readDialog("om-inline")
	if !ok || dNoKey.Kind != ompInlineKind {
		t.Fatalf("readDialog no-key inline mismatch: ok=%v d=%+v", ok, dNoKey)
	}
	if _, err := s.chats.chooseDialog("om-inline", dNoKey.ID, 1); err == nil || !strings.Contains(err.Error(), "没有可发送的快捷键") {
		t.Fatalf("expected fail-closed error for keyless inline approval, got %v", err)
	}
	if _, err := os.Stat(keysLog); !os.IsNotExist(err) {
		b, _ := os.ReadFile(keysLog)
		t.Fatalf("keyless inline approval must not send any keys, got %q", string(b))
	}
}

func TestOmpFetchModelsEnvAndCleanWait(t *testing.T) {
	ompDir := t.TempDir()
	s := ompTestServer(t, ompDir)

	fakeBin := filepath.Join(t.TempDir(), "fake-omp")
	script := "#!/bin/sh\n" +
		"if [ \"$OMP_AGENT_DIR\" != \"" + ompDir + "\" ] || [ \"$PI_CODING_AGENT_DIR\" != \"" + ompDir + "\" ]; then\n" +
		"  exit 2\n" +
		"fi\n" +
		"printf '{\"type\":\"ready\"}\\n'\n" +
		"IFS= read -r req || exit 3\n" +
		"case \"$req\" in *get_available_models*) ;; *) exit 4 ;; esac\n" +
		"printf '{\"id\":\"1\",\"type\":\"response\",\"command\":\"get_available_models\",\"success\":true,\"data\":{\"models\":[{\"provider\":\"openrouter\",\"id\":\"anthropic/claude-sonnet-4\",\"name\":\"Claude Sonnet 4\"}]}}\\n'\n" +
		"sleep 5\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s.cfg.OmpBin = fakeBin

	start := time.Now()
	s.fetchOmpModels()
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("fetchOmpModels waited for background sleep (%v), process group not killed promptly", elapsed)
	}
	s.ompCat.mu.Lock()
	models := append([]ompModel(nil), s.ompCat.models...)
	s.ompCat.mu.Unlock()
	if len(models) != 1 || models[0].Slug != "openrouter/anthropic/claude-sonnet-4" {
		t.Fatalf("fetchOmpModels models = %+v, want [openrouter/anthropic/claude-sonnet-4]", models)
	}
}

func TestMergeExtraPaths(t *testing.T) {
	home := "/Users/alice"
	sep := string(os.PathListSeparator)
	got := mergeExtraPaths("/usr/bin"+sep+"/Users/alice/.local/bin/"+sep+"/opt/homebrew/bin", home)
	want := strings.Join([]string{
		"/usr/bin",
		"/Users/alice/.local/bin/",
		"/opt/homebrew/bin",
		"/Users/alice/.bun/bin",
		"/Users/alice/.opencode/bin",
		"/Users/alice/.grok/bin",
	}, sep)
	if got != want {
		t.Fatalf("mergeExtraPaths = %q, want %q", got, want)
	}
	if empty := mergeExtraPaths("", home); !strings.Contains(empty, "/Users/alice/.bun/bin") || strings.HasPrefix(empty, sep) {
		t.Fatalf("mergeExtraPaths(empty) = %q", empty)
	}
}
