package agent

import "testing"

// 标准档方案规划直接以 planning-architect 单 agent 跑, 不走 workflow 的
// StageTools; 角色白名单漏掉 codeintel 时模型只能整仓 Read/Grep,
// "基于某个分支做开发"就退化成了空仓库式规划。
func TestPlanningArchitectRoleIncludesCodeIntel(t *testing.T) {
	rr := NewRoleRegistry(t.TempDir())
	rd := rr.Get("planning-architect")
	if rd == nil {
		t.Fatal("planning-architect 不在内置角色表里")
	}
	got := make(map[string]bool, len(rd.Tools))
	for _, name := range rd.Tools {
		got[name] = true
	}
	for _, name := range []string{"code_intel_status", "code_intel_query"} {
		if !got[name] {
			t.Errorf("planning-architect 缺少 %q; 实际 %v", name, rd.Tools)
		}
	}
	for _, name := range []string{"WebSearch", "WebFetch", "Read", "Grep", "Glob"} {
		if !got[name] {
			t.Errorf("planning-architect 缺少调研工具 %q; 实际 %v", name, rd.Tools)
		}
	}
}
