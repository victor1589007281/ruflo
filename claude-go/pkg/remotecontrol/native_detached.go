package remotecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/engine"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/statestore"
	"github.com/anthropic/claude-go/pkg/termreason"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// native_detached.go — supervisor --kind native 内嵌 SessionManager 执行器与动态 bridge 审批桥。

type detachedBridgeInteractor struct {
	sessionID    string
	getBridgeURL func() string
	getToken     func() string
	logf         func(string, ...any)
	maxBudget    time.Duration // <=0 默认 3min（测试可缩短）
}

var _ tool.Interactor = (*detachedBridgeInteractor)(nil)

func detachedNormURL(u string) string {
	return strings.TrimRight(strings.TrimSpace(u), "/")
}

func (d *detachedBridgeInteractor) budget() time.Duration {
	if d.maxBudget > 0 {
		return d.maxBudget
	}
	return 3 * time.Minute
}

func (d *detachedBridgeInteractor) currentURL() string {
	if d.getBridgeURL == nil {
		return ""
	}
	return detachedNormURL(d.getBridgeURL())
}

func (d *detachedBridgeInteractor) currentToken() string {
	if d.getToken == nil {
		return ""
	}
	return strings.TrimSpace(d.getToken())
}

// callWithDynamicURL 用当前最新 bridgeURL 调 NewHTTPInteractor 执行一次调用；
// 若底层内部桥长轮询卡在旧 URL 的重试循环里，watcher 发现 URL 变化会 cancel 本次调用立即换 URL 重建。
func (d *detachedBridgeInteractor) callWithDynamicURL(ctx context.Context, fn func(context.Context, tool.Interactor) (any, error)) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	budget := d.budget()
	deadline := time.Now().Add(budget)
	backoff := 200 * time.Millisecond
	var lastErr error

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, context.DeadlineExceeded
		}
		curURL := d.currentURL()
		curTok := d.currentToken()
		if curURL == "" {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(200 * time.Millisecond):
				continue
			}
		}

		callCtx, cancel := context.WithCancel(ctx)
		stopWatch := make(chan struct{})
		watchDone := make(chan struct{})
		go func(wantURL string) {
			defer close(watchDone)
			t := time.NewTicker(150 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-stopWatch:
					return
				case <-callCtx.Done():
					return
				case <-t.C:
					if d.currentURL() != wantURL {
						cancel()
						return
					}
				}
			}
		}(curURL)

		res, err := fn(callCtx, NewHTTPInteractor(curURL, d.sessionID, curTok))
		close(stopWatch)
		cancel()
		<-watchDone

		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil {
			return res, nil
		}
		lastErr = err

		urlChanged := d.currentURL() != curURL
		wait := backoff
		if urlChanged {
			wait = 50 * time.Millisecond
		}
		if remaining := time.Until(deadline); remaining <= 0 {
			return nil, lastErr
		} else if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		if !urlChanged {
			backoff *= 2
			if backoff > 2*time.Second {
				backoff = 2 * time.Second
			}
		} else {
			backoff = 200 * time.Millisecond
		}
	}
}

func (d *detachedBridgeInteractor) Approve(ctx context.Context, req tool.ApprovalRequest) (tool.ApprovalDecision, error) {
	if req.SessionID == "" {
		req.SessionID = d.sessionID
	}
	if req.RequestID == "" {
		req.RequestID = cliNewUUID()
	}
	v, err := d.callWithDynamicURL(ctx, func(callCtx context.Context, it tool.Interactor) (any, error) {
		return it.Approve(callCtx, req)
	})
	if err != nil {
		return tool.ApprovalDecision{Allow: false, Message: cliSanitizeLogLine(err.Error())}, err
	}
	dec, ok := v.(tool.ApprovalDecision)
	if !ok {
		return tool.ApprovalDecision{Allow: false, Message: "unexpected approval result"}, nil
	}
	return dec, nil
}

func (d *detachedBridgeInteractor) Ask(ctx context.Context, req tool.AskRequest) (tool.AskDecision, error) {
	if req.SessionID == "" {
		req.SessionID = d.sessionID
	}
	if req.RequestID == "" {
		req.RequestID = cliNewUUID()
	}
	v, err := d.callWithDynamicURL(ctx, func(callCtx context.Context, it tool.Interactor) (any, error) {
		return it.Ask(callCtx, req)
	})
	if err != nil {
		return tool.AskDecision{Cancelled: true, Message: cliSanitizeLogLine(err.Error())}, err
	}
	dec, ok := v.(tool.AskDecision)
	if !ok {
		return tool.AskDecision{Cancelled: true, Message: "unexpected ask result"}, nil
	}
	return dec, nil
}

