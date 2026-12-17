package agent

// session_node — 把 sessionapi 管理的长生命周期会话包装成 graph 节点执行器。
//
// 图内核只认识 AgentSpec.Session 的形状；会话的解析、占位、执行、插话归因、
// 决策挂起与占位释放全部在这里。任何缺项都返回明确的 failed，绝不静默回退到
// 普通 LLM agent（那会让"配置了会话绑定却跑成一次性 LLM"看起来像成功）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropic/claude-go/pkg/graph"
	"github.com/anthropic/claude-go/pkg/logging"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

const (
	sessionDefaultChangeScope     = "change"
	sessionDefaultDecisionRounds  = 5
	sessionDefaultSuspendMaxWait  = 300
	sessionBusyBackoffBase        = 2 * time.Second
	sessionBusyBackoffCap         = 30 * time.Second
	sessionBusyPerWaitHardCapSec  = 60
	sessionInternalApp            = "internal:agent-graph"
	sessionInjectEventTextSummary = 240
)

var sessionNodeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// globalAmbiguousSessionSends 记录同进程内未对账的 ambiguous_send（跨 runner 实例），
// 供 commit 节点判断同 run 是否仍存在结果不可知的会话发送。只有非空 graph RunID
// 才能写入；空 RunID 的防重发状态严格限制在各自 runner 内。
//
// 值可以是旧的 reason 字符串，或带会话/运行元数据的 ambiguousSendRecord。元数据
// 让对账路径能按 sessionID/runID 查询 Host 侧 RunArchive；只有拿到明确终态证据
// 才清除条目，查不到或仍 running 时保持 fail-closed，绝不自动重发。
var globalAmbiguousSessionSends sync.Map // graph run + "\x00" + node → reason | ambiguousSendRecord

// maxGlobalAmbiguousSessionSends 限制进程级未对账条目的内存上限。达到上限时不再
// 继续扩表，而是置 overflow 标记让所有会话发送/提交 fail-closed，直到清理使条目
// 回到上限以下；绝不通过静默丢弃旧条目来重新放行未对账发送。
const maxGlobalAmbiguousSessionSends = 4096

var ambiguousRegistryOverflow atomic.Bool

// ambiguousSendRecord 是一条未对账会话发送的完整上下文。
type ambiguousSendRecord struct {
	Reason       string    `json:"reason"`
	GraphRunID   string    `json:"graph_run_id,omitempty"`
	NodeID       string    `json:"node_id,omitempty"`
	SessionID    string    `json:"session_id,omitempty"`
	SessionRunID string    `json:"run_id,omitempty"`
	Attempt      int       `json:"attempt,omitempty"`
	MarkedAt     time.Time `json:"marked_at,omitempty"`
}

func ambiguousValueRecord(v any) (ambiguousSendRecord, bool) {
	switch x := v.(type) {
	case string:
		return ambiguousSendRecord{Reason: x}, x != ""
	case ambiguousSendRecord:
		return x, x.Reason != "" || x.SessionRunID != ""
	case *ambiguousSendRecord:
		if x == nil {
			return ambiguousSendRecord{}, false
		}
		return *x, x.Reason != "" || x.SessionRunID != ""
	default:
		return ambiguousSendRecord{}, false
	}
}

func ambiguousRecordReason(rec ambiguousSendRecord) string {
	if rec.Reason != "" {
		return rec.Reason
	}
	if rec.SessionID != "" || rec.SessionRunID != "" {
		return fmt.Sprintf("session=%s run_id=%s", rec.SessionID, rec.SessionRunID)
	}
	return "ambiguous_send"
}

func globalAmbiguousCount() int {
	n := 0
	globalAmbiguousSessionSends.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

func refreshAmbiguousOverflow() {
	if !ambiguousRegistryOverflow.Load() {
		return
	}
	if globalAmbiguousCount() < maxGlobalAmbiguousSessionSends {
		ambiguousRegistryOverflow.Store(false)
	}
}

func ambiguousRegistryBlocked() bool {
	return ambiguousRegistryOverflow.Load()
}

func isWebappSessionBackend(backend string) bool {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "webapp", "webapp-claude", "webapp_claude":
		return true
	default:
		return false
	}
}

var (
	webappSessionExecMu sync.RWMutex
	webappSessionExec   sessionapi.SessionExecutor
)

// SetWebappSessionExecutor 由宿主注入真实 webapp Claude 会话执行器；节点通过
// SessionBinding.Backend=webapp-claude 显式选择它，未声明后端时行为不变。
func SetWebappSessionExecutor(exec sessionapi.SessionExecutor) {
	webappSessionExecMu.Lock()
	webappSessionExec = exec
	webappSessionExecMu.Unlock()
}

func WebappSessionExecutor() sessionapi.SessionExecutor {
	webappSessionExecMu.RLock()
	defer webappSessionExecMu.RUnlock()
	return webappSessionExec
}

// sessionNodeRunner 实现 graph.NodeRunner，由 sessionapi.SessionExecutor 驱动。
type sessionNodeRunner struct {
	exec sessionapi.SessionExecutor

	// now 可在测试中注入固定时钟（默认 time.Now）。
	now func() time.Time

	// mu 与三个 map 由同 runner 派生出的 exec 视图共享（见 withExecutor）。
	// 用 *sync.Mutex 而不是值类型：结构体拷贝会让副本拿到不同的锁却共用同一批 map，
	// 造成 concurrent map writes / data race，也会触发 go vet copylocks。
	mu           *sync.Mutex
	ambiguous    map[string]ambiguousSendRecord  // graph run + node → unresolved ambiguous_send 记录
	sendAttempts map[string]int                  // graph run + node → 已发发送意图次数
	active       map[string]*sessionInjectTarget // session runID → 当前执行的节点归因目标
}

type sessionInjectTarget struct {
	nodeID     string
	graphRunID string
	sessionID  string
	runID      string
	emit       func(typ string, data map[string]any)
}

// NewSessionNodeRunner 构造会话节点 runnersessionNodeRunner。executor 为 nil 直接报错
// 而不是允许无执行器节点静默降级。
func NewSessionNodeRunner(exec sessionapi.SessionExecutor) (*sessionNodeRunner, error) {
	if exec == nil {
		return nil, errors.New("sessionNodeRunner: SessionExecutor 不能为 nil")
	}
	return newSessionNodeRunner(exec), nil
}

func newSessionNodeRunner(exec sessionapi.SessionExecutor) *sessionNodeRunner {
	return &sessionNodeRunner{
		exec:         exec,
		now:          time.Now,
		mu:           &sync.Mutex{},
		ambiguous:    map[string]ambiguousSendRecord{},
		sendAttempts: map[string]int{},
		active:       map[string]*sessionInjectTarget{},
	}
}

