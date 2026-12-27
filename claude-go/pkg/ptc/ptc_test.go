package ptc

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

type fakeTool struct {
	name    string
	ro      bool
	cs      bool
	aliases []string
	call    func(ctx context.Context, input json.RawMessage, tc *tool.ToolContext) (*tool.ToolResult, error)
	perm    func(input json.RawMessage, tc *tool.ToolContext) *types.PermissionResult
	calls   atomic.Int32
}

func (f *fakeTool) Name() string        { return f.name }
func (f *fakeTool) Description() string { return "fake " + f.name }
func (f *fakeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (f *fakeTool) IsConcurrencySafe(json.RawMessage) bool { return f.cs }
func (f *fakeTool) IsReadOnly(json.RawMessage) bool        { return f.ro }
func (f *fakeTool) CheckPermissions(input json.RawMessage, tc *tool.ToolContext) *types.PermissionResult {
	if f.perm != nil {
		return f.perm(input, tc)
	}
	return nil
}
func (f *fakeTool) Aliases() []string { return f.aliases }
func (f *fakeTool) Call(ctx context.Context, input json.RawMessage, tc *tool.ToolContext) (*tool.ToolResult, error) {
	f.calls.Add(1)
	if f.call != nil {
		return f.call(ctx, input, tc)
	}
	return &tool.ToolResult{Content: f.name + ":" + string(input)}, nil
}

func echoTool(name string, ro, cs bool) *fakeTool {
	return &fakeTool{
		name: name, ro: ro, cs: cs,
		call: func(ctx context.Context, input json.RawMessage, tc *tool.ToolContext) (*tool.ToolResult, error) {
			var m map[string]any
			_ = json.Unmarshal(input, &m)
			if v, ok := m["msg"].(string); ok {
				return &tool.ToolResult{Content: v}, nil
			}
			return &tool.ToolResult{Content: name + ":" + string(input)}, nil
		},
	}
}

type harness struct {
	reg *tool.Registry
	ptc *RunCodeTool
	tc  *tool.ToolContext
}

func newHarness(t *testing.T, cfg Config, tools ...*fakeTool) *harness {
	t.Helper()
	reg := tool.NewRegistry()
	for _, ft := range tools {
		reg.Register(ft)
	}
	if cfg.DefaultWallMS == 0 {
		cfg.DefaultWallMS = 5000
	}
	pt := NewRunCodeTool(reg, cfg)
	return &harness{
		reg: reg,
		ptc: pt,
		tc:  &tool.ToolContext{OwnerID: types.DefaultOwnerID, Cwd: t.TempDir()},
	}
}

func (h *harness) runCode(t *testing.T, ctx context.Context, code string, opts ...func(*tool.ToolContext)) (*tool.ToolResult, envelope) {
	t.Helper()
	tc := *h.tc
	for _, opt := range opts {
		opt(&tc)
	}
	res, err := h.ptc.Call(ctx, json.RawMessage(fmt.Sprintf(`{"code":%q,"description":"test"}`, code)), &tc)
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}
	var env envelope
	if jerr := json.Unmarshal([]byte(res.Content), &env); jerr != nil {
		t.Fatalf("result is not JSON envelope: %v\ncontent=%s", jerr, res.Content)
	}
	return res, env
}

func (h *harness) runCodeRaw(t *testing.T, ctx context.Context, input string, opts ...func(*tool.ToolContext)) *tool.ToolResult {
	t.Helper()
	tc := *h.tc
	for _, opt := range opts {
		opt(&tc)
	}
	res, err := h.ptc.Call(ctx, json.RawMessage(input), &tc)
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}
	return res
}

func TestEnabledFromEnvDefaultOffAndParse(t *testing.T) {
	if parseEnabledEnv(func(string) string { return "" }) {
		t.Fatal("unset env must default off")
	}
	for _, v := range []string{"1", "true", "ON", "yes", "enabled"} {
		if !parseEnabledEnv(func(string) string { return v }) {
			t.Fatalf("env %q should enable", v)
		}
	}
	for _, v := range []string{"0", "false", "off", "no", "disabled"} {
		if parseEnabledEnv(func(string) string { return v }) {
			t.Fatalf("env %q should disable", v)
		}
	}
	// Primary env wins over alias.
	env := map[string]string{EnabledEnv: "false", AltEnabledEnv: "true"}
	if parseEnabledEnv(func(k string) string { return env[k] }) {
		t.Fatal("primary env false should take precedence")
	}
	// First non-empty wins; empty primary falls back to alias.
	env = map[string]string{EnabledEnv: "", AltEnabledEnv: "true"}
	if !parseEnabledEnv(func(k string) string { return env[k] }) {
		t.Fatal("empty primary should fall back to alias")
	}
}

