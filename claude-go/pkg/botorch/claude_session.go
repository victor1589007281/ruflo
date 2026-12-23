package botorch

import (
	"context"
	"strings"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

type claudeSessionAdapter struct{ baseAdapter }

func (a *claudeSessionAdapter) Kind() string { return botcontract.KindClaudeSession }

func (a *claudeSessionAdapter) Observe(ctx context.Context, userID string) ([]botcontract.SubjectObservation, error) {
	out := make([]botcontract.SubjectObservation, 0)
	st := a.deps.Store
	if st == nil {
		return out, nil
	}
	subs, err := st.ListSubjects(ctx, userID)
	if err != nil {
		return nil, err
	}

	// 严格只观测已登记的 claude_session subject，绝不把 Host.List() 的全部历史会话塞进桌面。
	specsByID := make(map[string]sessionapi.Spec)
	if a.deps.Host != nil {
		for _, sp := range a.deps.Host.List() {
			specsByID[sp.ID] = sp
		}
	}
	activeMap := activeRunsBySubject(ctx, st, userID)

	steerCap, supplementCap := true, true
	if isWebappExecutor(a.deps.Exec) {
		// WebappExecutor.Inject 恒 false，诚实声明不可直接插话（T09）。
		steerCap, supplementCap = false, true
	}

	for _, sub := range subs {
		if sub.Kind != botcontract.KindClaudeSession {
			continue
		}
		if strings.HasPrefix(sub.Key, LiveSessionKeyPrefix) {
			// live_sess_ 临时行由 LiveSessionObservations（ObserveExtra）独占观测。
			// 若这里从 subjects 表回放它，会话跑完后它仍会被视为「已观测」而永久残留。
			continue
		}
		if sub.SessionID != "" && sub.SessionID == botcontract.SuperBotSessionID {
			// 内部 Super Bot 头狼会话不作为普通水獭会话出现在桌面。
			continue
		}
		spec, inHost := specsByID[sub.SessionID]
		species := sub.Species
		if species == "" {
			species = botcontract.SpeciesOtter
		}
		name := sub.Name
		if name == "" && inHost && spec.Name != "" {
			name = spec.Name
		}
		host := sub.Host
		if host == "" {
			host = "local"
		}
		color := sub.Color
		if color == "" {
			color = "#0284c7" // KIND_META claude_session
		}
		sessionBusy := a.deps.Host != nil && sub.SessionID != "" && a.deps.Host.Busy(sub.SessionID)
		busy := sessionBusy || len(activeMap[sub.Key]) > 0 || activeSessionBusy(activeMap, sub.SessionID)

		out = append(out, botcontract.SubjectObservation{
			Key:        sub.Key,
			Kind:       botcontract.KindClaudeSession,
			Species:    species,
			Name:       name,
			Role:       sub.Role,
			Host:       host,
			Color:      color,
			SessionID:  sub.SessionID,
			RunID:      sub.RunID,
			Busy:       busy,
			Steer:      steerCap,
			Supplement: supplementCap,
			Progress:   sub.Progress,
			LastText:   sub.Bubble,
		})
	}
	return out, nil
}

func activeSessionBusy(activeMap map[string][]botcontract.Run, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	for _, runs := range activeMap {
		for _, r := range runs {
			if r.SessionID == sessionID && r.State == botcontract.RunStateRunning {
				return true
			}
		}
	}
	return false
}

func (a *claudeSessionAdapter) SteerOrSupplement(ctx context.Context, subjectKey, text string) (botcontract.ChatReceipt, error) {
	return a.baseAdapter.steerForUser(ctx, a.resolveUserID(subjectKey), subjectKey, text, "auto")
}

func (a *claudeSessionAdapter) Detail(ctx context.Context, subjectKey string) (*botcontract.SubjectDetail, error) {
	return a.baseAdapter.detailForUser(ctx, a.resolveUserID(subjectKey), subjectKey)
}
