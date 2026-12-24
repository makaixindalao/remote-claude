package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// 落地：把合入结果推进到主线分支，并同步检出了主线的那个工作区。
//
// 用户可能正在这个工作区里编辑、切分支、提交，所以：
//  1. 占住工作区的 index.lock，期间切分支、提交、暂存都进不来；
//  2. 合入改到的每个文件都与主线版本比对原始字节和暂存区条目。不一样的就是未提交改动，
//     要先由调用方套到合入结果上（wfWipCarry）再来；
//  3. 用引用事务锁住主线分支和 HEAD，核对旧值；
//  4. 新内容先在工作区旁边备好，再整批换入（workflow_merge_swap.go），有一个对不上就全部撤回；
//  5. 最后替换索引、提交引用事务；提交失败也撤回。
// 进程被杀时没机会撤回：工作区里的文件要么是原来的，要么是合入后的。重试时已经和合入结果一致的文件直接跳过。

const (
	wfLandTimeout    = 5 * time.Minute // 落地不响应停止和重启，但不能无限占着仓库锁
	wfIndexLockOwner = "rcweb "
	wfGitlinkMode    = "160000"
	wfStagePrefix    = "land-"
)

var wfIndexLockWait = 10 * time.Second // 等用户正在跑的 git 命令结束

// errWfBaseMoved 主线或工作区在落地前变了，要按最新情况重来。
var errWfBaseMoved = errors.New("主线或主工作区在合入期间有变动")

// wfWip 主工作区里与本次合入重叠的未提交改动。三棵树都以 Base 为底，只在 Paths 上不同。
type wfWip struct {
	Base  string
	Paths []string
	Raw   string            // 工作区文件的原始字节，不经过任何过滤器；用于备份和核对有没有再被改过
	Work  string            // 工作区内容按 git 规则转换后的树，用于三方合并
	Index string            // 暂存区内容
	Ref   string            // 备份引用：树是工作区原样，第二父提交是暂存区，第一父提交是当时的主线
	Moved map[string]string // 被合入改了名的路径：新路径 -> 旧路径
}

// wfWipCarry 已经套到 Merged 上的未提交改动。Work、Index 分别是落地后工作区和暂存区该有的树。
type wfWipCarry struct {
	Wip                 *wfWip
	Merged, Work, Index string
	facts               []string // 用上之后写进合入说明
}

// wfWipOverlapError 未提交改动与合入改到了同一批文件，要先套到合入结果上再落地。
type wfWipOverlapError struct{ Wip *wfWip }

func (e *wfWipOverlapError) Error() string {
	return "主工作区的未提交改动与合入内容重叠: " + strings.Join(e.Wip.Paths, ", ")
}

// wfLanded 落地结果。CarryUsed 表示用上了 carry；Note 是要告诉用户的话。
type wfLanded struct {
	CarryUsed bool
	Note      string
}

