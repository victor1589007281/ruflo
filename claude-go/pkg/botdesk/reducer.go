package botdesk

import (
	"sort"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

const (
	redDoneWindow      = 15 * time.Minute
	redBubbleTitleMax  = 40
	redBubbleErrMax    = 50
	redBubbleReplyMax  = 30
	redDefaultKind     = botcontract.KindBot
	redFallbackRunning = "执行中…"
	redFallbackQueued  = "排队等待槽位…"
	redFallbackBlocked = "执行受阻，点击查看"
	redFallbackWaiting = "等待人工拍板"
	redFallbackIdle    = "空闲 · 点击派活"
	redDefaultSpecies  = botcontract.SpeciesDog
)

// ValidSubjectState 校验字符串是否为契约定义的 7 种 subject 状态之一。
func ValidSubjectState(s string) bool {
	switch s {
	case botcontract.SubjectNeedsYou,
		botcontract.SubjectBlocked,
		botcontract.SubjectReview,
		botcontract.SubjectRunning,
		botcontract.SubjectQueued,
		botcontract.SubjectDone,
		botcontract.SubjectIdle:
		return true
	default:
		return false
	}
}

// SortSubjects 对 subject 列表做稳定排序：
// needs_you → blocked → review → running → queued → done → idle，
// 同 state 内按 Name 字典序（再按 Key 保证完全确定性）。
func SortSubjects(list []botcontract.Subject) {
	rank := func(state string) int {
		switch state {
		case botcontract.SubjectNeedsYou:
			return 0
		case botcontract.SubjectBlocked:
			return 1
		case botcontract.SubjectReview:
			return 2
		case botcontract.SubjectRunning:
			return 3
		case botcontract.SubjectQueued:
			return 4
		case botcontract.SubjectDone:
			return 5
		case botcontract.SubjectIdle:
			return 6
		default:
			return 7
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		ri, rj := rank(list[i].State), rank(list[j].State)
		if ri != rj {
			return ri < rj
		}
		if list[i].Name != list[j].Name {
			return list[i].Name < list[j].Name
		}
		return list[i].Key < list[j].Key
	})
}

// ReduceSubject 按严格优先级把观测、run 列表与 open items 折叠为一个 Subject。
// 纯函数：不读写 DB、不修改入参切片。
func ReduceSubject(obs botcontract.SubjectObservation, runs []botcontract.Run, items []botcontract.BotItem, updatedSeq int64, now time.Time) botcontract.Subject {
	kind := obs.Kind
	if kind == "" {
		kind = redDefaultKind
	}
	species := obs.Species
	if species == "" {
		species = redSpeciesForKind(kind)
	}

	sub := botcontract.Subject{
		Key:        obs.Key,
		Kind:       kind,
		Species:    species,
		Name:       obs.Name,
		Role:       obs.Role,
		Host:       obs.Host,
		Color:      obs.Color,
		Progress:   obs.Progress,
		Steer:      obs.Steer,
		Supplement: obs.Supplement,
		SessionID:  obs.SessionID,
		UpdatedSeq: updatedSeq,
		UpdatedAt:  now.UTC().Format(time.RFC3339Nano),
	}

	subRuns := redSubjectRuns(obs, runs)
	latest := redLatestRun(obs.RunID, subRuns)

	// open items（state == needs_you）拆为非 review 与 review 两组，保持原切片顺序。
	var decisionOpen, reviewOpen, allOpen []botcontract.BotItem
	for _, it := range items {
		if it.State != botcontract.ItemStateNeedsYou {
			continue
		}
		allOpen = append(allOpen, it)
		if it.Kind == "review" {
			reviewOpen = append(reviewOpen, it)
		} else {
			decisionOpen = append(decisionOpen, it)
		}
	}

	switch {
	// ① 非 review 的 open items → needs_you
	case len(decisionOpen) > 0:
		sub.State = botcontract.SubjectNeedsYou
		title := redRunes(decisionOpen[0].Title, redBubbleTitleMax)
		if strings.TrimSpace(title) == "" {
			title = redFallbackWaiting
		}
		sub.Bubble = title

	// ② 存在 waiting_human 的 run → needs_you（即使 item 尚未落库）；
	// 但处于 triaging 分诊中的 run 尚未轮到人类，不投成 needs_you。
	case redHasRunStateExcept(subRuns, botcontract.RunStateWaitingHuman, redTriagingRunIDs(items)):
		sub.State = botcontract.SubjectNeedsYou
		if len(allOpen) > 0 {
			if title := redRunes(allOpen[0].Title, redBubbleTitleMax); strings.TrimSpace(title) != "" {
				sub.Bubble = title
			} else {
				sub.Bubble = redFallbackWaiting
			}
		} else {
			sub.Bubble = redFallbackWaiting
		}

	// ③ review 的 open items → review
	case len(reviewOpen) > 0:
		sub.State = botcontract.SubjectReview
		title := redRunes(reviewOpen[0].Title, redBubbleTitleMax)
		if strings.TrimSpace(title) == "" {
			sub.Bubble = "审阅：待确认"
		} else {
			sub.Bubble = "审阅：" + title
		}

	// ④ 最新 run failed / ambiguous → blocked
	case latest != nil && (latest.State == botcontract.RunStateFailed || latest.State == botcontract.RunStateAmbiguous):
		sub.State = botcontract.SubjectBlocked
		if strings.TrimSpace(latest.Error) != "" {
			sub.Bubble = redRunes(latest.Error, redBubbleErrMax)
		} else {
			sub.Bubble = redFallbackBlocked
		}

	// ⑤ 有 running run 或 obs.Busy → running（progress 原样保留，不伪造）
	case obs.Busy || redHasRunState(subRuns, botcontract.RunStateRunning):
		sub.State = botcontract.SubjectRunning
		if strings.TrimSpace(obs.LastText) != "" {
			sub.Bubble = obs.LastText
		} else {
			sub.Bubble = redFallbackRunning
		}

	// ⑥ 有 queued run → queued
	case redHasRunState(subRuns, botcontract.RunStateQueued):
		sub.State = botcontract.SubjectQueued
		sub.Bubble = redFallbackQueued

	// ⑦ 最新 run completed 且在 15 分钟内 → done
	case latest != nil && latest.State == botcontract.RunStateCompleted && redWithinWindow(*latest, now, redDoneWindow):
		sub.State = botcontract.SubjectDone
		summary := strings.TrimSpace(latest.Reply)
		if summary == "" && latest.ResultCard != nil {
			summary = strings.TrimSpace(latest.ResultCard.Summary)
			if summary == "" {
				summary = strings.TrimSpace(latest.ResultCard.Title)
			}
		}
		if summary == "" {
			summary = strings.TrimSpace(latest.Prompt)
		}
		if summary == "" {
			sub.Bubble = "刚完成：任务已完成"
		} else {
			sub.Bubble = "刚完成：" + redRunes(summary, redBubbleReplyMax)
		}

	// ⑧ 兜底 idle
	default:
		sub.State = botcontract.SubjectIdle
		if strings.TrimSpace(obs.LastText) != "" {
			sub.Bubble = obs.LastText
		} else {
			sub.Bubble = redFallbackIdle
		}
	}

	// RunID：优先当前关联的 obs.RunID，否则用折叠选出的最新 run ID。
	if obs.RunID != "" {
		sub.RunID = obs.RunID
	} else if latest != nil {
		sub.RunID = latest.ID
	}

	return sub
}

func redSpeciesForKind(kind string) string {
	switch kind {
	case botcontract.KindWorkflow:
		return botcontract.SpeciesOctopus
	case botcontract.KindAgent:
		return botcontract.SpeciesOwl
	case botcontract.KindClaudeSession:
		return botcontract.SpeciesOtter
	default:
		return redDefaultSpecies
	}
}

func redRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// redSubjectRuns 筛出属于该 subject 的 run。SubjectKey 为空（调用方已过滤或测试直接传结构体）
// 或等于 obs.Key 的 run 视为本 subject；SessionID 相同也兜底归属。
func redSubjectRuns(obs botcontract.SubjectObservation, runs []botcontract.Run) []botcontract.Run {
	if len(runs) == 0 {
		return nil
	}
	out := make([]botcontract.Run, 0, len(runs))
	for _, r := range runs {
		if r.SubjectKey == "" || r.SubjectKey == obs.Key ||
			(obs.SessionID != "" && r.SessionID == obs.SessionID) {
			out = append(out, r)
		}
	}
	return out
}

func redHasRunState(runs []botcontract.Run, state string) bool {
	for _, r := range runs {
		if r.State == state {
			return true
		}
	}
	return false
}

// redLatestRun 优先选 ID == preferredID 的 run；否则按 CreatedAt、StartedAt、UpdatedAt、FinishedAt 最新一条。
func redLatestRun(preferredID string, runs []botcontract.Run) *botcontract.Run {
	if len(runs) == 0 {
		return nil
	}
	if preferredID != "" {
		for i := range runs {
			if runs[i].ID == preferredID {
				r := runs[i]
				return &r
			}
		}
	}
	best := runs[0]
	for i := 1; i < len(runs); i++ {
		if redRunNewer(runs[i], best) {
			best = runs[i]
		}
	}
	r := best
	return &r
}

func redRunNewer(a, b botcontract.Run) bool {
	for _, pair := range [][2]string{
		{a.CreatedAt, b.CreatedAt},
		{a.StartedAt, b.StartedAt},
		{a.UpdatedAt, b.UpdatedAt},
		{a.FinishedAt, b.FinishedAt},
	} {
		cmp := redCompareTimeStr(pair[0], pair[1])
		if cmp != 0 {
			return cmp > 0
		}
	}
	return a.ID > b.ID
}

func redCompareTimeStr(a, b string) int {
	if a == b {
		return 0
	}
	ta, oka := redParseTime(a)
	tb, okb := redParseTime(b)
	if oka && okb {
		if ta.After(tb) {
			return 1
		}
		if ta.Before(tb) {
			return -1
		}
		return 0
	}
	if oka != okb {
		if oka {
			return 1
		}
		return -1
	}
	return strings.Compare(a, b)
}

func redParseTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func redWithinWindow(r botcontract.Run, now time.Time, window time.Duration) bool {
	ts := r.FinishedAt
	if strings.TrimSpace(ts) == "" {
		ts = r.UpdatedAt
	}
	t, ok := redParseTime(ts)
	if !ok {
		return false
	}
	// 允许 1 分钟的时钟偏移（刚写入的未来 finished_at 仍算刚完成），上限 15 分钟。
	d := now.Sub(t)
	return d <= window && d >= -time.Minute
}

func redTriagingRunIDs(items []botcontract.BotItem) map[string]bool {
	var out map[string]bool
	for _, it := range items {
		if it.State == botcontract.ItemStateTriaging && it.RunID != "" {
			if out == nil {
				out = make(map[string]bool)
			}
			out[it.RunID] = true
		}
	}
	return out
}

func redHasRunStateExcept(runs []botcontract.Run, state string, exceptRunIDs map[string]bool) bool {
	for _, r := range runs {
		if r.State == state && !exceptRunIDs[r.ID] {
			return true
		}
	}
	return false
}
