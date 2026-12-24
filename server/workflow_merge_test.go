package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type mergeEnv struct {
	t     *testing.T
	s     *Server
	dir   string // 主工作区
	id    string
	turns atomic.Int32
	// agent 在合入 worktree 里干活，返回回复正文（令牌由夹具补）；nil 表示不该派子代理
	agent func(n int, wt, prompt string) string
}

func (e *mergeEnv) git(dir string, args ...string) string {
	e.t.Helper()
	out, err := wfGitCmd(context.Background(), dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@local"}, args...)...)
	if err != nil {
		e.t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

func (e *mergeEnv) write(rel, text string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.dir, rel), []byte(text), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *mergeEnv) read(rel string) string {
	b, err := os.ReadFile(filepath.Join(e.dir, rel))
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func (e *mergeEnv) commitMain(rel, text string) string {
	e.t.Helper()
	e.write(rel, text)
	e.git(e.dir, "add", rel)
	e.git(e.dir, "commit", "-q", "-m", "main: "+rel, "--", rel)
	return e.git(e.dir, "rev-parse", "HEAD")
}

const mergeBody = "1\n2\n3\n4\n5\n6\n7\n8\n9\n"

// newMergeEnv 造一个待合入任务：基线有 a.txt、b.txt、c.txt，集成分支改了 a.txt 第 1 行并新增 new.txt。
func newMergeEnv(t *testing.T, agent func(n int, wt, prompt string) string) *mergeEnv {
	t.Helper()
	rcRoot, projDir := initTempWorkflowRepo(t)
	e := &mergeEnv{t: t, dir: projDir, id: "wf-20260101-merge1", agent: agent}
	e.s = newTestWorkflowServer(t, rcRoot, &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{sid: "s-merger", workDir: opts.WorkDir, onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
				n := int(e.turns.Add(1))
				if opts.Role != wfRoleMerger || e.agent == nil {
					t.Errorf("unexpected agent turn role=%s", opts.Role)
					return StreamTurnResult{IsError: true, Error: "unexpected"}, nil
				}
				reply := e.agent(n, opts.WorkDir, text)
				if ctx.Err() != nil {
					return StreamTurnResult{IsError: true, Error: ctx.Err().Error()}, ctx.Err()
				}
				if reply == "BLOCKED" {
					return StreamTurnResult{SessionID: "s-merger", Text: "两边需求矛盾 [WF_BLOCKED:" + extractPromptToken(text, "[WF_BLOCKED:", "]") + "]"}, nil
				}
				return StreamTurnResult{SessionID: "s-merger", Text: reply + " [WF_DONE:" + extractPromptToken(text, "[WF_DONE:", "]") + "]"}, nil
			}}, nil
		},
	})
	for _, f := range []string{"a.txt", "b.txt", "c.txt"} {
		e.write(f, mergeBody)
	}
	e.git(projDir, "add", ".")
	e.git(projDir, "commit", "-q", "-m", "base")
	base := e.git(projDir, "rev-parse", "HEAD")
	wt := filepath.Join(t.TempDir(), "int")
	e.git(projDir, "worktree", "add", "-q", "-b", "wf/merge1/main", wt, base)
	_ = os.WriteFile(filepath.Join(wt, "a.txt"), []byte(strings.Replace(mergeBody, "1\n", "one\n", 1)), 0o644)
	_ = os.WriteFile(filepath.Join(wt, "new.txt"), []byte("new\n"), 0o644)
	e.git(wt, "add", ".")
	e.git(wt, "commit", "-q", "-m", "feature")
	intSHA := e.git(wt, "rev-parse", "HEAD")
	e.git(projDir, "worktree", "remove", wt)
	if _, err := e.s.workflows.store.put(&WorkflowTask{
		ID: e.id, ShortID: "merge1", Project: "demo-app", ProjectPath: projDir, Title: "合入测试",
		Status: wfTaskAwaitingMerge, FinalVerdict: "approve", BaseBranch: "main", BaseSHA: base,
		IntegrationBranch: "wf/merge1/main", IntegrationSHA: intSHA, RoleConfig: defaultWorkflowPreset(),
		Messages: map[string][]WorkflowMsg{},
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *mergeEnv) task() *WorkflowTask {
	t, _ := e.s.workflows.store.get(e.id)
	return t
}

func (e *mergeEnv) merge() *WorkflowTask {
	e.t.Helper()
	if _, err := e.s.workflows.mergeMain(context.Background(), e.id, MergeMainReq{Cleanup: true}); err != nil {
		e.t.Fatalf("mergeMain: %v", err)
	}
	e.wait()
	return e.task()
}

func (e *mergeEnv) wait() {
	e.t.Helper()
	waitUntil(e.t, 20*time.Second, func() bool { return e.s.workflows.activeTaskOp(e.id) == "" })
}

func (e *mergeEnv) wantCompleted(tk *WorkflowTask) {
	e.t.Helper()
	if tk.Status != wfTaskCompleted {
		e.t.Fatalf("status=%s lastError=%s", tk.Status, tk.LastError)
	}
	if head := e.git(e.dir, "rev-parse", "main"); head != tk.IntegrationSHA {
		e.t.Fatalf("main=%s, task recorded %s", head, tk.IntegrationSHA)
	}
	if out := e.git(e.dir, "worktree", "list"); strings.Contains(out, wfMergeDirPrefix) {
		e.t.Fatalf("merge worktree left behind:\n%s", out)
	}
}

func resolveWith(t *testing.T, wt, rel, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wt, rel), []byte(text), 0o644); err != nil {
		t.Error(err)
	}
	if _, err := wfGitCmd(context.Background(), wt, "add", rel); err != nil {
		t.Error(err)
	}
}

func TestMergeMain_FastForwardKeepsUnrelatedDirtyFiles(t *testing.T) {
	e := newMergeEnv(t, nil)
	e.write("b.txt", "staged\n")
	e.git(e.dir, "add", "b.txt")
	e.write("c.txt", "dirty\n")
	e.write("untracked.txt", "u\n")
	tk, err := e.s.workflows.mergeMain(context.Background(), e.id, MergeMainReq{})
	if err != nil {
		t.Fatal(err)
	}
	e.wantCompleted(tk)
	if got := e.git(e.dir, "status", "--porcelain"); got != "M  b.txt\n M c.txt\n?? untracked.txt" {
		t.Fatalf("dirty state changed:\n%s", got)
	}
	if e.read("new.txt") != "new\n" || !strings.HasPrefix(e.read("a.txt"), "one\n") {
		t.Fatal("merged content missing in main checkout")
	}
}

func TestMergeMain_OverlappingWipReappliedWithoutAgent(t *testing.T) {
	e := newMergeEnv(t, nil)
	wip := strings.Replace(mergeBody, "9\n", "nine\n", 1)
	e.write("a.txt", wip)
	_ = os.Chmod(filepath.Join(e.dir, "a.txt"), 0o600)
	e.write("c.txt", "dirty\n")
	tk := e.merge()
	e.wantCompleted(tk)
	if fi, _ := os.Stat(filepath.Join(e.dir, "a.txt")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode=%v", fi.Mode())
	}
	if want := strings.Replace(wip, "1\n", "one\n", 1); e.read("a.txt") != want {
		t.Fatalf("a.txt=%q want %q", e.read("a.txt"), want)
	}
	if got := e.git(e.dir, "status", "--porcelain"); got != "M a.txt\n M c.txt" {
		t.Fatalf("status:\n%s", got)
	}
	if got := e.git(e.dir, "show", tk.MergeWipRef+":a.txt") + "\n"; got != wip {
		t.Fatalf("backup=%q", got)
	}
	if !strings.Contains(tk.MergeSummary, tk.MergeWipRef) {
		t.Fatalf("summary should name the backup ref: %q", tk.MergeSummary)
	}
}

func TestMergeMain_ConflictingWipGoesToAgent(t *testing.T) {
	// 用户改了同一行，另有一个未跟踪文件挡在合入要新增的 new.txt 上
	e := newMergeEnv(t, func(n int, wt, prompt string) string {
		if !strings.Contains(prompt, "未提交") || !strings.Contains(prompt, "new.txt") {
			t.Errorf("unexpected prompt: %s", prompt)
		}
		resolveWith(t, wt, "a.txt", "both\n")
		resolveWith(t, wt, "new.txt", "new+mine\n")
		return "ok"
	})
	e.write("a.txt", strings.Replace(mergeBody, "1\n", "uno\n", 1))
	e.write("new.txt", "mine\n")
	tk := e.merge()
	e.wantCompleted(tk)
	if e.read("a.txt") != "both\n" || e.read("new.txt") != "new+mine\n" {
		t.Fatalf("a=%q new=%q", e.read("a.txt"), e.read("new.txt"))
	}
	if got := e.git(e.dir, "show", "main:a.txt"); strings.Contains(got, "both") || strings.Contains(got, "uno") {
		t.Fatal("uncommitted changes leaked into main")
	}
	if got := e.git(e.dir, "show", tk.MergeWipRef+":new.txt"); got != "mine" {
		t.Fatalf("untracked file not backed up: %q", got)
	}
}

