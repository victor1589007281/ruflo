package botapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

const superBotEmptyWrapPrefix = "已执行部分操作，模型整理回复未完成："

const partialWarningPrefix = "⚠️ 本轮执行超时或中断，以下仅为中断前部分输出（非完整结论）：\n\n"

func superTurnTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("BOT_SUPER_TURN_TIMEOUT"))
	if raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return 15 * time.Minute
}

func isTimeoutTurnErr(err error, ctxErr error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctxErr, context.DeadlineExceeded) {
		return true
	}
	if err != nil {
		s := strings.ToLower(err.Error())
		if strings.Contains(s, "deadline exceeded") || strings.Contains(s, "timeout") || strings.Contains(s, "超时") {
			return true
		}
	}
	return false
}

func nonNilChatReceipts(r []botcontract.ChatReceipt) []botcontract.ChatReceipt {
	if r == nil {
		return []botcontract.ChatReceipt{}
	}
	return r
}

// partialTextFromReply 提取真实部分输出：去掉 RunSuperBotTurn 在空回复时拼的合成包装，并剥离契约 JSON 外壳。
func partialTextFromReply(reply string) string {
	trim := strings.TrimSpace(reply)
	if trim == "" || strings.HasPrefix(trim, superBotEmptyWrapPrefix) {
		return ""
	}
	parts := botcontract.ParseReportMarkdown(trim)
	if md := strings.TrimSpace(parts.Markdown); md != "" {
		return md
	}
	return trim
}

func cleanSuccessBubbleText(reply string) string {
	parts := botcontract.ParseReportMarkdown(reply)
	if parts.IsJSON && strings.TrimSpace(parts.Markdown) != "" {
		return strings.TrimSpace(parts.Markdown)
	}
	return reply
}

func composeTurnWarningText(partialText, errStr string) string {
	partialText = strings.TrimSpace(partialText)
	if partialText != "" {
		return partialWarningPrefix + partialText
	}
	errStr = strings.TrimSpace(errStr)
	if errStr == "" {
		errStr = "执行异常中断"
	}
	return "⚠️ 本轮执行超时或中断（未产出完整结论）：" + truncateRunes(errStr, 200)
}

func superTurnItemIDs(items []botcontract.BotItem) []string {
	ids := make([]string, 0, len(items))
	for _, it := range items {
		if it.ID != "" {
			ids = append(ids, it.ID)
		}
	}
	return ids
}

func superTurnErrText(runErr error, ctxErr error) string {
	if runErr != nil && strings.TrimSpace(runErr.Error()) != "" {
		return runErr.Error()
	}
	if ctxErr != nil {
		return ctxErr.Error()
	}
	return "Super Bot 本轮执行未正常完成"
}

// findRecentSuperRunID 尽力找到本轮 Super Bot 对应的 sbrun_ run（找不到返回空字符串，契约允许 runId 为空）。
func (s *Server) findRecentSuperRunID(ctx context.Context, uid, prompt string, startedUnix int64) string {
	runs, err := s.store.ListRuns(ctx, uid, botcontract.SuperBotSubjectKey, nil, 10)
	if err != nil || len(runs) == 0 {
		return ""
	}
	var fallback string
	for _, r := range runs {
		ts := parseUnixSec(r.CreatedAt)
		if ts > 0 && ts < startedUnix-5 {
			continue
		}
		if r.Prompt == prompt {
			return r.ID
		}
		if fallback == "" {
			fallback = r.ID
		}
	}
	return fallback
}

type asyncSuperTurnJob struct {
	userID      string
	text        string
	contextKeys []string
	attachments []botcontract.ChatAttachment
	turnID      string
	userSeq     int64
	startedAt   int64
	timeout     time.Duration
	bgCtx       context.Context
}

