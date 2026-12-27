package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropic/claude-go/pkg/contextasm"
	"github.com/anthropic/claude-go/pkg/dynworkflow"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// WorkflowToolName is the Claude-compatible dynamic workflow tool name.
const WorkflowToolName = "Workflow"

const (
	workflowTaskType         = "local_workflow"
	workflowProgressThrottle = 200 * time.Millisecond
	workflowMaxPromptPreview = 600
	workflowMaxResultPreview = 1200
	workflowMaxErrorPreview  = 600
	workflowMaxToolSummary   = 400
	// workflowMaxToolResultChars caps each tool result inside workflow
	// subagents. Larger payloads spill to a content-addressed artifact and the
	// model sees a path + summary instead of blowing up its context window.
	workflowMaxToolResultChars = 8192
)

var (
	workflowRunIDRe   = regexp.MustCompile(`^wf_[a-z0-9-]{6,}$`)
	workflowNameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	workflowCwdSlugRe = regexp.MustCompile(`[^A-Za-z0-9]`)
	workflowSafeSegRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,200}$`)
)

// WorkflowTool implements Claude Code's dynamic workflow capability: an embedded
// JavaScript script orchestrates subagents through agent()/parallel()/pipeline().
type WorkflowTool struct {
	runAgent    RunAgentFunc
	toolProfile string
}

// NewWorkflowTool creates the Workflow tool backed by the same nested agent
// runner used by Agent/delegate_task (streaming path with final-text result).
func NewWorkflowTool(runFn RunAgentFunc) *WorkflowTool {
	return &WorkflowTool{runAgent: runFn}
}

// NewWorkflowToolWithProfile creates the Workflow tool for a parent session
// with a known tool profile. Workflow subagents inherit that profile so a
// coding session's agents keep Read/Bash/StrReplace instead of falling back to
// the chat profile in hosts whose nested runner infers profiles heuristically.
func NewWorkflowToolWithProfile(runFn RunAgentFunc, toolProfile string) *WorkflowTool {
	return &WorkflowTool{runAgent: runFn, toolProfile: strings.TrimSpace(toolProfile)}
}

var _ tool.Tool = (*WorkflowTool)(nil)

func (t *WorkflowTool) Name() string { return WorkflowToolName }

func (t *WorkflowTool) Description() string {
	return `Run a dynamic workflow: a JavaScript script that orchestrates subagents with deterministic control flow.
Use it for parallel research, multi-stage pipelines, fan-out/fan-in, or repetitive work across many files where you want structured progress.

The script MUST begin with a pure-literal meta object:
  export const meta = {
    name: 'my-workflow',
    description: 'One-line description',
    phases: [{ title: 'Scan', detail: 'optional' }, { title: 'Verify' }]
  }

Script globals:
- agent(prompt, opts?) -> Promise<string|object|null>: run a subagent. opts: { label, phase, schema, model, effort, isolation: 'worktree', agentType }. With schema (JSON Schema object) the agent must return validated JSON matching it. Returns null if the subagent fails.
- parallel(thunks) -> Promise<any[]>: run thunks concurrently and wait for all (barrier). Failures resolve to null.
- pipeline(items, ...stages) -> Promise<any[]>: run each item through stages independently; stage callbacks receive (prev, originalItem, index). A throw drops that item to null.
- phase(title): mark the current progress phase. log(message): emit a progress narrator line.
- args: the tool's args value verbatim. budget: { total, spent(), remaining() }.
- workflow(nameOrRef, args?): run a nested saved workflow or { scriptPath }; one level of nesting only.

Constraints: no TypeScript syntax, no Node APIs; Date.now(), Math.random() and argless new Date() throw.
Always structure independent work with parallel() or pipeline() and keep each agent's prompt self-contained.
Each agent runs in the session cwd; use isolation: 'worktree' only when agents write files in parallel.

Lean agent guidance (reduces token burn without changing budgets/concurrency/models):
- Make each agent short-lived and single-purpose: one page/module/check per agent, <=3-4 relevant files, target ~35-40K context. Split broad audits into per-item agents instead of one long agent.
- Keep tool outputs small: Read with offset/limit (<=150 lines), prefer rg -l / rg -n -m and codeintel over cat or whole-file dumps. Tool results above 8KB are automatically spilled to a content-addressed artifact (path + summary are returned).
- Compute global facts (counts, file lists, grep hits) once in deterministic script code/codeintel/args and pass the small result to agents; forbid agents from re-counting the same project-wide numbers.
- Use a static COMMON prompt prefix shared verbatim by agents, and request compact structured results (schema with a short summary + file:line evidence + TODOs).
- For long work, stop at ~60-70K context or ~60 tool calls and return a 2-5KB handoff; loop the next agent with only that handoff state (plus original task) instead of accumulating one giant transcript.

