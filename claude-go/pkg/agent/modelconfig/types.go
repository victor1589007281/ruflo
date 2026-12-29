// Package modelconfig 实现 providers + aliases 配置管理。
//
// 核心概念:
//   - Provider: 一个厂商的 API 连接参数 (baseURL, apiKey)
//   - ModelConfig: 模型元数据 (maxTokens, contextWindow 等)
//   - PlanConfig: 团队级别的模型别名 + 备用模型别名列表 + 角色覆盖
//   - ResolvedConfig: 按 角色>团队>全局 解析后的最终配置
//
// 别名格式: "provider:actualModelName" (如 "dashscope:qwen3.6-plus")
// 通过别名可直接在内存中查找到所有 LLM 连接参数。
//
// 优先级: role alias > plan modelAlias > global defaultModelAlias
package modelconfig

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/anthropic/claude-go/pkg/thinkingpolicy"
)

// ProviderConfig 单个厂商的 API 连接参数。
type ProviderConfig struct {
	Name    string                 `json:"name"`
	BaseURL string                 `json:"baseUrl"`
	APIKey  string                 `json:"apiKey"`
	Models  map[string]ModelConfig `json:"models"` // key = alias ("provider:modelName")
}

// ModelConfig 单个模型的元数据。
// 注意: 别名本身已经编码了 provider 和实际模型名 (格式 "provider:modelName")，
// 因此 ModelConfig 不再包含 Alias 和 ProviderName 字段。
type ModelConfig struct {
	// AliasOf 把一个模型条目声明为**另一个模型条目的别名**（不是新模型）。
	//
	// 值形如 "opencode:deepseek-v4.1-flash"（也接受同 provider 的裸模型名）。
	// 别名条目本身不指向独立的上游模型：它继承目标的 BaseURL/凭据/元数据与
	// 实际模型名（出站仍发目标的裸模型名），本条目里非零的字段作为覆盖叠加在
	// 继承结果上。典型用途是灰度/AB：为目标模型新增一个别名条目，只覆盖
	// gatewayProtocol:"openai-responses-ws"，让客户端显式选别名即可走新传输，
	// 而不改变目标模型本身的行为。
	AliasOf         string `json:"aliasOf,omitempty"`
	MaxTokens       int    `json:"maxTokens,omitempty"`       // 默认 max_tokens
	MaxTurns        int    `json:"maxTurns,omitempty"`        // 默认 max_turns
	PromptCacheMode string `json:"promptCacheMode,omitempty"` // "auto" / "on" / "off"
	// Protocol 出站协议: "anthropic"(默认, /messages)、"openai"(/chat/completions)
	// 或 "openai-responses"(/v1/responses)。模型级配置 —— 如 opencode:mimo-v2.5 的
	// tool_use 必须走 OpenAI 协议 (opencode Anthropic→OpenAI 转换层丢 name 字段返回 400),
	// opencode:muse-spark-1.2-contributor 走 OpenAI Responses API, 其余 opencode 模型走 Anthropic。
	Protocol string `json:"protocol,omitempty"`
	// GatewayProtocol 仅网关进程使用的出站传输覆盖 —— 直连客户端忽略。
	//
	// 与 Protocol 的分工: Protocol 是"模型本身的协议", 客户端要照着说;
	// GatewayProtocol 是"网关转发时用的传输", 客户端仍对网关说 Anthropic。
	// 唯一取值 "openai-responses-ws" = Responses WebSocket 增量会话。
	// 空 = 网关按 Protocol 透传 (默认, 行为与改造前逐字节相同)。
	GatewayProtocol string `json:"gatewayProtocol,omitempty"`
	// UpstreamBaseURL 覆盖该模型的出站根地址 (含 /v1 之类路径, 不带尾斜杠)。
	//
	// 只对非对话协议有意义: 聚合上游把不同 wire 放在不同 base 下 ——
	// opencode 的对话在 /zen/go/v1, 决策(systemone)在 /inference/go/systemone/v1,
	// 向量(embeddings)在 /inference/go/openai/v1。provider 级 baseUrl 只有一个,
	// 而这几类模型共用同一个 provider/凭据, 所以"这一个模型发到哪"必须能在
	// 模型级改指; 留空 = 沿用 provider.baseUrl (行为与改造前相同)。
	//
	// 网关据此拼 /embeddings 与 /systemone, 见 cmd/anthropic-gateway。
	UpstreamBaseURL string `json:"upstreamBaseUrl,omitempty"`
	ContextWindow   int    `json:"contextWindow,omitempty"` // 上下文窗口长度
	// Vision / PDF / Video 是模型输入能力标注, 与 webapp modelCapabilities.ts
	// 共读同一份 config.json。网关据此决定视觉/视频块如何承载:
	//   Video: "native" 原生视频块, "frames" 抽帧为「时间戳+图像」序列, "none" 拒绝。
	// 字段留空 = 未标注 (保守视为不支持), 行为与改造前一致。
	Vision bool   `json:"vision,omitempty"`
	PDF    bool   `json:"pdf,omitempty"`
	Video  string `json:"video,omitempty"`
	// ReasoningPlayback 出站回传上一轮推理的字段名 —— 只对 protocol:"openai" 有意义。
	//
	//    ""                    = 不回传 (默认, 与改造前逐字节相同)
	//    "reasoning"           = 写 messages[].reasoning          (opencode step-5 等)
	//    "reasoning_content"   = 写 messages[].reasoning_content  (DeepSeek/R1 系)
	//
	// 为什么必须是模型级开关而不是全局打开: 各家对"请求里带回传推理"的接受度
	// 相反。DeepSeek 官方文档明确**拒绝**在请求中回传 reasoning_content, 传了直接
	// 报错; 而 opencode:step-5-preview-free 实测接受。全局打开会让默认兜底模型
	// (deepseek-v4.1-flash 就在同一个 provider 列表里) 整批 400 —— 这正是"修一个
	// 模型而打死另一个模型"的典型形状, 所以闸门放在模型上, 由配置逐台决定。
	//
	// 现状: 上一轮推理此前**已被网关收到并存进本地 messages[]** (runner.go 把带
	// thinking 块的 assistant 消息 append 进历史), 只是翻译成 OpenAI 格式时被丢弃
	// (openai.go assistantBlocksToOpenAI 的 case ContentBlockThinking)。这个开关
	// 只是让那段已经存在的数据继续往下游走, 不产生新的推理。
	ReasoningPlayback string `json:"reasoningPlayback,omitempty"`
	// Proxy 出站 HTTP 代理 URL (http://host:port)。模型级配置 —— 只有配置了 proxy 的
	// 模型才走代理 (如 muse-spark 大陆不可达, 须经东京 tailnet 代理出口), 其余模型
	// 保持直连, 不消耗代理出口流量额度。
	Proxy string `json:"proxy,omitempty"`
	// 模型专属限流参数 (0 = 使用全局默认值)
	RPM         int `json:"rpm,omitempty"`         // 每分钟最大请求数
	MaxParallel int `json:"maxParallel,omitempty"` // 最大并发请求数
	MinParallel int `json:"minParallel,omitempty"` // 最小并发请求数 (AIMD 下限)
	// 超时与退避参数 (0 = 使用全局默认值)
	FirstTokenTimeoutSec int `json:"firstTokenTimeoutSec,omitempty"` // 首token等待时间(秒)
	CallTimeoutSec       int `json:"callTimeoutSec,omitempty"`       // 单次agent调用总时间(秒)
	DeadlineRetryBaseSec int `json:"deadlineRetryBaseSec,omitempty"` // deadline exceeded退避基数(秒)

	// 网关层重试与退避 (模型级可配置)。
	//
	// RetryCount 是**额外**重试次数:
	//	  0  = 用网关默认 (透传路径 2 次; 翻译路径沿用 api.Client 历史默认 4 次)
	//	  -1 = 显式禁用 (这个"禁用"必须能表达出来 —— 0 与不配置同为默认值)
	//	  >0 = 该次数
	RetryCount int `json:"retryCount,omitempty"`
	// RetryBaseSec / RetryMaxSec 是退避基数与上限 (秒); 0 = 默认 (1s / 8s)。
	// 网关透传路径使用这两个值; 翻译路径只在 >0 时覆盖 api.Client 的 3s/60s。
	RetryBaseSec int `json:"retryBaseSec,omitempty"`
	RetryMaxSec  int `json:"retryMaxSec,omitempty"`
	// RetryStatuses 是可重试的 HTTP 状态码集合; nil/空 = 默认集合。
	// 透传路径默认含 400 (用户要求); 翻译路径的 api.Client 历史默认不含 400,
	// 因此"让 400 也重试"需要在这里显式列出来。
	RetryStatuses []int `json:"retryStatuses,omitempty"`

	// RetryBudgetSec 单次逻辑 LLM 请求的共享重试墙钟预算 (P1-5, 秒)。
	// 0 = 自动 max(120s, 剩余预算×0.15); >0 = 显式预算秒数; <0 = 关闭共享预算。
	RetryBudgetSec int `json:"retryBudgetSec,omitempty"`
	// AutoFallbackEnabled 是否允许失败后自动切换到备用模型 (P1-5)。
	// 默认 false: 即便配置了 fallbackAliases 也不自动切模型。
	AutoFallbackEnabled bool `json:"autoFallbackEnabled,omitempty"`
	// ThinkingPolicy 按模型组合开启的思考控制原子能力 (思考档位归一/天花板、
	// 默认 thinking/effort 注入、budget 映射、OpenAI thinking 透传形态、分析阈值等)。
	// 仅影响本模型的思考参数, 绝不触发 autoFallbackEnabled 或跨模型切换。
	// 子模型 aliasOf 继承时按非零字段叠加覆盖 (见 thinkingpolicy.Merge)。
	ThinkingPolicy *thinkingpolicy.Config `json:"thinkingPolicy,omitempty"`
}

