package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

    if "SPAWN_BG_THEN_END" in txt:
        send({"type": "assistant", "session_id": sid, "message": {"model": cur_model, "content": [{"type": "tool_use", "id": "tu_e2e_bg", "name": "Bash", "input": {"command": "sleep 10", "description": "后台命令", "run_in_background": True}}]}})
        send({"type": "user", "session_id": sid, "tool_use_result": {"backgroundTaskId": "bg_e2e_1"}, "message": {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "tu_e2e_bg", "content": "Command running in background"}]}})
        send({"type": "assistant", "session_id": sid, "message": {"model": cur_model, "content": [{"type": "text", "text": "已在后台启动"}]}})
        send({"type": "result", "subtype": "success", "session_id": sid, "is_error": False, "duration_ms": 20})
        time.sleep(0.25)
        send({"type": "user", "session_id": sid, "message": {"role": "user", "content": "<task-notification>\n<task-id>bg_e2e_1</task-id>\n<status>completed</status>\n</task-notification>"}})
        send({"type": "stream_event", "session_id": sid, "event": {"type": "content_block_delta", "delta": {"type": "text_delta", "text": "后台已跑完"}}})
        send({"type": "assistant", "session_id": sid, "message": {"model": cur_model, "content": [{"type": "text", "text": "后台已跑完"}]}})
        send({"type": "result", "subtype": "success", "session_id": sid, "is_error": False, "duration_ms": 15})
        continue

    if "SPAWN_BG_SLOW_FOLLOWUP" in txt:
        send({"type": "assistant", "session_id": sid, "message": {"model": cur_model, "content": [{"type": "tool_use", "id": "tu_e2e_bg2", "name": "Bash", "input": {"command": "sleep 10", "description": "慢后台", "run_in_background": True}}]}})
        send({"type": "user", "session_id": sid, "tool_use_result": {"backgroundTaskId": "bg_e2e_2"}, "message": {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "tu_e2e_bg2", "content": "Command running in background"}]}})
        send({"type": "result", "subtype": "success", "session_id": sid, "is_error": False, "duration_ms": 15})
        time.sleep(0.1)
        send({"type": "user", "session_id": sid, "message": {"role": "user", "content": "<task-notification>\n<task-id>bg_e2e_2</task-id>\n<status>completed</status>\n</task-notification>"}})
        send({"type": "stream_event", "session_id": sid, "event": {"type": "content_block_delta", "delta": {"type": "text_delta", "text": "bg-working"}}})
        time.sleep(0.3)
        send({"type": "assistant", "session_id": sid, "message": {"model": cur_model, "content": [{"type": "text", "text": "bg-done"}]}})
        send({"type": "result", "subtype": "success", "session_id": sid, "is_error": False, "duration_ms": 20})
        continue

    if "SPAWN_BG_INTERRUPT" in txt:
        send({"type": "assistant", "session_id": sid, "message": {"model": cur_model, "content": [{"type": "tool_use", "id": "tu_e2e_bg3", "name": "Bash", "input": {"command": "sleep 10", "description": "可中断后台", "run_in_background": True}}]}})
        send({"type": "user", "session_id": sid, "tool_use_result": {"backgroundTaskId": "bg_e2e_3"}, "message": {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "tu_e2e_bg3", "content": "Command running in background"}]}})
        send({"type": "result", "subtype": "success", "session_id": sid, "is_error": False, "duration_ms": 15})
        time.sleep(0.08)
        send({"type": "user", "session_id": sid, "message": {"role": "user", "content": "<task-notification>\n<task-id>bg_e2e_3</task-id>\n<status>completed</status>\n</task-notification>"}})
        send({"type": "stream_event", "session_id": sid, "event": {"type": "content_block_delta", "delta": {"type": "text_delta", "text": "bg-interruptible"}}})
        ctrl = read_line()
        if ctrl.get("type") == "control_request" and (ctrl.get("request") or {}).get("subtype") == "interrupt":
            send({"type": "control_response", "response": {"subtype": "success", "request_id": ctrl.get("request_id", ""), "response": {}}})
        send({"type": "result", "subtype": "error_during_execution", "session_id": sid, "is_error": True, "duration_ms": 18})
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

