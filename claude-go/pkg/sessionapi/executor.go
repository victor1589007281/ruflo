package sessionapi

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

// RunObserver 接收一次运行期间被接受的插话, 供调用方 (会话节点 runner) 把
// 插话归因到正确的节点 (node.inject 事件)。回调在 Inject 接受后同步调用,
// 调用时 executor 不持有任何内部锁。
type RunObserver interface {
	OnInject(text string)
}

// ErrReservationLeak 占位释放失败 (mismatch / 仍在跑)。调用方据此写
// node.session.reservation_leak 并告警, 不得静默。
var ErrReservationLeak = errors.New("reservation_leak")

// SessionExecutor 是会话节点执行器看到的窄接口 (local / remote 共同语义)。
//
// ★ 与 Host 的差异:
//   - 每次运行必须经 Reserve 拿 runID, 再 Run; Run 的 observer 用于插话归因;
//   - Inject 带 runID, 校验该 runID 确实是该会话当前占位的那次运行;
//   - Release 显式收口占位 (含 panic/cancel 路径), 失败返回 ErrReservationLeak.
type SessionExecutor interface {
	Get(ctx context.Context, id string) (Spec, error)
	Ensure(ctx context.Context, spec Spec) error
	CreateIfAbsent(ctx context.Context, spec Spec, expectedHash string) error
	Reserve(ctx context.Context, id string) (string, error)
	Run(ctx context.Context, runID, id, text string, obs RunObserver) (string, error)
	Tokens(ctx context.Context, runID string) (*Usage, error)
	Inject(ctx context.Context, runID, text string) (bool, error)
	Release(ctx context.Context, id, runID string) error
	ReservedRunID(id string) string
}

// ReservationHost 是 Host 的可选占位能力 (pkg/feishu.SessionManager 的适配器实现):
// 读取会话当前占位 runID 与显式释放占位 (幂等, 只清匹配 runID 且不在 processing 的占位)。
//
// 可选而不是加进 Host: 这是会话节点执行器独有的控制面需求, 不该把只实现 HTTP 面
// 最小能力的 Host 挡在门外。
type ReservationHost interface {
	ReservedRunID(id string) string
	ReleaseReservation(id, runID string) error
}

// RunStateReader 是 SessionExecutor 的可选对账能力: 按 sessionID/runID 读取
// 共享 run 归档, 用于判定 ambiguous_send 之后的实际终态 (completed/failed/cancelled)。
// 可选而不是加进 SessionExecutor, 保持既有 fake/remote 实现兼容; 读不到时调用方
// 必须保持 ambiguous 并继续禁止自动重发。
type RunStateReader interface {
	LookupRun(sessionID, runID string) (Run, bool)
}

// TurnKeyedExecutor 是 SessionExecutor 的可选能力：调用方在 Run 之外提供稳定的
// 发送意图键（例如 graphRunID:nodeID:attempt），供外部会话服务按 key 幂等去重。
// 未实现的执行器继续走 Run，行为不变。
type TurnKeyedExecutor interface {
	RunWithTurnKey(ctx context.Context, runID, turnKey, id, text string, obs RunObserver) (string, error)
}

// RunBlocksExecutor 是 SessionExecutor 的可选能力：在 text 之外携带多模态内容块
// （图片/视频/文档）执行一轮。未实现时调用方必须明确报错，绝不静默降级丢掉附件。
type RunBlocksExecutor interface {
	RunWithBlocks(ctx context.Context, runID, id, text string, blocks []types.ContentBlock, obs RunObserver) (string, error)
}

// LocalExecutor 包装进程内 Host。单飞仅在本进程 (单副本) 内成立。
type LocalExecutor struct {
	host Host

	mu                 sync.Mutex
	runs               map[string]*localRunState // runID → 运行态 (observer 归因)
	activeReservations map[string]string         // sessionID → 当前占位的 runID
}

type localRunState struct {
	sessionID string
	obs       RunObserver
	running   bool
}

// NewLocalExecutor 构造 local SessionExecutor。host 为 nil 直接报错, 不静默降级。
func NewLocalExecutor(host Host) (SessionExecutor, error) {
	if host == nil {
		return nil, errors.New("sessionapi: local executor requires a non-nil Host")
	}
	return &LocalExecutor{
		host:               host,
		runs:               map[string]*localRunState{},
		activeReservations: map[string]string{},
	}, nil
}

func normalizeCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (e *LocalExecutor) Get(ctx context.Context, id string) (Spec, error) {
	if err := normalizeCtx(ctx).Err(); err != nil {
		return Spec{}, err
	}
	return e.host.Get(id)
}

