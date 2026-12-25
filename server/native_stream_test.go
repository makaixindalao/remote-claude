package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeFakeClaudeStreamBin 构造贴合真实 Claude 2.1.358 双向 stream-json 线格式的伪 CLI 脚本（Python3）。
func writeFakeClaudeStreamBin(t *testing.T, dir, claudeDir, projDir string) (binPath, logPath string) {
	t.Helper()
	logPath = filepath.Join(dir, "claude-args.jsonl")
	sessDir := filepath.Join(claudeDir, "projects", mangle(projDir))
	script := `#!/usr/bin/env python3
import json, os, sys, time

log_path = ` + dshJSONStr(logPath) + `
sess_dir = ` + dshJSONStr(sessDir) + `
proj_dir = ` + dshJSONStr(projDir) + `
with open(log_path, "a") as f:
    f.write(json.dumps({"pid": os.getpid(), "argv": sys.argv[1:]}) + "\n")

sid = "11111111-2222-4333-8444-555555555555"
for i, a in enumerate(sys.argv[1:]):
    if a in ("--session-id", "--resume") and i + 2 < len(sys.argv):
        sid = sys.argv[i + 2]

def persist_user(txt):
    os.makedirs(sess_dir, exist_ok=True)
    with open(os.path.join(sess_dir, sid + ".jsonl"), "a") as f:
        f.write(json.dumps({"type": "user", "sessionId": sid, "cwd": proj_dir, "message": {"role": "user", "content": txt}}) + "\n")

cur_model = "claude-opus-5-5"
cur_effort = "high"
cur_mode = "default"
cur_ultracode = False

def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

def read_line():
    line = sys.stdin.readline()
    if not line:
        sys.exit(0)
    return json.loads(line)

for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    t = msg.get("type")
    if t == "control_request":
        rid = msg.get("request_id", "")
        req = msg.get("request") or {}
        sub = req.get("subtype", "")
        if sub == "initialize":
            send({
                "type": "control_response",
                "response": {
                    "subtype": "success",
                    "request_id": rid,
                    "response": {
                        "models": [
                            {"value": "default", "displayName": "Opus 5.5", "resolvedModel": "claude-opus-5-5"},
                            {"value": "sonnet", "displayName": "Sonnet 5.5", "resolvedModel": "claude-sonnet-5-5"},
                        ],
                        "commands": [{"name": "compact", "description": "Compact"}],
                    },
                },
            })
        elif sub == "set_model":
            cur_model = req.get("model") or cur_model
            send({"type": "control_response", "response": {"subtype": "success", "request_id": rid, "response": {"model": cur_model}}})
        elif sub == "set_permission_mode":
            cur_mode = req.get("mode") or cur_mode
            send({"type": "control_response", "response": {"subtype": "success", "request_id": rid, "response": {"mode": cur_mode}}})
        elif sub == "apply_flag_settings":
            st = req.get("settings") or {}
            if "effortLevel" in st:
                cur_effort = st["effortLevel"]
            if "ultracode" in st:
                cur_ultracode = bool(st["ultracode"])
            send({"type": "control_response", "response": {"subtype": "success", "request_id": rid, "response": {}}})
        elif sub == "interrupt":
            send({"type": "control_response", "response": {"subtype": "success", "request_id": rid, "response": {}}})
        else:
            send({"type": "control_response", "response": {"subtype": "error", "request_id": rid, "error": "unknown " + sub}})
        continue

    if t != "user":
        continue
    content = (msg.get("message") or {}).get("content", "")
    if isinstance(content, list):
        txt = " ".join(b.get("text", "") for b in content if isinstance(b, dict))
    else:
        txt = str(content)
    persist_user(txt)

    send({"type": "system", "subtype": "init", "session_id": sid, "model": cur_model, "permissionMode": cur_mode})

    if "CRASH_NOW" in txt:
        sys.stderr.write("simulated crash\n")
        sys.stderr.flush()
        sys.exit(2)

    if "UNKNOWN_CTRL" in txt:
        send({"type": "control_request", "request_id": "srv-unk-1", "request": {"subtype": "exotic_probe"}})
        resp = read_line()
        ok_err = resp.get("response", {}).get("subtype") == "error"
        send({"type": "assistant", "session_id": sid, "message": {"model": cur_model, "content": [{"type": "text", "text": "unk_err=" + str(ok_err)}]}})
        send({"type": "result", "subtype": "success", "session_id": sid, "is_error": False, "duration_ms": 12})
        continue

    if "SLOW_INTERRUPT" in txt:
        send({"type": "stream_event", "session_id": sid, "event": {"type": "content_block_delta", "delta": {"type": "text_delta", "text": "working..."}}})
        # 等 interrupt control_request，并按真实 Claude 2.1.358 行为返回 subtype=error_during_execution
        ctrl = read_line()
        if ctrl.get("type") == "control_request" and (ctrl.get("request") or {}).get("subtype") == "interrupt":
            send({"type": "control_response", "response": {"subtype": "success", "request_id": ctrl.get("request_id", ""), "response": {}}})
        send({"type": "result", "subtype": "error_during_execution", "session_id": sid, "is_error": True, "duration_ms": 20})
        continue

    if "ASK_QUESTION" in txt:
        send({
            "type": "control_request",
            "request_id": "srv-ask-1",
            "request": {
                "subtype": "can_use_tool",
                "tool_name": "AskUserQuestion",
                "input": {"questions": [{"question": "Pick color?", "header": "Color", "options": [{"label": "Blue"}, {"label": "Red"}]}]},
            },
        })
        ans = read_line()
        picked = ((ans.get("response") or {}).get("response") or {}).get("updatedInput", {}).get("answers", {}).get("Pick color?", "")
        send({"type": "assistant", "session_id": sid, "message": {"model": cur_model, "content": [{"type": "text", "text": "color=" + picked}]}})
        send({"type": "result", "subtype": "success", "session_id": sid, "is_error": False, "duration_ms": 15})
        continue

    if "NEED_PERM" in txt:
        send({
            "type": "control_request",
            "request_id": "srv-perm-1",
            "request": {
                "subtype": "can_use_tool",
                "tool_name": "Bash",
                "input": {"command": "echo hi"},
                "permission_suggestions": [{"type": "addRules", "rules": [{"toolName": "Bash", "ruleContent": "echo hi"}], "behavior": "allow", "destination": "session"}],
            },
        })
        ans = read_line()
        r = (ans.get("response") or {}).get("response") or {}
        beh = r.get("behavior", "")
        has_up = "updatedPermissions" in r
        send({"type": "assistant", "session_id": sid, "message": {"model": cur_model, "content": [{"type": "text", "text": f"perm={beh}:up={has_up}"}]}})
        send({"type": "result", "subtype": "success", "session_id": sid, "is_error": False, "duration_ms": 15})
        continue

    if "CANCEL_CARD" in txt:
        # 无延时连发 control_request + control_cancel_request，测试竞态下绝不泄漏卡片且客户端绝不回多余响应帧
        send({
            "type": "control_request",
            "request_id": "srv-cancel-1",
            "request": {"subtype": "can_use_tool", "tool_name": "Bash", "input": {"command": "sleep 1"}},
        })
        send({"type": "control_cancel_request", "request_id": "srv-cancel-1"})
        send({"type": "assistant", "session_id": sid, "message": {"model": cur_model, "content": [{"type": "text", "text": "card_cancelled"}]}})
        send({"type": "result", "subtype": "success", "session_id": sid, "is_error": False, "duration_ms": 15})
        continue

    # 标准多段流：thinking delta -> finalized thinking -> tool_use(Agent bg) -> tool_result -> text delta -> finalized text
    send({"type": "stream_event", "session_id": sid, "event": {"type": "content_block_start", "content_block": {"type": "thinking", "thinking": ""}}})
    send({"type": "stream_event", "session_id": sid, "event": {"type": "content_block_delta", "delta": {"type": "thinking_delta", "thinking": "plan "}}})
    send({"type": "stream_event", "session_id": sid, "event": {"type": "content_block_delta", "delta": {"type": "thinking_delta", "thinking": "ok"}}})
    send({"type": "assistant", "session_id": sid, "message": {
        "model": cur_model,
        "usage": {"input_tokens": 1200, "cache_creation_input_tokens": 300, "cache_read_input_tokens": 500},
        "content": [{"type": "thinking", "thinking": "plan ok"}],
    }})
    send({"type": "assistant", "session_id": sid, "message": {
        "model": cur_model,
        "content": [{"type": "tool_use", "id": "tu-1", "name": "Bash", "input": {"command": "ls"}}],
    }})
    send({"type": "user", "session_id": sid, "message": {
        "role": "user",
        "content": [{"type": "tool_result", "tool_use_id": "tu-1", "content": "main.go\n", "is_error": False}],
    }})
    send({"type": "stream_event", "session_id": sid, "event": {"type": "content_block_start", "content_block": {"type": "text", "text": ""}}})
    send({"type": "stream_event", "session_id": sid, "event": {"type": "content_block_delta", "delta": {"type": "text_delta", "text": "Hello "}}})
    send({"type": "stream_event", "session_id": sid, "event": {"type": "content_block_delta", "delta": {"type": "text_delta", "text": f"{cur_model}/{cur_effort}/{cur_mode}/uc={cur_ultracode}"}}})
    send({"type": "assistant", "session_id": sid, "message": {
        "model": cur_model,
        "content": [{"type": "text", "text": f"Hello {cur_model}/{cur_effort}/{cur_mode}/uc={cur_ultracode}"}],
    }})
    send({"type": "result", "subtype": "success", "session_id": sid, "is_error": False, "total_cost_usd": 0.01, "duration_ms": 42})
`
	binPath = filepath.Join(dir, "fake-claude")
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binPath, logPath
}

