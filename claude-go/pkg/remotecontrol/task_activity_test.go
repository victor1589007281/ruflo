package remotecontrol

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApplyTaskFramesPersistWorkflowActivity(t *testing.T) {
	st := DefaultPersistedState("sess-1")
	script := `export const meta = {
  name: 'demo-wf',
  description: 'Demo workflow',
  phases: [{ title: 'Scan', detail: 'look' }, { title: 'Write' }],
}
`
	ApplyTaskFrameToState(st, MsgTaskStarted, map[string]any{
		"task_id":         "w123abc",
		"description":     "Demo workflow",
		"task_type":       "local_workflow",
		"workflow_name":   "demo-wf",
		"prompt":          script,
		"tool_use_id":     "tu-1",
		"subagent_type":   "workflow",
		"transcript_dir":  "/tmp/x/subagents/workflows/wf_abcdef",
		"run_id":          "wf_abcdef",
		"is_backgrounded": false,
	}, 1000)
	if len(st.Activity.Tasks) != 1 {
		t.Fatalf("tasks = %d", len(st.Activity.Tasks))
	}
	task := st.Activity.Tasks[0]
	if task.Status != "running" || task.TaskType != "local_workflow" || task.WorkflowName != "demo-wf" {
		t.Fatalf("task = %#v", task)
	}
	if task.ResultKind != "workflow" || !task.HasResult || task.TranscriptDir != "/tmp/x/subagents/workflows/wf_abcdef" || task.RunID != "wf_abcdef" {
		t.Fatalf("task metadata = %#v", task)
	}
	if task.Workflow == nil || len(task.Workflow.Phases) != 2 || task.Workflow.Phases[0].Title != "Scan" || task.Workflow.Phases[0].Detail != "look" {
		t.Fatalf("workflow phases = %#v", task.Workflow)
	}

	ApplyTaskFrameToState(st, MsgTaskProgress, map[string]any{
		"task_id":       "w123abc",
		"workflow_name": "demo-wf",
		"summary":       "running",
		"usage":         map[string]any{"total_tokens": float64(99), "tool_uses": float64(3), "duration_ms": float64(500)},
		"workflow_progress": []any{
			map[string]any{"type": "workflow_phase", "index": float64(1), "title": "Scan", "detail": "looking"},
			map[string]any{"type": "workflow_agent", "agentId": "agent-1", "label": "A1", "phaseIndex": float64(1), "phaseTitle": "Scan", "state": "start", "startedAt": float64(1100), "tokens": float64(20), "toolCalls": float64(1)},
			map[string]any{"type": "workflow_agent", "agentId": "agent-2", "label": "A2", "phaseIndex": float64(1), "state": "queued", "queuedAt": float64(1050)},
		},
	}, 1500)
	task = st.Activity.Tasks[0]
	if task.TotalTokens != 99 || task.ToolUses != 3 || task.DurationMs != 500 || task.Summary != "running" {
		t.Fatalf("task progress fields = %#v", task)
	}
	if len(task.Workflow.Agents) != 2 || task.Workflow.Agents[0].ID != "agent-1" || task.Workflow.Agents[0].State != "start" {
		t.Fatalf("agents = %#v", task.Workflow.Agents)
	}
	if task.Workflow.Agents[0].LastToolSummary != "" || task.Workflow.Agents[0].Tokens != 20 {
		t.Errorf("agent1 = %#v", task.Workflow.Agents[0])
	}

	// Agent 1 finishes; a later stale progress frame claims it is queued again:
	// terminal state must not regress (matching frontend rcApplyWorkflowProgress).
	ApplyTaskFrameToState(st, MsgTaskProgress, map[string]any{
		"task_id": "w123abc",
		"workflow_progress": []any{
			map[string]any{"type": "workflow_agent", "agentId": "agent-1", "state": "done", "tokens": float64(50), "lastToolName": "Bash", "lastToolSummary": "echo hi", "resultPreview": "ok", "durationMs": float64(200)},
		},
	}, 1600)
	ApplyTaskFrameToState(st, MsgTaskProgress, map[string]any{
		"task_id": "w123abc",
		"workflow_progress": []any{
			map[string]any{"type": "workflow_agent", "agentId": "agent-1", "state": "queued"},
		},
	}, 1700)
	task = st.Activity.Tasks[0]
	a1 := task.Workflow.Agents[0]
	if a1.State != "done" || a1.LastToolName != "Bash" || a1.ResultPreview != "ok" || a1.DurationMs != 200 {
		t.Fatalf("agent1 terminal merge = %#v", a1)
	}

	ApplyTaskFrameToState(st, MsgTaskNotification, map[string]any{
		"task_id":        "w123abc",
		"status":         "failed",
		"summary":        "workflow failed: boom",
		"output_file":    "/tmp/out.txt",
		"usage":          map[string]any{"total_tokens": float64(120), "tool_uses": float64(4), "duration_ms": float64(900)},
		"transcript_dir": "/tmp/x/subagents/workflows/wf_abcdef",
	}, 2000)
	task = st.Activity.Tasks[0]
	if task.Status != "failed" || task.Result != "workflow failed: boom" || task.TotalTokens != 120 || task.DurationMs != 900 || task.OutputFile != "/tmp/out.txt" {
		t.Fatalf("notification task = %#v", task)
	}
	if !task.Workflow.Done || task.Workflow.UpdatedAt != 2000 {
		t.Errorf("workflow terminal = %#v", task.Workflow)
	}
	if task.Workflow.Agents[0].State != "done" || task.Workflow.Agents[1].State != "error" {
		t.Errorf("terminal agent states = %#v", task.Workflow.Agents)
	}

	// Duplicate started after terminal must be ignored.
	ApplyTaskFrameToState(st, MsgTaskStarted, map[string]any{"task_id": "w123abc", "description": "again"}, 2100)
	if st.Activity.Tasks[0].Status != "failed" || st.Activity.Tasks[0].Description == "again" {
		t.Errorf("terminal task regressed: %#v", st.Activity.Tasks[0])
	}
}