func TestConfigFromEnvIgnoresInvalidValues(t *testing.T) {
	env := map[string]string{
		EnabledEnv:                         "true",
		"CLAUDE_GO_PTC_DEFAULT_WALL_MS":    "abc",
		"CLAUDE_GO_PTC_MAX_TOOL_CALLS":     "-5",
		"CLAUDE_GO_PTC_MAX_PARALLEL":       "7",
		"CLAUDE_GO_PTC_OUTER_RESULT_BYTES": "2048",
	}
	cfg := configFromEnv(func(k string) string { return env[k] })
	if !cfg.Enabled {
		t.Fatal("expected enabled")
	}
	d := DefaultConfig()
	if cfg.DefaultWallMS != d.DefaultWallMS {
		t.Fatalf("invalid default wall should keep default, got %d", cfg.DefaultWallMS)
	}
	if cfg.MaxToolCalls != d.MaxToolCalls {
		t.Fatalf("invalid max calls should keep default, got %d", cfg.MaxToolCalls)
	}
	if cfg.MaxParallel != 7 || cfg.OuterResultBytes != 2048 {
		t.Fatalf("valid overrides not applied: %+v", cfg)
	}
}

func TestMaybeRegisterToggleDefaultOff(t *testing.T) {
	t.Setenv(EnabledEnv, "")
	t.Setenv(AltEnabledEnv, "")
	reg := tool.NewRegistry()
	if got := MaybeRegister(reg); got != nil {
		t.Fatal("disabled PTC must not register")
	}
	if _, ok := reg.Get(ToolName); ok {
		t.Fatal("run_code should not be in registry when off")
	}
	t.Setenv(EnabledEnv, "1")
	t.Setenv(AltEnabledEnv, "")
	got := MaybeRegister(reg)
	if got == nil {
		t.Fatal("enabled PTC should register")
	}
	if _, ok := reg.Get(ToolName); !ok {
		t.Fatal("run_code should be registered when on")
	}
}

func TestBasicToolCallAndEnvelope(t *testing.T) {
	echo := echoTool("Echo", true, true)
	h := newHarness(t, DefaultConfig(), echo)
	res, env := h.runCode(t, context.Background(), `
const r = await tools.Echo({msg: "hello"});
return {output: r.output, isError: r.isError, status: r.status};
`)
	if res.IsError {
		t.Fatalf("expected success, got error result: %s", res.Content)
	}
	if !env.OK || env.Status != statusCompleted {
		t.Fatalf("unexpected envelope status: %+v", env)
	}
	var out map[string]any
	if err := json.Unmarshal(env.Result, &out); err != nil {
		t.Fatal(err)
	}
	if out["output"] != "hello" || out["isError"] != false || out["status"] != "completed" {
		t.Fatalf("unexpected JS result: %+v", out)
	}
	if env.ToolCalls != 1 || env.Stats.ToolExecuted != 1 || env.Stats.ToolCalls != 1 {
		t.Fatalf("unexpected stats: %+v env.tool_calls=%d", env.Stats, env.ToolCalls)
	}
	if len(env.ChildCalls) != 1 || env.ChildCalls[0].Tool != "Echo" || env.ChildCalls[0].Status != "completed" {
		t.Fatalf("unexpected child calls: %+v", env.ChildCalls)
	}
	if echo.calls.Load() != 1 {
		t.Fatalf("expected 1 tool call, got %d", echo.calls.Load())
	}
}

func TestAliasToolCall(t *testing.T) {
	ft := echoTool("Canonical", true, true)
	ft.aliases = []string{"AliasName"}
	h := newHarness(t, DefaultConfig(), ft)
	_, env := h.runCode(t, context.Background(), `
const r = await tools.AliasName({msg: "alias-ok"});
return r.output;
`)
	if !env.OK || string(env.Result) != `"alias-ok"` {
		t.Fatalf("alias call failed: env=%+v", env)
	}
	if ft.calls.Load() != 1 {
		t.Fatalf("canonical tool should run once, got %d", ft.calls.Load())
	}
}

