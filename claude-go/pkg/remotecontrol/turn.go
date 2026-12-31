package remotecontrol

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/admission"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// turn.go — TurnController：持久 outbox 回合泵 + turnKey 幂等 + interrupt/inject/steer
// 回收 + admission/worker 互斥 + 回合边界配置应用。
//
// 核心不变量：
//  1. persist-before-publish：任何语义状态变更必须先 Store.Update 成功，再 Bus.Publish。
//  2. 锁纪律：绝不持 t.mu 跨 Store.Update / Bus.Publish / Runner / Broker / Host / SM 调用。
//     Store.Update 闭包内只改 s（纯内存），不碰任何外部对象或加锁方法（不可重入锁）。
//  3. 帧分工：TurnController 只发 turn_queued / turn_start / assistant_message / turn_done
//     （以及 interrupted / turn_interrupt_ack / interrupt_dismissed / resumed / config_applied /
//     inject_accepted 等控制帧）；过程帧由 Runner 经 emitFrame 发出。
//  4. 占位互斥：原子占位发生在 feishu.ReserveAndRunStream 内部；只有收到 RCReserveHook
//     回调（占位真正成功）后才落 running 并广播 turn_start；ErrSessionBusy 绝不发 turn_start。

const (
	turnMaxTurnKeys      = 200
	turnKeyTTL           = 24 * time.Hour
	turnBusyBackoffBase  = 200 * time.Millisecond
	turnBusyBackoffMax   = 2 * time.Second
	turnIdlePollInterval = 500 * time.Millisecond
	turnAdmitRetryWait   = 500 * time.Millisecond
)

var (
	_ TurnEngine = (*TurnController)(nil)
)

func init() {
	RegisterTurnEngineFactory(func(sessionID string, deps TurnDeps) (TurnEngine, error) {
		return NewTurnController(sessionID, deps)
	})
}

// turnSteerSM 是 TurnController 对 SessionManager 的窄依赖（方便单测注入假实现）。
type turnSteerSM interface {
	EngineRunning(id string) bool
	InjectSteerWithID(id, messageID, text string) bool
	ReclaimSteer(id string) []feishu.SteerLeftover
}

type TurnController struct {
	sessionID string
	deps      TurnDeps
	nowFn     func() time.Time
	logf      func(string, ...any)

	mu                 sync.Mutex
	runner             Runner
	runnerStarted      bool
	runnerCfg          SessionConfig
	turnRunning        bool
	turnCancel         context.CancelCauseFunc
	currentTurnID      string
	currentItemID      string
	turnStartedAt      time.Time
	turnRunID          string
	currentItemSource  string
	interruptRequested bool
	interruptMode      string
	handingOff         bool
	disposed           bool
	guardHeld          bool
	streamingText      string
	inflight           map[string]string // toolUseID -> toolName
	lastSnap           *PersistedState

	runnerMu   sync.Mutex // 串行化 runner 构建/重建，内部不持 t.mu 调外部接口
	handoffMu  sync.Mutex // 串行化并发 Handoff
	pumpCancel context.CancelFunc

	// runnerForTest / attachMeta / resumeTurn：包内测试与 WP5 RestoreAll 的注入点。
	// runnerForTest 非 nil 时优先于工厂表，避免测试污染全局 RegisterRunnerFactory。
	runnerForTest Runner
	attachMeta    *RunnerMeta
	resumeTurn    *OutboxItem

	steerSM turnSteerSM
	// admissionHook 非 nil 时替代默认 admission 申请（测试注入）。
	admissionHook   func(ctx context.Context) (release func(), err error)
	activeWorkersFn func(sessionID string) int

	stopCh    chan struct{}
	stopOnce  sync.Once
	notifyCh  chan struct{} // cap=1 唤醒泵
	pumpReady bool
}

// SetAttachMeta 供 WP5 RestoreAll 在 Ensure 之前注入已存活 detached runner 的元数据与在跑回合。
func (t *TurnController) SetAttachMeta(meta *RunnerMeta, resumeTurn *OutboxItem) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.attachMeta = meta
	if resumeTurn != nil {
		cp := *resumeTurn
		t.resumeTurn = &cp
		// tier① attach：明确恢复在跑回合观察并恢复 outbox 消费，解锁泵。
		t.pumpReady = true
	}
}

// SetRunnerForTest 仅供同包单测直接注入桩 Runner（绕过全局 RunnerFactory 注册表）。
func (t *TurnController) SetRunnerForTest(r Runner) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.runnerForTest = r
	if r != nil {
		t.runner = r
		t.runnerStarted = true
	}
}

func NewTurnController(sessionID string, deps TurnDeps) (TurnEngine, error) {
	if sessionID == "" {
		sessionID = deps.SessionID
	}
	if sessionID == "" {
		return nil, fmt.Errorf("%w: empty sessionID", ErrInvalidInput)
	}
	if deps.Store == nil {
		return nil, errors.New("remotecontrol: TurnDeps.Store is nil")
	}
	deps.SessionID = sessionID
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logf := deps.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	st, err := deps.Store.Load()
	if err != nil {
		return nil, fmt.Errorf("remotecontrol: load state: %w", err)
	}
	sanitizePersistedBudgets(st)
	// 首次建状态视为全新会话（立即可泵）；若从磁盘恢复了未完成的 outbox / busy 现场，
	// 先等 WP5 RestoreAll 完成三档判定（Ensure/PostMessage/Resume/Dismiss 会解锁泵），
	// 避免中断会话的排队消息在 interrupted 落盘前抢跑。
	pumpReady := st == nil
	if st != nil && len(st.Outbox) == 0 && !st.Busy && st.Phase != PhaseRunning {
		pumpReady = true
	}
	if st == nil {
		st = DefaultPersistedState(sessionID)
		if err := deps.Store.Save(st); err != nil {
			return nil, fmt.Errorf("remotecontrol: init state: %w", err)
		}
	} else {
		// 进程重启：残留的 running outbox 项退回 queued（本回合从未向用户确认完成，
		// 但已开始回合是否重放由 WP5 RestoreAll 按 busy/interrupted 档决定——这里只保证
		// outbox 内部状态自洽，不把 running 项永久卡死）。
		_, err = deps.Store.Update(func(s *PersistedState) {
			if s.TurnKeys == nil {
				s.TurnKeys = map[string]TurnKeyRecord{}
			}
			if s.Outbox == nil {
				s.Outbox = []OutboxItem{}
			}
			for i := range s.Outbox {
				if s.Outbox[i].Status == "running" {
					s.Outbox[i].Status = "queued"
				}
			}
		})
		if err != nil {
			return nil, fmt.Errorf("remotecontrol: normalize state: %w", err)
		}
	}

	pumpCtx, pumpCancel := context.WithCancel(context.Background())
	t := &TurnController{
		sessionID:  sessionID,
		deps:       deps,
		nowFn:      nowFn,
		logf:       logf,
		pumpCancel: pumpCancel,
		stopCh:     make(chan struct{}),
		notifyCh:   make(chan struct{}, 1),
		inflight:   make(map[string]string),
		pumpReady:  pumpReady,
	}
	if deps.SM != nil {
		t.steerSM = deps.SM
	}
	if st.OwnerTrack == "" || st.OwnerTrack == TrackClaudeGo {
		t.retainWorkerGuard()
	}

	go t.pumpLoop(pumpCtx)
	return t, nil
}

// ---------------------------------------------------------------------------
// Ensure / Snapshot / Subscribe / Dispose
// ---------------------------------------------------------------------------

func (t *TurnController) Ensure(ctx context.Context, cfg SessionConfig) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if t.isDisposed() {
		return fmt.Errorf("%w: turn controller disposed", ErrConflict)
	}
	if err := turnValidateConfig(turnNormalizeConfig(cfg)); err != nil {
		return err
	}

	cur := turnNormalizeConfig(t.Snapshot().Config)
	merged := turnNormalizeConfig(cfg)
	// Model/Cwd 为空表示沿用原配置，不把已有配置抹成零值。
	if merged.Model == "" {
		merged.Model = cur.Model
	}
	if merged.Cwd == "" {
		merged.Cwd = cur.Cwd
	}

	busyNow := t.isTurnRunning()
	changedRunner := merged.RunnerMode != cur.RunnerMode || merged.Executor != cur.Executor
	if busyNow && changedRunner {
		return fmt.Errorf("%w: runnerMode/executor can only be changed while idle", ErrConflict)
	}

	persisted, err := t.deps.Store.Update(func(s *PersistedState) {
		if s.OwnerTrack == "" {
			s.OwnerTrack = TrackClaudeGo
		}
		s.Config = merged
		s.Runner = RunnerInfo{
			Kind:  merged.Executor,
			Mode:  merged.RunnerMode,
			Alive: s.Busy || busyNow,
		}
	})
	if err != nil {
		return err
	}

	t.mu.Lock()
	t.pumpReady = true
	t.mu.Unlock()
	t.ensureSpecForConfig(merged)
	t.syncAllowRules()
	if t.deps.Broker != nil && persisted != nil {
		t.deps.Broker.SyncAllowRules(persisted.AllowRules)
	}

	if _, err := t.ensureRunner(ctx); err != nil {
		return err
	}
	if st := t.Snapshot(); st.OwnerTrack == "" || st.OwnerTrack == TrackClaudeGo {
		t.retainWorkerGuard()
	}
	t.wakePump()
	return nil
}

