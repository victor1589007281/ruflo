package dashboard

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/agent"
	"github.com/anthropic/claude-go/pkg/graph"
	"github.com/anthropic/claude-go/pkg/types"
)

// =====================================================================
// /api/workflows  -> 返回所有内置 workflow 名字列表
// /api/workflows/:name  -> 返回具体 workflow 的 DAG 结构 (stages + depends)
// =====================================================================

type workflowStageDTO struct {
	Name      string   `json:"name"`
	Role      string   `json:"role"`
	Prompt    string   `json:"prompt,omitempty"` // 供编辑预填 (列表里多数为空/简短)
	DependsOn []string `json:"dependsOn,omitempty"`
	Parallel  bool     `json:"parallel,omitempty"`

	// Tools 阶段的显式工具声明 (21.8.12 P3/W5)。**必须双向**: 前端 GET 到它才能
	// 在编辑表单里显示, PUT 回它才能保住 —— 只做单向会让"打开编辑器 → 保存"这条
	// 最普通的动作把工具声明静默抹掉, 而用户在界面上看不到任何差别。
	Tools *agent.StageTools `json:"tools,omitempty"`

	// ─── 运行时设置 (21.11.21): 与 StageDef 同名字段逐字对应, 详情面板据此渲染 ───
	//
	// 为什么现在才补: StageDef 早已支持 Model/Hooks/Skills/Kind/Deterministic,
	// 但这份 DTO 一直不搬 —— 工作流详情页因此只能显示 name/role/prompt, "这个阶段
	// 用哪个模型、挂了哪些 hook"在看板上完全不可见。CREATE/UPDATE 路径解码的
	// 是 agent.WorkflowDef 本体 (这些字段一直在), 所以只需补 GET 方向即可双向。

	// Model 本阶段的模型覆盖 (空=按 plan/agent 层级解析)。
	Model string `json:"model,omitempty"`
	// Hooks 本阶段额外挂的 hook 声明 (<event>:<type>:<target>[:<if>])。
	Hooks []string `json:"hooks,omitempty"`
	// Skills 本阶段额外声明的技能名。
	Skills []string `json:"skills,omitempty"`
	// Kind 强制节点形态 ""|"agent"|"gate"|"map"|"reduce"。
	Kind string `json:"kind,omitempty"`
	// Deterministic 本节点为纯代码判定 (gate 走确定性分支, 零 LLM)。
	Deterministic bool `json:"deterministic,omitempty"`

	// ─── 图执行字段 (21.11.21): 与 agent.StageDef 逐字同名/同 JSON 键 ───
	//
	// 这些字段只经 GET 方向暴露是否够用? 够 —— CREATE/UPDATE 解码的是
	// agent.WorkflowDef 本体, StageDef 的 tag 决定写方向, DTO 只决定读方向。
	// 但读方向少一个字段, 设置页就会把"用户看不到的现有声明"当成"未声明"并在保存时
	// 抹掉它 (与 Tools 那条注释是同一个事故形态), 所以必须逐个搬全。
	//
	// 嵌套类型的 JSON 键由 pkg/graph / pkg/agent 的 tag 自带: retry.max_retries、
	// loop.max_iterations、placement.affinity_key、groups[].maxIterations 都**不是**
	// camelCase。这里直接复用类型而不是抄一份 DTO, 就是为了不让两边 tag 漂移。
	Condition             string               `json:"condition,omitempty"`
	EdgeConditions        map[string]string    `json:"edgeConditions,omitempty"`
	Retry                 *graph.RetryPolicy   `json:"retry,omitempty"`
	TimeoutSec            int                  `json:"timeoutSec,omitempty"`
	Loop                  *graph.LoopPolicy    `json:"loop,omitempty"`
	MaxTurns              int                  `json:"maxTurns,omitempty"`
		MaxTokens             int                  `json:"maxTokens,omitempty"`
	Placement             *graph.PlacementSpec `json:"placement,omitempty"`
	AllowUnregisteredRole bool                 `json:"allowUnregisteredRole,omitempty"`
}

type workflowDefDTO struct {
	Name         string             `json:"name"`
	Description  string             `json:"description,omitempty"`
	Mode         string             `json:"mode,omitempty"`
	Rounds       int                `json:"rounds,omitempty"`
	Stages       []workflowStageDTO `json:"stages"`
	Custom       bool               `json:"custom,omitempty"`       // 运行时定义的动态工作流
	ProducesCode bool               `json:"producesCode,omitempty"` // 跑编译/测试门禁
	QualityGate  string             `json:"qualityGate,omitempty"`  // 内容质量门禁策略

	// Revision 乐观并发版本号 (21.8.12 P3)。**必须出现在 GET 的响应里** ——
	// 客户端改写时要把它原样回传, 拿不到它就永远只能走"不知道覆盖了谁"的那条路。
	// 内置工作流没有版本概念, 这一栏为空 (omitempty), 与"动态工作流 r1" 区分得开。
	Revision int64 `json:"revision,omitempty"`

	// Graph 工作流级图策略 (maxParallel/defaultRetry/maxTotalNodes/groups)。
	// 与 StageDef 的图字段一样是"读方向必须搬全"的一项: 否则设置页打开一份带
	// loop-group 的工作流, 会把 groups 显示成未声明并在保存时删掉它。
	Graph *agent.WorkflowGraphPolicy `json:"graph,omitempty"`
}

// handleWorkflows: GET 列出所有工作流(内置+动态); POST 注册一个动态工作流。
func (s *Server) handleWorkflows(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.handleWorkflowCreate(w, r)
		return
	}
	list := agent.ListWorkflows()
	out := make([]workflowDefDTO, 0, len(list))
	for i := range list {
		wf := list[i]
		out = append(out, toWorkflowDTO(&wf))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleWorkflowCreate POST /api/workflows: 校验并注册一个动态工作流, 同时落盘 (重启可恢复)。
// 必须在 :18080 (飞书挂载、与 teamMgr 同进程的 dashboard) 调用, 注册才能即时被团队执行使用。
//
// 重名是**拒绝** (409), 不是覆盖 —— 覆盖走 handleWorkflowUpdate (PUT)。
// 这两条路此前是同一条, 而它们的失败后果完全不同: 见 agent/dynamic_workflow.go 的版本守卫说明。
func (s *Server) handleWorkflowCreate(w http.ResponseWriter, r *http.Request) {
	var def agent.WorkflowDef
	if err := json.NewDecoder(r.Body).Decode(&def); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("JSON 解析失败: %w", err))
		return
	}
	// 校验用的角色表必须与**运行时用的那张**同源 (21.8.12 W1)。
	//
	// 此前这里只传 StateDir, 而运行时 (飞书 bot / CLI) 用的是 cwd —— 于是
	// "用一个只在 <stateDir> 里存在的角色写的工作流"能通过校验、落盘, 然后在
	// 运行时查不到那个角色并**静默**退化成内联 prompt。这里改走 s.roleRegistry()
	// (与 projectCwd() 同一对来源), 校验与执行看到的是同一张表。
	roles := s.roleRegistry()
	if err := agent.RegisterWorkflow(&def, roles); err != nil {
		writeWorkflowErr(w, err)
		return
	}
	// 落盘持久化 (失败不阻断: 已在进程内注册, 仅重启后丢失)
	if err := agent.SaveWorkflowToDir(filepath.Join(s.cfg.StateDir, "workflows"), &def); err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"workflow": toWorkflowDTO(&def), "persisted": false, "warn": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"workflow": toWorkflowDTO(&def), "persisted": true})
}

