package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// 工作流 Git 与 Worktree 管理器：
//   - 所有 git commit / worktree / merge / update-ref 操作统一由 Go 引擎执行，角色只改代码；
//   - 两层分支：base_branch ← wf/<short>/main ← 单元独立 worktree（wf/<short>/u<seq>-<unit>-a<attempt>）；
//   - .rc-wf/ 排除规则写入公共 $(git rev-parse --git-common-dir)/info/exclude；
//   - 合并采用单元内反向合并 + git update-ref CAS 原子推进，严格锁定已审查 candidateSHA，绝不隐式 git add -A；
//   - 止损不跑破坏性 reset --hard，而是保留旧分支/worktree 并从 checkpoint 新建 attempt+1；
//   - 清理仅触及 wf/<short>/* 命名空间，绝不执行全局 git worktree prune，且不在 worktree remove 失败时暴力删目录。

var wfGitSafeNameRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// limitedBuffer 限制最大字节数，防止失控子进程输出耗尽内存
type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	if limit <= 0 {
		limit = 2 << 20
	}
	return &limitedBuffer{limit: limit}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	origLen := len(p)
	if b.buf.Len() < b.limit {
		rem := b.limit - b.buf.Len()
		if len(p) > rem {
			b.buf.Write(p[:rem])
			b.truncated = true
		} else {
			b.buf.Write(p)
		}
	} else {
		b.truncated = true
	}
	return origLen, nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.truncated {
		return b.buf.String() + "\n... [output truncated at buffer limit] ...\n"
	}
	return b.buf.String()
}

func configureProcGroupCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 3 * time.Second
}

type wfGitManager struct {
	excludeMu sync.Mutex
	mergeMu   sync.Mutex
	perRepo   map[string]*sync.Mutex
}

func newWfGitManager() *wfGitManager {
	return &wfGitManager{perRepo: map[string]*sync.Mutex{}}
}

func (g *wfGitManager) repoLock(repoDir string) *sync.Mutex {
	g.mergeMu.Lock()
	defer g.mergeMu.Unlock()
	m := g.perRepo[repoDir]
	if m == nil {
		m = &sync.Mutex{}
		g.perRepo[repoDir] = m
	}
	return m
}

func wfGitCmd(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = childEnv("GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	configureProcGroupCancel(cmd)
	out := newLimitedBuffer(4 << 20)
	errBuf := newLimitedBuffer(512 << 10)
	cmd.Stdout = out
	cmd.Stderr = errBuf
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return out.String(), fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return out.String(), nil
}

// ensureGitRepoWithCommit 建任务前置检查：必须是有效 git 仓库且至少有一次提交，且仓库根不逃逸 rcRoot（若有）。
func (g *wfGitManager) ensureGitRepoWithCommit(ctx context.Context, rcRoot, projectDir string) (repoRoot, branch, sha string, err error) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", "", "", errors.New("未安装 git，无法启动多角色工作流")
	}
	top, err := wfGitCmd(ctx, projectDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", "", errors.New("该项目不是 git 仓库，工作流需要 git 进行分支和 worktree 隔离")
	}
	repoRoot = strings.TrimSpace(top)
	if rcRoot != "" {
		absRoot, err1 := filepath.EvalSymlinks(rcRoot)
		absRepo, err2 := filepath.EvalSymlinks(repoRoot)
		if err1 == nil && err2 == nil {
			cleanRoot := filepath.Clean(absRoot)
			cleanRepo := filepath.Clean(absRepo)
			if cleanRepo != cleanRoot && !strings.HasPrefix(cleanRepo, cleanRoot+string(filepath.Separator)) {
				return "", "", "", fmt.Errorf("git 仓库根目录 %s 超出工作区根目录 %s", repoRoot, rcRoot)
			}
		}
	}
	shaOut, err := wfGitCmd(ctx, repoRoot, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", "", "", errors.New("该 git 仓库还没有任何提交，请先完成首次 commit 再创建工作流任务")
	}
	sha = strings.TrimSpace(shaOut)
	brOut, err := wfGitCmd(ctx, repoRoot, "symbolic-ref", "--short", "-q", "HEAD")
	if err == nil && strings.TrimSpace(brOut) != "" {
		branch = strings.TrimSpace(brOut)
	} else {
		branch = "HEAD"
	}
	return repoRoot, branch, sha, nil
}

// ensureCommonExclude 将 .rc-wf/ 幂等写入公共 git-common-dir/info/exclude，兼容 linked worktree。
func (g *wfGitManager) ensureCommonExclude(ctx context.Context, repoDir, pattern string) error {
	g.excludeMu.Lock()
	defer g.excludeMu.Unlock()
	out, err := wfGitCmd(ctx, repoDir, "rev-parse", "--git-common-dir")
	if err != nil {
		return err
	}
	commonDir := strings.TrimSpace(out)
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(repoDir, commonDir)
	}
	excludeFile := filepath.Join(commonDir, "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(excludeFile), 0o755); err != nil {
		return err
	}
	existing, _ := os.ReadFile(excludeFile)
	for _, line := range strings.Split(string(existing), "\n") {
		if strings.TrimSpace(line) == pattern {
			return nil
		}
	}
	f, err := os.OpenFile(excludeFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	prefix := ""
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		prefix = "\n"
	}
	_, err = f.WriteString(prefix + pattern + "\n")
	return err
}

func wfSanitizeSlug(s string) string {
	s = strings.Trim(wfGitSafeNameRe.ReplaceAllString(strings.ToLower(s), "-"), "-.")
	if s == "" {
		return "x"
	}
	if len(s) > 36 {
		s = s[:36]
	}
	return s
}

