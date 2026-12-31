// Package memclient 是 claude-go 侧访问 memd（agentdb serve --memd）的
// 检索/反馈/晋升 HTTP 客户端与 DTO。
//
// 契约（服务端并行实现，客户端不得擅改）：
//
//	POST /v1/mem/search   {"query_text","owner_id","scope"?,"include_scopes"?,
//	                       "kinds"?,"trust_min"?,"include_archived":false,"top_k"}
//	GET  /v1/mem/read     ?id=&max_chars=
//	POST /v1/mem/write    {write_id,lane,actor,owner_id,record{...},
//	                       confirmed_scope?,allow_unknown_scope?}
//	POST /v1/mem/cue      {prompt,cwd,owner_id,session_id,systems,repos,
//	                       injected_ids,max_items}
//	POST /v1/mem/feedback {id,signal,source?}
//	POST /v1/mem/injection {ids,source?}
//	GET  /v1/mem/entity   ?name=
//	POST /v1/mem/promote  {id?,target_scope?,write_id?,actor?,action?,
//	                       candidate_id?,note?}
//	POST /v1/mem/evaluate {candidate_id,actor,result,session_id,evidence?}
//	DELETE /v1/mem/record?id=&actor=&reason?   （删除单条记忆，幂等键一并清理）
//
// 设计边界（见 memory-experience-system-design.md §5/§10.3/§15.2）：
//
//   - 宿主只传原文，**绝不**在这里生成向量；向量只由 memd 服务端管理。
//   - 读路径短超时 fail-open（cue 150ms，read/search 2s），写路径 5s 且失败
//     返回错误供调用方排队补投。
//   - 晋升/复现是显式管理操作（30s，服务端可能同步 embedding），失败直接上报，
//     不存在本地回退；403 表示缺少目标 scope 的 scope_authority。
//   - CLAUDE_GO_MEMORY_BACKEND=auto 时，调用失败由调用方回退本地并在此记一次
//     告警（sync.Once，避免每轮刷日志）；memd 模式下读路径同样可回退。
package memclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/memauth"
)

// 默认超时。cue 必须足够短：它跑在会话首轮的 PhasePreRequest 上，超过 150ms
// 就该放弃而不是拖慢首 token。
const (
	DefaultCueTimeout       = 150 * time.Millisecond
	DefaultInjectionTimeout = 300 * time.Millisecond
	DefaultReadTimeout      = 2 * time.Second
	DefaultSearchTimeout    = 2 * time.Second
	DefaultWriteTimeout     = 5 * time.Second
	// 晋升/复现是显式管理操作，服务端可能同步做 embedding 与复现校验，
	// 不能用读路径的 2s；给 30s 但仍远小于 HTTP 默认无超时。
	DefaultPromoteTimeout = 30 * time.Second
	// 删除是显式管理操作，失败没有本地回退；10s 足够覆盖一次 store.Delete。
	DefaultDeleteTimeout = 10 * time.Second
)

// maxResponseBytes 是单次响应读取上限，防止异常服务端把内存打爆。
// 正文记忆单条上限 4K 字符，8~20 条索引远小于此值。
const maxResponseBytes = 4 << 20

// 环境变量名。
const (
	EnvMemdURL       = "MEMD_URL"
	EnvMemdOwnerID   = "MEMD_OWNER_ID"
	EnvMemoryBackend = "CLAUDE_GO_MEMORY_BACKEND"
)

// Backend 是 CLAUDE_GO_MEMORY_BACKEND 的取值。
type Backend string

const (
	BackendLocal Backend = "local" // 默认：完全走本地 TieredStore，不访问 memd
	BackendMemd  Backend = "memd"  // 主走 memd；读失败回退本地，写失败返回错误
	BackendAuto  Backend = "auto"  // 启动不阻塞；失败回退本地并记一次告警
)

// 错误哨兵。便于调用方用 errors.Is 判断而不必比对字符串。
var (
	ErrNotConfigured = errors.New("memclient: MEMD_URL 未配置")
	ErrInvalidArg    = errors.New("memclient: 参数非法")
)

