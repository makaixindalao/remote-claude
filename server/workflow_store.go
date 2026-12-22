package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// 单任务原子 JSON 持久化：$RCWEB_STATE_DIR/workflows/<task-id>/
//   - state.json      完整任务快照（写 .tmp 再 os.Rename 原子落盘）
//   - events.jsonl    只追加审计日志
//   - artifacts/<id>  大体积日志 / 架构稿 / 审查原文（state.json 只存元数据）

var wfSafeIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,120}$`)

type workflowStore struct {
	mu        sync.RWMutex
	evMu      sync.Mutex
	dir       string // $RCWEB_STATE_DIR/workflows
	tasks     map[string]*WorkflowTask
	lastFlush map[string]time.Time
}

func newWorkflowStore(baseStateDir string) *workflowStore {
	st := &workflowStore{
		dir:       filepath.Join(baseStateDir, "workflows"),
		tasks:     map[string]*WorkflowTask{},
		lastFlush: map[string]time.Time{},
	}
	st.loadAll()
	return st
}

func (st *workflowStore) taskDir(taskID string) string {
	return filepath.Join(st.dir, taskID)
}

func (st *workflowStore) artifactPath(taskID, artifactID string) (string, error) {
	if !wfSafeIDRe.MatchString(taskID) || !wfSafeIDRe.MatchString(artifactID) {
		return "", errors.New("不合法的任务或产物 ID")
	}
	return filepath.Join(st.dir, taskID, "artifacts", artifactID), nil
}

func (st *workflowStore) loadAll() {
	entries, err := os.ReadDir(st.dir)
	if err != nil {
		return
	}
	for _, de := range entries {
		if !de.IsDir() || !wfSafeIDRe.MatchString(de.Name()) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(st.dir, de.Name(), "state.json"))
		if err != nil {
			continue
		}
		var t WorkflowTask
		if json.Unmarshal(data, &t) != nil || t.ID == "" {
			continue
		}
		if t.Messages == nil {
			t.Messages = map[string][]WorkflowMsg{}
		}
		st.tasks[t.ID] = &t
	}
}

func cloneWorkflowTask(t *WorkflowTask) *WorkflowTask {
	if t == nil {
		return nil
	}
	b, _ := json.Marshal(t)
	var out WorkflowTask
	_ = json.Unmarshal(b, &out)
	if out.Messages == nil {
		out.Messages = map[string][]WorkflowMsg{}
	}
	return &out
}

func (st *workflowStore) writeStateFileLocked(t *WorkflowTask) error {
	return st.writeStateFileLockedOpt(t, true)
}

func (st *workflowStore) writeStateFileLockedOpt(t *WorkflowTask, touchUpdatedAt bool) error {
	if !wfSafeIDRe.MatchString(t.ID) {
		return fmt.Errorf("不合法的任务 ID: %q", t.ID)
	}
	dir := st.taskDir(t.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if touchUpdatedAt || t.UpdatedAt == 0 {
		t.UpdatedAt = time.Now().UnixMilli()
	}
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "state.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	st.lastFlush[t.ID] = time.Now()
	return nil
}

func (st *workflowStore) saveLocked(t *WorkflowTask) error {
	t.Version++
	t.MetaVersion++
	if err := st.writeStateFileLocked(t); err != nil {
		return err
	}
	st.tasks[t.ID] = cloneWorkflowTask(t)
	return nil
}

// updateMessages 在不递增业务控制版本号 t.Version 的前提下更新流式对话消息，
// 并对高频 delta 落盘节流（每 500ms 或 flushNow=true 写盘），避免 token 流引发 CAS 冲突与磁盘放大。
func (st *workflowStore) updateMessages(taskID string, flushNow bool, fn func(*WorkflowTask)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	cur, ok := st.tasks[taskID]
	if !ok {
		return os.ErrNotExist
	}
	fn(cur)
	if flushNow || time.Since(st.lastFlush[taskID]) >= 500*time.Millisecond {
		return st.writeStateFileLocked(cur)
	}
	return nil
}

// updateMetaNoVersion 在不递增业务控制版本号 t.Version、也不刷新业务 UpdatedAt 的前提下更新守护者运行态，
// 同时递增单调 MetaVersion 防止旧 HTTP 快照覆盖已完成的 WS 状态，且避免 0-Token 健康探针伪造活跃心跳或反复置顶任务列表。
func (st *workflowStore) updateMetaNoVersion(taskID string, fn func(*WorkflowTask) bool) (*WorkflowTask, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	cur, ok := st.tasks[taskID]
	if !ok {
		return nil, os.ErrNotExist
	}
	next := cloneWorkflowTask(cur)
	if !fn(next) {
		return cloneWorkflowTask(cur), nil
	}
	next.MetaVersion++
	if err := st.writeStateFileLockedOpt(next, false); err != nil {
		return nil, err
	}
	st.tasks[taskID] = cloneWorkflowTask(next)
	return cloneWorkflowTask(next), nil
}

func (st *workflowStore) flush(taskID string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	cur, ok := st.tasks[taskID]
	if !ok {
		return
	}
	_ = st.writeStateFileLocked(cur)
}

func (st *workflowStore) put(t *WorkflowTask) (*WorkflowTask, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	cp := cloneWorkflowTask(t)
	if err := st.saveLocked(cp); err != nil {
		return nil, err
	}
	return cloneWorkflowTask(cp), nil
}

// update 在写锁内以事务风格修改任务快照，校验可选的 expectedVersion 并原子落盘。
func (st *workflowStore) update(taskID string, expectedVersion int64, fn func(*WorkflowTask) error) (*WorkflowTask, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	cur, ok := st.tasks[taskID]
	if !ok {
		return nil, os.ErrNotExist
	}
	if expectedVersion > 0 && cur.Version != expectedVersion {
		return nil, fmt.Errorf("任务状态已更新（期望版本 %d，实际 %d），请刷新后重试", expectedVersion, cur.Version)
	}
	next := cloneWorkflowTask(cur)
	if err := fn(next); err != nil {
		return nil, err
	}
	if err := st.saveLocked(next); err != nil {
		return nil, err
	}
	return cloneWorkflowTask(next), nil
}

func (st *workflowStore) get(taskID string) (*WorkflowTask, bool) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	t, ok := st.tasks[taskID]
	if !ok {
		return nil, false
	}
	return cloneWorkflowTask(t), true
}

func (st *workflowStore) list(project, status, filter string) []WorkflowTaskSummary {
	st.mu.RLock()
	defer st.mu.RUnlock()
	out := make([]WorkflowTaskSummary, 0, len(st.tasks))
	for _, t := range st.tasks {
		if project != "" && t.Project != project {
			continue
		}
		if status != "" && t.Status != status {
			continue
		}
		switch filter {
		case "active":
			if t.ArchivedAt > 0 {
				continue
			}
		case "archived":
			if t.ArchivedAt == 0 {
				continue
			}
		}
		out = append(out, t.summary())
	}
	slices.SortFunc(out, func(a, b WorkflowTaskSummary) int {
		if c := cmp.Compare(b.UpdatedAt, a.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.CreatedAt, a.CreatedAt)
	})
	return out
}

func (st *workflowStore) allTasks() []*WorkflowTask {
	st.mu.RLock()
	defer st.mu.RUnlock()
	out := make([]*WorkflowTask, 0, len(st.tasks))
	for _, t := range st.tasks {
		out = append(out, cloneWorkflowTask(t))
	}
	return out
}

func (st *workflowStore) delete(taskID string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !wfSafeIDRe.MatchString(taskID) {
		return errors.New("不合法的任务 ID")
	}
	delete(st.tasks, taskID)
	delete(st.lastFlush, taskID)
	return os.RemoveAll(st.taskDir(taskID))
}

func (st *workflowStore) appendEvent(ev WorkflowEvent) {
	if !wfSafeIDRe.MatchString(ev.TaskID) || ev.Kind == "task.deleted" || ev.Kind == "msg.delta" {
		return
	}
	st.mu.RLock()
	_, exists := st.tasks[ev.TaskID]
	st.mu.RUnlock()
	if !exists {
		return
	}
	// task.updated 事件只落盘摘要，不把整份 WorkflowTask 重复塞进 events.jsonl
	toWrite := ev
	if ev.Kind == "task.updated" {
		if m, ok := ev.Payload.(map[string]any); ok {
			if sum, ok := m["summary"]; ok {
				toWrite.Payload = map[string]any{"summary": sum}
			}
		}
	}
	line, err := json.Marshal(toWrite)
	if err != nil {
		return
	}
	st.evMu.Lock()
	defer st.evMu.Unlock()
	dir := st.taskDir(ev.TaskID)
	if !isDir(dir) {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

func (st *workflowStore) writeArtifact(taskID, kind, name, unitID string, round int, mimeType string, data []byte) (*WorkflowArtifact, error) {
	id := fmt.Sprintf("%s-%s", sanitizeArtPrefix(kind), randHexStr(8))
	p, err := st.artifactPath(taskID, id)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, p); err != nil {
		return nil, err
	}
	return &WorkflowArtifact{
		ID:        id,
		Kind:      kind,
		Name:      name,
		UnitID:    unitID,
		Round:     round,
		MimeType:  cmp.Or(mimeType, "text/plain; charset=utf-8"),
		Size:      int64(len(data)),
		CreatedAt: time.Now().UnixMilli(),
	}, nil
}

func (st *workflowStore) readArtifact(taskID, artifactID string) ([]byte, error) {
	p, err := st.artifactPath(taskID, artifactID)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(p)
}

func sanitizeArtPrefix(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "art"
	}
	return b.String()
}

// 角色预设存取：复用现有的 Settings ($RCWEB_STATE_DIR/settings.json)
func (s *Server) workflowPreset(project string) WorkflowPresetConfig {
	st := s.settings.get()
	cfg := defaultWorkflowPreset()
	if st.Workflow != nil {
		cfg = st.Workflow.clone()
	}
	if project != "" && st.WorkflowProjects != nil {
		if projCfg := st.WorkflowProjects[project]; projCfg != nil {
			cfg = projCfg.clone()
		}
	}
	_ = cfg.normalize()
	return cfg
}

func (s *Server) saveWorkflowPreset(project string, cfg WorkflowPresetConfig) (WorkflowPresetConfig, error) {
	cfg = cfg.clone()
	if err := cfg.normalize(); err != nil {
		return WorkflowPresetConfig{}, err
	}
	err := s.settings.update(func(st *Settings) {
		cp := cfg.clone()
		if project == "" {
			st.Workflow = &cp
			return
		}
		m := make(map[string]*WorkflowPresetConfig, len(st.WorkflowProjects)+1)
		for k, v := range st.WorkflowProjects {
			if v != nil {
				vcp := v.clone()
				m[k] = &vcp
			}
		}
		m[project] = &cp
		st.WorkflowProjects = m
	})
	return cfg.clone(), err
}

func (s *Server) deleteProjectWorkflowPreset(project string) error {
	if project == "" {
		return nil
	}
	return s.settings.update(func(st *Settings) {
		if len(st.WorkflowProjects) == 0 {
			return
		}
		m := make(map[string]*WorkflowPresetConfig, len(st.WorkflowProjects))
		for k, v := range st.WorkflowProjects {
			if k == project || v == nil {
				continue
			}
			vcp := v.clone()
			m[k] = &vcp
		}
		st.WorkflowProjects = m
	})
}

func (s *Server) hasProjectWorkflowPreset(project string) bool {
	if project == "" {
		return false
	}
	st := s.settings.get()
	return st.WorkflowProjects != nil && st.WorkflowProjects[project] != nil
}

// workflowAgyAllowCommands 读取全局永久放行的 AGY 额外命令前缀白名单（已过滤不合法项并去重）。
func (s *Server) workflowAgyAllowCommands() []string {
	if s == nil || s.settings == nil {
		return nil
	}
	return filterValidAgyAllowRules(s.settings.get().WorkflowAgyAllowCommands)
}

// saveWorkflowAgyAllowCommands 覆盖保存全局永久放行的 AGY 命令前缀白名单（严格校验每一项）。
func (s *Server) saveWorkflowAgyAllowCommands(raw []string) ([]string, error) {
	cleaned, err := normalizeAgyAllowRules(raw)
	if err != nil {
		return nil, err
	}
	if err := s.settings.update(func(st *Settings) {
		st.WorkflowAgyAllowCommands = append([]string(nil), cleaned...)
	}); err != nil {
		return nil, err
	}
	return append([]string(nil), cleaned...), nil
}

// addWorkflowAgyAllowCommands 将新规则合并写入全局永久放行的 AGY 命令前缀白名单。
func (s *Server) addWorkflowAgyAllowCommands(rules []string) ([]string, error) {
	return s.patchWorkflowAgyAllowCommands(rules, nil)
}

// patchWorkflowAgyAllowCommands 以原子增量方式应用新增/删除规则，避免设置页保存过期快照覆盖其他页面刚追加的永久放行。
func (s *Server) patchWorkflowAgyAllowCommands(addRaw, removeRaw []string) ([]string, error) {
	add, err := normalizeAgyAllowRules(addRaw)
	if err != nil {
		return nil, err
	}
	remove, err := normalizeAgyAllowRules(removeRaw)
	if err != nil {
		return nil, err
	}
	if len(add) == 0 && len(remove) == 0 {
		return s.workflowAgyAllowCommands(), nil
	}
	removeSet := make(map[string]bool, len(remove))
	for _, r := range remove {
		removeSet[r] = true
	}
	var updated []string
	if err := s.settings.update(func(st *Settings) {
		cur := filterValidAgyAllowRules(st.WorkflowAgyAllowCommands)
		kept := make([]string, 0, len(cur))
		for _, r := range cur {
			if !removeSet[r] {
				kept = append(kept, r)
			}
		}
		updated = mergeAgyAllowRules(kept, add)
		st.WorkflowAgyAllowCommands = append([]string(nil), updated...)
	}); err != nil {
		return nil, err
	}
	return append([]string(nil), updated...), nil
}
