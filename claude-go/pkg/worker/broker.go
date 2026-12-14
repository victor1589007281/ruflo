package worker

// broker.go —— 控制面侧: 把租约式任务队列包装成 agent.AgentRuntime 的远程实现。
//
// 数据流 (一次远程节点执行):
//
//	控制面                                          worker
//	  Pick(Placement) → remoteRuntime
//	  Execute → subscribe(taskID) → Enqueue ──────▶ PullWithCaps (钉住 worker:<name>)
//	                                                  ↓ 本地 runtime 真跑
//	  ◀── POST /cluster/node-events (started/output) ─┘  (顺带取回 cancel 指令)
//	  ◀── POST /cluster/complete|fail ────────────────┘
//	  队列状态 = 终态真源 → NodeEventDone / NodeEventFailed → 关闭事件通道
//
// 四条 fail-closed 规则 (这个包存在的意义就是不许静默成功):
//
//  1. 终态只认队列。worker 上报的 done/failed 事件**不会**被转发成终态 —— 事件
//     走 best-effort HTTP, 若拿它当终态, 丢包/伪造都会变成"成功"。
//  2. 结果载荷不可解析 = 失败。worker Complete 了但 Result 不是 StageResult 形状,
//     说明协议不匹配, 此时返回空产出并报成功等于把 bug 洗成"模型没话说"。
//  3. worker 掉线 = 失败。任务钉住的 worker 从注册表消失且超过宽限期仍无人拉取,
//     直接失败, 不让调用方等到节点超时 (等超时也会失败, 但归因会指向 LLM)。
//     已被拉走却租约过期的任务, 由队列的 reap 判失败 (MaxAttempts=1, 见下)。
//  4. 产物对控制面不可见 = 失败 (cwd 三档位, 见 settleWorkspace)。pvc 档读不到
//     worker 回执、git 档同步后找不到它报的提交, 都不许当成功 —— 编译门禁跑在
//     控制面的 <team.Cwd>/go.mod 上, "worker 说写了"不等于"门禁看得见"。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/agent"
	"github.com/anthropic/claude-go/pkg/cluster"
	"github.com/anthropic/claude-go/pkg/trace"
)

// 默认参数。
const (
	// DefaultMaxAttempts stage 任务的队列级尝试次数上限。
	//
	// **故意是 1**: design/01 §4.3 的"重试单层化"是这个仓踩过的坑 —— 图层
	// (NodeSpec.Retry) 与内层各自重试会把 1 次失败放大成 (1+6)×(1+3+限流20)。
	// 队列若再补一层重派, 就是第三层。所以 worker 崩溃时队列只判失败, 由**图层**
	// 的 RetryPolicy 重跑该节点; 那时死掉的 worker 已被租约剔除, Pick 自然换机器,
	// design/02 R3 验收的"节点 worker 崩溃自动重派"照样成立, 且只有一层重试。
	DefaultMaxAttempts = 1
	// DefaultPollInterval 控制面轮询队列终态的间隔。
	DefaultPollInterval = 300 * time.Millisecond
	// DefaultDeadWorkerGrace 钉住的 worker 从注册表消失后, 判"无人可拉"的宽限期。
	// 给足一次心跳抖动/重启的时间, 否则 worker 滚动升级期间的任务会被误杀。
	DefaultDeadWorkerGrace = 60 * time.Second
	// DefaultSubBuffer 单个任务的事件订阅缓冲。满了丢增量 (只是观测流)。
	DefaultSubBuffer = 64
	// cancelTombstoneTTL 取消标记的保留时长 (防 map 无界增长)。
	cancelTombstoneTTL = 30 * time.Minute
)

// BrokerOptions Broker 构造参数。
type BrokerOptions struct {
	// Queue 必填: 控制面任务队列 (与 cluster.Mount 挂的同一实例)。
	Queue *cluster.Queue
	// Registry 可空: worker 注册表。为空时 Sync/SyncLoop 不可用, 且失去
	// "钉住的 worker 已掉线"检查 (退化为等调用方 ctx 超时)。
	Registry *cluster.Registry
	// Workspace cwd 档位策略 (design/02 §3.3, 见 workspace.go)。
	// nil / Mode 空 = 不启用: 任务不带任何档位声明, worker 侧行为与改造前一字不变。
	Workspace *WorkspacePolicy
	// MaxAttempts 0 → DefaultMaxAttempts。
	MaxAttempts int
	// PollInterval 0 → DefaultPollInterval。
	PollInterval time.Duration
	// DeadWorkerGrace 0 → DefaultDeadWorkerGrace。
	DeadWorkerGrace time.Duration
	// Logf 可空 → 丢弃。
	Logf func(format string, args ...any)
}

// Broker 控制面侧的远程运行时工厂 + 事件汇聚点。
type Broker struct {
	q               *cluster.Queue
	reg             *cluster.Registry
	ws              *WorkspacePolicy
	gitLocks        controlGitLocks
	maxAttempts     int
	poll            time.Duration
	deadWorkerGrace time.Duration
	logf            func(string, ...any)

	mu        sync.Mutex
	subs      map[string]*subscription  // taskID → 订阅
	cancels   map[string]time.Time      // taskID → 取消时刻 (墓碑)
	runtimes  map[string]*remoteRuntime // runtime 名 → 实例 (跨 Sync 复用, 保住在途表)
	capsSig   map[string]string         // runtime 名 → 上次注册的能力签名
	lastAlive map[string]time.Time      // worker 名 → 最近一次在注册表里见到的时刻
}