func TestMergeMain_ConflictWithAdvancedMain(t *testing.T) {
	var e *mergeEnv
	e = newMergeEnv(t, func(n int, wt, prompt string) string {
		switch n {
		case 1: // 没解完就说完成：引擎要打回
			return "done?"
		case 2: // 解完了，但处理期间主线又前进，且留下了临时文件
			if !strings.Contains(prompt, "冲突") {
				t.Errorf("feedback missing: %s", prompt)
			}
			resolveWith(t, wt, "a.txt", "one+main\n")
			e.commitMain("b.txt", "main moved again\n")
			_ = os.WriteFile(filepath.Join(wt, "scratch.log"), []byte("x"), 0o644)
		case 3:
			if !strings.Contains(prompt, "scratch.log") {
				t.Errorf("untracked file not reported: %s", prompt)
			}
			_ = os.Remove(filepath.Join(wt, "scratch.log"))
		}
		return "ok"
	})
	e.commitMain("a.txt", strings.Replace(mergeBody, "1\n", "main\n", 1))
	e.write("c.txt", "dirty\n")
	intSHA := e.task().IntegrationSHA
	tk := e.merge()
	e.wantCompleted(tk)
	if e.read("a.txt") != "one+main\n" || e.read("b.txt") != "main moved again\n" || e.read("c.txt") != "dirty\n" {
		t.Fatalf("a=%q b=%q c=%q", e.read("a.txt"), e.read("b.txt"), e.read("c.txt"))
	}
	e.git(e.dir, "merge-base", "--is-ancestor", intSHA, "main")
	if files := e.git(e.dir, "ls-tree", "--name-only", "main"); strings.Contains(files, "scratch.log") {
		t.Fatal("scratch file committed")
	}
	if got := e.git(e.dir, "status", "--porcelain"); got != "M c.txt" {
		t.Fatalf("status:\n%s", got)
	}
}

func TestMergeMain_WipEditedWhileAgentWorks(t *testing.T) {
	var e *mergeEnv
	e = newMergeEnv(t, func(n int, wt, prompt string) string {
		if n == 1 {
			e.write("a.txt", "second edit\n")
			resolveWith(t, wt, "a.txt", "stale\n")
		} else {
			resolveWith(t, wt, "a.txt", "fresh\n")
		}
		return "ok"
	})
	e.write("a.txt", "first edit\n")
	tk := e.merge()
	e.wantCompleted(tk)
	if e.read("a.txt") != "fresh\n" || e.turns.Load() != 2 {
		t.Fatalf("a=%q turns=%d", e.read("a.txt"), e.turns.Load())
	}
	if got := e.git(e.dir, "show", tk.MergeWipRef+":a.txt"); got != "second edit" {
		t.Fatalf("backup should hold the latest edit, got %q", got)
	}
}

func TestMergeMain_FailuresLeaveMainUntouched(t *testing.T) {
	check := func(e *mergeEnv, head string) {
		t.Helper()
		tk := e.task()
		if tk.Status != wfTaskAwaitingMerge || tk.LastError == "" {
			t.Fatalf("status=%s lastError=%q", tk.Status, tk.LastError)
		}
		if got := e.git(e.dir, "rev-parse", "main"); got != head {
			t.Fatalf("main moved to %s", got)
		}
		if e.read("c.txt") != "dirty\n" {
			t.Fatal("dirty file lost")
		}
	}

	t.Run("blocked", func(t *testing.T) {
		e := newMergeEnv(t, func(int, string, string) string { return "BLOCKED" })
		head := e.commitMain("a.txt", "main\n")
		e.write("c.txt", "dirty\n")
		e.merge()
		check(e, head)
		if !strings.Contains(e.task().LastError, "两边需求矛盾") {
			t.Fatalf("lastError=%q", e.task().LastError)
		}
	})

	t.Run("stop", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		e := newMergeEnv(t, func(int, string, string) string {
			close(started)
			<-release
			return "ok"
		})
		head := e.commitMain("a.txt", "main\n")
		e.write("c.txt", "dirty\n")
		if _, err := e.s.workflows.mergeMain(context.Background(), e.id, MergeMainReq{}); err != nil {
			t.Fatal(err)
		}
		<-started
		time.AfterFunc(100*time.Millisecond, func() { close(release) })
		tk, err := e.s.workflows.controlTask(e.id, "stop_merge")
		if err != nil || tk.Status != wfTaskAwaitingMerge {
			t.Fatalf("stop: %v %+v", err, tk)
		}
		check(e, head)
		// 停掉后能重新合入
		e.agent = func(n int, wt, _ string) string { resolveWith(t, wt, "a.txt", "ok\n"); return "ok" }
		e.wantCompleted(e.merge())
	})

	t.Run("busy checkout", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.git(e.dir, "checkout", "-q", "-b", "side")
		e.commitMain("a.txt", "side\n")
		e.git(e.dir, "checkout", "-q", "main")
		head := e.commitMain("a.txt", "main\n")
		_, _ = wfGitCmd(context.Background(), e.dir, wfMergeIdentity("merge", "side")...)
		if !strings.Contains(e.git(e.dir, "status", "--porcelain"), "UU a.txt") {
			t.Fatal("setup: expected a conflicted merge in the main checkout")
		}
		e.write("c.txt", "dirty\n")
		// 派子代理之前就该发现
		e.refused("MERGE_HEAD")
		check(e, head)
	})
}

func TestMergeMain_BaseNotCheckedOut(t *testing.T) {
	e := newMergeEnv(t, nil)
	e.git(e.dir, "checkout", "-q", "-b", "other")
	e.write("a.txt", "on other\n")
	tk := e.merge()
	e.wantCompleted(tk)
	if e.read("a.txt") != "on other\n" || e.git(e.dir, "branch", "--show-current") != "other" {
		t.Fatal("current checkout must not be touched")
	}
}

func TestMergeMain_TestFailureGoesBackToAgent(t *testing.T) {
	e := newMergeEnv(t, func(n int, wt, prompt string) string {
		if n == 1 {
			resolveWith(t, wt, "a.txt", "broken\n")
		} else {
			if !strings.Contains(prompt, "测试失败") {
				t.Errorf("feedback: %s", prompt)
			}
			resolveWith(t, wt, "a.txt", "fixed\n")
		}
		return "ok"
	})
	_, _ = e.s.workflows.store.update(e.id, 0, func(t *WorkflowTask) error {
		t.RoleConfig.TestSteps = []CommandStep{{Name: "check", Argv: []string{"grep", "-q", "fixed", "a.txt"}, TimeoutSeconds: 10}}
		return nil
	})
	e.commitMain("a.txt", "main\n")
	tk := e.merge()
	e.wantCompleted(tk)
	if e.read("a.txt") != "fixed\n" || e.turns.Load() != 2 {
		t.Fatalf("a=%q turns=%d", e.read("a.txt"), e.turns.Load())
	}
}

func TestMergeMain_AlreadyInBaseCompletes(t *testing.T) {
	// 上次合入已落地但没存上完成状态：再点合入直接完成，不派子代理
	e := newMergeEnv(t, nil)
	e.commitMain("b.txt", "main\n")
	e.git(e.dir, "merge", "-q", "--no-ff", "-m", "merged", e.task().IntegrationSHA)
	e.wantCompleted(e.merge())
}

// changeInt 在集成分支上再加一个提交，并更新任务锁定的集成提交。
func (e *mergeEnv) changeInt(fn func(wt string)) {
	e.t.Helper()
	wt := filepath.Join(e.t.TempDir(), "int2")
	e.git(e.dir, "worktree", "add", "-q", wt, "wf/merge1/main")
	fn(wt)
	e.git(wt, "add", "-A")
	e.git(wt, "commit", "-q", "-m", "feature 2")
	sha := e.git(wt, "rev-parse", "HEAD")
	e.git(e.dir, "worktree", "remove", "--force", wt)
	if _, err := e.s.workflows.store.update(e.id, 0, func(t *WorkflowTask) error { t.IntegrationSHA = sha; return nil }); err != nil {
		e.t.Fatal(err)
	}
}

func (e *mergeEnv) status() string {
	out, err := wfGitCmd(context.Background(), e.dir, "-c", "core.quotePath=false", "status", "--porcelain")
	if err != nil {
		e.t.Fatal(err)
	}
	return strings.TrimRight(out, "\n")
}

