package dynworkflow

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
)

const (
	defaultMaxAgents = 1000
	defaultMaxItems  = 4096
	agentCapMessage  = "workflow lifetime agent limit exceeded"
)

type sharedRun struct {
	sem             chan struct{}
	maxAgents       int64
	maxItems        int
	budgetTotal     int64
	tokens          atomic.Int64
	agentCount      atomic.Int64
	resolveWorkflow func(ctx context.Context, name string) (string, error)
}

type mainResult struct {
	OK      bool
	Payload string
}

type agentSpec struct {
	prompt     string
	label      string
	phaseIndex int
	phaseTitle string
	model      string
	effort     string
	isolation  string
	agentType  string
	schema     map[string]any
	key        string
}

type runner struct {
	opts      Options
	meta      *Meta
	runID     string
	taskID    string
	ctx       context.Context
	cancel    context.CancelFunc
	shared    *sharedRun
	depth     int
	loop      *eventloop.EventLoop
	vmMu      sync.Mutex
	vm        *goja.Runtime
	mainCh    chan mainResult
	tracker   *tracker
	artifacts *artifactWriter
	progress  sync.Mutex
	finished  atomic.Bool
	wg        sync.WaitGroup

	resumeEntries []resumeEntry
	resumeActive  bool
	resumePos     int
	cachedAgents  int
	seq           int
	childSeq      int
	startedAt     time.Time
}

// GenerateRunID returns a new Claude-compatible workflow run id (wf_...).
func GenerateRunID() string { return "wf_" + randomHex(6) }

// GenerateTaskID returns a new background task id (w...).
func GenerateTaskID() string { return "w" + randomHex(6) }

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		// Extremely unlikely; fall back to time-based bytes (still non-empty).
		t := time.Now().UnixNano()
		for i := range buf {
			buf[i] = byte(t >> (8 * (i % 8)))
		}
	}
	return hex.EncodeToString(buf)
}

// Run executes a dynamic workflow script until it resolves or ctx is canceled.
func Run(ctx context.Context, opts Options) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.RunID == "" {
		opts.RunID = GenerateRunID()
	}
	if opts.TaskID == "" {
		opts.TaskID = GenerateTaskID()
	}
	maxConc := opts.MaxConcurrency
	if maxConc <= 0 {
		n := runtime.NumCPU() - 2
		if n < 1 {
			n = 1
		}
		if n > 16 {
			n = 16
		}
		maxConc = n
	}
	maxAgents := opts.MaxAgents
	if maxAgents <= 0 {
		maxAgents = defaultMaxAgents
	}
	maxItems := opts.MaxItems
	if maxItems <= 0 {
		maxItems = defaultMaxItems
	}
	shared := &sharedRun{
		sem:             make(chan struct{}, maxConc),
		maxAgents:       int64(maxAgents),
		maxItems:        maxItems,
		budgetTotal:     opts.BudgetTotal,
		resolveWorkflow: opts.ResolveWorkflow,
	}
	if opts.BudgetSpentInitial > 0 {
		shared.tokens.Store(opts.BudgetSpentInitial)
	}
	return runInternal(ctx, opts, shared, 0)
}

