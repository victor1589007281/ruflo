package remotecontrol

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/engine"
	"github.com/anthropic/claude-go/pkg/types"
)

// nativeTurnBudgetStreamer 捕获透传到 streamer 的 RunOverrides.MaxTurns 并回放给定部分输出与错误。
type nativeTurnBudgetStreamer struct {
	lastTurns   int
	gotMaxTurns int
	reply       string
	runErr      error
}

func (s *nativeTurnBudgetStreamer) ReserveAndRunStream(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
	if ov, ok := engine.RunOverridesFromContext(ctx); ok {
		s.gotMaxTurns = ov.MaxTurns
	}
	return s.reply, "run_budget_test", s.runErr
}

func (s *nativeTurnBudgetStreamer) LastRunTurnCount(string) int { return s.lastTurns }

func TestNativeRunnerRunTurnMaxTurnsAndTokenBudgetFailure(t *testing.T) {
	t.Run("maxTurns budget propagates to RunOverrides and fails with partial reply retained", func(t *testing.T) {
		st := &nativeTurnBudgetStreamer{
			lastTurns: 4,
			reply:     "已完成的局部排查结论：瓶颈在网关连接池。",
			runErr:    errors.New("max_turns_exhausted: 已达到最大轮数上限(3)"),
		}
		deps := RunnerDeps{
			SessionID: "s_maxturns_budget",
			Emit:      func(msgType string, fields map[string]any) Frame { return Frame{Type: msgType, Msg: fields} },
		}
		r := newNativeRunnerWithStreamer(deps, SessionConfig{PermMode: "bypass", MaxTurns: 3, MaxTokens: 50000}, st)
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		res, err := r.RunTurn(context.Background(), OutboxItem{ItemID: "it-mt", TurnID: "t-mt", Text: "排查支付延迟"})
		if err != nil {
			t.Fatalf("RunTurn err = %v", err)
		}
		if st.gotMaxTurns != 3 {
			t.Fatalf("RunOverrides.MaxTurns = %d, want 3", st.gotMaxTurns)
		}
		if res.Status != "failed" {
			t.Fatalf("Status = %q, want failed (res=%+v)", res.Status, res)
		}
		if !strings.Contains(res.ErrText, "max_turns") {
			t.Fatalf("ErrText should explain maxTurns exhaustion: %q", res.ErrText)
		}
		if res.Reply != "已完成的局部排查结论：瓶颈在网关连接池。" {
			t.Fatalf("partial reply must be preserved, got %q", res.Reply)
		}
		if res.NumTurns != 4 {
			t.Fatalf("NumTurns = %d, want 4", res.NumTurns)
		}
	})

	t.Run("token budget exhausted error surfaces status failed not completed", func(t *testing.T) {
		st := &nativeTurnBudgetStreamer{
			lastTurns: 2,
			reply:     "部分输出片段",
			runErr:    errors.New("run token budget exhausted (limit=1000 spent=1200)"),
		}
		deps := RunnerDeps{
			SessionID: "s_tokbudget",
			Emit:      func(msgType string, fields map[string]any) Frame { return Frame{Type: msgType, Msg: fields} },
		}
		r := newNativeRunnerWithStreamer(deps, SessionConfig{PermMode: "bypass", MaxTokens: 1000}, st)
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		res, err := r.RunTurn(context.Background(), OutboxItem{ItemID: "it-tk", TurnID: "t-tk", Text: "跑预算"})
		if err != nil {
			t.Fatalf("RunTurn err = %v", err)
		}
		if res.Status != "failed" || !strings.Contains(res.ErrText, "token") {
			t.Fatalf("token budget failure must be failed with clear ErrText, got %+v", res)
		}
		if res.Reply != "部分输出片段" {
			t.Fatalf("partial reply must be preserved on token budget failure, got %q", res.Reply)
		}
	})
}
