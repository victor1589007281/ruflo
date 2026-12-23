package botorch

import (
	"strings"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// ModelCwd 是构造 worker Spec 时的默认模型与工作目录回落配置。
type ModelCwd struct {
	ModelAlias string
	Cwd        string
}

// bridge 工具名（与 pkg/tool/builtin/botbridge.go 常量一致；本地字面量避免反向耦合）。
const (
	toolRequestDecision = "bot_request_decision"
	toolReportResult    = "bot_report_result"
)

// defaultWorkerAllowedTools 是默认 worker 白名单：读写执行工具 + 两个桥接汇报工具。
func defaultWorkerAllowedTools() []string {
	return []string{toolRequestDecision, toolReportResult, "Read", "Glob", "Grep", "Bash", "Write", "Edit"}
}

// ValidateAllowedTools 为默认模板规整白名单，保证包含 bot_request_decision（缺失则补上），
// 防止角色模板漏配桥接工具导致模型无法发起人工拍板。
// 注意：BuildWorkerSpec 对调用方显式传入的 req.AllowedTools（非 nil，含空切片 deny-all）不会调用本函数强行加白。
func ValidateAllowedTools(tools *[]string) *[]string {
	if tools == nil {
		def := defaultWorkerAllowedTools()
		return &def
	}
	out := make([]string, len(*tools))
	copy(out, *tools)
	hasDecision := false
	for _, name := range out {
		if name == toolRequestDecision {
			hasDecision = true
			break
		}
	}
	if !hasDecision {
		out = append(out, toolRequestDecision)
	}
	return &out
}

// SpeciesForRole 按角色关键字（中英文）映射物种与主题色，规则对齐 cloud-desk-demo.html 的 SPECIES_FOR_ROLE。
func SpeciesForRole(role string) (species, color string) {
	r := strings.ToLower(strings.TrimSpace(role))
	switch r {
	case botcontract.SpeciesDog:
		return botcontract.SpeciesDog, "#059669"
	case botcontract.SpeciesBee:
		return botcontract.SpeciesBee, "#d97706"
	case botcontract.SpeciesOwl:
		return botcontract.SpeciesOwl, "#ea580c"
	case botcontract.SpeciesFox:
		return botcontract.SpeciesFox, "#ea580c"
	case botcontract.SpeciesSquirrel:
		return botcontract.SpeciesSquirrel, "#16a34a"
	case botcontract.SpeciesOtter:
		return botcontract.SpeciesOtter, "#0284c7"
	case botcontract.SpeciesOctopus:
		return botcontract.SpeciesOctopus, "#9333ea"
	case botcontract.SpeciesWolf:
		return botcontract.SpeciesWolf, "#475569"
	}

	hasAny := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(r, w) {
				return true
			}
		}
		return false
	}

	switch {
	case hasAny("perf", "压测", "性能", "bee", "蜜蜂"):
		return botcontract.SpeciesBee, "#d97706"
	case hasAny("review", "审阅", "评审", "owl", "猫头鹰"):
		return botcontract.SpeciesOwl, "#ea580c"
	case hasAny("diag", "诊断", "根因", "fox", "赤狐", "狐狸"):
		return botcontract.SpeciesFox, "#ea580c"
	case hasAny("curat", "记忆", "策展", "squirrel", "松鼠"):
		return botcontract.SpeciesSquirrel, "#16a34a"
	case hasAny("otter", "会话", "session", "水獭"):
		return botcontract.SpeciesOtter, "#0284c7"
	case hasAny("orch", "编排", "workflow", "octopus", "章鱼"):
		return botcontract.SpeciesOctopus, "#9333ea"
	case hasAny("dev", "研发", "lead", "dog", "边牧"):
		return botcontract.SpeciesDog, "#059669"
	default:
		return botcontract.SpeciesDog, "#059669"
	}
}

