package sessionworker

import (
	"context"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/admission"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

type tokRuntime struct{}

func (tokRuntime) RunStream(ctx context.Context, text string, emit func(sessionapi.Event)) (string, error) {
	return "ok", nil
}
func (tokRuntime) Inject(string, string) bool           { return false }
func (tokRuntime) RemoveInjected(string) bool           { return false }
func (tokRuntime) ReclaimLeftovers() []InjectedLeftover { return nil }
func (tokRuntime) Running() bool                        { return false }
func (tokRuntime) WorktreePath() string                 { return "" }
func (tokRuntime) Summary() string                      { return "tok" }
func (tokRuntime) Close()                               {}
func (tokRuntime) LastTurnTokens() int64                { return 1234 }

type tokFactory struct{}

func (tokFactory) NewRuntime(context.Context, WorkerMeta) (Runtime, error) { return tokRuntime{}, nil }

func TestWorkerReportsRuntimeTokens(t *testing.T) {
	ch := make(chan WorkerTurnSettled, 4)
	SetTurnSettledHook(func(ev WorkerTurnSettled) {
		select {
		case ch <- ev:
		default:
		}
	})
	t.Cleanup(func() { SetTurnSettledHook(nil) })
	cfg := DefaultConfig()
	cfg.Worktree = false
	r := NewRouter(cfg, admission.NewController(admission.DefaultConfig()), tokFactory{}, nil, nil, nil)
	t.Cleanup(r.Stop)
	if _, err := r.Submit(context.Background(), "s-tok", IncomingMessage{ID: "m1", Text: "hi", Source: "goal", TurnKey: "goal:g:1:e1"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.SessionID != "s-tok" {
				continue // global hook may observe concurrently finishing workers from other tests
			}
			if ev.MessageID != "m1" || ev.Tokens != 1234 {
				t.Fatalf("worker tokens not reported from runtime: %+v", ev)
			}
			return
		case <-deadline:
			t.Fatal("settle hook not called for s-tok")
		}
	}
}
