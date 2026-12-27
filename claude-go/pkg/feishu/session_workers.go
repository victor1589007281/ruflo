package feishu

// session_workers.go —— 会话级多 worker (slots/bunny) 的 feishu 侧装配:
//
//  1. Runtime 执行体 —— 每 worker 一个独立 Session (worker 会话 id 带 `:w:` 后缀,
//     身份经 workerSpecs 注入 specFor, createSessionWithClient 同一套装配逻辑零分叉);
//  2. LLM 路由分类器 —— apiClient.SimpleComplete + 三重护栏 (置信度/差距/超时);
//  3. sessionapi.WorkersHost 实现 —— Bot 实现它之后 sessionapi 的 workers/stream/
//     slots 端点自动通电 (判定方式与 RunArchiveHost 同套路)。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/anthropic/claude-go/pkg/admission"
	"github.com/anthropic/claude-go/pkg/engine"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/sessionworker"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
	"github.com/anthropic/claude-go/pkg/workspace"
)

// ── Runtime 执行体 ─────────────────────────────────────────────────────────

// sessionWorkerRuntime 一名 worker 的执行体: 独立 Session + 独立 QueryEngine。
// 与"每 chat_id 一个引擎"的旧模型同构 —— worker 会话就是一个普通会话, 只是
// chatID 带 `:w:` 后缀、身份 (cwd=worktree/模型) 由 workerSpecs 注入。
type sessionWorkerRuntime struct {
	sm           *SessionManager
	chatID       string
	workerID     string
	interactor   tool.Interactor
	confirmation tool.ConfirmationChecker
}

func (rt *sessionWorkerRuntime) RunStream(ctx context.Context, text string, emit func(sessionapi.Event)) (string, error) {
	return rt.run(ctx, text, nil, emit)
}

// RunStreamInput 带结构化附件 (图片/文本/引用) 的 turn 入口 (RuntimeInput 接口)。
func (rt *sessionWorkerRuntime) RunStreamInput(ctx context.Context, text string, attachments []sessionapi.Attachment, emit func(sessionapi.Event)) (string, error) {
	return rt.run(ctx, text, attachments, emit)
}

func (rt *sessionWorkerRuntime) run(ctx context.Context, text string, attachments []sessionapi.Attachment, emit func(sessionapi.Event)) (string, error) {
	text, blocks := workerAttachmentBlocks(text, attachments)
	sess := rt.sm.GetOrCreate(rt.chatID)
	ctx = rt.withTurnOverrides(ctx)
	return rt.sm.runSessionMessageStreamWithBlocks(ctx, sess, text, blocks, emit)
}

// withTurnOverrides 每轮按 worker 当前 spec 注入交互桥与权限档覆盖:
//   - Interactor/Confirmation 只能经 ctx 覆盖注入, 不能写共享 engine.Config
//     (worker 会话复用引擎, 每轮按 turn 隔离);
//   - PermissionMode 读最新 spec, 父会话 Ensure 改档后即使旧引擎未重建也立即生效;
//   - AllowSubagentInteractor 跟随 SubagentApproval (默认 true)。
func (rt *sessionWorkerRuntime) withTurnOverrides(ctx context.Context) context.Context {
	sp, has := rt.sm.specFor(rt.chatID)
	ov := engine.RunOverrides{Interactor: rt.interactor, Confirmation: rt.confirmation}
	if rt.interactor != nil {
		ov.AllowSubagentInteractor = workerSubagentApprovalOn(sp, has)
	}
	if has && sp.PermissionMode != "" {
		pm := types.PermissionMode(sp.PermissionMode)
		if types.ValidPermissionMode(pm) {
			ov.PermModeOverride = &pm
		}
	}
	return engine.WithRunOverrides(ctx, ov)
}

func workerSubagentApprovalOn(sp sessionapi.Spec, has bool) bool {
	if !has || sp.SubagentApproval == nil {
		return true
	}
	return *sp.SubagentApproval
}