func runInternal(parentCtx context.Context, opts Options, shared *sharedRun, depth int) (*Result, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if err := parentCtx.Err(); err != nil {
		return nil, err
	}
	meta, err := ParseMeta(opts.Script)
	if err != nil {
		return nil, err
	}
	runID := opts.RunID
	if runID == "" {
		runID = GenerateRunID()
	}
	taskID := opts.TaskID
	if taskID == "" {
		taskID = GenerateTaskID()
	}
	artifacts, err := newArtifactWriter(opts.TranscriptDir, opts.Script, runID, taskID)
	if err != nil {
		return nil, err
	}
	var resumeEntries []resumeEntry
	if strings.TrimSpace(opts.ResumeDir) != "" {
		entries, err := loadResumeJournal(opts.ResumeDir)
		if err != nil {
			artifacts.close()
			return nil, err
		}
		resumeEntries = entries
	}

	ctx, cancel := context.WithCancel(parentCtx)
	r := &runner{
		opts:          opts,
		meta:          meta,
		runID:         runID,
		taskID:        taskID,
		ctx:           ctx,
		cancel:        cancel,
		shared:        shared,
		depth:         depth,
		mainCh:        make(chan mainResult, 1),
		tracker:       newTracker(meta, shared),
		artifacts:     artifacts,
		resumeEntries: resumeEntries,
		resumeActive:  len(resumeEntries) > 0,
		startedAt:     time.Now(),
	}
	defer cancel()

	r.emitProgress()
	loop := eventloop.NewEventLoop(eventloop.EnableConsole(false))
	r.loop = loop
	loop.Start()

	queued := loop.RunOnLoop(func(rt *goja.Runtime) {
		r.vmMu.Lock()
		r.vm = rt
		r.vmMu.Unlock()
		if r.finished.Load() {
			return
		}
		if err := r.setupRuntime(rt); err != nil {
			if !r.finished.Load() && r.ctx.Err() == nil {
				r.sendMain(false, "workflow setup failed: "+err.Error())
			}
			return
		}
		if r.finished.Load() || r.ctx.Err() != nil {
			return
		}
		if err := r.runScript(rt); err != nil {
			if !r.finished.Load() && r.ctx.Err() == nil {
				r.sendMain(false, "workflow script failed to start: "+err.Error())
			}
		}
	})
	if !queued {
		r.finished.Store(true)
		loop.Terminate()
		artifacts.close()
		return nil, fmt.Errorf("dynworkflow: event loop rejected script launch")
	}

	select {
	case <-parentCtx.Done():
		r.finished.Store(true)
		r.cancel()
		r.interrupt(parentCtx.Err())
		r.tracker.finishAllActive(nowMs(), "stopped")
		loop.Terminate()
		r.waitAgents(5 * time.Second)
		artifacts.close()
		snap := r.tracker.setDone("stopped")
		r.emitProgressSnapshot(snap)
		res := r.buildResult(snap, "stopped", nil, nil, parentCtx.Err().Error())
		return res, parentCtx.Err()

	case mr := <-r.mainCh:
		r.finished.Store(true)
		r.cancel()
		r.waitAgents(5 * time.Second)
		r.tracker.finishAllActive(nowMs(), "stopped")
		loop.Terminate()
		artifacts.close()
		if mr.OK {
			raw := json.RawMessage(strings.TrimSpace(mr.Payload))
			if len(raw) == 0 {
				raw = json.RawMessage("null")
			}
			var val any
			if err := json.Unmarshal(raw, &val); err != nil {
				msg := fmt.Sprintf("workflow result is not valid JSON: %v", err)
				snap := r.tracker.setDone("failed")
				r.emitProgressSnapshot(snap)
				res := r.buildResult(snap, "failed", nil, raw, msg)
				return res, errors.New(msg)
			}
			snap := r.tracker.setDone("completed")
			r.emitProgressSnapshot(snap)
			res := r.buildResult(snap, "completed", val, raw, "")
			return res, nil
		}
		msg := strings.TrimSpace(mr.Payload)
		if msg == "" {
			msg = "workflow failed"
		}
		snap := r.tracker.setDone("failed")
		r.emitProgressSnapshot(snap)
		res := r.buildResult(snap, "failed", nil, json.RawMessage("null"), msg)
		return res, errors.New(msg)
	}
}

