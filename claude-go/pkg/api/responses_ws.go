// Responses WebSocket 增量会话 (opencode Go Console)。
//
// # 这个文件解决什么
//
// opencode Zen/Go 的 Console 在 Responses API 之外提供了一条 WebSocket 通道:
// 客户端把每轮的**增量**内容发上去, Console 再自己把完整历史展开给上游。
// 省的是客户端→Console 的上传量与首字延迟 (官方口径 TTFT 中位数 3.04s→1.83s,
// P90 6.75s→2.89s), 不改变上游看到的 token 数 —— 上游仍然收到完整历史。
//
// # 实测语义 (2026-12-11, 探针见 /tmp/oc-ws-probe)
//
//   - 会话上下文挂在**同一条 WebSocket 连接**上, 不是挂在 response id 上:
//     同一连接第二轮带 previous_response_id + 只发新增 item → 记得上一轮;
//     换一条连接带同一个 id → error previous_response_not_found
//     ("This connection has no completed response with that ID.")。
//   - store 字段无关紧要 (true/false 都能续); conversation 参数被拒绝
//     ("portable routing requires the full conversation in input")。
//   - 工具结果可以只发 function_call_output(call_id) —— 上一轮的
//     function_call 已在 Console 的上下文里, 不需要回显。
//   - 空闲 90s / 120s 后仍可续; 空闲 180s / 240s 后增量帧被拒
//     (previous_response_not_found), 只能重建连接发全量。池的空闲淘汰因此取
//     120s (见 responsesWSIdleTTL), 贴着实测可用窗口, 而不是盲目放大。
//
// # 安全边界
//
// 增量只是"省上传"的优化, 正确性必须靠**随时回退全量**兜底:
//   - 客户端回显的历史与本地记录的前缀不一致 → 本轮发全量, 重置上下文;
//   - 增量回合在产出任何内容之前失败 → 同一会话上改用全量重试一次;
//   - 已经产出内容后失败 → 原样把错误交给调用方 (重试会造成重复输出);
//   - 前缀一致但"新增部分"为空 (典型是上一轮失败后原样重发) → 发全量,
//     否则等于让模型在没有任何新输入的情况下续写。
//
// 因此任何一条判定出错, 退化的都只是"这一轮没省上传", 不会答错。
package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/anthropic/claude-go/pkg/degeneration"
	"github.com/anthropic/claude-go/pkg/textutil"
	"github.com/anthropic/claude-go/pkg/thinkingpolicy"
	"github.com/anthropic/claude-go/pkg/types"
)

const (
	// responsesWSDefaultClient 是出站 x-opencode-client 的默认值。
	// 探针用 claude-go-p0/1.0 实测可建立 WS 并续上下文, Console 没有按客户端
	// 版本做门禁; 这里给一个稳定可辨识的值, 便于 Console 侧统计。
	responsesWSDefaultClient = "claude-go-responses-ws/1.0"

	// responsesWSHandshakeTimeout 建连超时。
	responsesWSHandshakeTimeout = 20 * time.Second
	// responsesWSTurnTimeout 单轮读超时 (每收到一帧就续期)。
	// 隐藏推理模型可能长时间不吐正文, 期间只发 ping; 线上 P95 已接近 100s,
	// 150s 对长推理回合偏紧。对齐 opencode 的宽松空闲窗口取 300s, 同时仍由
	// 每帧续期保证"连接卡死"能被及时发现。
	responsesWSTurnTimeout = 300 * time.Second
	// responsesWSBusyWaitTimeout 同链会话正忙时的最长排队等待。
	// 此前 TryLock 失败立刻改走临时连接全量; 短暂等待可让并发请求复用同一
	// 连接上下文、避免不必要的全量上传, 又不会把长回合串成队头阻塞。
	responsesWSBusyWaitTimeout = 300 * time.Millisecond
	// responsesWSMaxStreamFailures 连续流失败达到该次数后，为避免持续撞坏
	// 连接，对该链启用粘性 HTTP 回退 (空闲 TTL 后自动恢复尝试 WS)。
	responsesWSMaxStreamFailures = 5
	// responsesWSWriteTimeout 写 response.create 帧的超时。
	responsesWSWriteTimeout = 30 * time.Second

	// responsesWSIdleTTL 会话空闲多久后淘汰。
	//
	// 必须贴近 Console 侧实测的连接上下文窗口: 2026-12-12 用真实 Console 测,
	// 同一会话空闲 120s 仍能增量续接; 空闲 180s 后增量帧被拒
	// (previous_response_not_found), 只能重建连接发全量 —— 也就是每轮先白打
	// 一次被拒的增量、多一次往返。原值 10min 远大于该窗口, 空闲几分钟的对话
	// 必然踩到。留 120s: 落在实测仍可用的边界内, 越界时仍有全量重试兜底。
	responsesWSIdleTTL = 120 * time.Second
	// responsesWSRotateAfter 单条 WS 连接最长复用时间。
	// 对齐 opencode 的 WEBSOCKET_ROTATE_AFTER_MS (55min): 长连接在 Console /
	// 中间代理侧有寿命上限, 提前轮换避免请求撞上服务端主动断开; 旋转后的
	// 下一轮走全量重建上下文, 正确性不受影响 (只损失一次增量)。
	responsesWSRotateAfter = 55 * time.Minute
	// responsesBetaHeaderKey/Value 是 opencode 对 Responses 传输 (HTTP+WS) 都带的
	// 协议版本头。值对齐 opencode openai-responses.ts 的 WEBSOCKET_PROTOCOL_HEADER。
	responsesBetaHeaderKey   = "openai-beta"
	responsesBetaHeaderValue = "responses_websockets=2026-02-06"
	// responsesWSMaxSessions 池内会话上限 (LRU 淘汰最久未用的)。
	//
	// 256 而不是 64: 池键含会话 ID, 一个进程要同时服务多个 Claude Code / agent
	// 会话, 64 条在并发几十路时会被频繁挤出 —— 被挤出的会话下一轮只能发全量,
	// 而"省上传"正是这条路的存在理由。一条空闲 WS 连接的本地成本是几 KB,
	// 真正的资源在 Console 侧 (上下文随连接保存), 由 maxIdle (2min, 见上) 控制寿命。
	responsesWSMaxSessions = 256

	// responsesWSHistoryTTL / responsesWSMaxHistories 是"规范上下文历史"缓存。
	//
	// 连接被淘汰 (空闲/轮换/忙碌) 后, 下一轮只能重建连接发全量; 但全量重放时
	// Anthropic 客户端往往不回显上一轮的 reasoning item, 或者历史 item 形态与
	// 上一链不完全同形。用规范历史把已存在的 item 原样回填进全量 input, 才能让
	// 上游前缀缓存从系统提示接上整段历史 (否则每轮全量都只命中稳定基座前缀)。
	// 只存 item 结构 (Raw 字节与请求/上下文共享), 不额外复制大段文本。
	responsesWSHistoryTTL   = 30 * time.Minute
	responsesWSMaxHistories = 64
)

// ResponsesWSPool 是 Responses WebSocket 增量会话的连接池。
//
// 必须跨请求存活: Console 的上下文挂在连接上, 每条连接的生命周期就是一段
// 对话上下文的生命周期。池由长驻进程 (llmgw / anthropic-gateway / 引擎) 持有,
// 或在无人注入时用包级默认池。
type ResponsesWSPool struct {
	mu          sync.Mutex
	sessions    map[string]*responsesWSSession
	maxIdle     time.Duration
	rotateAfter time.Duration
	maxSess     int
	dialer      *websocket.Dialer
	// histories 保存每个池键最近一次成功的规范上下文 (input + assistant item,
	// 含 reasoning)。连接被淘汰后, 全量重放仍可回填该前缀恢复上游 token 前缀对齐。
	histories    map[string]*responsesWSHistory
	historyTTL   time.Duration
	maxHistories int
	// fallbacks 保存每条对话链的失败/粘性 HTTP 回退状态。与 sessions 同样
	// 受 p.mu 保护，空闲超过 maxIdle 后清理，让故障恢复后能重新尝试 WS。
	fallbacks map[string]*responsesWSFallback
	// busyWait 是同链会话正忙时的排队等待上限 (测试可调小)。
	busyWait time.Duration
	// onBusyWait 仅测试使用: 调用方 TryLock 失败进入排队等待时通知测试,
	// 避免用固定 Sleep 制造 TOCTOU 竞态。
	onBusyWait func()
}

// responsesWSFallback 是对话链维度的 WS 健康状态。
type responsesWSFallback struct {
	httpFallback   bool
	reason         string
	streamFailures int
	// lastUsed 是最近一次记录 WS 事件 (失败/成功) 的时间; 查询本身不续期,
	// 否则持续流量会让粘性 HTTP 回退永不恢复 (TTL 只按事件时间滑动)。
	lastUsed time.Time
}

type responsesWSHistory struct {
	items    []responsesInputItem
	lastUsed time.Time
}

type responsesWSSession struct {
	mu   sync.Mutex // 一条连接同时只跑一轮 (Console 按连接串行)
	conn *websocket.Conn

	// ctxItems 是 Console 当前上下文里**已经存在**的 input item 序列
	// (历次发送的 input + 模型产出的 message/function_call)。
	// 下一轮用它判断客户端回显的历史里哪一段可以省略。
	ctxItems []responsesInputItem
	// respID 是本连接上最后一次 response.completed 的 id; 空 = 不能增量。
	respID string
	// invariant 是建立当前上下文时的请求不变量 (去掉 input/previous_response_id,
	// max_output_tokens 只保留存在性)。请求形态变化时下一轮退化为全量, 与
	// opencode open-responses-continuation 的 invariant 约束对齐。
	invariant string
	// lastUsed/broken/connectedAt 由池锁下的 sweep/lookup 读取, 同时由持会话锁
	// 的一轮写入, 两把锁并不互相覆盖 —— 用原子量避免数据竞争。
	lastUsed    atomic.Int64 // UnixNano
	connectedAt atomic.Int64 // UnixNano; 当前 conn 的建连时间 (用于最长复用轮换)
	broken      atomic.Bool
}

// detachConnLocked 在持有 sess.mu 时摘下连接, 供锁外关闭 (WriteControl
// 最长阻塞 2s, 不能占着会话锁)。
func (s *responsesWSSession) detachConnLocked() *websocket.Conn {
	c := s.conn
	s.conn = nil
	return c
}

// closeWSConn 优雅关闭一条已从会话摘下的连接; 调用方不得持有 sess.mu/p.mu。
func closeWSConn(conn *websocket.Conn) {
	if conn == nil {
		return
	}
	_ = conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
		time.Now().Add(2*time.Second))
	_ = conn.Close()
}

// touch 记录最近一次使用时间。
func (s *responsesWSSession) touch() { s.lastUsed.Store(time.Now().UnixNano()) }

// markConnected 记录当前连接的建连时间。
func (s *responsesWSSession) markConnected() { s.connectedAt.Store(time.Now().UnixNano()) }

// age 返回当前连接已建立多久 (未记录建连时间时视为 0, 不触发轮换)。
func (s *responsesWSSession) age(now time.Time) time.Duration {
	t := s.connectedAt.Load()
	if t == 0 {
		return 0
	}
	return now.Sub(time.Unix(0, t))
}

// idleFor 返回距最近一次使用过了多久。
func (s *responsesWSSession) idleFor(now time.Time) time.Duration {
	return now.Sub(time.Unix(0, s.lastUsed.Load()))
}

var (
	defaultResponsesWSPoolOnce sync.Once
	defaultResponsesWSPoolVal  *ResponsesWSPool
)

// DefaultResponsesWSPool 返回进程级默认池 (没有调用方注入池时使用)。
func DefaultResponsesWSPool() *ResponsesWSPool {
	defaultResponsesWSPoolOnce.Do(func() {
		defaultResponsesWSPoolVal = NewResponsesWSPool()
	})
	return defaultResponsesWSPoolVal
}

// NewResponsesWSPool 构造一个增量会话池。
func NewResponsesWSPool() *ResponsesWSPool {
	d := *websocket.DefaultDialer
	// 显式直连: 部署环境的 HTTP(S)_PROXY 常指向已失效的本地代理
	// (实测 127.0.0.1:42751 已死)。需要代理的模型在 config 里显式配 proxy。
	d.Proxy = nil
	d.HandshakeTimeout = responsesWSHandshakeTimeout
	return &ResponsesWSPool{
		sessions:     map[string]*responsesWSSession{},
		maxIdle:      responsesWSIdleTTL,
		rotateAfter:  responsesWSRotateAfter,
		maxSess:      responsesWSMaxSessions,
		dialer:       &d,
		histories:    map[string]*responsesWSHistory{},
		historyTTL:   responsesWSHistoryTTL,
		maxHistories: responsesWSMaxHistories,
		fallbacks:    map[string]*responsesWSFallback{},
		busyWait:     responsesWSBusyWaitTimeout,
	}
}

// ResponsesWSConfig 是一次 WS 增量调用所需的出站参数。
type ResponsesWSConfig struct {
	BaseURL string // 形如 https://opencode.ai/inference/go/openai/v1
	APIKey  string
	Proxy   string // 可选: 显式出站代理 (与 Route.Proxy 同源)
	// SessionID 是 Console 侧的会话键。通常来自入站
	// X-Claude-Code-Session-Id; 空时按 BaseURL+Model 派生稳定值
	// (同一进程内同一模型的连续请求落在同一会话上)。
	SessionID string
	// ChainKey 是对话链标识, 只用于本进程 WS 连接池的键。
	//
	// SessionID 相同的请求不一定属于同一条对话: Claude Code 的子代理/分支共享
	// 会话头, 但各自有独立的上下文历史。共用一条 WS 连接会让并行轮次退化临时
	// 连接、交替轮次上下文互相覆盖而每轮全量。ChainKey 由系统提示 + 首条消息
	// 派生 (同一链稳定、不同开口分开); 上游的 prompt_cache_key / x-opencode-session
	// 仍用 SessionID, 以便不同链共享稳定的基座前缀缓存与路由亲和。
	ChainKey string
	// ClientName 覆盖 x-opencode-client, 空用默认值。
	ClientName string
}

