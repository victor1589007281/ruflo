package remotecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// http.go — HandleRC 对外 /api/sessions/{id}/rc/* HTTP 控制面路由。
// 内部桥（/internal/rc/*）绝不挂在这里，只由独立回环端口上的 InternalServer 提供。

func httpWriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func httpWriteErr(w http.ResponseWriter, status int, msg, code string) {
	if msg == "" {
		msg = code
	}
	body := map[string]any{"error": msg}
	if code != "" {
		body["code"] = code
	}
	httpWriteJSON(w, status, body)
}

func httpWriteSentinelErr(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	status, code, _ := HTTPStatusForError(err)
	msg := err.Error()
	if errors.Is(err, ErrNotFound) {
		msg = "not found"
		code = "not_found"
	}
	if errors.Is(err, ErrInvalidCancelReason) {
		msg = "invalid_cancel_reason"
		code = "invalid_cancel_reason"
	}
	httpWriteJSON(w, status, map[string]any{"error": msg, "code": code})
}

func httpRequireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	httpWriteErr(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
	return false
}

func httpDecodeBody(w http.ResponseWriter, r *http.Request, v any, allowEmpty bool) bool {
	if r.Body == nil {
		if allowEmpty {
			return true
		}
		httpWriteErr(w, http.StatusBadRequest, "invalid json body", "invalid_input")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxMessageBytes+(64<<10))
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return true
		}
		httpWriteErr(w, http.StatusBadRequest, "invalid json body: "+err.Error(), "invalid_input")
		return false
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		httpWriteErr(w, http.StatusBadRequest, "unexpected trailing data", "invalid_input")
		return false
	}
	return true
}

func httpRawMessageNonNull(raw json.RawMessage) json.RawMessage {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return nil
	}
	return raw
}

func httpPatchEmpty(p ConfigPatch) bool {
	return p.Model == nil && p.PermMode == nil && p.RunnerMode == nil && p.Executor == nil &&
		p.SubagentApproval == nil && p.AgentInterop == nil && p.Cwd == nil && !p.ClearAllowRules &&
		p.ToolProfile == nil && p.AllowedTools == nil && p.AgentName == nil &&
		p.MaxTurns == nil && p.MaxTokens == nil && p.AutoPlan == nil && p.Budget == nil
}

