package ptc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// ToolName is the model-visible tool name.
const ToolName = "run_code"

const defaultDescription = "Programmatic tool calling"

// maxDescriptionRunes bounds the optional description carried in the envelope.
const maxDescriptionRunes = 1024

// directOnlyTools are interaction/control/delegation tools that cannot be
// invoked programmatically from run_code. All subcalls still go through
// RunToolUse; this is an eligibility policy, not a permission bypass.
var directOnlyTools = map[string]bool{
	"AskUserQuestion":       true,
	"EnterPlanMode":         true,
	"ExitPlanMode":          true,
	"EnterWorktree":         true,
	"ExitWorktree":          true,
	"CronCreate":            true,
	"CronDelete":            true,
	"CronList":              true,
	"Rewind":                true,
	"Skill":                 true,
	"StructuredOutput":      true,
	"ToolSearch":            true,
	"plan_next":             true,
	"Agent":                 true,
	"Task":                  true,
	"delegate_task":         true,
	"Workflow":              true,
	"run_code":              true,
	"advisor":               true,
	"TodoWrite":             true,
	"TaskOutput":            true,
	"TaskStop":              true,
	"TaskCreate":            true,
	"TaskGet":               true,
	"TaskUpdate":            true,
	"TaskList":              true,
	"MCPToolSearch":         true,
	"MCPToolInvoke":         true,
	"mcp_invoke":            true,
	"pool_search":           true,
	"pool_load":             true,
	"pool_release":          true,
	"FeishuSendFile":        true,
	"TeamQuery":             true,
	"TeamCreate":            true,
	"TeamDelete":            true,
	"webapp_session_create": true,
	"bot_classify_sessions": true,
}

var directOnlyPrefixes = []string{"bot_", "evo_"}