Provide one of script, name (saved workflow under .claude/workflows/<name>.js or ~/.claude/workflows/<name>.js), or scriptPath.
To resume an interrupted run, pass resumeFromRunId (wf_...) plus scriptPath or the same script.`
}

func (t *WorkflowTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"script": {"type": "string", "description": "JavaScript workflow source (<=512KB), starting with export const meta = {...}."},
			"name": {"type": "string", "description": "Saved workflow name (looked up under .claude/workflows and ~/.claude/workflows)."},
			"args": {"description": "Arguments exposed to the script as the args global (any JSON value)."},
			"scriptPath": {"type": "string", "description": "Path to a workflow script file; takes precedence over script and name."},
			"resumeFromRunId": {"type": "string", "description": "Run ID (wf_...) of a previous workflow run to resume from."}
		}
	}`)
}

func (t *WorkflowTool) IsReadOnly(_ json.RawMessage) bool { return false }

func (t *WorkflowTool) IsConcurrencySafe(_ json.RawMessage) bool { return false }

func (t *WorkflowTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolContext) *types.PermissionResult {
	return nil
}

type workflowInput struct {
	Script          string          `json:"script"`
	Name            string          `json:"name"`
	Args            json.RawMessage `json:"args"`
	ScriptPath      string          `json:"scriptPath"`
	ResumeFromRunID string          `json:"resumeFromRunId"`
}

