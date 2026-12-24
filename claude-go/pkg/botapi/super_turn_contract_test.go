package botapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botmetrics"
	"github.com/anthropic/claude-go/pkg/botstore"
)

// contractBotRuntime 嵌入 fakeRuntime 并通过函数字段覆写 RunSuperBotTurn，同时可选实现角色/同事工具接口。
type contractBotRuntime struct {
	*fakeRuntime

	runTurnFn func(ctx context.Context, userID, userText string, contextKeys []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error)

	askColleagueFn func(ctx context.Context, userID string, args json.RawMessage) (map[string]any, error)
	reportsFn      func(ctx context.Context, userID string, args json.RawMessage) (map[string]any, error)
	listRolesFn    func(ctx context.Context, userID string) ([]botcontract.RoleDTO, error)
	previewRolesFn func(ctx context.Context, userID string) (*botcontract.RoleMigrationPreview, error)
	migrateRolesFn func(ctx context.Context, userID string, req botcontract.RoleMigrateRequest) (*botcontract.RoleMigrateResponse, error)
}

func (r *contractBotRuntime) RunSuperBotTurn(ctx context.Context, userID, userText string, contextKeys []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
	r.mu.Lock()
	r.turnCalls++
	r.mu.Unlock()
	if r.runTurnFn != nil {
		return r.runTurnFn(ctx, userID, userText, contextKeys)
	}
	return r.fakeRuntime.RunSuperBotTurn(ctx, userID, userText, contextKeys)
}

func (r *contractBotRuntime) AskColleagueTool(ctx context.Context, userID string, args json.RawMessage) (map[string]any, error) {
	return r.askColleagueFn(ctx, userID, args)
}
func (r *contractBotRuntime) GetColleagueReports(ctx context.Context, userID string, args json.RawMessage) (map[string]any, error) {
	return r.reportsFn(ctx, userID, args)
}
func (r *contractBotRuntime) ListRoles(ctx context.Context, userID string) ([]botcontract.RoleDTO, error) {
	return r.listRolesFn(ctx, userID)
}
func (r *contractBotRuntime) PreviewRoleMigration(ctx context.Context, userID string) (*botcontract.RoleMigrationPreview, error) {
	return r.previewRolesFn(ctx, userID)
}
func (r *contractBotRuntime) MigrateRoles(ctx context.Context, userID string, req botcontract.RoleMigrateRequest) (*botcontract.RoleMigrateResponse, error) {
	return r.migrateRolesFn(ctx, userID, req)
}

type contractTestEnv struct {
	srv   *Server
	st    *botstore.Store
	rt    *fakeRuntime
	crt   *contractBotRuntime
	dbDir string
}

func newContractTestEnv(t *testing.T, crt *contractBotRuntime) *contractTestEnv {
	t.Helper()
	dir := t.TempDir()
	return newContractTestEnvAt(t, dir, crt)
}