// GlobalConfig 全局默认配置。
type GlobalConfig struct {
	DefaultModelAlias      string   `json:"defaultModelAlias"`
	DefaultFallbackAliases []string `json:"defaultFallbackAliases"`
	// AutoFallbackEnabled 全局是否允许失败自动切换模型 (默认 false, P1-5 拍板: 模型不改)。
	AutoFallbackEnabled    bool   `json:"autoFallbackEnabled,omitempty"`
	DefaultPromptCacheMode string `json:"defaultPromptCacheMode"`
	// DefaultMaxTurns / DefaultMaxTokens 全局兜底上限 (0=不限)。
	// 当模型/plan/role 未显式指定时生效; 需要更多回合/输出的场景可在 model 级单独调大覆盖。
	DefaultMaxTurns  int `json:"defaultMaxTurns,omitempty"`
	DefaultMaxTokens int `json:"defaultMaxTokens,omitempty"`

	// LongHorizonMaxTurns 长程任务档的回合上限 (H4-3, 见 taskclass.go)。
	//
	// 与 DefaultMaxTurns 是**两个不同的量**: 后者是常规任务的止损线, 前者是
	// 产码/测试/修复这类没有自然下界的任务的止损线。用一个数兼顾两者必然顾此失彼
	// (调大则冒烟任务跑飞, 调小则长程任务跑不完)。
	//
	// 0 = **未开启分层**, 长程档回落到 DefaultMaxTurns —— 与改造前逐字节相同。
	// 刻意的: 分层的默认行为必须等于改造前的行为, 否则这次改动会在没人配置的
	// 情况下改掉每一个任务的止损线。
	LongHorizonMaxTurns int `json:"longHorizonMaxTurns,omitempty"`
}