// runSuperBotTurn 统一带附件的 Super Bot 轮调用：运行时支持 Suopport 附件接口则带附件；
// 带附件但运行时不支持时返回明确错误（绝不静默丢附件）。
func (s *Server) runSuperBotTurn(ctx context.Context, userID, userText string, contextKeys []string, attachments []botcontract.ChatAttachment) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
	if len(attachments) == 0 {
		return s.rt.RunSuperBotTurn(ctx, userID, userText, contextKeys)
	}
	port, ok := s.rt.(SuperBotAttachmentsPort)
	if !ok {
		return "", nil, nil, errSuperBotAttachmentsUnsupported
	}
	return port.RunSuperBotTurnWithAttachments(ctx, userID, userText, contextKeys, attachments)
}

var errSuperBotAttachmentsUnsupported = errors.New("当前运行时版本不支持 Super Bot 附件输入，请稍后重试或升级 claude-go")

// handleAsyncChat 非 fast-path 异步分支：先落 user 消息拿 userSeq，立即 202，后台用脱离取消的 ctx 跑 Super Bot。
func (s *Server) handleAsyncChat(ctx context.Context, w http.ResponseWriter, uid string, req botcontract.ChatRequest) {
	if s.rt == nil {
		// 引擎未就绪时保持同步 200 提示（BFF 兼容 200 非异步响应）。
		um := s.appendUserChat(ctx, uid, req.Text, req.MessageID)
		replyText := "对话执行引擎尚未就绪；你仍可使用「批准」「派只蜜蜂…」「延后30分」等快捷指令直接操作桌面。"
		rm := s.appendAssistantChat(ctx, uid, &botcontract.ChatMessage{Role: "assistant", Kind: "text", Text: replyText})
		seq, _ := s.store.LatestSeq(ctx, uid)
		writeJSONStatus(w, http.StatusOK, botcontract.ChatResponse{OK: true, UserMessage: um, Reply: rm, Seq: seq})
		return
	}

	s.asyncBusyMu.Lock()
	if s.asyncBusy[uid] {
		s.asyncBusyMu.Unlock()
		writeJSONStatus(w, http.StatusConflict, map[string]any{"ok": false, "error": "busy"})
		return
	}
	s.asyncBusy[uid] = true
	s.asyncBusyMu.Unlock()

	um := s.appendUserChatWithAttachments(ctx, uid, req.Text, req.MessageID, req.Attachments)
	userSeq := int64(0)
	if um != nil {
		userSeq = um.Seq
	}
	if userSeq <= 0 {
		userSeq, _ = s.store.LatestSeq(ctx, uid)
	}

	turnID := newID("turn")
	startedUnix := time.Now().Unix()
	job := asyncSuperTurnJob{
		userID:      uid,
		text:        req.Text,
		contextKeys: append([]string(nil), req.ContextKeys...),
		attachments: append([]botcontract.ChatAttachment(nil), req.Attachments...),
		turnID:      turnID,
		userSeq:     userSeq,
		startedAt:   startedUnix,
		timeout:     superTurnTimeout(),
		bgCtx:       context.WithoutCancel(ctx),
	}

	s.saveChatTurn(chatTurnRecord{
		TurnID:    turnID,
		UserID:    uid,
		State:     "running",
		UserSeq:   userSeq,
		StartedAt: startedUnix,
		UpdatedAt: startedUnix,
	})

	go s.runAsyncSuperTurn(job)

	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"ok":       true,
		"accepted": true,
		"turnId":   turnID,
		"runId":    "",
		"userSeq":  userSeq,
	})
}