func (g *wfGitManager) worktreeBase(rcRoot, project, taskShort string) string {
	return filepath.Join(rcRoot, workflowTreesDir, wfSanitizeSlug(project), wfSanitizeSlug(taskShort))
}

// createIntegrationBranch 基于 baseSHA 创建任务总集成分支 wf/<short>/main（若已存在则返回当前 SHA）。
func (g *wfGitManager) createIntegrationBranch(ctx context.Context, repoDir, taskShort, baseSHA string) (branch, sha string, err error) {
	mu := g.repoLock(repoDir)
	mu.Lock()
	defer mu.Unlock()

	branch = fmt.Sprintf("wf/%s/main", wfSanitizeSlug(taskShort))
	if existing, err := wfGitCmd(ctx, repoDir, "rev-parse", "--verify", "-q", "refs/heads/"+branch); err == nil {
		return branch, strings.TrimSpace(existing), nil
	}
	if _, err := wfGitCmd(ctx, repoDir, "branch", branch, baseSHA); err != nil {
		return "", "", err
	}
	return branch, baseSHA, nil
}

// createAttemptWorktree 为执行单元的新 attempt 创建独立分支与 worktree（以 unitSeq + slug 防碰撞，复用前校验实际分支）。
func evalCleanPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(real)
	}
	return filepath.Clean(p)
}

func (g *wfGitManager) gitCommonDir(ctx context.Context, dir string) (string, error) {
	out, err := wfGitCmd(ctx, dir, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(out)
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return evalCleanPath(p), nil
}

// verifyWorktreeRepo 校验 wtDir 是属于 repoDir 同一仓库的真实工作树根目录。
func (g *wfGitManager) verifyWorktreeRepo(ctx context.Context, repoDir, wtDir string) error {
	if wtDir == "" || !isDir(wtDir) {
		return fmt.Errorf("worktree 目录不存在: %s", wtDir)
	}
	top, err := wfGitCmd(ctx, wtDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("校验 worktree 仓库身份失败 (%s): %w", wtDir, err)
	}
	if evalCleanPath(strings.TrimSpace(top)) != evalCleanPath(wtDir) {
		return fmt.Errorf("目录 %s 不是独立 worktree 根目录（toplevel=%s）", wtDir, strings.TrimSpace(top))
	}
	wtCommon, err := g.gitCommonDir(ctx, wtDir)
	if err != nil {
		return fmt.Errorf("读取 worktree git-common-dir 失败: %w", err)
	}
	repoCommon, err := g.gitCommonDir(ctx, repoDir)
	if err != nil {
		return fmt.Errorf("读取主仓库 git-common-dir 失败: %w", err)
	}
	if wtCommon != repoCommon {
		return fmt.Errorf("worktree %s 不属于目标仓库 %s", wtDir, repoDir)
	}
	return nil
}

// verifyWorktreeBranch 校验单元 worktree 属于目标仓库且当前正检出预期分支。
func (g *wfGitManager) verifyWorktreeBranch(ctx context.Context, repoDir, wtDir, expectedBranch string) error {
	if err := g.verifyWorktreeRepo(ctx, repoDir, wtDir); err != nil {
		return err
	}
	curBr, err := wfGitCmd(ctx, wtDir, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil {
		return fmt.Errorf("worktree %s 当前处于 detached HEAD 或分支状态异常（期望分支 %s）", wtDir, expectedBranch)
	}
	if strings.TrimSpace(curBr) != expectedBranch {
		return fmt.Errorf("worktree 目录 %s 分支不匹配（期望 %s，实际 %s），拒绝复用", wtDir, expectedBranch, strings.TrimSpace(curBr))
	}
	return nil
}

// parseDirtyStatusLines 解析 git status --porcelain 输出，忽略内部工作流元目录 .rc-wf/。
func parseDirtyStatusLines(out string) []string {
	var dirty []string
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		pathPart := ""
		if len(line) > 3 {
			pathPart = strings.TrimSpace(line[3:])
		}
		unquoted := strings.Trim(pathPart, `"`)
		// 忽略内部工作流元目录 .rc-wf/
		if !strings.Contains(pathPart, " -> ") && (unquoted == ".rc-wf" || strings.HasPrefix(unquoted, ".rc-wf/")) {
			continue
		}
		dirty = append(dirty, line)
	}
	return dirty
}

func formatDirtySummary(dirty []string, maxRunes int) string {
	items := make([]string, 0, len(dirty))
	for _, line := range dirty {
		s := strings.TrimSpace(line)
		s = strings.ReplaceAll(s, "\t", " ")
		if s != "" {
			items = append(items, s)
		}
	}
	joined := strings.Join(items, "; ")
	if maxRunes > 0 {
		runes := []rune(joined)
		if len(runes) > maxRunes {
			return string(runes[:maxRunes]) + fmt.Sprintf("… 等共 %d 项", len(items))
		}
	}
	return joined
}

func (g *wfGitManager) dirtyStatusLines(ctx context.Context, dir, untrackedMode string) ([]string, error) {
	out, err := wfGitCmd(ctx, dir, "-c", "core.quotePath=false", "status", "--porcelain", "--untracked-files="+untrackedMode)
	if err != nil {
		return nil, err
	}
	return parseDirtyStatusLines(out), nil
}

// worktreeDirtyLines 返回工作树内所有已追踪修改、暂存改动及未跟踪文件（仅忽略 .rc-wf/ 内部目录）。
func (g *wfGitManager) worktreeDirtyLines(ctx context.Context, wtDir string) ([]string, error) {
	return g.dirtyStatusLines(ctx, wtDir, "all")
}

// mainWorktreeDirtyLines 检查主工作区未提交改动与未跟踪项（折叠未跟踪目录、正常展示中文路径、忽略 .rc-wf/）。
func (g *wfGitManager) mainWorktreeDirtyLines(ctx context.Context, repoDir string) ([]string, error) {
	return g.dirtyStatusLines(ctx, repoDir, "normal")
}

// verifyTrackedAndHeadUnchanged 验证集成 worktree 的 HEAD、暂存区与已追踪文件未相对 lockedSHA 发生漂移。
func (g *wfGitManager) verifyTrackedAndHeadUnchanged(ctx context.Context, wtDir, lockedSHA string) error {
	head, err := g.headSHA(ctx, wtDir)
	if err != nil {
		return fmt.Errorf("读取集成 worktree HEAD 失败: %w", err)
	}
	if lockedSHA != "" && head != lockedSHA {
		return fmt.Errorf("集成 worktree HEAD 已漂移（锁定 %s，当前 %s）", shortSHA(lockedSHA), shortSHA(head))
	}
	unmerged, err := g.unmergedFiles(ctx, wtDir)
	if err != nil {
		return fmt.Errorf("检查集成 worktree 冲突状态失败: %w", err)
	}
	if len(unmerged) > 0 {
		return fmt.Errorf("集成 worktree 存在未合并索引项: %s", strings.Join(unmerged, ", "))
	}
	trackedDirty, err := wfGitCmd(ctx, wtDir, "diff", "--name-only", "HEAD")
	if err != nil {
		return fmt.Errorf("检查集成 worktree 已追踪改动失败: %w", err)
	}
	if strings.TrimSpace(trackedDirty) != "" {
		return fmt.Errorf("集成 worktree 已追踪文件被修改（%s），实际验证内容与锁定提交 %s 不一致", oneLine(trackedDirty, 160), shortSHA(lockedSHA))
	}
	stagedDirty, err := wfGitCmd(ctx, wtDir, "diff", "--cached", "--name-only")
	if err != nil {
		return fmt.Errorf("检查集成 worktree 暂存区失败: %w", err)
	}
	if strings.TrimSpace(stagedDirty) != "" {
		return fmt.Errorf("集成 worktree 暂存区被修改（%s），实际验证内容与锁定提交 %s 不一致", oneLine(stagedDirty, 160), shortSHA(lockedSHA))
	}
	return nil
}

func (g *wfGitManager) createAttemptWorktree(ctx context.Context, rcRoot, repoDir, project, taskShort, unitID string, unitSeq, attempt int, fromSHA string) (branch, wtDir string, err error) {
	mu := g.repoLock(repoDir)
	mu.Lock()
	defer mu.Unlock()

	uSlug := wfSanitizeSlug(unitID)
	tSlug := wfSanitizeSlug(taskShort)
	leaf := fmt.Sprintf("u%d-%s-a%d", unitSeq, uSlug, attempt)
	branch = fmt.Sprintf("wf/%s/%s", tSlug, leaf)
	wtDir = filepath.Join(g.worktreeBase(rcRoot, project, taskShort), leaf)
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o755); err != nil {
		return "", "", err
	}
	if isDir(wtDir) {
		if verr := g.verifyWorktreeBranch(ctx, repoDir, wtDir, branch); verr != nil {
			return "", "", verr
		}
		return branch, wtDir, nil
	}
	if _, err := wfGitCmd(ctx, repoDir, "worktree", "add", "-b", branch, wtDir, fromSHA); err != nil {
		return "", "", err
	}
	_ = g.ensureCommonExclude(ctx, repoDir, ".rc-wf/")
	return branch, wtDir, nil
}

