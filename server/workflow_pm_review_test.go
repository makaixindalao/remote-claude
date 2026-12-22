package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkflowPMReview_ValidatorsAndAggregation(t *testing.T) {
	// 1. approve 不得夹带 blocking 缺口
	var d1 PMReviewResultDoc
	d1.Verdict = "approve"
	d1.Gaps = append(d1.Gaps, struct {
		Severity string `json:"severity"`
		Title    string `json:"title"`
		SpecRef  string `json:"spec_ref"`
		Evidence string `json:"evidence"`
		FixHint  string `json:"fix_hint"`
	}{Severity: "blocking", Title: "缺导出按钮", Evidence: "ui/index.tsx 未见导出按钮"})
	if err := validatePMReviewDoc(&d1, nil, 1); err == nil {
		t.Fatal("expected approve with blocking gap to fail validation")
	}

	// 2. blocking 缺口必须给出只读查证依据 evidence
	var d2 PMReviewResultDoc
	d2.Verdict = "minor_fix"
	d2.Gaps = append(d2.Gaps, struct {
		Severity string `json:"severity"`
		Title    string `json:"title"`
		SpecRef  string `json:"spec_ref"`
		Evidence string `json:"evidence"`
		FixHint  string `json:"fix_hint"`
	}{Severity: "blocking", Title: "缺导出按钮", Evidence: ""})
	if err := validatePMReviewDoc(&d2, nil, 1); err == nil {
		t.Fatal("expected blocking gap without evidence to fail validation")
	}

	// 3. minor_fix 仅含 note（无 blocking）必须拒绝
	var d3 PMReviewResultDoc
	d3.Verdict = "minor_fix"
	d3.Gaps = append(d3.Gaps, struct {
		Severity string `json:"severity"`
		Title    string `json:"title"`
		SpecRef  string `json:"spec_ref"`
		Evidence string `json:"evidence"`
		FixHint  string `json:"fix_hint"`
	}{Severity: "note", Title: "文案可以更优雅", Evidence: "ui/index.tsx"})
	if err := validatePMReviewDoc(&d3, nil, 1); err == nil {
		t.Fatal("expected minor_fix with only note gap to fail validation")
	}

	// 4. 第 2 轮 approve 但未在 gap_resolutions 关闭上轮 blocking 缺口必须拒绝
	var d4 PMReviewResultDoc
	d4.Verdict = "approve"
	d4.Gaps = make([]struct {
		Severity string `json:"severity"`
		Title    string `json:"title"`
		SpecRef  string `json:"spec_ref"`
		Evidence string `json:"evidence"`
		FixHint  string `json:"fix_hint"`
	}, 0)
	if err := validatePMReviewDoc(&d4, map[string]bool{"GAP-001": true}, 2); err == nil {
		t.Fatal("expected round 2 approve without resolving prior blocking gap to fail")
	}
	d4.GapResolutions = []PMGapResolution{{GapID: "GAP-001", Status: "fixed", Note: "已补齐"}}
	if err := validatePMReviewDoc(&d4, map[string]bool{"GAP-001": true}, 2); err != nil {
		t.Fatalf("expected round 2 approve with fixed resolution to pass, got %v", err)
	}

	// 5. aggregatePMReviewGaps：不同中文缺口绝不可因单字重合误合并；note 绝不污染 blocking；第 2 轮不误复活已 fixed 项
	var multiChinese PMReviewResultDoc
	multiChinese.Verdict = "minor_fix"
	multiChinese.Gaps = []struct {
		Severity string `json:"severity"`
		Title    string `json:"title"`
		SpecRef  string `json:"spec_ref"`
		Evidence string `json:"evidence"`
		FixHint  string `json:"fix_hint"`
	}{
		{Severity: "blocking", Title: "缺少导出按钮", SpecRef: "S1", Evidence: "ui/toolbar.tsx 无导出按钮", FixHint: "加导出按钮"},
		{Severity: "blocking", Title: "缺少删除确认", SpecRef: "S2", Evidence: "ui/list.tsx 直接删除未二次确认", FixHint: "加确认弹窗"},
		{Severity: "note", Title: "导出按钮文案可润色", SpecRef: "S1", Evidence: "文案偏技术", FixHint: "可选"},
	}
	mergedR1, blk1, note1 := aggregatePMReviewGaps(nil, &multiChinese, 1)
	if blk1 != 2 || note1 != 1 || len(mergedR1) != 3 {
		t.Fatalf("expected 2 distinct Chinese blocking + 1 note, got blk=%d note=%d len=%d (%+v)", blk1, note1, len(mergedR1), mergedR1)
	}
	if mergedR1[0].Evidence != "ui/toolbar.tsx 无导出按钮" || mergedR1[1].Evidence != "ui/list.tsx 直接删除未二次确认" {
		t.Fatalf("expected distinct evidence preserved without clobbering, got %+v", mergedR1)
	}

	// 5b. 同一 gapId 重复出现（如同时 fixed 与 not_fixed）必须被 validatePMReviewDoc 拒绝
	var dupRes PMReviewResultDoc
	dupRes.Verdict = "minor_fix"
	dupRes.Gaps = make([]struct {
		Severity string `json:"severity"`
		Title    string `json:"title"`
		SpecRef  string `json:"spec_ref"`
		Evidence string `json:"evidence"`
		FixHint  string `json:"fix_hint"`
	}, 0)
	dupRes.GapResolutions = []PMGapResolution{
		{GapID: "GAP-001", Status: "fixed", Note: "部分修复"},
		{GapID: "GAP-001", Status: "not_fixed", Note: "仍有遗漏"},
	}
	if err := validatePMReviewDoc(&dupRes, map[string]bool{"GAP-001": true}, 2); err == nil {
		t.Fatal("expected duplicate gapId resolutions to be rejected")
	}

	// 5c. 第 2 轮关闭 GAP-001 后，即使新报同含「缺」「少」的中文阻断缺口也绝不复活已 fixed 项，并冻结旧 note
	var r2New PMReviewResultDoc
	r2New.Verdict = "minor_fix"
	r2New.GapResolutions = []PMGapResolution{
		{GapID: "GAP-001", Status: "fixed", Note: "导出按钮已补齐"},
		{GapID: "GAP-002", Status: "fixed", Note: "确认弹窗已补齐"},
	}
	r2New.Gaps = []struct {
		Severity string `json:"severity"`
		Title    string `json:"title"`
		SpecRef  string `json:"spec_ref"`
		Evidence string `json:"evidence"`
		FixHint  string `json:"fix_hint"`
	}{
		{Severity: "blocking", Title: "缺少导出失败提示", SpecRef: "S1", Evidence: "catch 分支吞掉错误", FixHint: "toast 提示"},
	}
	mergedR2, blk2, note2 := aggregatePMReviewGaps(mergedR1, &r2New, 2)
	if blk2 != 1 || note2 != 1 || len(mergedR2) != 4 {
		t.Fatalf("expected 1 new blocking + 1 frozen note + 2 fixed = 4 total, got blk=%d note=%d len=%d (%+v)", blk2, note2, len(mergedR2), mergedR2)
	}
	if mergedR2[0].Status != "fixed" || mergedR2[1].Status != "fixed" || mergedR2[2].Status != "frozen_note" || mergedR2[3].Status != "open" || mergedR2[3].ID != "GAP-004" {
		t.Fatalf("unexpected R2 gap lifecycle states: %+v", mergedR2)
	}

	// 6. validateDeltaPlanDAG：碰撞已有单元 ID 与环依赖均必须拦截
	existingFeats := []*WorkflowFeature{{ID: "f1", Title: "F1"}}
	existingUnits := []*WorkflowUnit{{ID: "u1", FeatureID: "f1", Title: "U1"}}
	var badCollide DeltaPlanDoc
	badCollide.Units = append(badCollide.Units, struct {
		ID             string        `json:"id"`
		FeatureID      string        `json:"featureId"`
		Title          string        `json:"title"`
		Brief          string        `json:"brief"`
		Acceptance     []string      `json:"acceptance,omitempty"`
		HintPaths      []string      `json:"hintPaths,omitempty"`
		DependsOn      []string      `json:"dependsOn,omitempty"`
		SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
	}{ID: "U1", FeatureID: "f1", Title: "dup", Brief: "b"})
	if err := validateDeltaPlanDAG(existingFeats, existingUnits, &badCollide, "gap-r1"); err == nil {
		t.Fatal("expected case-insensitive colliding unit ID to be rejected")
	}
	var badCycle DeltaPlanDoc
	badCycle.Units = append(badCycle.Units,
		struct {
			ID             string        `json:"id"`
			FeatureID      string        `json:"featureId"`
			Title          string        `json:"title"`
			Brief          string        `json:"brief"`
			Acceptance     []string      `json:"acceptance,omitempty"`
			HintPaths      []string      `json:"hintPaths,omitempty"`
			DependsOn      []string      `json:"dependsOn,omitempty"`
			SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
		}{ID: "gap1-a", FeatureID: "gap-r1", Title: "A", Brief: "a", DependsOn: []string{"gap1-b"}},
		struct {
			ID             string        `json:"id"`
			FeatureID      string        `json:"featureId"`
			Title          string        `json:"title"`
			Brief          string        `json:"brief"`
			Acceptance     []string      `json:"acceptance,omitempty"`
			HintPaths      []string      `json:"hintPaths,omitempty"`
			DependsOn      []string      `json:"dependsOn,omitempty"`
			SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
		}{ID: "gap1-b", FeatureID: "gap-r1", Title: "B", Brief: "b", DependsOn: []string{"gap1-a"}},
	)
	if err := validateDeltaPlanDAG(existingFeats, existingUnits, &badCycle, "gap-r1"); err == nil {
		t.Fatal("expected cyclic delta DAG to be rejected")
	}

	var goodDelta DeltaPlanDoc
	goodDelta.Units = append(goodDelta.Units,
		struct {
			ID             string        `json:"id"`
			FeatureID      string        `json:"featureId"`
			Title          string        `json:"title"`
			Brief          string        `json:"brief"`
			Acceptance     []string      `json:"acceptance,omitempty"`
			HintPaths      []string      `json:"hintPaths,omitempty"`
			DependsOn      []string      `json:"dependsOn,omitempty"`
			SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
		}{ID: "gap1-u1", FeatureID: "gap-r1", Title: "补齐后端", Brief: "impl api", DependsOn: []string{"u1"}},
		struct {
			ID             string        `json:"id"`
			FeatureID      string        `json:"featureId"`
			Title          string        `json:"title"`
			Brief          string        `json:"brief"`
			Acceptance     []string      `json:"acceptance,omitempty"`
			HintPaths      []string      `json:"hintPaths,omitempty"`
			DependsOn      []string      `json:"dependsOn,omitempty"`
			SuggestedTests []CommandStep `json:"suggestedTests,omitempty"`
		}{ID: "gap1-u2", FeatureID: "gap-r1", Title: "补齐前端", Brief: "impl ui", DependsOn: []string{"gap1-u1"}},
	)
	if err := validateDeltaPlanDAG(existingFeats, existingUnits, &goodDelta, "gap-r1"); err != nil {
		t.Fatalf("expected valid delta DAG to pass, got %v", err)
	}
}

