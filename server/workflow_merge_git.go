package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 合入主线的 git 层。分两步：
//  1. 在独立 worktree（_merge-xxxx，detached HEAD）里把集成提交并到最新主线，冲突留给合入子代理解决；
//  2. landOnBase 把结果快进到主线分支。主线检出在哪个工作区，就在哪个工作区快进，未提交改动始终保留。
// 用户的主工作区只在第 2 步被引擎短暂写入，子代理不进去。

const wfMergeDirPrefix = "_merge-"

// errWfBaseMoved 落地前主线又前进了：回到第 1 步并入新提交再来。
var errWfBaseMoved = errors.New("主线在合入期间又前进了")

// wfWipSnapshot 主工作区里与本次合入重叠的未提交改动，存成 stash 格式的提交（父提交 = 主线、暂存区），
// 用 `git stash apply <Ref>` 可以原样取回。
type wfWipSnapshot struct {
	Base   string
	Commit string
	Tree   string
	Ref    string
	Paths  []string
}

// wfWipCarry 已套到合入结果上的未提交改动：Result 以 Merged 为父，只比它多出这批未提交改动。
type wfWipCarry struct {
	Snap   *wfWipSnapshot
	Merged string
	Result string
}

// wfWipOverlapError 主工作区的未提交改动与合入改到了同一批文件，需要先把它们套到合入结果上。
type wfWipOverlapError struct{ Snap *wfWipSnapshot }

func (e *wfWipOverlapError) Error() string {
	return "主工作区的未提交改动与合入内容重叠: " + strings.Join(e.Snap.Paths, ", ")
}

func wfMergeIdentity(args ...string) []string {
	return append([]string{"-c", "user.name=rcweb-workflow", "-c", "user.email=workflow@remote-claude.local"}, args...)
}

func splitNul(out string) []string {
	var res []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			res = append(res, p)
		}
	}
	return res
}

func (g *wfGitManager) isAncestor(ctx context.Context, dir, anc, desc string) bool {
	_, err := wfGitCmd(ctx, dir, "merge-base", "--is-ancestor", anc, desc)
	return err == nil
}

// createMergeWorktree 每次合入都新建目录，不复用上次失败留下的现场（里面可能有人工改动）。
func (g *wfGitManager) createMergeWorktree(ctx context.Context, rcRoot, repoDir, project, taskShort, sha string) (string, error) {
	mu := g.repoLock(repoDir)
	mu.Lock()
	defer mu.Unlock()
	wtDir := filepath.Join(g.worktreeBase(rcRoot, project, taskShort), wfMergeDirPrefix+randHexStr(6))
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o755); err != nil {
		return "", err
	}
	if _, err := wfGitCmd(ctx, repoDir, "worktree", "add", "--detach", wtDir, sha); err != nil {
		return "", err
	}
	_ = g.ensureCommonExclude(ctx, repoDir, ".rc-wf/")
	return wtDir, nil
}

// removeMergeWorktrees 合入成功后删掉本任务全部合入 worktree，结果已经在主线上。
func (g *wfGitManager) removeMergeWorktrees(ctx context.Context, rcRoot, repoDir, project, taskShort string) error {
	mu := g.repoLock(repoDir)
	mu.Lock()
	defer mu.Unlock()
	base := g.worktreeBase(rcRoot, project, taskShort)
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var errs []error
	for _, de := range entries {
		if de.IsDir() && strings.HasPrefix(de.Name(), wfMergeDirPrefix) {
			if _, rerr := wfGitCmd(ctx, repoDir, "worktree", "remove", "--force", filepath.Join(base, de.Name())); rerr != nil {
				errs = append(errs, rerr)
			}
		}
	}
	return errors.Join(errs...)
}

