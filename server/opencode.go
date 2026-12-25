package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// opencode（OpenCode）的会话记录。支持三种存储形态并自动降级：
//
//  1. v2 SQLite（2.5.1+）：<OpencodeDir>/opencode.db（WAL 模式），
//     session_v2（会话目录，parent_id 指子代理，time_archived 非空为已归档）、
//     session_message（user / assistant / idle / synthetic / system，按 seq 递增）、
//     session_part（reasoning / text / tool / …，按 ordinal 递增，tool 的 state.status 原地更新）
//  2. v1 SQLite：<OpencodeDir>/opencode.db 里没有 session_v2、只有 session / message / part 表
//  3. v1 JSON 文件：<OpencodeDir>/storage/session/<projectID>/<sessionID>.json、
//     storage/message/<sessionID>/*.json、storage/part/<messageID>/*.json
//
// 整个 OpenCode 共用同一个 opencode.db：
//   - 缓存 key（opencodeSessionKey）按单个会话的 time_updated / 字节大小区分，不互相误伤
//   - 删除会话（trashOpencodeSession）绝不挪动 opencode.db，而是先导出 backup.json 到回收站，
//     再调 `opencode session delete <id>` 安全删除该会话及其子会话

// ---- 会话结构与索引 ----

type opencodeIndex struct {
	mu    sync.Mutex
	stamp string
	at    time.Time
	all   map[string]opencodeSession // 全部会话（含子代理与已归档，供 opencodeByID 查）
	list  []opencodeSession          // 顶层且未归档的会话（供项目会话列表用）
}

type opencodeSession struct {
	id, projectID, parentID, cwd, title, agent, model, variant, path string
	mtime, created, size, timeBusy, timeIdle                         int64
	timeArchived, timeCompacting                                     int64
	idleOutcome                                                      string
	tokensIn, tokensOut, tokensReasoning, tokensCacheRead            int
	msgCount, partCount, partFinalCount                              int
	v1SQLite                                                         bool
	v1JSON                                                           bool
}

func (s *Server) opencodeDBPath() string {
	if s == nil || s.cfg == nil || s.cfg.OpencodeDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.OpencodeDir, "opencode.db")
}

func (s *Server) opencodeStorageDir() string {
	if s == nil || s.cfg == nil || s.cfg.OpencodeDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.OpencodeDir, "storage")
}

func (s *Server) opencodeInvalidate() {
	if s == nil {
		return
	}
	ix := &s.opencode
	ix.mu.Lock()
	ix.stamp = ""
	ix.at = time.Time{}
	ix.mu.Unlock()
}

// opencodeAll：全部顶层且未归档的 opencode 会话（优先 SQLite v2/v1，并合并仅存于 v1 JSON 的会话）
func (s *Server) opencodeAll() []opencodeSession {
	ix := &s.opencode
	ix.mu.Lock()
	defer ix.mu.Unlock()
	s.opencodeRefreshLocked()
	out := make([]opencodeSession, len(ix.list))
	copy(out, ix.list)
	return out
}

// opencodeByID：按 ID 查任意会话（包括子代理会话和归档会话）
func (s *Server) opencodeByID(id string) (opencodeSession, bool) {
	if !sessionIDRe.MatchString(id) {
		return opencodeSession{}, false
	}
	ix := &s.opencode
	ix.mu.Lock()
	defer ix.mu.Unlock()
	s.opencodeRefreshLocked()
	sess, ok := ix.all[id]
	return sess, ok
}

// opencodeChildren：parent_id == parentID 的子代理会话，按创建时间正序
func (s *Server) opencodeChildren(parentID string) []opencodeSession {
	if !sessionIDRe.MatchString(parentID) {
		return nil
	}
	ix := &s.opencode
	ix.mu.Lock()
	defer ix.mu.Unlock()
	s.opencodeRefreshLocked()
	var out []opencodeSession
	for _, sess := range ix.all {
		if sess.parentID == parentID && sess.timeArchived == 0 {
			out = append(out, sess)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].created != out[j].created {
			return out[i].created < out[j].created
		}
		return out[i].id < out[j].id
	})
	return out
}

// opencodeDescendants：沿 parent_id 递归收集 rootID 下的全部后代会话 ID（带防环集合，含已归档）
func (s *Server) opencodeDescendants(rootID string) []string {
	if !sessionIDRe.MatchString(rootID) {
		return nil
	}
	ix := &s.opencode
	ix.mu.Lock()
	defer ix.mu.Unlock()
	s.opencodeRefreshLocked()

	byParent := map[string][]opencodeSession{}
	for _, sess := range ix.all {
		if sess.parentID != "" {
			byParent[sess.parentID] = append(byParent[sess.parentID], sess)
		}
	}
	for pid := range byParent {
		kids := byParent[pid]
		sort.Slice(kids, func(i, j int) bool {
			if kids[i].created != kids[j].created {
				return kids[i].created < kids[j].created
			}
			return kids[i].id < kids[j].id
		})
		byParent[pid] = kids
	}

	visited := map[string]bool{rootID: true}
	queue := []string{rootID}
	var out []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range byParent[cur] {
			if child.id == "" || visited[child.id] {
				continue
			}
			visited[child.id] = true
			out = append(out, child.id)
			queue = append(queue, child.id)
		}
	}
	return out
}

// opencodeInfo：转成页面通用的 SessionInfo
func (s *Server) opencodeInfo(sess opencodeSession) SessionInfo {
	title := sess.title
	if title == "" {
		title = opencodeFallbackTitle(sess)
	}
	archived := false
	if s != nil && s.archive != nil {
		archived = s.archive.has(sess.id)
	}
	path := sess.path
	if path == "" && !sess.v1JSON {
		path = s.opencodeDBPath()
	}
	return SessionInfo{
		ID:       sess.id,
		Agent:    agentOpencode,
		Title:    title,
		Cwd:      sess.cwd,
		Mtime:    sess.mtime,
		Size:     sess.size,
		Archived: archived,
		path:     path,
	}
}

// opencodeSessionKey：按单会话粒度的缓存 key，共用 opencode.db 时一个会话写入不会令其它会话的缓存失效
func (s *Server) opencodeSessionKey(info SessionInfo) string {
	if info.ID == "" {
		return ""
	}
	if strings.HasSuffix(info.path, ".json") {
		fi, err := os.Stat(info.path)
		if err != nil {
			return ""
		}
		storageDir := opencodeStorageRootFromSessionFile(info.path)
		v1Stamp := opencodeV1SessionStamp(storageDir, info.ID)
		return fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%s", info.Agent, info.ID, fi.ModTime().UnixNano(), fi.Size(), v1Stamp)
	}
	if sess, ok := s.opencodeByID(info.ID); ok {
		return fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%d\x00%d\x00%d\x00%d\x00%d",
			info.Agent, info.ID, sess.mtime, sess.size, sess.msgCount, sess.partCount, sess.partFinalCount, sess.timeBusy, sess.timeIdle)
	}
	path := cmp.Or(info.path, s.opencodeDBPath())
	if stamp := agyStamp(path); stamp != "" {
		return fmt.Sprintf("%s\x00%s\x00%s", info.Agent, info.ID, stamp)
	}
	return ""
}

// opencodeV1SessionStamp：计算 v1 JSON 会话下 message/<id>/*.json 及每条消息对应 part/<msgID>/*.json 的联合时间戳+大小指纹
func opencodeV1SessionStamp(storageDir, sessionID string) string {
	msgDir := filepath.Join(storageDir, "message", sessionID)
	entries, err := os.ReadDir(msgDir)
	if err != nil || len(entries) == 0 {
		return ""
	}
	sum := sha1.New()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if fi, err := e.Info(); err == nil {
			fmt.Fprintf(sum, "m:%s:%d:%d;", e.Name(), fi.ModTime().UnixNano(), fi.Size())
		}
		msgID := strings.TrimSuffix(e.Name(), ".json")
		partDir := filepath.Join(storageDir, "part", msgID)
		pEntries, perr := os.ReadDir(partDir)
		if perr != nil && errors.Is(perr, os.ErrNotExist) {
			if data, rerr := os.ReadFile(filepath.Join(msgDir, e.Name())); rerr == nil {
				var hdr struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(data, &hdr) == nil {
					if alt := strings.TrimSpace(hdr.ID); alt != "" && alt != msgID && !strings.ContainsAny(alt, "/\\") && alt != "." && alt != ".." {
						partDir = filepath.Join(storageDir, "part", alt)
						pEntries, perr = os.ReadDir(partDir)
					}
				}
			}
		}
		if perr == nil {
			for _, pe := range pEntries {
				if pe.IsDir() || !strings.HasSuffix(pe.Name(), ".json") {
					continue
				}
				if pfi, err := pe.Info(); err == nil {
					fmt.Fprintf(sum, "p:%s/%s:%d:%d;", filepath.Base(partDir), pe.Name(), pfi.ModTime().UnixNano(), pfi.Size())
				}
			}
		}
	}
	return hex.EncodeToString(sum.Sum(nil))[:16]
}

func (s *Server) opencodeIndexStamp() string {
	var b strings.Builder
	if dbPath := s.opencodeDBPath(); dbPath != "" {
		b.WriteString(agyStamp(dbPath))
	}
	sessDir := filepath.Join(s.opencodeStorageDir(), "session")
	if entries, err := os.ReadDir(sessDir); err == nil {
		b.WriteString("|v1:")
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			p := filepath.Join(sessDir, e.Name())
			if fi, err := os.Stat(p); err == nil {
				fmt.Fprintf(&b, "%s:%d;", e.Name(), fi.ModTime().UnixNano())
			}
			if sub, err := os.ReadDir(p); err == nil {
				for _, se := range sub {
					if strings.HasSuffix(se.Name(), ".json") {
						if fi, err := se.Info(); err == nil {
							fmt.Fprintf(&b, "%s=%d.%d;", se.Name(), fi.ModTime().UnixNano(), fi.Size())
						}
					}
				}
			}
		}
	}
	return b.String()
}

func (s *Server) opencodeRefreshLocked() {
	ix := &s.opencode
	stamp := s.opencodeIndexStamp()
	if stamp == ix.stamp && ix.all != nil && time.Since(ix.at) < scanTTL {
		return
	}
	if stamp == ix.stamp && ix.all != nil {
		ix.at = time.Now()
		return
	}
	all := map[string]opencodeSession{}
	dbPath := s.opencodeDBPath()
	hasSQLiteSchema := false
	if dbPath != "" && isFile(dbPath) {
		var dbErr error
		hasSQLiteSchema, dbErr = opencodeLoadSQLiteIndex(dbPath, all)
		if dbErr != nil {
			// 库正在写入、被锁或读取出错：不提交 ix.stamp，保留上次快照，下一拍立即重试
			return
		}
	}
	// opencode.db 存在且已有合法 v2/v1 表结构时跳过遗留 v1 JSON 目录扫描，避免已删的迁移会话复活
	if !hasSQLiteSchema {
		if storageDir := s.opencodeStorageDir(); storageDir != "" {
			opencodeLoadV1JSONIndex(storageDir, all)
		}
	}
	list := make([]opencodeSession, 0, len(all))
	for _, sess := range all {
		if sess.parentID != "" || sess.timeArchived > 0 || sess.cwd == "" {
			continue
		}
		list = append(list, sess)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].mtime != list[j].mtime {
			return list[i].mtime > list[j].mtime
		}
		return list[i].id < list[j].id
	})
	ix.all, ix.list, ix.stamp, ix.at = all, list, stamp, time.Now()
}

