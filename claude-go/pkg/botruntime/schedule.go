package botruntime

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// ScheduledTaskInput 是调度适配层（pkg/schedule Executor 或 botapi 定时入口）传入的一次定时执行参数。
// 编排者在 schedule.Executor 适配里可按字段直接映射：
//
//	TargetKind  <- task.Target.Kind（"bot_dispatch" 或 "super_bot"，空默认 bot_dispatch）
//	SubjectKey  <- task.Target.SubjectKey
//	RoleName    <- firstNonEmpty(task.Target.RoleName, task.Name, run.TaskName)
//	Prompt      <- task.Target.Prompt
//	ReportMode  <- task.Target.ReportMode
//	ExecutorType<- task.Policy.ExecutorType（默认 "claude_native"）
//	AgentName / ModelAlias / MaxTurns / MaxTokens / TimeoutSec / SessionPolicy <- task.Policy.*
//	OneShot     <- task.Policy.OneShot || task.Once
//	ExternalID  <- firstNonEmpty(task.ExternalID, task.ID)
//	RunKey      <- run.RunKey
//	UserID      <- 可选；留空时自动从已知桌面用户解析（knownUsers -> subjects 表 -> "default"）。
type ScheduledTaskInput struct {
	UserID        string           `json:"userId"`
	TargetKind    string           `json:"targetKind"`
	SubjectKey    string           `json:"subjectKey"`
	RoleName      string           `json:"roleName"`
	Prompt        string           `json:"prompt"`
	ExecutorType  string           `json:"executorType"`
	AgentName     string           `json:"agentName"`
	ModelAlias    string           `json:"modelAlias"`
	MaxTurns      int              `json:"maxTurns"`
	MaxTokens     int              `json:"maxTokens"`
	TimeoutSec    int              `json:"timeoutSec"`
	SessionPolicy string           `json:"sessionPolicy"`
	ToolProfile   string           `json:"toolProfile,omitempty"`
	AllowedTools  []string         `json:"allowedTools,omitempty"`
	ReportMode    string           `json:"reportMode"`
	ExternalID    string           `json:"externalId"`
	RunKey        string           `json:"runKey"`
	OneShot       bool             `json:"oneShot"`
	Budget        *budget.Contract `json:"budget,omitempty"`
}

// ScheduledTaskOutcome 字段名/类型/JSON tag 与 C2 schedule.RunOutcome 完全一致，适配层可直接逐字段拷贝。
// 约定（与 C2 finishRun 对齐，避免 lastError 重复拼接或假推进 last_run_key）：
//   - 未受理（如参数错误、Dispatch 立即失败、未产生 ExternalRunID）：Accepted=false、ErrorText=""、返回非 nil error。
//   - 已受理并执行但失败/超时（已有 ExternalRunID）：Accepted=true、ErrorText=明确原因、Verdict="fail"、err=nil，
//     C2 据此写 task_runs.status='failed'、last_error=ErrorText，不重复拼接 "; "。
type ScheduledTaskOutcome struct {
	Accepted       bool   `json:"accepted"`
	ExternalRunID  string `json:"externalRunId"`
	SubjectKey     string `json:"subjectKey"`
	SessionID      string `json:"sessionId"`
	Verdict        string `json:"verdict"`
	Summary        string `json:"summary"`
	ReportMarkdown string `json:"reportMarkdown"`
	InputTokens    int64  `json:"inputTokens"`
	OutputTokens   int64  `json:"outputTokens"`
	ErrorText      string `json:"errorText"`
}