func TestMarkRunningTasksTerminalAndCloneNormalizes(t *testing.T) {
	st := DefaultPersistedState("s")
	ApplyTaskFrameToState(st, MsgTaskStarted, map[string]any{
		"task_id": "w1", "task_type": "local_workflow", "workflow_name": "wf",
	}, 100)
	ApplyTaskFrameToState(st, MsgTaskProgress, map[string]any{
		"task_id": "w1",
		"workflow_progress": []any{
			map[string]any{"type": "workflow_agent", "agentId": "a", "state": "start"},
		},
	}, 150)
	MarkRunningTasksTerminal(st, "stopped", 300)
	if st.Activity.Tasks[0].Status != "stopped" || st.Activity.Tasks[0].DurationMs != 200 {
		t.Fatalf("task = %#v", st.Activity.Tasks[0])
	}
	if !st.Activity.Tasks[0].Workflow.Done || st.Activity.Tasks[0].Workflow.Agents[0].State != "stopped" {
		t.Fatalf("workflow = %#v", st.Activity.Tasks[0].Workflow)
	}
	// JSON roundtrip + Clone normalizes nil slices.
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var decoded PersistedState
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	decoded.Activity.Tasks[0].Workflow.Phases = nil
	clone := ClonePersistedState(&decoded)
	if clone.Activity.Tasks == nil || clone.Activity.Tasks[0].Workflow.Phases == nil || clone.Activity.Tasks[0].Workflow.Agents == nil {
		t.Errorf("clone slices not normalized: %#v", clone.Activity)
	}
}

func TestCodecWebappTranslatesTaskFrames(t *testing.T) {
	c := NewCodecWebappTranslator()
	frames := c.Translate(map[string]any{
		"type":              MsgTaskProgress,
		"task_id":           "w1",
		"turnId":            "t1",
		"summary":           "s",
		"usage":             map[string]any{"total_tokens": 1},
		"workflow_progress": []any{map[string]any{"type": "workflow_phase", "index": 1, "title": "Scan"}},
	})
	if len(frames) != 1 {
		t.Fatalf("frames = %#v", frames)
	}
	f := frames[0]
	if f["type"] != "system" || f["subtype"] != MsgTaskProgress || f["task_id"] != "w1" || f["turnId"] != "t1" {
		t.Fatalf("frame = %#v", f)
	}
	if _, exists := f["_"]; exists {
		t.Errorf("unexpected field")
	}
}

