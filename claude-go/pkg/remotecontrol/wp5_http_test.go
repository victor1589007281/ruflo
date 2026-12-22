package remotecontrol

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// wp5ReadSSEEvent 从 SSE 流中读取下一个完整事件块（跳过纯注释/心跳行与 retry 行）。
func wp5ReadSSEEvent(r *bufio.Reader) (string, error) {
	var sb strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return "", err
		}
		trim := strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(trim, "retry:") || strings.HasPrefix(trim, ":") {
			continue
		}
		if trim == "" {
			if strings.TrimSpace(sb.String()) != "" {
				return sb.String(), nil
			}
			continue
		}
		sb.WriteString(trim)
		sb.WriteByte('\n')
	}
}

func wp5PublishCount(m *Manager, sid, msgType string) int {
	e, ok := m.getLoadedEntry(sid)
	if !ok {
		return -1
	}
	frames, _, err := e.store.ReadNDJSONTail(0)
	if err != nil {
		return -1
	}
	n := 0
	for _, f := range frames {
		t0, _ := f.Msg["type"].(string)
		if t0 == msgType {
			n++
		}
	}
	return n
}

func TestWP5RoutesAndSSE(t *testing.T) {
	dir := t.TempDir()
	fake := wp5NewFakeRunner()
	m := wp5NewCustomManager(t, dir, wp5Secret, func(d *ManagerDeps) {
		d.Config.MaxSSEPerSession = 8
	}, fake, nil)

	sid := "wp5_routes_sess"

	// 1. messages 202 + turnKey 幂等 + 仅一条 turn_start
	rec := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{
		"text": "hello wp5", "turnKey": "tk-1",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("messages: want 202, got %d body=%s", rec.Code, rec.Body.String())
	}
	mres := wp5JSONBody(t, rec)
	if mres["itemId"] == nil || mres["itemId"] == "" || mres["turnId"] == nil || mres["turnId"] == "" {
		t.Fatalf("messages result missing itemId/turnId: %v", mres)
	}
	firstTurnID := mres["turnId"].(string)

	rec2 := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{
		"text": "hello wp5 again", "turnKey": "tk-1",
	})
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("idempotent messages: want 202, got %d body=%s", rec2.Code, rec2.Body.String())
	}
	mres2 := wp5JSONBody(t, rec2)
	if mres2["idempotent"] != true || mres2["turnId"] != firstTurnID {
		t.Fatalf("idempotent result = %v, want idempotent:true and same turnId", mres2)
	}

	wp5WaitFor(t, 3*time.Second, "turn completes", func() bool {
		return wp5JSONBody(t, wp5DoReq(m, "GET", sid, []string{"state"}, wp5Secret, nil, nil))["busy"] == false
	})
	// 幂等重发在首轮完成后也不应产生第二次执行
	time.Sleep(80 * time.Millisecond)
	if n := wp5PublishCount(m, sid, MsgTurnStart); n != 1 {
		t.Fatalf("turn_start count = %d, want 1", n)
	}

	// 校验空文本 400、超长文本 400
	if rec := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "   "}); rec.Code != http.StatusBadRequest {
		t.Fatalf("blank message: want 400, got %d", rec.Code)
	}
	if rec := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": strings.Repeat("a", MaxMessageBytes+1)}); rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized message: want 400, got %d", rec.Code)
	}

	// 2. SSE（httptest.NewServer + 真实 HTTP 流）
	mux := http.NewServeMux()
	mux.HandleFunc("/api/sessions/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
		parts := strings.Split(rest, "/")
		if len(parts) < 2 || parts[1] != "rc" {
			http.NotFound(w, r)
			return
		}
		m.HandleRC(w, r, parts[0], parts[2:])
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	entry, ok := m.getLoadedEntry(sid)
	if !ok {
		t.Fatalf("entry not loaded")
	}
	// 预写几条历史帧供 Last-Event-ID 回放
	f1, err := entry.bus.Publish("wp5_note", map[string]any{"text": "n1"})
	if err != nil {
		t.Fatalf("publish f1: %v", err)
	}
	f2, err := entry.bus.Publish("wp5_note", map[string]any{"text": "n2"})
	if err != nil {
		t.Fatalf("publish f2: %v", err)
	}

	// 2a. Last-Event-ID = f1.Seq → 只收 f2（seq 更大），且带 id: 与 data:{"seq":...,"msg":...}
	reqSSE, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/sessions/"+sid+"/rc/events", nil)
	reqSSE.Header.Set("Authorization", "Bearer "+wp5Secret)
	reqSSE.Header.Set("Last-Event-ID", fmt.Sprint(f1.Seq))
	ctxSSE, cancelSSE := context.WithCancel(context.Background())
	defer cancelSSE()
	respSSE, err := http.DefaultClient.Do(reqSSE.WithContext(ctxSSE))
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	if respSSE.StatusCode != http.StatusOK {
		respSSE.Body.Close()
		t.Fatalf("SSE status = %d", respSSE.StatusCode)
	}
	if ct := respSSE.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("SSE Content-Type = %q", ct)
	}
	if respSSE.Header.Get("Cache-Control") != "no-cache, no-transform" || respSSE.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("SSE missing cache/buffering headers: %v", respSSE.Header)
	}
	brSSE := bufio.NewReader(respSSE.Body)
	ev1, err := wp5ReadSSEEvent(brSSE)
	if err != nil {
		t.Fatalf("read SSE replay event: %v", err)
	}
	if !strings.Contains(ev1, fmt.Sprintf("id: %d\n", f2.Seq)) || !strings.Contains(ev1, "\"seq\":") || !strings.Contains(ev1, "\"msg\":") {
		t.Fatalf("SSE event missing id/seq/msg: %q", ev1)
	}

	// 2b. 实时推送：先发普通帧、turn_done 帧、合成 rc_gap 帧（无 id:），连接保持不断
	if _, err := entry.bus.Publish("wp5_live_after", map[string]any{"k": 1}); err != nil {
		t.Fatal(err)
	}
	liveEv, err := wp5ReadSSEEvent(brSSE)
	if err != nil {
		t.Fatalf("read live event: %v", err)
	}
	if !strings.Contains(liveEv, "event: wp5_live_after") {
		t.Fatalf("unexpected live event: %q", liveEv)
	}

	// turn_done 不关闭连接
	if _, err := entry.bus.Publish(MsgTurnDone, map[string]any{"turnId": firstTurnID, "status": "completed"}); err != nil {
		t.Fatal(err)
	}
	doneEv, err := wp5ReadSSEEvent(brSSE)
	if err != nil || !strings.Contains(doneEv, "event: "+MsgTurnDone) {
		t.Fatalf("turn_done event read err: %v ev=%q", err, doneEv)
	}

	entry.bus.PublishSynthetic("rc_gap", map[string]any{"from": f2.Seq + 10, "to": f2.Seq + 12, "missing": 3})
	gapEv, err := wp5ReadSSEEvent(brSSE)
	if err != nil {
		t.Fatalf("read rc_gap event: %v", err)
	}
	if strings.Contains(gapEv, "id:") || !strings.Contains(gapEv, "rc_gap") {
		t.Fatalf("synthetic rc_gap must have no id: line: %q", gapEv)
	}

	// turn_done 之后连接依然存活，继续收新帧
	if _, err := entry.bus.Publish("wp5_after_turn_done", map[string]any{"ok": true}); err != nil {
		t.Fatal(err)
	}
	afterDoneEv, err := wp5ReadSSEEvent(brSSE)
	if err != nil || !strings.Contains(afterDoneEv, "event: wp5_after_turn_done") {
		t.Fatalf("connection closed after turn_done? err=%v ev=%q", err, afterDoneEv)
	}
	cancelSSE()
	respSSE.Body.Close()

	// 2c. 并发 SSE 上限（默认/配置 8）：先占满 8 条慢连接，第 9 条返回 429
	sidCap := "wp5_sse_cap_sess"
	if rec := wp5DoReq(m, "GET", sidCap, []string{"state"}, wp5Secret, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("init cap session: %d", rec.Code)
	}
	capEntry, ok := m.getLoadedEntry(sidCap)
	if !ok {
		t.Fatal("cap entry missing")
	}
	var cancels []context.CancelFunc
	var bodies []io.Closer
	defer func() {
		for _, c := range cancels {
			c()
		}
		for _, b := range bodies {
			_ = b.Close()
		}
	}()
	for i := 0; i < 8; i++ {
		rq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/sessions/"+sidCap+"/rc/events", nil)
		rq.Header.Set("Authorization", "Bearer "+wp5Secret)
		cctx, ccancel := context.WithCancel(context.Background())
		rs, err := http.DefaultClient.Do(rq.WithContext(cctx))
		if err != nil {
			t.Fatalf("open SSE #%d: %v", i, err)
		}
		if rs.StatusCode != http.StatusOK {
			t.Fatalf("open SSE #%d status = %d", i, rs.StatusCode)
		}
		cancels = append(cancels, ccancel)
		bodies = append(bodies, rs.Body)
		// 读掉 retry: 2000 首行，确保服务端已递增计数并进入流循环
		br := bufio.NewReader(rs.Body)
		firstLine, err := br.ReadString('\n')
		if err != nil || !strings.HasPrefix(firstLine, "retry:") {
			t.Fatalf("SSE preamble line = %q err=%v", firstLine, err)
		}
	}
	wp5WaitFor(t, 2*time.Second, "sseActive reaches 8", func() bool {
		return capEntry.sseActive.Load() == 8
	})
	rq9, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/sessions/"+sidCap+"/rc/events", nil)
	rq9.Header.Set("Authorization", "Bearer "+wp5Secret)
	ctx9, cancel9 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel9()
	rs9, err := http.DefaultClient.Do(rq9.WithContext(ctx9))
	if err != nil {
		t.Fatalf("open 9th SSE: %v", err)
	}
	b9, _ := io.ReadAll(rs9.Body)
	rs9.Body.Close()
	if rs9.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("9th SSE: want 429, got %d body=%s", rs9.StatusCode, string(b9))
	}
	// 关闭 8 条占位连接后计数回落，新连接又能成功
	for _, c := range cancels {
		c()
	}
	wp5WaitFor(t, 3*time.Second, "sseActive decrements back to 0", func() bool {
		return capEntry.sseActive.Load() == 0
	})
	rqNew, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/sessions/"+sidCap+"/rc/events", nil)
	rqNew.Header.Set("Authorization", "Bearer "+wp5Secret)
	cctxNew, ccancelNew := context.WithCancel(context.Background())
	defer ccancelNew()
	rsNew, err := http.DefaultClient.Do(rqNew.WithContext(cctxNew))
	if err != nil || rsNew.StatusCode != http.StatusOK {
		t.Fatalf("SSE after releasing slots failed: %v status=%v", err, rsNew)
	}
	rsNew.Body.Close()

	// 3. permission / answer 路由
	if rec := wp5DoReq(m, "POST", sid, []string{"permission"}, wp5Secret, nil, map[string]any{"id": "missing-p", "allow": true}); rec.Code != http.StatusConflict {
		t.Fatalf("permission nonexistent: want 409, got %d", rec.Code)
	}
	if rec := wp5DoReq(m, "POST", sid, []string{"permission"}, wp5Secret, nil, map[string]any{"allow": true}); rec.Code != http.StatusBadRequest {
		t.Fatalf("permission missing id: want 400, got %d", rec.Code)
	}
	if rec := wp5DoReq(m, "POST", sid, []string{"answer"}, wp5Secret, nil, map[string]any{"id": "missing-q", "answers": []string{"x"}}); rec.Code != http.StatusConflict {
		t.Fatalf("answer nonexistent: want 409, got %d", rec.Code)
	}

	// updated_input（snake_case）与 updatedInput（camelCase）双兼容 + 真实 Broker 决议 + 拒绝理由截断
	for _, tc := range []struct {
		id   string
		key  string
		want string
	}{
		{"perm-snake", "updated_input", "echo snake"},
		{"perm-camel", "updatedInput", "echo camel"},
	} {
		gotCh := make(chan BridgeVerdict, 1)
		go func(reqID string, ch chan<- BridgeVerdict) {
			v, err := entry.broker.BridgeApprove(context.Background(), ApprovalRequest{
				RequestID: reqID, SessionID: sid, ToolUseID: "tu-" + reqID, ToolName: "Bash",
				Input: json.RawMessage(`{"command":"orig"}`), CreatedAt: time.Now(),
			}, 10*time.Second)
			if err != nil {
				return
			}
			ch <- v
		}(tc.id, gotCh)
		wp5WaitFor(t, 2*time.Second, "pending "+tc.id, func() bool {
			perms, _ := entry.broker.Pending()
			for _, p := range perms {
				if p.ID == tc.id {
					return true
				}
			}
			return false
		})
		recP := wp5DoReq(m, "POST", sid, []string{"permission"}, wp5Secret, nil, map[string]any{
			"id": tc.id, "allow": true, tc.key: map[string]any{"command": tc.want},
		})
		if recP.Code != http.StatusOK || wp5JSONBody(t, recP)["ok"] != true {
			t.Fatalf("permission %s resolve: %d %s", tc.id, recP.Code, recP.Body.String())
		}
		select {
		case v := <-gotCh:
			if v.Behavior != "allow" || !strings.Contains(string(v.UpdatedInput), tc.want) {
				t.Fatalf("verdict for %s = %+v", tc.id, v)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("BridgeApprove %s did not return verdict", tc.id)
		}
	}

	// deny message 截断到 2000 rune
	longMsg := strings.Repeat("测", 2100)
	permDenyCh := make(chan BridgeVerdict, 1)
	go func() {
		v, err := entry.broker.BridgeApprove(context.Background(), ApprovalRequest{
			RequestID: "perm-deny", SessionID: sid, ToolName: "Write",
			Input: json.RawMessage(`{"file_path":"/tmp/x"}`), CreatedAt: time.Now(),
		}, 10*time.Second)
		if err == nil {
			permDenyCh <- v
		}
	}()
	wp5WaitFor(t, 2*time.Second, "pending perm-deny", func() bool {
		perms, _ := entry.broker.Pending()
		for _, p := range perms {
			if p.ID == "perm-deny" {
				return true
			}
		}
		return false
	})
	if rec := wp5DoReq(m, "POST", sid, []string{"permission"}, wp5Secret, nil, map[string]any{"id": "perm-deny", "allow": false, "message": longMsg}); rec.Code != http.StatusOK {
		t.Fatalf("deny permission: %d", rec.Code)
	}
	select {
	case v := <-permDenyCh:
		if v.Behavior != "deny" || len([]rune(v.Message)) > 2000 {
			t.Fatalf("deny message not truncated: behavior=%s runes=%d", v.Behavior, len([]rune(v.Message)))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("deny verdict timeout")
	}

	// answer 支持 answers 直接为数组
	ansCh := make(chan BridgeVerdict, 1)
	go func() {
		v, err := entry.broker.BridgeAsk(context.Background(), AskRequest{
			RequestID: "ask-arr", SessionID: sid, ToolUseID: "tu-ask",
			Questions: json.RawMessage(`[{"question":"pick?"}]`), CreatedAt: time.Now(),
		}, 10*time.Second)
		if err == nil {
			ansCh <- v
		}
	}()
	wp5WaitFor(t, 2*time.Second, "pending ask-arr", func() bool {
		_, qs := entry.broker.Pending()
		for _, q := range qs {
			if q.ID == "ask-arr" {
				return true
			}
		}
		return false
	})
	recAns := wp5DoReq(m, "POST", sid, []string{"answer"}, wp5Secret, nil, map[string]any{
		"id": "ask-arr", "answers": []string{"选项A"},
	})
	if recAns.Code != http.StatusOK {
		t.Fatalf("answer: %d %s", recAns.Code, recAns.Body.String())
	}
	select {
	case v := <-ansCh:
		if v.Behavior != "allow" || !strings.Contains(string(v.Answers), "选项A") {
			t.Fatalf("answer verdict = %+v", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("answer verdict timeout")
	}

	// 4. inject 202 / 409
	recInj := wp5DoReq(m, "POST", sid, []string{"inject"}, wp5Secret, nil, map[string]any{"text": "steer now", "messageId": "steer-1"})
	if recInj.Code != http.StatusAccepted || wp5JSONBody(t, recInj)["injected"] != true {
		t.Fatalf("inject true: %d %s", recInj.Code, recInj.Body.String())
	}
	fake.mu.Lock()
	fake.injectOK = false
	fake.mu.Unlock()
	recInj2 := wp5DoReq(m, "POST", sid, []string{"inject"}, wp5Secret, nil, map[string]any{"text": "steer fail", "messageId": "steer-2"})
	if recInj2.Code != http.StatusConflict || wp5JSONBody(t, recInj2)["injected"] != false {
		t.Fatalf("inject false: %d %s", recInj2.Code, recInj2.Body.String())
	}

	// 5. busy 时 config 切 runnerMode → 409；interrupt → 200 {ok:true}
	blocker := wp5NewFakeRunner()
	blocker.blockCh = make(chan struct{})
	blocker.ctrl = fake.ctrl // 复用同一 TurnController emit
	sidBusy := "wp5_busy_sess"
	// 为该会话单独挂一个可控阻塞 runner
	m.testOnTurnEngine = func(id string, te TurnEngine) {
		if tc, ok := te.(*TurnController); ok {
			r := fake
			if id == sidBusy {
				blocker.ctrl = tc
				r = blocker
			}
			r.ctrl = tc
			tc.SetRunnerForTest(r)
		}
	}
	if rec := wp5DoReq(m, "POST", sidBusy, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "long task"}); rec.Code != http.StatusAccepted {
		t.Fatalf("busy start message: %d", rec.Code)
	}
	select {
	case <-blocker.runCh:
	case <-time.After(3 * time.Second):
		t.Fatal("busy runner RunTurn not started")
	}
	wp5WaitFor(t, 2*time.Second, "state Busy true", func() bool {
		return wp5JSONBody(t, wp5DoReq(m, "GET", sidBusy, []string{"state"}, wp5Secret, nil, nil))["busy"] == true
	})
	recCfgBusy := wp5DoReq(m, "POST", sidBusy, []string{"config"}, wp5Secret, nil, map[string]any{"runnerMode": "detached"})
	if recCfgBusy.Code != http.StatusConflict {
		t.Fatalf("busy config runnerMode: want 409, got %d body=%s", recCfgBusy.Code, recCfgBusy.Body.String())
	}
	// 非 busy 改 model → 200 applied
	recInt := wp5DoReq(m, "POST", sidBusy, []string{"interrupt"}, wp5Secret, nil, map[string]any{"mode": "stop"})
	if recInt.Code != http.StatusOK || wp5JSONBody(t, recInt)["ok"] != true {
		t.Fatalf("interrupt: %d %s", recInt.Code, recInt.Body.String())
	}
	close(blocker.blockCh)
	wp5WaitFor(t, 3*time.Second, "busy session idle after interrupt", func() bool {
		return wp5JSONBody(t, wp5DoReq(m, "GET", sidBusy, []string{"state"}, wp5Secret, nil, nil))["busy"] == false
	})
	recCfgOK := wp5DoReq(m, "POST", sidBusy, []string{"config"}, wp5Secret, nil, map[string]any{"model": "wp5-model-x"})
	if recCfgOK.Code != http.StatusOK || wp5JSONBody(t, recCfgOK)["applied"] != true {
		t.Fatalf("idle config model: %d %s", recCfgOK.Code, recCfgOK.Body.String())
	}
	// 兼容 {"config":{...}} 包装
	recCfgWrap := wp5DoReq(m, "POST", sidBusy, []string{"config"}, wp5Secret, nil, map[string]any{"config": map[string]any{"permMode": "acceptEdits"}})
	if recCfgWrap.Code != http.StatusOK {
		t.Fatalf("wrapped config: %d %s", recCfgWrap.Code, recCfgWrap.Body.String())
	}

	// 6. handoff to local → 200 outbox 数组，之后写请求 409 handoff_in_progress，读请求仍可读
	sidHo := "wp5_handoff_sess"
	if rec := wp5DoReq(m, "POST", sidHo, []string{"handoff"}, wp5Secret, nil, map[string]any{"to": "local"}); rec.Code != http.StatusOK {
		t.Fatalf("handoff: want 200, got %d body=%s", rec.Code, rec.Body.String())
	} else {
		b := wp5JSONBody(t, rec)
		if _, ok := b["outbox"].([]any); !ok {
			t.Fatalf("handoff outbox must be array (not null): %s", rec.Body.String())
		}
	}
	if rec := wp5DoReq(m, "POST", sidHo, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "after handoff"}); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "handoff_in_progress") {
		t.Fatalf("post-handoff messages: want 409 handoff_in_progress, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := wp5DoReq(m, "POST", sidHo, []string{"inject"}, wp5Secret, nil, map[string]any{"text": "x"}); rec.Code != http.StatusConflict {
		t.Fatalf("post-handoff inject: want 409, got %d", rec.Code)
	}
	recHoState := wp5DoReq(m, "GET", sidHo, []string{"state"}, wp5Secret, nil, nil)
	if recHoState.Code != http.StatusOK || wp5JSONBody(t, recHoState)["ownerTrack"] != "local" {
		t.Fatalf("post-handoff state: %d %s", recHoState.Code, recHoState.Body.String())
	}
	// 切回 claude-go 后可继续发消息（Manager 卸载旧 TE，重建后 ownerTrack=claude-go）
	if rec := wp5DoReq(m, "POST", sidHo, []string{"handoff"}, wp5Secret, nil, map[string]any{"to": "claude-go"}); rec.Code != http.StatusOK {
		t.Fatalf("handoff back to claude-go: want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := wp5DoReq(m, "POST", sidHo, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "back on rc", "turnKey": "tk-back-rc"}); rec.Code != http.StatusAccepted {
		t.Fatalf("messages after handoff back to claude-go: want 202, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 非法 handoff target → 400
	if rec := wp5DoReq(m, "POST", "wp5_ho_bad", []string{"handoff"}, wp5Secret, nil, map[string]any{"to": "nowhere"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid handoff target: want 400, got %d", rec.Code)
	}

	// 7. 消息限流：10s 窗口 30 条后第 31 条 → 429
	sidRL := "wp5_rate_sess"
	var lastCode int
	for i := 0; i < 31; i++ {
		lastCode = wp5DoReq(m, "POST", sidRL, []string{"messages"}, wp5Secret, nil, map[string]any{"text": fmt.Sprintf("m%d", i)}).Code
	}
	if lastCode != http.StatusTooManyRequests {
		t.Fatalf("31st message in window: want 429, got %d", lastCode)
	}

	// 8. ErrWorkersActive 映射含 workers_active 字样
	recWA := httptest.NewRecorder()
	httpWriteSentinelErr(recWA, ErrWorkersActive)
	if recWA.Code != http.StatusConflict || !strings.Contains(recWA.Body.String(), "workers_active") {
		t.Fatalf("workers_active mapping: %d %s", recWA.Code, recWA.Body.String())
	}
}

func TestWP5IngestFallback(t *testing.T) {
	m := wp5NewTestManager(t, "", wp5Secret)
	sid := "wp5_ingest_sess"
	if rec := wp5DoReq(m, "GET", sid, []string{"state"}, wp5Secret, nil, nil); rec.Code != http.StatusOK {
		t.Fatal("init session failed")
	}
	entry, _ := m.getLoadedEntry(sid)
	ctx := context.Background()

	mkRaw := func(typ string, extra map[string]any) json.RawMessage {
		mp := map[string]any{"type": typ}
		for k, v := range extra {
			mp[k] = v
		}
		b, _ := json.Marshal(mp)
		return b
	}

	resp, err := m.handleIngest(ctx, sid, BridgeIngestReq{
		SessionID: sid, RunnerID: "r-gen-1", Offset: 5,
		Frames: []json.RawMessage{
			mkRaw("text_delta", map[string]any{"text": "hello"}),
			mkRaw("__rc_ready", nil),
			mkRaw("__rc_turn_result", map[string]any{"text": "secret"}),
			mkRaw(MsgTurnStart, nil),
			mkRaw(MsgTurnQueued, nil),
			mkRaw(MsgAssistantMessage, nil),
			mkRaw(MsgTurnDone, nil),
			mkRaw("thinking_delta", map[string]any{"text": "think"}),
			json.RawMessage(`{"no_type":1}`),
		},
	})
	if err != nil || !resp.OK || resp.CommittedOffset != 5 {
		t.Fatalf("ingest batch 1: resp=%+v err=%v", resp, err)
	}
	frames, _, _ := entry.store.ReadNDJSONTail(0)
	countByType := func(typ string) int {
		n := 0
		for _, f := range frames {
			if f.Msg["type"] == typ {
				n++
			}
		}
		return n
	}
	if countByType("text_delta") != 1 || countByType("thinking_delta") != 1 {
		t.Fatalf("ordinary frames not published: %v", frames)
	}
	for _, forbidden := range []string{"__rc_ready", "__rc_turn_result", MsgTurnStart, MsgTurnQueued, MsgAssistantMessage, MsgTurnDone} {
		if countByType(forbidden) != 0 {
			t.Fatalf("forbidden frame %q leaked into SessionBus", forbidden)
		}
	}

	// Offset 重复/回退 → 去重，不重复 publish
	nBefore := len(frames)
	respDup, err := m.handleIngest(ctx, sid, BridgeIngestReq{
		SessionID: sid, RunnerID: "r-gen-1", Offset: 5,
		Frames: []json.RawMessage{mkRaw("text_delta", map[string]any{"text": "dup"})},
	})
	if err != nil || !respDup.OK || respDup.CommittedOffset != 5 {
		t.Fatalf("dup ingest: %+v err=%v", respDup, err)
	}
	respLow, _ := m.handleIngest(ctx, sid, BridgeIngestReq{
		SessionID: sid, RunnerID: "r-gen-1", Offset: 2,
		Frames: []json.RawMessage{mkRaw("text_delta", map[string]any{"text": "low"})},
	})
	if !respLow.OK || respLow.CommittedOffset != 5 {
		t.Fatalf("low offset ingest: %+v", respLow)
	}
	frames, _, _ = entry.store.ReadNDJSONTail(0)
	if len(frames) != nBefore {
		t.Fatalf("duplicate/reordered batch published frames: before=%d after=%d", nBefore, len(frames))
	}

	// 活跃 attach 代理 runnerID 不一致 → OK:false 丢弃且不动 offset
	entry.setActiveRunnerID("r-gen-1")
	respWrongActive, err := m.handleIngest(ctx, sid, BridgeIngestReq{
		SessionID: sid, RunnerID: "r-other", Offset: 9,
		Frames: []json.RawMessage{mkRaw("text_delta", map[string]any{"text": "wrong"})},
	})
	if err != nil || respWrongActive.OK || respWrongActive.Dropped != 1 || respWrongActive.CommittedOffset != 5 {
		t.Fatalf("active runner mismatch: %+v err=%v", respWrongActive, err)
	}
	entry.setActiveRunnerID("")

	// 持久化 st.RunnerID 不一致：Runner.Alive=true 拒绝；Alive=false 旧代批次丢弃但推进 offset
	_, _ = entry.store.Update(func(s *PersistedState) {
		s.RunnerID = "r-gen-1"
		s.Runner.Alive = true
	})
	respAliveOther, _ := m.handleIngest(ctx, sid, BridgeIngestReq{
		SessionID: sid, RunnerID: "r-old", Offset: 7,
		Frames: []json.RawMessage{mkRaw("text_delta", map[string]any{"text": "old1"})},
	})
	if respAliveOther.OK {
		t.Fatalf("expected OK:false when persisted runner alive & mismatch: %+v", respAliveOther)
	}
	_, _ = entry.store.Update(func(s *PersistedState) { s.Runner.Alive = false })
	respDeadOther, _ := m.handleIngest(ctx, sid, BridgeIngestReq{
		SessionID: sid, RunnerID: "r-old", Offset: 7,
		Frames: []json.RawMessage{mkRaw("text_delta", map[string]any{"text": "old2"})},
	})
	if !respDeadOther.OK || respDeadOther.Dropped != 1 || respDeadOther.CommittedOffset != 7 {
		t.Fatalf("dead stale runner batch: %+v", respDeadOther)
	}
	frames, _, _ = entry.store.ReadNDJSONTail(0)
	if wp5CountFramesWithText(frames, "old1")+wp5CountFramesWithText(frames, "old2") != 0 {
		t.Fatal("stale runner frames leaked")
	}

	// sessionID 不一致 / 非法 sessionID → error
	if _, err := m.handleIngest(ctx, "other_sid", BridgeIngestReq{SessionID: sid}); err == nil {
		t.Fatal("mismatched sessionID should error")
	}
	if _, err := m.handleIngest(ctx, "../bad", BridgeIngestReq{}); err == nil {
		t.Fatal("invalid sessionID should error")
	}
}

func wp5CountFramesWithText(frames []Frame, text string) int {
	n := 0
	for _, f := range frames {
		if f.Msg["text"] == text {
			n++
		}
	}
	return n
}

func TestWP5BridgeServerWiring(t *testing.T) {
	dir := t.TempDir()
	m := wp5NewTestManager(t, dir, wp5Secret)
	sid := "wp5_bridge_wiring_sess"

	// 先加载 entry，使 BrokerFunc 能找到对应会话 Broker
	if rec := wp5DoReq(m, "GET", sid, []string{"state"}, wp5Secret, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("load session: %d", rec.Code)
	}
	entry, ok := m.getLoadedEntry(sid)
	if !ok {
		t.Fatal("entry missing")
	}
	tok, err := entry.store.BridgeToken()
	if err != nil || tok == "" {
		t.Fatalf("BridgeToken: %v", err)
	}
	if fi, err := os.Stat(entry.store.BridgeTokenPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("bridge token file mode: %v %v", fi, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, sid+".bridge.token")); err != nil || string(b) != tok {
		t.Fatalf("bridge token file content mismatch")
	}

	postBridge := func(path, xrcTok string, body map[string]any) (int, []byte, error) {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, m.BridgeURL()+path, bytes.NewReader(raw))
		if xrcTok != "" {
			req.Header.Set("x-rc-token", xrcTok)
		}
		req.Header.Set("Content-Type", "application/json")
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, b, err
	}

	// 1. 错误 x-rc-token → 401（sid 字段）
	code, _, err := postBridge("/internal/rc/permission", "wrong-bridge-token", map[string]any{
		"sid": sid, "tool_name": "Bash", "tool_use_id": "tu-wrong",
	})
	if err != nil || code != http.StatusUnauthorized {
		t.Fatalf("wrong bridge token: code=%d err=%v", code, err)
	}
	// 缺 token → 401
	if code, _, _ := postBridge("/internal/rc/permission", "", map[string]any{"sid": sid, "tool_name": "Bash"}); code != http.StatusUnauthorized {
		t.Fatalf("missing bridge token: want 401, got %d", code)
	}
	// 未加载会话（token 正确，但 BrokerFunc 返回 nil）→ 404
	unloadedStore, err := NewStateStore(dir, "wp5_not_loaded_sess")
	if err != nil {
		t.Fatal(err)
	}
	unloadedTok, err := unloadedStore.BridgeToken()
	if err != nil {
		t.Fatal(err)
	}
	if code, _, _ := postBridge("/internal/rc/permission", unloadedTok, map[string]any{"sid": "wp5_not_loaded_sess", "tool_name": "Bash"}); code != http.StatusNotFound {
		t.Fatalf("unloaded session bridge: want 404, got %d", code)
	}

	// 2. 正确 token + sid 字段 → 端到端 permission 审批 allow（含 updatedInput 透传）
	for i, tc := range []struct {
		idKey string
		allow bool
		rid   string
	}{
		{"sid", true, "wp5-bp-sid"},
		{"sessionId", false, "wp5-bp-sessionid"},
	} {
		type result struct {
			code int
			v    BridgeVerdict
		}
		resCh := make(chan result, 1)
		go func(idKey string, rid string) {
			code, b, err := postBridge("/internal/rc/permission", tok, map[string]any{
				idKey: sid, "requestId": rid, "tool_name": "Bash", "tool_use_id": "tu-" + rid,
				"input": map[string]any{"command": "ls"}, "sliceMs": 8000,
			})
			v := BridgeVerdict{}
			if err != nil {
				resCh <- result{code: -1}
				return
			}
			if code == 200 {
				_ = json.Unmarshal(b, &v)
			}
			resCh <- result{code: code, v: v}
		}(tc.idKey, tc.rid)

		wp5WaitFor(t, 2*time.Second, "bridge pending "+tc.rid, func() bool {
			perms, _ := entry.broker.Pending()
			for _, p := range perms {
				if p.ID == tc.rid {
					return true
				}
			}
			return false
		})
		body := map[string]any{"id": tc.rid, "allow": tc.allow}
		if tc.allow {
			body["updatedInput"] = map[string]any{"command": fmt.Sprintf("ls -la-%d", i)}
		} else {
			body["message"] = "not allowed by test"
		}
		rec := wp5DoReq(m, "POST", sid, []string{"permission"}, wp5Secret, nil, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("resolve bridge pending: %d %s", rec.Code, rec.Body.String())
		}
		select {
		case res := <-resCh:
			if res.code != http.StatusOK {
				t.Fatalf("bridge permission HTTP status = %d", res.code)
			}
			wantBehavior := "deny"
			if tc.allow {
				wantBehavior = "allow"
				if !strings.Contains(string(res.v.UpdatedInput), fmt.Sprintf("ls -la-%d", i)) {
					t.Fatalf("BridgeVerdict.UpdatedInput = %s", string(res.v.UpdatedInput))
				}
			}
			if res.v.Behavior != wantBehavior {
				t.Fatalf("BridgeVerdict behavior = %s, want %s (%+v)", res.v.Behavior, wantBehavior, res.v)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("bridge permission long-poll timed out")
		}
	}

	// 3. /internal/rc/ingest 通过 BridgeURL 端到端联通（含 WP6 缺席时的 Manager 兜底）
	code, b, err := postBridge("/internal/rc/ingest", tok, map[string]any{
		"sessionId": sid, "runnerId": "bridge-ing-r1", "offset": 11,
		"frames": []map[string]any{
			{"type": "tool_start", "toolName": "Read"},
			{"type": "__rc_ready"},
		},
	})
	if err != nil || code != http.StatusOK {
		t.Fatalf("ingest via bridge: code=%d err=%v body=%s", code, err, string(b))
	}
	ingResp := BridgeIngestResp{}
	if err := json.Unmarshal(b, &ingResp); err != nil || !ingResp.OK || ingResp.CommittedOffset != 11 {
		t.Fatalf("ingest response = %+v err=%v", ingResp, err)
	}
	// 错误 token ingest → 401
	if code, _, _ := postBridge("/internal/rc/ingest", "bad-tok", map[string]any{"sessionId": sid}); code != http.StatusUnauthorized {
		t.Fatalf("ingest bad token: want 401, got %d", code)
	}
}
