package sessionworker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// Worker 一名会话内 worker: 独立 runtime + 持久 FIFO inbox + 单 goroutine turn 循环。
//
// # 并发模型
//
// 一个 worker 同时只有一个 turn 在跑 (loop goroutine), inbox 是生产者
// (Router.Submit / steer 回收), loop 是唯一消费者。等待用 cond (不是 channel):
// 队列头插入 (steer 回收的消息塞回**最前**) 用 channel 会很别扭, cond + slice 直白。
//
// steer 不占队列: 它直接进 engine 的 InjectQueue, 账本状态 steered; turn 结束时
// Router 调 runtime.ReclaimLeftovers 把没消费的部分**按原序塞回队列头** ——
// "已受理的 steer 不随 turn 死亡"这条保证由这里兑现。
type Worker struct {
	ID        string
	SessionID string

	mu         sync.Mutex
	cond       *sync.Cond
	state      string
	inbox      []*LedgerEntry
	runtime    Runtime
	stopped    bool
	turns      int
	createdAt  time.Time
	lastAct    time.Time
	current    string // 当前 turn 的 messageID
	worktree   *WorktreeView
	touched    map[string]bool // 触及过的文件 (小写路径, 分类器用)
	summary    string          // 首条消息截断 (分类器用)
	rtFactory  RuntimeFactory
	modelAlias string
	broker     *interactionBroker

	// 取消: cancel 取消当前 turn 的 ctx; 之后 loop 退出
	turnCancel   context.CancelFunc
	cancelSource string

	// 回调 (构造时注入)
	onEvent   func(ev SessionEvent)
	onTurn    func(w *Worker, entry *LedgerEntry)
	onReclaim func(w *Worker, left []InjectedLeftover)
	// onState 状态上报 —— 账本由 Router 持有, worker 不经手 ledger 锁。
	// runTurn 里**不再直接改 entry.State** (entry 与 ledger 共享指针, 直接改会和
	// ledger.Get 的拷贝读竞争)。
	onState func(messageID, state string)
}

func newWorker(id, sessionID string, factory RuntimeFactory, onEvent func(SessionEvent)) *Worker {
	w := &Worker{
		ID:        id,
		SessionID: sessionID,
		state:     StateIdle,
		createdAt: time.Now(),
		lastAct:   time.Now(),
		touched:   map[string]bool{},
		rtFactory: factory,
		onEvent:   onEvent,
	}
	w.cond = sync.NewCond(&w.mu)
	w.broker = newInteractionBroker(id, w.emit, w.onPendingCount, w.currentMessageID)
	return w
}

// currentMessageID 当前 turn 的消息 id (交互事件归属用)。
func (w *Worker) currentMessageID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.current
}

// onPendingCount 未决交互数变化时维护 waiting_user ↔ running。
// 只在有 pending 时把 running 推成 waiting_user; 清零时仅当仍在等待才恢复。
func (w *Worker) onPendingCount(n int) {
	w.mu.Lock()
	if !w.stopped {
		if n > 0 && w.state == StateRunning {
			w.state = StateWaitingUser
			w.lastAct = time.Now()
		} else if n == 0 && w.state == StateWaitingUser {
			w.state = StateRunning
			w.lastAct = time.Now()
		}
	}
	w.mu.Unlock()
	w.cond.Broadcast()
}

// ResolvePermission / ResolveQuestion / Pending 交互决议入口。
func (w *Worker) ResolvePermission(id string, allow bool, message string, updatedInput json.RawMessage, always bool) error {
	if w.broker == nil {
		return fmt.Errorf("%w: 本 worker 未启用交互桥", sessionapi.ErrWorkerInteractionNotPending)
	}
	return w.broker.ResolvePermission(id, allow, message, updatedInput, always)
}

func (w *Worker) ResolveQuestion(id string, answers json.RawMessage, cancelled bool, message string) error {
	if w.broker == nil {
		return fmt.Errorf("%w: 本 worker 未启用交互桥", sessionapi.ErrWorkerInteractionNotPending)
	}
	return w.broker.ResolveQuestion(id, answers, cancelled, message)
}

