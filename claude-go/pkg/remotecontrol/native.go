package remotecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/engine"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/termreason"
	"github.com/anthropic/claude-go/pkg/types"
)

// internal_hook 位于 pkg/engine 内部不可直接 import；这里通过 linkname 拿到公开构造函数
// （返回单个指针，与 unsafe.Pointer 返回 ABI 一致），再用反射写回公开的 Engine.RunBudget 字段。
//
//go:linkname nativeNewRunBudgetGate github.com/anthropic/claude-go/pkg/engine/internal_hook.NewRunBudgetGate
func nativeNewRunBudgetGate(limit int) unsafe.Pointer

type runBudgetProbe interface {
	Spent() int
	Exhausted() bool
	Limit() int
}

func installNativeRunBudget(eng *engine.QueryEngine, limit int) (restore func(), probe runBudgetProbe) {
	if eng == nil || limit <= 0 {
		return func() {}, nil
	}
	f, ok := nativeRunBudgetField(eng)
	if !ok {
		return func() {}, nil
	}
	old := reflect.New(f.Type()).Elem()
	old.Set(f)
	ptr := nativeNewRunBudgetGate(limit)
	fresh := reflect.NewAt(f.Type().Elem(), ptr)
	f.Set(fresh)
	p, _ := fresh.Interface().(runBudgetProbe)
	return func() { f.Set(old) }, p
}

// clearNativeRunBudget 显式清空引擎上的 run 级 token 闸门（BUDGET_CONTRACT_V1 开启且本回合
// maxTokens=unlimited 时必须做：仅“不安装新闸门”会让上一回合遗留的 RunBudget 继续生效），
// 回合结束时由 restore 还原旧值。
func clearNativeRunBudget(eng *engine.QueryEngine) (restore func(), cleared bool) {
	if eng == nil {
		return func() {}, false
	}
	f, ok := nativeRunBudgetField(eng)
	if !ok {
		return func() {}, false
	}
	old := reflect.New(f.Type()).Elem()
	old.Set(f)
	if old.IsNil() {
		return func() {}, false
	}
	f.Set(reflect.Zero(f.Type()))
	return func() { f.Set(old) }, true
}

func nativeRunBudgetField(eng *engine.QueryEngine) (reflect.Value, bool) {
	if eng == nil || reflect.ValueOf(eng).Kind() != reflect.Ptr || reflect.ValueOf(eng).IsNil() {
		return reflect.Value{}, false
	}
	f := reflect.ValueOf(eng).Elem().FieldByName("RunBudget")
	if !f.IsValid() || !f.CanSet() || !f.CanInterface() {
		return reflect.Value{}, false
	}
	return f, true
}

// replaceNativeRunBudget 按本回合生效 maxTokens 预算处理引擎上的 run 级 token 闸门：
//   - limit > 0：安装新的 RunBudgetGate（替换任何旧闸门，回合结束还原）；
//   - enforceUnlimited=true 且 limit <= 0：显式清空旧闸门（unlimited/inherit 不得继承旧上限）；
//   - 其他：不触碰引擎闸门（flag 关闭时保持 legacy Config.MaxRunTokens/env 行为）。
func replaceNativeRunBudget(eng *engine.QueryEngine, limit int, enforceUnlimited bool) (restore func(), probe runBudgetProbe) {
	if limit > 0 {
		return installNativeRunBudget(eng, limit)
	}
	if enforceUnlimited {
		restoreClear, _ := clearNativeRunBudget(eng)
		return restoreClear, nil
	}
	return func() {}, nil
}

// native.go — 进程内 NativeRunner（Executor="native", RunnerMode="inprocess"）。
//
// 帧分工契约（contract.go Runner 注释）：
//   - NativeRunner 只产出流式过程帧（text_delta / thinking_delta / tool_start /
//     tool_done 等）写入 deps.Emit，并返回 TurnRunResult{Reply, NumTurns, Status, ErrText}；
//   - turn_start / assistant_message / turn_done 一律由 TurnController 发，这里绝不发。
//
// 返回值约定：业务终态（completed / failed / cancelled）用 res.Status 表达，Go error
// 仅用于无法启动的基础设施异常或参数/生命周期错误（例如 runner 已 disposed、SessionManager
// 缺失）。唯一例外是 feishu.ErrSessionBusy：原样返回 error，供 TurnController 退避重试
// （此时 ReserveAndRunStream 尚未触发 reserve hook，未发任何 turn_start / 过程帧）。

