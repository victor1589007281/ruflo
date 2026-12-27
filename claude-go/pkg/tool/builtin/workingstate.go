package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
	"github.com/anthropic/claude-go/pkg/workstate"
)

const WorkingStateToolName = "working_state"

// WorkingStateTool lets a workflow subagent maintain a small, durable-for-the-run
// working-state ledger (corrections, constraints, decisions, todos, questions,
// gaps, facts, notes). Mutations are idempotent by operationId; the engine
// injects the rendered state at the conversation tail and fully re-injects it
// after compaction.
type WorkingStateTool struct{}

func NewWorkingStateTool() *WorkingStateTool { return &WorkingStateTool{} }

func (t *WorkingStateTool) Name() string { return WorkingStateToolName }

func (t *WorkingStateTool) Description() string {
	return `Maintain the run's working-state ledger: small, high-signal facts and open items that must survive context compaction.
Use it to record user corrections/constraints, decisions, todos, open questions, context gaps, verified facts and notes; update or close items when resolved.
Operations: list (read-only), add, update, close, reopen. Every mutation should carry a unique operationId (e.g. "todo-1"); retries with the same operationId are idempotent.
Keep entries short and concrete (paths/line numbers/decisions). Do not store secrets or bulky logs. Active state is injected in the conversation tail; after compaction the full state is re-injected.`
}

func (t *WorkingStateTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"operation": {"type": "string", "enum": ["list", "add", "update", "close", "reopen"], "description": "Ledger operation."},
			"id": {"type": "string", "description": "Entry ID for update/close/reopen (e.g. ws-1)."},
			"kind": {"type": "string", "enum": ["correction", "constraint", "decision", "todo", "question", "gap", "fact", "note"], "description": "Entry kind (defaults to note on add)."},
			"text": {"type": "string", "description": "Entry text (required for add; optional replacement for update)."},
			"operationId": {"type": "string", "description": "Optional idempotency key for mutations."}
		},
		"required": ["operation"],
		"additionalProperties": false
	}`)
}

type workingStateInput struct {
	Operation   string `json:"operation"`
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Text        string `json:"text"`
	OperationID string `json:"operationId"`
}

func parseWorkingStateInput(input json.RawMessage) (workingStateInput, error) {
	var in workingStateInput
	if len(strings.TrimSpace(string(input))) == 0 {
		return in, fmt.Errorf("input is empty; operation is required")
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return in, err
	}
	in.Operation = strings.ToLower(strings.TrimSpace(in.Operation))
	if in.Operation == "" {
		return in, fmt.Errorf("operation is required")
	}
	return in, nil
}

func (t *WorkingStateTool) IsReadOnly(input json.RawMessage) bool {
	in, err := parseWorkingStateInput(input)
	if err != nil {
		return false
	}
	return in.Operation == "list"
}

func (t *WorkingStateTool) IsConcurrencySafe(input json.RawMessage) bool {
	return t.IsReadOnly(input)
}

func (t *WorkingStateTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolContext) *types.PermissionResult {
	return nil
}

func (t *WorkingStateTool) Call(_ context.Context, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	in, err := parseWorkingStateInput(input)
	if err != nil {
		return &tool.ToolResult{Content: fmt.Sprintf("working_state input error: %v", err), IsError: true}, nil
	}
	if tctx == nil || tctx.WorkingState == nil {
		return &tool.ToolResult{Content: "working_state unavailable: this run has no working-state ledger enabled", IsError: true}, nil
	}
	ledger := tctx.WorkingState
	if in.Operation == "list" {
		rendered := ledger.RenderFull(workstate.DefaultRenderMaxBytes)
		if rendered == "" {
			rendered = "<working_state>\n(empty)\n</working_state>"
		}
		stats, _ := json.Marshal(ledger.Stats())
		return &tool.ToolResult{Content: rendered + "\nstats: " + string(stats)}, nil
	}
	entry, changed, err := ledger.Apply(0, workstate.Operation{
		Operation:   in.Operation,
		ID:          in.ID,
		Kind:        in.Kind,
		Text:        in.Text,
		OperationID: in.OperationID,
	})
	if err != nil {
		return &tool.ToolResult{Content: fmt.Sprintf("working_state %s failed: %v", in.Operation, err), IsError: true}, nil
	}
	payload := map[string]any{
		"changed": changed,
		"entry":   entry,
		"stats":   ledger.Stats(),
	}
	raw, _ := json.Marshal(payload)
	rendered := ledger.RenderFull(workstate.DefaultRenderMaxBytes)
	if rendered != "" {
		return &tool.ToolResult{Content: string(raw) + "\n" + rendered}, nil
	}
	return &tool.ToolResult{Content: string(raw)}, nil
}
