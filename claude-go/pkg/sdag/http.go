package sdag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxRequestBodyBytes = 4 << 20 // 4 MB

type httpServiceHandler struct {
	svc        Service
	mcpHandler http.Handler
}

// NewHTTPHandler returns an http.Handler serving /api/sdag/* REST routes,
// /api/sdag/tools/{toolName}, /sdag-tools/{toolName} (loopback only), and
// /api/sdag/mcp. It works both mounted directly at /api/sdag/ + /sdag-tools/
// and behind http.StripPrefix.
func NewHTTPHandler(svc Service) http.Handler {
	h := &httpServiceHandler{svc: svc, mcpHandler: NewMCPHandler(svc)}
	return recoverHTTP(h)
}

func recoverHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"error": fmt.Sprintf("internal panic: %v", rec),
					"code":  "internal_error",
				})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error":   msg,
		"message": msg,
		"code":    code,
	})
}

func writeError(w http.ResponseWriter, err error) {
	var sdagErr *SDagError
	if errors.As(err, &sdagErr) {
		status := sdagErr.Status
		if status <= 0 {
			status = http.StatusBadRequest
		}
		body := map[string]any{
			"error":   sdagErr.Message,
			"message": sdagErr.Message,
			"code":    sdagErr.Code,
		}
		if sdagErr.Details != nil {
			if s, ok := sdagErr.Details.(string); !ok || s != "" {
				body["details"] = sdagErr.Details
			}
		}
		writeJSON(w, status, body)
		return
	}
	if errors.Is(err, ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "run_not_found", err.Error())
		return
	}
	if errors.Is(err, ErrVersionConflict) {
		writeJSONError(w, http.StatusConflict, "version_conflict", err.Error())
		return
	}
	msg := "internal error"
	if err != nil {
		msg = err.Error()
	}
	writeJSONError(w, http.StatusInternalServerError, "internal_error", msg)
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	err := dec.Decode(dst)
	if err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	// Reject trailing garbage (e.g. "{}{}" or "{} extra"), ignore trailing whitespace.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON data")
		}
		return err
	}
	return nil
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	host = strings.TrimSpace(host)
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func methodNotAllowed(w http.ResponseWriter, allow ...string) {
	if len(allow) > 0 {
		w.Header().Set("Allow", strings.Join(allow, ", "))
	}
	writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
}

func (h *httpServiceHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// MCP endpoint (also reachable via StripPrefix as /mcp).
	if path == "/api/sdag/mcp" || path == "/api/sdag/mcp/" || path == "/mcp" || path == "/mcp/" {
		h.mcpHandler.ServeHTTP(w, r)
		return
	}

	// Loopback coordinator tool channel.
	if strings.HasPrefix(path, "/sdag-tools/") {
		toolName := strings.Trim(strings.TrimPrefix(path, "/sdag-tools/"), "/")
		h.serveTool(w, r, toolName, true)
		return
	}

	// Normalize /api/sdag-prefixed vs stripped paths.
	rel := path
	if strings.HasPrefix(path, "/api/sdag") {
		rel = strings.TrimPrefix(path, "/api/sdag")
		if rel == "" {
			rel = "/"
		}
	}

	switch {
	case rel == "/validate" || rel == "/validate/":
		h.handleValidate(w, r)
	case rel == "/runs" || rel == "/runs/":
		h.handleRunsCollection(w, r)
	case strings.HasPrefix(rel, "/runs/"):
		h.handleRunSubroutes(w, r, rel)
	case strings.HasPrefix(rel, "/tools/"):
		toolName := strings.Trim(strings.TrimPrefix(rel, "/tools/"), "/")
		h.serveTool(w, r, toolName, false)
	default:
		writeJSONError(w, http.StatusNotFound, "not_found", "not found")
	}
}