const nativeToolContentCap = 64 * 1024 // 单条 tool_done content 上限（64KB，防爆）

// nativeStreamer 是 NativeRunner 对会话流式执行器的窄依赖（默认指向 *feishu.SessionManager）。
type nativeStreamer interface {
	ReserveAndRunStream(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (reply string, runID string, err error)
}

// NativeRunner 实现 Runner。
type NativeRunner struct {
	deps RunnerDeps

	mu           sync.Mutex
	cfg          SessionConfig
	cancel       context.CancelCauseFunc
	cancelReason string // 本地 Interrupt / Dispose(kill=true) 触发取消时记录的原因码（r.mu 保护）
	started      bool
	disposed     bool
	streamer     nativeStreamer
}

var _ Runner = (*NativeRunner)(nil)

func init() {
	RegisterRunnerFactory("native-inprocess", NewNativeRunner)
}

// NewNativeRunner 构造进程内 NativeRunner。
func NewNativeRunner(deps RunnerDeps, cfg SessionConfig) (Runner, error) {
	cfg = nativeNormalizeConfig(cfg)
	var st nativeStreamer
	if deps.SM != nil {
		st = deps.SM
	}
	return newNativeRunnerWithStreamer(deps, cfg, st), nil
}

func newNativeRunnerWithStreamer(deps RunnerDeps, cfg SessionConfig, st nativeStreamer) *NativeRunner {
	cfg = nativeNormalizeConfig(cfg)
	return &NativeRunner{
		deps:     deps,
		cfg:      cfg,
		streamer: st,
	}
}

func nativeNormalizeConfig(cfg SessionConfig) SessionConfig {
	return turnNormalizeConfig(cfg)
}

// Start 标记执行器已启动（进程内模式无需拉子进程，也绝不调 Host.Ensure 卸载活会话）。
func (r *NativeRunner) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.disposed {
		return errors.New("remotecontrol: native runner already disposed")
	}
	r.started = true
	return nil
}