// workerAttachmentBlocks 把附件转成多模态内容块与附加正文, 语义与 RC 的
// nativeBuildPromptBlocks 对齐 (URL 图片→image 块; 文本→正文附段; 其余→引用标注)。
func workerAttachmentBlocks(text string, attachments []sessionapi.Attachment) (string, []types.ContentBlock) {
	var blocks []types.ContentBlock
	for _, att := range attachments {
		switch {
		case strings.HasPrefix(strings.ToLower(att.MimeType), "image/") || att.Type == "image":
			if att.URL != "" {
				mt := att.MimeType
				if mt == "" {
					mt = "image/png"
				}
				blocks = append(blocks, types.ContentBlock{
					Type:   types.ContentBlockImage,
					Source: &types.MediaSource{Type: "url", MediaType: mt, URL: att.URL},
				})
			} else if att.Path != "" || att.Name != "" {
				label := att.Name
				if label == "" {
					label = att.Path
				} else if att.Path != "" && att.Path != att.Name {
					label = fmt.Sprintf("%s (%s)", att.Name, att.Path)
				}
				text += fmt.Sprintf("\n\n[图片附件: %s]", label)
			}
		case att.Type == "text" || att.Text != "":
			if strings.TrimSpace(att.Text) != "" {
				label := att.Name
				if label == "" {
					label = "attachment"
				}
				text += fmt.Sprintf("\n\n[附件 %s]\n%s", label, att.Text)
			}
		default:
			label := att.Name
			if label == "" {
				label = att.Path
			} else if att.Path != "" && att.Path != att.Name {
				label = fmt.Sprintf("%s (%s)", att.Name, att.Path)
			}
			if label == "" {
				label = att.URL
			}
			if label != "" {
				text += fmt.Sprintf("\n\n[附件引用: %s]", label)
			}
		}
	}
	return text, blocks
}

// Inject steer: 带 messageID 收执, turn 结束可回收未消费部分。
func (rt *sessionWorkerRuntime) Inject(messageID, text string) bool {
	sess := rt.sm.Get(rt.chatID)
	if sess == nil || sess.Engine == nil {
		return false
	}
	return sess.Engine.InjectMessageWithID(messageID, midRunMailMessage(text))
}

func (rt *sessionWorkerRuntime) RemoveInjected(messageID string) bool {
	sess := rt.sm.Get(rt.chatID)
	if sess == nil || sess.Engine == nil {
		return false
	}
	return sess.Engine.RemoveInjected(messageID)
}

// ReclaimLeftovers turn 结束时取走未消费 steer (Router 塞回 inbox 头)。
func (rt *sessionWorkerRuntime) ReclaimLeftovers() []sessionworker.InjectedLeftover {
	sess := rt.sm.Get(rt.chatID)
	if sess == nil || sess.Engine == nil {
		return nil
	}
	var out []sessionworker.InjectedLeftover
	for _, im := range sess.Engine.ReclaimLeftovers() {
		out = append(out, sessionworker.InjectedLeftover{
			MessageID: im.MessageID, Text: messageBlocksText(im.Message),
		})
	}
	return out
}

func (rt *sessionWorkerRuntime) Running() bool {
	sess := rt.sm.Get(rt.chatID)
	return sess != nil && sess.Engine != nil && sess.Engine.Running()
}

func (rt *sessionWorkerRuntime) WorktreePath() string {
	if sp, ok := rt.sm.specFor(rt.chatID); ok {
		return sp.Cwd
	}
	return ""
}

func (rt *sessionWorkerRuntime) Summary() string { return "" }
func (rt *sessionWorkerRuntime) Close()          {}

