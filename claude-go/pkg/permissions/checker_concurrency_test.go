package permissions

import (
	"sync"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestCheckerConcurrentModeOverrideAndRules(t *testing.T) {
	base := NewChecker(types.PermissionModeBypass)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				c := base.CloneWithMode(types.PermissionModeDefault)
				r := c.CheckGlobal("Bash", []byte(`{"command":"echo hi"}`), false, nil)
				if r.Behavior != types.PermissionAsk {
					t.Errorf("expected ask in default mode, got %s", r.Behavior)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				base.AddSessionAllowRule("Read")
				base.SetMode(types.PermissionModeBypass)
				_ = base.ModeValue()
			}
		}()
	}
	wg.Wait()
}

func TestCloneWithModeDefaultModeDecision(t *testing.T) {
	base := NewChecker(types.PermissionModeBypass)
	cl := base.CloneWithMode(types.PermissionModeDefault)
	if cl.Mode != types.PermissionModeDefault {
		t.Fatalf("clone mode=%s", cl.Mode)
	}
	if base.ModeValue() != types.PermissionModeBypass {
		t.Fatalf("base mode mutated: %s", base.ModeValue())
	}
}