// ---------------------------------------------------------------------------
// DTO
// ---------------------------------------------------------------------------

// ScopeRef 是记录作用域的一轴，如 {"kind":"system","id":"LogDB"}。
type ScopeRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// String 渲染为 "kind:id"（kind 为空时只给 id），用于提示词与日志。
func (s ScopeRef) String() string {
	if strings.TrimSpace(s.Kind) == "" {
		return s.ID
	}
	return s.Kind + ":" + s.ID
}

// IndexItem 是 search/cue 返回的索引行（不含正文）。
type IndexItem struct {
	ID            string     `json:"id"`
	Preview       string     `json:"preview"`
	Kind          string     `json:"kind"`
	Layer         string     `json:"layer"`
	Scope         []ScopeRef `json:"scope"`
	Trust         string     `json:"trust"`
	Stale         bool       `json:"stale"`
	CreatedAt     string     `json:"created_at"`
	Score         float64    `json:"score"`
	ScopeMismatch bool       `json:"scope_mismatch"`
}

// SearchRequest 对应 POST /v1/mem/search 的请求体。
//
// 注意 Scope 是**单个** ScopeRef（与 memd 服务端 DTO 对齐，§8.1 第一级召回），
// 需要追加其它域时用 IncludeScopes 数组（第二级全局通道）。
// owner_id 为空时不发送，由服务端按认证上下文处理。
type SearchRequest struct {
	QueryText       string     `json:"query_text"`
	OwnerID         string     `json:"owner_id,omitempty"`
	Scope           *ScopeRef  `json:"scope,omitempty"`
	IncludeScopes   []ScopeRef `json:"include_scopes,omitempty"`
	Kinds           []string   `json:"kinds,omitempty"`
	TrustMin        string     `json:"trust_min,omitempty"`
	IncludeArchived bool       `json:"include_archived"`
	TopK            int        `json:"top_k,omitempty"`
}

// SearchResponse 对应 POST /v1/mem/search 的响应体。
//
// Degraded 用 json.RawMessage 承接：契约只写了 "degraded"?，服务端可能给
// bool 也可能给 string（如 "embedding_unavailable"）。用 RawMessage 保证
// 任何一种形态都不会让整包解析失败、把成功响应误判成失败。
type SearchResponse struct {
	Items    []IndexItem     `json:"items"`
	Coverage string          `json:"coverage"`
	Degraded json.RawMessage `json:"degraded,omitempty"`
}

// ReadResponse 对应 GET /v1/mem/read 的响应体。
//
// Provenance/Anchors 保持原始 JSON：调用方（memory_read）原样回显给模型，
// 不必在客户端这里再定义一层可能与服务端漂移的结构。
type ReadResponse struct {
	ID              string          `json:"id"`
	Content         string          `json:"content"`
	Trust           string          `json:"trust"`
	Scope           []ScopeRef      `json:"scope"`
	Provenance      json.RawMessage `json:"provenance,omitempty"`
	Anchors         json.RawMessage `json:"anchors,omitempty"`
	Stale           bool            `json:"stale"`
	SupersededBy    string          `json:"superseded_by,omitempty"`
	EmbeddingStatus string          `json:"embedding_status,omitempty"`
}

// CueRef 是 cue 条件的 kind/value 对（path/symbol/semantic/...）。
type CueRef struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// WriteRecord 是一条待写入记忆的四轴内容。
type WriteRecord struct {
	Content         string          `json:"content"`
	Kind            string          `json:"kind,omitempty"`
	Layer           string          `json:"layer,omitempty"`
	Scope           []ScopeRef      `json:"scope,omitempty"`
	ScopeConfidence *float64        `json:"scope_confidence,omitempty"`
	Trust           string          `json:"trust,omitempty"`
	Provenance      json.RawMessage `json:"provenance,omitempty"`
	Anchors         json.RawMessage `json:"anchors,omitempty"`
	Cues            []CueRef        `json:"cues,omitempty"`
	AntiCues        []CueRef        `json:"anti_cues,omitempty"`
}

