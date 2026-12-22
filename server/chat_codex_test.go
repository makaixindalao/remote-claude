package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// 下面几个窗格的样子是在 codex 0.162.1 上抓的

const codexIdlePane = `› 只回复两个字：收到
  第二行


• 收到

  Worked for 3s • 8:10 PM


› Ask Codex to do anything

  GPT-6-Astra xhigh · /tmp/proj/…
  ? for shortcuts                                              ⚠ 2 warnings · f2 to view
`

const codexApprovalPane = `› 运行命令 curl -sI https://example.com | head -1 然后把那一行告诉我


• 我会运行命令并返回输出的第一行。

• Ran curl -sI https://example.com | head -1
  └ (no output)

• Running curl -sI https://example.com | head -1



  Would you like to run the following command?

  Environment: local

  Reason: 命令在受限网络中未返回输出。是否允许在沙箱外运行同一命令以获取响应首行？

  $ curl -sI https://example.com | head -1


› 1. Yes, proceed (y)
  2. Yes, and don't ask again for commands that start with ` + "`curl -sI https://example.com`" + ` (p)
  3. No, and tell Codex what to do differently (esc)

  Press enter to confirm or esc to cancel
`

const codexModelPane = `■ Conversation interrupted - use /feedback if something went wrong


  Select Model and Effort


  1. GPT-6.1-Sol            Latest workhorse model for coding and everyday work.
› 2. GPT-6-Astra (current)  Frontier intelligence for the most demanding work.
  3. GPT-6-Sol              Previous generation workhorse model.
  4. GPT-6-Luna             Fast and affordable model for easier tasks.

  enter select · esc back
`

const codexPermissionsPane = `• HTTP/1.1 200 Connection established

  Worked for 34s • 8:13 PM


  Update Model Permissions

› 1. Ask for approval (current)  Read and edit workspace files and run commands, with approval required for internet
                                 access or edits outside the workspace
  2. Approve for me              Only ask for actions detected as potentially unsafe
  3. Full Access                 Use with caution: Codex can edit files outside this workspace and access the internet
                                 without approval
  4. Read Only                   Read workspace files, with approval required for edits or internet access

  enter select · esc back
`

const codexTrustPane = `  Folder access
  /tmp/proj/demo

  Trust this folder? Codex can read, edit, and run files here, subject to your permission settings. Folder settings
  can run code automatically, even without a model request. Continue only if you trust these files. Your trust
  decision will be saved.

› 1. Trust and continue
  2. Quit

  enter continue · esc quit
`

func TestCodexPaneParsing(t *testing.T) {
	for name, pane := range map[string]string{"审批": codexApprovalPane, "/model": codexModelPane, "/permissions": codexPermissionsPane, "信任": codexTrustPane} {
		if codexInputReady(pane) {
			t.Errorf("%s：弹着选择列表，输入框不在", name)
		}
	}
	if !codexInputReady(codexIdlePane) {
		t.Error("闲着：输入框在")
	}
	// 干活的时候输入框也在（能接着说）；输入框里打的字像选项也还是输入框
	working := "› 运行 sleep 25\n\n• Working (5s • esc to interrupt) · 1 background terminal running · /ps to view\n\n› Ask Codex to do anything\n\n  GPT-6-Astra xhigh · /tmp\n"
	typed := "• 好\n\n› 1. 先做这个\n  2. 再做那个\n\n  GPT-6-Astra xhigh · /tmp\n"
	if !codexInputReady(working) || !codexInputReady(typed) {
		t.Error("干活时、打了像选项的字时，输入框都在")
	}
	// 输入框不在的别的样子：只有对话内容
	if codexInputReady("› 你好\n\n• 你好！\n") {
		t.Error("最后是对话内容：输入框不在")
	}

	// 输入框里真打了的字：空着时那句淡色的提示不算
	empty := "\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n\n  \x1b[38;2;246;226;183mGPT-6-Astra xhigh\x1b[39m · /tmp\n"
	if got := codexPromptText(empty); got != "" {
		t.Errorf("空的输入框: %q", got)
	}
	filled := "\x1b[1m›\x1b[0m 只回复两个字：收到\n  第二行\n\n  \x1b[38;2;246;226;183mGPT-6-Astra xhigh\x1b[39m · /tmp\n"
	if got := codexPromptText(filled); got != "只回复两个字：收到" {
		t.Errorf("打了字的输入框: %q", got)
	}
	if !inputReadyFor(agentCodex, codexIdlePane) || inputReadyFor(agentClaude, codexIdlePane) {
		t.Error("各 CLI 的输入框各认各的")
	}
}

