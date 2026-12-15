package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 子代理起的后台命令写在子代理自己的文件里，主会话文件里一个字都没有。子代理交完活结束以后那条命令还在转，
// TUI 状态栏照样算在「N shells」里 —— 页面上得列得出来，不能只标一个「后台运行中」
func TestSubagentShells(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	write := func(p, s string) {
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(s)
		f.Close()
	}
	// 主会话：派了个子代理出去，它回来了（同步的，tool_result 就算完）
	write(path, `{"type":"assistant","timestamp":"2026-10-16T01:00:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_agent","name":"Agent","input":{"description":"验证","subagent_type":"general-purpose"}}]}}`+"\n"+
		`{"type":"user","timestamp":"2026-10-16T01:30:00Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_agent"}]},"toolUseResult":{"agentId":"a1"}}`+"\n")
	// 子代理自己的文件：它在里头起了一条后台命令，起完就交活了
	side := filepath.Join(dir, "s", "subagents")
	if err := os.MkdirAll(side, 0o700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(side, "agent-a1.jsonl"),
		`{"type":"assistant","isSidechain":true,"timestamp":"2026-10-16T01:10:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_bash","name":"Bash","input":{"command":"until ! pgrep -f fuzz; do sleep 5; done","description":"等 fuzz 跑完","run_in_background":true}}]}}`+"\n"+
			`{"type":"user","isSidechain":true,"timestamp":"2026-10-16T01:10:01Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_bash"}]},"toolUseResult":{"backgroundTaskId":"bash_1"}}`+"\n")

	rm := &room{shells: -1}
	rm.syncLocked(path)
	if got := rm.runningTasksLocked(); len(got) != 0 {
		t.Fatalf("还没看过状态栏（shells = -1），不去翻子代理的文件: %+v", got)
	}
	// 状态栏说还有 1 条在跑，主会话文件里一条也认不出来 —— 去子代理的文件里认
	rm.shells = 1
	got := rm.runningTasksLocked()
	if len(got) != 1 || got[0].Kind != "shell" || got[0].Description != "等 fuzz 跑完" || !strings.Contains(got[0].Step, "pgrep") {
		t.Fatalf("该认出子代理起的那条后台命令: %+v", got)
	}
	if got[0].StartedAt == 0 {
		t.Error("要有起始时间，页面上显示跑了多久")
	}
	// 子代理里再派的子代理不收：它跟着子代理一起结束，状态栏的 N shells 也不算它
	for _, a := range got {
		if a.Kind != "shell" {
			t.Errorf("只收后台命令: %+v", a)
		}
	}

	// 第二次：文件没变，不该重复读，结果一样
	if again := rm.runningTasksLocked(); len(again) != 1 {
		t.Fatalf("再问一次还是这条: %+v", again)
	}

	// 状态栏说有 2 条，认出来的只有 1 条（另一条是 rcweb 起来之前开的）：补个占位，别让页面空着
	rm.shells = 2
	got = rm.runningTasksLocked()
	if len(got) != 2 {
		t.Fatalf("认不出的那条要补上: %+v", got)
	}
	if got[1].StartedAt != 0 || got[1].Step != "" || !got[1].Background {
		t.Errorf("占位只说明「有一条」: %+v", got[1])
	}

	// 后台命令跑完了：通知写在主会话文件里（子代理早结束了），按 task id 认出来
	rm.shells = 0
	write(path, `{"type":"user","timestamp":"2026-10-16T02:00:00Z","message":{"role":"user","content":[{"type":"text","text":"<task-notification><task-id>bash_1</task-id><status>completed</status></task-notification>"}]}}`+"\n")
	rm.syncLocked(path)
	if got := rm.runningTasksLocked(); len(got) != 0 {
		t.Fatalf("报完了就不算在跑: %+v", got)
	}
}

