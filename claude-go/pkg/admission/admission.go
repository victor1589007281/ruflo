// Package admission —— 全进程并发槽位 (bunny-claude-go-slots-plan §6)。
//
// # 职责
//
// 一个进程一个 Controller。每次"活跃 turn"持一张 Lease; 只有 running / waiting_user
// 状态的 turn 占槽, queued / inbox / waiting_resource 不占。槽位用满后新请求进
// FIFO 等待队列, Release 或在线调大 maxActive 时按序唤醒。
//
// # 为什么独立成包
//
// 槽位判定要同时被多处调用 (sessionworker 的 turn 循环、未来 agent 池), 而它自己的
// 不变量 (Lease 幂等释放、队列 FIFO、Apply 原子换配置) 与调用方无关。焊进某一个
// 调用方, 第二个调用方就要复制一套 —— 而两套释放纪律只要分叉一次, 泄漏就再也
// 对不出来。
//
// # 关键不变量
//
//   - Lease.Release 幂等 (sync.Once): 调用方在 defer / cancel / 异常三条路径上都
//     敢放, 不会双减把别人的槽位吃掉。
//   - 只有 Granted 的 Lease 占槽; 排队中的请求不占。Snapshot 的 active 数的是
//     已授予未释放, 不是"想要的人数"。
//   - Apply 缩容不回溯已授予的 Lease (中断在跑的 turn 代价太大), 只影响新授予;
//     扩容立即唤醒队列 —— 在线调大的意义就是让等着的请求马上进来。
//   - ctx 取消的排队请求从队列剔除并计 dequeued(reject=true), 不留幽灵等待者。
package admission

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrDisabled 功能未启用时 Request 的返回错误。调用方应回落到"不限制"的直跑路径
// (等价于改造前的行为), 而不是把消息丢掉。
var ErrDisabled = errors.New("admission: 槽位控制未启用")

// ErrQueueFull 等待队列已满。名额按 MaxQueued 硬顶, 超了如实拒绝, 不静默扩容 —
// 静默扩容会让"在线调参"失去意义 (配置说 500, 实际吃了 5000, 观测全是假的)。
var ErrQueueFull = errors.New("admission: 等待队列已满")

// Config 槽位配置。零值 + Enabled=false = 功能关闭, Request 直通。
type Config struct {
	// Enabled 总开关。false 时 Request 恒授予 (不占槽不排队), 等价无闸门。
	Enabled bool `json:"enabled"`
	// MaxActive 全进程同时活跃的 turn 上限 (默认 20)。
	MaxActive int `json:"maxActive"`
	// MaxQueued 全进程排队等待的 turn 上限 (默认 500)。
	MaxQueued int `json:"maxQueued"`
	// MaxWorkersPerSession 单会话并行 worker 上限 (默认 8)。
	// 注意: 这是**路由层**的约束, Controller 只透传配置与计数, 由 sessionworker
	// 在派生新 worker 前检查 —— 放在这里是为了让 /api/slots 一处改、两处同时生效。
	MaxWorkersPerSession int `json:"maxWorkersPerSession"`
}

// DefaultConfig 出厂默认值 (与方案 §6 一致)。
func DefaultConfig() Config {
	return Config{Enabled: true, MaxActive: 20, MaxQueued: 500, MaxWorkersPerSession: 8}
}

// normalize 把非法值钳回默认。在线 PATCH 进来的值不可信, 逐个校验而不是整包拒绝:
// 运维把 maxActive 敲成 0 的合理预期是"恢复默认", 不是"整个 apply 失败、旧配置也
// 回滚不了" (hotreload 的约定是 apply 失败不回滚)。
func (c Config) normalize() Config {
	if c.MaxActive <= 0 {
		c.MaxActive = 20
	}
	if c.MaxQueued <= 0 {
		c.MaxQueued = 500
	}
	if c.MaxWorkersPerSession <= 0 {
		c.MaxWorkersPerSession = 8
	}
	return c
}