// createIntegrationWorktree 为最终全量集成测试与架构师终验准备以 detached HEAD 锁定集成分支最新提交的独立 worktree。
// 绝不在复用已存在目录时无校验执行 reset --hard / clean -fd，避免破坏被人工切换的分支或现场改动。
func (g *wfGitManager) createIntegrationWorktree(ctx context.Context, rcRoot, repoDir, project, taskShort, integrationBranch string) (wtDir string, lockedSHA string, err error) {
	mu := g.repoLock(repoDir)
	mu.Lock()
	defer mu.Unlock()

	lockedSHA, err = g.refSHA(ctx, repoDir, integrationBranch)
	if err != nil {
		return "", "", fmt.Errorf("读取集成分支 %s 提交失败: %w", integrationBranch, err)
	}
	wtDir = filepath.Join(g.worktreeBase(rcRoot, project, taskShort), "_integration")
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o755); err != nil {
		return "", "", err
	}
	if isDir(wtDir) {
		if verr := g.verifyWorktreeRepo(ctx, repoDir, wtDir); verr != nil {
			return "", "", verr
		}
		if curBr, berr := wfGitCmd(ctx, wtDir, "symbolic-ref", "--short", "-q", "HEAD"); berr == nil {
			br := strings.TrimSpace(curBr)
			if br != "" && br != integrationBranch {
				return "", "", fmt.Errorf("集成 worktree %s 当前被切换到了其他分支 %s，拒绝自动重置", wtDir, br)
			}
		}
		dirty, derr := g.worktreeDirtyLines(ctx, wtDir)
		if derr != nil {
			return "", "", fmt.Errorf("检查集成 worktree 状态失败: %w", derr)
		}
		if len(dirty) > 0 {
			return "", "", fmt.Errorf("集成 worktree 存在未提交改动（%s），拒绝自动丢弃现场，请先人工检查或清理", formatDirtySummary(dirty, 160))
		}
		if _, err := wfGitCmd(ctx, wtDir, "checkout", "--detach", lockedSHA); err != nil {
			return "", "", fmt.Errorf("切换集成 worktree 到锁定提交 %s 失败: %w", shortSHA(lockedSHA), err)
		}
		return wtDir, lockedSHA, nil
	}
	if _, err := wfGitCmd(ctx, repoDir, "worktree", "add", "--detach", wtDir, lockedSHA); err != nil {
		return "", "", err
	}
	_ = g.ensureCommonExclude(ctx, repoDir, ".rc-wf/")
	return wtDir, lockedSHA, nil
}

