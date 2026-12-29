package goal

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// Tool names registered in the claude-go engine tool table.
const (
	ToolNameSetGoal   = "SetGoal"
	ToolNamePauseGoal = "PauseGoal"
	ToolNameGetGoal   = "GetGoal"
)

// ManagerToolService is the narrow Manager surface consumed by the tools.
type ManagerToolService interface {
	SetGoalFromTool(ctx context.Context, sessionID, turnID, condition string, askUser bool) (string, error)
	PauseGoalFromTool(ctx context.Context, sessionID, turnID, reason string) (string, error)
	GetGoalJSON(sessionID string) (string, error)
}

// NewTools returns the three goal tools bound to a manager.
func NewTools(svc ManagerToolService, cfgFn func() Config) []tool.Tool {
	if cfgFn == nil {
		cfgFn = DefaultConfig
	}
	return []tool.Tool{
		&setGoalTool{svc: svc, cfgFn: cfgFn},
		&pauseGoalTool{svc: svc, cfgFn: cfgFn},
		&getGoalTool{svc: svc, cfgFn: cfgFn},
	}
}

func goalToolSession(tctx *tool.ToolContext) string {
	if tctx == nil {
		return ""
	}
	return tctx.SessionID
}

func goalToolTurn(tctx *tool.ToolContext) string {
	// ToolContext has no explicit turn id; session-scoped SetTurnID guards use
	// the active goal turn key when available via SessionID fallback.
	return ""
}

func isSubagentContext(tctx *tool.ToolContext) bool {
	if tctx == nil {
		return false
	}
	return strings.TrimSpace(string(tctx.AgentID)) != ""
}

func isPlanMode(tctx *tool.ToolContext) bool {
	if tctx == nil {
		return false
	}
	return tctx.PermissionMode == types.PermissionModePlan
}

// -----------------------------------------------------------------------------
// SetGoal
// -----------------------------------------------------------------------------

type setGoalTool struct {
	svc   ManagerToolService
	cfgFn func() Config
}

func (t *setGoalTool) Name() string        { return ToolNameSetGoal }
func (t *setGoalTool) Description() string { return SetGoalDescription }
func (t *setGoalTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"condition":{"type":"string","maxLength":500,"description":"500 characters. One stop-check goal is active at a time; a newly approved goal replaces the current one."},"ask_user":{"type":"boolean","description":"Ask the user to approve this goal before it takes effect."}},"required":["condition"]}`)
}
func (t *setGoalTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (t *setGoalTool) CheckPermissions(json.RawMessage, *tool.ToolContext) *types.PermissionResult {
	return nil
}
func (t *setGoalTool) IsReadOnly(json.RawMessage) bool { return false }

func (t *setGoalTool) Call(ctx context.Context, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	cfg := t.cfgFn()
	if !cfg.ControllerEnabled() || cfg.ModelProposedGoals == "disabled" {
		return &tool.ToolResult{Content: "SetGoal is disabled for this session. Ask the user to run /goal instead.", IsError: true}, nil
	}
	if isSubagentContext(tctx) {
		return &tool.ToolResult{Content: "Session goals can only be set from the main session context, not from an agent.", IsError: true}, nil
	}
	if isPlanMode(tctx) {
		return &tool.ToolResult{Content: "Plan mode is active; /goal cannot be set until you leave plan mode.", IsError: true}, nil
	}
	var in struct {
		Condition string `json:"condition"`
		AskUser   *bool  `json:"ask_user"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return &tool.ToolResult{Content: "Invalid input: " + err.Error(), IsError: true}, nil
	}
	cond := strings.TrimSpace(in.Condition)
	if cond == "" {
		return &tool.ToolResult{Content: "The condition is empty. Give a visible stopping condition.", IsError: true}, nil
	}
	if len([]rune(cond)) > 500 {
		return &tool.ToolResult{Content: "The condition is too long: SetGoal accepts at most 500 characters. Shorten it and try again.", IsError: true}, nil
	}
	ask := false
	if in.AskUser != nil {
		ask = *in.AskUser
	}
	sid := goalToolSession(tctx)
	if sid == "" {
		return &tool.ToolResult{Content: "No session context available for the goal.", IsError: true}, nil
	}
	res, err := t.svc.SetGoalFromTool(ctx, sid, goalToolTurn(tctx), cond, ask)
	if err != nil {
		return &tool.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	return &tool.ToolResult{Content: res}, nil
}

