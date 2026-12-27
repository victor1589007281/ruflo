package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestToolReadCacheBasicFingerprintAndInvalidation(t *testing.T) {
	c := NewToolReadCache()
	dir := t.TempDir()
	file := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(file, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	input, _ := json.Marshal(map[string]any{"file_path": file})
	res := &ToolResult{Content: "hello"}
	c.AfterCall("Read", input, dir, true, res)

	got, ok := c.Lookup("Read", input, dir)
	if !ok || got.Content != "hello" {
		t.Fatalf("expected cache hit, ok=%v got=%+v", ok, got)
	}
	st := c.Stats()
	if st.Hits != 1 || st.SavedBytes != 5 || st.Stores != 1 {
		t.Fatalf("unexpected stats after hit: %+v", st)
	}

	// 文件被外部修改后 stat 指纹不匹配 → miss。
	if err := os.WriteFile(file, []byte("hello!"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(file, future, future)
	if _, ok := c.Lookup("Read", input, dir); ok {
		t.Fatalf("expected miss after file change")
	}
	if st := c.Stats(); st.Misses != 1 || st.Entries != 0 {
		t.Fatalf("unexpected stats after fingerprint miss: %+v", st)
	}

	// 写入工具调用会整体失效。
	c.AfterCall("Read", input, dir, true, &ToolResult{Content: "fresh"})
	if _, ok := c.Lookup("Read", input, dir); !ok {
		t.Fatalf("expected fresh hit")
	}
	c.AfterCall("Write", json.RawMessage(`{"file_path":"`+file+`"}`), dir, false, &ToolResult{Content: "ok"})
	if _, ok := c.Lookup("Read", input, dir); ok {
		t.Fatalf("expected cache invalidation after write")
	}
	if st := c.Stats(); st.Invalidations != 1 {
		t.Fatalf("expected invalidation counter, got %+v", st)
	}
}

func TestToolReadCacheBashDuplicateAndInvalidation(t *testing.T) {
	c := NewToolReadCache()
	dir := t.TempDir()
	readInput := json.RawMessage(`{"file_path":"x.go"}`)
	c.AfterCall("Read", readInput, dir, true, &ToolResult{Content: "code"})

	safe := json.RawMessage(`{"command":"rg -n foo . | head -20"}`)
	if notice := c.AfterCall("Bash", safe, dir, false, &ToolResult{Content: "foo.go:1:foo"}); notice != "" {
		t.Fatalf("first bash call should not produce notice: %q", notice)
	}
	if _, ok := c.Lookup("Read", readInput, dir); !ok {
		t.Fatalf("safe read-only bash should not invalidate read cache")
	}
	notice := c.AfterCall("Bash", safe, dir, false, &ToolResult{Content: "foo.go:1:foo"})
	if !strings.Contains(notice, "duplicate-command") {
		t.Fatalf("expected duplicate notice, got %q", notice)
	}
	st := c.Stats()
	if st.BashCalls != 2 || st.UniqueBash != 1 || st.DuplicateBash != 1 {
		t.Fatalf("unexpected bash stats: %+v", st)
	}
	if _, ok := c.Lookup("Bash", safe, dir); ok {
		t.Fatalf("bash results must not be cached")
	}

	mutating := json.RawMessage(`{"command":"rm -f x.go"}`)
	_ = c.AfterCall("Bash", mutating, dir, false, &ToolResult{Content: ""})
	if _, ok := c.Lookup("Read", readInput, dir); ok {
		t.Fatalf("mutating bash should invalidate read cache")
	}
}

type readCacheProbeTool struct {
	name  string
	calls *atomic.Int32
	body  string
}

func (p *readCacheProbeTool) Name() string                           { return p.name }
func (p *readCacheProbeTool) Description() string                    { return "probe" }
func (p *readCacheProbeTool) InputSchema() json.RawMessage           { return json.RawMessage(`{"type":"object"}`) }
func (p *readCacheProbeTool) IsReadOnly(json.RawMessage) bool        { return p.name == "Read" }
func (p *readCacheProbeTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (p *readCacheProbeTool) CheckPermissions(json.RawMessage, *ToolContext) *types.PermissionResult {
	return nil
}
func (p *readCacheProbeTool) Call(_ context.Context, _ json.RawMessage, _ *ToolContext) (*ToolResult, error) {
	p.calls.Add(1)
	return &ToolResult{Content: p.body}, nil
}

func TestRunToolUseUsesSharedReadCacheAndDetectsDuplicateBash(t *testing.T) {
	reg := NewRegistry()
	var readCalls, bashCalls atomic.Int32
	reg.Register(&readCacheProbeTool{name: "Read", calls: &readCalls, body: "file-content"})
	reg.Register(&readCacheProbeTool{name: "Bash", calls: &bashCalls, body: "out"})
	cache := NewToolReadCache()
	tctx := &ToolContext{Cwd: t.TempDir(), ReadCache: cache}
	block := types.ContentBlock{Type: types.ContentBlockToolUse, ID: "c1", Name: "Read", Input: json.RawMessage(`{"file_path":"a.go"}`)}

	r1 := RunToolUse(context.Background(), block, reg, tctx, nil)
	r2 := RunToolUse(context.Background(), block, reg, tctx, nil)
	if readCalls.Load() != 1 {
		t.Fatalf("Read should execute once, got %d", readCalls.Load())
	}
	if r1.Content[0].Content != "file-content" || r2.Content[0].Content != "file-content" {
		t.Fatalf("unexpected results: %q / %q", r1.Content[0].Content, r2.Content[0].Content)
	}
	if st := cache.Stats(); st.Hits != 1 || st.Misses != 1 {
		t.Fatalf("expected 1 hit/1 miss, got %+v", st)
	}

	bash := types.ContentBlock{Type: types.ContentBlockToolUse, ID: "b1", Name: "Bash", Input: json.RawMessage(`{"command":"rg foo ."}`)}
	_ = RunToolUse(context.Background(), bash, reg, tctx, nil)
	b2 := types.ContentBlock{Type: types.ContentBlockToolUse, ID: "b2", Name: "Bash", Input: json.RawMessage(`{"command":"rg foo ."}`)}
	bashRes := RunToolUse(context.Background(), b2, reg, tctx, nil)
	if bashCalls.Load() != 2 {
		t.Fatalf("Bash should execute twice, got %d", bashCalls.Load())
	}
	if !strings.Contains(bashRes.Content[0].Content, "duplicate-command") {
		t.Fatalf("second bash result missing duplicate notice: %q", bashRes.Content[0].Content)
	}
}