func TestParseCodexDialog(t *testing.T) {
	d, ok := parseCodexDialog(codexApprovalPane)
	if !ok || d.Question != "Would you like to run the following command?" || d.Title != "" || len(d.Options) != 3 || d.Cursor != 0 || d.Approve != 1 {
		t.Fatalf("审批: %+v %v", d, ok)
	}
	if !strings.HasPrefix(d.Body, "Environment: local") || !strings.HasSuffix(d.Body, "$ curl -sI https://example.com | head -1") || strings.Contains(d.Body, "Running") {
		t.Errorf("正文只要这个框里的: %q", d.Body)
	}
	if d.Options[0].Label != "Yes, proceed (y)" || d.Options[2].N != 3 || d.Hint != "Press enter to confirm or esc to cancel" {
		t.Errorf("%+v", d)
	}

	m, ok := parseCodexDialog(codexModelPane)
	if !ok || m.Title != "Select Model and Effort" || m.Question != "" || len(m.Options) != 4 || m.Cursor != 1 || m.Approve != 0 {
		t.Fatalf("/model: %+v %v", m, ok)
	}
	if o := m.Options[1]; o.Label != "GPT-6-Astra (current)" || codexLabel(o.Label) != "GPT-6-Astra" || o.Desc != "Frontier intelligence for the most demanding work." {
		t.Errorf("名字和说明分两栏: %+v", o)
	}
	if m.ID == d.ID || m.Hint != "enter select · esc back" {
		t.Errorf("%+v", m)
	}

	// 说明折到下一行的接回去
	p, ok := parseCodexDialog(codexPermissionsPane)
	if !ok || p.Title != "Update Model Permissions" || len(p.Options) != 4 || p.Cursor != 0 {
		t.Fatalf("/permissions: %+v %v", p, ok)
	}
	if o := p.Options[0]; codexLabel(o.Label) != "Ask for approval" || !strings.HasSuffix(o.Desc, "access or edits outside the workspace") {
		t.Errorf("%+v", o)
	}
	if o := p.Options[2]; o.Label != "Full Access" || !strings.HasSuffix(o.Desc, "without approval") {
		t.Errorf("%+v", o)
	}

	// 信任目录：是问句，但不是「要不要跑这条命令」，不会超时自动同意
	tr, ok := parseCodexDialog(codexTrustPane)
	if !ok || len(tr.Options) != 2 || tr.Approve != 0 || tr.Options[0].Label != "Trust and continue" || !codexTrustRe.MatchString(codexTrustPane) {
		t.Fatalf("信任: %+v %v", tr, ok)
	}
	if _, ok := parseCodexDialog(codexIdlePane); ok {
		t.Error("没弹着列表")
	}
	// 光标挪了，还是同一个框
	moved := strings.Replace(strings.Replace(codexApprovalPane, "› 1. Yes", "  1. Yes", 1), "  3. No", "› 3. No", 1)
	if d2, ok := parseCodexDialog(moved); !ok || d2.ID != d.ID || d2.Cursor != 2 {
		t.Errorf("挪了光标: %+v", d2)
	}
}

