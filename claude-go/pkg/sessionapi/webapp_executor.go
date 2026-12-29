package sessionapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// WebappExecutor 把会话节点接到 webapp 拥有的真实 Claude harness 会话服务。
//
// 与 LocalExecutor（claude-go 进程内 sessionapi Session）的区别:
//   - 会话实体是 webapp SQLite sessions 行 + RemoteControl 常驻 Claude 进程，
//     可在 webapp 页面打开、继续、审批、回答 AskUserQuestion；
//   - 模板/主 agent/原生 subagent/工具边界由 webapp 模板定义，claude-go 只传
//     绑定键、模板名与仓库 cwd；
//   - 回合提交走 webapp 持久化队列（同会话串行、跨会话并发），Reserve/Run 不再
//     做进程内单飞拦截；wait 语义由队列自然满足，也避免同一 changeKey 并发请求
//     在 claude-go 侧被直接拒成 busy。
type WebappExecutor struct {
	baseURL string
	token   string
	client  *http.Client

	seq        atomic.Uint64
	mu         sync.Mutex
	lastRun    map[string]string // session/binding key → last reserved runID
	runSession map[string]string // reserved runID → session/binding key（供 Inject 反查）

	// bindingSession 记录原始 bindingKey / spec.ID 到 webapp 实际 session_id 的映射，
	// 以及 roleKey → sessionId 的角色会话复用缓存（sessionPolicy=reuse_role_session）。
	bindingSession map[string]string
	roleSessions   map[string]string
	turnUsage      map[string]*Usage // 本地 Reserve runID → 远端回合回报的 token 用量（若有）

	sessionBudget    map[string]*budget.Contract // session/binding key → 规范化预算副本（供 /turns 携带）
	runTurnID        map[string]string           // 本地 runID → 活跃远端 turnID
	sessionTurnID    map[string]string           // session/binding key → 活跃远端 turnID
	pendingRunCancel map[string]cancelTurnSpec   // runID → 提前到达的取消请求（POST /turns 尚未返回时）

	// 取消请求超时/重试参数：零值取默认（单次 10s / 总预算 15s / 重试间隔 500ms），测试可覆写。
	cancelAttemptTimeout time.Duration
	cancelTotalBudget    time.Duration
	cancelRetryInterval  time.Duration
}

type cancelTurnSpec struct {
	reason     string
	source     string
	timeoutSec int
}

// NewWebappExecutorWith 允许显式指定 webapp baseURL / service token / http.Client（测试与自定义网关用）。
func NewWebappExecutorWith(baseURL, token string, httpClient *http.Client) *WebappExecutor {
	w := NewWebappExecutor()
	if strings.TrimSpace(baseURL) != "" {
		w.baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	}
	if strings.TrimSpace(token) != "" {
		w.token = strings.TrimSpace(token)
	}
	if httpClient != nil {
		w.client = httpClient
	}
	return w
}

// SessionIDFor 返回给定 bindingKey / 请求 sessionID 对应的 webapp 实际 session_id（未知时原样返回）。
func (w *WebappExecutor) SessionIDFor(id string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sessionIDForLocked(id)
}

func (w *WebappExecutor) sessionIDForLocked(id string) string {
	if v := w.bindingSession[strings.TrimSpace(id)]; v != "" {
		return v
	}
	return id
}

// RoleSessionID 返回已缓存的某 roleKey 复用会话 sessionId（无则空串）。
func (w *WebappExecutor) RoleSessionID(roleKey string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.roleSessions[strings.TrimSpace(roleKey)]
}

// BindRoleSession 把 roleKey 与已创建/迁移得到的 sessionId 绑定，供后续同角色复用。
func (w *WebappExecutor) BindRoleSession(roleKey, sessionID string) {
	roleKey, sessionID = strings.TrimSpace(roleKey), strings.TrimSpace(sessionID)
	if roleKey == "" || sessionID == "" {
		return
	}
	w.mu.Lock()
	if w.roleSessions == nil {
		w.roleSessions = map[string]string{}
	}
	w.roleSessions[roleKey] = sessionID
	w.mu.Unlock()
}

// ErrRunCancelled 表示 webapp 会话服务明确回报的回合终态 cancelled。
// 与本地调用方 ctx 取消（context.Canceled）区分：前者是已知外部终态。
var ErrRunCancelled = errors.New("webapp_session_run_cancelled")

func defaultWebappBaseURL() string {
	for _, k := range []string{"CLAUDE_AGENT_WEBAPP_URL", "CLAUDE_GO_WEBAPP_SESSION_URL", "CLAUDE_GO_WEBAPP_URL"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return strings.TrimRight(v, "/")
		}
	}
	if strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST")) != "" {
		// 集群内统一经宿主的 edge-gw（:18090 已放行）访问宿主 webapp，避免 Pod 直连宿主端口被 ufw 拦截。
		if v := strings.TrimSpace(os.Getenv("CLAUDE_GO_HOST_GATEWAY_URL")); v != "" {
			return strings.TrimRight(v, "/")
		}
		return "http://edge-gw.agents.svc.cluster.local:18090/webapp"
	}
	return "http://127.0.0.1:4000"
}

