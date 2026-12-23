package botmetrics

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func TestBotMetricsGatherAndNilSafety(t *testing.T) {
	// nil *Metrics 的所有方法都不应 panic。
	var nilM *Metrics
	nilM.IncRun("completed")
	nilM.IncItem("decision", "needs_you")
	nilM.IncAction("approve_item", "ok")
	nilM.IncFastPath(true)
	nilM.IncAmbiguous()
	nilM.SetActiveRuns(3)
	nilM.IncStreamDisconnects()
	if nilM.Registry() != nil {
		t.Fatalf("nil Metrics Registry() should be nil")
	}

	reg := prometheus.NewRegistry()
	m := New(reg)
	if m.Registry() == nil {
		t.Fatal("expected non-nil internal registry")
	}

	m.IncRun("running")
	m.IncRun("running")
	m.IncItem("decision", "needs_you")
	m.IncAction("approve_item", "ok")
	m.IncFastPath(true)
	m.IncFastPath(false)
	m.IncAmbiguous()
	m.SetActiveRuns(4)
	m.IncStreamDisconnects()

	rec := httptest.NewRecorder()
	promhttp.HandlerFor(m.Registry(), promhttp.HandlerOpts{}).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("promhttp status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`bot_desk_runs_total{state="running"} 2`,
		`bot_desk_items_total{kind="decision",state="needs_you"} 1`,
		`bot_desk_actions_total{kind="approve_item",result="ok"} 1`,
		`bot_desk_fast_path_total{hit="true"} 1`,
		`bot_desk_fast_path_total{hit="false"} 1`,
		`bot_desk_ambiguous_runs_total 1`,
		`bot_desk_active_runs 4`,
		`bot_desk_stream_disconnects_total 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics body missing %q\n%s", want, body)
		}
	}

	// 同时确认外部传入的 registry 也能抓到同一批计数。
	externalFamilies, err := reg.Gather()
	if err != nil {
		t.Fatalf("external registry Gather: %v", err)
	}
	foundRuns := false
	for _, mf := range externalFamilies {
		if mf.GetName() == "bot_desk_runs_total" {
			foundRuns = true
		}
	}
	if !foundRuns {
		t.Fatal("external registry missing bot_desk_runs_total")
	}
}

func TestBotMetricsExternalRegistryDuplicateAndWrap(t *testing.T) {
	reg := prometheus.NewRegistry()
	m1 := New(reg)
	// 第二次使用同一个 reg 不应因重复注册 panic。
	m2 := New(reg)
	m1.IncRun("queued")
	m2.IncRun("queued")

	if _, err := reg.Gather(); err != nil {
		t.Fatalf("gather after duplicate registration: %v", err)
	}

	// 传入 WrapRegistererWith 包装的 Registerer（非 *prometheus.Registry 指针）。
	wrapped := prometheus.WrapRegistererWith(prometheus.Labels{"svc": "bot"}, reg)
	m3 := New(wrapped)
	m3.IncAction("nudge", "ok")

	// Registry() 始终返回内部可抓取的 registry。
	rec := httptest.NewRecorder()
	h := promhttp.HandlerFor(m3.Registry(), promhttp.HandlerOpts{})
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/bot/metrics", nil))
	resp := rec.Result()
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `bot_desk_actions_total{kind="nudge",result="ok"} 1`) {
		t.Fatalf("unexpected scrape status=%d body=%s", resp.StatusCode, string(raw))
	}

	// nil 外部 reg 也可用。
	mNilReg := New(nil)
	mNilReg.IncFastPath(true)
	if mNilReg.Registry() == nil {
		t.Fatal("New(nil) Registry() must not be nil")
	}
}
