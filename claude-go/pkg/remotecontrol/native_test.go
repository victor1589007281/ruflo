package remotecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/engine"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// native_test.go — NativeRunner 单测（fake nativeStreamer，绝不发任何网络请求）。

type wp3StreamCall struct {
	id     string
	blocks []types.ContentBlock
	text   string
	ov     engine.RunOverrides
	hasOv  bool
}

type wp3FakeStreamer struct {
	mu    sync.Mutex
	calls []wp3StreamCall
	fn    func(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error)
}

func (f *wp3FakeStreamer) ReserveAndRunStream(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
	ov, hasOv := engine.RunOverridesFromContext(ctx)
	f.mu.Lock()
	f.calls = append(f.calls, wp3StreamCall{id: id, blocks: blocks, text: text, ov: ov, hasOv: hasOv})
	f.mu.Unlock()
	return f.fn(ctx, id, blocks, text, emit)
}

type wp3PreAuthChecker struct{}

func (wp3PreAuthChecker) IsConfirmed(string, json.RawMessage) bool { return true }

func wp3BoolPtr(b bool) *bool { return &b }

func TestWP3NativeRunnerProcessFramesAndRunOverrides(t *testing.T) {
	var emitted []Frame
	var mu sync.Mutex
	emitFn := func(msgType string, fields map[string]any) Frame {
		mu.Lock()
		defer mu.Unlock()
		cp := map[string]any{"type": msgType}
		for k, v := range fields {
			cp[k] = v
		}
		f := Frame{Type: msgType, Msg: cp}
		emitted = append(emitted, f)
		return f
	}

	broker := newWP3StubBroker()
	preAuth := wp3PreAuthChecker{}
	broker.preAuth = preAuth

	streamer := &wp3FakeStreamer{}
	streamer.fn = func(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
		emit(types.StreamEvent{Kind: types.StreamEventDelta, DeltaText: "你好"})
		emit(types.StreamEvent{Kind: types.StreamEventDelta, DeltaText: "想", IsThinking: true})
		emit(types.StreamEvent{Kind: types.StreamEventDelta, DeltaText: ""})
		emit(types.StreamEvent{Kind: types.StreamEventToolStart, ToolUseID: "tu_1", ToolName: "Bash", ToolInput: `{"command":"echo hi"}`})
		emit(types.StreamEvent{Kind: types.StreamEventToolStart, ToolUseID: "tu_2", ToolName: "Bash", ToolInput: `{"command":"truncated...`})
		errMsg := &types.Message{Content: []types.ContentBlock{{Type: types.ContentBlockToolResult, ToolUseID: "tu_2", IsError: true}}}
		emit(types.StreamEvent{Kind: types.StreamEventToolDone, ToolUseID: "tu_1", ToolName: "Bash", ToolResult: "hi\n", ToolResultFull: "FULL_SECRET_SHOULD_NOT_LEAK"})
		emit(types.StreamEvent{Kind: types.StreamEventToolDone, ToolUseID: "tu_2", ToolName: "Bash", ToolResult: "err out", Message: errMsg})
		emit(types.StreamEvent{Kind: types.StreamEventMessageDone})
		return "完成回复", "run_native_1", nil
	}

	deps := RunnerDeps{
		SessionID: "rc_native_sess",
		Bus:       newWP3FakeBus(),
		Broker:    broker,
		Emit:      emitFn,
	}
	cfg := SessionConfig{
		Model:            "kimi:k3.2-flash",
		PermMode:         "plan",
		SubagentApproval: wp3BoolPtr(false),
	}
	r := newNativeRunnerWithStreamer(deps, cfg, streamer)
	if err := r.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	item := OutboxItem{
		ItemID: "it1",
		TurnID: "turn_nat_1",
		Text:   "看下这张图和这个文件",
		Attachments: []Attachment{
			{Type: "image", MimeType: "image/png", URL: "https://example.invalid/a.png"},
			{Type: "text", Name: "notes.txt", Text: "文件正文内容"},
		},
	}
	res, err := r.RunTurn(context.Background(), item)
	if err != nil {
		t.Fatalf("RunTurn err: %v", err)
	}
	if res.Status != "completed" || res.Reply != "完成回复" || res.NumTurns != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}

	mu.Lock()
	gotFrames := append([]Frame(nil), emitted...)
	mu.Unlock()
	var typesSeq []string
	for _, f := range gotFrames {
		typesSeq = append(typesSeq, f.Type)
		switch f.Type {
		case MsgTurnStart, MsgAssistantMessage, MsgTurnDone:
			t.Fatalf("NativeRunner must not emit %s (owned by TurnController)", f.Type)
		}
		if f.Msg["turnId"] != "turn_nat_1" {
			t.Fatalf("frame missing turnId: %+v", f.Msg)
		}
	}
	wantSeq := []string{MsgTextDelta, MsgThinkingDelta, MsgToolStart, MsgToolStart, MsgToolDone, MsgToolDone}
	if strings.Join(typesSeq, ",") != strings.Join(wantSeq, ",") {
		t.Fatalf("emitted types = %v, want %v", typesSeq, wantSeq)
	}
	if gotFrames[0].Msg["text"] != "你好" || gotFrames[1].Msg["text"] != "想" {
		t.Fatalf("delta text mismatch: %+v", gotFrames[:2])
	}
	in0, ok := gotFrames[2].Msg["input"].(map[string]any)
	if !ok || in0["command"] != "echo hi" {
		t.Fatalf("tool_start input should be parsed object, got %T %v", gotFrames[2].Msg["input"], gotFrames[2].Msg["input"])
	}
	in1, ok := gotFrames[3].Msg["input"].(string)
	if !ok || !strings.Contains(in1, "truncated") {
		t.Fatalf("truncated invalid JSON input should pass as string, got %v", gotFrames[3].Msg["input"])
	}
	if gotFrames[4].Msg["isError"] != false || gotFrames[4].Msg["content"] != "hi\n" {
		t.Fatalf("tool_done[0] fields wrong: %+v", gotFrames[4].Msg)
	}
	if gotFrames[4].Msg["toolUseId"] != "tu_1" || gotFrames[4].Msg["isError"] != false {
		t.Fatalf("tool_done pairing wrong: %+v", gotFrames[4].Msg)
	}
	if gotFrames[5].Msg["isError"] != true || gotFrames[5].Msg["content"] != "err out" {
		t.Fatalf("tool_done[1] fields wrong: %+v", gotFrames[5].Msg)
	}
	for _, f := range gotFrames {
		for k, v := range f.Msg {
			if s, ok := v.(string); ok && strings.Contains(s, "FULL_SECRET_SHOULD_NOT_LEAK") {
				t.Fatalf("ToolResultFull leaked into bus frame key %s", k)
			}
		}
	}

	// RunOverrides 与入参透传断言
	if len(streamer.calls) != 1 {
		t.Fatalf("streamer calls = %d", len(streamer.calls))
	}
	call := streamer.calls[0]
	if call.id != "rc_native_sess" || !call.hasOv {
		t.Fatalf("missing RunOverrides in ctx or wrong session id: %+v", call)
	}
	if call.ov.Interactor != broker || call.ov.Confirmation == nil || !call.ov.Confirmation.IsConfirmed("Bash", nil) {
		t.Fatal("RunOverrides Interactor / Confirmation not wired from Broker")
	}
	if call.ov.AllowSubagentInteractor {
		t.Fatal("AllowSubagentInteractor should be false when SubagentApproval=false")
	}
	if call.ov.Model != "kimi:k3.2-flash" {
		t.Fatalf("RunOverrides.Model = %q", call.ov.Model)
	}
	if len(call.blocks) != 1 || call.blocks[0].Type != types.ContentBlockImage || call.blocks[0].Source == nil || call.blocks[0].Source.URL != "https://example.invalid/a.png" {
		t.Fatalf("expected only image media block in extraBlocks (text must not duplicate), got %+v", call.blocks)
	}
	if !strings.Contains(call.text, item.Text) || !strings.Contains(call.text, "文件正文内容") || strings.Count(call.text, item.Text) != 1 {
		t.Fatalf("prompt text wrong: %q", call.text)
	}
}

