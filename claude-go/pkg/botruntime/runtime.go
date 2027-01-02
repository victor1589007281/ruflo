// Package botruntime 实现 Super Desk（超级同事云桌面）的同事执行运行时：
// worker 会话派活/插话/拍板恢复、双层并发闸（L1 业务并发槽 + L2 admission 租约）、
// 内建 bot_* 桥接工具处理、Super Bot 头狼轮、snooze 唤醒与孤儿 run 对账。
package botruntime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropic/claude-go/pkg/admission"
	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
)

// Config 是 botruntime 的配置项（签名严格对齐契约 §4.1）。
type Config struct {
	MaxConcurrentRuns int    // L1 业务并发槽，<=0 默认 2
	MaxTurnSlots      int    // L2 admission MaxActive，<=0 默认 2
	MaxQueuedTurns    int    // L2 admission MaxQueued，<=0 默认 100
	ModelAlias        string // 空默认 botcontract.DefaultModelAlias ("kimi:k3.2-flash")
	Cwd               string // 会话默认工作目录（空用进程 cwd）
	PermissionMode    string // 默认沿用 claude-go 配置（不在 spec 里强行扩大）
	// WorkerExecutor 非空时，桌面普通同事 bot（KindBot）改走该执行器（如 webapp Remote Control 会话），
	// 头狼 Super Bot 仍使用 New 的 exec（本地会话）。
	WorkerExecutor sessionapi.SessionExecutor
	// WebappSessionClient 非空时替换默认的 webapp /internal/webapp-sessions 客户端（测试或自定义网关地址用）。
	WebappSessionClient *sessionapi.WebappSessionClient
	// RcSlotWaitTimeout 是走 WorkerExecutor 的同事排队等槽上限（默认 30 分钟）；RcTurnTimeout <=0 表示不限制单轮时长。
	RcSlotWaitTimeout time.Duration
	RcTurnTimeout     time.Duration
	// ColleagueExecutionTrack 指定 webapp 同事会话执行轨道: "bunny"(默认) 或 "rc"。
	// 也可由环境变量 BOT_COLLEAGUE_EXECUTION_TRACK 指定；仅在使用 WebappExecutor 同事执行器时生效。
	ColleagueExecutionTrack string
	// BunnyMaxConcurrentPerSession 限制同一 bunny 同事会话内本地并发挂起回合上限（默认 6）。
	BunnyMaxConcurrentPerSession int
	// ModelResolver 是网关模型配置解析器（与飞书 Bot 同一份实时解析器），
	// 用于 Super Bot 附件输入能力门控（vision/pdf/video 标注）。nil 时按不支持处理。
	ModelResolver *modelconfig.ConfigResolver
	// MaxSuperBotAttachments 单轮 Super Bot 附件上限（<=0 默认 8）。
	MaxSuperBotAttachments int
}

// sessionMeta 记录 sessionID 最近一次由本运行时绑定的归属信息（只读快照值）。
type sessionMeta struct {
	userID     string
	runID      string
	subjectKey string
}

// sessionTurnState 按会话串行化所有 turn，并暴露活跃/排队计数。
type sessionTurnState struct {
	gate        chan struct{} // 容量 1，充当可带 ctx 取消的信号量锁
	activeTurns atomic.Int32  // 当前正持有 gate 执行 Reserve..Run 的 turn 数（0 或 1）
	queued      atomic.Int32  // 已创建尚未结束的 turn goroutine 数（含等待 gate 的）
}

