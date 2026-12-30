package remotecontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// manager.go — WP5 Manager：组装 StateStore / SessionBus / Broker / TurnEngine / InternalServer，
// 负责 flock 单写者、三档 RestoreAll、优雅 Shutdown、bridge.url 发布与 ingest 兜底。

const managerBridgeURLFile = "bridge.url"

type Manager struct {
	deps        ManagerDeps
	nowFn       func() time.Time
	logf        func(string, ...any)
	permTimeout time.Duration
	maxSSE      int

	ctx    context.Context
	cancel context.CancelFunc

	bridge     *InternalServer
	bridgeURL  string
	bridgePort int

	mu       sync.Mutex
	sessions map[string]*registryEntry
	closed   bool

	tokens       sync.Map // map[string]string（sid → bridge token，持久不变，绝不写日志）
	shutdownOnce sync.Once

	// 测试 seam（仅测试显式赋值时生效，默认 nil/false 走真实工厂）：
	testTurnEngineFactory func(sessionID string, deps TurnDeps) (TurnEngine, error)
	testOnTurnEngine      func(sid string, te TurnEngine)
	testSkipEnsure        bool
}

// NewManager 构造并启动 Manager 共享的内部回环桥（InternalServer），写出 bridge.url。
func NewManager(deps ManagerDeps) (*Manager, error) {
	if deps.StateDir == "" {
		tmp, err := os.MkdirTemp("", "rc-state")
		if err != nil {
			return nil, err
		}
		deps.StateDir = tmp
	}
	if err := os.MkdirAll(deps.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("remotecontrol: mkdir state dir: %w", err)
	}
	_ = os.Chmod(deps.StateDir, 0o700)
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Logf == nil {
		deps.Logf = func(string, ...any) {}
	}

	permTimeout := DefaultPermTimeout
	if deps.Config.PermTimeoutMs > 0 {
		permTimeout = time.Duration(deps.Config.PermTimeoutMs) * time.Millisecond
	}
	maxSSE := deps.Config.MaxSSEPerSession
	if maxSSE <= 0 {
		maxSSE = DefaultMaxSSEPerSession
	}

	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		deps:        deps,
		nowFn:       deps.Now,
		logf:        deps.Logf,
		permTimeout: permTimeout,
		maxSSE:      maxSSE,
		ctx:         ctx,
		cancel:      cancel,
		sessions:    make(map[string]*registryEntry),
	}

	bridge := NewInternalServer(InternalServerDeps{
		TokenFunc: func(sid string) (string, error) {
			if !managerValidSessionID(sid) {
				return "", fmt.Errorf("invalid session id")
			}
			tok := m.bridgeTokenFor(sid)
			if tok == "" {
				return "", fmt.Errorf("bridge token unavailable")
			}
			return tok, nil
		},
		BrokerFunc: func(sid string) Broker {
			e, ok := m.getLoadedEntry(sid)
			if !ok {
				return nil
			}
			return e.broker
		},
		IngestHandler: m.handleIngest,
		PermTimeout:   permTimeout,
		Now:           m.nowFn,
		Logf:          m.logf,
	})
	if err := bridge.Start(ctx, deps.Config.BridgePort); err != nil {
		cancel()
		return nil, fmt.Errorf("remotecontrol: start internal bridge: %w", err)
	}
	m.bridge = bridge
	m.bridgeURL = strings.TrimRight(bridge.URL(), "/")
	m.bridgePort = bridge.Port()

	bridgeURLPath := filepath.Join(m.deps.StateDir, managerBridgeURLFile)
	if err := managerWriteFileAtomic(bridgeURLPath, []byte(m.bridgeURL), 0o600); err != nil {
		_ = bridge.Close()
		cancel()
		return nil, fmt.Errorf("remotecontrol: write bridge.url: %w", err)
	}

	go m.watchdogLoop()
	return m, nil
}

