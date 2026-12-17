package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// reclaude v1.5 起每个组织一个绑定，各有一个 Claude Code 配置目录（~/.rec/claude/accounts/<绑定>/config，
// 它起 claude 时设成 CLAUDE_CONFIG_DIR；<绑定> v1.10 以前是设备编号，之后是 org-<组织编号>）。第一次整理时 ~/.claude 整个搬进了当时那个绑定，之后新绑定的组织
// 从空目录开始：没有对话记录、设置、技能、memory，切过去之后旧对话也接不上。
//
// 用户要的是「切组织 = 换账号」，所以这里让所有绑定共用一份：最早那个绑定（装着原来的 ~/.claude）当主目录，
// 别的绑定里除了账号相关的几项，都换成指向主目录的符号链接；已经各自攒下的东西先并进主目录。
// 账号相关的留在各自目录里：.credentials.json（登录凭据）、.claude.json（账号信息和额度缓存，但用户级 MCP 服务器
// 和各项目的信任记录要从主目录补过去）、backups / telemetry / statsig / cache。
//
// 什么时候做：rcweb 启动时、页面上绑定完一个组织、切完组织。没在用 reclaude，或者还没整理成多组织布局就什么都不做。
// 有 claude 正在用的绑定（它的 sessions/ 里有活着的进程）先跳过，改着改着别跟它抢文件。

// 各绑定自己留着的
var bindingOwn = map[string]bool{
	".credentials.json": true,
	".claude.json":      true,
	"backups":           true,
	"telemetry":         true,
	"statsig":           true,
	"cache":             true,
	".last-cleanup":     true,
}

func isBindingOwn(name string) bool {
	return bindingOwn[name] || strings.HasPrefix(name, ".claude.json") || strings.HasPrefix(name, ".last-update")
}

var shareMu sync.Mutex

// shareReclaudeData：开着 reclaude、又是多组织布局时，把各绑定接到同一份数据上
func (s *Server) shareReclaudeData() {
	if !s.settings.get().UseReclaude {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil || s.cfg.ClaudeDir != filepath.Join(home, ".claude") {
		return
	}
	if err := shareBindings(filepath.Join(home, ".rec", "claude", "accounts")); err != nil {
		log.Printf("reclaude 各组织共用数据：%v", err)
	}
}

// shareBindings：accounts 下最早的绑定当主目录，别的接过去
func shareBindings(accounts string) error {
	shareMu.Lock()
	defer shareMu.Unlock()
	ids := bindingIDs(accounts)
	if len(ids) < 2 {
		return nil
	}
	main := mainBinding(accounts, ids)
	if main == "" {
		return nil
	}
	var errs []error
	for _, id := range ids {
		cfg := filepath.Join(accounts, id, "config")
		if cfg == main {
			continue
		}
		if pid := liveSession(cfg); pid != 0 {
			log.Printf("reclaude 组织 %s 的配置目录还有 claude 在用（pid %d），这次先不动它", id, pid)
			continue
		}
		if err := linkBinding(main, cfg); err != nil {
			errs = append(errs, fmt.Errorf("绑定 %s：%w", id, err))
		}
	}
	return errors.Join(errs...)
}

// mainBinding：主目录 = 最早的、projects 是真目录（不是接过去的链接）的那个绑定的配置目录
func mainBinding(accounts string, ids []string) string {
	for _, id := range ids {
		cfg := filepath.Join(accounts, id, "config")
		if fi, err := os.Lstat(filepath.Join(cfg, "projects")); err == nil && fi.IsDir() {
			return cfg
		}
	}
	return ""
}

// shareNewBinding：reclaude 在终端里重新登录（设备被解绑后要重新跑 reclaude）或者绑了新组织，都不经过页面，
// current 就指到一个空的新配置目录上，要等 rcweb 下次重启才接。这期间新对话起的 claude 没有原来的设置
// （Bypass 模式的警告框又弹出来，见 bypass_confirm.go；2026-11-17 dev 上新对话因此一直连不上），
// 页面上也看不到原来的对话。所以起对话前、后台巡检时都看一眼：当前绑定不是主目录、又还没接上，就接一次
func (s *Server) shareNewBinding() {
	dir, ok := s.reclaudeConfigDir()
	if !ok {
		return
	}
	if fi, err := os.Lstat(filepath.Join(dir, "projects")); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return // 接好了
	}
	accounts := filepath.Dir(filepath.Dir(dir))
	if main := mainBinding(accounts, bindingIDs(accounts)); main == "" || main == dir {
		return // 它自己就是主目录，或者还没有主目录
	}
	if liveSession(dir) != 0 {
		return // 终端里正用着（刚登录完多半就在用）：先不动，等它退了下次再接，也省得每次巡检都记一行日志
	}
	s.shareReclaudeData()
}