func (w *Worker) Pending() []sessionapi.WorkerInteraction {
	if w.broker == nil {
		return nil
	}
	return w.broker.Pending()
}

// State 当前状态。
func (w *Worker) State() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state
}

// setState 状态迁移 + 广播 (等在 cond 上的判定可能依赖状态)。
func (w *Worker) setState(s string) {
	w.mu.Lock()
	w.state = s
	w.lastAct = time.Now()
	w.mu.Unlock()
	w.cond.Broadcast()
}

// Append 把消息追加到 inbox 尾 (FIFO)。worker idle 时 loop 会立即取走。
func (w *Worker) Append(e *LedgerEntry) {
	w.mu.Lock()
	w.inbox = append(w.inbox, e)
	w.mu.Unlock()
	w.cond.Broadcast()
}

// Prepend 把消息塞回 inbox 头 (steer 回收)。保持原序: 调用方按 [旧→新] 传入。
func (w *Worker) Prepend(entries []*LedgerEntry) {
	if len(entries) == 0 {
		return
	}
	w.mu.Lock()
	w.inbox = append(append([]*LedgerEntry{}, entries...), w.inbox...)
	w.mu.Unlock()
	w.cond.Broadcast()
}

// InboxLen inbox 深度 (监控面)。
func (w *Worker) InboxLen() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.inbox)
}

// RemoveFromInbox 按 messageID 摘掉一条 (消息取消)。true = 摘到了。
func (w *Worker) RemoveFromInbox(messageID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, e := range w.inbox {
		if e.MessageID == messageID {
			w.inbox = append(w.inbox[:i], w.inbox[i+1:]...)
			return true
		}
	}
	return false
}

// Stop 停掉 worker: 取消当前 turn, 状态 stopped, loop 退出。
func (w *Worker) Stop() { w.StopWithSource("user_abort") }

// StopWithSource stops the worker and records the cancellation source so the
// settled callback can classify user_abort / goal_cancel / handoff_cancel.
func (w *Worker) StopWithSource(source string) {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return
	}
	w.stopped = true
	w.cancelSource = source
	cancel := w.turnCancel
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if w.broker != nil {
		w.broker.Close()
	}
	w.setState(StateStopped)
}

// CancelCurrentTurn cancels the in-flight turn without stopping the worker.
func (w *Worker) CancelCurrentTurn(source string) bool {
	w.mu.Lock()
	cancel := w.turnCancel
	if cancel == nil {
		w.mu.Unlock()
		return false
	}
	w.cancelSource = source
	w.mu.Unlock()
	cancel()
	return true
}

func (w *Worker) takeCancelSource() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	src := w.cancelSource
	w.cancelSource = ""
	return src
}

// handoffActive 判断 worker 是否仍有在途工作（活跃 turn / 待消费 inbox /
// 需要用户处理的交互）。已停止且队列清空的 worker 不算活跃。
func (w *Worker) handoffActive() bool {
	w.mu.Lock()
	active := w.current != "" || len(w.inbox) > 0
	state := w.state
	w.mu.Unlock()
	if active {
		return true
	}
	switch state {
	case StateRunning, StateQueued, StateWaitingResource, StateWaitingUser:
		return true
	}
	if w.broker != nil && len(w.Pending()) > 0 {
		return true
	}
	return false
}

// Stopped .
func (w *Worker) Stopped() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stopped
}

// TouchedFiles 触及文件清单 (拷贝)。
func (w *Worker) TouchedFiles() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.touched))
	for f := range w.touched {
		out = append(out, f)
	}
	return out
}

// Summary 最近动态一句话。
func (w *Worker) Summary() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.summary
}

// SetWorktree 登记 worktree 视图。
func (w *Worker) SetWorktree(v *WorktreeView) {
	w.mu.Lock()
	w.worktree = v
	w.mu.Unlock()
}

// Worktree 视图拷贝。
func (w *Worker) Worktree() *WorktreeView {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.worktree == nil {
		return nil
	}
	cp := *w.worktree
	return &cp
}

