package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// 主机上登记的机器：每台一把自己的钥匙（怎么用见 node_auth.go），存在 $RCWEB_STATE_DIR/nodes.json（只有本用户能读）。
// 页面「设置 → 机器」里加一台 = 起个名字、生成钥匙，给出一条在那台机器上跑的安装命令（install.go）；
// 删掉 / 重新生成钥匙，那台用旧钥匙的马上断开、再也连不上。
// 早先经 SSH 隧道、拿共用 node-token 连的节点不在这张表里，照样能连（列表里标成「旧方式」）。

const nodesFile = "nodes.json"

type nodeEntry struct {
	Name    string `json:"name"`
	Key     string `json:"key"`
	Created int64  `json:"created"`         // 毫秒
	Seen    int64  `json:"seen,omitempty"`  // 最近一次连上（毫秒）
	OS      string `json:"os,omitempty"`    // 连上时报的
	Arch    string `json:"arch,omitempty"`  //
	Build   string `json:"build,omitempty"` // 连上时跑的版本
}

type nodeRegistry struct {
	mu    sync.Mutex
	path  string
	nodes []nodeEntry
}

func newNodeRegistry(dir string) *nodeRegistry {
	g := &nodeRegistry{path: filepath.Join(dir, nodesFile)}
	if data, err := os.ReadFile(g.path); err == nil {
		var v struct {
			Nodes []nodeEntry `json:"nodes"`
		}
		if json.Unmarshal(data, &v) == nil {
			g.nodes = v.Nodes
		}
	}
	return g
}

func (g *nodeRegistry) saveLocked() error {
	data, err := json.MarshalIndent(map[string]any{"nodes": g.nodes}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(g.path), 0o700); err != nil {
		return err
	}
	tmp := g.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, g.path)
}

func (g *nodeRegistry) find(name string) int {
	return slices.IndexFunc(g.nodes, func(e nodeEntry) bool { return e.Name == name })
}

// key：这台的钥匙，没登记过的是空
func (g *nodeRegistry) key(name string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if i := g.find(name); i >= 0 {
		return g.nodes[i].Key
	}
	return ""
}

var errNodeExists = errors.New("已经有一台叫这个名字的机器了")

// add：登记一台新的，生成钥匙
func (g *nodeRegistry) add(name string) (nodeEntry, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.find(name) >= 0 {
		return nodeEntry{}, errNodeExists
	}
	e := nodeEntry{Name: name, Key: randHex(32), Created: time.Now().UnixMilli()}
	g.nodes = append(g.nodes, e)
	return e, g.saveLocked()
}

// rekey：换一把钥匙，旧的立刻作废
func (g *nodeRegistry) rekey(name string) (nodeEntry, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	i := g.find(name)
	if i < 0 {
		return nodeEntry{}, false, nil
	}
	g.nodes[i].Key = randHex(32)
	return g.nodes[i], true, g.saveLocked()
}

func (g *nodeRegistry) remove(name string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	i := g.find(name)
	if i < 0 {
		return false, nil
	}
	g.nodes = slices.Delete(g.nodes, i, i+1)
	return true, g.saveLocked()
}

// touch：连上了，记下时间和它报的系统、版本
func (g *nodeRegistry) touch(name, goos, arch, build string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if i := g.find(name); i >= 0 {
		e := &g.nodes[i]
		e.Seen, e.OS, e.Arch, e.Build = time.Now().UnixMilli(), goos, arch, build
		_ = g.saveLocked()
	}
}

// list：不带钥匙的一份
func (g *nodeRegistry) list() []nodeEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]nodeEntry, len(g.nodes))
	for i, e := range g.nodes {
		e.Key = ""
		out[i] = e
	}
	return out
}

// NodeInfo：「设置 → 机器」里的一行
type NodeInfo struct {
	Name       string `json:"name"`
	Registered bool   `json:"registered"` // false = 旧方式（经 SSH、共用 node-token）连上来的
	Online     bool   `json:"online"`
	Since      int64  `json:"since,omitempty"` // 在线：什么时候连上的；不在线：什么时候断的（只记在内存里，重启主机就没了）
	Seen       int64  `json:"seen,omitempty"`  // 登记过的：最近一次连上
	OS         string `json:"os,omitempty"`
	Arch       string `json:"arch,omitempty"`
	Build      string `json:"build,omitempty"`
	Addr       string `json:"addr,omitempty"` // 在线：从哪个地址连上来的
}

// hubURL：页面是从哪个地址打开的主机 —— 安装命令里写它，节点也连它
func hubURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func installCommand(r *http.Request, e nodeEntry) string {
	return "curl -fsSL " + hubURL(r) + "/install.sh | sh -s -- --name " + e.Name + " --key " + e.Key
}