func newContractTestEnvAt(t *testing.T, dir string, crt *contractBotRuntime) *contractTestEnv {
	t.Helper()
	st, err := botstore.Open(filepath.Join(dir, "bot.db"))
	if err != nil {
		t.Fatalf("botstore.Open: %v", err)
	}
	base := &fakeRuntime{}
	crt.fakeRuntime = base
	srv, err := New(Deps{
		Store:     st,
		Runtime:   crt,
		Projector: &fakeProjector{},
		Metrics:   botmetrics.New(nil),
		Secret:    testSecret,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("botapi.New: %v", err)
	}
	t.Cleanup(func() {
		_ = srv.Close()
		_ = st.Close()
	})
	return &contractTestEnv{srv: srv, st: st, rt: base, crt: crt, dbDir: dir}
}

func pollTurn(t *testing.T, srv *Server, turnID string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rec := doSigned(t, srv, http.MethodGet, "/api/bot/chat/turns/"+turnID, "u_bff_poller", nil)
		if rec.Code == http.StatusOK {
			body := decodeResp[map[string]any](t, rec)
			state, _ := body["state"].(string)
			if state == "completed" || state == "failed" {
				return body
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("turn %s did not reach terminal state within %s", turnID, timeout)
	return nil
}

func TestAsyncChatTurnLifecycleAndCrossUserQuery(t *testing.T) {
	fullReply := "完整最终结论：" + strings.Repeat("详细数据与分析过程，", 80)
	crt := &contractBotRuntime{
		runTurnFn: func(ctx context.Context, userID, userText string, contextKeys []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
			// 模拟模型耗时，确保 202 先返回、且客户端取消/断开不影响后台回合。
			time.Sleep(80 * time.Millisecond)
			return fullReply, nil, nil, nil
		},
	}
	env := newContractTestEnv(t, crt)
	uid := "u_async_main"

	rec := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", uid, botcontract.ChatRequest{Text: "做一次长分析并给出完整结论", Async: true})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("async chat want 202, got %d body=%s", rec.Code, rec.Body.String())
	}
	acc := decodeResp[map[string]any](t, rec)
	if acc["ok"] != true || acc["accepted"] != true {
		t.Fatalf("async 202 must have ok:true accepted:true: %+v", acc)
	}
	turnID, _ := acc["turnId"].(string)
	if turnID == "" {
		t.Fatalf("turnId must be non-empty: %+v", acc)
	}
	if _, ok := acc["runId"]; !ok {
		t.Fatalf("runId key must be present (string, may be empty): %+v", acc)
	}
	userSeqF, ok := acc["userSeq"].(float64)
	if !ok || userSeqF <= 0 {
		t.Fatalf("userSeq must be positive integer: %+v", acc)
	}
	userSeq := int64(userSeqF)

	// 202 返回时 user 消息已经落库且 seq == userSeq。
	um, err := env.st.GetChat(context.Background(), uid, findChatIDBySeq(t, env, uid, userSeq))
	if err != nil || um.Role != "user" || um.Text != "做一次长分析并给出完整结论" {
		t.Fatalf("user message must be persisted at userSeq before 202: m=%+v err=%v", um, err)
	}

	// 用另一个 HMAC X-Bot-User 轮询（契约要求不按查询用户过滤 turnId）。
	final := pollTurn(t, env.srv, turnID, 5*time.Second)
	if final["ok"] != true || final["state"] != "completed" || final["partial"] != false {
		t.Fatalf("turn final wrong: %+v", final)
	}
	if final["reply"] != fullReply {
		t.Fatalf("turn reply must be full untruncated text (want %d runes, got %v)", len([]rune(fullReply)), final["reply"])
	}
	if final["error"] != "" || final["partialText"] != "" {
		t.Fatalf("completed turn must have empty error/partialText: %+v", final)
	}
	if final["finishedAt"].(float64) <= 0 || final["startedAt"].(float64) <= 0 {
		t.Fatalf("startedAt/finishedAt must be Unix seconds > 0: %+v", final)
	}
	maxSeq := int64(final["maxSeq"].(float64))
	if maxSeq <= userSeq || int64(final["userSeq"].(float64)) != userSeq {
		t.Fatalf("maxSeq must be > userSeq, got userSeq=%d maxSeq=%d", userSeq, maxSeq)
	}
	if final["turnId"] != turnID {
		t.Fatalf("turnId echo mismatch: %+v", final)
	}

	// GET /api/bot/messages?after= 与 ?since= 增量拉取。
	for _, q := range []string{"after", "since"} {
		mrec := doSigned(t, env.srv, http.MethodGet, "/api/bot/messages?"+q+"="+strconv.FormatInt(userSeq, 10), uid, nil)
		if mrec.Code != http.StatusOK {
			t.Fatalf("messages?%s status=%d", q, mrec.Code)
		}
		mbody := decodeResp[map[string]any](t, mrec)
		rawMsgs, ok := mbody["messages"].([]any)
		if !ok || len(rawMsgs) == 0 {
			t.Fatalf("messages?%s expected non-empty array: %s", q, mrec.Body.String())
		}
		found := false
		prevSeq := userSeq
		for _, item := range rawMsgs {
			m := item.(map[string]any)
			seq := int64(m["seq"].(float64))
			if seq <= prevSeq {
				t.Fatalf("messages?%s must be ascending seq > after", q)
			}
			prevSeq = seq
			if m["role"] == "assistant" && m["text"] == fullReply && seq <= maxSeq {
				found = true
			}
		}
		if !found {
			t.Fatalf("messages?%s should contain assistant reply between userSeq and maxSeq", q)
		}
	}

	// 不存在的 turnId -> 404 not_found。
	nf := doSigned(t, env.srv, http.MethodGet, "/api/bot/chat/turns/turn_nonexistent_xyz", uid, nil)
	if nf.Code != http.StatusNotFound || decodeResp[map[string]any](t, nf)["error"] != "not_found" {
		t.Fatalf("missing turn should be 404 not_found, got %d %s", nf.Code, nf.Body.String())
	}
}

func findChatIDBySeq(t *testing.T, env *contractTestEnv, uid string, seq int64) string {
	t.Helper()
	db, err := env.srv.sideDBConn(context.Background())
	if err != nil {
		t.Fatalf("sideDBConn: %v", err)
	}
	var id string
	if err := db.QueryRow(`SELECT id FROM chat_messages WHERE user_id = ? AND seq = ?`, uid, seq).Scan(&id); err != nil {
		t.Fatalf("query chat id by seq: %v", err)
	}
	return id
}

func TestAsyncChatFailurePartialAndSyntheticWrapper(t *testing.T) {
	cases := []struct {
		name            string
		reply           string
		err             error
		wantPartial     bool
		wantPartialText string
	}{
		{
			name:            "partial text with timeout -> partial=true and exact warning prefix",
			reply:           `{"kind":"ready","summary":"半截","markdown":"已分析完支付链路 A 段"}`,
			err:             context.DeadlineExceeded,
			wantPartial:     true,
			wantPartialText: "已分析完支付链路 A 段",
		},
		{
			name:            "empty reply error -> partial=false and explicit ⚠️ bubble",
			reply:           "",
			err:             errors.New("model upstream 503"),
			wantPartial:     false,
			wantPartialText: "",
		},
		{
			name:            "synthetic wrapper means real reply empty -> partial=false",
			reply:           "已执行部分操作，模型整理回复未完成：llm timeout",
			err:             errors.New("llm timeout"),
			wantPartial:     false,
			wantPartialText: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			crt := &contractBotRuntime{
				runTurnFn: func(ctx context.Context, userID, userText string, contextKeys []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
					return tc.reply, []botcontract.BotItem{{ID: "item_partial_1", Kind: "decision", Title: "部分卡片"}}, []botcontract.ChatReceipt{{Action: "dispatch", Disposition: botcontract.DispStartedNewTurn, Message: "已启动子任务"}}, tc.err
				},
			}
			env := newContractTestEnv(t, crt)
			uid := "u_async_fail"
			rec := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", uid, botcontract.ChatRequest{Text: "执行异步任务", Async: true})
			if rec.Code != http.StatusAccepted {
				t.Fatalf("want 202, got %d", rec.Code)
			}
			acc := decodeResp[map[string]any](t, rec)
			turnID := acc["turnId"].(string)
			userSeq := int64(acc["userSeq"].(float64))

			final := pollTurn(t, env.srv, turnID, 5*time.Second)
			if final["state"] != "failed" || final["partial"] != tc.wantPartial || final["error"] == "" || final["error"] == nil {
				t.Fatalf("async failure state mismatch: %+v", final)
			}
			if final["partialText"] != tc.wantPartialText {
				t.Fatalf("partialText want %q, got %q", tc.wantPartialText, final["partialText"])
			}
			maxSeq := int64(final["maxSeq"].(float64))
			if maxSeq <= userSeq {
				t.Fatalf("maxSeq must cover the appended warning bubble: userSeq=%d maxSeq=%d", userSeq, maxSeq)
			}
			msgs, err := env.st.ListChat(context.Background(), uid, 50, 0)
			if err != nil {
				t.Fatal(err)
			}
			var warn *botcontract.ChatMessage
			for i := range msgs {
				if msgs[i].Role == "assistant" && strings.HasPrefix(msgs[i].Text, "⚠️") {
					warn = &msgs[i]
				}
			}
			if warn == nil || warn.Seq > maxSeq {
				t.Fatalf("⚠️ bubble must exist with seq <= maxSeq: warn=%+v maxSeq=%d", warn, maxSeq)
			}
			if tc.wantPartial {
				wantText := partialWarningPrefix + tc.wantPartialText
				if warn.Text != wantText {
					t.Fatalf("warning bubble text mismatch:\n got %q\nwant %q", warn.Text, wantText)
				}
			}
			if warn.ResultCard == nil && len(warn.Receipts) != 1 {
				t.Fatalf("async failure bubble should retain receipts: %+v", warn)
			}
		})
	}
}

func TestSyncSuperBotFailure502AndTimeout504(t *testing.T) {
	t.Run("non-timeout error with partial and receipts -> 502 ok:false plus ⚠️ bubble", func(t *testing.T) {
		crt := &contractBotRuntime{
			runTurnFn: func(ctx context.Context, userID, userText string, contextKeys []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
				return "已确认的局部事实X", []botcontract.BotItem{{ID: "it_p", Kind: "decision", Title: "半成品"}}, []botcontract.ChatReceipt{{Action: "dispatch", Disposition: botcontract.DispStartedNewTurn}}, errors.New("upstream model 500")
			},
		}
		env := newContractTestEnv(t, crt)
		uid := "u_sync_502"
		rec := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", uid, botcontract.ChatRequest{Text: "同步执行一下", Async: false})
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("want 502, got %d body=%s", rec.Code, rec.Body.String())
		}
		body := decodeResp[map[string]any](t, rec)
		if body["ok"] != false || body["partialText"] != "已确认的局部事实X" || body["error"] != "upstream model 500" {
			t.Fatalf("502 body wrong: %+v", body)
		}
		rcList, ok := body["receipts"].([]any)
		if !ok || len(rcList) != 1 {
			t.Fatalf("502 body must carry receipts array: %+v", body)
		}
		msgs, _ := env.st.ListChat(context.Background(), uid, 20, 0)
		foundWarn := false
		for _, m := range msgs {
			if m.Role == "assistant" && strings.HasPrefix(m.Text, "⚠️") && strings.Contains(m.Text, "已确认的局部事实X") {
				foundWarn = true
			}
		}
		if !foundWarn {
			t.Fatalf("502 must persist ⚠️ bubble with partial output")
		}
	})

	t.Run("BOT_SUPER_TURN_TIMEOUT exceeded -> 504 with partialText", func(t *testing.T) {
		t.Setenv("BOT_SUPER_TURN_TIMEOUT", "80ms")
		crt := &contractBotRuntime{
			runTurnFn: func(ctx context.Context, userID, userText string, contextKeys []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
				<-ctx.Done()
				return "超时前已经输出的半截结论", nil, nil, ctx.Err()
			},
		}
		env := newContractTestEnv(t, crt)
		uid := "u_sync_504"
		rec := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", uid, botcontract.ChatRequest{Text: "超时测试"})
		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("want 504, got %d body=%s", rec.Code, rec.Body.String())
		}
		body := decodeResp[map[string]any](t, rec)
		if body["ok"] != false || body["partialText"] != "超时前已经输出的半截结论" {
			t.Fatalf("504 body wrong: %+v", body)
		}
	})
}

