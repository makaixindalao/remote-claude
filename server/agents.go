package main

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// 六种 CLI：claude（Claude Code）、codex（OpenAI Codex CLI）、grok（Grok Build）、agy（Google Antigravity CLI）、
// omp（Oh My Pi）、opencode（OpenCode）。
//
// 会话记录各存各的（~/.claude/projects、~/.codex/sessions、~/.grok/sessions、~/.gemini/antigravity-cli/conversations、
// ~/.omp/agent/sessions、~/.local/share/opencode/opencode.db），到了页面上统一成同一种 SessionInfo 和 Entry；
// 跑起来都在 tmux 里（term.go）。接口参数里不写 agent 的一律当 claude，老链接照样能用。

const (
	agentClaude   = "claude"
	agentCodex    = "codex"
	agentGrok     = "grok"
	agentAgy      = "agy"
	agentOmp      = "omp"
	agentOpencode = "opencode"
)

func validAgent(a string) bool {
	return a == agentClaude || a == agentCodex || a == agentGrok || a == agentAgy || a == agentOmp || a == agentOpencode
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
	return a == agentClaude || a == agentCodex || a == agentAgy || a == agentOmp || a == agentOpencode
}

// scannedAgent：没有 hooks、状态和要你选的框全靠扫的 CLI（codex、agy、omp、opencode）：对话页认窗格里弹的选择列表当卡片，
// 状态从会话记录读（tmux_agents.go / agy_scan.go / omp_scan.go / opencode_scan.go），rcweb 自己起的也一样
func scannedAgent(a string) bool {
	a = normAgent(a)
	return a == agentCodex || a == agentAgy || a == agentOmp || a == agentOpencode
}

func (s *Server) agentBin(a string) string {
	switch a {
	case agentCodex:
		return s.cfg.CodexBin
	case agentGrok:
		return s.cfg.GrokBin
	case agentAgy:
		return s.cfg.AgyBin
	case agentOmp:
		return s.cfg.OmpBin
	case agentOpencode:
		return s.cfg.OpencodeBin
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
	case agentOmp:
		return s.cfg.OmpDir
	case agentOpencode:
		return s.cfg.OpencodeDir
	}
	return s.claudeDir()
}

// availableAgents：VPS 上装了的才在页面上给选项。claude 是本项目的主角，一直算在内
func (s *Server) availableAgents() []string {
	out := []string{agentClaude}
	for _, a := range []string{agentCodex, agentGrok, agentAgy, agentOmp, agentOpencode} {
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

// sessionNameToken：拼 tmux 会话名后缀（8 字符以内，短 ID 不越界）。
// OpenCode 的会话 ID 是 ses_<时间戳前缀><随机尾部>，前 8 位几乎只剩 4 位时间戳极易碰撞，取末尾 8 位随机尾；
// 其余 CLI（UUID 等）保持前 8 位，和前端 lib/route.ts 的 sessionNameToken 一致。
func sessionNameToken(id string) string {
	if strings.HasPrefix(id, "ses_") && len(id) > 8 {
		return id[len(id)-8:]
	}
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// agentEnvAbs：将自定义数据目录归一成绝对路径，防止子进程在其它工作目录下读取到相对路径导致扫描与启动分裂
func agentEnvAbs(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if a, err := filepath.Abs(p); err == nil {
		return filepath.Clean(a)
	}
	return filepath.Clean(p)
}

// agentEnvErr：校验自定义数据目录能否无歧义映射到 CLI 原生环境变量。
// OpenCode 只认 $XDG_DATA_HOME/opencode，因此自定义 RCWEB_OPENCODE_DIR（包括相对路径 "."）末级目录名必须为 opencode，避免扫描和启动指向不同目录。
func (s *Server) agentEnvErr(agent string) error {
	if s == nil || s.cfg == nil {
		return nil
	}
	if normAgent(agent) == agentOpencode {
		if dir := agentEnvAbs(s.cfg.OpencodeDir); dir != "" && filepath.Base(dir) != "opencode" {
			return fmt.Errorf("自定义 OpenCode 数据目录 %s 的末级目录名必须为 opencode（OpenCode 通过 XDG_DATA_HOME/opencode 定位数据库）", dir)
		}
	}
	return nil
}

// agentEnvPairs：把自定义数据目录（RCWEB_OMP_DIR / RCWEB_OPENCODE_DIR）转成子进程认的原生环境变量。
// 仅在配置目录有效且 CLI 原生支持通过该环境变量定向时返回，避免出现扫描与启动目录分裂。
func (s *Server) agentEnvPairs(agent string) [][2]string {
	if s == nil || s.cfg == nil {
		return nil
	}
	switch normAgent(agent) {
	case agentOmp:
		if dir := agentEnvAbs(s.cfg.OmpDir); dir != "" {
			return [][2]string{
				{"OMP_AGENT_DIR", dir},
				{"PI_CODING_AGENT_DIR", dir},
			}
		}
	case agentOpencode:
		if dir := agentEnvAbs(s.cfg.OpencodeDir); dir != "" && filepath.Base(dir) == "opencode" {
			return [][2]string{
				{"XDG_DATA_HOME", filepath.Dir(dir)},
			}
		}
	}
	return nil
}

// agentEnvArgs：tmux shell 命令里紧跟 `env -u TMUX -u TMUX_PANE` 后面的 `KEY='val'` 环境变量参数
func (s *Server) agentEnvArgs(agent string) []string {
	pairs := s.agentEnvPairs(agent)
	if len(pairs) == 0 {
		return nil
	}
	out := make([]string, 0, len(pairs))
	for _, kv := range pairs {
		out = append(out, kv[0]+"="+shq(kv[1]))
	}
	return out
}

// agentChildEnv：给 exec.Command 子进程的环境（在 childEnv 基础上注入 agent 原生数据目录环境变量）
func (s *Server) agentChildEnv(agent string, extra ...string) []string {
	pairs := s.agentEnvPairs(agent)
	var overrides []string
	overrideKeys := map[string]bool{}
	for _, kv := range pairs {
		overrideKeys[kv[0]] = true
		overrides = append(overrides, kv[0]+"="+kv[1])
	}
	for _, e := range extra {
		if k, _, ok := strings.Cut(e, "="); ok {
			overrideKeys[k] = true
		}
		overrides = append(overrides, e)
	}
	base := childEnv()
	if len(overrideKeys) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if overrideKeys[k] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, overrides...)
}
