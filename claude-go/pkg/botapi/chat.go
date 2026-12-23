package botapi

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botdesk"
)

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := userIDFromCtx(ctx)

	var req botcontract.ChatRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, botcontract.ErrorResponse{Error: "invalid JSON: " + err.Error(), Code: "invalid_json"})
		return
	}
	trimmedText := strings.TrimSpace(req.Text)
	if trimmedText == "" {
		writeJSONStatus(w, http.StatusBadRequest, botcontract.ErrorResponse{Error: "text 不能为空", Code: "invalid_input"})
		return
	}
	s.registerActiveUser(uid)

	cmd, hit := botdesk.ParseFastPath(req.Text, req.ContextKeys)
	if hit && cmd.Kind != "" && cmd.Kind != "chat_fallback" {
		s.metrics.IncFastPath(true)
		s.handleFastPathChat(ctx, w, uid, req, cmd)
		return
	}

	// 契约 §4.5 补充：parser Ok=false 但文本精确等于某 open item 选项 label 且上下文可裁决时，仍可 0-token 拍板。
	if labelCmd, labelOK := s.matchExactOptionLabel(ctx, uid, trimmedText, req.ContextKeys); labelOK {
		s.metrics.IncFastPath(true)
		s.handleFastPathChat(ctx, w, uid, req, labelCmd)
		return
	}

	s.metrics.IncFastPath(false)
	// 未命中 fast-path：落库 user 消息后交给 Super Bot LLM 轮。
	um := s.appendUserChat(ctx, uid, req.Text, req.MessageID)
	if s.rt == nil {
		replyText := "对话执行引擎尚未就绪；你仍可使用「批准」「派只蜜蜂…」「延后30分」等快捷指令直接操作桌面。"
		rm := s.appendAssistantChat(ctx, uid, &botcontract.ChatMessage{Role: "assistant", Kind: "text", Text: replyText})
		seq, _ := s.store.LatestSeq(ctx, uid)
		writeJSONStatus(w, http.StatusOK, botcontract.ChatResponse{
			OK:          true,
			UserMessage: um,
			Reply:       rm,
			Seq:         seq,
		})
		return
	}

	turnCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	replyText, items, receipts, err := s.rt.RunSuperBotTurn(turnCtx, uid, req.Text, req.ContextKeys)
	cancel()

	if err != nil && len(items) == 0 && len(receipts) == 0 {
		// 完全无产出：502 且保留已落库的 user 消息。
		writeJSONStatus(w, http.StatusBadGateway, botcontract.ErrorResponse{Error: err.Error()})
		return
	}

	kind := "text"
	if replyText == "" {
		if err != nil {
			replyText = "已执行部分操作，模型整理回复超时；可点击下方卡片继续拍板"
		} else {
			replyText = "已收到，正在为你跟进。"
		}
	}
	itemIDs := make([]string, 0, len(items))
	for _, it := range items {
		if it.ID != "" {
			itemIDs = append(itemIDs, it.ID)
		}
	}
	rm := s.appendAssistantChat(ctx, uid, &botcontract.ChatMessage{
		Role:     "assistant",
		Kind:     kind,
		Text:     replyText,
		ItemIDs:  itemIDs,
		Receipts: receipts,
	})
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

	seq, _ := s.store.LatestSeq(ctx, uid)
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

func (s *Server) handleFastPathChat(ctx context.Context, w http.ResponseWriter, uid string, req botcontract.ChatRequest, cmd botdesk.Command) {
	um := s.appendUserChat(ctx, uid, req.Text, req.MessageID)

	reply, items, receipts := s.runFastPathCommand(ctx, uid, req, cmd)
	if reply.Role == "" {
		reply.Role = "assistant"
	}
	if reply.Kind == "" {
		reply.Kind = "text"
	}
	if len(reply.ItemIDs) == 0 && len(items) > 0 {
		for _, it := range items {
			if it.ID != "" {
				reply.ItemIDs = append(reply.ItemIDs, it.ID)
			}
		}
	}
	if len(reply.Receipts) == 0 && len(receipts) > 0 {
		reply.Receipts = receipts
	}
	rm := s.appendAssistantChat(ctx, uid, &reply)
	if len(items) > 0 {
		rm.Items = items
	}

	seq, _ := s.store.LatestSeq(ctx, uid)
	writeJSONStatus(w, http.StatusOK, botcontract.ChatResponse{
		OK:          true,
		UserMessage: um,
		Reply:       rm,
		Items:       nonNilItems(items),
		Receipts:    receipts,
		FastPath:    cmd.Kind,
		Seq:         seq,
	})
}