// SetTurnHooks attaches goal turn hooks to the manager and all live controllers.
func (m *Manager) SetTurnHooks(onSettled func(TurnSettledSummary), onUser func(string)) {
	m.mu.Lock()
	m.deps.OnTurnSettled = onSettled
	m.deps.OnUserMessage = onUser
	entries := make([]*registryEntry, 0, len(m.sessions))
	for _, e := range m.sessions {
		entries = append(entries, e)
	}
	m.mu.Unlock()
	for _, e := range entries {
		if tc, ok := e.te.(*TurnController); ok {
			tc.SetTurnHooks(onSettled, onUser)
		}
	}
}

func (m *Manager) BridgeURL() string {
	if m == nil {
		return ""
	}
	return m.bridgeURL
}

func (m *Manager) BridgePort() int {
	if m == nil {
		return 0
	}
	return m.bridgePort
}

// LocalTurnEngine 返回已加载会话的 TurnEngine（未加载返回 false，不触发加载）。
func (m *Manager) LocalTurnEngine(sessionID string) (TurnEngine, bool) {
	if m == nil {
		return nil, false
	}
	e, ok := m.getLoadedEntry(sessionID)
	if !ok || e.te == nil {
		return nil, false
	}
	return e.te, true
}

// StopForHandoff stops/unloads the loaded RC entry for a goal plane handoff while
// keeping OwnerTrack=claude-go so the session can be re-loaded if the goal later
// hands back to RC.
func (m *Manager) StopForHandoff(ctx context.Context, sessionID string) error {
	if m == nil {
		return nil
	}
	e, ok := m.getLoadedEntry(sessionID)
	if !ok || e.te == nil {
		return nil
	}
	if _, _, err := e.te.Handoff(ctx, TrackClaudeGo, true); err != nil {
		return err
	}
	m.unloadEntry(sessionID, e, false)
	return nil
}

// EnsureLocalTurnEngine returns the session's TurnEngine, loading the RC
// registry entry on demand (used by goal adapter for existing sessions).
func (m *Manager) EnsureLocalTurnEngine(sessionID string) (TurnEngine, error) {
	if m == nil {
		return nil, ErrNotFound
	}
	if te, ok := m.LocalTurnEngine(sessionID); ok {
		return te, nil
	}
	e, err := m.loadEntry(sessionID)
	if err != nil || e == nil || e.te == nil {
		if err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	return e.te, nil
}

// SessionIDs 返回当前已加载会话的 ID（排序去重）。
func (m *Manager) SessionIDs() []string {
	if m == nil {
		return []string{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.sessions))
	for sid, e := range m.sessions {
		if e != nil && e.loadErr == nil && !e.isClosed() {
			ids = append(ids, sid)
		}
	}
	return registrySortSessionIDs(ids)
}

// SessionBusStore 返回会话的 (Bus, Store, bool)，供 SetOfficialStreamSource / 内部工具按 sid 订阅。
// 若会话尚未加载则按需加载（成功拿到 flock 后返回）。
func (m *Manager) SessionBusStore(sessionID string) (Bus, Store, bool) {
	if m == nil || !managerValidSessionID(sessionID) {
		return nil, nil, false
	}
	if e, ok := m.getLoadedEntry(sessionID); ok {
		return e.bus, e.store, true
	}
	e, err := m.loadEntry(sessionID)
	if err != nil || e == nil {
		return nil, nil, false
	}
	return e.bus, e.store, true
}

func (m *Manager) bridgeTokenFor(sid string) string {
	if v, ok := m.tokens.Load(sid); ok {
		return v.(string)
	}
	st, err := NewStateStore(m.deps.StateDir, sid)
	if err != nil {
		return ""
	}
	tok, err := st.BridgeToken()
	if err != nil {
		return ""
	}
	m.tokens.Store(sid, tok)
	return tok
}

func managerWriteFileAtomic(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".rc-mgr-tmp-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// ---------------------------------------------------------------------------
// RestoreAll（三档恢复）
// ---------------------------------------------------------------------------

func (m *Manager) RestoreAll(ctx context.Context) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	entries, err := os.ReadDir(m.deps.StateDir)
	if err != nil {
		m.logf("remotecontrol: RestoreAll read state dir failed: %v", err)
		return
	}
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if !strings.HasSuffix(name, ".state.json") {
			continue
		}
		sid := strings.TrimSuffix(name, ".state.json")
		if !managerValidSessionID(sid) {
			continue
		}
		m.restoreSession(ctx, sid)
	}
}