// SetTurnHooks updates the typed turn hooks (used when goal manager attaches
// after the controller was constructed).
func (t *TurnController) SetTurnHooks(onSettled func(TurnSettledSummary), onUser func(string)) {
	t.mu.Lock()
	t.deps.OnTurnSettled = onSettled
	t.deps.OnUserMessage = onUser
	t.mu.Unlock()
}

func (t *TurnController) Snapshot() *PersistedState {
	st, err := t.deps.Store.Load()
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil || st == nil {
		if t.lastSnap != nil {
			cp := ClonePersistedState(t.lastSnap)
			if cp.RCContractVersion < RCContractVersion {
				cp.RCContractVersion = RCContractVersion
			}
			sanitizePersistedBudgets(cp)
			return cp
		}
		if err != nil {
			t.logf("remotecontrol: Snapshot load failed: %v", err)
		}
		st = DefaultPersistedState(t.sessionID)
	}
	cp := ClonePersistedState(st)
	if cp.RCContractVersion < RCContractVersion {
		cp.RCContractVersion = RCContractVersion
	}
	sanitizePersistedBudgets(cp)
	// A4：流式期间 /rc/state 重连需要当前已累计的增量正文（不必每个 delta 都落盘）。
	if t.turnRunning && t.streamingText != "" {
		cp.StreamingText = t.streamingText
	}
	// 任务活动：busy 跟回合状态一致；运行中任务补实时耗时，便于前端断线重连后恢复进度。
	if cp.Activity.Tasks == nil {
		cp.Activity.Tasks = []TaskActivity{}
	}
	cp.Activity.Busy = cp.Busy
	nowMs := t.nowFn().UnixMilli()
	for i := range cp.Activity.Tasks {
		task := &cp.Activity.Tasks[i]
		if task.Status == "running" && task.StartedAt > 0 && nowMs > task.StartedAt {
			if d := nowMs - task.StartedAt; d > task.DurationMs {
				task.DurationMs = d
			}
		}
	}
	t.lastSnap = cp
	return ClonePersistedState(cp)
}

func (t *TurnController) Subscribe(after *uint64, bufSize int) (<-chan Frame, func()) {
	return t.deps.Bus.Subscribe(after, bufSize)
}

func (t *TurnController) Dispose(ctx context.Context, killRunner bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	t.stopOnce.Do(func() {
		close(t.stopCh)
	})
	t.mu.Lock()
	t.disposed = true
	cancel := t.turnCancel
	t.mu.Unlock()
	if cancel != nil {
		cancel(&termreason.Cause{Code: termreason.ShutdownDrain, Source: termreason.DefaultSource(termreason.ShutdownDrain)})
	}
	t.pumpCancel()

	// runner.Dispose 透传 killRunner：false（优雅退出/重启）只解除挂接，绝不杀 detached runner。
	t.runnerMu.Lock()
	r := t.runner
	t.runner = nil
	t.runnerStarted = false
	t.runnerMu.Unlock()
	if r != nil {
		_ = r.Dispose(ctx, killRunner)
	}

	t.releaseWorkerGuard()
	// 注意：不调用 deps.Broker.Close()——Broker 生命周期由 WP5 Manager 统一管理。
	// 泵 goroutine 通过 t.stopCh 与 pumpCtx.Done 自行退出，不在这里死等以免阻塞 HTTP。
}

// ---------------------------------------------------------------------------
// PostMessage / Inject / Interrupt
// ---------------------------------------------------------------------------

func (t *TurnController) PostMessage(ctx context.Context, text string, turnKey string, attachments []Attachment, preApprove []AllowRule) (*PostMessageResult, error) {
	return t.PostMessageWithBudget(ctx, text, turnKey, attachments, preApprove, nil)
}

// PostMessageWithBudget 与 PostMessage 相同，额外支持单回合三态预算覆盖（BUDGET_CONTRACT_V1 开启时生效）。
func (t *TurnController) PostMessageWithBudget(ctx context.Context, text string, turnKey string, attachments []Attachment, preApprove []AllowRule, turnBudget *budget.Contract) (*PostMessageResult, error) {
	return t.PostMessageWithOptions(ctx, text, turnKey, attachments, preApprove, turnBudget, PostMessageOptions{})
}

// PostMessageWithOptions 投递一条 outbox 消息：
//   - opts.Source 标记来源（"interactive" | "schedule" | "goal"），空视为 interactive；泵选队时交互类优先于 schedule 类；
//   - opts.ExplicitBudget 单回合显式预算覆盖：无论 BUDGET_CONTRACT_V1 开关状态都校验并落到 OutboxItem.ExplicitBudget；
//   - turnBudget（legacy budget 契约）仍仅在 BUDGET_CONTRACT_V1 开启时写入 OutboxItem.Budget。
func (t *TurnController) PostMessageWithOptions(ctx context.Context, text string, turnKey string, attachments []Attachment, preApprove []AllowRule, turnBudget *budget.Contract, opts PostMessageOptions) (*PostMessageResult, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" && len(attachments) == 0 {
		return nil, fmt.Errorf("%w: empty message", ErrInvalidInput)
	}
	if len(text) > MaxMessageBytes {
		return nil, fmt.Errorf("%w: message exceeds %d bytes", ErrInvalidInput, MaxMessageBytes)
	}
	if turnBudget != nil {
		if err := budget.Validate(turnBudget); err != nil {
			return nil, fmt.Errorf("%w: invalid budget: %v", ErrInvalidInput, err)
		}
	}
	if err := validateExplicitTurnBudget(opts.ExplicitBudget); err != nil {
		return nil, err
	}
	budgetOn := budget.Enabled() && turnBudget != nil
	itemSource := normalizeItemSource(opts.Source)
	if t.isDisposed() {
		return nil, fmt.Errorf("%w: turn controller disposed", ErrConflict)
	}
	if st := t.Snapshot(); st.OwnerTrack != "" && st.OwnerTrack != TrackClaudeGo {
		return nil, ErrHandoffInProgress
	}
	if t.activeWorkersCount() > 0 {
		return nil, ErrWorkersActive
	}

	now := t.nowFn()

	var (
		res                  PostMessageResult
		idempotent           bool
		clearedTurnID        string
		clearedInterrupt     bool
		blockedUserInterrupt bool
	)

	_, err := t.deps.Store.Update(func(s *PersistedState) {
		if s.OwnerTrack != "" && s.OwnerTrack != TrackClaudeGo {
			res = PostMessageResult{}
			return
		}
		if opts.PreserveUserInterrupt && s.Interrupted != nil && s.Interrupted.Reason == "user_interrupt" {
			blockedUserInterrupt = true
			return
		}
		if s.TurnKeys == nil {
			s.TurnKeys = map[string]TurnKeyRecord{}
		}
		turnPruneTurnKeys(s.TurnKeys, now)

		if turnKey != "" {
			if rec, ok := s.TurnKeys[turnKey]; ok && rec.Status != "failed" && rec.Status != "cancelled" {
				idempotent = true
				res = PostMessageResult{
					ItemID:     rec.ItemID,
					TurnID:     rec.TurnID,
					Idempotent: true,
				}
				pos := 0
				for _, it := range s.Outbox {
					if it.ItemID == rec.ItemID {
						if it.Status == "queued" {
							res.Queued = true
						}
					}
					if it.Status == "queued" {
						pos++
						if it.ItemID == rec.ItemID {
							res.Position = pos
						}
					}
				}
				if !res.Queued {
					res.Position = 0
				}
				return
			}
		}

		item := OutboxItem{
			ItemID:         turnRandID("it"),
			TurnID:         turnRandID("turn"),
			Text:           text,
			TurnKey:        turnKey,
			Attachments:    append([]Attachment(nil), attachments...),
			EnqueuedAt:     now,
			Status:         "queued",
			Source:         itemSource,
			ExplicitBudget: cloneExplicitTurnBudget(opts.ExplicitBudget),
		}
		if budgetOn {
			norm, err := budget.NormalizeAndValidate(turnBudget)
			if err == nil {
				item.Budget = norm.FreezeEffective()
			}
		}
		s.Outbox = append(s.Outbox, item)
		if turnKey != "" {
			s.TurnKeys[turnKey] = TurnKeyRecord{
				TurnKey:   turnKey,
				ItemID:    item.ItemID,
				TurnID:    item.TurnID,
				Status:    "queued",
				UpdatedAt: now,
			}
		}
		turnPruneTurnKeys(s.TurnKeys, now)
		if len(preApprove) > 0 {
			s.AllowRules = turnMergeAllowRules(s.AllowRules, preApprove, now)
		}
		if s.Interrupted != nil {
			clearedInterrupt = true
			clearedTurnID = s.Interrupted.TurnID
			s.Interrupted = nil
		}
		if !s.Busy && s.Phase != PhaseRunning {
			s.Phase = PhaseQueued
		}
		pos := 0
		for _, it := range s.Outbox {
			if it.Status == "queued" {
				pos++
			}
		}
		if pos == 0 {
			pos = 1
		}
		res = PostMessageResult{
			ItemID:   item.ItemID,
			TurnID:   item.TurnID,
			Queued:   true,
			Position: pos,
		}
	})
	if err != nil {
		return nil, err
	}
	if blockedUserInterrupt {
		return nil, ErrUserInterrupted
	}
	if res.ItemID == "" && !idempotent {
		return nil, ErrHandoffInProgress
	}

	t.syncAllowRules()
	if !idempotent && itemSource == "interactive" && t.deps.OnUserMessage != nil {
		go t.deps.OnUserMessage(t.sessionID)
	}
	if !idempotent {
		t.mu.Lock()
		t.pumpReady = true
		t.mu.Unlock()
		if clearedInterrupt {
			t.publish(MsgInterruptDismissed, map[string]any{
				"turnId": clearedTurnID,
			})
		}
		t.publish(MsgTurnQueued, map[string]any{
			"turnId":   res.TurnID,
			"itemId":   res.ItemID,
			"position": res.Position,
			"text":     turnPreviewText(text, 512),
		})
		t.wakePump()
		// 非定时（交互/目标）消息到达且当前正在跑定时任务回合：优雅取消该定时回合 ctx（不杀进程、不写 Interrupted），
		// 串行泵在本回合退出后自动先跑排队的交互消息。re-check 与上下文捕获均在锁内完成，绝不误取消后来的新交互回合。
		if !isScheduleSource(itemSource) && itemSource != "goal" && itemSource != "goal_notice" && rcInteractivePreemptScheduleEnabled() {
			t.preemptScheduleTurnIfRunning()
		}
	}
	return &res, nil
}