func (s *Server) runFastPathCommand(ctx context.Context, userID string, req botcontract.ChatRequest, cmd botdesk.Command) (botcontract.ChatMessage, []botcontract.BotItem, []botcontract.ChatReceipt) {
	reply := botcontract.ChatMessage{Role: "assistant", Kind: "receipt"}

	switch cmd.Kind {
	case "approve_all":
		open, _ := s.store.ListItems(ctx, userID, []string{botcontract.ItemStateNeedsYou})
		ids := make([]string, 0, len(open))
		for _, it := range open {
			ids = append(ids, it.ID)
		}
		res := s.executeActionWithOpts(ctx, userID, botcontract.ActionRequest{Kind: "approve_batch", ItemIDs: ids}, true)
		summary := res.Message
		if len(ids) > 0 {
			var okCnt, irrevCnt, failCnt int
			for _, r := range res.Results {
				if r.OK {
					okCnt++
				} else if r.Code == "irreversible_requires_confirm" {
					irrevCnt++
				} else {
					failCnt++
				}
			}
			summary = formatApproveAllSummary(okCnt, irrevCnt, failCnt)
		}
		reply.Kind = "receipt"
		reply.Text = summary
		reply.Results = res.Results
		return reply, res.Items, res.Receipts

	case "dispatch":
		species := cmd.Species
		if species == "" {
			species = "dog"
		}
		prompt := strings.TrimSpace(cmd.Text)
		if prompt == "" {
			prompt = "请执行你职责内的任务并汇报结果"
		}
		title := truncateRunes(prompt, 24)
		d := &botcontract.DispatchRequest{
			Species:    species,
			Title:      title,
			Prompt:     prompt,
			ModelAlias: s.defaultModel(),
		}
		res := s.executeActionWithOpts(ctx, userID, botcontract.ActionRequest{Kind: "dispatch", Dispatch: d}, true)
		if res.RequiresConfirm {
			reply.Kind = "text"
			reply.Text = "该任务标记为不可逆，请确认后派出（可前往待拍板列表确认）"
			return reply, nil, nil
		}
		if res.OK {
			reply.Kind = "receipt"
			reply.Text = "已派出" + speciesLabelCN(species) + "：" + title
			if len(res.Receipts) > 0 && res.Receipts[0].Disposition == botcontract.DispQueued {
				reply.Text += "（排队中）"
			}
		} else {
			reply.Kind = "text"
			reply.Text = "派活失败：" + res.Message
		}
		return reply, nil, res.Receipts

	case "nudge":
		sub, ok := s.resolveNudgeSubject(ctx, userID, cmd.SubjectName, cmd.Species, req.ContextKeys)
		if !ok {
			reply.Kind = "text"
			reply.Text = "想让我催哪位同事？可以说「催一下水獭」或先 @ 对应同事"
			return reply, nil, nil
		}
		res := s.executeActionWithOpts(ctx, userID, botcontract.ActionRequest{
			Kind:       "nudge",
			SubjectKey: sub.Key,
			Text:       cmd.Text,
			Mode:       "auto",
		}, true)
		reply.Kind = "receipt"
		reply.SubjectKey = sub.Key
		reply.Text = res.Message
		if len(res.Receipts) > 0 {
			reply.Text = res.Receipts[0].Message
		}
		if !res.OK && reply.Text == "" {
			reply.Kind = "text"
			reply.Text = "催办失败，请稍后重试"
		}
		return reply, nil, res.Receipts

	case "approve_option":
		var target botcontract.BotItem
		var ok bool
		if cmd.ItemID != "" {
			if it, err := s.store.GetItem(ctx, userID, cmd.ItemID); err == nil && it != nil {
				target, ok = *it, true
			}
		} else {
			target, ok = s.resolveSingleOpenItem(ctx, userID, req.ContextKeys)
		}
		if !ok {
			reply.Kind = "text"
			if s.hasAnyOpenItems(ctx, userID) {
				reply.Text = "有多个待拍板事项，请 @ 对应同事或说明要批哪一项"
			} else {
				reply.Text = "当前没有待拍板的事项"
			}
			return reply, nil, nil
		}
		optID := ""
		label := ""
		if len(target.Options) > 0 && cmd.OptionIndex >= 0 {
			if cmd.OptionIndex >= len(target.Options) {
				reply.Kind = "text"
				reply.Text = "选项序号超出范围（共 " + itoa(len(target.Options)) + " 个选项），请重新选择"
				return reply, []botcontract.BotItem{target}, nil
			}
			optID = target.Options[cmd.OptionIndex].ID
			label = target.Options[cmd.OptionIndex].Label
		}
		kind := "approve_item"
		if optID != "" {
			kind = "answer_option"
		}
		res := s.executeActionWithOpts(ctx, userID, botcontract.ActionRequest{
			Kind:     kind,
			ItemID:   target.ID,
			OptionID: optID,
			Text:     cmd.Text,
		}, true)
		if res.OK {
			if label == "" {
				label = arChosenLabel(firstBotItem(res.Items, target), optID)
			}
			reply.Kind = "receipt"
			reply.Text = "已拍板：" + label
			reply.Results = res.Results
			return reply, res.Items, res.Receipts
		}
		reply.Kind = "text"
		reply.Text = "拍板未生效：" + res.Message
		return reply, res.Items, nil

	case "snooze":
		target, ok := s.resolveSnoozeSupersedeTarget(ctx, userID, req.ContextKeys)
		if !ok {
			reply.Kind = "text"
			reply.Text = "当前没有可延后的待办事项"
			return reply, nil, nil
		}
		mins := cmd.Minutes
		if mins <= 0 {
			mins = 30
		}
		res := s.executeActionWithOpts(ctx, userID, botcontract.ActionRequest{
			Kind:          "snooze_item",
			ItemID:        target.ID,
			SnoozeMinutes: mins,
		}, true)
		reply.Kind = "receipt"
		if res.OK {
			reply.Text = "已延后 " + itoa(mins) + " 分钟"
		} else {
			reply.Kind = "text"
			reply.Text = "延后失败：" + res.Message
		}
		reply.Results = res.Results
		return reply, res.Items, nil

	case "focus":
		freq := botcontract.ActionRequest{Kind: "set_focus"}
		if cmd.Minutes == -1 {
			freq.FocusActive = nil // toggle
		} else {
			b := cmd.FocusActive
			freq.FocusActive = &b
			freq.FocusMinutes = cmd.Minutes
		}
		res := s.executeActionWithOpts(ctx, userID, freq, true)
		reply.Kind = "text"
		reply.Text = res.Message
		if !res.OK {
			reply.Text = "专注模式切换失败：" + res.Message
		}
		return reply, nil, nil

	case "supersede":
		target, ok := s.resolveSnoozeSupersedeTarget(ctx, userID, req.ContextKeys)
		if !ok {
			reply.Kind = "text"
			reply.Text = "当前没有可忽略的待办事项"
			return reply, nil, nil
		}
		res := s.executeActionWithOpts(ctx, userID, botcontract.ActionRequest{
			Kind:   "supersede_item",
			ItemID: target.ID,
		}, true)
		reply.Kind = "receipt"
		if res.OK {
			reply.Text = "已忽略该项"
		} else {
			reply.Kind = "text"
			reply.Text = "操作失败：" + res.Message
		}
		reply.Results = res.Results
		return reply, res.Items, nil
	}

	reply.Kind = "text"
	reply.Text = "暂未理解该快捷指令，请换种说法。"
	return reply, nil, nil
}

