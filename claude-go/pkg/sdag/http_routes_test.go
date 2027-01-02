package sdag

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type mockCall struct {
	method string
	args   []any
}

type mockService struct {
	mu    sync.Mutex
	calls []mockCall

	validateFn func(ctx context.Context, req ValidateRequest) (*ValidateResponse, error)
	startFn    func(ctx context.Context, req StartRunRequest) (*StartRunResponse, error)
	listRunsFn func(ctx context.Context, status string) ([]RunSummary, error)
	getRunFn   func(ctx context.Context, runID string) (*DagRunState, error)
	invokeFn   func(ctx context.Context, toolName string, args map[string]any) (any, error)
	toolErr    error
}

var _ Service = (*mockService)(nil)

func (m *mockService) record(method string, args ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, mockCall{method: method, args: args})
}

func (m *mockService) callCount(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.calls {
		if c.method == method {
			n++
		}
	}
	return n
}

func (m *mockService) lastCall(method string) (mockCall, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.calls) - 1; i >= 0; i-- {
		if m.calls[i].method == method {
			return m.calls[i], true
		}
	}
	return mockCall{}, false
}

func (m *mockService) ValidateSpec(ctx context.Context, req ValidateRequest) (*ValidateResponse, error) {
	m.record("ValidateSpec", req)
	if m.validateFn != nil {
		return m.validateFn(ctx, req)
	}
	return &ValidateResponse{Valid: true}, nil
}

func (m *mockService) StartRun(ctx context.Context, req StartRunRequest) (*StartRunResponse, error) {
	m.record("StartRun", req)
	if m.startFn != nil {
		return m.startFn(ctx, req)
	}
	return &StartRunResponse{RunID: "run-1", CoordinatorSessionID: "sess-c", Status: RunRunning}, nil
}

func (m *mockService) ListRuns(ctx context.Context, statusFilter string) ([]RunSummary, error) {
	m.record("ListRuns", statusFilter)
	if m.listRunsFn != nil {
		return m.listRunsFn(ctx, statusFilter)
	}
	return nil, nil
}

func (m *mockService) GetRun(ctx context.Context, runID string) (*DagRunState, error) {
	m.record("GetRun", runID)
	if m.getRunFn != nil {
		return m.getRunFn(ctx, runID)
	}
	return sampleRunState(runID, 7), nil
}

func sampleRunState(runID string, version int64) *DagRunState {
	return &DagRunState{
		Version: version,
		RunID:   runID,
		Status:  RunRunning,
		Nodes: map[string]*NodeState{
			"n1": {NodeID: "n1", Status: NodeReady},
		},
	}
}

func (m *mockService) PauseRun(ctx context.Context, runID string) (*DagRunState, error) {
	m.record("PauseRun", runID)
	return sampleRunState(runID, 8), nil
}

func (m *mockService) ResumeRun(ctx context.Context, runID string) (*DagRunState, error) {
	m.record("ResumeRun", runID)
	return sampleRunState(runID, 9), nil
}

func (m *mockService) CancelRun(ctx context.Context, runID string) (*DagRunState, error) {
	m.record("CancelRun", runID)
	st := sampleRunState(runID, 10)
	st.Status = RunCancelled
	return st, nil
}

func (m *mockService) AnswerDecision(ctx context.Context, runID, decisionID, option, note, answeredBy string) (*DagRunState, error) {
	m.record("AnswerDecision", runID, decisionID, option, note, answeredBy)
	return sampleRunState(runID, 11), nil
}

func (m *mockService) RetryNode(ctx context.Context, runID, nodeID, instruction string) (*DagRunState, error) {
	m.record("RetryNode", runID, nodeID, instruction)
	return sampleRunState(runID, 12), nil
}

func (m *mockService) ListRunEvents(ctx context.Context, runID string, limit int, beforeID int64) ([]EventLogRecord, error) {
	m.record("ListRunEvents", runID, limit, beforeID)
	return []EventLogRecord{{ID: 42, RunID: runID, EventID: "e1", Type: "test"}}, nil
}