// messageBlocksText 把注入消息的文本块拼回纯文本 (回收入 inbox 时账本 Text 用)。
func messageBlocksText(m types.Message) string {
	var sb strings.Builder
	for _, b := range m.Content {
		if b.Type == types.ContentBlockText {
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

// sessionWorkerRuntimeFactory RuntimeFactory 实现 (cmd/claude-go 装配进 Router)。
type sessionWorkerRuntimeFactory struct {
	sm *SessionManager
}

// NewSessionWorkerRuntimeFactory 导出构造 (main 包装配 Router 用)。
func NewSessionWorkerRuntimeFactory(sm *SessionManager) sessionworker.RuntimeFactory {
	return &sessionWorkerRuntimeFactory{sm: sm}
}

// NewRuntime 登记 worker 身份 (specFor 读得到) 后返回执行体。不预建 Session —
// 构造是惰性的 (GetOrCreate 在首次 RunStream 时发生), 与槽位等待解耦。
func (f *sessionWorkerRuntimeFactory) NewRuntime(ctx context.Context, meta sessionworker.WorkerMeta) (sessionworker.Runtime, error) {
	chatID := WorkerChatID(meta.SessionID, meta.WorkerID)
	sp := sessionapi.Spec{ID: chatID}
	// worker 执行体必须继承父会话身份 (cwd / modelAlias / toolProfile / permissionMode /
	// 白名单 / 人格), 否则未显式带 worktree/modelAlias 的 worker 会退回全局默认 cwd、
	// 全局 default 权限档与按消息猜的 chat 工具档 (Bash 直接卡权限确认)。
	if parent, ok := f.sm.specFor(meta.SessionID); ok {
		sp = parent
		sp.ID = chatID
		if parent.AllowedTools != nil {
			cp := append([]string(nil), (*parent.AllowedTools)...)
			sp.AllowedTools = &cp
		}
	}
	if meta.WorktreePath != "" {
		sp.Cwd = meta.WorktreePath
	}
	if meta.ModelAlias != "" {
		sp.ModelAlias = meta.ModelAlias
	}
	f.sm.workerSpecs.Store(chatID, sp)
	return &sessionWorkerRuntime{
		sm:           f.sm,
		chatID:       chatID,
		workerID:     meta.WorkerID,
		interactor:   meta.Interactor,
		confirmation: meta.Confirmation,
	}, nil
}

// WorkerChatID worker 会话 id。`:` 在 ValidSessionID 字母表之外 —— worker 会话
// 天然过不了 HTTP 声明式写路径, 这正是执行体与会话资产的隔离机制。
func WorkerChatID(sessionID, workerID string) string { return sessionID + ":w:" + workerID }

// SessionAndWorker 反解 worker 会话 id (监控展示用)。
func SessionAndWorker(chatID string) (sessionID, workerID string, ok bool) {
	i := strings.Index(chatID, ":w:")
	if i <= 0 || i+3 >= len(chatID) {
		return "", "", false
	}
	return chatID[:i], chatID[i+3:], true
}

// ── LLM 路由分类器 ─────────────────────────────────────────────────────────

// workerLLMClassifier 用主模型做路由判定。三重护栏 (配置项在 sseWorkers 段):
//   - 置信度下限 (MinConfidence, 默认 0.72): LLM 自评的把握不足 → 不指派;
//   - 差距下限 (MinMargin, 默认 0.12): 与第二名的差距不足 → 不指派 (防掷硬币);
//   - 超时 (ClassifyTimeoutMs, 默认 1500): Router 侧 ctx 截止, 超时不指派。
//
// 任一护栏不过都返回 ("", 0, nil) —— Router 据此回落新 worker, 不硬指派。
type workerLLMClassifier struct {
	cli        simpleCompleter
	minConf    float64
	minMargin  float64
	maxContext int // 候选清单正文字节上限, 防爆 context
}

// SimpleCompleter 是 api.Client.SimpleComplete 的窄接口 (测试可替换)。
type simpleCompleter interface {
	SimpleComplete(ctx context.Context, systemPrompt, userPrompt string) (string, error)
}

const workerClassifySystem = `你是消息路由器。给定一条用户消息和若干 worker (各有摘要与触及过的文件), 判定该消息最应交给哪个 worker。
只输出 JSON: {"workerId":"w<N>"|"","confidence":0~1,"runnerUp":"w<M>"|"","margin":0~1}
规则:
- 消息与 worker 的工作内容/文件强相关 → 选它;
- 完全无关或没有把握 → workerId 置空字符串;
- confidence 是你对首选的把握; runnerUp 是第二名 (无则空串); margin = confidence - 第二名把握。`

func (c *workerLLMClassifier) Classify(ctx context.Context, text string, candidates []sessionworker.Candidate) (string, float64, error) {
	if c == nil || c.cli == nil || len(candidates) == 0 {
		return "", 0, nil
	}
	var sb strings.Builder
	sb.WriteString("候选 worker:\n")
	for _, cd := range candidates {
		line := fmt.Sprintf("- %s: %s", cd.WorkerID, cd.Summary)
		if len(cd.Files) > 0 {
			line += fmt.Sprintf(" | 文件: %s", strings.Join(cd.Files, ", "))
		}
		if cd.Busy {
			line += " | (在忙)"
		}
		sb.WriteString(line + "\n")
	}
	if c.maxContext > 0 && sb.Len() > c.maxContext {
		s := sb.String()[:c.maxContext]
		sb.Reset()
		sb.WriteString(s)
	}
	sb.WriteString("\n用户消息: " + text)

	out, err := c.cli.SimpleComplete(ctx, workerClassifySystem, sb.String())
	if err != nil {
		return "", 0, nil // 分类器失败不阻塞路由 —— 回落新 worker
	}
	var verdict struct {
		WorkerID   string  `json:"workerId"`
		Confidence float64 `json:"confidence"`
		RunnerUp   string  `json:"runnerUp"`
		Margin     float64 `json:"margin"`
	}
	// LLM 输出可能带 ```json 围栏, 取第一个 { 到最后一个 }。
	if i, j := strings.Index(out, "{"), strings.LastIndex(out, "}"); i >= 0 && j > i {
		out = out[i : j+1]
	}
	if err := json.Unmarshal([]byte(out), &verdict); err != nil {
		return "", 0, nil
	}
	id := strings.TrimSpace(verdict.WorkerID)
	if id == "" || verdict.Confidence < c.minConf {
		return "", 0, nil
	}
	// 差距护栏: margin 缺省时用 confidence 兜底 (单候选常见)。
	margin := verdict.Margin
	if verdict.RunnerUp != "" && margin <= 0 {
		margin = verdict.Confidence * 0.5 // 给了 runnerUp 却没给 margin 的保守折算
	}
	if margin < c.minMargin {
		return "", 0, nil
	}
	return id, verdict.Confidence, nil
}

// ── Bot 装配 ───────────────────────────────────────────────────────────────

// SetWorkerRouter 装配多 worker 三件套 (cmd/claude-go 在配置启用时调一次)。
// 三个组件同生同灭: 未启用时全部 nil, WorkersHost 判定照样通过接口断言,
// 端点层 404 —— 建成未通电的假开关。
func (sm *SessionManager) SetWorkerRouter(admit *admission.Controller, ws *workspace.Manager, rt *sessionworker.Router) {
	sm.workerAdmit = admit
	sm.workerWS = ws
	sm.workerRouter = rt
}

// WorkerAdmit / WorkerWS / WorkerRouter 访问器 (热加载与测试用)。
func (sm *SessionManager) WorkerAdmit() *admission.Controller  { return sm.workerAdmit }
func (sm *SessionManager) WorkerWS() *workspace.Manager        { return sm.workerWS }
func (sm *SessionManager) WorkerRouter() *sessionworker.Router { return sm.workerRouter }

// AssembleWorkerRouter 按 JSON 配置段装配多 worker 三件套 (cmd/claude-go 启动时
// 调一次)。sec 为 sseWorkers 段: nil 或 enabled=false → 不装配, 端点层 404
// (与 Bunny 方案的"默认不启用"一致 —— 这是显式 opt-in 能力)。
//
// 装配内容: admission 槽位控制器 (slots 段, 缺省默认 20 活跃/500 排队) +
// workspace 管理器 + Router (路由/收件箱/worktree/SSE 开关以 sseWorkers 段为准,
// 分类器用主 apiClient.SimpleComplete, repo 判定 v1 = 会话 spec 的 Cwd 非空)。
func AssembleWorkerRouter(sm *SessionManager, slots *SlotsSection, sec *SSEWorkersSection) *sessionworker.Router {
	if sm == nil || sec == nil || !sec.Enabled {
		return nil
	}
	admit := admission.NewController(applySlotsSection(admission.DefaultConfig(), slots))
	ws := workspace.NewManager()
	cfg := applySSEWorkersSection(sessionworker.DefaultConfig(), sec)
	// repo 判定 v1: 会话声明了 Cwd (工作目录) 即视为仓内会话, 允许 worktree 隔离。
	repoOf := func(sessionID string) (string, bool) {
		sp, ok := sm.specFor(sessionID)
		if !ok || sp.Cwd == "" {
			return "", false
		}
		return sp.Cwd, true
	}
	rt := sessionworker.NewRouter(cfg, admit, NewSessionWorkerRuntimeFactory(sm), ws,
		NewWorkerLLMClassifier(sm.apiClient, cfg), repoOf)
	// 会话状态持久化: <StateDir>/worker-router/<base64(sessionId)>.json。
	// 重启后恢复 worker 拓扑/账本/thread 粘性映射/安全 inbox, 在跑 turn 与未决
	// 交互 fail-closed 标 interrupted (进程内工具调用无法恢复)。
	stateRoot := strings.TrimSpace(sm.config.StateDir)
	if stateRoot == "" && strings.TrimSpace(sm.config.Cwd) != "" {
		stateRoot = filepath.Join(sm.config.Cwd, ".claude-go")
	}
	if stateRoot != "" {
		rt.SetStateDir(filepath.Join(stateRoot, "worker-router"))
	}
	sm.SetWorkerRouter(admit, ws, rt)
	log.Printf("[Workers] 多 worker 已装配: enabled=%v route=%v inbox=%v worktree=%v sse=%v slots(active=%d queued=%d) stateDir=%s",
		cfg.Enabled, cfg.Route, cfg.Inbox, cfg.Worktree, cfg.SSE,
		admit.Config().MaxActive, admit.Config().MaxQueued, rt.StateDir())
	return rt
}

// ── sessionapi.WorkersHost 实现 ────────────────────────────────────────────

func (sm *SessionManager) workerRouterOrErr() (*sessionworker.Router, error) {
	if sm == nil || sm.workerRouter == nil {
		return nil, fmt.Errorf("多 worker 未装配 (slots.sseWorkers 未启用)")
	}
	return sm.workerRouter, nil
}

// SubmitWorkerMessage POST /api/sessions/{id}/workers/messages。
func (sm *SessionManager) SubmitWorkerMessage(r *http.Request, sessionID string, msg sessionapi.WorkerIncoming) (*sessionapi.WorkerSubmission, error) {
	if err := sm.workerExternalGuardErr(sessionID); err != nil {
		return nil, err
	}
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return nil, err
	}
	res, err := router.Submit(r.Context(), sessionID, sessionworker.IncomingMessage{
		ID: msg.ID, Text: msg.Text, WorkerID: msg.WorkerID,
		ReplyTo: msg.ReplyTo, ThreadID: msg.ThreadID, From: msg.From,
		RequireWorktree: msg.RequireWorktree, ModelAlias: msg.ModelAlias, Delivery: msg.Delivery,
		Attachments: msg.Attachments, At: msg.At,
	})
	if err != nil {
		return nil, err
	}
	return &sessionapi.WorkerSubmission{
		MessageID: res.MessageID, WorkerID: res.WorkerID,
		Mode: res.Mode, State: res.State, SessionSeq: res.SessionSeq,
	}, nil
}

// ListWorkers GET /api/sessions/{id}/workers。
func (sm *SessionManager) ListWorkers(sessionID string) ([]sessionapi.WorkerInfo, error) {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return nil, err
	}
	infos := router.ListWorkers(sessionID)
	out := make([]sessionapi.WorkerInfo, 0, len(infos))
	for _, wi := range infos {
		out = append(out, workerInfoToAPI(wi))
	}
	return out, nil
}

// GetWorker GET /api/sessions/{id}/workers/{wid}。
func (sm *SessionManager) GetWorker(sessionID, workerID string) (*sessionapi.WorkerInfo, error) {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return nil, err
	}
	wi, err := router.GetWorker(sessionID, workerID)
	if err != nil {
		return nil, err
	}
	out := workerInfoToAPI(*wi)
	return &out, nil
}

