package botapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// executeAction 执行桌面动作（供 /api/bot/actions、/api/bot/dispatch 及内部复用）。
func (s *Server) executeAction(ctx context.Context, userID string, req botcontract.ActionRequest) botcontract.ActionResponse {
	return s.executeActionWithOpts(ctx, userID, req, false)
}

func (s *Server) executeActionWithOpts(ctx context.Context, userID string, req botcontract.ActionRequest, fromChat bool) botcontract.ActionResponse {
	// 1. 幂等：同一 user 的 actionId 命中成功缓存直接返回。
	// 失败响应不缓存：dispatch 等动作可能因 workers_active 这类瞬时错误失败，
	// 调用方用同一 actionId 重试时应该重新执行，而不是永远回放旧错误。
	if req.ActionID != "" {
		if cached, err := s.store.FindActionResult(ctx, userID, req.ActionID); err == nil && cached != nil && cached.OK {
			return *cached
		}
	}

	res := s.dispatchActionKind(ctx, userID, req, fromChat)
	s.observeActionMetrics(req.Kind, res)
	if res.Seq == 0 {
		res.Seq, _ = s.store.LatestSeq(ctx, userID)
	}

	// 只保存成功结果；旧版留下的失败回执会在成功后被覆盖（见 SaveActionResult）。
	if req.ActionID != "" && res.OK {
		if err := s.store.SaveActionResult(ctx, userID, req.ActionID, req.Kind, &res); err != nil {
			log.Printf("[botapi] SaveActionResult failed: %v", err)
		}
	}
	return res
}

func (s *Server) dispatchActionKind(ctx context.Context, userID string, req botcontract.ActionRequest, fromChat bool) botcontract.ActionResponse {
	switch req.Kind {
	case "approve_item", "answer_option", "answer_text":
		return s.actApproveSingle(ctx, userID, req, fromChat)
	case "approve_batch":
		return s.actApproveBatch(ctx, userID, req, fromChat)
	case "reject_item":
		return s.actReject(ctx, userID, req, fromChat)
	case "snooze_item", "snooze_batch":
		return s.actSnooze(ctx, userID, req, fromChat)
	case "supersede_item":
		return s.actSupersede(ctx, userID, req, fromChat)
	case "dispatch":
		return s.actDispatch(ctx, userID, req)
	case "nudge":
		return s.actNudge(ctx, userID, req, fromChat)
	case "set_focus":
		return s.actSetFocus(ctx, userID, req)
	case botcontract.ActionKindTriageItem:
		return s.actTriageItem(ctx, userID, req)
	default:
		return botcontract.ActionResponse{OK: false, Message: "不支持的 action kind: " + req.Kind}
	}
}

func expectVersion(req botcontract.ActionRequest) int64 {
	if req.Version != nil {
		return *req.Version
	}
	return 0
}

func itemIDsOf(req botcontract.ActionRequest) []string {
	if len(req.ItemIDs) > 0 {
		return append([]string(nil), req.ItemIDs...)
	}
	if req.ItemID != "" {
		return []string{req.ItemID}
	}
	return nil
}

func classifyItemErr(err error) string {
	switch {
	case errors.Is(err, botcontract.ErrVersionConflict):
		return "version_conflict"
	case errors.Is(err, botcontract.ErrInvalidState):
		return "invalid_state"
	case errors.Is(err, botcontract.ErrNotFound):
		return "not_found"
	case errors.Is(err, botcontract.ErrConfirmTokenInvalid):
		return "confirm_token_invalid"
	case errors.Is(err, botcontract.ErrInvalidInput):
		return "invalid_input"
	default:
		return "error"
	}
}

// computeActionHash 计算动作指纹（排除 ActionID 与 ConfirmToken，服务端与 confirm 复算共用）。
func computeActionHash(req botcontract.ActionRequest) string {
	ids := itemIDsOf(req)
	sort.Strings(ids)
	parts := []string{req.Kind, strings.Join(ids, ","), req.OptionID, req.Text}
	if req.Kind == botcontract.ActionKindTriageItem {
		parts = append(parts, req.Mode)
	}
	if req.Dispatch != nil {
		b, _ := json.Marshal(req.Dispatch)
		parts = append(parts, string(b))
	}
	if req.SubjectKey != "" {
		parts = append(parts, req.SubjectKey)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:])
}

