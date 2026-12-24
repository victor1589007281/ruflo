package schedwire

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/schedule"
)

type stubExec struct {
	calls int32
}

func (s *stubExec) Execute(ctx context.Context, task schedule.Task, run schedule.TaskRun) (schedule.RunOutcome, error) {
	atomic.AddInt32(&s.calls, 1)
	return schedule.RunOutcome{Accepted: true, ExternalRunID: "run_" + run.ID, Verdict: "ready", Summary: "ok", ReportMarkdown: "# ok"}, nil
}

func signReq(t *testing.T, secret, method, uri string, body []byte) *http.Request {
	t.Helper()
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := fmt.Sprintf("n-%d-%d", time.Now().UnixNano(), atomic.AddInt32(&nonceCounter, 1))
	sum := sha256.Sum256(body)
	canon := method + "\n" + uri + "\n" + "u_test" + "\n" + ts + "\n" + nonce + "\n" + hex.EncodeToString(sum[:])
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(canon))
	req := httptest.NewRequest(method, uri, bytes.NewReader(body))
	req.Header.Set("X-Bot-User", "u_test")
	req.Header.Set("X-Bot-Ts", ts)
	req.Header.Set("X-Bot-Nonce", nonce)
	req.Header.Set("X-Bot-Signature", hex.EncodeToString(mac.Sum(nil)))
	return req
}

var nonceCounter int32

func TestWireHMACAndLifecycle(t *testing.T) {
	secret := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	var stackCalls int32
	exec := &stubExec{}
	w := New(Options{
		DBPath:          filepath.Join(t.TempDir(), "nested", "schedule.db"),
		LegacyCronPath:  filepath.Join(t.TempDir(), "missing_cron_jobs.json"),
		DefaultTimezone: "Asia/Shanghai",
		HMACSecret:      secret,
		EnsureStack:     func() error { atomic.AddInt32(&stackCalls, 1); return nil },
		Executor:        exec,
	})
	defer w.Close()

	h := w.Handler()
	mux := http.NewServeMux()
	mux.Handle("/api/schedules", h)
	mux.Handle("/api/schedules/", h)

	// 1. 无 HMAC → 403
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/schedules", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without HMAC, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. 签名 GET → 200
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, signReq(t, secret, http.MethodGet, "/api/schedules", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		OK    bool             `json:"ok"`
		Tasks []map[string]any `json:"tasks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil || !listResp.OK {
		t.Fatalf("bad list response: %s err=%v", rec.Body.String(), err)
	}

	// 3. 创建定时任务（cron 6:00 Asia/Shanghai）
	inBody := []byte(`{"name":"测试日报","cron":"0 6 * * *","target":{"kind":"bot_dispatch","subjectKey":"subj_a","prompt":"日报"}}`)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, signReq(t, secret, http.MethodPost, "/api/schedules", inBody))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST expected 201, got %d body=%s", rec.Code, rec.Body.String())
	}
	var createResp struct {
		OK   bool `json:"ok"`
		Task struct {
			ID        string `json:"id"`
			Timezone  string `json:"timezone"`
			NextRunAt string `json:"nextRunAt"`
		} `json:"task"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil || createResp.Task.ID == "" {
		t.Fatalf("bad create response: %s", rec.Body.String())
	}
	if createResp.Task.Timezone != "Asia/Shanghai" {
		t.Fatalf("timezone = %q, want Asia/Shanghai", createResp.Task.Timezone)
	}
	if got := createResp.Task.NextRunAt; len(got) < 19 || got[11:16] != "22:00" {
		// 06:00 Asia/Shanghai == 22:00 UTC 前一日
		t.Fatalf("nextRunAt = %q, want 22:00 UTC portion", got)
	}

	// 4. EnsureStack 只应成功调用一次（单例复用）
	if got := atomic.LoadInt32(&stackCalls); got != 1 {
		t.Fatalf("EnsureStack called %d times, want 1", got)
	}

	// 5. 立即运行 → 202
	runURI := "/api/schedules/" + createResp.Task.ID + "/run"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, signReq(t, secret, http.MethodPost, runURI, []byte(`{}`)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("run expected 202, got %d body=%s", rec.Code, rec.Body.String())
	}
	time.Sleep(300 * time.Millisecond)
	if atomic.LoadInt32(&exec.calls) == 0 {
		t.Fatalf("executor was not invoked on manual run")
	}
}
