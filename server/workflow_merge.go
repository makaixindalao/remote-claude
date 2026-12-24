package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
)

// 合入主线：能直接快进就由引擎快进；主线前进过、有冲突、或未提交改动与合入重叠且套不上去时，
// 派合入子代理在独立 worktree 里处理，做完再由引擎落地到主线。子代理用程序员角色的配置。

const (
	wfMergeMaxTurns    = 8 // 单次合并里子代理最多几轮（首轮 + 按引擎反馈返工）
	wfMergeMaxLandings = 6 // 主线或未提交改动在合入期间变动时，最多重来几次
	wfMaxMergeSpec     = 12 << 10
	wfMaxMergeTestLog  = 12 << 10
)

type MergeMainReq struct {
	ExpectedVersion int64 `json:"expectedVersion"`
	Cleanup         bool  `json:"cleanup"`
}

// mergeMain 校验门禁并认领 merging。能直接快进的当场完成并返回 completed；
// 其余情况派合入子代理，立即返回 merging，结果经 WebSocket 推送。
func (h *workflowHub) mergeMain(ctx context.Context, taskID string, req MergeMainReq) (*WorkflowTask, error) {
	if err := h.beginMergeTask(taskID); err != nil {
		return nil, err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			h.endMergeTask(taskID)
		}
	}()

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
		if t.BaseBranch == "" || t.BaseBranch == "HEAD" {
			return fmt.Errorf("任务创建时主工作区不在任何分支上，没有可合入的主线，请手动合并分支 %s", t.IntegrationBranch)
		}
		for _, u := range t.Units {
			if u.Status != wfUnitDone {
				return fmt.Errorf("执行单元 %s 尚未完成（%s），拒绝合入主线", u.ID, u.Status)
			}
		}
		t.Status = wfTaskMerging
		t.LastError = ""
		t.WaitingReason = ""
		t.MergeSummary = ""
		return nil
	})
	if err != nil {
		return nil, err
	}
	h.broadcastTask(claimed)

	landed, note, err := h.tryFastForward(ctx, claimed)
	if err != nil {
		h.revertMerge(claimed, err.Error())
		return nil, err
	}
	if landed != "" {
		return h.finishMerge(ctx, claimed, landed, note, "", req.Cleanup)
	}

	mctx, cancel := context.WithCancel(h.taskContext(taskID))
	handle := &wfUnitHandle{token: randHexStr(8), cancel: cancel, done: make(chan struct{})}
	h.mu.Lock()
	h.mergeActive[taskID] = handle
	h.mu.Unlock()
	release := func() {
		cancel()
		h.mu.Lock()
		delete(h.mergeActive, taskID)
		h.mu.Unlock()
		h.endMergeTask(taskID)
		close(handle.done)
	}
	if !h.spawnTaskGoroutine(taskID, "", "merge-main", func() {
		defer release()
		h.runMerge(mctx, claimed, req.Cleanup)
	}) {
		cancel()
		h.mu.Lock()
		delete(h.mergeActive, taskID)
		h.mu.Unlock()
		err := errors.New("服务正在重启或任务正在取消，请稍后再合入")
		h.revertMerge(claimed, err.Error())
		return nil, err
	}
	handedOff = true
	return claimed, nil
}

// tryFastForward 主线没动过、未提交改动也不挡路时直接快进，返回合入后的主线提交；返回空串表示要派子代理。
// 集成提交已经在主线里（上次合入落地后没来得及存状态，或用户自己合过）也算完成。
func (h *workflowHub) tryFastForward(ctx context.Context, t *WorkflowTask) (landed, note string, err error) {
	h.git.clearStaleLocks(ctx, t.ProjectPath, t.BaseBranch)
	intHead, err := h.git.refSHA(ctx, t.ProjectPath, t.IntegrationBranch)
	if err != nil {
		return "", "", fmt.Errorf("集成分支 %s 不存在: %w", t.IntegrationBranch, err)
	}
	if intHead != t.IntegrationSHA {
		return "", "", fmt.Errorf("集成分支 %s 已变化（终验锁定 %s，当前 %s），拒绝合入未终验提交", t.IntegrationBranch, shortSHA(t.IntegrationSHA), shortSHA(intHead))
	}
	base, err := h.git.refSHA(ctx, t.ProjectPath, t.BaseBranch)
	if err != nil {
		return "", "", fmt.Errorf("主线分支 %s 不存在: %w", t.BaseBranch, err)
	}
	dir, err := h.git.landable(ctx, t.ProjectPath, t.BaseBranch)
	if h.git.isAncestor(ctx, t.ProjectPath, t.IntegrationSHA, base) {
		return base, h.git.leftoverNote(dir), nil
	}
	if err != nil {
		return "", "", err
	}
	if !h.git.isAncestor(ctx, t.ProjectPath, base, t.IntegrationSHA) || h.git.rewritten(ctx, t.ProjectPath, t.BaseSHA, base) {
		return "", "", nil
	}
	res, err := h.git.landOnBase(ctx, t.ProjectPath, t.BaseBranch, base, t.IntegrationSHA, t.ShortID, nil)
	var overlap *wfWipOverlapError
	if errors.As(err, &overlap) || errors.Is(err, errWfBaseMoved) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return t.IntegrationSHA, res.Note, nil
}

