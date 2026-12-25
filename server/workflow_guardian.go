package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// L1 确定性引擎看门狗 + L2 可选流程守护者（Guardian）：
//   - L1（零 Token、所有编排任务默认受益）：
//     1. 瞬时网络/满载/5xx 自动退避重试（复用 auto_retry.go 分类，覆盖流式会话与无头审查/终验）；
//     2. 活跃度心跳与权限感知超时（等待人工批权限期间暂停计时，静默无事件触发停滞信号）；
//     3. 编排关键门禁与阻塞状态接入 notify.go（Web Push / ntfy / Bark）。
//   - L2（启动任务时可选、运行中可开关与调整）：
//     1. 事件 Hook 唤醒（带单调 seq 去抖合并）+ 定时巡检配置（先跑零 Token 探针，仅异常时唤醒 LLM）；
//     2. 独立并发槽位（与业务 MaxConcurrentAgents 隔离，且无头调用完成即释放，防槽位被退避占满）；
//     3. 专用受约束事务动作（guardianRetryUnit / guardianResumeTask / guardianNudgeChannel），严禁调用通用人工重试/恢复入口；
//     4. 绝不替人批权限、绝不 force_approve、绝不合入主线、绝不增加修复预算、绝不干预手动暂停/终验 hold/人工接管。

const (
	wfDefaultTurnTimeout      = 30 * time.Minute // 单轮静默上限：连续这么久没有任何输出/工具/活动事件才判超时
	wfDefaultTurnHardCap      = 3 * time.Hour    // 单轮活跃时长硬上限：持续有事件但迟迟不结束的失控 turn 兜底
	wfDefaultWatchdogTick     = 15 * time.Second
	wfDefaultGuardianDebounce = 3 * time.Second
	wfDefaultGuardianTimeout  = 5 * time.Minute
	wfDefaultRetryBackoff     = 2 * time.Second
	wfGuardianMaxLogs         = 40
	wfGuardianSlotCap         = 4
	wfToolLoopThreshold       = 6
)

type wfToolRecord struct {
	hash  string // 完整 ToolName + "\x00" + Text 的 SHA-256 哈希，杜绝截断前缀碰撞
	label string // 仅用于人类可读提示
}

// wfChannelLive 追踪单频道当前活跃 turn 的实时心跳与工具调用序列（仅内存态）
type wfChannelLive struct {
	taskID       string
	channel      string
	role         string
	unitID       string
	startedAt    time.Time
	lastEventAt  time.Time
	recentTools  []wfToolRecord
	idleSignaled bool
	loopSignaled bool
}

// wfGuardianPending 单个任务的 Hook 事件去抖合并队列（带单调 seq 防旧定时器误冲刷）
type wfGuardianPending struct {
	seq     uint64
	timer   *time.Timer
	trigger string
	signals []guardianSignal
}

// wfGuardianFollowup 冷却跳过 / noop_wait / 多单元阻塞后的可取消一次性复查定时器
type wfGuardianFollowup struct {
	seq   uint64
	timer *time.Timer
}

type guardianSignal struct {
	Kind          string // unit_blocked | task_paused | idle_stall | tool_loop | perm_waiting | dag_stalled | restart_interrupted
	Target        string // unitID | architect | pm | task
	Summary       string
	SigKey        string // 稳定去重键（含状态/代次/错误摘要）
	LiveStartedAt int64  // 仅 idle_stall / tool_loop 填写：原活跃 turn 启动时间戳(ns)，执行纠偏前必须核验仍为同一活跃轮次
}

// GuardianDecisionDoc 守护者无头结构化 JSON 输出
type GuardianDecisionDoc struct {
	Decision          string `json:"decision"`
	Target            string `json:"target"`
	Diagnosis         string `json:"diagnosis"`
	Message           string `json:"message"`
	DelaySeconds      int    `json:"delay_seconds"`
	RecommendedAction string `json:"recommended_action"`
}

func validateGuardianDecisionDoc(doc *GuardianDecisionDoc) error {
	if doc == nil {
		return errors.New("守护者返回结果为空")
	}
	switch doc.Decision {
	case "noop_wait", "nudge_channel", "retry_unit", "resume_task", "escalate_human":
	default:
		return fmt.Errorf("守护者返回非法 decision: %q", doc.Decision)
	}
	if strings.TrimSpace(doc.Diagnosis) == "" {
		return errors.New("守护者未提供诊断说明 diagnosis")
	}
	return nil
}

// ============================================================================
// L1: 瞬时故障分类与退避重试
// ============================================================================

var (
	wfHopelessErrRe  = regexp.MustCompile(`(?i)context canceled|invalid_argument|invalid request|unauthenticated|unauthorized|permission_denied|permission denied|forbidden|quota|usage limit|billing|content safety|safety filter|not_found|context_length_exceeded|prompt is too long|审查超时|校验失败|JSON 解析失败|格式不合法|漏报待核验|\b(code|HTTP)\s+4(00|01|03|04|22)\b|log ?in|credential|auth(entication)?\s+(fail|error|invalid)`)
	wfTransientErrRe = regexp.MustCompile(`(?i)connection (lost|reset|dropped|refused|closed)|broken pipe|unexpected eof|\beof\b|econnreset|etimedout|tls handshake timeout|stream (disconnected|reading error|broken)|overloaded|at capacity|no capacity available|capacity[_ ]exhausted|high demand|high traffic|temporarily (unavailable|disabled)|bad gateway|service unavailable|gateway timeout|server_error|internal_server_error|\bUNAVAILABLE\b|\b(code|HTTP)\s+50[0234]\b|502 bad gateway|503 service unavailable|504 gateway timeout|network (issue|error)|http2`)
)

// workflowTransientRetryable 判断编排执行器错误是否属于网络抖动/上游满载/5xx 等可自动退避重试的瞬时故障。
func workflowTransientRetryable(agent, errMsg string) (string, bool) {
	msg := strings.TrimSpace(errMsg)
	if msg == "" {
		return "", false
	}
	if wfHopelessErrRe.MatchString(msg) {
		return "", false
	}
	switch normAgent(agent) {
	case agentClaude:
		if retryable(msg) {
			return "连接中断", true
		}
	case agentCodex:
		if p, ok := codexPlan("", msg); ok {
			return p.what, true
		}
	case agentAgy:
		if p, ok := agyPlan(msg); ok {
			return p.what, true
		}
	case agentOmp:
		if p, ok := ompPlan(msg); ok {
			return p.what, true
		}
	case agentOpencode:
		if p, ok := opencodePlan(msg); ok {
			return p.what, true
		}
	case agentDsh:
		if p, ok := dshPlan(msg); ok {
			return p.what, true
		}
	}
	if wfTransientErrRe.MatchString(msg) {
		low := strings.ToLower(msg)
		switch {
		case strings.Contains(low, "capacity") || strings.Contains(low, "overload") || strings.Contains(low, "high demand"):
			return "模型满载", true
		case strings.Contains(low, "502") || strings.Contains(low, "503") || strings.Contains(low, "504") || strings.Contains(low, "server") || strings.Contains(low, "unavailable"):
			return "服务端瞬时异常", true
		default:
			return "连接瞬时中断", true
		}
	}
	return "", false
}

func workflowSleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (h *workflowHub) turnTimeout() time.Duration {
	if h.turnTimeoutDur > 0 {
		return h.turnTimeoutDur
	}
	return wfDefaultTurnTimeout
}

func (h *workflowHub) turnHardCap() time.Duration {
	if h.turnHardCapDur > 0 {
		return h.turnHardCapDur
	}
	return wfDefaultTurnHardCap
}

func (h *workflowHub) clockTick() time.Duration {
	if h.clockTickDur > 0 {
		return h.clockTickDur
	}
	return time.Second
}

func (h *workflowHub) watchdogTickInterval() time.Duration {
	if h.watchdogTickDur > 0 {
		return h.watchdogTickDur
	}
	return wfDefaultWatchdogTick
}

func (h *workflowHub) guardianDebounce() time.Duration {
	if h.guardianDebounceDur > 0 {
		return h.guardianDebounceDur
	}
	return wfDefaultGuardianDebounce
}

func (h *workflowHub) guardianTimeout() time.Duration {
	if h.guardianTimeoutDur > 0 {
		return h.guardianTimeoutDur
	}
	return wfDefaultGuardianTimeout
}

func (h *workflowHub) retryBackoff(attempt int) time.Duration {
	base := h.retryBackoffBase
	if base <= 0 {
		base = wfDefaultRetryBackoff
	}
	if attempt <= 1 {
		return base
	}
	return base * time.Duration(1<<(attempt-1))
}

func (h *workflowHub) effectiveIdleLimit(cfg GuardianConfig) time.Duration {
	if h.guardianIdleDur > 0 {
		return h.guardianIdleDur
	}
	return time.Duration(cfg.IdleTimeoutMinutes) * time.Minute
}

func (h *workflowHub) effectiveCooldown(cfg GuardianConfig) time.Duration {
	if h.guardianCooldownOverride > 0 {
		return h.guardianCooldownOverride
	}
	return time.Duration(cfg.CooldownSeconds) * time.Second
}

// ============================================================================
// L1: 频道活跃度追踪与权限感知超时上下文
// ============================================================================

func (h *workflowHub) pendingPermCountLocked(taskID, channel string) int {
	n := 0
	for _, pe := range h.perms {
		if pe.taskID == taskID && pe.channel == channel {
			n++
		}
	}
	return n
}

func (h *workflowHub) beginChannelLive(taskID, channel, role, unitID string) {
	now := time.Now()
	key := taskID + ":" + channel
	h.mu.Lock()
	h.channelLive[key] = &wfChannelLive{
		taskID:      taskID,
		channel:     channel,
		role:        role,
		unitID:      unitID,
		startedAt:   now,
		lastEventAt: now,
	}
	h.mu.Unlock()
}

func makeToolRecord(toolName, rawText string) (wfToolRecord, bool) {
	detail := strings.TrimSpace(rawText)
	name := strings.TrimSpace(toolName)
	// 无可区分参数的工具条目（如 Codex 文件修改事件仅含 type 且 command 为空）不计入死循环签名，避免健康编码被误杀
	if name == "" || detail == "" {
		return wfToolRecord{}, false
	}
	sum := sha256.Sum256([]byte(name + "\x00" + detail))
	return wfToolRecord{
		hash:  hex.EncodeToString(sum[:16]),
		label: name + "|" + oneLine(detail, 100),
	}, true
}

func (h *workflowHub) touchChannelLive(taskID, channel, toolName, toolText string) {
	now := time.Now()
	key := taskID + ":" + channel
	rec, hasTool := makeToolRecord(toolName, toolText)

	var loopTriggered bool
	var loopLabel string
	var loopHash string
	var startedNS int64
	h.mu.Lock()
	lv := h.channelLive[key]
	if lv != nil {
		lv.lastEventAt = now
		lv.idleSignaled = false
		if hasTool {
			lv.recentTools = append(lv.recentTools, rec)
			if len(lv.recentTools) > 12 {
				lv.recentTools = lv.recentTools[len(lv.recentTools)-12:]
			}
			if !lv.loopSignaled && hasConsecutiveToolLoopRecords(lv.recentTools, wfToolLoopThreshold) {
				lv.loopSignaled = true
				loopTriggered = true
				loopLabel = rec.label
				loopHash = rec.hash
				startedNS = lv.startedAt.UnixNano()
			} else if len(lv.recentTools) >= 2 && lv.recentTools[len(lv.recentTools)-1].hash != lv.recentTools[len(lv.recentTools)-2].hash {
				lv.loopSignaled = false
			}
		}
	}
	h.mu.Unlock()
	if loopTriggered {
		h.triggerGuardianHook(taskID, "hook:tool_loop", channel, guardianSignal{
			Kind:          "tool_loop",
			Target:        channel,
			Summary:       fmt.Sprintf("频道 %s 连续 %d 次重复调用相同工具（%s），疑似陷入死循环", channel, wfToolLoopThreshold, loopLabel),
			SigKey:        "tool_loop:" + channel + ":" + loopHash,
			LiveStartedAt: startedNS,
		})
	}
}

func (h *workflowHub) endChannelLive(taskID, channel string) {
	key := taskID + ":" + channel
	h.mu.Lock()
	delete(h.channelLive, key)
	h.mu.Unlock()
}

func (h *workflowHub) clearChannelLiveForTask(taskID string) {
	prefix := taskID + ":"
	h.mu.Lock()
	for k := range h.channelLive {
		if strings.HasPrefix(k, prefix) {
			delete(h.channelLive, k)
		}
	}
	h.mu.Unlock()
}

func hasConsecutiveToolLoopRecords(tools []wfToolRecord, threshold int) bool {
	if threshold <= 1 || len(tools) < threshold {
		return false
	}
	last := tools[len(tools)-1].hash
	if last == "" {
		return false
	}
	for i := len(tools) - threshold; i < len(tools); i++ {
		if tools[i].hash != last {
			return false
		}
	}
	return true
}

func hasConsecutiveToolLoop(tools []string, threshold int) bool {
	if threshold <= 1 || len(tools) < threshold {
		return false
	}
	recs := make([]wfToolRecord, 0, len(tools))
	for _, s := range tools {
		name, detail, ok := strings.Cut(s, "|")
		if !ok {
			return false
		}
		r, valid := makeToolRecord(name, detail)
		if !valid {
			return false
		}
		recs = append(recs, r)
	}
	return hasConsecutiveToolLoopRecords(recs, threshold)
}

// wfTurnTimeout 单轮超时状态：Load 判断是否已因超时取消，Reason 给出可读原因。
type wfTurnTimeout struct {
	fired  atomic.Bool
	mu     sync.Mutex
	reason string
}

func (t *wfTurnTimeout) Load() bool { return t.fired.Load() }

func (t *wfTurnTimeout) Reason() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.reason
}

func (t *wfTurnTimeout) fire(reason string) {
	t.mu.Lock()
	t.reason = reason
	t.mu.Unlock()
	t.fired.Store(true)
}