// handleWorkflowUpdate PUT /api/workflows/{name} —— 改写一个动态工作流 (21.8.12 P3 版本守卫)。
//
// 请求体 = WorkflowDef + 一个**必填**的期望版本:
//
//	{"revision": 3, "mode": "...", "stages": [...]}
//
// 为什么 revision 放在请求体里而不是 If-Match 头 / 查询串: 现有的三个调用方
// (webapp 表单、WorkflowRunDetail 另存、平台直连) 全都发 JSON body, 而**其中两个是
// 人点的按钮** —— 让它们同时学会一个新头, 就是在每个调用点上各留一次"忘了带"的机会。
// 放进 body 则"漏了字段"这件事在服务端是一个显式的 0, 能被守卫识别并给出**说得清**
// 的报错 (而不是一条 all-or-nothing 的 CAS 失败)。
//
// 路径里的 {name} 是权威名字: body 里的 name 若不一致**以路径为准**, 防止改写
// A 的时候顺手把 B 也改了。这是一条硬约束, 不是便利。
func (s *Server) handleWorkflowUpdate(w http.ResponseWriter, r *http.Request, name string) {
	var in struct {
		agent.WorkflowDef
		Revision int64 `json:"revision"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("JSON 解析失败: %w", err))
		return
	}
	def := in.WorkflowDef
	def.Name = name // 路径权威
	roles := s.roleRegistry()
	updated, err := agent.UpdateWorkflow(&def, roles, in.Revision)
	if err != nil {
		writeWorkflowErr(w, err)
		return
	}
	// 落盘同样以**已注册的那一份**为准 (它带着服务端算出的 Revision), 而不是请求体 —
	// 否则落盘文件里的版本号会退回到客户端传来的值, 重启后又变回旧版本。
	if err := agent.SaveWorkflowToDir(filepath.Join(s.cfg.StateDir, "workflows"), updated); err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"workflow": toWorkflowDTO(updated), "persisted": false, "warn": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"workflow": toWorkflowDTO(updated), "persisted": true})
}

// writeWorkflowErr 把 agent 侧的工作流错误映射成状态码。
//
// 409 与 400 必须分开: 版本冲突时用户的定义**一个字都没写错**, 提示他去改定义
// 只会让他改坏一份本来对的东西。前端据此决定是"刷新重试"还是"改你的表单"。
func writeWorkflowErr(w http.ResponseWriter, err error) {
	if errors.Is(err, agent.ErrWorkflowRevisionConflict) {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeError(w, http.StatusBadRequest, err)
}

// dashLLMAdapter 把 dashboard Config.LLMComplete 回调适配成 agent.LLMClient。
type dashLLMAdapter struct {
	fn func(ctx context.Context, systemPrompt, userPrompt string) (string, error)
}

// SimpleComplete 把 dashboard Config.LLMComplete 回调适配成 agent.LLMClient 接口。
func (a dashLLMAdapter) SimpleComplete(ctx context.Context, sys, user string) (string, error) {
	return a.fn(ctx, sys, user)
}

// roleInfoDTO 角色富信息 (供工作流详细 DAG 的节点详情面板)。
type roleInfoDTO struct {
	Name         string   `json:"name"`
	Resolved     string   `json:"resolved,omitempty"`
	Description  string   `json:"description,omitempty"`  // 功能设计
	SystemPrompt string   `json:"systemPrompt,omitempty"` // 角色基础提示词
	Skills       []string `json:"skills,omitempty"`       // 真实 per-role skills (builtin+file+recommended)
	Tags         []string `json:"tags,omitempty"`
	Found        bool     `json:"found"`
}

// simpleCompleteFn 把 cfg.LLMComplete 适配为 agent.LLMClient (供意图识别器用)。
type simpleCompleteFn func(ctx context.Context, systemPrompt, userPrompt string) (string, error)

// SimpleComplete 把裸函数适配成 agent.LLMClient (函数类型版本, 无需构造结构体)。
func (f simpleCompleteFn) SimpleComplete(ctx context.Context, sys, user string) (string, error) {
	return f(ctx, sys, user)
}

// handleIntent POST /api/intent {text} — 识别一条会话消息是否为"需编排多agent完成的目标"。
// 供 webapp 会话做自动编排路由: orchestrate=true 时建议用 workflow 跑团队(默认 swarm 自动拆解),
// 否则走普通单 agent 对话。复用 IntentRecognizer (关键词 + LLM 参数提取)。
func (s *Server) handleIntent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("POST required"))
		return
	}
	var in struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.Text) == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("text 必填"))
		return
	}
	// 优先 LLM 语义分类 (理解意图, 而非正则关键词匹配)。
	if s.cfg.LLMComplete != nil {
		if resp, ok := s.llmClassifyIntent(r.Context(), in.Text); ok {
			writeJSON(w, http.StatusOK, resp)
			return
		}
	}
	// 回退: 关键词识别器 (仅在 LLM 不可用时)。
	rec := agent.NewIntentRecognizer(nil)
	intent := rec.Recognize(r.Context(), in.Text)
	resp := map[string]any{"orchestrate": false, "via": "keyword-fallback"}
	if intent != nil && intent.Action == "create_and_run" && intent.Confidence >= 0.6 {
		obj := intent.Objective
		if strings.TrimSpace(obj) == "" {
			obj = in.Text
		}
		wf := intent.Workflow
		if strings.TrimSpace(wf) == "" {
			wf = "swarm"
		}
		resp["orchestrate"] = true
		resp["objective"] = obj
		resp["workflow"] = wf
		resp["confidence"] = intent.Confidence
	}
	writeJSON(w, http.StatusOK, resp)
}

// llmClassifyIntent 用 LLM 语义判断: 该消息是"需编排多 agent 完成的任务目标"还是普通对话。
// 返回 (resp, true) 表示成功; (nil,false) 表示 LLM 失败, 调用方回退关键词。
func (s *Server) llmClassifyIntent(ctx context.Context, text string) (map[string]any, bool) {
	var wfs strings.Builder
	for _, wf := range agent.ListWorkflows() {
		desc := wf.Description
		if len(desc) > 60 {
			desc = desc[:60]
		}
		wfs.WriteString(fmt.Sprintf("- %s: %s\n", wf.Name, desc))
	}
	sys := "你是任务路由分类器。判断用户消息是'需要多步/动手才能完成的任务目标'(应编排团队多agent执行) 还是'普通对话/提问/查询/闲聊'(单agent回答即可)。只输出 JSON, 不要解释。"
	user := fmt.Sprintf(`可用工作流 (选最匹配的; 都不匹配则用 swarm 自动拆解):
%s
用户消息: %q

只输出: {"orchestrate": true/false, "workflow": "工作流名或swarm", "objective": "把消息整理成清晰、命令式的执行目标", "confidence": 0到1, "reason": "一句话判断依据"}
判定 orchestrate=true 仅当用户想"做出某产物/完成某复杂任务"(如: 开发/实现某功能、调研某主题并成文、制作图文音视频、多步分析报告)。
判定 false: 简单提问、概念解释、闲聊、打招呼、查询状态、单轮即可答完的请求。`, wfs.String(), text)

	out, err := s.cfg.LLMComplete(ctx, sys, user)
	if err != nil {
		return nil, false
	}
	start := strings.Index(out, "{")
	end := strings.LastIndex(out, "}")
	if start < 0 || end <= start {
		return nil, false
	}
	var parsed struct {
		Orchestrate bool    `json:"orchestrate"`
		Workflow    string  `json:"workflow"`
		Objective   string  `json:"objective"`
		Confidence  float64 `json:"confidence"`
		Reason      string  `json:"reason"`
	}
	if json.Unmarshal([]byte(out[start:end+1]), &parsed) != nil {
		return nil, false
	}
	resp := map[string]any{
		"orchestrate": parsed.Orchestrate, "confidence": parsed.Confidence,
		"reason": parsed.Reason, "via": "llm",
	}
	if parsed.Orchestrate {
		obj := strings.TrimSpace(parsed.Objective)
		if obj == "" {
			obj = text
		}
		wf := strings.TrimSpace(parsed.Workflow)
		if wf == "" || agent.GetWorkflow(wf) == nil && wf != "swarm" {
			wf = "swarm"
		}
		resp["objective"] = obj
		resp["workflow"] = wf
	}
	return resp, true
}

// handleVerifyGoal POST /api/verify-goal {objective, result} — LLM 验收: 结果是否达成目标。
// 供会话编排的"目标循环": 未达成则带 gap 反馈重跑。
func (s *Server) handleVerifyGoal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("POST required"))
		return
	}
	var in struct {
		Objective string `json:"objective"`
		Result    string `json:"result"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.Objective) == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("objective 必填"))
		return
	}
	if s.cfg.LLMComplete == nil {
		// LLM 不可用: 保守认为已达成 (避免无限重跑)
		writeJSON(w, http.StatusOK, map[string]any{"met": true, "score": 6, "gap": "", "via": "no-llm"})
		return
	}
	result := in.Result
	if len(result) > 7000 {
		result = result[:7000]
	}
	sys := "你是严格的验收员。判断'结果'是否真正达成了'目标'。只输出 JSON, 不要解释。"
	user := fmt.Sprintf(`目标:
%s

结果:
%s

只输出: {"met": true/false, "score": 0到10, "gap": "若未达成, 给出具体差距与下一轮必须改进的点(命令式); 达成则空串"}`, in.Objective, result)
	out, err := s.cfg.LLMComplete(r.Context(), sys, user)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"met": true, "score": 6, "gap": "", "via": "llm-error"})
		return
	}
	st, en := strings.Index(out, "{"), strings.LastIndex(out, "}")
	resp := map[string]any{"met": true, "score": 6, "gap": ""}
	if st >= 0 && en > st {
		var parsed struct {
			Met   bool    `json:"met"`
			Score float64 `json:"score"`
			Gap   string  `json:"gap"`
		}
		if json.Unmarshal([]byte(out[st:en+1]), &parsed) == nil {
			resp = map[string]any{"met": parsed.Met, "score": parsed.Score, "gap": parsed.Gap}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleRoles GET /api/roles?names=a,b,c — 批量返回角色富信息 (description/systemPrompt/真实skills/tags)。
// 注: tools/MCP 是全局的(角色无 per-role 工具映射), 不在此返回, 由前端如实标注。
func (s *Server) handleRoles(w http.ResponseWriter, r *http.Request) {
	// 这是"列表里有没有这个角色"的唯一读数来源, 必须与运行时同源 (21.8.12 W1):
	// 它列出来而运行时查不到, 就是一个通过了面板检查却跑不对的编排。
	reg := s.roleRegistry()
	out := []roleInfoDTO{}
	seen := map[string]bool{}
	describe := func(n string) {
		n = strings.TrimSpace(n)
		if n == "" || seen[n] {
			return
		}
		seen[n] = true
		dto := roleInfoDTO{Name: n}
		if info := reg.DescribeRole(n); info != nil {
			dto.Found = true
			dto.Resolved = info.Resolved
			dto.Description = info.Description
			dto.Tags = info.Tags
			merged := append(append(append([]string{}, info.BuiltinSkills...), info.FileSkills...), info.RecommendedSkills...)
			dto.Skills = dedupStrings(merged)
		}
		if rd := reg.Get(n); rd != nil {
			dto.SystemPrompt = rd.SystemPrompt
		}
		out = append(out, dto)
	}
	names := strings.TrimSpace(r.URL.Query().Get("names"))
	if names == "" {
		// 无 names: 返回全部 agent (供 webapp Agents 展示页)
		all := reg.Names()
		sort.Strings(all)
		for _, n := range all {
			describe(n)
		}
	} else {
		for _, n := range strings.Split(names, ",") {
			describe(n)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// dedupStrings 去重并丢弃空串, 保持首次出现的顺序 (与 fuseUniqStrings 同款语义)。
func dedupStrings(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// handleWorkflowGenerate POST /api/workflows/generate {objective}
// 用 LLM 生成一个工作流编排, Validate 后返回(不注册), 供前端审核/编辑后再注册。
// 这与蜂群 decompose 是同源操作(LLM 从目标生成编排), 区别是产出可复用、可审核的 WorkflowDef。
func (s *Server) handleWorkflowGenerate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("POST required"))
		return
	}
	if s.cfg.LLMComplete == nil {
		writeError(w, http.StatusServiceUnavailable, fmt.Errorf("LLM 不可用: 请通过 :18080 (注入了 LLM 的 dashboard) 调用"))
		return
	}
	var body struct {
		Objective   string             `json:"objective"`
		Current     *agent.WorkflowDef `json:"current,omitempty"`     // 迭代: 当前编排
		Instruction string             `json:"instruction,omitempty"` // 迭代: 调整指令
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// 这里把 roles.Names() 直接当**生成器的角色词表**用 —— 也就是说喂给模型的名字
	// 必须都是运行时可解析的那些, 否则生成出来的编排里会有一个"看着合法、跑起来
	// 退化成内联 prompt"的角色 (21.8.12 W1 / 21.8.5-C)。
	roles := s.roleRegistry()
	def, err := agent.GenerateWorkflowDef(r.Context(), dashLLMAdapter{s.cfg.LLMComplete}, body.Objective, roles.Names(), body.Current, body.Instruction)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	// 校验分两级回给前端 (21.8.12 W3): 硬错是 "这个编排跑不起来" (非致命, 用户在
	// 审核时修正), 降级告警是 "跑得起来, 但某个 stage 用的不是它声明那个 agent 的
	// prompt"。后者此前**完全不回**: 生成器写了一个不存在的角色名, 用户看到的是一份
	// 干净、可保存、能跑的编排 —— 直到它跑出内联 prompt 的结果, 而那时候已经很难
	// 把它与"就是这个结果"分开了。这正是本批次要消灭的"读数正常而东西没生效"。
	warns, verr := def.ValidateAll(roles)
	valErr := ""
	if verr != nil {
		valErr = verr.Error()
	}
	// 返回完整 def (含每阶段 prompt, 供前端预填编辑器)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"workflow": def, "validationError": valErr, "validationWarnings": warns,
	})
}

// handleTeamSwarmPlan GET /api/teams/{name}/swarm-plan
// 返回蜂群运行时 LLM 动态生成的编排 (SubTask DAG): stages(供 MiniStageDiagram 画图) + tasks(含描述)。
// 让"黑盒的"蜂群编排变得可视化。
func (s *Server) handleTeamSwarmPlan(w http.ResponseWriter, r *http.Request, name string) {
	bb, err := s.provider.Blackboard(name)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	resp := map[string]interface{}{"mode": "swarm", "stages": []workflowStageDTO{}, "available": false}
	planJSON := ""
	if bb != nil {
		planJSON = bb.Map["swarm-plan"]
	}
	if strings.TrimSpace(planJSON) != "" {
		var plan agent.DecompositionPlan
		if err := json.Unmarshal([]byte(planJSON), &plan); err == nil {
			stages := make([]workflowStageDTO, 0, len(plan.SubTasks))
			for _, st := range plan.SubTasks {
				// Name 用 ID 以保证 DependsOn 的边能对上; 描述放 tasks 里
				stages = append(stages, workflowStageDTO{
					Name: st.ID, Role: st.Role, DependsOn: append([]string(nil), st.DependsOn...),
				})
			}
			resp["stages"] = stages
			resp["tasks"] = plan.SubTasks
			resp["strategy"] = plan.Strategy
			resp["rationale"] = plan.Rationale
			resp["available"] = len(plan.SubTasks) > 0
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleWorkflow GET /api/workflows/{name}: 返回单个工作流详情; DELETE 与 PUT/PATCH 转交子处理器。
func (s *Server) handleWorkflow(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/workflows/")
	name = strings.Trim(name, "/")
	if name == "" {
		writeError(w, http.StatusNotFound, fmt.Errorf("workflow name required"))
		return
	}
	if r.Method == http.MethodDelete {
		s.handleWorkflowDelete(w, r, name)
		return
	}
	if r.Method == http.MethodPut || r.Method == http.MethodPatch {
		s.handleWorkflowUpdate(w, r, name)
		return
	}
	wf := agent.GetWorkflow(name)
	if wf == nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("workflow %q not found", name))
		return
	}
	writeJSON(w, http.StatusOK, toWorkflowDTO(wf))
}

// ─── 运行时能力端点: 让设置页问服务端"这个字段在当前模式下会不会生效" ───
//
// 为什么不把生效范围写死在前端: 非 graph 模式在 CLAUDE_GO_GRAPH_ENGINE 打开且该 mode
// 有已验证等价的图模板时**也会**走 executeGraph (workflow.go 的灰度分发口)。前端若
// 硬编码"graph 字段只在 mode=graph 生效", 灰度一开它就变成假话, 而且没有任何报错。
// 这里的判据全部来自 agent 包 (GraphEngineEnabled / ModeHasGraphTemplate), 与执行端
// 是同一份。

type workflowRuntimeModeCapability struct {
	HasGraphTemplate bool   `json:"hasGraphTemplate"`
	Equivalence      string `json:"equivalence,omitempty"`
}

type workflowRuntimeCapabilitiesDTO struct {
	GraphEngineEnabled bool                                     `json:"graphEngineEnabled"`
	Modes              map[string]workflowRuntimeModeCapability `json:"modes"`
	Version            string                                   `json:"version,omitempty"`
}

// handleWorkflowRuntimeCapabilities GET /api/workflows/runtime-capabilities (只读)。
func (s *Server) handleWorkflowRuntimeCapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method %s not allowed", r.Method))
		return
	}
	modes := make(map[string]workflowRuntimeModeCapability, 16)
	for _, mode := range agent.KnownModes() {
		eq, _ := agent.ModeGraphTemplateEquivalence(mode)
		modes[mode] = workflowRuntimeModeCapability{
			HasGraphTemplate: agent.ModeHasGraphTemplate(mode),
			Equivalence:      eq,
		}
	}
	// graph 模式本身不在三张表里 (它就是直译路径, 不经过模板灰度分发)。
	// 单独补上并写明: hasGraphTemplate=false 是事实, 但它不表示"图字段不生效"。
	modes["graph"] = workflowRuntimeModeCapability{
		HasGraphTemplate: false,
		Equivalence:      "mode=graph 直接走 executeGraph 直译, 图字段无条件生效, 不依赖模板或灰度开关。",
	}
	writeJSON(w, http.StatusOK, workflowRuntimeCapabilitiesDTO{
		GraphEngineEnabled: agent.GraphEngineEnabled(),
		Modes:              modes,
		Version:            buildVersion(),
	})
}

// buildVersion 取构建信息里的主模块版本; -buildvcs 关闭或本地构建时返回空 (omitempty)。
func buildVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := strings.TrimSpace(bi.Main.Version); v != "" && v != "(devel)" {
			return v
		}
	}
	return ""
}

