package dashboard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func appendRawMetricLine(t *testing.T, path string, ev rawMetricEvent) []byte {
	t.Helper()
	line, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return line
}

func TestProviderMetricSummaryIncrementalPartialAndTruncate(t *testing.T) {
	t.Setenv("CLAUDE_GO_PROMETHEUS_URL", "")
	dir := t.TempDir()
	metricsDir := filepath.Join(dir, "metrics")
	if err := os.MkdirAll(metricsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(metricsDir, "demo.jsonl")
	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	for i, v := range []float64{1, 2, 3} {
		appendRawMetricLine(t, path, rawMetricEvent{Timestamp: base.Add(time.Duration(i) * time.Minute), Module: "demo", Name: "foo", Value: v})
	}
	p := NewProvider(dir, time.Minute)

	dto, err := p.ModuleMetricSummary("demo")
	if err != nil {
		t.Fatal(err)
	}
	if dto.EventCount != 3 || dto.Metrics["foo"] == nil || dto.Metrics["foo"].Last != 3 || dto.Metrics["foo"].Avg != 2 {
		t.Fatalf("initial summary mismatch: %+v", dto)
	}

	// 半行 (无换行) 不消费, offset 保持不变。
	line4, _ := json.Marshal(rawMetricEvent{Timestamp: base.Add(3 * time.Minute), Module: "demo", Name: "foo", Value: 4})
	half := len(line4) / 2
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(line4[:half])
	f.Close()
	dto, err = p.ModuleMetricSummary("demo")
	if err != nil {
		t.Fatal(err)
	}
	if dto.EventCount != 3 || dto.Metrics["foo"].Last != 3 {
		t.Fatalf("partial line should not be counted: %+v", dto)
	}

	// 补完整 + 换行后, 增量只读新行。
	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(append(line4[half:], '\n'))
	f.Close()
	dto, err = p.ModuleMetricSummary("demo")
	if err != nil {
		t.Fatal(err)
	}
	if dto.EventCount != 4 || dto.Metrics["foo"].Last != 4 {
		t.Fatalf("completed line not consumed: %+v", dto)
	}

	// 坏行跳过, 不影响后续行。
	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("{bad json}\n")
	f.Close()
	appendRawMetricLine(t, path, rawMetricEvent{Timestamp: base.Add(4 * time.Minute), Module: "demo", Name: "foo", Value: 5})
	dto, err = p.ModuleMetricSummary("demo")
	if err != nil {
		t.Fatal(err)
	}
	if dto.EventCount != 5 || dto.Metrics["foo"].Last != 5 {
		t.Fatalf("line after bad line not consumed: %+v", dto)
	}

	// 文件被截断并重写 (更小): 状态重置, 从头重读。
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	appendRawMetricLine(t, path, rawMetricEvent{Timestamp: base.Add(10 * time.Minute), Module: "demo", Name: "foo", Value: 9})
	dto, err = p.ModuleMetricSummary("demo")
	if err != nil {
		t.Fatal(err)
	}
	if dto.EventCount != 1 || dto.Metrics["foo"].Last != 9 || dto.Metrics["foo"].Count != 1 {
		t.Fatalf("truncated file state not reset: %+v", dto)
	}
}

func TestProviderMetricEventsRingAndSince(t *testing.T) {
	t.Setenv("CLAUDE_GO_PROMETHEUS_URL", "")
	dir := t.TempDir()
	metricsDir := filepath.Join(dir, "metrics")
	if err := os.MkdirAll(metricsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(metricsDir, "evmod.jsonl")
	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		appendRawMetricLine(t, path, rawMetricEvent{
			Timestamp: base.Add(time.Duration(i) * time.Hour),
			Module:    "evmod", Name: "x", Value: float64(10 + i),
		})
	}
	p := NewProvider(dir, time.Minute)
	evts, err := p.ModuleMetricEvents("evmod", 3, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(evts) != 3 || evts[0].Value != 12 || evts[1].Value != 13 || evts[2].Value != 14 {
		t.Fatalf("ring tail mismatch: %+v", evts)
	}
	evts, err = p.ModuleMetricEvents("evmod", 0, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(evts) != 5 || evts[0].Value != 10 || evts[4].Value != 14 {
		t.Fatalf("all events mismatch: %+v", evts)
	}
	evts, err = p.ModuleMetricEvents("evmod", 10, base.Add(3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(evts) != 2 || evts[0].Value != 13 || evts[1].Value != 14 {
		t.Fatalf("since filter mismatch: %+v", evts)
	}
	// 不存在的模块返回空而非报错。
	evts, err = p.ModuleMetricEvents("missing", 10, time.Time{})
	if err != nil || len(evts) != 0 {
		t.Fatalf("missing module events: len=%d err=%v", len(evts), err)
	}
	dto, err := p.ModuleMetricSummary("missing")
	if err != nil || dto == nil || dto.EventCount != 0 || len(dto.Metrics) != 0 {
		t.Fatalf("missing module summary: %+v err=%v", dto, err)
	}
}

func TestProviderMetricSummaryMatchesFullSummarizer(t *testing.T) {
	t.Setenv("CLAUDE_GO_PROMETHEUS_URL", "")
	dir := t.TempDir()
	metricsDir := filepath.Join(dir, "metrics")
	if err := os.MkdirAll(metricsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(metricsDir, "trend.jsonl")
	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	evs := make([]rawMetricEvent, 0, 24)
	for i := 0; i < 12; i++ {
		v := float64(1)
		if i >= 6 {
			v = 3
		}
		ev := rawMetricEvent{Timestamp: base.Add(time.Duration(i) * time.Minute), Module: "trend", Name: "stage_error_rate", Value: v}
		evs = append(evs, ev)
		appendRawMetricLine(t, path, ev)
	}
	for i := 0; i < 12; i++ {
		ev := rawMetricEvent{Timestamp: base.Add(time.Duration(i) * time.Minute), Module: "trend", Name: "plain_metric", Value: float64(i)}
		evs = append(evs, ev)
		appendRawMetricLine(t, path, ev)
	}
	p := NewProvider(dir, time.Minute)
	got, err := p.ModuleMetricSummary("trend")
	if err != nil {
		t.Fatal(err)
	}
	want := summarizeModule("trend", evs)
	if got.EventCount != want.EventCount || !reflect.DeepEqual(got.TrendAlerts, want.TrendAlerts) {
		t.Fatalf("summary mismatch: got alerts=%v count=%d want alerts=%v count=%d",
			got.TrendAlerts, got.EventCount, want.TrendAlerts, want.EventCount)
	}
	if len(got.Metrics) != len(want.Metrics) {
		t.Fatalf("metric count mismatch: got=%d want=%d", len(got.Metrics), len(want.Metrics))
	}
	for name, w := range want.Metrics {
		if g := got.Metrics[name]; !reflect.DeepEqual(g, w) {
			t.Fatalf("metric %s mismatch: got=%+v want=%+v", name, g, w)
		}
	}
}
