package remotecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type wp4RoundTripperFunc func(*http.Request) (*http.Response, error)

func (f wp4RoundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func wp4DoInternalHTTP(t *testing.T, client *http.Client, method, url, token string, body map[string]any) (int, []byte) {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
	}
	req, err := http.NewRequest(method, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("x-rc-token", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do(%s %s): %v", method, url, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return resp.StatusCode, b
}

func TestWP4InternalServerAuthAndLoopback(t *testing.T) {
	const sidA = "sess-A"
	const sidB = "sess-B"
	tokenA := "token-secret-A"
	tokenB := "token-secret-B"

	bA, _, _ := wp4NewBroker(t, sidA, nil)
	// 预设 allowRule 以便无阻塞立即短路返回 allow（验证允许路径）。
	bA.SyncAllowRules([]AllowRule{{ToolName: "Read", Pattern: "", CreatedAt: time.Now()}})

	// 只注册 sidA 的 broker；sidB 的 BrokerFunc 返回 nil（用于测试 404）。
	var wp4Brokers sync.Map
	wp4Brokers.Store(sidA, Broker(bA))
	var ingestCalled atomic.Int32
	var ingestMu sync.Mutex
	var ingestSess string

	srv := NewInternalServer(InternalServerDeps{
		TokenFunc: func(sessionID string) (string, error) {
			switch sessionID {
			case sidA:
				return tokenA, nil
			case sidB:
				return tokenB, nil
			}
			return "", ErrNotFound
		},
		BrokerFunc: func(sessionID string) Broker {
			v, ok := wp4Brokers.Load(sessionID)
			if !ok {
				return nil
			}
			return v.(Broker)
		},
		IngestHandler: func(ctx context.Context, sessionID string, req BridgeIngestReq) (BridgeIngestResp, error) {
			ingestCalled.Add(1)
			ingestMu.Lock()
			ingestSess = req.SessionID
			ingestMu.Unlock()
			return BridgeIngestResp{OK: true, CommittedOffset: req.Offset}, nil
		},
		PermTimeout: time.Second,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx, 0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	if srv.Port() <= 0 || srv.URL() == "" {
		t.Fatalf("invalid Port/URL after Start: %d %q", srv.Port(), srv.URL())
	}
	if err := srv.Start(ctx, 0); err == nil {
		t.Fatal("second Start must return error")
	}

	// 验证监听器绑定的是 127.0.0.1（非 :: / 0.0.0.0）。
	srv.mu.RLock()
	lnAddr := srv.ln.Addr()
	srv.mu.RUnlock()
	tcpAddr, ok := lnAddr.(*net.TCPAddr)
	if !ok || !tcpAddr.IP.IsLoopback() || !tcpAddr.IP.Equal(net.ParseIP("127.0.0.1")) {
		t.Fatalf("listener must bind 127.0.0.1, got %v", lnAddr)
	}

	// 公开 wiki mux 未挂内部路由：访问 /internal/rc/permission 返回 404。
	publicMux := http.NewServeMux()
	publicMux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	pubSrv := httptest.NewServer(publicMux)
	defer pubSrv.Close()
	code, _ := wp4DoInternalHTTP(t, pubSrv.Client(), http.MethodPost, pubSrv.URL+"/internal/rc/permission", tokenA,
		map[string]any{"sessionId": sidA, "tool_name": "Bash"})
	if code != http.StatusNotFound {
		t.Fatalf("public wiki mux should return 404 for /internal/rc/permission, got %d", code)
	}

	permURL := srv.URL() + "/internal/rc/permission"
	client := &http.Client{Timeout: 5 * time.Second}

	// 无 token / 错误 token / 会话 B token 访问会话 A → 401。
	for _, tok := range []string{"", "wrong-token", tokenB} {
		code, body := wp4DoInternalHTTP(t, client, http.MethodPost, permURL, tok,
			map[string]any{"sessionId": sidA, "tool_name": "Read"})
		if code != http.StatusUnauthorized {
			t.Fatalf("token %q: expected 401, got %d (%s)", tok, code, string(body))
		}
	}

	// 缺 sessionId → 400。
	code, _ = wp4DoInternalHTTP(t, client, http.MethodPost, permURL, tokenA, map[string]any{"tool_name": "Read"})
	if code != http.StatusBadRequest {
		t.Fatalf("missing sessionId: want 400 got %d", code)
	}
	// 非 POST → 405。
	code, _ = wp4DoInternalHTTP(t, client, http.MethodGet, permURL, tokenA, nil)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("GET on internal permission: want 405 got %d", code)
	}
	// 未知路径 → 404。
	code, _ = wp4DoInternalHTTP(t, client, http.MethodPost, srv.URL()+"/internal/rc/unknown", tokenA, map[string]any{})
	if code != http.StatusNotFound {
		t.Fatalf("unknown path: want 404 got %d", code)
	}
	// 不存在会话 BrokerFunc 返回 nil → 404（token 正确的情况）。
	code, _ = wp4DoInternalHTTP(t, client, http.MethodPost, permURL, tokenB, map[string]any{"sessionId": sidB, "tool_name": "Read"})
	if code != http.StatusNotFound {
		t.Fatalf("nil BrokerFunc result: want 404 got %d", code)
	}

	// 正确 token + allowRule 短路 → HTTP 200 BridgeVerdict allow。
	code, bodyBytes := wp4DoInternalHTTP(t, client, http.MethodPost, permURL, tokenA,
		map[string]any{"sessionId": sidA, "tool_name": "Read", "tool_use_id": "tu_read_1", "input": map[string]any{"file_path": "/x"}})
	if code != http.StatusOK {
		t.Fatalf("allowRule via bridge: want 200 got %d (%s)", code, string(bodyBytes))
	}
	var v BridgeVerdict
	if err := json.Unmarshal(bodyBytes, &v); err != nil || v.Behavior != "allow" {
		t.Fatalf("decode BridgeVerdict failed: %v (%s)", err, string(bodyBytes))
	}

	// 非 allowRule 请求：后台自动 resolve，验证 updatedInput 透传与 sid 别名兼容。
	for _, sidKey := range []string{"sessionId", "sid", "session_id"} {
		rid := "bridge-rid-" + sidKey
		go func() {
			time.Sleep(60 * time.Millisecond)
			ui := json.RawMessage(`{"command":"echo updated-by-user"}`)
			_ = bA.ResolvePermission(rid, true, "", ui, false)
		}()
		code, bodyBytes = wp4DoInternalHTTP(t, client, http.MethodPost, permURL, tokenA, map[string]any{
			sidKey: sidA, "requestId": rid, "tool_name": "Bash", "tool_use_id": "tu_bash", "input": map[string]any{"command": "ls"}, "sliceMs": 100,
		})
		if code != http.StatusOK {
			t.Fatalf("BridgeApprove via %s: want 200 got %d (%s)", sidKey, code, string(bodyBytes))
		}
		v = BridgeVerdict{}
		if err := json.Unmarshal(bodyBytes, &v); err != nil {
			t.Fatalf("unmarshal verdict: %v", err)
		}
		if v.Behavior != "allow" || !bytes.Contains(v.UpdatedInput, []byte("echo updated-by-user")) {
			t.Fatalf("verdict updatedInput not passed through via %s: %+v", sidKey, v)
		}
	}

	// slice retry：不发决议时用极短 sliceMs（10ms）→ HTTP 200 retry verdict（PermTimeout 未超）。
	code, bodyBytes = wp4DoInternalHTTP(t, client, http.MethodPost, permURL, tokenA, map[string]any{
		"sessionId": sidA, "requestId": "slice-retry-rid", "tool_name": "Bash", "sliceMs": 15,
	})
	if code != http.StatusOK {
		t.Fatalf("slice retry HTTP status: want 200 got %d", code)
	}
	v = BridgeVerdict{}
	_ = json.Unmarshal(bodyBytes, &v)
	if !v.Retry || v.Behavior != "retry" {
		t.Fatalf("expected retry verdict for short sliceMs, got %+v", v)
	}

	// ask 路径与 BridgeAsk 决议。
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = bA.ResolveQuestion("ask-rid-1", json.RawMessage(`[{"question":"选哪个？","answers":["A"]}]`), false, "")
	}()
	code, bodyBytes = wp4DoInternalHTTP(t, client, http.MethodPost, srv.URL()+"/internal/rc/ask", tokenA, map[string]any{
		"sessionId": sidA, "requestId": "ask-rid-1",
		"questions": []any{map[string]any{"question": "选哪个？", "options": []any{map[string]any{"label": "A"}}}},
		"sliceMs":   500,
	})
	if code != http.StatusOK {
		t.Fatalf("ask HTTP status: got %d (%s)", code, string(bodyBytes))
	}
	v = BridgeVerdict{}
	if err := json.Unmarshal(bodyBytes, &v); err != nil || len(v.Answers) == 0 || v.Cancelled {
		t.Fatalf("ask verdict wrong: %+v err=%v", v, err)
	}
	_ = bA.ResolveQuestion("slice-retry-rid", nil, true, "") // 不存在返回 ErrNotPending 忽略

	// /internal/rc/ingest 测试。
	code, bodyBytes = wp4DoInternalHTTP(t, client, http.MethodPost, srv.URL()+"/internal/rc/ingest", tokenA, map[string]any{
		"sid": sidA, "offset": 42, "alive": true, "runnerId": "r1",
	})
	ingestMu.Lock()
	gotIngestSess := ingestSess
	ingestMu.Unlock()
	if code != http.StatusOK || ingestCalled.Load() != 1 || gotIngestSess != sidA {
		t.Fatalf("ingest failed: code=%d called=%d sess=%q body=%s", code, ingestCalled.Load(), gotIngestSess, string(bodyBytes))
	}

	// request_id snake_case 兜底兼容。
	ridSnake := "bridge-rid-snake"
	go func() {
		time.Sleep(60 * time.Millisecond)
		_ = bA.ResolvePermission(ridSnake, true, "", json.RawMessage(`{"command":"snake-ok"}`), false)
	}()
	code, bodyBytes = wp4DoInternalHTTP(t, client, http.MethodPost, permURL, tokenA, map[string]any{
		"sid": sidA, "request_id": ridSnake, "tool_name": "Bash", "sliceMs": 100,
	})
	v = BridgeVerdict{}
	if code != http.StatusOK || json.Unmarshal(bodyBytes, &v) != nil || v.Behavior != "allow" || !bytes.Contains(v.UpdatedInput, []byte("snake-ok")) {
		t.Fatalf("request_id fallback failed: code=%d body=%s", code, string(bodyBytes))
	}

	// Close 立即关闭活跃长轮询连接而不等满长轮询。
	closingSrv := NewInternalServer(InternalServerDeps{
		TokenFunc:   func(string) (string, error) { return tokenA, nil },
		BrokerFunc:  func(string) Broker { return bA },
		PermTimeout: time.Second,
	})
	if err := closingSrv.Start(context.Background(), 0); err != nil {
		t.Fatalf("closingSrv Start: %v", err)
	}
	// IngestHandler 未配置 → 503。
	codeIngest, _ := wp4DoInternalHTTP(t, client, http.MethodPost, closingSrv.URL()+"/internal/rc/ingest", tokenA, map[string]any{
		"sessionId": sidA, "offset": 1,
	})
	if codeIngest != http.StatusServiceUnavailable {
		t.Fatalf("nil IngestHandler should return 503, got %d", codeIngest)
	}
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- closingSrv.Close()
	}()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("Close err: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("InternalServer.Close blocked > 2s")
	}
	if err := closingSrv.Close(); err != nil {
		t.Fatal("second Close should be idempotent nil")
	}
}