func (r *runner) buildResult(snap Snapshot, status string, val any, raw json.RawMessage, errText string) *Result {
	if len(raw) == 0 {
		raw = json.RawMessage("null")
	}
	return &Result{
		Meta:            r.meta,
		RunID:           r.runID,
		TaskID:          r.taskID,
		TranscriptDir:   r.opts.TranscriptDir,
		Status:          status,
		Value:           val,
		RawJSON:         append(json.RawMessage(nil), raw...),
		Error:           errText,
		TotalTokens:     snap.TotalTokens,
		ToolUses:        snap.TotalToolUse,
		ToolResultBytes: snap.TotalToolResultBytes,
		Usage:           snap.Usage,
		AgentCount:      len(snap.Agents),
		Duration:        time.Since(r.startedAt),
		Snapshot:        snap,
		CachedAgents:    r.cachedAgents,
	}
}

func (r *runner) waitAgents(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (r *runner) interrupt(reason error) {
	r.vmMu.Lock()
	vm := r.vm
	r.vmMu.Unlock()
	if vm != nil {
		vm.Interrupt(reason)
	}
}

func (r *runner) rt() *goja.Runtime {
	r.vmMu.Lock()
	defer r.vmMu.Unlock()
	return r.vm
}

func (r *runner) sendMain(ok bool, payload string) {
	select {
	case r.mainCh <- mainResult{OK: ok, Payload: payload}:
	default:
	}
}

func (r *runner) setupRuntime(rt *goja.Runtime) error {
	// Ensure no Node-like host globals are exposed.
	for _, name := range []string{"require", "process", "console", "module", "exports", "__filename", "__dirname"} {
		_ = rt.Set(name, goja.Undefined())
	}
	_ = rt.Set("__wfMaxItemsLocal", r.shared.maxItems)
	_ = rt.Set("__wfBudgetTotal", r.shared.budgetTotal)
	for name, fn := range map[string]any{
		"__wfAgentStart":    r.nativeAgentStart,
		"__wfPhase":         r.nativePhase,
		"__wfLog":           r.nativeLog,
		"__wfBudgetSpent":   r.nativeBudgetSpent,
		"__wfResolveMain":   r.nativeResolveMain,
		"__wfWorkflowStart": r.nativeWorkflowStart,
	} {
		if err := rt.Set(name, fn); err != nil {
			return fmt.Errorf("install runtime bridge %s: %w", name, err)
		}
	}
	if _, err := rt.RunString(workflowPrelude); err != nil {
		return fmt.Errorf("install workflow prelude: %w", err)
	}
	if r.opts.ArgsSet {
		if r.opts.Args == nil {
			_ = rt.Set("args", goja.Null())
		} else {
			_ = rt.Set("args", rt.ToValue(r.opts.Args))
		}
	} else {
		_ = rt.Set("args", goja.Undefined())
	}
	return nil
}

func (r *runner) runScript(rt *goja.Runtime) error {
	_, err := rt.RunString(buildExecSource(r.opts.Script))
	return err
}

func (r *runner) emitProgress() {
	r.emitProgressSnapshot(r.tracker.snapshot())
}

func (r *runner) emitProgressSnapshot(s Snapshot) {
	if r.opts.OnProgress == nil {
		return
	}
	r.progress.Lock()
	defer r.progress.Unlock()
	r.opts.OnProgress(s)
}

func (r *runner) deliver(id string, ok bool, payload string) {
	if r.finished.Load() || r.loop == nil {
		return
	}
	r.loop.RunOnLoop(func(rt *goja.Runtime) {
		if r.finished.Load() {
			return
		}
		fn, okFn := goja.AssertFunction(rt.Get("__wfDeliver"))
		if !okFn {
			return
		}
		_, _ = fn(goja.Undefined(), rt.ToValue(id), rt.ToValue(ok), rt.ToValue(payload))
	})
}

func (r *runner) deliverWorkflow(id string, ok bool, payload string) {
	if r.finished.Load() || r.loop == nil {
		return
	}
	r.loop.RunOnLoop(func(rt *goja.Runtime) {
		if r.finished.Load() {
			return
		}
		fn, okFn := goja.AssertFunction(rt.Get("__wfWorkflowDeliver"))
		if !okFn {
			return
		}
		_, _ = fn(goja.Undefined(), rt.ToValue(id), rt.ToValue(ok), rt.ToValue(payload))
	})
}

// ---------------------------------------------------------------------------
// Native bridges
// ---------------------------------------------------------------------------

func (r *runner) nativeAgentStart(call goja.FunctionCall) goja.Value {
	rt := r.rt()
	if rt == nil {
		return goja.Undefined()
	}
	fail := func(msg string) goja.Value {
		return rt.ToValue(map[string]any{"error": msg})
	}
	arg0 := call.Argument(0)
	if goja.IsUndefined(arg0) || goja.IsNull(arg0) {
		return fail("agent() prompt must be a string")
	}
	prompt, ok := arg0.Export().(string)
	if !ok {
		return fail("agent() prompt must be a string")
	}
	if strings.TrimSpace(prompt) == "" {
		return fail("agent() prompt must be a non-empty string")
	}
	var rawOpts map[string]any
	arg1 := call.Argument(1)
	if !goja.IsUndefined(arg1) && !goja.IsNull(arg1) {
		exp := arg1.Export()
		m, ok := exp.(map[string]any)
		if !ok {
			return fail("agent() options must be an object")
		}
		rawOpts = m
	}
	optString := func(key string) (string, error) {
		v, exists := rawOpts[key]
		if !exists || v == nil {
			return "", nil
		}
		s, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("agent() option %q must be a string", key)
		}
		return s, nil
	}
	label, err := optString("label")
	if err != nil {
		return fail(err.Error())
	}
	phaseOpt, err := optString("phase")
	if err != nil {
		return fail(err.Error())
	}
	model, err := optString("model")
	if err != nil {
		return fail(err.Error())
	}
	effort, err := optString("effort")
	if err != nil {
		return fail(err.Error())
	}
	isolation, err := optString("isolation")
	if err != nil {
		return fail(err.Error())
	}
	agentType, err := optString("agentType")
	if err != nil {
		return fail(err.Error())
	}
	if effort != "" {
		switch effort {
		case "low", "medium", "high", "xhigh", "max":
		default:
			return fail(fmt.Sprintf("agent() option effort must be one of low, medium, high, xhigh, max (got %q)", effort))
		}
	}
	if isolation != "" && isolation != "worktree" {
		return fail(fmt.Sprintf("agent() option isolation must be \"worktree\" (got %q)", isolation))
	}
	var schema map[string]any
	if rawSchema, exists := rawOpts["schema"]; exists && rawSchema != nil {
		sm, ok := rawSchema.(map[string]any)
		if !ok {
			return fail("agent() option schema must be a JSON Schema object")
		}
		canon, err := canonicalizeSchema(sm)
		if err != nil {
			return fail("agent() option schema: " + err.Error())
		}
		if err := ValidateRootSchema(canon); err != nil {
			return fail("agent() option schema is invalid: " + err.Error())
		}
		schema = canon
	}
	key := agentCallKey(prompt, label, phaseOpt, model, effort, isolation, agentType, schema)

	// Resume: longest unchanged prefix of agent() calls replays from journal.
	if r.resumeActive {
		if r.resumePos < len(r.resumeEntries) {
			entry := r.resumeEntries[r.resumePos]
			if entry.Key == key {
				r.resumePos++
				return r.startCachedAgent(rt, prompt, label, phaseOpt, model, schema, entry)
			}
		}
		r.resumeActive = false
	}

	// Budget check (hard ceiling).
	if r.shared.budgetTotal > 0 && r.shared.tokens.Load() >= r.shared.budgetTotal {
		return fail(fmt.Sprintf("workflow token budget exhausted (%d/%d tokens)", r.shared.tokens.Load(), r.shared.budgetTotal))
	}
	// Lifetime agent cap.
	n := r.shared.agentCount.Add(1)
	if n > r.shared.maxAgents {
		r.shared.agentCount.Add(-1)
		return fail(fmt.Sprintf("workflow lifetime agent limit (%d) exceeded", r.shared.maxAgents))
	}
	phaseIndex, phaseTitle, err := r.tracker.resolveAgentPhase(phaseOpt)
	if err != nil {
		r.shared.agentCount.Add(-1)
		return fail(err.Error())
	}
	r.seq++
	id := fmt.Sprintf("a%d", r.seq)
	if label == "" {
		label = fmt.Sprintf("agent %d", r.seq)
	}
	label = clipText(label, 240)
	now := nowMs()
	rec := &agentRec{
		id:            id,
		label:         label,
		phaseIndex:    phaseIndex,
		phaseTitle:    phaseTitle,
		model:         model,
		state:         "queued",
		attempt:       0,
		promptPreview: clipText(prompt, maxPreviewPrompt),
		queuedAt:      now,
	}
	r.tracker.addAgent(rec)
	r.artifacts.writeJournal(map[string]any{
		"type":    "started",
		"key":     key,
		"agentId": id,
		"label":   label,
		"phase":   phaseTitle,
	})
	if r.artifacts.enabled() {
		r.artifacts.writeAgentUserPrompt(id, prompt)
	}
	r.emitProgress()
	spec := agentSpec{
		prompt:     prompt,
		label:      label,
		phaseIndex: phaseIndex,
		phaseTitle: phaseTitle,
		model:      model,
		effort:     effort,
		isolation:  isolation,
		agentType:  agentType,
		schema:     schema,
		key:        key,
	}
	r.wg.Add(1)
	go r.runAgentGoroutine(id, spec)
	return rt.ToValue(map[string]any{"id": id})
}

