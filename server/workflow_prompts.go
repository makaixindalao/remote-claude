package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	wfMaxDevArchBytes         = 64 << 10
	wfMaxReviewerArchBytes    = 64 << 10
	wfMaxReviewerTestLogBytes = 16 << 10
	wfMaxGuidanceArchBytes    = 32 << 10
	wfMaxGuidanceFindingBytes = 32 << 10
	wfMaxGuidancePrevBytes    = 8 << 10
	wfMaxReviewerGuideBytes   = 8 << 10
)

func truncateHeadUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

func truncateTailUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:], true
}

// 四角色系统提示词与严格 JSON Schema（兼容 OpenAI Codex --output-schema、Claude --json-schema、AGY --json-schema）。
// 注意：OpenAI strict schema 要求每个 object 都带 additionalProperties:false 且 required 覆盖全部 properties。

const wfReviewSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "verdict": {
      "type": "string",
      "enum": ["approve", "request_changes", "rollback_and_redesign"]
    },
    "scope_note": { "type": "string" },
    "redesign_plan": { "type": "string" },
    "issue_resolutions": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "issueId": { "type": "string" },
          "status": { "type": "string", "enum": ["fixed", "not_fixed"] },
          "note": { "type": "string" }
        },
        "required": ["issueId", "status", "note"]
      }
    },
    "issues": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "severity": { "type": "string", "enum": ["P0", "P1", "P2"] },
          "file": { "type": "string" },
          "line": { "type": "integer" },
          "title": { "type": "string" },
          "evidence": { "type": "string" },
          "fix_hint": { "type": "string" }
        },
        "required": ["severity", "file", "line", "title", "evidence", "fix_hint"]
      }
    }
  },
  "required": ["verdict", "scope_note", "redesign_plan", "issue_resolutions", "issues"]
}`

const wfArbitrationSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "decision": {
      "type": "string",
      "enum": ["fix_locally", "confirm_redesign"]
    },
    "reason": { "type": "string" },
    "redesign_plan": { "type": "string" }
  },
  "required": ["decision", "reason", "redesign_plan"]
}`

// wfArchGuidanceSchemaJSON 超限兜底：架构师只读诊断后给出继续修复指导或重设方案
const wfArchGuidanceSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "decision": {
      "type": "string",
      "enum": ["continue_fix", "redesign"]
    },
    "diagnosis": { "type": "string" },
    "guidance": { "type": "string" },
    "redesign_plan": { "type": "string" }
  },
  "required": ["decision", "diagnosis", "guidance", "redesign_plan"]
}`

const wfPlanSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "nonce": { "type": "string" },
    "summary": { "type": "string" },
    "architecture": { "type": "string" },
    "features": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "id": { "type": "string" },
          "title": { "type": "string" },
          "summary": { "type": "string" },
          "dependsOn": { "type": "array", "items": { "type": "string" } }
        },
        "required": ["id", "title", "summary", "dependsOn"]
      }
    },
    "units": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "id": { "type": "string" },
          "featureId": { "type": "string" },
          "title": { "type": "string" },
          "brief": { "type": "string" },
          "acceptance": { "type": "array", "items": { "type": "string" } },
          "hintPaths": { "type": "array", "items": { "type": "string" } },
          "dependsOn": { "type": "array", "items": { "type": "string" } },
          "suggestedTests": {
            "type": "array",
            "items": {
              "type": "object",
              "additionalProperties": false,
              "properties": {
                "name": { "type": "string" },
                "cwd": { "type": "string" },
                "argv": { "type": "array", "items": { "type": "string" } },
                "timeoutSeconds": { "type": "integer" }
              },
              "required": ["name", "cwd", "argv", "timeoutSeconds"]
            }
          }
        },
        "required": ["id", "featureId", "title", "brief", "acceptance", "hintPaths", "dependsOn", "suggestedTests"]
      }
    }
  },
  "required": ["nonce", "summary", "architecture", "features", "units"]
}`

