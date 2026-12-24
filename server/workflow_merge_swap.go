package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// 把一批准备好的文件换进用户正在用的工作区，要么全部换完，要么全部撤回。
//
// 每个文件都用原子交换换进去，再核对换出来的旧内容是不是预期的那份。不是，说明用户刚刚又保存过：
// 换回去，撤回已换的，让调用方按最新内容重来。因此不需要赌「检查之后、写入之前」没人动文件。

// errWfRaced 换入时发现文件又被改过，已经全部撤回。
var errWfRaced = errors.New("文件刚刚又被修改")

// diskState 一个路径在磁盘上的样子。空串表示不存在。
type diskState string

const diskDir diskState = "dir"

func readDiskState(full string) (diskState, error) {
	fi, err := os.Lstat(full)
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			return "", nil
		}
		return "", err
	}
	switch {
	case fi.IsDir():
		return diskDir, nil
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(full)
		return diskState("l:" + target), err
	case !fi.Mode().IsRegular():
		return diskState("other:" + fi.Mode().String()), nil
	}
	f, err := os.Open(full)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	kind := "f:"
	if fi.Mode()&0o111 != 0 {
		kind = "x:"
	}
	return diskState(kind + hex.EncodeToString(h.Sum(nil))), nil
}

// wfDisk 一个工作区的磁盘视图。目录列表有缓存，只在一次规划里用。
type wfDisk struct {
	dir   string
	lists map[string][]string
}

// rel p 在磁盘上真实的相对路径。不区分大小写的磁盘上，每一级都可能和访问用的名字不同。
func (d *wfDisk) rel(p string) string {
	real := ""
	for _, name := range strings.Split(p, "/") {
		list, ok := d.lists[real]
		if !ok {
			entries, _ := os.ReadDir(filepath.Join(d.dir, real))
			for _, de := range entries {
				list = append(list, de.Name())
			}
			d.lists[real] = list
		}
		found := name
		for _, n := range list {
			if n == name {
				found = name
				break
			}
			if strings.EqualFold(n, name) {
				found = n
			}
		}
		real = filepath.Join(real, found)
	}
	return real
}

// state p 的状态，名字要一字不差才算存在。上级目录被换成软链时按不存在算：
// 那边的文件不属于这个工作区（git 也这样认定）。
func (d *wfDisk) state(p string) (diskState, error) {
	if linkedParent(d.dir, p) != "" {
		return "", nil
	}
	st, err := readDiskState(filepath.Join(d.dir, p))
	if err != nil || st == "" || d.rel(p) != p {
		return "", err
	}
	return st, nil
}

// linkedParent path 的上级目录里是软链的那一级；没有则返回空串。
func linkedParent(dir, path string) string {
	for d := filepath.Dir(path); d != "."; d = filepath.Dir(d) {
		if fi, err := os.Lstat(filepath.Join(dir, d)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return d
		}
	}
	return ""
}

// sameButEOL 两个普通文件是否只差换行符。
func sameButEOL(a, b string) bool {
	x, err1 := os.ReadFile(a)
	y, err2 := os.ReadFile(b)
	crlf, lf := []byte("\r\n"), []byte("\n")
	return err1 == nil && err2 == nil && bytes.Equal(bytes.ReplaceAll(x, crlf, lf), bytes.ReplaceAll(y, crlf, lf))
}

// exchangePaths 交换 a、b。文件系统不支持原子交换时分步改名，b 的位置上又冒出新文件就返回 os.ErrExist，不覆盖。
func exchangePaths(a, b string) error {
	err := exchangeAtomic(a, b)
	if err == nil || os.IsNotExist(err) {
		return err
	}
	tmp := a + ".swap"
	if err := os.Rename(b, tmp); err != nil {
		return err
	}
	if err := placeNew(a, b); err != nil {
		if perr := placeNew(tmp, b); perr != nil {
			return fmt.Errorf("%s 没能放回原处，内容在 %s: %w", b, tmp, errors.New(perr.Error()))
		}
		return err
	}
	return os.Rename(tmp, a)
}

