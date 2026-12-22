package main

import "testing"

// 架构师正文里行内提到 `<wf-plan>`，真正的规划块在后面独占一行：进展摘要不能在行内提及处被截成半句。
func TestPlanBlockStartSkipsInlineMention(t *testing.T) {
	text := "两处写操作被拒，完整方案直接放在下方 `<wf-plan>` 中。\n\n## 结论\n拆成 9 个特性。\n\n<wf-plan>\n{\"nonce\":\"x\"}\n</wf-plan>"
	cases := []struct {
		name string
		text string
		want int
	}{
		{"行内提及加行首块", text, len(text) - len("<wf-plan>\n{\"nonce\":\"x\"}\n</wf-plan>")},
		{"只有行内提及", "放在下方 `<wf-plan>` 中", -1},
		{"流式中块未闭合", "结论\n<wf-plan>\n{\"a\":", len("结论\n")},
		{"块紧跟正文同行", "如下：<wf-plan>{}</wf-plan>", len("如下：")},
		{"没有块", "普通回复", -1},
	}
	for _, c := range cases {
		if got := planBlockStart(c.text); got != c.want {
			t.Errorf("%s: planBlockStart=%d want %d", c.name, got, c.want)
		}
	}
	note := extractLiveNote([]WorkflowMsg{{Role: "assistant", Text: text}})
	if note == "" || note == "两处写操作被拒，完整方案直接放在下方 `" {
		t.Errorf("extractLiveNote 被行内提及截断: %q", note)
	}
}
