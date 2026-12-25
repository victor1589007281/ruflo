package sessionapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/termreason"
)

func TestSpecHashIgnoresBudget(t *testing.T) {
	base := Spec{
		ID:           "s1",
		Name:         "s1",
		SystemPrompt: "hello",
		MaxTurns:     20,
		MaxTokens:    50000,
	}
	withB := base
	withB.Budget = budget.New("api_request")
	withB.Budget.MaxTurns = budget.Bounded(99)
	withB.Budget.WallTimeoutSec = budget.Unlimited()

	h1 := SpecHash(base)
	h2 := SpecHash(withB)
	if h1 != h2 {
		t.Fatalf("SpecHash must ignore Budget: %s != %s", h1, h2)
	}

	cl := cloneSpec(withB)
	if cl.Budget == nil || cl.Budget == withB.Budget {
		t.Fatal("cloneSpec must deep-copy Budget pointer")
	}
	*cl.Budget.MaxTurns.Value = 123
	if *withB.Budget.MaxTurns.Value != 99 {
		t.Fatal("cloneSpec Budget.Value pointer shared with original")
	}
}

func TestWebappEnsureBudgetFlagOnOffAndProjection(t *testing.T) {
	var (
		mu         sync.Mutex
		ensureBody map[string]any
		turnBody   map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/claude-agent-sessions/ensure":
			_ = json.NewDecoder(r.Body).Decode(&ensureBody)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "session_id": "sess-b", "template_hash": "h1"})
		case r.Method == http.MethodPost && r.URL.Path == "/internal/claude-agent-sessions/bindings/sess-b/turns":
			_ = json.NewDecoder(r.Body).Decode(&turnBody)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "turn_id": "t-b", "status": "running"})
		case r.Method == http.MethodGet && r.URL.Path == "/internal/claude-agent-sessions/turns/t-b":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "turn_id": "t-b", "status": "completed", "reply": "ok"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	w := NewWebappExecutorWith(srv.URL, "tok-b", srv.Client())
	spec := Spec{
		ID:       "bind-b",
		Name:     "bind-b",
		Template: "bot.rc",
		Budget: &budget.Contract{
			SchemaVersion:  1,
			Source:         "role_meta",
			WallTimeoutSec: budget.Bounded(120),
			MaxTurns:       budget.Unlimited(),
			MaxTokens:      budget.Bounded(8192),
		},
	}

	// 1) flag 关闭：不发 budget/budgetMode，/turns 也不带 budget，但 legacy 投影已同步。
	t.Setenv("BUDGET_CONTRACT_V1", "false")
	if err := w.Ensure(context.Background(), spec); err != nil {
		t.Fatalf("Ensure (flag off): %v", err)
	}
	mu.Lock()
	if _, ok := ensureBody["budget"]; ok {
		t.Fatalf("flag off must not send budget in /ensure: %v", ensureBody)
	}
	if _, ok := ensureBody["budgetMode"]; ok {
		t.Fatalf("flag off must not send budgetMode: %v", ensureBody)
	}
	if _, ok := ensureBody["maxTurns"]; ok {
		t.Fatalf("unlimited maxTurns must project to 0 and be omitted in legacy body: %v", ensureBody)
	}
	if ensureBody["maxTokens"] != float64(8192) {
		t.Fatalf("expected legacy maxTokens projection 8192, got %v", ensureBody["maxTokens"])
	}
	mu.Unlock()

	if _, err := w.Run(context.Background(), "run-off-1", "bind-b", "hi", nil); err != nil {
		t.Fatalf("Run (flag off): %v", err)
	}
	mu.Lock()
	if _, ok := turnBody["budget"]; ok {
		t.Fatalf("flag off /turns must not send budget: %v", turnBody)
	}
	if turnBody["clientRunId"] != "run-off-1" {
		t.Fatalf("expected clientRunId run-off-1, got %v", turnBody["clientRunId"])
	}
	mu.Unlock()

	// 2) flag 开启：/ensure 与 /turns 都发 budget，且携带 camelCase schema。
	t.Setenv("BUDGET_CONTRACT_V1", "true")
	mu.Lock()
	ensureBody = map[string]any{}
	mu.Unlock()
	if err := w.Ensure(context.Background(), spec); err != nil {
		t.Fatalf("Ensure (flag on): %v", err)
	}
	mu.Lock()
	bRaw, ok := ensureBody["budget"].(map[string]any)
	if !ok {
		t.Fatalf("flag on /ensure missing budget object: %v", ensureBody)
	}
	if ensureBody["budgetMode"] != true {
		t.Fatalf("expected budgetMode=true, got %v", ensureBody["budgetMode"])
	}
	mt := bRaw["maxTurns"].(map[string]any)
	if mt["mode"] != "unlimited" {
		if _, hasVal := mt["value"]; hasVal {
			t.Fatalf("unlimited bound must not carry value: %v", mt)
		}
	} else if _, hasVal := mt["value"]; hasVal {
		t.Fatalf("unlimited bound must not carry value: %v", mt)
	}
	mu.Unlock()

	if _, err := w.Run(context.Background(), "run-on-1", "bind-b", "hi", nil); err != nil {
		t.Fatalf("Run (flag on): %v", err)
	}
	mu.Lock()
	if tb, ok := turnBody["budget"].(map[string]any); !ok || tb["source"] != "role_meta" {
		t.Fatalf("flag on /turns missing budget: %v", turnBody)
	}
	mu.Unlock()

	// 3) legacy MaxTurns/MaxTokens 仍保留：纯旧平铺字段在 flag 开启时也照旧发送。
	mu.Lock()
	ensureBody = map[string]any{}
	mu.Unlock()
	legacySpec := Spec{ID: "bind-legacy", Name: "bind-legacy", Template: "bot.rc", MaxTurns: 33, MaxTokens: 4096}
	if err := w.Ensure(context.Background(), legacySpec); err != nil {
		t.Fatalf("Ensure legacy: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if ensureBody["maxTurns"] != float64(33) || ensureBody["maxTokens"] != float64(4096) {
		t.Fatalf("legacy flat fields must still be sent: %v", ensureBody)
	}
	if _, ok := ensureBody["budget"]; ok {
		t.Fatalf("nil Budget must not emit budget: %v", ensureBody)
	}
}

