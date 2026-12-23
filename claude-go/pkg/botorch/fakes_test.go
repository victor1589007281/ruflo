package botorch

import (
	"context"
	"sync"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// fakeHost 实现 sessionapi.Host（10 个必需方法），纯内存、绝不联网。
type fakeHost struct {
	mu     sync.Mutex
	specs  map[string]sessionapi.Spec
	order  []string
	busy   map[string]bool
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		specs: make(map[string]sessionapi.Spec),
		busy:  make(map[string]bool),
	}
}

func (h *fakeHost) addSpec(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.specs[id]; !ok {
		h.order = append(h.order, id)
	}
	h.specs[id] = sessionapi.Spec{ID: id, Name: "spec-" + id}
}

func (h *fakeHost) Ensure(spec sessionapi.Spec) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.specs[spec.ID]; !ok {
		h.order = append(h.order, spec.ID)
	}
	h.specs[spec.ID] = spec
	return nil
}

func (h *fakeHost) CreateIfAbsent(spec sessionapi.Spec, expectedHash string) error {
	return h.Ensure(spec)
}

func (h *fakeHost) List() []sessionapi.Spec {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]sessionapi.Spec, 0, len(h.order))
	for _, id := range h.order {
		if s, ok := h.specs[id]; ok {
			out = append(out, s)
		}
	}
	return out
}

func (h *fakeHost) Get(id string) (sessionapi.Spec, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.specs[id]
	if !ok {
		return sessionapi.Spec{}, botcontract.ErrNotFound
	}
	return s, nil
}

func (h *fakeHost) Delete(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.specs, id)
	return nil
}

func (h *fakeHost) Clear(id string) error { return nil }

func (h *fakeHost) Busy(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.busy[id]
}

func (h *fakeHost) setBusy(id string, b bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.busy[id] = b
}

func (h *fakeHost) Reserve(id string) (string, error) { return "host_run_1", nil }

func (h *fakeHost) Run(ctx context.Context, id, text string) (string, error) {
	return "ok", nil
}

func (h *fakeHost) Tokens(runID string) (*sessionapi.Usage, error) { return nil, nil }

// fakeExec 实现 sessionapi.SessionExecutor，可配置 Inject 返回与 ReservedRunID。
type fakeExec struct {
	mu          sync.Mutex
	injectOK    bool
	injectErr   error
	reserved    map[string]string
	injectCalls []string
}

func (e *fakeExec) Get(ctx context.Context, id string) (sessionapi.Spec, error) {
	return sessionapi.Spec{ID: id}, nil
}
func (e *fakeExec) Ensure(ctx context.Context, spec sessionapi.Spec) error { return nil }
func (e *fakeExec) CreateIfAbsent(ctx context.Context, spec sessionapi.Spec, expectedHash string) error {
	return nil
}
func (e *fakeExec) Reserve(ctx context.Context, id string) (string, error) {
	return "host_run_" + id, nil
}
func (e *fakeExec) Run(ctx context.Context, runID, id, text string, obs sessionapi.RunObserver) (string, error) {
	return "done", nil
}
func (e *fakeExec) Tokens(ctx context.Context, runID string) (*sessionapi.Usage, error) {
	return nil, nil
}
func (e *fakeExec) Inject(ctx context.Context, runID, text string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.injectCalls = append(e.injectCalls, runID+":"+text)
	return e.injectOK, e.injectErr
}
func (e *fakeExec) Release(ctx context.Context, id, runID string) error { return nil }
func (e *fakeExec) ReservedRunID(id string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.reserved == nil {
		return ""
	}
	return e.reserved[id]
}

// fakeRuntime 实现 RuntimePort，记录调用。
type fakeRuntime struct {
	mu              sync.Mutex
	dispatchCalls   int
	steerCalls      int
	lastUserID      string
	lastSubjectKey  string
	lastText        string
	lastMode        string
	receipt         botcontract.ChatReceipt
}

func (r *fakeRuntime) Dispatch(ctx context.Context, userID string, req botcontract.DispatchRequest) (*botcontract.Run, botcontract.Subject, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dispatchCalls++
	return &botcontract.Run{ID: "r1"}, botcontract.Subject{Key: "s1"}, nil
}

func (r *fakeRuntime) SteerOrSupplement(ctx context.Context, userID, subjectKey, text, mode string) (botcontract.ChatReceipt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steerCalls++
	r.lastUserID = userID
	r.lastSubjectKey = subjectKey
	r.lastText = text
	r.lastMode = mode
	if r.receipt.ID != "" {
		return r.receipt, nil
	}
	return botcontract.ChatReceipt{
		ID:          "rc_fake",
		Action:      "nudge",
		Disposition: botcontract.DispSupplementQueued,
		Message:     "已排队，下一轮生效",
		SubjectKey:  subjectKey,
	}, nil
}