// wfGitIO 跑一条 git 命令，可以喂标准输入，输出不截断。落地要处理的路径可能很多，不能放在参数里。
func wfGitIO(ctx context.Context, dir string, env []string, stdin []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = childEnv(append([]string{"GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}, env...)...)
	configureProcGroupCancel(cmd)
	cmd.Stdin = bytes.NewReader(stdin)
	var out bytes.Buffer
	errBuf := newLimitedBuffer(512 << 10)
	cmd.Stdout, cmd.Stderr = &out, errBuf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %s", args[0], firstNonEmpty(strings.TrimSpace(errBuf.String()), err.Error()))
	}
	return out.String(), nil
}

func (g *wfGitManager) gitPath(ctx context.Context, dir, name string) (string, error) {
	out, err := wfGitCmd(ctx, dir, "rev-parse", "--git-path", name)
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(out)
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	// 目录统一成真实路径：同一个仓库经软链访问时，锁和索引也要认得出是同一个
	return filepath.Join(evalCleanPath(filepath.Dir(p)), filepath.Base(p)), nil
}

// checkouts 检出了 branch 的全部工作区。
func (g *wfGitManager) checkouts(ctx context.Context, repoDir, branch string) ([]string, error) {
	out, err := wfGitIO(ctx, repoDir, nil, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var res []string
	cur := ""
	for _, line := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			cur = p
		} else if line == "branch refs/heads/"+branch && isDir(cur) {
			res = append(res, cur)
		}
	}
	return res, nil
}

// baseBusy 主线正被某个工作区 rebase（此时显示为 detached），或检出它的工作区 dir 有没做完的操作时返回说明。
// dir 为空表示主线没被检出，别的分支上的操作不影响推进主线。
func (g *wfGitManager) baseBusy(ctx context.Context, repoDir, dir, baseBranch string) (string, error) {
	common, err := g.gitCommonDir(ctx, repoDir)
	if err != nil {
		return "", err
	}
	gitDirs := []string{common}
	linked, err := os.ReadDir(filepath.Join(common, "worktrees"))
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	for _, de := range linked {
		gitDirs = append(gitDirs, filepath.Join(common, "worktrees", de.Name()))
	}
	for _, d := range gitDirs {
		for _, op := range []string{"rebase-merge", "rebase-apply"} {
			if b, _ := os.ReadFile(filepath.Join(d, op, "head-name")); strings.TrimSpace(string(b)) == "refs/heads/"+baseBranch {
				return "正在 rebase " + baseBranch, nil
			}
		}
	}
	if dir == "" {
		return "", nil
	}
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"} {
		p, err := g.gitPath(ctx, dir, name)
		if err != nil {
			return "", err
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

// lockIndex 占住 dir 的 index.lock。rcweb 落地中途被杀留下的锁直接清掉，别人的锁只等不删。
func (g *wfGitManager) lockIndex(ctx context.Context, dir string) (index string, unlock func(), err error) {
	if index, err = g.gitPath(ctx, dir, "index"); err != nil {
		return "", nil, err
	}
	lock := index + ".lock"
	deadline := time.Now().Add(wfIndexLockWait)
	for {
		if err := g.dropStaleLock(lock); err != nil {
			return "", nil, err
		}
		err := g.takeLock(lock)
		if err == nil {
			return index, func() { g.releaseLock(lock) }, nil
		}
		if !os.IsExist(err) {
			return "", nil, err
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return "", nil, fmt.Errorf("工作区 %s 有别的 git 操作一直没结束（%s 存在），请等它完成再合入", dir, lock)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (g *wfGitManager) takeLock(lock string) error {
	g.mergeMu.Lock()
	defer g.mergeMu.Unlock()
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(f, "%s%d\n", wfIndexLockOwner, os.Getpid())
	g.heldLocks[lock] = true
	return f.Close()
}

func (g *wfGitManager) releaseLock(lock string) {
	g.mergeMu.Lock()
	defer g.mergeMu.Unlock()
	_ = os.Remove(lock)
	delete(g.heldLocks, lock)
}

// dropStaleLock 锁是 rcweb 建的、但建它的进程已经不在（或进程号就是自己却没在占用）时删掉。
func (g *wfGitManager) dropStaleLock(lock string) error {
	g.mergeMu.Lock()
	defer g.mergeMu.Unlock()
	b, _ := os.ReadFile(lock)
	rest, ok := bytes.CutPrefix(b, []byte(wfIndexLockOwner))
	pid, err := strconv.Atoi(strings.TrimSpace(string(rest)))
	if !ok || err != nil || g.heldLocks[lock] || (pid != os.Getpid() && ownAlive(pid)) {
		return nil
	}
	if err := os.Remove(lock); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("清理上次中断留下的 %s 失败: %w", lock, err)
	}
	return nil
}

// clearStaleLocks 清掉上次落地被杀时留在主工作区和主线检出处的索引锁。
func (g *wfGitManager) clearStaleLocks(ctx context.Context, repoDir, baseBranch string) {
	dirs, _ := g.checkouts(ctx, repoDir, baseBranch)
	for _, d := range append(dirs, repoDir) {
		if index, err := g.gitPath(ctx, d, "index"); err == nil {
			_ = g.dropStaleLock(index + ".lock")
		}
	}
}

// wfRefTx 一次准备好但还没提交的引用更新；期间分支和 HEAD 被锁住，别处改不了。
type wfRefTx struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Reader
	stderr *limitedBuffer
}

func (tx *wfRefTx) say(line, want string) error {
	_, err := io.WriteString(tx.in, line+"\n")
	var got string
	if err == nil {
		got, err = tx.out.ReadString('\n')
	}
	if err == nil && strings.TrimSpace(got) == want {
		return nil
	}
	tx.close()
	return fmt.Errorf("git update-ref: %s", firstNonEmpty(strings.TrimSpace(tx.stderr.String()), strings.TrimSpace(got), fmt.Sprint(err)))
}

// close 没提交就关闭等于放弃，git 会自己解锁。
func (tx *wfRefTx) close() {
	_ = tx.in.Close()
	_ = tx.cmd.Wait()
}

func (g *wfGitManager) prepareRef(ctx context.Context, dir, ref, to, from, msg string) (*wfRefTx, error) {
	cmd := exec.CommandContext(ctx, "git", "update-ref", "-m", msg, "--stdin")
	cmd.Dir = dir
	cmd.Env = childEnv("GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	// 超时用 SIGTERM：git 收到会删掉自己的锁文件，SIGKILL 不会
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	tx := &wfRefTx{cmd: cmd, in: in, out: bufio.NewReader(out), stderr: newLimitedBuffer(64 << 10)}
	cmd.Stderr = tx.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if err := tx.say("start", "start: ok"); err != nil {
		return nil, err
	}
	return tx, tx.say(fmt.Sprintf("update %s %s %s\nprepare", ref, to, from), "prepare: ok")
}

// wfTreeEntry 一个文件在树或索引里的条目；零值表示不存在。
type wfTreeEntry struct{ mode, sha string }

type wfEntries map[string]wfTreeEntry

func parseEntries(out string, shaField int) wfEntries {
	res := wfEntries{}
	for _, line := range splitNul(out) {
		meta, path, ok := strings.Cut(line, "\t")
		f := strings.Fields(meta)
		if ok && len(f) > shaField {
			res[path] = wfTreeEntry{mode: f[0], sha: f[shaField]}
		}
	}
	return res
}

// treeEntries 树里 paths 的条目（不存在的不在结果里）。
func (g *wfGitManager) treeEntries(ctx context.Context, dir, tree string, paths []string) (wfEntries, error) {
	out, err := wfGitIO(ctx, dir, nil, nil, "ls-tree", "-r", "-z", "--full-tree", tree)
	if err != nil {
		return nil, err
	}
	all, res := parseEntries(out, 2), wfEntries{}
	for _, p := range paths {
		if e, ok := all[p]; ok {
			res[p] = e
		}
	}
	return res, nil
}

// setEntries 在 env 指定的索引里把 paths 改成 want（缺的删掉）。
func (g *wfGitManager) setEntries(ctx context.Context, dir string, env []string, paths []string, want wfEntries) error {
	var rm, add bytes.Buffer
	for _, p := range paths {
		if e := want[p]; e.sha != "" {
			fmt.Fprintf(&add, "%s %s\t%s\x00", e.mode, e.sha, p)
		} else {
			fmt.Fprintf(&rm, "0 %s\t%s\x00", strings.Repeat("0", 40), p)
		}
	}
	_, err := wfGitIO(ctx, dir, env, append(rm.Bytes(), add.Bytes()...), "update-index", "-z", "--index-info")
	return err
}

// treeWith 返回「base 树，但 paths 换成 want」的树。
func (g *wfGitManager) treeWith(ctx context.Context, dir, base string, paths []string, want wfEntries) (string, error) {
	return g.withIndex(ctx, dir, base, func(env []string) error {
		return g.setEntries(ctx, dir, env, paths, want)
	})
}

// withIndex 用内容为 base 的临时索引执行 fn，返回之后的树。
func (g *wfGitManager) withIndex(ctx context.Context, dir, base string, fn func(env []string) error) (string, error) {
	tmp, err := os.MkdirTemp("", "rcweb-index-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := wfGitCmdEnv(ctx, dir, env, "read-tree", base); err != nil {
		return "", err
	}
	if err := fn(env); err != nil {
		return "", err
	}
	out, err := wfGitCmdEnv(ctx, dir, env, "write-tree")
	return strings.TrimSpace(out), err
}

// materialize 把 tree 里的 paths 按检出规则（换行转换、smudge、软链、可执行位）写到 dest 下，树里没有的跳过。
// 在空工作区里跑，这样用的是 tree 自己的 .gitattributes，不是工作区里那份。
func (g *wfGitManager) materialize(ctx context.Context, dir, tree string, paths []string, dest string) error {
	have, err := g.treeEntries(ctx, dir, tree, paths)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil || len(have) == 0 {
		return err
	}
	gitDir, err := wfGitCmd(ctx, dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	empty, err := os.MkdirTemp("", "rcweb-empty-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(empty)
	_, err = g.withIndex(ctx, dir, tree, func(env []string) error {
		var in bytes.Buffer
		for _, p := range paths {
			if e, ok := have[p]; ok && e.mode != wfGitlinkMode {
				in.WriteString(p + "\x00")
			}
		}
		env = append(env, "GIT_DIR="+strings.TrimSpace(gitDir), "GIT_WORK_TREE="+empty)
		_, err := wfGitIO(ctx, empty, env, in.Bytes(), "checkout-index", "-f", "-z", "--stdin", "--prefix="+dest+string(filepath.Separator))
		return err
	})
	return err
}

// rawEntries paths 在磁盘上的原始内容，写入对象库，不经过过滤器。
func (g *wfGitManager) rawEntries(ctx context.Context, dir string, paths []string) (wfEntries, error) {
	res := wfEntries{}
	for _, p := range paths {
		full := filepath.Join(dir, p)
		st, err := stateIn(dir, p)
		if err != nil {
			return nil, err
		}
		var e wfTreeEntry
		switch {
		case st == "":
			continue
		case strings.HasPrefix(string(st), "l:"):
			out, err := wfGitIO(ctx, dir, nil, []byte(strings.TrimPrefix(string(st), "l:")), "hash-object", "-w", "--stdin")
			if err != nil {
				return nil, err
			}
			e = wfTreeEntry{"120000", strings.TrimSpace(out)}
		case strings.HasPrefix(string(st), "f:"), strings.HasPrefix(string(st), "x:"):
			out, err := wfGitCmd(ctx, dir, "hash-object", "-w", "--no-filters", "--", full)
			if err != nil {
				return nil, err
			}
			e = wfTreeEntry{"100644", strings.TrimSpace(out)}
			if st[0] == 'x' {
				e.mode = "100755"
			}
		default:
			return nil, fmt.Errorf("%s 不是普通文件，引擎没法保留它的改动，请先提交或移走再合入", p)
		}
		res[p] = e
	}
	return res, nil
}

// wfLandPlan 落地涉及的全部路径，以及它们在主线、合入结果、暂存区和磁盘上的样子。
type wfLandPlan struct {
	paths               []string // 合入改到的路径，不含子模块
	links               []string // 改到的子模块，只更新索引
	base, merged, index wfEntries
	disk                map[string]diskState
	late                map[string]bool   // 要等别的路径删掉以后才放得下
	wip                 []string          // 有未提交改动的路径
	moved               map[string]string // 其中被合入改了名的：新路径 -> 旧路径
}

// planLanding 比对每个要改的路径。与主线版本一致（只差换行也算）或已经是合入后内容的不用管，其余都是未提交改动。
// 引擎没法稳妥处理的情况直接说明原因。
func (g *wfGitManager) planLanding(ctx context.Context, dir, base, merged string) (*wfLandPlan, error) {
	pl := &wfLandPlan{base: wfEntries{}, merged: wfEntries{}, index: wfEntries{}, disk: map[string]diskState{}, late: map[string]bool{}, moved: map[string]string{}}
	out, err := wfGitIO(ctx, dir, nil, nil, "diff-tree", "-r", "-z", "--raw", "--no-renames", "--no-abbrev", base, merged)
	if err != nil {
		return nil, err
	}
	for f := splitNul(out); len(f) >= 2; f = f[2:] {
		m, p := strings.Fields(strings.TrimPrefix(f[0], ":")), f[1]
		if len(m) < 5 {
			return nil, fmt.Errorf("解析合入改动失败: %q", f[0])
		}
		if m[4] != "A" {
			pl.base[p] = wfTreeEntry{m[0], m[2]}
		}
		if m[4] != "D" {
			pl.merged[p] = wfTreeEntry{m[1], m[3]}
		}
		if m[4] == "T" && (m[0] == wfGitlinkMode || m[1] == wfGitlinkMode) {
			return nil, fmt.Errorf("合入把 %s 在子模块和普通文件之间互换，请手动合并", p)
		}
		if m[0] == wfGitlinkMode || m[1] == wfGitlinkMode {
			pl.links = append(pl.links, p)
		} else {
			pl.paths = append(pl.paths, p)
		}
	}
	allIndex, err := g.readIndex(ctx, dir, base)
	if err != nil {
		return nil, err
	}
	for _, p := range append(append([]string(nil), pl.paths...), pl.links...) {
		if e, ok := allIndex[p]; ok {
			pl.index[p] = e
		}
	}
	for _, p := range pl.links {
		if e := pl.index[p]; e != pl.base[p] && e != pl.merged[p] {
			return nil, fmt.Errorf("子模块 %s 有没提交的变更，请先提交再合入", p)
		}
	}

	tmp, err := os.MkdirTemp("", "rcweb-land-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err := g.materialize(ctx, dir, base, pl.paths, filepath.Join(tmp, "base")); err != nil {
		return nil, err
	}
	if err := g.materialize(ctx, dir, merged, pl.paths, filepath.Join(tmp, "merged")); err != nil {
		return nil, err
	}
	dirty := map[string]bool{}
	for _, p := range pl.paths {
		if pl.disk[p], err = stateIn(dir, p); err != nil {
			return nil, err
		}
		if pl.merged[p].sha == "" && (pl.disk[p] == diskDir || pl.index[p].sha == "") {
			// 合入后没有这个文件，而磁盘上是个目录，或用户已经 git rm --cached 只留了本地副本：都不归这个路径管
			pl.disk[p] = ""
		}
		same := map[string]bool{}
		for side, entry := range map[string]wfTreeEntry{"base": pl.base[p], "merged": pl.merged[p]} {
			if same[side], err = g.sameAsTree(ctx, dir, p, pl.disk[p], filepath.Join(tmp, side, p), entry); err != nil {
				return nil, err
			}
		}
		// 干净：两层都是主线版本，或都已经是合入后的内容。暂存区还是主线版本而磁盘已是合入后内容，
		// 是用户做了同样的修改，或上次换到一半被杀，结果也都是合入后的内容
		clean := pl.index[p] == pl.base[p] && (same["base"] || same["merged"]) || pl.index[p] == pl.merged[p] && same["merged"]
		dirty[p] = !clean
	}
	if err := g.checkShapes(ctx, dir, pl, allIndex, dirty); err != nil {
		return nil, err
	}
	for _, p := range pl.paths {
		if dirty[p] {
			pl.wip = append(pl.wip, p)
		}
	}
	if len(pl.wip) == 0 {
		return pl, nil
	}
	// 用户改动会跟着改名走到新路径，新路径也按未提交改动处理
	out, err = wfGitIO(ctx, dir, nil, nil, "diff-tree", "-r", "-z", "--name-status", "-M", "--diff-filter=R", base, merged)
	if err != nil {
		return nil, err
	}
	for f := splitNul(out); len(f) >= 3; f = f[3:] {
		if !dirty[f[1]] {
			continue
		}
		pl.moved[f[2]] = f[1]
		if !dirty[f[2]] {
			dirty[f[2]] = true
			pl.wip = append(pl.wip, f[2])
		}
	}
	sort.Strings(pl.wip)
	for _, p := range pl.wip {
		if pl.late[p] {
			return nil, fmt.Errorf("有未提交改动的 %s 在合入里换了类型或只改了大小写，请先提交或移走再合入", p)
		}
		for _, c := range pl.paths {
			if strings.HasPrefix(c, p+"/") || strings.HasPrefix(p, c+"/") {
				return nil, fmt.Errorf("有未提交改动的 %s 在合入里从文件变成了目录（或相反），请先提交或移走再合入", p)
			}
		}
	}
	return pl, nil
}

// sameAsTree 磁盘上的 p 是不是 entry 检出后的样子（ref 是按检出规则备好的同一份）。
// 字节不同但只差换行时听 git 的：按 .gitattributes 转换后与 entry 一致才算相同。
func (g *wfGitManager) sameAsTree(ctx context.Context, dir, p string, disk diskState, ref string, entry wfTreeEntry) (bool, error) {
	st, err := plannedState(ref, entry)
	if err != nil || st == disk {
		return err == nil, err
	}
	if st == "" || disk == "" || st[:2] != disk[:2] || st[0] == 'l' || !sameButEOL(ref, filepath.Join(dir, p)) {
		return false, nil
	}
	out, err := wfGitCmd(ctx, dir, "hash-object", "--path="+p, "--", filepath.Join(dir, p))
	return strings.TrimSpace(out) == entry.sha, err
}

// plannedState 备好的文件的状态。树里没有就是不存在，不看磁盘：那里可能是同名目录，或只差大小写的另一个文件。
func plannedState(full string, entry wfTreeEntry) (diskState, error) {
	if entry.sha == "" {
		return "", nil
	}
	return readDiskState(full)
}

// readIndex 暂存区全部条目。git add -N 的条目没有内容，按没暂存算。
func (g *wfGitManager) readIndex(ctx context.Context, dir, base string) (wfEntries, error) {
	out, err := wfGitIO(ctx, dir, nil, nil, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	res := parseEntries(out, 1)
	if out, err = wfGitIO(ctx, dir, nil, nil, "diff-files", "--name-only", "-z", "--diff-filter=A"); err != nil {
		return nil, err
	}
	for _, p := range splitNul(out) {
		delete(res, p)
	}
	return res, nil
}

// checkShapes 处理路径之间的占位关系：目录变文件、文件变目录、只改大小写。
func (g *wfGitManager) checkShapes(ctx context.Context, dir string, pl *wfLandPlan, allIndex wfEntries, dirty map[string]bool) error {
	leaving := map[string]bool{} // 合入后不再存在、且没有未提交改动的路径
	folded := map[string]string{}
	for _, p := range pl.paths {
		if pl.merged[p].sha == "" && !dirty[p] {
			leaving[p] = true
			folded[strings.ToLower(p)] = p
		}
	}
	for _, p := range pl.paths {
		if pl.merged[p].sha == "" {
			continue
		}
		for d := filepath.Dir(p); d != "."; d = filepath.Dir(d) {
			if st, _ := readDiskState(filepath.Join(dir, d)); st != "" && st != diskDir {
				if !leaving[diskRel(dir, d)] {
					return fmt.Errorf("主工作区的文件 %s 占用了合入要新建的目录，请先提交或移走再合入", d)
				}
				pl.late[p] = true
			}
		}
		if pl.disk[p] == "" || pl.base[p].sha != "" && pl.disk[p] != diskDir {
			continue
		}
		if pl.disk[p] == diskDir {
			if pl.base[p].sha != "" {
				return fmt.Errorf("%s 在主工作区里被换成了目录，不是普通文件，请先提交或移走再合入", p)
			}
			out, err := wfGitIO(ctx, dir, nil, nil, "--literal-pathspecs", "ls-files", "--cached", "--others", "-z", "--", diskRel(dir, p))
			if err != nil {
				return err
			}
			for _, own := range splitNul(out) {
				if !leaving[own] {
					return fmt.Errorf("合入要把目录 %s 换成文件，但里面有没提交的内容（%s），请先移走再合入", p, own)
				}
			}
			pl.disk[p], pl.late[p], dirty[p] = "", true, false
			continue
		}
		if alias := diskRel(dir, p); alias != p {
			if folded[strings.ToLower(p)] != alias {
				return fmt.Errorf("主工作区的 %s 和合入要新增的 %s 只差大小写，在这块磁盘上是同一个文件，请先提交或移走再合入", alias, p)
			}
			// 只改大小写的改名：旧名删掉后再建新名。磁盘上这份是旧名的，暂存区有没有改动另算
			pl.disk[p], pl.late[p], dirty[p] = "", true, pl.index[p] != pl.base[p] && pl.index[p] != pl.merged[p]
		}
	}
	// 合入后的索引里不能既有 d 又有 d/x：用户暂存的新文件可能正好占位
	after := map[string]bool{}
	for p := range allIndex {
		after[p] = true
	}
	for _, p := range append(append([]string(nil), pl.paths...), pl.links...) {
		after[p] = pl.merged[p].sha != ""
	}
	for p, ok := range after {
		if !ok {
			continue
		}
		for d := filepath.Dir(p); d != "."; d = filepath.Dir(d) {
			if after[d] {
				return fmt.Errorf("暂存区里的文件和合入内容占位冲突（%s 与 %s），请先提交或取消暂存再合入", d, p)
			}
		}
	}
	return nil
}

// diskRel p 在磁盘上真实的相对路径。不区分大小写的磁盘上，每一级都可能和访问用的名字不同。
func diskRel(dir, p string) string {
	real := ""
	for _, name := range strings.Split(p, "/") {
		entries, _ := os.ReadDir(filepath.Join(dir, real))
		found := name
		for _, de := range entries {
			if de.Name() == name {
				found = name
				break
			}
			if strings.EqualFold(de.Name(), name) {
				found = de.Name()
			}
		}
		real = filepath.Join(real, found)
	}
	return real
}

// snapshotWip 记录并备份未提交改动。只写对象库和 refs/rcweb/wip/，不动工作区和暂存区。
func (g *wfGitManager) snapshotWip(ctx context.Context, dir, base, taskShort string, pl *wfLandPlan) (*wfWip, error) {
	raw, err := g.rawEntries(ctx, dir, pl.wip)
	if err != nil {
		return nil, err
	}
	w := &wfWip{Base: base, Paths: pl.wip, Moved: pl.moved}
	if w.Raw, err = g.treeWith(ctx, dir, base, pl.wip, raw); err != nil {
		return nil, err
	}
	if w.Index, err = g.treeWith(ctx, dir, base, pl.wip, pl.index); err != nil {
		return nil, err
	}
	if w.Work, err = g.normalizedTree(ctx, dir, base, pl.wip, raw); err != nil {
		return nil, err
	}
	idxCommit, err := g.commitTree(ctx, dir, w.Index, "rcweb: 合入前的暂存区", base)
	if err != nil {
		return nil, err
	}
	commit, err := g.commitTree(ctx, dir, w.Raw, "rcweb: 合入前未提交的改动", base, idxCommit)
	if err != nil {
		return nil, err
	}
	// 引用名由基线和内容决定：同一份不重复占引用，不同的不会互相覆盖
	w.Ref = fmt.Sprintf("refs/rcweb/wip/%s/%s-%s-%s", wfSanitizeSlug(taskShort), shortSHA(base), w.Raw[:12], w.Index[:12])
	if _, err := wfGitCmd(ctx, dir, "update-ref", w.Ref, commit); err != nil {
		return nil, err
	}
	return w, nil
}

// normalizedTree 工作区内容按 git add 的规则转换后的树。转换会丢内容的文件（clean 过滤器）
// 没法经三方合并再原样写回，直接说明原因让用户处理。
func (g *wfGitManager) normalizedTree(ctx context.Context, dir, base string, paths []string, raw wfEntries) (string, error) {
	var present []string
	var in bytes.Buffer
	for _, p := range paths {
		if _, ok := raw[p]; ok {
			present = append(present, p)
			in.WriteString(p + "\x00")
		}
	}
	tree, err := g.withIndex(ctx, dir, base, func(env []string) error {
		if err := g.setEntries(ctx, dir, env, paths, nil); err != nil || len(present) == 0 {
			return err
		}
		_, err := wfGitIO(ctx, dir, env, in.Bytes(), "update-index", "--add", "-z", "--stdin")
		return err
	})
	if err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp("", "rcweb-back-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if err := g.materialize(ctx, dir, tree, present, tmp); err != nil {
		return "", err
	}
	for _, p := range present {
		was, back := filepath.Join(dir, p), filepath.Join(tmp, p)
		a, err1 := readDiskState(was)
		b, err2 := readDiskState(back)
		if err := errors.Join(err1, err2); err != nil {
			return "", err
		}
		if a != b && (a == "" || b == "" || a[0] != b[0] || a[0] == 'l' || !sameButEOL(was, back)) {
			return "", fmt.Errorf("%s 经过 git 的过滤器转换后内容会变，引擎没法原样保留它的未提交改动，请先提交或移走再合入", p)
		}
	}
	return tree, nil
}

// commitTree 直接用树造提交：不跑钩子、不签名，也不碰任何工作区。
func (g *wfGitManager) commitTree(ctx context.Context, dir, tree, msg string, parents ...string) (string, error) {
	args := []string{"commit-tree", "-m", msg}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	out, err := wfGitCmd(ctx, dir, wfMergeIdentity(append(args, tree)...)...)
	return strings.TrimSpace(out), err
}

// landable 派子代理之前先看主线现在能不能落地，免得忙完才发现写不进去。
func (g *wfGitManager) landable(ctx context.Context, repoDir, baseBranch string) (dir string, err error) {
	dirs, err := g.checkouts(ctx, repoDir, baseBranch)
	if err != nil {
		return "", err
	}
	if len(dirs) > 1 {
		return "", fmt.Errorf("%s 同时被多个工作区检出（%s），请只保留一个再合入", baseBranch, strings.Join(dirs, ", "))
	}
	if len(dirs) == 1 {
		dir = dirs[0]
		if out, _ := wfGitCmd(ctx, dir, "config", "--type=bool", "core.sparseCheckout"); strings.TrimSpace(out) == "true" {
			return "", errors.New("主工作区开了稀疏检出（sparse-checkout），不支持自动合入，请手动合并")
		}
	}
	busy, err := g.baseBusy(ctx, repoDir, dir, baseBranch)
	if err == nil && busy != "" {
		err = fmt.Errorf("%s 所在的工作区有没做完的 git 操作（%s），请先完成或放弃它再合入", baseBranch, busy)
	}
	return dir, err
}

// landOnBase 把 merged（必须是 base 的后代）推进到主线分支，并同步检出了主线的工作区。
// 未提交改动与合入重叠而 carry 没备好（或备好之后用户又改了）时返回 wfWipOverlapError；
// 主线或文件在此期间变了返回 errWfBaseMoved。返回任何错误时，主线和工作区都没有变。
func (g *wfGitManager) landOnBase(parent context.Context, repoDir, baseBranch, base, merged, taskShort string, carry *wfWipCarry) (res wfLanded, err error) {
	mu := g.repoLock(repoDir)
	mu.Lock()
	defer mu.Unlock()
	if parent.Err() != nil {
		return res, parent.Err()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), wfLandTimeout)
	defer cancel()

	dir, err := g.landable(ctx, repoDir, baseBranch)
	if err != nil {
		return res, err
	}
	// 主线没被检出时也占住主工作区的索引锁，免得用户恰好在这时切到主线
	lockDir := firstNonEmpty(dir, repoDir)
	index, unlock, err := g.lockIndex(ctx, lockDir)
	if err != nil {
		return res, err
	}
	defer unlock()

	if live, err := g.refSHA(ctx, repoDir, baseBranch); err != nil {
		return res, err
	} else if live != base {
		return res, errWfBaseMoved
	}
	if !g.isAncestor(ctx, repoDir, base, merged) {
		return res, fmt.Errorf("合入结果 %s 不包含主线最新提交 %s，拒绝推进 %s", shortSHA(merged), shortSHA(base), baseBranch)
	}
	// prepare 锁住主线分支和 HEAD。锁住之后再核对一遍：前面看到的可能已经过时，新建分支（switch -c）也不经过 index.lock
	prepare := func() (*wfRefTx, error) {
		tx, err := g.prepareRef(ctx, lockDir, "refs/heads/"+baseBranch, merged, base, "merge workflow "+taskShort)
		if err != nil {
			if live, _ := g.refSHA(ctx, repoDir, baseBranch); live != base {
				return nil, errWfBaseMoved
			}
			return nil, fmt.Errorf("锁定 %s 失败: %w", baseBranch, err)
		}
		again, err := g.landable(ctx, repoDir, baseBranch)
		if err == nil && again != dir {
			err = errWfBaseMoved
		}
		if err != nil {
			tx.close()
			return nil, err
		}
		return tx, nil
	}
	if dir == "" {
		tx, err := prepare()
		if err != nil {
			return res, err
		}
		if err := g.commitRef(ctx, tx, repoDir, baseBranch, merged); err != nil {
			return res, err
		}
		// 别的 linked worktree 可能恰好在这一瞬间切到主线，它的文件停在旧版本
		if now, _ := g.checkouts(ctx, repoDir, baseBranch); len(now) > 0 {
			res.Note = fmt.Sprintf("工作区 %s 在写入的瞬间切到了 %s，里面的文件还是旧版本，请确认没有改动后执行 git reset --hard", strings.Join(now, ", "), baseBranch)
		}
		return res, nil
	}

	pl, err := g.planLanding(ctx, dir, base, merged)
	if err != nil {
		return res, err
	}
	next := wfEntries{}
	for p, e := range pl.merged {
		next[p] = e
	}
	if len(pl.wip) > 0 {
		wip, err := g.snapshotWip(ctx, dir, base, taskShort, pl)
		if err != nil {
			return res, fmt.Errorf("备份主工作区未提交改动失败: %w", err)
		}
		if carry == nil || carry.Merged != merged || carry.Wip.Base != base || carry.Wip.Raw != wip.Raw || carry.Wip.Index != wip.Index {
			return res, &wfWipOverlapError{Wip: wip}
		}
		staged, err := g.treeEntries(ctx, dir, carry.Index, pl.wip)
		if err != nil {
			return res, err
		}
		for _, p := range pl.wip {
			next[p] = staged[p]
		}
		res.CarryUsed = true
	}

	if left := g.leftoverStages(dir); len(left) > 0 {
		res.Note = "之前有合入被强行中断或没能完全撤回，当时换出来的文件还在 " + strings.Join(left, ", ") + "，确认不需要后可以删掉"
	}
	set, err := g.stageFiles(ctx, dir, merged, carry, pl)
	if set != nil {
		defer func() {
			// 换出来的旧文件只有在确认没人再写过、也没有没撤回的内容时才删
			if late := set.lateWrites(); err == nil && len(late) > 0 {
				res.Note = fmt.Sprintf("%s 在写入的瞬间又被保存过，那一份在 %s", strings.Join(late, ", "), set.stage)
			} else if !set.keep {
				_ = os.RemoveAll(set.stage)
				_ = syscall.Rmdir(filepath.Dir(set.stage))
			}
		}()
	}
	if err != nil {
		return res, err
	}
	tmpIndex, err := g.buildIndex(ctx, dir, index, pl, next)
	if err != nil {
		return res, err
	}
	defer os.Remove(tmpIndex)
	tx, err := prepare()
	if err != nil {
		return res, err
	}
	if err := set.apply(); err != nil {
		tx.close()
		if errors.Is(err, errWfRaced) && !set.keep {
			return res, errWfBaseMoved
		}
		return res, err
	}
	// 交换而不是覆盖：原索引留在 tmpIndex 的位置，要撤回时再换回来
	if err := exchangePaths(tmpIndex, index); err != nil {
		tx.close()
		return res, errors.Join(fmt.Errorf("更新索引失败: %w", err), set.undo())
	}
	if err := g.commitRef(ctx, tx, repoDir, baseBranch, merged); err != nil {
		return res, errors.Join(err, exchangePaths(tmpIndex, index), set.undo())
	}
	return res, nil
}

// commitRef 提交引用事务。报错时以分支实际指向为准：已经推进了就算成功。
func (g *wfGitManager) commitRef(ctx context.Context, tx *wfRefTx, repoDir, branch, want string) error {
	err := tx.say("commit", "commit: ok")
	if err == nil {
		tx.close()
		return nil
	}
	if live, _ := g.refSHA(ctx, repoDir, branch); live == want {
		return nil
	}
	return fmt.Errorf("推进 %s 失败，已撤回: %w", branch, err)
}

// stageFiles 在工作区旁边备好全部新内容，得到换入计划。
func (g *wfGitManager) stageFiles(ctx context.Context, dir, merged string, carry *wfWipCarry, pl *wfLandPlan) (*wfSwapSet, error) {
	_ = g.ensureCommonExclude(ctx, dir, ".rc-wf/")
	set := &wfSwapSet{dir: dir, stage: filepath.Join(dir, ".rc-wf", wfStagePrefix+randHexStr(8))}
	isWip := map[string]bool{}
	for _, p := range pl.wip {
		isWip[p] = true
	}
	var plain []string
	for _, p := range pl.paths {
		if !isWip[p] {
			plain = append(plain, p)
		}
	}
	fresh := filepath.Join(set.stage, "new")
	if err := g.materialize(ctx, dir, merged, plain, fresh); err != nil {
		return set, err
	}
	work := wfEntries{}
	if len(pl.wip) > 0 {
		if err := g.materialize(ctx, dir, carry.Work, pl.wip, fresh); err != nil {
			return set, err
		}
		var err error
		if work, err = g.treeEntries(ctx, dir, carry.Work, pl.wip); err != nil {
			return set, err
		}
	}
	for _, p := range pl.paths {
		entry := pl.merged[p]
		if isWip[p] {
			entry = work[p]
		}
		st, err := plannedState(filepath.Join(fresh, p), entry)
		if err != nil {
			return set, err
		}
		if isWip[p] {
			keepPerm(filepath.Join(dir, p), filepath.Join(fresh, p))
		}
		if st != pl.disk[p] {
			set.swaps = append(set.swaps, wfSwap{path: p, want: pl.disk[p], next: st, late: pl.late[p]})
		}
	}
	return set, nil
}

// leftoverStages 以前落地被强行中断或没能完全撤回时留下的换出文件。
func (g *wfGitManager) leftoverStages(dir string) []string {
	var res []string
	entries, _ := os.ReadDir(filepath.Join(dir, ".rc-wf"))
	for _, de := range entries {
		if de.IsDir() && strings.HasPrefix(de.Name(), wfStagePrefix) {
			res = append(res, filepath.Join(dir, ".rc-wf", de.Name(), "old"))
		}
	}
	return res
}

// keepPerm 用户改过的文件沿用原来的读写权限（可执行位以新内容为准）。
func keepPerm(from, to string) {
	a, err1 := os.Lstat(from)
	b, err2 := os.Lstat(to)
	if err1 == nil && err2 == nil && a.Mode().IsRegular() && b.Mode().IsRegular() {
		perm := a.Mode().Perm() &^ 0o111
		if b.Mode()&0o111 != 0 {
			perm |= perm >> 2 & 0o111 // 能读的才能执行
		}
		_ = os.Chmod(to, perm)
	}
}

// buildIndex 在真实索引旁边写好落地后的索引。复制时保留时间戳：git 靠它判断哪些条目需要重新比对内容。
func (g *wfGitManager) buildIndex(ctx context.Context, dir, index string, pl *wfLandPlan, next wfEntries) (string, error) {
	tmp := index + ".rcweb-" + randHexStr(8)
	if err := copyFile(index, tmp); err != nil {
		return "", err
	}
	paths := append(append([]string(nil), pl.paths...), pl.links...)
	if err := g.setEntries(ctx, dir, []string{"GIT_INDEX_FILE=" + tmp}, paths, next); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

func copyFile(src, dst string) error {
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, b, fi.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(dst, fi.ModTime(), fi.ModTime())
}
