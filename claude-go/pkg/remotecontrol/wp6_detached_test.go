package remotecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/feishu"
)

// wp6_detached_test.go — serve 端 detachedProxy 生命周期、ingest 路由/代际隔离与 attach 校验。

type wp6EmitRec struct {
	mu     sync.Mutex
	frames []wp6EmittedFrame
}

type wp6EmittedFrame struct {
	Type   string
	Fields map[string]any
}

func (r *wp6EmitRec) emit() func(string, map[string]any) Frame {
	return func(msgType string, fields map[string]any) Frame {
		r.mu.Lock()
		cp := make(map[string]any, len(fields))
		for k, v := range fields {
			cp[k] = v
		}
		r.frames = append(r.frames, wp6EmittedFrame{Type: msgType, Fields: cp})
		r.mu.Unlock()
		return Frame{}
	}
}

func (r *wp6EmitRec) snapshot() []wp6EmittedFrame {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]wp6EmittedFrame(nil), r.frames...)
}

func wp6JSONRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return json.RawMessage(b)
}

func wp6ReadStdinLines(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s := string(b)
	if s == "" {
		return nil, nil
	}
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines, nil
}

func TestWP6DetachedProxySpawnTurnInterruptDispose(t *testing.T) {
	sid := wp6TestSID("wp6prox")
	dir := t.TempDir()
	store, err := NewStateStore(dir, sid)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	if tok, err := store.BridgeToken(); err != nil || tok == "" {
		t.Fatalf("BridgeToken: %v", err)
	}

	// 用 sleep 30 作为假 detached supervisor 占位进程（kill(pid,0) 存活探测真实有效）。
	supervisorSpawnHookForTest = func(args []string, stdout, stderr *os.File) (*exec.Cmd, error) {
		if len(args) < 2 || args[0] != "rc-supervisor" || args[1] != "run" {
			t.Errorf("spawn args unexpected prefix: %v", args)
		}
		return exec.Command("sleep", "30"), nil
	}
	t.Cleanup(func() { supervisorSpawnHookForTest = nil })

	emits := &wp6EmitRec{}
	cfg := SessionConfig{Executor: ExecutorClaudeCLI, RunnerMode: RunnerModeDetached, PermMode: "default", Model: "wp6-model"}
	deps := RunnerDeps{
		SessionID: sid,
		Store:     store,
		BridgeURL: "http://127.0.0.1:45678",
		Emit:      emits.emit(),
		Logf:      func(string, ...any) {},
	}
	f, err := lookupRunnerFactory(cfg, false)
	if err != nil {
		t.Fatalf("lookupRunnerFactory detached: %v", err)
	}
	r, err := f(deps, cfg)
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	p, ok := r.(*detachedProxy)
	if !ok {
		t.Fatalf("factory returned %T, want *detachedProxy", r)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("p.Start: %v", err)
	}

	pid := p.pid
	meta, err := store.RunnerMeta()
	if err != nil || meta == nil {
		t.Fatalf("runner.json missing after Start: %v", err)
	}
	if meta.Pid != pid || meta.RunnerID != p.currentRunnerID() || meta.ProcessStartTime <= 0 || meta.Kind != "claude-cli" {
		t.Fatalf("runner.json content mismatch: %+v", meta)
	}
	if fi, err := os.Stat(store.RunnerMetaPath()); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("runner.json mode: %v %v", fi, err)
	}
	if st, err := store.Load(); err != nil || st == nil || st.RunnerID != meta.RunnerID || !st.Runner.Alive || st.Runner.Pid != pid || st.Runner.Mode != RunnerModeDetached {
		t.Fatalf("state.json Runner fields not updated: %+v err=%v", st, err)
	}
	h := p.Health()
	if !h.Alive || h.Pid != pid || h.Kind != "claude-cli" || h.Mode != RunnerModeDetached || h.RunnerID != meta.RunnerID {
		t.Fatalf("Health mismatch: %+v", h)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})

	stdinPath := filepath.Join(dir, sid+".stdin.log")
	if fi, err := os.Stat(stdinPath); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf(".stdin.log mode: %v %v", fi, err)
	}

	// RunTurn：reserve hook 必须在写 .stdin.log 之前调用。
	var hookCount atomic.Int32
	var sizeAtHook atomic.Int64
	sizeAtHook.Store(-1)
	hookCtx := feishu.WithRCReserveHook(ctx, func(runID string) {
		if runID != "rc-run-item-p1" {
			t.Errorf("hook runID = %q, want rc-run-item-p1", runID)
		}
		if fi, err := os.Stat(stdinPath); err == nil {
			sizeAtHook.Store(fi.Size())
		} else {
			sizeAtHook.Store(0)
		}
		hookCount.Add(1)
	})
	runResCh := make(chan TurnRunResult, 1)
	go func() {
		res, _ := p.RunTurn(hookCtx, OutboxItem{TurnID: "t-p1", ItemID: "item-p1", Text: "hi proxy"})
		runResCh <- res
	}()

	wp6WaitFor(t, 3*time.Second, func() bool {
		lines, _ := wp6ReadStdinLines(stdinPath)
		return len(lines) >= 1
	}, "turn line appended to .stdin.log")
	if got := sizeAtHook.Load(); got != 0 {
		t.Fatalf("reserve hook ran when .stdin.log size=%d, want 0 (hook must run before writing turn)", got)
	}
	lines1, _ := wp6ReadStdinLines(stdinPath)
	var turnCmd map[string]any
	if err := json.Unmarshal([]byte(lines1[0]), &turnCmd); err != nil {
		t.Fatalf("stdin line not JSON: %v", err)
	}
	if turnCmd["cmd"] != "turn" || turnCmd["bridgeUrl"] != deps.BridgeURL {
		t.Fatalf("turn command fields: %v", turnCmd)
	}
	cmdItem, _ := turnCmd["item"].(map[string]any)
	if cmdItem["itemId"] != "item-p1" || cmdItem["turnId"] != "t-p1" {
		t.Fatalf("turn command item mismatch: %v", cmdItem)
	}

	// 模拟 supervisor ingest：text_delta + 内部帧 + TurnController 帧 + __rc_turn_result。
	frames := []json.RawMessage{
		wp6JSONRaw(t, map[string]any{"type": "text_delta", "turnId": "t-p1", "text": "partial hello"}),
		wp6JSONRaw(t, map[string]any{"type": "__rc_ready", "sessionId": sid}),
		wp6JSONRaw(t, map[string]any{"type": MsgTurnStart, "turnId": "t-p1"}),
		wp6JSONRaw(t, map[string]any{"type": MsgAssistantMessage, "turnId": "t-p1"}),
		wp6JSONRaw(t, map[string]any{"type": "__rc_turn_result", "turnId": "t-p1", "itemId": "item-p1", "reply": "final reply", "numTurns": 3, "status": "completed", "error": ""}),
	}
	req1 := BridgeIngestReq{
		SessionID:   sid,
		RunnerID:    meta.RunnerID,
		Kind:        "claude-cli",
		Frames:      frames,
		Offset:      1,
		StdinOffset: uint64(len(lines1[0]) + 1),
		Pid:         pid,
		Alive:       true,
	}
	resp1, handled1 := dispatchDetachedIngest(ctx, sid, req1)
	if !handled1 || !resp1.OK || resp1.CommittedOffset != 1 {
		t.Fatalf("ingest resp1 = %+v handled=%v", resp1, handled1)
	}
	select {
	case gotRes := <-runResCh:
		if gotRes.Status != "completed" || gotRes.Reply != "final reply" || gotRes.NumTurns != 3 {
			t.Fatalf("RunTurn result = %+v", gotRes)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunTurn not woken by __rc_turn_result")
	}

	emitted := emits.snapshot()
	if len(emitted) != 1 || emitted[0].Type != MsgTextDelta {
		t.Fatalf("expected exactly 1 emitted frame (text_delta), got %+v", emitted)
	}
	if _, hasType := emitted[0].Fields["type"]; hasType {
		t.Fatalf("emitted fields must not contain 'type': %+v", emitted[0].Fields)
	}
	if emitted[0].Fields["turnId"] != "t-p1" || emitted[0].Fields["text"] != "partial hello" {
		t.Fatalf("emitted fields wrong: %+v", emitted[0].Fields)
	}
	if st, _ := store.Load(); st == nil || st.RunnerOffset != 1 || st.RunnerStdinOffset != uint64(len(lines1[0])+1) {
		t.Fatalf("state.json RunnerOffset/RunnerStdinOffset not persisted: %+v", st)
	}

	// 重复 Offset 批次不重复 Emit。
	respDup, handledDup := dispatchDetachedIngest(ctx, sid, req1)
	if !handledDup || !respDup.OK || respDup.CommittedOffset < 1 || len(emits.snapshot()) != 1 {
		t.Fatalf("duplicate batch handling wrong: %+v handled=%v emitCount=%d", respDup, handledDup, len(emits.snapshot()))
	}

	// 早到结果（先于 RunTurn 到达）：不写 .stdin.log 也不调 reserve hook，直接消费返回。
	preSize, _ := os.Stat(stdinPath)
	earlyReq := BridgeIngestReq{
		SessionID: sid,
		RunnerID:  meta.RunnerID,
		Frames: []json.RawMessage{
			wp6JSONRaw(t, map[string]any{"type": "__rc_turn_result", "turnId": "t-early", "itemId": "it-early", "reply": "early cached reply", "numTurns": 1, "status": "completed"}),
		},
		Offset: 2,
	}
	if _, handled := dispatchDetachedIngest(ctx, sid, earlyReq); !handled {
		t.Fatal("early result ingest not handled")
	}
	earlyRes, err := p.RunTurn(hookCtx, OutboxItem{TurnID: "t-early", ItemID: "it-early"})
	if err != nil || earlyRes.Reply != "early cached reply" || earlyRes.Status != "completed" {
		t.Fatalf("early RunTurn result = %+v err=%v", earlyRes, err)
	}
	postSize, _ := os.Stat(stdinPath)
	if postSize.Size() != preSize.Size() || hookCount.Load() != 1 {
		t.Fatalf("early RunTurn touched stdin.log or called hook: sizes %d->%d hooks=%d", preSize.Size(), postSize.Size(), hookCount.Load())
	}

	// 旧代 RunnerID：必须被吞掉（handled=true, OK=false），绝不 emit 也不交给 WP5。
	oldReq := BridgeIngestReq{
		SessionID: sid,
		RunnerID:  "old-generation-runner-id",
		Frames: []json.RawMessage{
			wp6JSONRaw(t, map[string]any{"type": "text_delta", "turnId": "t-old", "text": "stale"}),
		},
		Offset: 999,
	}
	oldResp, oldHandled := dispatchDetachedIngest(ctx, sid, oldReq)
	if !oldHandled || oldResp.OK || oldResp.Dropped != 1 {
		t.Fatalf("old generation ingest not dropped correctly: %+v handled=%v", oldResp, oldHandled)
	}
	if len(emits.snapshot()) != 1 || p.lastCommittedOffset != 2 {
		t.Fatal("old generation batch mutated floor or emitted frames")
	}

	// Interrupt / Inject / SetPermissionMode 写 .stdin.log。
	if err := p.Interrupt(ctx, "stop"); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	if !p.Inject("msg-inj-1", "steer text") {
		t.Fatal("Inject returned false")
	}
	if err := p.SetPermissionMode("bypass"); err != nil {
		t.Fatalf("SetPermissionMode: %v", err)
	}
	allLines, _ := wp6ReadStdinLines(stdinPath)
	foundInterrupt, foundInject, foundPerm, foundShutdown := false, false, false, false
	for _, ln := range allLines {
		var m map[string]any
		if err := json.Unmarshal([]byte(ln), &m); err != nil {
			t.Fatalf("invalid JSON line in .stdin.log: %q", ln)
		}
		switch m["cmd"] {
		case "interrupt":
			foundInterrupt = m["mode"] == "stop"
		case "inject":
			foundInject = m["messageId"] == "msg-inj-1" && m["text"] == "steer text"
		case "permMode":
			foundPerm = m["mode"] == "bypass"
		case "shutdown":
			foundShutdown = true
		}
	}
	if !foundInterrupt || !foundInject || !foundPerm || foundShutdown {
		t.Fatalf("command lines check: interrupt=%v inject=%v perm=%v shutdown=%v", foundInterrupt, foundInject, foundPerm, foundShutdown)
	}
	if p.currentConfig().PermMode != "bypass" {
		t.Fatalf("local cfg PermMode not updated: %q", p.currentConfig().PermMode)
	}

	// Dispose(kill=false)：解挂但绝不杀进程、绝不写 shutdown、绝不删 runner.json。
	if err := p.Dispose(ctx, false); err != nil {
		t.Fatalf("Dispose(false): %v", err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("sleep process died after Dispose(false): %v", err)
	}
	if m, _ := store.RunnerMeta(); m == nil {
		t.Fatal("runner.json deleted by Dispose(false)")
	}
	linesAfterDetach, _ := wp6ReadStdinLines(stdinPath)
	if len(linesAfterDetach) != len(allLines) {
		t.Fatalf("Dispose(false) wrote to .stdin.log: %d -> %d lines", len(allLines), len(linesAfterDetach))
	}
	// 注销后同代正常帧没有活跃 proxy 承接 → handled=false 交 WP5 兜底。
	if _, afterUnregHandled := dispatchDetachedIngest(ctx, sid, BridgeIngestReq{
		SessionID: sid,
		RunnerID:  meta.RunnerID,
		Frames:    []json.RawMessage{wp6JSONRaw(t, map[string]any{"type": "text_delta", "text": "window frame"})},
		Offset:    50,
	}); afterUnregHandled {
		t.Fatal("post-dispose same-gen normal frame should fall through to WP5 when no active proxy")
	}

	// 重新 attach：ResumeTurn 收养回合绝不重写 .stdin.log。
	attachDeps := deps
	attachDeps.AttachMeta = meta
	attachDeps.ResumeTurn = &OutboxItem{TurnID: "t-resume", ItemID: "it-resume", Text: "inflight turn"}
	p2 := detachedNewProxy(attachDeps, cfg, "claude-cli")
	if err := p2.Start(ctx); err != nil {
		t.Fatalf("p2.Start attach: %v", err)
	}
	defer func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}()

	preAdoptRaw, _ := os.ReadFile(stdinPath)
	resumeDoneCh := make(chan TurnRunResult, 1)
	go func() {
		res, _ := p2.RunTurn(ctx, OutboxItem{TurnID: "t-resume", ItemID: "it-resume", Text: "inflight turn"})
		resumeDoneCh <- res
	}()
	time.Sleep(150 * time.Millisecond)
	postAdoptRaw, _ := os.ReadFile(stdinPath)
	if !bytes.Equal(preAdoptRaw, postAdoptRaw) {
		t.Fatalf("adopt RunTurn modified .stdin.log: before=%d bytes after=%d bytes", len(preAdoptRaw), len(postAdoptRaw))
	}
	select {
	case <-resumeDoneCh:
		t.Fatal("RunTurn returned before result")
	default:
	}

	if _, handled := dispatchDetachedIngest(ctx, sid, BridgeIngestReq{
		SessionID: sid,
		RunnerID:  meta.RunnerID,
		Frames: []json.RawMessage{
			wp6JSONRaw(t, map[string]any{"type": "__rc_turn_result", "turnId": "t-resume", "itemId": "it-resume", "reply": "resumed reply", "numTurns": 1, "status": "completed"}),
		},
		Offset: 51,
	}); !handled {
		t.Fatal("attach ingest not handled")
	}
	select {
	case rres := <-resumeDoneCh:
		if rres.Reply != "resumed reply" || rres.Status != "completed" {
			t.Fatalf("attach resumed RunTurn result = %+v", rres)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("attach RunTurn did not receive result")
	}

	// 非 ResumeTurn 的新回合应正常写 turn 行。
	go func() {
		_, _ = p2.RunTurn(ctx, OutboxItem{TurnID: "t-post-attach", ItemID: "it-post", Text: "fresh after resume"})
	}()
	wp6WaitFor(t, 2*time.Second, func() bool {
		b, _ := os.ReadFile(stdinPath)
		return strings.Contains(string(b), `"t-post-attach"`)
	}, "new turn written after ResumeTurn consumed")

	if err := p2.Dispose(ctx, true); err != nil {
		t.Fatalf("p2.Dispose(true): %v", err)
	}
	wp6WaitFor(t, 2*time.Second, func() bool {
		return !detachedProcAlive(pid, meta.ProcessStartTime)
	}, "sleep placeholder process reaped after Dispose(true)")
	if m, _ := store.RunnerMeta(); m != nil {
		t.Fatal("runner.json still present after Dispose(true)")
	}
	if st, _ := store.Load(); st != nil && st.Runner.Alive {
		t.Fatal("state.json Runner.Alive still true after Dispose(true)")
	}
	bFinal, _ := os.ReadFile(stdinPath)
	if !strings.Contains(string(bFinal), `"cmd":"shutdown"`) {
		t.Fatal(".stdin.log missing shutdown command after Dispose(true)")
	}
}

func TestWP6AttachValidation(t *testing.T) {
	sid := wp6TestSID("wp6att")
	dir := t.TempDir()
	store, err := NewStateStore(dir, sid)
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	pid := cmd.Process.Pid
	startTicks, err := detachedProcStat(pid)
	if err != nil {
		t.Fatalf("detachedProcStat(sleep): %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})

	var spawnCalls atomic.Int32
	supervisorSpawnHookForTest = func(args []string, stdout, stderr *os.File) (*exec.Cmd, error) {
		spawnCalls.Add(1)
		return nil, errors.New("attach must never spawn")
	}
	t.Cleanup(func() { supervisorSpawnHookForTest = nil })

	cases := []struct {
		name string
		meta *RunnerMeta
	}{
		{"mismatched starttime", &RunnerMeta{Pid: pid, ProcessStartTime: startTicks + 999999, RunnerID: "r-bad"}},
		{"self pid wrong starttime", &RunnerMeta{Pid: os.Getpid(), ProcessStartTime: 999999999, RunnerID: "r-bad2"}},
		{"nonexistent pid", &RunnerMeta{Pid: 99999999, ProcessStartTime: 1, RunnerID: "r-bad3"}},
		{"zero pid", &RunnerMeta{Pid: 0, RunnerID: "r-bad4"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := detachedNewProxy(RunnerDeps{SessionID: sid, Store: store, AttachMeta: tc.meta}, SessionConfig{}, "native")
			if err := p.Start(context.Background()); err == nil {
				p.Dispose(context.Background(), true)
				t.Fatalf("expected attach Start to fail for %s", tc.name)
			}
		})
	}
	if spawnCalls.Load() != 0 {
		t.Fatal("attach attempted to spawn")
	}

	// 合法 attach：不 spawn、写 state Runner 信息、ResumeTurn 不写 .stdin.log。
	resumeItem := OutboxItem{TurnID: "t-att-resume", ItemID: "it-att-resume", Text: "must not rewrite"}
	p := detachedNewProxy(RunnerDeps{
		SessionID:  sid,
		Store:      store,
		AttachMeta: &RunnerMeta{Pid: pid, ProcessStartTime: startTicks, RunnerID: "r-good", Kind: "native"},
		ResumeTurn: &resumeItem,
	}, SessionConfig{Executor: ExecutorNative, RunnerMode: RunnerModeDetached}, "native")
	ctx := context.Background()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("valid attach failed: %v", err)
	}
	if spawnCalls.Load() != 0 {
		t.Fatal("valid attach called spawn hook")
	}
	stdinPath := filepath.Join(dir, sid+".stdin.log")
	raw0, _ := os.ReadFile(stdinPath)

	runCh := make(chan TurnRunResult, 1)
	go func() {
		res, _ := p.RunTurn(ctx, resumeItem)
		runCh <- res
	}()
	time.Sleep(200 * time.Millisecond)
	raw1, _ := os.ReadFile(stdinPath)
	if !bytes.Equal(raw0, raw1) {
		t.Fatalf("ResumeTurn RunTurn modified .stdin.log: before=%q after=%q", raw0, raw1)
	}
	select {
	case <-runCh:
		t.Fatal("attach RunTurn returned without result")
	default:
	}

	// req.Exited 唤醒 pending waiter 并标记 Runner.Alive=false。
	floorBefore := p.lastCommittedOffset
	respExited, handledExited := dispatchDetachedIngest(ctx, sid, BridgeIngestReq{
		SessionID: sid,
		RunnerID:  "r-good",
		Exited:    true,
		Offset:    999,
	})
	if !handledExited || !respExited.OK || respExited.CommittedOffset != floorBefore {
		t.Fatalf("Exited ingest response = %+v handled=%v", respExited, handledExited)
	}
	select {
	case rres := <-runCh:
		if rres.Status != "failed" || rres.ErrText != "supervisor exited" {
			t.Fatalf("Exited wakeup result = %+v", rres)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Exited did not wake RunTurn waiter")
	}
	if st, _ := store.Load(); st != nil && st.Runner.Alive {
		t.Fatal("Runner.Alive still true after Exited ingest")
	}
	_ = p.Dispose(ctx, false)
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatal("Dispose(false) after Exited must not kill attached process")
	}
}

func TestWP6DetachedIngestRoutingFallbacks(t *testing.T) {
	ctx := context.Background()

	// 1) 完全无 proxy 且无 state 记录 → 纯正常帧 handled=false 交 WP5。
	sidFresh := wp6TestSID("wp6nf")
	resp, handled := dispatchDetachedIngest(ctx, sidFresh, BridgeIngestReq{
		SessionID: sidFresh,
		RunnerID:  "rid-x",
		Offset:    5,
		Frames: []json.RawMessage{
			wp6JSONRaw(t, map[string]any{"type": "text_delta", "turnId": "t", "text": "x"}),
		},
	})
	if handled || !resp.OK {
		t.Fatalf("expected handled=false for unregistered sid normal frame, got %+v handled=%v", resp, handled)
	}

	// 2) 无 proxy 但 state.json 有 RunnerID：旧 RunnerID 丢弃；同 RunnerID 正常帧 handled=false。
	sidState := wp6TestSID("wp6st")
	dirState := t.TempDir()
	storeState, err := NewStateStore(dirState, sidState)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storeState.Update(func(s *PersistedState) { s.RunnerID = "rid-current" }); err != nil {
		t.Fatal(err)
	}
	pDummy := detachedNewProxy(RunnerDeps{SessionID: sidState, Store: storeState}, SessionConfig{}, "native")
	pDummy.runnerID = "rid-current"
	pDummy.registerRoute()
	pDummy.unregisterRoute()

	oldResp, oldHandled := dispatchDetachedIngest(ctx, sidState, BridgeIngestReq{
		SessionID: sidState,
		RunnerID:  "rid-old-stale",
		Offset:    9,
		Frames: []json.RawMessage{
			wp6JSONRaw(t, map[string]any{"type": "text_delta", "text": "old"}),
		},
	})
	if !oldHandled || !oldResp.OK || oldResp.Dropped != 1 || oldResp.CommittedOffset != 9 {
		t.Fatalf("no-proxy old gen state mismatch drop = %+v handled=%v", oldResp, oldHandled)
	}
	sameResp, sameHandled := dispatchDetachedIngest(ctx, sidState, BridgeIngestReq{
		SessionID: sidState,
		RunnerID:  "rid-current",
		Offset:    10,
		Frames: []json.RawMessage{
			wp6JSONRaw(t, map[string]any{"type": "text_delta", "text": "same"}),
		},
	})
	if sameHandled || !sameResp.OK {
		t.Fatalf("same gen normal frame without proxy should return handled=false: %+v %v", sameResp, sameHandled)
	}

	// 3) 无 proxy 时 __rc_turn_result 进全局缓存，后续 attach/spawn proxy 的 RunTurn 直接消费。
	sidGlob := wp6TestSID("wp6gl")
	dirGlob := t.TempDir()
	storeGlob, err := NewStateStore(dirGlob, sidGlob)
	if err != nil {
		t.Fatal(err)
	}
	ctrlResp, ctrlHandled := dispatchDetachedIngest(ctx, sidGlob, BridgeIngestReq{
		SessionID: sidGlob,
		RunnerID:  "rid-late",
		Offset:    3,
		Frames: []json.RawMessage{
			wp6JSONRaw(t, map[string]any{"type": "__rc_ready"}),
			wp6JSONRaw(t, map[string]any{"type": "__rc_turn_result", "turnId": "t-glob", "itemId": "it-glob", "reply": "late result", "numTurns": 1, "status": "completed"}),
		},
	})
	if !ctrlHandled || !ctrlResp.OK {
		t.Fatalf("__rc_ batch with no proxy should be handled=true: %+v %v", ctrlResp, ctrlHandled)
	}
	pLate := detachedNewProxy(RunnerDeps{SessionID: sidGlob, Store: storeGlob}, SessionConfig{}, "native")
	if err := pLate.openStdinAppend(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		pLate.mu.Lock()
		if pLate.stdinFile != nil {
			_ = pLate.stdinFile.Close()
		}
		pLate.mu.Unlock()
	}()
	resLate, err := pLate.RunTurn(ctx, OutboxItem{TurnID: "t-glob", ItemID: "it-glob"})
	if err != nil || resLate.Reply != "late result" || resLate.Status != "completed" {
		t.Fatalf("global early cache did not deliver to later proxy: %+v err=%v", resLate, err)
	}
}
