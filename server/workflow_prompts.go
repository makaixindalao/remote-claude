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
	wfMaxPMReviewSpecBytes    = 48 << 10
	wfMaxPMReviewDiffBytes    = 96 << 10
	wfMaxDeltaArchBytes       = 48 << 10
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

// validPromptUTF8 把非法 UTF-8 字节换成替换符，保证送进各 CLI 的提示词一定可读
func validPromptUTF8(s string) string {
	return strings.ToValidUTF8(s, "\uFFFD")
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

// wfPMReviewSchemaJSON 产品经理只读需求复审严格结构化输出 Schema（兼容 Codex / Claude / AGY）
const wfPMReviewSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "verdict": {
      "type": "string",
      "enum": ["approve", "minor_fix", "major_replan"]
    },
    "summary": { "type": "string" },
    "gap_resolutions": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "gapId": { "type": "string" },
          "status": { "type": "string", "enum": ["fixed", "not_fixed"] },
          "note": { "type": "string" }
        },
        "required": ["gapId", "status", "note"]
      }
    },
    "gaps": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "severity": { "type": "string", "enum": ["blocking", "note"] },
          "title": { "type": "string" },
          "spec_ref": { "type": "string" },
          "evidence": { "type": "string" },
          "fix_hint": { "type": "string" }
        },
        "required": ["severity", "title", "spec_ref", "evidence", "fix_hint"]
      }
    },
    "fix_brief": { "type": "string" },
    "fix_acceptance": {
      "type": "array",
      "items": { "type": "string" }
    },
    "replan_brief": { "type": "string" }
  },
  "required": ["verdict", "summary", "gap_resolutions", "gaps", "fix_brief", "fix_acceptance", "replan_brief"]
}`

// wfDeltaPlanSchemaJSON 架构师增量补差规划严格结构化输出 Schema（基于当前集成分支追加新特性/单元）
const wfDeltaPlanSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "summary": { "type": "string" },
    "architecture_delta": { "type": "string" },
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
  "required": ["summary", "architecture_delta", "features", "units"]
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

const pmContinuePrompt = "刚才你这一轮因服务重启或任务暂停被中断。请基于已经读过的内容继续，不用从头重查，完成需求梳理，并给出需要用户确认的问题和规格摘要。"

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

// planSchemaHint 规划块的紧凑格式模板，用于续接与纠偏时防止新会话缺 Schema
func planSchemaHint(nonce string) string {
	return fmt.Sprintf(`<wf-plan>
{
  "nonce": "%s",
  "summary": "一句话架构总结",
  "architecture": "完整 Markdown 架构设计与跨模块契约",
  "features": [{"id": "f1", "title": "...", "summary": "...", "dependsOn": []}],
  "units": [{"id": "u1", "featureId": "f1", "title": "...", "brief": "...", "acceptance": ["..."], "hintPaths": ["..."], "dependsOn": [], "suggestedTests": [{"name": "...", "cwd": ".", "argv": ["..."], "timeoutSeconds": 300}]}]
}
</wf-plan>`, nonce)
}

func buildPlanFixPrompt(parseErr error, nonce string) string {
	return fmt.Sprintf("你上一条输出的 <wf-plan> JSON 校验未通过：%v。请仅修正格式并重新输出完整的 <wf-plan>...</wf-plan>，nonce 必须为 %q，确保所有 ID 均为合法 ASCII（[A-Za-z0-9_-]）且无缺失依赖与循环依赖。\n\n要求格式：\n%s", parseErr, nonce, planSchemaHint(nonce))
}

// buildPlanDiscussionNote 待审批期间附在用户消息后的说明：答疑不必重发几十 KB 的规划块，要改方案则必须给出完整新块供系统替换。
func buildPlanDiscussionNote(nonce string) string {
	return fmt.Sprintf(`

