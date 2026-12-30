package engine

import (
	"context"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestNewToolContextTurnIDStablePerTurnUniqueAcrossRuns(t *testing.T) {
	e := &QueryEngine{Config: &Config{Cwd: "/tmp/turnid", SessionID: "s-turn"}}
	base := withToolRunToken(context.Background(), "run-A")
	t1 := e.newToolContext(withToolTurnNo(base, 1), nil, "m", RunOverrides{}, types.PermissionModeDefault)
	t1b := e.newToolContext(withToolTurnNo(base, 1), nil, "m", RunOverrides{}, types.PermissionModeDefault)
	t2 := e.newToolContext(withToolTurnNo(base, 2), nil, "m", RunOverrides{}, types.PermissionModeDefault)
	if t1.TurnID == "" {
		t.Fatal("newToolContext TurnID empty on native tool path")
	}
	if t1.TurnID != t1b.TurnID {
		t.Fatalf("same turn must share TurnID: %q vs %q", t1.TurnID, t1b.TurnID)
	}
	if t1.TurnID != t2.TurnID {
		t.Fatalf("same user turn across tool batches must share TurnID: %q vs %q", t1.TurnID, t2.TurnID)
	}
	runB := withToolRunToken(context.Background(), "run-B")
	t1RunB := e.newToolContext(withToolTurnNo(runB, 1), nil, "m", RunOverrides{}, types.PermissionModeDefault)
	if t1RunB.TurnID == t1.TurnID {
		t.Fatalf("same turn number in different runs must differ: %q", t1.TurnID)
	}
	// EDG fast chain goes through the same factory with rt.turnCount.
	edg := e.newToolContext(withToolTurnNo(base, 3), nil, "m", RunOverrides{}, types.PermissionModeDefault)
	if edg.TurnID != "run-A" {
		t.Fatalf("EDG must share run-level turn id: %q", edg.TurnID)
	}
}