func (m *Manager) restoreSession(ctx context.Context, sid string) {
	entry, err := m.loadEntry(sid)
	if err != nil {
		// flock 被别的实例持有（ErrConflict）时绝不抢锁，跳过恢复。
		m.logf("remotecontrol: RestoreAll skip session %s: %v", sid, err)
		return
	}

	// 注意：entry 已缓存时 preState 是建 entry 前的快照（可能已被上次 RestoreAll 改写）。
	// 分档判定必须用当前磁盘最新状态；但 NewTurnController 会把磁盘 outbox 的 running 项
	// 重置为 queued，因此查找原 running 项时仍参考建 entry 前的 preState.Outbox。
	st, lerr := entry.store.Load()
	if lerr != nil || st == nil {
		st = entry.preState
	}
	if st == nil {
		st = DefaultPersistedState(sid)
	}
	var preOutbox []OutboxItem
	if entry.preState != nil {
		preOutbox = entry.preState.Outbox
	} else {
		preOutbox = st.Outbox
	}
	// 已 handoff 到 local 的会话不由本服务接管运行。
	if st.OwnerTrack != "" && st.OwnerTrack != TrackClaudeGo {
		entry.tryMarkEnsure()
		m.unloadEntry(sid, entry, false)
		return
	}

	meta, merr := entry.store.RunnerMeta()
	if merr != nil {
		m.logf("remotecontrol: RestoreAll load runner meta failed for %s: %v", sid, merr)
	}
	alive := false
	if meta != nil {
		alive = adoptProcessAlive(meta.Pid, meta.ProcessStartTime)
	}

	runnerMode := st.Config.RunnerMode
	if runnerMode == "" {
		runnerMode = RunnerModeInProcess
	}

	// 档①：detached runner 且进程存活（pid + starttime ticks 校验通过）→ attach 接管，不写 interrupted。
	if runnerMode == RunnerModeDetached && meta != nil && alive {
		m.restoreAttachTier(ctx, entry, st, preOutbox, meta)
		return
	}

	// 已标 interrupted 的会话保留中断横幅，不重复广播、不自动重放。
	if st.Phase == PhaseInterrupted && st.Interrupted != nil {
		entry.tryMarkEnsure()
		return
	}

	// 档②：busy（inprocess 重启后必死，或 detached runner 已死/元数据缺失）→ 持久化 server_restart interrupted。
	if st.Busy {
		m.restoreInterruptedTier(entry, st, preOutbox)
		return
	}

	// 档③：空闲会话 → 保留 owner 并 Ensure 补配 runner/config。
	if st.OwnerKey != "" {
		if _, err := entry.te.BindOwner(st.OwnerApp, st.OwnerKey); err != nil {
			m.logf("remotecontrol: RestoreAll tier3 BindOwner failed for %s: %v", sid, err)
		}
	}
	if err := entry.te.Ensure(ctx, st.Config); err != nil {
		m.logf("remotecontrol: RestoreAll tier3 Ensure failed for %s: %v", sid, err)
	}
	entry.tryMarkEnsure()
}

