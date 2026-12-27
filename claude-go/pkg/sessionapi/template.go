package sessionapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
)

// SessionTemplate 是一个会话身份模板: 角色稳定, 实例按 scope 复用。
//
// Spec 的字段集与 HTTP 面完全一致 (不新增概念); Hash 是 SpecHash(tpl.Spec)
// 的固化值, 供 CAS 创建时做漂移检测。
type SessionTemplate struct {
	Name    string `json:"name"`
	Version int    `json:"version"`
	Spec    Spec   `json:"spec"`
	// Hash 是规范化 Spec (见 SpecHash) 的 sha256 (hex)。模板自身的 Name/Version
	// 不参与 hash; Spec.ID/Name 也不参与 (见 SpecHash 注释)。
	Hash string `json:"hash"`
}

// specHashInput 是 Spec 的规范化哈希投影。
//
// 覆盖所有"会导致引擎/行为漂移"的字段:
// SystemPrompt / Cwd / ModelAlias / ToolProfile / AllowedTools / MaxRunTokens / App / AppRef.
// ★ 刻意排除:
//   - ID: 实例身份 (同一模板可创建多个 scope 实例), 漂移判据不该把实例键算进去;
//   - Name: 展示名 (轨迹分组用), 不是行为配置。
//
// AllowedTools 用指针且**不带 omitempty**: nil 序列化成 null, &[] 序列化成 [],
// 于是"不限"与"全拒"在 hash 上必然不同。列表内部顺序不改变语义, 规范化时排序
// 后再序列化 (调用方原切片不被修改)。
//
// 结构体字段顺序固定, 因此 encoding/json 的输出逐字节稳定。
type specHashInput struct {
	SystemPrompt string    `json:"systemPrompt"`
	Cwd          string    `json:"cwd"`
	ModelAlias   string    `json:"modelAlias"`
	ToolProfile  string    `json:"toolProfile"`
	AllowedTools *[]string `json:"allowedTools"`
	MaxRunTokens int       `json:"maxRunTokens"`
	App          string    `json:"app"`
	AppRef       string    `json:"appRef"`
	// ★ 必须 omitempty: 空值不进入 JSON, 保证未声明 permissionMode 的旧 Spec hash 不变。
	PermissionMode string `json:"permissionMode,omitempty"`
	// SubagentApproval 影响子代理交互桥行为 (是否冒泡审批/提问), 必须参与漂移检测,
	// 否则 config PATCH 改它时 create_only 会误判同 hash 而跳过父 spec/worker 同步。
	SubagentApproval *bool `json:"subagentApproval,omitempty"`
}