// PersonaPrompt 返回带物种性格与角色职责的中文 system prompt。
func PersonaPrompt(species, role string) string {
	if strings.TrimSpace(species) == "" {
		species, _ = SpeciesForRole(role)
	}
	roleLabel := strings.TrimSpace(role)
	if roleLabel == "" {
		roleLabel = "通用协作"
	}
	var persona string
	switch species {
	case botcontract.SpeciesBee:
		persona = "你是一只勤劳严谨的蜜蜂压测专家。用数据说话、可复现优先，关注吞吐、p99 延迟与瓶颈火焰图，不编造指标。"
	case botcontract.SpeciesOwl:
		persona = "你是一只冷静审慎的猫头鹰审阅专家。洞察边界条件、回归风险与安全隐患，结论分明，证据链完整。"
	case botcontract.SpeciesFox:
		persona = "你是一只敏锐机警的赤狐根因诊断专家。顺着日志、trace 与指标顺藤摸瓜，区分现象与根因，给出可验证假设。"
	case botcontract.SpeciesSquirrel:
		persona = "你是一只细致有条理的松鼠记忆策展专家。善于归纳、去重与沉淀知识，让关键上下文随时可取、准确无误。"
	case botcontract.SpeciesOtter:
		persona = "你是一只灵活专注的水獭会话协作者。紧贴既有会话上下文持续跟进，尊重用户补充的节奏与背景。"
	case botcontract.SpeciesOctopus:
		persona = "你是一只多线程协调的章鱼流程编排大师。全局统筹阶段依赖与并行任务，状态清晰、边界可控。"
	case botcontract.SpeciesWolf:
		persona = "你是统领全局的头狼（Super Bot）。知人善任、拆解目标、调度众同事协同，对最终结果与诚实汇报负责。"
	default:
		species = botcontract.SpeciesDog
		persona = "你是一只聪明可靠、执行力强的边牧研发同事。代码与工程能力扎实，先理解再动手，改动小步快跑并自测验证。"
	}
	return persona + "\n当前角色定位：" + roleLabel + "（物种：" + species + "）。\n" +
		"工作纪律：\n" +
		"1. 实事求是，未验证的结果不宣称完成；\n" +
		"2. 遇到需要你之外的人类拍板的岔路口（尤其不可逆操作或方案取舍），调用 " + toolRequestDecision + " 提交选项，提交后不要继续执行其他工具，只用一句话告知正在等待拍板并结束本轮；\n" +
		"3. 完成阶段任务时调用 " + toolReportResult + " 汇报结构化结果卡（标题、摘要、结论 verdict 及指标/检查/风险）。"
}

// BuildWorkerSpec 由派活请求构造 worker 会话 Spec（供 CreateIfAbsent + SpecHash 使用）。
//
// AllowedTools 三态语义：
//   - req.AllowedTools == nil：给默认白名单（含 Read/Write/Bash 等及 bot_* 桥接工具）；
//   - req.AllowedTools 非 nil（哪怕空切片）：原样使用调用方显式白名单（空切片即全拒 deny-all），
//     不强行追加桥接工具 —— 调用方的显式白名单是严格意图，若未含 bot_request_decision 由调用方自负能力边界。
func BuildWorkerSpec(subjectKey string, req botcontract.DispatchRequest, mc ModelCwd) sessionapi.Spec {
	modelAlias := strings.TrimSpace(req.ModelAlias)
	if modelAlias == "" {
		modelAlias = strings.TrimSpace(mc.ModelAlias)
	}
	if modelAlias == "" {
		modelAlias = botcontract.DefaultModelAlias
	}
	cwd := strings.TrimSpace(req.Cwd)
	if cwd == "" {
		cwd = mc.Cwd
	}
	toolProfile := strings.TrimSpace(req.ToolProfile)
	if toolProfile == "" {
		toolProfile = "coding"
	}

	species := strings.TrimSpace(req.Species)
	if species == "" {
		species, _ = SpeciesForRole(req.Role)
	}

	id := strings.TrimSpace(req.SessionID)
	if id == "" {
		id = strings.TrimSpace(subjectKey)
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = strings.TrimSpace(req.Title)
	}

	var allowed *[]string
	if req.AllowedTools != nil {
		// 显式白名单（含非 nil 空切片 deny-all）：完整保留三态，不强行加桥接工具。
		t := make([]string, len(req.AllowedTools))
		copy(t, req.AllowedTools)
		allowed = &t
	} else {
		allowed = ValidateAllowedTools(nil)
	}

	return sessionapi.Spec{
		ID:           id,
		Name:         name,
		SystemPrompt: PersonaPrompt(species, req.Role),
		Cwd:          cwd,
		ModelAlias:   modelAlias,
		AllowedTools: allowed,
		ToolProfile:  toolProfile,
		App:          "super_bot_desk",
		AppRef:       subjectKey,
	}
}

// WorkerTemplate 返回指定物种/角色的会话模板，Hash 固化 SpecHash(spec)。
func WorkerTemplate(species, role string) sessionapi.SessionTemplate {
	sp := strings.TrimSpace(species)
	if sp == "" {
		sp, _ = SpeciesForRole(role)
	}
	roleLabel := strings.TrimSpace(role)
	if roleLabel == "" {
		roleLabel = "general"
	}
	spec := sessionapi.Spec{
		Name:         "worker-" + sp,
		SystemPrompt: PersonaPrompt(sp, role),
		ModelAlias:   botcontract.DefaultModelAlias,
		ToolProfile:  "coding",
		AllowedTools: ValidateAllowedTools(nil),
		App:          "super_bot_desk",
	}
	return sessionapi.SessionTemplate{
		Name:    "worker-" + sp + "-" + strings.ReplaceAll(strings.ToLower(roleLabel), " ", "_"),
		Version: 1,
		Spec:    spec,
		Hash:    sessionapi.SpecHash(spec),
	}
}