// HandleRC 实现 sessionapi.RCHost。
func (m *Manager) HandleRC(w http.ResponseWriter, r *http.Request, sessionID string, sub []string) {
	if m == nil {
		httpWriteErr(w, http.StatusServiceUnavailable, "rc disabled", "rc_disabled")
		return
	}
	// 内部桥路径绝不走公开 HandleRC。
	if len(sub) > 0 && strings.HasPrefix(sub[0], "internal") {
		httpWriteErr(w, http.StatusNotFound, "not found", "not_found")
		return
	}
	if !managerValidSessionID(sessionID) {
		httpWriteErr(w, http.StatusNotFound, "not found", "not_found")
		return
	}

	action := ""
	if len(sub) > 0 {
		action = sub[0]
	} else if r.Method == http.MethodGet {
		action = "state"
	}
	if action == "" {
		httpWriteErr(w, http.StatusNotFound, "not found", "not_found")
		return
	}

	// 1. Token + principal 鉴权（含 webapp X-RC-User 校验、fail-open 规则）。
	p, aerr := m.authAuthenticate(r)
	if aerr != nil {
		if aerr.status == http.StatusUnauthorized {
			authUnauthorizedHeader(w.Header())
		}
		httpWriteErr(w, aerr.status, aerr.msg, aerr.code)
		return
	}

	if m.deps.Config.Enabled != nil && !*m.deps.Config.Enabled {
		httpWriteErr(w, http.StatusServiceUnavailable, "rc disabled", "rc_disabled")
		return
	}

	// 2. 官方信封子路由：开关关闭或未注册时一律 404。
	if action == "official" {
		if !m.deps.Config.OfficialEnvelopeEnabled || lookupOfficialStreamHandler() == nil {
			httpWriteErr(w, http.StatusNotFound, "not found", "not_found")
			return
		}
	}

	// 3. 获取会话 entry（加 flock 单写者保护）。
	entry, err := m.loadEntry(sessionID)
	if err != nil {
		if errors.Is(err, ErrInvalidInput) {
			httpWriteErr(w, http.StatusBadRequest, "invalid session id", "invalid_input")
			return
		}
		if errors.Is(err, ErrConflict) {
			httpWriteErr(w, http.StatusConflict, err.Error(), "conflict")
			return
		}
		httpWriteErr(w, http.StatusInternalServerError, "failed to load session", "internal_error")
		return
	}
	if entry.isClosed() {
		httpWriteErr(w, http.StatusConflict, "session entry closed", "conflict")
		return
	}

	// 4. ownerKey / ACL 归属检查（非本人 404；ACL 成员不覆盖 OwnerKey）。
	st, oerr := m.authCheckOwner(entry, p)
	if oerr != nil {
		if oerr.status == http.StatusNotFound {
			httpWriteErr(w, http.StatusNotFound, "not found", "not_found")
		} else {
			httpWriteErr(w, oerr.status, oerr.msg, oerr.code)
		}
		return
	}

	// 5. ACL 写权限：仅 admin 或会话 owner 可改；handoff 同样只允许 owner/admin。
	if action == "acl" && r.Method != http.MethodGet {
		if !httpRequireMethod(w, r, http.MethodPost) {
			return
		}
		if !p.ownerLike(st) {
			httpWriteErr(w, http.StatusNotFound, "not found", "not_found")
			return
		}
	}
	if action == "handoff" && !p.ownerLike(st) {
		httpWriteErr(w, http.StatusNotFound, "not found", "not_found")
		return
	}

	// 6. ownerTrack != claude-go（已交接 local）时的写保护：读接口放行，写接口 409 handoff_in_progress。
	ownerTrack := st.OwnerTrack
	if ownerTrack == "" {
		ownerTrack = TrackClaudeGo
	}
	if ownerTrack != TrackClaudeGo {
		switch action {
		case "state", "events", "interrupted", "health", "results", "workflows":
		case "acl":
			// GET 已在上方确认方法。
		case "handoff":
			// 允许切回 claude-go。
		default:
			httpWriteErr(w, http.StatusConflict, "handoff_in_progress", "handoff_in_progress")
			return
		}
	}

	if action == "health" {
		if !httpRequireMethod(w, r, http.MethodGet) {
			return
		}
		httpWriteJSON(w, http.StatusOK, map[string]any{
			"ok":                true,
			"rcContractVersion": RCContractVersion,
			"budgetContract":    budget.Enabled(),
			"cancelReasonV1":    cancelReasonV1Enabled(),
		})
		return
	}

	// 7. 首次路由前懒 Ensure（每 entry 至多一次；中断/交接会话不自动 Ensure）。
	if !m.testSkipEnsure && ownerTrack == TrackClaudeGo && action != "acl" && action != "results" && action != "workflows" && st.Phase != PhaseInterrupted {
		if entry.tryMarkEnsure() {
			if err := entry.te.Ensure(r.Context(), st.Config); err != nil {
				m.logf("remotecontrol: lazy Ensure failed for %s: %v", sessionID, err)
			}
		}
	}

	switch action {
	case "state":
		if !httpRequireMethod(w, r, http.MethodGet) {
			return
		}
		snap := entry.te.Snapshot()
		if snap == nil {
			snap = DefaultPersistedState(sessionID)
		}
		if snap.RCContractVersion < RCContractVersion {
			snap.RCContractVersion = RCContractVersion
		}
		if snap.Pending == nil {
			snap.Pending = []PendingItem{}
		}
		if snap.PendingQuestions == nil {
			snap.PendingQuestions = []PendingItem{}
		}
		if snap.Outbox == nil {
			snap.Outbox = []OutboxItem{}
		}
		httpWriteJSON(w, http.StatusOK, snap)

	case "events":
		if !httpRequireMethod(w, r, http.MethodGet) {
			return
		}
		httpServeSSE(w, r, m, entry)

	case "results":
		m.httpServeTaskResults(w, r, entry)

	case "workflows":
		m.httpServeWorkflowTranscript(w, r, entry, sub)

	case "messages":
		if !httpRequireMethod(w, r, http.MethodPost) {
			return
		}
		httpHandleMessages(w, r, m, entry)

	case "inject":
		if !httpRequireMethod(w, r, http.MethodPost) {
			return
		}
		var body struct {
			Text       string `json:"text"`
			MessageID  string `json:"messageId"`
			MessageID2 string `json:"message_id"`
		}
		if !httpDecodeBody(w, r, &body, false) {
			return
		}
		msgIDIn := body.MessageID
		if msgIDIn == "" {
			msgIDIn = body.MessageID2
		}
		injected, msgID, err := entry.te.Inject(r.Context(), body.Text, msgIDIn)
		if err != nil {
			httpWriteSentinelErr(w, err)
			return
		}
		status := http.StatusAccepted
		if !injected {
			status = http.StatusConflict
		}
		httpWriteJSON(w, status, map[string]any{"injected": injected, "messageId": msgID})

	case "interrupt":
		if !httpRequireMethod(w, r, http.MethodPost) {
			return
		}
		var body struct {
			Mode           string              `json:"mode"`
			Text           string              `json:"text"`
			TurnKey        string              `json:"turnKey"`
			Reason         string              `json:"reason"`
			Source         string              `json:"source"`
			TimeoutSec     int                 `json:"timeoutSec"`
			ExpectedTurnID string              `json:"expectedTurnId"`
			Budget         *budget.Contract    `json:"budget"`
			ExplicitBudget *ExplicitTurnBudget `json:"explicitBudget"`
		}
		if !httpDecodeBody(w, r, &body, true) {
			return
		}
		// 预算契约无论开关状态都先做强校验；非法一律 400。
		if body.Budget != nil {
			if berr := budget.Validate(body.Budget); berr != nil {
				httpWriteErr(w, http.StatusBadRequest, "invalid budget: "+berr.Error(), "invalid_input")
				return
			}
		}
		if berr := validateExplicitTurnBudget(body.ExplicitBudget); berr != nil {
			httpWriteSentinelErr(w, berr)
			return
		}
		mode := body.Mode
		if mode == "" {
			mode = "stop"
		}
		if mode != "stop" && mode != "interrupt-and-send" {
			httpWriteErr(w, http.StatusBadRequest, "invalid interrupt mode", "invalid_input")
			return
		}
		code, _, nerr := normalizeInterruptReason(InterruptRequest{Reason: body.Reason, Source: body.Source})
		if nerr != nil {
			httpWriteErr(w, http.StatusBadRequest, "invalid_cancel_reason", "invalid_cancel_reason")
			return
		}
		if mode == "interrupt-and-send" && code != termreason.UserCancel {
			httpWriteErr(w, http.StatusBadRequest, "interrupt-and-send requires user_cancel reason", "invalid_input")
			return
		}
		if body.TimeoutSec < 0 {
			httpWriteErr(w, http.StatusBadRequest, "timeoutSec must be >= 0", "invalid_input")
			return
		}
		if body.Budget != nil && !budget.Enabled() {
			m.logf("remotecontrol: budget_ignored_by_flag session=%s", entry.sid)
		}
		// 浏览器刷新/导航/关闭页面断开连接时，取消请求必须仍然执行完成。
		execCtx, cancelExec := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
		defer cancelExec()

		if ir, ok := entry.te.(InterruptReasonEngine); ok {
			res, ierr := ir.InterruptWithReason(execCtx, InterruptRequest{
				Mode:           mode,
				Text:           body.Text,
				TurnKey:        body.TurnKey,
				Reason:         body.Reason,
				Source:         body.Source,
				TimeoutSec:     body.TimeoutSec,
				ExpectedTurnID: body.ExpectedTurnID,
				Budget:         body.Budget,
				ExplicitBudget: body.ExplicitBudget,
			})
			if ierr != nil {
				switch {
				case errors.Is(ierr, ErrInvalidCancelReason):
					httpWriteErr(w, http.StatusBadRequest, "invalid_cancel_reason", "invalid_cancel_reason")
				case errors.Is(ierr, ErrTurnMismatch):
					expected := body.ExpectedTurnID
					actual := ""
					busy := false
					var tm *TurnMismatchError
					if errors.As(ierr, &tm) && tm != nil {
						expected = tm.Expected
						actual = tm.Actual
						busy = tm.Busy
					}
					httpWriteJSON(w, http.StatusConflict, map[string]any{
						"error":          "turn_mismatch",
						"code":           "turn_mismatch",
						"expectedTurnId": expected,
						"actualTurnId":   actual,
						"busy":           busy,
					})
				default:
					httpWriteSentinelErr(w, ierr)
				}
				return
			}
			reasonOut := res.Reason
			if reasonOut == "" {
				reasonOut = string(code)
			}
			httpWriteJSON(w, http.StatusOK, map[string]any{
				"ok":          true,
				"mode":        mode,
				"acked":       res.Acked,
				"alreadyIdle": res.AlreadyIdle,
				"turnId":      res.TurnID,
				"reason":      reasonOut,
			})
			return
		}

		// 兼容未实现 InterruptReasonEngine 的旧 TurnEngine stub：保持原调用路径。
		if entry.broker != nil {
			entry.broker.CancelAll("用户打断", true)
		}
		if err := entry.te.Interrupt(execCtx, mode, body.Text, body.TurnKey); err != nil {
			httpWriteSentinelErr(w, err)
			return
		}
		httpWriteJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": mode})

	case "permission":
		if !httpRequireMethod(w, r, http.MethodPost) {
			return
		}
		var body struct {
			ID             string          `json:"id"`
			Allow          bool            `json:"allow"`
			Message        string          `json:"message"`
			UpdatedInput   json.RawMessage `json:"updatedInput"`
			UpdatedInputSn json.RawMessage `json:"updated_input"`
			Always         bool            `json:"always"`
		}
		if !httpDecodeBody(w, r, &body, false) {
			return
		}
		if strings.TrimSpace(body.ID) == "" {
			httpWriteErr(w, http.StatusBadRequest, "id is required", "invalid_input")
			return
		}
		ui := httpRawMessageNonNull(body.UpdatedInput)
		if len(ui) == 0 {
			ui = httpRawMessageNonNull(body.UpdatedInputSn)
		}
		err := entry.broker.ResolvePermission(body.ID, body.Allow, TruncateDenyMessage(body.Message), ui, body.Always)
		if err != nil {
			switch {
			case errors.Is(err, ErrNotPending):
				httpWriteErr(w, http.StatusConflict, err.Error(), "not_pending")
			case errors.Is(err, ErrInvalidInput):
				httpWriteErr(w, http.StatusBadRequest, err.Error(), "invalid_input")
			default:
				httpWriteErr(w, http.StatusBadRequest, err.Error(), "invalid_input")
			}
			return
		}
		httpWriteJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "answer":
		if !httpRequireMethod(w, r, http.MethodPost) {
			return
		}
		var body struct {
			ID        string          `json:"id"`
			Answers   json.RawMessage `json:"answers"`
			Cancelled bool            `json:"cancelled"`
			Message   string          `json:"message"`
		}
		if !httpDecodeBody(w, r, &body, false) {
			return
		}
		if strings.TrimSpace(body.ID) == "" {
			httpWriteErr(w, http.StatusBadRequest, "id is required", "invalid_input")
			return
		}
		answers := httpRawMessageNonNull(body.Answers)
		err := entry.broker.ResolveQuestion(body.ID, answers, body.Cancelled, body.Message)
		if err != nil {
			if errors.Is(err, ErrNotPending) {
				httpWriteErr(w, http.StatusConflict, err.Error(), "not_pending")
			} else {
				httpWriteErr(w, http.StatusBadRequest, err.Error(), "invalid_input")
			}
			return
		}
		httpWriteJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "interrupted":
		if !httpRequireMethod(w, r, http.MethodGet) {
			return
		}
		httpWriteJSON(w, http.StatusOK, map[string]any{"interrupted": entry.te.Snapshot().Interrupted})

	case "resume":
		if !httpRequireMethod(w, r, http.MethodPost) {
			return
		}
		var body struct {
			Instruction string `json:"instruction"`
		}
		if !httpDecodeBody(w, r, &body, true) {
			return
		}
		res, err := entry.te.Resume(r.Context(), body.Instruction)
		if err != nil {
			httpWriteSentinelErr(w, err)
			return
		}
		resp := map[string]any{
			"ok":       true,
			"itemId":   res.ItemID,
			"turnId":   res.TurnID,
			"queued":   res.Queued,
			"position": res.Position,
		}
		if res.Idempotent {
			resp["idempotent"] = true
		}
		httpWriteJSON(w, http.StatusAccepted, resp)

	case "dismiss-interrupt":
		if !httpRequireMethod(w, r, http.MethodPost) {
			return
		}
		if err := entry.te.DismissInterrupt(r.Context()); err != nil {
			httpWriteSentinelErr(w, err)
			return
		}
		httpWriteJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "config":
		if !httpRequireMethod(w, r, http.MethodPost) {
			return
		}
		var rawMap map[string]json.RawMessage
		if !httpDecodeBody(w, r, &rawMap, false) {
			return
		}
		patchBytes, _ := json.Marshal(rawMap)
		var patch ConfigPatch
		if json.Unmarshal(patchBytes, &patch) != nil {
			httpWriteErr(w, http.StatusBadRequest, "invalid config patch", "invalid_input")
			return
		}
		if httpPatchEmpty(patch) {
			if sub, ok := rawMap["config"]; ok && len(sub) > 0 {
				var inner ConfigPatch
				if json.Unmarshal(sub, &inner) == nil {
					patch = inner
				}
			}
		}
		res, err := entry.te.UpdateConfig(r.Context(), patch)
		if err != nil {
			httpWriteSentinelErr(w, err)
			return
		}
		httpWriteJSON(w, http.StatusOK, res)

	case "handoff":
		if !httpRequireMethod(w, r, http.MethodPost) {
			return
		}
		var body struct {
			To           string `json:"to"`
			DrainOutbox  bool   `json:"drainOutbox"`
			DrainOutbox2 bool   `json:"drain_outbox"`
		}
		if !httpDecodeBody(w, r, &body, true) {
			return
		}
		to, ok := handoffNormalizeTarget(body.To)
		if !ok {
			httpWriteErr(w, http.StatusBadRequest, "invalid handoff target (want local or claude-go)", "invalid_input")
			return
		}
		drain := body.DrainOutbox || body.DrainOutbox2
		outbox, stopped, err := entry.te.Handoff(r.Context(), to, drain)
		if err != nil {
			httpWriteSentinelErr(w, err)
			return
		}
		if outbox == nil {
			outbox = []OutboxItem{}
		}
		if to != TrackClaudeGo {
			m.handoffReleaseToLocal(sessionID, entry)
		} else {
			// 切回 claude-go：卸载旧 TE（其 runner 可能已被 handoff dispose），下次请求重建新 entry/TE。
			m.unloadEntry(sessionID, entry, false)
		}
		httpWriteJSON(w, http.StatusOK, map[string]any{"outbox": outbox, "stopped": stopped})

	case "acl":
		if r.Method == http.MethodGet {
			cur := entry.te.Snapshot().ACL
			if cur == nil {
				cur = []string{}
			}
			httpWriteJSON(w, http.StatusOK, map[string]any{"acl": cur})
			return
		}
		var body struct {
			Add    []string `json:"add"`
			Remove []string `json:"remove"`
		}
		if !httpDecodeBody(w, r, &body, false) {
			return
		}
		updated, err := entry.store.Update(func(s *PersistedState) {
			acl := append([]string(nil), s.ACL...)
			for _, a := range body.Add {
				a = strings.TrimSpace(a)
				if a == "" || authACLContains(acl, a) {
					continue
				}
				acl = append(acl, a)
			}
			if len(body.Remove) > 0 {
				drop := make(map[string]bool, len(body.Remove))
				for _, r0 := range body.Remove {
					drop[strings.TrimSpace(r0)] = true
				}
				kept := make([]string, 0, len(acl))
				for _, k := range acl {
					if !drop[k] {
						kept = append(kept, k)
					}
				}
				acl = kept
			}
			if acl == nil {
				acl = []string{}
			}
			s.ACL = acl
		})
		if err != nil || updated == nil {
			httpWriteErr(w, http.StatusInternalServerError, "failed to update acl", "internal_error")
			return
		}
		cur := updated.ACL
		if cur == nil {
			cur = []string{}
		}
		httpWriteJSON(w, http.StatusOK, map[string]any{"acl": cur})

	case "official":
		lookupOfficialStreamHandler()(w, r, sessionID)

	default:
		httpWriteErr(w, http.StatusNotFound, "not found", "not_found")
	}
}