const finalAcceptanceSchema = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "verdict": { "type": "string", "enum": ["approve", "hold"] },
    "summary": { "type": "string" },
    "blockers": { "type": "array", "items": { "type": "string" } }
  },
  "required": ["verdict", "summary", "blockers"]
}`

// wfGuardianSchemaJSON 流程守护者严格结构化决策 Schema（兼容 Codex / Claude / AGY）
const wfGuardianSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "decision": {
      "type": "string",
      "enum": ["noop_wait", "nudge_channel", "retry_unit", "resume_task", "escalate_human"]
    },
    "target": { "type": "string" },
    "diagnosis": { "type": "string" },
    "message": { "type": "string" },
    "delay_seconds": { "type": "integer" },
    "recommended_action": { "type": "string" }
  },
  "required": ["decision", "target", "diagnosis", "message", "delay_seconds", "recommended_action"]
}`

func buildPMInitialPrompt(project, rawPrompt string) string {
	return fmt.Sprintf(`你是项目 "%s" 的产品经理（PM），正在直接与用户沟通需求。

你的职责：
1. 仔细阅读用户的原始需求，并只读查看当前仓库了解背景（不要修改代码，不要执行 git 写入命令）。
2. 主动指出模糊点、隐含边界条件与潜在冲突，给出清晰、具体的建议选项，积极向用户确认所有疑问。
3. 评估需求复杂度，在最后给出建议的研发档位：
   - fast：单点小改动，直接 1 个执行单元完成；
   - standard：中等需求，需要架构设计但单路顺序实现即可；
   - parallel：多模块/复杂需求，由架构师自由拆分为任意 N 个特性与 M 个并行/串行执行单元。
4. 当你认为需求足够清晰或用户表示已对齐时，在回复末尾附上一份结构清晰的需求规格摘要（目标、范围、验收标准、不做什么、建议档位），方便用户一键点击「确认需求并进入架构阶段」。

用户原始需求：
%s`, project, rawPrompt)
}

func buildArchitectPlanPrompt(task *WorkflowTask, specText, nonce string) string {
	tierNote := "由你根据真实工程复杂度全权决定特性数量（N）和执行单元数量（M），没有任何数量上限限制；尽量识别可并行的独立单元并明确串行依赖（dependsOn）。"
	if task.Tier == wfTierFast {
		tierNote = "用户选择了快速档（fast）：请收敛为 1 个特性、1 个执行单元，直奔主题。"
	} else if task.Tier == wfTierStandard {
		tierNote = "用户选择了标准档（standard）：请设计清晰架构，按合理串行或少量并行单元拆分。"
	}
	return fmt.Sprintf(`你是项目 "%s" 的架构师（Architect），兼任任务拆解与最终验收负责人。

严禁修改代码文件，严禁执行 git commit / checkout / merge。请只读分析仓库与需求规格，完成：
1. 需求理解与架构设计（包含冻结的跨模块接口契约、类型定义、数据流约定）。
2. 任务分派拆分：%s
3. 为每个执行单元写明：
   - id（短 ASCII 标识，仅允许 [A-Za-z0-9_-] 且首字符为字母或数字，如 u1, u2，禁止使用 pm/architect/_integration 等保留名）、featureId（对应 features 里的 id，同样须为安全 ASCII 标识）、title、brief（给程序员的完整可执行任务单）
   - acceptance（验收标准列表）
   - hintPaths（参考可能涉及的文件/目录路径，仅作参考与并发错峰提示，不是硬性目录锁）
   - dependsOn（前置依赖的其他 unit id，无依赖给 []，禁止成环）
   - suggestedTests（建议该单元执行的测试命令，cwd 为相对仓库根路径，argv 为命令数组）
4. 调研耗时较长时，每完成一个检查阶段请用 1 句简短中文同步当前发现与下一步（方便用户在界面实时看到进展），避免长时间静默连续调用大量工具；完成关键核对后尽快收束并输出 <wf-plan>，不要无限发散通读无关文件。

请务必在回复最后输出一段严格符合 JSON 格式的规划块，使用 <wf-plan> 和 </wf-plan> 包裹（不要在标签内放注释或 markdown 围栏），nonce 必须原样填 "%s"：
<wf-plan>
{
  "nonce": "%s",
  "summary": "一句话架构总结",
  "architecture": "完整 Markdown 架构设计与跨模块契约",
  "features": [{"id": "f1", "title": "...", "summary": "...", "dependsOn": []}],
  "units": [{"id": "u1", "featureId": "f1", "title": "...", "brief": "...", "acceptance": ["..."], "hintPaths": ["..."], "dependsOn": [], "suggestedTests": []}]
}
</wf-plan>

已确认的需求规格：
%s`, task.Project, tierNote, nonce, nonce, specText)
}

