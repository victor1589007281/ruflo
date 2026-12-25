package botruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"
	_ "unsafe"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

const (
	BotToolAskColleague       = "bot_ask_colleague"
	BotToolGetColleagueReport = "bot_get_colleague_reports"
)

//go:linkname botSuperGetSessionRCToolsHook github.com/anthropic/claude-go/pkg/feishu.getSessionRCToolsHook
func botSuperGetSessionRCToolsHook() func(sm *feishu.SessionManager, chatID string, reg *tool.Registry)

var (
	botSuperHookMu   sync.Mutex
	botSuperPrevHook func(sm *feishu.SessionManager, chatID string, reg *tool.Registry)
)

// installBotSuperToolsHook 幂等地把 bot_ask_colleague / bot_get_colleague_reports 挂进主会话工具注册表钩子。
// 先保留并调用原钩子（如 main.go 注入的 rc_session_* 工具），避免覆盖既有能力。
func installBotSuperToolsHook() {
	botSuperHookMu.Lock()
	defer botSuperHookMu.Unlock()
	cur := botSuperGetSessionRCToolsHook()
	if cur != nil && reflect.ValueOf(cur).Pointer() == reflect.ValueOf(botSuperToolsHookEntry).Pointer() {
		return
	}
	botSuperPrevHook = cur
	feishu.SetSessionRCToolsHook(botSuperToolsHookEntry)
}

func botSuperToolsHookEntry(sm *feishu.SessionManager, chatID string, reg *tool.Registry) {
	if reg == nil {
		return
	}
	botSuperHookMu.Lock()
	prev := botSuperPrevHook
	botSuperHookMu.Unlock()
	if prev != nil {
		prev(sm, chatID, reg)
	}
	if _, ok := reg.Get(BotToolAskColleague); !ok {
		reg.Register(&askColleagueTool{})
	}
	if _, ok := reg.Get(BotToolGetColleagueReport); !ok {
		reg.Register(&getColleagueReportsTool{})
	}
}

func (c *turnCollector) incAskColleague(key string) int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.askColleagueCounts == nil {
		c.askColleagueCounts = make(map[string]int)
	}
	c.askColleagueCounts[key]++
	return c.askColleagueCounts[key]
}

type askColleagueArgs struct {
	SubjectKey string `json:"subjectKey"`
	Message    string `json:"message"`
	TimeoutSec int    `json:"timeoutSec"`
	MaxTurns   int    `json:"maxTurns"`
	MaxTokens  int    `json:"maxTokens"`
}

type colleagueReportsArgs struct {
	SubjectKey string `json:"subjectKey"`
	Since      string `json:"since"`
	Until      string `json:"until"`
	Limit      int    `json:"limit"`
}

// AskColleague 阻塞派活给固定 subjectKey 的同事直到 run 终态或超时，返回完整未截断 reply 与清洗后报告。
// 供编排层或自定义工具直接调用（不经 turnCollector 护栏）。
func (r *Runtime) AskColleague(ctx context.Context, userID, subjectKey, message string, timeoutSec, maxTurns, maxTokens int) (map[string]any, error) {
	return r.askColleague(ctx, userID, subjectKey, message, timeoutSec, maxTurns, maxTokens, nil)
}