func workerInfoToAPI(wi sessionworker.WorkerInfo) sessionapi.WorkerInfo {
	out := sessionapi.WorkerInfo{
		WorkerID:         wi.WorkerID,
		SessionID:        wi.SessionID,
		State:            wi.State,
		CreatedAt:        wi.CreatedAt,
		LastActive:       wi.LastActive,
		Turns:            wi.Turns,
		InboxLen:         wi.InboxLen,
		CurrentMessageID: wi.CurrentMsg,
		ModelAlias:       wi.ModelAlias,
		TouchedFiles:     wi.TouchedFile,
		Pending:          wi.Pending,
		PendingCount:     wi.PendingCount,
	}
	if wi.Worktree != nil {
		out.Worktree = &sessionapi.WorktreeView{
			Name: wi.Worktree.Name, Path: wi.Worktree.Path,
			Branch: wi.Worktree.Branch, State: wi.Worktree.State,
			Checkpoint: wi.Worktree.Checkpoint,
		}
	}
	return out
}

// CancelWorker POST /api/sessions/{id}/workers/{wid}/cancel。
func (sm *SessionManager) CancelWorker(sessionID, workerID string) error {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return err
	}
	if err := router.CancelWorker(sessionID, workerID); err != nil {
		return err
	}
	// 会话级 worker 停掉后, worker 会话本体也一并卸载 (历史在 transcript 里,
	// 下次同名 worker 重建时按 spec 读回 —— 与 Ensure 改身份的卸载同一纪律)。
	sm.workerSpecs.Delete(WorkerChatID(sessionID, workerID))
	sm.mu.Lock()
	delete(sm.sessions, WorkerChatID(sessionID, workerID))
	sm.mu.Unlock()
	return nil
}

