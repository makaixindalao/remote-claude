package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// 假 agy 的几种单轮输出，照着真 agy 1.6.1 在 plan + 无头模式下的实测输出来：
//   - 命令被拒时整轮立刻收掉：被拒的工具步骤以 ERROR 收尾，之后没有正文，result.response 是被拒前那句开场白；
//   - denied_actions 是会话累计的：拒过一次之后，之后每轮哪怕正常答完也照样带着它。
const (
	fakeAgyDeny = `printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"先只读了解下仓库。"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":1,"state":"DONE","step_type":"agent_response"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"ls -la && make dump"}}}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"ls -la && make dump"},"error":{"type":"TOOL_ERROR","message":"permission check failed for command \"ls -la && make dump\": user denied permission to run command"}}}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-fake","status":"SUCCESS","response":"先只读了解下仓库。\n","denied_actions":[{"action":"command","display_name":"Bash"}]}}'`

	// 错误文案认不出来的被拒（比如以后 agy 改了措辞），收尾形态一样
	fakeAgyDenyUnrecognized = `printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"我先看下 git 历史。"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"git -C /x log"},"error":{"type":"TOOL_ERROR","message":"command is not allowed in headless mode"}}}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-fake","status":"SUCCESS","response":"我先看下 git 历史。","denied_actions":[{"action":"command","display_name":"Bash"}]}}'`

	// 同一轮里被拒后模型自己改用别的办法答完了
	fakeAgyDenyThenRecover = `printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"先只读了解下仓库。"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"make dump"},"error":{"type":"TOOL_ERROR","message":"permission check failed for command \"make dump\""}}}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":3,"state":"ACTIVE","step_type":"agent_response","text_delta":"改用内置工具看完了。"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-fake","status":"SUCCESS","response":"改用内置工具看完了。","denied_actions":[{"action":"command","display_name":"Bash"}]}}'`

	fakeAgyAnswer = `printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":5,"state":"ACTIVE","step_type":"agent_response","text_delta":"看完了。"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-fake","status":"SUCCESS","response":"看完了，想先确认三个问题。","denied_actions":[{"action":"command","display_name":"Bash"}]}}'`

	// 先成功调一次工具，正文只走 text_delta、result.response 为空
	fakeAgyAnswerDeltaOnly = `printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":6,"state":"DONE","step_type":"tool","tool_name":"read_file","tool_info":{"name":"read_file","parameters":{"Path":"README.md"}}}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":7,"state":"ACTIVE","step_type":"agent_response","text_delta":"完整正文。"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-fake","status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}}'`
)

// 续跑时进程直接退出（还没输出任何东西）
const fakeAgyExit = `exit 3`

// 一句话没说、直接调命令被拒（真流里大部分 agent_response 步骤不带正文，这是常见形态）
const fakeAgyDenySilent = `printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":3,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"git -C /y log"}}}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":3,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"git -C /y log"},"error":{"type":"TOOL_ERROR","message":"permission check failed for command \"git -C /y log\""}}}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-fake","status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}}'`

// 被拒的 ERROR 事件没带 tool_name（ACTIVE 时带了）
const fakeAgyDenyNoToolName = `printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"先只读了解下仓库。"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"make dump"}}}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":2,"state":"ERROR","step_type":"tool","tool_info":{"parameters":{"CommandLine":"make dump"},"error":{"type":"TOOL_ERROR","message":"permission check failed for command \"make dump\""}}}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-fake","status":"SUCCESS","response":"先只读了解下仓库。","denied_actions":[{"action":"command","display_name":"Bash"}]}}'`

// 被拒之后只有非正文步骤（thinking）的文本，不算模型接着说话
const fakeAgyDenyThenThinking = `printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"先只读了解下仓库。"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"make dump"},"error":{"type":"TOOL_ERROR","message":"permission check failed for command \"make dump\""}}}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":3,"state":"ACTIVE","step_type":"thinking","text_delta":"再想想"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-fake","status":"SUCCESS","response":"先只读了解下仓库。","denied_actions":[{"action":"command","display_name":"Bash"}]}}'`

// 说完正文后以非命令工具出错收尾（比如无头模式下没法提问），带着会话累计的 denied_actions
const fakeAgyAskThenToolError = `printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":8,"state":"ACTIVE","step_type":"agent_response","text_delta":"我想先确认三个问题。"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-fake","step_index":9,"state":"ERROR","step_type":"tool","tool_name":"ask_question","tool_info":{"name":"ask_question","error":{"message":"not supported in headless mode"}}}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-fake","status":"SUCCESS","response":"我想先确认三个问题。","denied_actions":[{"action":"command","display_name":"Bash"}]}}'`

