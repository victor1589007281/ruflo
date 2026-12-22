package remotecontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type wp7ReqRec struct {
	Method   string
	Path     string
	RawQuery string
	Header   http.Header
	Body     map[string]any
}

type wp7ReqRecorder struct {
	mu   sync.Mutex
	reqs []wp7ReqRec
}

func (r *wp7ReqRecorder) add(rec wp7ReqRec) {
	r.mu.Lock()
	r.reqs = append(r.reqs, rec)
	r.mu.Unlock()
}

func (r *wp7ReqRecorder) snapshot() []wp7ReqRec {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]wp7ReqRec, len(r.reqs))
	copy(out, r.reqs)
	return out
}

func (r *wp7ReqRecorder) countPath(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, q := range r.reqs {
		if q.Path == path {
			n++
		}
	}
	return n
}

func (r *wp7ReqRecorder) lastByPath(path string) (wp7ReqRec, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.reqs) - 1; i >= 0; i-- {
		if r.reqs[i].Path == path {
			return r.reqs[i], true
		}
	}
	return wp7ReqRec{}, false
}

func wp7WaitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("condition not met within %s", timeout)
	}
}

func wp7ReadBodyMap(r *http.Request) map[string]any {
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if len(b) == 0 {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return map[string]any{"_raw": string(b)}
	}
	return m
}

