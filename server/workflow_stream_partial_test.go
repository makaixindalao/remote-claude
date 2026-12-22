package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// streamRecorder 记录 StreamCallbacks 的调用，模拟引擎侧按消息 ID 追加增量
type streamRecorder struct {
	mu         sync.Mutex
	msgs       []WorkflowMsg
	deltas     int
	done       map[string]int
	activities []string
}

func newStreamRecorder() *streamRecorder { return &streamRecorder{done: map[string]int{}} }

func (r *streamRecorder) callbacks() StreamCallbacks {
	return StreamCallbacks{
		OnMsg: func(m WorkflowMsg) {
			r.mu.Lock()
			r.msgs = append(r.msgs, m)
			r.mu.Unlock()
		},
		OnDelta: func(id, d string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.deltas++
			for i := range r.msgs {
				if r.msgs[i].ID == id {
					r.msgs[i].Text += d
					return
				}
			}
			panic("delta for unknown msg " + id)
		},
		OnMsgDone: func(id string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.done[id]++
			for i := range r.msgs {
				if r.msgs[i].ID == id {
					r.msgs[i].Streaming = false
				}
			}
		},
		OnActivity: func(a string) {
			r.mu.Lock()
			r.activities = append(r.activities, a)
			r.mu.Unlock()
		},
	}
}

func (r *streamRecorder) assistantMsgs() []WorkflowMsg {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []WorkflowMsg
	for _, m := range r.msgs {
		if m.Role == "assistant" {
			out = append(out, m)
		}
	}
	return out
}

