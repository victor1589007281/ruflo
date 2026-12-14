// recall.go 把 RetrieveFor 的"BM25 一步直出"改造成借鉴 TencentDB Agent Memory 的
// 两段式召回：BM25 粗筛候选 → Jev（决策模型）精判"该召回哪几条" → 命中才注入正文。
//
// 借鉴来源（docforge 第 19 章 + TencentDB 2026-10 实践）：
// TencentDB 把"选不选、选哪条"抽象成决策接口，候选只给 ID+说明，Jev 结构化判断命中后
// 才加载内容——实测冗余注入 token 降 40%、SWE-bench Pro 难题通过率 30%→40%。
// claude-go 的 RetrieveFor 现状是 BM25 × roleBoost × qualityWeight × successBoost ×
// upliftBoost × lifecycleBoost 五系数相乘的未校准启发式（见 RetrieveFor 内），与
// TencentDB 改造前的形态同构，因此这一改造是对口的。
//
// 关键工程纪律：
//  1. 双跑默认：未显式启用前，Jev 只判不动——返回的仍是 BM25 topK，Jev 的判断只进
//     agentDB 流水用于离线对照（攒数据 → ConformalCalibrator 标定 → 再启用）。
//  2. fail-open：决策模型超时/503/解析失败，一律回退 BM25 topK，主路径零影响。
//  3. 候选项只喂 "ID + Symptom + Tags"（最短最有判别力的描述），不喂完整 Content——
//     这是"快路径管时机、慢路径管内容"的省 token 关键。
//
// 配置（env，与 statestore 的 CLAUDE_GO_* 约定一致）：
//
//	CLAUDE_GO_DECISION_URL     Ollaya 端点，默认 http://127.0.0.1:11435
//	CLAUDE_GO_DECISION_RECALL  "1" 启用 Jev 精判生效；其它值 = 双跑（只判不动）
//	CLAUDE_GO_AGENTDB_URL      agentDB serve 地址（复用既有 env），空则不写流水
package agent

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/decision"
)

// recallCandidateCap 是 BM25 粗筛后交给 Jev 精判的候选上限。
// 经验库上限 200 条；粗筛到 ~8 个候选远在决策模型 255 选项上限内，
// 也给 Jev 留出了"从略多于 topK 的集合里挑"的判断空间。
const recallCandidateCap = 8

// 决策模型在本机是 CPU 推理（snap:2b），单发 1.5–2.1s，2 并发 p50 ~4s。
// 旧代码用 5s 超时 + decision.Client 默认 2 次重试 → 最坏 3×5s+退避 ≈ 15.6s，
// 且双跑观察仍同步阻塞主路径。这里区分两种模式：
//   - 生效模式（Enabled）：同步等待，8s 上限、单次尝试，超时 fail-open；
//   - 双跑模式（观察）：异步执行，15s 上限、单次尝试，永不阻塞检索。
const (
	recallEnabledTimeout  = 8 * time.Second
	recallObserverTimeout = 15 * time.Second
	// recallObserverConcurrency 限制后台观察并发，避免决策模型排队反压
	// quality gate 的 jeb:4b 调用（同机 CPU）。满载时直接丢弃本次观察。
	recallObserverConcurrency = 2

	// recallObjectiveRuneBudget 是喂给 snap:2b（8192 上下文）的任务目标字符上限。
	// 候选描述还要占 ~2k，指令/格式占 ~300；留 5000 给 objective 能把
	// 2026-12-05 实测的 13158 tokens 压回 8k 以内。中文 1 字≈1 token，
	// 英文更省，按 rune 截断是保守口径。
	recallObjectiveRuneBudget = 5000

	// recallConstraintLineMaxRunes 是「还算一条约束」的行长上限。
	// 真实 objective 里常有「一行就是几万字」的 JSON/manifest 粘贴块，其中
	// 只要出现 "required"/"constraint" 就会被宽口径正则当成一条硬性约束：
	// 它既不可能塞进 45% 的约束预算，又会让 constraintLines 虚高，把
	// 「约束装不下」的跳过判据触发成假阳性（2026-12-13 实测 planning-forge
	// 的 team.json 一行 27k 字符）。超过这个长度的行按背景处理。
	recallConstraintLineMaxRunes = 400
)