func (r *Runtime) resolveScheduleUserID(ctx context.Context, hint, subjectKey string) string {
	if h := strings.TrimSpace(hint); h != "" {
		return h
	}
	// 固定角色归属优先：按 subjects.key 找到角色真正的属主（避免多用户库里 knownUserIDs 字典序选错人）。
	subjectKey = strings.TrimSpace(subjectKey)
	if subjectKey != "" {
		if db, err := r.sideDBConn(ctx); err == nil {
			var uid string
			if err := db.QueryRowContext(ctx, `SELECT user_id FROM subjects WHERE key = ? LIMIT 1`, subjectKey).Scan(&uid); err == nil && strings.TrimSpace(uid) != "" {
				return strings.TrimSpace(uid)
			}
		}
	}
	// 其次选持有角色最多的桌面属主（本部署单主用户桌面，其他 user_id 往往只有 1 个外部/验收卡片）。
	if db, err := r.sideDBConn(ctx); err == nil {
		var uid string
		if err := db.QueryRowContext(ctx, `SELECT user_id FROM subjects GROUP BY user_id ORDER BY COUNT(*) DESC, MAX(updated_at) DESC LIMIT 1`).Scan(&uid); err == nil && strings.TrimSpace(uid) != "" {
			return strings.TrimSpace(uid)
		}
	}
	known := r.knownUserIDs()
	if len(known) > 0 {
		sort.Strings(known)
		return known[0]
	}
	return "default"
}

// resolveScheduledRoleSubjectKey 把定时任务的 SubjectKey（可能为 subj_sched_* 已合并派生 key 或空串）
// 与 RoleName（如 "AI 运行质量官" / "行研官" / 带“日报”后缀的任务标题）解析成固定主角色 subjectKey。
func (r *Runtime) resolveScheduledRoleSubjectKey(ctx context.Context, userID, subjectKey, roleName string) (string, error) {
	subjectKey = strings.TrimSpace(subjectKey)
	roleName = strings.TrimSpace(roleName)
	if subjectKey != "" {
		// 显式固定 subjectKey 优先且绝不串台：沿 merged_into 链跳转到规范主角色（带环保护）；
		// 若跳转后 subjects 行尚未落库（如旧调度预留的 subj_sched_<schedule-uuid> 行研方向卡），
		// 仍按该固定 key 建/复用专属角色，绝不因找不到行而退化成 roleName 匹配把多个方向压到一个角色上。
		resolved := subjectKey
		for i := 0; i < 8; i++ {
			next := strings.TrimSpace(r.resolveRoleSubjectKey(ctx, userID, resolved))
			if next == "" || next == resolved {
				break
			}
			resolved = next
		}
		return resolved, nil
	}

	roles, err := r.ListRoles(ctx, userID)
	if err != nil {
		return "", err
	}
	nonArchived := make([]botcontract.RoleDTO, 0, len(roles))
	availableNames := make([]string, 0, len(roles))
	for _, role := range roles {
		if role.Archived {
			continue
		}
		nonArchived = append(nonArchived, role)
		if !role.IsScheduleDerived && role.Name != "" {
			availableNames = append(availableNames, role.Name)
		}
	}
	// 仅当未给出显式 SubjectKey 时才按 RoleName 解析：只匹配非派生主角色，
	// 绝不回退命中另一个 IsScheduleDerived 派生角色。
	if roleName != "" {
		// 1. 名称完全相等。
		for _, role := range nonArchived {
			if role.Name == roleName && !role.IsScheduleDerived {
				return role.SubjectKey, nil
			}
		}
		// 2. 复用迁移预览的 normalizeRoleCore / matchMainRole 打分匹配（剥离“日报/定时任务”等后缀，带歧义护栏）。
		mains := make([]botcontract.Subject, 0, len(nonArchived))
		for _, role := range nonArchived {
			if role.IsScheduleDerived {
				continue
			}
			mains = append(mains, botcontract.Subject{Key: role.SubjectKey, Name: role.Name, Role: role.Name})
		}
		if m, ok := matchMainRole(botcontract.Subject{Name: roleName, Role: roleName}, mains); ok && m.Key != "" {
			return m.Key, nil
		}
	}

	return "", fmt.Errorf("无法解析定时任务目标角色（subjectKey=%q roleName=%q）；可选主角色: %s",
		subjectKey, roleName, strings.Join(availableNames, "、"))
}

