package botdesk

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
)

// Projector 把 adapter 观测与 botstore 中的 runs/items 折叠后写回 subjects 投影表。
type Projector struct {
	st        *botstore.Store
	observeFn func(ctx context.Context, userID string) []botcontract.SubjectObservation
}

// NewProjector 构造投影器。observeFn 可 nil（仅基于已注册 subjects 与 store 数据投影）。
func NewProjector(st *botstore.Store, observeFn func(ctx context.Context, userID string) []botcontract.SubjectObservation) *Projector {
	return &Projector{st: st, observeFn: observeFn}
}

// Project 执行一次投影：合并观测到的 key 与已注册但未被本次观测覆盖的 key，
// 未变化行的 UpdatedSeq/UpdatedAt 保持不变，最后写库并返回最新投影列表。
func (p *Projector) Project(ctx context.Context, userID string) ([]botcontract.Subject, error) {
	obsList := p.safeObserve(ctx, userID)
	obsByKey := make(map[string]botcontract.SubjectObservation, len(obsList))
	for _, obs := range obsList {
		if obs.Key == "" {
			continue
		}
		obsByKey[obs.Key] = obs
	}

	registered, err := p.st.ListSubjects(ctx, userID)
	if err != nil {
		return nil, err
	}
	regByKey := make(map[string]botcontract.Subject, len(registered))
	keySet := make(map[string]struct{}, len(obsByKey)+len(registered))
	for k := range obsByKey {
		keySet[k] = struct{}{}
	}
	for _, reg := range registered {
		if reg.Key == "" {
			continue
		}
		regByKey[reg.Key] = reg
		keySet[reg.Key] = struct{}{}
	}

	// 全量 items 只查一次，按 SubjectKey 在内存分组，避免每个 subject 全扫一次。
	allItems, err := p.st.ListItems(ctx, userID, nil)
	if err != nil {
		return nil, err
	}
	itemsByKey := make(map[string][]botcontract.BotItem, len(allItems))
	for _, it := range allItems {
		itemsByKey[it.SubjectKey] = append(itemsByKey[it.SubjectKey], it)
	}

	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	now := time.Now()
	out := make([]botcontract.Subject, 0, len(keys))
	for _, key := range keys {
		obs, observed := obsByKey[key]
		reg, isReg := regByKey[key]

		runs, err := p.st.ListRuns(ctx, userID, key, nil, 30)
		if err != nil {
			return nil, err
		}
		if observed {
			// 观测字段缺失时从已注册身份行补齐字符串身份字段（保护刚注册信息）。
			if isReg {
				obs = projFillIdentity(obs, reg)
			}
		} else if isReg {
			// 已注册但本次未被 adapter 观测到：用注册行身份 + active run 推断 Busy，
			// 避免刚 Dispatch 注册还没来得及被观测到的 subject 被清成空白。
			obs = botcontract.SubjectObservation{
				Key:        reg.Key,
				Kind:       reg.Kind,
				Species:    reg.Species,
				Name:       reg.Name,
				Role:       reg.Role,
				Host:       reg.Host,
				Color:      reg.Color,
				SessionID:  reg.SessionID,
				Steer:      reg.Steer,
				Supplement: reg.Supplement,
			}
			for _, r := range runs {
				if r.State == botcontract.RunStateRunning {
					obs.Busy = true
					break
				}
			}
		}

		// 过滤混入的其他 subject 的 run（保留 SubjectKey 匹配或 SessionID 匹配的 run）。
		filtered := make([]botcontract.Run, 0, len(runs))
		for _, r := range runs {
			if r.SubjectKey == key || (obs.SessionID != "" && r.SessionID == obs.SessionID) {
				filtered = append(filtered, r)
			}
		}
		runs = filtered

		prevSeq := int64(0)
		if isReg {
			prevSeq = reg.UpdatedSeq
		}
		sub := ReduceSubject(obs, runs, itemsByKey[key], prevSeq, now)

		if isReg {
			// 若无 runs 导致 RunID 为空但原注册行有 RunID，保留原关联。
			if sub.RunID == "" && !observed {
				sub.RunID = reg.RunID
			}
			// state/bubble/progress/runID/sessionID 未变化时保留原 UpdatedSeq 与 UpdatedAt。
			if reg.State == sub.State &&
				reg.Bubble == sub.Bubble &&
				projSameFloat(reg.Progress, sub.Progress) &&
				reg.RunID == sub.RunID &&
				reg.SessionID == sub.SessionID {
				sub.UpdatedSeq = reg.UpdatedSeq
				sub.UpdatedAt = reg.UpdatedAt
			}
		}
		out = append(out, sub)
	}

	// live_sess_ 是仅在会话 Busy 期间存在的临时投影行：若本轮未观测到（!observed），
	// 不适用上方「已注册未观测保留」兜底，直接从 out 排除（不 Upsert）并删除残留行。
	const liveSessionKeyPrefix = "live_sess_"
	staleLiveKeys := make([]string, 0)
	kept := out[:0]
	for _, sub := range out {
		if _, observed := obsByKey[sub.Key]; !observed && strings.HasPrefix(sub.Key, liveSessionKeyPrefix) {
			staleLiveKeys = append(staleLiveKeys, sub.Key)
			continue
		}
		kept = append(kept, sub)
	}
	out = kept
	if len(staleLiveKeys) > 0 {
		if err := p.st.DeleteSubjects(ctx, userID, staleLiveKeys); err != nil {
			return nil, err
		}
	}

	SortSubjects(out)
	if _, err := p.st.UpsertSubjects(ctx, userID, out); err != nil {
		return nil, err
	}
	return p.st.ListSubjects(ctx, userID)
}

// safeObserve 调用 observeFn 并捕获 panic，防止单次观测异常打崩后台投影循环。
func (p *Projector) safeObserve(ctx context.Context, userID string) (out []botcontract.SubjectObservation) {
	if p.observeFn == nil {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			out = nil
		}
	}()
	return p.observeFn(ctx, userID)
}

func projFillIdentity(obs botcontract.SubjectObservation, reg botcontract.Subject) botcontract.SubjectObservation {
	if obs.Kind == "" {
		obs.Kind = reg.Kind
	}
	if obs.Species == "" {
		obs.Species = reg.Species
	}
	if obs.Name == "" {
		obs.Name = reg.Name
	}
	if obs.Role == "" {
		obs.Role = reg.Role
	}
	if obs.Host == "" {
		obs.Host = reg.Host
	}
	if obs.Color == "" {
		obs.Color = reg.Color
	}
	if obs.SessionID == "" {
		obs.SessionID = reg.SessionID
	}
	return obs
}

func projSameFloat(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
