// Package metrics — Prometheus 原生指标注册表。
//
// 使用 prometheus/client_golang 定义所有指标, 替代手动拼装文本格式的 /metrics 端点。
// Counter 单调递增, Gauge 瞬时值, Histogram 分布桶 — Prometheus 原生支持 rate()/histogram_quantile()。
package metrics

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	promOnce sync.Once
	promReg  *prometheus.Registry

	// LLM Counters
	llmCallCount      *prometheus.HistogramVec
	llmSuccessCount   *prometheus.CounterVec
	llmErrorCount     *prometheus.CounterVec
	llmRetryCount     *prometheus.HistogramVec
	llmRateLimitCount *prometheus.CounterVec
	llmOverloadCount  *prometheus.CounterVec
	llmTimeoutCount   *prometheus.CounterVec
	llmRefusalCount   *prometheus.CounterVec
	llmPromptTooLong  *prometheus.CounterVec

	// LLM Histograms
	llmDurationSec           *prometheus.HistogramVec
	llmTTFTMs                *prometheus.HistogramVec
	llmInputTokens           *prometheus.HistogramVec
	llmOutputTokens          *prometheus.HistogramVec
	llmCacheReadTokens       *prometheus.HistogramVec
	llmCacheCreateTokens     *prometheus.HistogramVec
	llmTotalTokens           *prometheus.HistogramVec
	llmPromptComponentChars  *prometheus.HistogramVec
	llmPromptComponentTokens *prometheus.HistogramVec
	llmPromptSurfaceTokens   *prometheus.HistogramVec
	llmThinkingChars         *prometheus.HistogramVec
	llmTextChars             *prometheus.HistogramVec
	llmThinkingTokensEst     *prometheus.HistogramVec
	llmThinkingRatio         *prometheus.HistogramVec
	llmThinkingDurationMs    *prometheus.HistogramVec
	llmPureThinkingTrunc     *prometheus.CounterVec
	llmQuotaExhaustedCount   *prometheus.CounterVec

	// LLM Guard / Circuit
	llmGuardInFlight     *prometheus.GaugeVec
	llmGuardMaxParallel  *prometheus.GaugeVec
	llmGuardRPMTokens    *prometheus.GaugeVec
	llmGuardPauseSec     *prometheus.GaugeVec
	llmGuardWaitSec      *prometheus.HistogramVec
	llmCircuitTrips      *prometheus.CounterVec
	llmCircuitOpenGauge  *prometheus.GaugeVec
	llmCircuitFailStreak *prometheus.GaugeVec

	// Team
	teamRunCount          *prometheus.CounterVec
	teamSuccessCount      *prometheus.CounterVec
	teamFailCount         *prometheus.CounterVec
	teamStageCount        *prometheus.CounterVec
	teamStageSuccessCount *prometheus.CounterVec
	teamStageFailCount    *prometheus.CounterVec
	teamStageRetryCount   *prometheus.HistogramVec
	teamRoundCount        *prometheus.GaugeVec
	teamAgentRunCount     *prometheus.CounterVec

	teamDurationSec      *prometheus.HistogramVec
	teamStageDurationSec *prometheus.HistogramVec
	teamAgentDurationSec *prometheus.HistogramVec

	teamStagePassRate  *prometheus.GaugeVec
	teamEvalPassRate   *prometheus.GaugeVec
	teamBuildPassRate  *prometheus.GaugeVec
	teamOutputAvgLen   *prometheus.GaugeVec
	teamFileCount      *prometheus.GaugeVec
	teamStageOutputLen *prometheus.GaugeVec

	// Dreaming
	dreamCount         *prometheus.CounterVec
	dreamErrorCount    *prometheus.CounterVec
	dreamTriggerSource *prometheus.CounterVec
	dreamDurationSec   *prometheus.HistogramVec
	dreamSessionsInput *prometheus.HistogramVec

	dreamCompressionRatio      *prometheus.GaugeVec
	dreamOutputSize            *prometheus.GaugeVec
	dreamSessionsPending       *prometheus.GaugeVec
	dreamHoursSinceLast        *prometheus.GaugeVec
	dreamGateBlockSessionsLow  *prometheus.CounterVec
	dreamGateBlockTimeShort    *prometheus.CounterVec
	dreamGateBlockDreaming     *prometheus.CounterVec
	dreamGateBlockLockHeld     *prometheus.CounterVec
	dreamGateBlockScanThrottle *prometheus.CounterVec
	dreamConsolidatorFacts     *prometheus.GaugeVec
	dreamConsolidatorContra    *prometheus.GaugeVec
	dreamConsolidatorPatterns  *prometheus.GaugeVec

	// Memory
	memEntryCount       *prometheus.GaugeVec
	memAvgAccessCount   *prometheus.GaugeVec
	memPruneCount       *prometheus.CounterVec
	memRetrievalCount   *prometheus.CounterVec
	memRetrievalCountL1 *prometheus.CounterVec
	memRetrievalCountL2 *prometheus.CounterVec
	memInjectionChars   *prometheus.GaugeVec

	factTotalCount         *prometheus.GaugeVec
	factActiveCount        *prometheus.GaugeVec
	factArchivedCount      *prometheus.GaugeVec
	factEvergreenCount     *prometheus.GaugeVec
	factAvgRetention       *prometheus.GaugeVec
	factIngestCount        *prometheus.CounterVec
	factDecayArchivedCount *prometheus.CounterVec
	factConnectionCount    *prometheus.GaugeVec
	amnesiaRiskScore       *prometheus.GaugeVec
	precompactFactsSaved   *prometheus.CounterVec

	// Evolution
	evoExperienceCount *prometheus.GaugeVec
	evoTrajectoryCount *prometheus.GaugeVec
	evoSuccessRate     *prometheus.GaugeVec
	evoUtilizationRate *prometheus.GaugeVec
	evoAvgQuality      *prometheus.GaugeVec
	evoQualityMin      *prometheus.GaugeVec
	evoQualityMax      *prometheus.GaugeVec
	evoDistillCount    *prometheus.CounterVec
	evoPruneCount      *prometheus.CounterVec
	evoFailTrajectory  *prometheus.GaugeVec

	// 13.8.2 六新指标
	evoLearnLLMTokens     *prometheus.CounterVec
	evoLearningCostRatio  *prometheus.GaugeVec
	evoRewardDistKS       *prometheus.GaugeVec
	evoCanaryWinRate      *prometheus.GaugeVec
	evoPromoteSurvival30d *prometheus.GaugeVec
	evoRollbackCount      *prometheus.CounterVec

	// Task
	taskCreatedCount   *prometheus.CounterVec
	taskCompletedCount *prometheus.CounterVec
	taskFailedCount    *prometheus.CounterVec
	taskCompletionRate *prometheus.GaugeVec

	// Swarm Intel
	swarmRunCount       *prometheus.CounterVec
	swarmSuccessCount   *prometheus.CounterVec
	swarmConsensus      *prometheus.GaugeVec
	swarmBrierScore     *prometheus.GaugeVec
	swarmDiversity      *prometheus.GaugeVec
	swarmLatencyMs      *prometheus.HistogramVec
	swarmDebateSkipRate *prometheus.GaugeVec
	swarmLLMCalls       *prometheus.GaugeVec

	// Cron
	cronRunCount     *prometheus.CounterVec
	cronSuccessCount *prometheus.CounterVec
	cronFailCount    *prometheus.CounterVec
	cronDurationSec  *prometheus.HistogramVec
	cronEnabledGauge *prometheus.GaugeVec

	// Sandbox
	sandboxRunCount                *prometheus.CounterVec
	sandboxActiveCount             *prometheus.GaugeVec
	sandboxDurationMs              *prometheus.HistogramVec
	sandboxSetupMs                 *prometheus.HistogramVec
	sandboxRunnerSelected          *prometheus.CounterVec
	sandboxProbeLatencyMs          *prometheus.HistogramVec
	sandboxMemoryLimitBytes        *prometheus.GaugeVec
	sandboxOutputLimitBytes        *prometheus.GaugeVec
	sandboxExitCode                *prometheus.GaugeVec
	sandboxOOMCount                *prometheus.CounterVec
	sandboxTimeoutCount            *prometheus.CounterVec
	sandboxOutputLimitCount        *prometheus.CounterVec
	sandboxPidsLimitCount          *prometheus.CounterVec
	sandboxRuntimeUnavailableCount *prometheus.CounterVec
	sandboxCleanupFailedCount      *prometheus.CounterVec

	// Build info
	buildInfo prometheus.Gauge
)