// detachedAllowChecker 用 allowRules 实现 tool.ConfirmationChecker（IsConfirmed 入参粒度匹配）。
type detachedAllowChecker struct {
	getRules func() []AllowRule
	rules    []AllowRule
}

func (c detachedAllowChecker) IsConfirmed(toolName string, input json.RawMessage) bool {
	var rules []AllowRule
	if c.getRules != nil {
		rules = c.getRules()
	} else {
		rules = c.rules
	}
	for _, r := range rules {
		if MatchAllowRuleValue(r, toolName, input) {
			return true
		}
	}
	return false
}

type detachedNativeHostOpts struct {
	sessionID     string
	stateDir      string
	configPath    string
	client        *api.Client
	clientFactory func(baseURL, apiKey, model string) *api.Client
	logf          func(string, ...any)
}

type detachedNativeHost struct {
	sessionID     string
	stateDir      string
	configPath    string
	client        *api.Client
	clientFactory func(baseURL, apiKey, model string) *api.Client
	logf          func(string, ...any)

	mu                sync.Mutex
	sm                *feishu.SessionManager
	botCfg            *feishu.BotConfig
	model             string
	permMode          string
	initDone          bool
	activeTurn        string
	activeRunID       string
	cancelTurn        context.CancelCauseFunc
	cancelLocalReason string // 本地 Interrupt 触发的 legacy 原因码（mu 保护）
}

func detachedNewNativeHost(opts detachedNativeHostOpts) *detachedNativeHost {
	lf := opts.logf
	if lf == nil {
		lf = func(string, ...any) {}
	}
	return &detachedNativeHost{
		sessionID:     opts.sessionID,
		stateDir:      opts.stateDir,
		configPath:    opts.configPath,
		client:        opts.client,
		clientFactory: opts.clientFactory,
		logf:          lf,
	}
}

// detachedLoadSessionStateFile 只读 state.json（绝不 NewStateStore，避免与 serve 共享写 state.json/ndjson）。
func detachedLoadSessionStateFile(stateDir, sid string) (*PersistedState, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, sid+".state.json"))
	if err != nil {
		return nil, err
	}
	var st PersistedState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, err
	}
	sanitizePersistedBudgets(&st)
	return &st, nil
}

func (h *detachedNativeHost) initialSessionConfig() SessionConfig {
	st, err := detachedLoadSessionStateFile(h.stateDir, h.sessionID)
	if err != nil || st == nil {
		return SessionConfig{}
	}
	return st.Config
}

func (h *detachedNativeHost) ensureInit() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sm != nil {
		return nil
	}
	cfg := h.initialSessionConfig()
	permMode := strings.TrimSpace(h.permMode)
	if permMode == "" {
		permMode = strings.TrimSpace(cfg.PermMode)
	}
	if permMode == "" {
		permMode = "default"
	}
	cwd := strings.TrimSpace(cfg.Cwd)
	if cwd == "" {
		cwd = cliDefaultCwd
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		if wd, werr := os.Getwd(); werr == nil {
			cwd = wd
		}
	}
	model := strings.TrimSpace(h.model)
	if model == "" {
		model = strings.TrimSpace(cfg.Model)
	}
	if model == "" {
		model = cliDefaultModel
	}

	botCfg := feishu.DefaultBotConfig()
	if h.configPath != "" {
		if jc, err := feishu.LoadJSONConfig(h.configPath); err == nil && jc != nil {
			jc.ApplyToBot(botCfg)
		} else if err != nil {
			h.logf("remotecontrol: load --config failed (%s): %s", h.configPath, cliSanitizeLogLine(err.Error()))
		}
	}
	// supervisor 内不强制拉起外部 MCP server 子进程。
	botCfg.MCPServers = nil
	botCfg.Cwd = cwd
	botCfg.StateDir = filepath.Join(h.stateDir, "detached-sm", h.sessionID)
	if err := os.MkdirAll(botCfg.StateDir, 0700); err != nil {
		return err
	}
	_ = os.Chmod(botCfg.StateDir, 0700)
	botCfg.MaxSessions = 4
	botCfg.EnableFrontierOptimizations = false
	botCfg.PermissionMode = permMode

	if h.client == nil {
		gw := strings.TrimRight(strings.TrimSpace(os.Getenv("CLAUDE_GO_LLM_GATEWAY")), "/")
		if gw == "" {
			gw = cliDefaultGateway
		}
		if !strings.HasSuffix(gw, "/v1") {
			gw += "/v1"
		}
		apiKey := os.Getenv("ANTHROPIC_API_KEY")
		if apiKey == "" {
			apiKey = "local"
		}
		if h.clientFactory != nil {
			h.client = h.clientFactory(gw, apiKey, model)
		} else {
			h.client = api.NewClient(gw, apiKey, model)
		}
		if h.client != nil {
			h.client.Protocol = api.ProtocolAnthropic
			h.client.Tag = "rc-native-detached"
		}
	}
	if h.client == nil {
		return errors.New("remotecontrol: native detached api client unavailable")
	}

	h.sm = feishu.NewSessionManager(botCfg, h.client, nil, nil, nil, nil, nil, nil, nil, nil, feishu.WithStateStore(statestore.NewMemStore()))
	h.botCfg = botCfg
	h.model = model
	h.permMode = permMode
	h.initDone = true
	return nil
}