// Call executes the workflow. Subagent progress and lifecycle are streamed as
// Claude-compatible task_started / task_progress / task_notification frames.
func (t *WorkflowTool) Call(ctx context.Context, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var in workflowInput
	if err := json.Unmarshal(input, &in); err != nil {
		return &tool.ToolResult{Content: fmt.Sprintf("Workflow input parse error: %v", err), IsError: true}, nil
	}
	if t.runAgent == nil {
		return &tool.ToolResult{Content: "Workflow runner is not configured", IsError: true}, nil
	}

	cwd := ""
	if tctx != nil {
		cwd = strings.TrimSpace(tctx.Cwd)
	}
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}

	sessionID := ""
	toolUseID := ""
	parentID := types.AgentID("")
	if tctx != nil {
		sessionID = strings.TrimSpace(tctx.SessionID)
		toolUseID = strings.TrimSpace(tctx.ToolUseID)
		parentID = tctx.AgentID
	}

	resumeFrom := strings.TrimSpace(in.ResumeFromRunID)
	if resumeFrom != "" && !workflowRunIDRe.MatchString(resumeFrom) {
		return &tool.ToolResult{Content: "Workflow input error: resumeFromRunId must match ^wf_[a-z0-9-]{6,}$", IsError: true}, nil
	}
	resumeDir, rerr := findWorkflowResumeDir(cwd, sessionID, resumeFrom)
	if rerr != nil {
		return &tool.ToolResult{Content: fmt.Sprintf("Workflow resume error: %v", rerr), IsError: true}, nil
	}

	scriptPathIn := strings.TrimSpace(in.ScriptPath)
	nameIn := strings.TrimSpace(in.Name)
	scriptIn := in.Script
	script := ""
	switch {
	case scriptPathIn != "":
		p := scriptPathIn
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		src, err := readWorkflowScriptFile(p)
		if err != nil {
			return &tool.ToolResult{Content: fmt.Sprintf("Workflow scriptPath error: %v", err), IsError: true}, nil
		}
		script = src
	case strings.TrimSpace(scriptIn) != "":
		script = scriptIn
	case nameIn != "":
		src, err := resolveSavedWorkflow(cwd, nameIn)
		if err != nil {
			return &tool.ToolResult{Content: fmt.Sprintf("Workflow name error: %v", err), IsError: true}, nil
		}
		script = src
	default:
		return &tool.ToolResult{Content: "Workflow input error: provide one of script, name, or scriptPath", IsError: true}, nil
	}
	if len(script) > dynworkflow.MaxScriptBytes {
		return &tool.ToolResult{Content: fmt.Sprintf("Workflow input error: script too large (%d bytes, max %d)", len(script), dynworkflow.MaxScriptBytes), IsError: true}, nil
	}
	script = strings.TrimPrefix(script, "\ufeff")
	meta, err := dynworkflow.ParseMeta(script)
	if err != nil {
		return &tool.ToolResult{Content: fmt.Sprintf("Workflow script error: %v", err), IsError: true}, nil
	}

	argsSet := false
	var argsVal any
	if len(bytes.TrimSpace(in.Args)) > 0 {
		argsSet = true
		if err := json.Unmarshal(in.Args, &argsVal); err != nil {
			return &tool.ToolResult{Content: fmt.Sprintf("Workflow input error: args is not valid JSON: %v", err), IsError: true}, nil
		}
	}

	runID := dynworkflow.GenerateRunID()
	taskID := dynworkflow.GenerateTaskID()
	transcriptDir := workflowTranscriptDir(cwd, sessionID, runID)

	desc := strings.TrimSpace(meta.Description)
	if desc == "" {
		desc = meta.Name
	}
	scriptFile := filepath.Join(transcriptDir, "script.js")
	emitter := &workflowTaskEmitter{
		emit:          types.StreamEmitterFromContext(ctx),
		toolUseID:     toolUseID,
		taskID:        taskID,
		runID:         runID,
		description:   desc,
		workflowName:  meta.Name,
		script:        script,
		transcriptDir: transcriptDir,
		start:         time.Now(),
		meta:          meta,
	}
	emitter.emitStarted()

	// The workflow itself is the parent of every subagent it launches.
	runCtx := withSubagentDepth(ctx, SubagentDepth(ctx)+1)
	readCache := tool.NewToolReadCache()
	var workflowCompactions atomic.Int64
	var workflowContextAsm contextasm.RunStats
	var workflowRuntime workflowRuntimeStats
	runOpts := dynworkflow.Options{
		Script:          script,
		Args:            argsVal,
		ArgsSet:         argsSet,
		RunID:           runID,
		TaskID:          taskID,
		TranscriptDir:   transcriptDir,
		Cwd:             cwd,
		ResumeDir:       resumeDir,
		RunAgent:        t.workflowAgentFunc(cwd, parentID, meta.Name, runID, readCache, &workflowCompactions, &workflowContextAsm, &workflowRuntime),
		OnProgress:      emitter.emitProgressCallback,
		ResolveWorkflow: func(_ context.Context, name string) (string, error) { return resolveSavedWorkflow(cwd, name) },
	}

	res, runErr := dynworkflow.Run(runCtx, runOpts)
	status := "failed"
	errText := ""
	if res != nil {
		status = res.Status
		if status == "" {
			status = "failed"
		}
		errText = res.Error
		resultSnap := res.Snapshot
		emitter.emitProgress(resultSnap, true)
	} else {
		errText = ""
	}
	if runErr != nil && errText == "" {
		errText = runErr.Error()
	}
	if res == nil && ctx.Err() != nil {
		status = "stopped"
		if errText == "" {
			errText = ctx.Err().Error()
		}
	}
	durationMs := time.Since(emitter.start).Milliseconds()
	toolUses, toolResultBytes := 0, 0
	usage := types.UsageStats{}
	if res != nil {
		usage = types.NormalizeUsageStats(res.TotalTokens, res.Usage)
		toolUses = res.ToolUses
		toolResultBytes = res.ToolResultBytes
		if res.Duration > 0 {
			durationMs = res.Duration.Milliseconds()
		}
	}
	// Safe process metadata for the webapp engine observation panel. It
	// deliberately excludes prompts, scripts, results and logs.
	finalSnap := emitter.lastSnapshot()
	if res != nil {
		finalSnap = res.Snapshot
	}
	writeWorkflowRunMetadata(transcriptDir, workflowRunMetadata{
		runID:        runID,
		taskID:       taskID,
		workflowName: meta.Name,
		description:  desc,
		status:       status,
		startedAt:    emitter.start.UnixMilli(),
		finishedAt:   emitter.start.Add(time.Duration(durationMs) * time.Millisecond).UnixMilli(),
		durationMs:   durationMs,
		phaseMeta:    meta.Phases,
		snapshot:     finalSnap,
		toolUses:     toolUses,
		toolBytes:    toolResultBytes,
		usage:        usage,
		compactions:  int(workflowCompactions.Load()),
		readCache:    readCache.Stats(),
		contextAsm:   workflowContextAsm.Snapshot(),
		runtimeStats: workflowRuntime.Snapshot(),
	})

	output := ""
	if res != nil && runErr == nil && status == "completed" {
		output = formatWorkflowOutput(res)
	}
	outputFile := ""
	if transcriptDir != "" && status == "completed" && output != "" {
		p := filepath.Join(transcriptDir, "output.txt")
		if werr := os.WriteFile(p, []byte(output), 0o644); werr == nil {
			outputFile = p
		}
	}
	summary := workflowFinalSummary(status, res, output, errText, desc)
	emitter.emitNotification(status, summary, usage, toolUses, toolResultBytes, durationMs, outputFile)

	receipt := fmt.Sprintf("Workflow launched in background. Task ID: %s\nSummary: %s\nTranscript dir: %s\nScript file: %s\nRun ID: %s",
		taskID, desc, transcriptDir, scriptFile, runID)
	var b strings.Builder
	b.WriteString(receipt)
	if runErr != nil || status != "completed" {
		b.WriteString("\n\nWorkflow failed: ")
		if errText != "" {
			b.WriteString(errText)
		} else {
			b.WriteString(status)
		}
		return &tool.ToolResult{Content: b.String(), IsError: true}, nil
	}
	b.WriteString("\n\nResult:\n")
	b.WriteString(output)
	return &tool.ToolResult{Content: b.String()}, nil
}

