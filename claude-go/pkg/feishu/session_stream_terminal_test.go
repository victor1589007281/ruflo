package feishu

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestRunSessionMessageStreamBusyReturnsError(t *testing.T) {
	sm := &SessionManager{}
	sess := &Session{}
	sess.SetProcessing(true)
	out, err := sm.runSessionMessageStream(context.Background(), sess, "hi", nil)
	if err == nil || !strings.Contains(err.Error(), "session_busy") {
		t.Fatalf("expected session_busy error, got out=%q err=%v", out, err)
	}
	if !strings.Contains(out, "处理中") {
		t.Fatalf("expected busy notice text, got %q", out)
	}
}

func TestResolveStreamRunError(t *testing.T) {
	// 1. max_turns 耗尽必须返回 max_turns_exhausted 且带 MaxTurns 数值
	err := resolveStreamRunError(nil, types.Terminal{Reason: "max_turns"}, 25, nil)
	if err == nil || !strings.Contains(err.Error(), "max_turns_exhausted") || !strings.Contains(err.Error(), "25") {
		t.Fatalf("max_turns error wrong: %v", err)
	}

	// 2. 正常 completed 且无 stream error → nil
	if err := resolveStreamRunError(nil, types.Terminal{Reason: "completed"}, 25, nil); err != nil {
		t.Fatalf("completed must be nil error, got %v", err)
	}

	// 3. 非 completed 异常终态（budget_exhausted / model_error / circuit_breaker）→ 非 nil
	for _, reason := range []string{"budget_exhausted", "model_error", "circuit_breaker", "degenerate_output"} {
		if err := resolveStreamRunError(nil, types.Terminal{Reason: reason}, 25, nil); err == nil {
			t.Fatalf("reason %s must produce error", reason)
		}
	}

	// 4. StreamEventError 收敛为非 nil 错误（即使 Reason 为 completed 或空）
	if err := resolveStreamRunError(nil, types.Terminal{Reason: "completed"}, 25, errors.New("upstream exploded")); err == nil || !strings.Contains(err.Error(), "upstream exploded") {
		t.Fatalf("streamErr must fail turn: %v", err)
	}

	// 5. cancelled → context.Canceled（供 classifyRunError 归为 cancelled 而非 failed）
	if err := resolveStreamRunError(nil, types.Terminal{Reason: "cancelled"}, 25, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled terminal must map to context.Canceled, got %v", err)
	}
}