// handleWorkflowDelete DELETE /api/workflows/{name}: 删除一个动态工作流 (内置不可删) + 删除落盘文件。
func (s *Server) handleWorkflowDelete(w http.ResponseWriter, r *http.Request, name string) {
	if err := agent.UnregisterWorkflow(name); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	_ = os.Remove(filepath.Join(s.cfg.StateDir, "workflows", sanitizeWFFile(name)+".json"))
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "deleted": name})
}

// sanitizeWFFile 与 agent.SaveWorkflowToDir 的文件名规则一致。
func sanitizeWFFile(name string) string {
	r := strings.NewReplacer("/", "_", "\\", "_", "..", "_", " ", "-")
	return r.Replace(name)
}

// toWorkflowDTO 把 WorkflowDef 转成前端 DTO: 阶段与工具声明都深拷贝, 免得响应序列化后
// 调用方就地改 DTO 却改到注册表里那份定义 (见 cloneStageTools)。
func toWorkflowDTO(wf *agent.WorkflowDef) workflowDefDTO {
	dto := workflowDefDTO{
		Name: wf.Name, Description: wf.Description, Mode: wf.Mode, Rounds: wf.Rounds,
		Custom: wf.Custom, ProducesCode: wf.ProducesCode, QualityGate: wf.QualityGate,
		Graph: cloneWorkflowGraphPolicy(wf.Graph), // 深拷贝: Groups/Terminator.Params 是引用类型
	}
	// Revision 走 agent.RevisionOf 而不是 wf.Revision: 内置工作流从工厂出来时
	// Revision 恒为 0 (它们没有版本), 而 0 在上面的 DTO 里被 omitempty 吃掉 —— 这正好
	// 是想要的 (客户端看到没有 revision 就知道这是内置的, 不该走改写)。动态工作流
	// 则一定从注册表里取到归一后的值 (≥1), 不依赖调用方传进来的是什么。
	if wf.Custom {
		dto.Revision = agent.RevisionOf(wf.Name)
	}
	for _, st := range wf.Stages {
		dto.Stages = append(dto.Stages, workflowStageDTO{
			Name: st.Name, Role: st.Agent, Prompt: st.Prompt,
			DependsOn: append([]string(nil), st.DependsOn...),
			Parallel:  st.Parallel,
			Tools:     cloneStageTools(st.Tools), // 深拷贝: StageTools 里有指针与切片
			// 运行时设置: 切片深拷贝, 理由与 cloneStageTools 相同 (DTO 与注册表共享
			// 底层数组时, 调用方就地修改会改坏注册表里的定义)。
			Model:         st.Model,
			Hooks:         append([]string(nil), st.Hooks...),
			Skills:        append([]string(nil), st.Skills...),
			Kind:          st.Kind,
			Deterministic: st.Deterministic,

			// 图执行字段: 指针/字典都必须深拷贝, 理由与 cloneStageTools 一致
			// (响应序列化后的就地修改不得反噬注册表)。
			Condition:             st.Condition,
			EdgeConditions:        cloneStringMap(st.EdgeConditions),
			Retry:                 cloneRetryPolicy(st.Retry),
			TimeoutSec:            st.TimeoutSec,
			Loop:                  cloneLoopPolicy(st.Loop),
			MaxTurns:              st.MaxTurns,
			MaxTokens:             st.MaxTokens,
			Placement:             clonePlacementSpec(st.Placement),
			AllowUnregisteredRole: st.AllowUnregisteredRole,
		})
	}
	return dto
}

// cloneStageTools 深拷贝一份阶段工具声明。
//
// 不深拷贝的后果是**注册表被面板改坏**: toWorkflowDTO 拿到的 StageDef 来自
// listCustomWorkflows, 而那里对 Stages 做了 copy-on-read —— 但 StageTools 里有一个
// 指针 (Allow) 与一个切片 (Deny), 浅拷贝会让 DTO 与注册表共享同一份底层数组。
// 于是"响应体序列化"这个纯读动作之后, 任何对 DTO 的就地修改都会改到注册表里那份定义。
//
// 与 registerWorkflowLocked 里 `cp.Stages = append([]StageDef(nil), def.Stages...)`
// 是同一条理由, 只是深了一层: 切片元素的**内部指针**也要一起复制, 否则外层切片的
// 隔离是假的。
func cloneStageTools(st *agent.StageTools) *agent.StageTools {
	if st == nil {
		return nil
	}
	out := &agent.StageTools{Profile: st.Profile}
	if st.Allow != nil {
		// nil 与 &[] 必须分别保留: 前者"没写白名单", 后者"显式空白名单 (拒绝一切)"。
		allow := append([]string{}, (*st.Allow)...)
		out.Allow = &allow
	}
	if len(st.Deny) > 0 {
		out.Deny = append([]string(nil), st.Deny...)
	}
	return out
}

