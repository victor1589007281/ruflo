package botorch

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botinbox"
)

// Registry 管理 4 类内置 SubjectAdapter，并对外提供聚合观测、插话分发与详情组装。
type Registry struct {
	deps Deps

	mu       sync.RWMutex
	adapters []SubjectAdapter
	byKind   map[string]SubjectAdapter
	keyUsers map[string]string
	lastUser string
}

// NewRegistry 创建包含 bot / claude_session / agent / workflow 四个内置 adapter 的注册表。
func NewRegistry(deps Deps) *Registry {
	r := &Registry{
		deps:     deps,
		adapters: make([]SubjectAdapter, 0, 4),
		byKind:   make(map[string]SubjectAdapter, 4),
		keyUsers: make(map[string]string),
	}
	r.adapters = append(r.adapters,
		&botAdapter{baseAdapter{deps: deps, reg: r}},
		&claudeSessionAdapter{baseAdapter{deps: deps, reg: r}},
		&agentAdapter{baseAdapter{deps: deps, reg: r}},
		&workflowAdapter{baseAdapter{deps: deps, reg: r}},
	)
	for _, a := range r.adapters {
		r.byKind[a.Kind()] = a
	}
	return r
}

// Adapters 按固定顺序（bot, claude_session, agent, workflow 及后续注册扩展）返回 adapter 副本切片。
func (r *Registry) Adapters() []SubjectAdapter {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]SubjectAdapter, len(r.adapters))
	copy(out, r.adapters)
	return out
}

// Register 注册或替换同 Kind 的 adapter（便于外部扩展源或测试注入 fake adapter）。
func (r *Registry) Register(a SubjectAdapter) {
	if a == nil {
		return
	}
	kind := a.Kind()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byKind == nil {
		r.byKind = make(map[string]SubjectAdapter)
	}
	if _, exists := r.byKind[kind]; exists {
		for i, cur := range r.adapters {
			if cur.Kind() == kind {
				r.adapters[i] = a
				break
			}
		}
	} else {
		r.adapters = append(r.adapters, a)
	}
	r.byKind[kind] = a
}

// AdapterFor 按 kind 取 adapter；未知 kind 返回包装 botcontract.ErrInvalidInput 的错误。
func (r *Registry) AdapterFor(kind string) (SubjectAdapter, error) {
	k := strings.TrimSpace(kind)
	if k == "" {
		k = botcontract.KindBot
	}
	r.mu.RLock()
	a, ok := r.byKind[k]
	r.mu.RUnlock()
	if !ok || a == nil {
		return nil, fmt.Errorf("%w: unknown subject kind %q", botcontract.ErrInvalidInput, kind)
	}
	return a, nil
}

// ObserveAll 合并 4 个 adapter 的 Observe 结果与可选 ObserveExtra。
// 单个 adapter 返回 error 或 panic 只丢弃该 adapter 本次结果，绝不影响其他 adapter；
// ObserveExtra 同样 panic 隔离。按 Key 去重（后者覆盖补充前者），绝不返回 nil 切片。
func (r *Registry) ObserveAll(ctx context.Context, userID string) []botcontract.SubjectObservation {
	r.recordUser(userID)

	merged := make([]botcontract.SubjectObservation, 0)
	indexByKey := make(map[string]int)
	appendObs := func(obs []botcontract.SubjectObservation) {
		for _, o := range obs {
			if o.Key != "" {
				if idx, ok := indexByKey[o.Key]; ok {
					merged[idx] = o
					continue
				}
				indexByKey[o.Key] = len(merged)
			}
			merged = append(merged, o)
		}
	}

	for _, a := range r.Adapters() {
		obs, ok := safeAdapterObserve(ctx, a, userID)
		if !ok {
			continue
		}
		appendObs(obs)
	}

	if r.deps.ObserveExtra != nil {
		if extra, ok := safeExtraObserve(ctx, r.deps.ObserveExtra, userID); ok {
			appendObs(extra)
		}
	}
	return merged
}