func (g *wfGitManager) unmergedFiles(ctx context.Context, wtDir string) ([]string, error) {
	seen := map[string]bool{}
	var res []string
	addPath := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			res = append(res, p)
		}
	}
	lsOut, err := wfGitCmd(ctx, wtDir, "ls-files", "-u")
	if err != nil {
		return nil, fmt.Errorf("探测未合并索引项失败: %w", err)
	}
	for _, line := range strings.Split(lsOut, "\n") {
		if tab := strings.IndexByte(line, '\t'); tab >= 0 {
			addPath(line[tab+1:])
		}
	}
	diffOut, err := wfGitCmd(ctx, wtDir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, fmt.Errorf("探测冲突文件列表失败: %w", err)
	}
	for _, f := range strings.Split(diffOut, "\n") {
		addPath(f)
	}
	return res, nil
}

func (g *wfGitManager) hasMergeHead(ctx context.Context, wtDir string) (bool, error) {
	pOut, err := wfGitCmd(ctx, wtDir, "rev-parse", "--git-path", "MERGE_HEAD")
	if err != nil {
		return false, fmt.Errorf("探测 MERGE_HEAD 失败: %w", err)
	}
	p := strings.TrimSpace(pOut)
	if !filepath.IsAbs(p) {
		p = filepath.Join(wtDir, p)
	}
	_, statErr := os.Stat(p)
	if statErr == nil {
		return true, nil
	}
	if os.IsNotExist(statErr) {
		return false, nil
	}
	return false, statErr
}

func fileHasConflictMarkers(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 2<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "<<<<<<<") || strings.HasPrefix(line, ">>>>>>>") {
			return true
		}
	}
	return false
}

// stageAndCommitWorktree 由引擎统一暂存并提交 worktree 改动（自动排除 .rc-wf/），返回最新 HEAD SHA。
// 硬安全门禁：
// 1. 探测未合并索引或 MERGE_HEAD 失败时立即阻断；
// 2. 存在任何未合并索引项（含 modify/delete、二进制冲突）时一律拒绝 git add -A，必须先显式 git add / git rm 标记冲突已解决；
// 3. 暂存后提交前强制校验最终索引（git diff --cached --check + 冲突标记扫描），阻断已提前暂存的冲突标记入库。
func (g *wfGitManager) stageAndCommitWorktree(ctx context.Context, wtDir, message string, allowFinishMerge bool) (sha string, changed bool, err error) {
	unmerged, err := g.unmergedFiles(ctx, wtDir)
	if err != nil {
		return "", false, err
	}
	if len(unmerged) > 0 {
		return "", false, fmt.Errorf("worktree 仍存在未标记解决的合并冲突索引项（%s），请完整解决冲突并执行 git add / git rm 标记后再提交", strings.Join(unmerged, ", "))
	}
	merging, err := g.hasMergeHead(ctx, wtDir)
	if err != nil {
		return "", false, err
	}
	if merging && !allowFinishMerge {
		return "", false, errors.New("worktree 存在未完成的合并状态（MERGE_HEAD），当前阶段拒绝静默提交合并")
	}
	// 先校验工作区未暂存差异中的残留冲突标记
	if checkOut, checkErr := wfGitCmd(ctx, wtDir, "diff", "--check"); checkErr != nil && strings.Contains(checkOut, "conflict marker") {
		return "", false, fmt.Errorf("工作区残留合并冲突标记，拒绝提交: %s", oneLine(checkOut, 200))
	}

	_ = g.ensureCommonExclude(ctx, wtDir, ".rc-wf/")
	if _, err := wfGitCmd(ctx, wtDir, "add", "-A"); err != nil {
		return "", false, err
	}
	// 双重保险：确保 .rc-wf 永远不会被暂存提交
	_, _ = wfGitCmd(ctx, wtDir, "reset", "-q", "HEAD", "--", ".rc-wf")

	// 再次校验最终索引：绝不允许未合并项或任何已暂存冲突标记进入提交
	unmergedAfter, err := g.unmergedFiles(ctx, wtDir)
	if err != nil {
		return "", false, err
	}
	if len(unmergedAfter) > 0 {
		return "", false, fmt.Errorf("暂存后仍存在未合并冲突索引项（%s），拒绝提交", strings.Join(unmergedAfter, ", "))
	}
	if cachedOut, cachedErr := wfGitCmd(ctx, wtDir, "diff", "--cached", "--check"); cachedErr != nil && strings.Contains(cachedOut, "conflict marker") {
		return "", false, fmt.Errorf("暂存区残留合并冲突标记，拒绝提交: %s", oneLine(cachedOut, 200))
	}
	if stagedFilesOut, sErr := wfGitCmd(ctx, wtDir, "diff", "--cached", "--name-only", "--diff-filter=AM"); sErr == nil {
		var marked []string
		for _, rel := range strings.Split(strings.TrimSpace(stagedFilesOut), "\n") {
			rel = strings.TrimSpace(rel)
			if rel == "" {
				continue
			}
			if fileHasConflictMarkers(filepath.Join(wtDir, rel)) {
				marked = append(marked, rel)
			}
		}
		if len(marked) > 0 {
			return "", false, fmt.Errorf("暂存文件仍残留冲突标记（<<<<<<< / >>>>>>>），拒绝提交: %s", strings.Join(marked, ", "))
		}
	}

	dirtyAfterStage, err := g.worktreeDirtyLines(ctx, wtDir)
	if err != nil {
		return "", false, err
	}
	if len(dirtyAfterStage) == 0 && !merging {
		head, err := wfGitCmd(ctx, wtDir, "rev-parse", "HEAD")
		return strings.TrimSpace(head), false, err
	}
	if _, err := wfGitCmd(ctx, wtDir,
		"-c", "user.name=rcweb-workflow",
		"-c", "user.email=workflow@remote-claude.local",
		"commit", "--no-verify", "-m", message,
	); err != nil {
		return "", false, err
	}
	head, err := wfGitCmd(ctx, wtDir, "rev-parse", "HEAD")
	return strings.TrimSpace(head), true, err
}

