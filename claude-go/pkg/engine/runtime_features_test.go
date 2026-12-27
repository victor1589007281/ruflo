package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/engine/internal_hook"
	"github.com/anthropic/claude-go/pkg/hooks"
	"github.com/anthropic/claude-go/pkg/permissions"
	"github.com/anthropic/claude-go/pkg/prompt"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
	"github.com/anthropic/claude-go/pkg/workstate"
)

type runtimeTestRequest struct {
	Model       string
	SystemRaw   string
	ToolNames   []string
	Flat        string
	LastMessage string
}

type runtimeTestUpstream struct {
	srv *httptest.Server

	mu      sync.Mutex
	seen    []runtimeTestRequest
	respond func(turn int) types.APIResponse
}

func newRuntimeTestUpstream(t *testing.T, respond func(turn int) types.APIResponse) *runtimeTestUpstream {
	t.Helper()
	u := &runtimeTestUpstream{respond: respond}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string          `json:"model"`
			System   json.RawMessage `json:"system"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"input_schema"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		var flat strings.Builder
		last := ""
		for _, m := range body.Messages {
			txt := testJSONFlatten(m.Content)
			flat.WriteString(txt)
			flat.WriteByte('\n')
			last = txt
		}
		names := make([]string, 0, len(body.Tools))
		for _, tl := range body.Tools {
			names = append(names, tl.Name)
		}
		req := runtimeTestRequest{
			Model:       body.Model,
			SystemRaw:   string(bytes.TrimSpace(body.System)),
			ToolNames:   names,
			Flat:        flat.String(),
			LastMessage: last,
		}

		u.mu.Lock()
		turn := len(u.seen)
		u.seen = append(u.seen, req)
		respond := u.respond
		u.mu.Unlock()

		var resp types.APIResponse
		if respond != nil {
			resp = respond(turn)
		}
		if resp.ID == "" {
			resp.ID = "m" + itoa(turn)
		}
		if resp.Type == "" {
			resp.Type = "message"
		}
		if resp.Role == "" {
			resp.Role = "assistant"
		}
		if resp.Model == "" {
			resp.Model = "fake-model"
		}
		if resp.Usage == nil {
			resp.Usage = &types.Usage{InputTokens: 5, OutputTokens: 5}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEResponse(w, resp)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *runtimeTestUpstream) requests() []runtimeTestRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]runtimeTestRequest(nil), u.seen...)
}

func testJSONFlatten(raw json.RawMessage) string {
	s := bytes.TrimSpace(raw)
	if len(s) == 0 || string(s) == "null" {
		return ""
	}
	switch s[0] {
	case '"':
		var v string
		if json.Unmarshal(s, &v) == nil {
			return v
		}
	case '[':
		var arr []json.RawMessage
		if json.Unmarshal(s, &arr) == nil {
			var b strings.Builder
			for _, item := range arr {
				if x := testJSONFlatten(item); x != "" {
					if b.Len() > 0 {
						b.WriteByte('\n')
					}
					b.WriteString(x)
				}
			}
			return b.String()
		}
	case '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal(s, &obj) == nil {
			var b strings.Builder
			for _, key := range []string{"text", "thinking", "content", "input"} {
				if v, ok := obj[key]; ok {
					if x := testJSONFlatten(v); x != "" {
						if b.Len() > 0 {
							b.WriteByte('\n')
						}
						b.WriteString(x)
					}
				}
			}
			return b.String()
		}
	}
	return string(s)
}

func runtimeToolResponse(turn int, name, input string, inputTokens, outputTokens int) types.APIResponse {
	return types.APIResponse{
		ID:         "m" + itoa(turn),
		Type:       "message",
		Role:       "assistant",
		Model:      "fake-model",
		Content:    []types.ContentBlock{{Type: types.ContentBlockToolUse, ID: "tu" + itoa(turn), Name: name, Input: json.RawMessage(input)}},
		StopReason: "tool_use",
		Usage:      &types.Usage{InputTokens: inputTokens, OutputTokens: outputTokens},
	}
}

func runtimeTextResponse(turn int, text string, inputTokens, outputTokens int) types.APIResponse {
	return types.APIResponse{
		ID:         "m" + itoa(turn),
		Type:       "message",
		Role:       "assistant",
		Model:      "fake-model",
		Content:    []types.ContentBlock{{Type: types.ContentBlockText, Text: text}},
		StopReason: "end_turn",
		Usage:      &types.Usage{InputTokens: inputTokens, OutputTokens: outputTokens},
	}
}

func newRuntimeTestEngine(t *testing.T, u *runtimeTestUpstream, cfg *Config, extra ...tool.Tool) *QueryEngine {
	t.Helper()
	reg := tool.NewRegistry()
	reg.Register(noopTool{})
	for _, tl := range extra {
		reg.Register(tl)
	}
	client := &api.Client{
		BaseURL: u.srv.URL, APIKey: "k", Model: cfg.Model,
		Client: u.srv.Client(), RetryCount: 0,
	}
	mode := cfg.PermissionMode
	if mode == "" {
		mode = types.PermissionModeBypass
	}
	e := NewQueryEngine(cfg, client, reg,
		hooks.NewRunner(nil, ""),
		permissions.NewChecker(mode), nil,
		prompt.NewManager(t.TempDir()))
	e.SetRunStateDir(t.TempDir())
	return e
}

func runRuntimeTest(t *testing.T, e *QueryEngine) {
	t.Helper()
	for range e.SubmitMessage(context.Background(), "do the task") {
	}
}

func TestPrefixFreeze_ReuseEpochsReasonsAndFinalStrip(t *testing.T) {
	e := &QueryEngine{Config: &Config{FreezePrefix: true}}
	sys := []string{"base system"}
	tools1 := []types.APITool{{Name: "alpha", Description: "first", InputSchema: json.RawMessage(`{"type":"object"}`)}}

	gotSys, gotTools := e.applyPrefixFreeze(sys, tools1, "m1", 0, false)
	if len(gotSys) != 1 || gotSys[0] != "base system" || len(gotTools) != 1 || gotTools[0].Name != "alpha" {
		t.Fatalf("first freeze returned unexpected prefix: %v %+v", gotSys, gotTools)
	}
	st := e.PrefixFreezeStats()
	if !st.Enabled || st.Epoch != 1 || st.Refreshes != 0 || st.ReusedTurns != 0 || st.StrippedTurns != 0 {
		t.Fatalf("stats after first freeze = %+v", st)
	}
	if st.LastRefreshReason != "first_turn" || st.Reasons["first_turn"] != 1 || st.FrozenTools != 1 || st.FrozenSystemBytes == 0 || st.PrefixHash == "" {
		t.Fatalf("first freeze reasons/stats = %+v", st)
	}

	// Identical prefix: reuse, no epoch bump.
	e.applyPrefixFreeze(sys, tools1, "m1", 1, false)
	st = e.PrefixFreezeStats()
	if st.Epoch != 1 || st.ReusedTurns != 1 || st.Refreshes != 0 {
		t.Fatalf("reuse stats = %+v", st)
	}

	// System change.
	sys2 := []string{"base system v2"}
	e.applyPrefixFreeze(sys2, tools1, "m1", 2, false)
	st = e.PrefixFreezeStats()
	if st.Epoch != 2 || st.Refreshes != 1 || st.LastRefreshReason != "system_prompt_changed" || st.Reasons["system_prompt_changed"] != 1 {
		t.Fatalf("system change stats = %+v", st)
	}

	// Tool change.
	tools2 := []types.APITool{{Name: "beta", Description: "second", InputSchema: json.RawMessage(`{"type":"object"}`)}}
	e.applyPrefixFreeze(sys2, tools2, "m1", 3, false)
	st = e.PrefixFreezeStats()
	if st.Epoch != 3 || st.LastRefreshReason != "tools_changed" || st.FrozenTools != 1 {
		t.Fatalf("tools change stats = %+v", st)
	}

	// Model change.
	e.applyPrefixFreeze(sys2, tools2, "m2", 4, false)
	st = e.PrefixFreezeStats()
	if st.Epoch != 4 || st.LastRefreshReason != "model_changed" || st.FrozenModel != "m2" {
		t.Fatalf("model change stats = %+v", st)
	}

	// Combined system + tools change.
	sys3 := []string{"base system v3"}
	tools3 := []types.APITool{
		{Name: "gamma", Description: "third", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "delta", Description: "fourth", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}
	e.applyPrefixFreeze(sys3, tools3, "m2", 5, false)
	st = e.PrefixFreezeStats()
	if st.Epoch != 5 || st.LastRefreshReason != "system_prompt_changed+tools_changed" || st.FrozenTools != 2 {
		t.Fatalf("combined change stats = %+v", st)
	}

	// Explicit invalidation reason wins over automatic reasons.
	e.InvalidatePrefix("memory_changed")
	e.applyPrefixFreeze(sys3, tools3, "m2", 6, false)
	st = e.PrefixFreezeStats()
	if st.Epoch != 6 || st.LastRefreshReason != "memory_changed" || st.Reasons["memory_changed"] != 1 {
		t.Fatalf("explicit invalidation stats = %+v", st)
	}
	// Explicit reason is consumed once; next identical request reuses.
	e.applyPrefixFreeze(sys3, tools3, "m2", 7, false)
	st = e.PrefixFreezeStats()
	if st.Epoch != 6 || st.ReusedTurns != 2 {
		t.Fatalf("after explicit refresh reuse stats = %+v", st)
	}

	// RefreshPrefix alias.
	e.RefreshPrefix("skills_changed")
	e.applyPrefixFreeze(sys3, tools3, "m2", 8, false)
	st = e.PrefixFreezeStats()
	if st.Epoch != 7 || st.LastRefreshReason != "skills_changed" {
		t.Fatalf("RefreshPrefix stats = %+v", st)
	}

	// Final-turn strip sends nil tools without corrupting the frozen snapshot.
	_, stripTools := e.applyPrefixFreeze(sys3, tools3, "m2", 9, true)
	if stripTools != nil {
		t.Fatalf("stripTools must return nil tools, got %+v", stripTools)
	}
	st = e.PrefixFreezeStats()
	if st.Epoch != 7 || st.StrippedTurns != 1 || st.FrozenTools != 2 {
		t.Fatalf("strip stats = %+v", st)
	}
	_, fullTools := e.applyPrefixFreeze(sys3, tools3, "m2", 10, false)
	if len(fullTools) != 2 || fullTools[0].Name != "gamma" || fullTools[1].Name != "delta" {
		t.Fatalf("frozen tools lost after strip: %+v", fullTools)
	}

	// Disabled: inputs pass through unchanged.
	e2 := &QueryEngine{Config: &Config{}}
	inSys, inTools := e2.applyPrefixFreeze(sys, tools1, "m1", 0, false)
	if len(inSys) != 1 || len(inTools) != 1 {
		t.Fatalf("disabled freeze mutated inputs: %v %+v", inSys, inTools)
	}
	if _, nilTools := e2.applyPrefixFreeze(sys, tools1, "m1", 0, true); nilTools != nil {
		t.Fatalf("disabled stripTools should return nil tools: %+v", nilTools)
	}
}

func TestPrefixFreeze_IntegrationStripsFinalToolsAndReusesPrefix(t *testing.T) {
	_, cfg := stateIdentity()
	cfg.MaxTurns = 2
	cfg.FinalizeTurns = 1
	cfg.DisableNearLimitWrapUp = true
	cfg.FreezePrefix = true
	u := newRuntimeTestUpstream(t, func(turn int) types.APIResponse {
		if turn == 0 {
			return runtimeToolResponse(turn, "noop_tool", `{}`, 5, 5)
		}
		return runtimeTextResponse(turn, "finished", 5, 5)
	})
	e := newRuntimeTestEngine(t, u, cfg)
	runRuntimeTest(t, e)

	reqs := u.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	if len(reqs[0].ToolNames) == 0 || len(reqs[1].ToolNames) != 0 {
		t.Fatalf("final turn must strip tools while first turn keeps them: %v / %v", reqs[0].ToolNames, reqs[1].ToolNames)
	}
	if reqs[0].SystemRaw == "" || reqs[0].SystemRaw != reqs[1].SystemRaw {
		t.Fatalf("frozen system prompt changed across turns: %q vs %q", reqs[0].SystemRaw, reqs[1].SystemRaw)
	}
	st := e.PrefixFreezeStats()
	if !st.Enabled || st.Epoch != 1 || st.ReusedTurns < 1 || st.StrippedTurns != 1 || st.FrozenTools == 0 || st.LastRefreshReason != "first_turn" {
		t.Fatalf("prefix stats = %+v", st)
	}
}

func TestAutoHandoff_TriggersOnContextTokens(t *testing.T) {
	_, cfg := stateIdentity()
	cfg.MaxTurns = 20
	cfg.DisableNearLimitWrapUp = true
	cfg.AutoHandoff = true
	cfg.AutoHandoffContextTokens = 5
	cfg.AutoHandoffToolCalls = -1
	u := newRuntimeTestUpstream(t, func(turn int) types.APIResponse {
		if turn == 0 {
			return runtimeToolResponse(turn, "noop_tool", `{}`, 5, 5)
		}
		return runtimeTextResponse(turn, "handoff complete", 2, 2)
	})
	e := newRuntimeTestEngine(t, u, cfg)
	runRuntimeTest(t, e)

	reqs := u.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	if len(reqs[0].ToolNames) == 0 || len(reqs[1].ToolNames) != 0 {
		t.Fatalf("auto-handoff must strip tools on the threshold turn: %v / %v", reqs[0].ToolNames, reqs[1].ToolNames)
	}
	if !strings.Contains(reqs[1].Flat, "[AUTO_HANDOFF]") || !strings.Contains(reqs[1].Flat, "context_tokens") {
		t.Fatalf("handoff notice missing from final request: %q", reqs[1].Flat)
	}
	st := e.AutoHandoffStats()
	if !st.Enabled || !st.Triggered || st.Reason != "context_tokens" || st.Reason == "" {
		t.Fatalf("auto-handoff stats = %+v", st)
	}
	if st.ContextThreshold != 5 || st.ToolCallThreshold != 0 || st.ContextTokens < 5 || st.Turn != 1 || !st.Completed || st.NoticeBytes == 0 {
		t.Fatalf("auto-handoff details = %+v", st)
	}
}

func TestAutoHandoff_TriggersOnToolCalls(t *testing.T) {
	_, cfg := stateIdentity()
	cfg.MaxTurns = 20
	cfg.DisableNearLimitWrapUp = true
	cfg.AutoHandoff = true
	cfg.AutoHandoffContextTokens = -1
	cfg.AutoHandoffToolCalls = 1
	u := newRuntimeTestUpstream(t, func(turn int) types.APIResponse {
		if turn == 0 {
			return runtimeToolResponse(turn, "noop_tool", `{}`, 5, 5)
		}
		return runtimeTextResponse(turn, "handoff complete", 2, 2)
	})
	e := newRuntimeTestEngine(t, u, cfg)
	runRuntimeTest(t, e)

	reqs := u.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	if len(reqs[1].ToolNames) != 0 {
		t.Fatalf("handoff turn must have no tools: %v", reqs[1].ToolNames)
	}
	if !strings.Contains(reqs[1].Flat, "[AUTO_HANDOFF]") || !strings.Contains(reqs[1].Flat, "tool_calls") {
		t.Fatalf("handoff notice missing: %q", reqs[1].Flat)
	}
	st := e.AutoHandoffStats()
	if !st.Triggered || st.Reason != "tool_calls" || st.ToolCalls < 1 || st.ToolCallThreshold != 1 || st.ContextThreshold != 0 || !st.Completed {
		t.Fatalf("auto-handoff stats = %+v", st)
	}
}

type wsProbeTool struct {
	mu    sync.Mutex
	calls int
}

func (t *wsProbeTool) Name() string { return "ws_probe_tool" }
func (t *wsProbeTool) Description() string {
	return "Test tool that mutates the engine working-state ledger."
}
func (t *wsProbeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"op":{"type":"string"},"label":{"type":"string"}}}`)
}
func (t *wsProbeTool) IsConcurrencySafe(_ json.RawMessage) bool { return false }
func (t *wsProbeTool) IsReadOnly(_ json.RawMessage) bool        { return false }
func (t *wsProbeTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolContext) *types.PermissionResult {
	return nil
}
func (t *wsProbeTool) Call(_ context.Context, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	if tctx == nil || tctx.WorkingState == nil {
		return &tool.ToolResult{Content: "no working-state ledger", IsError: true}, nil
	}
	var in struct {
		Op    string `json:"op"`
		Label string `json:"label"`
	}
	_ = json.Unmarshal(input, &in)
	ledger := tctx.WorkingState
	t.mu.Lock()
	t.calls++
	t.mu.Unlock()
	switch in.Op {
	case "add":
		_, _, err := ledger.Apply(0, workstate.Operation{
			Operation: "add", Kind: "todo", Text: in.Label, OperationID: "add-" + in.Label,
		})
		if err != nil {
			return &tool.ToolResult{Content: err.Error(), IsError: true}, nil
		}
	case "close_open":
		for _, entry := range ledger.OpenTodos() {
			if _, _, err := ledger.Apply(0, workstate.Operation{Operation: "close", ID: entry.ID}); err != nil {
				return &tool.ToolResult{Content: err.Error(), IsError: true}, nil
			}
		}
	default:
		return &tool.ToolResult{Content: "unknown op " + in.Op, IsError: true}, nil
	}
	return &tool.ToolResult{Content: "ok"}, nil
}

