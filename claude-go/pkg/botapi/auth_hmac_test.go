package botapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestHMACSharedVector(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	srv := tEnv.srv
	srv.nowFn = func() time.Time { return time.Unix(1766400000, 0) }

	secret := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	body := []byte(`{"text":"派只蜜蜂压测50k"}`)
	bodySHA := computeBodySHA256Hex(body)
	wantSHA := "cdb5dc32ba2c1a3f48e1944144fbe98092004ee46625688096981452049bfb77"
	if bodySHA != wantSHA {
		t.Fatalf("body sha256 = %s, want %s", bodySHA, wantSHA)
	}

	canonical := canonicalHMACString("POST", "/api/bot/chat?x=1", "u_test_001", "1766400000", "nonce-abc-123", bodySHA)
	gotHMAC := computeHMACSignatureHex([]byte(secret), canonical)
	wantHMAC := "ab592af8b0972136a452863ad85a8a2e71a9538399bf842f459cd043558660fc"
	if gotHMAC != wantHMAC {
		t.Fatalf("HMAC hex = %s, want %s", gotHMAC, wantHMAC)
	}

	// 用固定向量真实打过 HMAC 中间件（路径含 query），应返回 200 且触发 fast-path dispatch。
	req := signRequest(t, srv, secret, "POST", "/api/bot/chat?x=1", "u_test_001", body, "1766400000", "nonce-abc-123")
	if req.Header.Get("X-Bot-Signature") != wantHMAC {
		t.Fatalf("request signature = %s, want %s", req.Header.Get("X-Bot-Signature"), wantHMAC)
	}
	rec := newRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	chatRes := decodeResp[map[string]any](t, rec)
	if chatRes["fastPath"] != "dispatch" {
		t.Fatalf("expected dispatch fast-path, got %+v", chatRes)
	}
}

func TestHMACNegativeNeverFailsOpen(t *testing.T) {
	srv := newTestEnv(t, nil).srv
	userID := "u_sec"
	path := "/api/bot/chat?x=1"
	body := []byte(`{"text":"批准全部"}`)

	validNonce := func() string { return newID("n") }
	nowTS := func() string { return strconv.FormatInt(srv.now().Unix(), 10) }

	cases := []struct {
		name     string
		mut      func() *http.Request
		wantCode string
	}{
		{
			name: "wrong_secret",
			mut: func() *http.Request {
				return signRequest(t, srv, "wrong_secret_012345678901234567890123456789", "POST", path, userID, body, nowTS(), validNonce())
			},
			wantCode: "hmac_invalid",
		},
		{
			name: "tampered_body",
			mut: func() *http.Request {
				r := signRequest(t, srv, testSecret, "POST", path, userID, body, nowTS(), validNonce())
				r.Body = newNopCloser(`{"text":"不同body"}`)
				return r
			},
			wantCode: "hmac_invalid",
		},
		{
			name: "ts_skew_future_120",
			mut: func() *http.Request {
				ts := srv.now().Add(120 * time.Second)
				tsStr := strconv.FormatInt(ts.Unix(), 10)
				return signRequest(t, srv, testSecret, "POST", path, userID, body, tsStr, validNonce())
			},
			wantCode: "ts_skew",
		},
		{
			name: "ts_skew_past_120",
			mut: func() *http.Request {
				ts := srv.now().Add(-120 * time.Second)
				tsStr := strconv.FormatInt(ts.Unix(), 10)
				return signRequest(t, srv, testSecret, "POST", path, userID, body, tsStr, validNonce())
			},
			wantCode: "ts_skew",
		},
		{
			name: "ts_non_numeric",
			mut: func() *http.Request {
				r := signRequest(t, srv, testSecret, "POST", path, userID, body, nowTS(), validNonce())
				r.Header.Set("X-Bot-Ts", "not-a-number")
				return r
			},
			wantCode: "ts_skew",
		},
		{
			name: "missing_user_header",
			mut: func() *http.Request {
				r := signRequest(t, srv, testSecret, "POST", path, userID, body, nowTS(), validNonce())
				r.Header.Del("X-Bot-User")
				return r
			},
			wantCode: "hmac_invalid",
		},
		{
			name: "missing_ts_header",
			mut: func() *http.Request {
				r := signRequest(t, srv, testSecret, "POST", path, userID, body, nowTS(), validNonce())
				r.Header.Del("X-Bot-Ts")
				return r
			},
			wantCode: "hmac_invalid",
		},
		{
			name: "missing_nonce_header",
			mut: func() *http.Request {
				r := signRequest(t, srv, testSecret, "POST", path, userID, body, nowTS(), validNonce())
				r.Header.Del("X-Bot-Nonce")
				return r
			},
			wantCode: "hmac_invalid",
		},
		{
			name: "missing_sig_header",
			mut: func() *http.Request {
				r := signRequest(t, srv, testSecret, "POST", path, userID, body, nowTS(), validNonce())
				r.Header.Del("X-Bot-Signature")
				return r
			},
			wantCode: "hmac_invalid",
		},
		{
			name: "tampered_user_header",
			mut: func() *http.Request {
				r := signRequest(t, srv, testSecret, "POST", path, userID, body, nowTS(), validNonce())
				r.Header.Set("X-Bot-User", "attacker_user")
				return r
			},
			wantCode: "hmac_invalid",
		},
		{
			name: "tampered_query",
			mut: func() *http.Request {
				r := signRequest(t, srv, testSecret, "POST", path, userID, body, nowTS(), validNonce())
				r.URL.RawQuery = "x=999"
				r.RequestURI = "/api/bot/chat?x=999"
				return r
			},
			wantCode: "hmac_invalid",
		},
		{
			name: "non_hex_sig",
			mut: func() *http.Request {
				r := signRequest(t, srv, testSecret, "POST", path, userID, body, nowTS(), validNonce())
				r.Header.Set("X-Bot-Signature", "zzzz-not-hex")
				return r
			},
			wantCode: "hmac_invalid",
		},
		{
			name: "metrics_also_requires_hmac",
			mut: func() *http.Request {
				r := signRequest(t, srv, testSecret, "GET", "/api/bot/metrics", userID, nil, nowTS(), validNonce())
				r.Header.Del("X-Bot-Signature")
				return r
			},
			wantCode: "hmac_invalid",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newRecorder()
			srv.Handler().ServeHTTP(rec, tc.mut())
			if rec.Code != http.StatusForbidden {
				t.Fatalf("want 403, got %d body=%s", rec.Code, rec.Body.String())
			}
			bodyMap := decodeResp[map[string]any](t, rec)
			if bodyMap["error"] != "forbidden" || bodyMap["code"] != tc.wantCode {
				t.Fatalf("error body = %v, want code %s", bodyMap, tc.wantCode)
			}
		})
	}

	// nonce 重放：完全相同合法请求发两次，第二次 403 replay_nonce
	t.Run("replay_nonce", func(t *testing.T) {
		r1 := signRequest(t, srv, testSecret, "POST", path, userID, body, nowTS(), "fixed-nonce-replay-1")
		rec1 := newRecorder()
		srv.Handler().ServeHTTP(rec1, r1)
		if rec1.Code != http.StatusOK {
			t.Fatalf("first request should succeed, got %d %s", rec1.Code, rec1.Body.String())
		}

		r2 := signRequest(t, srv, testSecret, "POST", path, userID, body, nowTS(), "fixed-nonce-replay-1")
		rec2 := newRecorder()
		srv.Handler().ServeHTTP(rec2, r2)
		if rec2.Code != http.StatusForbidden {
			t.Fatalf("replayed nonce want 403, got %d", rec2.Code)
		}
		bm := decodeResp[map[string]any](t, rec2)
		if bm["code"] != "replay_nonce" {
			t.Fatalf("want replay_nonce, got %v", bm)
		}
	})
}