func (h *workflowHub) revertMerge(claimed *WorkflowTask, reason string) {
	liveBase, _ := h.git.refSHA(context.Background(), claimed.ProjectPath, claimed.BaseBranch)
	t, err := h.store.update(claimed.ID, 0, func(t *WorkflowTask) error {
		if t.Status == wfTaskMerging {
			t.Status = wfTaskAwaitingMerge
		}
		if liveBase != "" {
			t.CurrentBaseSHA = liveBase
		}
		t.LastError = reason
		return nil
	})
	if err == nil && t != nil {
		h.broadcastTask(t)
	}
}

// finishMerge 先落库合入结果，再做可选清理；清理失败只留警告。
func (h *workflowHub) finishMerge(ctx context.Context, claimed *WorkflowTask, mergedSHA, summary, wtDir string, cleanup bool) (*WorkflowTask, error) {
	taskID := claimed.ID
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
		t.MergeSummary = summary
		t.MergeReady = nil
		return nil
	})
	if err != nil {
		return nil, err
	}
	h.cancelGuardianForTask(taskID)
	h.broadcastTask(updated)
	h.notifyWorkflow(updated, "done", "", "编排任务已合入主线 · "+updated.Title, fmt.Sprintf("已成功合入 %s（%s）", updated.BaseBranch, shortSHA(mergedSHA)), "done:"+mergedSHA)

	h.closeSession(taskID, wfRoleMerger)
	_, _ = wfGitCmd(ctx, claimed.ProjectPath, "update-ref", "-d", wfMergeRef(claimed.ShortID))
	var cleanErr error
	if wtDir != "" {
		cleanErr = h.git.removeMergeWorktree(ctx, claimed.ProjectPath, wtDir)
	}
	if cleanup {
		if kerr := h.git.dropMergedBranch(ctx, claimed.ProjectPath, claimed.IntegrationBranch, claimed.IntegrationSHA); kerr != nil {
			cleanup = false
			cleanErr = kerr
		} else {
			h.closeSession(taskID, "architect")
			h.closeSession(taskID, "pm")
			cleanErr = h.git.cleanupTaskNamespace(ctx, h.s.cfg.Root, claimed.ProjectPath, claimed.Project, claimed.ShortID, true)
		}
	}
	post, perr := h.store.update(taskID, 0, func(t *WorkflowTask) error {
		if cleanErr != nil {
			t.CleanupWarning = "主线已成功合入，但部分临时 worktree/分支清理失败（已保留现场，可稍后手动清理）: " + cleanErr.Error()
		} else if cleanup {
			t.IntegrationWorkDir = ""
			for _, u := range t.Units {
				u.WorktreePath = ""
			}
		}
		return nil
	})
	if perr == nil && post != nil {
		updated = post
		h.broadcastTask(post)
	}
	return updated, nil
}

// stopMerge 取消合入子代理并等它退出，任务回到待合入。已经开始落地的那一步会做完。
func (h *workflowHub) stopMerge(taskID string) (*WorkflowTask, error) {
	h.mu.Lock()
	handle := h.mergeActive[taskID]
	h.mu.Unlock()
	if handle == nil {
		if h.isMerging(taskID) {
			return nil, errors.New("正在直接写入主线，马上就完成，停不下来")
		}
		return nil, errors.New("当前没有正在进行的合入")
	}
	handle.cancel()
	select {
	case <-handle.done:
	case <-time.After(20 * time.Second):
		return nil, errors.New("等待合入子代理退出超时，请稍后重试")
	}
	t, ok := h.store.get(taskID)
	if !ok {
		return nil, errors.New("没有这个工作流任务")
	}
	return t, nil
}

func (h *workflowHub) mergeNote(taskID, text string, isErr bool) {
	h.appendMsg(taskID, wfRoleMerger, WorkflowMsg{
		ID: "sys-" + randHexStr(8), Role: "system", Text: text, IsError: isErr, At: time.Now().UnixMilli(),
	})
}