func webappServiceToken() string {
	for _, k := range []string{"CLAUDE_AGENT_WEBAPP_TOKEN", "CLAUDE_AGENT_SERVICE_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	// 不提供源码内硬编码的默认凭据：token 缺失时由 doJSON 明确拒绝调用。
	return ""
}

func NewWebappExecutor() *WebappExecutor {
	return &WebappExecutor{
		baseURL:    defaultWebappBaseURL(),
		token:      webappServiceToken(),
		client:     &http.Client{},
		lastRun:    map[string]string{},
		runSession: map[string]string{},
	}
}

type webappHTTPError struct {
	status int
	code   string
	msg    string
}

func (e *webappHTTPError) Error() string {
	if e.code != "" {
		return fmt.Sprintf("webapp_session_http_%d(%s): %s", e.status, e.code, e.msg)
	}
	return fmt.Sprintf("webapp_session_http_%d: %s", e.status, e.msg)
}

func (w *WebappExecutor) doJSON(ctx context.Context, method, path string, body any, out any) error {
	if strings.TrimSpace(w.token) == "" {
		return errors.New("webapp_session_token_missing: 未配置 CLAUDE_AGENT_WEBAPP_TOKEN（或 CLAUDE_AGENT_SERVICE_TOKEN），拒绝调用 webapp 会话服务")
	}
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(raw)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, w.baseURL+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Webapp-Service-Token", w.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		if out != nil && len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, out); err != nil {
				return fmt.Errorf("webapp_session_decode_failed: %w", err)
			}
		}
		return nil
	}
	var eb struct {
		Error string `json:"error"`
		Code  string `json:"code"`
		Msg   string `json:"message"`
	}
	_ = json.Unmarshal(raw, &eb)
	msg := eb.Error
	if msg == "" {
		msg = eb.Msg
	}
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
	}
	if len(msg) > 1000 {
		msg = msg[:1000]
	}
	return &webappHTTPError{status: res.StatusCode, code: eb.Code, msg: msg}
}

func httpStatusOf(err error) int {
	var he *webappHTTPError
	if errors.As(err, &he) {
		return he.status
	}
	return 0
}

type webappBindingResp struct {
	OK                bool   `json:"ok"`
	BindingKey        string `json:"binding_key"`
	BindingKeyCamel   string `json:"bindingKey"`
	SessionID         string `json:"session_id"`
	SessionIDCamel    string `json:"sessionId"`
	Template          string `json:"template"`
	TemplateHash      string `json:"template_hash"`
	TemplateHashCamel string `json:"templateHash"`
	OwnerID           string `json:"owner_id"`
	ChangeKey         string `json:"change_key"`
	Model             string `json:"model"`
	SpecCwd           string `json:"spec_cwd"`
	Cwd               string `json:"cwd"`
	RemoteBackend     string `json:"remote_backend"`
	ExecutionTrack    string `json:"executionTrack"`
}

func (b *webappBindingResp) normalize() {
	if b.SessionID == "" {
		b.SessionID = b.SessionIDCamel
	}
	if b.TemplateHash == "" {
		b.TemplateHash = b.TemplateHashCamel
	}
	if b.BindingKey == "" {
		b.BindingKey = b.BindingKeyCamel
	}
}

func bindingSpec(id string, b webappBindingResp) Spec {
	backend := "webapp-claude"
	if b.RemoteBackend == "claude-go" {
		backend = "webapp-claude-go-rc"
	}
	return Spec{
		ID:             id,
		Name:           id,
		Backend:        backend,
		Template:       b.Template,
		OwnerID:        b.OwnerID,
		ChangeKey:      b.ChangeKey,
		Cwd:            b.SpecCwd,
		ModelAlias:     b.Model,
		ExecutionTrack: b.ExecutionTrack,
	}
}

func (w *WebappExecutor) Get(ctx context.Context, id string) (Spec, error) {
	var out webappBindingResp
	err := w.doJSON(ctx, http.MethodGet, "/internal/claude-agent-sessions/bindings/"+url.PathEscape(w.sessionIDFor(id)), nil, &out)
	if err != nil {
		if httpStatusOf(err) == http.StatusNotFound {
			return Spec{}, ErrNotFound
		}
		return Spec{}, err
	}
	out.normalize()
	return bindingSpec(id, out), nil
}

func (w *WebappExecutor) sessionIDFor(id string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sessionIDForLocked(id)
}