func (g *wfGitManager) headSHA(ctx context.Context, dir string) (string, error) {
	out, err := wfGitCmd(ctx, dir, "rev-parse", "HEAD")
	return strings.TrimSpace(out), err
}

func (g *wfGitManager) refSHA(ctx context.Context, repoDir, branch string) (string, error) {
	out, err := wfGitCmd(ctx, repoDir, "rev-parse", "--verify", "refs/heads/"+branch)
	return strings.TrimSpace(out), err
}

// reverseMergeAndAdvance 反向合并 targetBranch 到单元 worktree，无冲突则 CAS 原子快进 targetBranch。
// 严格锁定已审查的 expectedCandidateSHA：
// - 禁止任何未提交改动（含已追踪、暂存及未跟踪新文件，排除 .rc-wf/）；
// - 无需反向合并时直接使用锁定候选 SHA 推进 ref，不重读动态 HEAD；
// - 需要反向合并时验证合并提交的双父提交严格等于 (curLocked, targetSHA)，杜绝外部终端并发提交漂移。
func (g *wfGitManager) reverseMergeAndAdvance(ctx context.Context, repoDir, wtDir, targetBranch, expectedCandidateSHA, unitLabel string) (newTargetSHA string, conflictFiles []string, err error) {
	mu := g.repoLock(repoDir)
	mu.Lock()
	defer mu.Unlock()

	// 1. 强拦截未解冲突与未完成 merge
	unmerged, err := g.unmergedFiles(ctx, wtDir)
	if err != nil {
		return "", nil, err
	}
	if len(unmerged) > 0 {
		return "", unmerged, nil
	}
	merging, err := g.hasMergeHead(ctx, wtDir)
	if err != nil {
		return "", nil, err
	}
	if merging {
		return "", []string{"MERGE_HEAD"}, errors.New("存在未完成的合并状态，请先解决冲突并完成测试审查")
	}
	// 2. 禁止审查后存在任何未提交改动或新增未跟踪文件（防止未审改动或人工新增文件被忽略/清理删除）
	dirty, derr := g.worktreeDirtyLines(ctx, wtDir)
	if derr != nil {
		return "", nil, derr
	}
	if len(dirty) > 0 {
		return "", nil, fmt.Errorf("审查后工作区存在未提交改动或新增文件（%s），请重新生成候选并审查后再合入", formatDirtySummary(dirty, 160))
	}
	// 3. 验证 HEAD 与已审查 candidateSHA 一致
	curHead, err := g.headSHA(ctx, wtDir)
	if err != nil {
		return "", nil, err
	}
	if expectedCandidateSHA != "" && curHead != expectedCandidateSHA {
		return "", nil, fmt.Errorf("工作区 HEAD（%s）与已审查候选提交（%s）不一致，拒绝合入", shortSHA(curHead), shortSHA(expectedCandidateSHA))
	}
	curLocked := curHead
	if expectedCandidateSHA != "" {
		curLocked = expectedCandidateSHA
	}

	for attempt := 0; attempt < 3; attempt++ {
		targetSHA, err := g.refSHA(ctx, repoDir, targetBranch)
		if err != nil {
			return "", nil, err
		}
		// 检查 targetSHA 是否已是锁定候选提交 curLocked 的祖先（绝不检查动态 HEAD）
		_, ancErr := wfGitCmd(ctx, wtDir, "merge-base", "--is-ancestor", targetSHA, curLocked)
		if ancErr != nil {
			// 需要反向合并前再次校验 worktree HEAD 未漂移且无脏改动
			headBeforeMerge, herr := g.headSHA(ctx, wtDir)
			if herr != nil {
				return "", nil, herr
			}
			if headBeforeMerge != curLocked {
				return "", nil, fmt.Errorf("反向合并前检测到工作区 HEAD 漂移（期望 %s，实际 %s），拒绝合入", shortSHA(curLocked), shortSHA(headBeforeMerge))
			}
			_, mergeErr := wfGitCmd(ctx, wtDir,
				"-c", "user.name=rcweb-workflow",
				"-c", "user.email=workflow@remote-claude.local",
				"merge", "--no-edit", "--no-ff", targetSHA,
				"-m", fmt.Sprintf("workflow: sync %s into %s", targetBranch, unitLabel),
			)
			if mergeErr != nil {
				conflicts, cerr := g.unmergedFiles(ctx, wtDir)
				if cerr == nil && len(conflicts) > 0 {
					return "", conflicts, nil
				}
				_, _ = wfGitCmd(ctx, wtDir, "merge", "--abort")
				return "", nil, mergeErr
			}
			mergedHead, herr := g.headSHA(ctx, wtDir)
			if herr != nil {
				return "", nil, herr
			}
			// 严格校验反向合并提交的双父提交正是 (curLocked, targetSHA)，防止外部并发提交夹带入库
			parentsOut, perr := wfGitCmd(ctx, wtDir, "rev-list", "--parents", "-n", "1", mergedHead)
			if perr != nil {
				return "", nil, perr
			}
			pf := strings.Fields(parentsOut)
			if len(pf) != 3 || pf[0] != mergedHead || pf[1] != curLocked || pf[2] != targetSHA {
				return "", nil, fmt.Errorf("反向合并后检测到异常父提交链（期望 %s + %s，实际 %s），拒绝推进集成分支", shortSHA(curLocked), shortSHA(targetSHA), oneLine(parentsOut, 120))
			}
			curLocked = mergedHead
		}
		if curLocked == targetSHA {
			return targetSHA, nil, nil
		}
		// CAS 原子推进 refs/heads/<targetBranch> 到锁定的 curLocked
		if _, err := wfGitCmd(ctx, repoDir, "update-ref", "refs/heads/"+targetBranch, curLocked, targetSHA); err != nil {
			continue
		}
		return curLocked, nil, nil
	}
	return "", nil, fmt.Errorf("推进集成分支 %s 时并发冲突超过重试上限", targetBranch)
}

