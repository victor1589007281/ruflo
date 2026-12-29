// anthropic-gateway 本地 Anthropic 协议翻译网关。
//
// 让 claude (Claude Code CLI, 只讲 Anthropic /v1/messages) 也能用 opencode 上
// 的非 anthropic 协议模型:
//   - glm 系 (protocol=openai)        → 翻译成 OpenAI /chat/completions
//   - muse-spark (protocol=openai-responses) → 翻译成 Responses /v1/responses, 走东京 tinyproxy
//   - anthropic 系模型 (protocol 缺省) → 原样透传 /v1/messages (保真, 不重编码)
//
// 路由完全复用 pkg/api 的翻译器 (openai.go / responses.go) 与模型级 Proxy 隔离,
// 与 claude-go CLI 走同一份 config.json, 模型可用性、协议、代理语义完全一致。
//
// 用法:
//
//	anthropic-gateway --config /mnt/data/claude-go/config/config.json --addr 127.0.0.1:18989
//	ANTHROPIC_BASE_URL=http://127.0.0.1:18989 ANTHROPIC_API_KEY=<任意非空> claude --model opencode:glm-5.3-flash ...
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	neturl "net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/basedir"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/gatewaytelemetry"
	"github.com/anthropic/claude-go/pkg/hotreload"
	"github.com/anthropic/claude-go/pkg/httpauth"
	"github.com/anthropic/claude-go/pkg/thinkingpolicy"
	"github.com/anthropic/claude-go/pkg/types"
)

// resolveWatchPath 把 --config 入参解析成"确定存在"的文件路径, 供热加载监视器用。
// 入参留空时走 feishu 的自动发现 (含 /etc/claude-go/config.json, 正是 k8s ConfigMap
// 挂载点) —— 监视器拿不到真实路径等于没启用。
func resolveWatchPath(p string) string {
	if p != "" {
		return p
	}
	if r, err := feishu.ResolveJSONConfigPath(""); err == nil {
		return r
	}
	return ""
}

// upstreamTimeout 翻译路径单次上游调用上限。omen-alpha 等隐藏推理模型要先烧
// 数万 reasoning token 才吐正文, 单次可达 10+ 分钟; 原默认 10min/5min 的硬超时
// 会误掐 (502 context deadline exceeded)。per-model max_tokens 仍自限生成长度。
var upstreamTimeout = flag.Duration("upstream-timeout", 30*time.Minute, "翻译路径单次上游调用上限 (omen 长推理需 >10min)")

// firstByteTimeout 流式透传等待上游**首字节**的上限 (从收到请求算起, 含等响应头)。
// 上游沉默超过它时, 网关在写任何响应头/字节之前回 504 upstream_first_byte_timeout,
// 让 claude 自己重试或报错 —— 而不是把请求无限挂在那里, 逼会话看门狗从"本地无活动"
// 去猜是不是卡死 (2026-11-18 13:37 的 deepseek-v4.1-flash 事故就是后者: 上游 3m35s
// 无任何字节, 看门狗探活无本地证据 → SIGKILL, 用户只看到 code=null)。
//
// 只在 passthrough 流式路径生效; **不要**加到 proxyOpenAIFormat: omen-alpha 等长
// 推理模型首 token 可达 7min+, 那条路径由 --upstream-timeout 兜底。
// 模型级 firstTokenTimeoutSec 优先 (与 claude-go CLI 的 Client.FirstTokenTimeout 同口径)。
// 0 = 关闭。
var firstByteTimeout = flag.Duration("first-byte-timeout", api.DefaultFirstTokenTimeout, "流式透传等待上游首字节上限 (默认 60s; 0=关闭; 模型级 firstTokenTimeoutSec 优先)")

// main 解析旗标、加载 config 并起热加载监视器, 构建模型解析器后注册全部路由并监听。
// 每条路由都同时注册 /v1/* 与裸路径: 部署里的 pathfix 只改写其中一部分, 直挂本进程的
// 实例 (无 pathfix) 靠裸注册兜底, 否则会裸 404。
func main() {
	var (
		addr          = flag.String("addr", "127.0.0.1:18989", "监听地址")
		configPath    = flag.String("config", "", "config.json 路径 (留空走 feishu 自动发现)")
		defaultPrefix = flag.String("default-prefix", "opencode", "model 无 provider 前缀时的默认 provider")
	)
	flag.Parse()

	// 会话分片 A/B (见 pkg/api/sessionshard.go)。默认 0 = 关闭, 行为与改造前一致。
	if pct := api.InitSessionShardFromEnv(); pct > 0 {
		log.Printf("[anthropic-gateway] 会话分片实验: %d%% 的 run 走 run+node 会话键 (CLAUDE_GO_SESSION_SHARD)", pct)
	}

	jsonCfg, err := feishu.LoadJSONConfig(*configPath)
	if err != nil {
		log.Fatalf("加载 config 失败: %v", err)
	}
	if jsonCfg == nil || len(jsonCfg.Providers) == 0 {
		log.Fatalf("config 无 providers (path=%s)", *configPath)
	}
	cfgJSON := jsonCfg.ToModelConfigJSON()
	registry, resolver, err := modelconfig.LoadFromConfig(cfgJSON)
	if err != nil {
		log.Fatalf("构建 model 解析器失败: %v", err)
	}

	// 默认 provider 注册表兜底: "glm-5.3-flash" 无前缀 → 先试 "opencode:glm-5.3-flash"。
	tryPrefix := *defaultPrefix

	gw := &gateway{registry: registry, resolver: resolver, tryPrefix: tryPrefix}

	// 特性观测: 与 claude-go 其他状态共用 stateDir。写端按进程独占 shard，
	// 宿主网关与 K8s 网关同时写也不会在同一个文件上竞争。
	stateDir := strings.TrimSpace(os.Getenv("CLAUDE_GO_STATE_DIR"))
	if stateDir == "" {
		stateDir = basedir.ResolveDefault(jsonCfg.StateDir, jsonCfg.Cwd)
	}
	gatewayID := strings.TrimSpace(os.Getenv("CLAUDE_GO_GATEWAY_ID"))
	instanceID := strings.TrimSpace(os.Getenv("CLAUDE_GO_GATEWAY_INSTANCE"))
	if store, serr := gatewaytelemetry.NewStore(stateDir, responsesWSFeatureID, gatewayID, instanceID); serr != nil {
		log.Printf("[anthropic-gateway] 特性遥测初始化失败 (feature=%s): %v", responsesWSFeatureID, serr)
	} else {
		gw.featureStore = store
		log.Printf("[anthropic-gateway] 特性遥测已开启 feature=%s gateway=%s instance=%s dir=%s",
			responsesWSFeatureID, store.Gateway(), store.Instance(), store.Dir())
	}
	gw.stateDir = stateDir
	// 雷霆大思考 / 思考控制遥测使用独立的 overthinking 分片目录, 绝不写进 responses_ws
	// 目录污染现有 WS 面板口径。初始化失败只记日志, 不影响任何请求路径。
	if store, serr := gatewaytelemetry.NewStore(stateDir, overthinkingFeatureID, gatewayID, instanceID); serr != nil {
		log.Printf("[anthropic-gateway] 特性遥测初始化失败 (feature=%s): %v", overthinkingFeatureID, serr)
	} else {
		gw.overthinkStore = store
		log.Printf("[anthropic-gateway] 特性遥测已开启 feature=%s gateway=%s instance=%s dir=%s",
			overthinkingFeatureID, store.Gateway(), store.Instance(), store.Dir())
	}
	defer func() {
		_ = gw.overthinkStore.Close()
	}()

	// 配置热加载: providers / models / ai 改了立即生效, 不必重启网关。
	// 网关的 api.Client 本来就是每请求按 rc 重建的 (buildClient), 所以注册表与解析器
	// 一换, apiKey / baseUrl / proxy / protocol / 模型清单全部跟着换 —— 这是几个服务里
	// 最容易做成真热加载的一个, 不需要动任何并发结构 (Reload 自带 RWMutex)。
	hotreload.WatchConfig(resolveWatchPath(*configPath), 5*time.Second, "anthropic-gateway",
		func(path string) error {
			// 与启动期同一条路径: 原始 config.json 要先经 feishu 转换才能喂给
			// modelconfig —— 直接 ReloadFromJSON 形状对不上 (ai.plans.roles)。
			jc, err := feishu.LoadJSONConfig(path)
			if err != nil {
				return fmt.Errorf("加载配置失败: %w", err)
			}
			if jc == nil {
				return fmt.Errorf("配置为空")
			}
			return modelconfig.ReloadFromConfig(jc.ToModelConfigJSON(), registry, resolver)
		})

	handler := newGatewayHandler(gw)

	srv := &http.Server{Addr: *addr, Handler: handler}
	log.Printf("[anthropic-gateway] 监听 %s (config=%s, default-prefix=%s)", *addr, orDefault(*configPath, "auto-discover"), tryPrefix)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("网关退出: %v", err)
	}
}