// preemptScheduleTurnIfRunning 若当前正在执行的回合来源为 schedule，则取消该回合自身的 itemCtx（优雅抢占）。
// 绝不设置 t.interruptRequested，因此 finalizeTurn 不会写 s.Interrupted / PhaseInterrupted，串行泵可自动继续消费队列。
func (t *TurnController) preemptScheduleTurnIfRunning() {
	t.mu.Lock()
	if t.disposed || t.handingOff || !t.turnRunning || t.turnCancel == nil || !isScheduleSource(t.currentItemSource) {
		t.mu.Unlock()
		return
	}
	cancel := t.turnCancel
	runner := t.runner
	t.mu.Unlock()

	cancel(&termreason.Cause{
		Code:   termreason.ParentCancel,
		Source: "interactive_preempt",
		Detail: "interactive message preempted running schedule turn",
	})
	// detached 轨道的子进程不共享本进程的 itemCtx：额外通知子 supervisor 停止当前定时回合，
	// 避免泵开始下一条交互回合时子进程仍在跑被抢占的旧回合。
	if dp, ok := runner.(*detachedProxy); ok {
		_ = dp.writeCommandLine(map[string]any{
			"cmd":    "interrupt",
			"mode":   "stop",
			"reason": string(termreason.ParentCancel),
			"source": "interactive_preempt",
		})
	}
}

func (t *TurnController) Inject(ctx context.Context, text string, messageID string) (bool, string, error) {
	if strings.TrimSpace(text) == "" {
		return false, messageID, fmt.Errorf("%w: empty inject text", ErrInvalidInput)
	}
	msgID := strings.TrimSpace(messageID)
	if msgID == "" {
		msgID = turnRandID("steer")
	}
	st := t.Snapshot()
	if st.OwnerTrack != "" && st.OwnerTrack != TrackClaudeGo {
		return false, msgID, ErrHandoffInProgress
	}

	var ok bool
	if r := t.currentRunner(); r != nil {
		// Runner 自判引擎是否可注入（NativeRunner.Inject → InjectSteerWithID 检查 Engine.Running）。
		ok = r.Inject(msgID, text)
	} else if t.steerSM != nil {
		if !t.steerSM.EngineRunning(t.sessionID) {
			return false, msgID, nil
		}
		ok = t.steerSM.InjectSteerWithID(t.sessionID, msgID, text)
	}
	if !ok {
		// 未注入成功时不发帧、返回 injected=false，由 WP5 映射 409 或由调用方回落 outbox。
		return false, msgID, nil
	}
	t.publish(MsgInjectAccepted, map[string]any{
		"messageId": msgID,
		"text":      text,
		"mode":      "steer",
		"steered":   true,
	})
	return true, msgID, nil
}

func (t *TurnController) Interrupt(ctx context.Context, mode string, text string, turnKey string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// 先批量 deny/cancel 全部 pending，再打断 runner（防止工具协程卡在审批里）。
	if t.deps.Broker != nil {
		t.deps.Broker.CancelAll("interrupted by user", true)
	}

	normMode := "stop"
	if mode == "interrupt-and-send" {
		normMode = "interrupt-and-send"
	}

	t.mu.Lock()
	running := t.turnRunning
	cancel := t.turnCancel
	r := t.runner
	turnID := t.currentTurnID
	if running {
		t.interruptRequested = true
		t.interruptMode = normMode
	}
	t.mu.Unlock()

	if normMode == "interrupt-and-send" {
		// interrupt-and-send：新消息移到 outbox 队首（同 turnKey 或同文本去重移动而非复制）。
		if strings.TrimSpace(text) != "" || turnKey != "" {
			return t.queueHeadInterruptSend(ctx, text, turnKey, running, turnID, nil, PostMessageOptions{})
		}
	}

	if running {
		if cancel != nil {
			cancel(&termreason.Cause{Code: termreason.UserCancel, Source: termreason.DefaultSource(termreason.UserCancel)})
		}
		if r != nil {
			_ = r.Interrupt(ctx, normMode)
		}
		return nil
	}

	// 空闲：stop 幂等返回 ack；interrupt-and-send 无 text 时也给出 ack。
	t.publish(MsgTurnInterruptAck, map[string]any{
		"turnId": turnID,
		"mode":   normMode,
	})
	return nil
}

// InterruptWithReason 实现 InterruptReasonEngine：原子 expectedTurnId fencing + 显式取消原因。
// 校验/fencing 失败绝不触碰 Broker、turnCancel 或 runner；锁内只改内存与捕获句柄，外部调用一律出锁后执行。
func (t *TurnController) InterruptWithReason(ctx context.Context, req InterruptRequest) (InterruptResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = "stop"
	}
	if mode != "stop" && mode != "interrupt-and-send" {
		return InterruptResult{}, fmt.Errorf("%w: invalid interrupt mode %q", ErrInvalidInput, mode)
	}
	if req.Budget != nil {
		if berr := budget.Validate(req.Budget); berr != nil {
			return InterruptResult{}, fmt.Errorf("%w: invalid budget: %v", ErrInvalidInput, berr)
		}
	}
	if err := validateExplicitTurnBudget(req.ExplicitBudget); err != nil {
		return InterruptResult{}, err
	}
	code, source, err := normalizeInterruptReason(req)
	if err != nil {
		return InterruptResult{}, err
	}
	if mode == "interrupt-and-send" && code != termreason.UserCancel {
		return InterruptResult{}, fmt.Errorf("%w: interrupt-and-send requires user_cancel reason", ErrInvalidInput)
	}
	cause := causeForInterruptRequest(req, code, source)
	// 只在 interrupt-and-send 且开关开启时归一替换预算；stop 忽略 budget，nil 保留旧 item 预算。
	var sendBudget *budget.Contract
	if mode == "interrupt-and-send" && budget.Enabled() && req.Budget != nil {
		nb, nerr := budget.NormalizeAndValidate(req.Budget)
		if nerr != nil {
			return InterruptResult{}, fmt.Errorf("%w: invalid budget: %v", ErrInvalidInput, nerr)
		}
		sendBudget = nb.FreezeEffective()
	}

	t.mu.Lock()
	busyNow := t.turnRunning
	currentID := t.currentTurnID
	if req.ExpectedTurnID != "" && (!busyNow || currentID != req.ExpectedTurnID) {
		t.mu.Unlock()
		return InterruptResult{}, &TurnMismatchError{Expected: req.ExpectedTurnID, Actual: currentID, Busy: busyNow}
	}
	if !busyNow {
		t.mu.Unlock()
		res := InterruptResult{Acked: true, AlreadyIdle: true, TurnID: currentID, Reason: string(code)}
		if mode == "interrupt-and-send" && (strings.TrimSpace(req.Text) != "" || req.TurnKey != "") {
			if qerr := t.queueHeadInterruptSend(ctx, req.Text, req.TurnKey, false, currentID, sendBudget, PostMessageOptions{Source: req.Source, ExplicitBudget: req.ExplicitBudget}); qerr != nil {
				return InterruptResult{}, qerr
			}
		} else {
			t.publish(MsgTurnInterruptAck, map[string]any{"turnId": currentID, "mode": mode})
		}
		return res, nil
	}
	t.interruptRequested = true
	t.interruptMode = mode
	cancel := t.turnCancel
	r := t.runner
	t.mu.Unlock()

	// 先清审批占位再取消上下文，避免工具协程卡在 pending 审批里。
	if t.deps.Broker != nil {
		t.deps.Broker.CancelAll("interrupted", code == termreason.UserCancel)
	}

	if mode == "interrupt-and-send" {
		if strings.TrimSpace(req.Text) != "" || req.TurnKey != "" {
			if qerr := t.queueHeadInterruptSendWithCause(ctx, req.Text, req.TurnKey, true, currentID, cause, sendBudget, PostMessageOptions{Source: req.Source, ExplicitBudget: req.ExplicitBudget}); qerr != nil {
				return InterruptResult{}, qerr
			}
			return InterruptResult{Acked: true, TurnID: currentID, Reason: string(code)}, nil
		}
	}

	if cancel != nil {
		cancel(cause)
	}
	if r != nil {
		execCtx, cancelExec := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		if ic, ok := r.(InterruptCauseRunner); ok {
			_ = ic.InterruptWithCause(execCtx, cause)
		} else {
			_ = r.Interrupt(execCtx, mode)
		}
		cancelExec()
	}
	return InterruptResult{Acked: true, TurnID: currentID, Reason: string(code)}, nil
}