// 前台的 Bash 等太久，claude 会把它挪到后台接着跑（结果里才有 backgroundTaskId）。
// 派它的时候没说 run_in_background，所以要是只认派出去时的参数，页面上就只能说「认不出是哪条」——
// 真实案例：一条命令最后一步 `sed -n '3,6p' $NB`（$NB 没赋值）去读 stdin，卡了 16 小时，页面上一直挂着一条认不出的后台命令
func TestForegroundBashMovedToBackground(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	write := func(s string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(s)
		f.Close()
	}
	write(`{"type":"assistant","timestamp":"2026-10-20T10:46:30Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_nb","name":"Bash","input":{"command":"python3 - <<'PY'\nprint(1)\nPY\nsed -n '3,6p' $NB","description":"写回笔记"}}]}}` + "\n")

	rm := &room{shells: 1}
	rm.syncLocked(path)
	if got := rm.runningTasksLocked(); len(got) != 1 || got[0].Step != "" {
		t.Fatalf("结果还没回来，前台命令不算在跑（状态栏说有一条，那是别处的，只能补占位）: %+v", got)
	}
	// 两分钟后超时，claude 把它挪到后台
	write(`{"type":"user","timestamp":"2026-10-20T10:48:30Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_nb"}]},"toolUseResult":{"backgroundTaskId":"b0owomra2","timedOutAfterMs":120000}}` + "\n")
	rm.syncLocked(path)
	got := rm.runningTasksLocked()
	if len(got) != 1 || got[0].Kind != "shell" || got[0].Description != "写回笔记" {
		t.Fatalf("挪到后台的那条要认出来，别再补占位: %+v", got)
	}
	if !strings.Contains(got[0].Step, "sed -n") || !got[0].Background {
		t.Errorf("卡在哪条命令上要看得见，而且跑完 claude 会接着处理: %+v", got[0])
	}
	if got[0].StartedAt != stampedAt("", "2026-10-20T10:46:30Z").t {
		t.Errorf("从发出那一刻就在跑，页面上显示的是这个时长: %+v", got[0])
	}
	// 杀掉以后 claude 收到通知：不算在跑了
	rm.shells = 0
	write(`{"type":"user","timestamp":"2026-10-21T02:50:30Z","message":{"role":"user","content":[{"type":"text","text":"<task-notification><task-id>b0owomra2</task-id><status>killed</status></task-notification>"}]}}` + "\n")
	rm.syncLocked(path)
	if got := rm.runningTasksLocked(); len(got) != 0 {
		t.Fatalf("报结束了就不算在跑: %+v", got)
	}
}

// 同一条消息里拼着多段 <task-notification>（一段 completed、一段 monitor 事件或 running）：逐段各自判断，不能误杀还在跑的任务；
// TaskStop 如果返回 is_error=true（例如用户拒绝），要恢复为还在跑
func TestMultiNotificationAndFailedTaskStop(t *testing.T) {
	agents := map[string]*Subagent{}
	feed := func(lines ...string) {
		for _, l := range lines {
			noteAgents(agents, []byte(l))
		}
	}
	feed(
		`{"type":"assistant","timestamp":"2026-10-21T01:00:00Z","message":{"content":[{"type":"tool_use","id":"tu1","name":"Agent","input":{"description":"任务一","run_in_background":true}}]}}`,
		`{"type":"user","timestamp":"2026-10-21T01:00:01Z","toolUseResult":{"isAsync":true,"agentId":"a1"},"message":{"content":[{"type":"tool_result","tool_use_id":"tu1","content":"launched"}]}}`,
		`{"type":"assistant","timestamp":"2026-10-21T01:00:02Z","message":{"content":[{"type":"tool_use","id":"tu2","name":"Monitor","input":{"description":"监视一","command":"watch"}}]}}`,
		`{"type":"user","timestamp":"2026-10-21T01:00:03Z","toolUseResult":{"taskId":"m2"},"message":{"content":[{"type":"tool_result","tool_use_id":"tu2","content":"Monitor started"}]}}`,
	)
	// 第一段报 a1 completed，第二段是 m2 的中间事件（没完）
	feed(`{"type":"user","message":{"content":"<task-notification>\n<task-id>a1</task-id>\n<status>completed</status>\n</task-notification>\n<task-notification>\n<task-id>m2</task-id>\n<event>tick</event>\n</task-notification>"}}`)
	if !agents["tu1"].done || agents["tu2"].done {
		t.Fatalf("混合通知不应误杀还在跑的监视: a1.done=%v m2.done=%v", agents["tu1"].done, agents["tu2"].done)
	}
	// TaskStop 被拒绝（is_error: true）→ m2 应恢复为还在跑
	feed(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu_stop","name":"TaskStop","input":{"task_id":"m2"}}]}}`)
	if !agents["tu2"].done {
		t.Fatal("TaskStop 发出时先标为结束")
	}
	feed(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu_stop","is_error":true,"content":"User declined"}]}}`)
	if agents["tu2"].done {
		t.Fatal("TaskStop 出错/被拒绝后应恢复为还在跑")
	}
}