// mergeInto 在合入 worktree 里切到最新主线并并入 other。有冲突时保留现场并返回冲突文件，由子代理接着解。
func (g *wfGitManager) mergeInto(ctx context.Context, wtDir, baseSHA, other, message string) (conflicts []string, err error) {
	if _, err := wfGitCmd(ctx, wtDir, "checkout", "-q", "--detach", baseSHA); err != nil {
		return nil, err
	}
	if _, merr := wfGitCmd(ctx, wtDir, wfMergeIdentity("merge", "--no-ff", "--no-edit", "-m", message, other)...); merr != nil {
		conflicts, cerr := g.unmergedFiles(ctx, wtDir)
		if cerr != nil {
			return nil, cerr
		}
		if len(conflicts) == 0 {
			return nil, merr
		}
		return conflicts, nil
	}
	return nil, nil
}

// replayWip 在合入 worktree 里把未提交改动套到合入结果上（三方合并，基准是改动时的主线）。
func (g *wfGitManager) replayWip(ctx context.Context, wtDir, merged string, snap *wfWipSnapshot) (conflicts []string, err error) {
	if _, err := wfGitCmd(ctx, wtDir, "checkout", "-q", "--detach", merged); err != nil {
		return nil, err
	}
	if _, perr := wfGitCmd(ctx, wtDir, wfMergeIdentity("cherry-pick", "--no-commit", "-m", "1", snap.Commit)...); perr != nil {
		conflicts, cerr := g.unmergedFiles(ctx, wtDir)
		if cerr != nil {
			return nil, cerr
		}
		if len(conflicts) == 0 {
			return nil, perr
		}
		return conflicts, nil
	}
	return nil, nil
}

// changedPaths 两个提交之间改过的路径；filter 为空表示全部。
func (g *wfGitManager) changedPaths(ctx context.Context, dir, from, to, filter string) ([]string, error) {
	args := []string{"diff", "--name-only", "-z", "--no-renames"}
	if filter != "" {
		args = append(args, "--diff-filter="+filter)
	}
	out, err := wfGitCmd(ctx, dir, append(args, from, to)...)
	if err != nil {
		return nil, err
	}
	return splitNul(out), nil
}

// baseCheckout 找出检出了 baseBranch 的工作区；没有任何工作区检出时返回空串。
func (g *wfGitManager) baseCheckout(ctx context.Context, repoDir, baseBranch string) (string, error) {
	out, err := wfGitCmd(ctx, repoDir, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	cur := ""
	for _, line := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			cur = p
		} else if line == "branch refs/heads/"+baseBranch && isDir(cur) {
			return cur, nil
		}
	}
	return "", nil
}

// checkoutBusy 工作区里有没做完的 merge / rebase / cherry-pick 时返回说明，这种现场一律不碰。
func (g *wfGitManager) checkoutBusy(ctx context.Context, dir string) (string, error) {
	names := []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"}
	for _, name := range names {
		out, err := wfGitCmd(ctx, dir, "rev-parse", "--git-path", name)
		if err != nil {
			return "", err
		}
		p := strings.TrimSpace(out)
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if _, serr := os.Stat(p); serr == nil {
			return name, nil
		}
	}
	unmerged, err := g.unmergedFiles(ctx, dir)
	if err != nil {
		return "", err
	}
	if len(unmerged) > 0 {
		return "未解决的冲突 " + strings.Join(unmerged, ", "), nil
	}
	return "", nil
}

// overlapPaths 工作区里会被 base→merged 快进覆盖的未提交内容：已跟踪文件的改动，以及挡在新增文件位置上的未跟踪/被忽略文件。
func (g *wfGitManager) overlapPaths(ctx context.Context, dir, base, merged string) ([]string, error) {
	dirty := map[string]bool{}
	for _, args := range [][]string{
		{"diff", "--name-only", "-z", "--no-renames", "HEAD"},
		{"diff", "--cached", "--name-only", "-z", "--no-renames", "HEAD"},
	} {
		out, err := wfGitCmd(ctx, dir, args...)
		if err != nil {
			return nil, err
		}
		for _, p := range splitNul(out) {
			dirty[p] = true
		}
	}
	changed, err := g.changedPaths(ctx, dir, base, merged, "")
	if err != nil {
		return nil, err
	}
	added, err := g.changedPaths(ctx, dir, base, merged, "A")
	if err != nil {
		return nil, err
	}
	isAdded := make(map[string]bool, len(added))
	for _, p := range added {
		isAdded[p] = true
	}
	var res []string
	for _, p := range changed {
		if dirty[p] {
			res = append(res, p)
			continue
		}
		if !isAdded[p] {
			continue
		}
		fi, serr := os.Lstat(filepath.Join(dir, p))
		if serr != nil {
			continue
		}
		if fi.IsDir() {
			return nil, fmt.Errorf("主工作区的未跟踪目录 %s 占用了合入要新增的文件位置，请先移走", p)
		}
		res = append(res, p)
	}
	return res, nil
}