// 切 Full Access 前的确认框是浮在对话内容上面的：输入框还画着，但这时候不能往里打字
const codexOverlayPane = `• 我来运行命令并查看第一  Enable full access?
                          When Codex runs with full access, it can edit any file on your
• Ran curl -sI https://e  computer and run commands with network, without your approval.
  └ (no output)           Exercise caution when enabling full access. This significantly
                          increases the risk of data loss, leaks, or unexpected behavior.
✔ You approved codex to

• Ran curl -sI https://e› 1. Yes, continue anyway  Apply full access for this session
  └ HTTP/2 200            2. Cancel                Go back without enabling full access

• HTTP/2 200              enter select · esc back

  Worked for 36s • 8:34 PM

• Permission selection requested: Read Only


› Ask Codex to do anything

  GPT-6-Luna max · /tmp/proj/dem…
  ← for agents · ? for shortcuts                                    ⚠ 1 warning · f2 to view
`

func TestCodexOverlay(t *testing.T) {
	ready, d := codexScreen(codexOverlayPane)
	if ready || d == nil {
		t.Fatalf("浮着确认框：输入框不能用 %v %+v", ready, d)
	}
	if d.Question != "Enable full access?" || len(d.Options) != 2 || d.Cursor != 0 || d.Options[0].Label != "Yes, continue anyway" || d.Options[1].Label != "Cancel" || d.Approve != 0 {
		t.Fatalf("%+v", d)
	}
	if !strings.HasPrefix(d.Body, "When Codex runs with full access") || strings.Contains(d.Body, "Ran curl") || d.Hint != "enter select · esc back" {
		t.Errorf("只要那一块里的字: %q %q", d.Body, d.Hint)
	}
	// 左边垫着的是空的、是中文（一个字两格）也一样抠得出来
	blank := strings.Replace(codexOverlayPane, "• Ran curl -sI https://e› 1.", "                        › 1.", 1)
	if ready, d := codexScreen(blank); ready || d == nil || len(d.Options) != 2 {
		t.Errorf("左边是空的: %v %+v", ready, d)
	}
	wide := strings.Replace(codexOverlayPane, "• Ran curl -sI https://e› 1.", "• 运行了一条很长的命令行› 1.", 1)
	if ready, d := codexScreen(wide); ready || d == nil || d.Options[0].Label != "Yes, continue anyway" {
		t.Errorf("左边是中文: %v %+v", ready, d)
	}
	// 对话内容里碰巧有「› 1.」这样的字，没有那行按键提示：不是确认框
	quoted := "• 界面上会显示 › 1. Yes 这样的选项\n\n› Ask Codex to do anything\n\n  GPT-6-Luna max · /tmp\n"
	if ready, d := codexScreen(quoted); !ready || d != nil {
		t.Errorf("不是确认框: %v %+v", ready, d)
	}
	if got := cropCells("• 我来x  Enable", 9); got != "Enable" {
		t.Errorf("%q", got)
	}
}

func TestCodexPermissionsMode(t *testing.T) {
	prof := func(id string) *struct {
		ID string `json:"id"`
	} {
		return &struct {
			ID string `json:"id"`
		}{id}
	}
	for _, c := range []struct {
		p       codexPermissions
		sandbox string
		want    string
	}{
		{codexPermissions{Approval: "on-request", Reviewer: "user", Profile: prof(":workspace")}, "", "ask-for-approval"},
		{codexPermissions{Approval: "on-request", Reviewer: "auto_review", Profile: prof(":workspace")}, "", "approve-for-me"},
		{codexPermissions{Approval: "never", Reviewer: "user", Profile: prof(":danger-full-access")}, "", "full-access"},
		{codexPermissions{Approval: "on-request", Reviewer: "user", Profile: prof(":read-only")}, "", "read-only"},
		{codexPermissions{Approval: "on-request"}, "workspace-write", "ask-for-approval"}, // 老写法：只有 sandbox_policy
		{codexPermissions{Approval: "never"}, "workspace-write", "workspace-write/never"}, // 四档以外的组合
		{codexPermissions{}, "", ""},
	} {
		if got := c.p.mode(c.sandbox); got != c.want {
			t.Errorf("%+v %q: got %q, want %q", c.p, c.sandbox, got, c.want)
		}
	}
	// 会话文件里最新的那条说了算：起的时候一档，后来在 TUI 里切了
	l := parseCodexLive(jsonLines(`{"timestamp":"2026-10-11T03:10:14.000Z","type":"turn_context","payload":{"model":"gpt-6-astra","effort":"xhigh","approval_policy":"on-request","approvals_reviewer":"user","sandbox_policy":{"type":"workspace-write"},"active_permission_profile":{"id":":workspace"}}}
{"timestamp":"2026-10-11T03:23:42.631Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-6-luna","reasoning_effort":"medium","approval_policy":"never","approvals_reviewer":"user","active_permission_profile":{"id":":danger-full-access"}}}}`), false)
	if l.model != "gpt-6-luna" || l.effort != "medium" || l.mode != "full-access" || time.UnixMilli(l.settingsAt).UTC().Format("15:04:05") != "03:23:42" {
		t.Fatalf("%+v", l)
	}
	for _, m := range codexModes {
		if !validMode(agentCodex, m.mode) || validMode(agentClaude, m.mode) {
			t.Errorf("%s 是 codex 的权限预设", m.mode)
		}
	}
	if validMode(agentCodex, "bypassPermissions") || !validEffort(agentCodex, "xhigh") || validEffort(agentGrok, "high") {
		t.Error("权限 / effort 按 CLI 各认各的")
	}
}