func TestAsyncBusyPerUserOnlyNeverGlobalSlotReject(t *testing.T) {
	var blockA sync.Once
	releaseA := make(chan struct{})
	startedA := make(chan struct{}, 4)
	crt := &contractBotRuntime{
		runTurnFn: func(ctx context.Context, userID, userText string, contextKeys []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
			if userID == "u_busy_A" && strings.Contains(userText, "阻塞") {
				startedA <- struct{}{}
				select {
				case <-releaseA:
				case <-time.After(5 * time.Second):
				}
				return "A 完成", nil, nil, nil
			}
			return "快速完成:" + userID, nil, nil, nil
		},
	}
	env := newContractTestEnv(t, crt)
	blockA.Do(func() {})

	recA1 := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", "u_busy_A", botcontract.ChatRequest{Text: "阻塞任务", Async: true})
	if recA1.Code != http.StatusAccepted {
		t.Fatalf("first A async want 202, got %d", recA1.Code)
	}
	accA1 := decodeResp[map[string]any](t, recA1)
	turnA1 := accA1["turnId"].(string)
	<-startedA

	// 同一用户第二个并发 async -> 409 busy。
	recA2 := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", "u_busy_A", botcontract.ChatRequest{Text: "并发第二个", Async: true})
	if recA2.Code != http.StatusConflict {
		t.Fatalf("same-user concurrent async must be 409 busy, got %d body=%s", recA2.Code, recA2.Body.String())
	}
	b2 := decodeResp[map[string]any](t, recA2)
	if b2["ok"] != false || b2["error"] != "busy" {
		t.Fatalf("busy body want {ok:false,error:'busy'}, got %+v", b2)
	}

	// turn A1 在运行中时可查到 state=running，且未完成 finishedAt=0。
	lookupA1 := doSigned(t, env.srv, http.MethodGet, "/api/bot/chat/turns/"+turnA1, "u_busy_A", nil)
	la := decodeResp[map[string]any](t, lookupA1)
	if la["state"] != "running" || la["finishedAt"].(float64) != 0 {
		t.Fatalf("in-flight turn must be running with finishedAt=0: %+v", la)
	}

	// 不同用户 B 不被 A 占住（也不得因全局并发槽拒绝 async）。
	for i := 0; i < 5; i++ {
		recB := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", "u_other_B", botcontract.ChatRequest{Text: "B 的任务 " + strconv.Itoa(i), Async: true})
		if recB.Code != http.StatusAccepted {
			t.Fatalf("other user B async must be 202 (not rejected by busy or global slots), got %d", recB.Code)
		}
		bID := decodeResp[map[string]any](t, recB)["turnId"].(string)
		pollTurn(t, env.srv, bID, 5*time.Second)
	}

	// 释放 A 后下一轮 A 可再次 202。
	close(releaseA)
	finA := pollTurn(t, env.srv, turnA1, 5*time.Second)
	if finA["state"] != "completed" || finA["reply"] != "A 完成" {
		t.Fatalf("turn A1 final wrong: %+v", finA)
	}
	recA3 := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", "u_busy_A", botcontract.ChatRequest{Text: "下一轮 A", Async: true})
	if recA3.Code != http.StatusAccepted {
		t.Fatalf("after busy release next A async should be 202, got %d", recA3.Code)
	}
	pollTurn(t, env.srv, decodeResp[map[string]any](t, recA3)["turnId"].(string), 5*time.Second)
}