// withExecutor 返回只替换 exec、与 r 共享同一把锁和同一批状态 map 的 runner 视图。
// 不能用 `cp := *r`：那会复制锁值并让两个 runner 各持一把锁写同一批 map。
func (r *sessionNodeRunner) withExecutor(exec sessionapi.SessionExecutor) *sessionNodeRunner {
	if r == nil {
		return nil
	}
	return &sessionNodeRunner{
		exec:         exec,
		now:          r.now,
		mu:           r.mu,
		ambiguous:    r.ambiguous,
		sendAttempts: r.sendAttempts,
		active:       r.active,
	}
}

func (r *sessionNodeRunner) nowMillis() int64 {
	if r != nil && r.now != nil {
		return r.now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func emitSessionEvent(in graph.NodeInput, typ string, data map[string]any) {
	if in.Emit == nil {
		return
	}
	in.Emit(typ, data)
}

func withNodeID(nodeID string, data map[string]any) map[string]any {
	if data == nil {
		data = map[string]any{}
	}
	if _, ok := data["node_id"]; !ok && nodeID != "" {
		data["node_id"] = nodeID
	}
	return data
}

func sessionGraphRunID(in graph.NodeInput) string {
	runID := strings.TrimSpace(in.RunID)
	if runID == "" {
		runID = strings.TrimSpace(firstParam(in, "run_id", "run.id", "graph_run_id"))
	}
	return runID
}

func sessionAmbiguousKey(graphRunID, nodeID string) string {
	return graphRunID + "\x00" + nodeID
}

func (r *sessionNodeRunner) stateKey(in graph.NodeInput, nodeID string) string {
	return sessionAmbiguousKey(sessionGraphRunID(in), nodeID)
}

// ClearSessionAmbiguous 清除已经完成对账的进程级 ambiguous_send。nodeIDs 为空时
// 清除整个 graph run，否则只清除指定节点；空 graphRunID 一律 no-op，避免误清其他
// 空 RunID runner 的局部命名空间。run 终态或 commit 成功路径必须调用本函数释放条目。
//
// 未对账条目不能按 TTL 自动过期：那会在结果仍不可知时重新允许重发或提交。调用方
// 只有在外部对账完成、提交已经成功，或 graph run 已终态且后续会使用新 RunID 时，
// 才应执行清理。
func ClearSessionAmbiguous(graphRunID string, nodeIDs ...string) {
	runID := strings.TrimSpace(graphRunID)
	if runID == "" {
		return
	}
	if len(nodeIDs) > 0 {
		for _, nodeID := range nodeIDs {
			globalAmbiguousSessionSends.Delete(sessionAmbiguousKey(runID, nodeID))
		}
		refreshAmbiguousOverflow()
		return
	}
	prefix := sessionAmbiguousKey(runID, "")
	globalAmbiguousSessionSends.Range(func(k, _ any) bool {
		key, _ := k.(string)
		if strings.HasPrefix(key, prefix) {
			globalAmbiguousSessionSends.Delete(k)
		}
		return true
	})
	refreshAmbiguousOverflow()
}

// ClearAmbiguous 同时清理本 runner 的局部状态和进程级状态。它供 runner 所有者
// 在 run 终态或人工对账后调用；commit 等不持有 runner 的调用方使用
// ClearSessionAmbiguous 即可。
func (r *sessionNodeRunner) ClearAmbiguous(graphRunID string, nodeIDs ...string) {
	runID := strings.TrimSpace(graphRunID)
	if r != nil {
		r.mu.Lock()
		if len(nodeIDs) > 0 {
			for _, nodeID := range nodeIDs {
				delete(r.ambiguous, sessionAmbiguousKey(runID, nodeID))
			}
		} else {
			prefix := sessionAmbiguousKey(runID, "")
			for key := range r.ambiguous {
				if strings.HasPrefix(key, prefix) {
					delete(r.ambiguous, key)
				}
			}
		}
		r.mu.Unlock()
	}
	ClearSessionAmbiguous(runID, nodeIDs...)
}

func (r *sessionNodeRunner) markAmbiguous(graphRunID, key, reason, sessionID, sessionRunID, nodeID string, attempt int) {
	rec := ambiguousSendRecord{
		Reason:       reason,
		GraphRunID:   strings.TrimSpace(graphRunID),
		NodeID:       nodeID,
		SessionID:    sessionID,
		SessionRunID: sessionRunID,
		Attempt:      attempt,
		MarkedAt:     time.Now(),
	}
	r.mu.Lock()
	if r.ambiguous == nil {
		r.ambiguous = map[string]ambiguousSendRecord{}
	}
	r.ambiguous[key] = rec
	r.mu.Unlock()
	if rec.GraphRunID == "" {
		return
	}
	if _, exists := globalAmbiguousSessionSends.Load(key); !exists && globalAmbiguousCount() >= maxGlobalAmbiguousSessionSends {
		// 表已满: 不静默淘汰旧条目（那会放行未对账发送），改为全局 fail-closed。
		ambiguousRegistryOverflow.Store(true)
		return
	}
	globalAmbiguousSessionSends.Store(key, rec)
}

func (r *sessionNodeRunner) ambiguousRecord(key string, allowGlobal bool) (ambiguousSendRecord, bool) {
	r.mu.Lock()
	rec, ok := r.ambiguous[key]
	r.mu.Unlock()
	if ok {
		return rec, true
	}
	if allowGlobal {
		if v, ok := globalAmbiguousSessionSends.Load(key); ok {
			return ambiguousValueRecord(v)
		}
	}
	return ambiguousSendRecord{}, false
}

// reconcileAmbiguous 尝试用 Host 侧 RunArchive 的明确终态对未对账发送做对账：
//   - 档案显示 completed: 结果已知，清理条目并直接返回归档中的完成结果（不重发）；
//   - 档案显示 failed/cancelled: 结果已知且终态，清理条目后允许本次重新发送；
//   - 档案缺失、仍 running 或没有 RunStateReader: 保持 blocked，绝不自动重发。
func (r *sessionNodeRunner) reconcileAmbiguous(ctx context.Context, node graph.NodeSpec, in graph.NodeInput, graphRunID, stateKey string, rec ambiguousSendRecord) (blocked graph.NodeResult, proceed bool, handled bool) {
	if rec.SessionID == "" || rec.SessionRunID == "" || strings.TrimSpace(graphRunID) == "" {
		return graph.NodeResult{}, false, false
	}
	reader, ok := r.exec.(sessionapi.RunStateReader)
	if !ok {
		return graph.NodeResult{}, false, false
	}
	archived, found := reader.LookupRun(rec.SessionID, rec.SessionRunID)
	if !found || archived.Status == sessionapi.RunRunning {
		return graph.NodeResult{}, false, false
	}
	emitSessionEvent(in, "node.session.ambiguous_reconciled", withNodeID(node.ID, map[string]any{
		"session_id":   rec.SessionID,
		"run_id":       rec.SessionRunID,
		"graph_run_id": graphRunID,
		"client_key":   fmt.Sprintf("%s:%s:%d", graphRunID, node.ID, rec.Attempt),
		"status":       string(archived.Status),
	}))
	r.ClearAmbiguous(graphRunID, node.ID)
	if archived.Status == sessionapi.RunCompleted {
		tokens, tokensUnknown := r.sessionTokens(ctx, node, in, rec.SessionID, rec.SessionRunID)
		return graph.NodeResult{
			Status:        graph.NodeStatusCompleted,
			Output:        archived.Reply,
			Tokens:        tokens,
			TokensUnknown: tokensUnknown,
		}, false, true
	}
	// failed / cancelled: 上一次发送已明确终态，本次作为新的 attempt 重新发送。
	return graph.NodeResult{}, true, true
}

func (r *sessionNodeRunner) nextSendAttempt(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sendAttempts == nil {
		r.sendAttempts = map[string]int{}
	}
	r.sendAttempts[key]++
	return r.sendAttempts[key]
}

func (r *sessionNodeRunner) registerActive(runID string, st *sessionInjectTarget) func() {
	if runID == "" {
		return func() {}
	}
	r.mu.Lock()
	if r.active == nil {
		r.active = map[string]*sessionInjectTarget{}
	}
	r.active[runID] = st
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		if r.active[runID] == st {
			delete(r.active, runID)
		}
		r.mu.Unlock()
	}
}

func (r *sessionNodeRunner) lookupActive(runID string) *sessionInjectTarget {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.active[runID]; st != nil {
		return st
	}
	// runID 不匹配时仍尽量带回当前唯一执行的节点，便于 node.inject_rejected 可归因。
	if len(r.active) == 1 {
		for _, st := range r.active {
			return st
		}
	}
	return nil
}

// sessionRunObserver 把一次运行期间被接受的插话归因到当前节点。
type sessionRunObserver struct {
	nodeID     string
	graphRunID string
	sessionID  string
	runID      string
	emit       func(typ string, data map[string]any)
}

func (o *sessionRunObserver) OnInject(text string) {
	if o == nil || o.emit == nil {
		return
	}
	summary := summarizeInjectText(text)
	o.emit("node.inject", map[string]any{
		"node_id":      o.nodeID,
		"run_id":       o.runID,
		"session_id":   o.sessionID,
		"graph_run_id": o.graphRunID,
		"text":         summary,
		"text_summary": summary,
	})
}

func summarizeInjectText(text string) string {
	s := strings.TrimSpace(text)
	if len([]rune(s)) <= sessionInjectEventTextSummary {
		return s
	}
	runes := []rune(s)
	return string(runes[:sessionInjectEventTextSummary]) + "…"
}

// Inject 通过 executor 向正在执行的 run 注入一条消息；被拒绝时写
// node.inject_rejected 事件。接受路径由 RunObserver.OnInject 写 node.inject。
func (r *sessionNodeRunner) Inject(ctx context.Context, node graph.NodeSpec, in graph.NodeInput, runID, text string) (bool, error) {
	if r == nil || r.exec == nil {
		err := errors.New("session executor unavailable")
		emitSessionEvent(in, "node.inject_rejected", withNodeID(node.ID, map[string]any{
			"run_id":       runID,
			"text_summary": summarizeInjectText(text),
			"reason":       err.Error(),
		}))
		return false, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	accepted, err := r.exec.Inject(ctx, runID, text)
	if err == nil && accepted {
		return true, nil
	}
	reason := "rejected"
	if err != nil {
		reason = err.Error()
	}
	emitSessionEvent(in, "node.inject_rejected", withNodeID(node.ID, map[string]any{
		"run_id":       runID,
		"graph_run_id": strings.TrimSpace(in.RunID),
		"text_summary": summarizeInjectText(text),
		"reason":       reason,
	}))
	return accepted, err
}

// InjectActive 按 runID 查当前节点并注入；供持有 session runID 但不在 node 上下文的
// 调用方使用（例如平台热插话）。被拒绝时同样写 node.inject_rejected。
func (r *sessionNodeRunner) InjectActive(ctx context.Context, runID, text string) (bool, error) {
	if r == nil || r.exec == nil {
		return false, errors.New("session executor unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	accepted, err := r.exec.Inject(ctx, runID, text)
	if err == nil && accepted {
		return true, nil
	}
	st := r.lookupActive(runID)
	if st != nil && st.emit != nil {
		reason := "rejected"
		if err != nil {
			reason = err.Error()
		}
		st.emit("node.inject_rejected", map[string]any{
			"node_id":      st.nodeID,
			"run_id":       runID,
			"session_id":   st.sessionID,
			"graph_run_id": st.graphRunID,
			"text_summary": summarizeInjectText(text),
			"reason":       reason,
		})
	} else {
		logging.For("agent").Warn("session inject 被拒绝但无活动节点可归因",
			"run_id", runID, "err", err)
	}
	return accepted, err
}

// RunNode 执行会话节点。
func (r *sessionNodeRunner) RunNode(ctx context.Context, node graph.NodeSpec, in graph.NodeInput) (res graph.NodeResult) {
	if r == nil || r.exec == nil {
		return failedSessionNode("session_executor_unavailable: 会话节点缺少 SessionExecutor，拒绝回退到普通 LLM")
	}
	sb := node.Agent.Session
	if sb == nil {
		return failedSessionNode("session_binding_missing: 节点未声明 Agent.Session")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 外部真实 webapp Claude 会话后端：用同一份执行逻辑，换掉底层 SessionExecutor。
	// 缺执行器时明确失败，绝不以本地 sessionapi 会话冒充外部 Claude 会话。
	if isWebappSessionBackend(sb.Backend) {
		we := WebappSessionExecutor()
		if we == nil {
			return failedSessionNode("session_executor_unavailable: webapp-claude 后端未注入 WebappSessionExecutor")
		}
		if we != r.exec {
			return r.withExecutor(we).RunNode(ctx, node, in)
		}
	}
	// 方案契约必须在占用会话/发送前完成校验；缺失或哈希不匹配直接失败。
	if _, cerr := loadPlanContractFromInput(in); cerr != nil {
		return failedSessionNode(cerr.Error())
	}

	stateKey := r.stateKey(in, node.ID)
	graphRunID := sessionGraphRunID(in)
	// ambiguous_send 一旦落定就禁止自动重发（图层重试/同 run 重派发均拦截），
	// 除非 Host 侧 RunArchive 已给出明确终态证据完成对账。
	// 空 RunID 没有稳定的跨 runner 身份，绝不能读取进程级 "\x00"+node 条目。
	if rec, ok := r.ambiguousRecord(stateKey, graphRunID != ""); ok {
		if graphRunID != "" {
			if blocked, proceed, handled := r.reconcileAmbiguous(ctx, node, in, graphRunID, stateKey, rec); handled {
				if !proceed {
					return blocked
				}
			} else {
				return failedSessionNode("ambiguous_send: 未对账的发送结果，禁止自动重发: " + ambiguousRecordReason(rec))
			}
		} else {
			return failedSessionNode("ambiguous_send: 未对账的发送结果，禁止自动重发: " + ambiguousRecordReason(rec))
		}
	}
	if ambiguousRegistryBlocked() {
		return failedSessionNode("ambiguous_send: registry_overflow: 未对账条目达到上限，已全局禁止自动重发，需先对账清理")
	}

	// 跨运行决策额度/截止时间检查：用 Replay 携带的 PendingState，而不是 in-run Revive.Count。
	maxRounds := sb.MaxDecisionRounds
	if maxRounds <= 0 {
		maxRounds = sessionDefaultDecisionRounds
	}
	if in.Revive != nil && in.Revive.Pending != nil {
		p := in.Revive.Pending
		if p.Kind == "" || p.Kind == "decision" {
			if p.Round > maxRounds {
				return failedSessionNode(fmt.Sprintf("decision_exhausted: round=%d max_decision_rounds=%d", p.Round, maxRounds))
			}
			if strings.TrimSpace(in.Revive.Response) == "" && p.DeadlineAt > 0 && r.nowMillis() > p.DeadlineAt {
				return failedSessionNode(fmt.Sprintf("decision_expired: deadline_at=%d now=%d", p.DeadlineAt, r.nowMillis()))
			}
		}
	}

	sessionID, scope, fallback, err := resolveSessionNodeID(sb, node, in)
	if err != nil {
		return failedSessionNode(err.Error())
	}
	if fallback {
		emitSessionEvent(in, "node.session.scope_fallback", withNodeID(node.ID, map[string]any{
			"requested_scope": "change",
			"effective_scope": "global",
			"session_id":      sessionID,
			"reason":          "missing_change_key",
			"graph_run_id":    strings.TrimSpace(in.RunID),
		}))
	}

	if err := r.ensureSessionNode(ctx, node, in, sb, sessionID); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return sessionContextFailure(ctxErr, sessionID, "")
		}
		return failedSessionNode(err.Error())
	}

	runID, err := r.exec.Reserve(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sessionapi.ErrBusy) {
			return r.handleSessionBusy(ctx, node, in, sb, sessionID, scope)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return sessionContextFailure(ctxErr, sessionID, "")
		}
		return failedSessionNode(fmt.Sprintf("session_reserve_failed: session=%s: %v", sessionID, err))
	}

	// 占位释放统一在 defer 中完成：覆盖正常返回、错误、ctx 取消与 panic。
	defer func() {
		if relErr := r.exec.Release(context.Background(), sessionID, runID); relErr != nil {
			emitSessionEvent(in, "node.session.reservation_leak", withNodeID(node.ID, map[string]any{
				"session_id": sessionID,
				"run_id":     runID,
				"error":      relErr.Error(),
			}))
			logging.For("agent").Warn("会话节点占位释放失败",
				"node", node.ID, "session_id", sessionID, "run_id", runID, "err", relErr)
			if res.Err == "" {
				res.Err = "reservation_leak: " + relErr.Error()
			} else {
				res.Err += "; reservation_leak: " + relErr.Error()
			}
		}
	}()

	busyCount := 0
	if in.Revive != nil && in.Revive.Count > 0 {
		busyCount = in.Revive.Count
	}
	waitMode := sb.Wait
	if waitMode == "" {
		waitMode = "fail_fast"
	}
	emitSessionEvent(in, "node.session.attached", withNodeID(node.ID, map[string]any{
		"session_id":   sessionID,
		"run_id":       runID,
		"graph_run_id": strings.TrimSpace(in.RunID),
		"wait":         waitMode,
		"busy_count":   busyCount,
		"scope":        scope,
	}))

	text := renderSessionNodePrompt(node, in)
	attempt := r.nextSendAttempt(stateKey)
	clientKey := fmt.Sprintf("%s:%s:%d", graphRunID, node.ID, attempt)
	emitSessionEvent(in, "node.session.send_intent", withNodeID(node.ID, map[string]any{
		"client_key":   clientKey,
		"attempt":      attempt,
		"session_id":   sessionID,
		"run_id":       runID,
		"graph_run_id": graphRunID,
		"text_summary": summarizeInjectText(text),
	}))

	obs := &sessionRunObserver{
		nodeID:     node.ID,
		graphRunID: graphRunID,
		sessionID:  sessionID,
		runID:      runID,
		emit: func(typ string, data map[string]any) {
			emitSessionEvent(in, typ, data)
		},
	}
	unregister := r.registerActive(runID, &sessionInjectTarget{
		nodeID: node.ID, graphRunID: graphRunID, sessionID: sessionID, runID: runID, emit: obs.emit,
	})
	// 外部执行器支持时传入稳定的发送意图键（graphRunID:nodeID:attempt），
	// 使 ambiguous/重试后的重发仍能按同一意图键去重，而不是每次 Reserve 都换新 key。
	turnKey := clientKey
	if graphRunID == "" {
		turnKey = fmt.Sprintf("%s:%s:%d", sessionID, node.ID, attempt)
	}
	var reply string
	var runErr error
	if tk, ok := r.exec.(sessionapi.TurnKeyedExecutor); ok {
		reply, runErr = tk.RunWithTurnKey(ctx, runID, turnKey, sessionID, text, obs)
	} else {
		reply, runErr = r.exec.Run(ctx, runID, sessionID, text, obs)
	}
	unregister()

	if runErr != nil {
		kind := classifySessionRunError(ctx, runErr)
		switch kind {
		case "ambiguous":
			reason := fmt.Sprintf("session=%s run_id=%s graph_run_id=%s client_key=%s: %v",
				sessionID, runID, graphRunID, clientKey, runErr)
			r.markAmbiguous(graphRunID, stateKey, reason, sessionID, runID, node.ID, attempt)
			emitSessionEvent(in, "node.session.ambiguous_send", withNodeID(node.ID, map[string]any{
				"session_id":   sessionID,
				"run_id":       runID,
				"graph_run_id": graphRunID,
				"client_key":   clientKey,
				"attempt":      attempt,
				"error":        runErr.Error(),
			}))
			errText := "ambiguous_send: 发送结果不可判定，禁止自动重发: " + reason
			if errors.Is(runErr, context.DeadlineExceeded) || strings.Contains(strings.ToLower(runErr.Error()), "timeout") ||
				strings.Contains(strings.ToLower(runErr.Error()), "deadline") {
				errText = "ambiguous_send: timeout: " + reason
			}
			return graph.NodeResult{Status: graph.NodeStatusFailed, Err: errText, ReviveAfter: 0}
		case "cancelled":
			return graph.NodeResult{
				Status: graph.NodeStatusFailed,
				Err:    fmt.Sprintf("session_run_cancelled: session=%s run_id=%s: %v", sessionID, runID, runErr),
			}
		default:
			return graph.NodeResult{
				Status: graph.NodeStatusFailed,
				Err:    fmt.Sprintf("session_run_failed: session=%s run_id=%s: %v", sessionID, runID, runErr),
			}
		}
	}

	tokens, tokensUnknown := r.sessionTokens(ctx, node, in, sessionID, runID)

	// 决策标记解析。
	decision, hasDecision := parseSessionDecision(reply)
	if hasDecision {
		switch strings.ToLower(strings.TrimSpace(sb.Decision)) {
		case "suspend":
			priorRound := 0
			if in.Revive != nil && in.Revive.Pending != nil && (in.Revive.Pending.Kind == "" || in.Revive.Pending.Kind == "decision") {
				priorRound = in.Revive.Pending.Round
			}
			round := priorRound + 1
			if decision.Round > round {
				round = decision.Round
			}
			if round > maxRounds {
				return graph.NodeResult{
					Status:        graph.NodeStatusFailed,
					Err:           fmt.Sprintf("decision_exhausted: round=%d max_decision_rounds=%d session=%s run_id=%s", round, maxRounds, sessionID, runID),
					Tokens:        tokens,
					TokensUnknown: tokensUnknown,
				}
			}
			deadlineAt := decision.DeadlineAt
			if deadlineAt == 0 && decision.DeadlineSec > 0 {
				deadlineAt = r.nowMillis() + int64(decision.DeadlineSec)*1000
			}
			if deadlineAt > 0 && r.nowMillis() > deadlineAt {
				return graph.NodeResult{
					Status:        graph.NodeStatusFailed,
					Err:           fmt.Sprintf("decision_expired: deadline_at=%d now=%d session=%s run_id=%s", deadlineAt, r.nowMillis(), sessionID, runID),
					Tokens:        tokens,
					TokensUnknown: tokensUnknown,
				}
			}
			prompt := strings.TrimSpace(decision.Prompt)
			if prompt == "" {
				prompt = "会话请求决策确认，请回复以继续。"
			}
			reqID := strings.TrimSpace(decision.RequestID)
			if reqID == "" {
				reqID = fmt.Sprintf("%s:%s:r%d", graphRunID, node.ID, round)
			}
			pending := &graph.PendingWait{
				Kind:       "decision",
				Prompt:     prompt,
				Round:      round,
				DeadlineAt: deadlineAt,
				RequestID:  reqID,
			}
			emitSessionEvent(in, "node.session.suspended", withNodeID(node.ID, map[string]any{
				"session_id":     sessionID,
				"run_id":         runID,
				"graph_run_id":   graphRunID,
				"pending_kind":   pending.Kind,
				"prompt":         pending.Prompt,
				"round":          pending.Round,
				"deadline_at":    pending.DeadlineAt,
				"request_id":     pending.RequestID,
				"session_run_id": runID,
			}))
			return graph.NodeResult{
				Status:        graph.NodeStatusSuspended,
				Err:           "decision_requested: " + prompt,
				Tokens:        tokens,
				TokensUnknown: tokensUnknown,
				Pending:       pending,
			}
		case "inject":
			// inject 模式允许插话，不因决策标记挂起。
		default:
			// none（或未声明）：带决策标记只告警，按普通完成处理。
			logging.For("agent").Warn("会话回复带 decision_requested 标记，但绑定 decision 不是 suspend，按完成处理",
				"node", node.ID, "session_id", sessionID, "run_id", runID, "decision", sb.Decision)
		}
	}

	return graph.NodeResult{
		Status:        graph.NodeStatusCompleted,
		Output:        reply,
		Tokens:        tokens,
		TokensUnknown: tokensUnknown,
	}
}

func failedSessionNode(err string) graph.NodeResult {
	return graph.NodeResult{Status: graph.NodeStatusFailed, Err: err, ReviveAfter: 0}
}

func sessionContextFailure(ctxErr error, sessionID, runID string) graph.NodeResult {
	base := fmt.Sprintf("session=%s", sessionID)
	if runID != "" {
		base += " run_id=" + runID
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return graph.NodeResult{Status: graph.NodeStatusFailed, Err: fmt.Sprintf("timeout: %s: %v", base, ctxErr)}
	}
	return graph.NodeResult{Status: graph.NodeStatusFailed, Err: fmt.Sprintf("cancelled: %s: %v", base, ctxErr)}
}

func (r *sessionNodeRunner) sessionTokens(ctx context.Context, node graph.NodeSpec, in graph.NodeInput, sessionID, runID string) (int64, bool) {
	usage, err := r.exec.Tokens(ctx, runID)
	if err != nil || usage == nil {
		data := map[string]any{
			"session_id": sessionID,
			"run_id":     runID,
		}
		if err != nil {
			// 错误也在 tokens_unknown 上留痕，但不改变运行成功结论（用量未知 ≠ 运行失败）。
			data["error"] = err.Error()
		}
		emitSessionEvent(in, "node.session.tokens_unknown", withNodeID(node.ID, data))
		return 0, true
	}
	return int64(usage.In) + int64(usage.Out), false
}

func (r *sessionNodeRunner) handleSessionBusy(
	ctx context.Context, node graph.NodeSpec, in graph.NodeInput,
	sb *graph.SessionBinding, sessionID, scope string,
) graph.NodeResult {
	waitMode := strings.ToLower(strings.TrimSpace(sb.Wait))
	if waitMode == "" {
		waitMode = "fail_fast"
	}
	if waitMode != "retry_or_fail" {
		return failedSessionNode(fmt.Sprintf("session_busy: session=%s wait=%s", sessionID, waitMode))
	}

	k := 0
	if in.Revive != nil && in.Revive.Count > 0 {
		k = in.Revive.Count
	}
	effectiveMax := sb.MaxBusyRetries
	if effectiveMax <= 0 {
		maxRevives := graph.DefaultMaxRevives
		if node.Suspend != nil && node.Suspend.MaxRevives > 0 {
			maxRevives = node.Suspend.MaxRevives
		}
		effectiveMax = maxRevives
	}
	if effectiveMax <= 0 || k >= effectiveMax {
		return failedSessionNode(fmt.Sprintf("busy_exhausted: session=%s busy_count=%d max_busy_retries=%d", sessionID, k, effectiveMax))
	}

	wait := sessionBusyBackoff(k)
	perWaitCapSec := sessionBusyPerWaitHardCapSec
	if node.Suspend != nil && node.Suspend.MaxWaitSec > 0 && node.Suspend.MaxWaitSec < perWaitCapSec {
		perWaitCapSec = node.Suspend.MaxWaitSec
	}
	if sb.MaxWaitSec > 0 && sb.MaxWaitSec < perWaitCapSec {
		perWaitCapSec = sb.MaxWaitSec
	}
	clamped := false
	if maxWait := time.Duration(perWaitCapSec) * time.Second; maxWait > 0 && wait > maxWait {
		wait = maxWait
		clamped = true
	}
	if sb.MaxWaitSec > 0 {
		total := time.Duration(0)
		for i := 0; i <= k; i++ {
			w := sessionBusyBackoff(i)
			if maxWait := time.Duration(perWaitCapSec) * time.Second; maxWait > 0 && w > maxWait {
				w = maxWait
			}
			total += w
		}
		if total > time.Duration(sb.MaxWaitSec)*time.Second {
			return failedSessionNode(fmt.Sprintf("busy_exhausted: session=%s busy_count=%d total_wait_ms=%d max_wait_sec=%d",
				sessionID, k, total.Milliseconds(), sb.MaxWaitSec))
		}
	}
	if wait <= 0 {
		// 理论不可达（backoff 最小 2s，per-wait 上限 >0）；防御性避免 ReviveAfter=0 的终局挂起。
		wait = sessionBusyBackoffBase
	}

	emitSessionEvent(in, "node.session.busy", withNodeID(node.ID, map[string]any{
		"session_id":      sessionID,
		"graph_run_id":    strings.TrimSpace(in.RunID),
		"wait":            waitMode,
		"busy_count":      k,
		"revive_after_ms": wait.Milliseconds(),
		"backoff_ms":      wait.Milliseconds(),
		"clamped":         clamped,
		"scope":           scope,
	}))
	return graph.NodeResult{
		Status:      graph.NodeStatusSuspended,
		Err:         fmt.Sprintf("session_busy: session=%s busy_count=%d", sessionID, k+1),
		ReviveAfter: wait,
	}
}

func sessionBusyBackoff(k int) time.Duration {
	if k < 0 {
		k = 0
	}
	d := sessionBusyBackoffBase
	for i := 0; i < k; i++ {
		if d >= sessionBusyBackoffCap {
			return sessionBusyBackoffCap
		}
		d *= 2
	}
	if d > sessionBusyBackoffCap {
		return sessionBusyBackoffCap
	}
	return d
}

func (r *sessionNodeRunner) ensureSessionNode(
	ctx context.Context, node graph.NodeSpec, in graph.NodeInput,
	sb *graph.SessionBinding, sessionID string,
) error {
	existing, getErr := r.exec.Get(ctx, sessionID)
	if getErr != nil {
		if errors.Is(getErr, sessionapi.ErrNotFound) || strings.Contains(strings.ToLower(getErr.Error()), "not found") ||
			strings.Contains(strings.ToLower(getErr.Error()), "session_not_found") {
			if strings.ToLower(strings.TrimSpace(sb.OnMissing)) != "create" {
				return fmt.Errorf("session_not_found:%s", sessionID)
			}
			spec, err := buildSessionCreateSpec(node, in, sb, sessionID)
			if err != nil {
				return err
			}
			if err := r.exec.CreateIfAbsent(ctx, spec, sessionapi.SpecHash(spec)); err != nil {
				return normalizeSessionCreateErr(sessionID, err)
			}
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("session_get_failed:%s: %w", sessionID, getErr)
	}

	// 已存在：声明了模板时按规范化 Spec hash 做 fail-closed 漂移检测。
	// OnMissing=create 是显式创建路径：模板必须存在且 hash 必须一致，再走 CAS
	// CreateIfAbsent（并发创建只落地一次）。OnMissing!=create 时若已有规格带
	// 行为字段（Cwd/ModelAlias/...）也与模板比对；极简测试/历史会话只有 ID 时
	// 不因模板默认值差异误杀。
	onMissingCreate := strings.ToLower(strings.TrimSpace(sb.OnMissing)) == "create"
	if strings.TrimSpace(sb.Template) != "" {
		spec, specErr := buildSessionCreateSpec(node, in, sb, sessionID)
		if specErr != nil {
			if onMissingCreate {
				return specErr
			}
			// 非创建路径：模板暂不可解析时复用既有会话，不阻断执行。
			logging.For("agent").Warn("会话已存在但模板不可解析，复用既有会话",
				"node", node.ID, "session_id", sessionID, "template", sb.Template, "err", specErr)
			return nil
		}
		if onMissingCreate || sessionSpecHasBehavior(existing) {
			expectedHash := sessionapi.SpecHash(spec)
			if existingHash := sessionapi.SpecHash(existing); existingHash != expectedHash {
				return fmt.Errorf("template_mismatch: session=%s existing_hash=%s expected_hash=%s",
					sessionID, existingHash, expectedHash)
			}
		}
		// 已存在且 hash 一致：直接复用，不再调用 CreateIfAbsent（创建只发生一次）。
	}
	return nil
}

// sessionSpecHasBehavior 判断已有 Spec 是否携带可比较的行为字段（用于漂移检测；
// 只有 ID/Name 的空壳会话不拿去和模板默认值硬比）。
func sessionSpecHasBehavior(spec sessionapi.Spec) bool {
	return strings.TrimSpace(spec.SystemPrompt) != "" ||
		strings.TrimSpace(spec.Cwd) != "" ||
		strings.TrimSpace(spec.ModelAlias) != "" ||
		strings.TrimSpace(spec.ToolProfile) != "" ||
		spec.AllowedTools != nil ||
		spec.MaxRunTokens != 0 ||
		strings.TrimSpace(spec.App) != "" ||
		strings.TrimSpace(spec.AppRef) != ""
}

func normalizeSessionCreateErr(sessionID string, err error) error {
	if errors.Is(err, sessionapi.ErrTemplateMismatch) || strings.Contains(err.Error(), "template_mismatch") {
		return fmt.Errorf("template_mismatch: session=%s: %w", sessionID, err)
	}
	if errors.Is(err, sessionapi.ErrInvalidSpec) {
		return fmt.Errorf("invalid_session_id: session=%s: %w", sessionID, err)
	}
	return fmt.Errorf("session_create_failed:%s: %w", sessionID, err)
}

func buildSessionCreateSpec(node graph.NodeSpec, in graph.NodeInput, sb *graph.SessionBinding, sessionID string) (sessionapi.Spec, error) {
	override := sessionapi.Spec{ID: sessionID}
	if v := firstParam(in, "session.name", "session_name"); v != "" {
		override.Name = v
	}
	if v := firstParam(in, "session.system_prompt", "system_prompt"); v != "" {
		override.SystemPrompt = v
	}
	if v := firstParam(in, "session.cwd", "cwd", "repo_path", "worktree"); v != "" {
		override.Cwd = v
	}
	if v := firstParam(in, "session.model_alias", "model_alias", "model"); v != "" {
		override.ModelAlias = v
	}
	if v := firstParam(in, "session.tool_profile", "tool_profile"); v != "" {
		override.ToolProfile = v
	}
	if v := firstParam(in, "session.app", "app"); v != "" {
		override.App = v
	}
	if v := firstParam(in, "session.app_ref", "app_ref"); v != "" {
		override.AppRef = v
	}
	if v := firstParam(in, "session.max_run_tokens", "max_run_tokens"); v != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 0 {
			return sessionapi.Spec{}, fmt.Errorf("session_invalid_max_run_tokens:%q", v)
		}
		override.MaxRunTokens = n
	}
	if raw, ok := firstParamOK(in, "session.allowed_tools", "allowed_tools"); ok {
		raw = strings.TrimSpace(raw)
		var tools []string
		if strings.HasPrefix(raw, "[") {
			if err := json.Unmarshal([]byte(raw), &tools); err != nil {
				return sessionapi.Spec{}, fmt.Errorf("session_invalid_allowed_tools:%q", raw)
			}
		} else if raw != "" {
			for _, item := range strings.Split(raw, ",") {
				if s := strings.TrimSpace(item); s != "" {
					tools = append(tools, s)
				}
			}
		}
		if tools == nil {
			tools = []string{}
		}
		override.AllowedTools = &tools
	}
	if override.App == "" {
		override.App = sessionInternalApp
	}

	templateName := strings.TrimSpace(sb.Template)
	if isWebappSessionBackend(sb.Backend) {
		// 外部 webapp Claude 模板由 webapp 服务侧定义与校验 hash；claude-go 只传
		// 身份/仓库/owner/change 绑定。这里只填 Get 也会回传的字段，保证 SpecHash
		// 漂移检测比对的是同一套最小投影。
		if templateName == "" {
			return sessionapi.Spec{}, fmt.Errorf("session_template_required: webapp-claude 后端必须声明 session.template")
		}
		owner := firstParam(in, "owner_id", "user_id", "session.owner_id")
		change := firstParam(in, "change_key", "changeKey", "review_id", "pr_id", "session.change_key")
		cwd := firstParam(in, "session.cwd", "cwd", "worktree", "repo_path")
		return sessionapi.Spec{
			ID:        sessionID,
			Name:      sessionID,
			Backend:   "webapp-claude",
			Template:  templateName,
			OwnerID:   owner,
			ChangeKey: change,
			Cwd:       cwd,
		}, nil
	}

	var spec sessionapi.Spec
	if templateName == "" {
		spec = override
	} else {
		tpl, ok := sessionapi.LookupTemplate(templateName)
		if !ok {
			return sessionapi.Spec{}, fmt.Errorf("session_template_not_found:%s", templateName)
		}
		// 确保 App 默认在模板为空时也成立：先构造 override 的 App（若显式覆盖则保留）。
		spec = sessionapi.MergeTemplate(tpl, override)
	}
	if spec.ID == "" {
		spec.ID = sessionID
	}
	if spec.Name == "" {
		spec.Name = spec.ID
	}
	if spec.App == "" {
		spec.App = sessionInternalApp
	}
	return spec, nil
}

func resolveSessionNodeID(sb *graph.SessionBinding, node graph.NodeSpec, in graph.NodeInput) (string, string, bool, error) {
	scope := strings.ToLower(strings.TrimSpace(sb.Scope))
	if scope == "" {
		scope = sessionDefaultChangeScope
	}
	switch scope {
	case "global", "change", "run":
	default:
		return "", scope, false, fmt.Errorf("invalid_session_scope:%s", scope)
	}

	// ephemeral: 固定 20 字符摘要 ID，运行期仍按白名单校验。
	if strings.TrimSpace(sb.Ephemeral) != "" {
		graphRunID := strings.TrimSpace(in.RunID)
		if graphRunID == "" {
			graphRunID = firstParam(in, "run_id", "run.id", "graph_run_id")
		}
		ephemBody := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(sb.Ephemeral), "run:"))
		expanded := strings.ReplaceAll(ephemBody, "{runId}", graphRunID)
		expanded = strings.ReplaceAll(expanded, "{run_id}", graphRunID)
		if strings.TrimSpace(expanded) == "" || strings.Contains(expanded, "{runId}") || strings.Contains(expanded, "{run_id}") {
			return "", "run", false, fmt.Errorf("invalid_session_id: ephemeral 需要非空 runId (ephemeral=%q)", sb.Ephemeral)
		}
		sum := sha256.Sum256([]byte(expanded + "\x00" + node.ID))
		id := "ses-" + hex.EncodeToString(sum[:])[:16]
		if !validSessionNodeID(id) {
			return "", "run", false, fmt.Errorf("invalid_session_id:%s", id)
		}
		return id, "run", false, nil
	}

	baseName := sessionBaseName(sb.Template, node.ID)
	if explicit := strings.TrimSpace(sb.ID); explicit != "" {
		if !validSessionNodeID(explicit) {
			return "", scope, false, fmt.Errorf("invalid_session_id:%s", explicit)
		}
		return explicit, scope, false, nil
	}

	switch scope {
	case "global":
		id := truncateSessionBase(baseName, 64)
		if !validSessionNodeID(id) {
			return "", scope, false, fmt.Errorf("invalid_session_id:%s", id)
		}
		return id, "global", false, nil
	case "run":
		graphRunID := strings.TrimSpace(in.RunID)
		if graphRunID == "" {
			graphRunID = firstParam(in, "run_id", "run.id", "graph_run_id")
		}
		if graphRunID == "" {
			return "", "run", false, fmt.Errorf("invalid_session_id: scope=run 需要 runId")
		}
		sum := sha256.Sum256([]byte(graphRunID + "\x00" + node.ID))
		id := "ses-" + hex.EncodeToString(sum[:])[:16]
		if !validSessionNodeID(id) {
			return "", "run", false, fmt.Errorf("invalid_session_id:%s", id)
		}
		return id, "run", false, nil
	case "change":
		changeKey := firstParam(in, "change_key", "changeKey", "review_id", "pr_id")
		if strings.TrimSpace(changeKey) == "" {
			// 缺失 changeKey 回落 global 固定 id，并显式写 scope_fallback。
			id := truncateSessionBase(baseName, 64)
			if !validSessionNodeID(id) {
				return "", "global", false, fmt.Errorf("invalid_session_id:%s", id)
			}
			return id, "global", true, nil
		}
		sum := sha256.Sum256([]byte(strings.TrimSpace(changeKey)))
		id := truncateSessionBase(baseName, 51) + "-" + hex.EncodeToString(sum[:])[:12]
		if !validSessionNodeID(id) {
			return "", scope, false, fmt.Errorf("invalid_session_id:%s", id)
		}
		return id, "change", false, nil
	}
	return "", scope, false, fmt.Errorf("invalid_session_scope:%s", scope)
}

