package main

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// DSH（DeepSeek Harness / dsh-tui）的持久化会话与配置读取。
//
// 会话路径：<DshDir>/sessions/<projectKey(cwd)>/<sessionId>/session.v4.jsonl.zstd（或明文 session.v4.jsonl）。
// dsh --profile acp 与 dsh-tui 共用同一份会话目录与事件格式（Session format v4，串联 Zstandard 帧）。
// 历史会话列表、详情回看、子代理追踪、删除回收均直接从磁盘解析；实时网页对话与工作流走标准 ACP（见 chat_dsh.go）。

const (
	dshZstdMagic   = 0xFD2FB528
	dshMaxLogBytes = 128 << 20
)

type dshIndex struct {
	mu      sync.Mutex
	dir     string
	metas   map[string]dshCachedMeta // log path → cached metadata
	list    []dshSession             // 顶层会话（不含 subagent / side）
	byID    map[string]dshSession    // 顶层会话按 ID
	allByID map[string]dshSession    // 含 subagent 在内的全部会话按 ID
	kids    map[string][]dshSession  // parentSession → subagent 会话
	at      time.Time
}

type dshCachedMeta struct {
	mtimeNano int64
	size      int64
	id        string
	cwd       string
	headerCwd string // session header 原始 cwd（dsh-acp session/resume 按它校验）
	origin    string
	parent    string
	createdAt int64
	title     string
	hasPrompt bool
	model     string
	effort    string
	mode      string
	turnOpen  bool
	skip      bool
}

type dshSession struct {
	id        string
	dir       string // 会话目录 <DshDir>/sessions/<proj>/<id>
	path      string // session.v4.jsonl.zstd 或 session.v4.jsonl
	cwd       string
	headerCwd string
	origin    string
	parent    string
	title     string
	model     string
	effort    string
	mode      string
	createdAt int64
	mtime     int64
	size      int64
	turnOpen  bool
}

func (s *Server) dshSessionsDir() string {
	return filepath.Join(s.cfg.DshDir, "sessions")
}

func (s *Server) dshInvalidate() {
	if s == nil {
		return
	}
	ix := &s.dsh
	ix.mu.Lock()
	ix.at = time.Time{}
	ix.mu.Unlock()
}

func dshFindLogFile(sessDir string) (string, os.FileInfo) {
	// 优先当前 v4 压缩日志，其次明文或其它版本
	for _, name := range []string{"session.v4.jsonl.zstd", "session.v4.jsonl"} {
		p := filepath.Join(sessDir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, fi
		}
	}
	entries, err := os.ReadDir(sessDir)
	if err != nil {
		return "", nil
	}
	var bestPath string
	var bestFI os.FileInfo
	bestVer := -1
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ver := dshLogVersion(name)
		if ver < 0 || ver < bestVer {
			continue
		}
		p := filepath.Join(sessDir, name)
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() {
			continue
		}
		if ver > bestVer || (ver == bestVer && strings.HasSuffix(name, ".zstd")) {
			bestVer, bestPath, bestFI = ver, p, fi
		}
	}
	return bestPath, bestFI
}

func dshLogVersion(name string) int {
	trimmed := strings.TrimSuffix(name, ".zstd")
	if trimmed == "session.jsonl" {
		return 0
	}
	if strings.HasPrefix(trimmed, "session.v") && strings.HasSuffix(trimmed, ".jsonl") {
		raw := strings.TrimSuffix(strings.TrimPrefix(trimmed, "session.v"), ".jsonl")
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	return -1
}

// dshAll 返回 Root 下的全部顶层 DSH 会话（不含子代理与未发消息的空会话）。
func (s *Server) dshAll() []dshSession {
	if s == nil || s.cfg == nil || s.cfg.DshDir == "" {
		return nil
	}
	ix := &s.dsh
	ix.mu.Lock()
	defer ix.mu.Unlock()
	root := s.dshSessionsDir()
	if time.Since(ix.at) >= scanTTL || ix.dir != root || ix.byID == nil {
		s.scanDshLocked()
	}
	out := make([]dshSession, len(ix.list))
	copy(out, ix.list)
	return out
}

func (s *Server) dshByID(id string) (dshSession, bool) {
	id = strings.TrimSpace(id)
	if !sessionIDRe.MatchString(id) || s == nil || s.cfg == nil || s.cfg.DshDir == "" {
		return dshSession{}, false
	}
	ix := &s.dsh
	ix.mu.Lock()
	defer ix.mu.Unlock()
	root := s.dshSessionsDir()
	if time.Since(ix.at) >= scanTTL || ix.dir != root || ix.allByID == nil {
		s.scanDshLocked()
	}
	if sess, ok := ix.allByID[id]; ok {
		return sess, true
	}
	return dshSession{}, false
}

func (s *Server) dshSubagentsOf(parentID string) []dshSession {
	if parentID == "" || s == nil || s.cfg == nil || s.cfg.DshDir == "" {
		return nil
	}
	ix := &s.dsh
	ix.mu.Lock()
	defer ix.mu.Unlock()
	root := s.dshSessionsDir()
	if time.Since(ix.at) >= scanTTL || ix.dir != root || ix.kids == nil {
		s.scanDshLocked()
	}
	kids := ix.kids[parentID]
	out := make([]dshSession, len(kids))
	copy(out, kids)
	return out
}

func (s *Server) scanDshLocked() {
	ix := &s.dsh
	root := s.dshSessionsDir()
	if ix.dir != root {
		ix.metas = map[string]dshCachedMeta{}
		ix.dir = root
	}
	if ix.metas == nil {
		ix.metas = map[string]dshCachedMeta{}
	}
	seenPaths := map[string]bool{}
	var list []dshSession
	byID := map[string]dshSession{}
	allByID := map[string]dshSession{}
	kids := map[string][]dshSession{}

	projDirs, _ := os.ReadDir(root)
	for _, pd := range projDirs {
		if !pd.IsDir() || strings.HasPrefix(pd.Name(), ".") {
			continue
		}
		pdir := filepath.Join(root, pd.Name())
		sessDirs, _ := os.ReadDir(pdir)
		for _, sd := range sessDirs {
			if !sd.IsDir() || strings.HasPrefix(sd.Name(), ".") {
				continue
			}
			sdir := filepath.Join(pdir, sd.Name())
			logPath, fi := dshFindLogFile(sdir)
			if logPath == "" || fi == nil {
				continue
			}
			seenPaths[logPath] = true
			mtimeNano, size := fi.ModTime().UnixNano(), fi.Size()
			m, ok := ix.metas[logPath]
			if !ok || m.mtimeNano != mtimeNano || m.size != size {
				m = readDshMeta(logPath, mtimeNano, size)
				ix.metas[logPath] = m
			}
			if m.skip || m.id == "" || !sessionIDRe.MatchString(m.id) {
				continue
			}
			sess := dshSession{
				id:        m.id,
				dir:       sdir,
				path:      logPath,
				cwd:       m.cwd,
				headerCwd: cmp.Or(m.headerCwd, m.cwd),
				origin:    m.origin,
				parent:    m.parent,
				title:     m.title,
				model:     m.model,
				effort:    m.effort,
				mode:      m.mode,
				createdAt: m.createdAt,
				mtime:     fi.ModTime().UnixMilli(),
				size:      size,
				turnOpen:  m.turnOpen,
			}
			allByID[sess.id] = sess
			if m.origin == "subagent" {
				if m.parent != "" {
					kids[m.parent] = append(kids[m.parent], sess)
				}
				continue
			}
			if m.origin == "side" {
				continue
			}
			if !m.hasPrompt {
				continue
			}
			if sess.cwd == "" || !underPath(s.cfg.Root, sess.cwd) {
				continue
			}
			if prev, exists := byID[sess.id]; !exists || sess.mtime > prev.mtime {
				byID[sess.id] = sess
			}
		}
	}
	for p := range ix.metas {
		if !seenPaths[p] {
			delete(ix.metas, p)
		}
	}
	list = make([]dshSession, 0, len(byID))
	for _, sess := range byID {
		list = append(list, sess)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].mtime != list[j].mtime {
			return list[i].mtime > list[j].mtime
		}
		return list[i].id < list[j].id
	})
	for pid := range kids {
		sort.Slice(kids[pid], func(i, j int) bool {
			return kids[pid][i].createdAt < kids[pid][j].createdAt
		})
	}
	ix.list, ix.byID, ix.allByID, ix.kids, ix.at = list, byID, allByID, kids, time.Now()
}

