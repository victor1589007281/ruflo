package schedhmac

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestScheduleHMACSharedVectorAndReplay(t *testing.T) {
	origNow := nowFunc
	nowFunc = func() time.Time { return time.Unix(1766400000, 0) }
	defer func() { nowFunc = origNow }()

	secret := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	h := Middleware(secret, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if string(b) != `{"text":"派只蜜蜂压测50k"}` {
			t.Fatalf("body not restored: %q", string(b))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	// 1) 与 botapi/auth_hmac_test.go 同一共享测试向量（路径换为 /api/schedules 的签名先手工构造，
	//    同时用原版路径+nonce 校验 canonical 算法逐字节等于 botapi 期望值 ab592af8...）。
	{
		b := []byte(`{"text":"派只蜜蜂压测50k"}`)
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != "cdb5dc32ba2c1a3f48e1944144fbe98092004ee46625688096981452049bfb77" {
			t.Fatalf("fixture sha256 mismatch")
		}
		canonical := "POST\n/api/bot/chat?x=1\nu_test_001\n1766400000\nnonce-abc-123\ncdb5dc32ba2c1a3f48e1944144fbe98092004ee46625688096981452049bfb77"
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(canonical))
		if hex.EncodeToString(mac.Sum(nil)) != "ab592af8b0972136a452863ad85a8a2e71a9538399bf842f459cd043558660fc" {
			t.Fatalf("canonical formula diverged from botapi shared vector")
		}
	}

	// 2) 用 /api/schedules?x=1 正常签名请求：第一次 200，第二次重放 403 replay_nonce；篡改 query 也 403。
	body := []byte(`{"text":"派只蜜蜂压测50k"}`)
	sum := sha256.Sum256(body)
	tsStr := "1766400000"
	nonce := "nonce-sched-replay"
	canonical := "POST\n/api/schedules?x=1\nu_test_001\n" + tsStr + "\n" + nonce + "\n" + hex.EncodeToString(sum[:])
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(canonical))
	sig := hex.EncodeToString(mac.Sum(nil))

	for i, wantCode := range []int{http.StatusOK, http.StatusForbidden} {
		req := httptest.NewRequest(http.MethodPost, "/api/schedules?x=1", bytes.NewReader(body))
		req.Header.Set("X-Bot-User", "u_test_001")
		req.Header.Set("X-Bot-Ts", tsStr)
		req.Header.Set("X-Bot-Nonce", nonce)
		req.Header.Set("X-Bot-Signature", sig)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != wantCode {
			t.Fatalf("attempt %d: got status %d, want %d (body=%s)", i, rec.Code, wantCode, rec.Body.String())
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/schedules?x=2", bytes.NewReader(body))
	req.Header.Set("X-Bot-User", "u_test_001")
	req.Header.Set("X-Bot-Ts", tsStr)
	req.Header.Set("X-Bot-Nonce", "nonce-sched-other")
	req.Header.Set("X-Bot-Signature", sig)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("query tamper should be 403, got %d", rec.Code)
	}
}