func TestFastPathRemainsSync200WithAsyncTrue(t *testing.T) {
	crt := &contractBotRuntime{
		runTurnFn: func(ctx context.Context, userID, userText string, contextKeys []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
			t.Fatal("RunSuperBotTurn must NOT be called on fast-path")
			return "", nil, nil, nil
		},
	}
	env := newContractTestEnv(t, crt)
	rec := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", "u_fp_async", botcontract.ChatRequest{Text: "批准", Async: true})
	if rec.Code != http.StatusOK {
		t.Fatalf("fast-path with async:true must stay sync 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	res := decodeResp[botcontract.ChatResponse](t, rec)
	if !res.OK || res.FastPath == "" {
		t.Fatalf("expected sync fast-path ChatResponse, got %+v", res)
	}
	if _, hasTurnID := decodeResp[map[string]any](t, rec)["turnId"]; hasTurnID {
		t.Fatal("fast-path sync 200 must not carry async turnId")
	}
}

func TestChatTurnsRestartRecoveryAnd24hTTL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "bot.db")
	crt := &contractBotRuntime{
		runTurnFn: func(ctx context.Context, userID, userText string, contextKeys []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
			return "重启前已完成结论", nil, nil, nil
		},
	}
	st1, err := botstore.Open(dbPath)
	if err != nil {
		t.Fatalf("botstore.Open 1: %v", err)
	}
	crt.fakeRuntime = &fakeRuntime{}
	srv1, err := New(Deps{Store: st1, Runtime: crt, Projector: &fakeProjector{}, Metrics: botmetrics.New(nil), Secret: testSecret})
	if err != nil {
		t.Fatalf("New srv1: %v", err)
	}

	uid := "u_restart"
	rec := doSigned(t, srv1, http.MethodPost, "/api/bot/chat", uid, botcontract.ChatRequest{Text: "先跑完一单", Async: true})
	turnID := decodeResp[map[string]any](t, rec)["turnId"].(string)
	final1 := pollTurn(t, srv1, turnID, 5*time.Second)
	if final1["state"] != "completed" {
		t.Fatalf("initial async turn should complete: %+v", final1)
	}

	// 写入 running / queued 遗留记录（模拟重启中断），并手动改 updated_at 模拟 25h 前的过期记录。
	nowSec := time.Now().Unix()
	srv1.saveChatTurn(chatTurnRecord{TurnID: "turn_stale_running", UserID: uid, State: "running", StartedAt: nowSec - 100, UpdatedAt: nowSec - 50})
	srv1.saveChatTurn(chatTurnRecord{TurnID: "turn_stale_queued", UserID: uid, State: "queued", StartedAt: nowSec - 200, UpdatedAt: nowSec - 150})
	srv1.saveChatTurn(chatTurnRecord{TurnID: "turn_expired_25h", UserID: uid, State: "completed", StartedAt: nowSec - 90000, UpdatedAt: nowSec - 90000})
	// saveChatTurn 的懒清理可能在写入时已删掉过期记录；再确保 DB 里有一条 updated_at 很旧的记录供启动清理测试。
	db1, _ := srv1.sideDBConn(context.Background())
	_, _ = db1.Exec(`INSERT OR REPLACE INTO bot_chat_turns (turn_id, user_id, state, updated_at, started_at) VALUES ('turn_expired_db_only', ?, 'completed', ?, ?)`, uid, nowSec-90000, nowSec-90000)

	_ = srv1.Close()
	_ = st1.Close()

	// 新进程视角：同一 bot.db 路径新建 store + Server。
	st2, err := botstore.Open(dbPath)
	if err != nil {
		t.Fatalf("botstore.Open 2: %v", err)
	}
	defer st2.Close()
	srv2, err := New(Deps{Store: st2, Runtime: crt, Projector: &fakeProjector{}, Metrics: botmetrics.New(nil), Secret: testSecret})
	if err != nil {
		t.Fatalf("New srv2: %v", err)
	}
	defer srv2.Close()

	gotDone := decodeResp[map[string]any](t, doSigned(t, srv2, http.MethodGet, "/api/bot/chat/turns/"+turnID, "different_reader_user", nil))
	if gotDone["state"] != "completed" || gotDone["reply"] != "重启前已完成结论" {
		t.Fatalf("completed turn must survive restart intact: %+v", gotDone)
	}
	for _, tid := range []string{"turn_stale_running", "turn_stale_queued"} {
		gotStale := decodeResp[map[string]any](t, doSigned(t, srv2, http.MethodGet, "/api/bot/chat/turns/"+tid, uid, nil))
		if gotStale["state"] != "failed" || gotStale["error"] != "server_restart" || gotStale["finishedAt"].(float64) <= 0 {
			t.Fatalf("%s after restart must be failed/server_restart with finishedAt>0: %+v", tid, gotStale)
		}
	}
	for _, tid := range []string{"turn_expired_db_only"} {
		recExpired := doSigned(t, srv2, http.MethodGet, "/api/bot/chat/turns/"+tid, uid, nil)
		if recExpired.Code != http.StatusNotFound {
			t.Fatalf("turn older than 24h must be cleaned up (404), got %d for %s", recExpired.Code, tid)
		}
	}
}

