package sessionworker

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/admission"
	"github.com/anthropic/claude-go/pkg/workspace"
)

// Router 会话级多 worker 路由。进程级单例; 每个被路由的会话在这里开一个
// sessionState (workers + ledger + mux)。
type Router struct {
	mu       sync.Mutex
	cfg      Config
	sessions map[string]*sessionState

	admit   *admission.Controller
	factory RuntimeFactory
	ws      *workspace.Manager
	class   Classifier
	repoOf  RepoResolver

	msgSeq  uint64
	counter RouterCounter
}

// RouterCounter 路由计数 (监控面)。
type RouterCounter struct {
	MessagesTotal    uint64            `json:"messagesTotal"`
	ByMode           map[string]uint64 `json:"byMode"`
	WorkersSpawned   uint64            `json:"workersSpawned"`
	SteerInjected    uint64            `json:"steerInjected"`
	SteerReclaimed   uint64            `json:"steerReclaimed"`
	ClassifyCalls    uint64            `json:"classifyCalls"`
	ClassifyAccepted uint64            `json:"classifyAccepted"`
}

// sessionState 一个被路由会话的全部状态。
type sessionState struct {
	sessionID string
	workers   map[string]*Worker
	order     []string // workerID 创建序
	ledger    *MessageLedger
	mux       *EventMux
	workerSeq int
	ctx       context.Context
	cancel    context.CancelFunc
}

// NewRouter 构造。repoOf 可为 nil (非仓内会话 → 永不做 worktree 隔离)。
func NewRouter(cfg Config, admit *admission.Controller, factory RuntimeFactory, ws *workspace.Manager, class Classifier, repoOf RepoResolver) *Router {
	return &Router{
		cfg:      cfg.normalize(),
		sessions: map[string]*sessionState{},
		admit:    admit,
		factory:  factory,
		ws:       ws,
		class:    class,
		repoOf:   repoOf,
		counter:  RouterCounter{ByMode: map[string]uint64{}},
	}
}

// SetConfig 在线换配置 (sseWorkers 段热加载)。
func (r *Router) SetConfig(cfg Config) {
	r.mu.Lock()
	r.cfg = cfg.normalize()
	r.mu.Unlock()
}

// Config 当前配置。
func (r *Router) Config() Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg
}

func (r *Router) config() Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg
}

