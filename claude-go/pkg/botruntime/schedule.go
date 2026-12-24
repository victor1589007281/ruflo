package botruntime

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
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
	UserID        string `json:"userId"`
	TargetKind    string `json:"targetKind"`
	SubjectKey    string `json:"subjectKey"`
	RoleName      string `json:"roleName"`
	Prompt        string `json:"prompt"`
	ExecutorType  string `json:"executorType"`
	AgentName     string `json:"agentName"`
	ModelAlias    string `json:"modelAlias"`
	MaxTurns      int    `json:"maxTurns"`
	MaxTokens     int    `json:"maxTokens"`
	TimeoutSec    int    `json:"timeoutSec"`
	SessionPolicy string `json:"sessionPolicy"`
	ReportMode    string `json:"reportMode"`
	ExternalID    string `json:"externalId"`
	RunKey        string `json:"runKey"`
	OneShot       bool   `json:"oneShot"`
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

func (r *Runtime) resolveScheduleUserID(ctx context.Context, hint string) string {
	if h := strings.TrimSpace(hint); h != "" {
		return h
	}
	known := r.knownUserIDs()
	if len(known) > 0 {
		sort.Strings(known)
		return known[0]
	}
	if db, err := r.sideDBConn(ctx); err == nil {
		var uid string
		if err := db.QueryRowContext(ctx, `SELECT user_id FROM subjects GROUP BY user_id ORDER BY COUNT(*) DESC LIMIT 1`).Scan(&uid); err == nil && strings.TrimSpace(uid) != "" {
			return strings.TrimSpace(uid)
		}
	}
	return "default"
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
	userID := r.resolveScheduleUserID(ctx, in.UserID)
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

func (r *Runtime) execScheduledBotDispatch(ctx context.Context, userID string, in ScheduledTaskInput, timeoutSec int) (ScheduledTaskOutcome, error) {
	// 固定 subjectKey 派发：绝不走 deriveScheduleSubjectKey 另造 subj_sched_*；若传入已合并的派生 key，重定向到主角色。
	subjectKey := r.resolveRoleSubjectKey(ctx, userID, strings.TrimSpace(in.SubjectKey))
	if subjectKey == "" {
		return ScheduledTaskOutcome{Accepted: false}, errors.New("bot_dispatch 缺少固定 subjectKey")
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
	if m, err := r.loadRoleMeta(ctx, userID, subjectKey); err == nil && m != nil {
		permMode = m.PermMode
	}

	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(timeoutSec)*time.Second)
	defer cancel()

	dispatchReq := botcontract.DispatchRequest{
		SubjectKey:    subjectKey,
		Title:         truncateRunes(firstNonEmptyStr(in.RoleName, promptText), 20),
		Prompt:        promptText,
		ExecutorType:  execType,
		AgentName:     in.AgentName,
		MaxTurns:      in.MaxTurns,
		MaxTokens:     in.MaxTokens,
		TimeoutSec:    timeoutSec,
		SessionPolicy: in.SessionPolicy,
		PermMode:      permMode,
		OneShot:       botcontract.OneShotConfig{Enabled: in.OneShot},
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
	sessionID := r.webappSessionIDFor(cur.SessionID)
	out := ScheduledTaskOutcome{
		Accepted:       true,
		ExternalRunID:  cur.ID,
		SubjectKey:     subjectKey,
		SessionID:      sessionID,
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
		out.ErrorText = formatTimeoutErr(timeoutSec)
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
			// 超时/取消：把仍在排队的 run 如实标 failed（用脱离取消的 ctx）。
			msg := formatTimeoutErr(timeoutSec)
			if errors.Is(waitCtx.Err(), context.Canceled) {
				msg = "定时执行上下文已取消"
			}
			fctx, fcancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = r.st.UpdateRunState(fctx, userID, runID, botcontract.RunStateQueued, botcontract.RunStateFailed, "", msg)
			_, _ = r.st.UpdateRunState(fctx, userID, runID, botcontract.RunStateRunning, botcontract.RunStateFailed, "", msg)
			fcancel()
			if cur == nil {
				cur = readRun()
			}
			return cur, true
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

	turnCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(timeoutSec)*time.Second)
	defer cancel()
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
