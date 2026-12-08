package search

// quota.go —— 单源限流冷却与剩余配额快照。
//
// provider 返回 ErrRateLimited 后, 该源在 quotaPenalty 内不再被选为主源或
// 对冲源, 到点自动恢复; 其余错误交给 provider 自身的熔断/退避。剩余配额
// 只在 provider 实现 remainingReporter 时可见, 未知时报 -1。
import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// quotaPenalty 是触发限流后**上游没给 Retry-After** 时的兜底冷却时间。
//
// provider 返回 ErrRateLimited 说明配额或速率已到顶; 冷却期内不再把它选为
// 主源/对冲源, 让其它源顶上。上游给了 Retry-After 时以它为准 (见 recordError):
// 固定 60s 对真实配额毫无意义 —— opencode 免费层实测带 ~17h Retry-After,
// 冷却 60s 后立刻再打, 只会在整个窗口里反复撞 429。
const quotaPenalty = 60 * time.Second

// quotaStateFile 是冷却状态的落盘文件名 (与 sources.json / telemetry 同目录),
// 同时保存 provider 级 cool 与 MCP endpoint 级 endpoints 两段。
//
// 为什么要落盘: 冷却此前只在进程内。deck 工单、调度器、会话是**不同进程**,
// 一个进程刚被 429 冷却, 下一个进程启动时对这段冷却一无所知, 立刻再打同一个
// 已耗尽的源。落盘后跨进程共享同一份冷却窗口。多进程同时写按"后写覆盖"处理:
// 这是几个 provider → 时间戳的小表, 丢一次更新的代价远小于加锁协调的复杂度。
const quotaStateFile = "quota.json"

// quotaState 是 quota.json 的结构。时间用 unix 毫秒, 便于人读也便于 prune。
//
// 两个段共用一份文件:
//   - cool: provider 级限流冷却 (quotaTracker);
//   - endpoints: MCP endpoint 级退避窗口 (providers.mcpClient 的共享熔断)。
//
// 它们必须写同一份文件, 因为两段都会在检索过程中被独立更新; 拆成两个文件
// 只会把"后写覆盖"的丢更新概率翻倍。读-改-写由 quotaFileMu 串行化。
type quotaState struct {
	Cool      map[string]int64 `json:"cool,omitempty"`
	Endpoints map[string]int64 `json:"endpoints,omitempty"`
}

// quotaFileMu 串行化本进程对 quota.json 的读-改-写。
//
// 进程间仍是"后写覆盖" (见 quotaStateFile 注释): 这是几个 provider/endpoint
// → 时间戳的小表, 丢一次更新的代价远小于跨进程文件锁。这里只保证同一进程里
// Cool 与 Endpoints 两个子系统不会把对方刚写的段整个抹掉。
var quotaFileMu sync.Mutex

// quotaStatePath 返回状态文件路径; 不可落盘 (测试/无 HOME) 时返回空串。
//
// telemetryOff() 复用在这里是刻意的: 它的语义正是"这个进程不该往真实状态
// 目录写东西", 单测进程不该因为跑了一次限流用例就给宿主机的 parallel 源
// 留下 60s 冷却。
func quotaStatePath() string {
	if telemetryOff() {
		return ""
	}
	dir := StateDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, quotaStateFile)
}

// readQuotaState 读回完整状态; 文件缺失/损坏一律当作空状态。
func readQuotaState(path string) quotaState {
	var st quotaState
	data, err := os.ReadFile(path)
	if err != nil {
		return st
	}
	_ = json.Unmarshal(data, &st)
	return st
}

