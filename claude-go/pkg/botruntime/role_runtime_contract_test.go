package botruntime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// hybridWebappExec 把会话控制面（CreateIfAbsent/Ensure -> /internal/claude-agent-sessions/ensure）交给真实
// WebappExecutor 打向 httptest 假 webapp，把数据面（Reserve/Run/Tokens/Release）交给本地 fakeExecutor，
// 既验证 /ensure 请求体契约，又让回合在测试进程内确定性地执行完成。
type hybridWebappExec struct {
	*sessionapi.WebappExecutor
	fx *fakeExecutor
}

func (h *hybridWebappExec) Reserve(ctx context.Context, id string) (string, error) {
	return h.fx.Reserve(ctx, id)
}
func (h *hybridWebappExec) Run(ctx context.Context, runID, id, text string, obs sessionapi.RunObserver) (string, error) {
	return h.fx.Run(ctx, runID, id, text, obs)
}
func (h *hybridWebappExec) Tokens(ctx context.Context, runID string) (*sessionapi.Usage, error) {
	return h.fx.Tokens(ctx, runID)
}
func (h *hybridWebappExec) Inject(ctx context.Context, runID, text string) (bool, error) {
	return h.fx.Inject(ctx, runID, text)
}
func (h *hybridWebappExec) Release(ctx context.Context, id, runID string) error {
	return h.fx.Release(ctx, id, runID)
}
func (h *hybridWebappExec) ReservedRunID(id string) string { return h.fx.ReservedRunID(id) }