// refused 点合入后应当被拒绝，主线、工作区、暂存区都不变。
func (e *mergeEnv) refused(want string) {
	e.t.Helper()
	head, st := e.git(e.dir, "rev-parse", "main"), e.status()
	_, err := e.s.workflows.mergeMain(context.Background(), e.id, MergeMainReq{Cleanup: true})
	e.wait()
	msg := e.task().LastError
	if e.task().Status != wfTaskAwaitingMerge || !strings.Contains(msg, want) {
		e.t.Fatalf("want refusal containing %q, got status=%s err=%v lastError=%q", want, e.task().Status, err, msg)
	}
	if e.git(e.dir, "rev-parse", "main") != head || e.status() != st {
		e.t.Fatalf("refusal must not touch anything; status now:\n%s", e.status())
	}
	if _, err := os.Stat(filepath.Join(e.dir, ".git", "index.lock")); err == nil {
		e.t.Fatal("index.lock left behind")
	}
}

func TestMergeMain_StagedLayerSurvives(t *testing.T) {
	nine := strings.Replace(mergeBody, "9\n", "nine\n", 1)
	one := func(s string) string { return strings.Replace(s, "1\n", "one\n", 1) }
	t.Run("fully staged stays staged", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.write("a.txt", nine)
		e.git(e.dir, "add", "a.txt")
		e.wantCompleted(e.merge())
		if e.status() != "M  a.txt" || e.read("a.txt") != one(nine) {
			t.Fatalf("status=%q a=%q", e.status(), e.read("a.txt"))
		}
	})
	t.Run("staged and worktree differ", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.write("a.txt", nine)
		e.git(e.dir, "add", "a.txt")
		e.write("a.txt", mergeBody) // 工作区改回去，改动只剩在暂存区
		e.wantCompleted(e.merge())
		if e.status() != "MM a.txt" || e.read("a.txt") != one(mergeBody) {
			t.Fatalf("status=%q a=%q", e.status(), e.read("a.txt"))
		}
		if got := e.git(e.dir, "show", ":a.txt") + "\n"; got != one(nine) {
			t.Fatalf("staged content=%q", got)
		}
	})
	t.Run("unrelated layers with autostash configured", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.git(e.dir, "config", "merge.autoStash", "true")
		e.git(e.dir, "config", "branch.main.mergeOptions", "--squash")
		e.write("b.txt", "staged only\n")
		e.git(e.dir, "add", "b.txt")
		e.write("b.txt", mergeBody)
		e.wantCompleted(e.merge())
		if e.status() != "MM b.txt" || e.git(e.dir, "show", ":b.txt") != "staged only" {
			t.Fatalf("status=%q", e.status())
		}
	})
}

func TestMergeMain_WipFollowsRename(t *testing.T) {
	e := newMergeEnv(t, nil)
	e.changeInt(func(wt string) { e.git(wt, "mv", "a.txt", "renamed.txt") })
	e.write("a.txt", strings.Replace(mergeBody, "9\n", "nine\n", 1))
	e.wantCompleted(e.merge())
	want := strings.Replace(strings.Replace(mergeBody, "1\n", "one\n", 1), "9\n", "nine\n", 1)
	if e.read("renamed.txt") != want || e.status() != " M renamed.txt" {
		t.Fatalf("renamed=%q status=%q", e.read("renamed.txt"), e.status())
	}
}

func TestMergeMain_StagedLayerFollowsRename(t *testing.T) {
	nine := strings.Replace(mergeBody, "9\n", "nine\n", 1)
	one := func(s string) string { return strings.Replace(s, "1\n", "one\n", 1) }
	for name, c := range map[string]struct{ work, status string }{
		"fully staged":       {nine, "M  renamed.txt"},
		"staged only":        {mergeBody, "MM renamed.txt"},
		"both layers differ": {strings.Replace(mergeBody, "9\n", "neuf\n", 1), "MM renamed.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMergeEnv(t, nil)
			e.changeInt(func(wt string) { e.git(wt, "mv", "a.txt", "renamed.txt") })
			e.write("a.txt", nine)
			e.git(e.dir, "add", "a.txt")
			e.write("a.txt", c.work)
			e.wantCompleted(e.merge())
			if e.status() != c.status || e.git(e.dir, "show", ":renamed.txt")+"\n" != one(nine) || e.read("renamed.txt") != one(c.work) {
				t.Fatalf("status=%q index=%q work=%q", e.status(), e.git(e.dir, "show", ":renamed.txt"), e.read("renamed.txt"))
			}
		})
	}
}

func TestMergeMain_PathShapeConflicts(t *testing.T) {
	t.Run("staged file inside a dir that becomes a file", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.changeInt(func(wt string) { _ = os.WriteFile(filepath.Join(wt, "d"), []byte("file\n"), 0o644) })
		_ = os.MkdirAll(filepath.Join(e.dir, "d"), 0o755)
		e.write("d/mine", "mine\n")
		e.git(e.dir, "add", "d/mine")
		e.refused("里面有没提交的内容")
		if e.read("d/mine") != "mine\n" {
			t.Fatal("staged file lost")
		}
	})
	t.Run("staged file where a dir is added", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.changeInt(func(wt string) {
			_ = os.MkdirAll(filepath.Join(wt, "d"), 0o755)
			_ = os.WriteFile(filepath.Join(wt, "d", "x"), []byte("x\n"), 0o644)
		})
		e.write("d", "mine\n")
		e.git(e.dir, "add", "d")
		_ = os.Remove(filepath.Join(e.dir, "d"))
		e.refused("占位冲突")
	})
	t.Run("case-only rename", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.changeInt(func(wt string) {
			e.git(wt, "mv", "b.txt", "tmp")
			e.git(wt, "mv", "tmp", "B.txt")
		})
		e.wantCompleted(e.merge())
		if e.status() != "" || relOnDisk(e.dir, "B.txt") != "B.txt" {
			t.Fatalf("status=%q name=%q", e.status(), relOnDisk(e.dir, "B.txt"))
		}
	})
	t.Run("tracked file whose edit a filter hides", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.git(e.dir, "config", "filter.strip.clean", "sed /^local-/d")
		_ = os.WriteFile(filepath.Join(e.dir, ".git", "info", "attributes"), []byte("*.txt filter=strip\n"), 0o644)
		e.write("a.txt", mergeBody+"local-secret\n")
		e.git(e.dir, "add", "a.txt")
		if e.status() != "" {
			t.Fatal("setup: git should see no change")
		}
		e.refused("内容会变")
		if !strings.Contains(e.read("a.txt"), "local-secret") {
			t.Fatal("local content lost")
		}
	})
	t.Run("clean dir becomes file", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.changeInt(func(wt string) {
			_ = os.Remove(filepath.Join(wt, "b.txt"))
			_ = os.MkdirAll(filepath.Join(wt, "b.txt"), 0o755)
			_ = os.WriteFile(filepath.Join(wt, "b.txt", "x"), []byte("x"), 0o644)
		})
		e.wantCompleted(e.merge())
		if e.read("b.txt/x") != "x" || e.status() != "" {
			t.Fatalf("status=%q", e.status())
		}
	})
	t.Run("tracked file replaced by dir", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		_ = os.Remove(filepath.Join(e.dir, "a.txt"))
		_ = os.MkdirAll(filepath.Join(e.dir, "a.txt"), 0o755)
		e.write("a.txt/precious", "p\n")
		e.refused("不是普通文件")
		if e.read("a.txt/precious") != "p\n" {
			t.Fatal("user file lost")
		}
	})
	t.Run("untracked file where a dir is added", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.changeInt(func(wt string) {
			_ = os.MkdirAll(filepath.Join(wt, "sub"), 0o755)
			_ = os.WriteFile(filepath.Join(wt, "sub", "x"), []byte("x"), 0o644)
		})
		e.write("sub", "mine\n")
		e.refused("占用了合入要新建的目录")
	})
	t.Run("case-only collision", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.write("NEW.txt", "mine\n")
		if _, err := os.Stat(filepath.Join(e.dir, "new.txt")); err != nil {
			t.Skip("case-sensitive filesystem")
		}
		e.refused("只差大小写")
		if e.read("NEW.txt") != "mine\n" {
			t.Fatal("user file lost")
		}
	})
	t.Run("lossy clean filter", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.git(e.dir, "config", "filter.strip.clean", "sed /^local-/d")
		_ = os.WriteFile(filepath.Join(e.dir, ".git", "info", "attributes"), []byte("*.txt filter=strip\n"), 0o644)
		e.write("new.txt", "new\nlocal-only\n")
		e.refused("内容会变")
		if e.read("new.txt") != "new\nlocal-only\n" {
			t.Fatal("user file lost")
		}
	})
}