func (r *runner) startCachedAgent(rt *goja.Runtime, prompt, label, phaseOpt, model string, schema map[string]any, entry resumeEntry) goja.Value {
	phaseIndex, phaseTitle, err := r.tracker.resolveAgentPhase(phaseOpt)
	if err != nil {
		return rt.ToValue(map[string]any{"error": err.Error()})
	}
	r.seq++
	id := fmt.Sprintf("a%d", r.seq)
	if label == "" {
		label = entry.Label
	}
	if label == "" {
		label = fmt.Sprintf("agent %d", r.seq)
	}
	label = clipText(label, 240)
	now := nowMs()
	rec := &agentRec{
		id:            id,
		label:         label,
		phaseIndex:    phaseIndex,
		phaseTitle:    phaseTitle,
		model:         model,
		state:         "queued",
		attempt:       1,
		promptPreview: clipText(prompt, maxPreviewPrompt),
		queuedAt:      now,
		startedAt:     now,
	}
	r.tracker.addAgent(rec)
	r.tracker.syncResultTotals(id, totalsBase{}, entry.Tokens, entry.ToolUses, entry.ToolResultBytes, entry.Usage)
	r.tracker.finishDone(id, now, previewFromJSON(entry.ResultRaw))
	r.cachedAgents++
	resultJSON := string(entry.ResultRaw)
	r.artifacts.writeJournal(map[string]any{
		"type":    "started",
		"key":     entry.Key,
		"agentId": id,
		"label":   label,
		"phase":   phaseTitle,
	})
	r.artifacts.writeJournal(map[string]any{
		"type":            "result",
		"key":             entry.Key,
		"agentId":         id,
		"result":          json.RawMessage(entry.ResultRaw),
		"tokens":          r.tracker.tokensOf(id),
		"toolUses":        r.tracker.toolCallsOf(id),
		"toolResultBytes": r.tracker.toolResultBytesOf(id),
		"usage":           r.tracker.usageOf(id),
	})
	if r.artifacts.enabled() {
		r.artifacts.writeAgentUserPrompt(id, prompt)
		r.artifacts.writeAgentAssistantText(id, transcriptTextFromJSON(entry.ResultRaw))
	}
	r.emitProgress()
	return rt.ToValue(map[string]any{"id": id, "cached": true, "resultJson": resultJSON})
}