// ---- SQLite 读取辅助 ----

func opencodeOpenDB(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", agyDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func opencodeTables(db *sql.DB) (map[string]bool, error) {
	out := map[string]bool{}
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type='table' AND name IN ('session_v2','session_message','session_part','session','message','part')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func opencodeTableCols(db *sql.DB, table string) (map[string]bool, error) {
	out := map[string]bool{}
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// opencodeJoinModel：拼接 provider 与 modelID。
// 当 provider 非空时始终保留 provider 前缀（除非 model 已以 provider+"/" 开头），绝不因 model 自身含 "/"（如 openrouter 的 anthropic/claude-sonnet-4）而丢掉 provider。
func opencodeJoinModel(provider, model string) string {
	provider = strings.TrimSpace(provider)
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	if provider == "" || strings.HasPrefix(model, provider+"/") {
		return model
	}
	return provider + "/" + model
}

func opencodeParseModelSpec(raw string) (model, variant string) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return "", ""
	}
	if strings.HasPrefix(raw, `"`) {
		var s string
		if json.Unmarshal([]byte(raw), &s) == nil {
			return strings.TrimSpace(s), ""
		}
	}
	if strings.HasPrefix(raw, "{") {
		var m struct {
			ID         string `json:"id"`
			ModelID    string `json:"modelID"`
			ProviderID string `json:"providerID"`
			Variant    string `json:"variant"`
		}
		if json.Unmarshal([]byte(raw), &m) == nil {
			id := cmp.Or(strings.TrimSpace(m.ID), strings.TrimSpace(m.ModelID))
			prov := strings.TrimSpace(m.ProviderID)
			model = opencodeJoinModel(prov, id)
			variant = strings.ToLower(strings.TrimSpace(m.Variant))
			return model, variant
		}
	}
	return raw, ""
}

func opencodeLoadSQLiteIndex(dbPath string, all map[string]opencodeSession) (bool, error) {
	db, err := opencodeOpenDB(dbPath)
	if err != nil {
		return false, err
	}
	defer db.Close()
	tables, err := opencodeTables(db)
	if err != nil {
		return false, err
	}
	switch {
	case tables["session_v2"]:
		if err := opencodeLoadV2Index(db, dbPath, tables, all); err != nil {
			return true, err
		}
		return true, nil
	case tables["session"]:
		if err := opencodeLoadV1SQLiteIndex(db, dbPath, tables, all); err != nil {
			return true, err
		}
		return true, nil
	}
	return false, nil
}

