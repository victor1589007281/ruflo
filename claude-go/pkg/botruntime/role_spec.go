package botruntime

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/agent"
	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
)

func newUUIDString() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 不可用时退回确定性 UUID（保持合法 UUID 形态）。
		return deterministicRcSessionID("fallback", fmt.Sprintf("%d", time.Now().UnixNano()))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func roleMetaFreshPolicy(m *roleMetaRow, isOneShot bool) bool {
	if isOneShot {
		return true
	}
	return m != nil && strings.TrimSpace(m.SessionPolicy) == "fresh_session"
}

// resolveRolePermMode 解析角色权限档：显式 reqPerm > 角色配置 cfgPerm > bypass。
// 注意默认不能是 dontAsk：dontAsk 会直接自动拒绝 Bash/Edit 等需审批工具，且该值一旦持久化到
// bot_role_meta 与 webapp sessions.perm_mode 就会自锁，导致定时/同事角色连只读 shell 命令都跑不了。
// bypass 与 claude-go pod 默认 permissionMode=bypass 及 webapp BOT_RC 默认一致，且同样永不卡在交互审批。
func resolveRolePermMode(reqPerm string, webappClaude bool, cfgPerm string) string {
	if p := strings.TrimSpace(reqPerm); p != "" {
		return p
	}
	if p := strings.TrimSpace(cfgPerm); p != "" {
		return p
	}
	_ = webappClaude
	return "bypass"
}

func mergeRoleAllowedTools(in []string) *[]string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, t := range in {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil
	}
	return &out
}

func resolveRoleToolProfile(allowedPtr *[]string) string {
	if allowedPtr != nil {
		for _, t := range *allowedPtr {
			if t == "WebSearch" || t == "WebFetch" {
				return "research"
			}
		}
	}
	return "coding"
}

// normalizeValidRoleToolProfile 把外部/持久化的档位字符串按白名单过滤。
// 非法值返回空串，由调用方按资产声明/职责/默认值重新解析；绝不把拼错的档位交给
// NormalizeToolProfile（那会静默落成没有 Read 工具的 chat 档）。
func normalizeValidRoleToolProfile(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" || !builtin.ValidToolProfile(builtin.ToolProfile(p)) {
		return ""
	}
	return p
}

// assetToolProfileForAgent 读取 active agent 资产声明的 tool-profile。
// 只在资产 active 且档位合法时返回；资产索引未装入或名称不匹配时返回空串。
func assetToolProfileForAgent(agentName string) string {
	name := strings.TrimSpace(agentName)
	if name == "" {
		return ""
	}
	a := agent.LookupAgentAsset(name)
	if a == nil || !a.IsActive() {
		return ""
	}
	return normalizeValidRoleToolProfile(a.Meta("tool-profile"))
}

// resolveEffectiveRoleToolProfile 决定固定角色最终生效的工具档位。
// 优先级：本次显式档位 > 本次显式联网白名单 > agent 资产声明（覆盖历史默认 coding）>
// 角色持久档位 > 持久白名单推断 > coding。
// 这样行研官资产声明的 research 能自愈历史 bot_role_meta 里的 coding，而显式派发
// 仍可覆盖；未绑定 agent 资产的进化官等其他角色不受影响。
func resolveEffectiveRoleToolProfile(explicitProfile string, explicitAllowed []string, agentName, inheritedProfile string, inheritedAllowed []string) string {
	if p := normalizeValidRoleToolProfile(explicitProfile); p != "" {
		return p
	}
	if len(explicitAllowed) > 0 {
		return resolveRoleToolProfile(mergeRoleAllowedTools(explicitAllowed))
	}
	inherited := normalizeValidRoleToolProfile(inheritedProfile)
	if ap := assetToolProfileForAgent(agentName); ap != "" && (inherited == "" || inherited == "coding") {
		return ap
	}
	if inherited != "" {
		return inherited
	}
	return resolveRoleToolProfile(mergeRoleAllowedTools(inheritedAllowed))
}

