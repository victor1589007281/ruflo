package botorch

import (
	"context"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
)

type botAdapter struct{ baseAdapter }

func (a *botAdapter) Kind() string { return botcontract.KindBot }

func (a *botAdapter) Observe(ctx context.Context, userID string) ([]botcontract.SubjectObservation, error) {
	out := make([]botcontract.SubjectObservation, 0)
	var st *botstore.Store = a.deps.Store
	var subs []botcontract.Subject
	if st != nil {
		listed, err := st.ListSubjects(ctx, userID)
		if err != nil {
			return nil, err
		}
		subs = listed
	}
	activeMap := activeRunsBySubject(ctx, st, userID)

	for _, sub := range subs {
		if sub.Kind != "" && sub.Kind != botcontract.KindBot {
			continue
		}
		species := sub.Species
		if species == "" {
			species = botcontract.SpeciesDog
		}
		host := sub.Host
		if host == "" {
			host = "local"
		}
		busy := (a.deps.Host != nil && sub.SessionID != "" && a.deps.Host.Busy(sub.SessionID)) || len(activeMap[sub.Key]) > 0
		// Run 结构无 progress 字段，有投影 progress 则透传，否则保持 nil（不伪造进度）。
		progress := sub.Progress
		out = append(out, botcontract.SubjectObservation{
			Key:        sub.Key,
			Kind:       botcontract.KindBot,
			Species:    species,
			Name:       sub.Name,
			Role:       sub.Role,
			Host:       host,
			Color:      sub.Color,
			SessionID:  sub.SessionID,
			RunID:      sub.RunID,
			Busy:       busy,
			Steer:      sub.Steer,
			Supplement: sub.Supplement,
			Progress:   progress,
			LastText:   sub.Bubble,
		})
	}
	return out, nil
}

func (a *botAdapter) SteerOrSupplement(ctx context.Context, subjectKey, text string) (botcontract.ChatReceipt, error) {
	return a.baseAdapter.steerForUser(ctx, a.resolveUserID(subjectKey), subjectKey, text, "auto")
}

func (a *botAdapter) Detail(ctx context.Context, subjectKey string) (*botcontract.SubjectDetail, error) {
	return a.baseAdapter.detailForUser(ctx, a.resolveUserID(subjectKey), subjectKey)
}