func (w *WebappExecutor) rememberBinding(origID, bindingKey, roleKey string, reuseRole bool, sessionID string) {
	if strings.TrimSpace(sessionID) == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.bindingSession == nil {
		w.bindingSession = map[string]string{}
	}
	w.bindingSession[origID] = sessionID
	if bindingKey != "" {
		w.bindingSession[bindingKey] = sessionID
	}
	w.bindingSession[sessionID] = sessionID
	if roleKey != "" && reuseRole {
		if w.roleSessions == nil {
			w.roleSessions = map[string]string{}
		}
		w.roleSessions[roleKey] = sessionID
	}
}

func (w *WebappExecutor) ensureRemote(ctx context.Context, spec Spec) error {
	template := strings.TrimSpace(spec.Template)
	if template == "" {
		// 兼容调用方只填 Name 的情况；template 仍以服务侧注册表为准。
		template = strings.TrimSpace(spec.Name)
	}
	origID := spec.ID
	bindingKey := strings.TrimSpace(spec.ID)
	explicitSID := strings.TrimSpace(spec.ExplicitSessionID)
	roleKey := strings.TrimSpace(spec.RoleKey)
	reuseRole := roleKey != "" && strings.TrimSpace(spec.SessionPolicy) != "fresh_session"

	// 同角色且 sessionPolicy=reuse_role_session（或未显式要求 fresh_session）时复用已缓存 sessionId。
	// webapp ensureBotRcSession 令 sessions.id = bindingKey，因此复用即把 bindingKey 指回既有 sessionId。
	// 显式指定 ExplicitSessionID 时优先级最高，不被缓存的 bindingSession / roleSessions 覆盖。
	w.mu.Lock()
	if explicitSID != "" {
		bindingKey = explicitSID
	} else {
		if w.bindingSession != nil {
			if existing := w.bindingSession[bindingKey]; existing != "" {
				bindingKey = existing
			}
		}
		if reuseRole && w.roleSessions != nil {
			if cached := w.roleSessions[roleKey]; cached != "" {
				bindingKey = cached
			}
		}
	}
	w.mu.Unlock()
	if bindingKey == "" {
		bindingKey = origID
	}

	execType := strings.TrimSpace(spec.Executor)
	if execType == "claude_native" {
		execType = "native"
	}

	body := map[string]any{
		"bindingKey": bindingKey,
		"template":   template,
		"ownerId":    spec.OwnerID,
		"cwd":        MapCwdForWebapp(spec.Cwd),
		"changeKey":  spec.ChangeKey,
	}
	if m := strings.TrimSpace(spec.ModelAlias); m != "" {
		body["model"] = m
	}
	if strings.TrimSpace(spec.Name) != "" {
		body["title"] = spec.Name
	}
	if strings.TrimSpace(spec.SystemPrompt) != "" {
		body["systemPrompt"] = spec.SystemPrompt
	}
	if strings.TrimSpace(spec.App) != "" {
		body["app"] = spec.App
	}
	if spec.Backend == "webapp-claude-go-rc" || execType != "" {
		body["remoteBackend"] = "claude-go"
	}
	if pm := strings.TrimSpace(spec.PermissionMode); pm != "" {
		body["permMode"] = pm
	}
	// 执行器与轨道一致性：native 与 bunny 轨道兼容，尊重显式 executionTrack；
	// claude-cli 等非 native 执行器仍必须钉在 RC 轨道，避免绕过 /rc/config。
	if execType != "" {
		body["executor"] = execType
		et := strings.TrimSpace(spec.ExecutionTrack)
		if execType != "native" {
			et = "rc"
		}
		if et != "" {
			body["executionTrack"] = et
		}
	} else if et := strings.TrimSpace(spec.ExecutionTrack); et != "" {
		body["executionTrack"] = et
	}
	var sanBudget *budget.Contract
	if spec.Budget != nil {
		sanBudget = budget.SanitizeLegacyContract(spec.Budget)
		spec.Budget = sanBudget
		spec.MaxTurns = sanBudget.LegacyMaxTurns()
		spec.MaxTokens = sanBudget.LegacyMaxTokens()
		if budget.Enabled() && sanBudget.MaxTurns.Mode == budget.ModeUnlimited {
			spec.MaxTurnsUnlimited = true
		}
	}
	if budget.Enabled() {
		if spec.MaxTurns > 0 && !spec.MaxTurnsUnlimited && !spec.TurnBudgetOnly {
			body["maxTurns"] = spec.MaxTurns
		}
		if spec.MaxTurnsUnlimited && !spec.TurnBudgetOnly {
			body["maxTurnsUnlimited"] = true
		}
	} else {
		if spec.MaxTurns > 0 && !spec.TurnBudgetOnly {
			body["maxTurns"] = spec.MaxTurns
		}
		if spec.MaxTurnsUnlimited && !spec.TurnBudgetOnly {
			body["maxTurnsUnlimited"] = true
		}
	}
	if spec.MaxTokens > 0 && !spec.TurnBudgetOnly {
		body["maxTokens"] = spec.MaxTokens
		body["maxRunTokens"] = spec.MaxTokens
	}
	if sanBudget != nil && budget.Enabled() && !spec.TurnBudgetOnly {
		nb := normalizeBudgetCopy(sanBudget)
		body["budget"] = nb
		body["budgetMode"] = true
	}
	if roleKey != "" {
		body["roleKey"] = roleKey
	}
	if an := strings.TrimSpace(spec.AgentName); an != "" {
		body["agentName"] = an
	}
	if sp := strings.TrimSpace(spec.SessionPolicy); sp != "" {
		body["sessionPolicy"] = sp
	}
	if spec.AutoPlan != nil {
		body["autoPlan"] = *spec.AutoPlan
	}
	if tp := strings.TrimSpace(spec.ToolProfile); tp != "" {
		body["toolProfile"] = tp
	}
	if spec.AllowedTools != nil {
		body["allowedTools"] = append([]string{}, (*spec.AllowedTools)...)
	}
	var out webappBindingResp
	err := w.doJSON(ctx, http.MethodPost, "/internal/claude-agent-sessions/ensure", body, &out)
	if err != nil {
		if httpStatusOf(err) == http.StatusConflict {
			return fmt.Errorf("%w: %v", ErrTemplateMismatch, err)
		}
		if httpStatusOf(err) == http.StatusBadRequest {
			return fmt.Errorf("%w: %v", ErrInvalidSpec, err)
		}
		return err
	}
	out.normalize()
	resolvedSID := strings.TrimSpace(out.SessionID)
	if resolvedSID == "" {
		resolvedSID = bindingKey
	}
	// 显式钉死的单次目标会话不回写 roleKey 角色缓存，避免一次性覆盖劫持后续同角色未显式指定的会话选择。
	rememberReuseRole := strings.TrimSpace(spec.SessionPolicy) != "fresh_session" && explicitSID == ""
	w.rememberBinding(origID, bindingKey, roleKey, rememberReuseRole, resolvedSID)
	if !spec.TurnBudgetOnly {
		w.storeSessionBudget(spec.Budget, origID, bindingKey, resolvedSID)
	}
	if out.TemplateHash == "" && strings.TrimSpace(out.SessionID) == "" {
		return fmt.Errorf("webapp_session_ensure_empty_hash: binding=%s", bindingKey)
	}
	return nil
}

