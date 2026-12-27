package sessionworker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/tool"
)

// interactions.go — bunny worker 的权限审批 / AskUserQuestion 交互桥。
//
// 与 RC 的 PendingBroker 语义对齐，但不依赖 remotecontrol (feishu 侧会形成
// 循环依赖)，也不落 RC 的 state.json：每个 worker 自己持有一个 broker，pending
// 只活在这次 turn 里。进程重启无法恢复已断掉的 in-process 工具调用，恢复逻辑
// (persist.go) 会把未决交互明确标成 interrupted 而不是假装还能继续等。

const (
	interactionKindPermission = "permission"
	interactionKindQuestion   = "question"

	defaultInteractionTTL  = 15 * time.Minute
	interactionRecentCap   = 1000
	maxInteractionMsgRunes = 2000

	defaultPermDenyMsg    = "用户拒绝了该操作"
	defaultPermTimeoutMsg = "权限审批超时，已自动拒绝"
	defaultPermCancelMsg  = "权限审批已取消"
	defaultAskTimeoutMsg  = "提问超时未回答，已自动取消"
	defaultAskCancelMsg   = "用户取消了提问或提问超时"
	defaultWorkerStopMsg  = "worker 已停止，未决交互已取消"
)

var interactionIDSeq atomic.Uint64

type interactionEntry struct {
	key       string
	kind      string
	item      sessionapi.WorkerInteraction
	messageID string
	waiters   map[chan interactionOutcome]struct{}
	timer     *time.Timer
	resolved  bool
}

type interactionOutcome struct {
	allow        bool
	message      string
	updatedInput json.RawMessage
	always       bool
	answers      json.RawMessage
	cancelled    bool
	timeout      bool
	interrupted  bool
}

// interactionBroker 是单个 worker 的交互桥，同时实现 tool.Interactor 与
// tool.ConfirmationChecker。所有 active/recent/allow 状态由 mu 保护；emit 与
// onPendingChange 回调一律在释放 mu 之后调用，避免和 Worker.mu 形成锁序反转。
type interactionBroker struct {
	workerID string
	ttl      time.Duration
	now      func() time.Time

	mu          sync.Mutex
	closed      bool
	active      map[string]*interactionEntry
	recent      map[string]interactionOutcome
	recentOrder []string
	recentHead  int
	allow       map[string]bool

	currentMessageID func() string
	emit             func(SessionEvent)
	onPendingChange  func(int)
}

var (
	_ tool.Interactor          = (*interactionBroker)(nil)
	_ tool.ConfirmationChecker = (*interactionBroker)(nil)
)

func newInteractionBroker(workerID string, emit func(SessionEvent), onPendingChange func(int), currentMessageID func() string) *interactionBroker {
	return &interactionBroker{
		workerID:         workerID,
		ttl:              defaultInteractionTTL,
		now:              time.Now,
		active:           map[string]*interactionEntry{},
		recent:           map[string]interactionOutcome{},
		recentOrder:      make([]string, interactionRecentCap),
		allow:            map[string]bool{},
		emit:             emit,
		onPendingChange:  onPendingChange,
		currentMessageID: currentMessageID,
	}
}

func (b *interactionBroker) nextID(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano(), interactionIDSeq.Add(1))
}

func interactionKey(kind, id string) string { return kind + ":" + id }

func (b *interactionBroker) msgID() string {
	if b.currentMessageID == nil {
		return ""
	}
	return b.currentMessageID()
}

func (b *interactionBroker) isSelfBridgeTool(toolName string) bool {
	switch toolName {
	case "mcp__rc__ask_user_question", "rc__ask_user_question",
		"mcp__rc__permission_prompt", "rc__permission_prompt":
		return true
	}
	return false
}

// IsConfirmed 让 engine 的 NeedsConfirmation 同步闸直接复用本会话的 always 规则。
func (b *interactionBroker) IsConfirmed(toolName string, _ json.RawMessage) bool {
	if toolName == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.allow[toolName]
}