// ensureSession 取 (必要时建) 会话状态。
func (r *Router) ensureSession(sessionID string) *sessionState {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.sessions[sessionID]; ok {
		return s
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &sessionState{
		sessionID: sessionID,
		workers:   map[string]*Worker{},
		ledger:    newMessageLedger(),
		mux:       newEventMux(),
		ctx:       ctx,
		cancel:    cancel,
	}
	r.sessions[sessionID] = s
	return s
}

// getSession .
func (r *Router) getSession(sessionID string) (*sessionState, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[sessionID]
	return s, ok
}

// Submit 路由一条消息。是 POST /api/sessions/{id}/workers/messages 的底座。
//
// 判定序: 显式 → 文件指纹亲和 → LLM 分类器 → 新 worker; 投递: 在跑 steer,
// 否则 inbox。返回的结果带 sessionSeq, 客户端可据此对 SSE 流对账。
func (r *Router) Submit(ctx context.Context, sessionID string, msg IncomingMessage) (*SubmissionResult, error) {
	cfg := r.config()
	if !cfg.Enabled || !cfg.Route {
		return nil, fmt.Errorf("sessionworker: 路由未启用")
	}
	if strings.TrimSpace(msg.Text) == "" {
		return nil, fmt.Errorf("text 不能为空")
	}
	r.mu.Lock()
	r.msgSeq++
	seqN := r.msgSeq
	r.mu.Unlock()
	msg.ID = ensureID(msg.ID, seqN)
	if msg.At.IsZero() {
		msg.At = time.Now()
	}

	s := r.ensureSession(sessionID)
	entry := &LedgerEntry{
		MessageID: msg.ID, Text: msg.Text, From: msg.From,
		ReplyTo: msg.ReplyTo, ThreadID: msg.ThreadID,
		State: MsgPending, EnqueuedAt: msg.At,
	}
	s.ledger.Put(entry)

	target, mode, err := r.resolveTarget(ctx, s, msg)
	if err != nil {
		return nil, err
	}
	entry.WorkerID = target.ID
	mode = applyDeliveryPreference(target, mode, msg.Delivery)

	switch mode {
	case ModeSteer:
		ok := target.InjectSteer(msg.ID, msg.Text)
		if ok {
			entry.State = MsgSteered
			entry.Mode = ModeSteer
			s.ledger.Put(entry)
			r.countMode(ModeSteer)
			r.mu.Lock()
			r.counter.SteerInjected++
			r.mu.Unlock()
			seq := s.mux.Append(SessionEvent{Kind: EvSteerInjected, WorkerID: target.ID, MessageID: msg.ID, Mode: ModeSteer, At: time.Now()})
			return &SubmissionResult{MessageID: msg.ID, WorkerID: target.ID, Mode: ModeSteer, State: MsgSteered, SessionSeq: seq}, nil
		}
		// race: turn 恰好结束/引擎没起 —— 回落 inbox (next_turn 语义, 不丢)
		mode = ModeNextTurn
		fallthrough
	case ModeNextTurn, ModeNewTurn, ModeQueued, ModeNewWorker:
		entry.State = MsgInbox
		entry.Mode = mode
		s.ledger.Put(entry)
		target.Append(entry)
		r.countMode(mode)
		seq := s.mux.Append(SessionEvent{Kind: EvInboxAppended, WorkerID: target.ID, MessageID: msg.ID, Mode: mode, Text: shortOf(msg.Text, 80), At: time.Now()})
		return &SubmissionResult{MessageID: msg.ID, WorkerID: target.ID, Mode: mode, State: MsgInbox, SessionSeq: seq}, nil
	default:
		return nil, fmt.Errorf("sessionworker: 未知投递模式 %q", mode)
	}
}

// applyDeliveryPreference 对已命中已有 worker 的投递模式应用调用方偏好。
// 新 worker / 槽位上限排队两种模式保持原样 ("new_worker" / "queued" 语义不能被覆盖丢真)。
func applyDeliveryPreference(target *Worker, mode, delivery string) string {
	if mode == ModeNewWorker || mode == ModeQueued || target == nil {
		return mode
	}
	switch strings.ToLower(strings.TrimSpace(delivery)) {
	case "queue", "next_turn", "inbox":
		switch target.State() {
		case StateRunning, StateWaitingUser:
			return ModeNextTurn
		default:
			return ModeNewTurn
		}
	case "steer":
		switch target.State() {
		case StateRunning, StateWaitingUser:
			return ModeSteer
		default:
			return ModeNewTurn
		}
	case "new_turn":
		return ModeNewTurn
	}
	return mode
}

func (r *Router) countMode(m string) {
	r.mu.Lock()
	r.counter.MessagesTotal++
	r.counter.ByMode[m]++
	r.mu.Unlock()
}

// resolveTarget 路由判定。返回目标 worker 与投递模式。
func (r *Router) resolveTarget(ctx context.Context, s *sessionState, msg IncomingMessage) (*Worker, string, error) {
	cfg := r.config()

	// ① 显式
	if id := strings.TrimSpace(msg.WorkerID); id != "" {
		w, ok := s.workers[id]
		if !ok || w.Stopped() {
			return nil, "", fmt.Errorf("worker %s 不存在或已停止", id)
		}
		return w, deliveryFor(w), nil
	}
	if id := strings.TrimSpace(msg.ReplyTo); id != "" {
		if e, ok := s.ledger.Get(id); ok && e.WorkerID != "" {
			if w, ok2 := s.workers[e.WorkerID]; ok2 && !w.Stopped() {
				return w, deliveryFor(w), nil
			}
		}
	}
	if id := strings.TrimSpace(msg.ThreadID); id != "" {
		// 线程亲和: 该线程最近一条消息的 worker
		for _, e := range s.ledger.Recent(100) {
			if e.ThreadID == id && e.WorkerID != "" {
				if w, ok := s.workers[e.WorkerID]; ok && !w.Stopped() {
					return w, deliveryFor(w), nil
				}
			}
		}
	}

	// ② 确定性文件指纹亲和
	if hits := r.matchByFiles(s, msg.Text); len(hits) == 1 {
		return hits[0], deliveryFor(hits[0]), nil
	}

	// ③ LLM 分类器 (可选)
	if r.class != nil && len(s.workers) > 0 {
		if w, ok := r.classify(ctx, s, msg.Text); ok {
			return w, deliveryFor(w), nil
		}
	}

	// ④ 新 worker (受 maxWorkersPerSession 约束)
	maxW := cfg.MaxWorkersPerSession
	if mc := r.admit.Config().MaxWorkersPerSession; mc > 0 && mc < maxW {
		maxW = mc // 两个配置取严的
	}
	active := 0
	for _, w := range s.workers {
		if !w.Stopped() {
			active++
		}
	}
	if active >= maxW {
		// 上限到了: 挑 inbox 最短的活着的 worker 代排 (queued 模式)
		var best *Worker
		for _, w := range s.workers {
			if w.Stopped() {
				continue
			}
			if best == nil || w.InboxLen() < best.InboxLen() {
				best = w
			}
		}
		if best == nil {
			return nil, "", fmt.Errorf("会话 %s 没有可用 worker", s.sessionID)
		}
		return best, ModeQueued, nil
	}
	w, err := r.spawnWorker(s, msg)
	if err != nil {
		return nil, "", err
	}
	return w, ModeNewWorker, nil
}

// deliveryFor 按 worker 当前状态选投递方式。
func deliveryFor(w *Worker) string {
	switch w.State() {
	case StateRunning, StateWaitingUser:
		return ModeSteer
	default:
		return ModeNewTurn
	}
}

// matchByFiles 文件指纹亲和: 消息里的路径 token 命中 worker 触及过的文件。
// 多命中不指派 (歧义), 交给分类器/新 worker。
func (r *Router) matchByFiles(s *sessionState, text string) []*Worker {
	paths := extractPaths(text)
	if len(paths) == 0 {
		return nil
	}
	var hits []*Worker
	for _, w := range s.workers {
		if w.Stopped() {
			continue
		}
		touched := w.TouchedFiles()
		for _, p := range paths {
			for _, t := range touched {
				if p == t || strings.HasSuffix(p, t) || strings.HasSuffix(t, p) {
					hits = appendUniqueWorker(hits, w)
					break
				}
			}
		}
	}
	return hits
}

func appendUniqueWorker(list []*Worker, w *Worker) []*Worker {
	for _, x := range list {
		if x.ID == w.ID {
			return list
		}
	}
	return append(list, w)
}

// classify LLM 分类 (带超时/置信度/差距三重护栏)。
func (r *Router) classify(ctx context.Context, s *sessionState, text string) (*Worker, bool) {
	cfg := r.config()
	cands := make([]Candidate, 0, len(s.workers))
	for _, w := range s.workers {
		if w.Stopped() {
			continue
		}
		cands = append(cands, Candidate{
			WorkerID: w.ID, Summary: w.Summary(),
			Files: w.TouchedFiles(), Busy: w.State() == StateRunning,
		})
	}
	if len(cands) == 0 {
		return nil, false
	}
	r.mu.Lock()
	r.counter.ClassifyCalls++
	r.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.ClassifyTimeoutMs)*time.Millisecond)
	defer cancel()
	id, conf, err := r.class.Classify(cctx, text, cands)
	if err != nil || id == "" || conf < cfg.MinConfidence {
		return nil, false
	}
	w, ok := s.workers[id]
	if !ok || w.Stopped() {
		return nil, false
	}
	// 差距护栏: 与第二名候选的置信度差距要够 (实现侧保证: 返回的 conf 已是与
	// 次优的差值 —— 见 feishu 的分类器实现; 这里只做下限校验)。
	r.mu.Lock()
	r.counter.ClassifyAccepted++
	r.mu.Unlock()
	return w, true
}