func (s *Server) appendUserChat(ctx context.Context, userID, text, messageID string) *botcontract.ChatMessage {
	m := &botcontract.ChatMessage{Role: "user", Kind: "text", Text: text}
	if messageID != "" {
		m.ID = messageID
	}
	out, err := s.store.AppendChat(ctx, userID, m)
	if err != nil || out == nil {
		return m
	}
	return out
}

func (s *Server) appendAssistantChat(ctx context.Context, userID string, m *botcontract.ChatMessage) *botcontract.ChatMessage {
	out, err := s.store.AppendChat(ctx, userID, m)
	if err != nil || out == nil {
		return m
	}
	return out
}

func (s *Server) resolveNudgeSubject(ctx context.Context, userID, name, species string, contextKeys []string) (botcontract.Subject, bool) {
	subs, err := s.store.ListSubjects(ctx, userID)
	if err != nil || len(subs) == 0 {
		return botcontract.Subject{}, false
	}
	ctxSet := make(map[string]bool, len(contextKeys))
	for _, k := range contextKeys {
		ctxSet[k] = true
	}
	name = strings.TrimSpace(name)

	// 1. Name 精确相等
	var exact []botcontract.Subject
	if name != "" {
		for _, sub := range subs {
			if strings.EqualFold(sub.Name, name) {
				exact = append(exact, sub)
			}
		}
	}
	if len(exact) > 0 {
		return pickFromSubjects(exact, ctxSet), true
	}

	// 2. Name / Role 包含
	var partial []botcontract.Subject
	if name != "" {
		for _, sub := range subs {
			if strings.Contains(sub.Name, name) || (sub.Role != "" && strings.Contains(sub.Role, name)) {
				partial = append(partial, sub)
			}
		}
	}
	if len(partial) > 0 {
		return pickFromSubjects(partial, ctxSet), true
	}

	// 3. 按物种中文标签或 cmd.Species 匹配
	var bySpecies []botcontract.Subject
	label := speciesLabelCN(species)
	for _, sub := range subs {
		if species != "" && sub.Species == species {
			bySpecies = append(bySpecies, sub)
			continue
		}
		if name != "" && label != "" && label != species && (strings.Contains(sub.Name, label) || strings.Contains(sub.Role, label)) {
			bySpecies = append(bySpecies, sub)
		}
	}
	if len(bySpecies) > 0 {
		return pickFromSubjects(bySpecies, ctxSet), true
	}

	// 4. 只有 contextKeys 且唯一时兜底
	if name == "" && len(contextKeys) == 1 {
		for _, sub := range subs {
			if sub.Key == contextKeys[0] {
				return sub, true
			}
		}
	}
	return botcontract.Subject{}, false
}

