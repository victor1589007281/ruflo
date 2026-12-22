package remotecontrol

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type wp7SSEEvent struct {
	ID    string
	HasID bool
	Event string
	Data  string
}

func wp7StartSSEReader(t *testing.T, body io.ReadCloser) <-chan wp7SSEEvent {
	t.Helper()
	stop := make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		_ = body.Close()
	})
	out := make(chan wp7SSEEvent, 256)
	go func() {
		defer close(out)
		br := bufio.NewReader(body)
		var cur wp7SSEEvent
		var dataLines []string
		dispatch := func() {
			if len(dataLines) == 0 {
				cur = wp7SSEEvent{}
				return
			}
			cur.Data = strings.Join(dataLines, "\n")
			dataLines = nil
			select {
			case out <- cur:
			case <-stop:
			}
			cur = wp7SSEEvent{}
		}
		for {
			line, err := br.ReadString('\n')
			s := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
			if s == "" {
				if err == nil || len(dataLines) > 0 {
					dispatch()
				}
			} else if !strings.HasPrefix(s, ":") {
				field, val := s, ""
				if idx := strings.IndexByte(s, ':'); idx >= 0 {
					field = s[:idx]
					val = s[idx+1:]
					if strings.HasPrefix(val, " ") {
						val = val[1:]
					}
				}
				switch field {
				case "id":
					cur.ID = val
					cur.HasID = true
				case "event":
					cur.Event = val
				case "data":
					dataLines = append(dataLines, val)
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return out
}

func wp7NextSSE(t *testing.T, ch <-chan wp7SSEEvent, timeout time.Duration) (wp7SSEEvent, bool) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case ev, ok := <-ch:
		return ev, ok
	case <-timer.C:
		return wp7SSEEvent{}, false
	}
}

func wp7OpenOfficialSSE(t *testing.T, client *http.Client, rawURL string, headers map[string]string) (*http.Response, <-chan wp7SSEEvent) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		t.Fatalf("GET %s status=%d body=%s", rawURL, resp.StatusCode, string(b))
	}
	ch := wp7StartSSEReader(t, resp.Body)
	return resp, ch
}

func wp7BridgeFirst(t *testing.T, ch <-chan wp7SSEEvent, sid string) map[string]any {
	t.Helper()
	ev, ok := wp7NextSSE(t, ch, 3*time.Second)
	if !ok {
		t.Fatal("timeout waiting for bridge-session event")
	}
	if ev.Event != "bridge-session" || ev.HasID {
		t.Fatalf("first SSE event must be bridge-session without id:, got %+v", ev)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(ev.Data), &m); err != nil {
		t.Fatalf("bridge-session data JSON: %v", err)
	}
	if m["type"] != "bridge-session" || m["sessionId"] != sid {
		t.Fatalf("bridge-session type/sessionId mismatch: %v", m)
	}
	for _, k := range []string{"bridgeSessionId", "sessionGroupingId"} {
		if s, _ := m[k].(string); s == "" {
			t.Fatalf("bridge-session missing %s: %v", k, m)
		}
	}
	if _, ok := m["lastSequenceNum"]; !ok {
		t.Fatalf("bridge-session missing lastSequenceNum: %v", m)
	}
	if kinds, ok := m["declaredDialogKinds"].([]any); !ok || len(kinds) == 0 {
		t.Fatalf("bridge-session declaredDialogKinds invalid: %v", m)
	}
	return m
}

func wp7Uint(v any) uint64 {
	n, ok := officialUint64FromAny(v)
	if !ok {
		return 0
	}
	return n
}