// spawnWorker 建 worker: worktree 隔离判定 → 起 loop goroutine。
func (r *Router) spawnWorker(s *sessionState, msg IncomingMessage) (*Worker, error) {
	cfg := r.config()
	s.workerSeq++
	id := fmt.Sprintf("w%d", s.workerSeq)
	w := newWorker(id, s.sessionID, r.factory, func(ev SessionEvent) {
		s.mux.Append(ev)
	})
	w.modelAlias = msg.ModelAlias
	w.onState = func(messageID, state string) {
		s.ledger.UpdateState(messageID, state, "")
	}

	// worktree 隔离: 会话解析出 repo 且 (显式要求 或 已有活跃 worker 同仓并行)。
	if cfg.Worktree && r.ws != nil && r.repoOf != nil {
		if repo, ok := r.repoOf(s.sessionID); ok && repo != "" {
			others := 0
			for _, x := range s.workers {
				if !x.Stopped() {
					others++
				}
			}
			if msg.RequireWorktree || others > 0 {
				info, err := r.ws.Ensure(repo, s.sessionID, id, "")
				if err != nil {
					// 未强制 requireWorktree 时, worktree 失败 (如会话 Cwd 是普通目录而非
					// git 仓) 不应阻断多任务并发 —— 回落共享会话 Cwd, 继续并行执行。
					if msg.RequireWorktree {
						return nil, fmt.Errorf("worktree 隔离失败: %w", err)
					}
					s.mux.Append(SessionEvent{Kind: EvError, WorkerID: id,
						Error: "worktree 不可用, 回落共享工作目录: " + err.Error(), At: time.Now()})
				} else {
					w.SetWorktree(&WorktreeView{
						Name: info.Name, Path: info.Path, Branch: info.Branch,
						State: info.State, Checkpoint: info.Checkpoint,
					})
				}
			}
		}
	}

	s.workers[id] = w
	s.order = append(s.order, id)
	r.mu.Lock()
	r.counter.WorkersSpawned++
	r.mu.Unlock()

	// steer 回收钩子: 把 engine 没消费的注入按原序塞回 inbox 头。
	// worker 已停 → 没有"下轮"可言, 直接标 cancelled (steer 不随 worker 死亡而丢,
	// 也不借尸还魂)。
	w.onReclaim = func(ww *Worker, left []InjectedLeftover) {
		if len(left) == 0 {
			return
		}
		if ww.Stopped() {
			for _, im := range left {
				s.ledger.UpdateState(im.MessageID, MsgCancelled, "")
			}
			r.mu.Lock()
			r.counter.SteerReclaimed += uint64(len(left))
			r.mu.Unlock()
			s.mux.Append(SessionEvent{Kind: EvSteerReclaimed, WorkerID: ww.ID,
				Text: fmt.Sprintf("worker 已停止, %d 条未消费 steer 已取消", len(left)), At: time.Now()})
			return
		}
		entries := make([]*LedgerEntry, 0, len(left))
		for _, im := range left {
			if e, ok := s.ledger.Get(im.MessageID); ok {
				e.State = MsgInbox
				e.UpdatedAt = time.Now()
				s.ledger.Put(e)
				entries = append(entries, e)
			}
		}
		if len(entries) > 0 {
			ww.Prepend(entries)
			r.mu.Lock()
			r.counter.SteerReclaimed += uint64(len(entries))
			r.mu.Unlock()
			s.mux.Append(SessionEvent{Kind: EvSteerReclaimed, WorkerID: ww.ID,
				Text: fmt.Sprintf("%d 条 steer 未消费, 已塞回 inbox 头", len(entries)), At: time.Now()})
		}
	}

	// loop 的槽位申请抽象: 占槽回调 admission; 排队状态写进 state。
	admit := func(ctx context.Context, workerID string) (func(), func(), error) {
		lease, err := r.admit.Request(ctx, admission.Request{
			SessionID: s.sessionID, WorkerID: workerID, Kind: "turn",
		})
		if err != nil {
			return nil, nil, err
		}
		return lease.Release, nil, nil
	}
	go w.runLoop(s.ctx, admit)

	s.mux.Append(SessionEvent{Kind: EvWorkerSpawned, WorkerID: id,
		Text: "worker " + id + " 已创建", At: time.Now()})
	return w, nil
}