// WriteRequest 对应 POST /v1/mem/write 的请求体。
type WriteRequest struct {
	WriteID           string      `json:"write_id"`
	Lane              string      `json:"lane"`
	Actor             string      `json:"actor"`
	OwnerID           string      `json:"owner_id,omitempty"`
	Record            WriteRecord `json:"record"`
	ConfirmedScope    []ScopeRef  `json:"confirmed_scope,omitempty"`
	AllowUnknownScope bool        `json:"allow_unknown_scope,omitempty"`
	AutoSupersede     bool        `json:"auto_supersede,omitempty"`
}

// WriteResponse 对应写成功（2xx）的响应体。
type WriteConflictCandidate struct {
	ID         string  `json:"id"`
	Score      float64 `json:"score"`
	Preview    string  `json:"preview,omitempty"`
	AutoLinked bool    `json:"auto_linked,omitempty"`
}

type WriteResponse struct {
	ID                 string                   `json:"id"`
	Decision           string                   `json:"decision"`
	Trust              string                   `json:"trust"`
	EmbeddingStatus    string                   `json:"embedding_status"`
	Scope              []ScopeRef               `json:"scope"`
	ConflictCandidates []WriteConflictCandidate `json:"conflict_candidates,omitempty"`
}

// PromoteRequest 对应 POST /v1/mem/promote 的请求体。
//
// Action 决定字段语义（字段名与 agentDB 服务端 DTO 完全一致）：
//   - ""（缺省）：创建跨团队候选，需要 ID/TargetScope/WriteID/Actor；
//   - "status"：查询候选状态，需要 CandidateID；
//   - "approve"/"reject"：审批候选，需要 CandidateID/Actor；approve 还要求
//     调用者具备目标 scope 的 scope_authority，否则服务端返回 403。
type PromoteRequest struct {
	ID          string     `json:"id,omitempty"`
	TargetScope []ScopeRef `json:"target_scope,omitempty"`
	WriteID     string     `json:"write_id,omitempty"`
	Actor       string     `json:"actor,omitempty"`
	Action      string     `json:"action,omitempty"`
	CandidateID string     `json:"candidate_id,omitempty"`
	Note        string     `json:"note,omitempty"`
}

// EvaluateRequest 对应 POST /v1/mem/evaluate 的请求体。
//
// 独立复现要求：Result=pass 时必须是非发布者、在独立 session 中完成，
// 且 Evidence.scope 至少命中一个 target_scope；服务端负责校验。
type EvaluateRequest struct {
	CandidateID string `json:"candidate_id"`
	Actor       string `json:"actor"`
	Result      string `json:"result"`
	SessionID   string `json:"session_id"`
	Evidence    any    `json:"evidence,omitempty"`
}

// Reproduction 是一条已登记的复现记录（服务端返回）。
type Reproduction struct {
	Actor     string     `json:"actor"`
	SessionID string     `json:"session_id"`
	Scope     []ScopeRef `json:"scope"`
	Result    string     `json:"result"`
	Evidence  any        `json:"evidence,omitempty"`
	At        string     `json:"at"`
}

// PromoteResponse 是 promote/evaluate 的响应体。
//
// Status 取值遵循 §15.3 状态机：pending_evaluation|evaluating|published|
// rejected|revoked 等；Required 是发布所需的合格复现数（通常为 2）。
type PromoteResponse struct {
	CandidateID   string         `json:"candidate_id"`
	Status        string         `json:"status"`
	SourceID      string         `json:"source_id"`
	TargetScope   []ScopeRef     `json:"target_scope"`
	Reproductions []Reproduction `json:"reproductions"`
	DerivedID     string         `json:"derived_id,omitempty"`
	Required      int            `json:"required"`
	Reason        string         `json:"reason,omitempty"`
}

// CueRequest 对应 POST /v1/mem/cue 的请求体。
type CueRequest struct {
	Prompt      string   `json:"prompt"`
	Cwd         string   `json:"cwd"`
	OwnerID     string   `json:"owner_id,omitempty"`
	SessionID   string   `json:"session_id,omitempty"`
	Systems     []string `json:"systems,omitempty"`
	Repos       []string `json:"repos,omitempty"`
	InjectedIDs []string `json:"injected_ids,omitempty"`
	MaxItems    int      `json:"max_items,omitempty"`
}

