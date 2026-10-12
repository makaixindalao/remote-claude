package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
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
	status     *statusStore      // 终端里各 CLI 的状态：claude 的 hooks 报上来的、扫出来的（见 agent_status.go）
	limits     *statusLimitStore // 状态栏报上来的 5h / 7d 额度（见 usage.go）
	chats      *chatHub          // 网页对话：tmux 里的 claude / codex ↔ 页面（见 chat.go）
	catalogs   catalogCache
	hookToken  string     // /api/hook 要带的 token（见 hooks.go）
	previewKey []byte     // 预览地址里的令牌拿它签（见 preview.go）
	reclaudeMu sync.Mutex // 见 runReclaude
	codex      codexIndex
	codexCat   codexCatalogCache // codex 的模型表（见 chat_codex.go）
	grok       grokIndex
	nodes      *nodeHub    // 这台是主机：连上来的节点（见 node.go）
	uplink     *nodeUplink // 这台是节点：到主机的连接（见 node_link.go）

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
		limits:   newStatusLimitStore(stateDir()),
		catalogs: catalogCache{items: map[string]catalogItem{}},

		previewKey: newPreviewKey(),
	}
	s.chats = newChatHub(s)
	if cfg.Hub != "" {
		s.uplink = newNodeUplink(s)
	} else {
		s.nodes = newNodeHub(s)
	}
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
		writeJSON(w, map[string]any{"ok": true, "root": s.cfg.Root, "agents": s.availableAgents(), "name": s.cfg.Name})
	}))
	// 多台机器（见 node.go）：节点连上来的两个入口自己验 token；/n/<节点名>/… 是页面要节点的东西，登录过才转
	mux.HandleFunc("GET /api/machines", a.require(s.handleMachines))
	if s.nodes != nil {
		mux.HandleFunc("GET /ws/node/link", s.nodes.handleLink)
		mux.HandleFunc("GET /ws/node/conn", s.nodes.handleConn)
	}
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
	mux.HandleFunc("GET /api/quick-commands", a.require(s.handleQuickCommands))
	mux.HandleFunc("POST /api/quick-commands", a.require(s.handleQuickCommandsSave))
	mux.HandleFunc("GET /api/chats", a.require(s.handleChats))
	mux.HandleFunc("POST /api/chats", a.require(s.handleStartChat))
	mux.HandleFunc("DELETE /api/chats/{id}", a.require(s.handleCloseChat))
	mux.HandleFunc("GET /api/chats/{id}/entries", a.require(s.handleChatEntries))
	mux.HandleFunc("GET /api/chats/{id}/tools", a.require(s.handleChatTools))
	mux.HandleFunc("GET /api/chats/{id}/agent", a.require(s.handleChatAgent))
	mux.HandleFunc("GET /api/session/agent", a.require(s.handleSessionAgent))
	mux.HandleFunc("GET /ws/chats/{id}", a.require(s.handleChatWS))
	mux.HandleFunc("GET /api/file", a.require(s.handleFile))
	mux.HandleFunc("GET /api/raw", a.require(s.handleRaw))
	mux.HandleFunc("GET /api/preview", a.require(s.handlePreview))
	// 预览的页面在沙箱里，带不了 cookie：不走登录，认地址里的令牌（见 preview.go）
	mux.HandleFunc("GET /api/preview/{tok}/{rest...}", s.handlePreviewFile)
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
	if s.nodes == nil {
		return securityHeaders(gzipAPI(mux))
	}
	// /n/<节点名>/… 什么方法都有，和 mux 里按方法登记的 "GET /" 放不到一起，单独分出去
	proxy := a.require(s.nodes.handleProxy)
	return securityHeaders(gzipAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/n/") {
			// 和转发时用的是同一截（转义着的那份，见 nodeLink.setup）：拿解码后的来判断的话，
			// 用 %2F 能拼出一个这里看着像预览、到节点却是别的接口的地址
			rest := nodeRest(r.URL.EscapedPath())
			if rawPath(rest) {
				// 节点上的文件本身：CSP 用节点给的那份（沙箱），主机这份管页面的不能叠上去
				w.Header().Del("Content-Security-Policy")
			}
			if (r.Method == http.MethodGet || r.Method == http.MethodHead) && previewFilePath(rest) {
				s.nodes.handleProxy(w, r) // 沙箱里的页面带不了 cookie：不看登录，令牌由节点验
				return
			}
			proxy(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})))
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