func (m *Manager) restoreAttachTier(ctx context.Context, entry *registryEntry, st *PersistedState, preOutbox []OutboxItem, meta *RunnerMeta) {
	metaCopy := *meta
	if metaCopy.RunnerID == "" {
		metaCopy.RunnerID = st.RunnerID
		if metaCopy.RunnerID == "" {
			metaCopy.RunnerID = st.Runner.RunnerID
		}
	}
	resumeTurn := managerBuildResumeTurn(st, preOutbox)

	if setter, ok := entry.te.(interface {
		SetAttachMeta(*RunnerMeta, *OutboxItem)
	}); ok {
		setter.SetAttachMeta(&metaCopy, resumeTurn)
	}

	entry.setActiveRunnerID(metaCopy.RunnerID)
	_, _ = entry.store.Update(func(s *PersistedState) {
		s.Runner.Alive = true
		s.Runner.Pid = metaCopy.Pid
		if metaCopy.RunnerID != "" {
			s.Runner.RunnerID = metaCopy.RunnerID
			if s.RunnerID == "" {
				s.RunnerID = metaCopy.RunnerID
			}
		}
	})

	if st.OwnerKey != "" {
		if _, err := entry.te.BindOwner(st.OwnerApp, st.OwnerKey); err != nil {
			m.logf("remotecontrol: RestoreAll tier1 BindOwner failed for %s: %v", entry.sid, err)
		}
	}
	entry.tryMarkEnsure()
	if err := entry.te.Ensure(ctx, st.Config); err != nil {
		m.logf("remotecontrol: RestoreAll tier1 attach Ensure failed for %s: %v", entry.sid, err)
	}
}

func managerBuildResumeTurn(st *PersistedState, preOutbox []OutboxItem) *OutboxItem {
	if st == nil || !st.Busy {
		return nil
	}
	turnID := ""
	if st.Turn != nil {
		turnID = st.Turn.ID
	}
	// 优先按原 preOutbox 中的 running 项匹配，其次退回当前 st.Outbox 的 queued 项。
	searchLists := [][]OutboxItem{st.Outbox, preOutbox}
	if preOutbox != nil {
		searchLists = [][]OutboxItem{preOutbox, st.Outbox}
	}
	var found *OutboxItem
	for _, list := range searchLists {
		for i := range list {
			it := list[i]
			if turnID != "" && it.TurnID == turnID {
				cp := it
				cp.Status = "running"
				return &cp
			}
			if it.Status == "running" && found == nil {
				cp := it
				cp.Status = "running"
				found = &cp
			}
		}
		if found != nil {
			return found
		}
	}
	if st.Turn != nil {
		enq := st.Turn.StartedAt
		if enq.IsZero() {
			enq = time.Now()
		}
		return &OutboxItem{
			ItemID:     "adopt_" + st.Turn.ID,
			TurnID:     st.Turn.ID,
			Text:       st.Turn.LastUserText,
			EnqueuedAt: enq,
			Status:     "running",
		}
	}
	return nil
}