func buildRoleWorkerSpec(sessionID string, req botcontract.DispatchRequest, subjectKey, modelAlias, cwd string, freshSession, webappClaude bool) sessionapi.Spec {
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
	execField := "native"
	if webappClaude || strings.EqualFold(strings.TrimSpace(req.ExecutorType), "webapp_claude") {
		execField = "claude-cli"
	}
	sessionPolicy := strings.TrimSpace(req.SessionPolicy)
	if sessionPolicy == "" {
		sessionPolicy = "reuse_role_session"
	}
	roleKey := subjectKey
	if freshSession {
		sessionPolicy = "fresh_session"
		roleKey = ""
	}
	toolProfile := normalizeValidRoleToolProfile(req.ToolProfile)
	if toolProfile == "" {
		// 兜底：调用方未预先解析时，按 agent 资产声明/白名单/默认 coding 解析，
		// 避免拼错或空档位经 NormalizeToolProfile 静默落成 chat（无 Read/Web 工具）。
		toolProfile = resolveEffectiveRoleToolProfile("", req.AllowedTools, req.AgentName, "", nil)
	}
	allowedPtr := mergeRoleAllowedTools(req.AllowedTools)

	var prompt string
	if execField == "native" {
		agentHint := ""
		if strings.TrimSpace(req.AgentName) != "" {
			agentHint = fmt.Sprintf("（指定 agent 人设：%s）", strings.TrimSpace(req.AgentName))
		}
		prompt = fmt.Sprintf(`你是超级同事桌面的一名固定专家角色，角色为 %s，当前昵称 %s%s。
你运行在 webapp 的 claude-go native 执行器会话中（executionTrack=rc，remoteBackend=claude-go）。
工作方式：
1. 直接、自主地用你可用的工具完成任务（如配置了 WebSearch/WebFetch 可用来检索公开资料，可用 Read/Grep/Glob/Bash 查证代码与数据）。
2. 最终回复必须是**完整、可直接阅读的 Markdown 报告正文**，包含关键结论、依据/证据、风险与建议；不要把结论只留在工具调用里，也不要用中间过程旁白代替最终报告。
3. 推荐（非强制）把最终报告包成一个 JSON 对象输出：{"kind":"ready","summary":"一句话摘要","markdown":"完整 Markdown 正文"}；若受阻则 kind 用 "blocked" 并在 summary/markdown 中写明受阻原因与需要的信息。纯 Markdown 文本也可以，桌面会确定性地清洗并生成结果卡。
4. 若本环境没有 bot_report_result / bot_request_decision 桥接工具，不要反复尝试调用它们；需要人类补充信息或拍板时，直接在最终报告里写清问题与候选方案后结束本轮。`, role, name, agentHint)
	} else {
		prompt = fmt.Sprintf(`你是超级同事桌面的一名专家同事，角色为 %s，当前昵称 %s。
你运行在 webapp Remote Control 会话中（claude-cli 执行器，executionTrack=rc）。
工作方式：
1. 直接动手完成用户交办的任务，需要读代码/查资料/跑命令就用你的工具去完成。
2. 最终结论、关键证据、改动文件与验证结果请清楚写在**最终文本回复**（完整 Markdown）里——桌面会把最终回复清洗后作为报告展示。
3. 若需要人类拍板或补充信息，直接在回复里写明问题与候选方案并结束本轮等待答复。`, role, name)
	}
	// P1-5 如实写明运行预算, 不再宣称没有轮数上限；Budget 契约存在时按三态契约描述。
	budgetText := roleBudgetConstraintText(req.MaxTurns, req.TimeoutSec)
	if req.Budget != nil {
		budgetText = roleBudgetConstraintTextForBudget(req.Budget)
	}
	prompt += "\n运行预算约束：" + budgetText + "请在该预算内合理规划检索与工具调用，临近上限时优先输出完整报告。"

	spec := sessionapi.Spec{
		ID:             sessionID,
		Name:           name,
		SystemPrompt:   prompt,
		Cwd:            cwd,
		ModelAlias:     strings.TrimSpace(modelAlias),
		ToolProfile:    toolProfile,
		AllowedTools:   allowedPtr,
		Template:       BotRcTemplate,
		Backend:        "webapp-claude-go-rc",
		App:            "internal:botdesk-rc",
		AppRef:         subjectKey,
		ExecutionTrack: "rc",
		Executor:       execField,
		MaxTurns:       req.MaxTurns,
		MaxTokens:      req.MaxTokens,
		AgentName:      strings.TrimSpace(req.AgentName),
		RoleKey:        roleKey,
		SessionPolicy:  sessionPolicy,
	}
	if req.Budget != nil {
		spec.Budget = cloneBudgetContract(req.Budget)
		spec.MaxTurns = req.Budget.LegacyMaxTurns()
		spec.MaxTokens = req.Budget.LegacyMaxTokens()
	}
	return spec
}