// writeQuotaState 先 prune 过期条目再 tmp+rename 落盘 (调用方持 quotaFileMu)。
func writeQuotaState(path string, st quotaState) {
	now := time.Now()
	prune := func(m map[string]int64) map[string]int64 {
		for k, ms := range m {
			if !time.UnixMilli(ms).After(now) {
				delete(m, k)
			}
		}
		if len(m) == 0 {
			return nil
		}
		return m
	}
	st.Cool = prune(st.Cool)
	st.Endpoints = prune(st.Endpoints)
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// updateQuotaState 在文件锁内完成一次读-改-写, 供 Cool/Endpoints 两个子系统共用。
func updateQuotaState(fn func(*quotaState)) {
	path := quotaStatePath()
	if path == "" {
		return
	}
	quotaFileMu.Lock()
	defer quotaFileMu.Unlock()
	st := readQuotaState(path)
	fn(&st)
	writeQuotaState(path, st)
}

// EndpointCooldownUntil 返回 MCP endpoint 的持久化退避截止时间; 没有或已过期
// 返回零值。
//
// 为什么需要: MCP 退避窗口此前只在进程内存 (providers.mcpEndpointBackoff)。
// deck 工单、调度器、会话是不同进程, 一个进程刚被 429 冷却, 下一个进程启动时
// 对这段窗口一无所知, 立刻再打同一个已耗尽的上游。
func EndpointCooldownUntil(endpoint string) time.Time {
	path := quotaStatePath()
	if path == "" || endpoint == "" {
		return time.Time{}
	}
	quotaFileMu.Lock()
	st := readQuotaState(path)
	quotaFileMu.Unlock()
	ms, ok := st.Endpoints[endpoint]
	if !ok {
		return time.Time{}
	}
	until := time.UnixMilli(ms)
	if !until.After(time.Now()) {
		return time.Time{}
	}
	return until
}

// CoolEndpoint 把 endpoint 的退避截止时间写进 quota.json, 跨进程共享。
func CoolEndpoint(endpoint string, until time.Time) {
	if endpoint == "" || !until.After(time.Now()) {
		return
	}
	updateQuotaState(func(st *quotaState) {
		if st.Endpoints == nil {
			st.Endpoints = make(map[string]int64)
		}
		st.Endpoints[endpoint] = until.UnixMilli()
	})
}

// remainingReporter 是 provider 可选实现的配额查询接口。
//
// Provider 接口本身不含配额方法 (见 types.go); 愿意暴露剩余量的源实现
// 本接口即可, 未实现的源在 ProviderStatus 里报 -1 (未知)。
type remainingReporter interface {
	Remaining() int
}

// quotaTracker 记录限流冷却与配额剩余量的状态。
type quotaTracker struct {
	mu   sync.Mutex
	cool map[string]time.Time
}

// newQuotaTracker 创建跟踪器, 并把上一个进程留下的未到期冷却读回来。
func newQuotaTracker() *quotaTracker {
	q := &quotaTracker{cool: make(map[string]time.Time)}
	q.load()
	return q
}

// load 读回未到期的冷却; 文件损坏/不存在一律当作空状态。
func (q *quotaTracker) load() {
	path := quotaStatePath()
	if path == "" {
		return
	}
	quotaFileMu.Lock()
	st := readQuotaState(path)
	quotaFileMu.Unlock()
	now := time.Now()
	for name, ms := range st.Cool {
		until := time.UnixMilli(ms)
		if until.After(now) {
			q.cool[name] = until
		}
	}
}

// saveLocked 把未到期的冷却写回磁盘 (调用方必须持 q.mu)。
//
// 只替换 cool 段; updateQuotaState 会读回 endpoints 段并原样保留, 避免
// provider 冷却写入把 MCP endpoint 退避窗口抹掉 (反之亦然)。
func (q *quotaTracker) saveLocked() {
	now := time.Now()
	live := make(map[string]int64, len(q.cool))
	for name, until := range q.cool {
		if until.After(now) {
			live[name] = until.UnixMilli()
		}
	}
	updateQuotaState(func(st *quotaState) {
		st.Cool = live
	})
}

// available 判断 provider 是否已过冷却期。
func (q *quotaTracker) available(name string, now time.Time) bool {
	if q == nil {
		return true
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	until, ok := q.cool[name]
	if !ok {
		return true
	}
	if !now.Before(until) {
		delete(q.cool, name)
		return true
	}
	return false
}

// recordError 按错误类别更新冷却状态。仅限流会触发冷却。
//
// 冷却时长优先用上游给的 Retry-After, 没给才退回 quotaPenalty。这个优先级
// 是整条限流链上唯一"听上游的话"的地方: 头已经解析成 Error.RetryAfter,
// 在这里丢掉的话, 前面解析得再准也等于没做。
func (q *quotaTracker) recordError(name string, err error, now time.Time) {
	if q == nil || KindOf(err) != ErrRateLimited {
		return
	}
	penalty := quotaPenalty
	if d := RetryAfterOf(err); d > penalty {
		penalty = d
	}
	q.mu.Lock()
	q.cool[name] = now.Add(penalty)
	q.saveLocked()
	q.mu.Unlock()
}

// recordSuccess 清掉 provider 的冷却状态。
func (q *quotaTracker) recordSuccess(name string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	if _, ok := q.cool[name]; ok {
		delete(q.cool, name)
		q.saveLocked()
	}
	q.mu.Unlock()
}

// remaining 返回 provider 的剩余配额; 未知时返回 -1。
func (q *quotaTracker) remaining(p Provider) int {
	if p == nil {
		return -1
	}
	if r, ok := p.(remainingReporter); ok {
		return r.Remaining()
	}
	return -1
}

// cooling 返回 provider 是否处于限流冷却中。
func (q *quotaTracker) cooling(name string) bool {
	return !q.available(name, time.Now())
}