func TestRunCancelledErrorInterfaces(t *testing.T) {
	if ErrRunCancelled.Error() != "webapp_session_run_cancelled" {
		t.Fatalf("ErrRunCancelled string changed: %q", ErrRunCancelled.Error())
	}
	re := termreason.NewReasonError(termreason.UserCancel, "user", "user_cancel: manual", nil)
	var err error = &RunCancelledError{ReasonError: re}
	if !errors.Is(err, ErrRunCancelled) {
		t.Fatal("RunCancelledError must match ErrRunCancelled")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatal("user_cancel ReasonError must match context.Canceled")
	}
	var got *termreason.ReasonError
	if !errors.As(err, &got) || got.Code != termreason.UserCancel || got.Source != "user" {
		t.Fatalf("errors.As(*termreason.ReasonError) failed: %v", got)
	}
	var rce *RunCancelledError
	if !errors.As(err, &rce) {
		t.Fatal("errors.As(*RunCancelledError) failed")
	}
}

func TestWebappTurnRemoteCancelReasonMapping(t *testing.T) {
	cases := []struct {
		name        string
		view        map[string]any
		wantCode    termreason.Code
		legacyIs    error
		legacyNotIs []error
	}{
		{
			name:     "cancelled with camelCase user_cancel",
			view:     map[string]any{"ok": true, "turn_id": "tc1", "status": "cancelled", "cancelReason": "user_cancel", "cancelSource": "user"},
			wantCode: termreason.UserCancel, legacyIs: ErrRunCancelled,
		},
		{
			name:     "cancelled with snake_case turn_timeout",
			view:     map[string]any{"ok": true, "turn_id": "tc2", "status": "cancelled", "cancel_reason": "turn_timeout", "cancel_source": "schedule_policy"},
			wantCode: termreason.TurnTimeout, legacyIs: ErrRunCancelled, legacyNotIs: []error{context.Canceled},
		},
		{
			name:     "failed with max_turns",
			view:     map[string]any{"ok": true, "turn_id": "tc3", "status": "failed", "cancelReason": "max_turns", "error": "reached limit"},
			wantCode: termreason.MaxTurns, legacyNotIs: []error{context.Canceled, context.DeadlineExceeded},
		},
		{
			name:        "failed without cancelReason keeps legacy format",
			view:        map[string]any{"ok": true, "turn_id": "tc4", "status": "failed", "error": "boom"},
			legacyNotIs: []error{ErrRunCancelled, context.Canceled, context.DeadlineExceeded},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tid := tc.view["turn_id"].(string)
			s2 := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					_ = json.NewEncoder(rw).Encode(map[string]any{"ok": true, "turn_id": tid, "status": "running"})
				case http.MethodGet:
					_ = json.NewEncoder(rw).Encode(tc.view)
				default:
					rw.WriteHeader(http.StatusNotFound)
				}
			}))
			defer s2.Close()
			w2 := &WebappExecutor{baseURL: s2.URL, token: "tok", client: s2.Client(), cancelRetryInterval: time.Millisecond}
			_, err := w2.Run(context.Background(), "r-"+tid, "b", "hi", nil)
			if err == nil {
				t.Fatal("expected error")
			}
			if tc.legacyIs != nil && !errors.Is(err, tc.legacyIs) {
				t.Fatalf("expected errors.Is(%v), got %v", tc.legacyIs, err)
			}
			for _, notIs := range tc.legacyNotIs {
				if errors.Is(err, notIs) {
					t.Fatalf("unexpected errors.Is(%v) on %v", notIs, err)
				}
			}
			if tc.wantCode == "" {
				if strings.Contains(err.Error(), "cancel_reason") || err.Error() != "webapp session run failed: boom" {
					t.Fatalf("legacy failed error format changed: %v", err)
				}
				return
			}
			var re *termreason.ReasonError
			if !errors.As(err, &re) || re.Code != tc.wantCode {
				t.Fatalf("expected ReasonError code %s, got %v", tc.wantCode, err)
			}
		})
	}
}