// mergeIntegrationToBase 将锁定终验提交 expectedIntegrationSHA 合入 baseBranch。
// 安全守卫：仅当主工作区干净、正停在 baseBranch、HEAD 匹配 expectedBaseSHA 且集成分支头仍等于 expectedIntegrationSHA 时才合入。
func (g *wfGitManager) mergeIntegrationToBase(ctx context.Context, repoDir, baseBranch, expectedBaseSHA, integrationBranch, expectedIntegrationSHA string) (mergedSHA string, err error) {
	mu := g.repoLock(repoDir)
	mu.Lock()
	defer mu.Unlock()

	if baseBranch == "" || baseBranch == "HEAD" {
		return "", fmt.Errorf("主工作区当前处于 detached HEAD，请手动合并分支 %s", integrationBranch)
	}
	curBr, err := wfGitCmd(ctx, repoDir, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil || strings.TrimSpace(curBr) != baseBranch {
		return "", fmt.Errorf("主工作区当前不在 %s 分支（当前: %s），已安全保留集成分支 %s，请切回后手动合并", baseBranch, strings.TrimSpace(curBr), integrationBranch)
	}
	dirty, err := g.mainWorktreeDirtyLines(ctx, repoDir)
	if err != nil {
		return "", err
	}
	if len(dirty) > 0 {
		return "", fmt.Errorf("主工作区（%s）有未提交改动（%s），拒绝自动合并；集成分支 %s 已完整保留", repoDir, formatDirtySummary(dirty, 180), integrationBranch)
	}
	curSHA, err := g.headSHA(ctx, repoDir)
	if err != nil {
		return "", err
	}
	if expectedBaseSHA != "" && curSHA != expectedBaseSHA {
		return "", fmt.Errorf("主线分支 %s 已前进（预期 %s，当前 %s），请确认最新主线变更后再合并 %s", baseBranch, shortSHA(expectedBaseSHA), shortSHA(curSHA), integrationBranch)
	}
	intHead, err := g.refSHA(ctx, repoDir, integrationBranch)
	if err != nil {
		return "", fmt.Errorf("集成分支 %s 不存在: %w", integrationBranch, err)
	}
	if expectedIntegrationSHA != "" && intHead != expectedIntegrationSHA {
		return "", fmt.Errorf("集成分支 %s 已变化（终验锁定 %s，当前 %s），拒绝合入未终验提交", integrationBranch, shortSHA(expectedIntegrationSHA), shortSHA(intHead))
	}
	mergeTarget := intHead
	if expectedIntegrationSHA != "" {
		mergeTarget = expectedIntegrationSHA
	}
	// 优先 --ff-only，失败则 --no-ff（无冲突）
	if _, err := wfGitCmd(ctx, repoDir, "merge", "--ff-only", mergeTarget); err != nil {
		if _, err2 := wfGitCmd(ctx, repoDir,
			"-c", "user.name=rcweb-workflow",
			"-c", "user.email=workflow@remote-claude.local",
			"merge", "--no-ff", "--no-edit", mergeTarget,
			"-m", fmt.Sprintf("Merge workflow branch %s (%s) into %s", integrationBranch, shortSHA(mergeTarget), baseBranch),
		); err2 != nil {
			_, _ = wfGitCmd(ctx, repoDir, "merge", "--abort")
			return "", fmt.Errorf("合并到 %s 存在冲突（已自动中止保持主工作区干净），请手动合并分支 %s: %w", baseBranch, integrationBranch, err2)
		}
	}
	return g.headSHA(ctx, repoDir)
}

// exportFrozenSnapshot 用 git archive 流式解包将精确 candidateSHA 导出为只读快照目录供多方并行审查。
// 严格校验 destDir 落在 allowedParentDir 内部，且不还原软链以防多层软链逃逸。
func (g *wfGitManager) exportFrozenSnapshot(ctx context.Context, repoDir, sha, allowedParentDir, destDir string) error {
	cleanParent := filepath.Clean(allowedParentDir)
	cleanDest := filepath.Clean(destDir)
	if cleanParent == "" || !strings.HasPrefix(cleanDest, cleanParent+string(filepath.Separator)) {
		return fmt.Errorf("拒绝越界快照路径: %s", destDir)
	}
	if err := os.RemoveAll(cleanDest); err != nil {
		return err
	}
	if err := os.MkdirAll(cleanDest, 0o700); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "archive", "--format=tar", sha)
	cmd.Dir = repoDir
	cmd.Env = childEnv("GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	configureProcGroupCancel(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	errBuf := newLimitedBuffer(256 << 10)
	cmd.Stderr = errBuf
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动导出审查快照 %s 失败: %w", shortSHA(sha), err)
	}

	var extractErr error
	tr := tar.NewReader(stdout)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			extractErr = err
			break
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}
		rel := filepath.Clean(hdr.Name)
		if rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			continue
		}
		target := filepath.Join(cleanDest, rel)
		if !strings.HasPrefix(target, cleanDest+string(filepath.Separator)) && target != cleanDest {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				extractErr = err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				extractErr = err
				break
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o555|0o400)
			if err != nil {
				extractErr = err
				break
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				extractErr = copyErr
			} else if closeErr != nil {
				extractErr = closeErr
			}
		case tar.TypeSymlink, tar.TypeLink:
			// 审查只读快照跳过软硬链接，彻底杜绝链接链逃逸
			continue
		}
		if extractErr != nil {
			break
		}
	}
	if extractErr != nil {
		_, _ = io.Copy(io.Discard, stdout)
		_ = cmd.Wait()
		_ = os.RemoveAll(cleanDest)
		return extractErr
	}
	if err := cmd.Wait(); err != nil {
		_ = os.RemoveAll(cleanDest)
		return fmt.Errorf("导出审查快照 %s 失败: %s", shortSHA(sha), strings.TrimSpace(errBuf.String()))
	}
	return nil
}

