package graph

// engine.go —— ready-set 并行调度器 (design/01 §4.3 执行模型)。
//
// 调度语义 (与任务规格逐条对应):
//  1. Run 先 Validate; Resume 时重放 journal, completed 节点作为缓存产出跳过执行,
//     并按 journal 重建上一轮的动态展开与 map 分片集 (不重新问 runner, 见 §4.2)。
//  2. 节点就绪 = 全部入边的 From 已达终态 (completed/failed/skipped)。就绪后逐条
//     入边判定: From=skipped ⇒ 本边不满足; From=completed/failed ⇒ 用边 Condition
//     对该前驱结果求值 (空条件恒真; `fail` 条件即"失败分支路由")。
//     join 语义**默认 OR-join**: 至少一条入边满足才执行, 否则整节点 skipped。
//     这是 v1 决策且仍是缺省: 对抗模式"评分不过走重做边、过了走下一步边"两条边汇入
//     同一下游时, 必然只有一条满足, AND 会把该下游永远饿死, 故默认取 OR。
//     ✅ 现在可声明 (NodeSpec.Join / GraphPolicies.DefaultJoin = "and"): 汇总类节点
//     "拿不全上游就是废产出"的语义此前只能在 runner 里手工复刻 (orchestrated 的级联
//     闸), 那是补丁不是能力。**未声明时逐字节与改造前一致。** AND 不满足的终态按成因
//     分两种 (joinVerdict): 上游未成功 ⇒ failed(级联); 上游都成功但条件不成立 ⇒ skipped。
//     入度 0 节点直接就绪执行。skipped 沿"skipped 前驱边不满足"规则自然级联。
//  3. 就绪节点最多 MaxParallel (默认 4) 并发, goroutine+chan 收结果;
//     每个节点 ctx 注入 trace NodeID, TimeoutSec>0 时叠加 deadline。
//  4. 节点执行单元按 Kind 分派 (execNode):
//     agent/gate  = retry 环 (外, 指数退避) 内嵌 loop 环 (内, §4.4);
//     map         = 扇出 N 个分片, **重试在分片级** (见 fanout.go);
//     reduce      = 等 map 组终态后聚合 (确定性策略零 LLM, 见 fanout.go);
//     loop-group  = 组内子图整体循环, 每轮复用同一个 scheduleDAG (见 group.go);
//     subgraph    = 引用另一张已注册的图, 复用同一个 scheduleDAG (见 subgraph.go);
//     human       = 零 LLM 零 runner: 查 journal 有无答复, 没有就挂起 (见 suspend.go)。
//  5. PrevOutputs 只含直接前驱中 completed 的 (与该前驱的边条件是否满足无关)。
//  6. 全部节点终态后: completed=全 completed; failed=无 completed; 其余 partial。
//  7. journal 每个状态迁移都 Append; Append 出错不中断执行, 错误累积到返回值。
//  8. ctx 取消: 未跑节点不再调度, 在跑节点等待收尾, Status=failed, error 含 ctx.Err()。
//  9. 挂起 (NodeStatusSuspended, 见 suspend.go): 节点跑过但没跑完。**不进终态表**,
//     于是它的下游永不就绪; 本次运行以 Status=suspended 收尾, 答复/额度到位后 resume
//     续跑 (Replay 重建挂起态与答复, 经 NodeInput.Revive 交回节点)。
//     只有声明了 Suspend 的节点与 human 节点能产生它 —— 未声明时该状态不可达。
//
// 并发闸有两层, 这是刻意的 (别改成单闸):
//   - 顶层节点受 running < maxPar 约束 (与改造前完全一致);
//   - 嵌套层的**叶子**节点 (map 分片 / loop-group 组内节点) 从 run 级 nestSem
//     (容量同样是 maxPar) 取票。容器节点 (map / loop-group 自身) **绝不取票** ——
//     若容器也取票, maxPar=1 时容器占着唯一的票、它自己的子任务永远拿不到票, 死锁。
//     代价是极端情况峰值 runner 并发 ≤ 2×maxPar (顶层满 + 嵌套满), 这是有意的取舍:
//     容器节点自己不烧 token, 让它占着顶层槽位换来嵌套层不被饿死。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/trace"
	"github.com/anthropic/claude-go/pkg/types"
)

// 图运行状态常量 (RunStatus*) 与"设计 8 态 vs 图层 6 态"的逐条对账见 runstatus.go。

// Engine 图执行引擎。零值不可用: 必须注入 Runner;
// Journal 为 nil 时退化为进程内 MemoryJournal (无持久化), Hooks 为 nil 时用 NopBus。
type Engine struct {
	Runner      NodeRunner
	Journal     Journal
	Hooks       HookBus // nil → NopBus
	MaxParallel int     // 引擎级并发上限; spec.Policies.MaxParallel 优先; 双 0 → 4

	// Interceptors 节点执行切面链 (design/01 §4.10)。[0] 最外层, 顺序即语义:
	// BudgetManager 必须在 EvolutionRecorder 外层, 否则超预算被拒的节点也会被
	// 记一条轨迹, 污染 design/03 的学习数据。重名会在 Run 开头被拒 (Name 用于
	// journal 归因)。空链 = 零开销直通 (chainNode 不包任何一层)。
	Interceptors []NodeInterceptor

	// sleepFn 重试退避的测试注入点; nil = 真实 ctx 感知休眠。
	// 返回 false 表示 ctx 已取消, 应停止重试。
	sleepFn func(ctx context.Context, d time.Duration) bool
}

// RunOpts 一次图运行的选项。
type RunOpts struct {
	RunID     string // 空 → trace.NewRunID(spec.Name)
	Objective string
	Params    map[string]string
	Resume    bool // true: 重放 Journal, completed 节点作为缓存产出跳过执行
}

// RunResult 一次图运行的结果。
type RunResult struct {
	RunID  string
	Status string // completed|partial|failed
	// Nodes 全部达到终态的节点结果 (含 resume 缓存命中的节点与动态展开产物;
	// ctx 取消时未调度的节点不在其中)。
	Nodes map[string]NodeResult
	// Order 本次运行达到终态的节点顺序 (含 failed/skipped;
	// resume 缓存命中的节点未执行, 不在其中)。
	Order []string
	// Suspended 本次运行结束时仍**挂起**的节点 (见 suspend.go)。
	// 刻意**不并进 Nodes**: Nodes 的语义是"达到终态的节点", 而挂起不是终态 ——
	// 并进去会让既有调用方 (graph_adapter 把非 completed/skipped 一律映射成
	// TaskFailed) 把一次等待记成阶段失败, 而它们一行代码都没改。
	Suspended map[string]NodeResult
	// Graph 运行图冻结快照 (design/01 §4.3 GraphRun.Graph): 含动态展开追加的节点与边。
	// 调用方要判断"这一轮到底跑的是哪张图"只能看它, 不能看传入的 spec。
	Graph GraphSpec
}