// TestClaudeNativeBackgroundAndSubagents 验证 Claude 原生 stream-json 的后台命令（含超时转后台、Monitor、子代理内后台命令）、
// 子代理实时步骤更新、TaskStop 失败恢复、多段 <task-notification> 精确销账、background 状态保护休眠，以及后台任务完成后的自启轮次闭环。
func TestClaudeNativeBackgroundAndSubagents(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	s := newTestNativeServer(t, dir, "/nonexistent-claude", "/nonexistent-codex")
	defer s.native.shutdownAll()

	var notices []Notice
	s.status.onNotice = func(n Notice) { notices = append(notices, n) }

	sid := uuid4()
	name := "cc-demo-bg"
	now := time.Now().UnixMilli()
	ch := &nativeChat{
		s:                   s,
		agent:               agentClaude,
		via:                 viaStream,
		name:                name,
		sessionID:           sid,
		cwd:                 proj,
		createdAt:           now,
		lastActive:          now,
		mode:                "default",
		seenTools:           map[string]bool{},
		seenResults:         map[string]bool{},
		activePerms:         map[string]func(){},
		dismissPerms:        map[string]func(){},
		serverPermKeys:      map[string]string{},
		cancelledServerKeys: map[string]bool{},
	}
	drv := &claudeNativeDriver{
		s:           s,
		exitedCh:    make(chan struct{}),
		cb:          ch.callbacks(),
		sid:         sid,
		cwd:         proj,
		model:       "claude-opus-5-5",
		ctrlPending: map[string]chan claudeCtrlResp{},
		subs:        map[string]*Subagent{},
	}
	ch.drv = drv
	s.native.mu.Lock()
	s.native.chats[name] = ch
	s.native.mu.Unlock()
	s.status.update(name, true, func(a *agentState) {
		*a = agentState{Agent: agentClaude, SessionID: sid, Cwd: proj, Status: "running", Since: now}
	})

	feed := func(lines ...string) {
		for _, l := range lines {
			drv.handleLine([]byte(l))
		}
	}

	// 1. 后台 Bash、前台 Bash 超时转后台、Monitor、字符串 run_in_background 的 Agent
	t0 := time.Now().UTC()
	tsAt := func(sec int) string { return t0.Add(time.Duration(sec) * time.Second).Format(time.RFC3339) }
	feed(
		`{"type":"assistant","timestamp":"`+tsAt(0)+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_bash_bg","name":"Bash","input":{"command":"sleep 120 && echo ok","description":"长任务","run_in_background":true}}]}}`,
		`{"type":"user","timestamp":"`+tsAt(1)+`","tool_use_result":{"backgroundTaskId":"bg_1"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_bash_bg","content":"Command running in background"}]}}`,
		`{"type":"assistant","timestamp":"`+tsAt(2)+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_bash_fg","name":"Bash","input":{"command":"make build","description":"编译"}}]}}`,
		`{"type":"user","timestamp":"`+tsAt(3)+`","tool_use_result":{"backgroundTaskId":"bg_2","timedOutAfterMs":120000},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_bash_fg","content":"moved to bg"}]}}`,
		`{"type":"assistant","timestamp":"`+tsAt(4)+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_mon","name":"Monitor","input":{"command":"tail -f ci.log","description":"盯 CI"}}]}}`,
		`{"type":"user","timestamp":"`+tsAt(5)+`","tool_use_result":{"taskId":"mon_1"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_mon","content":"Monitor started"}]}}`,
		`{"type":"assistant","timestamp":"`+tsAt(6)+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_agent","name":"Agent","input":{"description":"跑审查","subagent_type":"Explore","run_in_background":"true"}}]}}`,
		`{"type":"user","timestamp":"`+tsAt(7)+`","tool_use_result":{"isAsync":true,"agentId":"ag_1"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_agent","content":"Async agent launched"}]}}`,
	)

	// 2. 子代理侧链事件：实时更新父子代理 Step，并捕获子代理内部启动的后台命令
	feed(
		`{"type":"assistant","parent_tool_use_id":"tu_agent","isSidechain":true,"timestamp":"`+tsAt(8)+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_sub_bash","name":"Bash","input":{"command":"go test ./...","description":"子代理测试","run_in_background":true}}]}}`,
		`{"type":"user","parent_tool_use_id":"tu_agent","isSidechain":true,"timestamp":"`+tsAt(9)+`","tool_use_result":{"backgroundTaskId":"bg_sub_1"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_sub_bash","content":"started"}]}}`,
	)

	got := drv.refreshSubagents()
	byTool := map[string]Subagent{}
	for _, a := range got {
		byTool[a.ToolUseID] = a
	}
	if a := byTool["tu_bash_bg"]; a.Kind != "shell" || a.AgentID != "bg_1" || a.Step != "sleep 120 && echo ok" || !a.Background {
		t.Fatalf("后台 Bash 应为 Kind=shell 且带命令和 AgentID: %+v", a)
	}
	if a := byTool["tu_bash_fg"]; a.Kind != "shell" || a.AgentID != "bg_2" || a.Step != "make build" || !a.Background {
		t.Fatalf("前台转后台 Bash 应被识别为后台 shell: %+v", a)
	}
	if a := byTool["tu_mon"]; a.Kind != "shell" || a.Type != "monitor" || a.AgentID != "mon_1" || !a.Background {
		t.Fatalf("Monitor 应被识别为 monitor shell: %+v", a)
	}
	if a := byTool["tu_agent"]; a.Kind != "" || a.AgentID != "ag_1" || a.Type != "Explore" || !a.Background || !strings.Contains(a.Step, "Bash") {
		t.Fatalf("后台 Agent 应保留在跑且实时更新 Step: %+v", a)
	}
	if a := byTool["tu_sub_bash"]; a.Kind != "shell" || a.AgentID != "bg_sub_1" || a.Description != "子代理测试" {
		t.Fatalf("子代理内部启动的后台命令应被实时捕获: %+v", a)
	}

	// 3. TaskStop 失败恢复 + 多段 <task-notification>（Monitor 中途事件不误杀，bg_1 精确销账）
	feed(
		`{"type":"assistant","timestamp":"2026-12-25T08:00:10Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_stop","name":"TaskStop","input":{"task_id":"mon_1"}}]}}`,
		`{"type":"user","timestamp":"2026-12-25T08:00:11Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_stop","is_error":true,"content":"User declined"}]}}`,
		`{"type":"user","timestamp":"2026-12-25T08:00:12Z","message":{"role":"user","content":"<task-notification>\n<task-id>bg_1</task-id>\n<status>completed</status>\n</task-notification>\n<task-notification>\n<task-id>mon_1</task-id>\n<event>line 1</event>\n</task-notification>"}}`,
	)
	got = drv.refreshSubagents()
	byTool = map[string]Subagent{}
	for _, a := range got {
		byTool[a.ToolUseID] = a
	}
	if _, exists := byTool["tu_bash_bg"]; exists {
		t.Fatalf("bg_1 收到 user <task-notification> completed 后应已销账: %+v", got)
	}
	if _, exists := byTool["tu_mon"]; !exists {
		t.Fatalf("TaskStop 失败且 Monitor 仅报中间事件时不应被误杀: %+v", got)
	}
	if _, exists := byTool["tu_bash_fg"]; !exists || byTool["tu_agent"].AgentID != "ag_1" {
		t.Fatalf("其它仍在跑的后台任务不应被一锅端清掉: %+v", got)
	}

	// 4. 当前轮次收尾但后台还有活：应为 background，不得发「做完了」通知，且 sleepChat 不得休眠
	notices = nil
	feed(`{"type":"result","subtype":"success","is_error":false,"duration_ms":100}`)
	if st, _ := s.status.get(name); st.Status != "background" {
		t.Fatalf("后台还有任务时状态应切回 background，got %+v", st)
	}
	if len(notices) != 0 {
		t.Fatalf("后台还有活时不应发 done 通知: %+v", notices)
	}
	if !s.chats.hasBackground(name) {
		t.Fatal("expected hasBackground=true")
	}
	st, _ := s.status.get(name)
	if err := s.sleepChat(TmuxSession{Name: name, Used: now}, st); err != nil {
		t.Fatalf("sleepChat: %v", err)
	}
	if s.asleep(name) || !s.native.has(name) {
		t.Fatal("有后台任务时绝不能休眠杀死原生 Claude 会话")
	}

	// 5. 其余后台任务全部结束后，Claude 自启后续轮次：先切回 running，收到 result 后变 done 并发「做完了」通知
	feed(
		`{"type":"system","subtype":"task_notification","task_id":"bg_2","tool_use_id":"tu_bash_fg","status":"completed"}`,
		`{"type":"system","subtype":"task_notification","task_id":"bg_sub_1","status":"completed"}`,
		`{"type":"user","timestamp":"2026-12-25T08:00:20Z","message":{"role":"user","content":"<task-notification>\n<task-id>mon_1</task-id>\n<event>[Monitor expired after 30m]</event>\n</task-notification>\n<task-notification>\n<task-id>ag_1</task-id>\n<status>completed</status>\n</task-notification>"}}`,
	)
	if s.chats.hasBackground(name) {
		t.Fatalf("全部后台任务完成后 hasBackground 应为 false，remaining=%+v", drv.refreshSubagents())
	}
	notices = nil
	feed(
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"后台任务全部完成了。"}}}`,
	)
	if st, _ := s.status.get(name); st.Status != "running" || !s.native.isRunning(name) {
		t.Fatalf("后台自启轮次输出期间应切回 running，got %+v isRunning=%v", st, s.native.isRunning(name))
	}
	feed(
		`{"type":"assistant","timestamp":"2026-12-25T08:00:21Z","message":{"model":"claude-opus-5-5","content":[{"type":"text","text":"后台任务全部完成了。"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"duration_ms":320}`,
	)
	if st, _ := s.status.get(name); st.Status != "done" || s.native.isRunning(name) {
		t.Fatalf("后台自启轮次收到 result 后应切回 done，got %+v isRunning=%v", st, s.native.isRunning(name))
	}
	if len(notices) != 1 || notices[0].Kind != "done" {
		t.Fatalf("后台全部处理完应发 1 条 done 通知，got %+v", notices)
	}

	// 6. 端到端真实子进程流：用户轮次起后台 Bash 后收尾 → 先进入 background（不发 done 通知），
	//    随后后台完成触发自启轮次 → 最终变 done 并发 1 条 done 通知；
	//    同时验证：后台自启轮次中发新消息排队无缝接续，以及中断后台自启轮次收口为 cancelled（idle 而非 error）。
	fakeClaude, _ := writeFakeClaudeStreamBin(t, dir, s.cfg.ClaudeDir, proj)
	s2 := newTestNativeServer(t, dir, fakeClaude, "/nonexistent-codex")
	defer s2.native.shutdownAll()
	var e2eNotices []Notice
	var noticeMu = &sync.Mutex{}
	s2.status.onNotice = func(n Notice) {
		noticeMu.Lock()
		e2eNotices = append(e2eNotices, n)
		noticeMu.Unlock()
	}
	info, err := s2.startChat(ChatStart{Agent: agentClaude, Project: "demo", PermissionMode: "default"})
	if err != nil {
		t.Fatalf("startChat e2e: %v", err)
	}
	// 6a. 普通无后台轮次必须以 done 收尾（校验 runOneTurn ctxCancelled 采集顺序）
	if err := s2.chats.send(info.ID, "normal hello", nil, false); err != nil {
		t.Fatalf("send normal hello: %v", err)
	}
	waitChatStatus(t, s2, info.ID, "done")
	noticeMu.Lock()
	e2eNotices = nil
	noticeMu.Unlock()

	// 6b. 后台任务起→background→自启轮次→done
	if err := s2.chats.send(info.ID, "SPAWN_BG_THEN_END", nil, false); err != nil {
		t.Fatalf("send SPAWN_BG_THEN_END: %v", err)
	}
	waitChatStatus(t, s2, info.ID, "background")
	noticeMu.Lock()
	midNotices := len(e2eNotices)
	noticeMu.Unlock()
	if midNotices != 0 {
		t.Fatalf("后台任务未完成时不应提前发 done 通知: %+v", e2eNotices)
	}
	waitChatStatus(t, s2, info.ID, "done")
	noticeMu.Lock()
	finalNotices := append([]Notice(nil), e2eNotices...)
	noticeMu.Unlock()
	if len(finalNotices) != 1 || finalNotices[0].Kind != "done" {
		t.Fatalf("后台自启轮次完成后应发 1 条 done 通知，got %+v", finalNotices)
	}

	// 6c. 后台自启轮次运行期间发新消息：必须进入队列且在 onBgTurnDone 后无缝接续执行
	rm2 := s2.chats.room(info.ID)
	rm2.mu.Lock()
	entriesBefore6c := len(rm2.entries)
	rm2.mu.Unlock()
	if err := s2.chats.send(info.ID, "SPAWN_BG_SLOW_FOLLOWUP", nil, false); err != nil {
		t.Fatalf("send SPAWN_BG_SLOW_FOLLOWUP: %v", err)
	}
	waitChatStatus(t, s2, info.ID, "background")
	waitChatStatus(t, s2, info.ID, "running")
	if err := s2.chats.send(info.ID, "queued during bg", nil, false); err != nil {
		t.Fatalf("send queued during bg: %v", err)
	}
	if q := s2.chats.nativeStreamQueuedMsgs(info.ID); len(q) != 1 {
		t.Fatalf("expected 1 queued msg during Claude bgTurn, got %+v", q)
	}
	waitChatStatus(t, s2, info.ID, "done")
	rm2.mu.Lock()
	sawBgDone, sawQueuedUser, sawQueuedReply := false, false, false
	for _, e := range rm2.entries[entriesBefore6c:] {
		for _, b := range e.Blocks {
			if e.Role == "assistant" && b.T == "text" && b.Text == "bg-done" {
				sawBgDone = true
			}
			if e.Role == "user" && b.T == "text" && b.Text == "queued during bg" {
				sawQueuedUser = true
			}
			if sawQueuedUser && e.Role == "assistant" && b.T == "text" && strings.HasPrefix(b.Text, "Hello ") {
				sawQueuedReply = true
			}
		}
	}
	rm2.mu.Unlock()
	if !sawBgDone || !sawQueuedUser || !sawQueuedReply {
		t.Fatalf("queued message during bgTurn must run cleanly after bgTurn finishes: sawBgDone=%v sawQueuedUser=%v sawQueuedReply=%v", sawBgDone, sawQueuedUser, sawQueuedReply)
	}

	// 6d. 中断活跃的后台自启轮次：error_during_execution 必须归一为 cancelled（idle），不得报 error 或发错误通知
	noticeMu.Lock()
	e2eNotices = nil
	noticeMu.Unlock()
	if err := s2.chats.send(info.ID, "SPAWN_BG_INTERRUPT", nil, false); err != nil {
		t.Fatalf("send SPAWN_BG_INTERRUPT: %v", err)
	}
	waitChatStatus(t, s2, info.ID, "background")
	waitChatStatus(t, s2, info.ID, "running")
	if _, err := s2.chats.interrupt(info.ID); err != nil {
		t.Fatalf("interrupt bgTurn: %v", err)
	}
	waitChatStatus(t, s2, info.ID, "idle")
	noticeMu.Lock()
	intNotices := append([]Notice(nil), e2eNotices...)
	noticeMu.Unlock()
	for _, n := range intNotices {
		if n.Kind == "error" {
			t.Fatalf("中断后台自启轮次不应发 error 通知: %+v", intNotices)
		}
	}

	// 7. 边界回归验证：
	//   - 普通前台 Bash 输出含 {"task_id":"build123"} 绝不能误翻为后台命令
	//   - 磁盘历史 subagents/agent-*.jsonl 中的旧后台 Bash 绝不能被恢复复活
	//   - 子代理侧链的 system/thinking_tokens 绝不能把主会话拖进 bgTurn(running)
	//   - 已 finalized 任务收到失败 TaskStop 或迟到 tool_result 绝不复活
	//   - 存活进程超过 15 分钟无新输出的子代理绝不被 agentStale 误淘汰
	//   - 状态滞后为 done 时，只要仍有后台任务，sleepChat 仍拒绝休眠
	histDir := filepath.Join(filepath.Dir(drv.transcriptPath()), sid, "subagents")
	if err := os.MkdirAll(histDir, 0o755); err != nil {
		t.Fatal(err)
	}
	histSide := `{"type":"assistant","isSidechain":true,"timestamp":"` + tsAt(-300) + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_old_hist","name":"Bash","input":{"command":"sleep 999","run_in_background":true}}]}}` + "\n" +
		`{"type":"user","isSidechain":true,"timestamp":"` + tsAt(-299) + `","toolUseResult":{"backgroundTaskId":"bg_old_hist"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_old_hist","content":"started"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(histDir, "agent-old1.jsonl"), []byte(histSide), 0o600); err != nil {
		t.Fatal(err)
	}
	feed(
		// 普通前台 Bash 输出含 task_id JSON、带前缀或无前缀的 grep 历史启动文案，无 tool_use_result 对象，均绝不误翻为后台命令
		`{"type":"assistant","timestamp":"`+tsAt(30)+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_fg_json","name":"Bash","input":{"command":"curl /api/task"}}]}}`,
		`{"type":"user","timestamp":"`+tsAt(31)+`","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_fg_json","content":"{\"task_id\":\"build123\"}"}]}}`,
		`{"type":"assistant","timestamp":"`+tsAt(31)+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_fg_grep","name":"Bash","input":{"command":"grep -n running log.txt"}}]}}`,
		`{"type":"user","timestamp":"`+tsAt(31)+`","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_fg_grep","content":"log.txt:65: Command running in background with ID: bg_old."}]}}`,
		`{"type":"assistant","timestamp":"`+tsAt(31)+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_fg_grep_plain","name":"Bash","input":{"command":"grep running log.txt"}}]}}`,
		`{"type":"user","timestamp":"`+tsAt(31)+`","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_fg_grep_plain","content":"Command running in background with ID: bg_old. Output is being written to a log."}]}}`,
		// 重复（含跨代 A→完→B→完→迟到 A）SendMessage(resumedAgentId) 回执绝不能复活已终结子代理，仅全新调用 ID 才能再次唤醒
		`{"type":"user","timestamp":"`+tsAt(32)+`","tool_use_result":{"resumedAgentId":"ag_dup_resume"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_send_1","content":"resumed"}]}}`,
		`{"type":"system","subtype":"task_notification","task_id":"ag_dup_resume","status":"completed"}`,
		`{"type":"user","timestamp":"`+tsAt(32)+`","tool_use_result":{"resumedAgentId":"ag_dup_resume"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_send_1","content":"resumed"}]}}`,
		`{"type":"user","timestamp":"`+tsAt(32)+`","tool_use_result":{"resumedAgentId":"ag_dup_resume"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_send_2","content":"resumed again"}]}}`,
		`{"type":"system","subtype":"task_notification","task_id":"ag_dup_resume","status":"completed"}`,
		`{"type":"user","timestamp":"`+tsAt(32)+`","tool_use_result":{"resumedAgentId":"ag_dup_resume"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_send_1","content":"stale A replay"}]}}`,
		// 迟到的已完成任务再次遭遇失败 TaskStop / 迟到 tool_result 不复活
		`{"type":"assistant","timestamp":"`+tsAt(32)+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_late_bg","name":"Bash","input":{"command":"sleep 5","run_in_background":true}}]}}`,
		`{"type":"system","subtype":"task_started","task_id":"bg_late","tool_use_id":"tu_late_bg","task_type":"bash"}`,
		`{"type":"assistant","timestamp":"`+tsAt(33)+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_stop_late","name":"TaskStop","input":{"task_id":"bg_late"}}]}}`,
		`{"type":"system","subtype":"task_notification","task_id":"bg_late","tool_use_id":"tu_late_bg","status":"completed"}`,
		`{"type":"user","timestamp":"`+tsAt(34)+`","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_stop_late","is_error":true,"content":"already stopped"}]}}`,
		`{"type":"user","timestamp":"`+tsAt(35)+`","tool_use_result":{"backgroundTaskId":"bg_late"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_late_bg","content":"Command running in background"}]}}`,
		// 仅含 task_id 的终态通知早于 tool_result 到达（无 task_started）：墓碑记录合并后绝不复活
		`{"type":"assistant","timestamp":"`+tsAt(36)+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_early_end","name":"Bash","input":{"command":"echo fast","run_in_background":true}}]}}`,
		`{"type":"system","subtype":"task_notification","task_id":"bg_early_end","status":"completed"}`,
		`{"type":"user","timestamp":"`+tsAt(37)+`","tool_use_result":{"backgroundTaskId":"bg_early_end"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_early_end","content":"Command running in background"}]}}`,
	)
	if subs := drv.refreshSubagents(); len(subs) != 0 {
		t.Fatalf("前台 JSON/grep 输出、历史磁盘子代理、已终结及早到墓碑任务均不得出现在活跃列表: %+v", subs)
	}

	// 子代理侧链 system/thinking_tokens 以及迟到/重复 tool_result 均不得把空闲主会话拉回 running/bgTurn
	feed(`{"type":"result","subtype":"success","is_error":false,"duration_ms":10}`)
	s.status.update(name, false, func(a *agentState) { a.Status = "done" })
	feed(
		`{"type":"system","subtype":"thinking_tokens","parent_tool_use_id":"tu_agent","isSidechain":true}`,
		`{"type":"user","timestamp":"`+tsAt(38)+`","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_fg_json","content":"dup result"}]}}`,
		`{"type":"user","timestamp":"`+tsAt(39)+`","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_stray_late","content":"stray late result"}]}}`,
	)
	if st, _ := s.status.get(name); st.Status != "done" || s.native.isRunning(name) {
		t.Fatalf("子代理 thinking_tokens 或迟到/重复 tool_result 不得把主会话置为 running: st=%+v isRunning=%v", st, s.native.isRunning(name))
	}

	// 零 token 后台自启轮次（即便 status.sync 已将状态从 background 翻成 done）收到 result 仍须完整收尾并发 1 条 done 通知；
	// 且主会话收到 <task-notification> user 消息（首 token 到达前）即刻进入 bgTurn(running)，消除 TTFT 竞态窗。
	notices = nil
	s.status.update(name, false, func(a *agentState) { a.Status = "done" })
	feed(`{"type":"result","subtype":"success","is_error":false,"duration_ms":5}`)
	if len(notices) != 1 || notices[0].Kind != "done" {
		t.Fatalf("零 token 后台自启轮次收到 result 后仍应完成收尾并发 done 通知: %+v", notices)
	}
	s.status.update(name, false, func(a *agentState) { a.Status = "background" })
	feed(`{"type":"user","timestamp":"` + tsAt(40) + `","message":{"role":"user","content":"<task-notification>\n<task-id>bg_ttft</task-id>\n<status>completed</status>\n</task-notification>"}}`)
	if st, _ := s.status.get(name); st.Status != "running" || !s.native.isRunning(name) {
		t.Fatalf("主会话收到 <task-notification> user 消息后应在首 token 到达前即进入 running/bgTurn: st=%+v isRunning=%v", st, s.native.isRunning(name))
	}
	feed(`{"type":"result","subtype":"success","is_error":false,"duration_ms":5}`)
	if s.native.isRunning(name) {
		t.Fatal("bgTurn 收到 result 后应释放忙态")
	}

	// background 态下后台子代理发起权限审批（无主轮次在跑）：批准后必须恢复为 background 且不得误置 bgTurn=true
	s.status.update(name, false, func(a *agentState) { a.Status = "background" })
	permDone := make(chan struct{})
	go func() {
		defer close(permDone)
		ch.onPermission(nativePermRequest{
			ServerKey: "srv-sub-bg-1",
			Tool:      "Bash",
			Input:     []byte(`{"command":"ls"}`),
			Respond:   func(PermissionAnswer) error { return nil },
		})
	}()
	rmBg := s.chats.room(name)
	bgPerm := waitPendingPerm(t, rmBg)
	if err := s.chats.respond(name, PermissionAnswer{ID: bgPerm.ID, Choice: "allow"}); err != nil {
		t.Fatalf("respond bg subagent perm: %v", err)
	}
	<-permDone
	if st, _ := s.status.get(name); st.Status != "background" || s.native.isRunning(name) {
		t.Fatalf("background 态下后台子代理审批结束后必须恢复为 background 且 bgTurn=false: st=%+v isRunning=%v", st, s.native.isRunning(name))
	}

	// 存活进程中超过 15 分钟静默的后台子代理绝不被误淘汰，且即使状态滞后为 done 也不允许 sleepChat 休眠
	old20m := time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	feed(
		`{"type":"assistant","timestamp":"`+old20m+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_long_ag","name":"Agent","input":{"description":"长任务分析","subagent_type":"Explore","run_in_background":true}}]}}`,
		`{"type":"user","timestamp":"`+old20m+`","tool_use_result":{"isAsync":true,"agentId":"ag_long_20m"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_long_ag","content":"Async agent launched"}]}}`,
	)
	drv.mu.Lock()
	drv.subs["tu_long_ag"].UpdatedAt = time.Now().Add(-20 * time.Minute).UnixMilli()
	drv.mu.Unlock()
	if subs := drv.refreshSubagents(); len(subs) != 1 || subs[0].AgentID != "ag_long_20m" {
		t.Fatalf("存活进程超过 15 分钟静默的子代理绝不能被 agentStale 淘汰: %+v", subs)
	}
	s.status.update(name, false, func(a *agentState) { a.Status = "done" })
	stStale, _ := s.status.get(name)
	if err := s.sleepChat(TmuxSession{Name: name, Used: now}, stStale); err != nil {
		t.Fatalf("sleepChat with stale done status: %v", err)
	}
	if s.asleep(name) || !s.native.has(name) {
		t.Fatal("即使状态滞后为 done，只要 hasBackground=true 就绝不能休眠")
	}
}

