package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/statestore"
	"github.com/anthropic/claude-go/pkg/types"
)

// session_rc_test.go — RCStreamRunner 的离线测试（httptest 假上游，绝不访问真实 LLM API）。

func rcWriteSSEText(w http.ResponseWriter, chunks []string, stopReason string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	write := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = w.Write(append([]byte("data: "), append(b, '\n')...))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	write(types.StreamDelta{Type: "message_start",
		Message: &types.APIResponse{ID: "msg_rc", Model: "m",
			Usage: &types.Usage{InputTokens: 10, OutputTokens: 1}}})
	for i, c := range chunks {
		write(types.StreamDelta{Type: "content_block_start", Index: i,
			ContentBlock: &types.ContentBlock{Type: types.ContentBlockText}})
		write(types.StreamDelta{Type: "content_block_delta", Index: i,
			Delta: &types.DeltaContent{Type: "text_delta", Text: c}})
		write(types.StreamDelta{Type: "content_block_stop", Index: i})
	}
	write(types.StreamDelta{Type: "message_delta",
		Usage: &types.Usage{OutputTokens: 5},
		Delta: &types.DeltaContent{StopReason: stopReason}})
	write(types.StreamDelta{Type: "message_stop"})
}

func rcNewTestSM(t *testing.T, baseURL string) *SessionManager {
	t.Helper()
	return newTestSessionManagerWithLLM(t, statestore.NewMemStore(), baseURL, nil)
}

func TestRCReserveAndRunStreamFreshSessionAndHook(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		rcWriteSSEText(w, []string{"你好", "世界"}, "end_turn")
	}))
	defer srv.Close()

	// 用 Spec 预登记但**尚未有任何内存 session / 消息历史**的会话，验证刚 CreateIfAbsent 即可跑。
	sm := rcNewTestSM(t, srv.URL)
	id := "rc_fresh_sess_1"
	host := sm.SessionHost()
	sp := sessionapi.Spec{ID: id, Name: id, ToolProfile: "coding"}
	if err := host.CreateIfAbsent(sp, sessionapi.SpecHash(sp)); err != nil {
		t.Fatalf("CreateIfAbsent: %v", err)
	}

	var hookCalls int32
	var hookRunID string
	ctx := WithRCReserveHook(context.Background(), func(runID string) {
		atomic.AddInt32(&hookCalls, 1)
		hookRunID = runID
		// 回调执行时占位与 processing 必须都已生效。
		sess := sm.Get(id)
		if sess == nil {
			t.Errorf("hook: session not in memory")
			return
		}
		sess.mu.Lock()
		processing, reserved := sess.processing, sess.reservedRunID
		sess.mu.Unlock()
		if !processing || reserved != runID {
			t.Errorf("hook: processing=%v reserved=%q want true/%q", processing, reserved, runID)
		}
	})

	var emitted int
	reply, runID, err := sm.ReserveAndRunStream(ctx, id, nil, "打个招呼", func(ev types.StreamEvent) {
		if ev.Kind == types.StreamEventDelta && !ev.IsThinking {
			emitted++
		}
	})
	if err != nil {
		t.Fatalf("ReserveAndRunStream: %v", err)
	}
	if reply != "你好世界" {
		t.Fatalf("reply = %q, want %q", reply, "你好世界")
	}
	if runID == "" || runID != hookRunID {
		t.Fatalf("runID mismatch: ret=%q hook=%q", runID, hookRunID)
	}
	if hookCalls != 1 {
		t.Fatalf("hook calls = %d, want 1", hookCalls)
	}
	if emitted == 0 {
		t.Fatal("emit callback received no delta events")
	}
	if sm.EngineRunning(id) {
		t.Fatal("EngineRunning should be false after run finishes")
	}
	sess := sm.Get(id)
	sess.mu.Lock()
	processing, reserved := sess.processing, sess.reservedRunID
	sess.mu.Unlock()
	if processing || reserved != "" {
		t.Fatalf("reservation leaked: processing=%v reserved=%q", processing, reserved)
	}

	// 紧接着再跑一轮：证明占位与引擎状态已完全释放、可复用。
	reply2, runID2, err := sm.ReserveAndRunStream(context.Background(), id, nil, "再来一次", nil)
	if err != nil || reply2 != "你好世界" || runID2 == "" || runID2 == runID {
		t.Fatalf("second run failed: reply=%q runID=%q err=%v", reply2, runID2, err)
	}
	if atomic.LoadInt32(&hits) < 2 {
		t.Fatalf("upstream hits = %d, want >=2", atomic.LoadInt32(&hits))
	}
}