func TestWorkflowPMReview_MinorFixLoopAndMaxConcurrent1NoDeadlock(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()

	var pmCalls atomic.Int32
	var archAcceptCalls atomic.Int32
	var sawDeltaPrompt atomic.Bool

	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role + "-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{Text: "需求规格：实现主功能 main_feat.txt 与辅助功能 helper_feat.txt"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"核心功能","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"实现主功能","brief":"write main_feat.txt","acceptance":["main_feat.txt exists"],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					case wfRoleDeveloper:
						if opts.UnitID == "u1" {
							_ = os.WriteFile(filepath.Join(opts.WorkDir, "main_feat.txt"), []byte("main ok\n"), 0o644)
						} else {
							// 补差单元必须基于集成分支最新提交拉起，应已包含 u1 的产物
							if _, err := os.Stat(filepath.Join(opts.WorkDir, "main_feat.txt")); err != nil {
								return StreamTurnResult{IsError: true, Error: "patch unit missing u1 file: " + err.Error()}, nil
							}
							_ = os.WriteFile(filepath.Join(opts.WorkDir, "helper_feat.txt"), []byte("helper ok\n"), 0o644)
						}
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("done [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfPMReviewSchemaJSON {
				n := pmCalls.Add(1)
				if n == 1 {
					b, _ := json.Marshal(map[string]any{
						"verdict":         "minor_fix",
						"summary":         "主功能已完成，但缺少 helper_feat.txt 辅助文件",
						"gap_resolutions": []any{},
						"gaps": []map[string]any{
							{
								"severity": "blocking",
								"title":    "缺少 helper_feat.txt",
								"spec_ref": "规格-辅助功能",
								"evidence": "在集成快照根目录仅找到 main_feat.txt，未找到 helper_feat.txt",
								"fix_hint": "新增 helper_feat.txt 并写入合法内容",
							},
							{
								"severity": "note",
								"title":    "建议补充注释说明",
								"spec_ref": "可读性",
								"evidence": "main_feat.txt 无头部注释",
								"fix_hint": "可选",
							},
						},
						"fix_brief":      "新增 helper_feat.txt 补齐规格要求的辅助功能",
						"fix_acceptance": []string{"helper_feat.txt 存在且内容完整"},
						"replan_brief":   "",
					})
					return HeadlessReviewOutput{RawLog: "pm r1", StructuredOutput: b}, nil
				}
				// 第 2 轮必须携带增量复审规则、GAP-001 与本轮补差新增变更
				if strings.Contains(opts.Prompt, "GAP-001") && strings.Contains(opts.Prompt, "本轮补差新增变更") {
					sawDeltaPrompt.Store(true)
				}
				// 核实只读快照中已存在 helper_feat.txt
				if _, err := os.Stat(filepath.Join(opts.WorkDir, "helper_feat.txt")); err != nil {
					return HeadlessReviewOutput{}, fmt.Errorf("pm round 2 workdir missing helper_feat.txt: %w", err)
				}
				b, _ := json.Marshal(map[string]any{
					"verdict": "approve",
					"summary": "补差已完成，全部需求均已闭环",
					"gap_resolutions": []map[string]any{
						{"gapId": "GAP-001", "status": "fixed", "note": "已查证 helper_feat.txt 存在"},
					},
					"gaps":           []any{},
					"fix_brief":      "",
					"fix_acceptance": []string{},
					"replan_brief":   "",
				})
				return HeadlessReviewOutput{RawLog: "pm r2", StructuredOutput: b}, nil
			}
			if opts.Schema == finalAcceptanceSchema {
				archAcceptCalls.Add(1)
				return mockApproveHeadlessJSON(opts), nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	// 显式验证 MaxConcurrentAgents=1 时并行终验（架构师 + PM）不死锁
	preset.MaxConcurrentAgents = 1
	preset.RequirePlanApproval = false
	preset.Reviewers = []ReviewerSlot{{ID: "r1", Name: "R1", Enabled: true, Role: RoleEndpoint{Agent: agentCodex}}}

	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "实现主功能与辅助功能", RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingConfirm
	})
	cur, _ := s.workflows.store.get(task.ID)
	if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "spec: main_feat + helper_feat"}); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 15*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingMerge
	})

	finalTask, _ := s.workflows.store.get(task.ID)
	if pmCalls.Load() != 2 || archAcceptCalls.Load() != 2 {
		t.Fatalf("expected 2 PM review rounds and 2 arch acceptance calls, got pm=%d arch=%d", pmCalls.Load(), archAcceptCalls.Load())
	}
	if !sawDeltaPrompt.Load() {
		t.Fatal("expected round 2 PM prompt to include GAP-001 and incremental delta diff")
	}
	if finalTask.PMReviewRound != 2 || finalTask.PMRemediationsUsed != 1 || finalTask.PMReviewVerdict != "approve" {
		t.Fatalf("unexpected PM review summary fields: round=%d used=%d verdict=%s", finalTask.PMReviewRound, finalTask.PMRemediationsUsed, finalTask.PMReviewVerdict)
	}
	if len(finalTask.Units) != 2 || finalTask.Units[1].Source != "pm_minor_fix" || finalTask.Units[1].PMReviewRound != 1 {
		t.Fatalf("expected 2nd unit to be synthesized pm_minor_fix, got %+v", finalTask.Units)
	}
	if len(finalTask.PMOpenGaps) != 2 || finalTask.PMOpenGaps[0].Status != "fixed" || finalTask.PMOpenGaps[1].Status != "frozen_note" {
		t.Fatalf("unexpected PMOpenGaps statuses: %+v", finalTask.PMOpenGaps)
	}

	// 合入主线，确认主功能与补差功能均落入主线
	merged, err := s.workflows.mergeMain(ctx, task.ID, MergeMainReq{ExpectedVersion: finalTask.Version, Cleanup: true})
	if err != nil {
		t.Fatalf("mergeMain failed: %v", err)
	}
	if merged.Status != wfTaskCompleted {
		t.Fatalf("expected completed, got %s", merged.Status)
	}
	for _, fname := range []string{"main_feat.txt", "helper_feat.txt"} {
		if _, err := os.Stat(filepath.Join(projDir, fname)); err != nil {
			t.Fatalf("expected %s on main branch after merge: %v", fname, err)
		}
	}
}

