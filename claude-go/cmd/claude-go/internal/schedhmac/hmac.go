package schedhmac

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 与 pkg/botapi/auth_hmac.go 完全同一套 canonical 串与请求头：
//
//	method + "\n" + requestURI(含 query) + "\n" + userID + "\n" + tsHeader + "\n" + nonce + "\n" + sha256hex(body)
//
// 这样 webapp BFF 用同一份 signBotRequest(secret, method, pathWithQuery, userId, body) 即可调用
// 挂载在 :18080 外层 mux 上的 /api/schedules（botapi.Server.hmacMiddleware 是未导出方法且只挂在它自己的 mux 上）。
const (
	scheduleHMACSkewSeconds = int64(60)
	maxBodyBytes            = int64(4 << 20)
)

type scheduleNonceCache struct {
	mu       sync.Mutex
	seen     map[string]time.Time
	lastGCMs int64
	nonceCap int
}

var scheduleHMACNonces = &scheduleNonceCache{
	seen:     make(map[string]time.Time),
	nonceCap: 100000,
}

var nowFunc = time.Now

func Middleware(secret string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userID := r.Header.Get("X-Bot-User")
		tsHeader := r.Header.Get("X-Bot-Ts")
		nonce := r.Header.Get("X-Bot-Nonce")
		sigHex := r.Header.Get("X-Bot-Signature")
		if userID == "" || tsHeader == "" || nonce == "" || sigHex == "" || len(secret) < 32 {
			scheduleWriteForbidden(w, "hmac_invalid")
			return
		}
		now := nowFunc()
		ts, err := strconv.ParseInt(tsHeader, 10, 64)
		if err != nil {
			scheduleWriteForbidden(w, "ts_skew")
			return
		}
		diff := now.Unix() - ts
		if diff < 0 {
			diff = -diff
		}
		if diff > scheduleHMACSkewSeconds {
			scheduleWriteForbidden(w, "ts_skew")
			return
		}

		var body []byte
		if r.Body != nil {
			body, err = io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
			if err != nil || int64(len(body)) > maxBodyBytes {
				scheduleWriteForbidden(w, "hmac_invalid")
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))

		sum := sha256.Sum256(body)
		bodySHA := hex.EncodeToString(sum[:])
		canonical := strings.Join([]string{r.Method, r.URL.RequestURI(), userID, tsHeader, nonce, bodySHA}, "\n")
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(canonical))
		expectedRaw := mac.Sum(nil)

		sigRaw, decErr := hex.DecodeString(sigHex)
		if decErr != nil || !hmac.Equal(sigRaw, expectedRaw) {
			scheduleWriteForbidden(w, "hmac_invalid")
			return
		}

		if !scheduleClaimNonce(userID+"\x00"+nonce, now) {
			scheduleWriteForbidden(w, "replay_nonce")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func scheduleClaimNonce(key string, now time.Time) bool {
	scheduleHMACNonces.mu.Lock()
	defer scheduleHMACNonces.mu.Unlock()
	if exp, ok := scheduleHMACNonces.seen[key]; ok && now.Before(exp) {
		return false
	}
	if now.Unix()-scheduleHMACNonces.lastGCMs >= 60 || len(scheduleHMACNonces.seen) >= scheduleHMACNonces.nonceCap {
		for k, exp := range scheduleHMACNonces.seen {
			if !now.Before(exp) {
				delete(scheduleHMACNonces.seen, k)
			}
		}
		scheduleHMACNonces.lastGCMs = now.Unix()
	}
	scheduleHMACNonces.seen[key] = now.Add(5 * time.Minute)
	return true
}

func scheduleWriteForbidden(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"error":"forbidden","code":"` + code + `"}` + "\n"))
}
