package compact

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/types"
)

func newTestCompactorCapture(t *testing.T, maxContextTokens int, promptOut *string) (*Compactor, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*promptOut = string(body)
		resp := types.APIResponse{
			ID: "msg_sum", Type: "message", Role: "assistant", Model: "test",
			Content:    []types.ContentBlock{{Type: types.ContentBlockText, Text: "ok"}},
			StopReason: "end_turn",
			Usage:      &types.Usage{InputTokens: 10, OutputTokens: 10},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	c := NewCompactor(&api.Client{BaseURL: srv.URL, APIKey: "k", Model: "test",
		Client: srv.Client(), RetryCount: 0}, maxContextTokens)
	return c, srv.Close
}

func TestCheckpointReadbackExtractsFilesCommandsAndArtifacts(t *testing.T) {
	store := NewToolResultRefStore(t.TempDir())
	msgs := []types.Message{
		{
			Type: types.MessageTypeAssistant,
			Content: []types.ContentBlock{
				{Type: types.ContentBlockToolUse, ID: "c1", Name: "Read", Input: json.RawMessage(`{"file_path":"pkg/a.go"}`)},
				{Type: types.ContentBlockToolUse, ID: "c2", Name: "Bash", Input: json.RawMessage(`{"command":"go test ./pkg/a"}`)},
			},
		},
		{
			Type: types.MessageTypeUser,
			Content: []types.ContentBlock{
				{Type: types.ContentBlockToolResult, ToolUseID: "c1", Content: strings.Repeat("line\n", 200)},
				{Type: types.ContentBlockToolResult, ToolUseID: "c2", Content: "FAIL", IsError: true},
			},
		},
		{
			Type: types.MessageTypeAssistant,
			Content: []types.ContentBlock{
				{Type: types.ContentBlockToolUse, ID: "c3", Name: "Edit", Input: json.RawMessage(`{"file_path":"pkg/b.go"}`)},
			},
		},
	}
	rb := collectCheckpointReadback(msgs, store)
	if len(rb.Files) != 2 || rb.Files[0].Path != "pkg/a.go" || rb.Files[1].Tool != "Edit" {
		t.Fatalf("files = %+v", rb.Files)
	}
	if len(rb.Commands) != 1 || !rb.Commands[0].IsError || !rb.Commands[0].Known {
		t.Fatalf("commands = %+v", rb.Commands)
	}
	if len(rb.Refs) != 1 || !strings.Contains(rb.Refs[0], "full_artifact:") {
		t.Fatalf("refs = %+v", rb.Refs)
	}
	for _, want := range []string{"<earlier_files", "pkg/a.go", "<command_ledger", "failed: `go test ./pkg/a`", "<earlier_artifacts", store.RefDirs()[0]} {
		if !strings.Contains(rb.Text, want) {
			t.Errorf("readback missing %q:\n%s", want, rb.Text)
		}
	}
}

func TestCheckpointReadbackNoEvidenceEmpty(t *testing.T) {
	rb := collectCheckpointReadback(bigHistory(3, 100), nil)
	if rb.Text != "" {
		t.Fatalf("expected empty readback, got %q", rb.Text)
	}
}

func TestCompactSummaryIncludesCheckpointPromptAndReadback(t *testing.T) {
	var promptSeen string
	c, closeSrv := newTestCompactorCapture(t, 3000, &promptSeen)
	defer closeSrv()

	msgs := []types.Message{
		{Type: types.MessageTypeAssistant, Content: []types.ContentBlock{
			{Type: types.ContentBlockToolUse, ID: "c1", Name: "Read", Input: json.RawMessage(`{"file_path":"pkg/only.go"}`)},
		}},
		{Type: types.MessageTypeUser, Content: []types.ContentBlock{
			{Type: types.ContentBlockToolResult, ToolUseID: "c1", Content: "ok"},
		}},
	}
	msgs = append(msgs, bigHistory(10, 2000)...)
	var got []CompactionStats
	c.SetOnCompact(func(ctx context.Context, st CompactionStats) { got = append(got, st) })
	out, err := c.AutoCompact(t.Context(), msgs, "test")
	if err != nil {
		t.Fatalf("AutoCompact: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("onCompact calls=%d", len(got))
	}
	st := got[0]
	if len(out) != st.TailCount+2 {
		t.Fatalf("len(out)=%d", len(out))
	}
	if !strings.Contains(promptSeen, "## 1. Goal") || !strings.Contains(promptSeen, "## 8. Earlier files") {
		t.Fatalf("checkpoint prompt missing 8 sections:\n%s", promptSeen[:min(400, len(promptSeen))])
	}
	summary := out[1].Content[0].Text
	if !strings.Contains(summary, "<earlier_files") || !strings.Contains(summary, "pkg/only.go") {
		t.Fatalf("summary missing deterministic readback:\n%s", summary)
	}
	if st.EarlierFiles != 1 {
		t.Fatalf("EarlierFiles=%d", st.EarlierFiles)
	}
}