func (w *WebappExecutor) Ensure(ctx context.Context, spec Spec) error {
	return w.ensureRemote(ctx, spec)
}

func (w *WebappExecutor) CreateIfAbsent(ctx context.Context, spec Spec, expectedHash string) error {
	// 外部后端由 webapp 自己做模板/hash 漂移检测（409 template_mismatch）；
	// expectedHash 属于本地 sessionapi 模板语义，不传过去，避免两套 hash 混用。
	_ = expectedHash
	return w.ensureRemote(ctx, spec)
}

func (w *WebappExecutor) Reserve(_ context.Context, id string) (string, error) {
	n := w.seq.Add(1)
	runID := fmt.Sprintf("wa-%d-%d-%d", time.Now().UnixNano(), os.Getpid(), n)
	w.mu.Lock()
	w.lastRun[id] = runID
	if w.runSession == nil {
		w.runSession = map[string]string{}
	}
	w.runSession[runID] = id
	w.mu.Unlock()
	return runID, nil
}

func (w *WebappExecutor) storeSessionBudget(b *budget.Contract, keys ...string) {
	if b == nil {
		return
	}
	nb := normalizeBudgetCopy(b)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.sessionBudget == nil {
		w.sessionBudget = map[string]*budget.Contract{}
	}
	for _, k := range keys {
		if k = strings.TrimSpace(k); k != "" {
			w.sessionBudget[k] = cloneBudgetContract(nb)
		}
	}
}

func (w *WebappExecutor) sessionBudgetFor(id, bindingID string) *budget.Contract {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.sessionBudget == nil {
		return nil
	}
	for _, k := range []string{id, bindingID} {
		if b := w.sessionBudget[k]; b != nil {
			return cloneBudgetContract(b)
		}
	}
	return nil
}

type webappTurnResp struct {
	OK        bool   `json:"ok"`
	ID        string `json:"id"`
	TurnID    string `json:"turn_id"`
	TurnKey   string `json:"turn_key"`
	Status    string `json:"status"`
	Reply     string `json:"reply"`
	Error     string `json:"error"`
	SessionID string `json:"session_id"`

	CancelReason      string `json:"cancelReason"`
	CancelReasonSnake string `json:"cancel_reason"`
	CancelSource      string `json:"cancelSource"`
	CancelSourceSnake string `json:"cancel_source"`

	InputTokens       int `json:"input_tokens"`
	InputTokensCamel  int `json:"inputTokens"`
	OutputTokens      int `json:"output_tokens"`
	OutputTokensCamel int `json:"outputTokens"`
	CacheReadTokens   int `json:"cacheReadTokens"`
}