func (b *interactionBroker) isAllowedLocked(toolName string) bool {
	return toolName != "" && b.allow[toolName]
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

func cloneInteraction(in sessionapi.WorkerInteraction) *sessionapi.WorkerInteraction {
	out := in
	out.Input = cloneRaw(in.Input)
	out.Questions = cloneRaw(in.Questions)
	out.UpdatedInput = cloneRaw(in.UpdatedInput)
	out.Answers = cloneRaw(in.Answers)
	if in.Allow != nil {
		v := *in.Allow
		out.Allow = &v
	}
	if in.Always != nil {
		v := *in.Always
		out.Always = &v
	}
	if in.Cancelled != nil {
		v := *in.Cancelled
		out.Cancelled = &v
	}
	return &out
}

func boolPtr(v bool) *bool { return &v }

func truncateInteractionMessage(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxInteractionMsgRunes {
		return s
	}
	return string(r[:maxInteractionMsgRunes])
}

func cloneOutcome(out interactionOutcome) interactionOutcome {
	out.updatedInput = cloneRaw(out.updatedInput)
	out.answers = cloneRaw(out.answers)
	return out
}

func (b *interactionBroker) cacheRecentLocked(key string, out interactionOutcome) {
	if _, exists := b.recent[key]; !exists {
		if old := b.recentOrder[b.recentHead]; old != "" {
			delete(b.recent, old)
		}
		b.recentOrder[b.recentHead] = key
		b.recentHead = (b.recentHead + 1) % interactionRecentCap
	}
	b.recent[key] = cloneOutcome(out)
}

func (b *interactionBroker) armTimerLocked(e *interactionEntry) {
	rem := e.item.ExpiresAt.Sub(b.now())
	if rem < 0 {
		rem = 0
	}
	key := e.key
	e.timer = time.AfterFunc(rem, func() {
		b.mu.Lock()
		if b.closed || b.active[key] != e || e.resolved {
			b.mu.Unlock()
			return
		}
		if !b.now().Before(e.item.ExpiresAt) {
			b.mu.Unlock()
			b.expireKey(key)
			return
		}
		b.armTimerLocked(e)
		b.mu.Unlock()
	})
}

func (b *interactionBroker) pendingCountLocked() int { return len(b.active) }

func (b *interactionBroker) notifyPending() {
	if b.onPendingChange == nil {
		return
	}
	b.mu.Lock()
	n := 0
	if !b.closed {
		n = b.pendingCountLocked()
	}
	b.mu.Unlock()
	b.onPendingChange(n)
}

func (b *interactionBroker) emitEvent(ev SessionEvent) {
	if b.emit != nil {
		b.emit(ev)
	}
}

func (b *interactionBroker) resolvedEvent(e *interactionEntry, out interactionOutcome) SessionEvent {
	p := sessionapi.WorkerInteraction{
		ID:           e.item.ID,
		Kind:         e.kind,
		ToolName:     e.item.ToolName,
		TurnID:       e.item.TurnID,
		ToolUseID:    e.item.ToolUseID,
		Message:      out.message,
		UpdatedInput: cloneRaw(out.updatedInput),
		Answers:      cloneRaw(out.answers),
		Timeout:      out.timeout,
		Interrupted:  out.interrupted,
	}
	if e.kind == interactionKindPermission {
		p.Allow = boolPtr(out.allow)
		p.Always = boolPtr(out.always)
	} else {
		p.Cancelled = boolPtr(out.cancelled)
		if len(p.Answers) == 0 && out.cancelled {
			p.Answers = json.RawMessage("[]")
		}
	}
	// 附带请求归属字段，客户端可据此把决议关联回具体调用。
	p.CreatedAt = e.item.CreatedAt
	p.ExpiresAt = e.item.ExpiresAt
	p.Reason = e.item.Reason
	p.Subagent = e.item.Subagent
	p.ParentToolUseID = e.item.ParentToolUseID
	return SessionEvent{
		Kind:        interactionResolvedKind(e.kind),
		WorkerID:    b.workerID,
		MessageID:   e.messageID,
		Interaction: cloneInteraction(p),
		At:          b.now(),
	}
}

func interactionRequestKind(kind string) string {
	if kind == interactionKindQuestion {
		return EvQuestionRequest
	}
	return EvPermissionRequest
}

func interactionResolvedKind(kind string) string {
	if kind == interactionKindQuestion {
		return EvQuestionResolved
	}
	return EvPermissionResolved
}

func (b *interactionBroker) requestEvent(e *interactionEntry) SessionEvent {
	return SessionEvent{
		Kind:        interactionRequestKind(e.kind),
		WorkerID:    b.workerID,
		MessageID:   e.messageID,
		Interaction: cloneInteraction(e.item),
		At:          e.item.CreatedAt,
	}
}

// takeEntryLocked 停止计时、移出 active、缓存决议并摘走全部等待者 (缓冲 1，不阻塞)。
// 它刻意不在这里唤醒等待者: 调用方必须先释放 mu、广播 resolved 事件并更新 pending
// 计数，再调用 wakeWaiters。否则等待中的 Approve/Ask 可能先返回，外部观察者拿到
// 决议结果时规范 resolved 事件还没进事件流 (超时路径尤其容易撞上这个竞态)。
func (b *interactionBroker) takeEntryLocked(e *interactionEntry, out interactionOutcome) map[chan interactionOutcome]struct{} {
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	e.resolved = true
	delete(b.active, e.key)
	b.cacheRecentLocked(e.key, out)
	waiters := e.waiters
	e.waiters = nil
	return waiters
}

// wakeWaiters 把已决议结果投递给等待者 (非阻塞: 每个 channel 缓冲 1)。
func wakeWaiters(waiters map[chan interactionOutcome]struct{}, out interactionOutcome) {
	for ch := range waiters {
		select {
		case ch <- cloneOutcome(out):
		default:
		}
	}
}

func (b *interactionBroker) expireKey(key string) {
	b.mu.Lock()
	e, ok := b.active[key]
	if !ok || e.resolved || b.closed {
		b.mu.Unlock()
		return
	}
	var out interactionOutcome
	if e.kind == interactionKindQuestion {
		out = interactionOutcome{cancelled: true, message: defaultAskTimeoutMsg, timeout: true, answers: json.RawMessage("[]")}
	} else {
		out = interactionOutcome{allow: false, message: defaultPermTimeoutMsg, timeout: true}
	}
	waiters := b.takeEntryLocked(e, out)
	n := b.pendingCountLocked()
	ev := b.resolvedEvent(e, out)
	b.mu.Unlock()
	b.emitEvent(ev)
	b.notifyPendingWith(n)
	wakeWaiters(waiters, out)
}

func (b *interactionBroker) notifyPendingWith(n int) {
	if b.onPendingChange != nil {
		b.onPendingChange(n)
	}
}

func approvalDecisionOf(out interactionOutcome) tool.ApprovalDecision {
	if out.allow {
		return tool.ApprovalDecision{
			Allow:        true,
			UpdatedInput: cloneRaw(out.updatedInput),
			Always:       out.always,
		}
	}
	msg := out.message
	if msg == "" {
		msg = defaultPermDenyMsg
	}
	return tool.ApprovalDecision{Allow: false, Message: truncateInteractionMessage(msg)}
}

func askDecisionOf(out interactionOutcome) tool.AskDecision {
	if !out.cancelled && out.allow {
		ans := cloneRaw(out.answers)
		if len(ans) == 0 {
			ans = json.RawMessage("[]")
		}
		return tool.AskDecision{Answers: ans}
	}
	msg := out.message
	if msg == "" {
		msg = defaultAskCancelMsg
	}
	return tool.AskDecision{Cancelled: true, Message: truncateInteractionMessage(msg)}
}

func (b *interactionBroker) Approve(ctx context.Context, req tool.ApprovalRequest) (tool.ApprovalDecision, error) {
	if b.isSelfBridgeTool(req.ToolName) {
		return tool.ApprovalDecision{Allow: true}, nil
	}
	b.mu.Lock()
	allowed := b.isAllowedLocked(req.ToolName)
	b.mu.Unlock()
	if allowed {
		return tool.ApprovalDecision{Allow: true}, nil
	}
	if strings.TrimSpace(req.ToolName) == "" {
		return tool.ApprovalDecision{Allow: false, Message: "权限审批缺少工具名"}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	id := strings.TrimSpace(req.RequestID)
	if id == "" {
		id = b.nextID("perm")
	}
	key := interactionKey(interactionKindPermission, id)
	var event *SessionEvent
	var waitCh chan interactionOutcome

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return tool.ApprovalDecision{Allow: false, Message: defaultPermCancelMsg}, fmt.Errorf("worker interaction broker closed")
	}
	if out, ok := b.recent[key]; ok {
		b.mu.Unlock()
		return approvalDecisionOf(out), nil
	}
	e, ok := b.active[key]
	if !ok {
		now := b.now()
		input := cloneRaw(req.Input)
		if len(input) == 0 || !json.Valid(input) {
			input = json.RawMessage(`{}`)
		}
		item := sessionapi.WorkerInteraction{
			ID:              id,
			Kind:            interactionKindPermission,
			CreatedAt:       now,
			ExpiresAt:       now.Add(b.ttl),
			ToolName:        req.ToolName,
			Input:           input,
			TurnID:          req.TurnID,
			ToolUseID:       req.ToolUseID,
			Reason:          req.Reason,
			Subagent:        req.Subagent,
			ParentToolUseID: req.ParentToolUseID,
		}
		e = &interactionEntry{
			key:       key,
			kind:      interactionKindPermission,
			item:      item,
			messageID: b.msgID(),
			waiters:   map[chan interactionOutcome]struct{}{},
		}
		b.active[key] = e
		b.armTimerLocked(e)
		ev := b.requestEvent(e)
		event = &ev
	}
	waitCh = make(chan interactionOutcome, 1)
	e.waiters[waitCh] = struct{}{}
	n := b.pendingCountLocked()
	b.mu.Unlock()

	if event != nil {
		b.emitEvent(*event)
		b.notifyPendingWith(n)
	}
	select {
	case out := <-waitCh:
		return approvalDecisionOf(out), nil
	case <-ctx.Done():
		// 等待方取消：把未决项收敛成明确的 deny，不能让它挂在卡片上直到 15min 超时。
		out, changed := b.cancelKey(key, defaultPermCancelMsg, true)
		_ = out
		if changed {
			b.notifyPending()
		}
		return tool.ApprovalDecision{Allow: false, Message: defaultPermCancelMsg}, ctx.Err()
	}
}

func (b *interactionBroker) Ask(ctx context.Context, req tool.AskRequest) (tool.AskDecision, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(req.RequestID)
	if id == "" {
		id = b.nextID("ask")
	}
	key := interactionKey(interactionKindQuestion, id)
	var event *SessionEvent
	var waitCh chan interactionOutcome

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return tool.AskDecision{Cancelled: true, Message: defaultAskCancelMsg}, fmt.Errorf("worker interaction broker closed")
	}
	if out, ok := b.recent[key]; ok {
		b.mu.Unlock()
		return askDecisionOf(out), nil
	}
	e, ok := b.active[key]
	if !ok {
		now := b.now()
		questions := cloneRaw(req.Questions)
		if len(questions) == 0 || !json.Valid(questions) {
			questions = json.RawMessage("[]")
		}
		item := sessionapi.WorkerInteraction{
			ID:        id,
			Kind:      interactionKindQuestion,
			CreatedAt: now,
			ExpiresAt: now.Add(b.ttl),
			Questions: questions,
			TurnID:    req.TurnID,
			ToolUseID: req.ToolUseID,
		}
		e = &interactionEntry{
			key:       key,
			kind:      interactionKindQuestion,
			item:      item,
			messageID: b.msgID(),
			waiters:   map[chan interactionOutcome]struct{}{},
		}
		b.active[key] = e
		b.armTimerLocked(e)
		ev := b.requestEvent(e)
		event = &ev
	}
	waitCh = make(chan interactionOutcome, 1)
	e.waiters[waitCh] = struct{}{}
	n := b.pendingCountLocked()
	b.mu.Unlock()

	if event != nil {
		b.emitEvent(*event)
		b.notifyPendingWith(n)
	}
	select {
	case out := <-waitCh:
		return askDecisionOf(out), nil
	case <-ctx.Done():
		_, changed := b.cancelKey(key, defaultAskCancelMsg, true)
		if changed {
			b.notifyPending()
		}
		return tool.AskDecision{Cancelled: true, Message: defaultAskCancelMsg}, ctx.Err()
	}
}