// IntegrateWorker POST /api/sessions/{id}/workers/{wid}/integrate {confirm}。
func (sm *SessionManager) IntegrateWorker(sessionID, workerID string, confirm bool) (map[string]any, error) {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return nil, err
	}
	return router.IntegrateWorker(sessionID, workerID, confirm)
}

// WorkerWorktree GET /api/sessions/{id}/workers/{wid}/worktree。
func (sm *SessionManager) WorkerWorktree(sessionID, workerID string) (*sessionapi.WorktreeView, error) {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return nil, err
	}
	wt, err := router.WorkerWorktree(sessionID, workerID)
	if err != nil {
		return nil, err
	}
	return &sessionapi.WorktreeView{
		Name: wt.Name, Path: wt.Path, Branch: wt.Branch,
		State: wt.State, Checkpoint: wt.Checkpoint,
	}, nil
}

// CancelWorkerMessage 取消一条未消费消息。
func (sm *SessionManager) CancelWorkerMessage(sessionID, messageID string) error {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return err
	}
	return router.CancelMessage(sessionID, messageID)
}

// ReassignWorkerMessage 消费前改派。
func (sm *SessionManager) ReassignWorkerMessage(sessionID, messageID, targetWorkerID string) error {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return err
	}
	return router.ReassignMessage(sessionID, messageID, targetWorkerID)
}