func TestMergeMain_LandingLocks(t *testing.T) {
	t.Run("rebase of main in a linked worktree", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.git(e.dir, "checkout", "-q", "-b", "other", "main")
		e.commitMain("b.txt", "other\n")
		wt := filepath.Join(t.TempDir(), "wt-main")
		e.git(e.dir, "worktree", "add", "-q", wt, "main")
		_ = os.WriteFile(filepath.Join(wt, "b.txt"), []byte("mine\n"), 0o644)
		e.git(wt, "commit", "-qam", "main b")
		_, _ = wfGitCmd(context.Background(), wt, wfMergeIdentity("rebase", "other")...)
		e.agent = func(int, string, string) string { return "ok" }
		e.refused("正在 rebase main")
	})
	t.Run("unrelated operation elsewhere does not block", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.git(e.dir, "checkout", "-q", "-b", "x", "main")
		e.commitMain("b.txt", "x\n")
		e.git(e.dir, "checkout", "-q", "-b", "y", "main")
		e.commitMain("b.txt", "y\n")
		_, _ = wfGitCmd(context.Background(), e.dir, wfMergeIdentity("merge", "x")...)
		e.wantCompleted(e.merge())
	})
	t.Run("stale and foreign index locks", func(t *testing.T) {
		old := wfIndexLockWait
		wfIndexLockWait = 200 * time.Millisecond
		defer func() { wfIndexLockWait = old }()
		e := newMergeEnv(t, nil)
		lock := filepath.Join(e.dir, ".git", "index.lock")
		_ = os.WriteFile(lock, nil, 0o644)
		if _, err := e.s.workflows.mergeMain(context.Background(), e.id, MergeMainReq{}); err == nil || !strings.Contains(err.Error(), "别的 git 操作") {
			t.Fatalf("foreign lock: %v", err)
		}
		if _, err := os.Stat(lock); err != nil {
			t.Fatal("foreign lock must be kept")
		}
		_ = os.WriteFile(lock, []byte("rcweb 999999\n"), 0o644)
		e.wantCompleted(e.merge())
	})
	t.Run("main checked out twice", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.git(e.dir, "worktree", "add", "-q", "-f", filepath.Join(t.TempDir(), "again"), "main")
		e.refused("同时被多个工作区检出")
	})
	t.Run("git is locked out while landing", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		g, ctx := e.s.workflows.git, context.Background()
		_, unlock, err := g.lockIndex(ctx, e.dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := wfGitCmd(ctx, e.dir, wfMergeIdentity("commit", "--allow-empty", "-m", "x")...); err == nil {
			t.Fatal("commit must fail while the index is locked")
		}
		tx, err := g.prepareRef(ctx, e.dir, "refs/heads/main", e.task().IntegrationSHA, e.task().BaseSHA, "x")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := wfGitCmd(ctx, e.dir, "update-ref", "refs/heads/main", e.task().IntegrationSHA); err == nil {
			t.Fatal("ref must be locked while prepared")
		}
		// switch -c 不经过 index.lock，要靠事务对 HEAD 的锁
		if _, err := wfGitCmd(ctx, e.dir, "switch", "-c", "sneaky"); err == nil {
			t.Fatal("switch -c must fail while the ref transaction is prepared")
		}
		tx.close()
		unlock()
		if e.git(e.dir, "rev-parse", "main") != e.task().BaseSHA {
			t.Fatal("abandoned transaction moved main")
		}
	})
}

func TestMergeMain_InterruptedLandingHealsOnRetry(t *testing.T) {
	// 模拟落地写了一半就被杀：工作区里已有部分合入内容，索引和主线没动，用户改动也在
	e := newMergeEnv(t, nil)
	e.write("a.txt", strings.Replace(strings.Replace(mergeBody, "1\n", "one\n", 1), "9\n", "nine\n", 1))
	e.write("new.txt", "new\n")
	e.wantCompleted(e.merge())
	if e.status() != " M a.txt" || !strings.Contains(e.read("a.txt"), "nine") {
		t.Fatalf("status=%q", e.status())
	}

	// 文件换目录换到一半：磁盘和索引都已经是合入后的样子，只差主线引用
	e = newMergeEnv(t, nil)
	e.changeInt(func(wt string) {
		_ = os.Remove(filepath.Join(wt, "b.txt"))
		_ = os.MkdirAll(filepath.Join(wt, "b.txt"), 0o755)
		_ = os.WriteFile(filepath.Join(wt, "b.txt", "x"), []byte("x\n"), 0o644)
	})
	e.git(e.dir, "read-tree", "-m", "-u", "HEAD", e.task().IntegrationSHA)
	_ = os.WriteFile(filepath.Join(e.dir, ".git", "index.lock"), []byte("rcweb 999999\n"), 0o644)
	e.wantCompleted(e.merge())
	if e.status() != "" || e.read("b.txt/x") != "x\n" || e.task().MergeWipRef != "" {
		t.Fatalf("status=%q", e.status())
	}
}