// defaultBuckets 通用耗时直方图的分桶 (秒), 覆盖 0.1s ~ 600s。
func defaultBuckets() []float64 {
	return []float64{0.1, 0.5, 1, 2, 5, 10, 15, 30, 60, 120, 300, 600}
}

// defaultLLMBuckets LLM 调用延迟的分桶 (秒), 低端更密 —— 首 token 与短调用都落在这里。
func defaultLLMBuckets() []float64 {
	return []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 15, 30, 60, 120}
}

// defaultMillisecondBuckets 毫秒口径的分桶 (10ms ~ 600s), 给沙箱启动/探测这类亚秒级耗时用。
func defaultMillisecondBuckets() []float64 {
	return []float64{10, 50, 100, 250, 500, 1000, 2000, 5000, 10000, 30000, 60000, 120000, 300000, 600000}
}

// initPrometheusMetrics 初始化所有 Prometheus 指标。线程安全 (sync.Once)。
func initPrometheusMetrics() {
	promReg = prometheus.NewRegistry()

	llmLabels := []string{"model", "model_alias", "status", "source", "purpose", "workflow", "role", "stop_reason", "error_kind", "http_status", "stream", "owner", "app"}
	teamLabels := []string{"team", "stage", "role", "workflow"}
	dreamLabels := []string{"trigger_source", "consolidator_result"}
	memLabels := []string{"memory_type"}
	evoLabels := []string{"evolution_stage"}
	taskLabels := []string{"task_type"}

	// ── LLM ──
	llmCallCount = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_call", Help: "LLM 调用延迟分布 (秒)", Buckets: defaultLLMBuckets(),
	}, llmLabels)
	llmSuccessCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "llm_success", Help: "LLM 成功调用次数",
	}, llmLabels)
	llmErrorCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "llm_error", Help: "LLM 失败调用次数",
	}, llmLabels)
	llmRetryCount = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_retry", Help: "LLM 重试次数", Buckets: defaultBuckets(),
	}, llmLabels)
	llmRateLimitCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "llm_rate_limit", Help: "限流 (429) 次数",
	}, llmLabels)
	llmOverloadCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "llm_overload", Help: "过载 (503/529) 次数",
	}, llmLabels)
	llmTimeoutCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "llm_timeout", Help: "超时次数",
	}, llmLabels)
	llmRefusalCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "llm_refusal", Help: "拒答次数",
	}, llmLabels)
	llmPromptTooLong = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "llm_prompt_too_long", Help: "Prompt 超长次数",
	}, llmLabels)

	llmDurationSec = llmCallCount
	// 首字耗时用毫秒口径: 典型的 0.3~3s 落在这个分桶里才分得开 (秒桶在 50ms/100ms 处太粗)。
	llmTTFTMs = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_ttft_ms", Help: "首字耗时分布 (请求发出 → 首个正文/思考增量, 毫秒)", Buckets: defaultMillisecondBuckets(),
	}, llmLabels)
	llmInputTokens = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_input_tokens", Help: "输入 token 分布", Buckets: defaultLLMBuckets(),
	}, llmLabels)
	llmOutputTokens = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_output_tokens", Help: "输出 token 分布", Buckets: defaultLLMBuckets(),
	}, llmLabels)
	llmCacheReadTokens = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_cache_read_tokens", Help: "缓存读取 token", Buckets: defaultLLMBuckets(),
	}, llmLabels)
	llmCacheCreateTokens = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_cache_create_tokens", Help: "缓存创建 token", Buckets: defaultLLMBuckets(),
	}, llmLabels)
	llmTotalTokens = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_total_tokens", Help: "总 token 分布", Buckets: defaultLLMBuckets(),
	}, llmLabels)
	llmComponentLabels := append([]string{}, llmLabels...)
	llmComponentLabels = append(llmComponentLabels, "component")
	llmPromptComponentChars = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_prompt_component_chars", Help: "Prompt 组件字符数分布", Buckets: defaultLLMBuckets(),
	}, llmComponentLabels)
	llmPromptComponentTokens = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_prompt_component_tokens", Help: "Prompt 组件估算 token 分布", Buckets: defaultLLMBuckets(),
	}, llmComponentLabels)
	llmPromptSurfaceTokens = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_prompt_surface_tokens", Help: "Prompt 组件 usage 锚定 token 分布 (真实 InputTokens 按占比再分配)", Buckets: defaultLLMBuckets(),
	}, llmComponentLabels)
	llmThinkingChars = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_thinking_chars", Help: "单次响应 thinking 字符数分布 (成功调用显式记 0)", Buckets: []float64{500, 2000, 8000, 20000, 50000, 100000},
	}, llmLabels)
	llmTextChars = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_text_chars", Help: "单次响应正文 text 字符数分布", Buckets: []float64{500, 2000, 8000, 20000, 50000, 100000},
	}, llmLabels)
	llmThinkingTokensEst = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_thinking_tokens_est", Help: "有效思考 token 数分布 (上游报告优先, 否则估算)", Buckets: []float64{128, 512, 2048, 4096, 8192, 16384, 32768, 65536},
	}, llmLabels)
	llmThinkingRatio = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_thinking_ratio", Help: "思考 token 占 output_tokens 比例分布", Buckets: []float64{0.05, 0.1, 0.2, 0.3, 0.5, 0.75, 0.9, 0.95, 1},
	}, llmLabels)
	llmThinkingDurationMs = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_thinking_duration_ms", Help: "思考增量首末时间差分布 (毫秒)", Buckets: []float64{500, 2000, 5000, 15000, 30000, 60000, 120000, 300000},
	}, llmLabels)
	llmPureThinkingTrunc = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "llm_pure_thinking_truncation_count", Help: "纯思考截断 (stop_reason=max_tokens 且只有 thinking 无正文无工具) 次数",
	}, llmLabels)
	llmQuotaExhaustedCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "llm_quota_exhausted_count", Help: "配额耗尽 (quota_exhausted) 次数 (区别于普通 429 rate_limit)",
	}, llmLabels)

	llmGuardInFlight = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "llm_guard_in_flight", Help: "在途请求数",
	}, []string{"module"})
	llmGuardMaxParallel = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "llm_guard_max_parallel", Help: "最大并发数 (AIMD)",
	}, []string{"module"})
	llmGuardRPMTokens = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "llm_guard_rpm_tokens", Help: "RPM 令牌剩余",
	}, []string{"module"})
	llmGuardPauseSec = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "llm_guard_pause_sec", Help: "退避剩余秒数",
	}, []string{"module"})
	llmGuardWaitSec = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "llm_guard_wait_sec", Help: "准入等待时间", Buckets: defaultBuckets(),
	}, llmLabels)
	llmCircuitTrips = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "llm_circuit_trips", Help: "熔断触发次数",
	}, llmLabels)
	llmCircuitOpenGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "llm_circuit_open", Help: "熔断状态 (0/1)",
	}, []string{"module", "blocked"})
	llmCircuitFailStreak = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "llm_circuit_fail_streak", Help: "连续失败数",
	}, []string{"module"})

	// ── Team ──
	teamRunCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "team_run", Help: "团队运行次数",
	}, teamLabels)
	teamSuccessCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "team_success", Help: "团队成功次数",
	}, teamLabels)
	teamFailCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "team_fail", Help: "团队失败次数",
	}, teamLabels)
	teamStageCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "team_stage", Help: "阶段执行次数",
	}, teamLabels)
	teamStageSuccessCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "team_stage_success", Help: "阶段成功次数",
	}, teamLabels)
	teamStageFailCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "team_stage_fail", Help: "阶段失败次数",
	}, teamLabels)
	teamStageRetryCount = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "team_stage_retry", Help: "阶段重试次数", Buckets: defaultBuckets(),
	}, teamLabels)
	teamRoundCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "team_round", Help: "对抗轮数",
	}, teamLabels)
	teamAgentRunCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "team_agent_run", Help: "Agent 触发次数",
	}, teamLabels)

	teamDurationSec = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "team_duration", Help: "团队运行耗时 (秒)", Buckets: defaultBuckets(),
	}, teamLabels)
	teamStageDurationSec = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "team_stage_duration", Help: "阶段耗时 (秒)", Buckets: defaultBuckets(),
	}, teamLabels)
	teamAgentDurationSec = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "team_agent_duration", Help: "Agent 耗时 (秒)", Buckets: defaultBuckets(),
	}, teamLabels)

	teamStagePassRate = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "team_stage_pass_rate", Help: "阶段通过率",
	}, teamLabels)
	teamEvalPassRate = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "team_eval_pass_rate", Help: "评审通过率",
	}, teamLabels)
	teamBuildPassRate = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "team_build_pass_rate", Help: "编译通过率",
	}, teamLabels)
	teamOutputAvgLen = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "team_output_avg_len", Help: "平均产出长度",
	}, teamLabels)
	teamFileCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "team_file_count", Help: "产出文件数",
	}, teamLabels)
	teamStageOutputLen = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "team_stage_output_len", Help: "阶段产出长度",
	}, teamLabels)

	// ── Dreaming ──
	dreamCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "dream_count", Help: "Dreaming 整理次数",
	}, dreamLabels)
	dreamErrorCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "dream_error", Help: "Dreaming 失败次数",
	}, dreamLabels)
	dreamTriggerSource = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "dream_trigger", Help: "触发来源",
	}, []string{"source"})
	dreamDurationSec = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "dream_duration", Help: "Dreaming 耗时 (秒)", Buckets: defaultBuckets(),
	}, dreamLabels)
	dreamSessionsInput = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "dream_sessions_input", Help: "输入会话数", Buckets: defaultBuckets(),
	}, dreamLabels)

	dreamCompressionRatio = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "dream_compression_ratio", Help: "压缩率",
	}, dreamLabels)
	dreamOutputSize = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "dream_output_size", Help: "输出大小 (字符)",
	}, dreamLabels)
	dreamSessionsPending = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "dream_sessions_pending", Help: "待处理会话数",
	}, dreamLabels)
	dreamHoursSinceLast = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "dream_hours_since_last", Help: "距上次整理小时数",
	}, dreamLabels)
	dreamGateBlockSessionsLow = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "dream_gate_sessions_low", Help: "门控: 会话不足",
	}, dreamLabels)
	dreamGateBlockTimeShort = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "dream_gate_time_short", Help: "门控: 时间不足",
	}, dreamLabels)
	dreamGateBlockDreaming = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "dream_gate_dreaming", Help: "门控: 已在执行",
	}, dreamLabels)
	dreamGateBlockLockHeld = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "dream_gate_lock_held", Help: "门控: 锁被持有",
	}, dreamLabels)
	dreamGateBlockScanThrottle = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "dream_gate_scan_throttle", Help: "门控: 扫描节流",
	}, dreamLabels)
	dreamConsolidatorFacts = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "dream_consolidator_facts", Help: "Consolidator 事实产出",
	}, dreamLabels)
	dreamConsolidatorContra = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "dream_consolidator_contradictions", Help: "矛盾检测数",
	}, dreamLabels)
	dreamConsolidatorPatterns = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "dream_consolidator_patterns", Help: "模式发现数",
	}, dreamLabels)

	// ── Memory ──
	memEntryCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "mem_entry_count", Help: "记忆条目数",
	}, memLabels)
	memAvgAccessCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "mem_avg_access_count", Help: "平均访问次数",
	}, memLabels)
	memPruneCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "mem_prune_count", Help: "记忆修剪次数",
	}, memLabels)
	memRetrievalCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "mem_retrieval_count", Help: "记忆检索次数",
	}, memLabels)
	memRetrievalCountL1 = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "mem_retrieval_count_l1", Help: "L1 情景记忆命中条数",
	}, memLabels)
	memRetrievalCountL2 = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "mem_retrieval_count_l2", Help: "L2 结构化事实命中条数",
	}, memLabels)
	memInjectionChars = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "mem_injection_chars", Help: "单次检索注入 system prompt 的字符数",
	}, memLabels)

	factTotalCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "fact_total_count", Help: "事实总数 (L2)",
	}, memLabels)
	factActiveCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "fact_active_count", Help: "活跃事实数",
	}, memLabels)
	factArchivedCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "fact_archived_count", Help: "归档事实数",
	}, memLabels)
	factEvergreenCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "fact_evergreen_count", Help: "永久豁免事实",
	}, memLabels)
	factAvgRetention = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "fact_avg_retention", Help: "平均保留率",
	}, memLabels)
	factIngestCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "fact_ingest_count", Help: "新事实摄入数",
	}, memLabels)
	factDecayArchivedCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "fact_decay_archived_count", Help: "衰减归档数",
	}, memLabels)
	factConnectionCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "fact_connection_count", Help: "事实间关联数",
	}, memLabels)
	amnesiaRiskScore = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "amnesia_risk_score", Help: "失忆风险评分 (0-100)",
	}, memLabels)
	precompactFactsSaved = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "precompact_facts_saved", Help: "PreCompact 抢救事实数",
	}, memLabels)

	// ── Evolution ──
	evoExperienceCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "evo_experience_count", Help: "经验库条目数",
	}, evoLabels)
	evoTrajectoryCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "evo_trajectory_count", Help: "轨迹总数",
	}, evoLabels)
	evoSuccessRate = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "evo_success_rate", Help: "成功轨迹率",
	}, evoLabels)
	evoUtilizationRate = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "evo_utilization_rate", Help: "经验使用率",
	}, evoLabels)
	evoAvgQuality = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "evo_avg_quality", Help: "平均质量分",
	}, evoLabels)
	evoQualityMin = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "evo_quality_min", Help: "最低质量分",
	}, evoLabels)
	evoQualityMax = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "evo_quality_max", Help: "最高质量分",
	}, evoLabels)
	evoDistillCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "evo_distill_count", Help: "经验提炼次数",
	}, evoLabels)
	evoPruneCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "evo_prune_count", Help: "经验剪枝数",
	}, evoLabels)
	evoFailTrajectory = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "evo_fail_trajectory_pct", Help: "失败轨迹占比",
	}, evoLabels)

	// ── Evolution: 13.8.2 六新指标 ──
	evoLearnLLMTokens = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "learn_llm_tokens", Help: "学习路径 LLM token 消耗",
	}, evoLabels)
	evoLearningCostRatio = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "learning_cost_ratio", Help: "学习成本占比 (学习token÷总token, 闸≤0.10)",
	}, evoLabels)
	evoRewardDistKS = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "reward_dist_ks", Help: "奖励分布漂移 KS 统计量 (>0.3 告警)",
	}, evoLabels)
	evoCanaryWinRate = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "canary_win_rate", Help: "灰度实验 uplift>0 占比 (周<0.4 告警)",
	}, evoLabels)
	evoPromoteSurvival30d = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "promote_survival_30d", Help: "晋升30天生存率 (<0.7 告警)",
	}, evoLabels)
	evoRollbackCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "evo_rollback_count", Help: "回滚触发数",
	}, evoLabels)

	// ── Task ──
	taskCreatedCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "task_created", Help: "任务创建数",
	}, taskLabels)
	taskCompletedCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "task_completed", Help: "任务完成数",
	}, taskLabels)
	taskFailedCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "task_failed", Help: "任务失败数",
	}, taskLabels)
	taskCompletionRate = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "task_completion_rate", Help: "任务完成率",
	}, taskLabels)

	// ── Swarm Intel ──
	swarmLabels := []string{"run_type"} // predict / simulate
	swarmRunCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "swarm_runs", Help: "群体智能预测/模拟次数",
	}, swarmLabels)
	swarmSuccessCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "swarm_success", Help: "群体智能成功次数",
	}, swarmLabels)
	swarmConsensus = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "swarm_consensus", Help: "共识度 (0-1)",
	}, swarmLabels)
	swarmBrierScore = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "swarm_brier", Help: "Brier 校准分数",
	}, swarmLabels)
	swarmDiversity = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "swarm_diversity", Help: "多样性分数 (0-1)",
	}, swarmLabels)
	swarmLatencyMs = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "swarm_latency_ms", Help: "延迟分布 (ms)", Buckets: []float64{100, 500, 1000, 2000, 5000, 10000, 30000, 60000},
	}, swarmLabels)
	swarmDebateSkipRate = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "swarm_debate_skip_rate", Help: "辩论跳过率",
	}, swarmLabels)
	swarmLLMCalls = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "swarm_llm_calls", Help: "单次 LLM 调用数",
	}, swarmLabels)

	// ── Cron ──
	cronLabels := []string{"job_name", "job_type"}
	cronRunCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "cron_run_count", Help: "Cron 触发次数",
	}, cronLabels)
	cronSuccessCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "cron_success_count", Help: "Cron 成功次数",
	}, cronLabels)
	cronFailCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "cron_fail_count", Help: "Cron 失败次数",
	}, cronLabels)
	cronDurationSec = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "cron_duration_bucket", Help: "Cron 耗时分布 (秒)", Buckets: defaultBuckets(),
	}, cronLabels)
	cronEnabledGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "cron_enabled", Help: "启用的定时任务数",
	}, []string{})

	// ── Sandbox ──
	sandboxRunLabels := []string{"runtime", "purpose", "status", "failure_kind", "exit_code"}
	sandboxActiveLabels := []string{"runtime", "purpose"}
	sandboxProbeLabels := []string{"runtime", "status"}
	sandboxRunCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "sandbox_run_count", Help: "沙盒运行次数",
	}, sandboxRunLabels)
	sandboxActiveCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "sandbox_active_count", Help: "当前活跃沙盒数",
	}, sandboxActiveLabels)
	sandboxDurationMs = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "sandbox_duration_ms", Help: "沙盒运行耗时 (毫秒)", Buckets: defaultMillisecondBuckets(),
	}, sandboxRunLabels)
	sandboxSetupMs = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "sandbox_setup_ms", Help: "沙盒启动耗时 (毫秒)", Buckets: defaultMillisecondBuckets(),
	}, sandboxRunLabels)
	sandboxRunnerSelected = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "sandbox_runner_selected", Help: "runtime 可用/选中事件",
	}, sandboxProbeLabels)
	sandboxProbeLatencyMs = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "claude_go", Name: "sandbox_probe_latency_ms", Help: "runtime 探测耗时 (毫秒)", Buckets: defaultMillisecondBuckets(),
	}, sandboxProbeLabels)
	sandboxMemoryLimitBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "sandbox_memory_limit_bytes", Help: "沙盒内存限制 (bytes)",
	}, sandboxRunLabels)
	sandboxOutputLimitBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "sandbox_output_limit_bytes", Help: "沙盒输出限制 (bytes)",
	}, sandboxRunLabels)
	sandboxExitCode = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "sandbox_exit_code", Help: "沙盒退出码",
	}, sandboxRunLabels)
	sandboxOOMCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "sandbox_oom_count", Help: "沙盒 OOM 次数",
	}, sandboxRunLabels)
	sandboxTimeoutCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "sandbox_timeout_count", Help: "沙盒超时次数",
	}, sandboxRunLabels)
	sandboxOutputLimitCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "sandbox_output_limit_count", Help: "沙盒输出超限次数",
	}, sandboxRunLabels)
	sandboxPidsLimitCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "sandbox_pids_limit_count", Help: "沙盒 pids 超限次数",
	}, sandboxRunLabels)
	sandboxRuntimeUnavailableCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "sandbox_runtime_unavailable_count", Help: "沙盒 runtime 不可用次数",
	}, sandboxRunLabels)
	sandboxCleanupFailedCount = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "claude_go", Name: "sandbox_cleanup_failed_count", Help: "沙盒清理失败次数",
	}, sandboxRunLabels)

	// ── Build Info ──
	buildInfo = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "claude_go", Name: "build_info", Help: "Build 信息",
	})

	// 注册所有指标到自定义 registry
	for _, c := range []prometheus.Collector{
		llmCallCount, llmSuccessCount, llmErrorCount, llmRetryCount,
		llmRateLimitCount, llmOverloadCount, llmTimeoutCount, llmRefusalCount, llmPromptTooLong,
		llmInputTokens, llmOutputTokens, llmCacheReadTokens, llmCacheCreateTokens, llmTotalTokens,
		llmPromptComponentChars, llmPromptComponentTokens, llmPromptSurfaceTokens,
		llmThinkingChars, llmTextChars, llmThinkingTokensEst, llmThinkingRatio, llmThinkingDurationMs,
		llmPureThinkingTrunc, llmQuotaExhaustedCount,
		llmGuardInFlight, llmGuardMaxParallel, llmGuardRPMTokens, llmGuardPauseSec, llmGuardWaitSec,
		llmCircuitTrips, llmCircuitOpenGauge, llmCircuitFailStreak,
		teamRunCount, teamSuccessCount, teamFailCount, teamStageCount,
		teamStageSuccessCount, teamStageFailCount, teamStageRetryCount, teamRoundCount, teamAgentRunCount,
		teamDurationSec, teamStageDurationSec, teamAgentDurationSec,
		teamStagePassRate, teamEvalPassRate, teamBuildPassRate, teamOutputAvgLen, teamFileCount, teamStageOutputLen,
		dreamCount, dreamErrorCount, dreamTriggerSource, dreamDurationSec, dreamSessionsInput,
		dreamCompressionRatio, dreamOutputSize, dreamSessionsPending, dreamHoursSinceLast,
		dreamGateBlockSessionsLow, dreamGateBlockTimeShort, dreamGateBlockDreaming,
		dreamGateBlockLockHeld, dreamGateBlockScanThrottle,
		dreamConsolidatorFacts, dreamConsolidatorContra, dreamConsolidatorPatterns,
		memEntryCount, memAvgAccessCount, memPruneCount, memRetrievalCount,
		memRetrievalCountL1, memRetrievalCountL2, memInjectionChars,
		factTotalCount, factActiveCount, factArchivedCount, factEvergreenCount,
		factAvgRetention, factIngestCount, factDecayArchivedCount, factConnectionCount,
		amnesiaRiskScore, precompactFactsSaved,
		evoExperienceCount, evoTrajectoryCount, evoSuccessRate, evoUtilizationRate,
		evoAvgQuality, evoQualityMin, evoQualityMax, evoDistillCount, evoPruneCount, evoFailTrajectory,
		evoLearnLLMTokens, evoLearningCostRatio, evoRewardDistKS, evoCanaryWinRate,
		evoPromoteSurvival30d, evoRollbackCount,
		taskCreatedCount, taskCompletedCount, taskFailedCount, taskCompletionRate,
		swarmRunCount, swarmSuccessCount, swarmConsensus, swarmBrierScore,
		swarmDiversity, swarmLatencyMs, swarmDebateSkipRate, swarmLLMCalls,
		cronRunCount, cronSuccessCount, cronFailCount, cronDurationSec, cronEnabledGauge,
		sandboxRunCount, sandboxActiveCount, sandboxDurationMs, sandboxSetupMs,
		sandboxRunnerSelected, sandboxProbeLatencyMs, sandboxMemoryLimitBytes,
		sandboxOutputLimitBytes, sandboxExitCode, sandboxOOMCount, sandboxTimeoutCount,
		sandboxOutputLimitCount, sandboxPidsLimitCount, sandboxRuntimeUnavailableCount,
		sandboxCleanupFailedCount,
		buildInfo,
	} {
		promReg.MustRegister(c)
	}
}