// ExecuteScheduledTask 执行一次统一调度的目标任务（targetKind = bot_dispatch | super_bot）。
// 阻塞到本次执行到终态或超时再返回；使用脱离取消的上下文加 timeoutSec 超时保护，后台落库使用独立背景 ctx。
func (r *Runtime) ExecuteScheduledTask(ctx context.Context, in ScheduledTaskInput) (ScheduledTaskOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeoutSec := in.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 1800
	}
	if in.MaxTurns < 0 {
		return ScheduledTaskOutcome{Accepted: false}, fmt.Errorf("%w: maxTurns 必须 >= 0（got %d）", botcontract.ErrInvalidInput, in.MaxTurns)
	}
	if in.MaxTokens < 0 {
		return ScheduledTaskOutcome{Accepted: false}, fmt.Errorf("%w: maxTokens 必须 >= 0（got %d）", botcontract.ErrInvalidInput, in.MaxTokens)
	}
	if in.TimeoutSec < 0 {
		return ScheduledTaskOutcome{Accepted: false}, fmt.Errorf("%w: timeoutSec 必须 >= 0（got %d）", botcontract.ErrInvalidInput, in.TimeoutSec)
	}
	var taskBudget *budget.Contract
	if in.Budget != nil {
		nb, err := validateExplicitBudgetInput(in.Budget, budget.SourceSchedulePolicy)
		if err != nil {
			return ScheduledTaskOutcome{Accepted: false}, fmt.Errorf("%w: invalid budget: %v", botcontract.ErrInvalidInput, err)
		}
		taskBudget = nb
	} else {
		// cmd 适配层目前只传平铺字段：由平铺策略推导 Budget 契约（0 -> inherit，Source=schedule_policy）。
		b, err := looseFlatBudget(in.MaxTurns, timeoutSec, in.MaxTokens, false, budget.SourceSchedulePolicy)
		if err != nil {
			return ScheduledTaskOutcome{Accepted: false}, fmt.Errorf("%w: %v", botcontract.ErrInvalidInput, err)
		}
		taskBudget = b
	}
	if taskBudget.MaxTurns.Mode == budget.ModeBounded {
		in.MaxTurns = taskBudget.LegacyMaxTurns()
	} else if taskBudget.MaxTurns.Mode == budget.ModeUnlimited {
		in.MaxTurns = 0
	}
	if taskBudget.MaxTokens.Mode == budget.ModeBounded {
		in.MaxTokens = taskBudget.LegacyMaxTokens()
	} else if taskBudget.MaxTokens.Mode == budget.ModeUnlimited {
		in.MaxTokens = 0
	}
	if ws := taskBudget.LegacyTimeoutSec(); ws > 0 {
		timeoutSec = ws
	}
	in.Budget = taskBudget.FreezeEffective()
	userID := r.resolveScheduleUserID(ctx, in.UserID, in.SubjectKey)
	r.noteUser(userID)

	kind := strings.TrimSpace(in.TargetKind)
	if kind == "" {
		kind = "bot_dispatch"
	}
	switch kind {
	case "bot_dispatch":
		return r.execScheduledBotDispatch(ctx, userID, in, timeoutSec)
	case "super_bot":
		return r.execScheduledSuperBot(ctx, userID, in, timeoutSec)
	default:
		msg := fmt.Sprintf("不支持的定时 targetKind=%q（仅支持 bot_dispatch / super_bot）", kind)
		return ScheduledTaskOutcome{Accepted: false}, errors.New(msg)
	}
}