// newGatewayHandler 组装完整路由表 (含 APP 来源标识中间层)。
//
// 抽成函数是为了让路由表本身可测: 只测 handler 函数的话, "路由注册漏了/拼错了"
// 这类缺陷测不出来 —— 而它恰恰是这套网关历史上出现过的形状 (/chat/completions
// 与 /messages 都曾裸 404, 代码看着完全正常)。
func newGatewayHandler(gw *gateway) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", gw.handleMessages)
	// 裸 /messages: claude-go 内部客户端 (api.Client endpointPath) 向 {网关}/messages
	// 发 Anthropic 协议请求 (CLAUDE_GO_LLM_GATEWAY 裸根地址 + "/messages")。部署里的
	// pathfix.py 虽会把 /messages 改写成 /v1/messages, 但直挂本进程 (无 pathfix) 的
	// 实例 (如宿主 18989) 之前会在 Go mux 上裸 404 "404 page not found", 这里原生
	// 注册双保险。
	mux.HandleFunc("/messages", gw.handleMessages)
	// OpenAI 协议透传: claude-go 内部客户端对 protocol=openai 模型 (omen-alpha 等)
	// 向 {网关}/chat/completions 发 OpenAI 格式请求体。此前未注册该路由, 全部裸
	// 404 (pathfix 只改写 /messages), 导致走本网关的团队作业 (interviewforge 增量
	// 出题等) 在"增量出题"阶段反复 404、重试 6 次后失败。
	mux.HandleFunc("/v1/chat/completions", gw.handleChatCompletions)
	mux.HandleFunc("/chat/completions", gw.handleChatCompletions)
	mux.HandleFunc("/v1/responses", gw.handleResponses)
	mux.HandleFunc("/responses", gw.handleResponses)
	// 非对话 wire 形状 (见 nonchat.go): 向量与决策。上游把这两类放在独立 base 下,
	// 模型条目用 protocol=embeddings|systemone + upstreamBaseUrl 声明。
	// 裸路径与 /v1 前缀都注册 —— 与其余路由同一条理由 (pathfix 只改写一部分)。
	mux.HandleFunc("/v1/embeddings", gw.handleEmbeddings)
	mux.HandleFunc("/embeddings", gw.handleEmbeddings)
	mux.HandleFunc("/v1/systemone", gw.handleSystemOne)
	mux.HandleFunc("/systemone", gw.handleSystemOne)
	// /decide 是 systemone 的语义别名 (它做的事就是"给一组问题要概率")。
	mux.HandleFunc("/v1/decide", gw.handleSystemOne)
	mux.HandleFunc("/decide", gw.handleSystemOne)
	mux.HandleFunc("/v1/models", gw.handleModels)
	// 供应商余额/额度查询: webapp 模型选择页的 Kimi/DeepSeek 页签显示账户额度。
	// 只支持直连 provider (kimi→/me 档案, deepseek→/user/balance 余额); 聚合上游
	// (opencode) 的额度由 webapp 自己走 /v1/usage, 不经这里。密钥只存在本网关
	// config, 所以查询也必须从这里转发, webapp 拿不到原始 apiKey。
	mux.HandleFunc("/v1/usage", gw.handleUsage)
	mux.HandleFunc("/usage", gw.handleUsage)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	// 思考控制原子能力与「雷霆大思考」遥测管理口 (本地管理口风格, 无需鉴权)。
	mux.HandleFunc("/admin/overthinking/capabilities", gw.handleOverthinkingCapabilities)
	mux.HandleFunc("/admin/overthinking/health", gw.handleOverthinkingHealth)

	// APP 来源标识 (与 :18080 同一套信任级)。直接请求本网关的客户端 (moqi/
	// askforge/studyforge 经 18989 或 18081) 大多没有注册表 token, 自报头记成
	// claimed:<id>; claude-go 内部客户端转发时会带已验证的 ctx, 这里不再降级。
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(stampAppContext(r)))
	})
}

// stampAppContext 在请求 ctx 上打 app/appRef 标记。优先级:
// ① ctx 里已有 (claude-go 内部客户端转发的已验证身份) → 原样保留;
// ② X-App-Id 头 → claimed:<id> (自报, 无 token 背书);
// ③ 无 → unknown。
// 注册表 token 鉴权不在本网关做 (它是纯 LLM 翻译层, 没有 wiki.apiApps 概念);
// verified 身份只能来自 claude-go 内部转发, 那里已经验过。
func stampAppContext(r *http.Request) context.Context {
	if types.HasApp(r.Context()) {
		return r.Context()
	}
	app := types.DefaultAppID
	if hdr := strings.TrimSpace(r.Header.Get(httpauth.AppHeader)); hdr != "" {
		app = types.ClaimedApp(hdr)
	}
	ctx := types.WithApp(r.Context(), app)
	ctx = types.WithAppRef(ctx, strings.TrimSpace(r.Header.Get(httpauth.AppRefHeader)))
	return ctx
}

// gatewayAppLabel 把 ctx 上的 APP 标识渲染成日志字段, 空值归一到 unknown ——
// 与 types.DefaultAppID 同一口径, 但**不**把未携带头伪装成某个具体 APP。
func gatewayAppLabel(r *http.Request) string {
	if r == nil {
		return "unknown"
	}
	return orDefault(strings.TrimSpace(types.AppFromContext(r.Context())), "unknown")
}

type gateway struct {
	registry  *modelconfig.ProviderRegistry
	resolver  *modelconfig.ConfigResolver
	tryPrefix string

	// lastGood 记住每个会话最近一次**成功解析且已声明**的别名, 供未声明的模型名兜底。
	//
	// 为什么按会话记而不是只备一个全局默认: 子 agent 派发时模型自己往 Agent 工具的
	// model 字段里填名字 (CLI 侧该字段是无 enum 的自由字符串, 见 pkg/agent/agent.go 的
	// InputSchema), 填出来的常常是它"以为"该用的模型。此时最贴近事实的答案是
	// "这个会话正在用什么" —— 子 agent 与父会话共用 X-Claude-Code-Session-Id,
	// 所以按会话记就等于"继承父会话的模型"。
	//
	// 只记已声明的别名, 于是这张表里永远不会出现网关没有的名字。
	lastGood map[string]lastGoodEntry
	lgMu     sync.Mutex

	// featureStore 负责 Responses WebSocket 等网关特性的检测/质量事件落盘。
	// 为 nil 时（测试或初始化失败）只是不落盘，不影响请求路径。
	featureStore *gatewaytelemetry.Store

	// overthinkStore 负责思考控制/大思考遥测 (feature="overthinking") 独立分片落盘。
	// 与 featureStore 完全隔离; stateDir / 计数器供 /admin/overthinking/health 展示。
	overthinkStore       *gatewaytelemetry.Store
	stateDir             string
	overthinkRecorded    int64 // 由 sync/atomic 读写
	overthinkWriteErrors int64 // 由 sync/atomic 读写
}

// lastGoodEntry 一次会话级的成功解析记录。
type lastGoodEntry struct {
	alias string
	at    time.Time
}

// lastGoodTTL / lastGoodMax 给 lastGood 定界。
// 不设 TTL 与上限的话, 这张表会随会话数单调增长 —— 长跑进程里那就是一条稳定的内存泄漏。
const (
	lastGoodTTL = 24 * time.Hour
	lastGoodMax = 4096
)