func (h *workflowHub) runMerge(ctx context.Context, claimed *WorkflowTask, cleanup bool) {
	taskID := claimed.ID
	tok := h.beginChannelActivity(taskID, wfRoleMerger, "正在准备合入…")
	defer h.clearChannelActivity(taskID, wfRoleMerger, tok)

	m := &wfMerge{h: h, t: claimed, merged: claimed.IntegrationSHA}
	err := m.run(ctx)
	if err != nil && ctx.Err() != nil && !m.landing {
		err = context.Canceled // 停止时被杀掉的 git / 子代理会报各种错，统一成「已停止」
	}
	h.closeSession(taskID, wfRoleMerger)
	if err == nil {
		summary := strings.Join(m.facts, "；")
		h.mergeNote(taskID, fmt.Sprintf("已合入 %s（%s）。%s", claimed.BaseBranch, shortSHA(m.merged), summary), false)
		// 主线已经推进，收尾不受停止影响
		if _, ferr := h.finishMerge(context.WithoutCancel(ctx), claimed, m.merged, summary, m.wtDir, cleanup); ferr != nil {
			log.Printf("workflow %s: 主线已合入 %s，但保存完成状态失败: %v", taskID, shortSHA(m.merged), ferr)
		}
		return
	}
	reason := err.Error()
	stopped := errors.Is(err, context.Canceled)
	if stopped {
		reason = "合入已停止，主线没有变动"
		h.mu.Lock()
		if h.shuttingDown {
			reason = "rcweb 重启中断了合入，主线没有变动，请重新点合入"
		}
		h.mu.Unlock()
	}
	if m.wtDir != "" && (stopped || m.landing) {
		// 刚停下来的半成品没人接手过；已经合好只差落地的，结果记在 MergeReady 里。都不用留现场
		_ = h.git.removeMergeWorktree(context.WithoutCancel(ctx), claimed.ProjectPath, m.wtDir)
	} else if m.wtDir != "" {
		reason += "。合入现场保留在 " + m.wtDir
	}
	h.mergeNote(taskID, reason, true)
	h.revertMerge(claimed, reason)
	if !stopped {
		if t, ok := h.store.get(taskID); ok {
			h.notifyWorkflow(t, "waiting", "", "合入主线需要你处理 · "+t.Title, reason, "merge_fail:"+oneLine(reason, 60))
		}
	}
}

// wfMerge 一次合入的过程状态。
type wfMerge struct {
	h         *workflowHub
	t         *WorkflowTask
	wtDir     string
	merged    string // 当前合入结果，起点是终验锁定的集成提交
	builtOn   string // merged 是在哪个主线提交上合出来的；主线被改写后要从头再合
	sessionID string
	landing   bool     // 正在落地：此时的错误是真实结果，不能当成「已停止」
	facts     []string // 写进 MergeSummary 的事实
}

func (m *wfMerge) run(ctx context.Context) error {
	g, t := m.h.git, m.t
	base, err := g.refSHA(ctx, t.ProjectPath, t.BaseBranch)
	if err != nil {
		return err
	}
	if m.wtDir, err = g.createMergeWorktree(ctx, m.h.s.cfg.Root, t.ProjectPath, t.Project, t.ShortID, base); err != nil {
		return fmt.Errorf("创建合入 worktree 失败: %w", err)
	}
	if r := t.MergeReady; r != nil && r.Integration == t.IntegrationSHA && g.isAncestor(ctx, m.wtDir, r.BuiltOn, r.SHA) {
		m.merged, m.builtOn, m.facts = r.SHA, r.BuiltOn, append([]string(nil), r.Facts...)
		m.h.mergeNote(t.ID, "接着用上次已经合好的结果 "+shortSHA(r.SHA), false)
	}
	var carry *wfWipCarry
	for i := 0; i < wfMergeMaxLandings; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if base, err = g.refSHA(ctx, t.ProjectPath, t.BaseBranch); err != nil {
			return err
		}
		if g.isAncestor(ctx, m.wtDir, t.IntegrationSHA, base) || g.isAncestor(ctx, m.wtDir, m.merged, base) {
			m.merged, m.facts = base, nil // 处理期间用户自己合过了
			return nil
		}
		if g.rewritten(ctx, m.wtDir, m.builtOn, base) {
			m.h.mergeNote(t.ID, fmt.Sprintf("%s 的历史被改写过，丢掉之前的合并结果从头再合", t.BaseBranch), false)
			m.merged, m.builtOn, m.facts = t.IntegrationSHA, "", nil
		}
		squash := m.builtOn == "" && g.rewritten(ctx, m.wtDir, t.BaseSHA, base)
		if squash || !g.isAncestor(ctx, m.wtDir, base, m.merged) {
			if err := m.mergeBase(ctx, base, squash); err != nil {
				return err
			}
			carry = nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m.h.setChannelActivityIfActive(t.ID, wfRoleMerger, "正在写入主线…")
		m.landing = true
		res, err := g.landOnBase(ctx, t.ProjectPath, t.BaseBranch, base, m.merged, t.ShortID, carry)
		var overlap *wfWipOverlapError
		switch {
		case err == nil:
			if res.CarryUsed {
				m.facts = append(m.facts, carry.facts...)
			}
			if res.Note != "" {
				m.facts = append(m.facts, res.Note)
			}
			return nil
		case errors.Is(err, errWfBaseMoved):
			m.h.mergeNote(t.ID, fmt.Sprintf("%s 或主工作区在合入期间有变动，按最新情况重来", t.BaseBranch), false)
		case errors.As(err, &overlap):
			m.landing = false
			if carry, err = m.carryWip(ctx, overlap.Wip); err != nil {
				return err
			}
		default:
			return err
		}
		m.landing = false
	}
	return fmt.Errorf("%s 或主工作区的未提交改动一直在变，重试 %d 次仍没能合入，请等改动停下来再试", t.BaseBranch, wfMergeMaxLandings)
}