// CancelWorker 停一名 worker: 取消当前 turn + 停 loop + 槽位释放。
// inbox 里的消息标记 cancelled。
func (r *Router) CancelWorker(sessionID, workerID string) error {
	s, ok := r.getSession(sessionID)
	if !ok {
		return fmt.Errorf("会话 %s 没有 worker 状态", sessionID)
	}
	w, ok := s.workers[workerID]
	if !ok {
		return fmt.Errorf("worker %s 不存在", workerID)
	}
	w.Stop()
	r.admit.Cancel(sessionID, workerID)
	// 队列清账 (摘出的消息逐条标 cancelled)
	for {
		w.mu.Lock()
		if len(w.inbox) == 0 {
			w.mu.Unlock()
			break
		}
		e := w.inbox[0]
		w.inbox = w.inbox[1:]
		w.mu.Unlock()
		s.ledger.UpdateState(e.MessageID, MsgCancelled, "")
	}
	s.mux.Append(SessionEvent{Kind: EvWorkerStopped, WorkerID: workerID, At: time.Now()})
	return nil
}

// CancelMessage 取消一条**还没被消费**的消息: inbox 里 → 摘掉; steered 且还在
// InjectQueue → 摘掉; 已 delivered/running → 报错 (取消无从谈起, 要停停整轮)。
func (r *Router) CancelMessage(sessionID, messageID string) error {
	s, ok := r.getSession(sessionID)
	if !ok {
		return fmt.Errorf("会话 %s 没有消息账本", sessionID)
	}
	e, ok := s.ledger.Get(messageID)
	if !ok {
		return fmt.Errorf("消息 %s 不存在", messageID)
	}
	switch e.State {
	case MsgInbox:
		if w, ok := s.workers[e.WorkerID]; ok && w.RemoveFromInbox(messageID) {
			s.ledger.UpdateState(messageID, MsgCancelled, "")
			return nil
		}
		return fmt.Errorf("消息 %s 已不在 inbox (race)", messageID)
	case MsgSteered:
		if w, ok := s.workers[e.WorkerID]; ok && w.RemoveSteered(messageID) {
			s.ledger.UpdateState(messageID, MsgCancelled, "")
			return nil
		}
		return fmt.Errorf("消息 %s 已被 turn 消费, 无法取消", messageID)
	case MsgPending:
		s.ledger.UpdateState(messageID, MsgCancelled, "")
		return nil
	default:
		return fmt.Errorf("消息 %s 状态 %s, 不能取消 (要停停整轮请用 worker cancel)", messageID, e.State)
	}
}