func (r *Runtime) askColleague(ctx context.Context, userID, subjectKey, message string, timeoutSec, maxTurns, maxTokens int, col *turnCollector) (map[string]any, error) {
	subjectKey = strings.TrimSpace(subjectKey)
	message = strings.TrimSpace(message)
	if subjectKey == "" || message == "" {
		return map[string]any{"ok": false, "error": "subjectKey and message are required"}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 已合并主体先解析到主角色，避免用源派生卡的名字/角色/会话去覆盖主角色。
	for hop := 0; hop < 8 && subjectKey != ""; hop++ {
		m, merr := r.loadRoleMeta(ctx, userID, subjectKey)
		if merr != nil || m == nil || strings.TrimSpace(m.MergedInto) == "" {
			break
		}
		subjectKey = strings.TrimSpace(m.MergedInto)
	}
	if col != nil && col.incAskColleague(subjectKey) > 4 {
		return map[string]any{"ok": false, "error": "followup_limit_reached"}, nil
	}
	// explicitTimeout 仅作为单次 run 的显式超时下发；未显式传时不在 roleMeta 里覆写角色持久 timeoutSec。
	explicitTimeout := timeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 900
	}
	if timeoutSec > 1800 {
		timeoutSec = 1800
	}

	start := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	subjectKind, boundSessionID, roleName, roleDesc := scheduledDispatchSubjectMeta(r, ctx, userID, subjectKey, ScheduledTaskInput{}, "")
	run, _, err := r.Dispatch(waitCtx, userID, botcontract.DispatchRequest{
		SubjectKey:  subjectKey,
		SubjectKind: subjectKind,
		SessionID:   boundSessionID,
		Name:        roleName,
		Role:        roleDesc,
		Title:       truncateRunes(message, 20),
		Prompt:      message,
		MaxTurns:    maxTurns,
		MaxTokens:   maxTokens,
		TimeoutSec:  explicitTimeout,
	})
	if err != nil || run == nil {
		msg := "dispatch failed"
		if err != nil {
			msg = err.Error()
		}
		return map[string]any{"ok": false, "status": "failed", "error": msg, "reply": "", "durationMs": time.Since(start).Milliseconds()}, nil
	}

	res := r.waitRunTerminal(waitCtx, userID, run.ID, timeoutSec, start)
	return res, nil
}

func (r *Runtime) waitRunTerminal(ctx context.Context, userID, runID string, timeoutSec int, start time.Time) map[string]any {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		gctx, gcancel := context.WithTimeout(context.Background(), 5*time.Second)
		cur, err := r.st.GetRun(gctx, userID, runID)
		gcancel()
		if err == nil && cur != nil && isTerminalOrPauseState(cur.State) {
			return r.colleagueResultMap(cur, start)
		}
		if ctx.Err() != nil {
			// 超时：如实把仍在跑的 run 标 failed 并写清原因（用脱离取消的 ctx 写库）。
			msg := formatTimeoutErr(timeoutSec)
			if errors.Is(ctx.Err(), context.Canceled) {
				msg = "调用已取消: context canceled"
			}
			fctx, fcancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = r.st.UpdateRunState(fctx, userID, runID, botcontract.RunStateQueued, botcontract.RunStateFailed, "", msg)
			_, _ = r.st.UpdateRunState(fctx, userID, runID, botcontract.RunStateRunning, botcontract.RunStateFailed, "", msg)
			fcancel()
			fctx2, fcancel2 := context.WithTimeout(context.Background(), 5*time.Second)
			cur, _ = r.st.GetRun(fctx2, userID, runID)
			fcancel2()
			if cur == nil {
				cur = &botcontract.Run{ID: runID, UserID: userID, State: botcontract.RunStateFailed, Error: msg}
			}
			if cur.Error == "" {
				cur.Error = msg
			}
			out := r.colleagueResultMap(cur, start)
			out["status"] = "timeout"
			out["ok"] = false
			out["error"] = msg
			return out
		}
		select {
		case <-ctx.Done():
			continue
		case <-ticker.C:
		}
	}
}

func isTerminalOrPauseState(st string) bool {
	switch st {
	case botcontract.RunStateCompleted, botcontract.RunStateFailed, botcontract.RunStateCancelled,
		botcontract.RunStateAmbiguous, botcontract.RunStateWaitingHuman:
		return true
	}
	return false
}

