package remotecontrol

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/tool"
)

// bridge.go — WP4 stdio MCP server（permission_prompt / ask_user_question）、
// rc-mcp-server CLI 入口与 detached native 使用的 HTTP Interactor。

const (
	bridgeDefaultDowntime      = 10 * time.Minute
	bridgeDefaultSliceReq      = 50 * time.Millisecond
	bridgeDefaultAskCancelText = "用户没有回答（超时或跳过），请自行决定或换个方向继续。"
)

// mcpToolKind 按裸名或最后一个 "__" 后缀识别工具名（兼容 permission_prompt /
// rc__permission_prompt / mcp__rc__permission_prompt 等），返回 "permission"|"ask"|""。
func mcpToolKind(name string) string {
	suffix := name
	if idx := strings.LastIndex(name, "__"); idx >= 0 {
		suffix = name[idx+2:]
	}
	switch suffix {
	case "permission_prompt":
		return "permission"
	case "ask_user_question":
		return "ask"
	}
	return ""
}

// bridgeNewUUID 用标准库 crypto/rand 生成 RFC4122 v4 UUID（零外部依赖）。
func bridgeNewUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 极端熵源失败兜底：纳秒时间戳 + 进程内计数仍保证非空唯一性。
		return fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func bridgeNormalizeBase(raw string) string {
	b := strings.TrimRight(strings.TrimSpace(raw), "/")
	b = strings.TrimSuffix(b, "/internal/rc")
	return strings.TrimRight(b, "/")
}

func bridgeDefaultDowntimeBudget(explicit time.Duration) time.Duration {
	if explicit > 0 {
		return explicit
	}
	if env := strings.TrimSpace(os.Getenv("RC_DOWNTIME_RETRY_MS")); env != "" {
		if ms, err := strconv.ParseInt(env, 10, 64); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return bridgeDefaultDowntime
}

// bridgeSleep 可被 ctx 取消的 sleep；返回 false 表示 ctx 已取消。
func bridgeSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// bridgeTokenSource 管理 bridge token（优先显式 token，否则 TokenFile；401 时支持重读轮换）。
type bridgeTokenSource struct {
	mu        sync.Mutex
	token     string
	tokenFile string
}

func newBridgeTokenSource(bridgeToken, tokenFile string) *bridgeTokenSource {
	ts := &bridgeTokenSource{token: strings.TrimSpace(bridgeToken), tokenFile: strings.TrimSpace(tokenFile)}
	if ts.token == "" && ts.tokenFile != "" {
		ts.reload()
	}
	return ts
}

func (t *bridgeTokenSource) get() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.token
}

func (t *bridgeTokenSource) reload() string {
	if t.tokenFile != "" {
		if b, err := os.ReadFile(t.tokenFile); err == nil {
			s := strings.TrimSpace(string(b))
			if s != "" {
				t.mu.Lock()
				t.token = s
				t.mu.Unlock()
			}
		}
	}
	return t.get()
}

type bridgeLoopConfig struct {
	client         *http.Client
	baseURL        string
	sessionID      string
	tokens         *bridgeTokenSource
	slice          time.Duration
	permTimeout    time.Duration
	downtimeBudget time.Duration
	logf           func(string, ...any)
}

func (c *bridgeLoopConfig) log(format string, args ...any) {
	if c.logf != nil {
		c.logf(format, args...)
	}
}