// cloneStringSlice 保留 nil / 空非 nil 的区别。
//
// append([]string(nil), emptyNonNil...) 会退回 nil —— 对 DependsOn 之类无所谓,
// 但对"显式空"有语义的字段 (如 Placement.Require) 会把两种状态抹成一种。
func cloneStringSlice(in []string) []string {
	if in == nil {
		return nil
	}
	return append([]string{}, in...)
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// cloneRetryPolicy 值拷贝即可: RetryPolicy 只有两个标量。
func cloneRetryPolicy(p *graph.RetryPolicy) *graph.RetryPolicy {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

// cloneLoopPolicy 深拷贝 Terminator (它自己带 map 参数)。
func cloneLoopPolicy(p *graph.LoopPolicy) *graph.LoopPolicy {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Terminator = cloneTerminatorSpec(p.Terminator)
	return &cp
}

func cloneTerminatorSpec(t *graph.TerminatorSpec) *graph.TerminatorSpec {
	if t == nil {
		return nil
	}
	cp := *t
	if t.Params != nil {
		cp.Params = make(map[string]string, len(t.Params))
		for k, v := range t.Params {
			cp.Params[k] = v
		}
	}
	return &cp
}

func clonePlacementSpec(p *graph.PlacementSpec) *graph.PlacementSpec {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Require = cloneStringSlice(p.Require)
	return &cp
}

// cloneWorkflowGraphPolicy 深拷贝工作流级图策略。
//
// Groups 是切片, 每个元素的 Members 是切片、Terminator 带 map —— 与 cloneStageTools
// 同一条理由: 外层切片 copy 只能隔离"增删元素", 隔离不了元素内部的共享引用。
func cloneWorkflowGraphPolicy(g *agent.WorkflowGraphPolicy) *agent.WorkflowGraphPolicy {
	if g == nil {
		return nil
	}
	cp := *g
	cp.DefaultRetry = cloneRetryPolicy(g.DefaultRetry)
	if g.Groups != nil {
		cp.Groups = make([]agent.StageGroupOverride, len(g.Groups))
		for i := range g.Groups {
			cp.Groups[i] = g.Groups[i]
			cp.Groups[i].Members = cloneStringSlice(g.Groups[i].Members)
			cp.Groups[i].Terminator = cloneTerminatorSpec(g.Groups[i].Terminator)
		}
	}
	return &cp
}

// =====================================================================
// /api/search?q=...&type=team|task|cron|all
// 支持: 名称精确 / 前缀匹配 / objective & description 分词命中
// =====================================================================

type searchHitDTO struct {
	Kind      string   `json:"kind"` // team | task | cron | stage
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Snippet   string   `json:"snippet,omitempty"`
	Score     float64  `json:"score"`
	Link      string   `json:"link"`
	Tags      []string `json:"tags,omitempty"`
	Timestamp string   `json:"ts,omitempty"`
}

// handleSearch GET /api/search?q=&type=&limit=: 跨 team / cron / task 三类的全文检索。
// 按 type 逐面收集, 命中分 >0 的进结果, 最后按分降序取前 limit 条。
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusOK, []searchHitDTO{})
		return
	}
	typ := strings.ToLower(r.URL.Query().Get("type"))
	tokens := tokenize(q)
	limit := parseIntQuery(r, "limit", 30)

	hits := []searchHitDTO{}

	if typ == "" || typ == "all" || typ == "team" {
		list, _ := s.provider.ListTeams()
		for _, t := range list {
			sc := scoreTokens(t.Name, t.Objective, t.Workflow, tokens)
			if sc <= 0 {
				continue
			}
			hits = append(hits, searchHitDTO{
				Kind: "team", ID: t.Name, Title: t.Name,
				Snippet:   truncateString(t.Objective, 160),
				Score:     sc,
				Link:      "#/teams/" + t.Name,
				Tags:      []string{t.Workflow, t.Status},
				Timestamp: t.CreatedAt.Format(time.RFC3339),
			})
		}
	}
	if typ == "" || typ == "all" || typ == "cron" {
		list, _ := s.provider.ListCronJobs()
		for _, c := range list {
			sc := scoreTokens(c.Name, c.Payload, c.Workflow, tokens)
			if sc <= 0 {
				continue
			}
			status := "paused"
			if c.Enabled {
				status = "active"
			}
			hits = append(hits, searchHitDTO{
				Kind: "cron", ID: c.ID, Title: c.Name,
				Snippet: truncateString(c.Payload, 160),
				Score:   sc,
				Link:    "#/cron",
				Tags:    []string{status, c.Schedule, c.Workflow},
			})
		}
	}
	if typ == "" || typ == "all" || typ == "task" {
		list, _ := s.provider.ListTasks()
		for _, t := range list {
			sc := scoreTokens(t.Subject, t.Description, t.ID, tokens)
			if sc <= 0 {
				continue
			}
			hits = append(hits, searchHitDTO{
				Kind: "task", ID: t.ID, Title: t.Subject,
				Snippet:   truncateString(t.Description, 160),
				Score:     sc,
				Link:      "#/tasks",
				Tags:      []string{t.Status, t.Owner},
				Timestamp: t.CreatedAt.Format(time.RFC3339),
			})
		}
	}

	sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	writeJSON(w, http.StatusOK, hits)
}

// tokenize 把查询串切成小写 token: 中英文标点一律当分隔符, 再去重 (不做分词/词干化)。
func tokenize(q string) []string {
	q = strings.ToLower(q)
	rep := strings.NewReplacer(",", " ", ";", " ", "，", " ", "。", " ", "、", " ",
		"(", " ", ")", " ", "[", " ", "]", " ", "【", " ", "】", " ",
		":", " ", "：", " ", "?", " ", "!", " ")
	q = rep.Replace(q)
	raw := strings.Fields(q)
	// 去重
	seen := map[string]bool{}
	out := []string{}
	for _, t := range raw {
		if len(t) == 0 {
			continue
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// scoreTokens 在候选文本中搜多个 token. 返回 0 表示无匹配。
func scoreTokens(fields ...interface{}) float64 {
	if len(fields) < 2 {
		return 0
	}
	tokens, _ := fields[len(fields)-1].([]string)
	if len(tokens) == 0 {
		return 0
	}
	texts := fields[:len(fields)-1]
	joined := ""
	for _, t := range texts {
		if str, ok := t.(string); ok {
			joined += " " + strings.ToLower(str)
		}
	}
	if joined == "" {
		return 0
	}
	var score float64
	matched := 0
	for _, tok := range tokens {
		if strings.Contains(joined, tok) {
			matched++
			// 名称命中 (第一个 field) 加权
			if first, ok := texts[0].(string); ok {
				flow := strings.ToLower(first)
				if flow == tok {
					score += 3
				} else if strings.HasPrefix(flow, tok) {
					score += 2
				} else if strings.Contains(flow, tok) {
					score += 1.2
				}
			}
			score += 1
		}
	}
	if matched == 0 {
		return 0
	}
	score *= float64(matched) / float64(len(tokens))
	return score
}

// =====================================================================
// /api/logs/stream  -> SSE tail 实时日志
// /api/logs/tail?n=500  -> 最近 N 行
// 监听 .claude-go/.dashboard/logs/ 和 stdout 捕获的文件 (本轮 dashboard 启动日志 fallback)
// =====================================================================

// handleLogsTail GET /api/logs/tail?n=&source=: 返回日志文件末尾 n 行; 日志源不存在时
// 回 200 + note (而不是 404), 让前端能显示"该组件没在跑"这种正常状态。
func (s *Server) handleLogsTail(w http.ResponseWriter, r *http.Request) {
	n := parseIntQuery(r, "n", 500)
	path := s.resolveLogBySource(r)
	if path == "" {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"path":   "",
			"source": r.URL.Query().Get("source"),
			"lines":  []string{},
			"note":   "请求的日志源不存在, 请确认已启动对应组件 (dashboard / feishu bot / client / mcp)",
		})
		return
	}
	lines, err := tailLines(path, n)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"path":   path,
		"source": r.URL.Query().Get("source"),
		"lines":  lines,
	})
}

// handleLogsStream GET /api/logs/stream: 以 SSE 实时 tail 日志 (先补最后 200 行, 之后增量)。
//
// 算法解读：
//
//	原理：SSE 帧格式是 `event: <名>\ndata: <一行>\n\n`。开流时先一次性补发末尾 200 行,
//	      再把文件偏移**定位到末尾**, 然后每 800ms 用 ReadString 把新追加的内容全部读干
//	      并 flush —— 轮询而非阻塞读, 因为文件是别的进程在追加, 没有"读到 EOF 再唤醒"的机制。
//	关键不变量：Seek(0, End) 必须在补发之后 —— 顺序反了会把补发过的内容再推一遍, 前端
//	      看到重复行。data 行必须把换行替换成空格: SSE 的 data 以换行为界, 原文里的换行
//	      会被解析成新的字段行, 帧结构当场破掉。
//	代价与边界：800ms 的轮询间隔决定了延迟下界, 且每连接一个 goroutine; 客户端断开靠
//	      r.Context().Done() 退出。行超长 (超过 bufio 默认缓冲) 时 ReadString 会返回
//	      ErrBufferFull, 该轮循环 break —— 长行会被截断丢弃。
//	设计权衡：不用 fsnotify 监听文件变化, 因为 tail 的目标是"能看到就行", 轮询实现更短、
//	      且天然兼容日志轮转 (每轮重新读到 EOF 即可)。
func (s *Server) handleLogsStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	path := s.resolveLogBySource(r)
	if path == "" {
		src := r.URL.Query().Get("source")
		fmt.Fprintf(w, "event: error\ndata: log source %q not available\n\n", src)
		flusher.Flush()
		return
	}
	fmt.Fprintf(w, "event: info\ndata: tailing %s (source=%s)\n\n", path, r.URL.Query().Get("source"))
	flusher.Flush()

	// 初始化发送最后 200 行
	initial, _ := tailLines(path, 200)
	for _, ln := range initial {
		fmt.Fprintf(w, "event: log\ndata: %s\n\n", strings.ReplaceAll(ln, "\n", " "))
	}
	flusher.Flush()

	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintf(w, "event: error\ndata: %s\n\n", err.Error())
		flusher.Flush()
		return
	}
	defer f.Close()
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return
	}
	reader := bufio.NewReader(f)
	ticker := time.NewTicker(800 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			for {
				line, err := reader.ReadString('\n')
				if line != "" {
					line = strings.TrimRight(line, "\r\n")
					fmt.Fprintf(w, "event: log\ndata: %s\n\n", line)
				}
				if err != nil {
					break
				}
			}
			flusher.Flush()
		}
	}
}