// cancelKey 移除单个长等待项，广播 resolved(interrupted/timeout) 并返回是否确实取消。
func (b *interactionBroker) cancelKey(key, reason string, interrupted bool) (interactionOutcome, bool) {
	b.mu.Lock()
	e, ok := b.active[key]
	if !ok || e.resolved {
		b.mu.Unlock()
		return interactionOutcome{}, false
	}
	var out interactionOutcome
	if e.kind == interactionKindQuestion {
		msg := truncateInteractionMessage(reason)
		if msg == "" {
			msg = defaultAskCancelMsg
		}
		out = interactionOutcome{cancelled: true, message: msg, timeout: !interrupted, interrupted: interrupted, answers: json.RawMessage("[]")}
	} else {
		msg := truncateInteractionMessage(reason)
		if msg == "" {
			msg = defaultPermCancelMsg
		}
		out = interactionOutcome{allow: false, message: msg, timeout: !interrupted, interrupted: interrupted}
	}
	waiters := b.takeEntryLocked(e, out)
	n := b.pendingCountLocked()
	ev := b.resolvedEvent(e, out)
	b.mu.Unlock()
	b.emitEvent(ev)
	b.notifyPendingWith(n)
	wakeWaiters(waiters, out)
	return out, true
}

// ResolvePermission 由 HTTP 面调用：allow/deny 一个 pending 权限审批。
func (b *interactionBroker) ResolvePermission(id string, allow bool, message string, updatedInput json.RawMessage, always bool) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%w: id 不能为空", sessionapi.ErrWorkerInteractionInvalidInput)
	}
	if !allow {
		message = truncateInteractionMessage(message)
		if message == "" {
			message = defaultPermDenyMsg
		}
	} else if len(updatedInput) > 0 && !json.Valid(updatedInput) {
		return fmt.Errorf("%w: updatedInput 不是合法 JSON", sessionapi.ErrWorkerInteractionInvalidInput)
	}

	key := interactionKey(interactionKindPermission, id)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return fmt.Errorf("%w: broker closed", sessionapi.ErrWorkerInteractionNotPending)
	}
	e, ok := b.active[key]
	if !ok || e.resolved {
		b.mu.Unlock()
		return fmt.Errorf("%w: %s", sessionapi.ErrWorkerInteractionNotPending, id)
	}
	var out interactionOutcome
	if allow {
		out = interactionOutcome{allow: true, updatedInput: cloneRaw(updatedInput), always: always}
		if always && e.item.ToolName != "" {
			b.allow[e.item.ToolName] = true
		}
	} else {
		out = interactionOutcome{allow: false, message: message}
	}
	waiters := b.takeEntryLocked(e, out)
	n := b.pendingCountLocked()
	ev := b.resolvedEvent(e, out)
	b.mu.Unlock()
	b.emitEvent(ev)
	b.notifyPendingWith(n)
	wakeWaiters(waiters, out)
	return nil
}

