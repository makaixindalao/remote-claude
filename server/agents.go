package main

import (
	"os/exec"
	"path/filepath"
)

// 三种 CLI：claude（Claude Code）、codex（OpenAI Codex CLI）、grok（Grok Build）。
//
// 会话记录各存各的（~/.claude/projects、~/.codex/sessions、~/.grok/sessions），到了页面上统一成
// 同一种 SessionInfo 和 Entry；跑起来都在 tmux 里（term.go）。
// 接口参数里不写 agent 的一律当 claude，老链接照样能用。

const (
	agentClaude = "claude"
	agentCodex  = "codex"
	agentGrok   = "grok"
)

func validAgent(a string) bool { return a == agentClaude || a == agentCodex || a == agentGrok }

func normAgent(a string) string {
	if a == "" {
		return agentClaude
	}
	return a
}

// chatAgent：有网页对话的 CLI（见 chat.go）。grok 没有能跟着读的会话记录，只在终端里用
func chatAgent(a string) bool {
	a = normAgent(a)
	return a == agentClaude || a == agentCodex
}

func (s *Server) agentBin(a string) string {
	switch a {
	case agentCodex:
		return s.cfg.CodexBin
	case agentGrok:
		return s.cfg.GrokBin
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
	}
	return s.cfg.ClaudeDir
}

// availableAgents：VPS 上装了的才在页面上给选项。claude 是本项目的主角，一直算在内
func (s *Server) availableAgents() []string {
	out := []string{agentClaude}
	for _, a := range []string{agentCodex, agentGrok} {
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
