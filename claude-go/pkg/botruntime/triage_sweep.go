package botruntime

import (
	"context"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// triageStaleMaxAge 是分诊卡片的兜底存活上限：BFF 分诊引擎若长时间宕机，
// 超过该时长的 triaging 卡片自动升级为 needs_you，保证任何事项都不会永久消失。
const triageStaleMaxAge = 20 * time.Minute

func (r *Runtime) sweepTriagingOnce(ctx context.Context, maxAge time.Duration) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxAge <= 0 {
		maxAge = triageStaleMaxAge
	}
	now := time.Now()
	published := 0
	for _, uid := range r.knownUserIDs() {
		items, err := r.st.ListTriagingItems(ctx, uid)
		if err != nil || len(items) == 0 {
			continue
		}
		for _, it := range items {
			created, perr := time.Parse(time.RFC3339Nano, it.CreatedAt)
			if perr != nil {
				created, perr = time.Parse(time.RFC3339, it.CreatedAt)
			}
			if perr == nil && now.Sub(created) < maxAge {
				continue
			}
			upd, terr := r.st.TransitionTriagingItem(ctx, it.UserID, it.ID, it.Version,
				botcontract.ItemStateNeedsYou, "⏱ 分诊超时保护：Super Bot 分诊超时，自动转为人工拍板", nil)
			if terr != nil || upd == nil || upd.State != botcontract.ItemStateNeedsYou {
				continue
			}
			if upd.Kind != "review" {
				hasOpen := false
				if upd.RunID != "" {
					if q, qerr := r.st.OpenQuestionByRun(ctx, it.UserID, upd.RunID); qerr == nil && q != nil && q.ItemID == upd.ID {
						hasOpen = true
					}
				}
				if !hasOpen {
					_ = r.st.CreateQuestion(ctx, it.UserID, &botcontract.Question{
						UserID: it.UserID, ItemID: upd.ID, RunID: upd.RunID, SessionID: upd.SessionID,
						SubjectKey: upd.SubjectKey, Question: upd.Title, Options: upd.Options,
						State: botcontract.QuestionStateOpen,
					})
				}
			}
			published++
		}
	}
	return published
}
