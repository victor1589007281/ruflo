package engine

import (
	"encoding/json"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

func toolUseBlock(id, name, input string) types.ContentBlock {
	return types.ContentBlock{
		Type:  types.ContentBlockToolUse,
		ID:    id,
		Name:  name,
		Input: json.RawMessage(input),
	}
}

func TestAppendOrMergeToolUse_NewIDAppends(t *testing.T) {
	blocks := []types.ContentBlock{toolUseBlock("t1", "Read", `{"path":"a"}`)}
	out, added, replaced := appendOrMergeToolUse(blocks, toolUseBlock("t2", "Read", `{"path":"b"}`))
	if !added || replaced {
		t.Fatalf("want added=true replaced=false, got added=%v replaced=%v", added, replaced)
	}
	if len(out) != 2 {
		t.Fatalf("want 2 blocks, got %d", len(out))
	}
}

func TestAppendOrMergeToolUse_DuplicateSameInputDropped(t *testing.T) {
	first := toolUseBlock("t1", "Read", `{"path":"a"}`)
	blocks := []types.ContentBlock{first}
	out, added, replaced := appendOrMergeToolUse(blocks, toolUseBlock("t1", "Read", `{"path":"a"}`))
	if added || replaced {
		t.Fatalf("want added=false replaced=false, got added=%v replaced=%v", added, replaced)
	}
	if len(out) != 1 {
		t.Fatalf("want 1 block, got %d", len(out))
	}
	if string(out[0].Input) != `{"path":"a"}` {
		t.Fatalf("first block input must be kept, got %s", out[0].Input)
	}
}

func TestAppendOrMergeToolUse_DuplicateBetterInputWins(t *testing.T) {
	blocks := []types.ContentBlock{toolUseBlock("t1", "Read", ``)}
	out, added, replaced := appendOrMergeToolUse(blocks, toolUseBlock("t1", "Read", `{"path":"a"}`))
	if added || !replaced {
		t.Fatalf("want added=false replaced=true, got added=%v replaced=%v", added, replaced)
	}
	if len(out) != 1 {
		t.Fatalf("want 1 block, got %d", len(out))
	}
	if string(out[0].Input) != `{"path":"a"}` {
		t.Fatalf("complete input must win, got %s", out[0].Input)
	}
}

func TestAppendOrMergeToolUse_DuplicateWorseInputIgnored(t *testing.T) {
	blocks := []types.ContentBlock{toolUseBlock("t1", "Read", `{"path":"a"}`)}
	out, added, replaced := appendOrMergeToolUse(blocks, toolUseBlock("t1", "Read", ``))
	if added || replaced {
		t.Fatalf("want added=false replaced=false, got added=%v replaced=%v", added, replaced)
	}
	if string(out[0].Input) != `{"path":"a"}` {
		t.Fatalf("empty duplicate must not overwrite, got %s", out[0].Input)
	}
}

func TestAppendOrMergeToolUse_EmptyIDNeverMerged(t *testing.T) {
	blocks := []types.ContentBlock{toolUseBlock("", "Read", `{"path":"a"}`)}
	out, added, _ := appendOrMergeToolUse(blocks, toolUseBlock("", "Read", `{"path":"a"}`))
	if !added {
		t.Fatal("empty id must not be treated as duplicate")
	}
	if len(out) != 2 {
		t.Fatalf("want 2 blocks, got %d", len(out))
	}
}

func TestReplaceToolUseBlock_ReplacesMatchingOnly(t *testing.T) {
	blocks := []types.ContentBlock{
		{Type: types.ContentBlockText, Text: "intro"},
		toolUseBlock("t1", "Read", `{}`),
		toolUseBlock("t2", "Grep", `{}`),
	}
	replaceToolUseBlock(blocks, toolUseBlock("t2", "Grep", `{"pattern":"x"}`))
	if string(blocks[0].Text) != "intro" {
		t.Fatalf("text block must stay untouched, got %q", blocks[0].Text)
	}
	if string(blocks[1].Input) != `{}` {
		t.Fatalf("t1 must stay untouched, got %s", blocks[1].Input)
	}
	if string(blocks[2].Input) != `{"pattern":"x"}` {
		t.Fatalf("t2 must be replaced, got %s", blocks[2].Input)
	}
}

func TestPreferToolUseInput_InvalidJSONNotPreferred(t *testing.T) {
	current := toolUseBlock("t1", "Read", `{"path":"a"}`)
	candidate := toolUseBlock("t1", "Read", `{"path":`)
	if preferToolUseInput(candidate, current) {
		t.Fatal("invalid JSON must not replace valid input")
	}
}