// bindingIDs：有 config 目录的绑定（目录名），按设备编号从小到大（编号是 reclaude 发的，越早越小）。
// 目录名 v1.10 以前就是设备编号，之后是 org-<组织编号>、设备编号在 device.json 里（读不出来的排最后）
func bindingIDs(accounts string) []string {
	type binding struct {
		name string
		dev  int64
	}
	ents, _ := os.ReadDir(accounts)
	var bs []binding
	for _, e := range ents {
		dev := ""
		switch name := e.Name(); {
		case bindingIDRe.MatchString(name):
			dev = name
		case orgBindingRe.MatchString(name):
			dev = bindingDevice(filepath.Join(accounts, name))
		default:
			continue
		}
		if !isDir(filepath.Join(accounts, e.Name(), "config")) {
			continue
		}
		n, err := strconv.ParseInt(dev, 10, 64)
		if err != nil {
			n = math.MaxInt64
		}
		bs = append(bs, binding{e.Name(), n})
	}
	sort.SliceStable(bs, func(i, j int) bool { return bs[i].dev < bs[j].dev })
	ids := make([]string, len(bs))
	for i, b := range bs {
		ids[i] = b.name
	}
	return ids
}

// liveSession：这个配置目录自己的 sessions/ 里还活着的 claude（已经接到主目录上的不算，那是大家共用的）
func liveSession(cfg string) int {
	dir := filepath.Join(cfg, "sessions")
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return 0
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		pid, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
		if err != nil || !strings.HasSuffix(e.Name(), ".json") || pid <= 0 {
			continue
		}
		if syscall.Kill(pid, 0) == nil {
			return pid
		}
	}
	return 0
}

// linkBinding：cfg 里除了账号相关的，都换成指向 main 里同名项的链接；cfg 里已经有的先并进 main
func linkBinding(main, cfg string) error {
	names := map[string]bool{}
	for _, dir := range []string{main, cfg} {
		ents, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range ents {
			names[e.Name()] = true
		}
	}
	var errs []error
	for name := range names {
		if isBindingOwn(name) {
			continue
		}
		if err := linkEntry(filepath.Join(main, name), filepath.Join(cfg, name)); err != nil {
			errs = append(errs, err)
		}
	}
	if err := mergeClaudeJSON(filepath.Join(main, ".claude.json"), filepath.Join(cfg, ".claude.json")); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func linkEntry(src, dst string) error {
	if target, err := os.Readlink(dst); err == nil {
		if target == src {
			return nil
		}
		if err := os.Remove(dst); err != nil { // 指向别处的旧链接
			return err
		}
	} else if fi, err := os.Lstat(dst); err == nil {
		// 这个绑定自己攒下的：并进主目录。两边都有、留不下的收进这个绑定的 backups/
		backups := filepath.Join(filepath.Dir(dst), "backups")
		if err := absorb(src, dst, filepath.Base(dst), fi, backups); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
		return nil // 两边都没有了
	}
	return os.Symlink(src, dst)
}

// absorb：dst（绑定里的真文件 / 目录）并进 src（主目录里的同名项），完了 dst 不在了。rel：相对配置目录的路径
func absorb(src, dst, rel string, fi fs.FileInfo, backups string) error {
	sfi, err := os.Lstat(src)
	if errors.Is(err, fs.ErrNotExist) {
		return moveTo(dst, src, fi) // 主目录没有：整个搬过去
	}
	if err != nil {
		return err
	}
	switch {
	case fi.IsDir() && sfi.IsDir():
		ents, err := os.ReadDir(dst)
		if err != nil {
			return err
		}
		for _, e := range ents {
			cfi, err := e.Info()
			if err != nil {
				return err
			}
			if err := absorb(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), filepath.Join(rel, e.Name()), cfi, backups); err != nil {
				return err
			}
		}
		return os.Remove(dst)
	case rel == "history.jsonl":
		return appendFile(src, dst) // 输入历史：一行一条，接在后面
	case fi.Mode().IsRegular() && sfi.Mode().IsRegular():
		// 两边都有的文件：新的留下，旧的收起来。JSON（settings.json 之类）按键并起来，同名键听主目录的：
		// reclaude 给新绑定写的 settings.json 只有代理那几项，在那边 /model 换过的模型也只是一时的，
		// 整份拿新的会把用户的 hooks、statusLine、默认模型都丢了
		if sameContent(src, dst, fi, sfi) {
			return os.Remove(dst) // 一模一样（插件、同步下来的技能常这样）：不用留
		}
		newer := fi.ModTime().After(sfi.ModTime())
		if strings.HasSuffix(rel, ".json") {
			if merged, ok := mergeJSONObjects(src, dst); ok {
				if err := stash(src, rel, backups); err != nil {
					return err
				}
				if err := os.WriteFile(src, merged, 0o600); err != nil {
					return err
				}
				return stash(dst, rel, backups)
			}
		}
		if !newer {
			return stash(dst, rel, backups)
		}
		if err := stash(src, rel, backups); err != nil {
			return err
		}
		return os.Rename(dst, src)
	default:
		return stash(dst, rel, backups)
	}
}