// runAsyncSuperTurn 严格按顺序收口：先把 assistant 消息（正常回复或 ⚠️ 部分输出）落库完毕，再写 maxSeq 与终态。
func (s *Server) runAsyncSuperTurn(job asyncSuperTurnJob) {
	// busy 释放放在最外层的 defer（最后执行），保证终态已可被查询到才放行同一用户下一轮。
	defer func() {
		s.asyncBusyMu.Lock()
		delete(s.asyncBusy, job.userID)
		s.asyncBusyMu.Unlock()
	}()

	// 脱离 HTTP 请求取消（客户端断开/202 返回后继续跑，同时保留上下文里的链路值）；所有后台落库统一使用带超时的背景 ctx。
	bgBase := job.bgCtx
	if bgBase == nil {
		bgBase = context.WithoutCancel(context.Background())
	}

	finalRec := func() (rec chatTurnRecord) {
		rec = chatTurnRecord{
			TurnID:    job.turnID,
			UserID:    job.userID,
			UserSeq:   job.userSeq,
			StartedAt: job.startedAt,
		}
		defer func() {
			if r := recover(); r != nil {
				errStr := "Super Bot 后台回合异常中断"
				dbCtx, cancel := context.WithTimeout(bgBase, 30*time.Second)
				warnText := composeTurnWarningText("", errStr)
				_, _ = s.store.AppendChat(dbCtx, job.userID, &botcontract.ChatMessage{Role: "assistant", Kind: "text", Text: warnText})
				maxSeq, _ := s.store.LatestSeq(dbCtx, job.userID)
				cancel()
				rec.State = "failed"
				rec.Error = errStr
				rec.Partial = false
				rec.PartialText = ""
				rec.Reply = ""
				rec.MaxSeq = maxSeq
				rec.FinishedAt = time.Now().Unix()
				rec.UpdatedAt = rec.FinishedAt
			}
		}()

		turnCtx, cancel := context.WithTimeout(bgBase, job.timeout)
		replyText, items, receipts, runErr := s.runSuperBotTurn(turnCtx, job.userID, job.text, job.contextKeys, job.attachments)
		ctxErr := turnCtx.Err()
		cancel()

		dbCtx, dbCancel := context.WithTimeout(bgBase, 60*time.Second)
		defer dbCancel()

		runID := s.findRecentSuperRunID(dbCtx, job.userID, job.text, job.startedAt)
		nowUnix := time.Now().Unix()
		rec.RunID = runID
		rec.FinishedAt = nowUnix
		rec.UpdatedAt = nowUnix

		if runErr != nil || ctxErr != nil {
			errStr := superTurnErrText(runErr, ctxErr)
			partialText := partialTextFromReply(replyText)
			partial := strings.TrimSpace(partialText) != ""
			warnText := composeTurnWarningText(partialText, errStr)
			_, _ = s.store.AppendChat(dbCtx, job.userID, &botcontract.ChatMessage{
				Role:     "assistant",
				Kind:     "text",
				Text:     warnText,
				ItemIDs:  superTurnItemIDs(items),
				Receipts: nonNilChatReceipts(receipts),
			})
			// 先落 assistant 消息与卡片，再取 maxSeq 并写终态。
			maxSeq, _ := s.store.LatestSeq(dbCtx, job.userID)
			rec.State = "failed"
			rec.Error = errStr
			rec.Partial = partial
			rec.PartialText = partialText
			rec.Reply = ""
			rec.MaxSeq = maxSeq
			return rec
		}

		cleanMD := ""
		if parts := botcontract.ParseReportMarkdown(replyText); strings.TrimSpace(parts.Markdown) != "" {
			cleanMD = strings.TrimSpace(parts.Markdown)
		} else {
			cleanMD = strings.TrimSpace(replyText)
		}
		bubbleText := cleanMD
		if bubbleText == "" {
			bubbleText = "已收到，正在为你跟进。"
		}
		rm, err := s.store.AppendChat(dbCtx, job.userID, &botcontract.ChatMessage{
			Role:     "assistant",
			Kind:     "text",
			Text:     bubbleText,
			ItemIDs:  superTurnItemIDs(items),
			Receipts: nonNilChatReceipts(receipts),
		})
		if err != nil || rm == nil {
			log.Printf("[botapi] async super turn %s append assistant failed: %v", job.turnID, err)
		}
		maxSeq, _ := s.store.LatestSeq(dbCtx, job.userID)
		rec.State = "completed"
		rec.Reply = cleanMD
		rec.Partial = false
		rec.PartialText = ""
		rec.Error = ""
		rec.MaxSeq = maxSeq
		return rec
	}()

	s.saveChatTurn(finalRec)
}