// bridgeCallShared 是 permission 与 ask 共用的分片长轮询循环：
//   - 同一 requestId 跨 slice retry 保持不变，首次超时 deadline 绝不因 retry 重置；
//   - 连接层错误按 downtimeBudget 预算内退避重试，拿到任何 HTTP 响应即清零 downtime；
//   - downtime 超预算 / 总超时一律 fail-closed 返回 deny（绝不默认 allow）；
//   - ctx.Done() 立即返回 ctx.Err()。
func bridgeCallShared(
	ctx context.Context,
	cfg bridgeLoopConfig,
	endpointPath string,
	basePayload map[string]any,
	isAsk bool,
	timeoutMsg string,
) (BridgeVerdict, error) {
	if cfg.slice <= 0 {
		cfg.slice = DefaultBridgeSlice
	}
	if cfg.permTimeout <= 0 {
		cfg.permTimeout = DefaultPermTimeout
	}
	if cfg.downtimeBudget <= 0 {
		cfg.downtimeBudget = bridgeDefaultDowntimeBudget(0)
	}
	client := cfg.client
	if client == nil {
		client = &http.Client{}
	}

	url := bridgeNormalizeBase(cfg.baseURL) + endpointPath
	deadline := time.Now().Add(cfg.permTimeout)
	var downtimeStart time.Time
	connBackoff := 200 * time.Millisecond

	makeDeny := func(msg string, timeout bool) BridgeVerdict {
		msg = TruncateDenyMessage(msg)
		if msg == "" {
			msg = timeoutMsg
		}
		if isAsk {
			return BridgeVerdict{Behavior: "deny", Cancelled: true, Timeout: timeout, Message: msg}
		}
		return BridgeVerdict{Behavior: "deny", Timeout: timeout, Message: msg}
	}

	for {
		if err := ctx.Err(); err != nil {
			return BridgeVerdict{}, err
		}
		if !time.Now().Before(deadline) {
			return makeDeny(timeoutMsg, true), nil
		}

		body := make(map[string]any, len(basePayload)+2)
		for k, v := range basePayload {
			body[k] = v
		}
		body["sessionId"] = cfg.sessionID
		ms := cfg.slice.Milliseconds()
		if ms < 1 {
			ms = 1
		}
		body["sliceMs"] = ms
		rawBody, err := json.Marshal(body)
		if err != nil {
			return makeDeny("序列化审批请求失败，已拒绝执行", false), nil
		}

		reqTimeout := cfg.slice + 15*time.Second
		if rem := time.Until(deadline); rem+2*time.Second < reqTimeout && rem+2*time.Second > time.Second {
			reqTimeout = rem + 2*time.Second
		}
		reqCtx, cancel := context.WithTimeout(ctx, reqTimeout)
		req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(rawBody))
		if reqErr != nil {
			cancel()
			return makeDeny("构造桥请求失败，已拒绝执行", false), nil
		}
		req.Header.Set("Content-Type", "application/json")
		if tok := cfg.tokens.get(); tok != "" {
			req.Header.Set("x-rc-token", tok)
		}

		resp, doErr := client.Do(req)
		if doErr != nil {
			reqTimedOut := errors.Is(reqCtx.Err(), context.DeadlineExceeded)
			cancel()
			if ctx.Err() != nil {
				return BridgeVerdict{}, ctx.Err()
			}
			if reqTimedOut {
				// 本地分片计时器先到点（服务端 pending 仍在）：直接重开分片续问，不算宕机。
				cfg.log("bridge slice local timeout reslice requestId=%v", basePayload["requestId"])
				if !bridgeSleep(ctx, bridgeDefaultSliceReq) {
					return BridgeVerdict{}, ctx.Err()
				}
				continue
			}
			now := time.Now()
			if downtimeStart.IsZero() {
				downtimeStart = now
			}
			waited := now.Sub(downtimeStart)
			cfg.log("bridge conn error requestId=%v downtimeMs=%d", basePayload["requestId"], waited.Milliseconds())
			if waited > cfg.downtimeBudget {
				return makeDeny("权限桥连接已中断超过重试预算，已拒绝执行", false), nil
			}
			if !bridgeSleep(ctx, connBackoff) {
				return BridgeVerdict{}, ctx.Err()
			}
			if connBackoff < 2*time.Second {
				connBackoff *= 2
				if connBackoff > 2*time.Second {
					connBackoff = 2 * time.Second
				}
			}
			continue
		}

		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()
		cancel()

		// 拿到任何 HTTP 响应都证明后端在线，立即清零 downtime 预算。
		downtimeStart = time.Time{}
		connBackoff = 200 * time.Millisecond

		if readErr != nil {
			if ctx.Err() != nil {
				return BridgeVerdict{}, ctx.Err()
			}
			if !bridgeSleep(ctx, 300*time.Millisecond) {
				return BridgeVerdict{}, ctx.Err()
			}
			continue
		}

		if resp.StatusCode != http.StatusOK {
			cfg.log("bridge http status=%d requestId=%v", resp.StatusCode, basePayload["requestId"])
			if resp.StatusCode == http.StatusUnauthorized && cfg.tokens.tokenFile != "" {
				prev := cfg.tokens.get()
				nowTok := cfg.tokens.reload()
				if nowTok != "" && nowTok != prev {
					// token 轮换：拿到新 token 立即用同一 requestId 重试一次。
					continue
				}
			}
			if !bridgeSleep(ctx, 300*time.Millisecond) {
				return BridgeVerdict{}, ctx.Err()
			}
			continue
		}

		var v BridgeVerdict
		if err := json.Unmarshal(respBody, &v); err != nil {
			cfg.log("bridge bad verdict json requestId=%v", basePayload["requestId"])
			if !bridgeSleep(ctx, bridgeDefaultSliceReq) {
				return BridgeVerdict{}, ctx.Err()
			}
			continue
		}
		if v.Retry || v.Behavior == "retry" {
			if !bridgeSleep(ctx, bridgeDefaultSliceReq) {
				return BridgeVerdict{}, ctx.Err()
			}
			continue
		}

		if !isAsk {
			if v.Behavior == "allow" || v.Behavior == "deny" {
				return v, nil
			}
			// 未知 behavior 当作 retry 处理，受总 permTimeout 约束。
			if !bridgeSleep(ctx, bridgeDefaultSliceReq) {
				return BridgeVerdict{}, ctx.Err()
			}
			continue
		}

		// ask：answers/cancelled/allow/deny 均为终态。
		if v.Behavior == "allow" || v.Behavior == "deny" || v.Cancelled || len(v.Answers) > 0 {
			return v, nil
		}
		if !bridgeSleep(ctx, bridgeDefaultSliceReq) {
			return BridgeVerdict{}, ctx.Err()
		}
	}
}

