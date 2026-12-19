package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func mkRecAt(kind, role, at string, latMs int64, fellBack bool, extra map[string]interface{}) jevRecord {
	if extra == nil {
		extra = map[string]interface{}{}
	}
	if role != "" {
		extra["role"] = role
	}
	raw, _ := json.Marshal(map[string]interface{}{
		"kind": kind, "model": "snap:2b", "at": at,
		"latency_ms": latMs, "fell_back": fellBack, "extra": extra,
	})
	return jevRecord{
		Kind: kind, Model: "snap:2b", At: at,
		LatencyMS: latMs, FellBack: fellBack, Extra: extra, Raw: raw,
	}
}

func TestClassifyFailure(t *testing.T) {
	cases := []struct {
		name string
		rec  jevRecord
		want string
	}{
		{"timeout is not context overflow", jevRecord{FellBack: true, Extra: map[string]interface{}{
			"error": `Post "http://172.18.0.1:11435/api/decide": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`,
		}}, "timeout"},
		{"prompt too long", jevRecord{FellBack: true, Extra: map[string]interface{}{
			"error": `decision: question "recall_experience": the prompt is 13158 tokens, and the model's context holds 8192; shorten the state`,
		}}, "context_overflow"},
		{"refused", jevRecord{FellBack: true, Extra: map[string]interface{}{
			"error": `Post "http://127.0.0.1:11435/api/decide": dial tcp 127.0.0.1:11435: connect: connection refused`,
		}}, "connection_refused"},
		{"schema", jevRecord{FellBack: true, Extra: map[string]interface{}{
			"error": `questions.recall_experience.choice.criteria: Dictionary should have at least 2 items after validation, not 1`,
		}}, "schema"},
		{"no candidates", jevRecord{FellBack: true, Extra: map[string]interface{}{
			"reason": "no_candidates",
		}}, "no_candidates"},
		{"too few", jevRecord{FellBack: true, Extra: map[string]interface{}{
			"reason": "too_few_candidates",
		}}, "too_few_candidates"},
	}
	for _, tc := range cases {
		if got := classifyFailure(tc.rec); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestWindowAggregation(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339Nano) }

	recs := []jevRecord{
		mkRecAt("recall", "qa", at(1*time.Hour), 2000, false, map[string]interface{}{"n_candidates": 8.0}),
		mkRecAt("recall", "qa", at(2*time.Hour), 15000, true, map[string]interface{}{
			"n_candidates": 8.0,
			"error":        "context deadline exceeded",
		}),
		mkRecAt("recall", "old-role", at(3*24*time.Hour), 1000, true, map[string]interface{}{
			"reason": "no_candidates",
		}),
		mkRecAt("recall", "old-role", at(20*24*time.Hour), 54, true, map[string]interface{}{
			"error": "the prompt is 13158 tokens, and the model's context holds 8192",
		}),
		mkRecAt("recall_dual", "qa", at(1*time.Hour), 1800, false, map[string]interface{}{
			"bm25_picks": []interface{}{"e1", "e2"},
			"jev_picks":  []interface{}{"e1", "e2"},
		}),
	}

	out := aggregateJevStats(recs, 100)
	enrichJevStats(out, recs, now)

	if got := out.Windows["24h"].Total; got != 3 {
		t.Errorf("24h total=%d, want 3", got)
	}
	if got := out.Windows["7d"].Total; got != 4 {
		t.Errorf("7d total=%d, want 4", got)
	}
	if got := out.Windows["30d"].Total; got != 5 {
		t.Errorf("30d total=%d, want 5", got)
	}
	if got := out.Windows["24h"].FellBackReal["recall"]; got != 1 {
		t.Errorf("24h recall FB real=%d, want 1 (no_candidates excluded)", got)
	}
	if got := out.Windows["7d"].Taxonomy["no_candidates"]; got != 1 {
		t.Errorf("7d no_candidates=%d, want 1", got)
	}
	if got := out.Windows["30d"].Taxonomy["context_overflow"]; got != 1 {
		t.Errorf("30d context_overflow=%d, want 1", got)
	}
	if got := out.Windows["24h"].Taxonomy["timeout"]; got != 1 {
		t.Errorf("24h timeout=%d, want 1", got)
	}
	// 成功调用的 P95 只算 non-FB：24h 只有 2000ms 一条。
	if lat := out.Windows["24h"].LatencyOK["recall"]; lat.Count != 1 || lat.P95 != 2000 {
		t.Errorf("24h latency_ok=%+v, want count=1 p95=2000", lat)
	}
	// 双跑覆盖率：recall 成功 1 次，dual 1 条。
	if out.DualCoverage != 1 {
		t.Errorf("DualCoverage=%.2f, want 1", out.DualCoverage)
	}
}

