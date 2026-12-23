package botorch

import (
	"context"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

type workflowAdapter struct{ baseAdapter }

func (a *workflowAdapter) Kind() string { return botcontract.KindWorkflow }

func (a *workflowAdapter) Observe(ctx context.Context, userID string) ([]botcontract.SubjectObservation, error) {
	st := a.deps.Store
	subs := listStoreSubjects(ctx, st, userID)
	activeMap := activeRunsBySubject(ctx, st, userID)

	// ObserveExtra 由 Registry.ObserveAll 统一合并并按 key 去重，adapter 内只读 Store 登记主体。
	out := make([]botcontract.SubjectObservation, 0, len(subs))

	for _, sub := range subs {
		if sub.Kind != botcontract.KindWorkflow {
			continue
		}
		species := sub.Species
		if species == "" {
			species = botcontract.SpeciesOctopus
		}
		host := sub.Host
		if host == "" {
			host = "WorkflowExecutor"
		}
		// running/queued 的 active run 推导 Busy=true；工作流不可直接 Inject，steer=false、supplement=true。
		busy := len(activeMap[sub.Key]) > 0
		out = append(out, botcontract.SubjectObservation{
			Key:        sub.Key,
			Kind:       botcontract.KindWorkflow,
			Species:    species,
			Name:       sub.Name,
			Role:       sub.Role,
			Host:       host,
			Color:      sub.Color,
			SessionID:  sub.SessionID,
			RunID:      sub.RunID,
			Busy:       busy,
			Steer:      false,
			Supplement: true,
			Progress:   sub.Progress,
			LastText:   sub.Bubble,
		})
	}
	return out, nil
}

func (a *workflowAdapter) SteerOrSupplement(ctx context.Context, subjectKey, text string) (botcontract.ChatReceipt, error) {
	return a.baseAdapter.steerForUser(ctx, a.resolveUserID(subjectKey), subjectKey, text, "supplement")
}

func (a *workflowAdapter) Detail(ctx context.Context, subjectKey string) (*botcontract.SubjectDetail, error) {
	return a.baseAdapter.detailForUser(ctx, a.resolveUserID(subjectKey), subjectKey)
}