// Runtime 是 Super Desk 的运行时实现。
type Runtime struct {
	st             *botstore.Store
	exec           sessionapi.SessionExecutor
	botWorkerExec  sessionapi.SessionExecutor
	webappSessions *sessionapi.WebappSessionClient
	cfg            Config
	adm            *admission.Controller

	rcSessions        sync.Map // sessionID -> struct{}（走 botWorkerExec 的 RC 会话）
	nativeSessions    sync.Map // sessionID -> struct{}（claude_native / oneshot native 会话，绝不当 bunny 会话）
	nonBunnySessions  sync.Map // sessionID -> struct{}（固定 rc 轨道会话，含 claude_native 与 webapp_claude，不走 bunny 并发）
	nativeSessChecked sync.Map // sessionID -> bool（惰性查 bot_role_meta 并缓存结果）
	boundRcBots       sync.Map // 已在本进程完成 webapp ensure 的 bot RC 会话缓存
	rcSlotWaitTimeout time.Duration

	sideDBMu      sync.Mutex
	sideDB        *sql.DB
	rcTurnTimeout time.Duration

	l1Sem        chan struct{} // L1 业务并发信号量
	activeRuns   atomic.Int64  // 当前占用 L1 的 run 数
	activeLeases atomic.Int64  // 当前持有 L2 admission lease 数（与获取/释放严格配对）

	superBotMu sync.Mutex // Super Bot 轮串行化

	sessionStates sync.Map // sessionID -> *sessionTurnState
	sessionIndex  sync.Map // sessionID -> sessionMeta
	knownUsers    sync.Map // userID -> struct{}

	colleagueTrack string // 同事执行轨道: bunny | rc

	// toolCollectors 按 sessionID 存放正在执行的 turn 的收集器，作为 ctx 透传之外的
	// 双保险（同一会话由 session gate 保证同一时刻只有一个 turn 在 Run）。
	toolCollectors sync.Map // sessionID -> *turnCollector

	slotWaitTimeout time.Duration // 排队等 L1 / admission 槽位的上限，默认 3 分钟
	turnTimeout     time.Duration // 单次 worker exec.Run 超时，默认 8 分钟

	bgCtx    context.Context
	bgCancel context.CancelFunc

	// P1-1 租约续期、统一取消协同与孤儿回收远端忙探测（均可在测试中注入覆盖）。
	leaseRenewInterval time.Duration
	cancelGracePeriod  time.Duration
	runCancels         sync.Map // runID -> *runCancelRegistration
	runCancelIntents   sync.Map // runID -> runCancelIntent

	remoteBusyProbe func(ctx context.Context, sessionID string) (busy bool, ok bool)
	remoteBusyCache sync.Map // sessionID -> remoteBusyCacheEntry

	lifecycleMu sync.RWMutex
	stopped     bool
	startOnce   sync.Once
	stopOnce    sync.Once
	bgWg        sync.WaitGroup // ticker / reconciler goroutines
	turnWg      sync.WaitGroup // worker turn goroutines
}