func httpHandleMessages(w http.ResponseWriter, r *http.Request, m *Manager, entry *registryEntry) {
	if !entry.allowMessage(m.nowFn()) {
		httpWriteErr(w, http.StatusTooManyRequests, "rate_limited", "rate_limited")
		return
	}
	var body struct {
		Text           string              `json:"text"`
		TurnKey        string              `json:"turnKey"`
		Attachments    []Attachment        `json:"attachments"`
		PreApprove     []AllowRule         `json:"preApprove"`
		Budget         *budget.Contract    `json:"budget"`
		Source         string              `json:"source,omitempty"`
		ExplicitBudget *ExplicitTurnBudget `json:"explicitBudget,omitempty"`
	}
	if !httpDecodeBody(w, r, &body, false) {
		return
	}
	if len(body.Text) > MaxMessageBytes {
		httpWriteErr(w, http.StatusBadRequest, "message text exceeds MaxMessageBytes", "invalid_input")
		return
	}
	if strings.TrimSpace(body.Text) == "" && len(body.Attachments) == 0 {
		httpWriteErr(w, http.StatusBadRequest, "text or attachments required", "invalid_input")
		return
	}
	// 预算契约无论开关状态都先做强校验（schemaVersion/source/bound 范围），非法一律 400。
	if body.Budget != nil {
		if berr := budget.Validate(body.Budget); berr != nil {
			httpWriteErr(w, http.StatusBadRequest, "invalid budget: "+berr.Error(), "invalid_input")
			return
		}
	}
	if berr := validateExplicitTurnBudget(body.ExplicitBudget); berr != nil {
		httpWriteSentinelErr(w, berr)
		return
	}
	var (
		res *PostMessageResult
		err error
	)
	opts := PostMessageOptions{Source: body.Source, ExplicitBudget: body.ExplicitBudget}
	if ope, ok := entry.te.(OptionsPostMessageEngine); ok && (body.Source != "" || body.ExplicitBudget != nil || (body.Budget != nil && budget.Enabled())) {
		res, err = ope.PostMessageWithOptions(r.Context(), body.Text, body.TurnKey, body.Attachments, body.PreApprove, body.Budget, opts)
	} else if body.Budget != nil && budget.Enabled() {
		if bpe, ok := entry.te.(BudgetPostMessageEngine); ok {
			res, err = bpe.PostMessageWithBudget(r.Context(), body.Text, body.TurnKey, body.Attachments, body.PreApprove, body.Budget)
		} else {
			res, err = entry.te.PostMessage(r.Context(), body.Text, body.TurnKey, body.Attachments, body.PreApprove)
		}
	} else {
		if body.Budget != nil && !budget.Enabled() {
			m.logf("remotecontrol: budget_ignored_by_flag session=%s", entry.sid)
		}
		res, err = entry.te.PostMessage(r.Context(), body.Text, body.TurnKey, body.Attachments, body.PreApprove)
	}
	if err != nil {
		httpWriteSentinelErr(w, err)
		return
	}
	if res == nil {
		httpWriteErr(w, http.StatusInternalServerError, "empty post message result", "internal_error")
		return
	}
	httpWriteJSON(w, http.StatusAccepted, res)
}