func (s *Server) dshInfo(sess dshSession) SessionInfo {
	archived := s != nil && s.archive != nil && s.archive.has(sess.id)
	return SessionInfo{
		ID:       sess.id,
		Agent:    agentDsh,
		Title:    sess.title,
		Cwd:      sess.cwd,
		Mtime:    sess.mtime,
		Size:     sess.size,
		Archived: archived,
		path:     sess.path,
	}
}

// ---- Zstandard 多帧解码（支持写入途中的尾部截断帧恢复） ----

var (
	dshZstdDecOnce sync.Once
	dshZstdDec     *zstd.Decoder
)

func getDshZstdDecoder() *zstd.Decoder {
	dshZstdDecOnce.Do(func() {
		dec, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20))
		dshZstdDec = dec
	})
	return dshZstdDec
}

// scanDshZstdFrames 按 Zstandard 帧格式扫描完整帧边界（对齐 @deepseek-ai/dsh-session-persistence-jsonl/src/zstd.ts）。
// 遇到末尾尚未写完的截断帧时停止并返回所有完整帧的截止偏移，避免读活跃会话时整文件失败。
func scanDshZstdFrames(buf []byte) int {
	offset := 0
	n := len(buf)
	for offset < n {
		start := offset
		if n-offset < 4 {
			return start
		}
		if binary.LittleEndian.Uint32(buf[offset:offset+4]) != dshZstdMagic {
			return start
		}
		offset += 4
		if offset >= n {
			return start
		}
		desc := buf[offset]
		offset++
		if (desc & 0x18) != 0 {
			return start
		}
		contentSizeFlag := desc >> 6
		singleSegment := (desc & 0x20) != 0
		checksum := (desc & 0x04) != 0
		dictFlag := desc & 0x03
		dictBytes := int(dictFlag)
		if dictFlag == 3 {
			dictBytes = 4
		}
		contentSizeBytes := 0
		if contentSizeFlag == 0 {
			if singleSegment {
				contentSizeBytes = 1
			}
		} else {
			contentSizeBytes = 1 << contentSizeFlag
		}
		remHdr := dictBytes + contentSizeBytes
		if !singleSegment {
			remHdr++
		}
		if n-offset < remHdr {
			return start
		}
		offset += remHdr

		ok := false
		for {
			if n-offset < 3 {
				return start
			}
			bh := uint32(buf[offset]) | uint32(buf[offset+1])<<8 | uint32(buf[offset+2])<<16
			offset += 3
			lastBlock := (bh & 1) != 0
			blockType := (bh >> 1) & 0x03
			blockSize := int(bh >> 3)
			if blockType == 3 {
				return start
			}
			payload := blockSize
			if blockType == 1 {
				payload = 1
			}
			if n-offset < payload {
				return start
			}
			offset += payload
			if lastBlock {
				ok = true
				break
			}
		}
		if !ok {
			return start
		}
		if checksum {
			if n-offset < 4 {
				return start
			}
			offset += 4
		}
	}
	return offset
}

