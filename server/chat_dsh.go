package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// DSH（dsh-tui / DeepSeek Harness）专属 ACP 驱动与模型目录缓存。
// 通用 ACP 客户端、会话托管、流式聚合、权限桥接与生命周期均在 acp.go 中统一实现。

const dshDefaultMode = "workspace-write"

var dshModes = []string{"workspace-write", "read-only", "danger-full-access"}

func validDshMode(mode string) bool { return slices.Contains(dshModes, mode) }

type dshACPStartOpts struct {
	WorkDir             string
	PermissionMode      string
	Model               string
	Effort              string
	TempSessionRoot     string
	SuppressInitUpdates bool
	OnUpdate            func(sessionID string, update json.RawMessage)
	OnPermission        func(reqID json.RawMessage, params acpPermissionParams)
}

func buildDshACPSpawnSpec(s *Server, opts dshACPStartOpts) (acpSpawnSpec, error) {
	bin := "dsh"
	if s != nil {
		bin = s.agentBin(agentDsh)
	}
	if _, err := exec.LookPath(bin); err != nil {
		return acpSpawnSpec{}, fmt.Errorf("未找到 %s CLI，请先安装 @deepseek-ai/dsh", bin)
	}
	mode := opts.PermissionMode
	if !validDshMode(mode) {
		mode = dshDefaultMode
	}
	var patchPath string
	cleanup := func() {}
	if s != nil {
		var err error
		patchPath, cleanup, err = s.dshWritePatchOverlay(opts.Model, opts.Effort, opts.TempSessionRoot)
		if err != nil {
			return acpSpawnSpec{}, fmt.Errorf("生成 DSH ACP 配置补丁失败: %w", err)
		}
	}
	args := []string{"--profile", "acp"}
	if patchPath != "" {
		args = append(args, "--patch", patchPath)
	}
	extraEnv := []string{
		"DSH_PERMISSION_MODE=" + mode,
		"GIT_TERMINAL_PROMPT=0",
	}
	var env []string
	if s != nil {
		env = s.agentChildEnv(agentDsh, extraEnv...)
	} else {
		env = childEnv(extraEnv...)
	}
	return acpSpawnSpec{
		Agent:               agentDsh,
		Bin:                 bin,
		Args:                args,
		WorkDir:             opts.WorkDir,
		Env:                 env,
		Cleanup:             cleanup,
		SuppressInitUpdates: opts.SuppressInitUpdates,
		OnUpdate:            opts.OnUpdate,
		OnPermission:        opts.OnPermission,
	}, nil
}

func startDshACPClient(_ context.Context, s *Server, opts dshACPStartOpts) (*acpClient, error) {
	spec, err := buildDshACPSpawnSpec(s, opts)
	if err != nil {
		return nil, err
	}
	return startACPClient(spec)
}

// ============================================================================
// 1. dshACPDriver（实现 acp.go 的 acpDriver 接口）
// ============================================================================

type dshACPDriver struct{}

func (dshACPDriver) agent() string           { return agentDsh }
func (dshACPDriver) defaultMode() string     { return dshDefaultMode }
func (dshACPDriver) validMode(m string) bool { return validDshMode(m) }
func (dshACPDriver) normalizeEffort(v string) string {
	return strings.TrimSpace(v)
}

func (dshACPDriver) spawnSpec(s *Server, dir, mode, resolvedModel, effort string) (acpSpawnSpec, error) {
	return buildDshACPSpawnSpec(s, dshACPStartOpts{
		WorkDir:        dir,
		PermissionMode: mode,
		Model:          resolvedModel,
		Effort:         effort,
	})
}

func (dshACPDriver) resolveModel(s *Server, model string) string {
	model = strings.TrimSpace(model)
	if model == "" || model == "default" {
		return ""
	}
	if slug, _, ok := s.dshResolve(model); ok && slug != "" {
		return slug
	}
	return model
}

func (dshACPDriver) decodeModelValue(raw string) string {
	if p, m, ok := parseACPModelValue(raw); ok {
		return dshFormatRoute(p, m)
	}
	return strings.TrimSpace(raw)
}

