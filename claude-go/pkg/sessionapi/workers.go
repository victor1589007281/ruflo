package sessionapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 多 worker 交互桥的错误哨兵: 由 sessionworker 返回, HTTP 层据此映射状态码。
var (
	ErrWorkerInteractionNotPending   = errors.New("worker interaction not pending")
	ErrWorkerInteractionInvalidInput = errors.New("invalid worker interaction input")
)

// Attachment 消息附件 (与 webapp remotecontrol 的 Attachment 线协议同形)。
type Attachment struct {
	Type     string `json:"type,omitempty"`
	Name     string `json:"name,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	URL      string `json:"url,omitempty"`
	Path     string `json:"path,omitempty"`
	Text     string `json:"text,omitempty"`
}

// ── 会话级多 worker (slots / bunny) 的 HTTP 面 ─────────────────────────────
//
// 设计约束: 本包**不能** import pkg/sessionworker (那边为了 Runtime 的 Event
// 类型反向依赖本包, 成环)。所以线协议 DTO 在这里自定义, feishu.Bot 侧做
// 类型适配 (它的 Router 持有 sessionworker 的真身)。判定方式沿用 RunArchiveHost
// 的套路: Host 可选实现 WorkersHost, 实现了这组端点才通电。

// WorkerIncoming POST /api/sessions/{id}/workers/messages 的请求体。
type WorkerIncoming struct {
	ID              string `json:"messageId,omitempty"`
	Text            string `json:"text"`
	WorkerID        string `json:"workerId,omitempty"`
	ReplyTo         string `json:"replyTo,omitempty"`
	ThreadID        string `json:"threadId,omitempty"`
	From            string `json:"from,omitempty"`
	RequireWorktree bool   `json:"requireWorktree,omitempty"`
	ModelAlias      string `json:"modelAlias,omitempty"`
	// Delivery 目标为已有 worker 时的投递偏好:
	// "" (默认: 在跑 steer / 空闲 new_turn) | "queue" (粘住该 worker 但排进 inbox 独立跑下一轮) | "steer"。
	Delivery string `json:"delivery,omitempty"`
	// Attachments 结构化附件 (图片/文本/引用)。有附件时不会走 steer 注入,
	// 而是作为独立 turn 排队, 保留多模态内容块。
	Attachments []Attachment `json:"attachments,omitempty"`
	// Source 来源类别 ("interactive" | "goal" | "schedule")；goal turn 会禁 AutoPlan/GoalContinuation。
	Source string `json:"source,omitempty"`
	// TurnKey 幂等键（goal turn 形如 goal:<gid>:<seq>:e<epoch>）。
	TurnKey string `json:"turnKey,omitempty"`
	// GoalID 可选的来源目标 ID。
	GoalID string `json:"goalId,omitempty"`
	// ExplicitBudget 单回合显式预算覆盖（与 RC ExplicitTurnBudget 同形）。
	ExplicitBudget *WorkerTurnBudget `json:"explicitBudget,omitempty"`
	At             time.Time         `json:"at,omitempty"`
}

// WorkerTurnBudget is the JSON wire shape of a per-turn explicit budget.
type WorkerTurnBudget struct {
	MaxTurns       int `json:"maxTurns,omitempty"`
	RunMaxTokens   int `json:"runMaxTokens,omitempty"`
	WallTimeoutSec int `json:"wallTimeoutSec,omitempty"`
}

// WorkerSubmission 投递回执 (202)。
type WorkerSubmission struct {
	MessageID  string `json:"messageId"`
	WorkerID   string `json:"workerId"`
	Mode       string `json:"mode"`  // steer | next_turn | new_turn | new_worker | queued
	State      string `json:"state"` // steered | inbox | delivered
	SessionSeq int    `json:"sessionSeq"`
}

// WorkerHandoffResult POST /api/sessions/{id}/workers/handoff 的回执。
// 表示 bunny 侧已停掉全部 worker，并把 worker 历史合并进父会话 transcript。
type WorkerHandoffResult struct {
	WorkerIDs     []string `json:"workerIds,omitempty"`
	Messages      int      `json:"messages"`
	HistoryMerged bool     `json:"historyMerged"`
}

// WorkerEvent 会话级 SSE 的一条事件 (线协议; 与 sessionworker.SessionEvent 同形)。
type WorkerEvent struct {
	Seq         int                `json:"seq"`
	Kind        string             `json:"kind"`
	SessionID   string             `json:"sessionId,omitempty"`
	WorkerID    string             `json:"workerId,omitempty"`
	MessageID   string             `json:"messageId,omitempty"`
	Mode        string             `json:"mode,omitempty"`
	Text        string             `json:"text,omitempty"`
	Tool        string             `json:"tool,omitempty"`
	Input       string             `json:"input,omitempty"`
	Result      string             `json:"result,omitempty"`
	Status      string             `json:"status,omitempty"`
	Error       string             `json:"error,omitempty"`
	Interaction *WorkerInteraction `json:"interaction,omitempty"`
	At          time.Time          `json:"at"`
}

// WorkerInteraction 权限审批 / AskUserQuestion 的请求或决议负载。
// Kind 为 permission/question; resolved 帧同时带决议字段 (allow/message/...).
type WorkerInteraction struct {
	ID              string          `json:"id"`
	Kind            string          `json:"kind,omitempty"`
	CreatedAt       time.Time       `json:"createdAt,omitempty"`
	ExpiresAt       time.Time       `json:"expiresAt,omitempty"`
	ToolName        string          `json:"toolName,omitempty"`
	Input           json.RawMessage `json:"input,omitempty"`
	Questions       json.RawMessage `json:"questions,omitempty"`
	TurnID          string          `json:"turnId,omitempty"`
	ToolUseID       string          `json:"toolUseId,omitempty"`
	Reason          string          `json:"reason,omitempty"`
	Subagent        string          `json:"subagent,omitempty"`
	ParentToolUseID string          `json:"parentToolUseId,omitempty"`
	Allow           *bool           `json:"allow,omitempty"`
	Message         string          `json:"message,omitempty"`
	UpdatedInput    json.RawMessage `json:"updatedInput,omitempty"`
	Always          *bool           `json:"always,omitempty"`
	Answers         json.RawMessage `json:"answers,omitempty"`
	Cancelled       *bool           `json:"cancelled,omitempty"`
	Timeout         bool            `json:"timeout,omitempty"`
	Interrupted     bool            `json:"interrupted,omitempty"`
}

// WorkerInfo 监控面的一名 worker。
type WorkerInfo struct {
	WorkerID         string              `json:"workerId"`
	SessionID        string              `json:"sessionId"`
	State            string              `json:"state"`
	CreatedAt        time.Time           `json:"createdAt"`
	LastActive       time.Time           `json:"lastActive"`
	Turns            int                 `json:"turns"`
	InboxLen         int                 `json:"inboxLen"`
	CurrentMessageID string              `json:"currentMessageId,omitempty"`
	ModelAlias       string              `json:"modelAlias,omitempty"`
	Worktree         *WorktreeView       `json:"worktree,omitempty"`
	TouchedFiles     int                 `json:"touchedFiles,omitempty"`
	Pending          []WorkerInteraction `json:"pending,omitempty"`
	PendingCount     int                 `json:"pendingCount,omitempty"`
}

// WorktreeView worker 的 worktree 视图。
type WorktreeView struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	Branch     string `json:"branch"`
	State      string `json:"state"`
	Checkpoint string `json:"checkpoint,omitempty"`
}

// WorkerRecoveredTurn 进程重启时被中断的 turn 记录 (fail-closed)。
type WorkerRecoveredTurn struct {
	MessageID string    `json:"messageId"`
	WorkerID  string    `json:"workerId,omitempty"`
	Text      string    `json:"text,omitempty"`
	Error     string    `json:"error,omitempty"`
	At        time.Time `json:"at,omitempty"`
}

// WorkerRecovery 会话级恢复现场: 进程重启前正在执行但无法恢复的 turn 列表。
// 与 RC 的 interrupted 同语义: 需用户显式处理 (忽略或重新发消息), 绝不自动重放。
type WorkerRecovery struct {
	Interrupted  bool                  `json:"interrupted"`
	Reason       string                `json:"reason,omitempty"`
	At           time.Time             `json:"at,omitempty"`
	LastUserText string                `json:"lastUserText,omitempty"`
	Inflight     []string              `json:"inflight,omitempty"`
	Turns        []WorkerRecoveredTurn `json:"turns,omitempty"`
}

// WorkerStreamFrame 会话 SSE 的线协议帧。正常帧 Event 非空; Reset 帧在
// 客户端落后 (after 越过缓冲) 时由服务端发, 客户端应丢弃全部状态按 Workers
// 快照重建 (附带 recovery 时同时恢复中断现场)。
type WorkerStreamFrame struct {
	Seq       int             `json:"seq,omitempty"`
	Reset     bool            `json:"reset,omitempty"`
	LatestSeq int             `json:"latestSeq,omitempty"`
	Event     *WorkerEvent    `json:"event,omitempty"`
	Workers   []WorkerInfo    `json:"workers,omitempty"`
	Recovery  *WorkerRecovery `json:"recovery,omitempty"`
}

// WorkersHost Host 的可选多 worker 能力。feishu.Bot 装配 Router 后实现它;
// 未实现时这组端点全部 404, 旧行为零影响。
type WorkersHost interface {
	// SubmitWorkerMessage 路由一条消息进会话。
	SubmitWorkerMessage(ctx *http.Request, sessionID string, msg WorkerIncoming) (*WorkerSubmission, error)
	// ListWorkers / GetWorker 查询。
	ListWorkers(sessionID string) ([]WorkerInfo, error)
	GetWorker(sessionID, workerID string) (*WorkerInfo, error)
	// CancelWorker 停一名 worker (turn 取消 + 队列清账)。
	CancelWorker(sessionID, workerID string) error
	// IntegrateWorker 把 worker worktree 合回主仓; confirm=false 只预检。
	IntegrateWorker(sessionID, workerID string, confirm bool) (map[string]any, error)
	// WorkerWorktree 某 worker 的 worktree 详情。
	WorkerWorktree(sessionID, workerID string) (*WorktreeView, error)
	// CancelWorkerMessage 取消一条未消费消息。
	CancelWorkerMessage(sessionID, messageID string) error
	// ReassignWorkerMessage 消费前改派。
	ReassignWorkerMessage(sessionID, messageID, targetWorkerID string) error
	// WorkerStreamSnapshot 会话 SSE 快照; gap=true 时调用方先发 Reset 帧。
	WorkerStreamSnapshot(sessionID string, after int) (events []WorkerEvent, latest int, notify chan struct{}, gap bool, workers []WorkerInfo)
	WorkerStreamExists(sessionID string) bool
	// WorkersSnapshot 全进程监控面 (GET /api/workers)。
	WorkersSnapshot() any
	// SlotsSnapshot / ApplySlots 槽位监控与在线调整 (GET/PATCH /api/slots)。
	SlotsSnapshot() any
	ApplySlots(body map[string]any) (any, error)
	// WorktreesSnapshot 各仓 worktree 总览 (GET /api/worktrees)。
	WorktreesSnapshot() any
}

// WorkerHandoffHost Host 的可选 bunny → RC 交接能力。未实现时交接端点 404。
type WorkerHandoffHost interface {
	// HandoffWorkersToRC 会话空闲时停掉全部 worker 并合并历史到父 transcript。
	// 仍有活跃 turn / inbox / 未决交互时返回错误（HTTP 409）。
	HandoffWorkersToRC(sessionID string) (*WorkerHandoffResult, error)
}

// WorkerRecoveryHost Host 的可选重启恢复能力。未实现时 /workers 不返回恢复现场。
type WorkerRecoveryHost interface {
	// WorkerRecovery 返回尚未被用户忽略的进程重启中断现场 (无则 nil)。
	WorkerRecovery(sessionID string) (*WorkerRecovery, error)
	// DismissWorkerRecovery 清掉当前中断现场 (用户点「忽略」)。
	DismissWorkerRecovery(sessionID string) error
	// WorkerLatestSeq 会话事件流最新 seq (首连/重同步锚点)。
	WorkerLatestSeq(sessionID string) int
}

// WorkerInteractionHost Host 的可选交互决议能力。未实现时交互端点返回 404,
// 旧的 WorkersHost 实现无需跟着升级。
type WorkerInteractionHost interface {
	// ResolveWorkerPermission / ResolveWorkerQuestion 决议 worker 的待审批/待回答交互。
	ResolveWorkerPermission(sessionID string, id string, allow bool, message string, updatedInput json.RawMessage, always bool) error
	ResolveWorkerQuestion(sessionID string, id string, answers json.RawMessage, cancelled bool, message string) error
}

// workersHost 断言; 未实现返回 nil。
func (s *Server) workersHost() WorkersHost {
	h := s.host()
	if h == nil {
		return nil
	}
	wh, ok := h.(WorkersHost)
	if !ok {
		return nil
	}
	return wh
}

// handleWorkers 分派 /api/sessions/{id}/workers[...]。
//
//	POST /workers/messages            投递 (202)
//	GET  /workers                     会话 worker 清单
//	GET  /workers/{wid}               单个 worker
//	POST /workers/{wid}/cancel        停 worker
//	POST /workers/{wid}/integrate     合并回主仓 {confirm}
//	GET  /workers/{wid}/worktree      worktree 详情
//	POST /workers/messages/{mid}/cancel|reassign
func (s *Server) handleWorkers(w http.ResponseWriter, r *http.Request, wh WorkersHost, sessionID string, sub []string) {
	if len(sub) == 0 {
		writeErr(w, http.StatusNotFound, "workers 子路径不完整")
		return
	}

	// /workers/handoff — bunny → RC 交接（仅空闲；合并历史后停 worker）。
	if sub[0] == "handoff" {
		if len(sub) != 1 {
			writeErr(w, http.StatusNotFound, "未知 workers/handoff 子路径")
			return
		}
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "只支持 POST")
			return
		}
		hh, ok := wh.(WorkerHandoffHost)
		if !ok {
			writeErr(w, http.StatusNotFound, "本 host 未启用 worker 交接")
			return
		}
		out, err := hh.HandoffWorkersToRC(sessionID)
		if err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	// /workers/messages[...]
	if sub[0] == "messages" {
		if len(sub) == 1 {
			if r.Method != http.MethodPost {
				writeErr(w, http.StatusMethodNotAllowed, "只支持 POST")
				return
			}
			s.postWorkerMessage(w, r, wh, sessionID)
			return
		}
		if len(sub) == 3 && sub[2] == "cancel" {
			if r.Method != http.MethodPost {
				writeErr(w, http.StatusMethodNotAllowed, "只支持 POST")
				return
			}
			if err := wh.CancelWorkerMessage(sessionID, sub[1]); err != nil {
				writeErr(w, http.StatusConflict, err.Error())
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if len(sub) == 3 && sub[2] == "reassign" {
			if r.Method != http.MethodPost {
				writeErr(w, http.StatusMethodNotAllowed, "只支持 POST")
				return
			}
			var body struct {
				WorkerID string `json:"workerId"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.WorkerID) == "" {
				writeErr(w, http.StatusBadRequest, "请求体需要 {\"workerId\": \"...\"}")
				return
			}
			if err := wh.ReassignWorkerMessage(sessionID, sub[1], body.WorkerID); err != nil {
				writeErr(w, http.StatusConflict, err.Error())
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeErr(w, http.StatusNotFound, "未知 workers/messages 子路径")
		return
	}

	// /workers/interactions/permission|question — 决议该会话下任一 worker 的待决交互。
	if sub[0] == "interactions" {
		if len(sub) != 2 || (sub[1] != "permission" && sub[1] != "question") {
			writeErr(w, http.StatusNotFound, "未知 interactions 子路径")
			return
		}
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "只支持 POST")
			return
		}
		s.postWorkerInteraction(w, r, wh, sessionID, sub[1])
		return
	}

	// /workers/recovery/dismiss — 用户显式忽略重启中断现场。
	if sub[0] == "recovery" {
		if len(sub) == 2 && sub[1] == "dismiss" {
			if r.Method != http.MethodPost {
				writeErr(w, http.StatusMethodNotAllowed, "只支持 POST")
				return
			}
			rh, ok := wh.(WorkerRecoveryHost)
			if !ok {
				writeErr(w, http.StatusNotFound, "本 host 未启用 worker 恢复现场")
				return
			}
			if err := rh.DismissWorkerRecovery(sessionID); err != nil {
				writeErr(w, http.StatusConflict, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
		writeErr(w, http.StatusNotFound, "未知 workers/recovery 子路径")
		return
	}

	// /workers/{wid}[...]
	workerID := sub[0]
	if len(sub) == 1 {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "只支持 GET")
			return
		}
		info, err := wh.GetWorker(sessionID, workerID)
		if err != nil {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, info)
		return
	}
	switch sub[1] {
	case "cancel":
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "只支持 POST")
			return
		}
		if err := wh.CancelWorker(sessionID, workerID); err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case "integrate":
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "只支持 POST")
			return
		}
		confirm := false
		var body struct {
			Confirm bool `json:"confirm"`
		}
		// 空 body 视为预检; 有 body 读 confirm。
		_ = json.NewDecoder(r.Body).Decode(&body)
		confirm = body.Confirm
		out, err := wh.IntegrateWorker(sessionID, workerID, confirm)
		if err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	case "worktree":
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "只支持 GET")
			return
		}
		wt, err := wh.WorkerWorktree(sessionID, workerID)
		if err != nil {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, wt)
	default:
		writeErr(w, http.StatusNotFound, "未知 workers 子路径: "+sub[1])
	}
}