// readDshLogBytes 读取 DSH 会话日志明文（.zstd 解压全部完整帧，.jsonl 原样读）。
func readDshLogBytes(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Size() > dshMaxLogBytes {
		return nil, fmt.Errorf("dsh session log too large: %d bytes", fi.Size())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	if !strings.HasSuffix(path, ".zstd") && (len(raw) < 4 || binary.LittleEndian.Uint32(raw[:4]) != dshZstdMagic) {
		return raw, nil
	}
	dec := getDshZstdDecoder()
	if dec == nil {
		return nil, errors.New("zstd decoder unavailable")
	}
	// 先整体解码；若因活跃写入末尾帧未完结报错，再退化为只解完整帧前缀
	if out, err := dec.DecodeAll(raw, nil); err == nil {
		return out, nil
	}
	cut := scanDshZstdFrames(raw)
	if cut <= 0 {
		return nil, errors.New("dsh zstd log has no complete frames")
	}
	return dec.DecodeAll(raw[:cut], nil)
}

// ---- 事件结构与元数据提取 ----

type dshRawLine struct {
	Type string          `json:"type"`
	Seq  int             `json:"seq"`
	Time int64           `json:"time"`
	Data json.RawMessage `json:"data"`

	// Header fields (when Type == "session")
	Version       int    `json:"version"`
	ID            string `json:"id"`
	CreatedAt     int64  `json:"createdAt"`
	Cwd           string `json:"cwd"`
	ParentSession string `json:"parentSession"`
	Origin        string `json:"origin"`
	AgentPreset   string `json:"agentPreset"`
}

type dshContentBlock struct {
	Type       string `json:"type"`
	Text       string `json:"text"`
	Attachment *struct {
		MediaType string `json:"mediaType"`
	} `json:"attachment"`
}

func dshTimestamp(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

func dshFormatRoute(provider, model string) string {
	p := strings.TrimSpace(provider)
	m := strings.TrimSpace(model)
	if p != "" && m != "" && !strings.HasPrefix(m, p+"/") {
		return p + "/" + m
	}
	return m
}

func dshSplitRoute(spec string) (provider, model string) {
	spec = strings.TrimSpace(spec)
	if spec == "" || spec == "default" {
		return "", ""
	}
	if i := strings.IndexByte(spec, '/'); i > 0 && i < len(spec)-1 {
		return spec[:i], spec[i+1:]
	}
	return "", spec
}

func dshExtractUserText(data json.RawMessage) (text string, isUser bool) {
	var msg struct {
		Role   string `json:"role"`
		Source *struct {
			Kind string `json:"kind"`
		} `json:"source"`
		Content []dshContentBlock `json:"content"`
	}
	if json.Unmarshal(data, &msg) != nil {
		return "", false
	}
	if msg.Source != nil && msg.Source.Kind != "" && msg.Source.Kind != "user" {
		return "", false
	}
	var parts []string
	for _, blk := range msg.Content {
		switch blk.Type {
		case "text":
			if blk.Text != "" {
				parts = append(parts, blk.Text)
			}
		case "image":
			parts = append(parts, "[图片]")
		}
	}
	joined := strings.TrimSpace(strings.Join(parts, "\n"))
	if joined == "" {
		return "", false
	}
	if msg.Source == nil && strings.HasPrefix(joined, "<system-reminder>") {
		return "", false
	}
	return joined, true
}

func readDshMeta(path string, mtimeNano, size int64) dshCachedMeta {
	m := dshCachedMeta{mtimeNano: mtimeNano, size: size, skip: true}
	raw, err := readDshLogBytes(path)
	if err != nil || len(raw) == 0 {
		return m
	}
	var fallbackPrompt string
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev dshRawLine
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "session":
			m.id = strings.TrimSpace(ev.ID)
			m.createdAt = ev.CreatedAt
			m.origin = strings.TrimSpace(ev.Origin)
			m.parent = strings.TrimSpace(ev.ParentSession)
			if cwd := strings.TrimSpace(ev.Cwd); cwd != "" {
				clean := nativePath(filepath.Clean(cwd))
				m.cwd = clean
				m.headerCwd = clean
			}
			m.skip = m.id == ""
		case "working-directory/change":
			var d struct {
				Cwd string `json:"cwd"`
			}
			if json.Unmarshal(ev.Data, &d) == nil && strings.TrimSpace(d.Cwd) != "" {
				m.cwd = nativePath(filepath.Clean(d.Cwd))
			}
		case "session/title":
			var d struct {
				Title string `json:"title"`
			}
			if json.Unmarshal(ev.Data, &d) == nil && strings.TrimSpace(d.Title) != "" {
				m.title = oneLine(d.Title, 80)
			}
		case "user/message":
			if txt, ok := dshExtractUserText(ev.Data); ok {
				m.hasPrompt = true
				if fallbackPrompt == "" {
					fallbackPrompt = titleText(txt)
				}
			}
		case "model/selection":
			var d struct {
				Provider        string `json:"provider"`
				Model           string `json:"model"`
				ReasoningEffort string `json:"reasoningEffort"`
			}
			if json.Unmarshal(ev.Data, &d) == nil {
				if r := dshFormatRoute(d.Provider, d.Model); r != "" {
					m.model = r
				}
				if d.ReasoningEffort != "" {
					m.effort = d.ReasoningEffort
				}
			}
		case "request/context":
			var d struct {
				Provider string `json:"provider"`
				Model    string `json:"model"`
			}
			if json.Unmarshal(ev.Data, &d) == nil && m.model == "" {
				if r := dshFormatRoute(d.Provider, d.Model); r != "" {
					m.model = r
				}
			}
		case "permission/preset":
			var d struct {
				Preset string `json:"preset"`
			}
			if json.Unmarshal(ev.Data, &d) == nil && validDshMode(d.Preset) {
				m.mode = d.Preset
			}
		case "sandbox/mode":
			var d struct {
				Mode string `json:"mode"`
			}
			if json.Unmarshal(ev.Data, &d) == nil && m.mode == "" && validDshMode(d.Mode) {
				m.mode = d.Mode
			}
		case "turn/start":
			m.turnOpen = true
		case "turn/end":
			m.turnOpen = false
		}
	}
	if m.title == "" {
		m.title = fallbackPrompt
	}
	return m
}

// ---- Transcript 解析（session.v4.jsonl.zstd → []Entry） ----

type dshParsedLog struct {
	entries  []Entry
	usage    *ContextUsage
	model    string
	effort   string
	mode     string
	title    string
	turnOpen bool
	turns    []int64
}