// PrometheusRegistry 返回原生 Prometheus Registry。
func PrometheusRegistry() *prometheus.Registry {
	promOnce.Do(initPrometheusMetrics)
	return promReg
}

// PrometheusHandler 返回标准 Prometheus HTTP handler。
func PrometheusHandler() http.Handler {
	promOnce.Do(initPrometheusMetrics)
	return promhttp.HandlerFor(promReg, promhttp.HandlerOpts{
		ErrorHandling: promhttp.ContinueOnError,
	})
}

// ─── recordPromMetric 将 (module, name, value, labels) 路由到对应 Prometheus 指标 ───
// 这是 Collector.RecordAtTime/RecordRun 的桥接层, 保持向后兼容的 name 常量。

// recordPromMetric 把 (module, name, value, labels) 路由到对应的 Prometheus 指标。
//
// 是 Collector.RecordAtTime/RecordRun 的桥接层: 调用方用的是字符串 name 常量, 这里
// 按 (module, name) 分发到具体指标。缺失的 label 一律补空串 —— Prometheus 对 label
// 数量不匹配会 panic, 补空比让一次埋点炸掉整个进程划算。
func recordPromMetric(module, name string, value float64, labels map[string]string) {
	promOnce.Do(initPrometheusMetrics)

	// 填充缺失的 label 为空字符串, 避免 cardinality panic
	fillLabels := func(need []string, extra map[string]string) prometheus.Labels {
		pl := prometheus.Labels{}
		for _, k := range need {
			pl[k] = ""
			if extra != nil {
				if v, ok := extra[k]; ok {
					pl[k] = v
				}
			}
		}
		return pl
	}

	llmNeed := []string{"model", "model_alias", "status", "source", "purpose", "workflow", "role", "stop_reason", "error_kind", "http_status", "stream", "owner", "app"}
	llmComponentNeed := append([]string{}, llmNeed...)
	llmComponentNeed = append(llmComponentNeed, "component")
	teamNeed := []string{"team", "stage", "role", "workflow"}
	dreamNeed := []string{"trigger_source", "consolidator_result"}
	memNeed := []string{"memory_type"}
	evoNeed := []string{"evolution_stage"}
	taskNeed := []string{"task_type"}
	sandboxRunNeed := []string{"runtime", "purpose", "status", "failure_kind", "exit_code"}
	sandboxActiveNeed := []string{"runtime", "purpose"}
	sandboxProbeNeed := []string{"runtime", "status"}

	switch name {
	// LLM counters
	case MLLMCallCount:
		llmCallCount.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMSuccessCount:
		llmSuccessCount.With(fillLabels(llmNeed, labels)).Add(value)
	case MLLMErrorCount:
		llmErrorCount.With(fillLabels(llmNeed, labels)).Add(value)
	case MLLMRetryCount:
		llmRetryCount.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMRateLimitCount:
		llmRateLimitCount.With(fillLabels(llmNeed, labels)).Add(value)
	case MLLMOverloadCount:
		llmOverloadCount.With(fillLabels(llmNeed, labels)).Add(value)
	case MLLMTimeoutCount:
		llmTimeoutCount.With(fillLabels(llmNeed, labels)).Add(value)
	case MLLMRefusalCount:
		llmRefusalCount.With(fillLabels(llmNeed, labels)).Add(value)
	case MLLMPromptTooLong:
		llmPromptTooLong.With(fillLabels(llmNeed, labels)).Add(value)
	case MLLMCircuitTrips:
		llmCircuitTrips.With(fillLabels(llmNeed, labels)).Add(value)

	// LLM histograms
	case MLLMDurationSec:
		llmDurationSec.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMTTFTMs:
		llmTTFTMs.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMInputTokens:
		llmInputTokens.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMOutputTokens:
		llmOutputTokens.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMCacheReadTokens:
		llmCacheReadTokens.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMCacheCreateTokens:
		llmCacheCreateTokens.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMTotalTokens:
		llmTotalTokens.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMPromptComponentChars:
		llmPromptComponentChars.With(fillLabels(llmComponentNeed, labels)).Observe(value)
	case MLLMPromptComponentTokens:
		llmPromptComponentTokens.With(fillLabels(llmComponentNeed, labels)).Observe(value)
	case MLLMPromptSurfaceTokens:
		llmPromptSurfaceTokens.With(fillLabels(llmComponentNeed, labels)).Observe(value)
	case MLLMThinkingChars:
		llmThinkingChars.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMTextChars:
		llmTextChars.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMThinkingTokensEst:
		llmThinkingTokensEst.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMThinkingRatio:
		llmThinkingRatio.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMThinkingDurationMs:
		llmThinkingDurationMs.With(fillLabels(llmNeed, labels)).Observe(value)
	case MLLMPureThinkingTrunc:
		llmPureThinkingTrunc.With(fillLabels(llmNeed, labels)).Add(value)
	case MLLMQuotaExhaustedCount:
		llmQuotaExhaustedCount.With(fillLabels(llmNeed, labels)).Add(value)
	case MLLMGuardWaitSec:
		llmGuardWaitSec.With(fillLabels(llmNeed, labels)).Observe(value)

	// LLM gauges
	case MLLMGuardInFlight:
		llmGuardInFlight.With(prometheus.Labels{"module": module}).Set(value)
	case MLLMGuardMaxParallel:
		llmGuardMaxParallel.With(prometheus.Labels{"module": module}).Set(value)
	case MLLMGuardRPMTokens:
		llmGuardRPMTokens.With(prometheus.Labels{"module": module}).Set(value)
	case MLLMGuardPauseSec:
		llmGuardPauseSec.With(prometheus.Labels{"module": module}).Set(value)
	case MLLMCircuitOpenGauge:
		llmCircuitOpenGauge.With(prometheus.Labels{"module": module, "blocked": ""}).Set(value)
	case MLLMCircuitFailStreak:
		llmCircuitFailStreak.With(prometheus.Labels{"module": module}).Set(value)

	// Team counters
	case MTeamRunCount:
		teamRunCount.With(fillLabels(teamNeed, labels)).Add(value)
	case MTeamSuccessCount:
		teamSuccessCount.With(fillLabels(teamNeed, labels)).Add(value)
	case MTeamFailCount:
		teamFailCount.With(fillLabels(teamNeed, labels)).Add(value)
	case MTeamStageCount:
		teamStageCount.With(fillLabels(teamNeed, labels)).Add(value)
	case MTeamStageSuccessCount:
		teamStageSuccessCount.With(fillLabels(teamNeed, labels)).Add(value)
	case MTeamStageFailCount:
		teamStageFailCount.With(fillLabels(teamNeed, labels)).Add(value)
	case MTeamStageRetryCount:
		teamStageRetryCount.With(fillLabels(teamNeed, labels)).Observe(value)
	case MTeamRoundCount:
		teamRoundCount.With(fillLabels(teamNeed, labels)).Set(value)
	case MTeamAgentRunCount:
		teamAgentRunCount.With(fillLabels(teamNeed, labels)).Add(value)

	// Team histograms
	case MTeamDurationSec:
		teamDurationSec.With(fillLabels(teamNeed, labels)).Observe(value)
	case MTeamStageDurationSec:
		teamStageDurationSec.With(fillLabels(teamNeed, labels)).Observe(value)
	case MTeamAgentDurationSec:
		teamAgentDurationSec.With(fillLabels(teamNeed, labels)).Observe(value)

	// Team gauges
	case MTeamStagePassRate:
		teamStagePassRate.With(fillLabels(teamNeed, labels)).Set(value)
	case MTeamEvalPassRate:
		teamEvalPassRate.With(fillLabels(teamNeed, labels)).Set(value)
	case MTeamBuildPassRate:
		teamBuildPassRate.With(fillLabels(teamNeed, labels)).Set(value)
	case MTeamOutputAvgLen:
		teamOutputAvgLen.With(fillLabels(teamNeed, labels)).Set(value)
	case MTeamFileCount:
		teamFileCount.With(fillLabels(teamNeed, labels)).Set(value)
	case MTeamStageOutputLen:
		teamStageOutputLen.With(fillLabels(teamNeed, labels)).Set(value)

	// Dreaming counters
	case MDreamCount:
		dreamCount.With(fillLabels(dreamNeed, labels)).Add(value)
	case MDreamErrorCount:
		dreamErrorCount.With(fillLabels(dreamNeed, labels)).Add(value)
	case MDreamTriggerSource:
		src := ""
		if labels != nil {
			src = labels["source"]
		}
		if src != "" {
			dreamTriggerSource.With(prometheus.Labels{"source": src}).Add(value)
		} else {
			dreamTriggerSource.With(prometheus.Labels{"source": ""}).Add(value)
		}

	// Dreaming histograms
	case MDreamDurationSec:
		dreamDurationSec.With(fillLabels(dreamNeed, labels)).Observe(value)
	case MDreamSessionsInput:
		dreamSessionsInput.With(fillLabels(dreamNeed, labels)).Observe(value)

	// Dreaming gauges
	case MDreamCompressionRatio:
		dreamCompressionRatio.With(fillLabels(dreamNeed, labels)).Set(value)
	case MDreamOutputSize:
		dreamOutputSize.With(fillLabels(dreamNeed, labels)).Set(value)
	case MDreamSessionsPending:
		dreamSessionsPending.With(fillLabels(dreamNeed, labels)).Set(value)
	case MDreamHoursSinceLast:
		dreamHoursSinceLast.With(fillLabels(dreamNeed, labels)).Set(value)
	case MDreamGateBlockSessionsLow:
		dreamGateBlockSessionsLow.With(fillLabels(dreamNeed, labels)).Add(value)
	case MDreamGateBlockTimeShort:
		dreamGateBlockTimeShort.With(fillLabels(dreamNeed, labels)).Add(value)
	case MDreamGateBlockDreaming:
		dreamGateBlockDreaming.With(fillLabels(dreamNeed, labels)).Add(value)
	case MDreamGateBlockLockHeld:
		dreamGateBlockLockHeld.With(fillLabels(dreamNeed, labels)).Add(value)
	case MDreamGateBlockScanThrottle:
		dreamGateBlockScanThrottle.With(fillLabels(dreamNeed, labels)).Add(value)
	case MDreamConsolidatorFacts:
		dreamConsolidatorFacts.With(fillLabels(dreamNeed, labels)).Set(value)
	case MDreamConsolidatorContra:
		dreamConsolidatorContra.With(fillLabels(dreamNeed, labels)).Set(value)
	case MDreamConsolidatorPatterns:
		dreamConsolidatorPatterns.With(fillLabels(dreamNeed, labels)).Set(value)

	// Memory gauges
	case MMemEntryCount:
		memEntryCount.With(fillLabels(memNeed, labels)).Set(value)
	case MMemAvgAccessCount:
		memAvgAccessCount.With(fillLabels(memNeed, labels)).Set(value)
	case MFactTotalCount:
		factTotalCount.With(fillLabels(memNeed, labels)).Set(value)
	case MFactActiveCount:
		factActiveCount.With(fillLabels(memNeed, labels)).Set(value)
	case MFactArchivedCount:
		factArchivedCount.With(fillLabels(memNeed, labels)).Set(value)
	case MFactEvergreenCount:
		factEvergreenCount.With(fillLabels(memNeed, labels)).Set(value)
	case MFactAvgRetention:
		factAvgRetention.With(fillLabels(memNeed, labels)).Set(value)
	case MFactConnectionCount:
		factConnectionCount.With(fillLabels(memNeed, labels)).Set(value)
	case MAmnesiaRiskScore:
		amnesiaRiskScore.With(fillLabels(memNeed, labels)).Set(value)
	case MMemInjectionChars:
		memInjectionChars.With(fillLabels(memNeed, labels)).Set(value)

	// Memory counters
	case MMemPruneCount:
		memPruneCount.With(fillLabels(memNeed, labels)).Add(value)
	case MMemRetrievalCount:
		memRetrievalCount.With(fillLabels(memNeed, labels)).Add(value)
	case MMemRetrievalCountL1:
		memRetrievalCountL1.With(fillLabels(memNeed, labels)).Add(value)
	case MMemRetrievalCountL2:
		memRetrievalCountL2.With(fillLabels(memNeed, labels)).Add(value)
	case MFactIngestCount:
		factIngestCount.With(fillLabels(memNeed, labels)).Add(value)
	case MFactDecayArchivedCount:
		factDecayArchivedCount.With(fillLabels(memNeed, labels)).Add(value)
	case MPrecompactFactsSaved:
		precompactFactsSaved.With(fillLabels(memNeed, labels)).Add(value)

	// Evolution gauges
	case MEvoExperienceCount:
		evoExperienceCount.With(fillLabels(evoNeed, labels)).Set(value)
	case MEvoTrajectoryCount:
		evoTrajectoryCount.With(fillLabels(evoNeed, labels)).Set(value)
	case MEvoSuccessRate:
		evoSuccessRate.With(fillLabels(evoNeed, labels)).Set(value)
	case MEvoUtilizationRate:
		evoUtilizationRate.With(fillLabels(evoNeed, labels)).Set(value)
	case MEvoAvgQuality:
		evoAvgQuality.With(fillLabels(evoNeed, labels)).Set(value)
	case MEvoQualityMin:
		evoQualityMin.With(fillLabels(evoNeed, labels)).Set(value)
	case MEvoQualityMax:
		evoQualityMax.With(fillLabels(evoNeed, labels)).Set(value)
	case MEvoFailTrajectory:
		evoFailTrajectory.With(fillLabels(evoNeed, labels)).Set(value)

	// Evolution counters
	case MEvoDistillCount:
		evoDistillCount.With(fillLabels(evoNeed, labels)).Add(value)
	case MEvoPruneCount:
		evoPruneCount.With(fillLabels(evoNeed, labels)).Add(value)

	// Evolution: 13.8.2 六新指标
	case MEvoLearnLLMTokens:
		evoLearnLLMTokens.With(fillLabels(evoNeed, labels)).Add(value)
	case MEvoRollbackCount:
		evoRollbackCount.With(fillLabels(evoNeed, labels)).Add(value)
	case MEvoLearningCostRatio:
		evoLearningCostRatio.With(fillLabels(evoNeed, labels)).Set(value)
	case MEvoRewardDistKS:
		evoRewardDistKS.With(fillLabels(evoNeed, labels)).Set(value)
	case MEvoCanaryWinRate:
		evoCanaryWinRate.With(fillLabels(evoNeed, labels)).Set(value)
	case MEvoPromoteSurvival30d:
		evoPromoteSurvival30d.With(fillLabels(evoNeed, labels)).Set(value)

	// Task counters
	case MTaskCreatedCount:
		taskCreatedCount.With(fillLabels(taskNeed, labels)).Add(value)
	case MTaskCompletedCount:
		taskCompletedCount.With(fillLabels(taskNeed, labels)).Add(value)
	case MTaskFailedCount:
		taskFailedCount.With(fillLabels(taskNeed, labels)).Add(value)

	// Task gauges
	case MTaskCompletionRate:
		taskCompletionRate.With(fillLabels(taskNeed, labels)).Set(value)

	// Swarm Intel counters
	case MSwarmRunCount:
		swarmRunCount.With(prometheus.Labels{"run_type": labelsOrEmpty(labels, "run_type")}).Add(value)
	case MSwarmSuccessCount:
		swarmSuccessCount.With(prometheus.Labels{"run_type": labelsOrEmpty(labels, "run_type")}).Add(value)

	// Swarm Intel gauges
	case MSwarmConsensus:
		swarmConsensus.With(prometheus.Labels{"run_type": labelsOrEmpty(labels, "run_type")}).Set(value)
	case MSwarmBrierScore:
		swarmBrierScore.With(prometheus.Labels{"run_type": labelsOrEmpty(labels, "run_type")}).Set(value)
	case MSwarmDiversity:
		swarmDiversity.With(prometheus.Labels{"run_type": labelsOrEmpty(labels, "run_type")}).Set(value)
	case MSwarmLatencyMs:
		swarmLatencyMs.With(prometheus.Labels{"run_type": labelsOrEmpty(labels, "run_type")}).Observe(value)
	case MSwarmDebateSkipRate:
		swarmDebateSkipRate.With(prometheus.Labels{"run_type": labelsOrEmpty(labels, "run_type")}).Set(value)
	case MSwarmLLMCalls:
		swarmLLMCalls.With(prometheus.Labels{"run_type": labelsOrEmpty(labels, "run_type")}).Set(value)

	// Cron counters
	case MCronRunCount:
		cronRunCount.With(prometheus.Labels{"job_name": labelsOrEmpty(labels, "job_name"), "job_type": labelsOrEmpty(labels, "job_type")}).Add(value)
	case MCronSuccessCount:
		cronSuccessCount.With(prometheus.Labels{"job_name": labelsOrEmpty(labels, "job_name"), "job_type": labelsOrEmpty(labels, "job_type")}).Add(value)
	case MCronFailCount:
		cronFailCount.With(prometheus.Labels{"job_name": labelsOrEmpty(labels, "job_name"), "job_type": labelsOrEmpty(labels, "job_type")}).Add(value)
	case MCronDurationSec:
		cronDurationSec.With(prometheus.Labels{"job_name": labelsOrEmpty(labels, "job_name"), "job_type": labelsOrEmpty(labels, "job_type")}).Observe(value)

	// Sandbox counters
	case MSandboxRunCount:
		sandboxRunCount.With(fillLabels(sandboxRunNeed, labels)).Add(value)
	case MSandboxRunnerSelected:
		sandboxRunnerSelected.With(fillLabels(sandboxProbeNeed, labels)).Add(value)
	case MSandboxOOMCount:
		sandboxOOMCount.With(fillLabels(sandboxRunNeed, labels)).Add(value)
	case MSandboxTimeoutCount:
		sandboxTimeoutCount.With(fillLabels(sandboxRunNeed, labels)).Add(value)
	case MSandboxOutputLimitCount:
		sandboxOutputLimitCount.With(fillLabels(sandboxRunNeed, labels)).Add(value)
	case MSandboxPidsLimitCount:
		sandboxPidsLimitCount.With(fillLabels(sandboxRunNeed, labels)).Add(value)
	case MSandboxRuntimeUnavailableCount:
		sandboxRuntimeUnavailableCount.With(fillLabels(sandboxRunNeed, labels)).Add(value)
	case MSandboxCleanupFailedCount:
		sandboxCleanupFailedCount.With(fillLabels(sandboxRunNeed, labels)).Add(value)

	// Sandbox histograms
	case MSandboxDurationMs:
		sandboxDurationMs.With(fillLabels(sandboxRunNeed, labels)).Observe(value)
	case MSandboxSetupMs:
		sandboxSetupMs.With(fillLabels(sandboxRunNeed, labels)).Observe(value)
	case MSandboxProbeLatencyMs:
		sandboxProbeLatencyMs.With(fillLabels(sandboxProbeNeed, labels)).Observe(value)

	// Sandbox gauges
	case MSandboxActiveCount:
		sandboxActiveCount.With(fillLabels(sandboxActiveNeed, labels)).Set(value)
	case MSandboxMemoryLimitBytes:
		sandboxMemoryLimitBytes.With(fillLabels(sandboxRunNeed, labels)).Set(value)
	case MSandboxOutputLimitBytes:
		sandboxOutputLimitBytes.With(fillLabels(sandboxRunNeed, labels)).Set(value)
	case MSandboxExitCode:
		sandboxExitCode.With(fillLabels(sandboxRunNeed, labels)).Set(value)
	}
}