func (t webappTurnResp) usage() *Usage {
	in := t.InputTokens
	if in == 0 {
		in = t.InputTokensCamel
	}
	out := t.OutputTokens
	if out == 0 {
		out = t.OutputTokensCamel
	}
	if in == 0 && out == 0 {
		return nil
	}
	return &Usage{In: in, Out: out, CacheRead: t.CacheReadTokens}
}

func (w *WebappExecutor) recordTurnUsage(runID string, u *Usage) {
	if u == nil {
		return
	}
	w.mu.Lock()
	if w.turnUsage == nil {
		w.turnUsage = map[string]*Usage{}
	}
	w.turnUsage[runID] = u
	w.mu.Unlock()
}

// TurnRunOverrides 是一次 Run 级别的额外投递参数（仅作用于当前回合，不写回会话 ensure 默认预算）。
// Source 透传 /turns 的 source（如 "schedule"）；Budget 非 nil 时作为本回合 budget 下发并附带 explicitBudget 映射。
type TurnRunOverrides struct {
	Source string
	Budget *budget.Contract
}

type turnRunOverridesCtxKey struct{}

// WithTurnRunOverrides 把单次回合覆盖参数挂到 ctx，供 WebappExecutor.RunWithTurnKey 读取。
func WithTurnRunOverrides(ctx context.Context, o TurnRunOverrides) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, turnRunOverridesCtxKey{}, o)
}

// TurnRunOverridesFromContext 读取 ctx 上的单次回合覆盖参数。
func TurnRunOverridesFromContext(ctx context.Context) (TurnRunOverrides, bool) {
	if ctx == nil {
		return TurnRunOverrides{}, false
	}
	o, ok := ctx.Value(turnRunOverridesCtxKey{}).(TurnRunOverrides)
	return o, ok
}