func parseDshLog(path string) (dshParsedLog, error) {
	var res dshParsedLog
	raw, err := readDshLogBytes(path)
	if err != nil {
		return res, err
	}
	var ctxWindow int
	var curModel string
	var turnStartMS int64
	seenUserIDs := map[string]bool{}

	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev dshRawLine
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		ts := dshTimestamp(ev.Time)
		switch ev.Type {
		case "session/title":
			var d struct {
				Title string `json:"title"`
			}
			if json.Unmarshal(ev.Data, &d) == nil && strings.TrimSpace(d.Title) != "" {
				res.title = oneLine(d.Title, 80)
			}
		case "model/selection":
			var d struct {
				Provider        string `json:"provider"`
				Model           string `json:"model"`
				ReasoningEffort string `json:"reasoningEffort"`
			}
			if json.Unmarshal(ev.Data, &d) == nil {
				if r := dshFormatRoute(d.Provider, d.Model); r != "" {
					res.model = r
					curModel = r
				}
				if d.ReasoningEffort != "" {
					res.effort = d.ReasoningEffort
				}
			}
		case "permission/preset":
			var d struct {
				Preset string `json:"preset"`
			}
			if json.Unmarshal(ev.Data, &d) == nil && validDshMode(d.Preset) {
				res.mode = d.Preset
			}
		case "sandbox/mode":
			var d struct {
				Mode string `json:"mode"`
			}
			if json.Unmarshal(ev.Data, &d) == nil && res.mode == "" && validDshMode(d.Mode) {
				res.mode = d.Mode
			}
		case "request/context":
			var d struct {
				Provider      string `json:"provider"`
				Model         string `json:"model"`
				ContextWindow int    `json:"contextWindow"`
			}
			if json.Unmarshal(ev.Data, &d) == nil {
				if d.ContextWindow > 0 {
					ctxWindow = d.ContextWindow
				}
				if r := dshFormatRoute(d.Provider, d.Model); r != "" {
					curModel = r
					if res.model == "" {
						res.model = r
					}
				}
			}
		case "turn/start":
			res.turnOpen = true
			turnStartMS = ev.Time
		case "turn/end":
			res.turnOpen = false
			if turnStartMS > 0 && ev.Time >= turnStartMS {
				res.turns = append(res.turns, ev.Time-turnStartMS)
			}
			turnStartMS = 0
		case "user/message":
			var idWrap struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(ev.Data, &idWrap)
			if idWrap.ID != "" {
				if seenUserIDs[idWrap.ID] {
					continue
				}
				seenUserIDs[idWrap.ID] = true
			}
			if txt, ok := dshExtractUserText(ev.Data); ok {
				res.entries = append(res.entries, Entry{
					Role:   "user",
					TS:     ts,
					Blocks: []Block{{T: "text", Text: clip(txt, maxTextLen)}},
				})
			}
		case "assistant/message":
			var d struct {
				Message struct {
					Content []dshContentBlock `json:"content"`
				} `json:"message"`
				Usage *struct {
					InputTokens         int `json:"inputTokens"`
					UncachedInputTokens int `json:"uncachedInputTokens"`
					OutputTokens        int `json:"outputTokens"`
					CacheReadTokens     int `json:"cacheReadTokens"`
					CacheWriteTokens    int `json:"cacheWriteTokens"`
					TotalTokens         int `json:"totalTokens"`
				} `json:"usage"`
			}
			if json.Unmarshal(ev.Data, &d) != nil {
				continue
			}
			var blocks []Block
			for _, blk := range d.Message.Content {
				switch blk.Type {
				case "reasoning":
					if strings.TrimSpace(blk.Text) != "" {
						blocks = append(blocks, Block{T: "thinking", Text: clip(blk.Text, maxTextLen)})
					}
				case "text":
					if strings.TrimSpace(blk.Text) != "" {
						blocks = append(blocks, Block{T: "text", Text: clip(blk.Text, maxTextLen)})
					}
				case "image":
					blocks = append(blocks, Block{T: "text", Text: "[图片]"})
				}
			}
			if len(blocks) > 0 {
				res.entries = append(res.entries, Entry{
					Role:   "assistant",
					TS:     ts,
					Model:  curModel,
					Blocks: blocks,
				})
			}
			if d.Usage != nil {
				inTok := d.Usage.InputTokens
				if inTok == 0 {
					inTok = d.Usage.UncachedInputTokens
				}
				total := inTok + d.Usage.CacheReadTokens + d.Usage.CacheWriteTokens + d.Usage.OutputTokens
				if total == 0 {
					total = d.Usage.TotalTokens
				}
				if total > 0 {
					u := &ContextUsage{
						TotalTokens: total,
						MaxTokens:   ctxWindow,
						Model:       curModel,
					}
					if u.MaxTokens > 0 {
						u.Percentage = float64(u.TotalTokens) / float64(u.MaxTokens) * 100
					}
					res.usage = u
				}
			}
		case "tool/call":
			var d struct {
				CallID    string          `json:"callId"`
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if json.Unmarshal(ev.Data, &d) != nil || d.Name == "" {
				continue
			}
			rawArgs := dshParseRawArgs(d.Arguments)
			name, input := dshTool(d.Name, rawArgs)
			res.entries = append(res.entries, Entry{
				Role: "assistant",
				TS:   ts,
				Blocks: []Block{{
					T:     "tool_use",
					ID:    d.CallID,
					Name:  name,
					Input: input,
					Files: fileChanges(name, input, false),
				}},
			})
		case "tool/result":
			var d struct {
				Message struct {
					ToolCallID string            `json:"toolCallId"`
					Content    []dshContentBlock `json:"content"`
					IsError    bool              `json:"isError"`
				} `json:"message"`
				Error *struct {
					Message string `json:"message"`
					Reason  string `json:"reason"`
				} `json:"error"`
			}
			if json.Unmarshal(ev.Data, &d) != nil {
				continue
			}
			var texts []string
			for _, blk := range d.Message.Content {
				switch blk.Type {
				case "text":
					if blk.Text != "" {
						texts = append(texts, blk.Text)
					}
				case "image":
					texts = append(texts, "[图片]")
				}
			}
			if len(texts) == 0 && d.Error != nil {
				if msg := cmp.Or(d.Error.Message, d.Error.Reason); msg != "" {
					texts = append(texts, msg)
				}
			}
			res.entries = append(res.entries, Entry{
				Role: "user",
				TS:   ts,
				Blocks: []Block{{
					T:       "tool_result",
					ID:      d.Message.ToolCallID,
					Text:    clip(strings.Join(texts, "\n"), maxResultLen),
					IsError: d.Message.IsError || d.Error != nil,
				}},
			})
		case "compaction/summary":
			res.entries = append(res.entries, noteEntry("上下文已压缩", ts))
		}
	}
	return res, nil
}