func pickFromSubjects(cands []botcontract.Subject, ctxSet map[string]bool) botcontract.Subject {
	if len(cands) == 1 {
		return cands[0]
	}
	var inCtx []botcontract.Subject
	for _, sub := range cands {
		if ctxSet[sub.Key] {
			inCtx = append(inCtx, sub)
		}
	}
	if len(inCtx) >= 1 {
		return inCtx[0]
	}
	// 优先正在执行/有明确状态的同事（确定性取第一个）
	return cands[0]
}

func (s *Server) resolveSingleOpenItem(ctx context.Context, userID string, contextKeys []string) (botcontract.BotItem, bool) {
	open, err := s.store.ListItems(ctx, userID, []string{botcontract.ItemStateNeedsYou})
	if err != nil || len(open) == 0 {
		return botcontract.BotItem{}, false
	}
	if c := filterByContext(open, contextKeys); len(c) > 0 {
		return c[0], true
	}
	// 优先 context 匹配；无 context 匹配时只有唯一 open 项才直接拍板。
	if len(open) == 1 {
		return open[0], true
	}
	// 非 review 的 decision 项若唯一也可拍板
	var decisions []botcontract.BotItem
	for _, it := range open {
		if it.Kind != "review" {
			decisions = append(decisions, it)
		}
	}
	if len(decisions) == 1 && len(contextKeys) > 0 {
		return decisions[0], true
	}
	return botcontract.BotItem{}, false
}

func (s *Server) resolveSnoozeSupersedeTarget(ctx context.Context, userID string, contextKeys []string) (botcontract.BotItem, bool) {
	open, err := s.store.ListItems(ctx, userID, []string{botcontract.ItemStateNeedsYou})
	if err != nil || len(open) == 0 {
		return botcontract.BotItem{}, false
	}
	if c := filterByContext(open, contextKeys); len(c) > 0 {
		return c[0], true
	}
	// ListItems 按创建时间升序，取最旧的 1 个 open item。
	return open[0], true
}

func (s *Server) hasAnyOpenItems(ctx context.Context, userID string) bool {
	open, err := s.store.ListItems(ctx, userID, []string{botcontract.ItemStateNeedsYou})
	return err == nil && len(open) > 0
}

// matchExactOptionLabel 在 parser 未命中时检查文本是否精确等于某 open item 的选项 label。
func (s *Server) matchExactOptionLabel(ctx context.Context, userID, text string, contextKeys []string) (botdesk.Command, bool) {
	open, err := s.store.ListItems(ctx, userID, []string{botcontract.ItemStateNeedsYou})
	if err != nil || len(open) == 0 {
		return botdesk.Command{}, false
	}
	cands := open
	if c := filterByContext(open, contextKeys); len(c) > 0 {
		cands = c
	} else if len(open) > 1 {
		return botdesk.Command{}, false
	}
	for _, it := range cands {
		for idx, opt := range it.Options {
			if opt.Label == text {
				return botdesk.Command{
					Kind:        "approve_option",
					Text:        "",
					OptionIndex: idx,
					ItemID:      it.ID,
					ContextKeys: contextKeys,
				}, true
			}
		}
	}
	return botdesk.Command{}, false
}

func filterByContext(items []botcontract.BotItem, contextKeys []string) []botcontract.BotItem {
	if len(contextKeys) == 0 {
		return nil
	}
	set := make(map[string]bool, len(contextKeys))
	for _, k := range contextKeys {
		set[k] = true
	}
	var out []botcontract.BotItem
	for _, it := range items {
		if set[it.SubjectKey] {
			out = append(out, it)
		}
	}
	return out
}

func formatApproveAllSummary(okCnt, irrevCnt, failCnt int) string {
	return "已通过 " + itoa(okCnt) + " 项，" + itoa(irrevCnt) + " 项不可逆需单独确认，" + itoa(failCnt) + " 项状态已变化"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func firstBotItem(items []botcontract.BotItem, fallback botcontract.BotItem) botcontract.BotItem {
	if len(items) > 0 {
		return items[0]
	}
	return fallback
}

func nonNilItems(items []botcontract.BotItem) []botcontract.BotItem {
	if items == nil {
		return []botcontract.BotItem{}
	}
	return items
}