func (e *LocalExecutor) Ensure(ctx context.Context, spec Spec) error {
	if err := normalizeCtx(ctx).Err(); err != nil {
		return err
	}
	return e.host.Ensure(spec)
}

func (e *LocalExecutor) CreateIfAbsent(ctx context.Context, spec Spec, expectedHash string) error {
	if err := normalizeCtx(ctx).Err(); err != nil {
		return err
	}
	return e.host.CreateIfAbsent(spec, expectedHash)
}

func (e *LocalExecutor) Reserve(ctx context.Context, id string) (string, error) {
	if err := normalizeCtx(ctx).Err(); err != nil {
		return "", err
	}
	runID, err := e.host.Reserve(id)
	if err != nil {
		return "", err
	}
	if runID != "" {
		e.mu.Lock()
		if old, ok := e.activeReservations[id]; ok && old != runID {
			delete(e.runs, old)
		}
		e.runs[runID] = &localRunState{sessionID: id}
		e.activeReservations[id] = runID
		e.mu.Unlock()
	}
	return runID, nil
}

// Run 委托 Host.Run 并把 ctx 原样传入。Run 返回前完成 observer 表清理;
// 占位不在这里自动释放 —— 调用方必须在 defer 中调用 Release (覆盖 panic/cancel)。
// Host.Run 已成功返回时, reply 就是确定结果: 即使 ctx 恰好也已取消/超时, 也不能
// 再把成功改成 ctx.Err(), 否则上游会把已经到达的回复误判成 ambiguous。
// Host 支持 RunArchiveHost 时, 同一次真实执行同步写入只读档案, 供 HTTP 轮询回退查询。
func (e *LocalExecutor) Run(ctx context.Context, runID, id, text string, obs RunObserver) (string, error) {
	return e.runWithBlocks(ctx, runID, id, text, nil, obs)
}

// RunWithBlocks 执行一轮带多模态内容块的会话运行（Super Bot 图片/视频/PDF 附件）。
// 只有 Host 实现 BlocksStreamHost 时才把 blocks 真正送进引擎；否则拒绝而不是静默丢附件。
func (e *LocalExecutor) RunWithBlocks(ctx context.Context, runID, id, text string, blocks []types.ContentBlock, obs RunObserver) (string, error) {
	if len(blocks) == 0 {
		return e.runWithBlocks(ctx, runID, id, text, nil, obs)
	}
	if _, ok := e.host.(BlocksStreamHost); !ok {
		return "", fmt.Errorf("sessionapi: 当前 Host 不支持多模态内容块 (附件无法注入模型输入)")
	}
	return e.runWithBlocks(ctx, runID, id, text, blocks, obs)
}

func (e *LocalExecutor) runWithBlocks(ctx context.Context, runID, id, text string, blocks []types.ContentBlock, obs RunObserver) (string, error) {
	ctx = normalizeCtx(ctx)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	e.mu.Lock()
	rec := e.runs[runID]
	if rec != nil && rec.sessionID != id {
		e.mu.Unlock()
		return "", fmt.Errorf("sessionapi: run %q belongs to session %q, not %q", runID, rec.sessionID, id)
	}
	if rec == nil {
		rec = &localRunState{sessionID: id}
		e.runs[runID] = rec
	}
	rec.obs = obs
	rec.running = true
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		if cur := e.runs[runID]; cur == rec {
			cur.running = false
			cur.obs = nil
			delete(e.runs, runID)
		}
		e.mu.Unlock()
	}()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var archive *RunArchive
	if ah, ok := e.host.(RunArchiveHost); ok {
		archive = ah.RunArchive()
	}
	startedAt := time.Now()
	if archive != nil {
		archive.Record(Run{ID: runID, SessionID: id, Status: RunRunning, StartedAt: startedAt})
		// 图侧 run 的取消句柄登记到 Host 侧共享归档, 使 HTTP .../cancel 也能作用
		// 到不经过 postMessage 的图侧执行; defer 兜底清除, 避免终态后仍可取消。
		archive.SetCancel(id, runID, cancel)
		defer archive.SetCancel(id, runID, nil)
	}

	var reply string
	var err error
	if len(blocks) > 0 {
		if bsh, ok := e.host.(BlocksStreamHost); ok {
			reply, err = bsh.RunStreamBlocks(runCtx, id, text, blocks, func(ev Event) {
				if archive != nil {
					archive.AppendEvent(id, runID, ev)
				}
			})
		} else {
			err = fmt.Errorf("sessionapi: 当前 Host 不支持多模态内容块")
		}
	} else if sh, ok := e.host.(StreamHost); ok {
		reply, err = sh.RunStream(runCtx, id, text, func(ev Event) {
			if archive != nil {
				archive.AppendEvent(id, runID, ev)
			}
		})
	} else {
		reply, err = e.host.Run(runCtx, id, text)
	}
	if archive != nil {
		final := Run{
			ID:        runID,
			SessionID: id,
			Reply:     reply,
			StartedAt: startedAt,
			EndedAt:   time.Now(),
		}
		switch {
		case err == nil:
			// 与返回值保持同一判据: Host.Run 成功就是 completed, 不被随后
			// 观察到的 ctx.Done 改写成 cancelled。
			final.Status = RunCompleted
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), runCtx.Err() != nil:
			final.Status = RunCancelled
			final.Error = err.Error()
		default:
			final.Status = RunFailed
			final.Error = err.Error()
		}
		archive.SetCancel(id, runID, nil)
		archive.Record(final)
	}
	return reply, err
}