func TestWebappRunLocalTimeoutCauseSendsCancelAndPreservesReason(t *testing.T) {
	var (
		mu         sync.Mutex
		cancelBody map[string]any
		gotToken   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/claude-agent-sessions/bindings/b1/turns":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "turn_id": "t-to", "status": "running"})
		case r.Method == http.MethodPost && r.URL.Path == "/internal/claude-agent-sessions/turns/t-to/cancel":
			mu.Lock()
			gotToken = r.Header.Get("X-Webapp-Service-Token")
			_ = json.NewDecoder(r.Body).Decode(&cancelBody)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "status": "cancelled", "interruptAcked": true})
		case r.Method == http.MethodGet && r.URL.Path == "/internal/claude-agent-sessions/turns/t-to":
			<-r.Context().Done() // 阻塞到 ctx 取消，测试取消路径先于远端轮询响应。
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	w := &WebappExecutor{
		baseURL: srv.URL, token: "secret-token-xyz", client: srv.Client(),
		cancelAttemptTimeout: time.Second, cancelTotalBudget: 3 * time.Second, cancelRetryInterval: 10 * time.Millisecond,
	}
	t.Setenv("CLAUDE_GO_WEBAPP_TURN_POLL_MS", "100")

	ctx, cancel := context.WithTimeoutCause(context.Background(), 120*time.Millisecond, &budget.TimeoutCause{
		Kind: budget.TimeoutKindTurn, LimitSec: 42, Source: "schedule_policy",
	})
	defer cancel()
	_, err := w.RunWithTurnKey(ctx, "run-to", "", "b1", "hello", nil)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded compatible error, got %v", err)
	}
	var re *termreason.ReasonError
	if !errors.As(err, &re) || re.Code != termreason.TurnTimeout {
		t.Fatalf("expected typed ReasonError turn_timeout, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if cancelBody["reason"] != "turn_timeout" {
		t.Fatalf("cancel reason = %v, want turn_timeout", cancelBody["reason"])
	}
	if cancelBody["timeoutSec"] != float64(42) {
		t.Fatalf("cancel timeoutSec = %v, want 42", cancelBody["timeoutSec"])
	}
	if cancelBody["source"] != "schedule_policy" {
		t.Fatalf("cancel source = %v, want schedule_policy", cancelBody["source"])
	}
	if gotToken != "secret-token-xyz" {
		t.Fatalf("service token header missing on cancel: %q", gotToken)
	}
}