// Request 一次槽位申请。Kind 预留 ("turn"/"agent"/"team"), 目前只有 "turn"。
type Request struct {
	SessionID string
	WorkerID  string
	Kind      string
	// Inherited=true 表示这是父 turn 的子代理, 共享父 Lease 的槽位, 不新占。
	// 判据: ctx 里能取到父 Lease (WithLease 注入)。
	Inherited bool
}

// Lease 一张已授予的槽位。Release 幂等。
type Lease struct {
	ID        string    `json:"id"`
	SessionID string    `json:"sessionId"`
	WorkerID  string    `json:"workerId"`
	Kind      string    `json:"kind"`
	Inherited bool      `json:"inherited"`
	GrantedAt time.Time `json:"grantedAt"`

	once    sync.Once
	release func()
}

// Release 归还槽位。幂等: 第二次及以后调用是无害空转。defer / cancel / panic
// 三条路径都放, 不用担心重复。
func (l *Lease) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.release != nil {
			l.release()
		}
	})
}

// leaseCtxKey 父 Lease 在 ctx 里的载体。导出的是函数, 键不导出 —— 与 stdlib
// 的 context.WithValue 惯例一致 (键类型私有, 走helper函数)。
type leaseCtxKey struct{}

// WithLease 把父 Lease 注入 ctx。子代理开 turn 时 Router 用 LeaseFromContext
// 取出并置 Inherited=true —— 继承在**申请时**声明, 而不是 Controller 自己去 ctx
// 里翻: 申请参数自包含, 测试和重放都不需要再造一条 ctx。
func WithLease(ctx context.Context, l *Lease) context.Context {
	return context.WithValue(ctx, leaseCtxKey{}, l)
}

// LeaseFromContext 取出 ctx 里的父 Lease (没有则 nil)。
func LeaseFromContext(ctx context.Context) *Lease {
	if ctx == nil {
		return nil
	}
	if l, ok := ctx.Value(leaseCtxKey{}).(*Lease); ok {
		return l
	}
	return nil
}

// waiter 一个排队中的申请。ch 关闭即"轮到你了"或"别等了"。
type waiter struct {
	req   Request
	ch    chan grantResult
	queue bool // true = 曾经进过 FIFO (被唤醒授予时计 dequeued)
}

type grantResult struct {
	lease *Lease
	err   error
}

// leaseMeta 在册 Lease 的 bookkeeping 信息。
type leaseMeta struct {
	lease   *Lease
	session string
	worker  string
}

// Counter 累计计数 (监控面)。单调增, 进程寿命内不回绕。
type Counter struct {
	// Granted 累计授予数。
	Granted uint64 `json:"granted"`
	// Rejected 累计拒绝数 (含队列满、会话级拒绝)。
	Rejected uint64 `json:"rejected"`
	// Enqueued 累计进入等待队列数。
	Enqueued uint64 `json:"enqueued"`
	// Dequeued 累计离开等待队列数 (授予或取消之和)。
	Dequeued uint64 `json:"dequeued"`
	// Cancelled 排队中被 ctx 取消的数 (含在 Dequeued 里)。
	Cancelled uint64 `json:"cancelled"`
}

// Snapshot 监控面 (GET /api/slots 的响应体)。全字段可由外部 JSON 消费。
type Snapshot struct {
	Config                      Config         `json:"config"`
	Active                      int            `json:"active"`       // 已授予未释放 (= running + waiting_user 的 turn 数)
	Queued                      int            `json:"queued"`       // 正在 FIFO 里等待的数
	TotalWorkers                int            `json:"totalWorkers"` // 全进程 worker 总数 (含 idle, 由 Router 上报)
	BySession                   map[string]int `json:"bySession"`    // sessionID → 该会话活跃 turn 数
	MaxWorkersPerSessionReached bool           `json:"maxWorkersPerSessionReached,omitempty"`
	Counter                     Counter        `json:"counters"`
	UpdatedAt                   time.Time      `json:"updatedAt"`
	Source                      string         `json:"source"` // 最近一次 Apply 的来源 ("boot" / "config" / "api")
}

