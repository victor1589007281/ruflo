package remotecontrol

import (
	"context"
	"errors"
	"sync"
	"time"
)

// hooks.go — 跨工作包工厂与处理器注册表（依赖注入，解耦并行工作树的编译期符号引用）。
//
// 规则：
//   - WP3 在 turn.go 的 init() 里注册 TurnEngineFactory；
//   - WP4 在 pending.go 的 init() 里注册 BrokerFactory，并提供内部桥与 MCP server；
//   - WP3 在 native.go 的 init() 注册 "native-inprocess" RunnerFactory；
//   - WP6 在 claudecli.go / supervisor.go 的 init() 注册 "claude-cli"、"native-detached" 与
//     "native-detached-attach" RunnerFactory，并注册 detached ingest handler；
//   - WP7 在 codec_official.go 的 init() 注册 OfficialStreamHandler。

var (
	hooksMu sync.RWMutex

	turnEngineFactory func(sessionID string, deps TurnDeps) (TurnEngine, error)
	brokerFactory     func(sessionID string, deps BrokerDeps) (Broker, error)
	runnerFactories   = map[string]RunnerFactory{}

	officialStreamHandler OfficialStreamHandler
	detachedIngestHandler func(ctx context.Context, sessionID string, req BridgeIngestReq) (BridgeIngestResp, bool)
)

func RegisterTurnEngineFactory(f func(sessionID string, deps TurnDeps) (TurnEngine, error)) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	turnEngineFactory = f
}

func buildTurnEngine(sessionID string, deps TurnDeps) (TurnEngine, error) {
	hooksMu.RLock()
	f := turnEngineFactory
	hooksMu.RUnlock()
	if f == nil {
		return nil, errors.New("remotecontrol: TurnEngine 未注册（WP3 缺失或未链接）")
	}
	if deps.SessionID == "" {
		deps.SessionID = sessionID
	}
	return f(sessionID, deps)
}

func RegisterBrokerFactory(f func(sessionID string, deps BrokerDeps) (Broker, error)) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	brokerFactory = f
}

func buildBroker(sessionID string, deps BrokerDeps) (Broker, error) {
	hooksMu.RLock()
	f := brokerFactory
	hooksMu.RUnlock()
	if f == nil {
		return nil, errors.New("remotecontrol: Broker 未注册（WP4 缺失或未链接）")
	}
	if deps.SessionID == "" {
		deps.SessionID = sessionID
	}
	return f(sessionID, deps)
}

// Runner 工厂名称约定（TurnController 按 (Executor, RunnerMode, AttachMeta) 选择）：
//   - native + inprocess          → "native-inprocess"（WP3）
//   - native + detached           → "native-detached"（WP6；deps.AttachMeta != nil 时执行 attach 逻辑）
//   - claude-cli + inprocess      → "claude-cli"（WP6；inprocess 由 supervisor 子进程或直接托管 claude 子进程执行）
//   - claude-cli + detached       → "claude-cli-detached"（WP6；若未单独注册则回落 "claude-cli"）
func runnerFactoryKey(cfg SessionConfig, attach bool) string {
	if cfg.Executor == ExecutorClaudeCLI {
		if cfg.RunnerMode == RunnerModeDetached || attach {
			return "claude-cli-detached"
		}
		return "claude-cli"
	}
	if cfg.RunnerMode == RunnerModeDetached || attach {
		return "native-detached"
	}
	return "native-inprocess"
}

func RegisterRunnerFactory(key string, f RunnerFactory) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	runnerFactories[key] = f
}

func lookupRunnerFactory(cfg SessionConfig, attach bool) (RunnerFactory, error) {
	key := runnerFactoryKey(cfg, attach)
	hooksMu.RLock()
	f := runnerFactories[key]
	if f == nil && key == "claude-cli-detached" {
		f = runnerFactories["claude-cli"]
	}
	hooksMu.RUnlock()
	if f == nil {
		return nil, errors.New("remotecontrol: RunnerFactory 未注册: " + key)
	}
	return f, nil
}

func RegisterOfficialStreamHandler(h OfficialStreamHandler) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	officialStreamHandler = h
}

func lookupOfficialStreamHandler() OfficialStreamHandler {
	hooksMu.RLock()
	defer hooksMu.RUnlock()
	return officialStreamHandler
}

// RegisterDetachedIngestHandler 由 WP6 注册，用于接收 detached runner 经 /internal/rc/ingest
// 回传的帧流并路由到对应 runner 实例。handled=false 时由 Manager 兜底写入 SessionBus。
func RegisterDetachedIngestHandler(h func(ctx context.Context, sessionID string, req BridgeIngestReq) (BridgeIngestResp, bool)) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	detachedIngestHandler = h
}

func dispatchDetachedIngest(ctx context.Context, sessionID string, req BridgeIngestReq) (BridgeIngestResp, bool) {
	hooksMu.RLock()
	h := detachedIngestHandler
	hooksMu.RUnlock()
	if h == nil {
		return BridgeIngestResp{}, false
	}
	return h(ctx, sessionID, req)
}

// RCToolsOptions 是 WP9 rc_session_* 工具组的装配参数。
type RCToolsOptions struct {
	// BaseURL 本地 claude-go HTTP base（例如 "http://127.0.0.1:18089"），用于 Agent 工具走
	// 服务端持有的已验证 token 调用 /api/sessions/{id}/rc/*（服务端回环，不经浏览器）。
	BaseURL string
	// TokenFunc 返回服务端持有的 verified app/admin Bearer token（按次读取，支持热配置/env 更新）。
	TokenFunc func() string
	// DefaultTimeout rc_session_wait 默认超时（<=0 用 5min）。
	DefaultTimeoutSeconds int
	// Now 可注入假时钟（测试用）。
	Now func() time.Time
}