func (r *runner) runAgentGoroutine(id string, spec agentSpec) {
	defer r.wg.Done()
	select {
	case r.shared.sem <- struct{}{}:
		defer func() { <-r.shared.sem }()
	case <-r.ctx.Done():
		r.stopAndDeliver(id, "stopped")
		return
	}
	if r.ctx.Err() != nil {
		r.stopAndDeliver(id, "stopped")
		return
	}
	startTs := nowMs()
	r.tracker.startAgent(id, startTs)
	r.tracker.setAttempt(id, 1)
	r.emitProgress()

	maxAttempts := 1
	if spec.schema != nil {
		maxAttempts = 2
	}
	base := totalsBase{}
	var lastRes AgentResult
	var lastErr error
	var finalJSON []byte
	var finalPreview string
	var validationErr string
	transcriptWritten := false
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if r.ctx.Err() != nil {
			r.stopAndDeliver(id, "stopped")
			return
		}
		if attempt > 1 {
			r.tracker.setAttempt(id, attempt)
			r.emitProgress()
		}
		prompt := spec.prompt
		if spec.schema != nil {
			prompt += schemaInstruction(spec.schema)
			if attempt > 1 {
				prompt += "\n\nYour previous response was rejected: " + validationErr + "\nReturn ONLY a corrected JSON value matching the schema."
			}
		}
		bt := base
		agentOpts := AgentOptions{
			Label:     spec.label,
			Phase:     spec.phaseTitle,
			Model:     spec.model,
			Effort:    spec.effort,
			Isolation: spec.isolation,
			AgentType: spec.agentType,
			Schema:    spec.schema,
			Attempt:   attempt,
		}
		agentOpts.OnEvent = func(ev AgentEvent) {
			r.tracker.applyEvent(id, bt, ev)
			r.emitProgress()
		}
		if r.opts.RunAgent == nil {
			lastErr = fmt.Errorf("RunAgent is not configured")
			break
		}
		res, err := r.opts.RunAgent(r.ctx, prompt, agentOpts)
		if err != nil {
			lastErr = err
			break
		}
		lastRes = res
		if len(res.Transcript) > 0 {
			r.artifacts.writeAgentRawLines(id, res.Transcript)
			transcriptWritten = true
		}
		base = r.tracker.syncResultTotals(id, base, res.Tokens, res.ToolUses, res.ToolResultBytes, res.Usage)
		if spec.schema == nil {
			finalJSON, _ = json.Marshal(res.Text)
			finalPreview = res.Text
			lastErr = nil
			break
		}
		val, verr := ParseStructuredResult(res.Text, spec.schema)
		if verr == nil {
			finalJSON, _ = json.Marshal(val)
			finalPreview = string(finalJSON)
			lastErr = nil
			break
		}
		validationErr = verr.Error()
		lastErr = fmt.Errorf("structured output validation failed: %v", verr)
		if attempt == maxAttempts {
			break
		}
	}
	if r.ctx.Err() != nil {
		r.stopAndDeliver(id, "stopped")
		return
	}
	if lastErr != nil {
		ts := nowMs()
		r.tracker.finishError(id, ts, lastErr.Error())
		r.artifacts.writeJournal(map[string]any{
			"type":            "error",
			"key":             spec.key,
			"agentId":         id,
			"error":           clipText(lastErr.Error(), 2000),
			"tokens":          r.tracker.tokensOf(id),
			"toolUses":        r.tracker.toolCallsOf(id),
			"toolResultBytes": r.tracker.toolResultBytesOf(id),
			"usage":           r.tracker.usageOf(id),
		})
		if !transcriptWritten && lastRes.Text != "" {
			r.artifacts.writeAgentAssistantText(id, lastRes.Text)
		}
		r.emitProgress()
		r.deliver(id, false, "")
		return
	}
	if len(finalJSON) == 0 {
		finalJSON = []byte("null")
	}
	ts := nowMs()
	r.tracker.finishDone(id, ts, finalPreview)
	r.artifacts.writeJournal(map[string]any{
		"type":            "result",
		"key":             spec.key,
		"agentId":         id,
		"result":          json.RawMessage(finalJSON),
		"tokens":          r.tracker.tokensOf(id),
		"toolUses":        r.tracker.toolCallsOf(id),
		"toolResultBytes": r.tracker.toolResultBytesOf(id),
		"usage":           r.tracker.usageOf(id),
	})
	if !transcriptWritten {
		r.artifacts.writeAgentAssistantText(id, transcriptTextFromJSON(finalJSON))
	}
	r.emitProgress()
	r.deliver(id, true, string(finalJSON))
}

