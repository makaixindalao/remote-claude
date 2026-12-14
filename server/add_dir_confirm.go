package main

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// claude 2.1.326 起，--add-dir 给的目录要是还没信任过，起来时先问一句（120 列的 tmux 里原样抓的）：
//
//	────────────────────────────────────────
//	 Adding a new directory:
//
//	 /Users/me/.local/state/rcweb/uploads
//
//	 This session hasn't worked here before. Is this a directory you created or one you trust?
//	 …
//	 ❯ No, exit
//	   Yes, add it
//
//	 Enter to confirm · Esc to cancel
//
// rcweb 起的 claude 都带 --add-dir 网页上传目录（term.go 的 claudeTail）。那是 rcweb 自己的目录，替你选「Yes, add it」；
// 别的目录不碰。答案只管这一个进程，所以每次起都会问（新对话、休眠了接上、开机续上，Orca 里、tmux 里都一样）。
// 没人答就一直停在这儿：选项没有编号，parseDialog 认不出，页面上也没有卡片可点。
//
// 按的时候要小心：光标默认在「No, exit」上，列表是绕圈的（在「Yes」上再按 ↓ 就回到「No」），回车在「No」上 claude 就退了。
// 所以每按一下都重新看一眼：光标在「No」上按 ↓，看见光标到了「Yes」才回车；同一个对话一次只有一路在按。
// 刚弹出来的半秒里不收键（选项是灰的，没有 ❯），等 ❯ 出来再按

type addDirStep int

const (
	addDirNone  addDirStep = iota // 不是这个框（或者问的不是上传目录）
	addDirDim                     // 是，还没亮（刚弹出来，没有 ❯）
	addDirOnNo                    // 光标在「No, …」上
	addDirOnYes                   // 光标在「Yes, add it」上
)

const addDirTitle = "Adding a new directory:"

// addDirPrompt：pane（去掉颜色的窗格）里弹着的是不是问 dirs 里某个目录的这个框，光标在哪
func addDirPrompt(pane string, dirs []string) addDirStep {
	lines := strings.Split(pane, "\n")
	top := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == addDirTitle {
			top = i
			break
		}
	}
	if top < 0 {
		return addDirNone
	}
	// 目录在标题下面、「This session hasn't …」/「This directory is part of …」上面；窄窗格里长路径折成几行，接回去
	i, path := top+1, ""
	for ; i < len(lines); i++ {
		l := strings.TrimSpace(lines[i])
		if strings.HasPrefix(l, "This ") {
			break
		}
		path += l
	}
	if path == "" || !addDirOurs(path, dirs) {
		return addDirNone
	}
	yes, no := false, false
	step := addDirDim
	for ; i < len(lines); i++ {
		l := strings.TrimSpace(lines[i])
		label := strings.TrimSpace(strings.TrimPrefix(l, "❯"))
		cursor := label != l
		switch {
		case label == "Yes, add it":
			yes = true
			if cursor {
				step = addDirOnYes
			}
		case strings.HasPrefix(label, "No, "):
			no = true
			if cursor {
				step = addDirOnNo
			}
		}
	}
	if !yes || !no {
		return addDirNone
	}
	return step
}

// addDirOurs：TUI 里写的目录是不是 dirs 里的一个（它显示的是解开链接以后的路径，家目录也可能写成 ~）
func addDirOurs(path string, dirs []string) bool {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, rest)
		}
	}
	path = filepath.Clean(path)
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if path == filepath.Clean(d) {
			return true
		}
		if real, err := filepath.EvalSymlinks(d); err == nil && path == real {
			return true
		}
	}
	return false
}

// addDirDirs：替你答哪些目录：只有网页上传目录（rcweb 起 claude 时自己加的那个）
func addDirDirs() []string { return []string{uploadDir()} }

// addDirState：哪些对话正在替你答（一次只来一路，多按一下 ↓ 就绕回「No」了）、哪些刚答了没成
type addDirState struct {
	mu     sync.Mutex
	busy   map[string]bool
	failed map[string]time.Time // tmux 会话名 → 上回没答成的时候
}

// acceptAddDir：终端里弹着这个框就替你选「Yes, add it」，按完（框没了）才回来。
// 另一路正在答、或者刚答过没成（switchRetry 之内）直接返回。答成了返回 true
func (h *chatHub) acceptAddDir(name string) bool {
	st := &h.addDirs
	st.mu.Lock()
	if st.busy[name] || time.Since(st.failed[name]) < switchRetry {
		st.mu.Unlock()
		return false
	}
	if st.busy == nil {
		st.busy, st.failed = map[string]bool{}, map[string]time.Time{}
	}
	st.busy[name] = true
	st.mu.Unlock()

	done, err := h.answerAddDir(name)

	st.mu.Lock()
	delete(st.busy, name)
	if err != nil {
		st.failed[name] = time.Now()
	} else {
		delete(st.failed, name)
	}
	st.mu.Unlock()
	switch {
	case err != nil:
		log.Printf("%s：claude 问要不要加上传目录，没替你选成: %v", name, err)
	case done:
		log.Printf("%s：claude 问要不要加上传目录 %s，替你选了「Yes, add it」", name, uploadDir())
	}
	return done
}

// answerAddDir：一步一看地按：光标在「No」上按 ↓，在「Yes」上回车，还没亮就等。框没了就是答完了
func (h *chatHub) answerAddDir(name string) (bool, error) {
	dirs := addDirDirs()
	enters := 0
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		pane, err := h.s.capturePane(name)
		if err != nil {
			return false, nil // 会话没了：不算没答成
		}
		var key string
		switch addDirPrompt(pane, dirs) {
		case addDirNone:
			return enters > 0, nil
		case addDirOnNo:
			key = "Down"
		case addDirOnYes:
			// 窗口太矮、框显示不全时 claude 不收回车（「To trust this folder, first make the window taller」）
			if enters == 3 {
				return false, errors.New("回车按了三次，框还在（窗口太矮？）")
			}
			key = "Enter"
			enters++
		}
		if key != "" {
			if err := h.s.keys(name, key); err != nil {
				return false, err
			}
		}
		// 按完那一下 250ms 之内再按的会被它当成手滑丢掉；也给它时间重画，下一眼才看得到光标挪没挪
		time.Sleep(350 * time.Millisecond)
	}
	return false, errors.New("十秒了框还在")
}