// 跟着读 rollout：新条目一条条出来，一轮的头尾、上下文用量、这一轮里中途插的话都认得出
func TestCodexRoomSync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	add := func(lines ...string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		must(t, err)
		defer f.Close()
		_, err = f.WriteString(strings.Join(lines, "\n") + "\n")
		must(t, err)
	}
	user := func(text string) string {
		return `{"timestamp":"2026-10-11T03:10:14Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u","content":[{"type":"text","text":` + string(mustJSON(text)) + `}]}}}`
	}
	rm := &room{name: "cx-x", shells: -1}
	if added, reset, _ := rm.syncCodexLocked(""); len(added) != 0 || reset {
		t.Fatalf("还没有会话文件: %v %v", added, reset)
	}
	rm.outbox = []outMsg{{QueuedMsg: QueuedMsg{ID: "o1", Text: "跑一下测试"}, sent: 1}, {QueuedMsg: QueuedMsg{ID: "o2", Text: "顺便看下 lint"}, sent: 1}}
	add(
		`{"type":"session_meta","payload":{"id":"s1","cwd":"/w/app","originator":"codex-tui"}}`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>…</environment_context>"}]}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"跑一下测试"}]}}`,
		user("跑一下测试"),
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"m1","content":[{"type":"Text","text":"我来跑。"}],"phase":"commentary"}}}`,
	)
	added, reset, turns := rm.syncCodexLocked(path)
	if !reset || len(added) != 2 || added[0].Role != "user" || added[0].Mid || added[1].Blocks[0].Text != "我来跑。" || len(turns) != 0 || !rm.turnOpen {
		t.Fatalf("第一次读: %+v reset=%v turns=%v open=%v", added, reset, turns, rm.turnOpen)
	}
	if len(rm.outbox) != 1 || rm.outbox[0].ID != "o2" {
		t.Fatalf("发的那条进了记录就不再算发送中: %+v", rm.outbox)
	}
	// 没写完的一行先不读
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"type":"event_msg","payload":{"type":"item_comp`)
	f.Close()
	if added, _, _ := rm.syncCodexLocked(path); len(added) != 0 {
		t.Fatalf("半行: %+v", added)
	}
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`leted","item":{"type":"CommandExecution","id":"c1","command":["/bin/bash","-lc","go test ./..."],"aggregated_output":"ok\n","exit_code":0}}}` + "\n")
	f.Close()
	add(
		user("顺便看下 lint"), // 这一轮还开着：中途插进去的
		`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":17100},"model_context_window":258400}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"m2","content":[{"type":"Text","text":"都过了。"}],"phase":"final_answer"}}}`,
		`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t1","last_agent_message":"都过了。","duration_ms":2541}}`,
	)
	added, reset, turns = rm.syncCodexLocked(path)
	if reset || len(added) != 4 || added[0].Blocks[0].Name != "Bash" || added[1].Blocks[0].T != "tool_result" || !added[2].Mid || added[3].Blocks[0].Text != "都过了。" {
		t.Fatalf("接着读: %+v reset=%v", added, reset)
	}
	if len(turns) != 1 || turns[0] != 2541 || rm.turnOpen || len(rm.outbox) != 0 {
		t.Fatalf("一轮收尾: turns=%v open=%v outbox=%v", turns, rm.turnOpen, rm.outbox)
	}
	h := &chatHub{s: &Server{}}
	if u := h.contextLocked(rm, agentState{Agent: agentCodex}, ChatInfo{}); u == nil || u.TotalTokens != 17100 || u.MaxTokens != 258400 || int(u.Percentage) != 6 {
		t.Fatalf("上下文: %+v", u)
	}
	// 打断：一行提示，这一轮收了
	add(`{"type":"event_msg","payload":{"type":"task_started","turn_id":"t2"}}`, user("再跑一次"), `{"type":"event_msg","payload":{"type":"turn_aborted","reason":"interrupted"}}`)
	added, _, turns = rm.syncCodexLocked(path)
	if len(added) != 2 || added[0].Mid || added[1].Role != "note" || added[1].Blocks[0].Text != "已中断" || len(turns) != 0 || rm.turnOpen {
		t.Fatalf("打断: %+v", added)
	}
	if len(rm.entries) != 8 {
		t.Fatalf("一共 %d 条", len(rm.entries))
	}
	// 换了会话文件（/new、续了别的）：从头来
	other := filepath.Join(t.TempDir(), "rollout2.jsonl")
	must(t, os.WriteFile(other, []byte(user("新的")+"\n"), 0o600))
	if added, reset, _ := rm.syncCodexLocked(other); !reset || len(added) != 1 || len(rm.entries) != 1 || rm.usage != nil {
		t.Fatalf("换文件: %+v %v", added, reset)
	}
}