func TestRCReserveAndRunStreamNoSpecFreshID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rcWriteSSEText(w, []string{"ok"}, "end_turn")
	}))
	defer srv.Close()
	sm := rcNewTestSM(t, srv.URL)

	// 无 Spec 的纯新 ID 也按默认配置装配内存 session 并成功执行。
	reply, runID, err := sm.ReserveAndRunStream(context.Background(), "rc_nospec_1", nil, "hi", nil)
	if err != nil || reply != "ok" || runID == "" {
		t.Fatalf("got reply=%q runID=%q err=%v", reply, runID, err)
	}
}

func TestRCReserveAndRunStreamBusyReturnsSentinelWithoutHook(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		rcWriteSSEText(w, []string{"first"}, "end_turn")
	}))
	defer srv.Close()
	sm := rcNewTestSM(t, srv.URL)
	id := "rc_busy_sess"

	type runOut struct {
		reply string
		runID string
		err   error
	}
	done1 := make(chan runOut, 1)
	go func() {
		rep, rid, err := sm.ReserveAndRunStream(context.Background(), id, nil, "run1", nil)
		done1 <- runOut{rep, rid, err}
	}()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("first run never reached upstream")
	}

	// 在 #1 真正占位运行期间并发抢 #2：必须返回 ErrSessionBusy 且不触发 hook、不调上游。
	var hook2Called atomic.Bool
	hook2Emit := 0
	_, runID2, err2 := sm.ReserveAndRunStream(WithRCReserveHook(context.Background(), func(string) {
		hook2Called.Store(true)
	}), id, nil, "run2", func(types.StreamEvent) { hook2Emit++ })
	if !errors.Is(err2, ErrSessionBusy) {
		t.Fatalf("second run err = %v, want ErrSessionBusy", err2)
	}
	if runID2 != "" {
		t.Fatalf("busy run should return empty runID, got %q", runID2)
	}
	if hook2Called.Load() || hook2Emit != 0 {
		t.Fatalf("busy path invoked hook/emit: hook=%v emit=%d", hook2Called.Load(), hook2Emit)
	}

	// 旧 sessionapi Host.Reserve 持有占位时也必须返回 ErrSessionBusy（同一 sess.mu 临界区互斥）。
	close(release)
	out1 := <-done1
	if out1.err != nil || out1.reply != "first" {
		t.Fatalf("first run failed: %+v", out1)
	}

	// 重启后（ctx 取消）释放验证：先占一个 host reservation 再测 ErrSessionBusy，再释放。
	host := sm.SessionHost()
	_, herr := host.Reserve(id)
	if herr != nil {
		t.Fatalf("host.Reserve: %v", herr)
	}
	_, _, berr := sm.ReserveAndRunStream(context.Background(), id, nil, "while host reserved", nil)
	if !errors.Is(berr, ErrSessionBusy) {
		t.Fatalf("expected ErrSessionBusy when host reserved, got %v", berr)
	}
	// 手动模拟 host 路径到期释放（直接释放 reservation 测试字段，随后验证 RC 能跑）。
	sess := sm.Get(id)
	sess.releaseReserved()
	rep, _, rerr := sm.ReserveAndRunStream(context.Background(), id, nil, "after release", nil)
	if rerr != nil || rep != "first" {
		t.Fatalf("run after release failed: reply=%q err=%v", rep, rerr)
	}
}