// evAppender journal 记账函数 (并发安全, Append 错误在内部累积)。
type evAppender func(typ, nodeID string, data map[string]any)

// doneMsg 节点 goroutine → 调度器的完成消息。
type doneMsg struct {
	id  string
	res NodeResult
}

// inEdge 预解析的入边 (Validate 已保证条件语法合法)。
type inEdge struct {
	from string
	cond Condition
}

// runCtx 一次图运行的共享上下文 (顶层与嵌套层共用)。
type runCtx struct {
	runID     string
	objective string
	params    map[string]string
	hooks     HookBus
	appendEv  evAppender
	policies  GraphPolicies
	maxPar    int
	replay    *RunState     // resume 的重放状态 (nil = 非 resume)
	nestSem   chan struct{} // 嵌套层叶子节点的并发票 (见文件头"并发闸有两层")
	// nodeExec 装配好拦截器链的节点执行入口 (§4.10); 空链时即 Runner.RunNode。
	nodeExec NodeExec

	mu         sync.Mutex
	totalNodes int // 运行图当前节点数 (含展开产物与 map 分片), 受 MaxTotalNodes 约束
	// spent 限定 NodeID → 本次运行内该节点的累计**执行**耗时 (见 node_budget.go)。
	// 只有声明了 Suspend 的节点会进这张表 —— 别的节点一次运行内只进 execNode 一次,
	// 记了也没有第二次去读。懒初始化: 生产全仓零 Suspend 声明 ⇒ 恒 nil。
	spent map[string]time.Duration
}

// maxTotalNodes 运行图节点总数上限。
func (rc *runCtx) maxTotalNodes() int {
	if rc.policies.MaxTotalNodes > 0 {
		return rc.policies.MaxTotalNodes
	}
	return DefaultMaxTotalNodes
}

// reserveNodes 为新增节点 (展开产物 / map 分片) 申请总量配额,
// 返回实际获批的条数 (可能少于申请数, 0 = 已耗尽)。
// 只减不还: 一次运行里节点只增不减, 归还配额会让"总量上限"变成"同时存在上限"。
func (rc *runCtx) reserveNodes(want int) int {
	if want <= 0 {
		return 0
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	room := rc.maxTotalNodes() - rc.totalNodes
	if room <= 0 {
		return 0
	}
	if want > room {
		want = room
	}
	rc.totalNodes += want
	return want
}

// reserveAll 全有或全无地申请配额 (动态展开用)。
// 展开不能部分接纳: 少接几个节点会留下引用被丢弃节点的边, 得到一张断图。
func (rc *runCtx) reserveAll(want int) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.totalNodes+want > rc.maxTotalNodes() {
		return false
	}
	rc.totalNodes += want
	return true
}

// usedNodes 当前已占用的运行图节点配额 (仅供拒绝原因文案使用)。
func (rc *runCtx) usedNodes() int {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.totalNodes
}

// acquireNested 取一张嵌套层并发票; 返回的 release 必须调用。
// ok=false 表示 ctx 已取消 (调用方应放弃执行)。
func (rc *runCtx) acquireNested(ctx context.Context) (func(), bool) {
	if rc.nestSem == nil {
		return func() {}, true
	}
	select {
	case rc.nestSem <- struct{}{}:
		return func() { <-rc.nestSem }, true
	case <-ctx.Done():
		return func() {}, false
	}
}

// execScope 一个节点的执行上下文 (它属于哪一层调度)。
type execScope struct {
	prefix string         // journal/hook 的 NodeID 前缀 ("" = 顶层)
	nested bool           // true = 嵌套层 (叶子节点要取 nestSem)
	extra  map[string]any // 附加 journal/hook 载荷 (组内: group/group_iteration)
	depth  int            // 展开/派生深度 (顶层节点 0)
	// sgDepth subgraph 引用深度 (顶层 0)。**与 depth 分开计**: depth 管的是"来自 LLM
	// 产出的动态派生"(展开/spawn) 有多深, sgDepth 管的是声明期的图组合有多深。
	// 合成一个计数器会让"一个 subgraph 成员还能不能 spawn"取决于它被嵌了几层图,
	// 于是 spawn 授权会因为一次无关的图组合而静默失效。
	sgDepth int
}

// evID journal/hook 里使用的节点 ID (带层前缀)。
func (s execScope) evID(nodeID string) string { return s.prefix + nodeID }

// with 复制并附加载荷 (不改原 map: 同一 scope 被多个节点 goroutine 共享)。
func (s execScope) with(kv map[string]any) map[string]any {
	out := make(map[string]any, len(s.extra)+len(kv))
	for k, v := range s.extra {
		out[k] = v
	}
	for k, v := range kv {
		out[k] = v
	}
	return out
}