func opencodeLoadV2Index(db *sql.DB, dbPath string, tables map[string]bool, all map[string]opencodeSession) error {
	cols, err := opencodeTableCols(db, "session_v2")
	if err != nil {
		return err
	}
	col := func(name, fallback string) string {
		if cols[name] {
			return name
		}
		return fallback
	}
	q := fmt.Sprintf(`SELECT id, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s FROM session_v2`,
		col("project_id", "''"),
		col("parent_id", "''"),
		col("directory", "''"),
		col("path", "''"),
		col("title", "''"),
		col("agent", "''"),
		col("model", "''"),
		col("tokens_input", "0"),
		col("tokens_output", "0"),
		col("tokens_reasoning", "0"),
		col("tokens_cache_read", "0"),
		col("time_created", "0"),
		col("time_updated", "0"),
		col("time_busy", "0"),
		col("time_idle", "0"),
		col("idle_outcome", "''"),
		col("time_compacting", "0"),
		col("time_archived", "0"),
	)
	rows, err := db.Query(q)
	if err != nil {
		return err
	}
	defer rows.Close()
	needTitle := map[string]bool{}
	for rows.Next() {
		var id string
		var projID, parentID, dir, pathCol, title, agent, modelRaw, idleOutcome sql.NullString
		var tokIn, tokOut, tokReas, tokCache sql.NullInt64
		var tCreated, tUpdated, tBusy, tIdle, tCompacting, tArchived sql.NullInt64
		if err := rows.Scan(&id, &projID, &parentID, &dir, &pathCol, &title, &agent, &modelRaw,
			&tokIn, &tokOut, &tokReas, &tokCache,
			&tCreated, &tUpdated, &tBusy, &tIdle, &idleOutcome, &tCompacting, &tArchived); err != nil {
			return err
		}
		if !sessionIDRe.MatchString(id) {
			continue
		}
		cwd := strings.TrimSpace(cmp.Or(dir.String, pathCol.String))
		if cwd != "" {
			cwd = nativePath(filepath.Clean(cwd))
		}
		model, variant := opencodeParseModelSpec(modelRaw.String)
		cleanTitle := oneLine(strings.TrimSpace(title.String), 80)
		sess := opencodeSession{
			id:              id,
			projectID:       strings.TrimSpace(projID.String),
			parentID:        strings.TrimSpace(parentID.String),
			cwd:             cwd,
			title:           cleanTitle,
			agent:           strings.ToLower(strings.TrimSpace(agent.String)),
			model:           model,
			variant:         variant,
			path:            dbPath,
			created:         tCreated.Int64,
			mtime:           cmp.Or(tUpdated.Int64, tCreated.Int64),
			timeBusy:        tBusy.Int64,
			timeIdle:        tIdle.Int64,
			timeArchived:    tArchived.Int64,
			timeCompacting:  tCompacting.Int64,
			idleOutcome:     strings.TrimSpace(idleOutcome.String),
			tokensIn:        int(tokIn.Int64),
			tokensOut:       int(tokOut.Int64),
			tokensReasoning: int(tokReas.Int64),
			tokensCacheRead: int(tokCache.Int64),
		}
		if sess.title == "" {
			needTitle[id] = true
		}
		all[id] = sess
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// 汇总各会话的消息/part 字节大小、条数与最新写入时间，保证单会话缓存 key 精确失效
	if tables["session_message"] {
		r2, err := db.Query(`SELECT session_id, COALESCE(SUM(LENGTH(data)), 0), COALESCE(MAX(time_updated), 0), COUNT(*) FROM session_message GROUP BY session_id`)
		if err != nil {
			return err
		}
		for r2.Next() {
			var sid string
			var sz, mt int64
			var cnt int
			if err := r2.Scan(&sid, &sz, &mt, &cnt); err != nil {
				_ = r2.Close()
				return err
			}
			if sess, ok := all[sid]; ok {
				sess.size += sz
				sess.mtime = max(sess.mtime, mt)
				sess.msgCount = cnt
				all[sid] = sess
			}
		}
		if err := r2.Err(); err != nil {
			_ = r2.Close()
			return err
		}
		_ = r2.Close()

		if len(needTitle) > 0 {
			r3, err := db.Query(`SELECT session_id, data FROM session_message WHERE type = 'user' ORDER BY seq ASC, time_created ASC`)
			if err != nil {
				return err
			}
			for r3.Next() {
				var sid, data string
				if err := r3.Scan(&sid, &data); err != nil {
					_ = r3.Close()
					return err
				}
				if needTitle[sid] {
					if txt := opencodeExtractUserText([]byte(data)); txt != "" {
						sess := all[sid]
						sess.title = oneLine(txt, 80)
						all[sid] = sess
						delete(needTitle, sid)
					}
				}
			}
			if err := r3.Err(); err != nil {
				_ = r3.Close()
				return err
			}
			_ = r3.Close()
		}
	}
	if tables["session_part"] {
		r4, err := db.Query(`SELECT session_id, COALESCE(SUM(LENGTH(data)), 0), COALESCE(MAX(time_updated), 0), COUNT(*), SUM(CASE WHEN data LIKE '%"completed"%' OR data LIKE '%"error"%' THEN 1 ELSE 0 END) FROM session_part GROUP BY session_id`)
		if err != nil {
			return err
		}
		for r4.Next() {
			var sid string
			var sz, mt int64
			var cnt int
			var fc sql.NullInt64
			if err := r4.Scan(&sid, &sz, &mt, &cnt, &fc); err != nil {
				_ = r4.Close()
				return err
			}
			if sess, ok := all[sid]; ok {
				sess.size += sz
				sess.mtime = max(sess.mtime, mt)
				sess.partCount = cnt
				sess.partFinalCount += int(fc.Int64)
				all[sid] = sess
			}
		}
		if err := r4.Err(); err != nil {
			_ = r4.Close()
			return err
		}
		_ = r4.Close()
	}
	return nil
}

func opencodeLoadV1SQLiteIndex(db *sql.DB, dbPath string, tables map[string]bool, all map[string]opencodeSession) error {
	cols, err := opencodeTableCols(db, "session")
	if err != nil {
		return err
	}
	col := func(name, fallback string) string {
		if cols[name] {
			return name
		}
		return fallback
	}
	q := fmt.Sprintf(`SELECT id, %s, %s, %s, %s, %s, %s, %s, %s FROM session`,
		col("project_id", "''"),
		col("parent_id", "''"),
		col("directory", "''"),
		col("title", "''"),
		col("time_created", "0"),
		col("time_updated", "0"),
		col("time_compacting", "0"),
		col("time_archived", "0"),
	)
	rows, err := db.Query(q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var projID, parentID, dir, title sql.NullString
		var tCreated, tUpdated, tCompacting, tArchived sql.NullInt64
		if err := rows.Scan(&id, &projID, &parentID, &dir, &title, &tCreated, &tUpdated, &tCompacting, &tArchived); err != nil {
			return err
		}
		if !sessionIDRe.MatchString(id) {
			continue
		}
		cwd := strings.TrimSpace(dir.String)
		if cwd != "" {
			cwd = nativePath(filepath.Clean(cwd))
		}
		all[id] = opencodeSession{
			id:             id,
			projectID:      strings.TrimSpace(projID.String),
			parentID:       strings.TrimSpace(parentID.String),
			cwd:            cwd,
			title:          oneLine(strings.TrimSpace(title.String), 80),
			path:           dbPath,
			created:        tCreated.Int64,
			mtime:          cmp.Or(tUpdated.Int64, tCreated.Int64),
			timeCompacting: tCompacting.Int64,
			timeArchived:   tArchived.Int64,
			v1SQLite:       true,
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if tables["message"] {
		r2, err := db.Query(`SELECT session_id, COALESCE(SUM(LENGTH(data)), 0), COALESCE(MAX(time_updated), 0), COUNT(*) FROM message GROUP BY session_id`)
		if err != nil {
			return err
		}
		for r2.Next() {
			var sid string
			var sz, mt int64
			var cnt int
			if err := r2.Scan(&sid, &sz, &mt, &cnt); err != nil {
				_ = r2.Close()
				return err
			}
			if sess, ok := all[sid]; ok {
				sess.size += sz
				sess.mtime = max(sess.mtime, mt)
				sess.msgCount = cnt
				all[sid] = sess
			}
		}
		if err := r2.Err(); err != nil {
			_ = r2.Close()
			return err
		}
		_ = r2.Close()
	}
	if tables["part"] {
		r3, err := db.Query(`SELECT session_id, COALESCE(SUM(LENGTH(data)), 0), COALESCE(MAX(time_updated), 0), COUNT(*) FROM part GROUP BY session_id`)
		if err != nil {
			return err
		}
		for r3.Next() {
			var sid string
			var sz, mt int64
			var cnt int
			if err := r3.Scan(&sid, &sz, &mt, &cnt); err != nil {
				_ = r3.Close()
				return err
			}
			if sess, ok := all[sid]; ok {
				sess.size += sz
				sess.mtime = max(sess.mtime, mt)
				sess.partCount = cnt
				all[sid] = sess
			}
		}
		if err := r3.Err(); err != nil {
			_ = r3.Close()
			return err
		}
		_ = r3.Close()
	}
	return nil
}

// opencodeLoadV1JSONIndex：兼容 OpenCode v1 文件存储（storage/session/<projectID>/<sessionID>.json）
func opencodeLoadV1JSONIndex(storageDir string, all map[string]opencodeSession) {
	sessRoot := filepath.Join(storageDir, "session")
	projDirs, err := os.ReadDir(sessRoot)
	if err != nil {
		return
	}
	for _, pd := range projDirs {
		if !pd.IsDir() {
			continue
		}
		pdir := filepath.Join(sessRoot, pd.Name())
		files, err := os.ReadDir(pdir)
		if err != nil {
			continue
		}
		for _, fe := range files {
			if fe.IsDir() || !strings.HasSuffix(fe.Name(), ".json") {
				continue
			}
			fp := filepath.Join(pdir, fe.Name())
			data, err := os.ReadFile(fp)
			if err != nil {
				continue
			}
			var doc struct {
				ID        string `json:"id"`
				ProjectID string `json:"projectID"`
				ParentID  string `json:"parentID"`
				Directory string `json:"directory"`
				Path      string `json:"path"`
				Title     string `json:"title"`
				Agent     string `json:"agent"`
				Time      struct {
					Created  int64 `json:"created"`
					Updated  int64 `json:"updated"`
					Archived int64 `json:"archived"`
				} `json:"time"`
			}
			if json.Unmarshal(data, &doc) != nil {
				continue
			}
			id := cmp.Or(strings.TrimSpace(doc.ID), strings.TrimSuffix(fe.Name(), ".json"))
			if !sessionIDRe.MatchString(id) {
				continue
			}
			if _, exists := all[id]; exists {
				continue // SQLite 中已有该会话，优先以 DB 为准
			}
			cwd := strings.TrimSpace(cmp.Or(doc.Directory, doc.Path))
			if cwd != "" {
				cwd = nativePath(filepath.Clean(cwd))
			}
			fi, _ := fe.Info()
			mtime := cmp.Or(doc.Time.Updated, doc.Time.Created)
			size := int64(len(data))
			if fi != nil {
				if mtime == 0 {
					mtime = fi.ModTime().UnixMilli()
				}
				size = max(size, fi.Size())
			}
			// 汇总该会话消息文件大小
			if msgs, err := os.ReadDir(filepath.Join(storageDir, "message", id)); err == nil {
				for _, me := range msgs {
					if mfi, err := me.Info(); err == nil {
						size += mfi.Size()
						mtime = max(mtime, mfi.ModTime().UnixMilli())
					}
				}
			}
			all[id] = opencodeSession{
				id:           id,
				projectID:    cmp.Or(strings.TrimSpace(doc.ProjectID), pd.Name()),
				parentID:     strings.TrimSpace(doc.ParentID),
				cwd:          cwd,
				title:        oneLine(strings.TrimSpace(doc.Title), 80),
				agent:        strings.ToLower(strings.TrimSpace(doc.Agent)),
				path:         fp,
				created:      doc.Time.Created,
				mtime:        mtime,
				size:         size,
				timeArchived: doc.Time.Archived,
				v1JSON:       true,
			}
		}
	}
}

func opencodeStorageRootFromSessionFile(sessionJSONPath string) string {
	// <storageDir>/session/<projectID>/<sessionID>.json → <storageDir>
	return filepath.Dir(filepath.Dir(filepath.Dir(sessionJSONPath)))
}

func opencodeFallbackTitle(sess opencodeSession) string {
	msgs, err := opencodeLoadMessages(sess.path, sess.id)
	if err != nil {
		return ""
	}
	for _, m := range msgs {
		if m.msgType != "user" {
			continue
		}
		if t := opencodeUserMsgText(m); t != "" {
			return oneLine(t, 80)
		}
	}
	return ""
}

// ---- 消息与 part 统一读取 ----

type opencodeRawMsg struct {
	id          string
	msgType     string // user | assistant | idle | synthetic | system
	seq         int
	timeCreated int64
	timeUpdated int64
	data        json.RawMessage
	parts       []opencodeRawPart
}

type opencodeRawPart struct {
	key         string
	ordinal     int
	partType    string // reasoning | text | tool | file | patch | step-start | step-finish | compaction
	callID      string
	timeCreated int64
	timeUpdated int64
	data        json.RawMessage
}

func opencodeLoadMessages(dbOrPath, sessionID string) ([]opencodeRawMsg, error) {
	if dbOrPath == "" || !sessionIDRe.MatchString(sessionID) {
		return nil, os.ErrNotExist
	}
	if strings.HasSuffix(dbOrPath, ".json") {
		return opencodeLoadV1JSONMessages(opencodeStorageRootFromSessionFile(dbOrPath), sessionID)
	}
	db, err := opencodeOpenDB(dbOrPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tables, err := opencodeTables(db)
	if err != nil {
		return nil, err
	}
	switch {
	case tables["session_message"]:
		return opencodeLoadV2Messages(db, sessionID, tables["session_part"])
	case tables["message"]:
		return opencodeLoadV1SQLiteMessages(db, sessionID, tables["part"])
	}
	return nil, nil
}

func opencodeLoadV2Messages(db *sql.DB, sessionID string, hasParts bool) ([]opencodeRawMsg, error) {
	rows, err := db.Query(`SELECT id, type, seq, time_created, time_updated, data FROM session_message WHERE session_id = ? ORDER BY seq ASC, time_created ASC, id ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var msgs []opencodeRawMsg
	byID := map[string]int{}
	for rows.Next() {
		var m opencodeRawMsg
		var data string
		if err := rows.Scan(&m.id, &m.msgType, &m.seq, &m.timeCreated, &m.timeUpdated, &data); err != nil {
			return nil, err
		}
		m.data = json.RawMessage(data)
		byID[m.id] = len(msgs)
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if hasParts && len(msgs) > 0 {
		pr, err := db.Query(`SELECT message_id, ordinal, type, call_id, time_created, time_updated, data FROM session_part WHERE session_id = ? ORDER BY message_id ASC, ordinal ASC`, sessionID)
		if err != nil {
			return nil, err
		}
		defer pr.Close()
		for pr.Next() {
			var msgID, ptype, data string
			var callID sql.NullString
			var ord int
			var tc, tu int64
			if err := pr.Scan(&msgID, &ord, &ptype, &callID, &tc, &tu, &data); err != nil {
				return nil, err
			}
			idx, ok := byID[msgID]
			if !ok {
				continue
			}
			msgs[idx].parts = append(msgs[idx].parts, opencodeRawPart{
				key:         fmt.Sprintf("%s:%d", msgID, ord),
				ordinal:     ord,
				partType:    ptype,
				callID:      callID.String,
				timeCreated: tc,
				timeUpdated: tu,
				data:        json.RawMessage(data),
			})
		}
		if err := pr.Err(); err != nil {
			return nil, err
		}
	}
	return msgs, nil
}

func opencodeLoadV1SQLiteMessages(db *sql.DB, sessionID string, hasParts bool) ([]opencodeRawMsg, error) {
	rows, err := db.Query(`SELECT id, time_created, time_updated, data FROM message WHERE session_id = ? ORDER BY time_created ASC, id ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var msgs []opencodeRawMsg
	byID := map[string]int{}
	for rows.Next() {
		var m opencodeRawMsg
		var data string
		if err := rows.Scan(&m.id, &m.timeCreated, &m.timeUpdated, &data); err != nil {
			return nil, err
		}
		m.data = json.RawMessage(data)
		m.msgType = opencodeV1Role(m.data)
		m.seq = len(msgs)
		byID[m.id] = len(msgs)
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if hasParts && len(msgs) > 0 {
		pr, err := db.Query(`SELECT id, message_id, time_created, time_updated, data FROM part WHERE session_id = ? ORDER BY time_created ASC, id ASC`, sessionID)
		if err != nil {
			return nil, err
		}
		defer pr.Close()
		for pr.Next() {
			var pid, msgID, data string
			var tc, tu int64
			if err := pr.Scan(&pid, &msgID, &tc, &tu, &data); err != nil {
				return nil, err
			}
			idx, ok := byID[msgID]
			if !ok {
				continue
			}
			pt, cid := opencodeV1PartMeta([]byte(data))
			ord := len(msgs[idx].parts)
			msgs[idx].parts = append(msgs[idx].parts, opencodeRawPart{
				key:         cmp.Or(pid, fmt.Sprintf("%s:%d", msgID, ord)),
				ordinal:     ord,
				partType:    pt,
				callID:      cid,
				timeCreated: tc,
				timeUpdated: tu,
				data:        json.RawMessage(data),
			})
		}
		if err := pr.Err(); err != nil {
			return nil, err
		}
	}
	return msgs, nil
}

func opencodeLoadV1JSONMessages(storageDir, sessionID string) ([]opencodeRawMsg, error) {
	msgDir := filepath.Join(storageDir, "message", sessionID)
	entries, err := os.ReadDir(msgDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var msgs []opencodeRawMsg
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(msgDir, de.Name()))
		if err != nil {
			continue
		}
		var hdr struct {
			ID   string `json:"id"`
			Role string `json:"role"`
			Time struct {
				Created   int64 `json:"created"`
				Completed int64 `json:"completed"`
			} `json:"time"`
		}
		if json.Unmarshal(data, &hdr) != nil {
			continue
		}
		id := cmp.Or(strings.TrimSpace(hdr.ID), strings.TrimSuffix(de.Name(), ".json"))
		m := opencodeRawMsg{
			id:          id,
			msgType:     cmp.Or(hdr.Role, opencodeV1Role(data)),
			timeCreated: hdr.Time.Created,
			timeUpdated: cmp.Or(hdr.Time.Completed, hdr.Time.Created),
			data:        json.RawMessage(data),
		}
		partDir := filepath.Join(storageDir, "part", id)
		if pEntries, err := os.ReadDir(partDir); err == nil {
			for _, pe := range pEntries {
				if pe.IsDir() || !strings.HasSuffix(pe.Name(), ".json") {
					continue
				}
				pdata, err := os.ReadFile(filepath.Join(partDir, pe.Name()))
				if err != nil {
					continue
				}
				var ph struct {
					ID     string `json:"id"`
					Type   string `json:"type"`
					CallID string `json:"callID"`
					Time   struct {
						Start int64 `json:"start"`
						End   int64 `json:"end"`
					} `json:"time"`
				}
				if json.Unmarshal(pdata, &ph) != nil {
					continue
				}
				pid := cmp.Or(strings.TrimSpace(ph.ID), strings.TrimSuffix(pe.Name(), ".json"))
				m.parts = append(m.parts, opencodeRawPart{
					key:         pid,
					partType:    ph.Type,
					callID:      ph.CallID,
					timeCreated: ph.Time.Start,
					timeUpdated: cmp.Or(ph.Time.End, ph.Time.Start),
					data:        json.RawMessage(pdata),
				})
			}
			sort.Slice(m.parts, func(i, j int) bool {
				if m.parts[i].timeCreated != m.parts[j].timeCreated {
					return m.parts[i].timeCreated < m.parts[j].timeCreated
				}
				return m.parts[i].key < m.parts[j].key
			})
			for i := range m.parts {
				m.parts[i].ordinal = i
			}
		}
		msgs = append(msgs, m)
	}
	sort.Slice(msgs, func(i, j int) bool {
		if msgs[i].timeCreated != msgs[j].timeCreated {
			return msgs[i].timeCreated < msgs[j].timeCreated
		}
		return msgs[i].id < msgs[j].id
	})
	for i := range msgs {
		msgs[i].seq = i
	}
	return msgs, nil
}

func opencodeV1Role(raw []byte) string {
	var d struct {
		Role string `json:"role"`
		Type string `json:"type"`
	}
	_ = json.Unmarshal(raw, &d)
	return cmp.Or(d.Role, d.Type)
}

func opencodeV1PartMeta(raw []byte) (ptype, callID string) {
	var d struct {
		Type   string `json:"type"`
		CallID string `json:"callID"`
		ID     string `json:"id"`
	}
	_ = json.Unmarshal(raw, &d)
	return d.Type, cmp.Or(d.CallID, d.ID)
}

// ---- Entry 解析器（全量与增量跟读共用） ----

type opencodeReader struct {
	sessionID   string
	done        map[string]bool   // 已完全处理的消息 ID（不再变动）
	partDone    map[string]bool   // 已完全输出的 part key
	toolUsed    map[string]bool   // 已输出过 tool_use 的 part key（防止 pending→running→completed 重复出）
	errDone     map[string]bool   // 已输出过出错提示的消息 ID
	msgOrder    []string          // 上次 feed 看到的消息 ID 顺序（检测 /undo 截断、替换或重排）
	msgRevs     map[string]int64  // 已完成消息（done）的内容摘要（检测历史消息改写）
	partRevs    map[string]int64  // 已完成 part（partDone）的内容摘要
	subs        map[string]string // task / subagent tool callID → 子会话 ID
	uTexts      []string          // 本轮 feed 刚读到的用户消息原文（给 outboxDoneTextLocked 消重）
	users       int
	model       string
	lastModelTS string
	variant     string
	agent       string
	usage       *ContextUsage
	peak        int
	lastAt      int64
}

func opencodePartRev(p opencodeRawPart) int64 {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%s\x00%d\x00%s\x00%s\x00%d\x00", p.key, p.ordinal, p.partType, p.callID, p.timeUpdated)
	_, _ = h.Write(p.data)
	return int64(h.Sum64())
}

func opencodeMsgRev(m opencodeRawMsg) int64 {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%s\x00%s\x00%d\x00%d\x00", m.id, m.msgType, m.seq, m.timeUpdated)
	_, _ = h.Write(m.data)
	for _, p := range m.parts {
		_, _ = fmt.Fprintf(h, "\x01%d", opencodePartRev(p))
	}
	return int64(h.Sum64())
}

// diverged：检测会话是否发生 /undo 截断、消息位置变化或已完成消息/part 被改写
func (r *opencodeReader) diverged(msgs []opencodeRawMsg) bool {
	if len(r.msgOrder) == 0 {
		return false
	}
	if len(msgs) < len(r.msgOrder) {
		return true
	}
	for i, oldID := range r.msgOrder {
		if msgs[i].id != oldID {
			return true
		}
	}
	seenParts := map[string]opencodeRawPart{}
	for _, m := range msgs {
		if r.done[m.id] {
			if prevRev, ok := r.msgRevs[m.id]; ok && opencodeMsgRev(m) != prevRev {
				return true
			}
		}
		for _, p := range m.parts {
			seenParts[p.key] = p
		}
	}
	for pk, prevRev := range r.partRevs {
		p, ok := seenParts[pk]
		if !ok || opencodePartRev(p) != prevRev {
			return true
		}
	}
	for pk := range r.toolUsed {
		if _, ok := seenParts[pk]; !ok {
			return true
		}
	}
	return false
}

type opencodeAssistantData struct {
	Time struct {
		Created    int64 `json:"created"`
		FirstToken int64 `json:"firstToken"`
		Streamed   int64 `json:"streamed"`
		Completed  int64 `json:"completed"`
	} `json:"time"`
	Agent      string          `json:"agent"`
	Mode       string          `json:"mode"`
	ModelID    string          `json:"modelID"`
	ProviderID string          `json:"providerID"`
	Model      json.RawMessage `json:"model"` // v2: {"id","providerID","variant"}; v1: {"providerID","modelID"} or string
	Finish     string          `json:"finish"`
	Error      json.RawMessage `json:"error"`
	Tokens     *opencodeTokens `json:"tokens"`
}

type opencodeTokens struct {
	Input     int `json:"input"`
	Output    int `json:"output"`
	Reasoning int `json:"reasoning"`
	Cache     struct {
		Read  int `json:"read"`
		Write int `json:"write"`
	} `json:"cache"`
}

func (t *opencodeTokens) contextTotal() int {
	if t == nil {
		return 0
	}
	return t.Input + t.Cache.Read + t.Cache.Write
}

func opencodeAssistantModel(d *opencodeAssistantData) (model, variant string) {
	if len(d.Model) > 0 && string(d.Model) != "null" {
		m, v := opencodeParseModelSpec(string(d.Model))
		if m != "" {
			return m, v
		}
		var s string
		if json.Unmarshal(d.Model, &s) == nil && s != "" {
			return s, ""
		}
	}
	id := strings.TrimSpace(d.ModelID)
	prov := strings.TrimSpace(d.ProviderID)
	return opencodeJoinModel(prov, id), ""
}

// opencodeErrInfo：解析 OpenCode 的 error 字段（可能是字符串，或 {"type":"...","message":"..."} / {"name":"...","data":{"message":"..."}}）
func opencodeErrInfo(raw json.RawMessage) (errType, errMsg string) {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return "", ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return "", strings.TrimSpace(s)
	}
	var obj struct {
		Type    string `json:"type"`
		Name    string `json:"name"`
		Message string `json:"message"`
		Data    struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		errType = strings.TrimSpace(cmp.Or(obj.Type, obj.Name))
		errMsg = strings.TrimSpace(cmp.Or(obj.Message, obj.Data.Message))
		if errMsg == "" && errType != "" {
			errMsg = errType
		}
		return errType, errMsg
	}
	return "", strings.TrimSpace(string(raw))
}

func opencodeExtractUserText(raw []byte) string {
	var u struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &u) == nil {
		return strings.TrimSpace(u.Text)
	}
	return ""
}

func opencodeUserMsgText(m opencodeRawMsg) string {
	if t := opencodeExtractUserText(m.data); t != "" {
		return t
	}
	var sb strings.Builder
	for _, p := range m.parts {
		if p.partType != "text" {
			continue
		}
		var pd struct {
			Text      string `json:"text"`
			Synthetic bool   `json:"synthetic"`
		}
		if json.Unmarshal(p.data, &pd) == nil && !pd.Synthetic && strings.TrimSpace(pd.Text) != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(pd.Text)
		}
	}
	return strings.TrimSpace(sb.String())
}

var opencodeSesIDRe = regexp.MustCompile(`\bses_[A-Za-z0-9_-]+\b`)

type opencodeContentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func opencodeIsSubagentTool(name string) bool {
	return strings.EqualFold(name, "task") || strings.EqualFold(name, "subagent")
}

func (r *opencodeReader) noteSubagent(callID, rawName string, stateMap, meta map[string]any, output string, content []opencodeContentItem) {
	if !opencodeIsSubagentTool(rawName) {
		return
	}
	if childID := opencodeToolChildID(stateMap, meta, output, content); childID != "" {
		r.subs[callID] = childID
	}
}

// feed：把该会话当前全部消息喂给 reader，仅输出尚未输出的新 Entry（全量读和增量跟读共用）
func (r *opencodeReader) feed(msgs []opencodeRawMsg) []Entry {
	if r.done == nil {
		r.done = map[string]bool{}
		r.partDone = map[string]bool{}
		r.toolUsed = map[string]bool{}
		r.errDone = map[string]bool{}
		r.msgRevs = map[string]int64{}
		r.partRevs = map[string]int64{}
		r.subs = map[string]string{}
	}
	var out []Entry
	for mi, m := range msgs {
		r.lastAt = max(r.lastAt, max(m.timeUpdated, m.timeCreated))
		if r.done[m.id] {
			continue
		}
		hasLaterMsg := mi < len(msgs)-1
		ts := stampOf(m.timeCreated)
		switch m.msgType {
		case "user":
			text := opencodeUserMsgText(m)
			// v1 里用户消息的正文在 part 文件里，如果刚建消息还没写完 part 且是最后一条，先等一拍
			if text == "" && len(m.parts) == 0 && !hasLaterMsg && m.timeCreated > 0 && time.Since(time.UnixMilli(m.timeCreated)) < 2*time.Second {
				continue
			}
			r.done[m.id] = true
			r.msgRevs[m.id] = opencodeMsgRev(m)
			r.users++
			if text != "" {
				r.uTexts = append(r.uTexts, text)
				out = append(out, Entry{
					Role:   "user",
					TS:     ts,
					Blocks: []Block{{T: "text", Text: clip(text, maxTextLen)}},
				})
			}

		case "assistant":
			var ad opencodeAssistantData
			_ = json.Unmarshal(m.data, &ad)
			model, variant := opencodeAssistantModel(&ad)
			if model != "" {
				r.model = model
				r.lastModelTS = stampOf(cmp.Or(ad.Time.Completed, m.timeUpdated, m.timeCreated))
			}
			if variant != "" {
				r.variant = variant
			}
			if ag := strings.ToLower(strings.TrimSpace(cmp.Or(ad.Agent, ad.Mode))); ag != "" {
				r.agent = ag
			}
			if tok := ad.Tokens.contextTotal(); tok > 0 {
				r.usage = &ContextUsage{TotalTokens: tok, Model: cmp.Or(model, r.model)}
				r.peak = max(r.peak, tok)
			}
			msgFinished := ad.Time.Completed > 0 || ad.Finish != "" || hasLaterMsg
			errType, errMsg := opencodeErrInfo(ad.Error)
			msgErrored := errMsg != "" || strings.EqualFold(ad.Finish, "error")
			msgAborted := strings.EqualFold(errType, "aborted") || strings.Contains(strings.ToLower(errMsg), "interrupted")
			allPartsDone := true
			for pi, p := range m.parts {
				if r.partDone[p.key] {
					continue
				}
				partReady := msgFinished || pi < len(m.parts)-1
				pts := cmp.Or(stampOf(p.timeCreated), ts)
				es, finished := r.processPart(p, pts, cmp.Or(model, r.model), partReady, msgFinished, msgErrored, msgAborted)
				out = append(out, es...)
				if finished {
					r.partDone[p.key] = true
					r.partRevs[p.key] = opencodePartRev(p)
					delete(r.toolUsed, p.key)
				} else {
					allPartsDone = false
				}
			}
			// 助手级错误（非 aborted 报错显示出错提示；aborted 显示已打断）
			if !r.errDone[m.id] && errMsg != "" {
				r.errDone[m.id] = true
				if msgAborted {
					out = append(out, noteEntry("已打断", cmp.Or(stampOf(ad.Time.Completed), ts)))
				} else {
					out = append(out, noteEntry("出错了："+oneLine(errMsg, 300), cmp.Or(stampOf(ad.Time.Completed), ts)))
				}
			}
			if msgFinished && allPartsDone {
				r.done[m.id] = true
				r.msgRevs[m.id] = opencodeMsgRev(m)
			}

		case "idle":
			r.done[m.id] = true
			r.msgRevs[m.id] = opencodeMsgRev(m)

		case "synthetic":
			r.done[m.id] = true
			r.msgRevs[m.id] = opencodeMsgRev(m)
			var syn struct {
				Metadata struct {
					Source string `json:"source"`
					State  string `json:"state"`
					Exit   *int   `json:"exit"`
				} `json:"metadata"`
			}
			if json.Unmarshal(m.data, &syn) == nil && syn.Metadata.Source == "shell" && syn.Metadata.State != "" {
				msg := "后台命令已完成"
				if syn.Metadata.State == "error" || syn.Metadata.State == "failed" {
					msg = "后台命令失败"
				} else if syn.Metadata.Exit != nil && *syn.Metadata.Exit != 0 {
					msg = fmt.Sprintf("后台命令已结束（退出码 %d）", *syn.Metadata.Exit)
				}
				out = append(out, noteEntry(msg, ts))
			}

		case "system":
			r.done[m.id] = true
			r.msgRevs[m.id] = opencodeMsgRev(m)
			var sys struct {
				Metadata struct {
					Notice string `json:"notice"`
				} `json:"metadata"`
				Description string `json:"description"`
			}
			if json.Unmarshal(m.data, &sys) == nil {
				if strings.Contains(strings.ToLower(sys.Metadata.Notice), "compact") ||
					strings.Contains(strings.ToLower(sys.Description), "compact") {
					r.usage = nil
					out = append(out, noteEntry("上下文已压缩", ts))
				}
			}

		default:
			r.done[m.id] = true
			r.msgRevs[m.id] = opencodeMsgRev(m)
		}
	}
	order := make([]string, len(msgs))
	for i, m := range msgs {
		order[i] = m.id
	}
	r.msgOrder = order
	return out
}

func (r *opencodeReader) processPart(p opencodeRawPart, ts, model string, partReady, msgFinished, msgErrored, msgAborted bool) ([]Entry, bool) {
	switch p.partType {
	case "reasoning":
		var d struct {
			Text string `json:"text"`
			Time struct {
				End int64 `json:"end"`
			} `json:"time"`
		}
		_ = json.Unmarshal(p.data, &d)
		if !partReady && d.Time.End == 0 {
			return nil, false
		}
		if strings.TrimSpace(d.Text) == "" {
			return nil, true
		}
		return []Entry{{
			Role:   "assistant",
			TS:     ts,
			Model:  model,
			Blocks: []Block{{T: "thinking", Text: clip(strings.TrimSpace(d.Text), maxTextLen)}},
		}}, true

	case "text":
		var d struct {
			Text      string `json:"text"`
			Synthetic bool   `json:"synthetic"`
			Ignored   bool   `json:"ignored"`
			Time      struct {
				End int64 `json:"end"`
			} `json:"time"`
		}
		_ = json.Unmarshal(p.data, &d)
		if !partReady && d.Time.End == 0 {
			return nil, false
		}
		if d.Synthetic || d.Ignored || strings.TrimSpace(d.Text) == "" {
			return nil, true
		}
		return []Entry{{
			Role:   "assistant",
			TS:     ts,
			Model:  model,
			Blocks: []Block{{T: "text", Text: clip(strings.TrimSpace(d.Text), maxTextLen)}},
		}}, true

	case "tool":
		var d struct {
			ID     string `json:"id"`
			CallID string `json:"callID"`
			Name   string `json:"name"`
			Tool   string `json:"tool"` // v1 字段名
			State  struct {
				Status   string                `json:"status"` // pending | running | completed | error
				Input    json.RawMessage       `json:"input"`
				Output   string                `json:"output"`
				Content  []opencodeContentItem `json:"content"`
				Error    json.RawMessage       `json:"error"`
				Metadata map[string]any        `json:"metadata"`
			} `json:"state"`
		}
		if json.Unmarshal(p.data, &d) != nil {
			return nil, partReady
		}
		rawName := strings.TrimSpace(cmp.Or(d.Name, d.Tool))
		if rawName == "" {
			return nil, partReady
		}
		callID := cmp.Or(strings.TrimSpace(p.callID), strings.TrimSpace(d.ID), strings.TrimSpace(d.CallID), "oc-"+p.key)
		status := strings.ToLower(strings.TrimSpace(d.State.Status))
		final := status == "completed" || status == "error"
		// pending 且参数还是空的（正在流式拼参数）：绝不因存在并行后续 part（partReady）提前输出空参 tool_use，
		// 必须等状态离开 pending、参数非空或整条消息已结束再输出
		if status == "pending" && !r.toolUsed[p.key] && opencodeEmptyInput(d.State.Input) && !msgFinished {
			return nil, false
		}
		var out []Entry
		if !r.toolUsed[p.key] {
			r.toolUsed[p.key] = true
			normName, normInput := opencodeTool(rawName, d.State.Input)
			out = append(out, Entry{
				Role:  "assistant",
				TS:    ts,
				Model: model,
				Blocks: []Block{{
					T:     "tool_use",
					ID:    callID,
					Name:  normName,
					Input: normInput,
					Files: fileChanges(normName, normInput, false),
				}},
			})
		}
		// 记录 task / subagent 子代理映射（无论还在跑还是已结束）
		if opencodeIsSubagentTool(rawName) {
			var rawObj map[string]any
			var stateMap map[string]any
			if json.Unmarshal(p.data, &rawObj) == nil {
				stateMap, _ = rawObj["state"].(map[string]any)
			}
			r.noteSubagent(callID, rawName, stateMap, d.State.Metadata, d.State.Output, d.State.Content)
		}
		if !final {
			if msgErrored {
				msg := "未完成"
				if msgAborted {
					msg = "已打断"
				}
				out = append(out, Entry{
					Role: "user",
					TS:   cmp.Or(stampOf(p.timeUpdated), ts),
					Blocks: []Block{{
						T:       "tool_result",
						ID:      callID,
						Text:    msg,
						IsError: true,
					}},
				})
				return out, true
			}
			return out, false
		}
		resText := d.State.Output
		if resText == "" && len(d.State.Content) > 0 {
			var sb strings.Builder
			for _, c := range d.State.Content {
				if sb.Len() > 0 {
					sb.WriteString("\n")
				}
				switch c.Type {
				case "text":
					sb.WriteString(c.Text)
				case "image":
					sb.WriteString("[图片]")
				}
			}
			resText = sb.String()
		}
		isErr := status == "error"
		if isErr {
			_, errMsg := opencodeErrInfo(d.State.Error)
			resText = cmp.Or(errMsg, resText, "出错了")
		}
		out = append(out, Entry{
			Role: "user",
			TS:   cmp.Or(stampOf(p.timeUpdated), ts),
			Blocks: []Block{{
				T:       "tool_result",
				ID:      callID,
				Text:    clip(resText, maxResultLen),
				IsError: isErr,
			}},
		})
		return out, true

	case "compaction":
		if !partReady {
			return nil, false
		}
		r.usage = nil
		return []Entry{noteEntry("上下文已压缩", ts)}, true

	case "step-finish":
		if !partReady {
			return nil, false
		}
		var sf struct {
			Tokens *opencodeTokens `json:"tokens"`
		}
		if json.Unmarshal(p.data, &sf) == nil {
			if tok := sf.Tokens.contextTotal(); tok > 0 {
				r.usage = &ContextUsage{TotalTokens: tok, Model: cmp.Or(model, r.model)}
				r.peak = max(r.peak, tok)
			}
		}
		return nil, true

	case "step-start", "file", "patch":
		// 附属步骤标记 / patch 元数据：文件改动已由 Edit/Write 工具卡呈现，跳过避免重复噪音
		return nil, partReady
	}
	return nil, partReady
}

func opencodeEmptyInput(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == "" || s == "null" || s == "{}"
}

func opencodeToolChildID(stateMap, meta map[string]any, output string, content []opencodeContentItem) string {
	keys := []string{"childSessionID", "childSessionId", "child_session_id", "sessionID", "sessionId", "session_id"}
	pickFrom := func(m map[string]any) string {
		if m == nil {
			return ""
		}
		for _, k := range keys {
			if v, ok := m[k].(string); ok {
				if s := strings.TrimSpace(v); sessionIDRe.MatchString(s) {
					return s
				}
			}
		}
		return ""
	}
	if id := pickFrom(meta); id != "" {
		return id
	}
	if id := pickFrom(stateMap); id != "" {
		return id
	}
	if stateMap != nil {
		if subMeta, ok := stateMap["metadata"].(map[string]any); ok {
			if id := pickFrom(subMeta); id != "" {
				return id
			}
		}
	}
	if m := opencodeSesIDRe.FindString(output); m != "" && sessionIDRe.MatchString(m) {
		return m
	}
	for _, c := range content {
		if m := opencodeSesIDRe.FindString(c.Text); m != "" && sessionIDRe.MatchString(m) {
			return m
		}
	}
	return ""
}

// readOpencodeEntries：读取整个会话转成 Entry，超过 limit 只留最后 limit 条（与 readAgyEntries / readCodexEntries 同签名）
func readOpencodeEntries(info SessionInfo, limit int) ([]Entry, bool, error) {
	msgs, err := opencodeLoadMessages(info.path, info.ID)
	if err != nil {
		return nil, false, err
	}
	var r opencodeReader
	out := r.feed(msgs)
	truncated := false
	if limit > 0 && len(out) > limit {
		out, truncated = out[len(out)-limit:], true
	}
	return out, truncated, nil
}

// ---- 工具名与参数规范化 ----

// opencodeTool：把 OpenCode 的工具名与入参规范化成前端统一的 Claude 工具形状
func opencodeTool(name string, raw json.RawMessage) (string, json.RawMessage) {
	var in map[string]any
	if json.Unmarshal(raw, &in) != nil || in == nil {
		return opencodeNormToolName(name), clipInput(raw)
	}
	str := func(keys ...string) string {
		for _, k := range keys {
			if s, ok := in[k].(string); ok && s != "" {
				return s
			}
		}
		return ""
	}
	num := func(keys ...string) (int, bool) {
		for _, k := range keys {
			switch v := in[k].(type) {
			case float64:
				return int(v), true
			case string:
				if n, err := strconv.Atoi(v); err == nil {
					return n, true
				}
			}
		}
		return 0, false
	}

	out := map[string]any{}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "read":
		name = "Read"
		if p := str("file_path", "filePath", "path"); p != "" {
			out["file_path"] = p
		}
		if v, ok := num("offset", "start_line"); ok && v > 0 {
			out["offset"] = v
		}
		if v, ok := num("limit"); ok && v > 0 {
			out["limit"] = v
		}
	case "write":
		name = "Write"
		if p := str("file_path", "filePath", "path"); p != "" {
			out["file_path"] = p
		}
		if c, ok := in["content"].(string); ok {
			out["content"] = c
		}
	case "edit":
		name = "Edit"
		if p := str("file_path", "filePath", "path"); p != "" {
			out["file_path"] = p
		}
		if oldStr, ok := opencodePickString(in, "old_string", "oldString", "old_text"); ok {
			out["old_string"] = oldStr
		}
		if newStr, ok := opencodePickString(in, "new_string", "newString", "new_text"); ok {
			out["new_string"] = newStr
		}
		if in["replaceAll"] == true || in["replace_all"] == true {
			out["replace_all"] = true
		}
	case "shell", "bash", "execute":
		name = "Bash"
		out["command"] = str("command", "cmd", "code")
		if d := str("description"); d != "" {
			out["description"] = d
		}
		if c := str("cwd", "workdir"); c != "" {
			out["cwd"] = c
		}
	case "grep":
		name = "Grep"
		out["pattern"] = str("pattern", "query")
		if p := str("path", "directory"); p != "" {
			out["path"] = p
		}
		if g := str("glob", "include"); g != "" {
			out["glob"] = g
		}
	case "glob":
		name = "Glob"
		out["pattern"] = str("pattern")
		if p := str("path", "directory"); p != "" {
			out["path"] = p
		}
	case "webfetch":
		name = "WebFetch"
		out["url"] = str("url", "URL")
		if p := str("prompt"); p != "" {
			out["prompt"] = p
		}
	case "websearch":
		name = "WebSearch"
		out["query"] = str("query", "q")
	case "task", "subagent":
		name = "Agent"
		if p := str("prompt", "task", "message"); p != "" {
			out["prompt"] = p
		}
		if d := str("description", "title"); d != "" {
			out["description"] = d
		}
		if st := str("subagent_type", "subagentType", "agent", "type"); st != "" {
			out["subagent_type"] = st
		}
	case "question":
		name = "AskUserQuestion"
		if qs, ok := in["questions"].([]any); ok {
			list := make([]map[string]any, 0, len(qs))
			for _, rawQ := range qs {
				qm, _ := rawQ.(map[string]any)
				qtext, _ := qm["question"].(string)
				if qtext == "" {
					continue
				}
				item := map[string]any{"question": qtext}
				if h, ok := qm["header"].(string); ok && h != "" {
					item["header"] = h
				}
				if qm["multiple"] == true || qm["multiSelect"] == true {
					item["multiSelect"] = true
				}
				if rawOpts, ok := qm["options"].([]any); ok {
					opts := make([]map[string]any, 0, len(rawOpts))
					for _, o := range rawOpts {
						switch v := o.(type) {
						case string:
							opts = append(opts, map[string]any{"label": v})
						case map[string]any:
							opts = append(opts, v)
						}
					}
					item["options"] = opts
				}
				list = append(list, item)
			}
			out["questions"] = list
		} else {
			out = in
		}
	case "todowrite":
		name = "TodoWrite"
		if todos, ok := in["todos"]; ok {
			out["todos"] = todos
		} else {
			out = in
		}
	default:
		return name, clipInput(raw)
	}
	return name, clipInput(mustJSON(out))
}

func opencodeNormToolName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "read":
		return "Read"
	case "write":
		return "Write"
	case "edit":
		return "Edit"
	case "shell", "bash", "execute":
		return "Bash"
	case "grep":
		return "Grep"
	case "glob":
		return "Glob"
	case "webfetch":
		return "WebFetch"
	case "websearch":
		return "WebSearch"
	case "task", "subagent":
		return "Agent"
	case "question":
		return "AskUserQuestion"
	case "todowrite":
		return "TodoWrite"
	}
	return name
}

