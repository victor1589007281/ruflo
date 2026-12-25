package botapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

const mcpProtocolVersion = "2024-11-05"

type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpToolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpToolResult struct {
	Content           []mcpToolContent `json:"content"`
	StructuredContent any              `json:"structuredContent,omitempty"`
	IsError           bool             `json:"isError,omitempty"`
}

var mcpTools = []mcpToolSpec{
	{
		Name:        "bot_dispatch",
		Description: "派活给一个工位同事 bot（动物 bot），返回 subject 与 run 回执。若用户要新建真实 webapp 会话，请改用 webapp_session_create。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title":        map[string]any{"type": "string", "description": "任务短标题"},
				"prompt":       map[string]any{"type": "string", "description": "完整任务指令"},
				"species":      map[string]any{"type": "string", "description": "物种 dog|owl|fox|bee|squirrel|otter|octopus"},
				"name":         map[string]any{"type": "string"},
				"role":         map[string]any{"type": "string"},
				"modelAlias":   map[string]any{"type": "string"},
				"subjectKey":   map[string]any{"type": "string"},
				"subjectKind":  map[string]any{"type": "string", "enum": []string{"bot", "claude_session"}, "description": "默认 bot；claude_session 时若无有效 sessionId 会创建真实 webapp 会话"},
				"sessionId":    map[string]any{"type": "string", "description": "subjectKind=claude_session 时指向的既有会话 ID"},
				"cwd":          map[string]any{"type": "string", "description": "可选工作目录"},
				"irreversible": map[string]any{"type": "boolean"},
			},
			"required": []string{"title", "prompt"},
		},
	},
	{
		Name:        "webapp_session_create",
		Description: "真正创建一个新的 webapp 会话（webapp 会话列表可见，可通过 /session/<sessionId> 打开），并提交首条任务指令。用户要求『创建/新开一个 webapp 会话』时必须用本工具，不能用 bot_dispatch 冒充。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title":         map[string]any{"type": "string", "description": "会话标题（必填，≤200字）"},
				"prompt":        map[string]any{"type": "string", "description": "首条任务指令（必填，≤10000字）"},
				"model":         map[string]any{"type": "string", "description": "可选模型别名；留空用 webapp 默认模型"},
				"cwd":           map[string]any{"type": "string", "description": "可选工作目录，必须已存在"},
				"remoteBackend": map[string]any{"type": "string", "enum": []string{"local", "claude-go"}, "description": "默认 local"},
				"permMode":      map[string]any{"type": "string", "enum": []string{"default", "dontAsk", "bypass"}},
			},
			"required": []string{"title", "prompt"},
		},
	},
	{
		Name:        "bot_list_subjects",
		Description: "列出当前用户的桌面同事列表（key/名字/物种/7态状态/气泡/能力标记）。",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	},
	{
		Name:        "bot_list_items",
		Description: "列出当前用户的待办/拍板/审阅卡片，可通过 states 过滤（如 needs_you, snoozed, resolved）。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"states": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"state":  map[string]any{"type": "string"},
			},
		},
	},
	{
		Name:        "bot_nudge_subject",
		Description: "催办或插话给指定同事，返回真实 disposition（steered / supplement_queued / started_new_turn）。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"subjectKey": map[string]any{"type": "string"},
				"text":       map[string]any{"type": "string"},
				"mode":       map[string]any{"type": "string", "enum": []string{"steer", "supplement", "auto"}},
			},
			"required": []string{"subjectKey"},
		},
	},
	{
		Name:        "bot_answer_item",
		Description: "代表人类拍板某个待决 item（可带 optionId 或自由文本 text；不可逆项需 confirmToken）。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"itemId":       map[string]any{"type": "string"},
				"optionId":     map[string]any{"type": "string"},
				"text":         map[string]any{"type": "string"},
				"action":       map[string]any{"type": "string", "description": "approve 或 reject"},
				"confirmToken": map[string]any{"type": "string"},
				"version":      map[string]any{"type": "integer"},
			},
			"required": []string{"itemId"},
		},
	},
	{
		Name:        "bot_ask_colleague",
		Description: "向指定同事角色（subjectKey）追问或派发一次协作任务并同步等待终态，返回完整未截断的最终回复 reply、清洗后的 reportMarkdown、runId、sessionId 与 token 用量。同一 Super Bot 回合内对同一 subjectKey 最多追问 4 次。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"subjectKey": map[string]any{"type": "string", "description": "同事角色固定 subjectKey"},
				"message":    map[string]any{"type": "string", "description": "追问或任务指令内容"},
				"timeoutSec": map[string]any{"type": "integer", "description": "等待超时秒数，默认 900，上限 1800"},
				"maxTurns":   map[string]any{"type": "integer", "description": "可选最大轮数预算"},
				"maxTokens":  map[string]any{"type": "integer", "description": "可选最大 token 预算"},
			},
			"required": []string{"subjectKey", "message"},
		},
	},
	{
		Name:        "bot_get_colleague_reports",
		Description: "查询指定同事角色（subjectKey）的历史报告列表（含完整清洗 Markdown、摘要、结论状态与 token 用量），支持 since/until（RFC3339 或 YYYY-MM-DD）与 limit（默认 14，上限 50）。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"subjectKey": map[string]any{"type": "string", "description": "同事角色固定 subjectKey"},
				"since":      map[string]any{"type": "string", "description": "起始时间（RFC3339 或 YYYY-MM-DD，含当日）"},
				"until":      map[string]any{"type": "string", "description": "截止时间（RFC3339 或 YYYY-MM-DD，含当日）"},
				"limit":      map[string]any{"type": "integer", "description": "返回条数上限，默认 14，最大 50"},
			},
			"required": []string{"subjectKey"},
		},
	},
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	uid := userIDFromCtx(r.Context())

	// body 已被 HMAC 中间件恢复为 bytes.Reader；读出并再次恢复以保证可重读。
	trimmed, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(trimmed))
	if len(bytes.TrimSpace(trimmed)) == 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	trimmedSpace := bytes.TrimSpace(trimmed)
	if len(trimmedSpace) > 0 && trimmedSpace[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(trimmedSpace, &batch); err != nil {
			writeJSONStatus(w, http.StatusOK, mcpRPCResponse{JSONRPC: "2.0", ID: json.RawMessage(`null`), Error: &mcpRPCError{Code: -32700, Message: "Parse error"}})
			return
		}
		out := make([]mcpRPCResponse, 0, len(batch))
		for _, raw := range batch {
			if resp, ok := s.handleOneMCP(r, uid, raw); ok {
				out = append(out, resp)
			}
		}
		if len(out) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSONStatus(w, http.StatusOK, out)
		return
	}

	resp, ok := s.handleOneMCP(r, uid, trimmedSpace)
	if !ok {
		// 通知类请求（无 id 字段）：202 空 body。
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSONStatus(w, http.StatusOK, resp)
}