// RunTurn 在会话内执行一个 outbox 回合，把引擎 StreamEvent 映射成 canonical 过程帧。
func (r *NativeRunner) RunTurn(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	if r.disposed {
		r.mu.Unlock()
		return TurnRunResult{}, errors.New("remotecontrol: native runner disposed")
	}
	if r.streamer == nil {
		r.mu.Unlock()
		return TurnRunResult{}, errors.New("remotecontrol: native SessionManager is nil")
	}
	// 用 WithCancelCause 保留取消原因链：本地 Interrupt 传 nativeRunCancelCause，
	// 父 ctx 超时/取消则由 context.Cause(runCtx) 透传 context.DeadlineExceeded / context.Canceled。
	// runCtx 自身不另起墙钟定时器，回合墙钟超时由父 ctx 的 deadline（如调度 timeoutSec）传导；
	// 当本回合 BudgetContract 显式携带 wallTimeoutSec 时，在其下再包一层 budgetCtx（WithTimeoutCause）。
	runCtx, cancelRun := context.WithCancelCause(ctx)
	r.cancel = cancelRun
	r.cancelReason = ""
	r.mu.Unlock()

	defer func() {
		cancelRun(context.Canceled)
		r.mu.Lock()
		if r.cancel != nil {
			r.cancel = nil
		}
		r.cancelReason = ""
		r.mu.Unlock()
	}()

	r.mu.Lock()
	cfg := r.cfg
	r.mu.Unlock()

	// 本回合预算合并（BUDGET_CONTRACT_V1 关闭时返回 nil，后续全部走 legacy 分支）。
	turnBudget, berr := resolveTurnBudget(item.Budget, cfg)
	if berr != nil {
		return TurnRunResult{Status: "failed", NumTurns: 1, ErrText: berr.Error()}, nil
	}
	eb := item.ExplicitBudget
	if err := validateExplicitTurnBudget(eb); err != nil {
		return TurnRunResult{Status: "failed", NumTurns: 1, ErrText: err.Error()}, nil
	}

	// 1. RunOverrides：在已有覆盖基础上填 Interactor / Confirmation / 子代理审批 / 模型覆盖。
	ov, _ := engine.RunOverridesFromContext(runCtx)
	if r.deps.Broker != nil {
		ov.Interactor = r.deps.Broker
		if pc := r.deps.Broker.PreAuthChecker(); pc != nil {
			ov.Confirmation = pc
		}
	}
	ov.AllowSubagentInteractor = cfg.SubagentApprovalOn()
	runMaxTokens := cfg.MaxTokens
	if budget.Enabled() && turnBudget != nil {
		runTokens := applyBudgetRunOverrides(&ov, turnBudget)
		if turnBudget.MaxTokens.Mode == budget.ModeBounded && turnBudget.MaxTokens.Value != nil {
			runMaxTokens = runTokens
		} else if turnBudget.MaxTokens.Mode == budget.ModeUnlimited {
			runMaxTokens = 0
		}
	} else if cfg.MaxTurns > 0 {
		ov.MaxTurns = cfg.MaxTurns
	}
	// 单回合显式覆盖（ExplicitBudget）最后应用，独立于 BUDGET_CONTRACT_V1：不污染会话 cfg，也不影响下一回合。
	applyExplicitTurnBudgetRunOverrides(&ov, eb)
	if cfg.Model != "" {
		ov.Model = cfg.Model
	}
	permMode := cfg.PermMode
	if permMode == "" {
		permMode = string(types.PermissionModeDefault)
	}
	if types.ValidPermissionMode(types.PermissionMode(permMode)) {
		pm := types.PermissionMode(permMode)
		ov.PermModeOverride = &pm
	}
	runCtx = engine.WithRunOverrides(runCtx, ov)
	if cfg.AutoPlan != nil && !*cfg.AutoPlan {
		runCtx = engine.WithAutoPlanDisabled(runCtx)
	}
	if item.Source == "goal" {
		runCtx = engine.WithAutoPlanDisabled(runCtx)
		runCtx = engine.WithGoalContinuationDisabled(runCtx)
	}

	// 预算墙钟：基于本回合生效预算 wallTimeoutSec 包 WithTimeoutCause（Kind=turn_timeout）。
	budgetCtx := runCtx
	cancelBudgetTimeout := func() {}
	if dur, tc := nativeTurnWallTimeout(turnBudget, eb); dur > 0 {
		budgetCtx, cancelBudgetTimeout = context.WithTimeoutCause(runCtx, dur, tc)
	}
	defer cancelBudgetTimeout()

	// run 级累计 token 预算：在底层引擎上挂一个独立的 RunBudgetGate（本轮结束后还原），
	// 引擎在轮次边界耗尽时以 budget_exhausted 终态停止，绝不伪造 completed。
	var budgetProbe runBudgetProbe
	restoreBudget := func() {}
	if limit, clear, apply := nativeExplicitTokenGate(eb); apply {
		if r.deps.SM != nil {
			if sess := r.deps.SM.Get(r.deps.SessionID); sess != nil && sess.Engine != nil {
				restoreBudget, budgetProbe = replaceNativeRunBudget(sess.Engine, limit, clear)
				if clear {
					runMaxTokens = 0
				} else {
					runMaxTokens = limit
				}
			}
		}
	} else if budget.Enabled() && turnBudget != nil && r.deps.SM != nil {
		if sess := r.deps.SM.Get(r.deps.SessionID); sess != nil && sess.Engine != nil {
			restoreBudget, budgetProbe = replaceNativeRunBudget(sess.Engine, runMaxTokens, true)
		}
	} else if runMaxTokens > 0 && r.deps.SM != nil {
		if sess := r.deps.SM.Get(r.deps.SessionID); sess != nil && sess.Engine != nil {
			restoreBudget, budgetProbe = installNativeRunBudget(sess.Engine, runMaxTokens)
		}
	}
	defer restoreBudget()
	// 本回合预算/墙钟/token 闸门已由 native runner 应用完毕，标记 ctx 避免
	// ReserveAndRunStream 内层直接会话入口重复解析或覆盖覆盖项。
	if eb != nil || (budget.Enabled() && turnBudget != nil) {
		budgetCtx = feishu.MarkTurnBudgetApplied(budgetCtx)
	}

	// 2. 组装多模态附加块与提示词。SubmitStreamBlocks 会在 extraBlocks 之后自动追加
	// userContent 文本块，因此这里 extraBlocks 只放图片等媒体块，文本类附件合并进 text，
	// 避免同一段文本在 user message 里重复出现两次。
	blocks, promptText := nativeBuildPromptBlocks(item)

	// 3. 过程事件映射（与 canonical golden 字段对齐）。
	emitFn := func(ev types.StreamEvent) {
		switch ev.Kind {
		case types.StreamEventDelta:
			if ev.DeltaText == "" {
				return
			}
			msgType := MsgTextDelta
			if ev.IsThinking {
				msgType = MsgThinkingDelta
			}
			r.emit(msgType, map[string]any{
				"turnId": item.TurnID,
				"text":   ev.DeltaText,
			})
		case types.StreamEventToolStart:
			fields := map[string]any{
				"turnId":    item.TurnID,
				"toolUseId": ev.ToolUseID,
				"name":      ev.ToolName,
			}
			if raw := strings.TrimSpace(ev.ToolInput); raw != "" {
				var parsed any
				if json.Unmarshal([]byte(raw), &parsed) == nil {
					fields["input"] = parsed
				} else {
					// ToolInput 摘要超 200B 时会被引擎截断成非合法 JSON，此时按字符串透出。
					fields["input"] = raw
				}
			}
			r.emit(MsgToolStart, fields)
		case types.StreamEventToolDone:
			// 只用协议摘要字段 ToolResult（ToolResultFull 注释明确禁止进入 SSE/HTTP 出口），
			// 并再叠加 64KB 上限兜底。
			content := nativeTruncateUTF8(ev.ToolResult, nativeToolContentCap)
			isErr := ev.Error != nil || nativeMessageToolError(ev.Message, ev.ToolUseID)
			r.emit(MsgToolDone, map[string]any{
				"turnId":    item.TurnID,
				"toolUseId": ev.ToolUseID,
				"isError":   isErr,
				"content":   content,
			})
		case types.StreamEventTaskStarted, types.StreamEventTaskProgress, types.StreamEventTaskNotification:
			typ, fields, ok := TaskStreamFields(ev)
			if !ok {
				return
			}
			fields["turnId"] = item.TurnID
			r.emit(typ, fields)
		default:
			// StreamEventBlockDone / StreamEventMessageDone 无增量信息量（与 streamEventToAPI 一致）；
			// StreamEventError 由 ReserveAndRunStream 收敛进返回 error，再由 turn_done 统一报告，
			// 避免这里和 TurnController 重复发 error 帧。引擎 StreamEvent 无工具参数增量 Kind，
			// 故 tool_delta 在 native 轨道不产生。
		}
	}

	reply, runID, err := r.streamer.ReserveAndRunStream(budgetCtx, r.deps.SessionID, blocks, promptText, emitFn)
	numTurns := nativeNumTurns(r.streamer, r.deps.SessionID)
	// 用本轮 runID（= 轨迹桶 TraceID）从轨迹底座累加真实 token 用量；采不到时保持 0（omitempty 不下发假非零值）。
	var usageIn, usageOut int
	if runID != "" && r.deps.Host != nil {
		if u, terr := r.deps.Host.Tokens(runID); terr == nil && u != nil {
			usageIn, usageOut = u.In, u.Out
		}
	}

	if errors.Is(err, feishu.ErrSessionBusy) {
		return TurnRunResult{}, feishu.ErrSessionBusy
	}
	r.mu.Lock()
	localReason := r.cancelReason
	r.mu.Unlock()
	budgetExceeded := budgetProbe != nil && budgetProbe.Exhausted()
	if err != nil {
		es := err.Error()
		if strings.Contains(es, "budget_exhausted") || strings.Contains(es, "max_tokens_exhausted") || strings.Contains(es, "run token budget exhausted") {
			budgetExceeded = true
		}
	}
	budgetLimit := runMaxTokens
	if budgetProbe != nil {
		budgetLimit = budgetProbe.Limit()
	}
	if cancelReasonV1Enabled() || eb != nil {
		baseStatus := ""
		if err == nil {
			baseStatus = "completed"
		}
		out := classifyNativeExplicitOutcome(eb, budgetCtx, runCtx, localReason, err, TurnRunResult{
			Reply:        reply,
			NumTurns:     numTurns,
			Status:       baseStatus,
			InputTokens:  usageIn,
			OutputTokens: usageOut,
		}, budgetExceeded, budgetLimit, budgetProbeSpent(budgetProbe))
		if out.Status == "completed" && strings.TrimSpace(out.Reply) == "" {
			out.Reply = "(无回复内容)"
		}
		return out, nil
	}
	if st, errText, reason, timedOut, handled := classifyNativeTurnEnd(ctx, runCtx, localReason, err); handled {
		// 超时返回 Status="failed" + turn_timeout: 前缀错误（非用户取消），
		// 本地用户取消保持 Status="cancelled" + "interrupted by user"，父 ctx 取消标 parent_cancel。
		return TurnRunResult{
			Reply:        reply,
			NumTurns:     numTurns,
			Status:       st,
			ErrText:      errText,
			InputTokens:  usageIn,
			OutputTokens: usageOut,
			CancelReason: reason,
			TimedOut:     timedOut,
		}, nil
	}
	if budgetExceeded {
		limit, spent := cfg.MaxTokens, 0
		if budgetProbe != nil {
			limit = budgetProbe.Limit()
			spent = budgetProbe.Spent()
		}
		return TurnRunResult{
			Reply:        reply,
			NumTurns:     numTurns,
			Status:       "failed",
			ErrText:      fmt.Sprintf("max_tokens_exhausted: run token budget exceeded (limit=%d, spent=%d)", limit, spent),
			InputTokens:  usageIn,
			OutputTokens: usageOut,
		}, nil
	}
	if err != nil {
		errText := err.Error()
		if cfg.MaxTurns > 0 && strings.Contains(errText, "max_turns") {
			errText = fmt.Sprintf("max_turns_exhausted: reached maxTurns=%d (%s)", cfg.MaxTurns, errText)
		}
		return TurnRunResult{
			Reply:        reply,
			NumTurns:     numTurns,
			Status:       "failed",
			ErrText:      errText,
			InputTokens:  usageIn,
			OutputTokens: usageOut,
		}, nil
	}
	// 对齐 webapp remoteControl 伪 result 过滤纪律：completed 回合 result 文本必须非空。
	if strings.TrimSpace(reply) == "" {
		reply = "(无回复内容)"
	}
	return TurnRunResult{
		Reply:        reply,
		NumTurns:     numTurns,
		Status:       "completed",
		InputTokens:  usageIn,
		OutputTokens: usageOut,
	}, nil
}