func TestWorkflowPMReview_MajorReplanDeltaPlanningAndRetry(t *testing.T) {
	rcRoot, projDir := initTempWorkflowRepo(t)
	ctx := context.Background()

	var pmCalls atomic.Int32
	var deltaCalls atomic.Int32

	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role + "-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{Text: "spec: module A + module B + module C"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"base arch","features":[{"id":"f1","title":"Module A","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"实现 A","brief":"write a.txt","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					case wfRoleDeveloper:
						switch opts.UnitID {
						case "u1":
							_ = os.WriteFile(filepath.Join(opts.WorkDir, "a.txt"), []byte("A\n"), 0o644)
						case "gap1-u1":
							if !strings.Contains(text, "增量架构补充") {
								return StreamTurnResult{IsError: true, Error: "delta unit missing merged architecture delta"}, nil
							}
							_ = os.WriteFile(filepath.Join(opts.WorkDir, "b.txt"), []byte("B\n"), 0o644)
						case "gap1-u2":
							if _, err := os.Stat(filepath.Join(opts.WorkDir, "b.txt")); err != nil {
								return StreamTurnResult{IsError: true, Error: "gap1-u2 missing dep gap1-u1 output b.txt"}, nil
							}
							_ = os.WriteFile(filepath.Join(opts.WorkDir, "c.txt"), []byte("C\n"), 0o644)
						}
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("ok [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			switch opts.Schema {
			case wfPMReviewSchemaJSON:
				n := pmCalls.Add(1)
				if n == 1 {
					b, _ := json.Marshal(map[string]any{
						"verdict":         "major_replan",
						"summary":         "模块 B 和模块 C 均未开发，需架构师拆解多单元补齐",
						"gap_resolutions": []any{},
						"gaps": []map[string]any{
							{
								"severity": "blocking",
								"title":    "模块 B 与模块 C 完全未实现",
								"spec_ref": "核心范围",
								"evidence": "仅存在 a.txt，缺少 b.txt 与 c.txt",
								"fix_hint": "拆分为模块 B 与依赖它的模块 C 两个单元",
							},
						},
						"fix_brief":      "",
						"fix_acceptance": []string{},
						"replan_brief":   "补充模块 B（b.txt）及依赖它的模块 C（c.txt）",
					})
					return HeadlessReviewOutput{RawLog: "pm major", StructuredOutput: b}, nil
				}
				b, _ := json.Marshal(map[string]any{
					"verdict": "approve",
					"summary": "模块 A/B/C 全部交付完成",
					"gap_resolutions": []map[string]any{
						{"gapId": "GAP-001", "status": "fixed", "note": "b.txt 与 c.txt 均已落地"},
					},
					"gaps":           []any{},
					"fix_brief":      "",
					"fix_acceptance": []string{},
					"replan_brief":   "",
				})
				return HeadlessReviewOutput{RawLog: "pm ok", StructuredOutput: b}, nil

			case wfDeltaPlanSchemaJSON:
				// 架构师增量规划工作目录必须是集成分支只读快照（包含 a.txt）
				if _, err := os.Stat(filepath.Join(opts.WorkDir, "a.txt")); err != nil {
					return HeadlessReviewOutput{}, fmt.Errorf("delta planning workdir missing a.txt: %w", err)
				}
				n := deltaCalls.Add(1)
				if n == 1 {
					// 故意返回冲突 ID "u1"，验证引擎自动纠偏重试一次
					b, _ := json.Marshal(map[string]any{
						"summary":            "bad colliding id",
						"architecture_delta": "delta",
						"features":           []any{},
						"units": []map[string]any{
							{"id": "u1", "featureId": "f1", "title": "dup", "brief": "dup", "acceptance": []string{}, "hintPaths": []string{}, "dependsOn": []string{}, "suggestedTests": []any{}},
						},
					})
					return HeadlessReviewOutput{RawLog: "delta bad", StructuredOutput: b}, nil
				}
				if !strings.Contains(opts.Prompt, "上一次增量计划校验未通过") {
					return HeadlessReviewOutput{}, errors.New("expected validation error hint on delta plan retry")
				}
				b, _ := json.Marshal(map[string]any{
					"summary":            "追加模块 B 与模块 C 两个依赖单元",
					"architecture_delta": "模块 B 先落 b.txt，模块 C 依赖 B 落 c.txt",
					"features": []map[string]any{
						// 显式采用 Prompt 推荐的 fallbackFeatID（gap-r1），验证不会重复追加同 ID 特性
						{"id": "gap-r1", "title": "补差模块 BC", "summary": "补齐 BC", "dependsOn": []string{"f1"}},
					},
					"units": []map[string]any{
						{"id": "gap1-u1", "featureId": "gap-r1", "title": "实现 B", "brief": "write b.txt", "acceptance": []string{"b.txt"}, "hintPaths": []string{}, "dependsOn": []string{"u1"}, "suggestedTests": []any{}},
						{"id": "gap1-u2", "featureId": "gap-r1", "title": "实现 C", "brief": "write c.txt", "acceptance": []string{"c.txt"}, "hintPaths": []string{}, "dependsOn": []string{"gap1-u1"}, "suggestedTests": []any{}},
					},
				})
				return HeadlessReviewOutput{RawLog: "delta ok", StructuredOutput: b}, nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	preset.Reviewers = []ReviewerSlot{{ID: "r1", Name: "R1", Enabled: true, Role: RoleEndpoint{Agent: agentCodex}}}

	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "实现 A/B/C", RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingConfirm
	})
	cur, _ := s.workflows.store.get(task.ID)
	if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "A + B + C"}); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 15*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingMerge
	})

	finalTask, _ := s.workflows.store.get(task.ID)
	if deltaCalls.Load() != 2 {
		t.Fatalf("expected 2 delta planning calls (1 retry), got %d", deltaCalls.Load())
	}
	if len(finalTask.Units) != 3 {
		t.Fatalf("expected 3 units (u1 + gap1-u1 + gap1-u2), got %d", len(finalTask.Units))
	}
	gapFeatCount := 0
	for _, f := range finalTask.Features {
		if strings.EqualFold(f.ID, "gap-r1") {
			gapFeatCount++
		}
	}
	if gapFeatCount != 1 || len(finalTask.Features) != 2 {
		t.Fatalf("expected exactly one gap-r1 feature (2 total), got count=%d total=%d (%+v)", gapFeatCount, len(finalTask.Features), finalTask.Features)
	}
	if finalTask.Units[0].Status != wfUnitDone || finalTask.Units[1].Source != "pm_major_replan" || finalTask.Units[2].Source != "pm_major_replan" {
		t.Fatalf("unexpected unit statuses/sources: %+v", finalTask.Units)
	}
	if len(finalTask.PMReviews) != 2 || len(finalTask.PMReviews[0].SpawnedUnitIDs) != 2 {
		t.Fatalf("expected round 1 PMReview to record 2 spawned delta units, got %+v", finalTask.PMReviews)
	}

	if _, err := s.workflows.mergeMain(ctx, task.ID, MergeMainReq{ExpectedVersion: finalTask.Version, Cleanup: true}); err != nil {
		t.Fatalf("mergeMain failed: %v", err)
	}
	for _, fname := range []string{"a.txt", "b.txt", "c.txt"} {
		if _, err := os.Stat(filepath.Join(projDir, fname)); err != nil {
			t.Fatalf("expected %s on main branch: %v", fname, err)
		}
	}
}

func TestWorkflowPMReview_BudgetExhaustedAndHumanAcceptanceActions(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	ctx := context.Background()

	var pmCalls atomic.Int32
	factory := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role + "-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{Text: "spec ready"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"write x.txt","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					case wfRoleDeveloper:
						_ = os.WriteFile(filepath.Join(opts.WorkDir, fmt.Sprintf("f-%s.txt", opts.UnitID)), []byte("ok\n"), 0o644)
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("ok [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfPMReviewSchemaJSON {
				n := pmCalls.Add(1)
				resolutions := []map[string]any{}
				if n >= 2 {
					resolutions = append(resolutions, map[string]any{"gapId": "GAP-001", "status": "not_fixed", "note": "仍未达到要求"})
				}
				b, _ := json.Marshal(map[string]any{
					"verdict":         "minor_fix",
					"summary":         fmt.Sprintf("第 %d 轮仍缺少关键细节", n),
					"gap_resolutions": resolutions,
					"gaps": []map[string]any{
						{
							"severity": "blocking",
							"title":    "缺少关键细节",
							"spec_ref": "规格 1.1",
							"evidence": "未找到目标文件",
							"fix_hint": "补齐目标文件",
						},
					},
					"fix_brief":      "补齐关键细节",
					"fix_acceptance": []string{"关键细节已补齐"},
					"replan_brief":   "",
				})
				return HeadlessReviewOutput{RawLog: "pm reject", StructuredOutput: b}, nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	s := newTestWorkflowServer(t, rcRoot, factory)
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	one := 1
	preset.MaxPMReviewRounds = &one
	preset.Reviewers = []ReviewerSlot{{ID: "r1", Name: "R1", Enabled: true, Role: RoleEndpoint{Agent: agentCodex}}}

	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "budget test", RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingConfirm
	})
	cur, _ := s.workflows.store.get(task.ID)
	if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "spec"}); err != nil {
		t.Fatal(err)
	}

	// MaxPMReviewRounds=1：R1 自动快修 1 轮，R2 仍不过时触发止损暂停（PauseKind=hold, HoldSource=pm_budget）
	waitUntil(t, 15*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskPaused && c.PauseKind == wfPauseHold
	})
	held, _ := s.workflows.store.get(task.ID)
	if held.HoldSource != "pm_budget" || held.PMReviewRound != 2 || held.PMRemediationsUsed != 1 {
		t.Fatalf("unexpected hold state: source=%s round=%d used=%d", held.HoldSource, held.PMReviewRound, held.PMRemediationsUsed)
	}
	if isTaskGuardianResumable(held) {
		t.Fatal("budget-exhausted PM review hold must NOT be auto-resumable by Guardian")
	}
	if held.summary().WaitingCount != 1 {
		t.Fatalf("expected WaitingCount=1 on hold pause, got %d", held.summary().WaitingCount)
	}
	if _, err := s.workflows.mergeMain(ctx, task.ID, MergeMainReq{ExpectedVersion: held.Version}); err == nil {
		t.Fatal("expected mergeMain rejected while held on pm_budget")
	}

	// 人工点击「派程序员再修一轮」→ 追加 1 轮预算并再跑 1 个快修单元 → R3 仍不过时再次精确止损（绝不偷偷多跑 1 轮）
	if _, err := s.workflows.acceptanceAction(ctx, task.ID, AcceptanceActionReq{
		ExpectedVersion: held.Version,
		Action:          "continue_minor_fix",
		Note:            "请特别注意细节",
	}); err != nil {
		t.Fatalf("continue_minor_fix failed: %v", err)
	}
	waitUntil(t, 15*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskPaused && c.PauseKind == wfPauseHold && c.PMReviewRound == 3
	})
	held2, _ := s.workflows.store.get(task.ID)
	if held2.PMRemediationsUsed != 2 || held2.PMReviewExtraBudget != 1 || len(held2.Units) != 3 {
		t.Fatalf("unexpected state after 1 human-authorized extra fix round: used=%d extra=%d units=%d", held2.PMRemediationsUsed, held2.PMReviewExtraBudget, len(held2.Units))
	}

	// 人工点击「忽略剩余项并放行合入」→ 进入 awaiting_merge → 合入主线成功
	waived, err := s.workflows.acceptanceAction(ctx, task.ID, AcceptanceActionReq{
		ExpectedVersion: held2.Version,
		Action:          "waive_and_merge",
	})
	if err != nil {
		t.Fatalf("waive_and_merge failed: %v", err)
	}
	if waived.Status != wfTaskAwaitingMerge || waived.PMReviewVerdict != "waived" || waived.FinalVerdict != "approve" {
		t.Fatalf("unexpected waived task state: status=%s pmVerdict=%s finalVerdict=%s", waived.Status, waived.PMReviewVerdict, waived.FinalVerdict)
	}
	if waived.PMOpenGaps[0].Status != "waived" {
		t.Fatalf("expected open gap marked waived, got %+v", waived.PMOpenGaps)
	}
	if _, err := s.workflows.mergeMain(ctx, task.ID, MergeMainReq{ExpectedVersion: waived.Version, Cleanup: true}); err != nil {
		t.Fatalf("mergeMain after waive failed: %v", err)
	}
}

