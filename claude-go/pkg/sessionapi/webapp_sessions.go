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
	"strings"
	"time"
)

// WebappSessionClient 调用 webapp 的 /internal/webapp-sessions 内部接口，
// 真正创建/投递 webapp 的 sessions 会话（区别于工位本地 bot_sess_ 会话）。
// baseURL/token 解析与 WebappExecutor 完全一致。
type WebappSessionClient struct {
	baseURL string
	token   string
	client  *http.Client
}

// NewWebappSessionClient 按默认环境变量解析 baseURL 与 service token。
func NewWebappSessionClient() *WebappSessionClient {
	return NewWebappSessionClientWith("", "", nil)
}

// NewWebappSessionClientWith 允许显式指定 baseURL/token/httpClient（baseURL/token 为空时回退环境变量解析）。
func NewWebappSessionClientWith(baseURL, token string, httpClient *http.Client) *WebappSessionClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultWebappBaseURL()
	}
	if strings.TrimSpace(token) == "" {
		token = webappServiceToken()
	}
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &WebappSessionClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		token:   strings.TrimSpace(token),
		client:  httpClient,
	}
}

// CreateWebappSessionInput 对应 POST /internal/webapp-sessions 请求体。
type CreateWebappSessionInput struct {
	Title         string `json:"title"`
	Prompt        string `json:"prompt"`
	Model         string `json:"model,omitempty"`
	Cwd           string `json:"cwd,omitempty"`
	RemoteBackend  string `json:"remoteBackend,omitempty"`
	PermMode       string `json:"permMode,omitempty"`
	ExecutionTrack string `json:"executionTrack,omitempty"`
	OwnerID        string `json:"ownerId,omitempty"`
}

// CreateWebappSessionResult 对应成功响应 {ok, sessionId, openUrl, title, model}。
type CreateWebappSessionResult struct {
	OK        bool   `json:"ok"`
	SessionID string `json:"sessionId"`
	OpenURL   string `json:"openUrl"`
	Title     string `json:"title"`
	Model     string `json:"model"`
	Error     string `json:"error,omitempty"`
	Message   string `json:"message,omitempty"`
}

