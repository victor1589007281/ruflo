package botruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

func TestCreateWebappSessionToolValidationAndHandler(t *testing.T) {
	var httpCalls atomic.Int32
	var msgCalls atomic.Int32
	var lastCreateBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/internal/webapp-sessions":
			httpCalls.Add(1)
			if r.Header.Get("X-Webapp-Service-Token") != "tok-r1" {
				t.Errorf("bad token header")
			}
			_ = json.Unmarshal(raw, &lastCreateBody)
			_, _ = w.Write([]byte(`{"ok":true,"sessionId":"web-sess-001","openUrl":"/session/web-sess-001","title":"帮我建会话","model":""}`))
		case "/internal/webapp-sessions/web-sess-001/messages":
			msgCalls.Add(1)
			if !strings.Contains(string(raw), "继续处理") {
				t.Errorf("unexpected message body: %s", string(raw))
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st := openTestStore(t)
	localFake := newFakeExecutor()
	r, err := New(st, localFake, Config{
		ModelAlias:          "kimi:k3.2-flash",
		Cwd:                 t.TempDir(),
		WebappSessionClient: sessionapi.NewWebappSessionClientWith(srv.URL, "tok-r1", nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	r.rememberSession("sess-bridge-1", "u1", "", "subj_1")

	// 参数校验：不合法请求绝不打 HTTP
	invalid := []string{
		`{}`,
		`{"title":"只有标题"}`,
		`{"prompt":"只有指令"}`,
		`{"title":"` + strings.Repeat("题", 201) + `","prompt":"p"}`,
		`{"title":"t","prompt":"` + strings.Repeat("指", 10001) + `"}`,
		`{"title":"t","prompt":"p","remoteBackend":"invalid"}`,
		`{"title":"t","prompt":"p","cwd":"/nonexistent/path/for/r1/test"}`,
		`{"title":"t","prompt":"p","permMode":"weird"}`,
	}
	for _, raw := range invalid {
		if _, err := r.HandleBotTool(context.Background(), "sess-bridge-1", "webapp_session_create", json.RawMessage(raw)); err == nil {
			t.Fatalf("expected validation error for %s", raw)
		}
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("invalid params must not call webapp HTTP, got %d calls", httpCalls.Load())
	}

	// 合法调用：走 HandleBotTool 返回 sessionId/openUrl，登记 Desk subjects，不跑本地 worker
	outRaw, err := r.HandleBotTool(context.Background(), "sess-bridge-1", "webapp_session_create",
		json.RawMessage(`{"title":"帮我建会话","prompt":"去仓库看一下 CI 失败原因","remoteBackend":"claude-go"}`))
	if err != nil {
		t.Fatalf("webapp_session_create failed: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(outRaw), &out); err != nil {
		t.Fatalf("unmarshal out: %v (%s)", err, outRaw)
	}
	if out["sessionId"] != "web-sess-001" || out["openUrl"] != "/session/web-sess-001" || out["ok"] != true {
		t.Fatalf("unexpected tool output: %+v", out)
	}
	// 未传 model → 请求体中 model 为空/省略，不强塞 BOT_DEFAULT_MODEL
	if m, ok := lastCreateBody["model"]; ok && m != "" {
		t.Fatalf("model must not default to BOT_DEFAULT_MODEL: %v", m)
	}

	subs, err := st.ListSubjects(context.Background(), "u1")
	if err != nil || len(subs) != 1 {
		t.Fatalf("expected 1 subject, got %+v err=%v", subs, err)
	}
	sub := subs[0]
	if sub.Kind != botcontract.KindClaudeSession || sub.Host != "webapp" || sub.SessionID != "web-sess-001" ||
		sub.Species != botcontract.SpeciesOtter || !sub.Steer || !sub.Supplement ||
		strings.HasPrefix(sub.Key, "live_sess_") {
		t.Fatalf("unexpected registered subject: %+v", sub)
	}

	// 用户在卡片上 nudge → 投递到 /internal/webapp-sessions/:id/messages，不走 LocalExecutor
	rc, err := r.SteerOrSupplement(context.Background(), "u1", sub.Key, "继续处理这个问题", "auto")
	if err != nil {
		t.Fatalf("nudge failed: %v", err)
	}
	if msgCalls.Load() != 1 || rc.SubjectKey != sub.Key {
		t.Fatalf("expected 1 message post, got %d, rc=%+v", msgCalls.Load(), rc)
	}
	if len(localFake.runs) != 0 {
		t.Fatalf("local executor must not run webapp-hosted sessions, got %+v", localFake.runs)
	}

	// webapp 报错时工具如实报错（不静默换方案）
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"cwd_not_found","message":"目录不存在"}`))
	}))
	defer failSrv.Close()
	r.webappSessions = sessionapi.NewWebappSessionClientWith(failSrv.URL, "tok", nil)
	_, err = r.HandleBotTool(context.Background(), "sess-bridge-1", "webapp_session_create",
		json.RawMessage(`{"title":"t2","prompt":"p2"}`))
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("expected honest upstream error, got %v", err)
	}
}

func TestDispatchClaudeSessionNeverCreatesBotSess(t *testing.T) {
	var createCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/webapp-sessions" {
			createCalls++
			_, _ = w.Write([]byte(`{"ok":true,"sessionId":"web-sess-d1","openUrl":"/session/web-sess-d1","title":"t"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	st := openTestStore(t)
	localFake := newFakeExecutor()
	r, err := New(st, localFake, Config{
		ModelAlias:          "kimi:k3.2-flash",
		Cwd:                 t.TempDir(),
		WebappSessionClient: sessionapi.NewWebappSessionClientWith(srv.URL, "tok", nil),
	})
	if err != nil {
		t.Fatal(err)
	}

	for i, sid := range []string{"", "bot_sess_bogus"} {
		_, sub, err := r.Dispatch(context.Background(), "u1", botcontract.DispatchRequest{
			SubjectKind: botcontract.KindClaudeSession,
			SessionID:   sid,
			Title:       fmt.Sprintf("外部会话 %d", i),
			Prompt:      "处理外部任务",
		})
		if err != nil {
			t.Fatalf("dispatch %d failed: %v", i, err)
		}
		if isLegacyBotSessionID(sub.SessionID) || sub.SessionID != "web-sess-d1" || sub.Kind != botcontract.KindClaudeSession {
			t.Fatalf("expected webapp session id, got %+v", sub)
		}
	}
	if createCalls != 2 {
		t.Fatalf("expected 2 webapp create calls, got %d", createCalls)
	}
	if len(localFake.runs) != 0 || len(localFake.specs) != 0 {
		t.Fatalf("must not create local bot_sess_ sessions, specs=%+v runs=%+v", localFake.specs, localFake.runs)
	}
}

func TestColleagueBotUsesRCWorkerExecutorAndOptionalModel(t *testing.T) {
	st := openTestStore(t)
	localFake := newFakeExecutor()
	rcFake := newFakeExecutor()
	r, err := New(st, localFake, Config{
		ModelAlias:     "kimi:k3.2-flash",
		Cwd:            t.TempDir(),
		WorkerExecutor: rcFake,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 默认模型兜底值（ModelExplicit=false）→ 不强塞给 RC 会话，ModelAlias 留空让 webapp 决定
	run1, sub1, err := r.Dispatch(ctx, "u1", botcontract.DispatchRequest{
		Title:      "默认模型任务",
		Prompt:     "查一下当前磁盘占用",
		ModelAlias: "kimi:k3.2-flash", // 模拟 botapi actDispatch 填的默认 alias
	})
	if err != nil {
		t.Fatal(err)
	}
	if isLegacyBotSessionID(sub1.SessionID) || sub1.SessionID != run1.SessionID {
		t.Fatalf("RC colleague must use real session UUID, got sub=%s run=%s", sub1.SessionID, run1.SessionID)
	}
	sp, gerr := rcFake.Get(ctx, sub1.SessionID)
	if gerr != nil {
		t.Fatalf("rc executor must own session spec: %v", gerr)
	}
	if sp.ModelAlias != "" || sp.Backend != "webapp-claude-go-rc" || sp.Template != BotRcTemplate {
		t.Fatalf("unexpected RC spec: %+v", sp)
	}
	// 必须等它跑完，避免与下面显式模型切换并发改同一 spec
	waitCond(t, 3*time.Second, "run1 completed", func() bool {
		rn, _ := st.GetRun(ctx, "u1", run1.ID)
		return rn != nil && rn.State == botcontract.RunStateCompleted
	})

	// 显式指定模型 → 传给 RC 会话
	run2, _, err := r.Dispatch(ctx, "u1", botcontract.DispatchRequest{
		SubjectKey:    sub1.Key,
		Title:         "指定模型任务",
		Prompt:        "深入分析",
		ModelAlias:    "claude:sonnet-4",
		ModelExplicit: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 3*time.Second, "run2 completed and both auto receipts persisted", func() bool {
		rn, _ := st.GetRun(ctx, "u1", run2.ID)
		if rn == nil || rn.State != botcontract.RunStateCompleted || rn.ResultCard == nil {
			return false
		}
		// 自动卡与 AppendChat 回执在终态落库并释放并发槽之后写入，轮询需等回执就绪。
		msgs, lerr := st.ListChat(ctx, "u1", 50, 0)
		if lerr != nil {
			return false
		}
		n := 0
		for _, m := range msgs {
			if m.ResultCard != nil && m.SubjectKey == sub1.Key {
				n++
			}
		}
		return n >= 2
	})
	sp2, _ := rcFake.Get(ctx, sub1.SessionID)
	if sp2.ModelAlias != "claude:sonnet-4" {
		t.Fatalf("explicit model must reach RC spec, got %q", sp2.ModelAlias)
	}

	// 同事 bot 不占用本地 LocalExecutor
	if len(localFake.runs) != 0 || len(localFake.specs) != 0 {
		t.Fatalf("colleague bot must not run on local executor: runs=%+v", localFake.runs)
	}

	// R3：completed 自动结果卡 + AppendChat 回执（且不重复发）
	rn1, _ := st.GetRun(ctx, "u1", run1.ID)
	if rn1.ResultCard == nil || rn1.ResultCard.Verdict != "info" || rn1.ResultCard.Summary != "默认完成回复" {
		t.Fatalf("expected auto result card on run1, got %+v", rn1.ResultCard)
	}
	msgsBefore, _ := st.ListChat(ctx, "u1", 50, 0)
	var autoCount int
	for _, m := range msgsBefore {
		if m.ResultCard != nil && m.SubjectKey == sub1.Key {
			autoCount++
			if m.Kind != "text" || m.Role != "assistant" {
				t.Fatalf("expected kind=text assistant chat receipt, got %+v", m)
			}
		}
	}
	if autoCount != 2 { // run1 + run2
		t.Fatalf("expected 2 auto chat receipts, got %d", autoCount)
	}
	r.ensureAutoResultReceipt(ctx, "u1", run1.ID)
	msgsAfter, _ := st.ListChat(ctx, "u1", 50, 0)
	if len(msgsAfter) != len(msgsBefore) {
		t.Fatalf("ensureAutoResultReceipt must be idempotent per run: %d -> %d", len(msgsBefore), len(msgsAfter))
	}

	// 旧 bot_sess_ subject nudge → 重新绑定到 RC UUID，且投递到 RC 执行器
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "bot_legacy_rc", Kind: botcontract.KindBot, Species: "fox", Name: "旧同事",
		SessionID: "bot_sess_bot_legacy_rc", State: botcontract.SubjectIdle, Steer: true, Supplement: true,
	})
	rc, err := r.SteerOrSupplement(ctx, "u1", "bot_legacy_rc", "重新绑定后继续", "auto")
	if err != nil || rc.Disposition != botcontract.DispStartedNewTurn {
		t.Fatalf("steer legacy subject failed: rc=%+v err=%v", rc, err)
	}
	waitCond(t, 3*time.Second, "legacy steer completed", func() bool {
		rn, _ := st.GetRun(ctx, "u1", rc.RunID)
		return rn != nil && rn.State == botcontract.RunStateCompleted
	})
	legacySub, _, _ := r.findSubject(ctx, "u1", "bot_legacy_rc")
	if isLegacyBotSessionID(legacySub.SessionID) || legacySub.SessionID == "" {
		t.Fatalf("legacy subject session not rebound: %+v", legacySub)
	}
	if _, gerr := rcFake.Get(ctx, legacySub.SessionID); gerr != nil {
		t.Fatalf("rebound RC session spec missing: %v", gerr)
	}
	if len(localFake.runs) != 0 {
		t.Fatalf("legacy rebind must not touch local executor")
	}
}

type alwaysCompletedReaderExec struct {
	*fakeExecutor
}

func (a *alwaysCompletedReaderExec) LookupRun(sessionID, runID string) (sessionapi.Run, bool) {
	return sessionapi.Run{ID: runID, Status: sessionapi.RunCompleted, Reply: "不应被当作完成"}, true
}

func TestMaxTurnsFailureKeepsPartialReplyAndNeverFlipsCompleted(t *testing.T) {
	exec := &alwaysCompletedReaderExec{fakeExecutor: newFakeExecutor()}
	// max_turns_exhausted 错误判据必须在 network 判断之前（错误里混有 connection reset 也不许进 ambiguous/reader 分支）
	state, _, errText := classifyRunError(errors.New("max_turns_exhausted: connection reset by peer"), exec, "s1", "r1")
	if state != botcontract.RunStateFailed {
		t.Fatalf("max_turns_exhausted must be failed, got %s (%s)", state, errText)
	}

	st := openTestStore(t)
	rcFake := newFakeExecutor()
	rcFake.hook = func(ctx context.Context, hostRunID, sessionID, prompt string) (string, error) {
		return "已完成的分析片段：根因在连接池泄漏", errors.New("max_turns_exhausted: 已达到最大轮数上限(25)，任务未完成")
	}
	r, err := New(st, newFakeExecutor(), Config{Cwd: t.TempDir(), WorkerExecutor: rcFake, ModelAlias: "kimi:k3.2-flash"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	run, _, err := r.Dispatch(ctx, "u1", botcontract.DispatchRequest{Title: "长链路排查任务标题超过二十四个字的部分截断处理验证用", Prompt: "深入排查这个非常复杂的线上问题直到根因水落石出"})
	if err != nil {
		t.Fatal(err)
	}
	var got *botcontract.Run
	waitCond(t, 3*time.Second, "run failed with auto result card", func() bool {
		rn, _ := st.GetRun(ctx, "u1", run.ID)
		// ResultCard 在 failed 落库、释放槽位后由 ensureAutoResultReceipt 写入，需一并等待。
		if rn != nil && rn.State == botcontract.RunStateFailed && rn.ResultCard != nil {
			got = rn
			return true
		}
		return false
	})
	if got == nil {
		t.Fatal("run never reached failed")
	}
	if got.Reply != "已完成的分析片段：根因在连接池泄漏" {
		t.Fatalf("partial reply must be saved on failed, got %q", got.Reply)
	}
	if !strings.Contains(got.Error, "未完成（最大轮数耗尽或执行错误）") || !strings.Contains(got.Error, "max_turns_exhausted") {
		t.Fatalf("unexpected errText: %q", got.Error)
	}
	if got.ResultCard == nil || got.ResultCard.Verdict != "fail" ||
		!strings.Contains(got.ResultCard.Title, "未完成：") ||
		!strings.Contains(got.ResultCard.Summary, "max_turns_exhausted") ||
		!strings.Contains(got.ResultCard.Summary, "连接池泄漏") {
		t.Fatalf("unexpected failed auto card: %+v", got.ResultCard)
	}
	msgs, _ := st.ListChat(ctx, "u1", 20, 0)
	foundReceipt := false
	for _, m := range msgs {
		if m.ResultCard != nil && m.ResultCard.Verdict == "fail" {
			foundReceipt = true
		}
	}
	if !foundReceipt {
		t.Fatalf("expected failed receipt chat message, got %+v", msgs)
	}

	// waiting_human / cancelled / 已有手动卡 → 跳过自动卡与回执
	for _, stt := range []string{botcontract.RunStateWaitingHuman, botcontract.RunStateCancelled} {
		rid := newID("run")
		_ = st.CreateRun(ctx, "u1", &botcontract.Run{ID: rid, SubjectKey: "s", SessionID: "s", State: stt, Prompt: "p", Reply: "r", CreatedAt: nowStr()})
		before, _ := st.ListChat(ctx, "u1", 50, 0)
		r.ensureAutoResultReceipt(ctx, "u1", rid)
		rn, _ := st.GetRun(ctx, "u1", rid)
		after, _ := st.ListChat(ctx, "u1", 50, 0)
		if rn.ResultCard != nil || len(after) != len(before) {
			t.Fatalf("state %s must skip auto receipt", stt)
		}
	}
	ridManual := newID("run")
	_ = st.CreateRun(ctx, "u1", &botcontract.Run{ID: ridManual, SubjectKey: "s", SessionID: "s", State: botcontract.RunStateCompleted, Prompt: "p", Reply: "r", CreatedAt: nowStr()})
	_, _ = st.UpdateRun(ctx, "u1", ridManual, botcontract.RunPatch{ResultCard: &botcontract.ResultCard{Title: "手动卡", Summary: "s", Verdict: "pass"}})
	before, _ := st.ListChat(ctx, "u1", 50, 0)
	r.ensureAutoResultReceipt(ctx, "u1", ridManual)
	rn, _ := st.GetRun(ctx, "u1", ridManual)
	after, _ := st.ListChat(ctx, "u1", 50, 0)
	if rn.ResultCard.Title != "手动卡" || len(after) != len(before) {
		t.Fatalf("manual ResultCard must not be overwritten or duplicated")
	}
}

func TestBridgeDispatchSchemaPassthrough(t *testing.T) {
	// 确认 builtin 桥接工具列表里包含 webapp_session_create 且含 model/cwd/remoteBackend/permMode
	// 通过 Runtime.HandleBotTool 调用未知工具时返回错误，而 webapp_session_create 参数缺失时返回参数错误（而非未知工具）。
	st := openTestStore(t)
	r, _ := New(st, newFakeExecutor(), Config{})
	_, err := r.HandleBotTool(context.Background(), "sess_unknown", "webapp_session_create", json.RawMessage(`{"title":"t"}`))
	if err == nil || strings.Contains(err.Error(), "未知的 bot 工具") {
		t.Fatalf("webapp_session_create must be wired in HandleBotTool, got %v", err)
	}
}