（系统说明：当前方案正在等待用户审批。本轮只是答疑、方案不需要改动时，直接回答即可，不要重复输出规划块；若结论需要改动方案，请在回复最后输出改好的完整 <wf-plan>...</wf-plan>，格式同前，nonce 仍为 "%s"，系统会用它替换待审批方案，再由用户批准。）`, nonce)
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
1. **绝对只读**：严禁修改任何仓库文件，严禁执行会写入缓存/产物/锁文件的构建或测试命令，也不要执行 node / npm / go / python 等外部命令（包括 --version / -v 版本探测）；请直接使用内置只读文件工具结合下方 diff 与前置测试日志完成审查。确需用 shell 查看（ls / cat / grep / git log / git show / git diff 等）时，每次只执行一条简单命令：不要用 &&、||、;、管道、循环、子 shell、重定向或多行脚本把多条拼在一起，也不要在 git 后加 --no-optional-locks 等全局参数——无头审查无法弹窗授权，这类命令会被直接拒绝并大幅拖慢审查。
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
	return buildArchitectFinalAcceptancePromptWithPM(task, specText, diffStat, diffPatch, integrationTestLog, false)
}

func buildArchitectFinalAcceptancePromptWithPM(task *WorkflowTask, specText, diffStat, diffPatch, integrationTestLog string, pmReviewActive bool) string {
	var b strings.Builder
	scopeLine := "1. 逐项核对是否完整满足原始需求、是否存在跨单元集成缺口或遗漏；"
	if pmReviewActive {
		scopeLine = "1. 产品经理正在并行对照冻结需求规格做逐条需求复审，请你重点把关**技术与集成层**：跨单元契约一致性、模块衔接、并发/状态机完整性、以及全量集成测试与构建健康度（同时如发现明显核心功能缺口也一并指出）；"
	}
	fmt.Fprintf(&b, `你是项目 "%s" 的架构师，所有执行单元均已通过审查并合入集成分支 %s。
现在进入最后一步「终验合入」：请只读对照最初确认的需求规格、集成分支完整改动和集成测试结果，出具严格的结构化最终验收结论。

要求：
%s
2. 严禁修改代码或执行 git 写操作；
3. 若满足技术集成验收且无阻断缺口，verdict 返回 "approve"；若存在严重集成缺口、跨单元冲突或未满足核心约束，verdict 返回 "hold" 并在 blockers 中逐项列明原因。

## 原始确认需求
%s

## 集成分支变更总览（%s..%s）
%s

## 集成分支 Diff 摘要
`+"```diff\n%s\n```"+`

## 全量集成测试日志
%s

请严格按照提供的 JSON Schema 返回验收结论。`, task.Project, task.IntegrationBranch, scopeLine, specText, shortSHA(task.BaseSHA), shortSHA(task.IntegrationSHA), diffStat, diffPatch, integrationTestLog)
	return b.String()
}

type pmReviewPromptInput struct {
	Round              int
	MaxRemediations    int
	RemediationsUsed   int
	LockedIntSHA       string
	SpecText           string
	DiffStat           string
	DiffPatch          string
	DeltaDiffStat      string
	DeltaDiffPatch     string
	IntegrationTestLog string
}

func buildPMRequirementsReviewPrompt(task *WorkflowTask, in pmReviewPromptInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, `你是项目 "%s" 的产品经理（PM），正在执行开发完成后的「产品需求复审」（第 %d 轮复审，锁定集成分支 %s 提交 %s）。
当前工作目录是集成分支锁定提交的只读快照，你可以直接使用内置只读工具（Read / Grep / Glob）查证任意源码文件。

严格硬约束：
1. **绝对只读**：严禁修改任何仓库文件，严禁执行写入、构建、测试或 git 写命令。
2. **严格以冻结需求规格为准（严禁需求蔓延）**：只核对下方已确认需求规格（01-spec.md）与用户原始需求中**明确承诺交付**的功能点、交互路径和验收标准。严禁借复审之名新增原规格之外的新功能，也不要因主观美化/锦上添花/代码风格打回（非阻断建议最多记为 severity="note"，不得阻断合入）。
3. **先查证再判缺失（防截断误判）**：下方 Diff 可能因体积被截断；**判定任何功能“缺失”或“实现错误”前，必须用只读工具读取实际源码文件核实**，并在每条 blocking 缺口的 evidence 字段写明查证到的具体文件路径与现状事实。
4. **严格判定 verdict 分流**：
   - "approve"：冻结需求规格中的所有核心功能与验收标准均已实现（允许存在非阻断 note，但 blocking 缺口必须为 0）。
   - "minor_fix"（小任务缺失，直接派程序员快修）：存在 1~数个局部需求缺失或细节偏差，**满足全部条件**：可在单个执行单元内闭环、不改跨模块数据模型/接口契约、不新增外部依赖、无需架构重新拆解。必须在 fix_brief 给出清晰具体的补齐任务单，并在 fix_acceptance 列出可核验的验收条目。
   - "major_replan"（大需求缺失，走架构师增量拆解）：存在大块核心功能未开发、多模块联动缺失、需要调整数据结构/跨模块接口契约，或需要拆分为多个执行单元并行/串行落地。必须在 replan_brief 概括核心缺失范围供架构师增量规划。