// Controller 进程级槽位控制器。零值不可用, 用 NewController 构造。
type Controller struct {
	mu       sync.Mutex
	cfg      Config
	leases   map[string]*leaseMeta
	order    []string  // 授予顺序 (leaseID FIFO), Release 时从头找
	waiters  []*waiter // FIFO 等待队列
	seq      uint64
	workers  int               // Router 上报的 worker 总数
	byWorker map[string]string // workerID → leaseID (同 worker 同时只授一张, 重入即替)
	counter  Counter
	source   string
	updated  time.Time
}

// NewController 构造。cfg 会先 normalize 再存。
func NewController(cfg Config) *Controller {
	cfg = cfg.normalize()
	return &Controller{
		cfg:      cfg,
		leases:   map[string]*leaseMeta{},
		byWorker: map[string]string{},
		source:   "boot",
		updated:  time.Now(),
	}
}

// SetTotalWorkers 由 Router 上报全进程 worker 总数 (监控面用)。不是判定依据。
func (c *Controller) SetTotalWorkers(n int) {
	c.mu.Lock()
	c.workers = n
	c.mu.Unlock()
}

// Apply 在线换配置 (PATCH /api/slots 或配置热加载)。返回换完后的快照。
//
// 缩容不回溯: 已授予的 Lease 即使超出新 MaxActive 也继续有效, 只挡新授予 ——
// 把在跑的 turn 掐断的代价远大于"暂时超额"。扩容立即唤醒: 队列里的等待者按 FIFO
// 补进新空位。
func (c *Controller) Apply(cfg Config, source string) (Snapshot, error) {
	cfg = cfg.normalize()
	c.mu.Lock()
	c.cfg = cfg
	c.source = source
	c.updated = time.Now()
	c.pumpLocked()
	c.mu.Unlock()
	return c.Snapshot(), nil
}

