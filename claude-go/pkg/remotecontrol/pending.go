package remotecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropic/claude-go/pkg/tool"
)

// pending.go — WP4 Broker 实现（权限/提问 pending 队列、15min createdAt 超时、
// allowRules 短路、分片长轮询幂等配对与断连重连决议缓存）。

const (
	pendingRecentCap = 1000

	pendingKindPermission = "permission"
	pendingKindQuestion   = "question"

	pendingDefaultPermDenyMsg = "用户拒绝了该操作"
	pendingDefaultPermTimeMsg = "权限审批超时，已自动拒绝"
	pendingDefaultPermCancMsg = "权限审批已取消"
	pendingDefaultAskTimeMsg  = "提问超时未回答，已自动取消"
	pendingDefaultAskCancMsg  = "用户取消了提问或提问超时"
)

var errPendingBrokerClosed = errors.New("remotecontrol: broker closed")

// 编译期接口检查。
var (
	_ Broker                   = (*PendingBroker)(nil)
	_ tool.Interactor          = (*PendingBroker)(nil)
	_ tool.ConfirmationChecker = pendingPreAuthChecker{}
)

func init() {
	RegisterBrokerFactory(NewBroker)
}

type pendingRulesBox struct {
	rules []AllowRule
}

type pendingEntry struct {
	key      string
	kind     string
	item     PendingItem
	waiters  map[chan BridgeVerdict]struct{}
	timer    *time.Timer
	resolved bool
}

type pendingKindSpec struct {
	kind        string
	requestMsg  string
	resolvedMsg string
}

var (
	pendingPermSpec = pendingKindSpec{
		kind:        pendingKindPermission,
		requestMsg:  MsgPermissionRequest,
		resolvedMsg: MsgPermissionResolved,
	}
	pendingAskSpec = pendingKindSpec{
		kind:        pendingKindQuestion,
		requestMsg:  MsgQuestionRequest,
		resolvedMsg: MsgQuestionResolved,
	}
)

// PendingBroker 是 Broker 的具体实现。所有 active/recent 状态与 Store.Update/Bus.Publish
// 的“先落盘再广播”序列都在同一把 mu 下完成，保证并发决议/超时/重连不会产生乱序广播。
type PendingBroker struct {
	sessionID   string
	deps        BrokerDeps
	permTimeout time.Duration
	nowFn       func() time.Time
	logf        func(string, ...any)

	mu     sync.Mutex
	closed bool
	active map[string]*pendingEntry
	recent map[string]BridgeVerdict
	// recentOrder 是容量固定为 pendingRecentCap 的环形队列，FIFO 淘汰最旧缓存决议。
	recentOrder []string
	recentHead  int

	allowRules atomic.Pointer[pendingRulesBox]
}