// noteTouched 从工具输入里收集文件路径 (分类器亲和用)。封顶 50。
func (w *Worker) noteTouched(input string) {
	paths := extractPaths(input)
	if len(paths) == 0 {
		return
	}
	w.mu.Lock()
	for _, p := range paths {
		w.touched[p] = true
	}
	if len(w.touched) > 50 {
		// 简单淘汰: map 遍历序随机, 但这里只超一点点, 截断够用
		n := 0
		for k := range w.touched {
			if n >= 30 {
				delete(w.touched, k)
			}
			n++
		}
	}
	w.mu.Unlock()
}

// runLoop turn 循环: 取队首 → 等槽 → 跑 → 回收 → 循环。Stop 后退出。
// 槽位申请在 Router/loop 边界做 (见 runTurn) —— 排队等槽时 state=queued,
// **不占** running 语义, steer 仍可注入 (engine 还没起, Inject 会失败, 回落 inbox)。
func (w *Worker) runLoop(ctx context.Context, admit admitFunc) {
	for {
		w.mu.Lock()
		for !w.stopped && len(w.inbox) == 0 {
			if w.state != StateIdle {
				w.state = StateIdle
			}
			w.cond.Wait()
		}
		if w.stopped {
			w.mu.Unlock()
			return
		}
		entry := w.inbox[0]
		w.inbox = w.inbox[1:]
		w.current = entry.MessageID
		w.mu.Unlock()

		w.runTurn(ctx, admit, entry)

		w.mu.Lock()
		w.current = ""
		w.mu.Unlock()
	}
}

// admitFunc 槽位申请抽象 (避免 Worker import admission —— 类型在 Router 层接)。
type admitFunc func(ctx context.Context, workerID string) (release func(), queued func(), err error)