func (t *TurnController) queueHeadInterruptSend(ctx context.Context, text, turnKey string, running bool, ackTurnID string, sendBudget *budget.Contract, opts PostMessageOptions) error {
	return t.queueHeadInterruptSendWithCause(ctx, text, turnKey, running, ackTurnID, &termreason.Cause{
		Code: termreason.UserCancel, Source: termreason.DefaultSource(termreason.UserCancel),
	}, sendBudget, opts)
}

func (t *TurnController) queueHeadInterruptSendWithCause(ctx context.Context, text, turnKey string, running bool, ackTurnID string, cause *termreason.Cause, sendBudget *budget.Contract, opts PostMessageOptions) error {
	now := t.nowFn()
	itemSource := normalizeItemSource(opts.Source)
	var item OutboxItem
	moved := false

	_, err := t.deps.Store.Update(func(s *PersistedState) {
		idx := -1
		if turnKey != "" {
			for i, it := range s.Outbox {
				if it.TurnKey == turnKey {
					idx = i
					break
				}
			}
		}
		if idx < 0 && text != "" {
			// 同文本已排队：去重移动到队首，不重复追加。
			for i, it := range s.Outbox {
				if it.Status == "queued" && it.Text == text {
					idx = i
					break
				}
			}
		}
		if idx >= 0 {
			item = s.Outbox[idx]
			item.Status = "queued"
			if sendBudget != nil {
				// 显式下发的新预算替换旧排队项（定时/会话默认）预算，避免交互轮继承旧限制。
				item.Budget = budget.SanitizeLegacyContract(sendBudget)
			}
			if opts.ExplicitBudget != nil {
				item.ExplicitBudget = cloneExplicitTurnBudget(opts.ExplicitBudget)
			}
			if itemSource != "" {
				item.Source = itemSource
			} else if normalizeItemSource(item.Source) == "" {
				item.Source = "interactive"
			}
			s.Outbox = append(s.Outbox[:idx], s.Outbox[idx+1:]...)
			s.Outbox = append([]OutboxItem{item}, s.Outbox...)
			moved = true
		} else {
			src := itemSource
			if src == "" {
				src = "interactive"
			}
			item = OutboxItem{
				ItemID:         turnRandID("it"),
				TurnID:         turnRandID("turn"),
				Text:           text,
				TurnKey:        turnKey,
				EnqueuedAt:     now,
				Status:         "queued",
				Source:         src,
				Budget:         budget.SanitizeLegacyContract(sendBudget),
				ExplicitBudget: cloneExplicitTurnBudget(opts.ExplicitBudget),
			}
			s.Outbox = append([]OutboxItem{item}, s.Outbox...)
			moved = true
		}
		if s.TurnKeys == nil {
			s.TurnKeys = map[string]TurnKeyRecord{}
		}
		if turnKey != "" {
			s.TurnKeys[turnKey] = TurnKeyRecord{
				TurnKey:   turnKey,
				ItemID:    item.ItemID,
				TurnID:    item.TurnID,
				Status:    "queued",
				UpdatedAt: now,
			}
		}
		if s.Interrupted != nil && !isScheduleSource(effectiveItemSource(item)) {
			s.Interrupted = nil
		}
		if !s.Busy && s.Phase != PhaseInterrupted {
			s.Phase = PhaseQueued
		} else if !s.Busy && s.Interrupted == nil {
			s.Phase = PhaseQueued
		}
	})
	if err != nil {
		return err
	}

	t.mu.Lock()
	r := t.runner
	cancel := t.turnCancel
	t.pumpReady = true
	if running {
		t.interruptRequested = true
		t.interruptMode = "interrupt-and-send"
	}
	t.mu.Unlock()

	if moved {
		t.publish(MsgTurnQueued, map[string]any{
			"turnId":   item.TurnID,
			"itemId":   item.ItemID,
			"position": 1,
			"text":     turnPreviewText(item.Text, 512),
		})
	}
	if running {
		if cancel != nil {
			cancel(cause)
		}
		if r != nil {
			if ic, ok := r.(InterruptCauseRunner); ok && cancelReasonV1Enabled() {
				execCtx, cancelExec := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				_ = ic.InterruptWithCause(execCtx, cause)
				cancelExec()
			} else {
				_ = r.Interrupt(ctx, "interrupt-and-send")
			}
		}
	} else {
		t.publish(MsgTurnInterruptAck, map[string]any{
			"turnId": turnIDOr(ackTurnID, item.TurnID),
			"mode":   "interrupt-and-send",
		})
	}
	t.wakePump()
	return nil
}

// ---------------------------------------------------------------------------
// 后台回合泵
// ---------------------------------------------------------------------------