// IsDirectOnly reports whether a tool name is disallowed for programmatic
// invocation inside run_code.
func IsDirectOnly(name string) bool {
	if directOnlyTools[name] {
		return true
	}
	for _, p := range directOnlyPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

var prototypeKeys = map[string]bool{
	"__proto__":            true,
	"constructor":          true,
	"prototype":            true,
	"toString":             true,
	"valueOf":              true,
	"hasOwnProperty":       true,
	"isPrototypeOf":        true,
	"propertyIsEnumerable": true,
	"toLocaleString":       true,
	"__defineGetter__":     true,
	"__defineSetter__":     true,
	"__lookupGetter__":     true,
	"__lookupSetter__":     true,
}

func isUnsafeToolKey(name string) bool {
	return name == "" || prototypeKeys[name] || strings.HasPrefix(name, "__")
}

// Stats is the per-invocation or cumulative PTC observability snapshot.
type Stats struct {
	Requests          int   `json:"requests"`
	Completed         int   `json:"completed"`
	GuestErrors       int   `json:"guest_errors"`
	Timeouts          int   `json:"timeouts"`
	Cancels           int   `json:"cancels"`
	SetupFailed       int   `json:"setup_failed"`
	InvalidInputs     int   `json:"invalid_inputs"`
	ToolCalls         int   `json:"tool_calls"`
	ToolExecuted      int   `json:"tool_executed"`
	ToolErrors        int   `json:"tool_errors"`
	RejectedCalls     int   `json:"rejected_calls"`
	ParallelPeak      int   `json:"parallel_peak"`
	ToolDurationMs    int64 `json:"tool_duration_ms"`
	DurationMs        int64 `json:"duration_ms"`
	ActiveDurationMs  int64 `json:"active_duration_ms"`
	ResultTooLarge    int   `json:"result_too_large"`
	StoreCommits      int   `json:"store_commits"`
	StoreDiscards     int   `json:"store_discards"`
	ApprovalWaitCount int   `json:"approval_wait_count"`
	ApprovalWaitMs    int64 `json:"approval_wait_ms"`
	ConsoleTruncated  int   `json:"console_truncated"`
	OuterTruncated    int   `json:"outer_truncated"`
}

// ChildCallSummary is a compact record of one subcall in the outer envelope.
type ChildCallSummary struct {
	ID          string `json:"id"`
	Tool        string `json:"tool"`
	Serial      bool   `json:"serial,omitempty"`
	Status      string `json:"status"`
	IsError     bool   `json:"is_error,omitempty"`
	ErrorCode   string `json:"error_code,omitempty"`
	DurationMs  int64  `json:"duration_ms,omitempty"`
	ResultBytes int    `json:"result_bytes,omitempty"`
}

type envelope struct {
	OK               bool               `json:"ok"`
	Status           string             `json:"status"`
	Description      string             `json:"description,omitempty"`
	Result           json.RawMessage    `json:"result,omitempty"`
	Error            string             `json:"error,omitempty"`
	Console          string             `json:"console,omitempty"`
	ConsoleTruncated bool               `json:"console_truncated,omitempty"`
	ToolCalls        int                `json:"tool_calls"`
	DurationMs       int64              `json:"duration_ms"`
	StoreCommitted   bool               `json:"store_committed"`
	Spilled          bool               `json:"spilled,omitempty"`
	ArtifactPath     string             `json:"artifact_path,omitempty"`
	ArtifactBytes    int                `json:"artifact_bytes,omitempty"`
	ResultPreview    string             `json:"result_preview,omitempty"`
	SpillError       string             `json:"spill_error,omitempty"`
	Stats            Stats              `json:"stats"`
	ChildCalls       []ChildCallSummary `json:"child_calls,omitempty"`
}

// RunCodeTool exposes the run_code PTC tool.
type RunCodeTool struct {
	reg   *tool.Registry
	cfg   Config
	desc  string
	store *Store

	mu     sync.Mutex
	totals Stats
}

// NewRunCodeTool creates the tool (does not register it).
func NewRunCodeTool(reg *tool.Registry, cfg Config) *RunCodeTool {
	cfg.Normalize()
	return &RunCodeTool{
		reg:   reg,
		cfg:   cfg,
		desc:  buildToolDescription(cfg),
		store: NewStore(),
	}
}

// MaybeRegister registers run_code when the environment toggle is enabled.
func MaybeRegister(reg *tool.Registry) *RunCodeTool {
	return RegisterIfEnabled(reg, ConfigFromEnv())
}

// RegisterIfEnabled registers run_code only when cfg.Enabled is true.
func RegisterIfEnabled(reg *tool.Registry, cfg Config) *RunCodeTool {
	if reg == nil || !cfg.Enabled {
		return nil
	}
	t := NewRunCodeTool(reg, cfg)
	reg.Register(t)
	return t
}

func buildToolDescription(cfg Config) string {
	return fmt.Sprintf(`Execute a JavaScript program that orchestrates this session's tools programmatically (Programmatic Tool Calling).

The code runs as the body of an async function. Call host tools with await tools.<name>(args); each call resolves to:
  { isError, status, output, data }
where status is "completed" or "failed", output is the tool result text, and data carries structured facts (tool, exitCode when available, files, etc).
Subcall failures resolve with isError=true (inspect output/data) rather than throwing; Bash exit codes are in data.exitCode.

Scheduling and eligibility:
- Read-only/concurrency-safe tools (Read, Grep, Glob, WebFetch, etc.) run in parallel up to %d at once.
- Bash, writes/edits, MCP tools and other non-concurrency-safe tools run serially and exclusively. A waiting serial call at the head of the queue blocks later parallel calls so it cannot be starved. Bash is available for data processing.
- Interaction/control/delegation tools cannot be called programmatically and reject with: PTC cannot invoke <name> programmatically.
- Use Promise.all for parallel reads. Aggregate/filter in code and return a compact result instead of dumping full outputs into context.

Session KV:
- store(key, value, desc) stages a JSON-serializable value; load(key) reads staged values first then committed session values (or undefined).
- Staged writes commit only when the program finishes normally or throws a JavaScript error. Timeout, cancellation and setup failure discard staged writes.

Console and limits:
- console.log/info/warn/error/debug are captured (truncated at %d bytes). readDeadlineAtMs() and readDeadlinePaused() expose the wall-clock deadline; approval waits and pre-tool hooks pause the wall clock.
- Wall clock limit: %d ms by default (timeout_ms overrides, clamped to %d ms).
- At most %d tool calls per program (failed/rejected calls count); further calls reject with PTC_TOOL_CALL_LIMIT_EXCEEDED and the program may continue.
- Single subcall result limit %d bytes; unconsumed results across parallel calls are capped at %d bytes (over-limit subcalls fail with PTC_RESULT_TOO_LARGE; the tool already ran).
- Outer envelope is capped at %d bytes; larger envelopes are spilled to an artifact and summarized.
- Return any JSON-serializable value; it becomes the result field of the outer JSON envelope.`,
		cfg.MaxParallel, cfg.ConsoleBytes, cfg.DefaultWallMS, cfg.MaxWallMS,
		cfg.MaxToolCalls, cfg.MaxResultBytes, cfg.MaxUnconsumedResultBytes, cfg.OuterResultBytes)
}

func (t *RunCodeTool) Name() string { return ToolName }

func (t *RunCodeTool) Description() string { return t.desc }

func (t *RunCodeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "code": {
      "type": "string",
      "description": "JavaScript program body (async function body). Use await tools.<name>(args), store/load, console.*, return a JSON-serializable value."
    },
    "description": {
      "type": "string",
      "description": "Short non-empty description of the program's intent (<=1024 chars; blank falls back to a default)."
    },
    "timeout_ms": {
      "type": "number",
      "description": "Optional wall-clock timeout in milliseconds (positive; clamped to the configured maximum; non-positive uses the default)."
    }
  },
  "required": ["code"]
}`)
}

func (t *RunCodeTool) IsConcurrencySafe(json.RawMessage) bool { return false }

func (t *RunCodeTool) IsReadOnly(json.RawMessage) bool { return false }

func (t *RunCodeTool) CheckPermissions(json.RawMessage, *tool.ToolContext) *types.PermissionResult {
	return nil
}

// Store returns the committed session store (tests/observability).
func (t *RunCodeTool) Store() *Store { return t.store }

// Stats returns a copy of cumulative stats across run_code invocations.
func (t *RunCodeTool) Stats() Stats {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.totals
}

// Config returns the normalized configuration.
func (t *RunCodeTool) Config() Config { return t.cfg }

func (t *RunCodeTool) mergeStats(s Stats) {
	t.mu.Lock()
	defer t.mu.Unlock()
	tt := &t.totals
	tt.Requests += s.Requests
	tt.Completed += s.Completed
	tt.GuestErrors += s.GuestErrors
	tt.Timeouts += s.Timeouts
	tt.Cancels += s.Cancels
	tt.SetupFailed += s.SetupFailed
	tt.InvalidInputs += s.InvalidInputs
	tt.ToolCalls += s.ToolCalls
	tt.ToolExecuted += s.ToolExecuted
	tt.ToolErrors += s.ToolErrors
	tt.RejectedCalls += s.RejectedCalls
	if s.ParallelPeak > tt.ParallelPeak {
		tt.ParallelPeak = s.ParallelPeak
	}
	tt.ToolDurationMs += s.ToolDurationMs
	tt.DurationMs += s.DurationMs
	tt.ActiveDurationMs += s.ActiveDurationMs
	tt.ResultTooLarge += s.ResultTooLarge
	tt.StoreCommits += s.StoreCommits
	tt.StoreDiscards += s.StoreDiscards
	tt.ApprovalWaitCount += s.ApprovalWaitCount
	tt.ApprovalWaitMs += s.ApprovalWaitMs
	tt.ConsoleTruncated += s.ConsoleTruncated
	tt.OuterTruncated += s.OuterTruncated
}

type runCodeInput struct {
	Code        string
	Description string
	Timeout     time.Duration
}

func parseRunCodeInput(raw json.RawMessage, cfg Config) (runCodeInput, error) {
	var in struct {
		Code        string   `json:"code"`
		Description string   `json:"description"`
		TimeoutMS   *float64 `json:"timeout_ms"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return runCodeInput{}, fmt.Errorf("invalid JSON input: %w", err)
	}
	if strings.TrimSpace(in.Code) == "" {
		return runCodeInput{}, errors.New("code must be a non-empty string")
	}
	desc := strings.TrimSpace(in.Description)
	if desc == "" {
		desc = defaultDescription
	}
	desc = clipRunes(desc, maxDescriptionRunes)

	wallMS := float64(cfg.DefaultWallMS)
	if in.TimeoutMS != nil {
		ms := *in.TimeoutMS
		if ms > 0 {
			if ms > float64(cfg.MaxWallMS) {
				ms = float64(cfg.MaxWallMS)
			}
			wallMS = ms
		}
	}
	// Guard the float->Duration conversion against overflow even with an
	// extreme MaxWallMS override.
	const maxDurationMS = float64(math.MaxInt64 / int64(time.Millisecond))
	if wallMS > maxDurationMS {
		wallMS = maxDurationMS
	}
	wall := time.Duration(wallMS * float64(time.Millisecond))
	if wall <= 0 {
		wall = time.Duration(cfg.DefaultWallMS) * time.Millisecond
	}
	return runCodeInput{Code: in.Code, Description: desc, Timeout: wall}, nil
}

