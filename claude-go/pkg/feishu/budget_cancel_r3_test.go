package feishu

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/engine"
	"github.com/anthropic/claude-go/pkg/termreason"
	"github.com/anthropic/claude-go/pkg/types"
)

func TestResolveStreamRunErrorV1Matrix(t *testing.T) {
	t.Run("max_turns uses Terminal.MaxTurnsLimit not Config.MaxTurns", func(t *testing.T) {
		err := resolveStreamRunError(nil, types.Terminal{
			Reason:        "max_turns",
			CancelReason:  "max_turns",
			MaxTurnsLimit: 60,
		}, 40, nil)
		var re *termreason.ReasonError
		if !errors.As(err, &re) || re.Code != termreason.MaxTurns {
			t.Fatalf("want MaxTurns ReasonError, got %v", err)
		}
		if re.Source != "engine" || !strings.Contains(re.Error(), "60") || !strings.Contains(re.Error(), "max_turns_exhausted") {
			t.Fatalf("max_turns msg must carry real limit 60 and max_turns_exhausted prefix: %q", re.Error())
		}
		_, code, _, _ := termreason.ClassifyTurnEnd(nil, err, nil)
		if code != termreason.MaxTurns {
			t.Fatalf("ClassifyTurnEnd round-trip code = %q, want max_turns", code)
		}
	})

	t.Run("user_cancel maps to cancelled reason and matches context.Canceled", func(t *testing.T) {
		err := resolveStreamRunError(nil, types.Terminal{
			Reason:       "aborted",
			CancelReason: string(termreason.UserCancel),
		}, 25, nil)
		var re *termreason.ReasonError
		if !errors.As(err, &re) || re.Code != termreason.UserCancel {
			t.Fatalf("want UserCancel ReasonError, got %v", err)
		}
		if !errors.Is(err, context.Canceled) || !errors.Is(err, termreason.ErrCancelled) {
			t.Fatalf("user_cancel must satisfy errors.Is(context.Canceled): %v", err)
		}
		st, code, _, _ := termreason.ClassifyTurnEnd(nil, err, nil)
		if st != "cancelled" || code != termreason.UserCancel {
			t.Fatalf("ClassifyTurnEnd = (%s, %s), want (cancelled, user_cancel)", st, code)
		}
	})

	t.Run("turn_timeout via ctxErr beats first_byte_timeout sentinel in streamErr", func(t *testing.T) {
		firstByteWrapped := errors.New("llm call failed: " + api.ErrFirstTokenTimeout.Error())
		err := resolveStreamRunError(context.DeadlineExceeded, types.Terminal{Reason: "aborted"}, 25, firstByteWrapped)
		var re *termreason.ReasonError
		if !errors.As(err, &re) || re.Code != termreason.TurnTimeout {
			t.Fatalf("outer turn_timeout must beat first_byte_timeout, got %v", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, termreason.ErrTimeout) {
			t.Fatalf("turn_timeout must satisfy errors.Is(DeadlineExceeded): %v", err)
		}
	})

	t.Run("TimeoutCause turn_timeout with source and limit", func(t *testing.T) {
		base := context.Background()
		tctx, cancel := context.WithTimeoutCause(base, 1800*time.Second, &budget.TimeoutCause{
			Kind: budget.TimeoutKindTurn, LimitSec: 1800, Source: "schedule",
		})
		defer cancel()
		// 直接取出 TimeoutCause 包到 streamErr 中模拟 deadline 传导
		_ = tctx
		err := resolveStreamRunError(context.DeadlineExceeded, types.Terminal{Reason: "aborted"}, 25,
			&budget.TimeoutCause{Kind: budget.TimeoutKindTurn, LimitSec: 1800, Source: "schedule"})
		var re *termreason.ReasonError
		if !errors.As(err, &re) || re.Code != termreason.TurnTimeout {
			t.Fatalf("want TurnTimeout ReasonError, got %v", err)
		}
		if !strings.Contains(err.Error(), "turn_timeout:1800s(source=schedule)") {
			t.Fatalf("err text must match canonical format, got %q", err.Error())
		}
	})

	t.Run("wall_timeout TimeoutCause uses wall_timeout code and failed status", func(t *testing.T) {
		err := resolveStreamRunError(context.DeadlineExceeded, types.Terminal{Reason: "aborted"}, 25,
			&budget.TimeoutCause{Kind: budget.TimeoutKindWall, LimitSec: 600, Source: "review_budget"})
		var re *termreason.ReasonError
		if !errors.As(err, &re) || re.Code != termreason.WallTimeout {
			t.Fatalf("want WallTimeout ReasonError, got %v", err)
		}
		st, code, _, _ := termreason.ClassifyTurnEnd(nil, err, nil)
		if st != "failed" || code != termreason.WallTimeout {
			t.Fatalf("wall_timeout must classify failed/wall_timeout, got %s/%s", st, code)
		}
	})

	t.Run("first_byte_timeout preserves ErrFirstTokenTimeout and text", func(t *testing.T) {
		// 仅文本形态（原版 wrapSharedBudgetErr 用 %v 拼接）也要识别
		textOnly := errors.New("upstream retry failed: upstream_first_byte_timeout after 30s")
		for _, in := range []error{api.ErrFirstTokenTimeout, textOnly} {
			err := resolveStreamRunError(nil, types.Terminal{Reason: "model_error", Error: in}, 25, in)
			var re *termreason.ReasonError
			if !errors.As(err, &re) || re.Code != termreason.FirstByteTimeout {
				t.Fatalf("want FirstByteTimeout ReasonError for %v, got %v", in, err)
			}
			if !strings.Contains(err.Error(), "upstream_first_byte_timeout") {
				t.Fatalf("msg must retain upstream_first_byte_timeout for grep: %q", err.Error())
			}
			st, code, _, _ := termreason.ClassifyTurnEnd(nil, err, nil)
			if st != "failed" || code != termreason.FirstByteTimeout {
				t.Fatalf("first_byte_timeout must be failed/first_byte_timeout, got %s/%s", st, code)
			}
		}
		// %w 包装时 errors.Is(ErrFirstTokenTimeout) 也必须为真
		wrapped := resolveStreamRunError(nil, types.Terminal{Reason: "model_error"}, 25, api.ErrFirstTokenTimeout)
		if !errors.Is(wrapped, api.ErrFirstTokenTimeout) {
			t.Fatalf("wrapped FirstByteTimeout must match errors.Is(ErrFirstTokenTimeout): %v", wrapped)
		}
	})

	t.Run("retry_budget_exhausted maps to upstream_error with sentinel chain", func(t *testing.T) {
		in := errors.New("call failed: " + api.ErrRetryBudgetExhausted.Error())
		err := resolveStreamRunError(nil, types.Terminal{Reason: "model_error"}, 25, in)
		var re *termreason.ReasonError
		if !errors.As(err, &re) || re.Code != termreason.UpstreamError {
			t.Fatalf("want UpstreamError ReasonError, got %v", err)
		}
		if !strings.Contains(err.Error(), "llm_retry_budget_exhausted") {
			t.Fatalf("msg must retain llm_retry_budget_exhausted: %q", err.Error())
		}
		direct := resolveStreamRunError(nil, types.Terminal{Reason: "model_error"}, 25, api.ErrRetryBudgetExhausted)
		if !errors.Is(direct, api.ErrRetryBudgetExhausted) {
			t.Fatalf("errors.Is(ErrRetryBudgetExhausted) must be true: %v", direct)
		}
	})

	t.Run("bare parent cancel via ctxErr returns ParentCancel not UserCancel", func(t *testing.T) {
		err := resolveStreamRunError(context.Canceled, types.Terminal{Reason: "aborted"}, 25, context.Canceled)
		var re *termreason.ReasonError
		if !errors.As(err, &re) || re.Code != termreason.ParentCancel {
			t.Fatalf("bare cancel must be parent_cancel, got %v", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("parent_cancel must match context.Canceled: %v", err)
		}
		st, code, _, _ := termreason.ClassifyTurnEnd(nil, err, nil)
		if st != "cancelled" || code != termreason.ParentCancel {
			t.Fatalf("parent_cancel status must be cancelled, got %s/%s", st, code)
		}
	})
}

func TestExplicitMaxTurnsFromContextBypassesFloorAndStage(t *testing.T) {
	// 1. 无覆盖：走 legacy clampTurns（<=0 → 40）
	if got := maxTurnsForStageRun(context.Background(), 0); got != teamStageMaxTurnsFloor {
		t.Fatalf("legacy floor = %d, want %d", got, teamStageMaxTurnsFloor)
	}
	if got := maxTurnsForStageRun(context.Background(), 60); got != 60 {
		t.Fatalf("legacy positive turns = %d, want 60", got)
	}

	// 2. 显式 MaxTurnsOverride：1 轮（低于 40 floor 也生效）、0 轮（unlimited 真无限）均直接生效
	ctxLow := engine.WithRunOverrides(context.Background(), engine.RunOverrides{MaxTurnsOverride: budget.Int(3)})
	if got := maxTurnsForStageRun(ctxLow, 60); got != 3 {
		t.Fatalf("explicit override 3 = %d, want 3 (bypass stage 60 and floor 40)", got)
	}
	ctxZero := engine.WithRunOverrides(context.Background(), engine.RunOverrides{MaxTurnsOverride: budget.Int(0)})
	if got := maxTurnsForStageRun(ctxZero, 60); got != 0 {
		t.Fatalf("explicit unlimited override = %d, want 0 (bypass floor 40 and model 25)", got)
	}

	// 3. ov.Budget 受 BUDGET_CONTRACT_V1 开关控制
	b := budget.New(budget.SourceAPIRequest)
	b.MaxTurns = budget.Bounded(7)
	t.Setenv("BUDGET_CONTRACT_V1", "false")
	ctxB := engine.WithRunOverrides(context.Background(), engine.RunOverrides{Budget: b})
	if got := maxTurnsForStageRun(ctxB, 55); got != 55 {
		t.Fatalf("flag off must ignore ov.Budget, got %d want 55", got)
	}
	t.Setenv("BUDGET_CONTRACT_V1", "true")
	if got := maxTurnsForStageRun(ctxB, 55); got != 7 {
		t.Fatalf("flag on must apply ov.Budget bounded 7, got %d", got)
	}
	b.MaxTurns = budget.Unlimited()
	ctxBU := engine.WithRunOverrides(context.Background(), engine.RunOverrides{Budget: b})
	if got := maxTurnsForStageRun(ctxBU, 55); got != 0 {
		t.Fatalf("flag on ov.Budget unlimited = %d, want 0", got)
	}
	// MaxTurnsOverride 优先于 ov.Budget
	ctxBoth := engine.WithRunOverrides(context.Background(), engine.RunOverrides{MaxTurnsOverride: budget.Int(9), Budget: b})
	if got := maxTurnsForStageRun(ctxBoth, 55); got != 9 {
		t.Fatalf("MaxTurnsOverride must beat Budget, got %d", got)
	}
}