// ResponsesWSTurnResult 汇总一轮的收尾信息。
type ResponsesWSTurnResult struct {
	ResponseID string
	Assistant  []responsesInputItem
	Delta      bool   // 本轮实际是否只发了增量
	SentItems  int    // 本轮实际发送的 input item 数
	TotalItems int    // 客户端回显的完整 input item 数
	DeltaItems int    // 省掉的 item 数 (= TotalItems - SentItems, 全量时为 0)
	Ephemeral  bool   // 是否没有复用池内会话 (新建了连接)
	Attempts   int    // 实际发往上游的回合数 (>1 表示发生过全量回退)
	Status     string // 上游收尾状态: completed | incomplete | failed ...
	// Committed 表示已经有可见内容交付给调用方。失败时它为 false 才允许
	// 上层回退到同模型的 HTTP Responses 路径 (与"全量重试"同一道边界)。
	Committed bool
	// SessionID 是实际使用的 Console 会话键 (缺省派生后)。供访问日志观测。
	SessionID string
	// ChainKey 是本轮对话链标识 (池键维度), 供遥测区分同一会话下的不同链。
	ChainKey string
	// FullReason 说明本轮为什么走全量: no_session | busy | mismatch | new_context | invariant | retry。
	// 增量轮为空。
	FullReason string
	// DeltaBlock 是增量判定失败时的结构原因 (只含 item 类型计数, 不含内容)。
	DeltaBlock string
	// DeltaFirstDiff 是失配时按顺序比较得到的首个差异位置 (仅类型标签)。
	DeltaFirstDiff string
	// FailureClass 是触发重试/回退的 WS 错误类别 (稳定短标签, 不含错误文本)。
	FailureClass string
	// BusyWaitMs 是等待同链会话锁的毫秒数; BusyFallback 表示等待超时后改走临时连接。
	BusyWaitMs   int64
	BusyFallback bool
	// StickyHTTP 表示本轮因该链处于粘性 HTTP 回退状态而跳过 WS。
	StickyHTTP bool
	// CompactionReset 表示本轮带 compaction_trigger, 成功后已清空上下文基线但保留连接。
	CompactionReset bool
	// MergedItems / MergedReasoning 是全量重放时从规范历史回填的前缀 item 数
	// (其中的 reasoning item 数)。0 表示没有可复用前缀, 按客户端 input 原样发送。
	MergedItems     int
	MergedReasoning int
	// InputReasoning 是客户端完整 input 里的 reasoning item 数 (用于观测回显形态)。
	InputReasoning int
	// HTTP 回退观测: 与 WS 回合信息分开记账, 不混入 Attempts/ResponseID/
	// UpstreamStatus (那些只描述 WS 分支)。
	HTTPAttempts       int
	HTTPStatus         int
	HTTPResponseID     string
	HTTPUpstreamStatus string
}

// StreamResponsesWS 把一次 Anthropic 请求经 Responses WebSocket 增量会话发出,
// 逐条回调翻译后的 Anthropic StreamDelta。
//
// 回调的 delta 在"第一个可见内容"出现前会被缓冲: 这样增量回合失败时可以在
// 不产生半截输出的前提下改用全量重试 (见文件头注)。
func StreamResponsesWS(
	ctx context.Context,
	pool *ResponsesWSPool,
	cfg ResponsesWSConfig,
	req types.APIRequest,
	emit func(types.StreamDelta) error,
	policy ...*thinkingpolicy.Config,
) (ResponsesWSTurnResult, error) {
	if pool == nil {
		pool = DefaultResponsesWSPool()
	}
	if emit == nil {
		emit = func(types.StreamDelta) error { return nil }
	}
	if p := firstThinkingPolicy(policy); p != nil {
		thinkingpolicy.ApplyToRequest(&req, p)
	}
	rreq, err := anthropicToResponses(req, false, policy...)
	if err != nil {
		return ResponsesWSTurnResult{}, err
	}
	if strings.TrimSpace(cfg.SessionID) == "" {
		// 缺省会话键 = 端点 + 模型 + 对话首条消息指纹。只按端点+模型派生会让
		// 同一模型下所有没有会话头的对话共用一条 Console 会话; 指纹让不同
		// 开口的对话各走各的连接, 同一段对话的后续回合仍然复用。
		seed := "ws\n" + cfg.BaseURL + "\n" + req.Model
		if fp := ConversationFingerprint(req); fp != "" {
			seed += "\n" + fp
		}
		cfg.SessionID = OpencodeSessionID(nil, seed)
	}
	if cfg.ChainKey == "" {
		cfg.ChainKey = ConversationChainKey(req)
	}
	spec := &responsesWSTurnSpec{
		model:                rreq.Model,
		instructions:         rreq.Instructions,
		tools:                rreq.Tools,
		toolChoice:           rreq.ToolChoice,
		maxOutput:            rreq.MaxOutputTokens,
		temperature:          rreq.Temperature,
		promptCacheKey:       responsesPromptCacheKey(cfg.SessionID, req),
		reasoning:            rreq.Reasoning,
		contextManagement:    rreq.ContextManagement,
		metadata:             rreq.Metadata,
		serviceTier:          rreq.ServiceTier,
		promptCacheRetention: rreq.PromptCacheRetention,
		promptCacheOptions:   rreq.PromptCacheOptions,
		store:                rreq.Store,
		include:              rreq.Include,
		fullInput:            rreq.Input,
		inputReasoning:       countReasoningItems(rreq.Input),
	}
	res, err := pool.streamTurn(ctx, cfg, spec, emit)
	res.SessionID = cfg.SessionID
	res.ChainKey = cfg.ChainKey
	return res, err
}

// ConversationFingerprint 取一段对话开头的稳定指纹 (首条消息 content 的 hash)。
//
// 用途: 调用方没有显式会话 ID 时, WS 池键与 x-opencode-session 需要一个
// "同一段对话稳定、不同对话通常不同"的值。首条消息在同一段对话的后续回合里
// 保持不变, 所以指纹稳定; 不同对话只要开口不同就不会共用同一条 Console 会话。
// 首条消息完全相同时也只是共用会话, 增量前仍要过 itemsPrefix 的完整前缀校验,
// 不会把另一段历史的上下文当作本轮的前缀。空输入返回 ""。
func ConversationFingerprint(req types.APIRequest) string {
	if len(req.Messages) == 0 {
		return ""
	}
	sum := sha256.Sum256(req.Messages[0].Content)
	return hex.EncodeToString(sum[:8])
}

// ConversationChainKey 返回一段对话链的稳定标识 (8 字节十六进制)。
//
// 与 ConversationFingerprint 的区别: 这里用于 WS 连接池的链隔离。同一
// X-Claude-Code-Session-Id 下可能有主链和多个子代理/分支, 它们共享会话头
// 但消息历史各不相同; 用 SessionID 做池键会让它们互相抢锁 (忙碌 → 临时
// 连接全量) 或交替覆盖上下文 (每轮前缀失配 → 全量)。链键取"系统提示 +
// 首条消息的规范翻译结果"哈希: 同一条链后续回合稳定, 不同开口/不同系统
// 模式的链自然分开。首条消息按 Responses item 规范形态哈希, 避免客户端
// 给同一消息附带的 cache_control 等元数据变化误判成另一条链。
func ConversationChainKey(req types.APIRequest) string {
	h := sha256.New()
	_, _ = h.Write([]byte(systemToOpenAIString(req.System)))
	_, _ = h.Write([]byte{0})
	if len(req.Messages) > 0 {
		m := req.Messages[0]
		_, _ = h.Write([]byte(m.Role))
		_, _ = h.Write([]byte{0})
		if items, err := anthropicMessageToResponses(m); err == nil && len(items) > 0 {
			for _, it := range items {
				_, _ = h.Write([]byte(comparableResponsesItem(it.Raw)))
			}
		} else {
			_, _ = h.Write(m.Content)
		}
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8])
}

// ── 池与连接管理 ────────────────────────────────────────────────────────────

type responsesWSTurnSpec struct {
	model                string
	instructions         string
	tools                []responsesTool
	toolChoice           interface{}
	maxOutput            int
	temperature          *float64
	promptCacheKey       string
	reasoning            *responsesReasoning
	contextManagement    json.RawMessage
	metadata             map[string]string
	serviceTier          string
	promptCacheRetention string
	promptCacheOptions   json.RawMessage
	store                *bool
	include              []string
	fullInput            []responsesInputItem
	inputReasoning       int

	invariantOnce sync.Once
	invariantVal  string
}

// request 构造 body 用的 responsesRequest; input 与 previous_response_id 由
// 本轮模式 (全量/增量) 决定, 其余字段两端都按本轮请求原样发送 —— 切换
// reasoning 强度、工具等只影响本轮展示/采样配置, 不需要重建已存上下文。
func (s *responsesWSTurnSpec) request(previousResponseID string, input []responsesInputItem) responsesRequest {
	return responsesRequest{
		Model:                s.model,
		Instructions:         s.instructions,
		Input:                input,
		Tools:                s.tools,
		ToolChoice:           s.toolChoice,
		MaxOutputTokens:      s.maxOutput,
		Temperature:          s.temperature,
		PromptCacheKey:       s.promptCacheKey,
		PreviousResponseID:   previousResponseID,
		Reasoning:            s.reasoning,
		ContextManagement:    s.contextManagement,
		Metadata:             s.metadata,
		ServiceTier:          s.serviceTier,
		PromptCacheRetention: s.promptCacheRetention,
		PromptCacheOptions:   s.promptCacheOptions,
		Store:                s.store,
		Include:              s.include,
	}
}

// requestInvariant 返回必须跨轮保持一致的请求形态指纹。
//
// 与 opencode 的全字段不变式相比，这里显式排除了按轮可变的采样/工具字段：
// reasoning、tools、tool_choice、temperature、max_output_tokens、
// context_management、metadata、缓存策略。claude-go 的增量帧会原样下发这些
// 字段，切换思考强度/工具只影响本轮，不应因此退化为全量 (见
// TestResponsesWS_EffortChangeStaysDelta)。真正属于链状态的是模型、系统指令、
// 缓存分片键、服务档位以及 stateless/include 形态；max_output_tokens 只保留
// 存在性，与 opencode 的语义一致。
func (s *responsesWSTurnSpec) requestInvariant() string {
	s.invariantOnce.Do(func() {
		s.invariantVal = s.computeRequestInvariant()
	})
	return s.invariantVal
}

func (s *responsesWSTurnSpec) computeRequestInvariant() string {
	req := s.request("", nil)
	b, err := json.Marshal(req)
	if err != nil {
		return ""
	}
	var m map[string]interface{}
	if err := json.Unmarshal(b, &m); err != nil {
		return ""
	}
	delete(m, "input")
	delete(m, "previous_response_id")
	delete(m, "type")
	delete(m, "reasoning")
	delete(m, "tools")
	delete(m, "tool_choice")
	delete(m, "temperature")
	delete(m, "context_management")
	delete(m, "metadata")
	delete(m, "prompt_cache_retention")
	delete(m, "prompt_cache_options")
	if _, ok := m["max_output_tokens"]; ok {
		m["max_output_tokens"] = true
	}
	return canonicalJSON(m)
}

// toolSchemas 返回按工具名索引的 JSON Schema (Parameters) 映射，供增量比较
// 应用客户端会补齐的 schema 默认值。找不到/非法 schema 的工具不参与默认值归一。
func (s *responsesWSTurnSpec) toolSchemas() map[string]interface{} {
	if s == nil || len(s.tools) == 0 {
		return nil
	}
	out := make(map[string]interface{}, len(s.tools))
	for _, t := range s.tools {
		name := strings.TrimSpace(t.Name)
		if name == "" || len(t.Parameters) == 0 {
			continue
		}
		var schema interface{}
		if json.Unmarshal(t.Parameters, &schema) != nil {
			continue
		}
		if _, ok := schema.(map[string]interface{}); !ok {
			continue
		}
		out[name] = schema
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// poolKey 把 (端点, 模型, 凭据指纹, 会话) 折成一个池键。
//
// 模型必须进键: response id 与上下文都归属具体模型, 换模型复用同一个 id
// 只会得到拒绝或错误的历史。凭据进键是为了密钥轮换后不复用旧连接 ——
// 旧连接在新密钥下不代表同一个租户。ChainKey 区分同一会话头下的不同对话链
// (主链/子代理/分支), 避免它们互相覆盖 WS 连接上的上下文。
func poolKey(cfg ResponsesWSConfig, model string) string {
	keySum := sha256.Sum256([]byte(cfg.APIKey))
	raw := strings.Join([]string{
		strings.TrimRight(cfg.BaseURL, "/"),
		model,
		hex.EncodeToString(keySum[:8]),
		cfg.Proxy,
		cfg.SessionID,
		cfg.ChainKey,
	}, "\x00")
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:16])
}