func TestDirectOnlyRejected(t *testing.T) {
	ask := echoTool("AskUserQuestion", false, false)
	h := newHarness(t, DefaultConfig(), ask)
	_, env := h.runCode(t, context.Background(), `
let msg = "";
try {
  await tools.AskUserQuestion({question: "?"});
} catch (e) {
  msg = (e && e.message) ? e.message : String(e);
}
return msg;
`)
	if !env.OK {
		t.Fatalf("program should catch rejection and complete: %+v", env)
	}
	var msg string
	if err := json.Unmarshal(env.Result, &msg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "PTC cannot invoke AskUserQuestion programmatically.") {
		t.Fatalf("unexpected rejection message: %q", msg)
	}
	if ask.calls.Load() != 0 {
		t.Fatal("direct-only tool must not execute")
	}
	if env.ToolCalls != 1 || env.Stats.RejectedCalls != 1 || env.Stats.ToolExecuted != 0 {
		t.Fatalf("unexpected stats: %+v", env.Stats)
	}
}

func TestUnknownToolRejectedAndPrototypeKeyRejected(t *testing.T) {
	h := newHarness(t, DefaultConfig(), echoTool("Echo", true, true))
	_, env := h.runCode(t, context.Background(), `
const out = [];
for (const name of ["Nope", "__proto__", "constructor"]) {
  try {
    await __ptcCall(name, "{}");
    out.push("NO_ERROR");
  } catch (e) {
    out.push((e && e.message) ? e.message : String(e));
  }
}
return out;
`)
	if !env.OK {
		t.Fatalf("program failed: %+v", env)
	}
	var msgs []string
	if err := json.Unmarshal(env.Result, &msgs); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 || !strings.Contains(msgs[0], "PTC_UNKNOWN_TOOL") {
		t.Fatalf("unexpected messages: %+v", msgs)
	}
	for _, m := range msgs[1:] {
		if !strings.Contains(m, "PTC_INVALID_ARGUMENTS") {
			t.Fatalf("prototype key should be rejected: %q", m)
		}
	}
	if env.Stats.RejectedCalls != 3 || env.Stats.ToolExecuted != 0 {
		t.Fatalf("unexpected stats: %+v", env.Stats)
	}
}

func TestInvalidArgumentsRejected(t *testing.T) {
	echo := echoTool("Echo", true, true)
	h := newHarness(t, DefaultConfig(), echo)
	_, env := h.runCode(t, context.Background(), `
const out = [];
for (const bad of ["not-json", "[1,2]", '"str"']) {
  try {
    await __ptcCall("Echo", bad);
    out.push("NO_ERROR");
  } catch (e) {
    out.push((e && e.message) ? e.message : String(e));
  }
}
return out;
`)
	if !env.OK {
		t.Fatalf("program failed: %+v", env)
	}
	var msgs []string
	_ = json.Unmarshal(env.Result, &msgs)
	for _, m := range msgs {
		if !strings.Contains(m, "PTC_INVALID_ARGUMENTS") {
			t.Fatalf("expected invalid args rejection: %q", m)
		}
	}
	if echo.calls.Load() != 0 || env.Stats.RejectedCalls != 3 {
		t.Fatalf("bad args should not execute: calls=%d stats=%+v", echo.calls.Load(), env.Stats)
	}
}

func TestToolCallLimit(t *testing.T) {
	echo := echoTool("Echo", true, true)
	cfg := DefaultConfig()
	cfg.MaxToolCalls = 3
	h := newHarness(t, cfg, echo)
	_, env := h.runCode(t, context.Background(), `
const out = [];
for (let i = 0; i < 5; i++) {
  try {
    await tools.Echo({msg: String(i)});
    out.push("ok");
  } catch (e) {
    out.push((e && e.message) ? e.message : String(e));
  }
}
return out;
`)
	if !env.OK {
		t.Fatalf("program should continue after limit rejections: %+v", env)
	}
	var out []string
	_ = json.Unmarshal(env.Result, &out)
	if len(out) != 5 {
		t.Fatalf("unexpected out: %+v", out)
	}
	if echo.calls.Load() != 3 {
		t.Fatalf("expected 3 executed calls, got %d", echo.calls.Load())
	}
	if out[3] == "ok" || !strings.Contains(out[3], "PTC_TOOL_CALL_LIMIT_EXCEEDED") {
		t.Fatalf("4th call should hit limit: %q", out[3])
	}
	if env.ToolCalls != 3 || env.Stats.ToolCalls != 3 || env.Stats.RejectedCalls != 2 {
		t.Fatalf("unexpected stats: %+v", env.Stats)
	}
}

