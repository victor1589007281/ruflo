package schedule

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// NewHTTPHandler returns an http.Handler for /api/schedules... endpoints.
// Mount with mux.Handle("/api/schedules", h) and mux.Handle("/api/schedules/", h).
func NewHTTPHandler(svc *Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := &apiHandler{svc: svc}
		h.serve(w, r)
	})
}

type apiHandler struct {
	svc *Service
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	msg := "internal error"
	if err != nil {
		msg = err.Error()
	}
	var ve *ValidationError
	switch {
	case errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
		msg = "not_found"
	case errors.As(err, &ve):
		status = http.StatusBadRequest
	default:
		if status == http.StatusInternalServerError {
			msg = err.Error()
		}
	}
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}

func readBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		return nil, badRequestf("read body: %v", err)
	}
	return bytes.TrimSpace(b), nil
}

func (h *apiHandler) serve(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	p = strings.TrimPrefix(p, "/api/schedules")
	if p == r.URL.Path { // allow mounting under /api/bot/schedules directly as well
		p = strings.TrimPrefix(r.URL.Path, "/api/bot/schedules")
	}
	p = strings.Trim(p, "/")
	var segs []string
	if p != "" {
		segs = strings.Split(p, "/")
	}
	ctx := r.Context()

	switch {
	case len(segs) == 0:
		switch r.Method {
		case http.MethodGet:
			includeArchived := parseBoolQuery(r, "includeArchived")
			tasks, err := h.svc.List(ctx, includeArchived)
			if err != nil {
				writeErr(w, err)
				return
			}
			if tasks == nil {
				tasks = []Task{}
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tasks": tasks})
		case http.MethodPost:
			body, err := readBody(r)
			if err != nil {
				writeErr(w, err)
				return
			}
			if len(body) == 0 {
				writeErr(w, badRequestf("request body is required"))
				return
			}
			in, raw, err := decodeTaskInput(body)
			if err != nil {
				writeErr(w, err)
				return
			}
			t, err := h.svc.createTask(ctx, in, raw)
			if err != nil {
				writeErr(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "task": t})
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method_not_allowed"})
		}

	case len(segs) == 1 && segs[0] == "runs":
		// /api/schedules/runs without runId is invalid (avoid treating "runs" as task id).
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "not_found"})

	case len(segs) == 2 && segs[0] == "runs":
		// Must precede {id} matching; /api/schedules/runs/{runId}
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method_not_allowed"})
			return
		}
		run, err := h.svc.GetRun(ctx, segs[1])
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": run})

	case len(segs) == 1 && segs[0] == "import":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method_not_allowed"})
			return
		}
		h.handleImport(w, r, ctx)

	case len(segs) == 1 && segs[0] == "migrate":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method_not_allowed"})
			return
		}
		body, err := readBody(r)
		if err != nil {
			writeErr(w, err)
			return
		}
		dryRun := false
		if len(body) > 0 {
			var m map[string]json.RawMessage
			if err := json.Unmarshal(body, &m); err != nil {
				writeErr(w, badRequestf("invalid JSON body: %v", err))
				return
			}
			if v, ok := m["dryRun"]; ok {
				if err := json.Unmarshal(v, &dryRun); err != nil {
					writeErr(w, badRequestf("dryRun must be boolean"))
					return
				}
			}
		}
		imported, skipped, details, err := h.svc.ImportLegacyCron(ctx, dryRun)
		if err != nil {
			writeErr(w, err)
			return
		}
		if details == nil {
			details = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "imported": imported, "skipped": skipped, "dryRun": dryRun, "details": details,
		})

	case len(segs) == 1:
		// /api/schedules/{id}
		id := segs[0]
		switch r.Method {
		case http.MethodGet:
			t, err := h.svc.Get(ctx, id)
			if err != nil {
				writeErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": t})
		case http.MethodPatch, http.MethodPut:
			body, err := readBody(r)
			if err != nil {
				writeErr(w, err)
				return
			}
			if len(body) == 0 {
				writeErr(w, badRequestf("request body is required"))
				return
			}
			in, raw, err := decodeTaskInput(body)
			if err != nil {
				writeErr(w, err)
				return
			}
			t, err := h.svc.updateTask(ctx, id, in, raw)
			if err != nil {
				writeErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": t})
		case http.MethodDelete:
			if err := h.svc.Delete(ctx, id); err != nil {
				writeErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": true})
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method_not_allowed"})
		}

	case len(segs) == 2 && segs[1] == "run":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method_not_allowed"})
			return
		}
		body, err := readBody(r)
		if err != nil {
			writeErr(w, err)
			return
		}
		var runID string
		if len(body) > 0 && !bytes.Equal(body, []byte("{}")) {
			// 注意：此处必须用 = 复用外层 err，避免 := 在 if 块内遮蔽 err 导致 RunNow 校验错误被吞成 202。
			var in TaskInput
			in, _, err = decodeTaskInput(body)
			if err != nil {
				writeErr(w, err)
				return
			}
			if in.Target.Kind != "" {
				nt, err := normalizeTarget(in.Target)
				if err != nil {
					writeErr(w, err)
					return
				}
				in.Target.Kind = nt.Kind
			}
			runID, err = h.svc.RunNow(ctx, segs[0], in)
		} else {
			runID, err = h.svc.RunNow(ctx, segs[0])
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		// runId here is the task_runs primary key (trun_...), for immediate polling.
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "accepted": true, "runId": runID})

	case len(segs) == 2 && segs[1] == "runs":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method_not_allowed"})
			return
		}
		limit := 20
		if ls := r.URL.Query().Get("limit"); ls != "" {
			n, err := strconv.Atoi(ls)
			if err != nil || n < 0 {
				writeErr(w, badRequestf("invalid limit %q", ls))
				return
			}
			limit = n
		}
		runs, err := h.svc.ListRuns(ctx, segs[0], limit)
		if err != nil {
			writeErr(w, err)
			return
		}
		if runs == nil {
			runs = []TaskRun{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "runs": runs})

	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "not_found"})
	}
}