func (p *ResponsesWSPool) streamTurn(
	ctx context.Context,
	cfg ResponsesWSConfig,
	spec *responsesWSTurnSpec,
	emit func(types.StreamDelta) error,
) (ResponsesWSTurnResult, error) {
	key := poolKey(cfg, spec.model)
	p.sweep()

	if err := ctx.Err(); err != nil {
		return ResponsesWSTurnResult{}, err
	}
	// 粘性 HTTP 回退: 建连失败、消息过大或连续流失败后，短期直接走 HTTP，
	// 避免每个回合都先撞一次坏连接；状态随空闲 TTL 自动过期，恢复后重试 WS。
	if reason := p.stickyFallback(key); reason != "" {
		return ResponsesWSTurnResult{
			TotalItems:   len(spec.fullInput),
			StickyHTTP:   true,
			FailureClass: reason,
		}, &wsStickyFallbackError{reason: reason}
	}

	if sess := p.lookup(key); sess != nil {
		acquired, waited := p.acquireSessionLock(ctx, sess)
		if acquired {
			// 等锁期间会话可能已被 sweep/lookup 摘表并 closeSession。摘表与
			// TryLock 有窗口: 上一轮持锁时 sweep TryLock 失败不关连接，等上一轮
			// 成功收尾发现 !stillPooled 才关闭；等待中的调用方随后拿到锁时，
			// sess.conn 已是 nil 但 respID/ctxItems 仍在，直接算增量会拿已失效
			// 的基线发 previous_response_id="" 的纯增量帧，上游会丢整段历史。
			if !p.stillPooled(key, sess) || sess.broken.Load() || sess.conn == nil {
				conn := sess.detachConnLocked()
				sess.broken.Store(true)
				sess.mu.Unlock()
				closeWSConn(conn)
				res, err := p.ephemeralTurn(ctx, key, cfg, spec, "evicted", emit)
				if waited > 0 {
					res.BusyWaitMs = waited.Milliseconds()
				}
				p.afterTurnHealth(ctx, key, err, &res)
				return res, err
			}
			var orphanConn *websocket.Conn
			res, err := func() (ResponsesWSTurnResult, error) {
				completed := false
				defer func() {
					if !completed {
						// emit 回调 panic 时连接状态不可信，标记隔离并确保解锁，
						// 避免同链后续请求永久退化临时连接。
						sess.broken.Store(true)
					}
					sess.mu.Unlock()
				}()
				res, err := p.turnWithSession(ctx, sess, cfg, spec, emit)
				if waited > 0 {
					res.BusyWaitMs = waited.Milliseconds()
				}
				if err != nil {
					// 失败轮之后连接上可能还有残余事件, 本地对上下文/response id 的
					// 认知也已不可信 —— 整条会话丢弃, 下一轮重新建连。
					p.afterTurnHealth(ctx, key, err, &res)
					orphanConn = p.discard(key, sess)
				} else {
					p.afterTurnHealth(ctx, key, nil, &res)
					// 成功的一轮: 记住规范上下文, 连接被淘汰后全量重放仍可回填前缀。
					// compaction_trigger 轮按协议清空基线但保留连接 (下轮走全量)。
					if res.CompactionReset {
						p.clearHistory(key)
					} else {
						p.rememberHistory(key, sess.ctxItems)
					}
					if !p.stillPooled(key, sess) {
						// 本轮进行期间被 sweep/lookup 摘了表 (当时 TryLock 失败, 没关
						// 连接)。成功的一轮不会再回到池里, 这里补上关闭 —— 否则一条
						// 仍打开的出站连接失去所有引用, 只能等 finalizer 回收。
						orphanConn = sess.detachConnLocked()
						sess.broken.Store(true)
					}
				}
				completed = true
				return res, err
			}()
			// 解锁后才做阻塞关闭 (WriteControl 最长 2s)。
			closeWSConn(orphanConn)
			return res, err
		}
		if err := ctx.Err(); err != nil {
			return ResponsesWSTurnResult{}, err
		}
		// 同链会话在短暂排队后仍忙碌: 不再无限排队 (会把并发请求串成队头
		// 阻塞), 改用一条临时连接发全量 —— 正确, 只是这一轮不省上传。
		res, err := p.ephemeralTurn(ctx, key, cfg, spec, "busy", emit)
		res.BusyWaitMs = waited.Milliseconds()
		res.BusyFallback = true
		p.afterTurnHealth(ctx, key, err, &res)
		return res, err
	}

	res, err := p.ephemeralTurn(ctx, key, cfg, spec, "no_session", emit)
	p.afterTurnHealth(ctx, key, err, &res)
	return res, err
}

// acquireSessionLock 尝试获取会话锁；正忙时最多等待 p.busyWait。
func (p *ResponsesWSPool) acquireSessionLock(ctx context.Context, sess *responsesWSSession) (bool, time.Duration) {
	if sess.mu.TryLock() {
		return true, 0
	}
	wait := p.busyWait
	if wait <= 0 {
		return false, 0
	}
	if p.onBusyWait != nil {
		p.onBusyWait()
	}
	start := time.Now()
	deadline := start.Add(wait)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, time.Since(start)
		case <-ticker.C:
			if sess.mu.TryLock() {
				return true, time.Since(start)
			}
			if !time.Now().Before(deadline) {
				return false, time.Since(start)
			}
		}
	}
}

// afterTurnHealth 更新链级健康状态并驱动粘性回退。
func (p *ResponsesWSPool) afterTurnHealth(ctx context.Context, key string, err error, res *ResponsesWSTurnResult) {
	if err == nil {
		p.noteStreamSuccess(key)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if res.FailureClass == "message_too_large" {
		p.noteStickyFallback(key, "message_too_large")
	}
	if isWSConnError(err) {
		p.noteStreamFailure(key)
	}
}

// stickyFallback 返回该链当前的粘性 HTTP 回退原因 (过期则清理)。
func (p *ResponsesWSPool) stickyFallback(key string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	fb := p.fallbacks[key]
	if fb == nil {
		return ""
	}
	now := time.Now()
	if p.maxIdle > 0 && now.Sub(fb.lastUsed) > p.maxIdle {
		delete(p.fallbacks, key)
		return ""
	}
	// 查询不续期 lastUsed: TTL 只按真正记录 WS 事件 (失败/成功) 的时间滑动,
	// 否则持续流量会让粘性 HTTP 回退永不恢复。
	if fb.httpFallback {
		return fb.reason
	}
	return ""
}

func (p *ResponsesWSPool) fallbackLocked(key string, now time.Time) *responsesWSFallback {
	if p.fallbacks == nil {
		p.fallbacks = map[string]*responsesWSFallback{}
	}
	fb := p.fallbacks[key]
	if fb == nil || (p.maxIdle > 0 && now.Sub(fb.lastUsed) > p.maxIdle) {
		fb = &responsesWSFallback{}
		p.fallbacks[key] = fb
	}
	fb.lastUsed = now
	return fb
}

// noteStickyFallback 让该链在空闲 TTL 内直接走 HTTP。
func (p *ResponsesWSPool) noteStickyFallback(key, reason string) {
	if key == "" {
		return
	}
	now := time.Now()
	p.mu.Lock()
	fb := p.fallbackLocked(key, now)
	fb.httpFallback = true
	fb.reason = reason
	p.mu.Unlock()
}

// noteStreamFailure 累计连续连接层流失败；达到阈值后开启粘性 HTTP 回退。
func (p *ResponsesWSPool) noteStreamFailure(key string) {
	if key == "" {
		return
	}
	now := time.Now()
	p.mu.Lock()
	fb := p.fallbackLocked(key, now)
	fb.streamFailures++
	if fb.streamFailures >= responsesWSMaxStreamFailures && !fb.httpFallback {
		fb.httpFallback = true
		fb.reason = "stream_failures"
	}
	p.mu.Unlock()
}

// noteStreamSuccess 重置连续流失败计数 (粘性 HTTP 状态仍按 TTL 保持)。
func (p *ResponsesWSPool) noteStreamSuccess(key string) {
	if key == "" {
		return
	}
	p.mu.Lock()
	if fb := p.fallbacks[key]; fb != nil {
		fb.streamFailures = 0
		fb.lastUsed = time.Now()
	}
	p.mu.Unlock()
}

// turnWithSession 在已有会话上跑一轮, 失败时按"是否已产出内容"决定能否全量重试。
func (p *ResponsesWSPool) turnWithSession(
	ctx context.Context,
	sess *responsesWSSession,
	cfg ResponsesWSConfig,
	spec *responsesWSTurnSpec,
	emit func(types.StreamDelta) error,
) (ResponsesWSTurnResult, error) {
	key := poolKey(cfg, spec.model)
	canonicalPrefix := cloneInputItems(sess.ctxItems)
	if len(canonicalPrefix) == 0 {
		canonicalPrefix = p.cachedHistory(key)
	}
	currentInvariant := spec.requestInvariant()
	var deltaItems []responsesInputItem
	wantDelta := false
	deltaBlock := ""
	deltaFirstDiff := ""
	fullReason := ""
	if sess.respID != "" && len(sess.ctxItems) > 0 {
		if sess.invariant != "" && currentInvariant != "" && sess.invariant != currentInvariant {
			// 请求形态 (模型/工具/推理强度等不变量) 变化: 不复用旧上下文链,
			// 退化为全量并重建基线。
			fullReason = "invariant"
			deltaBlock = "request_invariant_changed"
		} else {
			schemas := spec.toolSchemas()
			deltaItems, wantDelta = responsesDeltaItemsWithSchemas(sess.ctxItems, spec.fullInput, schemas)
			if !wantDelta {
				fullReason = "mismatch"
				if hasAnthropicCompactionSummaryPrompt(spec.fullInput) {
					// Claude Code 自动压缩会用摘要指令改写历史 (丢弃尾部未配对的
					// function_call 并追加只读摘要 user 消息), 结构上必然失配。
					// 仍按全量发送以生成摘要, 但单独归类, 不混入真实代理失配。
					fullReason = "compaction"
				}
				deltaBlock = responsesDeltaBlockReasonWithSchemas(sess.ctxItems, spec.fullInput, schemas)
				deltaFirstDiff = responsesDeltaFirstDiffWithSchemas(sess.ctxItems, spec.fullInput, schemas)
			}
		}
	} else {
		fullReason = "new_context"
		deltaBlock = "no_previous_context"
	}

	res, committed, err := p.runTurn(ctx, sess, cfg, spec, wantDelta, deltaItems, canonicalPrefix, emit)
	res.Committed = committed
	if res.FullReason == "" {
		res.FullReason = fullReason
	}
	if res.DeltaBlock == "" {
		res.DeltaBlock = deltaBlock
	}
	res.DeltaFirstDiff = deltaFirstDiff
	if err == nil {
		return res, nil
	}
	res.FailureClass = classifyWSFailure(err)
	if committed || ctx.Err() != nil {
		// 已经吐出内容: 不能重试, 否则调用方会看到重复片段。
		if isWSConnError(err) {
			sess.broken.Store(true)
		}
		return res, err
	}
	if IsPromptTooLongError(err) {
		// 上下文超限是确定性失败: 重建连接用全量重发只会把同一份超长上下文
		// 再打一次上游 (还会拖慢外层回退/重试), 直接交给调用方做压缩。
		return res, err
	}

	// 未产出任何内容 → 重新建连后用全量重试一次 (覆盖 previous_response_not_found、
	// 上下文失配、增量帧被拒等所有"会话状态不可信"的情形)。
	//
	// 必须换连接而不是原地重试: 失败的那一轮可能还有残余事件在管道里, 原地重试
	// 会把上一轮的尾巴读成这一轮的开头。重建的代价只是一次握手, 只发生在失败路径。
	// 重建会清掉本连接的上下文; 规范历史缓存仍保留上一轮成功的完整前缀, 重试的
	// 全量 input 可回填它, 恢复与上一链一致的上游 token 前缀。
	savedCtx := cloneInputItems(sess.ctxItems)
	if rerr := p.reconnect(ctx, sess, cfg); rerr != nil {
		if ctx.Err() == nil {
			p.noteStickyFallback(key, "connect_failed")
		}
		sess.broken.Store(true)
		return res, err
	}
	retryPrefix := p.cachedHistory(key)
	if len(retryPrefix) == 0 {
		retryPrefix = savedCtx
	}
	res2, committed2, err2 := p.runTurn(ctx, sess, cfg, spec, false, nil, retryPrefix, emit)
	res2.Committed = committed2
	res2.Attempts += res.Attempts
	res2.FullReason = "retry"
	res2.DeltaBlock = ""
	res2.DeltaFirstDiff = ""
	res2.FailureClass = res.FailureClass
	if err2 != nil {
		if cls := classifyWSFailure(err2); cls != "" {
			res2.FailureClass = cls
		}
		if isWSConnError(err2) {
			sess.broken.Store(true)
		}
		return res2, err2
	}
	return res2, nil
}

// ephemeralTurn 用一条新连接发全量; 成功后把它放入池中, 供后续回合增量续接。
//
// 触发场景: 池里没有可用会话 (首次/被淘汰/上次失败丢弃), 以及会话正忙。
// 正忙时不覆盖池里的那条连接 (它属于另一轮正在跑的上下文), 新连接用完即关。
func (p *ResponsesWSPool) ephemeralTurn(
	ctx context.Context,
	key string,
	cfg ResponsesWSConfig,
	spec *responsesWSTurnSpec,
	reason string,
	emit func(types.StreamDelta) error,
) (ResponsesWSTurnResult, error) {
	conn, err := p.dial(ctx, cfg)
	if err != nil {
		if ctx.Err() == nil {
			p.noteStickyFallback(key, "connect_failed")
		}
		// 带上 TotalItems: 握手就失败时 WSAttempts=0 且省略, 靠 items_total
		// 才能和"发过帧但没拿到结果"区分开 (见 llmgw 的 access 记录)。
		return ResponsesWSTurnResult{TotalItems: len(spec.fullInput), FailureClass: "connect_failed"}, err
	}
	sess := &responsesWSSession{conn: conn}
	sess.touch()
	sess.markConnected()

	prefix := p.cachedHistory(key)
	res, committed, err := p.runTurn(ctx, sess, cfg, spec, false, nil, prefix, emit)
	res.Ephemeral = true
	res.FullReason = reason
	res.Committed = committed
	if err != nil {
		res.FailureClass = classifyWSFailure(err)
		closeWSConn(sess.detachConnLocked())
		return res, err
	}
	if res.CompactionReset {
		p.clearHistory(key)
	} else {
		p.rememberHistory(key, sess.ctxItems)
	}

	p.mu.Lock()
	old := p.sessions[key]
	if old == nil {
		p.sessions[key] = sess
	}
	p.mu.Unlock()
	if old != nil {
		// 同键会话正忙 (或刚被并发请求建立): 这条新连接无法入池, 关闭。
		closeWSConn(sess.detachConnLocked())
	}
	return res, nil
}

// rememberHistory 记住某池键最近一次成功轮的规范上下文 (含 reasoning item)。
func (p *ResponsesWSPool) rememberHistory(key string, items []responsesInputItem) {
	if key == "" || len(items) == 0 {
		return
	}
	clone := cloneInputItems(items)
	now := time.Now()
	p.mu.Lock()
	p.histories[key] = &responsesWSHistory{items: clone, lastUsed: now}
	if p.historyTTL > 0 {
		for k, h := range p.histories {
			if now.Sub(h.lastUsed) > p.historyTTL {
				delete(p.histories, k)
			}
		}
	}
	if p.maxHistories > 0 {
		for len(p.histories) > p.maxHistories {
			var (
				oldestKey string
				oldest    time.Time
				found     bool
			)
			for k, h := range p.histories {
				if !found || h.lastUsed.Before(oldest) {
					oldestKey, oldest, found = k, h.lastUsed, true
				}
			}
			if !found {
				break
			}
			delete(p.histories, oldestKey)
		}
	}
	p.mu.Unlock()
}

// clearHistory 清除某池键的规范历史 (compaction_trigger 后基线失效)。
func (p *ResponsesWSPool) clearHistory(key string) {
	if key == "" {
		return
	}
	p.mu.Lock()
	delete(p.histories, key)
	p.mu.Unlock()
}

// cachedHistory 取某池键的规范历史 (过期则丢弃)。
func (p *ResponsesWSPool) cachedHistory(key string) []responsesInputItem {
	p.mu.Lock()
	defer p.mu.Unlock()
	h := p.histories[key]
	if h == nil {
		return nil
	}
	now := time.Now()
	if p.historyTTL > 0 && now.Sub(h.lastUsed) > p.historyTTL {
		delete(p.histories, key)
		return nil
	}
	h.lastUsed = now
	return cloneInputItems(h.items)
}

func (p *ResponsesWSPool) lookup(key string) *responsesWSSession {
	p.mu.Lock()
	sess := p.sessions[key]
	if sess == nil {
		p.mu.Unlock()
		return nil
	}
	now := time.Now()
	if sess.broken.Load() || (p.maxIdle > 0 && sess.idleFor(now) > p.maxIdle) || (p.rotateAfter > 0 && sess.age(now) > p.rotateAfter) {
		delete(p.sessions, key)
		p.mu.Unlock()
		// 先摘表再解锁, 然后用 TryLock 关连接: 正在跑的会话不抢锁
		// (锁序 p.mu→sess.mu 与 streamTurn 的 sess.mu→p.mu 相反, 会死锁)。
		// 关闭的阻塞 I/O 放到 sess.mu 解锁之后。
		if sess.mu.TryLock() {
			conn := sess.detachConnLocked()
			sess.broken.Store(true)
			sess.mu.Unlock()
			closeWSConn(conn)
		}
		return nil
	}
	p.mu.Unlock()
	return sess
}

// sweep 清理过期会话并做容量淘汰 (最久未用优先)。
//
// 锁内只做"摘表"这一件快事: closeSession 的 WriteControl 带 2s 截止时间,
// 放在池锁内会让所有请求 goroutine 在 streamTurn 入口 (每次先 sweep) 排队。
// 因此先收集待关闭会话、解锁后再逐个关。
func (p *ResponsesWSPool) sweep() {
	var victims []*responsesWSSession

	p.mu.Lock()
	now := time.Now()
	for k, fb := range p.fallbacks {
		if p.maxIdle > 0 && now.Sub(fb.lastUsed) > p.maxIdle {
			delete(p.fallbacks, k)
		}
	}
	for k, sess := range p.sessions {
		if sess.broken.Load() || (p.maxIdle > 0 && sess.idleFor(now) > p.maxIdle) || (p.rotateAfter > 0 && sess.age(now) > p.rotateAfter) {
			delete(p.sessions, k)
			victims = append(victims, sess)
		}
	}
	for len(p.sessions) > p.maxSess {
		var (
			oldestKey string
			oldest    int64
			found     bool
		)
		for k, sess := range p.sessions {
			lu := sess.lastUsed.Load()
			if !found || lu < oldest {
				oldestKey, oldest, found = k, lu, true
			}
		}
		if !found {
			break
		}
		victims = append(victims, p.sessions[oldestKey])
		delete(p.sessions, oldestKey)
	}
	p.mu.Unlock()

	for _, sess := range victims {
		// TryLock 失败 = 正在跑一轮: 已摘表, 该轮成功后由 streamTurn 收尾关闭
		// (见 orphan 检查), 失败则由 discard 关闭。
		if sess.mu.TryLock() {
			conn := sess.detachConnLocked()
			sess.broken.Store(true)
			sess.mu.Unlock()
			closeWSConn(conn)
		}
	}
}

// stillPooled 判断会话是否仍挂在池上 (需在持有 sess.mu 时调用)。
// 锁序 sess.mu→p.mu 与 discard 一致。
func (p *ResponsesWSPool) stillPooled(key string, sess *responsesWSSession) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessions[key] == sess
}

