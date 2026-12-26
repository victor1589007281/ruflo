// Package computeruse implements claude-go's native computer-use tool family.
//
// The tools are thin clients over the cu-runtime HTTP API (cu-stack contract v1):
// every call becomes POST /v1/sessions/{sid}/tool with an agent bearer token.
// Screenshots returned by cu-runtime are validated and placed in
// tool.ToolResult.Images as types.MediaSource{Type:"base64", ...}; ToolResult.Content
// carries only compact JSON (never base64 image data).
//
// The former in-process ScreenCapture/MouseAction/KeyboardAction tools (which
// shelled out to grim/scrot/xdotool and embedded base64 PNG in Content) were
// removed: they bypassed the R0-R3 risk gate and their base64 payloads were
// truncated by the 24k tool-result limit before reaching the model.
package computeruse

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

const (
	// DefaultRuntimeURL is the default cu-runtime address when CU_RUNTIME_URL is unset.
	DefaultRuntimeURL = "http://127.0.0.1:18490"

	defaultSource      = "claude-go"
	defaultTimeout     = 60 * time.Second
	defaultTokenRelDir = ".config/cu-runtime"
	defaultTokenRel    = "agent.token"

	// maxContentBytes keeps ToolResult.Content well below the 8KB target in the
	// plan (and far below the engine's 24k truncation limit). Larger payloads are
	// replaced by a valid compact JSON envelope carrying a preview.
	maxContentBytes = 8000
	// maxResponseBytes bounds how much of a runtime HTTP response we will buffer.
	maxResponseBytes = 16 << 20
	// maxImageBytes mirrors pkg/tool/builtin/fileread.go: Anthropic's image block
	// limit is 5MB; keep a 1MB margin.
	maxImageBytes = 4 << 20
	// maxImages bounds how many images a single tool result may carry.
	maxImages = 4

	maxErrorSnippetRunes = 200
	maxTokenBytes        = 4096
)