// mergeBase 把当前结果并到最新主线上，由子代理解冲突并验证。
// squash 表示任务的起点已经不在主线历史里：只套任务的净改动，合入提交不挂集成分支。
func (m *wfMerge) mergeBase(ctx context.Context, base string, squash bool) error {
	g, t := m.h.git, m.t
	incoming := m.merged
	logOut, _ := wfGitCmd(ctx, m.wtDir, "log", "--oneline", "--no-decorate", "-n", "40", incoming+".."+base)
	mainLog := strings.TrimSpace(logOut)
	fork, parents := t.BaseSHA, []string{base}
	var conflicts []string
	var err error
	if squash {
		m.h.mergeNote(t.ID, fmt.Sprintf("%s 的历史被改写过，已经不包含任务开始时的提交 %s：只合入任务自己的改动，不带回被撤掉的提交", t.BaseBranch, shortSHA(t.BaseSHA)), false)
		conflicts, err = g.squashInto(ctx, m.wtDir, base, fork+"^{tree}", incoming+"^{tree}")
	} else {
		out, ferr := wfGitCmd(ctx, m.wtDir, "merge-base", base, incoming)
		if ferr != nil {
			return fmt.Errorf("%s 与集成分支没有共同祖先，无法合入: %w", t.BaseBranch, ferr)
		}
		fork, parents = strings.TrimSpace(out), append(parents, incoming)
		conflicts, err = g.mergeInto(ctx, m.wtDir, base, incoming)
	}
	if err != nil {
		return fmt.Errorf("在合入 worktree 中合并失败: %w", err)
	}
	auto, err := g.indexTree(ctx, m.wtDir, conflicts)
	if err != nil {
		return err
	}
	if len(conflicts) > 0 {
		m.facts = append(m.facts, fmt.Sprintf("合入子代理解决了 %d 个冲突文件", len(conflicts)))
		m.h.mergeNote(t.ID, fmt.Sprintf("%s 已前进到 %s，与集成分支有 %d 个文件冲突，交给合入子代理处理：%s", t.BaseBranch, shortSHA(base), len(conflicts), strings.Join(conflicts, ", ")), false)
	} else {
		m.facts = append(m.facts, fmt.Sprintf("%s 有新提交但没有文本冲突，合入子代理已检查", t.BaseBranch))
		m.h.mergeNote(t.ID, fmt.Sprintf("%s 已前进到 %s，自动合并没有文本冲突，交给合入子代理检查语义冲突并验证", t.BaseBranch, shortSHA(base)), false)
	}

	// 子代理在冲突文件之外改动或新增的文件，逐个问过才收：可能是构建、测试留下的
	loose := map[string]diskState{}
	asked, isConflict := map[string]wfTreeEntry{}, map[string]bool{}
	for _, p := range conflicts {
		isConflict[p] = true
	}
	return m.drive(ctx, buildMergePrompt(m.t, mergePromptInput{
		Base: base, Incoming: incoming, Fork: fork, MainLog: mainLog, Conflicts: conflicts, Spec: m.specText(),
	}), func(ctx context.Context) (string, error) {
		if merging, err := g.hasMergeHead(ctx, m.wtDir); err != nil {
			return "", err
		} else if !squash && !merging && !g.isAncestor(ctx, m.wtDir, incoming, "HEAD") {
			return "", errors.New("合入子代理放弃了 git 合并，结果里没有集成分支的改动，已中止")
		}
		if feedback, err := m.unresolved(ctx, conflicts, loose); err != nil || feedback != "" {
			return feedback, err
		}
		tree, err := g.indexTree(ctx, m.wtDir, nil)
		if err != nil {
			return "", err
		}
		touched, err := g.changedPaths(ctx, m.wtDir, auto, tree, "")
		if err != nil {
			return "", err
		}
		now, err := g.treeEntries(ctx, m.wtDir, tree, touched)
		if err != nil {
			return "", err
		}
		var extra, adapted []string
		for _, p := range touched {
			if isConflict[p] {
				continue
			}
			adapted = append(adapted, p)
			// 确认的是这个文件当时的内容；之后又变了要重新确认
			if was, ok := asked[p]; (!ok || was != now[p]) && len(extra) < 40 {
				asked[p] = now[p]
				extra = append(extra, p)
			}
		}
		if len(extra) > 0 {
			return "这些文件不在冲突列表里，是你改动或新增并暂存的，会一起进合入提交：\n- " + strings.Join(extra, "\n- ") + "\n构建、测试留下的改动和临时文件请还原或删掉；确实是合入需要的就保留并说明原因。", nil
		}
		// 提交直接用最终的文件树来造，父提交由引擎定，子代理自己提交过什么都不进历史
		sha, err := g.commitTree(ctx, m.wtDir, tree, fmt.Sprintf("Merge workflow branch %s (%s) into %s", t.IntegrationBranch, shortSHA(t.IntegrationSHA), t.BaseBranch), parents...)
		if err != nil {
			return "", err
		}
		feedback, err := m.runTests(ctx, sha)
		if err != nil || feedback != "" {
			return feedback, err
		}
		if len(adapted) > 0 {
			m.facts = append(m.facts, fmt.Sprintf("合入子代理另外改动了 %d 个没有冲突的文件：%s", len(adapted), oneLine(strings.Join(adapted, ", "), 400)))
		}
		m.merged, m.builtOn = sha, base
		return "", m.remember(ctx)
	})
}