func (r *Runtime) colleagueResultMap(cur *botcontract.Run, start time.Time) map[string]any {
	clean := botcontract.ParseReportMarkdown(cur.Reply)
	reportMD := clean.Markdown
	if cur.ResultCard != nil && strings.TrimSpace(cur.ResultCard.ReportMarkdown) != "" {
		if p := botcontract.ParseReportMarkdown(cur.ResultCard.ReportMarkdown); p.Markdown != "" {
			reportMD = p.Markdown
		}
	}
	summary := ""
	if cur.ResultCard != nil {
		summary = cur.ResultCard.Summary
	}
	if strings.TrimSpace(summary) == "" {
		summary = clean.Summary
	}
	if strings.TrimSpace(summary) == "" {
		summary = truncateRunes(reportMD, 200)
	}

	inTok, outTok := cur.InputTokens, cur.OutputTokens
	if inTok == 0 && outTok == 0 && cur.HostRunID != "" {
		exec := r.execForSession(cur.SessionID)
		if u, terr := exec.Tokens(context.Background(), cur.HostRunID); terr == nil && u != nil {
			inTok, outTok = u.In, u.Out
			ictx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = r.st.UpdateRun(ictx, cur.UserID, cur.ID, botcontract.RunPatch{InputTokens: &inTok, OutputTokens: &outTok})
			cancel()
		}
	}

	sid := r.webappSessionIDFor(cur.SessionID)
	sessionURL := ""
	if strings.TrimSpace(sid) != "" {
		sessionURL = "/session/" + sid
	}
	durationMs := curDurationMs(cur)
	if !start.IsZero() {
		durationMs = time.Since(start).Milliseconds()
	}
	verdict := runVerdict(cur)
	errText := cur.Error
	status := cur.State
	if status == "" {
		status = "unknown"
	}
	ok := status == botcontract.RunStateCompleted
	if !ok && errText == "" {
		errText = fmt.Sprintf("同事运行未成功完成（状态 %s）", status)
	}
	return map[string]any{
		"ok":             ok,
		"status":         status,
		"reply":          cur.Reply,
		"reportMarkdown": reportMD,
		"summary":        summary,
		"runId":          cur.ID,
		"sessionId":      sid,
		"sessionUrl":     sessionURL,
		"durationMs":     durationMs,
		"inputTokens":    inTok,
		"outputTokens":   outTok,
		"verdict":        verdict,
		"error":          errText,
	}
}

func curDurationMs(cur *botcontract.Run) int64 {
	start, ok1 := parseRunTime(cur.StartedAt)
	if !ok1 {
		start, ok1 = parseRunTime(cur.CreatedAt)
	}
	fin, ok2 := parseRunTime(cur.FinishedAt)
	if ok1 && ok2 && fin.After(start) {
		return fin.Sub(start).Milliseconds()
	}
	return 0
}

// AskColleagueTool 供 botapi MCP 调用（带 userID，直接以独立后台 ctx 等待，防 HTTP 超时瞬断导致 run 悬挂）。
func (r *Runtime) AskColleagueTool(ctx context.Context, userID string, args json.RawMessage) (map[string]any, error) {
	var in askColleagueArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("%w: %v", botcontract.ErrInvalidInput, err)
		}
	}
	return r.askColleague(ctx, userID, in.SubjectKey, in.Message, in.TimeoutSec, in.MaxTurns, in.MaxTokens, nil)
}

