package ptc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

const (
	statusCompleted   = "completed"
	statusGuestError  = "guest_error"
	statusTimeout     = "timeout"
	statusCanceled    = "canceled"
	statusSetupFailed = "setup_failed"
)

var (
	errWallTimeout  = errors.New("ptc wall-clock timeout")
	errProgramEnded = errors.New("ptc program ended")
)

type subcallData struct {
	Tool      string           `json:"tool"`
	ExitCode  *int             `json:"exitCode,omitempty"`
	Files     []types.FileFact `json:"files,omitempty"`
	Images    int              `json:"images,omitempty"`
	Trust     string           `json:"trust,omitempty"`
	ErrorCode string           `json:"errorCode,omitempty"`
	Executed  bool             `json:"executed,omitempty"`
}

type subcallResult struct {
	IsError bool         `json:"isError"`
	Status  string       `json:"status"`
	Output  string       `json:"output"`
	Data    *subcallData `json:"data,omitempty"`
}

type invocation struct {
	tool       *RunCodeTool
	reg        *tool.Registry
	cfg        Config
	ctx        context.Context
	cancel     context.CancelFunc
	parentTctx *tool.ToolContext
	childTctx  *tool.ToolContext
	cwd        string
	desc       string
	code       string
	wallLimit  time.Duration

	store     *programStore
	scheduler *Scheduler
	clock     *wallClock
	hooks     tool.HookRunner

	subTools     map[string]tool.Tool
	subToolNames []string

	loop *eventloop.EventLoop
	vmMu sync.Mutex
	vm   *goja.Runtime

	startedAt time.Time

	mu             sync.Mutex
	stats          Stats
	children       []*ChildCallSummary
	pendingBytes   int
	activeSubcalls int
	seq            int
	terminal       bool
	status         string
	guestOK        bool
	resultPayload  string
	errMsg         string
	untrusted      bool
	doneCh         chan struct{}

	consoleMu        sync.Mutex
	console          strings.Builder
	consoleBytes     int
	consoleTruncated bool

	pending sync.WaitGroup
}

func newInvocation(t *RunCodeTool, parentCtx context.Context, tctx *tool.ToolContext, in runCodeInput) *invocation {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	invCtx, cancel := context.WithCancel(parentCtx)
	base := &tool.ToolContext{}
	if tctx != nil {
		base = tctx
	}
	childTctx := *base
	clock := newWallClock()
	inv := &invocation{
		tool:       t,
		reg:        t.reg,
		cfg:        t.cfg,
		ctx:        parentCtx,
		cancel:     cancel,
		parentTctx: base,
		childTctx:  &childTctx,
		cwd:        strings.TrimSpace(base.Cwd),
		desc:       in.Description,
		code:       in.Code,
		wallLimit:  in.Timeout,
		store:      newProgramStore(t.store),
		scheduler:  NewScheduler(t.cfg.MaxParallel),
		clock:      clock,
		subTools:   make(map[string]tool.Tool),
		doneCh:     make(chan struct{}),
	}
	// Use invCtx as the cancellation root for the program and subcalls.
	inv.ctx = invCtx

	if h := base.ToolHookRunner; h != nil {
		inv.hooks = &timedHookRunner{inner: h, clock: clock}
	}
	if base.Interactor != nil {
		childTctx.Interactor = &timedInteractor{inner: base.Interactor, inv: inv}
	}
	childTctx.ToolHookRunner = inv.hooks

	if t.reg != nil {
		names := make(map[string]tool.Tool)
		seen := make(map[string]bool)
		for _, st := range t.reg.All() {
			toolNames := []string{st.Name()}
			if at, ok := st.(tool.AliasedTool); ok {
				toolNames = append(toolNames, at.Aliases()...)
			}
			for _, name := range toolNames {
				if isUnsafeToolKey(name) || seen[name] {
					continue
				}
				seen[name] = true
				names[name] = st
			}
		}
		inv.subTools = names
		inv.subToolNames = make([]string, 0, len(names))
		for name := range names {
			inv.subToolNames = append(inv.subToolNames, name)
		}
		sort.Strings(inv.subToolNames)
	}
	return inv
}