// ResolveWorkerPermission / ResolveWorkerQuestion 决议任一名 worker 的未决交互。
func (sm *SessionManager) ResolveWorkerPermission(sessionID, id string, allow bool, message string, updatedInput json.RawMessage, always bool) error {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return err
	}
	return router.ResolveWorkerPermission(sessionID, id, allow, message, updatedInput, always)
}

func (sm *SessionManager) ResolveWorkerQuestion(sessionID, id string, answers json.RawMessage, cancelled bool, message string) error {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return err
	}
	return router.ResolveWorkerQuestion(sessionID, id, answers, cancelled, message)
}

// WorkerRecovery / DismissWorkerRecovery / WorkerLatestSeq 重启恢复现场。
func (sm *SessionManager) WorkerRecovery(sessionID string) (*sessionapi.WorkerRecovery, error) {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return nil, err
	}
	return router.WorkerRecovery(sessionID)
}

func (sm *SessionManager) DismissWorkerRecovery(sessionID string) error {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return err
	}
	return router.DismissWorkerRecovery(sessionID)
}

func (sm *SessionManager) WorkerLatestSeq(sessionID string) int {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return 0
	}
	return router.WorkerLatestSeq(sessionID)
}

// WorkerStreamSnapshot 会话 SSE 快照 (gap → Reset 帧)。
func (sm *SessionManager) WorkerStreamSnapshot(sessionID string, after int) ([]sessionapi.WorkerEvent, int, chan struct{}, bool, []sessionapi.WorkerInfo) {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return nil, 0, nil, false, nil
	}
	events, latest, notify, gap, workers := router.StreamSnapshot(sessionID, after)
	out := make([]sessionapi.WorkerEvent, 0, len(events))
	for _, ev := range events {
		out = append(out, sessionapi.WorkerEvent{
			Seq: ev.Seq, Kind: ev.Kind, SessionID: ev.SessionID,
			WorkerID: ev.WorkerID, MessageID: ev.MessageID, Mode: ev.Mode,
			Text: ev.Text, Tool: ev.Tool, Input: ev.Input, Result: ev.Result,
			Status: ev.Status, Error: ev.Error, Interaction: ev.Interaction, At: ev.At,
		})
	}
	var winfos []sessionapi.WorkerInfo
	if gap && len(workers) > 0 {
		winfos = make([]sessionapi.WorkerInfo, 0, len(workers))
		for _, wi := range workers {
			winfos = append(winfos, workerInfoToAPI(wi))
		}
	}
	return out, latest, notify, gap, winfos
}