func TestWallTimeoutInterruptsInfiniteLoop(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DefaultWallMS = 120
	cfg.MaxWallMS = 1000
	cfg.ShutdownGraceMS = 200
	h := newHarness(t, cfg, echoTool("Echo", true, true))
	start := time.Now()
	res, env := h.runCode(t, context.Background(), `while (true) {}`)
	elapsed := time.Since(start)
	if !res.IsError || env.Status != statusTimeout || env.OK {
		t.Fatalf("expected timeout envelope, got isError=%v env=%+v", res.IsError, env)
	}
	if env.Stats.Timeouts != 1 || env.Stats.Completed != 0 {
		t.Fatalf("unexpected stats: %+v", env.Stats)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}

func TestStoreCommitOnSuccessAndGuestErrorAndDiscardOnTimeout(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DefaultWallMS = 120
	cfg.MaxWallMS = 1000
	cfg.ShutdownGraceMS = 200
	h := newHarness(t, cfg, echoTool("Echo", true, true))

	_, env := h.runCode(t, context.Background(), `
store("k1", {v: 1}, "first");
const cur = load("k1");
return cur;
`)
	if !env.OK || string(env.Result) != `{"v":1}` || !env.StoreCommitted {
		t.Fatalf("success store failed: env=%+v", env)
	}
	raw, ok := h.ptc.Store().Load("k1")
	if !ok || string(raw) != `{"v":1}` {
		t.Fatalf("store not committed: ok=%v raw=%s", ok, raw)
	}
	if h.ptc.Store().Count() != 1 {
		t.Fatalf("expected 1 committed entry")
	}
	if env.Stats.StoreCommits != 1 {
		t.Fatalf("expected store commit stat, got %+v", env.Stats)
	}

	// Guest error still commits staged store.
	res, env := h.runCode(t, context.Background(), `
store("k2", [1,2,3]);
if (load("k2").length !== 3) throw new Error("bad load");
throw new Error("boom");
`)
	if !res.IsError || env.Status != statusGuestError || !env.StoreCommitted {
		t.Fatalf("expected guest_error with committed store: isError=%v env=%+v", res.IsError, env)
	}
	if !strings.Contains(env.Error, "boom") {
		t.Fatalf("unexpected error: %q", env.Error)
	}
	if _, ok := h.ptc.Store().Load("k2"); !ok {
		t.Fatal("guest error should commit staged writes")
	}
	if env.Stats.GuestErrors != 1 || env.Stats.StoreCommits != 1 {
		t.Fatalf("unexpected stats: %+v", env.Stats)
	}

	// Timeout discards staged writes.
	res, env = h.runCode(t, context.Background(), `
store("k3", {lost: true});
while (true) {}
`)
	if !res.IsError || env.Status != statusTimeout || env.StoreCommitted {
		t.Fatalf("expected timeout no commit: isError=%v env=%+v", res.IsError, env)
	}
	if _, ok := h.ptc.Store().Load("k3"); ok {
		t.Fatal("timeout must discard staged writes")
	}
	if env.Stats.StoreDiscards != 1 || env.Stats.Timeouts != 1 {
		t.Fatalf("unexpected stats: %+v", env.Stats)
	}
}

func TestChildToolErrorResolvesWithIsError(t *testing.T) {
	fail := &fakeTool{
		name: "FailTool", ro: true, cs: true,
		call: func(ctx context.Context, input json.RawMessage, tc *tool.ToolContext) (*tool.ToolResult, error) {
			return &tool.ToolResult{Content: "tool blew up", IsError: true}, nil
		},
	}
	h := newHarness(t, DefaultConfig(), fail)
	_, env := h.runCode(t, context.Background(), `
const r = await tools.FailTool({});
return {isError: r.isError, status: r.status, output: r.output, tool: r.data.tool};
`)
	if !env.OK {
		t.Fatalf("tool error should resolve, not abort program: %+v", env)
	}
	var out map[string]any
	_ = json.Unmarshal(env.Result, &out)
	if out["isError"] != true || out["status"] != "failed" || out["output"] != "tool blew up" || out["tool"] != "FailTool" {
		t.Fatalf("unexpected result: %+v", out)
	}
	if env.Stats.ToolErrors != 1 || env.Stats.ToolExecuted != 1 {
		t.Fatalf("unexpected stats: %+v", env.Stats)
	}
}

func TestSingleResultTooLarge(t *testing.T) {
	big := &fakeTool{
		name: "BigTool", ro: true, cs: true,
		call: func(ctx context.Context, input json.RawMessage, tc *tool.ToolContext) (*tool.ToolResult, error) {
			return &tool.ToolResult{Content: strings.Repeat("A", 500)}, nil
		},
	}
	cfg := DefaultConfig()
	cfg.MaxResultBytes = 200
	h := newHarness(t, cfg, big)
	_, env := h.runCode(t, context.Background(), `
const r = await tools.BigTool({});
const r2 = await tools.BigTool({});
return {first: {isError: r.isError, status: r.status, output: r.output, code: r.data.errorCode, executed: r.data.executed}, second: r2.isError};
`)
	if !env.OK {
		t.Fatalf("program should continue after too-large result: %+v", env)
	}
	var out map[string]any
	_ = json.Unmarshal(env.Result, &out)
	first, _ := out["first"].(map[string]any)
	if first["isError"] != true || first["code"] != "PTC_RESULT_TOO_LARGE" || first["executed"] != true {
		t.Fatalf("unexpected first result: %+v", first)
	}
	if !strings.Contains(fmt.Sprint(first["output"]), "PTC_RESULT_TOO_LARGE") {
		t.Fatalf("unexpected output: %v", first["output"])
	}
	if out["second"] != true {
		t.Fatalf("second call should also be too large: %+v", out)
	}
	if big.calls.Load() != 2 {
		t.Fatalf("tool should have run twice, got %d", big.calls.Load())
	}
	if env.Stats.ResultTooLarge != 2 || env.Stats.ToolErrors != 2 {
		t.Fatalf("unexpected stats: %+v", env.Stats)
	}
}

func TestOuterResultSpill(t *testing.T) {
	cfg := DefaultConfig()
	cfg.OuterResultBytes = 1500
	h := newHarness(t, cfg, echoTool("Echo", true, true))
	_, env := h.runCode(t, context.Background(), `
return "x".repeat(4000);
`)
	if !env.OK || !env.Spilled {
		t.Fatalf("expected spilled envelope: %+v", env)
	}
	if env.ArtifactPath == "" || env.ArtifactBytes == 0 {
		t.Fatalf("missing artifact info: %+v", env)
	}
	if len(env.Result) != 0 || len(env.ResultPreview) == 0 {
		t.Fatalf("expected preview without full result: %+v", env)
	}
	if !strings.Contains(env.ArtifactPath, ".claude-go/artifacts/tool-results") {
		t.Fatalf("artifact not in standard dir: %s", env.ArtifactPath)
	}
	raw, err := os.ReadFile(env.ArtifactPath)
	if err != nil {
		t.Fatalf("read artifact: %v", err)
	}
	if len(raw) < 4000 {
		t.Fatalf("artifact should contain full result, len=%d", len(raw))
	}
	var full envelope
	if err := json.Unmarshal(raw, &full); err != nil {
		t.Fatalf("artifact not JSON: %v", err)
	}
	if !full.OK || len(full.Result) < 4000 {
		t.Fatalf("artifact missing full result: %+v", full)
	}
	if env.Stats.OuterTruncated != 1 {
		t.Fatalf("expected outer_truncated=1, got %+v", env.Stats)
	}
	// Spilled envelope content must obey the limit (checked by re-marshaling
	// the raw content from the tool result would include whitespace differences;
	// we verify via the direct tool result size instead).
	res, _ := h.ptc.Call(context.Background(), json.RawMessage(fmt.Sprintf(`{"code":%q}`, `return "x".repeat(4000);`)), &tool.ToolContext{OwnerID: types.DefaultOwnerID, Cwd: h.tc.Cwd})
	if len(res.Content) > cfg.OuterResultBytes {
		t.Fatalf("spilled envelope exceeded limit: %d > %d", len(res.Content), cfg.OuterResultBytes)
	}
}

func TestConsoleTruncation(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConsoleBytes = 64
	h := newHarness(t, cfg, echoTool("Echo", true, true))
	_, env := h.runCode(t, context.Background(), `
console.log("a".repeat(200));
console.warn("second");
return 1;
`)
	if !env.OK || !env.ConsoleTruncated {
		t.Fatalf("expected truncated console: %+v", env)
	}
	if len(env.Console) > cfg.ConsoleBytes {
		t.Fatalf("console exceeded limit: %d > %d", len(env.Console), cfg.ConsoleBytes)
	}
	if !strings.Contains(env.Console, "console truncated") {
		t.Fatalf("missing truncation marker: %q", env.Console)
	}
	if env.Stats.ConsoleTruncated != 1 {
		t.Fatalf("unexpected stats: %+v", env.Stats)
	}
}

func TestInputValidation(t *testing.T) {
	h := newHarness(t, DefaultConfig(), echoTool("Echo", true, true))
	res := h.runCodeRaw(t, context.Background(), `{`)
	if !res.IsError || !strings.Contains(res.Content, "invalid JSON") {
		t.Fatalf("bad JSON should fail: %s", res.Content)
	}
	res = h.runCodeRaw(t, context.Background(), `{"code":"   "}`)
	if !res.IsError || !strings.Contains(res.Content, "non-empty") {
		t.Fatalf("blank code should fail: %s", res.Content)
	}
	res = h.runCodeRaw(t, context.Background(), `{"code":"return 1","timeout_ms":"fast"}`)
	if !res.IsError || !strings.Contains(res.Content, "invalid JSON") {
		t.Fatalf("bad timeout type should fail: %s", res.Content)
	}
	if h.ptc.Stats().InvalidInputs != 3 || h.ptc.Stats().Requests != 3 {
		t.Fatalf("invalid inputs not counted: %+v", h.ptc.Stats())
	}
}

type recordingHooks struct {
	mu    sync.Mutex
	calls []string
	block bool
}

func (r *recordingHooks) RunPreToolUseHooks(toolName string, input json.RawMessage) (*types.HookOutput, error) {
	r.mu.Lock()
	r.calls = append(r.calls, "pre:"+toolName)
	block := r.block
	r.mu.Unlock()
	if block {
		return &types.HookOutput{Decision: "deny", Reason: "blocked by test"}, nil
	}
	return &types.HookOutput{AdditionalContext: "hook-note"}, nil
}
func (r *recordingHooks) RunPostToolUseHooks(toolName string, input json.RawMessage, result string, isError bool) error {
	r.mu.Lock()
	r.calls = append(r.calls, "post:"+toolName)
	r.mu.Unlock()
	return nil
}
func (r *recordingHooks) RunPostToolUseFailureHooks(toolName string, input json.RawMessage, errMsg string) error {
	r.mu.Lock()
	r.calls = append(r.calls, "fail:"+toolName)
	r.mu.Unlock()
	return nil
}

func TestSubcallHonorsHooksAndOwnerGate(t *testing.T) {
	echo := echoTool("Echo", true, true)
	h := newHarness(t, DefaultConfig(), echo)
	hooks := &recordingHooks{}
	_, env := h.runCode(t, context.Background(), `
const r = await tools.Echo({msg: "hooked"});
return r.output;
`, func(tc *tool.ToolContext) { tc.ToolHookRunner = hooks })
	if !env.OK || !strings.Contains(string(env.Result), "hooked") {
		t.Fatalf("hooked call failed: %+v", env)
	}
	hooks.mu.Lock()
	joined := strings.Join(hooks.calls, ",")
	hooks.mu.Unlock()
	if !strings.Contains(joined, "pre:Echo") || !strings.Contains(joined, "post:Echo") {
		t.Fatalf("hooks not propagated to subcall: %s", joined)
	}

	// Owner mismatch must be rejected by RunToolUse inside subcall.
	echo.calls.Store(0)
	ctx := types.WithOwner(context.Background(), "alice")
	_, env = h.runCode(t, ctx, `
const r = await tools.Echo({msg: "nope"});
return {isError: r.isError, output: r.output};
`, func(tc *tool.ToolContext) { tc.OwnerID = "bob" })
	if !env.OK {
		t.Fatalf("program should complete with failed subcall: %+v", env)
	}
	var out map[string]any
	_ = json.Unmarshal(env.Result, &out)
	if out["isError"] != true || !strings.Contains(fmt.Sprint(out["output"]), "owner") {
		t.Fatalf("owner gate not enforced in subcall: %+v", out)
	}
	if echo.calls.Load() != 0 {
		t.Fatal("tool should not execute on owner mismatch")
	}
}

type fakeInteractor struct {
	mu        sync.Mutex
	approvals int
	askCalls  int
	delay     time.Duration
	decision  bool
}

func (f *fakeInteractor) Approve(ctx context.Context, req tool.ApprovalRequest) (tool.ApprovalDecision, error) {
	f.mu.Lock()
	f.approvals++
	delay := f.delay
	decision := f.decision
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return tool.ApprovalDecision{Allow: false}, ctx.Err()
		}
	}
	return tool.ApprovalDecision{Allow: decision}, nil
}

