package sdag

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	mcpProtocolVersion = "2024-11-05"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcErrorObj struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErrorObj    `json:"error,omitempty"`
}

type mcpHandler struct {
	svc Service
}

// NewMCPHandler returns an http.Handler serving JSON-RPC 2.0 MCP requests
// (initialize, ping, tools/list, tools/call) over plain HTTP POST.
func NewMCPHandler(svc Service) http.Handler {
	return recoverHTTP(&mcpHandler{svc: svc})
}

func (h *mcpHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
	if err != nil {
		writeRPC(w, http.StatusBadRequest, rpcErrorResponse(nil, -32700, "parse error"))
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		writeRPC(w, http.StatusBadRequest, rpcErrorResponse(nil, -32700, "parse error"))
		return
	}

	if trimmed[0] == '[' {
		var raws []json.RawMessage
		if err := json.Unmarshal(trimmed, &raws); err != nil || len(raws) == 0 {
			writeRPC(w, http.StatusBadRequest, rpcErrorResponse(nil, -32600, "invalid Request"))
			return
		}
		responses := make([]*rpcResponse, 0, len(raws))
		for _, raw := range raws {
			resp := h.handleOne(r, raw)
			if resp != nil {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeRPC(w, http.StatusOK, responses)
		return
	}

	resp := h.handleOne(r, trimmed)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	status := http.StatusOK
	// Per spec: malformed JSON parse error uses HTTP 400 with -32700 body.
	if resp.Error != nil && resp.Error.Code == -32700 {
		status = http.StatusBadRequest
	}
	writeRPC(w, status, resp)
}

func writeRPC(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func rpcResultResponse(id json.RawMessage, result any) *rpcResponse {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &rpcResponse{JSONRPC: "2.0", ID: id, Result: result}
}

func rpcErrorResponse(id json.RawMessage, code int, msg string) *rpcResponse {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcErrorObj{Code: code, Message: msg}}
}

func (h *mcpHandler) handleOne(r *http.Request, raw []byte) *rpcResponse {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return rpcErrorResponse(nil, -32600, "invalid Request")
	}
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return rpcErrorResponse(nil, -32700, "parse error")
	}
	if strings.HasPrefix(req.Method, "notifications/") || len(req.ID) == 0 || string(req.ID) == "null" {
		return nil
	}

	switch req.Method {
	case "initialize":
		ver := mcpProtocolVersion
		if len(req.Params) > 0 {
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			if err := json.Unmarshal(req.Params, &p); err == nil && p.ProtocolVersion != "" {
				ver = p.ProtocolVersion
			}
		}
		return rpcResultResponse(req.ID, map[string]any{
			"protocolVersion": ver,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "sdag", "version": "1.0.0"},
		})

	case "ping":
		return rpcResultResponse(req.ID, map[string]any{})

	case "tools/list":
		return rpcResultResponse(req.ID, map[string]any{"tools": sdagToolDefinitions()})

	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if len(req.Params) == 0 {
			return rpcErrorResponse(req.ID, -32602, "invalid params: missing params")
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			return rpcErrorResponse(req.ID, -32602, "invalid params: name is required")
		}
		if !isKnownSDAGTool(p.Name) {
			return rpcErrorResponse(req.ID, -32602, fmt.Sprintf("unknown tool: %s", p.Name))
		}
		args := p.Arguments
		if args == nil {
			args = map[string]any{}
		}
		val, err := h.svc.InvokeTool(r.Context(), p.Name, args)
		if err != nil {
			var sdagErr *SDagError
			if errors.As(err, &sdagErr) && sdagErr.Code == "unknown_tool" {
				return rpcErrorResponse(req.ID, -32602, sdagErr.Message)
			}
			return rpcResultResponse(req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": toolErrorText(err)}},
				"isError": true,
			})
		}
		b, merr := json.Marshal(val)
		if merr != nil {
			return rpcResultResponse(req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": fmt.Sprintf(`{"error":"marshal result failed"}`)}},
				"isError": true,
			})
		}
		return rpcResultResponse(req.ID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(b)}},
		})

	default:
		return rpcErrorResponse(req.ID, -32601, "method not found")
	}
}

func toolErrorText(err error) string {
	var sdagErr *SDagError
	if errors.As(err, &sdagErr) {
		payload := map[string]any{
			"error": sdagErr.Message,
			"code":  sdagErr.Code,
		}
		if sdagErr.Status > 0 {
			payload["status"] = sdagErr.Status
		}
		if sdagErr.Details != nil {
			payload["details"] = sdagErr.Details
		}
		if b, merr := json.Marshal(payload); merr == nil {
			return string(b)
		}
	}
	return err.Error()
}