// discard 把会话从池中摘除, 并在持有 sess.mu 时摘下连接返回给调用方在锁外关闭。
func (p *ResponsesWSPool) discard(key string, sess *responsesWSSession) *websocket.Conn {
	p.mu.Lock()
	if p.sessions[key] == sess {
		delete(p.sessions, key)
	}
	p.mu.Unlock()
	sess.broken.Store(true)
	return sess.detachConnLocked()
}

// reconnect 在会话上换一条新连接 (旧连接已不可用, 上下文随之丢失)。
func (p *ResponsesWSPool) reconnect(ctx context.Context, sess *responsesWSSession, cfg ResponsesWSConfig) error {
	if old := sess.detachConnLocked(); old != nil {
		// 旧连接已损坏, 直接 Close 不等待 Close 握手 (持会话锁时不阻塞)。
		_ = old.Close()
	}
	conn, err := p.dial(ctx, cfg)
	if err != nil {
		return err
	}
	sess.conn = conn
	sess.ctxItems = nil
	sess.respID = ""
	sess.invariant = ""
	sess.markConnected()
	return nil
}

// ── 单轮执行 ────────────────────────────────────────────────────────────────

// runTurn 在 sess 上发一轮并消费事件流。
//
// 返回值 committed 表示是否已经有可见内容通过 emit 交付 —— 只有 false 时
// 调用方才允许改用全量重试。
func (p *ResponsesWSPool) runTurn(
	ctx context.Context,
	sess *responsesWSSession,
	cfg ResponsesWSConfig,
	spec *responsesWSTurnSpec,
	deltaMode bool,
	deltaItems []responsesInputItem,
	canonicalPrefix []responsesInputItem,
	emit func(types.StreamDelta) error,
) (ResponsesWSTurnResult, bool, error) {
	res := ResponsesWSTurnResult{
		Delta:          deltaMode,
		TotalItems:     len(spec.fullInput),
		Attempts:       1,
		InputReasoning: spec.inputReasoning,
	}
	reconnected := false
	if sess.conn == nil {
		if err := p.reconnect(ctx, sess, cfg); err != nil {
			return res, false, err
		}
		reconnected = true
	}
	if ctx.Err() != nil {
		return res, false, ctx.Err()
	}
	if reconnected && deltaMode {
		// reconnect 会清掉 respID/ctxItems/invariant，调用方在重连前算出的
		// deltaItems 已失去锚点。这里必须降级全量，绝不能发 previous_response_id=""
		// 的纯增量帧 (上游会当作全新上下文，静默丢掉历史)。
		deltaMode = false
		deltaItems = nil
		res.Delta = false
		res.FullReason = "reconnect"
		res.DeltaBlock = "connection_lost"
	}

	items := spec.fullInput
	respID := ""
	if deltaMode {
		respID = sess.respID
		items = deltaItems
		res.SentItems = len(items)
		res.TotalItems = len(spec.fullInput)
		res.DeltaItems = res.TotalItems - res.SentItems
	} else {
		// 全量: 先用规范历史回填可对齐的前缀 (含 reasoning item), 让全量重放
		// 尽量接上上一链的上游 token 前缀缓存; 回填失败时按客户端 input 原样发。
		if merged, reused, reusedReasoning, ok := mergeCanonicalFullWithSchemas(canonicalPrefix, spec.fullInput, spec.toolSchemas()); ok {
			items = merged
			res.MergedItems = reused
			res.MergedReasoning = reusedReasoning
		}
		res.SentItems = len(items)
		// 全量轮以实际发送的 item 数计 total, items_saved 保持 0。
		res.TotalItems = len(items)
		res.DeltaItems = 0
		// 先清空本地上下文认知, 成功后再以本轮 input 重建。
		sess.ctxItems = nil
		sess.respID = ""
		sess.invariant = ""
	}

	frame := responsesWSFrame{
		Type:             "response.create",
		responsesRequest: spec.request(respID, items),
	}
	payload, err := json.Marshal(frame)
	if err != nil {
		return res, false, fmt.Errorf("序列化 Responses WS 帧失败: %w", err)
	}

	// 读写都不观察 ctx: ReadMessage 会一直阻塞到 responsesWSTurnTimeout (300s)。
	// 客户端断开后必须立刻放手 —— 否则该 goroutine 一直持有 sess.mu, 同会话的
	// 后续请求只能退化临时连接, 上游也会继续生成烧 token。gorilla 只承诺
	// Close 可以与所有方法并发调用, 所以 watcher 用 Close 而不是 SetDeadline。
	stopWatch := watchConnOnCancel(ctx, sess.conn)
	defer stopWatch()

	_ = sess.conn.SetWriteDeadline(time.Now().Add(responsesWSWriteTimeout))
	if err := sess.conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return res, false, cerr
		}
		return res, false, &wsConnError{fmt.Errorf("写入 Responses WS 帧失败: %w", err)}
	}

	tr := newOpenAIResponsesStreamTranslator(spec.model)

	// 缓冲首个可见内容之前的 delta: message_start 之类不算内容, 失败重试时
	// 丢掉即可, 不会造成重复的流首。
	var pending []types.StreamDelta
	committed := false
	deliver := func(ds []types.StreamDelta) error {
		for _, d := range ds {
			if committed {
				if err := emit(d); err != nil {
					return err
				}
				continue
			}
			pending = append(pending, d)
			if deltasCarryContent([]types.StreamDelta{d}) {
				committed = true
				for _, pd := range pending {
					if err := emit(pd); err != nil {
						return err
					}
				}
				pending = nil
			}
		}
		return nil
	}
	flushPending := func() error {
		for _, d := range pending {
			if err := emit(d); err != nil {
				return err
			}
		}
		pending = nil
		return nil
	}

	var streamErr error
	malformed := 0
	valid := 0
	for !tr.finished {
		if err := ctx.Err(); err != nil {
			return res, committed, err
		}
		_ = sess.conn.SetReadDeadline(time.Now().Add(responsesWSTurnTimeout))
		_, data, rerr := sess.conn.ReadMessage()
		if rerr != nil {
			if cerr := ctx.Err(); cerr != nil {
				// 连接是被我们的 watcher 关掉的, 别报成上游读失败。
				return res, committed, cerr
			}
			if streamErr != nil {
				break
			}
			if tr.finished {
				break
			}
			return res, committed, &wsConnError{fmt.Errorf("读取 Responses WS 帧失败: %w", rerr)}
		}
		frames := splitWSFrames(data)
		if len(frames) == 0 {
			continue
		}
		for _, f := range frames {
			deltas, terr := tr.translate(f)
			if terr != nil {
				var rse *ResponsesStreamError
				if errors.As(terr, &rse) {
					streamErr = rse
					break
				}
				malformed++
				continue
			}
			valid++
			if derr := deliver(deltas); derr != nil {
				return res, committed, derr
			}
			if tr.finished {
				break
			}
		}
		if streamErr != nil {
			break
		}
	}

	if streamErr != nil {
		return res, committed, streamErr
	}
	if malformed > 0 && valid == 0 {
		return res, committed, fmt.Errorf("Responses WS 未返回可解析事件 (%d 帧全部非法)", malformed)
	}
	if !tr.finished {
		return res, committed, fmt.Errorf("Responses WS 事件流未正常收尾 (无 response.completed)")
	}
	if err := flushPending(); err != nil {
		return res, committed, err
	}

	res.ResponseID = tr.ResponseID()
	res.Assistant = tr.AssistantItems()
	res.Status = tr.status

	// compaction_trigger: 协议要求本轮完成后清空增量基线, 但保留连接供
	// 后续回合使用 (下一轮以全量重建上下文), 与 opencode 的处理一致。
	// 同时清掉规范历史缓存, 避免旧前缀被错误回填进压缩后的新基线。
	if hasCompactionTrigger(spec.fullInput) {
		res.CompactionReset = true
		sess.ctxItems = nil
		sess.respID = ""
		sess.invariant = spec.requestInvariant()
		sess.touch()
		return res, committed, nil
	}

	// 成功: 把本轮实际发送的 input 与模型产出的 item 记进上下文。
	// 全量轮直接以本轮发送的 (可能已回填规范前缀的) items 重建上下文。
	if deltaMode {
		sess.ctxItems = append(cloneInputItems(sess.ctxItems), items...)
	} else {
		sess.ctxItems = cloneInputItems(items)
	}
	sess.ctxItems = append(sess.ctxItems, res.Assistant...)
	sess.respID = res.ResponseID
	sess.invariant = spec.requestInvariant()
	sess.touch()

	// 成功的一轮之后才把会话放回池里; 全量轮在临时会话上也走同一路径,
	// 由调用方决定是否需要 (ephemeralTurn 会立即 close)。
	return res, committed, nil
}

// ── wire ────────────────────────────────────────────────────────────────────

// responsesWSFrame 是 WS 上的 response.create 帧: type 字段 + 与 HTTP body
// 完全相同的 Responses 请求字段。
type responsesWSFrame struct {
	Type string `json:"type"`
	responsesRequest
}

// responsesWSURL 把 HTTP(S) base 转成 /responses 的 WS 地址。
func responsesWSURL(base string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("非法的 Responses WS base URL: %q", base)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("不支持的 Responses WS 协议: %q", base)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/responses"
	return u.String(), nil
}