func TestCodexCatalog(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "models_cache.json"), []byte(`{"models":[
		{"slug":"gpt-6-astra","display_name":"GPT-6-Astra","description":"Frontier.","default_reasoning_level":"medium","supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"},{"effort":"xhigh"},{"effort":"ultra"}],"visibility":"list","priority":2},
		{"slug":"gpt-6.1-sol","display_name":"GPT-6.1-Sol","description":"Workhorse.","default_reasoning_level":"low","supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"}],"visibility":"list","priority":1},
		{"slug":"gpt-reserve","display_name":"GPT-Reserve","default_reasoning_level":"medium","visibility":"hide","priority":4}]}`), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("model = \"gpt-6-astra\"\nmodel_reasoning_effort = \"xhigh\"\n[projects.\"/w\"]\nmodel = \"not-this\"\n"), 0o600))
	s := &Server{cfg: &Config{CodexDir: dir}}
	var cat struct {
		Models []struct {
			Value, DisplayName, ResolvedModel, DefaultEffort string
			SupportedEffortLevels                            []string
		}
		Commands []struct{ Name string }
	}
	must(t, json.Unmarshal(s.codexCatalog(), &cat))
	// default 排最前，显示成 config.toml 里那个具体的模型；隐藏的不列；其余按 codex 自己的顺序
	if len(cat.Models) != 3 || cat.Models[0].Value != "default" || cat.Models[0].DisplayName != "GPT-6-Astra" || cat.Models[0].ResolvedModel != "gpt-6-astra" ||
		cat.Models[1].Value != "gpt-6.1-sol" || cat.Models[2].Value != "gpt-6-astra" {
		t.Fatalf("%+v", cat.Models)
	}
	// 不指定 effort 时用哪档：config.toml 里的，模型不支持就是它自己的
	if cat.Models[0].DefaultEffort != "xhigh" || cat.Models[1].DefaultEffort != "low" || len(cat.Models[2].SupportedEffortLevels) != 4 || len(cat.Commands) == 0 {
		t.Fatalf("%+v", cat)
	}
	if slug, eff, m, ok := s.codexResolve(""); !ok || slug != "gpt-6-astra" || eff != "xhigh" || !m.supports("ultra") || m.supports("max") {
		t.Fatalf("%q %q %+v", slug, eff, m)
	}
	if _, _, _, ok := s.codexResolve("gpt-reserve"); ok {
		t.Error("隐藏的模型不在表里")
	}
	// 对话信息：没选模型 / effort 的写出具体是哪个
	c, _ := s.chatInfo("cx-app-1", agentState{Agent: agentCodex, Status: "running", Activity: "tool:go test"}, 0, stamped{}, stamped{})
	if c.Agent != agentCodex || c.Model != "default" || c.ResolvedModel != "gpt-6-astra" || c.Effort != "xhigh" || c.PermissionMode != "ask-for-approval" || c.State != "running" {
		t.Fatalf("%+v", c)
	}
	// config.toml 改了就重读
	time.Sleep(10 * time.Millisecond)
	must(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("model = \"gpt-6.1-sol\"\n"), 0o600))
	if slug, eff, _, _ := s.codexResolve("default"); slug != "gpt-6.1-sol" || eff != "low" {
		t.Fatalf("%q %q", slug, eff)
	}
}