// resolveLogPath 选择本实例的日志文件。优先顺序:
//  1. 查询参数 path 指定 (限制在 state 根目录内)
//  2. .claude-go/.dashboard/dashboard.log
//  3. $HOME/.claude-go/history.jsonl
func (s *Server) resolveLogPath(r *http.Request) string {
	root := s.cfg.StateDir
	if qp := r.URL.Query().Get("path"); qp != "" {
		abs := qp
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(root, qp)
		}
		if strings.HasPrefix(abs, root) {
			if info, err := os.Stat(abs); err == nil && !info.IsDir() {
				return abs
			}
		}
	}
	candidates := []string{
		filepath.Join(root, ".dashboard", "dashboard.log"),
		filepath.Join(root, "daemon.log"),
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates,
			filepath.Join(home, ".claude-go", "history.jsonl"),
			filepath.Join(home, ".claude-go", "debug.log"),
		)
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

// tailLines 读文件末尾 n 行 (n<=0 取 100); 文件短于 n 行时返回全部。
func tailLines(path string, n int) ([]string, error) {
	if n <= 0 {
		n = 100
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	const bufSize = 64 * 1024
	size := fi.Size()
	var chunk []byte
	offset := size
	read := int64(0)
	for offset > 0 && strings.Count(string(chunk), "\n") <= n {
		step := int64(bufSize)
		if offset < step {
			step = offset
		}
		offset -= step
		buf := make([]byte, step)
		_, err := f.ReadAt(buf, offset)
		if err != nil && err != io.EOF {
			return nil, err
		}
		chunk = append(buf, chunk...)
		read += step
		// 安全上限: 读取上限 8MB
		if read > 8*1024*1024 {
			break
		}
	}
	lines := strings.Split(strings.TrimRight(string(chunk), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines, nil
}

// =====================================================================
// /api/hivemind -> 群体智能 (swarm_intel) 概览 + 历史
// =====================================================================

type hiveMindResp struct {
	Enabled       bool                   `json:"enabled"`
	DataDir       string                 `json:"dataDir"`
	Predictions   []hivePredictionDTO    `json:"predictions,omitempty"`
	Pheromones    []hivePheromoneDTO     `json:"pheromones,omitempty"`
	MetricsSeries []hiveMetricPointDTO   `json:"metricsSeries,omitempty"`
	Summary       map[string]interface{} `json:"summary"`
	Notes         []string               `json:"notes,omitempty"`
}
type hivePredictionDTO struct {
	ID         string    `json:"id"`
	ChatID     string    `json:"chatId,omitempty"`
	Objective  string    `json:"objective"`
	Confidence float64   `json:"confidence"`
	Consensus  float64   `json:"consensus"`
	Agents     int       `json:"agents"`
	Timestamp  time.Time `json:"timestamp"`
	Outcome    string    `json:"outcome,omitempty"`
}
type hivePheromoneDTO struct {
	Domain   string  `json:"domain"`
	Strength float64 `json:"strength"`
	Updated  string  `json:"updated,omitempty"`
}
type hiveMetricPointDTO struct {
	Timestamp time.Time `json:"timestamp"`
	Metric    string    `json:"metric"`
	Value     float64   `json:"value"`
}

// handleHiveMind GET /api/hivemind: 汇总 swarm_intel 的落盘面 (预测/信素/指标) 供前端展示。
// 数据目录不存在时不算错误, 只把 enabled=false 与原因写进 notes。
func (s *Server) handleHiveMind(w http.ResponseWriter, r *http.Request) {
	resp := hiveMindResp{
		Summary: map[string]interface{}{},
		Notes:   []string{},
	}
	dataDir := ""
	if home, err := os.UserHomeDir(); err == nil {
		dataDir = filepath.Join(home, ".claude-go", "swarm_intel")
	}
	resp.DataDir = dataDir
	if info, err := os.Stat(dataDir); err == nil && info.IsDir() {
		resp.Enabled = true
	} else {
		resp.Notes = append(resp.Notes, "swarm_intel 目录不存在或为空: "+dataDir)
	}

	// predictions
	if entries, err := os.ReadDir(filepath.Join(dataDir, "predictions")); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			p := filepath.Join(dataDir, "predictions", e.Name())
			f, err := os.Open(p)
			if err != nil {
				continue
			}
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
			for sc.Scan() {
				var rec hivePredictionDTO
				if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
					continue
				}
				resp.Predictions = append(resp.Predictions, rec)
			}
			f.Close()
		}
	}

	// pheromones
	if entries, err := os.ReadDir(filepath.Join(dataDir, "pheromones")); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dataDir, "pheromones", e.Name()))
			if err != nil {
				continue
			}
			var arr []hivePheromoneDTO
			_ = json.Unmarshal(b, &arr)
			resp.Pheromones = append(resp.Pheromones, arr...)
		}
	}

	// metrics
	mfile := filepath.Join(dataDir, "metrics", "swarm_metrics.jsonl")
	if f, err := os.Open(mfile); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
		for sc.Scan() {
			var rec hiveMetricPointDTO
			if err := json.Unmarshal(sc.Bytes(), &rec); err == nil {
				resp.MetricsSeries = append(resp.MetricsSeries, rec)
			}
		}
		f.Close()
	}

	// summary
	resp.Summary["predictions"] = len(resp.Predictions)
	resp.Summary["pheromones"] = len(resp.Pheromones)
	resp.Summary["metricsPoints"] = len(resp.MetricsSeries)
	if len(resp.Predictions) == 0 && len(resp.Pheromones) == 0 {
		resp.Notes = append(resp.Notes,
			"当前没有群体智能预测记录。swarm_intel 引擎仅在 Feishu Bot 或 `claude-go team` swarm workflow 调用时启用。")
	}
	writeJSON(w, http.StatusOK, resp)
}

// =====================================================================
// /api/timeseries/:module/:metric  -> 按时间窗口聚合的点序列 (用于 Dreaming/Evolution 进化/退化判定)
// =====================================================================

type timePointDTO struct {
	Timestamp time.Time `json:"timestamp"`
	Value     float64   `json:"value"`
}
type timeSeriesResp struct {
	Module    string         `json:"module"`
	Metric    string         `json:"metric"`
	Points    []timePointDTO `json:"points"`
	Trend     string         `json:"trend"` // improving | degrading | stable | insufficient
	Slope     float64        `json:"slope"`
	First     *float64       `json:"first,omitempty"`
	Last      *float64       `json:"last,omitempty"`
	ChangePct *float64       `json:"changePct,omitempty"`
}