// buildFixedRoleSpecFromMeta 按 bot_role_meta 重建固定角色 Spec，供空闲 nudge/自愈使用：
// 始终钉死 executionTrack=rc 与角色 executor，不复用同事 bunny 默认轨道。
func (r *Runtime) buildFixedRoleSpecFromMeta(sessionID string, sub botcontract.Subject, meta *roleMetaRow, subjectKey, cwd string) sessionapi.Spec {
	execType := ""
	if meta != nil {
		execType = strings.ToLower(strings.TrimSpace(meta.ExecutorType))
	}
	webappClaude := execType == "webapp_claude"
	req := botcontract.DispatchRequest{
		Species:      sub.Species,
		Name:         sub.Name,
		Role:         sub.Role,
		ExecutorType: execType,
	}
	modelAlias := ""
	if meta != nil {
		req.AgentName = meta.AgentName
		req.MaxTurns = meta.MaxTurns
		req.MaxTokens = meta.MaxTokens
		req.TimeoutSec = meta.TimeoutSec
		req.SessionPolicy = meta.SessionPolicy
		req.PermMode = meta.PermMode
		req.ToolProfile = meta.ToolProfile
		req.AllowedTools = append([]string(nil), meta.AllowedTools...)
		req.MaxTurnsUnlimited = meta.MaxTurnsUnlimited
		if meta.Budget != nil {
			req.Budget = cloneBudgetContract(meta.Budget)
		} else if meta.MaxTurnsUnlimited {
			if rb, err := looseFlatBudget(meta.MaxTurns, meta.TimeoutSec, meta.MaxTokens, true, budget.SourceRoleMeta); err == nil {
				req.Budget = rb
			}
		}
		modelAlias = strings.TrimSpace(meta.ModelAlias)
	}
	req.ToolProfile = resolveEffectiveRoleToolProfile("", nil, req.AgentName, req.ToolProfile, req.AllowedTools)
	spec := buildRoleWorkerSpec(sessionID, req, subjectKey, modelAlias, cwd, false, webappClaude)
	spec.PermissionMode = resolveRolePermMode(req.PermMode, webappClaude, r.cfg.PermissionMode)
	spec.AllowedTools = mergeRoleAllowedTools(req.AllowedTools)
	return spec
}

// roleBudgetConstraintText 按实际生效预算生成运行预算说明 (P1-5 提示词纠偏)。
// maxTurns > 0 时写明真实轮数上限; maxTurns <= 0 时如实说明按默认预算 (默认上限 40 轮) 执行。
func roleBudgetConstraintText(maxTurns, timeoutSec int) string {
	var s string
	if maxTurns > 0 {
		s = fmt.Sprintf("单次运行模型迭代上限为 %d 轮", maxTurns)
	} else {
		s = "单次运行未单独指定轮数上限，按执行器默认模型迭代预算执行（默认上限 40 轮）"
	}
	if timeoutSec > 0 {
		s += fmt.Sprintf("，单次运行超时时间为 %d 秒", timeoutSec)
	}
	return s + "。"
}

func mergeRoleMetaFromDispatch(m *roleMetaRow, req botcontract.DispatchRequest, spec sessionapi.Spec, sessionID, execType string, freshSession bool) {
	if execType == "" {
		if spec.Executor == "claude-cli" {
			execType = "webapp_claude"
		} else {
			execType = "claude_native"
		}
	}
	m.ExecutorType = execType
	if spec.AgentName != "" {
		m.AgentName = spec.AgentName
	}
	if !req.TurnBudgetOnly {
		if req.MaxTurns > 0 {
			m.MaxTurns = req.MaxTurns
		}
		if req.MaxTokens > 0 {
			m.MaxTokens = req.MaxTokens
		}
		// TimeoutSec 属于角色持久配置（由 UpdateRoleConfig / BindNativeRole 维护），
		// 单次派发的超时覆盖只影响当次 run，不覆写角色默认超时。
		m.SessionPolicy = spec.SessionPolicy
		if spec.ModelAlias != "" {
			m.ModelAlias = spec.ModelAlias
		}
	}
	m.PermMode = spec.PermissionMode
	m.ToolProfile = spec.ToolProfile
	if spec.AllowedTools != nil {
		m.AllowedTools = append([]string(nil), (*spec.AllowedTools)...)
	}
	if strings.TrimSpace(req.Cwd) != "" {
		m.Cwd = strings.TrimSpace(req.Cwd)
	}
	if !freshSession {
		if m.SessionID != "" && m.SessionID != sessionID {
			m.LegacySessionIDs = appendUniqueStr(m.LegacySessionIDs, m.SessionID)
		}
		m.SessionID = sessionID
	}
	m.LegacySessionIDs = appendUniqueStr(m.LegacySessionIDs)
	m.LegacySubjectKeys = appendUniqueStr(m.LegacySubjectKeys)
	m.UpdatedAt = nowStr()
}
