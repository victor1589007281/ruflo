package remotecontrol

import (
	"os"
	"time"
)

// watchdog.go — 轻量周期心跳：只更新已加载 detached 会话的 RunnerMeta.HeartbeatAt 与 LockInfo 心跳。

const watchdogInterval = 10 * time.Second

func (m *Manager) watchdogLoop() {
	ticker := time.NewTicker(watchdogInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.watchdogTick()
		}
	}
}

func (m *Manager) watchdogTick() {
	m.mu.Lock()
	entries := make([]*registryEntry, 0, len(m.sessions))
	for _, e := range m.sessions {
		entries = append(entries, e)
	}
	m.mu.Unlock()

	for _, e := range entries {
		if e == nil || e.isClosed() || e.store == nil || e.lock == nil {
			continue
		}
		st, err := e.store.Load()
		if err != nil || st == nil {
			continue
		}
		ownerTrack := st.OwnerTrack
		if ownerTrack == "" {
			ownerTrack = TrackClaudeGo
		}
		now := m.nowFn()
		e.lock.lockWriteLockInfo(LockInfo{
			InstanceID:  m.deps.InstanceID,
			OwnerTrack:  ownerTrack,
			Pid:         os.Getpid(),
			Epoch:       now.Unix(),
			HeartbeatAt: now,
		}, false)

		mode := st.Config.RunnerMode
		if mode == "" {
			mode = st.Runner.Mode
		}
		if mode != RunnerModeDetached {
			continue
		}
		meta, err := e.store.RunnerMeta()
		if err != nil || meta == nil || meta.Pid <= 0 {
			continue
		}
		if !adoptProcessAlive(meta.Pid, meta.ProcessStartTime) {
			continue
		}
		meta.HeartbeatAt = now
		if m.bridgePort > 0 {
			meta.BridgePort = m.bridgePort
		}
		if err := e.store.SaveRunnerMeta(meta); err != nil {
			m.logf("remotecontrol: watchdog save runner meta failed: %v", err)
		}
	}
}
