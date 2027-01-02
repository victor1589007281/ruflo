package botruntime

import (
	"strings"
	"testing"
)

func TestSuperBotAllowedToolsIncludesWebappMCPTools(t *testing.T) {
	legacy := []string{
		"Read",
		"bot_dispatch", "bot_list_subjects", "bot_list_items", "bot_nudge_subject",
		"bot_request_decision", "bot_report_result", "bot_snooze_item", "bot_focus",
		"webapp_session_create", "bot_classify_sessions",
		"bot_ask_colleague", "bot_get_colleague_reports",
	}
	mcpNames := []string{
		"mcp_webapp_tasks", "mcp_webapp_task_get", "mcp_webapp_task_create", "mcp_webapp_task_update",
		"mcp_webapp_task_complete", "mcp_webapp_task_defer", "mcp_webapp_task_bulk_update",
		"mcp_webapp_task_link_session", "mcp_webapp_task_unlink_session", "mcp_webapp_projects",
		"mcp_webapp_project_create", "mcp_webapp_project_update", "mcp_webapp_week_plan_get",
		"mcp_webapp_week_plan_assign", "mcp_webapp_week_plan_carry_over", "mcp_webapp_schedules",
		"mcp_webapp_schedule_create", "mcp_webapp_schedule_update", "mcp_webapp_schedule_run_now",
		"mcp_webapp_schedule_runs", "mcp_webapp_schedule_archive_reviews", "mcp_webapp_workspace_overview",
		"mcp_webapp_desk_layout",
		"mcp_webapp_session_dag_validate", "mcp_webapp_session_dag_start",
		"mcp_webapp_session_dag_status", "mcp_webapp_session_dag_decide",
	}

	got := make(map[string]int, len(superBotAllowedTools))
	for _, name := range superBotAllowedTools {
		got[name]++
	}
	for name, count := range got {
		if count != 1 {
			t.Errorf("duplicate entry %q in superBotAllowedTools", name)
		}
	}
	wantTotal := len(legacy) + len(mcpNames)
	if len(superBotAllowedTools) != wantTotal {
		t.Errorf("len(superBotAllowedTools) = %d, want %d", len(superBotAllowedTools), wantTotal)
	}
	for _, name := range append(append([]string(nil), legacy...), mcpNames...) {
		if got[name] != 1 {
			t.Errorf("superBotAllowedTools missing %q", name)
		}
	}

	rt := &Runtime{}
	spec := rt.buildSuperBotSpec("")
	if spec.ToolProfile != "chat" {
		t.Errorf("ToolProfile = %q, want chat", spec.ToolProfile)
	}
	if spec.AllowedTools == nil {
		t.Fatal("spec.AllowedTools is nil")
	}
	if len(*spec.AllowedTools) != wantTotal {
		t.Errorf("spec AllowedTools len = %d, want %d", len(*spec.AllowedTools), wantTotal)
	}
	specSet := map[string]bool{}
	for _, n := range *spec.AllowedTools {
		specSet[n] = true
	}
	for _, n := range mcpNames {
		if !specSet[n] {
			t.Errorf("spec.AllowedTools missing %q", n)
		}
	}
	for _, fragment := range []string{"mcp_webapp_", "webapp_session_create", "定时任务", "周计划", "session_dag_start", "confirmNoDefaultModel", "严禁再调用 bot_nudge_subject"} {
		if !strings.Contains(spec.SystemPrompt, fragment) {
			t.Errorf("Super Bot prompt missing fragment %q", fragment)
		}
	}
}