// CueResponse 对应 POST /v1/mem/cue 的响应体。
type CueResponse struct {
	Items    []IndexItem `json:"items"`
	Coverage string      `json:"coverage"`
}

// InjectionRequest 对应 POST /v1/mem/injection 的请求体：宿主在确实把检索结果
// 拼进模型上下文后上报，只累计注入指标，不写记录。
type InjectionRequest struct {
	IDs    []string `json:"ids"`
	Source string   `json:"source,omitempty"`
}

// EntityResponse 对应 GET /v1/mem/entity 的响应体。
// 注册表里没有该系统时 Known=false（服务端也可能以 404/unknown 表达，见 EntityResolve）。
type EntityResponse struct {
	Systems []string `json:"systems"`
	Repos   []string `json:"repos"`
	Aliases []string `json:"aliases"`
	Known   bool     `json:"known"`
	Status  string   `json:"status,omitempty"`
}

// DeleteResponse 对应 DELETE /v1/mem/record 的响应体。
//
// WriteIDRemoved 为真表示服务端清掉了该记录的 write_id 幂等键，同一
// write_id 可以重新导入/重写；PendingRemoved 表示待嵌入队列条目已清理。
// PromoteCandidatesRetained 是仍引用该记录、作为审计保留的候选数量。
type DeleteResponse struct {
	Deleted                   bool   `json:"deleted"`
	ID                        string `json:"id"`
	WriteIDRemoved            bool   `json:"write_id_removed"`
	PendingRemoved            bool   `json:"pending_removed"`
	PromoteCandidatesRetained int    `json:"promote_candidates_retained"`
}

// ---------------------------------------------------------------------------
// 错误分类（全部可被 errors.As / errors.Is 判定，且用 %w 保留因果链）
// ---------------------------------------------------------------------------

// TimeoutError 表示请求在客户端超时（读路径短超时的正常结果，不应向上抛）。
type TimeoutError struct {
	Op      string
	Timeout time.Duration
	Err     error
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("memclient %s: 超时 (%s): %v", e.Op, e.Timeout, e.Err)
}
func (e *TimeoutError) Unwrap() error { return e.Err }

// ConnError 表示连接失败/网络不可达（memd 未启动、DNS、拒绝连接等）。
type ConnError struct {
	Op  string
	Err error
}

func (e *ConnError) Error() string { return fmt.Sprintf("memclient %s: 连接失败: %v", e.Op, e.Err) }
func (e *ConnError) Unwrap() error { return e.Err }

// HTTPError 表示非 2xx 的 HTTP 响应（403 已单独升级为 PermissionError）。
type HTTPError struct {
	Op         string
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("memclient %s: HTTP %d: %s", e.Op, e.StatusCode, e.Body)
}

// PermissionError 表示 403：调用方没有该 scope/写入权限（重试无意义）。
type PermissionError struct {
	*HTTPError
}

func (e *PermissionError) Error() string {
	return fmt.Sprintf("memclient %s: 权限拒绝 (HTTP 403): %s", e.Op, e.Body)
}
func (e *PermissionError) Unwrap() error { return e.HTTPError }

// ScopeConfirmationError 表示 422 scope_confirmation_required：
// 服务端拒绝落库并返回候选 scope，调用方必须先与用户确认再带 confirmed_scope 重写。
type ScopeConfirmationError struct {
	Candidates []ScopeRef
	Body       string
}

func (e *ScopeConfirmationError) Error() string {
	return fmt.Sprintf("memclient write: 需要确认作用域 (候选 %d 个): %s", len(e.Candidates), e.Body)
}

// ---------------------------------------------------------------------------
// Client
// ---------------------------------------------------------------------------