func opencodePickString(m map[string]any, keys ...string) (string, bool) {
	for _, k := range keys {
		if s, ok := m[k].(string); ok {
			return s, true
		}
	}
	return "", false
}

// ---- 上下文窗口推断 ----

// opencodeContextWindow：按模型名推断上下文窗口大小；未知模型按峰值兜底，推不出返回 0
func opencodeContextWindow(model string, total, peak int) int {
	m := strings.ToLower(model)
	hi := max(total, peak)
	switch {
	case strings.Contains(m, "gemini"):
		return 1_000_000
	case strings.Contains(m, "claude"):
		if strings.Contains(m, "[1m]") || hi > 200_000 {
			return 1_000_000
		}
		return 200_000
	case strings.Contains(m, "gpt-5") || strings.Contains(m, "gpt-6"):
		if hi > 200_000 {
			return 400_000
		}
		return 200_000
	case strings.Contains(m, "deepseek") || strings.Contains(m, "qwen") || strings.Contains(m, "glm") || strings.Contains(m, "kimi"):
		if hi > 128_000 {
			return 200_000
		}
		return 128_000
	case strings.Contains(m, "grok"):
		if hi > 256_000 {
			return 1_000_000
		}
		return 256_000
	case hi > 200_000:
		return 1_000_000
	default:
		return 0
	}
}

