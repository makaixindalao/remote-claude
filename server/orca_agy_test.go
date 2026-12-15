package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Orca 自己的 agy 对话（标签页 agent=antigravity，底下是 agy acp，没有终端）：会话 ID 是 Orca 报的 providerSession，
// 状态看 agy 的会话库，模型 / effort / 权限以 Orca 的为准；发消息、切换都走 Orca 的 agentSession 接口
func TestOrcaAgyChats(t *testing.T) {
	f := newFakeOrca(t)
	state := t.TempDir()
	t.Setenv("RCWEB_STATE_DIR", state)
	root, agyDir := t.TempDir(), t.TempDir()
	// 模型表用存下来的（刚问过的），别去跑真的 agy models
	must(t, os.WriteFile(filepath.Join(state, "agy-models.txt"), []byte(
		"gemini-4-neon-high\tGemini 4 Neon (High)\ngemini-4-neon-xhigh\tGemini 4 Neon (XHigh)\n"+
			"gemini-pro-orchestrator-neon\tOrchestrator (Neon)\n"), 0o600))

	const sidRun, sidIdle = "3fd295ab-ff44-4d07-b1ea-15e3544e11d5", "7009c739-7f5f-4372-91b1-c8a5b8e6ca68"
	conv := filepath.Join(agyDir, "conversations")
	must(t, os.MkdirAll(conv, 0o755))
	sum, err := sql.Open("sqlite", filepath.Join(agyDir, "conversation_summaries.db"))
	must(t, err)
	defer sum.Close()
	_, err = sum.Exec("CREATE TABLE `conversation_summaries` (`conversation_id` text,`title` text NOT NULL DEFAULT \"\",`preview` text NOT NULL DEFAULT \"\",`step_count` integer NOT NULL DEFAULT 0,`last_modified_time` datetime NOT NULL,`workspace_uris` text NOT NULL,`status` text NOT NULL DEFAULT \"\",`parent_conversation_id` text NOT NULL DEFAULT \"\",`nesting_depth` integer NOT NULL DEFAULT 0,PRIMARY KEY (`conversation_id`))")
	must(t, err)
	for _, r := range [][]any{
		{sidRun, "Codebase Readiness Review", 2, "CASCADE_RUN_STATUS_RUNNING"},
		{sidIdle, "Version Adaptation Status", 2, "CASCADE_RUN_STATUS_IDLE"},
	} {
		_, err := sum.Exec("INSERT INTO conversation_summaries (conversation_id, title, step_count, last_modified_time, workspace_uris, status) VALUES (?,?,?,?,?,?)",
			r[0], r[1], r[2], "2026-11-27 03:46:17.812132+00:00", `["file://`+root+`"]`, r[3])
		must(t, err)
	}
	run := agyTestDB(t, filepath.Join(conv, sidRun+".db"))
	putStep(t, run, 0, userStep("帮我看看现在的代码库，是否可以正式启用了？"))
	putStep(t, run, 1, toolStep(agyStRunning, "c1", "run_command", `{"CommandLine":"go test ./..."}`, ""))
	idle := agyTestDB(t, filepath.Join(conv, sidIdle+".db"))
	putStep(t, idle, 0, userStep("332 版本适配到哪了"))
	putStep(t, idle, 1, plannerStep(agyStDone, "", "适配完了，剩两个问题。"))

	f.worktrees = []map[string]any{{"id": "r::" + root, "path": root, "hostId": "local"}}
	f.chats = []*fakeOrcaChat{
		{id: "0ca5bc53-194a-4027-b7d4-96491e3d1526", worktree: "r::" + root, agent: "antigravity", title: "帮我看看现在的代码库，是否可以正式启用了？",
			provider: sidRun, model: "gemini-pro-orchestrator-neon", effort: "xhigh", permission: "full-access"},
		{id: "8151ac0e-8d19-4280-b6b1-611f7d9cb1dc", worktree: "r::" + root, agent: "antigravity", title: "332 版本适配",
			provider: sidIdle, model: "gemini-4-neon", effort: "high", permission: "accept-edits"},
	}

	s := newServer(&Config{Root: root, ClaudeDir: t.TempDir(), AgyDir: agyDir, AgyBin: "/nonexistent/agy", TmuxBin: noTmux(t), Password: "x"})
	a, b := orcaChatName(f.chats[0].id), orcaChatName(f.chats[1].id)
	got := map[string]TmuxSession{}
	for _, ts := range s.tmuxSessions() {
		got[ts.Name] = ts
	}
	if len(got) != 2 {
		t.Fatalf("两个 agy 对话都要列出来: %v", got)
	}
	if ts := got[a]; ts.Via != viaOrcaChat || ts.Agent != agentAgy || ts.SessionID != sidRun || ts.Status != "running" || !ts.Chat {
		t.Fatalf("在跑的: %+v", ts)
	}
	if ts := got[b]; ts.Via != viaOrcaChat || ts.Agent != agentAgy || ts.SessionID != sidIdle || ts.Status != "idle" || !ts.Chat {
		t.Fatalf("空闲的: %+v", ts)
	}
	st, _ := s.status.get(a)
	if st.Model != "gemini-pro-orchestrator-neon" || st.Effort != "xhigh" || st.Mode != "bypassPermissions" || st.Activity != "tool:Bash" {
		t.Fatalf("模型 / effort / 权限要以 Orca 的为准，在干什么看会话库: %+v", st)
	}
	if st.Transcript != filepath.Join(conv, sidRun+".db") {
		t.Fatalf("会话库: %q", st.Transcript)
	}
	if st, _ := s.status.get(b); st.Mode != "accept-edits" || st.Title != "332 版本适配" {
		t.Fatalf("Orca 的 accept-edits 就是 agy 的 accept-edits，标题用 Orca 标签页上的: %+v", st)
	}
	if info := s.chatInfoOf(a); info.Via != viaOrcaChat || info.Agent != agentAgy || info.Title != "帮我看看现在的代码库，是否可以正式启用了？" ||
		info.ResolvedModel != "gemini-pro-orchestrator-neon" {
		t.Fatalf("对话信息: %+v", info)
	}
	if _, err := s.capturePane(a); !errors.Is(err, errOrcaChat) {
		t.Fatalf("抓屏应当报没有终端: %v", err)
	}

	// 网页上的对话能跟着读会话库
	rm := s.chats.room(a)
	rm.mu.Lock()
	st, _ = s.status.get(a)
	added, _, _ := s.chats.syncRoomLocked(rm, st)
	rm.mu.Unlock()
	if len(added) == 0 || !strings.Contains(strings.Join(blocksOf(added), "\n"), "是否可以正式启用了") {
		t.Fatalf("记录: %v", blocksOf(added))
	}

	must(t, s.chats.send(b, "继续", nil, false))
	_, err = s.chats.interrupt(a)
	must(t, err)
	must(t, s.chats.setModel(b, "gemini-4-neon"))
	must(t, s.chats.setEffort(b, "xhigh"))
	must(t, s.chats.setMode(b, "default"))
	must(t, s.chats.setMode(b, "bypassPermissions"))
	if err := s.chats.setMode(b, "auto"); err == nil {
		t.Fatal("Orca 不给 agy auto 这一档，应当报错")
	}
	f.mu.Lock()
	muts := f.muts
	f.mu.Unlock()
	var lines []string
	for _, m := range muts {
		p := m["params"].(map[string]any)
		delete(p, "envelope")
		data, _ := json.Marshal(p)
		lines = append(lines, fmt.Sprint(m["method"], " ", string(data)))
	}
	want := []string{
		`agentSession.send {"body":{"blocks":[{"text":"继续","type":"text"}],"kind":"message","role":"user"},"delivery":"queue-if-active"}`,
		`agentSession.cancel {}`,
		`agentSession.setOption {"key":"model","value":"gemini-4-neon"}`,
		`agentSession.setOption {"key":"effort","value":"xhigh"}`,
		`agentSession.setOption {"key":"permissionMode","value":"ask"}`,
		`agentSession.setOption {"key":"permissionMode","value":"full-access"}`,
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("发给 Orca 的:\n%s\n要的:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if st, _ := s.status.get(b); st.Effort != "xhigh" || st.Mode != "bypassPermissions" {
		t.Fatalf("切完要马上记下: %+v", st)
	}

	// 这一轮做完了：rescan（对话页开着时）不认进程，照样跟上会话库
	_, err = sum.Exec("UPDATE conversation_summaries SET status = 'CASCADE_RUN_STATUS_IDLE' WHERE conversation_id = ?", sidRun)
	must(t, err)
	putStep(t, run, 1, toolStep(agyStDone, "c1", "run_command", `{"CommandLine":"go test ./..."}`, "ok"))
	putStep(t, run, 2, plannerStep(agyStDone, "", "可以启用。"))
	s.agy.mu.Lock()
	s.agy.at = time.Time{}
	s.agy.mu.Unlock()
	s.rescan(a)
	if st, _ := s.status.get(a); st.Status == "running" || st.Detail != "可以启用。" {
		t.Fatalf("做完了应当不再是 running: %+v", st)
	}

	// 后台命令跑完、agy 接着干活：会话库里还是 IDLE，Orca 说主代理 working —— 以 Orca 的为准
	setLead := func(lead string) {
		f.mu.Lock()
		f.chats[0].lead = lead
		f.mu.Unlock()
		s.orca.mu.Lock()
		s.orca.at = time.Time{}
		s.orca.mu.Unlock()
		s.tmuxSessions()
	}
	putStep(t, run, 3, toolStep(agyStRunning, "c2", "run_command", `{"CommandLine":"go vet ./..."}`, ""))
	setLead("working")
	if st, _ := s.status.get(a); st.Status != "running" || st.Activity != "tool:Bash" {
		t.Fatalf("Orca 说 working 就是在跑: %+v", st)
	}
	setLead("blocked")
	if st, _ := s.status.get(a); st.Status != "waiting" || st.Detail != "在 Orca 里等你批准" {
		t.Fatalf("Orca 说 blocked 是等你批准: %+v", st)
	}
	setLead("done")
	if st, _ := s.status.get(a); st.Status == "running" || st.Status == "waiting" || st.Status == "background" {
		t.Fatalf("Orca 说 done 就不在跑（会话库最后一步没完也不算）: %+v", st)
	}

	// Orca agy 遇到网络抖动报错停下：自动排上续接并通过 Orca agentSession.send 发出「继续」
	putStep(t, run, 4, errStep(time.Now().Unix(), "There was a network issue connecting to the server, please try again.", true))
	s.rescan(a)
	if info := s.chats.retryInfo(a); info == nil || info.Attempt != 1 || info.What != "连接断了" {
		t.Fatalf("Orca agy 网络报错应排上自动重试: %+v", info)
	}
	f.mu.Lock()
	beforeMuts := len(f.muts)
	f.mu.Unlock()
	s.chats.retryNow(a)
	f.mu.Lock()
	afterMuts := f.muts[beforeMuts:]
	f.mu.Unlock()
	if len(afterMuts) != 1 || afterMuts[0]["method"] != "agentSession.send" {
		t.Fatalf("Orca agy 自动重试应调 agentSession.send: %+v", afterMuts)
	}
}
