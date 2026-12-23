package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// 节点自动升级。页面和前端文件只从主机出，接口在各台节点上：节点一旧，页面上的功能会悄悄不见（2026-10-13 macs 上的
// 快捷命令栏就是这么没的）。所以主机上放一份各系统的新版本（$RCWEB_STATE_DIR/release/，`rcweb deploy` 传上去），
// 节点连上时主机在应答里说一声现在是哪个版本（X-Rcweb-Release），不一样的节点自己：
//
//  1. 顺着主机下载自己系统的那份（/node/download/<系统-架构>，签名见 node_auth.go），对 sha256
//  2. 先让新的跑一下 `rcweb version`，报的版本对得上才换：旧的改名成 <程序>.prev，新的放上去
//  3. 记一笔 upgrade.json，退出（退出码 75），交给 launchd / systemd 拉起新的
//  4. 新的连上主机就算成了，删掉记录；起来又倒下三次、或者十分钟都没连上，换回 .prev，那个版本以后不再试
//
// 只在有人管着拉起的时候做（RCWEB_SUPERVISED=1，安装脚本装的服务都带着）：前台手动跑的 rcweb node 退出了就没了。
// tmux 里的 claude / codex 不受影响：tmux 服务器不是 rcweb 的子进程。

// buildID：构建时 -ldflags "-X main.buildID=…" 写进来（bin/rcweb 的 build_go）。空 = 开发时自己编的，不参与自动升级
var buildID string

const (
	releaseDirName   = "release"
	releaseIndex     = "release.json"
	releaseHeader    = "X-Rcweb-Release"
	upgradeMarker    = "upgrade.json"
	upgradeSkipFile  = "upgrade-skip"
	exitRestart      = 75 // 让 systemd（Restart=on-failure）和 launchd（KeepAlive）都把它拉起来
	upgradeMaxTries  = 3
	upgradeConfirmBy = 10 * time.Minute
)

var releaseFileRe = regexp.MustCompile(`^(linux|darwin|windows)-(amd64|arm64)$`)

type releaseFile struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type releaseInfo struct {
	Build string                 `json:"build"`
	Files map[string]releaseFile `json:"files"` // 键是 <系统>-<架构>，程序本身是同目录下的 rcweb-<键>
}

// releaseCache：release.json 按修改时间缓存
type releaseCache struct {
	mu    sync.Mutex
	mtime time.Time
	info  releaseInfo
}

func releaseDir() string { return filepath.Join(stateDir(), releaseDirName) }

func (h *nodeHub) release() releaseInfo {
	path := filepath.Join(releaseDir(), releaseIndex)
	fi, err := os.Stat(path)
	h.rel.mu.Lock()
	defer h.rel.mu.Unlock()
	if err != nil {
		h.rel.info, h.rel.mtime = releaseInfo{}, time.Time{}
		return releaseInfo{}
	}
	if !fi.ModTime().Equal(h.rel.mtime) {
		var info releaseInfo
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &info) == nil {
			h.rel.info = info
		} else {
			h.rel.info = releaseInfo{}
		}
		h.rel.mtime = fi.ModTime()
	}
	return h.rel.info
}

// GET /node/download/{file}：节点（升级、安装脚本）来取程序。认节点签名，也认旧方式的共用 token
func (h *nodeHub) handleDownload(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	if !releaseFileRe.MatchString(file) {
		writeErr(w, http.StatusNotFound, "没有这个系统的版本: "+file)
		return
	}
	if !h.authed(r) {
		if _, _, err := h.verifyNode(r, "download:"+file); err != nil {
			writeErr(w, http.StatusUnauthorized, err.Error())
			return
		}
	}
	rel := h.release()
	meta, ok := rel.Files[file]
	if !ok {
		writeErr(w, http.StatusNotFound, "主机上没放 "+file+" 的版本（rcweb deploy 会传上来）")
		return
	}
	f, err := os.Open(filepath.Join(releaseDir(), "rcweb-"+file))
	if err != nil {
		writeErr(w, http.StatusNotFound, "主机上的文件不见了: "+err.Error())
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() != meta.Size {
		writeErr(w, http.StatusConflict, "主机上的文件和 release.json 对不上（正在传？）")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Rcweb-Sha256", meta.SHA256)
	w.Header().Set("X-Rcweb-Build", rel.Build)
	http.ServeContent(w, r, "rcweb-"+file, fi.ModTime(), f)
}

// ---- 节点这头 ----

type upgradeState struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Exe   string `json:"exe"`
	Prev  string `json:"prev"`
	Tries int    `json:"tries"`
	At    int64  `json:"at"` // 换上去的时间（毫秒）
}

func markerPath() string { return filepath.Join(stateDir(), upgradeMarker) }

func readMarker() (upgradeState, bool) {
	var m upgradeState
	data, err := os.ReadFile(markerPath())
	if err != nil || json.Unmarshal(data, &m) != nil {
		return m, false
	}
	return m, true
}

func writeMarker(m upgradeState) error {
	data, _ := json.Marshal(m)
	return os.WriteFile(markerPath(), data, 0o600)
}

func skippedBuild(b string) bool {
	data, _ := os.ReadFile(filepath.Join(stateDir(), upgradeSkipFile))
	return b != "" && strings.TrimSpace(string(data)) == b
}

// checkUpgradeOnStart：刚起来时看一眼是不是升级换上来的。倒下太多次就换回旧的、退出让人再拉起旧的
func checkUpgradeOnStart() {
	m, ok := readMarker()
	if !ok {
		return
	}
	if buildID != m.To {
		// 跑的不是换上去的那个（已经换回去了，或者有人手动装了别的）：这笔不算了
		_ = os.Remove(markerPath())
		return
	}
	m.Tries++
	if m.Tries <= upgradeMaxTries {
		_ = writeMarker(m)
		return
	}
	rollback(m, fmt.Sprintf("新版本 %s 起来又倒下了 %d 次", m.To, m.Tries-1))
}

// rollback：换回 .prev，记下这个版本别再试，退出让 launchd / systemd 拉起旧的
func rollback(m upgradeState, why string) {
	log.Printf("升级失败，换回 %s: %s", m.From, why)
	_ = os.WriteFile(filepath.Join(stateDir(), upgradeSkipFile), []byte(m.To+"\n"), 0o600)
	if err := os.Rename(m.Prev, m.Exe); err != nil {
		log.Printf("换回旧版本失败: %v（手动把 %s 改回 %s）", err, m.Prev, m.Exe)
		_ = os.Remove(markerPath())
		return
	}
	_ = os.Remove(markerPath())
	exitProcess(exitRestart)
}

// 测试里换掉：别真的退出、别动正在跑的测试程序本身
var (
	exitProcess = os.Exit
	selfExe     = os.Executable
)

// confirmUpgrade：连上主机了。是升级换上来的话，这次升级算成了
func confirmUpgrade() {
	if m, ok := readMarker(); ok && m.To == buildID {
		_ = os.Remove(markerPath())
		log.Printf("已升级到 %s（原来是 %s）", m.To, m.From)
	}
}

// watchUpgradeDeadline：换上来十分钟都没连上主机，当它坏了
func watchUpgradeDeadline(ctx context.Context) {
	m, ok := readMarker()
	if !ok || m.To != buildID {
		return
	}
	wait := time.Until(time.UnixMilli(m.At).Add(upgradeConfirmBy))
	select {
	case <-time.After(max(wait, time.Second)):
	case <-ctx.Done():
		return
	}
	if m, ok := readMarker(); ok && m.To == buildID {
		rollback(m, "十分钟都没连上主机")
	}
}

// restartRequested：要退出让人拉起来（升级），main 收尾时用 exitRestart 退出
var restartRequested atomic.Bool

var requestRestart = func() {
	restartRequested.Store(true)
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM) // 走正常的退出：挂着的 hook 先回掉
}