// ---- 安全删除会话 ----

// opencodeSQLiteDescendants：直接以只读方式实时查询 opencode.db（绝不走可能过期的内存索引缓存），
// 检查 rootID 是否存在并沿 parent_id 做防环 BFS 收集全部后代会话 ID（含已归档），任何 DB/表/查询错误一律向上返回。
func (s *Server) opencodeSQLiteDescendants(rootID string) (rootExists bool, descendants []string, err error) {
	if !sessionIDRe.MatchString(rootID) {
		return false, nil, errors.New("会话 ID 不合法")
	}
	dbPath := s.opencodeDBPath()
	if dbPath == "" {
		return false, nil, errors.New("未配置 OpenCode 数据库路径")
	}
	db, err := opencodeOpenDB(dbPath)
	if err != nil {
		return false, nil, err
	}
	defer db.Close()

	tables, err := opencodeTables(db)
	if err != nil {
		return false, nil, err
	}
	table := ""
	switch {
	case tables["session_v2"]:
		table = "session_v2"
	case tables["session"]:
		table = "session"
	default:
		return false, nil, errors.New("opencode.db 缺少会话表（session_v2 / session）")
	}

	cols, err := opencodeTableCols(db, table)
	if err != nil {
		return false, nil, err
	}
	col := func(name, fallback string) string {
		if cols[name] {
			return name
		}
		return fallback
	}
	q := fmt.Sprintf("SELECT id, %s, %s FROM %s",
		col("parent_id", "''"),
		col("time_created", "0"),
		table,
	)
	rows, err := db.Query(q)
	if err != nil {
		return false, nil, err
	}
	defer rows.Close()

	type childNode struct {
		id      string
		created int64
	}
	byParent := map[string][]childNode{}
	for rows.Next() {
		var id string
		var parentID sql.NullString
		var created sql.NullInt64
		if err := rows.Scan(&id, &parentID, &created); err != nil {
			return false, nil, err
		}
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if id == rootID {
			rootExists = true
		}
		if pid := strings.TrimSpace(parentID.String); pid != "" {
			byParent[pid] = append(byParent[pid], childNode{id: id, created: created.Int64})
		}
	}
	if err := rows.Err(); err != nil {
		return false, nil, err
	}
	if !rootExists {
		return false, nil, fmt.Errorf("opencode.db 中找不到会话 %s", rootID)
	}

	for pid := range byParent {
		kids := byParent[pid]
		sort.Slice(kids, func(i, j int) bool {
			if kids[i].created != kids[j].created {
				return kids[i].created < kids[j].created
			}
			return kids[i].id < kids[j].id
		})
		byParent[pid] = kids
	}

	visited := map[string]bool{rootID: true}
	queue := []string{rootID}
	out := []string{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range byParent[cur] {
			if child.id == "" || visited[child.id] {
				continue
			}
			if !sessionIDRe.MatchString(child.id) {
				return true, nil, fmt.Errorf("opencode.db 中后代会话 ID %q 不合法", child.id)
			}
			visited[child.id] = true
			out = append(out, child.id)
			queue = append(queue, child.id)
		}
	}
	return true, out, nil
}