func (p *ResponsesWSPool) dial(ctx context.Context, cfg ResponsesWSConfig) (*websocket.Conn, error) {
	endpoint, err := responsesWSURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	d := *p.dialer
	if strings.TrimSpace(cfg.Proxy) != "" {
		pu, perr := url.Parse(strings.TrimSpace(cfg.Proxy))
		if perr != nil || pu.Host == "" {
			return nil, fmt.Errorf("非法的 WS 代理地址: %q", cfg.Proxy)
		}
		d.Proxy = http.ProxyURL(pu)
	}

	h := http.Header{}
	h.Set("Authorization", "Bearer "+cfg.APIKey)
	h.Set("x-api-key", cfg.APIKey)
	h.Set("x-opencode-session", cfg.SessionID)
	h.Set("x-opencode-session-id", cfg.SessionID)
	h.Set("x-opencode-request", fmt.Sprintf("req-%d", time.Now().UnixNano()))
	client := cfg.ClientName
	if client == "" {
		client = responsesWSDefaultClient
	}
	h.Set("x-opencode-client", client)
	h.Set("User-Agent", client)
	h.Set(responsesBetaHeaderKey, responsesBetaHeaderValue)

	// 传播调用方 ctx。gorilla v1.5.0 的 DialContext 只把 ctx.Deadline() 设成
	// 底层连接的读 deadline, 握手读阻塞时并不观察 ctx 取消, 因此额外给
	// net.Conn 挂一个"调用方取消即关闭"的 watcher (握手结束即停表)。
	//
	// 必须监听**调用方 ctx**, 不能监听 gorilla 传给 NetDialContext 的派生 ctx:
	// 后者由 DialContext 内部 defer cancel(), 在它返回时立即触发, 会先于本函数
	// 返回就把刚建好的健康连接关掉 (表现为下一轮写入 "use of closed network
	// connection")。20s 握手上限由 d.HandshakeTimeout 保证 (NewResponsesWSPool
	// 已设置), gorilla 会据此给连接设读 deadline。
	handshakeDone := make(chan struct{})
	var (
		handshakeOnce     sync.Once
		handshakeMu       sync.Mutex
		handshakeFinished bool
	)
	finishHandshake := func() {
		handshakeMu.Lock()
		handshakeFinished = true
		handshakeMu.Unlock()
		handshakeOnce.Do(func() { close(handshakeDone) })
	}
	defer finishHandshake()

	baseDial := d.NetDialContext
	d.NetDialContext = func(c context.Context, network, addr string) (net.Conn, error) {
		var (
			nc   net.Conn
			derr error
		)
		if baseDial != nil {
			nc, derr = baseDial(c, network, addr)
		} else {
			nc, derr = (&net.Dialer{}).DialContext(c, network, addr)
		}
		if derr != nil {
			return nil, derr
		}
		go func() {
			select {
			case <-handshakeDone:
				return
			case <-ctx.Done():
			}
			handshakeMu.Lock()
			defer handshakeMu.Unlock()
			if handshakeFinished {
				return
			}
			_ = nc.Close()
		}()
		return nc, nil
	}

	conn, resp, err := d.DialContext(ctx, endpoint, h)
	// 立即停掉握手 watcher, 再处理 err/取消: 否则 DialContext 成功返回到
	// 函数返回之间的取消窗口会关掉刚建好的健康连接。
	finishHandshake()
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			// 调用方取消/超时: 返回 ctx 错误本身, 上层可用 errors.Is 区分。
			return nil, cerr
		}
		if resp != nil {
			return nil, &wsConnError{fmt.Errorf("连接 Responses WS 失败 (%d %s): %w", resp.StatusCode, resp.Status, err)}
		}
		return nil, &wsConnError{fmt.Errorf("连接 Responses WS 失败: %w", err)}
	}
	// 读上限给足: 单帧是 JSON 事件, 正常远小于 1MB, 但推理模型的长参数帧不设死。
	conn.SetReadLimit(8 << 20)
	return conn, nil
}

// splitWSFrames 把一条 WS 文本消息拆成若干 JSON 载荷。
//
// Console 有时把多个事件塞进一条消息 (换行分隔), 也可能带 SSE 风格的
// "data:" 前缀。探针实测两种形态都出现过, 因此按行拆并剥前缀。
func splitWSFrames(data []byte) [][]byte {
	var out [][]byte
	for _, line := range bytes.Split(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || bytes.Equal(line, []byte("[DONE]")) {
			continue
		}
		line = bytes.TrimPrefix(line, []byte("data:"))
		line = bytes.TrimSpace(line)
		if len(line) == 0 || bytes.Equal(line, []byte("[DONE]")) {
			continue
		}
		out = append(out, append([]byte(nil), line...))
	}
	return out
}

// ── 小工具 ──────────────────────────────────────────────────────────────────

// itemsPrefix 判断 prefix 是否是 full 的严格前缀 (且 full 有新增 item)。
//
// 不能按原始 JSON 字节比较: 同一语义的助手历史在客户端回显时, tool_use 的
// arguments 可能是不同键序/空白, assistant message 的 content part 可能带
// 额外注解 (annotations/logprobs/phase), reasoning item 可能带新 id/status。
// 字节比较会把这些全部判为失配 → 永远全量, 增量形同虚设 (线上 ws_delta
// 恒 false / items_saved 恒 0)。
//
// 这里对齐 opencode open-responses-continuation.ts 的 comparable():
//   - 递归规范 JSON (对象键排序, 数值规范化);
//   - assistant message 只保留 role/content (output_text 归一为 type+text)/phase;
//   - function_call 只保留 type/call_id/name/arguments, 且 arguments 先解析成
//     JSON 再规范比较 (键序/空白无关);
//   - custom_tool_call 只保留 type/call_id/name/input;
//   - reasoning 只保留 type/summary/encrypted_content。
//
// 任何无法规范解析或语义确有差异的情况返回 false, 退化为全量 —— 只损失
// 上传优化, 不影响正确性。
func itemsPrefix(prefix, full []responsesInputItem) bool {
	_, ok := responsesDeltaItems(prefix, full)
	return ok
}

// isReasoningInputItem 判断一个 input item 是否是 reasoning。
func isReasoningInputItem(it responsesInputItem) bool {
	var v struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(it.Raw, &v) == nil && v.Type == "reasoning"
}

// countReasoningItems 统计 input 里 reasoning item 的个数。
func countReasoningItems(items []responsesInputItem) int {
	n := 0
	for _, it := range items {
		if isReasoningInputItem(it) {
			n++
		}
	}
	return n
}

// responsesItemsComparable 判断两个 input item 按增量比较口径是否语义一致。
func responsesItemsComparable(a, b responsesInputItem) bool {
	return responsesItemsComparableWithSchemas(a, b, nil)
}

func responsesItemsComparableWithSchemas(a, b responsesInputItem, schemas map[string]interface{}) bool {
	if bytes.Equal(a.Raw, b.Raw) {
		return true
	}
	return comparableResponsesItemWithSchemas(a.Raw, schemas) == comparableResponsesItemWithSchemas(b.Raw, schemas)
}

// mergeCanonicalFull 尝试用规范历史前缀构造全量重放的 input。
//
// 场景: 连接被淘汰/重建后只能发全量; 客户端从 Anthropic 历史重渲染出的 input
// 往往不带上一轮的 reasoning item, 或 item 形态与 Console 上下文略有差异。
// 直接把重渲染结果发上去, 上游前缀缓存最多命中稳定基座前缀 (系统提示+工具),
// 历史越长浪费越大。这里把规范历史 (上一轮成功后的完整上下文, 含 reasoning)
// 中与 full 开头逐项可比一致的前缀整体复用, 只把 full 里真正新增的尾部接上。
// 复用后的 token 前缀与上一链一致, 全量轮也能命中整段历史缓存。
//
// 约束: 只复用从开头起严格按序可比一致的前缀 (跳过 reasoning 比较。full 开头
// 若带 reasoning, 以规范历史里的版本为准, 不重复保留)。任何早期项改写的
// 场景 (system 变化、历史裁剪/改写) 都会在首个失配处停止; 一项都不匹配时
// 返回 ok=false, 调用方退回原样全量。返回的 reusedItems 是复用的规范前缀
// item 数 (含 reasoning), reusedReasoning 是其中 reasoning 数。
func mergeCanonicalFull(prev, full []responsesInputItem) (merged []responsesInputItem, reusedItems, reusedReasoning int, ok bool) {
	return mergeCanonicalFullWithSchemas(prev, full, nil)
}

func mergeCanonicalFullWithSchemas(prev, full []responsesInputItem, schemas map[string]interface{}) (merged []responsesInputItem, reusedItems, reusedReasoning int, ok bool) {
	if len(prev) == 0 || len(full) == 0 {
		return nil, 0, 0, false
	}
	prevNonRev := make([]int, 0, len(prev))
	for i, it := range prev {
		if !isReasoningInputItem(it) {
			prevNonRev = append(prevNonRev, i)
		}
	}
	if len(prevNonRev) == 0 {
		return nil, 0, 0, false
	}
	matched := 0
	lastFullMatched := -1
	lastPrevMatched := -1
	for fi, f := range full {
		if isReasoningInputItem(f) {
			continue
		}
		if matched >= len(prevNonRev) {
			break
		}
		pi := prevNonRev[matched]
		if !responsesItemsComparableWithSchemas(prev[pi], f, schemas) {
			break
		}
		matched++
		lastFullMatched = fi
		lastPrevMatched = pi
	}
	if matched == 0 || lastFullMatched < 0 {
		return nil, 0, 0, false
	}
	end := lastPrevMatched + 1
	tailStart := lastFullMatched + 1
	if matched == len(prevNonRev) {
		// prev 全部非 reasoning 项都匹配上了: 若 prev 尾部还有孤立 reasoning,
		// 一并并入前缀; 同时跳过 full 尾部开头的 reasoning 回显, 避免重复。
		hasTrailingReasoning := false
		for i := lastPrevMatched + 1; i < len(prev); i++ {
			if isReasoningInputItem(prev[i]) {
				hasTrailingReasoning = true
				break
			}
		}
		if hasTrailingReasoning {
			end = len(prev)
			for tailStart < len(full) && isReasoningInputItem(full[tailStart]) {
				tailStart++
			}
		}
	}
	prefix := prev[:end]
	merged = make([]responsesInputItem, 0, len(prefix)+len(full)-tailStart)
	merged = append(merged, prefix...)
	if tailStart < len(full) {
		merged = append(merged, full[tailStart:]...)
	}
	for _, it := range prefix {
		if isReasoningInputItem(it) {
			reusedReasoning++
		}
	}
	return merged, len(prefix), reusedReasoning, true
}

// responsesDeltaBlockReason 给出增量判定失败的结构原因 (只含 item 类型计数)。
// 用于遥测定位"全量为什么发生", 不记录任何文本内容。
func responsesDeltaBlockReason(prefix, full []responsesInputItem) string {
	return responsesDeltaBlockReasonWithSchemas(prefix, full, nil)
}

func responsesDeltaBlockReasonWithSchemas(prefix, full []responsesInputItem, schemas map[string]interface{}) string {
	all := make(map[string]int, len(prefix))
	kinds := make(map[string]string, len(prefix))
	oldCount := 0
	for _, it := range prefix {
		if isReasoningInputItem(it) {
			continue
		}
		key := comparableResponsesItemWithSchemas(it.Raw, schemas)
		all[key]++
		if _, ok := kinds[key]; !ok {
			kinds[key] = responsesItemKind(it)
		}
		oldCount++
	}
	if oldCount == 0 {
		return "old_empty"
	}
	need := make(map[string]int, len(all))
	for k, n := range all {
		need[k] = n
	}
	extra := 0
	for _, it := range full {
		if isReasoningInputItem(it) {
			continue
		}
		key := comparableResponsesItemWithSchemas(it.Raw, schemas)
		if need[key] > 0 {
			need[key]--
			continue
		}
		extra++
	}
	missingByKind := map[string]int{}
	missing := 0
	for k, n := range need {
		if n > 0 {
			missing += n
			missingByKind[kinds[k]] += n
		}
	}
	if missing == 0 && extra == 0 {
		return "no_new"
	}
	var parts []string
	if missing > 0 {
		names := make([]string, 0, len(missingByKind))
		for k := range missingByKind {
			names = append(names, k)
		}
		sort.Slice(names, func(i, j int) bool {
			if missingByKind[names[i]] != missingByKind[names[j]] {
				return missingByKind[names[i]] > missingByKind[names[j]]
			}
			return names[i] < names[j]
		})
		top := names
		if len(top) > 3 {
			top = top[:3]
		}
		items := make([]string, 0, len(top))
		for _, k := range top {
			items = append(items, fmt.Sprintf("%s×%d", k, missingByKind[k]))
		}
		parts = append(parts, fmt.Sprintf("missing=%d(%s)", missing, strings.Join(items, ",")))
	}
	if extra > 0 {
		parts = append(parts, fmt.Sprintf("new=%d", extra))
	}
	return strings.Join(parts, ",")
}

// responsesDeltaFirstDiff 返回去掉 reasoning 后按序比较的首个差异位置。
// 仅记录下标与类型标签, 不含任何文本内容。
func responsesDeltaFirstDiff(prefix, full []responsesInputItem) string {
	return responsesDeltaFirstDiffWithSchemas(prefix, full, nil)
}

func responsesDeltaFirstDiffWithSchemas(prefix, full []responsesInputItem, schemas map[string]interface{}) string {
	prev := make([]responsesInputItem, 0, len(prefix))
	for _, it := range prefix {
		if !isReasoningInputItem(it) {
			prev = append(prev, it)
		}
	}
	next := make([]responsesInputItem, 0, len(full))
	for _, it := range full {
		if !isReasoningInputItem(it) {
			next = append(next, it)
		}
	}
	n := len(prev)
	if len(next) < n {
		n = len(next)
	}
	for i := 0; i < n; i++ {
		if !responsesItemsComparableWithSchemas(prev[i], next[i], schemas) {
			detail := responsesItemDiffDetail(prev[i], next[i])
			if detail != "" {
				return fmt.Sprintf("idx=%d(prev=%s,full=%s;%s)", i, responsesItemKind(prev[i]), responsesItemKind(next[i]), detail)
			}
			return fmt.Sprintf("idx=%d(prev=%s,full=%s)", i, responsesItemKind(prev[i]), responsesItemKind(next[i]))
		}
	}
	if len(prev) == len(next) {
		return ""
	}
	if len(prev) < len(next) {
		return fmt.Sprintf("idx=%d(prev=end,full=%s)", len(prev), responsesItemKind(next[len(prev)]))
	}
	return fmt.Sprintf("idx=%d(prev=%s,full=end)", len(next), responsesItemKind(prev[len(next)]))
}

// responsesItemDiffDetail 给出同类型 item 首个失配的字段级诊断。
// 只记录字段名、相等标记、原始参数长度与 JSON 合法性，绝不输出字段内容。
func responsesItemDiffDetail(a, b responsesInputItem) string {
	var ma, mb map[string]interface{}
	if json.Unmarshal(a.Raw, &ma) != nil || json.Unmarshal(b.Raw, &mb) != nil {
		return "parse=fail"
	}
	ta, _ := ma["type"].(string)
	tb, _ := mb["type"].(string)
	if ta != tb {
		return "type=neq"
	}
	switch ta {
	case "function_call":
		return strings.Join([]string{
			responsesFieldEq("call_id", ma["call_id"], mb["call_id"]),
			responsesFieldEq("name", ma["name"], mb["name"]),
			responsesArgumentsDiff(ma["arguments"], mb["arguments"]),
		}, ",")
	case "message":
		parts := []string{responsesFieldEq("role", ma["role"], mb["role"])}
		if !reflect.DeepEqual(ma["content"], mb["content"]) {
			parts = append(parts, fmt.Sprintf("content=neq(len_a=%d,len_b=%d)", responsesContentTextLen(ma["content"]), responsesContentTextLen(mb["content"])))
		} else {
			parts = append(parts, "content=eq")
		}
		return strings.Join(parts, ",")
	default:
		return "body=neq"
	}
}