func (s *Server) handleOneMCP(r *http.Request, uid string, raw []byte) (mcpRPCResponse, bool) {
	var req mcpRPCRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return mcpRPCResponse{JSONRPC: "2.0", ID: json.RawMessage(`null`), Error: &mcpRPCError{Code: -32700, Message: "Parse error"}}, true
	}
	id := req.ID
	if len(id) == 0 {
		id = json.RawMessage(`null`)
	}

	// 通知（无 id）一律返回 202（由 handleMCP 输出空 body），但仍按需执行可识别的通知。
	if len(req.ID) == 0 {
		switch req.Method {
		case "initialize", "ping", "tools/list", "tools/call":
			// 无 id 的调用按 JSON-RPC 规范属于通知，不返回响应体。
		}
		return mcpRPCResponse{}, false
	}

	resp := mcpRPCResponse{JSONRPC: "2.0", ID: id}
	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "claude-go-bot-desk", "version": "1.0.0"},
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": mcpTools}
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
			resp.Error = &mcpRPCError{Code: -32602, Message: "Invalid params: name is required"}
			return resp, true
		}
		result, known := s.executeMCPTool(r, uid, params.Name, params.Arguments)
		if !known {
			resp.Error = &mcpRPCError{Code: -32601, Message: "Tool not found", Data: params.Name}
			return resp, true
		}
		resp.Result = result
	default:
		resp.Error = &mcpRPCError{Code: -32601, Message: "Method not found", Data: req.Method}
	}
	return resp, true
}