func (f *fakeInteractor) Ask(ctx context.Context, req tool.AskRequest) (tool.AskDecision, error) {
	f.mu.Lock()
	f.askCalls++
	f.mu.Unlock()
	return tool.AskDecision{Cancelled: false, Answers: json.RawMessage(`{}`)}, nil
}

func TestApprovalPausesWallClock(t *testing.T) {
	guarded := echoTool("Guarded", false, false)
	guarded.perm = func(json.RawMessage, *tool.ToolContext) *types.PermissionResult {
		return &types.PermissionResult{Behavior: types.PermissionAsk, Reason: "needs approval"}
	}
	cfg := DefaultConfig()
	cfg.DefaultWallMS = 120
	cfg.MaxWallMS = 2000
	cfg.ShutdownGraceMS = 300
	h := newHarness(t, cfg, guarded)
	interactor := &fakeInteractor{delay: 180 * time.Millisecond, decision: true}
	_, env := h.runCode(t, context.Background(), `
const r = await tools.Guarded({msg: "ok"});
return r.output;
`, func(tc *tool.ToolContext) { tc.Interactor = interactor })
	if !env.OK || env.Status != statusCompleted {
		t.Fatalf("approval wait should pause wall clock, got: %+v", env)
	}
	if string(env.Result) != `"ok"` {
		t.Fatalf("unexpected result: %s", env.Result)
	}
	if env.Stats.ApprovalWaitCount != 1 || env.Stats.ApprovalWaitMs < 100 {
		t.Fatalf("approval wait not recorded: %+v", env.Stats)
	}
	if guarded.calls.Load() != 1 {
		t.Fatalf("guarded tool should run after approval, calls=%d", guarded.calls.Load())
	}
}