// GetColleagueReports 查询某角色历史 run 的清洗报告（since/until 支持 RFC3339 或 YYYY-MM-DD）。
func (r *Runtime) GetColleagueReports(ctx context.Context, userID string, args json.RawMessage) (map[string]any, error) {
	var in colleagueReportsArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("%w: %v", botcontract.ErrInvalidInput, err)
		}
	}
	subjectKey := strings.TrimSpace(in.SubjectKey)
	if subjectKey == "" {
		return map[string]any{"ok": false, "error": "subjectKey is required"}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	since, hasSince, err := parseReportBoundTime(in.Since, false)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	until, hasUntil, err := parseReportBoundTime(in.Until, true)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 14
	}
	if limit > 50 {
		limit = 50
	}
	extraSubjectKeys := []string{}
	if m, merr := r.loadRoleMeta(ctx, userID, subjectKey); merr == nil && m != nil {
		if strings.TrimSpace(m.MergedInto) != "" {
			canonical := strings.TrimSpace(m.MergedInto)
			extraSubjectKeys = append(extraSubjectKeys, subjectKey)
			subjectKey = canonical
			if tm, terr := r.loadRoleMeta(ctx, userID, subjectKey); terr == nil && tm != nil {
				extraSubjectKeys = append(extraSubjectKeys, tm.LegacySubjectKeys...)
			}
		} else {
			extraSubjectKeys = append(extraSubjectKeys, m.LegacySubjectKeys...)
		}
	}
	runs, err := r.querySubjectReportsRuns(ctx, userID, subjectKey, since, until, hasSince, hasUntil, limit, extraSubjectKeys...)
	if err != nil {
		return nil, err
	}
	reports := make([]map[string]any, 0, len(runs))
	for i := range runs {
		cur := &runs[i]
		clean := botcontract.ParseReportMarkdown(cur.Reply)
		md := clean.Markdown
		if cur.ResultCard != nil && strings.TrimSpace(cur.ResultCard.ReportMarkdown) != "" {
			md = botcontract.ParseReportMarkdown(cur.ResultCard.ReportMarkdown).Markdown
		}
		summary := ""
		if cur.ResultCard != nil {
			summary = cur.ResultCard.Summary
		}
		if strings.TrimSpace(summary) == "" {
			summary = clean.Summary
		}
		reports = append(reports, map[string]any{
			"runId":        cur.ID,
			"createdAt":    cur.CreatedAt,
			"summary":      summary,
			"markdown":     md,
			"verdict":      runVerdict(cur),
			"inputTokens":  cur.InputTokens,
			"outputTokens": cur.OutputTokens,
		})
	}
	return map[string]any{"ok": true, "subjectKey": subjectKey, "reports": reports}, nil
}

func parseReportBoundTime(raw string, isUntil bool) (time.Time, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		// 日期形式按 Asia/Shanghai（失败用 UTC）解释；until 取当天最后一纳秒便于闭区间过滤。
		loc, lerr := time.LoadLocation("Asia/Shanghai")
		if lerr != nil || loc == nil {
			loc = time.UTC
		}
		t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
		if isUntil {
			t = t.Add(24*time.Hour - time.Nanosecond)
		}
		return t, true, nil
	}
	return time.Time{}, false, fmt.Errorf("%w: 无效时间 %q（支持 RFC3339 或 YYYY-MM-DD）", botcontract.ErrInvalidInput, s)
}

// handleToolAskColleague / handleToolGetColleagueReports 接入 HandleBotTool 桥接分发。
func (r *Runtime) handleToolAskColleague(ctx context.Context, sessionID string, raw json.RawMessage, col *turnCollector) (string, error) {
	var in askColleagueArgs
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("%w: %v", botcontract.ErrInvalidInput, err)
	}
	userID, _, _, err := r.resolveBridgeIdentity(ctx, sessionID, col)
	if err != nil {
		return "", err
	}
	out, err := r.askColleague(ctx, userID, in.SubjectKey, in.Message, in.TimeoutSec, in.MaxTurns, in.MaxTokens, col)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(out)
	return string(b), nil
}

func (r *Runtime) handleToolGetColleagueReports(ctx context.Context, sessionID string, raw json.RawMessage, col *turnCollector) (string, error) {
	userID, _, _, err := r.resolveBridgeIdentity(ctx, sessionID, col)
	if err != nil {
		return "", err
	}
	out, err := r.GetColleagueReports(ctx, userID, raw)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(out)
	return string(b), nil
}

// ── tool.Tool 实现（注册到 Super Bot 主会话工具表） ──────────────────────────

type askColleagueTool struct{}

func (t *askColleagueTool) Name() string { return BotToolAskColleague }