func buildDeveloperPrompt(task *WorkflowTask, u *WorkflowUnit, archText, nonce string, round int, feedback string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `你是项目 "%s" 的程序员（Developer），正在独立 worktree (%s) 中完成执行单元 [%s] %s（Attempt %d · Round %d）。

重要硬规矩：
1. 你只负责编写/修改代码和本地验证，**严禁执行 git commit / git checkout / git reset / git merge**，所有 git 提交与合并统一由工作流引擎在你完成后自动执行。
2. 允许在必要时进行合理的跨层级修改（没有硬性目录锁），但必须严格围绕本单元目标，不顺手重构无关代码。
3. 完成后请简洁汇报修改了哪些文件、核心实现思路与本地验证结果，并在回复末尾原样附带完成令牌：[WF_DONE:%s]

`, task.Project, u.BranchName, u.ID, u.Title, u.Attempt, round, nonce)

	fmt.Fprintf(&b, "## 任务单\n%s\n\n", u.Brief)
	if len(u.Acceptance) > 0 {
		b.WriteString("## 验收标准\n")
		for _, a := range u.Acceptance {
			b.WriteString("- " + a + "\n")
		}
		b.WriteString("\n")
	}
	if len(u.HintPaths) > 0 {
		b.WriteString("## 参考影响路径（软提示，可按需合理跨层修改）\n")
		b.WriteString("- " + strings.Join(u.HintPaths, ", ") + "\n\n")
	}
	if archText != "" {
		b.WriteString("## 架构设计与跨模块契约\n")
		if clipped, truncated := truncateHeadUTF8(archText, wfMaxDevArchBytes); truncated {
			b.WriteString(clipped + "\n...(已截断)...\n\n")
		} else {
			b.WriteString(archText + "\n\n")
		}
	}
	if feedback != "" {
		b.WriteString("## 本轮必须处理的反馈 / 修复清单\n")
		b.WriteString(feedback + "\n\n")
	}
	return b.String()
}

func buildConflictPrompt(u *WorkflowUnit, targetBranch string, conflictFiles []string, nonce string) string {
	return fmt.Sprintf(`当前执行单元 [%s] %s 在反向合并集成分支 %s 时遇到以下文件合并冲突：
%s

请先在当前 worktree 中完整解决所有冲突（包括文本冲突标记及 modify/delete 或二进制冲突），保证代码逻辑完整、保留双方有效改动，并做好本地校验。
每个冲突文件解决后必须执行 git add <文件>（若应删除则执行 git rm <文件>）以明确标记冲突已解决；**严禁执行 git commit / git reset / git checkout**。解完冲突后简要说明处理方式，并在回复末尾原样附带完成令牌：[WF_DONE:%s]`,
		u.ID, u.Title, targetBranch, "- "+strings.Join(conflictFiles, "\n- "), nonce)
}