// nativeNumTurns 优先读底层引擎最近一次 run 的真实轮数；streamer 未提供该观测接口时退回 1（与历史兜底一致）。
func nativeNumTurns(streamer any, sessionID string) int {
	if p, ok := streamer.(interface{ LastRunTurnCount(string) int }); ok {
		if n := p.LastRunTurnCount(sessionID); n > 0 {
			return n
		}
	}
	return 1
}

func (r *NativeRunner) emit(msgType string, fields map[string]any) {
	if r.deps.Emit != nil {
		r.deps.Emit(msgType, fields)
		return
	}
	if r.deps.Bus != nil {
		_, _ = r.deps.Bus.Publish(msgType, fields)
	}
}

// budgetProbeSpent 安全读取 budgetProbe 已花费 token（nil 安全）。
func budgetProbeSpent(p runBudgetProbe) int {
	if p == nil {
		return 0
	}
	return p.Spent()
}

// Interrupt 取消当前 RunTurn 的 ctx（引擎没有 QueryEngine.Interrupt()，取消沿 ctx
// 传到 LLM 流、ToolContext.AbortCh 与嵌套子代理，最终让 streamCh 关闭并释放占位）。
func (r *NativeRunner) Interrupt(ctx context.Context, mode string) error {
	r.mu.Lock()
	cancel := r.cancel
	if cancel != nil {
		r.cancelReason = CancelReasonUserInterrupt
	}
	r.mu.Unlock()
	if cancel != nil {
		cancel(errNativeUserInterruptCause)
	}
	return nil
}

