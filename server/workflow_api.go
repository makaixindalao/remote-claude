package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// 工作流 REST API 与单一 WebSocket 实时事件通道（GET /ws/workflows?taskId=）。
// 使用 WebSocket 绕开全局 gzipAPI 缓冲，自动透传多机 /n/<node>/ws/workflows，且不占用 HTTP/1.1 并发连接池。

type wfWSClient struct {
	taskID string // 空 = 订阅总览全部任务
	ch     chan []byte
}

type wfWSHub struct {
	mu      sync.Mutex
	clients map[*wfWSClient]struct{}
}

func newWfWSHub() *wfWSHub {
	return &wfWSHub{clients: map[*wfWSClient]struct{}{}}
}

func (h *wfWSHub) subscribe(taskID string) *wfWSClient {
	c := &wfWSClient{taskID: taskID, ch: make(chan []byte, 64)}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return c
}

func (h *wfWSHub) unsubscribe(c *wfWSClient) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

func (h *wfWSHub) broadcast(ev WorkflowEvent) {
	rawFull, err := json.Marshal(ev)
	if err != nil {
		return
	}
	var rawOverview []byte
	summaryOnly := false
	switch ev.Kind {
	case "task.deleted":
		rawOverview = rawFull
	case "task.updated":
		if m, ok := ev.Payload.(map[string]any); ok {
			if sum, ok := m["summary"]; ok {
				ov := ev
				ov.Payload = map[string]any{"summary": sum}
				rawOverview, _ = json.Marshal(ov)
				if _, hasTask := m["task"]; !hasTask {
					summaryOnly = true
				}
			}
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		var payload []byte
		if c.taskID == "" {
			if len(rawOverview) == 0 {
				continue
			}
			payload = rawOverview
		} else {
			if c.taskID != ev.TaskID || summaryOnly {
				continue
			}
			payload = rawFull
		}
		select {
		case c.ch <- payload:
		default:
			// 慢消费者丢弃旧帧，保持实时性
			select {
			case <-c.ch:
			default:
			}
			select {
			case c.ch <- payload:
			default:
			}
		}
	}
}

func (s *Server) handleWorkflowPresetsGet(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	writeJSON(w, map[string]any{
		"project":                 project,
		"inherited":               project != "" && !s.hasProjectWorkflowPreset(project),
		"preset":                  s.workflowPreset(project),
		"agyAllowCommands":        s.workflowAgyAllowCommands(),
		"agyBuiltInAllowCommands": agyPlanBuiltInAllowCommands(),
		"agents":                  s.availableAgents(),
		"useReclaude":             s.settings.get().UseReclaude,
	})
}

func (s *Server) handleWorkflowPresetsSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project          string               `json:"project"`
		Reset            bool                 `json:"reset"`
		ApplyToActive    bool                 `json:"applyToActive"`
		Preset           WorkflowPresetConfig `json:"preset"`
		AgyAllowCommands *[]string            `json:"agyAllowCommands,omitempty"`
		AgyAllowAdd      []string             `json:"agyAllowAdd,omitempty"`
		AgyAllowRemove   []string             `json:"agyAllowRemove,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	if body.Reset && body.Project != "" {
		if err := s.deleteProjectWorkflowPreset(body.Project); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		effective := s.workflowPreset(body.Project)
		synced := 0
		if body.ApplyToActive && s.workflows != nil {
			synced = s.workflows.syncActiveWorkflowPresets(body.Project, effective)
		}
		writeJSON(w, map[string]any{
			"ok":                      true,
			"preset":                  effective,
			"inherited":               true,
			"syncedTasks":             synced,
			"agyAllowCommands":        s.workflowAgyAllowCommands(),
			"agyBuiltInAllowCommands": agyPlanBuiltInAllowCommands(),
		})
		return
	}
	var cleanedAllow, cleanedAdd, cleanedRemove []string
	if body.AgyAllowCommands != nil {
		var err error
		cleanedAllow, err = normalizeAgyAllowRules(*body.AgyAllowCommands)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "AGY 白名单配置无效: "+err.Error())
			return
		}
	} else if len(body.AgyAllowAdd) > 0 || len(body.AgyAllowRemove) > 0 {
		var err error
		if cleanedAdd, err = normalizeAgyAllowRules(body.AgyAllowAdd); err != nil {
			writeErr(w, http.StatusBadRequest, "AGY 白名单新增规则无效: "+err.Error())
			return
		}
		if cleanedRemove, err = normalizeAgyAllowRules(body.AgyAllowRemove); err != nil {
			writeErr(w, http.StatusBadRequest, "AGY 白名单移除规则无效: "+err.Error())
			return
		}
	}
	saved, err := s.saveWorkflowPreset(body.Project, body.Preset)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	allowOut := s.workflowAgyAllowCommands()
	if body.AgyAllowCommands != nil {
		allowOut, err = s.saveWorkflowAgyAllowCommands(cleanedAllow)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else if len(cleanedAdd) > 0 || len(cleanedRemove) > 0 {
		allowOut, err = s.patchWorkflowAgyAllowCommands(cleanedAdd, cleanedRemove)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	synced := 0
	if body.ApplyToActive && s.workflows != nil {
		synced = s.workflows.syncActiveWorkflowPresets(body.Project, saved)
	}
	writeJSON(w, map[string]any{
		"ok":                      true,
		"preset":                  saved,
		"inherited":               false,
		"syncedTasks":             synced,
		"agyAllowCommands":        allowOut,
		"agyBuiltInAllowCommands": agyPlanBuiltInAllowCommands(),
	})
}

func (s *Server) handleWorkflowsList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := q.Get("filter")
	switch filter {
	case "", "all", "active", "archived":
	default:
		writeErr(w, http.StatusBadRequest, "筛选参数不对")
		return
	}
	list := s.workflows.store.list(q.Get("project"), q.Get("status"), filter)
	writeJSON(w, map[string]any{"tasks": list})
}

func (s *Server) handleWorkflowCreate(w http.ResponseWriter, r *http.Request) {
	if onWindows {
		writeErr(w, http.StatusBadRequest, "Windows 机器上还不能跑编排任务，换一台机器")
		return
	}
	var req CreateWorkflowReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	task, err := s.workflows.createTask(ctx, req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, task)
}

func (s *Server) handleWorkflowGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	task, ok := s.workflows.store.get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个工作流任务")
		return
	}
	if task.Status == wfTaskAwaitingMerge && task.ProjectPath != "" && task.BaseBranch != "" && task.BaseBranch != "HEAD" {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		if cur, err := s.workflows.git.refSHA(ctx, task.ProjectPath, task.BaseBranch); err == nil && cur != "" {
			task.CurrentBaseSHA = cur
		}
		cancel()
	}
	writeJSON(w, task)
}

func (s *Server) handleWorkflowArchive(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Archived *bool `json:"archived"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil || body.Archived == nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	task, err := s.workflows.archiveTask(id, *body.Archived)
	if err != nil {
		code := http.StatusConflict
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, task)
}