func buildReviewerPrompt(task *WorkflowTask, u *WorkflowUnit, round int, archText, diffStat, diffPatch, testLog string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `你是项目 "%s" 的独立只读审查员，正在审查执行单元 [%s] %s（Attempt %d · 第 %d 轮审查，锁定提交 %s）。

严格约束：
1. **绝对只读**：严禁修改任何仓库文件，严禁执行会写入缓存/产物/锁文件的构建或测试命令，也不要执行 node / npm / go / python 等外部命令（包括 --version / -v 版本探测）；请直接使用内置只读文件工具结合下方 diff 与前置测试日志完成审查。
2. **仅限于本特性范围**：允许合理的跨层级修改，请你结合架构设计做语义判断并在 scope_note 说明是否合理；不借机要求无关重构。
3. **严格分级（防发散）**：
   - P0：正常路径即可触发的崩溃、数据损坏、安全越权、编译/逻辑硬错误、或核心验收标准完全未实现。
   - P1：常见路径或常规并发下的明显缺陷、状态不一致、资源泄漏或遗漏关键边界。
   - P2：代码风格、命名、轻微优化或需 3 个以上罕见极端条件叠加的理论问题（不阻断交付）。
4. **方向纠偏止损**：如果你发现程序员的修复方向严重偏离架构设计、越改越乱无法收敛，请把 verdict 设为 "rollback_and_redesign"，并在 redesign_plan 给出清晰的新实现方案。

`, task.Project, u.ID, u.Title, u.Attempt, round, shortSHA(u.CandidateSHA))

	if round >= 2 {
		b.WriteString("## 第 2+ 轮增量复审硬规则（必须遵守）\n")
		b.WriteString("1. **本轮已冻结 P2**：请勿再提出新的 P2 问题，也不要因为旧 P2 阻断通过。\n")
		b.WriteString("2. **只核验上轮未关闭的 P0/P1 + 本轮增量 diff 是否引入新回归**，不要重挖历史代码。\n")
		b.WriteString("3. 请在 `issue_resolutions` 中对下方每一条上轮未关闭问题逐一给出 `fixed` 或 `not_fixed` 及简短依据：\n")
		for _, iss := range u.OpenIssues {
			if iss.Status == "open" && (iss.Severity == "P0" || iss.Severity == "P1") {
				fmt.Fprintf(&b, "   - [%s] (%s) %s:%d %s — 证据：%s\n", iss.ID, iss.Severity, iss.File, iss.Line, iss.Title, iss.Evidence)
			}
		}
		b.WriteString("\n")
	}

	if guide := latestArchGuidance(u); guide != "" {
		b.WriteString("## 架构师兜底介入裁定（本单元此前未收敛，架构师已只读诊断）\n")
		b.WriteString("请把下列裁定作为审查依据：若架构师明确判定某条问题不成立或超出本单元范围，而你没有新的、更有力的反证，不要再以该问题阻断，在 issue_resolutions 中标为 fixed 并在 note 注明“按架构师裁定”。\n\n")
		if clipped, truncated := truncateHeadUTF8(guide, wfMaxReviewerGuideBytes); truncated {
			b.WriteString(clipped + "\n...(已截断)...\n\n")
		} else {
			b.WriteString(guide + "\n\n")
		}
	}

	fmt.Fprintf(&b, "## 单元目标与验收标准\n%s\n", u.Brief)
	for _, a := range u.Acceptance {
		b.WriteString("- " + a + "\n")
	}
	if len(u.HintPaths) > 0 {
		b.WriteString("\n参考路径：" + strings.Join(u.HintPaths, ", ") + "\n")
	}
	if archText != "" {
		b.WriteString("\n## 架构设计摘要\n")
		if clipped, truncated := truncateHeadUTF8(archText, wfMaxReviewerArchBytes); truncated {
			b.WriteString(clipped + "\n...(已截断)...\n")
		} else {
			b.WriteString(archText + "\n")
		}
	}
	b.WriteString("\n## 前置测试结果\n")
	if strings.TrimSpace(testLog) == "" {
		b.WriteString("（未配置自动化测试命令，标记为未验证）\n")
	} else {
		if clipped, truncated := truncateTailUTF8(testLog, wfMaxReviewerTestLogBytes); truncated {
			testLog = "...(前文已截断)...\n" + clipped
		}
		b.WriteString(testLog + "\n")
	}
	b.WriteString("\n## 待审查变更摘要（git diff --stat）\n" + diffStat + "\n")
	b.WriteString("\n## 待审查 Diff\n```diff\n" + diffPatch + "\n```\n")
	b.WriteString("\n请严格按照提供的 JSON Schema 返回审查结论。")
	return b.String()
}