// PreferredModelName 返回应发给上游的 model 值。
//
// 优先 Alias (完整别名, 如 "opencode:deepseek-v4.1-flash") 而不是
// ProviderName (仅后半段的厂商模型名, 如 "deepseek-v4.1-flash")。
//
// 为什么: provider 前缀是路由信息的一部分 —— 网关/上游靠它决定把请求发给
// 哪个后端池。只发裸模型名时, 同一个模型名在不同 provider 下会撞车
// (deepseek:deepseek-v4.1-flash 与 opencode:deepseek-v4.1-flash 的裸名完全
// 相同), 请求会被路由到默认池而非配置指定的池; 上游按模型名做的提示缓存
// 分片键也跟着变, 跨轮命中率随之抖动。
//
// ProviderName 的语义 (厂商实际模型名) 保留不动 —— metrics / dashboard 的
// LookupAliasByModelName 反查等 20+ 处消费点依赖它。这里只改"出站发什么"。
func (c ResolvedConfig) PreferredModelName() string {
	if c.Alias != "" {
		return c.Alias
	}
	return c.ProviderName
}

// OutboundModelName 返回**出站请求**该带的 model 值 —— 与请求实际发往哪里有关:
//
//	经网关 (ViaGateway) → 完整别名。别名是网关的查找键, 网关据它选出 provider 的
//	端点/凭据/协议, 再把 model 剥成裸名转发上游 (见 cmd/anthropic-gateway 的
//	proxyPassthrough)。发裸名也能解析, 但发别名让网关日志与指标里的 model 字段
//	带得上 provider, 归因不丢。
//
//	直连 provider → 裸名。providers 的 baseUrl 已经指向具体厂商, 厂商端点只认
//	自己的模型 ID: 把 "opencode:deepseek-v4.1-flash" 直发给 opencode 会被拒
//	(401 ModelError), kimi 同理; 本机 Ollama 的 /v1/messages 也会 400
//	invalid model name。
//
// 所以"发什么"不能是配置层的静态属性 —— 它是**这条链路形态**的函数。用错方向的
// 代价是不对称的: 直连发别名是硬失败 (请求被拒), 经网关发裸名只是少了个标签。
// 因此判据取肯定性证据 (ViaGateway / LocalEndpoint), 而不是"看着像网关"的猜测。
//
// **判据顺序要紧, 两条都不能省。** 本机端点那条是踩过的坑: 它此前按"非网关即裸名"
// 的推论**隐式**成立, 只因为当时没有任何一处覆盖过客户端上的 Model 值; 一旦改为
// 显式赋值 (或将来让网关把 BaseURL 改指一个本机代理 —— 那时两条同时为真), 推论就
// 断了, 请求会带着 "ollama:xxx" 打到一个只认裸名的端点。显式判据写出来之后, 与
// ViaGateway 谁先谁后也是一句话说得清的事, 而不再是某处赋值顺序的副作用。
func (c ResolvedConfig) OutboundModelName() string {
	if c.ViaGateway {
		return c.PreferredModelName()
	}
	if c.LocalEndpoint {
		return c.ProviderName
	}
	return c.ProviderName
}