func dshParseRawArgs(raw json.RawMessage) json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return json.RawMessage("{}")
	}
	// DSH 的 tool/call.arguments 是 JSON 编码的字符串；ACP 的 rawInput 已是对象
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			s = strings.TrimSpace(s)
			if len(s) > 0 && (s[0] == '{' || s[0] == '[') && json.Valid([]byte(s)) {
				return json.RawMessage(s)
			}
			b, _ := json.Marshal(map[string]string{"input": s})
			return b
		}
	}
	return raw
}

// readDshEntries：session.v4.jsonl.zstd → []Entry，超过 limit 只保留末尾
func readDshEntries(path string, limit int) ([]Entry, bool, error) {
	parsed, err := parseDshLog(path)
	if err != nil {
		return nil, false, err
	}
	out := parsed.entries
	truncated := false
	if limit > 0 && len(out) > limit {
		out, truncated = out[len(out)-limit:], true
	}
	return out, truncated, nil
}

// dshTool 把 DSH 工具名与参数映射为前端已适配的标准名（Bash / Read / Edit / Write / Patch / Grep / Glob …）
func dshTool(name string, raw json.RawMessage) (string, json.RawMessage) {
	orig := strings.TrimSpace(name)
	low := strings.ToLower(orig)
	var renames [][2]string
	mapped := orig
	switch low {
	case "bash", "pwsh":
		mapped = "Bash"
	case "read", "read_image":
		mapped = "Read"
		renames = [][2]string{{"path", "file_path"}}
	case "edit", "str_replace_editor":
		mapped = "Edit"
		renames = [][2]string{{"path", "file_path"}, {"old_text", "old_string"}, {"new_text", "new_string"}, {"old_str", "old_string"}, {"new_str", "new_string"}}
	case "write":
		mapped = "Write"
		renames = [][2]string{{"path", "file_path"}}
	case "apply_patch":
		mapped = "Patch"
	case "grep":
		mapped = "Grep"
	case "glob":
		mapped = "Glob"
	case "web_fetch":
		mapped = "WebFetch"
	case "web_search":
		mapped = "WebSearch"
	case "todo_write":
		mapped = "TodoWrite"
	case "subagent", "subagent_fork":
		mapped = "Task"
	case "ask_user_question":
		mapped = "AskUserQuestion"
	case "skill":
		mapped = "Skill"
	case "send_message":
		mapped = "SendMessage"
	case "job_output":
		mapped = "BashOutput"
	case "job_kill":
		mapped = "KillShell"
	}
	if len(raw) == 0 {
		return mapped, json.RawMessage("{}")
	}
	var in map[string]any
	if json.Unmarshal(raw, &in) != nil || in == nil {
		return mapped, clipInput(raw)
	}
	for _, r := range renames {
		if v, ok := in[r[0]]; ok {
			if _, exists := in[r[1]]; !exists {
				in[r[1]] = v
			}
			delete(in, r[0])
		}
	}
	b, err := json.Marshal(in)
	if err != nil {
		return mapped, clipInput(raw)
	}
	return mapped, clipInput(b)
}

// ---- 子代理追踪与详情接口 ----

type dshStepCacheEntry struct {
	mtimeNano   int64
	size        int64
	step        string
	turnOpen    bool
	turnStartAt int64
	at          time.Time
}

var dshStepCache = struct {
	mu sync.Mutex
	m  map[string]dshStepCacheEntry
}{m: map[string]dshStepCacheEntry{}}