func workflowFinalSummary(status string, res *dynworkflow.Result, output, errText, desc string) string {
	if status == "completed" {
		if res != nil && res.Snapshot.Summary != "" && res.Snapshot.Summary != res.Meta.Name {
			return res.Snapshot.Summary
		}
		if output != "" {
			return clipWorkflowText(output, 400)
		}
		return desc + " completed"
	}
	if status == "stopped" {
		if errText != "" {
			return clipWorkflowText(errText, 400)
		}
		return "Workflow stopped"
	}
	if errText != "" {
		return clipWorkflowText(errText, 400)
	}
	return "Workflow failed"
}

// workflowRunMetadata is the whitelisted process summary persisted as
// <transcriptDir>/run.json. It contains only lifecycle/timing/counts; raw
// prompts, scripts, results, previews and logs are intentionally absent.
type workflowRunMetadata struct {
	runID        string
	taskID       string
	workflowName string
	description  string
	status       string
	startedAt    int64
	finishedAt   int64
	durationMs   int64
	phaseMeta    []dynworkflow.PhaseMeta
	snapshot     dynworkflow.Snapshot
	toolUses     int
	toolBytes    int
	usage        types.UsageStats
	compactions  int
	readCache    tool.ReadCacheStats
	contextAsm   contextasm.RunStats
	runtimeStats workflowRuntimeSnapshot
}