func (t *RunCodeTool) Call(ctx context.Context, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	in, err := parseRunCodeInput(input, t.cfg)
	if err != nil {
		t.mergeStats(Stats{Requests: 1, InvalidInputs: 1})
		return &tool.ToolResult{
			Content: fmt.Sprintf("run_code input error: %v", err),
			IsError: true,
		}, nil
	}
	inv := newInvocation(t, ctx, tctx, in)
	content, isErr, trust, stats := inv.run()
	t.mergeStats(stats)
	return &tool.ToolResult{Content: content, IsError: isErr, Trust: trust}, nil
}

func clipBytesUTF8(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		if r == utf8.RuneError && size == 1 {
			s = s[:len(s)-1]
			continue
		}
		break
	}
	return s
}

func clipRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max])
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// writeSpillArtifact persists an oversized outer envelope to the workspace's
// standard tool-result artifact directory (content-addressed), with a temp-dir
// fallback when no workspace is available.
func writeSpillArtifact(cwd string, raw []byte) (string, error) {
	sum := sha256.Sum256(raw)
	name := fmt.Sprintf("%s-%s.json", ToolName, hex.EncodeToString(sum[:])[:12])
	var dirs []string
	if d := tool.ToolResultArtifactDir(cwd); d != "" {
		dirs = append(dirs, d)
	}
	dirs = append(dirs, filepath.Join(os.TempDir(), "claude-go-ptc"))
	var firstErr error
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		return path, nil
	}
	if firstErr == nil {
		firstErr = errors.New("no writable artifact directory")
	}
	return "", firstErr
}

