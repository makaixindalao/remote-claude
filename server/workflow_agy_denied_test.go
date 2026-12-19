package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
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
		"basename", "dirname", "realpath", "sort", "uniq", "cut", "diff", "cmp", "jq", "nl", "column",
		"grep", "egrep", "fgrep", "rg", "find", "fd",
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