func TestWP3NativeRunnerToolContentCapAndBusyPassthrough(t *testing.T) {
	var emitted []map[string]any
	emitFn := func(msgType string, fields map[string]any) Frame {
		emitted = append(emitted, fields)
		return Frame{Type: msgType, Msg: fields}
	}

	longResult := strings.Repeat("中", 22000) // 66000 bytes，跨 64KB 多字节边界
	broker := newWP3StubBroker()
	streamer := &wp3FakeStreamer{}
	streamer.fn = func(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
		emit(types.StreamEvent{Kind: types.StreamEventToolDone, ToolUseID: "tu_big", ToolResult: longResult})
		return "ok", "run_1", nil
	}
	r := newNativeRunnerWithStreamer(RunnerDeps{SessionID: "s1", Emit: emitFn, Broker: broker}, SessionConfig{}, streamer)
	if _, err := r.RunTurn(context.Background(), OutboxItem{TurnID: "t1", Text: "go"}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	content, _ := emitted[0]["content"].(string)
	idx := strings.Index(content, "\n…[截断]")
	if idx < 0 || idx > nativeToolContentCap || !utf8.ValidString(content[:idx]) {
		t.Fatalf("tool_done content cap/UTF-8 trim invalid: idx=%d valid=%v", idx, utf8.ValidString(content[:idx]))
	}

	// ErrSessionBusy 原样透传（供 TurnController 退避重试，不转为 failed 结果）
	streamer.fn = func(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
		return "", "", feishu.ErrSessionBusy
	}
	res, err := r.RunTurn(context.Background(), OutboxItem{TurnID: "t2", Text: "go"})
	if !errors.Is(err, feishu.ErrSessionBusy) || res.Status != "" {
		t.Fatalf("expected ErrSessionBusy passthrough, got res=%+v err=%v", res, err)
	}

	// 业务失败映射 failed（Go err=nil），空 completed reply 兜底非空
	streamer.fn = func(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
		return "部分输出", "run_2", errors.New("upstream boom")
	}
	res, err = r.RunTurn(context.Background(), OutboxItem{TurnID: "t3", Text: "go"})
	if err != nil || res.Status != "failed" || !strings.Contains(res.ErrText, "upstream boom") {
		t.Fatalf("expected failed TurnRunResult, got %+v err=%v", res, err)
	}

	streamer.fn = func(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
		return "  ", "run_3", nil
	}
	res, err = r.RunTurn(context.Background(), OutboxItem{TurnID: "t4", Text: "go"})
	if err != nil || res.Status != "completed" || strings.TrimSpace(res.Reply) == "" {
		t.Fatalf("completed reply must be non-empty, got %+v", res)
	}
}

func TestWP3NativeRunnerInterruptDisposeAndHealth(t *testing.T) {
	entered := make(chan struct{})
	streamer := &wp3FakeStreamer{}
	streamer.fn = func(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
		close(entered)
		<-ctx.Done()
		return "partial", "run_c", ctx.Err()
	}
	smBroker := newWP3StubBroker()
	r := newNativeRunnerWithStreamer(RunnerDeps{SessionID: "s_lc", Broker: smBroker}, SessionConfig{PermMode: "default"}, streamer)
	_ = r.Start(context.Background())

	if err := r.SetPermissionMode("   "); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty permMode should be invalid, got %v", err)
	}
	if err := r.SetPermissionMode("plan"); err != nil {
		t.Fatalf("SetPermissionMode: %v", err)
	}
	if r.Inject("m1", "hi") {
		t.Fatal("Inject with nil SM should return false")
	}

	done := make(chan TurnRunResult, 1)
	go func() {
		res, _ := r.RunTurn(context.Background(), OutboxItem{TurnID: "t_lc", Text: "x"})
		done <- res
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("RunTurn did not enter streamer")
	}
	if err := r.Interrupt(context.Background(), "stop"); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	select {
	case res := <-done:
		if res.Status != "cancelled" {
			t.Fatalf("expected cancelled after Interrupt, got %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunTurn did not return after Interrupt")
	}

	// Dispose(kill=true) 取消在跑回合并置 Alive=false
	entered2 := make(chan struct{})
	streamer.fn = func(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
		close(entered2)
		<-ctx.Done()
		return "", "run_d", ctx.Err()
	}
	done2 := make(chan TurnRunResult, 1)
	go func() {
		res, _ := r.RunTurn(context.Background(), OutboxItem{TurnID: "t_lc2", Text: "x"})
		done2 <- res
	}()
	<-entered2
	_ = r.Dispose(context.Background(), true)
	select {
	case res := <-done2:
		if res.Status != "cancelled" {
			t.Fatalf("expected cancelled on Dispose(kill=true), got %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunTurn did not exit after Dispose(kill=true)")
	}
	if r.Health().Alive {
		t.Fatal("Health().Alive should be false after Dispose")
	}
	if _, err := r.RunTurn(context.Background(), OutboxItem{TurnID: "t_after", Text: "x"}); err == nil {
		t.Fatal("RunTurn after Dispose must return error")
	}
	if err := r.Start(context.Background()); err == nil {
		t.Fatal("Start after Dispose must return error")
	}
}

var _ tool.ConfirmationChecker = wp3PreAuthChecker{}