func TestRunReportEndpointCleanMarkdownAnd404(t *testing.T) {
	crt := &contractBotRuntime{}
	env := newContractTestEnv(t, crt)
	uid := "u_report_owner"
	ctx := context.Background()

	// 双层包装：Run.Reply 与 ResultCard.ReportMarkdown 都是契约 JSON，接口须稳定吐出纯 Markdown。
	innerMD := "# 运行质量报告\n\n全部检查项通过，附详细证据。"
	wrappedMDInCard := `{"kind":"ready","summary":"卡内摘要","markdown":"` + strings.ReplaceAll(innerMD, "\n", `\n`) + `"}`
	run := &botcontract.Run{
		ID:         "run_rep_endpoint_1",
		SubjectKey: "subj_main_report",
		SessionID:  "sess_report_1",
		State:      botcontract.RunStateCompleted,
		Reply:      `{"kind":"ready","summary":"回复摘要","markdown":"旧正文"}`,
		ResultCard: &botcontract.ResultCard{
			Title:          "AI 运行质量官 · 2026-12-25",
			Summary:        "报告卡摘要",
			Verdict:        "ready",
			ReportMarkdown: wrappedMDInCard,
		},
		InputTokens:  321,
		OutputTokens: 654,
		CreatedAt:    "2026-12-25T01:00:00Z",
		StartedAt:    "2026-12-25T01:00:05Z",
		FinishedAt:   "2026-12-25T01:03:00Z",
	}
	if err := env.st.CreateRun(ctx, uid, run); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// 跨 HMAC 用户查询 runId。
	rec := doSigned(t, env.srv, http.MethodGet, "/api/bot/runs/run_rep_endpoint_1/report", "u_bff_other", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("run report want 200, got %d %s", rec.Code, rec.Body.String())
	}
	body := decodeResp[map[string]any](t, rec)
	for _, k := range []string{"ok", "runId", "subjectKey", "sessionId", "verdict", "summary", "markdown", "artifacts", "inputTokens", "outputTokens", "startedAt", "finishedAt"} {
		if _, ok := body[k]; !ok {
			t.Fatalf("run report missing contract key %s: %s", k, rec.Body.String())
		}
	}
	if body["markdown"] != innerMD {
		t.Fatalf("markdown must be clean full markdown, got %q", body["markdown"])
	}
	// BFF 二次清洗幂等。
	reClean := botcontract.ParseReportMarkdown(body["markdown"].(string))
	if reClean.IsJSON || reClean.Markdown != body["markdown"] {
		t.Fatalf("BFF re-clean must be idempotent: %+v vs %q", reClean, body["markdown"])
	}
	if body["verdict"] != "ready" || body["summary"] != "报告卡摘要" || body["inputTokens"].(float64) != 321 || body["outputTokens"].(float64) != 654 {
		t.Fatalf("report summary/verdict/tokens wrong: %+v", body)
	}
	if body["startedAt"].(float64) <= 0 || body["finishedAt"].(float64) <= 0 {
		t.Fatalf("startedAt/finishedAt must be Unix seconds: %+v", body)
	}
	if arr, ok := body["artifacts"].([]any); !ok || arr == nil {
		t.Fatalf("artifacts must be a non-null array: %+v", body["artifacts"])
	}
	if strings.Contains(rec.Body.String(), `"artifacts":null`) {
		t.Fatal("artifacts must never be null")
	}

	nf := doSigned(t, env.srv, http.MethodGet, "/api/bot/runs/run_does_not_exist_999/report", uid, nil)
	if nf.Code != http.StatusNotFound || nf.Body.String() == "" {
		t.Fatalf("missing run must be 404: %d", nf.Code)
	}
	var nfBody map[string]any
	_ = json.Unmarshal(nf.Body.Bytes(), &nfBody)
	if nfBody["ok"] != false || nfBody["error"] != "not_found" {
		t.Fatalf("404 body want {ok:false,error:not_found}, got %s", nf.Body.String())
	}
}