func bridgeCallPermission(ctx context.Context, cfg bridgeLoopConfig, req ApprovalRequest, requestID string) (BridgeVerdict, error) {
	input := req.Input
	if len(input) == 0 || !json.Valid(input) {
		input = json.RawMessage("{}")
	}
	payload := map[string]any{
		"sessionId":   cfg.sessionID,
		"requestId":   requestID,
		"tool_name":   req.ToolName,
		"tool_use_id": req.ToolUseID,
		"input":       input,
	}
	if req.Reason != "" {
		payload["reason"] = req.Reason
	}
	return bridgeCallShared(ctx, cfg, "/internal/rc/permission", payload, false, pendingDefaultPermTimeMsg)
}

func bridgeCallAsk(ctx context.Context, cfg bridgeLoopConfig, req AskRequest, requestID string) (BridgeVerdict, error) {
	questions := req.Questions
	if len(questions) == 0 || !json.Valid(questions) {
		questions = json.RawMessage("[]")
	}
	payload := map[string]any{
		"sessionId":   cfg.sessionID,
		"requestId":   requestID,
		"tool_use_id": req.ToolUseID,
		"questions":   questions,
	}
	return bridgeCallShared(ctx, cfg, "/internal/rc/ask", payload, true, pendingDefaultAskTimeMsg)
}

// ---------------------------------------------------------------------------
// NewHTTPInteractor：detached native 子进程内嵌引擎的远端 Interactor
// ---------------------------------------------------------------------------

type bridgeHTTPInteractor struct {
	cfg bridgeLoopConfig
}

var _ tool.Interactor = (*bridgeHTTPInteractor)(nil)