// Client 是 memd HTTP 客户端。
//
// 零值不可用（BaseURL 为空会返回 ErrNotConfigured）；用 NewFromEnv 或直接构造。
type Client struct {
	BaseURL string        // 如 http://127.0.0.1:8080
	Timeout time.Duration // 可选：覆盖 read/search/write 的默认超时；cue 仍上限 150ms
	OwnerID string        // 可选：MEMD_OWNER_ID

	// Backend 记录灰度来源，仅用于"失败告警一次"的语义。空值按 memd 处理。
	Backend Backend

	// Token 是可选的裸 bearer token；不会进入日志、错误或响应体。
	Token string

	// CredentialErr 保存显式 token-file 的配置错误。do 会在联网前返回它；
	// auto 调用方仍按普通 memd 读失败回退本地，宿主进程不在构造期退出。
	CredentialErr error

	warnOnce sync.Once
}

// BackendFromEnv 解析 CLAUDE_GO_MEMORY_BACKEND（local|memd|auto，缺省 local）。
func BackendFromEnv(getenv func(string) string) Backend {
	if getenv == nil {
		return BackendLocal
	}
	switch strings.ToLower(strings.TrimSpace(getenv(EnvMemoryBackend))) {
	case "memd":
		return BackendMemd
	case "auto":
		return BackendAuto
	default:
		// 未设置、拼错、或显式 local 都收敛到 local —— 与改造前的行为完全一致。
		return BackendLocal
	}
}

// NewFromEnv 按环境变量构造客户端。
//
// 返回 nil 的两种情况（调用方据此保持"与现在完全一致"的本地路径）：
//  1. CLAUDE_GO_MEMORY_BACKEND=local（缺省）；
//  2. 后端为 memd/auto 但 MEMD_URL 为空。
//
// 不在构造期做任何网络探测：auto 的"启动不阻塞"就是靠这一条。
func NewFromEnv(getenv func(string) string) *Client {
	if getenv == nil {
		return nil
	}
	backend := BackendFromEnv(getenv)
	if backend == BackendLocal {
		return nil
	}
	base := strings.TrimRight(strings.TrimSpace(getenv(EnvMemdURL)), "/")
	if base == "" {
		return nil
	}
	token, credentialErr := memauth.LoadFromEnv(getenv)
	return &Client{
		BaseURL:       base,
		OwnerID:       strings.TrimSpace(getenv(EnvMemdOwnerID)),
		Backend:       backend,
		Token:         token,
		CredentialErr: credentialErr,
	}
}

// IsAuto 报告是否为 auto 灰度。
func (c *Client) IsAuto() bool { return c != nil && c.Backend == BackendAuto }

// noteFailure 在 auto 模式下对**第一次**失败记一条告警。读路径每轮都会失败，
// 不收敛就会把日志刷爆；只记一次足以让人知道"memd 掉了、正在回退本地"。
func (c *Client) noteFailure(op string, err error) {
	if c == nil || c.Backend != BackendAuto {
		return
	}
	c.warnOnce.Do(func() {
		log.Printf("[memclient] memd 不可用 (op=%s)，已回退本地记忆：%v", op, err)
	})
}

func (c *Client) timeoutFor(op string) time.Duration {
	switch op {
	case "cue":
		if c.Timeout > 0 && c.Timeout < DefaultCueTimeout {
			return c.Timeout
		}
		return DefaultCueTimeout
	case "injection":
		if c.Timeout > 0 && c.Timeout < DefaultInjectionTimeout {
			return c.Timeout
		}
		return DefaultInjectionTimeout
	case "write":
		if c.Timeout > 0 {
			return c.Timeout
		}
		return DefaultWriteTimeout
	case "promote", "evaluate":
		// 显式管理操作：不参与读路径 150ms/2s 的 fail-open 语义。
		if c.Timeout > 0 {
			return c.Timeout
		}
		return DefaultPromoteTimeout
	case "read":
		if c.Timeout > 0 {
			return c.Timeout
		}
		return DefaultReadTimeout
	case "delete":
		if c.Timeout > 0 {
			return c.Timeout
		}
		return DefaultDeleteTimeout
	default: // search
		if c.Timeout > 0 {
			return c.Timeout
		}
		return DefaultSearchTimeout
	}
}