// checkConfirm 处理不可逆二次确认。
// proceed=true 表示凭证已消费可继续执行；proceed=false 时调用方应直接返回 resp（requireConfirm 或失败）。
func (s *Server) checkConfirm(ctx context.Context, userID string, req botcontract.ActionRequest, itemIDs []string, summary string) (proceed bool, resp botcontract.ActionResponse) {
	hash := computeActionHash(req)
	if req.ConfirmToken == "" {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return false, botcontract.ActionResponse{OK: false, Message: "生成随机确认凭证失败"}
		}
		plain := hex.EncodeToString(raw[:])
		expiresAt := s.now().UTC().Add(5 * time.Minute)
		if err := s.store.CreateConfirmToken(ctx, userID, plain, hash, summary, expiresAt); err != nil {
			return false, botcontract.ActionResponse{OK: false, Message: "创建确认凭证失败: " + err.Error()}
		}
		return false, botcontract.ActionResponse{
			OK:              true,
			RequiresConfirm: true,
			ConfirmToken:    plain,
			Summary:         summary,
			ExpiresAt:       expiresAt.UTC().Format(time.RFC3339Nano),
		}
	}

	if err := s.store.ConsumeConfirmToken(ctx, userID, req.ConfirmToken, hash); err != nil {
		results := make([]botcontract.ActionResult, 0, len(itemIDs))
		if len(itemIDs) == 0 {
			results = append(results, botcontract.ActionResult{OK: false, Code: "confirm_token_invalid", Error: err.Error()})
		} else {
			for _, id := range itemIDs {
				results = append(results, botcontract.ActionResult{ItemID: id, OK: false, Code: "confirm_token_invalid", Error: err.Error()})
			}
		}
		return false, botcontract.ActionResponse{OK: false, Message: "确认凭证无效或已过期", Results: results}
	}
	return true, botcontract.ActionResponse{}
}

// resumeAsync 异步恢复 item 对应会话（6 分钟超时 + recover 保护）。
func (s *Server) resumeAsync(userID string, it *botcontract.BotItem) {
	if s.rt == nil || it == nil {
		return
	}
	if it.SessionID == "" && it.RunID == "" {
		return
	}
	itemID := it.ID
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[botapi] ResumeForItem panic recovered: %v", r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		_, _ = s.rt.ResumeForItem(ctx, userID, itemID)
	}()
}

func pickDefaultOption(opts []botcontract.Option) botcontract.Option {
	for _, o := range opts {
		if o.Style == "primary" {
			return o
		}
	}
	if len(opts) > 0 {
		return opts[0]
	}
	return botcontract.Option{}
}

// doApproveOne 对已确认可执行的项执行批准/回答（不含不可逆检查）。
func (s *Server) doApproveOne(ctx context.Context, userID string, req botcontract.ActionRequest, itemID string) (*botcontract.BotItem, botcontract.ActionResult) {
	cur, err := s.store.GetItem(ctx, userID, itemID)
	if err != nil {
		return nil, botcontract.ActionResult{ItemID: itemID, OK: false, Code: classifyItemErr(err), Error: err.Error()}
	}
	optID := req.OptionID
	if optID == "" && req.Kind != "answer_text" && len(cur.Options) > 0 {
		optID = pickDefaultOption(cur.Options).ID
	}
	_, upd, err := s.store.AnswerQuestionForItem(ctx, userID, itemID, optID, req.Text, expectVersion(req), "human")
	if err != nil {
		return nil, botcontract.ActionResult{ItemID: itemID, OK: false, Code: classifyItemErr(err), Error: err.Error()}
	}
	if upd == nil {
		upd = cur
	}
	s.resumeAsync(userID, upd)
	return upd, botcontract.ActionResult{ItemID: itemID, OK: true, Version: upd.Version}
}