// installCommandPS：Windows 上在 PowerShell 里跑的那条
func installCommandPS(r *http.Request, e nodeEntry) string {
	return "& ([scriptblock]::Create((irm " + hubURL(r) + "/install.ps1))) -Name " + e.Name + " -Key " + e.Key
}

// GET /api/nodes：登记了的和连着的机器、主机上放着的新版本
func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	h := s.nodes
	rel := h.release()
	files := make([]string, 0, len(rel.Files))
	for f := range rel.Files {
		files = append(files, f)
	}
	slices.Sort(files)
	nodes, byOrder := h.infos(), s.machineCmp()
	slices.SortStableFunc(nodes, func(a, b NodeInfo) int { return byOrder(a.Name, b.Name) })
	writeJSON(w, map[string]any{
		"nodes":   nodes,
		"hub":     map[string]any{"name": s.cfg.Name, "build": buildID, "url": hubURL(r), "hubOnly": s.cfg.HubOnly},
		"release": map[string]any{"build": rel.Build, "files": files},
	})
}

// infos：登记表 + 连着的，按名字排
func (h *nodeHub) infos() []NodeInfo {
	byName := map[string]*NodeInfo{}
	var out []*NodeInfo
	get := func(name string) *NodeInfo {
		if n := byName[name]; n != nil {
			return n
		}
		n := &NodeInfo{Name: name}
		byName[name] = n
		out = append(out, n)
		return n
	}
	for _, e := range h.reg.list() {
		n := get(e.Name)
		n.Registered, n.Seen, n.OS, n.Arch, n.Build = true, e.Seen, e.OS, e.Arch, e.Build
	}
	h.mu.Lock()
	for name, l := range h.links {
		n := get(name)
		n.Online, n.Since, n.OS, n.Arch, n.Build, n.Addr = true, l.since, l.os, l.arch, l.build, l.addr
	}
	for name, gone := range h.seen {
		if n := get(name); !n.Online {
			n.Since = gone
		}
	}
	h.mu.Unlock()
	slices.SortFunc(out, func(a, b *NodeInfo) int { return strings.Compare(a.Name, b.Name) })
	res := make([]NodeInfo, len(out))
	for i, n := range out {
		res[i] = *n
	}
	return res
}

// POST /api/nodes {"name": "…"}：登记一台，回钥匙和安装命令（钥匙只在这时候给一次）
func (s *Server) handleNodeAdd(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	name := strings.TrimSpace(body.Name)
	if !nodeNameRe.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "名字只能是字母、数字、- 和 _，32 个字以内")
		return
	}
	if name == s.cfg.Name {
		writeErr(w, http.StatusConflict, "这是主机自己的名字，换一个")
		return
	}
	e, err := s.nodes.reg.add(name)
	if errors.Is(err, errNodeExists) {
		writeErr(w, http.StatusConflict, "已经有一台叫 "+name+" 的机器了")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "存不下: "+err.Error())
		return
	}
	writeJSON(w, map[string]string{"name": e.Name, "key": e.Key, "command": installCommand(r, e), "commandPS": installCommandPS(r, e)})
}

// POST /api/nodes/{name}/key：换一把钥匙（旧的作废，用旧钥匙连着的那台马上断开），回新的安装命令
func (s *Server) handleNodeRekey(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	e, ok, err := s.nodes.reg.rekey(name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "存不下: "+err.Error())
		return
	}
	if !ok {
		writeErr(w, http.StatusNotFound, "没有登记 "+name+" 这台机器")
		return
	}
	s.nodes.kick(name)
	writeJSON(w, map[string]string{"name": e.Name, "key": e.Key, "command": installCommand(r, e), "commandPS": installCommandPS(r, e)})
}

// DELETE /api/nodes/{name}：删掉登记，连着的断开。那台机器上的东西不动
func (s *Server) handleNodeRemove(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	ok, err := s.nodes.reg.remove(name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "存不下: "+err.Error())
		return
	}
	kicked := s.nodes.kick(name)
	if !ok && !kicked {
		writeErr(w, http.StatusNotFound, "没有 "+name+" 这台机器")
		return
	}
	s.nodes.mu.Lock()
	delete(s.nodes.seen, name)
	s.nodes.mu.Unlock()
	writeJSON(w, map[string]bool{"ok": true})
}

// kick：断开这台（换了钥匙、删了）。旧方式连着的也断，它会自己再连 —— 删不掉旧方式的，只能去那台机器上停掉
func (h *nodeHub) kick(name string) bool {
	h.mu.Lock()
	l := h.links[name]
	h.mu.Unlock()
	if l == nil {
		return false
	}
	l.stop()
	return true
}