func (dshACPDriver) encodeModelValue(s *Server, model string) (string, error) {
	slug, _, _ := s.dshResolve(model)
	p, m := dshSplitRoute(cmp.Or(slug, model))
	if p == "" || m == "" {
		return "", fmt.Errorf("需包含 provider/model")
	}
	return encodeACPModelValue(p, m), nil
}

func (dshACPDriver) serverMode(_ string) (string, bool) {
	// DSH ACP 权限模式通过启动环境 DSH_PERMISSION_MODE 生效，不可中途切换
	return "", false
}

func (dshACPDriver) validateLiveModeSwitch(curMode, nextMode string) error {
	if !validDshMode(nextMode) {
		return fmt.Errorf("不认识的 DSH 权限模式 %q", nextMode)
	}
	if curMode == nextMode {
		return nil
	}
	return errors.New("DSH ACP 权限模式仅在开对话时生效，当前对话无法中途切换；如需更改请新开对话")
}

func (dshACPDriver) autoPermission(mode, _ string) acpPermAction {
	switch mode {
	case "danger-full-access":
		return acpPermAllow
	case "read-only":
		return acpPermDeny
	}
	return acpPermAsk
}

func (dshACPDriver) normalizeTool(name string, raw json.RawMessage) (string, json.RawMessage) {
	return dshTool(name, raw)
}

func (dshACPDriver) onConfigOptions(s *Server, opts []acpConfigOption) {
	s.dshUpdateCatalogFromOptions(opts)
}

func (dshACPDriver) preloadHistory(s *Server, rm *room, sessionID string) string {
	s.dshInvalidate()
	sess, ok := s.dshByID(sessionID)
	if !ok {
		return ""
	}
	parsed, err := parseDshLog(sess.path)
	if err != nil {
		return sess.title
	}
	rm.path = sess.path
	entries := parsed.entries
	if len(entries) > sessionLimit {
		rm.base = len(entries) - sessionLimit
		entries = entries[rm.base:]
	} else {
		rm.base = 0
	}
	rm.entries = entries
	if parsed.usage != nil {
		rm.usage = parsed.usage
		rm.usageAt = time.Now().UnixMilli()
	}
	return cmp.Or(parsed.title, sess.title)
}

func (dshACPDriver) invalidateCache(s *Server) {
	s.dshInvalidate()
}

// ============================================================================
// 2. DSH ConfigOptions 解析与模型目录缓存
// ============================================================================

type dshCatalogModel struct {
	Value                 string   `json:"value"` // provider/model
	DisplayName           string   `json:"displayName"`
	Description           string   `json:"description,omitempty"`
	ResolvedModel         string   `json:"resolvedModel"`
	SupportedEffortLevels []string `json:"supportedEffortLevels,omitempty"`
	DefaultEffort         string   `json:"defaultEffort,omitempty"`
	Provider              string   `json:"-"`
	ModelID               string   `json:"-"`
}

type dshCatalogCache struct {
	mu      sync.Mutex
	raw     json.RawMessage
	models  []dshCatalogModel
	defSlug string
	defEff  string
	at      time.Time
	loading bool
	wait    chan struct{}
}

func parseACPModelValue(opaque string) (provider, model string, ok bool) {
	var pair []string
	if json.Unmarshal([]byte(opaque), &pair) == nil && len(pair) == 2 && pair[0] != "" && pair[1] != "" {
		return pair[0], pair[1], true
	}
	p, m := dshSplitRoute(opaque)
	if m != "" {
		return p, m, true
	}
	return "", "", false
}

func encodeACPModelValue(provider, model string) string {
	b, _ := json.Marshal([]string{provider, model})
	return string(b)
}