var (
	sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

	// dataURIPattern strips inline image data URIs that should never appear in Content.
	// It intentionally excludes whitespace so trailing prose after a data URI is not
	// swallowed; whitespace-wrapped payloads known to the response are removed by the
	// exact imageData matches instead.
	dataURIPattern = regexp.MustCompile(`data:image/[A-Za-z0-9.+-]+;base64,[A-Za-z0-9+/=]+`)
	// longBase64Pattern catches accidental raw image payloads in text/structured
	// fields (JPEG base64 is hundreds of KB, so 512 chars is a safe floor).
	longBase64Pattern = regexp.MustCompile(`[A-Za-z0-9+/]{512,}={0,2}`)
	// bearerPattern redacts credentials echoed back by an upstream error. The
	// 16-char floor keeps ordinary prose such as "the bearer token" intact while
	// still catching real random credentials; the configured token itself is
	// always redacted exactly regardless of length.
	bearerPattern = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{16,}`)
)

// Options configures a cu-runtime client. Zero values resolve from the
// environment at call time (see README.md):
//
//	CU_RUNTIME_URL          default http://127.0.0.1:18490
//	CU_RUNTIME_AGENT_TOKEN  preferred token (falls back to CU_RUNTIME_TOKEN,
//	                        then ~/.config/cu-runtime/agent.token)
//	CU_SESSION_ID           default session id (per-call session_id overrides)
type Options struct {
	// RuntimeURL overrides CU_RUNTIME_URL.
	RuntimeURL string
	// Token overrides the env/token-file resolution (useful for tests).
	Token string
	// TokenFile overrides the default ~/.config/cu-runtime/agent.token path.
	// Env tokens still take precedence unless Token is set.
	TokenFile string
	// SessionID overrides CU_SESSION_ID as the default session.
	SessionID string
	// Source is recorded in the runtime ledger ("claude-go" by default).
	Source string
	// Timeout is the per-request timeout. 0 means defaultTimeout; a negative
	// value disables the additional timeout and relies on ctx only.
	Timeout time.Duration
	// HTTPClient overrides the internal HTTP client (tests; the internal client
	// bypasses proxies for loopback and refuses redirects).
	HTTPClient *http.Client
	// Getenv and UserHomeDir are test seams; nil uses os.Getenv / os.UserHomeDir.
	Getenv      func(string) string
	UserHomeDir func() (string, error)
}

// Client talks to cu-runtime's unified /tool endpoint.
type Client struct {
	opts       Options
	httpClient *http.Client
}

// NewClient constructs a client. It performs no I/O and reads no token files at
// construction time.
func NewClient(opts Options) *Client {
	hc := opts.HTTPClient
	if hc == nil {
		hc = newDefaultHTTPClient()
	}
	return &Client{opts: opts, httpClient: hc}
}

func newDefaultHTTPClient() *http.Client {
	var tr *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = dt.Clone()
	} else {
		tr = &http.Transport{}
	}
	// cu-runtime is a loopback service; a stale HTTP_PROXY env must not hijack
	// 127.0.0.1/localhost requests. Non-loopback URLs keep env proxy behavior.
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		host := strings.ToLower(req.URL.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".localhost") {
			return nil, nil
		}
		return http.ProxyFromEnvironment(req)
	}
	return &http.Client{
		Transport: tr,
		// Never follow redirects: a redirect could leak the bearer token or
		// silently retarget the runtime call.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *Client) getenv(key string) string {
	if c.opts.Getenv != nil {
		return c.opts.Getenv(key)
	}
	return os.Getenv(key)
}

func (c *Client) userHomeDir() (string, error) {
	if c.opts.UserHomeDir != nil {
		return c.opts.UserHomeDir()
	}
	return os.UserHomeDir()
}

func (c *Client) source() string {
	if s := strings.TrimSpace(c.opts.Source); s != "" {
		return s
	}
	return defaultSource
}

// codedError is an error that maps directly to a ToolResult error envelope.
type codedError struct {
	code    string
	message string
	status  int
	details json.RawMessage
}

func (e *codedError) Error() string { return e.message }

func newErr(code, message string) *codedError {
	return &codedError{code: code, message: message}
}

func newStatusErr(code, message string, status int) *codedError {
	return &codedError{code: code, message: message, status: status}
}

// resolveRuntimeURL returns (normalized base URL, safe display URL, error).
func (c *Client) resolveRuntimeURL() (string, string, *codedError) {
	raw := strings.TrimSpace(c.opts.RuntimeURL)
	if raw == "" {
		raw = strings.TrimSpace(c.getenv("CU_RUNTIME_URL"))
	}
	if raw == "" {
		raw = DefaultRuntimeURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", "", newErr("runtime_url_invalid",
			"invalid cu-runtime URL: CU_RUNTIME_URL must be an absolute http:// or https:// URL with a host")
	}
	if u.User != nil {
		return "", "", newErr("runtime_url_invalid",
			"invalid cu-runtime URL: credentials in CU_RUNTIME_URL are not supported; use a token env/file instead")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", "", newErr("runtime_url_invalid",
			"invalid cu-runtime URL: query strings and fragments are not supported")
	}
	base := strings.TrimRight(u.String(), "/")
	display := u.Scheme + "://" + u.Host
	return base, display, nil
}

// resolveSessionID applies precedence: per-call argument > Options.SessionID >
// CU_SESSION_ID env.
func (c *Client) resolveSessionID(perCall string) (string, *codedError) {
	sid := strings.TrimSpace(perCall)
	if sid == "" {
		sid = strings.TrimSpace(c.opts.SessionID)
	}
	if sid == "" {
		sid = strings.TrimSpace(c.getenv("CU_SESSION_ID"))
	}
	if sid == "" {
		return "", newErr("session_id_required",
			"session_id is required: pass the optional session_id argument or set CU_SESSION_ID")
	}
	if !sessionIDPattern.MatchString(sid) {
		return "", newErr("session_id_invalid",
			fmt.Sprintf("invalid session_id %q: must match ^[A-Za-z0-9_-]{1,64}$", truncateRunes(sid, 80)))
	}
	return sid, nil
}

// resolveToken applies precedence: Options.Token > CU_RUNTIME_AGENT_TOKEN >
// CU_RUNTIME_TOKEN > token file (~/.config/cu-runtime/agent.token).
func (c *Client) resolveToken() (string, *codedError) {
	if t := strings.TrimSpace(c.opts.Token); t != "" {
		return normalizeToken(t)
	}
	if t := strings.TrimSpace(c.getenv("CU_RUNTIME_AGENT_TOKEN")); t != "" {
		return normalizeToken(t)
	}
	if t := strings.TrimSpace(c.getenv("CU_RUNTIME_TOKEN")); t != "" {
		return normalizeToken(t)
	}
	path := strings.TrimSpace(c.opts.TokenFile)
	if path == "" {
		home, err := c.userHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", newErr("runtime_token_missing",
				"agent token is not configured: set CU_RUNTIME_AGENT_TOKEN (or CU_RUNTIME_TOKEN) or create ~/.config/cu-runtime/agent.token")
		}
		path = filepath.Join(home, defaultTokenRelDir, defaultTokenRel)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", newErr("runtime_token_missing",
				fmt.Sprintf("agent token is not configured: CU_RUNTIME_AGENT_TOKEN/CU_RUNTIME_TOKEN are unset and token file %s does not exist", path))
		}
		return "", newErr("runtime_token_missing",
			fmt.Sprintf("cannot read agent token file %s: %v", path, err))
	}
	t := strings.TrimSpace(string(data))
	if t == "" {
		return "", newErr("runtime_token_missing",
			fmt.Sprintf("agent token file %s is empty", path))
	}
	return normalizeToken(t)
}

// normalizeToken strips an accidental "Bearer " prefix and rejects characters
// that are invalid in an Authorization header (also keeps tokens JSON-safe for
// redaction in error text).
func normalizeToken(raw string) (string, *codedError) {
	t := strings.TrimSpace(raw)
	if len(t) >= 7 && strings.EqualFold(t[:7], "bearer ") {
		t = strings.TrimSpace(t[7:])
	}
	if t == "" {
		return "", newErr("runtime_token_missing", "agent token is empty")
	}
	if len(t) > maxTokenBytes {
		return "", newErr("runtime_token_invalid", "agent token is too long")
	}
	for i := 0; i < len(t); i++ {
		b := t[i]
		if b < 0x21 || b > 0x7e || b == '"' || b == '\\' {
			return "", newErr("runtime_token_invalid",
				"agent token contains invalid characters (expected a single-line bearer token)")
		}
	}
	return t, nil
}

type toolRequest struct {
	Tool      string                     `json:"tool"`
	Arguments map[string]json.RawMessage `json:"arguments"`
	Source    string                     `json:"source,omitempty"`
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type imageBlock struct {
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

// Invoke executes one unified runtime tool call and maps the response to a
// tool.ToolResult. It never returns a Go error: configuration, transport and
// protocol failures become clear, non-secret IsError results.
//
// runtimeTool is the /tool tool name: observe|action|find|delegate|task_status|stop.
// sessionOverride is the per-call session_id argument (may be empty).
func (c *Client) Invoke(ctx context.Context, sessionOverride, runtimeTool string, arguments map[string]json.RawMessage) *tool.ToolResult {
	if ctx == nil {
		ctx = context.Background()
	}
	baseURL, displayURL, cerr := c.resolveRuntimeURL()
	if cerr != nil {
		return errResult(cerr, "", nil)
	}
	sid, cerr := c.resolveSessionID(sessionOverride)
	if cerr != nil {
		return errResult(cerr, "", nil)
	}
	token, cerr := c.resolveToken()
	if cerr != nil {
		return errResult(cerr, "", nil)
	}
	if arguments == nil {
		arguments = map[string]json.RawMessage{}
	}
	payload, err := json.Marshal(toolRequest{
		Tool:      runtimeTool,
		Arguments: arguments,
		Source:    c.source(),
	})
	if err != nil {
		return errResult(newErr("invalid_arguments", "cannot encode tool arguments: "+err.Error()), token, nil)
	}

	endpoint := baseURL + "/v1/sessions/" + url.PathEscape(sid) + "/tool"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return errResult(newErr("runtime_unavailable", "cannot build cu-runtime request: "+err.Error()), token, nil)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "claude-go-computeruse/1")

	callCtx := ctx
	if timeout := c.opts.Timeout; timeout != 0 {
		if timeout > 0 {
			var cancel context.CancelFunc
			callCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
	} else {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
	}
	req = req.WithContext(callCtx)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		return c.transportErrorResult(err, callCtx.Err(), displayURL, sid, token)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return errResult(newStatusErr("runtime_read_error",
			"failed reading cu-runtime response: "+err.Error(), resp.StatusCode), token, nil)
	}
	if len(raw) > maxResponseBytes {
		return errResult(newStatusErr("runtime_response_too_large",
			fmt.Sprintf("cu-runtime response exceeded %d bytes", maxResponseBytes), resp.StatusCode), token, nil)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return mapHTTPError(resp.StatusCode, resp.Status, raw, token)
	}
	return decodeToolResponse(resp.StatusCode, raw, token)
}

func (c *Client) transportErrorResult(err, ctxErr error, displayURL, sessionID, token string) *tool.ToolResult {
	clean := scrubSensitiveText(err.Error(), token, nil)
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctxErr, context.DeadlineExceeded):
		return errResult(newErr("runtime_timeout",
			fmt.Sprintf("cu-runtime request timed out (session %s): %s", sessionID, clean)), token, nil)
	case errors.Is(err, context.Canceled) || errors.Is(ctxErr, context.Canceled):
		return errResult(newErr("request_cancelled",
			fmt.Sprintf("cu-runtime request cancelled (session %s)", sessionID)), token, nil)
	default:
		return errResult(newErr("runtime_unavailable",
			fmt.Sprintf("cu-runtime unavailable at %s (session %s): %s", displayURL, sessionID, clean)), token, nil)
	}
}

func defaultErrorCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusConflict:
		return "conflict"
	case http.StatusLocked:
		return "session_paused"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusNotImplemented:
		return "unsupported"
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "runtime_unavailable"
	}
	switch {
	case status >= 300 && status < 400:
		return "runtime_redirect"
	case status >= 500:
		return "runtime_internal"
	default:
		return "runtime_http_error"
	}
}

func defaultErrorMessage(status int, statusText string) string {
	switch status {
	case http.StatusUnauthorized:
		return "cu-runtime rejected the bearer token (HTTP 401); check CU_RUNTIME_AGENT_TOKEN / CU_RUNTIME_TOKEN"
	case http.StatusForbidden:
		return "cu-runtime denied this request (HTTP 403); the token lacks permission for this operation"
	case http.StatusNotFound:
		return "cu-runtime session or endpoint not found (HTTP 404)"
	case http.StatusConflict:
		return "cu-runtime conflict (HTTP 409)"
	case http.StatusLocked:
		return "session is paused or stopped (HTTP 423)"
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return fmt.Sprintf("cu-runtime is unavailable (HTTP %d)", status)
	}
	if status >= 300 && status < 400 {
		return fmt.Sprintf("cu-runtime returned an unexpected redirect (HTTP %d); refusing to follow to protect the bearer token", status)
	}
	if statusText != "" {
		return fmt.Sprintf("cu-runtime returned HTTP %d (%s)", status, statusText)
	}
	return fmt.Sprintf("cu-runtime returned HTTP %d", status)
}

type runtimeErrorEnvelope struct {
	Error struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Details json.RawMessage `json:"details"`
	} `json:"error"`
}

func mapHTTPError(status int, statusText string, body []byte, token string) *tool.ToolResult {
	code, msg := "", ""
	var details json.RawMessage
	var env runtimeErrorEnvelope
	if err := json.Unmarshal(bytes.TrimSpace(body), &env); err == nil {
		code = strings.TrimSpace(env.Error.Code)
		msg = strings.TrimSpace(env.Error.Message)
		details = env.Error.Details
	}
	if code == "" {
		code = defaultErrorCode(status)
	}
	if msg == "" {
		msg = defaultErrorMessage(status, statusText)
		if snip := bodySnippet(body, token); snip != "" {
			msg += ": " + snip
		}
	} else if status == http.StatusUnauthorized && !strings.Contains(strings.ToLower(msg), "cu_runtime_agent_token") {
		msg += "; check CU_RUNTIME_AGENT_TOKEN / CU_RUNTIME_TOKEN"
	}
	return errResult(&codedError{
		code:    code,
		message: msg,
		status:  status,
		details: details,
	}, token, nil)
}

func bodySnippet(body []byte, token string) string {
	s := strings.TrimSpace(string(body))
	if s == "" {
		return ""
	}
	s = scrubSensitiveText(s, token, nil)
	s = strings.Join(strings.Fields(s), " ")
	return truncateRunes(s, maxErrorSnippetRunes)
}

// decodeToolResponse converts a 2xx /tool body into a ToolResult. Primary shape
// is the contract's unified envelope; a defensive fallback handles raw node
// results (e.g. {jpeg_b64: ...}) so an older runtime wrapper still yields images.
func decodeToolResponse(status int, raw []byte, token string) *tool.ToolResult {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errResult(newStatusErr("runtime_bad_response", "cu-runtime returned an empty response body", status), token, nil)
	}
	if !json.Valid(trimmed) {
		snip := truncateRunes(scrubSensitiveText(strings.Join(strings.Fields(string(trimmed)), " "), token, nil), maxErrorSnippetRunes)
		return errResult(newStatusErr("runtime_bad_response",
			fmt.Sprintf("cu-runtime returned invalid JSON (HTTP %d): %s", status, snip), status), token, nil)
	}

	var top map[string]json.RawMessage
	isObject := json.Unmarshal(trimmed, &top) == nil && top != nil
	unified := false
	if isObject {
		_, hasContent := top["content"]
		_, hasImages := top["images"]
		_, hasStructured := top["structured"]
		unified = hasContent || hasImages || hasStructured
	}

	if unified {
		var env struct {
			Content    json.RawMessage `json:"content"`
			Images     json.RawMessage `json:"images"`
			Structured json.RawMessage `json:"structured"`
			IsError    *bool           `json:"is_error"`
		}
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return errResult(newStatusErr("runtime_bad_response",
				"cu-runtime returned malformed unified tool result: "+err.Error(), status), token, nil)
		}
		textBlocks, cerr := parseContentBlocks(env.Content)
		if cerr != nil {
			cerr.status = status
			return errResult(cerr, token, nil)
		}
		imgBlocks, cerr := parseImages(env.Images)
		if cerr != nil {
			cerr.status = status
			return errResult(cerr, token, nil)
		}
		if len(imgBlocks) == 0 && isObject {
			imgBlocks = append(imgBlocks, extractLegacyImages(top)...)
			if len(imgBlocks) == 0 && len(bytes.TrimSpace(env.Structured)) > 0 {
				var sm map[string]json.RawMessage
				if json.Unmarshal(env.Structured, &sm) == nil && sm != nil {
					imgBlocks = append(imgBlocks, extractLegacyImages(sm)...)
				}
			}
		}
		sources, scrubData, cerr := convertImages(imgBlocks)
		if cerr != nil {
			cerr.status = status
			return errResult(cerr, token, nil)
		}
		var texts []string
		for _, blk := range textBlocks {
			if blk.Type == "" || strings.EqualFold(blk.Type, "text") {
				if blk.Text != "" {
					texts = append(texts, blk.Text)
				}
			}
		}
		content := composeContent(strings.Join(texts, "\n"), env.Structured, token, scrubData)
		content = scrubAgainstImages(content, scrubData)
		content = capContent(content)
		isErr := env.IsError != nil && *env.IsError
		res := &tool.ToolResult{Content: content, IsError: isErr}
		if len(sources) > 0 {
			res.Images = sources
		}
		return res
	}

	// Defensive fallback for a non-unified body (e.g. raw node result or an
	// error object returned with HTTP 200).
	var legacyBlocks []imageBlock
	if isObject {
		legacyBlocks = extractLegacyImages(top)
	}
	sources, scrubData, cerr := convertImages(legacyBlocks)
	if cerr != nil {
		cerr.status = status
		return errResult(cerr, token, nil)
	}
	compacted, err := compactJSON(trimmed)
	if err != nil {
		compacted = trimmed
	}
	content := scrubSensitiveText(string(compacted), token, scrubData)
	if json.Valid(compacted) && !json.Valid([]byte(content)) {
		b, _ := json.Marshal(map[string]string{"message": content})
		content = string(b)
	}
	content = scrubAgainstImages(content, scrubData)
	content = capContent(content)

	isErr := false
	if isObject {
		if rawErr, ok := top["error"]; ok {
			if t := bytes.TrimSpace(rawErr); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
				isErr = true
			}
		}
		if rawBool, ok := top["is_error"]; ok {
			var b bool
			if json.Unmarshal(rawBool, &b) == nil && b {
				isErr = true
			}
		}
	}
	res := &tool.ToolResult{Content: content, IsError: isErr}
	if len(sources) > 0 {
		res.Images = sources
	}
	return res
}

func parseContentBlocks(raw json.RawMessage) ([]textBlock, *codedError) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	switch t[0] {
	case '"':
		var s string
		if err := json.Unmarshal(t, &s); err != nil {
			return nil, newErr("runtime_bad_response", "malformed content string in runtime response")
		}
		return []textBlock{{Type: "text", Text: s}}, nil
	case '[':
		var blocks []textBlock
		if err := json.Unmarshal(t, &blocks); err != nil {
			return nil, newErr("runtime_bad_response", "malformed content blocks in runtime response: "+err.Error())
		}
		return blocks, nil
	default:
		return nil, newErr("runtime_bad_response", "malformed content in runtime response: expected an array or string")
	}
}

func parseImages(raw json.RawMessage) ([]imageBlock, *codedError) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	switch t[0] {
	case '[':
		var imgs []imageBlock
		if err := json.Unmarshal(t, &imgs); err != nil {
			return nil, newErr("runtime_bad_response", "malformed images in runtime response: "+err.Error())
		}
		return imgs, nil
	case '{':
		var img imageBlock
		if err := json.Unmarshal(t, &img); err != nil {
			return nil, newErr("runtime_bad_response", "malformed image in runtime response: "+err.Error())
		}
		return []imageBlock{img}, nil
	default:
		return nil, newErr("runtime_bad_response", "malformed images in runtime response: expected an array")
	}
}

// extractLegacyImages pulls jpeg_b64 from raw node shapes (root, observation,
// result, frame). It is only used when the unified images list is empty.
func extractLegacyImages(obj map[string]json.RawMessage) []imageBlock {
	var out []imageBlock
	add := func(m map[string]json.RawMessage) {
		raw, ok := m["jpeg_b64"]
		if !ok {
			return
		}
		var data string
		if json.Unmarshal(raw, &data) != nil || strings.TrimSpace(data) == "" {
			return
		}
		mt := "image/jpeg"
		if mimeRaw, ok := m["mime"]; ok {
			var s string
			if json.Unmarshal(mimeRaw, &s) == nil && strings.TrimSpace(s) != "" {
				mt = s
			}
		}
		out = append(out, imageBlock{MediaType: mt, Data: data})
	}
	add(obj)
	for _, key := range []string{"observation", "result", "frame"} {
		sub, ok := obj[key]
		if !ok {
			continue
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(sub, &m) == nil && m != nil {
			add(m)
		}
	}
	return out
}

// convertImages validates runtime image blocks and converts them into
// types.MediaSource. It returns the normalized base64 strings to scrub from
// text content.
func convertImages(blocks []imageBlock) ([]types.MediaSource, []string, *codedError) {
	if len(blocks) == 0 {
		return nil, nil, nil
	}
	var sources []types.MediaSource
	var scrubData []string
	seen := map[string]bool{}
	for i, blk := range blocks {
		mediaType := strings.TrimSpace(blk.MediaType)
		if semi := strings.Index(mediaType, ";"); semi > 0 {
			mediaType = strings.TrimSpace(mediaType[:semi])
		}
		originalData := strings.TrimSpace(blk.Data)
		data := originalData
		if strings.HasPrefix(strings.ToLower(data), "data:") {
			if comma := strings.Index(data, ","); comma > 0 {
				meta := data[len("data:"):comma]
				if mediaType == "" {
					if semi := strings.Index(meta, ";"); semi > 0 {
						mediaType = strings.TrimSpace(meta[:semi])
					} else {
						mediaType = strings.TrimSpace(meta)
					}
				}
				data = data[comma+1:]
			}
		}
		data = strings.Join(strings.Fields(data), "")
		if data == "" {
			return nil, nil, newErr("runtime_bad_response",
				fmt.Sprintf("cu-runtime returned image[%d] with empty data", i))
		}
		raw, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			raw, err = base64.RawStdEncoding.DecodeString(data)
		}
		if err != nil {
			return nil, nil, newErr("runtime_bad_response",
				fmt.Sprintf("cu-runtime returned image[%d] with invalid base64 data", i))
		}
		if len(raw) == 0 {
			return nil, nil, newErr("runtime_bad_response",
				fmt.Sprintf("cu-runtime returned image[%d] with zero bytes", i))
		}
		if len(raw) > maxImageBytes {
			return nil, nil, newErr("image_too_large",
				fmt.Sprintf("cu-runtime image[%d] is %d bytes, exceeding the %d byte safety limit", i, len(raw), maxImageBytes))
		}
		if mediaType == "" {
			mediaType = "image/jpeg"
		}
		if strings.EqualFold(mediaType, "image/jpg") {
			mediaType = "image/jpeg"
		}
		if !strings.HasPrefix(strings.ToLower(mediaType), "image/") {
			return nil, nil, newErr("runtime_bad_response",
				fmt.Sprintf("cu-runtime returned image[%d] with unsupported media_type %q", i, mediaType))
		}
		b64 := base64.StdEncoding.EncodeToString(raw)
		if seen[b64] {
			continue
		}
		if len(sources) >= maxImages {
			return nil, nil, newErr("runtime_bad_response",
				fmt.Sprintf("cu-runtime returned more than %d images", maxImages))
		}
		seen[b64] = true
		sources = append(sources, types.MediaSource{
			Type:      "base64",
			MediaType: mediaType,
			Data:      b64,
		})
		if originalData != "" && originalData != data && originalData != b64 {
			scrubData = append(scrubData, originalData)
		}
		scrubData = append(scrubData, data, b64)
	}
	return sources, scrubData, nil
}

// errResult builds a compact JSON error ToolResult, redacting token/base64.
// The {"error":{code,message,...}} envelope is preserved even when runtime
// details or messages are oversized: details are dropped first (flagged with
// details_truncated), then the message is shortened, so models always see the
// error code rather than a generic content-cap envelope.
func errResult(cerr *codedError, token string, imageData []string) *tool.ToolResult {
	if cerr == nil {
		cerr = newErr("internal_error", "unknown computer-use error")
	}

	marshalErr := func(msg string, details any, detailsTruncated bool) (string, bool) {
		errObj := map[string]any{
			"code":    cerr.code,
			"message": msg,
		}
		if cerr.status > 0 {
			errObj["http_status"] = cerr.status
		}
		if details != nil {
			errObj["details"] = details
		}
		if detailsTruncated {
			errObj["details_truncated"] = true
		}
		b, err := json.Marshal(map[string]any{"error": errObj})
		if err != nil {
			return "", false
		}
		content := scrubSensitiveText(string(b), token, imageData)
		content = scrubAgainstImages(content, imageData)
		if !json.Valid([]byte(content)) {
			fbObj := map[string]any{
				"code":    cerr.code,
				"message": scrubSensitiveText(msg, token, imageData),
			}
			if cerr.status > 0 {
				fbObj["http_status"] = cerr.status
			}
			fb, _ := json.Marshal(map[string]any{"error": fbObj})
			content = string(fb)
		}
		return content, len(content) <= maxContentBytes
	}

	var parsedDetails any
	hasDetails := false
	if d := bytes.TrimSpace(cerr.details); len(d) > 0 && !bytes.Equal(d, []byte("null")) {
		if json.Unmarshal(d, &parsedDetails) == nil {
			hasDetails = true
		}
	}

	if content, ok := marshalErr(cerr.message, parsedDetails, false); ok {
		return &tool.ToolResult{Content: content, IsError: true}
	}
	if content, ok := marshalErr(cerr.message, nil, hasDetails); ok {
		return &tool.ToolResult{Content: content, IsError: true}
	}

	// The message itself is oversized: keep code/http_status and shorten the
	// message until the envelope fits.
	totalRunes := utf8.RuneCountInString(cerr.message)
	for maxRunes := totalRunes; ; {
		shrunk := truncateRunes(cerr.message, maxRunes)
		if maxRunes < totalRunes {
			shrunk += "…[truncated]"
		}
		if content, ok := marshalErr(shrunk, nil, hasDetails); ok {
			return &tool.ToolResult{Content: content, IsError: true}
		}
		if maxRunes == 0 {
			break
		}
		maxRunes = maxRunes * 3 / 4
		if maxRunes < 16 {
			maxRunes = 0
		}
	}

	// Should be unreachable: even an empty message fits, unless the code itself
	// is pathological. Keep a valid error envelope regardless.
	errObj := map[string]any{"code": truncateRunes(cerr.code, 128), "message": "error details truncated"}
	if cerr.status > 0 {
		errObj["http_status"] = cerr.status
	}
	if hasDetails {
		errObj["details_truncated"] = true
	}
	fb, _ := json.Marshal(map[string]any{"error": errObj})
	return &tool.ToolResult{Content: string(fb), IsError: true}
}

// composeContent normalizes runtime text + structured into one compact JSON
// string. Rules:
//   - text valid JSON + structured object: missing top-level structured keys are
//     merged into the object (so pending approval ids/risk reach the model even
//     if the text was a partial JSON object).
//   - human text + structured object: becomes {..., "message": text}.
//   - text only: JSON text is compacted; human text becomes {"message": text}.
func composeContent(text string, structured json.RawMessage, token string, imageData []string) string {
	text = strings.TrimSpace(scrubSensitiveText(text, token, imageData))

	var structuredRaw json.RawMessage
	if t := bytes.TrimSpace(structured); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
		cleaned := scrubSensitiveText(string(t), token, imageData)
		if json.Valid([]byte(cleaned)) {
			if compacted, err := compactJSON([]byte(cleaned)); err == nil {
				structuredRaw = compacted
			}
		}
	}
	hasStructured := len(structuredRaw) > 0

	if text == "" && !hasStructured {
		return "{}"
	}
	if text == "" {
		return string(structuredRaw)
	}

	if json.Valid([]byte(text)) {
		if hasStructured {
			var textObj, stObj map[string]json.RawMessage
			if json.Unmarshal([]byte(text), &textObj) == nil && textObj != nil &&
				json.Unmarshal(structuredRaw, &stObj) == nil && stObj != nil {
				for k, v := range stObj {
					if _, exists := textObj[k]; !exists {
						textObj[k] = v
					}
				}
				if b, err := json.Marshal(textObj); err == nil {
					return string(b)
				}
			}
			if b, err := json.Marshal(map[string]json.RawMessage{
				"content":    json.RawMessage(text),
				"structured": structuredRaw,
			}); err == nil {
				return string(b)
			}
		}
		if compacted, err := compactJSON([]byte(text)); err == nil {
			return string(compacted)
		}
		return text
	}

	// Human-readable summary text.
	if hasStructured {
		var stObj map[string]json.RawMessage
		if json.Unmarshal(structuredRaw, &stObj) == nil && stObj != nil {
			if _, ok := stObj["message"]; !ok {
				msg, _ := json.Marshal(text)
				stObj["message"] = msg
			}
			if b, err := json.Marshal(stObj); err == nil {
				return string(b)
			}
		}
		if b, err := json.Marshal(map[string]any{
			"message":    text,
			"structured": json.RawMessage(structuredRaw),
		}); err == nil {
			return string(b)
		}
	}
	b, _ := json.Marshal(map[string]string{"message": text})
	return string(b)
}

// scrubSensitiveText removes image payloads, the bearer token and any
// "Bearer xxx" echoes. Patterns never include JSON punctuation, so scrubbing a
// JSON document preserves its syntax.
func scrubSensitiveText(s, token string, imageData []string) string {
	for _, d := range imageData {
		if d != "" && strings.Contains(s, d) {
			s = strings.ReplaceAll(s, d, "[image]")
		}
	}
	s = dataURIPattern.ReplaceAllString(s, "[image]")
	s = longBase64Pattern.ReplaceAllString(s, "[base64-omitted]")
	if token != "" && strings.Contains(s, token) {
		s = strings.ReplaceAll(s, token, "[REDACTED]")
	}
	s = bearerPattern.ReplaceAllString(s, "Bearer [REDACTED]")
	return s
}

func scrubAgainstImages(content string, imageData []string) string {
	for _, d := range imageData {
		if d != "" && strings.Contains(content, d) {
			content = strings.ReplaceAll(content, d, "[image]")
		}
	}
	return content
}

// capContent keeps Content at or under maxContentBytes. Oversized JSON is
// replaced with a valid compact JSON envelope carrying a preview; it never
// truncates mid-JSON.
func capContent(s string) string {
	if len(s) <= maxContentBytes {
		return s
	}
	cut := maxContentBytes - 160
	if cut < maxContentBytes/2 {
		cut = maxContentBytes / 2
	}
	for cut > 0 {
		env, err := json.Marshal(struct {
			Truncated bool   `json:"truncated"`
			Reason    string `json:"reason"`
			Preview   string `json:"preview"`
		}{
			Truncated: true,
			Reason:    "content_cap",
			Preview:   truncateUTF8Bytes(s, cut),
		})
		if err == nil && len(env) <= maxContentBytes {
			return string(env)
		}
		next := cut - cut/8
		if next >= cut {
			break
		}
		cut = next
	}
	return `{"truncated":true,"reason":"content_cap"}`
}

func compactJSON(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, b); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func truncateUTF8Bytes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max])
}
