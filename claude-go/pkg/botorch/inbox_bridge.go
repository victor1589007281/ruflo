package botorch

import (
	"context"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// fallbackSteer 在 Runtime 未注入或 subject 为 agent/workflow 时的诚实兜底：
// 仅当 exec.Inject 真实返回 true 才报 steered；否则写 run_inputs（state=queued）并报 supplement_queued。
func fallbackSteer(ctx context.Context, deps Deps, userID string, sub botcontract.Subject, text, mode string) (botcontract.ChatReceipt, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	kind := sub.Kind
	if kind == "" {
		kind = botcontract.KindBot
	}
	sessionID := sub.SessionID
	runID := sub.RunID

	if deps.Store != nil {
		if runs, err := deps.Store.ListRuns(ctx, userID, sub.Key, []string{botcontract.RunStateRunning, botcontract.RunStateQueued}, 10); err == nil && len(runs) > 0 {
			// 优先 running 的 run（有活跃轮可插话），其次 queued。
			chosen := runs[0]
			for _, r := range runs {
				if r.State == botcontract.RunStateRunning {
					chosen = r
					break
				}
			}
			if chosen.ID != "" {
				runID = chosen.ID
			}
			if sessionID == "" {
				sessionID = chosen.SessionID
			}
		}
	}

	if mode != "supplement" && kind != botcontract.KindWorkflow && sessionID != "" && deps.Exec != nil && !isWebappExecutor(deps.Exec) {
		hostRunID := deps.Exec.ReservedRunID(sessionID)
		if hostRunID != "" {
			ok, err := deps.Exec.Inject(ctx, hostRunID, text)
			if err == nil && ok {
				if runID == "" {
					runID = hostRunID
				}
				return botcontract.ChatReceipt{
					ID:          localID("rcpt"),
					Action:      "steer",
					Disposition: botcontract.DispSteered,
					Message:     "已插话到当前执行轮",
					SubjectKey:  sub.Key,
					RunID:       runID,
				}, nil
			}
		}
	}

	// 无法直接插话：诚实落 run_inputs 排队，声明下一轮生效。
	if deps.Store != nil {
		in := &botcontract.RunInput{
			ID:          localID("ri"),
			RunID:       runID,
			SessionID:   sessionID,
			SubjectKey:  sub.Key,
			UserID:      userID,
			Kind:        "supplement",
			Text:        text,
			Disposition: botcontract.DispSupplementQueued,
			State:       "queued",
			CreatedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		}
		if err := deps.Store.EnqueueRunInput(ctx, userID, in); err != nil {
			return botcontract.ChatReceipt{}, err
		}
	}

	msg := "已记录补充意见，将在下一轮生效"
	if kind == botcontract.KindWorkflow {
		msg = "工作流不支持直接插话，补充意见已入队，将在下一轮生效"
	}
	return botcontract.ChatReceipt{
		ID:          localID("rcpt"),
		Action:      "supplement",
		Disposition: botcontract.DispSupplementQueued,
		Message:     msg,
		SubjectKey:  sub.Key,
		RunID:       runID,
	}, nil
}
