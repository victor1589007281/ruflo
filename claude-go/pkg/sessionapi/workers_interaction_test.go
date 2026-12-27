package sessionapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type workersTestHost struct {
	*fakeHost

	mu            sync.Mutex
	submitted     []WorkerIncoming
	permAllow     bool
	permMessage   string
	permInput     string
	permAlways    bool
	permID        string
	permCalls     int
	questionID    string
	questionAns   string
	questionCan   bool
	questionMsg   string
	questionCalls int
	permErr       error
	questionErr   error
	recovery      *WorkerRecovery
	latestSeq     int
	dismissed     int
}

func newWorkersTestHost() *workersTestHost {
	return &workersTestHost{fakeHost: newFakeHost()}
}

func (h *workersTestHost) SubmitWorkerMessage(_ *http.Request, _ string, msg WorkerIncoming) (*WorkerSubmission, error) {
	h.mu.Lock()
	h.submitted = append(h.submitted, msg)
	n := len(h.submitted)
	h.mu.Unlock()
	id := msg.ID
	if id == "" {
		id = "msg-http"
	}
	return &WorkerSubmission{MessageID: id, WorkerID: "w1", Mode: "new_worker", State: "inbox", SessionSeq: n}, nil
}

func (h *workersTestHost) ListWorkers(sessionID string) ([]WorkerInfo, error) {
	return []WorkerInfo{{
		WorkerID: "w1", SessionID: sessionID, State: "waiting_user", Turns: 1,
		PendingCount: 1,
		Pending: []WorkerInteraction{{
			ID: "p1", Kind: "permission", ToolName: "Bash",
		}},
	}}, nil
}

func (h *workersTestHost) GetWorker(sessionID, workerID string) (*WorkerInfo, error) {
	ws, _ := h.ListWorkers(sessionID)
	for i := range ws {
		if ws[i].WorkerID == workerID {
			return &ws[i], nil
		}
	}
	return nil, errors.New("not found")
}

func (h *workersTestHost) CancelWorker(string, string) error { return nil }
func (h *workersTestHost) IntegrateWorker(string, string, bool) (map[string]any, error) {
	return nil, nil
}
func (h *workersTestHost) WorkerWorktree(string, string) (*WorktreeView, error) { return nil, nil }
func (h *workersTestHost) CancelWorkerMessage(string, string) error             { return nil }
func (h *workersTestHost) ReassignWorkerMessage(string, string, string) error   { return nil }
func (h *workersTestHost) WorkerStreamSnapshot(string, int) ([]WorkerEvent, int, chan struct{}, bool, []WorkerInfo) {
	return nil, 0, nil, false, nil
}
func (h *workersTestHost) WorkerStreamExists(string) bool         { return false }
func (h *workersTestHost) WorkersSnapshot() any                   { return nil }
func (h *workersTestHost) SlotsSnapshot() any                     { return nil }
func (h *workersTestHost) ApplySlots(map[string]any) (any, error) { return nil, nil }
func (h *workersTestHost) WorktreesSnapshot() any                 { return nil }

func (h *workersTestHost) ResolveWorkerPermission(_ string, id string, allow bool, message string, updatedInput json.RawMessage, always bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.permCalls++
	if h.permErr != nil {
		return h.permErr
	}
	h.permID, h.permAllow, h.permMessage, h.permInput, h.permAlways = id, allow, message, string(updatedInput), always
	return nil
}

func (h *workersTestHost) ResolveWorkerQuestion(_ string, id string, answers json.RawMessage, cancelled bool, message string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.questionCalls++
	if h.questionErr != nil {
		return h.questionErr
	}
	h.questionID, h.questionAns, h.questionCan, h.questionMsg = id, string(answers), cancelled, message
	return nil
}

func (h *workersTestHost) WorkerRecovery(string) (*WorkerRecovery, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.recovery == nil {
		return nil, nil
	}
	cp := *h.recovery
	return &cp, nil
}

func (h *workersTestHost) DismissWorkerRecovery(string) error {
	h.mu.Lock()
	h.dismissed++
	h.recovery = nil
	h.mu.Unlock()
	return nil
}

func (h *workersTestHost) WorkerLatestSeq(string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.latestSeq
}