func TestSafeWorkflowDirJournalAndTranscript(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".claude", "projects", "-tmp-proj", "sess-1", "subagents", "workflows", "wf_abcdef")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ok := safeWorkflowDir(root); !ok || got == "" {
		t.Fatalf("safeWorkflowDir rejected valid dir: %q %v", got, ok)
	}
	if _, ok := safeWorkflowDir(filepath.Join(home, "outside")); ok {
		t.Errorf("safeWorkflowDir accepted outside dir")
	}
	if _, ok := safeWorkflowDir(filepath.Join(home, ".claude", "projects", "x", "sess", "other", "wf_abcdef")); ok {
		t.Errorf("safeWorkflowDir accepted non-workflow dir")
	}

	// journal pairing + sanitization
	journal := strings.Join([]string{
		`{"type":"launched","runId":"wf_abcdef"}`,
		`{"type":"started","key":"k1","agentId":"agent-1","label":"A1","phase":"Scan"}`,
		`{"type":"started","key":"k2","agentId":"agent-2","label":"A2","phase":"Write"}`,
		`{"type":"result","key":"k1","agentId":"agent-1","result":{"summary":"first","files":["a"]}}`,
		`{"type":"result","key":"k2","agentId":"agent-2","result":"` + strings.Repeat("x", maxTaskResultChars+10) + `"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(root, "journal.jsonl"), []byte(journal), 0o644); err != nil {
		t.Fatal(err)
	}
	agents, note := readWorkflowJournal(root)
	if note != "" {
		t.Fatalf("unexpected note: %q", note)
	}
	if len(agents) != 2 {
		t.Fatalf("agents = %#v", agents)
	}
	if agents[0]["agent_id"] != "agent-1" || agents[0]["label"] != "A1" || agents[0]["phase"] != "Scan" {
		t.Errorf("agent0 = %#v", agents[0])
	}
	res0, _ := agents[0]["result"].(map[string]any)
	if res0["summary"] != "first" {
		t.Errorf("agent0 result = %#v", agents[0]["result"])
	}
	res1, _ := agents[1]["result"].(string)
	if !strings.HasSuffix(res1, "\n…(结果过长已截断)") || len([]rune(res1)) <= maxTaskResultChars {
		t.Errorf("agent1 result not clipped: len=%d", len([]rune(res1)))
	}

	// transcript reader pagination/events
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"hello"}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"answer"},{"type":"thinking","thinking":"hmm"},{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"echo hi"}}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":[{"type":"text","text":"hi\n"},{"type":"text","text":"there"}],"is_error":false}]}}`,
	}
	p := filepath.Join(root, "agent-agent-1.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tr, err := readWorkflowAgentTranscriptFile(p, transcriptOpts{})
	if err != nil {
		t.Fatalf("transcript err: %v", err)
	}
	evs, _ := tr["events"].([]map[string]any)
	if len(evs) != 5 {
		t.Fatalf("events = %d: %#v", len(evs), evs)
	}
	if evs[0]["kind"] != "text" || evs[0]["role"] != "user" || evs[0]["text"] != "hello" {
		t.Errorf("ev0 = %#v", evs[0])
	}
	if evs[1]["kind"] != "text" || evs[1]["text"] != "answer" || evs[2]["kind"] != "thinking" || evs[3]["kind"] != "tool_use" || evs[3]["name"] != "Bash" {
		t.Errorf("assistant events = %#v", evs[1:4])
	}
	if evs[4]["kind"] != "tool_result" || evs[4]["role"] != "tool" || evs[4]["text"] != "hi\n\nthere" || evs[4]["tool_use_id"] != "tu1" {
		t.Errorf("tool result event = %#v", evs[4])
	}
	for i, ev := range evs {
		if ev["id"] == "" || ev["offset"] == nil {
			t.Errorf("event %d missing id/offset: %#v", i, ev)
		}
	}
	if tr["has_more_before"] != false || tr["has_more_after"] != false || tr["mode"] != "tail" {
		t.Errorf("transcript meta = %#v", tr)
	}
	// Mid-file after pagination: starts aligned to a line boundary.
	mid := int64(len(lines[0]) + 1 + 5)
	tr2, err := readWorkflowAgentTranscriptFile(p, transcriptOpts{after: &mid})
	if err != nil {
		t.Fatalf("after err: %v", err)
	}
	if tr2["mode"] != "after" || tr2["start_offset"].(int64) <= mid {
		t.Errorf("after meta = %#v", tr2)
	}
	// Incomplete trailing line must be held back.
	p2 := filepath.Join(root, "agent-agent-2.jsonl")
	content := lines[0] + "\n" + `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"par`
	if err := os.WriteFile(p2, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	tr3, err := readWorkflowAgentTranscriptFile(p2, transcriptOpts{})
	if err != nil {
		t.Fatalf("tr3 err: %v", err)
	}
	if tr3["end_offset"].(int64) != int64(len(lines[0])+1) || tr3["has_more_after"] != true {
		t.Errorf("partial line handling: %#v", tr3)
	}
}

func TestTaskActivityPersistsBillingAndContextSnapshotSeparately(t *testing.T) {
	st := DefaultPersistedState("sess-usage")
	ApplyTaskFrameToState(st, MsgTaskProgress, map[string]any{
		"task_id":       "wusage",
		"task_type":     "local_workflow",
		"workflow_name": "usage-wf",
		"usage": map[string]any{
			"total_tokens":                  float64(1000),
			"api_calls":                     float64(2),
			"billing_cache_miss_tokens":     float64(100),
			"billing_cache_hit_tokens":      float64(700),
			"billing_cache_creation_tokens": float64(50),
			"billing_output_tokens":         float64(150),
			"tool_result_bytes":             float64(4096),
			"context_snapshot_tokens":       float64(4100),
			"context_snapshot_peak_tokens":  float64(4200),
			"context_snapshot_avg_tokens":   float64(4150),
		},
		"workflow_progress": []any{
			map[string]any{
				"type": "workflow_agent", "agentId": "a1", "label": "A1", "state": "progress",
				"tokens": float64(600), "apiCalls": float64(1), "toolCalls": float64(2),
				"toolResultBytes":        float64(2048),
				"billingCacheMissTokens": float64(60), "billingCacheHitTokens": float64(400),
				"billingCacheCreationTokens": float64(20), "billingOutputTokens": float64(120),
				"contextSnapshotTokens": float64(480), "contextSnapshotPeakTokens": float64(480),
				"contextSnapshotAvgTokens": float64(480),
			},
		},
	}, 1000)
	task := st.Activity.Tasks[0]
	if task.TotalTokens != 1000 || task.APICalls != 2 || task.BillingCacheMissTokens != 100 ||
		task.BillingCacheHitTokens != 700 || task.BillingCacheCreationTokens != 50 || task.BillingOutputTokens != 150 ||
		task.ToolResultBytes != 4096 {
		t.Fatalf("task usage = %#v", task)
	}
	// Context snapshot fields must stay separate from billing totals.
	if task.ContextSnapshotTokens != 4100 || task.ContextSnapshotPeakTokens != 4200 || task.ContextSnapshotAvgTokens != 4150 {
		t.Errorf("context snapshot = %#v", task)
	}
	a := task.Workflow.Agents[0]
	if a.Tokens != 600 || a.APICalls != 1 || a.BillingCacheHitTokens != 400 || a.ToolResultBytes != 2048 ||
		a.ContextSnapshotTokens != 480 || a.ContextSnapshotPeakTokens != 480 || a.ContextSnapshotAvgTokens != 480 {
		t.Errorf("agent usage = %#v", a)
	}
}
