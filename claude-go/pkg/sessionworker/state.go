package sessionworker

import (
	"encoding/base64"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// 持久化格式版本。字段只增不改语义时保持 1; 不兼容变更时递增并在恢复侧拒绝。
const routerStateVersion = 1

const (
	recoveryInterruptMsg = "进程重启，上一轮正在执行的 turn 已中断（无法恢复进程内工具调用）"
	recoveryPendingMsg   = "进程重启，未决交互已中断"
	persistedEventTail   = 1000
)

// persistedRouterState 一个会话的完整恢复快照。所有时间字段用 RFC3339 JSON。
type persistedRouterState struct {
	Version   int               `json:"version"`
	SavedAt   time.Time         `json:"savedAt"`
	SessionID string            `json:"sessionId"`
	WorkerSeq int               `json:"workerSeq"`
	MsgSeq    uint64            `json:"msgSeq"`
	Workers   []persistedWorker `json:"workers"`
	Threads   map[string]string `json:"threads,omitempty"`
	Ledger    []LedgerEntry     `json:"ledger,omitempty"`
	Events    []SessionEvent    `json:"events,omitempty"`
	EventSeq  int               `json:"eventSeq"`
}

type persistedWorker struct {
	ID               string                         `json:"id"`
	State            string                         `json:"state"`
	Stopped          bool                           `json:"stopped,omitempty"`
	CreatedAt        time.Time                      `json:"createdAt"`
	LastActive       time.Time                      `json:"lastActive"`
	Turns            int                            `json:"turns"`
	ModelAlias       string                         `json:"modelAlias,omitempty"`
	Summary          string                         `json:"summary,omitempty"`
	Worktree         *WorktreeView                  `json:"worktree,omitempty"`
	Touched          []string                       `json:"touched,omitempty"`
	Inbox            []string                       `json:"inbox,omitempty"`
	Pending          []sessionapi.WorkerInteraction `json:"pending,omitempty"`
	CurrentMessageID string                         `json:"currentMessageId,omitempty"`
}

// SetStateDir 设置 worker 路由持久化目录。空 = 纯内存 (向后兼容)。目录在首次
// 写入时才创建 (0700); 调用方通常在启动装配阶段调用一次。
func (r *Router) SetStateDir(dir string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.stateDir = strings.TrimSpace(dir)
	r.mu.Unlock()
}

// StateDir 当前持久化目录 (空 = 纯内存)。
func (r *Router) StateDir() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stateDir
}

func (r *Router) stateDirPath() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stateDir
}

func (r *Router) statePath(sessionID string) string {
	dir := r.stateDirPath()
	if dir == "" {
		return ""
	}
	// sessionID 可能含 '/' ':' 等路径/特殊字符; 用无填充 URL-safe base64 当文件名,
	// 可逆、无碰撞, 永不越出 stateDir。
	name := base64.RawURLEncoding.EncodeToString([]byte(sessionID)) + ".json"
	return filepath.Join(dir, name)
}