type subscription struct {
	ch      chan agent.NodeEvent
	cancel  chan struct{} // 关闭 = 控制面要求取消 (唤醒 watcher)
	closeMu sync.Once
	dropped int
}

// NewBroker 构造 Broker。Queue 为空返回错误 —— 没有队列的 broker 只会静默无所作为。
func NewBroker(opt BrokerOptions) (*Broker, error) {
	if opt.Queue == nil {
		return nil, fmt.Errorf("worker: BrokerOptions.Queue 不能为空")
	}
	if opt.MaxAttempts <= 0 {
		opt.MaxAttempts = DefaultMaxAttempts
	}
	if opt.PollInterval <= 0 {
		opt.PollInterval = DefaultPollInterval
	}
	if opt.DeadWorkerGrace <= 0 {
		opt.DeadWorkerGrace = DefaultDeadWorkerGrace
	}
	if opt.Logf == nil {
		opt.Logf = func(string, ...any) {}
	}
	// 策略不自洽必须在启动时报错: "启用了 pvc 档但没写卷名"会让所有任务派成
	// 永远没人能拉的 pending, 表现为"团队卡住不动"。
	if err := opt.Workspace.Validate(); err != nil {
		return nil, err
	}
	return &Broker{
		q: opt.Queue, reg: opt.Registry, ws: opt.Workspace,
		maxAttempts: opt.MaxAttempts, poll: opt.PollInterval,
		deadWorkerGrace: opt.DeadWorkerGrace, logf: opt.Logf,
		subs: map[string]*subscription{}, cancels: map[string]time.Time{},
		runtimes: map[string]*remoteRuntime{}, capsSig: map[string]string{},
		lastAlive: map[string]time.Time{},
	}, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 事件回传端点
// ─────────────────────────────────────────────────────────────────────────────

// Mount 把事件回传端点挂到 mux (与 cluster.Mount 同一个 mux)。
func (b *Broker) Mount(mux *http.ServeMux) { b.MountAt(mux, DefaultEventsPath) }

// MountAt 指定路径挂载 (测试/自定义前缀用)。
func (b *Broker) MountAt(mux *http.ServeMux, path string) {
	mux.HandleFunc(path, b.handleEvents)
}

// handleEvents 处理 worker 的事件回传 POST: 校验方法与批次后交给 ingest 归约, 再把应答回写。
//
// 应答里带回 cancel 指令 —— 控制面要求取消时, worker 就是这样在下次上报/keepalive 时取回的。
func (b *Broker) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var batch EventBatch
	if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if strings.TrimSpace(batch.TaskID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "task_id 不能为空"})
		return
	}
	ack := b.ingest(batch)
	writeJSON(w, http.StatusOK, ack)
}

// writeJSON 写出一个 JSON 响应 (状态码 + body); 编码失败直接忽略, 此时响应头已发出, 无从补救。
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ingest 消费一批事件, 返回应答 (含取消指令)。导出给测试与进程内直连使用。
func (b *Broker) ingest(batch EventBatch) EventAck {
	b.mu.Lock()
	sub := b.subs[batch.TaskID]
	_, cancelled := b.cancels[batch.TaskID]
	b.pruneCancelsLocked()
	b.mu.Unlock()

	ack := EventAck{OK: true, Cancel: cancelled}
	if sub == nil {
		ack.Unknown = true
		return ack
	}
	for _, ev := range batch.Events {
		// 只转发观测事件; done/failed 由队列状态决定 (fail-closed 规则 1)。
		if ev.Kind != agent.NodeEventStarted && ev.Kind != agent.NodeEventOutput {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			// 缓冲满: 丢增量并计数。不阻塞 HTTP handler —— 阻塞会让 worker 卡在
			// 上报上, 把观测通道的背压传染给执行。
			b.mu.Lock()
			sub.dropped++
			ack.Dropped = sub.dropped
			b.mu.Unlock()
		}
	}
	return ack
}

// pruneCancelsLocked 清掉超过 cancelTombstoneTTL 的取消墓碑, 防 cancels 随任务数无界增长。
//
// 调用方必须持有 b.mu (名字里的 Locked 就是这个意思)。
func (b *Broker) pruneCancelsLocked() {
	if len(b.cancels) == 0 {
		return
	}
	cut := time.Now().Add(-cancelTombstoneTTL)
	for id, ts := range b.cancels {
		if ts.Before(cut) {
			delete(b.cancels, id)
		}
	}
}

// subscribe 为任务建订阅 (带缓冲的观测通道 + 取消唤醒通道) 并登记进 subs。
//
// 必须在 Enqueue **之前**调用: 反序会漏掉 worker 抢在订阅建立前上报的 started 事件。
func (b *Broker) subscribe(taskID string) *subscription {
	sub := &subscription{ch: make(chan agent.NodeEvent, DefaultSubBuffer), cancel: make(chan struct{})}
	b.mu.Lock()
	b.subs[taskID] = sub
	b.mu.Unlock()
	return sub
}

// unsubscribe 摘掉任务的订阅; 任务结束 (终态/失败/取消) 时调用, 否则 subs 会随任务数一直涨。
func (b *Broker) unsubscribe(taskID string) {
	b.mu.Lock()
	delete(b.subs, taskID)
	b.mu.Unlock()
}