// fitOuterEnvelope shrinks a spill-summary envelope until it fits the byte
// budget, dropping preview/console/error text first.
func fitOuterEnvelope(env envelope, limit int) string {
	b, err := marshalNoEscape(env)
	if err == nil && len(b) <= limit {
		return string(b)
	}
	shrink := func(s string) string {
		if len(s) == 0 {
			return s
		}
		n := len(s) / 2
		if n == 0 {
			return ""
		}
		return clipBytesUTF8(s, n)
	}
	for i := 0; i < 64 && (err != nil || len(b) > limit); i++ {
		progressed := false
		switch {
		case len(env.ResultPreview) > 0:
			env.ResultPreview = shrink(env.ResultPreview)
			progressed = true
		case len(env.Console) > 0:
			env.Console = shrink(env.Console)
			progressed = true
		case len(env.Error) > 0:
			env.Error = shrink(env.Error)
			progressed = true
		case env.ChildCalls != nil:
			env.ChildCalls = nil
			progressed = true
		}
		if !progressed {
			break
		}
		b, err = marshalNoEscape(env)
		if err == nil && len(b) <= limit {
			return string(b)
		}
	}
	// Last resort: a minimal JSON object; if even that does not fit, clip to
	// the budget (tests may set a tiny OuterResultBytes).
	minimal := struct {
		OK            bool   `json:"ok"`
		Status        string `json:"status"`
		Spilled       bool   `json:"spilled"`
		ArtifactPath  string `json:"artifact_path,omitempty"`
		ArtifactBytes int    `json:"artifact_bytes,omitempty"`
		SpillError    string `json:"spill_error,omitempty"`
	}{
		OK: env.OK, Status: env.Status, Spilled: env.Spilled,
		ArtifactPath: env.ArtifactPath, ArtifactBytes: env.ArtifactBytes,
		SpillError: env.SpillError,
	}
	b, err = marshalNoEscape(minimal)
	if err != nil {
		return `{"ok":false,"status":"failed","spilled":true}`
	}
	if len(b) <= limit || limit <= 0 {
		return string(b)
	}
	return string(b[:limit])
}