// RoleConfig 角色级别的模型别名配置。
type RoleConfig struct {
	ModelAlias      string   `json:"modelAlias"`
	FallbackAliases []string `json:"fallbackAliases"`
}

// PlanConfig 团队(plan)级别的配置。
type PlanConfig struct {
	ModelAlias      string                `json:"modelAlias"`
	FallbackAliases []string              `json:"fallbackAliases"`
	Roles           map[string]RoleConfig `json:"roles"` // role -> 角色配置
}

// ResolvedConfig 解析后的最终配置，供 api.Client / engine.Config 使用。
type ResolvedConfig struct {
	Alias        string // 模型别名 (如 "dashscope:qwen3.6-plus")；别名条目时是别名本身
	ProviderName string // 厂商实际模型名 (如 "qwen3.6-plus")；别名条目继承目标的实际模型名
	// AliasOf 非空表示当前 Alias 是一条别名（灰度/AB 等），值为它指向的目标 alias。
	AliasOf         string
	Provider        string   // provider 名称 (如 "dashscope")
	BaseURL         string   // API endpoint
	APIKey          string   // API key
	FallbackModels  []string // 备用模型 providerName 列表 (已解析为实际模型名)
	FallbackBaseURL string   // 备用端点 (若与主端点不同)
	FallbackAPIKey  string   // 备用 API key
	MaxTokens       int
	MaxTurns        int
	PromptCacheMode string
	Protocol        string // "anthropic"(默认) | "openai" | "openai-responses" | "embeddings" | "systemone"; 见 ModelConfig.Protocol
	// GatewayProtocol 网关进程的出站传输覆盖; 直连客户端忽略。见 ModelConfig.GatewayProtocol。
	GatewayProtocol string
	// UpstreamBaseURL 模型级出站根地址覆盖 (非对话协议用); 空 = 用 BaseURL。见 ModelConfig.UpstreamBaseURL。
	UpstreamBaseURL string
	// ReasoningPlayback 出站回传推理用的 OpenAI 字段名; 见 ModelConfig.ReasoningPlayback。
	// "" = 不回传。指向 api.Client.ReasoningPlayback。
	ReasoningPlayback string
	ContextWindow     int
	Vision            bool
	PDF               bool
	Video             string
	Proxy             string // 出站 HTTP 代理 URL, 仅配置了 proxy 的模型走代理 (见 ModelConfig.Proxy)
	// 模型专属限流参数 (0 = 使用全局默认值)
	RPM         int
	MaxParallel int
	MinParallel int
	// 超时与退避参数 (0 = 使用全局默认值)
	FirstTokenTimeoutSec int // 首token等待时间(秒)
	CallTimeoutSec       int // 单次agent调用总时间(秒)
	DeadlineRetryBaseSec int // deadline exceeded退避基数(秒)

	// 网关层重试与退避 (模型级可配置; 语义见 ModelConfig.RetryCount 等字段)。
	// RetryCount: 0=网关默认, -1=显式禁用, >0=额外重试次数。
	RetryCount     int
	RetryBaseSec   int
	RetryMaxSec    int
	RetryStatuses  []int
	RetryBudgetSec int
	// AutoFallbackEnabled 显式开启后才允许 api.Client 使用 FallbackModels 自动切换模型 (默认 false)。
	AutoFallbackEnabled bool
	// ThinkingPolicy 模型级思考控制原子能力配置 (已含 aliasOf 合并结果); 指向 api.Client.ThinkingPolicy。
	// 仅修改本模型思考参数, 绝不切模型。见 ModelConfig.ThinkingPolicy。
	ThinkingPolicy *thinkingpolicy.Config `json:"thinkingPolicy,omitempty"`

	// ViaGateway 表示 BaseURL 已被 ApplyGatewayOverride 改指 LLM 网关
	// (即进程设了 CLAUDE_GO_LLM_GATEWAY)。它决定 OutboundModelName 发别名还是裸名。
	//
	// 做成字段而不是各调用点再读一次环境变量: 覆盖动作发生在 ApplyGatewayOverride
	// 一处, "这一跳是否经网关" 的结论就只该在那处产生 —— 下游各自 os.Getenv 会在
	// "env 设了但 BaseURL 为空没被覆盖" 这类边界上给出与事实相反的答案。
	ViaGateway bool

	// LocalEndpoint 表示 BaseURL 指向本机端点 (Ollama 等, 见 api.IsLocalEndpoint)。
	//
	// 与 ViaGateway 取同一种做法: 在解析出口把结论定下来, 下游不再各自 os/字符串比对。
	// 这里必须一致 —— OutboundModelName 是个纯函数, 而判据散在两处的话, 迟早出现
	// "网关把 BaseURL 改指本机代理 (经网关) 但某处仍按本机裸名发" 这类两面都自认正确的错。
	//
	// 为什么本机端点要发裸名: Ollama 的 /v1/messages 兼容层把 model 字段当**真实模型
	// 名**解析 (不是别名), 收到 "ollama:gemma4:..." 会直接 400 invalid model name。
	// 这与厂商端点拒前缀是同一个原因的两个实例。
	LocalEndpoint bool
}