// placeNew 把 src 放到 dst；dst 已存在时返回 os.ErrExist，不覆盖。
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
	if fi.IsDir() {
		if _, err := os.Lstat(dst); err == nil {
			return os.ErrExist
		}
		return os.Rename(src, dst)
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

// swapPath 把 dst 从 want 换成 next（内容在 src，next 为空表示删掉），换出来的旧内容放到 old。
// 换出来的不是 want 就换回去并返回 errWfRaced。
func swapPath(dst, src, old string, want, next diskState) error {
	switch {
	case want == "" && next == "":
		if cur, err := readDiskState(dst); err != nil || cur != "" {
			return errors.Join(err, errWfRaced)
		}
		return nil
	case want == "":
		err := placeNew(src, dst)
		if os.IsExist(err) {
			return errWfRaced
		}
		return err
	case next == "":
		if err := os.Rename(dst, old); err != nil {
			if os.IsNotExist(err) {
				return errWfRaced
			}
			return err
		}
		if got, err := readDiskState(old); err != nil || got != want {
			if perr := placeNew(old, dst); perr != nil {
				return fmt.Errorf("%s 没能放回原处，内容在 %s: %w", dst, old, perr)
			}
			return errors.Join(err, errWfRaced)
		}
		return nil
	}
	if err := os.Rename(src, old); err != nil {
		return err
	}
	if err := exchangePaths(old, dst); err != nil {
		if os.IsNotExist(err) || os.IsExist(err) {
			return errWfRaced
		}
		return err
	}
	got, err := readDiskState(old)
	if err == nil && got == want {
		return nil
	}
	if xerr := exchangePaths(old, dst); xerr != nil {
		return fmt.Errorf("%s 没能换回原内容，内容在 %s: %w", dst, old, xerr)
	}
	if back, berr := readDiskState(old); berr != nil || back != next {
		return fmt.Errorf("%s 连续被修改，较早的一份保留在 %s", dst, old)
	}
	return errors.Join(err, errWfRaced)
}

// wfSwap 一个路径的换入计划。late 表示要等别的路径删掉以后才放得下（目录变文件之类）。
type wfSwap struct {
	path       string
	id         string // 在 old/、undone/ 下的文件名。不用原路径：同一批里可能既有 d 又有 d/x
	want, next diskState
	late       bool
}

// wfSwapSet 一次落地的全部换入。stage 下 new/ 是准备好的新内容，old/ 收换出来的旧内容。
type wfSwapSet struct {
	dir, stage string
	swaps      []wfSwap
	done       []wfSwap
	keep       bool // 有内容没能放回工作区，stage 不能删
}

func (s *wfSwapSet) at(area, path string) string { return filepath.Join(s.stage, area, path) }

// apply 全部换入。先建后删：任何一刻被杀，用户的内容都至少有一份留在工作区。失败时已撤回。
func (s *wfSwapSet) apply() error {
	for _, area := range []string{"old", "undone"} {
		if err := os.MkdirAll(filepath.Join(s.stage, area), 0o755); err != nil {
			return err
		}
	}
	phases := [3][]wfSwap{}
	for i, w := range s.swaps {
		w.id = fmt.Sprintf("%d-%s", i, filepath.Base(w.path))
		switch {
		case w.late:
			phases[2] = append(phases[2], w)
		case w.next == "":
			phases[1] = append(phases[1], w)
		default:
			phases[0] = append(phases[0], w)
		}
	}
	for i, phase := range phases {
		for _, w := range phase {
			if linkedParent(s.dir, w.path) != "" {
				return errors.Join(fmt.Errorf("更新 %s: %w", w.path, errWfRaced), s.undo())
			}
			if w.late {
				rmdirTree(filepath.Join(s.dir, w.path)) // 位置上只剩空目录时先挪开
			}
			if err := swapPath(filepath.Join(s.dir, w.path), s.at("new", w.path), s.at("old", w.id), w.want, w.next); err != nil {
				s.keep = s.keep || !errors.Is(err, errWfRaced)
				return errors.Join(fmt.Errorf("更新 %s: %w", w.path, err), s.undo())
			}
			s.done = append(s.done, w)
		}
		if i == 1 {
			s.pruneEmptyDirs(phase)
		}
	}
	return nil
}

// undo 按相反顺序撤回。撤回时又被用户改过的文件留用户的版本，原内容还在 stage 里。
func (s *wfSwapSet) undo() error {
	var kept []string
	for i := len(s.done) - 1; i >= 0; i-- {
		w := s.done[i]
		if err := swapPath(filepath.Join(s.dir, w.path), s.at("old", w.id), s.at("undone", w.id), w.next, w.want); err != nil {
			kept = append(kept, w.path)
		}
		if w.want == "" {
			s.pruneEmptyDirs([]wfSwap{w})
		}
	}
	s.done = nil
	if len(kept) > 0 {
		s.keep = true
		return fmt.Errorf("%s 没能撤回，原内容保留在 %s", strings.Join(kept, ", "), s.stage)
	}
	return nil
}

// rmdirTree 删掉一棵只有空目录的树；里面有文件的那几级留着。
func rmdirTree(dir string) {
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return
	}
	entries, _ := os.ReadDir(dir)
	for _, de := range entries {
		if de.IsDir() {
			rmdirTree(filepath.Join(dir, de.Name()))
		}
	}
	_ = syscall.Rmdir(dir)
}

func (s *wfSwapSet) pruneEmptyDirs(swaps []wfSwap) {
	for _, w := range swaps {
		for d := filepath.Dir(w.path); d != "."; d = filepath.Dir(d) {
			if syscall.Rmdir(filepath.Join(s.dir, d)) != nil { // 只删空目录，软链和文件都不动
				break
			}
		}
	}
}

// lateWrites 换出来之后又被写过的旧文件（编辑器通过早先打开的句柄保存）。
func (s *wfSwapSet) lateWrites() []string {
	var res []string
	for _, w := range s.done {
		if w.want == "" {
			continue
		}
		if got, err := readDiskState(s.at("old", w.id)); err != nil || got != w.want {
			res = append(res, w.path)
		}
	}
	return res
}

// copyEntry 把一个文件或软链原样复制到 dst。
func copyEntry(src, dst string) error {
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
	return copyFile(src, dst)
}

// copyFile 复制内容、权限和修改时间。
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
