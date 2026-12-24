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

// wfMergeIdentity 引擎在合入 worktree 里跑 git 时用自己的身份，也不触发用户的钩子。
func wfMergeIdentity(args ...string) []string {
	return append([]string{"-c", "user.name=rcweb-workflow", "-c", "user.email=workflow@remote-claude.local", "-c", "core.hooksPath=" + os.DevNull}, args...)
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
	if _, err := wfGitCmd(ctx, repoDir, wfMergeIdentity("worktree", "add", "--detach", wtDir, sha)...); err != nil {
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

// mergeInto 在合入 worktree 里切到最新主线并并入 other，停在提交之前（提交由引擎用最终的文件树来造）。
// 有冲突时返回冲突文件。
func (g *wfGitManager) mergeInto(ctx context.Context, wtDir, baseSHA, other string) (conflicts []string, err error) {
	if err := g.resetWorktree(ctx, wtDir, baseSHA); err != nil {
		return nil, err
	}
	_, merr := wfGitCmd(ctx, wtDir, wfMergeIdentity("merge", "--no-ff", "--no-commit", "--no-autostash", "--no-verify-signatures", other)...)
	conflicts, err = g.unmergedFiles(ctx, wtDir)
	if err == nil && len(conflicts) == 0 {
		err = merr
	}
	return conflicts, err
}

// worktreeTree 把合入 worktree 当前的内容（含未跟踪，不含被忽略的）写成一棵树，不动它的索引。
func (g *wfGitManager) worktreeTree(ctx context.Context, wtDir string) (string, error) {
	index, err := g.gitPath(ctx, wtDir, "index")
	if err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp("", "rcweb-index-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if err := copyFile(index, filepath.Join(tmp, "index")); err != nil {
		return "", err
	}
	if _, err := wfGitCmdEnv(ctx, wtDir, env, "add", "-A"); err != nil {
		return "", err
	}
	out, err := wfGitCmdEnv(ctx, wtDir, env, "write-tree")
	return strings.TrimSpace(out), err
}

// takeVersion 用 tree 里的版本解决 path 的冲突；tree 里没有就删掉。
func (g *wfGitManager) takeVersion(ctx context.Context, wtDir, tree, path string) error {
	have, err := g.treeEntries(ctx, wtDir, tree, []string{path})
	if err != nil {
		return err
	}
	if _, ok := have[path]; !ok {
		_, err = wfGitCmd(ctx, wtDir, "--literal-pathspecs", "rm", "-q", "-f", "--ignore-unmatch", "--", path)
		return err
	}
	_, err = wfGitCmd(ctx, wtDir, "--literal-pathspecs", "checkout", tree, "--", path)
	return err
}

// isBinary path 在两棵树之间的差异是不是二进制（没法逐行合并）。
func (g *wfGitManager) isBinary(ctx context.Context, wtDir, a, b, path string) bool {
	out, _ := wfGitCmd(ctx, wtDir, "--literal-pathspecs", "diff", "--numstat", "--no-renames", a, b, "--", path)
	return strings.HasPrefix(out, "-\t-")
}

// replayTree 在合入 worktree 里把「base→tree」的改动三方合并到 merged 上。有冲突时保留现场并返回冲突文件。
func (g *wfGitManager) replayTree(ctx context.Context, wtDir, merged, base, tree string) (conflicts []string, err error) {
	layer, err := g.commitTree(ctx, wtDir, tree, "rcweb: 未提交的改动", base)
	if err != nil {
		return nil, err
	}
	if err := g.resetWorktree(ctx, wtDir, merged); err != nil {
		return nil, err
	}
	_, perr := wfGitCmd(ctx, wtDir, wfMergeIdentity("cherry-pick", "--no-commit", layer)...)
	conflicts, err = g.unmergedFiles(ctx, wtDir)
	if err == nil && len(conflicts) == 0 {
		err = perr
	}
	return conflicts, err
}

// resetWorktree 把合入 worktree 还原成 sha 的样子（被忽略的依赖目录留着）。只用于引擎自己建的合入 worktree。
func (g *wfGitManager) resetWorktree(ctx context.Context, wtDir, sha string) error {
	if !strings.HasPrefix(filepath.Base(wtDir), wfMergeDirPrefix) {
		return fmt.Errorf("拒绝重置非合入 worktree: %s", wtDir)
	}
	if _, err := wfGitCmd(ctx, wtDir, wfMergeIdentity("checkout", "-q", "-f", "--detach", sha)...); err != nil {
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

// dropMergedBranch 删掉已经合入的集成分支。它在合入期间又有新提交、或正被某个工作区检出时不删。
func (g *wfGitManager) dropMergedBranch(ctx context.Context, repoDir, branch, sha string) error {
	if dirs, err := g.checkouts(ctx, repoDir, branch); err != nil {
		return err
	} else if len(dirs) > 0 {
		return fmt.Errorf("集成分支 %s 正被 %s 检出，没有清理", branch, strings.Join(dirs, ", "))
	}
	if _, err := wfGitCmd(ctx, repoDir, "update-ref", "-d", "refs/heads/"+branch, sha); err != nil {
		return fmt.Errorf("集成分支 %s 在合入期间又有新提交，没有清理", branch)
	}
	return nil
}