// WorkerStreamExists .
func (sm *SessionManager) WorkerStreamExists(sessionID string) bool {
	if sm == nil || sm.workerRouter == nil {
		return false
	}
	return sm.workerRouter.StreamExists(sessionID)
}

// WorkersSnapshot GET /api/workers: 全进程监控面。
func (sm *SessionManager) WorkersSnapshot() any {
	router, err := sm.workerRouterOrErr()
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	return router.WorkersSnapshot()
}

// SlotsSnapshot GET /api/slots。
func (sm *SessionManager) SlotsSnapshot() any {
	if sm == nil || sm.workerAdmit == nil {
		return map[string]any{"enabled": false}
	}
	return sm.workerAdmit.Snapshot()
}

// ApplySlots PATCH /api/slots: 在线调整 (缩容不回溯已授予 Lease —— admission.Apply 语义)。
func (sm *SessionManager) ApplySlots(body map[string]any) (any, error) {
	if sm == nil || sm.workerAdmit == nil {
		return nil, fmt.Errorf("槽位控制器未装配")
	}
	cur := sm.workerAdmit.Config()
	cfg := admission.Config{
		Enabled:              cur.Enabled,
		MaxActive:            cur.MaxActive,
		MaxQueued:            cur.MaxQueued,
		MaxWorkersPerSession: cur.MaxWorkersPerSession,
	}
	if v, ok := body["enabled"].(bool); ok {
		cfg.Enabled = v
	}
	if v, ok := body["maxActive"].(float64); ok {
		cfg.MaxActive = int(v)
	}
	if v, ok := body["maxQueued"].(float64); ok {
		cfg.MaxQueued = int(v)
	}
	if v, ok := body["maxWorkersPerSession"].(float64); ok {
		cfg.MaxWorkersPerSession = int(v)
	}
	snap, err := sm.workerAdmit.Apply(cfg, "api")
	if err != nil {
		return nil, err
	}
	return snap, nil
}