// snapshotWip 把 paths 当前在工作区里的内容存成提交并挂到 refs/rcweb/wip/ 下。用临时索引，不改动工作区和真实暂存区。
func (g *wfGitManager) snapshotWip(ctx context.Context, dir, base, taskShort string, paths []string) (*wfWipSnapshot, error) {
	tmp, err := os.MkdirTemp("", "rcweb-wip-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := wfGitCmdEnv(ctx, dir, env, "read-tree", base); err != nil {
		return nil, err
	}
	var present, missing []string
	for _, p := range paths {
		if _, serr := os.Lstat(filepath.Join(dir, p)); serr == nil {
			present = append(present, p)
		} else {
			missing = append(missing, p)
		}
	}
	if len(present) > 0 {
		if _, err := wfGitCmdEnv(ctx, dir, env, append([]string{"--literal-pathspecs", "add", "-f", "--"}, present...)...); err != nil {
			return nil, err
		}
	}
	if len(missing) > 0 {
		if _, err := wfGitCmdEnv(ctx, dir, env, append([]string{"--literal-pathspecs", "rm", "--cached", "-q", "--ignore-unmatch", "--"}, missing...)...); err != nil {
			return nil, err
		}
	}
	treeOut, err := wfGitCmdEnv(ctx, dir, env, "write-tree")
	if err != nil {
		return nil, err
	}
	tree := strings.TrimSpace(treeOut)
	idxTree, err := wfGitCmd(ctx, dir, "write-tree")
	if err != nil {
		return nil, err
	}
	idxCommit, err := wfGitCmd(ctx, dir, wfMergeIdentity("commit-tree", "-p", base, "-m", "rcweb: 合入前的暂存区", strings.TrimSpace(idxTree))...)
	if err != nil {
		return nil, err
	}
	commitOut, err := wfGitCmd(ctx, dir, wfMergeIdentity("commit-tree", "-p", base, "-p", strings.TrimSpace(idxCommit), "-m", "rcweb: 合入前未提交的改动", tree)...)
	if err != nil {
		return nil, err
	}
	commit := strings.TrimSpace(commitOut)
	// 按内容命名：同一份改动重复快照只占一个引用
	ref := fmt.Sprintf("refs/rcweb/wip/%s/%s", wfSanitizeSlug(taskShort), shortSHA(tree))
	if _, err := wfGitCmd(ctx, dir, "update-ref", ref, commit); err != nil {
		return nil, err
	}
	return &wfWipSnapshot{Base: base, Commit: commit, Tree: tree, Ref: ref, Paths: paths}, nil
}

// writePathsFrom 把 paths 在工作区里的内容写成 commit 里的样子（commit 里没有的删掉），不动暂存区。
func (g *wfGitManager) writePathsFrom(ctx context.Context, dir, commit string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	out, err := wfGitCmd(ctx, dir, append([]string{"--literal-pathspecs", "ls-tree", "-r", "--name-only", "-z", "--full-tree", commit, "--"}, paths...)...)
	if err != nil {
		return err
	}
	present := map[string]bool{}
	for _, p := range splitNul(out) {
		present[p] = true
	}
	var write []string
	for _, p := range paths {
		if present[p] {
			write = append(write, p)
		} else if rerr := os.Remove(filepath.Join(dir, p)); rerr != nil && !os.IsNotExist(rerr) {
			return rerr
		}
	}
	if len(write) == 0 {
		return nil
	}
	_, err = wfGitCmd(ctx, dir, append([]string{"--literal-pathspecs", "restore", "--source=" + commit, "--worktree", "--"}, write...)...)
	return err
}