func (h *detachedNativeHost) ensureSpec(cfg SessionConfig, ownerApp, ownerKey string) {
	host := h.sm.SessionHost()
	if host == nil {
		return
	}
	existing, err := host.Get(h.sessionID)
	if err == nil {
		next := existing
		if applyRCToolConfigToSpec(&next, cfg) {
			if eerr := host.Ensure(next); eerr != nil {
				h.logf("remotecontrol: native detached sync tool Spec failed: %s", cliSanitizeLogLine(eerr.Error()))
			}
		}
		return
	} else if !errors.Is(err, sessionapi.ErrNotFound) {
		return
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = h.model
	}
	cwd := cliCwdFor(SessionConfig{Cwd: cfg.Cwd})
	sp := sessionapi.Spec{
		ID:          h.sessionID,
		Name:        h.sessionID,
		ModelAlias:  model,
		Cwd:         cwd,
		ToolProfile: "coding",
		OwnerID:     ownerKey,
		App:         ownerApp,
	}
	applyRCToolConfigToSpec(&sp, cfg)
	expectedHash := sessionapi.SpecHash(sp)
	if ch, ok := host.(sessionapi.CreateIfAbsentResultHost); ok {
		_, err = ch.CreateIfAbsentWithResult(sp, expectedHash)
	} else {
		err = host.CreateIfAbsent(sp, expectedHash)
	}
	if err != nil && !errors.Is(err, sessionapi.ErrTemplateMismatch) {
		h.logf("remotecontrol: native detached CreateIfAbsent failed: %s", cliSanitizeLogLine(err.Error()))
	}
}