func (r *runner) stopAndDeliver(id, reason string) {
	if r.tracker.stopAgent(id, nowMs(), reason) {
		r.emitProgress()
	}
	r.deliver(id, false, "")
}

func (r *runner) nativePhase(call goja.FunctionCall) goja.Value {
	rt := r.rt()
	arg := call.Argument(0)
	if goja.IsUndefined(arg) || goja.IsNull(arg) {
		panic(rt.NewGoError(fmt.Errorf("phase() expects a non-empty title string")))
	}
	title, ok := arg.Export().(string)
	if !ok || strings.TrimSpace(title) == "" {
		panic(rt.NewGoError(fmt.Errorf("phase() expects a non-empty title string")))
	}
	if err := r.tracker.setCurrentPhaseByTitle(title); err != nil {
		panic(rt.NewGoError(err))
	}
	r.emitProgress()
	return goja.Undefined()
}

func (r *runner) nativeLog(call goja.FunctionCall) goja.Value {
	msg := ""
	if arg := call.Argument(0); !goja.IsUndefined(arg) && !goja.IsNull(arg) {
		msg = arg.String()
	}
	r.tracker.addLog(msg)
	if r.opts.OnLog != nil {
		r.opts.OnLog(msg)
	}
	r.emitProgress()
	return goja.Undefined()
}