type workflowRunPhaseMeta struct {
	Index  int    `json:"index"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
}

type workflowRunAgentMeta struct {
	AgentID         string           `json:"agentId"`
	Label           string           `json:"label"`
	PhaseIndex      int              `json:"phaseIndex,omitempty"`
	PhaseTitle      string           `json:"phaseTitle,omitempty"`
	Model           string           `json:"model,omitempty"`
	State           string           `json:"state"`
	Attempt         int              `json:"attempt,omitempty"`
	QueuedAt        int64            `json:"queuedAt,omitempty"`
	StartedAt       int64            `json:"startedAt,omitempty"`
	FinishedAt      int64            `json:"finishedAt,omitempty"`
	DurationMs      int64            `json:"durationMs,omitempty"`
	ToolCalls       int              `json:"toolCalls"`
	ToolResultBytes int              `json:"toolResultBytes,omitempty"`
	Usage           types.UsageStats `json:"usage,omitempty"`
	Error           string           `json:"error,omitempty"`
}

type workflowRunMetaFile struct {
	Schema               string                        `json:"schema"`
	RunID                string                        `json:"runId"`
	TaskID               string                        `json:"taskId"`
	WorkflowName         string                        `json:"workflowName"`
	Description          string                        `json:"description,omitempty"`
	Status               string                        `json:"status"`
	StartedAt            int64                         `json:"startedAt"`
	FinishedAt           int64                         `json:"finishedAt"`
	DurationMs           int64                         `json:"durationMs"`
	DefaultModel         string                        `json:"defaultModel,omitempty"`
	AgentCount           int                           `json:"agentCount"`
	TotalToolCalls       int                           `json:"totalToolCalls"`
	TotalToolResultBytes int                           `json:"totalToolResultBytes,omitempty"`
	Compactions          int                           `json:"compactions,omitempty"`
	ReadCache            tool.ReadCacheStats           `json:"readCache"`
	ContextAssembler     contextasm.RunStats           `json:"contextAssembler,omitempty"`
	PrefixFreeze         workflowPrefixFreezeStats     `json:"prefixFreeze"`
	AutoHandoffs         workflowAutoHandoffStats      `json:"autoHandoffs"`
	WorkingState         workflowWorkingStateStats     `json:"workingState"`
	RunawayGuard         workflowRunawayStats          `json:"runawayGuard"`
	GoalContinuation     workflowGoalContinuationStats `json:"goalContinuation"`
	Phases               []workflowRunPhaseMeta        `json:"phases"`
	Agents               []workflowRunAgentMeta        `json:"agents"`
	Usage                types.UsageStats              `json:"usage,omitempty"`
}

func writeWorkflowRunMetadata(dir string, m workflowRunMetadata) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	phaseByIndex := map[int]string{}
	for _, p := range m.phaseMeta {
		if p.Title != "" {
			phaseByIndex[len(phaseByIndex)+1] = p.Title
		}
	}
	phases := make([]workflowRunPhaseMeta, 0, len(m.phaseMeta))
	for _, p := range m.snapshot.Phases {
		phases = append(phases, workflowRunPhaseMeta{Index: p.Index, Title: p.Title, Detail: p.Detail})
		phaseByIndex[p.Index] = p.Title
	}
	if len(phases) == 0 {
		for i, p := range m.phaseMeta {
			phases = append(phases, workflowRunPhaseMeta{Index: i + 1, Title: p.Title, Detail: p.Detail})
			phaseByIndex[i+1] = p.Title
		}
	}
	agents := make([]workflowRunAgentMeta, 0, len(m.snapshot.Agents))
	defaultModel := ""
	for _, a := range m.snapshot.Agents {
		u := types.NormalizeUsageStats(a.Tokens, a.Usage)
		title := a.PhaseTitle
		if title == "" && a.PhaseIndex > 0 {
			title = phaseByIndex[a.PhaseIndex]
		}
		if defaultModel == "" && a.Model != "" {
			defaultModel = a.Model
		}
		agents = append(agents, workflowRunAgentMeta{
			AgentID:         a.ID,
			Label:           a.Label,
			PhaseIndex:      a.PhaseIndex,
			PhaseTitle:      title,
			Model:           a.Model,
			State:           a.State,
			Attempt:         a.Attempt,
			QueuedAt:        a.QueuedAt,
			StartedAt:       a.StartedAt,
			FinishedAt:      a.FinishedAt,
			DurationMs:      a.DurationMs,
			ToolCalls:       a.ToolCalls,
			ToolResultBytes: a.ToolResultBytes,
			Usage:           u,
			Error:           clipWorkflowText(a.Error, 300),
		})
	}
	f := workflowRunMetaFile{
		Schema:               "claude-go.workflow.run/v1",
		RunID:                m.runID,
		TaskID:               m.taskID,
		WorkflowName:         m.workflowName,
		Description:          m.description,
		Status:               m.status,
		StartedAt:            m.startedAt,
		FinishedAt:           m.finishedAt,
		DurationMs:           m.durationMs,
		DefaultModel:         defaultModel,
		AgentCount:           len(agents),
		TotalToolCalls:       m.toolUses,
		TotalToolResultBytes: m.toolBytes,
		Compactions:          m.compactions,
		ReadCache:            m.readCache,
		ContextAssembler:     m.contextAsm,
		PrefixFreeze:         m.runtimeStats.PrefixFreeze,
		AutoHandoffs:         m.runtimeStats.AutoHandoffs,
		WorkingState:         m.runtimeStats.WorkingState,
		RunawayGuard:         m.runtimeStats.RunawayGuard,
		GoalContinuation:     m.runtimeStats.GoalContinuation,
		Phases:               phases,
		Agents:               agents,
		Usage:                types.NormalizeUsageStats(m.usage.TotalTokens, m.usage),
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	tmp := filepath.Join(dir, "run.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, filepath.Join(dir, "run.json"))
}

func formatWorkflowOutput(res *dynworkflow.Result) string {
	if s, ok := res.Value.(string); ok {
		return s
	}
	raw := bytes.TrimSpace(res.RawJSON)
	if len(raw) == 0 || string(raw) == "null" {
		if res.Value == nil {
			return "null"
		}
	}
	var pretty bytes.Buffer
	if len(raw) > 0 && json.Indent(&pretty, raw, "", "  ") == nil {
		return pretty.String()
	}
	return string(raw)
}

func (t *WorkflowTool) workflowAgentFunc(cwd string, parentID types.AgentID, workflowName, runID string, readCache *tool.ToolReadCache, compactions *atomic.Int64, contextAsm *contextasm.RunStats, runtimeObs *workflowRuntimeStats) dynworkflow.AgentFunc {
	return func(ctx context.Context, prompt string, opts dynworkflow.AgentOptions) (dynworkflow.AgentResult, error) {
		runCwd := cwd
		var cleanup func()
		if opts.Isolation == "worktree" {
			wt, cl, err := createWorkflowWorktree(ctx, cwd)
			if err != nil {
				return dynworkflow.AgentResult{}, fmt.Errorf("worktree isolation failed: %w", err)
			}
			runCwd = wt
			cleanup = cl
		}
		if cleanup != nil {
			defer cleanup()
		}

		var (
			mu            sync.Mutex
			liveTools     int
			liveToolBytes int
			liveUsage     types.UsageStats
			seenUsageMsgs = make(map[string]struct{})
		)
		snapshotEvent := func(kind, toolName, summary string) dynworkflow.AgentEvent {
			return dynworkflow.AgentEvent{
				Kind:            kind,
				ToolName:        toolName,
				ToolSummary:     summary,
				Tokens:          liveUsage.TotalTokens,
				ToolUses:        liveTools,
				ToolResultBytes: liveToolBytes,
				Usage:           liveUsage,
			}
		}
		forward := types.StreamEmitter(nil)
		if opts.OnEvent != nil {
			forward = func(ev types.StreamEvent) {
				mu.Lock()
				switch ev.Kind {
				case types.StreamEventToolStart:
					liveTools++
					ae := snapshotEvent("tool_start", ev.ToolName, clipWorkflowText(ev.ToolInput, workflowMaxToolSummary))
					mu.Unlock()
					opts.OnEvent(ae)
					return
				case types.StreamEventToolDone:
					if ev.ToolResultBytes > 0 {
						liveToolBytes += ev.ToolResultBytes
					} else {
						liveToolBytes += len(ev.ToolResult)
					}
					ae := snapshotEvent("tool_done", ev.ToolName, "")
					mu.Unlock()
					opts.OnEvent(ae)
					return
				case types.StreamEventMessageDone:
					if ev.Message != nil && ev.Message.Usage != nil {
						dup := false
						if id := ev.Message.UUID; id != "" {
							if _, ok := seenUsageMsgs[id]; ok {
								dup = true
							} else {
								seenUsageMsgs[id] = struct{}{}
							}
						}
						if !dup {
							liveUsage.AddCall(ev.Message.Usage)
						}
					}
					ae := snapshotEvent("message", "", "")
					mu.Unlock()
					opts.OnEvent(ae)
					return
				case types.StreamEventError:
					msg := "subagent error"
					if ev.Error != nil {
						msg = ev.Error.Error()
					}
					ae := snapshotEvent("status", "", clipWorkflowText(msg, workflowMaxToolSummary))
					mu.Unlock()
					opts.OnEvent(ae)
					return
				default:
					mu.Unlock()
				}
			}
		}

		spillDir := filepath.Join(cwd, ".claude-go", "artifacts", "prompts")
		if abs, err := filepath.Abs(spillDir); err == nil {
			spillDir = abs
		}
		var (
			captured   NestedStreamResult
			hasCapture bool
		)
		runOpts := RunOptions{
			SubagentType:       opts.AgentType,
			Model:              opts.Model,
			ParentID:           parentID,
			Cwd:                runCwd,
			ToolProfile:        t.toolProfile,
			OnEvent:            forward,
			ReturnFinalText:    true,
			MaxToolResultChars: workflowMaxToolResultChars,
			MetricsWorkflow:    workflowName,
			MetricsRole:        workflowMetricRole(opts.Label),
			MetricsSource:      "dynamic_workflow",
			MetricsPurpose:     runID,
			ReadCache:          readCache,
			ContextAssemble:    true,
			ContextAssembleOptions: contextasm.Options{
				SpillDir: spillDir,
			},
			FreezePrefix:     true,
			AutoHandoff:      true,
			WorkingState:     true,
			RunawayGuard:     true,
			GoalContinuation: true,
			OnResult: func(res NestedStreamResult) {
				captured = res
				hasCapture = true
			},
		}
		// Force the streaming path even for a single agent with no progress
		// listener so metrics/transcript are captured uniformly.
		if runOpts.OnEvent == nil {
			runOpts.OnEvent = func(types.StreamEvent) {}
		}
		text, err := t.runAgent(ctx, prompt, runOpts)
		out := dynworkflow.AgentResult{Text: text}
		if hasCapture {
			if captured.Compactions > 0 && compactions != nil {
				compactions.Add(int64(captured.Compactions))
			}
			if captured.ContextAssembly != nil && contextAsm != nil {
				contextAsm.Add(captured.ContextAssembly)
			}
			if runtimeObs != nil {
				runtimeObs.AddResult(captured)
			}
			out.Usage = types.NormalizeUsageStats(captured.Tokens, captured.Usage)
			out.Tokens = out.Usage.TotalTokens
			out.ToolUses = captured.ToolUses
			out.ToolResultBytes = captured.ToolResultBytes
			out.Transcript = captured.Transcript
			if err == nil && captured.Err != nil {
				err = captured.Err
			}
			if err == nil {
				out.Text = captured.Text
			}
		}
		if err != nil {
			return out, err
		}
		return out, nil
	}
}

// ---------------------------------------------------------------------------
// Task frame emitter
// ---------------------------------------------------------------------------

type workflowTaskEmitter struct {
	emit          types.StreamEmitter
	toolUseID     string
	taskID        string
	runID         string
	description   string
	workflowName  string
	script        string
	transcriptDir string
	start         time.Time
	meta          *dynworkflow.Meta

	mu           sync.Mutex
	lastProgress time.Time
	lastSnap     dynworkflow.Snapshot
}

func (e *workflowTaskEmitter) emitTask(kind types.StreamEventKind, task *types.TaskStreamEvent) {
	if e == nil || e.emit == nil || task == nil {
		return
	}
	e.emit(types.StreamEvent{Kind: kind, Task: task})
}

func (e *workflowTaskEmitter) emitStarted() {
	if e == nil {
		return
	}
	e.emitTask(types.StreamEventTaskStarted, &types.TaskStreamEvent{
		TaskID:         e.taskID,
		Description:    e.description,
		TaskType:       workflowTaskType,
		WorkflowName:   e.workflowName,
		Prompt:         e.script,
		TranscriptDir:  e.transcriptDir,
		RunID:          e.runID,
		ToolUseID:      e.toolUseID,
		SubagentType:   "workflow",
		IsBackgrounded: false,
	})
}

func (e *workflowTaskEmitter) emitProgressCallback(snap dynworkflow.Snapshot) {
	e.emitProgress(snap, false)
}

func (e *workflowTaskEmitter) lastSnapshot() dynworkflow.Snapshot {
	if e == nil {
		return dynworkflow.Snapshot{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastSnap
}

func (e *workflowTaskEmitter) emitProgress(snap dynworkflow.Snapshot, force bool) {
	if e == nil {
		return
	}
	now := time.Now()
	e.mu.Lock()
	e.lastSnap = snap
	if e.emit == nil {
		e.mu.Unlock()
		return
	}
	if !force && !e.lastProgress.IsZero() && now.Sub(e.lastProgress) < workflowProgressThrottle {
		e.mu.Unlock()
		return
	}
	e.lastProgress = now
	e.mu.Unlock()

	usage := types.NormalizeUsageStats(snap.TotalTokens, snap.Usage)
	taskUsage := &types.TaskUsage{
		TotalTokens:     usage.TotalTokens,
		ToolUses:        snap.TotalToolUse,
		ToolResultBytes: snap.TotalToolResultBytes,
		DurationMs:      now.Sub(e.start).Milliseconds(),
	}
	taskUsage.ApplyUsageStats(usage)
	task := &types.TaskStreamEvent{
		TaskID:           e.taskID,
		Description:      e.description,
		TaskType:         workflowTaskType,
		WorkflowName:     e.workflowName,
		Summary:          snap.Summary,
		TranscriptDir:    e.transcriptDir,
		RunID:            e.runID,
		ToolUseID:        e.toolUseID,
		SubagentType:     "workflow",
		Usage:            taskUsage,
		WorkflowProgress: workflowSnapshotProgress(snap),
	}
	e.emitTask(types.StreamEventTaskProgress, task)
}

func (e *workflowTaskEmitter) emitNotification(status, summary string, usage types.UsageStats, tools, toolResultBytes int, durationMs int64, outputFile string) {
	if e == nil || e.emit == nil {
		return
	}
	usage = types.NormalizeUsageStats(usage.TotalTokens, usage)
	taskUsage := &types.TaskUsage{
		TotalTokens:     usage.TotalTokens,
		ToolUses:        tools,
		ToolResultBytes: toolResultBytes,
		DurationMs:      durationMs,
	}
	taskUsage.ApplyUsageStats(usage)
	e.emitTask(types.StreamEventTaskNotification, &types.TaskStreamEvent{
		TaskID:        e.taskID,
		Description:   e.description,
		TaskType:      workflowTaskType,
		WorkflowName:  e.workflowName,
		Status:        status,
		Summary:       summary,
		Usage:         taskUsage,
		OutputFile:    outputFile,
		TranscriptDir: e.transcriptDir,
		RunID:         e.runID,
		ToolUseID:     e.toolUseID,
	})
}

func workflowSnapshotProgress(snap dynworkflow.Snapshot) []map[string]any {
	out := make([]map[string]any, 0, len(snap.Phases)+len(snap.Agents))
	for _, p := range snap.Phases {
		m := map[string]any{
			"type":  "workflow_phase",
			"index": p.Index,
			"title": p.Title,
		}
		if p.Detail != "" {
			m["detail"] = p.Detail
		}
		out = append(out, m)
	}
	for _, a := range snap.Agents {
		u := types.NormalizeUsageStats(a.Tokens, a.Usage)
		m := map[string]any{
			"type":       "workflow_agent",
			"agentId":    a.ID,
			"id":         a.ID,
			"label":      a.Label,
			"state":      a.State,
			"attempt":    a.Attempt,
			"tokens":     u.TotalTokens,
			"toolCalls":  a.ToolCalls,
			"durationMs": a.DurationMs,
		}
		if a.ToolResultBytes > 0 {
			m["toolResultBytes"] = a.ToolResultBytes
		}
		if u.APICalls > 0 {
			m["apiCalls"] = u.APICalls
		}
		if u.CacheMissTokens > 0 {
			m["billingCacheMissTokens"] = u.CacheMissTokens
		}
		if u.CacheHitTokens > 0 {
			m["billingCacheHitTokens"] = u.CacheHitTokens
		}
		if u.CacheCreationTokens > 0 {
			m["billingCacheCreationTokens"] = u.CacheCreationTokens
		}
		if u.OutputTokens > 0 {
			m["billingOutputTokens"] = u.OutputTokens
		}
		if u.ContextSnapshotTokens > 0 {
			m["contextSnapshotTokens"] = u.ContextSnapshotTokens
		}
		if u.ContextSnapshotPeakTokens > 0 {
			m["contextSnapshotPeakTokens"] = u.ContextSnapshotPeakTokens
		}
		if u.ContextSnapshotAvgTokens > 0 {
			m["contextSnapshotAvgTokens"] = u.ContextSnapshotAvgTokens
		}
		if a.PhaseIndex > 0 {
			m["phaseIndex"] = a.PhaseIndex
		}
		if a.PhaseTitle != "" {
			m["phaseTitle"] = a.PhaseTitle
		}
		if a.Model != "" {
			m["model"] = a.Model
		}
		if a.PromptPreview != "" {
			m["promptPreview"] = a.PromptPreview
		}
		if a.LastToolName != "" {
			m["lastToolName"] = a.LastToolName
		}
		if a.LastToolSummary != "" {
			m["lastToolSummary"] = a.LastToolSummary
		}
		if a.QueuedAt > 0 {
			m["queuedAt"] = a.QueuedAt
		}
		if a.StartedAt > 0 {
			m["startedAt"] = a.StartedAt
		}
		if a.LastProgressAt > 0 {
			m["lastProgressAt"] = a.LastProgressAt
		}
		if a.ResultPreview != "" {
			m["resultPreview"] = a.ResultPreview
		}
		if a.Error != "" {
			m["error"] = a.Error
		}
		out = append(out, m)
	}
	return out
}

// ---------------------------------------------------------------------------
// Paths, saved workflows, resume and worktree helpers
// ---------------------------------------------------------------------------

func workflowTranscriptDir(cwd, sessionID, runID string) string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return filepath.Join(cwd, ".claude-go", "workflows", runID)
	}
	slug := workflowCwdSlugRe.ReplaceAllString(cwd, "-")
	sid := sessionID
	if sid == "" || !workflowSafeSegRe.MatchString(sid) {
		sid = "default"
	}
	return filepath.Join(home, ".claude", "projects", slug, sid, "subagents", "workflows", runID)
}

// workflowMetricRole encodes the agent's label into the LLM metrics role tag so
// token accounting can group by workflow -> run (MetricsPurpose) -> agent
// (role suffix). It is metrics-only and never fed back into engine Role.
func workflowMetricRole(label string) string {
	label = strings.TrimSpace(label)
	if label == "" {
		return "workflow-agent"
	}
	if rs := []rune(label); len(rs) > 120 {
		label = string(rs[:120])
	}
	return "workflow-agent:" + label
}

func readWorkflowScriptFile(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return "", fmt.Errorf("%s is a directory", path)
	}
	if st.Size() > dynworkflow.MaxScriptBytes {
		return "", fmt.Errorf("script too large (%d bytes, max %d)", st.Size(), dynworkflow.MaxScriptBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func resolveSavedWorkflow(cwd, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("empty workflow name")
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) || !workflowNameRe.MatchString(name) {
		return "", fmt.Errorf("invalid workflow name %q", name)
	}
	type base struct{ dir string }
	var bases []base
	if cwd != "" {
		bases = append(bases, base{filepath.Join(cwd, ".claude", "workflows")})
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		bases = append(bases, base{filepath.Join(home, ".claude", "workflows")})
	}
	candidates := []string{name, name + ".js", name + ".md"}
	for _, b := range bases {
		for _, cand := range candidates {
			p := filepath.Join(b.dir, cand)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return readWorkflowScriptFile(p)
			}
		}
	}
	return "", fmt.Errorf("saved workflow %q not found under .claude/workflows", name)
}

func findWorkflowResumeDir(cwd, sessionID, runID string) (string, error) {
	if runID == "" {
		return "", nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("cannot locate resume run %s: home directory unavailable", runID)
	}
	projectsDir := filepath.Join(home, ".claude", "projects")
	if sessionID != "" && workflowSafeSegRe.MatchString(sessionID) {
		slug := workflowCwdSlugRe.ReplaceAllString(cwd, "-")
		p := filepath.Join(projectsDir, slug, sessionID, "subagents", "workflows", runID)
		if workflowRunDirExists(p) {
			return p, nil
		}
	}
	matches, _ := filepath.Glob(filepath.Join(projectsDir, "*", "*", "subagents", "workflows", runID))
	for _, p := range matches {
		if workflowRunDirExists(p) {
			return p, nil
		}
	}
	return "", fmt.Errorf("resume run %s not found under %s", runID, projectsDir)
}

func workflowRunDirExists(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, "journal.jsonl"))
	return err == nil && !st.IsDir()
}

func createWorkflowWorktree(ctx context.Context, cwd string) (string, func(), error) {
	if strings.TrimSpace(cwd) == "" {
		cwd = "."
	}
	out, err := exec.CommandContext(ctx, "git", "-C", cwd, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", nil, fmt.Errorf("not a git repository: %w", err)
	}
	root := strings.TrimSpace(string(out))
	base, err := os.MkdirTemp("", "claude-go-wf-wt-")
	if err != nil {
		return "", nil, err
	}
	wt := filepath.Join(base, "wt")
	add := exec.CommandContext(ctx, "git", "-C", root, "worktree", "add", "--detach", wt, "HEAD")
	if out, err := add.CombinedOutput(); err != nil {
		_ = os.RemoveAll(base)
		return "", nil, fmt.Errorf("git worktree add: %v: %s", err, strings.TrimSpace(string(out)))
	}
	cleanup := func() {
		// Auto-remove only an unchanged worktree; dirty trees are kept for the caller.
		status := exec.Command("git", "-C", wt, "status", "--porcelain")
		if sout, serr := status.Output(); serr == nil && strings.TrimSpace(string(sout)) == "" {
			_ = exec.Command("git", "-C", root, "worktree", "remove", "--force", wt).Run()
			_ = os.RemoveAll(base)
		}
	}
	return wt, cleanup, nil
}

func clipWorkflowText(s string, max int) string {
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
