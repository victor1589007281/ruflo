package remotecontrol

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/termreason"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
	"github.com/anthropic/claude-go/pkg/types"
)

// turn_config.go — TurnController 的配置热更、Owner 绑定、Handoff 与 Spec 写入辅助。
// 不变量：凡修改持久化状态一律先 deps.Store.Update 成功，再 deps.Bus.Publish；
// Store.Update 闭包内只改 s（纯内存），绝不调用 Store/Bus/Broker/Host 等外部接口。

func normalizeRCAllowedTools(in []string) []string {
	// 保持非 nil：显式空数组表示「清空白名单（回落 profile 全量工具）」，与 nil「不覆盖」区分。
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func cloneRCAllowedTools(in *[]string) *[]string {
	if in == nil {
		return nil
	}
	cp := normalizeRCAllowedTools(*in)
	return &cp
}

func rcAllowedToolsEqual(a, b *[]string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if len(*a) != len(*b) {
		return false
	}
	for i := range *a {
		if (*a)[i] != (*b)[i] {
			return false
		}
	}
	return true
}

func turnNormalizeConfig(cfg SessionConfig) SessionConfig {
	if cfg.RunnerMode == "" {
		cfg.RunnerMode = RunnerModeInProcess
	}
	if cfg.Executor == "" {
		cfg.Executor = ExecutorNative
	}
	if cfg.PermMode == "" {
		cfg.PermMode = "default"
	}
	cfg.ToolProfile = strings.TrimSpace(cfg.ToolProfile)
	cfg.AgentName = strings.TrimSpace(cfg.AgentName)
	if cfg.AllowedTools != nil {
		cfg.AllowedTools = cloneRCAllowedTools(cfg.AllowedTools)
	}
	return cfg
}

// applyRCToolConfigToSpec 把会话配置里的工具字段镜像到持久化 Spec。
// cfg 的零值/缺省字段不覆盖 Spec 已有值，避免仅改 model 时抹掉独立迁移的
// toolProfile/允许工具。显式非 nil 空切片表示清空白名单（Spec.AllowedTools=nil，
// 回落 ToolProfile 的全量工具），绝不把 sessionapi 的 &[]=禁用全部工具语义暴露给
// RC 配置，避免 webapp 传空数组清白名单时把会话工具全部禁掉。
func applyRCToolConfigToSpec(sp *sessionapi.Spec, cfg SessionConfig) bool {
	changed := false
	if tp := strings.TrimSpace(cfg.ToolProfile); tp != "" && builtin.ValidToolProfile(builtin.ToolProfile(tp)) {
		if sp.ToolProfile != tp {
			sp.ToolProfile = tp
			changed = true
		}
	}
	if cfg.AllowedTools != nil {
		norm := normalizeRCAllowedTools(*cfg.AllowedTools)
		var target *[]string
		if len(norm) > 0 {
			target = &norm
		}
		if !rcAllowedToolsEqual(sp.AllowedTools, target) {
			sp.AllowedTools = target
			changed = true
		}
	}
	if an := strings.TrimSpace(cfg.AgentName); an != "" {
		if sp.AgentName != an {
			sp.AgentName = an
			changed = true
		}
	}
	return changed
}

func rcToolConfigChanged(prev, next SessionConfig) bool {
	return strings.TrimSpace(prev.ToolProfile) != strings.TrimSpace(next.ToolProfile) ||
		!rcAllowedToolsEqual(cloneRCAllowedTools(prev.AllowedTools), cloneRCAllowedTools(next.AllowedTools)) ||
		strings.TrimSpace(prev.AgentName) != strings.TrimSpace(next.AgentName)
}

func turnValidateConfig(cfg SessionConfig) error {
	if cfg.RunnerMode != RunnerModeInProcess && cfg.RunnerMode != RunnerModeDetached {
		return fmt.Errorf("%w: invalid runnerMode %q", ErrInvalidInput, cfg.RunnerMode)
	}
	if cfg.Executor != ExecutorNative && cfg.Executor != ExecutorClaudeCLI {
		return fmt.Errorf("%w: invalid executor %q", ErrInvalidInput, cfg.Executor)
	}
	if !types.ValidPermissionMode(types.PermissionMode(cfg.PermMode)) {
		return fmt.Errorf("%w: invalid permMode %q", ErrInvalidInput, cfg.PermMode)
	}
	if tp := strings.TrimSpace(cfg.ToolProfile); tp != "" && !builtin.ValidToolProfile(builtin.ToolProfile(tp)) {
		return fmt.Errorf("%w: invalid toolProfile %q", ErrInvalidInput, cfg.ToolProfile)
	}
	if cfg.MaxTurns < 0 {
		return fmt.Errorf("%w: maxTurns must be >= 0", ErrInvalidInput)
	}
	if cfg.MaxTokens < 0 {
		return fmt.Errorf("%w: maxTokens must be >= 0", ErrInvalidInput)
	}
	if cfg.Budget != nil {
		if err := budget.Validate(cfg.Budget); err != nil {
			return fmt.Errorf("%w: invalid budget: %v", ErrInvalidInput, err)
		}
	}
	return nil
}

// turnApplyPatch 把 patch 非空字段合并到 base；返回合并结果与是否有有效变更。
func turnApplyPatch(base SessionConfig, patch ConfigPatch) (SessionConfig, bool) {
	out := turnNormalizeConfig(base)
	changed := false
	if patch.Model != nil && *patch.Model != out.Model {
		out.Model = *patch.Model
		changed = true
	}
	if patch.PermMode != nil {
		pm := strings.TrimSpace(*patch.PermMode)
		if pm != out.PermMode {
			out.PermMode = pm
			changed = true
		}
	}
	if patch.RunnerMode != nil && *patch.RunnerMode != out.RunnerMode {
		out.RunnerMode = *patch.RunnerMode
		changed = true
	}
	if patch.Executor != nil && *patch.Executor != out.Executor {
		out.Executor = *patch.Executor
		changed = true
	}
	if patch.Cwd != nil {
		cwd := strings.TrimSpace(*patch.Cwd)
		if cwd != out.Cwd {
			out.Cwd = cwd
			changed = true
		}
	}
	if patch.SubagentApproval != nil {
		v := *patch.SubagentApproval
		if out.SubagentApproval == nil {
			// 默认值就是 true：显式 false 才算变更；true 归一成 nil 保持简洁。
			if !v {
				cp := v
				out.SubagentApproval = &cp
				changed = true
			}
		} else if *out.SubagentApproval != v {
			cp := v
			out.SubagentApproval = &cp
			changed = true
		}
	}
	if patch.AgentInterop != nil && *patch.AgentInterop != out.AgentInterop {
		out.AgentInterop = *patch.AgentInterop
		changed = true
	}
	if patch.ToolProfile != nil {
		tp := strings.TrimSpace(*patch.ToolProfile)
		if tp != out.ToolProfile {
			out.ToolProfile = tp
			changed = true
		}
	}
	if patch.AllowedTools != nil {
		norm := normalizeRCAllowedTools(*patch.AllowedTools)
		if !rcAllowedToolsEqual(out.AllowedTools, &norm) {
			out.AllowedTools = &norm
			changed = true
		}
	}
	if patch.AgentName != nil {
		an := strings.TrimSpace(*patch.AgentName)
		if an != out.AgentName {
			out.AgentName = an
			changed = true
		}
	}
	if patch.MaxTurns != nil {
		v := *patch.MaxTurns
		if v < 0 {
			v = 0
		}
		proj := v
		if budget.Enabled() && v > budget.MaxMaxTurns {
			// 旧平铺越界正整数在契约开启时归一为 unlimited，平铺投影落 0。
			proj = 0
		}
		if proj != out.MaxTurns {
			out.MaxTurns = proj
			changed = true
		}
	}
	if patch.MaxTokens != nil {
		v := *patch.MaxTokens
		if v < 0 {
			v = 0
		}
		proj := v
		if budget.Enabled() && v > budget.MaxMaxTokens {
			proj = 0
		}
		if proj != out.MaxTokens {
			out.MaxTokens = proj
			changed = true
		}
	}
	// BUDGET_CONTRACT_V1 开启时支持三态预算契约：更新会话默认 Budget，并同步平铺 legacy 投影。
	// 单独传平铺 maxTurns/maxTokens 时也同步回 Budget.Bound（>0→bounded，0→inherit 清值语义）；
	// 旧平铺越界正整数（如 maxTurns=1000000）归一为 unlimited。显式 patch.Budget 与冲突平铺字段
	// 已由 turnValidatePatch 拒绝，因此这里可视为字段投影（无冲突）。
	if budget.Enabled() {
		if patch.Budget != nil {
			if norm, err := budget.NormalizeAndValidate(patch.Budget); err == nil {
				frozen := norm.FreezeEffective()
				if !reflect.DeepEqual(out.Budget, frozen) {
					out.Budget = frozen
					changed = true
				}
				// 结构化 patch.Budget 是平铺上限的唯一权威投影：inherit/unlimited 都必须把旧平铺落 0，
				// 否则 resolveTurnBudget 的 sessLegacy 层仍会用残留平铺值压过 inherit。
				if patch.MaxTurns == nil {
					v := 0
					if norm.MaxTurns.Mode == budget.ModeBounded {
						v = norm.LegacyMaxTurns()
					}
					if v != out.MaxTurns {
						out.MaxTurns = v
						changed = true
					}
				}
				if patch.MaxTokens == nil {
					v := 0
					if norm.MaxTokens.Mode == budget.ModeBounded {
						v = norm.LegacyMaxTokens()
					}
					if v != out.MaxTokens {
						out.MaxTokens = v
						changed = true
					}
				}
			}
		} else {
			needBudget := patch.MaxTurns != nil || patch.MaxTokens != nil
			if out.Budget != nil || needBudget {
				updated := budget.SanitizeLegacyContract(out.Budget)
				if updated == nil {
					// 旧会话 Config 只有平铺上限（无 Budget）时，修改平铺字段需建立契约以承载
					// unlimited 等三态语义；普通低值平铺仍投影到 legacy 字段与 Budget 保持同步。
					updated = budget.New(budget.SourceSessionConfig)
				}
				beforeBudget := out.Budget
				if updated.MaxTurns.Mode == budget.ModeInherit && out.MaxTurns > 0 {
					updated.MaxTurns = budget.FromLegacyIntCompat(out.MaxTurns, "maxTurns")
				}
				if updated.MaxTokens.Mode == budget.ModeInherit && out.MaxTokens > 0 {
					updated.MaxTokens = budget.FromLegacyIntCompat(out.MaxTokens, "maxTokens")
				}
				if patch.MaxTurns != nil {
					v := *patch.MaxTurns
					if v < 0 {
						v = 0
					}
					nb := budget.FromLegacyIntCompat(v, "maxTurns")
					if !reflect.DeepEqual(updated.MaxTurns, nb) {
						updated.MaxTurns = nb
					}
				}
				if patch.MaxTokens != nil {
					v := *patch.MaxTokens
					if v < 0 {
						v = 0
					}
					nb := budget.FromLegacyIntCompat(v, "maxTokens")
					if !reflect.DeepEqual(updated.MaxTokens, nb) {
						updated.MaxTokens = nb
					}
				}
				frozen := updated.FreezeEffective()
				if !reflect.DeepEqual(beforeBudget, frozen) {
					out.Budget = frozen
					changed = true
				}
				// 归一后同步平铺投影（overcap → 0，bounded → value，inherit/unlimited → 0）。
				if proj := frozen.LegacyMaxTurns(); proj != out.MaxTurns {
					out.MaxTurns = proj
					changed = true
				}
				if proj := frozen.LegacyMaxTokens(); proj != out.MaxTokens {
					out.MaxTokens = proj
					changed = true
				}
			}
		}
	}
	if patch.AutoPlan != nil {
		v := *patch.AutoPlan
		if out.AutoPlan == nil || *out.AutoPlan != v {
			cp := v
			out.AutoPlan = &cp
			changed = true
		}
	}
	if patch.ClearAllowRules {
		changed = true
	}
	return out, changed
}

func turnValidatePatch(patch ConfigPatch) error {
	if patch.RunnerMode != nil {
		rm := *patch.RunnerMode
		if rm != RunnerModeInProcess && rm != RunnerModeDetached {
			return fmt.Errorf("%w: invalid runnerMode %q", ErrInvalidInput, rm)
		}
	}
	if patch.Executor != nil {
		ex := *patch.Executor
		if ex != ExecutorNative && ex != ExecutorClaudeCLI {
			return fmt.Errorf("%w: invalid executor %q", ErrInvalidInput, ex)
		}
	}
	if patch.PermMode != nil {
		pm := *patch.PermMode
		if len(pm) == 0 || len(pm) > 64 || strings.TrimSpace(pm) != pm || !types.ValidPermissionMode(types.PermissionMode(pm)) {
			return fmt.Errorf("%w: invalid permMode %q", ErrInvalidInput, pm)
		}
	}
	if patch.ToolProfile != nil {
		tp := strings.TrimSpace(*patch.ToolProfile)
		if tp != "" && !builtin.ValidToolProfile(builtin.ToolProfile(tp)) {
			return fmt.Errorf("%w: invalid toolProfile %q", ErrInvalidInput, *patch.ToolProfile)
		}
	}
	if patch.AgentName != nil && len(strings.TrimSpace(*patch.AgentName)) > 128 {
		return fmt.Errorf("%w: agentName too long", ErrInvalidInput)
	}
	if patch.Cwd != nil {
		cwd := *patch.Cwd
		if cwd == "" || len(cwd) > 4096 || strings.TrimSpace(cwd) != cwd || !filepath.IsAbs(cwd) {
			return fmt.Errorf("%w: invalid cwd %q", ErrInvalidInput, cwd)
		}
		st, err := os.Stat(cwd)
		if err != nil || !st.IsDir() {
			return fmt.Errorf("%w: cwd is not an existing directory: %s", ErrInvalidInput, cwd)
		}
	}
	if patch.MaxTurns != nil && *patch.MaxTurns < 0 {
		return fmt.Errorf("%w: maxTurns must be >= 0 (0 = inherit/clear override)", ErrInvalidInput)
	}
	if patch.MaxTokens != nil && *patch.MaxTokens < 0 {
		return fmt.Errorf("%w: maxTokens must be >= 0 (0 = inherit/clear override)", ErrInvalidInput)
	}
	if patch.Budget != nil {
		if err := budget.Validate(patch.Budget); err != nil {
			return fmt.Errorf("%w: invalid budget: %v", ErrInvalidInput, err)
		}
		if patch.MaxTurns != nil {
			mb := patch.Budget.MaxTurns
			switch mb.Mode {
			case budget.ModeBounded:
				if mb.Value != nil && *patch.MaxTurns != *mb.Value {
					return fmt.Errorf("%w: conflicting maxTurns=%d with budget.maxTurns.value=%d", ErrInvalidInput, *patch.MaxTurns, *mb.Value)
				}
			case budget.ModeUnlimited:
				if *patch.MaxTurns != 0 {
					return fmt.Errorf("%w: conflicting maxTurns=%d with budget.maxTurns unlimited", ErrInvalidInput, *patch.MaxTurns)
				}
			}
		}
		if patch.MaxTokens != nil {
			mb := patch.Budget.MaxTokens
			switch mb.Mode {
			case budget.ModeBounded:
				if mb.Value != nil && *patch.MaxTokens != *mb.Value {
					return fmt.Errorf("%w: conflicting maxTokens=%d with budget.maxTokens.value=%d", ErrInvalidInput, *patch.MaxTokens, *mb.Value)
				}
			case budget.ModeUnlimited:
				if *patch.MaxTokens != 0 {
					return fmt.Errorf("%w: conflicting maxTokens=%d with budget.maxTokens unlimited", ErrInvalidInput, *patch.MaxTokens)
				}
			}
		}
	}
	return nil
}

func (t *TurnController) UpdateConfig(ctx context.Context, patch ConfigPatch) (*ConfigResult, error) {
	if err := turnValidatePatch(patch); err != nil {
		return nil, err
	}
	if t.isDisposed() {
		return nil, fmt.Errorf("%w: turn controller disposed", ErrConflict)
	}

	curState := t.Snapshot()
	curCfg := turnNormalizeConfig(curState.Config)
	base := curCfg
	if curState.PendingConfig != nil {
		base = turnNormalizeConfig(*curState.PendingConfig)
	}
	_, changed := turnApplyPatch(base, patch)

	busyNow := t.isTurnRunning()
	modeOrExecChange := (patch.RunnerMode != nil && *patch.RunnerMode != curCfg.RunnerMode) ||
		(patch.Executor != nil && *patch.Executor != curCfg.Executor) ||
		(patch.Cwd != nil && strings.TrimSpace(*patch.Cwd) != curCfg.Cwd)
	// 仅改 model 时也必须重建 runner：cliSession 的 --model 与 settings 环境变量在进程启动参数里固定，
	// 只更新 t.Config 不会改到在跑的 claude 进程（忙时由回合边界 PendingConfig 路径负责重建）。
	modelChange := patch.Model != nil && *patch.Model != curCfg.Model
	toolChange := (patch.ToolProfile != nil && strings.TrimSpace(*patch.ToolProfile) != curCfg.ToolProfile) ||
		(patch.AgentName != nil && strings.TrimSpace(*patch.AgentName) != curCfg.AgentName) ||
		(patch.AllowedTools != nil && !rcAllowedToolsEqual(curCfg.AllowedTools, cloneRCAllowedTools(patch.AllowedTools)))

	if busyNow && modeOrExecChange {
		return nil, fmt.Errorf("%w: runnerMode/executor can only be changed while idle", ErrConflict)
	}

	var persisted *PersistedState
	appliedNow := false
	var uerr error

	persisted, uerr = t.deps.Store.Update(func(s *PersistedState) {
		s.Config = turnNormalizeConfig(s.Config)
		isBusyNow := busyNow
		modeOrExec := (patch.RunnerMode != nil && *patch.RunnerMode != s.Config.RunnerMode) ||
			(patch.Executor != nil && *patch.Executor != s.Config.Executor) ||
			(patch.Cwd != nil && strings.TrimSpace(*patch.Cwd) != s.Config.Cwd)
		if isBusyNow && modeOrExec {
			uerr = fmt.Errorf("%w: runnerMode/executor can only be changed while idle", ErrConflict)
			return
		}
		if isBusyNow {
			b := s.Config
			if s.PendingConfig != nil {
				b = turnNormalizeConfig(*s.PendingConfig)
			}
			next, _ := turnApplyPatch(b, patch)
			s.PendingConfig = &next
			if patch.ClearAllowRules {
				s.AllowRules = []AllowRule{}
			}
			return
		}
		// 空闲：立即应用（同时清掉残留的 PendingConfig）。
		next, _ := turnApplyPatch(s.Config, patch)
		s.Config = next
		s.PendingConfig = nil
		if patch.ClearAllowRules {
			s.AllowRules = []AllowRule{}
		}
		appliedNow = true
	})
	if uerr != nil {
		return nil, uerr
	}
	if persisted == nil {
		persisted = t.Snapshot()
	}

	if patch.ClearAllowRules {
		t.syncAllowRules()
	}

	if !appliedNow {
		return &ConfigResult{
			Applied: false,
			Pending: true,
			Config:  turnNormalizeConfig(*persisted.PendingConfig),
		}, nil
	}

	t.applyRuntimeConfig(ctx, persisted.Config, modeOrExecChange || modelChange)
	if changed || modelChange || modeOrExecChange || toolChange {
		t.syncSpecConfig(persisted.Config)
	}
	if changed || patch.ClearAllowRules {
		t.publish(MsgConfigApplied, map[string]any{
			"config":       persisted.Config,
			"permMode":     persisted.Config.PermMode,
			"model":        persisted.Config.Model,
			"runnerMode":   persisted.Config.RunnerMode,
			"executor":     persisted.Config.Executor,
			"toolProfile":  persisted.Config.ToolProfile,
			"allowedTools": persisted.Config.AllowedTools,
			"agentName":    persisted.Config.AgentName,
		})
	}
	return &ConfigResult{Applied: true, Pending: false, Config: persisted.Config}, nil
}

// applyRuntimeConfig 将已持久化的配置应用到运行期执行器与 Broker。
func (t *TurnController) applyRuntimeConfig(ctx context.Context, cfg SessionConfig, rebuildRunner bool) {
	cfg = turnNormalizeConfig(cfg)
	if rebuildRunner {
		t.runnerMu.Lock()
		old := t.runner
		t.runner = nil
		t.runnerStarted = false
		t.runnerMu.Unlock()
		if old != nil {
			_ = old.Dispose(ctx, false)
		}
		if _, err := t.ensureRunner(ctx); err != nil {
			t.logf("remotecontrol: rebuild runner after config change failed: %v", err)
		}
	}
	t.mu.Lock()
	r := t.runner
	t.mu.Unlock()
	if r != nil {
		_ = r.SetPermissionMode(cfg.PermMode)
		if b, ok := r.(interface{ SetBudgetLimits(int, int) }); ok {
			b.SetBudgetLimits(cfg.MaxTurns, cfg.MaxTokens)
		}
		if budget.Enabled() {
			// flag 开启时必须无条件下发（含 nil 清除）：否则清除会话预算后旧结构化契约仍留在 runner 上。
			if bc, ok := r.(BudgetContractSetter); ok {
				bc.SetBudgetContract(cfg.Budget)
			}
		}
		if a, ok := r.(interface{ SetAutoPlan(*bool) }); ok {
			a.SetAutoPlan(cfg.AutoPlan)
		}
		if tc, ok := r.(interface {
			SetToolConfig(string, *[]string, string)
		}); ok {
			tc.SetToolConfig(cfg.ToolProfile, cfg.AllowedTools, cfg.AgentName)
		}
	}
	t.syncAllowRules()
}

func (t *TurnController) DismissInterrupt(ctx context.Context) error {
	var clearedTurnID string
	_, err := t.deps.Store.Update(func(s *PersistedState) {
		if s.Interrupted != nil {
			clearedTurnID = s.Interrupted.TurnID
			s.Interrupted = nil
		}
		if s.Phase == PhaseInterrupted {
			s.Phase = PhaseIdle
		}
	})
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.pumpReady = true
	t.mu.Unlock()
	t.publish(MsgInterruptDismissed, map[string]any{
		"turnId": clearedTurnID,
	})
	t.wakePump()
	return nil
}

func (t *TurnController) Resume(ctx context.Context, instruction string) (*PostMessageResult, error) {
	if t.isDisposed() {
		return nil, fmt.Errorf("%w: turn controller disposed", ErrConflict)
	}
	var prevTurnID string
	_, err := t.deps.Store.Update(func(s *PersistedState) {
		if s.Interrupted != nil {
			prevTurnID = s.Interrupted.TurnID
			s.Interrupted = nil
		}
		if s.Phase == PhaseInterrupted {
			s.Phase = PhaseIdle
		}
	})
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.pumpReady = true
	t.mu.Unlock()
	t.syncAllowRules()
	msg := strings.TrimSpace(instruction)
	if msg == "" {
		msg = "继续"
	}
	t.publish(MsgResumed, map[string]any{
		"turnId": prevTurnID,
	})
	t.wakePump()
	return t.PostMessage(ctx, msg, "", nil, nil)
}

func (t *TurnController) Handoff(ctx context.Context, to string, drainOutbox bool) ([]OutboxItem, bool, error) {
	t.handoffMu.Lock()
	defer t.handoffMu.Unlock()

	if to == "" {
		to = TrackLocal
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 与 :w: worker 互斥（A9）：存在非终态 worker 时拒绝跨轨道切换，提示先整合/取消。
	if t.activeWorkersCount() > 0 {
		return nil, false, ErrWorkersActive
	}

	t.mu.Lock()
	t.handingOff = true
	cancel := t.turnCancel
	r := t.runner
	t.mu.Unlock()

	// 1. 停当前回合与执行器（不标 interrupted；kill=false 不杀 detached 外部进程）。
	if cancel != nil {
		cancel(&termreason.Cause{Code: termreason.ParentCancel, Source: "handoff", Detail: "handoff"})
	}
	if r != nil {
		_ = r.Dispose(ctx, false)
	}
	if t.deps.Broker != nil {
		t.deps.Broker.CancelAll("handoff", false)
	}

	// 2. 原子移出 outbox、改 ownerTrack（绝不写 Interrupted，已开始回合不重放）。
	var moved []OutboxItem
	stopped := cancel != nil || r != nil
	_, err := t.deps.Store.Update(func(s *PersistedState) {
		moved = make([]OutboxItem, 0, len(s.Outbox))
		for _, it := range s.Outbox {
			// 仅移交尚未开始的消息；已开跑的回合不因 handoff 在目标侧重放。
			if it.Status == "queued" {
				moved = append(moved, it)
			}
		}
		s.Outbox = []OutboxItem{}
		s.OwnerTrack = to
		s.Busy = false
		s.Turn = nil
		s.StreamingText = ""
		if s.Phase != PhaseInterrupted {
			s.Phase = PhaseIdle
		}
		_ = drainOutbox
	})
	if err != nil {
		return nil, false, err
	}

	// handoff 后本侧不再拥有 claude-go 轨道，释放 worker 外部互斥钩子引用。
	t.releaseWorkerGuard()

	return moved, stopped, nil
}

func (t *TurnController) BindOwner(ownerApp, ownerKey string) (*PersistedState, error) {
	if ownerKey == "" {
		// admin 只读校验：不绑定。
		return t.Snapshot(), nil
	}
	mismatch := false
	_, err := t.deps.Store.Update(func(s *PersistedState) {
		if s.OwnerKey != "" && s.OwnerKey != ownerKey {
			mismatch = true
			return
		}
		s.OwnerKey = ownerKey
		if ownerApp != "" {
			s.OwnerApp = ownerApp
		}
	})
	if err != nil {
		return nil, err
	}
	if mismatch {
		return nil, ErrNotFound
	}
	t.writeSpecOwner(ownerApp, ownerKey)
	return t.Snapshot(), nil
}

// syncSpecConfig mirrors model/cwd from the live SessionConfig into the
// persisted session Spec. The engine reads cwd/model from the Spec when it
// creates a session, so a config-only update otherwise leaves the engine on
// the old values (e.g. saved workflow lookup under .claude/workflows fails).
// Host.Ensure evicts a cached idle engine so the next turn rebuilds with the
// new Spec; skip while a turn is running.
func (t *TurnController) syncSpecConfig(cfg SessionConfig) {
	host := t.sessionHost()
	if host == nil || host.Busy(t.sessionID) {
		return
	}
	existing, err := host.Get(t.sessionID)
	if err != nil && !errors.Is(err, sessionapi.ErrNotFound) {
		t.logf("remotecontrol: get Spec for %s failed: %v", t.sessionID, err)
		return
	}
	sp := sessionapi.Spec{}
	existingFound := err == nil
	if existingFound {
		sp = existing
	} else {
		sp.ID = t.sessionID
		sp.Name = t.sessionID
	}
	if sp.ID == "" {
		sp.ID = t.sessionID
	}
	if sp.Name == "" {
		sp.Name = t.sessionID
	}
	changed := false
	if sp.ModelAlias != cfg.Model {
		sp.ModelAlias = cfg.Model
		changed = true
	}
	if sp.Cwd != cfg.Cwd {
		sp.Cwd = cfg.Cwd
		changed = true
	}
	if sp.ToolProfile == "" {
		sp.ToolProfile = "coding"
		changed = true
	}
	if applyRCToolConfigToSpec(&sp, cfg) {
		changed = true
	}
	if !turnSpecBudgetMatches(sp, cfg) {
		turnApplyConfigBudgetToSpec(&sp, cfg)
		changed = true
	}
	if existingFound && !changed {
		return
	}
	if err := host.Ensure(sp); err != nil {
		t.logf("remotecontrol: sync Spec for %s failed: %v", t.sessionID, err)
	}
}

// turnApplyConfigBudgetToSpec 把会话配置的预算投影到 Spec（BUDGET_CONTRACT_V1 开启时携带结构化契约；
// 关闭时保持旧行为，仅 cfg.MaxTokens>0 写入 MaxRunTokens，绝不改动已有预算字段）。
func turnApplyConfigBudgetToSpec(sp *sessionapi.Spec, cfg SessionConfig) {
	if sp == nil || !budget.Enabled() {
		if sp != nil && cfg.MaxTokens > 0 {
			sp.MaxRunTokens = cfg.MaxTokens
		}
		return
	}
	if cfg.Budget != nil {
		sb := budget.SanitizeLegacyContract(cfg.Budget)
		sp.Budget = sb
		sp.MaxTurns = sb.LegacyMaxTurns()
		sp.MaxTokens = sb.LegacyMaxTokens()
		sp.MaxTurnsUnlimited = sb.MaxTurns.Mode == budget.ModeUnlimited
		if sp.MaxTokens > 0 {
			sp.MaxRunTokens = sp.MaxTokens
		} else {
			sp.MaxRunTokens = 0
		}
		return
	}
	// 显式清除结构化契约后，仅保留旧平铺投影：
	sp.Budget = nil
	mt := budget.FromLegacyIntCompat(cfg.MaxTurns, "maxTurns")
	sp.MaxTurns = 0
	if mt.Mode == budget.ModeBounded && mt.Value != nil {
		sp.MaxTurns = *mt.Value
	}
	sp.MaxTurnsUnlimited = mt.Mode == budget.ModeUnlimited
	mtok := budget.FromLegacyIntCompat(cfg.MaxTokens, "maxTokens")
	sp.MaxTokens = 0
	if mtok.Mode == budget.ModeBounded && mtok.Value != nil {
		sp.MaxTokens = *mtok.Value
	}
	sp.MaxRunTokens = sp.MaxTokens
}

func turnSpecBudgetMatches(sp sessionapi.Spec, cfg SessionConfig) bool {
	if !budget.Enabled() {
		return true
	}
	cp := sp
	turnApplyConfigBudgetToSpec(&cp, cfg)
	return cp.MaxTurns == sp.MaxTurns &&
		cp.MaxTokens == sp.MaxTokens &&
		cp.MaxTurnsUnlimited == sp.MaxTurnsUnlimited &&
		cp.MaxRunTokens == sp.MaxRunTokens &&
		reflect.DeepEqual(cp.Budget, sp.Budget)
}

// ensureSpecForConfig 幂等确保会话 Spec 存在（只在 Spec 不存在时创建）。
// 绝不在这里调用 Host.Ensure：Ensure 会卸载正在服务的内存会话。
func (t *TurnController) ensureSpecForConfig(cfg SessionConfig) {
	host := t.sessionHost()
	if host == nil {
		return
	}
	sp := turnBuildSpec(t.sessionID, cfg, "", "")
	_, err := host.Get(t.sessionID)
	if err == nil {
		// Spec 已存在（或内存会话返回空壳身份）：直接复用，不覆盖、不卸载。
		return
	}
	if !errors.Is(err, sessionapi.ErrNotFound) {
		t.logf("remotecontrol: host.Get(%s) failed: %v", t.sessionID, err)
	}
	if err := turnCreateSpecIfAbsent(host, sp); err != nil {
		t.logf("remotecontrol: create Spec for %s failed: %v", t.sessionID, err)
	}
}

func (t *TurnController) writeSpecOwner(ownerApp, ownerKey string) {
	host := t.sessionHost()
	if host == nil || ownerKey == "" {
		return
	}
	cfg := t.Snapshot().Config
	existing, err := host.Get(t.sessionID)
	if err != nil {
		if errors.Is(err, sessionapi.ErrNotFound) {
			sp := turnBuildSpec(t.sessionID, cfg, ownerApp, ownerKey)
			if cerr := turnCreateSpecIfAbsent(host, sp); cerr != nil {
				t.logf("remotecontrol: create owned Spec for %s failed: %v", t.sessionID, cerr)
			}
		}
		return
	}
	// 已存在 Spec：只有空闲且内存中没有已加载会话时才允许 Ensure 补写 OwnerID/App，
	// 避免 Host.Ensure 卸载活跃会话。
	if existing.OwnerID != "" && existing.OwnerID != ownerKey {
		return
	}
	if existing.OwnerID == ownerKey && (existing.App != "" || ownerApp == "") {
		return
	}
	if host.Busy(t.sessionID) || (t.deps.SM != nil && t.deps.SM.Get(t.sessionID) != nil) {
		return
	}
	next := existing
	next.OwnerID = ownerKey
	if next.App == "" && ownerApp != "" {
		next.App = ownerApp
	}
	if err := host.Ensure(next); err != nil {
		t.logf("remotecontrol: update Spec owner for %s failed: %v", t.sessionID, err)
	}
}

func turnBuildSpec(sid string, cfg SessionConfig, ownerApp, ownerKey string) sessionapi.Spec {
	cfg = turnNormalizeConfig(cfg)
	sp := sessionapi.Spec{
		ID:         sid,
		Name:       sid,
		ModelAlias: cfg.Model,
		Cwd:        cfg.Cwd,
		// RC 会话面向编码/代理任务：钉死 coding 工具档位，避免纯英文或短消息被
		// inferFeishuToolProfile 分到无 Bash 的 chat 档（见 Spec.ToolProfile 注释）。
		ToolProfile: "coding",
		OwnerID:     ownerKey,
		App:         ownerApp,
	}
	applyRCToolConfigToSpec(&sp, cfg)
	if budget.Enabled() && cfg.Budget != nil {
		sb := budget.SanitizeLegacyContract(cfg.Budget)
		sp.Budget = sb
		sp.MaxTurns = sb.LegacyMaxTurns()
		sp.MaxTokens = sb.LegacyMaxTokens()
		sp.MaxTurnsUnlimited = sb.MaxTurns.Mode == budget.ModeUnlimited
		if sp.MaxTokens > 0 {
			sp.MaxRunTokens = sp.MaxTokens
		}
	} else if cfg.MaxTokens > 0 {
		// 仅非零时写入：零值不改变既有 SpecHash，避免未配置预算的会话发生无意义漂移。
		sp.MaxRunTokens = cfg.MaxTokens
	}
	return sp
}

func turnCreateSpecIfAbsent(host sessionapi.Host, sp sessionapi.Spec) error {
	hash := sessionapi.SpecHash(sp)
	var err error
	if cr, ok := host.(sessionapi.CreateIfAbsentResultHost); ok {
		_, err = cr.CreateIfAbsentWithResult(sp, hash)
	} else {
		err = host.CreateIfAbsent(sp, hash)
	}
	if errors.Is(err, sessionapi.ErrTemplateMismatch) {
		// 已有不同配置 Spec 时 CAS 拒绝覆盖是预期保护：复用现有 Spec，不当成失败。
		return nil
	}
	return err
}

func (t *TurnController) sessionHost() sessionapi.Host {
	if t.deps.Host != nil {
		return t.deps.Host
	}
	if t.deps.SM != nil {
		return t.deps.SM.SessionHost()
	}
	return nil
}

func (t *TurnController) syncAllowRules() {
	if t.deps.Broker == nil {
		return
	}
	st, err := t.deps.Store.Load()
	if err != nil || st == nil {
		return
	}
	t.deps.Broker.SyncAllowRules(st.AllowRules)
}

func turnMergeAllowRules(existing []AllowRule, add []AllowRule, now time.Time) []AllowRule {
	out := append([]AllowRule(nil), existing...)
	for _, rule := range add {
		if strings.TrimSpace(rule.ToolName) == "" {
			continue
		}
		dup := false
		for _, cur := range out {
			if cur.ToolName == rule.ToolName && cur.Pattern == rule.Pattern && cur.Prefix == rule.Prefix {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		if rule.CreatedAt.IsZero() {
			rule.CreatedAt = now
		}
		out = append(out, rule)
	}
	if out == nil {
		out = []AllowRule{}
	}
	return out
}