// New 构造 Runtime，并把自身装配为 builtin 的全局桥接处理器。
func New(st *botstore.Store, exec sessionapi.SessionExecutor, cfg Config) (*Runtime, error) {
	if st == nil {
		return nil, errors.New("botruntime: botstore.Store 不能为 nil")
	}
	if exec == nil {
		return nil, errors.New("botruntime: SessionExecutor 不能为 nil")
	}
	if cfg.MaxConcurrentRuns <= 0 {
		cfg.MaxConcurrentRuns = 2
	}
	if cfg.MaxTurnSlots <= 0 {
		cfg.MaxTurnSlots = 2
	}
	if cfg.MaxQueuedTurns <= 0 {
		cfg.MaxQueuedTurns = 100
	}
	if cfg.ModelAlias == "" {
		cfg.ModelAlias = botcontract.DefaultModelAlias
	}
	if cfg.Cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cfg.Cwd = wd
		}
	}
	track := strings.ToLower(strings.TrimSpace(cfg.ColleagueExecutionTrack))
	if track == "" {
		track = strings.ToLower(strings.TrimSpace(os.Getenv("BOT_COLLEAGUE_EXECUTION_TRACK")))
	}
	if track == "rc" {
		cfg.ColleagueExecutionTrack = "rc"
	} else {
		cfg.ColleagueExecutionTrack = "bunny"
	}
	if cfg.BunnyMaxConcurrentPerSession <= 0 {
		cfg.BunnyMaxConcurrentPerSession = 6
	}
	if cfg.MaxSuperBotAttachments <= 0 {
		cfg.MaxSuperBotAttachments = 8
	}

	adm := admission.NewController(admission.Config{
		Enabled:              true,
		MaxActive:            cfg.MaxTurnSlots,
		MaxQueued:            cfg.MaxQueuedTurns,
		MaxWorkersPerSession: 8,
	})
	bgCtx, bgCancel := context.WithCancel(context.Background())
	rcSlotWait := cfg.RcSlotWaitTimeout
	if rcSlotWait <= 0 {
		rcSlotWait = 30 * time.Minute
	}
	wsClient := cfg.WebappSessionClient
	if wsClient == nil {
		wsClient = sessionapi.NewWebappSessionClient()
	}
	r := &Runtime{
		st:                 st,
		exec:               exec,
		botWorkerExec:      cfg.WorkerExecutor,
		webappSessions:     wsClient,
		cfg:                cfg,
		adm:                adm,
		l1Sem:              make(chan struct{}, cfg.MaxConcurrentRuns),
		slotWaitTimeout:    3 * time.Minute,
		turnTimeout:        8 * time.Minute,
		rcSlotWaitTimeout:  rcSlotWait,
		rcTurnTimeout:      cfg.RcTurnTimeout,
		colleagueTrack:     cfg.ColleagueExecutionTrack,
		bgCtx:              bgCtx,
		bgCancel:           bgCancel,
		leaseRenewInterval: 2 * time.Minute,
		cancelGracePeriod:  15 * time.Second,
	}
	builtin.SetBotBridgeHandler(r)
	defaultRuntime.Store(r)
	installBotSuperToolsHook()
	return r, nil
}

// defaultRuntime 保存最近一次成功创建的 Runtime（botapi 懒加载装配，供定时任务适配层获取实例）。
var defaultRuntime atomic.Pointer[Runtime]

// DefaultRuntime 返回最近由 New 创建的 Runtime；尚未初始化时返回 nil。
func DefaultRuntime() *Runtime { return defaultRuntime.Load() }

// ActiveRunCount 返回当前占用 L1 的 run 数。
func (r *Runtime) ActiveRunCount() int { return int(r.activeRuns.Load()) }

// ActiveLeaseCount 返回当前持有 L2 admission lease 数。
func (r *Runtime) ActiveLeaseCount() int { return int(r.activeLeases.Load()) }

// Stop 取消内部后台 ctx、停止后台循环并等待 worker turn 退出（最多等待 3s，幂等）。
func (r *Runtime) Stop() {
	r.stopOnce.Do(func() {
		r.lifecycleMu.Lock()
		r.stopped = true
		r.bgCancel()
		r.lifecycleMu.Unlock()

		done := make(chan struct{})
		go func() {
			r.bgWg.Wait()
			r.turnWg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}

		r.sideDBMu.Lock()
		if r.sideDB != nil {
			_ = r.sideDB.Close()
			r.sideDB = nil
		}
		r.sideDBMu.Unlock()
	})
}

// Close 停止运行时后台任务。botstore.Store 的所有权归装配方（botapi），此处不关闭 DB。
func (r *Runtime) Close() error {
	r.Stop()
	return nil
}

// WriteReplyFenced 带 fencing token 保护地写回 run reply。
// fenceToken 与当前行不一致时返回包装了 botcontract.ErrForbidden 的错误，拒绝旧持有者覆盖写。
func (r *Runtime) WriteReplyFenced(ctx context.Context, userID, runID string, fenceToken int64, reply string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	run, err := r.st.GetRun(ctx, userID, runID)
	if err != nil {
		return err
	}
	if fenceToken != run.FenceToken {
		return fmt.Errorf("%w: run %s fence_token=%d 与当前行 fence_token=%d 不符", botcontract.ErrForbidden, runID, fenceToken, run.FenceToken)
	}
	ok, err := r.st.UpdateRunState(ctx, userID, runID, run.State, run.State, reply, run.Error)
	if err != nil {
		return err
	}
	if !ok {
		// 并发状态变化时再做一次带最新 state 的写入或保持失败语义：此处重读确认状态未变。
		cur, gerr := r.st.GetRun(ctx, userID, runID)
		if gerr != nil {
			return gerr
		}
		if cur.FenceToken != fenceToken {
			return fmt.Errorf("%w: run %s fence_token 已变化", botcontract.ErrForbidden, runID)
		}
		_, err = r.st.UpdateRunState(ctx, userID, runID, cur.State, cur.State, reply, "")
		return err
	}
	return nil
}

