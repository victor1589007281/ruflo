package remotecontrol

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/anthropic/claude-go/pkg/dynworkflow"
	"github.com/anthropic/claude-go/pkg/types"
)

// ---------------------------------------------------------------------------
// Task activity (Dynamic Workflow / background tasks) persisted in /rc/state.
//
// 形状对齐 webapp activityView().tasks[] 与前端 rcTasksFromActivity():
//   - 任务顶层字段 snake_case；
//   - workflow.agents 直接 spread 进前端 RcWorkflowAgent，字段用 camelCase；
//   - workflow.updated_at / phases / done 与 activityView 一致。
// ---------------------------------------------------------------------------

const (
	maxActivityTasks      = 50
	maxActivityPhases     = 100
	maxActivityAgents     = 300
	maxActivityResultChar = 64_000
)

type PhaseActivity struct {
	Index  int    `json:"index"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
}

type AgentActivity struct {
	ID                         string `json:"id"`
	Label                      string `json:"label,omitempty"`
	PhaseIndex                 int    `json:"phaseIndex,omitempty"`
	PhaseTitle                 string `json:"phaseTitle,omitempty"`
	Model                      string `json:"model,omitempty"`
	State                      string `json:"state"`
	StartedAt                  int64  `json:"startedAt,omitempty"`
	QueuedAt                   int64  `json:"queuedAt,omitempty"`
	LastProgressAt             int64  `json:"lastProgressAt,omitempty"`
	Attempt                    int    `json:"attempt,omitempty"`
	PromptPreview              string `json:"promptPreview,omitempty"`
	LastToolName               string `json:"lastToolName,omitempty"`
	LastToolSummary            string `json:"lastToolSummary,omitempty"`
	Tokens                     int    `json:"tokens,omitempty"` // cumulative billing total
	ToolCalls                  int    `json:"toolCalls,omitempty"`
	ToolResultBytes            int    `json:"toolResultBytes,omitempty"`
	DurationMs                 int64  `json:"durationMs,omitempty"`
	APICalls                   int    `json:"apiCalls,omitempty"`
	BillingCacheMissTokens     int    `json:"billingCacheMissTokens,omitempty"`
	BillingCacheHitTokens      int    `json:"billingCacheHitTokens,omitempty"`
	BillingCacheCreationTokens int    `json:"billingCacheCreationTokens,omitempty"`
	BillingOutputTokens        int    `json:"billingOutputTokens,omitempty"`
	ContextSnapshotTokens      int    `json:"contextSnapshotTokens,omitempty"`
	ContextSnapshotPeakTokens  int    `json:"contextSnapshotPeakTokens,omitempty"`
	ContextSnapshotAvgTokens   int    `json:"contextSnapshotAvgTokens,omitempty"`
	ResultPreview              string `json:"resultPreview,omitempty"`
	Error                      string `json:"error,omitempty"`
}

type WorkflowActivity struct {
	Name      string          `json:"name"`
	Phases    []PhaseActivity `json:"phases"`
	Agents    []AgentActivity `json:"agents"`
	UpdatedAt int64           `json:"updated_at,omitempty"`
	Done      bool            `json:"done"`
}

type TaskActivity struct {
	ID                         string            `json:"id"`
	Description                string            `json:"description"`
	Status                     string            `json:"status"`
	StartedAt                  int64             `json:"started_at,omitempty"`
	DurationMs                 int64             `json:"duration_ms,omitempty"`
	OutputFile                 string            `json:"output_file,omitempty"`
	ToolUses                   int               `json:"tool_uses,omitempty"`
	TotalTokens                int               `json:"total_tokens,omitempty"` // cumulative billing total
	APICalls                   int               `json:"api_calls,omitempty"`
	BillingCacheMissTokens     int               `json:"billing_cache_miss_tokens,omitempty"`
	BillingCacheHitTokens      int               `json:"billing_cache_hit_tokens,omitempty"`
	BillingCacheCreationTokens int               `json:"billing_cache_creation_tokens,omitempty"`
	BillingOutputTokens        int               `json:"billing_output_tokens,omitempty"`
	ToolResultBytes            int               `json:"tool_result_bytes,omitempty"`
	ContextSnapshotTokens      int               `json:"context_snapshot_tokens,omitempty"`
	ContextSnapshotPeakTokens  int               `json:"context_snapshot_peak_tokens,omitempty"`
	ContextSnapshotAvgTokens   int               `json:"context_snapshot_avg_tokens,omitempty"`
	TaskType                   string            `json:"task_type,omitempty"`
	WorkflowName               string            `json:"workflow_name,omitempty"`
	SubagentType               string            `json:"subagent_type,omitempty"`
	SpawnDepth                 int               `json:"spawn_depth,omitempty"`
	IsBackgrounded             bool              `json:"is_backgrounded,omitempty"`
	ToolUseID                  string            `json:"tool_use_id,omitempty"`
	HasResult                  bool              `json:"has_result,omitempty"`
	ResultKind                 string            `json:"result_kind,omitempty"`
	Summary                    string            `json:"summary,omitempty"`
	Result                     string            `json:"result,omitempty"`
	Workflow                   *WorkflowActivity `json:"workflow,omitempty"`
	// TranscriptDir / RunID 是结果与子 agent transcript 端点的定位信息（webapp 忽略额外字段）。
	TranscriptDir string `json:"transcript_dir,omitempty"`
	RunID         string `json:"run_id,omitempty"`
}

type ActivityState struct {
	Busy      bool           `json:"busy"`
	Tasks     []TaskActivity `json:"tasks"`
	Summary   string         `json:"summary,omitempty"`
	UpdatedAt int64          `json:"updated_at,omitempty"`
}

// applyTaskUsage copies a task frame usage object into the activity row.
// total_tokens and billing_* are cumulative billing; context_snapshot_* is a
// per-call prompt context size and is stored separately (never summed).
func applyTaskUsage(t *TaskActivity, u map[string]any) {
	if t == nil || u == nil {
		return
	}
	if v, ok := asInt(u["total_tokens"]); ok {
		t.TotalTokens = v
	}
	if v, ok := asInt(u["tool_uses"]); ok {
		t.ToolUses = v
	}
	if v, ok := asInt64(u["duration_ms"]); ok {
		t.DurationMs = v
	}
	if v, ok := asInt(u["api_calls"]); ok {
		t.APICalls = v
	}
	if v, ok := asInt(u["billing_cache_miss_tokens"]); ok {
		t.BillingCacheMissTokens = v
	}
	if v, ok := asInt(u["billing_cache_hit_tokens"]); ok {
		t.BillingCacheHitTokens = v
	}
	if v, ok := asInt(u["billing_cache_creation_tokens"]); ok {
		t.BillingCacheCreationTokens = v
	}
	if v, ok := asInt(u["billing_output_tokens"]); ok {
		t.BillingOutputTokens = v
	}
	if v, ok := asInt(u["tool_result_bytes"]); ok {
		t.ToolResultBytes = v
	}
	if v, ok := asInt(u["context_snapshot_tokens"]); ok {
		t.ContextSnapshotTokens = v
	}
	if v, ok := asInt(u["context_snapshot_peak_tokens"]); ok {
		t.ContextSnapshotPeakTokens = v
	}
	if v, ok := asInt(u["context_snapshot_avg_tokens"]); ok {
		t.ContextSnapshotAvgTokens = v
	}
}

func isTaskFrameType(msgType string) bool {
	switch msgType {
	case MsgTaskStarted, MsgTaskProgress, MsgTaskNotification:
		return true
	}
	return false
}

// TaskStreamFields converts a typed TaskStreamEvent into canonical frame fields
// (snake_case per the RC wire contract).
func TaskStreamFields(ev types.StreamEvent) (string, map[string]any, bool) {
	if ev.Task == nil {
		return "", nil, false
	}
	var typ string
	switch ev.Kind {
	case types.StreamEventTaskStarted:
		typ = MsgTaskStarted
	case types.StreamEventTaskProgress:
		typ = MsgTaskProgress
	case types.StreamEventTaskNotification:
		typ = MsgTaskNotification
	default:
		return "", nil, false
	}
	raw, err := json.Marshal(ev.Task)
	if err != nil {
		return "", nil, false
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return "", nil, false
	}
	return typ, fields, true
}

func ensureActivity(s *PersistedState) *ActivityState {
	if s.Activity.Tasks == nil {
		s.Activity.Tasks = []TaskActivity{}
	}
	return &s.Activity
}

// ApplyTaskFrameToState merges one canonical task_* frame into persisted state.
// It is idempotent and safe to replay (used by both live emit and ingest fallback).
func ApplyTaskFrameToState(s *PersistedState, msgType string, fields map[string]any, nowMs int64) {
	if s == nil || fields == nil {
		return
	}
	switch msgType {
	case MsgTaskStarted:
		applyTaskStarted(s, fields, nowMs)
	case MsgTaskProgress:
		applyTaskProgress(s, fields, nowMs)
	case MsgTaskNotification:
		applyTaskNotification(s, fields, nowMs)
	}
}

func applyTaskStarted(s *PersistedState, f map[string]any, nowMs int64) {
	act := ensureActivity(s)
	id := asString(f["task_id"])
	if id == "" {
		return
	}
	idx := findTaskIndex(act.Tasks, id)
	var t *TaskActivity
	if idx >= 0 {
		cur := &act.Tasks[idx]
		// 与 webapp rcApplyTask 一致：已终态的任务忽略重复 started。
		if cur.Status != "" && cur.Status != "running" {
			return
		}
		t = cur
	} else {
		act.Tasks = append(act.Tasks, TaskActivity{
			ID:        id,
			Status:    "running",
			StartedAt: nowMs,
		})
		t = &act.Tasks[len(act.Tasks)-1]
	}
	if v := asString(f["description"]); v != "" {
		t.Description = v
	}
	if v := asString(f["task_type"]); v != "" {
		t.TaskType = v
	}
	if v := asString(f["workflow_name"]); v != "" {
		t.WorkflowName = v
	}
	if v := asString(f["subagent_type"]); v != "" {
		t.SubagentType = v
	}
	if v, ok := asInt(f["spawn_depth"]); ok {
		t.SpawnDepth = v
	}
	if v, ok := f["is_backgrounded"].(bool); ok {
		t.IsBackgrounded = v
	}
	if v := asString(f["tool_use_id"]); v != "" {
		t.ToolUseID = v
	}
	applyTaskLocator(t, f)
	if t.StartedAt == 0 {
		t.StartedAt = nowMs
	}
	t.Status = "running"
	if isWorkflowTask(t) {
		ensureWorkflowTask(t)
		if wf := t.Workflow; wf != nil {
			if wf.Name == "" {
				wf.Name = t.WorkflowName
			}
			if len(wf.Phases) == 0 {
				if phases := extractWorkflowPhasesFromPrompt(asString(f["prompt"])); len(phases) > 0 {
					wf.Phases = phases
				}
			}
			if wf.UpdatedAt == 0 {
				wf.UpdatedAt = nowMs
			}
		}
	}
	trimActivityTasks(act)
}

func applyTaskProgress(s *PersistedState, f map[string]any, nowMs int64) {
	act := ensureActivity(s)
	id := asString(f["task_id"])
	if id == "" {
		return
	}
	t := findOrCreateTask(act, id, f, nowMs)
	if t == nil {
		return
	}
	if v := asString(f["description"]); v != "" {
		t.Description = v
	}
	if v := asString(f["workflow_name"]); v != "" {
		t.WorkflowName = v
	}
	if v := asString(f["task_type"]); v != "" {
		t.TaskType = v
	}
	applyTaskLocator(t, f)
	if u, ok := f["usage"].(map[string]any); ok {
		applyTaskUsage(t, u)
	}
	if v := asString(f["summary"]); v != "" {
		t.Summary = v
	}
	// 事件可能在判定 workflow 之前到达；带 workflow_progress 即视为 workflow。
	if isWorkflowTask(t) || f["workflow_progress"] != nil {
		if isWorkflowTask(t) {
			t.ResultKind = "workflow"
			t.HasResult = true
		}
		ensureWorkflowTask(t)
		wf := t.Workflow
		if wf != nil {
			if wf.Name == "" {
				wf.Name = t.WorkflowName
			}
			applyWorkflowProgress(wf, f["workflow_progress"], nowMs)
			wf.UpdatedAt = nowMs
		}
	}
	if st := asString(f["status"]); st == "completed" || st == "failed" || st == "stopped" || st == "interrupted" {
		t.Status = st
		if t.Workflow != nil {
			markWorkflowActivityTerminal(t.Workflow, st, nowMs)
		}
	}
	trimActivityTasks(act)
}

func applyTaskNotification(s *PersistedState, f map[string]any, nowMs int64) {
	act := ensureActivity(s)
	id := asString(f["task_id"])
	if id == "" {
		return
	}
	t := findOrCreateTask(act, id, f, nowMs)
	if t == nil {
		return
	}
	if v := asString(f["description"]); v != "" && t.Description == "" {
		t.Description = v
	}
	if v := asString(f["task_type"]); v != "" {
		t.TaskType = v
	}
	if v := asString(f["workflow_name"]); v != "" {
		t.WorkflowName = v
	}
	applyTaskLocator(t, f)
	if v := asString(f["output_file"]); v != "" {
		t.OutputFile = v
	}
	status := asString(f["status"])
	if status == "" {
		status = "completed"
	}
	t.Status = status
	if u, ok := f["usage"].(map[string]any); ok {
		applyTaskUsage(t, u)
	}
	if v := asString(f["summary"]); v != "" {
		t.Summary = v
		t.Result = clipTaskResult(v)
	}
	if t.DurationMs == 0 && t.StartedAt > 0 && nowMs >= t.StartedAt {
		t.DurationMs = nowMs - t.StartedAt
	}
	if isWorkflowTask(t) {
		t.ResultKind = "workflow"
		t.HasResult = true
		ensureWorkflowTask(t)
		if t.Workflow != nil {
			markWorkflowActivityTerminal(t.Workflow, status, nowMs)
			t.Workflow.UpdatedAt = nowMs
		}
	} else if t.ResultKind == "" {
		t.ResultKind = taskKindOf(t)
		if t.Result != "" {
			t.HasResult = true
		}
	}
	trimActivityTasks(act)
}

// MarkRunningTasksTerminal ends any task still running when a turn finalizes.
// Workflows run synchronously inside the turn, so a leftover running task is an
// orphan whose notification never arrived.
func MarkRunningTasksTerminal(s *PersistedState, status string, nowMs int64) {
	if s == nil || len(s.Activity.Tasks) == 0 {
		return
	}
	if status == "" {
		status = "stopped"
	}
	for i := range s.Activity.Tasks {
		t := &s.Activity.Tasks[i]
		if t.Status != "running" && t.Status != "queued" && t.Status != "" {
			continue
		}
		t.Status = status
		if t.DurationMs == 0 && t.StartedAt > 0 && nowMs >= t.StartedAt {
			t.DurationMs = nowMs - t.StartedAt
		}
		if t.Workflow != nil {
			markWorkflowActivityTerminal(t.Workflow, status, nowMs)
			t.Workflow.UpdatedAt = nowMs
		}
	}
}

func isWorkflowTask(t *TaskActivity) bool {
	if t == nil {
		return false
	}
	if strings.EqualFold(t.TaskType, "local_workflow") {
		return true
	}
	if t.WorkflowName != "" || t.Workflow != nil {
		return true
	}
	return false
}

func taskKindOf(t *TaskActivity) string {
	if t == nil {
		return ""
	}
	if isWorkflowTask(t) {
		return "workflow"
	}
	tt := strings.ToLower(t.TaskType)
	if tt == "local_agent" || t.SubagentType != "" || t.SpawnDepth > 0 {
		if t.SubagentType != "" || t.SpawnDepth >= 1 {
			return "subagent"
		}
		return "agent"
	}
	return ""
}

func ensureWorkflowTask(t *TaskActivity) {
	if t.Workflow == nil {
		t.Workflow = &WorkflowActivity{
			Name:   t.WorkflowName,
			Phases: []PhaseActivity{},
			Agents: []AgentActivity{},
		}
	}
	if t.Workflow.Phases == nil {
		t.Workflow.Phases = []PhaseActivity{}
	}
	if t.Workflow.Agents == nil {
		t.Workflow.Agents = []AgentActivity{}
	}
	t.ResultKind = "workflow"
	t.HasResult = true
}

func findTaskIndex(tasks []TaskActivity, id string) int {
	for i := range tasks {
		if tasks[i].ID == id {
			return i
		}
	}
	return -1
}

func findOrCreateTask(act *ActivityState, id string, f map[string]any, nowMs int64) *TaskActivity {
	if idx := findTaskIndex(act.Tasks, id); idx >= 0 {
		return &act.Tasks[idx]
	}
	t := TaskActivity{
		ID:        id,
		Status:    "running",
		StartedAt: nowMs,
	}
	if v := asString(f["description"]); v != "" {
		t.Description = v
	}
	if v := asString(f["task_type"]); v != "" {
		t.TaskType = v
	}
	if v := asString(f["workflow_name"]); v != "" {
		t.WorkflowName = v
	}
	if v := asString(f["subagent_type"]); v != "" {
		t.SubagentType = v
	}
	if v := asString(f["tool_use_id"]); v != "" {
		t.ToolUseID = v
	}
	applyTaskLocator(&t, f)
	act.Tasks = append(act.Tasks, t)
	trimActivityTasks(act)
	idx := findTaskIndex(act.Tasks, id)
	if idx < 0 {
		return nil
	}
	return &act.Tasks[idx]
}

func applyTaskLocator(t *TaskActivity, f map[string]any) {
	if t == nil || f == nil {
		return
	}
	if v := asString(f["transcript_dir"]); v != "" {
		t.TranscriptDir = v
	}
	if v := asString(f["run_id"]); v != "" {
		t.RunID = v
	}
}

func trimActivityTasks(act *ActivityState) {
	for len(act.Tasks) > maxActivityTasks {
		drop := -1
		for i := range act.Tasks {
			if act.Tasks[i].Status != "running" && act.Tasks[i].Status != "queued" {
				drop = i
				break
			}
		}
		if drop < 0 {
			drop = 0
		}
		act.Tasks = append(act.Tasks[:drop], act.Tasks[drop+1:]...)
	}
}

func applyWorkflowProgress(wf *WorkflowActivity, raw any, nowMs int64) {
	list, ok := raw.([]any)
	if !ok {
		if typed, ok2 := raw.([]map[string]any); ok2 {
			list = make([]any, len(typed))
			for i, m := range typed {
				list[i] = m
			}
		} else {
			return
		}
	}
	for _, item := range list {
		p, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch asString(p["type"]) {
		case "workflow_phase":
			idx64, ok := asInt64(p["index"])
			if !ok {
				continue
			}
			idx := int(idx64)
			if idx < 0 || idx > maxActivityPhases {
				continue
			}
			title := clipRunes(asString(p["title"]), 200)
			if title == "" {
				title = "阶段 " + itoa(idx+1)
			}
			detail := clipRunes(asString(p["detail"]), 600)
			found := false
			for i := range wf.Phases {
				if wf.Phases[i].Index == idx {
					wf.Phases[i].Title = title
					wf.Phases[i].Detail = detail
					found = true
					break
				}
			}
			if !found && len(wf.Phases) < maxActivityPhases {
				wf.Phases = append(wf.Phases, PhaseActivity{Index: idx, Title: title, Detail: detail})
			}
		case "workflow_agent":
			id := asString(p["agentId"])
			if id == "" {
				id = asString(p["id"])
			}
			if id == "" {
				id = "agent-" + itoa(len(wf.Agents)+1)
			}
			id = clipRunes(id, 120)
			ai := -1
			for i := range wf.Agents {
				if wf.Agents[i].ID == id {
					ai = i
					break
				}
			}
			if ai < 0 && len(wf.Agents) >= maxActivityAgents {
				continue
			}
			var a AgentActivity
			if ai >= 0 {
				a = wf.Agents[ai]
			} else {
				a = AgentActivity{ID: id, State: "queued"}
			}
			if v, exists := p["label"]; exists && v != nil {
				a.Label = clipRunes(asString(v), 240)
			}
			if v, ok := asInt(p["phaseIndex"]); ok {
				a.PhaseIndex = v
			}
			if v, exists := p["phaseTitle"]; exists && v != nil {
				a.PhaseTitle = clipRunes(asString(v), 200)
			}
			if v, exists := p["model"]; exists && v != nil {
				a.Model = clipRunes(asString(v), 120)
			}
			if v := asString(p["state"]); v != "" {
				terminal := a.State == "done" || a.State == "error" || a.State == "stopped"
				if !terminal || v == "done" || v == "error" || v == "stopped" {
					a.State = v
				}
			}
			if v, ok := asInt64(p["startedAt"]); ok && v > 0 {
				a.StartedAt = v
			}
			if v, ok := asInt64(p["queuedAt"]); ok && v > 0 {
				a.QueuedAt = v
			}
			if v, ok := asInt64(p["lastProgressAt"]); ok && v > 0 {
				a.LastProgressAt = v
			}
			if v, ok := asInt(p["attempt"]); ok {
				a.Attempt = v
			}
			if v, ok := p["promptPreview"].(string); ok {
				a.PromptPreview = clipRunes(v, 600)
			}
			if v, ok := p["lastToolName"].(string); ok {
				a.LastToolName = clipRunes(v, 120)
			}
			if v, ok := p["lastToolSummary"].(string); ok {
				a.LastToolSummary = clipRunes(v, 400)
			}
			if v, ok := asInt(p["tokens"]); ok {
				a.Tokens = v
			}
			if v, ok := asInt(p["toolCalls"]); ok {
				a.ToolCalls = v
			}
			if v, ok := asInt(p["toolResultBytes"]); ok {
				a.ToolResultBytes = v
			}
			if v, ok := asInt(p["apiCalls"]); ok {
				a.APICalls = v
			}
			if v, ok := asInt(p["billingCacheMissTokens"]); ok {
				a.BillingCacheMissTokens = v
			}
			if v, ok := asInt(p["billingCacheHitTokens"]); ok {
				a.BillingCacheHitTokens = v
			}
			if v, ok := asInt(p["billingCacheCreationTokens"]); ok {
				a.BillingCacheCreationTokens = v
			}
			if v, ok := asInt(p["billingOutputTokens"]); ok {
				a.BillingOutputTokens = v
			}
			if v, ok := asInt(p["contextSnapshotTokens"]); ok {
				a.ContextSnapshotTokens = v
			}
			if v, ok := asInt(p["contextSnapshotPeakTokens"]); ok {
				a.ContextSnapshotPeakTokens = v
			}
			if v, ok := asInt(p["contextSnapshotAvgTokens"]); ok {
				a.ContextSnapshotAvgTokens = v
			}
			if v, ok := asInt64(p["durationMs"]); ok {
				a.DurationMs = v
			}
			if v, ok := p["resultPreview"].(string); ok {
				a.ResultPreview = clipRunes(v, 1200)
			}
			if v, ok := p["error"].(string); ok {
				a.Error = clipRunes(v, 600)
			}
			if ai >= 0 {
				wf.Agents[ai] = a
			} else {
				wf.Agents = append(wf.Agents, a)
			}
		}
	}
	sort.SliceStable(wf.Phases, func(i, j int) bool { return wf.Phases[i].Index < wf.Phases[j].Index })
	if wf.UpdatedAt == 0 {
		wf.UpdatedAt = nowMs
	}
}

func markWorkflowActivityTerminal(wf *WorkflowActivity, status string, nowMs int64) {
	if wf == nil {
		return
	}
	wf.Done = true
	end := "error"
	switch status {
	case "completed":
		end = "done"
	case "stopped", "interrupted":
		end = "stopped"
	}
	for i := range wf.Agents {
		switch wf.Agents[i].State {
		case "done", "error", "stopped":
		default:
			wf.Agents[i].State = end
		}
	}
	wf.UpdatedAt = nowMs
}

func extractWorkflowPhasesFromPrompt(prompt string) []PhaseActivity {
	if strings.TrimSpace(prompt) == "" {
		return nil
	}
	meta, err := dynworkflow.ParseMeta(prompt)
	if err != nil || meta == nil || len(meta.Phases) == 0 {
		return nil
	}
	out := make([]PhaseActivity, 0, len(meta.Phases))
	for i, p := range meta.Phases {
		if i >= maxActivityPhases {
			break
		}
		out = append(out, PhaseActivity{Index: i + 1, Title: clipRunes(p.Title, 200), Detail: clipRunes(p.Detail, 600)})
	}
	return out
}

func clipTaskResult(s string) string {
	if len([]rune(s)) <= maxActivityResultChar {
		return s
	}
	return string([]rune(s)[:maxActivityResultChar]) + "\n…(结果过长已截断)"
}

func clipRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func asString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	}
	return ""
}

func asInt(v any) (int, bool) {
	n, ok := asInt64(v)
	return int(n), ok
}

func asInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case float32:
		return int64(t), true
	case int:
		return int64(t), true
	case int64:
		return t, true
	case int32:
		return int64(t), true
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return n, true
		}
	}
	return 0, false
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [24]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