// maybeUpgrade：主机说现在是 release 这个版本。不一样、能换、没试坏过，就去换（一个进程只试一次）
func (u *nodeUplink) maybeUpgrade(base, release string) {
	if release == "" || buildID == "" || release == buildID || !u.s.cfg.Supervised || skippedBuild(release) {
		return
	}
	if !u.upgrading.CompareAndSwap(false, true) {
		return
	}
	go func() {
		err := u.upgrade(base, release)
		if err != nil {
			log.Printf("升级到 %s 没成，接着用 %s: %v", release, buildID, err)
			u.upgrading.Store(false)
		}
	}()
}

func (u *nodeUplink) upgrade(base, release string) error {
	file := runtime.GOOS + "-" + runtime.GOARCH
	exe, err := selfExe()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return fmt.Errorf("找不到自己在哪: %w", err)
	}
	log.Printf("主机上是 %s，这台是 %s：下载 %s 的新版本", release, buildID, file)
	dl, err := url.Parse(base)
	if err != nil {
		return err
	}
	dl.Scheme = map[string]string{"ws": "http", "wss": "https"}[dl.Scheme]
	dl.Path = strings.TrimRight(dl.Path, "/") + "/node/download/" + file
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, dl.String(), nil)
	auth, err := u.authHeader(ctx, "download:"+file)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", auth)
	// 不用 u.client：它的 ResponseHeaderTimeout 是给控制连接的，下载慢一点没关系
	resp, err := (&http.Client{Transport: u.client.Transport}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("主机回了 %d: %s", resp.StatusCode, oneLine(string(b), 200))
	}
	if got := resp.Header.Get("X-Rcweb-Build"); got != release {
		return fmt.Errorf("下载到的是 %s，不是 %s（主机刚换了版本？下次连上再说）", got, release)
	}
	want := resp.Header.Get("X-Rcweb-Sha256")
	newPath := exe + ".new"
	f, err := os.OpenFile(newPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return fmt.Errorf("写不了 %s: %w", newPath, err)
	}
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, sum), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(newPath)
		return fmt.Errorf("下载断了: %w", err)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); want == "" || got != want {
		os.Remove(newPath)
		return fmt.Errorf("校验和对不上（%s ≠ %s）", got, want)
	}
	// 先让它自己报一下版本：拿错了系统、文件坏了，在这一步就露馅，旧的还在原地
	vctx, vcancel := context.WithTimeout(ctx, 20*time.Second)
	out, err := exec.CommandContext(vctx, newPath, "version").Output()
	vcancel()
	if err != nil || strings.TrimSpace(string(out)) != release {
		os.Remove(newPath)
		return fmt.Errorf("新版本跑不起来（%v，报的是 %q）", err, strings.TrimSpace(string(out)))
	}
	prev := exe + ".prev"
	if err := os.Rename(exe, prev); err != nil {
		os.Remove(newPath)
		return fmt.Errorf("挪不动旧版本: %w", err)
	}
	if err := os.Rename(newPath, exe); err != nil {
		_ = os.Rename(prev, exe)
		return fmt.Errorf("放不上新版本: %w", err)
	}
	if err := writeMarker(upgradeState{From: buildID, To: release, Exe: exe, Prev: prev, At: time.Now().UnixMilli()}); err != nil {
		log.Printf("记不下升级记录（换不回去了）: %v", err)
	}
	log.Printf("新版本 %s 已就位，重启换上（tmux 里的东西不受影响）", release)
	requestRestart()
	return nil
}