func (m *mockService) ListRunAttempts(ctx context.Context, runID, nodeID string, limit int) ([]AttemptRecord, error) {
	m.record("ListRunAttempts", runID, nodeID, limit)
	return nil, nil
}

func (m *mockService) ListRunDecisions(ctx context.Context, runID string) ([]DecisionRecord, error) {
	m.record("ListRunDecisions", runID)
	return nil, nil
}

func (m *mockService) InvokeTool(ctx context.Context, toolName string, args map[string]any) (any, error) {
	copied := map[string]any{}
	for k, v := range args {
		copied[k] = v
	}
	m.record("InvokeTool", toolName, copied)
	if m.toolErr != nil {
		return nil, m.toolErr
	}
	if m.invokeFn != nil {
		return m.invokeFn(ctx, toolName, args)
	}
	return map[string]any{"ok": true, "tool": toolName}, nil
}

func decodeBodyMap(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("failed to decode JSON %q: %v", body, err)
	}
	return m
}

func TestValidateRoute(t *testing.T) {
	svc := &mockService{
		validateFn: func(ctx context.Context, req ValidateRequest) (*ValidateResponse, error) {
			if string(req.Spec) != `{"name":"demo"}` {
				return nil, NewError(400, "invalid_spec", "unexpected spec")
			}
			return &ValidateResponse{Valid: false, Errors: []FieldError{{Path: "nodes", Code: "required", Message: "missing"}}}, nil
		},
	}
	h := NewHTTPHandler(svc)

	req := httptest.NewRequest(http.MethodPost, "/api/sdag/validate", strings.NewReader(`{"spec":{"name":"demo"}}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("unexpected content type %s", ct)
	}
	m := decodeBodyMap(t, rec.Body.Bytes())
	if m["valid"] != false {
		t.Errorf("expected valid=false got %v", m["valid"])
	}

	// Malformed JSON envelope -> 400 invalid_json
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sdag/validate", strings.NewReader(`{"spec":`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 got %d", rec.Code)
	}
	if got := decodeBodyMap(t, rec.Body.Bytes())["code"]; got != "invalid_json" {
		t.Errorf("expected invalid_json code got %v", got)
	}

	// Method check
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sdag/validate", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405 got %d", rec.Code)
	}
}

func TestRunsCollectionAndCRUD(t *testing.T) {
	svc := &mockService{}
	mux := http.NewServeMux()
	mux.Handle("/api/sdag/", NewHTTPHandler(svc))
	mux.Handle("/sdag-tools/", NewHTTPHandler(svc))

	// POST /api/sdag/runs -> 201
	body := `{"spec":{"name":"x"},"resolvedCoordinator":{"sessionId":"s1"},"resolvedNodes":{}}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sdag/runs", strings.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 got %d: %s", rec.Code, rec.Body.String())
	}
	m := decodeBodyMap(t, rec.Body.Bytes())
	if m["runId"] != "run-1" || m["coordinatorSessionId"] != "sess-c" {
		t.Errorf("unexpected StartRunResponse: %v", m)
	}

	// GET /api/sdag/runs?status=running -> {"runs":[]} non-null
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sdag/runs?status=running", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d", rec.Code)
	}
	if strings.TrimSpace(rec.Body.String()) != `{"runs":[]}` {
		t.Errorf("expected {\"runs\":[]} got %s", strings.TrimSpace(rec.Body.String()))
	}
	if c, ok := svc.lastCall("ListRuns"); !ok || c.args[0].(string) != "running" {
		t.Errorf("ListRuns not called with status filter: %+v", c)
	}

	// GET /api/sdag/runs/{runId} -> top-level DagRunState fields version/nodes
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sdag/runs/run-42", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d", rec.Code)
	}
	st := decodeBodyMap(t, rec.Body.Bytes())
	if st["version"] != float64(7) || st["runId"] != "run-42" || st["nodes"] == nil {
		t.Errorf("expected top-level DagRunState fields, got %v", st)
	}

	// Non-GET on bare {runId} -> 405
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/sdag/runs/run-42", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405 got %d", rec.Code)
	}

	// Pause / Resume / Cancel
	for _, tc := range []struct {
		sub  string
		call string
	}{
		{"pause", "PauseRun"},
		{"resume", "ResumeRun"},
		{"cancel", "CancelRun"},
	} {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sdag/runs/run-42/"+tc.sub, strings.NewReader(`{"reason":"test"}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s expected 200 got %d", tc.sub, rec.Code)
		}
		if svc.callCount(tc.call) != 1 {
			t.Errorf("%s call count = %d", tc.call, svc.callCount(tc.call))
		}
	}
	// Empty body tolerated on pause
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sdag/runs/run-42/pause", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("empty-body pause expected 200 got %d", rec.Code)
	}

	// AnswerDecision with answeredBy default + explicit
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sdag/runs/run-42/decisions/dec-9/answer",
		strings.NewReader(`{"option":"approve","note":"looks good"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("answer expected 200 got %d", rec.Code)
	}
	c, _ := svc.lastCall("AnswerDecision")
	wantArgs := []any{"run-42", "dec-9", "approve", "looks good", "user"}
	for i, w := range wantArgs {
		if c.args[i] != w {
			t.Errorf("AnswerDecision arg[%d] = %v, want %v", i, c.args[i], w)
		}
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sdag/runs/run-42/decisions/dec-9/answer",
		strings.NewReader(`{"option":"reject","answeredBy":"alice"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("answer 2 expected 200 got %d", rec.Code)
	}
	c, _ = svc.lastCall("AnswerDecision")
	if c.args[4] != "alice" {
		t.Errorf("expected answeredBy alice got %v", c.args[4])
	}

	// Empty option -> 400 invalid_option
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sdag/runs/run-42/decisions/dec-9/answer", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest || decodeBodyMap(t, rec.Body.Bytes())["code"] != "invalid_option" {
		t.Errorf("expected 400 invalid_option got %d %s", rec.Code, rec.Body.String())
	}

	// RetryNode
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sdag/runs/run-42/nodes/nodeA/retry",
		strings.NewReader(`{"instruction":"fix tests"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("retry expected 200 got %d", rec.Code)
	}
	c, _ = svc.lastCall("RetryNode")
	if c.args[0] != "run-42" || c.args[1] != "nodeA" || c.args[2] != "fix tests" {
		t.Errorf("unexpected RetryNode args: %v", c.args)
	}

	// Events with limit & beforeId
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sdag/runs/run-42/events?limit=15&beforeId=987", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("events expected 200 got %d", rec.Code)
	}
	c, _ = svc.lastCall("ListRunEvents")
	if c.args[1] != 15 || c.args[2] != int64(987) {
		t.Errorf("unexpected ListRunEvents args: %v", c.args)
	}
	evMap := decodeBodyMap(t, rec.Body.Bytes())
	if arr, ok := evMap["events"].([]any); !ok || len(arr) != 1 {
		t.Errorf("unexpected events payload: %v", evMap)
	}

	// Default limit when not specified
	svc2 := &mockService{}
	rec = httptest.NewRecorder()
	NewHTTPHandler(svc2).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/runs/run-42/events", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("stripped path /runs/... expected 200 got %d", rec.Code)
	}
	c, _ = svc2.lastCall("ListRunEvents")
	if c.args[1] != 100 || c.args[2] != int64(0) {
		t.Errorf("default limit expected 100 got %v", c.args)
	}

	// Attempts & Decisions non-null arrays
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sdag/runs/run-42/attempts?nodeId=n2&limit=5", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"attempts":[]}` {
		t.Errorf("attempts: %d %s", rec.Code, rec.Body.String())
	}
	c, _ = svc.lastCall("ListRunAttempts")
	if c.args[1] != "n2" || c.args[2] != 5 {
		t.Errorf("ListRunAttempts args: %v", c.args)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sdag/runs/run-42/decisions", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"decisions":[]}` {
		t.Errorf("decisions: %d %s", rec.Code, rec.Body.String())
	}

	// Unknown subpath -> 404 JSON
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sdag/runs/run-42/unknown", nil))
	if rec.Code != http.StatusNotFound || decodeBodyMap(t, rec.Body.Bytes())["code"] != "not_found" {
		t.Errorf("expected 404 not_found got %d %s", rec.Code, rec.Body.String())
	}
}

func TestErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"sdag 403", NewError(403, "run_token_invalid", "bad token"), 403, "run_token_invalid"},
		{"sdag 404", NewError(404, "run_not_found", "no such run"), 404, "run_not_found"},
		{"sdag 409 details", &SDagError{Status: 409, Code: "client_call_conflict", Message: "conflict", Details: map[string]any{"k": "v"}}, 409, "client_call_conflict"},
		{"ErrNotFound", ErrNotFound, 404, "run_not_found"},
		{"ErrVersionConflict", ErrVersionConflict, 409, "version_conflict"},
		{"plain", errors.New("boom"), 500, "internal_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &mockService{toolErr: tc.err}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/sdag-tools/dag_dispatch", strings.NewReader(`{"_auth":{}}`))
			req.RemoteAddr = "127.0.0.1:1234"
			NewHTTPHandler(svc).ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("expected status %d got %d (%s)", tc.status, rec.Code, rec.Body.String())
			}
			m := decodeBodyMap(t, rec.Body.Bytes())
			if m["code"] != tc.code {
				t.Errorf("expected code %s got %v", tc.code, m["code"])
			}
			if m["error"] == "" || m["error"] == nil {
				t.Errorf("expected non-empty error message")
			}
		})
	}

	// Details presence
	svc := &mockService{toolErr: &SDagError{Status: 400, Code: "invalid_spec", Message: "bad", Details: []FieldError{{Path: "a"}}}}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/sdag-tools/dag_dispatch", strings.NewReader(`{"_auth":{}}`))
	req.RemoteAddr = "127.0.0.1:1234"
	NewHTTPHandler(svc).ServeHTTP(rec, req)
	if decodeBodyMap(t, rec.Body.Bytes())["details"] == nil {
		t.Errorf("expected details in response: %s", rec.Body.String())
	}
}

