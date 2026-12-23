package botapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

type fakeRuntimeWithActive struct {
	RuntimePort
	active int
}

func (f *fakeRuntimeWithActive) ActiveRunCount() int { return f.active }

func TestMetricsWiringEndToEnd(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) {
		d.Runtime = &fakeRuntimeWithActive{RuntimePort: d.Runtime, active: 2}
	})

	// 1. 0-token 快路径 chat → fast_path_total{hit="true"}
	rec := doSigned(t, env.srv, http.MethodPost, "/api/bot/chat", "u_metrics", botcontract.ChatRequest{Text: "开始专注"})
	if rec.Code != http.StatusOK {
		t.Fatalf("chat fast path status = %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. 执行一次 action（即使业务失败也记录 actions_total）
	rec = doSigned(t, env.srv, http.MethodPost, "/api/bot/actions", "u_metrics", botcontract.ActionRequest{
		Kind:   "answer_option",
		ItemID: "it_nonexistent_metrics",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("actions status = %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. SSE 流在 context 取消后退出并累加 stream_disconnects_total
	req := signRequest(t, env.srv, testSecret, http.MethodGet, "/api/bot/stream?after=0", "u_metrics", nil, "", "")
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	req = req.WithContext(ctx)
	rec = httptest.NewRecorder()
	env.srv.Handler().ServeHTTP(rec, req)

	// 4. 抓取 /metrics 校验所有指标均暴露且 active_runs gauge 来自 Runtime
	rec = doSigned(t, env.srv, http.MethodGet, "/api/bot/metrics", "u_metrics", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`bot_desk_fast_path_total{hit="true"}`,
		`bot_desk_actions_total{kind="answer_option"`,
		`bot_desk_active_runs 2`,
		`bot_desk_stream_disconnects_total`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q", want)
		}
	}
}