func httpServeSSE(w http.ResponseWriter, r *http.Request, m *Manager, entry *registryEntry) {
	cur := entry.sseActive.Add(1)
	if cur > int64(m.maxSSE) {
		entry.sseActive.Add(-1)
		httpWriteSentinelErr(w, ErrTooManyConns)
		return
	}
	defer entry.sseActive.Add(-1)

	_, hasFlusher := w.(http.Flusher)
	_, canUnwrap := w.(interface{ Unwrap() http.ResponseWriter })
	if !hasFlusher && !canUnwrap {
		httpWriteErr(w, http.StatusInternalServerError, "streaming unsupported", "internal_error")
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	h.Set("Connection", "keep-alive")

	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, "retry: 2000\n\n"); err != nil {
		return
	}
	rc := http.NewResponseController(w)
	if err := rc.Flush(); err != nil {
		return
	}

	after := CursorFromRequest(r)
	ch, cancel := entry.te.Subscribe(after, ListenerQueueCap)
	defer cancel()

	hb := time.NewTicker(15 * time.Second)
	defer hb.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case f, ok := <-ch:
			if !ok {
				return
			}
			b, err := f.SSEBytes()
			if err != nil {
				continue
			}
			if _, err := w.Write(b); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		case <-hb.C:
			if _, err := io.WriteString(w, ": hb\n\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}
