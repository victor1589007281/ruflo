package sessionapi

import (
	"net/http"
	"testing"
)

func TestGoalV1CapabilityOverride(t *testing.T) {
	origRouter := getGoalRouter()
	t.Cleanup(func() {
		SetGoalRouter(origRouter)
		SetGoalV1Enabled(nil)
	})
	SetGoalRouter(func(http.ResponseWriter, *http.Request, string, []string) {})
	_ = origRouter
	// Router present -> true when no override.
	SetGoalV1Enabled(nil)
	if !GoalV1Enabled() {
		t.Fatal("router mounted should report goal_v1 enabled")
	}
	// controller=off override must force false.
	SetGoalV1Enabled(func() bool { return false })
	if GoalV1Enabled() {
		t.Fatal("controller-off override must report goal_v1 disabled")
	}
	SetGoalV1Enabled(func() bool { return true })
	if !GoalV1Enabled() {
		t.Fatal("controller-on override must report goal_v1 enabled")
	}
}