func TestRCReserveAndRunStreamCtxCancelReleasesReservation(t *testing.T) {
	started := make(chan struct{})
	stopSrv := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
		case <-stopSrv:
		}
	}))
	defer func() {
		close(stopSrv)
		srv.CloseClientConnections()
		srv.Close()
	}()
	sm := rcNewTestSM(t, srv.URL)
	id := "rc_cancel_sess"

	ctx, cancel := context.WithCancel(context.Background())
	type out struct{ err error }
	done := make(chan out, 1)
	go func() {
		_, _, err := sm.ReserveAndRunStream(ctx, id, nil, "long task", nil)
		done <- out{err}
	}()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not start")
	}
	// 确认 Engine.Running 为真后取消。
	if !sm.EngineRunning(id) {
		t.Fatal("expected EngineRunning true while upstream in flight")
	}
	cancel()
	select {
	case o := <-done:
		if o.err == nil {
			t.Fatal("expected non-nil error on ctx cancel")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ReserveAndRunStream did not return after cancel")
	}
	// 取消后占位与 processing 必须已清干净（下一次 Run 可立即开跑）。
	sess := sm.Get(id)
	sess.mu.Lock()
	processing, reserved := sess.processing, sess.reservedRunID
	sess.mu.Unlock()
	if processing || reserved != "" {
		t.Fatalf("reservation leaked after cancel: processing=%v reserved=%q", processing, reserved)
	}
}

func TestRCInjectSteerReclaimAndModelAlias(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		once.Do(func() { close(started) })
		<-release
		rcWriteSSEText(w, []string{"done"}, "end_turn")
	}))
	defer srv.Close()
	sm := rcNewTestSM(t, srv.URL)
	id := "rc_steer_sess"

	// 空闲时注入/回收：拒绝注入、无 leftover。
	if sm.InjectSteerWithID(id, "m0", "too early") {
		t.Fatal("InjectSteerWithID should reject when engine idle")
	}
	if got := sm.ReclaimSteer(id); len(got) != 0 {
		t.Fatalf("unexpected leftovers when idle: %+v", got)
	}

	done := make(chan error, 1)
	go func() {
		_, _, err := sm.ReserveAndRunStream(context.Background(), id, nil, "初始任务", nil)
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("engine run not started")
	}
	// 等 queryLoop 的 inbox.Enter 生效（EngineRunning == true）。
	deadline := time.Now().Add(5 * time.Second)
	for !sm.EngineRunning(id) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !sm.EngineRunning(id) {
		t.Fatal("EngineRunning never became true")
	}
	if !sm.InjectSteerWithID(id, "steer_msg_1", "补充：端口改为 8443") {
		t.Fatal("InjectSteerWithID returned false while engine running")
	}
	// 立即放行上游返回 end_turn（无工具调用）：注入在下一轮 Drain 前 run 已收尾，成为 leftover。
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run err: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not finish after release")
	}

	leftovers := sm.ReclaimSteer(id)
	if len(leftovers) != 1 || leftovers[0].MessageID != "steer_msg_1" || leftovers[0].Text != "补充：端口改为 8443" {
		t.Fatalf("ReclaimSteer leftovers = %+v", leftovers)
	}
	if again := sm.ReclaimSteer(id); len(again) != 0 {
		t.Fatalf("ReclaimSteer should be idempotent-empty, got %+v", again)
	}
	if sm.EngineRunning(id) {
		t.Fatal("EngineRunning should be false after completion")
	}

	// SessionModelAlias：无 Spec 时回落引擎模型，有 Spec 时优先 Spec.ModelAlias。
	if m := sm.SessionModelAlias(id); m != "test-model" {
		t.Fatalf("fallback model alias = %q, want test-model", m)
	}
	host := sm.SessionHost()
	sp := sessionapi.Spec{ID: "rc_model_spec_sess", Name: "rc_model_spec_sess", ModelAlias: "kimi:k3.2-flash", ToolProfile: "coding"}
	if err := host.CreateIfAbsent(sp, sessionapi.SpecHash(sp)); err != nil {
		t.Fatalf("CreateIfAbsent: %v", err)
	}
	// 触发一次建 session（不需要上游成功跑完，只需 session 存在）；直接跑完也可。
	if _, _, err := sm.ReserveAndRunStream(context.Background(), sp.ID, nil, "ping", nil); err != nil {
		t.Fatalf("run with spec model: %v", err)
	}
	if m := sm.SessionModelAlias(sp.ID); m != "kimi:k3.2-flash" {
		t.Fatalf("SessionModelAlias with spec = %q", m)
	}
}