// -----------------------------------------------------------------------------
// PauseGoal
// -----------------------------------------------------------------------------

type pauseGoalTool struct {
	svc   ManagerToolService
	cfgFn func() Config
}

func (t *pauseGoalTool) Name() string        { return ToolNamePauseGoal }
func (t *pauseGoalTool) Description() string { return PauseGoalDescription }
func (t *pauseGoalTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"reason":{"type":"string","maxLength":500,"description":"A visible reason for pausing the goal."}},"required":["reason"]}`)
}
func (t *pauseGoalTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (t *pauseGoalTool) CheckPermissions(json.RawMessage, *tool.ToolContext) *types.PermissionResult {
	return nil
}
func (t *pauseGoalTool) IsReadOnly(json.RawMessage) bool { return false }

func (t *pauseGoalTool) Call(ctx context.Context, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	cfg := t.cfgFn()
	if !cfg.ControllerEnabled() {
		return &tool.ToolResult{Content: "PauseGoal is disabled for this session.", IsError: true}, nil
	}
	if isSubagentContext(tctx) {
		return &tool.ToolResult{Content: "pause goal in an agent context: session goals can only be paused from the main session.", IsError: true}, nil
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return &tool.ToolResult{Content: "Invalid input: " + err.Error(), IsError: true}, nil
	}
	cleaned := CleanInvisibleReason(in.Reason)
	if cleaned == "" {
		return &tool.ToolResult{Content: PauseGoalResultEmpty, IsError: true}, nil
	}
	if len([]rune(cleaned)) > 500 {
		return &tool.ToolResult{Content: "The reason is too long: PauseGoal accepts at most 500 characters.", IsError: true}, nil
	}
	display := SanitizeDisplayReason(in.Reason)
	if len([]rune(display)) > 500 {
		display = string([]rune(display)[:500])
	}
	sid := goalToolSession(tctx)
	if sid == "" {
		return &tool.ToolResult{Content: PauseGoalResultNone, IsError: true}, nil
	}
	res, err := t.svc.PauseGoalFromTool(ctx, sid, goalToolTurn(tctx), display)
	if err != nil {
		return &tool.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	return &tool.ToolResult{Content: res}, nil
}

// -----------------------------------------------------------------------------
// GetGoal
// -----------------------------------------------------------------------------

type getGoalTool struct {
	svc   ManagerToolService
	cfgFn func() Config
}

func (t *getGoalTool) Name() string        { return ToolNameGetGoal }
func (t *getGoalTool) Description() string { return GetGoalDescription }
func (t *getGoalTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (t *getGoalTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (t *getGoalTool) CheckPermissions(json.RawMessage, *tool.ToolContext) *types.PermissionResult {
	return nil
}
func (t *getGoalTool) IsReadOnly(json.RawMessage) bool { return true }

func (t *getGoalTool) Call(ctx context.Context, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	sid := goalToolSession(tctx)
	out, err := t.svc.GetGoalJSON(sid)
	if err != nil {
		return &tool.ToolResult{Content: fmt.Sprintf("GetGoal failed: %v", err), IsError: true}, nil
	}
	return &tool.ToolResult{Content: out}, nil
}

// GetGoalPayload renders the native-compatible JSON payload for GetGoal.
func GetGoalPayload(st GoalState, ok bool) string {
	if !ok || st.GoalID == "" {
		return `{"condition":null,"paused":false,"lastReason":""}`
	}
	paused := st.Status == StatusPaused
	payload := map[string]any{
		"condition":  st.Condition,
		"paused":     paused,
		"lastReason": st.LastReason,
	}
	b, _ := json.Marshal(payload)
	// keep native field order condition,paused,lastReason
	type ordered struct {
		Condition  any    `json:"condition"`
		Paused     bool   `json:"paused"`
		LastReason string `json:"lastReason"`
	}
	b, _ = json.Marshal(ordered{Condition: st.Condition, Paused: paused, LastReason: st.LastReason})
	return string(b)
}