func TestSwapSet_AllOrNothing(t *testing.T) {
	dir := t.TempDir()
	put := func(rel, text string) {
		full := filepath.Join(dir, rel)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	state := func(rel string) diskState {
		st, err := readDiskState(filepath.Join(dir, rel))
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	put("edit", "old\n")
	put("gone", "old\n")
	put("d/x", "old\n")
	put("raced", "old\n")
	plan := func(paths ...string) *wfSwapSet {
		set := &wfSwapSet{dir: dir, stage: filepath.Join(dir, ".stage")}
		for _, p := range paths {
			w := wfSwap{path: p, want: state(p)}
			if p == "d" {
				w.want, w.late = "", true
			}
			if p != "gone" && p != "d/x" {
				put(".stage/new/"+p, "new "+p+"\n")
				w.next = state(".stage/new/" + p)
			}
			set.swaps = append(set.swaps, w)
		}
		return set
	}
	before := map[string]diskState{}
	all := []string{"edit", "gone", "d/x", "raced", "add/new"}
	for _, p := range all {
		before[p] = state(p)
	}

	// 计划做好之后用户又动了一个文件：全部撤回，用户的新内容留着
	for name, disturb := range map[string]func(){
		"saved again":       func() { put("raced", "user\n") },
		"replaced by a dir": func() { _ = os.Remove(filepath.Join(dir, "raced")); put("raced/precious", "p\n") },
		"made executable":   func() { _ = os.Chmod(filepath.Join(dir, "raced"), 0o755) },
		"deleted":           func() { _ = os.Remove(filepath.Join(dir, "raced")) },
	} {
		set := plan("edit", "gone", "d/x", "d", "add/new", "raced")
		disturb()
		mine := state("raced")
		err := set.apply()
		if !errors.Is(err, errWfRaced) || set.keep {
			t.Fatalf("%s: err=%v keep=%v", name, err, set.keep)
		}
		for _, p := range all[:3] {
			if state(p) != before[p] {
				t.Fatalf("%s: %s not restored", name, p)
			}
		}
		if state("raced") != mine || state("add/new") != "" {
			t.Fatalf("%s: raced=%q add=%q", name, state("raced"), state("add/new"))
		}
		if name == "replaced by a dir" && state("raced/precious") == "" {
			t.Fatal("content of the new directory was lost")
		}
		_ = os.RemoveAll(filepath.Join(dir, ".stage"))
		_ = os.RemoveAll(filepath.Join(dir, "raced"))
		put("raced", "old\n")
	}

	set := plan("edit", "gone", "d/x", "d", "add/new")
	if err := set.apply(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "d")); string(b) != "new d\n" || state("gone") != "" || state("edit") == before["edit"] {
		t.Fatal("swap incomplete")
	}
	if late := set.lateWrites(); len(late) != 0 {
		t.Fatalf("late=%v", late)
	}
	put(".stage/old/0-edit", "written through an old handle\n")
	if late := set.lateWrites(); len(late) != 1 {
		t.Fatalf("late=%v", late)
	}
}

func TestMergeMain_FailedRefUpdateRollsBack(t *testing.T) {
	e := newMergeEnv(t, nil)
	e.write("a.txt", strings.Replace(mergeBody, "9\n", "nine\n", 1))
	e.write("b.txt", "staged\n")
	e.git(e.dir, "add", "b.txt")
	st := e.status()
	// 主线的 reflog 写不进去，引用事务会在提交时失败
	log := filepath.Join(e.dir, ".git", "logs", "refs", "heads", "main")
	_ = os.Remove(log)
	_ = os.MkdirAll(log, 0o755)
	_ = os.WriteFile(filepath.Join(log, "x"), []byte("x"), 0o644)
	base := e.git(e.dir, "rev-parse", "main")
	tk := e.merge()
	if tk.Status != wfTaskAwaitingMerge || tk.LastError == "" {
		t.Fatalf("status=%s err=%q", tk.Status, tk.LastError)
	}
	if e.status() != st || e.git(e.dir, "rev-parse", "main") != base || e.read("new.txt") == "new\n" {
		t.Fatalf("not rolled back:\n%s", e.status())
	}
	_ = os.RemoveAll(log)
	e.wantCompleted(e.merge())
}

func TestMergeMain_AmendedMainIsNotReintroduced(t *testing.T) {
	var e *mergeEnv
	e = newMergeEnv(t, func(n int, wt, _ string) string {
		if n == 1 {
			e.git(e.dir, "rm", "-q", "obsolete.txt")
			e.write("b.txt", "amended\n")
			e.git(e.dir, "commit", "-q", "-a", "--amend", "-m", "amended")
		}
		return "ok"
	})
	old := e.commitMain("obsolete.txt", "x\n")
	e.wantCompleted(e.merge())
	if strings.Contains(e.git(e.dir, "ls-files"), "obsolete.txt") || strings.Contains(e.git(e.dir, "log", "--format=%H", "main"), old) {
		t.Fatal("replaced commit came back")
	}
}

func TestMergeMain_StatOnlyChangesAndRacyEdits(t *testing.T) {
	e := newMergeEnv(t, nil)
	e.git(e.dir, "status")
	e.write("a.txt", mergeBody) // 内容没变，只有时间戳变了
	e.write("c.txt", strings.Replace(mergeBody, "5", "X", 1))
	e.wantCompleted(e.merge())
	if e.status() != " M c.txt" {
		t.Fatalf("status=%q", e.status())
	}
}

func TestMergeMain_AgentResultChecks(t *testing.T) {
	t.Run("dropped wip is questioned", func(t *testing.T) {
		e := newMergeEnv(t, func(n int, wt, prompt string) string {
			if n == 1 {
				resolveWith(t, wt, "a.txt", strings.Replace(mergeBody, "1\n", "one\n", 1)) // 只留合入版本
			} else {
				if !strings.Contains(prompt, "没有留下来") {
					t.Errorf("prompt=%s", prompt)
				}
				resolveWith(t, wt, "a.txt", "both\n")
			}
			return "ok"
		})
		e.write("a.txt", strings.Replace(mergeBody, "1\n", "uno\n", 1))
		e.wantCompleted(e.merge())
		if e.read("a.txt") != "both\n" {
			t.Fatalf("a=%q", e.read("a.txt"))
		}
	})
	t.Run("binary wip keeps the user's version", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.changeInt(func(wt string) { _ = os.WriteFile(filepath.Join(wt, "new.txt"), []byte("\x00feature"), 0o644) })
		e.write("new.txt", "\x00user")
		e.wantCompleted(e.merge())
		if e.read("new.txt") != "\x00user" || e.status() != " M new.txt" {
			t.Fatalf("new=%q status=%q", e.read("new.txt"), e.status())
		}
	})
	t.Run("self-committed markers and leftovers are caught", func(t *testing.T) {
		var e *mergeEnv
		e = newMergeEnv(t, func(n int, wt, prompt string) string {
			switch n {
			case 1:
				for i := range 41 {
					_ = os.WriteFile(filepath.Join(wt, fmt.Sprintf("junk%02d.bin", i)), []byte("x"), 0o644)
				}
				_ = os.WriteFile(filepath.Join(wt, "c.txt"), []byte("rebuilt\n"), 0o644)
				e.git(wt, "add", "-A")
				e.git(wt, "commit", "-q", "--no-verify", "-m", "agent commit")
			case 2:
				if !strings.Contains(prompt, "冲突标记") {
					t.Errorf("markers not reported: %s", prompt)
				}
				resolveWith(t, wt, "说明.txt", "both\n")
			default: // 只处理引擎列出来的
				for _, line := range strings.Split(prompt, "\n") {
					p := strings.TrimPrefix(line, "- ")
					if strings.HasPrefix(p, "junk") {
						e.git(wt, "rm", "-q", "-f", p)
					} else if p == "c.txt" {
						resolveWith(t, wt, p, mergeBody)
					}
				}
			}
			return "ok"
		})
		e.changeInt(func(wt string) { _ = os.WriteFile(filepath.Join(wt, "说明.txt"), []byte("int\n"), 0o644) })
		main := e.commitMain("说明.txt", "main\n")
		intSHA := e.task().IntegrationSHA
		e.wantCompleted(e.merge())
		if e.read("说明.txt") != "both\n" || e.read("c.txt") != mergeBody || strings.Contains(e.git(e.dir, "log", "--name-only", "--format=", "main"), "junk") {
			t.Fatal("leftovers reached main or its history")
		}
		if got := e.git(e.dir, "log", "-1", "--format=%P", "main"); got != main+" "+intSHA {
			t.Fatalf("merge parents=%s", got)
		}
	})
	t.Run("test side effects stay out of main", func(t *testing.T) {
		e := newMergeEnv(t, func(n int, wt, _ string) string {
			if n == 1 {
				resolveWith(t, wt, "a.txt", "broken\n")
			} else {
				resolveWith(t, wt, "a.txt", "fixed\n")
			}
			return "ok"
		})
		_, _ = e.s.workflows.store.update(e.id, 0, func(t *WorkflowTask) error {
			t.RoleConfig.TestSteps = []CommandStep{{Argv: []string{"sh", "-c", "echo gen > c.txt; echo gen > cover.out; grep -q fixed a.txt"}, TimeoutSeconds: 10}}
			return nil
		})
		e.commitMain("a.txt", "main\n")
		e.write("b.txt", "wip\n")
		e.wantCompleted(e.merge())
		if e.read("c.txt") != mergeBody || e.status() != " M b.txt" || strings.Contains(e.git(e.dir, "ls-files"), "cover.out") {
			t.Fatalf("c=%q status=%q", e.read("c.txt"), e.status())
		}
	})
}

func TestMergeMain_KeepsWorkItDoesNotOwn(t *testing.T) {
	var e *mergeEnv
	e = newMergeEnv(t, func(n int, wt, _ string) string {
		if n == 1 {
			return "BLOCKED"
		}
		// 处理期间有人往集成分支加了提交
		other := filepath.Join(t.TempDir(), "w")
		e.git(e.dir, "worktree", "add", "-q", other, "wf/merge1/main")
		e.git(other, "commit", "-q", "--allow-empty", "-m", "late work")
		e.git(e.dir, "worktree", "remove", other)
		resolveWith(t, wt, "a.txt", "ok\n")
		return "ok"
	})
	e.commitMain("a.txt", "main\n")
	e.merge()
	base := e.s.workflows.git.worktreeBase(e.s.cfg.Root, "demo-app", "merge1")
	entries, _ := os.ReadDir(base)
	if len(entries) != 1 {
		t.Fatalf("expected the failed merge worktree to be kept, got %v", entries)
	}
	kept := filepath.Join(base, entries[0].Name(), "manual.txt")
	_ = os.WriteFile(kept, []byte("by hand\n"), 0o644)
	tk := e.merge()
	if tk.Status != wfTaskCompleted || !strings.Contains(tk.CleanupWarning, "又有新提交") {
		t.Fatalf("status=%s warning=%q", tk.Status, tk.CleanupWarning)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatal("manual work in the earlier merge worktree was deleted")
	}
	if e.git(e.dir, "log", "-1", "--format=%s", "wf/merge1/main") != "late work" {
		t.Fatal("integration branch lost")
	}
}

func TestMergeMain_KeepsManualWorkInFailedScene(t *testing.T) {
	e := newMergeEnv(t, func(n int, wt, _ string) string {
		if n == 1 {
			return "BLOCKED"
		}
		resolveWith(t, wt, "a.txt", "ok\n")
		return "ok"
	})
	e.commitMain("a.txt", "main\n")
	e.merge()
	base := e.s.workflows.git.worktreeBase(e.s.cfg.Root, "demo-app", "merge1")
	entries, _ := os.ReadDir(base)
	kept := filepath.Join(base, entries[0].Name(), "manual.txt")
	_ = os.WriteFile(kept, []byte("by hand\n"), 0o644)
	tk := e.merge()
	if tk.Status != wfTaskCompleted || !strings.Contains(tk.CleanupWarning, entries[0].Name()) {
		t.Fatalf("status=%s warning=%q", tk.Status, tk.CleanupWarning)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatal("manual work in the earlier merge worktree was deleted")
	}
	if strings.Contains(e.git(e.dir, "branch"), "wf/merge1/main") {
		t.Fatal("merged integration branch should be cleaned up")
	}
}