// dshSubagentStepCached 按 (path, mtimeNano, size) 缓存子代理日志的当前轮次步骤、开闭状态与最近 turn/start 时间，
// 避免在持 rm.mu 期间反复全量解压 zstd 日志，并按 turn/start 重置步骤避免跨轮残留。
func dshSubagentStepCached(path string) (step string, turnOpen bool, turnStartAt int64, mtimeMS int64, ok bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", false, 0, 0, false
	}
	mtimeNano, size := fi.ModTime().UnixNano(), fi.Size()
	mtimeMS = fi.ModTime().UnixMilli()

	dshStepCache.mu.Lock()
	if e, hit := dshStepCache.m[path]; hit && e.mtimeNano == mtimeNano && e.size == size {
		dshStepCache.mu.Unlock()
		return e.step, e.turnOpen, e.turnStartAt, mtimeMS, true
	}
	dshStepCache.mu.Unlock()

	raw, err := readDshLogBytes(path)
	if err != nil {
		return "", false, 0, mtimeMS, false
	}
	var curStep string
	var open bool
	var startAt int64
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev dshRawLine
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "turn/start":
			open = true
			curStep = "" // 新轮次清空上轮步骤，不把上一轮工具误显示为本轮进度
			if ev.Time > 0 {
				startAt = ev.Time
			}
		case "turn/end":
			open = false
		case "tool/call":
			var d struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if json.Unmarshal(ev.Data, &d) == nil && d.Name != "" {
				name, input := dshTool(d.Name, dshParseRawArgs(d.Arguments))
				if hint := inputHint(input); hint != "" {
					curStep = name + " · " + hint
				} else {
					curStep = name
				}
			}
		case "assistant/message":
			var d struct {
				Message struct {
					Content []dshContentBlock `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(ev.Data, &d) == nil {
				for i := len(d.Message.Content) - 1; i >= 0; i-- {
					blk := d.Message.Content[i]
					if blk.Type == "text" && strings.TrimSpace(blk.Text) != "" {
						curStep = oneLine(blk.Text, 120)
						break
					}
				}
			}
		}
	}

	dshStepCache.mu.Lock()
	if len(dshStepCache.m) > 256 {
		now := time.Now()
		for k, v := range dshStepCache.m {
			if now.Sub(v.at) > 5*time.Minute {
				delete(dshStepCache.m, k)
			}
		}
	}
	dshStepCache.m[path] = dshStepCacheEntry{mtimeNano: mtimeNano, size: size, step: curStep, turnOpen: open, turnStartAt: startAt, at: time.Now()}
	dshStepCache.mu.Unlock()
	return curStep, open, startAt, mtimeMS, true
}

func (s *Server) dshTasks(parentID string) []Subagent {
	return s.dshTasksFor(parentID, 0)
}

// dshTasksFor 返回仍在运行的 DSH 子代理列表。
// 当已知所属存活进程 pid 时，过滤早于进程启动秒（procStartMs 向下取整到整秒，<= 真实启动时间）的上一进程僵尸，
// 对启动秒 2s 歧义窗内再无写入的记录保留有限期 agentStale 复核，而对本进程后续活跃的长静默子代理不做 15 分钟淘汰。
func (s *Server) dshTasksFor(parentID string, pid int) []Subagent {
	if parentID == "" || s == nil {
		return []Subagent{}
	}
	var since int64
	if pid > 0 {
		since = procStartMs(pid)
	}
	kids := s.dshSubagentsOf(parentID)
	out := make([]Subagent, 0, len(kids))
	now := time.Now()
	for _, k := range kids {
		st, open, turnStartAt, mtimeMS, ok := dshSubagentStepCached(k.path)
		if ok {
			if !open {
				continue
			}
			if mtimeMS > 0 {
				k.mtime = mtimeMS
			}
		} else if !k.turnOpen {
			continue
		}
		last := cmp.Or(k.mtime, k.createdAt)
		if since > 0 {
			if (turnStartAt > 0 && turnStartAt < since) || (last > 0 && last < since) {
				continue
			}
			// 进程启动同秒/2s 歧义窗内且此后无任何新写入：按有限期 agentStale 复核，避免秒级重启永久留存上代僵尸
			if last > 0 && last < since+2000 && now.Sub(time.UnixMilli(last)) > agentStale {
				continue
			}
		} else if last > 0 && now.Sub(time.UnixMilli(last)) > agentStale {
			continue
		}
		step := cmp.Or(st, "运行中")
		out = append(out, Subagent{
			ToolUseID:   "dsh:" + k.id,
			AgentID:     k.id,
			Type:        "subagent",
			Description: cmp.Or(k.title, "子代理"),
			Background:  true,
			StartedAt:   k.createdAt,
			Step:        step,
			UpdatedAt:   k.mtime,
		})
	}
	slices.SortFunc(out, func(a, b Subagent) int { return cmp.Compare(a.StartedAt, b.StartedAt) })
	return out
}

func (s *Server) writeDshAgent(w http.ResponseWriter, r *http.Request, sessionID, cwd string) {
	q := r.URL.Query()
	id := subagentParam(q)
	if id == "" {
		if stripped, ok := strings.CutPrefix(q.Get("tool"), "dsh:"); ok {
			id = stripped
		}
	}
	var target dshSession
	found := false
	if id != "" {
		if sess, ok := s.dshByID(id); ok {
			target, found = sess, true
		}
	}
	if !found && sessionID != "" {
		toolID := strings.TrimSpace(q.Get("tool"))
		for _, k := range s.dshSubagentsOf(sessionID) {
			if toolID == "" || k.id == toolID || k.id == id {
				target, found = k, true
				break
			}
		}
	}
	if !found {
		writeErr(w, http.StatusNotFound, "找不到这个子代理的记录")
		return
	}
	entries, _, err := readDshEntries(target.path, sessionLimit)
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
	writeJSON(w, map[string]any{"agentId": target.id, "page": pageOf(entries, 0, before, limit)})
}

// ---- DSH 上下文窗口与重试策略 ----

func dshContextWindow(model string, used, peak int) int {
	low := strings.ToLower(model)
	switch {
	case strings.Contains(low, "deepseek-flash-v4") || strings.Contains(low, "deepseek-v4"):
		return 1_000_000
	case strings.Contains(low, "deepseek"):
		if max(used, peak) > 128_000 {
			return 1_000_000
		}
		return 128_000
	}
	if max(used, peak) > 200_000 {
		return 1_000_000
	}
	return 0
}

var (
	dshRetryableRe = regexp.MustCompile(`(?i)(rate.?limit|429|502|503|504|timeout|timed out|stream.?closed|econnreset|econnrefused|network|transport|temporarily unavailable|overloaded|server error)`)
	dshHopelessRe  = regexp.MustCompile(`(?i)(401|403|unauthorized|forbidden|invalid.?api.?key|insufficient.?balance|quota.?exceeded|unknown model|invalid params)`)
)

func dshPlan(msg string) (retryPlan, bool) {
	msg = strings.TrimSpace(msg)
	if msg == "" || dshHopelessRe.MatchString(msg) {
		return retryPlan{}, false
	}
	if dshRetryableRe.MatchString(msg) {
		return codexRetryPlan("连接或上游出错", "连接或上游出错"), true
	}
	return retryPlan{}, false
}

// ---- DSH Cordis 配置继承（让 dsh --profile acp 自动复用 dsh-tui 里配好的 provider/model） ----

type dshPatchEntry struct {
	id  string
	raw string
}

type dshDiscoveredModel struct {
	Provider      string
	ProviderName  string
	ID            string
	Name          string
	ContextWindow int
	Efforts       []string
	DefaultEffort string
	SupportsImage bool
}

type dshUserConfig struct {
	carryEntries    []dshPatchEntry // 从 dsh-tui 继承的 provider/model patch 条目
	acpDefinedIDs   map[string]bool // acp profile 里用户自己写过的条目 id
	defaultProvider string
	defaultModel    string
	defaultEffort   string
	models          []dshDiscoveredModel
}

// dshCarryPatchIDs：从 dsh-tui profile 继承到 acp profile 的非 UI 核心配置条目 ID。
// 不继承 dsh-tui 专属 UI 行（如 id: dsh-tui），避免 acp 启动时找不到对应插件而报警。
var dshCarryPatchIDs = map[string]bool{
	"llm-pi-ai":            true,
	"llm-deepseek":         true,
	"llm-deepseek-account": true,
	"agent-default-model":  true,
	"credentials":          true,
	"authorization":        true,
	"web":                  true,
	"web-search-deepseek":  true,
	"web-deepseek-api":     true,
}

// splitDshCordisPatchEntries 把顶层 YAML 数组（`- id: ...`）按条目切分，完整保留缩进与 `!!js` 标签。
func splitDshCordisPatchEntries(raw string) []dshPatchEntry {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var entries []dshPatchEntry
	var cur []string
	flush := func() {
		if len(cur) == 0 {
			return
		}
		block := strings.TrimRight(strings.Join(cur, "\n"), "\n")
		cur = nil
		if strings.TrimSpace(block) == "" {
			return
		}
		id := extractYamlScalar(block, "id")
		entries = append(entries, dshPatchEntry{id: id, raw: block})
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "- ") || line == "-" {
			flush()
			cur = append(cur, line)
			continue
		}
		if len(cur) > 0 {
			cur = append(cur, line)
		}
	}
	flush()
	return entries
}

func extractYamlScalar(block, key string) string {
	re := regexp.MustCompile(`(?m)^(?:- |\s+)` + regexp.QuoteMeta(key) + `:\s*(.+?)\s*$`)
	m := re.FindStringSubmatch(block)
	if m == nil {
		return ""
	}
	v := strings.TrimSpace(m[1])
	if strings.HasPrefix(v, "!!") {
		return ""
	}
	v = strings.Trim(v, `"'`)
	return strings.TrimSpace(v)
}

func parseDshPiAiModels(block string) []dshDiscoveredModel {
	lines := strings.Split(block, "\n")
	inProviders := false
	providersIndent := -1
	var curProvID, curProvName, curProvReasoning string
	provIndent := -1
	inModels := false
	modelsIndent := -1
	var out []dshDiscoveredModel
	var curModel *dshDiscoveredModel
	inEfforts := false
	effortsIndent := -1

	flushModel := func() {
		if curModel != nil && curModel.ID != "" && curProvID != "" {
			if curModel.Name == "" {
				curModel.Name = curModel.ID
			}
			if curModel.DefaultEffort == "" && curProvReasoning != "" {
				curModel.DefaultEffort = curProvReasoning
			}
			out = append(out, *curModel)
		}
		curModel = nil
		inEfforts = false
	}

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(rawLine) - len(strings.TrimLeft(rawLine, " "))
		if !inProviders {
			if trimmed == "providers:" {
				inProviders = true
				providersIndent = indent
			}
			continue
		}
		if indent <= providersIndent {
			flushModel()
			break
		}
		if inEfforts && indent <= effortsIndent {
			inEfforts = false
		}
		if inModels && indent <= modelsIndent && !strings.HasPrefix(trimmed, "- ") {
			flushModel()
			inModels = false
		}
		if provIndent >= 0 && indent <= provIndent {
			flushModel()
			inModels = false
			curProvID, curProvName, curProvReasoning = "", "", ""
			provIndent = -1
		}
		// provider key: e.g. "      cch:"
		if curProvID == "" || (provIndent >= 0 && indent == provIndent) {
			if strings.HasSuffix(trimmed, ":") && !strings.HasPrefix(trimmed, "- ") {
				flushModel()
				inModels = false
				curProvID = strings.Trim(strings.TrimSuffix(trimmed, ":"), `"'`)
				curProvName = curProvID
				curProvReasoning = ""
				provIndent = indent
			}
			continue
		}
		if !inModels {
			if k, v, ok := strings.Cut(trimmed, ":"); ok {
				k = strings.TrimSpace(k)
				v = strings.Trim(strings.TrimSpace(v), `"'`)
				switch k {
				case "displayName":
					if v != "" {
						curProvName = v
					}
				case "reasoning":
					if v != "" && v != "false" && v != "null" {
						curProvReasoning = v
					}
				case "models":
					inModels = true
					modelsIndent = indent
				}
			}
			continue
		}
		// Inside models list
		if strings.HasPrefix(trimmed, "- ") {
			flushModel()
			curModel = &dshDiscoveredModel{Provider: curProvID, ProviderName: curProvName}
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
			if k, v, ok := strings.Cut(rest, ":"); ok && strings.TrimSpace(k) == "id" {
				curModel.ID = strings.Trim(strings.TrimSpace(v), `"'`)
			}
			continue
		}
		if curModel == nil {
			continue
		}
		if inEfforts {
			if k, _, ok := strings.Cut(trimmed, ":"); ok {
				k = strings.Trim(strings.TrimSpace(k), `"'`)
				if k != "" {
					curModel.Efforts = append(curModel.Efforts, k)
				}
			}
			continue
		}
		if k, v, ok := strings.Cut(trimmed, ":"); ok {
			k = strings.TrimSpace(k)
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			switch k {
			case "id":
				curModel.ID = v
			case "name":
				curModel.Name = v
			case "contextWindow":
				if n, err := strconv.Atoi(v); err == nil {
					curModel.ContextWindow = n
				}
			case "reasoningEfforts":
				inEfforts = true
				effortsIndent = indent
			}
		}
	}
	flushModel()
	return out
}