// withActiveTurnTimeout 创建“权限等待期间暂停计时”的单轮超时上下文，两道闸：
//   - idleLimit：频道连续 idleLimit 没有任何输出、工具或活动事件才判超时。跑长测试、分批等后台任务的
//     正常 turn 只要还在陆续产出事件就不会被误杀（此前按累计活跃 30 分钟一刀切，十几轮 -race 测试必超时）；
//   - hardCap：累计活跃时长（不含等权限）超过 hardCap 无论是否有事件都终止，兜住持续输出却永不结束的失控 turn。
//
// 等待人工批权限期间两道闸都暂停计时，避免用户迟迟未审批弹窗时把正常等待授权的 CLI 进程直接误杀。
func (h *workflowHub) withActiveTurnTimeout(parent context.Context, taskID, channel string, idleLimit, hardCap time.Duration) (context.Context, context.CancelFunc, *wfTurnTimeout) {
	ctx, cancel := context.WithCancel(parent)
	state := &wfTurnTimeout{}
	if idleLimit <= 0 && hardCap <= 0 {
		return ctx, cancel, state
	}
	minLimit := idleLimit
	if minLimit <= 0 || (hardCap > 0 && hardCap < minLimit) {
		minLimit = hardCap
	}
	tickDur := h.clockTick()
	if tickDur > minLimit/2 && minLimit >= 10*time.Millisecond {
		tickDur = minLimit / 4
		if tickDur < 5*time.Millisecond {
			tickDur = 5 * time.Millisecond
		}
	}
	key := taskID + ":" + channel
	go func() {
		ticker := time.NewTicker(tickDur)
		defer ticker.Stop()
		var activeElapsed time.Duration
		lastTick := time.Now()
		// idleBase：静默计时起点的下限（turn 开始或最近一次权限等待结束），与频道最近事件时间取较晚者
		idleBase := lastTick
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				dt := now.Sub(lastTick)
				lastTick = now
				h.mu.Lock()
				waitingPerm := h.pendingPermCountLocked(taskID, channel) > 0
				var lastEvent time.Time
				if lv := h.channelLive[key]; lv != nil {
					lastEvent = lv.lastEventAt
				}
				h.mu.Unlock()
				if waitingPerm {
					idleBase = now
					continue
				}
				activeElapsed += dt
				if hardCap > 0 && activeElapsed >= hardCap {
					state.fire(fmt.Sprintf("活跃时间超过 %s 上限仍未完成", formatCompactDuration(hardCap)))
					cancel()
					return
				}
				if idleLimit > 0 {
					since := idleBase
					if lastEvent.After(since) {
						since = lastEvent
					}
					if silent := now.Sub(since); silent >= idleLimit {
						state.fire(fmt.Sprintf("连续 %s 没有任何输出或工具事件", formatCompactDuration(idleLimit)))
						cancel()
						return
					}
				}
			}
		}
	}()
	return ctx, cancel, state
}

// ============================================================================
// L1: 编排通知桥接（复用 notify.go 的 Web Push / ntfy / Bark）
// ============================================================================

func (h *workflowHub) notifyWorkflow(task *WorkflowTask, kind, unitID, title, body, dedupeKey string) {
	if task == nil || task.ArchivedAt > 0 {
		return
	}
	if h.notifyFn == nil && h.s == nil {
		return
	}
	now := time.Now()
	if dedupeKey != "" {
		fullKey := task.ID + ":" + dedupeKey
		h.mu.Lock()
		if prev, ok := h.notifiedKeys[fullKey]; ok && now.Sub(prev) < 5*time.Minute {
			h.mu.Unlock()
			return
		}
		h.notifiedKeys[fullKey] = now
		if len(h.notifiedKeys) > 512 {
			for k, ts := range h.notifiedKeys {
				if now.Sub(ts) >= 10*time.Minute {
					delete(h.notifiedKeys, k)
				}
			}
		}
		h.mu.Unlock()
	}
	n := Notice{
		Kind:       kind,
		Title:      title,
		Body:       oneLine(body, 220),
		WorkflowID: task.ID,
		UnitID:     unitID,
	}
	if h.notifyFn != nil {
		h.notifyFn(n)
		return
	}
	go h.s.notify(n)
}

func (h *workflowHub) guardianAutoHandlesEvent(task *WorkflowTask) bool {
	if task == nil || task.ArchivedAt > 0 || task.ManualPaused || task.FinalVerdict == "hold" {
		return false
	}
	cfg := task.RoleConfig.guardianConfig()
	return cfg.Enabled && cfg.hookWakeupEnabled()
}

// ============================================================================
// 权限与资格单一真值判断（守护者红线收口）
// ============================================================================

// isTaskGuardianResumable 严格判断任务是否属于允许守护者自动恢复的“异常暂停”：
// 拒绝手动暂停、归档暂停、终验 hold 门禁以及缺少 PauseKind 的历史旧任务（保守要求人工恢复）。
func isTaskGuardianResumable(t *WorkflowTask) bool {
	if t == nil || t.ArchivedAt > 0 || t.Status != wfTaskPaused {
		return false
	}
	if t.ManualPaused || t.FinalVerdict == "hold" {
		return false
	}
	return t.PauseKind == wfPauseAbnormal
}

// isUnitGuardianAutoRecoverable 严格判断单元是否允许守护者自动重试：
// 拒绝人工接管、终端接管，以及所有因测试/审查/合并止损或人工裁决转阻塞的单元（含 runner_error/testing 与 merge_conflict/merging）。
func isUnitGuardianAutoRecoverable(u *WorkflowUnit) bool {
	if u == nil || u.HumanTakeover || strings.TrimSpace(u.TerminalChatID) != "" || u.NeedsHumanDecision {
		return false
	}
	// 无论状态是 waiting_human、runner_error 还是 merge_conflict，
	// testing / review_changes / merging 均代表止损门禁或需人工裁决，绝不自动重试或纠偏续跑
	if u.FailedPhase == "testing" || u.FailedPhase == "review_changes" || u.FailedPhase == "merging" {
		return false
	}
	switch u.Status {
	case wfUnitRunnerError, wfUnitEnvironmentBlocked, wfUnitMergeConflict:
		return true
	case wfUnitWaitingHuman:
		// 仅允许编码阶段缺失完成令牌/提交失败，或服务重启中断（含审查阶段重启）自动恢复
		return u.FailedPhase == "coding" || u.FailedPhase == "reviewing" || strings.HasPrefix(u.WaitingReason, "rcweb 重启中断")
	default:
		return false
	}
}

// ============================================================================
// L1 + L2: 后台看门狗循环（静默检测 + 孤儿队列自愈 + 定时零 Token 探针）
// ============================================================================

func (h *workflowHub) ensureWatchdog() {
	h.mu.Lock()
	if h.shuttingDown || h.watchdogStop != nil {
		h.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	h.watchdogStop = cancel
	h.watchdogDone = done
	h.mu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(h.watchdogTickInterval())
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.runWatchdogSweep(ctx)
			}
		}
	}()
}