func TestDiagnosisHistoricalDilution(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var recs []jevRecord
	// 100 条 20 天前的失败 + 20 条近期成功：全窗口 100/120，近 7 天 0。
	for i := 0; i < 100; i++ {
		recs = append(recs, mkRecAt("recall", "poster", now.Add(-20*24*time.Hour).Format(time.RFC3339Nano),
			15000, true, map[string]interface{}{"error": "context deadline exceeded"}))
	}
	for i := 0; i < 20; i++ {
		recs = append(recs, mkRecAt("recall", "qa", now.Add(-time.Hour).Format(time.RFC3339Nano),
			2000, false, nil))
	}
	out := aggregateJevStats(recs, 200)
	enrichJevStats(out, recs, now)
	out.Diagnosis = diagnoseJev(out, now)

	found := false
	for _, f := range out.Diagnosis {
		if f.Code == "historical_dilution" {
			found = true
		}
		if f.Severity == "bad" {
			t.Errorf("unexpected bad finding: %+v", f)
		}
	}
	if !found {
		t.Fatalf("missing historical_dilution finding: %+v", out.Diagnosis)
	}
}

func TestDiagnosisTimeoutHistoricalNotWarn(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	old := now.Add(-20 * 24 * time.Hour).Format(time.RFC3339Nano)
	var recs []jevRecord
	// 历史 100 条超时 + 近期 20 条成功：全量超时占主导，但近 7 天 0 条。
	// 诊断应降级为 info（历史超时已停止），不能继续报 warn 误导成当前故障。
	for i := 0; i < 100; i++ {
		recs = append(recs, mkRecAt("recall", "poster-intake", old, 15000, true,
			map[string]interface{}{"error": "context deadline exceeded"}))
	}
	for i := 0; i < 20; i++ {
		recs = append(recs, mkRecAt("recall", "qa", now.Add(-time.Hour).Format(time.RFC3339Nano), 2000, false, nil))
	}
	out := aggregateJevStats(recs, 200)
	enrichJevStats(out, recs, now)
	out.Diagnosis = diagnoseJev(out, now)

	var hist, warn *JevFinding
	for i := range out.Diagnosis {
		switch out.Diagnosis[i].Code {
		case "timeout_historical":
			hist = &out.Diagnosis[i]
		case "timeout_dominant":
			warn = &out.Diagnosis[i]
		}
	}
	if warn != nil {
		t.Fatalf("historical timeouts must not produce timeout_dominant warn: %+v", *warn)
	}
	if hist == nil || hist.Severity != "info" {
		t.Fatalf("missing timeout_historical/info: %+v", out.Diagnosis)
	}
	if got := out.Windows["all"].LastTaxonomyAt["timeout"]; got == "" {
		t.Errorf("LastTaxonomyAt[timeout] empty, want last occurrence")
	}
}

func TestTodayWindowUsesLocalMidnight(t *testing.T) {
	// 2026-12-18 14:00 CST = 06:00 UTC；本地零点 = 2026-12-17 16:00 UTC。
	now := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	recs := []jevRecord{
		mkRecAt("recall", "qa", "2026-12-17T15:59:00Z", 1000, false, nil), // 23:59 CST 昨天
		mkRecAt("recall", "qa", "2026-12-17T16:01:00Z", 1000, false, nil), // 00:01 CST 今天
		mkRecAt("recall", "qa", "2026-12-18T05:30:00Z", 1000, false, nil), // 13:30 CST 今天
	}
	out := aggregateJevStats(recs, 10)
	enrichJevStats(out, recs, now)
	if got := out.Windows["today"].Total; got != 2 {
		t.Fatalf("today total=%d, want 2", got)
	}
	if got := out.Windows["24h"].Total; got != 3 {
		t.Fatalf("24h total=%d, want 3 (rolling window still compatible)", got)
	}
	if len(out.Windows["today"].Daily) != 1 {
		t.Fatalf("today daily=%+v, want 1 point", out.Windows["today"].Daily)
	}
}