func TestMergeMain_IgnoresHooksAndSigning(t *testing.T) {
	e := newMergeEnv(t, func(n int, wt, _ string) string {
		resolveWith(t, wt, "a.txt", fmt.Sprintf("ok %d\n", n))
		return "ok"
	})
	e.commitMain("a.txt", "main\n")
	e.write("a.txt", "wip\n")
	hooks := filepath.Join(e.dir, ".git", "hooks")
	_ = os.MkdirAll(hooks, 0o755)
	for _, h := range []string{"commit-msg", "prepare-commit-msg", "pre-merge-commit", "post-checkout"} {
		_ = os.WriteFile(filepath.Join(hooks, h), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	}
	e.git(e.dir, "config", "commit.gpgSign", "true")
	e.git(e.dir, "config", "gpg.program", "/nonexistent")
	e.wantCompleted(e.merge())
}

func TestMergeMain_RewrittenBase(t *testing.T) {
	t.Run("amended", func(t *testing.T) {
		e := newMergeEnv(t, func(int, string, string) string { return "ok" })
		old := e.task().BaseSHA
		e.git(e.dir, "rm", "-q", "b.txt")
		e.git(e.dir, "commit", "-q", "--amend", "-m", "base without b")
		amended := e.git(e.dir, "rev-parse", "HEAD")
		e.wantCompleted(e.merge())
		if _, err := os.Stat(filepath.Join(e.dir, "b.txt")); err == nil || strings.Contains(e.git(e.dir, "log", "--format=%H", "main"), old) {
			t.Fatal("the commit the user amended away came back")
		}
		if e.git(e.dir, "log", "-1", "--format=%P", "main") != amended || e.read("new.txt") != "new\n" || !strings.HasPrefix(e.read("a.txt"), "one\n") {
			t.Fatal("task changes missing")
		}
	})
	t.Run("rewound", func(t *testing.T) {
		e := newMergeEnv(t, func(n int, wt, _ string) string {
			resolveWith(t, wt, "a.txt", "one\n") // a.txt 随被撤掉的提交消失了，集成分支又改过它
			return "ok"
		})
		e.git(e.dir, "reset", "-q", "--hard", "HEAD~1")
		e.wantCompleted(e.merge())
		if got := e.git(e.dir, "ls-files"); got != "README.md\na.txt\nnew.txt" {
			t.Fatalf("files=%q", got)
		}
	})
}

func TestMergeMain_UserMergesMeanwhile(t *testing.T) {
	var e *mergeEnv
	e = newMergeEnv(t, func(n int, wt, _ string) string {
		e.git(e.dir, "merge", "-q", "--no-ff", "-m", "by hand", e.task().IntegrationSHA)
		return "ok"
	})
	e.commitMain("b.txt", "main\n")
	e.wantCompleted(e.merge())
	if e.turns.Load() != 1 || e.git(e.dir, "log", "-1", "--format=%s", "main") != "by hand" {
		t.Fatalf("turns=%d head=%s", e.turns.Load(), e.git(e.dir, "log", "-1", "--format=%s", "main"))
	}
}

func TestMergeMain_ResumesFinishedMerge(t *testing.T) {
	old := wfIndexLockWait
	wfIndexLockWait = 200 * time.Millisecond
	defer func() { wfIndexLockWait = old }()
	var e *mergeEnv
	e = newMergeEnv(t, func(n int, wt, _ string) string {
		resolveWith(t, wt, "a.txt", fmt.Sprintf("attempt %d\n", n))
		_ = os.WriteFile(filepath.Join(e.dir, ".git", "index.lock"), nil, 0o644) // 落地时有别的 git 占着
		return "ok"
	})
	e.commitMain("a.txt", "main\n")
	if tk := e.merge(); tk.Status != wfTaskAwaitingMerge || !strings.Contains(tk.LastError, "别的 git 操作") {
		t.Fatalf("status=%s err=%q", tk.Status, tk.LastError)
	}
	_ = os.Remove(filepath.Join(e.dir, ".git", "index.lock"))
	// 模拟上次还换到了一半：磁盘和索引已是合入后的内容
	ready := e.task().MergeReady
	e.git(e.dir, "read-tree", "-m", "-u", "HEAD", ready.SHA)
	tk := e.merge()
	e.wantCompleted(tk)
	if e.turns.Load() != 1 || e.read("a.txt") != "attempt 1\n" || e.status() != "" || !strings.Contains(tk.MergeSummary, "冲突文件") {
		t.Fatalf("turns=%d a=%q status=%q summary=%q", e.turns.Load(), e.read("a.txt"), e.status(), tk.MergeSummary)
	}
	if e.git(e.dir, "for-each-ref", "refs/rcweb/merge") != "" {
		t.Fatal("candidate ref left behind")
	}
}

func TestMergeMain_RawFactsDecide(t *testing.T) {
	t.Run("kept local copy of an untracked file", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.changeInt(func(wt string) { e.git(wt, "rm", "-q", "b.txt") })
		e.git(e.dir, "rm", "-q", "--cached", "b.txt")
		e.wantCompleted(e.merge())
		if e.read("b.txt") != mergeBody {
			t.Fatal("local copy was deleted")
		}
	})
	t.Run("line endings are the user's change", func(t *testing.T) {
		e := newMergeEnv(t, func(n int, wt, _ string) string {
			resolveWith(t, wt, "a.txt", "crlf\r\n")
			return "ok"
		})
		crlf := strings.ReplaceAll(mergeBody, "\n", "\r\n")
		e.write("a.txt", crlf)
		tk := e.merge()
		e.wantCompleted(tk)
		if e.read("a.txt") != "crlf\r\n" || e.git(e.dir, "show", tk.MergeWipRef+":a.txt")+"\r\n" != crlf && e.git(e.dir, "show", tk.MergeWipRef+":a.txt") == "" {
			t.Fatalf("a=%q", e.read("a.txt"))
		}
	})
	t.Run("git normalizes line endings", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		_ = os.WriteFile(filepath.Join(e.dir, ".git", "info", "attributes"), []byte("*.txt text=auto\n"), 0o644)
		e.write("a.txt", strings.ReplaceAll(mergeBody, "\n", "\r\n"))
		e.wantCompleted(e.merge())
	})
	t.Run("parent directory replaced by a symlink", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		_ = os.MkdirAll(filepath.Join(e.dir, "d"), 0o755)
		e.commitMain("d/x", "x\n")
		_, _ = e.s.workflows.store.update(e.id, 0, func(t *WorkflowTask) error { return nil })
		e.git(e.dir, "branch", "-f", "wf/merge1/main", "main")
		e.changeInt(func(wt string) { e.git(wt, "rm", "-q", "d/x") })
		outside := filepath.Join(t.TempDir(), "other")
		if err := os.Rename(filepath.Join(e.dir, "d"), outside); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(e.dir, "d")); err != nil {
			t.Fatal(err)
		}
		e.wantCompleted(e.merge())
		if b, _ := os.ReadFile(filepath.Join(outside, "x")); string(b) != "x\n" || linkedParent(e.dir, "d/x") != "d" {
			t.Fatal("followed the user's symlink")
		}
	})
	t.Run("user file named like the staging dir", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.write(".rc-wf", "mine\n")
		e.refused(".rc-wf")
		if e.read(".rc-wf") != "mine\n" {
			t.Fatal("user file removed")
		}
	})
	t.Run("directory case rename", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		_ = os.MkdirAll(filepath.Join(e.dir, "Sub"), 0o755)
		e.commitMain("Sub/Foo.txt", "v1\n")
		e.git(e.dir, "branch", "-f", "wf/merge1/main", "main")
		e.changeInt(func(wt string) {
			e.git(wt, "mv", "Sub", "tmp")
			_ = os.MkdirAll(filepath.Join(wt, "sub"), 0o755)
			e.git(wt, "mv", "tmp/Foo.txt", "sub/foo.txt")
			_ = os.WriteFile(filepath.Join(wt, "sub", "foo.txt"), []byte("v2\n"), 0o644)
		})
		e.wantCompleted(e.merge())
		if e.read("sub/foo.txt") != "v2\n" || relOnDisk(e.dir, "sub/foo.txt") != "sub/foo.txt" || e.status() != "" {
			t.Fatalf("foo=%q rel=%q status=%q", e.read("sub/foo.txt"), relOnDisk(e.dir, "sub/foo.txt"), e.status())
		}
	})
	t.Run("staged content survives a case rename", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.changeInt(func(wt string) {
			e.git(wt, "mv", "b.txt", "tmp")
			e.git(wt, "mv", "tmp", "B.txt")
		})
		sha := strings.TrimSpace(func() string {
			out, _ := wfGitIO(context.Background(), e.dir, nil, []byte("precious\n"), "hash-object", "-w", "--stdin")
			return out
		}())
		e.git(e.dir, "update-index", "--force-remove", "b.txt")
		e.git(e.dir, "update-index", "--add", "--cacheinfo", "100644,"+sha+",B.txt")
		before := e.git(e.dir, "ls-files", "-s")
		_, _ = e.s.workflows.mergeMain(context.Background(), e.id, MergeMainReq{})
		e.wait()
		if e.task().Status == wfTaskCompleted || e.git(e.dir, "ls-files", "-s") != before {
			t.Fatalf("status=%s index:\n%s", e.task().Status, e.git(e.dir, "ls-files", "-s"))
		}
	})
}