func (m *Manager) restoreInterruptedTier(entry *registryEntry, pre *PersistedState, preOutbox []OutboxItem) {
	info := InterruptedInfo{Reason: "server_restart", Inflight: []string{}}
	runningIDs := make(map[string]bool)
	for _, it := range preOutbox {
		if it.Status == "running" {
			runningIDs[it.ItemID] = true
			if info.TurnID == "" {
				info.TurnID = it.TurnID
				if info.LastUserText == "" {
					info.LastUserText = it.Text
				}
				if info.TurnStartedAt.IsZero() {
					info.TurnStartedAt = it.EnqueuedAt
				}
			}
		}
	}
	if pre.Turn != nil {
		if pre.Turn.ID != "" {
			info.TurnID = pre.Turn.ID
		}
		if !pre.Turn.StartedAt.IsZero() {
			info.TurnStartedAt = pre.Turn.StartedAt
		}
		if pre.Turn.LastUserText != "" {
			info.LastUserText = pre.Turn.LastUserText
		}
	}

	_, err := entry.store.Update(func(s *PersistedState) {
		s.Busy = false
		s.Phase = PhaseInterrupted
		cp := info
		s.Interrupted = &cp
		s.Runner.Alive = false
		s.Pending = []PendingItem{}
		s.PendingQuestions = []PendingItem{}
		for i := range s.Outbox {
			if runningIDs[s.Outbox[i].ItemID] || s.Outbox[i].Status == "running" {
				s.Outbox[i].Status = "cancelled"
			}
		}
	})
	if err != nil {
		m.logf("remotecontrol: RestoreAll tier2 persist interrupted failed for %s: %v", entry.sid, err)
		return
	}

	// NewBroker 可能刚从磁盘恢复了 pending；统一 CancelAll 收尾并广播 resolved 帧。
	entry.broker.CancelAll("server_restart", true)
	if _, err := entry.bus.Publish(MsgInterrupted, map[string]any{
		"reason":       "server_restart",
		"turnId":       info.TurnID,
		"lastUserText": info.LastUserText,
		"inflight":     info.Inflight,
	}); err != nil {
		m.logf("remotecontrol: RestoreAll tier2 publish interrupted failed for %s: %v", entry.sid, err)
	}
	entry.tryMarkEnsure()
}

// ---------------------------------------------------------------------------
// Shutdown
// ---------------------------------------------------------------------------