`, task.Project, in.Round, task.IntegrationBranch, shortSHA(in.LockedIntSHA))

	if in.Round >= 2 {
		b.WriteString("## 第 2+ 轮增量复审硬规则（必须遵守）\n")
		b.WriteString("1. **已冻结非阻断 note**：请勿再提出新的 note，也不要因旧 note 阻断通过。\n")
		b.WriteString("2. **只核验上轮未关闭的 blocking 缺口是否已闭环 + 本轮补差改动是否破坏已有验收项**，严禁漫无目的重挖新需求或扩大范围。\n")
		b.WriteString("3. 请在 `gap_resolutions` 中对下方每一条上轮未关闭的阻断缺口逐一给出 `fixed` 或 `not_fixed` 及查证依据：\n")
		hasOpen := false
		for _, g := range task.PMOpenGaps {
			if g.Status == "open" && g.Severity == "blocking" {
				hasOpen = true
				fmt.Fprintf(&b, "   - [%s] %s（规格：%s）— 上轮证据：%s\n", g.ID, g.Title, firstNonEmptyPrompt(g.SpecRef, "原始需求"), g.Evidence)
			}
		}
		if !hasOpen {
			b.WriteString("   （上轮无未关闭阻断缺口）\n")
		}
		b.WriteString("\n")
	}

	b.WriteString("## 已确认需求规格（01-spec.md，本次复审唯一真值源）\n")
	specText := strings.TrimSpace(in.SpecText)
	if clipped, truncated := truncateHeadUTF8(specText, wfMaxPMReviewSpecBytes); truncated {
		b.WriteString(clipped + "\n...(已截断)...\n\n")
	} else {
		b.WriteString(specText + "\n\n")
	}

	if raw := strings.TrimSpace(task.RawPrompt); raw != "" && raw != specText {
		b.WriteString("## 用户原始需求（背景参考）\n")
		if clipped, truncated := truncateHeadUTF8(raw, 8<<10); truncated {
			b.WriteString(clipped + "\n...(已截断)...\n\n")
		} else {
			b.WriteString(raw + "\n\n")
		}
	}

	b.WriteString("## 已完成合入的执行单元清单\n")
	for _, u := range task.Units {
		tag := ""
		if u.Source == "pm_minor_fix" {
			tag = fmt.Sprintf(" [第%d轮复审快修]", u.PMReviewRound)
		} else if u.Source == "pm_major_replan" {
			tag = fmt.Sprintf(" [第%d轮复审增量]", u.PMReviewRound)
		} else if u.Source == "arch_hold_replan" {
			tag = fmt.Sprintf(" [第%d轮终验补差]", u.PMReviewRound)
		}
		fmt.Fprintf(&b, "- [%s] %s%s（状态：%s）\n", u.ID, u.Title, tag, u.Status)
	}
	b.WriteString("\n")

	if strings.TrimSpace(in.DeltaDiffStat) != "" {
		b.WriteString("## 本轮补差新增变更（相对上轮复审提交）\n" + in.DeltaDiffStat + "\n")
		if strings.TrimSpace(in.DeltaDiffPatch) != "" {
			b.WriteString("```diff\n" + in.DeltaDiffPatch + "\n```\n\n")
		}
	}

	b.WriteString(fmt.Sprintf("## 集成分支累计变更总览（%s..%s）\n%s\n", shortSHA(task.BaseSHA), shortSHA(in.LockedIntSHA), in.DiffStat))
	if strings.TrimSpace(in.DiffPatch) != "" {
		b.WriteString("\n## 集成分支 Diff 摘要\n```diff\n" + in.DiffPatch + "\n```\n")
	}

	b.WriteString("\n## 全量集成测试结果\n")
	testLog := strings.TrimSpace(in.IntegrationTestLog)
	if testLog == "" {
		b.WriteString("（未配置自动化测试命令）\n")
	} else {
		if clipped, truncated := truncateTailUTF8(testLog, wfMaxReviewerTestLogBytes); truncated {
			testLog = "...(前文已截断)...\n" + clipped
		}
		b.WriteString(testLog + "\n")
	}
	b.WriteString("\n请严格按照提供的 JSON Schema 返回产品需求复审结论。")
	return b.String()
}

type deltaPlanPromptInput struct {
	Round            int
	LockedIntSHA     string
	SpecText         string
	ArchText         string
	DiffStat         string
	PMSummary        string
	ReplanBrief      string
	OpenGaps         []WorkflowPMGap
	ArchSummary      string
	ArchBlockers     []string
	HumanNote        string
	ValidationErr    string
	ExistingFeatIDs  []string
	ExistingUnitIDs  []string
	SuggestedFeatID  string
	SuggestedUnitPre string
}

func buildArchitectDeltaPlanPrompt(task *WorkflowTask, in deltaPlanPromptInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, `你是项目 "%s" 的架构师（Architect）。
当前任务的所有既有执行单元均已合入集成分支 %s（锁定提交 %s），但在第 %d 轮需求复审/集成验收中发现需要架构级补齐的重大缺失。
现在请你基于**当前集成分支的真实代码**（你所在的工作目录正是 %s 的锁定快照）执行「增量补差规划」：仅拆解补齐缺失所需的增量执行单元，不要重复实现已完成的功能。