func parseACPConfigOptions(opts []acpConfigOption) (curModel, curEffort string, models []dshCatalogModel, efforts []string) {
	if effOpt := findACPConfigOpt(opts, "thought_level", "reasoning_effort", "effort", "thought_level"); effOpt != nil {
		curEffort = strings.TrimSpace(effOpt.CurrentValue)
		for _, ch := range parseACPFlatChoices(effOpt.Options) {
			if v := strings.TrimSpace(ch.Value); v != "" {
				efforts = append(efforts, v)
			}
		}
	}
	if modOpt := findACPConfigOpt(opts, "model", "model"); modOpt != nil {
		if p, m, ok := parseACPModelValue(modOpt.CurrentValue); ok {
			curModel = dshFormatRoute(p, m)
		}
		var groups []acpSelectGroup
		if json.Unmarshal(modOpt.Options, &groups) == nil && len(groups) > 0 && groups[0].Group != "" {
			for _, g := range groups {
				for _, ch := range g.Options {
					p, m, ok := parseACPModelValue(ch.Value)
					if !ok {
						continue
					}
					slug := dshFormatRoute(p, m)
					desc := ch.Description
					if desc == "" && g.Name != "" {
						desc = g.Name
					}
					models = append(models, dshCatalogModel{
						Value:         slug,
						DisplayName:   cmp.Or(ch.Name, m),
						Description:   desc,
						ResolvedModel: slug,
						Provider:      p,
						ModelID:       m,
					})
				}
			}
		} else {
			for _, ch := range parseACPFlatChoices(modOpt.Options) {
				p, m, ok := parseACPModelValue(ch.Value)
				if !ok {
					continue
				}
				slug := dshFormatRoute(p, m)
				models = append(models, dshCatalogModel{
					Value:         slug,
					DisplayName:   cmp.Or(ch.Name, m),
					Description:   ch.Description,
					ResolvedModel: slug,
					Provider:      p,
					ModelID:       m,
				})
			}
		}
	}
	for i := range models {
		if models[i].Value == curModel && len(efforts) > 0 {
			models[i].SupportedEffortLevels = append([]string(nil), efforts...)
			if curEffort != "" {
				models[i].DefaultEffort = curEffort
			}
		}
	}
	return curModel, curEffort, models, efforts
}

func (s *Server) dshCatalogFile() string {
	return filepath.Join(stateDir(), "dsh-catalog.json")
}

func (s *Server) dshBuildCatalogJSON(models []dshCatalogModel, defSlug, defEff string) json.RawMessage {
	ucfg := s.readDshUserConfig()
	effBySlug := map[string][]string{}
	defBySlug := map[string]string{}
	for _, m := range ucfg.models {
		slug := dshFormatRoute(m.Provider, m.ID)
		if len(m.Efforts) > 0 {
			effBySlug[slug] = m.Efforts
		}
		if m.DefaultEffort != "" {
			defBySlug[slug] = m.DefaultEffort
		}
	}
	if len(models) == 0 && len(ucfg.models) > 0 {
		for _, m := range ucfg.models {
			slug := dshFormatRoute(m.Provider, m.ID)
			models = append(models, dshCatalogModel{
				Value:                 slug,
				DisplayName:           cmp.Or(m.Name, m.ID),
				Description:           m.ProviderName,
				ResolvedModel:         slug,
				SupportedEffortLevels: m.Efforts,
				DefaultEffort:         m.DefaultEffort,
				Provider:              m.Provider,
				ModelID:               m.ID,
			})
		}
	}
	for i := range models {
		if len(models[i].SupportedEffortLevels) == 0 {
			if lv, ok := effBySlug[models[i].Value]; ok {
				models[i].SupportedEffortLevels = lv
			}
		}
		if models[i].DefaultEffort == "" {
			if de, ok := defBySlug[models[i].Value]; ok {
				models[i].DefaultEffort = de
			}
		}
	}
	if defSlug == "" {
		defSlug = dshFormatRoute(ucfg.defaultProvider, ucfg.defaultModel)
	}
	if defSlug == "" && len(models) > 0 {
		defSlug = models[0].Value
	}
	if defEff == "" {
		defEff = ucfg.defaultEffort
	}
	if defEff == "" {
		for _, m := range models {
			if m.Value == defSlug && m.DefaultEffort != "" {
				defEff = m.DefaultEffort
				break
			}
		}
	}
	outModels := make([]dshCatalogModel, 0, len(models)+1)
	if defSlug != "" {
		var defModel *dshCatalogModel
		for i := range models {
			if models[i].Value == defSlug {
				defModel = &models[i]
				break
			}
		}
		dm := dshCatalogModel{
			Value:         "default",
			DisplayName:   defSlug,
			Description:   "DSH 默认模型",
			ResolvedModel: defSlug,
			DefaultEffort: defEff,
		}
		if defModel != nil {
			dm.DisplayName = defModel.DisplayName
			dm.SupportedEffortLevels = defModel.SupportedEffortLevels
			if dm.DefaultEffort == "" {
				dm.DefaultEffort = defModel.DefaultEffort
			}
		}
		outModels = append(outModels, dm)
	}
	outModels = append(outModels, models...)
	b, _ := json.Marshal(map[string]any{"models": outModels, "commands": []any{}})
	return b
}

