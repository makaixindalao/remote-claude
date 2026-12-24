package main

import (
	"context"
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
	e.write("c.txt", "dirty\n")
	tk := e.merge()
	e.wantCompleted(tk)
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
		_, _ = wfGitCmd(context.Background(), e.dir, "merge", "side")
		e.write("c.txt", "dirty\n")
		e.agent = func(n int, wt, _ string) string { resolveWith(t, wt, "a.txt", "ok\n"); return "ok" }
		e.merge()
		check(e, head)
		if !strings.Contains(e.task().LastError, "MERGE_HEAD") {
			t.Fatalf("lastError=%q", e.task().LastError)
		}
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
			_ = os.WriteFile(filepath.Join(wt, "a.txt"), []byte("fixed\n"), 0o644)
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
