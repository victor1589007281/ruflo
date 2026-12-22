package remotecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// WP4 共享测试假件：wp4FakeStore / wp4FakeBus / wp4Clock（纯内存，不调用 WP2 构造函数）
// ---------------------------------------------------------------------------

type wp4FakeStore struct {
	mu         sync.Mutex
	state      *PersistedState
	dir        string
	sessionID  string
	token      string
	runnerMeta *RunnerMeta
	ndjson     []Frame
	updateErr  error
	saveErr    error
	updates    int
}

func newWP4FakeStore(sessionID string) *wp4FakeStore {
	return &wp4FakeStore{
		state:     DefaultPersistedState(sessionID),
		dir:       filepath.Join("/tmp", "wp4-fake-store", sessionID),
		sessionID: sessionID,
		token:     "wp4-test-bridge-token",
	}
}

func (s *wp4FakeStore) Load() (*PersistedState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ClonePersistedState(s.state), nil
}

func (s *wp4FakeStore) Save(st *PersistedState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveErr != nil {
		return s.saveErr
	}
	s.state = ClonePersistedState(st)
	return nil
}

func (s *wp4FakeStore) Update(fn func(*PersistedState)) (*PersistedState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.updateErr != nil {
		return nil, s.updateErr
	}
	fn(s.state)
	s.updates++
	return ClonePersistedState(s.state), nil
}

func (s *wp4FakeStore) AppendNDJSON(f Frame) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ndjson = append(s.ndjson, f)
	return nil
}

func (s *wp4FakeStore) ReadNDJSONTail(maxBytes int64) ([]Frame, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Frame(nil), s.ndjson...), 0, nil
}

func (s *wp4FakeStore) TruncateNDJSONIfNeeded(maxBytes int64, keepSeq uint64) (bool, error) {
	return false, nil
}

func (s *wp4FakeStore) Dir() string       { return s.dir }
func (s *wp4FakeStore) SessionID() string { return s.sessionID }
func (s *wp4FakeStore) BridgeToken() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token, nil
}
func (s *wp4FakeStore) RunnerMeta() (*RunnerMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runnerMeta == nil {
		return nil, nil
	}
	cp := *s.runnerMeta
	return &cp, nil
}
func (s *wp4FakeStore) SaveRunnerMeta(m *RunnerMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *m
	s.runnerMeta = &cp
	return nil
}
func (s *wp4FakeStore) DeleteRunnerMeta() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runnerMeta = nil
	return nil
}
func (s *wp4FakeStore) LockPath() string { return filepath.Join(s.dir, s.sessionID+".lock") }
func (s *wp4FakeStore) BridgeTokenPath() string {
	return filepath.Join(s.dir, s.sessionID+".bridge.token")
}
func (s *wp4FakeStore) StatePath() string { return filepath.Join(s.dir, s.sessionID+".state.json") }
func (s *wp4FakeStore) RunnerMetaPath() string {
	return filepath.Join(s.dir, s.sessionID+".runner.json")
}

func (s *wp4FakeStore) snapshot() *PersistedState {
	st, _ := s.Load()
	return st
}

type wp4PublishedFrame struct {
	Type   string
	Fields map[string]any
}

type wp4FakeBus struct {
	mu        sync.Mutex
	seq       uint64
	frames    []wp4PublishedFrame
	onPublish func(msgType string, fields map[string]any)
	closed    bool
}

func (b *wp4FakeBus) Publish(msgType string, fields map[string]any) (Frame, error) {
	// JSON 往返深拷贝，既验证可序列化又防止调用方后续改 map 影响断言。
	raw, err := json.Marshal(fields)
	if err != nil {
		return Frame{}, err
	}
	var cp map[string]any
	if err := json.Unmarshal(raw, &cp); err != nil {
		return Frame{}, err
	}
	b.mu.Lock()
	b.seq++
	f := NewMsgFrame(b.seq, msgType, cp, time.Now())
	b.frames = append(b.frames, wp4PublishedFrame{Type: msgType, Fields: cp})
	cb := b.onPublish
	b.mu.Unlock()

	if cb != nil {
		cb(msgType, cp)
	}
	return f, nil
}

func (b *wp4FakeBus) PublishSynthetic(msgType string, fields map[string]any) Frame {
	return NewSyntheticFrame(msgType, fields)
}