func TestWP7OfficialStreamSSEEndToEnd(t *testing.T) {
	const sid = "wp7stream-e2e"
	store, err := NewStateStore(t.TempDir(), sid)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	bus, err := NewSessionBus(store, BusOptions{})
	if err != nil {
		t.Fatalf("NewSessionBus: %v", err)
	}
	defer bus.Close()

	prevSrc := officialGetStreamSource()
	t.Cleanup(func() { SetOfficialStreamSource(prevSrc) })
	SetOfficialStreamSource(func(id string) (Bus, Store, bool) {
		if id != sid {
			return nil, nil, false
		}
		return bus, store, true
	})

	if lookupOfficialStreamHandler() == nil {
		t.Fatal("OfficialStreamHandler not registered in init()")
	}

	srv := httptest.NewServer(NewOfficialEnvelopeHandler())
	t.Cleanup(srv.Close)
	hc := &http.Client{Timeout: 0}

	// 404 for unknown session / source off, 405 for non-GET.
	respNF, err := http.Get(srv.URL + "/v1/code/sessions/does-not-exist/events/stream")
	if err != nil {
		t.Fatal(err)
	}
	_ = respNF.Body.Close()
	if respNF.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown session status=%d want 404", respNF.StatusCode)
	}
	respPost, err := http.Post(srv.URL+"/v1/code/sessions/"+sid+"/events/stream", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = respPost.Body.Close()
	if respPost.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d want 405", respPost.StatusCode)
	}

	// 首发 bridge-session 字段齐全。
	resp1, ch1 := wp7OpenOfficialSSE(t, hc, srv.URL+"/v1/code/sessions/"+sid+"/events/stream", nil)
	t.Cleanup(func() { _ = resp1.Body.Close() })
	if got := resp1.Header.Get("anthropic-version"); got != "2023-06-01" {
		t.Fatalf("anthropic-version header = %q", got)
	}
	if ct := resp1.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}
	rec1 := wp7BridgeFirst(t, ch1, sid)
	bridgeID := rec1["bridgeSessionId"].(string)
	groupID := rec1["sessionGroupingId"].(string)

	// 发布 3 帧 + 合成 rc_gap + 再 1 帧。
	for i, typ := range []string{"turn_start", "text_delta", "text_delta"} {
		if _, err := bus.Publish(typ, map[string]any{"turnId": "t1", "text": fmt.Sprintf("m%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	bus.PublishSynthetic("rc_gap", map[string]any{"from": 3, "to": 3, "missing": 1})
	if _, err := bus.Publish("permission_resolved", map[string]any{"id": "p1", "allow": true}); err != nil {
		t.Fatal(err)
	}

	var gotSeqs []uint64
	sawGap := false
	for len(gotSeqs) < 4 || !sawGap {
		ev, ok := wp7NextSSE(t, ch1, 3*time.Second)
		if !ok {
			t.Fatalf("timeout reading frames, got seqs=%v gap=%v", gotSeqs, sawGap)
		}
		if ev.Event == "bridge-session" {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(ev.Data), &data); err != nil {
			t.Fatalf("frame data JSON: %v", err)
		}
		if data["type"] == "rc_gap" {
			sawGap = true
			if ev.HasID {
				t.Errorf("synthetic rc_gap must NOT carry id: line: %+v", ev)
			}
			if _, hasSeqNum := data["sequence_num"]; hasSeqNum {
				t.Errorf("synthetic rc_gap must NOT carry sequence_num: %v", data)
			}
			continue
		}
		// 普通信封帧：id == sequence_num，含 event_type/sequence_num/payload.type。
		seq := wp7Uint(data["sequence_num"])
		if !ev.HasID || ev.ID != strconv.FormatUint(seq, 10) {
			t.Fatalf("id line (%v %q) != sequence_num %d", ev.HasID, ev.ID, seq)
		}
		if data["event_type"] == nil || data["payload"] == nil {
			t.Fatalf("envelope missing event_type/payload: %v", data)
		}
		p := data["payload"].(map[string]any)
		if p["type"] == nil {
			t.Fatalf("envelope missing payload.type: %v", data)
		}
		gotSeqs = append(gotSeqs, seq)
	}
	if !reflect.DeepEqual(gotSeqs, []uint64{1, 2, 3, 4}) {
		t.Fatalf("gotSeqs=%v want [1 2 3 4]", gotSeqs)
	}
	_ = resp1.Body.Close()

	// 带 Last-Event-ID 重连 → 只重放 seq > Last-Event-ID。
	_, ch2 := wp7OpenOfficialSSE(t, hc, srv.URL+"/v1/code/sessions/"+sid+"/events/stream", map[string]string{"Last-Event-ID": "2"})
	wp7BridgeFirst(t, ch2, sid)
	for _, wantSeq := range []uint64{3, 4} {
		ev, ok := wp7NextSSE(t, ch2, 3*time.Second)
		if !ok {
			t.Fatalf("timeout replaying seq %d", wantSeq)
		}
		var env map[string]any
		_ = json.Unmarshal([]byte(ev.Data), &env)
		if wp7Uint(env["sequence_num"]) != wantSeq {
			t.Fatalf("replay got seq=%d want %d", wp7Uint(env["sequence_num"]), wantSeq)
		}
	}
	// 从第二个连接的监听里接着收后续新帧，测未知 canonical type 透传与 Contract 计数。
	go func() {
		// 等订阅稳定后发布未知类型帧。
		time.Sleep(50 * time.Millisecond)
		_, _ = bus.Publish("custom_secret_kind_x", map[string]any{
			"secretPayloadField": "TOP_SECRET_VALUE_SHOULD_NOT_SAMPLE",
			"note":               "hello",
		})
	}()
	var foundUnknown bool
	deadline := time.After(3 * time.Second)
	for !foundUnknown {
		select {
		case ev, ok := <-ch2:
			if !ok {
				t.Fatal("stream ch2 closed before unknown frame")
			}
			var env map[string]any
			if json.Unmarshal([]byte(ev.Data), &env) != nil {
				continue
			}
			p, _ := env["payload"].(map[string]any)
			if p != nil && p["subtype"] == "custom_secret_kind_x" {
				foundUnknown = true
				// 用 DecodeOfficialEnvelope 解码还原原始未知 canonical msg。
				_, decoded, _, derr := DecodeOfficialEnvelope(env)
				if derr != nil || decoded["type"] != "custom_secret_kind_x" || decoded["note"] != "hello" {
					t.Fatalf("decoded unknown canonical frame mismatch: %v err=%v", decoded, derr)
				}
			}
		case <-deadline:
			t.Fatal("timeout waiting for unknown canonical frame on stream")
		}
	}

	// store.Update 在 SSE Flush 后执行，轮询最多 2s 等待落盘。
	wp7WaitFor(t, 2*time.Second, func() bool {
		st, lerr := store.Load()
		return lerr == nil && st != nil && st.Contract.UnknownFrames >= 1
	})
	st, err := store.Load()
	if err != nil || st == nil {
		t.Fatalf("store.Load: %v", err)
	}
	if st.Contract.UnknownFrames < 1 || st.Contract.Kinds["custom_secret_kind_x"] < 1 {
		t.Fatalf("Contract.UnknownFrames/Kinds not incremented: %+v", st.Contract)
	}
	hasKindSample := false
	for _, s := range st.Contract.Samples {
		if s == "custom_secret_kind_x" {
			hasKindSample = true
		}
		if strings.Contains(s, "TOP_SECRET_VALUE_SHOULD_NOT_SAMPLE") {
			t.Fatalf("Contract.Samples leaked payload value: %q", s)
		}
	}
	if !hasKindSample {
		t.Fatalf("Contract.Samples missing type name: %v", st.Contract.Samples)
	}

	// sidecar 文件权限 0600，lastSequenceNum >= 5，且重开新 server（模拟重启）游标不回退。
	// 关闭所有流让 defer 持久化最终游标。
	for _, resp := range []*http.Response{resp1} {
		_ = resp.Body.Close()
	}
	// ch2 对应的 body 通过关闭 reader 的底层连接（cancel HTTP client 新连接）——直接用新 client 发起，
	// 先等待 ch2 持久化周期（<=250ms）触发并检查磁盘 sidecar。
	time.Sleep(350 * time.Millisecond)
	sidecarPath := filepath.Join(store.Dir(), sid+".bridge-session.json")
	b, err := os.ReadFile(sidecarPath)
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	fi, err := os.Stat(sidecarPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("sidecar perm = %v err=%v", fi, err)
	}
	var sidecarData map[string]any
	_ = json.Unmarshal(b, &sidecarData)
	if wp7Uint(sidecarData["lastSequenceNum"]) < 5 {
		t.Fatalf("sidecar lastSequenceNum=%v want >=5", sidecarData["lastSequenceNum"])
	}

	srv2 := httptest.NewServer(NewOfficialEnvelopeHandler())
	t.Cleanup(srv2.Close)
	respMeta, err := http.Get(srv2.URL + "/v1/code/sessions/" + sid)
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	_ = json.NewDecoder(respMeta.Body).Decode(&meta)
	_ = respMeta.Body.Close()
	if meta["type"] != "bridge-session" || meta["bridgeSessionId"] != bridgeID || meta["sessionGroupingId"] != groupID {
		t.Fatalf("bridge-session IDs not stable across servers: %v", meta)
	}
	if wp7Uint(meta["lastSequenceNum"]) < 5 {
		t.Fatalf("meta lastSequenceNum=%v want >=5", meta["lastSequenceNum"])
	}

	_, ch3 := wp7OpenOfficialSSE(t, hc, srv2.URL+"/v1/code/sessions/"+sid+"/events/stream", nil)
	rec3 := wp7BridgeFirst(t, ch3, sid)
	if wp7Uint(rec3["lastSequenceNum"]) < 5 {
		t.Fatalf("reconnect without Last-Event-ID regressed bridge-session lastSequenceNum: %v", rec3)
	}
}

func TestWP7OfficialStreamMaxConnections(t *testing.T) {
	const sid = "wp7stream-conns"
	store, err := NewStateStore(t.TempDir(), sid)
	if err != nil {
		t.Fatal(err)
	}
	bus, err := NewSessionBus(store, BusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	prevSrc := officialGetStreamSource()
	t.Cleanup(func() { SetOfficialStreamSource(prevSrc) })
	SetOfficialStreamSource(func(id string) (Bus, Store, bool) {
		if id != sid {
			return nil, nil, false
		}
		return bus, store, true
	})
	srv := httptest.NewServer(NewOfficialEnvelopeHandler())
	t.Cleanup(srv.Close)
	hc := &http.Client{Timeout: 0}

	resps := make([]*http.Response, 0, DefaultMaxSSEPerSession)
	for i := 0; i < DefaultMaxSSEPerSession; i++ {
		r, _ := wp7OpenOfficialSSE(t, hc, srv.URL+"/v1/code/sessions/"+sid+"/events/stream", nil)
		resps = append(resps, r)
	}
	defer func() {
		for _, r := range resps {
			if r != nil {
				_ = r.Body.Close()
			}
		}
	}()

	r9, err := http.Get(srv.URL + "/v1/code/sessions/" + sid + "/events/stream")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, r9.Body)
	_ = r9.Body.Close()
	if r9.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("9th concurrent connection status=%d want 429", r9.StatusCode)
	}
	for i, r := range resps {
		_ = r.Body.Close()
		resps[i] = nil
	}
	// 释放计数后应能再次连入（轮询最多 2s 等待 handler 退出减计数）。
	okReopen := false
	for i := 0; i < 40; i++ {
		time.Sleep(25 * time.Millisecond)
		rr, err := http.Get(srv.URL + "/v1/code/sessions/" + sid + "/events/stream")
		if err != nil {
			continue
		}
		_ = rr.Body.Close()
		if rr.StatusCode == http.StatusOK {
			okReopen = true
			break
		}
	}
	if !okReopen {
		t.Fatal("failed to reopen connection after closing all 8 streams")
	}
}

func TestWP7OfficialStreamWithRemoteRCClient(t *testing.T) {
	const sid = "wp7official-client"
	store, err := NewStateStore(t.TempDir(), sid)
	if err != nil {
		t.Fatal(err)
	}
	bus, err := NewSessionBus(store, BusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	prevSrc := officialGetStreamSource()
	t.Cleanup(func() { SetOfficialStreamSource(prevSrc) })
	SetOfficialStreamSource(func(id string) (Bus, Store, bool) {
		if id != sid {
			return nil, nil, false
		}
		return bus, store, true
	})

	// 在 handler 外层包一层以校验请求头并额外注入外部未知 payload.type 流。
	var hdrMu sync.Mutex
	var seenHeaders []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/custom-official/events/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("anthropic-version", "2023-06-01")
			w.WriteHeader(200)
			fl := w.(http.Flusher)
			_, _ = io.WriteString(w, "event: bridge-session\ndata: {\"type\":\"bridge-session\"}\n\n")
			fl.Flush()

			c1 := map[string]any{"type": "text_delta", "turnId": "t9", "text": "官方流"}
			c2 := map[string]any{"type": "permission_resolved", "id": "p9", "allow": true, "message": "ok"}
			b1, _ := json.Marshal(EncodeOfficialEnvelope(10, c1))
			b2, _ := json.Marshal(EncodeOfficialEnvelope(11, c2))
			_, _ = fmt.Fprintf(w, "id: 10\nevent: client_event\ndata: %s\n\n", b1)
			_, _ = fmt.Fprintf(w, "id: 11\nevent: control_response\ndata: %s\n\n", b2)
			// 外部未知 payload.type。
			unknown := map[string]any{
				"event_type":   "other_type",
				"sequence_num": 12,
				"payload": map[string]any{
					"type":   "brand_new_payload_type",
					"foo":    123,
					"nested": map[string]any{"a": true},
				},
			}
			bu, _ := json.Marshal(unknown)
			_, _ = fmt.Fprintf(w, "id: 12\nevent: other_type\ndata: %s\n\n", bu)
			// 外部 control_response（无 event 包装）。
			extCR := map[string]any{
				"event_type":   "control_response",
				"sequence_num": 13,
				"payload": map[string]any{
					"type":       "control_response",
					"request_id": "req_ext_99",
					"behavior":   "allow",
				},
			}
			bc, _ := json.Marshal(extCR)
			_, _ = fmt.Fprintf(w, "id: 13\nevent: control_response\ndata: %s\n\n", bc)
			fl.Flush()
			<-r.Context().Done()
			return
		}
		hdrMu.Lock()
		seenHeaders = append(seenHeaders, r.Header.Clone())
		hdrMu.Unlock()
		NewOfficialEnvelopeHandler().ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	// 1) 连本包 ServeOfficialStream 验证完整闭环与游标推进（After=0 确保已发布帧也能回放）。
	busClientFrames := make(chan map[string]any, 16)
	after0 := uint64(0)
	cBus := NewRemoteRCClient(RemoteRCClientOptions{
		BaseURL:   srv.URL,
		SessionID: sid,
		Token:     "official-test-token",
		AuthMode:  "official",
		After:     &after0,
		OnFrame:   func(ev map[string]any) { busClientFrames <- ev },
	})
	if err := cBus.Start(nil); err != nil {
		t.Fatal(err)
	}
	defer cBus.Close()

	m1 := map[string]any{"type": "text_delta", "turnId": "t1", "text": "hello official"}
	m2 := map[string]any{"type": "permission_resolved", "id": "p1", "allow": true}
	m3 := map[string]any{"type": "turn_done", "turnId": "t1", "status": "completed", "numTurns": 1, "text": "done"}
	if _, err := bus.Publish("text_delta", map[string]any{"turnId": "t1", "text": "hello official"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Publish("permission_resolved", map[string]any{"id": "p1", "allow": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Publish("turn_done", map[string]any{"turnId": "t1", "status": "completed", "numTurns": 1, "text": "done"}); err != nil {
		t.Fatal(err)
	}
	wantBus := []map[string]any{m1, m2, m3}
	gotBus := make([]map[string]any, 0, 3)
	for len(gotBus) < 3 {
		select {
		case ev := <-busClientFrames:
			if ev["type"] == "bridge-session" || ev["type"] == "rc_gap" {
				continue
			}
			gotBus = append(gotBus, ev)
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout waiting bus client frames, got %v", gotBus)
		}
	}
	for i := range wantBus {
		wantNorm := wp7JSONRoundtripMap(t, wantBus[i])
		if !reflect.DeepEqual(gotBus[i], wantNorm) {
			t.Fatalf("bus client frame %d = %v want %v", i, gotBus[i], wantNorm)
		}
	}
	if got := cBus.LastSequenceNum(); got != 3 {
		t.Fatalf("cBus LastSequenceNum=%d want 3", got)
	}
	_ = cBus.Close()

	hdrMu.Lock()
	if len(seenHeaders) == 0 || seenHeaders[0].Get("anthropic-version") != "2023-06-01" {
		t.Fatalf("missing anthropic-version on official client request: %+v", seenHeaders)
	}
	hdrMu.Unlock()

	// 2) 连自定义官方流：验证本包信封往返 + 未知 payload.type 透传计数 + 外部 control_response。
	frames := make(chan map[string]any, 16)
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	c2 := NewRemoteRCClient(RemoteRCClientOptions{
		BaseURL:   srv.URL,
		SessionID: sid,
		AuthMode:  "official",
		HTTPClient: &http.Client{
			Transport: wp7RewritePathTransport{base: transport, prefix: "/custom-official"},
		},
		OnFrame: func(ev map[string]any) { frames <- ev },
	})
	if err := c2.Start(nil); err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	var got []map[string]any
	for len(got) < 4 {
		select {
		case ev := <-frames:
			got = append(got, ev)
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout waiting custom frames, got %v", got)
		}
	}
	if got[0]["type"] != "text_delta" || got[0]["text"] != "官方流" {
		t.Errorf("frame0 = %v", got[0])
	}
	if got[1]["type"] != "permission_resolved" || got[1]["allow"] != true {
		t.Errorf("frame1 = %v", got[1])
	}
	if got[2]["type"] != "brand_new_payload_type" || wp7Uint(got[2]["foo"]) != 123 {
		t.Errorf("frame2 unknown payload = %v", got[2])
	}
	if n, _ := got[2]["nested"].(map[string]any); n == nil || n["a"] != true {
		t.Errorf("frame2 nested lost: %v", got[2])
	}
	if got[3]["type"] != "control_response" || got[3]["request_id"] != "req_ext_99" {
		t.Errorf("frame3 external control_response = %v", got[3])
	}
	if c2.unknownCount.Load() < 1 {
		t.Errorf("unknownCount not incremented: %d", c2.unknownCount.Load())
	}
	if got := c2.LastSequenceNum(); got != 13 {
		t.Errorf("c2 LastSequenceNum=%d want 13", got)
	}
	_ = c2.Close()
}

type wp7RewritePathTransport struct {
	base   http.RoundTripper
	prefix string
}

func (t wp7RewritePathTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r2 := r.Clone(r.Context())
	u := *r.URL
	u.Path = strings.TrimRight(t.prefix, "/") + "/events/stream"
	r2.URL = &u
	return t.base.RoundTrip(r2)
}
