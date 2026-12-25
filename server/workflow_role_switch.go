package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
)

// 任务进行中更换角色的 CLI / 模型 / 推理强度，保存后立刻生效：
//   - 正在执行的那一轮马上停下，由新配置接着做：同一个 CLI 续接原会话，换了 CLI 就开新会话并带上之前的对话；
//   - 空闲的角色下一轮就用新配置（getOrStartSession 发现配置变了会重建会话）；
//   - 因为原来的 CLI / 模型出错而停下的单元自动重新排队。

var errRoleWithdrawn = errors.New("该审查员已停用或移除")

// wfRolePick 从任务快照里取出某个角色当前的配置；ok=false 表示这个角色已被撤下（审查员停用或删除）
type wfRolePick func(*WorkflowTask) (ep RoleEndpoint, ok bool)

func (t *WorkflowTask) developerEndpoint(unitID string) RoleEndpoint {
	if u := t.findUnit(unitID); u != nil && u.DevOverride != nil {
		return *u.DevOverride
	}
	return t.RoleConfig.Developer
}

// pickRole 核心角色的取法；合入子代理沿用程序员的配置
func pickRole(role, unitID string) wfRolePick {
	return func(t *WorkflowTask) (RoleEndpoint, bool) {
		switch role {
		case wfRolePM:
			return t.RoleConfig.PM, true
		case wfRoleArchitect:
			return t.RoleConfig.Architect, true
		case wfRoleGuardian:
			return t.RoleConfig.guardianConfig().Role, true
		default:
			return t.developerEndpoint(unitID), true
		}
	}
}

func pickReviewer(slotID string) wfRolePick {
	return func(t *WorkflowTask) (RoleEndpoint, bool) {
		for _, r := range t.RoleConfig.enabledReviewers() {
			if r.ID == slotID {
				return r.Role, true
			}
		}
		return RoleEndpoint{}, false
	}
}

func endpointModel(m string) string {
	if m == "default" {
		return ""
	}
	return m
}

func sameEndpoint(a, b RoleEndpoint) bool {
	return normAgent(a.Agent) == normAgent(b.Agent) && endpointModel(a.Model) == endpointModel(b.Model) &&
		a.Effort == b.Effort &&
		normalizeSessionPermMode(normAgent(a.Agent), a.PermissionMode) == normalizeSessionPermMode(normAgent(b.Agent), b.PermissionMode)
}

func endpointLabel(ep RoleEndpoint) string {
	model := endpointModel(ep.Model)
	if model == "" {
		model = "默认模型"
	}
	label := agentName(normAgent(ep.Agent)) + " · " + model
	if ep.Effort != "" {
		label += " · " + ep.Effort
	}
	return label
}

// currentRole 返回此刻该用的配置 use，以及任务里登记的配置 cfg（供 trackRoleCall 判断之后有没有再变）。
// 调用方拿着的 task 是快照：快照之后没改过就用调用方给的 ep，改过就用最新的。
func (h *workflowHub) currentRole(task *WorkflowTask, pick wfRolePick, ep RoleEndpoint) (use, cfg RoleEndpoint, ok bool) {
	snap, _ := pick(task)
	fresh, found := h.store.get(task.ID)
	if !found {
		return ep, snap, true
	}
	cfg, ok = pick(fresh)
	if !ok || sameEndpoint(cfg, snap) {
		return ep, cfg, ok
	}
	return cfg, cfg, true
}

// wfRoleCall 一次正在执行的代理调用；角色配置变了就取消它，由发起方按新配置重来
type wfRoleCall struct {
	taskID string
	pick   wfRolePick
	cfg    RoleEndpoint
	cancel context.CancelFunc
	stale  atomic.Bool
}

func (c *wfRoleCall) check(t *WorkflowTask) {
	if now, ok := c.pick(t); ok && sameEndpoint(now, c.cfg) {
		return
	}
	c.stale.Store(true)
	c.cancel()
}