func (s *Server) actApproveSingle(ctx context.Context, userID string, req botcontract.ActionRequest, fromChat bool) botcontract.ActionResponse {
	ids := itemIDsOf(req)
	if len(ids) == 0 || ids[0] == "" {
		return botcontract.ActionResponse{OK: false, Message: "itemId 不能为空", Results: []botcontract.ActionResult{{OK: false, Code: "invalid_input", Error: "itemId 不能为空"}}}
	}
	itemID := ids[0]
	it, err := s.store.GetItem(ctx, userID, itemID)
	if err != nil {
		return botcontract.ActionResponse{
			OK:      false,
			Message: err.Error(),
			Results: []botcontract.ActionResult{{ItemID: itemID, OK: false, Code: classifyItemErr(err), Error: err.Error()}},
		}
	}

	if it.Irreversible {
		proceed, resp := s.checkConfirm(ctx, userID, req, []string{itemID}, "确认执行不可逆操作："+it.Title)
		if !proceed {
			return resp
		}
	}

	upd, ar := s.doApproveOne(ctx, userID, req, itemID)
	res := botcontract.ActionResponse{
		OK:      ar.OK,
		Results: []botcontract.ActionResult{ar},
	}
	if ar.OK {
		res.Items = []botcontract.BotItem{*upd}
		res.Message = "已拍板"
		if !fromChat {
			label := arChosenLabel(*upd, req.OptionID)
			s.appendActionReceiptChat(ctx, userID, "已拍板："+label+" · "+upd.Title, []botcontract.BotItem{*upd}, res.Results, nil)
		}
	} else {
		res.Message = ar.Error
	}
	return res
}

func arChosenLabel(it botcontract.BotItem, optID string) string {
	if it.Resolution != nil && it.Resolution.OptionText != "" {
		return it.Resolution.OptionText
	}
	if optID != "" {
		for _, o := range it.Options {
			if o.ID == optID {
				return o.Label
			}
		}
		return optID
	}
	if it.Resolution != nil && it.Resolution.Text != "" {
		return it.Resolution.Text
	}
	return "已同意"
}

func (s *Server) actApproveBatch(ctx context.Context, userID string, req botcontract.ActionRequest, fromChat bool) botcontract.ActionResponse {
	ids := req.ItemIDs
	if len(ids) == 0 && req.ItemID != "" {
		ids = []string{req.ItemID}
	}
	if len(ids) == 0 {
		open, err := s.store.ListItems(ctx, userID, []string{botcontract.ItemStateNeedsYou})
		if err != nil {
			return botcontract.ActionResponse{OK: false, Message: err.Error()}
		}
		for _, it := range open {
			ids = append(ids, it.ID)
		}
	}

	var (
		updatedItems []botcontract.BotItem
		results      []botcontract.ActionResult
		okCnt        int
		skipCnt      int
		failCnt      int
	)
	for _, id := range ids {
		it, err := s.store.GetItem(ctx, userID, id)
		if err != nil {
			failCnt++
			results = append(results, botcontract.ActionResult{ItemID: id, OK: false, Code: classifyItemErr(err), Error: err.Error()})
			continue
		}
		if it.Irreversible {
			skipCnt++
			results = append(results, botcontract.ActionResult{ItemID: id, OK: false, Code: "irreversible_requires_confirm", Error: "不可逆操作需单独二次确认"})
			continue
		}
		upd, ar := s.doApproveOne(ctx, userID, req, id)
		if ar.OK && upd != nil {
			okCnt++
			updatedItems = append(updatedItems, *upd)
		} else {
			failCnt++
		}
		results = append(results, ar)
	}

	ok := okCnt > 0 || (len(ids) == 0 && failCnt == 0 && skipCnt == 0)
	msg := fmt.Sprintf("已通过 %d 项，跳过不可逆 %d 项，失败 %d 项", okCnt, skipCnt, failCnt)
	if len(ids) == 0 {
		msg = "当前没有待批准的事项"
	}
	res := botcontract.ActionResponse{
		OK:      ok,
		Items:   updatedItems,
		Results: results,
		Message: msg,
	}
	if !fromChat && okCnt > 0 {
		s.appendActionReceiptChat(ctx, userID, msg, updatedItems, results, nil)
	}
	return res
}