func TestWorkflowPMReview_FastTierSkipsAndDeltaPlanningRecovery(t *testing.T) {
	rcRoot, _ := initTempWorkflowRepo(t)
	ctx := context.Background()

	// 1. fast 档默认跳过 PM 需求复审
	var pmReviewCalled atomic.Int32
	factoryFast := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{Text: "fast spec"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"write fast.txt","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					case wfRoleDeveloper:
						_ = os.WriteFile(filepath.Join(opts.WorkDir, "fast.txt"), []byte("fast\n"), 0o644)
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("ok [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfPMReviewSchemaJSON {
				pmReviewCalled.Add(1)
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}
	sFast := newTestWorkflowServer(t, rcRoot, factoryFast)
	preset := defaultWorkflowPreset()
	preset.Reviewers = []ReviewerSlot{{ID: "r1", Name: "R1", Enabled: true, Role: RoleEndpoint{Agent: agentCodex}}}
	taskFast, err := sFast.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "fast change", Tier: wfTierFast, RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := sFast.workflows.store.get(taskFast.ID)
		return c.Status == wfTaskAwaitingConfirm
	})
	cur, _ := sFast.workflows.store.get(taskFast.ID)
	if _, err := sFast.workflows.confirmSpec(taskFast.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "fast", Tier: wfTierFast}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		c, _ := sFast.workflows.store.get(taskFast.ID)
		return c.Status == wfTaskAwaitingMerge
	})
	doneFast, _ := sFast.workflows.store.get(taskFast.ID)
	if pmReviewCalled.Load() != 0 || doneFast.PMReviewVerdict != "skipped" {
		t.Fatalf("expected fast tier to skip PM review, calls=%d verdict=%s", pmReviewCalled.Load(), doneFast.PMReviewVerdict)
	}

	// 2. delta_planning 异常暂停后恢复，直接续跑增量规划而不重复消耗 PM 复审轮次
	rcRoot2, _ := initTempWorkflowRepo(t)
	var pmCalls2 atomic.Int32
	var deltaFailOnce atomic.Bool
	deltaFailOnce.Store(true)
	factoryRec := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role + "-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{Text: "spec"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"u1","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					case wfRoleDeveloper:
						_ = os.WriteFile(filepath.Join(opts.WorkDir, opts.UnitID+".txt"), []byte("ok\n"), 0o644)
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("ok [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			switch opts.Schema {
			case wfPMReviewSchemaJSON:
				if pmCalls2.Add(1) == 1 {
					b, _ := json.Marshal(map[string]any{
						"verdict":         "major_replan",
						"summary":         "缺大模块",
						"gap_resolutions": []any{},
						"gaps":            []map[string]any{{"severity": "blocking", "title": "缺大模块", "spec_ref": "S1", "evidence": "缺失文件", "fix_hint": "补齐"}},
						"fix_brief":       "",
						"fix_acceptance":  []string{},
						"replan_brief":    "补齐大模块",
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				}
				b, _ := json.Marshal(map[string]any{
					"verdict":         "approve",
					"summary":         "已补齐",
					"gap_resolutions": []map[string]any{{"gapId": "GAP-001", "status": "fixed", "note": "ok"}},
					"gaps":            []any{},
					"fix_brief":       "",
					"fix_acceptance":  []string{},
					"replan_brief":    "",
				})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			case wfDeltaPlanSchemaJSON:
				if deltaFailOnce.Swap(false) {
					return HeadlessReviewOutput{}, errors.New("simulated non-transient architect crash")
				}
				b, _ := json.Marshal(map[string]any{
					"summary":            "补齐大模块",
					"architecture_delta": "新增 gap1-u1",
					"features":           []any{},
					"units": []map[string]any{
						{"id": "gap1-u1", "featureId": "f1", "title": "大模块", "brief": "impl", "acceptance": []string{}, "hintPaths": []string{}, "dependsOn": []string{}, "suggestedTests": []any{}},
					},
				})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}

	sRec := newTestWorkflowServer(t, rcRoot2, factoryRec)
	preset2 := defaultWorkflowPreset()
	preset2.RequirePlanApproval = false
	preset2.Reviewers = []ReviewerSlot{{ID: "r1", Name: "R1", Enabled: true, Role: RoleEndpoint{Agent: agentCodex}}}
	task2, err := sRec.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "recover delta", RoleConfig: &preset2})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := sRec.workflows.store.get(task2.ID)
		return c.Status == wfTaskAwaitingConfirm
	})
	cur2, _ := sRec.workflows.store.get(task2.ID)
	if _, err := sRec.workflows.confirmSpec(task2.ID, ConfirmSpecReq{ExpectedVersion: cur2.Version, SpecText: "spec"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		c, _ := sRec.workflows.store.get(task2.ID)
		return c.Status == wfTaskPaused && c.PausedFromStatus == wfTaskDeltaPlanning
	})
	paused2, _ := sRec.workflows.store.get(task2.ID)
	if !isTaskGuardianResumable(paused2) {
		t.Fatal("expected abnormal delta_planning pause to be Guardian resumable")
	}
	if pmCalls2.Load() != 1 || paused2.PMReviewRound != 1 || paused2.PMRemediationsUsed != 1 {
		t.Fatalf("unexpected counters on delta_planning pause: pmCalls=%d round=%d used=%d", pmCalls2.Load(), paused2.PMReviewRound, paused2.PMRemediationsUsed)
	}

	// 恢复后应直接续跑增量规划，完成 gap1-u1 后仅执行第 2 轮 PM 复审（总 PM 调用 = 2）
	if _, err := sRec.workflows.controlTask(task2.ID, "resume"); err != nil {
		t.Fatalf("resume from delta_planning failed: %v", err)
	}
	waitUntil(t, 15*time.Second, func() bool {
		c, _ := sRec.workflows.store.get(task2.ID)
		return c.Status == wfTaskAwaitingMerge
	})
	done2, _ := sRec.workflows.store.get(task2.ID)
	if pmCalls2.Load() != 2 || done2.PMReviewRound != 2 || done2.PMRemediationsUsed != 1 {
		t.Fatalf("expected exactly 2 PM review calls and 1 remediation used across delta_planning resume, got calls=%d round=%d used=%d", pmCalls2.Load(), done2.PMReviewRound, done2.PMRemediationsUsed)
	}
}