// Inject 运行中插话（steer）。
func (r *NativeRunner) Inject(messageID, text string) bool {
	if r.deps.SM == nil {
		return false
	}
	return r.deps.SM.InjectSteerWithID(r.deps.SessionID, messageID, text)
}

// SetPermissionMode 更新执行器本地权限模式配置（不并发写引擎共享 Config）。
func (r *NativeRunner) SetPermissionMode(mode string) error {
	if strings.TrimSpace(mode) == "" {
		return fmt.Errorf("%w: empty permMode", ErrInvalidInput)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg.PermMode = mode
	return nil
}

// SetAutoPlan 热更新执行器的自动规划开关（nil = 跟随默认，false = 禁止自动进入只读规划）。
func (r *NativeRunner) SetAutoPlan(autoPlan *bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if autoPlan == nil {
		r.cfg.AutoPlan = nil
		return
	}
	v := *autoPlan
	r.cfg.AutoPlan = &v
}

// InterruptWithCause 实现 InterruptCauseRunner：以显式 *termreason.Cause 取消当前回合。
func (r *NativeRunner) InterruptWithCause(ctx context.Context, cause *termreason.Cause) error {
	if !cancelReasonV1Enabled() || cause == nil || cause.Code == termreason.UserCancel {
		return r.Interrupt(ctx, "stop")
	}
	r.mu.Lock()
	cancel := r.cancel
	r.cancelReason = ""
	r.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
	return nil
}

// SetBudgetContract 热更新会话级默认预算契约（本回合 item.Budget 优先级更高）。
func (r *NativeRunner) SetBudgetContract(b *budget.Contract) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg.Budget = budget.SanitizeLegacyContract(b)
}