type replaceMessagesOnCallHook struct {
	internal_hook.BaseInternalHook
	mu          sync.Mutex
	calls       int
	onCall      int
	replacement []types.Message
}

func (h *replaceMessagesOnCallHook) Execute(_ *internal_hook.HookContext) (*internal_hook.HookResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	if h.onCall > 0 && h.calls == h.onCall {
		return &internal_hook.HookResult{Messages: append([]types.Message(nil), h.replacement...)}, nil
	}
	return nil, nil
}

func TestWorkingState_FullThenDeltaThenFullAfterCompaction(t *testing.T) {
	_, cfg := stateIdentity()
	cfg.MaxTurns = 20
	cfg.DisableNearLimitWrapUp = true
	cfg.WorkingState = true
	cfg.PermissionMode = types.PermissionModeBypass
	u := newRuntimeTestUpstream(t, func(turn int) types.APIResponse {
		switch turn {
		case 0:
			return runtimeToolResponse(turn, "ws_probe_tool", `{"op":"add","label":"todo-A-audit"}`, 5, 5)
		case 1:
			return runtimeToolResponse(turn, "ws_probe_tool", `{"op":"add","label":"todo-B-write"}`, 5, 5)
		case 2:
			return runtimeToolResponse(turn, "ws_probe_tool", `{"op":"add","label":"todo-C-review"}`, 5, 5)
		default:
			return runtimeTextResponse(turn, "all done", 5, 5)
		}
	})
	e := newRuntimeTestEngine(t, u, cfg, &wsProbeTool{})
	e.HookChain.Register(&replaceMessagesOnCallHook{
		BaseInternalHook: internal_hook.BaseInternalHook{
			Name_:     "test-precompact-replace",
			Priority_: 0,
			Phases_:   []internal_hook.InternalHookPhase{internal_hook.PhasePreCompact},
		},
		onCall: 4,
		replacement: []types.Message{{
			Type:    types.MessageTypeUser,
			Content: []types.ContentBlock{{Type: types.ContentBlockText, Text: "compacted summary"}},
		}},
	})
	runRuntimeTest(t, e)

	reqs := u.requests()
	if len(reqs) != 4 {
		t.Fatalf("requests = %d, want 4", len(reqs))
	}
	if strings.Contains(reqs[0].LastMessage, "Engine-maintained working state") {
		t.Fatalf("no working state should be injected before the ledger has entries: %q", reqs[0].LastMessage)
	}
	if !strings.Contains(reqs[1].LastMessage, "Engine-maintained working state") ||
		!strings.Contains(reqs[1].LastMessage, "todo-A-audit") ||
		strings.Contains(reqs[1].LastMessage, "todo-B-write") {
		t.Fatalf("turn 1 should get full state with only A: %q", reqs[1].LastMessage)
	}
	if !strings.Contains(reqs[2].LastMessage, `delta="true"`) ||
		!strings.Contains(reqs[2].LastMessage, "todo-B-write") ||
		strings.Contains(reqs[2].LastMessage, "todo-A-audit") {
		t.Fatalf("turn 2 should get delta with only B: %q", reqs[2].LastMessage)
	}
	if !strings.Contains(reqs[3].LastMessage, "Engine-maintained working state") ||
		!strings.Contains(reqs[3].LastMessage, "todo-A-audit") ||
		!strings.Contains(reqs[3].LastMessage, "todo-B-write") ||
		!strings.Contains(reqs[3].LastMessage, "todo-C-review") {
		t.Fatalf("after compaction-replacement the full state must be re-injected: %q", reqs[3].LastMessage)
	}
	st := e.WorkingStateStats()
	if !st.Enabled || st.Entries != 3 || st.ActiveEntries != 3 || st.OpenTodos != 3 {
		t.Fatalf("working state ledger stats = %+v", st)
	}
	if st.Injections != 3 || st.FullInjections != 2 || st.DeltaInjections != 1 || st.InjectedBytes == 0 || st.CompactionResets < 1 {
		t.Fatalf("working state injection stats = %+v", st)
	}
}