// explicitBudgetMapFromContract 把三态 budget.Contract 映射为 claude-go ExplicitTurnBudget 六字段 JSON 形态。
func explicitBudgetMapFromContract(b *budget.Contract) map[string]any {
	if b == nil {
		return nil
	}
	out := map[string]any{}
	switch b.MaxTurns.Mode {
	case budget.ModeBounded:
		if b.MaxTurns.Value != nil && *b.MaxTurns.Value > 0 {
			out["maxTurns"] = *b.MaxTurns.Value
		}
	case budget.ModeUnlimited:
		out["maxTurnsUnlimited"] = true
	}
	switch b.MaxTokens.Mode {
	case budget.ModeBounded:
		if b.MaxTokens.Value != nil && *b.MaxTokens.Value > 0 {
			out["runMaxTokens"] = *b.MaxTokens.Value
		}
	case budget.ModeUnlimited:
		out["unlimitedRunTokens"] = true
	}
	switch b.WallTimeoutSec.Mode {
	case budget.ModeBounded:
		if b.WallTimeoutSec.Value != nil && *b.WallTimeoutSec.Value > 0 {
			out["wallTimeoutSec"] = *b.WallTimeoutSec.Value
		}
	case budget.ModeUnlimited:
		out["unlimitedWallTimeout"] = true
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// turnProgressObserver 是可选的进度回调接口：RunObserver 本身只有 OnInject，不能强制扩展；
// 仅当调用方 observer 额外实现了 OnTurnProgress 时才回调，老实现完全不受影响。
type turnProgressObserver interface {
	OnTurnProgress(stage, detail string)
}

func notifyTurnProgress(obs RunObserver, stage, detail string) {
	if obs == nil {
		return
	}
	if po, ok := obs.(turnProgressObserver); ok && po != nil {
		po.OnTurnProgress(stage, detail)
	}
}

func (w *WebappExecutor) Run(ctx context.Context, runID, id, text string, obs RunObserver) (string, error) {
	return w.RunWithTurnKey(ctx, runID, "", id, text, obs)
}

// RunWithTurnKey 以稳定的 turnKey 提交回合；turnKey 为空时退回本次 runID。
// 返回错误时尽力保留最后一次观测到的部分 reply，供上层如实上报 partialText。
func (w *WebappExecutor) RunWithTurnKey(ctx context.Context, runID, turnKey, id, text string, obs RunObserver) (string, error) {
	var created webappTurnResp
	key := strings.TrimSpace(turnKey)
	if key == "" {
		key = runID
	}
	bindingID := w.sessionIDFor(id)
	body := map[string]any{
		"turnKey": key,
		"prompt":  text,
	}
	if strings.TrimSpace(runID) != "" {
		body["clientRunId"] = runID
	}
	if tro, ok := TurnRunOverridesFromContext(ctx); ok {
		if src := strings.TrimSpace(tro.Source); src != "" {
			body["source"] = src
		}
		if b := tro.Budget; b != nil {
			nb := normalizeBudgetCopy(b)
			body["budget"] = nb
			// 兼容当前 webapp flag-off 分支：maxTurns 正整数会进入其 turnBudgetOverrides 仅作用于本回合。
			if mt := nb.LegacyMaxTurns(); mt > 0 {
				body["maxTurns"] = mt
			}
			if eb := explicitBudgetMapFromContract(nb); len(eb) > 0 {
				body["explicitBudget"] = eb
			}
		}
	} else if b := w.sessionBudgetFor(id, bindingID); b != nil && budget.Enabled() {
		body["budget"] = normalizeBudgetCopy(b)
	}
	err := w.doJSON(ctx, http.MethodPost, "/internal/claude-agent-sessions/bindings/"+url.PathEscape(bindingID)+"/turns", body, &created)
	if err != nil {
		notifyTurnProgress(obs, "submit_failed", err.Error())
		return "", err
	}
	turnID := strings.TrimSpace(created.TurnID)
	if turnID == "" {
		turnID = strings.TrimSpace(created.ID)
	}
	if turnID == "" {
		return "", fmt.Errorf("webapp_session_turn_id_missing: binding=%s", id)
	}
	notifyTurnProgress(obs, "submitted", turnID)

	sessKeys := activeSessionKeys(id, bindingID, created.SessionID)
	w.trackActiveTurn(runID, sessKeys, turnID)
	defer w.clearActiveTurn(runID, sessKeys, turnID)

	interval := 700 * time.Millisecond
	if v := strings.TrimSpace(os.Getenv("CLAUDE_GO_WEBAPP_TURN_POLL_MS")); v != "" {
		if n, e := time.ParseDuration(v + "ms"); e == nil && n >= 100*time.Millisecond {
			interval = n
		}
	}
	consecutiveErrs := 0
	lastReply := ""
	recordUsage := func(v webappTurnResp) {
		if u := v.usage(); u != nil {
			w.recordTurnUsage(runID, u)
		}
	}
	// 本地 ctx 取消/超时：发带 reason/source/timeoutSec 的远端取消，并返回保留 reason 与 ctx.Err() 的 typed error。
	cancelOnLocalCtx := func() (string, error) {
		re, timeoutSec := localContextReasonError(ctx)
		if cerr := w.cancelRemote(turnID, string(re.Code), re.Source, timeoutSec); cerr != nil {
			re.Msg = fmt.Sprintf("%s (remote_cancel_err=%s)", re.Msg, cerr.Error())
		}
		return lastReply, re
	}
	lastStatus := ""
	notifyStatus := func(st string) {
		if st == "" || st == lastStatus {
			return
		}
		lastStatus = st
		notifyTurnProgress(obs, "status", st)
	}
	if pending, ok := w.takePendingRunCancel(runID); ok && ctx.Err() == nil {
		if cerr := w.cancelRemote(turnID, pending.reason, pending.source, pending.timeoutSec); cerr != nil {
			log.Printf("[sessionapi] WARN pending run cancel failed run_id=%s turn_id=%s err=%v", runID, turnID, cerr)
		}
	}
	for {
		if ctx.Err() != nil {
			notifyTurnProgress(obs, "cancelled", localCancelStageDetail(ctx))
			return cancelOnLocalCtx()
		}
		var view webappTurnResp
		err := w.doJSON(ctx, http.MethodGet, "/internal/claude-agent-sessions/turns/"+url.PathEscape(turnID), nil, &view)
		if err != nil {
			if ctx.Err() != nil {
				notifyTurnProgress(obs, "cancelled", localCancelStageDetail(ctx))
				return cancelOnLocalCtx()
			}
			consecutiveErrs++
			if consecutiveErrs >= 5 {
				notifyTurnProgress(obs, "failed", "poll_failed")
				return lastReply, fmt.Errorf("webapp_session_turn_poll_failed: %w", err)
			}
		} else {
			consecutiveErrs = 0
			if view.Reply != "" {
				lastReply = view.Reply
			}
			recordUsage(view)
			status := strings.ToLower(strings.TrimSpace(view.Status))
			notifyStatus(status)
			switch status {
			case "succeeded", "completed":
				return view.Reply, nil
			case "failed":
				notifyTurnProgress(obs, "failed", firstNonEmptyDetail(view.Error, view.CancelReason, view.CancelReasonSnake))
				if re := remoteTerminalReasonError(turnID, "failed", view); re != nil {
					return view.Reply, re
				}
				msg := strings.TrimSpace(view.Error)
				if msg == "" {
					msg = strings.TrimSpace(view.Reply)
				}
				if msg == "" {
					msg = "unknown error"
				}
				return view.Reply, fmt.Errorf("webapp session run failed: %s", msg)
			case "cancelled":
				notifyTurnProgress(obs, "cancelled", firstNonEmptyDetail(view.CancelReason, view.CancelReasonSnake, "remote_cancelled"))
				if re := remoteTerminalReasonError(turnID, "cancelled", view); re != nil {
					return view.Reply, re
				}
				return view.Reply, fmt.Errorf("%w: turn_id=%s", ErrRunCancelled, turnID)
			}
		}
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			notifyTurnProgress(obs, "cancelled", localCancelStageDetail(ctx))
			return cancelOnLocalCtx()
		case <-t.C:
		}
	}
}

func localCancelStageDetail(ctx context.Context) string {
	if ctx == nil || ctx.Err() == nil {
		return "context_cancelled"
	}
	return ctx.Err().Error()
}

func firstNonEmptyDetail(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			if len([]rune(s)) > 120 {
				s = string([]rune(s)[:120])
			}
			return s
		}
	}
	return "unknown"
}