// diffRangeText 生成 baseSHA..headSHA 的统一 diff（供审查员与报告存档，限制最大字节避免撑爆上下文）。
// paths 非空时只比较这些文件（按字面路径匹配）。截断必须落在字符边界：切断汉字会产生非法 UTF-8，
// Codex 会直接拒读整份提示词，而且同一候选每次都切在同一处，重试永远失败。
func (g *wfGitManager) diffRangeText(ctx context.Context, repoDir, baseSHA, headSHA string, maxBytes int, paths ...string) (stat, patch string, err error) {
	if maxBytes <= 0 {
		maxBytes = 256 << 10
	}
	diffArgs := func(flags ...string) []string {
		args := append([]string{"--literal-pathspecs", "diff"}, flags...)
		args = append(args, baseSHA+".."+headSHA)
		if len(paths) > 0 {
			args = append(append(args, "--"), paths...)
		}
		return args
	}
	stat, err = wfGitCmd(ctx, repoDir, diffArgs("--stat")...)
	if err != nil {
		return "", "", err
	}
	patch, err = wfGitCmd(ctx, repoDir, diffArgs("--no-color", "--no-ext-diff")...)
	if err != nil {
		return stat, "", err
	}
	if clipped, truncated := truncateHeadUTF8(patch, maxBytes); truncated {
		patch = clipped + "\n... [diff truncated for review prompt; use git diff / Read for full file] ...\n"
	}
	return stat, patch, nil
}

// wfMaxOwnDiffPaths 本单元自己改动的文件多于此数时不再按路径收窄（避免命令行过长）
const wfMaxOwnDiffPaths = 2000

// unitDiffText 生成单元审查用的 diff。单元解决合并冲突时会把集成分支最新内容合进自己的分支，
// 直接比较 baseSHA..headSHA 会混入其他单元已审过的大量代码，把本单元的改动挤出截断上限。
// 因此区间内若合入过集成分支，就只比较与集成分支仍有差异的文件（即本单元自己改动的文件）。
func (g *wfGitManager) unitDiffText(ctx context.Context, repoDir, integrationBranch, baseSHA, headSHA string, maxBytes int) (stat, patch string, err error) {
	merged, own := g.ownPathsAfterSync(ctx, repoDir, integrationBranch, baseSHA, headSHA)
	if len(own) == 0 {
		return g.diffRangeText(ctx, repoDir, baseSHA, headSHA, maxBytes)
	}
	stat, patch, err = g.diffRangeText(ctx, repoDir, baseSHA, headSHA, maxBytes, own...)
	if err != nil {
		return stat, patch, err
	}
	note := fmt.Sprintf("（期间合入过集成分支 %s；以下只列本单元自己改动的 %d 个文件，其他单元带入的改动已各自审查，不在本次范围）\n", shortSHA(merged), len(own))
	return note + stat, patch, nil
}

// ownPathsAfterSync 判断 baseSHA..headSHA 之间是否合入过集成分支；是则返回合入点与本单元自己改动的文件。
// 任何一步无法确定都返回空，由调用方退回完整 diff，绝不因收窄失败漏掉改动。
func (g *wfGitManager) ownPathsAfterSync(ctx context.Context, repoDir, integrationBranch, baseSHA, headSHA string) (merged string, own []string) {
	if integrationBranch == "" || baseSHA == "" || headSHA == "" {
		return "", nil
	}
	out, err := wfGitCmd(ctx, repoDir, "merge-base", integrationBranch, headSHA)
	merged = strings.TrimSpace(out)
	if err != nil || merged == "" || merged == headSHA {
		return "", nil
	}
	if common, err := wfGitCmd(ctx, repoDir, "merge-base", merged, baseSHA); err != nil || strings.TrimSpace(common) == merged {
		return "", nil
	}
	names, err := wfGitCmd(ctx, repoDir, "diff", "--name-only", "--no-renames", "-z", merged+".."+headSHA)
	if err != nil {
		return "", nil
	}
	for _, p := range strings.Split(names, "\x00") {
		if p != "" {
			own = append(own, p)
		}
	}
	if len(own) > wfMaxOwnDiffPaths {
		return "", nil
	}
	return merged, own
}