// NewHTTPInteractor 供 detached native runner 在子进程内调用 serve 的内部桥。
func NewHTTPInteractor(bridgeURL, sessionID, token string) tool.Interactor {
	return &bridgeHTTPInteractor{
		cfg: bridgeLoopConfig{
			client:         &http.Client{},
			baseURL:        bridgeNormalizeBase(bridgeURL),
			sessionID:      sessionID,
			tokens:         newBridgeTokenSource(token, ""),
			slice:          DefaultBridgeSlice,
			permTimeout:    DefaultPermTimeout,
			downtimeBudget: bridgeDefaultDowntimeBudget(0),
		},
	}
}

func (h *bridgeHTTPInteractor) Approve(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	if req.ToolName == "" {
		return ApprovalDecision{Allow: false, Message: "缺少 tool_name，已按拒绝处理"}, ErrInvalidInput
	}
	rid := req.RequestID
	if rid == "" {
		rid = bridgeNewUUID()
	}
	v, err := bridgeCallPermission(ctx, h.cfg, req, rid)
	if err != nil {
		return ApprovalDecision{Allow: false}, err
	}
	if v.Behavior == "allow" {
		return ApprovalDecision{Allow: true, UpdatedInput: v.UpdatedInput, Always: v.Always}, nil
	}
	msg := v.Message
	if msg == "" {
		if v.Timeout {
			msg = pendingDefaultPermTimeMsg
		} else {
			msg = pendingDefaultPermDenyMsg
		}
	}
	return ApprovalDecision{Allow: false, Message: TruncateDenyMessage(msg)}, nil
}

func (h *bridgeHTTPInteractor) Ask(ctx context.Context, req AskRequest) (AskDecision, error) {
	rid := req.RequestID
	if rid == "" {
		rid = bridgeNewUUID()
	}
	v, err := bridgeCallAsk(ctx, h.cfg, req, rid)
	if err != nil {
		return AskDecision{Cancelled: true, Message: pendingDefaultAskCancMsg}, err
	}
	if !v.Cancelled && v.Behavior != "deny" && (len(v.Answers) > 0 || v.Behavior == "allow") {
		ans := v.Answers
		if len(ans) == 0 {
			ans = json.RawMessage("[]")
		}
		return AskDecision{Answers: ans}, nil
	}
	msg := v.Message
	if msg == "" {
		if v.Timeout {
			msg = pendingDefaultAskTimeMsg
		} else {
			msg = pendingDefaultAskCancMsg
		}
	}
	return AskDecision{Cancelled: true, Message: msg}, nil
}

// ---------------------------------------------------------------------------
// RunMCPStdio：stdio 按行 JSON-RPC 2.0 MCP server
// ---------------------------------------------------------------------------

type mcpStdioLogger struct {
	mu   sync.Mutex
	file *os.File
}

func (l *mcpStdioLogger) logf(format string, args ...any) {
	if l == nil || l.file == nil {
		return
	}
	line := fmt.Sprintf(format, args...)
	b := []byte(time.Now().UTC().Format(time.RFC3339Nano) + " " + line + "\n")
	l.mu.Lock()
	_, _ = l.file.Write(b)
	l.mu.Unlock()
}

func mcpResponseEnvelope(id json.RawMessage, result any) map[string]any {
	idVal := id
	if len(idVal) == 0 {
		idVal = json.RawMessage("null")
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      idVal,
		"result":  result,
	}
}

func mcpErrorEnvelope(id json.RawMessage, code int, msg string) map[string]any {
	idVal := id
	if len(idVal) == 0 {
		idVal = json.RawMessage("null")
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      idVal,
		"error":   map[string]any{"code": code, "message": msg},
	}
}

func mcpToolTextResult(text string, isError bool) map[string]any {
	// 严格契约：恰好一个 content text 块，绝不出现 structuredContent。
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": text},
		},
		"isError": isError,
	}
}

