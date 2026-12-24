package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 合入主线的 git 层。分两步：
//  1. 在独立 worktree（_merge-xxxx，detached HEAD）里把集成提交并到最新主线，冲突留给合入子代理解决；
//  2. landOnBase 把结果落到主线分支和检出了主线的工作区（workflow_merge_land.go）。
// 用户的主工作区只在第 2 步由引擎短暂写入，子代理不进去。

const wfMergeDirPrefix = "_merge-"

func wfMergeIdentity(args ...string) []string {
	return append([]string{"-c", "user.name=rcweb-workflow", "-c", "user.email=workflow@remote-claude.local", "-c", "commit.gpgSign=false"}, args...)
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

// removeMergeWorktree 合入成功后删掉这次建的合入 worktree。以前失败留下的现场不动，里面可能有人工改动。
func (g *wfGitManager) removeMergeWorktree(ctx context.Context, repoDir, wtDir string) error {
	mu := g.repoLock(repoDir)
	mu.Lock()
	defer mu.Unlock()
	_, err := wfGitCmd(ctx, repoDir, "worktree", "remove", "--force", wtDir)
	return err
}

// mergeInto 在合入 worktree 里切到最新主线并并入 other。有冲突时保留现场并返回冲突文件，由子代理接着解。
func (g *wfGitManager) mergeInto(ctx context.Context, wtDir, baseSHA, other, message string) (conflicts []string, err error) {
	if err := g.resetWorktree(ctx, wtDir, baseSHA); err != nil {
		return nil, err
	}
	if _, merr := wfGitCmd(ctx, wtDir, wfMergeIdentity("merge", "--no-ff", "--no-edit", "--no-verify", "--no-autostash", "-m", message, other)...); merr != nil {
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

// replayTree 在合入 worktree 里把「base→tree」的改动三方合并到 merged 上。有冲突时保留现场并返回冲突文件。
func (g *wfGitManager) replayTree(ctx context.Context, wtDir, merged, base, tree string) (conflicts []string, err error) {
	out, err := wfGitCmd(ctx, wtDir, wfMergeIdentity("commit-tree", "-p", base, "-m", "rcweb: 未提交的改动", tree)...)
	if err != nil {
		return nil, err
	}
	if err := g.resetWorktree(ctx, wtDir, merged); err != nil {
		return nil, err
	}
	if _, perr := wfGitCmd(ctx, wtDir, wfMergeIdentity("cherry-pick", "--no-commit", strings.TrimSpace(out))...); perr != nil {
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

// resetWorktree 把合入 worktree 还原成 sha 的样子（被忽略的依赖目录留着）。只用于引擎自己建的合入 worktree。
func (g *wfGitManager) resetWorktree(ctx context.Context, wtDir, sha string) error {
	if !strings.HasPrefix(filepath.Base(wtDir), wfMergeDirPrefix) {
		return fmt.Errorf("拒绝重置非合入 worktree: %s", wtDir)
	}
	if _, err := wfGitCmd(ctx, wtDir, "checkout", "-q", "-f", "--detach", sha); err != nil {
		return err
	}
	_, err := wfGitCmd(ctx, wtDir, "clean", "-fdq")
	return err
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
