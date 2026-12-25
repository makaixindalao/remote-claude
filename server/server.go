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
	cfg              *Config
	auth             *Auth
	metas            metaCache
	archive          *archiveStore
	titles           *titleStore // 手动改的对话名称（见 titles.go）
	settings         *settingsStore
	push             *pushStore
	status           *statusStore      // 终端里各 CLI 的状态：claude 的 hooks 报上来的、扫出来的（见 agent_status.go）
	open             *openChats        // 开着哪些对话：机器重启后续上（见 boot_restore.go）
	waking           wakeLocks         // 休眠的对话正在接上的（见 chat_sleep.go）
	limits           *statusLimitStore // 状态栏报上来的 5h / 7d 额度（见 usage.go）
	chats            *chatHub          // 网页对话：tmux 里的 claude / codex ↔ 页面（见 chat.go）
	catalogs         catalogCache
	hookToken        string     // /api/hook 要带的 token（见 hooks.go）
	previewKey       []byte     // 预览地址里的令牌拿它签（见 preview.go）
	reclaudeMu       sync.Mutex // 见 runReclaude
	codex            codexIndex
	claude           claudeDirIndex    // Claude 的会话目录各对应哪个目录（见 worktrees.go）
	gitMains         gitMainCache      // 目录在哪个仓库的 worktree / 克隆里（见 worktrees.go）
	codexCat         codexCatalogCache // codex 的模型表（见 chat_codex.go）
	grok             grokIndex
	agy              agyIndex
	agyCat           agyCatalogCache // agy 的模型表（见 chat_agy.go）
	omp              ompIndex
	ompCat           ompCatalogCache // omp 的模型表（见 chat_omp.go）
	opencode         opencodeIndex
	opencodeCat      opencodeCatalogCache // opencode 的模型表（见 chat_opencode.go）
	dsh              dshIndex
	dshCat           dshCatalogCache      // dsh 的模型表（见 chat_dsh.go）
	acp              *acpHub              // dsh / agy / opencode 原生 ACP 网页对话（见 acp.go）
	native           *nativeHub           // claude stream-json / codex app-server 原生流网页对话（见 native_stream.go）
	opencodePrefMu   sync.Mutex           // 串行化 OpenCode model.json 读写，防止并发启动写坏配置
	opencodeLaunchMu sync.Mutex           // 串行化 OpenCode 启动期的 model.json 交接，防止并发启动串模型
	opencodeTrashMu  sync.Mutex           // 串行化 OpenCode 删除备份，防止并发删除同一会话互相清理备份
	opencodeCleared  opencodeClearedStore // 记录各 OpenCode 进程进入空首页（/clear）的时刻，防止发新消息后回弹旧 --session
	clones           cloneJobs            // 页面上发起的 git clone（见 projects_git.go）
	nodes            *nodeHub             // 这台是主机：连上来的节点（见 node.go）
	uplink           *nodeUplink          // 这台是节点：到主机的连接（见 node_link.go）
	orca             *orcaHub             // Orca 里的终端：当成另一种 tmux 会话接进来（见 orca.go）
	translator       *translator          // 英文自动翻译为中文（见 translate.go）
	voice            *voiceEngine         // 语音输入：录音转成文字（见 voice.go）
	workflows        *workflowHub         // 多角色工作流编排（见 workflow_engine.go）

	sessCache sessionCache
}