func TestWithCodexDefaults(t *testing.T) {
	const conf = "model = \"gpt-6-luna\"\nmodel_reasoning_effort = \"medium\"\n[projects.\"/w\"]\ntrust_level = \"trusted\"\n"
	if got := string(withCodexDefaults([]byte(conf), "gpt-6-astra", "xhigh")); got != "model = \"gpt-6-astra\"\nmodel_reasoning_effort = \"xhigh\"\n[projects.\"/w\"]\ntrust_level = \"trusted\"\n" {
		t.Errorf("改回去: %q", got)
	}
	// 原来没写 effort：那一行去掉；原来有、现在没了：补在第一个表前面
	if got := string(withCodexDefaults([]byte(conf), "gpt-6-astra", "")); got != "model = \"gpt-6-astra\"\n[projects.\"/w\"]\ntrust_level = \"trusted\"\n" {
		t.Errorf("去掉 effort: %q", got)
	}
	if got := string(withCodexDefaults([]byte("[tui]\nx = 1\n"), "gpt-6-astra", "xhigh")); got != "model = \"gpt-6-astra\"\nmodel_reasoning_effort = \"xhigh\"\n[tui]\nx = 1\n" {
		t.Errorf("补回来: %q", got)
	}
	if m, e := codexDefaults([]byte(conf)); m != "gpt-6-luna" || e != "medium" {
		t.Errorf("%q %q", m, e)
	}
}