// roleOnlyRuntime 不实现角色三接口，用于测试降级行为。
func TestRolesEndpointsContractsAndFallbacks(t *testing.T) {
	t.Run("runtime implements role interfaces -> exact envelopes", func(t *testing.T) {
		var gotMigrateReq botcontract.RoleMigrateRequest
		applyMerge := true
		crt := &contractBotRuntime{
			listRolesFn: func(ctx context.Context, userID string) ([]botcontract.RoleDTO, error) {
				return []botcontract.RoleDTO{{SubjectKey: "subj_1", Name: "角色1", ExecutorType: "claude_native", LegacySessionIDs: []string{}, LegacySubjectKeys: []string{}}}, nil
			},
			previewRolesFn: func(ctx context.Context, userID string) (*botcontract.RoleMigrationPreview, error) {
				return &botcontract.RoleMigrationPreview{
					OK:        true,
					Items:     []botcontract.RoleMigrationItem{{SubjectKey: "subj_1", Action: "keep", TargetSubjectKey: "subj_1", Warnings: []string{}}},
					MergePlan: nil, // 服务端须补成 []
				}, nil
			},
			migrateRolesFn: func(ctx context.Context, userID string, req botcontract.RoleMigrateRequest) (*botcontract.RoleMigrateResponse, error) {
				gotMigrateReq = req
				if len(req.SubjectKeys) > 0 && req.SubjectKeys[0] == "fail_key" {
					return &botcontract.RoleMigrateResponse{OK: false, BackupPath: ""}, errors.New("角色迁移前备份失败")
				}
				return &botcontract.RoleMigrateResponse{
					OK:         true,
					Migrated:   []botcontract.RoleMigratedItem{{SubjectKey: "subj_1", SessionID: "s_new", PreviousSessionID: "s_old", ExecutorType: "claude_native", MergedSubjects: []string{}}},
					Errors:     []botcontract.RoleMigrateError{},
					BackupPath: "/tmp/fake/bot-pre-migrate.db",
				}, nil
			},
		}
		env := newContractTestEnv(t, crt)
		uid := "u_roles_http"

		rRoles := doSigned(t, env.srv, http.MethodGet, "/api/bot/roles", uid, nil)
		if rRoles.Code != http.StatusOK {
			t.Fatalf("GET roles status=%d", rRoles.Code)
		}
		rolesBody := decodeResp[map[string]any](t, rRoles)
		if rolesBody["ok"] != true || len(rolesBody["roles"].([]any)) != 1 {
			t.Fatalf("GET roles body: %s", rRoles.Body.String())
		}

		rPrev := doSigned(t, env.srv, http.MethodPost, "/api/bot/roles/migration-preview", uid, map[string]any{})
		prevBody := decodeResp[map[string]any](t, rPrev)
		if rPrev.Code != http.StatusOK || prevBody["ok"] != true {
			t.Fatalf("migration-preview wrong: %d %s", rPrev.Code, rPrev.Body.String())
		}
		if mp, ok := prevBody["mergePlan"].([]any); !ok || mp == nil {
			t.Fatalf("mergePlan must serialize as non-null array []: %s", rPrev.Body.String())
		}

		rMig := doSigned(t, env.srv, http.MethodPost, "/api/bot/roles/migrate", uid, botcontract.RoleMigrateRequest{Mode: "selected", SubjectKeys: []string{"subj_1"}, ApplyMerge: &applyMerge})
		migBody := decodeResp[map[string]any](t, rMig)
		if rMig.Code != http.StatusOK || migBody["ok"] != true || migBody["backupPath"] != "/tmp/fake/bot-pre-migrate.db" {
			t.Fatalf("roles/migrate wrong: %d %s", rMig.Code, rMig.Body.String())
		}
		if gotMigrateReq.Mode != "selected" || !gotMigrateReq.ShouldApplyMerge() || len(gotMigrateReq.SubjectKeys) != 1 {
			t.Fatalf("migrate request not passed through: %+v", gotMigrateReq)
		}

		// 备份失败 -> 非 200 且 ok:false。
		rMigFail := doSigned(t, env.srv, http.MethodPost, "/api/bot/roles/migrate", uid, botcontract.RoleMigrateRequest{SubjectKeys: []string{"fail_key"}, Mode: "selected"})
		if rMigFail.Code != http.StatusInternalServerError || decodeResp[map[string]any](t, rMigFail)["ok"] != false {
			t.Fatalf("failed migrate must return non-200 ok:false, got %d %s", rMigFail.Code, rMigFail.Body.String())
		}
	})

	t.Run("runtime without role interfaces -> graceful fallbacks", func(t *testing.T) {
		env := newTestEnv(t, nil)
		uid := "u_roles_fallback"
		rRoles := doSigned(t, env.srv, http.MethodGet, "/api/bot/roles", uid, nil)
		if rRoles.Code != http.StatusOK || decodeResp[map[string]any](t, rRoles)["ok"] != true {
			t.Fatalf("fallback GET roles should be 200 ok:true, got %d", rRoles.Code)
		}
		rPrev := doSigned(t, env.srv, http.MethodPost, "/api/bot/roles/migration-preview", uid, []byte(`{}`))
		if rPrev.Code != http.StatusOK {
			t.Fatalf("fallback migration-preview want 200, got %d", rPrev.Code)
		}
		rMig := doSigned(t, env.srv, http.MethodPost, "/api/bot/roles/migrate", uid, botcontract.RoleMigrateRequest{Mode: "recommended"})
		if rMig.Code == http.StatusOK {
			t.Fatalf("fallback roles/migrate must not pretend migration succeeded, got 200 %s", rMig.Body.String())
		}
	})
}

