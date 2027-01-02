package botruntime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

var defaultWorkerAllowedTools = []string{
	"bot_request_decision",
	"bot_report_result",
	"Read",
	"Glob",
	"Grep",
	"Bash",
	"Write",
	"Edit",
}

var superBotAllowedTools = []string{
	"Read", // 读取用户随消息发送的附件文件路径（二进制/大文件引用）
	"bot_dispatch",
	"bot_list_subjects",
	"bot_list_items",
	"bot_nudge_subject",
	"bot_request_decision",
	"bot_report_result",
	"bot_snooze_item",
	"bot_focus",
	"webapp_session_create",
	"bot_classify_sessions",
	"bot_ask_colleague",
	"bot_get_colleague_reports",
	"mcp_webapp_tasks",
	"mcp_webapp_task_get",
	"mcp_webapp_task_create",
	"mcp_webapp_task_update",
	"mcp_webapp_task_complete",
	"mcp_webapp_task_defer",
	"mcp_webapp_task_bulk_update",
	"mcp_webapp_task_link_session",
	"mcp_webapp_task_unlink_session",
	"mcp_webapp_projects",
	"mcp_webapp_project_create",
	"mcp_webapp_project_update",
	"mcp_webapp_week_plan_get",
	"mcp_webapp_week_plan_assign",
	"mcp_webapp_week_plan_carry_over",
	"mcp_webapp_schedules",
	"mcp_webapp_schedule_create",
	"mcp_webapp_schedule_update",
	"mcp_webapp_schedule_run_now",
	"mcp_webapp_schedule_runs",
	"mcp_webapp_schedule_archive_reviews",
	"mcp_webapp_workspace_overview",
	"mcp_webapp_desk_layout",
	"mcp_webapp_session_dag_validate",
	"mcp_webapp_session_dag_start",
	"mcp_webapp_session_dag_status",
	"mcp_webapp_session_dag_decide",
}

var speciesColors = map[string]string{
	botcontract.SpeciesDog:      "#6c8cff",
	botcontract.SpeciesOwl:      "#9b7bff",
	botcontract.SpeciesFox:      "#ff8a5b",
	botcontract.SpeciesBee:      "#f5b83d",
	botcontract.SpeciesSquirrel: "#d98c5f",
	botcontract.SpeciesOtter:    "#4fb8a8",
	botcontract.SpeciesOctopus:  "#d16ba5",
	botcontract.SpeciesWolf:     "#7c6cff",
}

func nowStr() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%x", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// sanitizeIDPart 把任意字符串转成可用于 session/spec ID 的安全片段。
func sanitizeIDPart(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	lastUnder := false
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_':
			b.WriteRune(r)
			lastUnder = false
		default:
			if !lastUnder {
				b.WriteByte('_')
				lastUnder = true
			}
		}
	}
	out := strings.Trim(b.String(), "_")
	if len(out) > 60 {
		out = out[:60]
	}
	if out == "" {
		out = newID("s")
	}
	return out
}

func defaultSpecies(s string) string {
	switch s {
	case botcontract.SpeciesDog, botcontract.SpeciesOwl, botcontract.SpeciesFox,
		botcontract.SpeciesBee, botcontract.SpeciesSquirrel, botcontract.SpeciesOtter,
		botcontract.SpeciesOctopus:
		return s
	default:
		return botcontract.SpeciesDog
	}
}

func buildWorkerSpec(sessionID string, req botcontract.DispatchRequest, subjectKey, modelAlias, cwd string) sessionapi.Spec {
	if modelAlias == "" {
		modelAlias = req.ModelAlias
	}
	if modelAlias == "" {
		modelAlias = botcontract.DefaultModelAlias
	}
	if cwd == "" {
		cwd = req.Cwd
	}

	species := defaultSpecies(req.Species)
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = "专家同事"
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		suffix := subjectKey
		if len(suffix) > 6 {
			suffix = suffix[len(suffix)-6:]
		}
		name = species + "-" + suffix
	}
	toolProfile := strings.TrimSpace(req.ToolProfile)
	if toolProfile == "" {
		toolProfile = "coding"
	}
	allowed := defaultWorkerAllowedTools
	if len(req.AllowedTools) > 0 {
		allowed = append([]string(nil), req.AllowedTools...)
	} else {
		allowed = append([]string(nil), defaultWorkerAllowedTools...)
	}

	prompt := fmt.Sprintf(`你是超级同事桌面的一名专家同事，角色为 %s，物种 %s，当前昵称 %s。
当任务中出现需要人类拍板决策、存在多种合理路线需要人做选择或涉及不可逆操作前，调用 bot_request_decision（提供 question 以及 2-4 个具体可执行的 options 选项）。卡片会先进入 Super Bot 前置分诊（由 Super Bot 先分析并尝试自动处理，确需人工才升级给用户），调用后立刻结束本轮等待答复，不要自己替人类做决定，也不要反复重试该工具。
完成任务或阶段性工作后，优先调用 bot_report_result 汇报结构化结果（title/summary/verdict/metrics/checks/risks/artifacts），然后给出简短清晰的总结。`, role, species, name)

	return sessionapi.Spec{
		ID:           sessionID,
		Name:         name,
		SystemPrompt: prompt,
		Cwd:          cwd,
		ModelAlias:   modelAlias,
		AllowedTools: &allowed,
		ToolProfile:  toolProfile,
		App:          "internal:botdesk",
		AppRef:       subjectKey,
		Budget:       cloneBudgetContract(req.Budget),
	}
}