// NewBroker 创建 Broker，恢复 state.json 中未完成的 pending，并按首次 createdAt
// （ExpiresAt 非零时以持久化的 ExpiresAt 为准，否则 CreatedAt+PermTimeout）重新武装剩余超时。
func NewBroker(sessionID string, deps BrokerDeps) (Broker, error) {
	if deps.Store == nil || deps.Bus == nil {
		return nil, errors.New("remotecontrol: NewBroker requires non-nil Store and Bus")
	}
	if deps.PermTimeout <= 0 {
		deps.PermTimeout = DefaultPermTimeout
	}
	if deps.SessionID == "" {
		deps.SessionID = sessionID
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logf := deps.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	b := &PendingBroker{
		sessionID:   sessionID,
		deps:        deps,
		permTimeout: deps.PermTimeout,
		nowFn:       nowFn,
		logf:        logf,
		active:      make(map[string]*pendingEntry),
		recent:      make(map[string]BridgeVerdict),
		recentOrder: make([]string, pendingRecentCap),
	}
	b.allowRules.Store(&pendingRulesBox{rules: []AllowRule{}})

	state, err := b.deps.Store.Load()
	if err != nil {
		return nil, fmt.Errorf("remotecontrol: load state for broker: %w", err)
	}
	if state != nil {
		b.SyncAllowRules(state.AllowRules)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if state != nil {
		var recovered []*pendingEntry
		for _, p := range state.Pending {
			if p.Status != "" && p.Status != "pending" {
				continue
			}
			if p.Kind != "" && p.Kind != pendingKindPermission {
				continue
			}
			recovered = append(recovered, b.restoreItemLocked(p, pendingPermSpec))
		}
		for _, p := range state.PendingQuestions {
			if p.Status != "" && p.Status != "pending" {
				continue
			}
			if p.Kind != "" && p.Kind != pendingKindQuestion {
				continue
			}
			recovered = append(recovered, b.restoreItemLocked(p, pendingAskSpec))
		}
		now := b.nowFn()
		for _, e := range recovered {
			if !now.Before(e.item.ExpiresAt) {
				// 已过期残留直接走超时收尾（不先广播一张马上过期的卡片）。
				b.expireLocked(e)
				continue
			}
			// 重启恢复选择重发一次 request 帧：便于断线/重启后的客户端立即看到恢复卡片；
			// 客户端按 id 幂等去重（pending 本身已在 state.Pending 中，无需重复写盘）。
			b.publishRequestLocked(pendingSpecForKind(e.kind), e.item)
		}
	}
	return b, nil
}

func pendingKey(kind, id string) string { return kind + ":" + id }

func pendingSpecForKind(kind string) pendingKindSpec {
	if kind == pendingKindQuestion {
		return pendingAskSpec
	}
	return pendingPermSpec
}

// restoreItemLocked 把持久化的未决项放入内存 map 并武装剩余时间 timer；不重复写 Store。
func (b *PendingBroker) restoreItemLocked(p PendingItem, spec pendingKindSpec) *pendingEntry {
	if p.Kind == "" {
		p.Kind = spec.kind
	}
	p.Status = "pending"
	if p.ExpiresAt.IsZero() {
		p.ExpiresAt = p.CreatedAt.Add(b.permTimeout)
	}
	p.Input = append(json.RawMessage(nil), p.Input...)
	p.Questions = append(json.RawMessage(nil), p.Questions...)
	key := pendingKey(spec.kind, p.ID)
	if existing, ok := b.active[key]; ok {
		// 同一 ID 只保留一份。
		return existing
	}
	e := &pendingEntry{
		key:     key,
		kind:    spec.kind,
		item:    p,
		waiters: make(map[chan BridgeVerdict]struct{}),
	}
	b.active[key] = e
	b.armTimerLocked(e)
	return e
}

func (b *PendingBroker) armTimerLocked(e *pendingEntry) {
	rem := e.item.ExpiresAt.Sub(b.nowFn())
	if rem < 0 {
		rem = 0
	}
	key := e.key
	e.timer = time.AfterFunc(rem, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.closed || b.active[key] != e || e.resolved {
			return
		}
		if !b.nowFn().Before(e.item.ExpiresAt) {
			b.expireLocked(e)
			return
		}
		// 假时钟或时间回拨导致提前唤醒：按剩余时间重新武装，绝不提前超时。
		b.armTimerLocked(e)
	})
}

// checkTimeout 扫描所有未决项，将 now 已达到 ExpiresAt 的项执行超时收尾，返回收尾数量。
// 抽成独立包内方法便于假时钟单测直接验证超时基准不受分片重连影响。
func (b *PendingBroker) checkTimeout(now time.Time) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0
	}
	var due []*pendingEntry
	for _, e := range b.active {
		if !now.Before(e.item.ExpiresAt) {
			due = append(due, e)
		}
	}
	for _, e := range due {
		b.expireLocked(e)
	}
	return len(due)
}

// ---------------------------------------------------------------------------
// allowRules：原子替换内存切片，读路径零锁零磁盘 IO
// ---------------------------------------------------------------------------

func (b *PendingBroker) SyncAllowRules(rules []AllowRule) {
	cp := make([]AllowRule, len(rules))
	copy(cp, rules)
	b.allowRules.Store(&pendingRulesBox{rules: cp})
}

func (b *PendingBroker) MatchAllowRule(toolName string, input json.RawMessage) bool {
	if toolName == "" {
		return false
	}
	box := b.allowRules.Load()
	if box == nil {
		return false
	}
	for _, r := range box.rules {
		if MatchAllowRuleValue(r, toolName, input) {
			return true
		}
		// 支持 mcp__server 形式的服务器级规则（如 rule.ToolName == "mcp__rc" 匹配所有 mcp__rc__* 工具）。
		if r.Pattern == "" && r.ToolName != "" && strings.HasPrefix(toolName, r.ToolName+"__") {
			return true
		}
	}
	return false
}

// pendingIsSelfBridgeTool 判断是否为 MCP 权限/提问桥自身的工具调用。
// 防自审批死循环：模型调用桥工具本身不能再弹一张权限卡（但裸名 native AskUserQuestion 绝不短路）。
func pendingIsSelfBridgeTool(toolName string) bool {
	switch toolName {
	case "mcp__rc__ask_user_question", "rc__ask_user_question",
		"mcp__rc__permission_prompt", "rc__permission_prompt":
		return true
	}
	return false
}

