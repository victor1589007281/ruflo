package sessionapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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
	OK            bool   `json:"ok"`
	BindingKey    string `json:"binding_key"`
	SessionID     string `json:"session_id"`
	Template      string `json:"template"`
	TemplateHash  string `json:"template_hash"`
	OwnerID       string `json:"owner_id"`
	ChangeKey     string `json:"change_key"`
	Model         string `json:"model"`
	SpecCwd       string `json:"spec_cwd"`
	Cwd           string `json:"cwd"`
	RemoteBackend string `json:"remote_backend"`
	ExecutionTrack string `json:"executionTrack"`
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
	err := w.doJSON(ctx, http.MethodGet, "/internal/claude-agent-sessions/bindings/"+url.PathEscape(id), nil, &out)
	if err != nil {
		if httpStatusOf(err) == http.StatusNotFound {
			return Spec{}, ErrNotFound
		}
		return Spec{}, err
	}
	return bindingSpec(id, out), nil
}

func (w *WebappExecutor) ensureRemote(ctx context.Context, spec Spec) error {
	template := strings.TrimSpace(spec.Template)
	if template == "" {
		// 兼容调用方只填 Name 的情况；template 仍以服务侧注册表为准。
		template = strings.TrimSpace(spec.Name)
	}
	body := map[string]any{
		"bindingKey": spec.ID,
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
	if spec.Backend == "webapp-claude-go-rc" {
		body["remoteBackend"] = "claude-go"
	}
	if pm := strings.TrimSpace(spec.PermissionMode); pm != "" {
		body["permMode"] = pm
	}
	if et := strings.TrimSpace(spec.ExecutionTrack); et != "" {
		body["executionTrack"] = et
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
	if out.TemplateHash == "" {
		return fmt.Errorf("webapp_session_ensure_empty_hash: binding=%s", spec.ID)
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

type webappTurnResp struct {
	OK        bool   `json:"ok"`
	ID        string `json:"id"`
	TurnID    string `json:"turn_id"`
	TurnKey   string `json:"turn_key"`
	Status    string `json:"status"`
	Reply     string `json:"reply"`
	Error     string `json:"error"`
	SessionID string `json:"session_id"`
	Pending   any    `json:"pending"`
}

func (w *WebappExecutor) Run(ctx context.Context, runID, id, text string, obs RunObserver) (string, error) {
	return w.RunWithTurnKey(ctx, runID, "", id, text, obs)
}

// RunWithTurnKey 以稳定的 turnKey 提交回合；turnKey 为空时退回本次 runID。
func (w *WebappExecutor) RunWithTurnKey(ctx context.Context, runID, turnKey, id, text string, obs RunObserver) (string, error) {
	_ = obs // 运行中插话由调用方通过 Inject(runID, text) 触发。
	var created webappTurnResp
	key := strings.TrimSpace(turnKey)
	if key == "" {
		key = runID
	}
	body := map[string]any{
		"turnKey": key,
		"prompt":  text,
	}
	err := w.doJSON(ctx, http.MethodPost, "/internal/claude-agent-sessions/bindings/"+url.PathEscape(id)+"/turns", body, &created)
	if err != nil {
		return "", err
	}
	turnID := strings.TrimSpace(created.TurnID)
	if turnID == "" {
		turnID = strings.TrimSpace(created.ID)
	}
	if turnID == "" {
		return "", fmt.Errorf("webapp_session_turn_id_missing: binding=%s", id)
	}

	interval := 700 * time.Millisecond
	if v := strings.TrimSpace(os.Getenv("CLAUDE_GO_WEBAPP_TURN_POLL_MS")); v != "" {
		if n, e := time.ParseDuration(v + "ms"); e == nil && n >= 100*time.Millisecond {
			interval = n
		}
	}
	consecutiveErrs := 0
	for {
		if ctx.Err() != nil {
			// 图节点取消/超时：通知 webapp 取消该回合，避免后台继续烧 token。
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = w.doJSON(cctx, http.MethodPost, "/internal/claude-agent-sessions/turns/"+url.PathEscape(turnID)+"/cancel", map[string]any{}, nil)
			cancel()
			return "", ctx.Err()
		}
		var view webappTurnResp
		err := w.doJSON(ctx, http.MethodGet, "/internal/claude-agent-sessions/turns/"+url.PathEscape(turnID), nil, &view)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			consecutiveErrs++
			if consecutiveErrs >= 5 {
				return "", fmt.Errorf("webapp_session_turn_poll_failed: %w", err)
			}
		} else {
			consecutiveErrs = 0
			status := strings.ToLower(strings.TrimSpace(view.Status))
			switch status {
			case "succeeded", "completed":
				return view.Reply, nil
			case "failed":
				msg := strings.TrimSpace(view.Error)
				if msg == "" {
					msg = strings.TrimSpace(view.Reply)
				}
				if msg == "" {
					msg = "unknown error"
				}
				return view.Reply, fmt.Errorf("webapp session run failed: %s", msg)
			case "cancelled":
				return "", fmt.Errorf("%w: turn_id=%s", ErrRunCancelled, turnID)
			}
		}
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = w.doJSON(cctx, http.MethodPost, "/internal/claude-agent-sessions/turns/"+url.PathEscape(turnID)+"/cancel", map[string]any{}, nil)
			cancel()
			return "", ctx.Err()
		case <-t.C:
		}
	}
}

func (w *WebappExecutor) Tokens(_ context.Context, _ string) (*Usage, error) {
	// webapp 会话的 token 口径由 RC 会话状态维护；图侧暂不伪造，明确报未知。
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