func (t *TurnController) pumpLoop(pumpCtx context.Context) {
	for {
		select {
		case <-pumpCtx.Done():
			return
		case <-t.stopCh:
			return
		default:
		}

		ran := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.logf("remotecontrol: pumpOnce panic recovered: %v", r)
				}
			}()
			ran = t.pumpOnce(pumpCtx)
		}()
		if ran {
			continue
		}

		timer := time.NewTimer(turnIdlePollInterval)
		select {
		case <-pumpCtx.Done():
			timer.Stop()
			return
		case <-t.stopCh:
			timer.Stop()
			return
		case <-t.notifyCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (t *TurnController) wakePump() {
	select {
	case t.notifyCh <- struct{}{}:
	default:
	}
}

// pumpOnce 认领并执行一条排队消息；返回 true 表示本轮处理了一个回合（立即检查下一条）。
func (t *TurnController) pumpOnce(pumpCtx context.Context) bool {
	t.mu.Lock()
	if t.disposed || t.handingOff || t.turnRunning {
		t.mu.Unlock()
		return false
	}
	attachResume := t.resumeTurn
	if attachResume == nil && !t.pumpReady {
		t.mu.Unlock()
		return false
	}
	t.mu.Unlock()

	st := t.Snapshot()
	if st.OwnerTrack != "" && st.OwnerTrack != TrackClaudeGo {
		return false
	}
	if st.Interrupted != nil {
		return false // INTERRUPTED 绝不自动回 RUNNING，只等 resume/dismiss/新消息。
	}

	isAdopt := false
	var item OutboxItem
	if attachResume != nil {
		// tier① attach 收养在跑回合：匹配 outbox 项（哪怕已是 running 状态），
		// 找不到匹配项时直接用 resumeTurn 观察一次。一次性消费，跳过重复 turn_start。
		isAdopt = true
		item = *attachResume
		for _, it := range st.Outbox {
			if (it.ItemID != "" && it.ItemID == attachResume.ItemID) ||
				(it.TurnID != "" && it.TurnID == attachResume.TurnID) {
				item = it
				break
			}
		}
	} else {
		itemIdx := nextQueuedOutboxIndex(st.Outbox)
		if itemIdx >= 0 {
			item = st.Outbox[itemIdx]
		}
		if itemIdx < 0 {
			if st.Phase == PhaseQueued && !st.Busy {
				_, _ = t.deps.Store.Update(func(s *PersistedState) {
					if s.Phase == PhaseQueued && !s.Busy {
						s.Phase = PhaseIdle
					}
				})
			}
			return false
		}
	}

	// 有活跃 :w: worker 时不进入 RUNNING，等 500ms 周期重查（PostMessage 同步入口已拦 409）。
	if t.activeWorkersCount() > 0 {
		return false
	}
	return t.runClaimedItem(pumpCtx, item, isAdopt)
}

// nextQueuedOutboxIndex 在 queued 项中选择下一条执行者：交互/goal 等非 schedule 类优先于 schedule 类（同类内保持 FIFO）。
// 只影响「哪一条先跑」，不改变单串行泵「同一时刻最多一个回合在跑」的不变量。
func nextQueuedOutboxIndex(outbox []OutboxItem) int {
	firstGoal := -1
	firstSchedule := -1
	for i, it := range outbox {
		if it.Status != "queued" {
			continue
		}
		src := effectiveItemSource(it)
		if isScheduleSource(src) {
			if firstSchedule < 0 {
				firstSchedule = i
			}
			continue
		}
		if normalizeItemSource(src) == "goal" || normalizeItemSource(src) == "goal_notice" {
			if firstGoal < 0 {
				firstGoal = i
			}
			continue
		}
		// interactive priority
		return i
	}
	if firstGoal >= 0 {
		return firstGoal
	}
	return firstSchedule
}

func (t *TurnController) runClaimedItem(pumpCtx context.Context, item OutboxItem, isAdopt bool) bool {
	itemCtx, cancel := context.WithCancelCause(pumpCtx)
	startedAt := t.nowFn()
	if isAdopt {
		if prev := t.Snapshot().Turn; prev != nil && !prev.StartedAt.IsZero() {
			startedAt = prev.StartedAt
		}
	}

	t.mu.Lock()
	if t.disposed || t.handingOff || t.turnRunning {
		t.mu.Unlock()
		cancel(context.Canceled)
		return false
	}
	t.turnRunning = true
	t.turnCancel = cancel
	t.currentTurnID = item.TurnID
	t.currentItemID = item.ItemID
	t.currentItemSource = effectiveItemSource(item)
	t.turnStartedAt = startedAt
	t.turnRunID = ""
	t.interruptRequested = false
	t.interruptMode = ""
	t.streamingText = ""
	t.inflight = make(map[string]string)
	t.mu.Unlock()

	defer func() {
		cancel(context.Canceled)
		t.mu.Lock()
		t.turnRunning = false
		t.turnCancel = nil
		t.currentTurnID = ""
		t.currentItemID = ""
		t.currentItemSource = ""
		t.turnRunID = ""
		t.interruptRequested = false
		t.interruptMode = ""
		t.streamingText = ""
		t.inflight = make(map[string]string)
		t.mu.Unlock()
	}()

	defer func() {
		t.mu.Lock()
		t.resumeTurn = nil // 一次性消费 attach 收养任务
		t.mu.Unlock()
	}()

	// BUDGET_CONTRACT_V1 开启时解析本回合生效预算（item.Budget 最高优先于 cfg.Budget），写入 OutboxItem 供 runner/持久化观测。
	if budget.Enabled() {
		cfgNow := turnNormalizeConfig(t.Snapshot().Config)
		mergedBudget, berr := resolveTurnBudget(item.Budget, cfgNow)
		if berr != nil {
			t.finalizeTurn(item, false, TurnRunResult{Status: "failed", NumTurns: 1, ErrText: berr.Error()}, berr, cfgNow, itemCtx)
			return true
		}
		item.Budget = mergedBudget
	}

	runner, err := t.ensureRunner(itemCtx)
	if err != nil {
		t.finalizeTurn(item, false, TurnRunResult{Status: "failed", NumTurns: 1, ErrText: err.Error()}, err, turnNormalizeConfig(t.Snapshot().Config), itemCtx)
		return true
	}

	_ = runner.SetPermissionMode(turnNormalizeConfig(t.Snapshot().Config).PermMode)
	t.syncAllowRules()

	if isAdopt {
		// Attach 收养观察：turn_start 在重启前已经广播过，这里绝不重发；保留原 Busy/Turn，
		// 直接调用 attached runner.RunTurn —— 契约约定 WP6 attached proxy 的 RunTurn 仅等待
		// 该 turnId 的终态结果回流，绝不向子进程重复投递用户消息。返回后走统一 finalizeTurn。
		res, runErr := t.runRunnerSafe(runner, itemCtx, item)
		t.finalizeTurn(item, true, res, runErr, turnNormalizeConfig(t.Snapshot().Config), itemCtx)
		return true
	}

	var (
		res     TurnRunResult
		runErr  error
		started atomic.Bool
	)

	attempt := 0
	for {
		release, admitErr := t.acquireAdmission(itemCtx)
		if admitErr != nil {
			if itemCtx.Err() != nil || pumpCtx.Err() != nil || t.isDisposed() {
				res = TurnRunResult{Status: "cancelled", NumTurns: 1, ErrText: admitErr.Error()}
				runErr = admitErr
				break
			}
			// admission 排队失败不残留 Host 占位：退避后重试。
			if !t.sleepCancelable(itemCtx, turnAdmitRetryWait) {
				res = TurnRunResult{Status: "cancelled", NumTurns: 1, ErrText: "cancelled while waiting admission"}
				runErr = itemCtx.Err()
				break
			}
			continue
		}

		runCtx := feishu.WithRCReserveHook(itemCtx, func(runID string) {
			// 防串轮：只处理当前仍在跑的同一 item，且绝不持外层 t.mu。
			t.mu.Lock()
			if !t.turnRunning || t.currentItemID != item.ItemID || t.handingOff || t.disposed {
				t.mu.Unlock()
				return
			}
			t.mu.Unlock()

			started.Store(true)
			now := t.nowFn()
			cfg := turnNormalizeConfig(t.Snapshot().Config)
			_, uerr := t.deps.Store.Update(func(s *PersistedState) {
				s.Busy = true
				s.Phase = PhaseRunning
				s.Interrupted = nil
				s.StreamingText = ""
				s.Turn = &TurnInfo{
					ID:           item.TurnID,
					RunID:        runID,
					StartedAt:    now,
					LastUserText: item.Text,
					Runner:       cfg.Executor,
					Budget:       item.Budget,
				}
				for i := range s.Outbox {
					if s.Outbox[i].ItemID == item.ItemID {
						s.Outbox[i].Status = "running"
					}
				}
			})
			if uerr != nil {
				t.logf("remotecontrol: persist turn_start failed: %v", uerr)
				return
			}
			t.mu.Lock()
			t.turnRunID = runID
			t.mu.Unlock()
			t.syncAllowRules()
			t.publish(MsgTurnStart, map[string]any{
				"turnId":    item.TurnID,
				"startedAt": now.UTC().Format(time.RFC3339),
				"model":     t.modelAliasFor(cfg),
			})
		})

		res, runErr = t.runRunnerSafe(runner, runCtx, item)
		if release != nil {
			release()
		}

		if errors.Is(runErr, feishu.ErrSessionBusy) && !started.Load() && itemCtx.Err() == nil && pumpCtx.Err() == nil {
			// 会话被旧接口/图节点占位：退回 queued，指数退避重试，绝不发 turn_start/error/turn_done。
			_, uerr := t.deps.Store.Update(func(s *PersistedState) {
				for i := range s.Outbox {
					if s.Outbox[i].ItemID == item.ItemID {
						s.Outbox[i].Status = "queued"
					}
				}
				s.Busy = false
				s.Turn = nil
				if s.Phase != PhaseInterrupted {
					s.Phase = PhaseQueued
				}
			})
			if uerr != nil {
				t.logf("remotecontrol: reset busy turn state failed: %v", uerr)
			}
			backoff := turnBusyBackoff(attempt)
			attempt++
			if !t.sleepCancelable(itemCtx, backoff) {
				res = TurnRunResult{Status: "cancelled", NumTurns: 1, ErrText: "interrupted by user"}
				runErr = itemCtx.Err()
				break
			}
			continue
		}
		break
	}

	t.finalizeTurn(item, started.Load(), res, runErr, turnNormalizeConfig(t.Snapshot().Config), itemCtx)
	return true
}

func (t *TurnController) runRunnerSafe(r Runner, ctx context.Context, item OutboxItem) (res TurnRunResult, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			res = TurnRunResult{Status: "failed", NumTurns: 1, ErrText: fmt.Sprintf("runner panic: %v", rec)}
			err = fmt.Errorf("runner panic: %v", rec)
		}
	}()
	return r.RunTurn(ctx, item)
}