func (h *detachedNativeHost) RunTurn(ctx context.Context, item OutboxItem, cfg SessionConfig, ownerApp, ownerKey string, allowRules []AllowRule, getBridgeURL func() string, getToken func() string, emit func(string, map[string]any)) TurnRunResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := h.ensureInit(); err != nil {
		return TurnRunResult{Status: "failed", NumTurns: 0, ErrText: cliSanitizeLogLine(err.Error())}
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		h.mu.Lock()
		model = h.model
		h.mu.Unlock()
	}
	permMode := strings.TrimSpace(cfg.PermMode)
	if permMode == "" {
		h.mu.Lock()
		permMode = h.permMode
		h.mu.Unlock()
	}
	if permMode == "" {
		permMode = "default"
	}
	h.ensureSpec(cfg, ownerApp, ownerKey)

	var interactor tool.Interactor
	if getBridgeURL != nil {
		interactor = &detachedBridgeInteractor{
			sessionID:    h.sessionID,
			getBridgeURL: getBridgeURL,
			getToken:     getToken,
			logf:         h.logf,
		}
	}

	runCtx, cancel := context.WithCancelCause(ctx)
	h.mu.Lock()
	h.cancelTurn = cancel
	h.cancelLocalReason = ""
	h.activeTurn = item.TurnID
	if h.botCfg != nil {
		h.botCfg.PermissionMode = permMode
	}
	sm := h.sm
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.cancelTurn = nil
		h.cancelLocalReason = ""
		h.activeTurn = ""
		h.mu.Unlock()
		cancel(context.Canceled)
	}()

	if ownerApp != "" {
		runCtx = types.WithApp(runCtx, ownerApp)
	}
	if ownerKey != "" {
		runCtx = types.WithOwner(runCtx, ownerKey)
	}

	// 本回合预算合并（BUDGET_CONTRACT_V1 开启时 item.Budget 优先于 cfg.Budget）。
	turnBudget, berr := resolveTurnBudget(item.Budget, cfg)
	if berr != nil {
		return TurnRunResult{Status: "failed", NumTurns: 1, ErrText: cliSanitizeLogLine(berr.Error())}
	}
	eb := item.ExplicitBudget
	if err := validateExplicitTurnBudget(eb); err != nil {
		return TurnRunResult{Status: "failed", NumTurns: 1, ErrText: cliSanitizeLogLine(err.Error())}
	}

	ov := engine.RunOverrides{
		Model:                   model,
		AllowSubagentInteractor: cfg.SubagentApprovalOn(),
	}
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
	applyExplicitTurnBudgetRunOverrides(&ov, eb)
	if interactor != nil {
		ov.Interactor = interactor
	}
	checker := detachedAllowChecker{rules: allowRules}
	ov.Confirmation = checker
	pm := types.PermissionMode(permMode)
	if !types.ValidPermissionMode(pm) {
		pm = types.PermissionMode("default")
	}
	ov.PermModeOverride = &pm
	runCtx = engine.WithRunOverrides(runCtx, ov)

	// 预算墙钟（wallTimeoutSec）通过 WithTimeoutCause 传导，归因 turn_timeout。
	budgetCtx := runCtx
	cancelBudgetTimeout := func() {}
	if dur, tc := nativeTurnWallTimeout(turnBudget, eb); dur > 0 {
		budgetCtx, cancelBudgetTimeout = context.WithTimeoutCause(runCtx, dur, tc)
	}
	defer cancelBudgetTimeout()

	// run 级累计 token 预算闸门（不写引擎单次输出 maxTokens）。
	var budgetProbe runBudgetProbe
	restoreBudget := func() {}
	if limit, clear, apply := nativeExplicitTokenGate(eb); apply {
		if sm != nil {
			if sess := sm.Get(h.sessionID); sess != nil && sess.Engine != nil {
				restoreBudget, budgetProbe = replaceNativeRunBudget(sess.Engine, limit, clear)
				if clear {
					runMaxTokens = 0
				} else {
					runMaxTokens = limit
				}
			}
		}
	} else if budget.Enabled() && turnBudget != nil && sm != nil {
		if sess := sm.Get(h.sessionID); sess != nil && sess.Engine != nil {
			restoreBudget, budgetProbe = replaceNativeRunBudget(sess.Engine, runMaxTokens, true)
		}
	} else if runMaxTokens > 0 && sm != nil {
		if sess := sm.Get(h.sessionID); sess != nil && sess.Engine != nil {
			restoreBudget, budgetProbe = installNativeRunBudget(sess.Engine, runMaxTokens)
		}
	}
	defer restoreBudget()
	// 同 native.go：本回合预算/墙钟/token 闸门已由 detached runner 应用，标记 ctx
	// 让 ReserveAndRunStream 不重复解析或覆盖本回合覆盖项。
	if eb != nil || (budget.Enabled() && turnBudget != nil) {
		budgetCtx = feishu.MarkTurnBudgetApplied(budgetCtx)
	}

	blocks, promptText := nativeBuildPromptBlocks(item)
	var replyTextDelta strings.Builder
	emitFn := func(ev types.StreamEvent) {
		if ev.Kind == types.StreamEventDelta && !ev.IsThinking && ev.DeltaText != "" {
			replyTextDelta.WriteString(ev.DeltaText)
		}
		if emit == nil {
			return
		}
		switch ev.Kind {
		case types.StreamEventDelta:
			if ev.DeltaText == "" {
				return
			}
			mt := MsgTextDelta
			if ev.IsThinking {
				mt = MsgThinkingDelta
			}
			emit(mt, map[string]any{"turnId": item.TurnID, "text": ev.DeltaText})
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
					fields["input"] = raw
				}
			} else {
				fields["input"] = map[string]any{}
			}
			emit(MsgToolStart, fields)
		case types.StreamEventToolDone:
			content := nativeTruncateUTF8(ev.ToolResult, nativeToolContentCap)
			isErr := ev.Error != nil || nativeMessageToolError(ev.Message, ev.ToolUseID)
			emit(MsgToolDone, map[string]any{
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
			emit(typ, fields)
		}
	}

	var err error
	var replyStr string
	busyBackoff := 200 * time.Millisecond
	busyDeadline := time.Now().Add(60 * time.Second)
	for {
		replyStr, _, err = sm.ReserveAndRunStream(budgetCtx, h.sessionID, blocks, promptText, emitFn)
		if !errors.Is(err, feishu.ErrSessionBusy) {
			break
		}
		if time.Now().After(busyDeadline) || budgetCtx.Err() != nil {
			break
		}
		t := time.NewTimer(busyBackoff)
		select {
		case <-budgetCtx.Done():
			t.Stop()
			break
		case <-t.C:
		}
		busyBackoff *= 2
		if busyBackoff > 2*time.Second {
			busyBackoff = 2 * time.Second
		}
	}

	numTurns := 1
	if sm != nil {
		if n := sm.LastRunTurnCount(h.sessionID); n > 0 {
			numTurns = n
		}
	}
	reply := replyStr
	if strings.TrimSpace(reply) == "" {
		reply = replyTextDelta.String()
	}
	if cancelReasonV1Enabled() || eb != nil {
		h.mu.Lock()
		localReason := h.cancelLocalReason
		h.mu.Unlock()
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
		baseStatus := ""
		if err == nil {
			baseStatus = "completed"
		}
		out := classifyNativeExplicitOutcome(eb, budgetCtx, runCtx, localReason, err, TurnRunResult{
			Reply:    reply,
			NumTurns: numTurns,
			Status:   baseStatus,
		}, budgetExceeded, budgetLimit, budgetProbeSpent(budgetProbe))
		if out.ErrText != "" {
			out.ErrText = cliSanitizeLogLine(out.ErrText)
		}
		if out.Status == "completed" && strings.TrimSpace(out.Reply) == "" {
			out.Reply = "(无回复内容)"
		}
		return out
	}
	if ctx.Err() != nil || runCtx.Err() != nil || errors.Is(err, context.Canceled) {
		return TurnRunResult{
			Reply:    reply,
			NumTurns: numTurns,
			Status:   "cancelled",
			ErrText:  "interrupted by user",
		}
	}
	if err != nil {
		return TurnRunResult{
			Reply:    reply,
			NumTurns: numTurns,
			Status:   "failed",
			ErrText:  cliSanitizeLogLine(err.Error()),
		}
	}
	if strings.TrimSpace(reply) == "" {
		reply = "(无回复内容)"
	}
	return TurnRunResult{
		Reply:    reply,
		NumTurns: numTurns,
		Status:   "completed",
	}
}

func (h *detachedNativeHost) Inject(messageID, text string) bool {
	h.mu.Lock()
	sm := h.sm
	h.mu.Unlock()
	if sm == nil {
		return false
	}
	return sm.InjectSteerWithID(h.sessionID, messageID, text)
}

func (h *detachedNativeHost) Interrupt() {
	h.mu.Lock()
	cancel := h.cancelTurn
	if cancel != nil {
		h.cancelLocalReason = CancelReasonUserInterrupt
	}
	h.mu.Unlock()
	if cancel != nil {
		cancel(&termreason.Cause{Code: termreason.UserCancel, Source: termreason.DefaultSource(termreason.UserCancel)})
	}
}

// InterruptWithCause 实现 InterruptCauseRunner（detachedNativeHost 内部句柄）。
func (h *detachedNativeHost) InterruptWithCause(ctx context.Context, cause *termreason.Cause) error {
	if !cancelReasonV1Enabled() || cause == nil || cause.Code == termreason.UserCancel {
		h.Interrupt()
		return nil
	}
	h.mu.Lock()
	cancel := h.cancelTurn
	h.cancelLocalReason = ""
	h.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
	return nil
}

func (h *detachedNativeHost) Dispose(ctx context.Context) {
	h.Interrupt()
}
