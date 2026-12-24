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
	"strconv"
	"strings"
	"time"
)

// 落地：把合入结果推进到主线分支，并同步检出了主线的那个工作区。
//
// 用户可能正在这个工作区里编辑、切分支、提交，所以按 git 自己更新工作区的办法来做：
//  1. 占住工作区的 index.lock，期间别的 git 操作（切分支、提交、暂存）进不来；
//  2. 用引用事务锁住主线分支和 HEAD，并核对旧值；
//  3. 与未提交改动不重叠的文件，由 read-tree 在临时索引上检出；
//  4. 重叠的文件不还原成主线版本，而是把事先准备好的「合入后的代码 + 用户改动」逐个换进去，
//     换之前核对磁盘上还是快照时的内容，对不上就留用户的版本；
//  5. 最后才替换索引、提交引用事务。
// 任何一步中断，用户的内容都在磁盘上。已写进工作区的合入内容在重试时会被当成未提交改动，
// 与合入结果三方合并后自然一致，不需要另外的恢复流程。

const (
	wfLandTimeout    = 5 * time.Minute // 落地不响应停止和重启，但不能无限占着仓库锁
	wfIndexLockOwner = "rcweb "
)

var wfIndexLockWait = 10 * time.Second // 等用户正在跑的 git 命令结束

// errWfBaseMoved 主线或工作区在落地前变了，要按最新情况重来。
var errWfBaseMoved = errors.New("主线或主工作区在合入期间有变动")

// wfWip 主工作区里与本次合入重叠的未提交改动。三棵树都以 Base 为底，只在 Paths 上不同。
type wfWip struct {
	Base  string
	Paths []string
	Raw   string // 工作区文件的原始字节，不经过任何过滤器；用于备份和核对有没有再被改过
	Work  string // 工作区内容按 git 规则转换后的树，用于三方合并
	Index string // 暂存区内容
	Ref   string // 备份引用，格式同 git stash，可用 git stash apply --index 取回
}

// wfWipCarry 已经套到 Merged 上的未提交改动。Work、Index 分别是落地后工作区和暂存区该有的树。
type wfWipCarry struct {
	Wip                 *wfWip
	Merged, Work, Index string
}

// wfWipOverlapError 未提交改动与合入改到了同一批文件，要先套到合入结果上再落地。
type wfWipOverlapError struct{ Wip *wfWip }

func (e *wfWipOverlapError) Error() string {
	return "主工作区的未提交改动与合入内容重叠: " + strings.Join(e.Wip.Paths, ", ")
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
	return p, nil
}

// baseCheckout 找出检出了 baseBranch 的工作区；没有则返回空串。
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