func (b *wp4FakeBus) Seq() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seq
}

func (b *wp4FakeBus) Subscribe(after *uint64, bufSize int) (<-chan Frame, func()) {
	return make(chan Frame, 16), func() {}
}

func (b *wp4FakeBus) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	return nil
}

func (b *wp4FakeBus) countType(msgType string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, f := range b.frames {
		if f.Type == msgType {
			n++
		}
	}
	return n
}

func (b *wp4FakeBus) framesOf(msgType string) []wp4PublishedFrame {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []wp4PublishedFrame
	for _, f := range b.frames {
		if f.Type == msgType {
			out = append(out, f)
		}
	}
	return out
}

type wp4Clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *wp4Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *wp4Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func wp4WaitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("condition not met within %s", timeout)
	}
}

func wp4NewBroker(t *testing.T, sid string, mutate func(*BrokerDeps)) (*PendingBroker, *wp4FakeStore, *wp4FakeBus) {
	t.Helper()
	st := newWP4FakeStore(sid)
	bus := &wp4FakeBus{}
	deps := BrokerDeps{
		SessionID: sid,
		Store:     st,
		Bus:       bus,
	}
	if mutate != nil {
		mutate(&deps)
	}
	b, err := NewBroker(sid, deps)
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	pb := b.(*PendingBroker)
	t.Cleanup(pb.Close)
	return pb, st, bus
}

// ---------------------------------------------------------------------------
// 1. 并发 RequestID 配对 + 同 RequestID 重连幂等
// ---------------------------------------------------------------------------

type wp4BridgeResult struct {
	v   BridgeVerdict
	err error
}