// ResolveQuestion 由 HTTP 面调用：回答或取消一个 pending AskUserQuestion。
func (b *interactionBroker) ResolveQuestion(id string, answers json.RawMessage, cancelled bool, message string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%w: id 不能为空", sessionapi.ErrWorkerInteractionInvalidInput)
	}
	var out interactionOutcome
	if cancelled {
		msg := truncateInteractionMessage(message)
		if msg == "" {
			msg = defaultAskCancelMsg
		}
		out = interactionOutcome{cancelled: true, message: msg, answers: json.RawMessage("[]")}
	} else {
		ans := cloneRaw(answers)
		if len(ans) == 0 {
			ans = json.RawMessage("[]")
		}
		if !json.Valid(ans) {
			return fmt.Errorf("%w: answers 不是合法 JSON", sessionapi.ErrWorkerInteractionInvalidInput)
		}
		trimmed := bytes.TrimSpace(ans)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			var wrap struct {
				Answers json.RawMessage `json:"answers"`
			}
			if json.Unmarshal(trimmed, &wrap) == nil && len(wrap.Answers) > 0 && json.Valid(wrap.Answers) {
				ans = wrap.Answers
			}
		}
		out = interactionOutcome{allow: true, answers: cloneRaw(ans)}
	}

	key := interactionKey(interactionKindQuestion, id)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return fmt.Errorf("%w: broker closed", sessionapi.ErrWorkerInteractionNotPending)
	}
	e, ok := b.active[key]
	if !ok || e.resolved {
		b.mu.Unlock()
		return fmt.Errorf("%w: %s", sessionapi.ErrWorkerInteractionNotPending, id)
	}
	waiters := b.takeEntryLocked(e, out)
	n := b.pendingCountLocked()
	ev := b.resolvedEvent(e, out)
	b.mu.Unlock()
	b.emitEvent(ev)
	b.notifyPendingWith(n)
	wakeWaiters(waiters, out)
	return nil
}

