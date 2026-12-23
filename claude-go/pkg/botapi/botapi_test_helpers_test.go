package botapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botmetrics"
	"github.com/anthropic/claude-go/pkg/botstore"
)

const testSecret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type fakeRuntime struct {
	mu sync.Mutex

	dispatchCalls int
	dispatchReqs  []botcontract.DispatchRequest
	dispatchErr   error

	nudgeCalls int
	nudgeRc    botcontract.ChatReceipt
	nudgeErr   error

	resumeCalls int
	resumedIDs  []string
	resumeDelay time.Duration

	turnCalls    int
	turnReply    string
	turnItems    []botcontract.BotItem
	turnReceipts []botcontract.ChatReceipt
	turnErr      error
}

func (f *fakeRuntime) Dispatch(ctx context.Context, userID string, req botcontract.DispatchRequest) (*botcontract.Run, botcontract.Subject, error) {
	f.mu.Lock()
	f.dispatchCalls++
	f.dispatchReqs = append(f.dispatchReqs, req)
	err := f.dispatchErr
	f.mu.Unlock()
	if err != nil {
		return nil, botcontract.Subject{}, err
	}
	sub := botcontract.Subject{Key: "sub_" + req.Species + "_1", Kind: "bot", Species: req.Species, Name: speciesLabelCN(req.Species), State: "running"}
	return &botcontract.Run{ID: "run_" + strconv.Itoa(f.dispatchCalls), SubjectKey: sub.Key, State: "running"}, sub, nil
}

func (f *fakeRuntime) SteerOrSupplement(ctx context.Context, userID, subjectKey, text, mode string) (botcontract.ChatReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nudgeCalls++
	rc := f.nudgeRc
	if rc.Disposition == "" {
		rc.Disposition = botcontract.DispSupplementQueued
	}
	rc.SubjectKey = subjectKey
	return rc, f.nudgeErr
}

func (f *fakeRuntime) ResumeForItem(ctx context.Context, userID, itemID string) (*botcontract.Run, error) {
	if f.resumeDelay > 0 {
		time.Sleep(f.resumeDelay)
	}
	f.mu.Lock()
	f.resumeCalls++
	f.resumedIDs = append(f.resumedIDs, itemID)
	f.mu.Unlock()
	return &botcontract.Run{ID: "run_resume"}, nil
}

func (f *fakeRuntime) RunSuperBotTurn(ctx context.Context, userID, userText string, contextKeys []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
	f.mu.Lock()
	f.turnCalls++
	reply, items, rc, err := f.turnReply, f.turnItems, f.turnReceipts, f.turnErr
	f.mu.Unlock()
	return reply, items, rc, err
}

func (f *fakeRuntime) counts() (int, int, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dispatchCalls, f.nudgeCalls, f.resumeCalls, f.turnCalls
}

type fakeOrch struct {
	detail *botcontract.SubjectDetail
	err    error
}

func (f *fakeOrch) ObserveAll(ctx context.Context, userID string) []botcontract.SubjectObservation {
	return nil
}

func (f *fakeOrch) Detail(ctx context.Context, userID, subjectKey string) (*botcontract.SubjectDetail, error) {
	if f.detail != nil {
		return f.detail, nil
	}
	return nil, botcontract.ErrNotFound
}

type fakeProjector struct {
	mu    sync.Mutex
	calls int
	users []string
}

func (f *fakeProjector) Project(ctx context.Context, userID string) ([]botcontract.Subject, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.users = append(f.users, userID)
	return nil, nil
}

var (
	_ RuntimePort   = (*fakeRuntime)(nil)
	_ OrchPort      = (*fakeOrch)(nil)
	_ ProjectorPort = (*fakeProjector)(nil)
)

type testEnv struct {
	srv *Server
	st  *botstore.Store
	rt  *fakeRuntime
	prj *fakeProjector
}

func newTestEnv(t *testing.T, mutate func(*Deps)) *testEnv {
	t.Helper()
	dir := t.TempDir()
	st, err := botstore.Open(filepath.Join(dir, "bot.db"))
	if err != nil {
		t.Fatalf("botstore.Open: %v", err)
	}
	rt := &fakeRuntime{}
	prj := &fakeProjector{}
	d := Deps{
		Store:     st,
		Runtime:   rt,
		Projector: prj,
		Metrics:   botmetrics.New(nil),
		Secret:    testSecret,
	}
	if mutate != nil {
		mutate(&d)
	}
	srv, err := New(d)
	if err != nil {
		st.Close()
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		_ = srv.Close()
		_ = st.Close()
	})
	return &testEnv{srv: srv, st: st, rt: rt, prj: prj}
}

// signRequest 用指定 secret/ts/nonce 对 method+requestURI+userID+ts+nonce+bodySHA 签名构造请求。
func signRequest(t *testing.T, srv *Server, secret, method, target, userID string, body []byte, tsStr, nonce string) *http.Request {
	t.Helper()
	if tsStr == "" {
		tsStr = strconv.FormatInt(srv.now().Unix(), 10)
	}
	if nonce == "" {
		nonce = newID("nonce")
	}
	canonical := canonicalHMACString(method, target, userID, tsStr, nonce, computeBodySHA256Hex(body))
	sig := computeHMACSignatureHex([]byte(secret), canonical)
	var bodyReader *bytes.Reader
	if body == nil {
		bodyReader = bytes.NewReader(nil)
	} else {
		bodyReader = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, target, bodyReader)
	req.Header.Set("X-Bot-User", userID)
	req.Header.Set("X-Bot-Ts", tsStr)
	req.Header.Set("X-Bot-Nonce", nonce)
	req.Header.Set("X-Bot-Signature", sig)
	return req
}

func doSigned(t *testing.T, srv *Server, method, target, userID string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		if b, ok := body.([]byte); ok {
			raw = b
		} else {
			var err error
			raw, err = json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
		}
	}
	req := signRequest(t, srv, testSecret, method, target, userID, raw, "", "")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func decodeResp[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response (%d) %s: %v", rec.Code, rec.Body.String(), err)
	}
	return out
}

func createTestItem(t *testing.T, st *botstore.Store, uid string, it botcontract.BotItem) botcontract.BotItem {
	t.Helper()
	if it.Kind == "" {
		it.Kind = "decision"
	}
	if it.Tier == "" {
		it.Tier = "P1"
	}
	created, _, err := st.CreateItem(context.Background(), uid, &it)
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	return *created
}

func seedSubject(t *testing.T, st *botstore.Store, uid, key, name, species, role string) {
	t.Helper()
	sub := botcontract.Subject{
		Key:        key,
		Kind:       "bot",
		Species:    species,
		Name:       name,
		Role:       role,
		Steer:      true,
		Supplement: true,
	}
	if err := st.UpsertSubjectSpec(context.Background(), uid, sub); err != nil {
		t.Fatalf("UpsertSubjectSpec: %v", err)
	}
}

func assertCodeError(err error, want error) bool {
	return errors.Is(err, want)
}