func responsesFieldEq(name string, a, b interface{}) string {
	if reflect.DeepEqual(a, b) {
		return name + "=eq"
	}
	return name + "=neq"
}

// responsesArgumentsDiff 比较 function_call 的 arguments 语义值并给出安全元数据。
func responsesArgumentsDiff(a, b interface{}) string {
	sa, aStr := a.(string)
	sb, bStr := b.(string)
	if aStr && bStr {
		var pa, pb interface{}
		ea := json.Unmarshal([]byte(sa), &pa)
		eb := json.Unmarshal([]byte(sb), &pb)
		if ea == nil && eb == nil && reflect.DeepEqual(pa, pb) {
			return fmt.Sprintf("arguments=eq(len_a=%d,len_b=%d,json=ok/ok)", len(sa), len(sb))
		}
		va, vb := "ok", "ok"
		if ea != nil {
			va = "invalid"
		}
		if eb != nil {
			vb = "invalid"
		}
		detail := fmt.Sprintf("arguments=neq(len_a=%d,len_b=%d,json=%s/%s", len(sa), len(sb), va, vb)
		if ea == nil && eb == nil {
			detail += responsesArgsKeyDiff(pa, pb)
		}
		return detail + ")"
	}
	if reflect.DeepEqual(a, b) {
		return "arguments=eq"
	}
	return fmt.Sprintf("arguments=neq(type_a=%T,type_b=%T)", a, b)
}

// responsesArgsKeyDiff 只列出 JSON 参数对象的键级差异 (键名属于工具 schema,
// 不含参数值内容), 用于定位客户端回显与上游规范参数的结构失配。
func responsesArgsKeyDiff(a, b interface{}) string {
	ma, oka := a.(map[string]interface{})
	mb, okb := b.(map[string]interface{})
	if !oka || !okb {
		return ""
	}
	var onlyA, onlyB, changed []string
	for k, va := range ma {
		vb, ok := mb[k]
		if !ok {
			onlyA = append(onlyA, k)
			continue
		}
		if !reflect.DeepEqual(va, vb) {
			changed = append(changed, k)
		}
	}
	for k := range mb {
		if _, ok := ma[k]; !ok {
			onlyB = append(onlyB, k)
		}
	}
	sort.Strings(onlyA)
	sort.Strings(onlyB)
	sort.Strings(changed)
	var parts []string
	if len(onlyA) > 0 {
		parts = append(parts, "keys_a="+strings.Join(onlyA, "|"))
	}
	if len(onlyB) > 0 {
		parts = append(parts, "keys_b="+strings.Join(onlyB, "|"))
	}
	if len(changed) > 0 {
		parts = append(parts, "changed="+strings.Join(changed, "|"))
	}
	if len(parts) == 0 {
		return ""
	}
	return "," + strings.Join(parts, ",")
}

// responsesContentTextLen 汇总消息 content 里文本片段长度 (用于诊断，不区分文本差异内容)。
func responsesContentTextLen(content interface{}) int {
	var total int
	switch c := content.(type) {
	case string:
		total = len(c)
	case []interface{}:
		for _, part := range c {
			pm, ok := part.(map[string]interface{})
			if !ok {
				continue
			}
			if s, ok := pm["text"].(string); ok {
				total += len(s)
			}
		}
	}
	return total
}

// hasCompactionTrigger 检查 input 是否带 Responses 协议的 compaction_trigger item。
func hasCompactionTrigger(items []responsesInputItem) bool {
	for _, it := range items {
		var v struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(it.Raw, &v) == nil && v.Type == "compaction_trigger" {
			return true
		}
	}
	return false
}

// Claude Code 自动压缩 (auto-compact) 摘要请求的稳定 user 文本标记。
// 命中时历史重写是客户端预期行为, 不是增量协议失配。
const (
	compactionPromptLead  = "CRITICAL: Respond with TEXT ONLY."
	compactionPromptTopic = "detailed summary of the conversation so far"
)

// hasAnthropicCompactionSummaryPrompt 检查最后一条 user 消息是否 Claude Code
// 自动压缩摘要指令。只读文本判定, 不记录内容。
func hasAnthropicCompactionSummaryPrompt(items []responsesInputItem) bool {
	for i := len(items) - 1; i >= 0; i-- {
		var it struct {
			Type    string          `json:"type"`
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(items[i].Raw, &it) != nil {
			continue
		}
		if it.Role != "user" || (it.Type != "" && it.Type != "message") {
			continue
		}
		var text string
		if json.Unmarshal(it.Content, &text) != nil {
			var parts []struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(it.Content, &parts) != nil {
				return false
			}
			var sb strings.Builder
			for _, part := range parts {
				sb.WriteString(part.Text)
				sb.WriteByte('\n')
			}
			text = sb.String()
		}
		return strings.Contains(text, compactionPromptLead) &&
			strings.Contains(text, compactionPromptTopic)
	}
	return false
}

// responsesItemKind 返回 item 的短类型标签 (仅用于诊断计数)。
func responsesItemKind(it responsesInputItem) string {
	var v struct {
		Type string `json:"type"`
		Role string `json:"role"`
	}
	if json.Unmarshal(it.Raw, &v) == nil {
		if v.Type == "message" || (v.Type == "" && v.Role != "") {
			if v.Role != "" {
				return "message." + v.Role
			}
			return "message"
		}
		if v.Type != "" {
			return v.Type
		}
	}
	return "unknown"
}

// responsesDeltaItems 求本轮增量真正需要上传的新 item 序列。
//
// 除了规范化比较, 还必须容忍两种客户端历史形态:
//  1. reasoning item 在两侧缺失/多出: Anthropic 客户端回显历史时经常不带
//     上一轮的 thinking 块, 但 Console 会话上下文里上一轮 response 的
//     reasoning 输出本来就已经存在 (previous_response_id 保留上游原始输出),
//     所以两侧 reasoning 都从对齐序列里剔除;
//  2. 客户端把连续工具循环合并进同一条 assistant/user 消息: 旧 item 的相对
//     位置会被挪动 (e.g. 新 function_call 插到旧 tool_result 之前、旧 user
//     文本被挪到末尾), 但所有已发送过的旧 item 仍原样出现在 full 里。
//
// 因此按"旧 item 多重集必须被 full 完整覆盖"判定: 只有旧上下文里没有剩余
// 匹配的 item 才算新内容; 新内容按在 full 中出现的顺序发送, 服务端旧的
// 时间序上下文保持不变。任一旧 item 在 full 中消失/被改写 (系统提示变化、
// 历史裁剪、参数修改) 都返回 false 退化为全量。没有新增 item 时也返回 false。
func responsesDeltaItems(prefix, full []responsesInputItem) ([]responsesInputItem, bool) {
	return responsesDeltaItemsWithSchemas(prefix, full, nil)
}

func responsesDeltaItemsWithSchemas(prefix, full []responsesInputItem, schemas map[string]interface{}) ([]responsesInputItem, bool) {
	remaining := make(map[string]int, len(prefix))
	oldCount := 0
	for _, it := range prefix {
		if isReasoningInputItem(it) {
			continue
		}
		remaining[comparableResponsesItemWithSchemas(it.Raw, schemas)]++
		oldCount++
	}
	if oldCount == 0 {
		return nil, false
	}
	var delta []responsesInputItem
	for _, it := range full {
		if isReasoningInputItem(it) {
			continue
		}
		key := comparableResponsesItemWithSchemas(it.Raw, schemas)
		if remaining[key] > 0 {
			remaining[key]--
			continue
		}
		delta = append(delta, it)
	}
	for _, n := range remaining {
		if n > 0 {
			return nil, false
		}
	}
	if len(delta) == 0 {
		return nil, false
	}
	return delta, true
}

// comparableResponsesItem 把一个 input item 转成规范化比较串。
func comparableResponsesItem(raw json.RawMessage) string {
	return comparableResponsesItemWithSchemas(raw, nil)
}

func comparableResponsesItemWithSchemas(raw json.RawMessage, schemas map[string]interface{}) string {
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "raw:" + string(raw)
	}
	return canonicalJSON(normalizeComparableItemWithSchemas(v, schemas))
}

func normalizeComparableItem(v interface{}) interface{} {
	return normalizeComparableItemWithSchemas(v, nil)
}

func normalizeComparableItemWithSchemas(v interface{}, schemas map[string]interface{}) interface{} {
	m, ok := v.(map[string]interface{})
	if !ok {
		return v
	}
	typ, _ := m["type"].(string)
	switch typ {
	case "message":
		if role, _ := m["role"].(string); role == "assistant" {
			out := map[string]interface{}{"role": "assistant"}
			if content, ok := m["content"]; ok {
				if arr, ok := content.([]interface{}); ok {
					cp := make([]interface{}, len(arr))
					for i, p := range arr {
						if pm, ok := p.(map[string]interface{}); ok {
							if pt, _ := pm["type"].(string); pt == "output_text" {
								cp[i] = map[string]interface{}{"type": "output_text", "text": pm["text"]}
								continue
							}
						}
						cp[i] = p
					}
					out["content"] = cp
				} else {
					out["content"] = content
				}
			}
			if phase, ok := m["phase"]; ok {
				out["phase"] = phase
			}
			return out
		}
	case "function_call":
		args := m["arguments"]
		if str, ok := args.(string); ok {
			var parsed interface{}
			if json.Unmarshal([]byte(str), &parsed) == nil {
				args = parsed
			}
		}
		if len(schemas) > 0 {
			if name, ok := m["name"].(string); ok {
				if schema, ok := schemas[name].(map[string]interface{}); ok {
					args = applyJSONSchemaDefaults(args, schema)
				}
			}
		}
		out := map[string]interface{}{"type": "function_call", "arguments": args}
		if v, ok := m["call_id"]; ok {
			out["call_id"] = v
		}
		if v, ok := m["name"]; ok {
			out["name"] = v
		}
		return out
	case "custom_tool_call":
		out := map[string]interface{}{"type": "custom_tool_call"}
		for _, k := range []string{"call_id", "name", "input"} {
			if v, ok := m[k]; ok {
				out[k] = v
			}
		}
		return out
	case "reasoning":
		out := map[string]interface{}{"type": "reasoning"}
		for _, k := range []string{"summary", "encrypted_content"} {
			if v, ok := m[k]; ok {
				out[k] = v
			}
		}
		return out
	}
	return m
}

// applyJSONSchemaDefaults 在语义比较前，把 JSON Schema 中声明了 default 的
// 缺失字段补上。Claude Code 客户端在解析/回显工具调用时会按 schema 补默认值
// (如 Edit.replace_all=false、ToolSearch.max_results=5)，而上游原始
// function_call.arguments 里模型省略了这些可选字段；不归一会误判失配。
// 只补缺失键，不覆盖已有值 (显式非默认值仍会被判为真实差异)。
func applyJSONSchemaDefaults(value interface{}, schema map[string]interface{}) interface{} {
	if schema == nil {
		return value
	}
	switch v := value.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(v))
		for k, val := range v {
			out[k] = val
		}
		if props, ok := schema["properties"].(map[string]interface{}); ok {
			for name, rawProp := range props {
				prop, ok := rawProp.(map[string]interface{})
				if !ok {
					continue
				}
				if cur, exists := out[name]; exists {
					out[name] = applyJSONSchemaDefaults(cur, prop)
					continue
				}
				if def, has := prop["default"]; has {
					out[name] = applyJSONSchemaDefaults(cloneJSONValue(def), prop)
				}
			}
		}
		return out
	case []interface{}:
		if items, ok := schema["items"].(map[string]interface{}); ok {
			out := make([]interface{}, len(v))
			for i, elem := range v {
				out[i] = applyJSONSchemaDefaults(elem, items)
			}
			return out
		}
	}
	return value
}

// cloneJSONValue 复制 JSON 解码得到的值，避免多个 item 共享同一默认值 map/slice。
func cloneJSONValue(v interface{}) interface{} {
	switch x := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, val := range x {
			out[k] = cloneJSONValue(val)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, elem := range x {
			out[i] = cloneJSONValue(elem)
		}
		return out
	default:
		return v
	}
}

// canonicalJSON 递归输出键序稳定的 JSON 文本 (对象键按字典序排序)。
func canonicalJSON(v interface{}) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case map[string]interface{}:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			b.Write(kb)
			b.WriteByte(':')
			b.WriteString(canonicalJSON(x[k]))
		}
		b.WriteByte('}')
		return b.String()
	case []interface{}:
		var b strings.Builder
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(canonicalJSON(e))
		}
		b.WriteByte(']')
		return b.String()
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprintf("%v", x)
		}
		return string(b)
	}
}

func cloneInputItems(in []responsesInputItem) []responsesInputItem {
	if len(in) == 0 {
		return nil
	}
	out := make([]responsesInputItem, len(in))
	copy(out, in)
	return out
}

// wsConnError 标记"连接本身不可再用"的错误 (建连/读/写失败)。
//
// 用类型而不是错误文案判定: 文案是给人看的, 措辞一改 isWSConnError 就会
// 静默失配, 坏连接被一直复用。协议级错误 (ResponsesStreamError) 不走这个类型。
type wsConnError struct{ err error }

func (e *wsConnError) Error() string { return e.err.Error() }
func (e *wsConnError) Unwrap() error { return e.err }

// wsStickyFallbackError 表示该对话链处于粘性 HTTP 回退窗口，本轮未尝试 WS。
type wsStickyFallbackError struct{ reason string }

func (e *wsStickyFallbackError) Error() string { return "sticky_http_fallback:" + e.reason }