// rememberGood 记下某会话最近一次成功解析的别名, 并顺手做过期清理。
func (g *gateway) rememberGood(session, alias string) {
	if session == "" || alias == "" {
		return
	}
	g.lgMu.Lock()
	defer g.lgMu.Unlock()
	if g.lastGood == nil {
		g.lastGood = make(map[string]lastGoodEntry, 64)
	}
	now := time.Now()
	// 清理与写入放在同一把锁里: 分成两次加锁的话, 中间那段窗口里表是超限的。
	for k, e := range g.lastGood {
		if now.Sub(e.at) > lastGoodTTL {
			delete(g.lastGood, k)
		}
	}
	// 清完仍超上限: 再删最旧的一批。删到上限的 3/4, 免得每来一个新会话都要全表扫一遍。
	if len(g.lastGood) >= lastGoodMax {
		type kv struct {
			k string
			t time.Time
		}
		all := make([]kv, 0, len(g.lastGood))
		for k, e := range g.lastGood {
			all = append(all, kv{k, e.at})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
		for i := 0; i < len(all)-lastGoodMax*3/4; i++ {
			delete(g.lastGood, all[i].k)
		}
	}
	g.lastGood[session] = lastGoodEntry{alias: alias, at: now}
}

// sessionKey 取本请求的会话键 (与 opencodeSessionID 同源), 空串表示拿不到会话身份。
func sessionKey(r *http.Request) string {
	return normalizeSessionKey(strings.TrimSpace(r.Header.Get(claudeSessionHeader)))
}

// fallbackForModel 决定一个**未声明**的模型名该被换成什么。
//
// 顺序: 本会话上次成功用过的 → 全局默认。两者都没有则返回 false, 调用方按原样报错 ——
// 兜底不是"无论如何都得放行", 配错了就该看得见地失败。
func (g *gateway) fallbackForModel(r *http.Request) (modelconfig.ResolvedConfig, string, bool) {
	sess := sessionKey(r)
	if sess != "" {
		g.lgMu.Lock()
		e, ok := g.lastGood[sess]
		g.lgMu.Unlock()
		if ok && time.Since(e.at) <= lastGoodTTL {
			if rc, good := g.registeredOnly(e.alias); good {
				return rc, sess, true
			}
		}
	}
	// 冷会话 (新会话的第一个请求就是子 agent) 没有记忆, 退到全局默认。
	//
	// 这里用 ResolveAlias(DefaultAlias()) 而不是 Resolve("", ""): 后者末尾会调
	// ApplyGatewayOverride, 网关进程若自己设了 CLAUDE_GO_LLM_GATEWAY, 兜底结果会被
	// 改指到网关自己。DefaultAlias 读的是 GlobalConfig.DefaultModelAlias, 由
	// feishu.ToModelConfigJSON 从 config.json 的 ai.modelAlias 翻译而来。
	if def := g.resolver.DefaultAlias(); def != "" {
		if rc, good := g.registeredOnly(def); good {
			return rc, sess, true
		}
	}
	return modelconfig.ResolvedConfig{}, sess, false
}

// orDefault 空串时返回默认值 d, 否则原样返回 s (仅用于日志等可读性场景)。
func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// registeredOnly 解析别名, 且要求它是 config.json 里**声明过**的模型。
//
// 判据取 registry.GetModel(alias) != nil —— ModelEntry 只在 provider 的 models 段里
// 有该键时才建 (见 pkg/agent/modelconfig/types.go 的 RegisterProvider), 所以它正是
// "声明过"的精确判据。
//
// 为什么不能沿用原先那套 "baseURL/apiKey/providerName 三者齐全" 的判据:
// resolver.resolveAlias 查不到 ModelEntry 时会退到 splitAlias + GetProvider, 于是
// **只要 provider 名存在**, 任何后缀都能凑齐这三个字段。实测 "opencode:claude-opus-4-8"
// (opencode 的 33 个模型里没有任何 claude) 就被这样放行, 一路透传上游换回 401
// "Model claude-opus-4-8 is not supported" —— 子 agent 派发失败、主会话徽章报
// "上游异常" 的根因就在这里。字段齐 != 模型存在, 这两件事必须分开判。
func (g *gateway) registeredOnly(alias string) (modelconfig.ResolvedConfig, bool) {
	if g.registry.GetModel(alias) == nil {
		return modelconfig.ResolvedConfig{}, false
	}
	rc := g.resolver.ResolveAlias(alias)
	if rc.BaseURL == "" || rc.APIKey == "" || rc.ProviderName == "" {
		return rc, false
	}
	return rc, true
}

// resolveModel 解析 model 字符串为 ResolvedConfig。
// 规则: 先按完整别名 (provider:model) 精确查找; 未命中且无冒号时, 用 default-prefix 拼接重试。
//
// 三个候选分支全部经 registeredOnly, 判据统一 —— 漏一个分支就等于没修。
func (g *gateway) resolveModel(model string) (modelconfig.ResolvedConfig, error) {
	if model == "" {
		return modelconfig.ResolvedConfig{}, fmt.Errorf("model 为空")
	}
	if rc, ok := g.registeredOnly(model); ok {
		return rc, nil
	}
	if !strings.Contains(model, ":") {
		// 裸模型名: claude-go 客户端走 ProviderName(后半段) 路径时只发裸名。
		// 先全表反查 alias (如 "k3" -> "kimi:k3"), 再退 default-prefix;
		// 否则非默认前缀 provider (kimi 等) 的模型会被 404/误路由到默认上游。
		if alias := g.registry.LookupAliasByModelName(model); alias != model {
			if rc3, ok := g.registeredOnly(alias); ok {
				return rc3, nil
			}
		}
		if g.tryPrefix != "" {
			if rc2, ok := g.registeredOnly(g.tryPrefix + ":" + model); ok {
				return rc2, nil
			}
		}
	}
	return modelconfig.ResolvedConfig{}, fmt.Errorf("model %q 未在 providers 中声明 (注册表里没有这个模型)", model)
}

// buildClient 按 resolved 配置构造 api.Client (协议 + 模型级代理)。
// 与 cmd/claude-go/main.go 的 client 构造逻辑保持一致。
func buildClient(rc modelconfig.ResolvedConfig) *api.Client {
	baseURL := strings.TrimRight(rc.BaseURL, "/")
	// upstreambaseUrl 是模型级出站根地址覆盖 (聚合上游把不同 wire 分在不同 base 下)。
	// 与 cmd/claude-go 的 buildRoutes 同语义: 非空即替换, 空则用 provider baseUrl。
	if b := strings.TrimRight(strings.TrimSpace(rc.UpstreamBaseURL), "/"); b != "" {
		baseURL = b
	}
	if strings.HasSuffix(baseURL, "/anthropic") || strings.HasSuffix(baseURL, "/compatible-mode") {
		baseURL += "/v1"
	}
	var c *api.Client
	if api.IsLocalEndpoint(baseURL) {
		c = api.NewOllamaClient(baseURL, rc.ProviderName)
		c.APIKey = rc.APIKey
	} else {
		c = api.NewClient(baseURL, rc.APIKey, rc.ProviderName)
	}
	c.Protocol = rc.Protocol
	// gatewayProtocol 只覆盖网关转发时的出站传输 (客户端仍对网关说 Anthropic)。
	// 空 = 沿用 protocol; 目前唯一取值 openai-responses-ws 会走 WS 增量连接池。
	if gp := strings.TrimSpace(rc.GatewayProtocol); gp != "" {
		c.Protocol = gp
	}
	c.ReasoningPlayback = rc.ReasoningPlayback
	c.SetProxy(rc.Proxy)

	// 重试配置 (模型级可配置, 与透传路径同一套默认值)。
	//
	// 这里**不能**沿用 api.Client 的历史默认 (4 次 / 3s / 60s, 不含 400):
	// 用户明确要求"网关的大模型出错后不要直接失败, 包括 400"。同一个网关的
	// 三条路径 (anthropic 透传 / OpenAI 格式透传 / 协议翻译) 必须给出同一份
	// 默认语义, 否则同一个 400 在加不加 protocol 之间表现不同, 这种差异没人
	// 能解释。所以统一走 api.RetryPolicyFromConfig:
	//
	//	retryCount    0 → 网关默认 2 次; -1 → 显式禁用; >0 → 该次数
	//	retryBaseSec  0 → 1s;  retryMaxSec 0 → 8s
	//	retryStatuses 空 → 默认集合 (含 400)
	//
	// -1 翻译成 api.Client 的负数语义 (<0 ⇒ 0 次尝试重试)。
	rp := api.RetryPolicyFromConfig(rc.RetryCount, rc.RetryBaseSec, rc.RetryMaxSec, rc.RetryStatuses)
	if rc.RetryCount < 0 {
		c.RetryCount = -1
	} else {
		c.RetryCount = rp.MaxRetries
	}
	c.RetryBase = rp.Base
	c.RetryMax = rp.Max
	if len(rc.RetryStatuses) > 0 {
		c.RetryStatuses = append([]int(nil), rc.RetryStatuses...)
	} else {
		c.RetryStatuses = api.DefaultGatewayRetryStatuses()
	}

	c.Tag = "anthropic-gateway"
	if rc.FirstTokenTimeoutSec != 0 {
		// 显式 firstTokenTimeoutSec 覆盖默认 (本地 Ollama 的 300s 在无模型级配置时保留)。
		c.FirstTokenTimeout = time.Duration(rc.FirstTokenTimeoutSec) * time.Second
	}
	if rc.RetryBudgetSec != 0 {
		c.RetryBudget = time.Duration(rc.RetryBudgetSec) * time.Second
	}
	// ThinkingPolicy 交给 api.Client 在协议翻译层统一应用一次 (ApplyToRequest +
	// Responses/OpenAI 字段映射都在 api.Client 内部完成), 网关不在出站前重复改写。
	c.ThinkingPolicy = rc.ThinkingPolicy
	// 网关绝不开启跨模型自动切换: 所有失败 (含配额耗尽 429) 都在当前模型原地快速失败。
	c.AutoFallbackEnabled = false
	return c
}

// validateBlockSupport 检查 user 消息的块类型能否被目标协议承载, 不能则返回带
// 模型名/协议/块类型的错误。这是"不静默丢块"契约的网关侧实现:
//
//   - 透传 (anthropic 协议) 不做校验 —— 块原样到达上游, 上游的支持与否是事实
//     本身, 它的 400 是真实信号;
//   - openai 翻译: text/image/tool_result 可承载, document (PDF) 等其余类型拒绝;
//   - openai-responses 翻译: 同上 (image 经 input_image 承载, 见 pkg/api/responses.go)。
//
// 静默丢弃的代价是"用户以为模型看到了文件, 实际没有" —— 数据质量事故,
// 必须在这里变成一条写进日志、返回给客户端的明确错误。
func validateBlockSupport(messages []types.APIMessage, protocol, alias string) error {
	if protocol == "" || protocol == "anthropic" {
		return nil
	}
	for _, m := range messages {
		if m.Role != "user" {
			continue
		}
		var blocks []types.ContentBlock
		if err := json.Unmarshal(m.Content, &blocks); err != nil {
			continue // 纯字符串 content 没有块, 无从校验
		}
		for _, b := range blocks {
			switch b.Type {
			case types.ContentBlockText, types.ContentBlockImage, types.ContentBlockToolResult:
				// 两种翻译协议都能承载
			case types.ContentBlockVideo:
				// chat/completions 以 video_url 承载 (仅 native 模型会走到这里);
				// responses 未验证原生视频块, 正常会在网关前置阶段被抽帧。
				if protoName(protocol) != "openai" {
					return fmt.Errorf("模型 %s (%s 协议) 不支持原生 video 内容块 —— 请把模型 video 标为 frames 或改用支持视频的模型", alias, protoName(protocol))
				}
			default:
				return fmt.Errorf("模型 %s (%s 协议) 不支持 %q 内容块 —— PDF/文件类输入请改用 anthropic 协议模型 (如 claude-haiku-5-5)", alias, protoName(protocol), b.Type)
			}
		}
	}
	return nil
}

// handleMessages Anthropic /v1/messages 入口: 解析模型 (未声明则按会话回退) 后按协议分派。
//
// 算法解读：
//
//	原理：这是 Claude Code CLI 唯一的出站协议入口。函数先做模型解析 (精确别名 → 裸名反查
//	      → default-prefix 兜底, 三个候选分支全部经 registeredOnly), 再按 rc.Protocol 二分支:
//	      protocol 为空或 "anthropic" 走**逐字节透传**, 其余 (openai / openai-responses) 交给
//	      pkg/api 的翻译器 —— 流式走 streamMessages, 非流式走 SendMessage。
//	关键不变量：透传分支必须先把 model 改写为 "provider:model" 限定名 —— opencode 这类聚合
//	      上游按限定名路由, 裸名会被拒 (Model k3 is not supported); 已是限定名时改写为同值,
//	      无副作用。翻译分支则必须把 http.Client.Timeout 归一到 --upstream-timeout: NewClient
//	      默认 5min 会先于 ctx 上限误掐长推理 (omen 可达 7+ min 才首 token)。
//	代价与边界：透传分支不重编码, tool_choice / stop_sequences / metadata 等字段原样保留,
//	      保真度最高; 翻译分支经 api 层重建请求, 换来的是非 anthropic 协议模型也能被 CLI 使用。
//	设计权衡：未声明的模型名不直接报错, 而是按会话回退到上次成功用过的别名 —— 子 agent 派发时
//	      常填它"以为"该用的名字, 兜底到父会话的模型比 404 更贴近事实, 且回退日志同时记下原名
//	      与新名, 事后能数出拦截次数而不是只看到"没报错"。
func (g *gateway) handleMessagesRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// 视频以 base64 内联时体积膨胀 4/3: 64MB 视频约 85MB JSON, 留出余量到 128MB。
	body, err := io.ReadAll(io.LimitReader(r.Body, 128<<20))
	if err != nil {
		writeError(w, 400, "invalid_request_error", err.Error())
		return
	}
	var req types.APIRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, 400, "invalid_request_error", "解析请求体失败: "+err.Error())
		return
	}
	gatewayRequestTraceFrom(r).setModel(req.Model, "", req.Stream)

	rc, err := g.resolveModel(req.Model)
	if err != nil {
		sub, sess, ok := g.fallbackForModel(r)
		if !ok {
			writeError(w, 404, "model_not_found", err.Error())
			return
		}
		// 这条日志是本次修复的验收面: 它同时记录了"原来是什么名字"与"换成了什么",
		// 所以事后能数出拦截次数, 而不是只能看到"没报错了"。
		log.Printf("[anthropic-gateway] 模型名 %q 未在 providers 中声明 → 按会话回退到 %s (session=%s)",
			req.Model, sub.Alias, orDefault(sess, "(无会话头)"))
		req.Model = sub.Alias // 换掉后, 下面的透传改写/日志与事实上游一致
		rc = sub
	} else {
		g.rememberGood(sessionKey(r), rc.Alias)
	}
	gatewayRequestTraceFrom(r).setModel(req.Model, rc.ProviderName, req.Stream)
	// app= 是本网关**唯一**可事后核对的 APP 归因证据: 翻译层不做鉴权, 自报头在这里
	// 落成 claimed:<id> 后只写进 ctx 再转给上游 —— 不印出来的话, "这个 APP 的请求到底
	// 带没带标签"在日志里完全不可见 (上游 opencode 会把未知头丢掉)。纯 id 表示身份
	// 由 ctx 背书 (claude-go 内部转发), claimed: 表示仅自报头, unknown 表示没带。
	// transport 是**真正出站**的传输: gatewayProtocol 非空时覆盖 protocol (见 buildClient)。
	// 两者都打印, 才能从日志区分"客户端协议"与"网关选了什么线上形状" —— 否则
	// openai-responses 与 openai-responses-ws 在日志里长得一模一样。
	transport := outboundTransport(rc)
	requestTrace := gatewayRequestTraceFrom(r)
	requestTrace.setFeatureContext(
		rc.Alias, rc.ProviderName, rc.AliasOf, rc.Provider, rc.Protocol,
		transport, transport, gatewayAppLabel(r), requestSessionHeader(r),
	)
	initOverthinkingTrace(requestTrace, r, req, rc.ProviderName)
	// 视频策略: 按 config 的 video 标注决定原生/抽帧/拒绝。
	//   native  → anthropic 透传 (kimi 官方 coding 端点实测接受 video 块);
	//             opencode 透传会 400, 视频请求改走 openai 翻译 (video_url);
	//   frames  → 抽帧为「时间戳 + 图像」有序序列后走原路径;
	//   none    → 明确 400, 不把视频悄悄丢掉。
	videoForceOpenAI := false
	if nVideo := videoBlockCount(req.Messages); nVideo > 0 {
		plan, verr := resolveVideoPlan(rc.Video, transport, rc.Alias, isOpenCodeUpstream(rc), nVideo)
		if verr != nil {
			writeError(w, 400, "unsupported_video", verr.Error())
			return
		}
		if plan.mode == "frames" {
			transformed, changed, summary, ferr := applyVideoFrames(req.Messages)
			if ferr != nil {
				writeError(w, 400, "video_frames_failed", ferr.Error())
				return
			}
			if changed {
				req.Messages = transformed
				body, err = replaceBodyMessages(body, transformed)
				if err != nil {
					writeError(w, 400, "invalid_request_error", "重写视频抽帧消息失败: "+err.Error())
					return
				}
				log.Printf("[anthropic-gateway] video frames model=%s videos=%d (%s) → %s", rc.Alias, nVideo, summary, protoName(transport))
			}
		}
		if plan.forceOpenAI {
			// opencode 的 Anthropic 端点不支持原生 video, 同一账户的
			// chat/completions 接受 video_url; 仅本请求改走翻译路径。
			transport = "openai"
			videoForceOpenAI = true
			requestTrace.setDispatchTransport(transport)
			log.Printf("[anthropic-gateway] video native via openai translation model=%s videos=%d", rc.Alias, nVideo)
		}
	}
	log.Printf("[anthropic-gateway] request_id=%s app=%s model=%s resolved=%s protocol=%s transport=%s proxy=%s stream=%v messages=%d tools=%d",
		gatewayRequestTraceFrom(r).id, gatewayAppLabel(r), req.Model, rc.ProviderName, protoName(rc.Protocol), protoName(transport), rc.Proxy, req.Stream, len(req.Messages), len(req.Tools))

	// 向量/决策模型不在对话面上: 按翻译路径发出去只会换来一个与原因无关的上游错误。
	if rejectNonChatProtocol(w, rc) {
		return
	}

	// 思考策略: bridge_anthropic 开启且入站 thinking.type == "disabled" 时, 仅本次请求
	// 强制切到原生 Anthropic 透传 (/messages), 保留 thinking.disabled 原样发给上游 ——
	// 不修改 rc / 注册表, 也绝不切换模型。
	pol := g.thinkingPolicyForResolved(rc)
	if bridgeToAnthropic(pol, thinkingpolicy.ParseRequested(req.Thinking, req.OutputConfig), transport, rc.BaseURL, videoForceOpenAI) {
		transport = "anthropic"
		requestTrace.setDispatchTransport("anthropic")
		requestTrace.addAppliedPolicies("disabled_bridge_anthropic")
		log.Printf("[anthropic-gateway] bridge_anthropic model=%s 入站 thinking=disabled, 本次改走原生 Anthropic %s/messages (未切换模型)",
			rc.Alias, strings.TrimRight(rc.BaseURL, "/"))
	}

	// anthropic 协议模型 → 原样透传 (保真, 避免重编码丢 metadata/tool_choice/stop_sequences 等)。
	// 判据是**出站传输**而不是客户端协议: gatewayProtocol 可以把一个 anthropic 协议
	// (protocol 为空) 的模型改走翻译传输 (例: deepseek-v4.1-flash 走 Responses WS)。
	if transport == "" || transport == "anthropic" {
		// 裸名请求 (客户端 ProviderName 路径) 须把 model 改写为限定别名再透传:
		// opencode/kimi 这类聚合上游按 "provider:model" 限定名路由, 裸名会被拒
		// ("Model k3 is not supported")。已是限定名时改写为同值, 无副作用。
		body = rewriteModelField(body, rc.Provider+":"+rc.ProviderName)
		g.proxyPassthrough(w, r, body, rc)
		return
	}

	client := buildClient(rc)
	if client.ThinkingPolicy == nil {
		client.ThinkingPolicy = pol
	}
	// 翻译路径真正出站由 api.Client.ThinkingPolicy 应用一次; 这里只在浅拷贝上预演
	// 得到 effective thinking 供 trace 展示, 绝不改动交给 api.Client 的 req / requestOpts。
	requestTrace.previewThinkingOut(req, pol, transport)
	// 翻译分派前的块承载预校验: 翻译器 (pkg/api) 自身对承载不了的 user 块也会响
	// 错误, 但那里报不出**解析后的模型名与协议**, 且流式路径的错误文本到不了
	// claude CLI (streamMessages 只补 message_stop)。在这里统一 400, 信息带着
	// 模型与协议, stream/non-stream 走同一条拒绝路径, 响应头未写、随时可 400。
	if videoForceOpenAI {
		client.Protocol = "openai"
	}
	if err := validateBlockSupport(req.Messages, transport, rc.Alias); err != nil {
		writeError(w, 400, "unsupported_block", err.Error())
		return
	}
	// NewClient 默认把 http.Client.Timeout 设为 5min (300s), 会先于上面 ctx 上限
	// 误掐长推理 (omen 可达 7+ min 才首 token); 归一到 --upstream-timeout。
	// WithToolChoiceAny 只是 Client 值拷贝、共享同一个 *http.Client 指针, 此覆盖在克隆后仍生效。
	if *upstreamTimeout > 0 && client.Client != nil {
		client.Client.Timeout = *upstreamTimeout
	}
	if req.ToolChoice != nil && req.ToolChoice.Type == "any" {
		// 客户端显式要求"必须调用工具": OpenAI 侧无等价字段, 由 api 层把 tool_choice 钉成 any
		client = client.WithToolChoiceAny()
	}

	// opencode 上游 (zen/go) 要求每个请求带 x-opencode-session (会话级稳定 ID) 与
	// 自有 User-Agent, 缺失会被拒 400 MissingSessionID。Claude Code CLI 出站请求自带
	// X-Claude-Code-Session-Id (每对话稳定), 原样透传最贴合 opencode 的会话语义;
	// 该头缺失时兜底生成随机 ID (仍能消除 400, 代价仅是跨请求缓存/路由不共享)。
	if isOpenCodeUpstream(rc) {
		// 必须用 Header.Set 写规范键名: 直接写字面量 map 的 key 是小写
		// "x-opencode-session", 而 ExtraHeaders.Get 会把入参规范成
		// X-Opencode-Session 再查 map —— 永远查不到, 导致 responsesSessionID()
		// 与 WS 池键退回 ConversationFingerprint (gw-*), 每个会话被拆成多个
		// 缓存分片、WS 段冷启动。Set 让键名规范化, 读写同键。
		h := http.Header{}
		h.Set(api.OpencodeSessionHeader, opencodeSessionID(r, rc.ProviderName+"\n"+strings.Join(extractSystem(req.System), "\n")))
		h.Set("User-Agent", "anthropic-gateway/"+gatewayVersion)
		client.ExtraHeaders = h
	}

	// 协议翻译路径的 attempts/status 以 api 层真实调用记录为准，不从下游状态反推。
	// StreamMessage 的指标 deferred 在 channel close 之后执行，所以正常流结束时
	// 还要等这次 record，避免最终日志偶发 attempts=0。
	metricDone := make(chan struct{}, 1)
	previousMetricsHook := client.OnLLMMetrics
	client.OnLLMMetrics = func(rec api.LLMCallRecord) {
		gatewayRequestTraceFrom(r).observeAPI(rec)
		select {
		case metricDone <- struct{}{}:
		default:
		}
		if previousMetricsHook != nil {
			previousMetricsHook(rec)
		}
	}

	systemPrompt := extractSystem(req.System)
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 16384
	}

	// 翻译路径单次调用的硬上限用 --upstream-timeout (默认 30min)。omen-alpha 等
	// 隐藏推理模型先烧数万 reasoning token 才吐正文, 原来 10min 的 ctx 会误掐 (502)。
	// 把请求 ctx 带过来: app 维度要靠它透传 (types.WithApp 打在 r.Context) 上,
	// 与上游 LLMCallRecord 的 stamping 同源 (pkg/api/client.go 的 streamRec.App / rec.App)。
	ctx, cancel := context.WithTimeout(r.Context(), *upstreamTimeout)
	defer cancel()

	// thinking / output_config / context_management / metadata / service_tier
	// 等顶层字段必须随请求传到翻译层, 否则在 main 这里就被截断丢失。
	requestOpts := types.OptionsFromRequest(req)
	if req.Stream {
		if g.streamMessages(ctx, w, client, req.Messages, systemPrompt, req.Tools, maxTokens, requestTrace, requestOpts) {
			<-metricDone
		}
		return
	}
	resp, err := client.SendMessage(ctx, req.Messages, systemPrompt, req.Tools, maxTokens, requestOpts)
	if err != nil {
		requestTrace.observeUpstreamError(err)
		writeUpstreamError(w, err)
		return
	}
	observeResponseOutput(requestTrace, resp)
	requestTrace.observeNonStreamResponse(resp)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// streamMessages 把 api.Client.StreamMessage 返回的 Anthropic StreamDelta 事件
