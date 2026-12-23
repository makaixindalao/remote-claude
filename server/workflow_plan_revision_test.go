package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testPlanBlock(nonce string, units int) string {
	var us []string
	for i := 1; i <= units; i++ {
		us = append(us, fmt.Sprintf(`{"id":"u%d","featureId":"f1","title":"单元%d","brief":"实现%d","acceptance":["ok"],"dependsOn":[]}`, i, i, i))
	}
	return fmt.Sprintf("<wf-plan>\n{\"nonce\":%q,\"summary\":\"方案\",\"architecture\":\"# Arch %d\",\"features\":[{\"id\":\"f1\",\"title\":\"特性1\"}],\"units\":[%s]}\n</wf-plan>", nonce, units, strings.Join(us, ","))
}

// newPendingPlanTask 建一个停在待审批（1 个单元）的任务；之后架构师每轮依次返回 replies(nonce) 的内容。
func newPendingPlanTask(t *testing.T, replies ...func(nonce string) string) (s *Server, taskID string, prompts func() []string) {
	t.Helper()
	root := t.TempDir()
	initTestRepo(t, root, "demo-app")
	var mu sync.Mutex
	var nonce string
	var seen []string
	s = newTestWorkflowServer(t, root, &roleHookFactory{
		onStart: func(opts StreamStartOpts) StreamSession {
			sid := firstNonEmpty(opts.ResumeID, "sid-"+opts.Role)
			bs := &blockingTestSession{sid: sid, workDir: opts.WorkDir, alive: true, cb: opts.CB}
			bs.onTurn = func(_ context.Context, text string, cb StreamCallbacks) (StreamTurnResult, error) {
				if opts.Role == wfRolePM {
					return StreamTurnResult{SessionID: sid, Text: "规格"}, nil
				}
				cb.OnSessionID(sid)
				mu.Lock()
				defer mu.Unlock()
				if nonce == "" {
					n, err := extractNonceFromPrompt(text)
					if err != nil {
						return StreamTurnResult{SessionID: sid, IsError: true, Error: err.Error()}, err
					}
					nonce = n
					return StreamTurnResult{SessionID: sid, Text: testPlanBlock(nonce, 1)}, nil
				}
				seen = append(seen, text)
				if len(seen) > len(replies) {
					return StreamTurnResult{SessionID: sid, Text: "没有更多回复"}, nil
				}
				return StreamTurnResult{SessionID: sid, Text: replies[len(seen)-1](nonce)}, nil
			}
			return bs
		},
	})
	h := s.workflows
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = true
	task, err := h.createTask(context.Background(), CreateWorkflowReq{Project: "demo-app", Prompt: "改稿", RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	status := func(want string) func() bool {
		return func() bool { cur, _ := h.store.get(task.ID); return cur.Status == want }
	}
	waitFor(t, status(wfTaskAwaitingConfirm), "awaiting_confirm")
	if _, err := h.confirmSpec(task.ID, ConfirmSpecReq{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, status(wfTaskAwaitingPlanApproval), "awaiting_plan_approval")
	return s, task.ID, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) }
}

func sendArchitectAndWait(t *testing.T, h *workflowHub, taskID, text string) *WorkflowTask {
	t.Helper()
	if _, err := h.sendChannelMessage(taskID, "architect", text); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !h.channelGenerating(taskID, "architect") }, "architect reply")
	cur, _ := h.store.get(taskID)
	return cur
}

func hasSystemMsg(t *WorkflowTask, part string) bool {
	for _, m := range t.Messages["architect"] {
		if m.Role == "system" && strings.Contains(m.Text, part) {
			return true
		}
	}
	return false
}

// 待审批期间讨论：纯答疑不动方案；给出新的完整方案则替换待审批方案，旧摘要的批准失效，批准后按新方案执行。
func TestPlanRevision_ChatPlanReplacesPendingPlan(t *testing.T) {
	s, id, prompts := newPendingPlanTask(t,
		func(string) string { return "这样拆是为了降低耦合，方案不变。" },
		func(n string) string { return "按你的意见拆成三个单元。\n\n" + testPlanBlock(n, 3) },
	)
	h := s.workflows
	before, _ := h.store.get(id)

	cur := sendArchitectAndWait(t, h, id, "为什么这样拆？")
	if cur.PlanDigest != before.PlanDigest || len(cur.Units) != 1 {
		t.Fatalf("plain answer must not change the pending plan: units=%d", len(cur.Units))
	}
	cur = sendArchitectAndWait(t, h, id, "拆细一点")
	if cur.Status != wfTaskAwaitingPlanApproval || len(cur.Units) != 3 || cur.PlanDigest == before.PlanDigest {
		t.Fatalf("revised plan not adopted: status=%s units=%d", cur.Status, len(cur.Units))
	}
	if cur.PlanArtifactID == before.PlanArtifactID || !strings.Contains(cur.WaitingReason, "3 个执行单元") || !hasSystemMsg(cur, "待审批方案已更新") {
		t.Fatalf("artifact / reason / notice not refreshed: %q", cur.WaitingReason)
	}
	if p := prompts(); !strings.HasPrefix(p[0], "为什么这样拆？") || !strings.Contains(p[0], "正在等待用户审批") {
		t.Fatalf("architect should be told the plan is pending approval, got %q", p[0])
	}
	if _, err := h.approvePlan(context.Background(), id, ApprovePlanReq{PlanDigest: before.PlanDigest}); err == nil {
		t.Fatal("approving with the stale digest must be rejected")
	}
	got, err := h.approvePlan(context.Background(), id, ApprovePlanReq{PlanDigest: cur.PlanDigest})
	if err != nil || len(got.Units) != 3 {
		t.Fatalf("approve revised plan: err=%v", err)
	}
	_, _ = h.controlTask(id, "cancel")
}