func (s *Server) actReject(ctx context.Context, userID string, req botcontract.ActionRequest, fromChat bool) botcontract.ActionResponse {
	ids := itemIDsOf(req)
	if len(ids) == 0 || ids[0] == "" {
		return botcontract.ActionResponse{OK: false, Message: "itemId 不能为空"}
	}
	itemID := ids[0]
	it, err := s.store.GetItem(ctx, userID, itemID)
	if err != nil {
		return botcontract.ActionResponse{
			OK:      false,
			Message: err.Error(),
			Results: []botcontract.ActionResult{{ItemID: itemID, OK: false, Code: classifyItemErr(err), Error: err.Error()}},
		}
	}
	if it.Irreversible {
		proceed, resp := s.checkConfirm(ctx, userID, req, []string{itemID}, "确认拒绝不可逆事项："+it.Title)
		if !proceed {
			return resp
		}
	}

	resn := &botcontract.Resolution{
		Action: "reject",
		Text:   req.Text,
		Actor:  "human",
		At:     s.now().UTC().Format(time.RFC3339Nano),
	}
	upd, err := s.store.UpdateItemState(ctx, userID, itemID, expectVersion(req), botcontract.ItemStateResolved, resn)
	if err != nil {
		return botcontract.ActionResponse{
			OK:      false,
			Message: err.Error(),
			Results: []botcontract.ActionResult{{ItemID: itemID, OK: false, Code: classifyItemErr(err), Error: err.Error()}},
		}
	}
	s.resumeAsync(userID, upd)
	res := botcontract.ActionResponse{
		OK:      true,
		Items:   []botcontract.BotItem{*upd},
		Results: []botcontract.ActionResult{{ItemID: itemID, OK: true, Version: upd.Version}},
		Message: "已拒绝",
	}
	if !fromChat {
		s.appendActionReceiptChat(ctx, userID, "已拒绝："+upd.Title, []botcontract.BotItem{*upd}, res.Results, nil)
	}
	return res
}

func (s *Server) actSnooze(ctx context.Context, userID string, req botcontract.ActionRequest, fromChat bool) botcontract.ActionResponse {
	ids := itemIDsOf(req)
	if req.Kind == "snooze_batch" && len(ids) == 0 {
		return botcontract.ActionResponse{OK: false, Message: "itemIds 不能为空"}
	}
	mins := req.SnoozeMinutes
	if mins == 0 {
		mins = req.UntilMinutes
	}
	if mins <= 0 {
		mins = 30
	}
	until := s.now().Add(time.Duration(mins) * time.Minute)

	updated := make([]botcontract.BotItem, 0, len(ids))
	results := make([]botcontract.ActionResult, 0, len(ids))
	for _, id := range ids {
		upd, err := s.store.SnoozeItem(ctx, userID, id, expectVersion(req), until)
		if err != nil {
			results = append(results, botcontract.ActionResult{ItemID: id, OK: false, Code: classifyItemErr(err), Error: err.Error()})
			continue
		}
		updated = append(updated, *upd)
		results = append(results, botcontract.ActionResult{ItemID: id, OK: true, Version: upd.Version})
	}
	ok := len(updated) > 0
	res := botcontract.ActionResponse{
		OK:      ok,
		Items:   updated,
		Results: results,
		Message: fmt.Sprintf("已延后 %d 分钟（%d/%d 项）", mins, len(updated), len(ids)),
	}
	if !ok {
		for _, r := range results {
			if r.Error != "" {
				res.Message = r.Error
				break
			}
		}
	}
	if ok && !fromChat {
		s.appendActionReceiptChat(ctx, userID, res.Message, updated, results, nil)
	}
	return res
}

func (s *Server) actSupersede(ctx context.Context, userID string, req botcontract.ActionRequest, fromChat bool) botcontract.ActionResponse {
	ids := itemIDsOf(req)
	if len(ids) == 0 || ids[0] == "" {
		return botcontract.ActionResponse{OK: false, Message: "itemId 不能为空"}
	}
	itemID := ids[0]
	resn := &botcontract.Resolution{
		Action: "supersede",
		Text:   req.Text,
		Actor:  "human",
		At:     s.now().UTC().Format(time.RFC3339Nano),
	}
	upd, err := s.store.UpdateItemState(ctx, userID, itemID, expectVersion(req), botcontract.ItemStateSupersede, resn)
	if err != nil {
		return botcontract.ActionResponse{
			OK:      false,
			Message: err.Error(),
			Results: []botcontract.ActionResult{{ItemID: itemID, OK: false, Code: classifyItemErr(err), Error: err.Error()}},
		}
	}
	res := botcontract.ActionResponse{
		OK:      true,
		Items:   []botcontract.BotItem{*upd},
		Results: []botcontract.ActionResult{{ItemID: itemID, OK: true, Version: upd.Version}},
		Message: "已忽略该项",
	}
	if !fromChat {
		s.appendActionReceiptChat(ctx, userID, "已忽略："+upd.Title, []botcontract.BotItem{*upd}, res.Results, nil)
	}
	return res
}