// handleTimeSeries GET /api/timeseries/{module}/{metric}: 返回某模块某指标的时间序列与趋势。
// 配了 CLAUDE_GO_PROMETHEUS_URL 时优先走 Prometheus range query, 否则回落到本地 JSONL 指标。
func (s *Server) handleTimeSeries(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/timeseries/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) < 2 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("path must be /api/timeseries/:module/:metric"))
		return
	}
	module, metric := parts[0], parts[1]
	limit := parseIntQuery(r, "limit", 1000)
	sinceStr := r.URL.Query().Get("since")
	var since time.Time
	if sinceStr != "" {
		if d, err := time.ParseDuration(sinceStr); err == nil {
			since = time.Now().Add(-d)
		}
	}

	// 优先从 Prometheus 查询 range query
	var events []MetricEventDTO
	promURL := os.Getenv("CLAUDE_GO_PROMETHEUS_URL")
	if promURL != "" {
		end := time.Now()
		start := end.Add(-24 * time.Hour)
		if !since.IsZero() {
			start = since
		}
		step := time.Duration(float64(end.Sub(start).Seconds())/500) * time.Second
		if step < 15*time.Second {
			step = 15 * time.Second
		}
		query := fmt.Sprintf(`{__name__=~"claude_go_.*", module="%s"}`, module)
		resp, err := queryPromRange(promURL, query, start, end, step)
		if err == nil && resp != nil && resp.Status == "success" && len(resp.Data.Result) > 0 {
			for _, r := range resp.Data.Result {
				if r.Metric["__name__"] != "claude_go_"+metric {
					continue
				}
				for _, v := range r.Values {
					if len(v) < 2 {
						continue
					}
					tsFloat, _ := v[0].(float64)
					valFloat, _ := v[1].(string)
					val, _ := strconv.ParseFloat(valFloat, 64)
					events = append(events, MetricEventDTO{
						Timestamp: time.Unix(int64(tsFloat), 0),
						Module:    module,
						Name:      metric,
						Value:     val,
						Labels:    r.Metric,
					})
				}
			}
		}
	}

	// 回退: Provider (自带 Prometheus->JSONL dual-read)
	if len(events) == 0 {
		evts, err := s.provider.ModuleMetricEvents(module, limit, since)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		for _, e := range evts {
			if e.Name != metric {
				continue
			}
			events = append(events, e)
		}
	}
	resp := timeSeriesResp{Module: module, Metric: metric, Points: []timePointDTO{}}
	for _, e := range events {
		if e.Name != metric {
			continue
		}
		resp.Points = append(resp.Points, timePointDTO{Timestamp: e.Timestamp, Value: e.Value})
	}
	sort.Slice(resp.Points, func(i, j int) bool { return resp.Points[i].Timestamp.Before(resp.Points[j].Timestamp) })

	resp.Trend, resp.Slope = computeTrend(resp.Points)
	if len(resp.Points) > 0 {
		f := resp.Points[0].Value
		l := resp.Points[len(resp.Points)-1].Value
		resp.First, resp.Last = &f, &l
		if f != 0 {
			cp := (l - f) / f * 100
			resp.ChangePct = &cp
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// computeTrend 简单 OLS slope; 指标/度量不同方向语义不同, 这里返回通用判定 (up/down)。
func computeTrend(points []timePointDTO) (trend string, slope float64) {
	n := len(points)
	if n < 3 {
		return "insufficient", 0
	}
	var sumX, sumY, sumXY, sumX2 float64
	t0 := points[0].Timestamp.Unix()
	for _, p := range points {
		x := float64(p.Timestamp.Unix() - t0)
		sumX += x
		sumY += p.Value
		sumXY += x * p.Value
		sumX2 += x * x
	}
	fn := float64(n)
	denom := fn*sumX2 - sumX*sumX
	if denom == 0 {
		return "stable", 0
	}
	slope = (fn*sumXY - sumX*sumY) / denom
	meanY := sumY / fn
	if meanY == 0 {
		if slope > 0 {
			trend = "improving"
		} else if slope < 0 {
			trend = "degrading"
		} else {
			trend = "stable"
		}
		return
	}
	// 相对斜率: 每秒变化 / 均值 * 3600 (每小时变化率)
	norm := slope / meanY * 3600
	if norm > 0.01 {
		trend = "improving"
	} else if norm < -0.01 {
		trend = "degrading"
	} else {
		trend = "stable"
	}
	return
}

// =====================================================================
// /api/actions/{kind}/{target}  动作接口 (POST)
//    kind: cron | team
//    cron actions: enable | disable | trigger | remove
//    team actions: stop | restart | delete
// 由于 dashboard 只读原则: 动作只对磁盘 JSON 做标记, 真正调度由消费方处理。
// 消费方 = 注入的 ActionSink (通常是 agent.FileQueueTaskService, 见 SetActionSink);
// 未注入时本接口如实回报"不会被自动执行", 不再谎称"等待主进程消费"。
// =====================================================================

type actionResp struct {
	OK       bool   `json:"ok"`
	Queued   bool   `json:"queued"`
	Message  string `json:"message,omitempty"`
	Hint     string `json:"hint,omitempty"`
	ActionID string `json:"actionId,omitempty"`
	// RunID 仅 harness-evo 转译路径回填: 进化运行的 id (webapp 据此把
	// workflow_runs.team_name 记成 harness-evo:<runId> 并走进化轮询)。
	RunID string `json:"runId,omitempty"`
	// Consumed/TaskID/Status 是消费方回填的真凭实据 (design/01 §4.12)。
	// 历史上本接口一律回 "动作已排队, 等待 claude-go 主进程消费", 而全仓根本没有
	// 消费方 —— 那是假承诺。现在: 有消费方就回真实结果, 没有就明说没有。
	Consumed bool   `json:"consumed"`
	TaskID   string `json:"taskId,omitempty"`
	Status   string `json:"status,omitempty"` // accepted | done | failed | unsupported | pending
}

// ActionSink 动作队列的消费方 (由主进程注入, 通常是 *agent.FileQueueTaskService)。
//
// 为什么用包级注入而不是加 Config 字段: dashboard.Config 在 server.go, 本轮不改那个文件;
// 而且消费方是"进程级唯一"的 (同一个 stateDir 只应有一个消费者认领动作), 包级变量语义正好。
type ActionSink interface {
	ConsumeActions(ctx context.Context) (agent.ActionConsumeStats, error)
}

var (
	actionSinkMu sync.RWMutex
	actionSink   ActionSink
)

// SetActionSink 注册/注销 (传 nil) 动作队列消费方。
// 接线点: 主进程 (cmd/claude-go 或 pkg/feishu 启动 dashboard 处) 构造
// agent.NewFileQueueTaskService({ActionsDir: <stateDir>/.dashboard/actions, Runner: agent.NewTeamRunner(mgr)})
// 后调用本函数。未注册时接口如实回报"本进程无消费方"。
func SetActionSink(s ActionSink) {
	actionSinkMu.Lock()
	actionSink = s
	actionSinkMu.Unlock()
}

// currentActionSink 返回当前注册的动作队列消费方; 未注册时返回 nil。
func currentActionSink() ActionSink {
	actionSinkMu.RLock()
	defer actionSinkMu.RUnlock()
	return actionSink
}

// actionSinkOwns 报告"这条动作应由队列消费方独占执行"。
//
// 为什么需要它: handleAction 先把动作写进队列, 再在 switch 里**直接**调一次
// s.cfg.TeamAction, 最后又 drainQueuedAction 让消费方消费一次 —— 于是注册了消费方
// 之后, 同一条动作走了两条路。真集群 E2E 里的表现是回包自相矛盾:
//
//	{"message":"动作已被 TaskService 消费, 任务 t-... 已提交",
//	 "hint":"操作失败: 团队 \"e2e-real\" 正在执行中"}
//
// 观察到的后果被"团队正在执行中"这道守卫挡住了, 没造成真的双跑; 但任务档案的归因
// 会错(档案说是 TaskService 起的, 实际是直接路径起的), 而对**没有**这类守卫的动作
// 就是实打实执行两次。
//
// 消费方的 ActionExecutor 委托的正是同一个 TeamAction, 所以让路是**无损**的:
// team.run/restart/resume/refine/stop/pause 由 Runner 跑, 其余经 ActionExecutor
// 回到 TeamAction —— 两条路的终点相同, 只保留经队列那条即可(它还顺带留了档案)。
//
// 未注册消费方时一律返回 false, 直接执行路径行为一字不变(向后兼容)。
func actionSinkOwns(kind, action string) bool {
	if currentActionSink() == nil {
		return false
	}
	switch kind {
	case "team", "swarm":
		return true
	}
	_ = action
	return false
}

// handleHarnessEvoActionCreate team/create + workflow=harness-evo 的就地转译:
// 不起团队, 直接触发 pkg/harnesspro 进化运行 (见 harness_evo_handlers.go)。
// 参数优先级: payload 显式键 > objective 里的 JSON > 冒烟默认
// (epochs=1 k=2 train=4 model=opencode:deepseek-v4.1-flash —— e2e 实测档)。
func (s *Server) handleHarnessEvoActionCreate(w http.ResponseWriter, payload map[string]interface{}) {
	params := harnessEvoParams{
		Model:       "opencode:deepseek-v4.1-flash",
		Epochs:      1,
		K:           2,
		TrainN:      4,
		TimeoutMin:  45,
		MaxParallel: 4,
	}
	num := func(key string, dst *int) {
		if v, ok := payload[key]; ok {
			switch t := v.(type) {
			case float64:
				*dst = int(t)
			case string:
				if n, err := strconv.Atoi(strings.TrimSpace(t)); err == nil {
					*dst = n
				}
			}
		}
	}
	num("epochs", &params.Epochs)
	num("k", &params.K)
	num("train", &params.TrainN)
	num("timeout_min", &params.TimeoutMin)
	num("max_parallel", &params.MaxParallel)
	if v, _ := payload["model"].(string); strings.TrimSpace(v) != "" {
		params.Model = strings.TrimSpace(v)
	}
	if v, _ := payload["tiers"].(string); strings.TrimSpace(v) != "" {
		params.Tiers = strings.TrimSpace(v)
	}
	if v, ok := payload["resume"].(bool); ok {
		params.Resume = v
	}
	// 自定义任务池 / 基座 harness (webapp 表单 JSON 模式携带; 数组经 JSON round-trip 解析)。
	if v, ok := payload["pool"]; ok && v != nil {
		pool, err := parseHarnessEvoPool(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		params.Pool = pool
	}
	if v, _ := payload["h0"].(string); strings.TrimSpace(v) != "" {
		params.H0 = strings.TrimSpace(v)
	}
	if v, _ := payload["taskset"].(string); strings.TrimSpace(v) != "" {
		params.TaskSet = strings.TrimSpace(v)
	}
	// objective 为 JSON 对象时, 显式键缺的从这里补 (不覆盖已显式给出的)。
	if obj, _ := payload["objective"].(string); strings.HasPrefix(strings.TrimSpace(obj), "{") {
		var overlay map[string]interface{}
		if json.Unmarshal([]byte(obj), &overlay) == nil {
			if params.Epochs == 1 {
				num2 := func(key string, dst *int) {
					if v, ok := overlay[key]; ok {
						if f, ok := v.(float64); ok {
							*dst = int(f)
						}
					}
				}
				num2("epochs", &params.Epochs)
				num2("k", &params.K)
				num2("train", &params.TrainN)
				if params.Model == "opencode:deepseek-v4.1-flash" {
					if m, ok := overlay["model"].(string); ok && strings.TrimSpace(m) != "" {
						params.Model = strings.TrimSpace(m)
					}
				}
			}
		}
		// pool/h0: 显式 payload 键未给才从 objective JSON 补 (不受默认档守卫影响)。
		if params.Pool == nil {
			if v, ok := overlay["pool"]; ok && v != nil {
				pool, err := parseHarnessEvoPool(v)
				if err != nil {
					writeError(w, http.StatusBadRequest, err)
					return
				}
				params.Pool = pool
			}
		}
		if params.H0 == "" {
			if h, ok := overlay["h0"].(string); ok && strings.TrimSpace(h) != "" {
				params.H0 = strings.TrimSpace(h)
			}
		}
		if params.TaskSet == "" {
			if ts, ok := overlay["taskset"].(string); ok && strings.TrimSpace(ts) != "" {
				params.TaskSet = strings.TrimSpace(ts)
			}
		}
	}

	mgr := sharedHarnessEvoManager(s.cfg.StateDir)
	run, err := mgr.start(params)
	if err != nil {
		writeError(w, http.StatusConflict, fmt.Errorf("%v", err))
		return
	}
	writeJSON(w, http.StatusOK, actionResp{
		OK:      true,
		Message: fmt.Sprintf("harness-evo 进化运行已启动 (%s)", run.ID),
		Hint: fmt.Sprintf("epochs=%d k=%d train=%d model=%s workdir=%s",
			run.Params.Epochs, run.Params.K, run.Params.TrainN, run.Params.Model, run.Workdir),
		RunID: run.ID,
	})
}

// drainQueuedAction 让消费方立刻消费一轮, 并回读该动作文件拿到真实结果。
//
// 为什么回读文件而不是信 ConsumeActions 的统计: 统计是聚合值, 同一轮可能消费了别人
// 排队的动作。只有动作文件里的 status/taskId 才是"这一条"的结论。
func drainQueuedAction(ctx context.Context, queueDir, actionID string) (status, taskID string) {
	sink := currentActionSink()
	if sink == nil {
		return "", ""
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := sink.ConsumeActions(cctx); err != nil {
		return "", ""
	}
	b, err := os.ReadFile(filepath.Join(queueDir, actionID+".json"))
	if err != nil {
		return "", ""
	}
	var rec struct {
		Status string `json:"status"`
		TaskID string `json:"taskId"`
	}
	if json.Unmarshal(b, &rec) != nil {
		return "", ""
	}
	return rec.Status, rec.TaskID
}

// handleAction POST /api/actions/{kind}/{action}/{target}: 面板动作的统一入口。
//
// 路径分三段 (kind/action/target), 可选 JSON body 补充参数。注册了消费方时, 团队类动作
// 让路给队列独占执行 (见 actionSinkOwns); 未注册时保持直接执行的旧行为。
func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("POST required"))
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/actions/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) < 3 {
		writeError(w, http.StatusBadRequest,
			fmt.Errorf("path must be /api/actions/{kind}/{action}/{target}"))
		return
	}
	kind, action, target := parts[0], parts[1], parts[2]
	if kind == "" || action == "" || target == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("empty kind/action/target"))
		return
	}

	// 支持可选 JSON payload: {workflow, objective, lang, analysts, rounds, ...}
	//
	// 上限曾经是 64 KiB, 且读取时用 LimitReader 静默截断、Unmarshal 错误直接丢弃:
	// 方案规划把带证据包的 objective (中文 UTF-8, 常超 64 KiB) 发进来时, JSON 被截成
	// 半截 → payload 为 nil → 团队按空目标创建失败, 而调用方拿到的是 200。那条链
	// 上"没检索仓库"的假象查了很久才定位到这里。现在上限抬到 1 MiB, 超限与非法
	// JSON 都显式报错, 不再让"动作已受理"掩盖载荷丢失。
	const maxActionBody = 1 << 20
	var payload map[string]interface{}
	if r.Body != nil {
		defer r.Body.Close()
		body, err := io.ReadAll(io.LimitReader(r.Body, maxActionBody+1))
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("read action body: %w", err))
			return
		}
		if len(body) > maxActionBody {
			writeError(w, http.StatusRequestEntityTooLarge,
				fmt.Errorf("action body exceeds %d bytes", maxActionBody))
			return
		}
		if len(body) > 0 {
			if err := json.Unmarshal(body, &payload); err != nil {
				writeError(w, http.StatusBadRequest, fmt.Errorf("invalid action JSON body: %w", err))
				return
			}
		}
	}

	// harness-evo 是**专用进化引擎运行时** (pkg/harnesspro 编排器 + pkg/graph DAG),
	// 不是 agent 团队舞台 —— workflow=harness-evo 的 team.create 在这里就地转译成
	// 进化运行触发, 绝不落团队队列 (否则消费方会按装饰性 stages 起一个假进化团队)。
	// webapp 因此与普通工作流共用一条 team/create 触发路径, 从 runId 认出进化运行。
	if kind == "team" && action == "create" {
		if wf, _ := payload["workflow"].(string); wf == "harness-evo" {
			s.handleHarnessEvoActionCreate(w, payload)
			return
		}
		// repo-cartographer 的真实运行时是 webapp 后端在**宿主侧** spawn 资产
		// bin/run_agent.py (k8s pod 摸不到宿主只读 checkout), 不存在于 dashboard
		// 进程内。这里拒落团队队列 —— 否则会按装饰性 stages (gate 节点) 起一个
		// 假制图团队, 而且图执行器的 gate 根本没有"执行外部命令"的能力。
		if wf, _ := payload["workflow"].(string); wf == "repo-cartographer" {
			writeError(w, http.StatusConflict, fmt.Errorf("repo-cartographer 由 webapp 宿主侧专用运行时执行 (POST /api/workflows/run), 不经团队队列"))
			return
		}
	}

	actionID := fmt.Sprintf("%s-%s-%s-%d", kind, action, target, time.Now().UnixMilli())
	rec := map[string]interface{}{
		"id":        actionID,
		"kind":      kind,
		"action":    action,
		"target":    target,
		"status":    "pending",
		"requested": time.Now().Format(time.RFC3339),
		// 来源 APP 随动作落盘：动作的消费方在异步队列里跑，那时请求 ctx 早不在了，
		// 不落盘 app，消费时任务档案就退回 unknown（同 ActionRecord.App 的理由）。
		"app":    types.AppFromContext(r.Context()),
		"appRef": types.AppRefFromContext(r.Context()),
		"source": "dashboard",
	}
	if payload != nil {
		rec["payload"] = payload
	}
	queueDir := filepath.Join(s.cfg.StateDir, ".dashboard", "actions")
	_ = os.MkdirAll(queueDir, 0o755)
	fpath := filepath.Join(queueDir, actionID+".json")
	b, _ := json.MarshalIndent(rec, "", "  ")
	if err := os.WriteFile(fpath, b, 0o644); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("queue action: %w", err))
		return
	}

	// 对某些 action 我们直接执行 (无副作用的开关切换): cron enable/disable/pause/resume
	immediate := ""
	hint := ""
	switch kind + "." + action {
	case "cron.enable", "cron.disable", "cron.pause", "cron.resume":
		if err := s.toggleCron(target, action); err == nil {
			immediate = fmt.Sprintf("cron %s=%s 已写入磁盘", target, action)
		}
	case "cron.create":
		if payload == nil {
			payload = map[string]interface{}{}
		}
		if _, ok := payload["id"]; !ok && target != "" && target != "new" {
			payload["id"] = target
		}
		if newID, err := s.cronCreate(payload); err == nil {
			immediate = fmt.Sprintf("cron %s 已创建", newID)
			rec["payload"] = payload
			hint = "提示: 若主进程 (feishu bot / daemon) 未在运行, 新建任务只落盘、不调度。"
		} else {
			hint = "创建失败: " + err.Error()
		}
	case "cron.update", "cron.edit":
		if err := s.cronUpdate(target, payload); err == nil {
			immediate = fmt.Sprintf("cron %s 已更新", target)
		} else {
			hint = "更新失败: " + err.Error()
		}
	case "cron.delete", "cron.remove":
		if err := s.cronDelete(target); err == nil {
			immediate = fmt.Sprintf("cron %s 已删除", target)
		} else {
			hint = "删除失败: " + err.Error()
		}
	case "cron.trigger":
		hint = "已排队立即触发, 需要主进程消费 (feishu bot / daemon) 才能真正运行。"
	case "team.create":
		if im, h, ok := s.forwardActionToControl(r, kind, action, target, payload); ok {
			immediate, hint = im, h
		} else if s.cfg.TeamAction != nil && !actionSinkOwns(kind, action) {
			if err := s.cfg.TeamAction(action, target, payload); err != nil {
				hint = fmt.Sprintf("操作失败: %v", err)
			} else {
				immediate = fmt.Sprintf("团队 %s 已创建", target)
			}
		} else {
			// 为 team.create 给出可在 terminal 直接粘贴的 CLI 命令, 便于主进程 (chat/feishu) 消费或用户手动执行。
			if payload != nil {
				wf, _ := payload["workflow"].(string)
				obj, _ := payload["objective"].(string)
				lang, _ := payload["lang"].(string)
				if wf != "" {
					cmd := fmt.Sprintf("claude-go team create %s %s %q", target, wf, obj)
					if lang != "" {
						cmd += " --lang " + lang
					}
					hint = "若无主进程消费, 可手动运行: " + cmd
				}
			}
		}
	case "team.run":
		if im, h, ok := s.forwardActionToControl(r, kind, action, target, payload); ok {
			immediate, hint = im, h
		} else if s.cfg.TeamAction != nil && !actionSinkOwns(kind, action) {
			if err := s.cfg.TeamAction(action, target, payload); err != nil {
				hint = fmt.Sprintf("操作失败: %v", err)
			} else {
				immediate = fmt.Sprintf("团队 %s 已开始运行", target)
			}
		} else {
			hint = "无主进程消费, 可手动运行: claude-go run \"/team run " + target + " <目标描述>\""
		}
	case "swarm.create", "swarm.predict":
		if payload != nil {
			obj, _ := payload["objective"].(string)
			if obj != "" {
				hint = fmt.Sprintf("若无主进程消费, 可手动运行: claude-go swarm predict %q", obj)
			}
		}
	case "swarm.simulate":
		if payload == nil {
			payload = map[string]interface{}{}
		}
		mode, _ := payload["mode"].(string)
		obj, _ := payload["objective"].(string)
		if obj == "" {
			if sc, ok := payload["scenario"].(string); ok {
				obj = sc
				payload["objective"] = sc
			}
		}
		if mode == "" {
			mode = "social"
			payload["mode"] = mode
		}
		hint = fmt.Sprintf("已排队 swarm.simulate: mode=%s objective=%q. 主进程可调用 swarm_intel.Engine.Simulate(ctx, cfg) 消费。",
			mode, obj)
	case "team.stop", "team.restart", "team.delete", "team.resume", "team.refine", "team.fork":
		if s.cfg.TeamAction != nil && !actionSinkOwns(kind, action) {
			if err := s.cfg.TeamAction(action, target, payload); err != nil {
				hint = fmt.Sprintf("操作失败: %v", err)
			} else {
				immediate = fmt.Sprintf("团队 %s 已执行 %s", target, action)
			}
		} else if im, h, ok := s.forwardActionToControl(r, kind, action, target, payload); ok {
			immediate, hint = im, h
		} else {
			hint = "无主进程消费, 请通过飞书发送 /team stop " + target
		}
	}
	// 已在本函数内直接执行完的动作 (cron 开关/增删改等): 把队列记录标成 done,
	// 否则它会永远以 pending 躺在目录里, 还会被消费方当成待办再处理一遍。
	if immediate != "" {
		rec["status"] = agent.ActionStatusDone
		rec["consumedAt"] = time.Now().Format(time.RFC3339)
		rec["result"] = immediate
		if nb, err := json.MarshalIndent(rec, "", "  "); err == nil {
			_ = os.WriteFile(fpath, nb, 0o644)
		}
	}

	// 交给消费方 (若已注入) 并回读真实结果。
	status, taskID := drainQueuedAction(r.Context(), queueDir, actionID)
	// consumed 只在动作**真被处理**时为真: unsupported/failed 是"看过了但没做成",
	// 谎报 consumed=true 会让前端以为已经生效, 那就又变成一次假承诺。
	consumed := status == agent.ActionStatusAccepted || status == agent.ActionStatusDone
	stillQueued := status == "" || status == agent.ActionStatusPending

	// 上面各 case 里的 hint 多是"无主进程消费, 可手动运行 ..."。动作真被消费掉之后
	// 这类提示就是错的 (会让用户以为还得自己敲命令), 直接撤掉。
	if consumed && strings.Contains(hint, "主进程消费") {
		hint = ""
	}

	msg := immediate
	if msg == "" {
		switch {
		case status == agent.ActionStatusAccepted && taskID != "":
			msg = fmt.Sprintf("动作已被 TaskService 消费, 任务 %s 已提交", taskID)
		case status == agent.ActionStatusDone:
			msg = "动作已被消费方执行"
		case status == agent.ActionStatusFailed:
			msg = "消费方执行失败, 详见动作记录 " + actionID + ".json"
		case status == agent.ActionStatusUnsupported:
			msg = "动作已落盘, 但消费方没有执行该动作的能力 (需注入 ActionExecutor)"
		case currentActionSink() == nil:
			// 诚实版: 本进程没有消费方, 记录只是落盘, 不会自动执行。
			msg = "动作已落盘 (.claude-go/.dashboard/actions/), 但本进程未注册消费方 —— 不会被自动执行"
			if hint == "" {
				hint = "接线: 主进程调用 dashboard.SetActionSink(agent.NewFileQueueTaskService(...)) 后本动作即可被消费"
			}
		default:
			msg = "动作已排队, 等待消费方处理 (.claude-go/.dashboard/actions/)"
		}
	}

	writeJSON(w, http.StatusOK, actionResp{
		OK:       true,
		Queued:   immediate == "" && stillQueued,
		Message:  msg,
		Hint:     hint,
		ActionID: actionID,
		Consumed: consumed || immediate != "",
		TaskID:   taskID,
		Status:   firstNonEmpty(status, agent.ActionStatusPending),
	})
}