// cleanupTaskNamespace 仅清理本任务的 .rc-worktrees/<project>/<short> 与 wf/<short>/* 分支，
// 绝不调用全局 git worktree prune；若某个 worktree remove 失败，严禁暴力 os.RemoveAll 整个目录。
func (g *wfGitManager) cleanupTaskNamespace(ctx context.Context, rcRoot, repoDir, project, taskShort string) error {
	mu := g.repoLock(repoDir)
	mu.Lock()
	defer mu.Unlock()

	var errs []string
	base := g.worktreeBase(rcRoot, project, taskShort)
	allRemoved := true
	entries, err := os.ReadDir(base)
	if err == nil {
		for _, de := range entries {
			if !de.IsDir() {
				continue
			}
			wtPath := filepath.Join(base, de.Name())
			if _, rerr := wfGitCmd(ctx, repoDir, "worktree", "remove", "--force", wtPath); rerr != nil {
				allRemoved = false
				errs = append(errs, fmt.Sprintf("worktree %s: %v", de.Name(), rerr))
			}
		}
		if allRemoved {
			// 仅当全部 worktree 均经 git 安全注销后才删除空根目录
			if remErr := os.Remove(base); remErr != nil && !os.IsNotExist(remErr) {
				// 目录中可能只有残留的 .DS_Store 等，仅当没有子目录时再尝试清理
				if left, lerr := os.ReadDir(base); lerr == nil && len(left) == 0 {
					_ = os.Remove(base)
				}
			}
		}
	}
	// 只删 wf/<short>/* 命名空间下的分支（若分支仍被未删的 worktree 检出，git branch -D 会安全拒绝）
	prefix := fmt.Sprintf("refs/heads/wf/%s/", wfSanitizeSlug(taskShort))
	out, berr := wfGitCmd(ctx, repoDir, "for-each-ref", "--format=%(refname:short)", prefix)
	if berr == nil {
		for _, br := range strings.Split(strings.TrimSpace(out), "\n") {
			if br = strings.TrimSpace(br); br != "" {
				if _, derr := wfGitCmd(ctx, repoDir, "branch", "-D", br); derr != nil {
					errs = append(errs, fmt.Sprintf("branch %s: %v", br, derr))
				}
			}
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func randHexStr(n int) string {
	id := strings.ReplaceAll(uuid4(), "-", "")
	if n > len(id) {
		n = len(id)
	}
	return id[:n]
}

// runCommandSteps 在 worktree 内按序执行 setup 或 test 命令步骤（严格限制 cwd 在 worktree 内，带进程组强回收与输出上限）。
func runCommandSteps(ctx context.Context, wtDir string, steps []CommandStep) (passed bool, combinedLog string, failedStep string) {
	var buf strings.Builder
	absWT, err := filepath.Abs(wtDir)
	if err != nil {
		return false, "解析 worktree 路径失败: " + err.Error(), "init"
	}
	for i, step := range steps {
		if ctx.Err() != nil {
			return false, buf.String() + "[CANCELLED]\n", "cancelled"
		}
		label := step.Name
		if label == "" {
			label = fmt.Sprintf("step-%d: %s", i+1, strings.Join(step.Argv, " "))
		}
		if len(step.Argv) == 0 || strings.TrimSpace(step.Argv[0]) == "" {
			buf.WriteString(fmt.Sprintf("=== %s ===\n命令为空\n", label))
			return false, buf.String(), label
		}
		runDir := absWT
		if step.Cwd != "" {
			cleanRel := filepath.Clean(step.Cwd)
			if filepath.IsAbs(cleanRel) || strings.HasPrefix(cleanRel, "..") {
				buf.WriteString(fmt.Sprintf("=== %s ===\n拒绝越界 cwd: %s\n", label, step.Cwd))
				return false, buf.String(), label
			}
			runDir = filepath.Join(absWT, cleanRel)
		}
		timeout := time.Duration(step.TimeoutSeconds) * time.Second
		if timeout <= 0 {
			timeout = 300 * time.Second
		}
		stepCtx, cancel := context.WithTimeout(ctx, timeout)
		cmd := exec.CommandContext(stepCtx, step.Argv[0], step.Argv[1:]...)
		cmd.Dir = runDir
		cmd.Env = childEnv("CI=1", "IS_SANDBOX=1", "GIT_TERMINAL_PROMPT=0")
		configureProcGroupCancel(cmd)
		out := newLimitedBuffer(2 << 20)
		cmd.Stdout = out
		cmd.Stderr = out
		started := time.Now()
		runErr := cmd.Run()
		cancel()

		outStr := out.String()
		buf.WriteString(fmt.Sprintf("=== %s (cwd=%s, elapsed=%s) ===\n", label, step.Cwd, time.Since(started).Round(time.Millisecond)))
		buf.WriteString(outStr)
		if len(outStr) > 0 && outStr[len(outStr)-1] != '\n' {
			buf.WriteByte('\n')
		}
		if runErr != nil {
			if errors.Is(stepCtx.Err(), context.DeadlineExceeded) {
				buf.WriteString(fmt.Sprintf("[TIMEOUT after %s]\n", timeout))
			} else if ctx.Err() != nil {
				buf.WriteString("[CANCELLED]\n")
			} else {
				buf.WriteString(fmt.Sprintf("[EXIT ERROR: %v]\n", runErr))
			}
			return false, buf.String(), label
		}
	}
	return true, buf.String(), ""
}