func TestGovernanceToolAllowedGateRejectsSubcall(t *testing.T) {
	allowed := echoTool("Allowed", true, true)
	blocked := echoTool("Blocked", true, true)
	h := newHarness(t, DefaultConfig(), allowed, blocked)
	_, env := h.runCode(t, context.Background(), `
const out = {};
try {
  const r = await tools.Allowed({msg: "yes"});
  out.allowed = r.output;
} catch (e) {
  out.allowed = "ERR:" + ((e && e.message) ? e.message : String(e));
}
try {
  await tools.Blocked({msg: "no"});
  out.blocked = "NO_ERROR";
} catch (e) {
  out.blocked = (e && e.message) ? e.message : String(e);
}
return out;
`, func(tc *tool.ToolContext) {
		tc.ToolAllowed = func(name string) bool { return name == "Allowed" }
	})
	if !env.OK {
		t.Fatalf("program failed: %+v", env)
	}
	var out map[string]string
	_ = json.Unmarshal(env.Result, &out)
	if out["allowed"] != "yes" {
		t.Fatalf("allowed tool failed: %+v", out)
	}
	if !strings.Contains(out["blocked"], "PTC_TOOL_NOT_ALLOWED") {
		t.Fatalf("blocked tool should be rejected: %+v", out)
	}
	if blocked.calls.Load() != 0 || allowed.calls.Load() != 1 {
		t.Fatalf("unexpected execution counts: allowed=%d blocked=%d", allowed.calls.Load(), blocked.calls.Load())
	}
	if env.Stats.RejectedCalls != 1 || env.Stats.ToolExecuted != 1 {
		t.Fatalf("unexpected stats: %+v", env.Stats)
	}
}

