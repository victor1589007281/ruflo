package remotecontrol

// handoff.go — Handoff 参数归一与交接后清理辅助。

import "strings"

func handoffNormalizeTarget(to string) (string, bool) {
	to = strings.TrimSpace(to)
	if to == "" {
		to = TrackLocal
	}
	switch to {
	case TrackLocal, TrackClaudeGo:
		return to, true
	default:
		return "", false
	}
}

// handoffReleaseToLocal 在 TurnEngine.Handoff(to != claude-go) 成功后卸载本侧 entry：
// te.Dispose(ctx, false)（经 e.close 幂等执行一次）→ broker.Close → bus.Close → flock 释放。
func (m *Manager) handoffReleaseToLocal(sid string, entry *registryEntry) {
	m.unloadEntry(sid, entry, false)
}