// toggleCron 就地改写 cron_jobs.json 里某个作业的启用状态 (enable/resume ↔ active, disable/pause ↔ paused)。
// 作业 ID 不存在时报错而非静默成功; 落盘是整文件重写 (无锁, 与主进程并发写有覆盖风险)。
func (s *Server) toggleCron(id, action string) error {
	path := s.provider.pathIn("cron", "cron_jobs.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var arr []map[string]interface{}
	if err := json.Unmarshal(b, &arr); err != nil {
		return err
	}
	changed := false
	for i, j := range arr {
		jobID, _ := j["id"].(string)
		if fmt.Sprintf("%v", j["id"]) == id || jobID == id {
			switch action {
			case "enable", "resume":
				j["status"] = "active"
				j["enabled"] = true
			case "disable", "pause":
				j["status"] = "paused"
				j["enabled"] = false
			}
			arr[i] = j
			changed = true
		}
	}
	if !changed {
		return fmt.Errorf("cron %s not found", id)
	}
	newB, _ := json.MarshalIndent(arr, "", "  ")
	return os.WriteFile(path, newB, 0o644)
}

// firstNonEmpty 返回第一个非空白字符串; 全空则返回空串。
func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// =====================================================================
// /api/dreaming/diagnosis  -> 给出 Dreaming 为什么没跑的诊断
// =====================================================================

type dreamingDiagnosisResp struct {
	EnabledInConfig bool     `json:"enabledInConfig"`
	DreamerWired    bool     `json:"dreamerWired"` // CLI main.go 是否接入了 Dreamer
	LastDreamAt     string   `json:"lastDreamAt,omitempty"`
	SessionsAccum   int      `json:"sessionsAccum"`
	MemoryDirExists bool     `json:"memoryDirExists"`
	DreamLogCount   int      `json:"dreamLogCount"`
	Reasons         []string `json:"reasons"`
	Recommendations []string `json:"recommendations"`
}

// handleDreamingDiagnosis GET /api/dreaming/diagnosis: 逐项排查 Dreaming 为何没产出
// (CLI 是否接线 / memory 目录 / dream 文件数 / 配置开关), 并给出对应的修复建议。
func (s *Server) handleDreamingDiagnosis(w http.ResponseWriter, r *http.Request) {
	resp := dreamingDiagnosisResp{}
	// 诊断 1: CLI 是否接入
	if data, err := os.ReadFile(filepath.Join(pickGoRoot(s.cfg.StateDir), "cmd", "claude-go", "main.go")); err == nil {
		resp.DreamerWired = strings.Contains(string(data), "dreaming.NewDreamer(")
	}
	// 诊断 2: memory 目录
	memDir := s.provider.pathIn("memory")
	if info, err := os.Stat(memDir); err == nil && info.IsDir() {
		resp.MemoryDirExists = true
	}
	// dream log 数量
	if entries, err := os.ReadDir(filepath.Join(memDir, "dreaming")); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".md") || strings.HasSuffix(e.Name(), ".json") {
				resp.DreamLogCount++
			}
		}
	}
	// 合成诊断
	if !resp.DreamerWired {
		resp.Reasons = append(resp.Reasons,
			"CLI 主入口 (cmd/claude-go/main.go) 未实例化 dreaming.NewDreamer(), 因此 AfterQuery 钩子永远不会触发。")
		resp.Recommendations = append(resp.Recommendations,
			"在 main.go 中构造 Dreamer 并将其注入 Session/Agent 生命周期 (参考 pkg/feishu/bot.go:533 的用法)。",
			"将 Dreamer.SetAPIClient/SetConsolidateFn 挂到全局, 并在每轮 Claude 查询完成后调用 dreamer.AfterQuery(ctx)。",
		)
	}
	if !resp.MemoryDirExists {
		resp.Reasons = append(resp.Reasons, ".claude-go/memory 目录不存在, Dreaming 无法产出整理文件。")
		resp.Recommendations = append(resp.Recommendations,
			"启动 claude-go CLI 一次让 basedir 初始化, 或手动 mkdir .claude-go/memory/dreaming。")
	}
	if resp.DreamerWired && resp.DreamLogCount == 0 {
		resp.Reasons = append(resp.Reasons,
			"尚未达到 DreamConfig.MinSessions 阈值, 或距上次 dream 不足 MinHours。")
		resp.Recommendations = append(resp.Recommendations,
			"在配置中临时降低 dreaming.minSessions 或使用 ForceDream 手动触发一次验证。")
	}
	writeJSON(w, http.StatusOK, resp)
}