// remember 把合好的结果记下来：之后落地失败或服务重启，下次直接接着用。
func (m *wfMerge) remember(ctx context.Context) error {
	if _, err := wfGitCmd(ctx, m.wtDir, "update-ref", wfMergeRef(m.t.ShortID), m.merged); err != nil {
		return err
	}
	ready := &WorkflowMergeReady{Integration: m.t.IntegrationSHA, BuiltOn: m.builtOn, SHA: m.merged, Facts: append([]string(nil), m.facts...)}
	_, err := m.h.store.update(m.t.ID, 0, func(t *WorkflowTask) error {
		t.MergeReady = ready
		return nil
	})
	return err
}

// unresolved 还没解决完的冲突，或没暂存的改动；都处理好了返回空串。
// 没暂存的改动每份内容只问一次：再不处理就不算数，结果以索引为准。
func (m *wfMerge) unresolved(ctx context.Context, conflicts []string, asked map[string]diskState) (string, error) {
	left, err := m.h.git.unmergedFiles(ctx, m.wtDir)
	if err != nil {
		return "", err
	}
	if len(left) > 0 {
		return "这些文件的冲突还没标记为已解决，请解决后执行 git add（该删除的用 git rm）：\n- " + strings.Join(left, "\n- "), nil
	}
	out, err := wfGitIO(ctx, m.wtDir, nil, nil, "ls-files", "-s", "-z")
	if err != nil {
		return "", err
	}
	staged := parseEntries(out, 1)
	for _, p := range conflicts {
		e, ok := staged[p]
		if !ok {
			continue // 解决成了删除
		}
		blob, err := wfGitIO(ctx, m.wtDir, nil, nil, "cat-file", "blob", e.sha)
		if err != nil {
			return "", err
		}
		if hasConflictMarkers(strings.NewReader(blob)) {
			return p + " 暂存的内容里还有冲突标记（<<<<<<< / >>>>>>>），请解决完再 git add。", nil
		}
	}
	now, err := m.h.git.unstaged(ctx, m.wtDir)
	if err != nil {
		return "", err
	}
	var fresh []string
	for p, st := range now {
		if was, ok := asked[p]; (!ok || was != st) && len(fresh) < 40 {
			asked[p] = st
			fresh = append(fresh, p)
		}
	}
	if len(fresh) > 0 {
		sort.Strings(fresh)
		return "这些文件有改动但没有 git add，不会进入结果：\n- " + strings.Join(fresh, "\n- ") + "\n是合入需要的就 git add；构建、测试留下的就还原或删掉。", nil
	}
	return "", nil
}