// scheduledDispatchSubjectMeta 计算定时 bot_dispatch 传给 Dispatch 的 SubjectKind/SessionID/Name/Role：
//   - 普通角色与 workflow 派生主体统一按 KindBot（native 角色分支）执行，保留原卡片 Name 不被 otter-xxxxxx 覆盖；
//   - KindClaudeSession（webapp 会话投影卡）保留其 KindClaudeSession 与 SessionID，走 deliverToWebappSession，
//     绝不覆写成 local KindBot 或丢失绑定会话。
func scheduledDispatchSubjectMeta(r *Runtime, ctx context.Context, userID, subjectKey string, in ScheduledTaskInput, execType string) (subjectKind, sessionID, name, role string) {
	subjectKind = botcontract.KindBot
	if sub, ok, err := r.findSubject(ctx, userID, subjectKey); err == nil && ok {
		if strings.TrimSpace(sub.Name) != "" {
			name = strings.TrimSpace(sub.Name)
		}
		if strings.TrimSpace(sub.Role) != "" && sub.Role != "webapp 会话" {
			role = strings.TrimSpace(sub.Role)
		}
		if sub.Kind == botcontract.KindClaudeSession || sub.Kind == "claude_session" {
			subjectKind = botcontract.KindClaudeSession
			sessionID = strings.TrimSpace(sub.SessionID)
		}
	}
	if name == "" {
		name = firstNonEmptyStr(strings.TrimSpace(in.RoleName), subjectKey)
	}
	if role == "" {
		role = firstNonEmptyStr(strings.TrimSpace(in.RoleName), "专家同事")
	}
	return subjectKind, sessionID, name, role
}