func TestBunnyExecutorFailClosedHTTP(t *testing.T) {
	h := newWorkersTestHost()
	t.Cleanup(h.release)
	ts, _ := newTestServer(t, h)

	for _, body := range []string{
		`{"id":"bunny-cli","executionTrack":"bunny","executor":"claude-cli"}`,
		`{"id":"bunny-cli2","executionTrack":"bunny","executor":" claude-cli-detached "}`,
		`{"id":"bunny-cli3","executionTrack":"BUNNY","executor":"CLAUDE-CLI"}`,
	} {
		code, resp := post(t, ts.URL+"/api/sessions", body)
		if code != http.StatusBadRequest {
			t.Fatalf("bunny + claude-cli 应 400, got %d: %v", code, resp)
		}
		if msg, _ := resp["error"].(string); !strings.Contains(msg, "仅支持 native") && !strings.Contains(msg, "只支持 native") {
			t.Fatalf("错误文案应说明仅支持 native: %v", resp)
		}
	}
	// bunny + native（显式或省略）正常创建。
	for _, body := range []string{
		`{"id":"bunny-native","executionTrack":"bunny","executor":"native"}`,
		`{"id":"bunny-empty","executionTrack":"bunny"}`,
		`{"id":"rc-cli","executionTrack":"rc","executor":"claude-cli"}`,
	} {
		code, resp := post(t, ts.URL+"/api/sessions", body)
		if code != http.StatusCreated {
			t.Fatalf("应允许创建 %s, got %d: %v", body, code, resp)
		}
	}
}

func TestWorkerMessageAttachmentOnlyValidationHTTP(t *testing.T) {
	h := newWorkersTestHost()
	t.Cleanup(h.release)
	ts, _ := newTestServer(t, h)
	url := ts.URL + "/api/sessions/s-att/workers/messages"

	for _, body := range []string{
		`{"text":""}`,
		`{"text":"   ","attachments":[]}`,
		`{"text":"  ","attachments":null}`,
	} {
		code, resp := post(t, url, body)
		if code != http.StatusBadRequest {
			t.Fatalf("空文本且无附件应 400: body=%s got %d %v", body, code, resp)
		}
	}

	code, resp := post(t, url, `{"messageId":"m-att","text":"","attachments":[{"type":"image","name":"a.png","mimeType":"image/png","url":"data:image/png;base64,AAAA"},{"type":"text","name":"n.txt","mimeType":"text/plain","text":"hello"}]}`)
	if code != http.StatusAccepted {
		t.Fatalf("仅附件应 202: %d %v", code, resp)
	}
	h.mu.Lock()
	if len(h.submitted) != 1 || h.submitted[0].Text != "" || len(h.submitted[0].Attachments) != 2 {
		h.mu.Unlock()
		t.Fatalf("附件未原样传入 host: %+v", h.submitted)
	}
	got := h.submitted[0].Attachments
	h.mu.Unlock()
	if got[0].Type != "image" || got[0].URL != "data:image/png;base64,AAAA" || got[1].Text != "hello" {
		t.Fatalf("附件字段不符: %+v", got)
	}
}