// classifyControllerTerminal 计算 finalizeTurn 的终态归因与落盘/发布字段。
// CANCEL_REASON_V1 关闭时 100% 保留 legacy status/errText/needInterrupted 语义（LastTermination 仍尽力落盘）。
func classifyControllerTerminal(itemRunCtx context.Context, res TurnRunResult, runErr error) (status string, errText string, code termreason.Code, src string, flagOn bool) {
	flagOn = cancelReasonV1Enabled()
	status = strings.TrimSpace(res.Status)
	if status == "interrupted" {
		status = "cancelled"
	}
	if status == "" {
		switch {
		case runErr != nil && errors.Is(runErr, context.Canceled):
			status = "cancelled"
		case runErr != nil:
			status = "failed"
		default:
			status = "completed"
		}
	}
	errText = res.ErrText
	if errText == "" && runErr != nil {
		errText = runErr.Error()
	}

	termCancel := res.CancelReason
	switch termCancel {
	case CancelReasonUserInterrupt:
		termCancel = string(termreason.UserCancel)
	case "timeout":
		termCancel = string(termreason.TurnTimeout)
	}
	termStatus := status
	if res.CancelReason == CancelReasonUserInterrupt && status == "cancelled" && (itemRunCtx == nil || itemRunCtx.Err() == nil) {
		return "cancelled", orDefaultStr(errText, "interrupted by user"), termreason.UserCancel, termreason.DefaultSource(termreason.UserCancel), flagOn
	}

	if !flagOn {
		// flag off 下仅给 LastTermination 尽力填 code/source，不改 status/errText。
		_, c, s, _ := termreason.ClassifyTurnEnd(itemRunCtx, runErr, termreason.TerminalInfo{
			Status: termStatus, CancelReason: termCancel, ErrText: res.ErrText,
		})
		return status, errText, c, s, false
	}

	st2, code, src, m2 := termreason.ClassifyTurnEnd(itemRunCtx, runErr, termreason.TerminalInfo{
		Status:       termStatus,
		CancelReason: termCancel,
		ErrText:      res.ErrText,
	})
	if st2 != "" {
		status = st2
	}
	if m2 != "" {
		errText = m2
	}
	// runner 已给出具体 CancelSource（如预算 source=schedule/api_request）且 itemCtx 未被外部取消时保留之。
	if res.CancelSource != "" && code != "" && (itemRunCtx == nil || itemRunCtx.Err() == nil) {
		src = res.CancelSource
		if (code == termreason.TurnTimeout || code == termreason.WallTimeout) && res.ErrText != "" {
			errText = res.ErrText
		}
	}
	if code == termreason.UserCancel {
		if errText == "" || errText == string(termreason.UserCancel) {
			errText = "interrupted by user"
		}
		src = orDefaultStr(src, termreason.DefaultSource(termreason.UserCancel))
	}
	if status == "completed" {
		// 终态先行保护：completed 不携带取消/错误归因。
		code = ""
		src = ""
		errText = ""
	} else if errText == "" {
		if status == "cancelled" {
			errText = string(orDefaultCode(code, termreason.ParentCancel))
		} else {
			errText = "turn failed"
		}
	}
	return status, errText, code, src, true
}

func orDefaultStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func orDefaultCode(c, def termreason.Code) termreason.Code {
	if c == "" {
		return def
	}
	return c
}

func numTurnsClamped(n int) int {
	if n < 1 {
		return 1
	}
	return n
}

func (t *TurnController) finalizeTurn(item OutboxItem, started bool, res TurnRunResult, runErr error, cfg SessionConfig, itemRunCtx context.Context) {
	// Dispose 期间不打断持久状态：保留 busy=true/phase=running 让下次启动 WP5 RestoreAll 档②
	// 写 server_restart interrupted，而不是在这里假装修复成干净退出。
	if t.isDisposed() {
		return
	}

	t.mu.Lock()
	interruptReq := t.interruptRequested
	interruptMode := t.interruptMode
	turnStartedAt := t.turnStartedAt
	var inflight []string
	for _, name := range t.inflight {
		inflight = append(inflight, name)
	}
	if inflight == nil {
		inflight = []string{}
	}
	t.mu.Unlock()

	status, errText, termCode, termSrc, flagOn := classifyControllerTerminal(itemRunCtx, res, runErr)
	cancelReasonStr := ""
	if termCode != "" {
		cancelReasonStr = string(termCode)
	}

	isInterruptAndSend := interruptReq && interruptMode == "interrupt-and-send"
	needInterrupted := status == "cancelled" && interruptReq && !isInterruptAndSend
	if flagOn {
		// CANCEL_REASON_V1：只有 user_cancel 才写 InterruptedInfo / PhaseInterrupted / interrupted 卡；
		// 超时、drain、parent_cancel 等一律 PhaseIdle，绝不伪造 user_interrupt。
		needInterrupted = status == "cancelled" && termCode == termreason.UserCancel && !isInterruptAndSend && (interruptReq || itemRunCtx == nil || itemRunCtx.Err() != nil)
	}

	// steer 回收：未被引擎消费的注入放回 outbox 队首（同 messageId 幂等去重）。
	var leftovers []OutboxItem
	if t.steerSM != nil && !t.isHandingOff() {
		reclaimed := t.steerSM.ReclaimSteer(t.sessionID)
		for _, l := range reclaimed {
			txt := strings.TrimSpace(l.Text)
			if txt == "" {
				continue
			}
			leftovers = append(leftovers, OutboxItem{
				ItemID:     turnRandID("it"),
				TurnID:     turnRandID("turn"),
				Text:       l.Text,
				MessageID:  l.MessageID,
				EnqueuedAt: t.nowFn(),
				Status:     "queued",
			})
		}
	}

	now := t.nowFn()
	var (
		appliedCfg           *SessionConfig
		rebuildAfterPending  bool
		syncSpecAfterPending bool
		requeued             []OutboxItem
		skipUpdate           bool
	)

	_, uerr := t.deps.Store.Update(func(s *PersistedState) {
		// Handoff 已改 ownerTrack：不覆盖新轨道状态，不动 Handoff 移出后的 Outbox。
		if s.OwnerTrack != "" && s.OwnerTrack != TrackClaudeGo {
			skipUpdate = true
			return
		}
		nowOutbox := make([]OutboxItem, 0, len(s.Outbox)+len(leftovers))
		existingMsgIDs := make(map[string]bool, len(s.Outbox))
		for _, it := range s.Outbox {
			if it.ItemID == item.ItemID {
				continue // 已开始的回合不重放，完成后移除。
			}
			if it.MessageID != "" {
				existingMsgIDs[it.MessageID] = true
			}
			nowOutbox = append(nowOutbox, it)
		}
		dedupLeftovers := make([]OutboxItem, 0, len(leftovers))
		seenBatch := make(map[string]bool, len(leftovers))
		for _, li := range leftovers {
			if li.MessageID != "" && (existingMsgIDs[li.MessageID] || seenBatch[li.MessageID]) {
				continue
			}
			if li.MessageID != "" {
				seenBatch[li.MessageID] = true
			}
			dedupLeftovers = append(dedupLeftovers, li)
		}
		// 原顺序放在队首：Steer 回收晚到但优先级高于尚未开始的后排消息？保持在现有排队项之前，
		// 与被抢占时的队首语义一致，且不复制。
		s.Outbox = append(dedupLeftovers, nowOutbox...)
		requeued = append([]OutboxItem(nil), dedupLeftovers...)

		// TurnKeys 状态收尾（按 turnKey 或 itemId 定位）。
		ts := turnStatusForKey(status)
		if item.TurnKey != "" {
			if rec, ok := s.TurnKeys[item.TurnKey]; ok && rec.ItemID == item.ItemID {
				rec.Status = ts
				rec.UpdatedAt = now
				s.TurnKeys[item.TurnKey] = rec
			}
		} else {
			for k, rec := range s.TurnKeys {
				if rec.ItemID == item.ItemID {
					rec.Status = ts
					rec.UpdatedAt = now
					s.TurnKeys[k] = rec
				}
			}
		}

		s.Busy = false
		s.Turn = nil
		s.StreamingText = ""
		s.Activity.Busy = false
		// 回合内任务（如 Dynamic Workflow）若仍未收尾，随回合结束标记 stopped，避免幽灵 running。
		if len(s.Activity.Tasks) > 0 {
			termStatus := "stopped"
			if status == "completed" {
				termStatus = "completed"
			}
			MarkRunningTasksTerminal(s, termStatus, now.UnixMilli())
		}
		if s.RCContractVersion < RCContractVersion {
			s.RCContractVersion = RCContractVersion
		}
		lt := &TerminationInfo{
			TurnID:       item.TurnID,
			TurnKey:      item.TurnKey,
			Status:       status,
			CancelReason: cancelReasonStr,
			CancelSource: termSrc,
			Error:        errText,
			Budget:       item.Budget,
			NumTurns:     numTurnsClamped(res.NumTurns),
			FinishedAt:   now,
		}
		if status == "completed" {
			lt.Error = ""
		}
		s.LastTermination = lt
		if needInterrupted {
			inf := &InterruptedInfo{
				Reason:        "user_interrupt",
				TurnID:        item.TurnID,
				TurnStartedAt: turnStartedAt,
				LastUserText:  item.Text,
				Inflight:      inflight,
			}
			if flagOn {
				inf.CancelReason = cancelReasonStr
			}
			s.Interrupted = inf
			s.Phase = PhaseInterrupted
		} else {
			if isInterruptAndSend || flagOn {
				s.Interrupted = nil
			}
			s.Phase = PhaseIdle
		}

		// 回合边界应用 pendingConfig。
		if s.PendingConfig != nil {
			prev := turnNormalizeConfig(s.Config)
			next := turnNormalizeConfig(*s.PendingConfig)
			s.Config = next
			s.PendingConfig = nil
			if next.Model != prev.Model || next.Executor != prev.Executor || next.RunnerMode != prev.RunnerMode || next.Cwd != prev.Cwd {
				rebuildAfterPending = true
			}
			if next.Model != prev.Model || next.Cwd != prev.Cwd || rcToolConfigChanged(prev, next) {
				syncSpecAfterPending = true
			}
			cp := next
			appliedCfg = &cp
		}
		_ = started
	})
	if uerr != nil {
		t.logf("remotecontrol: finalize turn persist failed: %v", uerr)
		return
	}
	if skipUpdate {
		return
	}

	// 持久化已全部完成：下面才发布 canonical 帧。
	if appliedCfg != nil {
		t.applyRuntimeConfig(context.Background(), *appliedCfg, rebuildAfterPending)
		if syncSpecAfterPending || budget.Enabled() {
			t.syncSpecConfig(*appliedCfg)
		}
		t.publish(MsgConfigApplied, map[string]any{
			"config":       *appliedCfg,
			"permMode":     appliedCfg.PermMode,
			"model":        appliedCfg.Model,
			"runnerMode":   appliedCfg.RunnerMode,
			"executor":     appliedCfg.Executor,
			"toolProfile":  appliedCfg.ToolProfile,
			"allowedTools": appliedCfg.AllowedTools,
			"agentName":    appliedCfg.AgentName,
		})
	}

	if status == "completed" {
		text := res.Reply
		if strings.TrimSpace(text) == "" {
			text = "(无回复内容)"
		}
		t.publish(MsgAssistantMessage, map[string]any{
			"turnId": item.TurnID,
			"text":   text,
			"content": []map[string]any{
				{"type": "text", "text": text},
			},
		})
	}

	numTurns := numTurnsClamped(res.NumTurns)
	doneText := res.Reply
	if doneText == "" && status == "failed" {
		doneText = errText
	}
	doneFields := map[string]any{
		"turnId":   item.TurnID,
		"status":   status,
		"text":     doneText,
		"numTurns": numTurns,
	}
	if status == "cancelled" {
		doneFields["cancelled"] = true
	}
	if flagOn {
		if cancelReasonStr != "" {
			doneFields["cancelReason"] = cancelReasonStr
			if termSrc != "" {
				doneFields["cancelSource"] = termSrc
			}
		}
		if item.TurnKey != "" {
			doneFields["turnKey"] = item.TurnKey
		}
	}
	if status == "failed" || (flagOn && status == "cancelled") {
		errOut := errText
		if errOut == "" {
			if status == "failed" {
				errOut = "turn failed"
			} else {
				errOut = "cancelled"
			}
		}
		doneFields["error"] = errOut
	}
	if res.InputTokens > 0 || res.OutputTokens > 0 {
		doneFields["inputTokens"] = res.InputTokens
		doneFields["outputTokens"] = res.OutputTokens
	}
	// Goal v1 §5.6 turn_done additive fields (omitempty semantics via conditionals).
	source := effectiveItemSource(item)
	if source != "" && source != "interactive" {
		doneFields["source"] = source
	}
	if item.TurnKey != "" {
		doneFields["turn_key"] = item.TurnKey
	}
	if status == "completed" {
		doneFields["terminal_reason"] = "completed"
	} else if status == "cancelled" {
		doneFields["terminal_reason"] = firstNonEmptyStr(cancelReasonStr, "cancelled")
	} else if status == "failed" {
		doneFields["terminal_reason"] = "api_error"
	}
	if status == "failed" {
		doneFields["upstream_failure"] = buildUpstreamFailureField(errText)
	}
	t.publish(MsgTurnDone, doneFields)

	if t.deps.OnTurnSettled != nil {
		outcome := "completed"
		switch status {
		case "cancelled":
			if termSrc == "handoff" || cancelReasonStr == "handoff" || cancelReasonStr == string(termreason.ParentCancel) {
				outcome = "handoff_cancel"
			} else if termCode == termreason.UserCancel || interruptReq {
				outcome = "user_abort"
			} else {
				outcome = "goal_cancel"
			}
		case "failed":
			outcome = "error"
		}
		modelCalls := numTurns
		if modelCalls <= 0 && (res.InputTokens > 0 || res.OutputTokens > 0) {
			modelCalls = 1
		}
		summary := TurnSettledSummary{
			SessionID:      t.sessionID,
			TurnID:         item.TurnID,
			TurnKey:        item.TurnKey,
			Source:         source,
			Status:         status,
			Outcome:        outcome,
			TerminalReason: firstNonEmptyStr(cancelReasonStr, status),
			Error:          errText,
			CancelReason:   cancelReasonStr,
			CancelSource:   termSrc,
			ModelCalls:     modelCalls,
			InputTokens:    int64(res.InputTokens),
			OutputTokens:   int64(res.OutputTokens),
			ToolCalls:      res.ToolCalls,
			ToolDigest:     res.ToolDigest,
		}
		t.deps.OnTurnSettled(summary)
	}

	if needInterrupted {
		infFields := map[string]any{
			"reason":        "user_interrupt",
			"turnId":        item.TurnID,
			"turnStartedAt": turnStartedAt.UTC().Format(time.RFC3339),
			"lastUserText":  item.Text,
			"inflight":      inflight,
		}
		if flagOn && cancelReasonStr != "" {
			infFields["cancelReason"] = cancelReasonStr
		}
		t.publish(MsgInterrupted, infFields)
		t.publish(MsgTurnInterruptAck, map[string]any{
			"turnId": item.TurnID,
			"mode":   "stop",
		})
	} else if isInterruptAndSend {
		t.publish(MsgTurnInterruptAck, map[string]any{
			"turnId": item.TurnID,
			"mode":   "interrupt-and-send",
		})
	}

	for _, li := range requeued {
		t.publish(MsgInjectAccepted, map[string]any{
			"messageId": li.MessageID,
			"itemId":    li.ItemID,
			"turnId":    li.TurnID,
			"text":      li.Text,
			"mode":      "steer",
			"requeued":  true,
		})
	}

	t.wakePump()
}