// writeFakeAgy 写一个假 agy：第一条消息按 first 输出，之后每条按 rest 输出（rest 里可以用 $n 区分第几条）；
// 参数、实际 cwd、收到的消息分别记到 args.txt / cwd.txt / stdin.txt。
func writeFakeAgy(t *testing.T, dir, first, rest string) string {
	t.Helper()
	script := `#!/bin/sh
d=$(dirname "$0")
printf '%s\n' "$@" > "$d/args.txt"
pwd -P > "$d/cwd.txt"
printf '%s\n' '{"event":"init","conversation_id":"c-fake","init":{"model":"fake"}}'
n=0
while IFS= read -r line; do
  n=$((n+1))
  printf '%s\n' "$line" >> "$d/stdin.txt"
  if [ $n -eq 1 ]; then
    ` + first + `
  else
    ` + rest + `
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

func startFakeAgy(t *testing.T, first, rest string) (*agyStreamSession, string, *fakeAgyMsgs) {
	t.Helper()
	dir := t.TempDir()
	bin := writeFakeAgy(t, dir, first, rest)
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

func sendFakeTurn(t *testing.T, sess *agyStreamSession, text string) StreamTurnResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := sess.SendTurn(ctx, text)
	if err != nil {
		t.Fatalf("SendTurn: %v", err)
	}
	return res
}

func fakeStdinLines(t *testing.T, dir string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "stdin.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(raw)) == "" {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// requireFakeCwd 断言假 agy 实际是在 want 目录里跑的（调用点要把工作目录设成子进程的 cwd）
func requireFakeCwd(t *testing.T, dir, want string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "cwd.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(raw)); got != want {
		t.Fatalf("假 agy 的 cwd 应当是 %q，实际 %q", want, got)
	}
}

// testRulePathSafe 是测试自己的判断（只认 ASCII 字母数字和 /._-），决定要不要因为临时目录带特殊字符跳过断言
var testRulePathSafe = regexp.MustCompile(`^[A-Za-z0-9/._-]+$`).MatchString

// allowFromArgs 从假 agy 记下的参数里取出 --settings 的白名单
func allowFromArgs(t *testing.T, dir string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "args.txt"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	for i, l := range lines {
		if l == "--settings" && i+1 < len(lines) {
			return parseAllow(t, lines[i+1])
		}
	}
	t.Fatalf("参数里没有 --settings: %s", raw)
	return nil
}

func parseAllow(t *testing.T, settings string) []string {
	t.Helper()
	var doc struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(settings), &doc); err != nil {
		t.Fatalf("白名单不是合法 JSON: %v\n%s", err, settings)
	}
	return doc.Permissions.Allow
}

func requirePlanSandboxArgs(t *testing.T, dir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "args.txt"))
	if err != nil {
		t.Fatal(err)
	}
	args := "\n" + string(raw)
	for _, want := range []string{"\n--mode\nplan\n", "\n--sandbox\n", "\n--settings\n"} {
		if !strings.Contains(args, want) {
			t.Fatalf("启动参数缺 %q:%s", strings.TrimSpace(want), raw)
		}
	}
}

// requireGitCForDir 断言白名单带上了这个目录的 git -C 条目；目录本身含特殊字符（比如 TMPDIR 带空格）时本来就不生成，跳过。
func requireGitCForDir(t *testing.T, allow []string, dir string) {
	t.Helper()
	if !testRulePathSafe(dir) {
		t.Logf("目录 %q 含特殊字符，不生成 git -C 条目，跳过这项断言", dir)
		return
	}
	containsAll(t, allow, "command(git -C "+dir+" log)")
}

func containsAll(t *testing.T, allow []string, want ...string) {
	t.Helper()
	set := map[string]bool{}
	for _, a := range allow {
		set[a] = true
	}
	for _, w := range want {
		if !set[w] {
			t.Fatalf("白名单缺 %q:\n%s", w, strings.Join(allow, "\n"))
		}
	}
}

// 命令被无头权限检查拒掉后，本轮不能就此算完：要替模型续一句，让它换只读工具接着做，拿到它真正的回复。
func TestAgyStreamDeniedCommandContinues(t *testing.T) {
	sess, dir, msgs := startFakeAgy(t, fakeAgyDeny, fakeAgyAnswer)
	res := sendFakeTurn(t, sess, "新增全局看板页面")
	if res.IsError {
		t.Fatalf("续跑后应当成功，得到错误: %s", res.Error)
	}
	if res.Text != "看完了，想先确认三个问题。" {
		t.Fatalf("回复应当是续跑后的最终回答，得到 %q", res.Text)
	}

	lines := fakeStdinLines(t, dir)
	if len(lines) != 2 {
		t.Fatalf("应当写入原消息 + 一条续跑提示，实际 %d 行: %v", len(lines), lines)
	}
	if !strings.Contains(lines[1], "ls -la \\u0026\\u0026 make dump") && !strings.Contains(lines[1], "ls -la && make dump") {
		t.Fatalf("续跑提示应当带上被拒的命令: %s", lines[1])
	}

	sys := msgs.systemTexts()
	if len(sys) != 1 || !strings.Contains(sys[0], "make dump") {
		t.Fatalf("应当在对话里提示一次命令被拒，得到 %v", sys)
	}

	// 常驻流的调用点要带上 plan + sandbox，并把工作目录传进白名单
	requirePlanSandboxArgs(t, dir)
	allow := allowFromArgs(t, dir)
	containsAll(t, allow, "command(git log)", "command(git -C . log)")
	realDir, _ := filepath.EvalSymlinks(dir)
	requireGitCForDir(t, allow, realDir)
	requireFakeCwd(t, dir, realDir)
}

// 拒过一次之后，同一会话的下一轮正常答完了，不能因为累计的 denied_actions 又被当成被拒去续跑、最后误报出错。
func TestAgyStreamStickyDeniedActionsNotTreatedAsDenied(t *testing.T) {
	sess, dir, msgs := startFakeAgy(t, fakeAgyDeny, fakeAgyAnswer)
	if res := sendFakeTurn(t, sess, "新增全局看板页面"); res.IsError || res.Text != "看完了，想先确认三个问题。" {
		t.Fatalf("第一轮应当续跑后成功，得到 IsError=%v Text=%q Error=%q", res.IsError, res.Text, res.Error)
	}
	res := sendFakeTurn(t, sess, "按你的推荐来")
	if res.IsError {
		t.Fatalf("第二轮正常答完了，不该报错: %s", res.Error)
	}
	if res.Text != "看完了，想先确认三个问题。" {
		t.Fatalf("第二轮回复不对: %q", res.Text)
	}
	if n := len(fakeStdinLines(t, dir)); n != 3 {
		t.Fatalf("应当只有 第一轮 + 一次续跑 + 第二轮 共 3 条，实际 %d 条", n)
	}
	if sys := msgs.systemTexts(); len(sys) != 1 {
		t.Fatalf("只该提示一次命令被拒，得到 %v", sys)
	}
}

// 续跑后的正常回答只走 text_delta、response 为空：不能因为累计的 denied_actions 判成被拒，
// 回复里也不能混进之前被拒那次的开场白。
func TestAgyStreamDeltaOnlyAnswerAfterDenial(t *testing.T) {
	sess, dir, _ := startFakeAgy(t, fakeAgyDeny, fakeAgyAnswerDeltaOnly)
	res := sendFakeTurn(t, sess, "新增全局看板页面")
	if res.IsError {
		t.Fatalf("续跑后正常答完了，不该报错: %s", res.Error)
	}
	if res.Text != "完整正文。" {
		t.Fatalf("回复应当只有续跑后的正文，得到 %q", res.Text)
	}
	if n := len(fakeStdinLines(t, dir)); n != 2 {
		t.Fatalf("应当只续跑一次，实际写入 %d 条", n)
	}
}

// 错误文案认不出来、response 里还带着开场白：只要这一轮停在出错的工具步骤上，仍然要当被拒续跑，
// 不能把半截开场白当成最终回复。
func TestAgyStreamUnrecognizedDenialStillContinues(t *testing.T) {
	sess, dir, msgs := startFakeAgy(t, fakeAgyDenyUnrecognized, fakeAgyAnswer)
	res := sendFakeTurn(t, sess, "新增全局看板页面")
	if res.IsError || res.Text != "看完了，想先确认三个问题。" {
		t.Fatalf("应当续跑后拿到真正的回答，得到 IsError=%v Text=%q", res.IsError, res.Text)
	}
	lines := fakeStdinLines(t, dir)
	if len(lines) != 2 {
		t.Fatalf("应当续跑一次，实际写入 %d 条", len(lines))
	}
	if !strings.Contains(lines[1], "git -C /x log") {
		t.Fatalf("续跑提示应当列出停在那儿的命令: %s", lines[1])
	}
	if sys := msgs.systemTexts(); len(sys) != 1 || !strings.Contains(sys[0], "git -C /x log") {
		t.Fatalf("界面提示应当列出停在那儿的命令，得到 %v", sys)
	}
}

// 被拒的 ERROR 事件没带 tool_name：照样要认出来续跑，不能把开场白当成回复。
func TestAgyStreamDenialWithoutToolNameContinues(t *testing.T) {
	sess, dir, msgs := startFakeAgy(t, fakeAgyDenyNoToolName, fakeAgyAnswer)
	res := sendFakeTurn(t, sess, "新增全局看板页面")
	if res.IsError || res.Text != "看完了，想先确认三个问题。" {
		t.Fatalf("应当续跑后拿到真正的回答，得到 IsError=%v Text=%q", res.IsError, res.Text)
	}
	if n := len(fakeStdinLines(t, dir)); n != 2 {
		t.Fatalf("应当续跑一次，实际写入 %d 条", n)
	}
	if sys := msgs.systemTexts(); len(sys) != 1 || !strings.Contains(sys[0], "make dump") {
		t.Fatalf("界面提示应当列出被拒的命令，得到 %v", sys)
	}
}

// 被拒后只有 thinking 步骤的文本：不算模型接着说话，仍要续跑。
func TestAgyStreamThinkingTextAfterDenialStillContinues(t *testing.T) {
	sess, dir, _ := startFakeAgy(t, fakeAgyDenyThenThinking, fakeAgyAnswer)
	res := sendFakeTurn(t, sess, "新增全局看板页面")
	if res.IsError || res.Text != "看完了，想先确认三个问题。" {
		t.Fatalf("应当续跑后拿到真正的回答，得到 IsError=%v Text=%q", res.IsError, res.Text)
	}
	if n := len(fakeStdinLines(t, dir)); n != 2 {
		t.Fatalf("应当续跑一次，实际写入 %d 条", n)
	}
}

// 同一轮里被拒后模型自己绕过去答完了：这就是完整回复，不该再续跑。
func TestAgyStreamRecoveredAfterDenialNotContinued(t *testing.T) {
	sess, dir, msgs := startFakeAgy(t, fakeAgyDenyThenRecover, fakeAgyAnswer)
	res := sendFakeTurn(t, sess, "新增全局看板页面")
	if res.IsError || res.Text != "改用内置工具看完了。" {
		t.Fatalf("应当直接用这一轮答完的内容，得到 IsError=%v Text=%q", res.IsError, res.Text)
	}
	if n := len(fakeStdinLines(t, dir)); n != 1 {
		t.Fatalf("不该续跑，实际写入 %d 条", n)
	}
	if sys := msgs.systemTexts(); len(sys) != 0 {
		t.Fatalf("不该提示命令被拒，得到 %v", sys)
	}
}

// 续跑那次还没说话进程就退了：返回的 Text 不能是空的，否则上层会当成「--resume 一启动就退」，
// 清掉会话在新会话里把原请求重跑一遍（sendTurnManaged）。
func TestAgyStreamExitDuringContinueKeepsText(t *testing.T) {
	sess, _, _ := startFakeAgy(t, fakeAgyDeny, fakeAgyExit)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := sess.SendTurn(ctx, "新增全局看板页面")
	if err == nil || !res.IsError {
		t.Fatalf("进程退出应当报错，得到 err=%v IsError=%v", err, res.IsError)
	}
	if strings.TrimSpace(res.Text) != "先只读了解下仓库。" {
		t.Fatalf("应当退回被拒前那次的回复，得到 %q", res.Text)
	}
}

// 带开场白被拒 → 续跑一次又一句没说就被拒 → 再续跑时进程退了 / 写不进 stdin：
// 中间那次空回复不能把开场白冲掉，否则照样会被上层当成秒退重跑。
func TestAgyStreamSilentDenialKeepsEarlierText(t *testing.T) {
	exitThird := `if [ $n -eq 2 ]; then
      ` + fakeAgyDenySilent + `
    else
      exit 3
    fi`
	// 第二次被拒时先关掉 stdin 再出结果、晚点才退：下一次续跑写 stdin 必然失败（EPIPE），而不是先看到进程退出
	closeStdinThenDeny := `exec 0<&-
    ` + fakeAgyDenySilent + `
    sleep 3
    exit 0`
	for _, c := range []struct{ name, rest, wantErr string }{
		{"进程退出", exitThird, ""},
		{"写不进 stdin", closeStdinThenDeny, "stdin"},
	} {
		t.Run(c.name, func(t *testing.T) {
			sess, _, _ := startFakeAgy(t, fakeAgyDeny, c.rest)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			res, err := sess.SendTurn(ctx, "新增全局看板页面")
			if err == nil || !res.IsError || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("应当报错（含 %q），得到 err=%v IsError=%v", c.wantErr, err, res.IsError)
			}
			if strings.TrimSpace(res.Text) != "先只读了解下仓库。" {
				t.Fatalf("应当退回最近一次非空的回复，得到 %q", res.Text)
			}
		})
	}
}

// 会话里拒过一次之后，一轮说完话以非命令工具出错收尾：这不是命令被拒，不该续跑。
func TestAgyStreamNonCommandToolErrorNotTreatedAsDenied(t *testing.T) {
	sess, dir, msgs := startFakeAgy(t, fakeAgyDeny, fakeAgyAskThenToolError)
	res := sendFakeTurn(t, sess, "新增全局看板页面")
	if res.IsError || res.Text != "我想先确认三个问题。" {
		t.Fatalf("应当直接返回这一轮的回复，得到 IsError=%v Text=%q Error=%q", res.IsError, res.Text, res.Error)
	}
	if n := len(fakeStdinLines(t, dir)); n != 2 {
		t.Fatalf("只该因第一次被拒续跑一次，实际写入 %d 条", n)
	}
	if sys := msgs.systemTexts(); len(sys) != 1 {
		t.Fatalf("只该提示一次命令被拒，得到 %v", sys)
	}
}

// 一直被拒就别无限续：续够次数后按出错报上去，并说清楚是权限被拒。
func TestAgyStreamDeniedCommandGivesUp(t *testing.T) {
	sess, dir, _ := startFakeAgy(t, fakeAgyDeny, fakeAgyDeny)
	res := sendFakeTurn(t, sess, "新增全局看板页面")
	if !res.IsError || !strings.Contains(res.Error, "自动拒绝") {
		t.Fatalf("续够次数后应当报权限被拒的错，得到 IsError=%v Error=%q", res.IsError, res.Error)
	}
	if n := len(fakeStdinLines(t, dir)); n != 1+agyMaxDeniedContinues {
		t.Fatalf("应当续 %d 次，实际写入 %d 条消息", agyMaxDeniedContinues, n)
	}
	if res.Text != "先只读了解下仓库。\n" {
		t.Fatalf("返回文本应当是最后一次的回复，不把每次被拒的开场白拼在一起，得到 %q", res.Text)
	}
}

const permDeniedInfo = `{"parameters":{"CommandLine":"make dump"},"error":{"type":"TOOL_ERROR","message":"permission check failed for command"}}`

func TestAgyAttemptWasDenied(t *testing.T) {
	cases := []struct {
		name          string
		steps         func(a *agyAttempt)
		deniedActions int
		response      string
		want          bool
	}{
		{"被拒后没再说话", func(a *agyAttempt) {
			a.onText("agent_response", "先看看。")
			a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
		}, 1, "先看看。", true},
		{"被拒但 denied_actions 没报", func(a *agyAttempt) {
			a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
		}, 0, "", true},
		{"被拒后模型接着答完", func(a *agyAttempt) {
			a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
			a.onText("agent_response", "改用内置工具答完了。")
		}, 1, "改用内置工具答完了。", false},
		{"被拒后只输出空白不算接着答", func(a *agyAttempt) {
			a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
			a.onText("agent_response", " \n")
		}, 1, "", true},
		{"认不出的被拒：停在出错的工具上", func(a *agyAttempt) {
			a.onText("agent_response", "先看看。")
			a.onToolError(2, "run_command", json.RawMessage(`{"error":{"message":"not allowed"}}`))
		}, 1, "先看看。", true},
		{"累计的 denied_actions + 正常答完", func(a *agyAttempt) {
			a.onText("agent_response", "好的")
		}, 1, "好的", false},
		{"累计的 denied_actions + 正文只走 delta", func(a *agyAttempt) {
			a.onText("agent_response", "完整正文。")
		}, 1, "", false},
		{"累计的 denied_actions + 有工具出错 + 什么都没产出", func(a *agyAttempt) {
			a.onToolError(3, "view_file", json.RawMessage(`{"error":{"message":"x"}}`))
		}, 1, "", true},
		{"累计的 denied_actions + 只调了成功的工具、没说话", func(a *agyAttempt) {
			a.onToolStep(3, "ACTIVE", "read_file", json.RawMessage(`{"name":"read_file"}`))
			a.onToolStep(3, "DONE", "read_file", json.RawMessage(`{"name":"read_file"}`))
		}, 1, "", false},
		{"被拒后又调了个出错的非命令工具、没说话", func(a *agyAttempt) {
			a.onText("agent_response", "先看看。")
			a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
			a.onToolError(3, "read_file", json.RawMessage(`{"error":{"message":"no such file"}}`))
		}, 1, "先看看。", true},
		{"ERROR 没带 tool_name，用 ACTIVE 时记下的", func(a *agyAttempt) {
			a.onText("agent_response", "先看看。")
			a.onToolStep(4, "ACTIVE", "run_command", json.RawMessage(`{"parameters":{"CommandLine":"git -C /x log"}}`))
			a.onToolStep(4, "ERROR", "", json.RawMessage(`{"parameters":{"CommandLine":"git -C /x log"},"error":{"message":"not allowed"}}`))
		}, 1, "先看看。", true},
		{"ERROR 没带 tool_name，用 tool_info.name", func(a *agyAttempt) {
			a.onText("agent_response", "先看看。")
			a.onToolStep(4, "ERROR", "", json.RawMessage(`{"name":"run_command","error":{"message":"not allowed"}}`))
		}, 1, "先看看。", true},
		{"普通工具出错后接着答完", func(a *agyAttempt) {
			a.onToolError(3, "read_file", json.RawMessage(`{"error":{"message":"no such file"}}`))
			a.onText("agent_response", "文件不存在，换个思路答完了。")
		}, 1, "文件不存在，换个思路答完了。", false},
		{"认得出的被拒恢复后又停在认不出的命令出错上", func(a *agyAttempt) {
			a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
			a.onText("agent_response", "换个办法，")
			a.onToolError(4, "run_command", json.RawMessage(`{"parameters":{"CommandLine":"git -C /x log"},"error":{"message":"not allowed"}}`))
		}, 1, "换个办法，", true},
		{"同上但 denied_actions 没报", func(a *agyAttempt) {
			a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
			a.onText("agent_response", "换个办法，")
			a.onToolError(4, "run_command", json.RawMessage(`{"error":{"message":"not allowed"}}`))
		}, 0, "换个办法，", true},
		{"被拒后答完、同一步骤的 ERROR 又重复下发", func(a *agyAttempt) {
			a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
			a.onText("agent_response", "改用内置工具答完了。")
			a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
		}, 1, "改用内置工具答完了。", false},
		{"累计的 denied_actions + 说完话后非命令工具出错收尾", func(a *agyAttempt) {
			a.onText("agent_response", "我想先确认三个问题。")
			a.onToolError(9, "ask_question", json.RawMessage(`{"error":{"message":"not supported"}}`))
		}, 1, "我想先确认三个问题。", false},
		{"被拒后只有非正文步骤的文本不算接着说话", func(a *agyAttempt) {
			a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
			a.onText("thinking", "再想想")
		}, 1, "", true},
		{"没有任何被拒迹象", func(a *agyAttempt) {
			a.onToolError(3, "read_file", json.RawMessage(`{"error":{"message":"no such file"}}`))
		}, 0, "", false},
	}
	for _, c := range cases {
		a := newAgyAttempt()
		c.steps(a)
		if got := a.wasDenied(c.deniedActions, c.response); got != c.want {
			t.Errorf("%s: wasDenied = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAgyAttemptDedupesDeniedStep(t *testing.T) {
	a := newAgyAttempt()
	a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
	a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
	if len(a.denied) != 1 {
		t.Fatalf("同一步骤重复下发 ERROR 只该记一次，得到 %v", a.denied)
	}
	if got := a.finalText(" "); got != "" {
		t.Fatalf("没有正文时 finalText 应为空，得到 %q", got)
	}
	if got := a.exitText("上一次的回复"); got != "上一次的回复" {
		t.Fatalf("这次还没说话时 exitText 应退回上一次的回复，得到 %q", got)
	}
	a.onText("agent_response", "这次说的")
	if got := a.exitText("上一次的回复"); got != "这次说的" {
		t.Fatalf("这次说过话时 exitText 应返回这次的正文，得到 %q", got)
	}
}

// 先有一次认不出文案的命令出错、再有一次认得出的被拒：前一条不能也列成「被拒、别再用」。
func TestAgyAttemptDeniedListDropsEarlierUnrecognizedError(t *testing.T) {
	a := newAgyAttempt()
	a.onToolError(1, "run_command", json.RawMessage(`{"parameters":{"CommandLine":"grep -rn foo ."},"error":{"message":"something"}}`))
	a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
	if got := strings.Join(a.deniedList(), "|"); got != "make dump" {
		t.Fatalf("deniedList = %q", got)
	}
	if !a.wasDenied(1, "") {
		t.Fatal("停在认得出的被拒上，应当判成被拒")
	}
}

func TestAgyAttemptDeniedListIncludesUnrecognizedTailCommand(t *testing.T) {
	a := newAgyAttempt()
	a.onToolError(2, "run_command", json.RawMessage(permDeniedInfo))
	a.onText("agent_response", "换个办法，")
	a.onToolError(4, "run_command", json.RawMessage(`{"parameters":{"CommandLine":"git -C /x log"},"error":{"message":"not allowed"}}`))
	got := strings.Join(a.deniedList(), "|")
	if got != "make dump|git -C /x log" {
		t.Fatalf("deniedList = %q", got)
	}
}

// 测试里独立写死的期望：只读命令、只读 git 子命令，以及绝不能出现的写操作 / 能执行外部命令的子命令
var (
	wantAgyReadOnlyCommands = []string{
		"ls", "cat", "head", "tail", "wc", "pwd", "tree", "file", "stat", "du", "which", "echo",
		"basename", "dirname", "realpath", "readlink", "sort", "uniq", "cut", "tr", "diff", "cmp",
		"jq", "yq", "nl", "column",
		"grep", "egrep", "fgrep", "rg", "find", "fd",
		"strings", "pdftotext", "pdfinfo", "pdffonts", "textutil", "mdls",
		"zipinfo", "unzip -l", "unzip -p",
		"mutool info", "mutool show", "mutool draw", "docx2txt",
	}
	wantAgyReadOnlyGitSubs = []string{
		"log", "show", "diff", "status", "ls-files", "ls-tree", "grep",
		"blame", "rev-parse", "describe", "shortlog", "cat-file", "merge-base", "rev-list",
	}
	forbiddenAgyGitSubs = []string{
		"push", "commit", "config", "fetch", "pull", "checkout", "switch", "reset", "clean", "stash",
		"restore", "apply", "am", "merge", "rebase", "cherry-pick", "tag", "branch", "worktree",
		"difftool", "mergetool", "gc", "-c",
	}
)

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func TestAgyPlanReadOnlySettings(t *testing.T) {
	forbidden := map[string]bool{}
	for _, f := range forbiddenAgyGitSubs {
		forbidden[f] = true
	}
	// checkShape 校验整份白名单：非 git 命令恰好是期望集合；git 条目 = 每个目录（含不带 -C）恰好一份期望子命令；
	// 无重复、无禁用项。都按集合比，不管顺序。
	checkShape := func(t *testing.T, allow []string, wantDirs ...string) {
		t.Helper()
		var plain []string
		git := map[string][]string{} // 目录（"" 表示不带 -C）→ 子命令
		seen := map[string]bool{}
		for _, a := range allow {
			if seen[a] {
				t.Fatalf("白名单有重复条目 %q", a)
			}
			seen[a] = true
			inner, ok := strings.CutPrefix(a, "command(")
			if !ok || !strings.HasSuffix(inner, ")") {
				t.Fatalf("畸形条目 %q", a)
			}
			inner = strings.TrimSuffix(inner, ")")
			rest, isGit := strings.CutPrefix(inner, "git ")
			if !isGit {
				plain = append(plain, inner)
				continue
			}
			dir := ""
			if d, ok := strings.CutPrefix(rest, "-C "); ok {
				k := strings.LastIndex(d, " ")
				if k < 0 {
					t.Fatalf("畸形的 git -C 条目 %q", a)
				}
				dir, rest = d[:k], d[k+1:]
			}
			if rest == "" || forbidden[rest] {
				t.Fatalf("不该放行 %q", a)
			}
			git[dir] = append(git[dir], rest)
		}
		if got, want := strings.Join(sortedCopy(plain), ","), strings.Join(sortedCopy(wantAgyReadOnlyCommands), ","); got != want {
			t.Fatalf("非 git 命令应当是\n%s\n得到\n%s", want, got)
		}
		want := append([]string{""}, wantDirs...)
		if len(git) != len(want) {
			t.Fatalf("git 条目的目录应当是 %q，得到 %v", wantDirs, git)
		}
		wantSubs := strings.Join(sortedCopy(wantAgyReadOnlyGitSubs), ",")
		for _, d := range want {
			if got := strings.Join(sortedCopy(git[d]), ","); got != wantSubs {
				t.Fatalf("目录 %q 的子命令应当是 %s，得到 %s", d, wantSubs, got)
			}
		}
	}
	// 不用 t.TempDir()：它把（中文的）子测试名拼进路径，会被当成特殊字符
	safeTempDir := func(t *testing.T) string {
		t.Helper()
		raw, err := os.MkdirTemp("", "agyrule")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(raw) })
		dir, err := filepath.EvalSymlinks(raw)
		if err != nil {
			t.Fatal(err)
		}
		if !testRulePathSafe(dir) {
			t.Skipf("临时目录 %q 含特殊字符，不会生成条目", dir)
		}
		return dir
	}
	mkdir := func(t *testing.T, p string) string {
		t.Helper()
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	symlink := func(t *testing.T, target, link string) string {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		return link
	}

	t.Run("普通目录", func(t *testing.T) {
		dir := safeTempDir(t)
		allow := parseAllow(t, agyPlanReadOnlySettings(dir))
		containsAll(t, allow, "command(ls)", "command(git log)", "command(git -C . log)", "command(git -C "+dir+" show)")
		checkShape(t, allow, ".", dir)
	})

	t.Run("符号链接同时放链接路径和真实路径", func(t *testing.T) {
		base := safeTempDir(t)
		real := mkdir(t, filepath.Join(base, "real"))
		link := symlink(t, real, filepath.Join(base, "link"))
		checkShape(t, parseAllow(t, agyPlanReadOnlySettings(link+"/")), ".", link, real)
	})

	t.Run("链接后跟 .. 按系统实际进入的目录算", func(t *testing.T) {
		base := safeTempDir(t)
		deep := mkdir(t, filepath.Join(base, "a", "b"))
		link := symlink(t, deep, filepath.Join(base, "link"))
		// 系统进入 link/.. 是 base/a；字面清理成 base，和实际目录不是同一个，不能放进来
		checkShape(t, parseAllow(t, agyPlanReadOnlySettings(link+"/..")), ".", filepath.Join(base, "a"))
	})

	t.Run("相对路径在经过符号链接的 cwd 下按真实目录算", func(t *testing.T) {
		base := safeTempDir(t)
		sub := mkdir(t, filepath.Join(base, "real", "sub"))
		repo := mkdir(t, filepath.Join(base, "real", "repo"))
		mkdir(t, filepath.Join(base, "repo")) // 字面算出来的 base/repo 确实存在，但不是实际进入的目录
		link := symlink(t, sub, filepath.Join(base, "link"))
		t.Chdir(link) // $PWD 也会设成 link
		checkShape(t, parseAllow(t, agyPlanReadOnlySettings("../repo")), ".", repo)
		checkShape(t, parseAllow(t, agyPlanReadOnlySettings(".")), ".", sub, link)
	})

	t.Run("目录不存在只放 .", func(t *testing.T) {
		base := safeTempDir(t)
		checkShape(t, parseAllow(t, agyPlanReadOnlySettings(filepath.Join(base, "no-such-dir"))), ".")
	})

	t.Run("中文目录照常生成", func(t *testing.T) {
		dir := mkdir(t, filepath.Join(safeTempDir(t), "项目_1.x-y"))
		checkShape(t, parseAllow(t, agyPlanReadOnlySettings(dir)), ".", dir)
	})

	t.Run("带空格括号等字符的路径不生成", func(t *testing.T) {
		base := safeTempDir(t)
		for _, name := range []string{"My Repo", "proj(1)", "a&b", "x;y", "a\tb", "a\u3000b",
			"a:b", "a,b", "a+b", "a@b", "a\u200bb", "a~b", "a$b", "a*b", "a'b"} {
			dir := mkdir(t, filepath.Join(base, name))
			checkShape(t, parseAllow(t, agyPlanReadOnlySettings(dir)), ".")
		}
	})

	t.Run("没有工作目录", func(t *testing.T) {
		checkShape(t, parseAllow(t, agyPlanReadOnlySettings("")), ".")
	})
}

// 一次性审查（agy -p ... --output-format json）的调用点也要把工作目录传进白名单
func TestAgyHeadlessJSONPassesWorkDirToAllowList(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	script := `#!/bin/sh
printf '%s\n' "$@" > "$(dirname "$0")/args.txt"
pwd -P > "$(dirname "$0")/cwd.txt"
printf '%s\n' '{"status":"SUCCESS","response":"","structured_output":{"verdict":"ok"}}'
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runAgyHeadlessJSON(context.Background(), bin, HeadlessReviewOpts{
		WorkDir:  dir,
		Endpoint: RoleEndpoint{Agent: agentAgy, Model: "gemini-4-neon", PermissionMode: "plan"},
		Prompt:   "审查",
		Schema:   `{"type":"object"}`,
		Timeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatalf("runAgyHeadlessJSON: %v", err)
	}
	if !isNonEmptyJSONObject(out.StructuredOutput) {
		t.Fatalf("应当拿到结构化输出，得到 %s", out.StructuredOutput)
	}
	requirePlanSandboxArgs(t, dir)
	allow := allowFromArgs(t, dir)
	containsAll(t, allow, "command(git log)", "command(git -C . log)")
	requireGitCForDir(t, allow, dir)
	requireFakeCwd(t, dir, dir)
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

// 一次性无头审查（runAgyHeadlessJSON）中途遇到命令被自动拒绝且无结构化输出时，
// 应当自动带上 --resume <conversation_id> 续跑并最终拿到合法 structured_output。
func TestAgyHeadlessJSONDeniedAutoResumeSucceeds(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	script := `#!/bin/sh
d=$(dirname "$0")
count=0
if [ -f "$d/count.txt" ]; then count=$(cat "$d/count.txt"); fi
count=$((count+1))
printf '%s' "$count" > "$d/count.txt"
printf '%s\n' "$@" > "$d/args_$count.txt"
if [ "$count" -eq 1 ]; then
  printf '%s\n' '{"conversation_id":"conv-rev-123","status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}'
  printf '%s\n' 'jetski: no output produced — a tool required the "command" permission' >&2
else
  printf '%s\n' '{"conversation_id":"conv-rev-123","status":"SUCCESS","response":"","structured_output":{"verdict":"approve","scope_note":"ok","redesign_plan":"","issue_resolutions":[],"issues":[]},"denied_actions":[{"action":"command","display_name":"Bash"}]}'
fi
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// 用大 prompt 顺带验证 --add-dir 在续跑调用中一并保留
	bigPrompt := strings.Repeat("审查上下文说明。", 5000)
	out, err := runAgyHeadlessJSON(context.Background(), bin, HeadlessReviewOpts{
		WorkDir:  dir,
		Endpoint: RoleEndpoint{Agent: agentAgy, Model: "gemini-4-neon", PermissionMode: "plan"},
		Prompt:   bigPrompt,
		Schema:   `{"type":"object"}`,
		Timeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatalf("续跑后应当成功，得到错误: %v", err)
	}
	if !strings.Contains(string(out.StructuredOutput), `"verdict":"approve"`) {
		t.Fatalf("structured_output 不对: %s", out.StructuredOutput)
	}
	if !strings.Contains(out.RawLog, "resume=conv-rev-123") {
		t.Fatalf("RawLog 应当记录续跑分段，得到: %s", out.RawLog)
	}
	args2, err := os.ReadFile(filepath.Join(dir, "args_2.txt"))
	if err != nil {
		t.Fatalf("缺少第 2 次续跑调用: %v", err)
	}
	a2 := "\n" + string(args2)
	for _, want := range []string{"\n--resume\nconv-rev-123\n", "\n--mode\nplan\n", "\n--sandbox\n", "\n--add-dir\n", "\n--json-schema\n"} {
		if !strings.Contains(a2, want) {
			t.Fatalf("第 2 次续跑缺少参数 %q:\n%s", strings.TrimSpace(want), string(args2))
		}
	}
}

// 无头审查连续被拒超过上限次数后，应当明确报错并带上续跑次数。
func TestAgyHeadlessJSONDeniedExhaustsContinues(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	script := `#!/bin/sh
d=$(dirname "$0")
count=0
if [ -f "$d/count.txt" ]; then count=$(cat "$d/count.txt"); fi
count=$((count+1))
printf '%s' "$count" > "$d/count.txt"
printf '%s\n' '{"conversation_id":"conv-loop","status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}'
printf '%s\n' 'jetski: no output produced' >&2
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = runAgyHeadlessJSON(context.Background(), bin, HeadlessReviewOpts{
		WorkDir:  dir,
		Endpoint: RoleEndpoint{Agent: agentAgy, Model: "gemini-4-neon", PermissionMode: "plan"},
		Prompt:   "审查",
		Schema:   `{"type":"object"}`,
		Timeout:  10 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "自动续跑 3 次") {
		t.Fatalf("应当在续跑耗尽后报错，得到: %v", err)
	}
	rawCount, _ := os.ReadFile(filepath.Join(dir, "count.txt"))
	if strings.TrimSpace(string(rawCount)) != "4" {
		t.Fatalf("应当执行 1 次初始 + 3 次续跑共 4 次，实际 %q", string(rawCount))
	}
}

// 无头审查被拒但没有 conversation_id 时不应死循环续跑。
func TestAgyHeadlessJSONDeniedWithoutConversationIDDoesNotLoop(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	script := `#!/bin/sh
d=$(dirname "$0")
count=0
if [ -f "$d/count.txt" ]; then count=$(cat "$d/count.txt"); fi
count=$((count+1))
printf '%s' "$count" > "$d/count.txt"
printf '%s\n' '{"status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}'
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = runAgyHeadlessJSON(context.Background(), bin, HeadlessReviewOpts{
		WorkDir:  dir,
		Endpoint: RoleEndpoint{Agent: agentAgy, Model: "gemini-4-neon", PermissionMode: "plan"},
		Prompt:   "审查",
		Schema:   `{"type":"object"}`,
		Timeout:  10 * time.Second,
	})
	if err == nil {
		t.Fatal("应当报错")
	}
	rawCount, _ := os.ReadFile(filepath.Join(dir, "count.txt"))
	if strings.TrimSpace(string(rawCount)) != "1" {
		t.Fatalf("没有 conversation_id 时只该执行 1 次，实际 %q", string(rawCount))
	}
}

func TestAgyNormalizeAllowRules(t *testing.T) {
	got, err := normalizeAgyAllowRules([]string{"  python3  ", "git   branch", "", "python3", "unzip -p", "/usr/bin/swift"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	want := []string{"python3", "git branch", "unzip -p", "/usr/bin/swift"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for _, bad := range []string{
		"command(python3)",
		"python3;rm",
		"python3 && ls",
		"python3 | head",
		"python3 > out",
		"python3\nls",
		"a b c d e f g",
		strings.Repeat("a", 201),
	} {
		if _, err := normalizeAgyAllowRule(bad); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
}

func TestAgyUncoveredAllowRules(t *testing.T) {
	base := agyPlanAllowPrefixes("", nil)
	cases := []struct {
		name string
		cmds []string
		want []string
	}{
		{
			name: "python3 带引号分号和重定向",
			cmds: []string{`python3 -c "import fitz; print('a && b')" 2>&1`},
			want: []string{"python3"},
		},
		{
			name: "复合命令只提取未覆盖部分",
			cmds: []string{`cd /tmp && LC_ALL=C python3 extract.py 2>/dev/null | head -n 50`},
			want: []string{"python3"},
		},
		{
			name: "env 包装器跳过 env 提取真实命令",
			cmds: []string{`env -u PYTHONPATH FOO=1 swift -e 'print(1)'`},
			want: []string{"swift"},
		},
		{
			name: "内置文档工具已被覆盖不弹窗",
			cmds: []string{`pdftotext 参考文档/手册.pdf - | head -n 40`, `unzip -p doc.docx word/document.xml | strings`},
			want: nil,
		},
		{
			name: "已在白名单内的重定向拒绝不误弹窗",
			cmds: []string{`cat a.txt > b.txt`},
			want: nil,
		},
		{
			name: "子命令工具保留两词前缀避免过宽",
			cmds: []string{`git branch -a && go list ./... && git -C /other/repo log -n 3`},
			want: []string{"git branch", "go list", "git -C /other/repo log"},
		},
		{
			name: "词边界检查 python 不覆盖 python3",
			cmds: []string{`python3 -V`},
			want: []string{"python3"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prefixes := base
			if tc.name == "词边界检查 python 不覆盖 python3" {
				prefixes = append(append([]string(nil), base...), "python")
			}
			got := agyUncoveredAllowRules(tc.cmds, prefixes)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAgyPlanReadOnlySettingsWithExtra(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	allow := parseAllow(t, agyPlanReadOnlySettingsWithExtra(dir, []string{"python3", "swift", "bad(cmd)", "python3"}))
	containsAll(t, allow, "command(pdftotext)", "command(unzip -p)", "command(python3)", "command(swift)")
	for _, a := range allow {
		if strings.Contains(a, "bad") {
			t.Fatalf("非法条目不该进入白名单: %q", a)
		}
	}
}

// 交互式放行（临时/永久）：被拒后触发 OnPermission，用户放行后关闭旧进程、以 --resume + 新 --settings 重启并完成本轮。
func TestAgyStreamInteractiveApprovalRestartsWithAllowRule(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	script := `#!/bin/sh
d=$(dirname "$0")
run=0
if [ -f "$d/run.txt" ]; then run=$(cat "$d/run.txt"); fi
run=$((run+1))
printf '%s' "$run" > "$d/run.txt"
printf '%s\n' "$@" > "$d/args_$run.txt"
printf '%s\n' '{"event":"init","conversation_id":"c-pdf","init":{"model":"fake"}}'
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$d/stdin_$run.txt"
  if [ "$run" -eq 1 ]; then
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-pdf","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"我先提取 PDF。"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-pdf","step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"python3 -c \"import fitz; print(1)\""}}}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-pdf","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"python3 -c \"import fitz; print(1)\""},"error":{"type":"TOOL_ERROR","message":"permission check failed for command \"python3 -c ...\": user denied permission to run command"}}}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-pdf","status":"SUCCESS","response":"我先提取 PDF。","denied_actions":[{"action":"command","display_name":"Bash"}]}}'
  else
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-pdf","step_index":3,"state":"ACTIVE","step_type":"agent_response","text_delta":"PDF 全文解析完成。"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-pdf","status":"SUCCESS","response":"PDF 全文解析完成。","denied_actions":[{"action":"command","display_name":"Bash"}]}}'
  fi