func TestRunawayGuard_EmitsToolRoundReminder(t *testing.T) {
	_, cfg := stateIdentity()
	cfg.MaxTurns = 20
	cfg.DisableNearLimitWrapUp = true
	cfg.RunawayGuard = true
	u := newRuntimeTestUpstream(t, func(turn int) types.APIResponse {
		if turn < 3 {
			return runtimeToolResponse(turn, "noop_tool", `{}`, 5, 5)
		}
		return runtimeTextResponse(turn, "resolved", 5, 5)
	})
	e := newRuntimeTestEngine(t, u, cfg)
	runRuntimeTest(t, e)

	reqs := u.requests()
	if len(reqs) != 4 {
		t.Fatalf("requests = %d, want 4", len(reqs))
	}
	if !strings.Contains(reqs[3].LastMessage, "NO_PROGRESS_NUDGE") || !strings.Contains(reqs[3].Flat, "repeated") {
		t.Fatalf("runaway reminder missing from request 3: last=%q", reqs[3].LastMessage)
	}
	st := e.RunawayStats()
	if !st.Enabled || st.ToolRounds != 3 || st.RepeatedToolStreaks != 1 || st.Reminders != 1 || st.ReminderByKind["repeated_tools"] != 1 {
		t.Fatalf("runaway stats = %+v", st)
	}
}