严格硬约束：
1. **绝对只读**：严禁修改任何代码文件或执行 git 写命令。
2. **仅增量追加**：不要覆盖或重做已完成单元；新单元将自动从集成分支 %s 最新头拉取 worktree 并反向合入。
3. **ID 严禁碰撞**：
   - 所有新特性 ID 与新单元 ID 仅允许 [A-Za-z0-9_-]（首字符为字母或数字，长度<=32，禁止使用 pm/architect/guardian/_integration/snapshots/system 等保留名）。
   - **严禁复用**已有特性 ID（%s）或已有单元 ID（%s）。
   - 建议新增特性使用 %q（也可复用已有特性 ID），新增单元建议使用前缀 %q（如 %s1, %s2）。
4. **控制拆分粒度**：按真实缺失拆分最少必要的清晰单元，明确 dependsOn（可指向同批新单元或已有单元，严禁成环），为每个单元提供完整可执行 brief、acceptance 与 hintPaths。

`, task.Project, task.IntegrationBranch, shortSHA(in.LockedIntSHA), in.Round, shortSHA(in.LockedIntSHA), task.IntegrationBranch,
		strings.Join(in.ExistingFeatIDs, ", "), strings.Join(in.ExistingUnitIDs, ", "),
		in.SuggestedFeatID, in.SuggestedUnitPre, in.SuggestedUnitPre, in.SuggestedUnitPre)

	if strings.TrimSpace(in.ValidationErr) != "" {
		fmt.Fprintf(&b, "## 上一次增量计划校验未通过（请务必修正）\n%s\n\n", in.ValidationErr)
	}

	b.WriteString("## 需要补齐的缺失清单（本次增量规划的核心目标）\n")
	if strings.TrimSpace(in.PMSummary) != "" {
		b.WriteString("PM 复审总结：" + strings.TrimSpace(in.PMSummary) + "\n\n")
	}
	if strings.TrimSpace(in.ReplanBrief) != "" {
		b.WriteString("### PM 重规划说明\n" + strings.TrimSpace(in.ReplanBrief) + "\n\n")
	}
	if len(in.OpenGaps) > 0 {
		b.WriteString("### 未关闭阻断缺口\n")
		for _, g := range in.OpenGaps {
			if g.Status == "open" && g.Severity == "blocking" {
				fmt.Fprintf(&b, "- [%s] %s（规格：%s）\n  - 现状证据：%s\n", g.ID, g.Title, firstNonEmptyPrompt(g.SpecRef, "原始需求"), g.Evidence)
				if strings.TrimSpace(g.FixHint) != "" {
					fmt.Fprintf(&b, "  - 建议方向：%s\n", g.FixHint)
				}
			}
		}
		b.WriteString("\n")
	}
	if strings.TrimSpace(in.ArchSummary) != "" {
		b.WriteString("### 架构终验暂缓结论\n" + strings.TrimSpace(in.ArchSummary) + "\n\n")
	}
	if len(in.ArchBlockers) > 0 {
		b.WriteString("### 架构终验技术阻断项\n")
		for _, blk := range in.ArchBlockers {
			b.WriteString("- " + blk + "\n")
		}
		b.WriteString("\n")
	}
	if strings.TrimSpace(in.HumanNote) != "" {
		b.WriteString("### 用户补充指示\n" + strings.TrimSpace(in.HumanNote) + "\n\n")
	}

	b.WriteString("## 原始确认需求规格（01-spec.md）\n")
	spec := strings.TrimSpace(in.SpecText)
	if clipped, truncated := truncateHeadUTF8(spec, wfMaxPMReviewSpecBytes); truncated {
		b.WriteString(clipped + "\n...(已截断)...\n\n")
	} else {
		b.WriteString(spec + "\n\n")
	}

	if strings.TrimSpace(in.ArchText) != "" {
		b.WriteString("## 已有架构设计摘要\n")
		if clipped, truncated := truncateHeadUTF8(in.ArchText, wfMaxDeltaArchBytes); truncated {
			b.WriteString(clipped + "\n...(已截断)...\n\n")
		} else {
			b.WriteString(in.ArchText + "\n\n")
		}
	}

	b.WriteString("## 已完成合入的既有单元\n")
	for _, u := range task.Units {
		fmt.Fprintf(&b, "- [%s] (%s) %s\n", u.ID, u.FeatureID, u.Title)
	}
	b.WriteString("\n## 当前集成分支变更总览\n" + in.DiffStat + "\n")
	b.WriteString("\n请严格按照提供的 JSON Schema 返回增量补差规划。")
	return b.String()
}

func firstNonEmptyPrompt(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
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