func TestWorkflowPMReview_Round1ReviewHardeningRegressions(t *testing.T) {
	ctx := context.Background()

	// 1. P1-3 + hold 自动补差：架构师返回有效 hold 且同轮 PM 报错时，预算内应自动交架构师增量补差（绝不因 PM 报错降级为 abnormal），
	// 达到自动补差上限后仍持续 hold 时必须落库为架构师 wfPauseHold（而非 abnormal 让 Guardian 自动恢复）
	rcRoot, _ := initTempWorkflowRepo(t)
	var archHoldDeltaSeq atomic.Int32
	factoryArchHold := &mockRunnerFactory{
		onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
			return &mockStreamSession{
				sid:     "s-" + opts.Role + "-" + opts.UnitID,
				workDir: opts.WorkDir,
				onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
					switch opts.Role {
					case wfRolePM:
						return StreamTurnResult{Text: "spec"}, nil
					case wfRoleArchitect:
						nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
						return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"u1","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
					case wfRoleDeveloper:
						fname := "u1.txt"
						if opts.UnitID != "" {
							fname = opts.UnitID + ".txt"
						}
						_ = os.WriteFile(filepath.Join(opts.WorkDir, fname), []byte("ok "+opts.UnitID+"\n"), 0o644)
						tok := extractPromptToken(text, "[WF_DONE:", "]")
						return StreamTurnResult{Text: fmt.Sprintf("ok [WF_DONE:%s]", tok)}, nil
					}
					return StreamTurnResult{Text: "ok"}, nil
				},
			}, nil
		},
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			if opts.Schema == wfDeltaPlanSchemaJSON {
				n := archHoldDeltaSeq.Add(1)
				b, _ := json.Marshal(map[string]any{
					"summary":            fmt.Sprintf("自动补差架构阻断 #%d", n),
					"architecture_delta": "",
					"features":           []map[string]any{},
					"units": []map[string]any{{
						"id":             fmt.Sprintf("ahold%d-u1", n),
						"featureId":      fmt.Sprintf("gap-r%d", n),
						"title":          fmt.Sprintf("修复跨模块契约 #%d", n),
						"brief":          "修复跨模块接口签名",
						"acceptance":     []string{"契约一致"},
						"hintPaths":      []string{},
						"dependsOn":      []string{},
						"suggestedTests": []any{},
					}},
				})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			if opts.Schema == wfPMReviewSchemaJSON {
				return HeadlessReviewOutput{}, errors.New("pm timeout")
			}
			if opts.Schema == finalAcceptanceSchema {
				b, _ := json.Marshal(map[string]any{
					"verdict":  "hold",
					"summary":  "存在严重集成契约破坏",
					"blockers": []string{"跨模块接口签名不一致"},
				})
				return HeadlessReviewOutput{StructuredOutput: b}, nil
			}
			return mockApproveHeadlessJSON(opts), nil
		},
	}
	s := newTestWorkflowServer(t, rcRoot, factoryArchHold)
	preset := defaultWorkflowPreset()
	preset.RequirePlanApproval = false
	preset.Reviewers = []ReviewerSlot{{ID: "r1", Name: "R1", Enabled: true, Role: RoleEndpoint{Agent: agentCodex}}}
	task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "arch hold precedence", RoleConfig: &preset})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskAwaitingConfirm
	})
	cur, _ := s.workflows.store.get(task.ID)
	if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "spec"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 15*time.Second, func() bool {
		c, _ := s.workflows.store.get(task.ID)
		return c.Status == wfTaskPaused
	})
	held, _ := s.workflows.store.get(task.ID)
	if held.PauseKind != wfPauseHold || held.FinalVerdict != "hold" || held.HoldSource != "architect" || len(held.FinalBlockers) != 1 {
		t.Fatalf("architect hold must take precedence over parallel PM error: kind=%s verdict=%s source=%s blockers=%v", held.PauseKind, held.FinalVerdict, held.HoldSource, held.FinalBlockers)
	}
	if held.ArchHoldRemediationsUsed != wfDefaultArchHoldRemediations || archHoldDeltaSeq.Load() != wfDefaultArchHoldRemediations {
		t.Fatalf("expected %d auto-remediations before stop-loss hold, got used=%d deltaCalls=%d", wfDefaultArchHoldRemediations, held.ArchHoldRemediationsUsed, archHoldDeltaSeq.Load())
	}
	if isTaskGuardianResumable(held) {
		t.Fatal("architect hold with parallel PM error must NOT become Guardian-resumable")
	}

	// 2. P1-9：对已处于 wfPauseHold 的任务调用普通 pause 必须幂等保留 hold，绝不改写为 manual
	afterPause, err := s.workflows.controlTask(task.ID, "pause")
	if err != nil {
		t.Fatalf("pause on held task should succeed idempotently, got %v", err)
	}
	if afterPause.Status != wfTaskPaused || afterPause.PauseKind != wfPauseHold || afterPause.HoldSource != "architect" {
		t.Fatalf("late pause clobbered hold gate: status=%s kind=%s source=%s", afterPause.Status, afterPause.PauseKind, afterPause.HoldSource)
	}

	// 3. P1-7：acceptanceAction 省略 expectedVersion（<=0）必须被拒绝
	if _, err := s.workflows.acceptanceAction(ctx, task.ID, AcceptanceActionReq{Action: "reverify"}); err == nil {
		t.Fatal("expected acceptanceAction with ExpectedVersion=0 to be rejected")
	}

	// 4. P1-6：HoldSource="both" 调用 continue_minor_fix 必须被正向白名单拒绝
	bothTask, err := s.workflows.store.update(task.ID, 0, func(tk *WorkflowTask) error {
		tk.HoldSource = "both"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.workflows.acceptanceAction(ctx, task.ID, AcceptanceActionReq{ExpectedVersion: bothTask.Version, Action: "continue_minor_fix"}); err == nil {
		t.Fatal("expected continue_minor_fix on HoldSource=both to be rejected")
	}

	// 5. P1-8：无头 final_review / delta_planning 阶段拒绝架构师/PM 频道对话打断与插话
	if _, err := s.workflows.store.update(task.ID, 0, func(tk *WorkflowTask) error {
		tk.Status = wfTaskDeltaPlanning
		tk.PauseKind = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.workflows.sendChannelMessageWithMode(task.ID, "architect", "新增约束", "interrupt"); err == nil {
		t.Fatal("expected architect interrupt during delta_planning to be rejected")
	}
	if _, err := s.workflows.store.update(task.ID, 0, func(tk *WorkflowTask) error {
		tk.Status = wfTaskFinalReview
		tk.PMStep = wfPMReview
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.workflows.sendChannelMessageWithMode(task.ID, "pm", "补充需求", "interrupt"); err == nil {
		t.Fatal("expected pm interrupt during final_review to be rejected")
	}

	// 6. P1-5：过期 acceptGen 触发 failDeltaPlanning / failIntegration 绝不可覆盖新轮次或写入污染消息
	s.workflows.mu.Lock()
	s.workflows.acceptGen[task.ID] = 10
	s.workflows.mu.Unlock()
	curBefore, _ := s.workflows.store.get(task.ID)
	archMsgsBefore := len(curBefore.Messages["architect"])
	s.workflows.failIntegration(task.ID, wfTaskFinalReview, 9, "stale error")
	curAfter, _ := s.workflows.store.get(task.ID)
	if curAfter.Status != wfTaskFinalReview || len(curAfter.Messages["architect"]) != archMsgsBefore {
		t.Fatalf("stale acceptGen failIntegration mutated task: status=%s msgs=%d->%d", curAfter.Status, archMsgsBefore, len(curAfter.Messages["architect"]))
	}

	// 7. R2-P1-1：WS broadcastTask 快照必须包含刚追加的终验/裁决消息，绝不抹除前序 msg.append
	wsClient := s.workflows.ws.subscribe(task.ID)
	defer s.workflows.ws.unsubscribe(wsClient)
	pmHoldTask, err := s.workflows.store.update(task.ID, 0, func(tk *WorkflowTask) error {
		tk.Status = wfTaskPaused
		tk.PauseKind = wfPauseHold
		tk.HoldSource = "pm_budget"
		tk.FinalVerdict = "hold"
		tk.PMOpenGaps = []WorkflowPMGap{{ID: "GAP-001", Severity: "blocking", Title: "缺文案", Evidence: "ev", Status: "open"}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waivedResp, err := s.workflows.acceptanceAction(ctx, task.ID, AcceptanceActionReq{
		ExpectedVersion: pmHoldTask.Version,
		Action:          "waive_and_merge",
	})
	if err != nil {
		t.Fatalf("waive_and_merge failed: %v", err)
	}
	foundWaiveMsg := func(msgs []WorkflowMsg) bool {
		for _, m := range msgs {
			if strings.Contains(m.Text, "已人工忽略剩余") {
				return true
			}
		}
		return false
	}
	if !foundWaiveMsg(waivedResp.Messages["pm"]) {
		t.Fatal("HTTP response of acceptanceAction(waive_and_merge) missing newly appended pm system message")
	}
	var sawUpdatedWithMsg bool
	drainDeadline := time.After(500 * time.Millisecond)
drainLoop:
	for {
		select {
		case raw := <-wsClient.ch:
			var ev struct {
				Kind    string `json:"kind"`
				Payload struct {
					Task *WorkflowTask `json:"task"`
				} `json:"payload"`
			}
			if json.Unmarshal(raw, &ev) == nil && ev.Kind == "task.updated" && ev.Payload.Task != nil {
				if foundWaiveMsg(ev.Payload.Task.Messages["pm"]) {
					sawUpdatedWithMsg = true
					break drainLoop
				}
			}
		case <-drainDeadline:
			break drainLoop
		}
	}
	if !sawUpdatedWithMsg {
		t.Fatal("WS task.updated broadcast after acceptanceAction missing newly appended message")
	}

	// 8. R2-P1-2：非暂停态调用 controlTask("resume") 必须在前置即拒绝（绝不跳过 cancelAcceptancePipeline）
	if _, err := s.workflows.controlTask(task.ID, "resume"); err == nil {
		t.Fatal("expected resume on awaiting_merge (non-paused) task to be rejected")
	}

	// 9. R2-P1-3：R1 已完成 minor_fix，R2 架构师 hold 且同轮 PM 异常时，人工 continue_major_replan 不得篡改 R1 PM 历史记录
	r2Hold, err := s.workflows.store.update(task.ID, 0, func(tk *WorkflowTask) error {
		tk.Status = wfTaskPaused
		tk.PauseKind = wfPauseHold
		tk.HoldSource = "architect"
		tk.FinalVerdict = "hold"
		tk.FinalBlockers = []string{"R2 技术阻断"}
		tk.IntegrationSHA = "sha-round-2"
		tk.PMReviewRound = 1
		tk.PMRemediationsUsed = 1
		tk.PMReviewExtraBudget = 0
		tk.PMReviews = []*WorkflowPMReviewRound{{
			Round:          1,
			IntegrationSHA: "sha-round-1",
			Verdict:        "minor_fix",
			ActionTaken:    "minor_fix_unit",
			ReplanBrief:    "旧 R1 说明不应被 R2 复用",
			SpawnedUnitIDs: []string{"pmfix-r1"},
		}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// 暂不让真实后台增量规划覆盖，只验证 acceptanceAction 原子状态转移不篡改 R1 记录
	origFactory := s.workflows.factory
	blockCh := make(chan struct{})
	s.workflows.factory = &mockRunnerFactory{
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			<-blockCh
			return HeadlessReviewOutput{}, context.Canceled
		},
	}
	replanResp, err := s.workflows.acceptanceAction(ctx, task.ID, AcceptanceActionReq{
		ExpectedVersion: r2Hold.Version,
		Action:          "continue_major_replan",
		Note:            "请仅修复 R2 技术阻断",
	})
	close(blockCh)
	_ = s.workflows.cancelAcceptancePipeline(task.ID)
	s.workflows.factory = origFactory
	if err != nil {
		t.Fatalf("continue_major_replan on R2 architect hold failed: %v", err)
	}
	if replanResp.DeltaAttachToLastPMReview {
		t.Fatal("expected DeltaAttachToLastPMReview=false when last PM review belongs to prior round SHA")
	}
	if replanResp.PMReviews[0].ActionTaken != "minor_fix_unit" || len(replanResp.PMReviews[0].SpawnedUnitIDs) != 1 {
		t.Fatalf("continue_major_replan mutated prior R1 PM review record: %+v", replanResp.PMReviews[0])
	}
	if replanResp.PMRemediationsUsed != 1 || replanResp.PMReviewExtraBudget != 0 {
		t.Fatalf("pure architect hold replan should not consume PM remediation budget: used=%d extra=%d", replanResp.PMRemediationsUsed, replanResp.PMReviewExtraBudget)
	}

	// 10. R3-P1-3：同一 SHA 经 reverify 后 R2 为架构师 hold + PM 异常（HoldSource="architect"），即使 R1 存在同 SHA 的 hold_arch_blocked，也不得错误关联 R1 PM 记录
	sameSHATask := &WorkflowTask{
		IntegrationSHA: "sha-same",
		HoldSource:     "architect",
		PMReviews: []*WorkflowPMReviewRound{{
			Round:          1,
			IntegrationSHA: "sha-same",
			ActionTaken:    "hold_arch_blocked",
		}},
	}
	if lastPMReviewMatchesCurrentHold(sameSHATask) {
		t.Fatal("same-SHA pure architect hold must NOT attach to prior hold_arch_blocked PM review")
	}
	sameSHATask.HoldSource = "both"
	if !lastPMReviewMatchesCurrentHold(sameSHATask) {
		t.Fatal("same-SHA both hold should attach to current hold_arch_blocked PM review")
	}

	// 11. R3-P1-2：prepareAcceptancePipeline 在调用 launch 前被取消时，launch 必须自动清理 acceptActive；且非 taskOp 调用在 taskOp 持锁期间被拒绝
	if err := s.workflows.beginTaskOp(task.ID, "pause"); err != nil {
		t.Fatal(err)
	}
	if _, _, okBusy := s.workflows.prepareAcceptancePipeline(task.ID, false); okBusy {
		s.workflows.endTaskOp(task.ID)
		t.Fatal("expected prepareAcceptancePipeline(underTaskOp=false) rejected while taskOp active")
	}
	s.workflows.endTaskOp(task.ID)

	launchCancelled, _, ok := s.workflows.prepareAcceptancePipeline(task.ID, true)
	if !ok || launchCancelled == nil {
		t.Fatal("expected prepareAcceptancePipeline to succeed")
	}
	s.workflows.cancelActiveForTask(task.ID)
	if launchCancelled("stale-after-pause", func(ctx context.Context, gen uint64) bool { return false }) {
		t.Fatal("expected cancelled launch to return false without spawning")
	}
	launchNext, _, ok2 := s.workflows.prepareAcceptancePipeline(task.ID, true)
	if !ok2 || launchNext == nil {
		t.Fatal("expected subsequent prepareAcceptancePipeline to succeed after cancelled launch cleaned up acceptActive")
	}
	launchNext("noop-cleanup", func(ctx context.Context, gen uint64) bool { return false })
	_ = s.workflows.cancelAcceptancePipeline(task.ID)

	// 12. R5-P1：全部单元 done 时若 scheduleUnits 恰撞上并发 taskOp（如 guardian_config / guardian_resume），
	// endTaskOp 释放后必须自动补触发 scheduleUnits 进入 integrating，且看门狗 hasOrphanReadyUnit 也覆盖全 done 兜底
	allDoneUpdated, err := s.workflows.store.update(task.ID, 0, func(t *WorkflowTask) error {
		t.Status = wfTaskExecuting
		t.PauseKind = ""
		t.PausedFromStatus = ""
		t.ManualPaused = false
		for _, u := range t.Units {
			u.Status = wfUnitDone
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.workflows.hasOrphanReadyUnit(allDoneUpdated, allDoneUpdated.UpdatedAt+1000) {
		t.Fatal("expected hasOrphanReadyUnit=false within 5s debounce window")
	}
	if !s.workflows.hasOrphanReadyUnit(allDoneUpdated, allDoneUpdated.UpdatedAt+6000) {
		t.Fatal("expected hasOrphanReadyUnit=true for stale all-done executing task without active acceptance pipeline")
	}
	if err := s.workflows.beginTaskOp(task.ID, "guardian_config"); err != nil {
		t.Fatal(err)
	}
	if s.workflows.hasOrphanReadyUnit(allDoneUpdated, allDoneUpdated.UpdatedAt+6000) {
		s.workflows.endTaskOp(task.ID)
		t.Fatal("expected hasOrphanReadyUnit=false while taskOp active")
	}
	blockAccept := make(chan struct{})
	origFactory2 := s.workflows.factory
	s.workflows.factory = &mockRunnerFactory{
		onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
			select {
			case <-blockAccept:
			case <-ctx.Done():
			}
			return HeadlessReviewOutput{}, context.Canceled
		},
	}
	// 持 taskOp 期间调用 scheduleUnits 必须被拒绝且记下 schedulePending
	s.workflows.scheduleUnits(task.ID)
	if mid, ok := s.workflows.store.get(task.ID); !ok || mid.Status != wfTaskExecuting {
		s.workflows.endTaskOp(task.ID)
		close(blockAccept)
		s.workflows.factory = origFactory2
		t.Fatalf("expected task to stay executing while taskOp active, got %v", mid)
	}
	// 释放 taskOp 后必须自动补触发 scheduleUnits，脱离 executing 进入 integrating/final_review
	s.workflows.endTaskOp(task.ID)
	waitUntil(t, 5*time.Second, func() bool {
		cur, ok := s.workflows.store.get(task.ID)
		return ok && cur.Status != wfTaskExecuting
	})
	close(blockAccept)
	_ = s.workflows.cancelAcceptancePipeline(task.ID)
	s.workflows.factory = origFactory2
}

func TestWorkflowPMReview_ArchHoldAutoRemediationAndFastTierNoPMReview(t *testing.T) {
	ctx := context.Background()

	// A. Standard 档：R1 架构师 hold + PM approve → 全自动进 delta_planning 补差（不消费 PM 补差额度）→ R2 双方通过直达 awaiting_merge
	t.Run("standard arch hold auto-remediates without manual click", func(t *testing.T) {
		rcRoot, _ := initTempWorkflowRepo(t)
		var accCalls, pmCalls, deltaCalls atomic.Int32
		var sawArchSummary atomic.Bool
		factory := &mockRunnerFactory{
			onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
				return &mockStreamSession{
					sid:     "s-" + opts.Role + "-" + opts.UnitID,
					workDir: opts.WorkDir,
					onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
						switch opts.Role {
						case wfRolePM:
							return StreamTurnResult{Text: "spec"}, nil
						case wfRoleArchitect:
							nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
							return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"u1","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
						case wfRoleDeveloper:
							fname := "u1.txt"
							if opts.UnitID != "" {
								fname = opts.UnitID + ".txt"
							}
							_ = os.WriteFile(filepath.Join(opts.WorkDir, fname), []byte("ok "+opts.UnitID+"\n"), 0o644)
							tok := extractPromptToken(text, "[WF_DONE:", "]")
							return StreamTurnResult{Text: fmt.Sprintf("ok [WF_DONE:%s]", tok)}, nil
						}
						return StreamTurnResult{Text: "ok"}, nil
					},
				}, nil
			},
			onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
				switch opts.Schema {
				case finalAcceptanceSchema:
					if accCalls.Add(1) == 1 {
						b, _ := json.Marshal(map[string]any{
							"verdict":  "hold",
							"summary":  "集成入口尚未串联",
							"blockers": []string{"路由未注册新接口"},
						})
						return HeadlessReviewOutput{StructuredOutput: b}, nil
					}
					return mockApproveHeadlessJSON(opts), nil
				case wfPMReviewSchemaJSON:
					pmCalls.Add(1)
					return mockApproveHeadlessJSON(opts), nil
				case wfDeltaPlanSchemaJSON:
					deltaCalls.Add(1)
					if strings.Contains(opts.Prompt, "集成入口尚未串联") && strings.Contains(opts.Prompt, "路由未注册新接口") {
						sawArchSummary.Store(true)
					}
					b, _ := json.Marshal(map[string]any{
						"summary":            "补齐集成路由注册",
						"architecture_delta": "补齐路由挂载",
						"features":           []map[string]any{},
						"units": []map[string]any{{
							"id":             "hold1-u1",
							"featureId":      "gap-r1",
							"title":          "挂载路由入口",
							"brief":          "注册路由",
							"acceptance":     []string{"路由可用"},
							"hintPaths":      []string{},
							"dependsOn":      []string{},
							"suggestedTests": []any{},
						}},
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				default:
					return mockApproveHeadlessJSON(opts), nil
				}
			},
		}
		s := newTestWorkflowServer(t, rcRoot, factory)
		preset := defaultWorkflowPreset()
		preset.RequirePlanApproval = false
		preset.Reviewers = []ReviewerSlot{{ID: "r1", Name: "R1", Enabled: true, Role: RoleEndpoint{Agent: agentCodex}}}
		task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "hold auto fix", RoleConfig: &preset})
		if err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 5*time.Second, func() bool {
			c, _ := s.workflows.store.get(task.ID)
			return c.Status == wfTaskAwaitingConfirm
		})
		cur, _ := s.workflows.store.get(task.ID)
		if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "spec"}); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 12*time.Second, func() bool {
			c, _ := s.workflows.store.get(task.ID)
			return c.Status == wfTaskAwaitingMerge
		})
		done, _ := s.workflows.store.get(task.ID)
		if !sawArchSummary.Load() {
			t.Fatal("expected delta planner prompt to receive architect hold summary and blockers")
		}
		if accCalls.Load() != 2 || pmCalls.Load() != 2 || deltaCalls.Load() != 1 {
			t.Fatalf("unexpected call counts: acc=%d pm=%d delta=%d", accCalls.Load(), pmCalls.Load(), deltaCalls.Load())
		}
		if done.ArchHoldRemediationsUsed != 1 || done.PMRemediationsUsed != 0 {
			t.Fatalf("pure arch hold auto-fix must not consume PM remediation budget: archUsed=%d pmUsed=%d", done.ArchHoldRemediationsUsed, done.PMRemediationsUsed)
		}
		if len(done.Units) != 2 || done.Units[1].Source != "arch_hold_replan" || done.Units[1].PMReviewRound != 1 {
			t.Fatalf("expected 2nd unit sourced from arch_hold_replan R1, got %+v", done.Units)
		}
	})

	// B. Standard 档：R1 架构师 hold + PM 发现阻断缺口（both）→ 自动合并为一次架构增量补差 → R2 双方通过直达 awaiting_merge
	t.Run("standard both hold and pm gaps unified auto-remediation", func(t *testing.T) {
		rcRoot, _ := initTempWorkflowRepo(t)
		var accCalls, pmCalls, deltaCalls atomic.Int32
		factory := &mockRunnerFactory{
			onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
				return &mockStreamSession{
					sid:     "s-" + opts.Role + "-" + opts.UnitID,
					workDir: opts.WorkDir,
					onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
						switch opts.Role {
						case wfRolePM:
							return StreamTurnResult{Text: "spec"}, nil
						case wfRoleArchitect:
							nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
							return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"u1","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
						case wfRoleDeveloper:
							fname := "u1.txt"
							if opts.UnitID != "" {
								fname = opts.UnitID + ".txt"
							}
							_ = os.WriteFile(filepath.Join(opts.WorkDir, fname), []byte("ok "+opts.UnitID+"\n"), 0o644)
							tok := extractPromptToken(text, "[WF_DONE:", "]")
							return StreamTurnResult{Text: fmt.Sprintf("ok [WF_DONE:%s]", tok)}, nil
						}
						return StreamTurnResult{Text: "ok"}, nil
					},
				}, nil
			},
			onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
				switch opts.Schema {
				case finalAcceptanceSchema:
					if accCalls.Add(1) == 1 {
						b, _ := json.Marshal(map[string]any{
							"verdict":  "hold",
							"summary":  "集成构建存在接口不匹配",
							"blockers": []string{"导出类型未对齐"},
						})
						return HeadlessReviewOutput{StructuredOutput: b}, nil
					}
					return mockApproveHeadlessJSON(opts), nil
				case wfPMReviewSchemaJSON:
					if pmCalls.Add(1) == 1 {
						b, _ := json.Marshal(map[string]any{
							"verdict":         "minor_fix",
							"summary":         "缺少导出按钮",
							"gap_resolutions": []any{},
							"gaps": []map[string]any{{
								"severity": "blocking",
								"title":    "缺少 CSV 导出按钮",
								"spec_ref": "导出需求",
								"evidence": "页面无导出按钮",
								"fix_hint": "补上按钮",
							}},
							"fix_brief":      "补上导出按钮",
							"fix_acceptance": []string{"支持导出 CSV"},
							"replan_brief":   "",
						})
						return HeadlessReviewOutput{StructuredOutput: b}, nil
					}
					b, _ := json.Marshal(map[string]any{
						"verdict": "approve",
						"summary": "全部缺口已修复",
						"gap_resolutions": []map[string]any{{
							"gapId":  "GAP-001",
							"status": "fixed",
							"note":   "已补齐导出按钮",
						}},
						"gaps":           []any{},
						"fix_brief":      "",
						"fix_acceptance": []string{},
						"replan_brief":   "",
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				case wfDeltaPlanSchemaJSON:
					deltaCalls.Add(1)
					b, _ := json.Marshal(map[string]any{
						"summary":            "统一修复类型对齐与导出按钮",
						"architecture_delta": "",
						"features":           []map[string]any{},
						"units": []map[string]any{{
							"id":             "both1-u1",
							"featureId":      "gap-r1",
							"title":          "对齐类型并补齐导出按钮",
							"brief":          "一并补齐技术阻断与需求缺口",
							"acceptance":     []string{"导出与类型均就绪"},
							"hintPaths":      []string{},
							"dependsOn":      []string{},
							"suggestedTests": []any{},
						}},
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				default:
					return mockApproveHeadlessJSON(opts), nil
				}
			},
		}
		s := newTestWorkflowServer(t, rcRoot, factory)
		preset := defaultWorkflowPreset()
		preset.RequirePlanApproval = false
		preset.Reviewers = []ReviewerSlot{{ID: "r1", Name: "R1", Enabled: true, Role: RoleEndpoint{Agent: agentCodex}}}
		task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "both auto fix", RoleConfig: &preset})
		if err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 5*time.Second, func() bool {
			c, _ := s.workflows.store.get(task.ID)
			return c.Status == wfTaskAwaitingConfirm
		})
		cur, _ := s.workflows.store.get(task.ID)
		if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "spec"}); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 12*time.Second, func() bool {
			c, _ := s.workflows.store.get(task.ID)
			return c.Status == wfTaskAwaitingMerge
		})
		done, _ := s.workflows.store.get(task.ID)
		if done.ArchHoldRemediationsUsed != 1 || done.PMRemediationsUsed != 1 || deltaCalls.Load() != 1 {
			t.Fatalf("expected unified 1-round delta fix for both hold+pm gaps: archUsed=%d pmUsed=%d delta=%d", done.ArchHoldRemediationsUsed, done.PMRemediationsUsed, deltaCalls.Load())
		}
		if len(done.PMReviews) != 2 || done.PMReviews[0].ActionTaken != "major_replan" || len(done.PMReviews[0].SpawnedUnitIDs) != 1 {
			t.Fatalf("expected R1 PM review attached to unified delta unit, got %+v", done.PMReviews)
		}
	})

	// C. Fast 极速档：绝不触发 PM 需求复审（pmCalls==0），但架构师终验 hold 仍自动增量补差并直达 awaiting_merge
	t.Run("fast tier skips PM review while arch hold still auto-remediates", func(t *testing.T) {
		rcRoot, _ := initTempWorkflowRepo(t)
		var accCalls, pmCalls, deltaCalls atomic.Int32
		factory := &mockRunnerFactory{
			onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
				return &mockStreamSession{
					sid:     "s-" + opts.Role + "-" + opts.UnitID,
					workDir: opts.WorkDir,
					onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
						switch opts.Role {
						case wfRolePM:
							return StreamTurnResult{Text: "spec"}, nil
						case wfRoleArchitect:
							nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
							return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"u1","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
						case wfRoleDeveloper:
							fname := "u1.txt"
							if opts.UnitID != "" {
								fname = opts.UnitID + ".txt"
							}
							_ = os.WriteFile(filepath.Join(opts.WorkDir, fname), []byte("fast "+opts.UnitID+"\n"), 0o644)
							tok := extractPromptToken(text, "[WF_DONE:", "]")
							return StreamTurnResult{Text: fmt.Sprintf("ok [WF_DONE:%s]", tok)}, nil
						}
						return StreamTurnResult{Text: "ok"}, nil
					},
				}, nil
			},
			onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
				switch opts.Schema {
				case finalAcceptanceSchema:
					if accCalls.Add(1) == 1 {
						b, _ := json.Marshal(map[string]any{
							"verdict":  "hold",
							"summary":  "fast 档位检测到边界空指针",
							"blockers": []string{"未判空"},
						})
						return HeadlessReviewOutput{StructuredOutput: b}, nil
					}
					return mockApproveHeadlessJSON(opts), nil
				case wfPMReviewSchemaJSON:
					pmCalls.Add(1)
					return mockApproveHeadlessJSON(opts), nil
				case wfDeltaPlanSchemaJSON:
					n := deltaCalls.Add(1)
					b, _ := json.Marshal(map[string]any{
						"summary":            "修复边界空指针",
						"architecture_delta": "",
						"features":           []map[string]any{},
						"units": []map[string]any{{
							"id":             fmt.Sprintf("fastfix%d-u1", n),
							"featureId":      fmt.Sprintf("gap-r%d", n),
							"title":          "补充判空逻辑",
							"brief":          "加上判空保护",
							"acceptance":     []string{"空输入不崩溃"},
							"hintPaths":      []string{},
							"dependsOn":      []string{},
							"suggestedTests": []any{},
						}},
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				default:
					return mockApproveHeadlessJSON(opts), nil
				}
			},
		}
		s := newTestWorkflowServer(t, rcRoot, factory)
		preset := defaultWorkflowPreset()
		preset.RequirePlanApproval = false
		preset.Reviewers = []ReviewerSlot{{ID: "r1", Name: "R1", Enabled: true, Role: RoleEndpoint{Agent: agentCodex}}}
		task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "fast hold auto fix", Tier: wfTierFast, RoleConfig: &preset})
		if err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 5*time.Second, func() bool {
			c, _ := s.workflows.store.get(task.ID)
			return c.Status == wfTaskAwaitingConfirm
		})
		cur, _ := s.workflows.store.get(task.ID)
		if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "spec", Tier: wfTierFast}); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 12*time.Second, func() bool {
			c, _ := s.workflows.store.get(task.ID)
			return c.Status == wfTaskAwaitingMerge
		})
		done, _ := s.workflows.store.get(task.ID)
		if pmCalls.Load() != 0 || done.PMReviewVerdict != "skipped" || done.PMReviewRound != 0 {
			t.Fatalf("fast tier must skip PM review completely: pmCalls=%d verdict=%s round=%d", pmCalls.Load(), done.PMReviewVerdict, done.PMReviewRound)
		}
		if accCalls.Load() != 2 || deltaCalls.Load() != 1 || done.ArchHoldRemediationsUsed != 1 {
			t.Fatalf("fast tier should still auto-remediate arch hold: acc=%d delta=%d archUsed=%d", accCalls.Load(), deltaCalls.Load(), done.ArchHoldRemediationsUsed)
		}
		// 校验两轮验收报告产物名不覆盖（99-acceptance.md 与 99-acceptance-r2.md）
		accNames := map[string]bool{}
		for _, a := range done.Artifacts {
			if a.Kind == "acceptance" {
				accNames[a.Name] = true
			}
		}
		if !accNames["99-acceptance.md"] || !accNames["99-acceptance-r2.md"] {
			t.Fatalf("expected non-overlapping acceptance artifact names across fast hold remediation, got %+v", accNames)
		}
	})

	// D. 架构师 hold 连续超限止损后，人工点击 continue_major_replan 仅追加 1 轮额度；若仍 hold 则再次暂停不无限循环
	t.Run("arch hold stop-loss and single extra round grant on continue_major_replan", func(t *testing.T) {
		rcRoot, _ := initTempWorkflowRepo(t)
		var deltaCalls atomic.Int32
		factory := &mockRunnerFactory{
			onStart: func(ctx context.Context, opts StreamStartOpts) (StreamSession, error) {
				return &mockStreamSession{
					sid:     "s-" + opts.Role + "-" + opts.UnitID,
					workDir: opts.WorkDir,
					onTurn: func(ctx context.Context, text string) (StreamTurnResult, error) {
						switch opts.Role {
						case wfRolePM:
							return StreamTurnResult{Text: "spec"}, nil
						case wfRoleArchitect:
							nonce := extractPromptToken(text, `nonce 必须原样填 "`, `"`)
							return StreamTurnResult{Text: fmt.Sprintf(`<wf-plan>{"nonce":"%s","summary":"1u","architecture":"arch","features":[{"id":"f1","title":"F1","summary":"","dependsOn":[]}],"units":[{"id":"u1","featureId":"f1","title":"U1","brief":"u1","acceptance":[],"hintPaths":[],"dependsOn":[],"suggestedTests":[]}]}</wf-plan>`, nonce)}, nil
						case wfRoleDeveloper:
							fname := "u1.txt"
							if opts.UnitID != "" {
								fname = opts.UnitID + ".txt"
							}
							_ = os.WriteFile(filepath.Join(opts.WorkDir, fname), []byte("v "+opts.UnitID+"\n"), 0o644)
							tok := extractPromptToken(text, "[WF_DONE:", "]")
							return StreamTurnResult{Text: fmt.Sprintf("ok [WF_DONE:%s]", tok)}, nil
						}
						return StreamTurnResult{Text: "ok"}, nil
					},
				}, nil
			},
			onHeadless: func(ctx context.Context, opts HeadlessReviewOpts) (HeadlessReviewOutput, error) {
				switch opts.Schema {
				case finalAcceptanceSchema:
					b, _ := json.Marshal(map[string]any{
						"verdict":  "hold",
						"summary":  "持续存在底层架构冲突",
						"blockers": []string{"锁序未收敛"},
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				case wfDeltaPlanSchemaJSON:
					n := deltaCalls.Add(1)
					b, _ := json.Marshal(map[string]any{
						"summary":            fmt.Sprintf("尝试修复 #%d", n),
						"architecture_delta": "",
						"features":           []map[string]any{},
						"units": []map[string]any{{
							"id":             fmt.Sprintf("stop%d-u1", n),
							"featureId":      fmt.Sprintf("gap-r%d", n),
							"title":          fmt.Sprintf("补差 #%d", n),
							"brief":          "尝试解决锁序",
							"acceptance":     []string{"无死锁"},
							"hintPaths":      []string{},
							"dependsOn":      []string{},
							"suggestedTests": []any{},
						}},
					})
					return HeadlessReviewOutput{StructuredOutput: b}, nil
				default:
					return mockApproveHeadlessJSON(opts), nil
				}
			},
		}
		s := newTestWorkflowServer(t, rcRoot, factory)
		preset := defaultWorkflowPreset()
		preset.RequirePlanApproval = false
		preset.Reviewers = []ReviewerSlot{{ID: "r1", Name: "R1", Enabled: true, Role: RoleEndpoint{Agent: agentCodex}}}
		task, err := s.workflows.createTask(ctx, CreateWorkflowReq{Project: "demo-app", Prompt: "stop loss", Tier: wfTierFast, RoleConfig: &preset})
		if err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 5*time.Second, func() bool {
			c, _ := s.workflows.store.get(task.ID)
			return c.Status == wfTaskAwaitingConfirm
		})
		cur, _ := s.workflows.store.get(task.ID)
		if _, err := s.workflows.confirmSpec(task.ID, ConfirmSpecReq{ExpectedVersion: cur.Version, SpecText: "spec", Tier: wfTierFast}); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 15*time.Second, func() bool {
			c, _ := s.workflows.store.get(task.ID)
			return c.Status == wfTaskPaused && c.PauseKind == wfPauseHold
		})
		held1, _ := s.workflows.store.get(task.ID)
		if held1.ArchHoldRemediationsUsed != 2 || held1.HoldSource != "architect" || deltaCalls.Load() != 2 {
			t.Fatalf("expected stop-loss after 2 auto-remediations, got used=%d source=%s delta=%d", held1.ArchHoldRemediationsUsed, held1.HoldSource, deltaCalls.Load())
		}
		// 人工点一次 continue_major_replan：仅追加 1 轮，再次 hold 后应停在 3/3
		if _, err := s.workflows.acceptanceAction(ctx, task.ID, AcceptanceActionReq{
			ExpectedVersion: held1.Version,
			Action:          "continue_major_replan",
			Note:            "再试一轮",
		}); err != nil {
			t.Fatalf("continue_major_replan failed: %v", err)
		}
		waitUntil(t, 12*time.Second, func() bool {
			c, _ := s.workflows.store.get(task.ID)
			return c.Status == wfTaskPaused && c.PauseKind == wfPauseHold && c.ArchHoldRemediationsUsed == 3
		})
		held2, _ := s.workflows.store.get(task.ID)
		if held2.ArchHoldExtraBudget != 1 || deltaCalls.Load() != 3 || held2.PMReviewRound != 0 {
			t.Fatalf("expected exactly 1 extra arch hold round without triggering fast PM review: extra=%d delta=%d pmRound=%d", held2.ArchHoldExtraBudget, deltaCalls.Load(), held2.PMReviewRound)
		}
	})
}
