package remotecontrol

import (
	"context"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// registry.go — 会话级运行时 entry 的创建、缓存、flock 绑定与释放。

const (
	managerMsgWindowDur = 10 * time.Second
	managerMsgWindowMax = 30
)

type registryEntry struct {
	sid     string
	ready   chan struct{}
	loadErr error

	store  Store
	bus    Bus
	broker Broker
	te     TurnEngine
	lock   *lockHandle

	preState *PersistedState
	preMeta  *RunnerMeta

	mu             sync.Mutex
	ensured        bool
	closed         bool
	activeRunnerID string

	closeOnce sync.Once
	sseActive atomic.Int64

	rateMu    sync.Mutex
	rateTimes []time.Time
}

func (e *registryEntry) tryMarkEnsure() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ensured || e.closed {
		return false
	}
	e.ensured = true
	return true
}

func (e *registryEntry) isClosed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closed
}

func (e *registryEntry) setActiveRunnerID(id string) {
	e.mu.Lock()
	e.activeRunnerID = id
	e.mu.Unlock()
}

func (e *registryEntry) getActiveRunnerID() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeRunnerID
}

func (e *registryEntry) allowMessage(now time.Time) bool {
	e.rateMu.Lock()
	defer e.rateMu.Unlock()
	cutoff := now.Add(-managerMsgWindowDur)
	keep := e.rateTimes[:0]
	for _, t := range e.rateTimes {
		if t.After(cutoff) {
			keep = append(keep, t)
		}
	}
	e.rateTimes = keep
	if len(e.rateTimes) >= managerMsgWindowMax {
		return false
	}
	e.rateTimes = append(e.rateTimes, now)
	return true
}

// close 释放本会话全部资源（幂等）：te.Dispose(kill) → broker.Close → bus.Close → flock 释放。
// 绝不 unlink .lock 文件。
func (e *registryEntry) close(ctx context.Context, killRunner bool) {
	e.closeOnce.Do(func() {
		if ctx == nil {
			ctx = context.Background()
		}
		e.mu.Lock()
		e.closed = true
		e.mu.Unlock()
		if e.te != nil {
			e.te.Dispose(ctx, killRunner)
		}
		if e.broker != nil {
			e.broker.Close()
		}
		if e.bus != nil {
			_ = e.bus.Close()
		}
		if e.lock != nil {
			e.lock.lockRelease()
		}
	})
}