func (h *apiHandler) handleImport(w http.ResponseWriter, r *http.Request, ctx context.Context) {
	body, err := readBody(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if len(body) == 0 {
		writeErr(w, badRequestf("request body is required"))
		return
	}
	var rawItems []json.RawMessage
	dryRun := false
	if body[0] == '[' {
		if err := json.Unmarshal(body, &rawItems); err != nil {
			writeErr(w, badRequestf("invalid tasks array: %v", err))
			return
		}
	} else {
		var req struct {
			Tasks  []json.RawMessage `json:"tasks"`
			DryRun bool              `json:"dryRun"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeErr(w, badRequestf("invalid import JSON: %v", err))
			return
		}
		rawItems = req.Tasks
		dryRun = req.DryRun
	}
	inputs := make([]TaskInput, 0, len(rawItems))
	rawMaps := make([]map[string]json.RawMessage, 0, len(rawItems))
	for i, item := range rawItems {
		in, raw, err := decodeTaskInput(item)
		if err != nil {
			writeErr(w, badRequestf("tasks[%d]: %v", i, err))
			return
		}
		inputs = append(inputs, in)
		rawMaps = append(rawMaps, raw)
	}
	imported, skipped, err := h.svc.importTasksInternal(ctx, inputs, rawMaps, dryRun)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "imported": imported, "skipped": skipped, "dryRun": dryRun,
	})
}

func decodeTaskInput(body []byte) (TaskInput, map[string]json.RawMessage, error) {
	var in TaskInput
	if err := json.Unmarshal(body, &in); err != nil {
		return TaskInput{}, nil, badRequestf("invalid JSON: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return TaskInput{}, nil, badRequestf("JSON body must be an object")
	}
	if raw == nil {
		return TaskInput{}, nil, badRequestf("JSON body must be an object")
	}
	return in, raw, nil
}

func parseBoolQuery(r *http.Request, key string) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get(key))) {
	case "1", "true", "yes":
		return true
	}
	return false
}