func TestDiagnosisPerWindowIsolation(t *testing.T) {
	now := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC) // 14:00 CST
	recs := []jevRecord{
		// 今天：10 次 recall 全成功。
		mkRecAt("recall", "qa", "2026-12-18T05:00:00Z", 1000, false, nil),
		mkRecAt("recall", "qa", "2026-12-18T05:01:00Z", 1000, false, nil),
		mkRecAt("recall", "qa", "2026-12-18T05:02:00Z", 1000, false, nil),
		mkRecAt("recall", "qa", "2026-12-18T05:03:00Z", 1000, false, nil),
		mkRecAt("recall", "qa", "2026-12-18T05:04:00Z", 1000, false, nil),
		mkRecAt("recall", "qa", "2026-12-18T05:05:00Z", 1000, false, nil),
		mkRecAt("recall", "qa", "2026-12-18T05:06:00Z", 1000, false, nil),
		mkRecAt("recall", "qa", "2026-12-18T05:07:00Z", 1000, false, nil),
		mkRecAt("recall", "qa", "2026-12-18T05:08:00Z", 1000, false, nil),
		mkRecAt("recall", "qa", "2026-12-18T05:09:00Z", 1000, false, nil),
		// 昨天：10 次 recall 全超时（今天窗口不应被染红）。
		mkRecAt("recall", "qa", "2026-12-17T14:00:00Z", 15000, true, map[string]interface{}{"error": "context deadline exceeded"}),
		mkRecAt("recall", "qa", "2026-12-17T14:01:00Z", 15000, true, map[string]interface{}{"error": "context deadline exceeded"}),
		mkRecAt("recall", "qa", "2026-12-17T14:02:00Z", 15000, true, map[string]interface{}{"error": "context deadline exceeded"}),
		mkRecAt("recall", "qa", "2026-12-17T14:03:00Z", 15000, true, map[string]interface{}{"error": "context deadline exceeded"}),
		mkRecAt("recall", "qa", "2026-12-17T14:04:00Z", 15000, true, map[string]interface{}{"error": "context deadline exceeded"}),
		mkRecAt("recall", "qa", "2026-12-17T14:05:00Z", 15000, true, map[string]interface{}{"error": "context deadline exceeded"}),
		mkRecAt("recall", "qa", "2026-12-17T14:06:00Z", 15000, true, map[string]interface{}{"error": "context deadline exceeded"}),
		mkRecAt("recall", "qa", "2026-12-17T14:07:00Z", 15000, true, map[string]interface{}{"error": "context deadline exceeded"}),
		mkRecAt("recall", "qa", "2026-12-17T14:08:00Z", 15000, true, map[string]interface{}{"error": "context deadline exceeded"}),
		mkRecAt("recall", "qa", "2026-12-17T14:09:00Z", 15000, true, map[string]interface{}{"error": "context deadline exceeded"}),
	}
	out := aggregateJevStats(recs, 50)
	enrichJevStats(out, recs, now)
	out.Service = &JevServiceStatus{Reachable: true, ModelsKnown: true}
	today := diagnoseJevWindow(out, "today", now)
	today7 := diagnoseJevWindow(out, "7d", now)
	has := func(fs []JevFinding, code, sev string) bool {
		for _, f := range fs {
			if f.Code == code && f.Severity == sev {
				return true
			}
		}
		return false
	}
	if has(today, "timeout_dominant", "warn") || has(today, "fallback_rate_bad", "bad") {
		t.Fatalf("today should be clean, got %+v", today)
	}
	if !has(today7, "timeout_dominant", "warn") {
		t.Fatalf("7d should surface yesterday's timeout spike, got %+v", today7)
	}
	for _, f := range today {
		if strings.Contains(f.Detail, "近 7 天") {
			t.Errorf("today diagnosis leaked 7d wording: %+v", f)
		}
	}
}