// Codex 子代理（source.subagent.thread_spawn + collabAgentToolCall）：主列表不单列、AgentsPanel 列出正在跑的、writeAgent 返回子代理记录
func TestCodexSubagents(t *testing.T) {
	codexDir := t.TempDir()
	day := filepath.Join(codexDir, "sessions", "2026", "12", "15")
	must(t, os.MkdirAll(day, 0o755))
	const parentID = "11111111-2222-3333-4444-555555555555"
	const childID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	parentPath := filepath.Join(day, "rollout-2026-12-15T10-00-00-"+parentID+".jsonl")
	childPath := filepath.Join(day, "rollout-2026-12-15T10-00-01-"+childID+".jsonl")

	parentDoc := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"` + parentID + `","cwd":"/w/proj","originator":"codex-tui","timestamp":"2026-12-15T02:00:00Z","source":"cli"}}`,
		`{"timestamp":"2026-12-15T02:00:01Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"collabAgentToolCall","id":"call_sub1","tool":"spawnAgent","prompt":"审查 auth.go","receiver_thread_ids":["` + childID + `"],"agents_states":{"` + childID + `":{"status":"running"}}}}}`,
	}, "\n") + "\n"
	childDoc := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"` + childID + `","cwd":"/w/proj","originator":"codex-tui","timestamp":"2026-12-15T02:00:01Z","source":{"subagent":{"thread_spawn":{"parent_thread_id":"` + parentID + `","agent_nickname":"Reviewer","agent_role":"explorer"}}}}}`,
		`{"timestamp":"2026-12-15T02:00:02Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"timestamp":"2026-12-15T02:00:03Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","text":"审查 auth.go"}}}`,
		`{"timestamp":"2026-12-15T02:00:04Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a1","text":"正在检查 token 校验"}}}`,
	}, "\n") + "\n"
	must(t, os.WriteFile(parentPath, []byte(parentDoc), 0o600))
	must(t, os.WriteFile(childPath, []byte(childDoc), 0o600))

	s := &Server{cfg: &Config{CodexDir: codexDir}}
	if all := s.codexAll(); len(all) != 1 || all[0].id != parentID {
		t.Fatalf("子代理不该列进主会话列表: %+v", all)
	}
	rm := &room{shells: -1, monitors: -1}
	rm.syncCodexLocked(parentPath)
	tasks := s.codexTasks(&rm.codex, parentID)
	if len(tasks) != 1 || tasks[0].ToolUseID != "call_sub1" || tasks[0].AgentID != childID || tasks[0].Description != "Reviewer" || tasks[0].Type != "explorer" {
		t.Fatalf("运行中的 Codex 子代理: %+v", tasks)
	}
	// 通过 writeAgent 按 toolUseId 拉取子代理过程
	rec := httptest.NewRecorder()
	s.writeAgent(rec, httptest.NewRequest("GET", "/api/chats/cx-p/agent?tool=call_sub1", nil), agentCodex, "", parentPath, "/w/proj")
	if rec.Code != http.StatusOK {
		t.Fatalf("writeAgent: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		AgentID string `json:"agentId"`
		Page    struct {
			Entries []Entry `json:"entries"`
		} `json:"page"`
	}
	must(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	if resp.AgentID != childID || len(resp.Page.Entries) != 2 || resp.Page.Entries[1].Blocks[0].Text != "正在检查 token 校验" {
		t.Fatalf("子代理记录: %+v", resp)
	}
	// 收到 completed 状态后不再显示在运行列表里
	f, err := os.OpenFile(parentPath, os.O_APPEND|os.O_WRONLY, 0)
	must(t, err)
	_, _ = f.WriteString(`{"timestamp":"2026-12-15T02:00:10Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"collabAgentToolCall","id":"call_w1","tool":"wait","receiver_thread_ids":["` + childID + `"],"agents_states":{"` + childID + `":{"status":"completed","message":"没有问题"}}}}}` + "\n")
	_ = f.Close()
	rm.syncCodexLocked(parentPath)
	if tasks := s.codexTasks(&rm.codex, parentID); len(tasks) != 0 {
		t.Fatalf("完成后不应再列为运行中: %+v", tasks)
	}
}

func TestCodexChatCommand(t *testing.T) {
	s := &Server{cfg: &Config{CodexBin: "/usr/local/bin/codex"}}
	// effort 不上命令行（带 -c 的 TUI 不走常驻服务，续会话会撞锁）：起来以后在 TUI 里切
	got := s.codexChatCommand("", ChatStart{Model: "gpt-6.1-sol", Effort: "high", PermissionMode: "ask-for-approval"})
	if want := `env -u TMUX -u TMUX_PANE '/usr/local/bin/codex' -m 'gpt-6.1-sol' -s workspace-write -a on-request`; got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
	if e := codexFooterEffort(codexIdlePane); e != "xhigh" {
		t.Errorf("状态栏上的 effort: %q", e)
	}
	if e := codexFooterEffort("› hi\n\n  my custom status line · x\n"); e != "" {
		t.Errorf("状态栏改过样子的认不出来: %q", e)
	}
	// default 模型、不指定 effort：都不带，用 codex 自己的；续会话的 ID 放最后
	got = s.codexChatCommand("01a128f0-3e12-7e91-a4e9-80190ed9c1e5", ChatStart{Model: "default", PermissionMode: "full-access"})
	if want := `env -u TMUX -u TMUX_PANE '/usr/local/bin/codex' --dangerously-bypass-approvals-and-sandbox resume 01a128f0-3e12-7e91-a4e9-80190ed9c1e5`; got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
	if n := chatNameFor(agentCodex, "/w/my.app", "01a128f0-3e12"); n != "cx-my-app-01a128f0" {
		t.Errorf("%q", n)
	}
	o := ChatStart{Agent: agentCodex}
	if err := o.validate(); err != nil || o.PermissionMode != "ask-for-approval" {
		t.Errorf("%+v %v", o, err)
	}
	if err := (&ChatStart{Agent: agentCodex, PermissionMode: "plan"}).validate(); err == nil {
		t.Error("claude 的权限模式 codex 不认")
	}
	if err := (&ChatStart{Agent: agentGrok}).validate(); err == nil {
		t.Error("grok 没有网页对话")
	}
}

func TestCodexPaneName(t *testing.T) {
	for _, c := range []struct {
		title, name string
		unnamed     bool
	}{
		{"回复收到 | demo", "回复收到", false},
		{"⠙ 回复收到 | demo", "回复收到", false},
		{"[ ! ] Action Required | 回复收到 | demo", "回复收到", false},
		{"demo", "", true},
		{"⠧ demo", "", true},
		{"dev", "", false}, // tmux 默认的标题（主机名）、/title 改过的：什么都认不出来
		{"", "", false},
	} {
		if name, unnamed := codexPaneName(c.title, "/w/demo"); name != c.name || unnamed != c.unnamed {
			t.Errorf("%q: got %q %v", c.title, name, unnamed)
		}
	}
}

// 真的 tmux：codex 的输入框长得不一样（› 开头，没有上下两道横线），照样认得出来，字打得进去、回车也到了
func TestCodexSubmitRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("没有 tmux")
	}
	tmuxTmp(t)
	s := &Server{cfg: &Config{TmuxBin: "tmux"}, status: newStatusStore(t.TempDir())}
	s.chats = newChatHub(s)
	out := filepath.Join(t.TempDir(), "got")
	script := `printf '› \n\n  GPT-6-Astra xhigh · /tmp\n'; stty -echo; cat > ` + shq(out)
	if b, err := s.tmux("new-session", "-d", "-s", "cx-chat", "-x", "80", "-y", "20", "sh -c "+shq(script)).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	defer s.tmux("kill-server").Run()
	s.status.update("cx-chat", true, func(a *agentState) { a.Agent, a.Scanned = agentCodex, true })
	must(t, s.waitCodexReady("cx-chat", 5*time.Second))
	if err := s.waitReady("cx-chat", 600*time.Millisecond); err == nil {
		t.Fatal("照 claude 的样子认，这个输入框不该认得出来")
	}
	must(t, s.chats.submit("cx-chat", "第一行\n第二行 'quote' $HOME"))
	deadline := time.Now().Add(3 * time.Second)
	for {
		b, _ := os.ReadFile(out)
		if regexp.MustCompile(`第一行\s+第二行 'quote' \$HOME\s*\n$`).Match(b) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("窗格里收到的: %q", b)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// 闲着的时候点中断：不按 Esc（codex 那边是「再按一下改上一条消息」）。假 TUI 是按行收字的，补个回车才看得到按没按
	sawEsc := func() bool {
		must(t, s.keys("cx-chat", "Enter"))
		for i := 0; i < 20; i++ {
			if b, _ := os.ReadFile(out); strings.Contains(string(b), "\x1b") {
				return true
			}
			time.Sleep(50 * time.Millisecond)
		}
		return false
	}
	interruptT(t, s, "cx-chat")
	if sawEsc() {
		t.Fatal("闲着不该按 Esc")
	}
	s.status.update("cx-chat", false, func(a *agentState) { a.Status = "running" })
	interruptT(t, s, "cx-chat")
	if !sawEsc() {
		t.Fatal("在跑的时候中断要按 Esc")
	}
	if a, _ := s.status.get("cx-chat"); a.Status != "idle" {
		t.Fatalf("%+v", a)
	}
}
