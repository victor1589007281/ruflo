package botorch

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// baseAdapter 为 4 个内置 adapter 提供共享的 Store/Host/Exec 访问与回执能力。
type baseAdapter struct {
	deps Deps
	reg  *Registry
}

func (b *baseAdapter) registry() *Registry { return b.reg }

func (b *baseAdapter) resolveUserID(subjectKey string) string {
	if b.reg != nil {
		return b.reg.resolveUserID(subjectKey)
	}
	return ""
}

func (b *baseAdapter) steerForUser(ctx context.Context, userID, subjectKey, text, mode string) (botcontract.ChatReceipt, error) {
	sub, _ := findSubjectInStore(ctx, b.deps.Store, userID, subjectKey)
	if sub.Key == "" {
		sub.Key = subjectKey
	}
	return fallbackSteer(ctx, b.deps, userID, sub, text, mode)
}

func (b *baseAdapter) detailForUser(ctx context.Context, userID, subjectKey string) (*botcontract.SubjectDetail, error) {
	if b.reg != nil {
		return b.reg.Detail(ctx, userID, subjectKey)
	}
	sub, ok := findSubjectInStore(ctx, b.deps.Store, userID, subjectKey)
	if !ok {
		return nil, subjectNotFoundError(subjectKey)
	}
	return buildDetail(ctx, b.deps, userID, sub)
}

// activeRunsBySubject 一次读取全部 active（queued/running）runs 并按 subjectKey 分组，避免 N+1 查询。
func activeRunsBySubject(ctx context.Context, st *botstore.Store, userID string) map[string][]botcontract.Run {
	out := make(map[string][]botcontract.Run)
	if st == nil {
		return out
	}
	runs, err := st.ListActiveRuns(ctx, userID)
	if err != nil {
		return out
	}
	for _, r := range runs {
		out[r.SubjectKey] = append(out[r.SubjectKey], r)
	}
	return out
}

func findSubjectInStore(ctx context.Context, st *botstore.Store, userID, subjectKey string) (botcontract.Subject, bool) {
	if st == nil {
		return botcontract.Subject{}, false
	}
	subs, err := st.ListSubjects(ctx, userID)
	if err != nil {
		return botcontract.Subject{}, false
	}
	for _, s := range subs {
		if s.Key == subjectKey {
			return s, true
		}
	}
	return botcontract.Subject{}, false
}

func listStoreSubjects(ctx context.Context, st *botstore.Store, userID string) []botcontract.Subject {
	if st == nil {
		return nil
	}
	subs, err := st.ListSubjects(ctx, userID)
	if err != nil {
		return nil
	}
	return subs
}

func buildDetail(ctx context.Context, deps Deps, userID string, sub botcontract.Subject) (*botcontract.SubjectDetail, error) {
	st := deps.Store
	runs := make([]botcontract.Run, 0)
	items := make([]botcontract.BotItem, 0)
	events := make([]botcontract.Event, 0)

	if st != nil {
		if rs, err := st.ListRuns(ctx, userID, sub.Key, nil, 20); err == nil && rs != nil {
			runs = rs
		}
		if allItems, err := st.ListItems(ctx, userID, nil); err == nil {
			for _, it := range allItems {
				if it.SubjectKey != sub.Key {
					continue
				}
				if it.State == botcontract.ItemStateNeedsYou || it.State == botcontract.ItemStateSnoozed {
					items = append(items, it)
				}
			}
		}
		if evs, err := st.EventsAfter(ctx, userID, 0, 200); err == nil {
			matched := make([]botcontract.Event, 0, len(evs))
			for _, ev := range evs {
				if ev.EntityID == sub.Key || eventPayloadHasSubject(ev.Payload, sub.Key) {
					matched = append(matched, ev)
				}
			}
			// 取最近（尾部）最多 30 条，保持 seq 升序。
			if len(matched) > 30 {
				matched = matched[len(matched)-30:]
			}
			events = append(events, matched...)
		}
	}

	kind := sub.Kind
	if kind == "" {
		kind = botcontract.KindBot
	}
	return &botcontract.SubjectDetail{
		Subject:      sub,
		RecentRuns:   runs,
		OpenItems:    items,
		RecentEvents: events,
		Capabilities: map[string]bool{
			"steer":      sub.Steer,
			"supplement": sub.Supplement,
			"cancel":     true,
			"attach":     kind == botcontract.KindClaudeSession,
		},
	}, nil
}

func eventPayloadHasSubject(payload map[string]any, subjectKey string) bool {
	if len(payload) == 0 || subjectKey == "" {
		return false
	}
	for _, k := range []string{"subjectKey", "subject_key", "key"} {
		if v, ok := payload[k].(string); ok && v == subjectKey {
			return true
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	return strings.Contains(string(raw), subjectKey)
}

func isWebappExecutor(exec sessionapi.SessionExecutor) bool {
	if exec == nil {
		return false
	}
	_, ok := exec.(*sessionapi.WebappExecutor)
	return ok
}
