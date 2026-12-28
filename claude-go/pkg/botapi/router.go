package botapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func (s *Server) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/desk/bootstrap", s.handleBootstrap)
	mux.HandleFunc("PUT /api/desk/layout", s.handleLayoutPut)

	mux.HandleFunc("POST /api/bot/chat", s.handleChat)
	mux.HandleFunc("GET /api/bot/messages", s.handleMessages)
	mux.HandleFunc("POST /api/bot/actions", s.handleActions)
	mux.HandleFunc("POST /api/bot/dispatch", s.handleDispatchHTTP)
	mux.HandleFunc("GET /api/bot/chat/turns/{turnId}", s.handleChatTurn)
	mux.HandleFunc("GET /api/bot/runs/{runId}/report", s.handleRunReport)
	mux.HandleFunc("GET /api/bot/roles", s.handleListRoles)
	mux.HandleFunc("PATCH /api/bot/roles/{subjectKey}", s.handlePatchRoleConfig)
	mux.HandleFunc("POST /api/bot/roles/bind-native", s.handleBindNativeRole)
	mux.HandleFunc("POST /api/bot/roles/migration-preview", s.handleRoleMigrationPreview)
	mux.HandleFunc("POST /api/bot/roles/migrate", s.handleRoleMigrate)
	mux.HandleFunc("GET /api/bot/superbot/config", s.handleGetSuperBotConfig)
	mux.HandleFunc("PUT /api/bot/superbot/config", s.handlePutSuperBotConfig)

	mux.HandleFunc("GET /api/bot/subjects", s.handleSubjects)
	mux.HandleFunc("GET /api/bot/subjects/{key}", s.handleSubjectDetail)
	mux.HandleFunc("DELETE /api/bot/subjects/{key}", s.handleSubjectDelete)
	mux.HandleFunc("POST /api/bot/subjects/{key}/nudge", s.handleSubjectNudge)

	mux.HandleFunc("GET /api/bot/stream", s.handleStream)
	mux.HandleFunc("POST /api/bot/mcp", s.handleMCP)
	mux.HandleFunc("GET /api/bot/metrics", s.handleMetrics)
	return mux
}

func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := userIDFromCtx(ctx)
	// 同事 bot 预绑定真实 Remote Control sessionID（若运行时已启用 WorkerExecutor）。
	s.maybeBindBotRcSessions(ctx, uid)
	// bootstrap 前先投影最新观测（带 recover 保护），保证首次桌面加载即见最新状态。
	s.project(ctx, uid)

	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			limit = v
		}
	}
	if limit > 200 {
		limit = 200
	}
	data, seq, err := s.store.BootstrapWithLimit(ctx, uid, limit)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, botcontract.ErrorResponse{Error: err.Error()})
		return
	}
	if data != nil {
		data.Subjects = s.filterMergedSubjects(ctx, uid, data.Subjects)
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{"seq": seq, "data": data})
}

func (s *Server) handleLayoutPut(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := userIDFromCtx(ctx)
	var req botcontract.LayoutPutRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, botcontract.ErrorResponse{Error: "invalid JSON: " + err.Error(), Code: "invalid_json"})
		return
	}
	ver, doc, merged, err := s.store.SaveLayout(ctx, uid, req.BaseVersion, &req.Doc)
	if err != nil {
		var vc *botcontract.VersionConflictError
		if errors.As(err, &vc) {
			curDoc, _, _ := s.store.GetLayout(ctx, uid)
			if curDoc == nil {
				curDoc = &req.Doc
			}
			writeJSONStatus(w, http.StatusConflict, botcontract.ErrorResponse{
				Error:          "version_conflict",
				Code:           "version_conflict",
				CurrentVersion: vc.CurrentVersion,
				Layout:         curDoc,
			})
			return
		}
		writeJSONStatus(w, http.StatusInternalServerError, botcontract.ErrorResponse{Error: err.Error()})
		return
	}
	outDoc := req.Doc
	if doc != nil {
		outDoc = *doc
	}
	writeJSONStatus(w, http.StatusOK, botcontract.LayoutPutResponse{Version: ver, Doc: outDoc, Merged: merged})
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := userIDFromCtx(ctx)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	beforeSeq, _ := strconv.ParseInt(r.URL.Query().Get("beforeSeq"), 10, 64)

	afterSeq, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if afterSeq <= 0 {
		if v, err := strconv.ParseInt(r.URL.Query().Get("afterSeq"), 10, 64); err == nil && v > afterSeq {
			afterSeq = v
		}
	}
	sinceSeq, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if afterSeq <= 0 && sinceSeq > 0 {
		afterSeq = sinceSeq
	}
	if afterSeq > 0 {
		msgs, err := s.listMessagesAfter(ctx, uid, afterSeq, beforeSeq, limit)
		if err != nil {
			writeJSONStatus(w, http.StatusInternalServerError, botcontract.ErrorResponse{Error: err.Error()})
			return
		}
		if msgs == nil {
			msgs = []botcontract.ChatMessage{}
		}
		seq, _ := s.store.LatestSeq(ctx, uid)
		writeJSONStatus(w, http.StatusOK, map[string]any{"messages": msgs, "seq": seq})
		return
	}

	msgs, err := s.store.ListChat(ctx, uid, limit, beforeSeq)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, botcontract.ErrorResponse{Error: err.Error()})
		return
	}
	if msgs == nil {
		msgs = []botcontract.ChatMessage{}
	}
	seq, _ := s.store.LatestSeq(ctx, uid)
	writeJSONStatus(w, http.StatusOK, map[string]any{"messages": msgs, "seq": seq})
}

