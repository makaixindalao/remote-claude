package main

import "strings"

// 带 --dangerously-skip-permissions 起的 claude，设置里没有 skipDangerousModePermissionPrompt 时，起来先弹这个
// （2.1.321，140 列的 tmux 里原样抓的）：
//
//	────────────────────────────────────────
//	  WARNING: Claude Code running in Bypass Permissions mode
//	  In Bypass Permissions mode, Claude Code will not ask for your approval before running potentially dangerous commands.
//	  …
//	  ❯ No, exit
//	    Yes, I accept
//	  Enter to confirm · Esc to cancel
//
// 只有网页上选了 bypassPermissions 才会带这个参数（chatCommand），那就是同意了（rcweb 切到这个模式也从不另外确认），
// 替你选「Yes, I accept」。平常设置里早就记着不再问；reclaude 换了绑定、新绑定的配置目录还没接到共用数据上
// （reclaude_share.go）时就会冒出来。没人答就一直停在这儿，页面上一直连不上（2026-11-17 dev 上就是这样）。
//
// 和信任目录、加上传目录那两个框一样：光标默认在「No, exit」上，选项没有编号，列表绕圈。
// 所以每按一下都重新看：光标在 No 上按 ↓，看见到了 Yes 才回车；刚弹出来还没有 ❯ 时不按

const bypassTitle = "WARNING: Claude Code running in Bypass Permissions mode"

type bypassStep int

const (
	bypassNone  bypassStep = iota // 不是这个框
	bypassDim                     // 是，选项还没亮（没有 ❯）
	bypassOnNo                    // 光标在「No, exit」上
	bypassOnYes                   // 光标在「Yes, I accept」上
)

// bypassPrompt：pane（去掉颜色的窗格）里弹着的是不是这个框，光标在哪
func bypassPrompt(pane string) bypassStep {
	lines := strings.Split(pane, "\n")
	top := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == bypassTitle {
			top = i
			break
		}
	}
	if top < 0 {
		return bypassNone
	}
	step := bypassNone
	for _, l := range lines[top+1:] {
		t := strings.TrimSpace(l)
		cursor := strings.HasPrefix(t, "❯")
		switch strings.TrimSpace(strings.TrimPrefix(t, "❯")) {
		case "Yes, I accept":
			if cursor {
				return bypassOnYes
			}
			if step == bypassNone {
				step = bypassDim
			}
		case "No, exit":
			if cursor {
				step = bypassOnNo
			} else if step == bypassNone {
				step = bypassDim
			}
		}
	}
	return step
}