func newServer(cfg *Config) *Server {
	s := &Server{
		cfg:        cfg,
		auth:       newAuth(cfg.Password, cfg.Secret),
		metas:      metaCache{m: map[string]cachedMeta{}},
		archive:    newArchiveStore(stateDir()),
		titles:     newTitleStore(stateDir()),
		settings:   newSettingsStore(stateDir()),
		push:       newPushStore(stateDir()),
		status:     newStatusStore(stateDir()),
		open:       newOpenChats(stateDir()),
		limits:     newStatusLimitStore(stateDir()),
		orca:       newOrcaHub(orcaDataDir()),
		translator: newTranslator(),
		voice:      newVoiceEngine(),
		catalogs:   catalogCache{items: map[string]catalogItem{}},

		previewKey: newPreviewKey(),
	}
	s.chats = newChatHub(s)
	s.acp = newACPHub(s)
	s.native = newNativeHub(s)
	s.workflows = newWorkflowHub(s)
	s.orca.claudeDir = s.claudeDir // 认 Orca 对话的 claude 进程要读它的 sessions/<pid>.json（orca_chat.go）
	if cfg.Hub != "" {
		s.uplink = newNodeUplink(s)
	} else {
		s.nodes = newNodeHub(s)
	}
	s.status.onNotice = s.notify
	s.status.onChange = s.chats.changed
	s.status.onModel = s.rememberUsed
	s.status.manual = s.titles.get
	s.status.places = s.projectPlaces
	s.status.isLive = s.isNativeLive
	s.status.onSync = s.open.note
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
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Rcweb-Version", buildID) // 部署脚本据此确认跑起来的是新版本（bin/rcweb）
		w.Write([]byte("ok\n"))
	})

	mux.HandleFunc("POST /api/login", a.handleLogin)
	mux.HandleFunc("POST /api/logout", a.handleLogout)
	mux.HandleFunc("GET /api/me", a.require(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.HubOnly {
			// 只当网页主机：页面据此不把它当一台机器，打开就去某台节点（ui/src/lib/host.ts）
			writeJSON(w, map[string]any{"ok": true, "name": s.cfg.Name, "hubOnly": true, "defaultHost": s.cfg.DefaultNode, "agents": []string{}})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "root": s.cfg.Root, "agents": s.availableAgents(), "name": s.cfg.Name})
	}))
	// 多台机器（见 node.go）：节点连上来的两个入口自己验 token；/n/<节点名>/… 是页面要节点的东西，登录过才转
	mux.HandleFunc("GET /api/machines", a.require(s.handleMachines))
	if s.nodes != nil {
		mux.HandleFunc("GET /ws/node/link", s.nodes.handleLink)
		mux.HandleFunc("GET /ws/node/conn", s.nodes.handleConn)
		// 登记机器、给安装命令（node_registry.go）；节点取新版本、安装脚本（node_upgrade.go、install.go）
		mux.HandleFunc("GET /api/nodes", a.require(s.handleNodes))
		mux.HandleFunc("POST /api/nodes", a.require(s.handleNodeAdd))
		mux.HandleFunc("POST /api/nodes/{name}/key", a.require(s.handleNodeRekey))
		mux.HandleFunc("DELETE /api/nodes/{name}", a.require(s.handleNodeRemove))
		mux.HandleFunc("POST /api/machines/order", a.require(s.handleMachineOrder))
		mux.HandleFunc("GET /node/download/{file}", s.nodes.handleDownload)
		mux.HandleFunc("GET /install.sh", s.handleInstallScript)
		mux.HandleFunc("GET /install.ps1", s.handleInstallPS)
	}
	mux.HandleFunc("GET /api/projects", a.require(s.handleProjects))
	mux.HandleFunc("POST /api/projects", a.require(s.handleProjectCreate))
	mux.HandleFunc("POST /api/project/delete", a.require(s.handleProjectDelete))
	mux.HandleFunc("POST /api/project/hide", a.require(s.handleProjectHide))
	mux.HandleFunc("POST /api/project/rename", a.require(s.handleProjectRename))
	mux.HandleFunc("POST /api/projects/clone", a.require(s.handleProjectClone))
	mux.HandleFunc("GET /api/projects/clone/{id}", a.require(s.handleProjectCloneStatus))
	mux.HandleFunc("GET /api/project/git", a.require(s.handleProjectGit))
	mux.HandleFunc("POST /api/project/pull", a.require(s.handleProjectPull))
	mux.HandleFunc("GET /api/pins", a.require(s.handlePins))
	mux.HandleFunc("POST /api/pins", a.require(s.handlePinsSave))
	mux.HandleFunc("GET /api/sessions", a.require(s.handleSessions))
	mux.HandleFunc("GET /api/session", a.require(s.handleSession))
	mux.HandleFunc("GET /api/session/tools", a.require(s.handleSessionTools))
	mux.HandleFunc("GET /api/tmux", a.require(s.handleTmuxList))
	mux.HandleFunc("DELETE /api/tmux/{name}", a.require(s.handleTmuxKill))
	mux.HandleFunc("GET /api/term/cleanup", a.require(s.handleTermCleanup))
	mux.HandleFunc("POST /api/term/cleanup", a.require(s.handleTermCleanupSave))
	mux.HandleFunc("GET /api/chat/auto-approve", a.require(s.handleAutoApprove))
	mux.HandleFunc("POST /api/chat/auto-approve", a.require(s.handleAutoApproveSave))
	mux.HandleFunc("GET /api/chat/archive-unused", a.require(s.handleChatArchive))
	mux.HandleFunc("POST /api/chat/archive-unused", a.require(s.handleChatArchiveSave))
	mux.HandleFunc("GET /api/chat/sleep-unused", a.require(s.handleChatSleep))
	mux.HandleFunc("POST /api/chat/sleep-unused", a.require(s.handleChatSleepSave))
	mux.HandleFunc("GET /api/agents", a.require(s.handleAgentsGet))
	mux.HandleFunc("POST /api/agents", a.require(s.handleAgentsSave))
	mux.HandleFunc("GET /api/catalog", a.require(s.handleCatalog))
	mux.HandleFunc("GET /api/history", a.require(s.handleHistory))
	mux.HandleFunc("GET /api/prefs", a.require(s.handlePrefs))
	mux.HandleFunc("POST /api/prefs", a.require(s.handlePrefsSave))
	mux.HandleFunc("GET /api/quick-commands", a.require(s.handleQuickCommands))
	mux.HandleFunc("POST /api/quick-commands", a.require(s.handleQuickCommandsSave))
	mux.HandleFunc("GET /api/translate/config", a.require(s.handleTranslateConfig))
	mux.HandleFunc("POST /api/translate/config", a.require(s.handleTranslateConfigSave))
	mux.HandleFunc("POST /api/translate", a.require(s.handleTranslate))
	mux.HandleFunc("POST /api/translate/test", a.require(s.handleTranslateTest))
	mux.HandleFunc("GET /api/voice/config", a.require(s.handleVoiceConfig))
	mux.HandleFunc("POST /api/voice/config", a.require(s.handleVoiceConfigSave))
	mux.HandleFunc("POST /api/voice/transcribe", a.require(s.handleVoiceTranscribe))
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
	mux.HandleFunc("GET /api/reclaude/org/bind", a.require(s.handleReclaudeOrgBindState))
	mux.HandleFunc("POST /api/reclaude/org/bind", a.require(s.handleReclaudeOrgBind))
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

	// 多角色工作流编排（见 workflow_api.go）
	mux.HandleFunc("GET /api/workflows/presets", a.require(s.handleWorkflowPresetsGet))
	mux.HandleFunc("PUT /api/workflows/presets", a.require(s.handleWorkflowPresetsSave))
	mux.HandleFunc("GET /api/workflows", a.require(s.handleWorkflowsList))
	mux.HandleFunc("POST /api/workflows", a.require(s.handleWorkflowCreate))
	mux.HandleFunc("GET /api/workflows/{id}", a.require(s.handleWorkflowGet))
	mux.HandleFunc("POST /api/workflows/{id}/archive", a.require(s.handleWorkflowArchive))
	mux.HandleFunc("DELETE /api/workflows/{id}", a.require(s.handleWorkflowDelete))
	mux.HandleFunc("POST /api/workflows/{id}/message", a.require(s.handleWorkflowMessage))
	mux.HandleFunc("POST /api/workflows/{id}/confirm-spec", a.require(s.handleWorkflowConfirmSpec))
	mux.HandleFunc("POST /api/workflows/{id}/approve-plan", a.require(s.handleWorkflowApprovePlan))
	mux.HandleFunc("POST /api/workflows/{id}/control", a.require(s.handleWorkflowControl))
	mux.HandleFunc("POST /api/workflows/{id}/acceptance-action", a.require(s.handleWorkflowAcceptanceAction))
	mux.HandleFunc("POST /api/workflows/{id}/merge-main", a.require(s.handleWorkflowMergeMain))
	mux.HandleFunc("POST /api/workflows/{id}/permission", a.require(s.handleWorkflowPermission))
	mux.HandleFunc("PUT /api/workflows/{id}/roles", a.require(s.handleWorkflowRoles))
	mux.HandleFunc("PUT /api/workflows/{id}/guardian", a.require(s.handleWorkflowGuardianConfig))
	mux.HandleFunc("POST /api/workflows/{id}/guardian/check", a.require(s.handleWorkflowGuardianCheck))
	mux.HandleFunc("POST /api/workflows/{id}/units/{unitId}/action", a.require(s.handleWorkflowUnitAction))
	mux.HandleFunc("GET /api/workflows/{id}/artifacts/{artifactId}", a.require(s.handleWorkflowArtifact))
	mux.HandleFunc("GET /ws/workflows", a.require(s.handleWorkflowWS))

	// 图标、manifest、service worker 都不用登录：浏览器取它们时不一定带 cookie
	for p := range iconSizes {
		mux.HandleFunc("GET "+p, handleIcon)
	}
	mux.Handle("GET /", newStatic())
	var root http.Handler = mux
	if s.cfg.HubOnly {
		root = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !hubOnlyAllowed(r.URL.Path) {
				writeErr(w, http.StatusNotFound, "这台只当网页主机，不跑对话：在页面上选一台机器")
				return
			}
			mux.ServeHTTP(w, r)
		})
	}
	if s.nodes == nil {
		return securityHeaders(gzipAPI(root))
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
		root.ServeHTTP(w, r)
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