// trackRoleCall 登记一次即将开始的调用。登记后立刻复查一遍：取配置和登记之间恰好改了配置，也不会漏掉。
func (h *workflowHub) trackRoleCall(taskID string, pick wfRolePick, cfg RoleEndpoint, cancel context.CancelFunc) (*wfRoleCall, func()) {
	c := &wfRoleCall{taskID: taskID, pick: pick, cfg: cfg, cancel: cancel}
	h.mu.Lock()
	if h.roleCalls == nil {
		h.roleCalls = map[*wfRoleCall]struct{}{}
	}
	h.roleCalls[c] = struct{}{}
	h.mu.Unlock()
	if fresh, ok := h.store.get(taskID); ok {
		c.check(fresh)
	}
	return c, func() {
		h.mu.Lock()
		delete(h.roleCalls, c)
		h.mu.Unlock()
	}
}

// stopStaleRoleCalls 停下这个任务里配置已经过期的在途调用
func (h *workflowHub) stopStaleRoleCalls(taskID string) {
	fresh, ok := h.store.get(taskID)
	if !ok {
		return
	}
	h.mu.Lock()
	var calls []*wfRoleCall
	for c := range h.roleCalls {
		if c.taskID == taskID {
			calls = append(calls, c)
		}
	}
	h.mu.Unlock()
	for _, c := range calls {
		c.check(fresh)
	}
}

// runRoleHeadless 用角色当前的配置跑一次无头调用；跑到一半换了配置就停掉，按新配置重跑。
// onStart 在每次真正开跑前告知所用配置，可为 nil；返回的 RoleEndpoint 是最后一次实际使用的配置。
func (h *workflowHub) runRoleHeadless(ctx context.Context, task *WorkflowTask, pick wfRolePick, opts HeadlessReviewOpts, onStart func(RoleEndpoint)) (HeadlessReviewOutput, RoleEndpoint, error) {
	for {
		use, cfg, ok := h.currentRole(task, pick, opts.Endpoint)
		if !ok {
			return HeadlessReviewOutput{}, use, errRoleWithdrawn
		}
		if onStart != nil {
			onStart(use)
		}
		runCtx, cancel := context.WithCancel(ctx)
		call, untrack := h.trackRoleCall(task.ID, pick, cfg, cancel)
		var out HeadlessReviewOutput
		err := runCtx.Err()
		if err == nil {
			runOpts := opts
			runOpts.Endpoint = use
			out, err = h.factory.RunHeadlessJSON(runCtx, runOpts)
		}
		untrack()
		cancel()
		// 赶在停下之前已经跑完的结果照常采用
		if err == nil || ctx.Err() != nil || !call.stale.Load() {
			return out, use, err
		}
		log.Printf("workflow [%s] 角色配置已更换，停下 %s 的无头调用", task.ID, endpointLabel(use))
	}
}

// roleSwitchNote 中途换人后重发本轮要求时的开头说明
func roleSwitchNote(role string) string {
	if role == wfRoleDeveloper || role == wfRoleMerger {
		return "（系统提示：这一轮执行到一半时更换了 CLI 或模型，之前的执行已停下。工作区里已有的改动都保留着，请先查看 git status 和 git diff 弄清现状，再接着做完，不要推倒重来。本轮要求如下。）\n\n"
	}
	return "（系统提示：上一次回复进行到一半时更换了 CLI 或模型，已停下，请接着完成。本轮要求如下。）\n\n"
}

const (
	wfHandoverMaxBytes    = 40 << 10
	wfHandoverMsgMaxBytes = 24 << 10
)

var wfTurnTokenRe = regexp.MustCompile(`\[WF_(?:DONE|BLOCKED):[^\]]*\]`)