func TestWP4BrokerRequestIDPairingConcurrent(t *testing.T) {
	b, st, bus := wp4NewBroker(t, "sess-pair", nil)

	const N = 100
	results := make([]chan wp4BridgeResult, N)
	for i := 0; i < N; i++ {
		results[i] = make(chan wp4BridgeResult, 1)
	}
	for i := 0; i < N; i++ {
		go func(i int) {
			v, err := b.BridgeApprove(context.Background(), ApprovalRequest{
				RequestID: fmt.Sprintf("req-%d", i),
				ToolUseID: fmt.Sprintf("tu-%d", i),
				ToolName:  "Bash",
				Input:     json.RawMessage(fmt.Sprintf(`{"command":"cmd-%d"}`, i)),
			}, 10*time.Second)
			results[i] <- wp4BridgeResult{v: v, err: err}
		}(i)
	}

	wp4WaitFor(t, 5*time.Second, func() bool { return bus.countType(MsgPermissionRequest) == N })

	perm, _ := b.Pending()
	if len(perm) != N {
		t.Fatalf("want %d pending, got %d", N, len(perm))
	}

	order := rand.New(rand.NewSource(42)).Perm(N)
	for _, idx := range order {
		id := fmt.Sprintf("req-%d", idx)
		if idx%2 == 0 {
			ui := json.RawMessage(fmt.Sprintf(`{"command":"approved-%d"}`, idx))
			if err := b.ResolvePermission(id, true, "", ui, false); err != nil {
				t.Fatalf("ResolvePermission(%s): %v", id, err)
			}
		} else {
			if err := b.ResolvePermission(id, false, fmt.Sprintf("deny-msg-%d", idx), nil, false); err != nil {
				t.Fatalf("ResolvePermission(%s): %v", id, err)
			}
		}
	}

	for i := 0; i < N; i++ {
		select {
		case r := <-results[i]:
			if r.err != nil {
				t.Fatalf("req-%d err: %v", i, r.err)
			}
			if i%2 == 0 {
				wantInput := fmt.Sprintf(`"command":"approved-%d"`, i)
				if r.v.Behavior != "allow" || !strings.Contains(string(r.v.UpdatedInput), wantInput) {
					t.Fatalf("req-%d wrong allow verdict: %+v", i, r.v)
				}
			} else {
				wantMsg := fmt.Sprintf("deny-msg-%d", i)
				if r.v.Behavior != "deny" || r.v.Message != wantMsg {
					t.Fatalf("req-%d wrong deny verdict: %+v (want msg %q)", i, r.v, wantMsg)
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("req-%d timed out waiting for verdict", i)
		}
	}
	if bus.countType(MsgPermissionResolved) != N {
		t.Fatalf("want %d permission_resolved, got %d", N, bus.countType(MsgPermissionResolved))
	}
	if got := st.snapshot().Pending; len(got) != 0 {
		t.Fatalf("state.Pending not drained: %d", len(got))
	}

	// 同一 RequestID 10 个并发重连：只发 1 次 permission_request，10 个全部拿到同一裁决。
	beforeReq := bus.countType(MsgPermissionRequest)
	const M = 10
	dupResults := make([]chan wp4BridgeResult, M)
	for i := 0; i < M; i++ {
		dupResults[i] = make(chan wp4BridgeResult, 1)
		go func(i int) {
			v, err := b.BridgeApprove(context.Background(), ApprovalRequest{
				RequestID: "shared-req",
				ToolUseID: "tu-shared",
				ToolName:  "Write",
				Input:     json.RawMessage(`{"file_path":"/tmp/a"}`),
			}, 10*time.Second)
			dupResults[i] <- wp4BridgeResult{v: v, err: err}
		}(i)
	}
	wp4WaitFor(t, 2*time.Second, func() bool {
		p, _ := b.Pending()
		for _, it := range p {
			if it.ID == "shared-req" {
				return true
			}
		}
		return false
	})
	// 给潜在重复发卡一个暴露窗口，确认不会多发。
	time.Sleep(40 * time.Millisecond)
	if got := bus.countType(MsgPermissionRequest) - beforeReq; got != 1 {
		t.Fatalf("duplicate request broadcasts: want 1, got %d", got)
	}
	if err := b.ResolvePermission("shared-req", true, "", json.RawMessage(`{"file_path":"/tmp/b"}`), false); err != nil {
		t.Fatalf("resolve shared-req: %v", err)
	}
	for i := 0; i < M; i++ {
		select {
		case r := <-dupResults[i]:
			if r.err != nil || r.v.Behavior != "allow" || !strings.Contains(string(r.v.UpdatedInput), "/tmp/b") {
				t.Fatalf("dup waiter %d wrong result: %+v err=%v", i, r.v, r.err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("dup waiter %d timed out", i)
		}
	}
}

// ---------------------------------------------------------------------------
// 2. 超时基于首次 CreatedAt + slice retry + 假时钟 checkTimeout
// ---------------------------------------------------------------------------

func TestWP4BrokerTimeoutBasedOnFirstCreatedAtAndSliceRetry(t *testing.T) {
	const permTimeout = 420 * time.Millisecond
	const slice = 55 * time.Millisecond

	b, st, bus := wp4NewBroker(t, "sess-timeout", func(d *BrokerDeps) {
		d.PermTimeout = permTimeout
	})

	req := ApprovalRequest{
		RequestID: "timeout-req",
		ToolUseID: "tu-timeout",
		ToolName:  "Bash",
		Input:     json.RawMessage(`{"command":"sleep 10"}`),
	}

	t0 := time.Now()
	var firstCreated, firstExpires time.Time
	retries := 0
	var final BridgeVerdict
	for i := 0; i < 50; i++ {
		v, err := b.BridgeApprove(context.Background(), req, slice)
		if err != nil {
			t.Fatalf("BridgeApprove iter %d err: %v", i, err)
		}
		p, _ := b.Pending()
		if v.Retry || v.Behavior == "retry" {
			retries++
			if len(p) != 1 {
				t.Fatalf("expected pending during slice retry, got %d", len(p))
			}
			if i == 0 {
				firstCreated = p[0].CreatedAt
				firstExpires = p[0].ExpiresAt
			} else if !p[0].CreatedAt.Equal(firstCreated) || !p[0].ExpiresAt.Equal(firstExpires) {
				t.Fatalf("CreatedAt/ExpiresAt shifted on slice retry: %v/%v vs %v/%v",
					p[0].CreatedAt, p[0].ExpiresAt, firstCreated, firstExpires)
			}
			if !firstExpires.Equal(firstCreated.Add(permTimeout)) {
				t.Fatalf("ExpiresAt != CreatedAt+PermTimeout: %v vs %v", firstExpires, firstCreated.Add(permTimeout))
			}
			continue
		}
		final = v
		break
	}
	elapsed := time.Since(t0)
	if final.Behavior != "deny" || !final.Timeout || final.Retry {
		t.Fatalf("expected final timeout deny verdict, got %+v (retries=%d)", final, retries)
	}
	if retries < 2 {
		t.Fatalf("expected multiple slice retries before timeout, got %d", retries)
	}
	if elapsed < permTimeout-40*time.Millisecond || elapsed > permTimeout+2*time.Second {
		t.Fatalf("timeout elapsed %s outside expected window around %s", elapsed, permTimeout)
	}
	if len(st.snapshot().Pending) != 0 {
		t.Fatalf("expired item not removed from state.Pending")
	}
	resolved := bus.framesOf(MsgPermissionResolved)
	if len(resolved) == 0 {
		t.Fatalf("no permission_resolved published on timeout")
	}
	last := resolved[len(resolved)-1]
	if last.Fields["timeout"] != true || last.Fields["allow"] != false {
		t.Fatalf("permission_resolved missing timeout:true or allow:false: %+v", last.Fields)
	}

	// 假时钟 + checkTimeout：证明分片重试绝不重置超时基准。
	clock := &wp4Clock{now: time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)}
	b2, _, _ := wp4NewBroker(t, "sess-fakeclock", func(d *BrokerDeps) {
		d.PermTimeout = 15 * time.Minute
		d.Now = clock.Now
	})
	resCh := make(chan wp4BridgeResult, 1)
	go func() {
		v, err := b2.BridgeApprove(context.Background(), ApprovalRequest{
			RequestID: "fc-1", ToolName: "Bash", Input: json.RawMessage(`{"command":"echo"}`),
		}, time.Hour)
		resCh <- wp4BridgeResult{v: v, err: err}
	}()
	wp4WaitFor(t, 2*time.Second, func() bool { p, _ := b2.Pending(); return len(p) == 1 })
	p, _ := b2.Pending()
	wantCreated := clock.Now()
	if !p[0].CreatedAt.Equal(wantCreated) || !p[0].ExpiresAt.Equal(wantCreated.Add(15*time.Minute)) {
		t.Fatalf("fake clock CreatedAt/ExpiresAt mismatch: %+v", p[0])
	}
	// 推进 14m59s：分片未到期且总超时未到，checkTimeout 不应触发。
	clock.Advance(15*time.Minute - time.Second)
	if n := b2.checkTimeout(clock.Now()); n != 0 {
		t.Fatalf("checkTimeout expired early: %d", n)
	}
	// 再推进 2s 越过首次 ExpiresAt：checkTimeout 立即收尾返回 timeout verdict。
	clock.Advance(2 * time.Second)
	if n := b2.checkTimeout(clock.Now()); n != 1 {
		t.Fatalf("checkTimeout after expiry: got %d want 1", n)
	}
	select {
	case r := <-resCh:
		if r.err != nil || !r.v.Timeout || r.v.Behavior != "deny" {
			t.Fatalf("unexpected fake-clock timeout result: %+v err=%v", r.v, r.err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("BridgeApprove not woken by checkTimeout expiry")
	}
	pAfter, _ := b2.Pending()
	if len(pAfter) != 0 {
		t.Fatalf("fake-clock pending not cleared")
	}

	// 决议先于 slice 到期：立即返回而不等 slice。
	tEarly := time.Now()
	go func() {
		time.Sleep(40 * time.Millisecond)
		_ = b.ResolvePermission("early-req", true, "", nil, false)
	}()
	vEarly, err := b.BridgeApprove(context.Background(), ApprovalRequest{
		RequestID: "early-req", ToolName: "Read", Input: json.RawMessage(`{"file_path":"/a"}`),
	}, 5*time.Second)
	if err != nil || vEarly.Behavior != "allow" {
		t.Fatalf("early resolve failed: %+v err=%v", vEarly, err)
	}
	if d := time.Since(tEarly); d > 1*time.Second {
		t.Fatalf("BridgeApprove waited past slice despite early resolve: %s", d)
	}
}

// ---------------------------------------------------------------------------
// 3. 近期已决议 verdict 缓存（重连不重复发卡）
// ---------------------------------------------------------------------------

func TestWP4BrokerBridgeCachesRecentVerdict(t *testing.T) {
	b, st, bus := wp4NewBroker(t, "sess-cache", nil)
	resCh := make(chan wp4BridgeResult, 1)
	go func() {
		v, err := b.BridgeApprove(context.Background(), ApprovalRequest{
			RequestID: "cached-1", ToolUseID: "tu-c1", ToolName: "Bash", Input: json.RawMessage(`{"command":"ls"}`),
		}, 5*time.Second)
		resCh <- wp4BridgeResult{v: v, err: err}
	}()
	wp4WaitFor(t, 2*time.Second, func() bool { return bus.countType(MsgPermissionRequest) == 1 })
	ui := json.RawMessage(`{"command":"ls -la"}`)
	if err := b.ResolvePermission("cached-1", true, "", ui, false); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	<-resCh

	t0 := time.Now()
	v, err := b.BridgeApprove(context.Background(), ApprovalRequest{
		RequestID: "cached-1", ToolUseID: "tu-c1", ToolName: "Bash", Input: json.RawMessage(`{"command":"ls"}`),
	}, 5*time.Second)
	if err != nil {
		t.Fatalf("reconnect BridgeApprove err: %v", err)
	}
	if time.Since(t0) > 50*time.Millisecond {
		t.Fatalf("cached BridgeApprove not immediate: %s", time.Since(t0))
	}
	if v.Behavior != "allow" || !strings.Contains(string(v.UpdatedInput), "ls -la") || v.Retry {
		t.Fatalf("cached verdict mismatch: %+v", v)
	}
	if bus.countType(MsgPermissionRequest) != 1 {
		t.Fatalf("reconnect after resolve broadcast permission_request again")
	}
	if len(st.snapshot().Pending) != 0 {
		t.Fatalf("reconnect after resolve created pending")
	}
}

// ---------------------------------------------------------------------------
// 4. ctx 取消快速返回且不泄漏 waiter/goroutine
// ---------------------------------------------------------------------------

func TestWP4BrokerContextCancelFastAndNoLeak(t *testing.T) {
	b, st, _ := wp4NewBroker(t, "sess-cancel", nil)

	ctx, cancel := context.WithCancel(context.Background())
	resCh := make(chan error, 1)
	go func() {
		_, err := b.BridgeApprove(ctx, ApprovalRequest{
			RequestID: "cancel-1", ToolName: "Bash", Input: json.RawMessage(`{"command":"echo"}`),
		}, 30*time.Second)
		resCh <- err
	}()
	wp4WaitFor(t, 2*time.Second, func() bool { p, _ := b.Pending(); return len(p) == 1 })
	tCancel := time.Now()
	cancel()
	select {
	case err := <-resCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
		if d := time.Since(tCancel); d > 100*time.Millisecond {
			t.Fatalf("BridgeApprove took %s (>100ms) after ctx cancel", d)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("BridgeApprove did not return within 100ms of ctx cancel")
	}
	// 客户端取消不是拒绝：pending 仍保留在内存和 Store。
	if p, _ := b.Pending(); len(p) != 1 || len(st.snapshot().Pending) != 1 {
		t.Fatalf("client ctx cancel wrongly removed pending")
	}

	// 100 次快速创建并立即取消，确保 entry.waiters 全部被清空。
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, cfn := context.WithCancel(context.Background())
			ch := make(chan struct{}, 1)
			go func() {
				cfn()
				ch <- struct{}{}
			}()
			<-ch
			_, _ = b.BridgeApprove(c, ApprovalRequest{
				RequestID: fmt.Sprintf("cancel-many-%d", i),
				ToolName:  "Bash",
			}, 50*time.Millisecond)
		}(i)
	}
	wg.Wait()
	wp4WaitFor(t, 2*time.Second, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, e := range b.active {
			if len(e.waiters) != 0 {
				return false
			}
		}
		return true
	})
}

// ---------------------------------------------------------------------------
// 5. 先持久化再广播 + always 规则原子持久化与短路
// ---------------------------------------------------------------------------

func TestWP4BrokerPersistBeforePublish(t *testing.T) {
	st := newWP4FakeStore("sess-order")
	bus := &wp4FakeBus{}

	var mu sync.Mutex
	var violations []string
	var lastAlwaysRule string

	bus.onPublish = func(msgType string, fields map[string]any) {
		id, _ := fields["id"].(string)
		snap := st.snapshot()
		mu.Lock()
		defer mu.Unlock()
		switch msgType {
		case MsgPermissionRequest:
			found := false
			for _, p := range snap.Pending {
				if p.ID == id {
					found = true
				}
			}
			if !found {
				violations = append(violations, "permission_request before Store persist id="+id)
			}
		case MsgPermissionResolved:
			for _, p := range snap.Pending {
				if p.ID == id {
					violations = append(violations, "permission_resolved while still in Store id="+id)
				}
			}
			if lastAlwaysRule != "" {
				foundRule := false
				for _, r := range snap.AllowRules {
					if r.ToolName == lastAlwaysRule {
						foundRule = true
					}
				}
				if !foundRule {
					violations = append(violations, "permission_resolved before AllowRule persisted")
				}
			}
		case MsgQuestionRequest:
			found := false
			for _, p := range snap.PendingQuestions {
				if p.ID == id {
					found = true
				}
			}
			if !found {
				violations = append(violations, "question_request before Store persist id="+id)
			}
		case MsgQuestionResolved:
			for _, p := range snap.PendingQuestions {
				if p.ID == id {
					violations = append(violations, "question_resolved while still in Store id="+id)
				}
			}
		}
	}

	var alwaysCalls []string
	var cbMu sync.Mutex
	bRaw, err := NewBroker("sess-order", BrokerDeps{
		Store: st, Bus: bus, PermTimeout: 5 * time.Second,
		OnToolAlwaysAllow: func(toolName string) {
			cbMu.Lock()
			alwaysCalls = append(alwaysCalls, toolName)
			cbMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	b := bRaw.(*PendingBroker)
	defer b.Close()

	resCh := make(chan wp4BridgeResult, 1)
	go func() {
		v, err := b.BridgeApprove(context.Background(), ApprovalRequest{
			RequestID: "ord-p1", ToolName: "Bash", Input: json.RawMessage(`{"command":"go test"}`),
		}, 3*time.Second)
		resCh <- wp4BridgeResult{v: v, err: err}
	}()
	wp4WaitFor(t, 2*time.Second, func() bool { return bus.countType(MsgPermissionRequest) == 1 })

	mu.Lock()
	lastAlwaysRule = "Bash"
	mu.Unlock()
	if err := b.ResolvePermission("ord-p1", true, "", nil, true); err != nil {
		t.Fatalf("ResolvePermission always: %v", err)
	}
	r := <-resCh
	if r.v.Behavior != "allow" || !r.v.Always || len(r.v.UpdatedPermissions) == 0 {
		t.Fatalf("expected allow+always verdict with UpdatedPermissions, got %+v", r.v)
	}
	mu.Lock()
	lastAlwaysRule = ""
	mu.Unlock()

	// AllowRules 已生效，MatchAllowRule / PreAuthChecker 命中，Approve 直接短路不再发卡。
	if !b.MatchAllowRule("Bash", json.RawMessage(`{"command":"anything"}`)) {
		t.Fatal("MatchAllowRule false after always rule persisted")
	}
	cbMu.Lock()
	if len(alwaysCalls) != 1 || alwaysCalls[0] != "Bash" {
		t.Fatalf("OnToolAlwaysAllow calls = %v, want [Bash] once", alwaysCalls)
	}
	cbMu.Unlock()

	// question 顺序验证。
	go func() {
		_, _ = b.BridgeAsk(context.Background(), AskRequest{
			RequestID: "ord-q1", Questions: json.RawMessage(`[{"question":"ok?","options":[{"label":"y"}]}]`),
		}, 3*time.Second)
	}()
	wp4WaitFor(t, 2*time.Second, func() bool { return bus.countType(MsgQuestionRequest) == 1 })
	if err := b.ResolveQuestion("ord-q1", json.RawMessage(`{"q":"y"}`), false, ""); err != nil {
		t.Fatalf("ResolveQuestion: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(violations) != 0 {
		t.Fatalf("persist-before-publish violations: %v", violations)
	}

	if !errors.Is(b.ResolvePermission("missing", false, "", nil, false), ErrNotPending) {
		t.Fatal("ResolvePermission on unknown id must return ErrNotPending")
	}
	if err := b.ResolveQuestion("missing-q", []byte("{bad"), false, ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ResolveQuestion invalid JSON should return ErrInvalidInput, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// 6. 重启恢复 Pending 并按首次 ExpiresAt 重新武装（不重置 300ms）
// ---------------------------------------------------------------------------

func TestWP4BrokerRestartRestoresPendingAndRearmsTimer(t *testing.T) {
	t.Run("preset-expiring-soon", func(t *testing.T) {
		st := newWP4FakeStore("sess-restart-1")
		now := time.Now()
		st.state.Pending = []PendingItem{{
			ID: "rest-p1", Kind: "permission", ToolName: "Bash",
			Input: json.RawMessage(`{"command":"ls"}`), Status: "pending",
			CreatedAt: now.Add(-200 * time.Millisecond), ExpiresAt: now.Add(200 * time.Millisecond),
		}}

		tStart := time.Now()
		bRaw, err := NewBroker("sess-restart-1", BrokerDeps{
			Store: st, Bus: &wp4FakeBus{}, PermTimeout: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewBroker restart: %v", err)
		}
		b := bRaw.(*PendingBroker)
		defer b.Close()

		p, _ := b.Pending()
		if len(p) != 1 || p[0].ID != "rest-p1" {
			t.Fatalf("restored Pending() = %+v", p)
		}
		if !p[0].ExpiresAt.Equal(now.Add(200 * time.Millisecond)) {
			t.Fatalf("restored ExpiresAt changed: %v", p[0].ExpiresAt)
		}
		wp4WaitFor(t, 2*time.Second, func() bool {
			p, _ := b.Pending()
			return len(p) == 0 && len(st.snapshot().Pending) == 0
		})
		if d := time.Since(tStart); d > 1*time.Second {
			t.Fatalf("restarted broker timed out after %s; looks like it reset timer instead of ~200ms remaining", d)
		}
	})

	t.Run("close-then-reopen", func(t *testing.T) {
		st := newWP4FakeStore("sess-restart-2")
		bus := &wp4FakeBus{}
		b1, err := NewBroker("sess-restart-2", BrokerDeps{
			Store: st, Bus: bus, PermTimeout: 400 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewBroker b1: %v", err)
		}
		go func() {
			_, _ = b1.BridgeApprove(context.Background(), ApprovalRequest{
				RequestID: "re-p2", ToolName: "Write", Input: json.RawMessage(`{"file_path":"/tmp/x"}`),
			}, time.Second)
		}()
		wp4WaitFor(t, 2*time.Second, func() bool { return len(st.snapshot().Pending) == 1 })
		orig, _ := b1.Pending()
		b1.Close()

		b2, err := NewBroker("sess-restart-2", BrokerDeps{
			Store: st, Bus: bus, PermTimeout: 400 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewBroker b2: %v", err)
		}
		defer b2.Close()
		p, _ := b2.Pending()
		if len(p) != 1 || !p[0].CreatedAt.Equal(orig[0].CreatedAt) || !p[0].ExpiresAt.Equal(orig[0].ExpiresAt) {
			t.Fatalf("b2 Pending mismatch after b1 Close: %+v vs %+v", p, orig)
		}
		// 重启后按原首次 createdAt 超时收尾，而不是从重启重新算 400ms。
		wp4WaitFor(t, 2*time.Second, func() bool { return len(st.snapshot().Pending) == 0 })
	})
}

// ---------------------------------------------------------------------------
// 7. allowRules 短路 / PreAuth / 子代理取消隔离 / CancelAll
// ---------------------------------------------------------------------------

func TestWP4BrokerAllowRuleShortCircuitAndPreAuth(t *testing.T) {
	b, st, bus := wp4NewBroker(t, "sess-allow", nil)

	cmdInput := json.RawMessage(`{"command":"npm test"}`)
	b.SyncAllowRules([]AllowRule{
		{ToolName: "Bash", Pattern: "npm test", Prefix: false, CreatedAt: time.Now()},
		{ToolName: "mcp__rc", Pattern: "", Prefix: false, CreatedAt: time.Now()},
	})
	// 外部 slice 别名修改不得影响已原子存进去的规则副本。
	rulesCopy := []AllowRule{{ToolName: "Read"}}
	b.SyncAllowRules(rulesCopy)
	rulesCopy[0].ToolName = "Mutated"
	if b.MatchAllowRule("Mutated", nil) || !b.MatchAllowRule("Read", nil) {
		t.Fatal("SyncAllowRules must copy slice defensively")
	}
	b.SyncAllowRules([]AllowRule{
		{ToolName: "Bash", Pattern: "npm test", Prefix: false, CreatedAt: time.Now()},
		{ToolName: "mcp__rc", Pattern: "", Prefix: false, CreatedAt: time.Now()},
	})

	if !b.MatchAllowRule("Bash", cmdInput) {
		t.Fatal("MatchAllowRule should hit npm test")
	}
	if !b.PreAuthChecker().IsConfirmed("Bash", cmdInput) {
		t.Fatal("PreAuthChecker.IsConfirmed should hit npm test")
	}
	if b.PreAuthChecker().IsConfirmed("Bash", json.RawMessage(`{"command":"rm -rf /"}`)) {
		t.Fatal("PreAuthChecker should not confirm non-matching command")
	}
	if !b.MatchAllowRule("mcp__rc__some_tool", nil) {
		t.Fatal("server-level rule mcp__rc should match mcp__rc__*")
	}

	d, err := b.Approve(context.Background(), ApprovalRequest{ToolName: "Bash", Input: cmdInput})
	if err != nil || !d.Allow {
		t.Fatalf("Approve allowRule short circuit failed: %+v err=%v", d, err)
	}
	bv, err := b.BridgeApprove(context.Background(), ApprovalRequest{RequestID: "sc-1", ToolName: "Bash", Input: cmdInput}, time.Second)
	if err != nil || bv.Behavior != "allow" {
		t.Fatalf("BridgeApprove allowRule short circuit failed: %+v err=%v", bv, err)
	}
	// 自桥工具防死循环放行，但裸名 AskUserQuestion 不短路。
	sd, err := b.Approve(context.Background(), ApprovalRequest{ToolName: "mcp__rc__ask_user_question", Input: cmdInput})
	if err != nil || !sd.Allow {
		t.Fatalf("self bridge tool should auto allow: %+v", sd)
	}
	if bus.countType(MsgPermissionRequest) != 0 || len(st.snapshot().Pending) != 0 {
		t.Fatal("short-circuited tools must not create pending or broadcast cards")
	}

	// CancelSubagentPending 隔离：空串不清，具体 parentToolUseID 只清匹配的 permission + question。
	startPerm := func(id, parent string) chan wp4BridgeResult {
		ch := make(chan wp4BridgeResult, 1)
		go func() {
			v, err := b.BridgeApprove(context.Background(), ApprovalRequest{
				RequestID: id, ToolName: "Edit", ParentToolUseID: parent, Input: json.RawMessage(`{"file_path":"/a"}`),
			}, 5*time.Second)
			ch <- wp4BridgeResult{v: v, err: err}
		}()
		return ch
	}
	p1 := startPerm("sp-1", "parent1")
	p2 := startPerm("sp-2", "parent2")
	p3 := startPerm("sp-3", "")
	wp4WaitFor(t, 2*time.Second, func() bool { p, _ := b.Pending(); return len(p) == 3 })

	b.CancelSubagentPending("", "should do nothing")
	p, q := b.Pending()
	if len(p) != 3 || len(q) != 0 {
		t.Fatalf("CancelSubagentPending(\"\") modified pending: %d %d", len(p), len(q))
	}

	b.CancelSubagentPending("parent1", "子代理已完成")
	select {
	case r := <-p1:
		if r.v.Behavior != "deny" || r.v.Message != "子代理已完成" {
			t.Fatalf("parent1 verdict wrong: %+v", r.v)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("parent1 pending not woken by CancelSubagentPending")
	}
	p, _ = b.Pending()
	if len(p) != 2 {
		t.Fatalf("CancelSubagentPending(parent1) should leave 2 pending, got %d", len(p))
	}
	select {
	case <-p2:
		t.Fatal("parent2 wrongly cancelled by CancelSubagentPending(parent1)")
	default:
	}
	select {
	case <-p3:
		t.Fatal("no-parent item wrongly cancelled by CancelSubagentPending(parent1)")
	default:
	}

	// CancelAll interrupted=true 取消剩余并广播 deny。
	b.CancelAll("用户打断", true)
	for _, ch := range []chan wp4BridgeResult{p2, p3} {
		select {
		case r := <-ch:
			if r.v.Behavior != "deny" || r.v.Timeout {
				t.Fatalf("CancelAll(interrupted=true) verdict: %+v", r.v)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("CancelAll did not wake all waiters")
		}
	}
	if len(st.snapshot().Pending) != 0 || len(st.snapshot().PendingQuestions) != 0 {
		t.Fatal("CancelAll did not clear persisted pending")
	}
}