func TestSDAGToolsLoopbackAndAuth(t *testing.T) {
	svc := &mockService{}
	h := NewHTTPHandler(svc)

	for _, remote := range []string{"127.0.0.1:5555", "[::1]:5555", "127.0.0.1"} {
		svc.mu.Lock()
		svc.calls = nil
		svc.mu.Unlock()

		payload := `{"_auth":{"runId":"r1","runToken":"tok"},"nodeIds":["n1"]}`
		req := httptest.NewRequest(http.MethodPost, "/sdag-tools/dag_dispatch", strings.NewReader(payload))
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("remote %s expected 200 got %d: %s", remote, rec.Code, rec.Body.String())
		}
		c, ok := svc.lastCall("InvokeTool")
		if !ok || c.args[0] != ToolDispatch {
			t.Fatalf("InvokeTool not called correctly: %+v", c)
		}
		args := c.args[1].(map[string]any)
		auth, ok := args["_auth"].(map[string]any)
		if !ok || auth["runToken"] != "tok" {
			t.Errorf("_auth must be passed through intact, got %v", args)
		}
	}

	for _, remote := range []string{"10.1.2.3:5555", "192.168.1.5:1234", "8.8.8.8:443"} {
		svcBefore := svc.callCount("InvokeTool")
		req := httptest.NewRequest(http.MethodPost, "/sdag-tools/dag_dispatch", strings.NewReader(`{"_auth":{}}`))
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("remote %s expected 403 got %d", remote, rec.Code)
		}
		if decodeBodyMap(t, rec.Body.Bytes())["code"] != "forbidden" {
			t.Errorf("expected forbidden code, got %s", rec.Body.String())
		}
		if svc.callCount("InvokeTool") != svcBefore {
			t.Errorf("InvokeTool must NOT be called for non-loopback %s", remote)
		}
	}

	// Malformed JSON -> 400
	req := httptest.NewRequest(http.MethodPost, "/sdag-tools/dag_dispatch", strings.NewReader(`{bad`))
	req.RemoteAddr = "127.0.0.1:5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || decodeBodyMap(t, rec.Body.Bytes())["code"] != "invalid_json" {
		t.Errorf("expected 400 invalid_json got %d %s", rec.Code, rec.Body.String())
	}

	// Non-POST -> 405
	req = httptest.NewRequest(http.MethodGet, "/sdag-tools/dag_read_state", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405 got %d", rec.Code)
	}
}