// trashOpencodeSession：删除 OpenCode 会话。
//   - SQLite 会话：绝对不挪动/删除 opencode.db！串行加锁并分配独占临时备份目录，实时查询 opencode.db 发现全部后代子会话，
//     先通过 `opencode session export` 无损导出主会话及全部后代子会话并校验非空 JSON 对象、落盘 meta.json 后，
//     再调用 `opencode session delete <id>` 从库中安全删掉。
//   - v1 JSON 会话：校验路径在 storage 内后，把会话 JSON、message/<id> 及每条消息的 part/<msgID> 一并挪进独占回收站目录。
func (s *Server) trashOpencodeSession(project string, info SessionInfo) (string, error) {
	if !sessionIDRe.MatchString(info.ID) {
		return "", errors.New("会话 ID 不合法")
	}
	if s != nil {
		s.opencodeTrashMu.Lock()
		defer s.opencodeTrashMu.Unlock()
	}
	trashBase := filepath.Join(s.agentHome(agentOpencode), ".rcweb-trash")
	allocTrashDir := func() (string, error) {
		if err := os.MkdirAll(trashBase, 0o700); err != nil {
			return "", err
		}
		return os.MkdirTemp(trashBase, time.Now().Format("20060102-150405")+"-"+info.ID+"-*")
	}
	s.opencodeInvalidate()
	sessMeta, _ := s.opencodeByID(info.ID)
	sessPath := cmp.Or(info.path, sessMeta.path)

	// v1 独立 JSON 文件存储：严格校验位于 storage 目录内后连同 message/part 一并挪进回收站
	if strings.HasSuffix(sessPath, ".json") && filepath.Base(sessPath) != "opencode.db" {
		storageDir := s.opencodeStorageDir()
		if storageDir == "" || !underDir(storageDir, sessPath) {
			return "", errors.New("会话文件路径不在 OpenCode 存储目录内，已拒绝删除")
		}
		dest, err := allocTrashDir()
		if err != nil {
			return "", err
		}
		var moved []string
		// 先扫描该会话全部消息对应的 part/<msgID> 目录（须在挪走 message/<id> 之前收集）
		msgDir := filepath.Join(storageDir, "message", info.ID)
		var partDirs []string
		if underDir(storageDir, msgDir) {
			if entries, err := os.ReadDir(msgDir); err == nil {
				seenPart := map[string]bool{}
				for _, e := range entries {
					if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
						continue
					}
					msgID := strings.TrimSuffix(e.Name(), ".json")
					if data, err := os.ReadFile(filepath.Join(msgDir, e.Name())); err == nil {
						var hdr struct {
							ID string `json:"id"`
						}
						if json.Unmarshal(data, &hdr) == nil {
							if alt := strings.TrimSpace(hdr.ID); alt != "" {
								msgID = alt
							}
						}
					}
					if msgID == "" || strings.ContainsAny(msgID, "/\\") || msgID == "." || msgID == ".." || seenPart[msgID] {
						continue
					}
					seenPart[msgID] = true
					pd := filepath.Join(storageDir, "part", msgID)
					if _, err := os.Lstat(pd); err == nil && underDir(storageDir, pd) {
						partDirs = append(partDirs, pd)
					}
				}
			}
		}
		if _, err := os.Lstat(sessPath); err == nil {
			if err := os.Rename(sessPath, filepath.Join(dest, filepath.Base(sessPath))); err != nil {
				return "", fmt.Errorf("挪 %s 失败: %w", sessPath, err)
			}
			moved = append(moved, sessPath)
		}
		if _, err := os.Lstat(msgDir); err == nil && underDir(storageDir, msgDir) {
			dstMsgRoot := filepath.Join(dest, "message")
			if err := os.MkdirAll(dstMsgRoot, 0o700); err != nil {
				return "", err
			}
			if err := os.Rename(msgDir, filepath.Join(dstMsgRoot, info.ID)); err != nil {
				return "", fmt.Errorf("挪 %s 失败: %w", msgDir, err)
			}
			moved = append(moved, msgDir)
		}
		if len(partDirs) > 0 {
			dstPartRoot := filepath.Join(dest, "part")
			if err := os.MkdirAll(dstPartRoot, 0o700); err != nil {
				return "", err
			}
			for _, pd := range partDirs {
				if err := os.Rename(pd, filepath.Join(dstPartRoot, filepath.Base(pd))); err != nil {
					return "", fmt.Errorf("挪 %s 失败: %w", pd, err)
				}
				moved = append(moved, pd)
			}
		}
		meta, err := json.MarshalIndent(map[string]any{
			"project": project, "agent": agentOpencode, "sessionId": info.ID, "title": cmp.Or(info.Title, sessMeta.title),
			"originalPaths": moved, "deletedAt": time.Now().Format(time.RFC3339),
		}, "", "  ")
		if err != nil {
			return "", fmt.Errorf("生成回收站元数据失败: %w", err)
		}
		if err := os.WriteFile(filepath.Join(dest, "meta.json"), meta, 0o600); err != nil {
			return "", fmt.Errorf("写入回收站元数据失败: %w", err)
		}
		if s.titles != nil {
			_ = s.titles.set(info.ID, "")
		}
		s.opencodeInvalidate()
		return dest, nil
	}

	// SQLite 存储：先检查自定义目录名安全性，绝不允许在无法定向 XDG_DATA_HOME 时误删默认库
	if err := s.agentEnvErr(agentOpencode); err != nil {
		return "", fmt.Errorf("%w，已拒绝删除以免误删默认库", err)
	}

	bin, err := exec.LookPath(s.agentBin(agentOpencode))
	if err != nil {
		return "", errors.New("找不到 opencode 命令，无法安全删除 opencode.db 中的会话")
	}

	// 实时直连只读 SQLite 发现主会话与全部后代会话（fail-closed：任何 DB 错误或主会话不存在立即中止）
	rootExists, descendants, err := s.opencodeSQLiteDescendants(info.ID)
	if err != nil {
		return "", fmt.Errorf("查询 opencode.db 后代会话失败，已中止删除: %w", err)
	}
	if !rootExists {
		return "", fmt.Errorf("opencode.db 中不存在会话 %s，已中止删除", info.ID)
	}
	if descendants == nil {
		descendants = []string{}
	}

	dest, err := allocTrashDir()
	if err != nil {
		return "", err
	}
	cleanup := func() { _ = os.RemoveAll(dest) }

	exportIDs := make([]string, 0, 1+len(descendants))
	exportIDs = append(exportIDs, info.ID)
	exportIDs = append(exportIDs, descendants...)
	exportedFiles := make([]string, 0, len(exportIDs))

	childEnvVars := s.agentChildEnv(agentOpencode)
	for _, sid := range exportIDs {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		cmd := exec.CommandContext(ctx, bin, "session", "export", sid)
		cmd.Env = childEnvVars
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		cancel()
		out := bytes.TrimSpace(stdout.Bytes())
		if runErr != nil {
			cleanup()
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = strings.TrimSpace(string(out))
			}
			if msg != "" {
				return "", fmt.Errorf("opencode session export %s 失败: %s（已中止删除）", sid, oneLine(msg, 200))
			}
			return "", fmt.Errorf("opencode session export %s 失败: %w（已中止删除）", sid, runErr)
		}
		if !isNonEmptyJSONObject(out) {
			cleanup()
			return "", fmt.Errorf("opencode session export %s 返回空或非有效 JSON 对象（已中止删除）", sid)
		}
		fname := sid + ".export.json"
		if err := os.WriteFile(filepath.Join(dest, fname), out, 0o600); err != nil {
			cleanup()
			return "", fmt.Errorf("写入会话导出文件 %s 失败: %w（已中止删除）", fname, err)
		}
		exportedFiles = append(exportedFiles, fname)
	}

	meta, err := json.MarshalIndent(map[string]any{
		"project":       project,
		"agent":         agentOpencode,
		"sessionId":     info.ID,
		"descendantIds": descendants,
		"title":         cmp.Or(info.Title, sessMeta.title),
		"dbPath":        cmp.Or(sessPath, s.opencodeDBPath()),
		"exportedFiles": exportedFiles,
		"deletedAt":     time.Now().Format(time.RFC3339),
	}, "", "  ")
	if err != nil {
		cleanup()
		return "", fmt.Errorf("生成回收站元数据失败: %w（已中止删除）", err)
	}
	if err := os.WriteFile(filepath.Join(dest, "meta.json"), meta, 0o600); err != nil {
		cleanup()
		return "", fmt.Errorf("写入回收站元数据失败: %w（已中止删除）", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "session", "delete", info.ID)
	cmd.Env = childEnvVars
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return "", fmt.Errorf("opencode session delete 失败: %s（备份已保留在 %s）", oneLine(msg, 200), dest)
		}
		return "", fmt.Errorf("opencode session delete 失败: %w（备份已保留在 %s）", err, dest)
	}
	if s.titles != nil {
		for _, sid := range exportIDs {
			_ = s.titles.set(sid, "")
		}
	}
	s.opencodeInvalidate()
	return dest, nil
}