// 以 SSE 原样转发给 claude CLI, 并补发 message_stop (翻译器只发到 message_delta)。
// 返回值只表示上游事件流已正常走到关闭；此时调用方才等待最终请求指标。
func (g *gateway) streamMessages(ctx context.Context, w http.ResponseWriter, client *api.Client, messages []types.APIMessage, systemPrompt []string, tools []types.APITool, maxTokens int, trace *gatewayRequestTrace, opts ...types.RequestOptions) bool {
	eventCh, errCh := client.StreamMessage(ctx, messages, systemPrompt, tools, maxTokens, opts...)

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return false
	}

	bw := bufio.NewWriter(w)
	headersWritten := false
	writeSSEHeaders := func() {
		if headersWritten {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		headersWritten = true
	}
	seenStop := false
	var upstreamErr error
	writeRawEvent := func(event string, payload any) error {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(bw, "event: %s\ndata: %s\n\n", event, data); err != nil {
			return err
		}
		bw.Flush()
		flusher.Flush()
		return nil
	}
	writeEvent := func(delta types.StreamDelta) error {
		if err := writeRawEvent(delta.Type, delta); err != nil {
			return err
		}
		if delta.Type == "message_stop" {
			seenStop = true
		}
		return nil
	}
	writeUpstreamSSEError := func(err error) error {
		etype := "upstream_error"
		msg := ""
		if err != nil {
			msg = err.Error()
			if api.IsPromptTooLongError(err) {
				etype = "invalid_request_error"
				msg = api.PromptTooLongMessage(err)
			}
		}
		return writeRawEvent("error", map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    etype,
				"message": msg,
			},
		})
	}
	finishStream := func() error {
		var firstErr error
		if upstreamErr != nil {
			if werr := writeUpstreamSSEError(upstreamErr); werr != nil && firstErr == nil {
				firstErr = werr
			}
		}
		if !seenStop {
			if _, err := fmt.Fprintf(bw, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"); err != nil && firstErr == nil {
				firstErr = err
			}
			bw.Flush()
			flusher.Flush()
		}
		if _, err := fmt.Fprintf(bw, "data: [DONE]\n\n"); err != nil && firstErr == nil {
			firstErr = err
		}
		bw.Flush()
		flusher.Flush()
		return firstErr
	}

	// 延迟写 SSE 响应头: prompt_too_long 等"首个事件前就失败"的上游错误必须
	// 能以 HTTP 400 + JSON 错误返回 (Claude Code CLI 只在 invalid_request_error
	// 文案含 prompt is too long 时触发紧急压缩; 一旦先写了 200 SSE 只能看到断流)。
	started := false
	ctxDoneCh := ctx.Done()
	for eventCh != nil || errCh != nil {
		select {
		case <-ctxDoneCh:
			ctxDoneCh = nil
			if upstreamErr == nil {
				upstreamErr = ctx.Err()
			}
		case err, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if err != nil && upstreamErr == nil {
				upstreamErr = err
			}
		case delta, ok := <-eventCh:
			if !ok {
				eventCh = nil
				continue
			}
			if !started {
				writeSSEHeaders()
				started = true
			}
			if err := writeEvent(delta); err != nil {
				log.Printf("[anthropic-gateway] SSE 写入失败: %v", err)
				return false
			}
			observeDeltaOutput(trace, delta)
			trace.observeThinkDelta(delta)
		}
	}

	if !started {
		if upstreamErr != nil {
			trace.observeUpstreamError(upstreamErr)
			writeUpstreamError(w, upstreamErr)
			return true
		}
		// 正常但没有任何事件: 仍按旧行为输出一个空 SSE 骨架。
		writeSSEHeaders()
	}
	if upstreamErr != nil {
		trace.observeUpstreamError(upstreamErr)
	}
	if err := finishStream(); err != nil {
		log.Printf("[anthropic-gateway] SSE 收尾写入失败: %v", err)
		return false
	}
	return true
}