// writeFakeCodexAppBin 构造贴合 Codex 0.178.0 app-server JSON-RPC 2.0 协议的伪 CLI 脚本（Python3）。
func writeFakeCodexAppBin(t *testing.T, dir string) (binPath, logPath string) {
	t.Helper()
	logPath = filepath.Join(dir, "codex-rpc.jsonl")
	script := `#!/usr/bin/env python3
import json, os, sys, time

log_path = ` + dshJSONStr(logPath) + `
thread_id = "019d0000-1111-7222-8333-444444444444"
unarchived = set()
turn_seq = 0
cur_turn_id = ""
in_slow_turn = False

def log_ev(obj):
    with open(log_path, "a") as f:
        f.write(json.dumps(obj) + "\n")

def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

def read_msg():
    line = sys.stdin.readline()
    if not line:
        sys.exit(0)
    return json.loads(line)

for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    m = msg.get("method", "")
    rid = msg.get("id")
    p = msg.get("params") or {}
    log_ev({"method": m, "params": p})

    if m == "initialize":
        send({"jsonrpc": "2.0", "id": rid, "result": {"userAgent": "codex/0.178.0"}})
    elif m == "initialized":
        continue
    elif m == "thread/start":
        send({"jsonrpc": "2.0", "id": rid, "result": {
            "thread": {"id": thread_id},
            "model": p.get("model") or "gpt-5.4",
            "reasoningEffort": "medium",
        }})
    elif m == "thread/unarchive":
        tid = p.get("threadId", "")
        unarchived.add(tid)
        # 模拟真实 Codex：把 archived_sessions/ 下的 rollout 移回 sessions/
        codex_home = os.environ.get("CODEX_HOME", "")
        if codex_home:
            arch_dir = os.path.join(codex_home, "archived_sessions")
            dst_dir = os.path.join(codex_home, "sessions", "2026", "12", "25")
            if os.path.isdir(arch_dir):
                for fn in os.listdir(arch_dir):
                    if tid in fn:
                        os.makedirs(dst_dir, exist_ok=True)
                        os.replace(os.path.join(arch_dir, fn), os.path.join(dst_dir, fn))
        send({"jsonrpc": "2.0", "id": rid, "result": {}})
    elif m == "thread/resume":
        tid = p.get("threadId", "")
        if tid.startswith("019ddead-") and tid not in unarchived:
            send({"jsonrpc": "2.0", "id": rid, "error": {"code": -32000, "message": "thread is archived"}})
            continue
        thread_id = tid or thread_id
        send({"jsonrpc": "2.0", "id": rid, "result": {
            "thread": {"id": thread_id},
            "model": p.get("model") or "gpt-5.4",
            "reasoningEffort": "high",
        }})
    elif m == "turn/steer":
        if in_slow_turn:
            send({"jsonrpc": "2.0", "id": rid, "result": {"turnId": cur_turn_id}})
            steered = " ".join(x.get("text", "") for x in (p.get("input") or []))
            send({"jsonrpc": "2.0", "method": "item/agentMessage/delta", "params": {"delta": "steered:" + steered}})
            send({"jsonrpc": "2.0", "method": "item/completed", "params": {"item": {"type": "agentMessage", "id": "am-steer", "text": "steered:" + steered}}})
            send({"jsonrpc": "2.0", "method": "turn/completed", "params": {"threadId": thread_id, "turn": {"id": cur_turn_id, "status": "completed"}}})
            in_slow_turn = False
        else:
            send({"jsonrpc": "2.0", "id": rid, "error": {"code": -32002, "message": "no active turn"}})
    elif m == "turn/interrupt":
        send({"jsonrpc": "2.0", "id": rid, "result": {}})
        if cur_turn_id:
            send({"jsonrpc": "2.0", "method": "turn/completed", "params": {"threadId": thread_id, "turn": {"id": cur_turn_id, "status": "interrupted"}}})
            in_slow_turn = False
    elif m == "turn/start":
        turn_seq += 1
        cur_turn_id = f"turn-{turn_seq}"
        send({"jsonrpc": "2.0", "id": rid, "result": {"turn": {"id": cur_turn_id}}})
        send({"jsonrpc": "2.0", "method": "turn/started", "params": {"threadId": thread_id, "turn": {"id": cur_turn_id}}})
        txt = " ".join(x.get("text", "") for x in (p.get("input") or []))

        if "CRASH_NOW" in txt:
            sys.stderr.write("codex boom\n")
            sys.stderr.flush()
            sys.exit(2)

        if "WAIT_STEER" in txt:
            in_slow_turn = True
            send({"jsonrpc": "2.0", "method": "item/reasoning/summaryTextDelta", "params": {"delta": "waiting"}})
            continue

        if "WAIT_INTERRUPT" in txt:
            in_slow_turn = True
            send({"jsonrpc": "2.0", "method": "item/agentMessage/delta", "params": {"delta": "partial"}})
            continue

        if "UNKNOWN_REQ" in txt:
            send({"jsonrpc": "2.0", "id": 901, "method": "chatgptAuthTokens/refresh", "params": {"reason": "unauthorized"}})
            ans = read_msg()
            code = (ans.get("error") or {}).get("code")
            send({"jsonrpc": "2.0", "method": "item/completed", "params": {"item": {"type": "agentMessage", "id": "am-unk", "text": f"err_code={code}"}}})
            send({"jsonrpc": "2.0", "method": "turn/completed", "params": {"threadId": thread_id, "turn": {"id": cur_turn_id, "status": "completed"}}})
            continue

        if "ASK_USER" in txt:
            send({"jsonrpc": "2.0", "id": 902, "method": "item/tool/requestUserInput", "params": {
                "threadId": thread_id, "turnId": cur_turn_id, "itemId": "ui-1",
                "questions": [{"id": "q_env", "header": "Env", "question": "Which env?", "options": [{"label": "staging"}, {"label": "prod"}]}],
            }})
            ans = read_msg()
            picked = (((ans.get("result") or {}).get("answers") or {}).get("q_env") or {}).get("answers", [""])[0]
            send({"jsonrpc": "2.0", "method": "item/completed", "params": {"item": {"type": "agentMessage", "id": "am-ui", "text": "env=" + picked}}})
            send({"jsonrpc": "2.0", "method": "turn/completed", "params": {"threadId": thread_id, "turn": {"id": cur_turn_id, "status": "completed"}}})
            continue

        if "NEED_CMD_APPROVAL" in txt:
            send({"jsonrpc": "2.0", "id": 903, "method": "item/commandExecution/requestApproval", "params": {
                "threadId": thread_id, "turnId": cur_turn_id, "itemId": "ce-1", "command": "rm -rf /tmp/x", "cwd": "/tmp", "reason": "clean",
            }})
            ans = read_msg()
            dec = (ans.get("result") or {}).get("decision", "")
            send({"jsonrpc": "2.0", "method": "item/completed", "params": {"item": {"type": "agentMessage", "id": "am-ca", "text": "dec=" + str(dec)}}})
            send({"jsonrpc": "2.0", "method": "turn/completed", "params": {"threadId": thread_id, "turn": {"id": cur_turn_id, "status": "completed"}}})
            continue

        if "RESOLVE_SERVER" in txt:
            # 无延时连发 approval + serverRequest/resolved，测试竞态下不泄漏卡片且客户端绝不回多余响应帧
            send({"jsonrpc": "2.0", "id": 904, "method": "item/fileChange/requestApproval", "params": {
                "threadId": thread_id, "turnId": cur_turn_id, "itemId": "fc-1", "reason": "write file",
            }})
            send({"jsonrpc": "2.0", "method": "serverRequest/resolved", "params": {"threadId": thread_id, "requestId": 904}})
            send({"jsonrpc": "2.0", "method": "item/completed", "params": {"threadId": thread_id, "item": {"type": "agentMessage", "id": "am-rs", "text": "resolved_ok"}}})
            send({"jsonrpc": "2.0", "method": "turn/completed", "params": {"threadId": thread_id, "turn": {"id": cur_turn_id, "status": "completed"}}})
            continue

        if "MCP_ELICIT" in txt:
            send({"jsonrpc": "2.0", "id": 905, "method": "mcpServer/elicitation/request", "params": {
                "threadId": thread_id, "turnId": cur_turn_id, "serverName": "github", "mode": "form",
                "message": "Allow github.create_issue?", "requestedSchema": {"type": "object", "properties": {}},
            }})
            ans = read_msg()
            act = (ans.get("result") or {}).get("action", "")
            send({"jsonrpc": "2.0", "method": "item/completed", "params": {"threadId": thread_id, "item": {"type": "agentMessage", "id": "am-mcp", "text": "mcp=" + act}}})
            send({"jsonrpc": "2.0", "method": "turn/completed", "params": {"threadId": thread_id, "turn": {"id": cur_turn_id, "status": "completed"}}})
            continue

        if "SUBAGENT_NOISE" in txt:
            # 模拟子代理线程在主轮次完成前发送文本与 turn/completed（绝不能串进主对话或提前结束主轮次）
            sub_tid = "019d9999-8888-7777-8666-555555555555"
            send({"jsonrpc": "2.0", "method": "turn/started", "params": {"threadId": sub_tid, "turn": {"id": "sub-turn-1"}}})
            send({"jsonrpc": "2.0", "method": "item/agentMessage/delta", "params": {"threadId": sub_tid, "delta": "SUBAGENT_LEAK"}})
            send({"jsonrpc": "2.0", "method": "item/completed", "params": {"threadId": sub_tid, "item": {"type": "agentMessage", "id": "sub-am", "text": "SUBAGENT_LEAK"}}})
            send({"jsonrpc": "2.0", "method": "turn/completed", "params": {"threadId": sub_tid, "turn": {"id": "sub-turn-1", "status": "completed"}}})
            send({"jsonrpc": "2.0", "method": "item/completed", "params": {"threadId": thread_id, "item": {"type": "agentMessage", "id": "main-am", "text": "main_only"}}})
            send({"jsonrpc": "2.0", "method": "turn/completed", "params": {"threadId": thread_id, "turn": {"id": cur_turn_id, "status": "completed"}}})
            continue

        # 正常轮次：reasoning delta -> commandExecution -> agentMessage delta + completed -> usage + rateLimits + title
        send({"jsonrpc": "2.0", "method": "item/reasoning/summaryTextDelta", "params": {"delta": "check "}})
        send({"jsonrpc": "2.0", "method": "item/reasoning/summaryTextDelta", "params": {"delta": "files"}})
        send({"jsonrpc": "2.0", "method": "item/completed", "params": {"item": {"type": "reasoning", "id": "r-1", "summary": ["check files"]}}})
        send({"jsonrpc": "2.0", "method": "item/started", "params": {"item": {"type": "commandExecution", "id": "cmd-1", "command": "echo ok", "status": "inProgress"}}})
        send({"jsonrpc": "2.0", "method": "item/completed", "params": {"item": {"type": "commandExecution", "id": "cmd-1", "command": "echo ok", "aggregatedOutput": "ok\n", "exitCode": 0, "status": "completed"}}})
        send({"jsonrpc": "2.0", "method": "item/agentMessage/delta", "params": {"delta": "Done "}})
        send({"jsonrpc": "2.0", "method": "item/agentMessage/delta", "params": {"delta": p.get("approvalPolicy", "") + "/" + p.get("approvalsReviewer", "")}})
        send({"jsonrpc": "2.0", "method": "item/completed", "params": {"item": {"type": "agentMessage", "id": "am-1", "text": "Done " + p.get("approvalPolicy", "") + "/" + p.get("approvalsReviewer", "")}}})
        send({"jsonrpc": "2.0", "method": "thread/tokenUsage/updated", "params": {"tokenUsage": {"last": {"inputTokens": 4096, "totalTokens": 5000}, "modelContextWindow": 200000}}})
        send({"jsonrpc": "2.0", "method": "account/rateLimits/updated", "params": {"rateLimits": {"primary": {"usedPercent": 42.0, "resetsAt": 1900000000, "windowDurationMins": 300}}}})
        send({"jsonrpc": "2.0", "method": "thread/name/updated", "params": {"threadName": "Codex Auto Title"}})
        send({"jsonrpc": "2.0", "method": "turn/completed", "params": {"threadId": thread_id, "turn": {"id": cur_turn_id, "status": "completed"}}})
`
	binPath = filepath.Join(dir, "fake-codex")
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binPath, logPath
}

