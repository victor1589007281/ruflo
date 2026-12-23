package botapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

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
		Description: "派活给一个超级同事（动物 bot），创建会话并启动执行，返回 subject 与 run 回执。",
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
				"irreversible": map[string]any{"type": "boolean"},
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
		res := s.executeAction(ctx, uid, botcontract.ActionRequest{
			ActionID: newID("mcp"),
			Kind:     "dispatch",
			Dispatch: &in,
		})
		return mkResult(res, !res.OK), true

	case "bot_list_subjects":
		subs, err := s.store.ListSubjects(ctx, uid)
		if err != nil {
			return mkResult(map[string]any{"error": err.Error()}, true), true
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
	}
	return mcpToolResult{}, false
}