// CancelAll 取消本 worker 的全部未决交互 (Stop / turn 结束兜底)。
func (b *interactionBroker) CancelAll(reason string, interrupted bool) {
	b.mu.Lock()
	if len(b.active) == 0 {
		b.mu.Unlock()
		return
	}
	entries := make([]*interactionEntry, 0, len(b.active))
	for _, e := range b.active {
		if !e.resolved {
			entries = append(entries, e)
		}
	}
	type resolved struct {
		e       *interactionEntry
		ev      SessionEvent
		out     interactionOutcome
		waiters map[chan interactionOutcome]struct{}
	}
	out := make([]resolved, 0, len(entries))
	for _, e := range entries {
		var oc interactionOutcome
		if e.kind == interactionKindQuestion {
			msg := truncateInteractionMessage(reason)
			if msg == "" {
				if interrupted {
					msg = defaultAskCancelMsg
				} else {
					msg = defaultAskTimeoutMsg
				}
			}
			oc = interactionOutcome{cancelled: true, message: msg, timeout: !interrupted, interrupted: interrupted, answers: json.RawMessage("[]")}
		} else {
			msg := truncateInteractionMessage(reason)
			if msg == "" {
				if interrupted {
					msg = defaultPermCancelMsg
				} else {
					msg = defaultPermTimeoutMsg
				}
			}
			oc = interactionOutcome{allow: false, message: msg, timeout: !interrupted, interrupted: interrupted}
		}
		waiters := b.takeEntryLocked(e, oc)
		out = append(out, resolved{e: e, ev: b.resolvedEvent(e, oc), out: oc, waiters: waiters})
	}
	n := b.pendingCountLocked()
	b.mu.Unlock()
	for _, r := range out {
		b.emitEvent(r.ev)
	}
	b.notifyPendingWith(n)
	for _, r := range out {
		wakeWaiters(r.waiters, r.out)
	}
}