func (r *Runtime) noteUser(userID string) {
	if userID != "" {
		r.knownUsers.Store(userID, struct{}{})
	}
}

func (r *Runtime) knownUserIDs() []string {
	var out []string
	r.knownUsers.Range(func(k, _ any) bool {
		if s, ok := k.(string); ok && s != "" {
			out = append(out, s)
		}
		return true
	})
	return out
}

func (r *Runtime) getSessionTurnState(sessionID string) *sessionTurnState {
	if v, ok := r.sessionStates.Load(sessionID); ok {
		return v.(*sessionTurnState)
	}
	capN := 1
	if r.isBunnyBotSession(sessionID) {
		capN = r.bunnyMaxInflightPerSession()
	}
	ss := &sessionTurnState{gate: make(chan struct{}, capN)}
	actual, _ := r.sessionStates.LoadOrStore(sessionID, ss)
	return actual.(*sessionTurnState)
}

func (r *Runtime) isSessionBusy(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	if v, ok := r.sessionStates.Load(sessionID); ok {
		ss := v.(*sessionTurnState)
		if ss.activeTurns.Load() > 0 || ss.queued.Load() > 0 {
			return true
		}
	}
	return r.execForSession(sessionID).ReservedRunID(sessionID) != ""
}

func (r *Runtime) rememberSession(sessionID, userID, runID, subjectKey string) {
	if sessionID == "" {
		return
	}
	r.sessionIndex.Store(sessionID, sessionMeta{userID: userID, runID: runID, subjectKey: subjectKey})
}

func (r *Runtime) lookupSessionMeta(sessionID string) (sessionMeta, bool) {
	if v, ok := r.sessionIndex.Load(sessionID); ok {
		return v.(sessionMeta), true
	}
	return sessionMeta{}, false
}

// ResolveSessionMeta 返回 sessionID 在本运行时内记录的 (userID, runID, subjectKey)。
func (r *Runtime) ResolveSessionMeta(sessionID string) (string, string, string, bool) {
	m, ok := r.lookupSessionMeta(sessionID)
	return m.userID, m.runID, m.subjectKey, ok
}

// goTurn 在受 lifecycleMu 保护的前提下启动一个 worker turn goroutine。
// 若运行时已 Stop 则返回 false，由调用方决定如何收口 run 状态。
func (r *Runtime) goTurn(sessionID string, fn func(ctx context.Context)) bool {
	r.lifecycleMu.RLock()
	defer r.lifecycleMu.RUnlock()
	if r.stopped {
		return false
	}
	if sessionID != "" {
		ss := r.getSessionTurnState(sessionID)
		ss.queued.Add(1)
	}
	r.turnWg.Add(1)
	go func() {
		defer r.turnWg.Done()
		defer func() {
			if sessionID != "" {
				r.getSessionTurnState(sessionID).queued.Add(-1)
			}
		}()
		defer func() {
			_ = recover() // 绝不因单个 turn panic 拖垮整个进程
		}()
		fn(r.bgCtx)
	}()
	return true
}

func (r *Runtime) acquireGate(ctx context.Context, sessionID string, timeout time.Duration) (bool, func()) {
	ss := r.getSessionTurnState(sessionID)
	if timeout <= 0 {
		timeout = r.slotWaitTimeout
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case ss.gate <- struct{}{}:
		ss.activeTurns.Add(1)
		return true, func() {
			ss.activeTurns.Add(-1)
			<-ss.gate
		}
	case <-wctx.Done():
		return false, nil
	}
}