func mcpToolSpecs() []map[string]any {
	return []map[string]any{
		{
			"name":        "permission_prompt",
			"description": "Ask the user whether a specific tool call is allowed, and wait for their remote decision.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"tool_name":   map[string]any{"type": "string", "description": "the tool claude wants to run, e.g. Bash"},
					"input":       map[string]any{"type": "object", "description": "the arguments for that tool"},
					"tool_use_id": map[string]any{"type": "string", "description": "correlates with the tool_use block in the stream"},
				},
				"required": []string{"tool_name"},
			},
		},
		{
			"name":        "ask_user_question",
			"description": "Ask the user one or more multiple-choice questions when you genuinely need a human decision, and wait for their answers. In this headless session the built-in AskUserQuestion tool is unavailable, so use THIS tool instead whenever you would have used it.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"questions": map[string]any{
						"type":        "array",
						"description": "the questions to ask",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"question":    map[string]any{"type": "string", "description": "the question, ending with a question mark"},
								"header":      map[string]any{"type": "string", "description": "very short label"},
								"multiSelect": map[string]any{"type": "boolean", "description": "allow selecting more than one option"},
								"options": map[string]any{
									"type": "array",
									"items": map[string]any{
										"type": "object",
										"properties": map[string]any{
											"label":       map[string]any{"type": "string", "description": "the choice text"},
											"description": map[string]any{"type": "string", "description": "what this choice means"},
										},
										"required": []string{"label"},
									},
								},
							},
							"required": []string{"question", "options"},
						},
					},
				},
				"required": []string{"questions"},
			},
		},
	}
}