// labelsOrEmpty 从 labels 取指定 key 的值, 不存在时返回空字符串。
func labelsOrEmpty(labels map[string]string, key string) string {
	if labels == nil {
		return ""
	}
	return labels[key]
}

// RecordPromMetric 将 (module, name, value, labels) 路由到对应 Prometheus 指标。
// 供外部调用 (如 dashboard 从 JSON 数据源导出 Swarm/Cron 指标)。
func RecordPromMetric(module, name string, value float64, labels map[string]string) {
	recordPromMetric(module, name, value, labels)
}

// RestorePromFromJSONL 从 JSONL 历史文件回放事件到 Prometheus,
// 使服务重启后 counter/histogram 保留历史累计值。
// 仅回放最近 N 条事件 (默认 10000), 避免启动过慢。
func RestorePromFromJSONL(stateDir string, maxEvents int) error {
	if maxEvents <= 0 {
		maxEvents = 10000
	}

	dir := filepath.Join(stateDir, "metrics")
	entries, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return fmt.Errorf("扫描 %s 失败: %w", dir, err)
	}

	total := 0
	for _, path := range entries {
		n, err := replayJSONL(path, maxEvents)
		if err != nil {
			log.Printf("[metrics] 回放 %s 失败: %v", path, err)
			continue
		}
		log.Printf("[metrics] 已从 %s 回放 %d 条事件到 Prometheus", filepath.Base(path), n)
		total += n
	}

	if total > 0 {
		log.Printf("[metrics] 共回放 %d 条历史事件", total)
	}
	return nil
}

