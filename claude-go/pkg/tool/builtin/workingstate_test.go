package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/workstate"
)

func TestWorkingStateToolUnavailableWithoutLedger(t *testing.T) {
	ts := NewWorkingStateTool()
	res, err := ts.Call(context.Background(), json.RawMessage(`{"operation":"list"}`), &tool.ToolContext{})
	if err != nil {
		t.Fatalf("Call error: %v", err)
	}
	if res == nil || !res.IsError || !strings.Contains(res.Content, "unavailable") {
		t.Fatalf("expected unavailable error, got %+v", res)
	}
}

func TestWorkingStateToolOperationsAndIdempotency(t *testing.T) {
	ledger := workstate.New()
	tctx := &tool.ToolContext{WorkingState: ledger}
	ts := NewWorkingStateTool()
	if ts.Name() != WorkingStateToolName {
		t.Fatalf("name = %q", ts.Name())
	}
	if !ts.IsReadOnly(json.RawMessage(`{"operation":"list"}`)) {
		t.Fatal("list must be read-only")
	}
	if ts.IsReadOnly(json.RawMessage(`{"operation":"add"}`)) {
		t.Fatal("add must not be read-only")
	}
	if ts.IsConcurrencySafe(json.RawMessage(`{"operation":"add"}`)) {
		t.Fatal("add must not be concurrency-safe")
	}

	// list on empty ledger should succeed with an explicit empty block.
	res, err := ts.Call(context.Background(), json.RawMessage(`{"operation":"list"}`), tctx)
	if err != nil || res.IsError || !strings.Contains(res.Content, "(empty)") {
		t.Fatalf("empty list = %+v err=%v", res, err)
	}

	res, err = ts.Call(context.Background(), json.RawMessage(`{"operation":"add","kind":"todo","text":"audit page A","operationId":"op-1"}`), tctx)
	if err != nil || res.IsError {
		t.Fatalf("add = %+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "audit page A") || !strings.Contains(res.Content, `"changed":true`) {
		t.Fatalf("add output incomplete: %s", res.Content)
	}
	// Same operationId must be idempotent (changed=false, no new entry).
	res, err = ts.Call(context.Background(), json.RawMessage(`{"operation":"add","kind":"todo","text":"different","operationId":"op-1"}`), tctx)
	if err != nil || res.IsError {
		t.Fatalf("dup add = %+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, `"changed":false`) {
		t.Fatalf("duplicate operationId should be idempotent: %s", res.Content)
	}
	if st := ledger.Stats(); st.Entries != 1 || st.Revision != 1 {
		t.Fatalf("stats after dup = %+v", st)
	}

	entry := ledger.OpenTodos()[0]
	closeInput, _ := json.Marshal(map[string]any{"operation": "close", "id": entry.ID})
	res, err = ts.Call(context.Background(), closeInput, tctx)
	if err != nil || res.IsError || !strings.Contains(res.Content, `"changed":true`) {
		t.Fatalf("close = %+v err=%v", res, err)
	}
	if st := ledger.Stats(); st.OpenTodos != 0 || st.ClosedEntries != 1 {
		t.Fatalf("stats after close = %+v", st)
	}

	// Invalid kind / missing input produce tool errors, not panics.
	res, err = ts.Call(context.Background(), json.RawMessage(`{"operation":"add","kind":"bogus","text":"x"}`), tctx)
	if err != nil || !res.IsError || !strings.Contains(res.Content, "bogus") {
		t.Fatalf("bad kind = %+v err=%v", res, err)
	}
	res, err = ts.Call(context.Background(), json.RawMessage(`{}`), tctx)
	if err != nil || !res.IsError {
		t.Fatalf("missing op = %+v err=%v", res, err)
	}
}