func TestBashIsAvailableAndSerial(t *testing.T) {
	// logEvents records start/end ordering across subcalls.
	var mu sync.Mutex
	var events []string
	active := 0
	maxActive := 0
	var activeBash, activeRead atomic.Int32
	overlap := atomic.Bool{}
	recordStart := func(name string) {
		mu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		events = append(events, "start:"+name)
		mu.Unlock()
		if name == "Bash" {
			activeBash.Add(1)
			if activeRead.Load() > 0 {
				overlap.Store(true)
			}
		} else {
			activeRead.Add(1)
			if activeBash.Load() > 0 {
				overlap.Store(true)
			}
		}
	}
	recordEnd := func(name string) {
		if name == "Bash" {
			activeBash.Add(-1)
		} else {
			activeRead.Add(-1)
		}
		mu.Lock()
		active--
		events = append(events, "end:"+name)
		mu.Unlock()
	}
	makeTool := func(name string, ro, cs bool, sleep time.Duration) *fakeTool {
		return &fakeTool{
			name: name, ro: ro, cs: cs,
			call: func(ctx context.Context, input json.RawMessage, tc *tool.ToolContext) (*tool.ToolResult, error) {
				var m map[string]any
				_ = json.Unmarshal(input, &m)
				id := fmt.Sprint(m["id"])
				label := name
				if id != "<nil>" {
					label += ":" + id
				}
				recordStart(name)
				defer recordEnd(name)
				select {
				case <-time.After(sleep):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return &tool.ToolResult{Content: label}, nil
			},
		}
	}
	read := makeTool("Read", true, true, 50*time.Millisecond)
	bash := makeTool("Bash", false, false, 30*time.Millisecond)
	cfg := DefaultConfig()
	cfg.MaxParallel = 2
	h := newHarness(t, cfg, read, bash)
	_, env := h.runCode(t, context.Background(), `
const rs = await Promise.all([
  tools.Read({id: "r1"}),
  tools.Bash({id: "b1"}),
  tools.Read({id: "r2"}),
  tools.Read({id: "r3"}),
]);
return rs.map(r => r.output);
`)
	if !env.OK {
		t.Fatalf("scheduling program failed: %+v", env)
	}
	if overlap.Load() {
		t.Fatalf("Bash must never overlap with reads; events=%v", events)
	}
	if bash.calls.Load() != 1 || read.calls.Load() != 3 {
		t.Fatalf("unexpected call counts: read=%d bash=%d", read.calls.Load(), bash.calls.Load())
	}
	// Bash queued behind r1 must wait for r1, then block r2/r3 until done.
	pos := func(ev string) int {
		for i, e := range events {
			if e == ev {
				return i
			}
		}
		return -1
	}
	if pos("start:Read") >= pos("start:Bash") && pos("start:Read") != -1 {
		// r1 should have started before Bash; there could be another Read later.
	}
	iEndR1 := -1
	for i, e := range events {
		if e == "end:Read" {
			iEndR1 = i
			break
		}
	}
	iStartBash := -1
	iEndBash := -1
	for i, e := range events {
		if e == "start:Bash" {
			iStartBash = i
		}
		if e == "end:Bash" {
			iEndBash = i
		}
	}
	if iEndR1 < 0 || iStartBash < 0 || iEndBash < 0 || iEndR1 > iStartBash {
		t.Fatalf("Bash should start after first Read finishes (no overlap): %v", events)
	}
	// Remaining Reads must start after Bash ends (head-of-line blocking).
	startsAfterBash := 0
	for i := iEndBash + 1; i < len(events); i++ {
		if events[i] == "start:Read" {
			startsAfterBash++
		}
	}
	if startsAfterBash < 2 {
		t.Fatalf("both remaining reads should start after Bash finishes: %v", events)
	}
	if maxActive < 2 {
		t.Fatalf("expected concurrent reads after serial call (maxActive=%d, events=%v)", maxActive, events)
	}
}
