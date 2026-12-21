package metrics

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func writeJSONLMetric(t *testing.T, path, module, name string, value float64) {
	t.Helper()
	line, err := json.Marshal(map[string]any{
		"ts": "2026-12-22T00:00:00Z", "module": module, "name": name, "value": value,
	})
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
}

func gatherGauge(t *testing.T, metricName, labelKey, labelVal string) (float64, bool) {
	t.Helper()
	mfs, err := promReg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == labelKey && lp.GetValue() == labelVal {
					return m.GetGauge().GetValue(), true
				}
			}
		}
	}
	return 0, false
}

func TestJSONLScraperSkipsHistoryAndHandlesPartialAndRotation(t *testing.T) {
	PrometheusRegistry()
	dir := t.TempDir()
	metricsDir := filepath.Join(dir, "metrics")
	if err := os.MkdirAll(metricsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(metricsDir, "llm.jsonl")
	mod := fmt.Sprintf("scraper_mod_%d", os.Getpid())
	// 历史行: 构造 scraper 时必须跳过, 不能重放到 Prometheus。
	writeJSONLMetric(t, path, "hist", MLLMGuardInFlight, 11)

	s := NewJSONLScraper(dir)
	s.Scrape()
	if v, ok := gatherGauge(t, "claude_go_llm_guard_in_flight", "module", "hist"); ok {
		t.Fatalf("historical metric was replayed: %v", v)
	}

	// 新追加完整行: 只读新增部分。
	writeJSONLMetric(t, path, mod, MLLMGuardInFlight, 22)
	s.Scrape()
	if v, ok := gatherGauge(t, "claude_go_llm_guard_in_flight", "module", mod); !ok || v != 22 {
		t.Fatalf("new event not scraped: v=%v ok=%v", v, ok)
	}

	// 半行 (无换行) 留到下次, 不推进 offset。
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	partial := []byte(`{"ts":"2026-12-22T00:00:00Z","module":"` + mod + `","name":"` + MLLMGuardInFlight + `","value":33}`)
	half := len(partial) / 2
	if _, err := f.Write(partial[:half]); err != nil {
		t.Fatal(err)
	}
	f.Close()
	s.Scrape()
	if v, _ := gatherGauge(t, "claude_go_llm_guard_in_flight", "module", mod); v != 22 {
		t.Fatalf("partial line should not be consumed, got %v", v)
	}
	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(partial[half:], '\n')); err != nil {
		t.Fatal(err)
	}
	f.Close()
	s.Scrape()
	if v, _ := gatherGauge(t, "claude_go_llm_guard_in_flight", "module", mod); v != 33 {
		t.Fatalf("completed line not scraped, got %v", v)
	}

	// 文件被替换 (rotation): inode 变化后从头读新文件。
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	writeJSONLMetric(t, path, mod, MLLMGuardInFlight, 44)
	s.Scrape()
	if v, _ := gatherGauge(t, "claude_go_llm_guard_in_flight", "module", mod); v != 44 {
		t.Fatalf("rotated file not read, got %v", v)
	}

	// 截断到更小: offset 回退后从头读。
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	writeJSONLMetric(t, path, mod, MLLMGuardInFlight, 5)
	s.Scrape()
	if v, _ := gatherGauge(t, "claude_go_llm_guard_in_flight", "module", mod); v != 5 {
		t.Fatalf("truncated file not read, got %v", v)
	}
}

func TestCollectorBoundedBufferAndExactLifetimeCumulative(t *testing.T) {
	dir := t.TempDir()
	c := NewCollector(dir)
	c.jsonlDir = "" // 本测只关心内存状态, 跳过每条的落盘开销
	const module = "bounded_mod"
	n := maxCollectorBufferEvents*2 + 500
	for i := 0; i < n; i++ {
		c.Record(module, "test_gauge_value", float64(i))
	}

	c.mu.Lock()
	bufLen := len(c.buffer[module])
	c.mu.Unlock()
	if bufLen > maxCollectorBufferEvents*2 {
		t.Fatalf("buffer not bounded: len=%d", bufLen)
	}
	if bufLen < maxCollectorBufferEvents {
		t.Fatalf("buffer unexpectedly small: len=%d", bufLen)
	}

	recent := c.RecentEvents(module, n+1)
	if len(recent) != bufLen || recent[len(recent)-1].Value != float64(n-1) {
		t.Fatalf("recent events tail mismatch: len=%d last=%v", len(recent), recent[len(recent)-1].Value)
	}

	summary := c.Summary(module)
	stat := summary.Metrics["test_gauge_value"]
	if stat == nil {
		t.Fatal("missing summary stat")
	}
	if stat.Count != 100 || stat.Last != float64(n-1) || stat.Min != float64(n-100) || stat.Max != float64(n-1) {
		t.Fatalf("summary should use last 100 values: %+v", stat)
	}

	cum := c.Cumulative(module)["test_gauge_value"]
	wantTotal := float64(n) * float64(n-1) / 2
	if cum == nil || cum.Count != n || cum.Total != wantTotal {
		t.Fatalf("cumulative mismatch: got %+v want count=%d total=%v", cum, n, wantTotal)
	}
}

func TestReplayJSONLRingKeepsLastEventsOnly(t *testing.T) {
	PrometheusRegistry()
	dir := t.TempDir()
	path := filepath.Join(dir, "llm.jsonl")
	mod := fmt.Sprintf("replay_mod_%d", os.Getpid())
	for i := 1; i <= 5; i++ {
		line, _ := json.Marshal(map[string]any{
			"ts": "2026-12-22T00:00:00Z", "module": mod, "name": MLLMGuardInFlight, "value": i,
		})
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		f.Write(append(line, '\n'))
		f.Close()
	}
	if n, err := replayJSONL(path, 2); err != nil || n != 2 {
		t.Fatalf("replay got n=%d err=%v", n, err)
	}
	v, ok := gatherGauge(t, "claude_go_llm_guard_in_flight", "module", mod)
	if !ok || v != 5 {
		t.Fatalf("gauge replay mismatch: v=%v ok=%v", v, ok)
	}
}
