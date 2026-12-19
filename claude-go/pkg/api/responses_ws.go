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
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/anthropic/claude-go/pkg/degeneration"
	"github.com/anthropic/claude-go/pkg/textutil"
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
	// 与探针一致取 150s: 隐藏推理模型可能长时间不吐正文, 但会持续发 ping。
	responsesWSTurnTimeout = 150 * time.Second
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
	// lastUsed/broken/connectedAt 由池锁下的 sweep/lookup 读取, 同时由持会话锁
	// 的一轮写入, 两把锁并不互相覆盖 —— 用原子量避免数据竞争。
	lastUsed    atomic.Int64 // UnixNano
	connectedAt atomic.Int64 // UnixNano; 当前 conn 的建连时间 (用于最长复用轮换)
	broken      atomic.Bool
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
		sessions:    map[string]*responsesWSSession{},
		maxIdle:     responsesWSIdleTTL,
		rotateAfter: responsesWSRotateAfter,
		maxSess:     responsesWSMaxSessions,
		dialer:      &d,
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
) (ResponsesWSTurnResult, error) {
	if pool == nil {
		pool = DefaultResponsesWSPool()
	}
	if emit == nil {
		emit = func(types.StreamDelta) error { return nil }
	}
	rreq, err := anthropicToResponses(req, false)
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
		fullInput:            rreq.Input,
	}
	res, err := pool.streamTurn(ctx, cfg, spec, emit)
	res.SessionID = cfg.SessionID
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
	fullInput            []responsesInputItem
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
	}
}

