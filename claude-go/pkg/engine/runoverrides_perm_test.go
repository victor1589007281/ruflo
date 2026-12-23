package engine

import (
	"context"
	"testing"

	"github.com/anthropic/claude-go/pkg/permissions"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

func TestRunOverridesPermModeOverrideNotZeroAndApplied(t *testing.T) {
	pm := types.PermissionModeBypass
	ov := RunOverrides{PermModeOverride: &pm}
	if ov.IsZero() {
		t.Fatal("PermModeOverride must make RunOverrides non-zero")
	}
	ctx := WithRunOverrides(context.Background(), ov)
	if ctx == nil {
		t.Fatal("nil ctx")
	}
	pc := permissions.NewChecker(types.PermissionModeDefault)
	gp := runGlobalPerm(pc, pm, ov)
	if gp == nil {
		t.Fatal("nil global perm")
	}
	r := gp.CheckGlobal("Bash", []byte(`{"command":"echo hi"}`), false, &types.PermissionResult{Behavior: types.PermissionAsk})
	if r.Behavior != types.PermissionAllow {
		t.Fatalf("expected bypass allow, got %v", r.Behavior)
	}
	if pc.ModeValue() != types.PermissionModeDefault {
		t.Fatal("shared PermChecker mode changed")
	}
	_ = tool.ToolContext{}
}