func (s *Server) actDispatch(ctx context.Context, userID string, req botcontract.ActionRequest) botcontract.ActionResponse {
	var d botcontract.DispatchRequest
	if req.Dispatch != nil {
		d = *req.Dispatch
	} else if strings.TrimSpace(req.Text) != "" {
		d = botcontract.DispatchRequest{
			Title:      truncateRunes(req.Text, 20),
			Prompt:     req.Text,
			ModelAlias: s.defaultModel(),
		}
	}
	if d.Prompt == "" {
		d.Prompt = req.Text
	}
	if d.Title == "" {
		d.Title = truncateRunes(d.Prompt, 20)
	}
	if d.Species == "" {
		d.Species = "dog"
	}
	if strings.TrimSpace(d.ModelAlias) != "" {
		d.ModelExplicit = true
	} else {
		d.ModelAlias = s.defaultModel()
	}
	if strings.TrimSpace(d.Prompt) == "" {
		return botcontract.ActionResponse{OK: false, Message: "派活内容 prompt 不能为空"}
	}

	if d.Irreversible {
		confirmReq := req
		confirmReq.Dispatch = &d
		proceed, resp := s.checkConfirm(ctx, userID, confirmReq, nil, "确认派出不可逆任务："+d.Title)
		if !proceed {
			return resp
		}
	}

	if s.rt == nil {
		return botcontract.ActionResponse{OK: false, Message: "运行时尚未就绪，无法派活"}
	}

	run, sub, err := s.rt.Dispatch(ctx, userID, d)
	if err != nil {
		return botcontract.ActionResponse{OK: false, Message: err.Error()}
	}

	rc := botcontract.ChatReceipt{
		ID:          newID("rc"),
		Action:      "dispatch",
		Disposition: botcontract.DispStartedNewTurn,
	}
	var runID string
	if run != nil {
		runID = run.ID
		if run.State == botcontract.RunStateQueued {
			rc.Disposition = botcontract.DispQueued
		}
	}
	name := sub.Name
	if name == "" {
		name = speciesLabelCN(d.Species)
	}
	msg := fmt.Sprintf("已派出「%s」执行：%s", name, d.Title)
	if sub.Kind == botcontract.KindClaudeSession && strings.TrimSpace(sub.SessionID) != "" && !strings.HasPrefix(sub.SessionID, "bot_sess_") {
		msg = fmt.Sprintf("已创建 webapp 会话「%s」并提交首条任务指令：/session/%s", name, sub.SessionID)
	}
	if rc.Disposition == botcontract.DispQueued {
		msg += "（排队等待槽位）"
	}
	rc.Message = msg
	rc.SubjectKey = sub.Key
	rc.RunID = runID

	return botcontract.ActionResponse{
		OK:       true,
		Receipts: []botcontract.ChatReceipt{rc},
		Message:  rc.Message,
	}
}