// classifyWSFailure 把 WS 错误归类为稳定短标签，供重试/回退策略与遥测共用。
func classifyWSFailure(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var rse *ResponsesStreamError
	if errors.As(err, &rse) {
		text := strings.ToLower(strings.Join([]string{rse.Code, rse.Type, rse.Message}, " "))
		switch {
		case contextLengthExceeded(rse.Code, rse.Message), contextLengthExceeded(rse.Type, rse.Message), isPromptTooLongText(text):
			return "context_length_exceeded"
		case strings.Contains(text, "previous_response_not_found"):
			return "previous_response_not_found"
		case strings.Contains(text, "websocket_connection_limit_reached"):
			return "connection_limit"
		case strings.Contains(text, "message_too_large"), strings.Contains(text, "frame too large"):
			return "message_too_large"
		case strings.Contains(text, "invalid_request"), strings.Contains(text, "invalid request"):
			return "invalid_request"
		default:
			return "provider_error"
		}
	}
	if errors.Is(err, websocket.ErrReadLimit) {
		return "message_too_large"
	}
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		if ce.Code == websocket.CloseMessageTooBig {
			return "message_too_large"
		}
		return "ws_closed"
	}
	low := strings.ToLower(err.Error())
	switch {
	case isPromptTooLongText(low):
		return "context_length_exceeded"
	case strings.Contains(low, "previous_response_not_found"):
		return "previous_response_not_found"
	case strings.Contains(low, "websocket_connection_limit_reached"):
		return "connection_limit"
	case strings.Contains(low, "message_too_large"), strings.Contains(low, "read limit"):
		return "message_too_large"
	case strings.Contains(low, "连接 responses ws 失败"):
		return "connect_failed"
	case strings.Contains(low, "deadline exceeded"), strings.Contains(low, "timeout"):
		return "timeout"
	}
	if isWSConnError(err) {
		return "ws_conn_error"
	}
	return "ws_error"
}

// isWSConnError 判断错误是否意味着连接本身不可再用 (而非"这一轮的内容有问题")。
func isWSConnError(err error) bool {
	var ce *wsConnError
	return errors.As(err, &ce)
}

// watchConnOnCancel 在 ctx 取消时关闭连接, 让阻塞中的 ReadMessage 立即返回。
// 返回的 stop 必须在本轮结束 (成功或失败) 后调用, 避免误关已回到池里的连接。
func watchConnOnCancel(ctx context.Context, conn *websocket.Conn) (stop func()) {
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
		case <-ctx.Done():
			select {
			case <-done:
			default:
				_ = conn.Close()
			}
		}
	}()
	return func() { close(done) }
}

// ── HTTP 回退 ───────────────────────────────────────────────────────────────

// responsesHTTPInfo 是一次 HTTP /responses 尝试的可观测元数据。它只描述
// HTTP 回退分支, 与 WS 回合的 SessionID/ResponseID/UpstreamStatus 分开记录。
type responsesHTTPInfo struct {
	Status         int    // HTTP 状态码 (0 = 未拿到响应)
	UpstreamStatus string // Responses 对象 status: completed | incomplete | failed ...
	ResponseID     string // Responses 对象 id
}

// StreamResponsesHTTP 用普通 HTTP POST /responses 发一整轮, 逐条回调 Anthropic
// StreamDelta。
//
// 它是 WS 增量路径的**兜底传输**: Console 的 WS 通道不可用 (握手被拒、连接被
// 单方面关闭、协议升级失败) 时, 同一份请求仍能按 Responses 协议走 HTTP。
// 只该在 WS 还没交付任何可见内容时调用 —— 否则客户端会看到重复的开头。
//
// hc 由调用方提供 (llmgw 的 Server 有按代理分组的客户端); baseURL 形如
// https://opencode.ai/inference/go/openai/v1, 端点 = baseURL + "/responses"。
func StreamResponsesHTTP(
	ctx context.Context,
	hc *http.Client,
	baseURL, apiKey, sessionID string,
	req types.APIRequest,
	emit func(types.StreamDelta) error,
) error {
	_, err := streamResponsesHTTPDetailed(ctx, hc, baseURL, apiKey, sessionID, req, emit)
	return err
}

func streamResponsesHTTPDetailed(
	ctx context.Context,
	hc *http.Client,
	baseURL, apiKey, sessionID string,
	req types.APIRequest,
	emit func(types.StreamDelta) error,
	policy ...*thinkingpolicy.Config,
) (responsesHTTPInfo, error) {
	if emit == nil {
		emit = func(types.StreamDelta) error { return nil }
	}
	var info responsesHTTPInfo
	if p := firstThinkingPolicy(policy); p != nil {
		thinkingpolicy.ApplyToRequest(&req, p)
	}
	rreq, err := anthropicToResponses(req, true, policy...)
	if err != nil {
		return info, err
	}
	rreq.PromptCacheKey = responsesPromptCacheKey(sessionID, req)
	body, err := json.Marshal(rreq)
	if err != nil {
		return info, fmt.Errorf("序列化 Responses 请求失败: %w", err)
	}
	httpReq, err := newResponsesHTTPRequest(ctx, http.MethodPost,
		responsesHTTPEndpoint(baseURL), apiKey, sessionID, body, true)
	if err != nil {
		return info, err
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(httpReq)
	if err != nil {
		return info, fmt.Errorf("HTTP Responses 请求失败: %w", err)
	}
	defer resp.Body.Close()
	info.Status = resp.StatusCode
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		body := strings.TrimSpace(string(msg))
		if ptl := promptTooLongFromBody(resp.StatusCode, msg); ptl != nil {
			return info, ptl
		}
		return info, fmt.Errorf("HTTP Responses 返回 %d: %s", resp.StatusCode, body)
	}

	tr := newOpenAIResponsesStreamTranslator(rreq.Model)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 1024*1024), 8<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		deltas, terr := tr.translate([]byte(data))
		if terr != nil {
			info.ResponseID = tr.ResponseID()
			info.UpstreamStatus = tr.UpstreamStatus()
			var rse *ResponsesStreamError
			if errors.As(terr, &rse) {
				return info, rse
			}
			continue
		}
		for _, d := range deltas {
			if err := emit(d); err != nil {
				info.ResponseID = tr.ResponseID()
				info.UpstreamStatus = tr.UpstreamStatus()
				return info, err
			}
		}
		if tr.finished {
			info.ResponseID = tr.ResponseID()
			info.UpstreamStatus = tr.UpstreamStatus()
			return info, nil
		}
	}
	if err := scanner.Err(); err != nil {
		info.ResponseID = tr.ResponseID()
		info.UpstreamStatus = tr.UpstreamStatus()
		return info, fmt.Errorf("读取 HTTP Responses 流失败: %w", err)
	}
	if !tr.finished {
		info.ResponseID = tr.ResponseID()
		info.UpstreamStatus = tr.UpstreamStatus()
		return info, fmt.Errorf("HTTP Responses 事件流未正常收尾 (无 response.completed)")
	}
	return info, nil
}

// CollectResponsesHTTP 是 StreamResponsesHTTP 的非流式版本: 一次 POST 拿完整
// Responses 对象, 再解析成 Anthropic 响应。回退判定与流式一致。
func CollectResponsesHTTP(
	ctx context.Context,
	hc *http.Client,
	baseURL, apiKey, sessionID string,
	req types.APIRequest,
) (*types.APIResponse, error) {
	out, _, err := collectResponsesHTTPDetailed(ctx, hc, baseURL, apiKey, sessionID, req)
	return out, err
}