// CancelSubagentPending 子代理结束时只清它名下的未决项。
func (b *interactionBroker) CancelSubagentPending(parentToolUseID, reason string) {
	if parentToolUseID == "" {
		return
	}
	b.mu.Lock()
	var entries []*interactionEntry
	for _, e := range b.active {
		if !e.resolved && e.item.ParentToolUseID == parentToolUseID {
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 {
		b.mu.Unlock()
		return
	}
	type resolved struct {
		ev      SessionEvent
		out     interactionOutcome
		waiters map[chan interactionOutcome]struct{}
	}
	out := make([]resolved, 0, len(entries))
	for _, e := range entries {
		var oc interactionOutcome
		if e.kind == interactionKindQuestion {
			msg := truncateInteractionMessage(reason)
			if msg == "" {
				msg = "子代理已结束，提问已取消"
			}
			oc = interactionOutcome{cancelled: true, message: msg, answers: json.RawMessage("[]")}
		} else {
			msg := truncateInteractionMessage(reason)
			if msg == "" {
				msg = "子代理已结束，权限审批已取消"
			}
			oc = interactionOutcome{allow: false, message: msg}
		}
		waiters := b.takeEntryLocked(e, oc)
		out = append(out, resolved{ev: b.resolvedEvent(e, oc), out: oc, waiters: waiters})
	}
	n := b.pendingCountLocked()
	b.mu.Unlock()
	for _, r := range out {
		b.emitEvent(r.ev)
	}
	b.notifyPendingWith(n)
	for _, r := range out {
		wakeWaiters(r.waiters, r.out)
	}
}

// Pending 返回按 (CreatedAt, ID) 排序的未决交互快照。
func (b *interactionBroker) Pending() []sessionapi.WorkerInteraction {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]sessionapi.WorkerInteraction, 0, len(b.active))
	for _, e := range b.active {
		if e.resolved {
			continue
		}
		out = append(out, *cloneInteraction(e.item))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// Close 关闭 broker，并把内存等待者全部按 interrupted 释放。
func (b *interactionBroker) Close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	b.mu.Unlock()
	b.CancelAll(defaultWorkerStopMsg, true)
}