// Request 申请一张 Lease。
//
//	enabled=false            → 直通授予, 不占槽 (active 不增, Snapshot 看不见);
//	父 Lease 继承 (Inherited) → 直通授予, 不占槽;
//	有空位                   → 立即授予;
//	没空位                   → 入 FIFO 等待, ctx 取消即出队报 ErrCancelled 语义 (err=ctx.Err())。
func (c *Controller) Request(ctx context.Context, req Request) (*Lease, error) {
	c.mu.Lock()
	if !c.cfg.Enabled || req.Inherited {
		c.counter.Granted++
		l := c.grantLocked(req)
		c.mu.Unlock()
		return l, nil
	}
	if len(c.waiters) >= c.cfg.MaxQueued {
		c.counter.Rejected++
		c.mu.Unlock()
		return nil, fmt.Errorf("%w (maxQueued=%d)", ErrQueueFull, c.cfg.MaxQueued)
	}
	// 同 worker 重入 (上一个 Lease 未释放又来申请) 直接复用: turn 循环里 cancel→重跑
	// 的竞态会产生这种重入, 两张 Lease 会双占槽。
	if id, ok := c.byWorker[req.WorkerID]; ok {
		for _, m := range c.leases {
			if m.lease.ID == id {
				c.mu.Unlock()
				return m.lease, nil
			}
		}
	}
	if len(c.leases) < c.cfg.MaxActive {
		c.counter.Granted++
		l := c.grantLocked(req)
		c.mu.Unlock()
		return l, nil
	}
	// 排队。
	c.counter.Enqueued++
	w := &waiter{req: req, ch: make(chan grantResult, 1), queue: true}
	c.waiters = append(c.waiters, w)
	c.mu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case g := <-w.ch:
		return g.lease, g.err
	case <-ctx.Done():
		// 出队。可能刚被 pump 授予 (ch 有值) —— 谁先谁赢:
		// 拿到 grant 就享用 (Release 由调用方负责), 否则计取消。
		select {
		case g := <-w.ch:
			return g.lease, g.err
		default:
		}
		c.mu.Lock()
		for i, x := range c.waiters {
			if x == w {
				c.waiters = append(c.waiters[:i], c.waiters[i+1:]...)
				break
			}
		}
		c.counter.Dequeued++
		c.counter.Cancelled++
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

// Cancel 释放指定 session+worker 的在册 Lease (worker cancel 走这里)。
// 匹配不到是无害空转 (幂等语义与 Lease.Release 对齐)。
func (c *Controller) Cancel(sessionID, workerID string) {
	c.mu.Lock()
	id, ok := c.byWorker[workerID]
	if !ok {
		c.mu.Unlock()
		return
	}
	if m, ok2 := c.leases[id]; ok2 && m.session == sessionID {
		// 不能直接拿 meta.lease.Release(): grantLocked 的 release 闭包要 c.mu,
		// 这里已持锁, 双锁自死。改为手动摘除 + 计数, 与 release 闭包同逻辑。
		delete(c.leases, id)
		delete(c.byWorker, workerID)
		for i, x := range c.order {
			if x == id {
				c.order = append(c.order[:i], c.order[i+1:]...)
				break
			}
		}
		c.pumpLocked()
	}
	c.mu.Unlock()
}

// grantLocked 发一张 Lease。调用方必须已持 c.mu。
//
// 功能关闭或继承授予是**直通**: 发真 Lease (Release 语义与占槽的一致, 调用方
// defer 不用分两种写法) 但不入 leases/byWorker —— 不占槽、Cancel 也不该命中它。
// 其余授予入册三张表 (leases / byWorker / order), Release 闭包整体摘除。
func (c *Controller) grantLocked(req Request) *Lease {
	c.seq++
	kind := req.Kind
	if kind == "" {
		kind = "turn"
	}
	l := &Lease{
		ID:        fmt.Sprintf("lease-%d", c.seq),
		SessionID: req.SessionID,
		WorkerID:  req.WorkerID,
		Kind:      kind,
		Inherited: req.Inherited,
		GrantedAt: time.Now(),
	}
	if !c.cfg.Enabled || req.Inherited {
		l.release = func() {} // 直通: 无槽可还
		return l
	}
	meta := &leaseMeta{lease: l, session: req.SessionID, worker: req.WorkerID}
	c.leases[l.ID] = meta
	c.byWorker[req.WorkerID] = l.ID
	c.order = append(c.order, l.ID)
	l.release = func() {
		c.mu.Lock()
		delete(c.leases, l.ID)
		if c.byWorker[req.WorkerID] == l.ID {
			delete(c.byWorker, req.WorkerID)
		}
		for i, x := range c.order {
			if x == l.ID {
				c.order = append(c.order[:i], c.order[i+1:]...)
				break
			}
		}
		c.pumpLocked()
		c.mu.Unlock()
	}
	return l
}

// pumpLocked 把空位按 FIFO 补给等待者。调用方必须已持 c.mu。
func (c *Controller) pumpLocked() {
	for len(c.waiters) > 0 && len(c.leases) < c.cfg.MaxActive {
		w := c.waiters[0]
		c.waiters = c.waiters[1:]
		c.counter.Dequeued++
		// 同 worker 重入检查 (等待期间被 Cancel 过的不重授)
		if id, ok := c.byWorker[w.req.WorkerID]; ok {
			if m, ok2 := c.leases[id]; ok2 {
				w.ch <- grantResult{lease: m.lease}
				continue
			}
		}
		c.counter.Granted++
		l := c.grantLocked(w.req)
		w.ch <- grantResult{lease: l}
	}
}

// Snapshot 当前状态的只读拷贝。
func (c *Controller) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	bySession := map[string]int{}
	for _, m := range c.leases {
		bySession[m.session]++
	}
	return Snapshot{
		Config:       c.cfg,
		Active:       len(c.leases),
		Queued:       len(c.waiters),
		TotalWorkers: c.workers,
		BySession:    bySession,
		Counter:      c.counter,
		UpdatedAt:    c.updated,
		Source:       c.source,
	}
}

// Config 返回当前配置 (判定用, 不走 Snapshot 的拷贝开销小径)。
func (c *Controller) Config() Config {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg
}