// managerValidSessionID 防路径穿越（与 NewStateStore 规则一致，另收紧首尾空白）。
func managerValidSessionID(sid string) bool {
	if sid == "" || strings.TrimSpace(sid) != sid || len(sid) > 128 {
		return false
	}
	if strings.ContainsAny(sid, `/\`) || strings.Contains(sid, "..") || strings.ContainsRune(sid, 0) {
		return false
	}
	return true
}

func (m *Manager) loadEntry(sid string) (*registryEntry, error) {
	if !managerValidSessionID(sid) {
		return nil, ErrInvalidInput
	}
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, ErrConflict
		}
		if e, ok := m.sessions[sid]; ok {
			m.mu.Unlock()
			<-e.ready
			if e.loadErr != nil {
				return nil, e.loadErr
			}
			if e.isClosed() {
				continue
			}
			return e, nil
		}
		e := &registryEntry{
			sid:   sid,
			ready: make(chan struct{}),
		}
		m.sessions[sid] = e
		m.mu.Unlock()

		m.initEntry(e)
		if e.loadErr != nil {
			m.mu.Lock()
			if cur, ok := m.sessions[sid]; ok && cur == e {
				delete(m.sessions, sid)
			}
			m.mu.Unlock()
		}
		close(e.ready)
		return e, e.loadErr
	}
}

func (m *Manager) initEntry(e *registryEntry) {
	fail := func(err error) {
		e.loadErr = err
		if e.te != nil {
			e.te.Dispose(context.Background(), false)
		}
		if e.broker != nil {
			e.broker.Close()
		}
		if e.bus != nil {
			_ = e.bus.Close()
		}
		if e.lock != nil {
			e.lock.lockRelease()
		}
	}

	store, err := NewStateStore(m.deps.StateDir, e.sid)
	if err != nil {
		fail(err)
		return
	}
	e.store = store

	lk, err := lockAcquire(store.LockPath())
	if err != nil {
		fail(err)
		return
	}
	e.lock = lk
	lockFileMode0600(store.LockPath())

	stRaw, lerr := store.Load()
	if lerr != nil {
		fail(lerr)
		return
	}
	e.preState = stRaw
	e.preMeta, _ = store.RunnerMeta()

	bus, err := NewSessionBus(store, BusOptions{Now: m.nowFn, Logf: m.logf})
	if err != nil {
		fail(err)
		return
	}
	e.bus = bus

	broker, err := buildBroker(e.sid, BrokerDeps{
		SessionID:         e.sid,
		Bus:               bus,
		Store:             store,
		PermTimeout:       m.permTimeout,
		Now:               m.nowFn,
		Logf:              m.logf,
		OnToolAlwaysAllow: m.managerOnToolAlwaysAllow(e.sid),
	})
	if err != nil {
		fail(err)
		return
	}
	e.broker = broker

	turnDeps := m.managerTurnDeps(e.sid, store, bus, broker)
	var te TurnEngine
	if m.testTurnEngineFactory != nil {
		te, err = m.testTurnEngineFactory(e.sid, turnDeps)
	} else {
		te, err = buildTurnEngine(e.sid, turnDeps)
	}
	if err != nil {
		fail(err)
		return
	}
	e.te = te
	if m.testOnTurnEngine != nil {
		m.testOnTurnEngine(e.sid, te)
	}

	ownerTrack := TrackClaudeGo
	if stRaw != nil && stRaw.OwnerTrack != "" {
		ownerTrack = stRaw.OwnerTrack
	}
	lk.lockWriteLockInfo(LockInfo{
		InstanceID:  m.deps.InstanceID,
		OwnerTrack:  ownerTrack,
		Pid:         os.Getpid(),
		Epoch:       m.nowFn().Unix(),
		HeartbeatAt: m.nowFn(),
	}, true)
}

func (m *Manager) managerSM() *feishu.SessionManager {
	if m.deps.SM == nil {
		return nil
	}
	return m.deps.SM()
}

func (m *Manager) managerSessionHost() sessionapi.Host {
	if m.deps.Host != nil {
		if h := m.deps.Host(); h != nil {
			return h
		}
	}
	if sm := m.managerSM(); sm != nil {
		return sm.SessionHost()
	}
	return nil
}

func (m *Manager) managerTurnDeps(sid string, store Store, bus Bus, broker Broker) TurnDeps {
	td := TurnDeps{
		SessionID: sid,
		Store:     store,
		Bus:       bus,
		Broker:    broker,
		SM:        m.managerSM(),
		Host:      m.managerSessionHost(),
		BridgeURL: m.BridgeURL(),
		BridgeTokenFn: func() string {
			tok, err := store.BridgeToken()
			if err != nil {
				return ""
			}
			return tok
		},
		BinaryPath:    m.deps.BinaryPath,
		InstanceID:    m.deps.InstanceID,
		Now:           m.nowFn,
		Logf:          m.logf,
		WorkersActive: m.managerWorkersActive,
		OnTurnSettled: m.deps.OnTurnSettled,
		OnUserMessage: m.deps.OnUserMessage,
	}
	return td
}

func (m *Manager) managerWorkersActive(sid string) int {
	sm := m.managerSM()
	if sm == nil {
		return 0
	}
	ws, err := sm.ListWorkers(sid)
	if err != nil {
		return 0
	}
	n := 0
	for _, w := range ws {
		switch w.State {
		case "running", "queued", "waiting_resource", "waiting_user":
			n++
		}
	}
	return n
}

func (m *Manager) managerOnToolAlwaysAllow(sid string) func(string) {
	return func(toolName string) {
		if toolName == "" {
			return
		}
		sm := m.managerSM()
		if sm == nil {
			return
		}
		s := sm.Get(sid)
		if s != nil && s.Engine != nil && s.Engine.PermChecker != nil {
			s.Engine.PermChecker.AddSessionAllowRule(toolName)
		}
	}
}

// unloadEntry 从缓存摘除并关闭 entry（释放 flock）。
func (m *Manager) unloadEntry(sid string, e *registryEntry, killRunner bool) {
	m.mu.Lock()
	if cur, ok := m.sessions[sid]; ok && cur == e {
		delete(m.sessions, sid)
	}
	m.mu.Unlock()
	e.close(context.Background(), killRunner)
}

func (m *Manager) getLoadedEntry(sid string) (*registryEntry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.sessions[sid]
	if !ok {
		return nil, false
	}
	if e.loadErr != nil || e.isClosed() {
		return nil, false
	}
	return e, true
}

func registrySortSessionIDs(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	if out == nil {
		out = []string{}
	}
	return out
}