// requestWantsStream 只看入站请求体的 stream 字段。解析失败按非流式处理 ——
// 非流式没有"首字节"语义 (客户端要整包), 由 http.Client.Timeout 兜底。
func requestWantsStream(body []byte) bool {
	var probe struct {
		Stream bool `json:"stream"`
	}
	return json.Unmarshal(body, &probe) == nil && probe.Stream
}

// firstByteBudget 本次请求的首字节预算。模型级 firstTokenTimeoutSec 优先, 否则用
// 旗标默认值; 非正值表示关闭 (返回 0)。
func firstByteBudget(rc modelconfig.ResolvedConfig) time.Duration {
	if rc.FirstTokenTimeoutSec < 0 {
		return 0
	}
	if rc.FirstTokenTimeoutSec != 0 {
		return time.Duration(rc.FirstTokenTimeoutSec) * time.Second
	}
	if *firstByteTimeout <= 0 {
		return 0
	}
	return *firstByteTimeout
}

// readFirstChunk 在 budget 内读到第一块响应体 (或 EOF)。Read 本身不响应 timer,
// 所以读放独立 goroutine; 超时先关 body 再返回 —— 关闭会让阻塞的 Read 立刻出错,
// goroutine 把结果投进带缓冲的 channel 后退出, 不泄漏。buf 只在成功分支被读取,
// channel 接收提供 happens-before, 无数据竞争。
func readFirstChunk(body io.ReadCloser, buf []byte, budget time.Duration) (n int, err error, timedOut bool) {
	type chunk struct {
		n   int
		err error
	}
	ch := make(chan chunk, 1)
	go func() {
		n, err := body.Read(buf)
		ch <- chunk{n, err}
	}()
	t := time.NewTimer(budget)
	defer t.Stop()
	select {
	case c := <-ch:
		return c.n, c.err, false
	case <-t.C:
		_ = body.Close()
		return 0, nil, true
	}
}

