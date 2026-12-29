// Package metrics 持续迭代观测指标体系。
//
// 设计目标: 为 claude-go 各模块提供固定的、可持续跟踪的质量指标,
// 使每次迭代的效果可量化对比 (类似 MLOps 的 experiment tracking)。
//
// 存储: 全部通过 Prometheus 采集, 本地仅保留内存缓冲用于即时查询。
//
// 使用方式:
//
//	collector := metrics.NewCollector(stateDir)
//	collector.Record("dreaming", "dream_compression_ratio", 3.5)
//	collector.RecordWithLabels("team", "stage_pass_rate", 0.85, map[string]string{"workflow": "development"})
//	summary := collector.Summary("dreaming")
package metrics

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// MetricEvent 单次指标事件 (内存中的原子单元)。
type MetricEvent struct {
	Timestamp time.Time         `json:"ts"`
	Module    string            `json:"module"`
	Name      string            `json:"name"`
	Value     float64           `json:"value"`
	Labels    map[string]string `json:"labels,omitempty"`
	RunID     string            `json:"run_id,omitempty"`
	// Team 团队名 (design/03 §1.3 跨源对账的第二个键)。
	//
	// 为什么必须与 RunID **分成两个字段**: 改造前全仓 59 个 RecordRun 调用点**无一例外**
	// 把 `team.Name` 传进 RunID —— 一个叫 run_id 的字段里装的是团队名。于是
	// llm.jsonl (真 run_id) 与 team.jsonl (团队名) 按 run_id 根本 join 不上, 而字段名
	// 让人以为能。
	//
	// 直觉修法是"把团队名挪进 labels" —— **不行**: labels 会进 Prometheus, 加一个标签
	// 就改变序列身份 (旧序列停更、counter 历史断开)。而 Team 与 RunID 一样**只进 JSONL**,
	// 于是既恢复了 run_id 的语义、又保住了团队身份、还不碰任何 Prometheus 序列。
	// 这与 dashboard 那边奖励聚合早就在用的 `(run_id, team)` 二元组口径一致
	// (run_feedback.go: "AggregateRewards 按 (run_id, team) 过滤")。
	Team string `json:"team,omitempty"`
	// NodeID / TurnID 是 trace 四元组的下两层 (design/03 §4.1 E0)。
	//
	// 与 RunID/Team 同一条纪律: **只进 JSONL 事件, 不进 Prometheus 标签**。
	// turn 比 run 更细, 做成标签的基数问题只会更严重 ("一个 run 每个回合一个新值")。
	// 进事件则让 llm.jsonl 自己就能回答"这一轮花了多少 token"——此前只能拿
	// access.jsonl 的逐调用四元组反查, 而评测系统读的是 llm.jsonl。
	//
	// 空值 omitempty: 非引擎路径 (压缩/视觉等) 没有回合概念, 字段不出现。
	NodeID string `json:"node_id,omitempty"`
	TurnID string `json:"turn_id,omitempty"`
}

// ModuleSummary 单模块指标摘要 (供 AI 分析)。
type ModuleSummary struct {
	Module       string                 `json:"module"`
	SnapshotTime time.Time              `json:"snapshot_time"`
	Metrics      map[string]*MetricStat `json:"metrics"`
	TrendAlerts  []string               `json:"trend_alerts,omitempty"`
}