// ---------------------------------------------------------------------------
// Runner 构建与帧回调
// ---------------------------------------------------------------------------

func (t *TurnController) ensureRunner(ctx context.Context) (Runner, error) {
	t.runnerMu.Lock()
	defer t.runnerMu.Unlock()

	t.mu.Lock()
	if t.disposed {
		t.mu.Unlock()
		return nil, errors.New("remotecontrol: turn controller disposed")
	}
	if t.runner != nil {
		r := t.runner
		t.mu.Unlock()
		return r, nil
	}
	testRunner := t.runnerForTest
	attachMeta := t.attachMeta
	resumeTurn := t.resumeTurn
	t.mu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	cfg := turnNormalizeConfig(t.Snapshot().Config)

	var (
		r   Runner
		err error
	)
	if testRunner != nil {
		r = testRunner
	} else {
		attach := attachMeta != nil
		factory, ferr := lookupRunnerFactory(cfg, attach)
		if ferr != nil {
			return nil, ferr
		}
		rdeps := RunnerDeps{
			SessionID:     t.sessionID,
			Store:         t.deps.Store,
			Bus:           t.deps.Bus,
			Broker:        t.deps.Broker,
			SM:            t.deps.SM,
			Host:          t.sessionHost(),
			BridgeURL:     t.deps.BridgeURL,
			BridgeTokenFn: t.deps.BridgeTokenFn,
			BinaryPath:    t.deps.BinaryPath,
			InstanceID:    t.deps.InstanceID,
			AttachMeta:    attachMeta,
			ResumeTurn:    resumeTurn,
			Emit:          t.emitRunnerFrame,
			Logf:          t.deps.Logf,
		}
		r, err = factory(rdeps, cfg)
		if err != nil {
			return nil, err
		}
	}
	if err := r.Start(ctx); err != nil {
		return nil, fmt.Errorf("remotecontrol: start runner: %w", err)
	}

	t.mu.Lock()
	if t.disposed {
		t.mu.Unlock()
		_ = r.Dispose(context.Background(), false)
		return nil, errors.New("remotecontrol: turn controller disposed")
	}
	t.runner = r
	t.runnerCfg = cfg
	t.runnerStarted = true
	t.mu.Unlock()

	st, lerr := t.deps.Store.Load()
	if lerr == nil && st != nil {
		info := r.Health()
		_, _ = t.deps.Store.Update(func(s *PersistedState) {
			s.Runner = info
		})
	}
	return r, nil
}

func (t *TurnController) currentRunner() Runner {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.runner
}

// emitRunnerFrame 供 Runner 通过 deps.Emit 发出流式过程帧：补 turnId、跟踪 streamingText 与在飞工具。
func (t *TurnController) emitRunnerFrame(msgType string, fields map[string]any) Frame {
	if fields == nil {
		fields = map[string]any{}
	}
	t.mu.Lock()
	if _, ok := fields["turnId"]; !ok && t.currentTurnID != "" {
		fields["turnId"] = t.currentTurnID
	}
	switch msgType {
	case MsgTextDelta:
		if txt, ok := fields["text"].(string); ok {
			t.streamingText += txt
		}
	case MsgToolStart:
		id, _ := fields["toolUseId"].(string)
		name, _ := fields["name"].(string)
		if id == "" {
			id = name
		}
		if id != "" {
			if t.inflight == nil {
				t.inflight = make(map[string]string)
			}
			t.inflight[id] = name
		}
	case MsgToolDone:
		id, _ := fields["toolUseId"].(string)
		if id == "" {
			id, _ = fields["name"].(string)
		}
		delete(t.inflight, id)
	}
	t.mu.Unlock()
	if isTaskFrameType(msgType) && t.deps.Store != nil {
		nowMs := t.nowFn().UnixMilli()
		_, _ = t.deps.Store.Update(func(s *PersistedState) {
			ApplyTaskFrameToState(s, msgType, fields, nowMs)
			s.Activity.Busy = s.Busy
		})
	}
	return t.publish(msgType, fields)
}