func (r *runner) nativeBudgetSpent(call goja.FunctionCall) goja.Value {
	return r.rt().ToValue(r.shared.tokens.Load())
}

func (r *runner) nativeResolveMain(call goja.FunctionCall) goja.Value {
	ok := call.Argument(0).ToBoolean()
	payload := ""
	if arg := call.Argument(1); !goja.IsUndefined(arg) && !goja.IsNull(arg) {
		payload = arg.String()
	}
	r.sendMain(ok, payload)
	return goja.Undefined()
}

func (r *runner) nativeWorkflowStart(call goja.FunctionCall) goja.Value {
	rt := r.rt()
	fail := func(msg string) goja.Value {
		return rt.ToValue(map[string]any{"error": msg})
	}
	if r.depth >= 1 {
		return fail("workflow() cannot be nested more than one level (only a top-level workflow may call workflow())")
	}
	arg0 := call.Argument(0)
	if goja.IsUndefined(arg0) || goja.IsNull(arg0) {
		return fail("workflow() expects a workflow name or { scriptPath }")
	}
	var script string
	var childName string
	switch ref := arg0.Export().(type) {
	case string:
		name := strings.TrimSpace(ref)
		if name == "" {
			return fail("workflow() name must be a non-empty string")
		}
		if r.shared.resolveWorkflow == nil {
			return fail(fmt.Sprintf("workflow %q not found (workflow name lookup is not configured)", name))
		}
		src, err := r.shared.resolveWorkflow(r.ctx, name)
		if err != nil {
			return fail(fmt.Sprintf("workflow %q: %v", name, err))
		}
		script = src
		childName = name
	case map[string]any:
		sp, _ := ref["scriptPath"].(string)
		sp = strings.TrimSpace(sp)
		if sp == "" {
			return fail("workflow({scriptPath}) requires a non-empty scriptPath string")
		}
		path := sp
		if !filepath.IsAbs(path) && strings.TrimSpace(r.opts.Cwd) != "" {
			path = filepath.Join(r.opts.Cwd, path)
		}
		if st, err := os.Stat(path); err == nil && st.Size() > MaxScriptBytes {
			return fail(fmt.Sprintf("workflow script %q too large: %d bytes (max %d)", sp, st.Size(), MaxScriptBytes))
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return fail(fmt.Sprintf("read workflow script %q: %v", sp, err))
		}
		if len(raw) > MaxScriptBytes {
			return fail(fmt.Sprintf("workflow script %q too large: %d bytes (max %d)", sp, len(raw), MaxScriptBytes))
		}
		script = string(raw)
		childName = sp
	default:
		return fail("workflow() expects a workflow name string or { scriptPath }")
	}
	if _, err := ParseMeta(script); err != nil {
		return fail(fmt.Sprintf("workflow %q is invalid: %v", childName, err))
	}
	var childArgs any
	argsSet := !goja.IsUndefined(call.Argument(2)) && call.Argument(2).ToBoolean()
	if argsSet {
		if a1 := call.Argument(1); !goja.IsUndefined(a1) && !goja.IsNull(a1) {
			childArgs = a1.Export()
		}
	}
	r.childSeq++
	id := fmt.Sprintf("c%d", r.childSeq)
	childRunID := GenerateRunID()
	childTaskID := GenerateTaskID()
	childDir := ""
	if r.opts.TranscriptDir != "" {
		childDir = filepath.Join(r.opts.TranscriptDir, "subworkflows", childRunID)
	}
	childOpts := Options{
		Script:          script,
		Args:            childArgs,
		ArgsSet:         argsSet,
		RunID:           childRunID,
		TaskID:          childTaskID,
		TranscriptDir:   childDir,
		Cwd:             r.opts.Cwd,
		RunAgent:        r.opts.RunAgent,
		ResolveWorkflow: r.opts.ResolveWorkflow,
		MaxAgents:       int(r.shared.maxAgents),
		MaxItems:        r.shared.maxItems,
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		res, err := runInternal(r.ctx, childOpts, r.shared, r.depth+1)
		if res != nil {
			r.tracker.addChildTotals(res.TotalTokens, res.ToolUses, res.ToolResultBytes, res.Usage)
		}
		if err != nil {
			msg := err.Error()
			if res != nil && strings.TrimSpace(res.Error) != "" {
				msg = res.Error
			}
			r.deliverWorkflow(id, false, msg)
			return
		}
		payload := "null"
		if res != nil && len(res.RawJSON) > 0 {
			payload = string(res.RawJSON)
		}
		r.deliverWorkflow(id, true, payload)
	}()
	return rt.ToValue(map[string]any{"id": id})
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func agentCallKey(prompt, label, phase, model, effort, isolation, agentType string, schema map[string]any) string {
	payload := struct {
		Prompt    string         `json:"prompt"`
		Label     string         `json:"label"`
		Phase     string         `json:"phase"`
		Model     string         `json:"model"`
		Effort    string         `json:"effort"`
		Isolation string         `json:"isolation"`
		AgentType string         `json:"agentType"`
		Schema    map[string]any `json:"schema,omitempty"`
	}{
		Prompt:    prompt,
		Label:     label,
		Phase:     phase,
		Model:     model,
		Effort:    effort,
		Isolation: isolation,
		AgentType: agentType,
		Schema:    schema,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("v2:%x", sum[:16])
}

func previewFromJSON(raw json.RawMessage) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return clipText(string(raw), maxPreviewResult)
	}
	if s, ok := v.(string); ok {
		return clipText(s, maxPreviewResult)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return clipText(string(raw), maxPreviewResult)
	}
	return clipText(string(b), maxPreviewResult)
}

func transcriptTextFromJSON(raw json.RawMessage) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(b)
}