// ReassignMessage 消费前改派: inbox 或 pending 的消息挪到另一个 worker。
func (r *Router) ReassignMessage(sessionID, messageID, targetWorkerID string) error {
	s, ok := r.getSession(sessionID)
	if !ok {
		return fmt.Errorf("会话 %s 没有消息账本", sessionID)
	}
	e, ok := s.ledger.Get(messageID)
	if !ok {
		return fmt.Errorf("消息 %s 不存在", messageID)
	}
	if e.State != MsgInbox && e.State != MsgPending {
		return fmt.Errorf("消息 %s 状态 %s, 只能改派未消费的消息", messageID, e.State)
	}
	tw, ok := s.workers[targetWorkerID]
	if !ok || tw.Stopped() {
		return fmt.Errorf("目标 worker %s 不存在或已停止", targetWorkerID)
	}
	if w, ok := s.workers[e.WorkerID]; ok {
		w.RemoveFromInbox(messageID)
	}
	e.WorkerID = targetWorkerID
	e.State = MsgInbox
	e.UpdatedAt = time.Now()
	s.ledger.Put(e)
	tw.Append(e)
	s.mux.Append(SessionEvent{Kind: EvRouteDecided, WorkerID: targetWorkerID, MessageID: messageID,
		Mode: "reassign", At: time.Now()})
	return nil
}