// pendingBuildAddRules 生成 Claude Code PermissionUpdate addRules 格式（对齐 webapp remoteControl.ts permUpdate）。
func pendingBuildAddRules(toolName string) json.RawMessage {
	arr := []map[string]any{
		{
			"type":        "addRules",
			"rules":       []map[string]any{{"toolName": toolName}},
			"behavior":    "allow",
			"destination": "session",
		},
	}
	b, _ := json.Marshal(arr)
	return b
}

type pendingPreAuthChecker struct {
	b *PendingBroker
}

func (c pendingPreAuthChecker) IsConfirmed(toolName string, input json.RawMessage) bool {
	return c.b.MatchAllowRule(toolName, input)
}

func (b *PendingBroker) PreAuthChecker() tool.ConfirmationChecker {
	return pendingPreAuthChecker{b: b}
}

// ---------------------------------------------------------------------------
// Interactor 接口：Approve / Ask（内部阻塞至最终裁决，不向调用方透传 25s slice retry）
// ---------------------------------------------------------------------------

func (b *PendingBroker) Approve(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	if pendingIsSelfBridgeTool(req.ToolName) || b.MatchAllowRule(req.ToolName, req.Input) {
		// 防漂移红线：命中 allowRules 立即放行，绝不建 pending/广播/落盘。
		return ApprovalDecision{Allow: true}, nil
	}
	for {
		v, err := b.BridgeApprove(ctx, req, DefaultBridgeSlice)
		if err != nil {
			if ctx.Err() != nil {
				return ApprovalDecision{Allow: false}, ctx.Err()
			}
			// 非 ctx 错误同样 fail-closed。
			return ApprovalDecision{Allow: false, Message: TruncateDenyMessage(err.Error())}, nil
		}
		if v.Retry || v.Behavior == "retry" {
			continue
		}
		if v.Behavior == "allow" {
			// Always 的 OnToolAlwaysAllow 回调只在 ResolvePermission 决议处统一触发一次，
			// 此处绝不重复触发（否则重连/缓存命中会多次加规则）。
			return ApprovalDecision{Allow: true, UpdatedInput: v.UpdatedInput, Always: v.Always}, nil
		}
		msg := v.Message
		if msg == "" {
			if v.Timeout {
				msg = pendingDefaultPermTimeMsg
			} else {
				msg = pendingDefaultPermDenyMsg
			}
		}
		return ApprovalDecision{Allow: false, Message: TruncateDenyMessage(msg)}, nil
	}
}

func (b *PendingBroker) Ask(ctx context.Context, req AskRequest) (AskDecision, error) {
	for {
		v, err := b.BridgeAsk(ctx, req, DefaultBridgeSlice)
		if err != nil {
			if ctx.Err() != nil {
				return AskDecision{Cancelled: true, Message: pendingDefaultAskCancMsg}, ctx.Err()
			}
			return AskDecision{Cancelled: true, Message: TruncateDenyMessage(err.Error())}, nil
		}
		if v.Retry || v.Behavior == "retry" {
			continue
		}
		if !v.Cancelled && v.Behavior == "allow" {
			ans := v.Answers
			if len(ans) == 0 {
				ans = json.RawMessage("[]")
			}
			return AskDecision{Answers: ans}, nil
		}
		msg := v.Message
		if msg == "" {
			if v.Timeout {
				msg = pendingDefaultAskTimeMsg
			} else {
				msg = pendingDefaultAskCancMsg
			}
		}
		return AskDecision{Cancelled: true, Message: TruncateDenyMessage(msg)}, nil
	}
}

// ---------------------------------------------------------------------------
// BridgeApprove / BridgeAsk：分片长轮询 + RequestID 幂等配对 + 决议缓存
// ---------------------------------------------------------------------------