func (t *askColleagueTool) Description() string {
	return "向指定 subjectKey 的同事角色同步派活并阻塞等待其完成。返回完整未截断的最终回复 reply、清洗后的 reportMarkdown、summary、runId、sessionId、sessionUrl、tokens 与 verdict。同一轮对话对同一同事最多追问 4 次。"
}

func (t *askColleagueTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"subjectKey":{"type":"string","description":"同事固定 subjectKey"},"message":{"type":"string","description":"交办给同事的任务指令"},"timeoutSec":{"type":"integer","description":"等待超时秒数，默认900，上限1800"},"maxTurns":{"type":"integer","description":"单轮最大模型轮数，<=0不限"},"maxTokens":{"type":"integer","description":"run级累计token预算，<=0不限"}},"required":["subjectKey","message"]}`)
}

func (t *askColleagueTool) Call(ctx context.Context, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	return callBotSuperTool(ctx, input, tctx, t.Name(), func(ctx context.Context, userID string) (map[string]any, error) {
		rt := DefaultRuntime()
		return rt.AskColleagueTool(ctx, userID, input)
	})
}

func (t *askColleagueTool) IsConcurrencySafe(input json.RawMessage) bool { return false }
func (t *askColleagueTool) CheckPermissions(input json.RawMessage, tctx *tool.ToolContext) *types.PermissionResult {
	return nil
}
func (t *askColleagueTool) IsReadOnly(input json.RawMessage) bool { return false }

type getColleagueReportsTool struct{}

func (t *getColleagueReportsTool) Name() string { return BotToolGetColleagueReport }

func (t *getColleagueReportsTool) Description() string {
	return "查询指定 subjectKey 同事最近的运行报告列表（含清洗后的 markdown、summary、verdict、tokens 与 createdAt）。支持 since/until（RFC3339 或 YYYY-MM-DD）与 limit（默认14，上限50）。"
}

func (t *getColleagueReportsTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"subjectKey":{"type":"string","description":"同事固定 subjectKey"},"since":{"type":"string","description":"起始时间 RFC3339 或 YYYY-MM-DD"},"until":{"type":"string","description":"截止时间 RFC3339 或 YYYY-MM-DD"},"limit":{"type":"integer","description":"返回条数，默认14上限50"}},"required":["subjectKey"]}`)
}

func (t *getColleagueReportsTool) Call(ctx context.Context, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	return callBotSuperTool(ctx, input, tctx, t.Name(), func(ctx context.Context, userID string) (map[string]any, error) {
		rt := DefaultRuntime()
		return rt.GetColleagueReports(ctx, userID, input)
	})
}

func (t *getColleagueReportsTool) IsConcurrencySafe(input json.RawMessage) bool { return true }
func (t *getColleagueReportsTool) CheckPermissions(input json.RawMessage, tctx *tool.ToolContext) *types.PermissionResult {
	return nil
}
func (t *getColleagueReportsTool) IsReadOnly(input json.RawMessage) bool { return true }

func callBotSuperTool(ctx context.Context, input json.RawMessage, tctx *tool.ToolContext, name string, fallback func(context.Context, string) (map[string]any, error)) (*tool.ToolResult, error) {
	rt := DefaultRuntime()
	if rt == nil {
		return &tool.ToolResult{Content: `{"ok":false,"error":"bot runtime not initialized"}`, IsError: true}, nil
	}
	sid := ""
	owner := ""
	if tctx != nil {
		sid = strings.TrimSpace(tctx.SessionID)
		owner = strings.TrimSpace(tctx.OwnerID)
	}
	var out string
	var err error
	if sid != "" {
		out, err = rt.HandleBotTool(ctx, sid, name, input)
	} else if owner != "" {
		var m map[string]any
		m, err = fallback(ctx, owner)
		if err == nil {
			var b []byte
			b, err = json.Marshal(m)
			out = string(b)
		}
	} else {
		err = errors.New("missing sessionID / owner identity")
	}
	if err != nil {
		b, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
		return &tool.ToolResult{Content: string(b), IsError: true}, nil
	}
	return &tool.ToolResult{Content: out}, nil
}