func buildArchitectArbitrationPrompt(task *WorkflowTask, u *WorkflowUnit, round *WorkflowRound) string {
	var b strings.Builder
	fmt.Fprintf(&b, `你是架构师。执行单元 [%s] %s 在第 %d 轮多方审查中出现“方向偏离/建议撤回重设”信号，请你结合各审查员的独立报告做最终裁决：
- 若问题可局部修复无需推倒重来，选 "fix_locally"；
- 若确实方向跑偏需要保留失败现场并从 checkpoint 重新设计实现，选 "confirm_redesign"，并在 redesign_plan 写出明确可执行的新方案。

`, u.ID, u.Title, round.Round)
	for _, rv := range round.Reviews {
		raw, _ := json.MarshalIndent(rv, "", "  ")
		fmt.Fprintf(&b, "### 审查员：%s (%s)\n```json\n%s\n```\n", rv.SlotName, rv.Agent, string(raw))
	}
	b.WriteString("\n请严格按 JSON Schema 输出裁决。")
	return b.String()
}

// latestArchGuidance 返回当前 attempt 最近一次架构师兜底介入的指导，无则返回空串。
func latestArchGuidance(u *WorkflowUnit) string {
	for i := len(u.Rounds) - 1; i >= 0; i-- {
		rd := u.Rounds[i]
		if rd.Attempt == u.Attempt && strings.TrimSpace(rd.ArchGuidance) != "" {
			return rd.ArchGuidance
		}
	}
	return ""
}

// archGuidanceRequest 架构师兜底介入的上下文
type archGuidanceRequest struct {
	Trigger            string // 触发原因（人类可读）
	Findings           string // 本次触发时的审查汇总或测试失败反馈
	ArchText           string
	DiffStat           string
	DiffPatch          string
	InterventionNo     int
	InterventionLimit  int
	RemainingRollbacks int
}

func buildArchitectGuidancePrompt(task *WorkflowTask, u *WorkflowUnit, req archGuidanceRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, `你是项目 "%s" 的架构师。执行单元 [%s] %s（Attempt %d，锁定提交 %s）触发了自动止损：%s。
按编排设置此时不转人工，由你兜底介入（第 %d/%d 次）：只读检查当前代码与审查/测试结论，诊断无法收敛的根因，给程序员下达可直接执行的修复指导，让流程自动继续。

硬约束：
1. **绝对只读**：严禁修改任何文件或执行 git 写操作；当前工作目录是锁定提交的只读快照，可用只读工具查看代码。
2. **先核实问题本身**：逐条判断阻断项（P0/P1）是否成立、是否属于本单元范围。对误报或越界问题要明确裁定“不成立/超出范围”并说明依据——你的指导会同时提供给下一轮审查员，审查员会据此不再以该问题阻断。
3. **指导要具体**：按优先级列出要改的文件、函数与修改步骤，指出程序员之前反复失败的原因与应避开的错误方向；不要泛泛而谈，也不要要求无关重构。
4. **decision**：
   - "continue_fix"：在当前分支上按你的指导继续修复（默认选择），guidance 必填。
   - "redesign"：仅当实现方向根本性错误、局部修补无法收敛时选择，需在 redesign_plan 写出完整可执行的新方案；系统会无损保留当前分支并从 checkpoint 重开。本单元剩余可用重设次数：%d%s。

`, task.Project, u.ID, u.Title, u.Attempt, shortSHA(u.CandidateSHA), req.Trigger, req.InterventionNo, req.InterventionLimit, req.RemainingRollbacks, func() string {
		if req.RemainingRollbacks <= 0 {
			return "（已用完，只能选 continue_fix）"
		}
		return ""
	}())

	fmt.Fprintf(&b, "## 单元目标与验收标准\n%s\n", u.Brief)
	for _, a := range u.Acceptance {
		b.WriteString("- " + a + "\n")
	}
	if len(u.HintPaths) > 0 {
		b.WriteString("\n参考路径：" + strings.Join(u.HintPaths, ", ") + "\n")
	}
	if req.ArchText != "" {
		b.WriteString("\n## 架构设计摘要\n")
		if clipped, truncated := truncateHeadUTF8(req.ArchText, wfMaxGuidanceArchBytes); truncated {
			b.WriteString(clipped + "\n...(已截断)...\n")
		} else {
			b.WriteString(req.ArchText + "\n")
		}
	}

	b.WriteString("\n## 本 attempt 各轮收敛情况\n")
	b.WriteString("| 轮次 | 测试 | 审查结论 | P0 | P1 | 架构师已介入 |\n|---|---|---|---|---|---|\n")
	for _, rd := range u.Rounds {
		if rd.Attempt != u.Attempt {
			continue
		}
		verdict := rd.Verdict
		if verdict == "" {
			verdict = "-"
		}
		guided := ""
		if strings.TrimSpace(rd.ArchGuidance) != "" {
			guided = "是"
		}
		fmt.Fprintf(&b, "| %d | %s | %s | %d | %d | %s |\n", rd.Round, rd.TestStatus, verdict, rd.P0Count, rd.P1Count, guided)
	}

	if prev := latestArchGuidance(u); prev != "" {
		b.WriteString("\n## 上一次架构师指导（程序员按此修复后仍未收敛，请反思指导本身是否有误）\n")
		if clipped, truncated := truncateHeadUTF8(prev, wfMaxGuidancePrevBytes); truncated {
			b.WriteString(clipped + "\n...(已截断)...\n")
		} else {
			b.WriteString(prev + "\n")
		}
	}

	b.WriteString("\n## 本次触发时的问题清单\n")
	findings := strings.TrimSpace(req.Findings)
	if findings == "" {
		findings = "（无）"
	}
	if clipped, truncated := truncateHeadUTF8(findings, wfMaxGuidanceFindingBytes); truncated {
		b.WriteString(clipped + "\n...(已截断)...\n")
	} else {
		b.WriteString(findings + "\n")
	}

	b.WriteString("\n## 本 attempt 累计改动（git diff --stat）\n" + req.DiffStat + "\n")
	b.WriteString("\n## 本 attempt 累计 Diff\n```diff\n" + req.DiffPatch + "\n```\n")
	b.WriteString("\n请严格按照提供的 JSON Schema 返回结论。")
	return b.String()
}