// ---- 子代理任务与子代理回看 ----

func (s *Server) opencodeLiveChildren(parentID string) []opencodeSession {
	kids := s.opencodeChildren(parentID)
	var live []opencodeSession
	for _, c := range kids {
		if opencodeChildIsLive(c) {
			live = append(live, c)
		}
	}
	return live
}

func opencodeChildIsLive(c opencodeSession) bool {
	if c.timeArchived > 0 {
		return false
	}
	ref := max(c.mtime, c.timeBusy)
	if ref == 0 {
		return false
	}
	age := time.Since(time.UnixMilli(ref))
	if age > agentStale {
		return false
	}
	// 明确记录忙且还没 idle，或者正在压缩
	if c.timeBusy > c.timeIdle || c.timeCompacting > 0 {
		// 若库里最后一条消息已经终结（idle / stop / aborted / error），不算活跃
		ins := opencodeInspectSession(c)
		return ins.running
	}
	if age < 30*time.Second && c.idleOutcome == "" {
		ins := opencodeInspectSession(c)
		return ins.running
	}
	return false
}

// opencodeTasks：对话页上「后台在跑的」活跃子代理列表
func (s *Server) opencodeTasks(r *opencodeReader, sessionID string) []Subagent {
	out := []Subagent{}
	if !sessionIDRe.MatchString(sessionID) {
		return out
	}
	callByChild := map[string]string{}
	if r != nil {
		for callID, cid := range r.subs {
			if _, ok := callByChild[cid]; !ok {
				callByChild[cid] = callID
			}
		}
	}
	for _, c := range s.opencodeLiveChildren(sessionID) {
		ins := opencodeInspectSession(c)
		step := cmp.Or(ins.doing, ins.lastReply)
		if step == "" && ins.running {
			step = "思考中"
		}
		out = append(out, Subagent{
			ToolUseID:   cmp.Or(callByChild[c.id], "opencode:"+c.id),
			AgentID:     c.id,
			Type:        c.agent,
			Description: cmp.Or(c.title, "子代理"),
			Background:  true,
			StartedAt:   c.created,
			Step:        step,
			UpdatedAt:   c.mtime,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartedAt < out[j].StartedAt })
	return out
}

// opencodeACPChildID 从 OpenCode ACP tool_call_update 提取子代理会话 ID，优先结构化字段并跳过父会话 ID；
// structured=true 表示来自明确的结构化字段（childSessionID/sessionId），false 表示从纯文本正则推断。
func opencodeACPChildID(rawOutput json.RawMessage, text, parentID string) (id string, structured bool) {
	var m map[string]any
	if len(rawOutput) > 0 && json.Unmarshal(rawOutput, &m) == nil && m != nil {
		if id := opencodeToolChildID(m, nil, "", nil); id != "" && id != parentID {
			return id, true
		}
	}
	for _, id := range opencodeSesIDRe.FindAllString(string(rawOutput)+"\n"+text, -1) {
		if id != "" && id != parentID && sessionIDRe.MatchString(id) {
			return id, false
		}
	}
	return "", false
}

// opencodeSubagentOf：从父会话的 task 工具调用里找对应子代理会话 ID
func opencodeSubagentOf(dbOrPath, sessionID, call string) string {
	if id, ok := strings.CutPrefix(call, "opencode:"); ok && sessionIDRe.MatchString(id) {
		return id
	}
	if call == "" || dbOrPath == "" || !sessionIDRe.MatchString(sessionID) {
		return ""
	}
	msgs, err := opencodeLoadMessages(dbOrPath, sessionID)
	if err != nil {
		return ""
	}
	var rd opencodeReader
	rd.feed(msgs)
	return rd.subs[call]
}

// writeOpencodeAgent：子代理会话的分页记录与工具全文（/api/chats/{id}/agent、/api/session/agent）
func (s *Server) writeOpencodeAgent(w http.ResponseWriter, r *http.Request, sessionID, dbOrPath, cwd string) {
	q := r.URL.Query()
	id := subagentParam(q)
	validChild := func(cand string) bool {
		if !sessionIDRe.MatchString(cand) {
			return false
		}
		if sessionID == "" {
			return true
		}
		if cand == sessionID {
			return false
		}
		if sess, ok := s.opencodeByID(cand); ok {
			return sess.parentID == sessionID
		}
		return true
	}
	if id == "" {
		tool := q.Get("tool")
		fromRoom := false
		if tool != "" && sessionID != "" && s.acp != nil && s.chats != nil {
			if ch, ok := s.acp.bySessionID(agentOpencode, sessionID); ok {
				rm := s.chats.room(ch.name)
				rm.mu.Lock()
				id = rm.opencode.subs[tool]
				rm.mu.Unlock()
				fromRoom = id != ""
			}
		}
		if id != "" && fromRoom {
			if !validChild(id) {
				id = ""
			} else if _, ok := s.opencodeByID(id); !ok {
				if dbID := opencodeSubagentOf(cmp.Or(dbOrPath, s.opencodeDBPath()), sessionID, tool); dbID != "" && validChild(dbID) {
					id = dbID
				}
			}
		}
		if id == "" {
			if dbID := opencodeSubagentOf(cmp.Or(dbOrPath, s.opencodeDBPath()), sessionID, tool); validChild(dbID) {
				id = dbID
			}
		}
		if id == "" && sessionID != "" {
			if kids := s.opencodeChildren(sessionID); len(kids) == 1 && tool != "" {
				id = kids[0].id
			}
		}
	}
	if !sessionIDRe.MatchString(id) {
		writeErr(w, http.StatusNotFound, "找不到这个子代理的记录")
		return
	}
	var childInfo SessionInfo
	if sess, ok := s.opencodeByID(id); ok {
		// 统一校验最终目标会话的父会话归属，彻底阻止 room 映射或 DB 文本回退导致的跨会话串号
		if sessionID != "" && sess.parentID != sessionID {
			writeErr(w, http.StatusNotFound, "找不到这个子代理的记录")
			return
		}
		childInfo = s.opencodeInfo(sess)
	} else {
		path := cmp.Or(dbOrPath, s.opencodeDBPath())
		if !isFile(path) {
			writeErr(w, http.StatusNotFound, "这个子代理的会话记录不在了")
			return
		}
		childInfo = SessionInfo{ID: id, Agent: agentOpencode, path: path}
	}
	entries, _, err := readOpencodeEntries(childInfo, sessionLimit)
	if err != nil {
		writeErr(w, http.StatusNotFound, "读不了这个子代理的记录")
		return
	}
	if q.Get("ids") != "" {
		tools := findTools(entries, toolIDs(r))
		s.anchorTools(tools, cwd)
		writeJSON(w, map[string]any{"tools": tools})
		return
	}
	before, limit := pageParams(r)
	writeJSON(w, map[string]any{"agentId": id, "page": pageOf(entries, 0, before, limit)})
}

// ---- 会话尾部状态检查（给 opencode_scan.go 与 opencodeLiveChildren 共用） ----

type opencodeInspection struct {
	running    bool
	compacting bool
	activeTool string
	doing      string
	lastReply  string
	lastErr    string
	lastErrAt  int64
	aborted    bool
	worked     bool
	model      string
	variant    string
	agent      string
	ctxTokens  int
	peakTokens int
	turnAt     int64
}

func opencodeInspectSession(sess opencodeSession) opencodeInspection {
	var ins opencodeInspection
	ins.model = sess.model
	ins.variant = sess.variant
	ins.agent = sess.agent
	ins.turnAt = max(sess.mtime, max(sess.timeBusy, sess.timeIdle))
	ins.compacting = sess.timeCompacting > 0

	msgs, err := opencodeLoadMessages(sess.path, sess.id)
	if err != nil || len(msgs) == 0 {
		if sess.timeBusy > sess.timeIdle && time.Since(time.UnixMilli(max(sess.mtime, sess.timeBusy))) < agentStale {
			ins.running = true
		}
		return ins
	}

	var lastMsg opencodeRawMsg
	var lastAssistant *opencodeRawMsg
	var lastAssistantData opencodeAssistantData
	var activePart *opencodeRawPart
	var lastUserIdx = -1

	for i := range msgs {
		m := msgs[i]
		lastMsg = m
		ins.turnAt = max(ins.turnAt, max(m.timeUpdated, m.timeCreated))
		switch m.msgType {
		case "user":
			activePart = nil
			lastUserIdx = i
		case "idle":
			activePart = nil
		case "assistant":
			// 仅当前（最新）一轮尚未完结的 assistant 消息里未完成的工具算活跃；早先轮次的残留工具一律清零
			activePart = nil
			var ad opencodeAssistantData
			_ = json.Unmarshal(m.data, &ad)
			if model, variant := opencodeAssistantModel(&ad); model != "" {
				ins.model = model
				if variant != "" {
					ins.variant = variant
				}
			}
			if ag := strings.ToLower(strings.TrimSpace(cmp.Or(ad.Agent, ad.Mode))); ag != "" {
				ins.agent = ag
			}
			if tok := ad.Tokens.contextTotal(); tok > 0 {
				ins.ctxTokens = tok
				ins.peakTokens = max(ins.peakTokens, tok)
			}
			_, errMsg := opencodeErrInfo(ad.Error)
			msgTerminated := errMsg != "" || strings.EqualFold(ad.Finish, "stop") || strings.EqualFold(ad.Finish, "error") || strings.EqualFold(ad.Finish, "length")
			for pi := range m.parts {
				p := m.parts[pi]
				if p.partType == "step-finish" {
					var sf struct {
						Tokens *opencodeTokens `json:"tokens"`
					}
					if json.Unmarshal(p.data, &sf) == nil {
						if tok := sf.Tokens.contextTotal(); tok > 0 {
							ins.ctxTokens = tok
							ins.peakTokens = max(ins.peakTokens, tok)
						}
					}
				}
				if p.partType == "tool" && !msgTerminated {
					var td struct {
						Name  string `json:"name"`
						Tool  string `json:"tool"`
						State struct {
							Status string          `json:"status"`
							Input  json.RawMessage `json:"input"`
						} `json:"state"`
					}
					if json.Unmarshal(p.data, &td) == nil {
						st := strings.ToLower(strings.TrimSpace(td.State.Status))
						if st == "running" || st == "pending" {
							cp := p
							activePart = &cp
						}
					}
				}
			}
			cp := m
			lastAssistant = &cp
			lastAssistantData = ad
		}
	}

	// 检查最近一轮是否跑完过工具或输出过正文（用于自动续接重置计数）
	if lastUserIdx >= 0 {
		for i := lastUserIdx + 1; i < len(msgs); i++ {
			if msgs[i].msgType != "assistant" {
				continue
			}
			for _, p := range msgs[i].parts {
				if p.partType == "text" {
					var td struct {
						Text string `json:"text"`
					}
					if json.Unmarshal(p.data, &td) == nil && strings.TrimSpace(td.Text) != "" {
						ins.worked = true
					}
				} else if p.partType == "tool" {
					var td struct {
						State struct {
							Status string `json:"status"`
						} `json:"state"`
					}
					if json.Unmarshal(p.data, &td) == nil && strings.EqualFold(td.State.Status, "completed") {
						ins.worked = true
					}
				}
			}
		}
	}

	// 提取最后一条回复文本（最后一个 user 之后的 assistant text）
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].msgType == "user" {
			break
		}
		if msgs[i].msgType != "assistant" {
			continue
		}
		for j := len(msgs[i].parts) - 1; j >= 0; j-- {
			if msgs[i].parts[j].partType != "text" {
				continue
			}
			var td struct {
				Text      string `json:"text"`
				Synthetic bool   `json:"synthetic"`
			}
			if json.Unmarshal(msgs[i].parts[j].data, &td) == nil && !td.Synthetic && strings.TrimSpace(td.Text) != "" {
				ins.lastReply = oneLine(td.Text, 180)
				break
			}
		}
		if ins.lastReply != "" {
			break
		}
	}

	// 提取正在跑的工具描述
	if activePart != nil {
		var td struct {
			Name  string `json:"name"`
			Tool  string `json:"tool"`
			State struct {
				Input json.RawMessage `json:"input"`
			} `json:"state"`
		}
		if json.Unmarshal(activePart.data, &td) == nil {
			if rawName := cmp.Or(td.Name, td.Tool); rawName != "" {
				n, normIn := opencodeTool(rawName, td.State.Input)
				ins.activeTool = n
				ins.doing = opencodeDoing(n, normIn)
			}
		}
	}

	// 判断这一轮是运行中、出错还是空闲
	fresh := ins.turnAt > 0 && time.Since(time.UnixMilli(ins.turnAt)) < agentStale
	switch lastMsg.msgType {
	case "idle":
		var idData struct {
			Outcome string `json:"outcome"`
		}
		_ = json.Unmarshal(lastMsg.data, &idData)
		outcome := strings.ToLower(strings.TrimSpace(cmp.Or(idData.Outcome, sess.idleOutcome)))
		if lastAssistant != nil {
			errType, errMsg := opencodeErrInfo(lastAssistantData.Error)
			if errMsg != "" {
				if strings.EqualFold(errType, "aborted") || strings.Contains(strings.ToLower(errMsg), "interrupted") {
					ins.aborted = true
				} else if outcome == "" || outcome == "error" || outcome == "failed" {
					ins.lastErr = errMsg
					ins.lastErrAt = cmp.Or(lastAssistantData.Time.Completed, lastMsg.timeCreated)
				}
			}
		}
		if sess.timeBusy > sess.timeIdle && sess.timeBusy > lastMsg.timeCreated && fresh {
			ins.running = true
		}

	case "assistant":
		errType, errMsg := opencodeErrInfo(lastAssistantData.Error)
		if errMsg != "" {
			if strings.EqualFold(errType, "aborted") || strings.Contains(strings.ToLower(errMsg), "interrupted") {
				ins.aborted = true
			} else {
				ins.lastErr = errMsg
				ins.lastErrAt = cmp.Or(lastAssistantData.Time.Completed, lastMsg.timeUpdated, lastMsg.timeCreated)
			}
			break
		}
		switch {
		case activePart != nil && fresh:
			ins.running = true
		case lastAssistantData.Time.Completed == 0 && lastAssistantData.Finish == "" && fresh:
			ins.running = true
		case lastAssistantData.Finish == "tool-calls" && fresh && (sess.timeBusy > sess.timeIdle || sess.timeIdle == 0):
			ins.running = true
		}

	case "user":
		if fresh && (sess.timeBusy >= lastMsg.timeCreated || sess.timeIdle < lastMsg.timeCreated) {
			ins.running = true
		}
	}
	if ins.compacting && fresh {
		ins.running = true
	}
	return ins
}

func opencodeDoing(name string, input json.RawMessage) string {
	var in struct {
		Command string `json:"command"`
		File    string `json:"file_path"`
		Path    string `json:"path"`
		Pattern string `json:"pattern"`
		Query   string `json:"query"`
		URL     string `json:"url"`
		Desc    string `json:"description"`
	}
	_ = json.Unmarshal(input, &in)
	switch {
	case in.Command != "":
		return oneLine("运行 "+in.Command, 100)
	case in.File != "" || in.Path != "":
		return oneLine(name+" "+filepath.Base(cmp.Or(in.File, in.Path)), 100)
	case in.Desc != "":
		return oneLine(name+" "+in.Desc, 100)
	case in.Pattern != "" || in.Query != "" || in.URL != "":
		return oneLine(name+" "+cmp.Or(in.Pattern, in.Query, in.URL), 100)
	}
	return "运行 " + name
}