func TestMergeMain_RenameConflictLayers(t *testing.T) {
	t.Run("binary follows the rename", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		body := "\x00" + strings.Repeat("payload ", 200)
		e.commitMain("logo", body+"end")
		e.git(e.dir, "branch", "-f", "wf/merge1/main", "main")
		e.changeInt(func(wt string) {
			e.git(wt, "mv", "logo", "brand")
			_ = os.WriteFile(filepath.Join(wt, "brand"), []byte(body+"theirs"), 0o644)
		})
		e.write("logo", body+"mine")
		e.wantCompleted(e.merge())
		if e.read("brand") != body+"mine" || e.status() != " M brand" {
			t.Fatalf("status=%q", e.status())
		}
	})
	t.Run("unstaged text does not slip into the index", func(t *testing.T) {
		e := newMergeEnv(t, func(n int, wt, prompt string) string {
			layer := "work"
			if strings.Contains(prompt, "暂存区里有") {
				layer = "staged"
			}
			resolveWith(t, wt, "renamed.txt", "one+"+layer+mergeBody[1:])
			return "ok"
		})
		e.changeInt(func(wt string) { e.git(wt, "mv", "a.txt", "renamed.txt") })
		e.write("a.txt", "staged"+mergeBody[1:])
		e.git(e.dir, "add", "a.txt")
		e.write("a.txt", "work"+mergeBody[1:])
		e.wantCompleted(e.merge())
		if e.status() != "MM renamed.txt" || !strings.HasPrefix(e.git(e.dir, "show", ":renamed.txt"), "one+staged") || !strings.HasPrefix(e.read("renamed.txt"), "one+work") {
			t.Fatalf("status=%q", e.status())
		}
	})
}

func TestMergeMain_ConfirmationsAndTests(t *testing.T) {
	t.Run("confirmation covers the content, tests see the candidate", func(t *testing.T) {
		var asked atomic.Int32
		e := newMergeEnv(t, func(n int, wt, prompt string) string {
			if strings.Contains(prompt, "不在冲突列表里") {
				asked.Add(1)
				return "keep"
			}
			resolveWith(t, wt, "a.txt", map[bool]string{true: "usable\n", false: "broken\n"}[n > 2])
			resolveWith(t, wt, "c.txt", fmt.Sprintf("adapted %d\n", n))
			return "ok"
		})
		_, _ = e.s.workflows.store.update(e.id, 0, func(t *WorkflowTask) error {
			t.RoleConfig.TestSteps = []CommandStep{{Argv: []string{"git", "grep", "-q", "usable", "HEAD", "--", "a.txt"}, TimeoutSeconds: 10}}
			return nil
		})
		e.commitMain("a.txt", "usable main\n")
		tk := e.merge()
		e.wantCompleted(tk)
		if e.read("a.txt") != "usable\n" || asked.Load() != 2 || !strings.Contains(tk.MergeSummary, "c.txt") {
			t.Fatalf("a=%q asked=%d summary=%q", e.read("a.txt"), asked.Load(), tk.MergeSummary)
		}
	})
	t.Run("markers after a very long line", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "f")
		_ = os.WriteFile(p, []byte(strings.Repeat("x", 3<<20)+" <<<<<<< not at line start\n>>>>>>> theirs\n"), 0o644)
		if !fileHasConflictMarkers(p) {
			t.Fatal("missed")
		}
		_ = os.WriteFile(p, []byte(strings.Repeat("<", 3<<20)[:0]+"a <<<<<<<\n"), 0o644)
		if fileHasConflictMarkers(p) {
			t.Fatal("false positive")
		}
	})
}

func TestMergeMain_CleanupKeepsTakenOverWorktree(t *testing.T) {
	e := newMergeEnv(t, nil)
	e.git(e.dir, "checkout", "-q", "-b", "elsewhere")
	wt := filepath.Join(e.s.workflows.git.worktreeBase(e.s.cfg.Root, "demo-app", "merge1"), "_integration")
	e.git(e.dir, "worktree", "add", "-q", wt, "main")
	_ = os.WriteFile(filepath.Join(wt, "c.txt"), []byte("mine\n"), 0o644)
	tk := e.merge()
	if tk.Status != wfTaskCompleted || !strings.Contains(tk.CleanupWarning, "_integration") {
		t.Fatalf("status=%s warning=%q", tk.Status, tk.CleanupWarning)
	}
	if b, _ := os.ReadFile(filepath.Join(wt, "c.txt")); string(b) != "mine\n" {
		t.Fatal("the worktree the user took over was deleted")
	}
}

func relOnDisk(dir, p string) string { return (&wfDisk{dir: dir, lists: map[string][]string{}}).rel(p) }

func TestMergeMain_OnlyStagedContentCounts(t *testing.T) {
	t.Run("a test run rewrites a resolved file", func(t *testing.T) {
		e := newMergeEnv(t, func(n int, wt, prompt string) string {
			if n == 1 {
				resolveWith(t, wt, "a.txt", "resolved\n")
				_ = os.WriteFile(filepath.Join(wt, "a.txt"), []byte("TEST_FIXTURE\n"), 0o644)
			} else if !strings.Contains(prompt, "没有 git add") {
				t.Errorf("prompt=%s", prompt)
			}
			return "ok"
		})
		e.commitMain("a.txt", "main\n")
		e.wantCompleted(e.merge())
		if e.read("a.txt") != "resolved\n" {
			t.Fatalf("a=%q", e.read("a.txt"))
		}
	})
	t.Run("a clean filter on main does not rewrite merged files", func(t *testing.T) {
		e := newMergeEnv(t, func(int, string, string) string { return "ok" })
		e.commitMain(".gitattributes", "a.txt filter=strip\n")
		e.git(e.dir, "config", "filter.strip.clean", "sed /^one/d")
		e.wantCompleted(e.merge())
		if got := e.git(e.dir, "show", "main:a.txt"); !strings.HasPrefix(got, "one\n") {
			t.Fatalf("committed=%q", got)
		}
	})
	t.Run("ignored leftovers do not fake a pass", func(t *testing.T) {
		e := newMergeEnv(t, func(int, string, string) string { return "ok" })
		_, _ = e.s.workflows.store.update(e.id, 0, func(t *WorkflowTask) error {
			t.RoleConfig.TestSteps = []CommandStep{{Argv: []string{"sh", "-c", "test -e out.bin && exit 0; echo partial > out.bin; exit 1"}, TimeoutSeconds: 10}}
			return nil
		})
		e.commitMain(".gitignore", "out.bin\n")
		if tk := e.merge(); tk.Status != wfTaskAwaitingMerge || !strings.Contains(tk.LastError, "测试失败") {
			t.Fatalf("status=%s err=%q", tk.Status, tk.LastError)
		}
	})
}

func TestMergeMain_WorktreeLayerKeepsReverts(t *testing.T) {
	// 暂存了和任务相同的修改，又在磁盘上改了回去：合入后磁盘上仍然是改回去的样子
	e := newMergeEnv(t, nil)
	e.write("a.txt", strings.Replace(strings.Replace(mergeBody, "1\n", "one\n", 1), "9\n", "stage\n", 1))
	e.git(e.dir, "add", "a.txt")
	want := strings.Replace(mergeBody, "9\n", "stage\n", 1)
	e.write("a.txt", want)
	e.wantCompleted(e.merge())
	if e.status() != "MM a.txt" || e.read("a.txt") != want {
		t.Fatalf("status=%q a=%q", e.status(), e.read("a.txt"))
	}
}