func TestGoalContinuation_CompletesOpenTodo(t *testing.T) {
	_, cfg := stateIdentity()
	cfg.MaxTurns = 20
	cfg.DisableNearLimitWrapUp = true
	cfg.WorkingState = true
	cfg.GoalContinuation = true
	cfg.GoalContinuationMax = 2
	cfg.PermissionMode = types.PermissionModeBypass
	u := newRuntimeTestUpstream(t, func(turn int) types.APIResponse {
		switch turn {
		case 0:
			return runtimeTextResponse(turn, "partial work", 5, 5)
		case 1:
			return runtimeToolResponse(turn, "ws_probe_tool", `{"op":"close_open"}`, 5, 5)
		default:
			return runtimeTextResponse(turn, "all done", 5, 5)
		}
	})
	e := newRuntimeTestEngine(t, u, cfg, &wsProbeTool{})
	if _, _, err := e.workingStateLedger().Apply(0, workstate.Operation{
		Operation: "add", Kind: "todo", Text: "finish report", OperationID: "seed-todo",
	}); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	runRuntimeTest(t, e)

	reqs := u.requests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqs))
	}
	if !strings.Contains(reqs[0].Flat, "[GOAL_CONTRACT]") || !strings.Contains(reqs[0].LastMessage, "finish report") {
		t.Fatalf("kickoff + working state missing in request 0: %q", reqs[0].Flat)
	}
	if !strings.Contains(reqs[1].Flat, "[GOAL_CONTINUE]") || !strings.Contains(reqs[1].Flat, "finish report") {
		t.Fatalf("goal continuation hint missing in request 1: %q", reqs[1].Flat)
	}
	if strings.Count(reqs[2].Flat, "[GOAL_CONTRACT]") != 1 {
		t.Fatalf("goal kickoff must be injected once, got %d occurrences", strings.Count(reqs[2].Flat, "[GOAL_CONTRACT]"))
	}
	if strings.Count(reqs[2].Flat, "[GOAL_CONTINUE]") != 1 {
		t.Fatalf("exactly one continuation hint expected in history, got %d", strings.Count(reqs[2].Flat, "[GOAL_CONTINUE]"))
	}
	st := e.GoalContinuationStats()
	if !st.Enabled || !st.KickoffInjected || st.KickoffBytes == 0 || st.Continuations != 1 || st.ShortHints != 1 {
		t.Fatalf("goal stats = %+v", st)
	}
	if !st.GoalCompleted || st.StopReason != "goal_met" || st.RemainingOpenTodos != 0 || st.MaxContinuations != 2 {
		t.Fatalf("goal completion stats = %+v", st)
	}
}