func (r *Runtime) execScheduledBotDispatch(ctx context.Context, userID string, in ScheduledTaskInput, timeoutSec int) (ScheduledTaskOutcome, error) {
	// 固定 subjectKey 派发：绝不走 deriveScheduleSubjectKey 另造 subj_sched_*；
	// 已合并派生 key 重定向主角色；SubjectKey 为空时按 RoleName（角色名或去后缀的标题）匹配规范主角色。
	subjectKey, resolveErr := r.resolveScheduledRoleSubjectKey(ctx, userID, in.SubjectKey, in.RoleName)
	if resolveErr != nil || subjectKey == "" {
		if resolveErr == nil {
			resolveErr = errors.New("bot_dispatch 未能确定固定 subjectKey")
		}
		return ScheduledTaskOutcome{Accepted: false}, resolveErr
	}
	promptText := strings.TrimSpace(in.Prompt)
	if promptText == "" {
		return ScheduledTaskOutcome{Accepted: false, SubjectKey: subjectKey}, errors.New("定时任务 prompt 不能为空")
	}
	execType := strings.TrimSpace(in.ExecutorType)
	if execType == "" {
		execType = "claude_native"
	}
	permMode := ""
	roleMeta, _ := r.loadRoleMeta(ctx, userID, subjectKey)
	if roleMeta != nil {
		permMode = roleMeta.PermMode
	}

	subjectKind, sessionID, reqName, reqRole := scheduledDispatchSubjectMeta(r, ctx, userID, subjectKey, in, execType)
	sessionPolicy := strings.TrimSpace(in.SessionPolicy)
	if subjectKind == botcontract.KindBot {
		// 定时任务默认复用角色稳定绑定会话（与手动 Dispatch 同一 sessionID 决策链），
		// 仅当任务或角色显式配置 SessionPolicy=fresh_session 才新开 session；
		// task.Once 触发的 OneShot 不再把会话切到新 UUID（否则过程与结果落到用户看不到的临时会话）。
		if sessionPolicy == "" && roleMeta != nil {
			sessionPolicy = strings.TrimSpace(roleMeta.SessionPolicy)
		}
		if sessionPolicy == "" {
			sessionPolicy = "reuse_role_session"
		}
		if r.botWorkerExec != nil && sessionPolicy != "fresh_session" {
			cand := ""
			if roleMeta != nil {
				cand = strings.TrimSpace(roleMeta.SessionID)
			}
			if cand == "" {
				cand = strings.TrimSpace(sessionID)
			}
			sessionID = r.resolveRcBotSessionID(userID, subjectKey, cand)
		}
	}

	wallUnlimited := in.Budget != nil && in.Budget.WallTimeoutSec.Mode == budget.ModeUnlimited
	budgetSrc := budget.SourceSchedulePolicy
	if in.Budget != nil && in.Budget.Source != "" {
		budgetSrc = in.Budget.Source
	}

	// 脱离外部 ctx 取消（保持既有语义），超时通过 WithTimeoutCause 携带 budget.TimeoutCause，
	// 使 pollRunUntilTerminal / requestCancelRun 能精确区分 turn_timeout 与 user_cancel / shutdown_drain。
	baseCtx, cancelCause := context.WithCancelCause(context.WithoutCancel(ctx))
	var runCtx context.Context
	var timeoutCancel context.CancelFunc
	if timeoutSec > 0 && !wallUnlimited {
		runCtx, timeoutCancel = context.WithTimeoutCause(baseCtx, time.Duration(timeoutSec)*time.Second, &budget.TimeoutCause{
			Kind:     budget.TimeoutKindTurn,
			LimitSec: float64(timeoutSec),
			Source:   budgetSrc,
		})
	} else {
		runCtx = baseCtx
	}
	defer func() {
		if timeoutCancel != nil {
			timeoutCancel()
		}
		cancelCause(context.Canceled)
	}()

	dispatchTimeoutSec := timeoutSec
	if wallUnlimited {
		dispatchTimeoutSec = 0
	}
	dispatchReq := botcontract.DispatchRequest{
		SubjectKey:    subjectKey,
		SubjectKind:   subjectKind,
		SessionID:     sessionID,
		Name:          reqName,
		Role:          reqRole,
		Title:         truncateRunes(firstNonEmptyStr(reqName, promptText), 20),
		Prompt:        promptText,
		ExecutorType:  execType,
		AgentName:     in.AgentName,
		MaxTurns:      in.MaxTurns,
		MaxTokens:     in.MaxTokens,
		TimeoutSec:    dispatchTimeoutSec,
		Budget:        cloneBudgetContract(in.Budget),
		SessionPolicy: sessionPolicy,
		ToolProfile:   in.ToolProfile,
		AllowedTools:  append([]string(nil), in.AllowedTools...),
		PermMode:      permMode,
		OneShot:       botcontract.OneShotConfig{Enabled: in.OneShot},
		// 定时任务的轮数/token/墙钟预算只属于本次回合：不写入角色持久配置、不污染会话 /ensure 默认预算，
		// 经 /turns 的 budget / maxTurns / explicitBudget 按回合下发。
		TurnBudgetOnly: true,
	}
	if m := strings.TrimSpace(in.ModelAlias); m != "" {
		dispatchReq.ModelAlias = m
		dispatchReq.ModelExplicit = true
	}

	run, _, err := r.Dispatch(runCtx, userID, dispatchReq)
	if err != nil {
		return ScheduledTaskOutcome{Accepted: false, SubjectKey: subjectKey}, err
	}
	if run == nil || run.ID == "" {
		return ScheduledTaskOutcome{Accepted: false, SubjectKey: subjectKey}, errors.New("Dispatch 未返回 run")
	}

	cur, timedOut := r.pollRunUntilTerminal(runCtx, userID, run.ID, timeoutSec)
	if cur == nil {
		cur = run
	}
	clean := botcontract.ParseReportMarkdown(cur.Reply)
	webSessionID := r.webappSessionIDFor(cur.SessionID)
	out := ScheduledTaskOutcome{
		Accepted:       true,
		ExternalRunID:  cur.ID,
		SubjectKey:     subjectKey,
		SessionID:      webSessionID,
		InputTokens:    int64(cur.InputTokens),
		OutputTokens:   int64(cur.OutputTokens),
		ReportMarkdown: clean.Markdown,
	}
	if out.ReportMarkdown == "" {
		out.ReportMarkdown = strings.TrimSpace(cur.Reply)
	}
	out.Summary = clean.Summary
	if out.Summary == "" {
		out.Summary = truncateRunes(out.ReportMarkdown, 300)
	}

	switch {
	case timedOut:
		out.Verdict = "fail"
		if cur != nil && cur.CancelReason != "" && cur.CancelReason != string(termreason.TurnTimeout) && strings.TrimSpace(cur.Error) != "" {
			out.ErrorText = cur.Error
		} else {
			out.ErrorText = formatTimeoutErr(timeoutSec)
		}
		// 若 C2 execCtx 同时到期，C2 会格式化 timeout after Ns；此处 ErrorText 保持一致含义。
		return out, nil
	case cur.State == botcontract.RunStateCompleted:
		v := runVerdict(cur)
		if v == "" || v == "info" || v == "pass" {
			v = "ready"
		}
		out.Verdict = v
		out.ErrorText = ""
		return out, nil
	default:
		out.Verdict = "fail"
		msg := strings.TrimSpace(cur.Error)
		if msg == "" {
			if cur.State == botcontract.RunStateWaitingHuman {
				msg = "角色请求人工拍板/补充信息，本轮定时任务未闭环"
			} else {
				msg = "本轮执行未成功（终态 " + cur.State + "）"
			}
		}
		out.ErrorText = msg
		return out, nil
	}
}