// ListWorkers 会话的 worker 清单 (创建序)。
func (r *Router) ListWorkers(sessionID string) []WorkerInfo {
	s, ok := r.getSession(sessionID)
	if !ok {
		return nil
	}
	out := []WorkerInfo{}
	for _, id := range s.order {
		if w, ok := s.workers[id]; ok {
			out = append(out, w.info())
		}
	}
	return out
}

// GetWorker 单个 worker 详情。
func (r *Router) GetWorker(sessionID, workerID string) (*WorkerInfo, error) {
	s, ok := r.getSession(sessionID)
	if !ok {
		return nil, fmt.Errorf("会话 %s 没有 worker", sessionID)
	}
	w, ok := s.workers[workerID]
	if !ok {
		return nil, fmt.Errorf("worker %s 不存在", workerID)
	}
	info := w.info()
	return &info, nil
}

// WorkerWorktree 某 worker 的 worktree 详情。
func (r *Router) WorkerWorktree(sessionID, workerID string) (*WorktreeView, error) {
	s, ok := r.getSession(sessionID)
	if !ok {
		return nil, fmt.Errorf("会话 %s 没有 worker", sessionID)
	}
	w, ok := s.workers[workerID]
	if !ok {
		return nil, fmt.Errorf("worker %s 不存在", workerID)
	}
	wt := w.Worktree()
	if wt == nil {
		return nil, fmt.Errorf("worker %s 没有 worktree (未启用隔离)", workerID)
	}
	return wt, nil
}

// IntegrateWorker 把 worker 的 worktree 合回主仓 (确认制 / 预检)。
func (r *Router) IntegrateWorker(sessionID, workerID string, confirm bool) (map[string]any, error) {
	s, ok := r.getSession(sessionID)
	if !ok {
		return nil, fmt.Errorf("会话 %s 没有 worker", sessionID)
	}
	w, ok := s.workers[workerID]
	if !ok {
		return nil, fmt.Errorf("worker %s 不存在", workerID)
	}
	wt := w.Worktree()
	if wt == nil {
		return nil, fmt.Errorf("worker %s 没有 worktree", workerID)
	}
	if r.ws == nil {
		return nil, fmt.Errorf("worktree 管理器未装配")
	}
	res, err := r.ws.Integrate(wtRepo(r, sessionID), sessionID, workerID, confirm)
	if err != nil {
		return nil, err
	}
	// 同步 worker 上的视图状态
	w.SetWorktree(&WorktreeView{
		Name: res.Info.Name, Path: res.Info.Path, Branch: res.Info.Branch,
		State: res.Info.State, Checkpoint: res.Info.Checkpoint,
	})
	s.mux.Append(SessionEvent{Kind: EvIntegration, WorkerID: workerID,
		Status: res.State, Text: fmt.Sprintf("集成状态: %s", res.State), At: time.Now()})
	return map[string]any{
		"state":         res.State,
		"conflictFiles": res.ConflictFiles,
		"mergedCommit":  res.MergedCommit,
		"workerCommit":  res.WorkerCommit,
	}, nil
}

// wtRepo 取会话 repo (Integrate 用)。Resolver 没配时报错由调用方兜。
func wtRepo(r *Router, sessionID string) string {
	if r.repoOf == nil {
		return ""
	}
	repo, _ := r.repoOf(sessionID)
	return repo
}