// pickGoRoot 尝试从 stateDir 回溯出 repo 根 (含 cmd/claude-go/main.go)
func pickGoRoot(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	// stateDir 通常是 .../<project>/.claude-go , 往上走到 <project>, 再找 cmd/claude-go
	p := stateDir
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(p, "cmd", "claude-go", "main.go")
		if _, err := os.Stat(candidate); err == nil {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	return ""
}

// ============ small utils ============

// truncateString 按**字符** (rune) 数截断并补省略号, 避免把多字节字符切一半。
func truncateString(s string, max int) string {
	if len([]rune(s)) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max]) + "…"
}

// ensure strconv usage (linked here for consistency in case future handlers need it).
var _ = strconv.Itoa

// forwardActionToControl 把动作转发给控制面 (design/02 §3.5 "dashboard 全部改走控制面")。
//
// ok=false 表示"这里不该转发"(没配基址, 或本进程自己就有执行能力), 调用方继续走本地路径。
//
// ## 为什么需要它
//
// 独立部署的只读 dashboard 没有 TeamAction、也没有队列消费方, 于是 team.create/team.run
// 只会**落盘无人消费** —— 回包甚至提示用户"可手动运行 claude-go team create ..."。而
// team.stop/refine 那一组早就有转发。同一个面板上一半动作能生效一半不能, 且不能的那
// 一半连提示都在教用户绕过产品。
//
// ## 修掉一个潜在 bug: 不能复用 r.Body
//
// 原转发代码把 `r.Body` 直接交给转发请求, 但 handleAction 在更早处已经
// `io.ReadAll(io.LimitReader(r.Body, ...))` 把它读空了 —— **转发出去的请求体是空的**。
// team.stop 那组载荷通常为空所以没暴露; 换成 team.create 就是"工作流和目标全丢"。
// 这里改为把已解析的 payload 重新编码, 与本地路径拿到的是同一份数据。
//
// 本进程有执行能力时**不转发**: 那会把同一个动作在两个进程里各跑一次。
func (s *Server) forwardActionToControl(r *http.Request, kind, action, target string,
	payload map[string]interface{}) (immediate, hint string, ok bool) {
	base := s.botAPIBase()
	if base == "" {
		return "", "", false
	}
	// 本进程自己能执行 (挂在 bot 里的 dashboard) 就不该转发给自己 —— 那是个回环。
	if s.cfg.TeamAction != nil || currentActionSink() != nil {
		return "", "", false
	}

	body := []byte("{}")
	if payload != nil {
		if b, err := json.Marshal(payload); err == nil {
			body = b
		}
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, base+r.URL.Path, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Sprintf("转发失败: %v", err), true
	}
	req.Header.Set("Content-Type", "application/json")
	// 控制面启用 wiki.apiSecret 后, 不带 token 的转发会 401 (httpauth 保护 /api/)。
	if tok := s.botAPIToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Sprintf("转发到控制面失败: %v", err), true
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// 不谎报成功: 控制面拒了就如实说, 否则前端会以为已生效。
		return "", fmt.Sprintf("控制面返回 %s", resp.Status), true
	}
	var fwd actionResp
	if json.NewDecoder(resp.Body).Decode(&fwd) != nil {
		return fmt.Sprintf("%s.%s(%s) 已转发控制面", kind, action, target), "", true
	}
	return fwd.Message, fwd.Hint, true
}