func TestCancelRemoteRetrySemanticsAndDetachedCtx(t *testing.T) {
	var (
		mu     sync.Mutex
		bodies []map[string]any
		modes  = map[string][]int{} // path → 状态码序列
		counts = map[string]int{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		tid := r.URL.Path[len("/internal/claude-agent-sessions/turns/"):]
		tid = tid[:len(tid)-len("/cancel")]
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		counts[tid]++
		seq := modes[tid]
		idx := counts[tid] - 1
		code := 200
		if idx < len(seq) {
			code = seq[idx]
		} else if len(seq) > 0 {
			code = seq[len(seq)-1]
		}
		switch tid {
		case "flaky-unack":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "interruptAcked": false})
		default:
			if code != 200 {
				w.WriteHeader(code)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "boom"})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "status": "cancelled", "interruptAcked": true, "cancelReason": b["reason"]})
			}
		}
	}))
	defer srv.Close()

	w := &WebappExecutor{
		baseURL: srv.URL, token: "tok", client: srv.Client(),
		cancelAttemptTimeout: 200 * time.Millisecond,
		cancelTotalBudget:    2 * time.Second,
		cancelRetryInterval:  20 * time.Millisecond,
	}

	modes["flaky-500"] = []int{500, 200}
	if err := w.cancelRemote("flaky-500", "user_cancel", "user", 30); err != nil {
		t.Fatalf("500 then 200 should succeed after 1 retry, got %v", err)
	}
	if counts["flaky-500"] != 2 {
		t.Fatalf("expected 2 attempts for flaky-500, got %d", counts["flaky-500"])
	}

	modes["bad-400"] = []int{400}
	if err := w.cancelRemote("bad-400", "user_cancel", "user", 30); err == nil {
		t.Fatal("400 must return error")
	}
	if counts["bad-400"] != 1 {
		t.Fatalf("400 must not be retried, got %d attempts", counts["bad-400"])
	}

	modes["always-503"] = []int{503}
	if err := w.cancelRemote("always-503", "user_cancel", "user", 30); err == nil {
		t.Fatal("503 twice must return error after retry budget")
	}
	if counts["always-503"] != 2 {
		t.Fatalf("expected max 2 attempts for 503, got %d", counts["always-503"])
	}

	modes["flaky-unack"] = []int{200}
	if err := w.cancelRemote("flaky-unack", "", "", 0); err == nil {
		t.Fatal("interruptAcked=false must return unacked error")
	}

	// 已取消的调用方 ctx 不影响 detached cancel，且空 reason 默认 user_cancel。
	cctx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := w.CancelRemoteTurn(cctx, "detached-1", "", "", 12); err != nil {
		t.Fatalf("CancelRemoteTurn with cancelled caller ctx should still succeed: %v", err)
	}
	mu.Lock()
	last := bodies[len(bodies)-1]
	mu.Unlock()
	if last["reason"] != "user_cancel" || last["timeoutSec"] != float64(12) {
		t.Fatalf("default reason / timeoutSec body mismatch: %v", last)
	}
}

func TestCancelRunFindsActiveTurnAndClearsOnExit(t *testing.T) {
	var (
		mu           sync.Mutex
		state        atomic.Value // string: running | cancelled
		cancelReason string
		cancelSource string
	)
	state.Store("running")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/claude-agent-sessions/bindings/bc/turns":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "turn_id": "t-active", "status": "running"})
		case r.Method == http.MethodPost && r.URL.Path == "/internal/claude-agent-sessions/turns/t-active/cancel":
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			mu.Lock()
			cancelReason, _ = b["reason"].(string)
			cancelSource, _ = b["source"].(string)
			mu.Unlock()
			state.Store("cancelled")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "status": "cancelled", "interruptAcked": true})
		case r.Method == http.MethodGet && r.URL.Path == "/internal/claude-agent-sessions/turns/t-active":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "turn_id": "t-active", "status": state.Load().(string)})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("CLAUDE_GO_WEBAPP_TURN_POLL_MS", "100")

	w := &WebappExecutor{baseURL: srv.URL, token: "tok", client: srv.Client(), cancelRetryInterval: 10 * time.Millisecond}
	done := make(chan error, 1)
	go func() {
		_, err := w.Run(context.Background(), "local-run-9", "bc", "hi", nil)
		done <- err
	}()

	// 等活跃 turn 登记后按 runID 取消。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		w.mu.Lock()
		tid := w.runTurnID["local-run-9"]
		w.mu.Unlock()
		if tid == "t-active" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := w.CancelRun(context.Background(), "bc", "local-run-9", "user_cancel", "user"); err != nil {
		t.Fatalf("CancelRun failed: %v", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrRunCancelled) {
			t.Fatalf("expected ErrRunCancelled from remote terminal after cancel, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunWithTurnKey did not exit after remote cancel")
	}
	mu.Lock()
	defer mu.Unlock()
	if cancelReason != "user_cancel" || cancelSource != "user" {
		t.Fatalf("cancel body reason/source = %q/%q", cancelReason, cancelSource)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.runTurnID) != 0 || len(w.sessionTurnID) != 0 {
		t.Fatalf("active turn maps must be cleared on exit: run=%v sess=%v", w.runTurnID, w.sessionTurnID)
	}
}