func (c *Client) do(ctx context.Context, op, method, path string, query url.Values, body, out any) error {
	if c == nil {
		return fmt.Errorf("memclient %s: client 为 nil: %w", op, ErrNotConfigured)
	}
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return fmt.Errorf("memclient %s: %w", op, ErrNotConfigured)
	}
	if c.CredentialErr != nil {
		return fmt.Errorf("memclient %s: %w", op, c.CredentialErr)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	u := base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}

	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("memclient %s: 编码请求失败: %w", op, err)
		}
		rdr = bytes.NewReader(b)
	}

	timeout := c.timeoutFor(op)
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, u, rdr)
	if err != nil {
		return fmt.Errorf("memclient %s: 构造请求失败: %w", op, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if token := strings.TrimSpace(c.Token); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if isTimeout(err) {
			return &TimeoutError{Op: op, Timeout: timeout, Err: err}
		}
		return &ConnError{Op: op, Err: err}
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("memclient %s: 读取响应失败: %w", op, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return classifyHTTPError(op, resp.StatusCode, data)
	}

	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("memclient %s: 解析响应失败: %w", op, err)
		}
	}
	return nil
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func classifyHTTPError(op string, status int, data []byte) error {
	snippet := truncateRunes(string(data), 2048)
	he := &HTTPError{Op: op, StatusCode: status, Body: snippet}
	if status == http.StatusUnprocessableEntity {
		var sc struct {
			Status     string     `json:"status"`
			Candidates []ScopeRef `json:"candidates"`
		}
		if json.Unmarshal(data, &sc) == nil && sc.Status == "scope_confirmation_required" {
			return &ScopeConfirmationError{Candidates: sc.Candidates, Body: snippet}
		}
	}
	if status == http.StatusForbidden {
		return &PermissionError{HTTPError: he}
	}
	return he
}

func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// ---------------------------------------------------------------------------
// API
// ---------------------------------------------------------------------------

// Search 调 memd 检索（只回索引）。失败由调用方决定是否回退本地。
func (c *Client) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if req.OwnerID == "" {
		req.OwnerID = c.OwnerID
	}
	if req.TopK <= 0 {
		req.TopK = 8
	}
	var out SearchResponse
	if err := c.do(ctx, "search", http.MethodPost, "/v1/mem/search", nil, req, &out); err != nil {
		c.noteFailure("search", err)
		return nil, err
	}
	return &out, nil
}

// Read 调 memd 读取单条正文。maxChars<=0 时交给服务端默认上限。
func (c *Client) Read(ctx context.Context, id string, maxChars int) (*ReadResponse, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("memclient read: id 为空: %w", ErrInvalidArg)
	}
	q := url.Values{}
	q.Set("id", id)
	if maxChars > 0 {
		q.Set("max_chars", strconv.Itoa(maxChars))
	}
	var out ReadResponse
	if err := c.do(ctx, "read", http.MethodGet, "/v1/mem/read", q, nil, &out); err != nil {
		c.noteFailure("read", err)
		return nil, err
	}
	return &out, nil
}