func (m *Manager) Shutdown(ctx context.Context) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.shutdownOnce.Do(func() {
		m.cancel()

		m.mu.Lock()
		m.closed = true
		entries := make([]*registryEntry, 0, len(m.sessions))
		for sid, e := range m.sessions {
			entries = append(entries, e)
			delete(m.sessions, sid)
		}
		m.mu.Unlock()

		for _, e := range entries {
			e.close(ctx, false)
		}

		if m.bridge != nil {
			_ = m.bridge.Close()
		}

		// 仅当 bridge.url 内容仍是本实例写入值时删除（避免误删新实例刚写的 URL）。
		p := filepath.Join(m.deps.StateDir, managerBridgeURLFile)
		if b, err := os.ReadFile(p); err == nil {
			if strings.TrimRight(string(b), "\r\n") == m.BridgeURL() {
				_ = os.Remove(p)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// /internal/rc/ingest（dispatchDetachedIngest → Manager 兜底）
// ---------------------------------------------------------------------------

func (m *Manager) handleIngest(ctx context.Context, sessionID string, req BridgeIngestReq) (BridgeIngestResp, error) {
	if req.SessionID != "" && sessionID != "" && req.SessionID != sessionID {
		return BridgeIngestResp{OK: false}, fmt.Errorf("ingest session mismatch")
	}
	if sessionID == "" {
		sessionID = req.SessionID
	}
	if !managerValidSessionID(sessionID) {
		return BridgeIngestResp{OK: false}, fmt.Errorf("invalid session id")
	}
	if resp, handled := dispatchDetachedIngest(ctx, sessionID, req); handled {
		return resp, nil
	}

	entry, err := m.loadEntry(sessionID)
	if err != nil {
		return BridgeIngestResp{OK: false}, err
	}
	st, err := entry.store.Load()
	if err != nil {
		return BridgeIngestResp{OK: false}, err
	}
	if st == nil {
		st = DefaultPersistedState(sessionID)
	}

	// 当前活跃 attach 代理的 runnerID 不一致：直接丢弃且不提交 offset。
	if activeID := entry.getActiveRunnerID(); activeID != "" && req.RunnerID != "" && req.RunnerID != activeID {
		return BridgeIngestResp{OK: false, CommittedOffset: st.RunnerOffset, Dropped: len(req.Frames)}, nil
	}

	// 持久化当前代际 runnerID 不一致（旧代 runner 迟到批次）：
	//  - 若仍有标记存活的活跃 runner：拒绝（OK:false，不推进 offset）；
	//  - 否则属重启窗口的旧代残留：丢弃帧但推进单调 offset，避免旧端反复重试。
	if req.RunnerID != "" && st.RunnerID != "" && req.RunnerID != st.RunnerID {
		if st.Runner.Alive {
			return BridgeIngestResp{OK: false, CommittedOffset: st.RunnerOffset, Dropped: len(req.Frames)}, nil
		}
		updated, uerr := entry.store.Update(func(s *PersistedState) {
			if req.Offset > s.RunnerOffset {
				s.RunnerOffset = req.Offset
			}
			if req.StdinOffset > s.RunnerStdinOffset {
				s.RunnerStdinOffset = req.StdinOffset
			}
		})
		if uerr != nil {
			return BridgeIngestResp{OK: false}, uerr
		}
		committed := updated.RunnerOffset
		return BridgeIngestResp{OK: true, CommittedOffset: committed, Dropped: len(req.Frames)}, nil
	}

	// 单调批次提交游标去重：req.Offset <= 已提交 RunnerOffset 视为重试批次，绝不重复入 Bus。
	if req.Offset != 0 && req.Offset <= st.RunnerOffset {
		return BridgeIngestResp{OK: true, CommittedOffset: st.RunnerOffset}, nil
	}

	type ingestTaskFrame struct {
		typ    string
		fields map[string]any
	}
	var taskFrames []ingestTaskFrame
	for _, raw := range req.Frames {
		var fields map[string]any
		if len(raw) == 0 || json.Unmarshal(raw, &fields) != nil || fields == nil {
			continue
		}
		typ, _ := fields["type"].(string)
		if typ == "" || strings.HasPrefix(typ, "__rc_") {
			// __rc_turn_result / __rc_ready 等控制帧绝不进用户 SessionBus。
			continue
		}
		// 跨 WP 契约：Manager 兜底（重启窗口无活跃 WP6 proxy）不重复投递 TurnController 负责的生命周期帧。
		switch typ {
		case MsgTurnStart, MsgTurnQueued, MsgAssistantMessage, MsgTurnDone:
			continue
		}
		if isTaskFrameType(typ) {
			clean := make(map[string]any, len(fields))
			for k, v := range fields {
				if k != "type" {
					clean[k] = v
				}
			}
			taskFrames = append(taskFrames, ingestTaskFrame{typ: typ, fields: clean})
		}
		if _, err := entry.bus.Publish(typ, fields); err != nil {
			m.logf("remotecontrol: ingest fallback publish %s failed for %s: %v", typ, sessionID, err)
		}
	}
	if len(taskFrames) > 0 {
		nowMs := time.Now().UnixMilli()
		if _, err := entry.store.Update(func(s *PersistedState) {
			for _, tf := range taskFrames {
				ApplyTaskFrameToState(s, tf.typ, tf.fields, nowMs)
			}
		}); err != nil {
			m.logf("remotecontrol: ingest fallback persist task frames failed for %s: %v", sessionID, err)
		}
	}

	committed := st.RunnerOffset
	if req.Offset > 0 || req.StdinOffset > 0 || req.RunnerID != "" {
		updated, uerr := entry.store.Update(func(s *PersistedState) {
			if req.Offset > s.RunnerOffset {
				s.RunnerOffset = req.Offset
			}
			if req.StdinOffset > s.RunnerStdinOffset {
				s.RunnerStdinOffset = req.StdinOffset
			}
			if req.RunnerID != "" && s.RunnerID == "" {
				s.RunnerID = req.RunnerID
			}
			if req.Pid != 0 {
				s.Runner.Pid = req.Pid
				if req.RunnerID != "" {
					s.Runner.RunnerID = req.RunnerID
				}
				s.Runner.Alive = req.Alive
			}
		})
		if uerr != nil {
			return BridgeIngestResp{OK: false}, uerr
		}
		committed = updated.RunnerOffset
	}
	return BridgeIngestResp{OK: true, CommittedOffset: committed}, nil
}