func (s *Server) dshUpdateCatalogFromOptions(opts []acpConfigOption) {
	if s == nil || len(opts) == 0 {
		return
	}
	curModel, curEffort, models, _ := parseACPConfigOptions(opts)
	if len(models) == 0 {
		return
	}
	raw := s.dshBuildCatalogJSON(models, curModel, curEffort)
	c := &s.dshCat
	c.mu.Lock()
	c.raw = raw
	c.models = models
	c.defSlug = curModel
	c.defEff = curEffort
	c.at = time.Now()
	c.mu.Unlock()
	_ = os.MkdirAll(stateDir(), 0o700)
	_ = os.WriteFile(s.dshCatalogFile(), raw, 0o600)
}

func (s *Server) dshSeedCatalogFromDiskLocked() {
	c := &s.dshCat
	if len(c.raw) > 0 {
		return
	}
	if b, err := os.ReadFile(s.dshCatalogFile()); err == nil && len(b) > 0 {
		var parsed struct {
			Models []dshCatalogModel `json:"models"`
		}
		if json.Unmarshal(b, &parsed) == nil && len(parsed.Models) > 0 {
			c.raw = b
			for _, m := range parsed.Models {
				if m.Value == "default" {
					c.defSlug = m.ResolvedModel
					c.defEff = m.DefaultEffort
					continue
				}
				p, mid := dshSplitRoute(m.Value)
				m.Provider, m.ModelID = p, mid
				c.models = append(c.models, m)
			}
			return
		}
	}
	ucfg := s.readDshUserConfig()
	if len(ucfg.models) > 0 {
		defSlug := dshFormatRoute(ucfg.defaultProvider, ucfg.defaultModel)
		c.raw = s.dshBuildCatalogJSON(nil, defSlug, ucfg.defaultEffort)
		for _, m := range ucfg.models {
			slug := dshFormatRoute(m.Provider, m.ID)
			c.models = append(c.models, dshCatalogModel{
				Value:                 slug,
				DisplayName:           cmp.Or(m.Name, m.ID),
				Description:           m.ProviderName,
				ResolvedModel:         slug,
				SupportedEffortLevels: m.Efforts,
				DefaultEffort:         m.DefaultEffort,
				Provider:              m.Provider,
				ModelID:               m.ID,
			})
		}
		c.defSlug = defSlug
		c.defEff = ucfg.defaultEffort
	}
}

func (s *Server) probeDshCatalog() {
	c := &s.dshCat
	defer func() {
		c.mu.Lock()
		c.loading = false
		if c.wait != nil {
			close(c.wait)
			c.wait = nil
		}
		c.mu.Unlock()
	}()
	// 探测目录时把会话持久化重定向到临时目录，绝不在真实 ~/.dsh/sessions 留空会话垃圾
	tmpSessions, err := os.MkdirTemp("", "rcweb-dsh-probe-*")
	if err != nil {
		return
	}
	defer os.RemoveAll(tmpSessions)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client, err := startDshACPClient(ctx, s, dshACPStartOpts{
		WorkDir:         cmp.Or(s.cfg.Root, tmpSessions),
		PermissionMode:  "read-only",
		TempSessionRoot: tmpSessions,
	})
	if err != nil {
		return
	}
	defer client.close()
	if _, err := client.initialize(ctx); err != nil {
		return
	}
	sid, meta, err := client.newSession(ctx, cmp.Or(s.cfg.Root, tmpSessions))
	if err != nil {
		return
	}
	_ = client.closeSession(ctx, sid)
	s.dshUpdateCatalogFromOptions(meta.ConfigOptions)
}