done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	msgs := &fakeAgyMsgs{}
	var permMu sync.Mutex
	var gotPerm WorkflowPermissionReq
	permCount := 0

	sess, err := startAgyStreamSession(context.Background(), bin, StreamStartOpts{
		TaskID:   "wf-pdf",
		RunID:    "run-pdf",
		Role:     wfRolePM,
		WorkDir:  dir,
		Endpoint: RoleEndpoint{Agent: agentAgy, Model: "gemini-4-neon", PermissionMode: "plan"},
		CB: StreamCallbacks{
			OnMsg: msgs.add,
			OnPermission: func(req WorkflowPermissionReq, respond func(allow bool, permanent bool, note string)) {
				permMu.Lock()
				gotPerm = req
				permCount++
				permMu.Unlock()
				go respond(true, false, "")
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	res := sendFakeTurn(t, sess, "请阅读 PDF 手册")
	if res.IsError {
		t.Fatalf("批准重启后应当成功，得到错误: %s", res.Error)
	}
	if res.Text != "PDF 全文解析完成。" {
		t.Fatalf("回复不对: %q", res.Text)
	}
	if !sess.Alive() {
		t.Fatal("重启后的会话应当仍保持存活")
	}

	permMu.Lock()
	pc := permCount
	perm := gotPerm
	permMu.Unlock()
	if pc != 1 {
		t.Fatalf("应当弹出 1 次权限审批，实际 %d 次", pc)
	}
	if !perm.CanPermanent || !slices.Equal(perm.AllowRules, []string{"python3"}) {
		t.Fatalf("权限请求规则不对: canPermanent=%v allowRules=%v", perm.CanPermanent, perm.AllowRules)
	}

	rawRun, _ := os.ReadFile(filepath.Join(dir, "run.txt"))
	if strings.TrimSpace(string(rawRun)) != "2" {
		t.Fatalf("应当重启到第 2 个进程，实际 %q", string(rawRun))
	}
	args2Bytes, err := os.ReadFile(filepath.Join(dir, "args_2.txt"))
	if err != nil {
		t.Fatalf("缺少第 2 次启动参数: %v", err)
	}
	args2 := "\n" + string(args2Bytes)
	for _, want := range []string{"\n--resume\nc-pdf\n", "\n--mode\nplan\n", "\n--sandbox\n"} {
		if !strings.Contains(args2, want) {
			t.Fatalf("重启进程缺参数 %q:\n%s", strings.TrimSpace(want), string(args2Bytes))
		}
	}
	lines2 := strings.Split(string(args2Bytes), "\n")
	var allow2 []string
	for i, l := range lines2 {
		if l == "--settings" && i+1 < len(lines2) {
			allow2 = parseAllow(t, lines2[i+1])
		}
	}
	containsAll(t, allow2, "command(python3)", "command(pdftotext)")
	if !sess.ExtraAllowMatches([]string{"python3"}) {
		t.Fatal("ExtraAllowMatches 应当包含新放行的 python3")
	}
}

// 用户在交互式审批中点拒绝：不重启进程，通知模型改用其他方式继续完成。
func TestAgyStreamInteractiveApprovalDeniedContinuesWithoutRestart(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	script := `#!/bin/sh
d=$(dirname "$0")
run=0
if [ -f "$d/run.txt" ]; then run=$(cat "$d/run.txt"); fi
run=$((run+1))
printf '%s' "$run" > "$d/run.txt"
printf '%s\n' '{"event":"init","conversation_id":"c-deny","init":{"model":"fake"}}'
n=0
while IFS= read -r line; do
  n=$((n+1))
  printf '%s\n' "$line" >> "$d/stdin.txt"
  if [ "$n" -eq 1 ]; then
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-deny","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"python3 dump.py"},"error":{"type":"TOOL_ERROR","message":"permission check failed"}}}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-deny","status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}}'
  else
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-deny","step_index":3,"state":"ACTIVE","step_type":"agent_response","text_delta":"好的，已改用其他方式说明。"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"c-deny","status":"SUCCESS","response":"好的，已改用其他方式说明。","denied_actions":[{"action":"command","display_name":"Bash"}]}}'
  fi
done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	sess, err := startAgyStreamSession(context.Background(), bin, StreamStartOpts{
		TaskID:   "wf-deny",
		RunID:    "run-deny",
		Role:     wfRolePM,
		WorkDir:  dir,
		Endpoint: RoleEndpoint{Agent: agentAgy, Model: "gemini-4-neon", PermissionMode: "plan"},
		CB: StreamCallbacks{
			OnPermission: func(req WorkflowPermissionReq, respond func(allow bool, permanent bool, note string)) {
				go respond(false, false, "请勿运行 python")
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	res := sendFakeTurn(t, sess, "帮我看文件")
	if res.IsError || res.Text != "好的，已改用其他方式说明。" {
		t.Fatalf("拒绝后应优雅续跑，得到 IsError=%v Text=%q Error=%q", res.IsError, res.Text, res.Error)
	}
	rawRun, _ := os.ReadFile(filepath.Join(dir, "run.txt"))
	if strings.TrimSpace(string(rawRun)) != "1" {
		t.Fatalf("拒绝时不应重启子进程，实际启动 %q 次", string(rawRun))
	}
	lines := fakeStdinLines(t, dir)
	if len(lines) != 2 || !strings.Contains(lines[1], "请勿运行 python") {
		t.Fatalf("续跑提示应当包含拒绝理由: %v", lines)
	}
}

// 被拒命令的前缀已经在白名单里（如重定向写入被 plan 模式拦截）时，不该弹窗死循环，直接退回只读续跑提示。
func TestAgyStreamAlreadyCoveredCommandSkipsPermissionPrompt(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeAgy(t, dir,
		`printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"c-redir","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"cat a.txt > b.txt"},"error":{"type":"TOOL_ERROR","message":"permission check failed"}}}}'
		 printf '%s\n' '{"event":"result","result":{"conversation_id":"c-redir","status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}}'`,
		fakeAgyAnswer,
	)
	permCalled := 0
	sess, err := startAgyStreamSession(context.Background(), bin, StreamStartOpts{
		TaskID:   "wf-redir",
		RunID:    "run-redir",
		Role:     wfRolePM,
		WorkDir:  dir,
		Endpoint: RoleEndpoint{Agent: agentAgy, Model: "gemini-4-neon", PermissionMode: "plan"},
		CB: StreamCallbacks{
			OnPermission: func(req WorkflowPermissionReq, respond func(allow bool, permanent bool, note string)) {
				permCalled++
				go respond(true, false, "")
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	res := sendFakeTurn(t, sess, "查看文件")
	if res.IsError || res.Text != "看完了，想先确认三个问题。" {
		t.Fatalf("got IsError=%v Text=%q Error=%q", res.IsError, res.Text, res.Error)
	}
	if permCalled != 0 {
		t.Fatalf("已在白名单的命令不该再弹窗审批，实际触发 %d 次", permCalled)
	}
}

// 等待权限审批期间取消上下文，必须立刻解除阻塞并退出，不泄露进程或卡死。
func TestAgyStreamInteractiveApprovalCancelUnblocks(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeAgy(t, dir, fakeAgyDeny, fakeAgyAnswer)
	permOpened := make(chan struct{}, 1)
	sess, err := startAgyStreamSession(context.Background(), bin, StreamStartOpts{
		TaskID:   "wf-cancel",
		RunID:    "run-cancel",
		Role:     wfRolePM,
		WorkDir:  dir,
		Endpoint: RoleEndpoint{Agent: agentAgy, Model: "gemini-4-neon", PermissionMode: "plan"},
		CB: StreamCallbacks{
			OnPermission: func(req WorkflowPermissionReq, respond func(allow bool, permanent bool, note string)) {
				select {
				case permOpened <- struct{}{}:
				default:
				}
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := sess.SendTurn(ctx, "读取内容")
		errCh <- err
	}()
	select {
	case <-permOpened:
	case <-time.After(5 * time.Second):
		t.Fatal("超时未收到权限请求")
	}
	cancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("取消后应当返回错误")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("取消后 SendTurn 卡死未返回")
	}
}

// 端到端校验 workflowHub 的临时放行 / 永久放行持久化，以及 presets HTTP API 对白名单的读写与校验。
func TestWorkflowAgyAllowPermissionsAndPresetAPI(t *testing.T) {
	s := newTestWorkflowServer(t, t.TempDir(), &mockRunnerFactory{})
	task := &WorkflowTask{
		ID:          "wf-perm-e2e",
		ShortID:     "e2e01",
		Project:     "demo",
		ProjectPath: t.TempDir(),
		Status:      wfTaskIntake,
		RoleConfig:  defaultWorkflowPreset(),
		Messages:    map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(task); err != nil {
		t.Fatal(err)
	}

	// 1. 临时放行：只记入 task.TempAgyAllowCommands，不写入全局 Settings
	var gotTempAllow, gotTempPerm bool
	s.workflows.mu.Lock()
	s.workflows.perms["perm-temp"] = wfPermEntry{
		taskID:       task.ID,
		channel:      "pm",
		agent:        agentAgy,
		allowRules:   []string{"swift"},
		canPermanent: true,
		resolve: func(allow, permanent bool, _ string) {
			gotTempAllow = allow
			gotTempPerm = permanent
		},
	}
	s.workflows.mu.Unlock()
	if err := s.workflows.respondPermission(task.ID, "perm-temp", true, false, ""); err != nil {
		t.Fatalf("temp respondPermission: %v", err)
	}
	if !gotTempAllow || gotTempPerm {
		t.Fatalf("temp resolve got allow=%v permanent=%v", gotTempAllow, gotTempPerm)
	}
	if got := s.workflowAgyAllowCommands(); len(got) != 0 {
		t.Fatalf("临时放行不应写入全局白名单，得到 %v", got)
	}
	tAfterTemp, _ := s.workflows.store.get(task.ID)
	if !slices.Equal(tAfterTemp.TempAgyAllowCommands, []string{"swift"}) {
		t.Fatalf("临时放行应写入任务状态，得到 %v", tAfterTemp.TempAgyAllowCommands)
	}
	if eff := s.workflows.effectiveAgyExtraAllow(task.ID, tAfterTemp); !slices.Equal(eff, []string{"swift"}) {
		t.Fatalf("effectiveAgyExtraAllow = %v", eff)
	}

	// 2. 永久放行：写入全局 Settings，不重复写进 TempAgyAllowCommands
	var gotPermAllow, gotPermFlag bool
	s.workflows.mu.Lock()
	s.workflows.perms["perm-global"] = wfPermEntry{
		taskID:       task.ID,
		channel:      "pm",
		agent:        agentAgy,
		allowRules:   []string{"python3"},
		canPermanent: true,
		resolve: func(allow, permanent bool, _ string) {
			gotPermAllow = allow
			gotPermFlag = permanent
		},
	}
	s.workflows.mu.Unlock()
	if err := s.workflows.respondPermission(task.ID, "perm-global", true, true, ""); err != nil {
		t.Fatalf("permanent respondPermission: %v", err)
	}
	if !gotPermAllow || !gotPermFlag {
		t.Fatalf("permanent resolve got allow=%v permanent=%v", gotPermAllow, gotPermFlag)
	}
	if got := s.workflowAgyAllowCommands(); !slices.Equal(got, []string{"python3"}) {
		t.Fatalf("永久放行应写入全局白名单，得到 %v", got)
	}
	tAfterPerm, _ := s.workflows.store.get(task.ID)
	if !slices.Equal(tAfterPerm.TempAgyAllowCommands, []string{"swift"}) {
		t.Fatalf("永久放行不应混入 TempAgyAllowCommands，得到 %v", tAfterPerm.TempAgyAllowCommands)
	}
	if eff := s.workflows.effectiveAgyExtraAllow(task.ID, tAfterPerm); !slices.Equal(eff, []string{"python3", "swift"}) {
		t.Fatalf("effectiveAgyExtraAllow 应当合并永久+临时，得到 %v", eff)
	}

	// 3. GET /api/workflows/presets 返回自定义与内置白名单
	req := httptest.NewRequest(http.MethodGet, "/api/workflows/presets", nil)
	rec := httptest.NewRecorder()
	s.handleWorkflowPresetsGet(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET presets status=%d body=%s", rec.Code, rec.Body.String())
	}
	var getResp struct {
		AgyAllowCommands        []string `json:"agyAllowCommands"`
		AgyBuiltInAllowCommands []string `json:"agyBuiltInAllowCommands"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &getResp); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(getResp.AgyAllowCommands, []string{"python3"}) {
		t.Fatalf("GET agyAllowCommands = %v", getResp.AgyAllowCommands)
	}
	if !slices.Contains(getResp.AgyBuiltInAllowCommands, "pdftotext") {
		t.Fatalf("GET agyBuiltInAllowCommands 缺少 pdftotext: %v", getResp.AgyBuiltInAllowCommands)
	}

	// 4. PUT /api/workflows/presets 校验非法规则并返回 400
	badBody, _ := json.Marshal(map[string]any{
		"project":          "",
		"preset":           defaultWorkflowPreset(),
		"agyAllowCommands": []string{"python3;rm -rf /"},
	})
	recBad := httptest.NewRecorder()
	s.handleWorkflowPresetsSave(recBad, httptest.NewRequest(http.MethodPut, "/api/workflows/presets", bytes.NewReader(badBody)))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("非法白名单应返回 400，实际 %d: %s", recBad.Code, recBad.Body.String())
	}

	// 5. PUT /api/workflows/presets 正常更新白名单；单项目 reset 不清空全局白名单
	okBody, _ := json.Marshal(map[string]any{
		"project":          "demo",
		"preset":           defaultWorkflowPreset(),
		"agyAllowCommands": []string{"python3", "go list"},
	})
	recOk := httptest.NewRecorder()
	s.handleWorkflowPresetsSave(recOk, httptest.NewRequest(http.MethodPut, "/api/workflows/presets", bytes.NewReader(okBody)))
	if recOk.Code != http.StatusOK {
		t.Fatalf("PUT presets status=%d body=%s", recOk.Code, recOk.Body.String())
	}
	if got := s.workflowAgyAllowCommands(); !slices.Equal(got, []string{"python3", "go list"}) {
		t.Fatalf("更新后白名单 = %v", got)
	}
	resetBody, _ := json.Marshal(map[string]any{"project": "demo", "reset": true})
	recReset := httptest.NewRecorder()
	s.handleWorkflowPresetsSave(recReset, httptest.NewRequest(http.MethodPut, "/api/workflows/presets", bytes.NewReader(resetBody)))
	if recReset.Code != http.StatusOK {
		t.Fatalf("reset presets status=%d body=%s", recReset.Code, recReset.Body.String())
	}
	if got := s.workflowAgyAllowCommands(); !slices.Equal(got, []string{"python3", "go list"}) {
		t.Fatalf("项目 reset 不应清空全局白名单，得到 %v", got)
	}

	// 6. POST /api/workflows/{id}/permission 接口支持 permanent 标记
	var httpAllow, httpPerm bool
	s.workflows.mu.Lock()
	s.workflows.perms["perm-http"] = wfPermEntry{
		taskID:       task.ID,
		channel:      "pm",
		agent:        agentAgy,
		allowRules:   []string{"pandoc"},
		canPermanent: true,
		resolve: func(allow, permanent bool, _ string) {
			httpAllow = allow
			httpPerm = permanent
		},
	}
	s.workflows.mu.Unlock()
	permBody, _ := json.Marshal(map[string]any{"permId": "perm-http", "allow": true, "permanent": true})
	httpReq := httptest.NewRequest(http.MethodPost, "/api/workflows/"+task.ID+"/permission", bytes.NewReader(permBody))
	httpReq.SetPathValue("id", task.ID)
	httpRec := httptest.NewRecorder()
	s.handleWorkflowPermission(httpRec, httpReq)
	if httpRec.Code != http.StatusOK || !httpAllow || !httpPerm {
		t.Fatalf("POST permission status=%d allow=%v perm=%v body=%s", httpRec.Code, httpAllow, httpPerm, httpRec.Body.String())
	}
	if got := s.workflowAgyAllowCommands(); !slices.Equal(got, []string{"python3", "go list", "pandoc"}) {
		t.Fatalf("HTTP 永久放行应追加 pandoc，得到 %v", got)
	}
}

func TestAgyHeadlessJSONIncludesExtraAllow(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	script := `#!/bin/sh
printf '%s\n' "$@" > "$(dirname "$0")/args.txt"
printf '%s\n' '{"status":"SUCCESS","response":"","structured_output":{"verdict":"approve"}}'
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runAgyHeadlessJSON(context.Background(), bin, HeadlessReviewOpts{
		WorkDir:       dir,
		Endpoint:      RoleEndpoint{Agent: agentAgy, Model: "gemini-4-neon", PermissionMode: "plan"},
		Prompt:        "审查",
		Schema:        `{"type":"object"}`,
		Timeout:       10 * time.Second,
		AgyExtraAllow: []string{"python3", "swift"},
	})
	if err != nil {
		t.Fatalf("runAgyHeadlessJSON: %v", err)
	}
	if !isNonEmptyJSONObject(out.StructuredOutput) {
		t.Fatalf("unexpected output: %s", out.StructuredOutput)
	}
	allow := allowFromArgs(t, dir)
	containsAll(t, allow, "command(pdftotext)", "command(python3)", "command(swift)")
}

type mockAgyAllowSession struct {
	sid        string
	workDir    string
	extraAllow []string
	alive      bool
	closed     bool
}

func (m *mockAgyAllowSession) SendTurn(context.Context, string) (StreamTurnResult, error) {
	return StreamTurnResult{SessionID: m.sid, Text: "ok"}, nil
}
func (m *mockAgyAllowSession) Interrupt() error  { return nil }
func (m *mockAgyAllowSession) Close() error      { m.closed = true; m.alive = false; return nil }
func (m *mockAgyAllowSession) SessionID() string { return m.sid }
func (m *mockAgyAllowSession) Alive() bool       { return m.alive }
func (m *mockAgyAllowSession) WorkDir() string   { return m.workDir }
func (m *mockAgyAllowSession) ExtraAllowMatches(desired []string) bool {
	want := filterValidAgyAllowRules(desired)
	if len(want) != len(m.extraAllow) {
		return false
	}
	set := map[string]bool{}
	for _, r := range m.extraAllow {
		set[r] = true
	}
	for _, r := range want {
		if !set[r] {
			return false
		}
	}
	return true
}

type captureStartFactory struct {
	mu    sync.Mutex
	calls []StreamStartOpts
}

func (f *captureStartFactory) StartStream(_ context.Context, opts StreamStartOpts) (StreamSession, error) {
	f.mu.Lock()
	f.calls = append(f.calls, opts)
	f.mu.Unlock()
	sid := opts.ResumeID
	if sid == "" {
		sid = "sid-new"
	}
	return &mockAgyAllowSession{
		sid:        sid,
		workDir:    opts.WorkDir,
		extraAllow: filterValidAgyAllowRules(opts.AgyExtraAllow),
		alive:      true,
	}, nil
}

func (f *captureStartFactory) RunHeadlessJSON(context.Context, HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	return HeadlessReviewOutput{}, nil
}

// 全局永久白名单变更后，getOrStartSession 必须驱逐白名单过期的空闲 AGY 会话，并用原 sessionID 续接重建。
func TestWorkflowHubEvictsIdleAgySessionWhenAllowListChanges(t *testing.T) {
	fac := &captureStartFactory{}
	s := newTestWorkflowServer(t, t.TempDir(), fac)
	workDir := t.TempDir()
	task := &WorkflowTask{
		ID:          "wf-evict-allow",
		ShortID:     "ev01",
		Project:     "demo",
		ProjectPath: workDir,
		Status:      wfTaskIntake,
		RoleConfig:  defaultWorkflowPreset(),
		Messages:    map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(task); err != nil {
		t.Fatal(err)
	}

	ep := RoleEndpoint{Agent: agentAgy, PermissionMode: "plan"}
	s1, _, err := s.workflows.getOrStartSession(context.Background(), task, "pm", wfRolePM, "", workDir, "", ep)
	if err != nil {
		t.Fatal(err)
	}
	// 白名单未变化时直接复用同一会话
	s1Again, _, err := s.workflows.getOrStartSession(context.Background(), task, "pm", wfRolePM, "", workDir, "", ep)
	if err != nil || s1Again != s1 {
		t.Fatalf("白名单未变应复用原会话: err=%v same=%v", err, s1Again == s1)
	}

	// 用户在设置页新增全局永久放行规则
	if _, err := s.saveWorkflowAgyAllowCommands([]string{"python3"}); err != nil {
		t.Fatal(err)
	}
	s2, _, err := s.workflows.getOrStartSession(context.Background(), task, "pm", wfRolePM, "", workDir, "", ep)
	if err != nil {
		t.Fatal(err)
	}
	if s2 == s1 {
		t.Fatal("白名单变化后必须驱逐旧会话并重建")
	}
	if !s1.(*mockAgyAllowSession).closed {
		t.Fatal("旧会话应当被关闭")
	}
	if len(fac.calls) != 2 {
		t.Fatalf("应当启动 2 次会话，实际 %d 次", len(fac.calls))
	}
	if fac.calls[1].ResumeID != "sid-new" {
		t.Fatalf("重建时应携带旧会话 ID 续接，实际 ResumeID=%q", fac.calls[1].ResumeID)
	}
	if !slices.Equal(fac.calls[1].AgyExtraAllow, []string{"python3"}) {
		t.Fatalf("重建时应携带最新白名单，实际 %v", fac.calls[1].AgyExtraAllow)
	}
}

func TestAgyShellParserIgnoresHeredocBodyAndControlKeywords(t *testing.T) {
	heredocCmd := "python3 - <<'EOF'\nimport json\nrm = 0\nsh = 'x'\nEOF\necho done"
	got := agyUncoveredAllowRules([]string{heredocCmd}, agyPlanAllowPrefixes("/tmp/proj", nil))
	if !slices.Equal(got, []string{"python3"}) {
		t.Fatalf("heredoc 应仅提取 python3，绝不能把正文 rm/import/EOF 提取进白名单，得到 %v", got)
	}

	heredocTabs := "python3 - <<-EOF\n\tcurl = 1\n\tEOF"
	if gotTabs := agyUncoveredAllowRules([]string{heredocTabs}, agyPlanAllowPrefixes("/tmp/proj", nil)); !slices.Equal(gotTabs, []string{"python3"}) {
		t.Fatalf("<<- heredoc 应仅提取 python3，得到 %v", gotTabs)
	}

	loopCmd := `for f in *.pdf; do python3 parse.py "$f"; done`
	if gotLoop := agyUncoveredAllowRules([]string{loopCmd}, agyPlanAllowPrefixes("/tmp/proj", nil)); !slices.Equal(gotLoop, []string{"python3"}) {
		t.Fatalf("for/do/done 循环应剥离关键字提取 python3，得到 %v", gotLoop)
	}

	ifCmd := `if [ -f a ]; then python3 a.py; else node b.js; fi`
	if gotIf := agyUncoveredAllowRules([]string{ifCmd}, agyPlanAllowPrefixes("/tmp/proj", nil)); !slices.Equal(gotIf, []string{"python3", "node"}) {
		t.Fatalf("if/then/else/fi 应提取 [python3 node]，得到 %v", gotIf)
	}

	// 严格拒绝 shell 关键字本身写入白名单
	for _, kw := range []string{"if", "then", "do", "done", "for", "fi"} {
		if _, err := normalizeAgyAllowRule(kw); err == nil {
			t.Fatalf("normalizeAgyAllowRule(%q) 应当报错", kw)
		}
	}

	// 双引号命令替换中的 heredoc + 三引号脚本：绝不把正文里的 date / print 提取进白名单
	nestedHeredoc := "report=\"$(python3 - <<'PY'\nprint(\"\"\"\ndate\n\"\"\")\nPY\n)\""
	if gotNested := agyUncoveredAllowRules([]string{nestedHeredoc}, agyPlanAllowPrefixes("/tmp/proj", nil)); !slices.Equal(gotNested, []string{"python3"}) {
		t.Fatalf("双引号命令替换内嵌 heredoc 应仅提取 [python3]，得到 %v", gotNested)
	}

	// 未闭合命令替换或反引号命令替换：保守返回空切片（fail-closed）
	if gotUnclosed := agyUncoveredAllowRules([]string{"report=\"$(python3 - <<'PY'\nrm = 1"}, nil); len(gotUnclosed) != 0 {
		t.Fatalf("未闭合命令替换应保守返回空，得到 %v", gotUnclosed)
	}
	if gotBacktick := agyUncoveredAllowRules([]string{"x=`python3 -c 'print(1)'`"}, nil); len(gotBacktick) != 0 {
		t.Fatalf("反引号命令替换应保守返回空，得到 %v", gotBacktick)
	}

	// 空串分隔符 heredoc（<<'' / <<"" / <<-''）：正文必须在空行前全部消费，绝不泄漏到白名单
	emptyDelimCmd := "cat <<''\nimport json\nrm -rf /tmp/x\n\npython3 -V"
	if gotEmpty := agyUncoveredAllowRules([]string{emptyDelimCmd}, agyPlanAllowPrefixes("/tmp/proj", nil)); !slices.Equal(gotEmpty, []string{"python3"}) {
		t.Fatalf("<<'' 空分隔符 heredoc 不应泄漏正文，得到 %v", gotEmpty)
	}
	emptyDoubleDelimCmd := "cat <<\"\"\nimport os\n\nswift --version"
	if gotEmpty2 := agyUncoveredAllowRules([]string{emptyDoubleDelimCmd}, agyPlanAllowPrefixes("/tmp/proj", nil)); !slices.Equal(gotEmpty2, []string{"swift"}) {
		t.Fatalf("<<\"\" 空分隔符 heredoc 不应泄漏正文，得到 %v", gotEmpty2)
	}
	emptyTabDelimCmd := "cat <<-''\n\timport sys\n\t\npython3 -V"
	if gotEmpty3 := agyUncoveredAllowRules([]string{emptyTabDelimCmd}, agyPlanAllowPrefixes("/tmp/proj", nil)); !slices.Equal(gotEmpty3, []string{"python3"}) {
		t.Fatalf("<<-'' 制表符空分隔符 heredoc 不应泄漏正文，得到 %v", gotEmpty3)
	}
	// 非法 heredoc 分隔符（未闭合引号或缺失分隔符）：fail-closed
	for _, badHeredoc := range []string{"cat <<'EOF\npython3 -V", "cat <<\npython3 -V"} {
		if gotBad := agyUncoveredAllowRules([]string{badHeredoc}, agyPlanAllowPrefixes("/tmp/proj", nil)); len(gotBad) != 0 {
			t.Fatalf("非法 heredoc %q 应当 fail-closed 返回空，得到 %v", badHeredoc, gotBad)
		}
	}

	// 命令替换 / 算术展开处于路径、子命令或命令名位置：绝不生成虚假占位规则（如 git -C x status / npm x / x）
	for _, dynCmd := range []string{
		`git -C "$(pwd)" status`,
		`git -C $(pwd)/sub status`,
		`git -C $((1+2)) status`,
		`npm $(echo run) build`,
		`$(echo git) status`,
	} {
		if gotDyn := agyUncoveredAllowRules([]string{dynCmd}, agyPlanAllowPrefixes("/tmp/proj", nil)); len(gotDyn) != 0 {
			t.Fatalf("动态替换位置 %q 不应生成虚假规则，得到 %v", dynCmd, gotDyn)
		}
	}
	// 命令替换位于尾部参数或环境变量赋值中时，仍应正确提取外层和内层真实命令
	if gotBoth := agyUncoveredAllowRules([]string{`python3 -c "$(swift -e 'print(1)')"`}, agyPlanAllowPrefixes("/tmp/proj", nil)); !slices.Equal(gotBoth, []string{"swift", "python3"}) {
		t.Fatalf("尾部参数中的命令替换应提取内外层真实命令 [swift python3]，得到 %v", gotBoth)
	}
	if gotEnv := agyUncoveredAllowRules([]string{`FOO=$(swift -e 'print(1)') python3 a.py`}, agyPlanAllowPrefixes("/tmp/proj", nil)); !slices.Equal(gotEnv, []string{"swift", "python3"}) {
		t.Fatalf("环境变量赋值中的命令替换应提取 [swift python3]，得到 %v", gotEnv)
	}
}

func TestAgyRuleForSegmentRejectsOverbroadSubcommandAndArchiveFallbacks(t *testing.T) {
	// 带前置选项的子命令工具与无 -flag 的归档工具必须拒绝回退裸命令
	overbroad := []string{
		"npm --prefix server/ui test",
		"kubectl -n prod get pods",
		"docker --context prod ps",
		"gh -R owner/repo pr list",
		"unzip archive.zip",
		"tar tf archive.tar",
	}
	if got := agyUncoveredAllowRules(overbroad, nil); len(got) != 0 {
		t.Fatalf("无法确定安全子命令/只读 flag 时绝不能回退裸命令，得到 %v", got)
	}

	// 精确子命令与带 -flag 的归档命令照常提取最小规则
	precise := []string{
		"npm test",
		"unzip -l archive.zip",
		"tar -tf archive.tar",
	}
	if got := agyUncoveredAllowRules(precise, nil); !slices.Equal(got, []string{"npm test", "unzip -l", "tar -tf"}) {
		t.Fatalf("精确子命令/flag 提取失败，得到 %v", got)
	}
}

func TestAgySandboxIsolationAndPresetDeltaAndConcurrentPerm(t *testing.T) {
	fac := &captureStartFactory{}
	s := newTestWorkflowServer(t, t.TempDir(), fac)
	if _, err := s.saveWorkflowAgyAllowCommands([]string{"python3"}); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	task := &WorkflowTask{
		ID:          "wf-iso",
		ShortID:     "iso1",
		Project:     "demo",
		ProjectPath: workDir,
		Status:      wfTaskExecuting,
		RoleConfig:  defaultWorkflowPreset(),
		Units:       []*WorkflowUnit{{ID: "u01", FeatureID: "f1", Title: "dev unit", Status: wfUnitCoding}},
		Messages:    map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(task); err != nil {
		t.Fatal(err)
	}

	// 1. 非 plan 模式（accept-edits）绝不继承全局 plan 只读白名单，且不提供 Refresh 钩子
	_, _, err := s.workflows.getOrStartSession(context.Background(), task, "u01", wfRoleDeveloper, "u01", workDir, "", RoleEndpoint{
		Agent:          agentAgy,
		PermissionMode: "accept-edits",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fac.calls) != 1 || len(fac.calls[0].AgyExtraAllow) != 0 || fac.calls[0].AgyRefreshExtraAllow != nil {
		t.Fatalf("accept-edits 不应继承 plan 全局白名单: extra=%v hasRefresh=%v", fac.calls[0].AgyExtraAllow, fac.calls[0].AgyRefreshExtraAllow != nil)
	}

	// 2. PUT /api/workflows/presets 省略白名单字段时，不覆盖已有全局白名单；增量 add/remove 保留并发新增规则
	omitBody, _ := json.Marshal(map[string]any{"project": "demo", "preset": defaultWorkflowPreset()})
	recOmit := httptest.NewRecorder()
	s.handleWorkflowPresetsSave(recOmit, httptest.NewRequest(http.MethodPut, "/api/workflows/presets", bytes.NewReader(omitBody)))
	if recOmit.Code != http.StatusOK {
		t.Fatalf("omit save status=%d body=%s", recOmit.Code, recOmit.Body.String())
	}
	if got := s.workflowAgyAllowCommands(); !slices.Equal(got, []string{"python3"}) {
		t.Fatalf("省略白名单保存不应改动全局白名单，得到 %v", got)
	}

	if _, err := s.addWorkflowAgyAllowCommands([]string{"swift"}); err != nil {
		t.Fatal(err)
	}
	patchBody, _ := json.Marshal(map[string]any{
		"project":        "demo",
		"preset":         defaultWorkflowPreset(),
		"agyAllowAdd":    []string{"go list"},
		"agyAllowRemove": []string{"python3"},
	})
	recPatch := httptest.NewRecorder()
	s.handleWorkflowPresetsSave(recPatch, httptest.NewRequest(http.MethodPut, "/api/workflows/presets", bytes.NewReader(patchBody)))
	if recPatch.Code != http.StatusOK {
		t.Fatalf("patch save status=%d body=%s", recPatch.Code, recPatch.Body.String())
	}
	// 并发追加的 swift 必须被保留，python3 被移除，go list 被新增
	if got := s.workflowAgyAllowCommands(); !slices.Equal(got, []string{"swift", "go list"}) {
		t.Fatalf("增量更新应保留并发新增规则 swift，得到 %v", got)
	}

	// 3. 并发拒绝与永久放行：拒绝胜出后，永久放行返回 ErrNotExist 且不污染全局白名单
	s.workflows.mu.Lock()
	s.workflows.perms["perm-race"] = wfPermEntry{
		taskID:       task.ID,
		channel:      "pm",
		agent:        agentAgy,
		allowRules:   []string{"curl"},
		canPermanent: true,
		planMode:     true,
	}
	s.workflows.mu.Unlock()
	if err := s.workflows.respondPermission(task.ID, "perm-race", false, false, "reject"); err != nil {
		t.Fatalf("reject failed: %v", err)
	}
	if err := s.workflows.respondPermission(task.ID, "perm-race", true, true, ""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("二次永久放行应返回 ErrNotExist，得到 %v", err)
	}
	if got := s.workflowAgyAllowCommands(); slices.Contains(got, "curl") {
		t.Fatalf("拒绝胜出后绝不能写入 curl，得到 %v", got)
	}
}

type blockingAgySession struct {
	mu         sync.Mutex
	sid        string
	workDir    string
	extraAllow []string
	alive      bool
	closed     bool
	started    chan struct{}
	release    chan struct{}
	closedMid  bool
}

func (b *blockingAgySession) SendTurn(ctx context.Context, _ string) (StreamTurnResult, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		b.mu.Lock()
		wasClosed := b.closed
		b.mu.Unlock()
		if wasClosed {
			b.closedMid = true
			return StreamTurnResult{IsError: true, Error: "closed mid-turn"}, errors.New("closed mid-turn")
		}
		return StreamTurnResult{SessionID: b.sid, Text: "done"}, nil
	case <-ctx.Done():
		return StreamTurnResult{IsError: true, Error: ctx.Err().Error()}, ctx.Err()
	}
}
func (b *blockingAgySession) Interrupt() error { return nil }
func (b *blockingAgySession) Close() error {
	b.mu.Lock()
	b.closed = true
	b.alive = false
	b.mu.Unlock()
	return nil
}
func (b *blockingAgySession) SessionID() string { return b.sid }
func (b *blockingAgySession) Alive() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.alive
}
func (b *blockingAgySession) WorkDir() string { return b.workDir }
func (b *blockingAgySession) ExtraAllowMatches(desired []string) bool {
	want := filterValidAgyAllowRules(desired)
	if len(want) != len(b.extraAllow) {
		return false
	}
	set := map[string]bool{}
	for _, r := range b.extraAllow {
		set[r] = true
	}
	for _, r := range want {
		if !set[r] {
			return false
		}
	}
	return true
}

type queuedTurnFactory struct {
	mu       sync.Mutex
	calls    []StreamStartOpts
	first    *blockingAgySession
	second   *mockAgyAllowSession
}

func (f *queuedTurnFactory) StartStream(_ context.Context, opts StreamStartOpts) (StreamSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, opts)
	if len(f.calls) == 1 {
		f.first = &blockingAgySession{
			sid:        "sid-1",
			workDir:    opts.WorkDir,
			extraAllow: filterValidAgyAllowRules(opts.AgyExtraAllow),
			alive:      true,
			started:    make(chan struct{}, 1),
			release:    make(chan struct{}),
		}
		return f.first, nil
	}
	f.second = &mockAgyAllowSession{
		sid:        opts.ResumeID,
		workDir:    opts.WorkDir,
		extraAllow: filterValidAgyAllowRules(opts.AgyExtraAllow),
		alive:      true,
	}
	return f.second, nil
}
func (f *queuedTurnFactory) RunHeadlessJSON(context.Context, HeadlessReviewOpts) (HeadlessReviewOutput, error) {
	return HeadlessReviewOutput{}, nil
}

// 白名单变更后发送排队追问：必须等正在执行的旧轮次完成后再驱逐旧会话，严禁中途杀掉旧会话。
func TestQueuedTurnWaitsBeforeEvictingAgySessionOnAllowListChange(t *testing.T) {
	fac := &queuedTurnFactory{}
	s := newTestWorkflowServer(t, t.TempDir(), fac)
	workDir := t.TempDir()
	task := &WorkflowTask{
		ID:          "wf-queue-evict",
		ShortID:     "qe01",
		Project:     "demo",
		ProjectPath: workDir,
		Status:      wfTaskIntake,
		RoleConfig:  defaultWorkflowPreset(),
		Messages:    map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(task); err != nil {
		t.Fatal(err)
	}
	ep := RoleEndpoint{Agent: agentAgy, PermissionMode: "plan"}

	errCh1 := make(chan error, 1)
	go func() {
		_, err := s.workflows.sendTurnManaged(context.Background(), task, "pm", wfRolePM, "", workDir, "", ep, "turn 1")
		errCh1 <- err
	}()
	// 等第 1 轮已进入 SendTurn
	deadline := time.Now().Add(3 * time.Second)
	for {
		fac.mu.Lock()
		first := fac.first
		fac.mu.Unlock()
		if first != nil {
			<-first.started
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first turn did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 全局白名单更新后发起第 2 轮排队追问
	if _, err := s.saveWorkflowAgyAllowCommands([]string{"python3"}); err != nil {
		t.Fatal(err)
	}
	errCh2 := make(chan error, 1)
	go func() {
		_, err := s.workflows.sendTurnManaged(context.Background(), task, "pm", wfRolePM, "", workDir, "sid-1", ep, "turn 2")
		errCh2 <- err
	}()

	time.Sleep(80 * time.Millisecond)
	if !fac.first.Alive() {
		t.Fatal("排队追问绝不能在旧轮次完成前关闭正在执行的 AGY 会话")
	}
	close(fac.first.release)

	if err := <-errCh1; err != nil {
		t.Fatalf("first turn failed: %v", err)
	}
	if err := <-errCh2; err != nil {
		t.Fatalf("second turn failed: %v", err)
	}
	if fac.first.closedMid {
		t.Fatal("first turn was killed mid-flight")
	}
	if len(fac.calls) != 2 || !slices.Equal(fac.calls[1].AgyExtraAllow, []string{"python3"}) {
		t.Fatalf("second turn should rebuild with new allowlist, calls=%d allow=%v", len(fac.calls), fac.calls[1].AgyExtraAllow)
	}
}

// 审批重启期间，若设置页已撤销旧永久规则 X，新建子进程必须以最新权威白名单启动，不再携带已撤销的 X。
func TestAgyApprovalRestartDropsRevokedPermanentRule(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	script := `#!/bin/sh
dir="$(dirname "$0")"
count=0
[ -f "$dir/count" ] && count="$(cat "$dir/count")"
count=$((count + 1))
printf '%s' "$count" > "$dir/count"
printf '%s\n' "$@" > "$dir/args.$count"
printf '%s\n' '{"event":"init","conversation_id":"sid-revoke","init":{"model":"fake"}}'
while IFS= read -r _; do
  if [ "$count" -eq 1 ]; then
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"sid-revoke","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"尝试运行。"}}'
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"sid-revoke","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"swift --version"},"error":{"type":"TOOL_ERROR","message":"permission check failed for command \"swift --version\": user denied permission"}}}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"sid-revoke","status":"SUCCESS","response":"尝试运行。","denied_actions":[{"action":"command","display_name":"Bash"}]}}'
  else
    printf '%s\n' '{"event":"step_update","step_update":{"conversation_id":"sid-revoke","step_index":3,"state":"ACTIVE","step_type":"agent_response","text_delta":"ok"}}'
    printf '%s\n' '{"event":"result","result":{"conversation_id":"sid-revoke","status":"SUCCESS","response":"ok","denied_actions":[{"action":"command","display_name":"Bash"}]}}'
  fi
