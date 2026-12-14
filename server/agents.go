package main

import (
	"os/exec"
	"path/filepath"
)

// 四种 CLI：claude（Claude Code）、codex（OpenAI Codex CLI）、grok（Grok Build）、agy（Google Antigravity CLI）。
//
// 会话记录各存各的（~/.claude/projects、~/.codex/sessions、~/.grok/sessions、~/.gemini/antigravity-cli/conversations），到了页面上统一成
// 同一种 SessionInfo 和 Entry；跑起来都在 tmux 里（term.go）。
// 接口参数里不写 agent 的一律当 claude，老链接照样能用。

const (
	agentClaude = "claude"
	agentCodex  = "codex"
	agentGrok   = "grok"
	agentAgy    = "agy"
)

func validAgent(a string) bool {
	return a == agentClaude || a == agentCodex || a == agentGrok || a == agentAgy
}

func normAgent(a string) string {
	if a == "" {
		return agentClaude
	}
	return a
}

// chatAgent：有网页对话的 CLI（见 chat.go）。grok 没有能跟着读的会话记录，只在终端里用
func chatAgent(a string) bool {
	a = normAgent(a)
	return a == agentClaude || a == agentCodex || a == agentAgy
}

// scannedAgent：没有 hooks、状态和要你选的框全靠扫的 CLI（codex、agy）：对话页认窗格里弹的选择列表当卡片，
// 状态从会话记录读（tmux_agents.go），rcweb 自己起的也一样
func scannedAgent(a string) bool {
	a = normAgent(a)
	return a == agentCodex || a == agentAgy
}

func (s *Server) agentBin(a string) string {
	switch a {
	case agentCodex:
		return s.cfg.CodexBin
	case agentGrok:
		return s.cfg.GrokBin
	case agentAgy:
		return s.cfg.AgyBin
	}
	return s.claudeBin()
}

// agentHome：各自的数据目录，回收站也放在这下面
func (s *Server) agentHome(a string) string {
	switch a {
	case agentCodex:
		return s.cfg.CodexDir
	case agentGrok:
		return s.cfg.GrokDir
	case agentAgy:
		return s.cfg.AgyDir
	}
	return s.claudeDir()
}

// availableAgents：VPS 上装了的才在页面上给选项。claude 是本项目的主角，一直算在内
func (s *Server) availableAgents() []string {
	out := []string{agentClaude}
	for _, a := range []string{agentCodex, agentGrok, agentAgy} {
		if _, err := exec.LookPath(s.agentBin(a)); err == nil {
			out = append(out, a)
		}
	}
	return out
}

// agentDir：CODEX_HOME / GROK_HOME 这类环境变量优先，和 CLI 自己找数据目录的规则一致
func agentDir(envKey, homeEnv, home, name string) string {
	return filepath.Clean(env(envKey, env(homeEnv, filepath.Join(home, name))))
}