func (s *Server) executeMCPTool(r *http.Request, uid, name string, args json.RawMessage) (mcpToolResult, bool) {
	ctx := r.Context()
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}

	mkResult := func(v any, isErr bool) mcpToolResult {
		b, _ := json.Marshal(v)
		return mcpToolResult{
			Content:           []mcpToolContent{{Type: "text", Text: string(b)}},
			StructuredContent: v,
			IsError:           isErr,
		}
	}

	switch name {
	case "bot_dispatch":
		var in botcontract.DispatchRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return mkResult(map[string]any{"error": err.Error()}, true), true
		}
		if strings.TrimSpace(in.ModelAlias) != "" {
			in.ModelExplicit = true
		}
		res := s.executeAction(ctx, uid, botcontract.ActionRequest{
			ActionID: newID("mcp"),
			Kind:     "dispatch",
			Dispatch: &in,
		})
		return mkResult(res, !res.OK), true

	case "webapp_session_create":
		creator, ok := s.rt.(interface {
			CreateWebappSessionTool(ctx context.Context, userID string, args json.RawMessage) (map[string]any, error)
		})
		if !ok {
			return mkResult(map[string]any{"error": "当前运行时不支持 webapp_session_create"}, true), true
		}
		out, err := creator.CreateWebappSessionTool(ctx, uid, args)
		if err != nil {
			return mkResult(map[string]any{"error": err.Error()}, true), true
		}
		return mkResult(out, false), true

	case "bot_list_subjects":
		subs, err := s.store.ListSubjects(ctx, uid)
		if err != nil {
			return mkResult(map[string]any{"error": err.Error()}, true), true
		}
		if filterer, ok := s.rt.(interface {
			FilterMergedSubjects(context.Context, string, []botcontract.Subject) []botcontract.Subject
		}); ok {
			subs = filterer.FilterMergedSubjects(ctx, uid, subs)
		}
		if subs == nil {
			subs = []botcontract.Subject{}
		}
		return mkResult(map[string]any{"subjects": subs}, false), true

	case "bot_list_items":
		var in struct {
			States []string `json:"states"`
			State  string   `json:"state"`
		}
		_ = json.Unmarshal(args, &in)
		states := in.States
		if len(states) == 0 && in.State != "" {
			states = []string{in.State}
		}
		if len(states) == 0 {
			states = []string{botcontract.ItemStateNeedsYou}
		}
		items, err := s.store.ListItems(ctx, uid, states)
		if err != nil {
			return mkResult(map[string]any{"error": err.Error()}, true), true
		}
		if items == nil {
			items = []botcontract.BotItem{}
		}
		return mkResult(map[string]any{"items": items}, false), true

	case "bot_nudge_subject":
		var in struct {
			SubjectKey string `json:"subjectKey"`
			Text       string `json:"text"`
			Mode       string `json:"mode"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return mkResult(map[string]any{"error": err.Error()}, true), true
		}
		res := s.executeAction(ctx, uid, botcontract.ActionRequest{
			ActionID:   newID("mcp"),
			Kind:       "nudge",
			SubjectKey: in.SubjectKey,
			Text:       in.Text,
			Mode:       in.Mode,
		})
		return mkResult(res, !res.OK), true

	case "bot_answer_item":
		var in struct {
			ItemID       string `json:"itemId"`
			OptionID     string `json:"optionId"`
			Text         string `json:"text"`
			Action       string `json:"action"`
			ConfirmToken string `json:"confirmToken"`
			Version      *int64 `json:"version"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return mkResult(map[string]any{"error": err.Error()}, true), true
		}
		kind := "answer_option"
		if in.Action == "reject" {
			kind = "reject_item"
		} else if in.Action == "approve" || in.OptionID == "" {
			kind = "approve_item"
		}
		res := s.executeAction(ctx, uid, botcontract.ActionRequest{
			ActionID:     newID("mcp"),
			Kind:         kind,
			ItemID:       in.ItemID,
			OptionID:     in.OptionID,
			Text:         in.Text,
			ConfirmToken: in.ConfirmToken,
			Version:      in.Version,
		})
		return mkResult(res, !res.OK && !res.RequiresConfirm), true

	case "bot_ask_colleague":
		caller, ok := s.rt.(interface {
			AskColleagueTool(ctx context.Context, userID string, args json.RawMessage) (map[string]any, error)
		})
		if !ok {
			return mkResult(map[string]any{"ok": false, "error": "当前运行时不支持 bot_ask_colleague"}, true), true
		}
		out, err := caller.AskColleagueTool(ctx, uid, args)
		if err != nil {
			return mkResult(map[string]any{"ok": false, "error": err.Error()}, true), true
		}
		if out == nil {
			out = map[string]any{"ok": true}
		}
		return mkResult(out, false), true

	case "bot_get_colleague_reports":
		getter, ok := s.rt.(interface {
			GetColleagueReports(ctx context.Context, userID string, args json.RawMessage) (map[string]any, error)
		})
		if !ok {
			return mkResult(map[string]any{"ok": false, "error": "当前运行时不支持 bot_get_colleague_reports"}, true), true
		}
		out, err := getter.GetColleagueReports(ctx, uid, args)
		if err != nil {
			return mkResult(map[string]any{"ok": false, "error": err.Error()}, true), true
		}
		if out == nil {
			out = map[string]any{"ok": true, "reports": []any{}}
		}
		return mkResult(out, false), true
	}
	return mcpToolResult{}, false
}