// landOnBase 把 merged（必须是 base 的后代）快进到主线分支。
//   - 主线没有被任何工作区检出：CAS 推进分支引用；
//   - 检出了且未提交改动与合入不重叠：直接 --ff-only，git 会原样保留那些改动；
//   - 有重叠：返回 wfWipOverlapError，调用方套好改动后带 carry 再来。落地后它们仍是未提交状态。
func (g *wfGitManager) landOnBase(ctx context.Context, repoDir, baseBranch, base, merged, taskShort string, carry *wfWipCarry) error {
	mu := g.repoLock(repoDir)
	mu.Lock()
	defer mu.Unlock()

	live, err := g.refSHA(ctx, repoDir, baseBranch)
	if err != nil {
		return err
	}
	if live != base {
		return errWfBaseMoved
	}
	if !g.isAncestor(ctx, repoDir, base, merged) {
		return fmt.Errorf("合入结果 %s 不包含主线最新提交 %s，拒绝推进 %s", shortSHA(merged), shortSHA(base), baseBranch)
	}
	dir, err := g.baseCheckout(ctx, repoDir, baseBranch)
	if err != nil {
		return err
	}
	busyDir := dir
	if busyDir == "" {
		// rebase 进行中的工作区显示为 detached，但它结束时会回写分支
		busyDir = repoDir
	}
	busy, err := g.checkoutBusy(ctx, busyDir)
	if err != nil {
		return err
	}
	if busy != "" {
		return fmt.Errorf("工作区 %s 有没做完的 git 操作（%s），请先完成或放弃它再合入", busyDir, busy)
	}
	if dir == "" {
		if _, err := wfGitCmd(ctx, repoDir, "update-ref", "refs/heads/"+baseBranch, merged, base); err != nil {
			return errWfBaseMoved
		}
		return nil
	}

	paths, err := g.overlapPaths(ctx, dir, base, merged)
	if err != nil {
		return err
	}
	ff := func() error {
		// 停止合入或服务重启时也让 git 把检出做完，不留半截工作区和 index.lock
		_, err := wfGitCmd(context.WithoutCancel(ctx), dir, "merge", "--ff-only", "--no-overwrite-ignore", merged)
		return err
	}
	if len(paths) == 0 {
		return ff()
	}

	snap, err := g.snapshotWip(ctx, dir, base, taskShort, paths)
	if err != nil {
		return fmt.Errorf("备份主工作区未提交改动失败: %w", err)
	}
	if carry == nil || carry.Merged != merged || carry.Snap.Tree != snap.Tree {
		// 首次发现重叠，或套改动期间用户又改了这些文件：按最新内容重来
		return &wfWipOverlapError{Snap: snap}
	}
	// 从这里起改动已有备份；任一步失败都写回原内容。用 WithoutCancel 防止停止/重启把工作区停在半路
	ctx = context.WithoutCancel(ctx)
	restore := func(cause error) error {
		if rerr := g.writePathsFrom(ctx, dir, snap.Commit, paths); rerr != nil {
			return fmt.Errorf("%w；写回未提交改动也失败（%v），请用 git stash apply %s 取回", cause, rerr, snap.Ref)
		}
		return cause
	}
	if _, err := wfGitCmd(ctx, dir, append([]string{"--literal-pathspecs", "reset", "-q", "--"}, paths...)...); err != nil {
		return restore(err)
	}
	if err := g.writePathsFrom(ctx, dir, base, paths); err != nil {
		return restore(err)
	}
	if err := ff(); err != nil {
		return restore(err)
	}
	if err := g.writePathsFrom(ctx, dir, carry.Result, paths); err != nil {
		return fmt.Errorf("主线已合入，但写回未提交改动失败: %w；请用 git stash apply %s 取回", err, snap.Ref)
	}
	return nil
}