// runTests 用任务配置的命令验证合入结果；没配置就只靠子代理自己验证。返回非空文本表示失败，要子代理修。
// 跑完一律还原到 sha：测试改写的文件和产物不能混进后面的提交。
func (m *wfMerge) runTests(ctx context.Context, sha string) (string, error) {
	cfg := m.t.RoleConfig
	if len(cfg.TestSteps) == 0 {
		return "", nil
	}
	steps := append(append([]CommandStep(nil), cfg.SetupSteps...), cfg.TestSteps...)
	m.h.setChannelActivityIfActive(m.t.ID, wfRoleMerger, "正在跑合入后的测试…")
	// 在候选提交上测：HEAD、索引、文件都是它，之后落地的也是它
	// 被忽略的文件也清掉：上一轮的半成品可能让这一轮白白通过
	if err := m.h.git.resetWorktree(ctx, m.wtDir, sha, "-x"); err != nil {
		return "", err
	}
	ok, out, failed := runCommandSteps(ctx, m.wtDir, steps)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err := m.h.git.resetWorktree(ctx, m.wtDir, sha); err != nil {
		return "", fmt.Errorf("测试后还原合入 worktree 失败: %w", err)
	}
	if art, _ := m.h.store.writeArtifact(m.t.ID, "test_log", "merge-test.log", "", 0, "text/plain; charset=utf-8", []byte(out)); art != nil {
		_, _ = m.h.store.update(m.t.ID, 0, func(t *WorkflowTask) error {
			t.Artifacts = append(t.Artifacts, art)
			return nil
		})
	}
	if ok {
		m.facts = append(m.facts, "合入后的测试通过")
		return "", nil
	}
	tail, _ := truncateTailUTF8(out, wfMaxMergeTestLog)
	return fmt.Sprintf("合入结果已提交，但在 %s 这一步测试失败，请修到通过：\n%s", failed, tail), nil
}

// carryWip 把主工作区的未提交改动套到合入结果上，套不上的冲突交给子代理。
// 按改动发生的顺序套两层：先套「主线→暂存区」得到新的暂存区，再在它上面套「暂存区→工作区」。
func (m *wfMerge) carryWip(ctx context.Context, wip *wfWip) (*wfWipCarry, error) {
	t := m.t
	if _, err := m.h.store.update(t.ID, 0, func(t *WorkflowTask) error {
		t.MergeWipRef = wip.Ref
		return nil
	}); err != nil {
		return nil, err
	}
	m.h.mergeNote(t.ID, fmt.Sprintf("主工作区有 %d 个文件的未提交改动与合入重叠（%s），已备份到 %s", len(wip.Paths), strings.Join(wip.Paths, ", "), wip.Ref), false)
	tree := map[string]string{wip.Base: "", m.merged: ""}
	for rev := range tree {
		out, err := wfGitCmd(ctx, m.wtDir, "rev-parse", rev+"^{tree}")
		if err != nil {
			return nil, err
		}
		tree[rev] = strings.TrimSpace(out)
	}
	mergedTree := tree[m.merged]
	carry := &wfWipCarry{Wip: wip, Merged: m.merged}
	var err error
	if carry.Index, err = m.replayWip(ctx, wip, mergedTree, tree[wip.Base], wip.Index, "暂存区"); err != nil {
		return nil, err
	}
	if carry.Work, err = m.replayWip(ctx, wip, carry.Index, wip.Index, wip.Work, "工作区"); err != nil {
		return nil, err
	}
	backup := fmt.Sprintf("合入前的原样备份在 %s，用 git show %s:文件路径 查看", wip.Ref, wip.Ref)
	if carry.Work != mergedTree || carry.Index != mergedTree {
		carry.facts = append(carry.facts, fmt.Sprintf("主工作区 %d 个文件的未提交改动已套到合入后的代码上，仍是未提交状态；%s", len(wip.Paths), backup))
	} else {
		carry.facts = append(carry.facts, fmt.Sprintf("主工作区 %s 的未提交改动已经包含在合入后的代码里，不再有差异；%s", strings.Join(wip.Paths, ", "), backup))
	}
	return carry, nil
}