// markCancel 记录取消并唤醒对应 watcher。
func (b *Broker) markCancel(taskID string) {
	b.mu.Lock()
	b.cancels[taskID] = time.Now()
	sub := b.subs[taskID]
	b.mu.Unlock()
	if sub != nil {
		sub.closeMu.Do(func() { close(sub.cancel) })
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// worker 注册表 → RuntimeRegistry 同步
// ─────────────────────────────────────────────────────────────────────────────

// RuntimeName 由 worker 名推导 runtime 名。
//
// 唯一的加工: worker 名以 "local-" 打头时加 "remote-" 前缀。因为
// `agent.isLocalRuntimeName` 按 "local-" 前缀判定本地, 一个叫 local-foo 的远程
// worker 会被 `Prefer:"local"` 误当成本地 runtime 加分 —— 那是把跨机执行伪装成
// 本机执行, 必须挡掉。
func RuntimeName(worker string) string {
	w := strings.TrimSpace(worker)
	if strings.HasPrefix(w, "local-") {
		return "remote-" + w
	}
	return w
}

// Sync 把注册表里存活的 worker 同步进 agent.RuntimeRegistry, 返回本轮存活的
// runtime 名 (升序)。
//
//   - 首次见到 / 能力变化 → Register(lease)
//   - 已注册且能力未变 → Heartbeat (续租)
//   - 掉线 → **什么都不做**: 交给 RuntimeRegistry 既有的租约过期剔除
//     (memRuntimeRegistry.alive), 这正是那套机制存在的理由。
//
// lease 应显著大于 Sync 间隔 (建议 ≥3 倍), 否则一次抖动就把 worker 摘掉。
//
// 算法解读：
//
//	原理：以"租约续期"代替显式上下线 —— 每个周期把注册表快照投影成 runtime 集合,
//	      首次见到或能力变化就 Register(lease), 否则 Heartbeat 续租; 掉线者不主动摘除。
//	关键不变量：能力签名必须与注册表返回的标签同源归一 (见 capsSignature)。签名不变就
//	      只能续租 —— 只有"首次/变更"才 Register, 否则注册动作就失去语义, 每轮都重注册。
//	代价与边界：每轮全量 Alive() 扫一遍注册表 (一次 KV 读), 周期越短开销越线性;
//	      Broker 未配 cluster.Registry 时本函数直接报错, 掉线判定退化为等调用方 ctx 超时。
//	设计权衡：掉线不做显式剔除, 交给 RuntimeRegistry 既有的租约过期剔除 —— 在这里再判一次
//	      会多出第二份"谁还活着"的真相, 两处判定迟早漂移。
func (b *Broker) Sync(reg agent.RuntimeRegistry, lease time.Duration) ([]string, error) {
	if reg == nil {
		return nil, fmt.Errorf("worker: Sync 需要 RuntimeRegistry")
	}
	if b.reg == nil {
		return nil, fmt.Errorf("worker: Broker 未配置 cluster.Registry, 无法同步")
	}
	alive, err := b.reg.Alive()
	if err != nil {
		return nil, fmt.Errorf("worker: 读取 worker 注册表失败: %w", err)
	}
	now := time.Now()
	var names []string
	for _, w := range alive {
		if strings.TrimSpace(w.Name) == "" || !acceptsStage(w.Kinds) {
			continue
		}
		if isEphemeral(w.Caps) {
			// 一次性 worker (k8s-job 起的那种) 不是常驻算力: 它只认领控制面钉给它的
			// 那一条任务, 跑完就随 pod 一起消失。把它注册成可被 Pick 选中的 runtime,
			// 会让别的节点被派过去然后一直 pending 到宽限期结束才失败。
			continue
		}
		name := RuntimeName(w.Name)
		caps := RuntimeCapsFromLabels(w.Caps)
		sig := capsSignature(w.Caps)

		b.mu.Lock()
		// 顺手记下"此刻还活着": workerAbsentSince 要拿这个时刻当掉线起算点,
		// 而它读的是同一份注册表快照, 两处口径必须一致。
		b.lastAlive[w.Name] = now
		rt, known := b.runtimes[name]
		if !known {
			rt = &remoteRuntime{b: b, name: name, worker: w.Name, caps: caps, inflight: map[string]string{}}
			b.runtimes[name] = rt
		} else {
			rt.setCaps(caps)
		}
		// 签名比对而不是无条件 Register: 标签顺序无关 (capsSignature 已排序), 所以只有
		// 真的增删了能力才算"变化", 一次顺序抖动不该触发重注册。
		changed := b.capsSig[name] != sig
		b.capsSig[name] = sig
		b.mu.Unlock()

		if !known || changed {
			reg.Register(rt, lease)
			b.logf("[broker] runtime %s 已注册 (worker=%s caps=%v lease=%s)", name, w.Name, w.Caps, lease)
		} else {
			reg.Heartbeat(name)
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// SyncLoop 周期同步 (阻塞直到 ctx 取消)。首轮立即执行。
func (b *Broker) SyncLoop(ctx context.Context, interval time.Duration, reg agent.RuntimeRegistry, lease time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := b.Sync(reg, lease); err != nil {
			b.logf("[broker] 同步 worker 注册表失败: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Runtime 直接取一个远程 runtime (不经注册表同步; 测试与显式接线用)。
func (b *Broker) Runtime(workerName string, caps agent.RuntimeCaps) agent.AgentRuntime {
	name := RuntimeName(workerName)
	b.mu.Lock()
	defer b.mu.Unlock()
	if rt, ok := b.runtimes[name]; ok {
		rt.setCaps(caps)
		return rt
	}
	rt := &remoteRuntime{b: b, name: name, worker: workerName, caps: caps, inflight: map[string]string{}}
	b.runtimes[name] = rt
	return rt
}

// acceptsStage 判断 worker 声明的 kinds 是否接受 stage 任务; 未声明视为接受全部。
func acceptsStage(kinds []string) bool {
	if len(kinds) == 0 {
		return true // 未声明 = 接受全部 (与 Queue.PullFor 的 kinds 语义一致)
	}
	for _, k := range kinds {
		if strings.EqualFold(strings.TrimSpace(k), TaskKindStage) {
			return true
		}
	}
	return false
}

// isEphemeral worker 是否自称一次性 (见 CapEphemeral)。
func isEphemeral(caps []string) bool {
	for _, c := range caps {
		if strings.EqualFold(strings.TrimSpace(c), CapEphemeral) {
			return true
		}
	}
	return false
}

// capsSignature 把能力标签归一成签名 (排序后拼接), 用于判断"能力是否变化"。
//
// 先排序再拼接是关键: 标签顺序与语义无关, 不归一的话注册表返回顺序一变就会被误判成能力变化。
func capsSignature(caps []string) string {
	s := append([]string(nil), caps...)
	sort.Strings(s)
	return strings.Join(s, ",")
}

// workerAbsentSince 返回该 worker 从注册表消失的起始时刻; 仍存活返回零值。
func (b *Broker) workerAbsentSince(name string) time.Time {
	if b.reg == nil {
		return time.Time{}
	}
	alive, err := b.reg.Alive()
	if err != nil {
		return time.Time{} // 读不出来时不做掉线判定 (宁可等超时, 不误杀)
	}
	for _, w := range alive {
		if w.Name == name {
			b.mu.Lock()
			b.lastAlive[name] = time.Now()
			b.mu.Unlock()
			return time.Time{}
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	ts, ok := b.lastAlive[name]
	if !ok {
		// 从未见过 (例如 Runtime() 手工构造的 runtime): 以首次询问时刻起算。
		ts = time.Now()
		b.lastAlive[name] = ts
	}
	return ts
}

// ─────────────────────────────────────────────────────────────────────────────
// remoteRuntime —— AgentRuntime 的远程实现
// ─────────────────────────────────────────────────────────────────────────────

type remoteRuntime struct {
	b      *Broker
	name   string // runtime 名 (放置策略里的身份)
	worker string // cluster worker 名 (钉住标签用)

	// workerFor 由任务 ID 推导钉住的 worker 名 (nil = 用固定的 r.worker)。
	// k8s-job runtime 用它: 那里的 worker 是**现造**的一次性身份, 而 taskID 要到
	// Execute 内部才生成, 于是两者必须由同一个函数推导 (见 k8sjob.go)。
	workerFor func(taskID string) string
	// launch 入队成功之后、开始等待之前的钩子 (nil = 没有额外动作)。
	//
	// 远程 runtime 的通用形状是"入队 + 等人来拉"; k8s-job 只是在入队之后多做一件事
	// —— 把那个拉取者 (一个跑 claude-go-worker 的 Job) 也创建出来。返回的监视器
	// 会被交给 watch, 让它能看见"Job 起不来"这类队列侧完全看不见的失败。
	// 返回错误 ⇒ Execute **同步**报错 (调用方立刻失败, 而不是拿到一个永远不出事件
	// 的通道)。
	launch func(ctx context.Context, taskID string) (taskSupervisor, error)

	mu       sync.Mutex
	caps     agent.RuntimeCaps
	inflight map[string]string // "runID/nodeID" → taskID
}

// taskSupervisor 一次执行的**执行者侧**监视器 (队列看不见的那一半)。
//
// 队列只知道"任务还没人拉"; 它不知道那个本该来拉的东西是不是压根没起来。
// k8s-job 的实现就在看这个: 镜像拉不到 / PVC 挂不上 / 配置错 / 被 OOMKill。
type taskSupervisor interface {
	// check 控制面每个轮询周期调用一次 (任务尚未终态时)。
	// 返回非 nil ⇒ 立刻判该节点失败, 错误原文带回调用方。
	check() error
	// cleanup watch 结束时调用一次 (成功/失败/取消都会走到)。
	cleanup()
}

// Name 返回 runtime 名 (放置策略里的身份, 由 worker 名经 RuntimeName 推导)。
func (r *remoteRuntime) Name() string { return r.name }

// Capabilities 返回当前能力声明; 能力会被 Sync 热更新, 故加锁读。
func (r *remoteRuntime) Capabilities() agent.RuntimeCaps {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.caps
}

// setCaps 更新能力声明 (worker 重新注册时标签可能变化, 同一个 runtime 实例要跟着改)。
func (r *remoteRuntime) setCaps(c agent.RuntimeCaps) {
	r.mu.Lock()
	r.caps = c
	r.mu.Unlock()
}

// Execute 入队一个 stage 任务并返回流式事件通道。
//
// 通道一定会被关闭 (与 localRuntime 同一契约, 否则调用方 range 不结束)。
//
// 算法解读：
//
//	原理：派发 = "先钉住一台 worker, 再把任务放进队列"。本函数只做派发的前半段 (求解
//	      工作区、算能力要求、入队), 真正的等待与状态归约在 watch 里。
//	关键不变量：订阅必须先于入队 (见下)。worker 一拉到任务就可能立刻上报 started,
//	      反序会让这批事件落在没有订阅者的窗口里 —— 事件是观测流, 丢了不报错, 只静默少一截。
//	代价与边界：任务 ID 由控制面先生成, 于是 launch/入队失败时队列里可能留下一条钉着
//	      不存在 worker 的死记录 (见下方注释); 对正确性无害, 但清掉它要给 pkg/cluster 加接口。
//	设计权衡：所有失败一律**同步**返回 (工作区求解、握手、入队、launch), 而不是返回一个
//	      永远不出事件的通道 —— 后者会把"派不出去"变成调用方等到超时, 归因还指向 LLM。
func (r *remoteRuntime) Execute(ctx context.Context, task agent.RuntimeNodeTask) (<-chan agent.NodeEvent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// 任务 ID 先生成: pvc 档的握手令牌就是它 (Queue.Enqueue 接受调用方指定的 ID)。
	taskID := trace.NewID("task")

	// cwd 档位声明。团队名取自 Placement.AffinityKey —— 那正是 factory 用
	// RunMetadata.Team 填的分组键 (factory.go Placement()), 与 git 分支同粒度。
	team := ""
	if task.Placement != nil {
		team = task.Placement.AffinityKey
	}
	wsReq, err := r.b.ws.resolve(task.Workspace, team, task.RunID, taskID)
	if err != nil {
		return nil, fmt.Errorf("%s: 工作区声明求解失败: %w", r.name, err)
	}

	// 钉住哪个 worker: 固定身份 (常驻 worker) 或由任务 ID 现推 (k8s-job 的一次性 worker)。
	pinned := r.worker
	if r.workerFor != nil {
		pinned = r.workerFor(taskID)
	}
	// 能力要求是三处求并: 放置策略声明的 + 钉住 worker 的身份标签 (保证只有那台拉得动)
	// + 工作区档位追加的。少任何一处都会派出一条没人能拉的任务。
	require := MergeCaps(PlacementCaps(task.Placement), []string{WorkerCap(pinned)}, r.b.ws.RequireCaps())
	st := StageTask{
		RunID: task.RunID, NodeID: task.NodeID, SessionID: task.SessionID, Role: task.Role,
		SystemPrompt: task.SystemPrompt, UserPrompt: task.UserPrompt,
		Workspace: task.Workspace, ToolProfile: task.ToolProfile,
		ToolAllow: cloneStringsPtr(task.ToolAllow), ToolDeny: append([]string(nil), task.ToolDeny...),
		MaxTurns: task.MaxTurns, ModelAlias: strings.TrimSpace(task.ModelAlias), Require: require,
		RecallDone: task.RecallDone,
	}
	wsReq.apply(&st)

	// pvc 档: 派任务**之前**在共享卷上写下握手文件。
	// 同步失败 (卷没挂上/不可写) 直接让 Execute 报错 —— 调用方立刻失败, 而不是拿到
	// 一个注定被 worker 拒绝的任务再等一轮。
	if wsReq != nil && wsReq.Mode == WorkspaceModePVC {
		if err := r.b.writeControlHandshake(wsReq, taskID); err != nil {
			return nil, fmt.Errorf("%s: %w", r.name, err)
		}
	}

	payload, err := EncodeStageTask(st)
	if err != nil {
		return nil, err
	}

	// 先订阅再入队: 反序会漏掉 worker 抢在订阅之前上报的 started 事件。
	sub := r.b.subscribe(taskID)

	if _, err := r.b.q.Enqueue(cluster.Task{
		ID: taskID, Kind: TaskKindStage,
		RunID: task.RunID, NodeID: task.NodeID,
		Payload: payload, RequireCaps: require,
		MaxAttempts: r.b.maxAttempts,
	}); err != nil {
		r.b.unsubscribe(taskID)
		// 入队失败必须**同步**报错: 调用方据此立刻失败/换 runtime,
		// 而不是拿到一个永远不出事件的通道。
		return nil, fmt.Errorf("%s: 入队失败: %w", r.name, err)
	}

	// 登记在途表: Cancel 只能靠它把 (runID, nodeID) 映射回 taskID, 进而标记取消。
	key := inflightKey(task.RunID, task.NodeID)
	r.mu.Lock()
	r.inflight[key] = taskID
	r.mu.Unlock()

	// 执行者侧的准备 (k8s-job: 创建那个 Job)。失败必须**同步**报错。
	// 注意: 队列里那条任务此时已经存在, 而它钉住的 worker 永远不会出现 —— 它是一条
	// 谁也拉不走的死记录。对正确性无害 (没人能执行它), 但确实是垃圾; 彻底清掉要给
	// Queue 加一个控制面侧的作废接口 (pkg/cluster 改动), 本轮未做。
	var sup taskSupervisor
	if r.launch != nil {
		s, lerr := r.launch(ctx, taskID)
		if lerr != nil {
			r.b.unsubscribe(taskID)
			r.b.cleanupHandshake(wsReq, taskID)
			r.mu.Lock()
			delete(r.inflight, key)
			r.mu.Unlock()
			return nil, fmt.Errorf("%s: %w", r.name, lerr)
		}
		sup = s
	}

	out := make(chan agent.NodeEvent, 16)
	go r.watch(ctx, taskID, key, pinned, task, wsReq, sub, sup, out)
	return out, nil
}

// Cancel 取消一个在途节点。
//
// 跨进程取消是**异步**的: 标记取消 → worker 下一次事件上报/keepalive 时取回
// 指令 → 取消本地执行。控制面侧不等它, 立刻判失败并关闭事件通道 (与 localRuntime
// 的"cancel 后 runner 报错"语义对齐)。取消之后即使 worker 又 Complete 了,
// 控制面也不会把它翻回成功 —— 一次执行只允许有一个终态。
func (r *remoteRuntime) Cancel(runID, nodeID string) error {
	key := inflightKey(runID, nodeID)
	r.mu.Lock()
	taskID, ok := r.inflight[key]
	r.mu.Unlock()
	if !ok {
		return fmt.Errorf("%s: 无进行中的节点 %s/%s", r.name, runID, nodeID)
	}
	r.b.markCancel(taskID)
	return nil
}

// inflightKey 拼出在途表的键; Execute 写入与 Cancel 查询必须用同一套键, 否则取消找不到任务。
func inflightKey(runID, nodeID string) string { return runID + "/" + nodeID }

// watch 把队列状态 + 事件流归约成一条事件流, 结束时关闭 out。
//
// pinned 为本任务钉住的 worker 名 (掉线判定用); sup 可空 (k8s-job 才有, 见
// taskSupervisor)。
//
// 算法解读：
//
//	原理：一个事件多路复用器 —— 把"worker 推来的增量事件"与"队列里的权威状态"归约成
//	      调用方看到的单一事件流, 只在队列状态到终态时才产出终态事件。
//	关键不变量：**终态必须送达**。增量可以丢 (缓冲满即丢), 终态不能丢 —— 丢掉终态会被
//	      CollectRuntimeOutput 读成"空产出 + nil 错误" = 静默成功 (见 term 的两段式发送)。
//	代价与边界：每个在途任务一个 goroutine, 且每个 poll 周期查一次任务状态; pending 期间
//	      还要按宽限期扫注册表判掉线, 所以 poll 间隔直接决定控制面的 KV 读放大。
//	设计权衡：终态只认队列 (fail-closed 规则 1), worker 的 done/failed 事件一律不转发 ——
//	      代价是终态比 worker 实际完成晚一个 poll 周期, 换来丢包/伪造不能变成"成功"。
func (r *remoteRuntime) watch(ctx context.Context, taskID, key, pinned string, task agent.RuntimeNodeTask,
	wsReq *workspaceRequest, sub *subscription, sup taskSupervisor, out chan agent.NodeEvent) {

	defer close(out)
	defer r.b.unsubscribe(taskID)
	// 执行者侧收尾 (k8s-job: 删 Job / 还并发名额)。放在最外层 defer:
	// 无论走哪条返回路径都必须还回去, 漏一次就永久少一个名额。
	if sup != nil {
		defer sup.cleanup()
	}
	// 握手文件是 per-task 的, 任务一结束就清掉 (共享卷上不留垃圾)。
	defer r.b.cleanupHandshake(wsReq, taskID)
	defer func() {
		r.mu.Lock()
		delete(r.inflight, key)
		r.mu.Unlock()
	}()

	// 增量事件: 非阻塞发送, 满则丢 (观测流)。
	fwd := func(ev agent.NodeEvent) {
		select {
		case out <- ev:
		default:
		}
	}
	// 终态: **必须**送达, 否则 CollectRuntimeOutput 会把"没有终态"读成空产出+nil
	// 错误 = 静默成功。只在调用方连 ctx 都取消了才放弃。
	// 送终态前先把已到达的增量清空 —— worker 是"先冲刷事件再回报终态", 若这里直接
	// 收摊, 最后一批增量就永远送不出去了。
	term := func(ev agent.NodeEvent) {
		for {
			select {
			case pending := <-sub.ch:
				fwd(pending)
				continue
			default:
			}
			break
		}
		// 先试非阻塞送: out 有缓冲, 正常情况下这一步就成了。
		//
		// ⚠️ 必须先试这一下。若直接写 `select { case out<-ev; case <-ctx.Done() }`,
		// 在**调用方已取消**的情况下两个分支同时就绪, Go 随机挑一个 —— 终态就有一半
		// 概率被丢掉, 而丢掉终态正是 CollectRuntimeOutput 读成"空产出 + nil 错误"
		// = 静默成功的那条路。"因取消而失败"与"静默成功"是两件完全不同的事,
		// 不能靠掷骰子决定。
		select {
		case out <- ev:
			return
		default:
		}
		// 缓冲真的满了才阻塞等 (调用方连 ctx 都取消了就放弃)。
		select {
		case out <- ev:
		case <-ctx.Done():
		}
	}
	failed := func(format string, args ...any) {
		term(agent.NodeEvent{Kind: agent.NodeEventFailed, RunID: task.RunID, NodeID: task.NodeID,
			Err: fmt.Sprintf(format, args...)})
	}

	t := time.NewTicker(r.b.poll)
	defer t.Stop()
	pendingSince := time.Now()

	for {
		select {
		case <-ctx.Done():
			// 调用方取消 (节点超时 / 图运行被取消): 通知 worker 别白跑, 并诚实报失败。
			r.b.markCancel(taskID)
			failed("%s: 已取消 (%v)", r.name, ctx.Err())
			return

		case <-sub.cancel:
			failed("%s: 已被取消 (Cancel)", r.name)
			return

		case ev := <-sub.ch:
			fwd(ev)

		case <-t.C:
			ct, err := r.b.taskState(taskID)
			if err != nil {
				failed("%s: 查询任务 %s 状态失败: %v", r.name, taskID, err)
				return
			}
			switch ct.Status {
			case "completed":
				res, perr := decodeStageResult(ct.Result)
				if perr != nil {
					// fail-closed 规则 2: 协议不匹配不许洗成空产出的成功。
					failed("%s: 任务 %s 回报完成但结果不可解析: %v", r.name, taskID, perr)
					return
				}
				// fail-closed 规则 4 (cwd 三档位): worker 说完成了, 但产物必须**真的
				// 对控制面可见** —— pvc 档验回执, git 档同步分支并验提交可达。
				// 不验就等于相信"远程写的文件门禁看得见", 而那恰是上一轮记账的缺口。
				if wsErr := r.b.settleWorkspace(ctx, wsReq, taskID, res.Workspace); wsErr != nil {
					failed("%s: %v", r.name, wsErr)
					return
				}
				term(agent.NodeEvent{Kind: agent.NodeEventDone, RunID: task.RunID, NodeID: task.NodeID,
					Output: res.Output})
				return
			case "failed":
				msg := strings.TrimSpace(ct.Err)
				if msg == "" {
					msg = "worker 回报失败但未给出原因"
				}
				failed("%s: %s", r.name, msg)
				return
			case "pending":
				// 有监视器时 (k8s-job): 用它取代"worker 掉线"判定。
				// 理由是归因: 一次性 worker 本来就还没出现在注册表里, 拿常驻 worker
				// 那套去判会得到"worker 已掉线"——对着一个从来没起来过的 Job 说它掉线
				// 是误导, 而真原因 (ImagePullBackOff / PVC 挂不上) 监视器看得见。
				if sup != nil {
					if err := sup.check(); err != nil {
						failed("%s: %v", r.name, err)
						return
					}
					break
				}
				// fail-closed 规则 3: 钉住的 worker 掉线且宽限期已过 → 无人可拉。
				// 先看等待时长再查注册表: 查注册表要扫一遍 KV 桶, 不该每个轮询周期都做。
				if time.Since(pendingSince) <= r.b.deadWorkerGrace {
					break
				}
				if since := r.b.workerAbsentSince(pinned); !since.IsZero() &&
					time.Since(maxTime(since, pendingSince)) > r.b.deadWorkerGrace {
					failed("%s: worker %s 已掉线, 任务 %s 无人可拉 (等待 %s)",
						r.name, pinned, taskID, time.Since(pendingSince).Round(time.Second))
					return
				}
			case "leased":
				pendingSince = time.Now() // 已被拉走: 掉线判定交给队列租约
				// 已经在跑了也要看一眼执行者: 队列租约默认 5min, 而 pod 被 OOMKilled
				// 是立刻可见的。不看就要白等一个租约周期。
				if sup != nil {
					if err := sup.check(); err != nil {
						failed("%s: %v", r.name, err)
						return
					}
				}
			}
		}
	}
}

// maxTime 返回两个时刻中较晚的一个。
func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// taskState 查询任务状态, 并在租约已过期时**逼队列做一次回收**。
//
// 为什么需要这一步: Queue.reapLocked 只在 Pull/List 里被调用, Get 不回收。一个
// worker 拉走任务后进程被 kill, 若集群里恰好没有其他 worker 在 Pull, 该任务会
// 永远停在 leased —— 控制面就永远等不到终态 (静默挂死)。这里主动 List 一次触发
// 回收, 再读一遍状态。
//
// 算法解读：
//
//	原理：把"读一次任务状态"变成"读 → 租约过期则触发回收 → 再读", 用一次额外 List 把
//	      队列里那条不会自愈的 leased 记录推进到终态。
//	关键不变量：只有真的过期 (LeaseUntil > 0 且早于当前毫秒) 才触发回收。LeaseUntil<=0
//	      表示"没有租约"而不是"租约过期", 误判会让每次轮询都白跑一遍队列。
//	代价与边界：回收是**全局**的 —— List 会顺带回收所有过期任务而不只是本任务; 这是刻意的,
//	      但也意味着这个函数的开销与队列规模相关, 不能放进高频路径。
//	设计权衡：本可以在 watch 里自己判租约超时, 但那样控制面与队列就有了两份租约判定;
//	      让队列做唯一裁判, 代价是每个过期任务多一次 List。
func (b *Broker) taskState(taskID string) (*cluster.Task, error) {
	ct, err := b.q.Get(taskID)
	if err != nil {
		return nil, err
	}
	// LeaseUntil 是毫秒时间戳, 0 表示这条任务没有租约 (不是"租约已过期")。
	if ct.Status == "leased" && ct.LeaseUntil > 0 && ct.LeaseUntil < time.Now().UnixMilli() {
		if _, lerr := b.q.List(); lerr != nil {
			return nil, lerr
		}
		return b.q.Get(taskID)
	}
	return ct, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 控制面侧的工作区处理 (design/02 §3.3 cwd 三档位)
// ─────────────────────────────────────────────────────────────────────────────

// writeControlHandshake pvc 档: 派任务前在共享卷上留下控制面的握手文件。
func (b *Broker) writeControlHandshake(req *workspaceRequest, taskID string) error {
	fi, err := os.Stat(req.Path)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("pvc 档: 控制面侧看不到工作区目录 %s (%v) —— "+
			"pvc 档要求控制面与 worker 挂同一个 RWX 卷且路径一致", req.Path, err)
	}
	pruneHandshakes(req.Path)
	if err := writeHandshake(req.Path, taskID, "control", handshakeNote{
		Volume: req.Volume, TaskID: taskID, Who: "control-plane", Dir: req.Path}); err != nil {
		return fmt.Errorf("pvc 档: %w", err)
	}
	return nil
}

// cleanupHandshake 任务结束后清掉本任务的握手文件 (best-effort)。
func (b *Broker) cleanupHandshake(req *workspaceRequest, taskID string) {
	if req == nil || req.Mode != WorkspaceModePVC || req.Path == "" {
		return
	}
	_ = os.Remove(handshakePath(req.Path, taskID, "control"))
	_ = os.Remove(handshakePath(req.Path, taskID, "worker"))
}

// settleWorkspace worker 回报完成后, 控制面这一侧的"产物真的可见吗"校验。
//
//	local  不做额外校验 (路径一致是它唯一能给的保证; 跨机产码请用 pvc/git)。
//	pvc    必须能读到 worker 写的回执 —— 读不到就说明两边不是同一份数据,
//	       于是 worker 写的代码门禁也看不见。
//	git    fetch + ff-only 合入 team.Cwd, 并校验 worker 报的提交在里面。
//	       这一步做完, <team.Cwd>/go.mod 上的编译门禁才真的看得到远程产码。
func (b *Broker) settleWorkspace(ctx context.Context, req *workspaceRequest, taskID string, rep *WorkspaceReport) error {
	if req == nil {
		return nil
	}
	switch req.Mode {
	case WorkspaceModePVC:
		note, err := readHandshake(req.Path, taskID, "worker")
		if err != nil {
			return fmt.Errorf("pvc 档: worker 回报完成, 但控制面在共享卷 %s 上读不到它的回执 "+
				"%s (%v) ⇒ 两边不是同一份数据, worker 写的产物对编译门禁不可见, 拒绝当成功",
				req.Path, filepath.Join(handshakeDir, taskID+".worker"), err)
		}
		if req.Volume != "" && note.Volume != "" &&
			!strings.EqualFold(strings.TrimSpace(note.Volume), strings.TrimSpace(req.Volume)) {
			return fmt.Errorf("pvc 档: worker 回执声明的卷是 %q, 控制面要求 %q; 拒绝当成功",
				note.Volume, req.Volume)
		}
		return nil
	case WorkspaceModeGit:
		if req.Git == nil {
			return fmt.Errorf("git 档: 内部错误, 任务缺少 git 声明")
		}
		commit := ""
		if rep != nil {
			commit = strings.TrimSpace(rep.Commit)
			if !rep.Changed && !rep.Pushed {
				// 本阶段没产文件 (评审/分析类阶段的正常情况)。仍然要同步一次:
				// 分支上可能有**并发分片**推上来的提交, 不同步门禁就看不到它们。
				commit = ""
			}
		} else {
			// 老 worker / 协议漂移: 没有工作区回报就无法判断推没推。仍然同步,
			// 但不做提交可达校验 (无从校验), 并留日志。
			b.logf("[broker] git 档: 任务 %s 的结果里没有工作区回报, 只做同步不做提交校验", taskID)
		}
		if req.Path != "" {
			// 串行化: 多个远程节点可能同时完成, 都要往同一个 team.Cwd 里 fetch/merge。
			unlock := b.gitLocks.lock(req.Path)
			defer unlock()
			if err := gitSyncControl(ctx, req.Path, req.Git, commit); err != nil {
				return err
			}
		} else if commit != "" {
			b.logf("[broker] git 档: 控制面无团队 cwd, 跳过同步 (worker 已推送 %s, 无编译门禁)", shortSHA(commit))
		}
		if rep != nil && rep.Changed && !rep.Pushed {
			return fmt.Errorf("git 档: worker 报告有 %d 个文件改动但没推上去 (note=%q); "+
				"产物对下一阶段与编译门禁都不可见, 拒绝当成功", rep.Files, rep.Note)
		}
		return nil
	}
	return nil
}

// decodeStageResult 解码 worker 回报的结果载荷, 并校验协议标记。
//
// 算法解读：
//
//	原理：这是 worker → 控制面的协议入口, 三重把关: 载荷非空、JSON 可解、Proto 标记相符。
//	关键不变量：标记不符一律**报错**, 绝不返回"空结果 + nil 错误" —— 那会被上层当成
//	      "模型没话说"的成功, 把协议不匹配洗成一次正常产出 (fail-closed 规则 2)。
//	代价与边界：只认本包的结果形状, 老 worker / 改造前的回显桩会被判失败; 这是刻意的,
//	      宁可让协议漂移立刻可见, 也不要它悄悄退化成空产出。
func decodeStageResult(raw json.RawMessage) (StageResult, error) {
	var res StageResult
	if len(raw) == 0 {
		return res, errors.New("结果载荷为空")
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return res, err
	}
	// 协议标记不符 = 对端不是本包的 worker (例如改造前的回显桩)。
	// 不认它, 否则空产出会被当成"模型没话说"的成功。
	if res.Proto != ResultProto {
		return res, fmt.Errorf("结果协议标记不符: 期望 %q, 实得 %q", ResultProto, res.Proto)
	}
	return res, nil
}
