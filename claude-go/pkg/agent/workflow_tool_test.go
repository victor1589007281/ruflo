package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

func TestWorkflowToolRunsScriptAndEmitsTaskFrames(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()

	script := `export const meta = {
  name: 'demo-wf',
  description: 'Demo workflow',
  phases: [{ title: 'Scan', detail: 'look around' }, { title: 'Write' }],
}
phase('Scan')
const out = await parallel([
  () => agent('task one', { label: 'A1' }),
  () => agent('task two', { label: 'A2' }),
])
return { out, args }
`
	var (
		mu       sync.Mutex
		events   []types.StreamEvent
		depths   []int
		profiles []string
	)
	emit := func(ev types.StreamEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}
	runFn := func(ctx context.Context, prompt string, opts RunOptions) (string, error) {
		mu.Lock()
		depths = append(depths, SubagentDepth(ctx))
		profiles = append(profiles, opts.ToolProfile)
		mu.Unlock()
		if opts.OnEvent != nil {
			opts.OnEvent(types.StreamEvent{Kind: types.StreamEventToolStart, ToolName: "Bash", ToolInput: `{"command":"echo hi"}`})
			opts.OnEvent(types.StreamEvent{Kind: types.StreamEventMessageDone, Message: &types.Message{
				Usage: &types.Usage{InputTokens: 5, OutputTokens: 7},
			}})
			opts.OnEvent(types.StreamEvent{Kind: types.StreamEventToolDone, ToolName: "Bash"})
		}
		if opts.OnResult != nil {
			opts.OnResult(NestedStreamResult{Text: "r:" + prompt, Tokens: 12, ToolUses: 1, Compactions: 1})
		}
		return "r:" + prompt, nil
	}
	wt := NewWorkflowToolWithProfile(runFn, "coding")
	if wt.Name() != WorkflowToolName {
		t.Fatalf("Name = %q", wt.Name())
	}
	ctx := types.WithStreamEmitter(context.Background(), emit)
	input, _ := json.Marshal(map[string]any{
		"script": script,
		"args":   map[string]any{"k": "v"},
	})
	res, err := wt.Call(ctx, input, &tool.ToolContext{Cwd: cwd, SessionID: "sess-1", ToolUseID: "tu-1"})
	if err != nil {
		t.Fatalf("Call error: %v", err)
	}
	if res.IsError {
		t.Fatalf("Workflow failed: %s", res.Content)
	}
	if !strings.HasPrefix(res.Content, "Workflow launched in background.") {
		t.Fatalf("receipt prefix mismatch: %q", res.Content)
	}
	for _, want := range []string{"Task ID: w", "Summary: Demo workflow", "Transcript dir: ", "Script file: ", "Run ID: wf_"} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("receipt missing %q: %s", want, res.Content)
		}
	}
	if !strings.Contains(res.Content, `"r:task one"`) || !strings.Contains(res.Content, `"k": "v"`) {
		t.Errorf("receipt result missing agent/args output: %s", res.Content)
	}

	mu.Lock()
	got := append([]types.StreamEvent(nil), events...)
	gotProfiles := append([]string(nil), profiles...)
	mu.Unlock()
	for i, p := range gotProfiles {
		if p != "coding" {
			t.Errorf("subagent %d ToolProfile = %q, want coding (inherited from parent)", i, p)
		}
	}
	if len(got) < 4 {
		t.Fatalf("expected started + progress + notification events, got %d", len(got))
	}
	first := got[0]
	if first.Kind != types.StreamEventTaskStarted || first.Task == nil {
		t.Fatalf("first event = %#v", first)
	}
	if first.Task.TaskType != workflowTaskType || first.Task.WorkflowName != "demo-wf" || first.Task.Prompt != script {
		t.Errorf("started task = %#v", first.Task)
	}
	if first.Task.ToolUseID != "tu-1" || first.Task.Description != "Demo workflow" {
		t.Errorf("started metadata = %#v", first.Task)
	}
	if !strings.Contains(first.Task.TranscriptDir, filepath.Join("sess-1", "subagents", "workflows")) {
		t.Errorf("transcript dir = %q", first.Task.TranscriptDir)
	}
	if !workflowRunIDRe.MatchString(first.Task.RunID) {
		t.Errorf("run id = %q", first.Task.RunID)
	}
	// Transcript artifact layout expected by webapp.
	dir := first.Task.TranscriptDir
	for _, name := range []string{"script.js", "journal.jsonl", "output.txt", "run.json"} {
		if st, err := os.Stat(filepath.Join(dir, name)); err != nil || st.IsDir() {
			t.Errorf("missing artifact %s: %v", name, err)
		}
	}
	// run.json is the safe process metadata used by the engine observation
	// panel. It must carry phases/agents/counts but never prompts/results/script.
	runMetaRaw, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err != nil {
		t.Fatalf("read run.json: %v", err)
	}
	var runMeta struct {
		Schema         string `json:"schema"`
		WorkflowName   string `json:"workflowName"`
		Status         string `json:"status"`
		AgentCount     int    `json:"agentCount"`
		TotalToolCalls int    `json:"totalToolCalls"`
		Compactions    int    `json:"compactions"`
		ReadCache      struct {
			Hits     int `json:"hits"`
			Misses   int `json:"misses"`
			BashCall int `json:"bashCalls"`
		} `json:"readCache"`
		Phases []struct {
			Title string `json:"title"`
		} `json:"phases"`
		Agents []struct {
			Label      string `json:"label"`
			State      string `json:"state"`
			PhaseTitle string `json:"phaseTitle"`
			ToolCalls  int    `json:"toolCalls"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(runMetaRaw, &runMeta); err != nil {
		t.Fatalf("unmarshal run.json: %v", err)
	}
	if runMeta.Schema != "claude-go.workflow.run/v1" || runMeta.WorkflowName != "demo-wf" || runMeta.Status != "completed" {
		t.Errorf("run.json header = %#v", runMeta)
	}
	if runMeta.AgentCount != 2 || runMeta.TotalToolCalls != 2 || len(runMeta.Agents) != 2 {
		t.Errorf("run.json counts = %#v", runMeta)
	}
	if runMeta.Compactions != 2 {
		t.Errorf("run.json compactions = %d, want 2", runMeta.Compactions)
	}
	if runMeta.ReadCache.Hits != 0 || runMeta.ReadCache.Misses != 0 {
		t.Errorf("run.json readCache unexpectedly non-zero: %#v", runMeta.ReadCache)
	}
	if len(runMeta.Phases) == 0 || runMeta.Agents[0].PhaseTitle == "" || runMeta.Agents[0].State == "" {
		t.Errorf("run.json process metadata incomplete: %#v", runMeta)
	}
	if strings.Contains(string(runMetaRaw), "task one") || strings.Contains(string(runMetaRaw), "r:task one") || strings.Contains(string(runMetaRaw), "export const meta") {
		t.Errorf("run.json leaked prompt/result/script: %s", string(runMetaRaw))
	}
	// Task frame sequence: progress with phases and agents, then completed notification.
	var progressSeen bool
	var sawPhase, sawAgent bool
	for _, ev := range got[1 : len(got)-1] {
		if ev.Kind != types.StreamEventTaskProgress || ev.Task == nil {
			continue
		}
		progressSeen = true
		for _, p := range ev.Task.WorkflowProgress {
			if p["type"] == "workflow_phase" {
				sawPhase = true
			}
			if p["type"] == "workflow_agent" {
				sawAgent = true
			}
		}
	}
	if !progressSeen || !sawPhase || !sawAgent {
		t.Errorf("progress events incomplete: seen=%v phase=%v agent=%v", progressSeen, sawPhase, sawAgent)
	}
	last := got[len(got)-1]
	if last.Kind != types.StreamEventTaskNotification || last.Task == nil {
		t.Fatalf("last event = %#v", last)
	}
	if last.Task.Status != "completed" || last.Task.Summary == "" {
		t.Errorf("notification = %#v", last.Task)
	}
	if last.Task.Usage == nil || last.Task.Usage.TotalTokens != 24 || last.Task.Usage.ToolUses != 2 {
		t.Errorf("notification usage = %#v", last.Task.Usage)
	}
	if last.Task.OutputFile == "" {
		t.Errorf("expected output_file to be written")
	}
	for i, d := range depths {
		if d != 1 {
			t.Errorf("workflow subagent %d depth = %d, want 1", i, d)
		}
	}
}

func TestWorkflowToolFailureAndValidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()
	var events []types.StreamEvent
	runFn := func(ctx context.Context, prompt string, opts RunOptions) (string, error) {
		return "ok", nil
	}
	wt := NewWorkflowTool(runFn)
	ctx := types.WithStreamEmitter(context.Background(), func(ev types.StreamEvent) { events = append(events, ev) })

	// Failing script still returns the exact launch receipt and a failed notification.
	res, err := wt.Call(ctx, json.RawMessage(`{"script":"export const meta = { name: 'bad', description: 'Bad wf' }\nthrow new Error('boom')"}`), &tool.ToolContext{Cwd: cwd})
	if err != nil {
		t.Fatalf("Call error: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected IsError, got %s", res.Content)
	}
	if !strings.HasPrefix(res.Content, "Workflow launched in background.") {
		t.Errorf("receipt prefix mismatch: %s", res.Content)
	}
	if len(events) == 0 {
		t.Fatalf("no events emitted")
	}
	last := events[len(events)-1]
	if last.Task == nil || last.Kind != types.StreamEventTaskNotification || last.Task.Status != "failed" {
		t.Errorf("last event = %#v", last)
	}

	// Input validation errors.
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", `{}`, "one of script, name, or scriptPath"},
		{"bad meta", `{"script":"const x = 1"}`, "meta"},
		{"bad resume", `{"script":"export const meta = { name: 'x', description: 'x' }","resumeFromRunId":"bad"}`, "resumeFromRunId"},
		{"missing resume", `{"script":"export const meta = { name: 'x', description: 'x' }","resumeFromRunId":"wf_abcdef"}`, "resume"},
		{"bad name", `{"name":"../escape"}`, "invalid workflow name"},
		{"missing scriptPath", `{"scriptPath":"nope.js"}`, "scriptPath"},
	}
	for _, tc := range cases {
		r, err := wt.Call(context.Background(), json.RawMessage(tc.in), &tool.ToolContext{Cwd: cwd})
		if err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.name, err)
		}
		if !r.IsError || !strings.Contains(r.Content, tc.want) {
			t.Errorf("%s: got %q want contains %q", tc.name, r.Content, tc.want)
		}
	}

	// Saved workflow lookup under .claude/workflows, and scriptPath precedence.
	wfDir := filepath.Join(cwd, ".claude", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	saved := "export const meta = { name: 'saved-wf', description: 'Saved' }\nreturn 'saved-ok'\n"
	if err := os.WriteFile(filepath.Join(wfDir, "hello.js"), []byte(saved), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := wt.Call(context.Background(), json.RawMessage(`{"name":"hello"}`), &tool.ToolContext{Cwd: cwd})
	if err != nil || r.IsError {
		t.Fatalf("saved workflow failed: %v %+v", err, r)
	}
	if !strings.Contains(r.Content, "saved-ok") {
		t.Errorf("saved result = %s", r.Content)
	}
	fileScript := filepath.Join(cwd, "override.js")
	if err := os.WriteFile(fileScript, []byte("export const meta = { name: 'file-wf', description: 'File' }\nreturn 'file-ok'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err = wt.Call(context.Background(), json.RawMessage(`{"scriptPath":"override.js","script":"export const meta = { name: 'script-wf', description: 'Script' }\nreturn 'script-ok'"}`), &tool.ToolContext{Cwd: cwd})
	if err != nil || r.IsError {
		t.Fatalf("scriptPath call failed: %v %+v", err, r)
	}
	if !strings.Contains(r.Content, "file-ok") {
		t.Errorf("scriptPath should win: %s", r.Content)
	}
}

func TestWorkflowSubagentDetailedUsageAndToolResultCap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	var events []types.StreamEvent
	var gotCap int
	var gotMetricsWorkflow, gotMetricsRole, gotMetricsSource, gotMetricsPurpose string
	runFn := func(ctx context.Context, prompt string, opts RunOptions) (string, error) {
		gotCap = opts.MaxToolResultChars
		gotMetricsWorkflow = opts.MetricsWorkflow
		gotMetricsRole = opts.MetricsRole
		gotMetricsSource = opts.MetricsSource
		gotMetricsPurpose = opts.MetricsPurpose
		if opts.OnEvent != nil {
			opts.OnEvent(types.StreamEvent{Kind: types.StreamEventToolDone, ToolName: "Bash", ToolResultBytes: 9000})
			opts.OnEvent(types.StreamEvent{Kind: types.StreamEventMessageDone, Message: &types.Message{
				UUID:  "m1",
				Usage: &types.Usage{InputTokens: 100, CacheReadInputTokens: 900, CacheCreationInputTokens: 20, OutputTokens: 50},
			}})
			// Duplicate UUID must be ignored by the live accounting path too.
			opts.OnEvent(types.StreamEvent{Kind: types.StreamEventMessageDone, Message: &types.Message{
				UUID:  "m1",
				Usage: &types.Usage{InputTokens: 100, CacheReadInputTokens: 900, CacheCreationInputTokens: 20, OutputTokens: 50},
			}})
		}
		var usage types.UsageStats
		usage.AddCall(&types.Usage{InputTokens: 100, CacheReadInputTokens: 900, CacheCreationInputTokens: 20, OutputTokens: 50})
		if opts.OnResult != nil {
			opts.OnResult(NestedStreamResult{Text: "done", Tokens: usage.TotalTokens, Usage: usage, ToolUses: 1, ToolResultBytes: 9000})
		}
		return "done", nil
	}
	wt := NewWorkflowTool(runFn)
	ctx := types.WithStreamEmitter(context.Background(), func(ev types.StreamEvent) { events = append(events, ev) })
	res, err := wt.Call(ctx, json.RawMessage(`{"script":"export const meta = { name: 'usage-wf', description: 'usage' }\nreturn await agent('x')"}`), &tool.ToolContext{Cwd: cwd})
	if err != nil || res.IsError {
		t.Fatalf("Call: %v %+v", err, res)
	}
	if gotCap != 8192 || workflowMaxToolResultChars != 8192 {
		t.Errorf("subagent MaxToolResultChars = %d, want 8192", gotCap)
	}
	if gotMetricsWorkflow != "usage-wf" || gotMetricsSource != "dynamic_workflow" ||
		!strings.HasPrefix(gotMetricsRole, "workflow-agent") || !strings.HasPrefix(gotMetricsPurpose, "wf_") {
		t.Errorf("subagent metrics tags = workflow=%q role=%q source=%q purpose=%q",
			gotMetricsWorkflow, gotMetricsRole, gotMetricsSource, gotMetricsPurpose)
	}
	last := events[len(events)-1]
	if last.Kind != types.StreamEventTaskNotification || last.Task == nil || last.Task.Usage == nil {
		t.Fatalf("last event = %#v", last)
	}
	u := last.Task.Usage
	if u.TotalTokens != 1070 || u.APICalls != 1 || u.BillingCacheMissTokens != 100 || u.BillingCacheHitTokens != 900 ||
		u.BillingCacheCreationTokens != 20 || u.BillingOutputTokens != 50 {
		t.Errorf("notification billing usage = %#v", u)
	}
	if u.ContextSnapshotTokens != 1020 || u.ContextSnapshotPeakTokens != 1020 || u.ContextSnapshotAvgTokens != 1020 {
		t.Errorf("notification context snapshot = %#v", u)
	}
	if u.ToolResultBytes != 9000 {
		t.Errorf("tool_result_bytes = %d, want 9000", u.ToolResultBytes)
	}
	if last.Task.Summary == "" || last.Task.Status != "completed" {
		t.Errorf("notification = %#v", last.Task)
	}
	// Progress agent frames expose the same billing/call split.
	var foundAgent bool
	for _, ev := range events {
		if ev.Kind != types.StreamEventTaskProgress || ev.Task == nil {
			continue
		}
		for _, p := range ev.Task.WorkflowProgress {
			if p["type"] == "workflow_agent" && p["state"] == "done" {
				foundAgent = true
				if p["apiCalls"] != 1 || p["billingCacheHitTokens"] != 900 || p["contextSnapshotTokens"] != 1020 || p["toolResultBytes"] != 9000 {
					t.Errorf("progress agent fields = %#v", p)
				}
			}
		}
	}
	if !foundAgent {
		t.Errorf("no done workflow_agent progress frame found")
	}
}