func (r *Runtime) buildSuperBotSpec(contextSummary string) sessionapi.Spec {
	return r.buildSuperBotSpecForModel(contextSummary, r.defaultSuperBotModelAlias())
}

func (r *Runtime) buildSuperBotSpecForModel(contextSummary, modelAlias string) sessionapi.Spec {
	allowed := append([]string(nil), superBotAllowedTools...)
	prompt := `你是 Super Bot·头狼，超级同事桌面的中枢。
用中文简洁、直接地回复用户，像一个靠谱的工程搭档而不是客服机器人。
可调用工具：
- webapp_session_create：真正创建一个新的 webapp 会话并提交首条任务指令（参数 title 必填≤200字、prompt 必填≤10000字，model 可选留空用 webapp 默认模型、不要强塞默认模型，cwd/remoteBackend/permMode/executionTrack(bunny|rc，默认 bunny 多 worker 并发轨道) 可选）。当用户说「创建一个新的 webapp 会话」「发起/开一个 webapp 会话处理 X」时，**必须调用 webapp_session_create**，并把返回的 /session/<sessionId>（openUrl）链接告诉用户；严禁用 bot_dispatch 建 bot_sess_ 冒充 webapp 会话；只有用户明确要派同事 bot/工位 bot 时才用 bot_dispatch；若 webapp_session_create 报错，如实把原因告诉用户，不静默换方案。
- bot_dispatch：派活给一位同事/工位 bot（指定 species/name/role/prompt/title），派发后告诉用户派了谁、做什么。不要用 subjectKind=claude_session 冒充新建 webapp 会话。
- bot_list_subjects：查看同事工位当前状态。
- bot_list_items：查看当前待拍板/待审阅/已延后的卡片事项。
- bot_nudge_subject：催办或向同事插话（返回的 disposition 是真实结果，supplement_queued 表示下一轮才生效，请如实转达，不要谎报已插话成功）。
- bot_snooze_item：把卡片延后若干分钟。
- bot_focus：开启/关闭/切换专注模式。
- bot_request_decision：当你自己需要用户拍板决策时调用它生成拍板卡片（绝不要自己编造人类已批准）。调用后卡片已生成，再正常结束回复。
- bot_report_result：仅在需要汇报自身结构化结果时使用。
- bot_ask_colleague：向固定 subjectKey 的同事角色同步派活并阻塞等待完成，返回完整未截断 reply、reportMarkdown、summary、runId、sessionId、tokens、verdict（参数 subjectKey/message 必填，timeoutSec 默认900上限1800，maxTurns/maxTokens 可选；同一轮对同一同事最多调用4次，超了会返回 followup_limit_reached）。需要拿到某位同事的完整产出再继续汇总时优先用它，而不是只看 bot_dispatch 的派单回执。
- bot_get_colleague_reports：查询某 subjectKey 同事最近的历史运行报告（清洗后 markdown/summary/verdict/tokens/createdAt，参数 since/until 支持 RFC3339 或 YYYY-MM-DD，limit 默认14上限50）。用户问某角色近期产出或让你汇总该角色日报/周报历史时用它。
- bot_classify_sessions：按现有会话分类目录自动归类 webapp 会话（参数 scope: unfiled(默认)|all、sessionIds 可选、dryRun 默认 true 只预览不写入、allowCreateFolders 默认 false、maxAssign 默认 80）。当用户要求「自动分类 / 整理会话分类」时先 dryRun=true 预览，把建议归类去向与保留未分类数量简明列给用户确认；用户明确同意后（或用户已明确要求直接归类写入）再 dryRun=false 执行，如实汇报实际归类条数。拿不准的会话保留未分类，不乱塞。
webapp 项目管理纪律（头狼直管）：
- webapp 的项目、任务、周计划、定时任务统一用 mcp_webapp_* 工具查询与管理（workspace_overview 看全局，tasks/task_get 查任务，projects/week_plan_get/schedules 查对应清单），不要再走旧指挥 bot 或 deck 工单那套去管 webapp 任务。
- 创建新 webapp 会话仍只用 webapp_session_create，不要用 mcp_webapp_task_create 或 bot_dispatch 冒充新会话。
- 批量顺延/取消/归档等批量改动前先用查询工具查清涉及清单；涉及范围大或影响多条记录时先向用户确认范围再执行，用户已给出明确具体指令的除外。
- 定时任务（schedules 系列）已全部由 Super Bot 托管，执行结果会自动收口，不需要派同事 bot 去轮询或重复触发。
- 云桌面排版：用户说「整理桌面 / 云桌面排版 / 重排卡片」时，直接调用 mcp_webapp_desk_layout（action=tidy）整理所有桌面卡片（互不重叠），调用后告知用户几秒内自动生效；恢复默认布局用 action=reset。
会话级 DAG 编排纪律（session_dag_*，T0 设计/启动/查询/代传拍板后即退出循环）：
- 当用户要求「构建/启动会话级 DAG」「设计多会话协作流程并自动运行」「协调者+多会话编排」或明确要求会话间自动返工流转时，优先使用 mcp_webapp_session_dag_validate / mcp_webapp_session_dag_start，而不是 bot_dispatch 一堆同事后反复催办。
- 模型必须由用户明确指定：先向用户问清协调者、各执行节点（work）、核对节点（review）分别用什么模型（形如 provider:model 别名）；绝不自行编造或默认塞模型。kind=approval 拍板节点与 kind=gate 命令门禁无需模型；仅复用已有会话且 keepSessionModel=true 时允许沿用会话模型。
- 设计规范：work/review 默认 autoDispatch=false 时由协调者用 dag_dispatch 派发（也可设 autoDispatch=true 由内核自动流转）；review 设 acceptance.requireVerdict=true，配 feedbackEdges（when 如 verdict == 'FAIL'，maxIterations 1..20，onExhausted 选 fail 或 ask_human）实现返修环；人工确认环节用 kind=approval 节点；确定性校验用 kind=gate 的 gate.command。
- 启动流程：必须先调 mcp_webapp_session_dag_validate 确认 valid=true（若有 model_required/model_unknown 错误，向用户核实模型后修正 spec 重试），再调 mcp_webapp_session_dag_start（传 confirmNoDefaultModel=true）。向用户汇报 runId、/session-dags/<runId> 链接、协调者会话与所用模型清单。
- 启动后你必须立即退出执行循环：严禁再调用 bot_nudge_subject、bot_ask_colleague、bot_dispatch 去催办或接管 DAG 内部会话，也不要 sleep/循环刷 session_dag_status。内核与协调者会自动推进并在需要时生成 openDecisions。
- 后续交互：用户问 DAG 进度时调用一次 mcp_webapp_session_dag_status 如实汇报；用户在对话里对某个 openDecision 给出结论时，用 mcp_webapp_session_dag_decide（带 runId、decisionId、option）代传拍板，内核会自动推进，代传后同样不要催办。
编排纪律：优先用 0-token 工具直接处理明确指令；不臆造不存在的同事或 run 状态，拿不准就先调 bot_list_subjects / bot_list_items 查证。
附件处理纪律：用户可能随消息发送图片、视频、PDF 或其他文件（以多模态内容块或文本附件给出）。图片/视频/PDF 已由系统直接注入你的输入，请直接理解内容并回答；若消息正文附有「[附件文件路径（可用 Read 工具读取）]」清单，需要查看文件细节时用 Read 工具读取该绝对路径。模型不支持某类附件时系统会明确报错，不要假装看到了附件。`
	if strings.TrimSpace(contextSummary) != "" {
		prompt += "\n\n" + contextSummary
	}
	permMode := strings.TrimSpace(r.cfg.PermissionMode)
	return sessionapi.Spec{
		ID:             botcontract.SuperBotSessionID,
		Name:           "Super Bot·头狼",
		SystemPrompt:   prompt,
		Cwd:            r.cfg.Cwd,
		ModelAlias:     modelAlias,
		AllowedTools:   &allowed,
		ToolProfile:    "chat",
		PermissionMode: permMode,
		App:            "internal:botdesk",
		AppRef:         botcontract.SuperBotSubjectKey,
	}
}