// LookupRun 实现 RunStateReader: 从 Host 侧共享 RunArchive 查询一次运行的档案。
// 没有归档能力的 Host 返回 (Run{}, false), 调用方据此保持 fail-closed。
func (e *LocalExecutor) LookupRun(sessionID, runID string) (Run, bool) {
	ah, ok := e.host.(RunArchiveHost)
	if !ok {
		return Run{}, false
	}
	return ah.RunArchive().Lookup(sessionID, runID)
}

func (e *LocalExecutor) Tokens(ctx context.Context, runID string) (*Usage, error) {
	if err := normalizeCtx(ctx).Err(); err != nil {
		return nil, err
	}
	// Host 采不到时返回 (nil, nil) —— "未知" 与 "0" 必须可区分。
	return e.host.Tokens(runID)
}

// Inject 把运行中插话归因到指定 runID。校验 runID 与该会话当前占位一致;
// 不一致或无人接返回 (false, nil) (调用方据此写 node.inject_rejected)。
func (e *LocalExecutor) Inject(ctx context.Context, runID, text string) (bool, error) {
	if err := normalizeCtx(ctx).Err(); err != nil {
		return false, err
	}
	e.mu.Lock()
	rec := e.runs[runID]
	if rec == nil || !rec.running {
		e.mu.Unlock()
		return false, nil
	}
	sessionID := rec.sessionID
	obs := rec.obs
	e.mu.Unlock()

	if rh, ok := e.host.(ReservationHost); ok {
		if rh.ReservedRunID(sessionID) != runID {
			return false, nil
		}
	} else {
		e.mu.Lock()
		active := e.activeReservations[sessionID]
		e.mu.Unlock()
		if active != runID {
			return false, nil
		}
	}
	ih, ok := e.host.(InjectHost)
	if !ok {
		return false, nil
	}
	if !ih.Inject(sessionID, text) {
		return false, nil
	}
	if obs != nil {
		obs.OnInject(text)
	}
	return true, nil
}

// Release 显式释放一次运行的占位。即使 ctx 已取消也必须释放 (错误路径收口)。
// 幂等: 占位已被 Host.Run 的收尾释放时返回 nil; 若占位属于别的 runID 或仍在
// processing, 返回 ErrReservationLeak。
func (e *LocalExecutor) Release(ctx context.Context, id, runID string) error {
	var err error
	if rh, ok := e.host.(ReservationHost); ok {
		err = rh.ReleaseReservation(id, runID)
	} else {
		e.mu.Lock()
		active := e.activeReservations[id]
		rec := e.runs[runID]
		running := rec != nil && rec.running
		switch {
		case active != "" && active != runID:
			err = fmt.Errorf("%w: session %s reserved by %q, release asked for %q", ErrReservationLeak, id, active, runID)
		case active == runID && running:
			err = fmt.Errorf("%w: session %s still running run %q", ErrReservationLeak, id, runID)
		case active == runID:
			delete(e.activeReservations, id)
		}
		e.mu.Unlock()
	}
	if err == nil {
		e.mu.Lock()
		if e.activeReservations[id] == runID {
			delete(e.activeReservations, id)
		}
		e.mu.Unlock()
	}
	return err
}

// ReservedRunID 返回会话当前占位的 runID; 空闲返回空串。
func (e *LocalExecutor) ReservedRunID(id string) string {
	if rh, ok := e.host.(ReservationHost); ok {
		return rh.ReservedRunID(id)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeReservations[id]
}