type webappCancelResp struct {
	OK                   bool   `json:"ok"`
	Status               string `json:"status"`
	CancelReason         string `json:"cancelReason"`
	CancelReasonSnake    string `json:"cancel_reason"`
	InterruptAcked       *bool  `json:"interruptAcked"`
	InterruptAckedSnake  *bool  `json:"interrupt_acked"`
	AlreadyTerminal      bool   `json:"alreadyTerminal"`
	AlreadyTerminalSnake bool   `json:"already_terminal"`
}

func envDurationMs(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	if n, err := time.ParseDuration(v + "ms"); err == nil && n > 0 {
		return n
	}
	return def
}

func (w *WebappExecutor) cancelTimings() (attempt, total, interval time.Duration) {
	attempt = w.cancelAttemptTimeout
	if attempt <= 0 {
		attempt = envDurationMs("CLAUDE_GO_CANCEL_HTTP_TIMEOUT_MS", 10*time.Second)
	}
	total = w.cancelTotalBudget
	if total <= 0 {
		total = envDurationMs("CLAUDE_GO_CANCEL_TOTAL_BUDGET_MS", 15*time.Second)
	}
	interval = w.cancelRetryInterval
	if interval <= 0 {
		interval = envDurationMs("CLAUDE_GO_CANCEL_RETRY_INTERVAL_MS", 500*time.Millisecond)
	}
	return attempt, total, interval
}

// cancelRemote 向 webapp 发送远端回合取消请求（§3.3/G7）。
// 使用脱离调用方 ctx 的 context.Background()（总预算默认 15s），确保调用方 ctx 已取消后仍能送达。
// 单次 HTTP 默认 10s；网络错误 / 5xx / 408 最多重试 1 次（间隔默认 500ms）；400/404 等 4xx 不重试。
// 非 2xx、ok=false、interruptAcked=false（且非 alreadyTerminal）均记结构化 warn 并返回 error，绝不吞掉。
func (w *WebappExecutor) cancelRemote(turnID, reason, source string, timeoutSec int) error {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return errors.New("webapp_session_cancel_turn_id_empty")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = string(termreason.UserCancel)
	}
	if source == "" && termreason.IsValidCode(reason) {
		source = termreason.DefaultSource(termreason.Code(reason))
	}
	attemptTimeout, totalBudget, interval := w.cancelTimings()
	totalCtx, cancelTotal := context.WithTimeout(context.Background(), totalBudget)
	defer cancelTotal()

	body := map[string]any{
		"reason": reason,
		"source": source,
	}
	// webapp /cancel 对 timeoutSec<=0 返回 400 invalid_timeout_sec；无超时时必须省略该字段。
	if timeoutSec > 0 {
		body["timeoutSec"] = timeoutSec
	}
	path := "/internal/claude-agent-sessions/turns/" + url.PathEscape(turnID) + "/cancel"
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		attemptCtx, cancelAttempt := context.WithTimeout(totalCtx, attemptTimeout)
		var out webappCancelResp
		err := w.doJSON(attemptCtx, http.MethodPost, path, body, &out)
		cancelAttempt()
		if err == nil {
			acked := out.InterruptAcked
			if acked == nil {
				acked = out.InterruptAckedSnake
			}
			already := out.AlreadyTerminal || out.AlreadyTerminalSnake
			switch {
			case !out.OK:
				err = fmt.Errorf("webapp_session_cancel_not_ok: status=%s cancelReason=%s", out.Status, out.CancelReason)
			case acked != nil && !*acked && !already:
				err = fmt.Errorf("webapp_session_cancel_unacked: status=%s", out.Status)
			default:
				return nil
			}
			// HTTP 2xx 上的 !ok / unacked 与 4xx 同类，不做重试直接报错。
			log.Printf("[sessionapi] WARN remote turn cancel rejected turn_id=%s reason=%s source=%s attempt=%d err=%v", turnID, reason, source, attempt, err)
			return err
		}
		lastErr = err
		st := httpStatusOf(err)
		retryable := st == 0 || st >= 500 || st == http.StatusRequestTimeout
		log.Printf("[sessionapi] WARN remote turn cancel attempt failed turn_id=%s reason=%s source=%s attempt=%d status=%d retryable=%v err=%v", turnID, reason, source, attempt, st, retryable, err)
		if !retryable || attempt == 2 {
			return err
		}
		t := time.NewTimer(interval)
		select {
		case <-totalCtx.Done():
			t.Stop()
			return lastErr
		case <-t.C:
		}
	}
	return lastErr
}