func TestDiagnosisServiceUnreachable(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	recs := []jevRecord{mkRecAt("recall", "qa", now.Add(-time.Hour).Format(time.RFC3339Nano), 2000, false, nil)}
	out := aggregateJevStats(recs, 10)
	enrichJevStats(out, recs, now)
	out.Service = &JevServiceStatus{Reachable: false, Error: "connection refused"}
	out.Diagnosis = diagnoseJev(out, now)
	if out.Diagnosis[0].Code != "service_unreachable" || out.Diagnosis[0].Severity != "bad" {
		t.Fatalf("first finding=%+v, want service_unreachable/bad", out.Diagnosis[0])
	}
}

func TestProbeJevService(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ps" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"models":[{"name":"snap:2b","size":2679723314,"size_vram":2679723314,"context_length":8192,"device":"vulkan:0","expires_at":"2026-12-09T14:48:31Z"}]}`))
	}))
	defer srv.Close()
	t.Setenv("CLAUDE_GO_DECISION_URL", srv.URL)

	st := probeJevService()
	if !st.Reachable || !st.ModelsKnown {
		t.Fatalf("service=%+v, want reachable & models known", st)
	}
	if len(st.Models) != 1 || st.Models[0].ContextLength != 8192 {
		t.Errorf("models=%+v, want snap:2b ctx=8192", st.Models)
	}
	if len(st.MissingModels) != 1 || st.MissingModels[0] != "jeb:4b" {
		t.Errorf("missing=%v, want [jeb:4b]", st.MissingModels)
	}
}

func TestDailySkipsTrivialCandidates(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339Nano) }
	recs := []jevRecord{
		mkRecAt("recall", "qa", at(time.Hour), 100, true, map[string]interface{}{"reason": "no_candidates"}),
		mkRecAt("recall", "qa", at(2*time.Hour), 100, true, map[string]interface{}{"reason": "too_few_candidates"}),
		mkRecAt("recall", "qa", at(3*time.Hour), 1000, true, map[string]interface{}{"error": "context deadline exceeded"}),
		mkRecAt("recall", "qa", at(4*time.Hour), 900, false, nil),
	}
	out := aggregateJevStats(recs, 10)
	enrichJevStats(out, recs, now)
	if len(out.Windows["all"].Daily) != 1 {
		t.Fatalf("daily=%+v, want 1 point", out.Windows["all"].Daily)
	}
	if got := out.Windows["all"].FellBackReal["recall"]; got != 1 {
		t.Errorf("fell_back_real=%d, want 1 (both trivial reasons excluded)", got)
	}
	d := out.Windows["all"].Daily[0]
	if d.RecallTotal != 4 || d.RecallNoCandidates != 2 || d.RecallFellBackReal != 1 {
		t.Errorf("daily=%+v, want total=4 skipped=2 real=1", d)
	}
	if d.RecallTaxonomy["timeout"] != 1 || d.RecallTaxonomy["too_few_candidates"] != 0 {
		t.Errorf("taxonomy=%v, want timeout=1 only", d.RecallTaxonomy)
	}
}

// TestBudgetSkipsAreNotRealFailures: objective 超预算是「按设计跳过精判」，
// 没有调用模型（毫秒级），不能计入真实失败率；每日趋势单独计一栏。
func TestBudgetSkipsAreNotRealFailures(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339Nano) }
	recs := []jevRecord{
		mkRecAt("recall", "planning-architect", at(time.Hour), 12, true, map[string]interface{}{
			"reason": "objective_constraints_over_budget",
		}),
		mkRecAt("recall", "planning-architect", at(2*time.Hour), 9, true, map[string]interface{}{
			"reason": "objective_over_budget",
		}),
		mkRecAt("recall", "qa", at(3*time.Hour), 2000, false, nil),
	}
	out := aggregateJevStats(recs, 10)
	enrichJevStats(out, recs, now)

	if got := out.Windows["all"].FellBackReal["recall"]; got != 0 {
		t.Errorf("fell_back_real=%d, want 0 (budget skips excluded)", got)
	}
	// taxonomy 保留原始原因，方便下钻与筛选。
	if got := out.Windows["all"].Taxonomy["objective_constraints_over_budget"]; got != 1 {
		t.Errorf("taxonomy=%v, want objective_constraints_over_budget=1", out.Windows["all"].Taxonomy)
	}
	d := out.Windows["all"].Daily[0]
	if d.RecallSkippedBudget != 2 || d.RecallFellBackReal != 0 || d.RecallNoCandidates != 0 {
		t.Errorf("daily=%+v, want skipped_budget=2 real=0 no_candidates=0", d)
	}
}
