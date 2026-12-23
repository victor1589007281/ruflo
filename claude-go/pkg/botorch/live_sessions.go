package botorch

import (
	"context"
	"strings"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// LiveSessionKeyPrefix 是「正在运行的本地会话」临时投影行的稳定 key 前缀。
// 该前缀的行由 LiveSessionObservations 独占产出：claudeSessionAdapter 不回放它，
// Project 在会话不再 Busy（本轮未观测到）时直接从 subjects 表清除。
const LiveSessionKeyPrefix = "live_sess_"

const (
	liveSessionNameMaxRunes = 28
	liveSessionRoleMaxRunes = 40
)

// LiveSessionObservations 从 host.List() 中找出当前真正在运行（host.Busy(sp.ID) == true）
// 且未被任何已登记 subject 的 SessionID 占用的会话，投影为 claude_session / 水獭。
//
// 只读约束：仅调用 host.List() / host.Busy() 与 st.ListSubjects()，
// 绝不调用 Ensure / Reserve / Run / Delete 等会改变会话状态的接口。
// ctx 取消、host/st 为 nil 或查询失败时均返回非 nil 空切片。
func LiveSessionObservations(ctx context.Context, host sessionapi.Host, st *botstore.Store, userID string) (out []botcontract.SubjectObservation) {
	out = make([]botcontract.SubjectObservation, 0)
	if host == nil || st == nil {
		return out
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return out
	}
	// 防御 host 为 typed-nil 或实现内部 panic：保证纯观测路径绝不打崩投影循环。
	defer func() {
		if r := recover(); r != nil {
			out = make([]botcontract.SubjectObservation, 0)
		}
	}()

	subs, err := st.ListSubjects(ctx, userID)
	if err != nil {
		return out
	}
	occupied := make(map[string]struct{}, len(subs))
	for _, sub := range subs {
		// 排除我们自己上一轮投影落库的 live_sess_ 行：它的 SessionID 也是 sp.ID，
		// 若算入「已占用」会导致下一轮漏观测并被 Project 当成残留删掉（反复闪现）。
		if strings.HasPrefix(sub.Key, LiveSessionKeyPrefix) {
			continue
		}
		if sub.SessionID != "" {
			occupied[sub.SessionID] = struct{}{}
		}
	}

	seen := make(map[string]struct{})
	for _, sp := range host.List() {
		if ctx.Err() != nil {
			return out
		}
		if sp.ID == "" || sp.ID == botcontract.SuperBotSessionID {
			continue
		}
		if _, ok := seen[sp.ID]; ok {
			continue
		}
		if _, ok := occupied[sp.ID]; ok {
			continue
		}
		if !host.Busy(sp.ID) {
			continue
		}
		seen[sp.ID] = struct{}{}

		name := sp.Name
		if strings.TrimSpace(name) == "" {
			name = sp.ID
		}
		name = truncateLiveSessionRunes(name, liveSessionNameMaxRunes)

		role := "claude-go 会话"
		if strings.TrimSpace(sp.App) != "" {
			role = truncateLiveSessionRunes("会话 · "+sp.App, liveSessionRoleMaxRunes)
		}

		lastText := "正在执行会话回合"
		if strings.TrimSpace(sp.ModelAlias) != "" {
			lastText = "运行中 · " + sp.ModelAlias
		}

		out = append(out, botcontract.SubjectObservation{
			Key:        LiveSessionKeyPrefix + sp.ID,
			Kind:       botcontract.KindClaudeSession,
			Species:    botcontract.SpeciesOtter,
			Name:       name,
			Role:       role,
			Host:       "local",
			Color:      "#0284c7",
			SessionID:  sp.ID,
			Busy:       true,
			Steer:      true,
			Supplement: true,
			RawStatus:  "running",
			LastText:   lastText,
			// Progress 保持 nil，不伪造进度。
		})
	}
	return out
}

func truncateLiveSessionRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