func streamEvLine(parent string, ev map[string]any) string {
	m := map[string]any{"type": "stream_event", "event": ev, "session_id": "sess-partial"}
	if parent != "" {
		m["parent_tool_use_id"] = parent
	} else {
		m["parent_tool_use_id"] = nil
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func assistantLine(parent string, content ...map[string]any) string {
	m := map[string]any{"type": "assistant", "session_id": "sess-partial", "message": map[string]any{"role": "assistant", "content": content}}
	if parent != "" {
		m["parent_tool_use_id"] = parent
	} else {
		m["parent_tool_use_id"] = nil
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func textDelta(idx int, s string) map[string]any {
	return map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "text_delta", "text": s}}
}

// 端到端：伪造 claude CLI 按实测顺序（start → delta… → 完整 assistant → stop）输出，
// 对话里只出现一条逐步增长的消息，且收尾后与完整文本一致、不重复追加。
func TestClaudeStream_PartialMessagesStreamAndDedupe(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	planPart1 := "方案说明。\n<wf-plan>\n{\"nonce\":\"n1\","
	planPart2 := strings.Repeat("\"x\":1,", 40)
	planPart3 := "\"end\":true}\n</wf-plan>"
	full := planPart1 + planPart2 + planPart3

	lines := []string{
		`{"type":"system","subtype":"init","session_id":"sess-partial","model":"claude-test"}`,
		streamEvLine("", map[string]any{"type": "message_start", "message": map[string]any{}}),
		// 前导空白文本块：不应在对话里创建空消息
		streamEvLine("", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}),
		streamEvLine("", textDelta(0, "\n\n")),
		assistantLine("", map[string]any{"type": "text", "text": "\n\n"}),
		streamEvLine("", map[string]any{"type": "content_block_stop", "index": 0}),
		// 工具调用（非流式展示）
		streamEvLine("", map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "tool_use", "id": "tu1", "name": "Read", "input": map[string]any{}}}),
		assistantLine("", map[string]any{"type": "tool_use", "id": "tu1", "name": "Read", "input": map[string]any{"file_path": "a.go"}}),
		streamEvLine("", map[string]any{"type": "content_block_stop", "index": 1}),
		// 子代理的流式事件必须忽略，子代理完整消息照常展示
		streamEvLine("tu-sub", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}),
		streamEvLine("tu-sub", textDelta(0, "SUBAGENT-PARTIAL")),
		assistantLine("tu-sub", map[string]any{"type": "text", "text": "SUBAGENT-FULL"}),
		// 主文本块：分三段增量，中间间隔超过合并推送间隔
		streamEvLine("", map[string]any{"type": "content_block_start", "index": 2, "content_block": map[string]any{"type": "text", "text": ""}}),
		streamEvLine("", textDelta(2, planPart1)),
		"SLEEP",
		streamEvLine("", textDelta(2, planPart2)),
		"SLEEP",
		streamEvLine("", textDelta(2, planPart3)),
		assistantLine("", map[string]any{"type": "text", "text": full}),
		streamEvLine("", map[string]any{"type": "content_block_stop", "index": 2}),
		streamEvLine("", map[string]any{"type": "message_stop"}),
		`{"type":"result","subtype":"success","is_error":false,"result":"` + strings.ReplaceAll(strings.ReplaceAll(full, "\"", `\"`), "\n", `\n`) + `","session_id":"sess-partial"}`,
	}
	var script strings.Builder
	script.WriteString("#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellQuote(argsFile) + "\nread -r _line\n")
	for _, l := range lines {
		if l == "SLEEP" {
			script.WriteString("sleep 0.35\n")
			continue
		}
		script.WriteString("printf '%s\\n' " + shellQuote(l) + "\n")
	}
	script.WriteString("cat > /dev/null\n")
	bin := filepath.Join(dir, "fake-claude")
	if err := os.WriteFile(bin, []byte(script.String()), 0o755); err != nil {
		t.Fatal(err)
	}

	rec := newStreamRecorder()
	sess, err := startClaudeStreamSession(context.Background(), bin, StreamStartOpts{WorkDir: dir, Endpoint: RoleEndpoint{Agent: agentClaude, PermissionMode: "plan"}, CB: rec.callbacks()})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := sess.SendTurn(ctx, "plan please")
	if err != nil || res.IsError {
		t.Fatalf("turn failed: %v %+v", err, res)
	}
	if res.Text != full {
		t.Fatalf("turn result text must stay the full plan for parsing, got %q", res.Text)
	}

	args, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(args), "--include-partial-messages") {
		t.Fatalf("claude must be started with --include-partial-messages, args:\n%s", args)
	}

	msgs := rec.assistantMsgs()
	if len(msgs) != 2 {
		b, _ := json.MarshalIndent(msgs, "", "  ")
		t.Fatalf("expected exactly 2 assistant messages (subagent + streamed main), got %d:\n%s", len(msgs), b)
	}
	if msgs[0].Text != "SUBAGENT-FULL" || msgs[0].Streaming {
		t.Fatalf("subagent message should be appended whole and not streamed: %+v", msgs[0])
	}
	main := msgs[1]
	if main.Text != full || main.Streaming {
		t.Fatalf("streamed main message must end equal to full text and not streaming:\n got %q\nwant %q (streaming=%v)", main.Text, full, main.Streaming)
	}
	rec.mu.Lock()
	doneCount, deltas, acts := rec.done[main.ID], rec.deltas, append([]string(nil), rec.activities...)
	rec.mu.Unlock()
	if doneCount != 1 {
		t.Fatalf("streamed message should be marked done exactly once, got %d", doneCount)
	}
	if deltas < 2 {
		t.Fatalf("expected incremental deltas to be pushed while writing, got %d", deltas)
	}
	sawOutput := false
	for _, a := range acts {
		if a == "正在输出回复…" {
			sawOutput = true
		}
	}
	if !sawOutput {
		t.Fatalf("activity should switch to 正在输出回复… while text streams, got %v", acts)
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// 另一种到达顺序（stop 先于完整 assistant）、增量丢失时用完整文本补齐、以及回合中断时收尾
func TestClaudeTextStream_OrderingAndFinish(t *testing.T) {
	rec := newStreamRecorder()
	ts := newClaudeTextStream(rec.callbacks())
	ev := func(m map[string]any) json.RawMessage { b, _ := json.Marshal(m); return b }

	// 块 A：stop 先到，完整 assistant 后到，且完整文本比增量多出尾巴
	ts.handleEvent(ev(map[string]any{"type": "content_block_start", "content_block": map[string]any{"type": "text", "text": ""}}))
	ts.handleEvent(ev(textDelta(0, "hello ")))
	ts.handleEvent(ev(map[string]any{"type": "content_block_stop"}))
	if !ts.complete("hello world") {
		t.Fatal("block A should be completed from pending queue")
	}
	// 块 B：从未流式（例如旧版 CLI 不发 stream_event），complete 返回 false 由调用方照常追加
	if ts.complete("not streamed") {
		t.Fatal("unstreamed text must fall back to normal append")
	}
	// 块 C：写到一半回合被打断，finish 必须收尾，界面不能一直转圈
	ts.handleEvent(ev(map[string]any{"type": "content_block_start", "content_block": map[string]any{"type": "text", "text": "par"}}))
	ts.handleEvent(ev(textDelta(0, "tial")))
	ts.finish()

	msgs := rec.assistantMsgs()
	if len(msgs) != 2 || msgs[0].Text != "hello world" || msgs[1].Text != "partial" {
		b, _ := json.MarshalIndent(msgs, "", "  ")
		t.Fatalf("unexpected messages:\n%s", b)
	}
	for _, m := range msgs {
		if m.Streaming {
			t.Fatalf("message %s still streaming after completion/finish", m.ID)
		}
	}

	// 回调不全时关闭流式，完全退回旧行为
	off := newClaudeTextStream(StreamCallbacks{OnMsg: func(WorkflowMsg) {}})
	off.handleEvent(ev(map[string]any{"type": "content_block_start", "content_block": map[string]any{"type": "text", "text": "x"}}))
	if off.complete("x") {
		t.Fatal("stream must be disabled without delta/done callbacks")
	}
}

// 规划阶段被暂停后直接给架构师发消息：恢复规划并把消息作为补充指令，产出的 <wf-plan> 被采用
func TestWorkflowPausedPlanningMessageResumesPlanning(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	ctx := context.Background()

	var planCalls atomic.Int32
	var mu sync.Mutex
	var archPrompts []string
	release := make(chan struct{})
	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role,
				workDir: opts.WorkDir,
				onTurn: func(tctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{SessionID: "pm-1", Text: "spec ok"}, nil
					case wfRoleArchitect:
						n := planCalls.Add(1)
						mu.Lock()
						archPrompts = append(archPrompts, text)
						mu.Unlock()
						if n == 1 {
							// 第一轮规划一直挂住，直到被暂停取消
							select {
							case <-tctx.Done():
								return StreamTurnResult{SessionID: "arch-1", IsError: true, Error: "cancelled"}, tctx.Err()
							case <-release:
							}
						}
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{SessionID: "arch-1", Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"b","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
	}
	defer close(release)
	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "p", RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingConfirm
	})
	cur, _ := s.workflows.store.get(task.ID)
	if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "spec"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool { return planCalls.Load() == 1 })
	// 让首轮规划拿到原生会话 ID，模拟已有调研上下文
	_, _ = s.workflows.store.update(task.ID, 0, func(t *WorkflowTask) error { t.ArchitectSessionID = "arch-1"; return nil })

	if _, err := s.workflows.controlTask(task.ID, "pause"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskPaused && c.PausedFromStatus == wfTaskPlanning
	})

	if _, err := s.workflows.sendChannelMessageWithMode(task.ID, "architect", "继续，注意兼容旧配置", ""); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 8*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingPlanApproval && len(c.Units) == 1
	})
	mu.Lock()
	last := archPrompts[len(archPrompts)-1]
	mu.Unlock()
	if !strings.Contains(last, "继续，注意兼容旧配置") || !strings.Contains(last, "不要从头重复扫描") {
		t.Fatalf("resumed planning prompt must carry the user's message as steering and the resume hint:\n%s", last)
	}
	c, _ := s.workflows.store.get(task.ID)
	if c.PausedFromStatus != "" || c.WaitingReason == "" {
		t.Fatalf("task should leave paused state cleanly, pausedFrom=%q waiting=%q", c.PausedFromStatus, c.WaitingReason)
	}
}