// ConfigJSON 顶层 JSON 配置结构 (对应 config.json 中的 ai 段 + providers 段)。
type ConfigJSON struct {
	Providers map[string]ProviderConfig `json:"providers"`
	AI        struct {
		GlobalConfig
		Plans map[string]PlanConfig `json:"plans"`
	} `json:"ai"`
}

// ProviderRegistry 管理所有 provider 和模型的注册表。
type ProviderRegistry struct {
	providers map[string]*ProviderConfig // key=provider name
	// rawModels 保存原始（未解析 aliasOf）的模型条目，models 是解析后的有效索引。
	// 保留 raw 是为了跨 provider 的 aliasOf 目标晚于别名注册时仍能在下一次
	// RegisterProvider/Reload 后重算，以及识别悬空/循环别名。
	rawModels      map[string]rawModelEntry
	models         map[string]*ModelEntry // key=alias ("provider:modelName")，含已解析别名
	invalidAliases map[string]string      // alias -> 无法解析的原因
	mu             sync.RWMutex
}

type rawModelEntry struct {
	alias        string
	declaredName string
	provider     *ProviderConfig
	params       ModelConfig
}

// ModelEntry 内部索引结构，保存 alias -> (ProviderName + Provider + Params)。
type ModelEntry struct {
	Alias string
	// ProviderName 实际发给上游的模型名：普通条目是 alias 后半段；别名条目继承
	// aliasOf 目标的实际模型名（不是别名自己的后缀）。
	ProviderName string
	// DeclaredName 是该条目在配置里的键后半段（别名就是别名自己的名字）。
	// LookupAliasByModelName 用它支持按裸别名反查，而 ProviderName 用于出站。
	DeclaredName string
	// AliasOf 非空表示这是一条指向另一模型的别名（已解析后的直接目标 alias）。
	AliasOf  string
	Provider *ProviderConfig
	Params   ModelConfig
}