func (r *Router) hasPersistedLocked(sessionID string) bool {
	dir := r.stateDir
	if dir == "" {
		return false
	}
	name := base64.RawURLEncoding.EncodeToString([]byte(sessionID)) + ".json"
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

func (r *Router) removePersisted(sessionID string) {
	p := r.statePath(sessionID)
	if p == "" {
		return
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		log.Printf("[Workers] 删除路由快照失败 session=%s: %v", sessionID, err)
	}
}

// persistAfterEvent 低噪声事件 (delta/thinking/tool 流) 不逐条落盘; 状态边界
// (turn 起止、交互请求/决议、worker 启停、inbox) 立即落盘。
func (r *Router) persistAfterEvent(s *sessionState, kind string) {
	switch kind {
	case EvDelta, EvThinking, EvToolStart, EvToolDone:
		return
	}
	r.persistSession(s)
}

// persistSession 原子写会话快照: 同目录临时文件 + rename, 避免进程崩溃留下半截 JSON。
func (r *Router) persistSession(s *sessionState) {
	if r == nil || s == nil {
		return
	}
	dir := r.stateDirPath()
	if dir == "" {
		return
	}

	// 锁序: persistMu → 各子对象锁。任何持子对象锁的路径都不回调 persistSession。
	r.persistMu.Lock()
	defer r.persistMu.Unlock()

	r.mu.Lock()
	msgSeq := r.msgSeq
	r.mu.Unlock()

	st := persistedRouterState{
		Version:   routerStateVersion,
		SavedAt:   time.Now().UTC(),
		SessionID: s.sessionID,
		WorkerSeq: s.workerSeq,
		MsgSeq:    msgSeq,
		Threads:   s.threadSnapshot(),
		Ledger:    s.ledger.All(),
		Events:    s.mux.Tail(persistedEventTail),
		EventSeq:  s.mux.LatestSeq(),
	}
	for _, id := range s.order {
		w, ok := s.workers[id]
		if !ok || w == nil {
			continue
		}
		pw := w.persistSnapshot()
		st.Workers = append(st.Workers, pw)
	}

	raw, err := json.Marshal(st)
	if err != nil {
		log.Printf("[Workers] 序列化路由快照失败 session=%s: %v", s.sessionID, err)
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("[Workers] 创建路由快照目录失败 %s: %v", dir, err)
		return
	}
	path := r.statePath(s.sessionID)
	if path == "" {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		log.Printf("[Workers] 写路由快照失败 session=%s: %v", s.sessionID, err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		log.Printf("[Workers] 提交路由快照失败 session=%s: %v", s.sessionID, err)
	}
}

func (s *sessionState) threadSnapshot() map[string]string {
	s.threadMu.Lock()
	defer s.threadMu.Unlock()
	if len(s.threads) == 0 {
		return nil
	}
	out := make(map[string]string, len(s.threads))
	for k, v := range s.threads {
		out[k] = v
	}
	return out
}

func (w *Worker) persistSnapshot() persistedWorker {
	w.mu.Lock()
	pw := persistedWorker{
		ID:               w.ID,
		State:            w.state,
		Stopped:          w.stopped,
		CreatedAt:        w.createdAt,
		LastActive:       w.lastAct,
		Turns:            w.turns,
		ModelAlias:       w.modelAlias,
		Summary:          w.summary,
		CurrentMessageID: w.current,
	}
	if w.worktree != nil {
		cp := *w.worktree
		pw.Worktree = &cp
	}
	for f := range w.touched {
		pw.Touched = append(pw.Touched, f)
	}
	for _, e := range w.inbox {
		if e != nil {
			pw.Inbox = append(pw.Inbox, e.MessageID)
		}
	}
	w.mu.Unlock()
	if w.broker != nil {
		pw.Pending = w.broker.Pending()
	}
	return pw
}

// restoreSession 从磁盘恢复会话快照。恢复语义 (fail-closed):
//   - workers/账本/thread 粘性映射/inbox 原样恢复; 安全未消费的 inbox 消息继续排队。
//   - 进程内正在跑/已注入/已投递的 turn (delivered/running/steered) 不可恢复 ——
//     工具调用已死, 标 interrupted 并补 turn_ended(status=interrupted), 绝不重放。
//   - 未决权限/提问交互标 interrupted 并补 resolved 事件, 避免 UI 卡片永久悬挂。
//   - 事件 seq 保持单调, 客户端重连可续传或收到 gap 后走快照重同步。
func (r *Router) restoreSession(s *sessionState) {
	path := r.statePath(s.sessionID)
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[Workers] 读取路由快照失败 session=%s: %v", s.sessionID, err)
		}
		return
	}
	var st persistedRouterState
	if err := json.Unmarshal(raw, &st); err != nil {
		log.Printf("[Workers] 解析路由快照失败 session=%s: %v", s.sessionID, err)
		return
	}
	if st.Version != 0 && st.Version != routerStateVersion {
		log.Printf("[Workers] 忽略不兼容路由快照 session=%s version=%d", s.sessionID, st.Version)
		return
	}

	s.workerSeq = st.WorkerSeq
	s.ledger = restoreMessageLedger(st.Ledger)
	s.mux = newEventMuxFrom(st.Events, st.EventSeq)
	s.threadMu.Lock()
	s.threads = map[string]string{}
	for k, v := range st.Threads {
		s.threads[k] = v
	}
	s.threadMu.Unlock()
	r.mu.Lock()
	if st.MsgSeq > r.msgSeq {
		r.msgSeq = st.MsgSeq
	}
	r.mu.Unlock()

	now := time.Now()
	var restored []*Worker
	pendingResolutions := make([]SessionEvent, 0)
	for _, pw := range st.Workers {
		if pw.ID == "" {
			continue
		}
		w := newWorker(pw.ID, s.sessionID, r.factory, nil)
		w.mu.Lock()
		w.createdAt = pw.CreatedAt
		if w.createdAt.IsZero() {
			w.createdAt = now
		}
		w.lastAct = pw.LastActive
		if w.lastAct.IsZero() {
			w.lastAct = w.createdAt
		}
		w.turns = pw.Turns
		w.modelAlias = pw.ModelAlias
		w.summary = pw.Summary
		w.touched = map[string]bool{}
		for _, f := range pw.Touched {
			w.touched[f] = true
		}
		if pw.Worktree != nil {
			cp := *pw.Worktree
			w.worktree = &cp
		}
		if pw.Stopped || pw.State == StateStopped {
			w.stopped = true
			w.state = StateStopped
		} else {
			w.state = StateIdle
		}
		for _, mid := range pw.Inbox {
			if e, ok := s.ledger.Get(mid); ok && e.WorkerID == pw.ID {
				if e.State != MsgInbox {
					e.State = MsgInbox
					s.ledger.Put(e)
				}
				w.inbox = append(w.inbox, e)
			}
		}
		w.mu.Unlock()
		r.bindWorker(s, w)
		s.workers[pw.ID] = w
		s.order = append(s.order, pw.ID)
		restored = append(restored, w)

		for _, p := range pw.Pending {
			inter := p
			ev := SessionEvent{Kind: resolutionKindForInteraction(p), WorkerID: pw.ID,
				MessageID: pw.CurrentMessageID, Interaction: &inter, At: now}
			if strings.HasPrefix(p.Kind, "question") || p.Questions != nil {
				ev.Interaction = interruptedQuestion(p, recoveryPendingMsg)
			} else {
				ev.Interaction = interruptedPermission(p, recoveryPendingMsg)
			}
			pendingResolutions = append(pendingResolutions, ev)
		}
	}

	// 未决交互先收口 (UI 卡片立即有结果), 再补被中断的 turn。
	for _, ev := range pendingResolutions {
		s.mux.Append(ev)
	}
	for _, e := range s.ledger.All() {
		switch e.State {
		case MsgDelivered, MsgRunning, MsgSteered, MsgPending:
			s.ledger.UpdateState(e.MessageID, MsgInterrupted, "")
			s.mux.Append(SessionEvent{Kind: EvTurnEnded, WorkerID: e.WorkerID,
				MessageID: e.MessageID, Status: "interrupted",
				Error: recoveryInterruptMsg, At: now})
		}
	}

	// 先落盘恢复后的稳定状态 (已中断标记 + 合成事件), 再启动 loop 消费 inbox。
	r.persistSession(s)

	for _, w := range restored {
		if w.Stopped() {
			continue
		}
		r.startWorker(s, w)
	}
}

func resolutionKindForInteraction(p sessionapi.WorkerInteraction) string {
	if strings.HasPrefix(p.Kind, "question") || len(p.Questions) > 0 {
		return EvQuestionResolved
	}
	return EvPermissionResolved
}

func interruptedPermission(p sessionapi.WorkerInteraction, message string) *sessionapi.WorkerInteraction {
	cp := p
	allow := false
	always := false
	cp.Kind = "permission"
	cp.Allow = &allow
	cp.Always = &always
	cp.Message = message
	cp.Interrupted = true
	return &cp
}

func interruptedQuestion(p sessionapi.WorkerInteraction, message string) *sessionapi.WorkerInteraction {
	cp := p
	cp.Kind = "question"
	cp.Answers = json.RawMessage("[]")
	cancelled := true
	cp.Cancelled = &cancelled
	cp.Message = message
	cp.Interrupted = true
	return &cp
}