func (inv *invocation) finishOutcome(status string, ok bool, payload, errMsg string) {
	inv.mu.Lock()
	if inv.terminal {
		inv.mu.Unlock()
		return
	}
	inv.terminal = true
	inv.status = status
	inv.guestOK = ok
	inv.resultPayload = payload
	inv.errMsg = errMsg
	close(inv.doneCh)
	inv.mu.Unlock()
}

func (inv *invocation) isTerminal() bool {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	return inv.terminal
}

func (inv *invocation) run() (content string, isErr bool, trust string, stats Stats) {
	inv.startedAt = time.Now()
	inv.mu.Lock()
	inv.stats.Requests = 1
	inv.mu.Unlock()

	if err := inv.ctx.Err(); err != nil {
		inv.finishOutcome(statusCanceled, false, "", "PTC program canceled before start: "+err.Error())
		return inv.finalize()
	}

	stopWatch := make(chan struct{})
	defer close(stopWatch)
	if inv.parentTctx != nil && inv.parentTctx.AbortCh != nil {
		abortCh := inv.parentTctx.AbortCh
		go func() {
			select {
			case <-abortCh:
				inv.cancel()
			case <-stopWatch:
			}
		}()
	}

	loop := eventloop.NewEventLoop(eventloop.EnableConsole(false))
	inv.loop = loop
	loop.Start()
	if !loop.RunOnLoop(inv.setupAndRun) {
		inv.finishOutcome(statusSetupFailed, false, "", "PTC event loop rejected program launch")
	}

	ticker := time.NewTicker(25 * time.Millisecond)
waitLoop:
	for {
		select {
		case <-inv.doneCh:
			break waitLoop
		case <-inv.ctx.Done():
			err := inv.ctx.Err()
			inv.finishOutcome(statusCanceled, false, "", "PTC program canceled: "+err.Error())
			inv.interrupt(err)
			break waitLoop
		case <-ticker.C:
			if inv.clock.Elapsed() >= inv.wallLimit {
				msg := fmt.Sprintf("PTC program exceeded wall-clock timeout after %d ms", inv.wallLimit.Milliseconds())
				inv.finishOutcome(statusTimeout, false, "", msg)
				inv.interrupt(errWallTimeout)
				break waitLoop
			}
		}
	}
	ticker.Stop()

	inv.cancel()
	inv.scheduler.Close()
	inv.interrupt(errProgramEnded)
	loop.Terminate()
	inv.waitPending(time.Duration(inv.cfg.ShutdownGraceMS) * time.Millisecond)
	return inv.finalize()
}