// NewProviderRegistry 创建空注册表。
func NewProviderRegistry() *ProviderRegistry {
	return &ProviderRegistry{
		providers:      make(map[string]*ProviderConfig),
		rawModels:      make(map[string]rawModelEntry),
		models:         make(map[string]*ModelEntry),
		invalidAliases: make(map[string]string),
	}
}

// RegisterProvider 注册一个 provider 及其模型。
func (r *ProviderRegistry) RegisterProvider(p ProviderConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()

	pcopy := p
	r.providers[p.Name] = &pcopy
	for alias, mc := range p.Models {
		provider, modelName := splitAlias(alias)
		if provider == "" || modelName == "" {
			continue // 格式非法，跳过
		}
		r.rawModels[alias] = rawModelEntry{
			alias:        alias,
			declaredName: modelName,
			provider:     r.providers[p.Name],
			params:       mc,
		}
	}
	r.rebuildLocked()
}

// rebuildLocked 从 rawModels 重建有效索引，解析 aliasOf 继承关系。
func (r *ProviderRegistry) rebuildLocked() {
	r.models = make(map[string]*ModelEntry, len(r.rawModels))
	r.invalidAliases = make(map[string]string)

	pending := make(map[string]rawModelEntry)
	for alias, raw := range r.rawModels {
		if strings.TrimSpace(raw.params.AliasOf) == "" {
			params := raw.params
			// ThinkingPolicy 是指针字段, 克隆一份避免有效索引与 rawModels/调用方配置共享底层指针。
			params.ThinkingPolicy = raw.params.ThinkingPolicy.Clone()
			r.models[alias] = &ModelEntry{
				Alias:        alias,
				ProviderName: raw.declaredName,
				DeclaredName: raw.declaredName,
				Provider:     raw.provider,
				Params:       params,
			}
			continue
		}
		pending[alias] = raw
	}

	// 逐轮解析别名链；直到没有新进展。剩余项要么目标不存在，要么形成环。
	for len(pending) > 0 {
		progress := false
		for alias, raw := range pending {
			target := resolveAliasTarget(raw.params.AliasOf, raw.alias)
			targetEntry := r.models[target]
			if targetEntry == nil {
				continue
			}
			r.models[alias] = &ModelEntry{
				Alias:        alias,
				ProviderName: targetEntry.ProviderName,
				DeclaredName: raw.declaredName,
				AliasOf:      target,
				Provider:     targetEntry.Provider,
				Params:       mergeModelConfig(targetEntry.Params, raw.params),
			}
			delete(pending, alias)
			progress = true
		}
		if !progress {
			break
		}
	}
	for alias, raw := range pending {
		target := resolveAliasTarget(raw.params.AliasOf, raw.alias)
		if _, ok := r.rawModels[target]; !ok {
			r.invalidAliases[alias] = fmt.Sprintf("aliasOf 目标 %q 未注册", target)
		} else {
			r.invalidAliases[alias] = fmt.Sprintf("aliasOf 形成循环引用（%s -> %s）", alias, target)
		}
	}
}