// SpecHash 返回规范化 Spec 的 sha256 (小写 hex)。
//
// 稳定且可比较: 同配置不同实例 ID/展示名 → 同 hash; 任一漂移字段变化 → 不同 hash。
// 三态白名单保真: nil (不限) 与 &[] (全拒) 的 hash 不同。
func SpecHash(spec Spec) string {
	in := specHashInput{
		SystemPrompt:     spec.SystemPrompt,
		Cwd:              spec.Cwd,
		ModelAlias:       spec.ModelAlias,
		ToolProfile:      spec.ToolProfile,
		AllowedTools:     normalizeAllowedTools(spec.AllowedTools),
		MaxRunTokens:     spec.MaxRunTokens,
		App:              spec.App,
		AppRef:           spec.AppRef,
		PermissionMode:   spec.PermissionMode,
		SubagentApproval: spec.SubagentApproval,
	}
	raw, err := json.Marshal(in)
	if err != nil {
		// 全是字符串/整数/字符串切片, 结构上不会失败; 返回空串让调用方 fail-closed。
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// normalizeAllowedTools 拷贝并排序白名单, 保留 nil / 非 nil 空切片 的区别。
func normalizeAllowedTools(in *[]string) *[]string {
	if in == nil {
		return nil
	}
	out := make([]string, len(*in))
	copy(out, *in)
	sort.Strings(out)
	return &out
}

// CloneSpec 深拷贝 Spec 中的指针/切片字段，避免父子会话、worker 继承与模板之间共享可变状态。
func CloneSpec(s Spec) Spec { return cloneSpec(s) }

// cloneSpec 深拷贝 AllowedTools 指针内容, 防止模板/返回值之间共享可变切片。
func cloneSpec(s Spec) Spec {
	if s.AllowedTools != nil {
		cp := make([]string, len(*s.AllowedTools))
		copy(cp, *s.AllowedTools)
		s.AllowedTools = &cp
	}
	if s.SubagentApproval != nil {
		v := *s.SubagentApproval
		s.SubagentApproval = &v
	}
	if s.AutoPlan != nil {
		v := *s.AutoPlan
		s.AutoPlan = &v
	}
	s.Budget = cloneBudgetContract(s.Budget)
	return s
}

func cloneTemplate(t SessionTemplate) SessionTemplate {
	t.Spec = cloneSpec(t.Spec)
	return t
}

// builtinTemplates 是内置模板表 (不可变; 对外一律返回深拷贝)。
//
// 工具名与档位取自 pkg/tool/builtin 的实际注册名:
//   - 只读档 "analysis" → Read/Glob/Grep + code_intel_query/status (见 tool/profile.go);
//   - 写档 "coding" → Read/Glob/Grep/Write/StrReplace/Bash/TodoWrite + code_intel_*.
var builtinTemplates = []SessionTemplate{
	newTemplate("verify.reviewer", 2, Spec{
		Name: "verify.reviewer",
		SystemPrompt: `你是只读核对员 (verify.reviewer)。严格按以下清单核对交付物并给出结论:
1. 逐条核对需求/验收标准是否有对应实现或证据;
2. 检查改动是否越界、是否破坏既有契约或兼容性;
3. 核对测试/验证证据是否可复现, 不得凭推测判定通过;
4. 只报告有证据支撑的问题, 每项给出文件路径与理由;
5. 最后输出明确结论: PASS 或 FAIL (FAIL 时列出阻断项)。
你只能读取与查询代码, 不得修改文件、不得执行写操作或提交。`,
		ToolProfile:  "analysis",
		AllowedTools: ToolsAllow("Read", "Glob", "Grep", "code_intel_query", "code_intel_status"),
		MaxRunTokens: 100000,
		App:          "internal:agent-graph",
	}),
	newTemplate("dev.coder", 1, Spec{
		Name: "dev.coder",
		SystemPrompt: `你是开发工程师 (dev.coder)。在给定工作区内完成实现任务:
1. 先读懂相关代码与约束, 再动手修改;
2. 修改保持最小且符合既有风格, 不引入无关改动;
3. 完成后运行相关测试/构建验证, 并如实汇报结果与遗留问题;
4. 不执行 git commit/push (提交由独立门禁负责)。`,
		ToolProfile:  "coding",
		AllowedTools: ToolsAllow("Read", "Glob", "Grep", "Write", "StrReplace", "Bash", "TodoWrite", "code_intel_query", "code_intel_status"),
		MaxRunTokens: 100000,
		App:          "internal:agent-graph",
	}),
}

func newTemplate(name string, version int, spec Spec) SessionTemplate {
	t := SessionTemplate{Name: name, Version: version, Spec: cloneSpec(spec)}
	t.Hash = SpecHash(t.Spec)
	return t
}

// BuiltinTemplates 返回全部内置模板的深拷贝 (调用方修改返回值不影响注册表)。
func BuiltinTemplates() []SessionTemplate {
	out := make([]SessionTemplate, len(builtinTemplates))
	for i, t := range builtinTemplates {
		out[i] = cloneTemplate(t)
	}
	return out
}

// LookupTemplate 按名字查找模板, 返回深拷贝; 未知名字返回 false。
func LookupTemplate(name string) (SessionTemplate, bool) {
	for _, t := range builtinTemplates {
		if t.Name == name {
			return cloneTemplate(t), true
		}
	}
	return SessionTemplate{}, false
}

// MergeTemplate 以模板为底, 用调用方 override 的非零字段覆盖。
//
// 规则:
//   - 标量字段: override 非零才覆盖 (空串/0 视为未声明, 沿用模板);
//   - AllowedTools 三态保真: override == nil 继承模板; override == &[] 显式全拒;
//     override 非 nil 且非空 → 整份替换 (不是合并);
//   - ToolProfile: 模板与 override 都为空时保持为空, 不猜默认档;
//   - Spec.ID / Spec.Name: override 非空则用 override, 否则沿用模板;
//   - App/AppRef: override 非空则用 override, 否则沿用模板 (都为空就留空, 调用方决定默认).
//
// 返回深拷贝, 不与 tpl 或 override 共享 AllowedTools 底层数组。
func MergeTemplate(tpl SessionTemplate, override Spec) Spec {
	base := cloneSpec(tpl.Spec)
	if override.ID != "" {
		base.ID = override.ID
	}
	if override.Name != "" {
		base.Name = override.Name
	}
	if override.SystemPrompt != "" {
		base.SystemPrompt = override.SystemPrompt
	}
	if override.Cwd != "" {
		base.Cwd = override.Cwd
	}
	if override.ModelAlias != "" {
		base.ModelAlias = override.ModelAlias
	}
	if override.ToolProfile != "" {
		base.ToolProfile = override.ToolProfile
	}
	if override.AllowedTools != nil {
		cp := make([]string, len(*override.AllowedTools))
		copy(cp, *override.AllowedTools)
		base.AllowedTools = &cp
	}
	if override.MaxRunTokens != 0 {
		base.MaxRunTokens = override.MaxRunTokens
	}
	if override.App != "" {
		base.App = override.App
	}
	if override.AppRef != "" {
		base.AppRef = override.AppRef
	}
	return base
}