// 改稿格式不对：自动纠偏一次；仍不对则保留原方案并明确提示。
func TestPlanRevision_InvalidRevisionFixedOnceThenReported(t *testing.T) {
	broken := func(n string) string {
		return "新方案：\n" + strings.TrimSuffix(testPlanBlock(n, 2), "]}\n</wf-plan>")
	}
	s, id, prompts := newPendingPlanTask(t, broken, func(n string) string { return testPlanBlock(n, 2) }, broken, broken)
	h := s.workflows

	cur := sendArchitectAndWait(t, h, id, "拆成两个")
	if len(cur.Units) != 2 || len(prompts()) != 2 || !strings.Contains(prompts()[1], "校验未通过") {
		t.Fatalf("broken revision should be fixed by one retry: units=%d prompts=%d", len(cur.Units), len(prompts()))
	}
	digest := cur.PlanDigest
	cur = sendArchitectAndWait(t, h, id, "再调整")
	if cur.PlanDigest != digest || cur.Status != wfTaskAwaitingPlanApproval || !hasSystemMsg(cur, "未能采用") {
		t.Fatalf("unfixable revision must keep the previous plan and say so: status=%s", cur.Status)
	}
}

// 旧版本遗留：讨论里已有完整改稿但没被采用，重启对账时补采最新的一份；末尾的残缺块跳过；再次重启不重复。
func TestPlanRevision_AdoptedFromHistoryOnRestart(t *testing.T) {
	s, id, _ := newPendingPlanTask(t)
	h := s.workflows
	waitFor(t, func() bool { return h.currentChannelToken(id, "architect") == 0 }, "architect idle")
	cur, _ := h.store.get(id)
	nonce, at := h.pendingPlanNonce(cur), time.Now().UnixMilli()+1000
	for i, text := range []string{testPlanBlock(nonce, 2), testPlanBlock(nonce, 4), "<wf-plan>\n{\"nonce\":\"x\",\"units\":["} {
		h.appendMsg(id, "architect", WorkflowMsg{ID: fmt.Sprintf("m-h%d", i), Role: "assistant", Text: text, At: at + int64(i)})
	}
	h.recoverOnStart()
	cur, _ = h.store.get(id)
	if len(cur.Units) != 4 || cur.Status != wfTaskAwaitingPlanApproval {
		t.Fatalf("expected latest complete revision adopted, units=%d status=%s", len(cur.Units), cur.Status)
	}
	arts := len(cur.Artifacts)
	h.recoverOnStart()
	if cur, _ = h.store.get(id); len(cur.Artifacts) != arts {
		t.Fatalf("second restart must not adopt again: %d -> %d artifacts", arts, len(cur.Artifacts))
	}
}

// 上游断流后 claude 重新输出：半截消息收尾并保留原样，完整文本落在新消息上，不再错配。
func TestClaudeStream_CutOffThenRestarted(t *testing.T) {
	dir := t.TempDir()
	full := "重新输出：完整方案"
	lines := []string{
		streamEvLine("", map[string]any{"type": "message_start", "message": map[string]any{}}),
		streamEvLine("", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}),
		streamEvLine("", textDelta(0, "第一次输出到一半")),
		streamEvLine("", map[string]any{"type": "message_start", "message": map[string]any{}}),
		streamEvLine("", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}),
		streamEvLine("", textDelta(0, "重新输出：")),
		assistantLine("", map[string]any{"type": "text", "text": full}),
		streamEvLine("", map[string]any{"type": "content_block_stop", "index": 0}),
	}
	res, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "result": full, "session_id": "sess-cut"})
	script := "#!/bin/sh\nread -r _line\n"
	for _, l := range append(lines, string(res)) {
		script += "printf '%s\\n' " + shellQuote(l) + "\n"
	}
	bin := filepath.Join(dir, "fake-claude")
	if err := os.WriteFile(bin, []byte(script+"cat > /dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := newStreamRecorder()
	sess, err := startClaudeStreamSession(context.Background(), bin, StreamStartOpts{WorkDir: dir, Endpoint: RoleEndpoint{Agent: agentClaude}, CB: rec.callbacks()})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if out, err := sess.SendTurn(ctx, "go"); err != nil || out.Text != full {
		t.Fatalf("turn: %v %q", err, out.Text)
	}
	msgs := rec.assistantMsgs()
	if len(msgs) != 2 || msgs[0].Text != "第一次输出到一半" || msgs[1].Text != full || msgs[0].Streaming || msgs[1].Streaming {
		t.Fatalf("unexpected messages after cut-off: %+v", msgs)
	}
}