func (inv *invocation) waitPending(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		inv.pending.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func (inv *invocation) interrupt(reason error) {
	inv.vmMu.Lock()
	vm := inv.vm
	inv.vmMu.Unlock()
	if vm != nil {
		vm.Interrupt(reason)
	}
}

func (inv *invocation) setupAndRun(rt *goja.Runtime) {
	defer func() {
		if r := recover(); r != nil {
			inv.finishOutcome(statusSetupFailed, false, "", fmt.Sprintf("PTC setup panic: %v", r))
		}
	}()
	inv.vmMu.Lock()
	inv.vm = rt
	inv.vmMu.Unlock()
	if inv.isTerminal() {
		return
	}
	if err := inv.setupRuntime(rt); err != nil {
		if !inv.isTerminal() {
			inv.finishOutcome(statusSetupFailed, false, "", "PTC setup failed: "+err.Error())
		}
		return
	}
	if inv.isTerminal() {
		return
	}
	runFn, ok := goja.AssertFunction(rt.Get("__ptcRun"))
	if !ok {
		inv.finishOutcome(statusSetupFailed, false, "", "PTC setup failed: __ptcRun is not callable")
		return
	}
	if _, err := runFn(goja.Undefined(), rt.ToValue(inv.code)); err != nil {
		if !inv.isTerminal() {
			inv.finishOutcome(statusGuestError, false, "", "PTC program failed to start: "+err.Error())
		}
	}
}

func (inv *invocation) setupRuntime(rt *goja.Runtime) error {
	// Remove Node-like host globals and extra event-loop globals. The PTC
	// runtime is intentionally a small JS environment, not Node.
	for _, name := range []string{
		"require", "process", "console", "module", "exports", "__filename", "__dirname",
		"fetch", "setTimeout", "setInterval", "setImmediate", "clearTimeout", "clearInterval",
		"clearImmediate", "Buffer", "URL", "URLSearchParams", "structuredClone",
	} {
		_ = rt.Set(name, goja.Undefined())
	}
	rt.SetMaxCallStackSize(inv.cfg.MaxCallStack)

	bridges := map[string]any{
		"__ptcCall":           func(call goja.FunctionCall) goja.Value { return inv.nativeCall(rt, call) },
		"__ptcStore":          func(call goja.FunctionCall) goja.Value { return inv.nativeStore(rt, call) },
		"__ptcLoad":           func(call goja.FunctionCall) goja.Value { return inv.nativeLoad(rt, call) },
		"__ptcConsoleNative":  func(call goja.FunctionCall) goja.Value { return inv.nativeConsole(rt, call) },
		"__ptcDeadline":       func(goja.FunctionCall) goja.Value { return rt.ToValue(inv.clock.DeadlineAtMs(inv.wallLimit)) },
		"__ptcDeadlinePaused": func(goja.FunctionCall) goja.Value { return rt.ToValue(inv.clock.Paused()) },
		"__ptcDone":           func(call goja.FunctionCall) goja.Value { return inv.nativeDone(rt, call) },
	}
	for name, fn := range bridges {
		if err := rt.Set(name, fn); err != nil {
			return fmt.Errorf("install bridge %s: %w", name, err)
		}
	}
	if _, err := rt.RunString(preludeJS); err != nil {
		return fmt.Errorf("install prelude: %w", err)
	}
	defineFn, ok := goja.AssertFunction(rt.Get("__ptcDefineTool"))
	if !ok {
		return errors.New("__ptcDefineTool is not callable")
	}
	for _, name := range inv.subToolNames {
		if _, err := defineFn(goja.Undefined(), rt.ToValue(name)); err != nil {
			return fmt.Errorf("define tool %s: %w", name, err)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Native bridges (run on the JS loop goroutine)
// ---------------------------------------------------------------------------

func exportString(call goja.FunctionCall, idx int) (string, bool) {
	if idx >= len(call.Arguments) {
		return "", false
	}
	v := call.Argument(idx)
	if goja.IsUndefined(v) || goja.IsNull(v) {
		return "", false
	}
	s, ok := v.Export().(string)
	return s, ok
}

func exportBool(call goja.FunctionCall, idx int) (bool, bool) {
	if idx >= len(call.Arguments) {
		return false, false
	}
	v := call.Argument(idx)
	if goja.IsUndefined(v) || goja.IsNull(v) {
		return false, false
	}
	b, ok := v.Export().(bool)
	return b, ok
}

func (inv *invocation) newRejectedPromise(rt *goja.Runtime, msg string) goja.Value {
	p, _, reject := rt.NewPromise()
	_ = reject(rt.NewGoError(errors.New(msg)))
	return rt.ToValue(p)
}

func (inv *invocation) rejectAdmission(rt *goja.Runtime, msg string) goja.Value {
	inv.mu.Lock()
	inv.stats.RejectedCalls++
	inv.mu.Unlock()
	return inv.newRejectedPromise(rt, msg)
}

func (inv *invocation) nativeCall(rt *goja.Runtime, call goja.FunctionCall) goja.Value {
	name, ok := exportString(call, 0)
	if !ok {
		return inv.rejectAdmission(rt, "PTC_INVALID_ARGUMENTS: tool name must be a string")
	}
	payload, ok := exportString(call, 1)
	if !ok {
		return inv.rejectAdmission(rt, "PTC_INVALID_ARGUMENTS: tool arguments must be a JSON string")
	}

	inv.mu.Lock()
	if inv.stats.ToolCalls >= inv.cfg.MaxToolCalls {
		inv.stats.RejectedCalls++
		inv.mu.Unlock()
		return inv.newRejectedPromise(rt, fmt.Sprintf(
			"PTC_TOOL_CALL_LIMIT_EXCEEDED: tool call limit of %d reached; this call was rejected and the program may continue",
			inv.cfg.MaxToolCalls))
	}
	inv.stats.ToolCalls++
	inv.mu.Unlock()

	if isUnsafeToolKey(name) {
		return inv.rejectAdmission(rt, fmt.Sprintf("PTC_INVALID_ARGUMENTS: invalid tool name %q", name))
	}
	sub, ok := inv.subTools[name]
	if !ok {
		return inv.rejectAdmission(rt, fmt.Sprintf("PTC_UNKNOWN_TOOL: %s is not available", name))
	}
	canonical := sub.Name()
	if IsDirectOnly(name) || IsDirectOnly(canonical) {
		return inv.rejectAdmission(rt, fmt.Sprintf("PTC cannot invoke %s programmatically.", name))
	}
	if gate := inv.childTctx.ToolAllowed; gate != nil && !gate(name) {
		return inv.rejectAdmission(rt, fmt.Sprintf("PTC_TOOL_NOT_ALLOWED: %s is not allowed in this session", name))
	}
	if len(payload) > inv.cfg.MaxBridgeMessageBytes {
		return inv.rejectAdmission(rt, fmt.Sprintf(
			"PTC_BRIDGE_MESSAGE_TOO_LARGE: %d bytes exceeds limit %d bytes",
			len(payload), inv.cfg.MaxBridgeMessageBytes))
	}
	trimmed := bytes.TrimSpace([]byte(payload))
	if len(trimmed) == 0 || !json.Valid(trimmed) || trimmed[0] != '{' {
		return inv.rejectAdmission(rt, "PTC_INVALID_ARGUMENTS: tool arguments must be a valid JSON object")
	}
	argsRaw := json.RawMessage(append([]byte(nil), trimmed...))

	serial := isSerialSubcall(name, canonical, sub, argsRaw)
	ticket := inv.scheduler.Enqueue(serial)
	p, resolve, reject := rt.NewPromise()
	callID, summary := inv.registerChild(name, serial)
	inv.pending.Add(1)
	go inv.runSubcall(callID, name, canonical, argsRaw, serial, ticket, summary, resolve, reject)
	return rt.ToValue(p)
}

func isSerialSubcall(name, canonical string, sub tool.Tool, argsRaw json.RawMessage) (serial bool) {
	defer func() {
		if recover() != nil {
			serial = true
		}
	}()
	if name == "Bash" || canonical == "Bash" {
		return true
	}
	if strings.HasPrefix(name, "mcp_") || strings.HasPrefix(canonical, "mcp_") {
		return true
	}
	if !sub.IsReadOnly(argsRaw) {
		return true
	}
	if !sub.IsConcurrencySafe(argsRaw) {
		return true
	}
	return false
}

func (inv *invocation) registerChild(name string, serial bool) (string, *ChildCallSummary) {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	inv.seq++
	id := fmt.Sprintf("ptc_%d", inv.seq)
	summary := &ChildCallSummary{ID: id, Tool: name, Serial: serial, Status: "queued"}
	inv.children = append(inv.children, summary)
	return id, summary
}

func (inv *invocation) runSubcall(
	callID, name, canonical string,
	argsRaw json.RawMessage,
	serial bool,
	ticket *Ticket,
	summary *ChildCallSummary,
	resolve, reject func(interface{}) error,
) {
	defer inv.pending.Done()

	if err := ticket.Wait(inv.ctx); err != nil {
		inv.mu.Lock()
		summary.Status = "canceled"
		summary.ErrorCode = "PTC_CALL_CANCELED"
		inv.stats.RejectedCalls++
		inv.mu.Unlock()
		inv.deliverReject(reject, "PTC_CALL_CANCELED: subcall canceled before execution: "+err.Error())
		return
	}
	defer inv.scheduler.Release(ticket)

	if inv.ctx.Err() != nil {
		inv.mu.Lock()
		summary.Status = "canceled"
		summary.ErrorCode = "PTC_CALL_CANCELED"
		inv.stats.RejectedCalls++
		inv.mu.Unlock()
		inv.deliverReject(reject, "PTC_CALL_CANCELED: subcall canceled before execution")
		return
	}

	inv.mu.Lock()
	inv.stats.ToolExecuted++
	inv.activeSubcalls++
	if inv.activeSubcalls > inv.stats.ParallelPeak {
		inv.stats.ParallelPeak = inv.activeSubcalls
	}
	summary.Status = "running"
	inv.mu.Unlock()
	defer func() {
		inv.mu.Lock()
		if inv.activeSubcalls > 0 {
			inv.activeSubcalls--
		}
		inv.mu.Unlock()
	}()

	start := time.Now()
	block := types.ContentBlock{Type: types.ContentBlockToolUse, ID: callID, Name: name, Input: argsRaw}
	resMsg := tool.RunToolUse(inv.ctx, block, inv.reg, inv.childTctx, inv.hooks)

	var output string
	var isError bool
	var receipt *types.ToolReceipt
	var trust string
	imageCount := 0
	found := false
	for _, b := range resMsg.Content {
		switch b.Type {
		case types.ContentBlockToolResult:
			if !found {
				found = true
				output = b.Content
				isError = b.IsError
				receipt = b.Receipt
				trust = b.Trust
			}
		case types.ContentBlockImage:
			imageCount++
		}
	}
	if !found {
		isError = true
		output = "PTC: tool call produced no result"
	}
	if trust == "untrusted" {
		inv.mu.Lock()
		inv.untrusted = true
		inv.mu.Unlock()
	}

	data := &subcallData{Tool: name}
	if receipt != nil {
		data.ExitCode = receipt.ExitCode
		data.Files = receipt.Files
	}
	if imageCount > 0 {
		data.Images = imageCount
	}
	if trust != "" {
		data.Trust = trust
	}

	obj := subcallResult{
		IsError: isError,
		Status:  subcallStatus(isError),
		Output:  output,
		Data:    data,
	}
	payloadBytes, err := marshalNoEscape(obj)
	if err != nil {
		isError = true
		data.ErrorCode = "PTC_MARSHAL_FAILED"
		obj = subcallResult{
			IsError: true,
			Status:  "failed",
			Output:  "PTC_MARSHAL_FAILED: " + err.Error(),
			Data:    data,
		}
		payloadBytes, _ = marshalNoEscape(obj)
	}

	// Enforce single-result and cumulative unconsumed-result limits. The tool
	// has already executed; only this subcall fails with PTC_RESULT_TOO_LARGE.
	tooLarge := false
	tooLargeReason := ""
	if len(payloadBytes) > inv.cfg.MaxResultBytes {
		tooLarge = true
		tooLargeReason = fmt.Sprintf("single-result limit (%d bytes)", inv.cfg.MaxResultBytes)
	} else {
		inv.mu.Lock()
		if inv.pendingBytes+len(payloadBytes) > inv.cfg.MaxUnconsumedResultBytes {
			tooLarge = true
			tooLargeReason = fmt.Sprintf("unconsumed-results limit (%d bytes)", inv.cfg.MaxUnconsumedResultBytes)
		}
		inv.mu.Unlock()
	}
	if tooLarge {
		origLen := len(payloadBytes)
		isError = true
		perr := &subcallResult{
			IsError: true,
			Status:  "failed",
			Output: fmt.Sprintf(
				"PTC_RESULT_TOO_LARGE: tool %q result (%d bytes) exceeds %s. The tool already ran; narrow the request or aggregate less data.",
				name, origLen, tooLargeReason),
			Data: &subcallData{
				Tool:      name,
				ErrorCode: "PTC_RESULT_TOO_LARGE",
				Executed:  true,
			},
		}
		payloadBytes, _ = marshalNoEscape(perr)
		inv.mu.Lock()
		inv.stats.ResultTooLarge++
		inv.mu.Unlock()
	}

	duration := time.Since(start).Milliseconds()
	inv.mu.Lock()
	inv.pendingBytes += len(payloadBytes)
	inv.stats.ToolDurationMs += duration
	if isError {
		inv.stats.ToolErrors++
	}
	summary.DurationMs = duration
	summary.ResultBytes = len(payloadBytes)
	summary.IsError = isError
	if tooLarge {
		summary.ErrorCode = "PTC_RESULT_TOO_LARGE"
	}
	if isError {
		summary.Status = "failed"
	} else {
		summary.Status = "completed"
	}
	inv.mu.Unlock()

	inv.deliverResolve(resolve, string(payloadBytes), len(payloadBytes))
}

func subcallStatus(isError bool) string {
	if isError {
		return "failed"
	}
	return "completed"
}

func (inv *invocation) deliverResolve(resolve func(interface{}) error, payload string, n int) {
	if inv.isTerminal() || inv.loop == nil {
		inv.mu.Lock()
		inv.pendingBytes -= n
		inv.mu.Unlock()
		return
	}
	accepted := inv.loop.RunOnLoop(func(rt *goja.Runtime) {
		inv.mu.Lock()
		inv.pendingBytes -= n
		inv.mu.Unlock()
		_ = resolve(payload)
	})
	if !accepted {
		inv.mu.Lock()
		inv.pendingBytes -= n
		inv.mu.Unlock()
	}
}

func (inv *invocation) deliverReject(reject func(interface{}) error, msg string) {
	if inv.isTerminal() || inv.loop == nil {
		return
	}
	inv.loop.RunOnLoop(func(rt *goja.Runtime) {
		if inv.isTerminal() {
			return
		}
		_ = reject(rt.NewGoError(errors.New(msg)))
	})
}

func (inv *invocation) nativeStore(rt *goja.Runtime, call goja.FunctionCall) goja.Value {
	key, ok := exportString(call, 0)
	if !ok {
		panic(rt.NewGoError(errors.New("store: key must be a non-empty string")))
	}
	payload, ok := exportString(call, 1)
	if !ok {
		panic(rt.NewGoError(errors.New("store: value must be JSON-serializable")))
	}
	desc, _ := exportString(call, 2)
	if !inv.store.Stage(key, desc, json.RawMessage(payload)) {
		panic(rt.NewGoError(errors.New("store: invalid key or JSON value")))
	}
	return goja.Undefined()
}

func (inv *invocation) nativeLoad(rt *goja.Runtime, call goja.FunctionCall) goja.Value {
	key, ok := exportString(call, 0)
	if !ok {
		panic(rt.NewGoError(errors.New("load: key must be a non-empty string")))
	}
	raw, ok := inv.store.Load(key)
	if !ok {
		return goja.Undefined()
	}
	return rt.ToValue(string(raw))
}

func (inv *invocation) nativeConsole(rt *goja.Runtime, call goja.FunctionCall) goja.Value {
	_ = rt
	level, _ := exportString(call, 0)
	text, ok := exportString(call, 1)
	if !ok {
		if len(call.Arguments) > 1 {
			text = call.Argument(1).String()
		}
	}
	if level == "" {
		level = "log"
	}
	inv.appendConsole(level, text)
	return goja.Undefined()
}

func (inv *invocation) appendConsole(level, text string) {
	entry := text + "\n"
	_ = level
	inv.consoleMu.Lock()
	limit := inv.cfg.ConsoleBytes
	truncatedNow := false
	if inv.consoleBytes >= limit {
		inv.consoleTruncated = true
		truncatedNow = true
	} else {
		remaining := limit - inv.consoleBytes
		if len(entry) > remaining {
			entry = clipBytesUTF8(entry, remaining)
			inv.consoleTruncated = true
			truncatedNow = true
		}
		if len(entry) > 0 {
			inv.console.WriteString(entry)
			inv.consoleBytes += len(entry)
		}
	}
	inv.consoleMu.Unlock()
	if truncatedNow {
		inv.mu.Lock()
		if inv.stats.ConsoleTruncated == 0 {
			inv.stats.ConsoleTruncated = 1
		}
		inv.mu.Unlock()
	}
}

func (inv *invocation) consoleString() (string, bool) {
	inv.consoleMu.Lock()
	s := inv.console.String()
	truncated := inv.consoleTruncated
	inv.consoleMu.Unlock()
	if !truncated {
		return s, false
	}
	const marker = "\n...[console truncated]"
	limit := inv.cfg.ConsoleBytes
	budget := limit - len(marker)
	if budget < 0 {
		budget = limit
	}
	s = clipBytesUTF8(s, budget) + marker
	if len(s) > limit {
		s = clipBytesUTF8(s, limit)
	}
	return s, true
}

func (inv *invocation) nativeDone(rt *goja.Runtime, call goja.FunctionCall) goja.Value {
	ok, _ := exportBool(call, 0)
	payload, _ := exportString(call, 1)
	errMsg, _ := exportString(call, 2)
	if ok {
		if !json.Valid([]byte(payload)) {
			inv.finishOutcome(statusGuestError, false, "", "PTC result is not valid JSON")
		} else {
			inv.finishOutcome(statusCompleted, true, payload, "")
		}
	} else {
		if strings.TrimSpace(errMsg) == "" {
			errMsg = "PTC program failed"
		}
		inv.finishOutcome(statusGuestError, false, "", errMsg)
	}
	return goja.Undefined()
}

// ---------------------------------------------------------------------------
// Finalization (after the loop is terminated and pending subcalls drained)
// ---------------------------------------------------------------------------

func (inv *invocation) finalize() (string, bool, string, Stats) {
	inv.mu.Lock()
	status := inv.status
	guestOK := inv.guestOK
	payload := inv.resultPayload
	errMsg := inv.errMsg
	untrusted := inv.untrusted
	staged := len(inv.store.staged)
	inv.mu.Unlock()

	committing := status == statusCompleted || status == statusGuestError
	storeCommitted := committing
	if committing && staged > 0 {
		inv.store.Commit()
	}

	inv.mu.Lock()
	if committing && staged > 0 {
		inv.stats.StoreCommits++
	} else if !committing && staged > 0 {
		inv.stats.StoreDiscards++
	}
	switch status {
	case statusCompleted:
		inv.stats.Completed++
	case statusGuestError:
		inv.stats.GuestErrors++
	case statusTimeout:
		inv.stats.Timeouts++
	case statusCanceled:
		inv.stats.Cancels++
	case statusSetupFailed:
		inv.stats.SetupFailed++
	}
	inv.stats.DurationMs = time.Since(inv.startedAt).Milliseconds()
	inv.stats.ActiveDurationMs = inv.clock.Elapsed().Milliseconds()
	stats := inv.stats
	children := make([]ChildCallSummary, 0, len(inv.children))
	for _, c := range inv.children {
		children = append(children, *c)
	}
	inv.mu.Unlock()

	consoleText, consoleTruncated := inv.consoleString()
	outerOK := status == statusCompleted && guestOK
	env := envelope{
		OK:               outerOK,
		Status:           status,
		Description:      inv.desc,
		Console:          consoleText,
		ConsoleTruncated: consoleTruncated,
		ToolCalls:        stats.ToolCalls,
		DurationMs:       stats.DurationMs,
		StoreCommitted:   storeCommitted,
		Stats:            stats,
		ChildCalls:       children,
	}
	if status == statusCompleted && guestOK {
		env.Result = json.RawMessage(payload)
	} else {
		if errMsg == "" {
			errMsg = "run_code failed"
		}
		env.Error = errMsg
	}

	limit := inv.cfg.OuterResultBytes
	raw, err := marshalNoEscape(env)
	if err != nil {
		env.OK = false
		env.Status = statusSetupFailed
		env.Error = "failed to encode PTC envelope: " + err.Error()
		raw, _ = marshalNoEscape(env)
	}
	if len(raw) <= limit {
		trust := ""
		if untrusted {
			trust = "untrusted"
		}
		return string(raw), !outerOK, trust, stats
	}

	// Spill the full envelope to an artifact and return a small summary.
	inv.mu.Lock()
	inv.stats.OuterTruncated++
	stats = inv.stats
	inv.mu.Unlock()
	env.Stats = stats
	fullRaw, merr := marshalNoEscape(env)
	if merr != nil {
		fullRaw = raw
	}

	artifactPath, werr := writeSpillArtifact(inv.cwd, fullRaw)
	spillEnv := env
	spillEnv.Result = nil
	spillEnv.ChildCalls = nil
	spillEnv.Spilled = true
	spillEnv.ArtifactBytes = len(fullRaw)
	if werr != nil {
		spillEnv.SpillError = "failed to persist full result: " + werr.Error()
	} else {
		spillEnv.ArtifactPath = artifactPath
	}
	if len(payload) > 0 {
		spillEnv.ResultPreview = clipRunes(string(payload), 2048)
	}
	spillEnv.Console = clipBytesUTF8(spillEnv.Console, 2048)
	spillEnv.Error = clipRunes(spillEnv.Error, 1024)
	content := fitOuterEnvelope(spillEnv, limit)
	trust := ""
	if untrusted {
		trust = "untrusted"
	}
	return content, !outerOK, trust, stats
}