func TestHMACUserOnlyFromHeaderAndNonceCap(t *testing.T) {
	tEnv := newTestEnv(t, func(d *Deps) { d.NonceCapacity = 32 })
	srv := tEnv.srv

	// body 里带伪造 userId 字段不影响（user 只取 X-Bot-User，落库归属 alice）。
	body := []byte(`{"text":"开始专注","userId":"mallory"}`)
	req := signRequest(t, srv, testSecret, "POST", "/api/bot/chat", "alice", body, "", "")
	rec := newRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d %s", rec.Code, rec.Body.String())
	}

	// alice 的 focus 应被设置
	fAlice, _ := tEnv.st.GetFocus(newCtx(), "alice")
	fMallory, _ := tEnv.st.GetFocus(newCtx(), "mallory")
	if !fAlice.Active || fMallory.Active {
		t.Fatalf("focus scoped wrong: alice=%+v mallory=%+v", fAlice, fMallory)
	}

	// 发送 200 个不同 nonce，验证内部 nonce map 不超过容量上限 32（硬上限保护）。
	for i := 0; i < 200; i++ {
		b := []byte(`{"text":"开始专注"}`)
		r := signRequest(t, srv, testSecret, "POST", "/api/bot/chat", "alice", b, "", "cap-nonce-"+strconv.Itoa(i))
		rc := newRecorder()
		srv.Handler().ServeHTTP(rc, r)
		if rc.Code != http.StatusOK {
			t.Fatalf("unique nonce %d got %d", i, rc.Code)
		}
		srv.noncesMu.Lock()
		sz := len(srv.nonces)
		srv.noncesMu.Unlock()
		if sz > 32 {
			t.Fatalf("nonce map size %d exceeds capacity 32", sz)
		}
	}
}

// recorder helpers keep test call sites concise
func newRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

func newNopCloser(s string) io.ReadCloser { return io.NopCloser(strings.NewReader(s)) }

func newCtx() context.Context { return context.Background() }