func (b *PendingBroker) BridgeApprove(ctx context.Context, req ApprovalRequest, slice time.Duration) (BridgeVerdict, error) {
	if req.ToolName == "" {
		return BridgeVerdict{}, fmt.Errorf("%w: tool_name is required", ErrInvalidInput)
	}
	if pendingIsSelfBridgeTool(req.ToolName) || b.MatchAllowRule(req.ToolName, req.Input) {
		return BridgeVerdict{Behavior: "allow"}, nil
	}
	id := req.RequestID
	if id == "" {
		id = bridgeNewUUID()
	}
	input := append(json.RawMessage(nil), req.Input...)
	return b.bridgeLongPoll(ctx, pendingPermSpec, id, slice, func(id string, now time.Time) PendingItem {
		return PendingItem{
			ID:              id,
			Kind:            pendingKindPermission,
			TurnID:          req.TurnID,
			ToolUseID:       req.ToolUseID,
			ToolName:        req.ToolName,
			Input:           input,
			Reason:          req.Reason,
			CreatedAt:       now,
			ExpiresAt:       now.Add(b.permTimeout),
			Status:          "pending",
			Subagent:        req.Subagent,
			ParentToolUseID: req.ParentToolUseID,
		}
	})
}

func (b *PendingBroker) BridgeAsk(ctx context.Context, req AskRequest, slice time.Duration) (BridgeVerdict, error) {
	id := req.RequestID
	if id == "" {
		id = bridgeNewUUID()
	}
	questions := append(json.RawMessage(nil), req.Questions...)
	return b.bridgeLongPoll(ctx, pendingAskSpec, id, slice, func(id string, now time.Time) PendingItem {
		return PendingItem{
			ID:        id,
			Kind:      pendingKindQuestion,
			TurnID:    req.TurnID,
			ToolUseID: req.ToolUseID,
			Questions: questions,
			CreatedAt: now,
			ExpiresAt: now.Add(b.permTimeout),
			Status:    "pending",
		}
	})
}

// bridgeLongPoll 复用或创建 pending（由 req.RequestID 决定 ID），随后最多阻塞 slice 或
// 剩余超时（取较小者）。所有等待者使用缓冲为 1 的 channel，决议时非阻塞投递，绝不因
// 已取消的等待者而阻塞决议方。
func (b *PendingBroker) bridgeLongPoll(
	ctx context.Context,
	spec pendingKindSpec,
	id string,
	slice time.Duration,
	buildItem func(id string, now time.Time) PendingItem,
) (BridgeVerdict, error) {
	if slice <= 0 {
		slice = DefaultBridgeSlice
	}
	key := pendingKey(spec.kind, id)

	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return BridgeVerdict{}, errPendingBrokerClosed
		}

		e, isActive := b.active[key]
		if isActive {
			if !b.nowFn().Before(e.item.ExpiresAt) {
				v := b.expireLocked(e)
				b.mu.Unlock()
				return v, nil
			}
		} else {
			if v, ok := b.recent[key]; ok {
				// 重连发生在决议之后：直接返回缓存的最终裁决，绝不重复发卡或返回 retry。
				b.mu.Unlock()
				return v, nil
			}
			item := buildItem(id, b.nowFn())
			if err := b.persistAddLocked(spec, item); err != nil {
				b.mu.Unlock()
				return BridgeVerdict{}, err
			}
			e = &pendingEntry{
				key:     key,
				kind:    spec.kind,
				item:    item,
				waiters: make(map[chan BridgeVerdict]struct{}),
			}
			b.active[key] = e
			b.armTimerLocked(e)
			b.publishRequestLocked(spec, item)
		}

		waiter := make(chan BridgeVerdict, 1)
		e.waiters[waiter] = struct{}{}
		expiresAt := e.item.ExpiresAt
		b.mu.Unlock()

		waitDur := slice
		rem := expiresAt.Sub(b.nowFn())
		if rem < waitDur {
			waitDur = rem
		}
		if waitDur < 0 {
			waitDur = 0
		}
		timer := time.NewTimer(waitDur)

		select {
		case v := <-waiter:
			timer.Stop()
			return v, nil

		case <-ctx.Done():
			timer.Stop()
			b.mu.Lock()
			// 客户端断开/取消只移除本等待者，pending 本体保留（不当作拒绝）。
			delete(e.waiters, waiter)
			b.mu.Unlock()
			return BridgeVerdict{}, ctx.Err()

		case <-timer.C:
			b.mu.Lock()
			delete(e.waiters, waiter)
			if b.active[key] != e {
				// timer 触发同时刚被外部决议：直接取最终缓存裁决，不返回 retry。
				if v, ok := b.recent[key]; ok {
					b.mu.Unlock()
					return v, nil
				}
				b.mu.Unlock()
				continue
			}
			if !b.nowFn().Before(e.item.ExpiresAt) {
				v := b.expireLocked(e)
				b.mu.Unlock()
				return v, nil
			}
			b.mu.Unlock()
			return FormatBridgeSliceRetry(), nil
		}
	}
}