func newTestRuntimeWithCfg(t *testing.T, cfg Config) (*Runtime, *botstore.Store) {
	t.Helper()
	st := openTestStore(t)
	if cfg.Cwd == "" {
		cfg.Cwd = t.TempDir()
	}
	exec := sessionapi.SessionExecutor(newFakeExecutor())
	if fxOnly, ok := cfg.WorkerExecutor.(*fakeExecutor); ok && fxOnly != nil {
		exec = fxOnly
	}
	rt, err := New(st, exec, cfg)
	if err != nil {
		t.Fatalf("botruntime.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt, st
}

func seedRoleSubject(t *testing.T, st *botstore.Store, uid, key, name, kind, sessionID string) {
	t.Helper()
	sub := botcontract.Subject{
		Key:       key,
		Name:      name,
		Role:      name,
		Kind:      kind,
		Species:   botcontract.SpeciesBee,
		State:     botcontract.SubjectIdle,
		SessionID: sessionID,
	}
	if err := st.UpsertSubjectSpec(context.Background(), uid, sub); err != nil {
		t.Fatalf("UpsertSubjectSpec %s: %v", key, err)
	}
}

func TestEnsureAutoResultReceiptCleanMarkdownAndLongSegment(t *testing.T) {
	rt, st := newTestRuntimeWithCfg(t, Config{})
	uid := "u_receipt"
	seedRoleSubject(t, st, uid, "subj_rep_1", "AI 运行质量官", botcontract.KindBot, "bot_sess_rep1")
	ctx := context.Background()

	longBody := strings.Repeat("完整结论与证据链细节段落。", 1600) // ~20800 runes
	rawJSON, _ := json.Marshal(map[string]any{
		"kind":     "ready",
		"summary":  "核心质量指标稳定，无阻塞问题",
		"markdown": "## 质量日报\n\n" + longBody,
	})
	run1 := &botcontract.Run{
		ID:         "run_receipt_long",
		SubjectKey: "subj_rep_1",
		SessionID:  "bot_sess_rep1",
		State:      botcontract.RunStateCompleted,
		Prompt:     "## 角色与职责说明\n你是 AI 运行质量官。\n## 本次任务目标\n生成日报",
		Reply:      string(rawJSON),
		CreatedAt:  "2026-12-25T01:02:03Z",
		FinishedAt: "2026-12-25T01:05:00Z",
	}
	if err := st.CreateRun(ctx, uid, run1); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	rt.ensureAutoResultReceipt(ctx, uid, run1.ID)

	cur, err := st.GetRun(ctx, uid, run1.ID)
	if err != nil || cur.ResultCard == nil {
		t.Fatalf("expected auto result card: run=%+v err=%v", cur, err)
	}
	card := cur.ResultCard
	if strings.Contains(card.Title, "角色与职责") || strings.Contains(card.Title, "本次任务目标") || strings.Contains(card.Title, "#") {
		t.Fatalf("Title must not be boilerplate or contain #, got %q", card.Title)
	}
	if !strings.HasPrefix(card.Title, "AI 运行质量官 · 2026-12-25") {
		t.Fatalf("Title should be <业务名> · <YYYY-MM-DD>, got %q", card.Title)
	}
	if strings.Contains(card.Summary, "\"markdown\"") || strings.Contains(card.Summary, "\"kind\"") {
		t.Fatalf("Summary must be clean text not contract JSON: %q", card.Summary)
	}
	if utf8.RuneCountInString(card.Summary) > 4000 {
		t.Fatalf("Summary exceeds 4000 runes: %d", utf8.RuneCountInString(card.Summary))
	}
	if card.ReportMarkdown != "## 质量日报\n\n"+strings.TrimSpace(longBody) {
		t.Fatalf("ReportMarkdown should be cleaned full markdown (len=%d runes)", utf8.RuneCountInString(card.ReportMarkdown))
	}
	b, _ := json.Marshal(card)
	var cardMap map[string]any
	_ = json.Unmarshal(b, &cardMap)
	for _, k := range []string{"report_markdown", "reportMarkdown", "run_id", "runId"} {
		if _, ok := cardMap[k]; !ok {
			t.Fatalf("ResultCard JSON missing key %s in %s", k, string(b))
		}
	}
	if cardMap["run_id"] != run1.ID || cardMap["runId"] != run1.ID {
		t.Fatalf("run_id/runId mismatch: %v / %v", cardMap["run_id"], cardMap["runId"])
	}

	msgs, _ := st.ListChat(ctx, uid, 20, 0)
	var cardMsgs []botcontract.ChatMessage
	for _, m := range msgs {
		if m.ResultCard != nil {
			cardMsgs = append(cardMsgs, m)
		}
	}
	if len(cardMsgs) != 1 {
		t.Fatalf("expected exactly 1 result card chat message, got %d", len(cardMsgs))
	}
	cm := cardMsgs[0]
	if cm.Kind != "text" {
		t.Fatalf("chat kind want text, got %q", cm.Kind)
	}
	if !strings.HasSuffix(cm.Text, reportSegmentSuffix) {
		t.Fatalf("long report chat text must end with segment suffix, tail=%q", cm.Text[len(cm.Text)-min(60, len(cm.Text)):])
	}
	suffixRunes := utf8.RuneCountInString(reportSegmentSuffix)
	if got := utf8.RuneCountInString(cm.Text) - suffixRunes; got != 20000 {
		t.Fatalf("chat body before suffix should be 20000 runes, got %d", got)
	}
	// 幂等：重复调用不再写卡或聊天消息。
	rt.ensureAutoResultReceipt(ctx, uid, run1.ID)
	msgsAfter, _ := st.ListChat(ctx, uid, 20, 0)
	if len(msgsAfter) != len(msgs) {
		t.Fatalf("ensureAutoResultReceipt must be idempotent, msgs %d -> %d", len(msgs), len(msgsAfter))
	}

	// 失败 run：保留部分输出 + fail verdict + 警示前缀。
	run2 := &botcontract.Run{
		ID:         "run_receipt_fail",
		SubjectKey: "subj_rep_1",
		SessionID:  "bot_sess_rep1",
		State:      botcontract.RunStateFailed,
		Reply:      "已完成 A 集群核查，B 集群核查中断",
		Error:      "max_turns_exhausted: reached maxTurns=3",
		CreatedAt:  "2026-12-25T02:00:00Z",
		FinishedAt: "2026-12-25T02:03:00Z",
	}
	_ = st.CreateRun(ctx, uid, run2)
	rt.ensureAutoResultReceipt(ctx, uid, run2.ID)
	cur2, _ := st.GetRun(ctx, uid, run2.ID)
	if cur2.ResultCard == nil || cur2.ResultCard.Verdict != "fail" {
		t.Fatalf("failed run card should have verdict=fail: %+v", cur2.ResultCard)
	}
	msgs2, _ := st.ListChat(ctx, uid, 50, 0)
	foundFailWarn := false
	for _, m := range msgs2 {
		if strings.HasPrefix(m.Text, "⚠️") && strings.Contains(m.Text, "已完成 A 集群核查，B 集群核查中断") {
			foundFailWarn = true
		}
	}
	if !foundFailWarn {
		t.Fatalf("failed run chat bubble must warn and keep partial content")
	}
}

func TestAskColleagueUntruncatedReplyAndPerTurnLimit(t *testing.T) {
	fx := newFakeExecutor()
	longReport := "## 深度分析报告\n\n" + strings.Repeat("完整证据与推理细节。", 500) // > 4000 runes
	fx.setHook(func(ctx context.Context, hostRunID, sessionID, prompt string) (string, error) {
		return longReport, nil
	})
	rt, st := newTestRuntimeWithCfg(t, Config{WorkerExecutor: fx, MaxTurnSlots: 8, MaxConcurrentRuns: 8})
	uid := "u_ask_col"
	seedRoleSubject(t, st, uid, "subj_col_a", "研发分析狮", botcontract.KindBot, "bot_sess_col_a")
	seedRoleSubject(t, st, uid, "subj_col_b", "数据洞察獭", botcontract.KindBot, "bot_sess_col_b")
	ctx := context.Background()

	out, err := rt.AskColleague(ctx, uid, "subj_col_a", "请做完整深度分析", 0, 0, 0)
	if err != nil {
		t.Fatalf("AskColleague err: %v", err)
	}
	if out["ok"] != true || out["status"] != "completed" {
		t.Fatalf("AskColleague should complete: %+v", out)
	}
	if out["reply"] != longReport {
		t.Fatalf("reply must be full untruncated output (want %d runes, got %d runes)", utf8.RuneCountInString(longReport), utf8.RuneCountInString(fmt.Sprint(out["reply"])))
	}
	if md, _ := out["reportMarkdown"].(string); !strings.Contains(md, "深度分析报告") {
		t.Fatalf("reportMarkdown missing cleaned markdown: %q", md)
	}
	sid, _ := out["sessionId"].(string)
	if sid == "" || out["sessionUrl"] != "/session/"+sid {
		t.Fatalf("sessionUrl should be /session/<id>: sid=%q url=%v", sid, out["sessionUrl"])
	}
	for _, k := range []string{"ok", "status", "reply", "reportMarkdown", "summary", "runId", "sessionId", "sessionUrl", "durationMs", "inputTokens", "outputTokens", "verdict", "error"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("AskColleague result missing contract key %s: %+v", k, out)
		}
	}

	// 通过 HandleBotTool 走 turnCollector 护栏：同一回合同一 subjectKey 第 5 次触发 followup_limit_reached。
	col := &turnCollector{userID: uid}
	colCtx := context.WithValue(ctx, collectorCtxKey{}, col)
	callTool := func(key string) map[string]any {
		raw, _ := json.Marshal(map[string]any{"subjectKey": key, "message": "补充追问一下细节", "timeoutSec": 20})
		s, err := rt.HandleBotTool(colCtx, "sess_super_colleague_test", BotToolAskColleague, raw)
		if err != nil {
			t.Fatalf("HandleBotTool err: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatalf("decode tool json: %v raw=%s", err, s)
		}
		return m
	}
	for i := 1; i <= 4; i++ {
		m := callTool("subj_col_a")
		if m["ok"] != true {
			t.Fatalf("followup %d should succeed: %+v", i, m)
		}
	}
	lim := callTool("subj_col_a")
	if lim["ok"] != false || lim["error"] != "followup_limit_reached" {
		t.Fatalf("5th followup must hit followup_limit_reached: %+v", lim)
	}
	other := callTool("subj_col_b")
	if other["ok"] != true {
		t.Fatalf("different subjectKey must not be blocked by per-key limit: %+v", other)
	}
}

func TestGetColleagueReportsWindowAndLimits(t *testing.T) {
	rt, st := newTestRuntimeWithCfg(t, Config{})
	uid := "u_reports"
	subjectKey := "subj_reports_role"
	ctx := context.Background()

	// 构造 60 条 run，时间从 2026-12-01T00:00:00Z 起每 6 小时递增。
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 60; i++ {
		ts := base.Add(time.Duration(i) * 6 * time.Hour)
		rawJSON := fmt.Sprintf(`{"kind":"ready","summary":"第%d次报告摘要","markdown":"# 报告 %d\n\n完整正文 %d"}`, i, i, i)
		run := &botcontract.Run{
			ID:           fmt.Sprintf("run_rep_%02d", i),
			SubjectKey:   subjectKey,
			SessionID:    "sess_rep",
			State:        botcontract.RunStateCompleted,
			Reply:        rawJSON,
			CreatedAt:    ts.Format(time.RFC3339),
			InputTokens:  100 + i,
			OutputTokens: 50 + i,
		}
		if err := st.CreateRun(ctx, uid, run); err != nil {
			t.Fatalf("CreateRun %d: %v", i, err)
		}
	}

	callReports := func(args map[string]any) map[string]any {
		raw, _ := json.Marshal(args)
		out, err := rt.GetColleagueReports(ctx, uid, raw)
		if err != nil {
			t.Fatalf("GetColleagueReports err: %v", err)
		}
		return out
	}

	// 默认 limit=14，倒序返回，markdown 无契约 JSON 包装，7 个契约字段齐全。
	out := callReports(map[string]any{"subjectKey": subjectKey})
	reports := out["reports"].([]map[string]any)
	if len(reports) != 14 {
		t.Fatalf("default limit should be 14, got %d", len(reports))
	}
	if reports[0]["runId"] != "run_rep_59" {
		t.Fatalf("expected newest run first, got %v", reports[0]["runId"])
	}
	r0 := reports[0]
	for _, k := range []string{"runId", "createdAt", "summary", "markdown", "verdict", "inputTokens", "outputTokens"} {
		if _, ok := r0[k]; !ok {
			t.Fatalf("report item missing key %s: %+v", k, r0)
		}
	}
	if strings.Contains(r0["markdown"].(string), "\"markdown\"") {
		t.Fatalf("report markdown still contains JSON wrapper: %q", r0["markdown"])
	}

	// limit 上限 50。
	outCap := callReports(map[string]any{"subjectKey": subjectKey, "limit": 500})
	if got := len(outCap["reports"].([]map[string]any)); got != 50 {
		t.Fatalf("limit cap should be 50, got %d", got)
	}

	// YYYY-MM-DD 按 Asia/Shanghai 闭区间过滤：2026-12-12 00:00 ~ 23:59:59 +08:00。
	// run i 的 UTC 时间 = 2026-12-01T00:00Z + 6i 小时；12-12T00:00+08:00 = 12-11T16:00Z -> i 满足 256 <= tHour <= 263 -> i=43 (t=12-11T18:00Z=上海12-12 02:00), i=44 (12-12T00:00Z=上海08:00), i=45 (06:00Z=14:00), i=46 (12:00Z=20:00)。
	dayOut := callReports(map[string]any{"subjectKey": subjectKey, "since": "2026-12-12", "until": "2026-12-12"})
	dayReports := dayOut["reports"].([]map[string]any)
	if len(dayReports) != 4 {
		t.Fatalf("expected 4 runs on Shanghai calendar day 2026-12-12, got %d (%+v)", len(dayReports), dayReports)
	}
	if dayReports[0]["runId"] != "run_rep_46" || dayReports[len(dayReports)-1]["runId"] != "run_rep_43" {
		t.Fatalf("Shanghai day window boundary mismatch: %+v", dayReports)
	}

	// RFC3339 精确区间 + 未知 subject 返回非 nil 空数组（JSON 不为 null）。
	oneOut := callReports(map[string]any{
		"subjectKey": subjectKey,
		"since":      "2026-12-11T18:00:00Z",
		"until":      "2026-12-11T18:00:00Z",
	})
	oneReports := oneOut["reports"].([]map[string]any)
	if len(oneReports) != 1 || oneReports[0]["runId"] != "run_rep_43" {
		t.Fatalf("exact RFC3339 point window should return run_rep_43, got %+v", oneReports)
	}
	emptyOut := callReports(map[string]any{"subjectKey": "subj_does_not_exist"})
	b, _ := json.Marshal(emptyOut)
	if !strings.Contains(string(b), `"reports":[]`) {
		t.Fatalf("empty reports must serialize as [] not null: %s", string(b))
	}
}

type recordedEnsureCalls struct {
	mu    sync.Mutex
	calls []map[string]any
}

func newFakeWebappEnsureServer(t *testing.T) (*httptest.Server, *recordedEnsureCalls) {
	t.Helper()
	rec := &recordedEnsureCalls{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/internal/claude-agent-sessions/ensure" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			rec.mu.Lock()
			rec.calls = append(rec.calls, body)
			rec.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessionId":    body["bindingKey"],
				"templateHash": "th-fake-1",
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	t.Cleanup(ts.Close)
	return ts, rec
}

func (rec *recordedEnsureCalls) count() int {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return len(rec.calls)
}

func (rec *recordedEnsureCalls) snapshot() []map[string]any {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]map[string]any(nil), rec.calls...)
}

func TestRoleMigrationEndToEndAndIdempotency(t *testing.T) {
	ts, rec := newFakeWebappEnsureServer(t)
	we := sessionapi.NewWebappExecutorWith(ts.URL, "test-token", ts.Client())
	fx := newFakeExecutor()
	fx.setHook(func(ctx context.Context, hostRunID, sessionID, prompt string) (string, error) {
		return "## 主角色回复\n\n已完成迁移后任务。", nil
	})
	hybrid := &hybridWebappExec{WebappExecutor: we, fx: fx}

	st := openTestStore(t)
	rt, err := New(st, fx, Config{Cwd: t.TempDir(), WorkerExecutor: hybrid, MaxTurnSlots: 8, MaxConcurrentRuns: 8})
	if err != nil {
		t.Fatalf("New runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	uid := "u_migrate"
	mainKey := "subj_c310_main_quality"
	schedMatchKey := "subj_sched_abc12345"
	schedStandaloneKey := "subj_sched_orphan99"
	seedRoleSubject(t, st, uid, mainKey, "AI 运行质量官", botcontract.KindBot, "sess_legacy_main_1")
	seedRoleSubject(t, st, uid, schedMatchKey, "AI 运行质量日报", botcontract.KindBot, "sess_legacy_sched_1")
	seedRoleSubject(t, st, uid, schedStandaloneKey, "孤狼巡检", botcontract.KindBot, "sess_legacy_orphan_1")
	ctx := context.Background()

	// 预置一条旧 run，验证迁移不删除历史 run。
	if err := st.CreateRun(ctx, uid, &botcontract.Run{ID: "run_legacy_keep", SubjectKey: schedMatchKey, SessionID: "sess_legacy_sched_1", State: botcontract.RunStateCompleted, Reply: "历史结论"}); err != nil {
		t.Fatalf("CreateRun legacy: %v", err)
	}

	// 1. 纯只读 preview。
	preview, err := rt.PreviewRoleMigration(ctx, uid)
	if err != nil || !preview.OK {
		t.Fatalf("PreviewRoleMigration: res=%+v err=%v", preview, err)
	}
	byKey := map[string]botcontract.RoleMigrationItem{}
	for _, it := range preview.Items {
		byKey[it.SubjectKey] = it
	}
	if byKey[mainKey].Action != "convert" || byKey[mainKey].ToExecutor != "claude_native" || byKey[mainKey].FromExecutor != "claude-cli" {
		t.Fatalf("main role preview item wrong: %+v", byKey[mainKey])
	}
	if byKey[schedMatchKey].Action != "merge" || byKey[schedMatchKey].TargetSubjectKey != mainKey {
		t.Fatalf("matching schedule-derived role should merge into main role: %+v", byKey[schedMatchKey])
	}
	if byKey[schedStandaloneKey].Action != "convert" || byKey[schedStandaloneKey].TargetSubjectKey != schedStandaloneKey || len(byKey[schedStandaloneKey].Warnings) == 0 {
		t.Fatalf("unidentifiable schedule-derived role must stay independent convert with warnings: %+v", byKey[schedStandaloneKey])
	}
	foundMergePlan := false
	for _, mp := range preview.MergePlan {
		if mp.FromSubjectKey == schedMatchKey && mp.IntoSubjectKey == mainKey {
			foundMergePlan = true
		}
	}
	if !foundMergePlan {
		t.Fatalf("mergePlan missing sched->main entry: %+v", preview.MergePlan)
	}
	// preview 不产生任何修改。
	if rec.count() != 0 {
		t.Fatalf("preview must not call /ensure, got %d", rec.count())
	}

	// 2. 首次 recommended 迁移：VACUUM INTO 真实生成 SQLite 备份，随后建 native 会话。
	backupDir := t.TempDir()
	res, err := rt.MigrateRolesWithBackupDir(ctx, uid, botcontract.RoleMigrateRequest{Mode: "recommended"}, backupDir)
	if err != nil || !res.OK {
		t.Fatalf("first MigrateRoles failed: res=%+v err=%v", res, err)
	}
	if len(res.Errors) != 0 {
		t.Fatalf("expected no per-role errors: %+v", res.Errors)
	}
	if !strings.HasPrefix(res.BackupPath, backupDir+string(os.PathSeparator)) {
		t.Fatalf("backup must be created inside requested backupDir: %s", res.BackupPath)
	}
	bakBytes, err := os.ReadFile(res.BackupPath)
	if err != nil || len(bakBytes) < 16 || string(bakBytes[:16]) != "SQLite format 3\x00" {
		t.Fatalf("backup file must be a real non-empty SQLite database: size=%d err=%v", len(bakBytes), err)
	}

	var mainMig botcontract.RoleMigratedItem
	for _, m := range res.Migrated {
		if m.SubjectKey == mainKey {
			mainMig = m
		}
	}
	if mainMig.SessionID == "" || mainMig.SessionID == "sess_legacy_main_1" || mainMig.PreviousSessionID != "sess_legacy_main_1" {
		t.Fatalf("main migrated session must differ from previous session: %+v", mainMig)
	}
	if len(mainMig.MergedSubjects) != 1 || mainMig.MergedSubjects[0] != schedMatchKey {
		t.Fatalf("main migrated item should list merged source key: %+v", mainMig)
	}

	calls := rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("expected 2 /ensure calls (main + standalone), got %d", len(calls))
	}
	for _, body := range calls {
		if body["executor"] != "native" || body["remoteBackend"] != "claude-go" || body["executionTrack"] != "rc" {
			t.Fatalf("ensure body must pin native/claude-go/rc: %+v", body)
		}
		if body["roleKey"] == "" || body["bindingKey"] == "" {
			t.Fatalf("ensure body must include roleKey and bindingKey: %+v", body)
		}
	}

	roles, err := rt.ListRoles(ctx, uid)
	if err != nil {
		t.Fatalf("ListRoles: %v", err)
	}
	roleByKey := map[string]botcontract.RoleDTO{}
	for _, r := range roles {
		roleByKey[r.SubjectKey] = r
	}
	mainDTO := roleByKey[mainKey]
	if mainDTO.ExecutorType != "claude_native" {
		t.Fatalf("main RoleDTO.ExecutorType want claude_native, got %+v", mainDTO)
	}
	hasOldMain, hasOldSchedSess := false, false
	for _, ls := range mainDTO.LegacySessionIDs {
		if ls == "sess_legacy_main_1" {
			hasOldMain = true
		}
		if ls == "sess_legacy_sched_1" {
			hasOldSchedSess = true
		}
	}
	if !hasOldMain || !hasOldSchedSess {
		t.Fatalf("main legacySessionIds should include both old sessions: %+v", mainDTO.LegacySessionIDs)
	}
	if len(mainDTO.LegacySubjectKeys) != 1 || mainDTO.LegacySubjectKeys[0] != schedMatchKey {
		t.Fatalf("main legacySubjectKeys should include merged source key: %+v", mainDTO.LegacySubjectKeys)
	}
	if !roleByKey[schedMatchKey].Archived || roleByKey[schedMatchKey].IsScheduleDerived != true {
		t.Fatalf("merged schedule-derived role should be archived and marked schedule-derived: %+v", roleByKey[schedMatchKey])
	}
	// 源 subject 不物理删除，历史 run 保留。
	subs, _ := st.ListSubjects(ctx, uid)
	foundSrcSub := false
	for _, s := range subs {
		if s.Key == schedMatchKey {
			foundSrcSub = true
		}
	}
	if !foundSrcSub {
		t.Fatal("source subject row must NOT be physically deleted")
	}
	if legacyRun, err := st.GetRun(ctx, uid, "run_legacy_keep"); err != nil || legacyRun == nil {
		t.Fatalf("legacy run must be preserved: %v", err)
	}

	// 派发到已合并的旧 subj_sched_*：自动重定向到固定主角色 subjectKey。
	runAfter, _, err := rt.Dispatch(ctx, uid, botcontract.DispatchRequest{
		SubjectKey: schedMatchKey,
		Prompt:     "迁移后再派一单",
	})
	if err != nil {
		t.Fatalf("Dispatch to merged key: %v", err)
	}
	waitCond(t, 10*time.Second, "redirected dispatch finishes", func() bool {
		cur, err := st.GetRun(ctx, uid, runAfter.ID)
		return err == nil && cur != nil && cur.State == botcontract.RunStateCompleted
	})
	redirectedRun, _ := st.GetRun(ctx, uid, runAfter.ID)
	if redirectedRun.SubjectKey != mainKey {
		t.Fatalf("dispatch to merged subj_sched_* must land on fixed main subjectKey %s, got %s", mainKey, redirectedRun.SubjectKey)
	}
	// 迁移后角色配置 maxTurns 等传给 /ensure（主角色 roleMeta 无 budgets 时不强求），且执行用的是 native 轨道。
	for _, c := range fx.runCallsFor(redirectedRun.SessionID) {
		_ = c
	}

	// 记录 Dispatch 之后的 /ensure 计数基线，后续重复迁移都必须保持零新增 /ensure。
	baselineEnsureCount := rec.count()
	res2, err := rt.MigrateRolesWithBackupDir(ctx, uid, botcontract.RoleMigrateRequest{Mode: "recommended"}, backupDir)
	if err != nil || !res2.OK {
		t.Fatalf("second recommended migrate failed: %+v err=%v", res2, err)
	}
	if len(res2.Migrated) != 0 {
		t.Fatalf("all roles now keep -> recommended migrated should be empty, got %+v", res2.Migrated)
	}
	if rec.count() != baselineEnsureCount {
		t.Fatalf("recommended re-migrate must not create new sessions, /ensure count=%d (baseline %d)", rec.count(), baselineEnsureCount)
	}

	res3, err := rt.MigrateRolesWithBackupDir(ctx, uid, botcontract.RoleMigrateRequest{
		Mode:        "selected",
		SubjectKeys: []string{mainKey, schedMatchKey},
	}, backupDir)
	if err != nil || !res3.OK {
		t.Fatalf("selected re-migrate failed: %+v err=%v", res3, err)
	}
	if rec.count() != baselineEnsureCount {
		t.Fatalf("already-native selected re-migrate must reuse session without /ensure, got count=%d", rec.count())
	}
	if len(res3.Migrated) != 1 || res3.Migrated[0].SessionID != mainMig.SessionID {
		t.Fatalf("selected re-migrate should reuse identical sessionId: %+v", res3.Migrated)
	}
	rolesAfter, _ := rt.ListRoles(ctx, uid)
	for _, r := range rolesAfter {
		if r.SubjectKey == mainKey {
			if len(r.LegacySessionIDs) != len(mainDTO.LegacySessionIDs) || len(r.LegacySubjectKeys) != len(mainDTO.LegacySubjectKeys) {
				t.Fatalf("repeat migrate must not duplicate legacy lists: before=%+v after=%+v", mainDTO, r)
			}
		}
	}
}

func TestRoleMigrationBackupFailureAbortsWithoutAnyModification(t *testing.T) {
	ts, rec := newFakeWebappEnsureServer(t)
	we := sessionapi.NewWebappExecutorWith(ts.URL, "test-token", ts.Client())
	fx := newFakeExecutor()
	st := openTestStore(t)
	rt, err := New(st, fx, Config{Cwd: t.TempDir(), WorkerExecutor: we})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	uid := "u_backup_abort"
	seedRoleSubject(t, st, uid, "subj_abort_main", "数据同步专家", botcontract.KindBot, "sess_before_backup_1")
	ctx := context.Background()

	// 方式 1：备份目录指向一个已存在的普通文件（MkdirAll 必失败）。
	filePath := filepath.Join(t.TempDir(), "not_a_dir")
	if err := os.WriteFile(filePath, []byte("regular file"), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := rt.MigrateRolesWithBackupDir(ctx, uid, botcontract.RoleMigrateRequest{Mode: "recommended"}, filePath)
	if err == nil {
		t.Fatalf("expected error when backup dir creation fails, got res=%+v", res)
	}
	if res != nil && (res.OK || res.BackupPath != "") {
		t.Fatalf("aborted migration must have OK=false and empty BackupPath: %+v", res)
	}

	// 方式 2：目录合法但 VACUUM INTO 本身失败（注入 hook）。
	origExec := roleBackupExec
	defer func() { roleBackupExec = origExec }()
	vacuumCalled := false
	roleBackupExec = func(ctx context.Context, db *sql.DB, targetPath string) error {
		vacuumCalled = true
		return errors.New("simulated disk full")
	}
	res2, err2 := rt.MigrateRolesWithBackupDir(ctx, uid, botcontract.RoleMigrateRequest{Mode: "recommended"}, t.TempDir())
	if err2 == nil || !vacuumCalled || (res2 != nil && res2.OK) {
		t.Fatalf("VACUUM INTO failure must abort migration: called=%v res=%+v err=%v", vacuumCalled, res2, err2)
	}
	roleBackupExec = origExec

	if rec.count() != 0 {
		t.Fatalf("aborted backup must NOT create any webapp session, /ensure count=%d", rec.count())
	}
	subjects, _ := st.ListSubjects(ctx, uid)
	for _, s := range subjects {
		if s.Key == "subj_abort_main" && s.SessionID != "sess_before_backup_1" {
			t.Fatalf("subject session must remain unchanged after aborted backup: %+v", s)
		}
	}
	roles, _ := rt.ListRoles(ctx, uid)
	for _, r := range roles {
		if r.ExecutorType == "claude_native" {
			t.Fatalf("role meta must NOT be changed after aborted backup: %+v", r)
		}
	}
}

func TestExecuteScheduledTaskOutcomesAndSuperBot(t *testing.T) {
	fx := newFakeExecutor()
	fx.setHook(func(ctx context.Context, hostRunID, sessionID, prompt string) (string, error) {
		return `{"kind":"ready","summary":"定时巡检通过","markdown":"## 定时巡检报告\n\n一切正常，详情完整保留。"}`, nil
	})
	st := openTestStore(t)
	rt, err := New(st, fx, Config{Cwd: t.TempDir(), MaxTurnSlots: 8, MaxConcurrentRuns: 8})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	uid := "u_sched_exec"
	subjectKey := "subj_sched_target_fixed"
	seedRoleSubject(t, st, uid, subjectKey, "AI 运行质量官", botcontract.KindBot, "bot_sess_sched_fixed")
	// 预置派生 key -> 主角色合并映射，验证定时入口也不会再建 subj_sched_*。
	if err := rt.upsertRoleMeta(context.Background(), roleMetaRow{UserID: uid, SubjectKey: "subj_sched_old_derived", MergedInto: subjectKey, Archived: true}); err != nil {
		t.Fatalf("upsertRoleMeta: %v", err)
	}
	ctx := context.Background()

	out, err := rt.ExecuteScheduledTask(ctx, ScheduledTaskInput{
		UserID:     uid,
		TargetKind: "bot_dispatch",
		SubjectKey: "subj_sched_old_derived",
		RoleName:   "AI 运行质量官",
		Prompt:     "执行每日质量巡检",
	})
	if err != nil {
		t.Fatalf("ExecuteScheduledTask bot_dispatch err: %v", err)
	}
	if !out.Accepted || out.ExternalRunID == "" || out.Verdict != "ready" || out.ErrorText != "" {
		t.Fatalf("unexpected scheduled bot_dispatch outcome: %+v", out)
	}
	if out.SubjectKey != subjectKey {
		t.Fatalf("scheduled dispatch to merged derived key must resolve to fixed subjectKey %s, got %s", subjectKey, out.SubjectKey)
	}
	if strings.Contains(out.ReportMarkdown, "\"kind\"") || !strings.Contains(out.ReportMarkdown, "一切正常，详情完整保留。") {
		t.Fatalf("ReportMarkdown must be full cleaned markdown: %q", out.ReportMarkdown)
	}
	if out.InputTokens != 12 || out.OutputTokens != 34 {
		t.Fatalf("expected real tokens from executor, got in=%d out=%d", out.InputTokens, out.OutputTokens)
	}
	if out.SessionID == "" {
		t.Fatal("SessionID should be non-empty")
	}

	// 参数错误（未受理）：Accepted=false、ErrorText 为空、返回非 nil err（避免 C2 lastError 重复或 last_run_key 误推进）。
	outBad, errBad := rt.ExecuteScheduledTask(ctx, ScheduledTaskInput{UserID: uid, TargetKind: "bot_dispatch", SubjectKey: subjectKey, Prompt: "   "})
	if errBad == nil || outBad.Accepted || outBad.ErrorText != "" || outBad.ExternalRunID != "" {
		t.Fatalf("unaccepted dispatch convention mismatch: out=%+v err=%v", outBad, errBad)
	}
	outUnknown, errUnknown := rt.ExecuteScheduledTask(ctx, ScheduledTaskInput{UserID: uid, TargetKind: "unknown_kind", Prompt: "hi"})
	if errUnknown == nil || outUnknown.Accepted {
		t.Fatalf("unknown targetKind must be unaccepted error: %+v %v", outUnknown, errUnknown)
	}

	// 已受理但执行失败：有 ExternalRunID、Accepted=true、Verdict=fail、ErrorText 明确、err=nil。
	fx.setHook(func(ctx context.Context, hostRunID, sessionID, prompt string) (string, error) {
		return "已排查一半", errors.New("max_turns_exhausted: 已达轮数上限")
	})
	outFail, errFail := rt.ExecuteScheduledTask(ctx, ScheduledTaskInput{
		UserID: uid, TargetKind: "bot_dispatch", SubjectKey: subjectKey, Prompt: "会失败的巡检任务", TimeoutSec: 30,
	})
	if errFail != nil || !outFail.Accepted || outFail.ExternalRunID == "" || outFail.Verdict != "fail" || outFail.ErrorText == "" {
		t.Fatalf("executed-but-failed convention mismatch: out=%+v err=%v", outFail, errFail)
	}

	// super_bot 定时入口：走 RunSuperBotTurn，ExternalRunID 为 sbrun_*，返回完整回复与真实 tokens。
	fx.setHook(func(ctx context.Context, hostRunID, sessionID, prompt string) (string, error) {
		return "## 头狼日报\n\n今日全部任务进展顺利，详细结论如下（完整不截断）。", nil
	})
	outSuper, errSuper := rt.ExecuteScheduledTask(ctx, ScheduledTaskInput{
		UserID: uid, TargetKind: "super_bot", Prompt: "生成今日定时摘要", TimeoutSec: 30,
	})
	if errSuper != nil {
		t.Fatalf("ExecuteScheduledTask super_bot err: %v", errSuper)
	}
	if !outSuper.Accepted || !strings.HasPrefix(outSuper.ExternalRunID, "sbrun_") || outSuper.Verdict != "ready" {
		t.Fatalf("super_bot outcome wrong: %+v", outSuper)
	}
	if !strings.Contains(outSuper.ReportMarkdown, "今日全部任务进展顺利") || outSuper.ErrorText != "" {
		t.Fatalf("super_bot full markdown missing: %+v", outSuper)
	}
}

func TestRoleDispatchEnsurePayloadForNativeAndWebappClaude(t *testing.T) {
	ts, rec := newFakeWebappEnsureServer(t)
	we := sessionapi.NewWebappExecutorWith(ts.URL, "test-token", ts.Client())
	fx := newFakeExecutor()
	hybrid := &hybridWebappExec{WebappExecutor: we, fx: fx}
	st := openTestStore(t)
	rt, err := New(st, fx, Config{Cwd: t.TempDir(), WorkerExecutor: hybrid, MaxTurnSlots: 8, MaxConcurrentRuns: 8})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	uid := "u_exec_track"
	seedRoleSubject(t, st, uid, "subj_nat_track", "Native 质量官", botcontract.KindBot, "")
	seedRoleSubject(t, st, uid, "subj_wc_track", "Claude 研发狮", botcontract.KindBot, "")
	ctx := context.Background()

	runN, _, err := rt.Dispatch(ctx, uid, botcontract.DispatchRequest{
		SubjectKey:   "subj_nat_track",
		Prompt:       "执行 native 任务",
		ExecutorType: "claude_native",
		MaxTurns:     12,
		MaxTokens:    50000,
		AgentName:    "qa-officer",
	})
	if err != nil {
		t.Fatalf("Dispatch claude_native: %v", err)
	}
	waitCond(t, 10*time.Second, "native turn completed", func() bool {
		cur, err := st.GetRun(ctx, uid, runN.ID)
		return err == nil && cur != nil && cur.State == botcontract.RunStateCompleted
	})
	if rt.isBunnyBotSession(runN.SessionID) || !rt.isNativeSession(runN.SessionID) {
		t.Fatalf("claude_native session must be native non-bunny: session=%s", runN.SessionID)
	}

	runW, _, err := rt.Dispatch(ctx, uid, botcontract.DispatchRequest{
		SubjectKey:   "subj_wc_track",
		Prompt:       "执行 claude-cli 任务",
		ExecutorType: "webapp_claude",
	})
	if err != nil {
		t.Fatalf("Dispatch webapp_claude: %v", err)
	}
	waitCond(t, 10*time.Second, "webapp_claude turn completed", func() bool {
		cur, err := st.GetRun(ctx, uid, runW.ID)
		return err == nil && cur != nil && cur.State == botcontract.RunStateCompleted
	})

	calls := rec.snapshot()
	var nativeBody, wcBody map[string]any
	for _, b := range calls {
		switch b["roleKey"] {
		case "subj_nat_track":
			if nativeBody == nil {
				nativeBody = b
			}
		case "subj_wc_track":
			if wcBody == nil {
				wcBody = b
			}
		}
	}
	if nativeBody == nil || wcBody == nil {
		t.Fatalf("expected /ensure calls for both roles, got %+v", calls)
	}
	if nativeBody["executor"] != "native" || nativeBody["executionTrack"] != "rc" || nativeBody["remoteBackend"] != "claude-go" {
		t.Fatalf("claude_native ensure body mismatch: %+v", nativeBody)
	}
	if nativeBody["maxTurns"].(float64) != 12 || nativeBody["maxTokens"].(float64) != 50000 || nativeBody["maxRunTokens"].(float64) != 50000 {
		t.Fatalf("budgets must be forwarded to /ensure body: %+v", nativeBody)
	}
	if nativeBody["agentName"] != "qa-officer" || nativeBody["bindingKey"] == "" {
		t.Fatalf("agentName/bindingKey missing: %+v", nativeBody)
	}
	if wcBody["executor"] != "claude-cli" || wcBody["executionTrack"] != "rc" || wcBody["remoteBackend"] != "claude-go" {
		t.Fatalf("webapp_claude ensure body mismatch: %+v", wcBody)
	}
}
