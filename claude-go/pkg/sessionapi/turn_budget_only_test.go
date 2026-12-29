package sessionapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/anthropic/claude-go/pkg/budget"
)

type recordingProgressObserver struct {
	mu      sync.Mutex
	stages  []string
	injects []string
}

func (o *recordingProgressObserver) OnInject(text string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.injects = append(o.injects, text)
}

func (o *recordingProgressObserver) OnTurnProgress(stage, detail string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stages = append(o.stages, stage+":"+detail)
}

func TestWebappExecutorExplicitSessionIDAndTurnBudgetOnly(t *testing.T) {
	var mu sync.Mutex
	var ensureBodies []map[string]any
	var turnBodies []map[string]any
	var turnPaths []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/claude-agent-sessions/ensure":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			ensureBodies = append(ensureBodies, body)
			bk, _ := body["bindingKey"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "sessionId": bk, "templateHash": "th-1"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/turns"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			turnBodies = append(turnBodies, body)
			turnPaths = append(turnPaths, r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "turn_id": "t-1", "session_id": "s-1", "status": "running"})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/internal/claude-agent-sessions/turns/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "id": "t-1", "status": "succeeded", "reply": "done"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("CLAUDE_GO_WEBAPP_TURN_POLL_MS", "100")
	w := NewWebappExecutorWith(srv.URL, "tok", srv.Client())
	ctx := context.Background()

	base := Spec{
		ID:             "uuid-1",
		Name:           "角色A",
		Template:       "desk.bot-rc",
		Backend:        "webapp-claude-go-rc",
		Executor:       "native",
		ExecutionTrack: "rc",
		MaxTurns:       8,
		MaxTokens:      50000,
		RoleKey:        "role-A",
		SessionPolicy:  "reuse_role_session",
	}
	if err := w.Ensure(ctx, base); err != nil {
		t.Fatalf("Ensure base: %v", err)
	}
	mu.Lock()
	b0 := ensureBodies[0]
	mu.Unlock()
	if b0["bindingKey"] != "uuid-1" {
		t.Fatalf("initial bindingKey = %v, want uuid-1", b0["bindingKey"])
	}

	// 显式 ExplicitSessionID + TurnBudgetOnly：bindingKey 用显式会话，且 /ensure 不带任何预算字段。
	bc := budget.New(budget.SourceSchedulePolicy)
	bc.MaxTurns = budget.Bounded(12)
	bc.MaxTokens = budget.Bounded(90000)
	explicitSpec := base
	explicitSpec.ID = "uuid-2"
	explicitSpec.ExplicitSessionID = "explicit-sess-1"
	explicitSpec.TurnBudgetOnly = true
	explicitSpec.Budget = bc
	explicitSpec.MaxTurns = 12
	explicitSpec.MaxTokens = 90000
	if err := w.Ensure(ctx, explicitSpec); err != nil {
		t.Fatalf("Ensure explicitSpec: %v", err)
	}
	mu.Lock()
	b1 := ensureBodies[1]
	mu.Unlock()
	if b1["bindingKey"] != "explicit-sess-1" {
		t.Fatalf("explicit bindingKey = %v, want explicit-sess-1 (must beat uuid-1/uuid-2 caches)", b1["bindingKey"])
	}
	for _, k := range []string{"maxTurns", "maxTokens", "maxRunTokens", "maxTurnsUnlimited", "budget", "budgetMode"} {
		if _, ok := b1[k]; ok {
			t.Fatalf("TurnBudgetOnly /ensure must omit %s, body=%v", k, b1)
		}
	}

	// 后续同角色非显式 Ensure 仍复用缓存的 uuid-1（未被 explicit-sess-1 劫持），且预算字段恢复携带。
	nextSpec := base
	nextSpec.ID = "uuid-3"
	if err := w.Ensure(ctx, nextSpec); err != nil {
		t.Fatalf("Ensure nextSpec: %v", err)
	}
	mu.Lock()
	b2 := ensureBodies[2]
	mu.Unlock()
	if b2["bindingKey"] != "uuid-1" {
		t.Fatalf("non-explicit role bindingKey = %v, want cached uuid-1 (not hijacked by explicit)", b2["bindingKey"])
	}
	if b2["maxTurns"] != float64(8) || b2["maxTokens"] != float64(50000) {
		t.Fatalf("non-TurnBudgetOnly /ensure should carry budget fields: %v", b2)
	}

	// TurnRunOverrides 只随当次 /turns 发送 budget / maxTurns / explicitBudget / source。
	bcRun := budget.New(budget.SourceSchedulePolicy)
	bcRun.MaxTurns = budget.Bounded(9)
	bcRun.MaxTokens = budget.Unlimited()
	bcRun.WallTimeoutSec = budget.Bounded(120)
	obs := &recordingProgressObserver{}
	runCtx := WithTurnRunOverrides(ctx, TurnRunOverrides{Source: "schedule", Budget: bcRun})
	reply, err := w.RunWithTurnKey(runCtx, "run-1", "tk-1", "explicit-sess-1", "do work", obs)
	if err != nil || reply != "done" {
		t.Fatalf("RunWithTurnKey with overrides: reply=%q err=%v", reply, err)
	}
	mu.Lock()
	t0 := turnBodies[0]
	t0Path := turnPaths[0]
	mu.Unlock()
	if t0Path != "/internal/claude-agent-sessions/bindings/explicit-sess-1/turns" {
		t.Fatalf("turn path = %s", t0Path)
	}
	if t0["source"] != "schedule" {
		t.Fatalf("turn source = %v, want schedule", t0["source"])
	}
	if t0["maxTurns"] != float64(9) {
		t.Fatalf("turn maxTurns = %v, want 9", t0["maxTurns"])
	}
	eb, _ := t0["explicitBudget"].(map[string]any)
	if eb == nil || eb["maxTurns"] != float64(9) || eb["unlimitedRunTokens"] != true || eb["wallTimeoutSec"] != float64(120) {
		t.Fatalf("turn explicitBudget wrong: %v", t0["explicitBudget"])
	}
	if bm, _ := t0["budget"].(map[string]any); bm == nil {
		t.Fatalf("turn budget contract should be present: %v", t0)
	}
	obs.mu.Lock()
	stages := append([]string(nil), obs.stages...)
	obs.mu.Unlock()
	hasSubmitted := false
	for _, s := range stages {
		if strings.HasPrefix(s, "submitted:t-1") {
			hasSubmitted = true
		}
	}
	if !hasSubmitted {
		t.Fatalf("expected submitted progress notification, got %v", stages)
	}

	// 下一轮不带 overrides：/turns 绝不继承上一轮 explicitBudget/source/budget（也未写入 sessionBudget 缓存）。
	if _, err := w.RunWithTurnKey(ctx, "run-2", "tk-2", "explicit-sess-1", "next turn", nil); err != nil {
		t.Fatalf("RunWithTurnKey plain: %v", err)
	}
	mu.Lock()
	t1 := turnBodies[1]
	mu.Unlock()
	for _, k := range []string{"source", "explicitBudget", "maxTurns", "budget"} {
		if _, ok := t1[k]; ok {
			t.Fatalf("plain turn leaked per-turn field %s: %v", k, t1)
		}
	}
}