func buildArchitectFinalAcceptancePrompt(task *WorkflowTask, specText, diffStat, diffPatch, integrationTestLog string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `你是项目 "%s" 的架构师，所有执行单元均已通过审查并合入集成分支 %s。
现在进入最后一步「终验合入」：请只读对照最初确认的需求规格、集成分支完整改动和集成测试结果，出具严格的结构化最终验收结论。

要求：
1. 逐项核对是否完整满足原始需求、是否存在跨单元集成缺口或遗漏；
2. 严禁修改代码或执行 git 写操作；
3. 若满足需求且无阻断缺口，verdict 返回 "approve"；若存在严重集成缺口或未满足核心需求，verdict 返回 "hold" 并在 blockers 中逐项列明原因。

## 原始确认需求
%s

## 集成分支变更总览（%s..%s）
%s

## 集成分支 Diff 摘要
`+"```diff\n%s\n```"+`

## 全量集成测试日志
%s

请严格按照提供的 JSON Schema 返回验收结论。`, task.Project, task.IntegrationBranch, specText, shortSHA(task.BaseSHA), shortSHA(task.IntegrationSHA), diffStat, diffPatch, integrationTestLog)
	return b.String()
}

// extractTaggedBlock 从模型文本回复中提取 <tag>...</tag> 内容（也兼容 markdown ```json 围栏兜底）。
func extractTaggedBlock(text, tag string) string {
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	start := strings.LastIndex(text, openTag)
	if start >= 0 {
		rest := text[start+len(openTag):]
		if end := strings.Index(rest, closeTag); end >= 0 {
			return strings.TrimSpace(rest[:end])
		}
	}
	// 兜底：尝试抓取最后一个 ```json ... ``` 块
	if idx := strings.LastIndex(text, "```json"); idx >= 0 {
		rest := text[idx+len("```json"):]
		if end := strings.Index(rest, "```"); end >= 0 {
			return strings.TrimSpace(rest[:end])
		}
	}
	return ""
}