func (h *workflowHub) stopWatchdog() {
	h.mu.Lock()
	h.shuttingDown = true
	stop := h.watchdogStop
	done := h.watchdogDone
	h.watchdogStop = nil
	h.watchdogDone = nil
	for tid, p := range h.guardianPending {
		if p != nil && p.timer != nil {
			p.timer.Stop()
		}
		delete(h.guardianPending, tid)
	}
	for tid, f := range h.guardianFollowup {
		if f != nil && f.timer != nil {
			f.timer.Stop()
		}
		delete(h.guardianFollowup, tid)
	}
	for tid, cancel := range h.guardianCancel {
		if cancel != nil {
			cancel()
		}
		delete(h.guardianCancel, tid)
	}
	h.mu.Unlock()

	if stop != nil {
		stop()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
}

// cancelGuardianOnly 仅取消守护者的待触发 Hook、复查定时器与在途诊断协程，严禁删除业务频道的 L1 channelLive 心跳表。
func (h *workflowHub) cancelGuardianOnly(taskID string) {
	h.mu.Lock()
	if p := h.guardianPending[taskID]; p != nil {
		if p.timer != nil {
			p.timer.Stop()
		}
		delete(h.guardianPending, taskID)
	}
	if f := h.guardianFollowup[taskID]; f != nil {
		if f.timer != nil {
			f.timer.Stop()
		}
		delete(h.guardianFollowup, taskID)
	}
	cancel := h.guardianCancel[taskID]
	delete(h.guardianCancel, taskID)
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// cancelGuardianForTask 在任务取消/暂停/归档/删除/合入完成时同时取消守护者并清空该任务的 channelLive。
func (h *workflowHub) cancelGuardianForTask(taskID string) {
	h.cancelGuardianOnly(taskID)
	h.clearChannelLiveForTask(taskID)
}

func (h *workflowHub) scheduleGuardianFollowup(taskID string, delay time.Duration) {
	if delay < 20*time.Millisecond {
		delay = 20 * time.Millisecond
	}
	h.mu.Lock()
	if h.shuttingDown || h.taskCancelling[taskID] {
		h.mu.Unlock()
		return
	}
	if old := h.guardianFollowup[taskID]; old != nil && old.timer != nil {
		old.timer.Stop()
	}
	h.guardianTimerSeq++
	seq := h.guardianTimerSeq
	tid := taskID
	f := &wfGuardianFollowup{seq: seq}
	f.timer = time.AfterFunc(delay, func() {
		h.fireGuardianFollowup(tid, seq)
	})
	h.guardianFollowup[taskID] = f
	h.mu.Unlock()
}

func (h *workflowHub) fireGuardianFollowup(taskID string, seq uint64) {
	h.mu.Lock()
	cur := h.guardianFollowup[taskID]
	if h.shuttingDown || h.taskCancelling[taskID] || cur == nil || cur.seq != seq {
		h.mu.Unlock()
		return
	}
	delete(h.guardianFollowup, taskID)
	running := h.guardianRunning[taskID]
	h.mu.Unlock()

	if running {
		h.scheduleGuardianFollowup(taskID, h.guardianDebounce())
		return
	}
	task, ok := h.store.get(taskID)
	if !ok || task == nil || task.ArchivedAt > 0 || task.ManualPaused || task.FinalVerdict == "hold" || isTerminalWorkflowStatus(task.Status) || task.Status == wfTaskMerging {
		return
	}
	cfg := task.RoleConfig.guardianConfig()
	if !cfg.Enabled {
		return
	}
	now := time.Now()
	signals := h.probeTaskHealth(task, now, h.effectiveIdleLimit(cfg))
	if len(signals) == 0 {
		h.mu.Lock()
		delete(h.guardianEscSig, taskID)
		h.mu.Unlock()
		return
	}
	sigHash := hashGuardianSignals(signals)
	h.mu.Lock()
	alreadyEsc := h.guardianEscSig[taskID] == sigHash
	h.mu.Unlock()
	if alreadyEsc {
		return
	}
	h.spawnTaskGoroutine(taskID, "", "guardian-followup", func() {
		h.runGuardianCheck(taskID, "hook:followup", signals, false)
	})
}

func (h *workflowHub) runWatchdogSweep(ctx context.Context) {
	now := time.Now()
	nowMs := now.UnixMilli()
	tasks := h.store.allTasks()
	for _, task := range tasks {
		if ctx.Err() != nil {
			return
		}
		if task == nil || task.ArchivedAt > 0 || isTerminalWorkflowStatus(task.Status) || task.Status == wfTaskMerging {
			continue
		}
		if task.ManualPaused || (task.Status == wfTaskPaused && !isTaskGuardianResumable(task)) {
			continue
		}
		if h.activeTaskOp(task.ID) != "" {
			continue
		}

		cfg := task.RoleConfig.guardianConfig()
		idleLimit := h.effectiveIdleLimit(cfg)

		// 1. L1 活跃频道静默检测（不消耗 Token；命中后若开启 Hook 则唤醒守护者）
		hookScheduled := h.checkIdleChannelsForTask(task, cfg, now, idleLimit)

		// 2. L1 孤儿就绪队列自愈：executing 且存在就绪 queued 单元无活跃执行器（或全部单元已 done 却无在途集成）时补触发 scheduleUnits
		if task.Status == wfTaskExecuting && h.hasOrphanReadyUnit(task, nowMs) {
			tid := task.ID
			h.spawnTaskGoroutine(tid, "", "watchdog-reschedule", func() {
				h.scheduleUnits(tid)
			})
		}

		// 3. L2 定时巡检（仅在开启守护者且 intervalMinutes > 0 时触发；先走零 Token 探针）
		if !cfg.Enabled || cfg.intervalMinutesValue() <= 0 {
			continue
		}
		interval := time.Duration(cfg.intervalMinutesValue()) * time.Minute
		if h.guardianTimerOverride > 0 {
			interval = h.guardianTimerOverride
		}
		nextAt := int64(0)
		if task.Guardian != nil {
			nextAt = task.Guardian.NextCheckAt
		}
		if nextAt == 0 {
			nextAt = now.Add(interval).UnixMilli()
			if updated, err := h.store.updateMetaNoVersion(task.ID, func(t *WorkflowTask) bool {
				gs := ensureGuardianState(t)
				if gs.NextCheckAt == 0 {
					gs.NextCheckAt = nextAt
					return true
				}
				return false
			}); err == nil && updated != nil {
				h.broadcastTask(updated)
			}
			continue
		}
		if nowMs < nextAt {
			continue
		}

		newNext := now.Add(interval).UnixMilli()
		signals := h.probeTaskHealth(task, now, idleLimit)
		if len(signals) == 0 {
			// 健康：纯 Go 探针过关，0 Token，清除旧上报签名并把最新巡检时间/倒计时同步给详情页 WS
			h.mu.Lock()
			delete(h.guardianEscSig, task.ID)
			h.mu.Unlock()
			if updated, err := h.store.updateMetaNoVersion(task.ID, func(t *WorkflowTask) bool {
				gs := ensureGuardianState(t)
				gs.LastCheckAt = nowMs
				gs.NextCheckAt = newNext
				return true
			}); err == nil && updated != nil {
				h.broadcastTask(updated)
			}
			continue
		}

		// 同一次 sweep 已安排 Hook，或当前已有 pending/running/已上报/静默期内，不再重复触发定时 LLM
		sigHash := hashGuardianSignals(signals)
		h.mu.Lock()
		alreadyEsc := h.guardianEscSig[task.ID] == sigHash
		running := h.guardianRunning[task.ID]
		hasPending := h.guardianPending[task.ID] != nil
		h.mu.Unlock()
		muted := task.Guardian != nil && task.Guardian.MutedUntil > nowMs
		if hookScheduled || hasPending || running || alreadyEsc || muted {
			if updated, err := h.store.updateMetaNoVersion(task.ID, func(t *WorkflowTask) bool {
				gs := ensureGuardianState(t)
				gs.LastCheckAt = nowMs
				gs.NextCheckAt = newNext
				return true
			}); err == nil && updated != nil {
				h.broadcastTask(updated)
			}
			continue
		}

		if updated, err := h.store.updateMetaNoVersion(task.ID, func(t *WorkflowTask) bool {
			gs := ensureGuardianState(t)
			gs.LastCheckAt = nowMs
			gs.NextCheckAt = newNext
			return true
		}); err == nil && updated != nil {
			h.broadcastTask(updated)
		}
		tid := task.ID
		sigs := signals
		h.spawnTaskGoroutine(tid, "", "guardian-timer", func() {
			h.runGuardianCheck(tid, "timer", sigs, false)
		})
	}
}

func (h *workflowHub) checkIdleChannelsForTask(task *WorkflowTask, cfg GuardianConfig, now time.Time, idleLimit time.Duration) bool {
	if idleLimit <= 0 {
		return false
	}
	prefix := task.ID + ":"
	var idleSignals []guardianSignal
	h.mu.Lock()
	for k, lv := range h.channelLive {
		if !strings.HasPrefix(k, prefix) || lv == nil {
			continue
		}
		if h.pendingPermCountLocked(task.ID, lv.channel) > 0 {
			continue // 正在等人工批权限，不算静默卡死
		}
		if lv.idleSignaled {
			continue
		}
		silentFor := now.Sub(lv.lastEventAt)
		if silentFor < idleLimit {
			continue
		}
		lv.idleSignaled = true
		idleSignals = append(idleSignals, guardianSignal{
			Kind:          "idle_stall",
			Target:        lv.channel,
			Summary:       fmt.Sprintf("频道 %s（%s）已连续 %s 无任何输出或工具事件，疑似静默卡死", lv.channel, roleDisplayName(lv.role), formatCompactDuration(silentFor)),
			SigKey:        fmt.Sprintf("idle:%s:%d", lv.channel, lv.startedAt.Unix()),
			LiveStartedAt: lv.startedAt.UnixNano(),
		})
	}
	h.mu.Unlock()
	if len(idleSignals) == 0 {
		return false
	}
	if cfg.Enabled && cfg.hookWakeupEnabled() {
		for _, sig := range idleSignals {
			h.triggerGuardianHook(task.ID, "hook:idle_stall", sig.Target, sig)
		}
		return true
	}
	sig := idleSignals[0]
	h.notifyWorkflow(task, "waiting", unitIDForChannel(sig.Target), "编排任务疑似静默卡顿 · "+task.Title, sig.Summary, sig.SigKey)
	return false
}

func (h *workflowHub) hasOrphanReadyUnit(task *WorkflowTask, nowMs int64) bool {
	doneSet := map[string]bool{}
	for _, u := range task.Units {
		if u.Status == wfUnitDone {
			doneSet[u.ID] = true
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.taskOps[task.ID] != "" || h.taskCancelling[task.ID] {
		return false
	}
	if len(task.Units) > 0 && len(doneSet) == len(task.Units) {
		return h.acceptActive[task.ID] == nil && nowMs-task.UpdatedAt >= 5000
	}
	for _, u := range task.Units {
		if u.Status != wfUnitQueued || u.HumanTakeover || u.TerminalChatID != "" {
			continue
		}
		if nowMs-u.UpdatedAt < 5000 {
			continue
		}
		key := task.ID + ":" + u.ID
		if h.unitActive[key] != nil || h.unitOps[key] != "" {
			continue
		}
		ready := true
		for _, dep := range u.DependsOn {
			if !doneSet[dep] {
				ready = false
				break
			}
		}
		if ready {
			return true
		}
	}
	return false
}

// probeTaskHealth 零 Token 确定性健康探针：返回当前所有异常阻塞/停滞信号。
func (h *workflowHub) probeTaskHealth(task *WorkflowTask, now time.Time, idleLimit time.Duration) []guardianSignal {
	if task == nil || task.ArchivedAt > 0 || task.ManualPaused || isTerminalWorkflowStatus(task.Status) || task.Status == wfTaskMerging {
		return nil
	}
	var signals []guardianSignal

	// 1. 仅真正的异常暂停（PauseKind == abnormal 且非终验 hold）才触发异常信号
	if isTaskGuardianResumable(task) {
		reason := firstNonEmpty(task.WaitingReason, task.LastError, "任务异常暂停")
		signals = append(signals, guardianSignal{
			Kind:    "task_paused",
			Target:  "task",
			Summary: fmt.Sprintf("任务异常暂停（原阶段 %s）：%s", firstNonEmpty(task.PausedFromStatus, "未知"), oneLine(reason, 160)),
			SigKey:  fmt.Sprintf("paused:%s:%s", task.PausedFromStatus, oneLine(reason, 80)),
		})
	}

	// 2. 阻塞中的执行单元（排除人工接管、终端接管；区分可自动恢复 vs 预算耗尽仅能上报）
	blockedCount := 0
	waitingDepsCount := 0
	for _, u := range task.Units {
		if u.Status == wfUnitWaitingDeps {
			waitingDepsCount++
			continue
		}
		if !isUnitBlockedStatus(u.Status) || u.HumanTakeover || u.TerminalChatID != "" {
			continue
		}
		blockedCount++
		reason := firstNonEmpty(u.WaitingReason, u.LastError, u.Status)
		down := countDownstreamUnits(task, u.ID)
		downNote := ""
		if down > 0 {
			downNote = fmt.Sprintf("（阻塞 %d 个下游单元）", down)
		}
		humanOnlyNote := ""
		if !isUnitGuardianAutoRecoverable(u) {
			humanOnlyNote = "（需人工裁决，禁止自动重试）"
		}
		signals = append(signals, guardianSignal{
			Kind:    "unit_blocked",
			Target:  u.ID,
			Summary: fmt.Sprintf("单元 %s [%s/%s]%s%s：%s", u.ID, u.Status, firstNonEmpty(u.FailedPhase, "-"), downNote, humanOnlyNote, oneLine(reason, 160)),
			SigKey:  fmt.Sprintf("unit:%s:%s:g%d:%s", u.ID, u.Status, u.Generation, oneLine(reason, 60)),
		})
	}

	// 3. DAG 整体停滞（executing 但无任何活跃单元、只剩等待依赖）
	if task.Status == wfTaskExecuting && blockedCount == 0 && waitingDepsCount > 0 {
		hasActive := false
		h.mu.Lock()
		for _, u := range task.Units {
			if h.unitActive[task.ID+":"+u.ID] != nil || isWorkflowUnitActive(u.Status) {
				hasActive = true
				break
			}
		}
		h.mu.Unlock()
		if !hasActive {
			signals = append(signals, guardianSignal{
				Kind:    "dag_stalled",
				Target:  "task",
				Summary: fmt.Sprintf("任务处于 executing 但无活跃执行单元，%d 个单元处于 waiting_dependencies", waitingDepsCount),
				SigKey:  fmt.Sprintf("dag_stalled:%d", waitingDepsCount),
			})
		}
	}

	// 4. 活跃频道长时间静默或工具重复循环（按频道名排序确保输出与签名确定）
	prefix := task.ID + ":"
	h.mu.Lock()
	var liveSnap []*wfChannelLive
	for k, lv := range h.channelLive {
		if strings.HasPrefix(k, prefix) && lv != nil {
			cp := *lv
			cp.recentTools = append([]wfToolRecord(nil), lv.recentTools...)
			liveSnap = append(liveSnap, &cp)
		}
	}
	slices.SortFunc(liveSnap, func(a, b *wfChannelLive) int { return cmp.Compare(a.channel, b.channel) })
	for _, lv := range liveSnap {
		if h.pendingPermCountLocked(task.ID, lv.channel) > 0 {
			continue
		}
		if idleLimit > 0 && now.Sub(lv.lastEventAt) >= idleLimit {
			signals = append(signals, guardianSignal{
				Kind:          "idle_stall",
				Target:        lv.channel,
				Summary:       fmt.Sprintf("频道 %s（%s）连续 %s 无任何新事件，疑似静默卡顿", lv.channel, roleDisplayName(lv.role), formatCompactDuration(now.Sub(lv.lastEventAt))),
				SigKey:        fmt.Sprintf("idle:%s:%d", lv.channel, lv.startedAt.Unix()),
				LiveStartedAt: lv.startedAt.UnixNano(),
			})
		}
		if hasConsecutiveToolLoopRecords(lv.recentTools, wfToolLoopThreshold) {
			rec := lv.recentTools[len(lv.recentTools)-1]
			signals = append(signals, guardianSignal{
				Kind:          "tool_loop",
				Target:        lv.channel,
				Summary:       fmt.Sprintf("频道 %s 连续 %d 次重复调用工具（%s）", lv.channel, wfToolLoopThreshold, rec.label),
				SigKey:        "tool_loop:" + lv.channel + ":" + rec.hash,
				LiveStartedAt: lv.startedAt.UnixNano(),
			})
		}
	}
	h.mu.Unlock()

	// 5. 待处理权限审批长时间积压（仅用于诊断与通知提醒，绝不自动放行）
	permWaitLimit := idleLimit
	if permWaitLimit <= 0 {
		permWaitLimit = wfDefaultGuardianIdleMin * time.Minute
	}
	for _, p := range task.Permissions {
		if p == nil || p.CreatedAt <= 0 {
			continue
		}
		age := now.Sub(time.UnixMilli(p.CreatedAt))
		if age >= permWaitLimit {
			ch := firstNonEmpty(p.UnitID, p.Role)
			signals = append(signals, guardianSignal{
				Kind:    "perm_waiting",
				Target:  ch,
				Summary: fmt.Sprintf("权限审批 [%s] (%s) 已等待 %s 未处理（需人工授权，守护者不会自动放行）", p.Tool, ch, formatCompactDuration(age)),
				SigKey:  "perm:" + p.ID,
			})
		}
	}
	return signals
}

// ============================================================================
// L2: 事件 Hook 唤醒（带单调 seq 去抖合并）+ 手动立即巡检 + 运行中配置更新
// ============================================================================

func (h *workflowHub) triggerGuardianHook(taskID, trigger, target string, sig guardianSignal) {
	task, ok := h.store.get(taskID)
	if !ok || task == nil || task.ArchivedAt > 0 || task.ManualPaused || task.FinalVerdict == "hold" || isTerminalWorkflowStatus(task.Status) || task.Status == wfTaskMerging {
		return
	}
	cfg := task.RoleConfig.guardianConfig()
	if !cfg.Enabled || !cfg.hookWakeupEnabled() {
		return
	}
	if target != "" && target != "pm" && target != "architect" && target != "task" {
		if u := task.findUnit(target); u != nil && (u.HumanTakeover || u.TerminalChatID != "") {
			return
		}
	}
	h.ensureWatchdog()

	debounce := h.guardianDebounce()
	h.mu.Lock()
	if h.shuttingDown || h.taskCancelling[taskID] {
		h.mu.Unlock()
		return
	}
	p := h.guardianPending[taskID]
	if p == nil {
		p = &wfGuardianPending{trigger: trigger}
		h.guardianPending[taskID] = p
	} else if p.trigger == "" {
		p.trigger = trigger
	}
	dup := false
	for _, existing := range p.signals {
		if existing.SigKey != "" && existing.SigKey == sig.SigKey {
			dup = true
			break
		}
	}
	if !dup {
		p.signals = append(p.signals, sig)
	}
	if p.timer != nil {
		p.timer.Stop()
	}
	h.guardianTimerSeq++
	seq := h.guardianTimerSeq
	p.seq = seq
	tid := taskID
	p.timer = time.AfterFunc(debounce, func() {
		h.flushGuardianPending(tid, seq)
	})
	h.mu.Unlock()
}

func (h *workflowHub) flushGuardianPending(taskID string, seq uint64) {
	h.mu.Lock()
	if h.shuttingDown || h.taskCancelling[taskID] {
		delete(h.guardianPending, taskID)
		h.mu.Unlock()
		return
	}
	p := h.guardianPending[taskID]
	if p == nil || p.seq != seq {
		h.mu.Unlock()
		return
	}
	if h.guardianRunning[taskID] {
		h.guardianTimerSeq++
		nextSeq := h.guardianTimerSeq
		p.seq = nextSeq
		tid := taskID
		p.timer = time.AfterFunc(h.guardianDebounce(), func() {
			h.flushGuardianPending(tid, nextSeq)
		})
		h.mu.Unlock()
		return
	}
	delete(h.guardianPending, taskID)
	trigger := p.trigger
	sigs := append([]guardianSignal(nil), p.signals...)
	h.mu.Unlock()

	if len(sigs) == 0 {
		return
	}
	h.spawnTaskGoroutine(taskID, "", "guardian-hook", func() {
		h.runGuardianCheck(taskID, trigger, sigs, false)
	})
}

// updateGuardianConfig 运行期间动态调整任务守护者开关/策略/定时/模型（带乐观锁 CAS 校验，且策略收紧立即失效在途旧决策）
func (h *workflowHub) updateGuardianConfig(taskID string, expectedVersion int64, cfg GuardianConfig) (*WorkflowTask, error) {
	if err := h.beginTaskOp(taskID, "guardian_config"); err != nil {
		return nil, err
	}
	defer h.endTaskOp(taskID)

	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	now := time.Now()
	var needCancelInFlight bool
	updated, err := h.store.update(taskID, expectedVersion, func(t *WorkflowTask) error {
		if t.ArchivedAt > 0 {
			return errTaskArchived
		}
		if isTerminalWorkflowStatus(t.Status) || t.Status == wfTaskMerging {
			return fmt.Errorf("当前任务状态 %s 无法修改守护者配置", t.Status)
		}
		prev := t.RoleConfig.guardianConfig()
		cp := cfg.clone()
		if !cp.Enabled || cp.Mode != prev.Mode || cp.MaxInterventions < prev.MaxInterventions {
			needCancelInFlight = true
		}
		t.RoleConfig.Guardian = &cp
		gs := ensureGuardianState(t)
		if cp.Enabled {
			gs.MutedUntil = 0
			if cp.intervalMinutesValue() > 0 {
				interval := time.Duration(cp.intervalMinutesValue()) * time.Minute
				if h.guardianTimerOverride > 0 {
					interval = h.guardianTimerOverride
				}
				gs.NextCheckAt = now.Add(interval).UnixMilli()
			} else {
				gs.NextCheckAt = 0
			}
		} else {
			gs.Active = false
			gs.Activity = ""
			gs.NextCheckAt = 0
			gs.MutedUntil = 0
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	h.mu.Lock()
	h.guardianCfgGen[taskID]++
	delete(h.guardianEscSig, taskID)
	h.mu.Unlock()

	// 仅取消守护者待触发与在途诊断/退避，绝不删除业务频道的 L1 channelLive 心跳
	if needCancelInFlight {
		h.cancelGuardianOnly(taskID)
	}
	if cfg.Enabled {
		h.ensureWatchdog()
		// 仅 Hook 模式下若修改配置使在途巡检作废（或对已阻塞任务新启用守护者），主动补排一次可取消复查，避免已消费 Hook 事件永久静默
		if updated != nil && updated.ArchivedAt == 0 && !updated.ManualPaused && updated.FinalVerdict != "hold" && !isTerminalWorkflowStatus(updated.Status) && updated.Status != wfTaskMerging {
			if len(h.probeTaskHealth(updated, time.Now(), h.effectiveIdleLimit(cfg))) > 0 {
				h.scheduleGuardianFollowup(taskID, h.guardianDebounce())
			}
		}
	}
	h.broadcastTask(updated)
	return updated, nil
}

// triggerGuardianManualCheck 人工点击「立即巡检」触发一次实时诊断（原子占坑防并发与 Active 永久卡死；守护者关闭时强制只读诊断）
func (h *workflowHub) triggerGuardianManualCheck(taskID string) (*WorkflowTask, error) {
	snap, ok := h.store.get(taskID)
	if !ok {
		return nil, os.ErrNotExist
	}
	if snap.ArchivedAt > 0 {
		return nil, errTaskArchived
	}
	if isTerminalWorkflowStatus(snap.Status) || snap.Status == wfTaskMerging {
		return nil, fmt.Errorf("当前任务状态 %s 不需要巡检", snap.Status)
	}
	if h.activeTaskOp(taskID) != "" {
		return nil, errors.New("任务正在执行其他控制操作，请稍后再试")
	}

	rootCtx := h.taskContext(taskID)
	gctx, gcancel := context.WithCancel(rootCtx)
	h.mu.Lock()
	if h.shuttingDown || h.taskCancelling[taskID] {
		h.mu.Unlock()
		gcancel()
		return nil, errors.New("任务正在取消或删除，无法发起巡检")
	}
	if h.guardianRunning[taskID] {
		h.mu.Unlock()
		gcancel()
		return nil, errors.New("守护者正在巡检中，请等待本轮完成")
	}
	h.guardianRunning[taskID] = true
	h.guardianCancel[taskID] = gcancel
	cfgGen := h.guardianCfgGen[taskID]
	delete(h.guardianEscSig, taskID)
	h.mu.Unlock()

	releaseClaim := func() {
		gcancel()
		h.mu.Lock()
		delete(h.guardianRunning, taskID)
		delete(h.guardianCancel, taskID)
		h.mu.Unlock()
	}

	h.ensureWatchdog()
	cfg := snap.RoleConfig.guardianConfig()
	sigs := h.probeTaskHealth(snap, time.Now(), h.effectiveIdleLimit(cfg))
	if len(sigs) == 0 {
		sigs = []guardianSignal{{
			Kind:    "manual_inspect",
			Target:  "task",
			Summary: "用户手动触发全面健康巡检（零 Token 探针暂未发现硬阻塞，请确认各阶段是否正常推进）",
			SigKey:  fmt.Sprintf("manual:%d", time.Now().UnixMilli()),
		}}
	}
	updated, err := h.store.updateMetaNoVersion(taskID, func(t *WorkflowTask) bool {
		gs := ensureGuardianState(t)
		gs.Active = true
		gs.Activity = "正在执行手动健康巡检…"
		gs.LastTrigger = "manual"
		gs.LastError = ""
		return true
	})
	if err != nil {
		releaseClaim()
		return nil, err
	}
	h.broadcastTask(updated)

	if !h.spawnTaskGoroutine(taskID, "", "guardian-manual", func() {
		h.runGuardianCheckClaimed(gctx, gcancel, taskID, "manual", sigs, true, cfgGen)
	}) {
		releaseClaim()
		if cleared, cerr := h.store.updateMetaNoVersion(taskID, func(t *WorkflowTask) bool {
			gs := ensureGuardianState(t)
			gs.Active = false
			gs.Activity = ""
			return true
		}); cerr == nil && cleared != nil {
			h.broadcastTask(cleared)
		}
		return nil, errors.New("任务正在取消或删除，无法发起巡检")
	}
	return updated, nil
}

// ============================================================================
// L2: 核心只读诊断与安全动作执行器
// ============================================================================

func (h *workflowHub) runGuardianCheck(taskID, trigger string, signals []guardianSignal, manual bool) {
	rootCtx := h.taskContext(taskID)
	gctx, gcancel := context.WithCancel(rootCtx)

	h.mu.Lock()
	if h.shuttingDown || h.taskCancelling[taskID] || h.guardianRunning[taskID] {
		h.mu.Unlock()
		gcancel()
		return
	}
	h.guardianRunning[taskID] = true
	h.guardianCancel[taskID] = gcancel
	cfgGen := h.guardianCfgGen[taskID]
	// 合并尚未触发的同类 pending Hook 信号，避免本轮结束后立即重复跑一遍
	if p := h.guardianPending[taskID]; p != nil {
		if p.timer != nil {
			p.timer.Stop()
		}
		for _, ps := range p.signals {
			dup := false
			for _, ex := range signals {
				if ex.SigKey != "" && ex.SigKey == ps.SigKey {
					dup = true
					break
				}
			}
			if !dup {
				signals = append(signals, ps)
			}
		}
		delete(h.guardianPending, taskID)
	}
	h.mu.Unlock()

	h.runGuardianCheckClaimed(gctx, gcancel, taskID, trigger, signals, manual, cfgGen)
}

func (h *workflowHub) runGuardianCheckClaimed(gctx context.Context, gcancel context.CancelFunc, taskID, trigger string, signals []guardianSignal, manual bool, cfgGen uint64) {
	defer func() {
		gcancel()
		h.mu.Lock()
		delete(h.guardianRunning, taskID)
		delete(h.guardianCancel, taskID)
		h.mu.Unlock()
		if updated, err := h.store.updateMetaNoVersion(taskID, func(t *WorkflowTask) bool {
			if t.Guardian != nil && (t.Guardian.Active || t.Guardian.Activity != "") {
				t.Guardian.Active = false
				t.Guardian.Activity = ""
				return true
			}
			return false
		}); err == nil && updated != nil {
			h.broadcastTask(updated)
		}
	}()

	task, ok := h.store.get(taskID)
	if !ok || task == nil || task.ArchivedAt > 0 || isTerminalWorkflowStatus(task.Status) || task.Status == wfTaskMerging {
		return
	}
	cfg := task.RoleConfig.guardianConfig()
	if !manual && (!cfg.Enabled || task.ManualPaused || task.FinalVerdict == "hold") {
		return
	}

	nowMs := time.Now().UnixMilli()
	sigSummary := summarizeGuardianSignals(signals)
	sigHash := hashGuardianSignals(signals)

	if !manual {
		h.mu.Lock()
		alreadyEsc := h.guardianEscSig[taskID] == sigHash
		h.mu.Unlock()
		if alreadyEsc {
			return
		}
	}

	if updated, err := h.store.updateMetaNoVersion(taskID, func(t *WorkflowTask) bool {
		gs := ensureGuardianState(t)
		gs.Active = true
		gs.Activity = "正在诊断流程健康与阻塞根因…"
		gs.LastCheckAt = nowMs
		gs.LastWakeAt = nowMs
		gs.LastTrigger = trigger
		gs.LastError = ""
		return true
	}); err == nil && updated != nil {
		h.broadcastTask(updated)
	}

	// 仅在调用无头 LLM 期间持有独立守护槽位，结束后立即释放，绝不被延迟退避占满
	out, runErr := h.invokeGuardianHeadless(gctx, taskID, trigger, signals, manual, cfg)
	if gctx.Err() != nil {
		return
	}
	if runErr != nil {
		_, transient := workflowTransientRetryable(cfg.Role.Agent, runErr.Error())
		h.recordGuardianFailure(task, trigger, sigSummary, sigHash, "守护者诊断调用失败: "+runErr.Error(), transient)
		return
	}
	var doc GuardianDecisionDoc
	if err := json.Unmarshal(out.StructuredOutput, &doc); err != nil {
		h.recordGuardianFailure(task, trigger, sigSummary, sigHash, "解析守护者决策 JSON 失败: "+err.Error(), false)
		return
	}
	if err := validateGuardianDecisionDoc(&doc); err != nil {
		h.recordGuardianFailure(task, trigger, sigSummary, sigHash, "守护者决策校验失败: "+err.Error(), false)
		return
	}

	h.applyGuardianDecision(gctx, taskID, trigger, signals, sigSummary, sigHash, manual, cfgGen, doc)
}

func (h *workflowHub) invokeGuardianHeadless(gctx context.Context, taskID, trigger string, signals []guardianSignal, manual bool, cfg GuardianConfig) (HeadlessReviewOutput, error) {
	if err := h.guardianSlots.acquire(gctx, wfGuardianSlotCap); err != nil {
		return HeadlessReviewOutput{}, err
	}
	defer h.guardianSlots.release()

	task, ok := h.store.get(taskID)
	if !ok || gctx.Err() != nil {
		return HeadlessReviewOutput{}, context.Canceled
	}
	prompt := h.buildGuardianPrompt(task, trigger, signals, manual)

	workDir := task.ProjectPath
	if workDir == "" || !isDir(workDir) {
		if tmpDir, err := os.MkdirTemp("", "rcweb-guardian-*"); err == nil {
			defer os.RemoveAll(tmpDir)
			workDir = tmpDir
		}
	}

	var out HeadlessReviewOutput
	var runErr error
	for try := 1; try <= 2; try++ {
		var used RoleEndpoint
		out, used, runErr = h.runRoleHeadless(gctx, task, pickRole(wfRoleGuardian, ""), HeadlessReviewOpts{
			WorkDir:       workDir,
			Endpoint:      cfg.Role,
			Prompt:        prompt,
			Schema:        wfGuardianSchemaJSON,
			Timeout:       h.guardianTimeout(),
			AgyExtraAllow: h.effectiveAgyExtraAllow(taskID, task),
		}, nil)
		if runErr == nil || gctx.Err() != nil {
			break
		}
		if _, okRetry := workflowTransientRetryable(used.Agent, runErr.Error()); !okRetry || try >= 2 {
			break
		}
		if serr := workflowSleepCtx(gctx, h.retryBackoff(try)); serr != nil {
			runErr = serr
			break
		}
	}
	return out, runErr
}

func (h *workflowHub) recordGuardianFailure(task *WorkflowTask, trigger, sigSummary, sigHash, errMsg string, transient bool) {
	nowMs := time.Now().UnixMilli()
	ev := WorkflowGuardianEvent{
		ID:        "g-" + randHexStr(8),
		At:        nowMs,
		Trigger:   trigger,
		Signal:    sigSummary,
		Decision:  "error",
		Diagnosis: errMsg,
	}
	// 非瞬时失败才写入已上报签名；上游满载/断流等瞬时失败不锁死后续巡检，并安排一次稍后复查
	if !transient {
		h.mu.Lock()
		h.guardianEscSig[task.ID] = sigHash
		h.mu.Unlock()
	}
	if updated, err := h.store.updateMetaNoVersion(task.ID, func(t *WorkflowTask) bool {
		gs := ensureGuardianState(t)
		gs.Active = false
		gs.Activity = ""
		gs.ChecksCount++
		gs.LastError = errMsg
		gs.LastDecision = "error"
		gs.LastSummary = errMsg
		gs.Logs = appendGuardianLog(gs.Logs, ev)
		return true
	}); err == nil && updated != nil {
		h.broadcastTask(updated)
		h.notifyWorkflow(updated, "error", "", "守护者诊断异常 · "+updated.Title, sigSummary+"；"+errMsg, "g-err:"+sigHash)
		if transient && updated.RoleConfig.guardianConfig().Enabled {
			h.scheduleGuardianFollowup(updated.ID, max(h.retryBackoff(2), 15*time.Second))
		}
	}
}

func (h *workflowHub) guardianConfigMatches(taskID string, cfgGen uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.guardianCfgGen[taskID] == cfgGen
}

func (h *workflowHub) applyGuardianDecision(ctx context.Context, taskID, trigger string, signals []guardianSignal, sigSummary, sigHash string, manual bool, cfgGen uint64, doc GuardianDecisionDoc) {
	if ctx.Err() != nil {
		return
	}
	task, ok := h.store.get(taskID)
	if !ok || task == nil || task.ArchivedAt > 0 || isTerminalWorkflowStatus(task.Status) || task.Status == wfTaskMerging {
		return
	}
	cfg := task.RoleConfig.guardianConfig()
	if !manual && (!cfg.Enabled || task.ManualPaused || task.FinalVerdict == "hold") {
		return
	}
	if !manual && !h.guardianConfigMatches(taskID, cfgGen) {
		// 配置在推理期间被热更新：作废旧决策，但只要新策略仍启用就补排一次复查，避免仅 Hook 模式丢事件
		if cur, ok := h.store.get(taskID); ok && cur != nil && cur.ArchivedAt == 0 && !cur.ManualPaused && cur.FinalVerdict != "hold" && !isTerminalWorkflowStatus(cur.Status) && cur.Status != wfTaskMerging {
			if cur.RoleConfig.guardianConfig().Enabled {
				h.scheduleGuardianFollowup(taskID, h.guardianDebounce())
			}
		}
		return
	}

	now := time.Now()
	nowMs := now.UnixMilli()
	// 统一在冷却与动作校验前解析出实际目标，杜绝空目标与显式目标使用不同冷却键
	resolvedTarget := resolveGuardianTarget(doc.Decision, doc.Target, signals, task)
	diagnosis := strings.TrimSpace(doc.Diagnosis)
	rec := strings.TrimSpace(doc.RecommendedAction)

	ev := WorkflowGuardianEvent{
		ID:              "g-" + randHexStr(8),
		At:              nowMs,
		Trigger:         trigger,
		Signal:          sigSummary,
		Decision:        doc.Decision,
		Target:          resolvedTarget,
		Diagnosis:       diagnosis,
		RecommendedStep: rec,
	}

	// 1. noop_wait：判定正常等待（不扣减自动介入预算；若有阻塞信号且启用了守护者，排一次性复查以防仅 Hook 模式永久静默）
	if doc.Decision == "noop_wait" {
		waitSec := doc.DelaySeconds
		if waitSec < 60 {
			waitSec = 300
		}
		if waitSec > 1800 {
			waitSec = 1800
		}
		ev.ActionNote = fmt.Sprintf("判定流程可继续等待，已延后 %d 秒再复查", waitSec)
		if updated, err := h.store.updateMetaNoVersion(taskID, func(t *WorkflowTask) bool {
			gs := ensureGuardianState(t)
			gs.Active = false
			gs.Activity = ""
			gs.ChecksCount++
			gs.LastDecision = "noop_wait"
			gs.LastTarget = resolvedTarget
			gs.LastSummary = diagnosis
			gs.LastRecommended = rec
			gs.LastError = ""
			gs.MutedUntil = now.Add(time.Duration(waitSec) * time.Second).UnixMilli()
			gs.Logs = appendGuardianLog(gs.Logs, ev)
			return true
		}); err == nil && updated != nil {
			h.broadcastTask(updated)
			if cfg.Enabled && hasActionableBlockedSignal(signals) {
				followupWait := time.Duration(waitSec) * time.Second
				if h.guardianTimerOverride > 0 && followupWait > h.guardianTimerOverride {
					followupWait = h.guardianTimerOverride
				}
				h.scheduleGuardianFollowup(taskID, followupWait)
			}
		}
		return
	}

	// 2. 自动动作前置闸门：
	//    - 未启用守护者时的手动巡检：强制按仅诊断处理（绝不替未开启守护者的任务执行写操作）
	//    - 仅诊断模式 / 预算耗尽 → 统一改写 Decision 为 escalate_human 并上报人工（前后端语义一致）
	//    - 冷却期内 → 跳过并在冷却到期后安排一次性复查，确保仅 Hook 模式绝不静默丢单
	isAutoAction := doc.Decision == "retry_unit" || doc.Decision == "resume_task" || doc.Decision == "nudge_channel"
	used := 0
	if task.Guardian != nil {
		used = task.Guardian.InterventionsUsed
	}
	cooldownKey := taskID + ":" + firstNonEmpty(resolvedTarget, "task")
	inCooldown := false
	var cooldownLeft time.Duration
	if isAutoAction && !manual && cfg.Enabled && cfg.Mode == wfGuardianModeAutoRecover {
		h.mu.Lock()
		if prev, ok := h.guardianCooldown[cooldownKey]; ok {
			if rem := h.effectiveCooldown(cfg) - now.Sub(prev); rem > 0 {
				inCooldown = true
				cooldownLeft = rem
			}
		}
		h.mu.Unlock()
	}

	escalateReason := ""
	if doc.Decision == "escalate_human" {
		escalateReason = "守护者判断需人工决策"
	} else if isAutoAction && (!cfg.Enabled || cfg.Mode == wfGuardianModeDiagnose) {
		ev.Decision = "escalate_human"
		modeLabel := "仅诊断模式"
		if !cfg.Enabled {
			modeLabel = "守护者未启用（只读手动巡检）"
		}
		ev.ActionNote = fmt.Sprintf("%s，未自动执行 %s；建议操作：%s", modeLabel, doc.Decision, firstNonEmpty(rec, "请人工检查后处理"))
		escalateReason = modeLabel + "上报"
	} else if isAutoAction && used >= cfg.MaxInterventions {
		ev.Decision = "escalate_human"
		ev.ActionNote = fmt.Sprintf("自动介入次数已达上限（%d/%d），已停止自动重试并转人工", used, cfg.MaxInterventions)
		escalateReason = "自动介入预算已用尽"
	} else if isAutoAction && inCooldown {
		ev.Decision = "skipped"
		ev.ActionNote = fmt.Sprintf("目标 %s 处于冷却期内（剩余 %s），冷却结束后将自动复查", firstNonEmpty(resolvedTarget, "task"), formatCompactDuration(cooldownLeft))
		if updated, err := h.store.updateMetaNoVersion(taskID, func(t *WorkflowTask) bool {
			gs := ensureGuardianState(t)
			gs.Active = false
			gs.Activity = ""
			gs.ChecksCount++
			gs.LastDecision = "skipped"
			gs.LastTarget = resolvedTarget
			gs.LastSummary = diagnosis
			gs.LastRecommended = rec
			gs.Logs = appendGuardianLog(gs.Logs, ev)
			return true
		}); err == nil && updated != nil {
			h.broadcastTask(updated)
			// 安排冷却到期后的复查，避免仅 Hook 模式静默滞留
			h.scheduleGuardianFollowup(taskID, cooldownLeft+100*time.Millisecond)
		}
		return
	}

	// 3. 执行专用受约束安全动作（严禁调用通用人工重试/恢复入口；预算扣减已在各动作事务内原子提交）
	if escalateReason == "" && isAutoAction {
		docWithTarget := doc
		docWithTarget.Target = resolvedTarget
		applied, note, execErr := h.executeGuardianSafeAction(ctx, taskID, signals, cfgGen, docWithTarget)
		// 若动作尚未提交且上下文已取消或配置代次已变更，直接作废旧动作，严禁落盘 escalate_human 污染 guardianEscSig 吞掉后续复查；
		// 若动作已提交（applied == true），即使并发收紧配置取消了 ctx 也必须完整落盘冷却与审计日志
		if !applied && (ctx.Err() != nil || !h.guardianConfigMatches(taskID, cfgGen)) {
			if !h.guardianConfigMatches(taskID, cfgGen) {
				if cur, ok := h.store.get(taskID); ok && cur != nil && cur.ArchivedAt == 0 && !cur.ManualPaused && cur.FinalVerdict != "hold" && !isTerminalWorkflowStatus(cur.Status) && cur.Status != wfTaskMerging {
					if cur.RoleConfig.guardianConfig().Enabled {
						h.scheduleGuardianFollowup(taskID, h.guardianDebounce())
					}
				}
			}
			return
		}
		if execErr != nil {
			ev.Decision = "escalate_human"
			ev.ActionNote = "自动恢复未成功，已转人工: " + execErr.Error()
			escalateReason = ev.ActionNote
		} else if applied {
			ev.Applied = true
			ev.ActionNote = note
			h.mu.Lock()
			h.guardianCooldown[cooldownKey] = time.Now()
			delete(h.guardianEscSig, taskID)
			h.mu.Unlock()
		} else {
			ev.Decision = "escalate_human"
			ev.ActionNote = note
			escalateReason = note
		}
	}

	// 写入只读诊断报告产物（真实介入或人工升级时落盘）
	if ev.Applied || escalateReason != "" {
		reportMD := formatGuardianReportMarkdown(ev)
		if art, aerr := h.store.writeArtifact(taskID, "guardian_report", fmt.Sprintf("guardian-%s.md", ev.ID), unitIDForChannel(resolvedTarget), 0, "text/markdown; charset=utf-8", []byte(reportMD)); aerr == nil && art != nil {
			ev.ArtifactID = art.ID
			_, _ = h.store.updateMetaNoVersion(taskID, func(t *WorkflowTask) bool {
				t.Artifacts = append(t.Artifacts, art)
				return true
			})
		}
	}

	if escalateReason != "" {
		h.mu.Lock()
		h.guardianEscSig[taskID] = sigHash
		h.mu.Unlock()
	}

	updated, err := h.store.updateMetaNoVersion(taskID, func(t *WorkflowTask) bool {
		gs := ensureGuardianState(t)
		gs.Active = false
		gs.Activity = ""
		gs.ChecksCount++
		gs.LastDecision = ev.Decision
		gs.LastTarget = ev.Target
		gs.LastSummary = ev.Diagnosis
		gs.LastRecommended = ev.RecommendedStep
		gs.LastError = ""
		gs.Logs = appendGuardianLog(gs.Logs, ev)
		return true
	})
	if err == nil && updated != nil {
		h.broadcastTask(updated)
		ch := guardianNoticeChannel(updated, resolvedTarget)
		if ev.Applied {
			h.appendMsg(taskID, ch, WorkflowMsg{
				ID:     "gmsg-" + randHexStr(8),
				Role:   "system",
				Author: roleDisplayName(wfRoleGuardian),
				Text:   fmt.Sprintf("[守护者已自动处置] %s — %s", ev.Diagnosis, ev.ActionNote),
				At:     time.Now().UnixMilli(),
			})
			// 若仍有其他阻塞单元尚未处置（含需人工裁决的止损单元），安排短延时跟进巡检，避免仅 Hook 模式遗漏人工通知
			if updated.RoleConfig.guardianConfig().Enabled && countRemainingBlockedUnits(updated, resolvedTarget) > 0 {
				h.scheduleGuardianFollowup(taskID, h.guardianDebounce())
			}
		} else if escalateReason != "" {
			body := ev.Diagnosis
			if ev.RecommendedStep != "" {
				body += "\n建议操作：" + ev.RecommendedStep
			}
			if ev.ActionNote != "" {
				body += "\n" + ev.ActionNote
			}
			h.appendMsg(taskID, ch, WorkflowMsg{
				ID:      "gmsg-" + randHexStr(8),
				Role:    "system",
				Author:  roleDisplayName(wfRoleGuardian),
				Text:    "[守护者告警] " + body,
				IsError: true,
				At:      time.Now().UnixMilli(),
			})
			h.notifyWorkflow(updated, "waiting", unitIDForChannel(resolvedTarget), "守护者需要你处理 · "+updated.Title, body, "g-esc:"+sigHash)
		}
	}
}

// executeGuardianSafeAction 仅调用守护者专用受约束事务路径，绝不触碰权限审批、force_approve、mergeMain、手动暂停、人工接管或 ExtraFixBudget。
func (h *workflowHub) executeGuardianSafeAction(ctx context.Context, taskID string, signals []guardianSignal, cfgGen uint64, doc GuardianDecisionDoc) (applied bool, note string, err error) {
	if ctx.Err() != nil {
		return false, "", ctx.Err()
	}
	task, ok := h.store.get(taskID)
	if !ok {
		return false, "", os.ErrNotExist
	}
	cfg := task.RoleConfig.guardianConfig()
	if !cfg.Enabled || cfg.Mode != wfGuardianModeAutoRecover || !h.guardianConfigMatches(taskID, cfgGen) {
		return false, "守护者已关闭或切换为仅诊断模式，已取消自动动作", nil
	}
	if task.ArchivedAt > 0 || task.ManualPaused || task.FinalVerdict == "hold" || isTerminalWorkflowStatus(task.Status) || task.Status == wfTaskMerging {
		return false, "任务当前不处于可自动恢复状态，已转人工处理", nil
	}
	target := strings.TrimSpace(doc.Target)
	msg := strings.TrimSpace(doc.Message)

	switch doc.Decision {
	case "resume_task":
		if !isTaskGuardianResumable(task) {
			return false, fmt.Sprintf("当前任务暂停状态（%s/%s）属于人工门禁或非异常暂停，禁止自动恢复", task.Status, firstNonEmpty(task.PauseKind, "legacy")), nil
		}
		return h.guardianResumeTask(ctx, taskID, cfgGen)

	case "retry_unit":
		u := task.findUnit(target)
		if u == nil {
			return false, "", fmt.Errorf("未找到目标单元 %q", target)
		}
		if !isUnitGuardianAutoRecoverable(u) {
			return false, fmt.Sprintf("单元 %s（%s/%s）属于人工止损或接管状态，禁止自动重试或续发修复预算", u.ID, u.Status, firstNonEmpty(u.FailedPhase, "-")), nil
		}
		expectedGen := u.Generation
		delay := doc.DelaySeconds
		if delay < 0 {
			delay = 0
		}
		if delay > 600 {
			delay = 600
		}
		if delay > 0 {
			_, _ = h.store.updateMetaNoVersion(taskID, func(t *WorkflowTask) bool {
				gs := ensureGuardianState(t)
				gs.Activity = fmt.Sprintf("等待 %d 秒后自动重试单元 %s…", delay, u.ID)
				return true
			})
			if serr := workflowSleepCtx(ctx, time.Duration(delay)*time.Second); serr != nil {
				return false, "", serr
			}
			// 延迟结束后必须重新核对配置代次、启用/模式、预算与冷却
			if !h.guardianConfigMatches(taskID, cfgGen) {
				return false, "等待期间守护者配置已变更，已取消延迟重试", nil
			}
		}
		return h.guardianRetryUnit(ctx, taskID, u.ID, expectedGen, cfgGen, msg, delay)

	case "nudge_channel":
		if msg == "" {
			msg = "流程守护者检测到当前阶段长时间无新进展或存在重复操作，请立即收敛当前工作并给出明确结论或完成令牌。"
		}
		switch target {
		case "architect", "pm":
			sig, okSig := findStallSignalFor(signals, target)
			if !okSig {
				return false, fmt.Sprintf("频道 %s 未命中活跃静默或死循环信号，拒绝打断正常执行", target), nil
			}
			if !h.isChannelStillStalled(taskID, target, sig, h.effectiveIdleLimit(cfg)) {
				return false, fmt.Sprintf("频道 %s 已恢复正常输出，取消过期纠偏指令", target), nil
			}
			return h.guardianNudgeRoleChannel(ctx, taskID, target, cfgGen, sig, msg)

		default:
			u := task.findUnit(target)
			if u == nil {
				return false, "", fmt.Errorf("未找到纠偏目标 %q", target)
			}
			if u.HumanTakeover || u.TerminalChatID != "" {
				return false, fmt.Sprintf("单元 %s 正处于人工接管中，守护者禁止干预", u.ID), nil
			}
			// 情况 A：阻塞态单元 → 走专用安全重试（保留 reviewing 阶段不清除 FailedPhase，不增加 ExtraFixBudget）
			if isUnitBlockedStatus(u.Status) {
				if !isUnitGuardianAutoRecoverable(u) {
					return false, fmt.Sprintf("单元 %s 已触发人工止损门禁，禁止通过纠偏自动续发预算", u.ID), nil
				}
				return h.guardianRetryUnit(ctx, taskID, u.ID, u.Generation, cfgGen, msg, 0)
			}
			// 情况 B：活跃编码单元 → 必须当场复验仍处于静默/循环且同一活跃 turn，才在锁内安全重启
			if u.Status == wfUnitCoding {
				sig, okSig := findStallSignalFor(signals, u.ID)
				if !okSig {
					return false, fmt.Sprintf("单元 %s 未命中静默/循环信号，拒绝打断正常编码", u.ID), nil
				}
				if !h.isChannelStillStalled(taskID, u.ID, sig, h.effectiveIdleLimit(cfg)) {
					return false, fmt.Sprintf("单元 %s 诊断期间已恢复活跃输出，取消过期纠偏", u.ID), nil
				}
				if err := h.nudgeStalledCodingUnit(ctx, taskID, u.ID, u.Generation, cfgGen, sig, msg); err != nil {
					return false, "", err
				}
				return true, fmt.Sprintf("已中止卡顿中的单元 %s 并携带纠偏指导重新排队续跑", u.ID), nil
			}
			return false, fmt.Sprintf("单元 %s 当前状态 %s 不满足安全纠偏条件，已跳过", u.ID, u.Status), nil
		}
	default:
		return false, "", fmt.Errorf("不支持的守护者自动动作: %s", doc.Decision)
	}
}

// isChannelStillStalled 在 h.mu 保护下即时复验原停滞/循环信号是否仍然成立（杜绝用过期快照误杀已恢复的 turn）。
func (h *workflowHub) isChannelStillStalled(taskID, channel string, sig guardianSignal, idleLimit time.Duration) bool {
	key := taskID + ":" + channel
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pendingPermCountLocked(taskID, channel) > 0 {
		return false
	}
	lv := h.channelLive[key]
	if lv == nil {
		return false
	}
	if sig.LiveStartedAt > 0 && lv.startedAt.UnixNano() != sig.LiveStartedAt {
		return false
	}
	switch sig.Kind {
	case "idle_stall":
		return idleLimit > 0 && now.Sub(lv.lastEventAt) >= idleLimit
	case "tool_loop":
		return hasConsecutiveToolLoopRecords(lv.recentTools, wfToolLoopThreshold)
	default:
		return false
	}
}

// guardianRetryUnit 守护者专用的单单元受约束重试路径：
// 在 beginUnitOp / beginTaskOp + 单一 store.update 锁内原子校验配置、代次、禁止手动暂停、禁止人工接管、禁止预算耗尽，
// 绝不调用 stopUnitTerminalChat，绝不清除 HumanTakeover，绝不递增 ExtraFixBudget，绝不破坏 FailedPhase=="reviewing"。
func (h *workflowHub) guardianRetryUnit(ctx context.Context, taskID, unitID string, expectedGen int, cfgGen uint64, msg string, delay int) (bool, string, error) {
	if ctx.Err() != nil {
		return false, "", ctx.Err()
	}
	preSnap, ok := h.store.get(taskID)
	if !ok {
		return false, "", os.ErrNotExist
	}
	heldTaskOp := false
	if preSnap.Status == wfTaskPaused {
		if !isTaskGuardianResumable(preSnap) {
			return false, "任务处于非异常暂停状态，禁止通过单元重试唤醒", nil
		}
		if err := h.beginTaskOp(taskID, "guardian_wake_retry"); err != nil {
			return false, "", err
		}
		heldTaskOp = true
	} else {
		if err := h.beginUnitOp(taskID, unitID, "guardian_retry"); err != nil {
			return false, "", err
		}
	}
	released := false
	release := func() {
		if !released {
			released = true
			if heldTaskOp {
				h.endTaskOp(taskID)
			} else {
				h.endUnitOp(taskID, unitID)
			}
		}
	}
	defer release()

	if ctx.Err() != nil {
		return false, "", ctx.Err()
	}
	if !h.guardianConfigMatches(taskID, cfgGen) {
		return false, "守护者配置已变更，已取消自动重试", nil
	}
	snap, ok := h.store.get(taskID)
	if !ok {
		return false, "", os.ErrNotExist
	}
	if snap.ArchivedAt > 0 || snap.ManualPaused || snap.FinalVerdict == "hold" {
		return false, "任务已暂停或归档，已取消自动重试", nil
	}
	cfg := snap.RoleConfig.guardianConfig()
	if !cfg.Enabled || cfg.Mode != wfGuardianModeAutoRecover {
		return false, "守护者已关闭或处于仅诊断模式，已取消自动重试", nil
	}
	if snap.Guardian != nil && snap.Guardian.InterventionsUsed >= cfg.MaxInterventions {
		return false, "守护者自动介入次数已达上限，已取消自动重试", nil
	}
	if snap.Status == wfTaskPaused && (!heldTaskOp || !isTaskGuardianResumable(snap)) {
		return false, "任务暂停状态不允许守护者自动唤醒", nil
	}
	if snap.Status != wfTaskExecuting && snap.Status != wfTaskPaused {
		return false, fmt.Sprintf("任务当前状态 %s 不支持重试单元", snap.Status), nil
	}
	if snap.IntegrationBranch == "" {
		return false, "任务尚未建立集成分支，无法自动重试单元", nil
	}
	su := snap.findUnit(unitID)
	if su == nil || su.Generation != expectedGen || !isUnitGuardianAutoRecoverable(su) {
		return false, fmt.Sprintf("单元 %s 状态或代次已变化（或已人工接管/触发止损），已取消自动重试", unitID), nil
	}

	if cerr := h.cancelUnit(taskID, unitID); cerr != nil {
		return false, "", cerr
	}
	h.closeSession(taskID, unitID)
	if snap.Status == wfTaskPaused {
		if cerr := h.drainSchedulableSiblingsForWake(taskID, snap.Units, unitID); cerr != nil {
			return false, "", cerr
		}
	}

	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if t.ArchivedAt > 0 || t.ManualPaused || t.FinalVerdict == "hold" {
			return errors.New("任务已暂停或归档")
		}
		c := t.RoleConfig.guardianConfig()
		if !c.Enabled || c.Mode != wfGuardianModeAutoRecover {
			return errors.New("守护者已关闭或切换仅诊断模式")
		}
		gs := ensureGuardianState(t)
		if gs.InterventionsUsed >= c.MaxInterventions {
			return errors.New("守护者自动介入次数已达上限")
		}
		if t.Status == wfTaskPaused {
			if !heldTaskOp || !isTaskGuardianResumable(t) {
				return errors.New("任务暂停状态不允许守护者唤醒")
			}
		} else if t.Status != wfTaskExecuting {
			return fmt.Errorf("任务状态 %s 不支持重试单元", t.Status)
		}
		if t.IntegrationBranch == "" {
			return errors.New("任务尚未建立集成分支")
		}
		cu := t.findUnit(unitID)
		if cu == nil || cu.Generation != expectedGen || !isUnitGuardianAutoRecoverable(cu) {
			return errors.New("单元状态已变更或已进入人工接管/止损")
		}
		if msg != "" && cu.FailedPhase != "reviewing" {
			noteBlock := "## 守护者恢复建议\n" + msg
			if strings.TrimSpace(cu.PendingFeedback) == "" {
				cu.PendingFeedback = noteBlock
			} else if !strings.Contains(cu.PendingFeedback, msg) {
				cu.PendingFeedback = cu.PendingFeedback + "\n\n" + noteBlock
			}
		}
		cu.Generation++
		cu.Status = wfUnitQueued
		cu.WaitingReason = ""
		cu.LastError = ""
		cu.Activity = "守护者已自动重新排队"
		if t.Status == wfTaskPaused {
			t.Status = wfTaskExecuting
			t.PausedFromStatus = ""
			t.PauseKind = ""
			t.ManualPaused = false
			unpauseSiblingUnits(t, unitID)
		}
		gs.InterventionsUsed++
		gs.MutedUntil = 0
		recomputeFeatureStatuses(t)
		return nil
	})
	if err != nil {
		return false, err.Error(), nil
	}
	release()
	h.ensureWatchdog()
	h.broadcastTask(t)
	h.scheduleUnits(taskID)
	if delay > 0 {
		return true, fmt.Sprintf("退避 %d 秒后已安全重试单元 %s", delay, unitID), nil
	}
	return true, fmt.Sprintf("已安全重试阻塞单元 %s", unitID), nil
}

// guardianResumeTask 守护者专用异常暂停恢复路径：
// 严格在 beginTaskOp 锁内原子校验 PauseKind==abnormal && !ManualPaused && FinalVerdict!="hold"，
// 绝不停止任何人工接管终端，绝不清除 HumanTakeover，绝不唤醒需人工裁决的单元。
func (h *workflowHub) guardianResumeTask(ctx context.Context, taskID string, cfgGen uint64) (bool, string, error) {
	if ctx.Err() != nil {
		return false, "", ctx.Err()
	}
	if err := h.beginTaskOp(taskID, "guardian_resume"); err != nil {
		return false, "", err
	}
	released := false
	release := func() {
		if !released {
			released = true
			h.endTaskOp(taskID)
		}
	}
	defer release()

	if ctx.Err() != nil {
		return false, "", ctx.Err()
	}
	if !h.guardianConfigMatches(taskID, cfgGen) {
		return false, "守护者配置已变更，已取消自动恢复", nil
	}
	snap, ok := h.store.get(taskID)
	if !ok {
		return false, "", os.ErrNotExist
	}
	if !isTaskGuardianResumable(snap) {
		return false, "任务当前非异常暂停，禁止守护者自动恢复", nil
	}
	cfg := snap.RoleConfig.guardianConfig()
	if !cfg.Enabled || cfg.Mode != wfGuardianModeAutoRecover {
		return false, "守护者已关闭或切换为仅诊断模式，已取消恢复", nil
	}
	if snap.Guardian != nil && snap.Guardian.InterventionsUsed >= cfg.MaxInterventions {
		return false, "守护者自动介入次数已达上限，已取消恢复", nil
	}

	if cerr := h.cancelAcceptancePipeline(taskID); cerr != nil {
		return false, "", cerr
	}
	// 仅对非接管、未完成的单元排干残留执行器；严禁触碰任何人工接管或终端接管单元
	for _, u := range snap.Units {
		if u.Status != wfUnitDone && u.Status != wfUnitCancelled && !u.HumanTakeover && strings.TrimSpace(u.TerminalChatID) == "" {
			if cerr := h.cancelUnit(taskID, u.ID); cerr != nil {
				return false, "", cerr
			}
			h.closeSession(taskID, u.ID)
		}
	}

	var nextAction, specForPlan string
	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isTaskGuardianResumable(t) {
			return errors.New("任务暂停状态已变更，禁止自动恢复")
		}
		c := t.RoleConfig.guardianConfig()
		if !c.Enabled || c.Mode != wfGuardianModeAutoRecover {
			return errors.New("守护者已关闭或切换为仅诊断模式")
		}
		gs := ensureGuardianState(t)
		if gs.InterventionsUsed >= c.MaxInterventions {
			return errors.New("守护者自动介入次数已达上限")
		}
		orig := t.PausedFromStatus
		switch orig {
		case wfTaskPlanning:
			t.Status = wfTaskPlanning
			nextAction = "plan"
			specForPlan = t.SpecSummary
		case wfTaskIntegrating, wfTaskFinalReview:
			t.Status = wfTaskIntegrating
			nextAction = "integrate"
		case wfTaskDeltaPlanning:
			t.Status = wfTaskDeltaPlanning
			t.ArchitectStep = wfArchDesign
			nextAction = "delta_plan"
		case wfTaskExecuting:
			if t.IntegrationBranch == "" {
				return errors.New("缺少集成分支，拒绝绕过计划审批门禁")
			}
			t.Status = wfTaskExecuting
			nextAction = "schedule"
			for _, u := range t.Units {
				if u.HumanTakeover || strings.TrimSpace(u.TerminalChatID) != "" {
					continue
				}
				if u.Status == wfUnitPaused || isUnitGuardianAutoRecoverable(u) {
					u.Generation++
					u.Status = wfUnitQueued
					u.WaitingReason = ""
					u.LastError = ""
				}
			}
			recomputeFeatureStatuses(t)
		default:
			return fmt.Errorf("不支持守护者自动恢复原阶段 %q", orig)
		}
		t.PausedFromStatus = ""
		t.PauseKind = ""
		t.ManualPaused = false
		t.WaitingReason = ""
		t.LastError = ""
		gs.InterventionsUsed++
		gs.MutedUntil = 0
		return nil
	})
	if err != nil {
		return false, err.Error(), nil
	}

	if nextAction == "plan" {
		if specForPlan == "" && t.SpecArtifactID != "" {
			if b, rerr := h.store.readArtifact(taskID, t.SpecArtifactID); rerr == nil {
				specForPlan = string(b)
			}
		}
		if specForPlan == "" {
			specForPlan = t.RawPrompt
		}
		resumeSteering := ""
		if hasArchitectSession(t) {
			resumeSteering = "上一轮架构设计因异常中断暂停，请直接基于你刚才已经完成的仓库调研继续，不要从头重复扫描，尽快收束并按要求输出完整架构设计与 <wf-plan> 规划块。"
		}
		archTok := h.beginChannelActivity(taskID, "architect", "守护者正在恢复架构师规划…")
		pGen := h.bumpPlanGen(taskID)
		restoreOnFail := len(t.Units) > 0 && strings.TrimSpace(t.PlanDigest) != "" && strings.TrimSpace(t.IntegrationBranch) == ""
		rootCtx := h.taskContext(taskID)
		archCtx, archTurn, finishArch := h.registerChannelTurn(taskID, "architect", wfTurnArchitectPlan, archTok, rootCtx)
		if latest, ok := h.store.get(taskID); ok {
			t = latest
		}
		release()
		h.ensureWatchdog()
		h.broadcastTask(t)
		if !h.spawnTaskGoroutine(taskID, "", "guardian-resume-plan", func() {
			defer finishArch()
			defer h.clearChannelActivity(taskID, "architect", archTok)
			h.runArchitectPlanningRegistered(archCtx, archTurn, taskID, specForPlan, resumeSteering, pGen, restoreOnFail)
		}) {
			h.clearChannelActivity(taskID, "architect", archTok)
			finishArch()
		}
		return true, "已自动恢复异常暂停的架构规划", nil
	}

	var launchAccept func(label string, fn func(ctx context.Context, gen uint64) bool) bool
	if nextAction == "integrate" || nextAction == "delta_plan" {
		launchAccept, _, _ = h.prepareAcceptancePipeline(taskID, true)
	}
	release()
	h.ensureWatchdog()
	h.broadcastTask(t)
	switch nextAction {
	case "integrate":
		if launchAccept == nil || !launchAccept("guardian-resume-integrate", func(ctx context.Context, gen uint64) bool {
			return h.runIntegrationAndAcceptance(ctx, taskID, gen)
		}) {
			return false, "集成与终验执行器已被新操作取消或正在退出", nil
		}
		return true, "已自动恢复异常暂停的集成与终验流程", nil
	case "delta_plan":
		if launchAccept == nil || !launchAccept("guardian-resume-delta-plan", func(ctx context.Context, gen uint64) bool {
			return h.runArchitectDeltaPlanning(ctx, taskID, gen)
		}) {
			return false, "增量补差规划执行器已被新操作取消或正在退出", nil
		}
		return true, "已自动恢复异常暂停的架构增量补差规划", nil
	case "schedule":
		h.scheduleUnits(taskID)
		return true, "已自动恢复异常暂停的并行调度", nil
	}
	return false, "无可执行恢复动作", nil
}

// guardianNudgeRoleChannel 守护者专用的 PM / 架构师纠偏通道：
// 严格在任务锁与 steerMu 内复验停滞信号与无排队人工消息，以「守护者」系统身份记录消息（不冒充用户本人）。
func (h *workflowHub) guardianNudgeRoleChannel(ctx context.Context, taskID, channel string, cfgGen uint64, sig guardianSignal, msg string) (bool, string, error) {
	if ctx.Err() != nil {
		return false, "", ctx.Err()
	}
	if err := h.beginTaskOp(taskID, "guardian_nudge"); err != nil {
		return false, "", err
	}
	released := false
	release := func() {
		if !released {
			released = true
			h.endTaskOp(taskID)
		}
	}
	defer release()

	steerMu := h.sessionLock(taskID + ":" + channel + ":steer")
	steerMu.Lock()
	defer steerMu.Unlock()

	if ctx.Err() != nil || !h.guardianConfigMatches(taskID, cfgGen) {
		return false, "守护者状态已变更，取消纠偏", nil
	}
	task, ok := h.store.get(taskID)
	if !ok || task.ArchivedAt > 0 || task.ManualPaused {
		return false, "任务状态已变更，取消纠偏", nil
	}
	cfg := task.RoleConfig.guardianConfig()
	if !cfg.Enabled || cfg.Mode != wfGuardianModeAutoRecover {
		return false, "守护者已关闭或切换为仅诊断模式，取消纠偏", nil
	}
	if task.Guardian != nil && task.Guardian.InterventionsUsed >= cfg.MaxInterventions {
		return false, "守护者自动介入次数已达上限，取消纠偏", nil
	}
	if (channel == "architect" && task.Status != wfTaskPlanning) || (channel == "pm" && task.Status != wfTaskIntake) {
		return false, fmt.Sprintf("频道 %s 当前阶段已推进（%s），无需纠偏", channel, task.Status), nil
	}
	// 严禁打断已有人工排队追问的频道，同时再次确认停滞依然存在
	h.mu.Lock()
	queuedTurns := len(h.channelTurns[taskID+":"+channel])
	h.mu.Unlock()
	if queuedTurns > 1 {
		return false, fmt.Sprintf("频道 %s 已有用户排队指令，守护者不打断", channel), nil
	}
	if !h.isChannelStillStalled(taskID, channel, sig, h.effectiveIdleLimit(cfg)) {
		return false, fmt.Sprintf("频道 %s 已恢复正常输出，取消过期纠偏", channel), nil
	}
	// 在产生中断副作用前原子预占预算，若中断/后续校验/派生失败则在 defer 中补偿回退
	reserved := false
	if _, rerr := h.store.updateMetaNoVersion(taskID, func(t *WorkflowTask) bool {
		if ctx.Err() != nil || t.ArchivedAt > 0 || t.ManualPaused || t.FinalVerdict == "hold" {
			return false
		}
		c := t.RoleConfig.guardianConfig()
		if !c.Enabled || c.Mode != wfGuardianModeAutoRecover {
			return false
		}
		gs := ensureGuardianState(t)
		if gs.InterventionsUsed >= c.MaxInterventions {
			return false
		}
		gs.InterventionsUsed++
		gs.MutedUntil = 0
		reserved = true
		return true
	}); rerr != nil || !reserved {
		return false, "守护者预算已满或状态已变更，取消纠偏", nil
	}
	committed := false
	defer func() {
		if reserved && !committed {
			_, _ = h.store.updateMetaNoVersion(taskID, func(t *WorkflowTask) bool {
				if t.Guardian != nil && t.Guardian.InterventionsUsed > 0 {
					t.Guardian.InterventionsUsed--
					return true
				}
				return false
			})
		}
	}()

	if err := h.interruptChannelTurn(taskID, channel); err != nil {
		return false, "", err
	}
	task, ok = h.store.get(taskID)
	if !ok || task.ArchivedAt > 0 || task.ManualPaused {
		return false, "任务状态已变更，取消纠偏", nil
	}

	h.appendMsg(taskID, channel, WorkflowMsg{
		ID:     "g-" + randHexStr(8),
		Role:   "system",
		Author: roleDisplayName(wfRoleGuardian),
		Text:   "[流程守护者纠偏] " + msg,
		At:     time.Now().UnixMilli(),
	})

	rootCtx := h.taskContext(taskID)
	if channel == "architect" {
		if task.Status != wfTaskPlanning || strings.TrimSpace(task.IntegrationBranch) != "" {
			return false, "架构师已离开规划阶段，取消纠偏", nil
		}
		specForPlan := strings.TrimSpace(task.SpecSummary)
		if specForPlan == "" && task.SpecArtifactID != "" {
			if b, rerr := h.store.readArtifact(taskID, task.SpecArtifactID); rerr == nil {
				specForPlan = strings.TrimSpace(string(b))
			}
		}
		if specForPlan == "" {
			specForPlan = task.RawPrompt
		}
		restoreOnFail := len(task.Units) > 0 && strings.TrimSpace(task.PlanDigest) != ""
		actTok := h.beginChannelActivity(taskID, "architect", "守护者已发收束纠偏，架构师继续规划…")
		pGen := h.bumpPlanGen(taskID)
		archCtx, archTurn, finishArch := h.registerChannelTurn(taskID, "architect", wfTurnArchitectPlan, actTok, rootCtx)
		release()
		if !h.spawnTaskGoroutine(taskID, "", "guardian-nudge-arch", func() {
			defer finishArch()
			defer h.clearChannelActivity(taskID, "architect", actTok)
			h.runArchitectPlanningRegistered(archCtx, archTurn, taskID, specForPlan, "[系统流程守护者收束提醒，非用户需求变更] "+msg, pGen, restoreOnFail)
		}) {
			h.clearChannelActivity(taskID, "architect", actTok)
			finishArch()
			return false, "任务正在取消或关闭，取消纠偏", nil
		}
		committed = true
		return true, "已以守护者身份向停滞中的架构师发送收束纠偏提醒", nil
	}

	if task.Status != wfTaskIntake {
		return false, "PM 已离开初始需求分析阶段，取消纠偏", nil
	}
	actTok := h.beginChannelActivity(taskID, "pm", "守护者已发收束提醒，PM 继续整理…")
	pmCtx, pmTurn, finishPM := h.registerChannelTurn(taskID, "pm", "pm", actTok, rootCtx)
	release()
	if !h.spawnTaskGoroutine(taskID, "", "guardian-nudge-pm", func() {
		defer finishPM()
		h.runPMTurnRegistered(pmCtx, pmTurn, taskID, "[系统流程守护者提醒] "+msg, false, actTok)
	}) {
		h.clearChannelActivity(taskID, "pm", actTok)
		finishPM()
		return false, "任务正在取消或关闭，取消纠偏", nil
	}
	committed = true
	return true, "已以守护者身份向停滞中的产品经理发送收束提醒", nil
}

// nudgeStalledCodingUnit 在 beginUnitOp 保护下安全中止仍处于停滞的编码协程，保留 DevSessionID，将纠偏提示写入 PendingFeedback 并重新调度。
func (h *workflowHub) nudgeStalledCodingUnit(ctx context.Context, taskID, unitID string, expectedGen int, cfgGen uint64, sig guardianSignal, msg string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := h.beginUnitOp(taskID, unitID, "guardian_nudge"); err != nil {
		return err
	}
	released := false
	release := func() {
		if !released {
			released = true
			h.endUnitOp(taskID, unitID)
		}
	}
	defer release()

	if ctx.Err() != nil || !h.guardianConfigMatches(taskID, cfgGen) {
		return errors.New("守护者状态已变更，取消打断")
	}
	snap, ok := h.store.get(taskID)
	if !ok {
		return os.ErrNotExist
	}
	cfg := snap.RoleConfig.guardianConfig()
	if snap.ArchivedAt > 0 || snap.ManualPaused || snap.Status != wfTaskExecuting || !cfg.Enabled || cfg.Mode != wfGuardianModeAutoRecover {
		return errors.New("任务或守护者状态已变更，取消打断")
	}
	u := snap.findUnit(unitID)
	if u == nil || u.Generation != expectedGen || u.Status != wfUnitCoding || u.HumanTakeover || u.TerminalChatID != "" {
		return errors.New("单元状态已变更，取消打断")
	}
	// 持单元锁后再做一次即时心跳/循环复核，彻底消除诊断期间恢复却被误杀的窗口
	if !h.isChannelStillStalled(taskID, unitID, sig, h.effectiveIdleLimit(cfg)) {
		return errors.New("单元已恢复正常输出，取消过期打断")
	}
	if err := h.cancelUnit(taskID, unitID); err != nil {
		return err
	}
	h.closeSession(taskID, unitID)

	updated, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if t.ArchivedAt > 0 || t.ManualPaused || t.FinalVerdict == "hold" || t.Status != wfTaskExecuting {
			return errors.New("任务状态已变更")
		}
		c := t.RoleConfig.guardianConfig()
		if !c.Enabled || c.Mode != wfGuardianModeAutoRecover {
			return errors.New("守护者已关闭或切换为仅诊断模式")
		}
		gs := ensureGuardianState(t)
		if gs.InterventionsUsed >= c.MaxInterventions {
			return errors.New("守护者自动介入次数已达上限")
		}
		cu := t.findUnit(unitID)
		if cu == nil || cu.Generation != expectedGen || cu.HumanTakeover || cu.TerminalChatID != "" {
			return errors.New("单元状态已变更")
		}
		cu.Generation++
		cu.Status = wfUnitQueued
		cu.ActiveActor = "none"
		cu.ActiveRunID = ""
		cu.FailedPhase = ""
		cu.WaitingReason = ""
		cu.LastError = ""
		cu.Activity = "守护者已发送纠偏指导，准备续跑"
		cu.PendingFeedback = strings.TrimSpace(cu.PendingFeedback + "\n\n## 流程守护者纠偏指导（上一轮疑似卡顿/循环）\n" + msg)
		gs.InterventionsUsed++
		gs.MutedUntil = 0
		recomputeFeatureStatuses(t)
		return nil
	})
	if err != nil {
		return err
	}
	release()
	h.broadcastTask(updated)
	h.scheduleUnits(taskID)
	return nil
}

// ============================================================================
// 守护者诊断 Prompt 构造与辅助工具
// ============================================================================

func (h *workflowHub) buildGuardianPrompt(task *WorkflowTask, trigger string, signals []guardianSignal, manual bool) string {
	cfg := task.RoleConfig.guardianConfig()
	used := 0
	if task.Guardian != nil {
		used = task.Guardian.InterventionsUsed
	}
	effectiveMode := cfg.Mode
	if !cfg.Enabled {
		effectiveMode = wfGuardianModeDiagnose
	}
	var b strings.Builder
	fmt.Fprintf(&b, `你是多角色编排任务 "%s"（项目：%s，任务 ID：%s）的流程守护者（Guardian）。
你的唯一职责是监督整个编排流程是否存在异常阻塞、静默卡死、原地死循环、执行器瞬时故障或跨单元级联卡顿，并在严格安全边界内给出最小、可逆的恢复决策。

硬性安全红线（绝对遵守）：
1. **严格只读**：严禁修改任何业务代码、严禁执行写操作命令或 git 写入命令；你只需基于下方实时快照与日志做判断（必要时仅做少量只读查看，切勿大范围扫描仓库）。
2. **与架构师分工清晰**：你不改产品需求、不推翻架构设计、不做代码质量终验；只关注流程通畅与阻塞疏通。
3. **严禁越权**：绝不替人批准权限请求、绝不强制放行（force_approve）、绝不合入主线、绝不跳过需求确认/计划审批/终验暂缓（hold）/合入主线等人类门禁；遇到需要人工授权的权限弹窗（perm_waiting）、修复预算耗尽需人工裁决的单元、或架构师终验 hold，必须选 "escalate_human"。
4. **切忌误杀正常长任务**：高推理强度的架构设计、复杂编码、完整测试或三方审查耗时 5~15 分钟属正常现象。若消息流或工具仍在正常推进（没有重复死循环、没有长时间彻底静默），应选 "noop_wait" 并设置合理的 delay_seconds（如 300~600 秒）。
5. **当前配置**：启用=%v，有效模式=%s，自动介入已用=%d/%d，触发来源=%s%s。

可用 decision（严格按 JSON Schema 返回）：
- "noop_wait"：流程正常推进或正在等待人工门禁，延后 delay_seconds（60~1800）后再检查。
- "nudge_channel"：目标频道（architect / pm / 卡顿或阻塞的 unitId）明确命中静默超时或重复工具死循环时，在 message 中给出简短具体的收束/避坑指令。
- "retry_unit"：目标单元（target 填 unitId）因偶发执行器异常、网络波动、单方审查异常或可恢复的环境问题处于阻塞态（且非预算耗尽止损）时，触发安全重试（如怀疑上游限流/满载，可设 delay_seconds=30~180 做退避）。
- "resume_task"：任务因非手动、非终验 hold 的异常暂停且适合自动续跑时，恢复任务执行（target 填 "task"）。
- "escalate_human"：属于权限弹窗待审批、预算耗尽转人工、多次重试仍失败、真实环境缺依赖/配置错误、或需要人工裁决的问题，明确写清根因 diagnosis 与建议人工执行的下一步 recommended_action。

`, task.Title, task.Project, task.ID, cfg.Enabled, effectiveMode, used, cfg.MaxInterventions, trigger, func() string {
		if manual {
			return "（用户手动触发巡检）"
		}
		return ""
	}())

	b.WriteString("## 本次捕获到的异常/巡检信号\n")
	for _, s := range signals {
		fmt.Fprintf(&b, "- [%s] target=%s: %s\n", s.Kind, firstNonEmpty(s.Target, "task"), s.Summary)
	}

	fmt.Fprintf(&b, "\n## 任务全局状态\n- 状态：%s（pausedFrom=%s，pauseKind=%s，manualPaused=%v，finalVerdict=%s）\n- PM 步骤：%s，架构师步骤：%s\n- 待处理权限数：%d\n",
		task.Status, firstNonEmpty(task.PausedFromStatus, "-"), firstNonEmpty(task.PauseKind, "-"), task.ManualPaused, firstNonEmpty(task.FinalVerdict, "-"), task.PMStep, task.ArchitectStep, len(task.Permissions))
	if task.WaitingReason != "" {
		fmt.Fprintf(&b, "- 等待原因：%s\n", task.WaitingReason)
	}
	if task.LastError != "" {
		fmt.Fprintf(&b, "- 最近错误：%s\n", task.LastError)
	}

	h.mu.Lock()
	var liveSnap []*wfChannelLive
	prefix := task.ID + ":"
	now := time.Now()
	for k, lv := range h.channelLive {
		if strings.HasPrefix(k, prefix) && lv != nil {
			cp := *lv
			cp.recentTools = append([]wfToolRecord(nil), lv.recentTools...)
			liveSnap = append(liveSnap, &cp)
		}
	}
	slices.SortFunc(liveSnap, func(a, b *wfChannelLive) int { return cmp.Compare(a.channel, b.channel) })
	var liveLines []string
	for _, lv := range liveSnap {
		perms := h.pendingPermCountLocked(task.ID, lv.channel)
		tail := lv.recentTools
		if len(tail) > 6 {
			tail = tail[len(tail)-6:]
		}
		labels := make([]string, 0, len(tail))
		for _, r := range tail {
			labels = append(labels, r.label)
		}
		liveLines = append(liveLines, fmt.Sprintf("- 频道 %s（%s）：已运行 %s，距上次事件 %s，待批权限 %d，近期工具=[%s]",
			lv.channel, roleDisplayName(lv.role), formatCompactDuration(now.Sub(lv.startedAt)), formatCompactDuration(now.Sub(lv.lastEventAt)), perms, strings.Join(labels, " -> ")))
	}
	h.mu.Unlock()
	if len(liveLines) > 0 {
		b.WriteString("\n## 活跃频道实时遥测\n" + strings.Join(liveLines, "\n") + "\n")
	}

	if len(task.Permissions) > 0 {
		b.WriteString("\n## 当前待审批权限（严禁自动放行）\n")
		for _, p := range task.Permissions {
			age := formatCompactDuration(now.Sub(time.UnixMilli(p.CreatedAt)))
			fmt.Fprintf(&b, "- [%s] role=%s unit=%s tool=%s 等待=%s summary=%s\n", p.ID, p.Role, firstNonEmpty(p.UnitID, "-"), p.Tool, age, oneLine(p.Summary, 140))
		}
	}

	if len(task.Units) > 0 {
		b.WriteString("\n## 执行单元状态总览\n")
		for _, u := range task.Units {
			down := countDownstreamUnits(task, u.ID)
			fmt.Fprintf(&b, "- %s (%s): status=%s phase=%s autoRecoverable=%v needsHuman=%v attempt=%d round=%d fix=%d archInterv=%d takeover=%v downstream=%d",
				u.ID, u.Title, u.Status, firstNonEmpty(u.FailedPhase, "-"), isUnitGuardianAutoRecoverable(u), u.NeedsHumanDecision, u.Attempt, u.CurrentRound, u.FixCount, u.ArchInterventions, u.HumanTakeover || u.TerminalChatID != "", down)
			if u.Activity != "" {
				fmt.Fprintf(&b, " activity=%q", oneLine(u.Activity, 80))
			}
			if u.WaitingReason != "" {
				fmt.Fprintf(&b, " waiting=%q", oneLine(u.WaitingReason, 160))
			}
			if u.LastError != "" && u.LastError != u.WaitingReason {
				fmt.Fprintf(&b, " err=%q", oneLine(u.LastError, 160))
			}
			b.WriteString("\n")
		}
	}

	focusChs := collectFocusChannels(task, signals)
	for _, ch := range focusChs {
		msgs := task.Messages[ch]
		if len(msgs) == 0 {
			continue
		}
		start := len(msgs) - 8
		if start < 0 {
			start = 0
		}
		fmt.Fprintf(&b, "\n## 频道 [%s] 最近消息\n", ch)
		for _, m := range msgs[start:] {
			fmt.Fprintf(&b, "- [%s/%s] %s\n", m.Role, firstNonEmpty(m.ToolName, m.Author, "-"), oneLine(m.Text, 220))
		}
	}

	if task.Guardian != nil && len(task.Guardian.Logs) > 0 {
		b.WriteString("\n## 守护者历史介入记录（切勿重复无效动作）\n")
		logs := task.Guardian.Logs
		start := len(logs) - 6
		if start < 0 {
			start = 0
		}
		for _, lg := range logs[start:] {
			fmt.Fprintf(&b, "- [%s] trigger=%s decision=%s target=%s applied=%v: %s (%s)\n",
				time.UnixMilli(lg.At).Format("15:04:05"), lg.Trigger, lg.Decision, firstNonEmpty(lg.Target, "-"), lg.Applied, oneLine(lg.Diagnosis, 120), oneLine(lg.ActionNote, 100))
		}
	}

	b.WriteString("\n请严格按照提供的 JSON Schema 返回本次巡检决策。")
	return b.String()
}

func formatGuardianReportMarkdown(ev WorkflowGuardianEvent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# 流程守护者诊断报告（`%s`）\n\n", ev.Decision)
	fmt.Fprintf(&b, "- 时间：%s\n", time.UnixMilli(ev.At).Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "- 触发来源：`%s`\n", ev.Trigger)
	if ev.Target != "" {
		fmt.Fprintf(&b, "- 作用目标：`%s`\n", ev.Target)
	}
	fmt.Fprintf(&b, "- 已自动执行：%v\n\n", ev.Applied)
	if ev.Signal != "" {
		b.WriteString("## 捕获信号\n" + ev.Signal + "\n\n")
	}
	b.WriteString("## 根因诊断\n" + ev.Diagnosis + "\n")
	if ev.ActionNote != "" {
		b.WriteString("\n## 处置结果\n" + ev.ActionNote + "\n")
	}
	if ev.RecommendedStep != "" {
		b.WriteString("\n## 建议下一步\n" + ev.RecommendedStep + "\n")
	}
	return b.String()
}

func ensureGuardianState(t *WorkflowTask) *WorkflowGuardianState {
	if t.Guardian == nil {
		t.Guardian = &WorkflowGuardianState{}
	}
	return t.Guardian
}

func appendGuardianLog(logs []WorkflowGuardianEvent, ev WorkflowGuardianEvent) []WorkflowGuardianEvent {
	logs = append(logs, ev)
	if len(logs) > wfGuardianMaxLogs {
		logs = logs[len(logs)-wfGuardianMaxLogs:]
	}
	return logs
}

func isTerminalWorkflowStatus(status string) bool {
	return status == wfTaskCompleted || status == wfTaskCancelled || status == wfTaskFailed
}

func isUnitBlockedStatus(status string) bool {
	switch status {
	case wfUnitWaitingHuman, wfUnitEnvironmentBlocked, wfUnitRunnerError, wfUnitMergeConflict:
		return true
	}
	return false
}

func countDownstreamUnits(task *WorkflowTask, unitID string) int {
	n := 0
	for _, u := range task.Units {
		for _, dep := range u.DependsOn {
			if dep == unitID {
				n++
				break
			}
		}
	}
	return n
}

func countRemainingBlockedUnits(task *WorkflowTask, skipUnitID string) int {
	n := 0
	for _, u := range task.Units {
		if u.ID == skipUnitID {
			continue
		}
		if isUnitBlockedStatus(u.Status) && !u.HumanTakeover && strings.TrimSpace(u.TerminalChatID) == "" {
			n++
		}
	}
	return n
}

func hasActionableBlockedSignal(signals []guardianSignal) bool {
	for _, s := range signals {
		switch s.Kind {
		case "unit_blocked", "task_paused", "dag_stalled", "restart_interrupted":
			return true
		}
	}
	return false
}

func summarizeGuardianSignals(signals []guardianSignal) string {
	parts := make([]string, 0, len(signals))
	for _, s := range signals {
		if strings.TrimSpace(s.Summary) != "" {
			parts = append(parts, s.Summary)
		}
	}
	return oneLine(strings.Join(parts, "；"), 260)
}

func hashGuardianSignals(signals []guardianSignal) string {
	keys := make([]string, 0, len(signals))
	for _, s := range signals {
		keys = append(keys, s.Kind+"|"+s.Target+"|"+s.SigKey)
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = h.Write([]byte(k + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func resolveGuardianTarget(decision, rawTarget string, signals []guardianSignal, task *WorkflowTask) string {
	t := strings.TrimSpace(rawTarget)
	if t != "" {
		return t
	}
	switch decision {
	case "retry_unit":
		return firstRecoverableUnitID(task)
	case "resume_task":
		return "task"
	case "nudge_channel":
		return firstStalledChannelTarget(signals, task)
	default:
		if len(signals) > 0 && signals[0].Target != "" {
			return signals[0].Target
		}
		return "task"
	}
}

func collectFocusChannels(task *WorkflowTask, signals []guardianSignal) []string {
	seen := map[string]bool{}
	var out []string
	add := func(ch string) {
		if ch == "" || ch == "task" || seen[ch] {
			return
		}
		if len(task.Messages[ch]) == 0 {
			return
		}
		seen[ch] = true
		out = append(out, ch)
	}
	for _, s := range signals {
		add(s.Target)
	}
	if len(out) == 0 {
		switch task.Status {
		case wfTaskIntake, wfTaskAwaitingConfirm:
			add("pm")
		case wfTaskPlanning, wfTaskDeltaPlanning, wfTaskAwaitingPlanApproval, wfTaskIntegrating, wfTaskFinalReview:
			add("architect")
			if task.Status == wfTaskFinalReview {
				add("pm")
			}
		}
	}
	if len(out) > 4 {
		out = out[:4]
	}
	return out
}

func firstRecoverableUnitID(task *WorkflowTask) string {
	for _, u := range task.Units {
		if isUnitGuardianAutoRecoverable(u) {
			return u.ID
		}
	}
	for _, u := range task.Units {
		if isUnitBlockedStatus(u.Status) && !u.HumanTakeover && u.TerminalChatID == "" {
			return u.ID
		}
	}
	return ""
}

func firstStalledChannelTarget(signals []guardianSignal, task *WorkflowTask) string {
	for _, s := range signals {
		if s.Target != "" && s.Target != "task" {
			return s.Target
		}
	}
	if task.Status == wfTaskPlanning {
		return "architect"
	}
	if task.Status == wfTaskIntake {
		return "pm"
	}
	return ""
}

func findStallSignalFor(signals []guardianSignal, target string) (guardianSignal, bool) {
	for _, s := range signals {
		if s.Target == target && (s.Kind == "idle_stall" || s.Kind == "tool_loop") {
			return s, true
		}
	}
	return guardianSignal{}, false
}

func guardianNoticeChannel(task *WorkflowTask, target string) string {
	if target == "pm" || target == "architect" {
		return target
	}
	if target != "" && task.findUnit(target) != nil {
		return target
	}
	if task.Status == wfTaskIntake || task.Status == wfTaskAwaitingConfirm {
		return "pm"
	}
	return "architect"
}

func unitIDForChannel(ch string) string {
	if ch == "" || ch == "pm" || ch == "architect" || ch == "task" {
		return ""
	}
	return ch
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func formatCompactDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	sec := int(d.Seconds())
	if sec < 60 {
		return fmt.Sprintf("%d 秒", sec)
	}
	min := sec / 60
	remS := sec % 60
	if min < 60 {
		if remS == 0 {
			return fmt.Sprintf("%d 分钟", min)
		}
		return fmt.Sprintf("%d 分 %d 秒", min, remS)
	}
	hr := min / 60
	remM := min % 60
	return fmt.Sprintf("%d 小时 %d 分", hr, remM)
}