// replayJSONL 回放一个 JSONL 指标文件到 Prometheus, 返回成功条数。
//
// 只保留**最后** maxEvents 行 (扫描时滚动裁剪, 内存上限 maxEvents+100 行), 因为回放
// 全量历史既慢又会让直方图被早已过期的数据主导。逐条包 recover: 旧格式的 label 与
// 当前指标定义不匹配时 Prometheus 会 panic, 一条不兼容不该让整个回放失败。
func replayJSONL(path string, maxEvents int) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	type jsonlEvent struct {
		Timestamp string            `json:"ts"`
		Module    string            `json:"module"`
		Name      string            `json:"name"`
		Value     float64           `json:"value"`
		Labels    map[string]string `json:"labels"`
	}

	// 用固定大小环形缓冲只保留最后 maxEvents 行, 避免持有历史全部行。
	ring := make([]string, maxEvents)
	seen := 0
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 1<<20), 1<<20) // 1MB buffer for long JSONL lines
	for scanner.Scan() {
		ring[seen%maxEvents] = scanner.Text()
		seen++
	}
	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("读取 %s: %w", path, err)
	}
	lineCount := seen
	if lineCount > maxEvents {
		lineCount = maxEvents
	}
	lines := make([]string, 0, lineCount)
	start := 0
	if seen > maxEvents {
		start = seen % maxEvents
	}
	for i := 0; i < lineCount; i++ {
		lines = append(lines, ring[(start+i)%maxEvents])
	}

	restored := 0
	skipped := 0
	for _, line := range lines {
		if line == "" {
			continue
		}
		var evt jsonlEvent
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			continue
		}
		// 回放可能因旧 JSONL 标签格式不匹配而 panic, 跳过即可。
		ok := func() bool {
			defer func() {
				if r := recover(); r != nil {
					skipped++
				}
			}()
			recordPromMetric(evt.Module, evt.Name, evt.Value, evt.Labels)
			return true
		}()
		if ok {
			restored++
		}
	}

	if skipped > 0 {
		log.Printf("[metrics] 回放 %s: 跳过 %d 条不兼容的事件", filepath.Base(path), skipped)
	}

	return restored, nil
}