func (s *Server) actNudge(ctx context.Context, userID string, req botcontract.ActionRequest, fromChat bool) botcontract.ActionResponse {
	subjectKey := req.SubjectKey
	if subjectKey == "" {
		if itemID := firstItemID(req); itemID != "" {
			if it, err := s.store.GetItem(ctx, userID, itemID); err == nil && it != nil {
				subjectKey = it.SubjectKey
			}
		}
	}
	if subjectKey == "" {
		return botcontract.ActionResponse{OK: false, Message: "缺少催办目标 subjectKey"}
	}
	if s.rt == nil {
		return botcontract.ActionResponse{OK: false, Message: "运行时尚未就绪，无法催办"}
	}
	mode := req.Mode
	if mode == "" {
		mode = "auto"
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		text = "请汇报当前进度并继续推进"
	}

	rc, err := s.rt.SteerOrSupplement(ctx, userID, subjectKey, text, mode)
	if err != nil {
		return botcontract.ActionResponse{OK: false, Message: err.Error()}
	}
	// disposition 原样透传；仅在 message 为空时按 disposition 生成诚实文案。
	if rc.ID == "" {
		rc.ID = newID("rc")
	}
	if rc.Action == "" {
		rc.Action = "nudge"
	}
	if rc.SubjectKey == "" {
		rc.SubjectKey = subjectKey
	}
	rc.Message = ensureHonestNudgeMessage(rc.Disposition, rc.Message, subjectKey)

	if !fromChat {
		m := &botcontract.ChatMessage{
			Role:       "assistant",
			Kind:       "receipt",
			Text:       rc.Message,
			Receipts:   []botcontract.ChatReceipt{rc},
			SubjectKey: subjectKey,
		}
		if _, aErr := s.store.AppendChat(ctx, userID, m); aErr != nil {
			log.Printf("[botapi] append nudge receipt chat failed: %v", aErr)
		}
	}

	return botcontract.ActionResponse{
		OK:       true,
		Receipts: []botcontract.ChatReceipt{rc},
		Message:  rc.Message,
	}
}

func ensureHonestNudgeMessage(disp, msg, subjectKey string) string {
	if msg == "" {
		switch disp {
		case botcontract.DispSteered:
			return "已向「" + subjectKey + "」实时插话催办，对方已接收"
		case botcontract.DispSupplementQueued:
			return "补充指令已加入队列，将在下一轮生效（实时插话未命中）"
		case botcontract.DispStartedNewTurn:
			return "已发起新一轮催办，等待「" + subjectKey + "」汇报进度"
		case botcontract.DispQueued:
			return "催办请求已排队"
		default:
			return "已发送催办（" + disp + "）"
		}
	}
	if disp == botcontract.DispSupplementQueued && !strings.Contains(msg, "下一轮生效") {
		return msg + "（下一轮生效）"
	}
	return msg
}

func (s *Server) actSetFocus(ctx context.Context, userID string, req botcontract.ActionRequest) botcontract.ActionResponse {
	cur, err := s.store.GetFocus(ctx, userID)
	if err != nil {
		cur = botcontract.FocusState{}
	}
	active := !cur.Active
	if req.FocusActive != nil {
		active = *req.FocusActive
	}
	mins := req.FocusMinutes
	if mins <= 0 {
		mins = 25
	}
	var untilPtr *time.Time
	if active {
		t := s.now().Add(time.Duration(mins) * time.Minute)
		untilPtr = &t
	}
	st, err := s.store.SetFocus(ctx, userID, active, untilPtr)
	if err != nil {
		return botcontract.ActionResponse{OK: false, Message: err.Error()}
	}
	msg := "已退出专注模式"
	if active {
		_ = st
		msg = fmt.Sprintf("已进入专注模式（%d 分钟），非 P0 事项将静默合并", mins)
	}
	return botcontract.ActionResponse{OK: true, Message: msg}
}

func (s *Server) appendActionReceiptChat(ctx context.Context, userID, text string, items []botcontract.BotItem, results []botcontract.ActionResult, receipts []botcontract.ChatReceipt) {
	ids := make([]string, 0, len(items))
	for _, it := range items {
		if it.ID != "" {
			ids = append(ids, it.ID)
		}
	}
	msg := &botcontract.ChatMessage{
		Role:     "assistant",
		Kind:     "receipt",
		Text:     text,
		ItemIDs:  ids,
		Results:  results,
		Receipts: receipts,
	}
	if len(items) == 1 {
		msg.SubjectKey = items[0].SubjectKey
	}
	if _, err := s.store.AppendChat(ctx, userID, msg); err != nil {
		log.Printf("[botapi] append action receipt chat failed: %v", err)
	}
}

func firstItemID(req botcontract.ActionRequest) string {
	if req.ItemID != "" {
		return req.ItemID
	}
	if len(req.ItemIDs) > 0 {
		return req.ItemIDs[0]
	}
	return ""
}
