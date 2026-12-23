package botorch

import (
	"context"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

type agentAdapter struct{ baseAdapter }

func (a *agentAdapter) Kind() string { return botcontract.KindAgent }

func (a *agentAdapter) Observe(ctx context.Context, userID string) ([]botcontract.SubjectObservation, error) {
	st := a.deps.Store
	subs := listStoreSubjects(ctx, st, userID)
	activeMap := activeRunsBySubject(ctx, st, userID)

	// ObserveExtra 由 Registry.ObserveAll 统一合并并按 key 去重，adapter 内只读 Store 登记主体，
	// 避免外部源被重复合并或覆盖 adapter 的能力边界。
	out := make([]botcontract.SubjectObservation, 0, len(subs))

	for _, sub := range subs {
		if sub.Kind != botcontract.KindAgent {
			continue
		}
		species := sub.Species
		if species == "" {
			species = botcontract.SpeciesOwl
		}
		host := sub.Host
		if host == "" {
			host = "local"
		}
		busy := len(activeMap[sub.Key]) > 0 || (a.deps.Host != nil && sub.SessionID != "" && a.deps.Host.Busy(sub.SessionID))
		out = append(out, botcontract.SubjectObservation{
			Key:        sub.Key,
			Kind:       botcontract.KindAgent,
			Species:    species,
			Name:       sub.Name,
			Role:       sub.Role,
			Host:       host,
			Color:      sub.Color,
			SessionID:  sub.SessionID,
			RunID:      sub.RunID,
			Busy:       busy,
			Steer:      sub.Steer,
			Supplement: true,
			Progress:   sub.Progress,
			LastText:   sub.Bubble,
		})
	}
	return out, nil
}

func (a *agentAdapter) SteerOrSupplement(ctx context.Context, subjectKey, text string) (botcontract.ChatReceipt, error) {
	return a.baseAdapter.steerForUser(ctx, a.resolveUserID(subjectKey), subjectKey, text, "auto")
}

func (a *agentAdapter) Detail(ctx context.Context, subjectKey string) (*botcontract.SubjectDetail, error) {
	return a.baseAdapter.detailForUser(ctx, a.resolveUserID(subjectKey), subjectKey)
}