// roleHandover 换了 CLI 后新会话看不到之前的对话：把该频道最近的对话整理成交接说明，没有换过 CLI 时返回空串。
// 程序员按轮派活时要求本身就是完整的，只有人工接管期间的对话需要交接。
func (h *workflowHub) roleHandover(taskID, channel, role, agent string) string {
	t, ok := h.store.get(taskID)
	if !ok {
		return ""
	}
	switch role {
	case wfRolePM, wfRoleArchitect:
	case wfRoleDeveloper:
		if u := t.findUnit(channel); u == nil || !u.HumanTakeover {
			return ""
		}
	default:
		return ""
	}
	// 最后一条回复之后的用户消息就是本轮要求，不重复带
	msgs := t.Messages[channel]
	last := len(msgs) - 1
	for ; last >= 0; last-- {
		m := msgs[last]
		if m.Role == "assistant" && m.Author == roleDisplayName(role) && strings.TrimSpace(m.Text) != "" {
			break
		}
	}
	if last < 0 || msgs[last].Agent == "" || normAgent(msgs[last].Agent) == normAgent(agent) {
		return ""
	}
	var parts []string
	budget := wfHandoverMaxBytes
	for i := last; i >= 0 && budget > 0; i-- {
		m := msgs[i]
		text := strings.TrimSpace(wfTurnTokenRe.ReplaceAllString(m.Text, ""))
		if (m.Role != "assistant" && m.Role != "user") || text == "" {
			continue
		}
		if clipped, cut := truncateHeadUTF8(text, min(budget, wfHandoverMsgMaxBytes)); cut {
			text = clipped + "\n...(已截断)..."
		}
		budget -= len(text)
		who := "用户"
		if m.Role == "assistant" {
			who = firstNonEmpty(m.Author, roleDisplayName(role))
		}
		parts = append(parts, "【"+who+"】\n"+text)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## 交接说明\n你中途接手「%s」，之前由 %s 负责。下面是最近的对话（工具调用略去），请在此基础上继续，不要从头重来。\n\n", roleDisplayName(role), agentName(normAgent(msgs[last].Agent)))
	for i := len(parts) - 1; i >= 0; i-- {
		b.WriteString(parts[i] + "\n\n")
	}
	b.WriteString("## 本轮要求\n")
	return b.String()
}

// WorkflowRolesPatch 只改给出的角色，其余保持不变
type WorkflowRolesPatch struct {
	PM        *RoleEndpoint  `json:"pm,omitempty"`
	Architect *RoleEndpoint  `json:"architect,omitempty"`
	Developer *RoleEndpoint  `json:"developer,omitempty"`
	Reviewers []ReviewerSlot `json:"reviewers,omitempty"`
}

// updateTaskRoles 直接修改单个任务的角色配置并立刻生效
func (h *workflowHub) updateTaskRoles(taskID string, p WorkflowRolesPatch) (*WorkflowTask, error) {
	if p.PM == nil && p.Architect == nil && p.Developer == nil && len(p.Reviewers) == 0 {
		return nil, errors.New("没有要修改的角色")
	}
	if h.isDeleting(taskID) || h.isArchiving(taskID) {
		return nil, errors.New("任务正在删除或归档，无法修改角色配置")
	}
	return h.applyTaskRoles(taskID, func(cfg *WorkflowPresetConfig) error {
		next := cfg.clone()
		if p.PM != nil {
			next.PM = *p.PM
		}
		if p.Architect != nil {
			next.Architect = *p.Architect
		}
		if p.Developer != nil {
			next.Developer = *p.Developer
		}
		if len(p.Reviewers) > 0 {
			next.Reviewers = append([]ReviewerSlot(nil), p.Reviewers...)
		}
		if err := next.normalize(); err != nil {
			return err
		}
		cfg.PM, cfg.Architect, cfg.Developer, cfg.Reviewers = next.PM, next.Architect, next.Developer, next.Reviewers
		return nil
	})
}

// applyTaskRoles 用 mutate 修改任务的角色配置，并让改动立刻生效。
func (h *workflowHub) applyTaskRoles(taskID string, mutate func(cfg *WorkflowPresetConfig) error) (*WorkflowTask, error) {
	var closePM, closeArch, requeue bool
	updated, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if t.ArchivedAt > 0 {
			return errTaskArchived
		}
		if isTerminalWorkflowStatus(t.Status) {
			return errors.New("任务已结束，无法修改角色配置")
		}
		prev := t.RoleConfig.clone()
		if err := mutate(&t.RoleConfig); err != nil {
			return err
		}
		cur := t.RoleConfig
		// 换了 CLI，旧会话 ID 对新 CLI 没有意义
		if normAgent(prev.PM.Agent) != normAgent(cur.PM.Agent) {
			t.PMSessionID = ""
			closePM = true
		}
		if normAgent(prev.Architect.Agent) != normAgent(cur.Architect.Agent) {
			t.ArchitectSessionID = ""
			closeArch = true
		}
		if normAgent(prev.Developer.Agent) != normAgent(cur.Developer.Agent) {
			for _, u := range t.Units {
				if u.DevOverride == nil {
					u.DevSessionID = ""
				}
			}
		}
		requeue = requeueAfterRoleChange(t, prev)
		return nil
	})
	if err != nil {
		return nil, err
	}
	h.stopStaleRoleCalls(taskID)
	if closePM && h.currentChannelToken(taskID, wfRolePM) == 0 {
		h.closeSession(taskID, wfRolePM)
	}
	if closeArch && h.currentChannelToken(taskID, wfRoleArchitect) == 0 {
		h.closeSession(taskID, wfRoleArchitect)
	}
	h.broadcastTask(updated)
	if requeue {
		h.scheduleUnits(taskID)
	}
	return updated, nil
}