// runTurn 一轮: 建 runtime → 等槽 → RunStream → 回收 steer 残余 → 收尾事件。
func (w *Worker) runTurn(ctx context.Context, admit admitFunc, entry *LedgerEntry) {
	settled := false
	outcome := "error"
	status := "failed"
	errText := ""
	modelCalls := 0
	var tokens int64
	var cancelSource string
	var toolCalls int
	toolHasher := sha256.New()
	toolDigest := func() string {
		if toolCalls == 0 {
			return ""
		}
		return hex.EncodeToString(toolHasher.Sum(nil))
	}

	finish := func() {
		if settled {
			return
		}
		settled = true
		w.emit(SessionEvent{Kind: EvTurnEnded, WorkerID: w.ID, MessageID: entry.MessageID,
			Status: status, Error: errText, At: time.Now()})
		emitTurnSettled(WorkerTurnSettled{
			SessionID: w.SessionID, WorkerID: w.ID, MessageID: entry.MessageID,
			TurnKey: entry.TurnKey, Source: entry.Source, Outcome: outcome,
			Status: status, Error: errText, CancelSource: cancelSource,
			ModelCalls: modelCalls, Tokens: tokens, ToolCalls: toolCalls, ToolDigest: toolDigest(), At: time.Now(),
		})
	}
	defer func() {
		if r := recover(); r != nil {
			errText = fmt.Sprintf("worker panic: %v", r)
			outcome = "error"
			status = "failed"
			w.setEntryState(entry, MsgFailed)
			w.emit(SessionEvent{Kind: EvError, WorkerID: w.ID, MessageID: entry.MessageID,
				Error: errText, At: time.Now()})
		}
		finish()
	}()

	w.mu.Lock()
	w.cancelSource = ""
	w.mu.Unlock()

	w.setState(StateWaitingResource)
	rt, err := w.ensureRuntime(ctx)
	if err != nil {
		w.setEntryState(entry, MsgFailed)
		errText = "建 runtime 失败: " + err.Error()
		outcome = "admission_failed"
		w.emit(SessionEvent{Kind: EvError, WorkerID: w.ID, MessageID: entry.MessageID,
			Error: errText, At: time.Now()})
		return
	}
	if w.onTurn != nil {
		w.onTurn(w, entry)
	}

	w.setState(StateQueued)
	release, _, err := admit(ctx, w.ID)
	if err != nil {
		w.setEntryState(entry, MsgFailed)
		// Goal turns must not be auto-requeued: the goal controller retries with
		// a new deterministic TurnKey; keeping the old entry would double-run.
		if entry.Source != "goal" {
			w.Prepend([]*LedgerEntry{entry})
		}
		errText = "等槽取消: " + err.Error()
		outcome = "admission_failed"
		w.emit(SessionEvent{Kind: EvError, WorkerID: w.ID, MessageID: entry.MessageID,
			Error: errText, At: time.Now()})
		return
	}
	defer release()

	w.setState(StateRunning)
	w.setEntryState(entry, MsgDelivered)
	w.mu.Lock()
	w.turns++
	if w.summary == "" {
		r := []rune(entry.Text)
		if len(r) > 80 {
			r = r[:80]
		}
		w.summary = string(r)
	}
	w.mu.Unlock()

	turnCtx, cancel := context.WithCancel(ctx)
	turnCtx = WithTurnMeta(turnCtx, TurnMeta{
		Source: entry.Source, TurnKey: entry.TurnKey, Budget: entry.ExplicitBudget, WorkerID: w.ID,
	})
	w.mu.Lock()
	w.turnCancel = cancel
	w.mu.Unlock()
	defer func() {
		cancel()
		w.mu.Lock()
		w.turnCancel = nil
		w.mu.Unlock()
	}()

	w.emit(SessionEvent{Kind: EvTurnStarted, WorkerID: w.ID, MessageID: entry.MessageID, At: time.Now()})

	emit := func(ev sessionapi.Event) {
		se := SessionEvent{
			WorkerID: w.ID, MessageID: entry.MessageID, At: ev.At,
			Text: ev.Text, Tool: ev.Tool, Input: ev.Input, Result: ev.Result,
			Status: ev.Status, Error: ev.Error,
		}
		switch ev.Kind {
		case sessionapi.EventDelta:
			se.Kind = EvDelta
		case sessionapi.EventThinking:
			se.Kind = EvThinking
		case sessionapi.EventToolStart:
			se.Kind = EvToolStart
			w.noteTouched(ev.Input)
			toolCalls++
			_, _ = fmt.Fprintf(toolHasher, "use|%s|%s\n", ev.Tool, ev.Input)
		case sessionapi.EventToolDone:
			se.Kind = EvToolDone
			_, _ = fmt.Fprintf(toolHasher, "res|%s\n", ev.Result)
		case sessionapi.EventError:
			se.Kind = EvError
		default:
			return
		}
		w.emit(se)
	}

	var (
		reply  string
		runErr error
	)
	if ri, ok := rt.(RuntimeInput); ok {
		reply, runErr = ri.RunStreamInput(turnCtx, entry.Text, entry.Attachments, emit)
	} else {
		reply, runErr = rt.RunStream(turnCtx, entry.Text, emit)
	}
	_ = reply
	modelCalls = 1
	if tr, ok := rt.(interface{ LastTurnTokens() int64 }); ok {
		tokens = tr.LastTurnTokens()
	}

	if w.broker != nil {
		w.broker.CancelAll("turn 已结束, 未决交互已取消", true)
	}

	left := rt.ReclaimLeftovers()
	if len(left) > 0 && w.onReclaim != nil {
		w.onReclaim(w, left)
	}

	cancelSource = w.takeCancelSource()
	cancelled := turnCtx.Err() != nil || cancelSource != ""
	if cancelled {
		status = "cancelled"
		errText = errString(runErr)
		switch cancelSource {
		case "handoff":
			outcome = "handoff_cancel"
		case "goal":
			outcome = "goal_cancel"
		default:
			outcome = "user_abort"
			if cancelSource == "" {
				cancelSource = "user_abort"
			}
		}
	} else if runErr != nil {
		status = "failed"
		outcome = "error"
		errText = errString(runErr)
		lowerErr := strings.ToLower(errText)
		if strings.Contains(lowerErr, "max_turns") || strings.Contains(lowerErr, "max tokens") ||
			strings.Contains(lowerErr, "max_tokens") || strings.Contains(lowerErr, "budget_exhausted") ||
			strings.Contains(lowerErr, "wall_timeout") || strings.Contains(lowerErr, "wall timeout") ||
			strings.Contains(lowerErr, "turn_timeout") || strings.Contains(lowerErr, "turn timeout") {
			outcome = "slice_budget_exhausted"
			status = "completed"
		}
	} else {
		status = "completed"
		outcome = "completed"
	}
	if status == "completed" || status == "cancelled" {
		w.setEntryState(entry, MsgDone)
	} else {
		w.setEntryState(entry, MsgFailed)
	}
}