// pollRunUntilTerminal 用独立背景 ctx 轮询 run（不使用可能已取消的 HTTP/turn ctx 读库）。
func (r *Runtime) pollRunUntilTerminal(waitCtx context.Context, userID, runID string, timeoutSec int) (*botcontract.Run, bool) {
	r.noteUser(userID)
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	readRun := func() *botcontract.Run {
		gctx, gcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer gcancel()
		cur, err := r.st.GetRun(gctx, userID, runID)
		if err != nil {
			return nil
		}
		return cur
	}
	for {
		cur := readRun()
		if cur != nil && isTerminalOrPauseState(cur.State) {
			return cur, false
		}
		if waitCtx.Err() != nil {
			// 超时/取消：统一走 requestCancelRun 终止本地 turn 并通知远端取消、宽限等待终态回写，
			// 绝不裸 SQL 把 run CAS 成 failed（避免覆盖即将写入的 completed/cancelled 与 ResultCard）。
			reason, source, msg := cancelEndInfo(waitCtx, timeoutSec, "schedule")
			if reason == "" {
				reason = string(termreason.TurnTimeout)
				source = "schedule"
				msg = formatTimeoutErr(timeoutSec)
			}
			_ = r.requestCancelRun(runID, reason, source)

			fresh := readRun()
			if fresh == nil {
				return &botcontract.Run{
					ID: runID, UserID: userID, State: botcontract.RunStateRunning,
					Error: msg, CancelReason: reason, CancelSource: source,
				}, true
			}
			if !isTerminalOrPauseState(fresh.State) {
				// 宽限后仍未终态：交还 owner/孤儿对账器兜底，DB 里保持原状态（不虚报 failed），
				// 仅在返回给调用方的快照副本上附带原因说明。
				tmp := *fresh
				if tmp.Error == "" {
					tmp.Error = msg
				}
				if tmp.CancelReason == "" {
					tmp.CancelReason, tmp.CancelSource = reason, source
				}
				return &tmp, true
			}
			return fresh, true
		}
		select {
		case <-waitCtx.Done():
		case <-ticker.C:
		}
	}
}