func safeAdapterObserve(ctx context.Context, a SubjectAdapter, userID string) (obs []botcontract.SubjectObservation, ok bool) {
	if a == nil {
		return nil, false
	}
	defer func() {
		if rec := recover(); rec != nil {
			obs = nil
			ok = false
		}
	}()
	res, err := a.Observe(ctx, userID)
	if err != nil {
		return nil, false
	}
	return res, true
}

func safeExtraObserve(ctx context.Context, fn func(context.Context, string) []botcontract.SubjectObservation, userID string) (obs []botcontract.SubjectObservation, ok bool) {
	defer func() {
		if rec := recover(); rec != nil {
			obs = nil
			ok = false
		}
	}()
	return fn(ctx, userID), true
}

// Steer 根据 subject 的 kind 分发插话/补充：
// bot 与 claude_session 优先走 deps.Runtime.SteerOrSupplement（诚实 disposition），
// Runtime 未注入时回落 adapter 的 Inject / run_inputs 处理。
func (r *Registry) Steer(ctx context.Context, userID, subjectKey, text, mode string) (botcontract.ChatReceipt, error) {
	r.recordUser(userID, subjectKey)
	sub, found := findSubjectInStore(ctx, r.deps.Store, userID, subjectKey)
	kind := botcontract.KindBot
	if found && sub.Kind != "" {
		kind = sub.Kind
	} else if !found {
		sub = botcontract.Subject{Key: subjectKey, Kind: kind, Steer: true, Supplement: true}
	}
	sub.Key = subjectKey

	if kind == botcontract.KindBot || kind == botcontract.KindClaudeSession {
		if r.deps.Runtime != nil {
			return r.deps.Runtime.SteerOrSupplement(ctx, userID, subjectKey, text, mode)
		}
	}

	// agent / workflow 或 Runtime 缺席的回落：优先 adapter 的 userID 感知入口。
	if a, err := r.AdapterFor(kind); err == nil {
		if su, ok := a.(interface {
			steerForUser(context.Context, string, string, string, string) (botcontract.ChatReceipt, error)
		}); ok {
			return su.steerForUser(ctx, userID, subjectKey, text, mode)
		}
	}
	return fallbackSteer(ctx, r.deps, userID, sub, text, mode)
}

// Detail 组装某 subject 的详情（身份、最近 runs、未结事项、最近相关事件与能力表）。
func (r *Registry) Detail(ctx context.Context, userID, subjectKey string) (*botcontract.SubjectDetail, error) {
	r.recordUser(userID, subjectKey)
	sub, ok := findSubjectInStore(ctx, r.deps.Store, userID, subjectKey)
	if !ok {
		// 未落 subjects 表的观测源主体（如外部 ObserveExtra agent）也可从观测结果拼出身份。
		for _, obs := range r.ObserveAll(ctx, userID) {
			if obs.Key == subjectKey {
				sub = subjectFromObservation(obs)
				ok = true
				break
			}
		}
	}
	if !ok {
		return nil, subjectNotFoundError(subjectKey)
	}
	return buildDetail(ctx, r.deps, userID, sub)
}

func subjectFromObservation(obs botcontract.SubjectObservation) botcontract.Subject {
	state := botcontract.SubjectIdle
	if obs.Busy {
		state = botcontract.SubjectRunning
	}
	return botcontract.Subject{
		Key:        obs.Key,
		Kind:       obs.Kind,
		Species:    obs.Species,
		Name:       obs.Name,
		Role:       obs.Role,
		Host:       obs.Host,
		Color:      obs.Color,
		State:      state,
		Progress:   obs.Progress,
		Steer:      obs.Steer,
		Supplement: obs.Supplement,
		SessionID:  obs.SessionID,
		RunID:      obs.RunID,
	}
}

func subjectNotFoundError(key string) error {
	return fmt.Errorf("%w: subject %q", botcontract.ErrNotFound, key)
}

func (r *Registry) recordUser(userID string, keys ...string) {
	if userID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastUser = userID
	for _, k := range keys {
		if k != "" {
			r.keyUsers[k] = userID
		}
	}
}

func (r *Registry) resolveUserID(subjectKey string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if u := r.keyUsers[subjectKey]; u != "" {
		return u
	}
	return r.lastUser
}

// localID 生成内部回执/run_input 主键。
func localID(prefix string) string {
	return botinbox.NewID(prefix)
}
