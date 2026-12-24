package remotecontrol

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

// native_numturns_test.go — NativeRunner 如实透传引擎轮数，不再硬编码 NumTurns=1。

type fakeLastTurnStreamer struct {
	*wp3FakeStreamer
	lastTurns int
}

func (s *fakeLastTurnStreamer) LastRunTurnCount(string) int { return s.lastTurns }

func TestNativeRunnerNumTurnsAndMaxTurnsFailurePassthrough(t *testing.T) {
	mk := func(st any) *NativeRunner {
		deps := RunnerDeps{
			SessionID: "s_numturns",
			Emit:      func(msgType string, fields map[string]any) Frame { return Frame{Type: msgType, Msg: fields} },
		}
		r := newNativeRunnerWithStreamer(deps, SessionConfig{PermMode: "bypass"}, st.(nativeStreamer))
		if err := r.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		return r
	}

	t.Run("failed max_turns surfaces status failed, real NumTurns and no placeholder", func(t *testing.T) {
		base := &wp3FakeStreamer{}
		base.fn = func(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
			return "", "run_fail", errors.New("max_turns_exhausted: 已达到最大轮数上限(40)，任务未完成")
		}
		r := mk(&fakeLastTurnStreamer{wp3FakeStreamer: base, lastTurns: 41})
		res, err := r.RunTurn(context.Background(), OutboxItem{ItemID: "it1", TurnID: "t1", Text: "hi"})
		if err != nil {
			t.Fatalf("RunTurn err = %v", err)
		}
		if res.Status != "failed" || res.NumTurns != 41 {
			t.Fatalf("got status=%q numTurns=%d, want failed/41", res.Status, res.NumTurns)
		}
		if !strings.Contains(res.ErrText, "max_turns_exhausted") || res.Reply == "(无回复内容)" {
			t.Fatalf("unexpected ErrText=%q Reply=%q", res.ErrText, res.Reply)
		}
	})

	t.Run("completed reports real NumTurns", func(t *testing.T) {
		base := &wp3FakeStreamer{}
		base.fn = func(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
			return "最终结论", "run_ok", nil
		}
		r := mk(&fakeLastTurnStreamer{wp3FakeStreamer: base, lastTurns: 6})
		res, err := r.RunTurn(context.Background(), OutboxItem{ItemID: "it2", TurnID: "t2", Text: "hi"})
		if err != nil || res.Status != "completed" || res.NumTurns != 6 || res.Reply != "最终结论" {
			t.Fatalf("got res=%+v err=%v", res, err)
		}
	})

	t.Run("streamer without LastRunTurnCount falls back to 1", func(t *testing.T) {
		base := &wp3FakeStreamer{}
		base.fn = func(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
			return "ok", "run_fb", nil
		}
		r := mk(base)
		res, err := r.RunTurn(context.Background(), OutboxItem{ItemID: "it3", TurnID: "t3", Text: "hi"})
		if err != nil || res.NumTurns != 1 {
			t.Fatalf("got NumTurns=%d err=%v, want 1", res.NumTurns, err)
		}
	})
}
