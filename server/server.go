package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sync"
)

type Server struct {
	cfg        *Config
	auth       *Auth
	metas      metaCache
	archive    *archiveStore
	titles     *titleStore // 手动改的对话名称（见 titles.go）
	settings   *settingsStore
	push       *pushStore
	status     *statusStore // 终端里 claude 的状态，hooks 报上来的（见 agent_status.go）
	chats      *chatHub     // 网页对话：tmux 里的 claude ↔ 页面（见 chat.go）
	catalogs   catalogCache
	hookToken  string     // /api/hook 要带的 token（见 hooks.go）
	reclaudeMu sync.Mutex // 见 runReclaude
	codex      codexIndex
	grok       grokIndex

	sessCache sessionCache
}

func newServer(cfg *Config) *Server {
	s := &Server{
		cfg:      cfg,
		auth:     newAuth(cfg.Password, cfg.Secret),
		metas:    metaCache{m: map[string]cachedMeta{}},
		archive:  newArchiveStore(stateDir()),
		titles:   newTitleStore(stateDir()),
		settings: newSettingsStore(stateDir()),
		push:     newPushStore(stateDir()),
		status:   newStatusStore(stateDir()),
		catalogs: catalogCache{items: map[string]catalogItem{}},
	}
	s.chats = newChatHub(s)
	s.status.onNotice = s.notify
	s.status.onChange = s.chats.changed
	s.status.onModel = s.rememberUsed
	s.status.manual = s.titles.get
	if tok, err := loadHookToken(); err != nil {
		log.Printf("终端里的 claude 不报状态: %v", err)
	} else {
		s.hookToken = tok
	}
	// claude 起的时候带 --add-dir 这个目录（网页上传的文件放在这），目录得先有
	_ = os.MkdirAll(uploadDir(), 0o700)
	go reapUploads(uploadDir(), uploadTTL)
	return s
}