// proxyPassthrough anthropic 协议模型原样转发上游 /v1/messages, 响应逐字节回传
// (流式/非流式都保持上游原样, 不重编码)。唯一改写: model 字段剥掉 provider 前缀
// (opencode 上游只认裸 ID, "opencode:minimax-m3" 会被拒 401 ModelError)。
func (g *gateway) proxyPassthrough(w http.ResponseWriter, r *http.Request, body []byte, rc modelconfig.ResolvedConfig) {
	baseURL := strings.TrimRight(rc.BaseURL, "/")
	upstream := baseURL + "/messages"

	// ThinkingPolicy 透传侧只应用 Anthropic 原子能力 (幂等, 未触发时逐字节原样)。
	// bridge_anthropic 切到本函数时, 目标 URL 仍是 provider 原生根地址 rc.BaseURL +
	// "/messages", 而不是模型级 UpstreamBaseURL (WS/Responses 根地址) —— 后者绝不在此使用。
	pol := g.thinkingPolicyForResolved(rc)
	forwardBody := rewriteModelField(body, rc.ProviderName)
	// 先在**未改写**的 body 副本上预演策略拿到本次实际生效的 applied_policies 与 out 摘要，
	// 再改写真实出站 body；否则 ApplyAnthropicJSONBody 改完后幂等预演会返回空 Applied。
	requestTrace := gatewayRequestTraceFrom(r)
	requestTrace.notePassthroughModel(body, rc.ProviderName)
	if requestTrace != nil {
		reqCopy := types.APIRequest{}
		_ = json.Unmarshal(forwardBody, &reqCopy)
		eff := thinkingpolicy.ApplyToRequest(&reqCopy, pol)
		requestTrace.setThinkingOut(eff.ThinkingType, eff.Effort, eff.Applied)
		requestTrace.setDispatchTransport("anthropic")
	}
	forwardBody = thinkingpolicy.ApplyAnthropicJSONBody(forwardBody, pol)

	// 模型级代理: 复用与翻译路径相同的代理语义 (http://host:port)。
	client := &http.Client{Timeout: 10 * time.Minute}
	if rc.Proxy != "" {
		if pu, perr := neturl.Parse(rc.Proxy); perr == nil && pu.Host != "" && (pu.Scheme == "http" || pu.Scheme == "https") {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.Proxy = http.ProxyURL(pu)
			client.Transport = tr
		}
	}

	// 首字节闸门 (仅流式, 见 firstByteTimeout 注释): 从收到请求开始计时, 跑在
	// 一个可取消子 ctx 上 —— 预算耗尽就取消上游请求, DoWithRetry 立刻收尾。
	streaming := requestWantsStream(body)
	budget := firstByteBudget(rc)
	started := time.Now()
	ctx := r.Context()
	var (
		cancelWake context.CancelFunc
		fbTimer    *time.Timer
	)
	if streaming && budget > 0 {
		ctx, cancelWake = context.WithCancel(r.Context())
		defer cancelWake()
		fbTimer = time.AfterFunc(budget, cancelWake)
	}

	// 重试必须发生在**写任何响应头/字节之前**: 一旦开始回传 2xx 流就不能再重试。
	// build 每次重建 request + body reader —— http.Request 的 Body 是一次性的。
	policy := api.RetryPolicyFromConfig(rc.RetryCount, rc.RetryBaseSec, rc.RetryMaxSec, rc.RetryStatuses)
	build := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream, bytes.NewReader(forwardBody))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", rc.APIKey)
		req.Header.Set("Authorization", "Bearer "+rc.APIKey)
		req.Header.Set("User-Agent", "anthropic-gateway/"+gatewayVersion)
		if tr := gatewayRequestTraceFrom(r); tr != nil {
			req.Header.Set("X-Request-ID", tr.id)
		}
		if v := r.Header.Get("anthropic-version"); v != "" {
			req.Header.Set("anthropic-version", v)
		}
		// opencode zen/go 原生 /v1/messages 同样强制要求 x-opencode-session (缺失 → 400)。
		if isOpenCodeUpstream(rc) {
			req.Header.Set("x-opencode-session", opencodeSessionID(r, ""))
		}
		// APP 来源标识透传: 直挂本网关的客户端 (moqi/askforge 经 18989) 在
		// stampAppContext 里被打上 claimed:<id>, 原样转给上游让 api 层同样能
		// 读到 (上游若是 claude-go 内部客户端路径, ctx 里已是 verified 身份)。
		if v := types.AppFromContext(r.Context()); v != "" && v != types.DefaultAppID {
			req.Header.Set(httpauth.AppHeader, v)
		}
		if v := types.AppRefFromContext(r.Context()); v != "" {
			req.Header.Set(httpauth.AppRefHeader, v)
		}
		return req, nil
	}

	resp, attempts, err := api.DoWithRetry(ctx, client, policy, build)
	requestTrace.observeUpstream(attempts, 0)
	if resp != nil {
		requestTrace.observeUpstream(attempts, resp.StatusCode)
	}
	fbExpired := false
	if fbTimer != nil && !fbTimer.Stop() {
		// 定时器已触发 (或正在触发): 头还没到就已超预算, 视为首字节超时。
		fbExpired = true
	}
	if err != nil {
		// ctx 取消: 客户端已经放弃, 不能再写第二次响应 (写了也无人接收, 且会
		// 在测试里表现为"取消后仍有一份 502 body")。
		if r.Context().Err() != nil {
			requestTrace.markCancelled()
			log.Printf("[anthropic-gateway] passthrough 已取消 (attempts=%d): %v", attempts, err)
			return
		}
		// 首字节预算耗尽 (我们的 cancelWake 触发的 ctx 取消) → 504 + 明确的错误帧,
		// 与真正的上游故障 (502) 区分开: 前者可重试, 后者才是链路坏了。
		if fbExpired || ctx.Err() != nil {
			log.Printf("[anthropic-gateway] passthrough 首字节超时 (预算=%s, attempts=%d): upstream=%s model=%s",
				budget, attempts, upstream, rc.ProviderName)
			requestTrace.markTransportError("upstream_first_byte_timeout")
			writeError(w, http.StatusGatewayTimeout, "upstream_first_byte_timeout",
				fmt.Sprintf("上游 %s 在 %s 内未返回任何字节 (model=%s)；可重试", upstream, budget, rc.ProviderName))
			return
		}
		requestTrace.markTransportError("upstream_error")
		writeError(w, 502, "upstream_error", err.Error())
		return
	}
	defer resp.Body.Close()
	defer func() {
		if r.Context().Err() != nil {
			requestTrace.markCancelled()
		}
	}()
	log.Printf("[anthropic-gateway] passthrough 最终 status=%d attempts=%d", resp.StatusCode, attempts)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 16*1024)

	// 首块必须在写响应头之前拿到: 一旦写了 200, 超时只能表现成"流被掐断", claude
	// 侧看到的是异常结束而不是一条可重试的错误。预算按**总时长**算 (等头 + 等首块),
	// 否则两段各给一份预算, 实际沉默上限翻倍。
	var pending []byte
	var pendingErr error
	if streaming && budget > 0 && resp.StatusCode < 400 {
		remaining := budget - time.Since(started)
		if fbExpired || remaining <= 0 {
			log.Printf("[anthropic-gateway] passthrough 首字节超时 (预算=%s, 头已到但无正文, attempts=%d): upstream=%s model=%s",
				budget, attempts, upstream, rc.ProviderName)
			requestTrace.markTransportError("upstream_first_byte_timeout")
			writeError(w, http.StatusGatewayTimeout, "upstream_first_byte_timeout",
				fmt.Sprintf("上游 %s 在 %s 内未返回响应正文 (model=%s)；可重试", upstream, budget, rc.ProviderName))
			return
		}
		n, rerr, timedOut := readFirstChunk(resp.Body, buf, remaining)
		if timedOut {
			log.Printf("[anthropic-gateway] passthrough 首字节超时 (预算=%s, attempts=%d): upstream=%s model=%s",
				budget, attempts, upstream, rc.ProviderName)
			requestTrace.markTransportError("upstream_first_byte_timeout")
			writeError(w, http.StatusGatewayTimeout, "upstream_first_byte_timeout",
				fmt.Sprintf("上游 %s 在 %s 内未返回响应正文 (model=%s)；可重试", upstream, budget, rc.ProviderName))
			return
		}
		pending, pendingErr = append([]byte(nil), buf[:n]...), rerr
	}

	// 错误响应必须在写下游状态码之前处理: 不可重试 429 / 配额耗尽 400 要改写成
	// HTTP 400 invalid_request_error, 一旦先写出上游的 429 就无法再改状态码。
	if resp.StatusCode >= 400 {
		g.handlePassthroughError(w, resp, requestTrace)
		return
	}

	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	if streaming || strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		// 流式回传: 逐块写 + flush 原字节, 同时旁路喂给 SSE 观察者 (不改动/不延迟转发字节)。
		writePassthroughSSE(w, flusher, resp, pending, pendingErr, started, requestTrace)
		return
	}
	// 非流式: 有界读入用于 FromResponse 观测, 完整原始字节原样转发给下游。
	writePassthroughNonStream(w, resp, pending, pendingErr, requestTrace)
}

// handleChatCompletions OpenAI Chat Completions 透传入口: claude-go 内部客户端
// (api.Client protocol=openai, 如 omen-alpha) 向 {网关}/chat/completions 发的是
// OpenAI 格式请求体, 网关无需翻译, 按模型解析上游后原样转发即可。
func (g *gateway) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	g.proxyOpenAIFormat(w, r, "/chat/completions")
}

// handleResponses OpenAI Responses API 透传入口 (muse-spark 等 protocol=openai-responses 模型)。
func (g *gateway) handleResponses(w http.ResponseWriter, r *http.Request) {
	g.proxyOpenAIFormat(w, r, "/responses")
}