func (s *Server) handleActions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := userIDFromCtx(ctx)
	var req botcontract.ActionRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, botcontract.ErrorResponse{Error: "invalid JSON: " + err.Error(), Code: "invalid_json"})
		return
	}
	res := s.executeAction(ctx, uid, req)
	writeJSONStatus(w, http.StatusOK, res)
}

func (s *Server) handleDispatchHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := userIDFromCtx(ctx)
	var dreq botcontract.DispatchRequest
	if err := decodeJSONBody(r, &dreq); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, botcontract.ErrorResponse{Error: "invalid JSON: " + err.Error(), Code: "invalid_json"})
		return
	}
	res := s.executeAction(ctx, uid, botcontract.ActionRequest{Kind: "dispatch", Dispatch: &dreq})
	if res.RequiresConfirm {
		// 不可逆派活需二次确认：返回确认凭证（202 契约保持 ok:true + requiresConfirm）。
		out := map[string]any{
			"ok":              true,
			"requiresConfirm": true,
			"confirmToken":    res.ConfirmToken,
			"summary":         res.Summary,
			"expiresAt":       res.ExpiresAt,
		}
		writeJSONStatus(w, http.StatusOK, out)
		return
	}
	if !res.OK || len(res.Receipts) == 0 {
		msg := res.Message
		if msg == "" {
			msg = "dispatch failed"
		}
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": false, "error": msg, "message": msg})
		return
	}
	rc := res.Receipts[0]
	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"ok":         true,
		"subjectKey": rc.SubjectKey,
		"runId":      rc.RunID,
		"receipt":    rc,
	})
}

func (s *Server) handleSubjects(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := userIDFromCtx(ctx)
	s.maybeBindBotRcSessions(ctx, uid)
	subs, err := s.store.ListSubjects(ctx, uid)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, botcontract.ErrorResponse{Error: err.Error()})
		return
	}
	if subs == nil {
		subs = []botcontract.Subject{}
	}
	subs = s.filterMergedSubjects(ctx, uid, subs)
	writeJSONStatus(w, http.StatusOK, map[string]any{"subjects": subs})
}

func (s *Server) filterMergedSubjects(ctx context.Context, uid string, subs []botcontract.Subject) []botcontract.Subject {
	if s.rt == nil {
		return subs
	}
	if f, ok := s.rt.(interface {
		FilterMergedSubjects(context.Context, string, []botcontract.Subject) []botcontract.Subject
	}); ok {
		return f.FilterMergedSubjects(ctx, uid, subs)
	}
	return subs
}