// replayWip 把「from→to」这层未提交改动套到 onto 上，返回套好的树（参数都是树）。
// 二进制没法融合，保留用户的版本；其余冲突交给子代理。
func (m *wfMerge) replayWip(ctx context.Context, wip *wfWip, onto, from, to, layer string) (string, error) {
	g, t := m.h.git, m.t
	if from == to {
		return onto, nil
	}
	if onto == from {
		return to, nil
	}
	start, err := g.commitTree(ctx, m.wtDir, onto, "rcweb: 合入后的代码", m.merged)
	if err != nil {
		return "", err
	}
	if err := g.resetWorktree(ctx, m.wtDir, start); err != nil {
		return "", err
	}
	all, err := g.pick(ctx, m.wtDir, from, to)
	if err != nil {
		return "", fmt.Errorf("把%s的未提交改动套到合入结果上失败: %w", layer, err)
	}
	var conflicts []string
	for _, p := range all {
		if taken, err := g.takeBinary(ctx, m.wtDir, p); err != nil {
			return "", err
		} else if !taken {
			conflicts = append(conflicts, p)
		}
	}
	allowed := map[string]bool{}
	for _, p := range wip.Paths {
		allowed[p] = true
	}
	// result 只取允许范围内的变化
	result := func(ctx context.Context) (tree string, kept map[string]bool, extra []string, err error) {
		if tree, err = g.indexTree(ctx, m.wtDir, nil); err != nil {
			return
		}
		changed, err := g.changedPaths(ctx, m.wtDir, onto, tree, "")
		kept = map[string]bool{}
		for _, p := range changed {
			kept[p] = true
			if !allowed[p] {
				extra = append(extra, p)
			}
		}
		return tree, kept, extra, err
	}
	if len(conflicts) == 0 {
		tree, _, extra, err := result(ctx)
		if err == nil && len(extra) > 0 {
			err = fmt.Errorf("%s的未提交改动套到合入结果上时波及了别的文件（%s），请先提交再合入", layer, strings.Join(extra, ", "))
		}
		return tree, err
	}
	done, askedDropped, loose := "", false, map[string]diskState{}
	err = m.drive(ctx, buildMergeWipPrompt(t, start, wip, from, to, layer, conflicts), func(ctx context.Context) (string, error) {
		if feedback, err := m.unresolved(ctx, conflicts, loose); err != nil || feedback != "" {
			return feedback, err
		}
		tree, kept, extra, err := result(ctx)
		if err != nil {
			return "", err
		}
		if len(extra) > 0 {
			return "这些文件不在用户未提交改动的范围里，请恢复成 " + start + " 里的内容（没有的就删掉）并 git add：\n- " + strings.Join(extra, "\n- "), nil
		}
		var dropped []string
		for _, p := range conflicts {
			if !kept[p] {
				dropped = append(dropped, p)
			}
		}
		if len(dropped) > 0 && askedDropped {
			return "", fmt.Errorf("合入子代理没能保留 %s 的未提交改动，请先提交它们，或确认不要后还原，再合入", strings.Join(dropped, ", "))
		}
		if len(dropped) > 0 {
			askedDropped = true
			return "这些文件解决后和套用之前完全一样，用户的改动没有留下来：\n- " + strings.Join(dropped, "\n- ") + "\n请把用户的改动并进去。", nil
		}
		done = tree
		return "", nil
	})
	return done, err
}

