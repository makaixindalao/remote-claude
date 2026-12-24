package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// workflowHub 多角色工作流编排内核（方式 2：原生结构化流 + 无头多方审查 + 引擎统一 Git + 原子 JSON 状态）。

type wfTaskRoot struct {
	ctx    context.Context
	cancel context.CancelFunc
}

type wfUnitHandle struct {
	token  string
	cancel context.CancelFunc
	done   chan struct{}
}

// wfTurnArchitectPlan 架构师规划 turn 的 kind（区别于普通对话 architect-chat）
const wfTurnArchitectPlan = "architect-plan"

var (
	errPMGenerating        = errors.New("产品经理仍在生成回复，请等本轮完成后再确认需求")
	errPMNoSpec            = errors.New("产品经理还没有产出需求规格，请先让产品经理完成梳理；想跳过的话，请自己编辑好规格再确认")
	errArchitectGenerating = errors.New("架构师仍在生成回复，请等本轮完成后再批准计划")
)

type wfChannelTurn struct {
	tok         uint64
	cancel      context.CancelFunc
	done        chan struct{}
	kind        string
	interrupted *atomic.Bool
	settled     atomic.Bool // 本轮产出已落库（仅剩收尾清理），不再阻挡需求确认门禁
}

type wfSessionMeta struct {
	agent    string
	permMode string
}

type wfPermEntry struct {
	taskID       string
	unitID       string
	channel      string
	agent        string
	allowRules   []string
	canPermanent bool
	planMode     bool
	resolve      func(allow bool, permanent bool, note string)
}

type workflowHub struct {
	s                 *Server
	store             *workflowStore
	git               *wfGitManager
	factory           wfRunnerFactory
	slots             *wfSlotPool
	guardianSlots     *wfSlotPool // 守护者专用独立槽位池，彻底隔离业务 MaxConcurrentAgents 饱和死锁
	ws                *wfWSHub
	stopTerminalFn    func(chatID string) error           // 可注入测试钩子，默认调用 tmux/orca 停止终端会话
	startTerminalFn   func(o ChatStart) (ChatInfo, error) // 可注入测试钩子，默认调用 s.startChat
	notifyFn          func(Notice)                        // 可注入测试钩子，默认调用 s.notify
	cancelUnitTimeout time.Duration                       // cancelUnit 等待执行器退出的超时时间（默认 5s，测试可缩短）

	// L1/L2 可注入时间参数（零值走生产默认，单测可缩短到毫秒级加速）
	turnTimeoutDur           time.Duration
	turnHardCapDur           time.Duration
	clockTickDur             time.Duration
	watchdogTickDur          time.Duration
	guardianDebounceDur      time.Duration
	guardianTimeoutDur       time.Duration
	guardianIdleDur          time.Duration
	guardianTimerOverride    time.Duration
	guardianCooldownOverride time.Duration
	retryBackoffBase         time.Duration

	mu               sync.Mutex
	taskRoots        map[string]*wfTaskRoot                 // taskID -> shared root ctx/cancel
	unitActive       map[string]*wfUnitHandle               // taskID:unitID -> active runner or takeover-chat handle
	sessions         map[string]StreamSession               // taskID:channel -> live pipe session
	sessionMeta      map[string]wfSessionMeta               // taskID:channel -> 实际启动时的 CLI 与规范化权限模式（防跨模式误复用）
	sessLocks        map[string]*sync.Mutex                 // taskID:channel -> singleflight lock
	channelTurnSems  map[string]chan struct{}               // taskID:channel -> 单频道串行 turn 闸门（保证排队追问在旧轮结束后再检查/重建会话）
	perms            map[string]wfPermEntry                 // permID -> resolver & ownership
	taskWgs          map[string]*sync.WaitGroup             // taskID -> active goroutines
	taskOps          map[string]string                      // taskID -> task-level exclusive op (delete | merge | pause | resume | cancel)
	taskCancelling   map[string]bool                        // taskID -> 已完成停终端并正式提交取消/删除阶段（仅此时才阻断兄弟单元会话启动）
	schedulePending  map[string]bool                        // taskID -> scheduleUnits 在 taskOp 持锁期间被拦截，endTaskOp 释放后自动补调度
	unitOps          map[string]string                      // taskID:unitID -> unit-level exclusive op (takeover | release_takeover | retry | redesign | force_approve | resume_terminal | send_msg)
	channelGen       map[string]uint64                      // taskID:channel -> 单调递增令牌计数（防旧 turn 退出时误清或覆写新 turn 活动提示）
	channelTok       map[string]uint64                      // taskID:channel -> 当前活跃 turn 令牌；不存在/0 表示空闲
	channelTurns     map[string]map[*wfChannelTurn]struct{} // taskID:channel -> 当前全部在途/排队非单元角色 turn 集合
	channelLive      map[string]*wfChannelLive              // taskID:channel -> 当前活跃 turn 心跳与近期工具序列
	planGen          map[string]uint64                      // taskID -> 单调递增架构规划代次，仅最新代次可提交或标败
	acceptGen        map[string]uint64                      // taskID -> 单调递增集成/终验/增量规划流水线代次，防止 pause->resume 幽灵提交
	acceptActive     map[string]*wfUnitHandle               // taskID -> 当前活跃集成/终验/增量规划协程退出句柄
	guardianRunning  map[string]bool                        // taskID -> 当前是否有守护者巡检在途
	guardianCancel   map[string]context.CancelFunc          // taskID -> 取消当前在途守护者
	guardianPending  map[string]*wfGuardianPending          // taskID -> Hook 事件去抖合并队列
	guardianFollowup map[string]*wfGuardianFollowup         // taskID -> 冷却/noop_wait/多单元阻塞后的一次性复查定时器
	guardianCfgGen   map[string]uint64                      // taskID -> 单调递增守护者配置代次，策略收紧时立即作废旧决策
	guardianTimerSeq uint64                                 // 定时器单调代次，防已过期 AfterFunc 误冲刷
	guardianCooldown map[string]time.Time                   // taskID:target -> 最近自动介入时间
	guardianEscSig   map[string]string                      // taskID -> 最近已上报人工的故障快照签名
	notifiedKeys     map[string]time.Time                   // taskID:dedupeKey -> 最近推送通知时间
	watchdogStop     context.CancelFunc
	watchdogDone     chan struct{}
	shuttingDown     bool
	bgWg             sync.WaitGroup
	eventSeq         atomic.Int64
}

func newWorkflowHub(s *Server) *workflowHub {
	h := &workflowHub{
		s:                s,
		store:            newWorkflowStore(stateDir()),
		git:              newWfGitManager(),
		factory:          &realWfRunnerFactory{s: s},
		slots:            newWfSlotPool(),
		guardianSlots:    newWfSlotPool(),
		ws:               newWfWSHub(),
		taskRoots:        map[string]*wfTaskRoot{},
		unitActive:       map[string]*wfUnitHandle{},
		sessions:         map[string]StreamSession{},
		sessionMeta:      map[string]wfSessionMeta{},
		sessLocks:        map[string]*sync.Mutex{},
		channelTurnSems:  map[string]chan struct{}{},
		perms:            map[string]wfPermEntry{},
		taskWgs:          map[string]*sync.WaitGroup{},
		taskOps:          map[string]string{},
		taskCancelling:   map[string]bool{},
		schedulePending:  map[string]bool{},
		unitOps:          map[string]string{},
		channelGen:       map[string]uint64{},
		channelTok:       map[string]uint64{},
		channelTurns:     map[string]map[*wfChannelTurn]struct{}{},
		channelLive:      map[string]*wfChannelLive{},
		planGen:          map[string]uint64{},
		acceptGen:        map[string]uint64{},
		acceptActive:     map[string]*wfUnitHandle{},
		guardianRunning:  map[string]bool{},
		guardianCancel:   map[string]context.CancelFunc{},
		guardianPending:  map[string]*wfGuardianPending{},
		guardianFollowup: map[string]*wfGuardianFollowup{},
		guardianCfgGen:   map[string]uint64{},
		guardianCooldown: map[string]time.Time{},
		guardianEscSig:   map[string]string{},
		notifiedKeys:     map[string]time.Time{},
	}
	return h
}

func (h *workflowHub) allocChannelActivity(taskID, channel string) uint64 {
	key := taskID + ":" + channel
	h.mu.Lock()
	h.channelGen[key]++
	tok := h.channelGen[key]
	h.channelTok[key] = tok
	h.mu.Unlock()
	return tok
}

func (h *workflowHub) dropChannelActivityToken(taskID, channel string, tok uint64) {
	if tok == 0 {
		return
	}
	key := taskID + ":" + channel
	h.mu.Lock()
	if h.channelTok[key] == tok {
		delete(h.channelTok, key)
	}
	h.mu.Unlock()
}

func (h *workflowHub) beginChannelActivity(taskID, channel, label string) uint64 {
	tok := h.allocChannelActivity(taskID, channel)
	h.setChannelActivityState(taskID, channel, tok, label, true)
	return tok
}

func (h *workflowHub) setChannelActivity(taskID, channel string, tok uint64, label string) {
	h.setChannelActivityState(taskID, channel, tok, label, false)
}

func (h *workflowHub) setChannelActivityState(taskID, channel string, tok uint64, label string, resetStart bool) {
	if tok == 0 {
		return
	}
	key := taskID + ":" + channel
	h.mu.Lock()
	if h.channelTok[key] != tok {
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	now := time.Now().UnixMilli()
	var changed bool
	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		sameAct := t.ChannelActivity != nil && t.ChannelActivity[channel] == label
		hasStart := t.ChannelStartedAt != nil && t.ChannelStartedAt[channel] > 0
		if sameAct && (!resetStart && hasStart) {
			return nil
		}
		h.mu.Lock()
		stillValid := h.channelTok[key] == tok
		h.mu.Unlock()
		if !stillValid {
			return nil
		}
		if t.ChannelActivity == nil {
			t.ChannelActivity = map[string]string{}
		}
		t.ChannelActivity[channel] = label
		if resetStart || !hasStart {
			if t.ChannelStartedAt == nil {
				t.ChannelStartedAt = map[string]int64{}
			}
			t.ChannelStartedAt[channel] = now
		}
		changed = true
		return nil
	})
	if err == nil && changed && t != nil {
		h.broadcastTask(t)
	}
}

func (h *workflowHub) setChannelActivityIfActive(taskID, channel, label string) {
	key := taskID + ":" + channel
	h.mu.Lock()
	tok := h.channelTok[key]
	h.mu.Unlock()
	if tok == 0 {
		return
	}
	h.setChannelActivity(taskID, channel, tok, label)
}

func (h *workflowHub) currentChannelToken(taskID, channel string) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.channelTok[taskID+":"+channel]
}

func (h *workflowHub) clearChannelActivity(taskID, channel string, tok uint64) {
	if tok == 0 {
		return
	}
	key := taskID + ":" + channel
	h.mu.Lock()
	if h.channelTok[key] != tok {
		h.mu.Unlock()
		return
	}
	delete(h.channelTok, key)
	h.mu.Unlock()
	var changed bool
	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		// 事务内复检：若解锁 h.mu 后新 turn 已分配了新令牌，严禁误删新 turn 的活动状态与计时
		h.mu.Lock()
		stillIdle := h.channelTok[key] == 0
		h.mu.Unlock()
		if !stillIdle {
			return nil
		}
		if t.ChannelActivity != nil {
			if _, ok := t.ChannelActivity[channel]; ok {
				delete(t.ChannelActivity, channel)
				if len(t.ChannelActivity) == 0 {
					t.ChannelActivity = nil
				}
				changed = true
			}
		}
		if t.ChannelStartedAt != nil {
			if _, ok := t.ChannelStartedAt[channel]; ok {
				delete(t.ChannelStartedAt, channel)
				if len(t.ChannelStartedAt) == 0 {
					t.ChannelStartedAt = nil
				}
				changed = true
			}
		}
		if subs, ok := t.ChannelSubagents[channel]; ok && len(subs) > 0 {
			if quiesceSubagentList(subs, time.Now().UnixMilli()) {
				t.ChannelSubagents[channel] = subs
				changed = true
			}
		}
		return nil
	})
	if err == nil && changed && t != nil {
		h.broadcastTask(t)
	}
}

func (h *workflowHub) bumpPlanGen(taskID string) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.planGen[taskID]++
	return h.planGen[taskID]
}

func (h *workflowHub) isCurrentPlanGen(taskID string, gen uint64) bool {
	if gen == 0 {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.planGen[taskID] == gen
}

func (h *workflowHub) isCurrentAcceptGen(taskID string, gen uint64) bool {
	if gen == 0 {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.acceptGen[taskID] == gen
}

// cancelAcceptancePipeline 递增集成/终验/增量规划代次、取消旧协程并等待其退出，杜绝并发操作 _integration worktree 或幽灵提交。
func (h *workflowHub) cancelAcceptancePipeline(taskID string) error {
	h.mu.Lock()
	h.acceptGen[taskID]++
	ah := h.acceptActive[taskID]
	timeout := h.cancelUnitTimeout
	h.mu.Unlock()
	if ah == nil {
		return nil
	}
	ah.cancel()
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	select {
	case <-ah.done:
		return nil
	case <-time.After(timeout):
		return errors.New("等待当前集成/增量规划执行器退出超时，请稍后重试")
	}
}

// prepareAcceptancePipeline 在单一 h.mu 临界区内原子获取/创建存活根上下文、递增 acceptGen 并登记 acceptActive 句柄；
// underTaskOp=false（如 scheduleUnits）额外校验无在途 taskOps，杜绝在锁外取旧 rootCtx 抢占句柄或遗留孤儿 integrating。
// 调用方在释放 taskOp / 事务落盘后执行 launch 启动协程；若落盘失败则调用返回的 abort 立即清理句柄。
func (h *workflowHub) prepareAcceptancePipeline(taskID string, underTaskOp bool) (launch func(label string, fn func(ctx context.Context, gen uint64) bool) bool, abort func(), ok bool) {
	tok := randHexStr(8)
	doneCh := make(chan struct{})

	h.mu.Lock()
	if h.shuttingDown || h.taskCancelling[taskID] || h.acceptActive[taskID] != nil {
		h.mu.Unlock()
		return nil, nil, false
	}
	if !underTaskOp && h.taskOps[taskID] != "" {
		// 并发 taskOp（如 guardian_config / guardian_resume 等）持锁期间拦截了 allDone 调度；
		// 标记待补调度，确保 endTaskOp 释放锁后自动唤醒 scheduleUnits，杜绝全 done 停滞。
		h.schedulePending[taskID] = true
		h.mu.Unlock()
		return nil, nil, false
	}
	delete(h.schedulePending, taskID)
	root := h.taskRoots[taskID]
	if root == nil || root.ctx.Err() != nil {
		rctx, rcancel := context.WithCancel(context.Background())
		root = &wfTaskRoot{ctx: rctx, cancel: rcancel}
		h.taskRoots[taskID] = root
	}
	actx, cancel := context.WithCancel(root.ctx)
	h.acceptGen[taskID]++
	gen := h.acceptGen[taskID]
	h.acceptActive[taskID] = &wfUnitHandle{token: tok, cancel: cancel, done: doneCh}
	h.mu.Unlock()

	var cleanOnce sync.Once
	cleanup := func() {
		cleanOnce.Do(func() {
			cancel()
			h.mu.Lock()
			if cur := h.acceptActive[taskID]; cur != nil && cur.token == tok {
				delete(h.acceptActive, taskID)
			}
			h.mu.Unlock()
			close(doneCh)
		})
	}
	var launchOnce sync.Once
	launch = func(label string, fn func(ctx context.Context, gen uint64) bool) bool {
		started := false
		launchOnce.Do(func() {
			if actx.Err() != nil {
				cleanup()
				return
			}
			if !h.spawnTaskGoroutine(taskID, "", label, func() {
				var scheduleAfter bool
				func() {
					defer cleanup()
					scheduleAfter = fn(actx, gen)
				}()
				if scheduleAfter {
					h.scheduleUnits(taskID)
				}
			}) {
				cleanup()
				return
			}
			started = true
		})
		return started
	}
	return launch, cleanup, true
}

// broadcastLatestTask 在 appendMsg 之后重读最新持久化快照再广播，防止旧 updated.Messages 覆盖前端刚收到的 msg.append。
func (h *workflowHub) broadcastLatestTask(taskID string, fallback *WorkflowTask) *WorkflowTask {
	t := fallback
	if latest, ok := h.store.get(taskID); ok && latest != nil {
		t = latest
	}
	if t != nil {
		h.broadcastTask(t)
	}
	return t
}

func lastPMReviewMatchesCurrentHold(t *WorkflowTask) bool {
	if t == nil || len(t.PMReviews) == 0 {
		return false
	}
	if t.HoldSource != "pm_budget" && t.HoldSource != "both" {
		return false
	}
	last := t.PMReviews[len(t.PMReviews)-1]
	if last.IntegrationSHA == "" || last.IntegrationSHA != t.IntegrationSHA {
		return false
	}
	return last.ActionTaken == "hold_budget_exhausted" || last.ActionTaken == "hold_arch_blocked"
}

func (h *workflowHub) activeTaskOp(taskID string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.taskOps[taskID]
}

// registerChannelTurn 在 spawn goroutine 之前同步登记频道在途/排队 turn，消除异步登记空窗与单槽覆写。
func (h *workflowHub) registerChannelTurn(taskID, channel, kind string, tok uint64, parent context.Context) (context.Context, *wfChannelTurn, func()) {
	ctx, cancel := context.WithCancel(parent)
	ct := &wfChannelTurn{
		tok:         tok,
		cancel:      cancel,
		done:        make(chan struct{}),
		kind:        kind,
		interrupted: &atomic.Bool{},
	}
	key := taskID + ":" + channel
	h.mu.Lock()
	if h.channelTurns[key] == nil {
		h.channelTurns[key] = map[*wfChannelTurn]struct{}{}
	}
	h.channelTurns[key][ct] = struct{}{}
	h.mu.Unlock()
	var once sync.Once
	finish := func() {
		once.Do(func() {
			cancel()
			h.mu.Lock()
			if set := h.channelTurns[key]; set != nil {
				delete(set, ct)
				if len(set) == 0 {
					delete(h.channelTurns, key)
				}
			}
			h.mu.Unlock()
			close(ct.done)
		})
	}
	return ctx, ct, finish
}

// channelGenerating 该频道是否仍有尚未产出结论的在途/排队 turn，供需求确认与计划审批门禁判定能否进入下一步。
// 已被打断的 turn 不会再落库产出；规划 turn 由任务状态把关（离开 planning 即已落库，重规划会先切回 planning），均不计入。
func (h *workflowHub) channelGenerating(taskID, channel string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ct := range h.channelTurns[taskID+":"+channel] {
		if ct.kind != wfTurnArchitectPlan && !ct.interrupted.Load() && !ct.settled.Load() {
			return true
		}
	}
	return false
}

// interruptChannelTurn 中断该频道当前所有在途/排队的 PM/架构师 turn（保留磁盘 NativeSessionID 供 --resume 续接）。
// 当频道无活跃 turn 时绝不向空闲底层进程发 SIGINT；若等待旧 turn 退出超时则返回错误，拒绝双执行器并发。
func (h *workflowHub) interruptChannelTurn(taskID, channel string) error {
	key := taskID + ":" + channel
	h.mu.Lock()
	set := h.channelTurns[key]
	if len(set) == 0 {
		h.mu.Unlock()
		return nil
	}
	turns := make([]*wfChannelTurn, 0, len(set))
	for ct := range set {
		ct.interrupted.Store(true)
		turns = append(turns, ct)
	}
	sess := h.sessions[key]
	h.mu.Unlock()

	for _, ct := range turns {
		ct.cancel()
	}
	if sess != nil {
		_ = sess.Interrupt()
	}
	waitAll := func(timeout time.Duration) bool {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for _, ct := range turns {
			select {
			case <-ct.done:
			case <-timer.C:
				return false
			}
		}
		return true
	}
	if waitAll(1500 * time.Millisecond) {
		return nil
	}
	if sess != nil {
		h.closeSessionIfSame(taskID, channel, sess)
	}
	if waitAll(3500 * time.Millisecond) {
		return nil
	}
	return errors.New("等待当前轮次中断超时，请稍后重试")
}

func (h *workflowHub) clearAllChannelActivityLocked(taskID string) {
	prefix := taskID + ":"
	for k := range h.channelTok {
		if strings.HasPrefix(k, prefix) {
			delete(h.channelTok, k)
		}
	}
}

const wfArchivePausedReason = "已归档并暂停"

var errTaskArchived = errors.New("任务已归档，请先取消归档后再操作")

func (h *workflowHub) isDeleting(taskID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.taskOps[taskID] == "delete"
}

func (h *workflowHub) isArchiving(taskID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.taskOps[taskID] == "archive"
}

func (h *workflowHub) isMerging(taskID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.taskOps[taskID] == "merge"
}

func (h *workflowHub) activeUnitOpForTaskLocked(taskID string) string {
	prefix := taskID + ":"
	for k, op := range h.unitOps {
		if strings.HasPrefix(k, prefix) && op != "" {
			return op
		}
	}
	return ""
}

func (h *workflowHub) activeUnitOpForTask(taskID string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.activeUnitOpForTaskLocked(taskID)
}

func (h *workflowHub) unitOp(taskID, unitID string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.unitOps[taskID+":"+unitID]
}

// beginTaskOp 原子认领任务级独占操作（delete / merge / pause / resume / cancel），与任意单元写操作严格双向互斥。
func (h *workflowHub) beginTaskOp(taskID, kind string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cur := h.taskOps[taskID]; cur != "" {
		return fmt.Errorf("任务正在执行 %s，请等待完成后再操作", cur)
	}
	if op := h.activeUnitOpForTaskLocked(taskID); op != "" {
		return fmt.Errorf("仍有单元正在执行 %s，请等待完成后再操作", op)
	}
	h.taskOps[taskID] = kind
	return nil
}

func (h *workflowHub) markTaskCancelling(taskID string) {
	h.mu.Lock()
	h.taskCancelling[taskID] = true
	delete(h.schedulePending, taskID)
	h.mu.Unlock()
}

func (h *workflowHub) endTaskOp(taskID string) {
	h.mu.Lock()
	delete(h.taskOps, taskID)
	wasCancelling := h.taskCancelling[taskID]
	delete(h.taskCancelling, taskID)
	needReschedule := !wasCancelling && !h.shuttingDown && h.schedulePending[taskID]
	delete(h.schedulePending, taskID)
	h.mu.Unlock()
	if needReschedule {
		h.spawnTaskGoroutine(taskID, "", "reschedule-after-taskop", func() {
			h.scheduleUnits(taskID)
		})
	}
}

// beginUnitOp 原子认领单元级独占操作，覆盖全部单元写动作并计入 taskWgs/bgWg 在途计数。
func (h *workflowHub) beginUnitOp(taskID, unitID, kind string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cur := h.taskOps[taskID]; cur != "" {
		return fmt.Errorf("任务正在执行 %s，无法操作单元", cur)
	}
	key := taskID + ":" + unitID
	if existing := h.unitOps[key]; existing != "" {
		return fmt.Errorf("单元 %s 正在执行 %s，请等待完成后再操作", unitID, existing)
	}
	h.unitOps[key] = kind
	wg := h.taskWgs[taskID]
	if wg == nil {
		wg = &sync.WaitGroup{}
		h.taskWgs[taskID] = wg
	}
	wg.Add(1)
	h.bgWg.Add(1)
	return nil
}

func (h *workflowHub) endUnitOp(taskID, unitID string) {
	h.mu.Lock()
	key := taskID + ":" + unitID
	_, had := h.unitOps[key]
	if had {
		delete(h.unitOps, key)
	}
	wg := h.taskWgs[taskID]
	h.mu.Unlock()
	if had {
		if wg != nil {
			wg.Done()
		}
		h.bgWg.Done()
	}
}

func (h *workflowHub) startUnitTerminalChat(o ChatStart) (ChatInfo, error) {
	if h.startTerminalFn != nil {
		return h.startTerminalFn(o)
	}
	return h.s.startChat(o)
}

func (h *workflowHub) hasLiveTerminalChat(chatID string) bool {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return false
	}
	if h.startTerminalFn != nil {
		return true
	}
	return h.s != nil && h.s.tmuxHas(chatID)
}

func (h *workflowHub) beginMergeTask(taskID string) error {
	return h.beginTaskOp(taskID, "merge")
}

func (h *workflowHub) endMergeTask(taskID string) {
	h.endTaskOp(taskID)
}

func (h *workflowHub) stopUnitTerminalChat(chatID string) error {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return nil
	}
	if h.stopTerminalFn != nil {
		return h.stopTerminalFn(chatID)
	}
	if h.s == nil || !h.s.tmuxHas(chatID) {
		return nil
	}
	if a, ok := h.s.status.chat(chatID); ok {
		if normAgent(a.Agent) == agentOpencode {
			if err := h.s.interruptOpencode(chatID); err != nil {
				return fmt.Errorf("中断接管终端中的 OpenCode 后台轮次失败，为避免双执行器并发写同一 worktree 已阻止交还: %w", err)
			}
		} else if normAgent(a.Agent) == agentCodex && (a.Status == "running" || a.Status == "waiting") {
			_ = h.s.keys(chatID, "Escape")
			time.Sleep(500 * time.Millisecond)
		}
	}
	if err := h.s.killSession(chatID); err != nil && h.s.tmuxHas(chatID) {
		return fmt.Errorf("停止接管终端会话 %s 失败，为避免双执行器并发写同一 worktree 已阻止交还: %w", chatID, err)
	}
	if h.s.open != nil {
		h.s.open.forget(chatID)
	}
	h.s.tmuxSessions()
	return nil
}

func quiesceTaskRunsLocked(t *WorkflowTask, reason string, now int64) {
	t.ChannelActivity = nil
	t.ChannelStartedAt = nil
	for ch, subs := range t.ChannelSubagents {
		if quiesceSubagentList(subs, now) {
			t.ChannelSubagents[ch] = subs
		}
	}
	t.PMRunID = ""
	t.ArchitectRunID = ""
	for _, r := range t.Runs {
		if r.State == wfRunLaunching || r.State == wfRunRunning {
			r.State = wfRunInterrupted
			r.Error = reason
			r.FinishedAt = now
		}
	}
}

func pauseTaskStateLocked(t *WorkflowTask, reason string, now int64) {
	if t.Status != wfTaskPaused && t.Status != wfTaskPausing {
		t.PausedFromStatus = t.Status
	}
	t.Status = wfTaskPaused
	t.ManualPaused = true
	t.PauseKind = wfPauseManual
	if t.PMStep == wfPMReview {
		t.PMStep = wfPMDone
	}
	t.WaitingReason = reason
	quiesceTaskRunsLocked(t, reason, now)
	if t.Guardian != nil {
		t.Guardian.Active = false
		t.Guardian.Activity = ""
	}
	for _, u := range t.Units {
		if u.Status != wfUnitDone && u.Status != wfUnitCancelled {
			u.Generation++
			u.ActiveRunID = ""
			switch u.Status {
			case wfUnitPreparing, wfUnitCoding, wfUnitTesting, wfUnitReviewing, wfUnitAggregating, wfUnitMerging:
				u.Status = wfUnitPaused
				u.ActiveActor = "none"
			}
		}
	}
	recomputeFeatureStatuses(t)
}

// archiveTask 归档或取消归档任务；归档时保持全部消息/产物/git 分支不变，仅停止接管终端与活跃执行器（活跃任务同时转入 paused）。
func (h *workflowHub) archiveTask(taskID string, archived bool) (*WorkflowTask, error) {
	op := "archive"
	if !archived {
		op = "unarchive"
	}
	if err := h.beginTaskOp(taskID, op); err != nil {
		return nil, err
	}
	defer h.endTaskOp(taskID)

	snap, ok := h.store.get(taskID)
	if !ok {
		return nil, os.ErrNotExist
	}
	if !archived {
		if snap.ArchivedAt == 0 {
			return snap, nil
		}
		updated, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if t.ArchivedAt == 0 {
				return nil
			}
			t.ArchivedAt = 0
			if t.Status == wfTaskPaused && t.WaitingReason == wfArchivePausedReason {
				t.WaitingReason = "已从归档恢复，点击「继续」可继续执行"
			}
			return nil
		})
		if err == nil && updated != nil {
			h.ensureWatchdog()
			h.broadcastTask(updated)
		}
		return updated, err
	}

	if snap.ArchivedAt > 0 {
		return snap, nil
	}
	if snap.Status == wfTaskMerging {
		return nil, errors.New("主线合入正在进行中，禁止归档任务")
	}
	// 先停所有已绑定接管终端（任一失败直接中止，不杀其他正在运行的单元）
	stoppedTerms := map[string]bool{}
	for _, u := range snap.Units {
		if u.TerminalChatID != "" {
			if serr := h.stopUnitTerminalChat(u.TerminalChatID); serr != nil {
				return nil, fmt.Errorf("停止单元 %s 的接管终端失败，已中止归档以保留终端引用: %w", u.ID, serr)
			}
			stoppedTerms[u.TerminalChatID] = true
		}
	}
	h.markTaskCancelling(taskID)
	h.cancelActiveForTask(taskID)
	updated, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if t.ArchivedAt > 0 {
			return nil
		}
		if t.Status == wfTaskMerging {
			return errors.New("主线合入正在进行中，禁止归档任务")
		}
		for _, u := range t.Units {
			if u.TerminalChatID != "" {
				if !stoppedTerms[u.TerminalChatID] {
					return fmt.Errorf("单元 %s 存在未停止的接管终端 %s，请重试归档", u.ID, u.TerminalChatID)
				}
				u.TerminalChatID = ""
				u.HumanTakeover = false
				u.Generation++
			}
		}
		now := time.Now().UnixMilli()
		switch t.Status {
		case wfTaskCompleted, wfTaskCancelled, wfTaskFailed,
			wfTaskAwaitingConfirm, wfTaskAwaitingPlanApproval, wfTaskAwaitingMerge:
			quiesceTaskRunsLocked(t, "任务已归档", now)
		case wfTaskPaused:
			// 已处于暂停态的任务归档后一律标为手动暂停，防止取消归档后被守护者静默拉起
			t.ManualPaused = true
			if t.PauseKind != wfPauseHold {
				t.PauseKind = wfPauseManual
			}
			quiesceTaskRunsLocked(t, "任务已归档", now)
		default:
			pauseTaskStateLocked(t, wfArchivePausedReason, now)
		}
		t.ArchivedAt = now
		return nil
	})
	if err == nil && updated != nil {
		h.broadcastTask(updated)
	}
	return updated, err
}

// deleteTask 原子认领任务级 delete 独占锁；先停所有已绑定接管终端（失败直接中止，不杀正在运行的单元执行器），再排干后台执行器与清理目录。
func (h *workflowHub) deleteTask(ctx context.Context, taskID string, cleanup bool) (string, error) {
	if err := h.beginTaskOp(taskID, "delete"); err != nil {
		return "", err
	}
	defer h.endTaskOp(taskID)

	task, ok := h.store.get(taskID)
	if !ok {
		return "", os.ErrNotExist
	}
	if task.Status == wfTaskMerging {
		return "", errors.New("主线合入正在进行中，禁止删除任务")
	}
	// 先停止所有已绑定的接管终端（在 taskOps="delete" 保护下不会有新终端启动）；任一停止失败立即中止，不中断其他正在编码的单元
	for _, u := range task.Units {
		if u.TerminalChatID != "" {
			if serr := h.stopUnitTerminalChat(u.TerminalChatID); serr != nil {
				return "", fmt.Errorf("停止单元 %s 的接管终端失败，已中止删除以保留终端引用: %w", u.ID, serr)
			}
		}
	}
	// 所有终端停止成功后，正式提交进入 cancelling/deleting 阶段，此时才阻断新会话并排干后台执行器
	h.markTaskCancelling(taskID)
	if !h.cancelAndWaitTask(taskID, 10*time.Second) {
		return "", errors.New("仍有工作流后台执行器未在超时内退出，暂拒绝删除，请稍后重试")
	}
	var cleanupWarn string
	if cleanup && task.ProjectPath != "" {
		if err := h.git.cleanupTaskNamespace(ctx, h.s.cfg.Root, task.ProjectPath, task.Project, task.ShortID); err != nil {
			cleanupWarn = err.Error()
		}
	}
	if err := h.store.delete(taskID); err != nil {
		return cleanupWarn, err
	}
	// 删除落盘成功后才广播删除事件并清理内存态缓存
	h.mu.Lock()
	delete(h.guardianEscSig, taskID)
	delete(h.schedulePending, taskID)
	prefix := taskID + ":"
	for k := range h.guardianCooldown {
		if strings.HasPrefix(k, prefix) {
			delete(h.guardianCooldown, k)
		}
	}
	for k := range h.notifiedKeys {
		if strings.HasPrefix(k, prefix) {
			delete(h.notifiedKeys, k)
		}
	}
	h.mu.Unlock()
	h.ws.broadcast(WorkflowEvent{
		Seq:     h.eventSeq.Add(1),
		TaskID:  taskID,
		Kind:    "task.deleted",
		Payload: map[string]string{"id": taskID},
		At:      time.Now().UnixMilli(),
	})
	return cleanupWarn, nil
}

func (h *workflowHub) sessionLock(key string) *sync.Mutex {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.sessLocks[key]
	if m == nil {
		m = &sync.Mutex{}
		h.sessLocks[key] = m
	}
	return m
}

// acquireChannelTurn 为同一 (taskID, channel) 串行化 turn 执行：排队追问先等当前在途轮次完成，
// 再进入并发槽位申请与 getOrStartSession，防止白名单变化时误关正在运行的会话。
func (h *workflowHub) acquireChannelTurn(ctx context.Context, taskID, channel string) (func(), error) {
	key := taskID + ":" + channel
	h.mu.Lock()
	sem := h.channelTurnSems[key]
	if sem == nil {
		sem = make(chan struct{}, 1)
		h.channelTurnSems[key] = sem
	}
	h.mu.Unlock()

	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-sem }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *workflowHub) taskWG(taskID string) *sync.WaitGroup {
	h.mu.Lock()
	defer h.mu.Unlock()
	wg := h.taskWgs[taskID]
	if wg == nil {
		wg = &sync.WaitGroup{}
		h.taskWgs[taskID] = wg
	}
	return wg
}

func (h *workflowHub) spawnTaskGoroutine(taskID, unitID, label string, fn func()) bool {
	h.mu.Lock()
	if h.shuttingDown || h.taskCancelling[taskID] {
		h.mu.Unlock()
		return false
	}
	wg := h.taskWgs[taskID]
	if wg == nil {
		wg = &sync.WaitGroup{}
		h.taskWgs[taskID] = wg
	}
	wg.Add(1)
	h.bgWg.Add(1)
	h.mu.Unlock()
	go func() {
		defer h.bgWg.Done()
		defer wg.Done()
		defer func() {
			if r := recover(); r != nil {
				log.Printf("workflow panic recovered [%s task=%s unit=%s]: %v", label, taskID, unitID, r)
				if unitID != "" {
					if t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
						u := t.findUnit(unitID)
						if u == nil || u.Status == wfUnitDone || u.Status == wfUnitCancelled {
							return nil
						}
						u.Status = wfUnitRunnerError
						u.ActiveActor = "human"
						u.LastError = fmt.Sprintf("内部异常已恢复 (%s): %v", label, r)
						u.WaitingReason = u.LastError
						recomputeFeatureStatuses(t)
						return nil
					}); err == nil && t != nil {
						h.broadcastTask(t)
					}
				} else {
					if t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
						if t.Status == wfTaskCompleted || t.Status == wfTaskCancelled {
							return nil
						}
						t.LastError = fmt.Sprintf("内部异常已恢复 (%s): %v", label, r)
						t.WaitingReason = t.LastError
						if t.Status != wfTaskAwaitingConfirm && t.Status != wfTaskAwaitingPlanApproval && t.Status != wfTaskAwaitingMerge {
							if t.PausedFromStatus == "" {
								t.PausedFromStatus = t.Status
							}
							t.Status = wfTaskPaused
							t.ManualPaused = false
							t.PauseKind = wfPauseAbnormal
						}
						return nil
					}); err == nil && t != nil {
						h.broadcastTask(t)
					}
				}
			}
		}()
		fn()
	}()
	return true
}

// recoverOnStart 服务重启后幂等对账：
// 1. 正在运行的无头审查/测试/准备阶段标记中断，保留可恢复的 NativeSessionID；
// 2. 正在运行的交互式管道子进程（随 rcweb 重启退出）标记中断，保留 PMSessionID/ArchitectSessionID/DevSessionID 供 --resume 续接；
// 3. 对仍处于 executing 且存在待调度单元（或全部完成待集成）的任务补触发 scheduleUnits。
func (h *workflowHub) recoverOnStart() {
	var toSchedule []string
	var restartGuardian []string
	var toContinuePM []string
	hasActiveTask := false
	for _, t := range h.store.allTasks() {
		changed := false
		interrupted := false
		// 从历史 Run 回填会话 ID，确保重启后仍可 --resume
		if t.PMSessionID == "" && t.PMRunID != "" {
			if r := t.findRun(t.PMRunID); r != nil && r.NativeSessionID != "" {
				t.PMSessionID = r.NativeSessionID
				changed = true
			}
		}
		if t.ArchitectSessionID == "" && t.ArchitectRunID != "" {
			if r := t.findRun(t.ArchitectRunID); r != nil && r.NativeSessionID != "" {
				t.ArchitectSessionID = r.NativeSessionID
				changed = true
			}
		}
		for _, r := range t.Runs {
			if r.State == wfRunLaunching || r.State == wfRunRunning {
				r.State = wfRunInterrupted
				r.Error = "服务重启中断，可恢复续跑"
				r.FinishedAt = time.Now().UnixMilli()
				changed = true
			}
		}
		if len(t.Permissions) > 0 {
			t.Permissions = nil
			changed = true
		}
		if len(t.ChannelActivity) > 0 {
			t.ChannelActivity = nil
			changed = true
		}
		if len(t.ChannelStartedAt) > 0 {
			t.ChannelStartedAt = nil
			changed = true
		}
		if t.Guardian != nil && (t.Guardian.Active || t.Guardian.Activity != "") {
			t.Guardian.Active = false
			t.Guardian.Activity = ""
			changed = true
		}
		now := time.Now().UnixMilli()
		for ch, subs := range t.ChannelSubagents {
			if quiesceSubagentList(subs, now) {
				t.ChannelSubagents[ch] = subs
				changed = true
			}
		}
		for _, u := range t.Units {
			switch u.Status {
			case wfUnitPreparing, wfUnitCoding, wfUnitTesting, wfUnitReviewing, wfUnitAggregating, wfUnitMerging:
				u.WaitingReason = "rcweb 重启中断了上一个执行阶段，点击「重试」可安全续跑"
				if u.Status == wfUnitReviewing && u.CandidateSHA != "" {
					// 审查阶段被打断时候选提交已锁定：标记为审查失败，重试直接对原候选重跑审查，不让程序员白白重编码一轮
					u.FailedPhase = "reviewing"
					u.WaitingReason = "rcweb 重启中断了审查阶段，点击「重试」将直接对原候选提交重跑审查"
				}
				u.Status = wfUnitWaitingHuman
				u.ActiveActor = "human"
				u.ActiveRunID = ""
				changed = true
				interrupted = true
			}
		}
		if t.PMRunID != "" {
			t.PMRunID = ""
			changed = true
		}
		if t.ArchitectRunID != "" {
			t.ArchitectRunID = ""
			changed = true
		}
		switch t.Status {
		case wfTaskPlanning, wfTaskDeltaPlanning, wfTaskIntegrating, wfTaskFinalReview:
			t.PausedFromStatus = t.Status
			t.Status = wfTaskPaused
			t.ManualPaused = false
			t.PauseKind = wfPauseAbnormal
			if t.PMStep == wfPMReview {
				t.PMStep = wfPMDone
			}
			t.WaitingReason = "rcweb 重启中断了当前阶段，点击「恢复」可继续执行"
			changed = true
			interrupted = true
		case wfTaskMerging:
			t.Status = wfTaskAwaitingMerge
			t.WaitingReason = "rcweb 重启中断了主线合并操作，请重新确认合并"
			changed = true
		case wfTaskIntake:
			// 首轮还没有任何规格，不能当成待确认；保持 intake，稍后续接原会话做完
			if t.ArchivedAt == 0 {
				toContinuePM = append(toContinuePM, t.ID)
			}
		}
		if changed {
			_, _ = h.store.put(t)
		}
		h.adoptPlanFromHistory(t.ID)
		if t.ArchivedAt == 0 && !isTerminalWorkflowStatus(t.Status) {
			hasActiveTask = true
		}
		if t.Status == wfTaskExecuting && t.ArchivedAt == 0 {
			toSchedule = append(toSchedule, t.ID)
		}
		if interrupted && t.ArchivedAt == 0 && !t.ManualPaused && h.guardianAutoHandlesEvent(t) {
			restartGuardian = append(restartGuardian, t.ID)
		}
	}
	if hasActiveTask {
		h.ensureWatchdog()
	}
	for _, tid := range toSchedule {
		id := tid
		h.spawnTaskGoroutine(id, "", "recover-schedule", func() {
			h.scheduleUnits(id)
		})
	}
	for _, tid := range toContinuePM {
		h.continuePMIntake(tid)
	}
	for _, tid := range restartGuardian {
		h.triggerGuardianHook(tid, "hook:restart_interrupted", "task", guardianSignal{
			Kind:    "restart_interrupted",
			Target:  "task",
			Summary: "rcweb 服务重启中断了该编排任务或其中正在执行的单元，请判断是否自动恢复续跑",
			SigKey:  "restart:" + tid,
		})
	}
}

func (h *workflowHub) shutdown() {
	h.stopWatchdog()
	h.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(h.taskRoots)+len(h.unitActive))
	for _, root := range h.taskRoots {
		cancels = append(cancels, root.cancel)
	}
	for _, uh := range h.unitActive {
		cancels = append(cancels, uh.cancel)
	}
	sessions := make([]StreamSession, 0, len(h.sessions))
	for _, sess := range h.sessions {
		sessions = append(sessions, sess)
	}
	perms := make([]func(bool, bool, string), 0, len(h.perms))
	for id, pe := range h.perms {
		if pe.resolve != nil {
			perms = append(perms, pe.resolve)
		}
		delete(h.perms, id)
	}
	h.taskRoots = map[string]*wfTaskRoot{}
	h.unitActive = map[string]*wfUnitHandle{}
	h.sessions = map[string]StreamSession{}
	h.sessionMeta = map[string]wfSessionMeta{}
	h.mu.Unlock()

	for _, fn := range perms {
		fn(false, false, "server shutdown")
	}
	for _, fn := range cancels {
		fn()
	}
	for _, sess := range sessions {
		_ = sess.Close()
	}
	done := make(chan struct{})
	go func() {
		h.bgWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
	}
}

func (h *workflowHub) emit(taskID, kind, channel string, payload any) {
	ev := WorkflowEvent{
		Seq:     h.eventSeq.Add(1),
		TaskID:  taskID,
		Kind:    kind,
		Channel: channel,
		Payload: payload,
		At:      time.Now().UnixMilli(),
	}
	h.store.appendEvent(ev)
	h.ws.broadcast(ev)
}

func (h *workflowHub) broadcastTask(t *WorkflowTask) {
	if t == nil {
		return
	}
	h.emit(t.ID, "task.updated", "", map[string]any{
		"task":    t,
		"summary": t.summary(),
	})
}

func (h *workflowHub) broadcastSummary(taskID string) {
	if t, ok := h.store.get(taskID); ok && t != nil {
		h.ws.broadcast(WorkflowEvent{
			Seq:     h.eventSeq.Add(1),
			TaskID:  t.ID,
			Kind:    "task.updated",
			Payload: map[string]any{"summary": t.summary()},
			At:      time.Now().UnixMilli(),
		})
	}
}

func (h *workflowHub) appendMsg(taskID, channel string, msg WorkflowMsg) {
	err := h.store.updateMessages(taskID, true, func(t *WorkflowTask) {
		if t.Messages == nil {
			t.Messages = map[string][]WorkflowMsg{}
		}
		list := t.Messages[channel]
		// 保留最近 400 条，防止 state.json 无限膨胀
		if len(list) >= 400 {
			list = list[len(list)-399:]
		}
		t.Messages[channel] = append(list, msg)
	})
	if err == nil {
		h.emit(taskID, "msg.append", channel, msg)
		if msg.Role == "assistant" && !msg.Streaming && strings.TrimSpace(msg.Text) != "" {
			h.broadcastSummary(taskID)
		}
	}
}

func (h *workflowHub) appendMsgDelta(taskID, channel, msgID, delta string) {
	err := h.store.updateMessages(taskID, false, func(t *WorkflowTask) {
		list := t.Messages[channel]
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].ID == msgID {
				list[i].Text += delta
				t.UpdatedAt = time.Now().UnixMilli()
				return
			}
		}
	})
	if err == nil {
		h.emit(taskID, "msg.delta", channel, map[string]string{"id": msgID, "delta": delta})
	}
}

func (h *workflowHub) markMsgDone(taskID, channel, msgID string) {
	err := h.store.updateMessages(taskID, true, func(t *WorkflowTask) {
		list := t.Messages[channel]
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].ID == msgID {
				list[i].Streaming = false
				return
			}
		}
	})
	if err == nil {
		h.emit(taskID, "msg.done", channel, map[string]string{"id": msgID})
		h.broadcastSummary(taskID)
	}
}

// ============================================================================
// 任务创建与 PM 沟通
// ============================================================================

type CreateWorkflowReq struct {
	Project    string                `json:"project"`
	Title      string                `json:"title,omitempty"`
	Prompt     string                `json:"prompt"`
	Tier       string                `json:"tier,omitempty"`
	RoleConfig *WorkflowPresetConfig `json:"roleConfig,omitempty"`
	Guardian   *GuardianConfig       `json:"guardian,omitempty"`
}

func (h *workflowHub) createTask(ctx context.Context, req CreateWorkflowReq) (*WorkflowTask, error) {
	req.Project = strings.TrimSpace(req.Project)
	req.Prompt = strings.TrimSpace(req.Prompt)
	if req.Project == "" {
		return nil, errors.New("必须选择项目")
	}
	if req.Prompt == "" {
		return nil, errors.New("需求描述不能为空")
	}
	projPath, ok := h.s.projectPath(req.Project)
	if !ok {
		return nil, errors.New("没有这个项目")
	}
	repoRoot, baseBranch, baseSHA, err := h.git.ensureGitRepoWithCommit(ctx, h.s.cfg.Root, projPath)
	if err != nil {
		return nil, err
	}

	cfg := h.s.workflowPreset(req.Project)
	if req.RoleConfig != nil {
		cfg = *req.RoleConfig
	}
	if req.Guardian != nil {
		g := req.Guardian.clone()
		cfg.Guardian = &g
	}
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	tier := req.Tier
	if tier == "" {
		tier = wfTierAuto
	}
	shortID := randHexStr(6)
	now := time.Now().UnixMilli()
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = oneLine(req.Prompt, 48)
	}
	taskID := fmt.Sprintf("wf-%s-%s", time.Now().Format("20060102"), shortID)
	pmTok := h.allocChannelActivity(taskID, "pm")
	task := &WorkflowTask{
		ID:             taskID,
		ShortID:        shortID,
		Project:        req.Project,
		ProjectPath:    repoRoot,
		Title:          title,
		RawPrompt:      req.Prompt,
		Tier:           tier,
		Status:         wfTaskIntake,
		BaseBranch:     baseBranch,
		BaseSHA:        baseSHA,
		CurrentBaseSHA: baseSHA,
		PMStep:         wfPMClarify,
		ArchitectStep:  wfArchPending,
		RoleConfig:     cfg,
		Features:       []*WorkflowFeature{},
		Units:          []*WorkflowUnit{},
		Runs:           []*WorkflowRun{},
		Artifacts:      []*WorkflowArtifact{},
		Messages: map[string][]WorkflowMsg{
			"pm": {{
				ID:     "m-" + randHexStr(8),
				Role:   "user",
				Author: "你",
				Text:   req.Prompt,
				At:     now,
			}},
		},
		ChannelActivity: map[string]string{
			"pm": "正在启动产品经理…",
		},
		ChannelStartedAt: map[string]int64{
			"pm": now,
		},
		Guardian: func() *WorkflowGuardianState {
			g := cfg.guardianConfig()
			if !g.Enabled {
				return nil
			}
			st := &WorkflowGuardianState{}
			if g.intervalMinutesValue() > 0 {
				iv := time.Duration(g.intervalMinutesValue()) * time.Minute
				if h.guardianTimerOverride > 0 {
					iv = h.guardianTimerOverride
				}
				st.NextCheckAt = time.Now().Add(iv).UnixMilli()
			}
			return st
		}(),
		CreatedAt: now,
		UpdatedAt: now,
	}
	saved, err := h.store.put(task)
	if err != nil {
		h.dropChannelActivityToken(taskID, "pm", pmTok)
		return nil, err
	}
	h.ensureWatchdog()
	h.broadcastTask(saved)

	// 同步登记初始 PM turn 后再异步启动，消除登记窗口
	rootCtx := h.taskContext(saved.ID)
	pmCtx, pmTurn, finishPM := h.registerChannelTurn(saved.ID, "pm", "pm", pmTok, rootCtx)
	if !h.spawnTaskGoroutine(saved.ID, "", "pm-initial", func() {
		defer finishPM()
		h.runPMTurnRegistered(pmCtx, pmTurn, saved.ID, buildPMInitialPrompt(saved.Project, saved.RawPrompt), true, pmTok)
	}) {
		h.clearChannelActivity(saved.ID, "pm", pmTok)
		finishPM()
	}
	return saved, nil
}

func (h *workflowHub) taskContext(taskID string) context.Context {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.taskCancelling[taskID] {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	if root := h.taskRoots[taskID]; root != nil && root.ctx.Err() == nil {
		return root.ctx
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.taskRoots[taskID] = &wfTaskRoot{ctx: ctx, cancel: cancel}
	return ctx
}

func (h *workflowHub) effectiveAgyExtraAllow(taskID string, fallback *WorkflowTask) []string {
	var perm []string
	if h.s != nil {
		perm = h.s.workflowAgyAllowCommands()
	}
	var temp []string
	if fresh, ok := h.store.get(taskID); ok && fresh != nil {
		temp = fresh.TempAgyAllowCommands
	} else if fallback != nil {
		temp = fallback.TempAgyAllowCommands
	}
	return mergeAgyAllowRules(perm, temp)
}

// effectiveAgyExtraAllowForMode 严格隔离沙箱边界：全局只读白名单与任务级 plan 临时放行仅应用于 --mode plan --sandbox，
// 绝不静默注入无沙箱的 accept-edits / auto 开发会话。
func (h *workflowHub) effectiveAgyExtraAllowForMode(taskID string, fallback *WorkflowTask, permMode string) []string {
	if permMode != "plan" {
		return nil
	}
	return h.effectiveAgyExtraAllow(taskID, fallback)
}

func normalizeSessionPermMode(agent, mode string) string {
	norm, err := normalizeWorkflowPermissionMode(agent, mode, false)
	if err == nil {
		return norm
	}
	return strings.TrimSpace(mode)
}

func (h *workflowHub) getOrStartSession(ctx context.Context, task *WorkflowTask, channel, role, unitID, workDir, resumeID string, ep RoleEndpoint) (StreamSession, *WorkflowRun, error) {
	key := task.ID + ":" + channel
	slock := h.sessionLock(key)
	slock.Lock()
	defer slock.Unlock()

	wantAgent := normAgent(ep.Agent)
	wantPerm := normalizeSessionPermMode(wantAgent, ep.PermissionMode)
	ep.PermissionMode = wantPerm
	isAgyPlan := wantAgent == agentAgy && wantPerm == "plan"
	desiredAgyAllow := h.effectiveAgyExtraAllowForMode(task.ID, task, wantPerm)

	h.mu.Lock()
	existing := h.sessions[key]
	meta, hasMeta := h.sessionMeta[key]
	h.mu.Unlock()
	// 防止跨 CLI 切换（例如 claude -> agy）时把旧 CLI 的 sessionID 传给新 CLI 的 --resume，
	// 无论旧会话当前是否仍在运行，都按运行态 meta 与持久化 Runs 校验归属 agent。
	if resumeID != "" {
		if existing != nil && hasMeta && meta.agent != wantAgent {
			resumeID = ""
		} else {
			var runs []*WorkflowRun
			if fresh, ok := h.store.get(task.ID); ok && fresh != nil {
				runs = fresh.Runs
			} else if task != nil {
				runs = task.Runs
			}
			for i := len(runs) - 1; i >= 0; i-- {
				r := runs[i]
				if r.NativeSessionID == resumeID && r.Agent != "" {
					if normAgent(r.Agent) != wantAgent {
						resumeID = ""
					}
					break
				}
			}
		}
	}
	if existing != nil {
		modeOK := !hasMeta || (meta.agent == wantAgent && meta.permMode == wantPerm)
		allowOK := true
		if modeOK && isAgyPlan {
			if ac, ok := existing.(agyAllowChecker); ok && !ac.ExtraAllowMatches(desiredAgyAllow) {
				allowOK = false
			}
		}
		if existing.Alive() && (workDir == "" || existing.WorkDir() == workDir) && modeOK && allowOK {
			var run *WorkflowRun
			if fresh, ok := h.store.get(task.ID); ok {
				for i := len(fresh.Runs) - 1; i >= 0; i-- {
					r := fresh.Runs[i]
					if r.Role == role && r.UnitID == unitID && r.State == wfRunRunning {
						run = r
						break
					}
				}
			}
			return existing, run, nil
		}
		// 仅在同 CLI 重建（权限模式或白名单变更）时沿用原 sessionID 续接，避免跨 CLI 复用 sessionID
		if (!modeOK || !allowOK) && (!hasMeta || meta.agent == wantAgent) && resumeID == "" && existing.SessionID() != "" {
			resumeID = existing.SessionID()
		}
		// 已死亡、工作目录变化、权限模式切换或 AGY 白名单更新：驱逐旧会话再按最新配置重建
		h.closeSession(task.ID, channel)
	}

	runID := "run-" + randHexStr(8)
	nonce := randHexStr(10)
	transport := "stream-json"
	switch normAgent(ep.Agent) {
	case agentCodex:
		transport = "codex-app-server"
	case agentOmp:
		transport = "omp-rpc"
	case agentOpencode:
		transport = "opencode-json"
	}
	run := &WorkflowRun{
		ID:              runID,
		TaskID:          task.ID,
		UnitID:          unitID,
		Role:            role,
		Generation:      1,
		Nonce:           nonce,
		Agent:           normAgent(ep.Agent),
		Transport:       transport,
		NativeSessionID: resumeID,
		WorkDir:         workDir,
		RequestedCfg:    ep,
		State:           wfRunLaunching,
		StartedAt:       time.Now().UnixMilli(),
	}
	if u := task.findUnit(unitID); u != nil {
		run.Attempt = u.Attempt
		run.Round = u.CurrentRound
		run.Generation = u.Generation
	}
	if _, err := h.store.update(task.ID, 0, func(t *WorkflowTask) error {
		t.Runs = append(t.Runs, run)
		switch role {
		case wfRolePM:
			t.PMRunID = run.ID
		case wfRoleArchitect:
			t.ArchitectRunID = run.ID
		case wfRoleDeveloper:
			if u := t.findUnit(unitID); u != nil {
				u.ActiveRunID = run.ID
			}
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}

	var lastActMu sync.Mutex
	var lastActVal string
	cb := StreamCallbacks{
		OnSessionID: func(sid string) {
			_, _ = h.store.update(task.ID, 0, func(t *WorkflowTask) error {
				if r := t.findRun(runID); r != nil {
					r.NativeSessionID = sid
				}
				switch role {
				case wfRolePM:
					t.PMSessionID = sid
				case wfRoleArchitect:
					t.ArchitectSessionID = sid
				case wfRoleDeveloper:
					if u := t.findUnit(unitID); u != nil {
						u.DevSessionID = sid
					}
				}
				return nil
			})
		},
		OnMsg: func(msg WorkflowMsg) {
			msg.Author = roleDisplayName(role)
			if msg.Role == "tool" {
				h.touchChannelLive(task.ID, channel, msg.ToolName, msg.Text)
			} else {
				h.touchChannelLive(task.ID, channel, "", "")
			}
			h.appendMsg(task.ID, channel, msg)
		},
		OnDelta: func(msgID, delta string) {
			h.touchChannelLive(task.ID, channel, "", "")
			h.appendMsgDelta(task.ID, channel, msgID, delta)
		},
		OnMsgDone: func(msgID string) {
			h.touchChannelLive(task.ID, channel, "", "")
			h.markMsgDone(task.ID, channel, msgID)
		},
		OnActivity: func(act string) {
			h.touchChannelLive(task.ID, channel, "", "")
			lastActMu.Lock()
			if act == lastActVal {
				lastActMu.Unlock()
				return
			}
			lastActVal = act
			lastActMu.Unlock()
			tok := h.currentChannelToken(task.ID, channel)
			if unitID == "" && tok == 0 {
				return
			}
			var changed bool
			if t, err := h.store.update(task.ID, 0, func(t *WorkflowTask) error {
				if unitID != "" {
					if u := t.findUnit(unitID); u != nil && u.Activity != act {
						u.Activity = act
						changed = true
					}
				}
				if tok != 0 && h.currentChannelToken(task.ID, channel) == tok {
					if t.ChannelActivity == nil || t.ChannelActivity[channel] != act {
						if t.ChannelActivity == nil {
							t.ChannelActivity = map[string]string{}
						}
						t.ChannelActivity[channel] = act
						changed = true
					}
				}
				return nil
			}); err == nil && changed && t != nil {
				h.broadcastTask(t)
			}
		},
		OnSubagents: func(subs []WorkflowSubagent) {
			if unitID != "" {
				var changed bool
				if t, err := h.store.update(task.ID, 0, func(t *WorkflowTask) error {
					if u := t.findUnit(unitID); u != nil && (u.ActiveRunID == "" || u.ActiveRunID == runID) {
						u.NativeSubagents = subs
						changed = true
					}
					return nil
				}); err == nil && changed && t != nil {
					h.broadcastTask(t)
				}
				return
			}
			if h.currentChannelToken(task.ID, channel) == 0 {
				return
			}
			var changed bool
			if t, err := h.store.update(task.ID, 0, func(t *WorkflowTask) error {
				if (channel == "pm" && t.PMRunID != "" && t.PMRunID != runID) ||
					(channel == "architect" && t.ArchitectRunID != "" && t.ArchitectRunID != runID) {
					return nil
				}
				if h.currentChannelToken(task.ID, channel) == 0 {
					return nil
				}
				if t.ChannelSubagents == nil {
					t.ChannelSubagents = map[string][]WorkflowSubagent{}
				}
				t.ChannelSubagents[channel] = subs
				changed = true
				return nil
			}); err == nil && changed && t != nil {
				h.broadcastTask(t)
			}
		},
		OnPermission: func(req WorkflowPermissionReq, respond func(allow bool, permanent bool, note string)) {
			h.mu.Lock()
			if h.taskCancelling[task.ID] {
				h.mu.Unlock()
				respond(false, false, "task deleting")
				return
			}
			h.perms[req.ID] = wfPermEntry{
				taskID:       task.ID,
				unitID:       unitID,
				channel:      channel,
				agent:        req.Agent,
				allowRules:   append([]string(nil), req.AllowRules...),
				canPermanent: req.CanPermanent,
				planMode:     ep.PermissionMode == "plan",
				resolve:      respond,
			}
			h.mu.Unlock()
			if t, err := h.store.update(task.ID, 0, func(t *WorkflowTask) error {
				t.Permissions = append(t.Permissions, &req)
				waitText := "等待权限审批: " + req.Tool
				if len(req.AllowRules) > 0 {
					waitText = "等待权限审批: " + strings.Join(req.AllowRules, ", ")
				}
				if unitID != "" {
					if u := t.findUnit(unitID); u != nil {
						u.Activity = waitText
					}
				} else {
					if t.ChannelActivity == nil {
						t.ChannelActivity = map[string]string{}
					}
					t.ChannelActivity[channel] = waitText
				}
				return nil
			}); err == nil && t != nil {
				h.emit(task.ID, "permission.opened", channel, req)
				h.broadcastTask(t)
				h.notifyWorkflow(t, "waiting", unitID, fmt.Sprintf("编排任务等你批准 %s · %s", req.Tool, t.Title), req.Summary, "perm:"+req.ID)
			} else {
				h.mu.Lock()
				delete(h.perms, req.ID)
				h.mu.Unlock()
				respond(false, false, "task unavailable")
			}
		},
	}

	// 启动流式子进程前检查上下文、删除/控制状态与单元终端接管归属，绝不在已转入终端或取消后新建原生流
	if err := h.verifyStreamStartAllowed(ctx, task.ID, unitID, role); err != nil {
		return nil, run, err
	}

	// closeSession 等待旧进程退出期间全局/临时白名单可能已变更，启动前重新读取最新权威快照
	desiredAgyAllow = h.effectiveAgyExtraAllowForMode(task.ID, task, wantPerm)
	var refreshAgyAllow func() []string
	if isAgyPlan {
		taskIDCopy := task.ID
		refreshAgyAllow = func() []string {
			return h.effectiveAgyExtraAllow(taskIDCopy, nil)
		}
	}
	sess, err := h.factory.StartStream(ctx, StreamStartOpts{
		TaskID:               task.ID,
		UnitID:               unitID,
		RunID:                runID,
		Role:                 role,
		WorkDir:              workDir,
		ResumeID:             resumeID,
		Endpoint:             ep,
		AgyExtraAllow:        desiredAgyAllow,
		AgyRefreshExtraAllow: refreshAgyAllow,
		CB:                   cb,
	})
	if err != nil {
		if t, uerr := h.store.update(task.ID, 0, func(t *WorkflowTask) error {
			if r := t.findRun(runID); r != nil {
				r.State = wfRunError
				r.Error = err.Error()
				r.FinishedAt = time.Now().UnixMilli()
			}
			return nil
		}); uerr == nil && t != nil {
			h.broadcastTask(t)
		}
		return nil, run, err
	}

	h.mu.Lock()
	cancelling := h.taskCancelling[task.ID]
	uop := ""
	if unitID != "" {
		uop = h.unitOps[task.ID+":"+unitID]
	}
	if cancelling || (role == wfRoleDeveloper && uop != "") || ctx.Err() != nil {
		h.mu.Unlock()
		_ = sess.Close()
		return nil, run, errors.New("任务或单元状态已变更，终止新会话注册")
	}
	h.sessions[key] = sess
	h.sessionMeta[key] = wfSessionMeta{agent: wantAgent, permMode: wantPerm}
	h.mu.Unlock()

	_, _ = h.store.update(task.ID, 0, func(t *WorkflowTask) error {
		if r := t.findRun(runID); r != nil {
			r.State = wfRunRunning
			if sid := sess.SessionID(); sid != "" {
				r.NativeSessionID = sid
				switch role {
				case wfRolePM:
					t.PMSessionID = sid
				case wfRoleArchitect:
					t.ArchitectSessionID = sid
				case wfRoleDeveloper:
					if u := t.findUnit(unitID); u != nil {
						u.DevSessionID = sid
					}
				}
			}
		}
		return nil
	})
	return sess, run, nil
}

func (h *workflowHub) clearPermsLocked(match func(wfPermEntry) bool, reason string) (resolvers []func(bool, bool, string), removedIDs map[string]bool) {
	removedIDs = map[string]bool{}
	for id, pe := range h.perms {
		if match(pe) {
			if pe.resolve != nil {
				resolvers = append(resolvers, pe.resolve)
			}
			removedIDs[id] = true
			delete(h.perms, id)
		}
	}
	return resolvers, removedIDs
}

func (h *workflowHub) pruneTaskPerms(taskID string, removedIDs map[string]bool) {
	if len(removedIDs) == 0 {
		return
	}
	if t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		out := t.Permissions[:0]
		for _, p := range t.Permissions {
			if !removedIDs[p.ID] {
				out = append(out, p)
			}
		}
		t.Permissions = out
		return nil
	}); err == nil && t != nil {
		h.broadcastTask(t)
	}
}

func (h *workflowHub) closeSession(taskID, channel string) {
	h.closeSessionIfSame(taskID, channel, nil)
}

// closeSessionIfSame 当 expected != nil 时仅在频道当前登记会话与 expected 同一实例时移除并清理，
// 防止迟到退出的旧 turn 误关同频道刚建立的新会话。
func (h *workflowHub) closeSessionIfSame(taskID, channel string, expected StreamSession) {
	key := taskID + ":" + channel
	h.mu.Lock()
	sess := h.sessions[key]
	if expected != nil && sess != expected {
		h.mu.Unlock()
		_ = expected.Close()
		return
	}
	delete(h.sessions, key)
	delete(h.sessionMeta, key)
	resolvers, removedIDs := h.clearPermsLocked(func(pe wfPermEntry) bool {
		return pe.taskID == taskID && pe.channel == channel
	}, "session closed")
	h.mu.Unlock()
	for _, fn := range resolvers {
		fn(false, false, "session closed")
	}
	if sess != nil {
		_ = sess.Close()
	} else if expected != nil {
		_ = expected.Close()
	}
	h.pruneTaskPerms(taskID, removedIDs)
	// 将该频道已结束的 running Run 正常归档为 done，并收敛残留运行中的原生子代理
	var subChanged bool
	if t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		now := time.Now().UnixMilli()
		for _, r := range t.Runs {
			if r.State != wfRunRunning && r.State != wfRunLaunching {
				continue
			}
			match := (channel == "pm" && r.Role == wfRolePM) ||
				(channel == "architect" && r.Role == wfRoleArchitect) ||
				(r.UnitID != "" && r.UnitID == channel)
			if match {
				r.State = wfRunDone
				r.FinishedAt = now
			}
		}
		if channel == "pm" || channel == "architect" {
			if subs, ok := t.ChannelSubagents[channel]; ok && quiesceSubagentList(subs, now) {
				t.ChannelSubagents[channel] = subs
				subChanged = true
			}
		} else if u := t.findUnit(channel); u != nil && quiesceSubagentList(u.NativeSubagents, now) {
			subChanged = true
		}
		return nil
	}); err == nil && subChanged && t != nil {
		h.broadcastTask(t)
	}
}

// verifyStreamStartAllowed 在拉起/注册原生流会话前校验上下文、已提交取消阶段、单元互斥操作与终端归属。
func (h *workflowHub) verifyStreamStartAllowed(ctx context.Context, taskID, unitID, role string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	h.mu.Lock()
	cancelling := h.taskCancelling[taskID]
	uop := ""
	if unitID != "" {
		uop = h.unitOps[taskID+":"+unitID]
	}
	h.mu.Unlock()
	if cancelling {
		return errors.New("任务正在取消或删除，禁止启动新会话")
	}
	if role == wfRoleDeveloper && unitID != "" {
		if uop != "" {
			return fmt.Errorf("单元 %s 正在执行 %s，禁止启动原生流会话", unitID, uop)
		}
		fresh, ok := h.store.get(taskID)
		if !ok {
			return os.ErrNotExist
		}
		fu := fresh.findUnit(unitID)
		if fu == nil {
			return os.ErrNotExist
		}
		if strings.TrimSpace(fu.TerminalChatID) != "" {
			return fmt.Errorf("单元 %s 正由 tmux 终端（%s）接管，禁止启动原生流会话", unitID, fu.TerminalChatID)
		}
	}
	return nil
}

// sendTurnManaged 统一管理并发槽位、单轮超时看门狗、断链驱逐与 --resume 秒退自动回退重开新会话。
func (h *workflowHub) sendTurnManaged(ctx context.Context, task *WorkflowTask, channel, role, unitID, workDir, resumeID string, ep RoleEndpoint, prompt string) (StreamTurnResult, error) {
	return h.sendTurnManagedWithPromptFn(ctx, task, channel, role, unitID, workDir, resumeID, ep, func(bool) string {
		return prompt
	})
}

// sendTurnManagedWithPromptFn 允许按底层会话是否真正成功复用（含 Codex thread/resume 回退 thread/start）动态构造提示词，
// 防止回退空白新会话时只收到精简引导语而丢失完整规格或 JSON Schema。
func (h *workflowHub) sendTurnManagedWithPromptFn(ctx context.Context, task *WorkflowTask, channel, role, unitID, workDir, resumeID string, ep RoleEndpoint, promptForSession func(resumed bool) string) (StreamTurnResult, error) {
	if h.currentChannelToken(task.ID, channel) == 0 {
		ownTok := h.beginChannelActivity(task.ID, channel, "排队等待执行…")
		defer h.clearChannelActivity(task.ID, channel, ownTok)
	}
	releaseChannelTurn, err := h.acquireChannelTurn(ctx, task.ID, channel)
	if err != nil {
		return StreamTurnResult{IsError: true, Error: err.Error()}, err
	}
	defer releaseChannelTurn()
	if err := h.slots.acquire(ctx, task.RoleConfig.MaxConcurrentAgents); err != nil {
		return StreamTurnResult{IsError: true, Error: err.Error()}, err
	}
	defer h.slots.release()
	if err := h.verifyStreamStartAllowed(ctx, task.ID, unitID, role); err != nil {
		return StreamTurnResult{IsError: true, Error: err.Error()}, err
	}

	tryOnce := func(rid string, continueOnResume string) (StreamTurnResult, bool, error) {
		h.setChannelActivityIfActive(task.ID, channel, "正在启动代理…")
		sess, _, err := h.getOrStartSession(ctx, task, channel, role, unitID, workDir, rid, ep)
		if err != nil {
			return StreamTurnResult{IsError: true, Error: err.Error()}, false, err
		}
		actualResumed := rid != "" && sess.SessionID() == rid
		// 仅在底层会话确实恢复了原 session 时才发精简续接语；若回退到了空白新会话，始终走 promptForSession(false) 携带完整规格/Schema/完成令牌
		var prompt string
		if actualResumed && continueOnResume != "" {
			prompt = continueOnResume
		} else {
			prompt = promptForSession(actualResumed)
		}
		h.setChannelActivityIfActive(task.ID, channel, "正在思考与分析…")
		h.beginChannelLive(task.ID, channel, role, unitID)
		turnCtx, cancel, timedOut := h.withActiveTurnTimeout(ctx, task.ID, channel, h.turnTimeout(), h.turnHardCap())
		defer cancel()
		defer h.endChannelLive(task.ID, channel)
		res, err := sess.SendTurn(turnCtx, prompt)
		if timedOut.Load() && ctx.Err() == nil {
			err = fmt.Errorf("本轮执行超时（%s）", timedOut.Reason())
			res.IsError = true
			res.Error = err.Error()
		}
		alive := sess.Alive()
		if err != nil || ctx.Err() != nil || !alive {
			h.closeSessionIfSame(task.ID, channel, sess)
		}
		return res, alive, err
	}

	res, alive, err := tryOnce(resumeID, "")
	// --resume 启动后因旧会话失效/工作目录变更而秒退时，清空旧 sessionID 并自动回退重开新会话重试一次
	if err != nil && resumeID != "" && ctx.Err() == nil && !alive && strings.TrimSpace(res.Text) == "" {
		_, _ = h.store.update(task.ID, 0, func(t *WorkflowTask) error {
			switch role {
			case wfRolePM:
				t.PMSessionID = ""
			case wfRoleArchitect:
				t.ArchitectSessionID = ""
			case wfRoleDeveloper:
				if u := t.findUnit(unitID); u != nil {
					u.DevSessionID = ""
				}
			}
			return nil
		})
		resumeID = ""
		res, alive, err = tryOnce("", "")
	}

	// L1 确定性瞬时故障退避重试（网络断流 / 上游满载 / 5xx），最多自动续接 2 次，避免偶发抖动直接打停流程
	for retryTry := 1; retryTry <= 2 && ctx.Err() == nil; retryTry++ {
		errText := res.Error
		if err != nil && errText == "" {
			errText = err.Error()
		}
		if err == nil && !res.IsError {
			break
		}
		what, okRetry := workflowTransientRetryable(ep.Agent, errText)
		if !okRetry {
			break
		}
		wait := h.retryBackoff(retryTry)
		h.setChannelActivityIfActive(task.ID, channel, fmt.Sprintf("%s，%s后自动重试（%d/2）…", what, formatCompactDuration(wait), retryTry))
		if serr := workflowSleepCtx(ctx, wait); serr != nil {
			return StreamTurnResult{SessionID: res.SessionID, IsError: true, Error: serr.Error()}, serr
		}
		nextRID := firstNonEmpty(strings.TrimSpace(res.SessionID), resumeID)
		trimmedText := strings.TrimSpace(res.Text)
		trimmedErr := strings.TrimSpace(errText)
		// 排除 Claude 合成错误文本（API Error: ... 或与 errText 相同），仅在确有实质中间输出时才使用续接提示
		hasPartialOutput := trimmedText != "" && trimmedText != trimmedErr && !strings.HasPrefix(trimmedText, "API Error")
		continuePrompt := ""
		if nextRID != "" && hasPartialOutput {
			continuePrompt = "刚才" + what + "导致回复中途中断，请接着中断的位置继续完成当前任务并按要求输出完整结论或完成令牌。（系统自动续接）"
		}
		res, alive, err = tryOnce(nextRID, continuePrompt)
	}
	_ = alive
	return res, err
}

func hasSubstantialAssistantMsg(msgs []WorkflowMsg) bool {
	for _, m := range msgs {
		if m.Role == "assistant" && strings.TrimSpace(m.Text) != "" {
			return true
		}
	}
	return false
}

func (h *workflowHub) runPMTurn(taskID, prompt string, initial bool, actTok uint64) {
	if actTok == 0 {
		actTok = h.beginChannelActivity(taskID, "pm", "正在启动产品经理…")
	}
	rootCtx := h.taskContext(taskID)
	ctx, turn, finishTurn := h.registerChannelTurn(taskID, "pm", "pm", actTok, rootCtx)
	defer finishTurn()
	h.runPMTurnRegistered(ctx, turn, taskID, prompt, initial, actTok)
}

func (h *workflowHub) runPMTurnRegistered(ctx context.Context, turn *wfChannelTurn, taskID, prompt string, initial bool, actTok uint64) {
	if actTok == 0 {
		actTok = h.beginChannelActivity(taskID, "pm", "正在启动产品经理…")
	}
	defer h.clearChannelActivity(taskID, "pm", actTok)
	task, ok := h.store.get(taskID)
	if !ok {
		return
	}
	turnStartedAt := time.Now().UnixMilli()
	resumeID := task.PMSessionID
	if resumeID == "" {
		if r := task.findRun(task.PMRunID); r != nil {
			resumeID = r.NativeSessionID
		}
	}
	needBootstrap := !initial && (task.PMStep == wfPMClarify || !hasSubstantialAssistantMsg(task.Messages["pm"]))
	res, err := h.sendTurnManagedWithPromptFn(ctx, task, "pm", wfRolePM, "", task.ProjectPath, resumeID, task.RoleConfig.PM, func(resumed bool) string {
		if !resumed && needBootstrap {
			return buildPMInitialPrompt(task.Project, task.RawPrompt) + "\n\n用户补充说明：\n" + prompt
		}
		return prompt
	})
	if (turn != nil && turn.interrupted.Load()) || ctx.Err() != nil {
		return
	}
	if err != nil || res.IsError {
		errMsg := res.Error
		if err != nil && errMsg == "" {
			errMsg = err.Error()
		}
		h.appendMsg(taskID, "pm", WorkflowMsg{
			ID: "e-" + randHexStr(8), Role: "system", Text: "PM 本轮执行出错: " + errMsg, IsError: true, At: time.Now().UnixMilli(),
		})
		enteredConfirmOnErr := false
		if t, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if turn != nil {
				turn.settled.Store(true)
			}
			t.LastError = errMsg
			if t.Status == wfTaskIntake || t.Status == wfTaskAwaitingConfirm {
				// 兜底保留 PM 在出错前已经产出的实质性长方案（>=120 字符），不采用短开场白；本轮产出更新长方案时同步刷新
				if cand := extractLatestPMSpecCandidate(t.Messages["pm"]); cand != "" {
					freshInTurn := false
					for i := len(t.Messages["pm"]) - 1; i >= 0; i-- {
						m := t.Messages["pm"][i]
						if m.Role == "assistant" && strings.TrimSpace(m.Text) == cand {
							freshInTurn = m.At >= turnStartedAt
							break
						}
					}
					if strings.TrimSpace(t.SpecSummary) == "" || freshInTurn {
						t.SpecSummary = cand
						if sug := detectSuggestedTier(cand); sug != "" {
							t.SuggestedTier = sug
						}
					}
				}
				if t.Status == wfTaskIntake {
					t.Status = wfTaskAwaitingConfirm
					enteredConfirmOnErr = true
				}
			}
			return nil
		}); uerr == nil && t != nil {
			h.broadcastTask(t)
			if enteredConfirmOnErr {
				h.notifyWorkflow(t, "waiting", "", "PM 出错，待确认需求 · "+t.Title, errMsg, "gate:confirm-err")
			}
		}
		return
	}

	// PM 回复成功：仅在需求未确认前更新需求摘要与建议档位，避免后期闲聊污染已确认规格
	suggested := detectSuggestedTier(res.Text)
	enteredConfirm := false
	if t, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		// 与规格写入同一事务标记：确认门禁要么看到仍在生成，要么看到最新规格与新版本号
		if turn != nil {
			turn.settled.Store(true)
		}
		t.LastError = ""
		if t.Status == wfTaskIntake || t.Status == wfTaskAwaitingConfirm {
			if res.Text != "" {
				t.SpecSummary = res.Text
			}
			if suggested != "" {
				t.SuggestedTier = suggested
			}
			if initial {
				t.PMStep = wfPMAlign
			} else {
				t.PMStep = wfPMConfirm
			}
			if t.Status == wfTaskIntake {
				t.Status = wfTaskAwaitingConfirm
				t.PMStep = wfPMConfirm
				enteredConfirm = true
			}
		}
		return nil
	}); uerr == nil && t != nil {
		h.broadcastTask(t)
		if enteredConfirm {
			h.notifyWorkflow(t, "waiting", "", "需求待确认 · "+t.Title, "产品经理已完成初步需求整理，请确认需求规格以进入架构阶段", "gate:confirm")
		}
	}
}

// continuePMIntake 首轮需求沟通被重启或暂停打断、还没有规格时，续接原会话让产品经理做完，不把半截状态当成待确认。
func (h *workflowHub) continuePMIntake(taskID string) {
	actTok := h.beginChannelActivity(taskID, "pm", "正在恢复产品经理…")
	ctx, turn, finish := h.registerChannelTurn(taskID, "pm", "pm", actTok, h.taskContext(taskID))
	if !h.spawnTaskGoroutine(taskID, "", "pm-continue", func() {
		defer finish()
		h.runPMTurnRegistered(ctx, turn, taskID, pmContinuePrompt, false, actTok)
	}) {
		h.clearChannelActivity(taskID, "pm", actTok)
		finish()
	}
}

func detectSuggestedTier(text string) string {
	low := strings.ToLower(text)
	switch {
	case strings.Contains(low, "parallel") || strings.Contains(text, "并发档"):
		return wfTierParallel
	case strings.Contains(low, "fast") || strings.Contains(text, "快速档"):
		return wfTierFast
	case strings.Contains(low, "standard") || strings.Contains(text, "标准档"):
		return wfTierStandard
	}
	return ""
}

// sendChannelMessage 用户向 PM、架构师或已人工接管的内部角色发送对话消息（默认排队模式）。
func (h *workflowHub) sendChannelMessage(taskID, channel, text string) (*WorkflowTask, error) {
	return h.sendChannelMessageWithMode(taskID, channel, text, "")
}

// sendChannelMessageWithMode 支持 mode: ""|"queue"（默认排队）、"interrupt"（打断当前轮并续接同一会话）、"replan"（让架构师按新要求重新产出 <wf-plan>）。
// isPausedPlanning 任务是否在架构规划阶段被暂停（尚未建立集成分支）
func isPausedPlanning(t *WorkflowTask) bool {
	return t != nil && t.Status == wfTaskPaused && t.PausedFromStatus == wfTaskPlanning && strings.TrimSpace(t.IntegrationBranch) == ""
}

// hasArchitectSession 是否存在可 --resume 续接的架构师原生会话
func hasArchitectSession(t *WorkflowTask) bool {
	if t.ArchitectSessionID != "" {
		return true
	}
	for i := len(t.Runs) - 1; i >= 0; i-- {
		if t.Runs[i].Role == wfRoleArchitect && t.Runs[i].NativeSessionID != "" {
			return true
		}
	}
	return false
}

func (h *workflowHub) sendChannelMessageWithMode(taskID, channel, text, mode string) (*WorkflowTask, error) {
	if h.isDeleting(taskID) {
		return nil, errors.New("任务正在删除中，无法发送消息")
	}
	if h.isArchiving(taskID) {
		return nil, errors.New("任务正在归档中，无法发送消息")
	}
	if h.isMerging(taskID) {
		return nil, errors.New("主线合入正在进行中，暂不可发送消息")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("消息不能为空")
	}
	if channel == "" {
		channel = "pm"
	}
	mode = strings.TrimSpace(mode)
	switch mode {
	case "", "queue", "interrupt", "replan":
	default:
		return nil, fmt.Errorf("未知消息模式: %s", mode)
	}
	if mode == "replan" && channel != "architect" {
		return nil, errors.New("仅架构师频道支持重新规划")
	}

	// 开发单元接管消息：在 beginUnitOp 互斥保护下校验归属并纳入 unitActive 可取消执行管理，彻底杜绝与 resume_terminal / force_approve 并发双执行器
	if channel != "pm" && channel != "architect" {
		if err := h.beginUnitOp(taskID, channel, "send_msg"); err != nil {
			return nil, err
		}
		released := false
		release := func() {
			if !released {
				released = true
				h.endUnitOp(taskID, channel)
			}
		}
		defer release()

		task, ok := h.store.get(taskID)
		if !ok {
			return nil, os.ErrNotExist
		}
		if task.ArchivedAt > 0 {
			return nil, errTaskArchived
		}
		if task.Status == wfTaskMerging {
			return nil, errors.New("主线合入正在进行中，暂不可发送消息")
		}
		u := task.findUnit(channel)
		if u == nil {
			return nil, errors.New("没有这个执行单元")
		}
		if !u.HumanTakeover {
			return nil, errors.New("该单元当前由工作流自动托管，请先点击「人工接管」再发送指令")
		}
		if strings.TrimSpace(u.TerminalChatID) != "" {
			return nil, fmt.Errorf("该单元当前正由 tmux 终端（%s）接管，禁止同时启动原生流执行器；请先点击「停终端并切回网页接管」或直接打开终端继续操作", u.TerminalChatID)
		}
		if u.WorktreePath == "" || !isDir(u.WorktreePath) {
			return nil, errors.New("该单元尚未准备独立 worktree，拒绝在主工作区执行写操作")
		}
		ep := task.RoleConfig.Developer
		if u.DevOverride != nil {
			ep = *u.DevOverride
		}
		wd := u.WorktreePath
		uid := u.ID
		expectedGen := u.Generation

		// 取消该单元上一条未完成的人工接管 turn（如有），超时则拒绝交接以防并发写同一 worktree
		if cerr := h.cancelUnit(taskID, uid); cerr != nil {
			return nil, cerr
		}
		rootCtx := h.taskContext(taskID)
		uctx, ucancel := context.WithCancel(rootCtx)
		tok := randHexStr(8)
		doneCh := make(chan struct{})
		key := taskID + ":" + uid
		h.mu.Lock()
		h.unitActive[key] = &wfUnitHandle{token: tok, cancel: ucancel, done: doneCh}
		h.mu.Unlock()

		now := time.Now().UnixMilli()
		h.appendMsg(taskID, uid, WorkflowMsg{
			ID: "u-" + randHexStr(8), Role: "user", Author: "你", Text: text, At: now,
		})
		actTok := h.beginChannelActivity(taskID, uid, "正在处理你的消息…")
		// 先在 send_msg 独占锁内完成 goroutine 登记（确保 taskWgs/unitActive 完整就绪），再释放锁并放行执行
		ready := make(chan struct{})
		if !h.spawnTaskGoroutine(taskID, uid, "dev-takeover-msg", func() {
			defer func() {
				ucancel()
				h.mu.Lock()
				if cur := h.unitActive[key]; cur != nil && cur.token == tok {
					delete(h.unitActive, key)
				}
				h.mu.Unlock()
				close(doneCh)
			}()
			<-ready
			h.runAdHocUnitTurn(uctx, taskID, uid, expectedGen, wd, ep, text, actTok)
		}) {
			h.clearChannelActivity(taskID, uid, actTok)
			ucancel()
			h.mu.Lock()
			if cur := h.unitActive[key]; cur != nil && cur.token == tok {
				delete(h.unitActive, key)
			}
			h.mu.Unlock()
			close(doneCh)
			return nil, errors.New("任务正在取消或删除，无法发送消息")
		}
		release()
		close(ready)
		updated, _ := h.store.get(taskID)
		return updated, nil
	}

	peek, ok := h.store.get(taskID)
	if !ok {
		return nil, os.ErrNotExist
	}
	if peek.ArchivedAt > 0 {
		return nil, errTaskArchived
	}
	if peek.Status == wfTaskMerging {
		return nil, errors.New("主线合入正在进行中，暂不可发送消息")
	}
	if (channel == "architect" && (peek.Status == wfTaskFinalReview || peek.Status == wfTaskDeltaPlanning)) ||
		(channel == "pm" && peek.Status == wfTaskFinalReview && peek.PMStep == wfPMReview) {
		return nil, errors.New("当前正在执行只读终验/增量规划，暂不支持对话打断或插话，请等待本轮结果或先暂停任务")
	}
	if mode == "replan" && !canReplanTask(peek) {
		return nil, fmt.Errorf("当前阶段（%s）不可重新规划", peek.Status)
	}

	// 规划阶段被暂停（手动暂停 / rcweb 重启中断）后直接给架构师发消息：视为「恢复规划 + 补充指令」。
	// 否则消息只走普通对话，架构师即使给出完整 <wf-plan> 也不会被解析采用，任务会一直停在暂停。
	resumePlan := channel == "architect" && (mode == "" || mode == "queue") && isPausedPlanning(peek)

	// 全局锁序：taskOp -> steerMu -> store.mu -> h.mu
	// 所有架构师 interrupt / replan / 恢复规划均在产生取消副作用前认领任务级互斥锁，与 approvePlan / pause / resume / cancel / archive 严格互斥
	needPlanOp := channel == "architect" && (mode == "replan" || mode == "interrupt" || resumePlan)
	if needPlanOp {
		if err := h.beginTaskOp(taskID, "replan"); err != nil {
			return nil, err
		}
		defer func() {
			h.endTaskOp(taskID)
			// 若持 taskOps="replan" 期间原规划刚好自动合入 executing（其 scheduleUnits 因 taskOp 被拦截），释放锁后补触发一次调度，防止就绪单元永久停滞
			if cur, ok := h.store.get(taskID); ok && cur.Status == wfTaskExecuting && cur.ArchivedAt == 0 {
				h.scheduleUnits(taskID)
			}
		}()
	} else if op := h.activeTaskOp(taskID); op != "" {
		return nil, fmt.Errorf("任务正在执行 %s，请等待完成后再发送", op)
	}

	// 同一非单元频道的所有发送模式共用串行锁，杜绝 queue 与 interrupt/replan 竞态登记
	steerMu := h.sessionLock(taskID + ":" + channel + ":steer")
	steerMu.Lock()
	defer steerMu.Unlock()

	task, ok := h.store.get(taskID)
	if !ok {
		return nil, os.ErrNotExist
	}
	if task.ArchivedAt > 0 {
		return nil, errTaskArchived
	}
	if task.Status == wfTaskMerging || task.Status == wfTaskCancelled || task.Status == wfTaskCompleted {
		return nil, errors.New("任务状态已变化，无法发送消息")
	}
	if (channel == "architect" && (task.Status == wfTaskFinalReview || task.Status == wfTaskDeltaPlanning)) ||
		(channel == "pm" && task.Status == wfTaskFinalReview && task.PMStep == wfPMReview) {
		return nil, errors.New("当前正在执行只读终验/增量规划，暂不支持对话打断或插话，请等待本轮结果或先暂停任务")
	}
	if mode == "replan" && !canReplanTask(task) {
		return nil, fmt.Errorf("当前阶段（%s）不可重新规划", task.Status)
	}
	if resumePlan && !isPausedPlanning(task) {
		// 认领锁期间已被「恢复」等操作推进，按普通排队消息处理
		resumePlan = false
	}

	if mode == "interrupt" || mode == "replan" || resumePlan {
		if err := h.interruptChannelTurn(taskID, channel); err != nil {
			return nil, err
		}
		var ok2 bool
		task, ok2 = h.store.get(taskID)
		if !ok2 {
			return nil, os.ErrNotExist
		}
		if task.ArchivedAt > 0 {
			return nil, errTaskArchived
		}
		if task.Status == wfTaskMerging || task.Status == wfTaskCancelled || task.Status == wfTaskCompleted {
			return nil, errors.New("任务状态已变化，无法发送消息")
		}
	}

	shouldPlan := channel == "architect" && (mode == "replan" || (mode == "interrupt" && task.Status == wfTaskPlanning) || resumePlan)
	if shouldPlan && !needPlanOp {
		return nil, errors.New("任务已进入架构规划，请重试发送")
	}
	var specForPlan string
	var restoreOnFail bool
	if shouldPlan {
		specForPlan = strings.TrimSpace(task.SpecSummary)
		if specForPlan == "" && task.SpecArtifactID != "" {
			if b, rerr := h.store.readArtifact(taskID, task.SpecArtifactID); rerr == nil {
				specForPlan = strings.TrimSpace(string(b))
			}
		}
		if specForPlan == "" {
			specForPlan = task.RawPrompt
		}
		tUp, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if t.ArchivedAt > 0 {
				return errTaskArchived
			}
			if mode == "replan" {
				if !canReplanTask(t) {
					return fmt.Errorf("当前阶段（%s）不可重新规划", t.Status)
				}
			} else if resumePlan {
				if !isPausedPlanning(t) {
					return fmt.Errorf("当前阶段（%s）不可恢复规划", t.Status)
				}
			} else {
				if t.Status != wfTaskPlanning || strings.TrimSpace(t.IntegrationBranch) != "" {
					return fmt.Errorf("当前阶段（%s）不可打断规划", t.Status)
				}
			}
			restoreOnFail = len(t.Units) > 0 && strings.TrimSpace(t.PlanDigest) != "" && strings.TrimSpace(t.IntegrationBranch) == ""
			t.Status = wfTaskPlanning
			t.PausedFromStatus = ""
			t.PauseKind = ""
			t.ManualPaused = false
			t.ArchitectStep = wfArchDesign
			t.WaitingReason = ""
			t.LastError = ""
			return nil
		})
		if uerr != nil {
			return nil, uerr
		}
		if tUp != nil {
			h.ensureWatchdog()
			h.broadcastTask(tUp)
		}
	}

	now := time.Now().UnixMilli()
	h.appendMsg(taskID, channel, WorkflowMsg{
		ID: "u-" + randHexStr(8), Role: "user", Author: "你", Text: text, At: now,
	})

	rootCtx := h.taskContext(taskID)
	switch channel {
	case "pm":
		label := "正在处理你的消息…"
		if mode == "interrupt" {
			label = "已打断上一轮，正在按新指令处理…"
		}
		actTok := h.beginChannelActivity(taskID, "pm", label)
		pmCtx, pmTurn, finishPM := h.registerChannelTurn(taskID, "pm", "pm", actTok, rootCtx)
		if !h.spawnTaskGoroutine(taskID, "", "pm-msg", func() {
			defer finishPM()
			h.runPMTurnRegistered(pmCtx, pmTurn, taskID, text, false, actTok)
		}) {
			h.clearChannelActivity(taskID, "pm", actTok)
			finishPM()
		}
	case "architect":
		if shouldPlan {
			label := "正在按新指令继续规划…"
			if mode == "replan" {
				label = "正在按反馈重新规划…"
			}
			steering := text
			if resumePlan {
				label = "正在恢复规划…"
				if hasArchitectSession(task) {
					steering = "上一轮架构设计因中断或暂停停下，请直接基于你刚才已经完成的仓库调研继续，不要从头重复扫描。\n\n" + text
				}
			}
			actTok := h.beginChannelActivity(taskID, "architect", label)
			pGen := h.bumpPlanGen(taskID)
			archCtx, archTurn, finishArch := h.registerChannelTurn(taskID, "architect", wfTurnArchitectPlan, actTok, rootCtx)
			if !h.spawnTaskGoroutine(taskID, "", "arch-steer-plan", func() {
				defer finishArch()
				defer h.clearChannelActivity(taskID, "architect", actTok)
				h.runArchitectPlanningRegistered(archCtx, archTurn, taskID, specForPlan, steering, pGen, restoreOnFail)
			}) {
				h.clearChannelActivity(taskID, "architect", actTok)
				finishArch()
			}
		} else {
			label := "正在处理你的消息…"
			if mode == "interrupt" {
				label = "已打断上一轮，正在按新指令处理…"
			}
			actTok := h.beginChannelActivity(taskID, "architect", label)
			archCtx, archTurn, finishArch := h.registerChannelTurn(taskID, "architect", "architect-chat", actTok, rootCtx)
			if !h.spawnTaskGoroutine(taskID, "", "arch-msg", func() {
				defer finishArch()
				h.runAdHocRoleTurnRegistered(archCtx, archTurn, taskID, "architect", wfRoleArchitect, "", task.ProjectPath, task.RoleConfig.Architect, text, actTok)
			}) {
				h.clearChannelActivity(taskID, "architect", actTok)
				finishArch()
			}
		}
	}
	updated, _ := h.store.get(taskID)
	return updated, nil
}

func (h *workflowHub) runAdHocUnitTurn(ctx context.Context, taskID, unitID string, expectedGen int, workDir string, ep RoleEndpoint, text string, actTok uint64) {
	if actTok == 0 {
		actTok = h.beginChannelActivity(taskID, unitID, "正在处理你的消息…")
	}
	defer h.clearChannelActivity(taskID, unitID, actTok)
	if ctx.Err() != nil {
		return
	}
	task, ok := h.store.get(taskID)
	if !ok {
		return
	}
	u := task.findUnit(unitID)
	if u == nil || !u.HumanTakeover || strings.TrimSpace(u.TerminalChatID) != "" || (expectedGen > 0 && u.Generation != expectedGen) {
		return
	}
	res, err := h.sendTurnManaged(ctx, task, unitID, wfRoleDeveloper, unitID, workDir, u.DevSessionID, ep, text)
	if ctx.Err() != nil {
		return
	}
	if err != nil || res.IsError {
		errMsg := res.Error
		if err != nil && errMsg == "" {
			errMsg = err.Error()
		}
		h.appendMsg(taskID, unitID, WorkflowMsg{
			ID: "e-" + randHexStr(8), Role: "system", Text: "执行出错: " + errMsg, IsError: true, At: time.Now().UnixMilli(),
		})
	}
	// 本轮已结束：清掉「正在生成回复…」等残留活动，否则界面和守护者会误以为接管会话仍在推进
	_, _ = h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if cu := t.findUnit(unitID); cu != nil && cu.HumanTakeover && cu.Generation == u.Generation {
			cu.Activity = wfTakeoverIdleActivity
		}
		return nil
	})
	h.store.flush(taskID)
	if latest, ok := h.store.get(taskID); ok {
		h.broadcastTask(latest)
	}
}

func (h *workflowHub) runAdHocRoleTurn(taskID, channel, role, unitID, workDir string, ep RoleEndpoint, text string, actTok uint64) {
	if actTok == 0 {
		actTok = h.beginChannelActivity(taskID, channel, "正在处理你的消息…")
	}
	rootCtx := h.taskContext(taskID)
	ctx, turn, finishTurn := h.registerChannelTurn(taskID, channel, role+"-chat", actTok, rootCtx)
	defer finishTurn()
	h.runAdHocRoleTurnRegistered(ctx, turn, taskID, channel, role, unitID, workDir, ep, text, actTok)
}

func (h *workflowHub) runAdHocRoleTurnRegistered(ctx context.Context, turn *wfChannelTurn, taskID, channel, role, unitID, workDir string, ep RoleEndpoint, text string, actTok uint64) {
	if actTok == 0 {
		actTok = h.beginChannelActivity(taskID, channel, "正在处理你的消息…")
	}
	defer h.clearChannelActivity(taskID, channel, actTok)
	task, ok := h.store.get(taskID)
	if !ok {
		return
	}
	var resumeID string
	if role == wfRoleArchitect {
		resumeID = task.ArchitectSessionID
		if resumeID == "" {
			if r := task.findRun(task.ArchitectRunID); r != nil {
				resumeID = r.NativeSessionID
			}
		}
	} else if u := task.findUnit(unitID); u != nil {
		resumeID = u.DevSessionID
	}
	prompt := text
	if role == wfRoleArchitect && isPlanPendingApproval(task) {
		prompt += buildPlanDiscussionNote(h.pendingPlanNonce(task))
	}
	res, err := h.sendTurnManaged(ctx, task, channel, role, unitID, workDir, resumeID, ep, prompt)
	if (turn != nil && turn.interrupted.Load()) || ctx.Err() != nil {
		return
	}
	if err != nil || res.IsError {
		errMsg := res.Error
		if err != nil && errMsg == "" {
			errMsg = err.Error()
		}
		h.appendMsg(taskID, channel, WorkflowMsg{
			ID: "e-" + randHexStr(8), Role: "system", Text: "执行出错: " + errMsg, IsError: true, At: time.Now().UnixMilli(),
		})
	} else if role == wfRoleArchitect {
		h.settleChatPlanRevision(ctx, turn, taskID, res.Text)
	}
	h.store.flush(taskID)
	if latest, ok := h.store.get(taskID); ok {
		h.broadcastTask(latest)
	}
}

func (h *workflowHub) respondPermission(taskID, permID string, allow, permanent bool, note string) error {
	// 原子认领该审批记录的处理权，确保并发批准/拒绝/取消互斥，绝不在拒绝胜出后留下永久白名单
	h.mu.Lock()
	pe, has := h.perms[permID]
	if !has || pe.taskID != taskID {
		h.mu.Unlock()
		return os.ErrNotExist
	}
	delete(h.perms, permID)
	wantPersistPermanent := allow && permanent && pe.canPermanent && pe.agent == agentAgy && len(pe.allowRules) > 0
	rulesToPersist := append([]string(nil), pe.allowRules...)
	h.mu.Unlock()

	if wantPersistPermanent && h.s != nil {
		if _, err := h.s.addWorkflowAgyAllowCommands(rulesToPersist); err != nil {
			// 持久化失败时恢复待审批条目（除非任务已进入取消阶段）
			h.mu.Lock()
			cancelling := h.taskCancelling[taskID]
			if !cancelling {
				h.perms[permID] = pe
			}
			h.mu.Unlock()
			if cancelling && pe.resolve != nil {
				pe.resolve(false, false, "task cancelling")
			}
			return fmt.Errorf("保存永久白名单失败: %w", err)
		}
	}

	appliedPermanent := allow && permanent && pe.canPermanent
	isPlanScope := pe.planMode || pe.canPermanent
	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		out := t.Permissions[:0]
		for _, p := range t.Permissions {
			if p.ID != permID {
				out = append(out, p)
			}
		}
		t.Permissions = out
		if allow && !appliedPermanent && isPlanScope && pe.agent == agentAgy && len(pe.allowRules) > 0 {
			t.TempAgyAllowCommands = mergeAgyAllowRules(t.TempAgyAllowCommands, pe.allowRules)
		}
		act := "权限已拒绝"
		if allow {
			act = "权限已批准，继续执行"
		}
		if pe.unitID != "" {
			if u := t.findUnit(pe.unitID); u != nil && strings.HasPrefix(u.Activity, "等待权限审批") {
				u.Activity = act
			}
		} else if t.ChannelActivity != nil && strings.HasPrefix(t.ChannelActivity[pe.channel], "等待权限审批") {
			t.ChannelActivity[pe.channel] = act
		}
		return nil
	})
	h.touchChannelLive(taskID, pe.channel, "", "")
	if pe.resolve != nil {
		pe.resolve(allow, appliedPermanent, note)
	}
	if err != nil {
		return err
	}
	h.emit(taskID, "permission.resolved", pe.channel, map[string]any{"id": permID, "allow": allow, "permanent": appliedPermanent})
	h.broadcastTask(t)
	return nil
}

// ============================================================================
// 确认需求 → 架构师 5 步拆解
// ============================================================================

type ConfirmSpecReq struct {
	ExpectedVersion int64                 `json:"expectedVersion"`
	SpecText        string                `json:"specText"`
	Tier            string                `json:"tier,omitempty"`
	RoleConfig      *WorkflowPresetConfig `json:"roleConfig,omitempty"`
}

func (h *workflowHub) confirmSpec(taskID string, req ConfirmSpecReq) (*WorkflowTask, error) {
	if err := h.beginTaskOp(taskID, "confirm_spec"); err != nil {
		return nil, err
	}
	defer h.endTaskOp(taskID)
	// 与发消息共用频道串行锁（锁序 taskOp -> steerMu），避免刚发出、尚未登记的追问漏判
	steerMu := h.sessionLock(taskID + ":pm:steer")
	steerMu.Lock()
	defer steerMu.Unlock()
	task, ok := h.store.get(taskID)
	if !ok {
		return nil, os.ErrNotExist
	}
	if task.ArchivedAt > 0 {
		return nil, errTaskArchived
	}
	if h.channelGenerating(taskID, "pm") {
		return nil, errPMGenerating
	}
	specText := strings.TrimSpace(req.SpecText)
	if specText == "" {
		specText = strings.TrimSpace(task.SpecSummary)
	}
	// PM 什么都没产出时，原始需求原样交给架构师等于跳过需求沟通；用户自己写了规格才放行
	if strings.TrimSpace(task.SpecSummary) == "" && (specText == "" || specText == strings.TrimSpace(task.RawPrompt)) {
		return nil, errPMNoSpec
	}
	art, err := h.store.writeArtifact(taskID, "spec", "01-spec.md", "", 0, "text/markdown; charset=utf-8", []byte(specText))
	if err != nil {
		return nil, err
	}

	updated, err := h.store.update(taskID, req.ExpectedVersion, func(t *WorkflowTask) error {
		if t.ArchivedAt > 0 {
			return errTaskArchived
		}
		canConfirm := t.Status == wfTaskIntake || t.Status == wfTaskAwaitingConfirm ||
			(t.Status == wfTaskPaused && (t.PausedFromStatus == wfTaskIntake || t.PausedFromStatus == wfTaskAwaitingConfirm || len(t.Units) == 0))
		if !canConfirm {
			return fmt.Errorf("当前任务状态 %s 不能确认需求规格", t.Status)
		}
		if h.channelGenerating(taskID, "pm") {
			return errPMGenerating
		}
		if req.RoleConfig != nil {
			cfg := *req.RoleConfig
			if err := cfg.normalize(); err != nil {
				return err
			}
			t.RoleConfig = cfg
		}
		if req.Tier != "" {
			t.Tier = req.Tier
		}
		t.SpecSummary = specText
		t.SpecArtifactID = art.ID
		t.Artifacts = append(t.Artifacts, art)
		t.PMStep = wfPMDone
		t.Status = wfTaskPlanning
		t.PausedFromStatus = ""
		t.PauseKind = ""
		t.ManualPaused = false
		t.ArchitectStep = wfArchUnderstand
		t.WaitingReason = ""
		t.LastError = ""
		return nil
	})
	if err != nil {
		return nil, err
	}
	// 静默清掉仍在收尾或打断后未退出的 PM 轮次，防止迟到错误在确认后污染 LastError，再关闭 PM 管道释放内存
	_ = h.interruptChannelTurn(taskID, "pm")
	h.closeSession(taskID, "pm")
	archTok := h.beginChannelActivity(taskID, "architect", "正在启动架构师…")
	pGen := h.bumpPlanGen(taskID)
	rootCtx := h.taskContext(taskID)
	archCtx, archTurn, finishArch := h.registerChannelTurn(taskID, "architect", wfTurnArchitectPlan, archTok, rootCtx)
	if latest, ok := h.store.get(taskID); ok {
		updated = latest
	}
	h.ensureWatchdog()
	h.broadcastTask(updated)

	if !h.spawnTaskGoroutine(taskID, "", "architect-plan", func() {
		defer finishArch()
		defer h.clearChannelActivity(taskID, "architect", archTok)
		h.runArchitectPlanningRegistered(archCtx, archTurn, taskID, specText, "", pGen, false)
	}) {
		h.clearChannelActivity(taskID, "architect", archTok)
		finishArch()
	}
	return updated, nil
}

func (h *workflowHub) runArchitectPlanning(taskID, specText string) {
	pGen := h.bumpPlanGen(taskID)
	rootCtx := h.taskContext(taskID)
	archCtx, archTurn, finishArch := h.registerChannelTurn(taskID, "architect", wfTurnArchitectPlan, 0, rootCtx)
	defer finishArch()
	h.runArchitectPlanningRegistered(archCtx, archTurn, taskID, specText, "", pGen, false)
}

func (h *workflowHub) runArchitectPlanningRegistered(ctx context.Context, turn *wfChannelTurn, taskID, specText, steeringText string, planGen uint64, restoreOnFail bool) {
	if _, ok := h.store.get(taskID); !ok {
		return
	}
	nonce := randHexStr(10)

	// Step 1 -> Step 2（仅允许当前最新规划代次推进）
	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if !h.isCurrentPlanGen(taskID, planGen) {
			return errors.New("stale planning generation")
		}
		if t.Status != wfTaskPlanning {
			return errors.New("task not planning")
		}
		t.ArchitectStep = wfArchDesign
		return nil
	})
	if err != nil || t == nil {
		return
	}
	h.broadcastTask(t)

	resumeID := ""
	if strings.TrimSpace(steeringText) != "" {
		resumeID = t.ArchitectSessionID
		if resumeID == "" {
			for i := len(t.Runs) - 1; i >= 0; i-- {
				if t.Runs[i].Role == wfRoleArchitect && t.Runs[i].NativeSessionID != "" {
					resumeID = t.Runs[i].NativeSessionID
					break
				}
			}
		}
	}

	fullSpec := specText
	if strings.TrimSpace(steeringText) != "" {
		fullSpec = strings.TrimSpace(specText) + "\n\n## 用户补充约束\n" + strings.TrimSpace(steeringText)
	}
	compactSchemaHint := planSchemaHint(nonce)

	promptFn := func(resumed bool) string {
		if !resumed || strings.TrimSpace(steeringText) == "" {
			return buildArchitectPlanPrompt(t, fullSpec, nonce)
		}
		specRef := strings.TrimSpace(specText)
		if len([]rune(specRef)) > 4000 {
			specRef = string([]rune(specRef)[:4000]) + "\n...(完整规格见前文对话)..."
		}
		return fmt.Sprintf(`用户补充指令如下，请结合你刚才已经完成的仓库调研，调整方向并尽快收敛：

%s

严禁修改代码文件或执行 git 写入命令。请停止不必要的继续全仓扫描，直接完成架构设计并在回复最后严格按如下格式输出 <wf-plan>...</wf-plan>（nonce 必须原样填 "%s"，所有 ID 为合法 ASCII [A-Za-z0-9_-] 且无循环依赖）：
%s

已确认的需求规格（参考）：
%s`, steeringText, nonce, compactSchemaHint, specRef)
	}

	res, err := h.sendTurnManagedWithPromptFn(ctx, t, "architect", wfRoleArchitect, "", t.ProjectPath, resumeID, t.RoleConfig.Architect, promptFn)
	if (turn != nil && turn.interrupted.Load()) || ctx.Err() != nil || !h.isCurrentPlanGen(taskID, planGen) {
		return
	}
	if err != nil || res.IsError {
		errMsg := res.Error
		if err != nil && errMsg == "" {
			errMsg = err.Error()
		}
		h.failArchitectPlanning(taskID, "架构师规划出错: "+errMsg, planGen, restoreOnFail)
		return
	}

	plan, parseErr := parseAndValidatePlan(res.Text, nonce)
	if parseErr != nil {
		// 一次自动纠偏重问架构师输出严格 JSON（附带完整字段模板，防止回退新会话缺 Schema）
		fixPrompt := buildPlanFixPrompt(parseErr, nonce)
		tNow, ok2 := h.store.get(taskID)
		if !ok2 || (turn != nil && turn.interrupted.Load()) || ctx.Err() != nil || !h.isCurrentPlanGen(taskID, planGen) {
			return
		}
		res2, err2 := h.sendTurnManagedWithPromptFn(ctx, tNow, "architect", wfRoleArchitect, "", tNow.ProjectPath, tNow.ArchitectSessionID, tNow.RoleConfig.Architect, func(resumed bool) string {
			if !resumed {
				return buildArchitectPlanPrompt(tNow, fullSpec, nonce)
			}
			return fixPrompt
		})
		if (turn != nil && turn.interrupted.Load()) || ctx.Err() != nil || !h.isCurrentPlanGen(taskID, planGen) {
			return
		}
		if err2 == nil && !res2.IsError {
			plan, parseErr = parseAndValidatePlan(res2.Text, nonce)
		}
	}
	if parseErr != nil {
		h.failArchitectPlanning(taskID, "架构计划校验失败: "+parseErr.Error(), planGen, restoreOnFail)
		return
	}

	planBytes, digest := encodeArchitectPlan(plan)
	archArt, planArt := h.writePlanArtifacts(taskID, plan, planBytes)

	// 若无需人工审批，先初始化集成分支成功后再切换为 executing，保证 executing 必有 IntegrationBranch
	tCur, ok := h.store.get(taskID)
	if !ok || ctx.Err() != nil || !h.isCurrentPlanGen(taskID, planGen) {
		return
	}
	autoExec := !tCur.RoleConfig.RequirePlanApproval || tCur.Tier == wfTierFast
	var intBranch, intSHA string
	if autoExec {
		var berr error
		intBranch, intSHA, berr = h.git.createIntegrationBranch(ctx, tCur.ProjectPath, tCur.ShortID, tCur.BaseSHA)
		if berr != nil {
			if ctx.Err() == nil && h.isCurrentPlanGen(taskID, planGen) {
				h.failArchitectPlanning(taskID, "初始化集成分支失败: "+berr.Error(), planGen, restoreOnFail)
			}
			return
		}
	}

	updated, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if (turn != nil && turn.interrupted.Load()) || ctx.Err() != nil || !h.isCurrentPlanGen(taskID, planGen) {
			return errors.New("stale or interrupted planning turn")
		}
		if t.Status != wfTaskPlanning || t.ArchivedAt > 0 {
			return errors.New("task no longer planning")
		}
		applyArchitectPlan(t, plan, digest, archArt, planArt)
		if autoExec {
			t.IntegrationBranch = intBranch
			t.IntegrationSHA = intSHA
			t.Status = wfTaskExecuting
			t.PausedFromStatus = ""
			t.ArchitectStep = wfArchMonitor
			t.WaitingReason = ""
		} else {
			t.Status = wfTaskAwaitingPlanApproval
			t.PausedFromStatus = ""
			t.WaitingReason = planWaitingReason(t)
		}
		return nil
	})
	if err != nil || updated == nil {
		return
	}
	h.broadcastTask(updated)

	if updated.Status == wfTaskExecuting {
		h.scheduleUnits(taskID)
	} else if updated.Status == wfTaskAwaitingPlanApproval {
		h.notifyWorkflow(updated, "waiting", "", "架构计划待审批 · "+updated.Title, updated.WaitingReason, "gate:plan:"+updated.PlanDigest)
	}
}

// applyArchitectPlan 把校验通过的架构计划写入任务（产物、摘要、特性与执行单元），首次规划与讨论改稿共用。
func applyArchitectPlan(t *WorkflowTask, plan *ArchitectPlanDoc, digest string, archArt, planArt *WorkflowArtifact) {
	now := time.Now().UnixMilli()
	t.ArchitectStep = wfArchDispatch
	t.PlanDigest = digest
	if archArt != nil {
		t.ArchArtifactID = archArt.ID
		t.Artifacts = append(t.Artifacts, archArt)
	}
	if planArt != nil {
		t.PlanArtifactID = planArt.ID
		t.Artifacts = append(t.Artifacts, planArt)
	}
	t.Features = nil
	if len(plan.Features) == 0 {
		t.Features = append(t.Features, &WorkflowFeature{
			ID: "f1", Seq: 1, Title: t.Title, Summary: plan.Summary, Status: "pending",
		})
	} else {
		for i, f := range plan.Features {
			t.Features = append(t.Features, &WorkflowFeature{
				ID: f.ID, Seq: i + 1, Title: f.Title, Summary: f.Summary, DependsOn: f.DependsOn, Status: "pending",
			})
		}
	}
	t.Units = nil
	for i, u := range plan.Units {
		fid := u.FeatureID
		if fid == "" {
			fid = t.Features[0].ID
		}
		// 仅继承已批准的项目级 TestSteps；架构师建议的 SuggestedTests 须经人工在计划审批页放行
		approvedTests := slices.Clone(t.RoleConfig.TestSteps)
		t.Units = append(t.Units, &WorkflowUnit{
			ID:             u.ID,
			FeatureID:      fid,
			Seq:            i + 1,
			Title:          u.Title,
			Brief:          u.Brief,
			Acceptance:     u.Acceptance,
			HintPaths:      u.HintPaths,
			DependsOn:      u.DependsOn,
			SuggestedTests: u.SuggestedTests,
			ApprovedTests:  approvedTests,
			Status:         wfUnitQueued,
			ActiveActor:    "none",
			Generation:     1,
			Attempt:        1,
			UpdatedAt:      now,
		})
	}
}

func (h *workflowHub) failArchitectPlanning(taskID, reason string, planGen uint64, restoreOnFail bool) {
	if !h.isCurrentPlanGen(taskID, planGen) {
		return
	}
	var updated bool
	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if !h.isCurrentPlanGen(taskID, planGen) {
			return nil
		}
		if t.Status != wfTaskPlanning || t.ArchivedAt > 0 {
			return nil
		}
		t.LastError = reason
		if restoreOnFail && len(t.Units) > 0 && strings.TrimSpace(t.PlanDigest) != "" && strings.TrimSpace(t.IntegrationBranch) == "" {
			// 重规划失败但原方案完好：回退到待审批状态保留原有审批入口，并在消息中展示失败原因
			t.Status = wfTaskAwaitingPlanApproval
			t.ArchitectStep = wfArchDispatch
			t.PausedFromStatus = ""
			t.PauseKind = ""
			t.ManualPaused = false
			t.WaitingReason = fmt.Sprintf("重规划未完成（%s），仍保留原有 %d 个执行单元可供审阅或再次重规划", oneLine(reason, 80), len(t.Units))
		} else {
			t.WaitingReason = reason
			t.PausedFromStatus = wfTaskPlanning
			t.Status = wfTaskPaused
			t.ManualPaused = false
			t.PauseKind = wfPauseAbnormal
		}
		updated = true
		return nil
	})
	if !updated {
		return
	}
	h.appendMsg(taskID, "architect", WorkflowMsg{
		ID: "e-" + randHexStr(8), Role: "system", Text: reason, IsError: true, At: time.Now().UnixMilli(),
	})
	if err == nil && t != nil {
		h.broadcastTask(t)
		if t.Status == wfTaskPaused {
			if h.guardianAutoHandlesEvent(t) {
				h.triggerGuardianHook(taskID, "hook:task_paused", "architect", guardianSignal{
					Kind:    "task_paused",
					Target:  "architect",
					Summary: "架构规划阶段异常暂停：" + oneLine(reason, 180),
					SigKey:  "plan_paused:" + oneLine(reason, 80),
				})
			} else {
				h.notifyWorkflow(t, "error", "", "架构规划出错 · "+t.Title, reason, "plan_fail:"+oneLine(reason, 60))
			}
		} else if t.Status == wfTaskAwaitingPlanApproval {
			h.notifyWorkflow(t, "waiting", "", "重规划未完成，保留原计划待审批 · "+t.Title, t.WaitingReason, "replan_fallback:"+t.PlanDigest)
		}
	}
}

func parseAndValidatePlan(text, expectedNonce string) (*ArchitectPlanDoc, error) {
	raw := extractTaggedBlock(text, "wf-plan")
	if raw == "" {
		return nil, errors.New("未找到 <wf-plan>...</wf-plan> JSON 块")
	}
	var plan ArchitectPlanDoc
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		return nil, fmt.Errorf("JSON 解析失败: %w", err)
	}
	if expectedNonce != "" && strings.TrimSpace(plan.Nonce) != expectedNonce {
		return nil, fmt.Errorf("plan nonce 缺失或不匹配（期望 %s，实际 %q）", expectedNonce, plan.Nonce)
	}
	if err := validatePlanDAG(&plan); err != nil {
		return nil, err
	}
	return &plan, nil
}

// ============================================================================
// 批准计划 → DAG 并发调度
// ============================================================================

type UnitPlanOverride struct {
	UnitID               string        `json:"unitId"`
	DevOverride          *RoleEndpoint `json:"devOverride,omitempty"`
	ApproveSuggestedTest bool          `json:"approveSuggestedTest,omitempty"`
	CustomTests          []CommandStep `json:"customTests,omitempty"`
}

type ApprovePlanReq struct {
	ExpectedVersion    int64                 `json:"expectedVersion"`
	PlanDigest         string                `json:"planDigest,omitempty"`
	RoleConfig         *WorkflowPresetConfig `json:"roleConfig,omitempty"`
	ApproveAllSugTests bool                  `json:"approveAllSuggestedTests,omitempty"`
	UnitOverrides      []UnitPlanOverride    `json:"unitOverrides,omitempty"`
}

func (h *workflowHub) approvePlan(ctx context.Context, taskID string, req ApprovePlanReq) (*WorkflowTask, error) {
	if err := h.beginTaskOp(taskID, "approve_plan"); err != nil {
		return nil, err
	}
	released := false
	release := func() {
		if !released {
			released = true
			h.endTaskOp(taskID)
		}
	}
	defer release()
	steerMu := h.sessionLock(taskID + ":architect:steer")
	steerMu.Lock()
	defer steerMu.Unlock()
	snap, ok := h.store.get(taskID)
	if !ok {
		return nil, os.ErrNotExist
	}
	if snap.ArchivedAt > 0 {
		return nil, errTaskArchived
	}
	if !isPlanPendingApproval(snap) {
		return nil, fmt.Errorf("当前任务状态 %s 不能审批计划", snap.Status)
	}
	// 架构师还在答复追问时，结论可能要求重规划，不能拿旧方案直接开工
	if h.channelGenerating(taskID, "architect") {
		return nil, errArchitectGenerating
	}
	// 先初始化集成分支，确保成功后再原子切换到 executing，避免分支失败留死状态
	intBranch, intSHA, err := h.git.createIntegrationBranch(ctx, snap.ProjectPath, snap.ShortID, snap.BaseSHA)
	if err != nil {
		return nil, fmt.Errorf("初始化集成分支失败: %w", err)
	}
	updated, err := h.store.update(taskID, req.ExpectedVersion, func(t *WorkflowTask) error {
		if t.ArchivedAt > 0 {
			return errTaskArchived
		}
		if !isPlanPendingApproval(t) {
			return fmt.Errorf("当前任务状态 %s 不能审批计划", t.Status)
		}
		if req.PlanDigest != "" && t.PlanDigest != "" && req.PlanDigest != t.PlanDigest {
			return errors.New("计划内容已变更，请刷新后重新审阅批准")
		}
		if req.RoleConfig != nil {
			cfg := *req.RoleConfig
			if err := cfg.normalize(); err != nil {
				return err
			}
			t.RoleConfig = cfg
		}
		ovMap := map[string]UnitPlanOverride{}
		for _, ov := range req.UnitOverrides {
			ovMap[ov.UnitID] = ov
		}
		for _, u := range t.Units {
			if ov, ok := ovMap[u.ID]; ok {
				if ov.DevOverride != nil {
					cp := *ov.DevOverride
					u.DevOverride = &cp
				}
				if len(ov.CustomTests) > 0 {
					for i := range ov.CustomTests {
						if err := validateCommandStep(&ov.CustomTests[i]); err != nil {
							return err
						}
					}
					u.ApprovedTests = ov.CustomTests
				} else if ov.ApproveSuggestedTest && len(u.SuggestedTests) > 0 {
					for i := range u.SuggestedTests {
						if err := validateCommandStep(&u.SuggestedTests[i]); err != nil {
							return err
						}
					}
					u.ApprovedTests = append(slices.Clone(t.RoleConfig.TestSteps), u.SuggestedTests...)
				}
			} else if req.ApproveAllSugTests && len(u.SuggestedTests) > 0 {
				valid := make([]CommandStep, 0, len(u.SuggestedTests))
				for _, st := range u.SuggestedTests {
					cp := st
					if validateCommandStep(&cp) == nil {
						valid = append(valid, cp)
					}
				}
				u.ApprovedTests = append(slices.Clone(t.RoleConfig.TestSteps), valid...)
			}
		}
		t.IntegrationBranch = intBranch
		t.IntegrationSHA = intSHA
		t.Status = wfTaskExecuting
		t.PausedFromStatus = ""
		t.PauseKind = ""
		t.ManualPaused = false
		t.ArchitectStep = wfArchMonitor
		t.WaitingReason = ""
		t.LastError = ""
		return nil
	})
	if err != nil {
		return nil, err
	}
	release()
	h.ensureWatchdog()
	h.broadcastTask(updated)
	h.scheduleUnits(taskID)
	t, _ := h.store.get(taskID)
	return t, nil
}

// scheduleUnits 依据无上限 DAG 依赖状态派发所有就绪的执行单元（受 MaxConcurrentAgents 信号量节流）。
func (h *workflowHub) scheduleUnits(taskID string) {
	var toLaunch []string
	var launchIntegration func(label string, fn func(ctx context.Context, gen uint64) bool) bool
	var abortIntegration func()

	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if t.Status != wfTaskExecuting || t.ArchivedAt > 0 {
			return errors.New("not executing")
		}
		doneSet := map[string]bool{}
		allDone := len(t.Units) > 0
		for _, u := range t.Units {
			if u.Status == wfUnitDone {
				doneSet[u.ID] = true
			} else {
				allDone = false
			}
		}
		if allDone {
			// 在单一 store 事务内原子认领 executing -> integrating 并同步登记 acceptActive 句柄，
			// 杜绝 pause/resume 看到 integrating 却尚未登记句柄或旧调度用过期 rootCtx 抢占句柄
			launch, abort, ok := h.prepareAcceptancePipeline(taskID, false)
			if !ok {
				return errors.New("acceptance pipeline busy or task op active")
			}
			t.Status = wfTaskIntegrating
			t.ArchitectStep = wfArchAccept
			t.WaitingReason = ""
			t.LastError = ""
			recomputeFeatureStatuses(t)
			launchIntegration = launch
			abortIntegration = abort
			return nil
		}
		for _, u := range t.Units {
			if u.Status != wfUnitQueued && u.Status != wfUnitWaitingDeps {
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
				u.Status = wfUnitQueued
				toLaunch = append(toLaunch, u.ID)
			} else {
				u.Status = wfUnitWaitingDeps
			}
		}
		recomputeFeatureStatuses(t)
		return nil
	})
	if err != nil || t == nil {
		if abortIntegration != nil {
			abortIntegration()
		}
		return
	}
	h.broadcastTask(t)

	if launchIntegration != nil {
		launchIntegration("integration-accept", func(ctx context.Context, gen uint64) bool {
			return h.runIntegrationAndAcceptance(ctx, taskID, gen)
		})
		return
	}

	rootCtx := h.taskContext(taskID)
	for _, unitID := range toLaunch {
		key := taskID + ":" + unitID
		h.mu.Lock()
		if h.taskOps[taskID] != "" || h.unitOps[key] != "" {
			if h.taskOps[taskID] != "" && !h.taskCancelling[taskID] && !h.shuttingDown {
				h.schedulePending[taskID] = true
			}
			h.mu.Unlock()
			continue
		}
		if _, running := h.unitActive[key]; running {
			h.mu.Unlock()
			continue
		}
		uctx, cancel := context.WithCancel(rootCtx)
		tok := randHexStr(8)
		doneCh := make(chan struct{})
		h.unitActive[key] = &wfUnitHandle{token: tok, cancel: cancel, done: doneCh}
		h.mu.Unlock()
		uid := unitID
		if !h.spawnTaskGoroutine(taskID, uid, "unit-"+uid, func() {
			defer func() {
				cancel()
				h.mu.Lock()
				if cur := h.unitActive[key]; cur != nil && cur.token == tok {
					delete(h.unitActive, key)
				}
				h.mu.Unlock()
				close(doneCh)
			}()
			h.runUnitLifecycle(uctx, taskID, uid)
		}) {
			cancel()
			h.mu.Lock()
			if cur := h.unitActive[key]; cur != nil && cur.token == tok {
				delete(h.unitActive, key)
			}
			h.mu.Unlock()
			close(doneCh)
		}
	}
}

func recomputeFeatureStatuses(t *WorkflowTask) {
	for _, f := range t.Features {
		total, done, active, blocked := 0, 0, 0, 0
		for _, u := range t.Units {
			if u.FeatureID != f.ID {
				continue
			}
			total++
			switch u.Status {
			case wfUnitDone:
				done++
			case wfUnitPreparing, wfUnitCoding, wfUnitTesting, wfUnitReviewing, wfUnitAggregating, wfUnitMerging:
				active++
			case wfUnitWaitingHuman, wfUnitEnvironmentBlocked, wfUnitRunnerError, wfUnitMergeConflict:
				blocked++
			}
		}
		switch {
		case total > 0 && done == total:
			f.Status = "done"
		case blocked > 0:
			f.Status = "blocked"
		case active > 0:
			f.Status = "running"
		default:
			f.Status = "pending"
		}
	}
}

// ============================================================================
// 单执行单元完整状态机（互斥开发 ⇄ 测试 ⇄ 多方只读审查 ⇄ 收敛/无损重设 ⇄ 反向合并）
// ============================================================================

func (h *workflowHub) runUnitLifecycle(ctx context.Context, taskID, unitID string) {
	task, ok := h.store.get(taskID)
	if !ok || task.Status != wfTaskExecuting {
		return
	}
	u := task.findUnit(unitID)
	if u == nil || u.Status == wfUnitDone || u.Status == wfUnitCancelled || u.HumanTakeover {
		return
	}

	archText := ""
	if task.ArchArtifactID != "" {
		if b, err := h.store.readArtifact(taskID, task.ArchArtifactID); err == nil {
			archText = string(b)
		}
	}

	conflictRetries := 0

roundLoop:
	for {
		if ctx.Err() != nil {
			return
		}
		task, ok = h.store.get(taskID)
		if !ok || task.Status != wfTaskExecuting {
			return
		}
		u = task.findUnit(unitID)
		if u == nil || u.Status == wfUnitDone || u.Status == wfUnitCancelled || u.HumanTakeover {
			return
		}
		gen := u.Generation

		// Step 1: Preparing（按独立完成标记检查：worktree + setupDone + baselineDone，绝不因目录存在跳过失败的 setup/baseline）
		needPrepare := u.WorktreePath == "" || !isDir(u.WorktreePath) ||
			(len(task.RoleConfig.SetupSteps) > 0 && !u.SetupDone) ||
			(task.RoleConfig.RunBaselineTests && !u.BaselineDone)
		if needPrepare {
			if err := h.prepareUnitWorktree(ctx, taskID, unitID, gen, ""); err != nil {
				if ctx.Err() != nil {
					return
				}
				h.markUnitBlocked(taskID, unitID, gen, wfUnitEnvironmentBlocked, "setup", err.Error())
				return
			}
			task, ok = h.store.get(taskID)
			if !ok || task.Status != wfTaskExecuting || ctx.Err() != nil {
				return
			}
			u = task.findUnit(unitID)
			if u == nil || u.Generation != gen {
				return
			}
		} else if u.BranchName != "" {
			// 复用已有 worktree 前强制校验仓库身份与当前分支，防止人工接管切错分支导致误操作
			if verr := h.git.verifyWorktreeBranch(ctx, task.ProjectPath, u.WorktreePath, u.BranchName); verr != nil {
				if ctx.Err() != nil {
					return
				}
				h.markUnitBlocked(taskID, unitID, gen, wfUnitEnvironmentBlocked, "setup", verr.Error())
				return
			}
		}

		// 检查是否可直接从失败的审查阶段续跑：仅当原候选完全未变化（HEAD == CandidateSHA 且无任何未提交/未跟踪改动）才直接复审
		retryReviewOnly := false
		submitReview := u.FailedPhase == wfPhaseSubmitReview
		if (u.FailedPhase == "reviewing" || (submitReview && unitReviewUnfinished(u))) && u.CandidateSHA != "" && u.WorktreePath != "" && isDir(u.WorktreePath) {
			dirty, derr := h.git.worktreeDirtyLines(ctx, u.WorktreePath)
			curHead, herr := h.git.headSHA(ctx, u.WorktreePath)
			if derr == nil && len(dirty) == 0 && herr == nil && curHead == u.CandidateSHA {
				retryReviewOnly = true
			}
		}
		roundNum := u.CurrentRound
		testLog := ""
		var t *WorkflowTask
		var err error

		if retryReviewOnly {
			if roundNum <= 0 {
				roundNum = 1
			}
			if rd := currentRoundPtr(u); rd != nil && rd.TestArtifactID != "" {
				if b, rerr := h.store.readArtifact(taskID, rd.TestArtifactID); rerr == nil {
					testLog = string(b)
				}
			}
			t, err = h.store.update(taskID, 0, func(t *WorkflowTask) error {
				cu := t.findUnit(unitID)
				if cu == nil || cu.Generation != gen {
					return errors.New("stale generation")
				}
				cu.FailedPhase = ""
				cu.WaitingReason = ""
				cu.LastError = ""
				return nil
			})
			if err != nil || t == nil || ctx.Err() != nil {
				return
			}
			u = t.findUnit(unitID)
			if u == nil {
				return
			}
		} else {
			roundNum = u.CurrentRound + 1

			// 组装本轮反馈（优先读取持久化的 PendingFeedback；若是合并冲突或未关闭 P0/P1 重试则自动补齐）
			feedback := strings.TrimSpace(u.PendingFeedback)
			if submitReview {
				// 接管期间已由人和程序员改完：不再派编码，直接提交 → 测试 → 审查
			} else if feedback == "" && len(u.ConflictFiles) > 0 {
				feedback = buildConflictPrompt(u, task.IntegrationBranch, u.ConflictFiles, randHexStr(8))
			} else if feedback == "" {
				var openLines []string
				for _, iss := range u.OpenIssues {
					if iss.Status == "open" && (iss.Severity == "P0" || iss.Severity == "P1") {
						openLines = append(openLines, fmt.Sprintf("- [%s] (%s) %s:%d %s — %s", iss.ID, iss.Severity, iss.File, iss.Line, iss.Title, iss.Evidence))
					}
				}
				if len(openLines) > 0 {
					feedback = "上一轮仍有以下未关闭的阻断问题（P0/P1），请逐项修复：\n" + strings.Join(openLines, "\n")
				} else if rd := currentRoundPtr(u); rd != nil && rd.Attempt == u.Attempt && rd.Verdict == "" && len(rd.Reviews) > 0 {
					if partialFB, _, _ := buildPartialReviewFeedback(u, rd.Reviews); partialFB != "" {
						feedback = partialFB
					}
				}
			}

			// ---------- Phase A: Developer Coding ----------
			t, err = h.store.update(taskID, 0, func(t *WorkflowTask) error {
				cu := t.findUnit(unitID)
				if cu == nil || cu.Generation != gen {
					return errors.New("unit generation changed")
				}
				cu.CurrentRound = roundNum
				if submitReview {
					// FailedPhase 保留到候选锁定后再清，期间被重启打断时重试仍走交回复查
					cu.Status = wfUnitTesting
					cu.ActiveActor = "system"
					cu.Activity = fmt.Sprintf("第 %d 轮 · 提交接管期间的改动", roundNum)
				} else {
					cu.Status = wfUnitCoding
					cu.ActiveActor = "developer"
					cu.FailedPhase = ""
					cu.Activity = fmt.Sprintf("第 %d 轮编码中", roundNum)
				}
				cu.WaitingReason = ""
				cu.LastError = ""
				if cu.StartedAt == 0 {
					cu.StartedAt = time.Now().UnixMilli()
				}
				cu.Rounds = append(cu.Rounds, &WorkflowRound{
					Round:      roundNum,
					Attempt:    cu.Attempt,
					BaseSHA:    cu.BaseSHA,
					PrevSHA:    cu.PrevReviewedSHA,
					TestStatus: "pending",
					CreatedAt:  time.Now().UnixMilli(),
				})
				recomputeFeatureStatuses(t)
				return nil
			})
			if err != nil || t == nil {
				return
			}
			h.broadcastTask(t)

			u = t.findUnit(unitID)
			if u == nil {
				return
			}
			if !submitReview {
				devEP := t.RoleConfig.Developer
				if u.DevOverride != nil {
					devEP = *u.DevOverride
				}
				nonce := randHexStr(10)
				devPrompt := buildDeveloperPrompt(t, u, archText, nonce, roundNum, feedback)

				turnRes, sessErr := h.sendTurnManaged(ctx, t, unitID, wfRoleDeveloper, unitID, u.WorktreePath, u.DevSessionID, devEP, devPrompt)
				if ctx.Err() != nil {
					return
				}
				if sessErr != nil || turnRes.IsError {
					errMsg := turnRes.Error
					if sessErr != nil && errMsg == "" {
						errMsg = sessErr.Error()
					}
					h.markUnitBlocked(taskID, unitID, gen, wfUnitRunnerError, "coding", "程序员执行失败: "+errMsg)
					return
				}

				// 校验每轮完成令牌 [WF_DONE:<nonce>]，未完整输出则自动追问一次，仍缺失则阻断等待人工确认，绝不提交半成品
				doneToken := "[WF_DONE:" + nonce + "]"
				if !strings.Contains(turnRes.Text, doneToken) {
					tNow, okNow := h.store.get(taskID)
					if !okNow || ctx.Err() != nil {
						return
					}
					uNow := tNow.findUnit(unitID)
					if uNow == nil || uNow.Generation != gen {
						return
					}
					followPrompt := fmt.Sprintf("你上一条回复未附带本轮完成令牌 %s。如果你已完成编码与自检，请确认并原样回复 %s；如果尚未完成，请继续补全后附带该令牌。", doneToken, doneToken)
					turnRes2, sessErr2 := h.sendTurnManaged(ctx, tNow, unitID, wfRoleDeveloper, unitID, uNow.WorktreePath, uNow.DevSessionID, devEP, followPrompt)
					if ctx.Err() != nil {
						return
					}
					if sessErr2 != nil || turnRes2.IsError || !strings.Contains(turnRes2.Text, doneToken) {
						h.markUnitBlocked(taskID, unitID, gen, wfUnitWaitingHuman, "coding", fmt.Sprintf("程序员未输出本轮完成令牌 %s，疑似回复未完整结束，请人工核对后重试", doneToken))
						return
					}
				}
			}

			// 引擎统一执行 git commit 锁定不可变 candidateSHA（严格校验冲突索引项与冲突标记）
			hasMH, mhErr := h.git.hasMergeHead(ctx, u.WorktreePath)
			if mhErr != nil {
				h.markUnitBlocked(taskID, unitID, gen, wfUnitMergeConflict, "coding", "探测 worktree 合并状态失败: "+mhErr.Error())
				return
			}
			allowFinishMerge := len(u.ConflictFiles) > 0 || hasMH
			commitMsg := fmt.Sprintf("workflow(%s/%s): attempt %d round %d", task.ShortID, u.ID, u.Attempt, roundNum)
			candidateSHA, _, commitErr := h.git.stageAndCommitWorktree(ctx, u.WorktreePath, commitMsg, allowFinishMerge)
			if ctx.Err() != nil {
				return
			}
			if commitErr != nil {
				status := wfUnitWaitingHuman
				if allowFinishMerge {
					status = wfUnitMergeConflict
				}
				h.markUnitBlocked(taskID, unitID, gen, status, "coding", "提交 worktree 改动失败: "+commitErr.Error())
				return
			}

			t, err = h.store.update(taskID, 0, func(t *WorkflowTask) error {
				cu := t.findUnit(unitID)
				if cu == nil || cu.Generation != gen {
					return errors.New("stale generation")
				}
				cu.CandidateSHA = candidateSHA
				cu.FailedPhase = ""
				cu.PendingFeedback = ""
				cu.ConflictFiles = nil
				cu.Activity = "提交已锁定 " + shortSHA(candidateSHA)
				if rd := currentRoundPtr(cu); rd != nil {
					rd.CandidateSHA = candidateSHA
				}
				return nil
			})
			if err != nil || t == nil {
				return
			}
			h.broadcastTask(t)

			// ---------- Phase B: Testing（先测后审；测试不过直接打回，不消耗审查额度） ----------
			u = t.findUnit(unitID)
			if u == nil {
				return
			}
			tests := u.ApprovedTests
			if len(tests) == 0 {
				tests = t.RoleConfig.TestSteps
			}
			if len(tests) == 0 {
				t, err = h.store.update(taskID, 0, func(t *WorkflowTask) error {
					cu := t.findUnit(unitID)
					if cu == nil || cu.Generation != gen {
						return errors.New("stale generation")
					}
					if rd := currentRoundPtr(cu); rd != nil {
						rd.TestStatus = "unconfigured"
						rd.TestSummary = "未配置自动化测试命令（标记为未验证）"
					}
					return nil
				})
				if err != nil || t == nil {
					return
				}
				h.broadcastTask(t)
			} else {
				t, err = h.store.update(taskID, 0, func(t *WorkflowTask) error {
					cu := t.findUnit(unitID)
					if cu == nil || cu.Generation != gen {
						return errors.New("stale generation")
					}
					cu.Status = wfUnitTesting
					cu.ActiveActor = "tester"
					cu.Activity = "运行前置自动化测试"
					if rd := currentRoundPtr(cu); rd != nil {
						rd.TestStatus = "running"
					}
					recomputeFeatureStatuses(t)
					return nil
				})
				if err != nil || t == nil {
					return
				}
				h.broadcastTask(t)

				passed, logOut, failedStep := runCommandSteps(ctx, u.WorktreePath, tests)
				if ctx.Err() != nil {
					return
				}
				testLog = logOut
				testArt, _ := h.store.writeArtifact(taskID, "test_log", fmt.Sprintf("%s-a%d-r%d-test.log", u.ID, u.Attempt, roundNum), unitID, roundNum, "text/plain; charset=utf-8", []byte(logOut))

				var testFeedback string
				if !passed {
					tail, _ := truncateTailUTF8(logOut, 6000)
					testFeedback = fmt.Sprintf("前置自动化测试在步骤 `%s` 失败，请先修复测试问题后再提交：\n```\n%s\n```", failedStep, tail)
				}

				t, err = h.store.update(taskID, 0, func(t *WorkflowTask) error {
					cu := t.findUnit(unitID)
					if cu == nil || cu.Generation != gen {
						return errors.New("stale generation")
					}
					if testArt != nil {
						t.Artifacts = append(t.Artifacts, testArt)
					}
					if rd := currentRoundPtr(cu); rd != nil {
						if testArt != nil {
							rd.TestArtifactID = testArt.ID
						}
						if passed {
							rd.TestStatus = "passed"
							rd.TestSummary = "全部测试通过"
						} else {
							rd.TestStatus = "failed"
							rd.TestSummary = "测试失败: " + failedStep
						}
					}
					if !passed {
						cu.FixCount++
						cu.PendingFeedback = testFeedback
					}
					return nil
				})
				if err != nil || t == nil {
					return
				}
				h.broadcastTask(t)

				if !passed {
					u = t.findUnit(unitID)
					if u == nil {
						return
					}
					maxRounds := t.RoleConfig.MaxFixRounds + u.ExtraFixBudget
					if u.FixCount >= maxRounds {
						// 超出测试失败预算：先由架构师兜底诊断指导并重置预算继续修复，兜底次数用完才转人工
						trigger := fmt.Sprintf("前置测试已失败 %d 次，达到最大修复轮次 (%d)", u.FixCount, maxRounds)
						res, aerr := h.escalateToArchitect(ctx, taskID, unitID, gen, trigger, testFeedback, archText, func(cu *WorkflowUnit) {
							cu.FixCount = 0
						})
						if ctx.Err() != nil {
							return
						}
						switch {
						case errors.Is(aerr, errArchBudgetExhausted):
							h.markUnitBlocked(taskID, unitID, gen, wfUnitWaitingHuman, "testing", fmt.Sprintf("前置测试连续失败已达最大修复轮次 (%d)%s，请人工检查测试日志", maxRounds, archExhaustedNote(t.RoleConfig)))
							return
						case errors.Is(aerr, errStaleGeneration):
							return
						case aerr != nil:
							h.markUnitBlocked(taskID, unitID, gen, wfUnitRunnerError, "testing", fmt.Sprintf("前置测试已达最大修复轮次 (%d)，架构师兜底介入失败: %s", maxRounds, aerr.Error()))
							return
						case res.Decision == "redesign":
							if !h.redesignUnit(ctx, taskID, unitID, gen, res.RedesignPlan) {
								return
							}
						}
					}
					continue
				}
			}
		}

		// ---------- Phase C: Multi-Reviewer Parallel Read-Only Review ----------
		if t == nil {
			var ok3 bool
			t, ok3 = h.store.get(taskID)
			if !ok3 {
				return
			}
		}
		enabledRevs := t.RoleConfig.enabledReviewers()
		approvedToMerge := false
		if len(enabledRevs) == 0 {
			approvedToMerge = true
		} else {
			reviewRestarted := false
		reviewLoop:
			for {
				uCur := t.findUnit(unitID)
				if uCur == nil || uCur.Generation != gen {
					return
				}
				reviewRoundNum := uCur.ReviewRound + 1
				outcome, nextFeedback, redesignPlan, blockStatus, blockReason := h.runReviewAndConverge(ctx, t, unitID, gen, roundNum, reviewRoundNum, archText, testLog)
				if ctx.Err() != nil {
					return
				}
				switch outcome {
				case "restart_review":
					if !reviewRestarted {
						reviewRestarted = true
						fresh, okFresh := h.store.get(taskID)
						if !okFresh {
							return
						}
						t = fresh
						if len(t.RoleConfig.enabledReviewers()) == 0 {
							approvedToMerge = true
							break reviewLoop
						}
						continue reviewLoop
					}
					h.markUnitBlocked(taskID, unitID, gen, wfUnitRunnerError, "reviewing", cmp.Or(blockReason, "审查员配置已更新，请重试审查"))
					return
				case "approve":
					approvedToMerge = true
					break reviewLoop
				case "fix":
					if _, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
						cu := t.findUnit(unitID)
						if cu == nil || cu.Generation != gen {
							return errors.New("stale generation")
						}
						cu.PendingFeedback = nextFeedback
						return nil
					}); uerr != nil {
						return
					}
					continue roundLoop
				case "redesign":
					if !h.redesignUnit(ctx, taskID, unitID, gen, redesignPlan) {
						return
					}
					continue roundLoop
				case "cancelled":
					return
				default:
					fp := "reviewing"
					if blockStatus != wfUnitRunnerError {
						fp = "review_changes"
					}
					h.markUnitBlocked(taskID, unitID, gen, blockStatus, fp, blockReason)
					return
				}
			}
		}

		// ---------- Phase D: Reverse Merge + CAS Fast-Forward ----------
		if approvedToMerge {
			t, err = h.store.update(taskID, 0, func(t *WorkflowTask) error {
				cu := t.findUnit(unitID)
				if cu == nil || cu.Generation != gen {
					return errors.New("stale generation")
				}
				cu.Status = wfUnitMerging
				cu.ActiveActor = "system"
				cu.Activity = "反向合并并推进集成分支"
				recomputeFeatureStatuses(t)
				return nil
			})
			if err != nil || t == nil {
				return
			}
			h.broadcastTask(t)

			u = t.findUnit(unitID)
			if u == nil {
				return
			}
			newIntSHA, conflicts, mergeErr := h.git.reverseMergeAndAdvance(ctx, t.ProjectPath, u.WorktreePath, t.IntegrationBranch, u.CandidateSHA, u.ID)
			if ctx.Err() != nil {
				return
			}
			if mergeErr != nil {
				h.markUnitBlocked(taskID, unitID, gen, wfUnitWaitingHuman, "merging", "合并集成分支失败: "+mergeErr.Error())
				return
			}
			if len(conflicts) > 0 {
				conflictRetries++
				conflictPrompt := buildConflictPrompt(u, t.IntegrationBranch, conflicts, randHexStr(8))
				if conflictRetries > 2 {
					_, _ = h.store.update(taskID, 0, func(t *WorkflowTask) error {
						if cu := t.findUnit(unitID); cu != nil && cu.Generation == gen {
							cu.ConflictFiles = conflicts
							cu.PendingFeedback = conflictPrompt
						}
						return nil
					})
					h.markUnitBlocked(taskID, unitID, gen, wfUnitMergeConflict, "merging", "多次尝试解决合并冲突仍未完成，请人工介入: "+strings.Join(conflicts, ", "))
					return
				}
				t, err = h.store.update(taskID, 0, func(t *WorkflowTask) error {
					cu := t.findUnit(unitID)
					if cu == nil || cu.Generation != gen {
						return errors.New("stale generation")
					}
					cu.Status = wfUnitMergeConflict
					cu.ConflictFiles = conflicts
					cu.PendingFeedback = conflictPrompt
					cu.Activity = fmt.Sprintf("等待解决 %d 个合并冲突", len(conflicts))
					recomputeFeatureStatuses(t)
					return nil
				})
				if err != nil || t == nil {
					return
				}
				h.broadcastTask(t)
				continue
			}

			// 合并成功！释放程序员常驻进程，保留会话引用与全部产物
			h.closeSession(taskID, unitID)
			t, err = h.store.update(taskID, 0, func(t *WorkflowTask) error {
				cu := t.findUnit(unitID)
				if cu == nil || cu.Generation != gen {
					return errors.New("stale generation")
				}
				t.IntegrationSHA = newIntSHA
				cu.Generation++
				cu.Status = wfUnitDone
				cu.ActiveActor = "none"
				cu.NeedsHumanDecision = false
				cu.Activity = "已合入 " + t.IntegrationBranch
				cu.ConflictFiles = nil
				cu.PendingFeedback = ""
				cu.FailedPhase = ""
				cu.FinishedAt = time.Now().UnixMilli()
				recomputeFeatureStatuses(t)
				return nil
			})
			if err != nil || t == nil {
				return
			}
			h.broadcastTask(t)
			h.scheduleUnits(taskID)
			return
		}
	}
}

func (h *workflowHub) prepareUnitWorktree(ctx context.Context, taskID, unitID string, gen int, fromSHA string) error {
	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		u := t.findUnit(unitID)
		if u == nil {
			return os.ErrNotExist
		}
		if gen > 0 && u.Generation != gen {
			return errors.New("stale generation")
		}
		u.Status = wfUnitPreparing
		u.ActiveActor = "system"
		u.Activity = "创建独立 worktree 并准备环境"
		recomputeFeatureStatuses(t)
		return nil
	})
	if err != nil || t == nil {
		return err
	}
	h.broadcastTask(t)

	u := t.findUnit(unitID)
	if u == nil {
		return os.ErrNotExist
	}
	wtDir := u.WorktreePath
	if wtDir == "" || !isDir(wtDir) {
		startSHA := fromSHA
		if startSHA == "" {
			startSHA = u.CheckpointSHA
		}
		if startSHA == "" {
			var rerr error
			startSHA, rerr = h.git.refSHA(ctx, t.ProjectPath, t.IntegrationBranch)
			if rerr != nil {
				startSHA = t.BaseSHA
			}
		}
		br, createdDir, cerr := h.git.createAttemptWorktree(ctx, h.s.cfg.Root, t.ProjectPath, t.Project, t.ShortID, u.ID, u.Seq, u.Attempt, startSHA)
		if cerr != nil {
			return fmt.Errorf("创建 worktree 失败: %w", cerr)
		}
		wtDir = createdDir
		t, err = h.store.update(taskID, 0, func(t *WorkflowTask) error {
			cu := t.findUnit(unitID)
			if cu == nil || (gen > 0 && cu.Generation != gen) {
				return errors.New("stale generation")
			}
			cu.BranchName = br
			cu.WorktreePath = wtDir
			cu.BaseSHA = startSHA
			cu.CheckpointSHA = startSHA
			return nil
		})
		if err != nil || t == nil {
			return err
		}
		h.broadcastTask(t)
		u = t.findUnit(unitID)
		if u == nil {
			return os.ErrNotExist
		}
	} else if u.BranchName != "" {
		if verr := h.git.verifyWorktreeBranch(ctx, t.ProjectPath, wtDir, u.BranchName); verr != nil {
			return verr
		}
	}

	// 环境准备 SetupSteps（独立持久化 SetupDone，失败后重试绝不跳过）
	if len(t.RoleConfig.SetupSteps) > 0 && !u.SetupDone {
		ok, logOut, failedStep := runCommandSteps(ctx, wtDir, t.RoleConfig.SetupSteps)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		art, _ := h.store.writeArtifact(taskID, "test_log", fmt.Sprintf("%s-a%d-setup.log", u.ID, u.Attempt), unitID, 0, "text/plain; charset=utf-8", []byte(logOut))
		t2, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			cu := t.findUnit(unitID)
			if cu == nil || (gen > 0 && cu.Generation != gen) {
				return errors.New("stale generation")
			}
			if art != nil {
				t.Artifacts = append(t.Artifacts, art)
			}
			if ok {
				cu.SetupDone = true
			}
			return nil
		})
		if uerr != nil || t2 == nil {
			return uerr
		}
		t = t2
		u = t.findUnit(unitID)
		if !ok {
			return fmt.Errorf("worktree 环境准备失败 (%s)，请检查 setup 日志（未消耗修复轮次）", failedStep)
		}
	}
	// 可选基线测试冒烟（独立持久化 BaselineDone，失败后重试绝不跳过）
	tests := u.ApprovedTests
	if len(tests) == 0 {
		tests = t.RoleConfig.TestSteps
	}
	if t.RoleConfig.RunBaselineTests && !u.BaselineDone && len(tests) > 0 {
		ok, logOut, failedStep := runCommandSteps(ctx, wtDir, tests)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		art, _ := h.store.writeArtifact(taskID, "test_log", fmt.Sprintf("%s-a%d-baseline.log", u.ID, u.Attempt), unitID, 0, "text/plain; charset=utf-8", []byte(logOut))
		_, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			cu := t.findUnit(unitID)
			if cu == nil || (gen > 0 && cu.Generation != gen) {
				return errors.New("stale generation")
			}
			if art != nil {
				t.Artifacts = append(t.Artifacts, art)
			}
			if ok {
				cu.BaselineDone = true
			}
			return nil
		})
		if uerr != nil {
			return uerr
		}
		if !ok {
			return fmt.Errorf("干净 worktree 基线测试即失败 (%s)，判定为环境阻塞（未消耗修复轮次）", failedStep)
		}
	}
	return nil
}

// redesignUnit 无损重设：关闭旧程序员会话 → 保留旧分支/worktree → 写入 PendingFeedback 并进入 attempt+1（循环顶部自动 prepare）。
// 返回 false 表示已转人工或任务已取消，调用方应结束本单元循环。
func (h *workflowHub) redesignUnit(ctx context.Context, taskID, unitID string, gen int, redesignPlan string) bool {
	h.closeSession(taskID, unitID)
	nextPlan := "上一轮方向偏离，已无损保留失败分支并从基线重开新工作区。请严格按以下重新设计方案实现：\n\n" + redesignPlan
	if err := h.supersedeAndCreateNextAttempt(ctx, taskID, unitID, gen, nextPlan); err != nil {
		if ctx.Err() == nil {
			_, _ = h.store.update(taskID, 0, func(t *WorkflowTask) error {
				if cu := t.findUnit(unitID); cu != nil && cu.Generation == gen {
					cu.PendingFeedback = nextPlan
				}
				return nil
			})
			h.markUnitBlocked(taskID, unitID, gen, wfUnitWaitingHuman, "review_changes", err.Error())
		}
		return false
	}
	return true
}

// supersedeAndCreateNextAttempt 无损保全旧 attempt 分支与 worktree，将重设方案写入 PendingFeedback 并推进至 attempt+1；
// 新 worktree 与 setup 交由后台 runUnitLifecycle 异步准备，避免阻塞 HTTP 请求。
func (h *workflowHub) supersedeAndCreateNextAttempt(ctx context.Context, taskID, unitID string, expectedGen int, redesignPlan string) error {
	task, ok := h.store.get(taskID)
	if !ok {
		return os.ErrNotExist
	}
	u := task.findUnit(unitID)
	if u == nil {
		return os.ErrNotExist
	}
	if u.Status == wfUnitDone {
		return errors.New("该单元已完成合入，无法重设")
	}
	if u.RollbackCount >= task.RoleConfig.MaxRollbacks {
		return fmt.Errorf("单元 %s 已达到最大止损重设次数 (%d)，请人工审阅方案", u.ID, task.RoleConfig.MaxRollbacks)
	}
	// 完整保全旧工作区现场前强制校验仓库身份与预期分支，防止人工切到错误分支后被自动暂存提交
	oldHead := u.CandidateSHA
	if u.WorktreePath != "" && isDir(u.WorktreePath) {
		if u.BranchName != "" {
			if verr := h.git.verifyWorktreeBranch(ctx, task.ProjectPath, u.WorktreePath, u.BranchName); verr != nil {
				return fmt.Errorf("保全旧 attempt 现场前分支校验失败，已保留原目录禁止提交: %w", verr)
			}
		} else if verr := h.git.verifyWorktreeRepo(ctx, task.ProjectPath, u.WorktreePath); verr != nil {
			return fmt.Errorf("保全旧 attempt 现场前仓库身份校验失败，已保留原目录禁止提交: %w", verr)
		}
		if sha, _, err := h.git.stageAndCommitWorktree(ctx, u.WorktreePath, fmt.Sprintf("workflow: preserve superseded attempt %d", u.Attempt), false); err == nil && sha != "" {
			oldHead = sha
		}
	}
	checkpoint := u.CheckpointSHA
	if checkpoint == "" {
		checkpoint = u.BaseSHA
	}
	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		cu := t.findUnit(unitID)
		if cu == nil {
			return os.ErrNotExist
		}
		if cu.Status == wfUnitDone {
			return errors.New("该单元已完成合入，无法重设")
		}
		if expectedGen > 0 && cu.Generation != expectedGen {
			return errors.New("stale generation")
		}
		cu.SupersededAttempt = append(cu.SupersededAttempt, WorkflowAttempt{
			Attempt:      cu.Attempt,
			BranchName:   cu.BranchName,
			WorktreePath: cu.WorktreePath,
			HeadSHA:      oldHead,
			Reason:       "方向偏离或人工重设，无损保留旧现场并重新设计",
			RedesignPlan: redesignPlan,
			SupersededAt: time.Now().UnixMilli(),
		})
		cu.Attempt++
		cu.RollbackCount++
		cu.Generation++
		cu.CurrentRound = 0
		cu.ReviewRound = 0
		cu.FixCount = 0
		cu.ExtraFixBudget = 0
		cu.SetupDone = false
		cu.BaselineDone = false
		cu.FailedPhase = ""
		cu.PendingFeedback = redesignPlan
		cu.ConflictFiles = nil
		cu.CheckpointSHA = checkpoint
		cu.BaseSHA = checkpoint
		cu.PrevReviewedSHA = ""
		cu.CandidateSHA = ""
		cu.DevSessionID = ""
		cu.TerminalChatID = ""
		cu.WorktreePath = ""
		cu.BranchName = ""
		cu.OpenIssues = nil
		return nil
	})
	if err != nil {
		return err
	}
	h.broadcastTask(t)
	return nil
}

func (h *workflowHub) runReviewAndConverge(ctx context.Context, task *WorkflowTask, unitID string, gen, codingRoundNum, reviewRoundNum int, archText, testLog string) (outcome, nextFeedback, redesignPlan, blockStatus, blockReason string) {
	u := task.findUnit(unitID)
	if u == nil {
		return "cancelled", "", "", "", ""
	}
	enabled := task.RoleConfig.enabledReviewers()

	// 准备只读审查快照（严格校验父目录边界，绝不还原软链）
	snapParent := filepath.Join(h.store.taskDir(task.ID), "snapshots")
	snapDir := filepath.Join(snapParent, fmt.Sprintf("%s-a%d-r%d-%s", u.ID, u.Attempt, reviewRoundNum, randHexStr(4)))
	if err := h.git.exportFrozenSnapshot(ctx, task.ProjectPath, u.CandidateSHA, snapParent, snapDir); err != nil {
		if ctx.Err() != nil {
			return "cancelled", "", "", "", ""
		}
		return "block", "", "", wfUnitRunnerError, "导出只读审查快照失败: " + err.Error()
	}
	defer os.RemoveAll(snapDir)

	diffFrom := u.BaseSHA
	if reviewRoundNum >= 2 && u.PrevReviewedSHA != "" {
		diffFrom = u.PrevReviewedSHA
	}
	diffStat, diffPatch, err := h.git.unitDiffText(ctx, task.ProjectPath, task.IntegrationBranch, diffFrom, u.CandidateSHA, 200<<10)
	if err != nil {
		if ctx.Err() != nil {
			return "cancelled", "", "", "", ""
		}
		return "block", "", "", wfUnitRunnerError, "计算审查 diff 失败: " + err.Error()
	}
	prompt := buildReviewerPrompt(task, u, reviewRoundNum, archText, diffStat, diffPatch, testLog)

	// 收集本轮 R>=2 需要逐项复核的未关闭 P0/P1 ID
	var requiredOpenIDs []string
	if reviewRoundNum >= 2 {
		for _, iss := range u.OpenIssues {
			if iss.Status == "open" && (iss.Severity == "P0" || iss.Severity == "P1") {
				requiredOpenIDs = append(requiredOpenIDs, iss.ID)
			}
		}
	}

	// 初始化本轮所有审查槽位为 queued
	initRevs := make([]*WorkflowReview, 0, len(enabled))
	for _, slot := range enabled {
		initRevs = append(initRevs, &WorkflowReview{
			ID:           "rev-" + randHexStr(8),
			SlotID:       slot.ID,
			SlotName:     slot.Name,
			Agent:        normAgent(slot.Role.Agent),
			Model:        slot.Role.Model,
			Effort:       slot.Role.Effort,
			CandidateSHA: u.CandidateSHA,
			Status:       "queued",
		})
	}
	t, uerr := h.store.update(task.ID, 0, func(t *WorkflowTask) error {
		cu := t.findUnit(unitID)
		if cu == nil || cu.Generation != gen {
			return errors.New("stale generation")
		}
		cu.Status = wfUnitReviewing
		cu.ActiveActor = "reviewer"
		cu.Activity = fmt.Sprintf("第 %d 轮 · %d 方只读并行审查", reviewRoundNum, len(enabled))
		if rd := currentRoundPtr(cu); rd != nil {
			rd.Reviews = initRevs
		}
		recomputeFeatureStatuses(t)
		return nil
	})
	if uerr != nil || t == nil {
		return "cancelled", "", "", "", ""
	}
	h.broadcastTask(t)

	// 并行拉起 K 个独立无头只读审查员（受并发槽位池节流）；rerun=true 表示审查员异常后的自动重跑
	results := make([]*WorkflowReview, len(enabled))
	runSlot := func(idx int, sl ReviewerSlot, baseRev *WorkflowReview, rerun bool) {
		rv := *baseRev
		defer func() {
			if r := recover(); r != nil {
				log.Printf("workflow reviewer panic recovered [task=%s unit=%s slot=%s]: %v", task.ID, unitID, sl.ID, r)
				rv.Status = "error"
				rv.Error = fmt.Sprintf("审查执行器内部异常已恢复: %v", r)
				rv.FinishedAt = time.Now().UnixMilli()
				results[idx] = &rv
				h.updateSingleReview(task.ID, unitID, gen, codingRoundNum, &rv)
			}
		}()
		if err := h.slots.acquire(ctx, task.RoleConfig.MaxConcurrentAgents); err != nil {
			rv.Status = "error"
			rv.Error = err.Error()
			results[idx] = &rv
			return
		}
		defer h.slots.release()

		rv.Status = "running"
		rv.StartedAt = time.Now().UnixMilli()
		h.updateSingleReview(task.ID, unitID, gen, codingRoundNum, &rv)

		var out HeadlessReviewOutput
		var runErr error
		for revTry := 1; revTry <= 2; revTry++ {
			out, runErr = h.factory.RunHeadlessJSON(ctx, HeadlessReviewOpts{
				WorkDir:       snapDir,
				Endpoint:      sl.Role,
				Prompt:        prompt,
				Schema:        wfReviewSchemaJSON,
				Timeout:       15 * time.Minute,
				AgyExtraAllow: h.effectiveAgyExtraAllow(task.ID, task),
			})
			if runErr == nil || ctx.Err() != nil {
				break
			}
			if _, okRetry := workflowTransientRetryable(sl.Role.Agent, runErr.Error()); !okRetry || revTry >= 2 {
				break
			}
			if serr := workflowSleepCtx(ctx, h.retryBackoff(revTry)); serr != nil {
				runErr = serr
				break
			}
		}
		rv.FinishedAt = time.Now().UnixMilli()
		if out.RawLog != "" {
			logName := fmt.Sprintf("%s-a%d-r%d-%s.log", u.ID, u.Attempt, reviewRoundNum, sl.ID)
			if rerun {
				logName = fmt.Sprintf("%s-a%d-r%d-%s-rerun.log", u.ID, u.Attempt, reviewRoundNum, sl.ID)
			}
			if art, aerr := h.store.writeArtifact(task.ID, "review_raw", logName, unitID, codingRoundNum, "text/plain; charset=utf-8", []byte(out.RawLog)); aerr == nil && art != nil {
				rv.LogArtifactID = art.ID
				_, _ = h.store.update(task.ID, 0, func(t *WorkflowTask) error {
					t.Artifacts = append(t.Artifacts, art)
					return nil
				})
			}
		}
		if runErr != nil {
			rv.Status = "error"
			rv.Error = runErr.Error()
			if rerun {
				rv.Error = "自动重跑 1 次仍失败: " + rv.Error
			}
		} else {
			reqOpenSet := map[string]bool{}
			for _, reqID := range requiredOpenIDs {
				reqOpenSet[reqID] = true
			}
			var parsed ReviewResultDoc
			if err := json.Unmarshal(out.StructuredOutput, &parsed); err != nil {
				rv.Status = "error"
				rv.Error = "审查 JSON 格式不合法: " + err.Error()
			} else if verr := validateReviewResultDocWithOpen(&parsed, reqOpenSet); verr != nil {
				rv.Status = "error"
				rv.Error = "审查结果校验失败: " + verr.Error()
			} else {
				// R>=2 复核覆盖率校验：每方审查员必须逐项评估上轮所有未关闭 P0/P1，禁止漏报混过
				var missing []string
				if len(requiredOpenIDs) > 0 {
					seenRes := map[string]bool{}
					for _, r := range parsed.IssueResolutions {
						if r.Status == "fixed" || r.Status == "not_fixed" {
							seenRes[r.IssueID] = true
						}
					}
					for _, reqID := range requiredOpenIDs {
						if !seenRes[reqID] {
							missing = append(missing, reqID)
						}
					}
				}
				if len(missing) > 0 {
					rv.Status = "error"
					rv.Error = "第 2+ 轮复审漏报待核验问题: " + strings.Join(missing, ", ")
				} else {
					rv.Status = "done"
					rv.Verdict = parsed.Verdict
					rv.ScopeNote = parsed.ScopeNote
					rv.RedesignPlan = parsed.RedesignPlan
					rv.IssueResolutions = parsed.IssueResolutions
					for j, iss := range parsed.Issues {
						rv.Issues = append(rv.Issues, WorkflowIssue{
							ID:       fmt.Sprintf("%s-r%d-%d", sl.ID, reviewRoundNum, j+1),
							Severity: strings.ToUpper(strings.TrimSpace(iss.Severity)),
							File:     iss.File,
							Line:     iss.Line,
							Title:    iss.Title,
							Evidence: iss.Evidence,
							FixHint:  iss.FixHint,
							Sources:  []string{sl.Name},
						})
					}
				}
			}
		}
		results[idx] = &rv
		h.updateSingleReview(task.ID, unitID, gen, codingRoundNum, &rv)
	}
	runSlots := func(idxs []int, rerun bool) {
		var wg sync.WaitGroup
		for _, i := range idxs {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				runSlot(idx, enabled[idx], initRevs[idx], rerun)
			}(i)
		}
		wg.Wait()
	}
	allIdx := make([]int, len(enabled))
	for i := range allIdx {
		allIdx[i] = i
	}
	runSlots(allIdx, false)
	if ctx.Err() != nil {
		return "cancelled", "", "", "", ""
	}

	// ---------- Phase C2: 确定性汇聚与收敛裁决 ----------
	// 1. 完整性校验：审查员失败/超时/结构非法/漏报复核时绝不误判通过。
	//    已完成的审查员已明确发现阻断项 → 这一轮怎么都过不了，直接按已有意见转修复，失败的审查员下一轮照常重审；
	//    已完成的都没发现阻断项 → 缺了失败那位就没法判通过，先只重跑失败的审查员一次，仍失败才转 runner_error。
	for i := range results {
		if results[i] == nil {
			rv := *initRevs[i]
			rv.Status = "error"
			rv.Error = "审查员未返回结果"
			results[i] = &rv
		}
	}
	if failedIdx := failedReviewIdx(results); len(failedIdx) > 0 && completedReviewBlockers(results, u.OpenIssues) == 0 {
		// 若运行期间用户已同步修改了该任务的审查员配置（例如把故障的 Claude 换成了 OpenCode），
		// 不要继续重跑已经禁用/替换掉的旧审查员，直接改用最新审查员配置重审本轮。
		if freshTask, okFresh := h.store.get(task.ID); okFresh && !sameReviewerSlots(enabled, freshTask.RoleConfig.enabledReviewers()) {
			log.Printf("workflow 单元 %s 第 %d 轮审查期间审查员配置已更新，改用最新审查员重审", unitID, reviewRoundNum)
			return "restart_review", "", "", "", ""
		}
		log.Printf("workflow 单元 %s 第 %d 轮审查有 %d 位审查员异常且其余未发现阻断项，自动重跑异常审查员一次", unitID, reviewRoundNum, len(failedIdx))
		runSlots(failedIdx, true)
		if ctx.Err() != nil {
			return "cancelled", "", "", "", ""
		}
	}
	var failedSlots []string
	var redesignRevs []*WorkflowReview
	for _, rv := range results {
		if rv.Status != "done" {
			failedSlots = append(failedSlots, fmt.Sprintf("%s(%s)", rv.SlotName, oneLine(rv.Error, 200)))
			continue
		}
		if rv.Verdict == "rollback_and_redesign" {
			redesignRevs = append(redesignRevs, rv)
		}
	}
	partialReviewNote := ""
	if len(failedSlots) > 0 && completedReviewBlockers(results, u.OpenIssues) > 0 {
		log.Printf("workflow 单元 %s 第 %d 轮审查有审查员异常，但已完成审查员已发现阻断项，按已有意见继续修复: %s", unitID, reviewRoundNum, strings.Join(failedSlots, "; "))
		partialReviewNote = formatPartialReviewNote(failedSlots)
	} else if len(failedSlots) > 0 {
		partialNote := ""
		if taskNow, ok := h.store.get(task.ID); ok {
			if uNow := taskNow.findUnit(unitID); uNow != nil && uNow.Generation == gen {
				if partialFB, p0, p1 := buildPartialReviewFeedback(uNow, results); partialFB != "" {
					partialNote = fmt.Sprintf("；已完成审查员已发现 %d P0 / %d P1（已保留到待修复反馈，若转入编码将自动附带）", p0, p1)
					_, _ = h.store.update(task.ID, 0, func(t *WorkflowTask) error {
						if cu := t.findUnit(unitID); cu != nil && cu.Generation == gen {
							cu.PendingFeedback = partialFB
						}
						return nil
					})
				}
			}
		}
		return "block", "", "", wfUnitRunnerError, "部分审查员执行异常（未判通过，点击「重试」将直接对原候选提交重跑审查）: " + strings.Join(failedSlots, "; ") + partialNote
	}

	// 2. 合并稳定 issue_id，R>=2 冻结 P2
	taskNow, ok := h.store.get(task.ID)
	if !ok {
		return "cancelled", "", "", "", ""
	}
	uNow := taskNow.findUnit(unitID)
	if uNow == nil || uNow.Generation != gen {
		return "cancelled", "", "", "", ""
	}
	mergedIssues, p0, p1, p2 := aggregateRoundIssues(uNow.OpenIssues, results, reviewRoundNum)

	summaryMD := formatReviewSummaryMarkdown(uNow, reviewRoundNum, results, mergedIssues, p0, p1, p2) + partialReviewNote
	sumArt, _ := h.store.writeArtifact(task.ID, "review_summary", fmt.Sprintf("%s-a%d-r%d-summary.md", uNow.ID, uNow.Attempt, reviewRoundNum), unitID, codingRoundNum, "text/markdown; charset=utf-8", []byte(summaryMD))

	approveAndPersist := func() (string, string, string, string, string) {
		if len(failedSlots) > 0 {
			// 兜底：有审查员没给出结论时绝不判通过
			return "block", "", "", wfUnitRunnerError, "部分审查员执行异常（未判通过，点击「重试」将直接对原候选提交重跑审查）: " + strings.Join(failedSlots, "; ")
		}
		t, err := h.store.update(task.ID, 0, func(t *WorkflowTask) error {
			cu := t.findUnit(unitID)
			if cu == nil || cu.Generation != gen {
				return errors.New("stale generation")
			}
			cu.OpenIssues = mergedIssues
			cu.ReviewRound = reviewRoundNum
			cu.PrevReviewedSHA = cu.CandidateSHA
			cu.PendingFeedback = ""
			if sumArt != nil {
				t.Artifacts = append(t.Artifacts, sumArt)
			}
			if rd := currentRoundPtr(cu); rd != nil {
				rd.Reviews = results
				rd.Verdict = "approve"
				rd.P0Count, rd.P1Count, rd.P2Count = p0, p1, p2
				if sumArt != nil {
					rd.SummaryArtID = sumArt.ID
				}
				rd.FinishedAt = time.Now().UnixMilli()
			}
			return nil
		})
		if err != nil || t == nil {
			return "cancelled", "", "", "", ""
		}
		h.broadcastTask(t)
		return "approve", "", "", "", ""
	}

	// 3. 优先级一：无重设提议且 0 P0 且 0 P1 → 立刻批准通过（绝不在最后一轮误止损）
	if p0 == 0 && p1 == 0 && len(redesignRevs) == 0 {
		return approveAndPersist()
	}

	// 4. 优先级二：任意审查员提议 rollback_and_redesign → 必须升级架构师裁决（即使无 issues 也不跳过仲裁；仲裁失败绝不误判通过）
	if len(redesignRevs) > 0 {
		curRd := &WorkflowRound{Round: reviewRoundNum, Reviews: results}
		decision, rPlan, arbErr := h.arbitrateRedesign(ctx, taskNow, uNow, curRd, snapDir)
		if ctx.Err() != nil {
			return "cancelled", "", "", "", ""
		}
		if arbErr != nil {
			if p0 == 0 && p1 == 0 {
				return "block", "", "", wfUnitRunnerError, "架构师重设仲裁失败（未判通过，点击「重试」将对原候选重跑审查）: " + arbErr.Error()
			}
			// 仲裁重试后仍失败但仍有阻断项：既不判通过也不重设，按审查意见在当前分支继续修复，
			// 重设建议附在反馈里供参考；之后的轮次预算 / 震荡检测照常生效（超限会再由架构师兜底）。
			log.Printf("workflow 单元 %s 架构师仲裁失败，按审查意见继续修复: %v", unitID, arbErr)
			summaryMD += formatUnarbitratedRedesign(redesignRevs, arbErr)
		} else if decision == "confirm_redesign" {
			rollbacksLeft := taskNow.RoleConfig.MaxRollbacks - uNow.RollbackCount
			t, err := h.store.update(task.ID, 0, func(t *WorkflowTask) error {
				cu := t.findUnit(unitID)
				if cu == nil || cu.Generation != gen {
					return errors.New("stale generation")
				}
				cu.OpenIssues = mergedIssues
				cu.ReviewRound = reviewRoundNum
				if sumArt != nil {
					t.Artifacts = append(t.Artifacts, sumArt)
				}
				if rd := currentRoundPtr(cu); rd != nil {
					rd.Reviews = results
					rd.Verdict = "redesign"
					rd.P0Count, rd.P1Count, rd.P2Count = p0, p1, p2
					rd.RedesignPlan = rPlan
					if sumArt != nil {
						rd.SummaryArtID = sumArt.ID
					}
					rd.FinishedAt = time.Now().UnixMilli()
				}
				return nil
			})
			if err != nil || t == nil {
				return "cancelled", "", "", "", ""
			}
			h.broadcastTask(t)
			if rollbacksLeft <= 0 {
				// 重设次数已用完：交给架构师兜底，在当前分支上按重设方向给出指导继续修复；兜底也用完才沿用原逻辑转人工
				trigger := fmt.Sprintf("架构师仲裁确认需重设，但已达最大无损重设次数 (%d)", taskNow.RoleConfig.MaxRollbacks)
				findings := summaryMD + "\n\n## 仲裁给出的重设方案（重设次数已用完，需在当前分支上落地）\n" + rPlan
				if out, ok := h.continueWithArchGuidance(ctx, task.ID, unitID, gen, reviewRoundNum, trigger, findings, archText); ok {
					return out.outcome, out.feedback, out.redesignPlan, out.blockStatus, out.blockReason
				}
			}
			return "redesign", "", rPlan, "", ""
		}
		// 架构师否决重设后若确实无 P0/P1，则正常批准通过
		if p0 == 0 && p1 == 0 {
			return approveAndPersist()
		}
	}

	// 落盘本轮审查结果与未关闭问题
	t, err = h.store.update(task.ID, 0, func(t *WorkflowTask) error {
		cu := t.findUnit(unitID)
		if cu == nil || cu.Generation != gen {
			return errors.New("stale generation")
		}
		cu.OpenIssues = mergedIssues
		cu.ReviewRound = reviewRoundNum
		cu.PrevReviewedSHA = cu.CandidateSHA
		if sumArt != nil {
			t.Artifacts = append(t.Artifacts, sumArt)
		}
		if rd := currentRoundPtr(cu); rd != nil {
			rd.Reviews = results
			rd.Verdict = "request_changes"
			rd.P0Count, rd.P1Count, rd.P2Count = p0, p1, p2
			if sumArt != nil {
				rd.SummaryArtID = sumArt.ID
			}
			rd.FinishedAt = time.Now().UnixMilli()
		}
		return nil
	})
	if err != nil || t == nil {
		return "cancelled", "", "", "", ""
	}
	h.broadcastTask(t)

	// 5. 优先级三：检查有效审查轮次预算与连续两轮未收敛震荡
	uAfter := t.findUnit(unitID)
	if uAfter == nil {
		return "cancelled", "", "", "", ""
	}
	maxRounds := t.RoleConfig.MaxFixRounds + uAfter.ExtraFixBudget
	overBudget := reviewRoundNum >= maxRounds
	if overBudget || isOscillating(uAfter.Rounds, uAfter.Attempt) {
		_, _ = h.store.update(task.ID, 0, func(t *WorkflowTask) error {
			if cu := t.findUnit(unitID); cu != nil && cu.Generation == gen {
				cu.PendingFeedback = summaryMD
			}
			return nil
		})
		trigger := fmt.Sprintf("已达最大修复轮次 (%d)，仍剩余 %d P0 / %d P1", maxRounds, p0, p1)
		humanReason := fmt.Sprintf("已达最大修复轮次 (%d)，仍剩余 %d P0 / %d P1%s，请人工查看三方审查报告决定继续或调整方案", maxRounds, p0, p1, archExhaustedNote(t.RoleConfig))
		if !overBudget {
			trigger = fmt.Sprintf("连续两轮未关闭 P0/P1 未减少（当前 %d P0 / %d P1），触发防发散止损", p0, p1)
			humanReason = fmt.Sprintf("检测到连续两轮未关闭 P0/P1 集合未缩小（当前 %d P0 / %d P1），已触发防发散止损%s，请决定重设方案或人工介入", p0, p1, archExhaustedNote(t.RoleConfig))
		}
		if out, ok := h.continueWithArchGuidance(ctx, task.ID, unitID, gen, reviewRoundNum, trigger, summaryMD, archText); ok {
			return out.outcome, out.feedback, out.redesignPlan, out.blockStatus, out.blockReason
		}
		return "block", "", "", wfUnitWaitingHuman, humanReason
	}
	return "fix", summaryMD, "", "", ""
}

func (h *workflowHub) updateSingleReview(taskID, unitID string, gen, codingRoundNum int, rv *WorkflowReview) {
	cp := *rv
	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		u := t.findUnit(unitID)
		if u == nil || (gen > 0 && u.Generation != gen) {
			return errors.New("stale generation")
		}
		for _, rd := range u.Rounds {
			if rd.Round == codingRoundNum && rd.Attempt == u.Attempt {
				for i, cur := range rd.Reviews {
					if cur.SlotID == cp.SlotID {
						rd.Reviews[i] = &cp
						return nil
					}
				}
			}
		}
		return nil
	})
	if err == nil && t != nil {
		h.broadcastTask(t)
	}
}

// wfArchitectHeadlessTimeout 架构师无头调用（仲裁 / 兜底指导 / 终验）单次时限：
// 架构师通常是高推理强度模型，还要读快照里的代码，5~10 分钟不够用。
const wfArchitectHeadlessTimeout = 15 * time.Minute

var (
	errArchBudgetExhausted = errors.New("架构师兜底介入次数已用完")
	errStaleGeneration     = errors.New("stale generation")
)

// archExhaustedNote 转人工提示里补充架构师兜底已用完的说明（兜底关闭时为空）。
func archExhaustedNote(cfg WorkflowPresetConfig) string {
	if n := cfg.archInterventionLimit(); n > 0 {
		return fmt.Sprintf("，架构师兜底介入 %d 次后仍未收敛", n)
	}
	return ""
}

type archGuidanceDoc struct {
	Decision     string `json:"decision"`
	Diagnosis    string `json:"diagnosis"`
	Guidance     string `json:"guidance"`
	RedesignPlan string `json:"redesign_plan"`
}

type archGuidanceResult struct {
	Decision     string // continue_fix | redesign
	Feedback     string // continue_fix：投递给下一轮程序员的完整反馈（问题清单 + 架构师指导）
	RedesignPlan string // redesign：交给 redesignUnit 的新方案
}

// escalateToArchitect 在修复轮次/测试失败预算用尽、触发防发散止损或重设次数用尽时，由架构师只读诊断并给出继续修复指导或重设方案，
// 代替直接转人工。onContinue 在 continue_fix 时于同一次落盘中执行（用于重置轮次预算）。
// 返回 errArchBudgetExhausted 表示兜底次数已用完或已关闭，调用方应沿用原逻辑转人工；errStaleGeneration 表示单元已被并发变更。
func (h *workflowHub) escalateToArchitect(ctx context.Context, taskID, unitID string, gen int, trigger, findings, archText string, onContinue func(cu *WorkflowUnit)) (*archGuidanceResult, error) {
	task, ok := h.store.get(taskID)
	if !ok {
		return nil, errStaleGeneration
	}
	u := task.findUnit(unitID)
	if u == nil || u.Generation != gen {
		return nil, errStaleGeneration
	}
	limit := task.RoleConfig.archInterventionLimit()
	if u.ArchInterventions >= limit {
		return nil, errArchBudgetExhausted
	}
	no := u.ArchInterventions + 1

	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		cu := t.findUnit(unitID)
		if cu == nil || cu.Generation != gen {
			return errStaleGeneration
		}
		cu.Status = wfUnitAggregating
		cu.ActiveActor = "architect"
		cu.Activity = fmt.Sprintf("架构师兜底介入（%d/%d）：诊断未收敛原因", no, limit)
		recomputeFeatureStatuses(t)
		return nil
	})
	if err != nil || t == nil {
		return nil, errStaleGeneration
	}
	h.broadcastTask(t)
	u = t.findUnit(unitID)
	if u == nil {
		return nil, errStaleGeneration
	}

	// 架构师在锁定提交的只读快照中查看代码，并拿到本 attempt 的累计 diff
	workDir := ""
	if u.CandidateSHA != "" {
		snapParent := filepath.Join(h.store.taskDir(taskID), "snapshots")
		snapDir := filepath.Join(snapParent, fmt.Sprintf("%s-a%d-arch%d-%s", u.ID, u.Attempt, no, randHexStr(4)))
		if serr := h.git.exportFrozenSnapshot(ctx, t.ProjectPath, u.CandidateSHA, snapParent, snapDir); serr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("导出架构师只读快照失败: %w", serr)
		}
		defer os.RemoveAll(snapDir)
		workDir = snapDir
	}
	diffStat, diffPatch := "（无）", ""
	if u.BaseSHA != "" && u.CandidateSHA != "" {
		ds, dp, derr := h.git.unitDiffText(ctx, t.ProjectPath, t.IntegrationBranch, u.BaseSHA, u.CandidateSHA, 120<<10)
		if derr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			diffStat = "（计算 diff 失败: " + derr.Error() + "）"
		} else {
			diffStat, diffPatch = ds, dp
		}
	}
	remaining := max(t.RoleConfig.MaxRollbacks-u.RollbackCount, 0)
	prompt := buildArchitectGuidancePrompt(t, u, archGuidanceRequest{
		Trigger:            trigger,
		Findings:           findings,
		ArchText:           archText,
		DiffStat:           diffStat,
		DiffPatch:          diffPatch,
		InterventionNo:     no,
		InterventionLimit:  limit,
		RemainingRollbacks: remaining,
	})

	// 兜底是转人工前的最后一道防线：瞬时失败自动重试一次
	var doc archGuidanceDoc
	var lastErr error
	for try := 1; try <= 2; try++ {
		doc, lastErr = h.runArchGuidance(ctx, t, workDir, prompt)
		if lastErr == nil || ctx.Err() != nil {
			break
		}
		log.Printf("workflow 架构师兜底介入第 %d 次调用失败: %v", try, lastErr)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if lastErr != nil {
		return nil, lastErr
	}

	decision := doc.Decision
	diagnosis := strings.TrimSpace(doc.Diagnosis)
	guidance := strings.TrimSpace(doc.Guidance)
	plan := strings.TrimSpace(doc.RedesignPlan)
	if decision == "redesign" && (plan == "" || remaining <= 0) {
		// 无方案或重设次数已用完：降级为在当前分支上按方案继续修复
		if plan != "" {
			guidance = strings.TrimSpace(guidance + "\n\n重设次数已用完，请在当前分支上按以下方案调整实现：\n" + plan)
		}
		decision = "continue_fix"
	}
	if decision == "continue_fix" && guidance == "" {
		return nil, errors.New("架构师未给出修复指导")
	}

	md := formatArchGuidanceMarkdown(no, limit, trigger, decision, diagnosis, guidance, plan)
	art, _ := h.store.writeArtifact(taskID, "arch_guidance", fmt.Sprintf("%s-a%d-arch%d.md", u.ID, u.Attempt, no), unitID, u.CurrentRound, "text/markdown; charset=utf-8", []byte(md))
	res := &archGuidanceResult{Decision: decision}
	if decision == "continue_fix" {
		res.Feedback = strings.TrimSpace(findings) + "\n\n" + md + "\n\n请以上述架构师指导为准逐项处理阻断项；架构师判定不成立或超出本单元范围的问题无需修改。"
	} else {
		res.RedesignPlan = plan
		if diagnosis != "" {
			res.RedesignPlan += "\n\n（架构师诊断：" + diagnosis + "）"
		}
	}
	t, err = h.store.update(taskID, 0, func(t *WorkflowTask) error {
		cu := t.findUnit(unitID)
		if cu == nil || cu.Generation != gen {
			return errStaleGeneration
		}
		cu.ArchInterventions++
		if art != nil {
			t.Artifacts = append(t.Artifacts, art)
		}
		if rd := currentRoundPtr(cu); rd != nil {
			rd.ArchGuidance = md
		}
		if decision == "continue_fix" {
			cu.PendingFeedback = res.Feedback
			if onContinue != nil {
				onContinue(cu)
			}
			cu.Activity = fmt.Sprintf("架构师已给出指导（%d/%d），继续修复", no, limit)
		} else {
			cu.Activity = fmt.Sprintf("架构师判定需要重设方案（%d/%d）", no, limit)
		}
		return nil
	})
	if err != nil || t == nil {
		return nil, errStaleGeneration
	}
	h.broadcastTask(t)
	return res, nil
}

func (h *workflowHub) runArchGuidance(ctx context.Context, task *WorkflowTask, workDir, prompt string) (archGuidanceDoc, error) {
	var doc archGuidanceDoc
	if err := h.slots.acquire(ctx, task.RoleConfig.MaxConcurrentAgents); err != nil {
		return doc, fmt.Errorf("获取架构师槽位失败: %w", err)
	}
	defer h.slots.release()
	if workDir == "" || !isDir(workDir) {
		if tmpDir, err := os.MkdirTemp("", "rcweb-archguide-*"); err == nil {
			defer os.RemoveAll(tmpDir)
			workDir = tmpDir
		}
	}
	out, err := h.factory.RunHeadlessJSON(ctx, HeadlessReviewOpts{
		WorkDir:       workDir,
		Endpoint:      task.RoleConfig.Architect,
		Prompt:        prompt,
		Schema:        wfArchGuidanceSchemaJSON,
		Timeout:       wfArchitectHeadlessTimeout,
		AgyExtraAllow: h.effectiveAgyExtraAllow(task.ID, task),
	})
	if err != nil {
		return doc, err
	}
	if uerr := json.Unmarshal(out.StructuredOutput, &doc); uerr != nil {
		return doc, fmt.Errorf("解析架构师兜底指导 JSON 失败: %w", uerr)
	}
	if doc.Decision != "continue_fix" && doc.Decision != "redesign" {
		return doc, fmt.Errorf("架构师兜底指导返回非法 decision: %q", doc.Decision)
	}
	return doc, nil
}

func formatArchGuidanceMarkdown(no, limit int, trigger, decision, diagnosis, guidance, plan string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## 架构师兜底介入（第 %d/%d 次）\n\n", no, limit)
	fmt.Fprintf(&b, "- 触发原因：%s\n", trigger)
	if decision == "redesign" {
		b.WriteString("- 裁定：方向性错误，保留当前分支并按新方案重设\n")
	} else {
		b.WriteString("- 裁定：在当前分支上按指导继续修复\n")
	}
	if diagnosis != "" {
		b.WriteString("\n### 诊断\n" + diagnosis + "\n")
	}
	if guidance != "" {
		b.WriteString("\n### 修复指导\n" + guidance + "\n")
	}
	if decision == "redesign" && plan != "" {
		b.WriteString("\n### 重设方案\n" + plan + "\n")
	}
	return b.String()
}

type reviewOutcome struct {
	outcome, feedback, redesignPlan, blockStatus, blockReason string
}

// continueWithArchGuidance 审查阶段超限时调用架构师兜底；ok=false 表示兜底次数已用完，调用方应转人工。
func (h *workflowHub) continueWithArchGuidance(ctx context.Context, taskID, unitID string, gen, reviewRoundNum int, trigger, findings, archText string) (reviewOutcome, bool) {
	res, err := h.escalateToArchitect(ctx, taskID, unitID, gen, trigger, findings, archText, func(cu *WorkflowUnit) {
		// 从本轮起重新给一份完整的审查轮次预算
		cu.ExtraFixBudget = max(cu.ExtraFixBudget, reviewRoundNum)
		cu.PrevReviewedSHA = cu.CandidateSHA
	})
	switch {
	case errors.Is(err, errArchBudgetExhausted):
		return reviewOutcome{}, false
	case ctx.Err() != nil || errors.Is(err, errStaleGeneration):
		return reviewOutcome{outcome: "cancelled"}, true
	case err != nil:
		return reviewOutcome{outcome: "block", blockStatus: wfUnitRunnerError, blockReason: trigger + "；架构师兜底介入失败（点击「重试」将对原候选重跑审查）: " + err.Error()}, true
	case res.Decision == "redesign":
		return reviewOutcome{outcome: "redesign", redesignPlan: res.RedesignPlan}, true
	default:
		return reviewOutcome{outcome: "fix", feedback: res.Feedback}, true
	}
}

func (h *workflowHub) arbitrateRedesign(ctx context.Context, task *WorkflowTask, u *WorkflowUnit, rd *WorkflowRound, snapDir string) (decision, redesignPlan string, err error) {
	// 取所有提议重设的审查员的方案作保底
	fallbackPlan := ""
	for _, rv := range rd.Reviews {
		if rv.RedesignPlan != "" {
			fallbackPlan = rv.RedesignPlan
			break
		}
	}
	if err := h.slots.acquire(ctx, task.RoleConfig.MaxConcurrentAgents); err != nil {
		return "", "", fmt.Errorf("获取架构师仲裁槽位失败: %w", err)
	}
	defer h.slots.release()

	workDir := snapDir
	if workDir == "" || !isDir(workDir) {
		tmpDir, err := os.MkdirTemp("", "rcweb-arb-*")
		if err == nil {
			defer os.RemoveAll(tmpDir)
			workDir = tmpDir
		}
	}
	prompt := buildArchitectArbitrationPrompt(task, u, rd)
	// 仲裁失败会让单元停下：超时、瞬时错误或非法输出都自动重试一次
	var lastErr error
	for try := 1; try <= 2; try++ {
		decision, redesignPlan, lastErr = h.runArbitration(ctx, task, workDir, prompt, fallbackPlan)
		if lastErr == nil || ctx.Err() != nil {
			break
		}
		log.Printf("workflow 架构师仲裁第 %d 次调用失败: %v", try, lastErr)
	}
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	return decision, redesignPlan, lastErr
}

func (h *workflowHub) runArbitration(ctx context.Context, task *WorkflowTask, workDir, prompt, fallbackPlan string) (string, string, error) {
	out, err := h.factory.RunHeadlessJSON(ctx, HeadlessReviewOpts{
		WorkDir:       workDir,
		Endpoint:      task.RoleConfig.Architect,
		Prompt:        prompt,
		Schema:        wfArbitrationSchemaJSON,
		Timeout:       wfArchitectHeadlessTimeout,
		AgyExtraAllow: h.effectiveAgyExtraAllow(task.ID, task),
	})
	if err != nil {
		return "", "", err
	}
	var doc struct {
		Decision     string `json:"decision"`
		Reason       string `json:"reason"`
		RedesignPlan string `json:"redesign_plan"`
	}
	if uerr := json.Unmarshal(out.StructuredOutput, &doc); uerr != nil {
		return "", "", fmt.Errorf("解析架构师仲裁 JSON 失败: %w", uerr)
	}
	switch doc.Decision {
	case "confirm_redesign":
		if strings.TrimSpace(doc.RedesignPlan) == "" {
			doc.RedesignPlan = fallbackPlan
		}
		return "confirm_redesign", doc.RedesignPlan, nil
	case "fix_locally":
		return "fix_locally", "", nil
	default:
		return "", "", fmt.Errorf("架构师仲裁返回非法 decision: %q", doc.Decision)
	}
}

// aggregateRoundIssues 归并多方审查意见、分配稳定 issue_id，并在 R>=2 冻结 P2。
func aggregateRoundIssues(prev []WorkflowIssue, reviews []*WorkflowReview, round int) (merged []WorkflowIssue, p0, p1, p2 int) {
	byID := map[string]*WorkflowIssue{}
	order := make([]string, 0, len(prev))
	nextSeq := 1
	for _, iss := range prev {
		cp := iss
		if round >= 2 && cp.Severity == "P2" && cp.Status == "open" {
			cp.Status = "frozen_p2"
		}
		byID[cp.ID] = &cp
		order = append(order, cp.ID)
		nextSeq++
	}

	// R>=2 先根据各审查员的 issue_resolutions 更新旧问题状态（保守规则：全部参与审查员均判定 fixed 且无人判定 not_fixed 才关闭）
	if round >= 2 && len(reviews) > 0 {
		fixedByReviewer := map[string]map[string]bool{}
		notFixed := map[string]bool{}
		for i, rv := range reviews {
			rkey := rv.SlotID
			if rkey == "" {
				rkey = fmt.Sprintf("r%d", i)
			}
			for _, res := range rv.IssueResolutions {
				if res.Status == "not_fixed" {
					notFixed[res.IssueID] = true
				} else if res.Status == "fixed" {
					if fixedByReviewer[res.IssueID] == nil {
						fixedByReviewer[res.IssueID] = map[string]bool{}
					}
					fixedByReviewer[res.IssueID][rkey] = true
				}
			}
		}
		for _, id := range order {
			iss := byID[id]
			if iss.Status != "open" {
				continue
			}
			if !notFixed[id] && len(fixedByReviewer[id]) >= len(reviews) {
				iss.Status = "fixed"
				iss.LastRound = round
			}
		}
	}

	// 合并本轮各审查员新报的问题
	for _, rv := range reviews {
		for _, raw := range rv.Issues {
			sev := strings.ToUpper(strings.TrimSpace(raw.Severity))
			if sev != "P0" && sev != "P1" && sev != "P2" {
				sev = "P2"
			}
			status := "open"
			if round >= 2 && sev == "P2" {
				status = "frozen_p2"
			}
			matched := findMatchingIssue(byID, order, raw.File, raw.Line, raw.Title)
			if matched != nil {
				if !slices.Contains(matched.Sources, rv.SlotName) {
					matched.Sources = append(matched.Sources, rv.SlotName)
				}
				if sevRank(sev) < sevRank(matched.Severity) {
					matched.Severity = sev
				}
				if status == "open" && (matched.Severity == "P0" || matched.Severity == "P1") {
					matched.Status = "open"
				}
				matched.LastRound = round
				continue
			}
			id := fmt.Sprintf("ISS-%03d", nextSeq)
			nextSeq++
			cp := WorkflowIssue{
				ID:         id,
				Severity:   sev,
				File:       raw.File,
				Line:       raw.Line,
				Title:      raw.Title,
				Evidence:   raw.Evidence,
				FixHint:    raw.FixHint,
				Sources:    []string{rv.SlotName},
				Status:     status,
				FirstRound: round,
				LastRound:  round,
			}
			byID[id] = &cp
			order = append(order, id)
		}
	}

	merged = make([]WorkflowIssue, 0, len(order))
	for _, id := range order {
		iss := *byID[id]
		merged = append(merged, iss)
		if iss.Status == "open" {
			switch iss.Severity {
			case "P0":
				p0++
			case "P1":
				p1++
			case "P2":
				p2++
			}
		} else if iss.Status == "frozen_p2" {
			p2++
		}
	}
	return merged, p0, p1, p2
}

func sevRank(sev string) int {
	switch sev {
	case "P0":
		return 0
	case "P1":
		return 1
	default:
		return 2
	}
}

func issueTitleTokens(s string) map[string]bool {
	out := map[string]bool{}
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tok := cur.String()
			if len(tok) >= 2 {
				out[tok] = true
			}
			cur.Reset()
		}
	}
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			cur.WriteRune(r)
		} else if r >= 0x4e00 && r <= 0x9fff {
			flush()
			out[string(r)] = true
		} else {
			flush()
		}
	}
	flush()
	return out
}

func titlesRelated(a, b string) bool {
	na, nb := strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
	if na == "" || nb == "" {
		return true
	}
	if na == nb || strings.Contains(na, nb) || strings.Contains(nb, na) {
		return true
	}
	ta, tb := issueTitleTokens(na), issueTitleTokens(nb)
	for tok := range ta {
		if tb[tok] {
			return true
		}
	}
	return false
}

func findMatchingIssue(byID map[string]*WorkflowIssue, order []string, file string, line int, title string) *WorkflowIssue {
	normFile := filepath.Clean(strings.TrimSpace(file))
	normTitle := strings.ToLower(strings.TrimSpace(title))
	for _, id := range order {
		cur := byID[id]
		if filepath.Clean(strings.TrimSpace(cur.File)) != normFile {
			continue
		}
		if normTitle != "" && strings.ToLower(strings.TrimSpace(cur.Title)) == normTitle {
			return cur
		}
		if cur.Line > 0 && line > 0 {
			diff := cur.Line - line
			if diff < 0 {
				diff = -diff
			}
			if diff == 0 || (diff <= 5 && titlesRelated(cur.Title, title)) {
				return cur
			}
		}
	}
	return nil
}

func isOscillating(rounds []*WorkflowRound, attempt int) bool {
	var totals []int
	for _, rd := range rounds {
		if rd.Attempt != attempt {
			continue
		}
		// 架构师兜底介入后重新计数：介入当轮及之前的轮次不参与新一段的震荡判定
		if strings.TrimSpace(rd.ArchGuidance) != "" {
			totals = totals[:0]
			continue
		}
		if rd.Verdict != "" {
			totals = append(totals, rd.P0Count+rd.P1Count)
		}
	}
	n := len(totals)
	if n < 3 {
		return false
	}
	// 连续两轮未关闭 P0+P1 数量均未缩小
	return totals[n-1] >= totals[n-2] && totals[n-2] >= totals[n-3]
}

// formatUnarbitratedRedesign 仲裁失败时附在修复反馈后的说明：审查员的重设建议仅供参考，不触发重设。
func formatUnarbitratedRedesign(revs []*WorkflowReview, arbErr error) string {
	var b strings.Builder
	b.WriteString("\n\n## 审查员的重设建议（架构师仲裁未完成，仅供参考）\n")
	fmt.Fprintf(&b, "架构师仲裁连续失败（%s），本轮不做回滚重设：请在当前分支上修复上面的阻断项；若下列建议指出的结构性问题确实是阻断项的根因，可在本单元范围内按其方向做最小调整。\n", oneLine(arbErr.Error(), 160))
	for _, rv := range revs {
		plan := strings.TrimSpace(rv.RedesignPlan)
		if plan == "" {
			continue
		}
		if clipped, truncated := truncateHeadUTF8(plan, wfMaxReviewerGuideBytes); truncated {
			plan = clipped + "\n…（已截断）"
		}
		fmt.Fprintf(&b, "\n### %s (`%s`)\n%s\n", rv.SlotName, rv.Agent, plan)
	}
	return b.String()
}

func formatReviewSummaryMarkdown(u *WorkflowUnit, round int, reviews []*WorkflowReview, issues []WorkflowIssue, p0, p1, p2 int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# 单元 [%s] %s · 第 %d 轮多方审查汇总\n\n", u.ID, u.Title, round)
	fmt.Fprintf(&b, "- 锁定提交：`%s`\n", shortSHA(u.CandidateSHA))
	fmt.Fprintf(&b, "- 阻断统计：**%d P0 / %d P1**（P2 共 %d 项，第 2 轮起自动冻结不阻断）\n\n", p0, p1, p2)
	b.WriteString("## 各审查员结论\n")
	for _, rv := range reviews {
		if rv.Status != "" && rv.Status != "done" {
			fmt.Fprintf(&b, "- **%s** (`%s`): `异常(%s)` — %s\n", rv.SlotName, rv.Agent, rv.Status, oneLine(rv.Error, 160))
			continue
		}
		fmt.Fprintf(&b, "- **%s** (`%s`): `%s` — %s\n", rv.SlotName, rv.Agent, rv.Verdict, oneLine(rv.ScopeNote, 160))
	}
	b.WriteString("\n## 需修复的阻断项（P0 / P1）\n")
	openCount := 0
	for _, iss := range issues {
		if iss.Status != "open" || (iss.Severity != "P0" && iss.Severity != "P1") {
			continue
		}
		openCount++
		fmt.Fprintf(&b, "### [%s] (%s) %s:%d — %s\n", iss.ID, iss.Severity, iss.File, iss.Line, iss.Title)
		fmt.Fprintf(&b, "- 来源：%s\n- 证据：%s\n", strings.Join(iss.Sources, " + "), iss.Evidence)
		if iss.FixHint != "" {
			fmt.Fprintf(&b, "- 建议修复：%s\n", iss.FixHint)
		}
		b.WriteString("\n")
	}
	if openCount == 0 {
		b.WriteString("（无阻断项，已通过本轮审查）\n")
	}
	return b.String()
}

// failedReviewIdx 返回本轮未给出有效结论的审查员下标。
func failedReviewIdx(reviews []*WorkflowReview) []int {
	var out []int
	for i, rv := range reviews {
		if rv == nil || rv.Status != "done" {
			out = append(out, i)
		}
	}
	return out
}

// completedReviewBlockers 统计已完成审查员本轮明确给出的阻断信号：新报的 P0/P1，
// 以及把上一轮仍未关闭的 P0/P1 判为 not_fixed 的复核结论。大于 0 说明这一轮无论缺席的审查员怎么判都不可能通过。
func completedReviewBlockers(reviews []*WorkflowReview, open []WorkflowIssue) int {
	openBlocking := map[string]bool{}
	for _, iss := range open {
		if iss.Status == "open" && (iss.Severity == "P0" || iss.Severity == "P1") {
			openBlocking[iss.ID] = true
		}
	}
	n := 0
	for _, rv := range reviews {
		if rv == nil || rv.Status != "done" {
			continue
		}
		for _, iss := range rv.Issues {
			if sev := strings.ToUpper(strings.TrimSpace(iss.Severity)); sev == "P0" || sev == "P1" {
				n++
			}
		}
		for _, res := range rv.IssueResolutions {
			if res.Status == "not_fixed" && openBlocking[res.IssueID] {
				n++
			}
		}
	}
	return n
}

// formatPartialReviewNote 本轮有审查员异常但仍按已完成审查员的意见转修复时，附在审查汇总末尾的说明。
func formatPartialReviewNote(failedSlots []string) string {
	var b strings.Builder
	b.WriteString("\n## 本轮未完成的审查员\n")
	b.WriteString("以下审查员本轮执行异常、没有给出结论。其余审查员已发现阻断问题，本轮按上面的意见先修复；")
	b.WriteString("异常的审查员会在下一轮照常重新审查，它此前提出且仍未关闭的问题保持未关闭。\n")
	for _, s := range failedSlots {
		fmt.Fprintf(&b, "- %s\n", s)
	}
	return b.String()
}

// buildPartialReviewFeedback 在部分审查员执行异常、本轮无法完整收口时，
// 提取已有未关闭 P0/P1 与本轮已完成审查员已明确指出的 P0/P1（不修改 OpenIssues / ReviewRound），
// 避免人工接管交回或重新编码时丢失这些有效反馈导致程序员原地空转。
func buildPartialReviewFeedback(u *WorkflowUnit, reviews []*WorkflowReview) (feedback string, p0, p1 int) {
	byID := map[string]*WorkflowIssue{}
	order := make([]string, 0, len(u.OpenIssues))
	nextSeq := 1
	for _, iss := range u.OpenIssues {
		if iss.Status != "open" || (iss.Severity != "P0" && iss.Severity != "P1") {
			continue
		}
		cp := iss
		byID[cp.ID] = &cp
		order = append(order, cp.ID)
		nextSeq++
	}
	for _, rv := range reviews {
		if rv == nil || rv.Status != "done" {
			continue
		}
		for _, raw := range rv.Issues {
			sev := strings.ToUpper(strings.TrimSpace(raw.Severity))
			if sev != "P0" && sev != "P1" {
				continue
			}
			matched := findMatchingIssue(byID, order, raw.File, raw.Line, raw.Title)
			if matched != nil {
				if rv.SlotName != "" && !slices.Contains(matched.Sources, rv.SlotName) {
					matched.Sources = append(matched.Sources, rv.SlotName)
				}
				if sevRank(sev) < sevRank(matched.Severity) {
					matched.Severity = sev
				}
				continue
			}
			id := fmt.Sprintf("PARTIAL-%03d", nextSeq)
			nextSeq++
			cp := WorkflowIssue{
				ID:       id,
				Severity: sev,
				File:     raw.File,
				Line:     raw.Line,
				Title:    raw.Title,
				Evidence: raw.Evidence,
				FixHint:  raw.FixHint,
				Status:   "open",
			}
			if rv.SlotName != "" {
				cp.Sources = []string{rv.SlotName}
			}
			byID[id] = &cp
			order = append(order, id)
		}
	}
	for _, id := range order {
		switch byID[id].Severity {
		case "P0":
			p0++
		case "P1":
			p1++
		}
	}
	if p0+p1 == 0 {
		return "", 0, 0
	}
	var b strings.Builder
	fmt.Fprintf(&b, "上一轮审查因部分审查员执行异常未完整收口，但已完成审查员已明确指出以下阻断问题（共 %d P0 / %d P1），请逐项修复：\n\n", p0, p1)
	b.WriteString("## 上一轮各审查员状态\n")
	for _, rv := range reviews {
		if rv == nil {
			continue
		}
		if rv.Status == "done" {
			fmt.Fprintf(&b, "- **%s** (`%s`): `%s` — %s\n", rv.SlotName, rv.Agent, rv.Verdict, oneLine(rv.ScopeNote, 160))
		} else {
			fmt.Fprintf(&b, "- **%s** (`%s`): `异常(%s)` — %s\n", rv.SlotName, rv.Agent, rv.Status, oneLine(rv.Error, 120))
		}
	}
	b.WriteString("\n## 需修复的阻断项（P0 / P1）\n")
	for _, id := range order {
		iss := byID[id]
		fmt.Fprintf(&b, "### [%s] (%s) %s:%d — %s\n", iss.ID, iss.Severity, iss.File, iss.Line, iss.Title)
		if len(iss.Sources) > 0 {
			fmt.Fprintf(&b, "- 来源：%s\n", strings.Join(iss.Sources, " + "))
		}
		fmt.Fprintf(&b, "- 证据：%s\n", iss.Evidence)
		if iss.FixHint != "" {
			fmt.Fprintf(&b, "- 建议修复：%s\n", iss.FixHint)
		}
		b.WriteString("\n")
	}
	return b.String(), p0, p1
}

func currentRoundPtr(u *WorkflowUnit) *WorkflowRound {
	if u == nil || len(u.Rounds) == 0 {
		return nil
	}
	return u.Rounds[len(u.Rounds)-1]
}

func (h *workflowHub) markUnitBlocked(taskID, unitID string, expectedGen int, status, failedPhase, reason string) {
	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if t.Status == wfTaskCancelled || t.Status == wfTaskPaused || t.Status == wfTaskCompleted {
			return errors.New("task not active")
		}
		u := t.findUnit(unitID)
		if u == nil || u.Status == wfUnitDone || u.Status == wfUnitCancelled || u.HumanTakeover {
			return errors.New("unit not eligible")
		}
		if expectedGen > 0 && u.Generation != expectedGen {
			return errors.New("stale generation")
		}
		u.Status = status
		u.ActiveActor = "human"
		u.FailedPhase = failedPhase
		u.WaitingReason = reason
		u.LastError = reason
		u.Activity = "等待人工处理"
		// 测试/审查/合并止损门禁（含测试预算耗尽后架构师兜底失败的 runner_error/testing 与多次冲突失败的 merge_conflict/merging）：
		// 显式标记需人工裁决，禁止守护者自动重试或纠偏续发修复预算
		u.NeedsHumanDecision = failedPhase == "testing" || failedPhase == "review_changes" || failedPhase == "merging"
		recomputeFeatureStatuses(t)
		return nil
	})
	if err == nil && t != nil {
		h.broadcastTask(t)
		uNow := t.findUnit(unitID)
		if uNow != nil && h.guardianAutoHandlesEvent(t) {
			h.triggerGuardianHook(taskID, "hook:unit_blocked", unitID, guardianSignal{
				Kind:    "unit_blocked",
				Target:  unitID,
				Summary: fmt.Sprintf("单元 %s 进入阻塞态 [%s/%s]：%s", unitID, status, firstNonEmpty(failedPhase, "-"), oneLine(reason, 180)),
				SigKey:  fmt.Sprintf("unit:%s:%s:g%d:%s", unitID, status, expectedGen, oneLine(reason, 60)),
			})
		} else {
			nKind := "waiting"
			if status == wfUnitRunnerError || status == wfUnitEnvironmentBlocked {
				nKind = "error"
			}
			h.notifyWorkflow(t, nKind, unitID, fmt.Sprintf("单元 %s 需要处理 · %s", unitID, t.Title), reason, fmt.Sprintf("unit:%s:%s:g%d", unitID, status, expectedGen))
		}
	}
}

// ============================================================================
// 全量集成测试 + 架构师终验 + 人工合入主线
// ============================================================================

func normalizePMGapTitle(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Join(strings.Fields(s), " ")
	return strings.Trim(s, ".,;:!?。，；：！？、\"'“”‘’()（）[]【】")
}

func hasFeatureSlug(features []*WorkflowFeature, id string) bool {
	slug := strings.ToLower(strings.TrimSpace(id))
	if slug == "" {
		return false
	}
	for _, f := range features {
		if strings.ToLower(strings.TrimSpace(f.ID)) == slug {
			return true
		}
	}
	return false
}

func aggregatePMReviewGaps(prev []WorkflowPMGap, doc *PMReviewResultDoc, round int) (merged []WorkflowPMGap, blockingCount, noteCount int) {
	byID := map[string]*WorkflowPMGap{}
	order := make([]string, 0, len(prev))
	nextSeq := 1
	for _, g := range prev {
		cp := g
		if round >= 2 && cp.Severity == "note" && cp.Status == "open" {
			cp.Status = "frozen_note"
		}
		byID[cp.ID] = &cp
		order = append(order, cp.ID)
		nextSeq++
	}

	// 第 2+ 轮：根据 PM 的 gap_resolutions 显式关闭已解决缺口；未显式标为 fixed 的阻断项保守保持 open
	if round >= 2 && doc != nil {
		for _, res := range doc.GapResolutions {
			id := strings.TrimSpace(res.GapID)
			g, ok := byID[id]
			if !ok || g.Status != "open" {
				continue
			}
			if res.Status == "fixed" {
				g.Status = "fixed"
				g.LastRound = round
			} else if res.Status == "not_fixed" {
				g.LastRound = round
			}
		}
	}

	// 仅对未关闭且同严重级别的缺口按归一化标题精确匹配：
	// 严禁按单汉字模糊合并不同缺口、严禁跨 blocking/note 覆写、严禁复活已 fixed/frozen_note/waived 历史项。
	if doc != nil {
		for _, raw := range doc.Gaps {
			sev := strings.ToLower(strings.TrimSpace(raw.Severity))
			if sev != "blocking" && sev != "note" {
				sev = "note"
			}
			title := strings.TrimSpace(raw.Title)
			if title == "" {
				continue
			}
			normTitle := normalizePMGapTitle(title)
			status := "open"
			if round >= 2 && sev == "note" {
				status = "frozen_note"
			}
			var matched *WorkflowPMGap
			if status == "open" && normTitle != "" {
				for _, id := range order {
					cand := byID[id]
					if cand.Status == "open" && cand.Severity == sev && normalizePMGapTitle(cand.Title) == normTitle {
						matched = cand
						break
					}
				}
			}
			if matched != nil {
				if strings.TrimSpace(raw.Evidence) != "" {
					matched.Evidence = strings.TrimSpace(raw.Evidence)
				}
				if strings.TrimSpace(raw.SpecRef) != "" {
					matched.SpecRef = strings.TrimSpace(raw.SpecRef)
				}
				if strings.TrimSpace(raw.FixHint) != "" {
					matched.FixHint = strings.TrimSpace(raw.FixHint)
				}
				matched.LastRound = round
				continue
			}
			id := fmt.Sprintf("GAP-%03d", nextSeq)
			nextSeq++
			cp := WorkflowPMGap{
				ID:         id,
				Severity:   sev,
				Title:      title,
				SpecRef:    strings.TrimSpace(raw.SpecRef),
				Evidence:   strings.TrimSpace(raw.Evidence),
				FixHint:    strings.TrimSpace(raw.FixHint),
				Status:     status,
				FirstRound: round,
				LastRound:  round,
			}
			byID[id] = &cp
			order = append(order, id)
		}
	}

	merged = make([]WorkflowPMGap, 0, len(order))
	for _, id := range order {
		g := *byID[id]
		merged = append(merged, g)
		if g.Status == "open" {
			if g.Severity == "blocking" {
				blockingCount++
			} else {
				noteCount++
			}
		} else if g.Status == "frozen_note" {
			noteCount++
		}
	}
	return merged, blockingCount, noteCount
}

func formatPMReviewMarkdown(task *WorkflowTask, round, usedCount, budget int, lockedSHA, effVerdict string, doc *PMReviewResultDoc, merged []WorkflowPMGap, blockingCount, noteCount int, actionDesc string) string {
	var b strings.Builder
	verdictLabel := map[string]string{
		"approve":      "通过（approve）",
		"minor_fix":    "小任务缺失 · 直派程序员快修（minor_fix）",
		"major_replan": "大需求缺失 · 交架构师增量拆解（major_replan）",
	}[effVerdict]
	if verdictLabel == "" {
		verdictLabel = effVerdict
	}
	fmt.Fprintf(&b, "# 产品经理需求复审结论 · 第 %d 轮（%s）\n\n", round, verdictLabel)
	fmt.Fprintf(&b, "- 锁定集成提交：`%s`（分支 `%s`）\n", shortSHA(lockedSHA), task.IntegrationBranch)
	fmt.Fprintf(&b, "- 未关闭阻断缺口：%d 项；非阻断建议：%d 项；自动补差预算：%d/%d\n", blockingCount, noteCount, usedCount, budget)
	if actionDesc != "" {
		fmt.Fprintf(&b, "- 本轮处置：%s\n", actionDesc)
	}
	b.WriteString("\n## 复审总结\n" + strings.TrimSpace(doc.Summary) + "\n")

	if len(doc.GapResolutions) > 0 {
		b.WriteString("\n## 上轮缺口复核\n")
		for _, res := range doc.GapResolutions {
			fmt.Fprintf(&b, "- `%s`: **%s**", res.GapID, res.Status)
			if strings.TrimSpace(res.Note) != "" {
				fmt.Fprintf(&b, " — %s", strings.TrimSpace(res.Note))
			}
			b.WriteString("\n")
		}
	}

	var openBlocking []WorkflowPMGap
	var notes []WorkflowPMGap
	for _, g := range merged {
		if g.Status == "open" && g.Severity == "blocking" {
			openBlocking = append(openBlocking, g)
		} else if g.Severity == "note" {
			notes = append(notes, g)
		}
	}
	if len(openBlocking) > 0 {
		b.WriteString("\n## 阻断级需求缺失\n")
		for _, g := range openBlocking {
			fmt.Fprintf(&b, "- **[%s] %s**", g.ID, g.Title)
			if g.SpecRef != "" {
				fmt.Fprintf(&b, "（规格：%s）", g.SpecRef)
			}
			b.WriteString("\n")
			if g.Evidence != "" {
				fmt.Fprintf(&b, "  - 查证依据：%s\n", g.Evidence)
			}
			if g.FixHint != "" {
				fmt.Fprintf(&b, "  - 修复提示：%s\n", g.FixHint)
			}
		}
	}
	if len(notes) > 0 {
		b.WriteString("\n## 非阻断建议（不阻断合入）\n")
		for _, g := range notes {
			fmt.Fprintf(&b, "- [%s] %s", g.ID, g.Title)
			if g.Evidence != "" {
				fmt.Fprintf(&b, " — %s", g.Evidence)
			}
			b.WriteString("\n")
		}
	}
	if effVerdict == "minor_fix" && strings.TrimSpace(doc.FixBrief) != "" {
		b.WriteString("\n## 快修任务说明\n" + strings.TrimSpace(doc.FixBrief) + "\n")
	}
	if effVerdict == "major_replan" && strings.TrimSpace(doc.ReplanBrief) != "" {
		b.WriteString("\n## 架构增量拆解说明\n" + strings.TrimSpace(doc.ReplanBrief) + "\n")
	}
	return b.String()
}

func synthesizePMFixUnit(t *WorkflowTask, round int, fixBrief string, fixAcceptance []string, openGaps []WorkflowPMGap, extraNote string) (*WorkflowFeature, *WorkflowUnit) {
	featSlugs := map[string]bool{}
	for _, f := range t.Features {
		featSlugs[strings.ToLower(f.ID)] = true
	}
	unitSlugs := map[string]bool{}
	for _, u := range t.Units {
		unitSlugs[strings.ToLower(u.ID)] = true
	}

	featID := nextUniquePlanID(featSlugs, fmt.Sprintf("gap-r%d", round))
	unitID := nextUniquePlanID(unitSlugs, fmt.Sprintf("pmfix-r%d", round))

	var titleSeed string
	var openBlocking []WorkflowPMGap
	for _, g := range openGaps {
		if g.Status == "open" && g.Severity == "blocking" {
			openBlocking = append(openBlocking, g)
			if titleSeed == "" {
				titleSeed = g.Title
			}
		}
	}
	if titleSeed == "" {
		titleSeed = oneLine(firstNonEmpty(fixBrief, extraNote, "需求复审补差"), 36)
	}
	unitTitle := fmt.Sprintf("需求复审快修(R%d)：%s", round, oneLine(titleSeed, 36))

	var brief strings.Builder
	fmt.Fprintf(&brief, "这是第 %d 轮产品经理需求复审发现的小任务缺失，需要基于当前集成分支直接快速补齐（测试与多方审查通过后自动再次提交产品经理复审）。\n\n", round)
	if strings.TrimSpace(fixBrief) != "" {
		brief.WriteString("### PM 快修任务单\n" + strings.TrimSpace(fixBrief) + "\n\n")
	}
	if len(openBlocking) > 0 {
		brief.WriteString("### 必须闭环的阻断级需求缺口\n")
		for _, g := range openBlocking {
			fmt.Fprintf(&brief, "- [%s] %s", g.ID, g.Title)
			if g.SpecRef != "" {
				fmt.Fprintf(&brief, "（规格：%s）", g.SpecRef)
			}
			brief.WriteString("\n")
			if g.Evidence != "" {
				fmt.Fprintf(&brief, "  - 现状证据：%s\n", g.Evidence)
			}
			if g.FixHint != "" {
				fmt.Fprintf(&brief, "  - 修复提示：%s\n", g.FixHint)
			}
		}
		brief.WriteString("\n")
	}
	if strings.TrimSpace(extraNote) != "" {
		brief.WriteString("### 用户补充指示\n" + strings.TrimSpace(extraNote) + "\n\n")
	}
	brief.WriteString("请聚焦补齐上述缺失，保持与既有架构与风格一致，不要顺手重构无关代码。")

	acceptance := make([]string, 0, len(fixAcceptance)+len(openBlocking))
	for _, a := range fixAcceptance {
		if a = strings.TrimSpace(a); a != "" {
			acceptance = append(acceptance, a)
		}
	}
	if len(acceptance) == 0 {
		for _, g := range openBlocking {
			acceptance = append(acceptance, fmt.Sprintf("[%s] %s", g.ID, g.Title))
		}
	}

	now := time.Now().UnixMilli()
	feat := &WorkflowFeature{
		ID:      featID,
		Seq:     len(t.Features) + 1,
		Title:   fmt.Sprintf("需求复审补差 · 第 %d 轮", round),
		Summary: oneLine(firstNonEmpty(fixBrief, titleSeed), 120),
		Status:  "pending",
	}
	unit := &WorkflowUnit{
		ID:            unitID,
		FeatureID:     featID,
		Seq:           len(t.Units) + 1,
		Title:         unitTitle,
		Brief:         brief.String(),
		Acceptance:    acceptance,
		ApprovedTests: slices.Clone(t.RoleConfig.TestSteps),
		Source:        "pm_minor_fix",
		PMReviewRound: round,
		Status:        wfUnitQueued,
		ActiveActor:   "none",
		Generation:    1,
		Attempt:       1,
		UpdatedAt:     now,
	}
	return feat, unit
}

func (h *workflowHub) runIntegrationAndAcceptance(ctx context.Context, taskID string, acceptGen uint64) bool {
	if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
		return false
	}
	task, ok := h.store.get(taskID)
	if !ok {
		return false
	}
	if task.Status != wfTaskIntegrating && task.Status != wfTaskFinalReview {
		return false
	}

	intDir, lockedIntSHA, err := h.git.createIntegrationWorktree(ctx, h.s.cfg.Root, task.ProjectPath, task.Project, task.ShortID, task.IntegrationBranch)
	if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
		return false
	}
	if err != nil {
		h.failIntegration(taskID, wfTaskIntegrating, acceptGen, "创建集成验收 worktree 失败: "+err.Error())
		return false
	}
	t, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
			return errors.New("stale acceptance generation")
		}
		if t.Status != wfTaskIntegrating && t.Status != wfTaskFinalReview {
			return errors.New("task no longer integrating")
		}
		t.IntegrationWorkDir = intDir
		t.IntegrationSHA = lockedIntSHA
		t.ArchitectStep = wfArchAccept
		return nil
	})
	if uerr != nil || t == nil {
		return false
	}
	h.broadcastTask(t)

	intLog := "（项目未配置全量测试命令，已标记为未验证）"
	testsConfigured := len(t.RoleConfig.TestSteps) > 0
	if len(t.RoleConfig.SetupSteps) > 0 {
		ok, logOut, failed := runCommandSteps(ctx, intDir, t.RoleConfig.SetupSteps)
		if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
			return false
		}
		art, _ := h.store.writeArtifact(taskID, "test_log", "integration-setup.log", "", 0, "text/plain; charset=utf-8", []byte(logOut))
		if art != nil {
			_, _ = h.store.update(taskID, 0, func(t *WorkflowTask) error {
				if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
					return errors.New("stale acceptance generation")
				}
				t.Artifacts = append(t.Artifacts, art)
				return nil
			})
		}
		if !ok {
			h.failIntegration(taskID, wfTaskIntegrating, acceptGen, "集成分支环境准备失败: "+failed)
			return false
		}
		if driftErr := h.git.verifyTrackedAndHeadUnchanged(ctx, intDir, lockedIntSHA); driftErr != nil {
			if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
				return false
			}
			h.failIntegration(taskID, wfTaskIntegrating, acceptGen, "集成环境准备后工作区内容漂移: "+driftErr.Error())
			return false
		}
	}
	if testsConfigured {
		ok, logOut, failed := runCommandSteps(ctx, intDir, t.RoleConfig.TestSteps)
		if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
			return false
		}
		intLog = logOut
		art, _ := h.store.writeArtifact(taskID, "test_log", "integration-test.log", "", 0, "text/plain; charset=utf-8", []byte(logOut))
		if art != nil {
			_, _ = h.store.update(taskID, 0, func(t *WorkflowTask) error {
				if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
					return errors.New("stale acceptance generation")
				}
				t.Artifacts = append(t.Artifacts, art)
				return nil
			})
		}
		if !ok {
			h.failIntegration(taskID, wfTaskIntegrating, acceptGen, fmt.Sprintf("全量集成测试在 %s 失败，已阻止合入主线，请查看集成测试日志后修复", failed))
			return false
		}
		if driftErr := h.git.verifyTrackedAndHeadUnchanged(ctx, intDir, lockedIntSHA); driftErr != nil {
			if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
				return false
			}
			h.failIntegration(taskID, wfTaskIntegrating, acceptGen, "全量集成测试后工作区内容漂移: "+driftErr.Error())
			return false
		}
	}

	pmReviewActive := t.Tier != wfTierFast && (t.RoleConfig.pmReviewLimitForTier(t.Tier) > 0 || t.PMReviewExtraBudget > 0)
	nextPMRound := t.PMReviewRound + 1
	pmBudget := 0
	if t.Tier != wfTierFast {
		pmBudget = t.RoleConfig.pmReviewLimitForTier(t.Tier) + t.PMReviewExtraBudget
	}
	archHoldBudget := wfDefaultArchHoldRemediations + t.ArchHoldExtraBudget

	t, uerr = h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
			return errors.New("stale acceptance generation")
		}
		if t.Status != wfTaskIntegrating && t.Status != wfTaskFinalReview {
			return errors.New("task no longer integrating")
		}
		t.Status = wfTaskFinalReview
		if pmReviewActive {
			t.PMStep = wfPMReview
		}
		return nil
	})
	if uerr != nil || t == nil {
		return false
	}
	h.broadcastTask(t)

	specText := t.SpecSummary
	if t.SpecArtifactID != "" {
		if b, err := h.store.readArtifact(taskID, t.SpecArtifactID); err == nil {
			specText = string(b)
		}
	}
	diffStat, diffPatch, _ := h.git.diffRangeText(ctx, t.ProjectPath, t.BaseSHA, lockedIntSHA, wfMaxPMReviewDiffBytes)
	archDiffPatch := diffPatch
	if clipped, truncated := truncateHeadUTF8(diffPatch, 64<<10); truncated {
		archDiffPatch = clipped + "\n...(已截断)..."
	}
	var deltaDiffStat, deltaDiffPatch string
	if pmReviewActive && nextPMRound >= 2 && t.PMReviewedSHA != "" && t.PMReviewedSHA != lockedIntSHA {
		deltaDiffStat, deltaDiffPatch, _ = h.git.diffRangeText(ctx, t.ProjectPath, t.PMReviewedSHA, lockedIntSHA, 64<<10)
	}

	// 并行执行：架构师（技术集成终验）+ 产品经理（需求复审）；各自独立申请/释放并发槽位，MaxConcurrentAgents=1 也不会死锁。
	archTok := h.beginChannelActivity(taskID, "architect", "技术集成终验中")
	defer h.clearChannelActivity(taskID, "architect", archTok)
	var pmTok uint64
	if pmReviewActive {
		pmTok = h.beginChannelActivity(taskID, "pm", fmt.Sprintf("第 %d 轮需求复审中", nextPMRound))
		defer h.clearChannelActivity(taskID, "pm", pmTok)
	}

	accPrompt := buildArchitectFinalAcceptancePromptWithPM(t, specText, diffStat, archDiffPatch, intLog, pmReviewActive)
	var pmPrompt string
	if pmReviewActive {
		pmPrompt = buildPMRequirementsReviewPrompt(t, pmReviewPromptInput{
			Round:              nextPMRound,
			MaxRemediations:    pmBudget,
			RemediationsUsed:   t.PMRemediationsUsed,
			LockedIntSHA:       lockedIntSHA,
			SpecText:           specText,
			DiffStat:           diffStat,
			DiffPatch:          diffPatch,
			DeltaDiffStat:      deltaDiffStat,
			DeltaDiffPatch:     deltaDiffPatch,
			IntegrationTestLog: intLog,
		})
	}

	var (
		archOut HeadlessReviewOutput
		archErr error
		pmOut   HeadlessReviewOutput
		pmErr   error
		wg      sync.WaitGroup
	)
	pmStartedAt := time.Now().UnixMilli()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer h.clearChannelActivity(taskID, "architect", archTok)
		defer func() {
			if r := recover(); r != nil {
				log.Printf("workflow architect final acceptance panic recovered [task=%s]: %v", taskID, r)
				archErr = fmt.Errorf("架构师终验内部异常: %v", r)
			}
		}()
		if err := h.slots.acquire(ctx, t.RoleConfig.MaxConcurrentAgents); err != nil {
			archErr = err
			return
		}
		defer h.slots.release()
		for accTry := 1; accTry <= 2; accTry++ {
			archOut, archErr = h.factory.RunHeadlessJSON(ctx, HeadlessReviewOpts{
				WorkDir:       intDir,
				Endpoint:      t.RoleConfig.Architect,
				Prompt:        accPrompt,
				Schema:        finalAcceptanceSchema,
				Timeout:       wfArchitectHeadlessTimeout,
				AgyExtraAllow: h.effectiveAgyExtraAllow(t.ID, t),
			})
			if archErr == nil || ctx.Err() != nil {
				break
			}
			// 瞬时故障或单次超时（多为 agy 命令被拒反复续跑耗光时限）都自动再跑一次，免得终验直接暂停等人恢复
			if _, okRetry := workflowTransientRetryable(t.RoleConfig.Architect.Agent, archErr.Error()); !(okRetry || isHeadlessTimeout(archErr)) || accTry >= 2 {
				break
			}
			if serr := workflowSleepCtx(ctx, h.retryBackoff(accTry)); serr != nil {
				archErr = serr
				break
			}
		}
	}()

	if pmReviewActive {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer h.clearChannelActivity(taskID, "pm", pmTok)
			defer func() {
				if r := recover(); r != nil {
					log.Printf("workflow pm review panic recovered [task=%s]: %v", taskID, r)
					pmErr = fmt.Errorf("产品经理需求复审内部异常: %v", r)
				}
			}()
			if err := h.slots.acquire(ctx, t.RoleConfig.MaxConcurrentAgents); err != nil {
				pmErr = err
				return
			}
			defer h.slots.release()
			for pmTry := 1; pmTry <= 2; pmTry++ {
				pmOut, pmErr = h.factory.RunHeadlessJSON(ctx, HeadlessReviewOpts{
					WorkDir:       intDir,
					Endpoint:      t.RoleConfig.PM,
					Prompt:        pmPrompt,
					Schema:        wfPMReviewSchemaJSON,
					Timeout:       wfArchitectHeadlessTimeout,
					AgyExtraAllow: h.effectiveAgyExtraAllow(t.ID, t),
				})
				if pmErr == nil || ctx.Err() != nil {
					break
				}
				// 瞬时故障或单次超时（多为 agy 命令被拒反复续跑耗光时限）都自动再跑一次，免得终验直接暂停等人恢复
				if _, okRetry := workflowTransientRetryable(t.RoleConfig.PM.Agent, pmErr.Error()); !(okRetry || isHeadlessTimeout(pmErr)) || pmTry >= 2 {
					break
				}
				if serr := workflowSleepCtx(ctx, h.retryBackoff(pmTry)); serr != nil {
					pmErr = serr
					break
				}
			}
		}()
	}

	wg.Wait()
	if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
		return false
	}
	if driftErr := h.git.verifyTrackedAndHeadUnchanged(ctx, intDir, lockedIntSHA); driftErr != nil {
		if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
			return false
		}
		h.failIntegration(taskID, wfTaskFinalReview, acceptGen, "终验与需求复审后集成工作区内容漂移: "+driftErr.Error())
		return false
	}

	// 1. 优先解析并校验架构师终验结论（防止 PM 侧异常吞掉架构师已返回的 hold 技术阻断门禁）
	if archErr != nil {
		h.failIntegration(taskID, wfTaskFinalReview, acceptGen, "架构师终验出错: "+archErr.Error())
		return false
	}
	var accDoc FinalAcceptanceDoc
	if err := json.Unmarshal(archOut.StructuredOutput, &accDoc); err != nil {
		h.failIntegration(taskID, wfTaskFinalReview, acceptGen, "解析架构师终验结论 JSON 失败: "+err.Error())
		return false
	}
	if accDoc.Verdict != "approve" && accDoc.Verdict != "hold" {
		h.failIntegration(taskID, wfTaskFinalReview, acceptGen, fmt.Sprintf("架构师终验返回非法结论 %q，已阻止合入", accDoc.Verdict))
		return false
	}
	cleanBlockers := make([]string, 0, len(accDoc.Blockers))
	for _, blk := range accDoc.Blockers {
		if blk = strings.TrimSpace(blk); blk != "" {
			cleanBlockers = append(cleanBlockers, blk)
		}
	}
	accDoc.Blockers = cleanBlockers
	if accDoc.Verdict == "approve" && len(accDoc.Blockers) > 0 {
		h.failIntegration(taskID, wfTaskFinalReview, acceptGen, fmt.Sprintf("架构师终验结论自相矛盾（verdict=approve 但存在 %d 条阻断项：%s），已阻止合入", len(accDoc.Blockers), strings.Join(accDoc.Blockers, "；")))
		return false
	}

	// 2. 独立解析与校验 PM 需求复审结论；若架构师已明确 hold，PM 异常仅记为附加说明而绝不将 hold 降级为可自动恢复的 abnormal
	var (
		pmDoc        PMReviewResultDoc
		mergedGaps   []WorkflowPMGap
		blockingCnt  int
		noteCnt      int
		pmEffVerdict = "skipped"
		pmValid      bool
		pmFailureMsg string
		pmRoundRec   *WorkflowPMReviewRound
		pmArt        *WorkflowArtifact
		pmMD         string
	)
	if pmReviewActive {
		if pmErr != nil {
			pmFailureMsg = "产品经理需求复审出错: " + pmErr.Error()
		} else if err := json.Unmarshal(pmOut.StructuredOutput, &pmDoc); err != nil {
			pmFailureMsg = "解析产品经理需求复审结论 JSON 失败: " + err.Error()
		} else {
			openBlockingIDs := map[string]bool{}
			for _, g := range t.PMOpenGaps {
				if g.Status == "open" && g.Severity == "blocking" {
					openBlockingIDs[g.ID] = true
				}
			}
			if verr := validatePMReviewDoc(&pmDoc, openBlockingIDs, nextPMRound); verr != nil {
				pmFailureMsg = "产品经理需求复审结论校验失败: " + verr.Error()
			} else {
				mergedGaps, blockingCnt, noteCnt = aggregatePMReviewGaps(t.PMOpenGaps, &pmDoc, nextPMRound)
				if pmDoc.Verdict != "approve" && blockingCnt == 0 {
					pmFailureMsg = fmt.Sprintf("产品经理需求复审结论自相矛盾（verdict=%s 但聚合后未关闭阻断缺口为 0）", pmDoc.Verdict)
				} else {
					pmEffVerdict = pmDoc.Verdict
					pmValid = true
				}
			}
		}
		if pmFailureMsg != "" && accDoc.Verdict != "hold" {
			h.failIntegration(taskID, wfTaskFinalReview, acceptGen, pmFailureMsg)
			return false
		}
	}

	// 3. 准备架构师终验报告（先校验代次，消息在 store.update 落库成功后再追加，并重读最新快照广播）
	if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
		return false
	}
	var accMD strings.Builder
	fmt.Fprintf(&accMD, "# 架构师最终验收结论（`%s`）\n\n", accDoc.Verdict)
	fmt.Fprintf(&accMD, "- 锁定集成提交：`%s`（分支 `%s`）\n", shortSHA(lockedIntSHA), t.IntegrationBranch)
	if testsConfigured {
		accMD.WriteString("- 集成测试：全部通过\n\n")
	} else {
		accMD.WriteString("- 集成测试：未配置（标记为未验证）\n\n")
	}
	accMD.WriteString("## 验收总结\n" + strings.TrimSpace(accDoc.Summary) + "\n")
	if len(accDoc.Blockers) > 0 {
		accMD.WriteString("\n## 阻断项\n")
		for _, blk := range accDoc.Blockers {
			accMD.WriteString("- " + blk + "\n")
		}
	}
	acceptRound := max(nextPMRound, t.ArchHoldRemediationsUsed+1)
	accName := "99-acceptance.md"
	if acceptRound >= 2 {
		accName = fmt.Sprintf("99-acceptance-r%d.md", acceptRound)
	}
	accArt, _ := h.store.writeArtifact(taskID, "acceptance", accName, "", acceptRound, "text/markdown; charset=utf-8", []byte(accMD.String()))

	// 4. 计算综合处置路径并准备 PM 复审报告
	now := time.Now().UnixMilli()
	archHoldAutoRemediate := accDoc.Verdict == "hold" && t.ArchHoldRemediationsUsed < archHoldBudget
	budgetExhausted := pmReviewActive && pmValid && pmEffVerdict != "approve" && t.PMRemediationsUsed >= pmBudget
	var pmActionTaken, pmActionDesc string
	if pmReviewActive && pmValid {
		usedForReport := t.PMRemediationsUsed
		switch {
		case accDoc.Verdict == "hold" && pmEffVerdict != "approve":
			if archHoldAutoRemediate {
				pmActionTaken = "major_replan"
				pmActionDesc = fmt.Sprintf("架构师同时发现技术集成阻断，已自动移交架构师基于当前集成分支统一执行增量补差（第 %d/%d 轮）", t.ArchHoldRemediationsUsed+1, archHoldBudget)
				if usedForReport < pmBudget {
					usedForReport++
				}
			} else {
				pmActionTaken = "hold_arch_blocked"
				pmActionDesc = fmt.Sprintf("架构师终验持续阻断（自动补差已达上限 %d 轮），已暂停等待人工决策或继续增量补差", archHoldBudget)
			}
		case accDoc.Verdict == "hold" && pmEffVerdict == "approve":
			pmActionTaken = "approve"
			if archHoldAutoRemediate {
				pmActionDesc = fmt.Sprintf("需求复审通过（架构师技术集成终验暂缓，已自动交架构师增量补差第 %d/%d 轮后重新验证）", t.ArchHoldRemediationsUsed+1, archHoldBudget)
			} else {
				pmActionDesc = fmt.Sprintf("需求复审通过（架构师终验持续阻断且已达自动补差上限 %d 轮，已暂停等待人工裁决）", archHoldBudget)
			}
		case pmEffVerdict == "approve":
			pmActionTaken = "approve"
			pmActionDesc = "需求复审通过"
		case budgetExhausted:
			pmActionTaken = "hold_budget_exhausted"
			pmActionDesc = fmt.Sprintf("已达自动补差上限（%d 轮），暂停等待人工裁决", pmBudget)
		case pmEffVerdict == "minor_fix":
			pmActionTaken = "minor_fix_unit"
			pmActionDesc = "直派程序员创建快修单元，测试与多方审查通过后再次复审"
			usedForReport++
		case pmEffVerdict == "major_replan":
			pmActionTaken = "major_replan"
			pmActionDesc = "交架构师基于当前集成分支执行增量补差规划"
			usedForReport++
		}
		pmMD = formatPMReviewMarkdown(t, nextPMRound, usedForReport, pmBudget, lockedIntSHA, pmEffVerdict, &pmDoc, mergedGaps, blockingCnt, noteCnt, pmActionDesc)
		pmArt, _ = h.store.writeArtifact(taskID, "pm_review", fmt.Sprintf("pm-review-r%d.md", nextPMRound), "", nextPMRound, "text/markdown; charset=utf-8", []byte(pmMD))
		pmRoundRec = &WorkflowPMReviewRound{
			Round:           nextPMRound,
			IntegrationSHA:  lockedIntSHA,
			PrevReviewedSHA: t.PMReviewedSHA,
			Verdict:         pmEffVerdict,
			Summary:         strings.TrimSpace(pmDoc.Summary),
			BlockingCount:   blockingCnt,
			NoteCount:       noteCnt,
			Gaps:            mergedGaps,
			Resolutions:     pmDoc.GapResolutions,
			FixBrief:        strings.TrimSpace(pmDoc.FixBrief),
			FixAcceptance:   pmDoc.FixAcceptance,
			ReplanBrief:     strings.TrimSpace(pmDoc.ReplanBrief),
			ActionTaken:     pmActionTaken,
			CreatedAt:       pmStartedAt,
			FinishedAt:      now,
		}
		if pmArt != nil {
			pmRoundRec.ArtifactID = pmArt.ID
		}
	}

	appendFinalMsgs := func() {
		h.appendMsg(taskID, "architect", WorkflowMsg{
			ID: "a-" + randHexStr(8), Role: "assistant", Author: roleDisplayName(wfRoleArchitect), Agent: normAgent(t.RoleConfig.Architect.Agent), Text: accMD.String(), At: time.Now().UnixMilli(),
		})
		if pmReviewActive && pmValid && pmMD != "" {
			h.appendMsg(taskID, "pm", WorkflowMsg{
				ID: "pmr-" + randHexStr(8), Role: "assistant", Author: roleDisplayName(wfRolePM), Agent: normAgent(t.RoleConfig.PM.Agent), Text: pmMD, At: time.Now().UnixMilli(),
			})
		} else if pmReviewActive && pmFailureMsg != "" {
			h.appendMsg(taskID, "pm", WorkflowMsg{
				ID: "e-" + randHexStr(8), Role: "system", Text: pmFailureMsg + "（本轮架构师已判定暂缓合入，已优先保留架构师阻断门禁）", IsError: true, At: time.Now().UnixMilli(),
			})
		}
	}

	// 5a. 架构师技术集成阻断（hold）：在自动补差预算内自动转交架构师增量补差；超限后再保守暂停等待人工裁决（即使同轮 PM 异常也绝不降级为 abnormal）
	if accDoc.Verdict == "hold" {
		if archHoldAutoRemediate {
			attachPM := pmReviewActive && pmValid && pmEffVerdict != "approve"
			updated, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
				if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
					return errors.New("stale acceptance generation")
				}
				if t.Status != wfTaskFinalReview || t.ArchivedAt > 0 {
					return errors.New("task no longer in final_review")
				}
				if accArt != nil {
					t.AcceptArtifactID = accArt.ID
					t.Artifacts = append(t.Artifacts, accArt)
				}
				if pmArt != nil {
					t.PMReviewArtifactID = pmArt.ID
					t.Artifacts = append(t.Artifacts, pmArt)
				}
				if pmRoundRec != nil {
					t.PMReviewRound = nextPMRound
					t.PMReviewedSHA = lockedIntSHA
					t.PMReviewVerdict = pmEffVerdict
					t.PMReviewSummary = strings.TrimSpace(pmDoc.Summary)
					t.PMOpenGaps = mergedGaps
					t.PMReviews = append(t.PMReviews, pmRoundRec)
				}
				t.ArchHoldRemediationsUsed++
				if attachPM && t.PMRemediationsUsed < pmBudget {
					t.PMRemediationsUsed++
				}
				t.FinalVerdict = ""
				t.FinalSummary = accDoc.Summary
				if len(accDoc.Blockers) > 0 {
					t.FinalBlockers = accDoc.Blockers
				} else if attachPM && strings.TrimSpace(accDoc.Summary) != "" {
					t.FinalBlockers = []string{oneLine(accDoc.Summary, 240)}
				} else {
					t.FinalBlockers = nil
				}
				t.HoldSource = ""
				t.PendingDeltaNote = ""
				t.DeltaAttachToLastPMReview = attachPM
				t.PMStep = wfPMDone
				t.ArchitectStep = wfArchDesign
				t.Status = wfTaskDeltaPlanning
				t.PausedFromStatus = ""
				t.PauseKind = ""
				t.ManualPaused = false
				t.WaitingReason = ""
				t.LastError = ""
				return nil
			})
			if uerr != nil || updated == nil {
				return false
			}
			appendFinalMsgs()
			var sysNote string
			if attachPM {
				sysNote = fmt.Sprintf("架构师终验发现 %d 项技术阻断且第 %d 轮 PM 复审发现 %d 项需求缺失，已自动移交架构师基于集成分支统一增量补差（第 %d/%d 轮），完成后自动重新验证。", len(accDoc.Blockers), nextPMRound, blockingCnt, updated.ArchHoldRemediationsUsed, archHoldBudget)
			} else {
				sysNote = fmt.Sprintf("架构师终验暂缓合入（%d 项技术阻断），已自动移交架构师基于集成分支执行增量补差（第 %d/%d 轮），完成后自动重新验证。", len(accDoc.Blockers), updated.ArchHoldRemediationsUsed, archHoldBudget)
			}
			h.appendMsg(taskID, "architect", WorkflowMsg{
				ID: "sys-" + randHexStr(8), Role: "system", Text: sysNote, At: time.Now().UnixMilli(),
			})
			h.broadcastLatestTask(taskID, updated)
			return h.runArchitectDeltaPlanning(ctx, taskID, acceptGen)
		}

		holdSource := "architect"
		reason := fmt.Sprintf("架构师终验仍建议暂缓合入（自动补差已达上限 %d 轮）：%s", archHoldBudget, oneLine(accDoc.Summary, 180))
		if len(accDoc.Blockers) > 0 {
			reason += "（阻断项：" + strings.Join(accDoc.Blockers, "；") + "）"
		}
		if pmReviewActive && pmValid && pmEffVerdict != "approve" {
			holdSource = "both"
			reason += fmt.Sprintf("；同时第 %d 轮 PM 需求复审发现 %d 项阻断缺失", nextPMRound, blockingCnt)
		} else if pmReviewActive && pmFailureMsg != "" {
			reason += "；另：" + oneLine(pmFailureMsg, 120)
		}
		updated, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
				return errors.New("stale acceptance generation")
			}
			if t.Status != wfTaskFinalReview || t.ArchivedAt > 0 {
				return errors.New("task no longer in final_review")
			}
			if accArt != nil {
				t.AcceptArtifactID = accArt.ID
				t.Artifacts = append(t.Artifacts, accArt)
			}
			if pmArt != nil {
				t.PMReviewArtifactID = pmArt.ID
				t.Artifacts = append(t.Artifacts, pmArt)
			}
			if pmRoundRec != nil {
				t.PMReviewRound = nextPMRound
				t.PMReviewedSHA = lockedIntSHA
				t.PMReviewVerdict = pmEffVerdict
				t.PMReviewSummary = strings.TrimSpace(pmDoc.Summary)
				t.PMOpenGaps = mergedGaps
				t.PMReviews = append(t.PMReviews, pmRoundRec)
			}
			t.FinalVerdict = "hold"
			t.FinalSummary = accDoc.Summary
			t.FinalBlockers = accDoc.Blockers
			t.HoldSource = holdSource
			t.DeltaAttachToLastPMReview = false
			t.PMStep = wfPMDone
			t.PausedFromStatus = wfTaskFinalReview
			t.Status = wfTaskPaused
			t.ManualPaused = false
			t.PauseKind = wfPauseHold
			t.LastError = reason
			t.WaitingReason = reason
			return nil
		})
		if uerr == nil && updated != nil {
			appendFinalMsgs()
			updated = h.broadcastLatestTask(taskID, updated)
			h.notifyWorkflow(updated, "waiting", "", "终验持续阻断待人工裁决 · "+updated.Title, reason, "accept:hold:"+lockedIntSHA)
		}
		return false
	}

	// 5b. 架构师通过 且 PM 复审通过（或已跳过）→ 进入 awaiting_merge
	if !pmReviewActive || pmEffVerdict == "approve" {
		curBaseSHA, _ := h.git.refSHA(ctx, t.ProjectPath, t.BaseBranch)
		if curBaseSHA == "" {
			curBaseSHA = t.BaseSHA
		}
		testNote := "全量集成测试"
		if !testsConfigured {
			testNote = "代码审阅（未配置自动化测试）"
		}
		pmNote := ""
		if pmReviewActive {
			pmNote = fmt.Sprintf("与第 %d 轮 PM 需求复审", nextPMRound)
		}
		updated, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
				return errors.New("stale acceptance generation")
			}
			if t.Status != wfTaskFinalReview || t.ArchivedAt > 0 {
				return errors.New("task no longer in final_review")
			}
			if accArt != nil {
				t.AcceptArtifactID = accArt.ID
				t.Artifacts = append(t.Artifacts, accArt)
			}
			if pmArt != nil {
				t.PMReviewArtifactID = pmArt.ID
				t.Artifacts = append(t.Artifacts, pmArt)
			}
			if pmRoundRec != nil {
				t.PMReviewRound = nextPMRound
				t.PMReviewedSHA = lockedIntSHA
				t.PMReviewVerdict = "approve"
				t.PMReviewSummary = strings.TrimSpace(pmDoc.Summary)
				t.PMOpenGaps = mergedGaps
				t.PMReviews = append(t.PMReviews, pmRoundRec)
			} else if t.PMReviewVerdict == "" {
				t.PMReviewVerdict = "skipped"
			}
			t.IntegrationSHA = lockedIntSHA
			t.CurrentBaseSHA = curBaseSHA
			t.FinalVerdict = "approve"
			t.FinalSummary = accDoc.Summary
			t.FinalBlockers = nil
			t.HoldSource = ""
			t.DeltaAttachToLastPMReview = false
			t.ArchitectStep = wfArchDone
			t.PMStep = wfPMDone
			t.Status = wfTaskAwaitingMerge
			t.PausedFromStatus = ""
			t.PauseKind = ""
			t.ManualPaused = false
			t.LastError = ""
			t.WaitingReason = fmt.Sprintf("全部 %d 个单元已通过%s、架构师终验%s，请确认合入 %s", len(t.Units), testNote, pmNote, t.BaseBranch)
			return nil
		})
		if uerr == nil && updated != nil {
			appendFinalMsgs()
			updated = h.broadcastLatestTask(taskID, updated)
			h.notifyWorkflow(updated, "waiting", "", "终验与需求复审通过待合入主线 · "+updated.Title, updated.WaitingReason, "gate:merge:"+lockedIntSHA)
		}
		return false
	}

	// 5c. PM 需求复审发现阻断缺口，但自动补差轮次已达上限 → 止损暂停等待人工裁决
	if budgetExhausted {
		reason := fmt.Sprintf("第 %d 轮 PM 需求复审仍发现 %d 项阻断缺失（已达自动补差上限 %d 轮），请人工选择继续补差或忽略并放行合入", nextPMRound, blockingCnt, pmBudget)
		updated, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
				return errors.New("stale acceptance generation")
			}
			if t.Status != wfTaskFinalReview || t.ArchivedAt > 0 {
				return errors.New("task no longer in final_review")
			}
			if accArt != nil {
				t.AcceptArtifactID = accArt.ID
				t.Artifacts = append(t.Artifacts, accArt)
			}
			if pmArt != nil {
				t.PMReviewArtifactID = pmArt.ID
				t.Artifacts = append(t.Artifacts, pmArt)
			}
			if pmRoundRec != nil {
				t.PMReviewRound = nextPMRound
				t.PMReviewedSHA = lockedIntSHA
				t.PMReviewVerdict = pmEffVerdict
				t.PMReviewSummary = strings.TrimSpace(pmDoc.Summary)
				t.PMOpenGaps = mergedGaps
				t.PMReviews = append(t.PMReviews, pmRoundRec)
			}
			t.FinalVerdict = "hold"
			t.FinalSummary = accDoc.Summary
			t.FinalBlockers = nil
			t.HoldSource = "pm_budget"
			t.DeltaAttachToLastPMReview = false
			t.PMStep = wfPMDone
			t.PausedFromStatus = wfTaskFinalReview
			t.Status = wfTaskPaused
			t.ManualPaused = false
			t.PauseKind = wfPauseHold
			t.LastError = reason
			t.WaitingReason = reason
			return nil
		})
		if uerr == nil && updated != nil {
			appendFinalMsgs()
			updated = h.broadcastLatestTask(taskID, updated)
			h.notifyWorkflow(updated, "waiting", "", "需求复审达轮次上限待人工裁决 · "+updated.Title, reason, "accept:pm_budget:"+lockedIntSHA)
		}
		return false
	}

	// 5d. PM 判小任务缺失（minor_fix）→ 引擎直接合成 1 个快修单元并回到 executing 走完「编码 -> 测试 -> 多方审查 -> 合并 -> 复审」
	if pmEffVerdict == "minor_fix" {
		var spawnedUnitID string
		updated, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
				return errors.New("stale acceptance generation")
			}
			if t.Status != wfTaskFinalReview || t.ArchivedAt > 0 {
				return errors.New("task no longer in final_review")
			}
			if accArt != nil {
				t.AcceptArtifactID = accArt.ID
				t.Artifacts = append(t.Artifacts, accArt)
			}
			if pmArt != nil {
				t.PMReviewArtifactID = pmArt.ID
				t.Artifacts = append(t.Artifacts, pmArt)
			}
			feat, unit := synthesizePMFixUnit(t, nextPMRound, pmDoc.FixBrief, pmDoc.FixAcceptance, mergedGaps, "")
			spawnedUnitID = unit.ID
			t.Features = append(t.Features, feat)
			t.Units = append(t.Units, unit)
			if pmRoundRec != nil {
				pmRoundRec.SpawnedUnitIDs = []string{unit.ID}
				t.PMReviews = append(t.PMReviews, pmRoundRec)
			}
			t.PMReviewRound = nextPMRound
			t.PMRemediationsUsed++
			t.PMReviewedSHA = lockedIntSHA
			t.PMReviewVerdict = "minor_fix"
			t.PMReviewSummary = strings.TrimSpace(pmDoc.Summary)
			t.PMOpenGaps = mergedGaps
			t.FinalVerdict = ""
			t.FinalSummary = accDoc.Summary
			t.FinalBlockers = nil
			t.HoldSource = ""
			t.DeltaAttachToLastPMReview = false
			t.PMStep = wfPMDone
			t.ArchitectStep = wfArchMonitor
			t.Status = wfTaskExecuting
			t.PausedFromStatus = ""
			t.PauseKind = ""
			t.ManualPaused = false
			t.WaitingReason = ""
			t.LastError = ""
			recomputeFeatureStatuses(t)
			return nil
		})
		if uerr != nil || updated == nil {
			return false
		}
		appendFinalMsgs()
		h.appendMsg(taskID, "pm", WorkflowMsg{
			ID: "sys-" + randHexStr(8), Role: "system", Text: fmt.Sprintf("已自动创建快修单元 %s 派遣程序员补齐，测试与多方审查通过后将自动再次进入需求复审。", spawnedUnitID), At: time.Now().UnixMilli(),
		})
		h.broadcastLatestTask(taskID, updated)
		return true
	}

	// 5e. PM 判大需求缺失（major_replan）→ 原子切换至 delta_planning 并执行架构师增量补差规划
	updated, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
			return errors.New("stale acceptance generation")
		}
		if t.Status != wfTaskFinalReview || t.ArchivedAt > 0 {
			return errors.New("task no longer in final_review")
		}
		if accArt != nil {
			t.AcceptArtifactID = accArt.ID
			t.Artifacts = append(t.Artifacts, accArt)
		}
		if pmArt != nil {
			t.PMReviewArtifactID = pmArt.ID
			t.Artifacts = append(t.Artifacts, pmArt)
		}
		if pmRoundRec != nil {
			t.PMReviews = append(t.PMReviews, pmRoundRec)
		}
		t.PMReviewRound = nextPMRound
		t.PMRemediationsUsed++
		t.PMReviewedSHA = lockedIntSHA
		t.PMReviewVerdict = "major_replan"
		t.PMReviewSummary = strings.TrimSpace(pmDoc.Summary)
		t.PMOpenGaps = mergedGaps
		t.FinalVerdict = ""
		t.FinalSummary = accDoc.Summary
		t.FinalBlockers = nil
		t.HoldSource = ""
		t.PendingDeltaNote = ""
		t.DeltaAttachToLastPMReview = true
		t.PMStep = wfPMDone
		t.ArchitectStep = wfArchDesign
		t.Status = wfTaskDeltaPlanning
		t.PausedFromStatus = ""
		t.PauseKind = ""
		t.ManualPaused = false
		t.WaitingReason = ""
		t.LastError = ""
		return nil
	})
	if uerr != nil || updated == nil {
		return false
	}
	appendFinalMsgs()
	h.appendMsg(taskID, "pm", WorkflowMsg{
		ID: "sys-" + randHexStr(8), Role: "system", Text: fmt.Sprintf("第 %d 轮需求复审发现大块需求缺失，已自动移交架构师基于集成分支执行增量补差规划。", nextPMRound), At: time.Now().UnixMilli(),
	})
	h.broadcastLatestTask(taskID, updated)
	return h.runArchitectDeltaPlanning(ctx, taskID, acceptGen)
}

// runArchitectDeltaPlanning 架构师基于当前集成分支锁定快照执行增量补差规划，保留历史已完成单元并追加新单元自动执行。
func (h *workflowHub) runArchitectDeltaPlanning(ctx context.Context, taskID string, acceptGen uint64) bool {
	if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
		return false
	}
	task, ok := h.store.get(taskID)
	if !ok || task.Status != wfTaskDeltaPlanning || task.ArchivedAt > 0 {
		return false
	}
	attachPM := task.DeltaAttachToLastPMReview
	deltaSeq := 1
	for _, a := range task.Artifacts {
		if a != nil && a.Kind == "delta_plan" {
			deltaSeq++
		}
	}
	round := max(task.PMReviewRound, task.ArchHoldRemediationsUsed, deltaSeq, 1)

	archActivity := fmt.Sprintf("第 %d 轮终验阻断增量补差规划中", max(task.ArchHoldRemediationsUsed, 1))
	if attachPM {
		archActivity = fmt.Sprintf("第 %d 轮缺失增量规划中", max(task.PMReviewRound, 1))
	}
	archTok := h.beginChannelActivity(taskID, "architect", archActivity)
	defer h.clearChannelActivity(taskID, "architect", archTok)

	intDir, lockedIntSHA, err := h.git.createIntegrationWorktree(ctx, h.s.cfg.Root, task.ProjectPath, task.Project, task.ShortID, task.IntegrationBranch)
	if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
		return false
	}
	if err != nil {
		h.failDeltaPlanning(taskID, acceptGen, "创建增量规划只读 worktree 失败: "+err.Error())
		return false
	}

	specText := task.SpecSummary
	if task.SpecArtifactID != "" {
		if b, rerr := h.store.readArtifact(taskID, task.SpecArtifactID); rerr == nil {
			specText = string(b)
		}
	}
	archText := ""
	if task.ArchArtifactID != "" {
		if b, rerr := h.store.readArtifact(taskID, task.ArchArtifactID); rerr == nil {
			archText = string(b)
		}
	}
	diffStat, _, _ := h.git.diffRangeText(ctx, task.ProjectPath, task.BaseSHA, lockedIntSHA, 16<<10)

	existingFeatIDs := make([]string, 0, len(task.Features))
	featSlugs := map[string]bool{}
	for _, f := range task.Features {
		existingFeatIDs = append(existingFeatIDs, f.ID)
		featSlugs[strings.ToLower(f.ID)] = true
	}
	existingUnitIDs := make([]string, 0, len(task.Units))
	for _, u := range task.Units {
		existingUnitIDs = append(existingUnitIDs, u.ID)
	}
	fallbackFeatID := nextUniquePlanID(featSlugs, fmt.Sprintf("gap-r%d", round))
	suggestedUnitPre := fmt.Sprintf("gap%d-u", round)

	var pmSummary, replanBrief, archSummary string
	var openGaps []WorkflowPMGap
	if attachPM {
		pmSummary = task.PMReviewSummary
		openGaps = task.PMOpenGaps
		if len(task.PMReviews) > 0 {
			replanBrief = task.PMReviews[len(task.PMReviews)-1].ReplanBrief
		}
	}
	if !attachPM || len(task.FinalBlockers) > 0 {
		archSummary = task.FinalSummary
	}

	var deltaPlan DeltaPlanDoc
	var lastValErr string
	for attempt := 1; attempt <= 2; attempt++ {
		if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
			return false
		}
		prompt := buildArchitectDeltaPlanPrompt(task, deltaPlanPromptInput{
			Round:            round,
			LockedIntSHA:     lockedIntSHA,
			SpecText:         specText,
			ArchText:         archText,
			DiffStat:         diffStat,
			PMSummary:        pmSummary,
			ReplanBrief:      replanBrief,
			OpenGaps:         openGaps,
			ArchSummary:      archSummary,
			ArchBlockers:     task.FinalBlockers,
			HumanNote:        task.PendingDeltaNote,
			ValidationErr:    lastValErr,
			ExistingFeatIDs:  existingFeatIDs,
			ExistingUnitIDs:  existingUnitIDs,
			SuggestedFeatID:  fallbackFeatID,
			SuggestedUnitPre: suggestedUnitPre,
		})

		var out HeadlessReviewOutput
		var runErr error
		if err := h.slots.acquire(ctx, task.RoleConfig.MaxConcurrentAgents); err != nil {
			return false
		}
		func() {
			defer h.slots.release()
			for try := 1; try <= 2; try++ {
				out, runErr = h.factory.RunHeadlessJSON(ctx, HeadlessReviewOpts{
					WorkDir:       intDir,
					Endpoint:      task.RoleConfig.Architect,
					Prompt:        prompt,
					Schema:        wfDeltaPlanSchemaJSON,
					Timeout:       wfArchitectHeadlessTimeout,
					AgyExtraAllow: h.effectiveAgyExtraAllow(task.ID, task),
				})
				if runErr == nil || ctx.Err() != nil {
					break
				}
				if _, okRetry := workflowTransientRetryable(task.RoleConfig.Architect.Agent, runErr.Error()); !okRetry || try >= 2 {
					break
				}
				if serr := workflowSleepCtx(ctx, h.retryBackoff(try)); serr != nil {
					runErr = serr
					break
				}
			}
		}()
		if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
			return false
		}
		if runErr != nil {
			h.failDeltaPlanning(taskID, acceptGen, "架构师增量补差规划出错: "+runErr.Error())
			return false
		}
		if driftErr := h.git.verifyTrackedAndHeadUnchanged(ctx, intDir, lockedIntSHA); driftErr != nil {
			if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
				return false
			}
			h.failDeltaPlanning(taskID, acceptGen, "架构师增量规划后集成工作区内容漂移: "+driftErr.Error())
			return false
		}

		var cand DeltaPlanDoc
		if err := json.Unmarshal(out.StructuredOutput, &cand); err != nil {
			lastValErr = "增量规划 JSON 解析失败: " + err.Error()
			continue
		}
		if err := validateDeltaPlanDAG(task.Features, task.Units, &cand, fallbackFeatID); err != nil {
			lastValErr = err.Error()
			continue
		}
		deltaPlan = cand
		lastValErr = ""
		break
	}
	if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
		return false
	}
	if lastValErr != "" {
		h.failDeltaPlanning(taskID, acceptGen, "架构师增量补差计划校验失败: "+lastValErr)
		return false
	}

	planBytes, _ := json.MarshalIndent(deltaPlan, "", "  ")
	deltaPlanArt, _ := h.store.writeArtifact(taskID, "delta_plan", fmt.Sprintf("delta-plan-r%d.json", round), "", round, "application/json", planBytes)
	var deltaArchArt, mergedArchArt *WorkflowArtifact
	if strings.TrimSpace(deltaPlan.ArchitectureDelta) != "" {
		deltaArchArt, _ = h.store.writeArtifact(taskID, "delta_arch", fmt.Sprintf("delta-arch-r%d.md", round), "", round, "text/markdown; charset=utf-8", []byte(deltaPlan.ArchitectureDelta))
		combinedArch := strings.TrimSpace(archText)
		if combinedArch != "" {
			combinedArch += fmt.Sprintf("\n\n---\n\n## 第 %d 轮需求复审增量架构补充\n\n%s\n", round, strings.TrimSpace(deltaPlan.ArchitectureDelta))
		} else {
			combinedArch = strings.TrimSpace(deltaPlan.ArchitectureDelta)
		}
		mergedArchArt, _ = h.store.writeArtifact(taskID, "arch", fmt.Sprintf("02-arch-r%d.md", round), "", round, "text/markdown; charset=utf-8", []byte(combinedArch))
	}

	var msgMD strings.Builder
	if attachPM {
		fmt.Fprintf(&msgMD, "# 架构师增量补差规划（第 %d 轮复审）\n\n", round)
	} else {
		msgMD.WriteString("# 架构师增量补差规划（技术集成阻断修复）\n\n")
	}
	if strings.TrimSpace(deltaPlan.Summary) != "" {
		msgMD.WriteString(strings.TrimSpace(deltaPlan.Summary) + "\n\n")
	}
	fmt.Fprintf(&msgMD, "基于集成分支 `%s`（`%s`）追加 **%d 个增量单元**：\n", task.IntegrationBranch, shortSHA(lockedIntSHA), len(deltaPlan.Units))
	for _, u := range deltaPlan.Units {
		fmt.Fprintf(&msgMD, "- `%s`（特性 `%s`）：%s\n", u.ID, u.FeatureID, u.Title)
	}

	now := time.Now().UnixMilli()
	updated, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if ctx.Err() != nil || !h.isCurrentAcceptGen(taskID, acceptGen) {
			return errors.New("stale delta planning generation")
		}
		if t.Status != wfTaskDeltaPlanning || t.ArchivedAt > 0 {
			return errors.New("task no longer in delta_planning")
		}
		// 事务内再次校验防并发追加碰撞
		if err := validateDeltaPlanDAG(t.Features, t.Units, &deltaPlan, fallbackFeatID); err != nil {
			return err
		}
		if deltaPlanArt != nil {
			t.Artifacts = append(t.Artifacts, deltaPlanArt)
		}
		if deltaArchArt != nil {
			t.Artifacts = append(t.Artifacts, deltaArchArt)
		}
		if mergedArchArt != nil {
			t.ArchArtifactID = mergedArchArt.ID
			t.Artifacts = append(t.Artifacts, mergedArchArt)
		}

		// 先追加模型显式声明的特性，再仅当所有已有及本批特性均未包含 fallbackFeatID（大小写无关）时才补充兜底特性
		for _, f := range deltaPlan.Features {
			t.Features = append(t.Features, &WorkflowFeature{
				ID:        f.ID,
				Seq:       len(t.Features) + 1,
				Title:     f.Title,
				Summary:   f.Summary,
				DependsOn: f.DependsOn,
				Status:    "pending",
			})
		}
		needFallbackFeat := false
		for _, u := range deltaPlan.Units {
			if strings.EqualFold(u.FeatureID, fallbackFeatID) {
				needFallbackFeat = true
				break
			}
		}
		if needFallbackFeat && !hasFeatureSlug(t.Features, fallbackFeatID) {
			fallbackTitle := fmt.Sprintf("需求复审增量 · 第 %d 轮", round)
			if !t.DeltaAttachToLastPMReview {
				fallbackTitle = "技术集成补差"
			}
			t.Features = append(t.Features, &WorkflowFeature{
				ID:      fallbackFeatID,
				Seq:     len(t.Features) + 1,
				Title:   fallbackTitle,
				Summary: oneLine(deltaPlan.Summary, 120),
				Status:  "pending",
			})
		}

		unitSource := "arch_hold_replan"
		unitPMRound := max(t.ArchHoldRemediationsUsed, 1)
		if t.DeltaAttachToLastPMReview {
			unitSource = "pm_major_replan"
			unitPMRound = max(t.PMReviewRound, 1)
		}
		spawned := make([]string, 0, len(deltaPlan.Units))
		for _, u := range deltaPlan.Units {
			spawned = append(spawned, u.ID)
			t.Units = append(t.Units, &WorkflowUnit{
				ID:             u.ID,
				FeatureID:      u.FeatureID,
				Seq:            len(t.Units) + 1,
				Title:          u.Title,
				Brief:          u.Brief,
				Acceptance:     u.Acceptance,
				HintPaths:      u.HintPaths,
				DependsOn:      u.DependsOn,
				SuggestedTests: u.SuggestedTests,
				ApprovedTests:  slices.Clone(t.RoleConfig.TestSteps),
				Source:         unitSource,
				PMReviewRound:  unitPMRound,
				Status:         wfUnitQueued,
				ActiveActor:    "none",
				Generation:     1,
				Attempt:        1,
				UpdatedAt:      now,
			})
		}
		if t.DeltaAttachToLastPMReview && len(t.PMReviews) > 0 {
			last := t.PMReviews[len(t.PMReviews)-1]
			last.SpawnedUnitIDs = append(last.SpawnedUnitIDs, spawned...)
		}
		t.IntegrationSHA = lockedIntSHA
		t.PendingDeltaNote = ""
		t.DeltaAttachToLastPMReview = false
		t.FinalVerdict = ""
		t.FinalBlockers = nil
		t.HoldSource = ""
		t.ArchitectStep = wfArchMonitor
		t.PMStep = wfPMDone
		t.Status = wfTaskExecuting
		t.PausedFromStatus = ""
		t.PauseKind = ""
		t.ManualPaused = false
		t.WaitingReason = ""
		t.LastError = ""
		recomputeFeatureStatuses(t)
		return nil
	})
	if uerr != nil || updated == nil {
		if uerr != nil && ctx.Err() == nil && h.isCurrentAcceptGen(taskID, acceptGen) {
			h.failDeltaPlanning(taskID, acceptGen, "提交增量补差计划失败: "+uerr.Error())
		}
		return false
	}
	h.appendMsg(taskID, "architect", WorkflowMsg{
		ID: "dp-" + randHexStr(8), Role: "assistant", Author: roleDisplayName(wfRoleArchitect), Agent: normAgent(task.RoleConfig.Architect.Agent), Text: msgMD.String(), At: time.Now().UnixMilli(),
	})
	h.broadcastLatestTask(taskID, updated)
	return true
}

func (h *workflowHub) failDeltaPlanning(taskID string, acceptGen uint64, reason string) {
	if !h.isCurrentAcceptGen(taskID, acceptGen) {
		return
	}
	var updated bool
	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if !h.isCurrentAcceptGen(taskID, acceptGen) {
			return nil
		}
		if t.Status != wfTaskDeltaPlanning || t.ArchivedAt > 0 {
			return nil
		}
		t.PausedFromStatus = wfTaskDeltaPlanning
		t.Status = wfTaskPaused
		t.ManualPaused = false
		t.PauseKind = wfPauseAbnormal
		t.LastError = reason
		t.WaitingReason = reason
		updated = true
		return nil
	})
	if err != nil || !updated || t == nil {
		return
	}
	h.appendMsg(taskID, "architect", WorkflowMsg{
		ID: "e-" + randHexStr(8), Role: "system", Text: reason, IsError: true, At: time.Now().UnixMilli(),
	})
	t = h.broadcastLatestTask(taskID, t)
	if h.guardianAutoHandlesEvent(t) {
		h.triggerGuardianHook(taskID, "hook:task_paused", "architect", guardianSignal{
			Kind:    "task_paused",
			Target:  "architect",
			Summary: "增量补差规划阶段异常暂停：" + oneLine(reason, 180),
			SigKey:  "delta_plan_paused:" + oneLine(reason, 80),
		})
	} else {
		h.notifyWorkflow(t, "error", "", "架构增量补差规划出错 · "+t.Title, reason, "delta_plan_fail:"+oneLine(reason, 60))
	}
}

type AcceptanceActionReq struct {
	ExpectedVersion int64  `json:"expectedVersion"`
	Action          string `json:"action"` // waive_and_merge | continue_minor_fix | continue_major_replan | reverify
	Note            string `json:"note,omitempty"`
}

// acceptanceAction 处理终验/需求复审暂停（PauseKind == hold）时的人工裁决动作。
func (h *workflowHub) acceptanceAction(ctx context.Context, taskID string, req AcceptanceActionReq) (*WorkflowTask, error) {
	switch req.Action {
	case "waive_and_merge", "continue_minor_fix", "continue_major_replan", "reverify":
	default:
		return nil, fmt.Errorf("未知验收裁决动作: %s", req.Action)
	}
	if req.ExpectedVersion <= 0 {
		return nil, errors.New("缺少 expectedVersion，请刷新页面后重试")
	}
	if err := h.beginTaskOp(taskID, "acceptance_action"); err != nil {
		return nil, err
	}
	released := false
	release := func() {
		if !released {
			released = true
			h.endTaskOp(taskID)
		}
	}
	defer release()

	snap, ok := h.store.get(taskID)
	if !ok {
		return nil, os.ErrNotExist
	}
	if snap.ArchivedAt > 0 {
		return nil, errTaskArchived
	}
	if snap.Status != wfTaskPaused || snap.PauseKind != wfPauseHold {
		return nil, fmt.Errorf("当前任务状态（%s/%s）不处于终验待裁决暂停态", snap.Status, snap.PauseKind)
	}

	switch req.Action {
	case "waive_and_merge":
		if snap.HoldSource != "pm_budget" {
			return nil, errors.New("仅在架构师终验已通过、PM 需求复审达上限暂停时才允许忽略并放行合入；架构师技术阻断请先修复或重新验证")
		}
		if snap.IntegrationBranch == "" || snap.IntegrationSHA == "" {
			return nil, errors.New("缺少已锁定的集成分支提交，无法放行合入")
		}
		curBaseSHA, _ := h.git.refSHA(ctx, snap.ProjectPath, snap.BaseBranch)
		if curBaseSHA == "" {
			curBaseSHA = snap.BaseSHA
		}
		var waivedCount int
		updated, err := h.store.update(taskID, req.ExpectedVersion, func(t *WorkflowTask) error {
			if t.ArchivedAt > 0 {
				return errTaskArchived
			}
			if t.Status != wfTaskPaused || t.PauseKind != wfPauseHold || t.HoldSource != "pm_budget" {
				return errors.New("任务状态已变更，无法放行合入")
			}
			for _, u := range t.Units {
				if u.Status != wfUnitDone {
					return fmt.Errorf("执行单元 %s 尚未完成（%s），无法放行合入", u.ID, u.Status)
				}
			}
			for i := range t.PMOpenGaps {
				if t.PMOpenGaps[i].Status == "open" {
					t.PMOpenGaps[i].Status = "waived"
					waivedCount++
				}
			}
			if len(t.PMReviews) > 0 {
				t.PMReviews[len(t.PMReviews)-1].ActionTaken = "waived_by_human"
			}
			t.CurrentBaseSHA = curBaseSHA
			t.PMReviewVerdict = "waived"
			t.FinalVerdict = "approve"
			t.FinalBlockers = nil
			t.HoldSource = ""
			t.ArchitectStep = wfArchDone
			t.PMStep = wfPMDone
			t.Status = wfTaskAwaitingMerge
			t.PausedFromStatus = ""
			t.PauseKind = ""
			t.ManualPaused = false
			t.LastError = ""
			t.WaitingReason = fmt.Sprintf("架构师终验已通过（人工已忽略剩余 %d 项 PM 需求复审缺口），请确认合入 %s", waivedCount, t.BaseBranch)
			return nil
		})
		if err != nil {
			return nil, err
		}
		h.appendMsg(taskID, "pm", WorkflowMsg{
			ID: "sys-" + randHexStr(8), Role: "system", Text: fmt.Sprintf("用户已人工忽略剩余 %d 项需求复审缺口并放行进入主线合入确认。", waivedCount), At: time.Now().UnixMilli(),
		})
		release()
		updated = h.broadcastLatestTask(taskID, updated)
		return updated, nil

	case "continue_minor_fix":
		// 严格正向白名单：仅 pm_budget 允许直派程序员快修；架构师技术阻断或双重阻断（both）须走架构增量补差或重新集成验证
		if snap.HoldSource != "pm_budget" {
			return nil, errors.New("仅在架构师终验已通过、PM 需求复审达上限暂停时才允许直派程序员快修；含架构师技术阻断请使用「交架构师增量补差」")
		}
		if snap.IntegrationBranch == "" {
			return nil, errors.New("缺少集成分支，无法创建补差单元")
		}
		var spawnedID string
		updated, err := h.store.update(taskID, req.ExpectedVersion, func(t *WorkflowTask) error {
			if t.ArchivedAt > 0 {
				return errTaskArchived
			}
			if t.Status != wfTaskPaused || t.PauseKind != wfPauseHold || t.HoldSource != "pm_budget" {
				return errors.New("任务状态已变更，无法创建快修单元")
			}
			round := max(t.PMReviewRound, 1)
			var lastBrief string
			var lastAcc []string
			if len(t.PMReviews) > 0 {
				last := t.PMReviews[len(t.PMReviews)-1]
				lastBrief = last.FixBrief
				if lastBrief == "" {
					lastBrief = last.ReplanBrief
				}
				lastAcc = last.FixAcceptance
			}
			feat, unit := synthesizePMFixUnit(t, round, lastBrief, lastAcc, t.PMOpenGaps, req.Note)
			spawnedID = unit.ID
			t.Features = append(t.Features, feat)
			t.Units = append(t.Units, unit)
			if len(t.PMReviews) > 0 {
				last := t.PMReviews[len(t.PMReviews)-1]
				last.ActionTaken = "minor_fix_unit"
				last.SpawnedUnitIDs = append(last.SpawnedUnitIDs, unit.ID)
			}
			t.PMReviewExtraBudget++
			t.PMRemediationsUsed++
			t.FinalVerdict = ""
			t.FinalBlockers = nil
			t.HoldSource = ""
			t.ArchitectStep = wfArchMonitor
			t.PMStep = wfPMDone
			t.Status = wfTaskExecuting
			t.PausedFromStatus = ""
			t.PauseKind = ""
			t.ManualPaused = false
			t.WaitingReason = ""
			t.LastError = ""
			recomputeFeatureStatuses(t)
			return nil
		})
		if err != nil {
			return nil, err
		}
		h.appendMsg(taskID, "pm", WorkflowMsg{
			ID: "sys-" + randHexStr(8), Role: "system", Text: fmt.Sprintf("用户已授权追加 1 轮补差，创建快修单元 %s 派遣程序员修复。", spawnedID), At: time.Now().UnixMilli(),
		})
		release()
		h.ensureWatchdog()
		h.broadcastLatestTask(taskID, updated)
		h.scheduleUnits(taskID)
		latest, _ := h.store.get(taskID)
		return latest, nil

	case "continue_major_replan":
		if snap.IntegrationBranch == "" {
			return nil, errors.New("缺少集成分支，无法执行增量补差规划")
		}
		if cerr := h.cancelAcceptancePipeline(taskID); cerr != nil {
			return nil, cerr
		}
		updated, err := h.store.update(taskID, req.ExpectedVersion, func(t *WorkflowTask) error {
			if t.ArchivedAt > 0 {
				return errTaskArchived
			}
			if t.Status != wfTaskPaused || t.PauseKind != wfPauseHold {
				return errors.New("任务状态已变更，无法启动增量补差规划")
			}
			attachPM := lastPMReviewMatchesCurrentHold(t)
			t.DeltaAttachToLastPMReview = attachPM
			if attachPM {
				t.PMReviewExtraBudget++
				t.PMRemediationsUsed++
				t.PMReviews[len(t.PMReviews)-1].ActionTaken = "major_replan"
			}
			if t.HoldSource == "architect" || t.HoldSource == "both" {
				t.ArchHoldExtraBudget++
				t.ArchHoldRemediationsUsed++
			}
			t.PendingDeltaNote = strings.TrimSpace(req.Note)
			t.FinalVerdict = ""
			t.HoldSource = ""
			t.ArchitectStep = wfArchDesign
			t.PMStep = wfPMDone
			t.Status = wfTaskDeltaPlanning
			t.PausedFromStatus = ""
			t.PauseKind = ""
			t.ManualPaused = false
			t.WaitingReason = ""
			t.LastError = ""
			return nil
		})
		if err != nil {
			return nil, err
		}
		h.appendMsg(taskID, "architect", WorkflowMsg{
			ID: "sys-" + randHexStr(8), Role: "system", Text: "用户已授权追加 1 轮增量补差，移交架构师基于当前集成分支拆解补齐方案。", At: time.Now().UnixMilli(),
		})
		launchDelta, _, _ := h.prepareAcceptancePipeline(taskID, true)
		release()
		h.ensureWatchdog()
		updated = h.broadcastLatestTask(taskID, updated)
		if launchDelta != nil {
			launchDelta("delta-plan", func(ctx context.Context, gen uint64) bool {
				return h.runArchitectDeltaPlanning(ctx, taskID, gen)
			})
		}
		return updated, nil

	case "reverify":
		if cerr := h.cancelAcceptancePipeline(taskID); cerr != nil {
			return nil, cerr
		}
		updated, err := h.store.update(taskID, req.ExpectedVersion, func(t *WorkflowTask) error {
			if t.ArchivedAt > 0 {
				return errTaskArchived
			}
			if t.Status != wfTaskPaused || t.PauseKind != wfPauseHold {
				return errors.New("任务状态已变更，无法重新验证")
			}
			t.Status = wfTaskIntegrating
			t.ArchitectStep = wfArchAccept
			t.PMStep = wfPMDone
			t.DeltaAttachToLastPMReview = false
			t.FinalVerdict = ""
			t.FinalBlockers = nil
			t.HoldSource = ""
			t.PausedFromStatus = ""
			t.PauseKind = ""
			t.ManualPaused = false
			t.WaitingReason = ""
			t.LastError = ""
			return nil
		})
		if err != nil {
			return nil, err
		}
		launchInt, _, _ := h.prepareAcceptancePipeline(taskID, true)
		release()
		h.ensureWatchdog()
		h.broadcastTask(updated)
		if launchInt != nil {
			launchInt("reverify-integrate", func(ctx context.Context, gen uint64) bool {
				return h.runIntegrationAndAcceptance(ctx, taskID, gen)
			})
		}
		return updated, nil
	}
	return nil, errors.New("未处理的验收裁决动作")
}

func (h *workflowHub) failIntegration(taskID, pausedFrom string, acceptGen uint64, reason string) {
	if !h.isCurrentAcceptGen(taskID, acceptGen) {
		return
	}
	var updated bool
	t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if !h.isCurrentAcceptGen(taskID, acceptGen) {
			return nil
		}
		// 严格要求任务仍处于集成或终验阶段，绝不让迟到错误覆盖用户已提交的手动暂停/取消/归档
		if (t.Status != wfTaskIntegrating && t.Status != wfTaskFinalReview) || t.ArchivedAt > 0 {
			return nil
		}
		t.PausedFromStatus = pausedFrom
		t.Status = wfTaskPaused
		t.ManualPaused = false
		t.PauseKind = wfPauseAbnormal
		if t.PMStep == wfPMReview {
			t.PMStep = wfPMDone
		}
		t.LastError = reason
		t.WaitingReason = reason
		updated = true
		return nil
	})
	if err != nil || !updated || t == nil {
		return
	}
	h.appendMsg(taskID, "architect", WorkflowMsg{
		ID: "e-" + randHexStr(8), Role: "system", Text: reason, IsError: true, At: time.Now().UnixMilli(),
	})
	t = h.broadcastLatestTask(taskID, t)
	if h.guardianAutoHandlesEvent(t) {
		h.triggerGuardianHook(taskID, "hook:task_paused", "architect", guardianSignal{
			Kind:    "task_paused",
			Target:  "architect",
			Summary: fmt.Sprintf("集成/终验阶段（%s）异常暂停：%s", pausedFrom, oneLine(reason, 180)),
			SigKey:  "int_paused:" + pausedFrom + ":" + oneLine(reason, 80),
		})
	} else {
		h.notifyWorkflow(t, "error", "", "集成验证失败 · "+t.Title, reason, "int_fail:"+oneLine(reason, 60))
	}
}

type MergeMainReq struct {
	ExpectedVersion int64  `json:"expectedVersion"`
	ExpectedBaseSHA string `json:"expectedBaseSha,omitempty"`
	Cleanup         bool   `json:"cleanup"`
}

func (h *workflowHub) mergeMain(ctx context.Context, taskID string, req MergeMainReq) (*WorkflowTask, error) {
	if err := h.beginMergeTask(taskID); err != nil {
		return nil, err
	}
	defer h.endMergeTask(taskID)

	// 1. 在单一状态事务内原子校验阶段、终验结论、全部单元完成度并认领 awaiting_merge -> merging
	claimed, err := h.store.update(taskID, req.ExpectedVersion, func(t *WorkflowTask) error {
		if t.ArchivedAt > 0 {
			return errTaskArchived
		}
		if t.Status != wfTaskAwaitingMerge {
			return fmt.Errorf("当前任务状态 %s 不能合入主线（仅 awaiting_merge 允许合入）", t.Status)
		}
		if t.FinalVerdict == "hold" {
			return errors.New("架构师终验结论为暂缓合入，拒绝合入主线")
		}
		if t.PMReviewVerdict == "minor_fix" || t.PMReviewVerdict == "major_replan" {
			return errors.New("产品经理需求复审尚未通过，拒绝合入主线")
		}
		if t.IntegrationBranch == "" || t.IntegrationSHA == "" {
			return errors.New("当前任务缺少已锁定的集成分支或终验提交")
		}
		for _, u := range t.Units {
			if u.Status != wfUnitDone {
				return fmt.Errorf("执行单元 %s 尚未完成（%s），拒绝合入主线", u.ID, u.Status)
			}
		}
		t.Status = wfTaskMerging
		t.LastError = ""
		return nil
	})
	if err != nil {
		return nil, err
	}
	h.broadcastTask(claimed)

	revertMerging := func(errMsg string) {
		liveBase, _ := h.git.refSHA(ctx, claimed.ProjectPath, claimed.BaseBranch)
		if reverted, rerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if t.Status == wfTaskMerging {
				t.Status = wfTaskAwaitingMerge
			}
			if liveBase != "" {
				t.CurrentBaseSHA = liveBase
			}
			t.LastError = errMsg
			return nil
		}); rerr == nil && reverted != nil {
			h.broadcastTask(reverted)
		}
	}

	expectedBase := strings.TrimSpace(req.ExpectedBaseSHA)
	if expectedBase == "" {
		liveBase, _ := h.git.refSHA(ctx, claimed.ProjectPath, claimed.BaseBranch)
		mainMoved := (claimed.CurrentBaseSHA != "" && claimed.BaseSHA != "" && claimed.CurrentBaseSHA != claimed.BaseSHA) ||
			(liveBase != "" && claimed.BaseSHA != "" && liveBase != claimed.BaseSHA)
		if mainMoved {
			msg := fmt.Sprintf("主线分支 %s 在任务期间已前进（原基线 %s，最新 %s），请求必须明确传入已确认的最新 expectedBaseSha", claimed.BaseBranch, shortSHA(claimed.BaseSHA), shortSHA(liveBase))
			revertMerging(msg)
			return nil, errors.New(msg)
		}
		expectedBase = claimed.BaseSHA
	}

	mergedSHA, mergeErr := h.git.mergeIntegrationToBase(ctx, claimed.ProjectPath, claimed.BaseBranch, expectedBase, claimed.IntegrationBranch, claimed.IntegrationSHA)
	if mergeErr != nil {
		revertMerging(mergeErr.Error())
		return nil, mergeErr
	}

	// 2. 先原子持久化合入成功结果（校验仍持有 merging 认领），再执行可选清理
	updated, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if t.Status != wfTaskMerging {
			return fmt.Errorf("任务状态已变更 (%s)，拒绝写入主线合入完成状态", t.Status)
		}
		t.Status = wfTaskCompleted
		t.PausedFromStatus = ""
		t.PauseKind = ""
		t.ManualPaused = false
		t.ArchitectStep = wfArchDone
		t.IntegrationSHA = mergedSHA
		t.CurrentBaseSHA = mergedSHA
		t.WaitingReason = ""
		t.LastError = ""
		t.CleanupWarning = ""
		return nil
	})
	if err != nil {
		return nil, err
	}
	h.cancelGuardianForTask(taskID)
	h.broadcastTask(updated)
	h.notifyWorkflow(updated, "done", "", "编排任务已合入主线 · "+updated.Title, fmt.Sprintf("已成功合入 %s（%s）", updated.BaseBranch, shortSHA(mergedSHA)), "done:"+mergedSHA)

	// 3. 可选清理工作流命名空间：清理成功后清空已删除的 worktree 路径，清理失败则保留警告而不暴力删目录
	if req.Cleanup {
		h.closeSession(taskID, "architect")
		h.closeSession(taskID, "pm")
		cleanErr := h.git.cleanupTaskNamespace(ctx, h.s.cfg.Root, claimed.ProjectPath, claimed.Project, claimed.ShortID)
		if post, perr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if cleanErr != nil {
				t.CleanupWarning = "主线已成功合入，但部分临时 worktree/分支清理失败（已保留现场，可稍后手动清理）: " + cleanErr.Error()
			} else {
				t.IntegrationWorkDir = ""
				for _, u := range t.Units {
					u.WorktreePath = ""
				}
			}
			return nil
		}); perr == nil && post != nil {
			updated = post
			h.broadcastTask(post)
		}
	}
	return updated, nil
}

// ============================================================================
// 任务控制（暂停 / 恢复 / 取消）与单元人工干预（重试 / 接管 / 逃生舱转入终端）
// ============================================================================

func (h *workflowHub) controlTask(taskID, action string) (*WorkflowTask, error) {
	switch action {
	case "pause", "resume", "cancel":
	default:
		return nil, fmt.Errorf("未知控制动作: %s", action)
	}
	if err := h.beginTaskOp(taskID, action); err != nil {
		return nil, err
	}
	taskOpReleased := false
	releaseTaskOp := func() {
		if !taskOpReleased {
			taskOpReleased = true
			h.endTaskOp(taskID)
		}
	}
	defer func() {
		if !taskOpReleased {
			releaseTaskOp()
			// 若 resume 失败返回时任务已被并发唤醒进入 executing，补触发一次调度，防止持 taskOps 期间拦截前序 scheduleUnits 导致队列停滞
			if action == "resume" {
				h.scheduleUnits(taskID)
			}
		}
	}()

	switch action {
	case "pause":
		snap, ok := h.store.get(taskID)
		if !ok {
			return nil, os.ErrNotExist
		}
		if snap.ArchivedAt > 0 {
			return nil, errTaskArchived
		}
		if snap.Status == wfTaskCompleted || snap.Status == wfTaskCancelled || snap.Status == wfTaskFailed || snap.Status == wfTaskMerging {
			return nil, fmt.Errorf("当前任务状态 %s 无法暂停", snap.Status)
		}
		// 已处于终验/复审人工裁决门禁（wfPauseHold）时幂等返回，绝不覆写为 manual 导致裁决按钮消失
		if snap.Status == wfTaskPaused && snap.PauseKind == wfPauseHold {
			return snap, nil
		}
		// 进入暂停取消阶段，防止在途会话注册逃逸，再取消活跃执行器并落库 paused
		h.markTaskCancelling(taskID)
		h.cancelActiveForTask(taskID)
		t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if t.ArchivedAt > 0 {
				return errTaskArchived
			}
			if t.Status == wfTaskCompleted || t.Status == wfTaskCancelled || t.Status == wfTaskFailed || t.Status == wfTaskMerging {
				return fmt.Errorf("当前任务状态 %s 无法暂停", t.Status)
			}
			if t.Status == wfTaskPaused && t.PauseKind == wfPauseHold {
				return nil
			}
			pauseTaskStateLocked(t, "已由用户手动暂停", time.Now().UnixMilli())
			return nil
		})
		if err == nil && t != nil {
			h.broadcastTask(t)
		}
		return t, err

	case "resume":
		// 在 taskOps="resume" 独占保护下：先校验快照确处于暂停态，再排干旧验收/增量规划协程及全部未完成单元句柄，
		// 彻底消除「快照非暂停跳过等待 → 事务读到刚落盘的 paused → prepareAcceptancePipeline 撞旧句柄丢执行器」竞态。
		stoppedTerms := map[string]bool{}
		snap, ok := h.store.get(taskID)
		if !ok {
			return nil, os.ErrNotExist
		}
		if snap.ArchivedAt > 0 {
			return nil, errTaskArchived
		}
		if snap.Status != wfTaskPaused && snap.Status != wfTaskPausing {
			return nil, fmt.Errorf("当前任务状态 %s 不需要恢复", snap.Status)
		}
		if cerr := h.cancelAcceptancePipeline(taskID); cerr != nil {
			return nil, cerr
		}
		for _, u := range snap.Units {
			if u.TerminalChatID != "" {
				if serr := h.stopUnitTerminalChat(u.TerminalChatID); serr != nil {
					return nil, serr
				}
				stoppedTerms[u.TerminalChatID] = true
			}
			if u.Status != wfUnitDone && u.Status != wfUnitCancelled {
				if cerr := h.cancelUnit(taskID, u.ID); cerr != nil {
					return nil, cerr
				}
				h.closeSession(taskID, u.ID)
			}
		}
		var nextAction string
		var specForPlan string
		t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if t.ArchivedAt > 0 {
				return errTaskArchived
			}
			if t.Status != wfTaskPaused && t.Status != wfTaskPausing {
				return fmt.Errorf("当前任务状态 %s 不需要恢复", t.Status)
			}
			orig := t.PausedFromStatus
			t.PausedFromStatus = ""
			t.PauseKind = ""
			t.ManualPaused = false
			t.WaitingReason = ""
			t.LastError = ""

			switch orig {
			case wfTaskIntake, wfTaskAwaitingConfirm:
				if orig == wfTaskIntake && strings.TrimSpace(t.SpecSummary) == "" {
					t.Status = wfTaskIntake
					nextAction = "pm"
					return nil
				}
				t.Status = wfTaskAwaitingConfirm
				return nil
			case wfTaskAwaitingPlanApproval:
				t.Status = wfTaskAwaitingPlanApproval
				t.WaitingReason = planWaitingReason(t)
				return nil
			case wfTaskAwaitingMerge:
				t.Status = wfTaskAwaitingMerge
				return nil
			case wfTaskPlanning:
				t.Status = wfTaskPlanning
				nextAction = "plan"
				specForPlan = t.SpecSummary
				return nil
			case wfTaskIntegrating, wfTaskFinalReview:
				t.Status = wfTaskIntegrating
				t.FinalVerdict = ""
				t.FinalBlockers = nil
				t.HoldSource = ""
				nextAction = "integrate"
				return nil
			case wfTaskDeltaPlanning:
				t.Status = wfTaskDeltaPlanning
				t.FinalVerdict = ""
				t.HoldSource = ""
				t.ArchitectStep = wfArchDesign
				nextAction = "delta_plan"
				return nil
			}

			// 兼容无 PausedFromStatus 的旧持久化状态：严禁绕过确认/审批门禁
			if len(t.Units) == 0 {
				if t.SpecArtifactID == "" && t.PMStep != wfPMDone {
					t.Status = wfTaskAwaitingConfirm
					return nil
				}
				t.Status = wfTaskPlanning
				nextAction = "plan"
				specForPlan = t.SpecSummary
				return nil
			}
			if t.IntegrationBranch == "" {
				t.Status = wfTaskAwaitingPlanApproval
				t.WaitingReason = "该任务尚未审批建立集成分支，请先批准计划后再开始执行"
				return nil
			}

			for _, u := range t.Units {
				if u.TerminalChatID != "" && !stoppedTerms[u.TerminalChatID] {
					return fmt.Errorf("单元 %s 存在未停止的接管终端 %s，请重试恢复", u.ID, u.TerminalChatID)
				}
			}
			t.Status = wfTaskExecuting
			nextAction = "schedule"
			for _, u := range t.Units {
				switch u.Status {
				case wfUnitPaused, wfUnitWaitingHuman, wfUnitRunnerError, wfUnitEnvironmentBlocked, wfUnitMergeConflict:
					u.Generation++
					if u.HumanTakeover || u.TerminalChatID != "" {
						resetPhaseAfterTakeover(u)
					}
					u.Status = wfUnitQueued
					u.HumanTakeover = false
					u.TerminalChatID = ""
					u.WaitingReason = ""
					u.LastError = ""
				}
			}
			recomputeFeatureStatuses(t)
			return nil
		})
		if err != nil {
			return nil, err
		}
		// 先同步登记 plan turn（仍在 taskOps="resume" 内）再释放锁，消除 resume 后立即打断的竞态窗口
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
				resumeSteering = "上一轮架构设计因中断或超时暂停，请直接基于你刚才已经完成的仓库调研继续，不要从头重复扫描，尽快收束并按要求输出完整架构设计与 <wf-plan> 规划块。"
			}
			archTok := h.beginChannelActivity(taskID, "architect", "正在恢复架构师…")
			pGen := h.bumpPlanGen(taskID)
			restoreOnFail := len(t.Units) > 0 && strings.TrimSpace(t.PlanDigest) != "" && strings.TrimSpace(t.IntegrationBranch) == ""
			rootCtx := h.taskContext(taskID)
			archCtx, archTurn, finishArch := h.registerChannelTurn(taskID, "architect", wfTurnArchitectPlan, archTok, rootCtx)
			if latest, ok := h.store.get(taskID); ok {
				t = latest
			}
			releaseTaskOp()
			h.ensureWatchdog()
			h.broadcastTask(t)
			if !h.spawnTaskGoroutine(taskID, "", "resume-plan", func() {
				defer finishArch()
				defer h.clearChannelActivity(taskID, "architect", archTok)
				h.runArchitectPlanningRegistered(archCtx, archTurn, taskID, specForPlan, resumeSteering, pGen, restoreOnFail)
			}) {
				h.clearChannelActivity(taskID, "architect", archTok)
				finishArch()
			}
			return t, nil
		}
		// 同步登记验收/增量规划执行句柄（仍在 taskOps="resume" 独占保护内）再释放锁，彻底消除释放锁与启动协程之间的并发劫持窗口
		var launchAccept func(label string, fn func(ctx context.Context, gen uint64) bool) bool
		if nextAction == "integrate" || nextAction == "delta_plan" {
			launchAccept, _, _ = h.prepareAcceptancePipeline(taskID, true)
		}
		// 释放 taskOps="resume" 后再广播并调度后台执行器
		releaseTaskOp()
		h.ensureWatchdog()
		h.broadcastTask(t)
		switch nextAction {
		case "pm":
			h.continuePMIntake(taskID)
			if latest, ok := h.store.get(taskID); ok {
				t = latest
			}
		case "integrate":
			if launchAccept != nil {
				launchAccept("resume-integrate", func(ctx context.Context, gen uint64) bool {
					return h.runIntegrationAndAcceptance(ctx, taskID, gen)
				})
			}
		case "delta_plan":
			if launchAccept != nil {
				launchAccept("resume-delta-plan", func(ctx context.Context, gen uint64) bool {
					return h.runArchitectDeltaPlanning(ctx, taskID, gen)
				})
			}
		case "schedule":
			h.scheduleUnits(taskID)
		}
		return t, nil

	case "cancel":
		snap, ok := h.store.get(taskID)
		if !ok {
			return nil, os.ErrNotExist
		}
		if snap.ArchivedAt > 0 {
			return nil, errTaskArchived
		}
		if snap.Status == wfTaskCompleted {
			return nil, errors.New("任务已完成合入，无法取消")
		}
		if snap.Status == wfTaskMerging {
			return nil, errors.New("主线合入正在进行中，无法取消任务")
		}
		// 先在 taskOps="cancel" 独占保护下停止所有已绑定终端；任一停止失败立即中止，不杀掉其他正在编码的单元执行器
		stoppedTerms := map[string]bool{}
		for _, u := range snap.Units {
			if u.TerminalChatID != "" {
				if serr := h.stopUnitTerminalChat(u.TerminalChatID); serr != nil {
					return nil, fmt.Errorf("停止单元 %s 的接管终端失败，已保留终端引用未取消任务: %w", u.ID, serr)
				}
				stoppedTerms[u.TerminalChatID] = true
			}
		}
		// 所有终端停止成功后，正式进入 cancelling 阶段，再取消后台执行器并落库 cancelled
		h.markTaskCancelling(taskID)
		h.cancelActiveForTask(taskID)
		t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if t.Status == wfTaskCompleted {
				return errors.New("任务已完成合入，无法取消")
			}
			if t.Status == wfTaskMerging {
				return errors.New("主线合入正在进行中，无法取消任务")
			}
			for _, u := range t.Units {
				if u.TerminalChatID != "" && !stoppedTerms[u.TerminalChatID] {
					return fmt.Errorf("单元 %s 存在未停止的接管终端 %s，请重试取消", u.ID, u.TerminalChatID)
				}
			}
			t.Status = wfTaskCancelled
			t.PausedFromStatus = ""
			t.PauseKind = ""
			t.ManualPaused = false
			if t.PMStep == wfPMReview {
				t.PMStep = wfPMDone
			}
			t.WaitingReason = ""
			t.ChannelActivity = nil
			t.ChannelStartedAt = nil
			t.PMRunID = ""
			t.ArchitectRunID = ""
			now := time.Now().UnixMilli()
			for ch, subs := range t.ChannelSubagents {
				if quiesceSubagentList(subs, now) {
					t.ChannelSubagents[ch] = subs
				}
			}
			for _, r := range t.Runs {
				if r.State == wfRunLaunching || r.State == wfRunRunning {
					r.State = wfRunCancelled
					r.FinishedAt = now
				}
			}
			for _, u := range t.Units {
				if u.Status != wfUnitDone {
					u.Generation++
					u.Status = wfUnitCancelled
					u.ActiveActor = "none"
					u.ActiveRunID = ""
					u.HumanTakeover = false
					u.TerminalChatID = ""
				}
			}
			recomputeFeatureStatuses(t)
			return nil
		})
		if err == nil && t != nil {
			h.broadcastTask(t)
		}
		return t, err

	default:
		return nil, fmt.Errorf("未知控制动作: %s", action)
	}
}

func (h *workflowHub) cancelActiveForTask(taskID string) {
	h.cancelGuardianForTask(taskID)
	h.mu.Lock()
	h.clearAllChannelActivityLocked(taskID)
	h.planGen[taskID]++
	h.acceptGen[taskID]++
	var cancels []context.CancelFunc
	if root, ok := h.taskRoots[taskID]; ok {
		cancels = append(cancels, root.cancel)
		delete(h.taskRoots, taskID)
	}
	if ah := h.acceptActive[taskID]; ah != nil {
		cancels = append(cancels, ah.cancel)
	}
	prefix := taskID + ":"
	// 仅触发取消而不提前删除 unitActive 句柄：保留占位直至旧执行器真正退出（defer 删除或 cancelUnit 等待 done 后清理），
	// 确保 pause 后紧跟 resume/retry/resume_terminal 仍能可靠等待旧执行器退出
	for k, uh := range h.unitActive {
		if strings.HasPrefix(k, prefix) {
			cancels = append(cancels, uh.cancel)
		}
	}
	for k, set := range h.channelTurns {
		if strings.HasPrefix(k, prefix) {
			for ct := range set {
				ct.interrupted.Store(true)
				cancels = append(cancels, ct.cancel)
			}
			delete(h.channelTurns, k)
		}
	}
	var toClose []StreamSession
	for k, sess := range h.sessions {
		if strings.HasPrefix(k, prefix) {
			toClose = append(toClose, sess)
			delete(h.sessions, k)
			delete(h.sessionMeta, k)
		}
	}
	resolvers, removedIDs := h.clearPermsLocked(func(pe wfPermEntry) bool {
		return pe.taskID == taskID
	}, "task cancelled")
	h.mu.Unlock()

	for _, fn := range resolvers {
		fn(false, false, "task cancelled")
	}
	for _, fn := range cancels {
		fn()
	}
	for _, sess := range toClose {
		_ = sess.Close()
	}
	h.pruneTaskPerms(taskID, removedIDs)
}

func (h *workflowHub) cancelAndWaitTask(taskID string, timeout time.Duration) bool {
	h.cancelActiveForTask(taskID)
	h.mu.Lock()
	wg := h.taskWgs[taskID]
	h.mu.Unlock()
	if wg == nil {
		return true
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

type UnitActionReq struct {
	Action               string `json:"action"` // retry | takeover | release_takeover | submit_review | redesign | force_approve | resume_terminal
	RedesignPlan         string `json:"redesignPlan,omitempty"`
	ExpectedCandidateSHA string `json:"expectedCandidateSha,omitempty"`
	ExpectedGeneration   int    `json:"expectedGeneration,omitempty"`
}

const (
	// wfPhaseSubmitReview 接管后「交回复查」：下次调度跳过编码，直接提交 → 测试 → 多方审查
	wfPhaseSubmitReview    = "submit_review"
	wfTakeoverIdleActivity = "人工接管中 · 等待指令"
)

// unitReviewUnfinished 当前候选已锁定并进入过审查，但审查没有给出结论（审查员异常，或被重启 / 接管打断）
func unitReviewUnfinished(u *WorkflowUnit) bool {
	rd := currentRoundPtr(u)
	return rd != nil && u.CandidateSHA != "" && rd.Attempt == u.Attempt &&
		rd.CandidateSHA == u.CandidateSHA && rd.Verdict == "" && len(rd.Reviews) > 0
}

// resetPhaseAfterTakeover 退出接管时重定续跑阶段：接管前停在没结论的审查上就回到审查
// （生命周期会再核对候选没变，变了才重新编码），其余情况照旧从编码开始。
func resetPhaseAfterTakeover(u *WorkflowUnit) {
	u.FailedPhase = ""
	if unitReviewUnfinished(u) {
		u.FailedPhase = "reviewing"
	}
}

// checkSubmitReview 交回复查前的检查：必须在接管中、程序员没有在干活（否则会把改到一半的代码送审）、且确实有东西可审。
func (h *workflowHub) checkSubmitReview(ctx context.Context, taskID string, u *WorkflowUnit) error {
	if !u.HumanTakeover {
		return errors.New("只有人工接管中的单元才能交回复查，请先点「人工接管」")
	}
	h.mu.Lock()
	busy := h.unitActive[taskID+":"+u.ID] != nil
	h.mu.Unlock()
	if !busy && u.TerminalChatID != "" && h.s != nil && h.s.status != nil {
		if a, ok := h.s.status.chat(u.TerminalChatID); ok && (a.Status == "running" || a.Status == "waiting") {
			busy = true
		}
	}
	if busy {
		return errors.New("程序员还在处理你上一条指令，请等这一轮结束再交回复查，避免把改到一半的代码送审")
	}
	if u.WorktreePath == "" || !isDir(u.WorktreePath) {
		return errors.New("该单元尚未创建独立 worktree，没有可复查的改动")
	}
	if u.CandidateSHA == "" {
		dirty, err := h.git.worktreeDirtyLines(ctx, u.WorktreePath)
		if err != nil {
			return fmt.Errorf("检查 worktree 改动失败: %w", err)
		}
		head, err := h.git.headSHA(ctx, u.WorktreePath)
		if err != nil {
			return fmt.Errorf("检查 worktree 提交失败: %w", err)
		}
		if len(dirty) == 0 && head == u.BaseSHA {
			return errors.New("该单元还没有任何改动可复查，请先让程序员完成实现，或点「退出接管」交回自动编排")
		}
	}
	return nil
}

func canMutateUnitInTaskStatus(status string) bool {
	return status == wfTaskExecuting || status == wfTaskPaused
}

func isUnitForceApprovableStatus(status string) bool {
	switch status {
	case wfUnitWaitingHuman, wfUnitRunnerError, wfUnitEnvironmentBlocked, wfUnitPaused:
		return true
	}
	return false
}

func unpauseSiblingUnits(t *WorkflowTask, skipUnitID string) {
	for _, ou := range t.Units {
		if ou.ID == skipUnitID {
			continue
		}
		if ou.Status == wfUnitPaused {
			ou.Generation++
			ou.Status = wfUnitQueued
			ou.WaitingReason = ""
			ou.LastError = ""
		}
	}
}

// drainSchedulableSiblingsForWake 在单单元操作唤醒 paused 任务前，先等待所有即将被 scheduleUnits 调度的兄弟单元旧句柄退出，防止残留 unitActive 导致永久漏调度。
func (h *workflowHub) drainSchedulableSiblingsForWake(taskID string, units []*WorkflowUnit, skipUnitID string) error {
	for _, ou := range units {
		if ou.ID == skipUnitID {
			continue
		}
		switch ou.Status {
		case wfUnitPaused, wfUnitQueued, wfUnitWaitingDeps:
			if cerr := h.cancelUnit(taskID, ou.ID); cerr != nil {
				return cerr
			}
			h.closeSession(taskID, ou.ID)
		}
	}
	return nil
}

func (h *workflowHub) unitAction(ctx context.Context, taskID, unitID string, req UnitActionReq) (*WorkflowTask, *ChatInfo, error) {
	switch req.Action {
	case "takeover", "release_takeover", "submit_review", "retry", "redesign", "force_approve", "resume_terminal":
	default:
		return nil, nil, fmt.Errorf("不支持的单元操作: %s", req.Action)
	}
	if req.Action == "force_approve" {
		if strings.TrimSpace(req.ExpectedCandidateSHA) == "" || req.ExpectedGeneration <= 0 {
			return nil, nil, errors.New("强制放行必须提供已确认的 expectedCandidateSha 与 expectedGeneration")
		}
	}
	// 若 release_takeover / submit_review / retry / redesign 需唤醒 paused 任务（涉及跨单元排干与兄弟单元恢复），
	// 直接复用任务级独占锁 beginTaskOp 与所有其他单元动作及任务控制严格串行；其余单单元操作沿用 beginUnitOp。
	heldTaskOp := false
	if req.Action == "release_takeover" || req.Action == "submit_review" || req.Action == "retry" || req.Action == "redesign" {
		if preSnap, ok := h.store.get(taskID); ok && preSnap.Status == wfTaskPaused {
			if err := h.beginTaskOp(taskID, "wake_"+req.Action); err != nil {
				return nil, nil, err
			}
			heldTaskOp = true
		}
	}
	if !heldTaskOp {
		if err := h.beginUnitOp(taskID, unitID, req.Action); err != nil {
			return nil, nil, err
		}
	}
	unitOpReleased := false
	releaseUnitOp := func() {
		if !unitOpReleased {
			unitOpReleased = true
			if heldTaskOp {
				h.endTaskOp(taskID)
			} else {
				h.endUnitOp(taskID, unitID)
			}
		}
	}
	defer func() {
		if !unitOpReleased {
			releaseUnitOp()
			// 若持有任务级唤醒锁的操作中途失败返回且任务已进入 executing，释放 taskOps 后补触发一次调度，防止前序 scheduleUnits 被拦截后漏调度
			if heldTaskOp {
				h.scheduleUnits(taskID)
			}
		}
	}()

	if snap, ok := h.store.get(taskID); !ok {
		return nil, nil, os.ErrNotExist
	} else if snap.ArchivedAt > 0 {
		return nil, nil, errTaskArchived
	}

	switch req.Action {
	case "takeover":
		snap, ok := h.store.get(taskID)
		if !ok {
			return nil, nil, os.ErrNotExist
		}
		if !canMutateUnitInTaskStatus(snap.Status) {
			return nil, nil, fmt.Errorf("当前任务处于 %s 阶段，无法人工接管单元", snap.Status)
		}
		su := snap.findUnit(unitID)
		if su == nil {
			return nil, nil, os.ErrNotExist
		}
		if su.Status == wfUnitDone {
			return nil, nil, errors.New("该单元已合入集成分支，无需人工接管")
		}
		if su.WorktreePath == "" || !isDir(su.WorktreePath) {
			return nil, nil, errors.New("该单元尚未创建独立 worktree，请等待进入执行阶段后再人工接管（禁止在主工作区写代码）")
		}
		snapGen := su.Generation
		if su.TerminalChatID != "" {
			if serr := h.stopUnitTerminalChat(su.TerminalChatID); serr != nil {
				return nil, nil, serr
			}
		}
		if cerr := h.cancelUnit(taskID, unitID); cerr != nil {
			return nil, nil, cerr
		}
		h.closeSession(taskID, unitID)
		t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if !canMutateUnitInTaskStatus(t.Status) {
				return fmt.Errorf("当前任务处于 %s 阶段，无法人工接管单元", t.Status)
			}
			u := t.findUnit(unitID)
			if u == nil {
				return os.ErrNotExist
			}
			if u.Status == wfUnitDone {
				return errors.New("该单元已合入集成分支，无需人工接管")
			}
			if u.Generation != snapGen {
				return errors.New("该单元状态已变更，请刷新后重试")
			}
			u.Generation++
			u.HumanTakeover = true
			u.NeedsHumanDecision = true
			u.TerminalChatID = ""
			u.FailedPhase = ""
			u.Status = wfUnitWaitingHuman
			u.ActiveActor = "human"
			u.Activity = wfTakeoverIdleActivity
			u.WaitingReason = "已进入人工接管模式，可直接向该程序员发送指令；处理完点「交回复查」，跳过编码直接测试并审查"
			recomputeFeatureStatuses(t)
			return nil
		})
		if err == nil && t != nil {
			h.broadcastTask(t)
		}
		return t, nil, err

	case "release_takeover", "submit_review", "retry":
		snap, ok := h.store.get(taskID)
		if !ok {
			return nil, nil, os.ErrNotExist
		}
		if !canMutateUnitInTaskStatus(snap.Status) {
			return nil, nil, fmt.Errorf("当前任务处于 %s 阶段，无法重试或交还单元", snap.Status)
		}
		if snap.Status == wfTaskPaused && !heldTaskOp {
			return nil, nil, errors.New("任务刚刚进入暂停状态，请重试操作")
		}
		su := snap.findUnit(unitID)
		if su == nil {
			return nil, nil, os.ErrNotExist
		}
		if su.Status == wfUnitDone {
			return nil, nil, errors.New("该单元已完成合入")
		}
		if snap.IntegrationBranch == "" {
			return nil, nil, errors.New("任务尚未审批建立集成分支，请先批准计划")
		}
		if req.Action == "submit_review" {
			if err := h.checkSubmitReview(ctx, taskID, su); err != nil {
				return nil, nil, err
			}
		}
		snapGen := su.Generation
		// 交还编排引擎前先停止原 tmux 接管终端，杜绝双执行器并发修改同一 worktree/会话
		if su.TerminalChatID != "" {
			if err := h.stopUnitTerminalChat(su.TerminalChatID); err != nil {
				return nil, nil, err
			}
		}
		if cerr := h.cancelUnit(taskID, unitID); cerr != nil {
			return nil, nil, cerr
		}
		h.closeSession(taskID, unitID)
		if snap.Status == wfTaskPaused {
			if cerr := h.drainSchedulableSiblingsForWake(taskID, snap.Units, unitID); cerr != nil {
				return nil, nil, cerr
			}
		}
		t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if !canMutateUnitInTaskStatus(t.Status) {
				return fmt.Errorf("当前任务处于 %s 阶段，无法重试或交还单元", t.Status)
			}
			u := t.findUnit(unitID)
			if u == nil {
				return os.ErrNotExist
			}
			if u.Status == wfUnitDone {
				return errors.New("该单元已完成合入")
			}
			if u.Generation != snapGen {
				return errors.New("该单元状态已变更，请刷新后重试")
			}
			if t.IntegrationBranch == "" {
				return errors.New("任务尚未审批建立集成分支，请先批准计划")
			}
			u.Generation++
			if u.HumanTakeover || u.TerminalChatID != "" || req.Action == "release_takeover" {
				resetPhaseAfterTakeover(u)
			}
			if req.Action == "submit_review" {
				u.FailedPhase = wfPhaseSubmitReview
			}
			u.HumanTakeover = false
			u.NeedsHumanDecision = false
			u.TerminalChatID = ""
			if req.Action == "retry" || req.Action == "submit_review" {
				// 人工重试（或接管修完后交回复查）因达到最大轮次或测试失败阻断的单元时，授予额外修复轮次预算避免立刻再次卡死
				if u.Status == wfUnitWaitingHuman && (u.FailedPhase == "testing" || u.FailedPhase == "review_changes" || u.FixCount > 0) {
					u.ExtraFixBudget++
					u.FixCount = 0
				}
			}
			u.Status = wfUnitQueued
			u.WaitingReason = ""
			u.LastError = ""
			if t.Status == wfTaskPaused {
				if !heldTaskOp {
					return errors.New("任务刚刚进入暂停状态，请重试操作")
				}
				t.Status = wfTaskExecuting
				t.PausedFromStatus = ""
				t.PauseKind = ""
				t.ManualPaused = false
				// 唤醒暂停任务时同步恢复所有其他 paused 单元，防止同批单元永久滞留 paused
				unpauseSiblingUnits(t, unitID)
			}
			recomputeFeatureStatuses(t)
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		releaseUnitOp()
		h.broadcastTask(t)
		h.scheduleUnits(taskID)
		return t, nil, nil

	case "redesign":
		snap, ok := h.store.get(taskID)
		if !ok {
			return nil, nil, os.ErrNotExist
		}
		if !canMutateUnitInTaskStatus(snap.Status) {
			return nil, nil, fmt.Errorf("当前任务处于 %s 阶段，无法重设单元", snap.Status)
		}
		if snap.Status == wfTaskPaused && !heldTaskOp {
			return nil, nil, errors.New("任务刚刚进入暂停状态，请重试操作")
		}
		su := snap.findUnit(unitID)
		if su == nil {
			return nil, nil, os.ErrNotExist
		}
		if su.Status == wfUnitDone {
			return nil, nil, errors.New("该单元已完成合入，无法重设")
		}
		if snap.IntegrationBranch == "" {
			return nil, nil, errors.New("任务尚未审批建立集成分支，请先批准计划")
		}
		snapGen := su.Generation
		if su.TerminalChatID != "" {
			if err := h.stopUnitTerminalChat(su.TerminalChatID); err != nil {
				return nil, nil, err
			}
		}
		if cerr := h.cancelUnit(taskID, unitID); cerr != nil {
			return nil, nil, cerr
		}
		h.closeSession(taskID, unitID)
		if snap.Status == wfTaskPaused {
			if cerr := h.drainSchedulableSiblingsForWake(taskID, snap.Units, unitID); cerr != nil {
				return nil, nil, cerr
			}
		}
		plan := strings.TrimSpace(req.RedesignPlan)
		if plan == "" {
			plan = "用户手动触发从基线重新设计并实现本单元。"
		}
		if err := h.supersedeAndCreateNextAttempt(ctx, taskID, unitID, snapGen, plan); err != nil {
			return nil, nil, err
		}
		t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			u := t.findUnit(unitID)
			if u == nil {
				return os.ErrNotExist
			}
			if u.Status == wfUnitDone {
				return errors.New("该单元已完成合入，无法重设")
			}
			u.Status = wfUnitQueued
			u.HumanTakeover = false
			u.NeedsHumanDecision = false
			u.TerminalChatID = ""
			u.FailedPhase = ""
			u.WaitingReason = ""
			u.LastError = ""
			if t.Status == wfTaskPaused && t.IntegrationBranch != "" {
				if !heldTaskOp {
					return errors.New("任务刚刚进入暂停状态，请重试操作")
				}
				t.Status = wfTaskExecuting
				t.PausedFromStatus = ""
				t.PauseKind = ""
				t.ManualPaused = false
				unpauseSiblingUnits(t, unitID)
			}
			recomputeFeatureStatuses(t)
			return nil
		})
		if err == nil && t != nil {
			releaseUnitOp()
			h.broadcastTask(t)
			h.scheduleUnits(taskID)
		}
		return t, nil, err

	case "force_approve":
		expectedCand := strings.TrimSpace(req.ExpectedCandidateSHA)

		// 在单一事务内原子校验候选提交、代际与阻断状态，再认领 merging
		var claimedGen int
		var lockedCandSHA, wtDir, branchName, intBranch, projectPath, origStatus, origReason, termChatID string
		claimed, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if !canMutateUnitInTaskStatus(t.Status) {
				return fmt.Errorf("当前任务处于 %s 阶段，无法强制放行单元", t.Status)
			}
			u := t.findUnit(unitID)
			if u == nil {
				return os.ErrNotExist
			}
			if u.Status == wfUnitDone {
				return errors.New("该单元已完成合入")
			}
			if u.Status == wfUnitMergeConflict {
				return errors.New("该单元存在未解决的合并冲突，禁止强制放行，请先解决冲突并提交")
			}
			if !isUnitForceApprovableStatus(u.Status) {
				return fmt.Errorf("仅已暂停或人工阻塞的单元允许强制放行（当前状态: %s）", u.Status)
			}
			if u.CandidateSHA == "" {
				return errors.New("该单元尚未产生已锁定的候选提交，无法强制放行")
			}
			if u.WorktreePath == "" || !isDir(u.WorktreePath) || t.IntegrationBranch == "" {
				return errors.New("单元 worktree 或集成分支不存在，无法合入")
			}
			if expectedCand != u.CandidateSHA {
				return fmt.Errorf("候选提交已变更为 %s（你确认的是 %s），请刷新核对后再决定是否强制放行", shortSHA(u.CandidateSHA), shortSHA(expectedCand))
			}
			if req.ExpectedGeneration != u.Generation {
				return errors.New("该单元状态已更新，请刷新核对后再决定是否强制放行")
			}
			origStatus = u.Status
			origReason = u.WaitingReason
			lockedCandSHA = u.CandidateSHA
			wtDir = u.WorktreePath
			branchName = u.BranchName
			intBranch = t.IntegrationBranch
			projectPath = t.ProjectPath
			termChatID = u.TerminalChatID

			u.Generation++
			claimedGen = u.Generation
			u.Status = wfUnitMerging
			u.ActiveActor = "system"
			u.Activity = "人工强制放行合入集成分支"
			recomputeFeatureStatuses(t)
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		h.broadcastTask(claimed)

		termStopped := false
		revertClaim := func(newStatus, failedPhase, reason string, conflictFiles []string, pendingFeedback string) {
			if reverted, rerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
				cu := t.findUnit(unitID)
				if cu == nil || cu.Generation != claimedGen {
					return nil
				}
				cu.Status = newStatus
				cu.ActiveActor = "human"
				cu.FailedPhase = failedPhase
				cu.WaitingReason = reason
				cu.LastError = reason
				if termStopped {
					cu.TerminalChatID = ""
				}
				if len(conflictFiles) > 0 {
					cu.ConflictFiles = conflictFiles
				}
				if pendingFeedback != "" {
					cu.PendingFeedback = pendingFeedback
				}
				recomputeFeatureStatuses(t)
				return nil
			}); rerr == nil && reverted != nil {
				h.broadcastTask(reverted)
			}
		}

		if termChatID != "" {
			if serr := h.stopUnitTerminalChat(termChatID); serr != nil {
				revertClaim(origStatus, "", serr.Error(), nil, "")
				return nil, nil, serr
			}
			termStopped = true
		}
		if cerr := h.cancelUnit(taskID, unitID); cerr != nil {
			revertClaim(origStatus, "", cerr.Error(), nil, "")
			return nil, nil, cerr
		}
		h.closeSession(taskID, unitID)
		if branchName != "" {
			if verr := h.git.verifyWorktreeBranch(ctx, projectPath, wtDir, branchName); verr != nil {
				revertClaim(wfUnitEnvironmentBlocked, "setup", verr.Error(), nil, "")
				return nil, nil, verr
			}
		}

		newSHA, conflicts, mergeErr := h.git.reverseMergeAndAdvance(ctx, projectPath, wtDir, intBranch, lockedCandSHA, unitID)
		if len(conflicts) > 0 {
			cu := claimed.findUnit(unitID)
			fb := buildConflictPrompt(cu, intBranch, conflicts, randHexStr(8))
			reason := fmt.Sprintf("强制放行反向合并出现冲突，点击「重试」让程序员解决冲突: %s", strings.Join(conflicts, ", "))
			revertClaim(wfUnitMergeConflict, "merging", reason, conflicts, fb)
			return nil, nil, errors.New(reason)
		}
		if mergeErr != nil {
			fallbackReason := origReason
			if mergeErr.Error() != "" {
				fallbackReason = mergeErr.Error()
			}
			revertClaim(origStatus, "", fallbackReason, nil, "")
			return nil, nil, mergeErr
		}

		t, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			cu := t.findUnit(unitID)
			if cu == nil {
				return os.ErrNotExist
			}
			if cu.Generation != claimedGen || cu.Status != wfUnitMerging {
				return errors.New("强制放行认领已失效，拒绝写入完成状态")
			}
			t.IntegrationSHA = newSHA
			cu.Generation++
			cu.Status = wfUnitDone
			cu.ActiveActor = "none"
			cu.HumanTakeover = false
			cu.TerminalChatID = ""
			cu.ConflictFiles = nil
			cu.PendingFeedback = ""
			cu.FailedPhase = ""
			cu.WaitingReason = ""
			cu.LastError = ""
			cu.FinishedAt = time.Now().UnixMilli()
			recomputeFeatureStatuses(t)
			return nil
		})
		if err == nil && t != nil {
			releaseUnitOp()
			h.broadcastTask(t)
			h.scheduleUnits(taskID)
		}
		return t, nil, err

	case "resume_terminal":
		// 逃生舱：在 beginUnitOp 保护下先停旧终端/取消在途网页消息与流式管道再启 tmux；部分失败保活 ID，认领失效立即补偿回收！
		var claimedGen int
		var devEP RoleEndpoint
		var devSessionID, wtDir, project, prevTermChatID string
		claimed, err := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			if !canMutateUnitInTaskStatus(t.Status) {
				return fmt.Errorf("当前任务处于 %s 阶段，无法转入终端接管（仅执行或暂停阶段可用）", t.Status)
			}
			u := t.findUnit(unitID)
			if u == nil {
				return os.ErrNotExist
			}
			if u.Status == wfUnitDone || u.Status == wfUnitCancelled {
				return fmt.Errorf("该单元当前状态为 %s，无法转入终端接管", u.Status)
			}
			if u.WorktreePath == "" || !isDir(u.WorktreePath) {
				return errors.New("该单元尚未准备独立 worktree，无法转入终端接管")
			}
			devEP = t.RoleConfig.Developer
			if u.DevOverride != nil {
				devEP = *u.DevOverride
			}
			devSessionID = u.DevSessionID
			wtDir = u.WorktreePath
			project = t.Project
			prevTermChatID = u.TerminalChatID

			u.Generation++
			claimedGen = u.Generation
			u.HumanTakeover = true
			u.FailedPhase = ""
			u.Status = wfUnitWaitingHuman
			u.ActiveActor = "human"
			u.WaitingReason = "正在打开 tmux 终端接管..."
			recomputeFeatureStatuses(t)
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		h.broadcastTask(claimed)

		// 若该单元原本已绑定旧 tmux 会话，先停止旧会话再创建新会话，避免覆盖孤立旧进程
		if prevTermChatID != "" {
			if serr := h.stopUnitTerminalChat(prevTermChatID); serr != nil {
				if ft, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
					if cu := t.findUnit(unitID); cu != nil && cu.Generation == claimedGen {
						cu.LastError = serr.Error()
						cu.WaitingReason = serr.Error()
					}
					return nil
				}); uerr == nil && ft != nil {
					h.broadcastTask(ft)
				}
				return nil, nil, serr
			}
			_, _ = h.store.update(taskID, 0, func(t *WorkflowTask) error {
				if cu := t.findUnit(unitID); cu != nil && cu.Generation == claimedGen {
					cu.TerminalChatID = ""
				}
				return nil
			})
		}

		if cerr := h.cancelUnit(taskID, unitID); cerr != nil {
			if ft, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
				if cu := t.findUnit(unitID); cu != nil && cu.Generation == claimedGen {
					cu.LastError = cerr.Error()
					cu.WaitingReason = cerr.Error()
				}
				return nil
			}); uerr == nil && ft != nil {
				h.broadcastTask(ft)
			}
			return nil, nil, cerr
		}
		h.closeSession(taskID, unitID)

		normMode, merr := normalizeWorkflowPermissionMode(normAgent(devEP.Agent), devEP.PermissionMode, false)
		if merr != nil {
			normMode = defaultMode(normAgent(devEP.Agent))
		}
		ci, startErr := h.startUnitTerminalChat(ChatStart{
			Agent:          normAgent(devEP.Agent),
			Project:        project,
			SessionID:      devSessionID,
			PermissionMode: normMode,
			Model:          devEP.Model,
			Effort:         devEP.Effort,
			workDir:        wtDir,
		})
		if startErr != nil {
			// startChat 若在等待就绪超时/切 effort 失败前已创建活体 tmux 会话（ci.ID != ""），必须持久化 TerminalChatID 以确保后续重试/删除能先停该终端
			createdID := strings.TrimSpace(ci.ID)
			liveCreated := createdID != "" && h.hasLiveTerminalChat(createdID)
			failedTask, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
				cu := t.findUnit(unitID)
				if cu == nil || cu.Generation != claimedGen {
					return errors.New("stale terminal claim")
				}
				cu.Status = wfUnitWaitingHuman
				cu.HumanTakeover = true
				cu.ActiveActor = "human"
				cu.LastError = "转入 tmux 终端失败: " + startErr.Error()
				if liveCreated {
					cu.TerminalChatID = createdID
					cu.WaitingReason = fmt.Sprintf("终端 %s 已创建但尚未就绪（%s），可点「打开终端」查看，或点「重试」先停止该终端后恢复自动执行", createdID, startErr.Error())
				} else {
					cu.TerminalChatID = ""
					cu.WaitingReason = cu.LastError + "（可直接点击「重试」恢复自动执行）"
				}
				recomputeFeatureStatuses(t)
				return nil
			})
			if uerr != nil {
				if liveCreated {
					_ = h.stopUnitTerminalChat(createdID)
				}
			} else if failedTask != nil {
				h.broadcastTask(failedTask)
			}
			return nil, nil, startErr
		}
		if h.isDeleting(taskID) {
			_ = h.stopUnitTerminalChat(ci.ID)
			return nil, nil, errors.New("任务正在删除中，已回收刚启动的终端会话")
		}
		t, uerr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
			cu := t.findUnit(unitID)
			if cu == nil {
				return os.ErrNotExist
			}
			if cu.Generation != claimedGen {
				return errors.New("单元状态在打开终端期间已变更")
			}
			cu.HumanTakeover = true
			cu.TerminalChatID = ci.ID
			cu.Status = wfUnitWaitingHuman
			cu.ActiveActor = "human"
			cu.LastError = ""
			cu.WaitingReason = "已转入 tmux 终端接管（" + ci.ID + "），完成后点击「重试」交还编排引擎"
			recomputeFeatureStatuses(t)
			return nil
		})
		if uerr != nil {
			// 绑定失败（代际失效或任务已删除）：立即补偿停止刚创建的活体 tmux 会话，绝不泄漏孤儿进程
			_ = h.stopUnitTerminalChat(ci.ID)
			return nil, nil, uerr
		}
		if t != nil {
			h.broadcastTask(t)
		}
		return t, &ci, nil

	default:
		return nil, nil, fmt.Errorf("不支持的单元操作: %s", req.Action)
	}
}

// cancelUnit 取消单元当前活跃执行器并等待退出；若在超时时间内仍未退出则保留 unitActive 占位并返回错误，禁止盲目移交所有权。
func (h *workflowHub) cancelUnit(taskID, unitID string) error {
	key := taskID + ":" + unitID
	h.mu.Lock()
	uh := h.unitActive[key]
	resolvers, removedIDs := h.clearPermsLocked(func(pe wfPermEntry) bool {
		return pe.taskID == taskID && pe.unitID == unitID
	}, "unit cancelled")
	h.mu.Unlock()

	for _, fn := range resolvers {
		fn(false, false, "unit cancelled")
	}
	h.pruneTaskPerms(taskID, removedIDs)

	if uh == nil {
		return nil
	}
	uh.cancel()
	waitDur := h.cancelUnitTimeout
	if waitDur <= 0 {
		waitDur = 5 * time.Second
	}
	select {
	case <-uh.done:
		h.mu.Lock()
		if h.unitActive[key] == uh {
			delete(h.unitActive, key)
		}
		h.mu.Unlock()
		return nil
	case <-time.After(waitDur):
		return fmt.Errorf("等待单元 %s 旧执行器退出超时，暂拒绝交接执行权，请稍后重试", unitID)
	}
}

func sameReviewerSlots(a, b []ReviewerSlot) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// syncActiveWorkflowPresets 将刚保存的工作流角色与审查员配置同步到对应作用域下全部进行中（未归档且非终态）的编排任务：
//   - 更新 Reviewers、Architect/PM/Developer、Guardian 与并发/收敛参数；
//   - 若 PM/Architect/Developer 切换了底层 CLI，则清理旧会话 ID 并关闭空闲旧会话，避免跨 CLI 复用会话失败；
//   - 若启用的审查员发生变化且任务正在执行中，将因审查器异常卡在 runner_error/reviewing 的单元自动重新入队复审。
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
		var (
			closePM   bool
			closeArch bool
			requeue   bool
		)
		updated, err := h.store.update(snap.ID, 0, func(t *WorkflowTask) error {
			if t.ArchivedAt > 0 || isTerminalWorkflowStatus(t.Status) {
				return errors.New("skip terminal or archived")
			}
			nextCfg := cfg.clone()
			prevEnabled := t.RoleConfig.enabledReviewers()
			nextEnabled := nextCfg.enabledReviewers()
			revsChanged := !sameReviewerSlots(prevEnabled, nextEnabled)

			if normAgent(t.RoleConfig.PM.Agent) != normAgent(nextCfg.PM.Agent) {
				t.PMSessionID = ""
				closePM = true
			}
			t.RoleConfig.PM = nextCfg.PM

			if normAgent(t.RoleConfig.Architect.Agent) != normAgent(nextCfg.Architect.Agent) {
				t.ArchitectSessionID = ""
				closeArch = true
			}
			t.RoleConfig.Architect = nextCfg.Architect

			if normAgent(t.RoleConfig.Developer.Agent) != normAgent(nextCfg.Developer.Agent) {
				for _, u := range t.Units {
					switch u.Status {
					case wfUnitWaitingDeps, wfUnitQueued, wfUnitWaitingHuman, wfUnitRunnerError, wfUnitEnvironmentBlocked, wfUnitPaused:
						u.DevSessionID = ""
					}
				}
			}
			t.RoleConfig.Developer = nextCfg.Developer

			t.RoleConfig.Reviewers = nextCfg.Reviewers
			t.RoleConfig.Guardian = nextCfg.Guardian
			t.RoleConfig.MaxConcurrentAgents = nextCfg.MaxConcurrentAgents
			t.RoleConfig.MaxFixRounds = nextCfg.MaxFixRounds
			t.RoleConfig.MaxRollbacks = nextCfg.MaxRollbacks
			t.RoleConfig.MaxArchInterventions = nextCfg.MaxArchInterventions
			t.RoleConfig.MaxPMReviewRounds = nextCfg.MaxPMReviewRounds

			if revsChanged && t.Status == wfTaskExecuting {
				for _, u := range t.Units {
					if u.Status == wfUnitRunnerError && u.FailedPhase == "reviewing" && !u.HumanTakeover && u.TerminalChatID == "" {
						u.Generation++
						u.Status = wfUnitQueued
						u.WaitingReason = ""
						u.LastError = ""
						u.ActiveActor = "reviewer"
						u.Activity = "审查员配置已更新，重新排队审查"
						requeue = true
					}
				}
				if requeue {
					recomputeFeatureStatuses(t)
				}
			}
			return nil
		})
		if err != nil || updated == nil {
			continue
		}
		synced++
		if closePM && h.currentChannelToken(updated.ID, wfRolePM) == 0 {
			h.closeSession(updated.ID, wfRolePM)
		}
		if closeArch && h.currentChannelToken(updated.ID, wfRoleArchitect) == 0 {
			h.closeSession(updated.ID, wfRoleArchitect)
		}
		h.broadcastTask(updated)
		if requeue {
			h.scheduleUnits(updated.ID)
		}
	}
	return synced
}

func roleDisplayName(role string) string {
	switch role {
	case wfRolePM:
		return "产品经理"
	case wfRoleArchitect:
		return "架构师"
	case wfRoleDeveloper:
		return "程序员"
	case wfRoleReviewer:
		return "审查员"
	case wfRoleGuardian:
		return "守护者"
	default:
		return role
	}
}
