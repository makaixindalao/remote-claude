package main

import (
	"bytes"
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
	// 连被忽略的文件一起清：上一次处理留下的产物换了忽略规则后可能混进这次的结果
	if err := g.resetWorktree(ctx, wtDir, baseSHA, "-x"); err != nil {
		return nil, err
	}
	_, merr := wfGitCmd(ctx, wtDir, wfMergeIdentity("merge", "--no-ff", "--no-commit", "--no-autostash", "--no-verify-signatures", other)...)
	return g.conflictsOr(ctx, wtDir, merr)
}

// squashInto 主线历史被改写过、不再包含任务的起点时用：只把任务的净改动（from→tree）套到主线上，
// 不带回已经被用户撤掉的提交。
func (g *wfGitManager) squashInto(ctx context.Context, wtDir, baseSHA, from, tree string) (conflicts []string, err error) {
	if err := g.resetWorktree(ctx, wtDir, baseSHA, "-x"); err != nil {
		return nil, err
	}
	return g.pick(ctx, wtDir, from, tree)
}

// pick 把「from→tree」的差异三方合并到 worktree 当前提交上，不提交。
func (g *wfGitManager) pick(ctx context.Context, wtDir, from, tree string) (conflicts []string, err error) {
	layer, err := g.commitTree(ctx, wtDir, tree, "rcweb: 待套用的改动", from)
	if err != nil {
		return nil, err
	}
	_, perr := wfGitCmd(ctx, wtDir, wfMergeIdentity("cherry-pick", "--no-commit", layer)...)
	return g.conflictsOr(ctx, wtDir, perr)
}

// conflictsOr 列出冲突文件；没有冲突时返回 git 命令自己的错误。
func (g *wfGitManager) conflictsOr(ctx context.Context, wtDir string, gitErr error) ([]string, error) {
	conflicts, err := g.unmergedFiles(ctx, wtDir)
	if err != nil {
		return nil, err
	}
	if len(conflicts) == 0 {
		return nil, gitErr
	}
	out, err := wfGitIO(ctx, wtDir, nil, nil, "ls-files", "-u", "-z")
	if err != nil {
		return nil, err
	}
	for p, e := range parseEntries(out, 1) {
		if e.mode == wfGitlinkMode {
			return nil, fmt.Errorf("子模块 %s 在两边指向不同的提交，请手动合并", p)
		}
	}
	return conflicts, nil
}

// worktreeTree 把合入 worktree 当前的内容写成一棵树，不动它的索引。
// tracked 为真时只算已跟踪的文件；否则也含未跟踪的（被忽略的除外，但 force 里的一定算）。
func (g *wfGitManager) worktreeTree(ctx context.Context, wtDir string, tracked bool, force ...string) (string, error) {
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
	mode := "-A"
	if tracked {
		mode = "-u"
	}
	if _, err := wfGitCmdEnv(ctx, wtDir, env, "add", mode); err != nil {
		return "", err
	}
	var in bytes.Buffer
	for _, p := range force {
		if st, _ := stateIn(wtDir, p); st != "" && st != diskDir {
			in.WriteString(p + "\x00")
		}
	}
	if in.Len() > 0 {
		if _, err := wfGitIO(ctx, wtDir, env, in.Bytes(), "update-index", "--add", "-z", "--stdin"); err != nil {
			return "", err
		}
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

// takeBinary path 是二进制冲突时保留被套用的那一方（用户的版本）并返回 true。
// 直接看冲突索引里的三方内容：文件被改名时，用户的版本已经被 git 挪到新路径下了。
func (g *wfGitManager) takeBinary(ctx context.Context, wtDir, path string) (bool, error) {
	out, err := wfGitIO(ctx, wtDir, nil, nil, "--literal-pathspecs", "ls-files", "-u", "-z", "--", path)
	if err != nil {
		return false, err
	}
	stages := map[string]string{}
	for _, line := range splitNul(out) {
		if f := strings.Fields(line); len(f) >= 3 {
			stages[f[2]] = f[1]
		}
	}
	binary := false
	for _, sha := range stages {
		blob, err := wfGitIO(ctx, wtDir, nil, nil, "cat-file", "blob", sha)
		if err != nil {
			return false, err
		}
		binary = binary || strings.Contains(blob[:min(len(blob), 8000)], "\x00")
	}
	if !binary {
		return false, nil
	}
	if stages["3"] == "" {
		_, err = wfGitCmd(ctx, wtDir, "--literal-pathspecs", "rm", "-q", "-f", "--", path)
		return true, err
	}
	if _, err = wfGitCmd(ctx, wtDir, "--literal-pathspecs", "checkout", "--theirs", "--", path); err != nil {
		return true, err
	}
	_, err = wfGitCmd(ctx, wtDir, "--literal-pathspecs", "add", "-f", "--", path)
	return true, err
}

// replayTree 在合入 worktree 里把「base→tree」的改动三方合并到 merged 上。有冲突时保留现场并返回冲突文件。
func (g *wfGitManager) replayTree(ctx context.Context, wtDir, merged, base, tree string) (conflicts []string, err error) {
	if err := g.resetWorktree(ctx, wtDir, merged); err != nil {
		return nil, err
	}
	return g.pick(ctx, wtDir, base, tree)
}

// resetWorktree 把合入 worktree 还原成 sha 的样子。被忽略的文件（依赖目录之类）默认留着，传 -x 一起清。
// 只用于引擎自己建的合入 worktree。
func (g *wfGitManager) resetWorktree(ctx context.Context, wtDir, sha string, clean ...string) error {
	if !strings.HasPrefix(filepath.Base(wtDir), wfMergeDirPrefix) {
		return fmt.Errorf("拒绝重置非合入 worktree: %s", wtDir)
	}
	if _, err := wfGitCmd(ctx, wtDir, wfMergeIdentity("checkout", "-q", "-f", "--detach", sha)...); err != nil {
		return err
	}
	_, err := wfGitCmd(ctx, wtDir, append([]string{"clean", "-ffdq"}, clean...)...)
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

// foreignWorktrees 检出了任务以外分支的工作区（真实路径）。它们在任务目录里出现，说明被用户接手了。
func (g *wfGitManager) foreignWorktrees(ctx context.Context, repoDir, taskShort string) (map[string]bool, error) {
	out, err := wfGitIO(ctx, repoDir, nil, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	own := "refs/heads/wf/" + wfSanitizeSlug(taskShort) + "/"
	res, cur := map[string]bool{}, ""
	for _, line := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			cur = evalCleanPath(p)
		} else if b, ok := strings.CutPrefix(line, "branch "); ok && !strings.HasPrefix(b, own) {
			res[cur] = true
		}
	}
	return res, nil
}

// wfMergeRef 已经合好但还没落地的结果。留着引用，重启或落地失败后可以直接接着用。
func wfMergeRef(taskShort string) string { return "refs/rcweb/merge/" + wfSanitizeSlug(taskShort) }

// rewritten 主线历史是否被改写过（amend、rebase、回退）：以前的主线提交 was 已经不在 base 的历史里。
func (g *wfGitManager) rewritten(ctx context.Context, dir, was, base string) bool {
	return was != "" && !g.isAncestor(ctx, dir, was, base)
}