func (s *Server) dshCatalog() json.RawMessage {
	c := &s.dshCat
	c.mu.Lock()
	s.dshSeedCatalogFromDiskLocked()
	raw := c.raw
	stale := c.at.IsZero() || time.Since(c.at) > 5*time.Minute
	if stale && !c.loading {
		c.loading = true
		c.wait = make(chan struct{})
		go s.probeDshCatalog()
	}
	c.mu.Unlock()
	if len(raw) == 0 {
		return json.RawMessage(`{"models":[],"commands":[]}`)
	}
	return raw
}

func (s *Server) dshCatalogWait(timeout time.Duration) json.RawMessage {
	c := &s.dshCat
	c.mu.Lock()
	s.dshSeedCatalogFromDiskLocked()
	had := len(c.raw) > 0 && !c.at.IsZero() && time.Since(c.at) <= 5*time.Minute
	var wait chan struct{}
	if !had {
		if !c.loading {
			c.loading = true
			c.wait = make(chan struct{})
			go s.probeDshCatalog()
		}
		wait = c.wait
	}
	c.mu.Unlock()
	if wait != nil {
		select {
		case <-wait:
		case <-time.After(timeout):
		}
	}
	return s.dshCatalog()
}

func (s *Server) dshResolve(model string) (slug, defEffort string, ok bool) {
	c := &s.dshCat
	c.mu.Lock()
	s.dshSeedCatalogFromDiskLocked()
	models := append([]dshCatalogModel(nil), c.models...)
	defSlug, defEff := c.defSlug, c.defEff
	c.mu.Unlock()

	model = strings.TrimSpace(model)
	if model == "" || model == "default" {
		if defSlug != "" {
			return defSlug, defEff, true
		}
		return "", "", false
	}
	for _, m := range models {
		if m.Value == model || m.ModelID == model || strings.EqualFold(m.Value, model) {
			return m.Value, cmp.Or(m.DefaultEffort, defEff), true
		}
	}
	if p, mid := dshSplitRoute(model); p != "" && mid != "" {
		return model, defEff, true
	}
	if p, _ := dshSplitRoute(defSlug); p != "" && !strings.Contains(model, "/") {
		return p + "/" + model, defEff, true
	}
	return model, defEff, true
}

// syncDshLocked：在 DSH 对话休眠或冷打开时从磁盘载入会话记录；活着的 ACP 对话直接由实时事件维护 room。
func (rm *room) syncDshLocked(_ *Server, path string, liveACP bool) (added []Entry, reset bool, turns []int64) {
	if liveACP || path == "" {
		return nil, false, nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, false, nil
	}
	stamp := fmt.Sprintf("%s\x00%d\x00%d", path, fi.ModTime().UnixNano(), fi.Size())
	if rm.dshStamp == stamp && len(rm.entries) > 0 {
		return nil, false, nil
	}
	parsed, err := parseDshLog(path)
	if err != nil {
		return nil, false, nil
	}
	rm.path = path
	rm.dshStamp = stamp
	entries := parsed.entries
	if len(entries) > sessionLimit {
		rm.base = len(entries) - sessionLimit
		entries = entries[rm.base:]
	} else {
		rm.base = 0
	}
	rm.entries = entries
	if parsed.usage != nil {
		rm.usage = parsed.usage
		rm.usageAt = fi.ModTime().UnixMilli()
		if parsed.usage.TotalTokens > rm.peak {
			rm.peak = parsed.usage.TotalTokens
		}
	}
	return nil, true, nil
}