func TestAPIToolsRoute(t *testing.T) {
	svc := &mockService{}
	h := NewHTTPHandler(svc)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sdag/tools/dag_read_state",
		strings.NewReader(`{"_auth":{"runId":"r1","runToken":"t"},"includeOutputs":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d", rec.Code)
	}
	m := decodeBodyMap(t, rec.Body.Bytes())
	if m["ok"] != true || m["tool"] != ToolReadState {
		t.Errorf("expected direct top-level tool result, got %v", m)
	}
	c, _ := svc.lastCall("InvokeTool")
	if c.args[0] != ToolReadState {
		t.Errorf("wrong tool name %v", c.args[0])
	}
}

func TestPanicRecovery(t *testing.T) {
	svc := &mockService{
		validateFn: func(ctx context.Context, req ValidateRequest) (*ValidateResponse, error) {
			panic("kaboom")
		},
	}
	rec := httptest.NewRecorder()
	NewHTTPHandler(svc).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sdag/validate", strings.NewReader(`{"spec":{}}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on panic got %d", rec.Code)
	}
	if decodeBodyMap(t, rec.Body.Bytes())["code"] != "internal_error" {
		t.Errorf("expected internal_error code got %s", rec.Body.String())
	}
}

func TestStreamSSE(t *testing.T) {
	var ver int64
	svc := &mockService{
		getRunFn: func(ctx context.Context, runID string) (*DagRunState, error) {
			v := ver
			ver++
			return sampleRunState(runID, v), nil
		},
	}
	inner := NewHTTPHandler(svc)
	streamDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/stream") {
			defer close(streamDone)
		}
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/sdag/runs/run-sse/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stream request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("expected text/event-stream got %s", ct)
	}

	reader := bufio.NewReader(resp.Body)
	var lines []string
	gotRetry := false
	gotSnapshot := 0
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && gotSnapshot < 2 {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading stream failed after lines %v: %v", lines, err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		lines = append(lines, line)
		if line == "retry: 2000" {
			gotRetry = true
		}
		if strings.HasPrefix(line, "data: ") {
			payload := strings.TrimPrefix(line, "data: ")
			var st map[string]any
			if err := json.Unmarshal([]byte(payload), &st); err != nil {
				t.Fatalf("invalid snapshot data JSON %q: %v", payload, err)
			}
			if _, ok := st["version"]; !ok {
				t.Errorf("snapshot missing version: %v", st)
			}
		}
		if line == "event: snapshot" {
			gotSnapshot++
		}
	}
	if !gotRetry || gotSnapshot < 2 {
		t.Fatalf("expected retry line and >=2 snapshots, got retry=%v snapshots=%d lines=%v", gotRetry, gotSnapshot, lines)
	}

	// Cancel client connection -> server handler must exit cleanly (no leak/hang).
	cancel()
	select {
	case <-streamDone:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE handler did not exit after client disconnect")
	}
}

func TestStreamRunNotFoundReturns404(t *testing.T) {
	svc := &mockService{getRunFn: func(ctx context.Context, runID string) (*DagRunState, error) {
		return nil, NewError(404, "run_not_found", "missing")
	}}
	rec := httptest.NewRecorder()
	NewHTTPHandler(svc).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sdag/runs/nope/stream", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 got %d", rec.Code)
	}
}

func TestRunIDSpecialEscapesNoPanic(t *testing.T) {
	svc := &mockService{}
	h := NewHTTPHandler(svc)
	for _, p := range []string{
		"/api/sdag",
		"/api/sdag/",
		"/api/sdag/runs//pause",
		"/api/sdag/runs/r1/nodes/n1/retry/extra",
		fmt.Sprintf("/api/sdag/runs/%s/decisions/d1/answer", strings.Repeat("x", 200)),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, bytes.NewReader(nil)))
		if rec.Code == http.StatusInternalServerError {
			t.Errorf("unexpected 500 for path %s: %s", p, rec.Body.String())
		}
	}
}