func (s *Server) handleSyncSuperBotChat(ctx context.Context, w http.ResponseWriter, uid string, req botcontract.ChatRequest) {
	um := s.appendUserChatWithAttachments(ctx, uid, req.Text, req.MessageID, req.Attachments)
	if s.rt == nil {
		replyText := "对话执行引擎尚未就绪；你仍可使用「批准」「派只蜜蜂…」「延后30分」等快捷指令直接操作桌面。"
		rm := s.appendAssistantChat(ctx, uid, &botcontract.ChatMessage{Role: "assistant", Kind: "text", Text: replyText})
		seq, _ := s.store.LatestSeq(ctx, uid)
		writeJSONStatus(w, http.StatusOK, botcontract.ChatResponse{OK: true, UserMessage: um, Reply: rm, Seq: seq})
		return
	}

	// 脱离 HTTP 断连取消 + BOT_SUPER_TURN_TIMEOUT（默认 15m，替代旧 90s）。
	turnCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), superTurnTimeout())
	replyText, items, receipts, runErr := s.runSuperBotTurn(turnCtx, uid, req.Text, req.ContextKeys, req.Attachments)
	ctxErr := turnCtx.Err()
	cancel()

	dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer dbCancel()

	// err != nil 或超时取消：即使 items/receipts/replyText 非空也绝不伪装 200 成功。
	if runErr != nil || ctxErr != nil {
		errStr := superTurnErrText(runErr, ctxErr)
		partialText := partialTextFromReply(replyText)
		warnText := composeTurnWarningText(partialText, errStr)
		_, _ = s.store.AppendChat(dbCtx, uid, &botcontract.ChatMessage{
			Role:     "assistant",
			Kind:     "text",
			Text:     warnText,
			ItemIDs:  superTurnItemIDs(items),
			Receipts: nonNilChatReceipts(receipts),
		})
		status := http.StatusBadGateway
		if isTimeoutTurnErr(runErr, ctxErr) {
			status = http.StatusGatewayTimeout
		}
		writeJSONStatus(w, status, map[string]any{
			"ok":          false,
			"error":       errStr,
			"partialText": partialText,
			"receipts":    nonNilChatReceipts(receipts),
		})
		return
	}

	bubbleText := cleanSuccessBubbleText(replyText)
	if strings.TrimSpace(bubbleText) == "" {
		bubbleText = "已收到，正在为你跟进。"
	}
	itemIDs := superTurnItemIDs(items)
	rm, _ := s.store.AppendChat(dbCtx, uid, &botcontract.ChatMessage{
		Role:     "assistant",
		Kind:     "text",
		Text:     bubbleText,
		ItemIDs:  itemIDs,
		Receipts: receipts,
	})
	if rm == nil {
		rm = &botcontract.ChatMessage{Role: "assistant", Kind: "text", Text: bubbleText, ItemIDs: itemIDs}
	}
	if len(items) > 0 {
		byID := make(map[string]botcontract.BotItem, len(items))
		for _, it := range items {
			byID[it.ID] = it
		}
		ordered := make([]botcontract.BotItem, 0, len(items))
		for _, id := range itemIDs {
			if it, ok := byID[id]; ok {
				ordered = append(ordered, it)
			}
		}
		rm.Items = ordered
	}

	seq, _ := s.store.LatestSeq(dbCtx, uid)
	writeJSONStatus(w, http.StatusOK, botcontract.ChatResponse{
		OK:          true,
		UserMessage: um,
		Reply:       rm,
		Items:       nonNilItems(items),
		Receipts:    receipts,
		FastPath:    "",
		Seq:         seq,
	})
}