done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// 初始含已放行规则 python3；审批期间模拟用户在设置页撤销 python3 并仅批准 swift
	currentAllow := []string{"python3"}
	sess, err := startAgyStreamSession(context.Background(), bin, StreamStartOpts{
		WorkDir:       dir,
		Endpoint:      RoleEndpoint{Agent: agentAgy, PermissionMode: "plan"},
		AgyExtraAllow: []string{"python3"},
		AgyRefreshExtraAllow: func() []string {
			return append([]string(nil), currentAllow...)
		},
		CB: StreamCallbacks{
			OnPermission: func(req WorkflowPermissionReq, respond func(allow bool, permanent bool, note string)) {
				currentAllow = []string{"swift"} // python3 已被撤销，仅保留新批的 swift
				respond(true, false, "")
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	res, err := sess.SendTurn(context.Background(), "run")
	if err != nil || res.IsError {
		t.Fatalf("SendTurn failed: res=%+v err=%v", res, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "args.2"))
	if err != nil {
		t.Fatalf("missing args.2: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var settingsJSON string
	for i := 0; i+1 < len(lines); i++ {
		if lines[i] == "--settings" {
			settingsJSON = lines[i+1]
		}
	}
	if strings.Contains(settingsJSON, "command(python3)") {
		t.Fatalf("重启后不应再包含已撤销的 python3: %s", settingsJSON)
	}
	if !strings.Contains(settingsJSON, "command(swift)") {
		t.Fatalf("重启后应包含新批准的 swift: %s", settingsJSON)
	}
}

// 切换 AGY 权限模式（如 auto -> plan 或 plan -> auto）即使两侧额外白名单均为空，也必须驱逐旧进程并重建会话。
func TestWorkflowHubEvictsSessionWhenPermissionModeChanges(t *testing.T) {
	fac := &captureStartFactory{}
	s := newTestWorkflowServer(t, t.TempDir(), fac)
	workDir := t.TempDir()
	task := &WorkflowTask{
		ID:          "wf-mode-switch",
		ShortID:     "ms01",
		Project:     "demo",
		ProjectPath: workDir,
		Status:      wfTaskPlanning,
		RoleConfig:  defaultWorkflowPreset(),
		Messages:    map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(task); err != nil {
		t.Fatal(err)
	}

	s1, _, err := s.workflows.getOrStartSession(context.Background(), task, "architect", wfRoleArchitect, "", workDir, "", RoleEndpoint{
		Agent:          agentAgy,
		PermissionMode: "auto",
	})
	if err != nil {
		t.Fatal(err)
	}
	s2, _, err := s.workflows.getOrStartSession(context.Background(), task, "architect", wfRoleArchitect, "", workDir, "", RoleEndpoint{
		Agent:          agentAgy,
		PermissionMode: "plan",
	})
	if err != nil {
		t.Fatal(err)
	}
	if s2 == s1 {
		t.Fatal("权限模式从 auto 切到 plan 必须驱逐旧会话并重建，绝不能复用无沙箱进程")
	}
	if !s1.(*mockAgyAllowSession).closed {
		t.Fatal("旧 auto 会话应当被关闭")
	}
	if len(fac.calls) != 2 || fac.calls[1].Endpoint.PermissionMode != "plan" {
		t.Fatalf("重建参数不符: calls=%d mode=%q", len(fac.calls), fac.calls[1].Endpoint.PermissionMode)
	}
}

// 跨 CLI 切换（如 claude -> agy）时，无论旧会话当前是否存活，getOrStartSession 都必须清空旧 CLI 的 resumeID；
// 同 CLI 仅切权限模式时则保留 resumeID。
func TestWorkflowHubClearsCrossCLIResumeID(t *testing.T) {
	fac := &captureStartFactory{}
	s := newTestWorkflowServer(t, t.TempDir(), fac)
	workDir := t.TempDir()
	task := &WorkflowTask{
		ID:          "wf-cross-cli",
		ShortID:     "cc01",
		Project:     "demo",
		ProjectPath: workDir,
		Status:      wfTaskPlanning,
		RoleConfig:  defaultWorkflowPreset(),
		Messages:    map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(task); err != nil {
		t.Fatal(err)
	}

	// 1) 在线会话跨 CLI 驱逐：claude -> agy，调用方显式传入旧 claude sessionID
	sClaude, _, err := s.workflows.getOrStartSession(context.Background(), task, "architect", wfRoleArchitect, "", workDir, "", RoleEndpoint{
		Agent:          agentClaude,
		PermissionMode: "plan",
	})
	if err != nil {
		t.Fatal(err)
	}
	claudeSID := "claude-sid-live"
	sClaude.(*mockAgyAllowSession).sid = claudeSID
	// 同步持久化 NativeSessionID 供后续离线场景校验
	if _, err := s.workflows.store.update(task.ID, 0, func(t *WorkflowTask) error {
		if len(t.Runs) > 0 {
			t.Runs[len(t.Runs)-1].NativeSessionID = claudeSID
		}
		t.ArchitectSessionID = claudeSID
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	sAgy, _, err := s.workflows.getOrStartSession(context.Background(), task, "architect", wfRoleArchitect, "", workDir, claudeSID, RoleEndpoint{
		Agent:          agentAgy,
		PermissionMode: "plan",
	})
	if err != nil {
		t.Fatal(err)
	}
	if sAgy == sClaude || !sClaude.(*mockAgyAllowSession).closed {
		t.Fatal("跨 CLI 切换必须驱逐旧 claude 会话")
	}
	if len(fac.calls) != 2 || fac.calls[1].ResumeID != "" {
		t.Fatalf("跨 CLI 重建绝不能传入旧 CLI 的 resumeID，得到 %q", fac.calls[1].ResumeID)
	}

	// 2) 旧会话已退出（h.sessions/h.sessionMeta 为空）时，通过持久化 Runs 识别跨 CLI sessionID 并清空
	s.workflows.closeSession(task.ID, "architect")
	if _, _, err := s.workflows.getOrStartSession(context.Background(), task, "architect", wfRoleArchitect, "", workDir, claudeSID, RoleEndpoint{
		Agent:          agentAgy,
		PermissionMode: "plan",
	}); err != nil {
		t.Fatal(err)
	}
	if len(fac.calls) != 3 || fac.calls[2].ResumeID != "" {
		t.Fatalf("旧会话已退出后的跨 CLI 启动同样必须清空旧 CLI resumeID，得到 %q", fac.calls[2].ResumeID)
	}

	// 3) 同 CLI 仅切换权限模式（agy plan -> agy auto）：保留同 CLI resumeID
	agySID := "agy-sid-keep"
	if _, err := s.workflows.store.update(task.ID, 0, func(t *WorkflowTask) error {
		t.Runs[len(t.Runs)-1].NativeSessionID = agySID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.workflows.getOrStartSession(context.Background(), task, "architect", wfRoleArchitect, "", workDir, agySID, RoleEndpoint{
		Agent:          agentAgy,
		PermissionMode: "auto",
	}); err != nil {
		t.Fatal(err)
	}
	if len(fac.calls) != 4 || fac.calls[3].ResumeID != agySID {
		t.Fatalf("同 CLI 切换权限模式应保留 resumeID %q，得到 %q", agySID, fac.calls[3].ResumeID)
	}
}

type onCloseHookSession struct {
	*mockAgyAllowSession
	onClose func()
}

func (o *onCloseHookSession) Close() error {
	if o.onClose != nil {
		o.onClose()
	}
	return o.mockAgyAllowSession.Close()
}

type closeHookFactory struct {
	captureStartFactory
	onFirstClose func()
}

func (f *closeHookFactory) StartStream(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
	sess, err := f.captureStartFactory.StartStream(ctx, opts)
	if err != nil {
		return nil, err
	}
	if len(f.calls) == 1 {
		return &onCloseHookSession{
			mockAgyAllowSession: sess.(*mockAgyAllowSession),
			onClose:             f.onFirstClose,
		}, nil
	}
	return sess, nil
}

// 普通驱逐重建期间（h.closeSession 正在关闭旧会话时）若全局白名单被撤销/更新，
// 新建会话启动前必须重新拉取权威白名单，绝不使用 closeSession 之前的陈旧快照。
func TestWorkflowHubRefreshesAgyAllowAfterCloseSession(t *testing.T) {
	fac := &closeHookFactory{}
	s := newTestWorkflowServer(t, t.TempDir(), fac)
	workDir := t.TempDir()
	if _, err := s.saveWorkflowAgyAllowCommands([]string{"python3"}); err != nil {
		t.Fatal(err)
	}
	task := &WorkflowTask{
		ID:          "wf-refresh-after-close",
		ShortID:     "rc01",
		Project:     "demo",
		ProjectPath: workDir,
		Status:      wfTaskIntake,
		RoleConfig:  defaultWorkflowPreset(),
		Messages:    map[string][]WorkflowMsg{},
	}
	if _, err := s.workflows.store.put(task); err != nil {
		t.Fatal(err)
	}
	// 第一次启动带 python3
	fac.onFirstClose = func() {
		// 模拟旧进程退出等待窗口中用户在设置页撤销 python3 并改为 swift
		_, _ = s.saveWorkflowAgyAllowCommands([]string{"swift"})
	}
	ep := RoleEndpoint{Agent: agentAgy, PermissionMode: "plan"}
	if _, _, err := s.workflows.getOrStartSession(context.Background(), task, "pm", wfRolePM, "", workDir, "", ep); err != nil {
		t.Fatal(err)
	}
	// 触发一次驱逐（先加上 node 导致 allowOK=false，关闭旧会话回调里把全局白名单改成仅剩 swift）
	if _, err := s.saveWorkflowAgyAllowCommands([]string{"python3", "node"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.workflows.getOrStartSession(context.Background(), task, "pm", wfRolePM, "", workDir, "", ep); err != nil {
		t.Fatal(err)
	}
	if len(fac.calls) != 2 {
		t.Fatalf("期望启动 2 次，得到 %d", len(fac.calls))
	}
	if !slices.Equal(fac.calls[1].AgyExtraAllow, []string{"swift"}) {
		t.Fatalf("closeSession 后应使用最新权威白名单 [swift]，得到 %v", fac.calls[1].AgyExtraAllow)
	}
}