// StreamSnapshot 会话 SSE 的快照接口。after > 最新 seq 时 gap=true, 调用方发
// stream_reset + worker 快照, 客户端清状态重同步。
func (r *Router) StreamSnapshot(sessionID string, after int) ([]SessionEvent, int, chan struct{}, bool, []WorkerInfo) {
	s, ok := r.getSession(sessionID)
	if !ok {
		return nil, 0, nil, false, nil
	}
	events, latest, notify, gap := s.mux.Snapshot(after)
	if gap {
		return events, latest, notify, true, r.ListWorkers(sessionID)
	}
	return events, latest, notify, false, nil
}

// StreamExists 会话是否有流状态 (SSE 端点 404 判定)。
func (r *Router) StreamExists(sessionID string) bool {
	_, ok := r.getSession(sessionID)
	return ok
}

// RecentMessages 会话最近消息 (监控/调试)。
func (r *Router) RecentMessages(sessionID string, n int) []LedgerEntry {
	s, ok := r.getSession(sessionID)
	if !ok {
		return nil
	}
	return s.ledger.Recent(n)
}

// Snapshot 全进程监控面 (GET /api/workers)。
type Snapshot struct {
	Sessions []SessionWorkers `json:"sessions"`
	Totals   Totals           `json:"totals"`
	Counter  RouterCounter    `json:"counters"`
	Config   Config           `json:"config"`
}

// SessionWorkers 一个会话的 worker 集。
type SessionWorkers struct {
	SessionID string       `json:"sessionId"`
	Workers   []WorkerInfo `json:"workers"`
}

// Totals 汇总。
type Totals struct {
	Sessions        int `json:"sessions"`
	Workers         int `json:"workers"`
	Running         int `json:"running"`
	WaitingUser     int `json:"waitingUser"`
	Queued          int `json:"queued"`
	WaitingResource int `json:"waitingResource"`
	Stopped         int `json:"stopped"`
	Idle            int `json:"idle"`
}

// WorkersSnapshot 监控快照。
func (r *Router) WorkersSnapshot() Snapshot {
	r.mu.Lock()
	cfg := r.cfg
	counter := r.counter
	counter.ByMode = map[string]uint64{}
	for k, v := range r.counter.ByMode {
		counter.ByMode[k] = v
	}
	ids := make([]string, 0, len(r.sessions))
	for id := range r.sessions {
		ids = append(ids, id)
	}
	r.mu.Unlock()
	sort.Strings(ids)

	out := Snapshot{Config: cfg, Counter: counter}
	for _, id := range ids {
		infos := r.ListWorkers(id)
		if len(infos) == 0 {
			continue
		}
		sw := SessionWorkers{SessionID: id, Workers: infos}
		out.Sessions = append(out.Sessions, sw)
		for _, w := range infos {
			out.Totals.Workers++
			switch w.State {
			case StateRunning:
				out.Totals.Running++
			case StateWaitingUser:
				out.Totals.WaitingUser++
			case StateQueued:
				out.Totals.Queued++
			case StateWaitingResource:
				out.Totals.WaitingResource++
			case StateStopped:
				out.Totals.Stopped++
			case StateIdle:
				out.Totals.Idle++
			}
		}
	}
	out.Totals.Sessions = len(out.Sessions)
	// 上报 admission (worker 总数, 它的监控面要)
	if r.admit != nil {
		r.admit.SetTotalWorkers(out.Totals.Workers)
	}
	return out
}

// StopSession 停掉会话的全部 worker (会话删除/清理时)。
func (r *Router) StopSession(sessionID string) {
	s, ok := r.getSession(sessionID)
	if !ok {
		return
	}
	for _, id := range s.order {
		if w, ok := s.workers[id]; ok {
			w.Stop()
		}
	}
	s.cancel()
	r.mu.Lock()
	delete(r.sessions, sessionID)
	r.mu.Unlock()
}

// Stop 全停 (进程退出)。
func (r *Router) Stop() {
	r.mu.Lock()
	ids := make([]string, 0, len(r.sessions))
	for id := range r.sessions {
		ids = append(ids, id)
	}
	r.mu.Unlock()
	for _, id := range ids {
		r.StopSession(id)
	}
}

func shortOf(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