func (s *Server) routes() http.Handler {
	a := s.auth
	mux := http.NewServeMux()
	// claude 的 hooks 回调：不走登录，自己校验（见 hooks.go）
	mux.HandleFunc("POST /api/hook", s.handleHook)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })

	mux.HandleFunc("POST /api/login", a.handleLogin)
	mux.HandleFunc("POST /api/logout", a.handleLogout)
	mux.HandleFunc("GET /api/me", a.require(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "root": s.cfg.Root, "agents": s.availableAgents()})
	}))
	mux.HandleFunc("GET /api/projects", a.require(s.handleProjects))
	mux.HandleFunc("POST /api/project/hide", a.require(s.handleProjectHide))
	mux.HandleFunc("GET /api/sessions", a.require(s.handleSessions))
	mux.HandleFunc("GET /api/session", a.require(s.handleSession))
	mux.HandleFunc("GET /api/session/tools", a.require(s.handleSessionTools))
	mux.HandleFunc("GET /api/tmux", a.require(s.handleTmuxList))
	mux.HandleFunc("DELETE /api/tmux/{name}", a.require(s.handleTmuxKill))
	mux.HandleFunc("GET /api/term/cleanup", a.require(s.handleTermCleanup))
	mux.HandleFunc("POST /api/term/cleanup", a.require(s.handleTermCleanupSave))
	mux.HandleFunc("GET /api/chat/auto-approve", a.require(s.handleAutoApprove))
	mux.HandleFunc("POST /api/chat/auto-approve", a.require(s.handleAutoApproveSave))
	mux.HandleFunc("GET /api/catalog", a.require(s.handleCatalog))
	mux.HandleFunc("GET /api/history", a.require(s.handleHistory))
	mux.HandleFunc("GET /api/prefs", a.require(s.handlePrefs))
	mux.HandleFunc("POST /api/prefs", a.require(s.handlePrefsSave))
	mux.HandleFunc("GET /api/chats", a.require(s.handleChats))
	mux.HandleFunc("POST /api/chats", a.require(s.handleStartChat))
	mux.HandleFunc("DELETE /api/chats/{id}", a.require(s.handleCloseChat))
	mux.HandleFunc("GET /api/chats/{id}/entries", a.require(s.handleChatEntries))
	mux.HandleFunc("GET /api/chats/{id}/tools", a.require(s.handleChatTools))
	mux.HandleFunc("GET /api/chats/{id}/agent", a.require(s.handleChatAgent))
	mux.HandleFunc("GET /api/session/agent", a.require(s.handleSessionAgent))
	mux.HandleFunc("GET /ws/chats/{id}", a.require(s.handleChatWS))
	mux.HandleFunc("GET /api/file", a.require(s.handleFile))
	mux.HandleFunc("GET /api/diff", a.require(s.handleDiff))
	mux.HandleFunc("GET /api/diff/file", a.require(s.handleDiffFile))
	mux.HandleFunc("GET /api/limits", a.require(s.handleLimits))
	mux.HandleFunc("GET /api/reclaude", a.require(s.handleReclaude))
	mux.HandleFunc("POST /api/reclaude/enabled", a.require(s.handleReclaudeEnabled))
	mux.HandleFunc("GET /api/reclaude/status", a.require(s.handleReclaudeStatus))
	mux.HandleFunc("GET /api/reclaude/orgs", a.require(s.handleReclaudeOrgs))
	mux.HandleFunc("GET /api/reclaude/gateway", a.require(s.handleReclaudeGateway))
	mux.HandleFunc("POST /api/reclaude/org", a.require(s.handleReclaudeOrg))
	mux.HandleFunc("POST /api/reclaude/gateway", a.require(s.handleReclaudeGatewaySet))
	mux.HandleFunc("POST /api/reclaude/gateway/test", a.require(s.handleReclaudeGatewayTest))
	mux.HandleFunc("POST /api/reclaude/gateway/reset", a.require(s.handleReclaudeGatewayReset))
	mux.HandleFunc("GET /api/notify", a.require(s.handleNotify))
	mux.HandleFunc("POST /api/notify", a.require(s.handleNotifySave))
	mux.HandleFunc("POST /api/notify/test", a.require(s.handleNotifyTest))
	mux.HandleFunc("POST /api/push/subscribe", a.require(s.handlePushSubscribe))
	mux.HandleFunc("POST /api/push/unsubscribe", a.require(s.handlePushUnsubscribe))
	mux.HandleFunc("GET /api/rc", a.require(s.handleRC))
	mux.HandleFunc("POST /api/rc", a.require(s.handleRCSave))
	mux.HandleFunc("POST /api/rc/restart", a.require(s.handleRCRestart))
	mux.HandleFunc("POST /api/session/archive", a.require(s.handleArchive))
	mux.HandleFunc("POST /api/session/title", a.require(s.handleSessionTitle))
	mux.HandleFunc("POST /api/session/delete", a.require(s.handleDeleteSession))
	mux.HandleFunc("POST /api/uploads", a.require(s.handleUpload))
	mux.HandleFunc("GET /api/uploads/{id}", a.require(s.handleUploadFile))
	mux.HandleFunc("GET /api/uploads/{id}/preview", a.require(s.handleUploadFile))
	mux.HandleFunc("DELETE /api/uploads/{id}", a.require(s.handleUploadDelete))
	mux.HandleFunc("GET /ws/term", a.require(s.handleTermWS))

	// 图标、manifest、service worker 都不用登录：浏览器取它们时不一定带 cookie
	for p := range iconSizes {
		mux.HandleFunc("GET "+p, handleIcon)
	}
	mux.Handle("GET /", newStatic())
	return securityHeaders(gzipAPI(mux))
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// blob:：输入框里附件的缩略图、给模型缩图时解码原图，用的都是本地文件的 object URL（见 ui 的 lib/attachments.ts）
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob: https:; "+
			"style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'; "+
			"frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if uiBuild != "" {
			h.Set("X-Rcweb-Build", uiBuild)
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