func TestMCPColleagueToolsListAndCall(t *testing.T) {
	crt := &contractBotRuntime{
		askColleagueFn: func(ctx context.Context, userID string, args json.RawMessage) (map[string]any, error) {
			var in map[string]any
			_ = json.Unmarshal(args, &in)
			if in["subjectKey"] != "subj_peer" || in["message"] != "请帮忙复查" || in["timeoutSec"].(float64) != 600 {
				return nil, errors.New("unexpected args")
			}
			if userID != "u_mcp_colleague" {
				return nil, errors.New("userID from HMAC not passed")
			}
			return map[string]any{"ok": true, "status": "completed", "reply": "完整回复", "sessionUrl": "/session/s1", "runId": "r1"}, nil
		},
		reportsFn: func(ctx context.Context, userID string, args json.RawMessage) (map[string]any, error) {
			return map[string]any{"ok": true, "subjectKey": "subj_peer", "reports": []map[string]any{{"runId": "r1", "markdown": "# 报告", "verdict": "ready"}}}, nil
		},
	}
	env := newContractTestEnv(t, crt)
	uid := "u_mcp_colleague"

	postMCP := func(body string) *httptestResponse {
		rec := doSigned(t, env.srv, http.MethodPost, "/api/bot/mcp", uid, []byte(body))
		return &httptestResponse{code: rec.Code, body: rec.Body.Bytes()}
	}

	askCall := postMCP(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bot_ask_colleague","arguments":{"subjectKey":"subj_peer","message":"请帮忙复查","timeoutSec":600}}}`)
	var askRes struct {
		Result mcpToolResult `json:"result"`
	}
	if err := json.Unmarshal(askCall.body, &askRes); err != nil {
		t.Fatalf("decode ask MCP: %v body=%s", err, string(askCall.body))
	}
	if askRes.Result.IsError || askRes.Result.StructuredContent == nil {
		t.Fatalf("bot_ask_colleague failed: %s", string(askCall.body))
	}
	scBytes, _ := json.Marshal(askRes.Result.StructuredContent)
	var sc map[string]any
	_ = json.Unmarshal(scBytes, &sc)
	if sc["reply"] != "完整回复" || sc["sessionUrl"] != "/session/s1" {
		t.Fatalf("structuredContent wrong: %+v", sc)
	}

	repCall := postMCP(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bot_get_colleague_reports","arguments":{"subjectKey":"subj_peer","limit":5}}}`)
	var repRes struct {
		Result mcpToolResult `json:"result"`
	}
	if err := json.Unmarshal(repCall.body, &repRes); err != nil || repRes.Result.IsError {
		t.Fatalf("bot_get_colleague_reports failed: %s err=%v", string(repCall.body), err)
	}

}

type httptestResponse struct {
	code int
	body []byte
}