func sessionBaseName(template, nodeID string) string {
	t := strings.TrimSpace(template)
	if t != "" {
		// 模板名 → 会话 id 前缀：verify.reviewer → verify-reviewer；其余统一把
		// 非白名单字符换成 '-'，保证结果满足 session id 白名单。
		name := strings.NewReplacer(".", "-", "/", "-", "\\", "-", ":", "-", " ", "-").Replace(t)
		if validSessionNodeID(name) {
			return name
		}
		var b strings.Builder
		for _, ch := range name {
			switch {
			case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9', ch == '-', ch == '_', ch == '.':
				b.WriteRune(ch)
			default:
				b.WriteByte('-')
			}
		}
		name = strings.Trim(b.String(), "-.")
		if name != "" {
			return name
		}
	}
	n := strings.TrimSpace(nodeID)
	if validSessionNodeID(n) {
		return n
	}
	return "session"
}

func truncateSessionBase(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return strings.TrimRight(s[:maxLen], "-.")
}

func validSessionNodeID(id string) bool {
	if !sessionNodeIDPattern.MatchString(id) {
		return false
	}
	if strings.HasPrefix(id, ".") {
		return false
	}
	if strings.ContainsAny(id, `/\`) {
		return false
	}
	return true
}

func renderSessionNodePrompt(node graph.NodeSpec, in graph.NodeInput) string {
	if in.Revive != nil && strings.TrimSpace(in.Revive.Response) != "" {
		return in.Revive.Response
	}
	tmpl := node.Agent.Prompt
	if strings.TrimSpace(tmpl) == "" {
		tmpl = firstParam(in, "prompt", "message", "text")
	}
	objective := strings.TrimSpace(in.Objective)
	if objective == "" {
		objective = firstParam(in, "objective")
	}

	prevKeys := make([]string, 0, len(in.PrevOutputs))
	for k := range in.PrevOutputs {
		prevKeys = append(prevKeys, k)
	}
	// 确定性顺序（键名排序），避免提示词因 map 遍历顺序漂移。
	for i := 1; i < len(prevKeys); i++ {
		for j := i; j > 0 && prevKeys[j] < prevKeys[j-1]; j-- {
			prevKeys[j], prevKeys[j-1] = prevKeys[j-1], prevKeys[j]
		}
	}
	var prevParts []string
	for _, k := range prevKeys {
		prevParts = append(prevParts, fmt.Sprintf("### %s\n%s", k, summarizeDependency(in.PrevOutputs[k])))
	}
	prevResult := strings.Join(prevParts, "\n\n")

	rendered := substituteStagePlaceholders(tmpl, objective, prevResult, in.PrevOutputs)
	for k, v := range in.PrevOutputs {
		rendered = strings.ReplaceAll(rendered, "{node."+k+"}", summarizeDependency(v))
	}
	runID := strings.TrimSpace(in.RunID)
	if runID == "" {
		runID = firstParam(in, "run_id", "run.id", "graph_run_id")
	}
	rendered = strings.ReplaceAll(rendered, "{runId}", runID)
	rendered = strings.ReplaceAll(rendered, "{run_id}", runID)
	if planCtx := appendPlanContextForNode(in, node.ID); planCtx != "" {
		rendered += planCtx
	}
	return rendered
}

type sessionDecisionRequest struct {
	Prompt      string
	Round       int
	DeadlineAt  int64
	DeadlineSec int64
	RequestID   string
}

func parseSessionDecision(reply string) (sessionDecisionRequest, bool) {
	candidates := extractJSONObjectCandidates(reply)
	for i := len(candidates) - 1; i >= 0; i-- {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(candidates[i]), &obj); err != nil {
			continue
		}
		raw, ok := obj["decision_requested"]
		if !ok {
			continue
		}
		var out sessionDecisionRequest
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" || trimmed == "null" || trimmed == "false" {
			continue
		}
		var asString string
		if err := json.Unmarshal(raw, &asString); err == nil {
			out.Prompt = strings.TrimSpace(asString)
			return out, true
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			// 非对象（例如 true）也视为出现决策标记，使用默认 prompt。
			return out, true
		}
		out.Prompt = stringFromAnyMap(m, "prompt", "question", "message", "text", "summary")
		out.RequestID = stringFromAnyMap(m, "request_id", "requestId", "id")
		out.Round = intFromAnyMap(m, "round")
		out.DeadlineAt = int64FromAnyMap(m, "deadline_at", "deadlineAt", "deadline_ms", "deadlineMs", "deadline_unix_ms")
		out.DeadlineSec = int64FromAnyMap(m, "deadline_sec", "deadlineSec", "deadline_seconds", "deadlineSeconds", "ttl_sec", "ttlSec", "timeout_sec", "timeoutSec")
		if out.DeadlineAt == 0 && out.DeadlineSec == 0 {
			// 也允许嵌套在 decision_requested.deadline 对象中：{"deadline_at": ...}
			if dm, ok := m["deadline"].(map[string]any); ok {
				out.DeadlineAt = int64FromAnyMap(dm, "at", "deadline_at", "deadlineAt", "unix_ms")
				out.DeadlineSec = int64FromAnyMap(dm, "sec", "seconds", "ttl_sec")
			}
		}
		return out, true
	}
	return sessionDecisionRequest{}, false
}

func stringFromAnyMap(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func intFromAnyMap(m map[string]any, keys ...string) int {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if n, ok := anyToInt64(v); ok {
				return int(n)
			}
		}
	}
	return 0
}

func int64FromAnyMap(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if n, ok := anyToInt64(v); ok {
				return n
			}
			if s, ok := v.(string); ok {
				if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
					return n
				}
			}
		}
	}
	return 0
}

func anyToInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case float32:
		return int64(x), true
	case int:
		return int64(x), true
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	}
	return 0, false
}

func firstParam(in graph.NodeInput, keys ...string) string {
	v, _ := firstParamOK(in, keys...)
	return v
}

func firstParamOK(in graph.NodeInput, keys ...string) (string, bool) {
	if in.Params == nil {
		return "", false
	}
	for _, k := range keys {
		if v, ok := in.Params[k]; ok {
			return v, true
		}
	}
	return "", false
}

func classifySessionRunError(_ context.Context, err error) string {
	if err == nil {
		return ""
	}
	// 外部会话服务明确回报的终态取消：与本地 ctx 取消/超时区分，分类为 cancelled。
	if errors.Is(err, sessionapi.ErrRunCancelled) {
		return "cancelled"
	}
	lower := strings.ToLower(err.Error())
	isContextErr := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)

	// 执行器已经给出明确终态时，调用方 ctx 恰好也结束不能把业务失败改写成
	// ambiguous/cancelled。显式终态标记还要先于下面的宽泛网络子串匹配，避免把
	// "run failed: tool reported connection refused" 误当成传输结果未知。
	if !isContextErr {
		for _, marker := range []string{
			"run failed", "run_failed", "business failure", "business error",
			"validation failed", "final response contract",
		} {
			if strings.Contains(lower, marker) {
				return "failed"
			}
		}
	}

	// runErr 本身比 ctx 更能代表本次发送结果。只有错误确实是取消、deadline
	// 或传输中断等无法判定落地与否的情况，才进入 cancelled/ambiguous。
	if errors.Is(err, context.DeadlineExceeded) {
		return "ambiguous"
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	// 连接/调度/超时/未知类错误：无法确认会话 run 是否已经落地，按 ambiguous 处理。
	for _, needle := range []string{
		"timed out", "timeout", "deadline", "connection", "connect", "eof",
		"broken pipe", "reset by peer", "refused", "unavailable", "unknown",
		"ambiguous", "i/o", "network", "temporary", "interrupted", "lost",
	} {
		if strings.Contains(lower, needle) {
			return "ambiguous"
		}
	}
	if strings.Contains(lower, "canceled") || strings.Contains(lower, "cancelled") {
		return "cancelled"
	}
	// 其余都是执行器直接返回的非 ctx 终态错误（业务校验、hook、非零退出等）。
	// 不能仅凭调用方 ctx 同时为 canceled/deadline 就推翻这个明确结论。
	return "failed"
}