func TestWP7RemoteRCClientWebappRoutesAndBodies(t *testing.T) {
	const token = "webapp-jwt-secret-abc123"
	rec := &wp7ReqRecorder{}
	sseReady := make(chan struct{}, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bm := wp7ReadBodyMap(r)
		rec.add(wp7ReqRec{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Header: r.Header.Clone(), Body: bm})

		switch r.URL.Path {
		case "/api/sessions/s1/remote/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "retry: 2000\n\n")
			w.(http.Flusher).Flush()
			select {
			case sseReady <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		case "/api/sessions/s1/remote/state":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"phase":"waiting","seq":5}`)
		case "/api/sessions/s1/messages":
			if s, _ := bm["text"].(string); s == "" {
			}
			if s, _ := bm["content"].(string); s == "PLAIN_OK" {
				w.WriteHeader(200)
				_, _ = io.WriteString(w, "plain ok body")
				return
			}
			if s, _ := bm["content"].(string); s == "LEAK_TOKEN" {
				// 上游错误体回显 token，客户端 error 与 Logf 必须脱敏。
				w.WriteHeader(400)
				_, _ = io.WriteString(w, `{"error":"bad token `+token+`"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(202)
			_, _ = io.WriteString(w, `{"ok":true,"queued":true}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, `{"ok":true}`)
		}
	}))
	t.Cleanup(srv.Close)

	var logMu sync.Mutex
	var logs []string
	sharedHC := &http.Client{Timeout: 7 * time.Second}
	resyncCh := make(chan map[string]any, 4)

	c := NewRemoteRCClient(RemoteRCClientOptions{
		BaseURL:    srv.URL + "/",
		SessionID:  "s1",
		Token:      token,
		AuthMode:   "", // 空 AuthMode 归 webapp 默认
		HTTPClient: sharedHC,
		Logf:       func(s string, a ...any) { logMu.Lock(); logs = append(logs, fmt.Sprintf(s, a...)); logMu.Unlock() },
		OnFrame:    func(ev map[string]any) {},
		OnStateReseed: func(st map[string]any) {
			select {
			case resyncCh <- st:
			default:
			}
		},
	})
	// Logf 在 NewRemoteRCClient 闭包内读取 opts.Token 即可脱敏，上面 append 的是脱敏后的字符串。
	t0 := time.Now()
	if err := c.Start(context.Background()); err != nil {
		t.Fatalf("Start err: %v", err)
	}
	if d := time.Since(t0); d > 50*time.Millisecond {
		t.Fatalf("Start took %s, want <50ms", d)
	}
	defer c.Close()

	select {
	case <-sseReady:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE request not received")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	pm, err := c.PostMessage(ctx, "你好 webapp", "tk-9")
	if err != nil {
		t.Fatalf("PostMessage err: %v", err)
	}
	if pm["ok"] != true && pm["queued"] != true {
		t.Fatalf("PostMessage resp: %v", pm)
	}
	// 非 JSON 2xx 返回 {ok:true,status:code}。
	pm2, err := c.PostMessage(ctx, "PLAIN_OK", "")
	if err != nil || pm2["ok"] != true {
		t.Fatalf("PostMessage non-JSON 2xx: %v err=%v", pm2, err)
	}
	// 非 2xx 且 body 回显 token → error 不含 token 明文。
	_, err = c.PostMessage(ctx, "LEAK_TOKEN", "")
	if err == nil {
		t.Fatal("expected error for 400")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("PostMessage error leaked token: %s", err.Error())
	}

	if err := c.Approve(ctx, "perm_1", true, "allow reason"); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if err := c.Approve(ctx, "perm_2", false, ""); err != nil {
		t.Fatalf("Approve deny: %v", err)
	}
	if err := c.Answer(ctx, "q_1", json.RawMessage(`{"answers":[{"answer":"A"}]}`)); err != nil {
		t.Fatalf("Answer wrapped: %v", err)
	}
	if err := c.Answer(ctx, "q_2", json.RawMessage(`"[{\"answer\":\"B\"}]"`)); err != nil {
		t.Fatalf("Answer string-wrapped: %v", err)
	}
	beforeBad := rec.countPath("/api/sessions/s1/remote/answer")
	for _, bad := range []json.RawMessage{
		json.RawMessage(`{bad`),
		json.RawMessage(`{"foo":1}`),
		json.RawMessage(`{"answer":"no-array"}`),
		json.RawMessage(`123`),
	} {
		if err := c.Answer(ctx, "q_bad", bad); err == nil {
			t.Errorf("expected error for bad answers %s", string(bad))
		}
	}
	if afterBad := rec.countPath("/api/sessions/s1/remote/answer"); afterBad != beforeBad {
		t.Fatalf("invalid answers triggered HTTP request: before=%d after=%d", beforeBad, afterBad)
	}

	if err := c.Interrupt(ctx, ""); err != nil {
		t.Fatalf("Interrupt default: %v", err)
	}
	if err := c.Interrupt(ctx, "interrupt-and-send"); err != nil {
		t.Fatalf("Interrupt mode: %v", err)
	}

	// 核对所有已发请求：Authorization Bearer、无 token= query。
	allReqs := rec.snapshot()
	if len(allReqs) < 10 {
		t.Fatalf("too few requests recorded: %d", len(allReqs))
	}
	for _, q := range allReqs {
		if q.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("%s %s missing Authorization header: %q", q.Method, q.Path, q.Header.Get("Authorization"))
		}
		if strings.Contains(q.RawQuery, "token=") || strings.Contains(q.Path, token) {
			t.Errorf("token leaked into URL: %s?%s", q.Path, q.RawQuery)
		}
	}

	sseRec, ok := rec.lastByPath("/api/sessions/s1/remote/events")
	if !ok || sseRec.Header.Get("Accept") != "text/event-stream" {
		t.Errorf("SSE path/Accept mismatch: %+v", sseRec)
	}

	pmRec, _ := rec.lastByPath("/api/sessions/s1/messages")
	// lastByPath 命中最后一次 messages 是 LEAK_TOKEN（400），改为查具体 body 的 turnKey=tk-9 记录。
	foundPM := false
	for _, q := range allReqs {
		if q.Path == "/api/sessions/s1/messages" && q.Body["turnKey"] == "tk-9" {
			foundPM = true
			if q.Method != http.MethodPost || q.Body["content"] != "你好 webapp" || q.Body["role"] != "user" || q.Body["chatMode"] != "remote" {
				t.Errorf("webapp PostMessage body mismatch: %v", q.Body)
			}
		}
	}
	if !foundPM || pmRec.Path == "" {
		t.Fatal("webapp PostMessage request not found")
	}

	permRec, ok := rec.lastByPath("/api/sessions/s1/remote/permission")
	if !ok || permRec.Body["id"] != "perm_2" || permRec.Body["allow"] != false {
		t.Fatalf("webapp Approve body mismatch: %v", permRec.Body)
	}
	if _, hasMsg := permRec.Body["message"]; hasMsg {
		t.Errorf("empty Approve message should be omitted: %v", permRec.Body)
	}

	ansRec, _ := rec.lastByPath("/api/sessions/s1/remote/answer")
	if ansArr, ok := ansRec.Body["answers"].([]any); !ok || len(ansArr) != 1 {
		t.Fatalf("Answer body answers not array: %T %v", ansRec.Body["answers"], ansRec.Body["answers"])
	}

	intRec, _ := rec.lastByPath("/api/sessions/s1/remote/interrupt")
	if intRec.Body["mode"] != "interrupt-and-send" {
		t.Fatalf("webapp Interrupt body = %v", intRec.Body)
	}

	if sharedHC.Timeout != 7*time.Second {
		t.Fatalf("opts.HTTPClient.Timeout was mutated: %v", sharedHC.Timeout)
	}

	logMu.Lock()
	for _, l := range logs {
		if strings.Contains(l, token) {
			t.Errorf("Logf leaked token: %s", l)
		}
	}
	logMu.Unlock()

	_ = resyncCh
}

func TestWP7RemoteRCClientClaudeGoRoutesAndBodies(t *testing.T) {
	const token = "cg-rc-token-xyz"
	rec := &wp7ReqRecorder{}
	reseedCh := make(chan map[string]any, 2)
	sseOnce := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bm := wp7ReadBodyMap(r)
		rec.add(wp7ReqRec{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Header: r.Header.Clone(), Body: bm})
		switch r.URL.Path {
		case "/api/sessions/s2/rc/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "event: rc_gap\ndata: {\"type\":\"rc_gap\",\"stale\":true,\"missing\":4}\n\n")
			w.(http.Flusher).Flush()
			select {
			case sseOnce <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		case "/api/sessions/s2/rc/state":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"sessionId":"s2","phase":"idle"}`)
		case "/api/sessions/s2/rc/messages":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(202)
			_, _ = io.WriteString(w, `{"itemId":"it_1","queued":true}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, `{"ok":true}`)
		}
	}))
	t.Cleanup(srv.Close)

	c := NewRemoteRCClient(RemoteRCClientOptions{
		BaseURL:       srv.URL,
		SessionID:     "s2",
		Token:         token,
		AuthMode:      "claude-go",
		OnStateReseed: func(st map[string]any) { reseedCh <- st },
	})
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	select {
	case st := <-reseedCh:
		if st["phase"] != "idle" {
			t.Fatalf("OnStateReseed map = %v", st)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting OnStateReseed from /rc/state")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := c.PostMessage(ctx, "直连文本", "tk_cg"); err != nil {
		t.Fatal(err)
	}
	if err := c.Approve(ctx, "p9", false, "deny msg"); err != nil {
		t.Fatal(err)
	}
	if err := c.Answer(ctx, "q9", json.RawMessage(`[{"q":"a"}]`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Interrupt(ctx, "control"); err != nil {
		t.Fatal(err)
	}

	msgRec, ok := rec.lastByPath("/api/sessions/s2/rc/messages")
	if !ok || msgRec.Method != http.MethodPost || msgRec.Body["text"] != "直连文本" || msgRec.Body["turnKey"] != "tk_cg" {
		t.Fatalf("/rc/messages body = %v", msgRec.Body)
	}
	if _, hasContent := msgRec.Body["content"]; hasContent {
		t.Errorf("claude-go PostMessage should use text not content: %v", msgRec.Body)
	}
	permRec, ok := rec.lastByPath("/api/sessions/s2/rc/permission")
	if !ok || permRec.Body["id"] != "p9" || permRec.Body["allow"] != false || permRec.Body["message"] != "deny msg" {
		t.Fatalf("/rc/permission body = %v", permRec.Body)
	}
	ansRec, ok := rec.lastByPath("/api/sessions/s2/rc/answer")
	if !ok {
		t.Fatal("/rc/answer not called")
	}
	if _, ok := ansRec.Body["answers"].([]any); !ok {
		t.Fatalf("/rc/answer answers not array: %v", ansRec.Body)
	}
	intRec, ok := rec.lastByPath("/api/sessions/s2/rc/interrupt")
	if !ok || intRec.Body["mode"] != "control" {
		t.Fatalf("/rc/interrupt body = %v", intRec.Body)
	}
	if rec.countPath("/api/sessions/s2/rc/state") < 1 {
		t.Fatal("/rc/state not requested on stale rc_gap")
	}
	_ = sseOnce
}

func TestWP7RemoteRCClientOfficialRoutesAndBodies(t *testing.T) {
	rec := &wp7ReqRecorder{}
	sseHit := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bm := wp7ReadBodyMap(r)
		rec.add(wp7ReqRec{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Header: r.Header.Clone(), Body: bm})
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events/stream") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("anthropic-version", "2023-06-01")
			w.WriteHeader(200)
			fl := w.(http.Flusher)
			fl.Flush()
			select {
			case sseHit <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)

	c := NewRemoteRCClient(RemoteRCClientOptions{BaseURL: srv.URL, SessionID: "off1", Token: "off-tok", AuthMode: "official"})
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case <-sseHit:
	case <-time.After(2 * time.Second):
		t.Fatal("official SSE endpoint not hit")
	}

	ctx := context.Background()
	if _, err := c.PostMessage(ctx, "official msg", "tk_off"); err != nil {
		t.Fatal(err)
	}
	if err := c.Approve(ctx, "req_a", true, "fine"); err != nil {
		t.Fatal(err)
	}
	if err := c.Approve(ctx, "req_d", false, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.Answer(ctx, "req_q", json.RawMessage(`{"answers":[1,2]}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Interrupt(ctx, ""); err != nil {
		t.Fatal(err)
	}

	sseRec, ok := rec.lastByPath("/v1/code/sessions/off1/events/stream")
	if !ok {
		t.Fatal("official SSE URL path mismatch")
	}
	if sseRec.Header.Get("anthropic-version") != "2023-06-01" || sseRec.Header.Get("Accept") != "text/event-stream" || sseRec.Header.Get("Authorization") != "Bearer off-tok" {
		t.Fatalf("official SSE headers: %v", sseRec.Header)
	}
	evPath := "/v1/code/sessions/off1/events"
	if rec.countPath(evPath) != 5 {
		t.Fatalf("official POST /events count = %d want 5", rec.countPath(evPath))
	}
	recs := rec.snapshot()
	for _, q := range recs {
		if q.Method == http.MethodPost && q.Path == evPath {
			payload, ok := q.Body["payload"].(map[string]any)
			if !ok {
				t.Fatalf("official POST missing payload: %v", q.Body)
			}
			switch q.Body["event_type"] {
			case "client_event":
				if payload["type"] != "client_event" || payload["subtype"] != "user_message" || payload["text"] != "official msg" || payload["turnKey"] != "tk_off" {
					t.Errorf("official client_event payload = %v", payload)
				}
			case "control_response":
				if payload["type"] != "control_response" {
					t.Errorf("official control_response type = %v", payload["type"])
				}
				switch payload["subtype"] {
				case "permission":
					if payload["request_id"] != "req_a" && payload["request_id"] != "req_d" {
						t.Errorf("approve request_id = %v", payload)
					}
					if payload["request_id"] == "req_a" && payload["behavior"] != "allow" {
						t.Errorf("approve behavior = %v", payload)
					}
					if payload["request_id"] == "req_d" && payload["behavior"] != "deny" {
						t.Errorf("approve deny behavior = %v", payload)
					}
				case "question":
					if payload["request_id"] != "req_q" {
						t.Errorf("answer request_id = %v", payload)
					}
					if _, ok := payload["answers"].([]any); !ok {
						t.Errorf("answer answers not array: %v", payload)
					}
				case "interrupt":
					if payload["mode"] != "stop" {
						t.Errorf("interrupt mode = %v", payload)
					}
				default:
					t.Errorf("unexpected control_response subtype: %v", payload)
				}
			}
		}
	}
}

func TestWP7RemoteRCClientReconnectDedupCursorAndStale(t *testing.T) {
	var mu sync.Mutex
	var sseTimes []time.Time
	var sseLastIDs []string
	var stateHits int32
	closeConn2 := make(chan struct{})
	framesMu := make(chan map[string]any, 64)
	reseedCh := make(chan map[string]any, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sessions/s1/remote/events":
			mu.Lock()
			n := len(sseTimes) + 1
			sseTimes = append(sseTimes, time.Now())
			sseLastIDs = append(sseLastIDs, r.Header.Get("Last-Event-ID"))
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			fl := w.(http.Flusher)
			switch n {
			case 1:
				_, _ = io.WriteString(w, "id: 1\nevent: text_delta\ndata: {\"seq\":1,\"msg\":{\"type\":\"text_delta\",\"text\":\"a\"}}\n\n")
				_, _ = io.WriteString(w, "id: 2\nevent: text_delta\ndata: {\"seq\":2,\"msg\":{\"type\":\"text_delta\",\"text\":\"b\"}}\n\n")
				fl.Flush()
				time.Sleep(40 * time.Millisecond)
				// 主动关闭连接触发客户端重连。
			case 2:
				// 重连服务端多推了 id:2 重复帧 + 新 id:3。
				_, _ = io.WriteString(w, "id: 2\nevent: text_delta\ndata: {\"seq\":2,\"msg\":{\"type\":\"text_delta\",\"text\":\"b\"}}\n\n")
				_, _ = io.WriteString(w, "id: 3\nevent: text_delta\ndata: {\"seq\":3,\"msg\":{\"type\":\"text_delta\",\"text\":\"c\"}}\n\n")
				// 合成 rc_gap{stale:true} 无 id: 行。
				_, _ = io.WriteString(w, "event: rc_gap\ndata: {\"type\":\"rc_gap\",\"stale\":true,\"missing\":3}\n\n")
				fl.Flush()
				select {
				case <-closeConn2:
					return
				case <-r.Context().Done():
					return
				}
			default:
				_, _ = io.WriteString(w, "id: 4\nevent: text_delta\ndata: {\"seq\":4,\"msg\":{\"type\":\"text_delta\",\"text\":\"d\"}}\n\n")
				fl.Flush()
				<-r.Context().Done()
			}
		case "/api/sessions/s1/remote/state":
			atomic.AddInt32(&stateHits, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"phase":"interrupted","seq":3}`)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)

	c := NewRemoteRCClient(RemoteRCClientOptions{
		BaseURL:   srv.URL,
		SessionID: "s1",
		AuthMode:  "webapp",
		OnFrame:   func(ev map[string]any) { framesMu <- ev },
		OnStateReseed: func(st map[string]any) {
			select {
			case reseedCh <- st:
			default:
			}
		},
	})
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	var received []map[string]any
	// 先收够 seq 1,2,3 与 rc_gap 的回调。
	wp7WaitFor(t, 3*time.Second, func() bool {
		for {
			select {
			case ev := <-framesMu:
				received = append(received, ev)
			default:
				texts := 0
				for _, r := range received {
					if r["type"] == "text_delta" {
						texts++
					}
				}
				return texts >= 3 && atomic.LoadInt32(&stateHits) >= 1
			}
		}
	})
	// 再排空当前 channel 里的残留帧，确认重复 id:2 未投递。
	time.Sleep(100 * time.Millisecond)
	for {
		select {
		case ev := <-framesMu:
			received = append(received, ev)
		default:
			goto drained1
		}
	}

drained1:
	var texts []string
	sawStaleGapInFrame := false
	for _, ev := range received {
		if ev["type"] == "text_delta" {
			texts = append(texts, fmt.Sprint(ev["text"]))
		}
		if ev["type"] == "rc_gap" {
			if b, _ := ev["stale"].(bool); b {
				sawStaleGapInFrame = true
			}
		}
	}
	if strings.Join(texts, ",") != "a,b,c" {
		t.Fatalf("OnFrame text_delta texts = %v want [a b c] (dedup failed?)", texts)
	}
	if !sawStaleGapInFrame {
		t.Fatal("stale rc_gap not delivered to OnFrame")
	}
	select {
	case st := <-reseedCh:
		if st["phase"] != "interrupted" {
			t.Fatalf("OnStateReseed payload = %v", st)
		}
	default:
		t.Fatal("OnStateReseed not called")
	}
	if got := c.LastSequenceNum(); got != 3 {
		t.Fatalf("LastSequenceNum after stale rc_gap = %d want 3", got)
	}

	mu.Lock()
	if len(sseTimes) < 2 {
		mu.Unlock()
		t.Fatal("fewer than 2 SSE requests")
	}
	dt12 := sseTimes[1].Sub(sseTimes[0])
	lastID2 := sseLastIDs[1]
	mu.Unlock()
	if dt12 < 100*time.Millisecond || dt12 > 2500*time.Millisecond {
		t.Fatalf("reconnect interval = %s, want 100ms..2.5s", dt12)
	}
	if lastID2 != "2" {
		t.Fatalf("2nd SSE Last-Event-ID = %q want \"2\"", lastID2)
	}

	// 触发第二次断开（此前收到过 rc_gap 合成帧）：重连游标应仍为 3。
	tTrigger := time.Now()
	close(closeConn2)
	wp7WaitFor(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(sseTimes) >= 3
	})
	mu.Lock()
	t3 := sseTimes[2]
	lastID3 := sseLastIDs[2]
	mu.Unlock()
	if d := t3.Sub(tTrigger); d < 100*time.Millisecond || d > 2500*time.Millisecond {
		t.Fatalf("reconnect 3 after synthetic gap took %s, want 100ms..2.5s", d)
	}
	if lastID3 != "3" {
		t.Fatalf("3rd SSE Last-Event-ID = %q want \"3\" (synthetic frame polluted cursor)", lastID3)
	}
	wp7WaitFor(t, 2*time.Second, func() bool { return c.LastSequenceNum() == 4 })
	_ = c.Close()
}

func TestWP7RemoteRCClientSeqJumpGapAndInitialAfter(t *testing.T) {
	t.Run("jump-gap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "id: 5\ndata: {\"seq\":5,\"msg\":{\"type\":\"text_delta\",\"text\":\"five\"}}\n\n")
			_, _ = io.WriteString(w, "id: 9\ndata: {\"seq\":9,\"msg\":{\"type\":\"text_delta\",\"text\":\"nine\"}}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		defer srv.Close()

		ch := make(chan map[string]any, 32)
		c := NewRemoteRCClient(RemoteRCClientOptions{
			BaseURL:   srv.URL,
			SessionID: "jg",
			AuthMode:  "claude-go",
			OnFrame:   func(ev map[string]any) { ch <- ev },
		})
		_ = c.Start(context.Background())
		defer c.Close()

		var got []map[string]any
		for len(got) < 3 {
			select {
			case ev := <-ch:
				got = append(got, ev)
			case <-time.After(3 * time.Second):
				t.Fatalf("timeout waiting jump-gap frames: %v", got)
			}
		}
		// 顺序：five (seq5) → 本地合成 rc_gap{from:6,to:8,missing:3} → nine (seq9)。
		if got[0]["text"] != "five" || got[1]["type"] != "rc_gap" || got[2]["text"] != "nine" {
			t.Fatalf("unexpected order: %v", got)
		}
		if wp7Uint(got[1]["missing"]) != 3 || wp7Uint(got[1]["from"]) != 6 || wp7Uint(got[1]["to"]) != 8 {
			t.Fatalf("synthetic gap fields = %v", got[1])
		}
		if c.LastSequenceNum() != 9 {
			t.Fatalf("LastSequenceNum=%d want 9", c.LastSequenceNum())
		}
	})

	t.Run("initial-after-cursor-preserved", func(t *testing.T) {
		type connInfo struct{ lastID, queryFrom string }
		var mu sync.Mutex
		var conns []connInfo

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			idx := len(conns) + 1
			conns = append(conns, connInfo{lastID: r.Header.Get("Last-Event-ID"), queryFrom: r.URL.Query().Get("from_sequence_num")})
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			fl := w.(http.Flusher)
			if idx == 2 {
				b, _ := json.Marshal(EncodeOfficialEnvelope(50, map[string]any{"type": "text_delta", "text": "s50"}))
				_, _ = fmt.Fprintf(w, "id: 50\nevent: client_event\ndata: %s\n\n", b)
			}
			fl.Flush()
			if idx >= 3 {
				<-r.Context().Done()
			}
		}))
		defer srv.Close()

		after := uint64(42)
		c := NewRemoteRCClient(RemoteRCClientOptions{BaseURL: srv.URL, SessionID: "oa", AuthMode: "official", After: &after})
		_ = c.Start(context.Background())
		defer c.Close()
		wp7WaitFor(t, 4*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(conns) >= 3 && c.LastSequenceNum() >= 50
		})
		mu.Lock()
		defer mu.Unlock()
		if conns[0].lastID != "42" || conns[0].queryFrom != "42" {
			t.Fatalf("conn1 cursor = %+v want 42", conns[0])
		}
		// conn2 未收到主帧前 lastSeq==0 仍沿用 *After（conn2 内部已发 seq50 但 header 在建立时已算好，也是 42）。
		if conns[1].lastID != "42" || conns[1].queryFrom != "42" {
			t.Fatalf("conn2 cursor = %+v want 42", conns[1])
		}
		if conns[2].lastID != "50" || conns[2].queryFrom != "50" {
			t.Fatalf("conn3 cursor = %+v want 50", conns[2])
		}
	})
}

func TestWP7RemoteRCClientBackoffCap(t *testing.T) {
	var mu sync.Mutex
	var times []time.Time

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 1350*time.Millisecond)
	defer cancel()
	c := NewRemoteRCClient(RemoteRCClientOptions{BaseURL: srv.URL, SessionID: "bo", Token: "secret-token", AuthMode: "webapp"})
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
	_ = c.Close()

	mu.Lock()
	n := len(times)
	ts := append([]time.Time(nil), times...)
	mu.Unlock()
	if n < 3 || n > 10 {
		t.Fatalf("401 backoff request count = %d, want 3..10 (no tight loop, backoff works)", n)
	}
	intervals := make([]time.Duration, 0, n-1)
	for i := 1; i < n; i++ {
		d := ts[i].Sub(ts[i-1])
		intervals = append(intervals, d)
		if d < 120*time.Millisecond || d > 2200*time.Millisecond {
			t.Fatalf("backoff interval[%d] = %s out of [120ms,2.2s]", i-1, d)
		}
	}
	// 指数增长：第二个间隔应明显大于第一个（200ms → 400ms）。
	if len(intervals) >= 2 && intervals[1] < intervals[0]*3/2 {
		t.Fatalf("backoff did not grow exponentially: %v", intervals)
	}
}

func TestWP7RemoteRCClientPseudoResultLocalBusAndClose(t *testing.T) {
	fb := &wp7FakeBus{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "id: 1\ndata: {\"seq\":1,\"msg\":{\"type\":\"turn_start\",\"turnId\":\"t1\"}}\n\n")
		// 伪 result：num_turns=0, is_error=false, result 空白 → 过滤。
		_, _ = io.WriteString(w, "id: 2\ndata: {\"seq\":2,\"msg\":{\"type\":\"result\",\"num_turns\":0,\"is_error\":false,\"result\":\"   \"}}\n\n")
		// 真 result → 投递。
		_, _ = io.WriteString(w, "id: 3\ndata: {\"seq\":3,\"msg\":{\"type\":\"result\",\"num_turns\":2,\"is_error\":false,\"result\":\"ok\"}}\n\n")
		// 合成 rc_gap（无 id）→ PublishSynthetic 而非 Publish。
		_, _ = io.WriteString(w, "event: rc_gap\ndata: {\"type\":\"rc_gap\",\"from\":5,\"to\":6,\"missing\":2}\n\n")
		fl.Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	onFrameCh := make(chan map[string]any, 32)
	c := NewRemoteRCClient(RemoteRCClientOptions{
		BaseURL:   srv.URL,
		SessionID: "s",
		LocalBus:  fb,
		OnFrame:   func(ev map[string]any) { onFrameCh <- ev },
	})
	_ = c.Start(context.Background())
	defer c.Close()

	var frames []map[string]any
	for len(frames) < 3 {
		select {
		case ev := <-onFrameCh:
			frames = append(frames, ev)
		case <-time.After(2 * time.Second):
			t.Fatalf("timeout waiting 3 OnFrame events, got %v", frames)
		}
	}
	// frames 应为 turn_start, result(真), rc_gap。
	if frames[0]["type"] != "turn_start" || frames[1]["type"] != "result" || frames[1]["result"] != "ok" || frames[2]["type"] != "rc_gap" {
		t.Fatalf("OnFrame sequence = %v", frames)
	}
	if frames[0]["seq"] != uint64(1) {
		t.Errorf("webapp/claude-go OnFrame should carry outer seq: %v", frames[0])
	}

	fb.mu.Lock()
	pubLen := len(fb.publishes)
	synLen := len(fb.synthetics)
	pubs := append([]wp7FakeBusCall(nil), fb.publishes...)
	syns := append([]wp7FakeBusCall(nil), fb.synthetics...)
	fb.mu.Unlock()
	if pubLen != 2 {
		t.Fatalf("LocalBus.Publish count = %d want 2 (pseudo result & synthetic excluded): %v", pubLen, pubs)
	}
	if synLen != 1 || syns[0].typ != "rc_gap" {
		t.Fatalf("LocalBus.PublishSynthetic calls = %v want 1 rc_gap", syns)
	}
	if _, hasType := syns[0].fields["type"]; hasType {
		t.Errorf("PublishSynthetic fields should omit type key: %v", syns[0].fields)
	}

	// Close 幂等且快速，Close 后回调计数不再增长。
	_ = c.Close()
	cBefore := 0
	fb.mu.Lock()
	cBefore = len(fb.publishes)
	fb.mu.Unlock()
	t0 := time.Now()
	_ = c.Close()
	_ = c.Close()
	if d := time.Since(t0); d > 500*time.Millisecond {
		t.Fatalf("idempotent Close took %s", d)
	}
	time.Sleep(80 * time.Millisecond)
	fb.mu.Lock()
	after := len(fb.publishes)
	fb.mu.Unlock()
	if after != cBefore {
		t.Fatalf("LocalBus.Publish continued after Close: %d -> %d", cBefore, after)
	}
}

func TestWP7RemoteRCClientCloseStopsContinuousStreamAndSeenPrune(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		// 一次推 1105 帧，验证 seen 裁剪与去重不丢帧。
		for i := 1; i <= 1105; i++ {
			_, _ = fmt.Fprintf(w, "id: %d\ndata: {\"seq\":%d,\"msg\":{\"type\":\"text_delta\",\"text\":\"v\"}}\n\n", i, i)
		}
		fl.Flush()
		// 继续周期性推送新帧。
		tk := time.NewTicker(15 * time.Millisecond)
		defer tk.Stop()
		seq := 1105
		for {
			select {
			case <-r.Context().Done():
				return
			case <-tk.C:
				seq++
				_, _ = fmt.Fprintf(w, "id: %d\ndata: {\"seq\":%d,\"msg\":{\"type\":\"text_delta\",\"text\":\"live\"}}\n\n", seq, seq)
				fl.Flush()
			}
		}
	}))
	defer srv.Close()

	var cnt atomic.Int64
	c := NewRemoteRCClient(RemoteRCClientOptions{
		BaseURL:   srv.URL,
		SessionID: "sp",
		OnFrame:   func(ev map[string]any) { cnt.Add(1) },
	})
	defer func() { _ = c.Close() }()
	t0 := time.Now()
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if time.Since(t0) > 50*time.Millisecond {
		t.Fatal("Start exceeded 50ms")
	}
	wp7WaitFor(t, 3*time.Second, func() bool { return c.LastSequenceNum() >= 1105 && cnt.Load() > 1120 })

	c.mu.Lock()
	seenLen := len(c.seen)
	_, hasLast := c.seen[c.lastSeq]
	c.mu.Unlock()
	// seen 超过 1000 才触发裁剪到 lastSeq-200，稳态 len 在 ~201..1000 区间。
	if seenLen > 1000 || !hasLast {
		t.Fatalf("seen set pruning invariant broken: len=%d hasLast=%v lastSeq=%d", seenLen, hasLast, c.LastSequenceNum())
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	// 显式在断言前关闭 server（s.Cleanup 兜底）。
	srv.Close()
	c1 := cnt.Load()
	time.Sleep(80 * time.Millisecond)
	c2 := cnt.Load()
	if c2 != c1 {
		t.Fatalf("OnFrame continued after Close: %d -> %d", c1, c2)
	}
}

type wp7FakeBusCall struct {
	typ    string
	fields map[string]any
}

type wp7FakeBus struct {
	mu         sync.Mutex
	publishes  []wp7FakeBusCall
	synthetics []wp7FakeBusCall
}

func (b *wp7FakeBus) Publish(msgType string, fields map[string]any) (Frame, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := map[string]any{}
	for k, v := range fields {
		cp[k] = v
	}
	b.publishes = append(b.publishes, wp7FakeBusCall{typ: msgType, fields: cp})
	return NewMsgFrame(uint64(len(b.publishes)), msgType, cp, time.Now()), nil
}

func (b *wp7FakeBus) PublishSynthetic(msgType string, fields map[string]any) Frame {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := map[string]any{}
	for k, v := range fields {
		cp[k] = v
	}
	b.synthetics = append(b.synthetics, wp7FakeBusCall{typ: msgType, fields: cp})
	return NewSyntheticFrame(msgType, cp)
}

func (b *wp7FakeBus) Seq() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return uint64(len(b.publishes))
}

func (b *wp7FakeBus) Subscribe(after *uint64, bufSize int) (<-chan Frame, func()) {
	ch := make(chan Frame)
	close(ch)
	return ch, func() {}
}

func (b *wp7FakeBus) Close() error { return nil }

var _ Bus = (*wp7FakeBus)(nil)
