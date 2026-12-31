package goal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Capabilities returns the goal_v1 capability payload consumed by webapp.
func (m *Manager) Capabilities() map[string]any {
	cfg := m.Config()
	planes := []string{string(PlaneRC)}
	if m.adapter != nil {
		if ma, ok := m.adapter.(*MultiAdapter); ok {
			if ma.Bunny != nil {
				planes = append(planes, string(PlaneBunny))
			}
		} else if m.adapter.Plane() == PlaneBunny {
			planes = []string{string(PlaneBunny)}
		}
	}
	return map[string]any{
		"goal_v1":            cfg.ControllerEnabled(),
		"modelProposedGoals": cfg.ModelProposedGoals,
		"planes":             planes,
	}
}

func writeGoalJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeGoalErr(w http.ResponseWriter, status int, code, msg string, extra map[string]any) {
	out := map[string]any{"error": msg, "code": code}
	for k, v := range extra {
		out[k] = v
	}
	writeGoalJSON(w, status, out)
}

// HTTPHandler serves /api/sessions/{id}/goal*. It is mounted through the
// sessionapi goal-router hook so it inherits the wiki/httpauth middleware.
func (m *Manager) HTTPHandler(w http.ResponseWriter, r *http.Request, sessionID string, sub []string) {
	if len(sub) == 0 {
		m.handleGoalRoot(w, r, sessionID)
		return
	}
	switch sub[0] {
	case "pause":
		if r.Method != http.MethodPost {
			writeGoalErr(w, http.StatusMethodNotAllowed, "method", "只支持 POST", nil)
			return
		}
		var body struct {
			Reason string `json:"reason"`
			Kind   string `json:"kind"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		kind := PauseManual
		if body.Kind == string(PausePolicyBlocked) || body.Kind == string(PauseTranscriptLost) {
			kind = PauseKind(body.Kind)
		}
		st, err := m.Pause(r.Context(), sessionID, body.Reason, kind)
		if err != nil {
			m.writeGoalError(w, err, st)
			return
		}
		writeGoalJSON(w, http.StatusOK, map[string]any{"goal": st})
	case "resume":
		if r.Method != http.MethodPost {
			writeGoalErr(w, http.StatusMethodNotAllowed, "method", "只支持 POST", nil)
			return
		}
		var body struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		st, err := m.Resume(r.Context(), sessionID, body.Reason)
		if err != nil {
			m.writeGoalError(w, err, st)
			return
		}
		writeGoalJSON(w, http.StatusOK, map[string]any{"goal": st})
	case "proposal":
		m.handleProposal(w, r, sessionID)
	case "handoff":
		if r.Method != http.MethodPost {
			writeGoalErr(w, http.StatusMethodNotAllowed, "method", "只支持 POST", nil)
			return
		}
		m.handleHandoff(w, r, sessionID)
	case "events":
		m.handleEvents(w, r, sessionID)
	default:
		writeGoalErr(w, http.StatusNotFound, "not_found", "未知 goal 子路径: "+sub[0], nil)
	}
}

func (m *Manager) writeGoalError(w http.ResponseWriter, err error, st GoalState) {
	switch {
	case errors.Is(err, ErrInvalidCondition):
		writeGoalErr(w, http.StatusBadRequest, "invalid_condition", err.Error(), nil)
	case errors.Is(err, ErrControllerOff):
		writeGoalErr(w, http.StatusServiceUnavailable, "controller_disabled", err.Error(), nil)
	case errors.Is(err, ErrSessionNotFound):
		writeGoalErr(w, http.StatusNotFound, "session_not_found", err.Error(), nil)
	case errors.Is(err, ErrPlanMode):
		writeGoalErr(w, http.StatusForbidden, "plan_mode", "Plan mode is active; /goal cannot be set until you leave plan mode.", nil)
	case errors.Is(err, ErrGateUntrusted):
		writeGoalErr(w, http.StatusForbidden, "untrusted_workspace", GoalGateUntrusted, nil)
	case errors.Is(err, ErrGateHooksRestricted):
		writeGoalErr(w, http.StatusForbidden, "hooks_restricted", GoalGateHooksRestricted, nil)
	case errors.Is(err, ErrMemStore):
		writeGoalErr(w, http.StatusConflict, "memstore_rejected", err.Error(), nil)
	case errors.Is(err, ErrGoalPlaneConflict):
		writeGoalErr(w, http.StatusConflict, "goal_plane_conflict", err.Error(), map[string]any{"plane": st.Plane})
	case errors.Is(err, ErrStaleEpoch):
		writeGoalErr(w, http.StatusConflict, "stale_epoch", err.Error(), map[string]any{"epoch": st.Epoch})
	case errors.Is(err, ErrNoActiveGoal):
		writeGoalErr(w, http.StatusConflict, "no_active_goal", err.Error(), nil)
	case errors.Is(err, ErrNotPaused):
		writeGoalErr(w, http.StatusConflict, "not_paused", err.Error(), nil)
	case errors.Is(err, ErrHandoffInProgress):
		writeGoalErr(w, http.StatusConflict, "handoff_in_progress", err.Error(), nil)
	default:
		writeGoalErr(w, http.StatusInternalServerError, "internal", err.Error(), nil)
	}
}

func (m *Manager) handleGoalRoot(w http.ResponseWriter, r *http.Request, sessionID string) {
	switch r.Method {
	case http.MethodGet:
		st, has, err := m.GetGoal(r.Context(), sessionID)
		if err != nil {
			m.writeGoalError(w, err, st)
			return
		}
		var goalVal any
		if has {
			goalVal = st
		}
		writeGoalJSON(w, http.StatusOK, map[string]any{
			"goal":         goalVal,
			"capabilities": m.Capabilities(),
		})
	case http.MethodPut, http.MethodPost:
		var in struct {
			Condition       string      `json:"condition"`
			Plane           string      `json:"plane"`
			BindingWorkerID string      `json:"bindingWorkerId"`
			SliceBudget     *Budget     `json:"sliceBudget"`
			TotalBudget     *GoalBudget `json:"totalBudget"`
			IdempotencyKey  string      `json:"idempotencyKey"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeGoalErr(w, http.StatusBadRequest, "invalid_json", "请求体不是合法 JSON: "+err.Error(), nil)
			return
		}
		st, err := m.SetGoal(r.Context(), sessionID, SetGoalInput{
			Condition: in.Condition, Plane: Plane(in.Plane), BindingWorkerID: in.BindingWorkerID,
			SliceBudget: in.SliceBudget, TotalBudget: in.TotalBudget, IdempotencyKey: in.IdempotencyKey,
		})
		if err != nil {
			m.writeGoalError(w, err, st)
			return
		}
		if in.BindingWorkerID != "" {
			if ba, ok := m.adapter.(interface{ BindWorker(string, string) }); ok {
				ba.BindWorker(sessionID, in.BindingWorkerID)
			}
		}
		writeGoalJSON(w, http.StatusOK, map[string]any{"goal": st})
	case http.MethodPatch:
		var in struct {
			MaxIter     *int        `json:"max_iter"`
			DeadlineSec *int64      `json:"deadline_sec"`
			SliceBudget *Budget     `json:"sliceBudget"`
			TotalBudget *GoalBudget `json:"totalBudget"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeGoalErr(w, http.StatusBadRequest, "invalid_json", "请求体不是合法 JSON: "+err.Error(), nil)
			return
		}
		total := in.TotalBudget
		var resets BudgetResets
		if in.MaxIter != nil {
			if *in.MaxIter < 0 || *in.MaxIter > 5000 {
				writeGoalErr(w, http.StatusBadRequest, "invalid_max_iter", "max_iter 需在 0..5000", nil)
				return
			}
			if *in.MaxIter == 0 {
				resets.ResetMaxTurns = true
			} else {
				if total == nil {
					total = &GoalBudget{}
				}
				total.MaxTurns = *in.MaxIter
			}
		}
		if in.DeadlineSec != nil {
			if *in.DeadlineSec < 0 || *in.DeadlineSec > 30*24*3600 {
				writeGoalErr(w, http.StatusBadRequest, "invalid_deadline", "deadline_sec 非法", nil)
				return
			}
			if *in.DeadlineSec == 0 {
				resets.ResetDeadline = true
			} else {
				if total == nil {
					total = &GoalBudget{}
				}
				at := time.Now().Add(time.Duration(*in.DeadlineSec) * time.Second)
				total.DeadlineAt = &at
			}
		}
		st, err := m.UpdateBudget(r.Context(), sessionID, in.SliceBudget, total, resets)
		if err != nil {
			m.writeGoalError(w, err, st)
			return
		}
		writeGoalJSON(w, http.StatusOK, map[string]any{"goal": st})
	case http.MethodDelete:
		var body struct {
			ExpectedEpoch *int64 `json:"expectedEpoch"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		if body.ExpectedEpoch == nil {
			body.ExpectedEpoch = ParseExpectedEpoch(r)
		}
		cleared, err := m.Clear(r.Context(), sessionID, body.ExpectedEpoch)
		if err != nil {
			st, _, _ := m.GetGoal(r.Context(), sessionID)
			m.writeGoalError(w, err, st)
			return
		}
		writeGoalJSON(w, http.StatusOK, map[string]any{"cleared": cleared})
	default:
		writeGoalErr(w, http.StatusMethodNotAllowed, "method", "只支持 GET/PUT/POST/DELETE", nil)
	}
}

func (m *Manager) handleProposal(w http.ResponseWriter, r *http.Request, sessionID string) {
	switch r.Method {
	case http.MethodGet:
		prop, err := m.Proposal(r.Context(), sessionID)
		if err != nil {
			m.writeGoalError(w, err, GoalState{})
			return
		}
		writeGoalJSON(w, http.StatusOK, map[string]any{"proposal": prop})
	case http.MethodPost:
		var body struct {
			ProposalID string `json:"proposalId"`
			Decision   string `json:"decision"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeGoalErr(w, http.StatusBadRequest, "invalid_json", err.Error(), nil)
			return
		}
		if body.Decision != "approve" && body.Decision != "decline" {
			writeGoalErr(w, http.StatusBadRequest, "invalid_decision", "decision 必须是 approve 或 decline", nil)
			return
		}
		st, err := m.DecideProposal(r.Context(), sessionID, body.ProposalID, body.Decision)
		if err != nil {
			status := http.StatusNotFound
			if strings.Contains(err.Error(), "expired") {
				status = http.StatusGone
			}
			writeGoalErr(w, status, "proposal_error", err.Error(), nil)
			return
		}
		writeGoalJSON(w, http.StatusOK, map[string]any{"goal": st, "proposal": st.PendingProposal})
	default:
		writeGoalErr(w, http.StatusMethodNotAllowed, "method", "只支持 GET/POST", nil)
	}
}

func (m *Manager) handleHandoff(w http.ResponseWriter, r *http.Request, sessionID string) {
	var body struct {
		ToPlane        string `json:"toPlane"`
		DrainTimeoutMs int    `json:"drainTimeoutMs"`
		TargetWorkerID string `json:"targetWorkerId"`
		IdempotencyKey string `json:"idempotencyKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeGoalErr(w, http.StatusBadRequest, "invalid_json", err.Error(), nil)
		return
	}
	drain := time.Duration(body.DrainTimeoutMs) * time.Millisecond
	if body.DrainTimeoutMs <= 0 {
		drain = 90 * time.Second
	}
	if drain < 10*time.Second {
		drain = 10 * time.Second
	}
	if drain > 300*time.Second {
		drain = 300 * time.Second
	}
	st, err := m.Handoff(r.Context(), sessionID, HandoffInput{
		ToPlane: Plane(body.ToPlane), DrainTimeout: drain,
		TargetWorkerID: body.TargetWorkerID, IdempotencyKey: body.IdempotencyKey,
	})
	if err != nil {
		if errors.Is(err, ErrHandoffInProgress) || strings.Contains(err.Error(), "no active goal") || strings.Contains(err.Error(), "already on plane") {
			writeGoalErr(w, http.StatusConflict, "handoff_conflict", err.Error(), map[string]any{"goal": st})
			return
		}
		writeGoalErr(w, http.StatusBadRequest, "invalid_handoff", err.Error(), nil)
		return
	}
	handoffID := ""
	status := "running"
	if st.PendingHandoff != nil {
		handoffID = st.PendingHandoff.HandoffID
		status = st.PendingHandoff.Phase
	} else {
		status = "completed"
	}
	writeGoalJSON(w, http.StatusAccepted, map[string]any{"handoffId": handoffID, "status": status, "goal": st})
}

func (m *Manager) handleEvents(w http.ResponseWriter, r *http.Request, sessionID string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeGoalErr(w, http.StatusInternalServerError, "sse_unavailable", "streaming unsupported", nil)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	ch, cancel := m.Hub().Subscribe(sessionID)
	defer cancel()
	// initial snapshot
	if st, has, err := m.GetGoal(r.Context(), sessionID); err == nil && has {
		rec := StatusFromState(st, m.now())
		b, _ := json.Marshal(rec)
		_, _ = fmt.Fprintf(w, "event: goal_status\ndata: %s\n\n", b)
		flusher.Flush()
	}
	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case rec := <-ch:
			b, _ := json.Marshal(rec)
			_, _ = fmt.Fprintf(w, "event: goal_status\ndata: %s\n\n", b)
			flusher.Flush()
		case <-ticker.C:
			_, _ = fmt.Fprintf(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

// RegisterCoreRPC mounts the stateless core RPC endpoints on mux.
func RegisterCoreRPC(mux *http.ServeMux, cfgFn func() Config) {
	if cfgFn == nil {
		cfgFn = DefaultConfig
	}
	mux.HandleFunc("/internal/goal/v1/prepare-eval", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeGoalErr(w, http.StatusMethodNotAllowed, "method", "POST only", nil)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
		var req PrepareEvalRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeGoalErr(w, http.StatusBadRequest, "invalid_json", err.Error(), nil)
			return
		}
		resp, err := CorePrepareEval(req)
		if err != nil {
			writeGoalErr(w, http.StatusBadRequest, "prepare_eval_failed", err.Error(), nil)
			return
		}
		writeGoalJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("/internal/goal/v1/decide", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeGoalErr(w, http.StatusMethodNotAllowed, "method", "POST only", nil)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
		var req DecideRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeGoalErr(w, http.StatusBadRequest, "invalid_json", err.Error(), nil)
			return
		}
		if req.Config == nil {
			cfg := cfgFn()
			req.Config = &cfg
		}
		resp := CoreDecide(req)
		writeGoalJSON(w, http.StatusOK, resp)
	})
}

// ParseExpectedEpoch parses ?expectedEpoch= or header for DELETE compatibility.
func ParseExpectedEpoch(r *http.Request) *int64 {
	if v := strings.TrimSpace(r.URL.Query().Get("expectedEpoch")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return &n
		}
	}
	return nil
}

var _ = context.Background