// WorktreesSnapshot GET /api/worktrees: 登记在册的全部 worktree。
func (sm *SessionManager) WorktreesSnapshot() any {
	if sm == nil || sm.workerWS == nil {
		return map[string]any{"worktrees": []any{}}
	}
	list := sm.workerWS.List("")
	out := make([]map[string]any, 0, len(list))
	for _, info := range list {
		out = append(out, map[string]any{
			"repo":         info.Repo,
			"sessionId":    info.SessionID,
			"workerId":     info.WorkerID,
			"name":         info.Name,
			"path":         info.Path,
			"branch":       info.Branch,
			"state":        info.State,
			"checkpoint":   info.Checkpoint,
			"createdAt":    info.CreatedAt,
			"integratedAt": info.IntegratedAt,
		})
	}
	return map[string]any{"worktrees": out, "count": len(out)}
}

// ── 配置 ───────────────────────────────────────────────────────────────────

// applySlotsSection 把 slots 段字段覆盖到 base 上 (nil 段不动)。语义:
// Enabled 指针非 nil 即覆盖 (显式 false 生效); 数值字段 >0 才覆盖 —— JSON 缺省
// 零值不擦除现有值 (PATCH 式, 同 Admission PATCH 端点的口径)。
func applySlotsSection(base admission.Config, sec *SlotsSection) admission.Config {
	if sec == nil {
		return base
	}
	if sec.Enabled != nil {
		base.Enabled = *sec.Enabled
	}
	if sec.MaxActive > 0 {
		base.MaxActive = sec.MaxActive
	}
	if sec.MaxQueued > 0 {
		base.MaxQueued = sec.MaxQueued
	}
	if sec.MaxWorkersPerSession > 0 {
		base.MaxWorkersPerSession = sec.MaxWorkersPerSession
	}
	return base
}

// applySSEWorkersSection 把 sseWorkers 段字段覆盖到 base 上 (nil 段不动)。
// 与 slots 段不同, 这里的 bool 全部"段在 = 段为准" (零值即显式关) —— 该段是
// 整套多 worker 的开关组, "段缺省某个 bool" 与 "显式关掉" 在 JSON 里无法区分,
// 而关掉是合法诉求; 能区分的是"整段缺失" (= 不动)。
func applySSEWorkersSection(base sessionworker.Config, sec *SSEWorkersSection) sessionworker.Config {
	if sec == nil {
		return base
	}
	base.Enabled = sec.Enabled
	base.Route = sec.Route
	base.Inbox = sec.Inbox
	base.Worktree = sec.Worktree
	base.SSE = sec.SSE
	if sec.MinConfidence > 0 {
		base.MinConfidence = sec.MinConfidence
	}
	if sec.MinMargin > 0 {
		base.MinMargin = sec.MinMargin
	}
	if sec.ClassifyTimeoutMs > 0 {
		base.ClassifyTimeoutMs = sec.ClassifyTimeoutMs
	}
	if sec.MaxWorkersPerSession > 0 {
		base.MaxWorkersPerSession = sec.MaxWorkersPerSession
	}
	return base
}

// NewWorkerLLMClassifier 分类器构造 (配置注入)。
func NewWorkerLLMClassifier(cli simpleCompleter, cfg sessionworker.Config) sessionworker.Classifier {
	if cli == nil {
		return nil
	}
	return &workerLLMClassifier{
		cli:        cli,
		minConf:    cfg.MinConfidence,
		minMargin:  cfg.MinMargin,
		maxContext: 4096,
	}
}