func (h *httpServiceHandler) handleValidate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	var req ValidateRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	resp, err := h.svc.ValidateSpec(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	if resp == nil {
		resp = &ValidateResponse{Valid: false}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *httpServiceHandler) handleRunsCollection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var req StartRunRequest
		if err := decodeJSONBody(w, r, &req, false); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		resp, err := h.svc.StartRun(r.Context(), req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, resp)
	case http.MethodGet:
		runs, err := h.svc.ListRuns(r.Context(), r.URL.Query().Get("status"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"runs": nonNilSlice(runs)})
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (h *httpServiceHandler) handleRunSubroutes(w http.ResponseWriter, r *http.Request, rel string) {
	trimmed := strings.Trim(strings.TrimPrefix(rel, "/runs"), "/")
	if trimmed == "" {
		h.handleRunsCollection(w, r)
		return
	}
	parts := strings.Split(trimmed, "/")
	for _, p := range parts {
		if p == "" {
			writeJSONError(w, http.StatusNotFound, "not_found", "not found")
			return
		}
	}
	runID := parts[0]
	ctx := r.Context()

	writeState := func(st *DagRunState, err error) {
		if err != nil {
			writeError(w, err)
			return
		}
		if st == nil {
			writeJSON(w, http.StatusOK, map[string]any{})
			return
		}
		writeJSON(w, http.StatusOK, st)
	}

	switch len(parts) {
	case 1:
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		st, err := h.svc.GetRun(ctx, runID)
		writeState(st, err)

	case 2:
		switch parts[1] {
		case "pause", "resume", "cancel":
			if r.Method != http.MethodPost {
				methodNotAllowed(w, http.MethodPost)
				return
			}
			var body struct {
				Reason string `json:"reason"`
			}
			if err := decodeJSONBody(w, r, &body, true); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid_json", err.Error())
				return
			}
			switch parts[1] {
			case "pause":
				writeState(h.svc.PauseRun(ctx, runID))
			case "resume":
				writeState(h.svc.ResumeRun(ctx, runID))
			case "cancel":
				writeState(h.svc.CancelRun(ctx, runID))
			}

		case "events":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			q := r.URL.Query()
			limit := parseLimit(q.Get("limit"), 100)
			beforeID, _ := strconv.ParseInt(strings.TrimSpace(q.Get("beforeId")), 10, 64)
			events, err := h.svc.ListRunEvents(ctx, runID, limit, beforeID)
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"events": nonNilSlice(events)})

		case "attempts":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			q := r.URL.Query()
			limit := parseLimit(q.Get("limit"), 100)
			attempts, err := h.svc.ListRunAttempts(ctx, runID, q.Get("nodeId"), limit)
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"attempts": nonNilSlice(attempts)})

		case "decisions":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			decisions, err := h.svc.ListRunDecisions(ctx, runID)
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"decisions": nonNilSlice(decisions)})

		case "stream":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			h.serveRunStream(w, r, runID)

		default:
			writeJSONError(w, http.StatusNotFound, "not_found", "not found")
		}

	case 4:
		if parts[1] == "decisions" && parts[3] == "answer" {
			if r.Method != http.MethodPost {
				methodNotAllowed(w, http.MethodPost)
				return
			}
			var body struct {
				Option     string `json:"option"`
				Note       string `json:"note"`
				AnsweredBy string `json:"answeredBy"`
			}
			if err := decodeJSONBody(w, r, &body, false); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid_json", err.Error())
				return
			}
			if strings.TrimSpace(body.Option) == "" {
				writeJSONError(w, http.StatusBadRequest, "invalid_option", "option is required")
				return
			}
			if body.AnsweredBy == "" {
				body.AnsweredBy = "user"
			}
			st, err := h.svc.AnswerDecision(ctx, runID, parts[2], body.Option, body.Note, body.AnsweredBy)
			writeState(st, err)
			return
		}
		if parts[1] == "nodes" && parts[3] == "retry" {
			if r.Method != http.MethodPost {
				methodNotAllowed(w, http.MethodPost)
				return
			}
			var body struct {
				Instruction string `json:"instruction"`
			}
			if err := decodeJSONBody(w, r, &body, true); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid_json", err.Error())
				return
			}
			st, err := h.svc.RetryNode(ctx, runID, parts[2], body.Instruction)
			writeState(st, err)
			return
		}
		writeJSONError(w, http.StatusNotFound, "not_found", "not found")

	default:
		writeJSONError(w, http.StatusNotFound, "not_found", "not found")
	}
}

func parseLimit(raw string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func (h *httpServiceHandler) serveTool(w http.ResponseWriter, r *http.Request, toolName string, loopbackOnly bool) {
	if loopbackOnly && !isLoopbackRemote(r.RemoteAddr) {
		writeJSONError(w, http.StatusForbidden, "forbidden", "loopback only")
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if toolName == "" || strings.Contains(toolName, "/") {
		writeJSONError(w, http.StatusBadRequest, "invalid_tool", "invalid tool name")
		return
	}
	args := map[string]any{}
	if err := decodeJSONBody(w, r, &args, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if args == nil {
		args = map[string]any{}
	}
	val, err := h.svc.InvokeTool(r.Context(), toolName, args)
	if err != nil {
		writeError(w, err)
		return
	}
	if val == nil {
		val = map[string]any{}
	}
	writeJSON(w, http.StatusOK, val)
}

func (h *httpServiceHandler) serveRunStream(w http.ResponseWriter, r *http.Request, runID string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "sse_unsupported", "streaming not supported")
		return
	}

	// Fetch initial snapshot before committing SSE headers so not-found can be a 404 JSON.
	initCtx, cancelInit := context.WithTimeout(r.Context(), 5*time.Second)
	st, err := h.svc.GetRun(initCtx, runID)
	cancelInit()
	if err != nil || st == nil {
		if err == nil {
			err = ErrNotFound
		}
		writeError(w, err)
		return
	}

	headers := w.Header()
	headers.Set("Content-Type", "text/event-stream")
	headers.Set("Cache-Control", "no-cache")
	headers.Set("Connection", "keep-alive")
	headers.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	_, _ = io.WriteString(w, "retry: 2000\n\n")
	lastVersion := st.Version
	if b, err := json.Marshal(st); err == nil {
		_, _ = fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", b)
	}
	flusher.Flush()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pollCtx, cancelPoll := context.WithTimeout(ctx, 2*time.Second)
			cur, err := h.svc.GetRun(pollCtx, runID)
			cancelPoll()
			if err != nil || cur == nil {
				continue
			}
			if cur.Version != lastVersion {
				if b, merr := json.Marshal(cur); merr == nil {
					if _, werr := fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", b); werr != nil {
						return
					}
					lastVersion = cur.Version
					flusher.Flush()
				}
			}
		case <-ping.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