// resolveAliasTarget 把 aliasOf 的值解析成完整 alias 键。
// 裸模型名按别名自身所在 provider 补全（opencode:xxx 的别名写 aliasOf:"xxx"）。
func resolveAliasTarget(target, aliasKey string) string {
	target = strings.TrimSpace(target)
	if strings.Contains(target, ":") {
		return target
	}
	provider, _ := splitAlias(aliasKey)
	if provider == "" {
		return target
	}
	return provider + ":" + target
}

// mergeModelConfig 把别名条目上的非零字段覆盖到目标模型配置之上。
//
// ModelConfig 的字段都是值类型，零值同时表示"未声明"；因此别名条目只支持
// 正向覆盖（非零值生效，false/0/空串视为继承目标）。这覆盖了别名最需要的
// 场景（例如只打开 gatewayProtocol、调整 proxy/limit），也避免把目标模型里
// 已有的 true 意外关掉。
func mergeModelConfig(base, override ModelConfig) ModelConfig {
	out := base
	out.AliasOf = ""
	if v := strings.TrimSpace(override.AliasOf); v != "" {
		out.AliasOf = v
	}
	if override.MaxTokens != 0 {
		out.MaxTokens = override.MaxTokens
	}
	if override.MaxTurns != 0 {
		out.MaxTurns = override.MaxTurns
	}
	if override.PromptCacheMode != "" {
		out.PromptCacheMode = override.PromptCacheMode
	}
	if override.Protocol != "" {
		out.Protocol = override.Protocol
	}
	if override.GatewayProtocol != "" {
		out.GatewayProtocol = override.GatewayProtocol
	}
	if override.UpstreamBaseURL != "" {
		out.UpstreamBaseURL = override.UpstreamBaseURL
	}
	if override.ContextWindow != 0 {
		out.ContextWindow = override.ContextWindow
	}
	if override.Vision {
		out.Vision = true
	}
	if override.PDF {
		out.PDF = true
	}
	if override.Video != "" {
		out.Video = override.Video
	}
	if override.ReasoningPlayback != "" {
		out.ReasoningPlayback = override.ReasoningPlayback
	}
	if override.Proxy != "" {
		out.Proxy = override.Proxy
	}
	if override.RPM != 0 {
		out.RPM = override.RPM
	}
	if override.MaxParallel != 0 {
		out.MaxParallel = override.MaxParallel
	}
	if override.MinParallel != 0 {
		out.MinParallel = override.MinParallel
	}
	if override.FirstTokenTimeoutSec != 0 {
		out.FirstTokenTimeoutSec = override.FirstTokenTimeoutSec
	}
	if override.CallTimeoutSec != 0 {
		out.CallTimeoutSec = override.CallTimeoutSec
	}
	if override.DeadlineRetryBaseSec != 0 {
		out.DeadlineRetryBaseSec = override.DeadlineRetryBaseSec
	}
	if override.RetryCount != 0 {
		out.RetryCount = override.RetryCount
	}
	if override.RetryBaseSec != 0 {
		out.RetryBaseSec = override.RetryBaseSec
	}
	if override.RetryMaxSec != 0 {
		out.RetryMaxSec = override.RetryMaxSec
	}
	if len(override.RetryStatuses) > 0 {
		out.RetryStatuses = append([]int(nil), override.RetryStatuses...)
	}
	if override.RetryBudgetSec != 0 {
		out.RetryBudgetSec = override.RetryBudgetSec
	}
	if override.AutoFallbackEnabled {
		out.AutoFallbackEnabled = true
	}
	// ThinkingPolicy 深拷贝合并: 只有一方非 nil 时 Merge 也会返回独立 Clone, 不共享指针。
	out.ThinkingPolicy = thinkingpolicy.Merge(base.ThinkingPolicy, override.ThinkingPolicy)
	return out
}

// InvalidAliases 返回无法解析的别名及原因（悬空目标或循环引用）。
func (r *ProviderRegistry) InvalidAliases() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]string, len(r.invalidAliases))
	for alias, reason := range r.invalidAliases {
		out[alias] = reason
	}
	return out
}

// GetProvider 按名称获取 provider。
func (r *ProviderRegistry) GetProvider(name string) *ProviderConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.providers[name]
}