// moveTo：搬过去；相对的符号链接换了地方就指错了，改成绝对的
func moveTo(from, to string, fi fs.FileInfo) error {
	if fi.Mode()&fs.ModeSymlink != 0 {
		if target, err := os.Readlink(from); err == nil && !filepath.IsAbs(target) {
			if err := os.Symlink(filepath.Join(filepath.Dir(from), target), to); err != nil {
				return err
			}
			return os.Remove(from)
		}
	}
	return os.Rename(from, to)
}

// stash：收进 backups/，名字是原来的相对路径加时间，不删
func stash(path, rel, backups string) error {
	if err := os.MkdirAll(backups, 0o700); err != nil {
		return err
	}
	name := filepath.Join(backups, strings.ReplaceAll(rel, string(filepath.Separator), "__")+".rcweb-"+time.Now().Format("20060102-150405"))
	for i, base := 1, name; ; i++ {
		if _, err := os.Lstat(name); errors.Is(err, fs.ErrNotExist) {
			break
		}
		name = base + "." + strconv.Itoa(i)
	}
	return os.Rename(path, name)
}

func sameContent(a, b string, fa, fb fs.FileInfo) bool {
	if fa.Size() != fb.Size() {
		return false
	}
	da, err1 := os.ReadFile(a)
	db, err2 := os.ReadFile(b)
	return err1 == nil && err2 == nil && bytes.Equal(da, db)
}

// mergeJSONObjects：dst 里 src 没有的顶层键补进 src，同名的听 src 的。有一个不是 JSON 对象就算了
func mergeJSONObjects(src, dst string) ([]byte, bool) {
	var a, b map[string]json.RawMessage
	da, err1 := os.ReadFile(src)
	db, err2 := os.ReadFile(dst)
	if err1 != nil || err2 != nil || json.Unmarshal(da, &a) != nil || json.Unmarshal(db, &b) != nil || a == nil || b == nil {
		return nil, false
	}
	for k, v := range b {
		if _, ok := a[k]; !ok {
			a[k] = v
		}
	}
	out, err := json.MarshalIndent(a, "", "  ")
	return out, err == nil
}

func appendFile(dst, src string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	return os.Remove(src)
}

// mergeClaudeJSON：用户级 MCP 服务器、各项目的记录（信任过没有、项目级 MCP 等）从主目录补到绑定里，绑定已有的不动。
// 账号信息、额度缓存这些是各自的，不碰
func mergeClaudeJSON(mainPath, cfgPath string) error {
	var main, cfg map[string]json.RawMessage
	data, err := os.ReadFile(mainPath)
	if err != nil || json.Unmarshal(data, &main) != nil {
		return nil // 主目录没有或读不懂：没得补
	}
	own, err := os.ReadFile(cfgPath)
	if errors.Is(err, fs.ErrNotExist) {
		cfg = map[string]json.RawMessage{}
	} else if err != nil {
		return err
	} else if err := json.Unmarshal(own, &cfg); err != nil {
		return nil // 读不懂就别动它
	}
	changed := false
	for _, key := range []string{"mcpServers", "projects"} {
		var from, to map[string]json.RawMessage
		if json.Unmarshal(main[key], &from) != nil || len(from) == 0 {
			continue
		}
		if raw, ok := cfg[key]; !ok || json.Unmarshal(raw, &to) != nil || to == nil {
			to = map[string]json.RawMessage{}
		}
		for k, v := range from {
			if _, ok := to[k]; !ok {
				to[k] = v
				changed = true
			}
		}
		cfg[key], _ = json.Marshal(to)
	}
	if !changed {
		return nil
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := cfgPath + ".rcweb-tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, cfgPath)
}