func (s *Server) handleWorkflowDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cleanup := r.URL.Query().Get("cleanup") == "1"
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cleanupWarn, err := s.workflows.deleteTask(ctx, id, cleanup)
	if err != nil {
		code := http.StatusConflict
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	resp := map[string]any{"ok": true}
	if cleanupWarn != "" {
		resp["cleanupWarning"] = cleanupWarn
	}
	writeJSON(w, resp)
}

func (s *Server) handleWorkflowMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Channel string `json:"channel"`
		Text    string `json:"text"`
		Mode    string `json:"mode"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	task, err := s.workflows.sendChannelMessageWithMode(id, body.Channel, body.Text, body.Mode)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, task)
}

func (s *Server) handleWorkflowConfirmSpec(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req ConfirmSpecReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	task, err := s.workflows.confirmSpec(id, req)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, task)
}

func (s *Server) handleWorkflowApprovePlan(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req ApprovePlanReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	task, err := s.workflows.approvePlan(ctx, id, req)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, task)
}

func (s *Server) handleWorkflowControl(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	task, err := s.workflows.controlTask(id, body.Action)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, task)
}

// handleWorkflowRoles 任务进行中更换角色的 CLI / 模型，立刻生效
func (s *Server) handleWorkflowRoles(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var patch WorkflowRolesPatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&patch); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	task, err := s.workflows.updateTaskRoles(id, patch)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, task)
}

func (s *Server) handleWorkflowMergeMain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req MergeMainReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	// 独立超时上下文，避免页面关闭或断网打断直接快进；要派子代理时这里立即返回，合入在后台继续
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	task, err := s.workflows.mergeMain(ctx, id, req)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, task)
}

func (s *Server) handleWorkflowAcceptanceAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req AcceptanceActionReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	task, err := s.workflows.acceptanceAction(ctx, id, req)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		} else if strings.Contains(err.Error(), "期望版本") {
			code = http.StatusConflict
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, task)
}

func (s *Server) handleWorkflowUnitAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	unitID := r.PathValue("unitId")
	var req UnitActionReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	// force_approve 含真实 git 反向合并与 ref 推进，使用独立超时上下文防止客户端断开中途打断 git
	var ctx context.Context
	var cancel context.CancelFunc
	if req.Action == "force_approve" {
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Minute)
	} else {
		ctx, cancel = context.WithTimeout(r.Context(), 60*time.Second)
	}
	defer cancel()
	task, chat, err := s.workflows.unitAction(ctx, id, unitID, req)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	resp := map[string]any{"task": task}
	if chat != nil {
		resp["chat"] = chat
	}
	writeJSON(w, resp)
}

func (s *Server) handleWorkflowPermission(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		PermID    string `json:"permId"`
		Allow     bool   `json:"allow"`
		Permanent bool   `json:"permanent"`
		Note      string `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	if err := s.workflows.respondPermission(id, body.PermID, body.Allow, body.Permanent, body.Note); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleWorkflowGuardianConfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		GuardianConfig
		ExpectedVersion int64 `json:"expectedVersion,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	task, err := s.workflows.updateGuardianConfig(id, req.ExpectedVersion, req.GuardianConfig)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		} else if strings.Contains(err.Error(), "期望版本") {
			code = http.StatusConflict
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, task)
}

func (s *Server) handleWorkflowGuardianCheck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	task, err := s.workflows.triggerGuardianManualCheck(id)
	if err != nil {
		code := http.StatusConflict
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, task)
}

func (s *Server) handleWorkflowArtifact(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	artID := r.PathValue("artifactId")
	task, ok := s.workflows.store.get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "没有这个工作流任务")
		return
	}
	art := task.findArtifact(artID)
	if art == nil {
		writeErr(w, http.StatusNotFound, "没有这个产物记录")
		return
	}
	data, err := s.workflows.store.readArtifact(id, artID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "产物文件不存在")
		return
	}
	w.Header().Set("Content-Type", art.MimeType)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (s *Server) handleWorkflowWS(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
	if err != nil {
		return
	}
	defer c.CloseNow()

	taskID := r.URL.Query().Get("taskId")
	client := s.workflows.ws.subscribe(taskID)
	defer s.workflows.ws.unsubscribe(client)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// 先发完整快照帧
	var snapPayload any
	if taskID != "" {
		task, ok := s.workflows.store.get(taskID)
		if !ok {
			_ = c.Close(websocket.StatusCode(4404), "not found")
			return
		}
		if task.Status == wfTaskAwaitingMerge && task.ProjectPath != "" && task.BaseBranch != "" && task.BaseBranch != "HEAD" {
			rctx, rc := context.WithTimeout(ctx, 5*time.Second)
			if cur, err := s.workflows.git.refSHA(rctx, task.ProjectPath, task.BaseBranch); err == nil && cur != "" {
				task.CurrentBaseSHA = cur
			}
			rc()
		}
		snapPayload = map[string]any{"task": task}
	} else {
		snapPayload = map[string]any{"tasks": s.workflows.store.list("", "", "all")}
	}
	snapEv := WorkflowEvent{
		Seq:     s.workflows.eventSeq.Load(),
		TaskID:  taskID,
		Kind:    "snapshot",
		Payload: snapPayload,
		At:      time.Now().UnixMilli(),
	}
	if b, err := json.Marshal(snapEv); err == nil {
		wctx, wc := context.WithTimeout(ctx, 10*time.Second)
		_ = c.Write(wctx, websocket.MessageText, b)
		wc()
	}

	// 消费客户端消息检测关闭
	go func() {
		defer cancel()
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	}()

	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-client.ch:
			wctx, wc := context.WithTimeout(ctx, 10*time.Second)
			err := c.Write(wctx, websocket.MessageText, msg)
			wc()
			if err != nil {
				return
			}
		case <-ping.C:
			pctx, pc := context.WithTimeout(ctx, 5*time.Second)
			err := c.Ping(pctx)
			pc()
			if err != nil {
				return
			}
		}
	}
}