// GetModel 按 alias 获取模型及其 provider。
func (r *ProviderRegistry) GetModel(alias string) *ModelEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.models[alias]
}

// LookupProviderName 将 alias 解析为厂商实际模型名（即 alias 后半段）。
func (r *ProviderRegistry) LookupProviderName(alias string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e := r.models[alias]; e != nil {
		return e.ProviderName
	}
	// 兜底: 尝试从 alias 直接解析后半段
	_, modelName := splitAlias(alias)
	if modelName != "" {
		return modelName
	}
	return alias
}

// LookupBaseURL 将 alias 解析为对应 provider 的 baseURL。
func (r *ProviderRegistry) LookupBaseURL(alias string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e := r.models[alias]; e != nil && e.Provider != nil {
		return e.Provider.BaseURL
	}
	return ""
}

// LookupAPIKey 将 alias 解析为对应 provider 的 apiKey。
func (r *ProviderRegistry) LookupAPIKey(alias string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e := r.models[alias]; e != nil && e.Provider != nil {
		return e.Provider.APIKey
	}
	return ""
}

// LookupModelParams 按 alias 获取 ModelConfig 参数。
func (r *ProviderRegistry) LookupModelParams(alias string) *ModelConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e := r.models[alias]; e != nil {
		return &e.Params
	}
	return nil
}

// LookupProviderByAlias 按 alias 获取 provider 名称（即 alias 前半段）。
func (r *ProviderRegistry) LookupProviderByAlias(alias string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e := r.models[alias]; e != nil && e.Provider != nil {
		return e.Provider.Name
	}
	provider, _ := splitAlias(alias)
	return provider
}

// LookupAliasByModelName 按原始模型名反查完整 alias。
// 若 rawModel 本身就是完整 alias 且已注册，直接返回；
// 否则遍历所有 alias 的 ProviderName（后半段）进行匹配，返回第一个命中的完整 alias；
// 若均未命中，返回 rawModel 原值。
func (r *ProviderRegistry) LookupAliasByModelName(rawModel string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if e := r.models[rawModel]; e != nil {
		return rawModel
	}
	aliases := make([]string, 0, len(r.models))
	for alias := range r.models {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	// 先查真实模型条目：别名条目的 ProviderName 继承自目标模型，若先命中别名，
	// 裸模型名会被随机路由到某个灰度别名上（例如 WS 别名会吞掉基线的裸名请求）。
	for _, alias := range aliases {
		entry := r.models[alias]
		if entry.AliasOf == "" && (entry.DeclaredName == rawModel || entry.ProviderName == rawModel) {
			return alias
		}
	}
	// 再按裸别名反查（客户端发的可能是别名后半段而非完整 provider:alias）。
	for _, alias := range aliases {
		entry := r.models[alias]
		if entry.AliasOf != "" && entry.DeclaredName == rawModel {
			return alias
		}
	}
	return rawModel
}

// AllAliases 返回所有已注册的 alias 列表。
func (r *ProviderRegistry) AllAliases() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.models))
	for alias := range r.models {
		out = append(out, alias)
	}
	return out
}

// Reload 热更新注册表内容 (先清空再重新注册)。
func (r *ProviderRegistry) Reload(providers []ProviderConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers = make(map[string]*ProviderConfig, len(providers))
	r.rawModels = make(map[string]rawModelEntry)
	for _, p := range providers {
		pcopy := p
		r.providers[p.Name] = &pcopy
		for alias, mc := range p.Models {
			provider, modelName := splitAlias(alias)
			if provider == "" || modelName == "" {
				continue
			}
			r.rawModels[alias] = rawModelEntry{
				alias:        alias,
				declaredName: modelName,
				provider:     r.providers[p.Name],
				params:       mc,
			}
		}
	}
	r.rebuildLocked()
}

// splitAlias 将 "provider:modelName" 拆分为 provider 和 modelName。
// 若格式非法返回 ("", "").
func splitAlias(alias string) (provider, modelName string) {
	parts := strings.SplitN(alias, ":", 2)
	if len(parts) != 2 {
		return "", ""
	}
	return parts[0], parts[1]
}