// stageRecallDoneKey 标记「本阶段的经验检索已经做过」。
//
// WorkflowEngine 在 executeStage 里按紧凑的 team objective 检索并注入经验；随后
// sessionAgentRunner 会把组装后的 stage prompt 再检索一次。两条路径检索键不同
// （objective vs 整段 prompt），后者常含 5–11 万字符的历史/产物上下文，稳定撞上
// 5k 约束预算而被跳过 —— 除了把面板失败率染红，没有任何收益。executeStage 在
// 检索后打上这个标记，session 层看到就不再重复检索。
type stageRecallDoneKey struct{}

// WithStageRecallDone 标记本阶段已经完成经验检索。
func WithStageRecallDone(ctx context.Context) context.Context {
	return context.WithValue(ctx, stageRecallDoneKey{}, true)
}

// StageRecallDone 报告本阶段的经验检索是否已由上层完成。
func StageRecallDone(ctx context.Context) bool {
	done, _ := ctx.Value(stageRecallDoneKey{}).(bool)
	return done
}

// recallConfig 是 P0 召回精判的运行配置，从 env 读取。
type recallConfig struct {
	// Enabled 为 true 时 Jev 精判真正决定返回哪些经验；false 时双跑（只记录不改变行为）。
	Enabled bool
	// DecisionURL 是 Ollaya 端点。
	DecisionURL string
	// LogURL 是 agentDB serve 地址；空则不写流水。
	LogURL string
}

// recallConfigFromEnv 读取配置。禁用的判定：只有显式 "1" 才启用 Jev 生效。
func recallConfigFromEnv() recallConfig {
	return recallConfig{
		Enabled:     os.Getenv("CLAUDE_GO_DECISION_RECALL") == "1",
		DecisionURL: getenvDefault("CLAUDE_GO_DECISION_URL", decision.DefaultBaseURL),
		LogURL:      os.Getenv("CLAUDE_GO_AGENTDB_URL"),
	}
}