// Run 执行一张图。语义见文件头注释。
func (e *Engine) Run(ctx context.Context, spec GraphSpec, opts RunOpts) (RunResult, error) {
	// —— 1. 编译期校验 ——
	if err := spec.Validate(); err != nil {
		return RunResult{}, err
	}
	if e.Runner == nil {
		return RunResult{}, errors.New("graph: Engine.Runner 未注入, 无法执行节点")
	}
	// 拦截器重名/空名/nil 在开跑前就拒绝: Name 是 journal 归因与开关的键,
	// 重名会让"哪个拦截器拒了这个节点"永久不可考 (§4.10)。
	if err := validateInterceptors(e.Interceptors); err != nil {
		return RunResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	journal := e.Journal
	if journal == nil {
		journal = NewMemoryJournal()
	}
	hooks := e.Hooks
	if hooks == nil {
		hooks = NopBus{}
	}
	// 并发上限: 图级 Policies 优先于引擎级默认, 双 0 → 4。
	maxPar := spec.Policies.MaxParallel
	if maxPar <= 0 {
		maxPar = e.MaxParallel
	}
	if maxPar <= 0 {
		maxPar = 4
	}

	runID := opts.RunID
	if runID == "" {
		runID = trace.NewRunID(spec.Name)
	}
	ctx = trace.With(ctx, trace.IDs{RunID: runID,
		App: types.AppFromContext(ctx), AppRef: types.AppRefFromContext(ctx)})

	// —— journal 记账: Append 出错不中断执行, 累积到返回 error (语义7) ——
	var (
		jmu   sync.Mutex
		jerrs []error
	)
	// 图级 watchdog 的进展时钟 (design/01 §4.3, watchdog.go)。
	//
	// **恒构造但只在声明了 watchdog 时才被读**: 一次 touch 是一把无竞争的 mutex
	// 加一次赋值 (纳秒级), 而 journal 追加本身要做 JSON 编码 + 写盘 —— 为省这一下
	// 给 appendEv 加一个 `if wd != nil` 分支只会多一条要一起维护的路径。
	// 时钟起点取"运行开始", 而不是零值: 零值会让第一个巡检周期立刻判定停滞。
	clock := newProgressClock(time.Now())
	appendEv := evAppender(func(typ, nodeID string, data map[string]any) {
		jmu.Lock()
		defer jmu.Unlock()
		now := time.Now()
		err := journal.Append(Event{TS: now.UnixMilli(), Type: typ, RunID: runID, NodeID: nodeID, Data: data})
		if err != nil {
			jerrs = append(jerrs, fmt.Errorf("graph: journal 追加 %s(%s) 失败: %w", typ, nodeID, err))
		}
		// 刷新在 Append **之后**且不看 err: 图级停滞问的是"这张图还在推进吗",
		// 而一次写盘失败恰恰说明引擎仍在活动 —— 只在成功时刷新会让"journal 写不进去"
		// 被误报成"图卡住了", 把两个完全不同的故障混成一个告警。
		clock.touch(now)
	})

	rc := &runCtx{
		runID: runID, objective: opts.Objective, params: opts.Params,
		hooks: hooks, appendEv: appendEv, policies: spec.Policies, maxPar: maxPar,
		nestSem:    make(chan struct{}, maxPar),
		totalNodes: len(spec.Nodes),
	}
	// 链一次装配, 全 run 复用 (每层的"恰好一次"计数器是 per-调用 局部变量,
	// 故同一条链可被多个节点 goroutine 并发使用, 见 chainNode)。
	rc.nodeExec = chainNode(e.Interceptors, e.Runner.RunNode)
	// 想记账的拦截器在此拿到 journal 记账函数 (见 journalAware): evAppender 未导出,
	// 外部包装配链时没法自己造一个, 靠构造参数传等于永远拿不到 → 事件一条不落。
	for _, ic := range e.Interceptors {
		if ja, ok := ic.(journalAware); ok {
			ja.attachJournal(appendEv)
		}
	}

	dr := newDagRun(spec.Nodes, spec.Edges, execScope{})

	// —— resume: 重放 journal (语义1, §4.3) ——
	//  a) completed 节点直接作为缓存产出;
	//  b) **上一轮的动态展开按 journal 重建**——不重新问 runner, 否则恢复出来的图
	//     与首跑不同 (展开内容来自 LLM 产出), 事件溯源就失效了。
	if opts.Resume {
		evs, err := journal.ReadAll()
		if err != nil {
			return RunResult{}, fmt.Errorf("graph: resume 读取 journal 失败: %w", err)
		}
		rc.replay = Replay(evs)
		for _, rec := range rc.replay.Expansions {
			if _, ok := dr.byID[rec.Parent]; !ok {
				continue // 展开记录的父节点已不在图里 (工作流改过): 整段丢弃
			}
			dr.attach(rec.Sub.Nodes, rec.Sub.Edges, rec.Depth)
			// 标记已展开: 父节点若在本轮重跑 (它上一轮 failed) 并再次返回子图,
			// 必须被幂等闸拦下 —— 否则同一父节点会有两代子图并存, 恢复出的图与
			// 首跑不同, 事件溯源失效。
			dr.expanded[rec.Parent] = true
			rc.reserveNodes(len(rec.Sub.Nodes)) // 重建的节点同样占总量配额
		}
		for id, r := range rc.replay.Completed {
			if _, ok := dr.byID[id]; ok {
				dr.state[id] = r
			}
		}
	}

	// run.created 全 run 只发一条 —— Replay 靠定位**最后一条** run.created 来划定
	// "本次运行", 多发一条会让重放范围错位 (这是修过的一个 P0)。拦截器链构成并进
	// 这条事件的 Data, 不另开事件。
	runCreated := map[string]any{"graph": spec.Name, "objective": opts.Objective, "resume": opts.Resume}
	if len(e.Interceptors) > 0 {
		runCreated["interceptors"] = interceptorNames(e.Interceptors)
	}
	appendEv(EvRunCreated, "", runCreated)
	hooks.Emit(ctx, HookEvent{Scope: ScopeGraph, Phase: "pre", RunID: runID,
		Payload: map[string]any{"graph": spec.Name, "nodes": len(spec.Nodes), "resume": opts.Resume}})

	// —— 图级 watchdog (design/01 §4.3; Policies.Watchdog 为 nil 时不起 goroutine) ——
	//
	// 起在 run.created 之后: 时钟已被那条事件刷新过, 于是"第一个阈值窗口"从真正
	// 开跑算起。ctx 派生一层是为了 action=fail 能走**引擎既有的取消路径**(语义 8)
	// 而不必新造终态; 未声明 watchdog 时这一层派生根本不发生 —— 连一次
	// context.WithCancel 的开销都没有。
	stopWatchdog := func() {} // 未声明 watchdog 时是空操作
	if wd := spec.Policies.Watchdog; wd != nil {
		wdCtx, wdStop := context.WithCancel(ctx)
		stopWatchdog = wdStop
		var cancelRun func()
		if wd.action() == WatchdogFail {
			// **只有 fail 档**才把调度 ctx 换成 wdCtx。notify 档下调度用的仍是原 ctx,
			// 于是"观测档绝不可能影响执行"这件事在**结构上**成立 —— 观测档的 watchdog
			// 手里根本没有一个能影响调度的句柄, 不靠代码走查或注释约定。
			ctx, cancelRun = wdCtx, wdStop
		}
		go runGraphWatchdog(wdCtx, wd, clock, runID, spec.Name, hooks, appendEv, cancelRun, time.Now)
	}

	// —— 2/3. ready-set 调度 ——
	cancelled := e.scheduleDAG(ctx, rc, dr)
	// 立刻停巡检, 不等 Run 返回: 否则下面的 run.finished 与 graph.stalled 有极小
	// 概率交错追加, journal 里出现"跑完之后又停滞了"这种解释不通的序列。
	stopWatchdog()

	// —— 6. 汇总终态 (按运行图而非声明图: 展开产物也算) ——
	nCompleted, nOther := 0, 0
	for _, n := range dr.nodes {
		r, ok := dr.state[n.ID]
		switch {
		case !ok: // ctx 取消导致未调度
			nOther++
		case r.Status == NodeStatusCompleted:
			nCompleted++
		default:
			nOther++
		}
	}
	status := RunStatusPartial
	switch {
	case cancelled: // 语义8: 取消一律 failed
		status = RunStatusFailed
	case len(dr.suspended) > 0:
		// 语义9: 有挂起节点 ⇒ 整个 run 是 suspended, **优先于 partial/failed**。
		// 它与 failed 的区别是可恢复性: 挂起意味着"答复/额度到了再 resume 就能往下走",
		// 报 failed 会让平台把一次等待当成失败去做补救 (重跑/告警), 而报 partial
		// 又看不出"在等什么"。run.finished 带 status=suspended 也让 Replay 保住缓存
		// (只有 completed 的 run 才清缓存), resume 才能续跑。
		status = RunStatusSuspended
	case nOther == 0:
		status = RunStatusCompleted
	case nCompleted == 0:
		status = RunStatusFailed
	}
	appendEv(EvRunFinished, "", map[string]any{"status": status})
	hooks.Emit(ctx, HookEvent{Scope: ScopeGraph, Phase: "post", RunID: runID,
		Payload: map[string]any{"graph": spec.Name, "status": status, "completed": nCompleted, "other": nOther}})

	jmu.Lock()
	retErr := errors.Join(jerrs...)
	jmu.Unlock()
	if cancelled {
		retErr = errors.Join(ctx.Err(), retErr)
	}
	final := spec
	final.Nodes, final.Edges = dr.nodes, dr.edges
	return RunResult{RunID: runID, Status: status, Nodes: dr.state, Order: dr.order,
		Suspended: dr.suspended, Graph: final}, retErr
}

// ---------------------------------------------------------------------------
// dagRun —— 一层 DAG 的可变调度状态 (顶层运行 / loop-group 的一轮 / 都用它)
// ---------------------------------------------------------------------------

type dagRun struct {
	scope execScope

	nodes []NodeSpec // 声明序 (动态展开会追加)
	edges []EdgeSpec // 同上, 仅为回传运行图快照
	byID  map[string]NodeSpec
	preds map[string][]inEdge
	succs map[string][]string

	state      map[string]NodeResult
	dispatched map[string]bool
	order      []string
	depthOf    map[string]int  // 节点 → 展开深度
	expanded   map[string]bool // 已展开过的节点 (幂等闸)

	// suspended 本层**终局挂起**的节点 (不再唤醒, 本次运行到此为止, resume 续跑)。
	// 刻意与 state 分开: 进了 state 就是终态, 下游会据此判定入边 —— 而挂起节点的
	// 下游必须"永不就绪"(它还没产出), 见 suspend.go 文件头。
	suspended map[string]NodeResult
	// revive 挂起后**将在本次运行内被重新派发**的节点进度 (次数/等待/上次原因)。
	revive map[string]reviveState

	// 组循环给全部成员的公共输入 (仅 loop-group 的组内 scope 非零)。
	feedback  string
	groupIter int
	// params 本层专属图参数 (仅派生子图非零, §4.8): 与 rc.params 合并, 同名以它为准。
	params map[string]string
	// basePrev 组**外**上游的产出: 组内成员照样要看得到 (组是个容器, 不是隔离舱),
	// 否则组内第一个节点拿不到进组前的交接内容。组内同名前驱覆盖它。
	basePrev map[string]string
}

// newDagRun 构造一层的 DAG 运行态: 拷贝节点/边 (不改调用方切片), 建索引与各状态表。
//
// 注意: nodes/edges 是**浅拷贝**, NodeSpec 内的切片字段仍与调用方共享; 运行期只读它们,
// 故无碍, 但若将来有人就地改写 NodeSpec 的切片元素, 会同时改到调用方的数据。
func newDagRun(nodes []NodeSpec, edges []EdgeSpec, scope execScope) *dagRun {
	dr := &dagRun{
		scope: scope,
		nodes: append([]NodeSpec(nil), nodes...),
		edges: append([]EdgeSpec(nil), edges...),
		byID:  make(map[string]NodeSpec, len(nodes)),
		preds: map[string][]inEdge{}, succs: map[string][]string{},
		state: map[string]NodeResult{}, dispatched: map[string]bool{},
		depthOf: map[string]int{}, expanded: map[string]bool{},
		suspended: map[string]NodeResult{}, revive: map[string]reviveState{},
	}
	for _, n := range dr.nodes {
		dr.byID[n.ID] = n
		dr.depthOf[n.ID] = scope.depth
	}
	for _, ed := range dr.edges {
		dr.addEdge(ed)
	}
	return dr
}

// addEdge 把一条边同时登记进前驱表 (带解析后的条件) 与后继表。
func (dr *dagRun) addEdge(ed EdgeSpec) {
	// 条件解析错误刻意丢弃: 建图前的 Validate 已保证语法合法, 这里再报一次只会
	// 把"已校验"的失败重复成两处错误来源。解析失败时 c 为零值 (无条件)。
	c, _ := ParseCondition(ed.Condition) // Validate 已保证语法
	dr.preds[ed.To] = append(dr.preds[ed.To], inEdge{from: ed.From, cond: c})
	dr.succs[ed.From] = append(dr.succs[ed.From], ed.To)
}

// prevOutputs 直接前驱中 completed 的产出 (语义5)。
func (dr *dagRun) prevOutputs(id string) map[string]string {
	outs := make(map[string]string, len(dr.basePrev)+len(dr.preds[id]))
	for k, v := range dr.basePrev {
		outs[k] = v
	}
	for _, in := range dr.preds[id] {
		if r, ok := dr.state[in.from]; ok && r.Status == NodeStatusCompleted {
			outs[in.from] = r.Output
		}
	}
	return outs
}

// scheduleDAG ready-set 调度一层 DAG; 返回是否因 ctx 取消而提前收尾。
// 顶层与 loop-group 的每一轮共用它 —— 组内"保持 DAG 语义"就是靠复用同一个调度器,
// 而不是另写一套顺序执行 (那必然与顶层的 OR-join/skipped 级联语义漂移)。
func (e *Engine) scheduleDAG(ctx context.Context, rc *runCtx, dr *dagRun) bool {
	results := make(chan doneMsg)
	running := 0
	cancelled := false

	for {
		if ctx.Err() != nil {
			cancelled = true // 语义8: 不再调度新节点
		}
		if !cancelled {
			// 反复扫描直到无新迁移: skipped 级联在此闭环内完成, 不必等在跑节点。
			for progress := true; progress; {
				progress = false
				for i := 0; i < len(dr.nodes); i++ { // 索引遍历: 动态展开会在循环中追加节点
					n := dr.nodes[i]
					id := n.ID
					if dr.dispatched[id] {
						continue
					}
					if _, done := dr.state[id]; done {
						continue
					}
					ready := true
					for _, in := range dr.preds[id] {
						if _, ok := dr.state[in.from]; !ok {
							ready = false
							break
						}
					}
					if !ready {
						continue
					}
					// join 判定 (语义2): 默认 OR, 可按节点/图声明 AND (见 joinVerdict)。
					if v := dr.joinVerdict(rc, n); v.status != "" {
						dr.state[id] = NodeResult{Status: v.status, Err: v.reason}
						dr.order = append(dr.order, id)
						// 未执行的节点不发终态 hook (与既有 skipped 口径一致);
						// journal 记的事件类型随终态走, Data 里带 join 语义便于归因。
						evType := EvNodeSkipped
						data := map[string]any{"reason": v.reason, "join": v.mode}
						if v.status == NodeStatusFailed {
							evType = EvNodeFailed
							data = map[string]any{"error": v.reason, "join": v.mode}
						}
						rc.appendEv(evType, dr.scope.evID(id), dr.scope.with(data))
						progress = true
						continue
					}
					if !dr.scope.nested && running >= rc.maxPar {
						continue // 顶层并发已满, 等一个完成后重扫 (嵌套层受 nestSem 约束)
					}
					dr.dispatched[id] = true
					running++
					rc.appendEv(EvNodeScheduled, dr.scope.evID(id), dr.scope.extra)
					in := NodeInput{
						Objective: rc.objective, Params: dr.effectiveParams(rc),
						PrevOutputs:    dr.prevOutputs(id),
						Feedback:       dr.feedback,
						GroupIteration: dr.groupIter,
						NodeRef:        dr.scope.evID(id),
						RunID:          rc.runID,
					}
					// 当前节点的限定事件 ID 在闭包里捕获为局部变量: id 是每次循环的
					// 局部拷贝, 且闭包不在 goroutine 间复用, 不会互相串台。附带本层
					// scope 的 extra 字段 (map 分片/组内/子图归因), 与引擎自身记账一致。
					emitID, emitScope := dr.scope.evID(id), dr.scope
					in.Emit = func(typ string, data map[string]any) {
						rc.appendEv(typ, emitID, emitScope.with(data))
					}
					// 派生入口 (§4.8): 只有声明了 Spawn 的节点拿到非 nil ——
					// 授权缺失表现为"没有这个能力", 而不是调了才报错。
					in.Spawn = newNodeSpawner(e, rc, dr.scope, n, in)
					if n.Kind == NodeKindReduce {
						in.Shards = dr.gatherShards(n)
					}
					// 挂起续跑上下文 (本次运行内的 revive / journal 重建的挂起态)。
					in.Revive = dr.reviveInput(rc, id)
					// 嵌套层的**叶子**节点要取 run 级并发票; 容器节点 (map/loop-group/
					// subgraph) 不取 —— 见文件头"并发闸有两层"的死锁论证。
					in.nested = dr.scope.nested && !containerKind(n.Kind)
					node := n
					// 等待 = revive 的退避 (0 = 不等)。刻意与 retry 退避同一处理:
					// 等待期占着本层槽位, 见 suspend.go"为什么等待要占槽位"。
					wait := dr.consumeReviveWait(id)
					go func() {
						if wait > 0 && !e.sleep(ctx, wait) {
							// 等待期间 ctx 取消: **保持挂起**而不是判失败 ——
							// 节点没跑完也没出错, 把它转成 failed 会让 fail 边误触发。
							results <- doneMsg{id: node.ID, res: NodeResult{
								Status: NodeStatusSuspended,
								Err:    "graph: 等待唤醒期间 ctx 取消, 节点保持挂起"}}
							return
						}
						results <- doneMsg{id: node.ID, res: e.execNode(ctx, rc, dr.scope, node, in)}
					}()
					progress = true
				}
			}
		}
		if running == 0 {
			// 无在跑节点且无可派发: 全部终态, 或已取消 (剩余节点放弃调度)。
			break
		}
		msg := <-results
		running--
		// 挂起是**非终态**: 不进 state / 不进 order / 不触发动态展开。
		// 在调度器 goroutine 内单线程处理 (与展开同一处), 于是"要不要在本次运行内
		// 再叫它一次"这个决定与 ready 扫描之间没有竞态。
		if msg.res.Status == NodeStatusSuspended {
			e.onNodeSuspended(rc, dr, msg.id, msg.res)
			continue
		}
		dr.state[msg.id] = msg.res
		dr.order = append(dr.order, msg.id)
		// 动态展开在**调度器 goroutine 内**并入 (单线程, 无需加锁), 且必须在
		// 下一轮 ready 扫描之前完成 —— 父节点的原下游要等新子图跑完才就绪,
		// 晚一步并入就会让下游先跑掉 (见 expand.go 的 attach 重接线)。
		e.applyExpansion(ctx, rc, dr, msg.id, msg.res)
	}
	return cancelled
}

// execNode 单节点执行单元 (在独立 goroutine 中运行):
// hook pre (deny→skipped) → 按 Kind 分派执行体 → journal 终态 + hook post/failure。
func (e *Engine) execNode(ctx context.Context, rc *runCtx, scope execScope, node NodeSpec, in NodeInput) NodeResult {
	evID := scope.evID(node.ID)
	// node pre hook: deny 则该节点 skipped 且记 journal node.skipped, reason 入 Data (§4.5)。
	// Payload 带节点静态信息: 桥接方 (如 pkg/agent 的 teamGraphHooks) 据此立刻落一条
	// "运行中" 占位记录, 无需自己再查 spec。
	dec := rc.hooks.Emit(ctx, HookEvent{Scope: ScopeNode, Phase: "pre", RunID: rc.runID, NodeID: evID,
		Payload: scope.with(map[string]any{"kind": string(node.Kind), "role": node.Agent.Role})})
	// Blocks() 而不是 `== HookDeny`: 外部 hook (pkg/hooks) 用 block 表达"拦下",
	// 只认 deny 会让一个明确写了 block 的治理 hook 静默放行 —— 方向是 fail-open。
	if dec.Blocks() {
		rc.appendEv(EvNodeSkipped, evID, scope.with(map[string]any{"reason": dec.Reason, "denied_by": "hook"}))
		return NodeResult{Status: NodeStatusSkipped, Err: dec.Reason}
	}

	// 语义3: trace NodeID 注入 + 节点级超时。
	//
	// deadline 取的是**剩余**预算而不是恒取完整 TimeoutSec: 挂起-唤醒会让同一个节点在
	// 一次运行内多次进入本函数, 每次都给满额等于"节点总预算"这个契约不成立
	// (见 node_budget.go)。未声明 Suspend 的节点 (= 全仓所有生产节点) 走的是
	// remainingBudget 的直通支, 与改造前逐字节相同。
	nctx := trace.With(ctx, trace.IDs{NodeID: evID})
	if node.TimeoutSec > 0 {
		left, ok := rc.remainingBudget(evID, node)
		if !ok {
			// 预算已在本次运行的前几次尝试里烧完。fail-closed 判 failed 而不是继续挂着
			// —— 继续挂着意味着下一轮 resume 又发一份完整预算, 天花板就永不封顶
			// (成因与取舍见 node_budget.go 三)。
			res := NodeResult{Status: NodeStatusFailed, Err: fmt.Sprintf(
				"graph: 节点执行预算耗尽 (已用 %s / 上限 %ds; 挂起-唤醒不重置预算)",
				left, node.TimeoutSec)}
			rc.appendEv(EvNodeFailed, evID, scope.with(map[string]any{
				"error": res.Err, "budget_sec": node.TimeoutSec,
				"spent_ms": left.Milliseconds(), "reason": "node_budget_exhausted",
			}))
			rc.hooks.Emit(nctx, HookEvent{Scope: ScopeNode, Phase: "failure", RunID: rc.runID, NodeID: evID,
				Payload: scope.with(map[string]any{
					"kind": string(node.Kind), "role": node.Agent.Role,
					"status": res.Status, "error": res.Err,
					"attempts": 0, "iterations": 0, "duration_ms": int64(0),
				})})
			return res
		}
		var cancel context.CancelFunc
		nctx, cancel = context.WithTimeout(nctx, left)
		defer cancel()
	}

	rc.appendEv(EvNodeStarted, evID, scope.extra)
	started := time.Now()
	// 本次尝试的实际耗时记进累计执行预算 (只对声明了 Suspend 的节点发生)。
	// defer 而不是写在 switch 之后: 中间任何一条 return 路径都不该漏记, 否则一个
	// 提前返回的形态就能把预算"洗掉"。
	defer func() { rc.chargeBudget(evID, node, time.Since(started)) }()

	var (
		res      NodeResult
		attempts int            // 实际尝试次数 (1 起)
		iters    int            // 全部尝试累计的轮数 (无 Loop 时 = attempts)
		extra    map[string]any // 形态特有的终态载荷 (分片数/组轮次…)
	)
	switch node.Kind {
	case NodeKindMap:
		// 重试在**分片级** (见 fanout.go runMapNode): 组级重试会把已成功的分片
		// 连带重跑一遍, 对 LLM 就是白烧 N 倍 token, 且分片产出不幂等。
		res, iters, extra = e.runMapNode(nctx, rc, scope, node, in)
		attempts = 1
	case NodeKindLoopGroup:
		res, iters, extra = e.runLoopGroup(nctx, rc, scope, node, in)
		attempts = 1
	case NodeKindSubgraph:
		// 引用另一张已注册的图 (subgraph.go): 复用 scheduleDAG, 于是子图内的
		// OR/AND-join、条件边、重试、循环、hook、预算与顶层逐条一致。
		res, extra = e.runSubgraphNode(nctx, rc, scope, node, in)
		attempts, iters = 1, 1
	case NodeKindHuman:
		// 人在环路 (suspend.go): 零 LLM、**不经 runner** —— 引擎自己查 journal 里
		// 有没有答复, 没有就挂起。8+ 下游平台的 runner 因此一行都不用改。
		res, extra = e.runHumanNode(rc, scope, node, in)
		attempts, iters = 1, 1
	case NodeKindReduce:
		// 确定性聚合策略 (concat/longest/vote/trimmed_mean) 由引擎直接算出: 零 LLM、零重试必要,
		// 但仍走完整节点生命周期 (本函数的 hook/journal/预算), 符合 §4.1 对
		// Deterministic 的要求。Strategy=runner 时落回常规 retry 环。
		nOK := 0
		for _, s := range in.Shards {
			if s.Status == NodeStatusCompleted {
				nOK++
			}
		}
		extra = map[string]any{"shards": len(in.Shards), "shards_ok": nOK}
		if det, handled := reduceResult(node, in); handled {
			res, attempts, iters = det, 1, 1
		} else {
			res, attempts, iters = e.runWithRetry(nctx, rc, scope, node, in)
		}
	default:
		res, attempts, iters = e.runWithRetry(nctx, rc, scope, node, in)
	}

	// termPayload 终态 hook 载荷。hook 是唯一"节点刚结束"的同步时机, 桥接方要靠它
	// 落业务侧的阶段记录与指标 (耗时/重试/产出长度), 所以这里给全: 否则桥接方只能
	// 回头去解 journal, 既慢又拿不到与本次运行一一对应的耗时。
	termPayload := func(r NodeResult) map[string]any {
		p := map[string]any{
			"kind":        string(node.Kind),
			"role":        node.Agent.Role,
			"status":      r.Status,
			"score":       r.Score,
			"output":      r.Output,
			"output_len":  len(r.Output),
			"error":       r.Err,
			"attempts":    attempts,
			"iterations":  iters,
			"duration_ms": time.Since(started).Milliseconds(),
		}
		for k, v := range extra {
			p[k] = v
		}
		return scope.with(p)
	}

	switch res.Status {
	case NodeStatusCompleted:
		data := scope.with(map[string]any{"output": res.Output, "score": res.Score})
		if len(res.Shards) > 0 {
			// 分片结果随 node.completed 落盘: resume 后 map 是缓存命中不再执行的,
			// 下游 reduce 若要重跑, 分片结果只能从这里恢复 (见 journal.go Replay)。
			data["shards"] = mustJSON(res.Shards)
		}
		rc.appendEv(EvNodeCompleted, evID, data)
		rc.hooks.Emit(nctx, HookEvent{Scope: ScopeNode, Phase: "post", RunID: rc.runID, NodeID: evID,
			Payload: termPayload(res)})
	case NodeStatusFailed:
		rc.appendEv(EvNodeFailed, evID, scope.with(map[string]any{"error": res.Err}))
		rc.hooks.Emit(nctx, HookEvent{Scope: ScopeNode, Phase: "failure", RunID: rc.runID, NodeID: evID,
			Payload: termPayload(res)})
	case NodeStatusSkipped: // runner 主动跳过 / 新形态的"未走的分支"(空集合的 map 等)
		rc.appendEv(EvNodeSkipped, evID, scope.with(map[string]any{"reason": res.Err, "by": "runner"}))
	case NodeStatusSuspended:
		// 挂起的 journal 记账在**调度器侧** (onNodeSuspended): 只有那里知道这次挂起
		// 会不会在本次运行内被唤醒 (revive_after/额度), 而"是否终局"是 Replay 重建
		// 挂起态的关键。分两处记会出现两条语义不同的 node.suspended。
		// 也不发终态 hook —— 与 skipped 同一口径 (节点没跑完, 没有终态可报)。
	default: // 防御性归一: runner 返回未知状态按 failed 处理
		res = NodeResult{Status: NodeStatusFailed, Output: res.Output,
			Err: fmt.Sprintf("runner 返回未知状态 %q", res.Status)}
		rc.appendEv(EvNodeFailed, evID, scope.with(map[string]any{"error": res.Err}))
		rc.hooks.Emit(nctx, HookEvent{Scope: ScopeNode, Phase: "failure", RunID: rc.runID, NodeID: evID,
			Payload: termPayload(res)})
	}
	return res
}

// runWithRetry 叶子节点的执行体: retry 环 (外, 指数退避 BackoffSec*2^attempt,
// ctx.Done 感知) 内嵌 loop 环 (内, §4.4)。retry 只对 Status=="failed" (语义4)。
// 返回 (结果, 尝试次数, 累计轮数)。
func (e *Engine) runWithRetry(ctx context.Context, rc *runCtx, scope execScope, node NodeSpec, in NodeInput) (NodeResult, int, int) {
	// 节点未声明 Retry 时回退图级 DefaultRetry。
	retry := node.Retry
	if retry == nil {
		retry = rc.policies.DefaultRetry
	}
	maxRetries, backoff := 0, 2 // BackoffSec 默认 2 秒
	if retry != nil {
		maxRetries = retry.MaxRetries
		if retry.BackoffSec > 0 {
			backoff = retry.BackoffSec
		}
	}
	var (
		res      NodeResult
		attempts int
		iters    int
	)
	for attempt := 0; ; attempt++ {
		var loopRuns int
		res, loopRuns = e.runLoop(ctx, rc, scope, node, in)
		attempts, iters = attempt+1, iters+loopRuns
		if res.Status != NodeStatusFailed || attempt >= maxRetries {
			break
		}
		rc.appendEv(EvNodeRetried, scope.evID(node.ID), scope.with(map[string]any{"attempt": attempt + 1, "error": res.Err}))
		// 指数退避 BackoffSec*2^attempt 秒, ctx.Done 感知。
		if !e.sleep(ctx, time.Duration(backoff<<attempt)*time.Second) {
			break // ctx 已取消, 停止重试, 保留最后一次失败结果
		}
	}
	return res, attempts, iters
}

// runLoop loop 环 (design/01 §4.4): 先跑一次; 若声明 Loop, 在 Until 满足或达到
// MaxIterations 硬上限前, 以 Feedback 模板 ({prev_output} 替换为上一轮 Output)
// 回灌重跑, 每轮记 journal loop.iteration。
// 第二个返回值 = 本次实际执行的轮数 (≥1), 供 execNode 汇总进 hook 载荷。
// v1 决策: 循环不区分轮次成败 (失败轮的产出照样回灌), 最终仍 failed 时由外层
// retry 环接管; Until 为空 = 无退出条件, 只受 MaxIterations 约束
// (注意: 空串对 ParseCondition 是恒真, 但在 Until 语境下语义是"不设条件", 故特判)。
//
// 注意 in.Feedback **不清零**: 组循环 (loop-group) 会经 NodeInput.Feedback 给全部
// 成员下发本轮回灌, 清零会把组的回灌吞掉; 节点级 Loop 的第 2 轮起自然覆盖它。
func (e *Engine) runLoop(ctx context.Context, rc *runCtx, scope execScope, node NodeSpec, in NodeInput) (NodeResult, int) {
	in.Iteration = 0
	res := e.callRunner(ctx, rc, node, in)
	runs := 1
	if node.Loop == nil {
		return res, runs
	}
	// 可插拔终止器与 Until **互斥** (Validate 强制), 故走完全独立的循环体:
	// 共用一个循环体就得在里面塞两套退出判定的先后顺序, 而 Until 的现有语义
	// (含"空 Until = 不设条件"这个特判) 有测试守着, 一字都不能被扰动。
	if node.Loop.Terminator != nil {
		return e.runLoopWithTerminator(ctx, rc, scope, node, in, res)
	}
	hasUntil := node.Loop.Until != ""
	until, _ := ParseCondition(node.Loop.Until) // Validate 已保证语法
	for iter := 1; iter < node.Loop.MaxIterations; iter++ {
		if hasUntil && until.Eval(res) {
			break // 退出条件满足
		}
		if ctx.Err() != nil {
			break // 取消/超时感知
		}
		rc.appendEv(EvLoopIteration, scope.evID(node.ID), scope.with(map[string]any{"iteration": iter, "prev_score": res.Score}))
		in.Iteration = iter
		in.Feedback = replacePrevOutput(node.Loop.Feedback, res.Output)
		res = e.callRunner(ctx, rc, node, in)
		runs++
	}
	return res, runs
}

// runLoopWithTerminator 终止器驱动的 loop 环 (design/01 §4.4, 见 terminator.go 文件头)。
// first 是第 0 轮 (runLoop 已跑完) 的结果。返回 (最终结果, 实际执行轮数)。
//
// 与 Until 路径的三处差异, 都是"跨轮判断"这件事本身要求的:
//  1. 每轮结束**都**问一次终止器 (含最后一轮) —— 否则最后一轮的 best-of-N 回滚建议
//     根本没机会给出;
//  2. 终止器可以不停但改下一轮回灌 (策略转换), 于是"信号"要落到 loop.iteration 事件上,
//     不然"第 3 轮的提示词为什么变了"事后不可解释;
//  3. 终止可能改变**最终产出是哪一轮的** (回滚), 所以终止事件必须记全四种回滚结局
//     (applied/suppressed/rejected/unresolved), 静默忽略等于凭空丢掉一次决策。
func (e *Engine) runLoopWithTerminator(ctx context.Context, rc *runCtx, scope execScope, node NodeSpec, in NodeInput, first NodeResult) (NodeResult, int) {
	pol := node.Loop
	evID := scope.evID(node.ID)
	term, err := resolveTerminator(pol.Terminator)
	if err != nil || term == nil {
		// Validate 已在开图时解析过同一个声明, 走到这里说明注册表在运行中被改过。
		// fail-closed: 没有判据就不再循环 (继续跑等于用"跑满轮次"替代判据, 正是本
		// 机制要消灭的那个静默劣化), 并把原因记进 journal。
		rc.appendEv(EvLoopTerminated, evID, scope.with(map[string]any{
			"terminator": pol.Terminator.Name, "signal": "terminator_unavailable",
			"detail": errText(err), "stop": true, "by": "engine", "iterations": 1,
		}))
		return first, 1
	}

	rounds := []LoopRound{{Iteration: 0, Result: first}}
	res, runs := first, 1
	for {
		d := term.Decide(LoopContext{
			NodeID: node.ID, Scope: TerminatorScopeNode,
			MaxIterations: pol.MaxIterations, Rounds: rounds,
		})
		if d.Stop {
			final, note := applyLoopRollback(rounds, d, pol.Terminator.AllowRollback)
			rc.appendEv(EvLoopTerminated, evID, scope.with(termEvData(pol.Terminator, d, rounds, note)))
			return final, runs
		}
		next := rounds[len(rounds)-1].Iteration + 1
		if next >= pol.MaxIterations {
			// 终止器没在最后一轮说停 (自定义实现漏了轮次耗尽这一路)。引擎硬停,
			// 但**不**替它做回滚 —— 那是判据, 引擎不猜。记账标明是引擎兜的。
			rc.appendEv(EvLoopTerminated, evID, scope.with(map[string]any{
				"terminator": pol.Terminator.Name, "signal": "max_iterations", "by": "engine",
				"detail": fmt.Sprintf("终止器在第 %d/%d 轮仍未终止, 由引擎按 max_iterations 收尾", next, pol.MaxIterations),
				"stop":   true, "iterations": runs, "last_signal": d.Signal,
			}))
			return res, runs
		}
		if ctx.Err() != nil {
			rc.appendEv(EvLoopTerminated, evID, scope.with(map[string]any{
				"terminator": pol.Terminator.Name, "signal": "cancelled", "by": "engine",
				"stop": true, "iterations": runs, "last_signal": d.Signal,
			}))
			return res, runs
		}
		// loop.iteration 与 Until 路径同款 (字段不变, 只**追加**终止器信号):
		// 既有消费方按 iteration/prev_score 读, 追加键不影响它们。
		data := map[string]any{"iteration": next, "prev_score": res.Score, "signal": d.Signal}
		if d.Detail != "" {
			data["detail"] = d.Detail
		}
		rc.appendEv(EvLoopIteration, evID, scope.with(data))
		in.Iteration = next
		in.Feedback = replacePrevOutput(pol.Feedback, res.Output)
		if d.FeedbackSuffix != "" {
			in.Feedback += d.FeedbackSuffix
		}
		res = e.callRunner(ctx, rc, node, in)
		runs++
		rounds = append(rounds, LoopRound{Iteration: next, Result: res})
	}
}

// applyLoopRollback 按终止器的 best-of-N 建议决定最终产出。
// 返回 (最终结果, journal 记账载荷)。四种结局都必须留痕 —— "终止器说了回滚但产出
// 还是最后一轮"如果不记账, 事后无从判断是开关没开、目标轮失败, 还是实现有 bug。
func applyLoopRollback(rounds []LoopRound, d TerminateDecision, allow bool) (NodeResult, map[string]any) {
	last := rounds[len(rounds)-1].Result
	if !d.Rollback {
		return last, nil
	}
	if !allow {
		return last, map[string]any{"rollback": "suppressed", "best_round": d.BestRound,
			"rollback_reason": "loop.terminator.allow_rollback 未开启 (回滚会改变'产出是哪一轮的', 必须显式声明)"}
	}
	for _, r := range rounds {
		if r.Iteration != d.BestRound {
			continue
		}
		if r.Result.Status != NodeStatusCompleted {
			return last, map[string]any{"rollback": "rejected", "best_round": d.BestRound,
				"rollback_reason": fmt.Sprintf("目标轮状态为 %s, 回滚会把已成功的节点变成失败", r.Result.Status)}
		}
		return r.Result, map[string]any{"rollback": "applied", "best_round": d.BestRound,
			"rolled_back_from": rounds[len(rounds)-1].Iteration}
	}
	return last, map[string]any{"rollback": "unresolved", "best_round": d.BestRound,
		"rollback_reason": "目标轮次不在本次执行的历史里 (resume 续跑时历史不含已完成轮)"}
}

// termEvData 终止事件的 journal 载荷 (节点级与组级共用同一组键)。
func termEvData(spec *TerminatorSpec, d TerminateDecision, rounds []LoopRound, note map[string]any) map[string]any {
	last := rounds[len(rounds)-1]
	signal := d.Signal
	if strings.TrimSpace(signal) == "" {
		// 空信号是实现方的疏漏。不能就这么记一条空事件: "为什么停在这一轮"会永久无解。
		signal = "unspecified"
	}
	out := map[string]any{
		"terminator": spec.Name,
		"signal":     signal,
		"stop":       true,
		"iteration":  last.Iteration,
		"iterations": len(rounds),
		"score":      last.Result.Score,
		"status":     last.Result.Status,
	}
	if d.Detail != "" {
		out["detail"] = d.Detail
	}
	for k, v := range note {
		out[k] = v
	}
	return out
}

// errText nil-safe 的错误文本 (journal 载荷不放 nil)。
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// callRunner 真正调 runner 的唯一出口。嵌套层的叶子节点在此取并发票
// (容器节点不走这里, 故不会自己占票饿死子任务, 见文件头)。
//
// 拦截器链 (design/01 §4.10) 也挂在这一处: agent/gate 的重试与 loop 环、map 分片、
// loop-group 组内节点全部经此, 挂一次就覆盖全部 Kind 与全部轮次。
//
// 并发票在拦截器**外层**取: 拦截器可能拒绝执行 (预算超限), 那种情况不该占用嵌套
// 层的并发票 —— 否则一个被预算拒掉的节点会白占一张票, 让真能跑的分片排队。
func (e *Engine) callRunner(ctx context.Context, rc *runCtx, node NodeSpec, in NodeInput) NodeResult {
	exec := rc.nodeExec
	if exec == nil { // Run 之外的直接调用 (不应发生, 但别 panic)
		exec = e.Runner.RunNode
	}
	if in.nested {
		release, ok := rc.acquireNested(ctx)
		if !ok {
			return NodeResult{Status: NodeStatusFailed, Err: "graph: 等待嵌套层并发票时 ctx 取消"}
		}
		defer release()
	}
	return authorizeSuspend(node, exec(ctx, node, in))
}

// authorizeSuspend 未声明 suspend 的节点不许挂起 (见 suspend.go 的授权论证)。
// 归一为 failed 而不是静默当成 completed: runner 回报挂起说明它认为自己没跑完,
// 当成成功会把一份半成品当交付物送给下游。
func authorizeSuspend(node NodeSpec, res NodeResult) NodeResult {
	if res.Status != NodeStatusSuspended || node.Suspend != nil {
		return res
	}
	return NodeResult{Status: NodeStatusFailed, Output: res.Output,
		Err: fmt.Sprintf("graph: 节点 %q 未声明 suspend, 引擎不接受 runner 回报的挂起 (原因: %s)", node.ID, res.Err)}
}

// containerKind 容器形态: 自己不调 runner, 只负责调度内层节点。
// 它们**绝不取嵌套层并发票** —— 容器占着票、内层拿不到票就是死锁 (见文件头)。
func containerKind(k NodeKind) bool {
	return k == NodeKindMap || k == NodeKindLoopGroup || k == NodeKindSubgraph
}

// replacePrevOutput 替换 Feedback 模板中的 {prev_output} 占位。
func replacePrevOutput(tmpl, prevOutput string) string {
	if tmpl == "" {
		return ""
	}
	return strings.ReplaceAll(tmpl, "{prev_output}", prevOutput)
}

// sleep ctx 感知休眠; 返回 false 表示 ctx 已取消 (调用方应停止重试)。
func (e *Engine) sleep(ctx context.Context, d time.Duration) bool {
	if e.sleepFn != nil {
		return e.sleepFn(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// effectiveParams 本层可见的图参数: 运行级参数叠加本层专属参数 (§4.8 派生子图)。
// 无本层参数时直接返回运行级 map, 不做无谓拷贝 (每个节点派发都会调到)。
func (dr *dagRun) effectiveParams(rc *runCtx) map[string]string {
	if len(dr.params) == 0 {
		return rc.params
	}
	out := make(map[string]string, len(rc.params)+len(dr.params))
	for k, v := range rc.params {
		out[k] = v
	}
	for k, v := range dr.params { // 同名以本层为准
		out[k] = v
	}
	return out
}
