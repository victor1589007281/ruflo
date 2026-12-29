package schedule

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anthropic/claude-go/pkg/budget"
)

func TestScheduleFlatMaxTurnsOverCapBoundedAndInvalidStill400(t *testing.T) {
	for _, budgetFlag := range []bool{false, true} {
		t.Run(fmt.Sprintf("budgetFlag=%v", budgetFlag), func(t *testing.T) {
			if budgetFlag {
				t.Setenv("BUDGET_CONTRACT_V1", "true")
			} else {
				t.Setenv("BUDGET_CONTRACT_V1", "false")
			}
			svc := newTestService(t, Config{})
			svc.SetExecutor(&mockExecutor{})
			ts := httptest.NewServer(NewHTTPHandler(svc))
			defer ts.Close()
			base := ts.URL + "/api/schedules"

			// 旧平铺 maxTurns:1000000 -> bounded(1000000)，不偷换 unlimited，也不 400。
			st, _, raw := doReq(t, "POST", base, `{"name":"legacy-cap","cron":"0 9 * * *","target":{"kind":"bot_dispatch","subjectKey":"s-cap"},"policy":{"maxTurns":1000000}}`)
			if st != http.StatusCreated {
				t.Fatalf("flag=%v POST maxTurns=1000000 expected 201, got %d %s", budgetFlag, st, raw)
			}
			var created struct {
				Task Task `json:"task"`
			}
			if err := json.Unmarshal([]byte(raw), &created); err != nil {
				t.Fatalf("decode created task: %v (%s)", err, raw)
			}
			p := created.Task.Policy
			if p.MaxTurns != 1000000 {
				t.Fatalf("flat Policy.MaxTurns = %d, want 1000000", p.MaxTurns)
			}
			if p.Budget != nil && (p.Budget.MaxTurns.Mode != budget.ModeBounded || p.Budget.MaxTurns.Value == nil || *p.Budget.MaxTurns.Value != 1000000) {
				t.Fatalf("Policy.Budget.MaxTurns must be bounded 1000000, got %+v", p.Budget.MaxTurns)
			}

			// PATCH 同样兼容旧平铺超上限。
			st, _, raw = doReq(t, "PATCH", base+"/"+created.Task.ID, `{"policy":{"maxTurns":1000000}}`)
			if st != http.StatusOK {
				t.Fatalf("flag=%v PATCH maxTurns=1000000 expected 200, got %d %s", budgetFlag, st, raw)
			}

			// 结构化 budget 契约仍走严格上界校验：bounded 1000000 (>10000) 必须 400；负数平铺也必须 400。
			for _, badPol := range []string{
				`{"maxTurns":-1}`,
				`{"maxTokens":-5}`,
				`{"budget":{"schemaVersion":1,"source":"schedule_policy","maxTurns":{"mode":"bounded","value":1000000}}}`,
			} {
				st, _, raw := doReq(t, "POST", base, `{"name":"bad","cron":"0 9 * * *","target":{"kind":"bot_dispatch","subjectKey":"s-cap"},"policy":`+badPol+`}`)
				if st != http.StatusBadRequest {
					t.Fatalf("flag=%v bad policy %s expected 400, got %d %s", budgetFlag, badPol, st, raw)
				}
			}
		})
	}
}