// MetricStat 单指标统计 (最近 N 次的聚合)。
type MetricStat struct {
	Name   string  `json:"name"`
	Count  int     `json:"count"`
	Last   float64 `json:"last"`
	Avg    float64 `json:"avg"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	StdDev float64 `json:"std_dev"`
	Trend  string  `json:"trend"` // "improving", "degrading", "stable"
}

// MetricCumulative 单指标累积统计 (用于 Prometheus counter)。
type MetricCumulative struct {
	Name  string  `json:"name"`
	Total float64 `json:"total"` // 自进程启动以来的累计值
	Count int     `json:"count"` // 事件数
}

// MetricHistogram 单指标直方图统计 (用于 Prometheus histogram)。
type MetricHistogram struct {
	Name   string         `json:"name"`
	Sum    float64        `json:"sum"`
	Count  int            `json:"count"`
	Bucket map[string]int `json:"bucket"` // bucket_upper_bound -> count
}

// maxCollectorBufferEvents 是单模块事件缓冲上限 (超出后丢弃最旧事件)。
// Summary 只用每个指标名最近 100 个值 (单独存于 byName), 缓冲只服务
// RecentEvents / Histogram 的有界窗口。
const maxCollectorBufferEvents = 10000

// Collector 指标采集器, 线程安全, 写入 Prometheus + JSONL 持久化 + 有界内存缓冲。
type Collector struct {
	mu       sync.Mutex
	buffer   map[string][]MetricEvent                // 有界最近事件缓冲 (RecentEvents/Histogram)
	byName   map[string]map[string][]float64         // module -> name -> 最近 100 个值 (Summary)
	cumul    map[string]map[string]*MetricCumulative // module -> name -> 进程内累计
	jsonlDir string                                  // JSONL 持久化目录, 供 dashboard 按 scrape 节奏读取
}

// NewCollector 创建指标采集器, 在 stateDir/metrics/ 下持久化 JSONL。
func NewCollector(stateDir string) *Collector {
	// 确保 Prometheus 注册已初始化
	PrometheusRegistry()
	jsonlDir := filepath.Join(stateDir, "metrics")
	_ = os.MkdirAll(jsonlDir, 0o755)
	c := &Collector{
		buffer:   make(map[string][]MetricEvent),
		byName:   make(map[string]map[string][]float64),
		cumul:    make(map[string]map[string]*MetricCumulative),
		jsonlDir: jsonlDir,
	}
	return c
}

// Record 记录一个指标值。
func (c *Collector) Record(module, name string, value float64) {
	c.RecordWithLabels(module, name, value, nil)
}

// RecordWithLabels 记录带标签的指标值。
func (c *Collector) RecordWithLabels(module, name string, value float64, labels map[string]string) {
	c.RecordAtTime(module, name, value, labels, time.Now())
}

// RecordAtTime 记录指定时间戳的指标值。
// 同一批指标共享时间戳, 确保 dashboard 能正确分组聚合。
// 同时写入 Prometheus 原生指标 (通过 prom_registry.go)。
func (c *Collector) RecordAtTime(module, name string, value float64, labels map[string]string, ts time.Time) {
	c.record(MetricEvent{Timestamp: ts, Module: module, Name: name, Value: value, Labels: labels})
}

// RecordRun 记录一个带 RunID 的指标值 (用于团队/任务级别追踪)。
//
// ⚠️ 新代码请用 RecordRunTeam: 本方法的 runID 参数历史上被全部调用方传成了**团队名**
// (见 MetricEvent.Team 的注释), 只保留它是因为它是公开 API。
func (c *Collector) RecordRun(module, name string, value float64, runID string, labels map[string]string) {
	c.record(MetricEvent{Timestamp: time.Now(), Module: module, Name: name, Value: value, Labels: labels, RunID: runID})
}

// RecordRunTeam 记录一个同时带 **RunID 与团队名**的指标值 (design/03 §1.3)。
//
// 两个键分开传而不是拼成一个字符串: 拼起来的话消费方要靠约定的分隔符切开, 而团队名
// 里出现分隔符就静默切错 —— 本仓的团队名来自用户输入。
// 两者都**只进 JSONL, 不进 Prometheus 标签**, 理由见 MetricEvent.Team 与 RecordRunAtTime。
func (c *Collector) RecordRunTeam(module, name string, value float64, runID, team string, labels map[string]string) {
	c.record(MetricEvent{Timestamp: time.Now(), Module: module, Name: name, Value: value,
		Labels: labels, RunID: runID, Team: team})
}

// RecordRunAtTime 记录**同时**带 RunID 与指定时间戳的指标值
// (design/03 §1.3 E0 验收项「llm.jsonl 可按 run_id 聚合」)。
//
// 为什么需要第三个变体而不是让调用方二选一: llm 采集器同时要这两件事 ——
// 一次 LLM 调用的多个指标必须共享同一个时间戳 (dashboard 的 handleLLMStats 按
// (ts, model) 分组), 而 run_id 是跨源对账的唯一关联键。缺前者聚合会散成多组,
// 缺后者 llm.jsonl 与团队轨迹只能按时间戳粗对齐。
//
// ⚠️ **RunID 刻意只进 JSONL 事件, 不进 Prometheus 标签** —— 这不是遗漏:
// run_id 每次团队运行一个新值, 做成标签就是无界基数 (一个跑过几千轮的部署会让
// llm_* 指标炸成几千条时间序列), 且会让既有 Grafana 查询的聚合口径静默改变。
// JSONL 那一路是逐事件追加的日志, 加字段既不改既有消费方 (读 labels 的代码
// 一个字不动) 也没有基数问题。这也是 MetricEvent.RunID 从一开始就与 Labels
// 分开的原因 (RecordRun 就是这么用的)。
func (c *Collector) RecordRunAtTime(module, name string, value float64, runID string, labels map[string]string, ts time.Time) {
	c.RecordTraceAtTime(module, name, value, runID, "", "", labels, ts)
}

// RecordTraceAtTime 记录带完整 trace 定位键 (run/node/turn) 与指定时间戳的指标值。
//
// 与 RecordRunAtTime 同一纪律 (三键都只进 JSONL, 不进 Prometheus 标签), 只是把
// node/turn 也带上。调用方是 llm 采集器: 一次 LLM 调用的全部指标必须带同一组定位键,
// 否则按 turn 过滤时会**静默漏掉**个别事件 (熔断/提示词构成那几条曾真实漏过 run_id)。
func (c *Collector) RecordTraceAtTime(module, name string, value float64, runID, nodeID, turnID string, labels map[string]string, ts time.Time) {
	c.record(MetricEvent{Timestamp: ts, Module: module, Name: name, Value: value, Labels: labels,
		RunID: runID, NodeID: nodeID, TurnID: turnID})
}

// record 三个 Record*AtTime/Run 变体的**唯一**落地实现。
//
// 合成一处而不是各写一份: 改造前 RecordAtTime 与 RecordRun 是两份逐字节相同的
// 五行 (缓冲 + Prometheus + JSONL), 再加第三个变体就是三份 —— 而这三份里任何一份
// 漏掉 Prometheus 或 JSONL, 表现都是"某些指标在某个面板上看不到"。
func (c *Collector) record(evt MetricEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()

	b := append(c.buffer[evt.Module], evt)
	if len(b) > maxCollectorBufferEvents*2 {
		n := copy(b, b[len(b)-maxCollectorBufferEvents:])
		for i := n; i < len(b); i++ {
			b[i] = MetricEvent{}
		}
		b = b[:n]
	}
	c.buffer[evt.Module] = b

	names := c.byName[evt.Module]
	if names == nil {
		names = make(map[string][]float64)
		c.byName[evt.Module] = names
	}
	vals := append(names[evt.Name], evt.Value)
	if len(vals) > 100 {
		vals = vals[len(vals)-100:]
	}
	names[evt.Name] = vals

	cm := c.cumul[evt.Module]
	if cm == nil {
		cm = make(map[string]*MetricCumulative)
		c.cumul[evt.Module] = cm
	}
	mc := cm[evt.Name]
	if mc == nil {
		mc = &MetricCumulative{Name: evt.Name}
		cm[evt.Name] = mc
	}
	mc.Total += evt.Value
	mc.Count++

	// 同时写入 Prometheus 原生指标 (注意: 只传 Labels, RunID 不进标签)
	recordPromMetric(evt.Module, evt.Name, evt.Value, evt.Labels)

	// 持久化到 JSONL (供 dashboard scrape)
	c.appendJSONL(evt.Module, evt)
}

// appendJSONL 将事件以 JSONL 格式追加到对应模块的文件。
func (c *Collector) appendJSONL(module string, evt MetricEvent) {
	if c.jsonlDir == "" {
		return
	}
	path := filepath.Join(c.jsonlDir, module+".jsonl")
	line, err := json.Marshal(evt)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	f.Write(append(line, '\n'))
	f.Close()
}

// Summary 生成单模块的指标摘要 (基于每个指标名最近 100 个值)。
func (c *Collector) Summary(module string) *ModuleSummary {
	c.mu.Lock()
	grouped := make(map[string][]float64, len(c.byName[module]))
	for name, vals := range c.byName[module] {
		cp := make([]float64, len(vals))
		copy(cp, vals)
		grouped[name] = cp
	}
	c.mu.Unlock()

	summary := &ModuleSummary{
		Module:       module,
		SnapshotTime: time.Now(),
		Metrics:      make(map[string]*MetricStat),
	}

	for name, values := range grouped {
		recent := values
		if len(recent) > 100 {
			recent = recent[len(recent)-100:]
		}
		stat := computeStat(name, recent)
		summary.Metrics[name] = stat

		if alert := detectTrend(name, recent); alert != "" {
			summary.TrendAlerts = append(summary.TrendAlerts, alert)
		}
	}

	return summary
}

// RecentEvents 返回某模块最近 N 条事件 (用于 /metrics Prometheus 端点)。
func (c *Collector) RecentEvents(module string, n int) []MetricEvent {
	c.mu.Lock()
	events := make([]MetricEvent, len(c.buffer[module]))
	copy(events, c.buffer[module])
	c.mu.Unlock()
	if len(events) > n {
		return events[len(events)-n:]
	}
	return events
}

// Cumulative 返回某模块所有指标的累积总和 (用于 Prometheus counter)。
// 累计值独立于有界事件缓冲, 保留进程启动以来全部事件的精确总和。
func (c *Collector) Cumulative(module string) map[string]*MetricCumulative {
	c.mu.Lock()
	defer c.mu.Unlock()
	grouped := make(map[string]*MetricCumulative, len(c.cumul[module]))
	for name, mc := range c.cumul[module] {
		cp := *mc
		grouped[name] = &cp
	}
	return grouped
}

// Histogram 返回某模块指定指标在有界事件缓冲窗口内的直方图统计
// (用于 Prometheus histogram; 超出 maxCollectorBufferEvents 的最旧事件不参与)。
func (c *Collector) Histogram(module, name string, buckets []float64) *MetricHistogram {
	c.mu.Lock()
	events := make([]MetricEvent, len(c.buffer[module]))
	copy(events, c.buffer[module])
	c.mu.Unlock()

	h := &MetricHistogram{
		Name:   name,
		Bucket: make(map[string]int),
	}
	for _, b := range buckets {
		h.Bucket[fmt.Sprintf("%.6g", b)] = 0
	}
	h.Bucket["+Inf"] = 0

	for _, e := range events {
		if e.Name != name {
			continue
		}
		h.Sum += e.Value
		h.Count++
		for _, b := range buckets {
			if e.Value <= b {
				h.Bucket[fmt.Sprintf("%.6g", b)]++
			}
		}
		h.Bucket["+Inf"]++
	}
	return h
}

// HistogramDefaults 返回默认直方图桶 (适合耗时秒数分布)。
func HistogramDefaults() []float64 {
	return []float64{0.1, 0.5, 1, 2, 5, 10, 15, 30, 60, 120, 300, 600}
}

// AllSummaries 生成所有模块的摘要。
func (c *Collector) AllSummaries() []*ModuleSummary {
	c.mu.Lock()
	modules := make([]string, 0, len(c.buffer))
	for m := range c.buffer {
		modules = append(modules, m)
	}
	c.mu.Unlock()

	sort.Strings(modules)
	var result []*ModuleSummary
	for _, m := range modules {
		result = append(result, c.Summary(m))
	}
	return result
}

// Close 空实现 —— Collector 已不再持有文件句柄 (JSONL 每次追加即开关), 无需释放。
// Close no-op (no longer manages file handles).
func (c *Collector) Close() {}

// computeStat 对一组取值算统计量: 计数/末值/均值/极值/标准差, 以及"前半 vs 后半"的趋势标签。
//
// 算法解读：
//
//	原理：两遍扫描 —— 第一遍求均值与极值, 第二遍求总体标准差 (除以 n, 不是 n-1);
//	      趋势用后半均值相对前半均值的**相对变化**判定, 阈值 ±10%。
//	关键不变量：趋势只在 n >= 4 时判定 —— 样本少于 4 个时前后半各不足 2 个点,
//	      算出来的变化纯属噪声。分母用 |前半均值| + 1e-10 而不是绝对值差: 均值
//	      接近 0 的指标 (如净值) 用绝对差会永远判成 stable。
//	代价与边界：O(n) 两遍, n 已由调用方截到最近 100 条; 用的是**总体**标准差,
//	      与样本标准差差一个 sqrt(n/(n-1)) 因子, 跨工具对比时要留意口径。
//	设计权衡：不做线性回归取斜率 —— 那是更"正确"的趋势判据, 但对 100 个点的
//	      短窗口而言, 前后半均值差更抗离群点, 也更容易向人解释。
func computeStat(name string, values []float64) *MetricStat {
	n := len(values)
	if n == 0 {
		return &MetricStat{Name: name}
	}

	sum := 0.0
	minV, maxV := values[0], values[0]
	for _, v := range values {
		sum += v
		if v < minV {
			minV = v
		}
		if v > maxV {
			maxV = v
		}
	}
	avg := sum / float64(n)

	// 标准差
	variance := 0.0
	for _, v := range values {
		variance += (v - avg) * (v - avg)
	}
	stddev := math.Sqrt(variance / float64(n))

	// 趋势: 比较前半 vs 后半平均
	trend := "stable"
	if n >= 4 {
		mid := n / 2
		firstHalf := avg2(values[:mid])
		secondHalf := avg2(values[mid:])
		delta := (secondHalf - firstHalf) / (math.Abs(firstHalf) + 1e-10)
		if delta > 0.1 {
			trend = "improving"
		} else if delta < -0.1 {
			trend = "degrading"
		}
	}

	return &MetricStat{
		Name:   name,
		Count:  n,
		Last:   values[n-1],
		Avg:    avg,
		Min:    minV,
		Max:    maxV,
		StdDev: stddev,
		Trend:  trend,
	}
}

// avg2 求算术平均; 空切片返回 0 (避免 0/0 得到 NaN 污染下游比较)。
func avg2(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sum := 0.0
	for _, v := range values {
		sum += v
	}
	return sum / float64(len(values))
}

// detectTrend 判定指标是否"显著下降"并生成告警文案; 未达阈值时返回空串。
//
// 算法解读：
//
//	原理：与 computeStat 同款的前后半均值比较, 但门槛更严 —— 样本数 >= 6 且
//	      相对跌幅超过 20% 才报警 (computeStat 的标签是 10%, 只用于展示)。
//	关键不变量：只有**下降**会告警, 上升返回空串 —— 这个函数是质量告警器而不是
//	      趋势分类器, 名称叫 detectTrend 但语义是"detectDegradation"。
//	代价与边界：样本 < 6 或前后半均值都为 0 时静默返回空串 (不报"无法判定");
//	      因此"指标刚上线还没攒够数据"与"指标健康"在调用方看来完全一样。
//	设计权衡：阈值硬编码 20%, 不从配置读 —— 告警口径要跨模块可比, 允许逐指标
//	      配置会让"显著下降"在每张面板上有不同含义。
func detectTrend(name string, values []float64) string {
	if len(values) < 6 {
		return ""
	}
	mid := len(values) / 2
	firstAvg := avg2(values[:mid])
	secondAvg := avg2(values[mid:])

	if firstAvg == 0 && secondAvg == 0 {
		return ""
	}

	delta := (secondAvg - firstAvg) / (math.Abs(firstAvg) + 1e-10)
	if delta < -0.2 {
		return fmt.Sprintf("⚠️ %s 显著下降 (%.1f%%), 前半均值=%.2f → 后半均值=%.2f", name, delta*100, firstAvg, secondAvg)
	}
	return ""
}

// ─── 各模块固定指标定义 (作为文档 + 常量) ─────────────────────────────────────

// Dreaming 指标
const (
	MDreamCount            = "dream_count"             // 总整理次数
	MDreamSessionsInput    = "dream_sessions_input"    // 输入会话数
	MDreamCompressionRatio = "dream_compression_ratio" // 压缩率 (输入字符/输出字符)
	MDreamDurationSec      = "dream_duration_sec"      // 整理耗时(秒)
	MDreamErrorCount       = "dream_error_count"       // 失败次数
	MDreamOutputSize       = "dream_output_size"       // 输出大小(字符)

	// V3: Dreaming 健康度指标
	MDreamSessionsPending       = "dream_sessions_pending"            // 待处理会话数
	MDreamHoursSinceLast        = "dream_hours_since_last"            // 距上次 dream 小时数
	MDreamGateBlockSessionsLow  = "dream_gate_block_sessions_low"     // 门控: 会话不足
	MDreamGateBlockTimeShort    = "dream_gate_block_time_short"       // 门控: 时间不足
	MDreamGateBlockDreaming     = "dream_gate_block_already_dreaming" // 门控: 已在执行
	MDreamGateBlockLockHeld     = "dream_gate_block_lock_held"        // 门控: 锁被持有
	MDreamGateBlockScanThrottle = "dream_gate_block_scan_throttle"    // 门控: 扫描节流
	MDreamTriggerSource         = "dream_trigger_source"              // 触发来源
	MDreamConsolidatorFacts     = "dream_consolidator_facts"          // Consolidator 产出事实数
	MDreamConsolidatorContra    = "dream_consolidator_contradictions" // 矛盾检测数
	MDreamConsolidatorPatterns  = "dream_consolidator_patterns"       // 模式发现数
)

// Evolution 指标
const (
	MEvoExperienceCount = "evo_experience_count"    // 经验总数
	MEvoTrajectoryCount = "evo_trajectory_count"    // 轨迹总数
	MEvoSuccessRate     = "evo_success_rate"        // 成功轨迹率
	MEvoUtilizationRate = "evo_utilization_rate"    // 经验使用率 (至少用过1次的/总数)
	MEvoAvgQuality      = "evo_avg_quality"         // 平均质量分
	MEvoQualityMin      = "evo_quality_min"         // 最低质量分
	MEvoQualityMax      = "evo_quality_max"         // 最高质量分
	MEvoDistillCount    = "evo_distill_count"       // 提炼次数
	MEvoPruneCount      = "evo_prune_count"         // 剪枝数量
	MEvoFailTrajectory  = "evo_fail_trajectory_pct" // 失败轨迹占比

	// 13.8.2 六新指标（三层金字塔 L1 健康度 / L2 效果）。折叠口径见
	// pkg/evolution/ledger.go；产方：CollectMetrics（gauge 快照）与
	// EvoRollbackTool（rollback counter），学习路径 token 由 llm.jsonl 标签折叠。
	MEvoLearnRoundCount       = "learn_round_count"        // 学习轮次 (counter)
	MEvoLearnRoundDuration    = "learn_round_duration_sec" // 单轮学习耗时 (gauge)
	MEvoLearnLLMTokens        = "learn_llm_tokens"         // 学习路径 LLM token (counter, source=evolution)
	MEvoLearningCostRatio     = "learning_cost_ratio"      // 学习 token ÷ 总 token (gauge, 闸 ≤0.10)
	MEvoRewardDistKS          = "reward_dist_ks"           // 奖励分布漂移 KS (gauge, >0.3 告警)
	MEvoCanaryWinRate         = "canary_win_rate"          // 灰度实验 uplift>0 占比 (gauge, 周<0.4 告警)
	MEvoPromoteSurvival30d    = "promote_survival_30d"     // 晋升 30 天生存率 (gauge, <0.7 告警)
	MEvoRollbackCount         = "evo_rollback_count"       // 回滚触发数 (counter)
	MEvoInjectionUpliftPaired = "injection_uplift_paired"  // 配对注入 uplift (gauge, NaN=无可判定桶不落盘)
)

// Task 指标
const (
	MTaskCreatedCount   = "task_created_count"   // 创建总数
	MTaskCompletedCount = "task_completed_count" // 完成总数
	MTaskFailedCount    = "task_failed_count"    // 失败总数
	MTaskCompletionRate = "task_completion_rate" // 完成率
)

// Team 指标 — 整团队级
const (
	MTeamRunCount      = "team_run_count"       // 运行总数
	MTeamSuccessCount  = "team_success_count"   // 成功次数
	MTeamFailCount     = "team_fail_count"      // 失败次数
	MTeamDurationSec   = "team_duration_sec"    // 运行耗时(秒)
	MTeamStagePassRate = "team_stage_pass_rate" // 阶段通过率
	MTeamEvalPassRate  = "team_eval_pass_rate"  // 评审通过率
	MTeamBuildPassRate = "team_build_pass_rate" // 编译通过率
	MTeamTestPassRate  = "team_test_pass_rate"  // 测试通过率
	MTeamOutputAvgLen  = "team_output_avg_len"  // 平均产出长度
	MTeamRoundCount    = "team_round_count"     // 对抗轮数
	MTeamFileCount     = "team_file_count"      // 产出文件数
)

// Team 指标 — Stage 级 (每次 stage 完成即上报, 可绘制阶段耗时/成功率分布)
const (
	MTeamStageCount        = "team_stage_count"         // 阶段执行次数
	MTeamStageDurationSec  = "team_stage_duration_sec"  // 单阶段耗时
	MTeamStageSuccessCount = "team_stage_success_count" // 单阶段成功次数
	MTeamStageFailCount    = "team_stage_fail_count"    // 单阶段失败次数
	MTeamStageRetryCount   = "team_stage_retry_count"   // 单阶段重试次数
	MTeamStageOutputLen    = "team_stage_output_len"    // 单阶段产出长度
	MTeamStageToolCalls    = "team_stage_tool_calls"    // 单阶段工具调用数
	MTeamAgentRunCount     = "team_agent_run_count"     // Agent 触发次数
	MTeamAgentDurationSec  = "team_agent_duration_sec"  // Agent 单次耗时
	MTeamBlackboardWrites  = "team_blackboard_writes"   // 黑板写入次数
)

// Team 指标 — WBS 粒度/拆分观测
const (
	MWBSTaskEstimatedMinutes    = "wbs_task_estimated_minutes"    // WBS 任务预计耗时(分钟)
	MWBSTaskActualDurationSec   = "wbs_task_actual_duration_sec"  // WBS 任务实际耗时(秒)
	MWBSSplitCount              = "wbs_split_count"               // sizing gate 产生的拆分 leaf 数
	MWBSTimeoutSplitCount       = "wbs_timeout_split_count"       // timeout 触发 split-on-timeout 次数
	MWBSLeafFiles               = "wbs_leaf_files"                // Leaf 任务目标文件数
	MWBSMaterializedFiles       = "wbs_materialized_files"        // Leaf 任务实际物化文件数
	MWBSBuildRootDetected       = "wbs_build_root_detected"       // Leaf 任务检测到的构建根目录
	MWBSParallelGroupSize       = "wbs_parallel_group_size"       // parallel group 内任务数
	MWBSFailedBlockedDependents = "wbs_failed_blocked_dependents" // failed leaf 级联阻塞的下游数
)

// Sandbox 指标 — agent 代码执行沙盒。
const (
	MSandboxRunCount                = "sandbox_run_count"                 // 沙盒运行次数
	MSandboxActiveCount             = "sandbox_active_count"              // 当前活跃沙盒数
	MSandboxDurationMs              = "sandbox_duration_ms"               // 沙盒运行耗时(ms)
	MSandboxSetupMs                 = "sandbox_setup_ms"                  // 沙盒启动耗时(ms)
	MSandboxRunnerSelected          = "sandbox_runner_selected"           // runtime 可用/选中事件
	MSandboxProbeLatencyMs          = "sandbox_probe_latency_ms"          // runtime 探测耗时(ms)
	MSandboxMemoryLimitBytes        = "sandbox_memory_limit_bytes"        // 内存限制(bytes)
	MSandboxOutputLimitBytes        = "sandbox_output_limit_bytes"        // 输出限制(bytes)
	MSandboxExitCode                = "sandbox_exit_code"                 // 退出码
	MSandboxOOMCount                = "sandbox_oom_count"                 // OOM 次数
	MSandboxTimeoutCount            = "sandbox_timeout_count"             // 超时次数
	MSandboxOutputLimitCount        = "sandbox_output_limit_count"        // 输出超限次数
	MSandboxPidsLimitCount          = "sandbox_pids_limit_count"          // pids 超限次数
	MSandboxRuntimeUnavailableCount = "sandbox_runtime_unavailable_count" // runtime 不可用次数
	MSandboxCleanupFailedCount      = "sandbox_cleanup_failed_count"      // 清理失败次数

	// 统一沙箱契约与分层多后端质量指标 (v2.0)。写入 sandbox.jsonl 供质量面板聚合与横向对比。
	MSandboxAcquireCount             = "sandbox_acquire_count"                    // 领取事件计数 (labels: runtime, acquire_path, result)
	MSandboxReleaseAckMs             = "sandbox_release_ack_ms"                   // release_ack 耗时 (fence + 下发停止)
	MSandboxSlotRecyclableMs         = "sandbox_slot_recyclable_ms"               // 槽位真正可回收耗时 (容器终止+日志归档+卷清理)
	MSandboxExecOverheadMs           = "sandbox_exec_overhead_ms"                 // 执行通道控制开销 (不含用户进程本身耗时, 仅后端实测上报)
	MSandboxPoolShells               = "sandbox_pool_shells"                      // 壳池各状态壳数 gauge (labels: runtime, pool, state)
	MSandboxMicroVMRestoreMs         = "sandbox_microvm_restore_ms"               // microVM 快照恢复耗时 (labels: runtime, mode=restore_local, purpose)
	MSandboxMicroVMPoolAcquireMs     = "sandbox_microvm_pool_acquire_ms"          // microVM 池领取耗时 (labels: runtime, result=hit|pool_acquire_empty, purpose)
	MSandboxMicroVMColdBootMs        = "sandbox_microvm_cold_boot_ms"             // microVM 非快照冷启动到 supervisor 就绪耗时 (labels: runtime, purpose)
	MSandboxRemovedUnarchivedEvicted = "sandbox_removed_evicted_unarchived_count" // removed 状态未归档先被淘汰 (必须恒为 0)
	MSandboxAtomicSwapCount          = "sandbox_atomic_swap_count"                // 原子替换次数 (热路径应为 0)
	MSandboxDegradedCount            = "sandbox_degraded_count"                   // 跨驱动降级计数 (labels: runtime, fallback_from, reason)
	MSandboxSupervisorRttMs          = "sandbox_supervisor_rtt_ms"                // supervisor 心跳 RTT
	MSandboxShellPutMs               = "sandbox_shell_put_ms"                     // pods/dynamic PUT 往返耗时
	MSandboxShellContainerReadyMs    = "sandbox_shell_container_ready_ms"         // 动态容器从 PUT 到 Running 耗时
	MSandboxDynamicVolumeHostMountMs = "sandbox_dynamic_volume_hostmount_ms"      // 动态卷 HostMounted 耗时
	MSandboxPodReadyMs               = "sandbox_pod_ready_ms"                     // 普通 Pod 创建→Running 耗时
	MSandboxPodScheduleMs            = "sandbox_pod_schedule_ms"                  // 普通 Pod 创建→调度绑定耗时
	MSandboxImagePullMs              = "sandbox_image_pull_ms"                    // 镜像拉取耗时 (labels: runtime, cold)
	MSandboxDockerStageMs            = "sandbox_docker_stage_ms"                  // docker 分阶段耗时 (labels: stage)
	MSandboxDockerImagePresent       = "sandbox_docker_image_present"             // 运行前镜像是否已在本地 (1/0)
	MSandboxCgroupPeakMemoryBytes    = "sandbox_cgroup_peak_memory_bytes"         // cgroup memory.peak 峰值内存
	MSandboxCgroupMigrateMs          = "sandbox_cgroup_migrate_ms"                // cgroup 建组与进程迁入耗时
	MSandboxProcessSpawnMs           = "sandbox_process_spawn_ms"                 // 进程创建启动耗时
	MSandboxProcessReapMs            = "sandbox_process_reap_ms"                  // 进程退出与整组回收耗时
)

// Cron 指标 (从 cron_jobs.json 的历史执行统计)
const (
	MCronRunCount     = "cron_run_count"     // 触发次数
	MCronSuccessCount = "cron_success_count" // 成功次数
	MCronFailCount    = "cron_fail_count"    // 失败次数
	MCronDurationSec  = "cron_duration_sec"  // 运行耗时
)

// Swarm Intel 指标 (群体智能预测/模拟)
const (
	MSwarmRunCount       = "swarm_run_count"        // 预测/模拟总次数
	MSwarmSuccessCount   = "swarm_success_count"    // 成功次数
	MSwarmConsensus      = "swarm_consensus"        // 共识度 (0-1)
	MSwarmBrierScore     = "swarm_brier_score"      // Brier 校准分数
	MSwarmDiversity      = "swarm_diversity"        // 多样性分数 (0-1)
	MSwarmLatencyMs      = "swarm_latency_ms"       // 延迟 (ms)
	MSwarmDebateSkipRate = "swarm_debate_skip_rate" // 辩论跳过率
	MSwarmLLMCalls       = "swarm_llm_calls"        // 单次 LLM 调用数
)

// Memory 指标
const (
	MMemEntryCount     = "mem_entry_count"      // 记忆条目数
	MMemAvgAccessCount = "mem_avg_access_count" // 平均访问次数
	MMemPruneCount     = "mem_prune_count"      // 修剪次数
	MMemRetrievalCount = "mem_retrieval_count"  // 检索次数 (全层合计)

	// V4: 按层拆开的检索遥测。旧口径 mem_retrieval_count 分不出 L1/L2, 而
	// **L1 才是注入的大头** (实测 top-7 合计 ~19K 字符, L2 为 0) —— 于是
	// "记忆到底注入了多少、命中几条"在账本上此前完全没有落点。
	MMemRetrievalCountL1 = "mem_retrieval_count_l1" // L1 (情景记忆) 命中条数
	MMemRetrievalCountL2 = "mem_retrieval_count_l2" // L2 (结构化事实) 命中条数
	MMemInjectionChars   = "mem_injection_chars"    // 单次检索注入的字符数

	// V3: L2 FactStore 指标
	MFactTotalCount         = "fact_total_count"          // L2 事实总数
	MFactActiveCount        = "fact_active_count"         // 活跃事实数
	MFactArchivedCount      = "fact_archived_count"       // 已归档事实数
	MFactEvergreenCount     = "fact_evergreen_count"      // 永久豁免事实数
	MFactAvgRetention       = "fact_avg_retention"        // 平均保留率
	MFactIngestCount        = "fact_ingest_count"         // 新事实摄入数
	MFactDecayArchivedCount = "fact_decay_archived_count" // 衰减归档数
	MFactConnectionCount    = "fact_connection_count"     // 事实间关联数

	// V3: 失忆风险指标
	MAmnesiaRiskScore     = "amnesia_risk_score"     // 综合失忆风险评分 (0-100)
	MPrecompactFactsSaved = "precompact_facts_saved" // PreCompact 抢救事实数
)

// LLM 指标 (跨模块通用的大模型调用观测)
const (
	MLLMCallCount             = "llm_call_count"              // 调用总数
	MLLMSuccessCount          = "llm_success_count"           // 成功数
	MLLMErrorCount            = "llm_error_count"             // 失败数
	MLLMRetryCount            = "llm_retry_count"             // 重试次数
	MLLMDurationSec           = "llm_duration_sec"            // 单次耗时(秒)
	MLLMTTFTMs                = "llm_ttft_ms"                 // 首字耗时(毫秒): 请求发出 → 首个正文/思考增量
	MLLMInputTokens           = "llm_input_tokens"            // 输入 token
	MLLMOutputTokens          = "llm_output_tokens"           // 输出 token
	MLLMCacheReadTokens       = "llm_cache_read_tokens"       // 缓存命中 token
	MLLMCacheCreateTokens     = "llm_cache_create_tokens"     // 缓存创建 token
	MLLMTotalTokens           = "llm_total_tokens"            // 总 token
	MLLMRateLimitCount        = "llm_rate_limit_count"        // 429 次数
	MLLMOverloadCount         = "llm_overload_count"          // 过载次数
	MLLMTimeoutCount          = "llm_timeout_count"           // 超时次数
	MLLMRefusalCount          = "llm_refusal_count"           // 拒答次数
	MLLMPromptTooLong         = "llm_prompt_too_long"         // prompt 超长次数
	MLLMPromptComponentChars  = "llm_prompt_component_chars"  // prompt 组件字符数
	MLLMPromptComponentTokens = "llm_prompt_component_tokens" // prompt 组件估算 token 数
	MLLMPromptSurfaceTokens   = "llm_prompt_surface_tokens"   // prompt 组件 usage 锚定 token (F10 表面定价)
	// 思考观测与配额耗尽指标 (thinkingpolicy 原子能力配套观测)。
	MLLMThinkingChars       = "llm_thinking_chars"                 // 单次响应 thinking 字符数 (histogram, 成功调用显式记 0)
	MLLMTextChars           = "llm_text_chars"                     // 单次响应正文 text 字符数 (histogram)
	MLLMThinkingTokensEst   = "llm_thinking_tokens_est"            // 有效思考 token 数 (上游报告优先, 否则字符/usage 估算) (histogram)
	MLLMThinkingRatio       = "llm_thinking_ratio"                 // 思考 token 占 output_tokens 比例 (histogram)
	MLLMThinkingDurationMs  = "llm_thinking_duration_ms"           // 思考增量首末时间差 (毫秒) (histogram)
	MLLMPureThinkingTrunc   = "llm_pure_thinking_truncation_count" // max_tokens 且只有 thinking 无正文无工具的截断次数 (counter)
	MLLMQuotaExhaustedCount = "llm_quota_exhausted_count"          // 配额耗尽 (error_kind=quota_exhausted, 区别于普通 429 rate_limit) 次数 (counter)
)

// LLM 限流/熔断 指标 (与 RateLimitGuard / Client 熔断器状态绑定, 周期性采样)
const (
	// RateLimitGuard (每次 LLM 调用或周期采样记录)
	MLLMGuardInFlight    = "llm_guard_in_flight"    // 当前在途请求数 (gauge)
	MLLMGuardMaxParallel = "llm_guard_max_parallel" // 当前允许最大并发 (gauge, AIMD)
	MLLMGuardRPMTokens   = "llm_guard_rpm_tokens"   // 令牌桶剩余 (gauge)
	MLLMGuardPauseSec    = "llm_guard_pause_sec"    // 全局退避剩余秒数 (gauge)
	MLLMGuardWaitSec     = "llm_guard_wait_sec"     // 单次准入等待时间 (histogram)
	MLLMGuardAIMDCut     = "llm_guard_aimd_cut"     // AIMD 降并发事件 (counter)

	// 熔断器 (连续失败触发)
	MLLMCircuitTrips      = "llm_circuit_trips"       // 熔断触发事件 (counter)
	MLLMCircuitOpenGauge  = "llm_circuit_open"        // 当前是否熔断 (gauge 0/1)
	MLLMCircuitFailStreak = "llm_circuit_fail_streak" // 连续失败计数 (gauge)
)

// ─── Prometheus 指标类型分类 ──────────────────────────────────────────────

const KindPromHistogram = "histogram"

// MetricType 定义每个指标的 Prometheus 类型 (仅列出常量中定义的指标)。
var MetricType = map[string]MetricKind{
	// LLM 计数器 (单调递增)
	MLLMCallCount:           "counter",
	MLLMSuccessCount:        "counter",
	MLLMErrorCount:          "counter",
	MLLMRetryCount:          "counter",
	MLLMRateLimitCount:      "counter",
	MLLMOverloadCount:       "counter",
	MLLMTimeoutCount:        "counter",
	MLLMRefusalCount:        "counter",
	MLLMPromptTooLong:       "counter",
	MLLMGuardAIMDCut:        "counter",
	MLLMCircuitTrips:        "counter",
	MLLMPureThinkingTrunc:   "counter",
	MLLMQuotaExhaustedCount: "counter",

	// LLM 状态 (gauge)
	MLLMGuardInFlight:     "gauge",
	MLLMGuardMaxParallel:  "gauge",
	MLLMGuardRPMTokens:    "gauge",
	MLLMGuardPauseSec:     "gauge",
	MLLMGuardWaitSec:      "gauge",
	MLLMCircuitOpenGauge:  "gauge",
	MLLMCircuitFailStreak: "gauge",

	// LLM 分布 (histogram)
	MLLMDurationSec:           "histogram",
	MLLMTTFTMs:                "histogram",
	MLLMInputTokens:           "histogram",
	MLLMOutputTokens:          "histogram",
	MLLMCacheReadTokens:       "histogram",
	MLLMCacheCreateTokens:     "histogram",
	MLLMTotalTokens:           "histogram",
	MLLMPromptComponentChars:  "histogram",
	MLLMPromptComponentTokens: "histogram",
	MLLMPromptSurfaceTokens:   "histogram",
	MLLMThinkingChars:         "histogram",
	MLLMTextChars:             "histogram",
	MLLMThinkingTokensEst:     "histogram",
	MLLMThinkingRatio:         "histogram",
	MLLMThinkingDurationMs:    "histogram",

	// Team 计数器
	MTeamRunCount:          "counter",
	MTeamSuccessCount:      "counter",
	MTeamFailCount:         "counter",
	MTeamStageCount:        "counter",
	MTeamStageSuccessCount: "counter",
	MTeamStageFailCount:    "counter",
	MTeamStageRetryCount:   "counter",
	MTeamRoundCount:        "counter",
	MTeamAgentRunCount:     "counter",
	MWBSSplitCount:         "counter",
	MWBSTimeoutSplitCount:  "counter",

	// Team 状态/比率 (gauge)
	MTeamStagePassRate:    "gauge",
	MTeamEvalPassRate:     "gauge",
	MTeamBuildPassRate:    "gauge",
	MTeamTestPassRate:     "gauge",
	MTeamOutputAvgLen:     "gauge",
	MTeamFileCount:        "gauge",
	MWBSLeafFiles:         "gauge",
	MWBSMaterializedFiles: "gauge",
	MWBSBuildRootDetected: "gauge",
	MWBSParallelGroupSize: "gauge",

	// Team 分布 (histogram)
	MTeamDurationSec:            "histogram",
	MTeamStageDurationSec:       "histogram",
	MTeamStageOutputLen:         "histogram",
	MTeamAgentDurationSec:       "histogram",
	MWBSTaskEstimatedMinutes:    "histogram",
	MWBSTaskActualDurationSec:   "histogram",
	MWBSFailedBlockedDependents: "histogram",

	// Dreaming 计数器
	MDreamCount:         "counter",
	MDreamErrorCount:    "counter",
	MDreamTriggerSource: "counter",

	// Dreaming 状态 (gauge)
	MDreamCompressionRatio:      "gauge",
	MDreamOutputSize:            "gauge",
	MDreamSessionsPending:       "gauge",
	MDreamHoursSinceLast:        "gauge",
	MDreamGateBlockSessionsLow:  "gauge",
	MDreamGateBlockTimeShort:    "gauge",
	MDreamGateBlockDreaming:     "gauge",
	MDreamGateBlockLockHeld:     "gauge",
	MDreamGateBlockScanThrottle: "gauge",
	MDreamConsolidatorFacts:     "gauge",
	MDreamConsolidatorContra:    "gauge",
	MDreamConsolidatorPatterns:  "gauge",

	// Dreaming 分布 (histogram)
	MDreamDurationSec:   "histogram",
	MDreamSessionsInput: "histogram",

	// Memory 计数器
	MMemPruneCount:          "counter",
	MMemRetrievalCount:      "counter",
	MMemRetrievalCountL1:    "counter",
	MMemRetrievalCountL2:    "counter",
	MFactIngestCount:        "counter",
	MFactDecayArchivedCount: "counter",
	MPrecompactFactsSaved:   "counter",

	// Memory 状态 (gauge)
	MMemEntryCount:       "gauge",
	MMemAvgAccessCount:   "gauge",
	MMemInjectionChars:   "gauge",
	MFactTotalCount:      "gauge",
	MFactActiveCount:     "gauge",
	MFactArchivedCount:   "gauge",
	MFactEvergreenCount:  "gauge",
	MFactAvgRetention:    "gauge",
	MFactConnectionCount: "gauge",
	MAmnesiaRiskScore:    "gauge",

	// Evolution 计数器
	MEvoDistillCount: "counter",
	MEvoPruneCount:   "counter",

	// Evolution 状态 (gauge)
	MEvoExperienceCount: "gauge",
	MEvoTrajectoryCount: "gauge",
	MEvoSuccessRate:     "gauge",
	MEvoUtilizationRate: "gauge",
	MEvoAvgQuality:      "gauge",
	MEvoQualityMin:      "gauge",
	MEvoQualityMax:      "gauge",
	MEvoFailTrajectory:  "gauge",

	// Cron 计数器
	MCronRunCount:     "counter",
	MCronSuccessCount: "counter",
	MCronFailCount:    "counter",

	// Cron 分布 (histogram)
	MCronDurationSec: "histogram",

	// Task 计数器
	MTaskCreatedCount:   "counter",
	MTaskCompletedCount: "counter",
	MTaskFailedCount:    "counter",

	// Task 状态 (gauge)
	MTaskCompletionRate: "gauge",
}
