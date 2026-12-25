package botcontract

import (
	"encoding/json"
	"testing"

	"github.com/anthropic/claude-go/pkg/budget"
)

func TestDispatchRequestBudgetUnmarshal(t *testing.T) {
	var r DispatchRequest
	err := json.Unmarshal([]byte(`{"title":"t","prompt":"p","maxTurns":0,"maxTurnsUnlimited":true,"budget":{"wallTimeoutSec":{"mode":"bounded","value":900},"maxTurns":{"mode":"inherit"},"maxTokens":{"mode":"bounded","value":5000},"source":"api_request"}}`), &r)
	if err != nil {
		t.Fatal(err)
	}
	if r.Budget == nil || r.Budget.WallTimeoutSec.Mode != budget.ModeBounded || r.Budget.LegacyTimeoutSec() != 900 {
		t.Fatalf("budget not unmarshaled: %+v", r.Budget)
	}
	if !r.MaxTurnsUnlimited {
		t.Fatal("maxTurnsUnlimited should be true")
	}
	var snake DispatchRequest
	if err := json.Unmarshal([]byte(`{"max_turns":-1,"max_turns_unlimited":false,"budget":{"maxTurns":{"mode":"bounded","value":10},"source":"api_request"}}`), &snake); err != nil {
		t.Fatal(err)
	}
	if snake.MaxTurns != -1 || snake.Budget == nil || snake.Budget.LegacyMaxTurns() != 10 {
		t.Fatalf("snake_case unmarshal: %+v", snake)
	}
}

func TestValidateBudgetInputStrict(t *testing.T) {
	val := 10
	badInherit := &budget.Contract{MaxTurns: budget.Bound{Mode: budget.ModeInherit, Value: &val}}
	if _, err := ValidateBudgetInput(badInherit, budget.SourceAPIRequest); err == nil {
		t.Fatal("inherit with value must fail validation")
	}
	zeroSchema := &budget.Contract{MaxTurns: budget.Bound{Mode: budget.ModeBounded, Value: &val}}
	got, err := ValidateBudgetInput(zeroSchema, budget.SourceSchedulePolicy)
	if err != nil || got.SchemaVersion != 1 || got.Source != budget.SourceSchedulePolicy || got.MaxTurns.Mode != budget.ModeBounded {
		t.Fatalf("valid input normalize: got=%+v err=%v", got, err)
	}
	if got.Source == "" || zeroSchema.Source != "" {
		t.Fatal("input contract must not be mutated")
	}
}