func (s *Server) readDshUserConfig() dshUserConfig {
	cfg := dshUserConfig{acpDefinedIDs: map[string]bool{}}
	if s == nil || s.cfg == nil || s.cfg.DshDir == "" {
		return cfg
	}
	acpPath := filepath.Join(s.cfg.DshDir, "profiles", "acp", "cordis.patch.yml")
	if b, err := os.ReadFile(acpPath); err == nil {
		for _, e := range splitDshCordisPatchEntries(string(b)) {
			if e.id != "" {
				cfg.acpDefinedIDs[e.id] = true
			}
			if e.id == "llm-pi-ai" {
				cfg.models = append(cfg.models, parseDshPiAiModels(e.raw)...)
			}
			if e.id == "agent-default-model" || e.id == "acp" {
				if p := extractYamlScalar(e.raw, "provider"); p != "" {
					cfg.defaultProvider = p
				}
				if m := extractYamlScalar(e.raw, "model"); m != "" {
					cfg.defaultModel = m
				}
				if eff := extractYamlScalar(e.raw, "reasoningEffort"); eff != "" {
					cfg.defaultEffort = eff
				}
			}
		}
	}
	tuiPath := filepath.Join(s.cfg.DshDir, "profiles", "dsh-tui", "cordis.patch.yml")
	if b, err := os.ReadFile(tuiPath); err == nil {
		for _, e := range splitDshCordisPatchEntries(string(b)) {
			if e.id == "" {
				continue
			}
			if dshCarryPatchIDs[e.id] && !cfg.acpDefinedIDs[e.id] {
				cfg.carryEntries = append(cfg.carryEntries, e)
			}
			if e.id == "llm-pi-ai" && !cfg.acpDefinedIDs["llm-pi-ai"] {
				cfg.models = append(cfg.models, parseDshPiAiModels(e.raw)...)
			}
			if e.id == "agent-default-model" && cfg.defaultProvider == "" && cfg.defaultModel == "" {
				cfg.defaultProvider = extractYamlScalar(e.raw, "provider")
				cfg.defaultModel = extractYamlScalar(e.raw, "model")
				cfg.defaultEffort = extractYamlScalar(e.raw, "reasoningEffort")
			}
			if e.id == "dsh-tui" && cfg.defaultProvider == "" && cfg.defaultModel == "" {
				cfg.defaultProvider = extractYamlScalar(e.raw, "provider")
				cfg.defaultModel = extractYamlScalar(e.raw, "model")
				if eff := extractYamlScalar(e.raw, "effort"); eff != "" {
					cfg.defaultEffort = eff
				}
			}
		}
	}
	// 如果 home 级 cordis.patch.yml 也有自定义，一并发现模型但不重复注入（dsh 自己会加载）
	homePath := filepath.Join(s.cfg.DshDir, "cordis.patch.yml")
	if b, err := os.ReadFile(homePath); err == nil {
		for _, e := range splitDshCordisPatchEntries(string(b)) {
			if e.id == "llm-pi-ai" {
				cfg.models = append(cfg.models, parseDshPiAiModels(e.raw)...)
			}
			if e.id == "agent-default-model" {
				if p := extractYamlScalar(e.raw, "provider"); p != "" {
					cfg.defaultProvider = p
				}
				if m := extractYamlScalar(e.raw, "model"); m != "" {
					cfg.defaultModel = m
				}
				if eff := extractYamlScalar(e.raw, "reasoningEffort"); eff != "" {
					cfg.defaultEffort = eff
				}
			}
		}
	}
	return cfg
}