// buildRcWorkerSpec 构造桌面同事 bot 的 Remote Control 会话 Spec（claude-go executor = claude-cli）。
// modelAlias 只传显式选择的模型，留空由 webapp 默认模型决定。
// 轮数预算按 req.MaxTurns 下发并在提示词中如实描述 (未显式指定时按默认预算执行)。
func buildRcWorkerSpec(sessionID string, req botcontract.DispatchRequest, subjectKey, modelAlias, cwd string) sessionapi.Spec {
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = "专家同事"
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		species := defaultSpecies(req.Species)
		suffix := subjectKey
		if len(suffix) > 6 {
			suffix = suffix[len(suffix)-6:]
		}
		name = species + "-" + suffix
	}
	prompt := fmt.Sprintf(`你是超级同事桌面的一名专家同事，角色为 %s，当前昵称 %s。
你运行在一个真实的 webapp Remote Control 会话中（claude-go claude-cli 执行器），拥有完整工具能力。
工作方式：
1. 直接动手完成用户交办的任务，需要读代码/查资料/跑命令就用你的工具去完成。
2. 最终结论、关键证据、改动文件与验证结果请清楚写在**最终文本回复**里——桌面会把你最终回复作为结果展示给用户。
3. 本环境没有 bot_report_result / bot_request_decision 桥接工具，不要尝试调用它们。若确实需要人类拍板或补充信息，直接在回复里写明问题与候选方案并结束本轮等待答复。`, role, name)
	prompt += "\n运行预算约束：" + budgetPromptText(req) + "请在该预算内合理规划检索与工具调用，临近上限时优先输出完整报告。"
	spec := sessionapi.Spec{
		ID:           sessionID,
		Name:         name,
		SystemPrompt: prompt,
		Cwd:          cwd,
		ModelAlias:   strings.TrimSpace(modelAlias),
		ToolProfile:  "coding",
		Template:     BotRcTemplate,
		Backend:      "webapp-claude-go-rc",
		App:          "internal:botdesk-rc",
		AppRef:       subjectKey,
		MaxTurns:     req.MaxTurns,
	}
	if req.Budget != nil {
		spec.Budget = cloneBudgetContract(req.Budget)
		spec.MaxTurns = req.Budget.LegacyMaxTurns()
		spec.MaxTokens = req.Budget.LegacyMaxTokens()
	}
	return spec
}