// poolKey 把 (端点, 模型, 凭据指纹, 会话) 折成一个池键。
//
// 模型必须进键: response id 与上下文都归属具体模型, 换模型复用同一个 id
// 只会得到拒绝或错误的历史。凭据进键是为了密钥轮换后不复用旧连接 ——
// 旧连接在新密钥下不代表同一个租户。
func poolKey(cfg ResponsesWSConfig, model string) string {
	keySum := sha256.Sum256([]byte(cfg.APIKey))
	raw := strings.Join([]string{
		strings.TrimRight(cfg.BaseURL, "/"),
		model,
		hex.EncodeToString(keySum[:8]),
		cfg.Proxy,
		cfg.SessionID,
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

	if sess := p.lookup(key); sess != nil {
		if sess.mu.TryLock() {
			res, err := p.turnWithSession(ctx, sess, cfg, spec, emit)
			if err != nil {
				// 失败轮之后连接上可能还有残余事件, 本地对上下文/response id 的
				// 认知也已不可信 —— 整条会话丢弃, 下一轮重新建连。
				p.discard(key, sess)
			} else if !p.stillPooled(key, sess) {
				// 本轮进行期间被 sweep/lookup 摘了表 (当时 TryLock 失败, 没关
				// 连接)。成功的一轮不会再回到池里, 这里补上关闭 —— 否则一条
				// 仍打开的出站连接失去所有引用, 只能等 finalizer 回收。
				p.closeSession(sess)
				sess.broken.Store(true)
			}
			sess.mu.Unlock()
			return res, err
		}
		// 同一会话正在跑另一轮: 不排队 (排队会把并发请求串成队头阻塞),
		// 改用一条临时连接发全量 —— 正确, 只是这一轮不省上传。
	}

	if ctx.Err() != nil {
		return ResponsesWSTurnResult{}, ctx.Err()
	}
	return p.ephemeralTurn(ctx, cfg, spec, emit)
}

// turnWithSession 在已有会话上跑一轮, 失败时按"是否已产出内容"决定能否全量重试。
func (p *ResponsesWSPool) turnWithSession(
	ctx context.Context,
	sess *responsesWSSession,
	cfg ResponsesWSConfig,
	spec *responsesWSTurnSpec,
	emit func(types.StreamDelta) error,
) (ResponsesWSTurnResult, error) {
	var deltaItems []responsesInputItem
	wantDelta := false
	if sess.respID != "" {
		deltaItems, wantDelta = responsesDeltaItems(sess.ctxItems, spec.fullInput)
	}

	res, committed, err := p.runTurn(ctx, sess, cfg, spec, wantDelta, deltaItems, emit)
	res.Committed = committed
	if err == nil {
		return res, nil
	}
	if committed || ctx.Err() != nil {
		// 已经吐出内容: 不能重试, 否则调用方会看到重复片段。
		if isWSConnError(err) {
			sess.broken.Store(true)
		}
		return res, err
	}

	// 未产出任何内容 → 重新建连后用全量重试一次 (覆盖 previous_response_not_found、
	// 上下文失配、增量帧被拒等所有"会话状态不可信"的情形)。
	//
	// 必须换连接而不是原地重试: 失败的那一轮可能还有残余事件在管道里, 原地重试
	// 会把上一轮的尾巴读成这一轮的开头。重建的代价只是一次握手, 只发生在失败路径。
	if rerr := p.reconnect(ctx, sess, cfg); rerr != nil {
		sess.broken.Store(true)
		return res, err
	}
	res2, committed2, err2 := p.runTurn(ctx, sess, cfg, spec, false, nil, emit)
	res2.Committed = committed2
	res2.Attempts += res.Attempts
	if err2 != nil {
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
	cfg ResponsesWSConfig,
	spec *responsesWSTurnSpec,
	emit func(types.StreamDelta) error,
) (ResponsesWSTurnResult, error) {
	conn, err := p.dial(ctx, cfg)
	if err != nil {
		// 带上 TotalItems: 握手就失败时 WSAttempts=0 且省略, 靠 items_total
		// 才能和"发过帧但没拿到结果"区分开 (见 llmgw 的 access 记录)。
		return ResponsesWSTurnResult{TotalItems: len(spec.fullInput)}, err
	}
	sess := &responsesWSSession{conn: conn}
	sess.touch()
	sess.markConnected()

	res, committed, err := p.runTurn(ctx, sess, cfg, spec, false, nil, emit)
	res.Ephemeral = true
	res.Committed = committed
	if err != nil {
		p.closeSession(sess)
		return res, err
	}

	key := poolKey(cfg, spec.model)
	p.mu.Lock()
	old := p.sessions[key]
	if old == nil {
		p.sessions[key] = sess
	}
	p.mu.Unlock()
	if old != nil {
		// 同键会话正忙 (或刚被并发请求建立): 这条新连接无法入池, 关闭。
		p.closeSession(sess)
	}
	return res, nil
}

func (p *ResponsesWSPool) lookup(key string) *responsesWSSession {
	p.mu.Lock()
	sess := p.sessions[key]
	if sess == nil {
		p.mu.Unlock()
		return nil
	}
	now := time.Now()
	if sess.broken.Load() || sess.idleFor(now) > p.maxIdle || (p.rotateAfter > 0 && sess.age(now) > p.rotateAfter) {
		delete(p.sessions, key)
		p.mu.Unlock()
		// 先摘表再解锁, 然后用 TryLock 关连接: 正在跑的会话不抢锁
		// (锁序 p.mu→sess.mu 与 streamTurn 的 sess.mu→p.mu 相反, 会死锁)。
		if sess.mu.TryLock() {
			p.closeSession(sess)
			sess.mu.Unlock()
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
	for k, sess := range p.sessions {
		if sess.broken.Load() || sess.idleFor(now) > p.maxIdle || (p.rotateAfter > 0 && sess.age(now) > p.rotateAfter) {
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
			p.closeSession(sess)
			sess.mu.Unlock()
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

// discard 把会话从池中摘除并关闭。
func (p *ResponsesWSPool) discard(key string, sess *responsesWSSession) {
	p.mu.Lock()
	if p.sessions[key] == sess {
		delete(p.sessions, key)
	}
	p.mu.Unlock()
	p.closeSession(sess)
	sess.broken.Store(true)
}

func (p *ResponsesWSPool) closeSession(sess *responsesWSSession) {
	if sess == nil || sess.conn == nil {
		return
	}
	_ = sess.conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
		time.Now().Add(2*time.Second))
	_ = sess.conn.Close()
	sess.conn = nil
}

// reconnect 在会话上换一条新连接 (旧连接已不可用, 上下文随之丢失)。
func (p *ResponsesWSPool) reconnect(ctx context.Context, sess *responsesWSSession, cfg ResponsesWSConfig) error {
	p.closeSession(sess)
	conn, err := p.dial(ctx, cfg)
	if err != nil {
		return err
	}
	sess.conn = conn
	sess.ctxItems = nil
	sess.respID = ""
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
	emit func(types.StreamDelta) error,
) (ResponsesWSTurnResult, bool, error) {
	res := ResponsesWSTurnResult{
		Delta:      deltaMode,
		TotalItems: len(spec.fullInput),
		Attempts:   1,
	}
	if sess.conn == nil {
		if err := p.reconnect(ctx, sess, cfg); err != nil {
			return res, false, err
		}
	}
	if ctx.Err() != nil {
		return res, false, ctx.Err()
	}

	items := spec.fullInput
	respID := ""
	if deltaMode {
		respID = sess.respID
		items = deltaItems
	} else {
		// 全量: 先清空本地上下文认知, 成功后再以本轮 input 重建。
		sess.ctxItems = nil
		sess.respID = ""
	}
	res.SentItems = len(items)
	res.DeltaItems = res.TotalItems - res.SentItems

	frame := responsesWSFrame{
		Type:             "response.create",
		responsesRequest: spec.request(respID, items),
	}
	payload, err := json.Marshal(frame)
	if err != nil {
		return res, false, fmt.Errorf("序列化 Responses WS 帧失败: %w", err)
	}

	// 读写都不观察 ctx: ReadMessage 会一直阻塞到 responsesWSTurnTimeout (150s)。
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

	// 成功: 把本轮实际发送的 input 与模型产出的 item 记进上下文。
	sess.ctxItems = append(cloneInputItems(sess.ctxItems), items...)
	sess.ctxItems = append(sess.ctxItems, res.Assistant...)
	sess.respID = res.ResponseID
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
	defer close(handshakeDone)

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
			case <-ctx.Done():
				select {
				case <-handshakeDone:
				default:
					_ = nc.Close()
				}
			}
		}()
		return nc, nil
	}

	conn, resp, err := d.DialContext(ctx, endpoint, h)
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
	remaining := make(map[string]int, len(prefix))
	oldCount := 0
	for _, it := range prefix {
		if isReasoningInputItem(it) {
			continue
		}
		remaining[comparableResponsesItem(it.Raw)]++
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
		key := comparableResponsesItem(it.Raw)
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
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "raw:" + string(raw)
	}
	return canonicalJSON(normalizeComparableItem(v))
}

func normalizeComparableItem(v interface{}) interface{} {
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
	if emit == nil {
		emit = func(types.StreamDelta) error { return nil }
	}
	rreq, err := anthropicToResponses(req, true)
	if err != nil {
		return err
	}
	rreq.PromptCacheKey = responsesPromptCacheKey(sessionID, req)
	body, err := json.Marshal(rreq)
	if err != nil {
		return fmt.Errorf("序列化 Responses 请求失败: %w", err)
	}
	httpReq, err := newResponsesHTTPRequest(ctx, http.MethodPost,
		responsesHTTPEndpoint(baseURL), apiKey, sessionID, body, true)
	if err != nil {
		return err
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(httpReq)
	if err != nil {
		return fmt.Errorf("HTTP Responses 请求失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return fmt.Errorf("HTTP Responses 返回 %d: %s", resp.StatusCode,
			strings.TrimSpace(string(msg)))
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
			var rse *ResponsesStreamError
			if errors.As(terr, &rse) {
				return rse
			}
			continue
		}
		for _, d := range deltas {
			if err := emit(d); err != nil {
				return err
			}
		}
		if tr.finished {
			return nil
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("读取 HTTP Responses 流失败: %w", err)
	}
	if !tr.finished {
		return fmt.Errorf("HTTP Responses 事件流未正常收尾 (无 response.completed)")
	}
	return nil
}

// CollectResponsesHTTP 是 StreamResponsesHTTP 的非流式版本: 一次 POST 拿完整
// Responses 对象, 再解析成 Anthropic 响应。回退判定与流式一致。
func CollectResponsesHTTP(
	ctx context.Context,
	hc *http.Client,
	baseURL, apiKey, sessionID string,
	req types.APIRequest,
) (*types.APIResponse, error) {
	rreq, err := anthropicToResponses(req, false)
	if err != nil {
		return nil, err
	}
	rreq.PromptCacheKey = responsesPromptCacheKey(sessionID, req)
	body, err := json.Marshal(rreq)
	if err != nil {
		return nil, fmt.Errorf("序列化 Responses 请求失败: %w", err)
	}
	httpReq, err := newResponsesHTTPRequest(ctx, http.MethodPost,
		responsesHTTPEndpoint(baseURL), apiKey, sessionID, body, false)
	if err != nil {
		return nil, err
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("HTTP Responses 请求失败: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("读取 HTTP Responses 响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP Responses 返回 %d: %s", resp.StatusCode,
			strings.TrimSpace(textutil.TruncateBytes(string(raw), 512, "…")))
	}
	out, perr := parseOpenAIResponsesResponse(rreq.Model, raw)
	if perr != nil {
		return nil, perr
	}
	return &out, nil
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
	sessionID := c.WSSessionID
	if sessionID == "" {
		sessionID = extraHeaderValue(c.ExtraHeaders, OpencodeSessionHeader)
	}
	return StreamResponsesHTTP(ctx, c.streamingHTTPClient(), c.BaseURL, c.APIKey, sessionID, req, emit)
}

// collectResponsesHTTP 是 Client 侧的非流式 HTTP 回退入口。
func (c *Client) collectResponsesHTTP(ctx context.Context, req types.APIRequest) (*types.APIResponse, error) {
	sessionID := c.WSSessionID
	if sessionID == "" {
		sessionID = extraHeaderValue(c.ExtraHeaders, OpencodeSessionHeader)
	}
	return CollectResponsesHTTP(ctx, c.Client, c.BaseURL, c.APIKey, sessionID, req)
}

// responsesWSObservationFromTurn 把一轮 WS 传输结果折算成记录侧观测。
func responsesWSObservationFromTurn(res ResponsesWSTurnResult, used, fallback bool, reason string) *ResponsesWSObservation {
	return &ResponsesWSObservation{
		UsedWS:         used,
		FallbackHTTP:   fallback,
		FallbackReason: truncateErr(reason, 240),
		Delta:          res.Delta,
		Ephemeral:      res.Ephemeral,
		Attempts:       res.Attempts,
		SentItems:      res.SentItems,
		TotalItems:     res.TotalItems,
		DeltaItems:     res.DeltaItems,
		SessionID:      res.SessionID,
		ResponseID:     res.ResponseID,
		UpstreamStatus: res.Status,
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
) {
	sentAt := time.Now()
	ttftSet := false

	emit := func(d types.StreamDelta) error {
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
	}, req, emit)

	fallbackHTTP := false
	fallbackReason := ""
	usedWS := err == nil

	// WS 在**产出任何可见内容之前**失败 → 回退到同端点的 HTTP /responses 重发
	// 全量。这是 P1 的第二道边界 (第一道是池内的"增量失败→全量重试"):
	// 握手被拒、Console 单方面关连接、WS 协议错等都会走到这里。
	//
	// 之所以复用同一份 emit: 未提交内容时它什么也没写出 (runTurn 会缓冲到首个
	// 正文 delta 才 flush), 因此重发不会让客户端看到重复片段。
	if err != nil && !res.Committed && ctx.Err() == nil {
		fallbackHTTP = true
		fallbackReason = err.Error()
		if ferr := c.streamResponsesHTTP(ctx, req, emit); ferr == nil {
			err = nil
			usedWS = false
			// 实际发往上游的回合 = WS 那些次 + 本次 HTTP 回退。
			res.Attempts++
		} else {
			usedWS = false
			err = fmt.Errorf("%w (HTTP 回退亦失败: %v)", err, ferr)
		}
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

	if res.Attempts > 1 {
		*streamRetries += res.Attempts - 1
		c.TotalRetries.Add(int64(res.Attempts - 1))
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
	}, req)
	// WS 未产出任何内容前失败 → HTTP /responses 回退重发全量 (语义见
	// streamResponsesWS 的同名分支)。非流式没有"已交付内容"的概念, 但仍用
	// Committed 统一边界: 它只在一轮真正跑完时才为真, 失败轮恒为 false。
	fallbackRetries := 0
	fallbackHTTP := false
	fallbackReason := ""
	usedWS := err == nil
	if err != nil && !turn.Committed && ctx.Err() == nil {
		fallbackHTTP = true
		fallbackReason = err.Error()
		fb, ferr := c.collectResponsesHTTP(ctx, req)
		if ferr == nil {
			result, err = fb, nil
			fallbackRetries = 1
			usedWS = false
		} else {
			usedWS = false
			err = fmt.Errorf("%w (HTTP 回退亦失败: %v)", err, ferr)
		}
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
	emit(rec)
	return result, nil
}
