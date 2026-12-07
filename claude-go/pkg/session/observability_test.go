package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

// transcript 的 P1 观测面: hook 事件与工具结果度量必须能落盘、读回,
// 且 BuildMessageChain 只还原 user/assistant (不能把观测条目当消息回放)。
func TestAppendObservabilityEntries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store, err := NewSessionStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	user := types.Message{
		Type:    types.MessageTypeUser,
		Content: []types.ContentBlock{{Type: types.ContentBlockText, Text: "hi"}},
	}
	store.AppendUserMessage(user, "/tmp/x", "claude-test")
	store.AppendHookTrace(HookTraceEntry{
		Name: "memory_inject", Phase: "PreRequest", Result: "inject",
		DurationMs: 12,
	})
	store.AppendHookTrace(HookTraceEntry{}) // 无名字, 丢弃
	store.AppendToolResultMeta(ToolResultEntry{
		ToolUseID: "toolu_1", ToolName: "Read", Bytes: 1200,
		Truncated: true, OriginalBytes: 50000, Limit: 24000,
	})
	store.AppendToolResultMeta(ToolResultEntry{}) // 0 字节且非错误, 丢弃
	store.Close()

	entries, err := store.LoadSession(store.SessionID())
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3 (user + hook + tool_result)", len(entries))
	}
	for _, e := range entries {
		if e.Schema != transcriptSchema {
			t.Fatalf("entry %q schema = %d, want %d", e.Type, e.Schema, transcriptSchema)
		}
	}
	if entries[1].Type != "hook" || entries[1].Hook == nil {
		t.Fatalf("entries[1] = %+v, want hook entry", entries[1])
	}
	if h := entries[1].Hook; h.Name != "memory_inject" || h.Phase != "PreRequest" || h.Result != "inject" || h.DurationMs != 12 {
		t.Fatalf("hook = %+v", h)
	}
	if entries[2].Type != "tool_result" || entries[2].Tool == nil {
		t.Fatalf("entries[2] = %+v, want tool_result entry", entries[2])
	}
	if tl := entries[2].Tool; tl.ToolName != "Read" || tl.Bytes != 1200 || !tl.Truncated || tl.OriginalBytes != 50000 || tl.Limit != 24000 {
		t.Fatalf("tool = %+v", tl)
	}

	chain := BuildMessageChain(entries)
	if len(chain) != 1 || chain[0].Type != types.MessageTypeUser {
		t.Fatalf("BuildMessageChain = %+v, want only the user message", chain)
	}
}

// TestNewSessionStoreAtIDUsesGivenID 验证团队层下发 id 的落盘路径:
// 文件名必须是 <id>.jsonl, 且非法 id 不能拼出目录穿越路径。
func TestNewSessionStoreAtIDUsesGivenID(t *testing.T) {
	dir := t.TempDir()
	st, err := NewSessionStoreAtID(dir, "sid-abc123")
	if err != nil {
		t.Fatalf("NewSessionStoreAtID: %v", err)
	}
	defer st.Close()
	if st.SessionID() != "sid-abc123" {
		t.Fatalf("SessionID = %q", st.SessionID())
	}
	// 文件是首条记录落盘时才创建的 (AppendEntry 懒开文件)。
	if err := st.AppendEntry(TranscriptEntry{
		Type: "user", SessionID: "sid-abc123", Version: "test",
		Message: &types.Message{Type: types.MessageTypeUser},
	}); err != nil {
		t.Fatalf("AppendEntry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sid-abc123.jsonl")); err != nil {
		t.Fatalf("落盘文件名不是下发 id: %v", err)
	}
	if _, err := NewSessionStoreAtID(dir, "../../etc/passwd"); err == nil {
		t.Fatal("非法 id 必须被拒绝, 否则是路径穿越")
	}
}