// requeueAfterRoleChange 把因为原来的 CLI / 模型出错而停下、且出错角色刚被更换的单元重新排队。
func requeueAfterRoleChange(t *WorkflowTask, prev WorkflowPresetConfig) bool {
	if t.Status != wfTaskExecuting {
		return false
	}
	cur := t.RoleConfig
	devChanged := !sameEndpoint(prev.Developer, cur.Developer)
	archChanged := !sameEndpoint(prev.Architect, cur.Architect)
	revsChanged := !sameReviewerSlots(prev.enabledReviewers(), cur.enabledReviewers())
	requeued := false
	for _, u := range t.Units {
		if u.Status != wfUnitRunnerError || u.HumanTakeover || u.TerminalChatID != "" {
			continue
		}
		// 测试、审查阶段的执行器错误也可能来自架构师兜底或仲裁
		archFailed := archChanged && strings.Contains(u.LastError, "架构师")
		actor, who := "", ""
		switch {
		case u.FailedPhase == "coding" && devChanged && u.DevOverride == nil:
			actor, who = "developer", "程序员"
		case u.FailedPhase == "reviewing" && revsChanged:
			actor, who = "reviewer", "审查员"
		case u.FailedPhase == "reviewing" && archFailed:
			actor, who = "reviewer", "架构师"
		case u.FailedPhase == "testing" && archFailed:
			actor, who = "developer", "架构师"
		default:
			continue
		}
		u.Generation++
		u.Status = wfUnitQueued
		u.WaitingReason = ""
		u.LastError = ""
		u.NeedsHumanDecision = false
		u.ActiveActor = actor
		u.Activity = who + "配置已更新，重新排队"
		requeued = true
	}
	if requeued {
		recomputeFeatureStatuses(t)
	}
	return requeued
}

// syncActiveWorkflowPresets 将刚保存的工作流配置同步到对应作用域下全部进行中（未归档且非终态）的编排任务，立刻生效。
func (h *workflowHub) syncActiveWorkflowPresets(project string, cfg WorkflowPresetConfig) int {
	if h == nil || h.store == nil {
		return 0
	}
	synced := 0
	for _, snap := range h.store.allTasks() {
		if snap == nil || snap.ArchivedAt > 0 || isTerminalWorkflowStatus(snap.Status) {
			continue
		}
		if project != "" {
			if snap.Project != project {
				continue
			}
		} else if h.s != nil && h.s.hasProjectWorkflowPreset(snap.Project) {
			continue
		}
		_, err := h.applyTaskRoles(snap.ID, func(cur *WorkflowPresetConfig) error {
			next := cfg.clone()
			cur.PM = next.PM
			cur.Architect = next.Architect
			cur.Developer = next.Developer
			cur.Reviewers = next.Reviewers
			cur.Guardian = next.Guardian
			cur.MaxConcurrentAgents = next.MaxConcurrentAgents
			cur.MaxFixRounds = next.MaxFixRounds
			cur.MaxRollbacks = next.MaxRollbacks
			cur.MaxArchInterventions = next.MaxArchInterventions
			cur.MaxPMReviewRounds = next.MaxPMReviewRounds
			return nil
		})
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errTaskArchived) {
				log.Printf("workflow [%s] 同步角色配置失败: %v", snap.ID, err)
			}
			continue
		}
		synced++
	}
	return synced
}