func RunMCPStdio(in io.Reader, out io.Writer, opts MCPServerOptions) error {
	permTimeout := opts.PermTimeout
	if permTimeout <= 0 {
		permTimeout = DefaultPermTimeout
	}
	slice := opts.Slice
	if slice <= 0 {
		slice = DefaultBridgeSlice
	}
	downtimeBudget := bridgeDefaultDowntimeBudget(opts.DowntimeBudget)
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{}
	}

	var logFile *os.File
	if opts.LogFile != "" {
		// 日志文件 0600，绝不写 stdout（stdout 只跑 MCP JSON-RPC 协议帧）。
		if f, err := os.OpenFile(opts.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600); err == nil {
			logFile = f
		}
	}
	logger := &mcpStdioLogger{file: logFile}
	if logFile != nil {
		defer logFile.Close()
	}
	defer client.CloseIdleConnections()

	cfg := bridgeLoopConfig{
		client:         client,
		baseURL:        bridgeNormalizeBase(opts.BridgeURL),
		sessionID:      opts.SessionID,
		tokens:         newBridgeTokenSource(opts.BridgeToken, opts.TokenFile),
		slice:          slice,
		permTimeout:    permTimeout,
		downtimeBudget: downtimeBudget,
		logf:           logger.logf,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var outMu sync.Mutex
	send := func(v map[string]any) {
		// stdin EOF 取消根 ctx 后不再向 stdout 写包，避免对端已不读 stdout 时写阻塞拖住退出。
		if ctx.Err() != nil {
			return
		}
		b, err := json.Marshal(v)
		if err != nil {
			return
		}
		b = append(b, '\n')
		outMu.Lock()
		_, _ = out.Write(b)
		outMu.Unlock()
	}

	logger.logf("rc-mcp-server start session=%s slice=%s", opts.SessionID, slice.String())

	var wg sync.WaitGroup
	handleCall := func(id json.RawMessage, params json.RawMessage) {
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		_ = json.Unmarshal(params, &p)
		var args map[string]json.RawMessage
		if len(p.Arguments) > 0 {
			_ = json.Unmarshal(p.Arguments, &args)
		}

		switch mcpToolKind(p.Name) {
		case "permission":
			toolName := stringFieldRaw(args, "tool_name", "toolName")
			toolUseID := stringFieldRaw(args, "tool_use_id", "toolUseId")
			if toolName == "" {
				send(mcpResponseEnvelope(id, mcpToolTextResult("缺少 tool_name 参数", true)))
				return
			}
			input := args["input"]
			if len(input) == 0 || !json.Valid(input) {
				input = json.RawMessage("{}")
			}
			rid := stringFieldRaw(args, "requestId", "request_id")
			if rid == "" {
				rid = bridgeNewUUID()
			}
			v, err := bridgeCallPermission(ctx, cfg, ApprovalRequest{
				RequestID: rid,
				SessionID: opts.SessionID,
				ToolUseID: toolUseID,
				ToolName:  toolName,
				Input:     input,
				CreatedAt: time.Now(),
			}, rid)

			var body map[string]any
			switch {
			case err != nil:
				// ctx 取消（例如 stdin EOF 或 Claude 关闭 MCP server）：返回 deny 文本不报错。
				body = map[string]any{"behavior": "deny", "message": pendingDefaultPermCancMsg}
			case v.Behavior == "allow":
				body = map[string]any{"behavior": "allow"}
				if len(v.UpdatedInput) > 0 && json.Valid(v.UpdatedInput) {
					body["updatedInput"] = v.UpdatedInput
				}
				up := v.UpdatedPermissions
				if len(up) == 0 && v.Always && toolName != "" {
					up = pendingBuildAddRules(toolName)
				}
				if len(up) > 0 && json.Valid(up) && string(bytes.TrimSpace(up)) != "null" {
					body["updatedPermissions"] = up
				}
			default:
				msg := v.Message
				if msg == "" {
					if v.Timeout {
						msg = pendingDefaultPermTimeMsg
					} else {
						msg = pendingDefaultPermDenyMsg
					}
				}
				msg = TruncateDenyMessage(msg)
				body = map[string]any{"behavior": "deny", "message": msg}
			}
			textBytes, _ := json.Marshal(body)
			logger.logf("permission verdict requestId=%s behavior=%v err=%v", shortIDForLog(rid), body["behavior"], err != nil)
			send(mcpResponseEnvelope(id, mcpToolTextResult(string(textBytes), false)))

		case "ask":
			questions := args["questions"]
			if len(questions) == 0 || !json.Valid(questions) {
				send(mcpResponseEnvelope(id, mcpToolTextResult("缺少 questions 参数", true)))
				return
			}
			toolUseID := stringFieldRaw(args, "tool_use_id", "toolUseId")
			rid := stringFieldRaw(args, "requestId", "request_id")
			if rid == "" {
				rid = bridgeNewUUID()
			}
			v, err := bridgeCallAsk(ctx, cfg, AskRequest{
				RequestID: rid,
				SessionID: opts.SessionID,
				ToolUseID: toolUseID,
				Questions: questions,
				CreatedAt: time.Now(),
			}, rid)

			var body map[string]any
			switch {
			case err != nil:
				msg := pendingDefaultAskCancMsg
				if ctx.Err() == nil {
					msg = "提问链路暂不可用，已取消本次提问"
				}
				body = map[string]any{"cancelled": true, "message": msg}
			case v.Cancelled || v.Behavior == "deny" || v.Timeout:
				msg := v.Message
				if msg == "" || (v.Timeout && msg == pendingDefaultAskTimeMsg) {
					msg = bridgeDefaultAskCancelText
				}
				body = map[string]any{"cancelled": true, "message": TruncateDenyMessage(msg)}
			default:
				// Claude Code 期望 answers 为数组：数组原样嵌入，非数组包成单元素数组，空给 []。
				ans := bytes.TrimSpace(v.Answers)
				if len(ans) == 0 {
					body = map[string]any{"answers": []any{}}
				} else if ans[0] == '[' {
					body = map[string]any{"answers": v.Answers}
				} else {
					body = map[string]any{"answers": []json.RawMessage{v.Answers}}
				}
			}
			textBytes, _ := json.Marshal(body)
			logger.logf("ask verdict requestId=%s cancelled=%v err=%v", shortIDForLog(rid), body["cancelled"], err != nil)
			send(mcpResponseEnvelope(id, mcpToolTextResult(string(textBytes), false)))

		default:
			send(mcpResponseEnvelope(id, mcpToolTextResult(fmt.Sprintf("未知的工具: %s", p.Name), true)))
		}
	}

	reader := bufio.NewReaderSize(in, 64*1024)
	var readErr error
	for {
		line, rerr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if uerr := json.Unmarshal(trimmed, &msg); uerr != nil {
				send(mcpErrorEnvelope(nil, -32700, "Parse error"))
			} else if len(msg.ID) == 0 || strings.HasPrefix(msg.Method, "notifications/") {
				// notification（无 id 或 notifications/*）：绝不回包。
			} else {
				switch msg.Method {
				case "initialize":
					send(mcpResponseEnvelope(msg.ID, map[string]any{
						"protocolVersion": "2024-11-05",
						"capabilities":    map[string]any{"tools": map[string]any{}},
						"serverInfo":      map[string]any{"name": "rc", "version": "1.0.0"},
					}))
				case "ping", "shutdown":
					send(mcpResponseEnvelope(msg.ID, map[string]any{}))
				case "tools/list":
					send(mcpResponseEnvelope(msg.ID, map[string]any{"tools": mcpToolSpecs()}))
				case "tools/call":
					idCopy := append(json.RawMessage(nil), msg.ID...)
					paramsCopy := append(json.RawMessage(nil), msg.Params...)
					wg.Add(1)
					go func() {
						defer wg.Done()
						handleCall(idCopy, paramsCopy)
					}()
				default:
					send(mcpErrorEnvelope(msg.ID, -32601, "Method not found"))
				}
			}
		}
		if rerr != nil {
			readErr = rerr
			break
		}
	}

	// stdin EOF / 关闭：取消根 ctx，让正在长轮询的 tools/call 立即退出并回收 goroutine。
	cancel()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}

	logger.logf("rc-mcp-server exit")
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return readErr
	}
	return nil
}