func getenvDefault(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// candidateDescriptor 是喂给 Jev 的候选项描述（不含完整 Content，省 token）。
type candidateDescriptor struct {
	ID      string `json:"id"`
	Symptom string `json:"symptom,omitempty"` // 现象（三段式之一，最短最有判别力）
	Role    string `json:"role,omitempty"`
	Tags    string `json:"tags,omitempty"`
}

// describeCandidate 从 Experience 提取候选描述。Symptom 为空时退用 Content 截断。
func describeCandidate(e *Experience) candidateDescriptor {
	d := candidateDescriptor{ID: e.ID, Symptom: e.Symptom, Role: e.Role, Tags: strings.Join(e.Tags, ",")}
	if d.Symptom == "" {
		s := e.Content
		if len(s) > 120 {
			s = s[:120] + "…"
		}
		d.Symptom = s
	}
	return d
}

// jevRefineRecall 用决策模型对 BM25 粗筛出的候选做精判。
//
// 返回值：
//   - picked: Jev 认为该召回的经验（按 confidence 排序截到 topK）。双跑模式下不使用它改行为。
//   - judged: 是否真正调到了决策模型（false = 回退，调用方走 BM25）。
//   - 流水记录始终尽力写入（fail-open）。
//
// 设计：这是一次 Choice 判断。候选以 "编号 → 描述" 作为选项，问题问"这个任务该召回哪几条"。
// 决策模型一次前向给出每个选项的概率，我们取概率 ≥ 阈值的候选（阈值由调用方/校准器定）。
func (ee *EvolutionEngine) jevRefineRecall(
	ctx context.Context,
	role, objective string,
	candidates []*Experience,
	topK int,
	cfg recallConfig,
) (picked []*Experience, judged bool) {
	start := time.Now()
	rec := decision.Record{
		Kind:  "recall",
		Model: decision.ModelRecall,
		Extra: map[string]any{
			"role": role, "top_k": topK,
			"n_candidates": len(candidates),
		},
	}
	logger := decision.NewLogger(cfg.LogURL)
	defer func() {
		rec.LatencyMS = time.Since(start).Milliseconds()
		// fail-open：写流水失败不阻断（见 logger 注释）。
		_ = logger.Log(ctx, rec)
	}()

	// 候选为空直接回退（不发生决策调用）。
	if len(candidates) == 0 {
		rec.FellBack = true
		rec.Extra["reason"] = "no_candidates"
		return nil, false
	}
	// 决策服务的 Choice 问题要求选项字典至少 2 项：只有 1 个候选时请求会被
	// 422 拒绝（recall_experience.choice.criteria: at least 2 items），而且单选项
	// 本来就没有"选哪条"的判断空间。直接按 BM25 回退，省掉一次必然失败的调用。
	if len(candidates) < 2 {
		rec.FellBack = true
		rec.Extra["reason"] = "too_few_candidates"
		return nil, false
	}

	// 构造 Choice 问题：每个候选一个选项，描述用 Symptom+Tags。
	options := make(map[string]string, len(candidates))
	byID := make(map[string]*Experience, len(candidates))
	for _, e := range candidates {
		d := describeCandidate(e)
		// 选项 label 用候选 ID；描述是"现象 + 角色 + 标签"。
		options[e.ID] = fmt.Sprintf("%s [role=%s tags=%s]", d.Symptom, d.Role, d.Tags)
		byID[e.ID] = e
	}
	rec.Extra["candidates"] = func() []string {
		ids := make([]string, 0, len(candidates))
		for _, e := range candidates {
			ids = append(ids, e.ID)
		}
		return ids
	}()

	// MaxRetries: -1 关闭决策客户端的默认 2 次重试。重试只会把一次超时放大成
	// 3 次串行超时（旧路径 5s×3≈15.6s），对本机 CPU 决策模型没有收益。
	timeout := recallEnabledTimeout
	if !cfg.Enabled {
		timeout = recallObserverTimeout
	}
	client := &decision.Client{BaseURL: cfg.DecisionURL, Timeout: timeout, MaxRetries: -1}
	// 预算保护：snap:2b 只有 8192 上下文，超长 objective 会直接 422（实测 13158
	// tokens）。压缩方式刻意**不调生成模型**：
	//
	// 2026-12-10 实测 LFM3-1.7B 与 MiniCPM5-2B 做"压缩成长任务描述"都不可靠 ——
	// 4.6k 字符输入下两者都丢掉了硬性约束（不得用 CDN / 单文件 HTML / 打印样式），
	// 并且凭空补日期与"数据来源"；LFM 开 thinking 时 message.content 为空，
	// 关 thinking 时在 500 token 预算内把预算烧在自我怀疑上。压缩要保真的恰恰是
	// 约束行，而这两条失败模式正好把约束丢掉，所以走确定性抽取：
	// 头部（任务）+ 全文约束行 + 尾部（验收/产物）。
	budgeted, truncated, constraintLines, keptConstraints := budgetObjective(objective, recallObjectiveRuneBudget)
	objectiveRunes := len([]rune(objective))
	rec.Extra["objective_chars"] = objectiveRunes
	rec.Extra["objective_truncated"] = truncated
	rec.Extra["objective_constraint_lines"] = constraintLines
	rec.Extra["objective_constraints_kept"] = keptConstraints
	// 约束行装不下就不要勉强判断：Jev 只看到任务与背景时挑出的经验不如 BM25 基线。
	if truncated && constraintLines > 0 && keptConstraints < constraintLines && constraintLines-keptConstraints > maxInt(2, constraintLines/5) {
		rec.FellBack = true
		rec.Extra["reason"] = "objective_constraints_over_budget"
		return nil, false
	}
	// 没有约束行可保时退回旧判据：丢掉超过 80% 直接按 BM25 回退。planning-auditor
	// 这类角色的 objective 中位数就有 ~11.5k runes，塞进 5k 预算后 Jev 只看到
	// 40% 的文本，挑出来的经验相关性反而不如 BM25 基线。面板能区分"没判"与"判错"。
	if truncated && constraintLines == 0 && objectiveRunes > 0 && float64(objectiveRunes-recallObjectiveRuneBudget)/float64(objectiveRunes) >= 0.8 {
		rec.FellBack = true
		rec.Extra["reason"] = "objective_over_budget"
		return nil, false
	}
	state := fmt.Sprintf("任务目标: %s\n角色: %s", budgeted, role)
	qs := []decision.Question{{
		ID:           "recall_experience",
		Type:         decision.TypeChoice,
		Instructions: "判断完成该任务最该参考哪条经验。只选真正与任务相关的；都不相关时选把握最低的。",
		Options:      options,
	}}

	resp, err := client.Decide(ctx, decision.ModelRecall, state, qs)
	if err != nil {
		rec.FellBack = true
		rec.Extra["reason"] = "decision_error"
		rec.Extra["error"] = err.Error()
		return nil, false
	}

	ans, ok := resp.Answers["recall_experience"]
	if !ok {
		rec.FellBack = true
		rec.Extra["reason"] = "no_answer"
		return nil, false
	}
	judged = true
	rec.Extra["jev_choice"] = ans.Choice
	rec.Extra["jev_confidence"] = ans.Confidence
	rec.Extra["jev_probabilities"] = ans.Probabilities

	// 按概率从高到低收集候选，截到 topK。Jev 返回的 probabilities 是全分布，
	// 我们据此排序而非只取单一 choice——这正是"判断层给完整分布"的价值。
	type pv struct {
		e *Experience
		p float64
	}
	var ranked []pv
	for id, p := range ans.Probabilities {
		if e, ok := byID[id]; ok {
			ranked = append(ranked, pv{e, p})
		}
	}
	// 简单插入排序（候选 ≤ recallCandidateCap，无需 sort 包）。
	for i := 1; i < len(ranked); i++ {
		for j := i; j > 0 && ranked[j].p > ranked[j-1].p; j-- {
			ranked[j], ranked[j-1] = ranked[j-1], ranked[j]
		}
	}
	for i, r := range ranked {
		if i >= topK {
			break
		}
		picked = append(picked, r.e)
	}
	if len(picked) == 0 {
		// 分布里没有可映射的候选（异常）：回退。
		rec.FellBack = true
		rec.Extra["reason"] = "empty_pick"
		return nil, false
	}
	return picked, true
}

// recallConstraintLineRe 匹配"硬性要求"行。
//
// 宁可多留：多留一行只占预算，少留一条约束会让 Jev 的判断依据失真。因此这里
// 是宽口径词表（中英混排），而不是精确的语法识别。
var recallConstraintLineRe = regexp.MustCompile(`(?i)(必须|禁止|不得|不允许|不要|务必|至少|最多|不超过|只能|仅限|要求|约束|验收|产物|交付|输出格式|格式要求|must|never|only|required|constraint|do not|don't)`)

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// budgetObjective 在 rune 预算内挑选 objective 里最有判别力的片段：
// 头部（任务本体）→ 全文约束行 → 尾部（常见验收/产物要求）。
//
// 返回值：压缩后的文本、是否发生压缩、中段约束行总数、真正保留的约束行数。
// 只统计**中段**约束行：头尾本来就会原样保留，把它们算进 kept 会让"约束是否
// 丢失"永远看不出问题。
//
// 为什么不是"截中间"：截断丢的正好是中段的约束清单，而约束是召回判断最该看
// 的部分。生成式摘要也不行（见 jevRefineRecall 里的实测），所以这里只做抽取，
// 不做改写——抽取不会引入原文没有的事实。
func budgetObjective(objective string, max int) (string, bool, int, int) {
	if max <= 0 {
		return objective, false, 0, 0
	}
	if len([]rune(objective)) <= max {
		return objective, false, 0, 0
	}
	// 预算分配：头 35% / 约束 45% / 尾 20%，另留 80 rune 给省略标记。
	headBudget := max * 35 / 100
	tailBudget := max * 20 / 100
	consBudget := max - headBudget - tailBudget - 80

	// 头尾用 rune 切片而不是整行: 真实 objective 里经常有"一行就是 1 万字"的
	// 粘贴块, 按整行取舍会让头或尾直接为空。切片后尽量对齐到换行处。
	r := []rune(objective)
	headText := string(r[:headBudget])
	if i := strings.LastIndex(headText, "\n"); i > 0 {
		headText = headText[:i]
	}
	headText = strings.TrimRight(headText, " \t\n")
	tailText := string(r[len(r)-tailBudget:])
	if i := strings.Index(tailText, "\n"); i >= 0 && i < len(tailText)-1 {
		tailText = tailText[i+1:]
	}
	tailText = strings.TrimLeft(tailText, " \t\n")

	headLen := len([]rune(headText))
	tailLen := len([]rune(tailText))
	middle := ""
	if len(r)-tailLen > headLen {
		middle = string(r[headLen : len(r)-tailLen])
	}
	middleLines := strings.Split(middle, "\n")

	var cons []string
	totalCons, keptCons, usedCons := 0, 0, 0
	if consBudget > 0 {
		for _, ln := range middleLines {
			// 一行几万字的粘贴块（JSON/manifest）不算约束行，见
			// recallConstraintLineMaxRunes：它永远放不进预算，只会虚增
			// constraintLines 并触发假跳过。
			if len([]rune(ln)) > recallConstraintLineMaxRunes {
				continue
			}
			if !recallConstraintLineRe.MatchString(ln) {
				continue
			}
			totalCons++
			n := len([]rune(ln)) + 1
			if usedCons+n <= consBudget {
				cons = append(cons, strings.TrimSpace(ln))
				usedCons += n
				keptCons++
			}
		}
	}

	var sb strings.Builder
	sb.WriteString(headText)
	if len(cons) > 0 {
		sb.WriteString("\n…[约束摘录]…\n")
		sb.WriteString(strings.Join(cons, "\n"))
	}
	if omitted := len(middleLines) - keptCons; omitted > 0 {
		fmt.Fprintf(&sb, "\n…[省略 %d 行背景]…\n", omitted)
	}
	sb.WriteString(tailText)

	out := sb.String()
	if or := []rune(out); len(or) > max {
		out = string(or[:max])
	}
	return out, true, totalCons, keptCons
}

// truncateMiddleRunes 把超长字符串截到 max 个 rune（含省略标记），保留头 60% /
// 尾 40%。返回是否真的截断。max <= 0 或字符串本就不超长时原样返回。
func truncateMiddleRunes(s string, max int) (string, bool) {
	if max <= 0 {
		return s, false
	}
	r := []rune(s)
	if len(r) <= max {
		return s, false
	}
	marker := []rune(fmt.Sprintf("\n…[truncated %d chars]…\n", len(r)-max))
	keep := max - len(marker)
	if keep < 2 {
		// 标记比预算还长（只可能出现在极小 max 的测试里）：退化为硬截断。
		return string(r[:max]), true
	}
	head := keep * 3 / 5
	tail := keep - head
	return string(r[:head]) + string(marker) + string(r[len(r)-tail:]), true
}