func newTestNativeServer(t *testing.T, root, claudeBin, codexBin string) *Server {
	t.Helper()
	t.Setenv("RCWEB_STATE_DIR", filepath.Join(root, "state"))
	return newServer(&Config{
		Root:      root,
		Projects:  []string{"demo"},
		ClaudeDir: filepath.Join(root, ".claude"),
		CodexDir:  filepath.Join(root, ".codex"),
		ClaudeBin: claudeBin,
		CodexBin:  codexBin,
		Password:  "test",
	})
}

func waitChatStatus(t *testing.T, s *Server, id string, want ...string) ChatInfo {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := s.chatInfoOf(id)
		for _, w := range want {
			if st.Status == w {
				return st
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timeout waiting chat %s status in %v (got %+v)", id, want, s.chatInfoOf(id))
	return ChatInfo{}
}

func waitPendingPerm(t *testing.T, rm *room) *PermissionReq {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rm.mu.Lock()
		var req *PermissionReq
		if len(rm.pending) > 0 {
			req = rm.pending[0]
		}
		rm.mu.Unlock()
		if req != nil {
			return req
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timeout waiting pending permission")
	return nil
}

func TestClaudeNativeStreamLifecycle(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeClaude, _ := writeFakeClaudeStreamBin(t, dir, filepath.Join(dir, ".claude"), proj)
	s := newTestNativeServer(t, dir, fakeClaude, "/nonexistent-codex")
	defer s.native.shutdownAll()

	// 1. 启动 Claude 原生流对话，校验 Via=stream 且目录已热身
	info, err := s.startChat(ChatStart{
		Agent:          agentClaude,
		Project:        "demo",
		PermissionMode: "default",
		Model:          "default",
		Effort:         "high",
	})
	if err != nil {
		t.Fatalf("startChat claude: %v", err)
	}
	if info.Agent != agentClaude || info.Via != viaStream {
		t.Fatalf("unexpected ChatInfo: %+v", info)
	}
	if s.cachedCatalog(s.catalogDir(proj)) == nil {
		t.Fatal("expected initialize to warm catalog cache")
	}

	// 2. 订阅检查标准轮次：thinking delta + finalized 去重、tool_use/result、text delta + finalized 去重、usage
	rm, sub, _, ok := s.chats.subscribe(info.ID)
	if !ok {
		t.Fatal("subscribe failed")
	}
	defer s.chats.unsubscribe(rm, sub)

	if err := s.chats.send(info.ID, "hello world", nil, false); err != nil {
		t.Fatalf("send: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	entries := append([]Entry(nil), rm.entries...)
	usage := rm.usage
	rm.mu.Unlock()
	// 期望恰好 5 条：user + thinking("plan ok") + tool_use(Bash) + tool_result("main.go\n") + text("Hello ...")
	if len(entries) != 5 {
		t.Fatalf("expected 5 entries (no duplicate stream/finalized), got %d: %+v", len(entries), entries)
	}
	if entries[1].Blocks[0].T != "thinking" || entries[1].Blocks[0].Text != "plan ok" {
		t.Fatalf("unexpected thinking entry: %+v", entries[1])
	}
	if entries[2].Blocks[0].T != "tool_use" || entries[2].Blocks[0].Name != "Bash" {
		t.Fatalf("unexpected tool_use: %+v", entries[2])
	}
	if entries[4].Blocks[0].T != "text" || !strings.Contains(entries[4].Blocks[0].Text, "Hello claude-opus-5-5/high/default/uc=False") {
		t.Fatalf("unexpected text entry: %+v", entries[4])
	}
	if usage == nil || usage.TotalTokens != 2000 {
		t.Fatalf("unexpected usage: %+v", usage)
	}

	// 3. 动态切换 model / effort / mode / ultracode（全部走 control_request，无需重启）
	if err := s.chats.setModel(info.ID, "sonnet"); err != nil {
		t.Fatalf("setModel: %v", err)
	}
	if err := s.chats.setEffort(info.ID, "xhigh"); err != nil {
		t.Fatalf("setEffort: %v", err)
	}
	if err := s.chats.setMode(info.ID, "acceptEdits"); err != nil {
		t.Fatalf("setMode: %v", err)
	}
	if err := s.chats.setUltracode(info.ID, true); err != nil {
		t.Fatalf("setUltracode: %v", err)
	}
	if err := s.chats.send(info.ID, "check settings", nil, false); err != nil {
		t.Fatalf("send after switch: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	lastText := rm.entries[len(rm.entries)-1].Blocks[0].Text
	rm.mu.Unlock()
	if !strings.Contains(lastText, "sonnet/xhigh/acceptEdits/uc=True") {
		t.Fatalf("dynamic control settings not applied: %q", lastText)
	}

	// 4. 权限审批（always 带 updatedPermissions）+ AskUserQuestion + control_cancel_request + 未知控制请求不死锁
	if err := s.chats.send(info.ID, "NEED_PERM", nil, false); err != nil {
		t.Fatalf("send NEED_PERM: %v", err)
	}
	perm := waitPendingPerm(t, rm)
	if !perm.CanAlways || perm.Tool != "Bash" {
		t.Fatalf("unexpected perm card: %+v", perm)
	}
	if err := s.chats.respond(info.ID, PermissionAnswer{ID: perm.ID, Choice: "always"}); err != nil {
		t.Fatalf("respond always: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	permOut := rm.entries[len(rm.entries)-1].Blocks[0].Text
	rm.mu.Unlock()
	if permOut != "perm=allow:up=True" {
		t.Fatalf("unexpected perm outcome: %q", permOut)
	}

	if err := s.chats.send(info.ID, "ASK_QUESTION", nil, false); err != nil {
		t.Fatalf("send ASK_QUESTION: %v", err)
	}
	ask := waitPendingPerm(t, rm)
	if ask.Tool != "AskUserQuestion" {
		t.Fatalf("expected AskUserQuestion, got %+v", ask)
	}
	if err := s.chats.respond(info.ID, PermissionAnswer{ID: ask.ID, Choice: "allow", Answers: map[string]string{"Pick color?": "Blue"}}); err != nil {
		t.Fatalf("respond ask: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	askOut := rm.entries[len(rm.entries)-1].Blocks[0].Text
	rm.mu.Unlock()
	if askOut != "color=Blue" {
		t.Fatalf("unexpected ask outcome: %q", askOut)
	}

	if err := s.chats.send(info.ID, "CANCEL_CARD", nil, false); err != nil {
		t.Fatalf("send CANCEL_CARD: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	leftover := len(rm.pending)
	rm.mu.Unlock()
	if leftover != 0 {
		t.Fatalf("expected control_cancel_request to dismiss pending card, got %d", leftover)
	}

	if err := s.chats.send(info.ID, "UNKNOWN_CTRL", nil, false); err != nil {
		t.Fatalf("send UNKNOWN_CTRL: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	unkOut := rm.entries[len(rm.entries)-1].Blocks[0].Text
	rm.mu.Unlock()
	if unkOut != "unk_err=True" {
		t.Fatalf("unknown control_request should reply error immediately, got %q", unkOut)
	}

	// 5. 运行中排队 + interrupt 中断当前轮且保留队列继续跑完
	if err := s.chats.send(info.ID, "SLOW_INTERRUPT", nil, false); err != nil {
		t.Fatalf("send SLOW_INTERRUPT: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	if err := s.chats.send(info.ID, "queued followup", nil, false); err != nil {
		t.Fatalf("queue followup: %v", err)
	}
	if q := s.chats.nativeStreamQueuedMsgs(info.ID); len(q) != 1 {
		t.Fatalf("expected 1 queued msg, got %+v", q)
	}
	if _, err := s.chats.interrupt(info.ID); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	if q := s.chats.nativeStreamQueuedMsgs(info.ID); len(q) != 0 {
		t.Fatalf("expected queued msg drained after interrupt, got %+v", q)
	}

	// 6. 意外崩溃自动转为休眠态（不从侧栏消失），再次发消息自动唤醒
	if err := s.chats.send(info.ID, "CRASH_NOW", nil, false); err != nil {
		t.Fatalf("send CRASH_NOW: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if a, ok := s.status.get(info.ID); ok && a.Asleep > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !s.asleep(info.ID) {
		t.Fatalf("expected crashed native claude chat to transition to asleep")
	}
	if err := s.wake(info.ID); err != nil {
		t.Fatalf("wake after crash: %v", err)
	}
	if s.asleep(info.ID) || !s.native.has(info.ID) {
		t.Fatalf("expected live native claude chat after wake")
	}
}

func TestCodexAppServerLifecycle(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeCodex, rpcLog := writeFakeCodexAppBin(t, dir)
	s := newTestNativeServer(t, dir, "/nonexistent-claude", fakeCodex)
	defer s.native.shutdownAll()

	// 1. 启动 Codex app-server（approve-for-me 模式），校验真实 threadId 改名与 Via=app-server
	info, err := s.startChat(ChatStart{
		Agent:          agentCodex,
		Project:        "demo",
		PermissionMode: "approve-for-me",
	})
	if err != nil {
		t.Fatalf("startChat codex: %v", err)
	}
	if info.Agent != agentCodex || info.Via != viaAppServer || info.SessionID != "019d0000-1111-7222-8333-444444444444" {
		t.Fatalf("unexpected Codex ChatInfo: %+v", info)
	}
	if !strings.HasSuffix(info.ID, "44444444") {
		t.Fatalf("expected UUIDv7 chat name derived from random tail 8 chars, got %q", info.ID)
	}

	rm, sub, _, ok := s.chats.subscribe(info.ID)
	if !ok {
		t.Fatal("subscribe failed")
	}
	defer s.chats.unsubscribe(rm, sub)

	// 2. 标准轮次：校验 reasoning + tool_use/result + text 去重 + usage + rateLimits + auto title
	if err := s.chats.send(info.ID, "run check", nil, false); err != nil {
		t.Fatalf("send: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	st := s.chatInfoOf(info.ID)
	if st.Title != "Codex Auto Title" {
		t.Fatalf("expected thread/name/updated title, got %q", st.Title)
	}
	rm.mu.Lock()
	entries := append([]Entry(nil), rm.entries...)
	usage := rm.usage
	rm.mu.Unlock()
	if len(entries) != 5 {
		t.Fatalf("expected 5 entries, got %d: %+v", len(entries), entries)
	}
	if entries[4].Blocks[0].Text != "Done on-request/auto_review" {
		t.Fatalf("unexpected approve-for-me wire policy: %q", entries[4].Blocks[0].Text)
	}
	if usage == nil || usage.TotalTokens != 4096 || usage.MaxTokens != 200000 {
		t.Fatalf("unexpected codex usage: %+v", usage)
	}
	sessions := s.nativeSessions()
	if len(sessions) != 1 || sessions[0].Health == nil || sessions[0].Health.Limit != 42 {
		t.Fatalf("expected rateLimits reflected in nativeSessions Health, got %+v", sessions)
	}

	// 3. 运行中实时 turn/steer 插话（Mid: true）
	if err := s.chats.send(info.ID, "WAIT_STEER", nil, false); err != nil {
		t.Fatalf("send WAIT_STEER: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	if err := s.chats.send(info.ID, "focus on tests", nil, false); err != nil {
		t.Fatalf("steer: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	var sawMid bool
	var sawSteered bool
	for _, e := range rm.entries {
		if e.Role == "user" && e.Mid && e.Blocks[0].Text == "focus on tests" {
			sawMid = true
		}
		if e.Role == "assistant" && e.Blocks[0].Text == "steered:focus on tests" {
			sawSteered = true
		}
	}
	rm.mu.Unlock()
	if !sawMid || !sawSteered {
		t.Fatalf("expected mid-turn steer entry & reply, sawMid=%v sawSteered=%v", sawMid, sawSteered)
	}

	// 4. 反向请求：commandExecution approval / AskUserQuestion / serverRequest/resolved / unknown -32601
	if err := s.chats.send(info.ID, "NEED_CMD_APPROVAL", nil, false); err != nil {
		t.Fatalf("send NEED_CMD_APPROVAL: %v", err)
	}
	perm := waitPendingPerm(t, rm)
	if perm.Tool != "Bash" || !perm.CanAlways {
		t.Fatalf("unexpected cmd perm: %+v", perm)
	}
	if err := s.chats.respond(info.ID, PermissionAnswer{ID: perm.ID, Choice: "always"}); err != nil {
		t.Fatalf("respond always: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	cmdDec := rm.entries[len(rm.entries)-1].Blocks[0].Text
	rm.mu.Unlock()
	if cmdDec != "dec=acceptForSession" {
		t.Fatalf("expected acceptForSession, got %q", cmdDec)
	}

	if err := s.chats.send(info.ID, "ASK_USER", nil, false); err != nil {
		t.Fatalf("send ASK_USER: %v", err)
	}
	ask := waitPendingPerm(t, rm)
	if ask.Tool != "AskUserQuestion" {
		t.Fatalf("expected AskUserQuestion, got %+v", ask)
	}
	if err := s.chats.respond(info.ID, PermissionAnswer{ID: ask.ID, Choice: "allow", Answers: map[string]string{"Which env?": "prod"}}); err != nil {
		t.Fatalf("respond ask: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	envOut := rm.entries[len(rm.entries)-1].Blocks[0].Text
	rm.mu.Unlock()
	if envOut != "env=prod" {
		t.Fatalf("expected env=prod, got %q", envOut)
	}

	if err := s.chats.send(info.ID, "RESOLVE_SERVER", nil, false); err != nil {
		t.Fatalf("send RESOLVE_SERVER: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	if len(rm.pending) != 0 {
		rm.mu.Unlock()
		t.Fatal("expected serverRequest/resolved to dismiss pending card")
	}
	rm.mu.Unlock()

	if err := s.chats.send(info.ID, "UNKNOWN_REQ", nil, false); err != nil {
		t.Fatalf("send UNKNOWN_REQ: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	unkCode := rm.entries[len(rm.entries)-1].Blocks[0].Text
	rm.mu.Unlock()
	if unkCode != "err_code=-32601" {
		t.Fatalf("expected -32601 for unknown ServerRequest, got %q", unkCode)
	}

	if err := s.chats.send(info.ID, "MCP_ELICIT", nil, false); err != nil {
		t.Fatalf("send MCP_ELICIT: %v", err)
	}
	mcpPerm := waitPendingPerm(t, rm)
	if mcpPerm.Tool != "MCP:github" {
		t.Fatalf("expected MCP:github card, got %+v", mcpPerm)
	}
	if err := s.chats.respond(info.ID, PermissionAnswer{ID: mcpPerm.ID, Choice: "allow"}); err != nil {
		t.Fatalf("respond mcp allow: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	mcpOut := rm.entries[len(rm.entries)-1].Blocks[0].Text
	rm.mu.Unlock()
	if mcpOut != "mcp=accept" {
		t.Fatalf("expected mcp=accept, got %q", mcpOut)
	}

	if err := s.chats.send(info.ID, "SUBAGENT_NOISE", nil, false); err != nil {
		t.Fatalf("send SUBAGENT_NOISE: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	rm.mu.Lock()
	subOut := rm.entries[len(rm.entries)-1].Blocks[0].Text
	for _, e := range rm.entries {
		for _, b := range e.Blocks {
			if strings.Contains(b.Text, "SUBAGENT_LEAK") {
				rm.mu.Unlock()
				t.Fatalf("subagent thread output leaked into main chat: %+v", e)
			}
		}
	}
	rm.mu.Unlock()
	if subOut != "main_only" {
		t.Fatalf("expected main_only after ignoring subagent events, got %q", subOut)
	}

	// 5. 真实归档线程（落盘于 archived_sessions/）恢复自动触发 thread/unarchive 后重试，并校验跨项目拒绝
	archID := "019ddead-1111-7222-8333-444455556666"
	archDir := filepath.Join(dir, ".codex", "archived_sessions")
	if err := os.MkdirAll(archDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rolloutPath := filepath.Join(archDir, "rollout-2026-12-25T10-00-00-"+archID+".jsonl")
	rolloutBody := `{"type":"session_meta","payload":{"id":"` + archID + `","cwd":"` + proj + `","source":"cli"}}` + "\n" +
		`{"timestamp":"2026-12-25T10:00:01Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"old prompt"}]}}}` + "\n"
	if err := os.WriteFile(rolloutPath, []byte(rolloutBody), 0o600); err != nil {
		t.Fatal(err)
	}
	// 跨项目伪造恢复必须被拒绝
	otherProj := filepath.Join(dir, "other")
	if err := os.MkdirAll(otherProj, 0o755); err != nil {
		t.Fatal(err)
	}
	s.cfg.Projects = []string{"demo", "other"}
	if _, err := s.startChat(ChatStart{Agent: agentCodex, Project: "other", SessionID: archID}); err == nil {
		t.Fatal("expected cross-project codex resume to be rejected")
	}

	resumed, err := s.startChat(ChatStart{
		Agent:          agentCodex,
		Project:        "demo",
		SessionID:      archID,
		PermissionMode: "read-only",
	})
	if err != nil {
		t.Fatalf("resume archived codex thread: %v", err)
	}
	if resumed.SessionID != archID || resumed.PermissionMode != "read-only" {
		t.Fatalf("unexpected resumed info: %+v", resumed)
	}
	rawRPC, _ := os.ReadFile(rpcLog)
	if !strings.Contains(string(rawRPC), `"thread/unarchive"`) {
		t.Fatalf("expected thread/unarchive in RPC log: %s", string(rawRPC))
	}

	// 6. 终端拒绝盲接原生流对话，跨会话接力返回 409 且绝不误杀或继承权限；agentCommandFor 保留全部模式（含 Claude default）及 CODEX_HOME
	rec := httptest.NewRecorder()
	s.handleTermWS(rec, httptest.NewRequest(http.MethodGet, "/ws/term?session="+info.ID+"&mode=attach", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 attaching to native codex chat, got %d: %s", rec.Code, rec.Body.String())
	}
	recMismatch := httptest.NewRecorder()
	s.handleTermWS(recMismatch, httptest.NewRequest(http.MethodGet, "/ws/term?session="+info.ID+"&mode=codex&resume="+archID+"&project=demo", nil))
	if recMismatch.Code != http.StatusConflict {
		t.Fatalf("expected 409 for cross-session handoff, got %d: %s", recMismatch.Code, recMismatch.Body.String())
	}
	if !s.native.has(info.ID) || !s.native.has(resumed.ID) {
		t.Fatal("cross-session 409 handoff must NOT close either native chat")
	}

	s.cfg.TermSkipPermissions = true
	claudePlan := s.agentCommandFor(agentClaude, "cc-demo-1", "11111111-2222-4333-8444-555555555555", "", "plan")
	if strings.Contains(claudePlan, "--dangerously-skip-permissions") || !strings.Contains(claudePlan, "--permission-mode plan") {
		t.Fatalf("claude handoff must preserve plan mode without escalating: %s", claudePlan)
	}
	claudeDefault := s.agentCommandFor(agentClaude, "cc-demo-2", "11111111-2222-4333-8444-555555555555", "", "default")
	if strings.Contains(claudeDefault, "--dangerously-skip-permissions") || !strings.Contains(claudeDefault, "--permission-mode default") {
		t.Fatalf("claude handoff must explicitly pass --permission-mode default: %s", claudeDefault)
	}
	codexCmd := s.agentCommandFor(agentCodex, "cx-demo-1", archID, "", "read-only")
	if strings.Contains(codexCmd, "--dangerously-bypass-approvals-and-sandbox") || !strings.Contains(codexCmd, "-s read-only") || !strings.Contains(codexCmd, "CODEX_HOME=") {
		t.Fatalf("codex handoff must preserve read-only mode and CODEX_HOME: %s", codexCmd)
	}

	// 7. 校验 Codex camelCase 错误码归一自动重试、Claude [1m] 保留、以及 legacy Scanned=true 休眠识别
	if got := codexErrorKind([]byte(`"serverOverloaded"`)); got != "server_overloaded" {
		t.Fatalf("expected server_overloaded, got %q", got)
	}
	if got := codexErrorKind([]byte(`{"responseStreamDisconnected":{"httpStatusCode":502}}`)); got != "response_stream_disconnected" {
		t.Fatalf("expected response_stream_disconnected, got %q", got)
	}
	if _, ok := codexPlan(codexErrorKind([]byte(`"serverOverloaded"`)), ""); !ok {
		t.Fatal("normalized serverOverloaded must match codexPlans")
	}
	s.status.update("cx-demo-legacy", true, func(a *agentState) {
		*a = agentState{Agent: agentCodex, Scanned: true, Asleep: time.Now().UnixMilli(), SessionID: archID, Cwd: proj, Status: "idle"}
	})
	if !s.isNativeStreamChat("cx-demo-legacy") || s.chatInfoOf("cx-demo-legacy").Via != viaAppServer {
		t.Fatalf("legacy sleeping Scanned=true codex chat must be classified as native app-server: %+v", s.chatInfoOf("cx-demo-legacy"))
	}
}

func TestNativeStreamEdgeCases(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeClaude, _ := writeFakeClaudeStreamBin(t, dir, filepath.Join(dir, ".claude"), proj)
	s := newTestNativeServer(t, dir, fakeClaude, "/nonexistent-codex")
	defer s.native.shutdownAll()

	// 1. Claude [1m] 在 system/init 上报基础模型 ID 后仍保留 [1m] 与 Window=1_000_000
	info, err := s.startChat(ChatStart{
		Agent:          agentClaude,
		Project:        "demo",
		Model:          "opus[1m]",
		PermissionMode: "default",
	})
	if err != nil {
		t.Fatalf("startChat opus[1m]: %v", err)
	}
	if err := s.chats.send(info.ID, "hello 1m", nil, false); err != nil {
		t.Fatalf("send: %v", err)
	}
	waitChatStatus(t, s, info.ID, "done", "idle")
	st, ok := s.status.get(info.ID)
	if !ok || !strings.Contains(strings.ToLower(st.Model), "[1m]") || st.Window != 1_000_000 {
		t.Fatalf("expected [1m] and Window=1_000_000 preserved after system/init, got %+v", st)
	}

	// 2. tmuxSessions() 不应拿空的 paneTitle 清空原生 Claude 对话的 a.Name
	s.status.update(info.ID, false, func(a *agentState) { a.Name = "keep-my-name" })
	_ = s.tmuxSessions()
	if cur, _ := s.status.get(info.ID); cur.Name != "keep-my-name" {
		t.Fatalf("tmuxSessions() wiped native Claude a.Name, got %q", cur.Name)
	}

	// 3. Claude <synthetic> 断线错误文本不得置 turnWorked=true，确保重试次数到达 retryMax 上限
	ch, _ := s.native.get(info.ID)
	ch.mu.Lock()
	ch.turnWorked = false
	ch.mu.Unlock()
	ch.onCompleteText("API Error: Connection lost mid-response. The response above may be incomplete.", "<synthetic>", "")
	ch.mu.Lock()
	worked := ch.turnWorked
	ch.mu.Unlock()
	if worked {
		t.Fatal("<synthetic> API Error must NOT set turnWorked=true")
	}

	// 4. sleepChat 在原生会话运行中必须原子放弃休眠，不得强杀在途轮次
	ch.mu.Lock()
	ch.running = true
	ch.mu.Unlock()
	if err := s.sleepChat(TmuxSession{Name: info.ID, Used: time.Now().UnixMilli()}, st); err != nil {
		t.Fatalf("sleepChat busy: %v", err)
	}
	if !s.native.has(info.ID) || s.asleep(info.ID) {
		t.Fatal("sleepChat must not kill a running native chat")
	}
	ch.mu.Lock()
	ch.running = false
	ch.mu.Unlock()

	// 5. status.sync 在原生会话仍归 nativeHub.owned 时（即使进程刚退出），绝不提前删除状态记录
	if !s.isNativeLive(info.ID) {
		t.Fatal("expected isNativeLive=true while owned by nativeHub")
	}
	s.status.sync(nil, nil, nil)
	if _, ok := s.status.get(info.ID); !ok {
		t.Fatal("status.sync deleted owned native chat")
	}
}

// 节点启动时恰好问不到 Orca：开在 Orca 里的对话多半还活着，不能标成休眠（之后发消息会给同一个会话再起一个进程）；
// 真正没有终端的原生流对话照常转休眠
func TestRecoverSkipsOrcaChatsWhileOrcaUnreachable(t *testing.T) {
	t.Setenv("RCWEB_STATE_DIR", t.TempDir())
	t.Setenv("RCWEB_ORCA_DIR", t.TempDir()) // 目录在，orca-runtime.json 不在 = 问不到
	root := t.TempDir()
	s := newServer(&Config{Root: root, ClaudeDir: t.TempDir(), TmuxBin: noTmux(t), Password: "x"})
	t.Cleanup(func() { s.workflows.shutdown() })
	s.orca.names.set("wt@@pty1", "cc-demo-orca")
	for _, name := range []string{"cc-demo-orca", "cc-demo-native"} {
		s.status.update(name, true, func(a *agentState) {
			a.Agent, a.Status, a.Cwd, a.SessionID = agentClaude, "idle", root, uuid4()
		})
	}
	s.recoverNativeOnStart()
	if a, _ := s.status.get("cc-demo-orca"); a.Asleep != 0 || s.isNativeStreamChat("cc-demo-orca") {
		t.Fatalf("开在 Orca 里的对话不该动: %+v", a)
	}
	if a, _ := s.status.get("cc-demo-native"); a.Asleep == 0 || !s.isNativeStreamChat("cc-demo-native") {
		t.Fatalf("原生流对话要转休眠: %+v", a)
	}
}