// baseBusy 主线正被某个工作区 rebase（此时显示为 detached），或检出它的工作区 dir 有没做完的操作时返回说明。
// dir 为空表示主线没被检出，别的分支上的操作不影响推进主线。
func (g *wfGitManager) baseBusy(ctx context.Context, repoDir, dir, baseBranch string) (string, error) {
	common, err := g.gitCommonDir(ctx, repoDir)
	if err != nil {
		return "", err
	}
	for _, pat := range []string{"rebase-merge", "rebase-apply", "worktrees/*/rebase-merge", "worktrees/*/rebase-apply"} {
		heads, _ := filepath.Glob(filepath.Join(common, filepath.FromSlash(pat), "head-name"))
		for _, f := range heads {
			if b, _ := os.ReadFile(f); strings.TrimSpace(string(b)) == "refs/heads/"+baseBranch {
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
		f, oerr := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if oerr == nil {
			g.holdLock(lock, true)
			_, _ = fmt.Fprintf(f, "%s%d\n", wfIndexLockOwner, os.Getpid())
			_ = f.Close()
			return index, func() {
				_ = os.Remove(lock)
				g.holdLock(lock, false)
			}, nil
		}
		if !os.IsExist(oerr) {
			return "", nil, oerr
		}
		if g.staleLock(lock) {
			_ = os.Remove(lock)
			continue
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return "", nil, fmt.Errorf("工作区 %s 有别的 git 操作一直没结束（%s 存在），请等它完成再合入", dir, lock)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (g *wfGitManager) holdLock(lock string, on bool) {
	g.mergeMu.Lock()
	defer g.mergeMu.Unlock()
	if on {
		g.heldLocks[lock] = true
	} else {
		delete(g.heldLocks, lock)
	}
}

// staleLock 锁是 rcweb 建的，但建它的进程已经不在了（或进程号就是自己却没在占用）。
func (g *wfGitManager) staleLock(lock string) bool {
	b, _ := os.ReadFile(lock)
	rest, ok := bytes.CutPrefix(b, []byte(wfIndexLockOwner))
	pid, err := strconv.Atoi(strings.TrimSpace(string(rest)))
	if !ok || err != nil {
		return false
	}
	if pid != os.Getpid() {
		return !ownAlive(pid)
	}
	g.mergeMu.Lock()
	defer g.mergeMu.Unlock()
	return !g.heldLocks[lock]
}

// wfRefTx 一次准备好但还没提交的引用更新；期间分支被锁住，别处改不了。
type wfRefTx struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func (tx *wfRefTx) say(line, want string) error {
	if _, err := io.WriteString(tx.in, line+"\n"); err != nil {
		return err
	}
	got, err := tx.out.ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimSpace(got) != want {
		return fmt.Errorf("git update-ref: %s", strings.TrimSpace(got))
	}
	return nil
}

func (tx *wfRefTx) commit() error {
	err := tx.say("commit", "commit: ok")
	tx.close()
	return err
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
	configureProcGroupCancel(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	tx := &wfRefTx{cmd: cmd, in: in, out: bufio.NewReader(out)}
	if err := tx.say("start", "start: ok"); err != nil {
		tx.close()
		return nil, err
	}
	if err := tx.say(fmt.Sprintf("update %s %s %s\nprepare", ref, to, from), "prepare: ok"); err != nil {
		tx.close()
		return nil, errWfBaseMoved
	}
	return tx, nil
}

// wfTreeEntry 一个文件在树或索引里的条目；零值表示不存在。
type wfTreeEntry struct{ mode, sha string }

func (g *wfGitManager) parseEntries(out string, shaField int) map[string]wfTreeEntry {
	res := map[string]wfTreeEntry{}
	for _, line := range splitNul(out) {
		meta, path, ok := strings.Cut(line, "\t")
		f := strings.Fields(meta)
		if ok && len(f) > shaField {
			res[path] = wfTreeEntry{mode: f[0], sha: f[shaField]}
		}
	}
	return res
}

func (g *wfGitManager) treeEntries(ctx context.Context, dir, tree string, paths []string) (map[string]wfTreeEntry, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	out, err := wfGitCmd(ctx, dir, append([]string{"--literal-pathspecs", "ls-tree", "-r", "-z", "--full-tree", tree, "--"}, paths...)...)
	return g.parseEntries(out, 2), err
}

func (g *wfGitManager) indexEntries(ctx context.Context, dir string, paths []string) (map[string]wfTreeEntry, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	out, err := wfGitCmd(ctx, dir, append([]string{"--literal-pathspecs", "ls-files", "-s", "-z", "--"}, paths...)...)
	return g.parseEntries(out, 1), err
}

// setEntries 在 env 指定的索引里把 paths 改成 want（缺的删掉）。
func (g *wfGitManager) setEntries(ctx context.Context, dir string, env []string, paths []string, want map[string]wfTreeEntry) error {
	var add, rm []string
	for _, p := range paths {
		if e := want[p]; e.sha != "" {
			add = append(add, "--cacheinfo", e.mode+","+e.sha+","+p)
		} else {
			rm = append(rm, p)
		}
	}
	if len(rm) > 0 {
		if _, err := wfGitCmdEnv(ctx, dir, env, append([]string{"update-index", "--force-remove", "--"}, rm...)...); err != nil {
			return err
		}
	}
	if len(add) == 0 {
		return nil
	}
	_, err := wfGitCmdEnv(ctx, dir, env, append([]string{"update-index", "--add"}, add...)...)
	return err
}

// treeWith 返回「base 树，但 paths 换成 want」的树。
func (g *wfGitManager) treeWith(ctx context.Context, dir, base string, paths []string, want map[string]wfTreeEntry) (string, error) {
	tmp, err := os.MkdirTemp("", "rcweb-tree-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := wfGitCmdEnv(ctx, dir, env, "read-tree", base); err != nil {
		return "", err
	}
	if err := g.setEntries(ctx, dir, env, paths, want); err != nil {
		return "", err
	}
	out, err := wfGitCmdEnv(ctx, dir, env, "write-tree")
	return strings.TrimSpace(out), err
}

// materialize 把 tree 里的 paths 按检出规则（换行转换、smudge、软链、可执行位）写到 dest 下。
func (g *wfGitManager) materialize(ctx context.Context, dir, tree string, paths []string, dest string) error {
	have, err := g.treeEntries(ctx, dir, tree, paths)
	if err != nil || len(have) == 0 {
		return err
	}
	tmp, err := os.MkdirTemp("", "rcweb-out-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := wfGitCmdEnv(ctx, dir, env, "read-tree", tree); err != nil {
		return err
	}
	args := []string{"checkout-index", "-f", "--prefix=" + dest + string(filepath.Separator), "--"}
	for _, p := range paths {
		if _, ok := have[p]; ok {
			args = append(args, p)
		}
	}
	_, err = wfGitCmdEnv(ctx, dir, env, args...)
	return err
}

// rawEntry 磁盘上一个文件的原始内容（写入对象库，不经过过滤器）。
func (g *wfGitManager) rawEntry(ctx context.Context, dir, full string) (wfTreeEntry, error) {
	fi, err := os.Lstat(full)
	if err != nil {
		if os.IsNotExist(err) || strings.Contains(err.Error(), "not a directory") {
			return wfTreeEntry{}, nil
		}
		return wfTreeEntry{}, err
	}
	mode, src := "100644", full
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(full)
		if err != nil {
			return wfTreeEntry{}, err
		}
		f, err := os.CreateTemp("", "rcweb-link-*")
		if err != nil {
			return wfTreeEntry{}, err
		}
		defer os.Remove(f.Name())
		_, _ = f.WriteString(target)
		_ = f.Close()
		mode, src = "120000", f.Name()
	case !fi.Mode().IsRegular():
		return wfTreeEntry{}, fmt.Errorf("%s 不是普通文件（可能是子模块或目录），引擎没法自动保留它的改动，请先提交或移走再合入", full)
	case fi.Mode()&0o111 != 0:
		mode = "100755"
	}
	out, err := wfGitCmd(ctx, dir, "hash-object", "-w", "--no-filters", "--", src)
	return wfTreeEntry{mode: mode, sha: strings.TrimSpace(out)}, err
}

func (g *wfGitManager) rawEntries(ctx context.Context, dir string, paths []string) (map[string]wfTreeEntry, error) {
	res := map[string]wfTreeEntry{}
	for _, p := range paths {
		e, err := g.rawEntry(ctx, dir, filepath.Join(dir, p))
		if err != nil {
			return nil, err
		}
		if e.sha != "" {
			res[p] = e
		}
	}
	return res, nil
}

// overlapPaths 找出落地会碰到、但工作区或暂存区里有未提交内容的路径：
// 被合入改动的已跟踪文件里有改动的、挡在新增文件位置上的未跟踪或被忽略的文件，以及前者被合入改名后的新路径。
func (g *wfGitManager) overlapPaths(ctx context.Context, dir, base, merged string) ([]string, error) {
	dirty := map[string]bool{}
	for _, extra := range [][]string{nil, {"--cached"}} {
		out, err := wfGitCmd(ctx, dir, append(append([]string{"diff"}, extra...), "--name-only", "-z", "--no-renames", base)...)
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
	addedList, err := g.changedPaths(ctx, dir, base, merged, "A")
	if err != nil {
		return nil, err
	}
	deletedList, err := g.changedPaths(ctx, dir, base, merged, "D")
	if err != nil {
		return nil, err
	}
	added, deleted := map[string]bool{}, map[string]bool{}
	folded := map[string]string{} // 只改大小写的改名：不区分大小写的磁盘上，新旧路径是同一个文件
	for _, p := range deletedList {
		deleted[p] = true
		folded[strings.ToLower(p)] = p
	}
	for _, p := range addedList {
		added[p] = true
	}
	in := map[string]bool{}
	for _, p := range changed {
		if dirty[p] {
			in[p] = true
			continue
		}
		if !added[p] {
			continue
		}
		// 新增路径的某级父目录现在是个文件
		for d := filepath.Dir(p); d != "."; d = filepath.Dir(d) {
			if fi, serr := os.Lstat(filepath.Join(dir, d)); serr == nil && !fi.IsDir() && (!deleted[d] || dirty[d]) {
				return nil, fmt.Errorf("主工作区的文件 %s 占用了合入要新建的目录，请先提交或移走再合入", d)
			}
		}
		fi, serr := os.Lstat(filepath.Join(dir, p))
		if serr != nil {
			continue
		}
		if old := folded[strings.ToLower(p)]; old != "" {
			if dirty[old] {
				return nil, fmt.Errorf("合入把 %s 改名为 %s（只差大小写），而它有未提交改动，请先提交再合入", old, p)
			}
			continue
		}
		if fi.IsDir() {
			out, err := wfGitCmd(ctx, dir, "--literal-pathspecs", "ls-files", "--others", "-z", "--", p)
			if err != nil {
				return nil, err
			}
			if own := splitNul(out); len(own) > 0 {
				return nil, fmt.Errorf("合入要把目录 %s 换成文件，但里面有没提交的内容（%s 等 %d 个），请先移走再合入", p, own[0], len(own))
			}
			continue
		}
		if real := diskName(filepath.Join(dir, p)); real != filepath.Base(p) {
			return nil, fmt.Errorf("主工作区的 %s 和合入要新增的 %s 只差大小写，在这块磁盘上是同一个文件，请先移走或改名再合入", filepath.Join(filepath.Dir(p), real), p)
		}
		in[p] = true
	}
	if len(in) == 0 {
		return nil, nil
	}
	// 用户改动会跟着改名走到新路径，新路径也要由我们写
	out, err := wfGitCmd(ctx, dir, "diff", "--name-status", "-z", "-M", "--diff-filter=R", base, merged)
	if err != nil {
		return nil, err
	}
	for f := splitNul(out); len(f) >= 3; f = f[3:] {
		if in[f[1]] {
			in[f[2]] = true
			changed = append(changed, f[2])
		}
	}
	var res []string
	for _, p := range changed {
		if in[p] {
			res = append(res, p)
			delete(in, p)
		}
	}
	for _, p := range res {
		for _, c := range changed {
			if strings.HasPrefix(c, p+"/") || strings.HasPrefix(p, c+"/") {
				return nil, fmt.Errorf("有未提交改动的 %s 在合入里从文件变成了目录（或相反），请先提交或移走再合入", p)
			}
		}
	}
	return res, nil
}

// diskName 文件在目录里的真实名字；不区分大小写的磁盘上可能和访问用的名字不同。
func diskName(full string) string {
	name := filepath.Base(full)
	entries, _ := os.ReadDir(filepath.Dir(full))
	alias := name
	for _, de := range entries {
		if de.Name() == name {
			return name
		}
		if strings.EqualFold(de.Name(), name) {
			alias = de.Name()
		}
	}
	return alias
}

// snapshotWip 记录并备份 paths 上的未提交改动。只写对象库和 refs/rcweb/wip/，不动工作区和暂存区。
func (g *wfGitManager) snapshotWip(ctx context.Context, dir, base, taskShort string, paths []string) (*wfWip, error) {
	raw, err := g.rawEntries(ctx, dir, paths)
	if err != nil {
		return nil, err
	}
	index, err := g.indexEntries(ctx, dir, paths)
	if err != nil {
		return nil, err
	}
	w := &wfWip{Base: base, Paths: paths}
	if w.Raw, err = g.treeWith(ctx, dir, base, paths, raw); err != nil {
		return nil, err
	}
	if w.Index, err = g.treeWith(ctx, dir, base, paths, index); err != nil {
		return nil, err
	}
	if w.Work, err = g.normalizedTree(ctx, dir, base, paths, raw); err != nil {
		return nil, err
	}
	idxCommit, err := wfGitCmd(ctx, dir, wfMergeIdentity("commit-tree", "-p", base, "-m", "rcweb: 合入前的暂存区", w.Index)...)
	if err != nil {
		return nil, err
	}
	commit, err := wfGitCmd(ctx, dir, wfMergeIdentity("commit-tree", "-p", base, "-p", strings.TrimSpace(idxCommit), "-m", "rcweb: 合入前未提交的改动", w.Raw)...)
	if err != nil {
		return nil, err
	}
	// 引用名由内容决定：同一份内容不重复占引用，不同内容不会互相覆盖
	w.Ref = fmt.Sprintf("refs/rcweb/wip/%s/%s-%s", wfSanitizeSlug(taskShort), w.Raw[:12], w.Index[:12])
	if _, err := wfGitCmd(ctx, dir, "update-ref", w.Ref, strings.TrimSpace(commit)); err != nil {
		return nil, err
	}
	return w, nil
}

// normalizedTree 工作区内容按 git add 的规则转换后的树。转换会丢内容的文件（换行归一、clean 过滤器）
// 没法经三方合并再原样写回，直接说明原因让用户处理。
func (g *wfGitManager) normalizedTree(ctx context.Context, dir, base string, paths []string, raw map[string]wfTreeEntry) (string, error) {
	tmp, err := os.MkdirTemp("", "rcweb-norm-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := wfGitCmdEnv(ctx, dir, env, "read-tree", base); err != nil {
		return "", err
	}
	if err := g.setEntries(ctx, dir, env, paths, nil); err != nil {
		return "", err
	}
	var present []string
	for _, p := range paths {
		if _, ok := raw[p]; ok {
			present = append(present, p)
		}
	}
	if len(present) > 0 {
		if _, err := wfGitCmdEnv(ctx, dir, env, append([]string{"--literal-pathspecs", "add", "-f", "--"}, present...)...); err != nil {
			return "", err
		}
	}
	out, err := wfGitCmdEnv(ctx, dir, env, "write-tree")
	if err != nil {
		return "", err
	}
	tree := strings.TrimSpace(out)
	back := filepath.Join(tmp, "back")
	if err := g.materialize(ctx, dir, tree, present, back); err != nil {
		return "", err
	}
	for _, p := range present {
		e, err := g.rawEntry(ctx, dir, filepath.Join(back, p))
		if err != nil {
			return "", err
		}
		if e.sha != raw[p].sha {
			return "", fmt.Errorf("%s 经过 git 的换行或过滤器转换后内容会变，引擎没法原样保留它的未提交改动，请先提交或移走再合入", p)
		}
	}
	return tree, nil
}

// landOnBase 把 merged（必须是 base 的后代）推进到主线分支，并同步检出了主线的工作区。
// 未提交改动与合入重叠而 carry 没备好（或备好之后用户又改了）时返回 wfWipOverlapError，什么都不动。
// raced 是换入的瞬间又被用户改过、因此保留了用户版本的文件。
func (g *wfGitManager) landOnBase(parent context.Context, repoDir, baseBranch, base, merged, taskShort string, carry *wfWipCarry) (raced []string, err error) {
	mu := g.repoLock(repoDir)
	mu.Lock()
	defer mu.Unlock()
	if parent.Err() != nil {
		return nil, parent.Err()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), wfLandTimeout)
	defer cancel()

	dir, err := g.baseCheckout(ctx, repoDir, baseBranch)
	if err != nil {
		return nil, err
	}
	// 主线没被检出时也占住主工作区的索引锁，免得用户恰好在这时切到主线
	lockDir := dir
	if lockDir == "" {
		lockDir = repoDir
	}
	index, unlock, err := g.lockIndex(ctx, lockDir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if live, err := g.refSHA(ctx, repoDir, baseBranch); err != nil {
		return nil, err
	} else if live != base {
		return nil, errWfBaseMoved
	}
	if !g.isAncestor(ctx, repoDir, base, merged) {
		return nil, fmt.Errorf("合入结果 %s 不包含主线最新提交 %s，拒绝推进 %s", shortSHA(merged), shortSHA(base), baseBranch)
	}
	busy, err := g.baseBusy(ctx, repoDir, dir, baseBranch)
	if err != nil {
		return nil, err
	}
	if busy != "" {
		return nil, fmt.Errorf("%s 所在的工作区有没做完的 git 操作（%s），请先完成或放弃它再合入", baseBranch, busy)
	}
	// prepare 锁住主线分支和 HEAD。锁住之后再核对一遍检出位置：新建分支（switch -c）不经过 index.lock
	prepare := func() (*wfRefTx, error) {
		tx, err := g.prepareRef(ctx, lockDir, "refs/heads/"+baseBranch, merged, base, "merge workflow "+taskShort)
		if err != nil {
			return nil, err
		}
		again, err := g.baseCheckout(ctx, repoDir, baseBranch)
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
			return nil, err
		}
		return nil, tx.commit()
	}

	paths, err := g.overlapPaths(ctx, dir, base, merged)
	if err != nil {
		return nil, err
	}
	var raw map[string]wfTreeEntry
	if len(paths) > 0 {
		wip, err := g.snapshotWip(ctx, dir, base, taskShort, paths)
		if err != nil {
			return nil, fmt.Errorf("备份主工作区未提交改动失败: %w", err)
		}
		if carry == nil || carry.Merged != merged || carry.Wip.Raw != wip.Raw || carry.Wip.Index != wip.Index {
			return nil, &wfWipOverlapError{Wip: wip}
		}
		if raw, err = g.treeEntries(ctx, dir, wip.Raw, paths); err != nil {
			return nil, err
		}
	}

	// 重叠路径在检出目标里保持主线版本，read-tree 就不会碰它们
	target := merged
	var indexWant map[string]wfTreeEntry
	stage := filepath.Join(dir, ".rc-wf", "land-"+randHexStr(8))
	if len(paths) > 0 {
		baseEntries, err := g.treeEntries(ctx, dir, base, paths)
		if err != nil {
			return nil, err
		}
		if target, err = g.treeWith(ctx, dir, merged, paths, baseEntries); err != nil {
			return nil, err
		}
		if indexWant, err = g.treeEntries(ctx, dir, carry.Index, paths); err != nil {
			return nil, err
		}
		_ = g.ensureCommonExclude(ctx, dir, ".rc-wf/")
		if err := os.MkdirAll(filepath.Join(stage, "old"), 0o755); err != nil {
			return nil, err
		}
		defer func() {
			_ = os.RemoveAll(stage)
			_ = os.Remove(filepath.Dir(stage))
		}()
		if err := g.materialize(ctx, dir, carry.Work, paths, filepath.Join(stage, "new")); err != nil {
			return nil, err
		}
	}
	tmpIndex := index + ".rcweb"
	if err := copyFile(index, tmpIndex); err != nil {
		return nil, err
	}
	defer os.Remove(tmpIndex)
	env := []string{"GIT_INDEX_FILE=" + tmpIndex}

	tx, err := prepare()
	if err != nil {
		return nil, err
	}
	if _, err := wfGitCmdEnv(ctx, dir, env, "read-tree", "-m", "-u", base, target); err != nil {
		tx.close()
		// 核对之后用户又动了文件，git 会拒绝覆盖：按最新情况重来
		if now, oerr := g.overlapPaths(ctx, dir, base, merged); oerr == nil && strings.Join(now, "\x00") != strings.Join(paths, "\x00") {
			return nil, errWfBaseMoved
		}
		return nil, fmt.Errorf("更新工作区失败: %w", err)
	}
	if raced, err = g.swapFiles(ctx, dir, stage, paths, raw); err != nil {
		tx.close()
		return nil, fmt.Errorf("写回未提交改动失败: %w", err)
	}
	if err := g.setEntries(ctx, dir, env, paths, indexWant); err != nil {
		tx.close()
		return nil, err
	}
	if err := os.Rename(tmpIndex, index); err != nil {
		tx.close()
		return nil, err
	}
	return raced, tx.commit()
}

// swapFiles 把 stage/new 里准备好的文件换进工作区。先把旧文件挪开再核对内容，保证任何时刻的用户内容都不会被盖掉。
func (g *wfGitManager) swapFiles(ctx context.Context, dir, stage string, paths []string, raw map[string]wfTreeEntry) (raced []string, err error) {
	for _, p := range paths {
		dst, old, fresh := filepath.Join(dir, p), filepath.Join(stage, "old", p), filepath.Join(stage, "new", p)
		if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
			return raced, err
		}
		if err := os.Rename(dst, old); err != nil && !os.IsNotExist(err) {
			return raced, err
		}
		got, err := g.rawEntry(ctx, dir, old)
		if err == nil && got.sha == raw[p].sha {
			err = placeNew(fresh, dst)
			if err == nil || os.IsNotExist(err) {
				continue
			}
		}
		// 内容变了，或位置上又冒出新文件：留用户的版本
		if perr := placeNew(old, dst); perr != nil && !os.IsNotExist(perr) && !os.IsExist(perr) {
			return raced, fmt.Errorf("%s 没能放回原处: %w", p, perr)
		}
		if err != nil && !os.IsExist(err) {
			return raced, err
		}
		raced = append(raced, p)
	}
	return raced, nil
}

// placeNew 把 src 放到 dst，dst 已存在时返回 os.ErrExist，不覆盖。
func placeNew(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)
	}
	if err := os.Link(src, dst); err == nil || os.IsExist(err) {
		return err
	}
	// 文件系统不支持硬链接
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}