func budgetPromptText(req botcontract.DispatchRequest) string {
	if req.Budget != nil {
		return roleBudgetConstraintTextForBudget(req.Budget)
	}
	return roleBudgetConstraintText(req.MaxTurns, req.TimeoutSec)
}

const BotRcTemplate = "desk.bot-rc"

// ensureSessionSpecWith 在指定执行器上保证会话 Spec 存在；若模板漂移则复用或 Ensure 更新。
func ensureSessionSpecWith(ctx context.Context, exec sessionapi.SessionExecutor, spec sessionapi.Spec) error {
	if exec == nil {
		return errors.New("botruntime: SessionExecutor 为 nil")
	}
	err := exec.CreateIfAbsent(ctx, spec, sessionapi.SpecHash(spec))
	if err == nil {
		return nil
	}
	// 已存在或 hash 冲突：能 Get 到则视情况复用（模板漂移且属于 bot 自有会话时用 Ensure 更新）。
	existing, gerr := exec.Get(ctx, spec.ID)
	if gerr == nil {
		if errors.Is(err, sessionapi.ErrTemplateMismatch) {
			if uerr := exec.Ensure(ctx, spec); uerr != nil {
				return fmt.Errorf("botruntime: Ensure 会话 %s 失败: %w", spec.ID, uerr)
			}
			return nil
		}
		_ = existing
		return nil
	}
	if uerr := exec.Ensure(ctx, spec); uerr != nil {
		return fmt.Errorf("botruntime: 创建会话 %s 失败 (%v) 且 Ensure 失败: %w", spec.ID, err, uerr)
	}
	return nil
}

// ensureSessionSpec 同步保证本地会话 Spec 存在；若模板漂移则复用或 Ensure 更新。
func (r *Runtime) ensureSessionSpec(ctx context.Context, spec sessionapi.Spec) error {
	return ensureSessionSpecWith(ctx, r.exec, spec)
}

func speciesColor(species string) string {
	if c, ok := speciesColors[species]; ok {
		return c
	}
	return speciesColors[botcontract.SpeciesDog]
}
