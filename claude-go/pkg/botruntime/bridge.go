package botruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
)

// turnCollector 按轮收集 bridge 工具产生的 items 与 receipts，天然按轮隔离且并发安全。
type turnCollector struct {
	mu          sync.Mutex
	userID      string
	runID       string
	subjectKey  string
	contextKeys []string

	itemIDs  []string
	itemMap  map[string]botcontract.BotItem
	receipts []botcontract.ChatReceipt

	askColleagueCounts map[string]int
}

func (c *turnCollector) addItem(it botcontract.BotItem) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.itemMap == nil {
		c.itemMap = make(map[string]botcontract.BotItem)
	}
	if _, exists := c.itemMap[it.ID]; !exists {
		c.itemIDs = append(c.itemIDs, it.ID)
	}
	c.itemMap[it.ID] = it
}

func (c *turnCollector) addReceipt(rc botcontract.ChatReceipt) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.receipts = append(c.receipts, rc)
}

func (c *turnCollector) snapshot() ([]string, map[string]botcontract.BotItem, []botcontract.ChatReceipt) {
	if c == nil {
		return nil, nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := append([]string(nil), c.itemIDs...)
	m := make(map[string]botcontract.BotItem, len(c.itemMap))
	for k, v := range c.itemMap {
		m[k] = v
	}
	rcs := append([]botcontract.ChatReceipt(nil), c.receipts...)
	return ids, m, rcs
}

func (r *Runtime) collectorFor(ctx context.Context, sessionID string) *turnCollector {
	if ctx != nil {
		if c, ok := ctx.Value(collectorCtxKey{}).(*turnCollector); ok && c != nil {
			return c
		}
	}
	if v, ok := r.toolCollectors.Load(sessionID); ok {
		if c, ok := v.(*turnCollector); ok {
			return c
		}
	}
	return nil
}

// HandleBotTool 实现 builtin.BotBridgeHandler，处理全部 8 个 bot_* 桥接工具。
func (r *Runtime) HandleBotTool(ctx context.Context, sessionID, toolName string, args json.RawMessage) (string, error) {
	if strings.TrimSpace(sessionID) == "" {
		return "", fmt.Errorf("%w: 缺少会话身份 sessionID", botcontract.ErrInvalidInput)
	}
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	ctxBg := ctx
	if ctxBg == nil {
		ctxBg = context.Background()
	}
	col := r.collectorFor(ctxBg, sessionID)

	switch toolName {
	case builtin.BotToolRequestDecision:
		return r.handleToolRequestDecision(ctxBg, sessionID, args, col)
	case builtin.BotToolReportResult:
		return r.handleToolReportResult(ctxBg, sessionID, args, col)
	case builtin.BotToolDispatch:
		return r.handleToolDispatch(ctxBg, sessionID, args, col)
	case builtin.BotToolWebappSessionCreate:
		return r.handleToolWebappSessionCreate(ctxBg, sessionID, args, col)
	case builtin.BotToolClassifySessions:
		return r.handleToolClassifySessions(ctxBg, sessionID, args, col)
	case builtin.BotToolListSubjects:
		return r.handleToolListSubjects(ctxBg, sessionID, args)
	case builtin.BotToolListItems:
		return r.handleToolListItems(ctxBg, sessionID, args)
	case builtin.BotToolNudgeSubject:
		return r.handleToolNudgeSubject(ctxBg, sessionID, args, col)
	case builtin.BotToolSnoozeItem:
		return r.handleToolSnoozeItem(ctxBg, sessionID, args)
	case builtin.BotToolFocus:
		return r.handleToolFocus(ctxBg, sessionID, args)
	case BotToolAskColleague:
		return r.handleToolAskColleague(ctxBg, sessionID, args, col)
	case BotToolGetColleagueReport:
		return r.handleToolGetColleagueReports(ctxBg, sessionID, args, col)
	default:
		return "", fmt.Errorf("未知的 bot 工具: %s", toolName)
	}
}

type decisionToolArgs struct {
	Question string `json:"question"`
	Options  []struct {
		ID    string `json:"id"`
		Label string `json:"label"`
		Style string `json:"style"`
	} `json:"options"`
	Context    string `json:"context"`
	Tier       string `json:"tier"`
	SubjectKey string `json:"subjectKey"`
}

func (r *Runtime) handleToolRequestDecision(ctx context.Context, sessionID string, raw json.RawMessage, col *turnCollector) (string, error) {
	var a decisionToolArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("%w: 解析 bot_request_decision 参数失败: %v", botcontract.ErrInvalidInput, err)
	}
	question := strings.TrimSpace(a.Question)
	if question == "" {
		return "", fmt.Errorf("%w: question 不能为空", botcontract.ErrInvalidInput)
	}
	opts := make([]botcontract.Option, 0, len(a.Options))
	for i, o := range a.Options {
		id := strings.TrimSpace(o.ID)
		if id == "" {
			id = fmt.Sprintf("opt%d", i+1)
		}
		label := strings.TrimSpace(o.Label)
		if label == "" {
			label = id
		}
		opts = append(opts, botcontract.Option{ID: id, Label: label, Style: o.Style})
	}
	tier := strings.TrimSpace(a.Tier)
	switch tier {
	case botcontract.TierP0, botcontract.TierP1, botcontract.TierP2, botcontract.TierP3:
	default:
		tier = botcontract.TierP1
	}

	userID, run, subjectKey, err := r.resolveBridgeIdentity(ctx, sessionID, col)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(a.SubjectKey) != "" {
		subjectKey = strings.TrimSpace(a.SubjectKey)
	}
	if subjectKey == "" && col != nil && len(col.contextKeys) > 0 {
		subjectKey = col.contextKeys[0]
	}

	now := nowStr()
	// Super Bot 调用：只生成桌面 decision 卡片，不把中枢 run 置 waiting_human（中枢还要输出回复给用户）。
	if sessionID == botcontract.SuperBotSessionID {
		it := &botcontract.BotItem{
			ID:           newID("it"),
			UserID:       userID,
			Kind:         "decision",
			Title:        question,
			Body:         a.Context,
			SubjectKey:   subjectKey,
			State:        botcontract.ItemStateNeedsYou,
			Irreversible: false,
			Tier:         tier,
			Options:      opts,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		if err := r.st.MutateTx(ctx, userID, func(tx *botstore.Tx) error {
			return tx.UpsertItem(it, 0)
		}); err != nil {
			return "", err
		}
		col.addItem(*it)
		return fmt.Sprintf("已创建待拍板卡片（item_id=%s）。请在你的回复里简要告诉用户你为他准备了这张拍板卡，然后正常结束回复。", it.ID), nil
	}

	// 普通 worker 调用：question + decision item + run → waiting_human。
	runID := ""
	if run != nil {
		runID = run.ID
	}
	it := &botcontract.BotItem{
		ID:           newID("it"),
		UserID:       userID,
		Kind:         "decision",
		Title:        question,
		Body:         a.Context,
		SubjectKey:   subjectKey,
		SessionID:    sessionID,
		RunID:        runID,
		State:        botcontract.ItemStateTriaging,
		Irreversible: false,
		Tier:         tier,
		Options:      opts,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	q := &botcontract.Question{
		ID:         newID("q"),
		UserID:     userID,
		ItemID:     it.ID,
		RunID:      runID,
		SessionID:  sessionID,
		SubjectKey: subjectKey,
		Question:   question,
		Options:    opts,
		State:      botcontract.QuestionStateOpen,
		CreatedAt:  now,
	}
	// CreateQuestion 不在 Tx 接口上，必须在 MutateTx 之前调用（单连接下严禁事务内回调外层 Store）。
	if err := r.st.CreateQuestion(ctx, userID, q); err != nil {
		return "", fmt.Errorf("创建拍板问题失败: %w", err)
	}

	if err := r.st.MutateTx(ctx, userID, func(tx *botstore.Tx) error {
		if err := tx.UpsertItem(it, 0); err != nil {
			return err
		}
		if run != nil {
			rc := *run
			if rc.State == botcontract.RunStateRunning || rc.State == botcontract.RunStateQueued {
				rc.State = botcontract.RunStateWaitingHuman
				rc.UpdatedAt = nowStr()
				// UpsertRun 内部已发出 run.updated 事件，无需重复发送。
				return tx.UpsertRun(&rc)
			}
		}
		return nil
	}); err != nil {
		return "", err
	}

	// 确保 runs.state 确已置为 waiting_human（runTurn 退出时据此保持挂起状态）。
	if runID != "" {
		r.ensureRunState(ctx, userID, runID, botcontract.RunStateWaitingHuman)
	}

	// 分诊前置：不加入本轮聊天卡片（col.addItem），不进 needs_you；由 Super Bot 分诊后决定发布或自动收口。
	return fmt.Sprintf("已提交人工拍板（item_id=%s）。该请求已进入 Super Bot 前置分诊，Super Bot 会先分析并尝试自动处理，确需人工才会升级。不要再调用任何其他工具，不要继续执行任务；请只用一句话告诉用户正在等待处理，然后立即结束本轮回复。", it.ID), nil
}

func (r *Runtime) ensureRunState(ctx context.Context, userID, runID, target string) {
	cur, err := r.st.GetRun(ctx, userID, runID)
	if err != nil || cur == nil || cur.State == target {
		return
	}
	_, _ = r.st.UpdateRunState(ctx, userID, runID, cur.State, target, cur.Reply, cur.Error)
}

func (r *Runtime) handleToolReportResult(ctx context.Context, sessionID string, raw json.RawMessage, col *turnCollector) (string, error) {
	var rc botcontract.ResultCard
	if err := json.Unmarshal(raw, &rc); err != nil {
		return "", fmt.Errorf("%w: 解析 bot_report_result 参数失败: %v", botcontract.ErrInvalidInput, err)
	}
	rc.Title = strings.TrimSpace(rc.Title)
	rc.Summary = strings.TrimSpace(rc.Summary)
	if rc.Title == "" || rc.Summary == "" {
		return "", fmt.Errorf("%w: bot_report_result 的 title 与 summary 必填", botcontract.ErrInvalidInput)
	}
	if rc.Verdict != "" && rc.Verdict != "pass" && rc.Verdict != "fail" && rc.Verdict != "info" {
		rc.Verdict = "info"
	}

	userID, run, subjectKey, err := r.resolveBridgeIdentity(ctx, sessionID, col)
	if err != nil {
		return "", err
	}
	runID := ""
	if run != nil {
		runID = run.ID
		_, _ = r.st.UpdateRun(ctx, userID, runID, botcontract.RunPatch{ResultCard: &rc})
	}
	if subjectKey == "" && col != nil {
		subjectKey = col.subjectKey
	}

	review := &botcontract.BotItem{
		ID:         newID("it"),
		UserID:     userID,
		Kind:       "review",
		Title:      rc.Title,
		Body:       rc.Summary,
		SubjectKey: subjectKey,
		SessionID:  sessionID,
		RunID:      runID,
		State:      botcontract.ItemStateTriaging,
		Tier:       botcontract.TierP2,
		Options: []botcontract.Option{
			{ID: "approve", Label: "通过", Style: "primary"},
			{ID: "reject", Label: "打回修改", Style: "danger"},
		},
		Irreversible: false,
	}
	if runID != "" {
		review.DedupeKey = "review:" + runID
	}
	created, _, err := r.st.CreateItem(ctx, userID, review)
	if err != nil {
		return "", err
	}
	// 结果审阅卡先进入 Super Bot 分诊（不进聊天内嵌卡片、不直接挂 needs_you）。

	out, _ := json.Marshal(map[string]any{
		"ok":              true,
		"resultCard":      rc,
		"reviewItemId":    created.ID,
		"reviewItemState": created.State,
		"triage":          true,
	})
	return string(out), nil
}

func (r *Runtime) handleToolDispatch(ctx context.Context, sessionID string, raw json.RawMessage, col *turnCollector) (string, error) {
	userID, _, _, err := r.resolveBridgeIdentity(ctx, sessionID, col)
	if err != nil {
		return "", err
	}
	var req botcontract.DispatchRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return "", fmt.Errorf("%w: 解析 bot_dispatch 参数失败: %v", botcontract.ErrInvalidInput, err)
	}
	if strings.TrimSpace(req.Prompt) == "" || strings.TrimSpace(req.Title) == "" {
		return "", fmt.Errorf("%w: bot_dispatch 的 title 与 prompt 必填", botcontract.ErrInvalidInput)
	}
	run, sub, err := r.Dispatch(ctx, userID, req)
	if err != nil {
		return "", err
	}
	if req.SubjectKind == botcontract.KindClaudeSession && run != nil && sub.Kind == botcontract.KindClaudeSession && !isLegacyBotSessionID(run.SessionID) {
		openURL := "/session/" + run.SessionID
		col.addReceipt(botcontract.ChatReceipt{
			ID:          newID("rc"),
			Action:      "dispatch",
			Disposition: botcontract.DispStartedNewTurn,
			Message:     fmt.Sprintf("已创建 webapp 会话并提交首条任务指令：%s", openURL),
			SubjectKey:  sub.Key,
			RunID:       run.ID,
		})
		out, _ := json.Marshal(map[string]any{
			"ok":         true,
			"subjectKey": sub.Key,
			"runId":      run.ID,
			"sessionId":  run.SessionID,
			"openUrl":    openURL,
		})
		return string(out), nil
	}
	col.addReceipt(botcontract.ChatReceipt{
		ID:          newID("rc"),
		Action:      "dispatch",
		Disposition: botcontract.DispQueued,
		Message:     fmt.Sprintf("已派出 %s 执行：%s", sub.Name, req.Title),
		SubjectKey:  sub.Key,
		RunID:       run.ID,
	})
	out, _ := json.Marshal(map[string]any{
		"ok":         true,
		"subjectKey": sub.Key,
		"runId":      run.ID,
		"sessionId":  run.SessionID,
	})
	return string(out), nil
}

func (r *Runtime) handleToolWebappSessionCreate(ctx context.Context, sessionID string, raw json.RawMessage, col *turnCollector) (string, error) {
	userID, _, _, err := r.resolveBridgeIdentity(ctx, sessionID, col)
	if err != nil {
		return "", err
	}
	out, err := r.CreateWebappSessionTool(ctx, userID, raw)
	if err != nil {
		return "", err
	}
	subKey, _ := out["subjectKey"].(string)
	title, _ := out["title"].(string)
	openURL, _ := out["openUrl"].(string)
	col.addReceipt(botcontract.ChatReceipt{
		ID:          newID("rc"),
		Action:      "dispatch",
		Disposition: botcontract.DispStartedNewTurn,
		Message:     fmt.Sprintf("已创建新的 webapp 会话「%s」：%s", title, openURL),
		SubjectKey:  subKey,
	})
	b, _ := json.Marshal(out)
	return string(b), nil
}

// handleToolClassifySessions 调 webapp 内部自动分类接口；dryRun 未传时默认 true（先预览后写入）。
func (r *Runtime) handleToolClassifySessions(ctx context.Context, sessionID string, raw json.RawMessage, col *turnCollector) (string, error) {
	userID, _, _, err := r.resolveBridgeIdentity(ctx, sessionID, col)
	if err != nil {
		return "", err
	}
	var a struct {
		Scope              string   `json:"scope"`
		SessionIds         []string `json:"sessionIds"`
		DryRun             *bool    `json:"dryRun"`
		AllowCreateFolders bool     `json:"allowCreateFolders"`
		MaxAssign          int      `json:"maxAssign"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("%w: 解析 bot_classify_sessions 参数失败: %v", botcontract.ErrInvalidInput, err)
	}
	scope := strings.TrimSpace(a.Scope)
	if scope != "all" {
		scope = "unfiled"
	}
	dryRun := true
	if a.DryRun != nil {
		dryRun = *a.DryRun
	}
	maxAssign := a.MaxAssign
	if maxAssign <= 0 {
		maxAssign = 80
	}
	if maxAssign > 500 {
		maxAssign = 500
	}
	if r.webappSessions == nil {
		r.webappSessions = sessionapi.NewWebappSessionClient()
	}
	cli := r.webappSessions

	res, err := cli.ClassifySessions(ctx, sessionapi.ClassifySessionsInput{
		OwnerID:            userID,
		Scope:              scope,
		SessionIds:         a.SessionIds,
		DryRun:             dryRun,
		AllowCreateFolders: a.AllowCreateFolders,
		MaxAssign:          maxAssign,
	})
	if err != nil {
		return "", err
	}
	out := map[string]any{
		"ok":                res.OK,
		"dryRun":            res.DryRun,
		"scope":             res.Scope,
		"totalCandidates":   res.TotalCandidates,
		"proposedCount":     res.ProposedCount,
		"unassignedCount":   res.UnassignedCount,
		"appliedCount":      res.AppliedCount,
		"skippedNotAllowed": res.SkippedNotAllowed,
		"proposed":          res.Proposed,
		"unassigned":        res.Unassigned,
		"createdFolders":    res.CreatedFolders,
		"folderSummary":     res.FolderSummary,
	}
	if res.DryRun {
		out["note"] = "当前为预览（未写入）。请把建议归类列表告知用户确认；用户同意后以 dryRun=false 再次调用执行写入。"
	} else {
		out["note"] = fmt.Sprintf("已写入归类 %d 条（仅修改会话分类归属，不会重启会话轨道）。", res.AppliedCount)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (r *Runtime) handleToolListSubjects(ctx context.Context, sessionID string, raw json.RawMessage) (string, error) {
	var a struct {
		Limit int `json:"limit"`
	}
	_ = json.Unmarshal(raw, &a)
	if a.Limit <= 0 || a.Limit > 100 {
		a.Limit = 50
	}
	userID, _, _, err := r.resolveBridgeIdentity(ctx, sessionID, nil)
	if err != nil {
		return "", err
	}
	subs, err := r.st.ListSubjects(ctx, userID)
	if err != nil {
		return "", err
	}
	type subBrief struct {
		Key       string `json:"key"`
		Kind      string `json:"kind"`
		Species   string `json:"species"`
		Name      string `json:"name"`
		Role      string `json:"role"`
		State     string `json:"state"`
		Bubble    string `json:"bubble,omitempty"`
		SessionID string `json:"sessionId,omitempty"`
		RunID     string `json:"runId,omitempty"`
	}
	subs = r.FilterMergedSubjects(ctx, userID, subs)
	list := make([]subBrief, 0, min(len(subs), a.Limit))
	for _, s := range subs {
		if len(list) >= a.Limit {
			break
		}
		if s.Key == botcontract.SuperBotSubjectKey {
			continue
		}
		list = append(list, subBrief{
			Key: s.Key, Kind: s.Kind, Species: s.Species, Name: s.Name, Role: s.Role,
			State: s.State, Bubble: truncateRunes(s.Bubble, 80), SessionID: s.SessionID, RunID: s.RunID,
		})
	}
	out, _ := json.Marshal(map[string]any{"subjects": list, "count": len(list)})
	return string(out), nil
}

func (r *Runtime) handleToolListItems(ctx context.Context, sessionID string, raw json.RawMessage) (string, error) {
	var a struct {
		States []string `json:"states"`
		Limit  int      `json:"limit"`
	}
	_ = json.Unmarshal(raw, &a)
	if len(a.States) == 0 {
		a.States = []string{botcontract.ItemStateNeedsYou, botcontract.ItemStateSnoozed}
	}
	if a.Limit <= 0 || a.Limit > 100 {
		a.Limit = 30
	}
	userID, _, _, err := r.resolveBridgeIdentity(ctx, sessionID, nil)
	if err != nil {
		return "", err
	}
	items, err := r.st.ListItems(ctx, userID, a.States)
	if err != nil {
		return "", err
	}
	type itemBrief struct {
		ID           string               `json:"id"`
		Kind         string               `json:"kind"`
		Title        string               `json:"title"`
		Body         string               `json:"body,omitempty"`
		Tier         string               `json:"tier"`
		State        string               `json:"state"`
		SubjectKey   string               `json:"subjectKey,omitempty"`
		Irreversible bool                 `json:"irreversible"`
		SnoozeUntil  string               `json:"snoozeUntil,omitempty"`
		Version      int64                `json:"version"`
		Options      []botcontract.Option `json:"options,omitempty"`
	}
	list := make([]itemBrief, 0, min(len(items), a.Limit))
	for _, it := range items {
		if len(list) >= a.Limit {
			break
		}
		list = append(list, itemBrief{
			ID: it.ID, Kind: it.Kind, Title: truncateRunes(it.Title, 120), Body: truncateRunes(it.Body, 200),
			Tier: it.Tier, State: it.State, SubjectKey: it.SubjectKey, Irreversible: it.Irreversible,
			SnoozeUntil: it.SnoozeUntil, Version: it.Version, Options: it.Options,
		})
	}
	out, _ := json.Marshal(map[string]any{"items": list, "count": len(list)})
	return string(out), nil
}

func (r *Runtime) handleToolNudgeSubject(ctx context.Context, sessionID string, raw json.RawMessage, col *turnCollector) (string, error) {
	var a struct {
		SubjectKey string `json:"subjectKey"`
		Text       string `json:"text"`
		Mode       string `json:"mode"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("%w: 解析 bot_nudge_subject 参数失败: %v", botcontract.ErrInvalidInput, err)
	}
	if strings.TrimSpace(a.Text) == "" {
		a.Text = "请汇报当前进度并继续推进"
	}
	userID, _, _, err := r.resolveBridgeIdentity(ctx, sessionID, col)
	if err != nil {
		return "", err
	}
	rc, err := r.SteerOrSupplement(ctx, userID, a.SubjectKey, a.Text, a.Mode)
	if err != nil {
		return "", err
	}
	col.addReceipt(rc)
	out, _ := json.Marshal(rc)
	return string(out), nil
}

func (r *Runtime) handleToolSnoozeItem(ctx context.Context, sessionID string, raw json.RawMessage) (string, error) {
	var a struct {
		ItemID  string `json:"itemId"`
		ID      string `json:"id"`
		Minutes int    `json:"minutes"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("%w: 解析 bot_snooze_item 参数失败: %v", botcontract.ErrInvalidInput, err)
	}
	itemID := strings.TrimSpace(a.ItemID)
	if itemID == "" {
		itemID = strings.TrimSpace(a.ID)
	}
	if itemID == "" {
		return "", fmt.Errorf("%w: itemId 必填", botcontract.ErrInvalidInput)
	}
	if a.Minutes <= 0 {
		a.Minutes = 30
	}
	userID, _, _, err := r.resolveBridgeIdentity(ctx, sessionID, nil)
	if err != nil {
		return "", err
	}
	it, err := r.st.GetItem(ctx, userID, itemID)
	if err != nil {
		return "", err
	}
	until := time.Now().UTC().Add(time.Duration(a.Minutes) * time.Minute)
	updated, err := r.st.SnoozeItem(ctx, userID, itemID, it.Version, until)
	if err != nil {
		// 版本冲突时以 expectVersion=0 重试一次（store 内部仍保证状态转换合法）。
		updated, err = r.st.SnoozeItem(ctx, userID, itemID, 0, until)
		if err != nil {
			return "", err
		}
	}
	_ = r.st.CreateWakeup(ctx, userID, &botcontract.Wakeup{
		ID: newID("wk"), UserID: userID, SubjectKey: updated.SubjectKey,
		Title: "延后到期：" + updated.Title, DueAt: until.UTC().Format(time.RFC3339Nano),
		Kind: "snooze_wakeup", RefID: updated.ID, State: "pending", CreatedAt: nowStr(),
	})
	out, _ := json.Marshal(updated)
	return string(out), nil
}

func (r *Runtime) handleToolFocus(ctx context.Context, sessionID string, raw json.RawMessage) (string, error) {
	var a struct {
		Active  *bool `json:"active"`
		Minutes int   `json:"minutes"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("%w: 解析 bot_focus 参数失败: %v", botcontract.ErrInvalidInput, err)
	}
	if a.Minutes <= 0 {
		a.Minutes = 25
	}
	userID, _, _, err := r.resolveBridgeIdentity(ctx, sessionID, nil)
	if err != nil {
		return "", err
	}
	activeVal := false
	if a.Active == nil {
		cur, err := r.st.GetFocus(ctx, userID)
		activeVal = true
		if err == nil && cur.Active {
			if cur.Until == "" {
				activeVal = false
			} else if t, perr := time.Parse(time.RFC3339Nano, cur.Until); perr == nil && t.After(time.Now()) {
				activeVal = false
			} else {
				// 已过期的专注视作未开启 → 开启新专注
				activeVal = true
			}
		}
	} else {
		activeVal = *a.Active
	}
	var until *time.Time
	if activeVal {
		t := time.Now().UTC().Add(time.Duration(a.Minutes) * time.Minute)
		until = &t
	}
	fs, err := r.st.SetFocus(ctx, userID, activeVal, until)
	if err != nil {
		return "", err
	}
	out, _ := json.Marshal(fs)
	return string(out), nil
}

// resolveBridgeIdentity 从 sessionID 解析归属 userID、当前相关 run 与 subjectKey。
// 优先使用轮内 collector 与 sessionIndex，再回退到 knownUsers 扫描，不依赖 userID="" 跨用户通配。
func (r *Runtime) resolveBridgeIdentity(ctx context.Context, sessionID string, col *turnCollector) (string, *botcontract.Run, string, error) {
	var candidateUsers []string
	var preferredRunIDs []string
	seenUser := map[string]bool{}
	addUser := func(u string) {
		if u != "" && !seenUser[u] {
			seenUser[u] = true
			candidateUsers = append(candidateUsers, u)
		}
	}

	if col != nil {
		addUser(col.userID)
		if col.runID != "" {
			preferredRunIDs = append(preferredRunIDs, col.runID)
		}
	}
	m, hasMeta := r.lookupSessionMeta(sessionID)
	if hasMeta {
		addUser(m.userID)
		if m.runID != "" {
			preferredRunIDs = append(preferredRunIDs, m.runID)
		}
	}

	// 1) 已知候选 userID 下精确找 run
	for _, u := range candidateUsers {
		if run := r.findRunForSession(ctx, u, sessionID, preferredRunIDs); run != nil {
			return u, run, firstNonEmpty(run.SubjectKey, m.subjectKey), nil
		}
	}
	// 2) 遍历 knownUsers 兜底（覆盖进程重启后 sessionIndex 尚未填充等场景）
	foundUser := ""
	r.knownUsers.Range(func(k, _ any) bool {
		u, _ := k.(string)
		if u == "" || seenUser[u] {
			return true
		}
		if run := r.findRunForSession(ctx, u, sessionID, nil); run != nil {
			foundUser = u
			return false
		}
		return true
	})
	if foundUser != "" {
		if run := r.findRunForSession(ctx, foundUser, sessionID, nil); run != nil {
			return foundUser, run, run.SubjectKey, nil
		}
	}
	// 3) 尝试 userID 空串通配（若 G1 支持）
	if run, err := r.st.ActiveRunBySession(ctx, "", sessionID); err == nil && run != nil && run.UserID != "" {
		return run.UserID, run, run.SubjectKey, nil
	}
	// 4) 没有 run 但已知 userID（例如 bot_dispatch 等不要求 active run 的工具）
	for _, u := range candidateUsers {
		if u != "" {
			subjectKey := m.subjectKey
			if subjectKey == "" {
				if sub, found, _ := r.findSubjectBySession(ctx, u, sessionID); found {
					subjectKey = sub.Key
				}
			}
			return u, nil, subjectKey, nil
		}
	}
	return "", nil, "", fmt.Errorf("botruntime: 无法解析 session %s 的归属用户或运行记录", sessionID)
}

func (r *Runtime) findRunForSession(ctx context.Context, userID, sessionID string, preferredRunIDs []string) *botcontract.Run {
	for _, rid := range preferredRunIDs {
		if rid == "" {
			continue
		}
		if run, err := r.st.GetRun(ctx, userID, rid); err == nil && run != nil && run.SessionID == sessionID {
			return run
		}
	}
	if active, err := r.st.ActiveRunBySession(ctx, userID, sessionID); err == nil && active != nil {
		return active
	}
	runs, err := r.st.ListRuns(ctx, userID, "", nil, 100)
	if err != nil {
		return nil
	}
	var best *botcontract.Run
	for i := range runs {
		rn := runs[i]
		if rn.SessionID != sessionID {
			continue
		}
		if best == nil || rn.CreatedAt > best.CreatedAt {
			best = &runs[i]
		}
	}
	return best
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