// TestCodexNativeSubagents 验证 Codex 原生 app-server 在 spawnAgent item/completed 后不会把子代理瞬间删掉，
// 能联合磁盘 rollout 显示实时步骤与角色，点开子代理过程可用，且完成后干净退场。
func TestCodexNativeSubagents(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "demo")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	s := newTestNativeServer(t, dir, "/nonexistent-claude", "/nonexistent-codex")
	defer s.native.shutdownAll()

	const parentID = "11111111-2222-4333-8444-555555555555"
	const childID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	day := filepath.Join(s.cfg.CodexDir, "sessions", "2026", "12", "25")
	if err := os.MkdirAll(day, 0o755); err != nil {
		t.Fatal(err)
	}
	childPath := filepath.Join(day, "rollout-2026-12-25T10-00-01-"+childID+".jsonl")

	name := "cx-demo-sub"
	now := time.Now().UnixMilli()
	ch := &nativeChat{
		s:                   s,
		agent:               agentCodex,
		via:                 viaAppServer,
		name:                name,
		sessionID:           parentID,
		cwd:                 proj,
		createdAt:           now,
		lastActive:          now,
		mode:                codexDefaultMode,
		seenTools:           map[string]bool{},
		seenResults:         map[string]bool{},
		activePerms:         map[string]func(){},
		dismissPerms:        map[string]func(){},
		serverPermKeys:      map[string]string{},
		cancelledServerKeys: map[string]bool{},
	}
	drv := &codexNativeDriver{
		s:          s,
		exitedCh:   make(chan struct{}),
		cb:         ch.callbacks(),
		cwd:        proj,
		threadID:   parentID,
		model:      "gpt-6-luna",
		mode:       codexDefaultMode,
		pending:    map[string]chan codexNativeRPCEnv{},
		collabSubs: map[string]*codexSub{},
		collabDone: map[string]bool{},
		knownSubs:  map[string]*codexKnownSub{},
		liveCalls:  map[string]*Subagent{},
	}
	ch.drv = drv
	s.native.mu.Lock()
	s.native.chats[name] = ch
	s.native.mu.Unlock()
	s.status.update(name, true, func(a *agentState) {
		*a = agentState{Agent: agentCodex, SessionID: parentID, Cwd: proj, Status: "running", Since: now}
	})

	// 1. spawnAgent item/started → item/completed（此时子代理 rollout 尚未落盘，面板持续展示，且点开详情返回空页 200 而非 404）
	drv.handleNotification("item/started", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_spawn_1","tool":"spawnAgent","prompt":"审查 auth.go"}}`))
	if subs := drv.refreshSubagents(); len(subs) != 1 || subs[0].ToolUseID != "call_spawn_1" || !subs[0].Background {
		t.Fatalf("spawnAgent started 应立即显示: %+v", subs)
	}
	drv.handleNotification("item/completed", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_spawn_1","tool":"spawnAgent","prompt":"审查 auth.go","receiverThreadIds":["`+childID+`"],"agentsStates":{"`+childID+`":{"status":"running"}}}}`))
	if subs := drv.refreshSubagents(); len(subs) != 1 || subs[0].AgentID != childID || subs[0].ToolUseID != "call_spawn_1" || !subs[0].Background {
		t.Fatalf("spawnAgent completed 后子代理仍在跑，绝不能删除: %+v", subs)
	}
	recEarly := httptest.NewRecorder()
	s.writeAgent(recEarly, httptest.NewRequest(http.MethodGet, "/api/chats/"+name+"/agent?tool=call_spawn_1", nil), agentCodex, parentID, "", proj)
	if recEarly.Code != http.StatusOK {
		t.Fatalf("子代理刚派出尚未落盘时 writeCodexAgent 应返回 200 空页而非 404: code=%d body=%s", recEarly.Code, recEarly.Body.String())
	}
	// 其他会话绝不能串查到当前会话的 call_spawn_1
	recOther := httptest.NewRecorder()
	s.writeAgent(recOther, httptest.NewRequest(http.MethodGet, "/api/chats/other/agent?tool=call_spawn_1", nil), agentCodex, "99999999-9999-4999-8999-999999999999", "", proj)
	if recOther.Code != http.StatusNotFound {
		t.Fatalf("跨会话按相同 toolId 查子代理不应串号: code=%d body=%s", recOther.Code, recOther.Body.String())
	}

	// wait / sendInput started 不应伪装成新子代理；若 spawnAgent 在中断时未收 item/completed，turn/completed 必须清理 liveCalls
	drv.handleNotification("item/started", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_wait_1","tool":"wait"}}`))
	drv.handleNotification("item/started", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_send_1","tool":"sendInput"}}`))
	if subs := drv.refreshSubagents(); len(subs) != 1 {
		t.Fatalf("wait/sendInput started 不应额外制造假子代理条目: %+v", subs)
	}
	drv.handleNotification("item/started", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_interrupted_spawn","tool":"spawnAgent","prompt":"会被中断"}}`))
	if subs := drv.refreshSubagents(); len(subs) != 2 {
		t.Fatalf("interrupted spawn started should appear transiently: %+v", subs)
	}
	drv.handleNotification("turn/completed", []byte(`{"threadId":"`+parentID+`","turn":{"id":"t_int","status":"interrupted"}}`))
	if subs := drv.refreshSubagents(); len(subs) != 1 || subs[0].AgentID != childID {
		t.Fatalf("turn/completed 应清理未闭合的 liveCalls，仅保留已派出的 childID: %+v", subs)
	}

	// 2. 子代理 rollout 仅写 session_meta（pendingInit 超过 15 秒）不得被提前淘汰
	pendingDoc := `{"type":"session_meta","payload":{"id":"` + childID + `","cwd":` + dshJSONStr(proj) + `,"originator":"codex-tui","timestamp":"2026-12-25T02:00:01Z","source":{"subagent":{"thread_spawn":{"parent_thread_id":"` + parentID + `","agent_nickname":"Reviewer","agent_role":"explorer"}}}}}` + "\n"
	if err := os.WriteFile(childPath, []byte(pendingDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	oldPending := time.Now().Add(-30 * time.Second)
	_ = os.Chtimes(childPath, oldPending, oldPending)
	drv.mu.Lock()
	drv.knownSubs[childID].sub.StartedAt = oldPending.UnixMilli()
	drv.mu.Unlock()
	drv.invalidateCache(s)
	if subs := drv.refreshSubagents(); len(subs) != 1 || subs[0].AgentID != childID {
		t.Fatalf("pendingInit 超过 10s 但尚无终结证据的子代理绝不能被淘汰: %+v", subs)
	}

	// 3. 子代理 rollout 落盘并在跑：refreshSubagents 自动融合磁盘 Role / Name / 实时 Step，且 writeAgent 按 tool 能查到记录
	childDoc := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"` + childID + `","cwd":` + dshJSONStr(proj) + `,"originator":"codex-tui","timestamp":"2026-12-25T02:00:01Z","source":{"subagent":{"thread_spawn":{"parent_thread_id":"` + parentID + `","agent_nickname":"Reviewer","agent_role":"explorer"}}}}}`,
		`{"timestamp":"2026-12-25T02:00:02Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"timestamp":"2026-12-25T02:00:03Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","text":"审查 auth.go"}}}`,
		`{"timestamp":"2026-12-25T02:00:04Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a1","text":"正在核对 token 校验"}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(childPath, []byte(childDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	drv.invalidateCache(s)

	if !s.chats.hasBackground(name) {
		t.Fatal("子代理仍在跑时 hasBackground 必须为 true")
	}
	subs := drv.refreshSubagents()
	if len(subs) != 1 || subs[0].ToolUseID != "call_spawn_1" || subs[0].AgentID != childID || subs[0].Description != "Reviewer" || subs[0].Type != "explorer" {
		t.Fatalf("应融合磁盘子代理元信息与步骤: %+v", subs)
	}

	// 主会话 rollout 尚未有记录时，仍能通过活跃原生驱动按 tool=call_spawn_1 打开子代理过程
	rec := httptest.NewRecorder()
	s.writeAgent(rec, httptest.NewRequest(http.MethodGet, "/api/chats/"+name+"/agent?tool=call_spawn_1", nil), agentCodex, parentID, "", proj)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "正在核对 token 校验") {
		t.Fatalf("writeCodexAgent 应能按原生 toolUseId 读取子代理记录: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. 第 1 轮结束后 background → done 并补发 1 条 done 通知；随后毫秒级 sendInput 二次唤醒（不回拨时间戳），
	//    即使磁盘 rollout 仍停留在第 1 轮刚写入的 task_complete 或第 2 轮先写 turn_context 推高 f.mtime，也绝不被误淘汰。
	var codexNotices []Notice
	s.status.onNotice = func(n Notice) { codexNotices = append(codexNotices, n) }
	s.status.update(name, false, func(a *agentState) { a.Status = "background" })
	r1DoneTS := time.Now().UTC().Format(time.RFC3339Nano)
	round1DoneDoc := childDoc + `{"timestamp":"` + r1DoneTS + `","type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}` + "\n"
	if err := os.WriteFile(childPath, []byte(round1DoneDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	drv.handleNotification("item/completed", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_wait_1","tool":"wait","receiverThreadIds":["`+childID+`"],"agentsStates":{"`+childID+`":{"status":"completed","message":"检查完成"}}}}`))
	if s.chats.hasBackground(name) || len(drv.refreshSubagents()) != 0 {
		t.Fatalf("子代理完成后应清空列表且 hasBackground=false: %+v", drv.refreshSubagents())
	}
	if st, _ := s.status.get(name); st.Status != "done" {
		t.Fatalf("Codex 后台子代理全部完成后应从 background 切回 done，got %+v", st)
	}
	if len(codexNotices) != 1 || codexNotices[0].Kind != "done" {
		t.Fatalf("Codex 后台子代理全部完成后应发 1 条 done 通知，got %+v", codexNotices)
	}

	// sendInput 毫秒级紧接二次唤醒：先收到 item/started 预采样第 1 轮基线，即使第 1 轮 task_complete 就在 0–500ms 前、
	// 且回包 agentsStates 仍带上一轮旧 completed，都不应秒杀刚唤醒的代理
	time.Sleep(5 * time.Millisecond)
	drv.handleNotification("item/started", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_send_2","tool":"sendInput","prompt":"继续补测","receiverThreadIds":["`+childID+`"]}}`))
	drv.handleNotification("item/completed", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_send_2","tool":"sendInput","prompt":"继续补测","receiverThreadIds":["`+childID+`"],"agentsStates":{"`+childID+`":{"status":"completed"}}}}`))
	if subs := drv.refreshSubagents(); len(subs) != 1 || subs[0].AgentID != childID || subs[0].ToolUseID != "call_spawn_1" {
		t.Fatalf("sendInput 毫秒级二次唤醒后必须清 collabDone 且不受第 1 轮刚写入的 task_complete 误淘汰: %+v", subs)
	}
	// 第 2 轮先写 turn_context（推高 f.mtime 但尚未写 task_started，live.open 仍为 false）也不得冒充终态误杀
	turnCtxDoc := round1DoneDoc + `{"timestamp":"` + time.Now().Add(50*time.Millisecond).UTC().Format(time.RFC3339Nano) + `","type":"turn_context","payload":{"model":"gpt-6-luna"}}` + "\n"
	if err := os.WriteFile(childPath, []byte(turnCtxDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	drv.invalidateCache(s)
	if subs := drv.refreshSubagents(); len(subs) != 1 || subs[0].AgentID != childID {
		t.Fatalf("第 2 轮仅写 turn_context 推高 f.mtime 不得借第 1 轮旧 task_complete 误淘汰: %+v", subs)
	}
	// 第 2 轮真正写入新的 task_complete（晚于基线与唤醒时间）后正常退场
	r2DoneDoc := turnCtxDoc + `{"timestamp":"` + time.Now().Add(200*time.Millisecond).UTC().Format(time.RFC3339Nano) + `","type":"event_msg","payload":{"type":"task_complete","turn_id":"t2"}}` + "\n"
	if err := os.WriteFile(childPath, []byte(r2DoneDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	drv.invalidateCache(s)
	if subs := drv.refreshSubagents(); len(subs) != 0 {
		t.Fatalf("第 2 轮真正写出新 task_complete 后应干净退场: %+v", subs)
	}
	// 极速第 3 轮：item/started 预采样第 2 轮基线后，子线程在 item/completed 到达之前就已写出第 3 轮 task_complete，
	// 基线绝不吞掉第 3 轮新终态，item/completed 后立即识别为已结束
	drv.handleNotification("item/started", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_send_fast3","tool":"sendInput","prompt":"极速第三轮","receiverThreadIds":["`+childID+`"]}}`))
	r3DoneDoc := r2DoneDoc + `{"timestamp":"` + time.Now().Add(400*time.Millisecond).UTC().Format(time.RFC3339Nano) + `","type":"event_msg","payload":{"type":"task_complete","turn_id":"t3"}}` + "\n"
	if err := os.WriteFile(childPath, []byte(r3DoneDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	drv.invalidateCache(s)
	drv.handleNotification("item/completed", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_send_fast3","tool":"sendInput","prompt":"极速第三轮","receiverThreadIds":["`+childID+`"]}}`))
	if subs := drv.refreshSubagents(); len(subs) != 0 {
		t.Fatalf("item/started 预采样基线后，在 item/completed 前已落盘的新终态必须立即识别退场，绝不被吞掉: %+v", subs)
	}
	// 预采样瞬间并发落盘（turnAt >= item/started 的 now）：预采样同样跳过该未来/本代终态，绝不吞作旧基线
	r4DoneDoc := r3DoneDoc + `{"timestamp":"` + time.Now().Add(800*time.Millisecond).UTC().Format(time.RFC3339Nano) + `","type":"event_msg","payload":{"type":"task_complete","turn_id":"t4"}}` + "\n"
	if err := os.WriteFile(childPath, []byte(r4DoneDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	drv.invalidateCache(s)
	drv.handleNotification("item/started", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_send_fast4","tool":"sendInput","prompt":"并发落盘第四轮","receiverThreadIds":["`+childID+`"]}}`))
	drv.handleNotification("item/completed", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_send_fast4","tool":"sendInput","prompt":"并发落盘第四轮","receiverThreadIds":["`+childID+`"]}}`))
	if subs := drv.refreshSubagents(); len(subs) != 0 {
		t.Fatalf("预采样瞬间并发落盘的本代终态（turnAt >= now）绝不可记为旧基线导致永久残留: %+v", subs)
	}
	// 再次唤醒后 closeAgent（即便回包夹带滞后 running）也必须彻底关闭不复活
	drv.handleNotification("item/completed", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_send_5","tool":"sendInput","prompt":"第五轮","receiverThreadIds":["`+childID+`"]}}`))
	drv.handleNotification("item/completed", []byte(`{"threadId":"`+parentID+`","item":{"type":"collabAgentToolCall","id":"call_close_1","tool":"closeAgent","receiverThreadIds":["`+childID+`"],"agentsStates":{"`+childID+`":{"status":"running"}}}}`))
	if s.chats.hasBackground(name) || len(drv.refreshSubagents()) != 0 {
		t.Fatalf("closeAgent 后子代理应退场且不被滞后 running 复活: %+v", drv.refreshSubagents())
	}
}