// CancelRemoteTurn 暴露给 botruntime 等上层按远端 turnID 发起取消（不受调用方已取消 ctx 影响）。
func (w *WebappExecutor) CancelRemoteTurn(_ context.Context, turnID, reason, source string, timeoutSec int) error {
	return w.cancelRemote(turnID, reason, source, timeoutSec)
}

// CancelRun 按本地 runID（或 sessionID）找到活跃远端 turnID 并发送取消。
// 若 POST /turns 尚在途、本地还未登记 turnID，则记录取消意图，待 turnID 返回后立即补发。
func (w *WebappExecutor) CancelRun(_ context.Context, sessionID, runID, reason, source string) error {
	runID = strings.TrimSpace(runID)
	sessionID = strings.TrimSpace(sessionID)
	w.mu.Lock()
	turnID := ""
	if runID != "" {
		turnID = w.runTurnID[runID]
	}
	if turnID == "" && sessionID != "" {
		if t := w.sessionTurnID[w.sessionIDForLocked(sessionID)]; t != "" {
			turnID = t
		} else {
			turnID = w.sessionTurnID[sessionID]
		}
	}
	if turnID == "" {
		if runID == "" {
			w.mu.Unlock()
			return fmt.Errorf("webapp_session_cancel_turn_not_found: session=%s run=%s", sessionID, runID)
		}
		if w.pendingRunCancel == nil {
			w.pendingRunCancel = map[string]cancelTurnSpec{}
		}
		w.pendingRunCancel[runID] = cancelTurnSpec{reason: reason, source: source}
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()
	return w.cancelRemote(turnID, reason, source, 0)
}

func activeSessionKeys(ids ...string) []string {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, s := range ids {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (w *WebappExecutor) trackActiveTurn(runID string, sessKeys []string, turnID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.runTurnID == nil {
		w.runTurnID = map[string]string{}
	}
	if w.sessionTurnID == nil {
		w.sessionTurnID = map[string]string{}
	}
	if strings.TrimSpace(runID) != "" {
		w.runTurnID[runID] = turnID
	}
	for _, k := range sessKeys {
		w.sessionTurnID[k] = turnID
	}
}

func (w *WebappExecutor) clearActiveTurn(runID string, sessKeys []string, turnID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.runTurnID != nil && runID != "" && w.runTurnID[runID] == turnID {
		delete(w.runTurnID, runID)
	}
	for _, k := range sessKeys {
		if w.sessionTurnID[k] == turnID {
			delete(w.sessionTurnID, k)
		}
	}
}

func (w *WebappExecutor) takePendingRunCancel(runID string) (cancelTurnSpec, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pendingRunCancel == nil || runID == "" {
		return cancelTurnSpec{}, false
	}
	spec, ok := w.pendingRunCancel[runID]
	if ok {
		delete(w.pendingRunCancel, runID)
	}
	return spec, ok
}

func (w *WebappExecutor) Tokens(_ context.Context, runID string) (*Usage, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.turnUsage != nil {
		if u, ok := w.turnUsage[runID]; ok && u != nil {
			cp := *u
			return &cp, nil
		}
	}
	return nil, nil
}

func (w *WebappExecutor) Inject(ctx context.Context, runID, text string) (bool, error) {
	w.mu.Lock()
	sessionID := w.runSession[runID]
	w.mu.Unlock()
	if sessionID == "" {
		return false, nil
	}
	return w.InjectToSession(ctx, sessionID, text)
}

// InjectToSession 直接向指定 webapp 会话投递补充消息（不依赖本地 runID 占位表）。
func (w *WebappExecutor) InjectToSession(ctx context.Context, sessionID, text string) (bool, error) {
	if strings.TrimSpace(sessionID) == "" {
		return false, nil
	}
	var out struct {
		OK       bool `json:"ok"`
		Injected bool `json:"injected"`
	}
	err := w.doJSON(ctx, http.MethodPost, "/internal/claude-agent-sessions/bindings/"+url.PathEscape(sessionID)+"/inject",
		map[string]any{"text": text}, &out)
	if err != nil {
		if httpStatusOf(err) == http.StatusConflict {
			return false, nil
		}
		return false, err
	}
	return out.Injected, nil
}

func (w *WebappExecutor) Release(_ context.Context, id, runID string) error {
	w.mu.Lock()
	if w.lastRun[id] == runID {
		delete(w.lastRun, id)
	}
	delete(w.runSession, runID)
	w.mu.Unlock()
	return nil
}

func (w *WebappExecutor) ReservedRunID(id string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastRun[id]
}

// 编译期确认 WebappExecutor 实现 SessionExecutor 与稳定 turnKey 能力。
var (
	_ SessionExecutor   = (*WebappExecutor)(nil)
	_ TurnKeyedExecutor = (*WebappExecutor)(nil)
)
