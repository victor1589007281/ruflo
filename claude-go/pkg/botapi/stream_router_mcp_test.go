package botapi

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	_ "modernc.org/sqlite"
)

func TestStreamSSEAfterLastEventIDAndResync(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	srv := tEnv.srv
	uid := "u_sse"

	// 先写入若干事件（通过 CreateItem / AppendChat 产生 event_log）
	for i := 0; i < 3; i++ {
		_, _, err := tEnv.st.CreateItem(context.Background(), uid, &botcontract.BotItem{Title: fmt.Sprintf("item-%d", i), Kind: "decision", State: botcontract.ItemStateNeedsYou})
		if err != nil {
			t.Fatal(err)
		}
	}
	latest0, _ := tEnv.st.LatestSeq(context.Background(), uid)
	if latest0 < 3 {
		t.Fatalf("expected event log seq >= 3, got %d", latest0)
	}

	// 用 httptest 真实 HTTP 服务测试 SSE（随机临时端口）
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Last-Event-ID 回放：在 afterSeq 之后追加一个其他 user 的事件（制造 seq 空洞），再加一个本 user 的事件
	_, _, _ = tEnv.st.CreateItem(context.Background(), "other_user", &botcontract.BotItem{Title: "other", Kind: "decision", State: botcontract.ItemStateNeedsYou})
	itTarget, _, _ := tEnv.st.CreateItem(context.Background(), uid, &botcontract.BotItem{Title: "target-event", Kind: "decision", State: botcontract.ItemStateNeedsYou})

	uri := "/api/bot/stream"
	signed := signRequest(t, srv, testSecret, "GET", uri, uid, nil, "", "")
	signed.Header.Set("Last-Event-ID", strconv.FormatInt(latest0, 10))
	req, err := http.NewRequestWithContext(mustCtxTimeout(t, 3*time.Second), "GET", ts.URL+uri, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = signed.Header.Clone()

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("SSE request: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE status/headers wrong: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	reader := bufio.NewReader(resp.Body)
	var gotEvents []botcontract.Event
	gotIDs := make([]string, 0)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(gotEvents) < 1 {
		var evID, evType, evData string
		for {
			line, rErr := reader.ReadString('\n')
			if rErr != nil {
				t.Fatalf("reading SSE: %v", rErr)
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			if strings.HasPrefix(line, "id: ") {
				evID = strings.TrimPrefix(line, "id: ")
			} else if strings.HasPrefix(line, "event: ") {
				evType = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				evData = strings.TrimPrefix(line, "data: ")
			}
		}
		if evType == "" {
			continue
		}
		gotIDs = append(gotIDs, evID)
		var ev botcontract.Event
		if err := json.Unmarshal([]byte(evData), &ev); err != nil {
			t.Fatalf("bad event data %q: %v", evData, err)
		}
		gotEvents = append(gotEvents, ev)
	}
	resp.Body.Close()

	if len(gotEvents) != 1 {
		t.Fatalf("expected only 1 event for user (other_user filtered), got %+v (ids=%v)", gotEvents, gotIDs)
	}
	gotEv := gotEvents[0]
	if gotEv.Seq <= latest0 || gotEv.EntityID != itTarget.ID {
		t.Fatalf("unexpected replayed event: %+v (after %d, want target %s)", gotEv, latest0, itTarget.ID)
	}
	if gotIDs[0] != strconv.FormatInt(gotEv.Seq, 10) {
		t.Fatalf("SSE id line should equal seq: id=%s seq=%d", gotIDs[0], gotEv.Seq)
	}

	// 2. bot.resync：在 event_log 里删掉前面的行让 MinSeq 变大，再用过老的 after=1 连接
	db, err := sql.Open("sqlite", tEnv.st.Path())
	if err != nil {
		t.Fatalf("open raw sqlite for test cleanup: %v", err)
	}
	defer db.Close()
	// 再多写几条确保删除后 minSeq >= 6
	for i := 0; i < 8; i++ {
		_, _ = tEnv.st.AppendChat(context.Background(), uid, &botcontract.ChatMessage{Role: "user", Kind: "text", Text: "padding"})
	}
	if _, err := db.Exec(`DELETE FROM event_log WHERE seq < 10`); err != nil {
		t.Fatalf("delete old event_log rows: %v", err)
	}
	minSeq, _ := tEnv.st.MinSeq(context.Background())
	if minSeq < 10 {
		t.Fatalf("expected minSeq>=10 after delete, got %d", minSeq)
	}

	resyncURI := "/api/bot/stream?after=1"
	signedRe := signRequest(t, srv, testSecret, "GET", resyncURI, uid, nil, "", "")
	rResync, err := http.NewRequestWithContext(mustCtxTimeout(t, 3*time.Second), "GET", ts.URL+resyncURI, nil)
	if err != nil {
		t.Fatal(err)
	}
	rResync.Header = signedRe.Header.Clone()
	rResp, err := ts.Client().Do(rResync)
	if err != nil {
		t.Fatalf("resync request: %v", err)
	}
	allBody, _ := io.ReadAll(rResp.Body) // 服务端发完 bot.resync 会主动关闭
	rResp.Body.Close()
	bodyStr := string(allBody)
	if !strings.Contains(bodyStr, "event: bot.resync") {
		t.Fatalf("expected bot.resync event, got: %q", bodyStr)
	}
	var resyncEv struct {
		Seq  int64  `json:"seq"`
		Type string `json:"type"`
	}
	for _, line := range strings.Split(bodyStr, "\n") {
		if strings.HasPrefix(line, "data: ") {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &resyncEv); err != nil {
				t.Fatalf("bad resync data: %v", err)
			}
		}
	}
	if resyncEv.Type != "bot.resync" || resyncEv.Seq <= 0 {
		t.Fatalf("bad resync payload: %+v", resyncEv)
	}
}

func TestRouterLayoutBootstrapSubjectsNudgeDispatchMetrics(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	srv := tEnv.srv
	uid := "u_routes"

	// bootstrap（先触发 projector 投影再返回快照）
	bRec := doSigned(t, srv, "GET", "/api/desk/bootstrap", uid, nil)
	if bRec.Code != http.StatusOK {
		t.Fatalf("bootstrap status=%d", bRec.Code)
	}
	bm := decodeResp[map[string]any](t, bRec)
	if bm["data"] == nil || bm["seq"] == nil {
		t.Fatalf("bootstrap shape wrong: %+v", bm)
	}
	tEnv.prj.mu.Lock()
	pcalls := tEnv.prj.calls
	tEnv.prj.mu.Unlock()
	if pcalls < 1 {
		t.Fatal("bootstrap should call Projector.Project first")
	}

	// layout PUT -> 200；超版本 BaseVersion -> 409 且带 currentVersion 与 layout
	doc := botcontract.LayoutDoc{Profile: "desktop", Widgets: []botcontract.LayoutWidget{{ID: "w1", Type: "memo", X: 1, Y: 2, W: 3, H: 4}}}
	put1 := doSigned(t, srv, "PUT", "/api/desk/layout", uid, botcontract.LayoutPutRequest{BaseVersion: 0, Doc: doc})
	if put1.Code != http.StatusOK {
		t.Fatalf("layout put1 status=%d %s", put1.Code, put1.Body.String())
	}
	lr1 := decodeResp[botcontract.LayoutPutResponse](t, put1)
	if lr1.Version != 1 {
		t.Fatalf("expected version 1, got %d", lr1.Version)
	}
	putConflict := doSigned(t, srv, "PUT", "/api/desk/layout", uid, botcontract.LayoutPutRequest{BaseVersion: 99, Doc: doc})
	if putConflict.Code != http.StatusConflict {
		t.Fatalf("layout conflict want 409, got %d %s", putConflict.Code, putConflict.Body.String())
	}
	er := decodeResp[botcontract.ErrorResponse](t, putConflict)
	if er.Code != "version_conflict" || er.CurrentVersion != 1 || er.Layout == nil {
		t.Fatalf("layout 409 body incomplete: %+v", er)
	}

	// dispatch endpoint -> 202
	dRec := doSigned(t, srv, "POST", "/api/bot/dispatch", uid, botcontract.DispatchRequest{Species: "fox", Title: "诊断支付", Prompt: "诊断支付根因"})
	if dRec.Code != http.StatusAccepted {
		t.Fatalf("POST /api/bot/dispatch want 202, got %d %s", dRec.Code, dRec.Body.String())
	}
	dm := decodeResp[map[string]any](t, dRec)
	if dm["ok"] != true || dm["subjectKey"] == "" || dm["runId"] == "" || dm["receipt"] == nil {
		t.Fatalf("dispatch response shape wrong: %+v", dm)
	}

	// subjects & subject detail (Orch nil -> store 组装；PathValue key 含特殊字符测试)
	seedSubject(t, tEnv.st, uid, "sub_fox_1", "阿狐", "fox", "根因诊断")
	subsRec := doSigned(t, srv, "GET", "/api/bot/subjects", uid, nil)
	if subsRec.Code != http.StatusOK {
		t.Fatalf("subjects status=%d", subsRec.Code)
	}
	sdRec := doSigned(t, srv, "GET", "/api/bot/subjects/sub_fox_1", uid, nil)
	if sdRec.Code != http.StatusOK {
		t.Fatalf("subject detail status=%d body=%s", sdRec.Code, sdRec.Body.String())
	}
	sd := decodeResp[botcontract.SubjectDetail](t, sdRec)
	if sd.Subject.Key != "sub_fox_1" || sd.Capabilities == nil {
		t.Fatalf("subject detail content wrong: %+v", sd)
	}

	// nudge endpoint -> 200 ActionResponse + receipt chat
	nRec := doSigned(t, srv, "POST", "/api/bot/subjects/sub_fox_1/nudge", uid, botcontract.NudgeRequest{Text: "进度如何", Mode: "auto"})
	if nRec.Code != http.StatusOK {
		t.Fatalf("nudge status=%d", nRec.Code)
	}
	nr := decodeResp[botcontract.ActionResponse](t, nRec)
	if !nr.OK || len(nr.Receipts) == 0 || nr.Receipts[0].Disposition == "" {
		t.Fatalf("nudge receipts missing: %+v", nr)
	}
	msgs, _ := tEnv.st.ListChat(context.Background(), uid, 50, 0)
	foundNudgeReceipt := false
	for _, m := range msgs {
		if m.Kind == "receipt" && len(m.Receipts) > 0 && m.SubjectKey == "sub_fox_1" {
			foundNudgeReceipt = true
		}
	}
	if !foundNudgeReceipt {
		t.Fatal("nudge route should append receipt chat message")
	}

	// messages endpoint
	mRec := doSigned(t, srv, "GET", "/api/bot/messages?limit=5", uid, nil)
	if mRec.Code != http.StatusOK {
		t.Fatalf("messages status=%d", mRec.Code)
	}
	mm := decodeResp[map[string]any](t, mRec)
	if mm["messages"] == nil {
		t.Fatalf("messages nil: %+v", mm)
	}

	// metrics endpoint (HMAC signed)
	metRec := doSigned(t, srv, "GET", "/api/bot/metrics", uid, nil)
	if metRec.Code != http.StatusOK {
		t.Fatalf("metrics status=%d", metRec.Code)
	}
}

func TestMCPProtocolAndTools(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	srv := tEnv.srv
	uid := "u_mcp"

	postMCP := func(payload string) *httptest.ResponseRecorder {
		return doSigned(t, srv, "POST", "/api/bot/mcp", uid, []byte(payload))
	}

	// initialize
	recInit := postMCP(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`)
	if recInit.Code != http.StatusOK {
		t.Fatalf("initialize status=%d", recInit.Code)
	}
	var initResp struct {
		Result struct {
			ProtocolVersion string         `json:"protocolVersion"`
			ServerInfo      map[string]any `json:"serverInfo"`
		} `json:"result"`
	}
	_ = json.Unmarshal(recInit.Body.Bytes(), &initResp)
	if initResp.Result.ProtocolVersion != "2024-11-05" || initResp.Result.ServerInfo["name"] != "claude-go-bot-desk" {
		t.Fatalf("initialize result wrong: %+v", initResp.Result)
	}

	// ping
	recPing := postMCP(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if recPing.Code != http.StatusOK || !strings.Contains(recPing.Body.String(), `"result":{}`) {
		t.Fatalf("ping wrong: %s", recPing.Body.String())
	}

	// tools/list 8 tools（含 webapp_session_create、bot_ask_colleague、bot_get_colleague_reports）
	recList := postMCP(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	var listResp struct {
		Result struct {
			Tools []mcpToolSpec `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal(recList.Body.Bytes(), &listResp)
	if len(listResp.Result.Tools) != 8 {
		t.Fatalf("expected 8 MCP tools, got %d", len(listResp.Result.Tools))
	}
	hasColleagueTools := map[string]bool{}
	for _, tl := range listResp.Result.Tools {
		if tl.Name == "bot_ask_colleague" || tl.Name == "bot_get_colleague_reports" {
			hasColleagueTools[tl.Name] = true
		}
	}
	if !hasColleagueTools["bot_ask_colleague"] || !hasColleagueTools["bot_get_colleague_reports"] {
		t.Fatalf("MCP tools/list 缺少 bot_ask_colleague / bot_get_colleague_reports: %+v", listResp.Result.Tools)
	}
	hasWebappCreate := false
	for _, tl := range listResp.Result.Tools {
		if tl.Name == "webapp_session_create" {
			hasWebappCreate = true
		}
	}
	if !hasWebappCreate {
		t.Fatalf("MCP tools/list 缺少 webapp_session_create: %+v", listResp.Result.Tools)
	}

	// 先 dispatch 再 list_subjects 验证 tools/call
	recCall := postMCP(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"bot_dispatch","arguments":{"title":"压测","prompt":"压测 50k QPS","species":"bee"}}}`)
	if recCall.Code != http.StatusOK {
		t.Fatalf("tools/call dispatch status=%d", recCall.Code)
	}
	var callRes struct {
		Result mcpToolResult `json:"result"`
	}
	_ = json.Unmarshal(recCall.Body.Bytes(), &callRes)
	if len(callRes.Result.Content) == 0 || callRes.Result.StructuredContent == nil {
		t.Fatalf("tools/call result missing content/structuredContent: %s", recCall.Body.String())
	}
	// content[0].text 是紧凑 JSON 且可解成 ActionResponse
	var ar botcontract.ActionResponse
	if err := json.Unmarshal([]byte(callRes.Result.Content[0].Text), &ar); err != nil || !ar.OK {
		t.Fatalf("content[0].text should be JSON ActionResponse: %q err=%v", callRes.Result.Content[0].Text, err)
	}

	// bot_answer_item
	it := createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "MCP 拍板", State: botcontract.ItemStateNeedsYou})
	recAns := postMCP(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"bot_answer_item","arguments":{"itemId":"` + it.ID + `"}}}`)
	var ansRes struct {
		Result mcpToolResult `json:"result"`
	}
	_ = json.Unmarshal(recAns.Body.Bytes(), &ansRes)
	if ansRes.Result.IsError {
		t.Fatalf("bot_answer_item failed: %s", recAns.Body.String())
	}

	// 未知 method -> -32601
	recUnknown := postMCP(`{"jsonrpc":"2.0","id":6,"method":"bogus/method"}`)
	if !strings.Contains(recUnknown.Body.String(), `-32601`) {
		t.Fatalf("unknown method should return -32601: %s", recUnknown.Body.String())
	}

	// 通知（无 id）-> 202 空 body
	recNotif := postMCP(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if recNotif.Code != http.StatusAccepted || recNotif.Body.Len() != 0 {
		t.Fatalf("notification should return 202 empty body, got %d %q", recNotif.Code, recNotif.Body.String())
	}
}

func TestMountLazyRetriesOnFailureAndCachesSuccess(t *testing.T) {
	var attempts atomic.Int32
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok:" + r.URL.Path))
	})
	// 用独立计数器验证 2 次失败后第 3 次成功（300ms 内完成，不受预热干扰）
	mux2 := http.NewServeMux()
	MountLazy(mux2, func() (http.Handler, error) {
		n := attempts.Add(1)
		if n <= 2 {
			return nil, fmt.Errorf("not ready yet (%d)", n)
		}
		return okHandler, nil
	})

	for i := 1; i <= 2; i++ {
		rec := httptest.NewRecorder()
		mux2.ServeHTTP(rec, httptest.NewRequest("GET", "/api/desk/bootstrap", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("attempt %d expected 503, got %d body=%s", i, rec.Code, rec.Body.String())
		}
		var em map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &em)
		if em["error"] != "bot_init_failed" || em["message"] == "" {
			t.Fatalf("503 body wrong: %v", em)
		}
	}

	for i := 0; i < 3; i++ {
		for _, path := range []string{"/api/bot/chat", "/api/desk/bootstrap"} {
			rec := httptest.NewRecorder()
			mux2.ServeHTTP(rec, httptest.NewRequest("POST", path, bytes.NewReader([]byte("{}"))))
			if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "ok:") {
				t.Fatalf("cached handler expected 200 ok:, got %d %s", rec.Code, rec.Body.String())
			}
		}
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("initFn should be called exactly 3 times (2 fail + 1 success cached), got %d", got)
	}

	// 单独验证 300ms 后台预热确实会提前调用 initFn
	var prewarmAttempts atomic.Int32
	mux3 := http.NewServeMux()
	MountLazy(mux3, func() (http.Handler, error) {
		prewarmAttempts.Add(1)
		return okHandler, nil
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && prewarmAttempts.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if prewarmAttempts.Load() != 1 {
		t.Fatalf("background prewarm should call initFn once, got %d", prewarmAttempts.Load())
	}
}

func TestServerMountBothPrefixes(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	outer := http.NewServeMux()
	tEnv.srv.Mount(outer)
	rec := httptest.NewRecorder()
	req := signRequest(t, tEnv.srv, testSecret, "GET", "/api/bot/subjects", "u1", nil, "", "")
	outer.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Mount /api/bot/ failed: %d %s", rec.Code, rec.Body.String())
	}
}

func mustCtxTimeout(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}