func (r *Runtime) execScheduledSuperBot(ctx context.Context, userID string, in ScheduledTaskInput, timeoutSec int) (ScheduledTaskOutcome, error) {
	promptText := strings.TrimSpace(in.Prompt)
	if promptText == "" {
		return ScheduledTaskOutcome{Accepted: false}, errors.New("super_bot 定时任务 prompt 不能为空")
	}

	priorIDs := map[string]bool{}
	{
		gctx, gcancel := context.WithTimeout(context.Background(), 5*time.Second)
		if runs, err := r.st.ListRuns(gctx, userID, botcontract.SuperBotSubjectKey, nil, 50); err == nil {
			for _, rn := range runs {
				priorIDs[rn.ID] = true
			}
		}
		gcancel()
	}
	startedAt := time.Now()

	turnWallUnlimited := in.Budget != nil && in.Budget.WallTimeoutSec.Mode == budget.ModeUnlimited
	turnBudgetSrc := budget.SourceSchedulePolicy
	if in.Budget != nil && in.Budget.Source != "" {
		turnBudgetSrc = in.Budget.Source
	}
	sbBase, sbCancelCause := context.WithCancelCause(context.WithoutCancel(ctx))
	var turnCtx context.Context
	var sbTimeoutCancel context.CancelFunc
	if timeoutSec > 0 && !turnWallUnlimited {
		turnCtx, sbTimeoutCancel = context.WithTimeoutCause(sbBase, time.Duration(timeoutSec)*time.Second, &budget.TimeoutCause{
			Kind:     budget.TimeoutKindTurn,
			LimitSec: float64(timeoutSec),
			Source:   turnBudgetSrc,
		})
	} else {
		turnCtx = sbBase
	}
	defer func() {
		if sbTimeoutCancel != nil {
			sbTimeoutCancel()
		}
		sbCancelCause(context.Canceled)
	}()
	reply, _, _, runErr := r.RunSuperBotTurn(turnCtx, userID, promptText, nil)

	// RunSuperBotTurn 内部已用脱离取消的 5s dbCtx 落完 run 终态与 tokens；这里再用独立背景 ctx 找该 run 拿 runId/tokens。
	dbCtx, dbCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dbCancel()
	var cur *botcontract.Run
	if runs, err := r.st.ListRuns(dbCtx, userID, botcontract.SuperBotSubjectKey, nil, 50); err == nil {
		for i := range runs {
			rn := runs[i]
			if priorIDs[rn.ID] {
				continue
			}
			ct, ok := parseRunTime(rn.CreatedAt)
			if ok && ct.Before(startedAt.Add(-5*time.Second)) {
				continue
			}
			if rn.Prompt == promptText || cur == nil {
				tmp := rn
				cur = &tmp
				if rn.Prompt == promptText {
					break
				}
			}
		}
	}

	out := ScheduledTaskOutcome{Accepted: true}
	if cur != nil {
		out.ExternalRunID = cur.ID
		out.SubjectKey = cur.SubjectKey
		out.SessionID = cur.SessionID
		out.InputTokens = int64(cur.InputTokens)
		out.OutputTokens = int64(cur.OutputTokens)
		out.ReportMarkdown = strings.TrimSpace(botcontract.ParseReportMarkdown(cur.Reply).Markdown)
		out.Summary = botcontract.ParseReportMarkdown(cur.Reply).Summary
	}
	if out.SubjectKey == "" {
		out.SubjectKey = botcontract.SuperBotSubjectKey
	}
	if out.SessionID == "" {
		out.SessionID = botcontract.SuperBotSessionID
	}

	failed := runErr != nil || errors.Is(turnCtx.Err(), context.DeadlineExceeded)
	if failed {
		out.Verdict = "fail"
		msg := ""
		if runErr != nil {
			msg = runErr.Error()
		} else {
			msg = formatTimeoutErr(timeoutSec)
		}
		out.ErrorText = msg
		// 部分输出（去掉 RunSuperBotTurn 的空回复合成包装前缀）如实放进 reportMarkdown / summary。
		partial := strings.TrimSpace(botcontract.ParseReportMarkdown(reply).Markdown)
		if strings.HasPrefix(reply, "已执行部分操作，模型整理回复未完成：") && !strings.Contains(reply, "\n") {
			partial = ""
		}
		if partial != "" {
			out.ReportMarkdown = partial
			out.Summary = truncateRunes(partial, 300)
		} else {
			out.ReportMarkdown = ""
			out.Summary = truncateRunes(msg, 200)
		}
		return out, nil
	}

	out.Verdict = "ready"
	cleanReply := botcontract.ParseReportMarkdown(reply)
	if out.ReportMarkdown == "" {
		out.ReportMarkdown = strings.TrimSpace(cleanReply.Markdown)
	}
	if out.ReportMarkdown == "" {
		out.ReportMarkdown = strings.TrimSpace(reply)
	}
	if out.Summary == "" {
		out.Summary = firstNonEmptyStr(cleanReply.Summary, truncateRunes(out.ReportMarkdown, 300))
	}
	return out, nil
}