func TestGoalContinuation_StopsAtLimit(t *testing.T) {
	_, cfg := stateIdentity()
	cfg.MaxTurns = 20
	cfg.DisableNearLimitWrapUp = true
	cfg.WorkingState = true
	cfg.GoalContinuation = true
	cfg.GoalContinuationMax = 2
	cfg.PermissionMode = types.PermissionModeBypass
	u := newRuntimeTestUpstream(t, func(turn int) types.APIResponse {
		return runtimeTextResponse(turn, "partial progress", 5, 5)
	})
	e := newRuntimeTestEngine(t, u, cfg)
	if _, _, err := e.workingStateLedger().Apply(0, workstate.Operation{
		Operation: "add", Kind: "todo", Text: "must finish", OperationID: "seed-limit",
	}); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	runRuntimeTest(t, e)

	reqs := u.requests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3 (initial + 2 continuation attempts)", len(reqs))
	}
	if strings.Count(reqs[2].Flat, "[GOAL_CONTINUE]") != 2 {
		t.Fatalf("expected two continuation hints in history, got %d", strings.Count(reqs[2].Flat, "[GOAL_CONTINUE]"))
	}
	st := e.GoalContinuationStats()
	if st.Continuations != 2 || st.GoalCompleted || st.StopReason != "continuation_limit" || st.RemainingOpenTodos != 1 {
		t.Fatalf("goal limit stats = %+v", st)
	}
}