// proxyOpenAIFormat OpenAI 系协议原样透传。入站已是 OpenAI 格式请求体 (与 Claude CLI
// 的 Anthropic 格式入口不同), 网关职责只有: 解析模型 → 解析上游 → 剥 provider 前缀 →
// 注入鉴权/会话头 → 转发到 {base}{upstreamPath} → 原样回传 (流式逐块 flush)。
func (g *gateway) proxyOpenAIFormat(w http.ResponseWriter, r *http.Request, upstreamPath string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// 视频以 base64 内联时体积膨胀 4/3: 64MB 视频约 85MB JSON, 留出余量到 128MB。
	body, err := io.ReadAll(io.LimitReader(r.Body, 128<<20))
	if err != nil {
		writeError(w, 400, "invalid_request_error", err.Error())
		return
	}
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &probe); err != nil || probe.Model == "" {
		writeError(w, 400, "invalid_request_error", "请求体缺少 model 字段")
		return
	}
	rc, err := g.resolveModel(probe.Model)
	if err != nil {
		sub, sess, ok := g.fallbackForModel(r)
		if !ok {
			writeError(w, 404, "model_not_found", err.Error())
			return
		}
		log.Printf("[anthropic-gateway] 模型名 %q 未在 providers 中声明 → 按会话回退到 %s (session=%s, path=%s)",
			probe.Model, sub.Alias, orDefault(sess, "(无会话头)"), upstreamPath)
		probe.Model = sub.Alias
		rc = sub
	} else {
		g.rememberGood(sessionKey(r), rc.Alias)
	}
	log.Printf("[anthropic-gateway] openai-passthrough model=%s resolved=%s path=%s",
		probe.Model, rc.ProviderName, upstreamPath)

	// 同 handleMessages: embeddings/systemone 模型不能从对话形状的入口发出去。
	if rejectNonChatProtocol(w, rc) {
		return
	}

	upstream := strings.TrimRight(rc.BaseURL, "/") + upstreamPath
	forwardBody := rewriteModelField(body, rc.ProviderName)

	// omen-alpha 等隐藏推理模型首 token 可达 7+ 分钟: 用 --upstream-timeout (默认 30min),
	// 不能用 proxyPassthrough 那样的 10min 短超时 (会中途 502 context deadline exceeded)。
	client := &http.Client{Timeout: *upstreamTimeout}
	if rc.Proxy != "" {
		if pu, perr := neturl.Parse(rc.Proxy); perr == nil && pu.Host != "" && (pu.Scheme == "http" || pu.Scheme == "https") {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.Proxy = http.ProxyURL(pu)
			client.Transport = tr
		}
	}

	// 与 proxyPassthrough 同一套重试: 写响应之前完成, build 每次重建 request。
	policy := api.RetryPolicyFromConfig(rc.RetryCount, rc.RetryBaseSec, rc.RetryMaxSec, rc.RetryStatuses)
	build := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstream, bytes.NewReader(forwardBody))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", rc.APIKey)
		req.Header.Set("Authorization", "Bearer "+rc.APIKey)
		req.Header.Set("User-Agent", "anthropic-gateway/"+gatewayVersion)
		// opencode zen/go 上游强制 x-opencode-session (缺失 → 400 MissingSessionID)。
		if isOpenCodeUpstream(rc) {
			req.Header.Set("x-opencode-session", opencodeSessionID(r, ""))
		}
		return req, nil
	}
	resp, attempts, err := api.DoWithRetry(r.Context(), client, policy, build)
	if err != nil {
		if r.Context().Err() != nil {
			log.Printf("[anthropic-gateway] openai-passthrough 已取消 (attempts=%d): %v", attempts, err)
			return
		}
		writeError(w, 502, "upstream_error", err.Error())
		return
	}
	defer resp.Body.Close()
	log.Printf("[anthropic-gateway] openai-passthrough 最终 status=%d attempts=%d", resp.StatusCode, attempts)

	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	if resp.StatusCode >= 400 {
		io.Copy(w, resp.Body)
		return
	}
	// 流式/非流式都原样回传, 逐块 flush, 不让客户端等完整响应。
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 16*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				log.Printf("[anthropic-gateway] openai-passthrough 回传写入失败: %v", werr)
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			break
		}
	}
	if flusher != nil {
		flusher.Flush()
	}
}