func collectResponsesHTTPDetailed(
	ctx context.Context,
	hc *http.Client,
	baseURL, apiKey, sessionID string,
	req types.APIRequest,
	policy ...*thinkingpolicy.Config,
) (*types.APIResponse, responsesHTTPInfo, error) {
	var info responsesHTTPInfo
	if p := firstThinkingPolicy(policy); p != nil {
		thinkingpolicy.ApplyToRequest(&req, p)
	}
	rreq, err := anthropicToResponses(req, false, policy...)
	if err != nil {
		return nil, info, err
	}
	rreq.PromptCacheKey = responsesPromptCacheKey(sessionID, req)
	body, err := json.Marshal(rreq)
	if err != nil {
		return nil, info, fmt.Errorf("序列化 Responses 请求失败: %w", err)
	}
	httpReq, err := newResponsesHTTPRequest(ctx, http.MethodPost,
		responsesHTTPEndpoint(baseURL), apiKey, sessionID, body, false)
	if err != nil {
		return nil, info, err
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(httpReq)
	if err != nil {
		return nil, info, fmt.Errorf("HTTP Responses 请求失败: %w", err)
	}
	defer resp.Body.Close()
	info.Status = resp.StatusCode
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, info, fmt.Errorf("读取 HTTP Responses 响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		body := strings.TrimSpace(textutil.TruncateBytes(string(raw), 512, "…"))
		if ptl := promptTooLongFromBody(resp.StatusCode, raw); ptl != nil {
			return nil, info, ptl
		}
		return nil, info, fmt.Errorf("HTTP Responses 返回 %d: %s", resp.StatusCode, body)
	}
	var meta struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(raw, &meta)
	info.ResponseID = meta.ID
	info.UpstreamStatus = meta.Status
	out, perr := parseOpenAIResponsesResponse(rreq.Model, raw)
	if perr != nil {
		return nil, info, perr
	}
	return &out, info, nil
}

// responsesHTTPEndpoint 由 Responses base 拼出 HTTP 端点 (base 可能带 /v1)。
func responsesHTTPEndpoint(base string) string {
	return strings.TrimRight(strings.TrimSpace(base), "/") + "/responses"
}

// newResponsesHTTPRequest 构造一次 Responses HTTP 请求, 头与 WS 握手保持同源。
//
// 不带 stream=true 时也不设 Accept: 上游按 body 的 stream 字段决定返回形态,
// 显式 Accept 反而在部分网关上是多余的约束。
func newResponsesHTTPRequest(
	ctx context.Context,
	method, endpoint, apiKey, sessionID string,
	body []byte,
	stream bool,
) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("创建 HTTP Responses 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set(responsesBetaHeaderKey, responsesBetaHeaderValue)
	if sessionID != "" {
		// 与 WS 握手头保持同源: Console 的会话路由/缓存分片读取
		// x-opencode-session, 同时 x-opencode-session-id / x-session-affinity
		// 用于原生会话关联与子会话亲和 (opencode model-request.ts 同形)。
		req.Header.Set(OpencodeSessionHeader, sessionID)
		req.Header.Set("x-opencode-session-id", sessionID)
		req.Header.Set("x-session-affinity", sessionID)
	}
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	setTraceHeaders(req, ctx)
	return req, nil
}

// ── Client 集成 ─────────────────────────────────────────────────────────────

// streamResponsesHTTP 是 Client 侧的 HTTP 回退入口: 复用本实例的 http.Client,
// 会话键与 WS 分支同源 (ExtraHeaders 里的 x-opencode-session 优先)。
func (c *Client) streamResponsesHTTP(
	ctx context.Context,
	req types.APIRequest,
	emit func(types.StreamDelta) error,
) error {
	_, err := c.streamResponsesHTTPDetailed(ctx, req, emit)
	return err
}

func (c *Client) streamResponsesHTTPDetailed(
	ctx context.Context,
	req types.APIRequest,
	emit func(types.StreamDelta) error,
) (responsesHTTPInfo, error) {
	sessionID := c.WSSessionID
	if sessionID == "" {
		sessionID = extraHeaderValue(c.ExtraHeaders, OpencodeSessionHeader)
	}
	return streamResponsesHTTPDetailed(ctx, c.streamingHTTPClient(), c.BaseURL, c.APIKey, sessionID, req, emit, c.ThinkingPolicy)
}

// collectResponsesHTTP 是 Client 侧的非流式 HTTP 回退入口。
func (c *Client) collectResponsesHTTP(ctx context.Context, req types.APIRequest) (*types.APIResponse, error) {
	out, _, err := c.collectResponsesHTTPDetailed(ctx, req)
	return out, err
}

func (c *Client) collectResponsesHTTPDetailed(
	ctx context.Context,
	req types.APIRequest,
) (*types.APIResponse, responsesHTTPInfo, error) {
	sessionID := c.WSSessionID
	if sessionID == "" {
		sessionID = extraHeaderValue(c.ExtraHeaders, OpencodeSessionHeader)
	}
	return collectResponsesHTTPDetailed(ctx, c.Client, c.BaseURL, c.APIKey, sessionID, req, c.ThinkingPolicy)
}

// responsesWSObservationFromTurn 把一轮 WS 传输结果折算成记录侧观测。
func responsesWSObservationFromTurn(res ResponsesWSTurnResult, used, fallback bool, reason string) *ResponsesWSObservation {
	return &ResponsesWSObservation{
		UsedWS:             used,
		FallbackHTTP:       fallback,
		FallbackReason:     truncateErr(reason, 240),
		Delta:              res.Delta,
		Ephemeral:          res.Ephemeral,
		Attempts:           res.Attempts,
		SentItems:          res.SentItems,
		TotalItems:         res.TotalItems,
		DeltaItems:         res.DeltaItems,
		SessionID:          res.SessionID,
		ResponseID:         res.ResponseID,
		UpstreamStatus:     res.Status,
		FullReason:         res.FullReason,
		DeltaBlock:         truncateErr(res.DeltaBlock, 160),
		DeltaFirstDiff:     truncateErr(res.DeltaFirstDiff, 200),
		FailureClass:       res.FailureClass,
		BusyWaitMs:         res.BusyWaitMs,
		BusyFallback:       res.BusyFallback,
		StickyHTTP:         res.StickyHTTP,
		CompactionReset:    res.CompactionReset,
		MergedItems:        res.MergedItems,
		MergedReasoning:    res.MergedReasoning,
		InputReasoning:     res.InputReasoning,
		ChainKey:           res.ChainKey,
		HTTPAttempts:       res.HTTPAttempts,
		HTTPStatus:         res.HTTPStatus,
		HTTPResponseID:     res.HTTPResponseID,
		HTTPUpstreamStatus: res.HTTPUpstreamStatus,
	}
}

// streamResponsesWS 是 Client.StreamMessage 的 WebSocket 分支。
//
// 与 SSE 路径共用前置逻辑 (熔断/准入/缓存计划) 和同一套流后处理口径:
// 退化守卫逐个 delta 喂入、usage 双边记账、TTFT 从请求发出算起。
// 失败时把错误交给 errCh, 由 StreamMessage 的 defer 统一落指标。
func (c *Client) streamResponsesWS(
	ctx context.Context,
	req types.APIRequest,
	eventCh chan<- types.StreamDelta,
	errCh chan<- error,
	guard *degeneration.Detector,
	streamRec *LLMCallRecord,
	streamErrMsg *string,
	streamRetries *int,
	thinkTrackers ...*thinkingpolicy.Tracker,
) {
	sentAt := time.Now()
	ttftSet := false

	emit := func(d types.StreamDelta) error {
		if len(thinkTrackers) > 0 && thinkTrackers[0] != nil {
			thinkTrackers[0].ObserveDelta(d, time.Now())
		}
		if text := streamDeltaText(d); text != "" && guard.Feed(text) {
			return &DegenerateOutputError{Reason: guard.Reason(), Runes: guard.TriggeredAtRunes()}
		}
		// usage 口径与 SSE 路径完全一致 (message_start 常是全零骨架, 真实用量在末帧)。
		if d.Message != nil && d.Message.Usage != nil {
			u := d.Message.Usage
			if u.InputTokens > 0 {
				streamRec.InputTokens = u.InputTokens
			}
			if u.OutputTokens > 0 {
				streamRec.OutputTokens = u.OutputTokens
			}
			if u.CacheReadInputTokens > 0 {
				streamRec.CacheReadTokens = u.CacheReadInputTokens
			}
			if u.CacheCreationInputTokens > 0 {
				streamRec.CacheCreationTokens = u.CacheCreationInputTokens
			}
		}
		if d.Usage != nil {
			if d.Usage.OutputTokens > 0 {
				streamRec.OutputTokens = d.Usage.OutputTokens
			}
			if d.Usage.InputTokens > 0 {
				streamRec.InputTokens = d.Usage.InputTokens
			}
			if d.Usage.CacheReadInputTokens > 0 {
				streamRec.CacheReadTokens = d.Usage.CacheReadInputTokens
			}
			if d.Usage.CacheCreationInputTokens > 0 {
				streamRec.CacheCreationTokens = d.Usage.CacheCreationInputTokens
			}
		}
		if d.Delta != nil && d.Delta.StopReason != "" {
			streamRec.StopReason = d.Delta.StopReason
		}
		if !ttftSet && deltasCarryContent([]types.StreamDelta{d}) {
			streamRec.TTFTMs = float64(time.Since(sentAt).Milliseconds())
			ttftSet = true
		}
		select {
		case eventCh <- d:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	sessionID := c.WSSessionID
	if sessionID == "" {
		sessionID = extraHeaderValue(c.ExtraHeaders, OpencodeSessionHeader)
	}

	res, err := StreamResponsesWS(ctx, c.WSPool, ResponsesWSConfig{
		BaseURL:   c.BaseURL,
		APIKey:    c.APIKey,
		Proxy:     c.Proxy,
		SessionID: sessionID,
	}, req, emit, c.ThinkingPolicy)

	fallbackHTTP := false
	fallbackReason := ""
	usedWS := err == nil
	var fallbackDegen *DegenerateOutputError

	// WS 在**产出任何可见内容之前**失败 → 回退到同端点的 HTTP /responses 重发
	// 全量。这是 P1 的第二道边界 (第一道是池内的"增量失败→全量重试"):
	// 握手被拒、Console 单方面关连接、WS 协议错等都会走到这里。
	//
	// 之所以复用同一份 emit: 未提交内容时它什么也没写出 (runTurn 会缓冲到首个
	// 正文 delta 才 flush), 因此重发不会让客户端看到重复片段。
	// emit 自身产生的本地错误 (如退化守卫) 不是传输失败, 重发同一输入只会
	// 再次命中同一缺陷, 不能回退 HTTP。
	if err != nil && !res.Committed && ctx.Err() == nil && !errors.As(err, &fallbackDegen) && !IsPromptTooLongError(err) {
		fallbackHTTP = true
		fallbackReason = err.Error()
		// HTTP 回退首字从本次尝试算起, 不包含失败 WS 握手的耗时。
		sentAt = time.Now()
		info, ferr := c.streamResponsesHTTPDetailed(ctx, req, emit)
		if ferr == nil {
			err = nil
			usedWS = false
		} else {
			usedWS = false
			err = fmt.Errorf("%w (HTTP 回退亦失败: %v)", err, ferr)
		}
		res.HTTPAttempts = 1
		res.HTTPStatus = info.Status
		res.HTTPResponseID = info.ResponseID
		res.HTTPUpstreamStatus = info.UpstreamStatus
	}

	if err == nil && fallbackHTTP {
		streamRec.Transport = ProtocolOpenAIResponses
	} else if err == nil {
		streamRec.Transport = ProtocolOpenAIResponsesWS
	} else if fallbackHTTP {
		streamRec.Transport = ProtocolOpenAIResponses
	} else {
		streamRec.Transport = ProtocolOpenAIResponsesWS
	}
	streamRec.ResponsesWS = responsesWSObservationFromTurn(res, usedWS, fallbackHTTP, fallbackReason)

	if retries := res.Attempts - 1 + res.HTTPAttempts; retries > 0 {
		*streamRetries += retries
		c.TotalRetries.Add(int64(retries))
	}
	if err == nil {
		return
	}
	if ctx.Err() != nil {
		// 调用方主动取消: 与 SSE 路径一致, 不记为上游故障。
		return
	}
	*streamErrMsg = err.Error()
	streamRec.ErrorKind = classifyErrorKind(0, err.Error())
	var degen *DegenerateOutputError
	if errors.As(err, &degen) {
		streamRec.ErrorKind = "degenerate_output"
	}
	errCh <- err
}

// CollectResponsesWS 是 StreamResponsesWS 的非流式封装: 把事件流装配回
// 一个完整的 APIResponse, 供 SendMessage / 网关的非流式请求使用。
//
// 第二个返回值是本轮的传输层观测 (模式/发送量/尝试次数/会话键)。失败时它也
// 有值 —— 调用方据此区分"一次没连上"与"增量回退全量后仍失败", 以及判断
// Committed 决定能否回退 HTTP。
func CollectResponsesWS(
	ctx context.Context,
	pool *ResponsesWSPool,
	cfg ResponsesWSConfig,
	req types.APIRequest,
	policy ...*thinkingpolicy.Config,
) (*types.APIResponse, ResponsesWSTurnResult, error) {
	resp := &types.APIResponse{
		Type: "message", Role: "assistant", Model: req.Model,
		Content: []types.ContentBlock{}, Usage: &types.Usage{},
	}
	var blocks []*types.ContentBlock
	var partial []*strings.Builder

	res, err := StreamResponsesWS(ctx, pool, cfg, req, func(d types.StreamDelta) error {
		switch d.Type {
		case "message_start":
			if d.Message != nil {
				if d.Message.ID != "" {
					resp.ID = d.Message.ID
				}
				if d.Message.Model != "" {
					resp.Model = d.Message.Model
				}
				mergeUsage(resp.Usage, d.Message.Usage)
			}
		case "content_block_start":
			for len(blocks) <= d.Index {
				blocks = append(blocks, nil)
				partial = append(partial, nil)
			}
			if d.ContentBlock == nil {
				return nil
			}
			b := *d.ContentBlock
			blocks[d.Index] = &b
			if b.Type == types.ContentBlockToolUse {
				partial[d.Index] = &strings.Builder{}
			}
		case "content_block_delta":
			if d.Index < 0 || d.Index >= len(blocks) || blocks[d.Index] == nil || d.Delta == nil {
				return nil
			}
			b := blocks[d.Index]
			b.Text += d.Delta.Text
			b.Thinking += d.Delta.Thinking
			if partial[d.Index] != nil {
				partial[d.Index].WriteString(d.Delta.PartialJSON)
			}
			if d.Delta.StopReason != "" {
				resp.StopReason = d.Delta.StopReason
			}
		case "message_delta":
			mergeUsage(resp.Usage, d.Usage)
			if d.Delta != nil && d.Delta.StopReason != "" {
				resp.StopReason = d.Delta.StopReason
			}
		}
		return nil
	})
	if err != nil {
		return nil, res, err
	}
	if res.ResponseID != "" {
		resp.ID = res.ResponseID
	}
	for i, b := range blocks {
		if b == nil {
			continue
		}
		if b.Type == types.ContentBlockToolUse && partial[i] != nil && partial[i].Len() > 0 {
			b.Input = json.RawMessage(normalizeJSONArgs(partial[i].String()))
		}
		resp.Content = append(resp.Content, *b)
	}
	if resp.StopReason == "" {
		resp.StopReason = "end_turn"
	}
	return resp, res, nil
}

func mergeUsage(dst *types.Usage, src *types.Usage) {
	if dst == nil || src == nil {
		return
	}
	if src.InputTokens > 0 {
		dst.InputTokens = src.InputTokens
	}
	if src.OutputTokens > 0 {
		dst.OutputTokens = src.OutputTokens
	}
	if src.CacheReadInputTokens > 0 {
		dst.CacheReadInputTokens = src.CacheReadInputTokens
	}
	if src.CacheCreationInputTokens > 0 {
		dst.CacheCreationInputTokens = src.CacheCreationInputTokens
	}
	if src.ThinkingTokens > 0 {
		dst.ThinkingTokens = src.ThinkingTokens
	}
}

// sendResponsesWSDirect 是 Client 非流式路径的 WebSocket 分支。
//
// 记录口径与 HTTP 非流式路径一致: 成功后按最终 usage 落一条 success (有回退
// 则 retry_success), 失败按错误类型落 error; 退化检测在整段装配完成后做。
func (c *Client) sendResponsesWSDirect(
	ctx context.Context,
	req types.APIRequest,
	guard *degeneration.Detector,
	guardWaitSec float64,
	emit func(LLMCallRecord),
	debugErr *string,
) (*types.APIResponse, error) {
	startTS := time.Now()
	sessionID := c.WSSessionID
	if sessionID == "" {
		sessionID = extraHeaderValue(c.ExtraHeaders, OpencodeSessionHeader)
	}
	result, turn, err := CollectResponsesWS(ctx, c.WSPool, ResponsesWSConfig{
		BaseURL:   c.BaseURL,
		APIKey:    c.APIKey,
		Proxy:     c.Proxy,
		SessionID: sessionID,
	}, req, c.ThinkingPolicy)
	// WS 未产出任何内容前失败 → HTTP /responses 回退重发全量 (语义见
	// streamResponsesWS 的同名分支)。非流式没有"已交付内容"的概念, 但仍用
	// Committed 统一边界: 它只在一轮真正跑完时才为真, 失败轮恒为 false。
	fallbackRetries := 0
	fallbackHTTP := false
	fallbackReason := ""
	usedWS := err == nil
	var fallbackDegen *DegenerateOutputError
	if err != nil && !turn.Committed && ctx.Err() == nil && !errors.As(err, &fallbackDegen) && !IsPromptTooLongError(err) {
		fallbackHTTP = true
		fallbackReason = err.Error()
		fb, info, ferr := c.collectResponsesHTTPDetailed(ctx, req)
		if ferr == nil {
			result, err = fb, nil
			fallbackRetries = 1
			usedWS = false
		} else {
			usedWS = false
			err = fmt.Errorf("%w (HTTP 回退亦失败: %v)", err, ferr)
		}
		turn.HTTPAttempts = 1
		turn.HTTPStatus = info.Status
		turn.HTTPResponseID = info.ResponseID
		turn.HTTPUpstreamStatus = info.UpstreamStatus
	}
	transport := ProtocolOpenAIResponsesWS
	if fallbackHTTP {
		transport = ProtocolOpenAIResponses
	}
	obs := responsesWSObservationFromTurn(turn, usedWS, fallbackHTTP, fallbackReason)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		rec := LLMCallRecord{
			Status:       "error",
			Request:      "messages",
			DurationSec:  time.Since(startTS).Seconds(),
			Transport:    transport,
			ResponsesWS:  obs,
			Retries:      fallbackRetries,
			ErrorKind:    classifyErrorKind(0, err.Error()),
			ErrorMessage: truncateErr(err.Error(), 256),
			GuardWaitSec: guardWaitSec,
		}
		*debugErr = rec.ErrorMessage
		emit(rec)
		return nil, err
	}
	if text := responseText(result); text != "" && guard.Feed(text) {
		degenErr := &DegenerateOutputError{Reason: guard.Reason(), Runes: guard.TriggeredAtRunes()}
		rec := LLMCallRecord{
			Status: "error", Request: "messages",
			DurationSec: time.Since(startTS).Seconds(), HTTPStatus: 200,
			Transport: transport, ResponsesWS: obs,
			Retries:    fallbackRetries,
			StopReason: result.StopReason, ErrorKind: "degenerate_output",
			ErrorMessage: truncateErr(degenErr.Error(), 256), GuardWaitSec: guardWaitSec,
		}
		if result.Model != "" {
			rec.Model = result.Model
		}
		if result.Usage != nil {
			rec.InputTokens = result.Usage.InputTokens
			rec.OutputTokens = result.Usage.OutputTokens
			rec.CacheReadTokens = result.Usage.CacheReadInputTokens
			rec.CacheCreationTokens = result.Usage.CacheCreationInputTokens
			rec.TotalTokens = rec.InputTokens + rec.OutputTokens + rec.CacheReadTokens + rec.CacheCreationTokens
		}
		fillThinkingObservation(&rec, thinkingpolicy.FromResponse(result))
		*debugErr = rec.ErrorMessage
		emit(rec)
		return nil, degenErr
	}
	rec := LLMCallRecord{
		Status: "success", Request: "messages",
		DurationSec: time.Since(startTS).Seconds(), HTTPStatus: 200,
		Transport: transport, ResponsesWS: obs,
		Retries:    fallbackRetries,
		StopReason: result.StopReason, GuardWaitSec: guardWaitSec,
	}
	if fallbackRetries > 0 {
		rec.Status = "retry_success"
	}
	if result.Model != "" {
		rec.Model = result.Model
	}
	if result.Usage != nil {
		rec.InputTokens = result.Usage.InputTokens
		rec.OutputTokens = result.Usage.OutputTokens
		rec.CacheReadTokens = result.Usage.CacheReadInputTokens
		rec.CacheCreationTokens = result.Usage.CacheCreationInputTokens
		rec.TotalTokens = rec.InputTokens + rec.OutputTokens + rec.CacheReadTokens + rec.CacheCreationTokens
	}
	fillThinkingObservation(&rec, thinkingpolicy.FromResponse(result))
	emit(rec)
	return result, nil
}