// ---------------------------------------------------------------------------
// 持久化与广播辅助（调用方必须持有 b.mu）
// ---------------------------------------------------------------------------

func (b *PendingBroker) persistAddLocked(spec pendingKindSpec, item PendingItem) error {
	_, err := b.deps.Store.Update(func(s *PersistedState) {
		if spec.kind == pendingKindQuestion {
			next := make([]PendingItem, 0, len(s.PendingQuestions)+1)
			for _, p := range s.PendingQuestions {
				if p.ID != item.ID {
					next = append(next, p)
				}
			}
			s.PendingQuestions = append(next, item)
		} else {
			next := make([]PendingItem, 0, len(s.Pending)+1)
			for _, p := range s.Pending {
				if p.ID != item.ID {
					next = append(next, p)
				}
			}
			s.Pending = append(next, item)
		}
	})
	if err != nil {
		return fmt.Errorf("remotecontrol: persist pending failed: %w", err)
	}
	return nil
}

// persistRemoveLocked 在同一次 Store.Update 中原子移除指定未决项并可选追加 AllowRule。
func (b *PendingBroker) persistRemoveLocked(kind string, ids []string, addRules []AllowRule) (*PersistedState, error) {
	idSet := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		idSet[id] = struct{}{}
	}
	next, err := b.deps.Store.Update(func(s *PersistedState) {
		if kind == pendingKindQuestion {
			kept := make([]PendingItem, 0, len(s.PendingQuestions))
			for _, p := range s.PendingQuestions {
				if _, drop := idSet[p.ID]; !drop {
					kept = append(kept, p)
				}
			}
			s.PendingQuestions = kept
		} else {
			kept := make([]PendingItem, 0, len(s.Pending))
			for _, p := range s.Pending {
				if _, drop := idSet[p.ID]; !drop {
					kept = append(kept, p)
				}
			}
			s.Pending = kept
		}
		for _, rule := range addRules {
			dup := false
			for _, existing := range s.AllowRules {
				if existing.ToolName == rule.ToolName && existing.Pattern == rule.Pattern && existing.Prefix == rule.Prefix {
					dup = true
					break
				}
			}
			if !dup {
				s.AllowRules = append(s.AllowRules, rule)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	return next, nil
}

func (b *PendingBroker) publishRequestLocked(spec pendingKindSpec, item PendingItem) {
	fields := map[string]any{
		"id":        item.ID,
		"createdAt": item.CreatedAt.UTC().Format(time.RFC3339Nano),
		"expiresAt": item.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
	switch spec.kind {
	case pendingKindPermission:
		fields["toolName"] = item.ToolName
		if len(item.Input) > 0 && json.Valid(item.Input) {
			fields["input"] = item.Input
		} else {
			fields["input"] = json.RawMessage("{}")
		}
		if item.TurnID != "" {
			fields["turnId"] = item.TurnID
		}
		if item.ToolUseID != "" {
			fields["toolUseId"] = item.ToolUseID
		}
		if item.Reason != "" {
			fields["reason"] = item.Reason
		}
		if item.Subagent != "" {
			fields["subagent"] = item.Subagent
		}
		if item.ParentToolUseID != "" {
			fields["parentToolUseId"] = item.ParentToolUseID
		}
	case pendingKindQuestion:
		if len(item.Questions) > 0 && json.Valid(item.Questions) {
			fields["questions"] = item.Questions
		} else {
			fields["questions"] = json.RawMessage("[]")
		}
		if item.TurnID != "" {
			fields["turnId"] = item.TurnID
		}
		if item.ToolUseID != "" {
			fields["toolUseId"] = item.ToolUseID
		}
	}
	if _, err := b.deps.Bus.Publish(spec.requestMsg, fields); err != nil {
		b.logf("remotecontrol: publish %s failed (pending already persisted id=%s): %v", spec.requestMsg, item.ID, err)
	}
}

// finalizeResolvedLocked 在已持久化移除之后：停止计时、从 active 移除、缓存最终裁决、
// 广播 resolved 帧并非阻塞唤醒全部等待者。返回回调用的 OnToolAlwaysAllow 工具名（可空）。
func (b *PendingBroker) finalizeResolvedLocked(
	spec pendingKindSpec,
	e *pendingEntry,
	v BridgeVerdict,
	fields map[string]any,
) {
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	e.resolved = true
	delete(b.active, e.key)
	b.cacheRecentLocked(e.key, v)

	if _, err := b.deps.Bus.Publish(spec.resolvedMsg, fields); err != nil {
		b.logf("remotecontrol: publish %s failed (state persisted id=%s): %v", spec.resolvedMsg, e.item.ID, err)
	}

	for ch := range e.waiters {
		select {
		case ch <- v:
		default:
		}
	}
	clear(e.waiters)
}

func (b *PendingBroker) cacheRecentLocked(key string, v BridgeVerdict) {
	if _, exists := b.recent[key]; !exists {
		if old := b.recentOrder[b.recentHead]; old != "" {
			delete(b.recent, old)
		}
		b.recentOrder[b.recentHead] = key
		b.recentHead = (b.recentHead + 1) % pendingRecentCap
	}
	b.recent[key] = v
}

// expireLocked 对未决项执行超时收尾：先持久化移除再广播 timeout:true，并唤醒等待者。
func (b *PendingBroker) expireLocked(e *pendingEntry) BridgeVerdict {
	spec := pendingSpecForKind(e.kind)
	var v BridgeVerdict
	fields := map[string]any{"id": e.item.ID, "timeout": true}
	if spec.kind == pendingKindPermission {
		v = BridgeVerdict{Behavior: "deny", Message: pendingDefaultPermTimeMsg, Timeout: true}
		fields["allow"] = false
		fields["message"] = v.Message
	} else {
		v = BridgeVerdict{Behavior: "deny", Message: pendingDefaultAskTimeMsg, Cancelled: true, Timeout: true}
		fields["answers"] = []any{}
		fields["cancelled"] = true
		fields["message"] = v.Message
	}
	if _, err := b.persistRemoveLocked(spec.kind, []string{e.item.ID}, nil); err != nil {
		// 超时是 fail-closed 拒绝：即便磁盘瞬时异常也不能让工具无限挂起，继续广播与唤醒并记录日志。
		b.logf("remotecontrol: persist timeout removal failed id=%s: %v", e.item.ID, err)
	}
	b.finalizeResolvedLocked(spec, e, v, fields)
	return v
}

// ---------------------------------------------------------------------------
// ResolvePermission / ResolveQuestion / CancelAll / CancelSubagentPending / Pending
// ---------------------------------------------------------------------------

func (b *PendingBroker) ResolvePermission(id string, allow bool, message string, updatedInput json.RawMessage, always bool) error {
	if !allow {
		message = TruncateDenyMessage(message)
		if message == "" {
			message = pendingDefaultPermDenyMsg
		}
	} else if len(updatedInput) > 0 && !json.Valid(updatedInput) {
		return fmt.Errorf("%w: updatedInput is not valid JSON", ErrInvalidInput)
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return ErrNotPending
	}
	key := pendingKey(pendingKindPermission, id)
	e, ok := b.active[key]
	if !ok || e.resolved {
		b.mu.Unlock()
		return ErrNotPending
	}

	var v BridgeVerdict
	fields := map[string]any{"id": id, "allow": allow}
	var addRules []AllowRule
	var cbTool string
	if allow {
		ui := append(json.RawMessage(nil), updatedInput...)
		v = BridgeVerdict{Behavior: "allow", UpdatedInput: ui, Always: always}
		if len(ui) > 0 {
			fields["updatedInput"] = ui
		}
		if always {
			// 粒度选择（对齐设计 §4.3/§7.2 与 GlobalPerm.AddSessionAllowRule(toolName) 契约）：
			// always 只对“本会话 + 当前工具”生效（Pattern="" 匹配该工具全部调用），由
			// OnToolAlwaysAllow(toolName) 回调给 TurnController 加 GlobalPerm 会话规则；
			// 绝不把参数级 Pattern 塞进只收 toolName 的 GlobalPerm 会话规则。
			if e.item.ToolName != "" {
				rule := AllowRule{ToolName: e.item.ToolName, Pattern: "", Prefix: false, CreatedAt: b.nowFn()}
				addRules = []AllowRule{rule}
				v.UpdatedPermissions = pendingBuildAddRules(e.item.ToolName)
				cbTool = e.item.ToolName
			}
		}
	} else {
		v = BridgeVerdict{Behavior: "deny", Message: message}
		fields["message"] = message
	}

	next, err := b.persistRemoveLocked(pendingKindPermission, []string{id}, addRules)
	if err != nil {
		b.mu.Unlock()
		return fmt.Errorf("remotecontrol: persist permission resolution: %w", err)
	}
	if next != nil {
		b.SyncAllowRules(next.AllowRules)
	}
	b.finalizeResolvedLocked(pendingPermSpec, e, v, fields)
	b.mu.Unlock()

	if cbTool != "" && b.deps.OnToolAlwaysAllow != nil {
		// 只在成功持久化决议处回调一次（锁外调用避免外部回调重入死锁）。
		b.deps.OnToolAlwaysAllow(cbTool)
	}
	return nil
}

func (b *PendingBroker) ResolveQuestion(id string, answers json.RawMessage, cancelled bool, message string) error {
	var v BridgeVerdict
	fields := map[string]any{"id": id}

	if cancelled {
		if message == "" {
			message = pendingDefaultAskCancMsg
		}
		msg := TruncateDenyMessage(message)
		v = BridgeVerdict{Behavior: "deny", Cancelled: true, Message: msg}
		fields["cancelled"] = true
		fields["message"] = msg
		fields["answers"] = []any{}
	} else {
		ans := answers
		if len(ans) == 0 {
			ans = json.RawMessage("[]")
		}
		if !json.Valid(ans) {
			return fmt.Errorf("%w: answers is not valid JSON", ErrInvalidInput)
		}
		// 归一：允许调用方传 {"answers":[...]} 对象（如 MCP / Web 包装），统一存为数组，
		// 与 canonical golden question_resolved.answers 保持一致。
		trimmed := bytes.TrimSpace(ans)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			var wrap struct {
				Answers json.RawMessage `json:"answers"`
			}
			if json.Unmarshal(trimmed, &wrap) == nil && len(wrap.Answers) > 0 && json.Valid(wrap.Answers) {
				ans = wrap.Answers
			}
		}
		ansCopy := append(json.RawMessage(nil), ans...)
		v = BridgeVerdict{Behavior: "allow", Answers: ansCopy}
		fields["answers"] = ansCopy
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return ErrNotPending
	}
	key := pendingKey(pendingKindQuestion, id)
	e, ok := b.active[key]
	if !ok || e.resolved {
		return ErrNotPending
	}
	if _, err := b.persistRemoveLocked(pendingKindQuestion, []string{id}, nil); err != nil {
		return fmt.Errorf("remotecontrol: persist question resolution: %w", err)
	}
	b.finalizeResolvedLocked(pendingAskSpec, e, v, fields)
	return nil
}

func (b *PendingBroker) CancelAll(reason string, interrupted bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || (len(b.active) == 0) {
		return
	}

	var perms, questions []*pendingEntry
	for _, e := range b.active {
		if e.kind == pendingKindPermission {
			perms = append(perms, e)
		} else {
			questions = append(questions, e)
		}
	}

	// 一次性持久化清空两类列表，然后逐项广播 resolved 并唤醒等待者。
	_, err := b.deps.Store.Update(func(s *PersistedState) {
		s.Pending = []PendingItem{}
		s.PendingQuestions = []PendingItem{}
	})
	if err != nil {
		b.logf("remotecontrol: CancelAll persist clear failed: %v", err)
	}

	permMsg := reason
	if permMsg == "" {
		if interrupted {
			permMsg = pendingDefaultPermCancMsg
		} else {
			permMsg = pendingDefaultPermTimeMsg
		}
	}
	askMsg := reason
	if askMsg == "" {
		if interrupted {
			askMsg = pendingDefaultAskCancMsg
		} else {
			askMsg = pendingDefaultAskTimeMsg
		}
	}
	permMsg = TruncateDenyMessage(permMsg)
	askMsg = TruncateDenyMessage(askMsg)

	for _, e := range perms {
		v := BridgeVerdict{Behavior: "deny", Message: permMsg, Timeout: !interrupted}
		fields := map[string]any{"id": e.item.ID, "allow": false, "message": permMsg}
		if !interrupted {
			fields["timeout"] = true
		}
		b.finalizeResolvedLocked(pendingPermSpec, e, v, fields)
	}
	for _, e := range questions {
		v := BridgeVerdict{Behavior: "deny", Cancelled: true, Message: askMsg, Timeout: !interrupted}
		fields := map[string]any{"id": e.item.ID, "cancelled": true, "message": askMsg, "answers": []any{}}
		if !interrupted {
			fields["timeout"] = true
		}
		b.finalizeResolvedLocked(pendingAskSpec, e, v, fields)
	}
}

func (b *PendingBroker) CancelSubagentPending(parentToolUseID, reason string) {
	// 防空串误清全表红线：空 parentToolUseID 直接返回，不触碰任何 pending。
	if parentToolUseID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}

	var perms, questions []*pendingEntry
	var permIDs, qIDs []string
	for _, e := range b.active {
		if e.resolved || e.item.ParentToolUseID != parentToolUseID {
			continue
		}
		if e.kind == pendingKindPermission {
			perms = append(perms, e)
			permIDs = append(permIDs, e.item.ID)
		} else {
			questions = append(questions, e)
			qIDs = append(qIDs, e.item.ID)
		}
	}
	if len(perms) == 0 && len(questions) == 0 {
		return
	}

	_, err := b.deps.Store.Update(func(s *PersistedState) {
		permSet := make(map[string]struct{}, len(permIDs))
		for _, id := range permIDs {
			permSet[id] = struct{}{}
		}
		qSet := make(map[string]struct{}, len(qIDs))
		for _, id := range qIDs {
			qSet[id] = struct{}{}
		}
		keptP := make([]PendingItem, 0, len(s.Pending))
		for _, p := range s.Pending {
			if _, drop := permSet[p.ID]; !drop {
				keptP = append(keptP, p)
			}
		}
		s.Pending = keptP
		keptQ := make([]PendingItem, 0, len(s.PendingQuestions))
		for _, p := range s.PendingQuestions {
			if _, drop := qSet[p.ID]; !drop {
				keptQ = append(keptQ, p)
			}
		}
		s.PendingQuestions = keptQ
	})
	if err != nil {
		b.logf("remotecontrol: CancelSubagentPending persist failed parentToolUseID=%s: %v", parentToolUseID, err)
	}

	permMsg := reason
	if permMsg == "" {
		permMsg = "子代理已结束，权限审批已取消"
	}
	askMsg := reason
	if askMsg == "" {
		askMsg = "子代理已结束，提问已取消"
	}
	permMsg = TruncateDenyMessage(permMsg)
	askMsg = TruncateDenyMessage(askMsg)

	for _, e := range perms {
		v := BridgeVerdict{Behavior: "deny", Message: permMsg}
		fields := map[string]any{"id": e.item.ID, "allow": false, "message": permMsg}
		b.finalizeResolvedLocked(pendingPermSpec, e, v, fields)
	}
	for _, e := range questions {
		v := BridgeVerdict{Behavior: "deny", Cancelled: true, Message: askMsg}
		fields := map[string]any{"id": e.item.ID, "cancelled": true, "message": askMsg, "answers": []any{}}
		b.finalizeResolvedLocked(pendingAskSpec, e, v, fields)
	}
}

func (b *PendingBroker) Pending() (perms []PendingItem, questions []PendingItem) {
	b.mu.Lock()
	defer b.mu.Unlock()
	perms = make([]PendingItem, 0)
	questions = make([]PendingItem, 0)
	for _, e := range b.active {
		if e.resolved {
			continue
		}
		item := e.item
		item.Input = append(json.RawMessage(nil), item.Input...)
		item.Questions = append(json.RawMessage(nil), item.Questions...)
		if e.kind == pendingKindQuestion {
			questions = append(questions, item)
		} else {
			perms = append(perms, item)
		}
	}
	less := func(s []PendingItem) func(i, j int) bool {
		return func(i, j int) bool {
			if s[i].CreatedAt.Equal(s[j].CreatedAt) {
				return s[i].ID < s[j].ID
			}
			return s[i].CreatedAt.Before(s[j].CreatedAt)
		}
	}
	sort.Slice(perms, less(perms))
	sort.Slice(questions, less(questions))
	return perms, questions
}

// Close 幂等关闭 Broker：停掉所有 timer，并按“取消”非阻塞唤醒全部内存等待者。
// 刻意保留 Store 中持久化的 Pending/PendingQuestions，使进程重启后新 NewBroker 能
// 从 state.json 恢复未决卡片并按原 ExpiresAt 继续计时（优雅重启不丢卡）。
func (b *PendingBroker) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for key, e := range b.active {
		if e.timer != nil {
			e.timer.Stop()
		}
		v := BridgeVerdict{Behavior: "deny", Message: pendingDefaultPermCancMsg}
		if e.kind == pendingKindQuestion {
			v = BridgeVerdict{Behavior: "deny", Cancelled: true, Message: pendingDefaultAskCancMsg}
		}
		for ch := range e.waiters {
			select {
			case ch <- v:
			default:
			}
		}
		clear(e.waiters)
		delete(b.active, key)
	}
}
