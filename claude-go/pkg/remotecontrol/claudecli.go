package remotecontrol

import (
	"context"
	"path/filepath"

	"github.com/anthropic/claude-go/pkg/budget"
)

// claudecli.go — inprocess claude-cli Runner 与 WP6 工厂/ingest 注册入口。

// init 只做工厂与 detached ingest handler 注册：绝不起 goroutine、绝不碰网络。
func init() {
	RegisterRunnerFactory("claude-cli", func(deps RunnerDeps, cfg SessionConfig) (Runner, error) {
		return cliNewClaudeCLIRunner(deps, cfg)
	})
	RegisterRunnerFactory("claude-cli-detached", func(deps RunnerDeps, cfg SessionConfig) (Runner, error) {
		return detachedNewProxy(deps, cfg, "claude-cli"), nil
	})
	RegisterRunnerFactory("native-detached", func(deps RunnerDeps, cfg SessionConfig) (Runner, error) {
		return detachedNewProxy(deps, cfg, "native"), nil
	})
	RegisterDetachedIngestHandler(detachedHandleIngest)
}

type cliRunner struct {
	deps RunnerDeps
	cfg  SessionConfig
	sess *cliSession
}

func cliNewClaudeCLIRunner(deps RunnerDeps, cfg SessionConfig) (Runner, error) {
	storeDir := ""
	tokenFile := ""
	if deps.Store != nil {
		storeDir = deps.Store.Dir()
		tokenFile = deps.Store.BridgeTokenPath()
		if tokenFile == "" {
			tokenFile = filepath.Join(storeDir, deps.SessionID+".bridge.token")
		}
	}
	var emit func(string, map[string]any)
	if deps.Emit != nil {
		emit = func(msgType string, fields map[string]any) { _ = deps.Emit(msgType, fields) }
	} else if deps.Bus != nil {
		bus := deps.Bus
		emit = func(msgType string, fields map[string]any) {
			_, _ = bus.Publish(msgType, fields)
		}
	}
	logf := deps.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	sess := cliNewSession(cliSessionOpts{
		sessionID:          deps.SessionID,
		storeDir:           storeDir,
		cfg:                cfg,
		mcpBinPath:         cliResolveMCPBinPath(deps.BinaryPath),
		tokenFile:          tokenFile,
		bridgeURL:          deps.BridgeURL,
		onInterruptPending: nil,
		emit:               emit,
		logf:               logf,
	})
	r := &cliRunner{deps: deps, cfg: cfg, sess: sess}
	sess.opts.onInterruptPending = func() {
		if deps.Broker != nil {
			deps.Broker.CancelAll("interrupted", true)
		}
	}
	return r, nil
}

func (r *cliRunner) Start(ctx context.Context) error {
	if r.deps.Store != nil {
		// 确保持久 token 文件已生成（0600），供 rc-mcp-server 读取；token 值绝不打印。
		_, _ = r.deps.Store.BridgeToken()
	}
	return r.sess.Start(ctx)
}

func (r *cliRunner) RunTurn(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
	return r.sess.RunTurn(ctx, item)
}

func (r *cliRunner) Interrupt(ctx context.Context, mode string) error {
	return r.sess.Interrupt(ctx, mode)
}

func (r *cliRunner) Inject(messageID, text string) bool {
	return r.sess.Inject(messageID, text)
}

func (r *cliRunner) SetPermissionMode(mode string) error {
	return r.sess.SetPermissionMode(mode)
}

// SetBudgetContract 实现 BudgetContractSetter：同步会话级默认三态预算契约（下一回合生效）。
func (r *cliRunner) SetBudgetContract(b *budget.Contract) {
	clean := budget.SanitizeLegacyContract(b)
	r.sess.mu.Lock()
	r.sess.opts.cfg.Budget = clean
	r.sess.mu.Unlock()
}

// SetBudgetLimits 同步旧平铺 maxTurns / maxTokens（<=0 归零为不限/继承）。
func (r *cliRunner) SetBudgetLimits(maxTurns, maxTokens int) {
	if maxTurns < 0 {
		maxTurns = 0
	}
	if maxTokens < 0 {
		maxTokens = 0
	}
	r.sess.mu.Lock()
	r.sess.opts.cfg.MaxTurns = maxTurns
	r.sess.opts.cfg.MaxTokens = maxTokens
	r.sess.mu.Unlock()
}

func (r *cliRunner) Dispose(ctx context.Context, kill bool) error {
	return r.sess.Dispose(ctx, kill)
}

func (r *cliRunner) Health() RunnerInfo {
	pid, alive := r.sess.HealthPid()
	return RunnerInfo{
		Kind:  ExecutorClaudeCLI,
		Mode:  RunnerModeInProcess,
		Alive: alive,
		Pid:   pid,
	}
}
