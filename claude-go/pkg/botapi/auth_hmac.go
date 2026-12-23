package botapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type ctxKey int

const ctxUserIDKey ctxKey = 1

const maxHMACBodyBytes = 4 << 20 // 4 MiB
const hmacSkewSeconds = 60

func userIDFromCtx(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(ctxUserIDKey).(string)
	return v
}

// computeBodySHA256Hex 计算 body 字节串的 sha256 hex。
func computeBodySHA256Hex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// canonicalHMACString 组装待签串：
// method + "\n" + requestURI(含 query) + "\n" + userID + "\n" + tsHeader + "\n" + nonce + "\n" + sha256hex(body)。
func canonicalHMACString(method, requestURI, userID, tsHeader, nonce, bodySHA256Hex string) string {
	return strings.Join([]string{method, requestURI, userID, tsHeader, nonce, bodySHA256Hex}, "\n")
}

func computeHMACSignatureRaw(secret []byte, canonical string) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(canonical))
	return mac.Sum(nil)
}

func computeHMACSignatureHex(secret []byte, canonical string) string {
	return hex.EncodeToString(computeHMACSignatureRaw(secret, canonical))
}

func (s *Server) hmacMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 所有 /api/bot/* 与 /api/desk/* 路径（含 metrics）一律强制 HMAC，绝不 fail-open。
		userID := r.Header.Get("X-Bot-User")
		tsHeader := r.Header.Get("X-Bot-Ts")
		nonce := r.Header.Get("X-Bot-Nonce")
		sigHex := r.Header.Get("X-Bot-Signature")

		if userID == "" || tsHeader == "" || nonce == "" || sigHex == "" || len(s.secret) < 32 {
			writeForbidden(w, "hmac_invalid")
			return
		}

		now := s.now()
		ts, err := strconv.ParseInt(tsHeader, 10, 64)
		if err != nil {
			writeForbidden(w, "ts_skew")
			return
		}
		diff := now.Unix() - ts
		if diff < 0 {
			diff = -diff
		}
		if diff > hmacSkewSeconds {
			writeForbidden(w, "ts_skew")
			return
		}

		var body []byte
		if r.Body != nil {
			body, err = io.ReadAll(io.LimitReader(r.Body, maxHMACBodyBytes+1))
			if err != nil || len(body) > maxHMACBodyBytes {
				writeForbidden(w, "hmac_invalid")
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))

		canonical := canonicalHMACString(r.Method, r.URL.RequestURI(), userID, tsHeader, nonce, computeBodySHA256Hex(body))
		expectedRaw := computeHMACSignatureRaw(s.secret, canonical)

		sigRaw, decErr := hex.DecodeString(sigHex)
		if decErr != nil || !hmac.Equal(sigRaw, expectedRaw) {
			writeForbidden(w, "hmac_invalid")
			return
		}

		// 签名验证通过后再判 nonce 重放，防未认证方烧掉他人 nonce。
		if !s.claimNonce(userID+"\x00"+nonce, now) {
			writeForbidden(w, "replay_nonce")
			return
		}

		ctx := context.WithValue(r.Context(), ctxUserIDKey, userID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func writeForbidden(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"error":"forbidden","code":"` + code + `"}` + "\n"))
}

// claimNonce 原子判重并登记 nonce，带过期清理与容量上限防 OOM。
func (s *Server) claimNonce(key string, now time.Time) bool {
	s.noncesMu.Lock()
	defer s.noncesMu.Unlock()

	if exp, ok := s.nonces[key]; ok && now.Before(exp) {
		return false
	}

	// 定期清理过期 nonce（每分钟一次，或容量达到上限时立即清理）。
	if now.Sub(s.nonceLastGc) >= time.Minute || len(s.nonces) >= s.nonceCap {
		for k, exp := range s.nonces {
			if !now.Before(exp) {
				delete(s.nonces, k)
			}
		}
		s.nonceLastGc = now
	}
	// 容量仍超上限时驱逐最老的一批（按过期时间最早），确保硬上限。
	if len(s.nonces) >= s.nonceCap {
		type kv struct {
			k   string
			exp time.Time
		}
		all := make([]kv, 0, len(s.nonces))
		for k, exp := range s.nonces {
			all = append(all, kv{k, exp})
		}
		// 简单选择过期最早的若干个淘汰（插入排序前 N 个即可，N 通常很小）。
		excess := len(s.nonces) - s.nonceCap/2 - 1
		if excess < 1 {
			excess = 1
		}
		for i := 0; i < excess && i < len(all); i++ {
			minIdx := i
			for j := i + 1; j < len(all); j++ {
				if all[j].exp.Before(all[minIdx].exp) {
					minIdx = j
				}
			}
			all[i], all[minIdx] = all[minIdx], all[i]
			delete(s.nonces, all[i].k)
		}
	}

	// ts 有效窗口 ±60s，nonce 缓存 5 分钟已远超重放窗口。
	s.nonces[key] = now.Add(5 * time.Minute)
	return true
}