// dshWritePatchOverlay 生成供 `dsh --profile acp --patch <file>` 使用的运行时补丁文件。
// 继承 dsh-tui 中配置的自定义 provider（如 llm-pi-ai），覆盖 acp 初始模型路由，
// 以及在目录探测时可选重定向 session-persistence-jsonl 到临时目录避免污染真实会话库。
func (s *Server) dshWritePatchOverlay(wantModel, wantEffort, tempSessionRoot string) (patchPath string, cleanup func(), err error) {
	ucfg := s.readDshUserConfig()
	var blocks []string
	for _, e := range ucfg.carryEntries {
		blocks = append(blocks, e.raw)
	}
	prov, mod := dshSplitRoute(wantModel)
	if prov == "" && mod != "" {
		// 仅给了模型 ID 时，按已知 provider 目录补齐
		for _, m := range ucfg.models {
			if m.ID == mod {
				prov = m.Provider
				break
			}
		}
		if prov == "" {
			prov = ucfg.defaultProvider
		}
	}
	if prov == "" && mod == "" {
		prov, mod = ucfg.defaultProvider, ucfg.defaultModel
	}
	if prov != "" && mod != "" {
		var sb strings.Builder
		sb.WriteString("- id: acp\n  config:\n")
		sb.WriteString("    provider: " + strconv.Quote(prov) + "\n")
		sb.WriteString("    model: " + strconv.Quote(mod))
		blocks = append(blocks, sb.String())
		// 同时覆盖 agent-default-model，确保新建/子代理默认路由一致
		var def strings.Builder
		def.WriteString("- id: agent-default-model\n  config:\n")
		def.WriteString("    provider: " + strconv.Quote(prov) + "\n")
		def.WriteString("    model: " + strconv.Quote(mod))
		if eff := cmp.Or(strings.TrimSpace(wantEffort), ucfg.defaultEffort); eff != "" {
			def.WriteString("\n    reasoningEffort: " + strconv.Quote(eff))
		}
		blocks = append(blocks, def.String())
	}
	if tempSessionRoot != "" {
		var sp strings.Builder
		sp.WriteString("- id: session-persistence-jsonl\n  config:\n")
		sp.WriteString("    root: " + strconv.Quote(tempSessionRoot))
		blocks = append(blocks, sp.String())
	}
	if len(blocks) == 0 {
		return "", func() {}, nil
	}
	f, err := os.CreateTemp("", "rcweb-dsh-acp-*.yml")
	if err != nil {
		return "", func() {}, err
	}
	path := f.Name()
	content := strings.Join(blocks, "\n\n") + "\n"
	if _, err := io.WriteString(f, content); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", func() {}, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", func() {}, err
	}
	_ = os.Chmod(path, 0o600)
	return path, func() { _ = os.Remove(path) }, nil
}

// 确保未使用的切片工具不报编译错
var _ = slices.Contains[[]string, string]
