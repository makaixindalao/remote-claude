package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 假 agy：照着真 agy 1.6.1 在 plan + 无头模式下的输出来。第一条消息先说一句开场白，再跑一条不在白名单里的命令，
// 被权限检查拒掉后整轮以 SUCCESS + denied_actions 收尾；之后的消息正常回答（alwaysDeny 时每条都被拒）。
func writeFakeAgy(t *testing.T, dir string, alwaysDeny bool) string {
	t.Helper()
	deny := `printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"先只读了解下仓库。"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":1,"state":"DONE","step_type":"agent_response"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"ls -la && make dump"}}}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"ls -la && make dump"},"error":{"type":"TOOL_ERROR","message":"permission check failed for command \"ls -la && make dump\": user denied permission to run command"}}}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-fake","status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}}'`
	answer := `printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":5,"state":"ACTIVE","step_type":"agent_response","text_delta":"看完了。"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-fake","status":"SUCCESS","response":"看完了，想先确认三个问题。"}}'`
	second := answer
	if alwaysDeny {
		second = deny
	}
	script := `#!/bin/sh
d=$(dirname "$0")
printf '%s\n' "$@" > "$d/args.txt"
printf '%s\n' '{"event":"init","conversation_id":"c-fake","init":{"model":"fake"}}'
n=0
while IFS= read -r line; do
  n=$((n+1))
  printf '%s\n' "$line" >> "$d/stdin.txt"
  if [ $n -eq 1 ]; then
    ` + deny + `
  else
    ` + second + `
  fi
done
`
	p := filepath.Join(dir, "agy")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

type fakeAgyMsgs struct {
	mu   sync.Mutex
	msgs []WorkflowMsg
}

func (f *fakeAgyMsgs) add(m WorkflowMsg) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = append(f.msgs, m)
}

func (f *fakeAgyMsgs) systemTexts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.msgs {
		if m.Role == "system" {
			out = append(out, m.Text)
		}
	}
	return out
}

func startFakeAgy(t *testing.T, alwaysDeny bool) (*agyStreamSession, string, *fakeAgyMsgs) {
	t.Helper()
	dir := t.TempDir()
	bin := writeFakeAgy(t, dir, alwaysDeny)
	msgs := &fakeAgyMsgs{}
	sess, err := startAgyStreamSession(context.Background(), bin, StreamStartOpts{
		TaskID:   "wf-test",
		RunID:    "run-test",
		Role:     wfRolePM,
		WorkDir:  dir,
		Endpoint: RoleEndpoint{Agent: agentAgy, Model: "gemini-4-neon", PermissionMode: "plan"},
		CB:       StreamCallbacks{OnMsg: msgs.add},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess, dir, msgs
}

// 命令被无头权限检查拒掉后，本轮不能就此算完：要替模型续一句，让它换只读工具接着做，拿到它真正的回复。
func TestAgyStreamDeniedCommandContinues(t *testing.T) {
	sess, dir, msgs := startFakeAgy(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := sess.SendTurn(ctx, "新增全局看板页面")
	if err != nil {
		t.Fatalf("SendTurn: %v", err)
	}
	if res.IsError {
		t.Fatalf("续跑后应当成功，得到错误: %s", res.Error)
	}
	if res.Text != "看完了，想先确认三个问题。" {
		t.Fatalf("回复应当是续跑后的最终回答，得到 %q", res.Text)
	}

	stdin, _ := os.ReadFile(filepath.Join(dir, "stdin.txt"))
	lines := strings.Split(strings.TrimSpace(string(stdin)), "\n")
	if len(lines) != 2 {
		t.Fatalf("应当写入原消息 + 一条续跑提示，实际 %d 行: %s", len(lines), stdin)
	}
	if !strings.Contains(lines[1], "ls -la \\u0026\\u0026 make dump") && !strings.Contains(lines[1], "ls -la && make dump") {
		t.Fatalf("续跑提示应当带上被拒的命令: %s", lines[1])
	}

	sys := msgs.systemTexts()
	if len(sys) != 1 || !strings.Contains(sys[0], "make dump") {
		t.Fatalf("应当在对话里提示一次命令被拒，得到 %v", sys)
	}

	args, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	if !strings.Contains(string(args), "--settings") || !strings.Contains(string(args), "command(git log)") {
		t.Fatalf("plan 档应当带上只读命令白名单: %s", args)
	}
}

// 一直被拒就别无限续：续够次数后按出错报上去，并说清楚是权限被拒。
func TestAgyStreamDeniedCommandGivesUp(t *testing.T) {
	sess, dir, _ := startFakeAgy(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := sess.SendTurn(ctx, "新增全局看板页面")
	if err != nil {
		t.Fatalf("SendTurn: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Error, "自动拒绝") {
		t.Fatalf("续够次数后应当报权限被拒的错，得到 IsError=%v Error=%q", res.IsError, res.Error)
	}
	stdin, _ := os.ReadFile(filepath.Join(dir, "stdin.txt"))
	if n := len(strings.Split(strings.TrimSpace(string(stdin)), "\n")); n != 1+agyMaxDeniedContinues {
		t.Fatalf("应当续 %d 次，实际写入 %d 条消息", agyMaxDeniedContinues, n)
	}
}

func TestAgyDeniedToolTarget(t *testing.T) {
	if d, ok := agyDeniedToolTarget("run_command", []byte(`{"parameters":{"CommandLine":"git log -n 3"},"error":{"type":"TOOL_ERROR","message":"permission check failed for command"}}`)); !ok || d != "git log -n 3" {
		t.Fatalf("got %q %v", d, ok)
	}
	if _, ok := agyDeniedToolTarget("run_command", []byte(`{"parameters":{"CommandLine":"false"},"error":{"type":"TOOL_ERROR","message":"exit code 1"}}`)); ok {
		t.Fatal("普通命令失败不该当成权限被拒")
	}
	if _, ok := agyDeniedToolTarget("run_command", []byte(`{"parameters":{"CommandLine":"ls"}}`)); ok {
		t.Fatal("没有 error 不该当成权限被拒")
	}
}
