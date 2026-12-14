package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// TestBudgetObjectiveKeepsConstraints: 中段的硬性约束必须原样保留。
// 旧的"截中间"实现丢掉的正是这一段，而它是召回判断最该看的依据。
func TestBudgetObjectiveKeepsConstraints(t *testing.T) {
	var b strings.Builder
	b.WriteString("任务：为 PXC 写一份高可用架构说明页。\n")
	for i := 0; i < 120; i++ {
		fmt.Fprintf(&b, "背景第 %d 段：Galera 多主复制与 HAProxy 健康检查的细节说明。\n", i)
	}
	constraints := []string{
		"约束1 禁止引用任何外部 CDN。",
		"约束2 至少 4 张图，每张图标注数据来源。",
		"约束3 必须包含仲裁与故障切换一节。",
		"约束4 页脚必须写版本号 v3。",
		"约束5 不得下载字体，只用系统字体栈。",
		"约束6 不允许出现模糊表述。",
		"约束7 打印时隐藏侧边栏。",
		"约束8 交付前自查外部链接数为 0。",
	}
	for _, c := range constraints {
		b.WriteString(c + "\n")
	}
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&b, "补充第 %d 段：跨机架部署与 gcache 的细节。\n", i)
	}
	objective := b.String()
	if len([]rune(objective)) <= recallObjectiveRuneBudget {
		t.Fatalf("test objective too short: %d runes", len([]rune(objective)))
	}

	out, truncated, total, kept := budgetObjective(objective, recallObjectiveRuneBudget)
	if !truncated {
		t.Fatal("expected truncation")
	}
	if total != len(constraints) || kept != len(constraints) {
		t.Fatalf("constraints total/kept = %d/%d, want %d/%d", total, kept, len(constraints), len(constraints))
	}
	if n := len([]rune(out)); n > recallObjectiveRuneBudget {
		t.Fatalf("budget exceeded: %d runes", n)
	}
	for _, c := range constraints {
		if !strings.Contains(out, c) {
			t.Fatalf("constraint dropped: %q", c)
		}
	}
}

// TestBudgetObjectiveSkipsBackground: 背景行只保留头尾，中段以省略标记代替。
func TestBudgetObjectiveSkipsBackground(t *testing.T) {
	var b strings.Builder
	b.WriteString("任务头部：整理模块清单。\n")
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&b, "背景行 %d：这是一段普通说明文字，用来占满预算。\n", i)
	}
	b.WriteString("约束：必须输出 markdown 表格。\n")
	objective := b.String()

	out, truncated, total, kept := budgetObjective(objective, recallObjectiveRuneBudget)
	if !truncated {
		t.Fatal("expected truncation")
	}
	if kept != total {
		t.Fatalf("constraints total/kept = %d/%d; every middle constraint must fit", total, kept)
	}
	if !strings.Contains(out, "…[省略 ") {
		t.Fatal("missing omission marker")
	}
	if !strings.Contains(out, "任务头部") || !strings.Contains(out, "必须输出 markdown 表格") {
		t.Fatal("head or constraint missing")
	}
}

// TestBudgetObjectiveConstraintOverflow: 约束行本身装不下时如实报告 kept < total，
// 调用方据此跳过决策，而不是拿一份缺约束的输入硬判。
func TestBudgetObjectiveConstraintOverflow(t *testing.T) {
	var b strings.Builder
	b.WriteString("任务：数据迁移。\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&b, "约束%d：必须遵守第 %d 条迁移规则，禁止跳过校验步骤，不得在业务高峰执行。\n", i, i)
	}
	objective := b.String()

	_, truncated, total, kept := budgetObjective(objective, 1000)
	if !truncated {
		t.Fatal("expected truncation")
	}
	if kept >= total {
		t.Fatalf("kept = %d, total = %d; want overflow", kept, total)
	}
	if kept == 0 {
		t.Fatalf("kept = 0; head/tail should still leave room for at least one constraint")
	}
}

// TestBudgetObjectiveShortUnchanged: 预算内原样返回，不插标记。
func TestBudgetObjectiveShortUnchanged(t *testing.T) {
	in := "任务：读一下 README。\n约束：只输出摘要。"
	out, truncated, total, kept := budgetObjective(in, recallObjectiveRuneBudget)
	if truncated || out != in || total != 0 || kept != 0 {
		t.Fatalf("short objective changed: %q truncated=%v total=%d kept=%d", out, truncated, total, kept)
	}
}

// TestBudgetObjectiveIgnoresGiantManifestLine: 一行几万字的 JSON/manifest 含
// "required"/"constraint" 时不能被当成硬性约束行 —— 它永远放不进预算，只会
// 虚增 constraintLines，把「约束装不下」触发成假跳过（2026-12-13 实测
// planning-forge 的 team.json 有一行 27k 字符）。
func TestBudgetObjectiveIgnoresGiantManifestLine(t *testing.T) {
	var b strings.Builder
	b.WriteString("任务：根据 manifest 生成实施计划。\n")
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "背景第 %d 段：仓库结构与依赖说明。\n", i)
	}
	b.WriteString(`{"manifest":"` + strings.Repeat("x", 3000) + `","required":true,"constraint":"all"}` + "\n")
	b.WriteString("约束：必须输出 markdown 表格。\n")
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&b, "补充第 %d 段：跨模块调用链说明。\n", i)
	}
	objective := b.String()

	out, truncated, total, kept := budgetObjective(objective, recallObjectiveRuneBudget)
	if !truncated {
		t.Fatal("expected truncation")
	}
	if total != 1 || kept != 1 {
		t.Fatalf("constraints total/kept = %d/%d, want 1/1 (giant manifest line must not count)", total, kept)
	}
	if !strings.Contains(out, "必须输出 markdown 表格") {
		t.Fatal("real constraint dropped")
	}
}

// TestStageRecallDoneContext: 工作流阶段检索后打标记，session 层据此跳过重复检索。
func TestStageRecallDoneContext(t *testing.T) {
	ctx := context.Background()
	if StageRecallDone(ctx) {
		t.Fatal("empty context must not report recall done")
	}
	if !StageRecallDone(WithStageRecallDone(ctx)) {
		t.Fatal("WithStageRecallDone not visible")
	}
}
