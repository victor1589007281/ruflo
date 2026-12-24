package remotecontrol

import (
	"encoding/json"
	"testing"

	"github.com/anthropic/claude-go/pkg/engine"
)

func TestConfigPatchMaxTokensAliasesAndApply(t *testing.T) {
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"maxTokens":50000}`, 50000},
		{`{"maxRunTokens":60000}`, 60000},
		{`{"max_tokens":70000}`, 70000},
		{`{"maxRunTokens":0}`, 0},
	} {
		var p ConfigPatch
		if err := json.Unmarshal([]byte(tc.body), &p); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.body, err)
		}
		if p.MaxTokens == nil || *p.MaxTokens != tc.want {
			t.Fatalf("body=%s got MaxTokens=%v want %d", tc.body, p.MaxTokens, tc.want)
		}
		if httpPatchEmpty(p) {
			t.Fatalf("patch %s must not be empty", tc.body)
		}
		next, changed := turnApplyPatch(SessionConfig{}, p)
		if !changed && tc.want != 0 {
			t.Fatalf("expected change for %s", tc.body)
		}
		if next.MaxTokens != tc.want {
			t.Fatalf("applied MaxTokens=%d want %d", next.MaxTokens, tc.want)
		}
	}

	var pt ConfigPatch
	if err := json.Unmarshal([]byte(`{"maxTurns":7,"maxRunTokens":12345}`), &pt); err != nil {
		t.Fatal(err)
	}
	if pt.MaxTurns == nil || *pt.MaxTurns != 7 || pt.MaxTokens == nil || *pt.MaxTokens != 12345 {
		t.Fatalf("unexpected patch: %+v", pt)
	}
	neg := -1
	if err := turnValidatePatch(ConfigPatch{MaxTurns: &neg}); err == nil {
		t.Fatal("negative maxTurns should be rejected")
	}
	if err := turnValidatePatch(ConfigPatch{MaxTokens: &neg}); err == nil {
		t.Fatal("negative maxTokens should be rejected")
	}

	var sc SessionConfig
	if err := json.Unmarshal([]byte(`{"executor":"native","maxRunTokens":8888,"max_turns":12}`), &sc); err != nil {
		t.Fatal(err)
	}
	if sc.MaxTokens != 8888 || sc.MaxTurns != 12 {
		t.Fatalf("SessionConfig alias decode failed: %+v", sc)
	}
}

func TestInstallNativeRunBudgetLinknameGate(t *testing.T) {
	eng := &engine.QueryEngine{}
	restore, probe := installNativeRunBudget(eng, 1000)
	if eng.RunBudget == nil || probe == nil {
		t.Fatal("RunBudget gate was not installed on engine")
	}
	if probe.Limit() != 1000 {
		t.Fatalf("Limit=%d want 1000", probe.Limit())
	}
	probeGate := eng.RunBudget
	probeGate.Spend(600)
	if probe.Exhausted() {
		t.Fatal("should not be exhausted below limit")
	}
	probeGate.Spend(401)
	if !probe.Exhausted() || probe.Spent() != 1001 {
		t.Fatalf("expected exhausted spent=1001, got exhausted=%v spent=%d", probe.Exhausted(), probe.Spent())
	}
	restore()
	if eng.RunBudget != nil {
		t.Fatal("restore should restore nil RunBudget")
	}
}