func (s *Server) handleSubjectDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := userIDFromCtx(ctx)
	key := r.PathValue("key")

	if s.orch != nil {
		if det, err := s.orch.Detail(ctx, uid, key); err == nil && det != nil {
			writeJSONStatus(w, http.StatusOK, det)
			return
		}
	}

	subs, err := s.store.ListSubjects(ctx, uid)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, botcontract.ErrorResponse{Error: err.Error()})
		return
	}
	var found *botcontract.Subject
	for i := range subs {
		if subs[i].Key == key {
			found = &subs[i]
			break
		}
	}
	if found == nil {
		writeJSONStatus(w, http.StatusNotFound, botcontract.ErrorResponse{Error: "subject not found", Code: "not_found"})
		return
	}

	runs, _ := s.store.ListRuns(ctx, uid, key, nil, 20)
	if runs == nil {
		runs = []botcontract.Run{}
	}
	allOpen, _ := s.store.ListItems(ctx, uid, []string{botcontract.ItemStateNeedsYou, botcontract.ItemStateSnoozed})
	openItems := make([]botcontract.BotItem, 0)
	for _, it := range allOpen {
		if it.SubjectKey == key {
			openItems = append(openItems, it)
		}
	}
	events := make([]botcontract.Event, 0)
	if evs, eErr := s.store.EventsAfter(ctx, uid, 0, 500); eErr == nil {
		for i := len(evs) - 1; i >= 0 && len(events) < 50; i-- {
			ev := evs[i]
			if ev.EntityID == key || ev.EntityID == found.RunID || ev.EntityID == found.SessionID {
				events = append(events, ev)
			}
		}
	}

	det := botcontract.SubjectDetail{
		Subject:      *found,
		RecentRuns:   runs,
		OpenItems:    openItems,
		RecentEvents: nonNilEvents(events),
		Capabilities: map[string]bool{
			"steer":      found.Steer,
			"supplement": found.Supplement,
			"cancel":     false,
			"attach":     false,
		},
	}
	writeJSONStatus(w, http.StatusOK, det)
}

func (s *Server) maybeBindBotRcSessions(ctx context.Context, uid string) {
	b, ok := s.rt.(interface{ BindBotRcSessionsForUser(context.Context, string) })
	if !ok || uid == "" {
		return
	}
	defer func() { _ = recover() }()
	bctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	b.BindBotRcSessionsForUser(bctx, uid)
}

// handleSubjectDelete 删除当前用户的一张 subject 卡片（绝不触碰其他用户同名 key）。
// 删除前先把该 subject 仍在 queued/running 的 run 标 cancelled。
func (s *Server) handleSubjectDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := userIDFromCtx(ctx)
	key := strings.TrimSpace(r.PathValue("key"))
	if uid == "" {
		writeJSONStatus(w, http.StatusUnauthorized, botcontract.ErrorResponse{Error: "unauthorized", Code: "unauthorized"})
		return
	}
	if key == "" {
		writeJSONStatus(w, http.StatusBadRequest, botcontract.ErrorResponse{Error: "key 不能为空", Code: "invalid_input"})
		return
	}
	existed := false
	if subs, err := s.store.ListSubjects(ctx, uid); err == nil {
		for _, sub := range subs {
			if sub.Key == key {
				existed = true
				break
			}
		}
	}
	if runs, err := s.store.ListRuns(ctx, uid, key, []string{botcontract.RunStateQueued, botcontract.RunStateRunning}, 500); err == nil {
		for i := range runs {
			run := runs[i]
			if run.SubjectKey != key {
				continue
			}
			_, _ = s.store.UpdateRunState(ctx, uid, run.ID, run.State, botcontract.RunStateCancelled, run.Reply, "subject card deleted")
		}
	}
	if err := s.store.DeleteSubjects(ctx, uid, []string{key}); err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, botcontract.ErrorResponse{Error: err.Error()})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true, "deleted": existed, "key": key})
}

func (s *Server) handleSubjectNudge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := userIDFromCtx(ctx)
	key := r.PathValue("key")

	var nr botcontract.NudgeRequest
	if err := decodeJSONBody(r, &nr); err != nil && !errors.Is(err, io.EOF) {
		writeJSONStatus(w, http.StatusBadRequest, botcontract.ErrorResponse{Error: "invalid JSON: " + err.Error(), Code: "invalid_json"})
		return
	}
	res := s.executeAction(ctx, uid, botcontract.ActionRequest{
		Kind:       "nudge",
		SubjectKey: key,
		Text:       nr.Text,
		Mode:       nr.Mode,
	})
	writeJSONStatus(w, http.StatusOK, res)
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if s.metrics != nil {
		// 抓取瞬间从 Runtime 读取真实 L1 在跑计数写入 gauge（ActiveRunCount 为可选接口，兼容窄接口 fake）。
		if rc, ok := s.rt.(interface{ ActiveRunCount() int }); ok && rc != nil {
			s.metrics.SetActiveRuns(rc.ActiveRunCount())
		}
		if reg := s.metrics.Registry(); reg != nil {
			promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(w, r)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
}