// drive 让子代理干活，直到引擎的 check 通过。check 返回的文本会作为反馈发回去继续改。
func (m *wfMerge) drive(ctx context.Context, prompt string, check func(ctx context.Context) (feedback string, err error)) error {
	h, t := m.h, m.t
	feedback := ""
	for turn := 0; turn < wfMergeMaxTurns; turn++ {
		nonce := randHexStr(10)
		done, blocked := "[WF_DONE:"+nonce+"]", "[WF_BLOCKED:"+nonce+"]"
		body := prompt
		if turn > 0 {
			body = feedback
		}
		body += fmt.Sprintf("\n\n完成后在回复末尾原样附上 %s。必须由人来决定才能继续时，写清楚要决定什么，末尾改附 %s。", done, blocked)
		full := body
		if turn > 0 {
			full = prompt + "\n\n## 上一轮之后引擎的反馈\n" + body
		}
		res, err := h.sendTurnManagedWithPromptFn(ctx, t, wfRoleMerger, wfRoleMerger, "", m.wtDir, m.sessionID, t.RoleConfig.Developer, func(resumed bool) string {
			// 会话还在就只发反馈；换成了空白新会话时要带上完整背景
			if turn == 0 || resumed {
				return body
			}
			return full
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || res.IsError {
			msg := res.Error
			if msg == "" && err != nil {
				msg = err.Error()
			}
			return errors.New("合入子代理执行失败: " + msg)
		}
		if res.SessionID != "" {
			m.sessionID = res.SessionID
		}
		if strings.Contains(res.Text, blocked) {
			return errors.New("合入子代理需要你决定: " + oneLine(strings.ReplaceAll(res.Text, blocked, ""), 600))
		}
		if !strings.Contains(res.Text, done) {
			feedback = "上一条回复没有附完成令牌。没做完就继续做，做完了再附令牌。"
			continue
		}
		h.setChannelActivityIfActive(t.ID, wfRoleMerger, "正在校验合入结果…")
		if feedback, err = check(ctx); err != nil {
			return err
		}
		if feedback == "" {
			return nil
		}
		h.mergeNote(t.ID, feedback, false)
	}
	return fmt.Errorf("合入子代理 %d 轮后仍没有通过校验: %s", wfMergeMaxTurns, oneLine(feedback, 400))
}

func (m *wfMerge) specText() string {
	spec := strings.TrimSpace(m.t.SpecSummary)
	if spec == "" && m.t.SpecArtifactID != "" {
		if b, err := m.h.store.readArtifact(m.t.ID, m.t.SpecArtifactID); err == nil {
			spec = strings.TrimSpace(string(b))
		}
	}
	if spec == "" {
		spec = m.t.RawPrompt
	}
	clipped, truncated := truncateHeadUTF8(spec, wfMaxMergeSpec)
	if truncated {
		clipped += "\n……（已截断）"
	}
	return clipped
}

type mergePromptInput struct {
	Base, Incoming, Fork, MainLog, Spec string
	Conflicts                           []string
}

func buildMergePrompt(t *WorkflowTask, in mergePromptInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, `你是项目 "%s" 的合入子代理。编排任务「%s」已通过终验，现在要合入主线 %s。
当前目录是引擎为这次合入新建的 worktree，停在最新主线上，合并已经发起。你只在这个目录里工作，不要改动别处的文件，尤其是 %s（用户的主工作区）。

## 现场
- 主线 %s 最新提交：%s
- 要合入的提交：%s（集成分支 %s）
- 两边的分叉点：%s
`, t.Project, oneLine(t.Title, 120), t.BaseBranch, t.ProjectPath, t.BaseBranch, in.Base, in.Incoming, t.IntegrationBranch, in.Fork)
	if len(in.Conflicts) > 0 {
		fmt.Fprintf(&b, "- 有 %d 个文件冲突：\n  - %s\n", len(in.Conflicts), strings.Join(in.Conflicts, "\n  - "))
	} else {
		b.WriteString("- git 自动合并成功，没有文本冲突；结果已经在当前目录里，还没有提交\n")
	}
	if in.MainLog != "" {
		fmt.Fprintf(&b, "\n主线在分叉后新增的提交：\n%s\n", in.MainLog)
	}
	testNote := "如果某个失败在主线上原本就有，写明依据，不用修。"
	if len(t.RoleConfig.TestSteps) > 0 {
		testNote = "你做完后引擎还会跑任务配置的测试，必须全部通过。"
	}
	fmt.Fprintf(&b, `
## 要做的事
1. 先弄清两边各改了什么：git diff %[1]s %[2]s 是主线的改动，git diff %[1]s %[3]s 是本任务的改动。
2. 解决全部冲突，两边有效的改动都要保留。不要为了省事整个文件只取一边；两边各自实现了同一件事时，选一套实现，把另一套独有的行为和修复并进去，不留重复代码。
3. 没有冲突标记的地方也要查：改名或改签名后没跟上的调用、重复定义、配置项、迁移编号、依赖版本和锁文件。
4. 跑这个项目的构建（或类型检查）和测试，失败就修到通过。%[4]s
5. 合入需要的改动都要 git add（该删除的用 git rm），引擎只认暂存过的内容。跑完构建和测试再检查一遍：它们改写的文件要还原，不要暂存。

不要执行 git commit、reset、checkout、stash、merge --abort、rebase、push，提交由引擎来做。临时文件和构建产物做完要删掉。
只做合入需要的改动，不顺手重构。

回复里写明：冲突怎么取舍的、跑了哪些验证和结果、还有什么风险。
`, in.Fork, in.Base, in.Incoming, testNote)
	if in.Spec != "" {
		b.WriteString("\n## 本任务的需求规格\n" + in.Spec + "\n")
	}
	if t.FinalSummary != "" {
		b.WriteString("\n## 终验结论\n" + t.FinalSummary + "\n")
	}
	return validPromptUTF8(b.String())
}

func buildMergeWipPrompt(t *WorkflowTask, start string, wip *wfWip, from, to, layer string, conflicts []string) string {
	return validPromptUTF8(fmt.Sprintf(`你是项目 "%s" 的合入子代理。编排任务「%s」的代码已经准备好合入 %s，但用户的%s里有还没提交的改动，和这次合入改到了同一批文件。
当前目录是引擎建的 worktree，停在合入后的代码 %s 上，引擎已把用户的未提交改动套了上来，以下文件冲突：
- %s

## 要做的事
1. 看用户原本改了什么：git diff %s %s
2. 解决冲突：保留用户未提交改动的意图，同时保留合入后的代码。
3. 只改这些文件：%s
4. 每个文件解决后执行 git add，该删除的用 git rm；引擎只认暂存过的内容。能快速编译或类型检查就跑一下。

不要执行 git commit、reset、checkout、stash、push，也不要动当前目录以外的文件。结果会由引擎写回用户的工作区，仍然是未提交状态。
回复里简要说明怎么取舍的。`,
		t.Project, oneLine(t.Title, 120), t.BaseBranch, layer, start, strings.Join(conflicts, "\n- "), from, to, strings.Join(wip.Paths, ", ")))
}
