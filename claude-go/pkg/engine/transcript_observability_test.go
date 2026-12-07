package engine

import (
	"context"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/engine/internal_hook"
	"github.com/anthropic/claude-go/pkg/session"
	"github.com/anthropic/claude-go/pkg/types"
)

func TestDetectToolResultTruncation(t *testing.T) {
	cases := []struct {
		name     string
		content  string
		want     bool
		original int
		limit    int
	}{
		{"none", "plain result", false, 0, 0},
		{
			"byte limit",
			"head\n\n...[tool_result 已截断: 100/50000 字节, 上限 24000]\nfull_artifact: /tmp/x\n",
			true, 50000, 24000,
		},
		{
			"engine compaction",
			"[tool_result compacted]\ntool: Read\noriginal_chars: 88000\noriginal_lines: 1200\nsummary:\n...",
			true, 88000, 0,
		},
		{"marker substring but not compacted head", "x [tool_result compacted] original_chars: 5", false, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, original, limit := detectToolResultTruncation(tc.content)
			if got != tc.want || original != tc.original || limit != tc.limit {
				t.Fatalf("got (%v,%d,%d), want (%v,%d,%d)", got, original, limit, tc.want, tc.original, tc.limit)
			}
		})
	}
}

type fakeMetaSink struct {
	hooks []session.HookTraceEntry
	tools []session.ToolResultEntry
}

func (f *fakeMetaSink) AppendUserMessage(types.Message, string, string) {}
func (f *fakeMetaSink) AppendAssistantMessage(types.Message)           {}
func (f *fakeMetaSink) SessionID() string                              { return "fake" }
func (f *fakeMetaSink) AppendHookTrace(e session.HookTraceEntry)       { f.hooks = append(f.hooks, e) }
func (f *fakeMetaSink) AppendToolResultMeta(e session.ToolResultEntry) { f.tools = append(f.tools, e) }

func TestAttachTranscriptObserversFanoutAndFilter(t *testing.T) {
	sink := &fakeMetaSink{}
	var ndjson []string
	prev := observerFunc(func(_ context.Context, tr internal_hook.HookTrace) {
		ndjson = append(ndjson, tr.Name)
	})
	ctx := internal_hook.WithHookTraceObserver(context.Background(), prev)

	e := &QueryEngine{Config: &Config{}, SessionStore: sink}
	ctx = e.attachTranscriptObservers(ctx)
	obs := internal_hook.HookTraceObserverFrom(ctx)
	if obs == nil {
		t.Fatal("observer not attached")
	}

	obs.ObserveHookTrace(ctx, internal_hook.HookTrace{Name: "memory_inject", Phase: internal_hook.PhasePreRequest, Result: "inject", Duration: 3 * time.Millisecond})
	obs.ObserveHookTrace(ctx, internal_hook.HookTrace{Name: "prompt_cache", Phase: internal_hook.PhasePreRequest, Result: "no_op"})
	obs.ObserveHookTrace(ctx, internal_hook.HookTrace{Name: "skipped_one", Phase: internal_hook.PhasePreRequest, Skipped: true})
	obs.ObserveHookTrace(ctx, internal_hook.HookTrace{Name: "loop_detector", Phase: internal_hook.PhasePostToolUse, Err: "boom"})

	// ndjson 观测者仍收到**全部** trace (过滤是各桥自己的事)。
	if len(ndjson) != 4 {
		t.Fatalf("ndjson observer saw %d traces, want 4: %v", len(ndjson), ndjson)
	}
	// 存储侧只留「做了事」的: inject 与出错的 loop_detector。
	if len(sink.hooks) != 2 {
		t.Fatalf("sink hooks = %+v, want 2", sink.hooks)
	}
	if h := sink.hooks[0]; h.Name != "memory_inject" || h.Phase != "PreRequest" || h.Result != "inject" || h.DurationMs != 3 {
		t.Fatalf("hook[0] = %+v", h)
	}
	if h := sink.hooks[1]; h.Name != "loop_detector" || h.Error != "boom" {
		t.Fatalf("hook[1] = %+v", h)
	}
}

func TestAttachTranscriptObserversNoStore(t *testing.T) {
	ctx := context.Background()
	e := &QueryEngine{Config: &Config{}}
	if got := e.attachTranscriptObservers(ctx); got != ctx {
		t.Fatal("ctx must be returned unchanged when SessionStore has no observability extension")
	}
}

func TestRecordToolResults(t *testing.T) {
	sink := &fakeMetaSink{}
	e := &QueryEngine{Config: &Config{}}
	blocks := []types.ContentBlock{{Type: types.ContentBlockToolUse, ID: "t1", Name: "Read"}}
	results := []types.Message{{
		Type: types.MessageTypeUser,
		Content: []types.ContentBlock{
			{Type: types.ContentBlockToolResult, ToolUseID: "t1", Content: "[tool_result compacted]\noriginal_chars: 30000\nsummary:\nx"},
			{Type: types.ContentBlockToolResult, ToolUseID: "t2", Content: "short"},
			{Type: types.ContentBlockText, Text: "not a tool result"},
		},
	}}
	e.recordToolResults(sink, blocks, results)
	if len(sink.tools) != 2 {
		t.Fatalf("tools = %+v, want 2", sink.tools)
	}
	if got := sink.tools[0]; got.ToolName != "Read" || !got.Truncated || got.OriginalBytes != 30000 || got.Bytes != len(results[0].Content[0].Content) {
		t.Fatalf("tools[0] = %+v", got)
	}
	if got := sink.tools[1]; got.ToolUseID != "t2" || got.ToolName != "" || got.Truncated {
		t.Fatalf("tools[1] = %+v", got)
	}
}

type observerFunc func(context.Context, internal_hook.HookTrace)

func (f observerFunc) ObserveHookTrace(ctx context.Context, tr internal_hook.HookTrace) { f(ctx, tr) }
