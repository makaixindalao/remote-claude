package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 待审批期间的方案改稿：与架构师讨论后给出的新 <wf-plan> 直接替换待审批方案，仍由用户批准后才执行。

var errPlanSuperseded = errors.New("待审批方案已变更")

// isPlanPendingApproval 计划已产出但尚未批准（含待审批时被暂停）
func isPlanPendingApproval(t *WorkflowTask) bool {
	return t.Status == wfTaskAwaitingPlanApproval || (t.Status == wfTaskPaused && t.PausedFromStatus == wfTaskAwaitingPlanApproval)
}

func planWaitingReason(t *WorkflowTask) string {
	return fmt.Sprintf("架构师已拆出 %d 个特性、%d 个执行单元，请审阅拆分方案与建议测试命令后批准执行", len(t.Features), len(t.Units))
}

func encodeArchitectPlan(plan *ArchitectPlanDoc) (raw []byte, digest string) {
	raw, _ = json.MarshalIndent(plan, "", "  ")
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:8])
}

func (h *workflowHub) writePlanArtifacts(taskID string, plan *ArchitectPlanDoc, planBytes []byte) (archArt, planArt *WorkflowArtifact) {
	archDoc := plan.Architecture
	if strings.TrimSpace(archDoc) == "" {
		archDoc = plan.Summary
	}
	archArt, _ = h.store.writeArtifact(taskID, "arch", "02-arch.md", "", 0, "text/markdown; charset=utf-8", []byte(archDoc))
	planArt, _ = h.store.writeArtifact(taskID, "plan", "03-plan.json", "", 0, "application/json", planBytes)
	return archArt, planArt
}

// pendingPlanNonce 当前待审批方案的 nonce：同一会话里的改稿沿用它，读不到时返回空（不校验）。
func (h *workflowHub) pendingPlanNonce(t *WorkflowTask) string {
	b, err := h.store.readArtifact(t.ID, t.PlanArtifactID)
	if err != nil {
		return ""
	}
	var doc ArchitectPlanDoc
	_ = json.Unmarshal(b, &doc)
	return strings.TrimSpace(doc.Nonce)
}

// adoptRevisedPlan 用 text 里的完整规划块替换待审批方案。内容没变或已不在待审批阶段时不动作；校验不通过返回错误。
// PlanDigest 随之变化，旧页面上的批准与测试命令授权自动失效。
func (h *workflowHub) adoptRevisedPlan(taskID, text string, stillCurrent func() bool) error {
	task, ok := h.store.get(taskID)
	if !ok || task.ArchivedAt > 0 || !isPlanPendingApproval(task) {
		return nil
	}
	plan, err := parseAndValidatePlan(text, h.pendingPlanNonce(task))
	if err != nil {
		return err
	}
	planBytes, digest := encodeArchitectPlan(plan)
	if digest == task.PlanDigest {
		return nil
	}
	archArt, planArt := h.writePlanArtifacts(taskID, plan, planBytes)
	updated, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if !stillCurrent() || t.ArchivedAt > 0 || !isPlanPendingApproval(t) || t.PlanDigest != task.PlanDigest {
			return errPlanSuperseded
		}
		applyArchitectPlan(t, plan, digest, archArt, planArt)
		t.LastError = ""
		if t.Status == wfTaskAwaitingPlanApproval {
			t.WaitingReason = planWaitingReason(t)
		}
		return nil
	})
	if errors.Is(err, errPlanSuperseded) {
		return nil
	}
	if err != nil {
		return err
	}
	h.appendMsg(taskID, "architect", WorkflowMsg{
		ID: "sys-" + randHexStr(8), Role: "system", At: time.Now().UnixMilli(),
		Text: fmt.Sprintf("待审批方案已更新为讨论后的最新版：%d 个特性、%d 个执行单元（原 %d 个单元）。", len(updated.Features), len(updated.Units), len(task.Units)),
	})
	updated = h.broadcastLatestTask(taskID, updated)
	if updated.Status == wfTaskAwaitingPlanApproval {
		h.notifyWorkflow(updated, "waiting", "", "架构计划已更新待审批 · "+updated.Title, updated.WaitingReason, "gate:plan:"+updated.PlanDigest)
	}
	return nil
}

// settleChatPlanRevision 架构师对话轮次结束后采用其中的改稿；格式不对时自动纠偏一次，仍不行就明确告知待审批的还是原方案。
func (h *workflowHub) settleChatPlanRevision(ctx context.Context, turn *wfChannelTurn, taskID, text string) {
	if planBlockStart(text) < 0 {
		return
	}
	current := func() bool { return (turn == nil || !turn.interrupted.Load()) && ctx.Err() == nil }
	err := h.adoptRevisedPlan(taskID, text, current)
	if err == nil {
		return
	}
	task, ok := h.store.get(taskID)
	if !ok || !current() {
		return
	}
	resumed := false
	fixPrompt := buildPlanFixPrompt(err, h.pendingPlanNonce(task))
	res, rerr := h.sendTurnManagedWithPromptFn(ctx, task, "architect", wfRoleArchitect, "", task.ProjectPath, task.ArchitectSessionID, task.RoleConfig.Architect, func(r bool) string {
		resumed = r
		return fixPrompt
	})
	if !current() {
		return
	}
	// 会话没续上时，空白会话不知道讨论内容，它给的方案不能用
	if rerr == nil && !res.IsError && resumed {
		if err = h.adoptRevisedPlan(taskID, res.Text, current); err == nil {
			return
		}
	}
	h.appendMsg(taskID, "architect", WorkflowMsg{
		ID: "e-" + randHexStr(8), Role: "system", IsError: true, At: time.Now().UnixMilli(),
		Text: "架构师本轮给出的新方案未能采用（" + err.Error() + "），当前待审批的仍是原方案。可用「按意见重规划」重新生成。",
	})
}

// adoptPlanFromHistory 启动时补采对话里晚于当前方案、尚未采用的最新完整改稿（旧版本不解析讨论中的方案，或采用前服务重启）。
func (h *workflowHub) adoptPlanFromHistory(taskID string) {
	task, ok := h.store.get(taskID)
	if !ok || task.ArchivedAt > 0 || !isPlanPendingApproval(task) {
		return
	}
	art := task.findArtifact(task.PlanArtifactID)
	if art == nil {
		return
	}
	msgs := task.Messages["architect"]
	for i := len(msgs) - 1; i >= 0 && msgs[i].At > art.CreatedAt; i-- {
		if msgs[i].Role != "assistant" || planBlockStart(msgs[i].Text) < 0 {
			continue
		}
		if h.adoptRevisedPlan(taskID, msgs[i].Text, func() bool { return true }) == nil {
			return
		}
	}
}