// setEntryState 经回调上报账本; 无回调 (裸测) 时本 worker 独占总权, 直接改。
func (w *Worker) setEntryState(entry *LedgerEntry, state string) {
	if w.onState != nil {
		w.onState(entry.MessageID, state)
		return
	}
	entry.State = state
	entry.UpdatedAt = time.Now()
}

// ensureRuntime 惰性建 runtime (worktree 需要等 Manager.Ensure 在 Router 侧先跑完;
// 这里只处理"runtime 还没建"的情况)。
func (w *Worker) ensureRuntime(ctx context.Context) (Runtime, error) {
	w.mu.Lock()
	if w.runtime != nil {
		rt := w.runtime
		w.mu.Unlock()
		return rt, nil
	}
	factory := w.rtFactory
	meta := WorkerMeta{WorkerID: w.ID, SessionID: w.SessionID, ModelAlias: w.modelAlias}
	if w.broker != nil {
		meta.Interactor = w.broker
		meta.Confirmation = w.broker
	}
	wt := w.worktree
	w.mu.Unlock()
	if wt != nil {
		meta.WorktreePath = wt.Path
	}
	if factory == nil {
		return nil, nil // 测试可注入假 runtime
	}
	rt, err := factory.NewRuntime(ctx, meta)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.runtime = rt
	w.mu.Unlock()
	return rt, nil
}

// InjectSteer 往正在跑的 turn 注入 steer 消息。
func (w *Worker) InjectSteer(messageID, text string) bool {
	w.mu.Lock()
	rt := w.runtime
	stopped := w.stopped
	state := w.state
	w.mu.Unlock()
	if stopped || rt == nil {
		return false
	}
	// queued / waiting_resource: 引擎还没起, Inject 必失败 —— 调用方回落 inbox
	if state == StateQueued || state == StateWaitingResource {
		return false
	}
	return rt.Inject(messageID, text)
}

// RemoveSteered 取消一条还在 InjectQueue 里的 steer。
func (w *Worker) RemoveSteered(messageID string) bool {
	w.mu.Lock()
	rt := w.runtime
	w.mu.Unlock()
	if rt == nil {
		return false
	}
	return rt.RemoveInjected(messageID)
}

// ReclaimNow 主动回收 (runTurn 已收, 这里供外部兜底, 幂等)。
func (w *Worker) ReclaimNow() []InjectedLeftover {
	w.mu.Lock()
	rt := w.runtime
	w.mu.Unlock()
	if rt == nil {
		return nil
	}
	return rt.ReclaimLeftovers()
}

func (w *Worker) emit(ev SessionEvent) {
	ev.SessionID = w.SessionID
	if w.onEvent != nil {
		w.onEvent(ev)
	}
}

func errString(e error) string {
	if e == nil {
		return ""
	}
	return e.Error()
}

// info 监控面快照。
func (w *Worker) info() WorkerInfo {
	w.mu.Lock()
	in := WorkerInfo{
		WorkerID:    w.ID,
		SessionID:   w.SessionID,
		State:       w.state,
		CreatedAt:   w.createdAt,
		LastActive:  w.lastAct,
		Turns:       w.turns,
		InboxLen:    len(w.inbox),
		CurrentMsg:  w.current,
		TouchedFile: len(w.touched),
		ModelAlias:  w.modelAlias,
	}
	if w.worktree != nil {
		cp := *w.worktree
		in.Worktree = &cp
	}
	w.mu.Unlock()
	// 先放 w.mu 再拿 broker.mu: broker 路径里有回调会拿 w.mu, 锁序必须单向。
	if w.broker != nil {
		in.Pending = w.broker.Pending()
		in.PendingCount = len(in.Pending)
	}
	return in
}

var _ = strings.TrimSpace // 保留: 后续摘要截断可能用到