// handleModels 返回 OpenAI 风格的模型清单 {"object":"list","data":[别名...]}, 供客户端探活。
func (g *gateway) handleModels(w http.ResponseWriter, r *http.Request) {
	ids := g.registry.AllAliases()
	out := map[string]any{
		"object": "list",
		"data":   ids,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

// ─── 供应商额度查询 (webapp 模型选择页 Kimi/DeepSeek 页签的数据源) ─────────────
//
// GET /v1/usage?provider=kimi|deepseek
//
// 为什么放在网关: apiKey 只存在本网关的 config.json (webapp 后端不持有直连厂商
// 密钥), 查询必须从持有密钥的一侧转发。响应归一化成统一信封, 上游差异
// (Moonshot 的 profile 制 vs DeepSeek 的 balance_infos 制) 在这一层吸收,
// webapp 只认 balances / profile 两个可选槽位。
//
// 已知边界 (实测 2026-11-07, api.kimi.com/coding/v1):
//   - Kimi coding 订阅**没有**额度/余额 API —— /usage /quota /balance 全部 404,
//     只有 /me 账户档案 (昵称/等级)。订阅剩余额度只能去 kimi.com 控制台看,
//     这里如实返回 profile + note, 不编造数字。
//   - DeepSeek 有 /user/balance (在 API 根, 不在 /anthropic 子路径下)。
var usageCache = struct {
	sync.Mutex
	entries map[string]usageCacheEntry
}{entries: map[string]usageCacheEntry{}}

type usageCacheEntry struct {
	at   time.Time
	body []byte
}

// usageUpstreamURL 按 provider 名推导上游额度端点。返回空串表示该 provider
// 没有已知的额度端点 —— 调用方回显式报错, 而不是瞎猜一个 URL 打过去。
func usageUpstreamURL(p *modelconfig.ProviderConfig) (url, kind string) {
	base := strings.TrimRight(p.BaseURL, "/")
	switch p.Name {
	case "deepseek":
		// baseURL 是 anthropic 兼容子路径 (…/anthropic), 余额接口在 API 根。
		root := strings.TrimSuffix(base, "/anthropic")
		return root + "/user/balance", "balances"
	case "kimi":
		// Moonshot coding API: 只有账户档案, 没有额度接口 (实测)。
		return base + "/me", "profile"
	}
	return "", ""
}

func (g *gateway) handleUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("provider"))
	if name == "" {
		writePlainJSON(w, 400, map[string]any{"ok": false, "error": "缺少 provider 参数 (kimi|deepseek)"})
		return
	}

	usageCache.Lock()
	if e, ok := usageCache.entries[name]; ok && time.Since(e.at) < 60*time.Second {
		usageCache.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Usage-Cache", "hit")
		w.Write(e.body)
		return
	}
	usageCache.Unlock()

	p := g.registry.GetProvider(name)
	if p == nil || p.APIKey == "" {
		writePlainJSON(w, 404, map[string]any{"ok": false, "provider": name, "error": "provider 未在 config 中声明或无 apiKey"})
		return
	}
	upstream, kind := usageUpstreamURL(p)
	if upstream == "" {
		writePlainJSON(w, 400, map[string]any{"ok": false, "provider": name, "error": "provider " + name + " 没有已知的额度查询端点"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream, nil)
	if err != nil {
		writePlainJSON(w, 502, map[string]any{"ok": false, "provider": name, "error": err.Error()})
		return
	}
	req.Header.Set("Authorization", "Bearer "+p.APIKey)
	req.Header.Set("User-Agent", "anthropic-gateway/"+gatewayVersion)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		writePlainJSON(w, 502, map[string]any{"ok": false, "provider": name, "error": "上游查询失败: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	out := map[string]any{"provider": name, "ok": resp.StatusCode == 200, "fetched_at": time.Now().Format(time.RFC3339)}
	var up map[string]any
	if jerr := json.Unmarshal(raw, &up); jerr != nil {
		out["ok"] = false
		out["error"] = fmt.Sprintf("上游 %d 且响应非 JSON", resp.StatusCode)
	} else if resp.StatusCode != 200 {
		if e, _ := up["error"].(map[string]any); e != nil {
			out["error"] = fmt.Sprintf("上游 %d: %v", resp.StatusCode, e["message"])
		} else {
			out["error"] = fmt.Sprintf("上游 %d", resp.StatusCode)
		}
	} else {
		switch kind {
		case "balances":
			// DeepSeek: {balance_infos:[{currency,total_balance,granted_balance,topped_up_balance}]}
			var balances []map[string]any
			if infos, _ := up["balance_infos"].([]any); infos != nil {
				for _, it := range infos {
					m, _ := it.(map[string]any)
					if m == nil {
						continue
					}
					balances = append(balances, map[string]any{
						"currency":     m["currency"],
						"total":        m["total_balance"],
						"granted":      m["granted_balance"],
						"topped_up":    m["topped_up_balance"],
						"is_available": up["is_available"],
					})
				}
			}
			out["balances"] = balances
		case "profile":
			// Moonshot /me: 订阅额度官方未提供 API, 如实给档案 + 说明。
			out["profile"] = map[string]any{
				"nickname":        up["nickname"],
				"user_level_name": up["user_level_name"],
				"user_level":      up["user_level"],
				"region":          up["region"],
			}
			out["note"] = "Kimi 订阅额度官方未提供查询 API, 剩余量见 kimi.com 控制台"
		}
	}
	body, _ := json.Marshal(out)
	usageCache.Lock()
	if len(usageCache.entries) > 64 {
		usageCache.entries = map[string]usageCacheEntry{}
	}
	usageCache.entries[name] = usageCacheEntry{at: time.Now(), body: body}
	usageCache.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Write(body)
}

// writePlainJSON 写非 Anthropic 错误信封的普通 JSON 响应 (管理/查询类端点用)。
func writePlainJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// ---- helpers ----

// protoName 协议名归一: 空串视作 "anthropic" (缺省即 Anthropic 协议), 仅供日志可读。
func protoName(p string) string {
	if p == "" {
		return "anthropic"
	}
	return p
}

// outboundTransport 返回网关→上游真正使用的传输: gatewayProtocol 非空时覆盖 protocol。
// 分派、块承载预校验、日志都必须用它而不是 rc.Protocol —— 否则一个 anthropic 原生
// (protocol 为空) 的模型配了 gatewayProtocol 也会被当成透传, 覆盖配置静默失效。
func outboundTransport(rc modelconfig.ResolvedConfig) string {
	if t := strings.TrimSpace(rc.GatewayProtocol); t != "" {
		return t
	}
	return rc.Protocol
}

// gatewayVersion 出站 User-Agent 标识, 便于 opencode 等上游按客户端维度计量/限流。
const gatewayVersion = "1.0"

// claudeSessionHeader Claude Code CLI 的原生会话头 (每对话稳定), opencode 文档中
// "Go recognizes its native session header" 即指它; 网关转译时将其映射为上游要求的
// x-opencode-session。
const claudeSessionHeader = "X-Claude-Code-Session-Id"

// sessionKeyAliasMax 归一化缓存的上界 (见 normalizeSessionKey)。
const sessionKeyAliasMax = 4096

// isOpenCodeUpstream 判断该 ResolvedConfig 是否指向 opencode zen/go 上游。
//
// 判据已收进 api.IsOpenCodeUpstream (两个网关共用一份, 见该函数注释)。
//
// 这里必须传 rc.Provider —— **不是 rc.ProviderName**。后者装的是模型名
// (如 "deepseek-v4.1-flash"), provider 名在同结构的 Provider 字段里。原先传错字段
// 让这个判据恒为假, 三个注入点一段代码都没执行过: 探针实测 baseURL 明明就是
// opencode.ai, isOpenCodeUpstream 却返回 false。这类"注入了但从未命中"的缺陷
// 不会报错、不会 panic, 只会让下游 400 —— 修它必须靠显式观测判据的返回值。
func isOpenCodeUpstream(rc modelconfig.ResolvedConfig) bool {
	return api.IsOpenCodeUpstream(rc.Provider, rc.BaseURL)
}

// opencodeSessionID 取本次入站请求对应的 opencode 会话 ID。
//
// 优先透传 Claude Code 原生 X-Claude-Code-Session-Id (跨请求稳定, 让 opencode 的
// 路由/提示缓存命中同会话)。该头缺失时**按 seed 派生稳定 ID**, 而不是随机 UUID:
//
// 随机 ID 让每个请求落进不同的会话分片, 提示缓存永远命中不了 —— 实测同一段 4.4K
// token 前缀, 同会话第二次 cache_read=4224 / input=214, 换会话则是 cache_read=0 /
// input=4438 (全额重算)。会话 ID 在这里只影响路由与缓存分片, 不影响正确性, 所以
// "内容相同 → 同一会话" 是安全且严格更优的策略: 与"缓存按前缀命中"的语义天然一致。
// seed 为空时退化为进程级常量 (仍然可复用), 不再是每次请求都换。
func opencodeSessionID(r *http.Request, seed string) string {
	if v := strings.TrimSpace(r.Header.Get(claudeSessionHeader)); v != "" {
		// 热加载关掉实验后, 旧会话键 (run\x00node) 与对照键 (run) 会并存一段时间。
		// 归一让新旧两个键落到**同一个**会话上, 而不是各自占一个缓存分片 ——
		// 否则关开关这个动作本身就会造成一次全量重算。每个新节点只在首次出现时
		// 插一次, 表大小以 run 内的节点数为界。
		if v = normalizeSessionKey(v); v != "" {
			return v
		}
	}
	if seed == "" {
		seed = gatewaySessionSeed() // 进程级兜底: 整个网关进程共用一个会话
	}
	sum := sha256.Sum256([]byte(seed))
	return uuidFromHash(sum[:16])
}

// uuidFromHash 把 16 字节哈希格式化成合法 v4 UUID 字符串。
// 为什么不直接返回 "gw-<32 hex>": 实测 opencode 对 32 位十六进制 session id
// 的**视频请求**返回 400 invalid_request (同样的 ID 纯文本请求 200), 换成标准
// UUID 形态即可通过。会话 ID 只是路由/缓存分片键, 改成 UUID 形态不影响稳定性。
func uuidFromHash(h []byte) string {
	var b [16]byte
	copy(b[:], h)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	dst := make([]byte, 36)
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst)
}

var (
	sessionKeyAliasMu sync.Mutex
	sessionKeyAlias   = map[string]string{}
)

// normalizeSessionKey 把 "run\x00node" 形态的会话键归一为 "run"。
//
// 只有实验臂会产生 \x00 分隔的键 (见 pkg/api.shardJoin), 所以"含 \x00"即
// "实验臂产物" —— 不需要额外判别字段。
func normalizeSessionKey(v string) string {
	if !strings.ContainsRune(v, '\x00') {
		return v
	}
	i := strings.IndexByte(v, '\x00')
	base := v[:i]
	if base == "" {
		return v
	}
	sessionKeyAliasMu.Lock()
	defer sessionKeyAliasMu.Unlock()
	if got, ok := sessionKeyAlias[v]; ok {
		return got
	}
	// 表满即清空重建: 这是**归一化缓存**, 不是账本, 丢掉只意味着下次多算一次。
	// 有界性比命中率重要 —— 它是被外部输入驱动写的一张常驻 map。
	if len(sessionKeyAlias) >= sessionKeyAliasMax {
		sessionKeyAlias = map[string]string{}
	}
	sessionKeyAlias[v] = base
	return base
}

var (
	gatewaySessionSeedOnce sync.Once
	gatewaySessionSeedVal  string
)

// gatewaySessionSeed 返回进程级会话种子 (sync.Once 只生成一次), 供无会话头的请求派生稳定 ID。
func gatewaySessionSeed() string {
	gatewaySessionSeedOnce.Do(func() { gatewaySessionSeedVal = newSessionID() })
	return gatewaySessionSeedVal
}

// newSessionID 生成一个 v4 风格随机 UUID 字符串。
func newSessionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("gw-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	dst := make([]byte, 36)
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst)
}

// rewriteModelField 把请求体里的 model 字段替换为上游裸模型 ID。
// 先按紧凑/格式化 JSON 的精确 "model":"..." 字节模式替换 (快路径, 保留原字段顺序);
// 失败时回退解析 map 重建 (鲁棒, 处理任意空白格式)。
func rewriteModelField(body []byte, bareModel string) []byte {
	if bareModel == "" {
		return body
	}
	// 快路径: "model":"opencode:minimax-m3" → "model":"minimax-m3" (JSON 键无空格)
	var m struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &m); err != nil || m.Model == "" || m.Model == bareModel {
		return body
	}
	old := fmt.Sprintf(`"model":"%s"`, m.Model)
	new := fmt.Sprintf(`"model":"%s"`, bareModel)
	if out := bytes.Replace(body, []byte(old), []byte(new), 1); !bytes.Equal(out, body) {
		return out
	}
	// 回退: 解析重建 (容忍 "model" : "..." 等变体)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return body
	}
	raw["model"] = json.RawMessage(`"` + bareModel + `"`)
	out, err := json.Marshal(raw)
	if err != nil {
		return body
	}
	return out
}

// extractSystem 把 Anthropic system 字段 (string | text 块数组) 展平为 []string。
func extractSystem(system interface{}) []string {
	switch v := system.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return []string{v}
	case []interface{}:
		var out []string
		for _, item := range v {
			switch it := item.(type) {
			case string:
				if strings.TrimSpace(it) != "" {
					out = append(out, it)
				}
			case map[string]interface{}:
				if txt, ok := it["text"].(string); ok && strings.TrimSpace(txt) != "" {
					out = append(out, txt)
				}
			}
		}
		return out
	}
	return nil
}

// writeUpstreamError 把翻译路径的上游错误写回 Anthropic 错误信封。
// prompt_too_long 必须映射为 400 invalid_request_error 且文案含 "prompt is too long":
// Claude Code CLI / claude-go 引擎据此触发紧急压缩而不是按上游故障无限重试。
func writeUpstreamError(w http.ResponseWriter, err error) {
	if err == nil {
		writeError(w, http.StatusBadGateway, "upstream_error", "unknown upstream error")
		return
	}
	// 不可重试配额错误 (429 GoUsageLimitError / usage limit exceeded / 不可重试 429)
	// 必须先于 IsPromptTooLongError 判定: 配额错误文案里若混有 "prompt is too long" 字样,
	// 也绝不能当成上下文超长触发 CLI 压缩。统一映射 HTTP 400 invalid_request_error, 避免 429 重试风暴。
	if isQuotaExhaustedErrorString(err.Error()) {
		writeQuotaExhaustedError(w, err.Error())
		return
	}
	if api.IsPromptTooLongError(err) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", api.PromptTooLongMessage(err))
		return
	}
	writeError(w, http.StatusBadGateway, "upstream_error", err.Error())
}

// writeError 按 Anthropic 错误信封 ({"type":...,"error":{"type":...,"message":...}}) 写回错误响应。
func writeError(w http.ResponseWriter, status int, etype, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"type": etype,
		"error": map[string]any{
			"type":    etype,
			"message": msg,
		},
	})
}
