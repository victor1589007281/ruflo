package gatewaytelemetry

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type testEvent struct {
	Event
	FeatureData string `json:"feature_data"`
	Seq         int    `json:"seq"`
}

func TestNewStoreUsesDistinctShardsAndAppendsWholeLines(t *testing.T) {
	dir := t.TempDir()
	a, err := NewStore(dir, "responses_ws", "host", "host-inst")
	if err != nil {
		t.Fatalf("NewStore(host): %v", err)
	}
	defer a.Close()
	b, err := NewStore(dir, "responses_ws", "k8s", "k8s-inst")
	if err != nil {
		t.Fatalf("NewStore(k8s): %v", err)
	}
	defer b.Close()
	if a.Path() == b.Path() {
		t.Fatalf("两个网关进程不应共用 shard: %s", a.Path())
	}
	if got := filepath.Dir(a.Path()); got != filepath.Join(dir, "gateway", "features", "responses_ws", "shards") {
		t.Fatalf("shard 目录=%s", got)
	}
	for i := 0; i < 5; i++ {
		ev := testEvent{Event: a.NewEvent(time.Now()), FeatureData: "host", Seq: i}
		if err := a.Append(ev); err != nil {
			t.Fatalf("append host: %v", err)
		}
	}
	f, err := os.Open(a.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		var got testEvent
		if err := json.Unmarshal(sc.Bytes(), &got); err != nil {
			t.Fatalf("line %d invalid json: %v", n, err)
		}
		if got.Gateway != "host" || got.Feature != "responses_ws" || got.Schema != SchemaVersion || got.ID == "" {
			t.Fatalf("bad envelope: %+v", got)
		}
		n++
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("lines=%d, want 5", n)
	}
}

func TestNewStoreAutoGeneratesUniqueInstance(t *testing.T) {
	dir := t.TempDir()
	a, err := NewStore(dir, "responses_ws", "k8s", "")
	if err != nil {
		t.Fatalf("NewStore a: %v", err)
	}
	defer a.Close()
	b, err := NewStore(dir, "responses_ws", "k8s", "")
	if err != nil {
		t.Fatalf("NewStore b: %v", err)
	}
	defer b.Close()
	if a.Instance() == "" || a.Instance() == "unknown" {
		t.Fatalf("instance 未自动生成: %q", a.Instance())
	}
	if a.Instance() == b.Instance() {
		t.Fatalf("两个实例拿到了相同 instance: %q", a.Instance())
	}
	if a.Path() == b.Path() {
		t.Fatalf("两个实例不应共用 shard: %s", a.Path())
	}
}

// 模拟宿主 + K8s 两个网关同时写（每个 Store 各自独占 shard），再叠加同进程
// 多 goroutine 并发：所有文件都必须保持完整 JSONL，事件一个不少。
func TestConcurrentStoresAndGoroutinesNoCorruption(t *testing.T) {
	dir := t.TempDir()
	const writers = 4
	const goroutines = 8
	const perGoroutine = 60
	stores := make([]*Store, writers)
	for i := 0; i < writers; i++ {
		s, err := NewStore(dir, "responses_ws", fmt.Sprintf("gw%d", i), fmt.Sprintf("inst%d", i))
		if err != nil {
			t.Fatalf("NewStore %d: %v", i, err)
		}
		defer s.Close()
		stores[i] = s
	}

	var wg sync.WaitGroup
	for wi, s := range stores {
		for gi := 0; gi < goroutines; gi++ {
			wg.Add(1)
			go func(wi, gi int, s *Store) {
				defer wg.Done()
				for n := 0; n < perGoroutine; n++ {
					ev := testEvent{
						Event:       s.NewEvent(time.Now()),
						FeatureData: fmt.Sprintf("payload-%d-%d-%d-%s", wi, gi, n, string(make([]byte, 120))),
						Seq:         n,
					}
					if err := s.Append(ev); err != nil {
						t.Errorf("append: %v", err)
						return
					}
				}
			}(wi, gi, s)
		}
	}
	wg.Wait()

	shards, err := filepath.Glob(filepath.Join(dir, "gateway", "features", "responses_ws", "shards", "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(shards) != writers {
		t.Fatalf("shards=%d, want %d", len(shards), writers)
	}
	total := 0
	seen := map[string]bool{}
	for _, p := range shards {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1024), 1<<20)
		for sc.Scan() {
			var ev testEvent
			if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
				t.Fatalf("%s: bad line %q: %v", p, sc.Text(), err)
			}
			if seen[ev.ID] {
				t.Fatalf("duplicate id %s", ev.ID)
			}
			seen[ev.ID] = true
			total++
		}
		if err := sc.Err(); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	want := writers * goroutines * perGoroutine
	if total != want {
		t.Fatalf("events=%d, want %d", total, want)
	}
}
