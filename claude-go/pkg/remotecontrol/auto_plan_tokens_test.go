package remotecontrol

import (
	"context"
	"testing"

	"github.com/anthropic/claude-go/pkg/engine"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/types"
)

type fakeTokenHost struct {
	sessionapi.Host
	in       int
	out      int
	gotRunID string
}

func (h *fakeTokenHost) Tokens(runID string) (*sessionapi.Usage, error) {
	h.gotRunID = runID
	return &sessionapi.Usage{In: h.in, Out: h.out}, nil
}

func TestNativeRunnerAutoPlanFlagAndTurnTokenUsage(t *testing.T) {
	var seenDisable bool
	st := &wp3FakeStreamer{}
	st.fn = func(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
		seenDisable = engine.AutoPlanDisabledFromContext(ctx)
		return "完成报告", "run_trace_123", nil
	}
	fh := &fakeTokenHost{in: 1234, out: 567}
	deps := RunnerDeps{SessionID: "s_ap", Host: fh}
	r := newNativeRunnerWithStreamer(deps, SessionConfig{}, st)

	// 默认 nil AutoPlan：不主动禁自动规划；token 用量从 Host.Tokens(runID) 采到。
	res, err := r.RunTurn(context.Background(), OutboxItem{TurnID: "t1", Text: "hi"})
	if err != nil || res.Status != "completed" {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}
	if seenDisable {
		t.Fatalf("默认 nil AutoPlan 不应禁用自动规划")
	}
	if fh.gotRunID != "run_trace_123" || res.InputTokens != 1234 || res.OutputTokens != 567 {
		t.Fatalf("token 用量未正确回填: runID=%q in=%d out=%d", fh.gotRunID, res.InputTokens, res.OutputTokens)
	}

	// 热更新 SetAutoPlan(false)：下一轮 ctx 带禁用自动规划标记，无需重建 runner。
	off := false
	r.SetAutoPlan(&off)
	if _, err := r.RunTurn(context.Background(), OutboxItem{TurnID: "t2", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if !seenDisable {
		t.Fatalf("SetAutoPlan(false) 后 ctx 应标记禁用自动规划")
	}

	// UpdateConfig 经 applyRuntimeConfig 触达 SetAutoPlan 的接口断言成立。
	var rAny Runner = r
	if a, ok := rAny.(interface{ SetAutoPlan(*bool) }); !ok {
		t.Fatalf("NativeRunner 必须实现 SetAutoPlan(*bool)")
	} else {
		on := true
		a.SetAutoPlan(&on)
		if _, err := r.RunTurn(context.Background(), OutboxItem{TurnID: "t3", Text: "hi"}); err != nil {
			t.Fatal(err)
		}
		if seenDisable {
			t.Fatalf("SetAutoPlan(true) 后不应再标记禁用自动规划")
		}
	}
}

func TestTurnApplyPatchAutoPlan(t *testing.T) {
	off := false
	next, changed := turnApplyPatch(SessionConfig{}, ConfigPatch{AutoPlan: &off})
	if !changed || next.AutoPlan == nil || *next.AutoPlan != false {
		t.Fatalf("AutoPlan=false patch 未生效: %+v changed=%v", next, changed)
	}
	if httpPatchEmpty(ConfigPatch{AutoPlan: &off}) {
		t.Fatalf("仅含 AutoPlan 的 patch 不应被判为 empty")
	}
	if httpPatchEmpty(ConfigPatch{}) {
		// empty patch 仍然 empty
	} else {
		t.Fatalf("空 patch 应判为 empty")
	}
}