func TestGoalContinuation_RefusalPrecedenceSkipsContinuation(t *testing.T) {
	_, cfg := stateIdentity()
	cfg.MaxTurns = 20
	cfg.DisableNearLimitWrapUp = true
	cfg.WorkingState = true
	cfg.GoalContinuation = true
	cfg.GoalContinuationMax = 2
	cfg.PermissionMode = types.PermissionModeBypass
	u := newRuntimeTestUpstream(t, func(turn int) types.APIResponse {
		return runtimeTextResponse(turn, "I cannot assist with that request due to safety policy.", 5, 5)
	})
	e := newRuntimeTestEngine(t, u, cfg)
	if _, _, err := e.workingStateLedger().Apply(0, workstate.Operation{
		Operation: "add", Kind: "todo", Text: "blocked task", OperationID: "seed-refusal",
	}); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	runRuntimeTest(t, e)

	if reqs := u.requests(); len(reqs) != 1 {
		t.Fatalf("refusal must not be pushed into another turn, requests = %d", len(reqs))
	}
	st := e.GoalContinuationStats()
	if st.Continuations != 0 || st.GoalCompleted || st.StopReason != "refusal" || st.RemainingOpenTodos != 1 {
		t.Fatalf("refusal goal stats = %+v", st)
	}
}
