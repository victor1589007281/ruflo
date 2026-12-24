package botapi

import (
	"context"
	"strings"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// actTriageItem 供 Super Bot 分诊引擎（经 BFF HMAC 调用）执行分诊结果：
//   - Mode="publish"：把 triaging 卡片升级为 needs_you（Body 附上分析与建议），不自动答题、不恢复 run；
//   - Mode="resolve"：自动收口为 resolved（附处理/验收结论），关闭 open questions；
//     仅当关联 run 仍处 waiting_human 时异步唤醒该 worker 会话按结论继续收尾（review 已完成 run 不会多跑一轮）；
//   - Mode="supersede"：去重/无需处理，直接 superseded 收口（不唤醒 worker）。
//
// 刻意不写聊天回执（appendActionReceiptChat），避免分诊过程刷聊天窗口。
func (s *Server) actTriageItem(ctx context.Context, userID string, req botcontract.ActionRequest) botcontract.ActionResponse {
	itemID := strings.TrimSpace(req.ItemID)
	if itemID == "" {
		ids := itemIDsOf(req)
		if len(ids) > 0 {
			itemID = ids[0]
		}
	}
	if itemID == "" {
		return triageActionErr("itemId 不能为空", "invalid_input", "")
	}
	cur, err := s.store.GetItem(ctx, userID, itemID)
	if err != nil {
		return triageActionErr(err.Error(), classifyItemErr(err), itemID)
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = "publish"
	}

	targetState := ""
	noteAppend := strings.TrimSpace(req.Text)
	switch mode {
	case "publish":
		targetState = botcontract.ItemStateNeedsYou
		if cur.State == botcontract.ItemStateNeedsYou {
			// 已被并发发布：幂等返回当前卡片，不重复追加分析文案。
			return triageActionOK(cur, "已发布到拍板")
		}
		if noteAppend != "" {
			noteAppend = "🐺 Super Bot 分析与建议：" + noteAppend
		}
	case "resolve":
		targetState = botcontract.ItemStateResolved
		if noteAppend == "" {
			noteAppend = "Super Bot 已自动处理并验收通过"
		}
	case "supersede":
		targetState = botcontract.ItemStateSupersede
		if noteAppend == "" {
			noteAppend = "无需单独处理，Super Bot 去重收口"
		}
	default:
		return triageActionErr("triage_item Mode 必须是 publish / resolve / supersede", "invalid_input", itemID)
	}

	if cur.State != botcontract.ItemStateTriaging && cur.State != targetState {
		return triageActionErr("卡片当前状态不允许分诊流转: "+cur.State, "invalid_state", itemID)
	}

	var res *botcontract.Resolution
	if targetState != botcontract.ItemStateNeedsYou {
		action := "answer"
		if targetState == botcontract.ItemStateSupersede {
			action = "supersede"
		}
		res = &botcontract.Resolution{Action: action, Text: noteAppend, Actor: "super-bot"}
	}

	upd, err := s.store.TransitionTriagingItem(ctx, userID, itemID, expectVersion(req), targetState, noteAppend, res)
	if err != nil {
		return triageActionErr(err.Error(), classifyItemErr(err), itemID)
	}

	// 人工拍板 decision 卡发布时确保存在 open question（worker 卡片在建卡时已建，不重复建）。
	if upd.State == botcontract.ItemStateNeedsYou && upd.Kind != "review" {
		hasOpen := false
		if upd.RunID != "" {
			if q, qerr := s.store.OpenQuestionByRun(ctx, userID, upd.RunID); qerr == nil && q != nil && q.ItemID == upd.ID {
				hasOpen = true
			}
		}
		if !hasOpen {
			q := &botcontract.Question{
				UserID: userID, ItemID: upd.ID, RunID: upd.RunID, SessionID: upd.SessionID,
				SubjectKey: upd.SubjectKey, Question: upd.Title, Options: upd.Options,
				State: botcontract.QuestionStateOpen,
			}
			_ = s.store.CreateQuestion(ctx, userID, q)
		}
	}

	// 自动收口时：若原 worker run 仍挂起 waiting_human，唤醒它按 Super Bot 结论收尾。
	if (mode == "resolve" || mode == "supersede") && upd.RunID != "" && mode == "resolve" {
		if run, rerr := s.store.GetRun(ctx, userID, upd.RunID); rerr == nil && run != nil && run.State == botcontract.RunStateWaitingHuman {
			s.resumeAsync(userID, upd)
		}
	}

	msg := map[string]string{"publish": "已发布到拍板", "resolve": "已自动处理收口", "supersede": "已去重收口"}[mode]
	return triageActionOK(upd, msg)
}

func triageActionOK(it *botcontract.BotItem, msg string) botcontract.ActionResponse {
	return botcontract.ActionResponse{
		OK:      true,
		Message: msg,
		Items:   []botcontract.BotItem{*it},
		Results: []botcontract.ActionResult{{ItemID: it.ID, OK: true, Version: it.Version}},
	}
}

func triageActionErr(msg, code, itemID string) botcontract.ActionResponse {
	return botcontract.ActionResponse{
		OK:      false,
		Message: msg,
		Results: []botcontract.ActionResult{{ItemID: itemID, OK: false, Code: code, Error: msg}},
	}
}
