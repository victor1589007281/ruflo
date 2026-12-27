package sessionworker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/admission"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/tool"
)

// ── 交互 broker 单测 ────────────────────────────────────────────────────────

type brokerProbe struct {
	mu      sync.Mutex
	events  []SessionEvent
	pending []int
}

func (p *brokerProbe) emit(ev SessionEvent) {
	p.mu.Lock()
	p.events = append(p.events, ev)
	p.mu.Unlock()
}

func (p *brokerProbe) onPending(n int) {
	p.mu.Lock()
	p.pending = append(p.pending, n)
	p.mu.Unlock()
}

func (p *brokerProbe) byKind(kind string) []SessionEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []SessionEvent
	for _, ev := range p.events {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

func TestInteractionBrokerPermissionLifecycle(t *testing.T) {
	probe := &brokerProbe{}
	b := newInteractionBroker("w1", probe.emit, probe.onPending, func() string { return "m1" })
	b.now = time.Now
	b.ttl = 5 * time.Second

	// 非法 updatedInput 在决议入口就拒绝，不消费 pending。
	decCh := make(chan tool.ApprovalDecision, 1)
	go func() {
		d, _ := b.Approve(context.Background(), tool.ApprovalRequest{
			RequestID: "p1", ToolName: "Bash", Input: json.RawMessage(`{"command":"ls"}`),
			TurnID: "t1", ToolUseID: "tu1",
		})
		decCh <- d
	}()
	waitFor(t, "permission_request", 2*time.Second, func() bool { return len(probe.byKind(EvPermissionRequest)) == 1 })
	reqEv := probe.byKind(EvPermissionRequest)[0]
	if reqEv.WorkerID != "w1" || reqEv.MessageID != "m1" || reqEv.Interaction == nil || reqEv.Interaction.ToolName != "Bash" {
		t.Fatalf("请求事件归属/负载不符: %+v", reqEv)
	}
	if err := b.ResolvePermission("p1", true, "", json.RawMessage(`{bad`), false); !errors.Is(err, sessionapi.ErrWorkerInteractionInvalidInput) {
		t.Fatalf("非法 updatedInput 应报 InvalidInput, got %v", err)
	}
	if err := b.ResolvePermission("p1", true, "批准", json.RawMessage(`{"command":"pwd"}`), true); err != nil {
		t.Fatalf("ResolvePermission allow: %v", err)
	}
	select {
	case dec := <-decCh:
		if !dec.Allow || !dec.Always || string(dec.UpdatedInput) != `{"command":"pwd"}` {
			t.Fatalf("审批决议不符: %+v", dec)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Approve 未返回")
	}
	resolved := probe.byKind(EvPermissionResolved)
	if len(resolved) != 1 || resolved[0].Interaction == nil {
		t.Fatalf("缺少 permission_resolved: %+v", resolved)
	}
	ri := resolved[0].Interaction
	if ri.Allow == nil || !*ri.Allow || ri.Always == nil || !*ri.Always {
		t.Fatalf("resolved 负载不符: %+v", ri)
	}
	// 重复决议 → NotPending。
	if err := b.ResolvePermission("p1", false, "", nil, false); !errors.Is(err, sessionapi.ErrWorkerInteractionNotPending) {
		t.Fatalf("重复决议应 NotPending, got %v", err)
	}
	// always 规则生效：再来同工具直接放行，不产生第二个 pending 事件。
	if !b.IsConfirmed("Bash", nil) {
		t.Fatal("always 后 IsConfirmed 应为 true")
	}
	dec, err := b.Approve(context.Background(), tool.ApprovalRequest{RequestID: "p2", ToolName: "Bash"})
	if err != nil || !dec.Allow {
		t.Fatalf("always 规则未生效: dec=%+v err=%v", dec, err)
	}
	if n := len(probe.byKind(EvPermissionRequest)); n != 1 {
		t.Fatalf("always 规则下不应再产生权限请求, got %d", n)
	}

	// 自桥工具跳过审批。
	for _, name := range []string{"mcp__rc__ask_user_question", "rc__permission_prompt"} {
		d, err := b.Approve(context.Background(), tool.ApprovalRequest{ToolName: name})
		if err != nil || !d.Allow {
			t.Fatalf("自桥工具 %s 应自动允许: %+v err=%v", name, d, err)
		}
	}
}

func TestInteractionBrokerQuestionAndCancelAll(t *testing.T) {
	probe := &brokerProbe{}
	b := newInteractionBroker("w2", probe.emit, probe.onPending, func() string { return "m2" })
	b.ttl = 5 * time.Second

	askCh := make(chan tool.AskDecision, 1)
	go func() {
		d, _ := b.Ask(context.Background(), tool.AskRequest{
			RequestID: "q1", Questions: json.RawMessage(`[{"question":"pick","options":[{"label":"A"}]}]`),
		})
		askCh <- d
	}()
	waitFor(t, "question_request", 2*time.Second, func() bool { return len(probe.byKind(EvQuestionRequest)) == 1 })
	// answers 包装对象应拆成数组。
	if err := b.ResolveQuestion("q1", json.RawMessage(`{"answers":[{"question":"pick","selected":["A"]}]}`), false, ""); err != nil {
		t.Fatalf("ResolveQuestion: %v", err)
	}
	select {
	case d := <-askCh:
		if d.Cancelled || !strings.Contains(string(d.Answers), `"selected":["A"]`) {
			t.Fatalf("提问决议不符: %+v answers=%s", d, d.Answers)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Ask 未返回")
	}
	if len(probe.byKind(EvQuestionResolved)) != 1 {
		t.Fatal("缺少 question_resolved")
	}

	// CancelAll 把未决权限与提问都以 interrupted 收口。
	permBefore := len(probe.byKind(EvPermissionResolved))
	qBefore := len(probe.byKind(EvQuestionResolved))
	go func() {
		_, _ = b.Approve(context.Background(), tool.ApprovalRequest{RequestID: "p-stop", ToolName: "Write"})
	}()
	go func() {
		_, _ = b.Ask(context.Background(), tool.AskRequest{RequestID: "q-stop", Questions: json.RawMessage(`[]`)})
	}()
	waitFor(t, "两个 pending", 2*time.Second, func() bool { return len(b.Pending()) == 2 })
	b.CancelAll(defaultWorkerStopMsg, true)
	if got := b.Pending(); len(got) != 0 {
		t.Fatalf("CancelAll 后仍 pending: %+v", got)
	}
	newPerm := probe.byKind(EvPermissionResolved)[permBefore:]
	newQ := probe.byKind(EvQuestionResolved)[qBefore:]
	if len(newPerm) != 1 || len(newQ) != 1 {
		t.Fatalf("CancelAll resolved 事件数不符: perm=%d q=%d", len(newPerm), len(newQ))
	}
	for _, ev := range append(newPerm, newQ...) {
		if ev.Interaction == nil || !ev.Interaction.Interrupted {
			t.Fatalf("CancelAll resolved 应标记 interrupted: %+v", ev)
		}
		if ev.Interaction.Message != defaultWorkerStopMsg {
			t.Fatalf("CancelAll 消息不符: %q", ev.Interaction.Message)
		}
	}

	// 超时自动拒绝/取消：用短 TTL 触发真实计时器。
	probe2 := &brokerProbe{}
	bt := newInteractionBroker("w3", probe2.emit, probe2.onPending, nil)
	bt.ttl = 25 * time.Millisecond
	timeoutCh := make(chan tool.ApprovalDecision, 1)
	go func() {
		d, _ := bt.Approve(context.Background(), tool.ApprovalRequest{RequestID: "p-timeout", ToolName: "Bash"})
		timeoutCh <- d
	}()
	select {
	case d := <-timeoutCh:
		if d.Allow || !strings.Contains(d.Message, "超时") {
			t.Fatalf("超时审批应自动拒绝: %+v", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("超时审批未返回")
	}
	evs := probe2.byKind(EvPermissionResolved)
	if len(evs) != 1 || evs[0].Interaction == nil || !evs[0].Interaction.Timeout {
		t.Fatalf("超时 resolved 缺 timeout 标记: %+v", evs)
	}
}

// ── Router 集成：交互桥 / waiting_user / 取消 / 附件 ───────────────────────

type interactiveRuntime struct {
	meta        WorkerMeta
	scripts     []string // 当前 turn 的脚本: approve | ask | block | ""
	mu          sync.Mutex
	started     []string
	decisions   []tool.ApprovalDecision
	answers     []tool.AskDecision
	attachments [][]sessionapi.Attachment
	block       chan struct{}
	runCh       chan string
}

func (r *interactiveRuntime) nextScript(text string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started = append(r.started, text)
	script := ""
	if len(r.scripts) > 0 {
		script = r.scripts[0]
		r.scripts = r.scripts[1:]
	}
	return script
}

func (r *interactiveRuntime) RunStream(ctx context.Context, text string, emit func(sessionapi.Event)) (string, error) {
	return r.run(ctx, text, nil, emit)
}

func (r *interactiveRuntime) RunStreamInput(ctx context.Context, text string, attachments []sessionapi.Attachment, emit func(sessionapi.Event)) (string, error) {
	r.mu.Lock()
	r.attachments = append(r.attachments, attachments)
	r.mu.Unlock()
	return r.run(ctx, text, attachments, emit)
}

func (r *interactiveRuntime) run(ctx context.Context, text string, attachments []sessionapi.Attachment, emit func(sessionapi.Event)) (string, error) {
	script := r.nextScript(text)
	if r.runCh != nil {
		r.runCh <- text
	}
	switch script {
	case "approve":
		d, err := r.meta.Interactor.Approve(ctx, tool.ApprovalRequest{
			RequestID: "p-auto", ToolName: "Bash", Input: json.RawMessage(`{"command":"ls"}`),
			TurnID: "t1", ToolUseID: "tu1",
		})
		r.mu.Lock()
		r.decisions = append(r.decisions, d)
		r.mu.Unlock()
		if err != nil {
			return "", err
		}
	case "ask":
		d, err := r.meta.Interactor.Ask(ctx, tool.AskRequest{
			RequestID: "q-auto", Questions: json.RawMessage(`[{"question":"pick","options":[{"label":"A"}]}]`),
		})
		r.mu.Lock()
		r.answers = append(r.answers, d)
		r.mu.Unlock()
		if err != nil {
			return "", err
		}
	case "block":
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-r.block:
		}
	}
	emit(sessionapi.Event{Kind: sessionapi.EventDelta, Text: "reply:" + text})
	return "reply:" + text, nil
}

func (r *interactiveRuntime) Inject(messageID, text string) bool { return true }
func (r *interactiveRuntime) RemoveInjected(string) bool         { return false }
func (r *interactiveRuntime) ReclaimLeftovers() []InjectedLeftover {
	return nil
}
func (r *interactiveRuntime) Running() bool        { return false }
func (r *interactiveRuntime) WorktreePath() string { return "" }
func (r *interactiveRuntime) Summary() string      { return "" }
func (r *interactiveRuntime) Close()               {}

type interactiveFactory struct {
	mu      sync.Mutex
	scripts []string
	rts     map[string]*interactiveRuntime
	metaCh  chan WorkerMeta
}

func (f *interactiveFactory) NewRuntime(_ context.Context, meta WorkerMeta) (Runtime, error) {
	f.mu.Lock()
	rts := map[string]*interactiveRuntime{}
	// 复制脚本模板，每个 worker 有自己的顺序；测试通常单 worker。
	rt := &interactiveRuntime{meta: meta, scripts: append([]string(nil), f.scripts...), runCh: make(chan string, 16), block: make(chan struct{})}
	rts[meta.WorkerID] = rt
	f.rts[meta.WorkerID] = rt
	f.mu.Unlock()
	if f.metaCh != nil {
		f.metaCh <- meta
	}
	return rt, nil
}

func (f *interactiveFactory) get(workerID string) *interactiveRuntime {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rts[workerID]
}

func newInteractiveRouter(t *testing.T, stateDir string, scripts ...string) (*Router, *interactiveFactory) {
	t.Helper()
	admit := admission.NewController(admission.DefaultConfig())
	factory := &interactiveFactory{scripts: scripts, rts: map[string]*interactiveRuntime{}}
	cfg := DefaultConfig()
	cfg.Worktree = false
	r := NewRouter(cfg, admit, factory, nil, nil, nil)
	if stateDir != "" {
		r.SetStateDir(stateDir)
	}
	t.Cleanup(r.Stop)
	return r, factory
}

func TestRouterPermissionWaitingUserAlwaysAndQuestion(t *testing.T) {
	ctx := context.Background()
	r, factory := newInteractiveRouter(t, "", "approve", "approve", "ask")
	res, err := r.Submit(ctx, "s-int", IncomingMessage{ID: "m1", Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	wid := res.WorkerID
	waitFor(t, "waiting_user", 2*time.Second, func() bool {
		infos := r.ListWorkers("s-int")
		return len(infos) == 1 && infos[0].State == StateWaitingUser && infos[0].PendingCount == 1
	})
	// 交互请求/未决快照来自 worker，事件带 workerId/messageId。
	events, _, _, _, _ := r.StreamSnapshot("s-int", 0)
	var req SessionEvent
	for _, ev := range events {
		if ev.Kind == EvPermissionRequest {
			req = ev
		}
	}
	if req.Interaction == nil || req.Interaction.ID != "p-auto" || req.WorkerID != wid || req.MessageID != "m1" {
		t.Fatalf("权限请求事件不符: %+v", req)
	}
	if err := r.ResolveWorkerPermission("s-int", "p-auto", true, "ok", json.RawMessage(`{"command":"pwd"}`), true); err != nil {
		t.Fatalf("ResolveWorkerPermission: %v", err)
	}
	waitFor(t, "m1 idle", 2*time.Second, func() bool {
		infos := r.ListWorkers("s-int")
		return len(infos) == 1 && infos[0].State == StateIdle && infos[0].Turns == 1 && infos[0].PendingCount == 0
	})
	rt := factory.get(wid)
	rt.mu.Lock()
	d0 := rt.decisions[0]
	rt.mu.Unlock()
	if !d0.Allow || !d0.Always || string(d0.UpdatedInput) != `{"command":"pwd"}` {
		t.Fatalf("审批决议未送到工具调用: %+v", d0)
	}

	// 第二轮：always 规则应直接放行，不再挂起。
	res2, err := r.Submit(ctx, "s-int", IncomingMessage{ID: "m2", Text: "second", WorkerID: wid})
	if err != nil || res2.WorkerID != wid {
		t.Fatalf("second submit: %+v err=%v", res2, err)
	}
	waitFor(t, "m2 done", 2*time.Second, func() bool {
		infos := r.ListWorkers("s-int")
		return len(infos) == 1 && infos[0].State == StateIdle && infos[0].Turns == 2
	})
	rt.mu.Lock()
	if len(rt.decisions) != 2 || !rt.decisions[1].Allow {
		rt.mu.Unlock()
		t.Fatalf("always 第二轮未自动放行: %+v", rt.decisions)
	}
	rt.mu.Unlock()
	events, _, _, _, _ = r.StreamSnapshot("s-int", 0)
	permReq := 0
	for _, ev := range events {
		if ev.Kind == EvPermissionRequest {
			permReq++
		}
	}
	if permReq != 1 {
		t.Fatalf("always 后不应再产生权限请求事件, got %d", permReq)
	}

	// 第三轮：AskUserQuestion 等待/答复（包装对象拆成数组）。
	res3, err := r.Submit(ctx, "s-int", IncomingMessage{ID: "m3", Text: "third", WorkerID: wid})
	if err != nil {
		t.Fatal(err)
	}
	_ = res3
	waitFor(t, "question pending", 2*time.Second, func() bool {
		infos := r.ListWorkers("s-int")
		return len(infos) == 1 && infos[0].State == StateWaitingUser && infos[0].PendingCount == 1
	})
	if err := r.ResolveWorkerQuestion("s-int", "q-auto", json.RawMessage(`{"answers":[{"question":"pick","selected":["A"]}]}`), false, ""); err != nil {
		t.Fatalf("ResolveWorkerQuestion: %v", err)
	}
	waitFor(t, "m3 done", 2*time.Second, func() bool {
		infos := r.ListWorkers("s-int")
		return len(infos) == 1 && infos[0].State == StateIdle && infos[0].Turns == 3
	})
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.answers) != 1 || rt.answers[0].Cancelled || !strings.Contains(string(rt.answers[0].Answers), `"selected":["A"]`) {
		t.Fatalf("提问决议未送达: %+v", rt.answers[0])
	}
}

func TestRouterCancelWaitingUserAndInbox(t *testing.T) {
	ctx := context.Background()
	r, factory := newInteractiveRouter(t, "", "ask")
	res, err := r.Submit(ctx, "s-cancel", IncomingMessage{ID: "m1", Text: "wait ask"})
	if err != nil {
		t.Fatal(err)
	}
	wid := res.WorkerID
	waitFor(t, "waiting_user", 2*time.Second, func() bool {
		infos := r.ListWorkers("s-cancel")
		return len(infos) == 1 && infos[0].State == StateWaitingUser && infos[0].PendingCount == 1
	})
	// 排队一条消息，验证 CancelWorker 清账把 inbox 标记 cancelled。
	if _, err := r.Submit(ctx, "s-cancel", IncomingMessage{ID: "m2", Text: "queued next", WorkerID: wid, Delivery: "queue"}); err != nil {
		t.Fatal(err)
	}
	if err := r.CancelWorker("s-cancel", wid); err != nil {
		t.Fatalf("CancelWorker: %v", err)
	}
	infos := r.ListWorkers("s-cancel")
	if len(infos) != 1 || infos[0].State != StateStopped || infos[0].PendingCount != 0 {
		t.Fatalf("取消后 worker 状态不符: %+v", infos)
	}
	events, _, _, _, _ := r.StreamSnapshot("s-cancel", 0)
	var resolved *SessionEvent
	for i := range events {
		if events[i].Kind == EvQuestionResolved {
			resolved = &events[i]
		}
	}
	if resolved == nil || resolved.Interaction == nil || !resolved.Interaction.Interrupted || resolved.Interaction.Cancelled == nil || !*resolved.Interaction.Cancelled {
		t.Fatalf("取消 waiting_user 的未决提问应 interrupted+cancelled: %+v", resolved)
	}
	if e, ok := entryOf(r, "s-cancel", "m2"); !ok || e.State != MsgCancelled {
		t.Fatalf("排队消息应标记 cancelled: %+v ok=%v", e, ok)
	}
	_ = factory
}

func TestRouterAttachmentsForceNextTurnAndReachRuntimeInput(t *testing.T) {
	ctx := context.Background()
	admit := admission.NewController(admission.DefaultConfig())
	factory := &interactiveFactory{scripts: []string{"block", ""}, rts: map[string]*interactiveRuntime{}}
	cfg := DefaultConfig()
	cfg.Worktree = false
	r := NewRouter(cfg, admit, factory, nil, nil, nil)
	t.Cleanup(r.Stop)
	res, err := r.Submit(ctx, "s-att", IncomingMessage{ID: "m1", Text: "start"})
	if err != nil {
		t.Fatal(err)
	}
	var rt *interactiveRuntime
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rt = factory.get(res.WorkerID); rt != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if rt == nil {
		t.Fatal("runtime 未创建")
	}
	select {
	case <-rt.runCh:
	case <-time.After(2 * time.Second):
		t.Fatal("first turn 未开始")
	}
	atts := []sessionapi.Attachment{
		{Type: "image", Name: "shot.png", MimeType: "image/png", URL: "data:image/png;base64,AAAA"},
		{Type: "text", Name: "notes.txt", MimeType: "text/plain", Text: "hello"},
	}
	res2, err := r.Submit(ctx, "s-att", IncomingMessage{
		ID: "m2", Text: "", WorkerID: res.WorkerID, Attachments: atts,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Mode != ModeNextTurn {
		t.Fatalf("带附件消息应强制 next_turn (即使 worker 在跑), got %+v", res2)
	}
	close(rt.block) // 放行首轮
	waitFor(t, "两轮结束", 2*time.Second, func() bool {
		infos := r.ListWorkers("s-att")
		return len(infos) == 1 && infos[0].State == StateIdle && infos[0].Turns == 2
	})
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.started) != 2 || rt.started[0] != "start" || rt.started[1] != "" {
		t.Fatalf("turn 顺序/文本不符: %v", rt.started)
	}
	// 两次 turn 都走 RuntimeInput：首轮为空附件，第二轮带结构化附件。
	if len(rt.attachments) != 2 || len(rt.attachments[0]) != 0 || len(rt.attachments[1]) != 2 ||
		rt.attachments[1][0].URL == "" || rt.attachments[1][1].Text != "hello" {
		t.Fatalf("RuntimeInput 未收到结构化附件: %+v", rt.attachments)
	}
}

// ── 持久化与重启恢复 ─────────────────────────────────────────────────────────

func TestRouterPersistenceRecoveryThreadAndDismiss(t *testing.T) {
	ctx := context.Background()
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	r1, _ := newInteractiveRouter(t, dir1, "ask")
	res, err := r1.Submit(ctx, "s-rec", IncomingMessage{ID: "m1", Text: "原任务", ThreadID: "thread-A"})
	if err != nil {
		t.Fatal(err)
	}
	wid := res.WorkerID
	waitFor(t, "r1 waiting_user", 2*time.Second, func() bool {
		infos := r1.ListWorkers("s-rec")
		return len(infos) == 1 && infos[0].State == StateWaitingUser && infos[0].PendingCount == 1
	})
	src := r1.statePath("s-rec")
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("读取持久化快照失败: %v", err)
	}
	if !strings.Contains(string(raw), "thread-A") || !strings.Contains(string(raw), "q-auto") {
		t.Fatalf("快照应包含 thread 粘性映射与未决交互: %s", string(raw))
	}
	if err := os.WriteFile(filepath.Join(dir2, filepath.Base(src)), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	r1.Stop() // 模拟旧进程退出（dir2 已保存崩溃现场）

	admit := admission.NewController(admission.DefaultConfig())
	factory2 := &interactiveFactory{rts: map[string]*interactiveRuntime{}}
	cfg := DefaultConfig()
	cfg.Worktree = false
	r2 := NewRouter(cfg, admit, factory2, nil, nil, nil)
	r2.SetStateDir(dir2)
	t.Cleanup(r2.Stop)

	rec, err := r2.WorkerRecovery("s-rec")
	if err != nil || rec == nil || !rec.Interrupted {
		t.Fatalf("恢复现场缺失: rec=%+v err=%v", rec, err)
	}
	if len(rec.Turns) != 1 || rec.Turns[0].WorkerID != wid || rec.Turns[0].Text != "原任务" {
		t.Fatalf("恢复 turn 信息不符: %+v", rec.Turns)
	}
	infos := r2.ListWorkers("s-rec")
	if len(infos) != 1 || infos[0].State != StateIdle || infos[0].PendingCount != 0 {
		t.Fatalf("恢复后 worker 应 idle 且无未决交互: %+v", infos)
	}
	events, _, _, _, _ := r2.StreamSnapshot("s-rec", 0)
	var sawInterruptedTurn, sawInterruptedPending bool
	for _, ev := range events {
		if ev.Kind == EvTurnEnded && ev.Status == "interrupted" && ev.MessageID == "m1" {
			sawInterruptedTurn = true
		}
		if ev.Kind == EvQuestionResolved && ev.Interaction != nil && ev.Interaction.Interrupted && ev.Interaction.ID == "q-auto" {
			sawInterruptedPending = true
		}
	}
	if !sawInterruptedTurn || !sawInterruptedPending {
		t.Fatalf("恢复事件缺 interrupted 标记: turn=%v pending=%v events=%+v", sawInterruptedTurn, sawInterruptedPending, events)
	}

	// Thread 粘性映射跨重启：同一 threadId 应路由回原 worker。
	res2, err := r2.Submit(ctx, "s-rec", IncomingMessage{ID: "m2", Text: "继续", ThreadID: "thread-A"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.WorkerID != wid {
		t.Fatalf("thread-A 应粘住恢复后的 worker %s, got %s", wid, res2.WorkerID)
	}
	waitFor(t, "恢复后新 turn 完成", 2*time.Second, func() bool {
		infos := r2.ListWorkers("s-rec")
		return len(infos) == 1 && infos[0].State == StateIdle && infos[0].Turns == 2 && infos[0].PendingCount == 0
	})

	// Dismiss 后恢复现场消失且落盘。
	if err := r2.DismissWorkerRecovery("s-rec"); err != nil {
		t.Fatal(err)
	}
	if after, _ := r2.WorkerRecovery("s-rec"); after != nil {
		t.Fatalf("Dismiss 后仍返回恢复现场: %+v", after)
	}
	raw2, err := os.ReadFile(r2.statePath("s-rec"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw2), `"state":"interrupted"`) || !strings.Contains(string(raw2), "interrupted_acked") {
		t.Fatalf("Dismiss 未落盘为 acked: %s", string(raw2))
	}
}