// Delete 调 memd 删除单条记忆（DELETE /v1/mem/record）。
//
// 删除是不可逆的管理操作：id 与 actor 都必填，reason 可选（服务端接受但
// 当前不落审计表）。成功时服务端会一并清理 write_id 幂等键与 pending 队列
// 条目，因此同一 write_id 之后可以重新导入。403 表示调用者既不是 owner
// 本人、也没有该 scope 的 authority；404 表示 id 不存在（重复删除）。
func (c *Client) Delete(ctx context.Context, id, actor, reason string) (*DeleteResponse, error) {
	id = strings.TrimSpace(id)
	actor = strings.TrimSpace(actor)
	if id == "" || actor == "" {
		return nil, fmt.Errorf("memclient delete: id/actor 不能为空: %w", ErrInvalidArg)
	}
	q := url.Values{}
	q.Set("id", id)
	q.Set("actor", actor)
	if reason = strings.TrimSpace(reason); reason != "" {
		q.Set("reason", reason)
	}
	var out DeleteResponse
	if err := c.do(ctx, "delete", http.MethodDelete, "/v1/mem/record", q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Write 调 memd 写入。
//
// 失败的语义按 §10.2：
//   - *ScopeConfirmationError（422）：等待用户确认后带 confirmed_scope 重写；
//   - *PermissionError（403）：权限不足，重试无意义；
//   - 其余错误（含超时/连接失败）：写路径**不回退**，由调用方排队补投。
func (c *Client) Write(ctx context.Context, req WriteRequest) (*WriteResponse, error) {
	if req.OwnerID == "" {
		req.OwnerID = c.OwnerID
	}
	if strings.TrimSpace(req.WriteID) == "" {
		return nil, fmt.Errorf("memclient write: write_id 为空: %w", ErrInvalidArg)
	}
	var out WriteResponse
	if err := c.do(ctx, "write", http.MethodPost, "/v1/mem/write", nil, req, &out); err != nil {
		c.noteFailure("write", err)
		return nil, err
	}
	return &out, nil
}

// Promote 调 memd 晋升接口（创建候选 / 查询状态 / 审批）。
//
// 失败语义与 Write 一致，均由 do() 统一分类：
//   - *PermissionError（403）：缺少目标 scope 的 scope_authority，重试无意义；
//   - *HTTPError（422 等）：请求或状态机不合法，Body 里带服务端 message/reason；
//   - 其余（超时/连接失败）：晋升是显式操作，不存在本地回退。
//
// actor 与 scope 权限由服务端裁决；客户端只做发起请求必需字段的检查。
func (c *Client) Promote(ctx context.Context, req PromoteRequest) (*PromoteResponse, error) {
	req.ID = strings.TrimSpace(req.ID)
	req.WriteID = strings.TrimSpace(req.WriteID)
	req.Actor = strings.TrimSpace(req.Actor)
	req.Action = strings.ToLower(strings.TrimSpace(req.Action))
	req.CandidateID = strings.TrimSpace(req.CandidateID)
	req.Note = strings.TrimSpace(req.Note)

	switch req.Action {
	case "":
		// 创建候选：源记录 + 目标域 + 幂等写 id 缺一不可。
		if req.ID == "" || len(req.TargetScope) == 0 || req.WriteID == "" {
			return nil, fmt.Errorf("memclient promote: 创建候选需要 id/target_scope/write_id: %w", ErrInvalidArg)
		}
	case "status":
		if req.CandidateID == "" {
			return nil, fmt.Errorf("memclient promote: status 需要 candidate_id: %w", ErrInvalidArg)
		}
	case "approve", "reject":
		if req.CandidateID == "" {
			return nil, fmt.Errorf("memclient promote: %s 需要 candidate_id: %w", req.Action, ErrInvalidArg)
		}
	default:
		return nil, fmt.Errorf("memclient promote: action 非法 %q: %w", req.Action, ErrInvalidArg)
	}

	var out PromoteResponse
	if err := c.do(ctx, "promote", http.MethodPost, "/v1/mem/promote", nil, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Evaluate 调 memd 复现评估接口，登记一条独立复现结果。
//
// pass 需要非发布者、独立 session，且 Evidence.scope 至少命中一个
// target_scope；这些规则由服务端校验，客户端只确保必填字段完整。
func (c *Client) Evaluate(ctx context.Context, req EvaluateRequest) (*PromoteResponse, error) {
	req.CandidateID = strings.TrimSpace(req.CandidateID)
	req.Actor = strings.TrimSpace(req.Actor)
	req.Result = strings.ToLower(strings.TrimSpace(req.Result))
	req.SessionID = strings.TrimSpace(req.SessionID)

	if req.CandidateID == "" || req.Actor == "" || req.SessionID == "" {
		return nil, fmt.Errorf("memclient evaluate: 需要 candidate_id/actor/session_id: %w", ErrInvalidArg)
	}
	if req.Result != "pass" && req.Result != "fail" {
		return nil, fmt.Errorf("memclient evaluate: result 必须是 pass 或 fail: %w", ErrInvalidArg)
	}

	var out PromoteResponse
	if err := c.do(ctx, "evaluate", http.MethodPost, "/v1/mem/evaluate", nil, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Cue 调 memd cue 路由。调用方必须在 ~150ms 内放弃（本方法已内置超时）。
func (c *Client) Cue(ctx context.Context, req CueRequest) (*CueResponse, error) {
	if req.OwnerID == "" {
		req.OwnerID = c.OwnerID
	}
	var out CueResponse
	if err := c.do(ctx, "cue", http.MethodPost, "/v1/mem/cue", nil, req, &out); err != nil {
		c.noteFailure("cue", err)
		return nil, err
	}
	return &out, nil
}

// Feedback 上报使用信号（used|wrong|stale）。成功不要求响应体。
// 来源默认记为 claude-go；需要区分读后自动/显式纠错时用 FeedbackWithSource。
// ReportInjection 上报本次确实注入上下文的条目，默认来源记为 claude-go。
// 只用于观测“已注入”，不代表命中被采用；采用信号仍走 Feedback。
func (c *Client) ReportInjection(ctx context.Context, ids []string) error {
	return c.ReportInjectionWithSource(ctx, ids, "claude-go")
}

// ReportInjectionWithSource 与 ReportInjection 相同，并附带来源标识。
func (c *Client) ReportInjectionWithSource(ctx context.Context, ids []string, source string) error {
	cleaned := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		cleaned = append(cleaned, id)
	}
	source = strings.TrimSpace(source)
	if source == "" {
		source = "claude-go"
	}
	if len(cleaned) == 0 {
		return fmt.Errorf("memclient injection: ids 不能为空: %w", ErrInvalidArg)
	}
	body := InjectionRequest{IDs: cleaned, Source: source}
	if err := c.do(ctx, "injection", http.MethodPost, "/v1/mem/injection", nil, body, nil); err != nil {
		c.noteFailure("injection", err)
		return err
	}
	return nil
}

func (c *Client) Feedback(ctx context.Context, id, signal string) error {
	return c.FeedbackWithSource(ctx, id, signal, "claude-go")
}

// FeedbackWithSource 与 Feedback 相同，并附带引用方来源标识（供 memd 归类分析）。
func (c *Client) FeedbackWithSource(ctx context.Context, id, signal, source string) error {
	id = strings.TrimSpace(id)
	signal = strings.TrimSpace(signal)
	source = strings.TrimSpace(source)
	if source == "" {
		source = "claude-go"
	}
	if id == "" || signal == "" {
		return fmt.Errorf("memclient feedback: id/signal 不能为空: %w", ErrInvalidArg)
	}
	body := struct {
		ID     string `json:"id"`
		Signal string `json:"signal"`
		Source string `json:"source,omitempty"`
	}{ID: id, Signal: signal, Source: source}
	if err := c.do(ctx, "feedback", http.MethodPost, "/v1/mem/feedback", nil, body, nil); err != nil {
		c.noteFailure("feedback", err)
		return err
	}
	return nil
}

// EntityResolve 解析系统/仓库别名。服务端以 404 表示 unknown 时，返回
// Known=false 的响应而不是错误（"注册表没有"是正常结局，§8.4）。
func (c *Client) EntityResolve(ctx context.Context, name string) (*EntityResponse, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("memclient entity: name 为空: %w", ErrInvalidArg)
	}
	q := url.Values{}
	q.Set("name", name)
	var out EntityResponse
	err := c.do(ctx, "entity", http.MethodGet, "/v1/mem/entity", q, nil, &out)
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) && he.StatusCode == http.StatusNotFound {
			return &EntityResponse{Known: false, Status: "unknown"}, nil
		}
		c.noteFailure("entity", err)
		return nil, err
	}
	if out.Status == "" {
		out.Known = len(out.Systems) > 0 || len(out.Repos) > 0 || len(out.Aliases) > 0
	}
	return &out, nil
}