func stringFieldRaw(m map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || len(raw) == 0 {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return s
		}
	}
	return ""
}

func shortIDForLog(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// RunMCPServerCLI 是 `claude-go rc-mcp-server` 子命令入口（stdout 专用于 MCP 协议）。
func RunMCPServerCLI(args []string) int {
	if len(args) > 0 && args[0] == "rc-mcp-server" {
		args = args[1:]
	}
	fs := flag.NewFlagSet("rc-mcp-server", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	sessionID := fs.String("session", os.Getenv("RC_SESSION_ID"), "session ID")
	bridgeURL := fs.String("bridge-url", os.Getenv("RC_BRIDGE_URL"), "internal bridge base URL")
	bridgeToken := fs.String("bridge-token", os.Getenv("RC_BRIDGE_TOKEN"), "bridge token")
	tokenFile := fs.String("token-file", os.Getenv("RC_BRIDGE_TOKEN_FILE"), "bridge token file path")
	logPath := fs.String("log", os.Getenv("RC_MCP_LOG"), "log file path (0600)")
	permTimeoutMs := fs.Int64("perm-timeout-ms", 0, "permission total timeout in ms (optional)")
	sliceMs := fs.Int64("slice-ms", 0, "long-poll slice in ms (optional)")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *sessionID == "" || *bridgeURL == "" {
		_, _ = fmt.Fprintln(os.Stderr, "rc-mcp-server: --session and --bridge-url (or RC_SESSION_ID/RC_BRIDGE_URL) are required")
		return 2
	}
	if strings.TrimSpace(*bridgeToken) == "" && strings.TrimSpace(*tokenFile) == "" {
		_, _ = fmt.Fprintln(os.Stderr, "rc-mcp-server: one of --token-file or --bridge-token (or env RC_BRIDGE_TOKEN_FILE/RC_BRIDGE_TOKEN) is required")
		return 2
	}

	err := RunMCPStdio(os.Stdin, os.Stdout, MCPServerOptions{
		SessionID:   *sessionID,
		BridgeURL:   *bridgeURL,
		BridgeToken: *bridgeToken,
		TokenFile:   *tokenFile,
		LogFile:     *logPath,
		PermTimeout: time.Duration(*permTimeoutMs) * time.Millisecond,
		Slice:       time.Duration(*sliceMs) * time.Millisecond,
	})
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "rc-mcp-server: exited with error")
		return 1
	}
	return 0
}