func (c *WebappSessionClient) doJSON(ctx context.Context, method, path string, body any, out any, timeout time.Duration) error {
	if c == nil || strings.TrimSpace(c.token) == "" {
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
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, c.baseURL+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Webapp-Service-Token", c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.client.Do(req)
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
		Error   string `json:"error"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &eb)
	msg := eb.Message
	if msg == "" {
		msg = eb.Error
	}
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
	}
	if len(msg) > 1000 {
		msg = msg[:1000]
	}
	code := eb.Code
	if code == "" && eb.Error != eb.Message {
		code = eb.Error
	}
	return &webappHTTPError{status: res.StatusCode, code: code, msg: msg}
}

// CreateSession 创建真实 webapp 会话并提交首条任务指令。
func (c *WebappSessionClient) CreateSession(ctx context.Context, in CreateWebappSessionInput) (*CreateWebappSessionResult, error) {
	in.Cwd = MapCwdForWebapp(in.Cwd)
	var out CreateWebappSessionResult
	if err := c.doJSON(ctx, http.MethodPost, "/internal/webapp-sessions", in, &out, 60*time.Second); err != nil {
		return nil, err
	}
	if strings.TrimSpace(out.SessionID) == "" {
		return nil, errors.New("webapp_session_create_empty_id: webapp 未返回 sessionId")
	}
	if out.OpenURL == "" {
		out.OpenURL = "/session/" + out.SessionID
	}
	return &out, nil
}

// PostSessionMessage 向已存在的 webapp 会话投递一条用户消息（用于 nudge）。
func (c *WebappSessionClient) PostSessionMessage(ctx context.Context, sessionID, content string, turnKey ...string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return errors.New("webapp_session_message_empty_id: sessionID 不能为空")
	}
	body := map[string]any{"content": content}
	if len(turnKey) > 0 && strings.TrimSpace(turnKey[0]) != "" {
		body["turnKey"] = strings.TrimSpace(turnKey[0])
	}
	var out struct {
		OK      bool   `json:"ok"`
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/internal/webapp-sessions/"+url.PathEscape(sessionID)+"/messages", body, &out, 60*time.Second); err != nil {
		return err
	}
	if !out.OK {
		msg := out.Message
		if msg == "" {
			msg = out.Error
		}
		if msg == "" {
			msg = "webapp 返回 ok=false"
		}
		return fmt.Errorf("webapp_session_message_rejected: %s", msg)
	}
	return nil
}

// ClassifySessionsInput 对应 POST /internal/webapp-sessions/classify 请求体。
type ClassifySessionsInput struct {
	OwnerID            string   `json:"ownerId"`
	Scope              string   `json:"scope,omitempty"`
	SessionIds         []string `json:"sessionIds,omitempty"`
	DryRun             bool     `json:"dryRun"`
	AllowCreateFolders bool     `json:"allowCreateFolders"`
	MaxAssign          int      `json:"maxAssign,omitempty"`
}

// ClassifyAssignmentItem 是自动分类计划中的一条建议归类。
type ClassifyAssignmentItem struct {
	SessionID    string   `json:"sessionId"`
	Title        string   `json:"title"`
	FromFolderID *string  `json:"fromFolderId"`
	ToFolderID   string   `json:"toFolderId"`
	ToFolderName string   `json:"toFolderName"`
	IsNewFolder  bool     `json:"isNewFolder"`
	Score        float64  `json:"score"`
	Confidence   string   `json:"confidence"`
	MatchedTerms []string `json:"matchedTerms"`
	Reason       string   `json:"reason"`
}

// ClassifyUnassignedItem 是保留未分类的会话及其原因。
type ClassifyUnassignedItem struct {
	SessionID string  `json:"sessionId"`
	Title     string  `json:"title"`
	BestScore float64 `json:"bestScore"`
	Reason    string  `json:"reason"`
}

// ClassifyCreatedFolder 记录新建或复用的目录。
type ClassifyCreatedFolder struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	ID     string `json:"id"`
	Reused bool   `json:"reused"`
}

// ClassifyFolderSummary 按目标目录汇总已有/新增会话数。
type ClassifyFolderSummary struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	ExistingCount int    `json:"existingCount"`
	AddingCount   int    `json:"addingCount"`
}

// ClassifySessionsResult 对应自动分类成功响应。
type ClassifySessionsResult struct {
	OK                bool                     `json:"ok"`
	OwnerID           string                   `json:"ownerId,omitempty"`
	DryRun            bool                     `json:"dryRun"`
	Scope             string                   `json:"scope"`
	TotalCandidates   int                      `json:"totalCandidates"`
	ProposedCount     int                      `json:"proposedCount"`
	UnassignedCount   int                      `json:"unassignedCount"`
	AppliedCount      int                      `json:"appliedCount"`
	SkippedNotAllowed int                      `json:"skippedNotAllowedCount"`
	Proposed          []ClassifyAssignmentItem `json:"proposed"`
	Unassigned        []ClassifyUnassignedItem `json:"unassigned"`
	CreatedFolders    []ClassifyCreatedFolder  `json:"createdFolders"`
	FolderSummary     []ClassifyFolderSummary  `json:"folderSummary"`
	Error             string                   `json:"error,omitempty"`
	Message           string                   `json:"message,omitempty"`
}

// ClassifySessions 调用 webapp 内部接口按现有目录原型自动归类会话（只改 folder_id，不重启会话轨道）。
func (c *WebappSessionClient) ClassifySessions(ctx context.Context, in ClassifySessionsInput) (*ClassifySessionsResult, error) {
	if strings.TrimSpace(in.OwnerID) == "" {
		return nil, errors.New("webapp_classify_owner_missing: ownerId 不能为空")
	}
	if in.Scope != "all" {
		in.Scope = "unfiled"
	}
	var out ClassifySessionsResult
	if err := c.doJSON(ctx, http.MethodPost, "/internal/webapp-sessions/classify", in, &out, 90*time.Second); err != nil {
		return nil, err
	}
	if !out.OK {
		msg := out.Message
		if msg == "" {
			msg = out.Error
		}
		if msg == "" {
			msg = "webapp 返回 ok=false"
		}
		return nil, fmt.Errorf("webapp_classify_rejected: %s", msg)
	}
	return &out, nil
}