func (t *TurnController) publish(msgType string, fields map[string]any) Frame {
	if t.deps.Bus == nil {
		return Frame{Type: msgType, Msg: fields, At: t.nowFn()}
	}
	f, err := t.deps.Bus.Publish(msgType, fields)
	if err != nil {
		t.logf("remotecontrol: publish %s failed: %v", msgType, err)
		return Frame{Type: msgType, Msg: fields, At: t.nowFn()}
	}
	return f
}

// ---------------------------------------------------------------------------
// admission / workers / worker guard
// ---------------------------------------------------------------------------

func (t *TurnController) acquireAdmission(ctx context.Context) (func(), error) {
	if t.admissionHook != nil {
		return t.admissionHook(ctx)
	}
	if t.deps.SM == nil {
		return nil, nil
	}
	admit := t.deps.SM.WorkerAdmit()
	if admit == nil || !admit.Config().Enabled {
		return nil, nil
	}
	// 注意：admission.Controller 的 byWorker 只按 req.WorkerID 索引，若所有会话都用
	// "rc-main" 会共用同一个 Lease 指针并互相提前释放。用带 sessionID 的唯一 WorkerID
	// 隔离（仍保留 "rc-main" 前缀便于检索）。
	workerID := "rc-main:" + t.sessionID
	lease, err := admit.Request(ctx, admission.Request{
		SessionID: t.sessionID,
		WorkerID:  workerID,
		Kind:      "turn",
	})
	if err != nil {
		return nil, err
	}
	if lease == nil {
		return nil, nil
	}
	return lease.Release, nil
}

func (t *TurnController) activeWorkersCount() int {
	if t.activeWorkersFn != nil {
		return t.activeWorkersFn(t.sessionID)
	}
	n := 0
	if t.deps.WorkersActive != nil {
		n = t.deps.WorkersActive(t.sessionID)
	}
	if t.deps.SM != nil {
		if ws, err := t.deps.SM.ListWorkers(t.sessionID); err == nil && len(ws) > 0 {
			routerActive := 0
			for _, w := range ws {
				// 非终态 worker（running/queued/waiting_*/idle 且未 stopped）都视为活跃，
				// 与 Router 的 !w.Stopped() 口径一致：空闲 worker 仍在接消息。
				if w.State != "stopped" {
					routerActive++
				}
			}
			if routerActive > n {
				n = routerActive
			}
		}
	}
	return n
}

// turnWorkerGuards 按 *SessionManager 共享同一个 SetWorkerExternalGuard 槽位（引用计数），
// 防止多会话 TurnController 互相覆盖或提前清掉别的会话的互斥钩子。
var turnWorkerGuards = struct {
	sync.Mutex
	bySM map[*feishu.SessionManager]map[string]int
}{bySM: make(map[*feishu.SessionManager]map[string]int)}

func (t *TurnController) retainWorkerGuard() {
	if t.deps.SM == nil {
		return
	}
	t.mu.Lock()
	if t.guardHeld {
		t.mu.Unlock()
		return
	}
	t.guardHeld = true
	t.mu.Unlock()

	sm := t.deps.SM
	sid := t.sessionID
	turnWorkerGuards.Lock()
	refs := turnWorkerGuards.bySM[sm]
	if refs == nil {
		refs = make(map[string]int)
		turnWorkerGuards.bySM[sm] = refs
		sm.SetWorkerExternalGuard(func(sessionID string) error {
			turnWorkerGuards.Lock()
			n := turnWorkerGuards.bySM[sm][sessionID]
			turnWorkerGuards.Unlock()
			if n > 0 {
				return fmt.Errorf("rc_mode_exclusive: session %s is owned by Remote Control track", sessionID)
			}
			return nil
		})
	}
	refs[sid]++
	turnWorkerGuards.Unlock()
}

func (t *TurnController) releaseWorkerGuard() {
	t.mu.Lock()
	if !t.guardHeld {
		t.mu.Unlock()
		return
	}
	t.guardHeld = false
	t.mu.Unlock()

	sm := t.deps.SM
	if sm == nil {
		return
	}
	sid := t.sessionID
	turnWorkerGuards.Lock()
	defer turnWorkerGuards.Unlock()
	refs := turnWorkerGuards.bySM[sm]
	if refs == nil {
		return
	}
	if n := refs[sid]; n <= 1 {
		delete(refs, sid)
	} else {
		refs[sid] = n - 1
	}
	if len(refs) == 0 {
		sm.SetWorkerExternalGuard(nil)
		delete(turnWorkerGuards.bySM, sm)
	}
}

// ---------------------------------------------------------------------------
// 内部小工具
// ---------------------------------------------------------------------------

func (t *TurnController) modelAliasFor(cfg SessionConfig) string {
	if cfg.Model != "" {
		return cfg.Model
	}
	if t.deps.SM != nil {
		if m := t.deps.SM.SessionModelAlias(t.sessionID); m != "" {
			return m
		}
	}
	return ""
}

func (t *TurnController) sleepCancelable(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.stopCh:
		return false
	case <-timer.C:
		return true
	}
}

func (t *TurnController) isTurnRunning() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.turnRunning
}

func (t *TurnController) isBusy() bool {
	if t.isTurnRunning() {
		return true
	}
	return t.Snapshot().Busy
}

func (t *TurnController) isDisposed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.disposed
}

func (t *TurnController) isHandingOff() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.handingOff
}

func turnBusyBackoff(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 4 {
		attempt = 4
	}
	d := turnBusyBackoffBase << uint(attempt)
	if d > turnBusyBackoffMax {
		return turnBusyBackoffMax
	}
	return d
}

func turnStatusForKey(status string) string {
	switch status {
	case "completed":
		return "done"
	case "cancelled":
		return "cancelled"
	default:
		return "failed"
	}
}

func turnPruneTurnKeys(m map[string]TurnKeyRecord, now time.Time) {
	cutoff := now.Add(-turnKeyTTL)
	for k, rec := range m {
		if !rec.UpdatedAt.IsZero() && rec.UpdatedAt.Before(cutoff) {
			delete(m, k)
		}
	}
	if len(m) <= turnMaxTurnKeys {
		return
	}
	type entry struct {
		key string
		at  time.Time
	}
	list := make([]entry, 0, len(m))
	for k, rec := range m {
		list = append(list, entry{key: k, at: rec.UpdatedAt})
	}
	// 淘汰最旧的 (len - max) 个：O(n*excess) 对部分淘汰很小，但这里直接插入排序 n<=n，
	// 简单起见选最小 excess 次 O(n)。
	excess := len(m) - turnMaxTurnKeys
	for i := 0; i < excess; i++ {
		minIdx := i
		for j := i + 1; j < len(list); j++ {
			if list[j].at.Before(list[minIdx].at) {
				minIdx = j
			}
		}
		list[i], list[minIdx] = list[minIdx], list[i]
	}
	for i := 0; i < excess; i++ {
		delete(m, list[i].key)
	}
}

func turnRandID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func turnPreviewText(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return string(r[:maxRunes]) + "…"
}

func turnIDOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// buildUpstreamFailureField renders a lightweight upstream_failure object for
// the turn_done event (full classification happens in pkg/goal).
func buildUpstreamFailureField(errText string) map[string]any {
	lower := strings.ToLower(errText)
	kind := "unknown"
	status := 0
	switch {
	case strings.Contains(lower, "429") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many requests"):
		kind, status = "rate_limited", 429
	case strings.Contains(lower, "usage limit") || strings.Contains(lower, "quota"):
		kind = "usage_limit"
	case strings.Contains(lower, "billing") || strings.Contains(lower, "balance") || strings.Contains(lower, "402"):
		kind, status = "billing", 402
	case strings.Contains(lower, "401") || strings.Contains(lower, "unauthorized") || strings.Contains(lower, "auth"):
		kind, status = "auth", 401
	case strings.Contains(lower, "context") || strings.Contains(lower, "too long") || strings.Contains(lower, "413"):
		kind = "context_limit"
	case strings.Contains(lower, "529") || strings.Contains(lower, "overloaded"):
		kind, status = "overloaded", 529
	case strings.Contains(lower, "eof") || strings.Contains(lower, "timeout") || strings.Contains(lower, "reset"):
		kind = "network"
	}
	out := map[string]any{"kind": kind, "message": errText}
	if status > 0 {
		out["http_status"] = status
	}
	return out
}