func TestMergeMain_CaseAliases(t *testing.T) {
	fold := func(e *mergeEnv) {
		if _, err := os.Stat(filepath.Join(e.dir, "A.TXT")); err != nil {
			t.Skip("case-sensitive filesystem")
		}
	}
	t.Run("already renamed on disk", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		fold(e)
		e.changeInt(func(wt string) {
			e.git(wt, "mv", "b.txt", "tmp")
			e.git(wt, "mv", "tmp", "B.txt")
		})
		if err := os.Rename(filepath.Join(e.dir, "b.txt"), filepath.Join(e.dir, "B.txt")); err != nil {
			t.Fatal(err)
		}
		e.wantCompleted(e.merge())
		if e.read("B.txt") != mergeBody || e.status() != "" {
			t.Fatalf("status=%q", e.status())
		}
	})
	t.Run("branch checked out under another case", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		fold(e)
		e.git(e.dir, "switch", "-q", "-c", "other")
		e.git(e.dir, "switch", "-q", "Main")
		e.refused("只差大小写")
	})
}

func TestMergeMain_EmptyDirInTheWay(t *testing.T) {
	e := newMergeEnv(t, nil)
	_ = os.MkdirAll(filepath.Join(e.dir, "new.txt", "deep", "er"), 0o755)
	e.wantCompleted(e.merge())
	if e.read("new.txt") != "new\n" {
		t.Fatal("new.txt missing")
	}
}

func TestMergeMain_KeptCopyInTheWay(t *testing.T) {
	// 用户 git rm --cached 留下本地副本，合入又要用这个位置放别的东西：当场说明，不反复重试
	t.Run("dir becomes file", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		_ = os.MkdirAll(filepath.Join(e.dir, "d"), 0o755)
		e.commitMain("d/x", "x\n")
		e.git(e.dir, "branch", "-f", "wf/merge1/main", "main")
		e.changeInt(func(wt string) {
			e.git(wt, "rm", "-q", "d/x")
			_ = os.WriteFile(filepath.Join(wt, "d"), []byte("file\n"), 0o644)
		})
		e.git(e.dir, "rm", "-q", "--cached", "d/x")
		e.refused("里面有没提交的内容")
	})
	t.Run("file becomes dir", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.changeInt(func(wt string) {
			_ = os.Remove(filepath.Join(wt, "b.txt"))
			_ = os.MkdirAll(filepath.Join(wt, "b.txt"), 0o755)
			_ = os.WriteFile(filepath.Join(wt, "b.txt", "x"), []byte("x"), 0o644)
		})
		e.git(e.dir, "rm", "-q", "--cached", "b.txt")
		e.refused("占用了合入要新建的目录")
	})
	t.Run("file and symlink", func(t *testing.T) {
		e := newMergeEnv(t, nil)
		e.changeInt(func(wt string) {
			_ = os.Remove(filepath.Join(wt, "b.txt"))
			_ = os.Symlink("a.txt", filepath.Join(wt, "b.txt"))
		})
		e.write("b.txt", "\x00mine")
		e.refused("换了类型")
	})
}

func TestMergeMain_TakenOverMergeWorktree(t *testing.T) {
	var e *mergeEnv
	var scene string
	started, release := make(chan struct{}), make(chan struct{})
	e = newMergeEnv(t, func(n int, wt, _ string) string {
		scene = wt
		close(started)
		<-release
		return "ok"
	})
	e.commitMain("a.txt", "main\n")
	e.git(e.dir, "checkout", "-q", "-b", "elsewhere")
	if _, err := e.s.workflows.mergeMain(context.Background(), e.id, MergeMainReq{}); err != nil {
		t.Fatal(err)
	}
	<-started
	e.git(scene, "merge", "--abort")
	e.git(scene, "switch", "-q", "main")
	_ = os.WriteFile(filepath.Join(scene, "manual.txt"), []byte("by hand\n"), 0o644)
	time.AfterFunc(50*time.Millisecond, func() { close(release) })
	if _, err := e.s.workflows.controlTask(e.id, "stop_merge"); err != nil {
		t.Fatal(err)
	}
	warn, err := e.s.workflows.deleteTask(context.Background(), e.id, true)
	if err != nil || !strings.Contains(warn, filepath.Base(scene)) {
		t.Fatalf("warn=%q err=%v", warn, err)
	}
	if _, err := os.Stat(filepath.Join(scene, "manual.txt")); err != nil {
		t.Fatal("the user's worktree was deleted")
	}
}

func TestSnapshotRejectsFilesThatChangedSincePlanning(t *testing.T) {
	e := newMergeEnv(t, nil)
	g, ctx := e.s.workflows.git, context.Background()
	e.write("a.txt", "v1\n")
	pl, err := g.planLanding(ctx, e.dir, e.task().BaseSHA, e.task().IntegrationSHA)
	if err != nil {
		t.Fatal(err)
	}
	e.write("a.txt", "v2\n")
	if _, err := g.snapshotWip(ctx, e.dir, e.task().BaseSHA, "merge1", pl); !errors.Is(err, errWfBaseMoved) {
		t.Fatalf("err=%v", err)
	}
}

func TestMergeMain_StopWhileWaitingForUserGit(t *testing.T) {
	var e *mergeEnv
	lock := ""
	e = newMergeEnv(t, func(n int, wt, _ string) string {
		resolveWith(t, wt, "a.txt", "ok\n")
		_ = os.WriteFile(lock, nil, 0o644) // 用户的 git commit 停在编辑器里
		return "ok"
	})
	lock = filepath.Join(e.dir, ".git", "index.lock")
	head := e.commitMain("a.txt", "main\n")
	if _, err := e.s.workflows.mergeMain(context.Background(), e.id, MergeMainReq{}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 20*time.Second, func() bool { return e.task().ChannelActivity[wfRoleMerger] == "正在写入主线…" })
	time.AfterFunc(300*time.Millisecond, func() { _ = os.Remove(lock) })
	tk, err := e.s.workflows.controlTask(e.id, "stop_merge")
	if err != nil || tk.Status != wfTaskAwaitingMerge || !strings.Contains(tk.LastError, "已停止") {
		t.Fatalf("err=%v status=%s lastError=%q", err, tk.Status, tk.LastError)
	}
	if e.git(e.dir, "rev-parse", "main") != head {
		t.Fatal("main moved after stop")
	}
}

func TestMergeMain_AgentKeepsIgnoringFeedback(t *testing.T) {
	t.Run("markers stay staged", func(t *testing.T) {
		e := newMergeEnv(t, func(n int, wt, _ string) string {
			if n == 1 {
				_, _ = wfGitCmd(context.Background(), wt, "add", "a.txt") // 带着标记暂存
				_ = os.WriteFile(filepath.Join(wt, "a.txt"), []byte("fixed on disk only\n"), 0o644)
			}
			return "ok"
		})
		head := e.commitMain("a.txt", "main\n")
		if tk := e.merge(); tk.Status != wfTaskAwaitingMerge || !strings.Contains(tk.LastError, "冲突标记") {
			t.Fatalf("status=%s err=%q", tk.Status, tk.LastError)
		}
		if e.git(e.dir, "rev-parse", "main") != head {
			t.Fatal("main moved")
		}
	})
	t.Run("user draft dropped", func(t *testing.T) {
		e := newMergeEnv(t, func(n int, wt, _ string) string { resolveWith(t, wt, "new.txt", "new\n"); return "ok" })
		e.write("new.txt", "my local draft\n")
		if tk := e.merge(); tk.Status != wfTaskAwaitingMerge || !strings.Contains(tk.LastError, "没能保留 new.txt") {
			t.Fatalf("status=%s err=%q", tk.Status, tk.LastError)
		}
		if e.read("new.txt") != "my local draft\n" {
			t.Fatal("draft overwritten")
		}
	})
}

func TestMergeMain_StopFastForwardWaitingForUserGit(t *testing.T) {
	e := newMergeEnv(t, nil)
	lock := filepath.Join(e.dir, ".git", "index.lock")
	_ = os.WriteFile(lock, nil, 0o644)
	head := e.git(e.dir, "rev-parse", "main")
	done := make(chan error, 1)
	go func() {
		_, err := e.s.workflows.mergeMain(context.Background(), e.id, MergeMainReq{})
		done <- err
	}()
	waitUntil(t, 10*time.Second, func() bool { return e.task().Status == wfTaskMerging })
	time.Sleep(300 * time.Millisecond)
	tk, err := e.s.workflows.controlTask(e.id, "stop_merge")
	_ = os.Remove(lock)
	if err != nil || tk.Status != wfTaskAwaitingMerge || !strings.Contains(tk.LastError, "已停止") {
		t.Fatalf("err=%v status=%s lastError=%q", err, tk.Status, tk.LastError)
	}
	if err := <-done; err == nil || e.git(e.dir, "rev-parse", "main") != head {
		t.Fatalf("err=%v main moved=%v", err, e.git(e.dir, "rev-parse", "main") != head)
	}
	e.wantCompleted(e.merge())
}