// SetBudgetLimits 热更新执行器的 maxTurns / maxTokens 上限（<=0 表示不限）。
func (r *NativeRunner) SetBudgetLimits(maxTurns, maxTokens int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if maxTurns < 0 {
		maxTurns = 0
	}
	if maxTokens < 0 {
		maxTokens = 0
	}
	r.cfg.MaxTurns = maxTurns
	r.cfg.MaxTokens = maxTokens
}

// SetToolConfig 热更新执行器的工具档位/白名单/角色名（下一次建会话时读取）。
func (r *NativeRunner) SetToolConfig(toolProfile string, allowedTools *[]string, agentName string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg.ToolProfile = strings.TrimSpace(toolProfile)
	r.cfg.AllowedTools = cloneRCAllowedTools(allowedTools)
	r.cfg.AgentName = strings.TrimSpace(agentName)
}

// Health 报告执行器健康信息。
func (r *NativeRunner) Health() RunnerInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	kind := r.cfg.Executor
	if kind == "" {
		kind = ExecutorNative
	}
	mode := r.cfg.RunnerMode
	if mode == "" {
		mode = RunnerModeInProcess
	}
	return RunnerInfo{
		Kind:  kind,
		Mode:  mode,
		Alive: !r.disposed,
	}
}

// Dispose 释放执行器；kill=false 时不打断在跑外部状态，kill=true 时中断当前回合。
func (r *NativeRunner) Dispose(ctx context.Context, kill bool) error {
	r.mu.Lock()
	r.disposed = true
	cancel := r.cancel
	if kill && cancel != nil {
		r.cancelReason = CancelReasonRunnerDispose
	}
	r.mu.Unlock()
	if kill && cancel != nil {
		cancel(errNativeDisposeCause)
	}
	return nil
}

func nativeBuildPromptBlocks(item OutboxItem) (blocks []types.ContentBlock, text string) {
	text = item.Text
	for _, att := range item.Attachments {
		switch {
		case strings.HasPrefix(strings.ToLower(att.MimeType), "image/") || att.Type == "image":
			if att.URL != "" {
				mt := att.MimeType
				if mt == "" {
					mt = "image/png"
				}
				blocks = append(blocks, types.ContentBlock{
					Type:   types.ContentBlockImage,
					Source: &types.MediaSource{Type: "url", MediaType: mt, URL: att.URL},
				})
			} else if att.Path != "" || att.Name != "" {
				text += fmt.Sprintf("\n\n[图片附件: %s %s]", att.Name, att.Path)
			}
		case att.Type == "text" || att.Text != "":
			if strings.TrimSpace(att.Text) != "" {
				label := att.Name
				if label == "" {
					label = "attachment"
				}
				text += fmt.Sprintf("\n\n[附件 %s]\n%s", label, att.Text)
			}
		default:
			label := att.Name
			if label == "" {
				label = att.Path
			}
			if label == "" {
				label = att.URL
			}
			if label != "" {
				text += fmt.Sprintf("\n\n[附件引用: %s]", label)
			}
		}
	}
	return blocks, text
}

func nativeMessageToolError(msg *types.Message, toolUseID string) bool {
	if msg == nil {
		return false
	}
	for _, b := range msg.Content {
		if b.Type == types.ContentBlockToolResult && b.IsError {
			if toolUseID == "" || b.ToolUseID == toolUseID {
				return true
			}
		}
	}
	return false
}

func nativeTruncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	b := []byte(s)[:maxBytes]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b) + "\n…[截断]"
}