// postWorkerMessage POST /api/sessions/{id}/workers/messages: 路由 + 202。
func (s *Server) postWorkerMessage(w http.ResponseWriter, r *http.Request, wh WorkersHost, sessionID string) {
	var msg WorkerIncoming
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if strings.TrimSpace(msg.Text) == "" && len(msg.Attachments) == 0 {
		writeErr(w, http.StatusBadRequest, "text 不能为空")
		return
	}
	res, err := wh.SubmitWorkerMessage(r, sessionID, msg)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

func (s *Server) postWorkerInteraction(w http.ResponseWriter, r *http.Request, wh WorkersHost, sessionID, kind string) {
	ih, ok := wh.(WorkerInteractionHost)
	if !ok {
		writeErr(w, http.StatusNotFound, "本 host 未启用 worker 交互决议")
		return
	}
	if kind == "permission" {
		var body struct {
			ID                string          `json:"id"`
			Allow             bool            `json:"allow"`
			Message           string          `json:"message"`
			UpdatedInput      json.RawMessage `json:"updatedInput"`
			UpdatedInputSnake json.RawMessage `json:"updated_input"`
			Always            bool            `json:"always"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
			return
		}
		if strings.TrimSpace(body.ID) == "" {
			writeErr(w, http.StatusBadRequest, "id 不能为空")
			return
		}
		ui := body.UpdatedInput
		if len(ui) == 0 {
			ui = body.UpdatedInputSnake
		}
		if err := ih.ResolveWorkerPermission(sessionID, body.ID, body.Allow, body.Message, ui, body.Always); err != nil {
			writeWorkerInteractionErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	var body struct {
		ID        string          `json:"id"`
		Answers   json.RawMessage `json:"answers"`
		Cancelled bool            `json:"cancelled"`
		Message   string          `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if strings.TrimSpace(body.ID) == "" {
		writeErr(w, http.StatusBadRequest, "id 不能为空")
		return
	}
	if err := ih.ResolveWorkerQuestion(sessionID, body.ID, body.Answers, body.Cancelled, body.Message); err != nil {
		writeWorkerInteractionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeWorkerInteractionErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrWorkerInteractionNotPending):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrWorkerInteractionInvalidInput):
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		writeErr(w, http.StatusConflict, err.Error())
	}
}

// handleWorkerStream GET /api/sessions/{id}/stream?after=N —— 会话级 SSE。
// 多 worker 的事件复用一条流, seq 单调; 客户端断线重连带 after 续放,
// 越过缓冲窗口时服务端发 Reset 帧 + 全量 worker 快照。
func (s *Server) handleWorkerStream(w http.ResponseWriter, r *http.Request, wh WorkersHost, sessionID string) {
	if !wh.WorkerStreamExists(sessionID) {
		writeErr(w, http.StatusNotFound, "会话 "+sessionID+" 没有 worker 流 (先 POST 一条消息)")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "本响应不支持流式 (no http.Flusher)")
		return
	}
	after := 0
	if v := strings.TrimSpace(r.URL.Query().Get("after")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			after = n
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	send := func(frame WorkerStreamFrame, seq int) bool {
		payload, err := json.Marshal(frame)
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", seq, payload); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	ka := time.NewTicker(15 * time.Second)
	defer ka.Stop()

	for {
		events, latest, notify, gap, workers := wh.WorkerStreamSnapshot(sessionID, after)
		if gap {
			reset := WorkerStreamFrame{Reset: true, LatestSeq: latest, Workers: workers}
			if rh, ok := wh.(WorkerRecoveryHost); ok {
				if rec, err := rh.WorkerRecovery(sessionID); err == nil {
					reset.Recovery = rec
				}
			}
			if !send(reset, after+1) {
				return
			}
			after = latest
		}
		for i := range events {
			if !send(WorkerStreamFrame{Event: &events[i]}, events[i].Seq) {
				return
			}
			after = events[i].Seq
		}
		select {
		case <-r.Context().Done():
			return
		case <-ka.C:
			fmt.Fprint(w, ": ka\n\n")
			flusher.Flush()
		case <-notify:
		}
	}
}

// handleSlots 全局槽位: GET 快照 / PATCH 在线调整。
// PATCH body: {"enabled":..., "maxActive":..., "maxQueued":..., "maxWorkersPerSession":...}
func (s *Server) handleSlots(w http.ResponseWriter, r *http.Request) {
	wh := s.workersHost()
	if wh == nil {
		writeErr(w, http.StatusNotFound, "多 worker 未启用")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, wh.SlotsSnapshot())
	case http.MethodPatch:
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
			return
		}
		out, err := wh.ApplySlots(body)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "只支持 GET / PATCH")
	}
}

// handleWorkersGlobal GET /api/workers: 全进程 worker 监控面。
func (s *Server) handleWorkersGlobal(w http.ResponseWriter, r *http.Request) {
	wh := s.workersHost()
	if wh == nil {
		writeErr(w, http.StatusNotFound, "多 worker 未启用")
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "只支持 GET")
		return
	}
	writeJSON(w, http.StatusOK, wh.WorkersSnapshot())
}

// handleWorktreesGlobal GET /api/worktrees: 各仓 worktree 总览。
func (s *Server) handleWorktreesGlobal(w http.ResponseWriter, r *http.Request) {
	wh := s.workersHost()
	if wh == nil {
		writeErr(w, http.StatusNotFound, "多 worker 未启用")
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "只支持 GET")
		return
	}
	writeJSON(w, http.StatusOK, wh.WorktreesSnapshot())
}
