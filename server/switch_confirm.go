package main

import (
	"log"
	"slices"
	"strings"
	"sync"
	"time"
)

// 切模型 / effort 前 TUI 问的那一句：对话里已经有缓存时，/model、/effort 会先弹「Switch model?」「Change effort level?」
// （换了下一条要把整段历史重读一遍），第一项是「Yes, switch to …」。网页上点的、对话框里打的 /model、终端里打的、
// claude 正忙着、命令排到后面才弹的，都是你要换：不问，直接替你选是。按不下去的才在页面上显示成卡片让人选

var switchTitles = []string{"Switch model?", "Change effort level?"}

// switchYes：d 是这种确认框的话返回「Yes, switch to …」那一项
func switchYes(d TUIDialog) (DialogOption, bool) {
	if d.Kind != "" || !slices.Contains(switchTitles, d.Title) {
		return DialogOption{}, false
	}
	for _, o := range d.Options {
		if strings.HasPrefix(o.Label, "Yes, switch to") {
			return o, true
		}
	}
	return DialogOption{}, false
}

// 一个框按了没成，这么久之内不再按它（留给人在卡片上选），过了再试
const switchRetry = 30 * time.Second

// switchState：哪些对话正在替你选（同一个对话一次只按一回）、哪个框刚按了没成
type switchState struct {
	mu     sync.Mutex
	busy   map[string]bool
	failed map[string]switchFail // tmux 会话名 →
}

type switchFail struct {
	id string
	at time.Time
}

// acceptSwitch：d 是切换的确认框就在后台替你选是，返回 true（页面上不用提它）；
// 不是这种框、或者这个框刚按过没成，返回 false
func (h *chatHub) acceptSwitch(name string, d TUIDialog) bool {
	yes, ok := switchYes(d)
	if !ok {
		return false
	}
	st := &h.switches
	st.mu.Lock()
	defer st.mu.Unlock()
	if f, ok := st.failed[name]; ok && f.id == d.ID && time.Since(f.at) < switchRetry {
		return false
	}
	if st.busy[name] {
		return true
	}
	if st.busy == nil {
		st.busy, st.failed = map[string]bool{}, map[string]switchFail{}
	}
	st.busy[name] = true
	go func() {
		_, err := h.chooseDialog(name, d.ID, yes.N)
		// 几路同时看到（网页上切的那条、对话页的轮询、后台的轮询）时后到的会说「不在了」：框已经关了就不算没按成
		stuck := false
		if err != nil {
			cur, ok := h.s.readDialog(name)
			stuck = ok && cur.ID == d.ID
		}
		st.mu.Lock()
		delete(st.busy, name)
		if stuck {
			st.failed[name] = switchFail{id: d.ID, at: time.Now()}
		} else {
			delete(st.failed, name)
		}
		st.mu.Unlock()
		switch {
		case stuck:
			log.Printf("%s：%s 没替你选成，留给人选: %v", name, d.Title, err)
			h.changed(name)
		case err == nil:
			log.Printf("%s：%s 替你选了「%s」", name, d.Title, yes.Label)
		}
	}()
	return true
}

// watchSwitch：没人开着对话页时也替你选（后台每隔几秒看一眼，见 watchDialogs）。
// 顺带看一眼是不是起来时问要不要加上传目录（add_dir_confirm.go，那个框没有编号，readDialog 认不出）
func (h *chatHub) watchSwitch(name string) {
	pane, err := h.s.capturePane(name)
	if err != nil || inputReady(pane) {
		return
	}
	if addDirPrompt(pane, addDirDirs()) != addDirNone {
		go h.acceptAddDir(name)
		return
	}
	if d, ok := h.s.dialogOf(name, pane); ok {
		h.acceptSwitch(name, d)
	}
}