func TestWorkerInteractionsHTTP(t *testing.T) {
	h := newWorkersTestHost()
	t.Cleanup(h.release)
	ts, _ := newTestServer(t, h)
	permURL := ts.URL + "/api/sessions/s-1/workers/interactions/permission"
	qURL := ts.URL + "/api/sessions/s-1/workers/interactions/question"

	// 非法 JSON / 缺 id → 400。
	if code, _ := post(t, permURL, `{"id":"p1","allow":true,"updatedInput":`); code != http.StatusBadRequest {
		t.Fatalf("非法 JSON 应 400, got %d", code)
	}
	if code, _ := post(t, permURL, `{"allow":true}`); code != http.StatusBadRequest {
		t.Fatalf("缺 id 应 400, got %d", code)
	}
	// camelCase updatedInput 优先，always/allow/message 透传。
	code, resp := post(t, permURL, `{"id":"p1","allow":true,"message":"批准了","updatedInput":{"command":"pwd"},"updated_input":{"command":"OTHER"},"always":true}`)
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("权限决议应 200: %d %v", code, resp)
	}
	h.mu.Lock()
	if h.permID != "p1" || !h.permAllow || h.permMessage != "批准了" || !h.permAlways || h.permInput != `{"command":"pwd"}` {
		h.mu.Unlock()
		t.Fatalf("权限决议透传不符: id=%s allow=%v msg=%s always=%v input=%s", h.permID, h.permAllow, h.permMessage, h.permAlways, h.permInput)
	}
	h.mu.Unlock()
	// 仅 snake_case updated_input 兼容。
	code, _ = post(t, permURL, `{"id":"p2","allow":false,"updated_input":{"command":"snake"}}`)
	if code != http.StatusOK {
		t.Fatalf("snake_case updated_input 应接受: %d", code)
	}
	h.mu.Lock()
	if h.permID != "p2" || h.permAllow || h.permInput != `{"command":"snake"}` {
		h.mu.Unlock()
		t.Fatalf("snake updated_input 透传不符: %+v", h)
	}
	h.mu.Unlock()
	// 错误映射：NotPending→409，InvalidInput→400。
	h.mu.Lock()
	h.permErr = ErrWorkerInteractionNotPending
	h.mu.Unlock()
	if code, _ := post(t, permURL, `{"id":"p3","allow":true}`); code != http.StatusConflict {
		t.Fatalf("NotPending 应 409, got %d", code)
	}
	h.mu.Lock()
	h.permErr = ErrWorkerInteractionInvalidInput
	h.mu.Unlock()
	if code, _ := post(t, permURL, `{"id":"p3","allow":true}`); code != http.StatusBadRequest {
		t.Fatalf("InvalidInput 应 400, got %d", code)
	}
	h.mu.Lock()
	h.permErr = nil
	h.mu.Unlock()

	// 提问决议透传 answers/cancelled/message；缺 id → 400。
	if code, _ := post(t, qURL, `{"answers":[]}`); code != http.StatusBadRequest {
		t.Fatalf("question 缺 id 应 400, got %d", code)
	}
	code, resp = post(t, qURL, `{"id":"q1","answers":{"answers":[{"question":"pick","selected":["A"]}]},"cancelled":false,"message":"done"}`)
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("提问决议应 200: %d %v", code, resp)
	}
	h.mu.Lock()
	if h.questionID != "q1" || !strings.Contains(h.questionAns, `"selected":["A"]`) || h.questionCan || h.questionMsg != "done" {
		h.mu.Unlock()
		t.Fatalf("提问决议透传不符: id=%s ans=%s cancelled=%v msg=%s", h.questionID, h.questionAns, h.questionCan, h.questionMsg)
	}
	h.mu.Unlock()
	h.mu.Lock()
	h.questionErr = ErrWorkerInteractionNotPending
	h.mu.Unlock()
	if code, _ := post(t, qURL, `{"id":"q2","cancelled":true}`); code != http.StatusConflict {
		t.Fatalf("question NotPending 应 409, got %d", code)
	}
}

func TestWorkersListRecoveryAndDismissHTTP(t *testing.T) {
	h := newWorkersTestHost()
	h.latestSeq = 42
	h.recovery = &WorkerRecovery{
		Interrupted:  true,
		Reason:       "进程重启",
		LastUserText: "原任务",
		Inflight:     []string{"m1"},
		Turns:        []WorkerRecoveredTurn{{MessageID: "m1", WorkerID: "w1", Text: "原任务"}},
	}
	t.Cleanup(h.release)
	ts, _ := newTestServer(t, h)

	code, body := get(t, ts.URL+"/api/sessions/s-1/workers")
	if code != http.StatusOK {
		t.Fatalf("GET workers 应 200: %d %v", code, body)
	}
	if body["latestSeq"] != float64(42) {
		t.Fatalf("latestSeq 不符: %v", body)
	}
	rec, _ := body["recovery"].(map[string]any)
	if rec == nil || rec["interrupted"] != true {
		t.Fatalf("recovery 未返回: %v", body)
	}
	turns, _ := rec["turns"].([]any)
	if len(turns) != 1 {
		t.Fatalf("recovery.turns 不符: %v", rec)
	}
	workers, _ := body["workers"].([]any)
	if len(workers) != 1 {
		t.Fatalf("workers 清单不符: %v", body)
	}

	code, body = post(t, ts.URL+"/api/sessions/s-1/workers/recovery/dismiss", `{}`)
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("dismiss 应 200 ok: %d %v", code, body)
	}
	h.mu.Lock()
	if h.dismissed != 1 {
		h.mu.Unlock()
		t.Fatalf("dismiss 未调用 host: %d", h.dismissed)
	}
	h.mu.Unlock()
	_, body = get(t, ts.URL+"/api/sessions/s-1/workers")
	if _, exists := body["recovery"]; exists {
		t.Fatalf("dismiss 后不应再返回 recovery: %v", body)
	}
}
